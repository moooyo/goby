package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/kernel/singleflight"
)

var (
	_ Repository                       = (*PGRepository)(nil)
	_ GridFallbackRepository           = (*PGRepository)(nil)
	_ LongTailCapableRepository        = (*PGRepository)(nil)
	_ HomeFallbackRepository           = (*PGRepository)(nil)
	_ DrillDownFallbackRepository      = (*PGRepository)(nil)
	_ AlbumDrillDownFallbackRepository = (*PGRepository)(nil)
	_ BatchDetailRepository            = (*PGRepository)(nil)
	_ ItemKindCountRepository          = (*PGRepository)(nil)
	_ UserItemStatePointLoader         = (*PGRepository)(nil)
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
	rollupWatchedExprSQL      = `CASE WHEN ci.kind IN ('series', 'season', 'album') AND COALESCE(cic.total_count, 0) > 0 THEN COALESCE(ucs.watched_count, 0) >= cic.total_count ELSE COALESCE(uis.watched, FALSE) END`
	rollupSelectColsSQL       = `GREATEST(0, COALESCE(cic.total_count, 0) - COALESCE(ucs.watched_count, 0)), CASE WHEN COALESCE(cic.total_count, 0) > 0 THEN LEAST(100.0::real, COALESCE(ucs.watched_count, 0)::real * 100.0 / cic.total_count::real) ELSE 0::real END`
	noRollupSelectColsSQL     = `0::integer, 0::real`
	liveContainerCountJoinSQL = `LEFT JOIN LATERAL (
				SELECT COUNT(*)::integer AS total_count
				FROM (
					SELECT child_co.item_id
					FROM catalog_orderings child_co
					WHERE ci.kind IN ('series', 'season', 'album')
					  AND child_co.scheme = l.default_ordering_scheme
					  AND child_co.parent_id = ci.id
					UNION
					SELECT child_co.item_id
					FROM catalog_orderings child_co
					WHERE ci.kind IN ('series', 'season', 'album')
					  AND child_co.scheme = l.default_ordering_scheme
					  AND child_co.series_id = ci.id
				) child_co
				JOIN catalog_items child_ci
				  ON child_ci.id = child_co.item_id
				 AND child_ci.deleted_at IS NULL
				 AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
			) cic ON TRUE`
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
			`+liveContainerCountJoinSQL+`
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
	watchedExpr := `COALESCE(uis.watched, FALSE)`
	lastPlayedExpr := `uis.last_played_at`
	rollupCols := noRollupSelectColsSQL
	rollupJoin := ""
	if includeRollup {
		watchedExpr = rollupWatchedExprSQL
		lastPlayedExpr = `COALESCE(uis.last_played_at, ucs.last_played_at)`
		rollupCols = rollupSelectColsSQL
		rollupJoin = fmt.Sprintf(`
			`+liveContainerCountJoinSQL+`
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
			%s
		FROM counted c
		LEFT JOIN page p ON TRUE
		LEFT JOIN catalog_items ci ON ci.id = p.id
		LEFT JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = %s%s
		LEFT JOIN page_durations dur ON dur.item_id = ci.id
		ORDER BY p.rn ASC NULLS LAST`, watchedExpr, lastPlayedExpr, rollupCols, userArg, rollupJoin)
}

// PGRepository implements Repository against Goby's RFC v2.0 normalized PostgreSQL 17 schema.
type PGRepository struct {
	pool *pgxpool.Pool

	latestFlight    singleflight.Group[latestFlightKey, []ItemSummary]
	homeLatestMu    sync.RWMutex
	homeLatestEpoch uint64
	homeLatestCache map[string]*homeLatestCacheEntry
}

// NewPGRepository constructs a PostgreSQL 17 catalog repository using pool.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool, latestFlight: singleflight.Group[latestFlightKey, []ItemSummary]{Timeout: singleflightLoadTimeout}}
}

// SupportsLongTail reports that PGRepository executes full multi-facet SQL grids.
func (r *PGRepository) SupportsLongTail() bool {
	return r != nil && r.pool != nil
}

func (r *PGRepository) ensurePool() error {
	if r == nil || r.pool == nil {
		return errors.New("catalog: nil pg pool")
	}
	return nil
}

// ListLibraries returns all active libraries and their live indexed item counts.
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
			(SELECT COUNT(*)::int FROM catalog_items ci WHERE ci.library_id = l.id AND ci.deleted_at IS NULL) AS item_count
		FROM libraries l
		WHERE l.deleted_at IS NULL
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

func buildCountItemsByKindQuery(access UserAccess, libraryIDs []int64) (string, []any) {
	args := []any{libraryIDs}
	conds := []string{"ci.library_id = ANY($1::bigint[])", "ci.deleted_at IS NULL"}
	metaJoin := ""
	if access.MaxParentalRating != nil {
		args = append(args, *access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= $%d)", len(args)))
	}
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		metaJoin = " LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id"
		args = append(args, blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", fmt.Sprintf("$%d", len(args))))
	}
	q := fmt.Sprintf("SELECT ci.kind, COUNT(*)::int FROM catalog_items ci%s WHERE %s GROUP BY ci.kind", metaJoin, strings.Join(conds, " AND "))
	return q, args
}

// CountItemsByKind returns active item counts grouped by ItemKind across libraryIDs
// in a single indexed SQL query (pure Index-Only Scan on catalog_items_library_active_idx
// when no parental-rating or blocked-tag filters are active).
func (r *PGRepository) CountItemsByKind(ctx context.Context, access UserAccess, libraryIDs []int64) (map[ItemKind]int, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	out := make(map[ItemKind]int)
	if len(libraryIDs) == 0 {
		return out, nil
	}
	q, args := buildCountItemsByKindQuery(access, libraryIDs)
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: count items by kind: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var cnt int
		if err := rows.Scan(&kind, &cnt); err != nil {
			return nil, fmt.Errorf("catalog: scan item kind count: %w", err)
		}
		out[ItemKind(kind)] = cnt
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate item kind counts: %w", err)
	}
	return out, nil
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

	const summaryQ = `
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
			COALESCE(cm.tags, '{}'::text[])`
	const displayQ = `,
			COALESCE(cm.overview, ''), COALESCE(cm.tagline, ''),
			COALESCE(cm.genres, '{}'::text[]), COALESCE(cm.studio_names, '{}'::text[]),
			COALESCE(cm.external_ids, '{}'::jsonb), COALESCE(cm.ratings, '{}'::jsonb)`
	const itemFrom = `
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		WHERE ci.id = ANY($1::bigint[]) AND ci.deleted_at IS NULL AND l.deleted_at IS NULL
	`

	const versionsQ = `
		SELECT id, item_id, label, is_default, edition_key, edition_revision, previous_edition_key IS NOT NULL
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

	// A freshly scanned library may not have planner statistics yet. Resolve
	// one item's versions first, then probe the version/asset indexes for just
	// those rows. OFFSET 0 keeps the correlated lookups from being flattened
	// into repeated full-table scans. Bulk queries keep their normal joins.
	const pointAssetIDs = `
		FROM (
			SELECT DISTINCT src.asset_id
			FROM media_versions mv
			CROSS JOIN LATERAL (
				SELECT id AS asset_id FROM media_assets WHERE version_id = mv.id
				UNION ALL
				SELECT asset_id FROM playable_segments WHERE version_id = mv.id
				OFFSET 0
			) src
			WHERE mv.item_id = $1
		) ids
		CROSS JOIN LATERAL `
	const bulkAssetIDs = ` IN (
		SELECT ma.id FROM media_assets ma JOIN media_versions mv ON mv.id = ma.version_id WHERE mv.item_id = ANY($1::bigint[])
		UNION
		SELECT ps.asset_id FROM playable_segments ps JOIN media_versions mv ON mv.id = ps.version_id WHERE mv.item_id = ANY($1::bigint[])
	)`
	const streamsQ = `
		SELECT
			ms.asset_id, ms.stream_index, ms.kind, ms.codec, ms.profile, ms.bit_depth, ms.chroma,
			ms.width, ms.height, ms.color_space, ms.color_transfer, ms.dv_profile, ms.is_interlaced,
			ms.channels, ms.channel_layout, ms.sample_rate, ms.language, ms.title,
			ms.is_default, ms.is_forced, ms.is_external, ms.blob_key`
	const streamsOrder = ` ORDER BY ms.asset_id, ms.stream_index`
	const attachmentsQ = `SELECT att.asset_id, att.filename, att.mime_type, att.blob_key`
	const attachmentsOrder = ` ORDER BY att.asset_id, att.filename`
	const markersQ = `SELECT mm.asset_id, mm.kind, mm.start_ms, mm.end_ms, mm.title, mm.source`
	const markersOrder = ` ORDER BY mm.start_ms, mm.kind`

	const entitiesQ = `
		SELECT
			ie.item_id, e.id, e.kind, e.name, ie.role, ie.character_name, ie.sort_order, e.image_blob_key
		FROM item_entities ie
		JOIN entities e ON e.id = ie.entity_id
		WHERE ie.item_id = ANY($1::bigint[])
		ORDER BY ie.item_id ASC, ie.sort_order ASC, e.id ASC
	`

	batch := &pgx.Batch{}
	batch.Queue(summaryQ+displayQ+itemFrom, uniqueIDs)
	batch.Queue(versionsQ, uniqueIDs)
	batch.Queue(segmentsQ, uniqueIDs)
	batch.Queue(assetsQ, uniqueIDs)
	if len(uniqueIDs) == 1 {
		batch.Queue(streamsQ+pointAssetIDs+`(SELECT * FROM media_streams WHERE asset_id = ids.asset_id OFFSET 0) ms`+streamsOrder, uniqueIDs[0])
		batch.Queue(attachmentsQ+pointAssetIDs+`(SELECT * FROM media_attachments WHERE asset_id = ids.asset_id OFFSET 0) att`+attachmentsOrder, uniqueIDs[0])
		batch.Queue(markersQ+pointAssetIDs+`(SELECT * FROM media_markers WHERE asset_id = ids.asset_id OFFSET 0) mm`+markersOrder, uniqueIDs[0])
	} else {
		batch.Queue(streamsQ+` FROM media_streams ms WHERE ms.asset_id`+bulkAssetIDs+streamsOrder, uniqueIDs)
		batch.Queue(attachmentsQ+` FROM media_attachments att WHERE att.asset_id`+bulkAssetIDs+attachmentsOrder, uniqueIDs)
		batch.Queue(markersQ+` FROM media_markers mm WHERE mm.asset_id`+bulkAssetIDs+markersOrder, uniqueIDs)
	}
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
		fields := []any{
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
			&detail.Tags,
			&detail.Overview, &detail.Tagline, &detail.Genres, &detail.Studios, &extRaw, &ratingsRaw,
		}
		if err := baseRows.Scan(fields...); err != nil {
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
		if err := vRows.Scan(&mv.ID, &mv.ItemID, &mv.Label, &mv.IsDefault, &mv.Key, &mv.Revision, &mv.CanUndo); err != nil {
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

// loadPlayableState skips container rollups for an already authorized leaf.
// The primary key covers a single user's progress, favorite and watched state.
func (r *PGRepository) loadPlayableState(ctx context.Context, userID, itemID int64) (UserItemSummary, error) {
	var st UserItemSummary
	if err := r.ensurePool(); err != nil {
		return st, err
	}
	var last *time.Time
	err := r.pool.QueryRow(ctx, `SELECT watched, position_ms, play_count, favorite, last_played_at
		FROM user_item_state WHERE user_id=$1 AND item_id=$2`, userID, itemID).Scan(&st.Watched, &st.PositionMS, &st.PlayCount, &st.Favorite, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return UserItemSummary{}, nil
	}
	if err != nil {
		return UserItemSummary{}, fmt.Errorf("catalog: load playable state: %w", err)
	}
	if last != nil {
		st.LastPlayedUnix = last.UnixMilli()
	}
	return st, nil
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
		` + liveContainerCountJoinSQL + `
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

// normalizeBlockedTagsLower trims, lowercases, and deduplicates blocked tags so
// SQL filters match in-RAM allowsCompactItem (strings.EqualFold).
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

type rowScanner interface {
	Scan(dest ...any) error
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
	var (
		total           int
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
	if err := rows.Scan(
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
	); err != nil {
		return ItemSummary{}, 0, false, err
	}
	if itemID == nil {
		return ItemSummary{}, total, false, nil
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
	return it, total, true, nil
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
