package catalog

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/core/catalog/searchsync"
	"github.com/moooyo/goby/internal/platform/search"
)

var (
	_ SearchStore                 = (*PGRepository)(nil)
	_ searchClockStore            = (*PGRepository)(nil)
	_ pagedSearchSweepStore       = (*PGRepository)(nil)
	_ timestampedSearchDocStore   = (*PGRepository)(nil)
	_ timestampedSearchSweepStore = (*PGRepository)(nil)
)

// SearchServerNow returns PostgreSQL's current UTC timestamp so search commit
// watermarks remain strictly in PostgreSQL's clock domain.
func (r *PGRepository) SearchServerNow(ctx context.Context) (time.Time, error) {
	if err := r.ensurePool(); err != nil {
		return time.Time{}, err
	}
	return searchsync.SearchServerNow(ctx, r.pool)
}

// FetchSearchItemIDsUpdatedSince queries catalog_items whose search_updated_at
// is at or after since.
func (r *PGRepository) FetchSearchItemIDsUpdatedSince(
	ctx context.Context,
	since time.Time,
	limit int,
) (upsertIDs []int64, deleteIDs []int64, serverNow time.Time, err error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, time.Time{}, err
	}
	return searchsync.FetchSearchItemIDsUpdatedSince(ctx, r.pool, since, limit)
}

// FetchSearchItemRowsUpdatedPage keyset-paginates catalog_items in ascending
// (search_updated_at, id) order, returning per-row search_updated_at timestamps.
func (r *PGRepository) FetchSearchItemRowsUpdatedPage(
	ctx context.Context,
	afterUpdatedAt time.Time,
	afterItemID int64,
	limit int,
) ([]searchSweepRow, searchSweepCursor, time.Time, error) {
	if err := r.ensurePool(); err != nil {
		return nil, searchSweepCursor{}, time.Time{}, err
	}
	return searchsync.FetchSearchItemRowsUpdatedPage(ctx, r.pool, afterUpdatedAt, afterItemID, limit)
}

// FetchSearchItemIDsUpdatedPage keyset-paginates catalog_items in ascending
// (search_updated_at, id) order using catalog_items_search_updated_at_idx.
func (r *PGRepository) FetchSearchItemIDsUpdatedPage(
	ctx context.Context,
	afterUpdatedAt time.Time,
	afterItemID int64,
	limit int,
) ([]int64, []int64, searchSweepCursor, int, time.Time, error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, searchSweepCursor{}, 0, time.Time{}, err
	}
	return searchsync.FetchSearchItemIDsUpdatedPage(ctx, r.pool, afterUpdatedAt, afterItemID, limit)
}

// FetchSearchDocsWithTimestampsByItemIDs loads lean active search documents
// together with each item's search_updated_at timestamp for delta-indexed tracking.
func (r *PGRepository) FetchSearchDocsWithTimestampsByItemIDs(
	ctx context.Context,
	itemIDs []int64,
) ([]search.Document, map[int64]time.Time, []int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, nil, err
	}
	return searchsync.FetchSearchDocsWithTimestampsByItemIDs(ctx, r.pool, itemIDs)
}

// FetchSearchDocsByItemIDs loads lean active search documents for itemIDs
// and returns any IDs that are missing, soft-deleted, or belong to a deleted library.
func (r *PGRepository) FetchSearchDocsByItemIDs(
	ctx context.Context,
	itemIDs []int64,
) ([]search.Document, []int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, err
	}
	return searchsync.FetchSearchDocsByItemIDs(ctx, r.pool, itemIDs)
}

// FetchSearchDocsPage keyset-paginates active catalog items (id > afterItemID,
// optionally restricted to libraryID > 0) for cold rebuilds and library reindexing.
func (r *PGRepository) FetchSearchDocsPage(
	ctx context.Context,
	libraryID int64,
	afterItemID int64,
	limit int,
) ([]search.Document, int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, afterItemID, err
	}
	return searchsync.FetchSearchDocsPage(ctx, r.pool, libraryID, afterItemID, limit)
}

// ListActiveSearchLibraryIDs returns all active (non-deleted) library IDs in PostgreSQL.
func (r *PGRepository) ListActiveSearchLibraryIDs(ctx context.Context) ([]int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	return searchsync.ListActiveSearchLibraryIDs(ctx, r.pool)
}

func buildLoadItemSummariesByIDsQuery(access UserAccess, orderedIDs []int64) (string, []any, bool) {
	if len(orderedIDs) == 0 {
		return "", nil, false
	}
	var allowedLibs []int64
	if !access.AllLibraries {
		if len(access.AllowedLibraries) == 0 {
			return "", nil, false
		}
		allowedLibs = make([]int64, 0, len(access.AllowedLibraries))
		for id := range access.AllowedLibraries {
			allowedLibs = append(allowedLibs, id)
		}
	}

	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	idsArg := addArg(orderedIDs)

	conds := []string{
		"ci.deleted_at IS NULL",
		"l.deleted_at IS NULL",
	}
	if len(allowedLibs) > 0 {
		conds = append(conds, fmt.Sprintf("ci.library_id = ANY(%s::bigint[])", addArg(allowedLibs)))
	}
	if access.MaxParentalRating != nil {
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", addArg(*access.MaxParentalRating)))
	}
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", addArg(blockedTags)))
	}

	selectSQL := fmt.Sprintf(`
		WITH page AS (
			SELECT ci.id, u.rn
			FROM unnest(%s::bigint[]) WITH ORDINALITY AS u(id, rn)
			JOIN catalog_items ci ON ci.id = u.id
			JOIN libraries l ON l.id = ci.library_id
			WHERE %s
		),
		%s
		%s`,
		idsArg, strings.Join(conds, " AND "), pageDurationsCTE,
		buildPageItemWithUserTail(userArg, access.UserID > 0),
	)
	return selectSQL, args, true
}

// LoadItemSummariesByIDs hydrates fresh ItemSummary records with live UserState
// and container rollups in one single indexed PK query, preserving the exact
// input rank order of itemIDs while filtering deleted/unauthorized items.
func (r *PGRepository) LoadItemSummariesByIDs(ctx context.Context, access UserAccess, itemIDs []int64) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if len(itemIDs) == 0 {
		return nil, nil
	}

	seen := make(map[int64]struct{}, len(itemIDs))
	orderedIDs := make([]int64, 0, len(itemIDs))
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		orderedIDs = append(orderedIDs, id)
	}
	selectSQL, args, ok := buildLoadItemSummariesByIDsQuery(access, orderedIDs)
	if !ok {
		return nil, nil
	}

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: load item summaries by ids: %w", err)
	}
	defer rows.Close()

	items := make([]ItemSummary, 0, len(orderedIDs))
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan item summary by id: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate item summaries by id: %w", err)
	}
	return items, nil
}

const directUserStatesForSummariesSQL = `
	SELECT item_id, watched, position_ms, play_count, favorite, last_played_at
	FROM user_item_state
	WHERE user_id = $1 AND item_id = ANY($2::bigint[])`

const containerRollupsForSummariesSQL = `
	SELECT
		u.cid,
		COALESCE(cic.leaf_count, 0),
		COALESCE(ucs.watched_count, 0),
		ucs.last_played_at
	FROM unnest($2::bigint[], $3::bigint[]) AS u(cid, lid)
	JOIN libraries l ON l.id = u.lid
	LEFT JOIN catalog_container_counts cic
		ON cic.container_id = u.cid AND cic.scheme = l.default_ordering_scheme
	LEFT JOIN user_container_state ucs
		ON ucs.user_id = $1 AND ucs.container_id = u.cid AND ucs.scheme = l.default_ordering_scheme`

func queueUserStatesForSummariesBatch(batch *pgx.Batch, userID int64, items []ItemSummary) (queuedDirect bool, queuedContainers bool) {
	if userID <= 0 || len(items) == 0 {
		return false, false
	}
	allIDs := make([]int64, len(items))
	var containerIDs []int64
	var containerLibIDs []int64
	for i, it := range items {
		allIDs[i] = it.ID
		if it.Kind.IsContainer() {
			containerIDs = append(containerIDs, it.ID)
			containerLibIDs = append(containerLibIDs, it.LibraryID)
		}
	}
	batch.Queue(directUserStatesForSummariesSQL, userID, allIDs)
	queuedDirect = true
	if len(containerIDs) > 0 {
		batch.Queue(containerRollupsForSummariesSQL, userID, containerIDs, containerLibIDs)
		queuedContainers = true
	}
	return queuedDirect, queuedContainers
}

func readUserStatesForSummariesBatch(br pgx.BatchResults, items []ItemSummary, queuedDirect, queuedContainers bool) error {
	if !queuedDirect {
		return nil
	}
	states := make(map[int64]UserItemSummary)
	rows, err := br.Query()
	if err != nil {
		return fmt.Errorf("catalog: load direct user_item_state: %w", err)
	}
	for rows.Next() {
		var (
			id           int64
			st           UserItemSummary
			lastPlayedAt *time.Time
		)
		if err := rows.Scan(&id, &st.Watched, &st.PositionMS, &st.PlayCount, &st.Favorite, &lastPlayedAt); err != nil {
			rows.Close()
			return fmt.Errorf("catalog: scan direct user_item_state: %w", err)
		}
		if lastPlayedAt != nil {
			st.LastPlayedUnix = lastPlayedAt.UTC().UnixMilli()
		}
		states[id] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if queuedContainers {
		cRows, err := br.Query()
		if err != nil {
			return fmt.Errorf("catalog: load container rollup states: %w", err)
		}
		for cRows.Next() {
			var (
				cid          int64
				totalCnt     int32
				watchedCnt   int32
				lastPlayedAt *time.Time
			)
			if err := cRows.Scan(&cid, &totalCnt, &watchedCnt, &lastPlayedAt); err != nil {
				cRows.Close()
				return fmt.Errorf("catalog: scan container rollup state: %w", err)
			}
			st := states[cid]
			if totalCnt > 0 {
				st.Watched = watchedCnt >= totalCnt
				unplayed := totalCnt - watchedCnt
				if unplayed < 0 {
					unplayed = 0
				}
				st.UnplayedCount = unplayed
				pct := float32(watchedCnt) * 100.0 / float32(totalCnt)
				if pct > 100.0 {
					pct = 100.0
				}
				st.PlayedPercent = pct
			}
			if st.LastPlayedUnix == 0 && lastPlayedAt != nil {
				st.LastPlayedUnix = lastPlayedAt.UTC().UnixMilli()
			}
			states[cid] = st
		}
		cRows.Close()
		if err := cRows.Err(); err != nil {
			return err
		}
	}

	for i := range items {
		if st, ok := states[items[i].ID]; ok {
			items[i].UserState = st
		}
	}
	return nil
}

// LoadUserStatesForSummaries overlays live per-user playstate and container progress
// onto pre-hydrated ItemSummary slices (used by cached static Home Latest and
// Recommendations shelves) in a single pipelined pgx.Batch round-trip.
func (r *PGRepository) LoadUserStatesForSummaries(ctx context.Context, userID int64, items []ItemSummary) error {
	if userID <= 0 || len(items) == 0 {
		return nil
	}
	if err := r.ensurePool(); err != nil {
		return err
	}
	batch := &pgx.Batch{}
	queuedDirect, queuedContainers := queueUserStatesForSummariesBatch(batch, userID, items)
	br := r.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()
	if err := readUserStatesForSummariesBatch(br, items, queuedDirect, queuedContainers); err != nil {
		return err
	}
	return br.Close()
}
