package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/pg"
)

var _ Repository = (*PGRepository)(nil)

const pageDurationsCTE = `page_durations AS (
				SELECT DISTINCT ON (mv.item_id)
					mv.item_id,
					mv.duration_ms
				FROM page p
				JOIN media_versions mv ON mv.item_id = p.id AND mv.primary_asset_id IS NOT NULL
				ORDER BY mv.item_id, mv.is_default DESC, mv.id ASC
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
			COALESCE(ci.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(ci.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			ci.tags AS tags`

const (
	rollupWatchedExprSQL  = `CASE WHEN ci.kind IN ('series', 'season', 'album') AND COALESCE(cic.leaf_count, 0) > 0 THEN COALESCE(ucs.watched_count, 0) >= cic.leaf_count ELSE COALESCE(uis.watched, FALSE) END`
	rollupSelectColsSQL   = `GREATEST(0, COALESCE(cic.leaf_count, 0) - COALESCE(ucs.watched_count, 0)), CASE WHEN COALESCE(cic.leaf_count, 0) > 0 THEN LEAST(100.0::real, COALESCE(ucs.watched_count, 0)::real * 100.0 / cic.leaf_count::real) ELSE 0::real END`
	noRollupSelectColsSQL = `0::integer, 0::real`
)

const liveContainerCountJoinSQL = `LEFT JOIN catalog_container_counts cic
				ON cic.container_id = ci.id AND cic.scheme = l.default_ordering_scheme`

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
			COALESCE(ci.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(ci.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(ci.tags, '{}'::text[]) AS tags,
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
		LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = %s%s
		LEFT JOIN page_durations dur ON dur.item_id = ci.id
		ORDER BY p.rn ASC NULLS LAST`, watchedExpr, lastPlayedExpr, rollupCols, userArg, rollupJoin)
}

// PGRepository implements Repository against Goby's RFC v2.0 normalized PostgreSQL 17 schema.
type PGRepository struct {
	pool   *pgxpool.Pool
	bgPool *pgxpool.Pool
}

// NewPGRepository constructs a PostgreSQL 17 catalog repository using pool.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool}
}

// NewPGRepositoryWithMaintenance constructs a PGRepository whose heavy
// administrative maintenance operations (such as cascading DeleteLibraryRecord)
// execute on bgPool instead of the foreground query pool.
func NewPGRepositoryWithMaintenance(pool, bgPool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool, bgPool: bgPool}
}

// SetBackgroundPool attaches a background maintenance pool used for heavy
// administrative deletions without exhausting the foreground pool.
func (r *PGRepository) SetBackgroundPool(bgPool *pgxpool.Pool) {
	if r != nil {
		r.bgPool = bgPool
	}
}

func (r *PGRepository) maintenancePool() *pgxpool.Pool {
	if r == nil {
		return nil
	}
	if r.bgPool != nil {
		return r.bgPool
	}
	return r.pool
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
	if access.MaxParentalRating != nil {
		args = append(args, *access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= $%d)", len(args)))
	}
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		args = append(args, blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", fmt.Sprintf("$%d", len(args))))
	}
	q := fmt.Sprintf("SELECT ci.kind, COUNT(*)::int FROM catalog_items ci WHERE %s GROUP BY ci.kind", strings.Join(conds, " AND "))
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
			COALESCE(ci.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(ci.artwork->>'backdrop', '') AS backdrop_blob_key,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			ci.tags`
	const displayQ = `,
			ci.overview, ci.tagline,
			ci.genres, ci.studio_names,
			ci.ratings, ci.stage_previews`
	const itemFrom = `
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		WHERE ci.id = ANY($1::bigint[]) AND ci.deleted_at IS NULL AND l.deleted_at IS NULL
	`

	const versionsQ = `
		SELECT id, item_id, label, is_default, edition_key, edition_revision, previous_edition_key IS NOT NULL
		FROM media_versions
		WHERE item_id = ANY($1::bigint[])
		ORDER BY item_id ASC, is_default DESC, id ASC
	`

	const segmentsQ = `
		SELECT ps.version_id, ps.part_index, ps.asset_id, ps.start_ms, ps.end_ms
		FROM playable_segments ps
		JOIN media_versions mv ON mv.id = ps.version_id
		WHERE mv.item_id = ANY($1::bigint[])
		ORDER BY ps.version_id ASC, ps.part_index ASC
	`

	const assetsQ = `
		WITH item_assets AS (
			SELECT DISTINCT ON (ps.version_id, ps.asset_id)
				ps.version_id, ps.part_index, ps.asset_id
			FROM playable_segments ps
			JOIN media_versions mv ON mv.id = ps.version_id
			WHERE mv.item_id = ANY($1::bigint[])
			ORDER BY ps.version_id ASC, ps.asset_id ASC, ps.part_index ASC
		)
		SELECT
			ma.id, ia.version_id, ia.part_index, ma.library_id, ma.rel_path, ma.file_size, ma.mtime_ns,
			ma.fingerprint, ma.container, ma.duration_ms, ma.bitrate_bps, ma.media_revision, ma.status, ma.probe_source,
			ma.streams, ma.attachments, ma.markers,
			CASE WHEN ma.timeline_analysis_revision = ma.media_revision THEN ma.timeline_analysis_blob_key ELSE '' END
		FROM item_assets ia
		JOIN media_assets ma ON ma.id = ia.asset_id
		ORDER BY ia.version_id ASC, ia.part_index ASC, ma.id ASC
	`

	const entitiesQ = `
		SELECT
			ie.item_id, e.id, e.kind, e.name, ie.role, ie.character_name, ie.sort_order, e.image_blob_key
		FROM item_entities ie
		JOIN entities e ON e.id = ie.entity_id
		WHERE ie.item_id = ANY($1::bigint[])
		ORDER BY ie.item_id ASC, ie.sort_order ASC, e.id ASC
	`

	const externalIDsQ = `
		SELECT item_id, provider, ext_id
		FROM catalog_item_external_ids
		WHERE item_id = ANY($1::bigint[])
		ORDER BY item_id ASC, provider ASC
	`

	batch := &pgx.Batch{}
	batch.Queue(summaryQ+displayQ+itemFrom, uniqueIDs)
	batch.Queue(versionsQ, uniqueIDs)
	batch.Queue(segmentsQ, uniqueIDs)
	batch.Queue(assetsQ, uniqueIDs)
	batch.Queue(entitiesQ, uniqueIDs)
	batch.Queue(externalIDsQ, uniqueIDs)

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
			itemNum          *int32
			ratingsRaw       []byte
			stagePreviewsRaw []byte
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
			&detail.Overview, &detail.Tagline, &detail.Genres, &detail.Studios, &ratingsRaw, &stagePreviewsRaw,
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
		if len(ratingsRaw) > 0 {
			var m map[string]float32
			if err := json.Unmarshal(ratingsRaw, &m); err == nil && len(m) > 0 {
				detail.Ratings = m
			}
		}
		if len(stagePreviewsRaw) > 2 {
			var sp []StagePreviewRecord
			if err := json.Unmarshal(stagePreviewsRaw, &sp); err == nil && len(sp) > 0 {
				detail.StagePreviews = sp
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
		if err := segRows.Scan(&seg.VersionID, &seg.PartIndex, &seg.AssetID, &seg.StartMS, &seg.EndMS); err != nil {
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

	// 4. media_assets (including inline streams, attachments, and markers JSONB).
	type assetItemKey struct {
		assetID int64
		itemID  int64
	}
	seenAssetItem := make(map[assetItemKey]struct{})
	aRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: load media_assets batch: %w", err)
	}
	for aRows.Next() {
		var (
			ma             MediaAsset
			streamsRaw     []byte
			attachmentsRaw []byte
			markersRaw     []byte
		)
		if err := aRows.Scan(
			&ma.ID, &ma.VersionID, &ma.PartIndex, &ma.LibraryID, &ma.RelPath,
			&ma.FileSize, &ma.MtimeNS, &ma.Fingerprint, &ma.Container,
			&ma.DurationMS, &ma.BitrateBPS, &ma.MediaRevision, &ma.Status, &ma.ProbeSource,
			&streamsRaw, &attachmentsRaw, &markersRaw, &ma.TimelineAnalysisBlobKey,
		); err != nil {
			aRows.Close()
			return nil, fmt.Errorf("catalog: scan media_asset: %w", err)
		}
		loc, ok := versionLocs[ma.VersionID]
		if !ok {
			continue
		}
		if decodedStreams, err := pg.DecodeAssetStreams(streamsRaw); err != nil {
			aRows.Close()
			return nil, fmt.Errorf("catalog: decode asset %d streams: %w", ma.ID, err)
		} else if len(decodedStreams) > 0 {
			ma.Streams = make([]MediaStream, len(decodedStreams))
			for i, st := range decodedStreams {
				ma.Streams[i] = MediaStream{
					AssetID:       ma.ID,
					StreamIndex:   st.StreamIndex,
					Kind:          st.Kind,
					Codec:         st.Codec,
					Profile:       st.Profile,
					BitDepth:      st.BitDepth,
					Chroma:        st.Chroma,
					Width:         st.Width,
					Height:        st.Height,
					ColorSpace:    st.ColorSpace,
					ColorTransfer: st.ColorTransfer,
					DVProfile:     st.DVProfile,
					DVBLCompatID:  st.DVBLCompatID,
					IsInterlaced:  st.IsInterlaced,
					Channels:      st.Channels,
					ChannelLayout: st.ChannelLayout,
					SampleRate:    st.SampleRate,
					Language:      st.Language,
					Title:         st.Title,
					IsDefault:     st.IsDefault,
					IsForced:      st.IsForced,
					IsExternal:    st.IsExternal,
					BlobKey:       st.BlobKey,
				}
			}
		}
		if decodedAtts, err := pg.DecodeAssetAttachments(attachmentsRaw); err != nil {
			aRows.Close()
			return nil, fmt.Errorf("catalog: decode asset %d attachments: %w", ma.ID, err)
		} else if len(decodedAtts) > 0 {
			ma.Attachments = make([]MediaAttachment, len(decodedAtts))
			for i, att := range decodedAtts {
				ma.Attachments[i] = MediaAttachment{
					AssetID:  ma.ID,
					Filename: att.Filename,
					MimeType: att.MimeType,
					BlobKey:  att.BlobKey,
				}
			}
		}

		det := details[loc.itemID]
		det.Versions[loc.vIdx].Assets = append(det.Versions[loc.vIdx].Assets, ma)
		key := assetItemKey{assetID: ma.ID, itemID: loc.itemID}
		if _, dup := seenAssetItem[key]; !dup {
			seenAssetItem[key] = struct{}{}
			if decodedMarkers, err := pg.DecodeAssetMarkers(markersRaw); err != nil {
				aRows.Close()
				return nil, fmt.Errorf("catalog: decode asset %d markers: %w", ma.ID, err)
			} else if len(decodedMarkers) > 0 {
				for _, mm := range decodedMarkers {
					det.Markers = append(det.Markers, MediaMarker{
						AssetID: ma.ID,
						Kind:    mm.Kind,
						StartMS: mm.StartMS,
						EndMS:   mm.EndMS,
						Title:   mm.Title,
						Source:  mm.Source,
					})
				}
			}
		}
	}
	aRows.Close()
	if err := aRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate media_assets batch: %w", err)
	}

	// Derive primary duration from the first version (is_default DESC, id ASC) with active assets,
	// and canonicalize item-level marker order across multi-asset versions.
	for _, det := range details {
		if len(det.Markers) > 1 {
			slices.SortFunc(det.Markers, func(a, b MediaMarker) int {
				return cmp.Or(cmp.Compare(a.StartMS, b.StartMS), strings.Compare(a.Kind, b.Kind), cmp.Compare(a.AssetID, b.AssetID))
			})
		}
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

	// 5. item_entities.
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

	// 6. catalog_item_external_ids.
	extRows, err := br.Query()
	if err != nil {
		return nil, fmt.Errorf("catalog: load catalog_item_external_ids batch: %w", err)
	}
	for extRows.Next() {
		var (
			itemID   int64
			provider string
			extID    string
		)
		if err := extRows.Scan(&itemID, &provider, &extID); err != nil {
			extRows.Close()
			return nil, fmt.Errorf("catalog: scan catalog_item_external_id: %w", err)
		}
		if provider == "" || extID == "" {
			continue
		}
		if det := details[itemID]; det != nil {
			if det.ExternalIDs == nil {
				det.ExternalIDs = make(map[string]string, 4)
			}
			det.ExternalIDs[provider] = extID
		}
	}
	extRows.Close()
	if err := extRows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate catalog_item_external_ids batch: %w", err)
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
				WHEN ci.kind IN ('series', 'season', 'album') AND COALESCE(cic.leaf_count, 0) > 0
				THEN COALESCE(ucs.watched_count, 0) >= cic.leaf_count
				ELSE COALESCE(uis.watched, FALSE)
			END AS watched,
			COALESCE(uis.position_ms, 0) AS position_ms,
			COALESCE(uis.play_count, 0) AS play_count,
			COALESCE(uis.favorite, FALSE) AS favorite,
			COALESCE(uis.last_played_at, ucs.last_played_at) AS last_played_at,
			GREATEST(0, COALESCE(cic.leaf_count, 0) - COALESCE(ucs.watched_count, 0)) AS unplayed_count,
			CASE
				WHEN COALESCE(cic.leaf_count, 0) > 0
				THEN LEAST(100.0::real, COALESCE(ucs.watched_count, 0)::real * 100.0 / cic.leaf_count::real)
				ELSE 0::real
			END AS played_percent
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN user_item_state uis
			ON uis.user_id = $1 AND uis.item_id = ci.id
		`+liveContainerCountJoinSQL+`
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

// itemVisiblePredicatesSQL builds the shared soft-delete, parental-rating, and
// blocked-tags visibility predicate for a catalog_items table alias.
func itemVisiblePredicatesSQL(alias, ratingArg, blockedTagsArg string) string {
	conds := []string{alias + ".deleted_at IS NULL"}
	if ratingArg != "" {
		conds = append(conds, fmt.Sprintf("(%[1]s.parental_rating IS NULL OR %[1]s.parental_rating <= %[2]s)", alias, ratingArg))
	}
	if blockedTagsArg != "" {
		conds = append(conds, blockedTagsNotMatchSQL(alias+".tags", blockedTagsArg))
	}
	return strings.Join(conds, " AND ")
}

// seasonParentVisibleSQL builds the shared Season visibility predicate for an
// optional LEFT JOIN'd parent season row (joined via
// `LEFT JOIN catalog_items <seasonAlias> ON <seasonAlias>.id = co.parent_id AND <seasonAlias>.kind = 'season'`).
func seasonParentVisibleSQL(seasonAlias, ratingArg, blockedTagsArg string) string {
	return fmt.Sprintf("(%s.id IS NULL OR (%s))", seasonAlias, itemVisiblePredicatesSQL(seasonAlias, ratingArg, blockedTagsArg))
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
	it.addedAtExact = addedAt.UTC()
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
		it.hasCommunityRating = true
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
