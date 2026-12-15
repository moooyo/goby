package catalog

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	homeLatestCacheMaxKeys = 64
	homeLatestCacheTTL     = 5 * time.Second
)

type homeLatestCacheEntry struct {
	items         []ItemSummary
	itemIDs       []int64
	libs          []int64
	hasContainers bool
	hasSeries     bool
	cachedAt      time.Time
}

func homeLatestCacheKey(sortedLibs []int64, limit int) string {
	var b strings.Builder
	for i, id := range sortedLibs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(id, 10))
	}
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(limit))
	return b.String()
}

func (r *PGRepository) resetHomeLatest() {
	r.homeLatestMu.Lock()
	r.homeLatestEpoch++
	clear(r.homeLatestCache)
	r.homeLatestMu.Unlock()
}

// InvalidateHomeLatest evicts cached Home Latest snapshots affected by a
// mutation in libraryID (or all snapshots when libraryID <= 0).
func (r *PGRepository) InvalidateHomeLatest(libraryID int64) {
	if libraryID <= 0 {
		r.resetHomeLatest()
		return
	}
	r.homeLatestMu.Lock()
	r.homeLatestEpoch++
	for k, entry := range r.homeLatestCache {
		if entry == nil || slices.Contains(entry.libs, libraryID) {
			delete(r.homeLatestCache, k)
		}
	}
	r.homeLatestMu.Unlock()
}

func (r *PGRepository) latestKey(libs []int64, limit int) latestFlightKey {
	key := latestFlightKey{scope: homeLatestCacheKey(libs, limit)}
	r.homeLatestMu.RLock()
	key.epoch = r.homeLatestEpoch
	r.homeLatestMu.RUnlock()
	return key
}

func (r *PGRepository) getHomeLatestCache(key latestFlightKey) *homeLatestCacheEntry {
	r.homeLatestMu.RLock()
	defer r.homeLatestMu.RUnlock()
	if key.epoch != r.homeLatestEpoch {
		return nil
	}
	entry := r.homeLatestCache[key.scope]
	if entry == nil || time.Since(entry.cachedAt) >= homeLatestCacheTTL {
		return nil
	}
	return entry
}

func (r *PGRepository) storeHomeLatestCache(key latestFlightKey, libs []int64, items []ItemSummary, hasSeries bool) {
	staticItems := cloneItemSummaries(items)
	ids := make([]int64, len(items))
	hasContainers := false
	for i, it := range items {
		staticItems[i].UserState = UserItemSummary{}
		ids[i] = it.ID
		if it.Kind.IsContainer() {
			hasContainers = true
		}
	}
	entry := &homeLatestCacheEntry{
		items:         staticItems,
		itemIDs:       ids,
		libs:          slices.Clone(libs),
		hasContainers: hasContainers,
		hasSeries:     hasSeries,
		cachedAt:      time.Now(),
	}
	r.homeLatestMu.Lock()
	defer r.homeLatestMu.Unlock()
	if key.epoch != r.homeLatestEpoch {
		return
	}
	if r.homeLatestCache == nil {
		r.homeLatestCache = make(map[string]*homeLatestCacheEntry)
	}
	if len(r.homeLatestCache) >= homeLatestCacheMaxKeys {
		if _, exists := r.homeLatestCache[key.scope]; !exists {
			clear(r.homeLatestCache)
		}
	}
	r.homeLatestCache[key.scope] = entry
}

const latestHasSeriesSQL = `
	SELECT EXISTS (
		SELECT 1
		FROM catalog_items
		WHERE library_id = ANY($1::bigint[])
		  AND kind = 'series'
		  AND deleted_at IS NULL
	)`

type latestFlightKey struct {
	epoch uint64
	scope string
}

func (r *PGRepository) latestCached(ctx context.Context, access UserAccess, libs []int64, limit int, key latestFlightKey, hasSeries bool) ([]ItemSummary, error) {
	items, err, shared := r.latestFlight.DoShared(ctx, key, func(work context.Context) ([]ItemSummary, error) {
		if entry := r.getHomeLatestCache(key); entry != nil {
			return cloneItemSummaries(entry.items), nil
		}
		staticAccess := access
		staticAccess.UserID = 0
		page, err := r.queryHomeLatest(work, staticAccess, libs, limit)
		if err != nil {
			return nil, err
		}
		r.storeHomeLatestCache(key, libs, page, hasSeries)
		return page, nil
	})
	if err != nil {
		return nil, err
	}
	if shared {
		items = cloneItemSummaries(items)
	}
	if err := r.LoadUserStatesForSummaries(ctx, access.UserID, items); err != nil {
		return nil, err
	}
	return items, nil
}

// QueryHomeFallback serves Home Resume, NextUp, and Latest sections directly from
// PostgreSQL 17 while enforcing UserAccess RBAC.
func (r *PGRepository) QueryHomeFallback(
	ctx context.Context,
	access UserAccess,
	libraryIDs []int64,
	limit int,
) (resume []ItemSummary, nextUp []ItemSummary, latest []ItemSummary, err error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, nil, err
	}
	if limit <= 0 || len(libraryIDs) == 0 {
		return nil, nil, nil, nil
	}

	allowedLibs := make([]int64, 0, len(libraryIDs))
	for _, id := range libraryIDs {
		if access.AllowsLibrary(id) {
			allowedLibs = append(allowedLibs, id)
		}
	}
	if len(allowedLibs) == 0 {
		return nil, nil, nil, nil
	}
	slices.Sort(allowedLibs)

	canCacheLatest := !access.HasItemFilters() && limit <= 100
	var (
		cacheKey     latestFlightKey
		cachedLatest *homeLatestCacheEntry
	)
	if canCacheLatest {
		cacheKey = r.latestKey(allowedLibs, limit)
		if entry := r.getHomeLatestCache(cacheKey); entry != nil && !entry.hasContainers {
			cachedLatest = entry
		}
	}

	batch := &pgx.Batch{}
	hasUser := access.UserID != 0
	useLatestFastPath := cachedLatest != nil
	runNextUpInBatch := hasUser && (!useLatestFastPath || cachedLatest.hasSeries)

	if hasUser {
		resumeSQL, resumeArgs := buildHomeResumeQuery(access, allowedLibs, limit)
		batch.Queue(resumeSQL, resumeArgs...)
		if runNextUpInBatch {
			nextSQL, nextArgs := buildHomeNextUpQuery(access, allowedLibs, limit)
			batch.Queue(nextSQL, nextArgs...)
		}
	}

	const latestHydrateSQL = `
		SELECT item_id, watched, position_ms, play_count, favorite, last_played_at
		FROM user_item_state
		WHERE user_id = $1 AND item_id = ANY($2::bigint[])`

	if useLatestFastPath {
		if hasUser && len(cachedLatest.itemIDs) > 0 {
			batch.Queue(latestHydrateSQL, access.UserID, cachedLatest.itemIDs)
		}
	} else if canCacheLatest {
		batch.Queue(latestHasSeriesSQL, allowedLibs)
	} else {
		latestSQL, latestArgs := buildHomeLatestQuery(access, allowedLibs, limit)
		batch.Queue(latestSQL, latestArgs...)
	}

	br := r.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	scanRows := func(label string) ([]ItemSummary, error) {
		rows, err := br.Query()
		if err != nil {
			return nil, fmt.Errorf("catalog: home fallback %s: %w", label, err)
		}
		defer rows.Close()
		var items []ItemSummary
		for rows.Next() {
			it, err := scanItemSummaryWithUserRow(rows)
			if err != nil {
				return nil, fmt.Errorf("catalog: scan home fallback %s: %w", label, err)
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return items, nil
	}

	if hasUser {
		resume, err = scanRows("resume")
		if err != nil {
			return nil, nil, nil, err
		}
		if runNextUpInBatch {
			nextUp, err = scanRows("next up")
			if err != nil {
				return nil, nil, nil, err
			}
		}
	}

	var hasSeries bool
	if useLatestFastPath {
		latest = cloneItemSummaries(cachedLatest.items)
		if hasUser && len(cachedLatest.itemIDs) > 0 {
			rows, err := br.Query()
			if err != nil {
				return nil, nil, nil, fmt.Errorf("catalog: home fallback latest hydrate: %w", err)
			}
			states := make(map[int64]UserItemSummary, len(cachedLatest.itemIDs))
			for rows.Next() {
				var (
					itemID     int64
					st         UserItemSummary
					lastPlayed *time.Time
				)
				if err := rows.Scan(&itemID, &st.Watched, &st.PositionMS, &st.PlayCount, &st.Favorite, &lastPlayed); err != nil {
					rows.Close()
					return nil, nil, nil, fmt.Errorf("catalog: scan home fallback latest hydrate: %w", err)
				}
				if lastPlayed != nil {
					st.LastPlayedUnix = lastPlayed.UTC().UnixMilli()
				}
				states[itemID] = st
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			rows.Close()
			for i := range latest {
				if st, ok := states[latest[i].ID]; ok {
					latest[i].UserState = st
				}
			}
		}
	} else if canCacheLatest {
		if err := br.QueryRow().Scan(&hasSeries); err != nil {
			return nil, nil, nil, err
		}
	} else {
		latest, err = scanRows("latest")
		if err != nil {
			return nil, nil, nil, err
		}
	}

	if err := br.Close(); err != nil {
		return nil, nil, nil, fmt.Errorf("catalog: home fallback batch close: %w", err)
	}
	if !useLatestFastPath && canCacheLatest {
		latest, err = r.latestCached(ctx, access, allowedLibs, limit, cacheKey, hasSeries)
		if err != nil {
			return nil, nil, nil, err
		}
		if hasUser && !runNextUpInBatch && hasSeries {
			nextUp, err = r.queryHomeNextUp(ctx, access, allowedLibs, limit)
			if err != nil {
				return nil, nil, nil, err
			}
		}
	}

	return resume, nextUp, latest, nil
}

func filterAllowedLibraryIDs(access UserAccess, libraryIDs []int64) []int64 {
	if len(libraryIDs) == 0 {
		return nil
	}
	allowedLibs := make([]int64, 0, len(libraryIDs))
	for _, id := range libraryIDs {
		if access.AllowsLibrary(id) {
			allowedLibs = append(allowedLibs, id)
		}
	}
	return allowedLibs
}

func (r *PGRepository) QueryHomeResume(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	allowedLibs := filterAllowedLibraryIDs(access, libraryIDs)
	if len(allowedLibs) == 0 || access.UserID == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	return r.queryHomeResume(ctx, access, allowedLibs, limit)
}

func (r *PGRepository) QueryHomeNextUp(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	allowedLibs := filterAllowedLibraryIDs(access, libraryIDs)
	if len(allowedLibs) == 0 || access.UserID == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	return r.queryHomeNextUp(ctx, access, allowedLibs, limit)
}

func (r *PGRepository) QueryHomeLatest(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	allowedLibs := filterAllowedLibraryIDs(access, libraryIDs)
	if len(allowedLibs) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	if !access.HasItemFilters() && limit <= 100 {
		slices.Sort(allowedLibs)
		key := r.latestKey(allowedLibs, limit)
		var hasSeries bool
		if err := r.pool.QueryRow(ctx, latestHasSeriesSQL, allowedLibs).Scan(&hasSeries); err != nil {
			return nil, err
		}
		return r.latestCached(ctx, access, allowedLibs, limit, key, hasSeries)
	}
	return r.queryHomeLatest(ctx, access, allowedLibs, limit)
}

func (r *PGRepository) queryHomeResume(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	selectSQL, args := buildHomeResumeQuery(access, libraryIDs, limit)
	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: home fallback resume: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan home fallback resume: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func buildHomeResumeQuery(access UserAccess, libraryIDs []int64, limit int) (string, []any) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	libsArg := addArg(libraryIDs)
	var conds []string
	conds = append(conds,
		"ci.deleted_at IS NULL",
		"ci.kind IN ('movie', 'episode', 'track', 'other')",
		fmt.Sprintf("ci.library_id = ANY(%s)", libsArg),
	)
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	pageMetaJoin := ""
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		pageMetaJoin = "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id"
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", p))
	}
	limitArg := addArg(limit)

	// Stream directly from user_item_state_resume_ordered_idx in exact
	// (last_played_at DESC NULLS LAST, item_id DESC) order, probing
	// catalog_items_pkey via CROSS JOIN LATERAL to filter library_id,
	// deleted_at, kind, and RBAC BEFORE applying LIMIT (zero pre-filter
	// truncation and zero duplicate PK re-lookups).
	selectSQL := fmt.Sprintf(`
		WITH page_raw AS (
			SELECT
				ci.id,
				ci.library_id,
				ci.kind,
				ci.title,
				ci.sort_title,
				ci.original_title,
				ci.release_year,
				ci.premiere_date,
				ci.parental_rating,
				ci.community_rating,
				ci.added_at,
				uis.watched,
				uis.position_ms,
				uis.play_count,
				uis.favorite,
				uis.last_played_at
			FROM user_item_state uis
			CROSS JOIN LATERAL (
				SELECT
					ci.id,
					ci.library_id,
					ci.kind,
					ci.title,
					ci.sort_title,
					ci.original_title,
					ci.release_year,
					ci.premiere_date,
					ci.parental_rating,
					ci.community_rating,
					ci.added_at
				FROM catalog_items ci
				%s
				WHERE ci.id = uis.item_id
				  AND %s
				LIMIT 1
			) ci
			WHERE uis.user_id = %s
			  AND uis.position_ms > 0
			  AND NOT uis.watched
			ORDER BY uis.last_played_at DESC NULLS LAST, uis.item_id DESC
			LIMIT %s
		),
		page AS (
			SELECT *, ROW_NUMBER() OVER () AS rn
			FROM page_raw
		),
		%s
		SELECT
			p.id,
			p.library_id,
			p.kind,
			p.title,
			p.sort_title,
			p.original_title,
			p.release_year,
			p.premiere_date,
			p.parental_rating,
			p.community_rating,
			p.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}'::text[]) AS tags,
			p.watched,
			p.position_ms,
			p.play_count,
			p.favorite,
			p.last_played_at,
			`+noRollupSelectColsSQL+`
		FROM page p
		JOIN libraries l ON l.id = p.library_id
		LEFT JOIN LATERAL (
			SELECT series_id, parent_id, group_num, item_num FROM catalog_orderings
			WHERE item_id = p.id AND scheme = l.default_ordering_scheme LIMIT 1
		) co ON TRUE
		LEFT JOIN catalog_metadata cm ON cm.item_id = p.id
		LEFT JOIN page_durations dur ON dur.item_id = p.id
		ORDER BY p.rn ASC
	`, pageMetaJoin, strings.Join(conds, " AND "), userArg, limitArg, pageDurationsCTE)
	return selectSQL, args
}

func (r *PGRepository) queryHomeLatest(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	selectSQL, args := buildHomeLatestQuery(access, libraryIDs, limit)
	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: home fallback latest: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan home fallback latest: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func buildHomeLatestQuery(access UserAccess, libraryIDs []int64, limit int) (string, []any) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	libsArg := addArg(libraryIDs)
	var conds []string
	conds = append(conds,
		"ci.library_id = lib.id",
		"ci.deleted_at IS NULL",
		"ci.kind <> 'season'",
	)
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	pageMetaJoin := ""
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		pageMetaJoin = "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id"
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", p))
	}
	limitArg := addArg(limit)

	// Per-library LATERAL Top-N uses catalog_items_lib_added_idx(library_id, added_at DESC, id DESC)
	// directly, reading at most O(len(libs) * limit) rows instead of full-sorting all items.
	selectSQL := fmt.Sprintf(`
		WITH per_lib AS (
			SELECT top.id, top.added_at
			FROM unnest(%s::bigint[]) AS lib(id)
			CROSS JOIN LATERAL (
				SELECT ci.id, ci.added_at
				FROM catalog_items ci
				%s
				WHERE %s
				ORDER BY ci.added_at DESC, ci.id DESC
				LIMIT %s
			) top
		),
		page AS (
			SELECT pl.id, ROW_NUMBER() OVER (ORDER BY pl.added_at DESC, pl.id DESC) AS rn
			FROM per_lib pl
			ORDER BY pl.added_at DESC, pl.id DESC
			LIMIT %s
		),
		%s
		%s`,
		libsArg, pageMetaJoin, strings.Join(conds, " AND "), limitArg, limitArg, pageDurationsCTE,
		buildPageItemWithUserTail(userArg, access.UserID > 0))
	return selectSQL, args
}

func (r *PGRepository) queryHomeNextUp(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	selectSQL, args := buildHomeNextUpQuery(access, libraryIDs, limit)
	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: home fallback next up: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan home fallback next up: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func buildHomeNextUpQuery(access UserAccess, libraryIDs []int64, limit int) (string, []any) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	libsArg := addArg(libraryIDs)

	var epAccessConds []string
	var seriesAccessConds []string
	epMetaJoin := ""
	seriesMetaJoin := ""
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		epAccessConds = append(epAccessConds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
		seriesAccessConds = append(seriesAccessConds, fmt.Sprintf("(s.parental_rating IS NULL OR s.parental_rating <= %s)", p))
	}
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		epMetaJoin = "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id"
		seriesMetaJoin = "LEFT JOIN catalog_metadata sm ON sm.item_id = s.id"
		p := addArg(blockedTags)
		epAccessConds = append(epAccessConds, blockedTagsNotMatchSQL("cm.tags", p))
		seriesAccessConds = append(seriesAccessConds, blockedTagsNotMatchSQL("sm.tags", p))
	}
	limitArg := addArg(limit)

	epFilterSQL := ""
	if len(epAccessConds) > 0 {
		epFilterSQL = " AND " + strings.Join(epAccessConds, " AND ")
	}
	seriesFilterSQL := ""
	if len(seriesAccessConds) > 0 {
		seriesFilterSQL = " AND " + strings.Join(seriesAccessConds, " AND ")
	}

	// Stream directly from user_container_state_nextup_idx in exact
	// (last_watched_at DESC NULLS LAST, container_id ASC) order. Filter
	// library_id, deleted_at, RBAC, and incomplete-series via indexed LATERAL
	// lookups on catalog_orderings + catalog_items BEFORE probing next_candidate
	// and BEFORE applying LIMIT (zero pre-filter truncation).
	selectSQL := fmt.Sprintf(`
		WITH last_watched AS (
			SELECT
				ucs.container_id AS series_id,
				ucs.scheme,
				ucs.last_watched_at AS series_last_played_at,
				ucs.last_watched_group_num AS last_group_num,
				ucs.last_watched_item_num AS last_item_num,
				ucs.last_watched_item_id AS last_ep_id
			FROM user_container_state ucs
			CROSS JOIN LATERAL (
				SELECT 1
				FROM catalog_items s
				JOIN libraries l
					ON l.id = s.library_id
				   AND l.default_ordering_scheme = ucs.scheme
				%s
				WHERE s.id = ucs.container_id
				  AND s.deleted_at IS NULL
				  AND s.kind = 'series'
				  AND s.library_id = ANY(%s)%s
				  AND EXISTS (
					SELECT 1
					FROM catalog_orderings co
					WHERE co.scheme = ucs.scheme
					  AND co.series_id = s.id
					  AND (co.group_num, co.item_num, co.item_id) > (ucs.last_watched_group_num, ucs.last_watched_item_num, ucs.last_watched_item_id)
				  )
				  AND (
					SELECT COUNT(*)::integer
					FROM catalog_orderings co
					JOIN catalog_items ci
					  ON ci.id = co.item_id
					 AND ci.kind = 'episode'
					 AND ci.deleted_at IS NULL
					WHERE co.scheme = ucs.scheme
					  AND co.series_id = s.id
				  ) > ucs.watched_count
				LIMIT 1
			) s
			WHERE ucs.user_id = %s
			  AND ucs.container_kind = 'series'
			  AND ucs.watched_count > 0
			  AND ucs.last_watched_item_id IS NOT NULL
			ORDER BY ucs.last_watched_at DESC NULLS LAST, ucs.container_id ASC
		),
		next_candidate AS (
			SELECT
				nc.id,
				lw.series_id,
				lw.series_last_played_at,
				nc.position_ms
			FROM last_watched lw
			CROSS JOIN LATERAL (
				SELECT
					ci.id,
					COALESCE(uis.position_ms, 0) AS position_ms
				FROM catalog_orderings co
				CROSS JOIN LATERAL (
					SELECT ci.id
					FROM catalog_items ci
					%s
					WHERE ci.id = co.item_id
					  AND ci.deleted_at IS NULL
					  AND ci.kind = 'episode'%s
					LIMIT 1
				) ci
				LEFT JOIN user_item_state uis
					ON uis.user_id = %s AND uis.item_id = ci.id
				WHERE co.scheme = lw.scheme
				  AND co.series_id = lw.series_id
				  AND (co.group_num, co.item_num, co.item_id) > (lw.last_group_num, lw.last_item_num, lw.last_ep_id)
				  AND NOT COALESCE(uis.watched, FALSE)
				ORDER BY co.group_num ASC, co.item_num ASC, co.item_id ASC
				LIMIT 1
			) nc
		),
		page_raw AS (
			SELECT
				nc.id,
				nc.series_last_played_at
			FROM next_candidate nc
			WHERE nc.position_ms = 0
			ORDER BY nc.series_last_played_at DESC NULLS LAST, nc.series_id ASC, nc.id ASC
			LIMIT %s
		),
		page AS (
			SELECT
				pr.id,
				pr.series_last_played_at,
				ROW_NUMBER() OVER () AS rn
			FROM page_raw pr
		),
		%s
		SELECT `+itemSummarySelectCols+`,
			FALSE AS watched,
			0::bigint AS position_ms,
			COALESCE(uis.play_count, 0) AS play_count,
			COALESCE(uis.favorite, FALSE) AS favorite,
			p.series_last_played_at,
			`+noRollupSelectColsSQL+`
		FROM page p
		JOIN catalog_items ci ON ci.id = p.id
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = %s
		LEFT JOIN page_durations dur ON dur.item_id = ci.id
		ORDER BY p.rn ASC
	`, seriesMetaJoin, libsArg, seriesFilterSQL, userArg,
		epMetaJoin, epFilterSQL, userArg, limitArg, pageDurationsCTE, userArg)
	return selectSQL, args
}
