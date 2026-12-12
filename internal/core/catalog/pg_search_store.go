package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/platform/search"
)

var _ SearchStore = (*PGRepository)(nil)

const searchDocFromJoinsSQL = `
FROM catalog_items ci
JOIN libraries l ON l.id = ci.library_id
LEFT JOIN catalog_orderings co
	ON co.item_id = ci.id
   AND co.scheme = COALESCE(NULLIF(l.default_ordering_scheme, ''), 'aired')
LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
LEFT JOIN LATERAL (
	SELECT vps.duration_ms
	FROM v_version_playable_summary vps
	WHERE vps.item_id = ci.id
	ORDER BY vps.is_default DESC, vps.version_id ASC
	LIMIT 1
) dur ON TRUE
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

const searchDocSelectColsSQL = `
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
	COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
	COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
	COALESCE(dur.duration_ms, 0) AS duration_ms,
	COALESCE(co.series_id, 0) AS series_id,
	COALESCE(co.parent_id, 0) AS parent_id,
	COALESCE(co.group_num, 0) AS group_num,
	COALESCE(co.item_num, 0) AS item_num,
	COALESCE(cm.genres, '{}'::text[]),
	COALESCE(cm.tags, '{}'::text[]),
	COALESCE(ent.entity_ids, '{}'::bigint[]),
	COALESCE(ent.entity_names, '{}'::text[]),
	COALESCE(vid.codecs, '{}'::text[]),
	COALESCE(vid.max_height, 0)
`

const searchDocsByIDsSQL = `SELECT ` + searchDocSelectColsSQL + searchDocFromJoinsSQL + `
WHERE ci.id = ANY($1::bigint[])
  AND ci.deleted_at IS NULL
  AND l.deleted_at IS NULL
ORDER BY ci.id ASC
`

const searchDocsPageAllSQL = `SELECT ` + searchDocSelectColsSQL + searchDocFromJoinsSQL + `
WHERE ci.id > $1
  AND ci.deleted_at IS NULL
  AND l.deleted_at IS NULL
ORDER BY ci.id ASC
LIMIT $2
`

const searchDocsPageByLibrarySQL = `SELECT ` + searchDocSelectColsSQL + searchDocFromJoinsSQL + `
WHERE ci.library_id = $1
  AND ci.id > $2
  AND ci.deleted_at IS NULL
  AND l.deleted_at IS NULL
ORDER BY ci.id ASC
LIMIT $3
`

const searchDeltaSelectSQL = `SELECT ci.search_seq, (ci.deleted_at IS NOT NULL) AS is_deleted, ` +
	searchDocSelectColsSQL + searchDocFromJoinsSQL + `
WHERE ci.search_seq > $1
ORDER BY ci.search_seq ASC
LIMIT $2
`

func floorDivInt64(a, b int64) int64 {
	q := a / b
	if a < 0 && a%b != 0 {
		q--
	}
	return q
}

func scanSearchDocument(rows pgx.Rows) (search.Document, error) {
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
		&doc.PosterBlobKey,
		&doc.BackdropBlobKey,
		&doc.DurationMS,
		&doc.SeriesID,
		&doc.ParentID,
		&doc.GroupNum,
		&doc.ItemNum,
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
		doc.PremiereDate = premiere.Time.UTC().Format("2006-01-02")
		day := floorDivInt64(premiere.Time.UTC().Unix(), 86400)
		doc.PremiereDay = &day
	}
	doc.AddedAtMS = addedAt.UTC().UnixMilli()
	doc.CommunityRating = float32(rating)
	return doc, nil
}

// SafeSearchOutboxWatermark returns the highest (txid, seq) cursor in
// search_outbox whose producing transaction is strictly behind the current MVCC
// visibility fence (txid < pg_snapshot_xmin(pg_current_snapshot())). Taking this
// watermark before a cold scan guarantees zero MVCC commit-order gaps.
func (r *PGRepository) SafeSearchOutboxWatermark(ctx context.Context) (SearchOutboxCursor, error) {
	if err := r.ensurePool(); err != nil {
		return SearchOutboxCursor{}, err
	}
	var (
		txidText string
		seq      int64
	)
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(txid::text, '0'), COALESCE(seq, 0)
		FROM search_outbox
		WHERE txid < pg_snapshot_xmin(pg_current_snapshot())
		ORDER BY txid DESC, seq DESC
		LIMIT 1`,
	).Scan(&txidText, &seq)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SearchOutboxCursor{}, nil
		}
		return SearchOutboxCursor{}, fmt.Errorf("catalog: safe search outbox watermark: %w", err)
	}
	txid, err := strconv.ParseUint(txidText, 10, 64)
	if err != nil {
		return SearchOutboxCursor{}, fmt.Errorf("catalog: parse search outbox watermark txid %q: %w", txidText, err)
	}
	return SearchOutboxCursor{TxID: txid, Seq: seq}, nil
}

// FetchSearchOutboxAfterCursor reads committed search_outbox rows strictly after
// the composite (txid, seq) cursor and strictly behind the current PostgreSQL
// MVCC visibility fence in ascending (txid, seq) order.
func (r *PGRepository) FetchSearchOutboxAfterCursor(
	ctx context.Context,
	after SearchOutboxCursor,
	limit int,
) ([]SearchOutboxEntry, SearchOutboxCursor, error) {
	if err := r.ensurePool(); err != nil {
		return nil, after, err
	}
	if limit <= 0 {
		limit = 1000
	}
	rows, err := r.pool.Query(ctx, `
		SELECT seq, txid::text, op, item_id, library_id
		FROM search_outbox
		WHERE (txid, seq) > ($1::text::xid8, $2::bigint)
		  AND txid < pg_snapshot_xmin(pg_current_snapshot())
		ORDER BY txid ASC, seq ASC
		LIMIT $3`,
		strconv.FormatUint(after.TxID, 10), after.Seq, limit,
	)
	if err != nil {
		return nil, after, fmt.Errorf("catalog: fetch search outbox after cursor %s: %w", after, err)
	}
	defer rows.Close()

	var out []SearchOutboxEntry
	maxCursor := after
	for rows.Next() {
		var (
			e        SearchOutboxEntry
			txidText string
		)
		if err := rows.Scan(&e.Seq, &txidText, &e.Op, &e.ItemID, &e.LibraryID); err != nil {
			return nil, maxCursor, fmt.Errorf("catalog: scan search outbox: %w", err)
		}
		txid, err := strconv.ParseUint(txidText, 10, 64)
		if err != nil {
			return nil, maxCursor, fmt.Errorf("catalog: parse search outbox txid %q: %w", txidText, err)
		}
		e.TxID = txid
		out = append(out, e)
		maxCursor = SearchOutboxCursor{TxID: e.TxID, Seq: e.Seq}
	}
	if err := rows.Err(); err != nil {
		return nil, maxCursor, fmt.Errorf("catalog: iterate search outbox: %w", err)
	}
	return out, maxCursor, nil
}

// FetchSearchDocsByItemIDs loads complete active Tantivy documents for itemIDs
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

// FetchSearchDeltaAfterSeq returns catalog changes with search_seq > afterSeq.
func (r *PGRepository) FetchSearchDeltaAfterSeq(
	ctx context.Context,
	afterSeq int64,
	limit int,
) (docs []search.Document, deletedIDs []int64, maxSeq int64, totalRows int, err error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, afterSeq, 0, err
	}
	if limit <= 0 {
		limit = 1000
	}
	rows, err := r.pool.Query(ctx, searchDeltaSelectSQL, afterSeq, limit)
	if err != nil {
		return nil, nil, afterSeq, 0, fmt.Errorf("catalog: fetch search delta after seq %d: %w", afterSeq, err)
	}
	defer rows.Close()

	maxSeq = afterSeq
	for rows.Next() {
		var (
			seq       int64
			isDeleted bool
			doc       search.Document
			premiere  sql.NullTime
			addedAt   time.Time
			rating    float64
		)
		if err := rows.Scan(
			&seq,
			&isDeleted,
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
			&doc.PosterBlobKey,
			&doc.BackdropBlobKey,
			&doc.DurationMS,
			&doc.SeriesID,
			&doc.ParentID,
			&doc.GroupNum,
			&doc.ItemNum,
			&doc.Genres,
			&doc.Tags,
			&doc.EntityIDs,
			&doc.EntityNames,
			&doc.VideoCodecs,
			&doc.MaxHeight,
		); err != nil {
			return nil, nil, maxSeq, totalRows, fmt.Errorf("catalog: scan search delta: %w", err)
		}
		totalRows++
		if seq > maxSeq {
			maxSeq = seq
		}
		if isDeleted {
			deletedIDs = append(deletedIDs, doc.ItemID)
			continue
		}
		if premiere.Valid {
			doc.PremiereDate = premiere.Time.UTC().Format("2006-01-02")
			day := floorDivInt64(premiere.Time.UTC().Unix(), 86400)
			doc.PremiereDay = &day
		}
		doc.AddedAtMS = addedAt.UTC().UnixMilli()
		doc.CommunityRating = float32(rating)
		docs = append(docs, doc)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, maxSeq, totalRows, fmt.Errorf("catalog: iterate search delta: %w", err)
	}
	return docs, deletedIDs, maxSeq, totalRows, nil
}

// LoadUserStatesForSummaries overlays live per-user playstate and container progress
// onto Tantivy-hydrated ItemSummary slices with ZERO JOINs against catalog_items,
// catalog_metadata, media_versions, media_assets, or playable_segments.
func (r *PGRepository) LoadUserStatesForSummaries(ctx context.Context, userID int64, items []ItemSummary) error {
	if userID <= 0 || len(items) == 0 {
		return nil
	}
	if err := r.ensurePool(); err != nil {
		return err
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

	// 1. Direct PK lookup on user_item_state(user_id, item_id) — zero catalog_items join.
	states := make(map[int64]UserItemSummary, len(allIDs))
	rows, err := r.pool.Query(ctx, `
		SELECT item_id, watched, position_ms, play_count, favorite, last_played_at
		FROM user_item_state
		WHERE user_id = $1 AND item_id = ANY($2::bigint[])`,
		userID, allIDs,
	)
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

	// 2. Only when the page contains Series/Season/Album containers, fetch sparse rollup counts.
	if len(containerIDs) > 0 {
		cRows, err := r.pool.Query(ctx, `
			SELECT
				u.cid,
				COALESCE(cic.total_count, 0),
				COALESCE(ucs.watched_count, 0),
				ucs.last_played_at
			FROM unnest($2::bigint[], $3::bigint[]) AS u(cid, lid)
			JOIN libraries l ON l.id = u.lid
			LEFT JOIN container_item_counts cic
				ON cic.container_id = u.cid AND cic.scheme = l.default_ordering_scheme
			LEFT JOIN user_container_state ucs
				ON ucs.user_id = $1 AND ucs.container_id = u.cid AND ucs.scheme = l.default_ordering_scheme`,
			userID, containerIDs, containerLibIDs,
		)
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
