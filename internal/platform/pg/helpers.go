package pg

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	refreshVersionSummariesBodySQL = `,
			agg AS (
				SELECT
					t.version_id,
					COALESCE(SUM(CASE WHEN ps.end_ms > ps.start_ms THEN ps.end_ms - ps.start_ms ELSE ma.duration_ms END), 0)::bigint AS duration_ms,
					(ARRAY_AGG(ps.asset_id ORDER BY ps.part_index ASC, ps.asset_id ASC) FILTER (WHERE ma.id IS NOT NULL))[1] AS primary_asset_id
				FROM target t
				LEFT JOIN (
					playable_segments ps
					JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
				) ON ps.version_id = t.version_id
				GROUP BY t.version_id
			)
			UPDATE media_versions mv
			SET duration_ms = agg.duration_ms,
			    primary_asset_id = agg.primary_asset_id
			FROM agg
			WHERE mv.id = agg.version_id
			  AND (mv.duration_ms IS DISTINCT FROM agg.duration_ms OR mv.primary_asset_id IS DISTINCT FROM agg.primary_asset_id)`

	refreshVersionSummariesSQL = `
			WITH target AS (
				SELECT unnest($1::bigint[]) AS version_id
			)` + refreshVersionSummariesBodySQL

	refreshVersionSummariesByAssetIDsSQL = `
			WITH target AS (
				SELECT DISTINCT ps.version_id
				FROM playable_segments ps
				WHERE ps.asset_id = ANY($1::bigint[])
				ORDER BY ps.version_id ASC
			)` + refreshVersionSummariesBodySQL

	refreshItemVideoSummariesBodySQL = `,
			video_streams AS (
				SELECT
					mv.item_id,
					mv.is_default AS ver_default,
					mv.id AS version_id,
					ps.part_index,
					COALESCE((ms_t.ms->>'is_default')::boolean, FALSE) AS stream_default,
					COALESCE((ms_t.ms->>'stream_index')::integer, 0) AS stream_index,
					lower(COALESCE(ms_t.ms->>'codec', '')) AS codec,
					COALESCE((ms_t.ms->>'height')::integer, 0) AS height,
					(
						COALESCE((ms_t.ms->>'dv_profile')::smallint, 0) > 0
						OR lower(COALESCE(ms_t.ms->>'color_transfer', '')) IN ('smpte2084', 'arib-std-b67', 'pq', 'hlg', 'hdr10', 'hdr10+')
						OR lower(COALESCE(ms_t.ms->>'color_space', '')) LIKE '%2020%'
					) AS is_hdr,
					(
						lower(COALESCE(ms_t.ms->>'color_transfer', '')) IN ('arib-std-b67', 'hlg')
					) AS is_hlg,
					(
						COALESCE((ms_t.ms->>'dv_profile')::smallint, 0) > 0
					) AS is_dv
				FROM target t
				JOIN media_versions mv ON mv.item_id = t.item_id
				JOIN playable_segments ps ON ps.version_id = mv.id
				JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
				CROSS JOIN LATERAL jsonb_array_elements(ma.streams) AS ms_t(ms)
				WHERE ms_t.ms->>'kind' = 'video'
			),
			primary_codec AS (
				SELECT DISTINCT ON (item_id)
					item_id,
					codec AS primary_video_codec
				FROM video_streams
				ORDER BY item_id ASC, ver_default DESC, version_id ASC, part_index ASC, stream_default DESC, height DESC, stream_index ASC
			),
			agg AS (
				SELECT
					t.item_id,
					COALESCE(pc.primary_video_codec, '') AS primary_video_codec,
					COALESCE(MAX(vs.height), 0)::integer AS max_video_height,
					COALESCE(BOOL_OR(vs.is_hdr), FALSE) AS has_hdr,
					COALESCE(BOOL_OR(vs.is_hlg), FALSE) AS has_hlg,
					COALESCE(BOOL_OR(vs.is_dv), FALSE) AS has_dolby_vision
				FROM target t
				LEFT JOIN primary_codec pc ON pc.item_id = t.item_id
				LEFT JOIN video_streams vs ON vs.item_id = t.item_id
				GROUP BY t.item_id, pc.primary_video_codec
			)
			UPDATE catalog_items ci
			SET primary_video_codec = agg.primary_video_codec,
			    max_video_height    = agg.max_video_height,
			    has_hdr             = agg.has_hdr,
			    has_hlg             = agg.has_hlg,
			    has_dolby_vision    = agg.has_dolby_vision
			FROM agg
			WHERE ci.id = agg.item_id
			  AND (
				ci.primary_video_codec IS DISTINCT FROM agg.primary_video_codec
				OR ci.max_video_height IS DISTINCT FROM agg.max_video_height
				OR ci.has_hdr IS DISTINCT FROM agg.has_hdr
				OR ci.has_hlg IS DISTINCT FROM agg.has_hlg
				OR ci.has_dolby_vision IS DISTINCT FROM agg.has_dolby_vision
			  )`

	refreshItemVideoSummariesSQL = `
			WITH target AS (
				SELECT unnest($1::bigint[]) AS item_id
			)` + refreshItemVideoSummariesBodySQL

	refreshItemVideoSummariesByVersionIDsSQL = `
			WITH target AS (
				SELECT DISTINCT mv.item_id
				FROM media_versions mv
				WHERE mv.id = ANY($1::bigint[])
				  AND mv.item_id > 0
				ORDER BY mv.item_id ASC
			)` + refreshItemVideoSummariesBodySQL

	refreshItemVideoSummariesByAssetIDsSQL = `
			WITH target AS (
				SELECT DISTINCT mv.item_id
				FROM playable_segments ps
				JOIN media_versions mv ON mv.id = ps.version_id
				WHERE ps.asset_id = ANY($1::bigint[])
				  AND mv.item_id > 0
				ORDER BY mv.item_id ASC
			)` + refreshItemVideoSummariesBodySQL

	refreshContainerCountsBodySQL = `,
			active_schemes AS (
				SELECT DISTINCT t.container_id, t.kind, s.scheme
				FROM target t
				CROSS JOIN LATERAL (
					SELECT co.scheme
					FROM catalog_orderings co
					WHERE co.parent_id = t.container_id
					UNION
					SELECT co.scheme
					FROM catalog_orderings co
					WHERE t.kind = 'series'
					  AND co.series_id = t.container_id
				) s
			),
			computed AS (
				SELECT
					t.container_id,
					t.scheme,
					CASE
						WHEN t.kind = 'series' THEN (
							SELECT COUNT(*)::integer
							FROM catalog_orderings child_co
							JOIN catalog_items child_ci
							  ON child_ci.id = child_co.item_id
							 AND child_ci.deleted_at IS NULL
							 AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
							WHERE child_co.scheme = t.scheme
							  AND child_co.series_id = t.container_id
						) + (
							SELECT COUNT(*)::integer
							FROM catalog_orderings child_co
							JOIN catalog_items child_ci
							  ON child_ci.id = child_co.item_id
							 AND child_ci.deleted_at IS NULL
							 AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
							WHERE child_co.scheme = t.scheme
							  AND child_co.parent_id = t.container_id
							  AND (child_co.series_id IS NULL OR child_co.series_id <> t.container_id)
						)
						ELSE (
							SELECT COUNT(*)::integer
							FROM catalog_orderings child_co
							JOIN catalog_items child_ci
							  ON child_ci.id = child_co.item_id
							 AND child_ci.deleted_at IS NULL
							 AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
							WHERE child_co.scheme = t.scheme
							  AND child_co.parent_id = t.container_id
						)
					END AS leaf_count
				FROM active_schemes t
			),
			upserted AS (
				INSERT INTO catalog_container_counts (container_id, scheme, leaf_count)
				SELECT container_id, scheme, leaf_count
				FROM computed
				WHERE leaf_count > 0
				ORDER BY container_id ASC, scheme ASC
				ON CONFLICT (container_id, scheme) DO UPDATE
					SET leaf_count = EXCLUDED.leaf_count
				WHERE catalog_container_counts.leaf_count IS DISTINCT FROM EXCLUDED.leaf_count
			)
			DELETE FROM catalog_container_counts ccc
			WHERE `

	refreshContainerCountsDeleteTailSQL = `
			  AND NOT EXISTS (
				SELECT 1
				FROM computed c
				WHERE c.container_id = ccc.container_id
				  AND c.scheme = ccc.scheme
				  AND c.leaf_count > 0
			  )`

	refreshContainerCountsUpsertSQL = `
			WITH target AS (
				SELECT ci.id AS container_id, ci.kind
				FROM catalog_items ci
				WHERE ci.id = ANY($1::bigint[])
				  AND ci.deleted_at IS NULL
				  AND ci.kind IN ('series', 'season', 'album')
			)` + refreshContainerCountsBodySQL + `ccc.container_id = ANY($1::bigint[])` + refreshContainerCountsDeleteTailSQL

	refreshContainerCountsForItemsSQL = `
			WITH affected_containers AS (
				SELECT DISTINCT cid FROM (
					SELECT ci.id AS cid
					FROM catalog_items ci
					WHERE ci.id = ANY($1::bigint[])
					  AND ci.kind IN ('series', 'season', 'album')
					UNION
					SELECT co.parent_id AS cid
					FROM catalog_orderings co
					WHERE co.item_id = ANY($1::bigint[])
					  AND co.parent_id IS NOT NULL
					UNION
					SELECT co.series_id AS cid
					FROM catalog_orderings co
					WHERE co.item_id = ANY($1::bigint[])
					  AND co.series_id IS NOT NULL
				) raw_c
				ORDER BY cid ASC
			),
			target AS (
				SELECT ci.id AS container_id, ci.kind
				FROM catalog_items ci
				JOIN affected_containers ac ON ac.cid = ci.id
				WHERE ci.deleted_at IS NULL
				  AND ci.kind IN ('series', 'season', 'album')
			)` + refreshContainerCountsBodySQL + `ccc.container_id IN (SELECT cid FROM affected_containers)` + refreshContainerCountsDeleteTailSQL
)

// TouchSearchUpdatedAtTx stamps catalog_items.search_updated_at = now() for the
// given item IDs inside tx so the in-process search safety-net sweep picks up
// mutations even if the process crashes before the dirty queue flushes.
func TouchSearchUpdatedAtTx(ctx context.Context, tx pgx.Tx, itemIDs []int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in TouchSearchUpdatedAtTx")
	}
	norm := normalizePositiveIDs(itemIDs)
	if len(norm) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE catalog_items
		SET search_updated_at = now()
		WHERE id = ANY($1::bigint[])`, norm); err != nil {
		return fmt.Errorf("pg: touch catalog_items.search_updated_at: %w", err)
	}
	return nil
}

// TouchLibrarySearchUpdatedAtTx stamps catalog_items.search_updated_at = now()
// for all active items in libraryID inside tx.
func TouchLibrarySearchUpdatedAtTx(ctx context.Context, tx pgx.Tx, libraryID int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in TouchLibrarySearchUpdatedAtTx")
	}
	if libraryID <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE catalog_items
		SET search_updated_at = now()
		WHERE library_id = $1 AND deleted_at IS NULL`, libraryID); err != nil {
		return fmt.Errorf("pg: touch library %d search_updated_at: %w", libraryID, err)
	}
	return nil
}

// QueueRefreshVersionSummaries queues a set-based media_versions.(duration_ms,
// primary_asset_id) and catalog_items video summary refresh for versionIDs onto batch.
func QueueRefreshVersionSummaries(batch *pgx.Batch, versionIDs []int64) {
	if batch == nil {
		return
	}
	norm := normalizePositiveIDs(versionIDs)
	if len(norm) == 0 {
		return
	}
	batch.Queue(refreshVersionSummariesSQL, norm)
	batch.Queue(refreshItemVideoSummariesByVersionIDsSQL, norm)
}

// QueueRefreshVersionSummariesByAssetIDs queues a set-based media_versions
// and catalog_items video summary refresh for all versions referencing assetIDs via playable_segments.
func QueueRefreshVersionSummariesByAssetIDs(batch *pgx.Batch, assetIDs []int64) {
	if batch == nil {
		return
	}
	norm := normalizePositiveIDs(assetIDs)
	if len(norm) == 0 {
		return
	}
	batch.Queue(refreshVersionSummariesByAssetIDsSQL, norm)
	batch.Queue(refreshItemVideoSummariesByAssetIDsSQL, norm)
}

// RefreshVersionSummariesTx recomputes materialized media_versions.(duration_ms,
// primary_asset_id) and catalog_items video summaries for versionIDs inside tx.
func RefreshVersionSummariesTx(ctx context.Context, tx pgx.Tx, versionIDs []int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in RefreshVersionSummariesTx")
	}
	norm := normalizePositiveIDs(versionIDs)
	if len(norm) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, refreshVersionSummariesSQL, norm); err != nil {
		return fmt.Errorf("pg: refresh media_versions summaries: %w", err)
	}
	if _, err := tx.Exec(ctx, refreshItemVideoSummariesByVersionIDsSQL, norm); err != nil {
		return fmt.Errorf("pg: refresh catalog_items video summaries by versions: %w", err)
	}
	return nil
}

// RefreshVersionSummariesByAssetIDsTx recomputes materialized media_versions
// and catalog_items video summaries for all versions linked to assetIDs inside tx.
func RefreshVersionSummariesByAssetIDsTx(ctx context.Context, tx pgx.Tx, assetIDs []int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in RefreshVersionSummariesByAssetIDsTx")
	}
	norm := normalizePositiveIDs(assetIDs)
	if len(norm) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, refreshVersionSummariesByAssetIDsSQL, norm); err != nil {
		return fmt.Errorf("pg: refresh media_versions summaries by assets: %w", err)
	}
	if _, err := tx.Exec(ctx, refreshItemVideoSummariesByAssetIDsSQL, norm); err != nil {
		return fmt.Errorf("pg: refresh catalog_items video summaries by assets: %w", err)
	}
	return nil
}

// RefreshItemVideoSummariesTx recomputes materialized catalog_items.(primary_video_codec,
// max_video_height, has_hdr, has_hlg, has_dolby_vision) for itemIDs inside tx.
func RefreshItemVideoSummariesTx(ctx context.Context, tx pgx.Tx, itemIDs []int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in RefreshItemVideoSummariesTx")
	}
	norm := normalizePositiveIDs(itemIDs)
	if len(norm) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, refreshItemVideoSummariesSQL, norm); err != nil {
		return fmt.Errorf("pg: refresh catalog_items video summaries: %w", err)
	}
	return nil
}

// QueueRefreshItemVideoSummaries queues a set-based catalog_items video summary
// refresh for itemIDs onto batch.
func QueueRefreshItemVideoSummaries(batch *pgx.Batch, itemIDs []int64) {
	if batch == nil {
		return
	}
	norm := normalizePositiveIDs(itemIDs)
	if len(norm) == 0 {
		return
	}
	batch.Queue(refreshItemVideoSummariesSQL, norm)
}

// QueueRefreshContainerCounts queues a set-based catalog_container_counts
// refresh for containerIDs onto batch.
func QueueRefreshContainerCounts(batch *pgx.Batch, containerIDs []int64) {
	if batch == nil {
		return
	}
	norm := normalizePositiveIDs(containerIDs)
	if len(norm) == 0 {
		return
	}
	batch.Queue(refreshContainerCountsUpsertSQL, norm)
}

// RefreshContainerCountsTx recomputes catalog_container_counts for containerIDs inside tx.
func RefreshContainerCountsTx(ctx context.Context, tx pgx.Tx, containerIDs []int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in RefreshContainerCountsTx")
	}
	norm := normalizePositiveIDs(containerIDs)
	if len(norm) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, refreshContainerCountsUpsertSQL, norm); err != nil {
		return fmt.Errorf("pg: refresh catalog_container_counts: %w", err)
	}
	return nil
}

// RefreshContainerCountsForItemsTx discovers all containers affected by itemIDs
// (the items themselves if containers, plus their parent_id and series_id in
// catalog_orderings) and recomputes catalog_container_counts inside tx.
func RefreshContainerCountsForItemsTx(ctx context.Context, tx pgx.Tx, itemIDs []int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in RefreshContainerCountsForItemsTx")
	}
	norm := normalizePositiveIDs(itemIDs)
	if len(norm) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, refreshContainerCountsForItemsSQL, norm); err != nil {
		return fmt.Errorf("pg: refresh catalog_container_counts for items: %w", err)
	}
	return nil
}

// RefreshAllMaterializedSummaries recomputes all media_versions summaries and
// catalog_container_counts rows across the database. Useful for recovery tools
// and integration tests that seed raw SQL rows directly.
func RefreshAllMaterializedSummaries(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("pg: nil pool in RefreshAllMaterializedSummaries")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var versionIDs []int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(ARRAY(SELECT id FROM media_versions ORDER BY id ASC), '{}'::bigint[])`).Scan(&versionIDs); err != nil {
		return fmt.Errorf("pg: list media_versions: %w", err)
	}
	if err := RefreshVersionSummariesTx(ctx, tx, versionIDs); err != nil {
		return err
	}

	var allItemIDs []int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(ARRAY(SELECT id FROM catalog_items ORDER BY id ASC), '{}'::bigint[])`).Scan(&allItemIDs); err != nil {
		return fmt.Errorf("pg: list catalog_items: %w", err)
	}
	if err := RefreshItemVideoSummariesTx(ctx, tx, allItemIDs); err != nil {
		return err
	}

	var containerIDs []int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(ARRAY(SELECT id FROM catalog_items WHERE kind IN ('series', 'season', 'album') ORDER BY id ASC), '{}'::bigint[])`).Scan(&containerIDs); err != nil {
		return fmt.Errorf("pg: list containers: %w", err)
	}
	if err := RefreshContainerCountsTx(ctx, tx, containerIDs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// NormalizeLowerTags trims whitespace, lowercases, drops empty strings,
// deduplicates, and sorts tags in canonical ascending order.
func NormalizeLowerTags(tags []string) []string {
	if len(tags) == 0 {
		return []string{}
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
	slices.Sort(out)
	return out
}

func normalizePositiveIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// AssetStreamJSON is the canonical JSONB element stored in media_assets.streams.
type AssetStreamJSON struct {
	StreamIndex   int32   `json:"stream_index"`
	Kind          string  `json:"kind"`
	Codec         string  `json:"codec"`
	Profile       string  `json:"profile,omitempty"`
	CodecLevel    int32   `json:"codec_level,omitempty"`
	BitDepth      int16   `json:"bit_depth,omitempty"`
	Chroma        string  `json:"chroma,omitempty"`
	Width         int32   `json:"width,omitempty"`
	Height        int32   `json:"height,omitempty"`
	BitrateBPS    int64   `json:"bitrate_bps,omitempty"`
	FrameRate     float32 `json:"frame_rate,omitempty"`
	IsInterlaced  bool    `json:"is_interlaced,omitempty"`
	ColorSpace    string  `json:"color_space,omitempty"`
	ColorTransfer string  `json:"color_transfer,omitempty"`
	DVProfile     int16   `json:"dv_profile,omitempty"`
	DVBLCompatID  int16   `json:"dv_bl_compat_id,omitempty"`
	Channels      int16   `json:"channels,omitempty"`
	ChannelLayout string  `json:"channel_layout,omitempty"`
	SampleRate    int32   `json:"sample_rate,omitempty"`
	Language      string  `json:"language,omitempty"`
	Title         string  `json:"title,omitempty"`
	IsDefault     bool    `json:"is_default,omitempty"`
	IsForced      bool    `json:"is_forced,omitempty"`
	IsExternal    bool    `json:"is_external,omitempty"`
	FromSidecar   bool    `json:"from_sidecar,omitempty"` // owned by library scans, not manual uploads
	BlobKey       string  `json:"blob_key,omitempty"`
	SidecarStamp  string  `json:"sidecar_stamp,omitempty"`
}

// AssetAttachmentJSON is the canonical JSONB element stored in media_assets.attachments.
type AssetAttachmentJSON struct {
	Filename string `json:"filename"`
	MimeType string `json:"mime_type,omitempty"`
	BlobKey  string `json:"blob_key"`
}

// AssetMarkerJSON is the canonical JSONB element stored in media_assets.markers.
type AssetMarkerJSON struct {
	Kind    string `json:"kind"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Title   string `json:"title,omitempty"`
	Source  string `json:"source,omitempty"`
}

func isEmptyJSONArray(raw []byte) bool {
	s := bytes.TrimSpace(raw)
	return len(s) == 0 || bytes.Equal(s, []byte("[]")) || bytes.Equal(s, []byte("null"))
}

// DecodeAssetStreams unmarshals media_assets.streams JSONB in canonical StreamIndex ASC order.
func DecodeAssetStreams(raw []byte) ([]AssetStreamJSON, error) {
	if isEmptyJSONArray(raw) {
		return nil, nil
	}
	var out []AssetStreamJSON
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("pg: decode media_assets.streams: %w", err)
	}
	for i := 1; i < len(out); i++ {
		if out[i].StreamIndex < out[i-1].StreamIndex {
			slices.SortFunc(out, func(a, b AssetStreamJSON) int {
				return cmp.Compare(a.StreamIndex, b.StreamIndex)
			})
			break
		}
	}
	return out, nil
}

// EncodeAssetStreams deduplicates by StreamIndex (last-write-wins), sorts by StreamIndex ASC,
// and marshals to canonical JSONB text.
func EncodeAssetStreams(streams []AssetStreamJSON) (string, error) {
	if len(streams) == 0 {
		return "[]", nil
	}
	strictlyAsc := true
	for i := 1; i < len(streams); i++ {
		if streams[i].StreamIndex <= streams[i-1].StreamIndex {
			strictlyAsc = false
			break
		}
	}
	canon := streams
	if !strictlyAsc {
		posByIdx := make(map[int32]int, len(streams))
		canon = make([]AssetStreamJSON, 0, len(streams))
		for _, st := range streams {
			if pos, dup := posByIdx[st.StreamIndex]; dup {
				canon[pos] = st
				continue
			}
			posByIdx[st.StreamIndex] = len(canon)
			canon = append(canon, st)
		}
		slices.SortFunc(canon, func(a, b AssetStreamJSON) int {
			return cmp.Compare(a.StreamIndex, b.StreamIndex)
		})
	}
	b, err := json.Marshal(canon)
	if err != nil {
		return "", fmt.Errorf("pg: encode media_assets.streams: %w", err)
	}
	return string(b), nil
}

// DecodeAssetAttachments unmarshals media_assets.attachments JSONB in canonical Filename ASC order.
func DecodeAssetAttachments(raw []byte) ([]AssetAttachmentJSON, error) {
	if isEmptyJSONArray(raw) {
		return nil, nil
	}
	var out []AssetAttachmentJSON
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("pg: decode media_assets.attachments: %w", err)
	}
	sorted := true
	for i := range out {
		if out[i].MimeType == "" {
			out[i].MimeType = "application/octet-stream"
		}
		if i > 0 && out[i].Filename < out[i-1].Filename {
			sorted = false
		}
	}
	if !sorted {
		slices.SortFunc(out, func(a, b AssetAttachmentJSON) int {
			return strings.Compare(a.Filename, b.Filename)
		})
	}
	return out, nil
}

// EncodeAssetAttachments deduplicates by Filename (last-write-wins), sorts by Filename ASC,
// and marshals to canonical JSONB text.
func EncodeAssetAttachments(atts []AssetAttachmentJSON) (string, error) {
	if len(atts) == 0 {
		return "[]", nil
	}
	posByName := make(map[string]int, len(atts))
	canon := make([]AssetAttachmentJSON, 0, len(atts))
	for _, att := range atts {
		if att.MimeType == "" {
			att.MimeType = "application/octet-stream"
		}
		if pos, dup := posByName[att.Filename]; dup {
			canon[pos] = att
			continue
		}
		posByName[att.Filename] = len(canon)
		canon = append(canon, att)
	}
	slices.SortFunc(canon, func(a, b AssetAttachmentJSON) int {
		return strings.Compare(a.Filename, b.Filename)
	})
	b, err := json.Marshal(canon)
	if err != nil {
		return "", fmt.Errorf("pg: encode media_assets.attachments: %w", err)
	}
	return string(b), nil
}

// ValidateAssetMarker verifies the domain invariants previously enforced by CHECK constraints.
func ValidateAssetMarker(m AssetMarkerJSON) error {
	switch m.Kind {
	case "intro", "credits", "chapter", "recap":
	default:
		return fmt.Errorf("pg: invalid marker kind %q", m.Kind)
	}
	if m.StartMS < 0 {
		return fmt.Errorf("pg: marker start_ms %d must be >= 0", m.StartMS)
	}
	if m.EndMS < m.StartMS {
		return fmt.Errorf("pg: marker end_ms %d < start_ms %d", m.EndMS, m.StartMS)
	}
	return nil
}

// DecodeAssetMarkers unmarshals media_assets.markers JSONB in canonical (StartMS ASC, Kind ASC) order.
func DecodeAssetMarkers(raw []byte) ([]AssetMarkerJSON, error) {
	if isEmptyJSONArray(raw) {
		return nil, nil
	}
	var out []AssetMarkerJSON
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("pg: decode media_assets.markers: %w", err)
	}
	sorted := true
	for i := range out {
		if out[i].Source == "" {
			out[i].Source = "auto"
		}
		if i > 0 && cmp.Or(cmp.Compare(out[i].StartMS, out[i-1].StartMS), strings.Compare(out[i].Kind, out[i-1].Kind)) < 0 {
			sorted = false
		}
	}
	if !sorted {
		slices.SortFunc(out, func(a, b AssetMarkerJSON) int {
			return cmp.Or(cmp.Compare(a.StartMS, b.StartMS), strings.Compare(a.Kind, b.Kind))
		})
	}
	return out, nil
}

// EncodeAssetMarkers deduplicates by (Kind, StartMS) (last-write-wins), sorts by (StartMS ASC, Kind ASC),
// and marshals to canonical JSONB text.
func EncodeAssetMarkers(markers []AssetMarkerJSON) (string, error) {
	if len(markers) == 0 {
		return "[]", nil
	}
	type markerKey struct {
		kind    string
		startMS int64
	}
	posByKey := make(map[markerKey]int, len(markers))
	canon := make([]AssetMarkerJSON, 0, len(markers))
	for _, m := range markers {
		if m.Source == "" {
			m.Source = "auto"
		}
		k := markerKey{kind: m.Kind, startMS: m.StartMS}
		if pos, dup := posByKey[k]; dup {
			canon[pos] = m
			continue
		}
		posByKey[k] = len(canon)
		canon = append(canon, m)
	}
	slices.SortFunc(canon, func(a, b AssetMarkerJSON) int {
		return cmp.Or(cmp.Compare(a.StartMS, b.StartMS), strings.Compare(a.Kind, b.Kind))
	})
	b, err := json.Marshal(canon)
	if err != nil {
		return "", fmt.Errorf("pg: encode media_assets.markers: %w", err)
	}
	return string(b), nil
}

// MergeContainerMarkers replaces all container-sourced markers (chapters and
// promoted intro/credits) with incoming container markers while preserving
// manually curated and auto-detected markers.
func MergeContainerMarkers(existing, incoming []AssetMarkerJSON) []AssetMarkerJSON {
	type markerKey struct {
		kind    string
		startMS int64
	}
	merged := make([]AssetMarkerJSON, 0, len(existing)+len(incoming))
	posByKey := make(map[markerKey]int, len(existing)+len(incoming))
	for _, m := range existing {
		src := m.Source
		if src == "" {
			src = "auto"
		}
		if src == "container" {
			continue
		}
		m.Source = src
		k := markerKey{kind: m.Kind, startMS: m.StartMS}
		if pos, dup := posByKey[k]; dup {
			merged[pos] = m
			continue
		}
		posByKey[k] = len(merged)
		merged = append(merged, m)
	}
	for _, inc := range incoming {
		inc.Source = "container"
		k := markerKey{kind: inc.Kind, startMS: inc.StartMS}
		if pos, dup := posByKey[k]; dup {
			cur := merged[pos]
			if cur.Kind == "chapter" || cur.Source != "manual" {
				merged[pos] = inc
			}
			continue
		}
		posByKey[k] = len(merged)
		merged = append(merged, inc)
	}
	slices.SortFunc(merged, func(a, b AssetMarkerJSON) int {
		return cmp.Or(cmp.Compare(a.StartMS, b.StartMS), strings.Compare(a.Kind, b.Kind))
	})
	return merged
}
