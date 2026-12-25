package catalog

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/platform/search"
)

var (
	_ SearchStore                 = (*PGRepository)(nil)
	_ searchClockStore            = (*PGRepository)(nil)
	_ pagedSearchSweepStore       = (*PGRepository)(nil)
	_ timestampedSearchDocStore   = (*PGRepository)(nil)
	_ timestampedSearchSweepStore = (*PGRepository)(nil)
)

const searchDocSelectColsSQL = `
	ci.id,
	ci.library_id,
	ci.kind,
	ci.title,
	COALESCE(ci.original_title, ''),
	COALESCE(ci.parental_rating, 0),
	ci.genres,
	ci.tags,
	COALESCE(ent.entity_names, '{}'::text[])
`

// Page live items before evaluating entity projections.
// The library check must precede LIMIT: otherwise a page of deleted libraries
// could look like the end of the catalog and truncate the cold rebuild.
// Entities are aggregated once per page in a batched CTE rather than a per-row
// LATERAL subquery.
const searchDocPageSQL = `WITH page AS MATERIALIZED (
	SELECT c.id, c.library_id, c.kind, c.title, c.original_title, c.parental_rating, c.genres, c.tags
	FROM catalog_items c
	JOIN libraries l ON l.id = c.library_id AND l.deleted_at IS NULL
	WHERE c.deleted_at IS NULL AND `

const searchDocProjectionSQL = `
),
ents AS (
	SELECT ie.item_id, ARRAY_AGG(DISTINCT e.name) AS entity_names
	FROM item_entities ie
	JOIN entities e ON e.id = ie.entity_id
	WHERE ie.item_id IN (SELECT id FROM page)
	GROUP BY ie.item_id
)
SELECT ` + searchDocSelectColsSQL + `
FROM page ci
LEFT JOIN ents ent ON ent.item_id = ci.id
ORDER BY ci.id ASC`

const searchDocsByIDsSQL = searchDocPageSQL + `c.id = ANY($1::bigint[])` + searchDocProjectionSQL
const searchDocsPageAllSQL = searchDocPageSQL + `c.id > $1 ORDER BY c.id LIMIT $2` + searchDocProjectionSQL
const searchDocsPageByLibrarySQL = searchDocPageSQL + `c.library_id = $1 AND c.id > $2 ORDER BY c.id LIMIT $3` + searchDocProjectionSQL

const searchDocsWithTimestampsByIDsSQL = `WITH page AS MATERIALIZED (
	SELECT c.id, c.library_id, c.kind, c.title, c.original_title, c.parental_rating, c.genres, c.tags, c.search_updated_at
	FROM catalog_items c
	JOIN libraries l ON l.id = c.library_id AND l.deleted_at IS NULL
	WHERE c.deleted_at IS NULL AND c.id = ANY($1::bigint[])
),
ents AS (
	SELECT ie.item_id, ARRAY_AGG(DISTINCT e.name) AS entity_names
	FROM item_entities ie
	JOIN entities e ON e.id = ie.entity_id
	WHERE ie.item_id IN (SELECT id FROM page)
	GROUP BY ie.item_id
)
SELECT ` + searchDocSelectColsSQL + `, ci.search_updated_at
FROM page ci
LEFT JOIN ents ent ON ent.item_id = ci.id
ORDER BY ci.id ASC`

func scanSearchDocument(rows pgx.Rows) (search.Document, error) {
	var doc search.Document
	if err := rows.Scan(
		&doc.ItemID,
		&doc.LibraryID,
		&doc.Kind,
		&doc.Title,
		&doc.OriginalTitle,
		&doc.ParentalRating,
		&doc.Genres,
		&doc.Tags,
		&doc.EntityNames,
	); err != nil {
		return search.Document{}, err
	}
	return doc, nil
}

// SearchServerNow returns PostgreSQL's current UTC timestamp so Tantivy commit
// watermarks remain strictly in PostgreSQL's clock domain.
func (r *PGRepository) SearchServerNow(ctx context.Context) (time.Time, error) {
	if err := r.ensurePool(); err != nil {
		return time.Time{}, err
	}
	var serverNow time.Time
	if err := r.pool.QueryRow(ctx, `SELECT now()`).Scan(&serverNow); err != nil {
		return time.Time{}, fmt.Errorf("catalog: fetch pg now for search sync: %w", err)
	}
	return serverNow.UTC(), nil
}

// FetchSearchItemIDsUpdatedSince queries catalog_items whose search_updated_at
// is at or after since (used by the startup and periodic 5-minute safety-net
// sweep with a 10s overlap window). Returns active IDs to upsert, soft-deleted
// IDs to delete, and PostgreSQL's current server timestamp.
func (r *PGRepository) FetchSearchItemIDsUpdatedSince(
	ctx context.Context,
	since time.Time,
	limit int,
) (upsertIDs []int64, deleteIDs []int64, serverNow time.Time, err error) {
	serverNow, err = r.SearchServerNow(ctx)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	var rows pgx.Rows
	if limit > 0 {
		rows, err = r.pool.Query(ctx, `
			SELECT ci.id, (ci.deleted_at IS NOT NULL OR l.deleted_at IS NOT NULL) AS is_deleted
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id
			WHERE ci.search_updated_at >= $1
			ORDER BY ci.search_updated_at ASC, ci.id ASC
			LIMIT $2`,
			since.UTC(), limit,
		)
	} else {
		rows, err = r.pool.Query(ctx, `
			SELECT ci.id, (ci.deleted_at IS NOT NULL OR l.deleted_at IS NOT NULL) AS is_deleted
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id
			WHERE ci.search_updated_at >= $1
			ORDER BY ci.search_updated_at ASC, ci.id ASC`,
			since.UTC(),
		)
	}
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("catalog: fetch search items updated since %s: %w", since.UTC().Format(time.RFC3339), err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id        int64
			isDeleted bool
		)
		if err := rows.Scan(&id, &isDeleted); err != nil {
			return nil, nil, time.Time{}, fmt.Errorf("catalog: scan updated search item: %w", err)
		}
		if isDeleted {
			deleteIDs = append(deleteIDs, id)
		} else {
			upsertIDs = append(upsertIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("catalog: iterate updated search items: %w", err)
	}
	return upsertIDs, deleteIDs, serverNow.UTC(), nil
}

// FetchSearchItemRowsUpdatedPage keyset-paginates catalog_items in ascending
// (search_updated_at, id) order, returning per-row search_updated_at timestamps
// so SearchSyncer can skip items already indexed via EnqueueDelta.
func (r *PGRepository) FetchSearchItemRowsUpdatedPage(
	ctx context.Context,
	afterUpdatedAt time.Time,
	afterItemID int64,
	limit int,
) (out []searchSweepRow, nextCursor searchSweepCursor, serverNow time.Time, err error) {
	if limit <= 0 {
		limit = defaultSearchSweepPageSize
	}
	serverNow, err = r.SearchServerNow(ctx)
	if err != nil {
		return nil, searchSweepCursor{}, time.Time{}, err
	}
	rows, err := r.pool.Query(ctx, `
		SELECT ci.id, ci.search_updated_at, (ci.deleted_at IS NOT NULL OR l.deleted_at IS NOT NULL) AS is_deleted
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		WHERE (ci.search_updated_at, ci.id) > ($1, $2)
		ORDER BY ci.search_updated_at ASC, ci.id ASC
		LIMIT $3`,
		afterUpdatedAt.UTC(), afterItemID, limit,
	)
	if err != nil {
		return nil, searchSweepCursor{}, time.Time{}, fmt.Errorf(
			"catalog: fetch search items updated page after (%s, %d): %w",
			afterUpdatedAt.UTC().Format(time.RFC3339), afterItemID, err,
		)
	}
	defer rows.Close()

	nextCursor = searchSweepCursor{
		UpdatedAt: afterUpdatedAt.UTC(),
		ItemID:    afterItemID,
	}
	for rows.Next() {
		var row searchSweepRow
		if err := rows.Scan(&row.ItemID, &row.UpdatedAt, &row.Deleted); err != nil {
			return nil, searchSweepCursor{}, time.Time{}, fmt.Errorf("catalog: scan updated search item page: %w", err)
		}
		row.UpdatedAt = row.UpdatedAt.UTC()
		nextCursor = searchSweepCursor{
			UpdatedAt: row.UpdatedAt,
			ItemID:    row.ItemID,
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, searchSweepCursor{}, time.Time{}, fmt.Errorf("catalog: iterate updated search item page: %w", err)
	}
	return out, nextCursor, serverNow.UTC(), nil
}

// FetchSearchItemIDsUpdatedPage keyset-paginates catalog_items in ascending
// (search_updated_at, id) order using catalog_items_search_updated_at_idx so
// large bulk scans stay strictly bounded per query.
func (r *PGRepository) FetchSearchItemIDsUpdatedPage(
	ctx context.Context,
	afterUpdatedAt time.Time,
	afterItemID int64,
	limit int,
) (upsertIDs []int64, deleteIDs []int64, nextCursor searchSweepCursor, rowCount int, serverNow time.Time, err error) {
	rows, nextCursor, serverNow, err := r.FetchSearchItemRowsUpdatedPage(ctx, afterUpdatedAt, afterItemID, limit)
	if err != nil {
		return nil, nil, searchSweepCursor{}, 0, time.Time{}, err
	}
	for _, row := range rows {
		if row.Deleted {
			deleteIDs = append(deleteIDs, row.ItemID)
		} else {
			upsertIDs = append(upsertIDs, row.ItemID)
		}
	}
	return upsertIDs, deleteIDs, nextCursor, len(rows), serverNow, nil
}

// FetchSearchDocsWithTimestampsByItemIDs loads lean active search documents
// together with each item's search_updated_at timestamp for delta-indexed tracking.
func (r *PGRepository) FetchSearchDocsWithTimestampsByItemIDs(
	ctx context.Context,
	itemIDs []int64,
) (docs []search.Document, updatedAt map[int64]time.Time, missingIDs []int64, err error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, nil, err
	}
	if len(itemIDs) == 0 {
		return nil, nil, nil, nil
	}
	rows, err := r.pool.Query(ctx, searchDocsWithTimestampsByIDsSQL, itemIDs)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("catalog: fetch search docs with timestamps by ids: %w", err)
	}
	defer rows.Close()

	updatedAt = make(map[int64]time.Time, len(itemIDs))
	for rows.Next() {
		var (
			doc search.Document
			ts  time.Time
		)
		if err := rows.Scan(
			&doc.ItemID,
			&doc.LibraryID,
			&doc.Kind,
			&doc.Title,
			&doc.OriginalTitle,
			&doc.ParentalRating,
			&doc.Genres,
			&doc.Tags,
			&doc.EntityNames,
			&ts,
		); err != nil {
			return nil, nil, nil, fmt.Errorf("catalog: scan search doc with timestamp by id: %w", err)
		}
		updatedAt[doc.ItemID] = ts.UTC()
		if docs == nil {
			docs = make([]search.Document, 0, min(len(itemIDs), 2000))
		}
		docs = append(docs, doc)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("catalog: iterate search docs with timestamps by id: %w", err)
	}

	for _, id := range itemIDs {
		if id > 0 {
			if _, ok := updatedAt[id]; !ok {
				missingIDs = append(missingIDs, id)
			}
		}
	}
	return docs, updatedAt, missingIDs, nil
}

// FetchSearchDocsByItemIDs loads lean active Tantivy search documents for itemIDs
// and returns any IDs that are missing, soft-deleted, or belong to a deleted library.
func (r *PGRepository) FetchSearchDocsByItemIDs(
	ctx context.Context,
	itemIDs []int64,
) (docs []search.Document, missingIDs []int64, err error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, err
	}
	if len(itemIDs) == 0 {
		return nil, nil, nil
	}
	rows, err := r.pool.Query(ctx, searchDocsByIDsSQL, itemIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("catalog: fetch search docs by ids: %w", err)
	}
	defer rows.Close()

	found := make(map[int64]struct{}, len(itemIDs))
	for rows.Next() {
		doc, err := scanSearchDocument(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("catalog: scan search doc by id: %w", err)
		}
		found[doc.ItemID] = struct{}{}
		if docs == nil {
			docs = make([]search.Document, 0, min(len(itemIDs), 2000))
		}
		docs = append(docs, doc)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("catalog: iterate search docs by id: %w", err)
	}

	for _, id := range itemIDs {
		if id > 0 {
			if _, ok := found[id]; !ok {
				missingIDs = append(missingIDs, id)
			}
		}
	}
	return docs, missingIDs, nil
}

// FetchSearchDocsPage keyset-paginates active catalog items (id > afterItemID,
// optionally restricted to libraryID > 0) for cold rebuilds and library reindexing.
func (r *PGRepository) FetchSearchDocsPage(
	ctx context.Context,
	libraryID int64,
	afterItemID int64,
	limit int,
) (docs []search.Document, maxItemID int64, err error) {
	if err := r.ensurePool(); err != nil {
		return nil, afterItemID, err
	}
	if limit <= 0 {
		limit = 1000
	}

	var rows pgx.Rows
	if libraryID > 0 {
		rows, err = r.pool.Query(ctx, searchDocsPageByLibrarySQL, libraryID, afterItemID, limit)
	} else {
		rows, err = r.pool.Query(ctx, searchDocsPageAllSQL, afterItemID, limit)
	}
	if err != nil {
		return nil, afterItemID, fmt.Errorf("catalog: fetch search docs page (lib=%d after=%d): %w", libraryID, afterItemID, err)
	}
	defer rows.Close()

	maxItemID = afterItemID
	for rows.Next() {
		doc, err := scanSearchDocument(rows)
		if err != nil {
			return nil, maxItemID, fmt.Errorf("catalog: scan search docs page: %w", err)
		}
		if doc.ItemID > maxItemID {
			maxItemID = doc.ItemID
		}
		if docs == nil {
			docs = make([]search.Document, 0, min(limit, 2000))
		}
		docs = append(docs, doc)
	}
	if err := rows.Err(); err != nil {
		return nil, maxItemID, fmt.Errorf("catalog: iterate search docs page: %w", err)
	}
	return docs, maxItemID, nil
}

// ListActiveSearchLibraryIDs returns all active (non-deleted) library IDs in PostgreSQL.
func (r *PGRepository) ListActiveSearchLibraryIDs(ctx context.Context) ([]int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	rows, err := r.pool.Query(ctx, `SELECT id FROM libraries WHERE deleted_at IS NULL ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("catalog: list active search library ids: %w", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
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
