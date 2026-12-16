package pg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	refreshVersionSummariesSQL = `
		WITH target AS (
			SELECT unnest($1::bigint[]) AS version_id
		),
		agg AS (
			SELECT
				t.version_id,
				COALESCE((
					SELECT SUM(CASE WHEN ps.end_ms > ps.start_ms THEN ps.end_ms - ps.start_ms ELSE ma.duration_ms END)::bigint
					FROM playable_segments ps
					JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
					WHERE ps.version_id = t.version_id
				), 0::bigint) AS duration_ms,
				(
					SELECT ps.asset_id
					FROM playable_segments ps
					JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
					WHERE ps.version_id = t.version_id
					ORDER BY ps.part_index ASC, ps.asset_id ASC
					LIMIT 1
				) AS primary_asset_id
			FROM target t
		)
		UPDATE media_versions mv
		SET duration_ms = agg.duration_ms,
		    primary_asset_id = agg.primary_asset_id
		FROM agg
		WHERE mv.id = agg.version_id
		  AND (mv.duration_ms IS DISTINCT FROM agg.duration_ms OR mv.primary_asset_id IS DISTINCT FROM agg.primary_asset_id)`

	refreshVersionSummariesByAssetIDsSQL = `
		WITH target AS (
			SELECT DISTINCT ps.version_id
			FROM playable_segments ps
			WHERE ps.asset_id = ANY($1::bigint[])
			ORDER BY ps.version_id ASC
		),
		agg AS (
			SELECT
				t.version_id,
				COALESCE((
					SELECT SUM(CASE WHEN ps.end_ms > ps.start_ms THEN ps.end_ms - ps.start_ms ELSE ma.duration_ms END)::bigint
					FROM playable_segments ps
					JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
					WHERE ps.version_id = t.version_id
				), 0::bigint) AS duration_ms,
				(
					SELECT ps.asset_id
					FROM playable_segments ps
					JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
					WHERE ps.version_id = t.version_id
					ORDER BY ps.part_index ASC, ps.asset_id ASC
					LIMIT 1
				) AS primary_asset_id
			FROM target t
		)
		UPDATE media_versions mv
		SET duration_ms = agg.duration_ms,
		    primary_asset_id = agg.primary_asset_id
		FROM agg
		WHERE mv.id = agg.version_id
		  AND (mv.duration_ms IS DISTINCT FROM agg.duration_ms OR mv.primary_asset_id IS DISTINCT FROM agg.primary_asset_id)`

	refreshItemVideoSummariesSQL = `
		WITH target AS (
			SELECT unnest($1::bigint[]) AS item_id
		),
		video_streams AS (
			SELECT
				mv.item_id,
				mv.is_default AS ver_default,
				mv.id AS version_id,
				ps.part_index,
				ms.is_default AS stream_default,
				ms.stream_index,
				lower(ms.codec) AS codec,
				ms.height,
				(
					ms.dv_profile > 0
					OR lower(ms.color_transfer) IN ('smpte2084', 'arib-std-b67', 'pq', 'hlg')
					OR lower(ms.color_space) LIKE '%2020%'
				) AS is_hdr
			FROM target t
			JOIN media_versions mv ON mv.item_id = t.item_id
			JOIN playable_segments ps ON ps.version_id = mv.id
			JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
			JOIN media_streams ms ON ms.asset_id = ma.id AND ms.kind = 'video'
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
				COALESCE(BOOL_OR(vs.is_hdr), FALSE) AS has_hdr
			FROM target t
			LEFT JOIN primary_codec pc ON pc.item_id = t.item_id
			LEFT JOIN video_streams vs ON vs.item_id = t.item_id
			GROUP BY t.item_id, pc.primary_video_codec
		)
		UPDATE catalog_items ci
		SET primary_video_codec = agg.primary_video_codec,
		    max_video_height    = agg.max_video_height,
		    has_hdr             = agg.has_hdr
		FROM agg
		WHERE ci.id = agg.item_id
		  AND (
			ci.primary_video_codec IS DISTINCT FROM agg.primary_video_codec
			OR ci.max_video_height IS DISTINCT FROM agg.max_video_height
			OR ci.has_hdr IS DISTINCT FROM agg.has_hdr
		  )`

	refreshItemVideoSummariesByVersionIDsSQL = `
		WITH target AS (
			SELECT DISTINCT mv.item_id
			FROM media_versions mv
			WHERE mv.id = ANY($1::bigint[])
			  AND mv.item_id > 0
			ORDER BY mv.item_id ASC
		),
		video_streams AS (
			SELECT
				mv.item_id,
				mv.is_default AS ver_default,
				mv.id AS version_id,
				ps.part_index,
				ms.is_default AS stream_default,
				ms.stream_index,
				lower(ms.codec) AS codec,
				ms.height,
				(
					ms.dv_profile > 0
					OR lower(ms.color_transfer) IN ('smpte2084', 'arib-std-b67', 'pq', 'hlg')
					OR lower(ms.color_space) LIKE '%2020%'
				) AS is_hdr
			FROM target t
			JOIN media_versions mv ON mv.item_id = t.item_id
			JOIN playable_segments ps ON ps.version_id = mv.id
			JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
			JOIN media_streams ms ON ms.asset_id = ma.id AND ms.kind = 'video'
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
				COALESCE(BOOL_OR(vs.is_hdr), FALSE) AS has_hdr
			FROM target t
			LEFT JOIN primary_codec pc ON pc.item_id = t.item_id
			LEFT JOIN video_streams vs ON vs.item_id = t.item_id
			GROUP BY t.item_id, pc.primary_video_codec
		)
		UPDATE catalog_items ci
		SET primary_video_codec = agg.primary_video_codec,
		    max_video_height    = agg.max_video_height,
		    has_hdr             = agg.has_hdr
		FROM agg
		WHERE ci.id = agg.item_id
		  AND (
			ci.primary_video_codec IS DISTINCT FROM agg.primary_video_codec
			OR ci.max_video_height IS DISTINCT FROM agg.max_video_height
			OR ci.has_hdr IS DISTINCT FROM agg.has_hdr
		  )`

	refreshItemVideoSummariesByAssetIDsSQL = `
		WITH target AS (
			SELECT DISTINCT mv.item_id
			FROM playable_segments ps
			JOIN media_versions mv ON mv.id = ps.version_id
			WHERE ps.asset_id = ANY($1::bigint[])
			  AND mv.item_id > 0
			ORDER BY mv.item_id ASC
		),
		video_streams AS (
			SELECT
				mv.item_id,
				mv.is_default AS ver_default,
				mv.id AS version_id,
				ps.part_index,
				ms.is_default AS stream_default,
				ms.stream_index,
				lower(ms.codec) AS codec,
				ms.height,
				(
					ms.dv_profile > 0
					OR lower(ms.color_transfer) IN ('smpte2084', 'arib-std-b67', 'pq', 'hlg')
					OR lower(ms.color_space) LIKE '%2020%'
				) AS is_hdr
			FROM target t
			JOIN media_versions mv ON mv.item_id = t.item_id
			JOIN playable_segments ps ON ps.version_id = mv.id
			JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
			JOIN media_streams ms ON ms.asset_id = ma.id AND ms.kind = 'video'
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
				COALESCE(BOOL_OR(vs.is_hdr), FALSE) AS has_hdr
			FROM target t
			LEFT JOIN primary_codec pc ON pc.item_id = t.item_id
			LEFT JOIN video_streams vs ON vs.item_id = t.item_id
			GROUP BY t.item_id, pc.primary_video_codec
		)
		UPDATE catalog_items ci
		SET primary_video_codec = agg.primary_video_codec,
		    max_video_height    = agg.max_video_height,
		    has_hdr             = agg.has_hdr
		FROM agg
		WHERE ci.id = agg.item_id
		  AND (
			ci.primary_video_codec IS DISTINCT FROM agg.primary_video_codec
			OR ci.max_video_height IS DISTINCT FROM agg.max_video_height
			OR ci.has_hdr IS DISTINCT FROM agg.has_hdr
		  )`

	refreshContainerCountsUpsertSQL = `
		WITH target AS (
			SELECT ci.id AS container_id, ci.kind
			FROM catalog_items ci
			WHERE ci.id = ANY($1::bigint[])
			  AND ci.deleted_at IS NULL
			  AND ci.kind IN ('series', 'season', 'album')
		),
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
		WHERE ccc.container_id = ANY($1::bigint[])
		  AND NOT EXISTS (
			SELECT 1
			FROM computed c
			WHERE c.container_id = ccc.container_id
			  AND c.scheme = ccc.scheme
			  AND c.leaf_count > 0
		  )`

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
		),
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
		WHERE ccc.container_id IN (SELECT cid FROM affected_containers)
		  AND NOT EXISTS (
			SELECT 1
			FROM computed c
			WHERE c.container_id = ccc.container_id
			  AND c.scheme = ccc.scheme
			  AND c.leaf_count > 0
		  )`
)

// TouchSearchUpdatedAtTx stamps catalog_items.search_updated_at = now() for the
// given item IDs inside tx so the single-node Tantivy safety-net sweep picks up
// mutations even if the process crashes before the in-process dirty queue flushes.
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
// for all items in libraryID inside tx.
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
		WHERE library_id = $1`, libraryID); err != nil {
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
// max_video_height, has_hdr) for itemIDs inside tx.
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
