package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/platform/search"
)

var (
	_ SearchStore = (*PGRepository)(nil)
)

// Keep the asset lookups parameterized by version even before autoanalyze.
// OFFSET 0 prevents PostgreSQL from flattening each correlated lookup into a
// full hash join per item. Duplicate asset links cannot affect DISTINCT/MAX.
const searchDocFromJoinsSQL = `
LEFT JOIN catalog_orderings co
	ON co.item_id = ci.id
   AND co.scheme = ci.ordering_scheme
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
	CROSS JOIN LATERAL (
		SELECT ps.asset_id FROM playable_segments ps WHERE ps.version_id = mv.id
		UNION ALL
		SELECT a.id FROM media_assets a WHERE a.version_id = mv.id AND a.status = 'active'
	) va
	CROSS JOIN LATERAL (
		SELECT ma.id FROM media_assets ma WHERE ma.id = va.asset_id AND ma.status = 'active' LIMIT 1
	) ma
	CROSS JOIN LATERAL (
		SELECT codec, height FROM media_streams WHERE asset_id = ma.id AND kind = 'video' OFFSET 0
	) ms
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
	COALESCE(ci.community_rating, -1)::real,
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

// Page live items before evaluating duration, entity and video projections.
// The library check must precede LIMIT: otherwise a page of deleted libraries
// could look like the end of the catalog and truncate the cold rebuild.
const searchDocPageSQL = `WITH page AS MATERIALIZED (
	SELECT c.id, c.library_id, c.kind, c.title, c.sort_title, c.original_title,
	       c.release_year, c.premiere_date, c.added_at, c.community_rating, c.parental_rating,
	       COALESCE(NULLIF(l.default_ordering_scheme, ''), 'aired') AS ordering_scheme
	FROM catalog_items c
	JOIN libraries l ON l.id = c.library_id AND l.deleted_at IS NULL
	WHERE c.deleted_at IS NULL AND `

const searchDocProjectionSQL = `
)
SELECT ` + searchDocSelectColsSQL + ` FROM page ci ` + searchDocFromJoinsSQL + ` ORDER BY ci.id ASC`

const searchDocsByIDsSQL = searchDocPageSQL + `c.id = ANY($1::bigint[])` + searchDocProjectionSQL
const searchDocsPageAllSQL = searchDocPageSQL + `c.id > $1 ORDER BY c.id LIMIT $2` + searchDocProjectionSQL
const searchDocsPageByLibrarySQL = searchDocPageSQL + `c.library_id = $1 AND c.id > $2 ORDER BY c.id LIMIT $3` + searchDocProjectionSQL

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

// FetchSearchItemIDsUpdatedSince queries catalog_items whose search_updated_at
// is at or after since (used by the startup and periodic 5-minute safety-net
// sweep with a 10s overlap window). Returns active IDs to upsert, soft-deleted
// IDs to delete, and PostgreSQL's current server timestamp.
func (r *PGRepository) FetchSearchItemIDsUpdatedSince(
	ctx context.Context,
	since time.Time,
	limit int,
) (upsertIDs []int64, deleteIDs []int64, serverNow time.Time, err error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, time.Time{}, err
	}
	if err := r.pool.QueryRow(ctx, `SELECT now()`).Scan(&serverNow); err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("catalog: fetch pg now for search sweep: %w", err)
	}
	var (
		rows pgx.Rows
	)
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
	// Most pages have only a few touched titles. Grow with returned rows, not page size.
	states := make(map[int64]UserItemSummary)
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

	// 2. Only when the page contains Series/Season/Album containers, fetch live container counts + user rollups.
	if len(containerIDs) > 0 {
		cRows, err := r.pool.Query(ctx, `
			SELECT
				u.cid,
				COALESCE(cic.total_count, 0),
				COALESCE(ucs.watched_count, 0),
				ucs.last_played_at
			FROM unnest($2::bigint[], $3::bigint[]) AS u(cid, lid)
			JOIN libraries l ON l.id = u.lid
			LEFT JOIN LATERAL (
				SELECT COUNT(*)::integer AS total_count
				FROM (
					SELECT child_co.item_id
					FROM catalog_orderings child_co
					WHERE child_co.scheme = l.default_ordering_scheme
					  AND child_co.parent_id = u.cid
					UNION
					SELECT child_co.item_id
					FROM catalog_orderings child_co
					WHERE child_co.scheme = l.default_ordering_scheme
					  AND child_co.series_id = u.cid
				) child_co
				JOIN catalog_items child_ci
				  ON child_ci.id = child_co.item_id
				 AND child_ci.deleted_at IS NULL
				 AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
			) cic ON TRUE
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
		CROSS JOIN LATERAL (
			SELECT COUNT(*)::integer AS total_count
			FROM (
				SELECT child_co.item_id
				FROM catalog_orderings child_co
				WHERE child_co.scheme = l.default_ordering_scheme
				  AND child_co.parent_id = ci.id
				UNION
				SELECT child_co.item_id
				FROM catalog_orderings child_co
				WHERE child_co.scheme = l.default_ordering_scheme
				  AND child_co.series_id = ci.id
			) child_co
			JOIN catalog_items child_ci
			  ON child_ci.id = child_co.item_id
			 AND child_ci.deleted_at IS NULL
			 AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
		) cic
		WHERE ucs.user_id = $1
		  AND ucs.scheme = l.default_ordering_scheme
		  AND ucs.watched_count > 0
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
