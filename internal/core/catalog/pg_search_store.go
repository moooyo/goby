package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/moooyo/goby/internal/platform/search"
)

var _ SearchStore = (*PGRepository)(nil)

const searchDocSelectSQL = `
SELECT
	ci.id,
	ci.library_id,
	ci.kind,
	ci.title,
	ci.sort_title,
	COALESCE(ci.original_title, ''),
	COALESCE(ci.release_year, 0),
	ci.premiere_date,
	ci.added_at,
	COALESCE(ci.community_rating, 0),
	COALESCE(ci.parental_rating, 0),
	COALESCE(cm.genres, '{}'::text[]),
	COALESCE(cm.tags, '{}'::text[]),
	COALESCE(ent.entity_ids, '{}'::bigint[]),
	COALESCE(ent.entity_names, '{}'::text[]),
	COALESCE(vid.codecs, '{}'::text[]),
	COALESCE(vid.max_height, 0)
FROM catalog_items ci
LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
LEFT JOIN LATERAL (
	SELECT
		ARRAY_AGG(DISTINCT ie.entity_id) AS entity_ids,
		ARRAY_AGG(DISTINCT e.name) AS entity_names
	FROM item_entities ie
	JOIN entities e ON e.id = ie.entity_id
	WHERE ie.item_id = ci.id
) ent ON TRUE
LEFT JOIN LATERAL (
	SELECT
		ARRAY_AGG(DISTINCT lower(ms.codec)) FILTER (WHERE ms.codec IS NOT NULL AND ms.codec <> '') AS codecs,
		COALESCE(MAX(ms.height), 0)::integer AS max_height
	FROM media_versions mv
	JOIN media_assets ma ON ma.version_id = mv.id AND ma.status = 'active'
	JOIN media_streams ms ON ms.asset_id = ma.id AND ms.kind = 'video'
	WHERE mv.item_id = ci.id
) vid ON TRUE
`

func scanSearchDocument(rows rowScanner) (search.Document, error) {
	var (
		doc      search.Document
		premiere sql.NullTime
		addedAt  time.Time
		rating   float64
	)
	if err := rows.Scan(
		&doc.ItemID,
		&doc.LibraryID,
		&doc.Kind,
		&doc.Title,
		&doc.SortTitle,
		&doc.OriginalTitle,
		&doc.ReleaseYear,
		&premiere,
		&addedAt,
		&rating,
		&doc.ParentalRating,
		&doc.Genres,
		&doc.Tags,
		&doc.EntityIDs,
		&doc.EntityNames,
		&doc.VideoCodecs,
		&doc.MaxHeight,
	); err != nil {
		return search.Document{}, err
	}
	if premiere.Valid {
		doc.PremiereDay = premiere.Time.UTC().Unix() / 86400
	}
	doc.AddedAtMS = addedAt.UTC().UnixMilli()
	doc.CommunityRating = float32(rating)
	return doc, nil
}

// FetchSearchDocsBatch streams active catalog documents in keyset order for cold Tantivy rebuilds.
func (r *PGRepository) FetchSearchDocsBatch(ctx context.Context, afterID int64, limit int) ([]search.Document, int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, afterID, err
	}
	if limit <= 0 {
		limit = 1000
	}
	rows, err := r.pool.Query(ctx,
		searchDocSelectSQL+`
WHERE ci.deleted_at IS NULL AND ci.id > $1
ORDER BY ci.id ASC
LIMIT $2`,
		afterID, limit,
	)
	if err != nil {
		return nil, afterID, fmt.Errorf("catalog: fetch search docs batch: %w", err)
	}
	defer rows.Close()

	docs := make([]search.Document, 0, limit)
	lastID := afterID
	for rows.Next() {
		doc, err := scanSearchDocument(rows)
		if err != nil {
			return nil, lastID, fmt.Errorf("catalog: scan search doc: %w", err)
		}
		lastID = doc.ItemID
		docs = append(docs, doc)
	}
	if err := rows.Err(); err != nil {
		return nil, lastID, fmt.Errorf("catalog: iterate search docs batch: %w", err)
	}
	return docs, lastID, nil
}

// FetchSearchDocsByLibrary streams active catalog documents for a single library.
func (r *PGRepository) FetchSearchDocsByLibrary(ctx context.Context, libraryID int64, afterID int64, limit int) ([]search.Document, int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, afterID, err
	}
	if limit <= 0 {
		limit = 1000
	}
	rows, err := r.pool.Query(ctx,
		searchDocSelectSQL+`
WHERE ci.deleted_at IS NULL AND ci.library_id = $1 AND ci.id > $2
ORDER BY ci.id ASC
LIMIT $3`,
		libraryID, afterID, limit,
	)
	if err != nil {
		return nil, afterID, fmt.Errorf("catalog: fetch search docs for library %d: %w", libraryID, err)
	}
	defer rows.Close()

	docs := make([]search.Document, 0, limit)
	lastID := afterID
	for rows.Next() {
		doc, err := scanSearchDocument(rows)
		if err != nil {
			return nil, lastID, fmt.Errorf("catalog: scan library search doc: %w", err)
		}
		lastID = doc.ItemID
		docs = append(docs, doc)
	}
	if err := rows.Err(); err != nil {
		return nil, lastID, fmt.Errorf("catalog: iterate library search docs: %w", err)
	}
	return docs, lastID, nil
}

// FetchSearchDocsByIDs returns active documents for itemIDs and lists any requested IDs
// that are soft-deleted or absent so the search engine removes them.
func (r *PGRepository) FetchSearchDocsByIDs(ctx context.Context, itemIDs []int64) ([]search.Document, []int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, err
	}
	if len(itemIDs) == 0 {
		return nil, nil, nil
	}
	rows, err := r.pool.Query(ctx,
		searchDocSelectSQL+`
WHERE ci.deleted_at IS NULL AND ci.id = ANY($1::bigint[])
ORDER BY ci.id ASC`,
		itemIDs,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("catalog: fetch search docs by ids: %w", err)
	}
	defer rows.Close()

	docs := make([]search.Document, 0, len(itemIDs))
	found := make(map[int64]struct{}, len(itemIDs))
	for rows.Next() {
		doc, err := scanSearchDocument(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("catalog: scan search doc by id: %w", err)
		}
		found[doc.ItemID] = struct{}{}
		docs = append(docs, doc)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("catalog: iterate search docs by ids: %w", err)
	}
	var deleted []int64
	for _, id := range itemIDs {
		if _, ok := found[id]; !ok {
			deleted = append(deleted, id)
		}
	}
	return docs, deleted, nil
}

// HydrateItemSummariesByIDs hydrates an ordered page of item IDs (typically <= 100)
// in a single PostgreSQL 17 query with durations, UserState, and container rollups,
// preserving the exact ordering returned by SearchEngine.
func (r *PGRepository) HydrateItemSummariesByIDs(ctx context.Context, userID int64, orderedIDs []int64) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if len(orderedIDs) == 0 {
		return nil, nil
	}
	q := `WITH page AS (
		SELECT u.id, u.ord AS rn
		FROM unnest($1::bigint[]) WITH ORDINALITY AS u(id, ord)
	),
	` + pageDurationsCTE + `
	` + buildPageItemWithUserTail("$2", true)

	rows, err := r.pool.Query(ctx, q, orderedIDs, userID)
	if err != nil {
		return nil, fmt.Errorf("catalog: hydrate item summaries by ids: %w", err)
	}
	defer rows.Close()

	items := make([]ItemSummary, 0, len(orderedIDs))
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan hydrated item summary: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate hydrated item summaries: %w", err)
	}
	return items, nil
}

// FetchUserWatchedItemIDs returns the sparse set of item IDs marked watched by userID
// within libraryIDs (including container items fully watched via user_container_state).
func (r *PGRepository) FetchUserWatchedItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if userID <= 0 || len(libraryIDs) == 0 {
		return nil, nil
	}
	const q = `
		SELECT uis.item_id
		FROM user_item_state uis
		JOIN catalog_items ci ON ci.id = uis.item_id
		WHERE uis.user_id = $1
		  AND uis.watched
		  AND ci.deleted_at IS NULL
		  AND ci.library_id = ANY($2::bigint[])
		UNION
		SELECT ucs.container_id
		FROM user_container_state ucs
		JOIN catalog_items ci ON ci.id = ucs.container_id
		JOIN libraries l ON l.id = ci.library_id
		JOIN container_item_counts cic
		  ON cic.container_id = ci.id
		 AND cic.scheme = l.default_ordering_scheme
		WHERE ucs.user_id = $1
		  AND ucs.scheme = l.default_ordering_scheme
		  AND cic.total_count > 0
		  AND ucs.watched_count >= cic.total_count
		  AND ci.deleted_at IS NULL
		  AND ci.library_id = ANY($2::bigint[])
	`
	rows, err := r.pool.Query(ctx, q, userID, libraryIDs)
	if err != nil {
		return nil, fmt.Errorf("catalog: fetch user watched ids: %w", err)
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

// FetchUserFavoriteItemIDs returns the sparse set of item IDs favorited by userID within libraryIDs.
func (r *PGRepository) FetchUserFavoriteItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if userID <= 0 || len(libraryIDs) == 0 {
		return nil, nil
	}
	const q = `
		SELECT uis.item_id
		FROM user_item_state uis
		JOIN catalog_items ci ON ci.id = uis.item_id
		WHERE uis.user_id = $1
		  AND uis.favorite
		  AND ci.deleted_at IS NULL
		  AND ci.library_id = ANY($2::bigint[])
	`
	rows, err := r.pool.Query(ctx, q, userID, libraryIDs)
	if err != nil {
		return nil, fmt.Errorf("catalog: fetch user favorite ids: %w", err)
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
