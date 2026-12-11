package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/kernel/textfold"
)

var (
	_ Repository                       = (*PGRepository)(nil)
	_ HomeFallbackRepository           = (*PGRepository)(nil)
	_ SearchFallbackRepository         = (*PGRepository)(nil)
	_ DrillDownFallbackRepository      = (*PGRepository)(nil)
	_ AlbumDrillDownFallbackRepository = (*PGRepository)(nil)
	_ ItemSummaryLoader                = (*PGRepository)(nil)
	_ BatchDetailRepository            = (*PGRepository)(nil)
	_ LongTailCapableRepository        = (*PGRepository)(nil)
	_ pgSingleSourceRepo               = (*PGRepository)(nil)
)

const pageDurationsCTE = `page_durations AS (
				SELECT DISTINCT ON (vps.item_id)
					vps.item_id,
					vps.duration_ms
				FROM page p
				JOIN v_version_playable_summary vps ON vps.item_id = p.id
				ORDER BY vps.item_id, vps.is_default DESC, vps.version_id ASC
			)`

const itemSummarySelectCols = `ci.id,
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
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}'::text[]) AS tags`

const (
	rollupWatchedExprSQL  = `CASE WHEN ci.kind IN ('series', 'season', 'album') AND COALESCE(cic.total_count, 0) > 0 THEN COALESCE(ucs.watched_count, 0) >= cic.total_count ELSE COALESCE(uis.watched, FALSE) END`
	rollupSelectColsSQL   = `GREATEST(0, COALESCE(cic.total_count, 0) - COALESCE(ucs.watched_count, 0)), CASE WHEN COALESCE(cic.total_count, 0) > 0 THEN LEAST(100.0::real, COALESCE(ucs.watched_count, 0)::real * 100.0 / cic.total_count::real) ELSE 0::real END`
	noRollupSelectColsSQL = `0::integer, 0::real`
)

func buildPageItemWithUserTail(userArg string, includeRollup bool) string {
	watchedExpr := `COALESCE(uis.watched, FALSE)`
	lastPlayedExpr := `uis.last_played_at`
	rollupCols := noRollupSelectColsSQL
	rollupJoin := ""
	if includeRollup {
		watchedExpr = rollupWatchedExprSQL
		lastPlayedExpr = `COALESCE(uis.last_played_at, ucs.last_played_at)`
		rollupCols = rollupSelectColsSQL
		rollupJoin = fmt.Sprintf(`
			LEFT JOIN container_item_counts cic ON cic.container_id = ci.id AND cic.scheme = l.default_ordering_scheme
			LEFT JOIN user_container_state ucs ON ucs.user_id = %s AND ucs.container_id = ci.id AND ucs.scheme = l.default_ordering_scheme`, userArg)
	}
	return fmt.Sprintf(`SELECT
			`+itemSummarySelectCols+`,
			%s,
			COALESCE(uis.position_ms, 0),
			COALESCE(uis.play_count, 0),
			COALESCE(uis.favorite, FALSE),
			%s,
			%s
		FROM page p
		JOIN catalog_items ci ON ci.id = p.id
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = %s%s
		LEFT JOIN page_durations dur ON dur.item_id = ci.id
		ORDER BY p.rn ASC`, watchedExpr, lastPlayedExpr, rollupCols, userArg, rollupJoin)
}

func buildCountedPageWithUserTail(userArg string, includeRollup bool) string {
	return buildCountedPageWithUserTailExtra(userArg, includeRollup, "")
}

func buildCountedPageWithUserTailExtra(userArg string, includeRollup bool, extraSelect string) string {
	watchedExpr := `COALESCE(uis.watched, FALSE)`
	lastPlayedExpr := `uis.last_played_at`
	rollupCols := noRollupSelectColsSQL
	rollupJoin := ""
	if includeRollup {
		watchedExpr = rollupWatchedExprSQL
		lastPlayedExpr = `COALESCE(uis.last_played_at, ucs.last_played_at)`
		rollupCols = rollupSelectColsSQL
		rollupJoin = fmt.Sprintf(`
			LEFT JOIN container_item_counts cic ON cic.container_id = ci.id AND cic.scheme = l.default_ordering_scheme
			LEFT JOIN user_container_state ucs ON ucs.user_id = %s AND ucs.container_id = ci.id AND ucs.scheme = l.default_ordering_scheme`, userArg)
	}
	return fmt.Sprintf(`SELECT
			c.total_count,
			ci.id,
			COALESCE(ci.library_id, 0),
			COALESCE(ci.kind, ''),
			COALESCE(ci.title, ''),
			COALESCE(ci.sort_title, ''),
			COALESCE(ci.original_title, ''),
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}'::text[]) AS tags,
			%s,
			COALESCE(uis.position_ms, 0),
			COALESCE(uis.play_count, 0),
			COALESCE(uis.favorite, FALSE),
			%s,
			%s%s
		FROM counted c
		LEFT JOIN page p ON TRUE
		LEFT JOIN catalog_items ci ON ci.id = p.id
		LEFT JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = %s%s
		LEFT JOIN page_durations dur ON dur.item_id = ci.id
		ORDER BY p.rn ASC NULLS LAST`, watchedExpr, lastPlayedExpr, rollupCols, extraSelect, userArg, rollupJoin)
}

const (
	gridCheckpointMinOffset = 256
	gridCheckpointStride    = 256
	gridCheckpointMaxKeys   = 64

	homeLatestCacheMaxKeys = 64
	homeLatestCacheTTL     = 30 * time.Second
)

type homeLatestCacheEntry struct {
	version       int64
	items         []ItemSummary
	itemIDs       []int64
	hasContainers bool
	hasSeries     bool
	cachedAt      time.Time
}

type gridCheckpointKey struct {
	libraryID int64
	kind      ItemKind
	sortBy    SortField
	desc      bool
}

type gridAnchor struct {
	sortTitle string
	addedAt   time.Time
	id        int64
}

type gridCheckpointSet struct {
	version int64
	stride  int
	anchors []gridAnchor
}

type gridCheckpointFlight struct {
	done chan struct{}
	set  *gridCheckpointSet
	err  error
}

// PGRepository implements Repository against Goby's RFC v1.2 normalized PostgreSQL 17 schema.
type PGRepository struct {
	pool *pgxpool.Pool

	pgSearchMu     sync.Mutex
	pgSearchProbed bool
	pgSearchOK     bool

	gridCheckpointMu sync.RWMutex
	gridCheckpoints  map[gridCheckpointKey]*gridCheckpointSet
	gridFlightMu     sync.Mutex
	gridFlights      map[gridCheckpointKey]*gridCheckpointFlight

	homeLatestMu    sync.RWMutex
	homeLatestCache map[string]*homeLatestCacheEntry
}

// NewPGRepository constructs a PostgreSQL 17 catalog repository using pool.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool}
}

// hasPGSearch reports whether both the ParadeDB pg_search extension and
// catalog_items_bm25_idx exist. Transient DB errors are not latched.
func (r *PGRepository) hasPGSearch(ctx context.Context) bool {
	if r == nil || r.pool == nil {
		return false
	}
	r.pgSearchMu.Lock()
	if r.pgSearchProbed {
		ok := r.pgSearchOK
		r.pgSearchMu.Unlock()
		return ok
	}
	r.pgSearchMu.Unlock()

	var exists bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_search')
		   AND EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'catalog_items_bm25_idx')
	`).Scan(&exists)
	if err != nil {
		return false
	}
	r.pgSearchMu.Lock()
	r.pgSearchProbed = true
	r.pgSearchOK = exists
	r.pgSearchMu.Unlock()
	return exists
}

// escapeParadeDBQuery escapes Tantivy query-parser metacharacters so arbitrary
// user input (e.g. titles containing ":" or parentheses) cannot cause runtime
// parse failures or field-targeted syntax injection.
func escapeParadeDBQuery(raw string) string {
	var sb strings.Builder
	sb.Grow(len(raw) + 8)
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch c {
		case '+', '-', '&', '|', '!', '(', ')', '{', '}', '[', ']', '^', '"', '~', '*', '?', ':', '\\', '/':
			sb.WriteByte('\\')
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

// SupportsLongTail reports that PGRepository executes full multi-facet SQL queries.
func (r *PGRepository) SupportsLongTail() bool {
	return r != nil && r.pool != nil
}

// IsPGSingleSource reports that PGRepository serves catalog reads directly from
// PostgreSQL 17 without materializing full library shards in Go heap.
func (r *PGRepository) IsPGSingleSource() bool {
	return true
}

func (r *PGRepository) ensurePool() error {
	if r == nil || r.pool == nil {
		return errors.New("catalog: nil pg pool")
	}
	return nil
}

// ListLibraries returns all configured libraries and their current item counts.
func (r *PGRepository) ListLibraries(ctx context.Context) ([]LibraryView, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}

	const q = `
		SELECT
			l.id,
			l.name,
			l.kind,
			l.default_ordering_scheme,
			COALESCE(c.cnt, 0) AS item_count
		FROM libraries l
		LEFT JOIN (
			SELECT library_id, COUNT(*)::int AS cnt
			FROM catalog_items
			WHERE deleted_at IS NULL
			GROUP BY library_id
		) c ON c.library_id = l.id
		ORDER BY l.id ASC
	`
	rows, err := r.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("catalog: list libraries: %w", err)
	}
	defer rows.Close()

	var out []LibraryView
	for rows.Next() {
		var v LibraryView
		var kind, scheme string
		if err := rows.Scan(&v.ID, &v.Name, &kind, &scheme, &v.ItemCount); err != nil {
			return nil, fmt.Errorf("catalog: scan library: %w", err)
		}
		v.Kind = LibraryKind(kind)
		v.DefaultOrdering = OrderingScheme(scheme)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate libraries: %w", err)
	}
	return out, nil
}

// LoadLibraryShard loads all compact ItemSummary records for a single library using
// that library's configured default_ordering_scheme.
func (r *PGRepository) LoadLibraryShard(ctx context.Context, libraryID int64) (LibraryShardData, error) {
	if err := r.ensurePool(); err != nil {
		return LibraryShardData{}, err
	}

	var lib LibraryView
	var kind, scheme string
	err := r.pool.QueryRow(ctx, `
		SELECT id, name, kind, default_ordering_scheme
		FROM libraries
		WHERE id = $1
	`, libraryID).Scan(&lib.ID, &lib.Name, &kind, &scheme)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return LibraryShardData{}, ErrNotFound
		}
		return LibraryShardData{}, fmt.Errorf("catalog: load library %d: %w", libraryID, err)
	}
	lib.Kind = LibraryKind(kind)
	if scheme == "" {
		scheme = string(OrderingAired)
	}
	lib.DefaultOrdering = OrderingScheme(scheme)

	const q = `
		WITH seg_durations AS (
			SELECT
				ps.version_id,
				SUM(CASE WHEN ps.end_ms > ps.start_ms THEN ps.end_ms - ps.start_ms ELSE ma.duration_ms END)::bigint AS duration_ms
			FROM playable_segments ps
			JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
			WHERE ma.library_id = $1
			GROUP BY ps.version_id
		),
		asset_durations AS (
			SELECT
				ma.version_id,
				SUM(ma.duration_ms)::bigint AS duration_ms
			FROM media_assets ma
			WHERE ma.library_id = $1 AND ma.status = 'active'
			GROUP BY ma.version_id
		),
		item_durations AS (
			SELECT DISTINCT ON (mv.item_id)
				mv.item_id,
				COALESCE(sd.duration_ms, ad.duration_ms, 0) AS duration_ms
			FROM media_versions mv
			LEFT JOIN seg_durations sd ON sd.version_id = mv.id
			LEFT JOIN asset_durations ad ON ad.version_id = mv.id
			WHERE sd.version_id IS NOT NULL OR ad.version_id IS NOT NULL
			ORDER BY mv.item_id, mv.is_default DESC, mv.id ASC
		)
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
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}'::text[]) AS tags
		FROM catalog_items ci
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = $2
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		LEFT JOIN item_durations dur
			ON dur.item_id = ci.id
		WHERE ci.library_id = $1 AND ci.deleted_at IS NULL
		ORDER BY ci.id ASC
	`
	rows, err := r.pool.Query(ctx, q, libraryID, scheme)
	if err != nil {
		return LibraryShardData{}, fmt.Errorf("catalog: load library shard %d: %w", libraryID, err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryRow(rows)
		if err != nil {
			return LibraryShardData{}, fmt.Errorf("catalog: scan shard item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return LibraryShardData{}, fmt.Errorf("catalog: iterate shard items: %w", err)
	}
	lib.ItemCount = len(items)
	return LibraryShardData{Library: lib, Items: items}, nil
}

// LoadItemSummaries loads compact ItemSummary records for a targeted subset of items
// within libraryID using that library's configured default_ordering_scheme.
func (r *PGRepository) LoadItemSummaries(ctx context.Context, libraryID int64, itemIDs []int64) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if len(itemIDs) == 0 {
		return nil, nil
	}

	const q = `
		WITH seg_durations AS (
			SELECT
				ps.version_id,
				SUM(CASE WHEN ps.end_ms > ps.start_ms THEN ps.end_ms - ps.start_ms ELSE ma.duration_ms END)::bigint AS duration_ms
			FROM media_versions mv
			JOIN playable_segments ps ON ps.version_id = mv.id
			JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
			WHERE mv.item_id = ANY($2::bigint[])
			GROUP BY ps.version_id
		),
		asset_durations AS (
			SELECT
				ma.version_id,
				SUM(ma.duration_ms)::bigint AS duration_ms
			FROM media_versions mv
			JOIN media_assets ma ON ma.version_id = mv.id AND ma.status = 'active'
			WHERE mv.item_id = ANY($2::bigint[])
			GROUP BY ma.version_id
		),
		item_durations AS (
			SELECT DISTINCT ON (mv.item_id)
				mv.item_id,
				COALESCE(sd.duration_ms, ad.duration_ms, 0) AS duration_ms
			FROM media_versions mv
			LEFT JOIN seg_durations sd ON sd.version_id = mv.id
			LEFT JOIN asset_durations ad ON ad.version_id = mv.id
			WHERE mv.item_id = ANY($2::bigint[])
			  AND (sd.version_id IS NOT NULL OR ad.version_id IS NOT NULL)
			ORDER BY mv.item_id, mv.is_default DESC, mv.id ASC
		)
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
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}'::text[]) AS tags
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = COALESCE(NULLIF(l.default_ordering_scheme, ''), 'aired')
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		LEFT JOIN item_durations dur
			ON dur.item_id = ci.id
		WHERE ci.library_id = $1 AND ci.id = ANY($2::bigint[]) AND ci.deleted_at IS NULL
		ORDER BY ci.id ASC
	`
	rows, err := r.pool.Query(ctx, q, libraryID, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("catalog: load item summaries for library %d: %w", libraryID, err)
	}
	defer rows.Close()

	items := make([]ItemSummary, 0, len(itemIDs))
	for rows.Next() {
		it, err := scanItemSummaryRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan item summary: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate item summaries: %w", err)
	}
	return items, nil
}

// LoadUserState hydrates all persisted playstate rows for userID from user_item_state.
func (r *PGRepository) LoadUserState(ctx context.Context, userID int64) (map[int64]UserItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}

	const q = `
		SELECT item_id, watched, position_ms, play_count, favorite, last_played_at
		FROM user_item_state
		WHERE user_id = $1
	`
	rows, err := r.pool.Query(ctx, q, userID)
	if err != nil {
		return nil, fmt.Errorf("catalog: load user state %d: %w", userID, err)
	}
	defer rows.Close()

	states := make(map[int64]UserItemSummary)
	for rows.Next() {
		var itemID int64
		var st UserItemSummary
		var lastPlayed *time.Time
		if err := rows.Scan(
			&itemID,
			&st.Watched,
			&st.PositionMS,
			&st.PlayCount,
			&st.Favorite,
			&lastPlayed,
		); err != nil {
			return nil, fmt.Errorf("catalog: scan user state: %w", err)
		}
		if lastPlayed != nil {
			st.LastPlayedUnix = lastPlayed.UTC().UnixMilli()
		}
		states[itemID] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate user state: %w", err)
	}
	return states, nil
}

// GetItemDetail hydrates full rich metadata, media versions/assets/streams/attachments,
// timed markers, and entity credits for itemID in a single pipelined pgx.Batch RTT.
func (r *PGRepository) GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if itemID <= 0 {
		return nil, ErrNotFound
	}
	details, err := r.GetItemDetails(ctx, []int64{itemID})
	if err != nil {
		return nil, err
	}
	d, ok := details[itemID]
	if !ok {
		return nil, ErrNotFound
	}
	return &d, nil
}

// GetItemDetails hydrates full rich metadata, media versions/assets/streams/attachments,
// timed markers, and entity credits for multiple itemIDs in a single pipelined pgx.Batch RTT.
func (r *PGRepository) GetItemDetails(ctx context.Context, itemIDs []int64) (map[int64]ItemDetail, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	uniqueIDs := make([]int64, 0, len(itemIDs))
	seen := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return map[int64]ItemDetail{}, nil
	}

	const baseQ = `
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
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.overview, ''),
			COALESCE(cm.tagline, ''),
			COALESCE(cm.genres, '{}'::text[]),
			COALESCE(cm.tags, '{}'::text[]),
			COALESCE(cm.studio_names, '{}'::text[]),
			COALESCE(cm.external_ids, '{}'::jsonb),
			COALESCE(cm.ratings, '{}'::jsonb)
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		WHERE ci.id = ANY($1::bigint[]) AND ci.deleted_at IS NULL
	`

	const versionsQ = `
		SELECT id, item_id, label, is_default
		FROM media_versions
		WHERE item_id = ANY($1::bigint[])
		ORDER BY item_id ASC, is_default DESC, id ASC
	`

	const segmentsQ = `
		SELECT ps.version_id, ps.part_index, ps.asset_id, ps.start_ms, ps.end_ms, ps.playlist_ref
		FROM playable_segments ps
		JOIN media_versions mv ON mv.id = ps.version_id
		WHERE mv.item_id = ANY($1::bigint[])
		ORDER BY ps.version_id ASC, ps.part_index ASC
	`

	const assetsQ = `
		WITH item_assets AS (
			SELECT DISTINCT ON (target_version_id, asset_id)
				target_version_id, seg_part_index, asset_id
			FROM (
				SELECT ps.version_id AS target_version_id, ps.part_index AS seg_part_index, ps.asset_id, 0 AS src_ord
				FROM playable_segments ps
				JOIN media_versions mv ON mv.id = ps.version_id
				WHERE mv.item_id = ANY($1::bigint[])
				UNION ALL
				SELECT ma.version_id AS target_version_id, ma.part_index AS seg_part_index, ma.id AS asset_id, 1 AS src_ord
				FROM media_assets ma
				JOIN media_versions mv ON mv.id = ma.version_id
				WHERE mv.item_id = ANY($1::bigint[])
			) combined
			ORDER BY target_version_id, asset_id, src_ord ASC, seg_part_index ASC
		)
		SELECT
			ma.id, ia.target_version_id, ia.seg_part_index, ma.library_id, ma.rel_path, ma.file_size, ma.mtime_ns,
			ma.fingerprint, ma.container, ma.duration_ms, ma.bitrate_bps, ma.media_revision, ma.status, ma.probe_source
		FROM item_assets ia
		JOIN media_assets ma ON ma.id = ia.asset_id
		ORDER BY ia.target_version_id ASC, ia.seg_part_index ASC, ma.id ASC
	`

	const streamsQ = `
		SELECT
			ms.asset_id, ms.stream_index, ms.kind, ms.codec, ms.profile, ms.bit_depth, ms.chroma,
			ms.width, ms.height, ms.color_space, ms.color_transfer, ms.dv_profile, ms.is_interlaced,
			ms.channels, ms.channel_layout, ms.sample_rate, ms.language, ms.title,
			ms.is_default, ms.is_forced, ms.is_external, ms.blob_key
		FROM media_streams ms
		WHERE ms.asset_id IN (
			SELECT ma.id FROM media_assets ma JOIN media_versions mv ON mv.id = ma.version_id WHERE mv.item_id = ANY($1::bigint[])
			UNION
			SELECT ps.asset_id FROM playable_segments ps JOIN media_versions mv ON mv.id = ps.version_id WHERE mv.item_id = ANY($1::bigint[])
		)
		ORDER BY ms.asset_id ASC, ms.stream_index ASC
	`

	const attachmentsQ = `
		SELECT att.asset_id, att.filename, att.mime_type, att.blob_key
		FROM media_attachments att
		WHERE att.asset_id IN (
			SELECT ma.id FROM media_assets ma JOIN media_versions mv ON mv.id = ma.version_id WHERE mv.item_id = ANY($1::bigint[])
			UNION
			SELECT ps.asset_id FROM playable_segments ps JOIN media_versions mv ON mv.id = ps.version_id WHERE mv.item_id = ANY($1::bigint[])
		)
		ORDER BY att.asset_id ASC, att.filename ASC
	`

	const markersQ = `
		SELECT mm.asset_id, mm.kind, mm.start_ms, mm.end_ms, mm.title, mm.source
		FROM media_markers mm
		WHERE mm.asset_id IN (
			SELECT ma.id FROM media_assets ma JOIN media_versions mv ON mv.id = ma.version_id WHERE mv.item_id = ANY($1::bigint[])
			UNION
			SELECT ps.asset_id FROM playable_segments ps JOIN media_versions mv ON mv.id = ps.version_id WHERE mv.item_id = ANY($1::bigint[])
		)
		ORDER BY mm.start_ms ASC, mm.kind ASC
	`

	const entitiesQ = `
		SELECT
			ie.item_id, e.id, e.kind, e.name, ie.role, ie.character_name, ie.sort_order, e.image_blob_key
		FROM item_entities ie
		JOIN entities e ON e.id = ie.entity_id
		WHERE ie.item_id = ANY($1::bigint[])
		ORDER BY ie.item_id ASC, ie.sort_order ASC, e.id ASC
	`

	batch := &pgx.Batch{}
	batch.Queue(baseQ, uniqueIDs)
	batch.Queue(versionsQ, uniqueIDs)
	batch.Queue(segmentsQ, uniqueIDs)
	batch.Queue(assetsQ, uniqueIDs)
	batch.Queue(streamsQ, uniqueIDs)
	batch.Queue(attachmentsQ, uniqueIDs)
	batch.Queue(markersQ, uniqueIDs)
	batch.Queue(entitiesQ, uniqueIDs)

	br := r.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	// 1. Base items + metadata + ordering.
	details := make(map[int64]*ItemDetail, len(uniqueIDs))
	baseRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: get item details batch: %w", err)
	}
	for baseRows.Next() {
		var (
			detail          ItemDetail
			kind            string
			releaseYear     *int16
			premiereDate    *time.Time
			parentalRating  *int16
			communityRating *float32
			addedAt         time.Time
			seriesID        *int64
			parentID        *int64
			groupNum        *int32
			itemNum         *int32
			extRaw          []byte
			ratingsRaw      []byte
		)
		if err := baseRows.Scan(
			&detail.ID,
			&detail.LibraryID,
			&kind,
			&detail.Title,
			&detail.SortTitle,
			&detail.OriginalTitle,
			&releaseYear,
			&premiereDate,
			&parentalRating,
			&communityRating,
			&addedAt,
			&detail.PosterBlobKey,
			&detail.BackdropBlobKey,
			&seriesID,
			&parentID,
			&groupNum,
			&itemNum,
			&detail.Overview,
			&detail.Tagline,
			&detail.Genres,
			&detail.Tags,
			&detail.Studios,
			&extRaw,
			&ratingsRaw,
		); err != nil {
			baseRows.Close()
			return nil, fmt.Errorf("catalog: scan item detail: %w", err)
		}
		applyScannedItemFields(
			&detail.ItemSummary,
			kind,
			releaseYear,
			premiereDate,
			parentalRating,
			communityRating,
			addedAt,
			seriesID,
			parentID,
			groupNum,
			itemNum,
		)
		if len(detail.Tags) > 0 {
			detail.ItemSummary.Tags = append([]string(nil), detail.Tags...)
		}
		if len(extRaw) > 0 {
			var m map[string]string
			if err := json.Unmarshal(extRaw, &m); err == nil && len(m) > 0 {
				detail.ExternalIDs = m
			}
		}
		if len(ratingsRaw) > 0 {
			var m map[string]float32
			if err := json.Unmarshal(ratingsRaw, &m); err == nil && len(m) > 0 {
				detail.Ratings = m
			}
		}
		dCopy := detail
		details[detail.ID] = &dCopy
	}
	baseRows.Close()
	if err := baseRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate item details: %w", err)
	}
	if len(details) == 0 {
		_ = br.Close()
		return map[int64]ItemDetail{}, nil
	}

	// 2. media_versions.
	type verLoc struct {
		itemID int64
		vIdx   int
	}
	versionLocs := make(map[int64]verLoc)
	vRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: load media_versions batch: %w", err)
	}
	for vRows.Next() {
		var mv MediaVersion
		if err := vRows.Scan(&mv.ID, &mv.ItemID, &mv.Label, &mv.IsDefault); err != nil {
			vRows.Close()
			return nil, fmt.Errorf("catalog: scan media_version: %w", err)
		}
		det := details[mv.ItemID]
		if det == nil {
			continue
		}
		versionLocs[mv.ID] = verLoc{itemID: mv.ItemID, vIdx: len(det.Versions)}
		det.Versions = append(det.Versions, mv)
	}
	vRows.Close()
	if err := vRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate media_versions batch: %w", err)
	}

	// 2.5. playable_segments.
	segRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: load playable_segments batch: %w", err)
	}
	for segRows.Next() {
		var seg PlayableSegment
		if err := segRows.Scan(&seg.VersionID, &seg.PartIndex, &seg.AssetID, &seg.StartMS, &seg.EndMS, &seg.PlaylistRef); err != nil {
			segRows.Close()
			return nil, fmt.Errorf("catalog: scan playable_segment: %w", err)
		}
		if loc, ok := versionLocs[seg.VersionID]; ok {
			det := details[loc.itemID]
			det.Versions[loc.vIdx].Segments = append(det.Versions[loc.vIdx].Segments, seg)
		}
	}
	segRows.Close()
	if err := segRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate playable_segments batch: %w", err)
	}

	// 3. media_assets (including shared assets referenced via playable_segments).
	type assetLoc struct {
		itemID int64
		vIdx   int
		aIdx   int
	}
	type assetItemKey struct {
		assetID int64
		itemID  int64
	}
	assetLocs := make(map[int64][]assetLoc)
	assetItems := make(map[int64][]int64)
	seenAssetItem := make(map[assetItemKey]struct{})
	aRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: load media_assets batch: %w", err)
	}
	for aRows.Next() {
		var ma MediaAsset
		if err := aRows.Scan(
			&ma.ID, &ma.VersionID, &ma.PartIndex, &ma.LibraryID, &ma.RelPath,
			&ma.FileSize, &ma.MtimeNS, &ma.Fingerprint, &ma.Container,
			&ma.DurationMS, &ma.BitrateBPS, &ma.MediaRevision, &ma.Status, &ma.ProbeSource,
		); err != nil {
			aRows.Close()
			return nil, fmt.Errorf("catalog: scan media_asset: %w", err)
		}
		loc, ok := versionLocs[ma.VersionID]
		if !ok {
			continue
		}
		det := details[loc.itemID]
		aIdx := len(det.Versions[loc.vIdx].Assets)
		det.Versions[loc.vIdx].Assets = append(det.Versions[loc.vIdx].Assets, ma)
		assetLocs[ma.ID] = append(assetLocs[ma.ID], assetLoc{itemID: loc.itemID, vIdx: loc.vIdx, aIdx: aIdx})
		key := assetItemKey{assetID: ma.ID, itemID: loc.itemID}
		if _, dup := seenAssetItem[key]; !dup {
			seenAssetItem[key] = struct{}{}
			assetItems[ma.ID] = append(assetItems[ma.ID], loc.itemID)
		}
	}
	aRows.Close()
	if err := aRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate media_assets batch: %w", err)
	}

	// Derive primary duration from the first version (is_default DESC, id ASC) with active assets.
	for _, det := range details {
		for i := range det.Versions {
			v := &det.Versions[i]
			activeByAsset := make(map[int64]int64, len(v.Assets))
			for j := range v.Assets {
				if v.Assets[j].Status == "active" {
					activeByAsset[v.Assets[j].ID] = v.Assets[j].DurationMS
				}
			}
			if len(activeByAsset) == 0 {
				continue
			}
			var dur int64
			if len(v.Segments) > 0 {
				for _, seg := range v.Segments {
					assetDur, active := activeByAsset[seg.AssetID]
					if !active {
						continue
					}
					if seg.EndMS > seg.StartMS {
						dur += seg.EndMS - seg.StartMS
					} else {
						dur += assetDur
					}
				}
			} else {
				for j := range v.Assets {
					if v.Assets[j].Status == "active" {
						dur += v.Assets[j].DurationMS
					}
				}
			}
			det.DurationMS = dur
			break
		}
	}

	// 4. media_streams.
	sRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: load media_streams batch: %w", err)
	}
	for sRows.Next() {
		var ms MediaStream
		if err := sRows.Scan(
			&ms.AssetID, &ms.StreamIndex, &ms.Kind, &ms.Codec, &ms.Profile,
			&ms.BitDepth, &ms.Chroma, &ms.Width, &ms.Height,
			&ms.ColorSpace, &ms.ColorTransfer, &ms.DVProfile, &ms.IsInterlaced,
			&ms.Channels, &ms.ChannelLayout, &ms.SampleRate, &ms.Language, &ms.Title,
			&ms.IsDefault, &ms.IsForced, &ms.IsExternal, &ms.BlobKey,
		); err != nil {
			sRows.Close()
			return nil, fmt.Errorf("catalog: scan media_stream: %w", err)
		}
		for _, loc := range assetLocs[ms.AssetID] {
			det := details[loc.itemID]
			det.Versions[loc.vIdx].Assets[loc.aIdx].Streams = append(
				det.Versions[loc.vIdx].Assets[loc.aIdx].Streams, ms,
			)
		}
	}
	sRows.Close()
	if err := sRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate media_streams batch: %w", err)
	}

	// 5. media_attachments.
	attRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: load media_attachments batch: %w", err)
	}
	for attRows.Next() {
		var att MediaAttachment
		if err := attRows.Scan(&att.AssetID, &att.Filename, &att.MimeType, &att.BlobKey); err != nil {
			attRows.Close()
			return nil, fmt.Errorf("catalog: scan media_attachment: %w", err)
		}
		for _, loc := range assetLocs[att.AssetID] {
			det := details[loc.itemID]
			det.Versions[loc.vIdx].Assets[loc.aIdx].Attachments = append(
				det.Versions[loc.vIdx].Assets[loc.aIdx].Attachments, att,
			)
		}
	}
	attRows.Close()
	if err := attRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate media_attachments batch: %w", err)
	}

	// 6. media_markers.
	mRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: load media_markers batch: %w", err)
	}
	for mRows.Next() {
		var mm MediaMarker
		if err := mRows.Scan(&mm.AssetID, &mm.Kind, &mm.StartMS, &mm.EndMS, &mm.Title, &mm.Source); err != nil {
			mRows.Close()
			return nil, fmt.Errorf("catalog: scan media_marker: %w", err)
		}
		for _, itemID := range assetItems[mm.AssetID] {
			if det := details[itemID]; det != nil {
				det.Markers = append(det.Markers, mm)
			}
		}
	}
	mRows.Close()
	if err := mRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate media_markers batch: %w", err)
	}

	// 7. item_entities.
	eRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: load item_entities batch: %w", err)
	}
	for eRows.Next() {
		var itemID int64
		var ec EntityCredit
		if err := eRows.Scan(
			&itemID, &ec.EntityID, &ec.Kind, &ec.Name, &ec.Role, &ec.CharacterName, &ec.SortOrder, &ec.ImageBlobKey,
		); err != nil {
			eRows.Close()
			return nil, fmt.Errorf("catalog: scan item_entity: %w", err)
		}
		if det := details[itemID]; det != nil {
			det.Entities = append(det.Entities, ec)
		}
	}
	eRows.Close()
	if err := eRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate item_entities batch: %w", err)
	}

	if err := br.Close(); err != nil {
		return nil, fmt.Errorf("catalog: close item details batch: %w", err)
	}

	out := make(map[int64]ItemDetail, len(details))
	for id, det := range details {
		out[id] = *det
	}
	return out, nil
}

// QueryLibraryFallback serves single-library browse queries directly from normalized
// PostgreSQL 17 indexes when a library's CQRS shard is degraded or unloaded.
// Uses a single MVCC-consistent CTE query for count + pagination + set-based duration join.
func isCheckpointSortable(sortBy SortField) bool {
	return sortBy == "" || sortBy == SortBySortTitle || sortBy == SortByAddedAt
}

func normalizeCheckpointSort(sortBy SortField) SortField {
	if sortBy == "" {
		return SortBySortTitle
	}
	return sortBy
}

func (r *PGRepository) getGridCheckpoint(key gridCheckpointKey) *gridCheckpointSet {
	r.gridCheckpointMu.RLock()
	defer r.gridCheckpointMu.RUnlock()
	if r.gridCheckpoints == nil {
		return nil
	}
	return r.gridCheckpoints[key]
}

func (r *PGRepository) storeGridCheckpoint(key gridCheckpointKey, set *gridCheckpointSet) {
	r.gridCheckpointMu.Lock()
	defer r.gridCheckpointMu.Unlock()
	if r.gridCheckpoints == nil {
		r.gridCheckpoints = make(map[gridCheckpointKey]*gridCheckpointSet)
	}
	if len(r.gridCheckpoints) >= gridCheckpointMaxKeys {
		if _, exists := r.gridCheckpoints[key]; !exists {
			clear(r.gridCheckpoints)
		}
	}
	r.gridCheckpoints[key] = set
}

// loadGridCheckpoints snapshots library_grid_versions.grid_version and stride
// keyset anchors in a single PostgreSQL MVCC query, deduplicated per key.
func (r *PGRepository) loadGridCheckpoints(ctx context.Context, key gridCheckpointKey) (*gridCheckpointSet, error) {
	r.gridFlightMu.Lock()
	if r.gridFlights == nil {
		r.gridFlights = make(map[gridCheckpointKey]*gridCheckpointFlight)
	}
	if flight, ok := r.gridFlights[key]; ok {
		r.gridFlightMu.Unlock()
		select {
		case <-flight.done:
			return flight.set, flight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	flight := &gridCheckpointFlight{done: make(chan struct{})}
	r.gridFlights[key] = flight
	r.gridFlightMu.Unlock()

	defer func() {
		r.gridFlightMu.Lock()
		delete(r.gridFlights, key)
		r.gridFlightMu.Unlock()
		close(flight.done)
	}()

	orderSQL := buildOrderByClause(key.sortBy, key.desc)
	var args []any
	args = append(args, key.libraryID)
	kindCond := ""
	if key.kind != "" {
		args = append(args, string(key.kind))
		kindCond = fmt.Sprintf(" AND ci.kind = $%d", len(args))
	}
	args = append(args, gridCheckpointStride)
	strideArg := fmt.Sprintf("$%d", len(args))

	var keyCol string
	if key.sortBy == SortByAddedAt {
		keyCol = "ci.added_at"
	} else {
		keyCol = `lower(ci.sort_title) COLLATE "C"`
	}

	query := fmt.Sprintf(`
		WITH ver AS (
			SELECT COALESCE((SELECT grid_version FROM library_grid_versions WHERE library_id = $1), 0)::bigint AS grid_version
		),
		ordered AS (
			SELECT
				ROW_NUMBER() OVER (ORDER BY %s) AS rn,
				%s AS anchor_key,
				ci.id
			FROM catalog_items ci
			WHERE ci.library_id = $1
			  AND ci.deleted_at IS NULL%s
		)
		SELECT v.grid_version, o.anchor_key, o.id
		FROM ver v
		LEFT JOIN ordered o ON (o.rn %% %s) = 0
		ORDER BY o.rn ASC NULLS LAST`, orderSQL, keyCol, kindCond, strideArg)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		flight.err = err
		return nil, err
	}
	defer rows.Close()

	set := &gridCheckpointSet{stride: gridCheckpointStride}
	for rows.Next() {
		var (
			ver     int64
			itemID  *int64
			sortKey *string
			addedAt *time.Time
		)
		if key.sortBy == SortByAddedAt {
			if err := rows.Scan(&ver, &addedAt, &itemID); err != nil {
				flight.err = err
				return nil, err
			}
		} else {
			if err := rows.Scan(&ver, &sortKey, &itemID); err != nil {
				flight.err = err
				return nil, err
			}
		}
		set.version = ver
		if itemID == nil {
			continue
		}
		a := gridAnchor{id: *itemID}
		if key.sortBy == SortByAddedAt && addedAt != nil {
			a.addedAt = *addedAt
		} else if sortKey != nil {
			a.sortTitle = *sortKey
		}
		set.anchors = append(set.anchors, a)
	}
	if err := rows.Err(); err != nil {
		flight.err = err
		return nil, err
	}

	r.storeGridCheckpoint(key, set)
	flight.set = set
	return set, nil
}

func (r *PGRepository) QueryLibraryFallback(
	ctx context.Context,
	access UserAccess,
	libraryID int64,
	kind ItemKind,
	sortBy SortField,
	desc bool,
	offset, limit int,
) ([]ItemSummary, int, error) {
	if err := r.ensurePool(); err != nil {
		return nil, 0, err
	}
	if !access.AllowsLibrary(libraryID) {
		return nil, 0, ErrForbidden
	}
	if offset < 0 {
		offset = 0
	}
	if limit < 0 {
		limit = 0
	}

	// For deep unfiltered pages on keyset-sortable fields, seek directly from a
	// cached stride checkpoint guarded inside the same PG17 MVCC snapshot by
	// library_grid_versions.grid_version. If any concurrent write on any node
	// changed the library, PG17 atomically executes the full OFFSET fallback
	// branch inside the same query and we refresh the checkpoint set.
	if offset >= gridCheckpointMinOffset && limit > 0 && !access.HasItemFilters() && isCheckpointSortable(sortBy) {
		key := gridCheckpointKey{
			libraryID: libraryID,
			kind:      kind,
			sortBy:    normalizeCheckpointSort(sortBy),
			desc:      desc,
		}
		cp := r.getGridCheckpoint(key)
		if cp == nil {
			if loaded, err := r.loadGridCheckpoints(ctx, key); err == nil {
				cp = loaded
			}
		}
		if cp != nil && len(cp.anchors) > 0 {
			anchorIdx := offset / cp.stride
			if anchorIdx > len(cp.anchors) {
				anchorIdx = len(cp.anchors)
			}
			anchor := cp.anchors[anchorIdx-1]
			remOffset := offset - anchorIdx*cp.stride

			selectSQL, args := buildLibraryFallbackAnchoredQuery(
				access, libraryID, kind, key.sortBy, desc, offset, limit,
				cp.version, anchor, remOffset,
			)
			rows, err := r.pool.Query(ctx, selectSQL, args...)
			if err != nil {
				return nil, 0, fmt.Errorf("catalog: anchored fallback query library %d: %w", libraryID, err)
			}
			defer rows.Close()

			var (
				items   []ItemSummary
				total   int
				curVer  int64
				haveVer bool
			)
			for rows.Next() {
				it, rowTotal, rowVer, hasItem, err := scanVersionedPagedItemSummaryWithUserRow(rows)
				if err != nil {
					return nil, 0, fmt.Errorf("catalog: scan anchored fallback item: %w", err)
				}
				total = rowTotal
				curVer = rowVer
				haveVer = true
				if hasItem {
					items = append(items, it)
				}
			}
			if err := rows.Err(); err != nil {
				return nil, 0, err
			}
			if haveVer && curVer != cp.version {
				_, _ = r.loadGridCheckpoints(ctx, key)
			}
			return items, total, nil
		}
	}

	selectSQL, args := buildLibraryFallbackQuery(access, libraryID, kind, sortBy, desc, offset, limit)

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("catalog: fallback query library %d: %w", libraryID, err)
	}
	defer rows.Close()

	var (
		items []ItemSummary
		total int
	)
	for rows.Next() {
		it, rowTotal, hasItem, err := scanPagedItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("catalog: scan fallback item: %w", err)
		}
		total = rowTotal
		if hasItem {
			items = append(items, it)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func buildLibraryFallbackAnchoredQuery(
	access UserAccess,
	libraryID int64,
	kind ItemKind,
	sortBy SortField,
	desc bool,
	offset, limit int,
	expectedVersion int64,
	anchor gridAnchor,
	remOffset int,
) (string, []any) {
	var conds []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	libArg := addArg(libraryID)
	conds = append(conds,
		"ci.library_id = "+libArg,
		"ci.deleted_at IS NULL",
	)
	var kindArg string
	if kind != "" {
		kindArg = addArg(string(kind))
		conds = append(conds, "ci.kind = "+kindArg)
	}
	whereSQL := strings.Join(conds, " AND ")

	userArg := addArg(access.UserID)
	limitArg := addArg(limit)
	offsetArg := addArg(offset)
	remOffsetArg := addArg(remOffset)
	verArg := addArg(expectedVersion)
	orderSQL := buildOrderByClause(sortBy, desc)

	cmpOp := ">"
	if desc {
		cmpOp = "<"
	}
	var keysetPred string
	if sortBy == SortByAddedAt {
		anchorTimeArg := addArg(anchor.addedAt)
		anchorIDArg := addArg(anchor.id)
		keysetPred = fmt.Sprintf("(ci.added_at, ci.id) %s (%s, %s)", cmpOp, anchorTimeArg, anchorIDArg)
	} else {
		anchorSortArg := addArg(anchor.sortTitle)
		anchorIDArg := addArg(anchor.id)
		keysetPred = fmt.Sprintf(`(lower(ci.sort_title) COLLATE "C", ci.id) %s (%s COLLATE "C", %s)`, cmpOp, anchorSortArg, anchorIDArg)
	}

	var totalExpr string
	if kindArg != "" {
		totalExpr = fmt.Sprintf(`COALESCE((SELECT item_count FROM library_item_counts WHERE library_id = %s AND kind = %s), 0)::int`, libArg, kindArg)
	} else {
		totalExpr = fmt.Sprintf(`COALESCE((SELECT SUM(item_count) FROM library_item_counts WHERE library_id = %s), 0)::int`, libArg)
	}

	selectSQL := fmt.Sprintf(`
		WITH counted AS (
			SELECT
				%s AS total_count,
				COALESCE((SELECT grid_version FROM library_grid_versions WHERE library_id = %s), 0)::bigint AS cur_ver
		),
		fast_ids AS (
			SELECT ci.id
			FROM catalog_items ci
			WHERE (SELECT cur_ver FROM counted) = %s
			  AND %s
			  AND %s
			ORDER BY %s
			LIMIT %s OFFSET %s
		),
		fallback_ids AS (
			SELECT ci.id
			FROM catalog_items ci
			WHERE (SELECT cur_ver FROM counted) <> %s
			  AND %s
			ORDER BY %s
			LIMIT %s OFFSET %s
		),
		page AS (
			SELECT id, ROW_NUMBER() OVER () AS rn
			FROM (
				SELECT id FROM fast_ids
				UNION ALL
				SELECT id FROM fallback_ids
			) p
		),
		%s
		%s`,
		totalExpr, libArg,
		verArg, whereSQL, keysetPred, orderSQL, limitArg, remOffsetArg,
		verArg, whereSQL, orderSQL, limitArg, offsetArg,
		pageDurationsCTE,
		buildCountedPageWithUserTailExtra(userArg, access.UserID > 0, ",\n\t\t\tc.cur_ver"),
	)
	return selectSQL, args
}

func buildLibraryFallbackQuery(
	access UserAccess,
	libraryID int64,
	kind ItemKind,
	sortBy SortField,
	desc bool,
	offset, limit int,
) (string, []any) {
	var conds []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	libArg := addArg(libraryID)
	conds = append(conds,
		"ci.library_id = "+libArg,
		"ci.deleted_at IS NULL",
	)
	var kindArg string
	if kind != "" {
		kindArg = addArg(string(kind))
		conds = append(conds, "ci.kind = "+kindArg)
	}
	hasAccessFilter := false
	if access.MaxParentalRating != nil {
		hasAccessFilter = true
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	matchedMetaJoin := ""
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		hasAccessFilter = true
		matchedMetaJoin = "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id"
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", p))
	}

	whereSQL := strings.Join(conds, " AND ")
	userArg := addArg(access.UserID)
	limitArg := addArg(limit)
	offsetArg := addArg(offset)
	orderSQL := buildOrderByClause(sortBy, desc)

	// Query catalog_items directly inside page (never through a doubly-referenced
	// CTE) so PostgreSQL 17 uses partial sort indexes and stops after LIMIT rows.
	// Use O(1) trigger-maintained library_item_counts when no per-user rating/tag
	// filter restricts the count.
	var countedSQL string
	if !hasAccessFilter {
		if kindArg != "" {
			countedSQL = fmt.Sprintf(
				`counted AS (SELECT COALESCE((SELECT item_count FROM library_item_counts WHERE library_id = %s AND kind = %s), 0)::int AS total_count)`,
				libArg, kindArg,
			)
		} else {
			countedSQL = fmt.Sprintf(
				`counted AS (SELECT COALESCE((SELECT SUM(item_count) FROM library_item_counts WHERE library_id = %s), 0)::int AS total_count)`,
				libArg,
			)
		}
	} else {
		countedSQL = fmt.Sprintf(
			`counted AS (SELECT COUNT(*)::int AS total_count FROM catalog_items ci %s WHERE %s)`,
			matchedMetaJoin, whereSQL,
		)
	}

	selectSQL := fmt.Sprintf(`
		WITH %s,
		page_ids AS (
			SELECT ci.id
			FROM catalog_items ci
			%s
			WHERE %s
			ORDER BY %s
			LIMIT %s OFFSET %s
		),
		page AS (
			SELECT id, ROW_NUMBER() OVER () AS rn
			FROM page_ids
		),
		%s
		%s`,
		countedSQL, matchedMetaJoin, whereSQL, orderSQL, limitArg, offsetArg, pageDurationsCTE,
		buildCountedPageWithUserTail(userArg, access.UserID > 0))
	return selectSQL, args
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

func (r *PGRepository) getHomeLatestCache(key string) *homeLatestCacheEntry {
	r.homeLatestMu.RLock()
	defer r.homeLatestMu.RUnlock()
	if r.homeLatestCache == nil {
		return nil
	}
	entry := r.homeLatestCache[key]
	if entry == nil || time.Since(entry.cachedAt) >= homeLatestCacheTTL {
		return nil
	}
	return entry
}

func (r *PGRepository) storeHomeLatestCache(key string, version int64, items []ItemSummary, hasSeries bool) {
	staticItems := make([]ItemSummary, len(items))
	ids := make([]int64, len(items))
	hasContainers := false
	for i, it := range items {
		it.UserState = UserItemSummary{}
		staticItems[i] = it
		ids[i] = it.ID
		if it.Kind.IsContainer() {
			hasContainers = true
		}
	}
	entry := &homeLatestCacheEntry{
		version:       version,
		items:         staticItems,
		itemIDs:       ids,
		hasContainers: hasContainers,
		hasSeries:     hasSeries,
		cachedAt:      time.Now(),
	}
	r.homeLatestMu.Lock()
	defer r.homeLatestMu.Unlock()
	if r.homeLatestCache == nil {
		r.homeLatestCache = make(map[string]*homeLatestCacheEntry)
	}
	if len(r.homeLatestCache) >= homeLatestCacheMaxKeys {
		if _, exists := r.homeLatestCache[key]; !exists {
			clear(r.homeLatestCache)
		}
	}
	r.homeLatestCache[key] = entry
}

// QueryHomeFallback serves Home Resume, NextUp, and Latest sections directly from
// PostgreSQL 17 for degraded or unloaded libraries while enforcing UserAccess RBAC.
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

	canCacheLatest := !access.HasItemFilters()
	var (
		cacheKey     string
		cachedLatest *homeLatestCacheEntry
	)
	if canCacheLatest {
		cacheKey = homeLatestCacheKey(allowedLibs, limit)
		if entry := r.getHomeLatestCache(cacheKey); entry != nil && !entry.hasContainers {
			cachedLatest = entry
		}
	}

	// Pipeline Resume, NextUp (skipped when MVCC-verified library_item_counts
	// proves zero series exist in allowedLibs), and Latest (or MVCC-verified
	// Latest user-state hydration) in a single pgx.Batch (1 RTT).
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

	const latestVersionHydrateSQL = `
		SELECT
			(SELECT COALESCE(SUM(grid_version), 0)::bigint FROM library_grid_versions WHERE library_id = ANY($1::bigint[])) AS cur_ver,
			uis.item_id,
			uis.watched,
			uis.position_ms,
			uis.play_count,
			uis.favorite,
			uis.last_played_at
		FROM (SELECT 1) _anchor
		LEFT JOIN user_item_state uis ON uis.user_id = $2 AND uis.item_id = ANY($3::bigint[])`
	const latestVersionAndSeriesSQL = `
		SELECT
			COALESCE((SELECT SUM(grid_version) FROM library_grid_versions WHERE library_id = ANY($1::bigint[])), 0)::bigint,
			COALESCE((SELECT SUM(item_count) FROM library_item_counts WHERE library_id = ANY($1::bigint[]) AND kind = 'series'), 0)::int`

	if useLatestFastPath {
		if hasUser && len(cachedLatest.itemIDs) > 0 {
			batch.Queue(latestVersionHydrateSQL, allowedLibs, access.UserID, cachedLatest.itemIDs)
		} else {
			batch.Queue(latestVersionAndSeriesSQL, allowedLibs)
		}
	} else {
		latestSQL, latestArgs := buildHomeLatestQuery(access, allowedLibs, limit)
		batch.Queue(latestSQL, latestArgs...)
		if canCacheLatest {
			batch.Queue(latestVersionAndSeriesSQL, allowedLibs)
		}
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

	needLatestRefetch := false
	if useLatestFastPath {
		if hasUser && len(cachedLatest.itemIDs) > 0 {
			rows, err := br.Query()
			if err != nil {
				return nil, nil, nil, fmt.Errorf("catalog: home fallback latest hydrate: %w", err)
			}
			var (
				curVer int64
				states map[int64]UserItemSummary
			)
			for rows.Next() {
				var (
					ver        int64
					itemID     *int64
					watched    *bool
					posMS      *int64
					playCount  *int32
					favorite   *bool
					lastPlayed *time.Time
				)
				if err := rows.Scan(&ver, &itemID, &watched, &posMS, &playCount, &favorite, &lastPlayed); err != nil {
					rows.Close()
					return nil, nil, nil, fmt.Errorf("catalog: scan home fallback latest hydrate: %w", err)
				}
				curVer = ver
				if itemID != nil {
					if states == nil {
						states = make(map[int64]UserItemSummary, len(cachedLatest.itemIDs))
					}
					var st UserItemSummary
					if watched != nil {
						st.Watched = *watched
					}
					if posMS != nil {
						st.PositionMS = *posMS
					}
					if playCount != nil {
						st.PlayCount = *playCount
					}
					if favorite != nil {
						st.Favorite = *favorite
					}
					if lastPlayed != nil {
						st.LastPlayedUnix = lastPlayed.UTC().UnixMilli()
					}
					states[*itemID] = st
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			rows.Close()
			if curVer == cachedLatest.version {
				latest = make([]ItemSummary, len(cachedLatest.items))
				copy(latest, cachedLatest.items)
				for i := range latest {
					if st, ok := states[latest[i].ID]; ok {
						latest[i].UserState = st
					}
				}
			} else {
				needLatestRefetch = true
			}
		} else {
			var (
				curVer      int64
				seriesCount int
			)
			if err := br.QueryRow().Scan(&curVer, &seriesCount); err != nil {
				return nil, nil, nil, fmt.Errorf("catalog: home fallback latest version: %w", err)
			}
			if curVer == cachedLatest.version {
				latest = make([]ItemSummary, len(cachedLatest.items))
				copy(latest, cachedLatest.items)
			} else {
				needLatestRefetch = true
			}
		}
	} else {
		latest, err = scanRows("latest")
		if err != nil {
			return nil, nil, nil, err
		}
		if canCacheLatest {
			var (
				curVer      int64
				seriesCount int
			)
			if err := br.QueryRow().Scan(&curVer, &seriesCount); err == nil {
				r.storeHomeLatestCache(cacheKey, curVer, latest, seriesCount > 0)
			}
		}
	}

	if err := br.Close(); err != nil {
		return nil, nil, nil, fmt.Errorf("catalog: home fallback batch close: %w", err)
	}

	if needLatestRefetch {
		latest, err = r.queryHomeLatest(ctx, access, allowedLibs, limit)
		if err != nil {
			return nil, nil, nil, err
		}
		var (
			freshVer    int64
			seriesCount int
		)
		if verErr := r.pool.QueryRow(ctx, latestVersionAndSeriesSQL, allowedLibs).Scan(&freshVer, &seriesCount); verErr == nil {
			r.storeHomeLatestCache(cacheKey, freshVer, latest, seriesCount > 0)
			if hasUser && !runNextUpInBatch && seriesCount > 0 {
				nextUp, err = r.queryHomeNextUp(ctx, access, allowedLibs, limit)
				if err != nil {
					return nil, nil, nil, err
				}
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
	prefilterLimit := max(limit*2, 32)
	if prefilterLimit > 128 {
		prefilterLimit = 128
	}
	prefilterArg := addArg(prefilterLimit)
	limitArg := addArg(limit)

	// Materialize a small ordered prefix from user_item_state_resume_ordered_idx
	// (zero sort, immune to PG17 generic-plan join reordering against catalog_items),
	// then probe catalog_items_pkey via LATERAL and project ci columns directly so
	// PG17 stops at LIMIT matching items with zero duplicate PK re-lookups.
	selectSQL := fmt.Sprintf(`
		WITH user_resume AS MATERIALIZED (
			SELECT item_id, watched, position_ms, play_count, favorite, last_played_at
			FROM user_item_state
			WHERE user_id = %s
			  AND position_ms > 0
			  AND NOT watched
			ORDER BY last_played_at DESC NULLS LAST, item_id DESC
			LIMIT %s
		),
		page_raw AS (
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
			FROM user_resume uis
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
		LEFT JOIN catalog_orderings co ON co.item_id = p.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm ON cm.item_id = p.id
		LEFT JOIN page_durations dur ON dur.item_id = p.id
		ORDER BY p.rn ASC
	`, userArg, prefilterArg, pageMetaJoin, strings.Join(conds, " AND "), limitArg, pageDurationsCTE)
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
	seriesCap := max(limit*3, 24)
	if seriesCap > 60 {
		seriesCap = 60
	}
	prefilterSeriesCap := max(seriesCap*4, 128)
	if prefilterSeriesCap > 256 {
		prefilterSeriesCap = 256
	}
	prefilterSeriesCapArg := addArg(prefilterSeriesCap)
	seriesCapArg := addArg(seriesCap)
	limitArg := addArg(limit)

	epFilterSQL := ""
	if len(epAccessConds) > 0 {
		epFilterSQL = " AND " + strings.Join(epAccessConds, " AND ")
	}
	seriesFilterSQL := ""
	if len(seriesAccessConds) > 0 {
		seriesFilterSQL = " AND " + strings.Join(seriesAccessConds, " AND ")
	}

	// Drive directly from an Index-Only Scan on user_container_state_nextup_idx
	// (reading at most prefilterSeriesCap series instead of scanning every watched
	// item in user_item_state), validate series RBAC & default ordering scheme via
	// LATERAL PK lookups (preventing catalog_items hash joins even before ANALYZE),
	// then probe only the single next unwatched episode per series via LATERAL on
	// catalog_orderings_series_idx.
	selectSQL := fmt.Sprintf(`
		WITH raw_last_watched AS MATERIALIZED (
			SELECT
				ucs.container_id AS series_id,
				ucs.scheme,
				ucs.watched_count,
				ucs.last_watched_at AS series_last_played_at,
				ucs.last_watched_group_num AS last_group_num,
				ucs.last_watched_item_num AS last_item_num,
				ucs.last_watched_item_id AS last_ep_id
			FROM user_container_state ucs
			WHERE ucs.user_id = %s
			  AND ucs.container_kind = 'series'
			  AND ucs.watched_count > 0
			  AND ucs.last_watched_item_id IS NOT NULL
			ORDER BY ucs.last_watched_at DESC NULLS LAST, ucs.container_id ASC
			LIMIT %s
		),
		last_watched AS MATERIALIZED (
			SELECT
				lw.series_id,
				lw.scheme,
				lw.series_last_played_at,
				lw.last_group_num,
				lw.last_item_num,
				lw.last_ep_id
			FROM raw_last_watched lw
			CROSS JOIN LATERAL (
				SELECT 1
				FROM catalog_items s
				JOIN libraries l
					ON l.id = s.library_id
				   AND l.default_ordering_scheme = lw.scheme
				JOIN container_item_counts cic
					ON cic.container_id = s.id
				   AND cic.scheme = lw.scheme
				   AND cic.total_count > lw.watched_count
				%s
				WHERE s.id = lw.series_id
				  AND s.deleted_at IS NULL
				  AND s.kind = 'series'
				  AND s.library_id = ANY(%s)%s
				LIMIT 1
			) s
			ORDER BY lw.series_last_played_at DESC NULLS LAST, lw.series_id ASC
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
		page AS (
			SELECT
				nc.id,
				nc.series_last_played_at,
				ROW_NUMBER() OVER (ORDER BY nc.series_last_played_at DESC NULLS LAST, nc.series_id ASC, nc.id ASC) AS rn
			FROM next_candidate nc
			WHERE nc.position_ms = 0
			ORDER BY nc.series_last_played_at DESC NULLS LAST, nc.series_id ASC, nc.id ASC
			LIMIT %s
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
	`, userArg, prefilterSeriesCapArg, seriesMetaJoin, libsArg, seriesFilterSQL, seriesCapArg,
		epMetaJoin, epFilterSQL, userArg, limitArg, pageDurationsCTE, userArg)
	return selectSQL, args
}

// QueryLongTail executes arbitrary multi-facet queries (genre, tags, person/entity,
// release year range, video codec/resolution, watched/favorite state) directly
// against PostgreSQL 17 indexes using a single MVCC-consistent CTE query.
func (r *PGRepository) QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	if err := r.ensurePool(); err != nil {
		return nil, 0, err
	}
	selectSQL, args, ok := buildLongTailQuery(access, filter)
	if !ok {
		return nil, 0, nil
	}

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("catalog: long-tail query: %w", err)
	}
	defer rows.Close()

	var (
		items []ItemSummary
		total int
	)
	for rows.Next() {
		it, rowTotal, hasItem, err := scanPagedItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("catalog: scan long-tail item: %w", err)
		}
		total = rowTotal
		if hasItem {
			items = append(items, it)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func buildLongTailQuery(access UserAccess, filter LongTailFilter) (string, []any, bool) {
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	if filter.Limit < 0 {
		filter.Limit = 0
	}

	// Intersect requested libraries with user's authorized libraries.
	var allowedLibs []int64
	if len(filter.LibraryIDs) > 0 {
		for _, id := range filter.LibraryIDs {
			if access.AllowsLibrary(id) {
				allowedLibs = append(allowedLibs, id)
			}
		}
		if len(allowedLibs) == 0 {
			return "", nil, false
		}
	} else if !access.AllLibraries {
		for id := range access.AllowedLibraries {
			allowedLibs = append(allowedLibs, id)
		}
		if len(allowedLibs) == 0 {
			return "", nil, false
		}
	}

	var conds []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)

	var (
		libCondForCount  string
		kindCondForCount string
	)
	conds = append(conds, "ci.deleted_at IS NULL")
	if len(allowedLibs) == 1 {
		libArg := addArg(allowedLibs[0])
		conds = append(conds, "ci.library_id = "+libArg)
		libCondForCount = "library_id = " + libArg
	} else if len(allowedLibs) > 1 {
		libArg := addArg(allowedLibs)
		conds = append(conds, fmt.Sprintf("ci.library_id = ANY(%s)", libArg))
		libCondForCount = fmt.Sprintf("library_id = ANY(%s)", libArg)
	}
	if len(filter.Kinds) == 1 {
		kindArg := addArg(string(filter.Kinds[0]))
		conds = append(conds, "ci.kind = "+kindArg)
		kindCondForCount = "kind = " + kindArg
	} else if len(filter.Kinds) > 1 {
		ks := make([]string, len(filter.Kinds))
		for i, k := range filter.Kinds {
			ks[i] = string(k)
		}
		kindArg := addArg(ks)
		conds = append(conds, fmt.Sprintf("ci.kind = ANY(%s)", kindArg))
		kindCondForCount = fmt.Sprintf("kind = ANY(%s)", kindArg)
	}
	hasAccessFilter := access.MaxParentalRating != nil || len(normalizeBlockedTagsLower(access.BlockedTags)) > 0
	normGenres := normalizeBlockedTagsLower(filter.Genres)
	normTags := normalizeBlockedTagsLower(filter.Tags)
	hasComplexFacet := len(normTags) > 0 ||
		filter.EntityID != 0 ||
		filter.YearMin != nil ||
		filter.YearMax != nil ||
		strings.TrimSpace(filter.NameStartsWith) != "" ||
		filter.Codec != "" ||
		filter.MinHeight > 0 ||
		filter.MaxHeight > 0 ||
		filter.Favorite != nil
	isTitleSort := filter.SortBy == "" || filter.SortBy == SortBySortTitle

	// Hot-facet O(LIMIT) fast paths when no per-user access filter or complex
	// multi-facet predicate restricts the query: avoids materializing and sorting
	// tens of thousands of rows inside a doubly-referenced matched CTE.
	if !hasAccessFilter && !hasComplexFacet {
		// 3A. Single-genre grid (e.g. Genres=Sci-Fi, SortBy=SortTitle):
		// O(1) total_count from library_genre_counts + O(LIMIT) Index-Only Scan
		// on catalog_item_genres_pkey (genre, library_id, sort_title_lower, item_id) INCLUDE (kind).
		if isTitleSort && len(normGenres) == 1 && len(filter.Years) == 0 && filter.Watched == nil {
			genreArg := addArg(normGenres[0])
			limitArg := addArg(filter.Limit)
			offsetArg := addArg(filter.Offset)

			gConds := []string{fmt.Sprintf(`g.genre = (%s COLLATE "C")`, genreArg)}
			cConds := []string{fmt.Sprintf(`genre = (%s COLLATE "C")`, genreArg)}
			if len(allowedLibs) == 1 {
				gConds = append(gConds, "g.library_id = "+libCondForCount[len("library_id = "):])
				cConds = append(cConds, libCondForCount)
			} else if len(allowedLibs) > 1 {
				gConds = append(gConds, "g."+libCondForCount)
				cConds = append(cConds, libCondForCount)
			}
			if len(filter.Kinds) == 1 {
				gConds = append(gConds, "g."+kindCondForCount)
				cConds = append(cConds, kindCondForCount)
			} else if len(filter.Kinds) > 1 {
				gConds = append(gConds, "g."+kindCondForCount)
				cConds = append(cConds, kindCondForCount)
			}

			var countedSQL string
			if len(allowedLibs) == 1 && len(filter.Kinds) == 1 {
				countedSQL = fmt.Sprintf(
					`counted AS (SELECT COALESCE((SELECT item_count FROM library_genre_counts WHERE %s), 0)::int AS total_count)`,
					strings.Join(cConds, " AND "),
				)
			} else {
				countedSQL = fmt.Sprintf(
					`counted AS (SELECT COALESCE((SELECT SUM(item_count) FROM library_genre_counts WHERE %s), 0)::int AS total_count)`,
					strings.Join(cConds, " AND "),
				)
			}
			gOrder := `g.sort_title_lower COLLATE "C" ASC, g.item_id ASC`
			if filter.Desc {
				gOrder = `g.sort_title_lower COLLATE "C" DESC, g.item_id DESC`
			}
			selectSQL := fmt.Sprintf(`
				WITH %s,
				page_ids AS (
					SELECT g.item_id AS id
					FROM catalog_item_genres g
					WHERE %s
					ORDER BY %s
					LIMIT %s OFFSET %s
				),
				page AS (
					SELECT id, ROW_NUMBER() OVER () AS rn
					FROM page_ids
				),
				%s
				%s`,
				countedSQL, strings.Join(gConds, " AND "), gOrder, limitArg, offsetArg, pageDurationsCTE,
				buildCountedPageWithUserTail(userArg, access.UserID > 0),
			)
			return selectSQL, args, true
		}

		// 3B. Single release-year grid (e.g. Years=2020, SortBy=SortTitle):
		// Index-Only COUNT(*) + O(LIMIT) Index-Only Scan on catalog_items_lib_year_sort_active_idx.
		if isTitleSort && len(filter.Years) == 1 && len(normGenres) == 0 && filter.Watched == nil {
			yearArg := addArg(filter.Years[0])
			limitArg := addArg(filter.Limit)
			offsetArg := addArg(filter.Offset)
			yearConds := append(append([]string(nil), conds...), "ci.release_year = "+yearArg)
			yearWhere := strings.Join(yearConds, " AND ")
			orderSQL := buildOrderByClause(filter.SortBy, filter.Desc)

			selectSQL := fmt.Sprintf(`
				WITH counted AS (
					SELECT COUNT(*)::int AS total_count
					FROM catalog_items ci
					WHERE %s
				),
				page_ids AS (
					SELECT ci.id
					FROM catalog_items ci
					WHERE %s
					ORDER BY %s
					LIMIT %s OFFSET %s
				),
				page AS (
					SELECT id, ROW_NUMBER() OVER () AS rn
					FROM page_ids
				),
				%s
				%s`,
				yearWhere, yearWhere, orderSQL, limitArg, offsetArg, pageDurationsCTE,
				buildCountedPageWithUserTail(userArg, access.UserID > 0),
			)
			return selectSQL, args, true
		}

		// 3C. Unwatched / Watched grid (e.g. IsPlayed=false or IsPlayed=true):
		// For unwatched: O(1) library_item_counts minus user's watched count
		// (via user_item_state_watched_idx) + streaming NOT EXISTS anti-join
		// stopping immediately at LIMIT + OFFSET instead of sorting 50k rows.
		// For watched: drive directly from user_item_state_watched_idx instead
		// of scanning the full library.
		if filter.Watched != nil && len(normGenres) == 0 && len(filter.Years) == 0 && access.UserID > 0 {
			limitArg := addArg(filter.Limit)
			offsetArg := addArg(filter.Offset)
			orderSQL := buildOrderByClause(filter.SortBy, filter.Desc)
			baseWhere := strings.Join(conds, " AND ")

			if !*filter.Watched {
				var countPreds []string
				if libCondForCount != "" {
					countPreds = append(countPreds, libCondForCount)
				}
				if kindCondForCount != "" {
					countPreds = append(countPreds, kindCondForCount)
				}
				var totalLibExpr string
				if len(allowedLibs) == 1 && len(filter.Kinds) == 1 {
					totalLibExpr = fmt.Sprintf(`COALESCE((SELECT item_count FROM library_item_counts WHERE %s), 0)::int`, strings.Join(countPreds, " AND "))
				} else if len(countPreds) > 0 {
					totalLibExpr = fmt.Sprintf(`COALESCE((SELECT SUM(item_count) FROM library_item_counts WHERE %s), 0)::int`, strings.Join(countPreds, " AND "))
				} else {
					totalLibExpr = `COALESCE((SELECT SUM(item_count) FROM library_item_counts), 0)::int`
				}
				selectSQL := fmt.Sprintf(`
					WITH counted AS (
						SELECT GREATEST(
							0,
							%s - (
								SELECT COUNT(*)::int
								FROM user_item_state uis
								JOIN catalog_items ci ON ci.id = uis.item_id
								WHERE uis.user_id = %s
								  AND uis.watched
								  AND %s
							)
						)::int AS total_count
					),
					page_ids AS (
						SELECT ci.id
						FROM catalog_items ci
						WHERE %s
						  AND NOT EXISTS (
							SELECT 1
							FROM user_item_state uis
							WHERE uis.user_id = %s
							  AND uis.item_id = ci.id
							  AND uis.watched
						  )
						ORDER BY %s
						LIMIT %s OFFSET %s
					),
					page AS (
						SELECT id, ROW_NUMBER() OVER () AS rn
						FROM page_ids
					),
					%s
					%s`,
					totalLibExpr, userArg, baseWhere,
					baseWhere, userArg, orderSQL, limitArg, offsetArg,
					pageDurationsCTE,
					buildCountedPageWithUserTail(userArg, true),
				)
				return selectSQL, args, true
			}

			selectSQL := fmt.Sprintf(`
				WITH matched AS (
					SELECT ci.id, ci.sort_title, ci.added_at, ci.premiere_date, ci.release_year, ci.community_rating
					FROM user_item_state uis
					JOIN catalog_items ci ON ci.id = uis.item_id
					WHERE uis.user_id = %s
					  AND uis.watched
					  AND %s
				),
				counted AS (SELECT COUNT(*)::int AS total_count FROM matched),
				page_ids AS (
					SELECT ci.id
					FROM matched ci
					ORDER BY %s
					LIMIT %s OFFSET %s
				),
				page AS (
					SELECT id, ROW_NUMBER() OVER () AS rn
					FROM page_ids
				),
				%s
				%s`,
				userArg, baseWhere, orderSQL, limitArg, offsetArg, pageDurationsCTE,
				buildCountedPageWithUserTail(userArg, true),
			)
			return selectSQL, args, true
		}
	}

	hasFacetOrAccessFilter := false
	if access.MaxParentalRating != nil {
		hasFacetOrAccessFilter = true
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}

	needMetaJoin := false
	requireMetaRow := false
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		hasFacetOrAccessFilter = true
		needMetaJoin = true
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", p))
	}
	if len(normGenres) > 0 {
		hasFacetOrAccessFilter = true
		needMetaJoin = true
		requireMetaRow = true
		p := addArg(normGenres)
		conds = append(conds, fmt.Sprintf("cm.genres && %s::text[]", p))
	}
	if len(normTags) > 0 {
		hasFacetOrAccessFilter = true
		needMetaJoin = true
		requireMetaRow = true
		p := addArg(normTags)
		conds = append(conds, tagsMatchSQL("cm.tags", p))
	}
	if filter.EntityID != 0 {
		hasFacetOrAccessFilter = true
		conds = append(conds, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM item_entities ie WHERE ie.item_id = ci.id AND ie.entity_id = %s)",
			addArg(filter.EntityID),
		))
	}
	if filter.YearMin != nil {
		hasFacetOrAccessFilter = true
		conds = append(conds, fmt.Sprintf("ci.release_year >= %s", addArg(*filter.YearMin)))
	}
	if filter.YearMax != nil {
		hasFacetOrAccessFilter = true
		conds = append(conds, fmt.Sprintf("ci.release_year <= %s", addArg(*filter.YearMax)))
	}
	if len(filter.Years) > 0 {
		hasFacetOrAccessFilter = true
		conds = append(conds, fmt.Sprintf("ci.release_year = ANY(%s::smallint[])", addArg(filter.Years)))
	}
	if prefix := strings.TrimSpace(filter.NameStartsWith); prefix != "" {
		hasFacetOrAccessFilter = true
		if prefix == "#" {
			conds = append(conds, `COALESCE(NULLIF(btrim(ci.sort_title), ''), btrim(ci.title)) ~ '^[^[:alpha:]]'`)
		} else {
			p := addArg(escapeILIKE(prefix) + "%")
			conds = append(conds, fmt.Sprintf(`(ci.title ILIKE %s ESCAPE '\' OR ci.sort_title ILIKE %s ESCAPE '\')`, p, p))
		}
	}
	if filter.Codec != "" || filter.MinHeight > 0 || filter.MaxHeight > 0 {
		hasFacetOrAccessFilter = true
		var streamConds []string
		streamConds = append(streamConds, "ms.kind = 'video'")
		if filter.Codec != "" {
			streamConds = append(streamConds, fmt.Sprintf("lower(ms.codec) = lower(%s)", addArg(filter.Codec)))
		}
		if filter.MinHeight > 0 {
			streamConds = append(streamConds, fmt.Sprintf("ms.height >= %s", addArg(filter.MinHeight)))
		}
		if filter.MaxHeight > 0 {
			streamConds = append(streamConds, fmt.Sprintf("ms.height <= %s", addArg(filter.MaxHeight)))
		}
		conds = append(conds, fmt.Sprintf(`EXISTS (
			SELECT 1
			FROM (
				SELECT ps.asset_id
				FROM media_versions mv
				JOIN playable_segments ps ON ps.version_id = mv.id
				WHERE mv.item_id = ci.id
				UNION ALL
				SELECT ma.id AS asset_id
				FROM media_versions mv
				JOIN media_assets ma ON ma.version_id = mv.id
				WHERE mv.item_id = ci.id
			) va
			JOIN media_assets ma ON ma.id = va.asset_id AND ma.status = 'active'
			JOIN media_streams ms ON ms.asset_id = ma.id
			WHERE %s
		)`, strings.Join(streamConds, " AND ")))
	}

	needUserJoin := false
	if filter.Watched != nil {
		hasFacetOrAccessFilter = true
		needUserJoin = true
		if *filter.Watched {
			conds = append(conds, "COALESCE(uis.watched, FALSE) = TRUE")
		} else {
			conds = append(conds, "COALESCE(uis.watched, FALSE) = FALSE")
		}
	}
	if filter.Favorite != nil {
		hasFacetOrAccessFilter = true
		needUserJoin = true
		if *filter.Favorite {
			conds = append(conds, "COALESCE(uis.favorite, FALSE) = TRUE")
		} else {
			conds = append(conds, "COALESCE(uis.favorite, FALSE) = FALSE")
		}
	}

	var matchedJoins []string
	if needMetaJoin {
		if requireMetaRow {
			matchedJoins = append(matchedJoins, "JOIN catalog_metadata cm ON cm.item_id = ci.id")
		} else {
			matchedJoins = append(matchedJoins, "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id")
		}
	}
	if needUserJoin {
		matchedJoins = append(matchedJoins, fmt.Sprintf("LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = %s", userArg))
	}

	whereSQL := "TRUE"
	if len(conds) > 0 {
		whereSQL = strings.Join(conds, " AND ")
	}

	limitArg := addArg(filter.Limit)
	offsetArg := addArg(filter.Offset)
	orderSQL := buildOrderByClause(filter.SortBy, filter.Desc)

	// Fast path when no facet or per-user access filter restricts the result set:
	// read total_count in O(1) from trigger-maintained library_item_counts and query
	// catalog_items directly inside page (avoiding a doubly-referenced matched CTE)
	// so PostgreSQL 17 walks partial sort indexes and stops after LIMIT + OFFSET rows.
	if !hasFacetOrAccessFilter {
		var countPreds []string
		if libCondForCount != "" {
			countPreds = append(countPreds, libCondForCount)
		}
		if kindCondForCount != "" {
			countPreds = append(countPreds, kindCondForCount)
		}
		var countedSQL string
		if len(allowedLibs) == 1 && len(filter.Kinds) == 1 {
			countedSQL = fmt.Sprintf(
				`counted AS (SELECT COALESCE((SELECT item_count FROM library_item_counts WHERE %s), 0)::int AS total_count)`,
				strings.Join(countPreds, " AND "),
			)
		} else if len(countPreds) > 0 {
			countedSQL = fmt.Sprintf(
				`counted AS (SELECT COALESCE((SELECT SUM(item_count) FROM library_item_counts WHERE %s), 0)::int AS total_count)`,
				strings.Join(countPreds, " AND "),
			)
		} else {
			countedSQL = `counted AS (SELECT COALESCE((SELECT SUM(item_count) FROM library_item_counts), 0)::int AS total_count)`
		}
		selectSQL := fmt.Sprintf(`
			WITH %s,
			page_ids AS (
				SELECT ci.id
				FROM catalog_items ci
				WHERE %s
				ORDER BY %s
				LIMIT %s OFFSET %s
			),
			page AS (
				SELECT id, ROW_NUMBER() OVER () AS rn
				FROM page_ids
			),
			%s
			%s`,
			countedSQL, whereSQL, orderSQL, limitArg, offsetArg, pageDurationsCTE,
			buildCountedPageWithUserTail(userArg, access.UserID > 0))
		return selectSQL, args, true
	}

	selectSQL := fmt.Sprintf(`
		WITH matched AS (
			SELECT ci.id, ci.sort_title, ci.added_at, ci.premiere_date, ci.release_year, ci.community_rating
			FROM catalog_items ci
			%s
			WHERE %s
		),
		counted AS (SELECT COUNT(*)::int AS total_count FROM matched),
		page_ids AS (
			SELECT ci.id
			FROM matched ci
			ORDER BY %s
			LIMIT %s OFFSET %s
		),
		page AS (
			SELECT id, ROW_NUMBER() OVER () AS rn
			FROM page_ids
		),
		%s
		%s`,
		strings.Join(matchedJoins, "\n\t\t\t"), whereSQL, orderSQL, limitArg, offsetArg, pageDurationsCTE,
		buildCountedPageWithUserTail(userArg, access.UserID > 0))
	return selectSQL, args, true
}

// QuerySearchFallback performs case-insensitive ILIKE search on title and original_title
// across authorized libraryIDs directly against PostgreSQL 17 when CQRS shards are degraded
// or unloaded, enforcing kinds, MaxParentalRating, BlockedTags, and user playstate hydration.
func (r *PGRepository) QuerySearchFallback(
	ctx context.Context,
	access UserAccess,
	libraryIDs []int64,
	query string,
	kinds []ItemKind,
	limit int,
) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	q := strings.TrimSpace(query)
	if q == "" || limit <= 0 || len(libraryIDs) == 0 {
		return nil, nil
	}

	allowedLibs := make([]int64, 0, len(libraryIDs))
	for _, id := range libraryIDs {
		if access.AllowsLibrary(id) {
			allowedLibs = append(allowedLibs, id)
		}
	}
	if len(allowedLibs) == 0 {
		return nil, nil
	}

	selectSQL, args := buildSearchFallbackSQL(r.hasPGSearch(ctx), access, allowedLibs, q, kinds, limit)

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: search fallback: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan search fallback item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func buildSearchFallbackQuery(
	access UserAccess,
	allowedLibs []int64,
	query string,
	kinds []ItemKind,
	limit int,
) (string, []any) {
	return buildSearchFallbackSQL(false, access, allowedLibs, query, kinds, limit)
}

func buildSearchFallbackSQL(
	usePGSearch bool,
	access UserAccess,
	allowedLibs []int64,
	query string,
	kinds []ItemKind,
	limit int,
) (string, []any) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	var (
		libsArg      string
		singleLibArg string
		libCond      string
	)
	if len(allowedLibs) == 1 {
		singleLibArg = addArg(allowedLibs[0])
		libCond = fmt.Sprintf("ci.library_id = %s", singleLibArg)
	} else {
		libsArg = addArg(allowedLibs)
		libCond = fmt.Sprintf("ci.library_id = ANY(%s)", libsArg)
	}

	conds := []string{
		libCond,
		"ci.deleted_at IS NULL",
	}
	kindStrs := normalizeItemKindStrings(kinds)
	kindArg := ""
	if len(kindStrs) > 0 {
		kindArg = addArg(kindStrs)
		conds = append(conds, fmt.Sprintf("ci.kind = ANY(%s::text[])", kindArg))
	}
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

	tailSQL := buildPageItemWithUserTail(userArg, access.UserID > 0)

	if usePGSearch {
		queryArg := addArg(escapeParadeDBQuery(query))
		conds = append(conds, fmt.Sprintf("ci.id @@@ paradedb.parse(%s)", queryArg))
		limitArg := addArg(limit)

		selectSQL := fmt.Sprintf(`
		WITH page AS (
			SELECT
				ci.id,
				ROW_NUMBER() OVER (
					ORDER BY paradedb.score(ci.id) DESC, ci.id ASC
				) AS rn
			FROM catalog_items ci
			%s
			WHERE %s
			ORDER BY paradedb.score(ci.id) DESC, ci.id ASC
			LIMIT %s
		),
		%s
		%s`,
			pageMetaJoin, strings.Join(conds, " AND "),
			limitArg, pageDurationsCTE, tailSQL,
		)
		return selectSQL, args
	}

	// Stock PG17 fallback: fold query tokens via textfold.NormalizeSearchText so multi-token,
	// tags, release year, and folded CJK/diacritics match ci.search_text (maintained by
	// catalog_items_search_*_trg). Isolate GIN-indexable predicates (cjk_bigrams @> for
	// >=2-rune non-ASCII tokens, or search_text ILIKE for >=3-rune tokens) inside a
	// MATERIALIZED search_hits CTE without library_id so PG17 always chooses the GIN
	// index instead of scanning catalog_items_library_active_idx when stats are stale.
	folded := textfold.NormalizeSearchText(query)
	tokens := strings.Fields(folded)
	if len(tokens) == 0 {
		tokens = []string{strings.TrimSpace(query)}
	}
	var allCJK []string
	var seenCJK map[string]struct{}
	var tokenConds []string
	for _, tok := range tokens {
		bigrams := extractCJKQueryBigrams(tok)
		for _, bg := range bigrams {
			if seenCJK == nil {
				seenCJK = make(map[string]struct{})
			}
			if _, dup := seenCJK[bg]; !dup {
				seenCJK[bg] = struct{}{}
				allCJK = append(allCJK, bg)
			}
		}
		// When a token is purely a single 2-rune non-ASCII bigram (e.g. "星际"),
		// ci.cjk_bigrams @> ARRAY[tok] is an exact substring match and skips a
		// redundant UTF-8 ILIKE recheck on every GIN candidate row.
		if isExactCJKBigram(tok) {
			continue
		}
		tokArg := addArg("%" + escapeILIKE(tok) + "%")
		tokenConds = append(tokenConds, fmt.Sprintf(`ci.search_text LIKE %s ESCAPE '\'`, tokArg))
	}

	lowerTrimmed := strings.ToLower(strings.TrimSpace(query))
	lowerQueryArg := addArg(lowerTrimmed)

	// Build shared prefix-probe CTEs (title_prefix_raw, orig_prefix_raw, exact_prefix)
	// using per-library active COLLATE "C" B-Tree prefix indexes with explicit
	// [lower, upper) range bounds so PG17 generic prepared plans always use an Index
	// Scan, project (id, rank, sort_k) directly without redundant PK re-lookups, and
	// enforce all item/RBAC filters (kind, parental_rating, blocked_tags) before LIMIT.
	// For single-library queries we emit a scalar `library_id = $n` predicate (and
	// for 2..8 libraries an exact-cardinality VALUES clause) instead of `unnest($n)`
	// so PG17's generic-plan cost estimate is not inflated 10x by unnest's default
	// 10-row estimate, ensuring generic prepared plans are cached after call #5.
	var libSourceSQL string
	if singleLibArg == "" {
		if len(allowedLibs) <= 8 {
			valRows := make([]string, len(allowedLibs))
			for i := range allowedLibs {
				valRows[i] = fmt.Sprintf("((%s::bigint[])[%d])", libsArg, i+1)
			}
			libSourceSQL = fmt.Sprintf("(VALUES %s) AS lib(id)", strings.Join(valRows, ", "))
		} else {
			libSourceSQL = fmt.Sprintf("unnest(%s::bigint[]) AS lib(id)", libsArg)
		}
	}

	buildPrefixCTEs := func(upperPrefixArg, limExpr string) string {
		prefixExtraConds := ""
		if len(conds) > 2 {
			prefixExtraConds = "\n\t\t\t\t\t  AND " + strings.Join(conds[2:], "\n\t\t\t\t\t  AND ")
		}
		if singleLibArg != "" {
			return fmt.Sprintf(`WITH title_prefix_raw AS MATERIALIZED (
				SELECT
					ci.id,
					CASE WHEN lower(ci.title) = %s THEN 0 ELSE 1 END AS rank,
					lower(ci.sort_title) COLLATE "C" AS sort_k
				FROM catalog_items ci
				%s
				WHERE ci.library_id = %s
				  AND ci.deleted_at IS NULL%s
				  AND lower(ci.title) COLLATE "C" >= (%s COLLATE "C")
				  AND lower(ci.title) COLLATE "C" < (%s COLLATE "C")
				ORDER BY lower(ci.title) COLLATE "C" ASC, ci.id ASC
				LIMIT %s
			),
			orig_prefix_raw AS MATERIALIZED (
				SELECT
					ci.id,
					CASE WHEN lower(ci.original_title) = %s THEN 0 ELSE 1 END AS rank,
					lower(ci.sort_title) COLLATE "C" AS sort_k
				FROM catalog_items ci
				%s
				WHERE ci.library_id = %s
				  AND ci.deleted_at IS NULL%s
				  AND ci.original_title <> ''
				  AND lower(ci.original_title) COLLATE "C" >= (%s COLLATE "C")
				  AND lower(ci.original_title) COLLATE "C" < (%s COLLATE "C")
				ORDER BY lower(ci.original_title) COLLATE "C" ASC, ci.id ASC
				LIMIT %s
			),
			exact_prefix AS MATERIALIZED (
				SELECT
					id,
					MIN(rank) AS rank,
					MIN(sort_k) AS sort_k
				FROM (
					SELECT id, rank, sort_k FROM title_prefix_raw
					UNION ALL
					SELECT id, rank, sort_k FROM orig_prefix_raw
				) raw_hits
				GROUP BY id
				ORDER BY MIN(rank) ASC, MIN(sort_k) ASC, id ASC
				LIMIT %s
			)`,
				lowerQueryArg, pageMetaJoin, singleLibArg, prefixExtraConds, lowerQueryArg, upperPrefixArg, limExpr,
				lowerQueryArg, pageMetaJoin, singleLibArg, prefixExtraConds, lowerQueryArg, upperPrefixArg, limExpr,
				limExpr,
			)
		}
		return fmt.Sprintf(`WITH title_prefix_raw AS MATERIALIZED (
				SELECT hit.id, hit.rank, hit.sort_k
				FROM %s
				CROSS JOIN LATERAL (
					SELECT
						ci.id,
						CASE WHEN lower(ci.title) = %s THEN 0 ELSE 1 END AS rank,
						lower(ci.sort_title) COLLATE "C" AS sort_k
					FROM catalog_items ci
					%s
					WHERE ci.library_id = lib.id
					  AND ci.deleted_at IS NULL%s
					  AND lower(ci.title) COLLATE "C" >= (%s COLLATE "C")
					  AND lower(ci.title) COLLATE "C" < (%s COLLATE "C")
					ORDER BY lower(ci.title) COLLATE "C" ASC, ci.id ASC
					LIMIT %s
				) hit
			),
			orig_prefix_raw AS MATERIALIZED (
				SELECT hit.id, hit.rank, hit.sort_k
				FROM %s
				CROSS JOIN LATERAL (
					SELECT
						ci.id,
						CASE WHEN lower(ci.original_title) = %s THEN 0 ELSE 1 END AS rank,
						lower(ci.sort_title) COLLATE "C" AS sort_k
					FROM catalog_items ci
					%s
					WHERE ci.library_id = lib.id
					  AND ci.deleted_at IS NULL%s
					  AND ci.original_title <> ''
					  AND lower(ci.original_title) COLLATE "C" >= (%s COLLATE "C")
					  AND lower(ci.original_title) COLLATE "C" < (%s COLLATE "C")
					ORDER BY lower(ci.original_title) COLLATE "C" ASC, ci.id ASC
					LIMIT %s
				) hit
			),
			exact_prefix AS MATERIALIZED (
				SELECT
					id,
					MIN(rank) AS rank,
					MIN(sort_k) AS sort_k
				FROM (
					SELECT id, rank, sort_k FROM title_prefix_raw
					UNION ALL
					SELECT id, rank, sort_k FROM orig_prefix_raw
				) raw_hits
				GROUP BY id
				ORDER BY MIN(rank) ASC, MIN(sort_k) ASC, id ASC
				LIMIT %s
			)`,
			libSourceSQL, lowerQueryArg, pageMetaJoin, prefixExtraConds, lowerQueryArg, upperPrefixArg, limExpr,
			libSourceSQL, lowerQueryArg, pageMetaJoin, prefixExtraConds, lowerQueryArg, upperPrefixArg, limExpr,
			limExpr,
		)
	}

	// O(K) fast path for single 2-rune CJK bigram queries (e.g. "星际"):
	// 1. Exact/prefix matches (rank 0/1) resolve in O(LIMIT) via exact_prefix.
	// 2. Substring matches (rank 2) are InitPlan-gated behind
	//    `(SELECT COUNT(*) FROM exact_prefix) < limit`; when needed, they run an
	//    Index-Only Scan per accessible library on catalog_item_cjk_bigrams_pkey
	//    in pre-sorted order and stop after O(limit) rows.
	// 3. Inline small bounded LIMIT values (1..100) as integer literals so PG17
	//    knows exact CTE row counts in generic plans and caches the generic plan
	//    after call #5 instead of re-planning on 100% of calls.
	if upperPrefix, ok := nextUTF8PrefixBound(lowerTrimmed); ok && len(tokens) == 1 && len(allCJK) == 1 && len(tokenConds) == 0 {
		bgArg := addArg(allCJK[0])
		upperPrefixArg := addArg(upperPrefix)
		var (
			cjkLimitExpr    string
			cjkSubLimitExpr string
		)
		if limit > 0 && limit <= 100 {
			cjkLimitExpr = strconv.Itoa(limit)
			cjkSubLimitExpr = strconv.Itoa(limit * 2)
		} else {
			cjkLimitExpr = addArg(limit)
			cjkSubLimitExpr = addArg(limit * 2)
		}

		subKindCond := ""
		if kindArg != "" {
			subKindCond = fmt.Sprintf("\n\t\t\t\t\t  AND b.kind = ANY(%s::text[])", kindArg)
		}
		subFilterJoin := ""
		if access.HasItemFilters() {
			subFilterJoin = fmt.Sprintf(`
					CROSS JOIN LATERAL (
						SELECT 1
						FROM catalog_items ci
						%s
						WHERE ci.id = b.item_id
						  AND %s
						LIMIT 1
					) ok`, pageMetaJoin, strings.Join(conds, " AND "))
		}

		var subHitsSQL string
		if singleLibArg != "" {
			subHitsSQL = fmt.Sprintf(`sub_hits AS (
				SELECT
					raw.id,
					2 AS rank,
					raw.sort_k
				FROM (
					SELECT
						b.item_id AS id,
						b.sort_title_lower AS sort_k
					FROM catalog_item_cjk_bigrams b%s
					WHERE (SELECT COUNT(*) FROM exact_prefix) < %s
					  AND b.bigram = (%s COLLATE "C")
					  AND b.library_id = %s%s
					ORDER BY b.sort_title_lower COLLATE "C" ASC, b.item_id ASC
					LIMIT %s
				) raw
				WHERE NOT EXISTS (SELECT 1 FROM exact_prefix ep WHERE ep.id = raw.id)
			)`, subFilterJoin, cjkLimitExpr, bgArg, singleLibArg, subKindCond, cjkSubLimitExpr)
		} else {
			subHitsSQL = fmt.Sprintf(`sub_hits AS (
				SELECT
					hit.id,
					2 AS rank,
					hit.sort_k
				FROM %s
				CROSS JOIN LATERAL (
					SELECT
						b.item_id AS id,
						b.sort_title_lower AS sort_k
					FROM catalog_item_cjk_bigrams b%s
					WHERE b.bigram = (%s COLLATE "C")
					  AND b.library_id = lib.id%s
					ORDER BY b.sort_title_lower COLLATE "C" ASC, b.item_id ASC
					LIMIT %s
				) hit
				WHERE (SELECT COUNT(*) FROM exact_prefix) < %s
				  AND NOT EXISTS (SELECT 1 FROM exact_prefix ep WHERE ep.id = hit.id)
			)`, libSourceSQL, subFilterJoin, bgArg, subKindCond, cjkSubLimitExpr, cjkLimitExpr)
		}

		selectSQL := fmt.Sprintf(`
			%s,
			%s,
			page AS (
				SELECT top.id, ROW_NUMBER() OVER () AS rn
				FROM (
					SELECT id, rank, sort_k FROM exact_prefix
					UNION ALL
					SELECT id, rank, sort_k FROM sub_hits
					ORDER BY rank ASC, sort_k ASC, id ASC
					LIMIT %s
				) top
			),
			%s
			%s`,
			buildPrefixCTEs(upperPrefixArg, cjkLimitExpr),
			subHitsSQL,
			cjkLimitExpr,
			pageDurationsCTE, tailSQL,
		)
		return selectSQL, args
	}

	// 3-tier O(K) InitPlan cascade for single ASCII alphanumeric word queries
	// (e.g. "Cosmos" or mid-title word "Odyssey"):
	// 1. exact_prefix (rank 0/1): COLLATE "C" prefix B-Tree index scan.
	// 2. token_hits (rank 2): InitPlan-gated O(LIMIT) Index-Only Scan on
	//    catalog_item_search_tokens_pkey (token, library_id, sort_title_lower,
	//    item_id) INCLUDE (kind) when exact_prefix has < limit rows.
	// 3. sub_hits (rank 2): InitPlan-gated pg_trgm fallback ONLY when exact_prefix
	//    + token_hits still have < limit rows (preserving partial mid-word recall).
	if upperPrefix, ok := nextUTF8PrefixBound(lowerTrimmed); ok && len(tokens) == 1 && len(allCJK) == 0 && len(tokenConds) == 1 && isExactASCIIAlnumToken(tokens[0]) {
		upperPrefixArg := addArg(upperPrefix)
		tokExactArg := addArg(tokens[0])
		var (
			enLimitExpr    string
			enSubLimitExpr string
		)
		if !access.HasItemFilters() && limit > 0 && limit <= 100 {
			enLimitExpr = strconv.Itoa(limit)
			enSubLimitExpr = strconv.Itoa(limit * 2)
		} else {
			enLimitExpr = addArg(limit)
			enSubLimitExpr = addArg(limit * 2)
		}

		tokKindCond := ""
		if kindArg != "" {
			tokKindCond = fmt.Sprintf("\n\t\t\t\t\t  AND t.kind = ANY(%s::text[])", kindArg)
		}
		tokFilterJoin := ""
		if access.HasItemFilters() {
			tokFilterJoin = fmt.Sprintf(`
					CROSS JOIN LATERAL (
						SELECT 1
						FROM catalog_items ci
						%s
						WHERE ci.id = t.item_id
						  AND %s
						LIMIT 1
					) ok`, pageMetaJoin, strings.Join(conds, " AND "))
		}

		var tokenHitsSQL string
		if singleLibArg != "" {
			tokenHitsSQL = fmt.Sprintf(`token_hits AS MATERIALIZED (
				SELECT
					raw.id,
					2 AS rank,
					raw.sort_k
				FROM (
					SELECT
						t.item_id AS id,
						t.sort_title_lower AS sort_k
					FROM catalog_item_search_tokens t%s
					WHERE (SELECT COUNT(*) FROM exact_prefix) < %s
					  AND t.token = (%s COLLATE "C")
					  AND t.library_id = %s%s
					ORDER BY t.sort_title_lower COLLATE "C" ASC, t.item_id ASC
					LIMIT %s
				) raw
				WHERE NOT EXISTS (SELECT 1 FROM exact_prefix ep WHERE ep.id = raw.id)
			)`, tokFilterJoin, enLimitExpr, tokExactArg, singleLibArg, tokKindCond, enSubLimitExpr)
		} else {
			tokenHitsSQL = fmt.Sprintf(`token_hits AS MATERIALIZED (
				SELECT
					hit.id,
					2 AS rank,
					hit.sort_k
				FROM %s
				CROSS JOIN LATERAL (
					SELECT
						t.item_id AS id,
						t.sort_title_lower AS sort_k
					FROM catalog_item_search_tokens t%s
					WHERE t.token = (%s COLLATE "C")
					  AND t.library_id = lib.id%s
					ORDER BY t.sort_title_lower COLLATE "C" ASC, t.item_id ASC
					LIMIT %s
				) hit
				WHERE (SELECT COUNT(*) FROM exact_prefix) < %s
				  AND NOT EXISTS (SELECT 1 FROM exact_prefix ep WHERE ep.id = hit.id)
			)`, libSourceSQL, tokFilterJoin, tokExactArg, tokKindCond, enSubLimitExpr, enLimitExpr)
		}

		subConds := append(append([]string(nil), conds...), tokenConds...)
		subRankExpr := fmt.Sprintf(`CASE
						WHEN starts_with(lt.t, %s) THEN CASE WHEN lt.t = %s THEN 0 ELSE 1 END
						WHEN ci.original_title <> '' AND starts_with(lower(ci.original_title), %s) THEN CASE WHEN lower(ci.original_title) = %s THEN 0 ELSE 1 END
						ELSE 2
					END`, lowerQueryArg, lowerQueryArg, lowerQueryArg, lowerQueryArg)

		selectSQL := fmt.Sprintf(`
			%s,
			%s,
			sub_hits AS (
				SELECT
					ci.id,
					%s AS rank,
					lower(ci.sort_title) COLLATE "C" AS sort_k
				FROM catalog_items ci
				%s
				CROSS JOIN LATERAL (SELECT lower(ci.title) AS t) lt
				WHERE ((SELECT COUNT(*) FROM exact_prefix) + (SELECT COUNT(*) FROM token_hits)) < %s
				  AND %s
				  AND NOT EXISTS (SELECT 1 FROM exact_prefix ep WHERE ep.id = ci.id)
				  AND NOT EXISTS (SELECT 1 FROM token_hits th WHERE th.id = ci.id)
				ORDER BY
					%s ASC,
					lower(ci.sort_title) COLLATE "C" ASC,
					ci.id ASC
				LIMIT %s
			),
			page AS (
				SELECT top.id, ROW_NUMBER() OVER () AS rn
				FROM (
					SELECT id, rank, sort_k FROM exact_prefix
					UNION ALL
					SELECT id, rank, sort_k FROM token_hits
					UNION ALL
					SELECT id, rank, sort_k FROM sub_hits
					ORDER BY rank ASC, sort_k ASC, id ASC
					LIMIT %s
				) top
			),
			%s
			%s`,
			buildPrefixCTEs(upperPrefixArg, enLimitExpr),
			tokenHitsSQL,
			subRankExpr, pageMetaJoin, enLimitExpr, strings.Join(subConds, " AND "), subRankExpr, enLimitExpr,
			enLimitExpr,
			pageDurationsCTE, tailSQL,
		)
		return selectSQL, args
	}

	limitArg := addArg(limit)

	// Prefix-first O(K) short-circuit for multi-word / non-alnum non-CJK queries:
	// Gate the fallback trigram/ILIKE substring scan behind an InitPlan check
	// `(SELECT COUNT(*) FROM exact_prefix) < $limit`: when prefix hits already
	// saturate LIMIT, PG17 skips the trigram scan entirely (One-Time Filter: false);
	// otherwise it seamlessly backfills remaining substring matches in exact rank order.
	if upperPrefix, ok := nextUTF8PrefixBound(lowerTrimmed); ok && len(allCJK) == 0 && len(tokenConds) > 0 {
		upperPrefixArg := addArg(upperPrefix)
		subConds := append(append([]string(nil), conds...), tokenConds...)
		subRankExpr := fmt.Sprintf(`CASE
						WHEN starts_with(lt.t, %s) THEN CASE WHEN lt.t = %s THEN 0 ELSE 1 END
						WHEN ci.original_title <> '' AND starts_with(lower(ci.original_title), %s) THEN CASE WHEN lower(ci.original_title) = %s THEN 0 ELSE 1 END
						ELSE 2
					END`, lowerQueryArg, lowerQueryArg, lowerQueryArg, lowerQueryArg)

		selectSQL := fmt.Sprintf(`
			%s,
			sub_hits AS (
				SELECT
					ci.id,
					%s AS rank,
					lower(ci.sort_title) COLLATE "C" AS sort_k
				FROM catalog_items ci
				%s
				CROSS JOIN LATERAL (SELECT lower(ci.title) AS t) lt
				WHERE (SELECT COUNT(*) FROM exact_prefix) < %s
				  AND %s
				  AND NOT EXISTS (SELECT 1 FROM exact_prefix ep WHERE ep.id = ci.id)
				ORDER BY
					%s ASC,
					lower(ci.sort_title) COLLATE "C" ASC,
					ci.id ASC
				LIMIT %s
			),
			page AS (
				SELECT top.id, ROW_NUMBER() OVER () AS rn
				FROM (
					SELECT id, rank, sort_k FROM exact_prefix
					UNION ALL
					SELECT id, rank, sort_k FROM sub_hits
					ORDER BY rank ASC, sort_k ASC, id ASC
					LIMIT %s
				) top
			),
			%s
			%s`,
			buildPrefixCTEs(upperPrefixArg, limitArg),
			subRankExpr, pageMetaJoin, limitArg, strings.Join(subConds, " AND "), subRankExpr, limitArg,
			limitArg,
			pageDurationsCTE, tailSQL,
		)
		return selectSQL, args
	}

	var fromClause string
	var pageConds []string
	if len(allCJK) > 0 {
		bgArg := addArg(allCJK)
		searchTextCol := ""
		if len(tokenConds) > 0 {
			searchTextCol = ", ci.search_text"
		}
		// Keep ONLY ci.cjk_bigrams @> inside search_hits (no deleted_at/library_id)
		// so PG17 always chooses catalog_items_cjk_bigrams_gin_idx even before ANALYZE.
		fromClause = fmt.Sprintf(`search_hits AS MATERIALIZED (
			SELECT
				ci.id, ci.library_id, ci.kind, ci.parental_rating, ci.deleted_at,
				ci.title, ci.original_title, ci.sort_title%s
			FROM catalog_items ci
			WHERE ci.cjk_bigrams @> %s::text[]
		),
		page AS (`, searchTextCol, bgArg)
		pageConds = append(append([]string(nil), conds...), tokenConds...)
	} else {
		fromClause = `page AS (`
		pageConds = append(append([]string(nil), conds...), tokenConds...)
	}
	pageSource := "catalog_items ci"
	if len(allCJK) > 0 {
		pageSource = "search_hits ci"
	}

	// Push ORDER BY ... LIMIT inside a subquery BEFORE ROW_NUMBER() so PG17 uses
	// O(N log K) Top-N Heapsort (25 KB) instead of full O(N log N) quicksort, and
	// compute lower(title) once with C-level starts_with() + empty original_title guard.
	rankExpr := fmt.Sprintf(`CASE
						WHEN starts_with(lt.t, %s) THEN CASE WHEN lt.t = %s THEN 0 ELSE 1 END
						WHEN ci.original_title <> '' AND starts_with(lower(ci.original_title), %s) THEN CASE WHEN lower(ci.original_title) = %s THEN 0 ELSE 1 END
						ELSE 2
					END`, lowerQueryArg, lowerQueryArg, lowerQueryArg, lowerQueryArg)

	selectSQL := fmt.Sprintf(`
		WITH %s
			SELECT top.id, ROW_NUMBER() OVER () AS rn
			FROM (
				SELECT ci.id
				FROM %s
				%s
				CROSS JOIN LATERAL (SELECT lower(ci.title) AS t) lt
				WHERE %s
				ORDER BY
					%s ASC,
					lower(ci.sort_title) COLLATE "C" ASC,
					ci.id ASC
				LIMIT %s
			) top
		),
		%s
		%s`,
		fromClause,
		pageSource, pageMetaJoin, strings.Join(pageConds, " AND "),
		rankExpr,
		limitArg, pageDurationsCTE, tailSQL,
	)
	return selectSQL, args
}

// nextUTF8PrefixBound returns the tight exclusive upper bound for all UTF-8
// strings starting with prefix under bytewise COLLATE "C" ordering (which is
// strictly monotonic with Unicode scalar-value order). Using explicit
// [prefix, upper) range predicates ensures PostgreSQL generic prepared plans
// always choose a B-Tree Index Scan instead of falling back to a full scan on
// parameterized LIKE $n.
func nextUTF8PrefixBound(prefix string) (string, bool) {
	runes := []rune(prefix)
	for i := len(runes) - 1; i >= 0; i-- {
		r := runes[i]
		if r < 0x10FFFF {
			next := r + 1
			if next >= 0xD800 && next <= 0xDFFF {
				next = 0xE000
			}
			runes[i] = next
			return string(runes[:i+1]), true
		}
	}
	return "", false
}

// QuerySeriesDrillDownFallback queries seasons of seriesID (when seasonID == 0) or
// episodes of seasonID (when seasonID > 0) directly from PostgreSQL 17 when a library's
// CQRS shard is degraded or unloaded, enforcing library grants, MaxParentalRating,
// BlockedTags, and user playstate hydration.
func (r *PGRepository) QuerySeriesDrillDownFallback(
	ctx context.Context,
	access UserAccess,
	seriesID, seasonID int64,
) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if seriesID <= 0 {
		return nil, ErrNotFound
	}

	series, err := r.loadItemSummaryRaw(ctx, access.UserID, seriesID)
	if err != nil {
		return nil, err
	}
	if series.Kind != KindSeries {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&series) {
		return nil, ErrForbidden
	}

	if seasonID == 0 {
		seasons, err := r.querySeriesChildren(ctx, access, series.LibraryID, seriesID, KindSeason, false)
		if err != nil {
			return nil, err
		}
		if len(seasons) > 0 {
			return seasons, nil
		}
		if access.HasItemFilters() {
			var hasAnySeasons bool
			if err := r.pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM catalog_items ci
					JOIN libraries l ON l.id = ci.library_id
					JOIN catalog_orderings co
						ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
					WHERE ci.library_id = $1
					  AND ci.deleted_at IS NULL
					  AND ci.kind = 'season'
					  AND (co.series_id = $2 OR co.parent_id = $2)
				)
			`, series.LibraryID, seriesID).Scan(&hasAnySeasons); err != nil {
				return nil, fmt.Errorf("catalog: check series seasons %d: %w", seriesID, err)
			}
			if hasAnySeasons {
				return nil, nil
			}
		}
		// Match CQRS SeriesDrillDown: flat series with no seasons fall back to direct episodes.
		return r.querySeriesChildren(ctx, access, series.LibraryID, seriesID, KindEpisode, false)
	}

	if seasonID < 0 {
		return nil, ErrNotFound
	}
	season, err := r.loadItemSummaryRaw(ctx, access.UserID, seasonID)
	if err != nil {
		return nil, err
	}
	if season.Kind != KindSeason || (season.SeriesID != seriesID && season.ParentID != seriesID) {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&season) {
		return nil, ErrForbidden
	}

	return r.querySeriesChildren(ctx, access, series.LibraryID, seasonID, KindEpisode, true)
}

// QueryAlbumDrillDownFallback returns ordered tracks belonging to albumID directly
// from PostgreSQL 17 with RBAC checks and user playstate hydration.
func (r *PGRepository) QueryAlbumDrillDownFallback(
	ctx context.Context,
	access UserAccess,
	albumID int64,
) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if albumID <= 0 {
		return nil, ErrNotFound
	}
	album, err := r.loadItemSummaryRaw(ctx, access.UserID, albumID)
	if err != nil {
		return nil, err
	}
	if album.Kind != KindAlbum {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&album) {
		return nil, ErrForbidden
	}
	return r.querySeriesChildren(ctx, access, album.LibraryID, albumID, KindTrack, true)
}

func (r *PGRepository) querySeriesChildren(
	ctx context.Context,
	access UserAccess,
	libraryID int64,
	parentOrSeriesID int64,
	childKind ItemKind,
	byParentOnly bool,
) ([]ItemSummary, error) {
	selectSQL, args := buildSeriesChildrenQuery(access, libraryID, parentOrSeriesID, childKind, byParentOnly)
	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: series drilldown fallback: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan series drilldown fallback item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func buildSeriesChildrenQuery(
	access UserAccess,
	libraryID int64,
	parentOrSeriesID int64,
	childKind ItemKind,
	byParentOnly bool,
) (string, []any) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	libArg := addArg(libraryID)
	kindArg := addArg(string(childKind))
	refArg := addArg(parentOrSeriesID)

	conds := []string{
		fmt.Sprintf("ci.library_id = %s", libArg),
		"ci.deleted_at IS NULL",
		fmt.Sprintf("ci.kind = %s", kindArg),
	}
	if byParentOnly {
		conds = append(conds, fmt.Sprintf("co.parent_id = %s", refArg))
	} else {
		conds = append(conds, fmt.Sprintf("(co.series_id = %s OR co.parent_id = %s)", refArg, refArg))
	}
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

	selectSQL := fmt.Sprintf(`
		WITH page AS (
			SELECT ci.id, ROW_NUMBER() OVER (ORDER BY co.group_num ASC, co.item_num ASC, ci.id ASC) AS rn
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id
			JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
			%s
			WHERE %s
		),
		%s
		%s`,
		pageMetaJoin, strings.Join(conds, " AND "), pageDurationsCTE,
		buildPageItemWithUserTail(userArg, access.UserID > 0))
	return selectSQL, args
}

// QueryItemSummaryFallback loads a single compact ItemSummary directly from PostgreSQL 17
// with RBAC checks (library grant, MaxParentalRating, BlockedTags) and user playstate hydration.
func (r *PGRepository) QueryItemSummaryFallback(
	ctx context.Context,
	access UserAccess,
	itemID int64,
) (ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return ItemSummary{}, err
	}
	if itemID <= 0 {
		return ItemSummary{}, ErrNotFound
	}
	it, err := r.loadItemSummaryRaw(ctx, access.UserID, itemID)
	if err != nil {
		return ItemSummary{}, err
	}
	if !access.AllowsItem(&it) {
		return ItemSummary{}, ErrForbidden
	}
	return it, nil
}

func buildItemSummaryRawSQL(includeRollup bool) string {
	watchedExpr := `COALESCE(uis.watched, FALSE)`
	lastPlayedExpr := `uis.last_played_at`
	rollupCols := noRollupSelectColsSQL
	rollupJoin := ""
	if includeRollup {
		watchedExpr = rollupWatchedExprSQL
		lastPlayedExpr = `COALESCE(uis.last_played_at, ucs.last_played_at)`
		rollupCols = rollupSelectColsSQL
		rollupJoin = `
	LEFT JOIN container_item_counts cic ON cic.container_id = ci.id AND cic.scheme = l.default_ordering_scheme
	LEFT JOIN user_container_state ucs ON ucs.user_id = $2 AND ucs.container_id = ci.id AND ucs.scheme = l.default_ordering_scheme`
	}
	return fmt.Sprintf(`
	WITH item_durations AS (
		SELECT DISTINCT ON (vps.item_id)
			vps.item_id,
			vps.duration_ms
		FROM v_version_playable_summary vps
		WHERE vps.item_id = $1
		ORDER BY vps.item_id, vps.is_default DESC, vps.version_id ASC
	)
	SELECT `+itemSummarySelectCols+`,
		%s,
		COALESCE(uis.position_ms, 0),
		COALESCE(uis.play_count, 0),
		COALESCE(uis.favorite, FALSE),
		%s,
		%s
	FROM catalog_items ci
	JOIN libraries l ON l.id = ci.library_id
	LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
	LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
	LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = $2%s
	LEFT JOIN item_durations dur ON dur.item_id = ci.id
	WHERE ci.id = $1 AND ci.deleted_at IS NULL
`, watchedExpr, lastPlayedExpr, rollupCols, rollupJoin)
}

// LoadUserItemStates fetches live user playstate and sparse container rollups
// strictly for the requested itemIDs (point/batch lookup), avoiding full-history
// user_item_state scans on GetDetail / GetDetails.
func (r *PGRepository) LoadUserItemStates(ctx context.Context, userID int64, itemIDs []int64) (map[int64]UserItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	out := make(map[int64]UserItemSummary, len(itemIDs))
	if userID <= 0 || len(itemIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT
			ci.id,
			CASE
				WHEN ci.kind IN ('series', 'season', 'album') AND COALESCE(cic.total_count, 0) > 0
				THEN COALESCE(ucs.watched_count, 0) >= cic.total_count
				ELSE COALESCE(uis.watched, FALSE)
			END AS watched,
			COALESCE(uis.position_ms, 0) AS position_ms,
			COALESCE(uis.play_count, 0) AS play_count,
			COALESCE(uis.favorite, FALSE) AS favorite,
			COALESCE(uis.last_played_at, ucs.last_played_at) AS last_played_at,
			GREATEST(0, COALESCE(cic.total_count, 0) - COALESCE(ucs.watched_count, 0)) AS unplayed_count,
			CASE
				WHEN COALESCE(cic.total_count, 0) > 0
				THEN LEAST(100.0::real, COALESCE(ucs.watched_count, 0)::real * 100.0 / cic.total_count::real)
				ELSE 0::real
			END AS played_percent
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN user_item_state uis
			ON uis.user_id = $1 AND uis.item_id = ci.id
		LEFT JOIN container_item_counts cic
			ON cic.container_id = ci.id AND cic.scheme = l.default_ordering_scheme
		LEFT JOIN user_container_state ucs
			ON ucs.user_id = $1 AND ucs.container_id = ci.id AND ucs.scheme = l.default_ordering_scheme
		WHERE ci.id = ANY($2::bigint[])
		  AND ci.deleted_at IS NULL`,
		userID, itemIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("catalog: load user item states: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id            int64
			st            UserItemSummary
			lastPlayedAt  *time.Time
			unplayedCount int32
			playedPct     float32
		)
		if err := rows.Scan(&id, &st.Watched, &st.PositionMS, &st.PlayCount, &st.Favorite, &lastPlayedAt, &unplayedCount, &playedPct); err != nil {
			return nil, fmt.Errorf("catalog: scan user item state: %w", err)
		}
		if lastPlayedAt != nil {
			st.LastPlayedUnix = lastPlayedAt.UTC().UnixMilli()
		}
		st.UnplayedCount = unplayedCount
		st.PlayedPercent = playedPct
		out[id] = st
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *PGRepository) loadItemSummaryRaw(ctx context.Context, userID, itemID int64) (ItemSummary, error) {
	row := r.pool.QueryRow(ctx, buildItemSummaryRawSQL(userID > 0), itemID, userID)
	it, err := scanItemSummaryWithUserRow(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ItemSummary{}, ErrNotFound
		}
		return ItemSummary{}, fmt.Errorf("catalog: load item summary %d: %w", itemID, err)
	}
	return it, nil
}

func escapeILIKE(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// extractCJKQueryBigrams returns deduplicated consecutive 2-rune non-ASCII
// bigrams matching goby_extract_cjk_bigrams() in PostgreSQL migration 0013.
func extractCJKQueryBigrams(tok string) []string {
	runes := []rune(strings.ToLower(tok))
	if len(runes) < 2 {
		return nil
	}
	var seen map[string]struct{}
	var out []string
	for i := 0; i < len(runes)-1; i++ {
		if runes[i] > 0x7F && runes[i+1] > 0x7F {
			bg := string(runes[i : i+2])
			if seen == nil {
				seen = make(map[string]struct{}, len(runes)-1)
			}
			if _, dup := seen[bg]; !dup {
				seen[bg] = struct{}{}
				out = append(out, bg)
			}
		}
	}
	return out
}

// isExactCJKBigram reports whether tok is composed of exactly two non-ASCII runes,
// in which case cjk_bigrams @> ARRAY[tok] is an exact substring match.
func isExactCJKBigram(tok string) bool {
	runes := []rune(tok)
	return len(runes) == 2 && runes[0] > 0x7F && runes[1] > 0x7F
}

func isExactASCIIAlnumToken(tok string) bool {
	if len(tok) < 2 || len(tok) > 48 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

// normalizeBlockedTagsLower trims, lowercases, and deduplicates blocked tags so
// SQL fallback filters match in-RAM allowsCompactItem (strings.EqualFold).
func normalizeBlockedTagsLower(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// tagsMatchSQL builds a direct GIN-indexable SQL array-overlap predicate
// against lowercased catalog_metadata.tags (no COALESCE wrapper) so PostgreSQL
// hits catalog_metadata_tags_gin_idx.
func tagsMatchSQL(tagsExpr, paramPlaceholder string) string {
	return fmt.Sprintf("%s && %s::text[]", tagsExpr, paramPlaceholder)
}

// blockedTagsNotMatchSQL builds a GIN-indexable SQL predicate against lowercased
// catalog_metadata.tags and lowercased blocked tags without wrapping tags in COALESCE.
func blockedTagsNotMatchSQL(tagsExpr, paramPlaceholder string) string {
	return fmt.Sprintf("(%s IS NULL OR NOT (%s && %s::text[]))", tagsExpr, tagsExpr, paramPlaceholder)
}

func normalizeItemKindStrings(kinds []ItemKind) []string {
	if len(kinds) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(kinds))
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		s := strings.TrimSpace(string(k))
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func buildOrderByClause(sortBy SortField, desc bool) string {
	switch sortBy {
	case SortByAddedAt:
		if desc {
			return "ci.added_at DESC, ci.id DESC"
		}
		return "ci.added_at ASC, ci.id ASC"
	case SortByPremiereDate:
		if desc {
			return "ci.premiere_date DESC NULLS LAST, ci.release_year DESC NULLS LAST, ci.id DESC"
		}
		return "ci.premiere_date ASC NULLS LAST, ci.release_year ASC NULLS LAST, ci.id ASC"
	case SortByCommunityRating:
		if desc {
			return "ci.community_rating DESC NULLS LAST, ci.id DESC"
		}
		return "ci.community_rating ASC NULLS LAST, ci.id ASC"
	default: // SortBySortTitle
		if desc {
			return `lower(ci.sort_title) COLLATE "C" DESC, ci.id DESC`
		}
		return `lower(ci.sort_title) COLLATE "C" ASC, ci.id ASC`
	}
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanItemSummaryRow(rows rowScanner) (ItemSummary, error) {
	var (
		it              ItemSummary
		kind            string
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
		addedAt         time.Time
		seriesID        *int64
		parentID        *int64
		groupNum        *int32
		itemNum         *int32
	)
	if err := rows.Scan(
		&it.ID,
		&it.LibraryID,
		&kind,
		&it.Title,
		&it.SortTitle,
		&it.OriginalTitle,
		&releaseYear,
		&premiereDate,
		&parentalRating,
		&communityRating,
		&addedAt,
		&it.PosterBlobKey,
		&it.BackdropBlobKey,
		&it.DurationMS,
		&seriesID,
		&parentID,
		&groupNum,
		&itemNum,
		&it.Tags,
	); err != nil {
		return ItemSummary{}, err
	}
	applyScannedItemFields(&it, kind, releaseYear, premiereDate, parentalRating, communityRating, addedAt, seriesID, parentID, groupNum, itemNum)
	return it, nil
}

func scanItemSummaryWithUserRow(rows rowScanner) (ItemSummary, error) {
	var (
		it              ItemSummary
		kind            string
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
		addedAt         time.Time
		seriesID        *int64
		parentID        *int64
		groupNum        *int32
		itemNum         *int32
		lastPlayed      *time.Time
	)
	if err := rows.Scan(
		&it.ID,
		&it.LibraryID,
		&kind,
		&it.Title,
		&it.SortTitle,
		&it.OriginalTitle,
		&releaseYear,
		&premiereDate,
		&parentalRating,
		&communityRating,
		&addedAt,
		&it.PosterBlobKey,
		&it.BackdropBlobKey,
		&it.DurationMS,
		&seriesID,
		&parentID,
		&groupNum,
		&itemNum,
		&it.Tags,
		&it.UserState.Watched,
		&it.UserState.PositionMS,
		&it.UserState.PlayCount,
		&it.UserState.Favorite,
		&lastPlayed,
		&it.UserState.UnplayedCount,
		&it.UserState.PlayedPercent,
	); err != nil {
		return ItemSummary{}, err
	}
	applyScannedItemFields(&it, kind, releaseYear, premiereDate, parentalRating, communityRating, addedAt, seriesID, parentID, groupNum, itemNum)
	if lastPlayed != nil {
		it.UserState.LastPlayedUnix = lastPlayed.UTC().UnixMilli()
	}
	return it, nil
}

func scanPagedItemSummaryWithUserRow(rows rowScanner) (ItemSummary, int, bool, error) {
	it, total, _, hasItem, err := scanPagedItemSummaryWithUserRowInternal(rows, false)
	return it, total, hasItem, err
}

func scanVersionedPagedItemSummaryWithUserRow(rows rowScanner) (ItemSummary, int, int64, bool, error) {
	return scanPagedItemSummaryWithUserRowInternal(rows, true)
}

func scanPagedItemSummaryWithUserRowInternal(rows rowScanner, withVersion bool) (ItemSummary, int, int64, bool, error) {
	var (
		total           int
		curVer          int64
		itemID          *int64
		it              ItemSummary
		kind            string
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
		addedAt         *time.Time
		seriesID        *int64
		parentID        *int64
		groupNum        *int32
		itemNum         *int32
		lastPlayed      *time.Time
	)
	dest := []any{
		&total,
		&itemID,
		&it.LibraryID,
		&kind,
		&it.Title,
		&it.SortTitle,
		&it.OriginalTitle,
		&releaseYear,
		&premiereDate,
		&parentalRating,
		&communityRating,
		&addedAt,
		&it.PosterBlobKey,
		&it.BackdropBlobKey,
		&it.DurationMS,
		&seriesID,
		&parentID,
		&groupNum,
		&itemNum,
		&it.Tags,
		&it.UserState.Watched,
		&it.UserState.PositionMS,
		&it.UserState.PlayCount,
		&it.UserState.Favorite,
		&lastPlayed,
		&it.UserState.UnplayedCount,
		&it.UserState.PlayedPercent,
	}
	if withVersion {
		dest = append(dest, &curVer)
	}
	if err := rows.Scan(dest...); err != nil {
		return ItemSummary{}, 0, 0, false, err
	}
	if itemID == nil {
		return ItemSummary{}, total, curVer, false, nil
	}
	it.ID = *itemID
	var added time.Time
	if addedAt != nil {
		added = *addedAt
	}
	applyScannedItemFields(&it, kind, releaseYear, premiereDate, parentalRating, communityRating, added, seriesID, parentID, groupNum, itemNum)
	if lastPlayed != nil {
		it.UserState.LastPlayedUnix = lastPlayed.UTC().UnixMilli()
	}
	return it, total, curVer, true, nil
}

func applyScannedItemFields(
	it *ItemSummary,
	kind string,
	releaseYear *int16,
	premiereDate *time.Time,
	parentalRating *int16,
	communityRating *float32,
	addedAt time.Time,
	seriesID *int64,
	parentID *int64,
	groupNum *int32,
	itemNum *int32,
) {
	it.Kind = ItemKind(kind)
	it.AddedAtUnix = addedAt.UTC().UnixMilli()
	if releaseYear != nil {
		it.ReleaseYear = *releaseYear
	}
	if premiereDate != nil {
		it.PremiereDate = premiereDate.UTC().Format("2006-01-02")
	}
	if parentalRating != nil {
		it.ParentalRating = *parentalRating
	}
	if communityRating != nil {
		it.CommunityRating = *communityRating
	}
	if seriesID != nil {
		it.SeriesID = *seriesID
	}
	if parentID != nil {
		it.ParentID = *parentID
	}
	if groupNum != nil {
		it.GroupNum = *groupNum
	}
	if itemNum != nil {
		it.ItemNum = *itemNum
	}
}
