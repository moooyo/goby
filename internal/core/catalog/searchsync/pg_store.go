package searchsync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/search"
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

// Exported SQL constants for catalog search-projection contract tests.
const (
	SearchDocsByIDsSQL         = searchDocPageSQL + `c.id = ANY($1::bigint[])` + searchDocProjectionSQL
	SearchDocsPageAllSQL       = searchDocPageSQL + `c.id > $1 ORDER BY c.id LIMIT $2` + searchDocProjectionSQL
	SearchDocsPageByLibrarySQL = searchDocPageSQL + `c.library_id = $1 AND c.id > $2 ORDER BY c.id LIMIT $3` + searchDocProjectionSQL
)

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

// SearchServerNow returns PostgreSQL's current UTC timestamp so search commit
// watermarks remain strictly in PostgreSQL's clock domain.
func SearchServerNow(ctx context.Context, pool *pgxpool.Pool) (time.Time, error) {
	if pool == nil {
		return time.Time{}, errors.New("catalog: nil pg pool")
	}
	var serverNow time.Time
	if err := pool.QueryRow(ctx, `SELECT now()`).Scan(&serverNow); err != nil {
		return time.Time{}, fmt.Errorf("catalog: fetch pg now for search sync: %w", err)
	}
	return serverNow.UTC(), nil
}

// FetchSearchItemIDsUpdatedSince queries catalog_items whose search_updated_at
// is at or after since, pipelining SELECT now() and the scan in 1 network RTT.
func FetchSearchItemIDsUpdatedSince(
	ctx context.Context,
	pool *pgxpool.Pool,
	since time.Time,
	limit int,
) (upsertIDs []int64, deleteIDs []int64, serverNow time.Time, err error) {
	if pool == nil {
		return nil, nil, time.Time{}, errors.New("catalog: nil pg pool")
	}
	batch := &pgx.Batch{}
	batch.Queue(`SELECT now()`)
	if limit > 0 {
		batch.Queue(`
			SELECT ci.id, (ci.deleted_at IS NOT NULL OR l.deleted_at IS NOT NULL) AS is_deleted
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id
			WHERE ci.search_updated_at >= $1
			ORDER BY ci.search_updated_at ASC, ci.id ASC
			LIMIT $2`,
			since.UTC(), limit,
		)
	} else {
		batch.Queue(`
			SELECT ci.id, (ci.deleted_at IS NOT NULL OR l.deleted_at IS NOT NULL) AS is_deleted
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id
			WHERE ci.search_updated_at >= $1
			ORDER BY ci.search_updated_at ASC, ci.id ASC`,
			since.UTC(),
		)
	}
	br := pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	if err := br.QueryRow().Scan(&serverNow); err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("catalog: fetch pg now for search sync: %w", err)
	}
	rows, err := br.Query()
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("catalog: fetch search items updated since %s: %w", since.UTC().Format(time.RFC3339), err)
	}
	for rows.Next() {
		var (
			id        int64
			isDeleted bool
		)
		if err := rows.Scan(&id, &isDeleted); err != nil {
			rows.Close()
			return nil, nil, time.Time{}, fmt.Errorf("catalog: scan updated search item: %w", err)
		}
		if isDeleted {
			deleteIDs = append(deleteIDs, id)
		} else {
			upsertIDs = append(upsertIDs, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("catalog: iterate updated search items: %w", err)
	}
	if err := br.Close(); err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("catalog: close search items updated since batch: %w", err)
	}
	return upsertIDs, deleteIDs, serverNow.UTC(), nil
}

// FetchSearchItemRowsUpdatedPage keyset-paginates catalog_items in ascending
// (search_updated_at, id) order, pipelining SELECT now() and the keyset scan
// into a single PostgreSQL round-trip so idle 5-minute sweeps consume 1 RTT.
func FetchSearchItemRowsUpdatedPage(
	ctx context.Context,
	pool *pgxpool.Pool,
	afterUpdatedAt time.Time,
	afterItemID int64,
	limit int,
) (out []SweepRow, nextCursor SweepCursor, serverNow time.Time, err error) {
	if pool == nil {
		return nil, SweepCursor{}, time.Time{}, errors.New("catalog: nil pg pool")
	}
	if limit <= 0 {
		limit = DefaultSweepPageSize
	}
	batch := &pgx.Batch{}
	batch.Queue(`SELECT now()`)
	batch.Queue(`
		SELECT ci.id, ci.search_updated_at, (ci.deleted_at IS NOT NULL OR l.deleted_at IS NOT NULL) AS is_deleted
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		WHERE (ci.search_updated_at, ci.id) > ($1, $2)
		ORDER BY ci.search_updated_at ASC, ci.id ASC
		LIMIT $3`,
		afterUpdatedAt.UTC(), afterItemID, limit,
	)
	br := pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	if err := br.QueryRow().Scan(&serverNow); err != nil {
		return nil, SweepCursor{}, time.Time{}, fmt.Errorf("catalog: fetch pg now for search sync: %w", err)
	}
	rows, err := br.Query()
	if err != nil {
		return nil, SweepCursor{}, time.Time{}, fmt.Errorf(
			"catalog: fetch search items updated page after (%s, %d): %w",
			afterUpdatedAt.UTC().Format(time.RFC3339), afterItemID, err,
		)
	}

	nextCursor = SweepCursor{
		UpdatedAt: afterUpdatedAt.UTC(),
		ItemID:    afterItemID,
	}
	for rows.Next() {
		var row SweepRow
		if err := rows.Scan(&row.ItemID, &row.UpdatedAt, &row.Deleted); err != nil {
			rows.Close()
			return nil, SweepCursor{}, time.Time{}, fmt.Errorf("catalog: scan updated search item page: %w", err)
		}
		row.UpdatedAt = row.UpdatedAt.UTC()
		nextCursor = SweepCursor{
			UpdatedAt: row.UpdatedAt,
			ItemID:    row.ItemID,
		}
		out = append(out, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, SweepCursor{}, time.Time{}, fmt.Errorf("catalog: iterate updated search item page: %w", err)
	}
	if err := br.Close(); err != nil {
		return nil, SweepCursor{}, time.Time{}, fmt.Errorf("catalog: close updated search item page batch: %w", err)
	}
	return out, nextCursor, serverNow.UTC(), nil
}

// FetchSearchItemIDsUpdatedPage keyset-paginates catalog_items in ascending
// (search_updated_at, id) order using catalog_items_search_updated_at_idx.
func FetchSearchItemIDsUpdatedPage(
	ctx context.Context,
	pool *pgxpool.Pool,
	afterUpdatedAt time.Time,
	afterItemID int64,
	limit int,
) (upsertIDs []int64, deleteIDs []int64, nextCursor SweepCursor, rowCount int, serverNow time.Time, err error) {
	rows, nextCursor, serverNow, err := FetchSearchItemRowsUpdatedPage(ctx, pool, afterUpdatedAt, afterItemID, limit)
	if err != nil {
		return nil, nil, SweepCursor{}, 0, time.Time{}, err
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
func FetchSearchDocsWithTimestampsByItemIDs(
	ctx context.Context,
	pool *pgxpool.Pool,
	itemIDs []int64,
) (docs []search.Document, updatedAt map[int64]time.Time, missingIDs []int64, err error) {
	if pool == nil {
		return nil, nil, nil, errors.New("catalog: nil pg pool")
	}
	if len(itemIDs) == 0 {
		return nil, nil, nil, nil
	}
	rows, err := pool.Query(ctx, searchDocsWithTimestampsByIDsSQL, itemIDs)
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

// FetchSearchDocsByItemIDs loads lean active search documents for itemIDs
// and returns any IDs that are missing, soft-deleted, or belong to a deleted library.
func FetchSearchDocsByItemIDs(
	ctx context.Context,
	pool *pgxpool.Pool,
	itemIDs []int64,
) (docs []search.Document, missingIDs []int64, err error) {
	if pool == nil {
		return nil, nil, errors.New("catalog: nil pg pool")
	}
	if len(itemIDs) == 0 {
		return nil, nil, nil
	}
	rows, err := pool.Query(ctx, SearchDocsByIDsSQL, itemIDs)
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
func FetchSearchDocsPage(
	ctx context.Context,
	pool *pgxpool.Pool,
	libraryID int64,
	afterItemID int64,
	limit int,
) (docs []search.Document, maxItemID int64, err error) {
	if pool == nil {
		return nil, afterItemID, errors.New("catalog: nil pg pool")
	}
	if limit <= 0 {
		limit = 1000
	}

	var rows pgx.Rows
	if libraryID > 0 {
		rows, err = pool.Query(ctx, SearchDocsPageByLibrarySQL, libraryID, afterItemID, limit)
	} else {
		rows, err = pool.Query(ctx, SearchDocsPageAllSQL, afterItemID, limit)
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
func ListActiveSearchLibraryIDs(ctx context.Context, pool *pgxpool.Pool) ([]int64, error) {
	if pool == nil {
		return nil, errors.New("catalog: nil pg pool")
	}
	rows, err := pool.Query(ctx, `SELECT id FROM libraries WHERE deleted_at IS NULL ORDER BY id ASC`)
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
