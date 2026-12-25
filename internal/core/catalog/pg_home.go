package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// QueryHome serves Home Resume, NextUp, and Latest sections directly from
// PostgreSQL 17 in a single pipelined batch while enforcing UserAccess RBAC.
func (r *PGRepository) QueryHome(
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

	allowedLibs := filterAllowedLibraryIDs(access, libraryIDs)
	if len(allowedLibs) == 0 {
		return nil, nil, nil, nil
	}
	slices.Sort(allowedLibs)

	batch := &pgx.Batch{}
	hasUser := access.UserID != 0
	if hasUser {
		resumeSQL, resumeArgs := buildHomeResumeQuery(access, allowedLibs, limit)
		batch.Queue(resumeSQL, resumeArgs...)
		nextSQL, nextArgs := buildHomeNextUpQuery(access, allowedLibs, limit)
		batch.Queue(nextSQL, nextArgs...)
	}
	latestSQL, latestArgs := buildHomeLatestQuery(access, allowedLibs, limit)
	batch.Queue(latestSQL, latestArgs...)

	br := r.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	scanRows := func(label string) ([]ItemSummary, error) {
		rows, err := br.Query()
		if err != nil {
			return nil, fmt.Errorf("catalog: home %s: %w", label, err)
		}
		defer rows.Close()
		var items []ItemSummary
		for rows.Next() {
			it, err := scanItemSummaryWithUserRow(rows)
			if err != nil {
				return nil, fmt.Errorf("catalog: scan home %s: %w", label, err)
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
		nextUp, err = scanRows("next up")
		if err != nil {
			return nil, nil, nil, err
		}
	}
	latest, err = scanRows("latest")
	if err != nil {
		return nil, nil, nil, err
	}
	if err := br.Close(); err != nil {
		return nil, nil, nil, fmt.Errorf("catalog: home batch close: %w", err)
	}
	return resume, nextUp, latest, nil
}

// QueryHomeUserBatch pipelines per-user Resume, NextUp, and Latest UserState
// hydration into a single PostgreSQL pgx.Batch round-trip when Latest comes
// from the cross-user shared static cache.
func (r *PGRepository) QueryHomeUserBatch(
	ctx context.Context,
	access UserAccess,
	libraryIDs []int64,
	limit int,
	latest []ItemSummary,
) (resume []ItemSummary, nextUp []ItemSummary, err error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, err
	}
	if access.UserID == 0 || limit <= 0 || len(libraryIDs) == 0 {
		return nil, nil, nil
	}
	allowedLibs := filterAllowedLibraryIDs(access, libraryIDs)
	if len(allowedLibs) == 0 {
		return nil, nil, nil
	}
	slices.Sort(allowedLibs)

	batch := &pgx.Batch{}
	resumeSQL, resumeArgs := buildHomeResumeQuery(access, allowedLibs, limit)
	batch.Queue(resumeSQL, resumeArgs...)
	nextSQL, nextArgs := buildHomeNextUpQuery(access, allowedLibs, limit)
	batch.Queue(nextSQL, nextArgs...)
	queuedDirect, queuedContainers := queueUserStatesForSummariesBatch(batch, access.UserID, latest)

	br := r.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	scanRows := func(label string) ([]ItemSummary, error) {
		rows, err := br.Query()
		if err != nil {
			return nil, fmt.Errorf("catalog: home %s: %w", label, err)
		}
		defer rows.Close()
		var items []ItemSummary
		for rows.Next() {
			it, err := scanItemSummaryWithUserRow(rows)
			if err != nil {
				return nil, fmt.Errorf("catalog: scan home %s: %w", label, err)
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return items, nil
	}

	resume, err = scanRows("resume")
	if err != nil {
		return nil, nil, err
	}
	nextUp, err = scanRows("next up")
	if err != nil {
		return nil, nil, err
	}
	if err := readUserStatesForSummariesBatch(br, latest, queuedDirect, queuedContainers); err != nil {
		return nil, nil, err
	}
	if err := br.Close(); err != nil {
		return nil, nil, fmt.Errorf("catalog: home user batch close: %w", err)
	}
	return resume, nextUp, nil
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
	slices.Sort(allowedLibs)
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
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", p))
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
				ci.artwork,
				ci.tags,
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
					ci.added_at,
					ci.artwork,
					ci.tags
				FROM catalog_items ci
				WHERE ci.id = uis.item_id
				  AND %s
				LIMIT 1
			) ci
			WHERE uis.user_id = %s
			  AND uis.in_progress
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
			COALESCE(p.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(p.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			p.tags AS tags,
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
		LEFT JOIN page_durations dur ON dur.item_id = p.id
		ORDER BY p.rn ASC
	`, strings.Join(conds, " AND "), userArg, limitArg, pageDurationsCTE)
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
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", p))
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
		libsArg, strings.Join(conds, " AND "), limitArg, limitArg, pageDurationsCTE,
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

	var ratingArg, blockedTagsArg string
	if access.MaxParentalRating != nil {
		ratingArg = addArg(*access.MaxParentalRating)
	}
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		blockedTagsArg = addArg(blockedTags)
	}
	limitArg := addArg(limit)
	candidateCapArg := addArg(max(limit*8, 64))

	seriesVisibleSQL := itemVisiblePredicatesSQL("s", ratingArg, blockedTagsArg)
	epVisibleSQL := itemVisiblePredicatesSQL("ci", ratingArg, blockedTagsArg)
	seasonVisibleSQL := seasonParentVisibleSQL("sp", ratingArg, blockedTagsArg)

	// Stream directly from user_container_state_nextup_idx in exact
	// (last_watched_at DESC NULLS LAST, container_id ASC) order. Filter
	// library_id, deleted_at, RBAC, and incomplete-series via materialized
	// catalog_container_counts BEFORE probing next_candidate, with a generous
	// bounded candidate cap to protect PG CPU for users with hundreds of watched series.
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
				JOIN catalog_container_counts ccc
					ON ccc.container_id = s.id
				   AND ccc.scheme = ucs.scheme
				WHERE s.id = ucs.container_id
				  AND %s
				  AND s.kind = 'series'
				  AND s.library_id = ANY(%s)
				  AND ccc.leaf_count > ucs.watched_count
				  AND EXISTS (
					SELECT 1
					FROM catalog_orderings co
					WHERE co.scheme = ucs.scheme
					  AND co.series_id = s.id
					  AND (co.group_num, co.item_num, co.item_id) > (ucs.last_watched_group_num, ucs.last_watched_item_num, ucs.last_watched_item_id)
				  )
				LIMIT 1
			) s
			WHERE ucs.user_id = %s
			  AND ucs.container_kind = 'series'
			  AND ucs.watched_count > 0
			  AND ucs.last_watched_item_id IS NOT NULL
			ORDER BY ucs.last_watched_at DESC NULLS LAST, ucs.container_id ASC
			LIMIT %s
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
					WHERE ci.id = co.item_id
					  AND %s
					  AND ci.kind = 'episode'
					LIMIT 1
				) ci
				LEFT JOIN catalog_items sp
					ON sp.id = co.parent_id AND sp.kind = 'season'
				LEFT JOIN user_item_state uis
					ON uis.user_id = %s AND uis.item_id = ci.id
				WHERE co.scheme = lw.scheme
				  AND co.series_id = lw.series_id
				  AND (co.group_num, co.item_num, co.item_id) > (lw.last_group_num, lw.last_item_num, lw.last_ep_id)
				  AND %s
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
		LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = %s
		LEFT JOIN page_durations dur ON dur.item_id = ci.id
		ORDER BY p.rn ASC
	`, seriesVisibleSQL, libsArg, userArg, candidateCapArg,
		epVisibleSQL, userArg, seasonVisibleSQL, limitArg, pageDurationsCTE, userArg)
	return selectSQL, args
}
