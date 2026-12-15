package ingest

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// maxBulkUnnestRows bounds per-statement UNNEST array sizes so even unusually
// large direct UpsertBatch calls stay bounded in parameter count and memory
// while normal Scanner batches (default 512 assets) flush in one RTT per stage.
const maxBulkUnnestRows = 4096

func dedupSortedNonEmptyStrings(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) <= 1 {
		return out
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (r *PGRepository) loadExistingAssetBindingsTx(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	relPaths []string,
) (map[string]existingAssetBinding, error) {
	sortedPaths := dedupSortedNonEmptyStrings(relPaths)
	if len(sortedPaths) == 0 {
		return nil, nil
	}
	var out map[string]existingAssetBinding
	for start := 0; start < len(sortedPaths); start += maxBulkUnnestRows {
		chunk := sortedPaths[start:min(start+maxBulkUnnestRows, len(sortedPaths))]
		rows, err := tx.Query(ctx, `
			WITH locked AS MATERIALIZED (
				SELECT a.id, a.rel_path, a.version_id, a.part_index, a.source_key
				FROM media_assets a
				WHERE a.library_id = $1
				  AND a.rel_path = ANY($2::text[])
				ORDER BY a.id ASC
				FOR UPDATE
			)
			SELECT
				a.id,
				a.rel_path,
				COALESCE(a.version_id, 0),
				a.part_index,
				a.source_key,
				COALESCE(v.item_id, 0),
				COALESCE(co.series_id, 0),
				CASE WHEN p.kind = 'season' THEN COALESCE(co.parent_id, 0) ELSE 0 END,
				COALESCE(v.label, ''),
				COALESCE(ci.kind, ''),
				COALESCE(ci.canonical_key, ''),
				(ci.id IS NOT NULL AND ci.deleted_at IS NULL),
				(SELECT COUNT(DISTINCT ps.version_id)::int FROM playable_segments ps WHERE ps.asset_id = a.id),
				COALESCE(
					(SELECT jsonb_object_agg(e.provider, e.ext_id) FROM catalog_item_external_ids e WHERE e.item_id = ci.id),
					'{}'::jsonb
				)::text
			FROM locked a
			LEFT JOIN media_versions v ON v.id = a.version_id
			LEFT JOIN catalog_items ci ON ci.id = v.item_id
			LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = 'aired'
			LEFT JOIN catalog_items p ON p.id = co.parent_id
			ORDER BY a.id ASC`,
			libraryID, chunk,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				b       existingAssetBinding
				extJSON string
			)
			if err := rows.Scan(
				&b.AssetID, &b.RelPath, &b.VersionID, &b.PartIndex, &b.SourceKey,
				&b.ItemID, &b.SeriesID, &b.SeasonID, &b.VersionLabel,
				&b.ItemKind, &b.ItemCanonicalKey, &b.ItemActive,
				&b.SegmentVersionCount, &extJSON,
			); err != nil {
				rows.Close()
				return nil, err
			}
			if extJSON != "" && extJSON != "{}" {
				var extMap map[string]string
				if err := json.Unmarshal([]byte(extJSON), &extMap); err == nil && len(extMap) > 0 {
					b.ItemExternalIDs = normalizeExternalIDs(extMap)
				}
			}
			if out == nil {
				out = make(map[string]existingAssetBinding)
			}
			out[b.RelPath] = b
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

func (r *PGRepository) loadActiveItemsByCanonicalKeysTx(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	canonicalKeys []string,
) (map[string]int64, error) {
	sortedKeys := dedupSortedNonEmptyStrings(canonicalKeys)
	if len(sortedKeys) == 0 {
		return nil, nil
	}
	out := make(map[string]int64, len(sortedKeys))
	for start := 0; start < len(sortedKeys); start += maxBulkUnnestRows {
		chunk := sortedKeys[start:min(start+maxBulkUnnestRows, len(sortedKeys))]
		rows, err := tx.Query(ctx, `
			SELECT canonical_key, id
			FROM catalog_items
			WHERE library_id = $1
			  AND deleted_at IS NULL
			  AND canonical_key = ANY($2::text[])`,
			libraryID, chunk,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var ck string
			var id int64
			if err := rows.Scan(&ck, &id); err != nil {
				rows.Close()
				return nil, err
			}
			out[ck] = id
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// upsertAssetsBulkTx flushes a batch of scanned assets in bounded set-based SQL
// stages within tx, preserving safe manual split/merge version bindings,
// cleaning up stale playable_segments on rebind, maintaining strict deterministic
// lock ordering across all tables, and returning one UpsertedRecord per logical entry.
func (r *PGRepository) upsertAssetsBulkTx(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	assets []ScannedAsset,
	markJobsSynced bool,
	touchSearchInBatch bool,
	extraUnstampedItemIDs *[]int64,
) ([]UpsertedRecord, error) {
	if len(assets) == 0 {
		return nil, nil
	}

	// Stage 0: Inspect existing media_assets at rel_path so safe manual split/merge
	// bindings are preserved in-place instead of being undone by path parsing.
	relPaths := make([]string, len(assets))
	for i := range assets {
		relPaths[i] = assets[i].RelPath
	}
	existingBindings, err := r.loadExistingAssetBindingsTx(ctx, tx, libraryID, relPaths)
	if err != nil {
		return nil, err
	}

	normalAssets := assets
	var preservedAssets []preservedAssetWork
	if len(existingBindings) > 0 {
		var mergeCandidateKeys []string
		for i := range assets {
			a := &assets[i]
			ex, ok := existingBindings[a.RelPath]
			if !ok || !ex.ItemActive {
				continue
			}
			if ex.ItemCanonicalKey != a.Parsed.CanonicalKey && !strings.HasPrefix(ex.ItemCanonicalKey, "split:") {
				mergeCandidateKeys = append(mergeCandidateKeys, a.Parsed.CanonicalKey)
			}
		}
		activeItemByKey, err := r.loadActiveItemsByCanonicalKeysTx(ctx, tx, libraryID, mergeCandidateKeys)
		if err != nil {
			return nil, err
		}

		normalAssets = make([]ScannedAsset, 0, len(assets))
		var preservedByPath map[string]preservedAssetWork
		for i := range assets {
			a := assets[i]
			if ex, ok := existingBindings[a.RelPath]; ok {
				activeID, hasActive := activeItemByKey[a.Parsed.CanonicalKey]
				conflictingActive := hasActive && activeID != ex.ItemID
				if shouldPreserveExistingAssetBinding(a, ex, conflictingActive) {
					pw := preservedAssetWork{Asset: a, Binding: ex}
					if preservedByPath == nil {
						preservedByPath = make(map[string]preservedAssetWork)
					}
					if _, dup := preservedByPath[a.RelPath]; !dup {
						preservedAssets = append(preservedAssets, pw)
					}
					preservedByPath[a.RelPath] = pw
					continue
				}
			}
			normalAssets = append(normalAssets, a)
		}
		if len(preservedAssets) > 1 {
			slices.SortFunc(preservedAssets, func(a, b preservedAssetWork) int {
				return strings.Compare(a.Asset.RelPath, b.Asset.RelPath)
			})
		}
		for i := range preservedAssets {
			preservedAssets[i] = preservedByPath[preservedAssets[i].Asset.RelPath]
		}
	}

	graph := buildIngestBatchGraph(normalAssets)

	var (
		itemIDByKey    map[string]int64
		insertedByKey  map[string]bool
		unstampedIDs   []int64
		versionIDByKey map[versionCacheKey]int64
	)
	if len(graph.entries) > 0 {
		// Stage 1: Set-based UNNEST upsert of catalog_items across levels (root -> sub -> leaf).
		// Freshly inserted and column-updated items already carry search_updated_at = now();
		// only unchanged pre-existing items are returned in unstampedIDs.
		itemIDByKey, insertedByKey, unstampedIDs, err = r.bulkUpsertCatalogItems(ctx, tx, libraryID, graph.items)
		if err != nil {
			return nil, err
		}
	}

	// Stage 2: Single pipelined pgx.Batch for external IDs, catalog_metadata,
	// catalog_orderings, and media_versions (in strict deterministic lock order).
	extByItem := resolveBulkExternalIDs(graph.externalIDsByKey, itemIDByKey)
	for _, pw := range preservedAssets {
		if pw.Binding.ItemID > 0 {
			unstampedIDs = append(unstampedIDs, pw.Binding.ItemID)
		}
		if len(pw.Asset.Parsed.ExternalIDs) > 0 {
			extByItem = mergeExternalIDsByItem(extByItem, pw.Binding.ItemID, pw.Asset.Parsed.ExternalIDs)
		}
	}

	var orderings []bulkCatalogOrdering
	if len(graph.entries) > 0 {
		orderings = resolveBulkCatalogOrderings(graph.orderingSpecs, itemIDByKey)
	}

	versionIDByKey, err = r.pipelinePostItemWritesTx(
		ctx, tx, extByItem, orderings, graph.entries, itemIDByKey, insertedByKey,
	)
	if err != nil {
		return nil, err
	}

	// Stage 3: Set-based UNNEST upsert of physical media_assets in deterministic rel_path order.
	allPhysicalAssets := graph.physicalAssets
	if len(preservedAssets) > 0 {
		allPhysicalAssets = make([]bulkPhysicalAsset, 0, len(graph.physicalAssets)+len(preservedAssets))
		allPhysicalAssets = append(allPhysicalAssets, graph.physicalAssets...)
		for _, pw := range preservedAssets {
			srcKey := pw.Binding.SourceKey
			if srcKey == "" {
				srcKey = pw.Asset.Parsed.CanonicalKey
			}
			allPhysicalAssets = append(allPhysicalAssets, bulkPhysicalAsset{
				Asset:              pw.Asset,
				PreservedVersionID: pw.Binding.VersionID,
				PreservedPartIndex: max(pw.Binding.PartIndex, 0),
				PreservedSourceKey: srcKey,
			})
		}
		slices.SortFunc(allPhysicalAssets, func(a, b bulkPhysicalAsset) int {
			return strings.Compare(a.Asset.RelPath, b.Asset.RelPath)
		})
	}

	assetIDByPath, revByPath, existingAssetIDs, err := r.bulkUpsertMediaAssets(
		ctx, tx, libraryID, allPhysicalAssets, itemIDByKey, versionIDByKey, markJobsSynced,
	)
	if err != nil {
		return nil, err
	}

	// Stage 4: Single pipelined pgx.Batch for stale segment cleanup, playable_segments,
	// media_streams, media_markers, container_item_counts, and search_updated_at.
	pgBatch := &pgx.Batch{}

	// Clean up stale playable_segments in one UNNEST DELETE when existing assets
	// were rebound to a different version or part (e.g. a different work replaced the path).
	if len(existingBindings) > 0 {
		var staleAssetIDs, staleVersionIDs []int64
		for i := range graph.physicalAssets {
			pa := &graph.physicalAssets[i]
			ex, hadEx := existingBindings[pa.Asset.RelPath]
			if !hadEx || ex.VersionID <= 0 || MultiEpisodeSpan(pa.Asset.Parsed) > 1 {
				continue
			}
			aid := assetIDByPath[pa.Asset.RelPath]
			newIID := itemIDByKey[pa.PrimaryItemKey]
			newVID := versionIDByKey[versionCacheKey{itemID: newIID, label: pa.PrimaryVersionLabel}]
			newPart := max(pa.Asset.Parsed.PartIndex, 0)
			if aid > 0 && newVID > 0 && (newVID != ex.VersionID || newPart != ex.PartIndex) {
				staleAssetIDs = append(staleAssetIDs, aid)
				staleVersionIDs = append(staleVersionIDs, ex.VersionID)
				if ex.ItemID > 0 {
					unstampedIDs = append(unstampedIDs, ex.ItemID)
				}
			}
		}
		if len(staleAssetIDs) > 0 {
			pgBatch.Queue(`
				DELETE FROM playable_segments ps
				USING unnest($1::bigint[], $2::bigint[]) AS u(aid, vid)
				WHERE ps.asset_id = u.aid AND ps.version_id = u.vid`,
				staleAssetIDs, staleVersionIDs,
			)
		}
	}

	segments := buildBulkPlayableSegments(graph.entries, itemIDByKey, versionIDByKey, assetIDByPath)
	if len(preservedAssets) > 0 {
		for _, pw := range preservedAssets {
			aid := assetIDByPath[pw.Asset.RelPath]
			if aid <= 0 || pw.Binding.VersionID <= 0 {
				continue
			}
			segments = append(segments, bulkPlayableSegment{
				VersionID: pw.Binding.VersionID,
				PartIndex: max(pw.Binding.PartIndex, 0),
				AssetID:   aid,
				StartMS:   0,
				EndMS:     max(pw.Asset.Facts.DurationMS, int64(0)),
			})
		}
		slices.SortFunc(segments, func(a, b bulkPlayableSegment) int {
			return cmp.Or(cmp.Compare(a.VersionID, b.VersionID), cmp.Compare(a.PartIndex, b.PartIndex))
		})
	}
	queueBulkPlayableSegments(pgBatch, segments)

	// Reorder allPhysicalAssets in-place by ascending asset_id so stream and chapter
	// writes lock rows deterministically without copying ScannedAsset structs.
	slices.SortFunc(allPhysicalAssets, func(a, b bulkPhysicalAsset) int {
		return cmp.Compare(assetIDByPath[a.Asset.RelPath], assetIDByPath[b.Asset.RelPath])
	})

	streamCols := buildBulkMediaStreamColumnsFromPhysical(allPhysicalAssets, assetIDByPath)
	if len(existingAssetIDs) > 0 {
		for start := 0; start < len(existingAssetIDs); start += maxBulkUnnestRows {
			end := min(start+maxBulkUnnestRows, len(existingAssetIDs))
			pgBatch.Queue(`DELETE FROM media_streams WHERE asset_id = ANY($1::bigint[])`, existingAssetIDs[start:end])
		}
	}
	queueBulkMediaStreams(pgBatch, streamCols)

	chapCols := buildBulkChapterColumnsFromPhysical(allPhysicalAssets, assetIDByPath)
	if len(existingAssetIDs) > 0 {
		for start := 0; start < len(existingAssetIDs); start += maxBulkUnnestRows {
			end := min(start+maxBulkUnnestRows, len(existingAssetIDs))
			pgBatch.Queue(`
				DELETE FROM media_markers
				WHERE asset_id = ANY($1::bigint[]) AND kind = 'chapter' AND source = 'container'`,
				existingAssetIDs[start:end],
			)
		}
	}
	queueBulkContainerChapters(pgBatch, chapCols)

	// Collect UpsertedRecords and pipeline container_item_counts + search_updated_at.
	var touchedContainers []int64
	records := make([]UpsertedRecord, 0, len(graph.entries)+len(preservedAssets))
	for _, e := range graph.entries {
		itemID := itemIDByKey[e.ItemKey]
		var seriesID, seasonID int64
		if e.SeriesKey != "" {
			seriesID = itemIDByKey[e.SeriesKey]
			if seriesID > 0 {
				touchedContainers = append(touchedContainers, seriesID)
			}
		}
		if e.SeasonKey != "" {
			seasonID = itemIDByKey[e.SeasonKey]
			if seasonID > 0 {
				touchedContainers = append(touchedContainers, seasonID)
			}
		}
		records = append(records, UpsertedRecord{
			ItemID:        itemID,
			SeriesID:      seriesID,
			SeasonID:      seasonID,
			VersionID:     versionIDByKey[versionCacheKey{itemID: itemID, label: e.VersionLabel}],
			AssetID:       assetIDByPath[e.RelPath],
			RelPath:       e.RelPath,
			MediaRevision: revByPath[e.RelPath],
			CanonicalKey:  e.ItemKey,
			EpisodeNumber: e.EpisodeNumber,
		})
	}
	for _, pw := range preservedAssets {
		if pw.Binding.SeriesID > 0 {
			touchedContainers = append(touchedContainers, pw.Binding.SeriesID)
		}
		if pw.Binding.SeasonID > 0 {
			touchedContainers = append(touchedContainers, pw.Binding.SeasonID)
		}
		records = append(records, UpsertedRecord{
			ItemID:        pw.Binding.ItemID,
			SeriesID:      pw.Binding.SeriesID,
			SeasonID:      pw.Binding.SeasonID,
			VersionID:     pw.Binding.VersionID,
			AssetID:       assetIDByPath[pw.Asset.RelPath],
			RelPath:       pw.Asset.RelPath,
			MediaRevision: revByPath[pw.Asset.RelPath],
			CanonicalKey:  pw.Binding.ItemCanonicalKey,
			EpisodeNumber: pw.Asset.Parsed.EpisodeNumber,
		})
	}
	if len(touchedContainers) > 0 {
		queueRefreshContainerItemCounts(pgBatch, touchedContainers)
	}

	if len(unstampedIDs) > 0 {
		if touchSearchInBatch {
			if normIDs := dedupSortedPositiveIDs(unstampedIDs); len(normIDs) > 0 {
				pgBatch.Queue(`
					UPDATE catalog_items
					SET search_updated_at = now()
					WHERE id = ANY($1::bigint[])`,
					normIDs,
				)
			}
		} else if extraUnstampedItemIDs != nil {
			*extraUnstampedItemIDs = append(*extraUnstampedItemIDs, unstampedIDs...)
		}
	}

	if err := execPGXBatchTx(ctx, tx, pgBatch); err != nil {
		return nil, err
	}
	return records, nil
}

const bulkUpsertCatalogItemsSQL = `
	WITH input AS MATERIALIZED (
		SELECT k, ck, t, st, NULLIF(ry, 0) AS ry
		FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::smallint[]) AS u(k, ck, t, st, ry)
	),
	upserted AS (
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year)
		SELECT $1, k, ck, t, st, ry
		FROM input
		ON CONFLICT (library_id, canonical_key) WHERE deleted_at IS NULL DO UPDATE SET
			title             = COALESCE(NULLIF(catalog_items.title, ''), EXCLUDED.title),
			sort_title        = COALESCE(NULLIF(catalog_items.sort_title, ''), EXCLUDED.sort_title),
			release_year      = COALESCE(catalog_items.release_year, EXCLUDED.release_year),
			updated_at        = now(),
			search_updated_at = now()
		WHERE (catalog_items.title = '' AND EXCLUDED.title <> '')
		   OR (catalog_items.sort_title = '' AND EXCLUDED.sort_title <> '')
		   OR (catalog_items.release_year IS NULL AND EXCLUDED.release_year IS NOT NULL)
		RETURNING canonical_key, id, (xmax = 0) AS inserted
	)
	SELECT canonical_key, id, inserted, TRUE AS stamped FROM upserted
	UNION ALL
	SELECT ci.canonical_key, ci.id, FALSE AS inserted, FALSE AS stamped
	FROM input i
	JOIN catalog_items ci
	  ON ci.library_id = $1 AND ci.deleted_at IS NULL AND ci.canonical_key = i.ck
	WHERE NOT EXISTS (SELECT 1 FROM upserted u WHERE u.canonical_key = i.ck)`

func (r *PGRepository) bulkUpsertCatalogItems(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	items []bulkCatalogItem,
) (map[string]int64, map[string]bool, []int64, error) {
	idByKey := make(map[string]int64, len(items))
	insertedByKey := make(map[string]bool, len(items))
	var unstampedIDs []int64
	if len(items) == 0 {
		return idByKey, insertedByKey, nil, nil
	}

	for start := 0; start < len(items); start += maxBulkUnnestRows {
		chunk := items[start:min(start+maxBulkUnnestRows, len(items))]
		n := len(chunk)
		kinds := make([]string, n)
		canonicalKeys := make([]string, n)
		titles := make([]string, n)
		sortTitles := make([]string, n)
		years := make([]int16, n)
		for i, it := range chunk {
			title := it.Title
			if title == "" {
				title = it.CanonicalKey
			}
			sortTitle := it.SortTitle
			if sortTitle == "" {
				sortTitle = makeSortTitle(title)
			}
			kinds[i] = normalizeCatalogKind(it.Kind)
			canonicalKeys[i] = it.CanonicalKey
			titles[i] = title
			sortTitles[i] = sortTitle
			if it.ReleaseYear > 0 {
				years[i] = it.ReleaseYear
			}
		}

		rows, err := tx.Query(ctx, bulkUpsertCatalogItemsSQL,
			libraryID, kinds, canonicalKeys, titles, sortTitles, years,
		)
		if err != nil {
			return nil, nil, nil, err
		}
		returnedCount := 0
		for rows.Next() {
			var ck string
			var id int64
			var inserted, stamped bool
			if err := rows.Scan(&ck, &id, &inserted, &stamped); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			returnedCount++
			idByKey[ck] = id
			insertedByKey[ck] = inserted
			if !stamped && id > 0 {
				unstampedIDs = append(unstampedIDs, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, nil, err
		}

		// Safety fallback for READ COMMITTED concurrent insert races where a sibling
		// transaction committed a matching canonical_key after this CTE's snapshot began.
		if returnedCount < n {
			missingKeys := make([]string, 0, n-returnedCount)
			for _, ck := range canonicalKeys {
				if _, ok := idByKey[ck]; !ok {
					missingKeys = append(missingKeys, ck)
				}
			}
			if len(missingKeys) > 0 {
				exRows, err := tx.Query(ctx, `
					SELECT canonical_key, id
					FROM catalog_items
					WHERE library_id = $1
					  AND deleted_at IS NULL
					  AND canonical_key = ANY($2::text[])`,
					libraryID, missingKeys,
				)
				if err != nil {
					return nil, nil, nil, err
				}
				for exRows.Next() {
					var ck string
					var id int64
					if err := exRows.Scan(&ck, &id); err != nil {
						exRows.Close()
						return nil, nil, nil, err
					}
					idByKey[ck] = id
					insertedByKey[ck] = false
					if id > 0 {
						unstampedIDs = append(unstampedIDs, id)
					}
				}
				exRows.Close()
				if err := exRows.Err(); err != nil {
					return nil, nil, nil, err
				}
			}
		}
	}

	return idByKey, insertedByKey, unstampedIDs, nil
}

func queueBulkItemExternalIDs(pgBatch *pgx.Batch, extByItem map[int64]map[string]string) error {
	if len(extByItem) == 0 {
		return nil
	}

	itemIDs := make([]int64, 0, len(extByItem))
	for iid, m := range extByItem {
		if iid > 0 && len(m) > 0 {
			itemIDs = append(itemIDs, iid)
		}
	}
	if len(itemIDs) == 0 {
		return nil
	}
	slices.Sort(itemIDs)

	var (
		pairItemIDs = make([]int64, 0, len(itemIDs))
		providers   = make([]string, 0, len(itemIDs))
		extIDs      = make([]string, 0, len(itemIDs))
		metaItemIDs = make([]int64, 0, len(itemIDs))
		metaJSONs   = make([]string, 0, len(itemIDs))
	)
	var keysBuf [8]string
	for _, iid := range itemIDs {
		norm := extByItem[iid]
		if len(norm) == 0 {
			continue
		}
		keys := keysBuf[:0]
		for p := range norm {
			keys = append(keys, p)
		}
		slices.Sort(keys)
		for _, p := range keys {
			pairItemIDs = append(pairItemIDs, iid)
			providers = append(providers, p)
			extIDs = append(extIDs, norm[p])
		}
		rawJSON, err := json.Marshal(norm)
		if err != nil {
			return err
		}
		metaItemIDs = append(metaItemIDs, iid)
		metaJSONs = append(metaJSONs, string(rawJSON))
	}
	if len(pairItemIDs) == 0 {
		return nil
	}

	for start := 0; start < len(pairItemIDs); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(pairItemIDs))
		pgBatch.Queue(`
			INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
			SELECT iid, p, e
			FROM unnest($1::bigint[], $2::text[], $3::text[]) AS u(iid, p, e)
			ON CONFLICT (item_id, provider) DO UPDATE SET
				ext_id = EXCLUDED.ext_id
			WHERE catalog_item_external_ids.ext_id IS DISTINCT FROM EXCLUDED.ext_id`,
			pairItemIDs[start:end], providers[start:end], extIDs[start:end],
		)
	}

	for start := 0; start < len(metaItemIDs); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(metaItemIDs))
		pgBatch.Queue(`
			INSERT INTO catalog_metadata (item_id, external_ids, updated_at)
			SELECT iid, ext::jsonb, now()
			FROM unnest($1::bigint[], $2::text[]) AS u(iid, ext)
			ON CONFLICT (item_id) DO UPDATE SET
				external_ids = COALESCE(catalog_metadata.external_ids, '{}'::jsonb) || EXCLUDED.external_ids,
				updated_at   = now()
			WHERE COALESCE(catalog_metadata.external_ids, '{}'::jsonb)
				IS DISTINCT FROM (COALESCE(catalog_metadata.external_ids, '{}'::jsonb) || EXCLUDED.external_ids)`,
			metaItemIDs[start:end], metaJSONs[start:end],
		)
	}
	return nil
}

func queueBulkCatalogOrderings(pgBatch *pgx.Batch, orderings []bulkCatalogOrdering) {
	if len(orderings) == 0 {
		return
	}
	for start := 0; start < len(orderings); start += maxBulkUnnestRows {
		chunk := orderings[start:min(start+maxBulkUnnestRows, len(orderings))]
		n := len(chunk)
		itemIDs := make([]int64, n)
		schemes := make([]string, n)
		parentIDs := make([]int64, n)
		seriesIDs := make([]int64, n)
		groupNums := make([]int, n)
		itemNums := make([]int, n)
		for i, o := range chunk {
			itemIDs[i] = o.ItemID
			schemes[i] = o.Scheme
			if o.ParentID != nil {
				parentIDs[i] = *o.ParentID
			}
			if o.SeriesID != nil {
				seriesIDs[i] = *o.SeriesID
			}
			groupNums[i] = o.GroupNum
			itemNums[i] = o.ItemNum
		}

		pgBatch.Queue(`
			INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
			SELECT iid, sch, NULLIF(pid, 0), NULLIF(sid, 0), gn, inum
			FROM unnest(
				$1::bigint[], $2::text[], $3::bigint[], $4::bigint[], $5::integer[], $6::integer[]
			) AS u(iid, sch, pid, sid, gn, inum)
			ON CONFLICT (item_id, scheme) DO UPDATE SET
				parent_id = EXCLUDED.parent_id,
				series_id = EXCLUDED.series_id,
				group_num = EXCLUDED.group_num,
				item_num  = EXCLUDED.item_num
			WHERE catalog_orderings.parent_id IS DISTINCT FROM EXCLUDED.parent_id
			   OR catalog_orderings.series_id IS DISTINCT FROM EXCLUDED.series_id
			   OR catalog_orderings.group_num IS DISTINCT FROM EXCLUDED.group_num
			   OR catalog_orderings.item_num  IS DISTINCT FROM EXCLUDED.item_num`,
			itemIDs, schemes, parentIDs, seriesIDs, groupNums, itemNums,
		)
	}
}

type bulkVersionInput struct {
	itemID      int64
	label       string
	isFirst     bool
	preExisting bool
}

const bulkUpsertMediaVersionsSQL = `
	WITH input AS MATERIALIZED (
		SELECT iid, lbl, is_first, is_preexisting
		FROM unnest($1::bigint[], $2::text[], $3::boolean[], $4::boolean[]) AS u(iid, lbl, is_first, is_preexisting)
	),
	existing_ver AS MATERIALIZED (
		SELECT mv.item_id, mv.label, mv.id
		FROM media_versions mv
		WHERE mv.item_id = ANY(ARRAY(SELECT DISTINCT iid FROM input WHERE is_preexisting))
	),
	inserted AS (
		INSERT INTO media_versions (item_id, label, is_default)
		SELECT
			i.iid,
			i.lbl,
			(i.is_first AND NOT EXISTS (SELECT 1 FROM existing_ver e WHERE e.item_id = i.iid))
		FROM input i
		WHERE NOT EXISTS (
			SELECT 1 FROM existing_ver e WHERE e.item_id = i.iid AND e.label = i.lbl
		)
		ORDER BY i.iid ASC, i.lbl ASC
		ON CONFLICT (item_id, label) DO NOTHING
		RETURNING item_id, label, id
	)
	SELECT item_id, label, id FROM inserted
	UNION ALL
	SELECT e.item_id, e.label, e.id
	FROM input i
	JOIN existing_ver e ON e.item_id = i.iid AND e.label = i.lbl`

// pipelinePostItemWritesTx pipelines Stage-1 external IDs, catalog_orderings,
// and set-based media_versions resolution/insertion into a single pgx.Batch
// round-trip for cold, warm, and mixed batches alike.
func (r *PGRepository) pipelinePostItemWritesTx(
	ctx context.Context,
	tx pgx.Tx,
	extByItem map[int64]map[string]string,
	orderings []bulkCatalogOrdering,
	entries []bulkLogicalEntry,
	itemIDByKey map[string]int64,
	insertedByKey map[string]bool,
) (map[versionCacheKey]int64, error) {
	pgBatch := &pgx.Batch{}
	if err := queueBulkItemExternalIDs(pgBatch, extByItem); err != nil {
		return nil, err
	}
	queueBulkCatalogOrderings(pgBatch, orderings)

	if len(entries) == 0 {
		if err := execPGXBatchTx(ctx, tx, pgBatch); err != nil {
			return nil, err
		}
		return nil, nil
	}

	seenVer := make(map[versionCacheKey]struct{}, len(entries))
	uniqueVers := make([]bulkVersionInput, 0, len(entries))
	for _, e := range entries {
		iid := itemIDByKey[e.ItemKey]
		if iid <= 0 {
			continue
		}
		key := versionCacheKey{itemID: iid, label: e.VersionLabel}
		if _, dup := seenVer[key]; dup {
			continue
		}
		seenVer[key] = struct{}{}
		uniqueVers = append(uniqueVers, bulkVersionInput{
			itemID:      iid,
			label:       e.VersionLabel,
			preExisting: !insertedByKey[e.ItemKey],
		})
	}
	slices.SortFunc(uniqueVers, func(a, b bulkVersionInput) int {
		return cmp.Or(cmp.Compare(a.itemID, b.itemID), strings.Compare(a.label, b.label))
	})
	for i := range uniqueVers {
		if i == 0 || uniqueVers[i].itemID != uniqueVers[i-1].itemID {
			uniqueVers[i].isFirst = true
		}
	}

	versionIDByKey := make(map[versionCacheKey]int64, len(uniqueVers))
	readVersions := func(rows pgx.Rows) error {
		for rows.Next() {
			var k versionCacheKey
			var id int64
			if err := rows.Scan(&k.itemID, &k.label, &id); err != nil {
				return err
			}
			versionIDByKey[k] = id
		}
		return rows.Err()
	}

	for start := 0; start < len(uniqueVers); start += maxBulkUnnestRows {
		chunk := uniqueVers[start:min(start+maxBulkUnnestRows, len(uniqueVers))]
		n := len(chunk)
		itemIDs := make([]int64, n)
		labels := make([]string, n)
		isFirsts := make([]bool, n)
		preExist := make([]bool, n)
		for i, v := range chunk {
			itemIDs[i] = v.itemID
			labels[i] = v.label
			isFirsts[i] = v.isFirst
			preExist[i] = v.preExisting
		}
		pgBatch.Queue(bulkUpsertMediaVersionsSQL, itemIDs, labels, isFirsts, preExist).Query(readVersions)
	}

	if err := tx.SendBatch(ctx, pgBatch).Close(); err != nil {
		return nil, err
	}

	// Safety fallback for concurrent READ COMMITTED version insert races where
	// ON CONFLICT DO NOTHING skipped a row committed after the CTE's snapshot.
	if len(versionIDByKey) < len(uniqueVers) {
		var missingItemIDs []int64
		for _, v := range uniqueVers {
			if _, ok := versionIDByKey[versionCacheKey{itemID: v.itemID, label: v.label}]; !ok {
				missingItemIDs = append(missingItemIDs, v.itemID)
			}
		}
		missingItemIDs = dedupSortedPositiveIDs(missingItemIDs)
		if len(missingItemIDs) > 0 {
			rows, err := tx.Query(ctx, `
				SELECT item_id, label, id
				FROM media_versions
				WHERE item_id = ANY($1::bigint[])`,
				missingItemIDs,
			)
			if err != nil {
				return nil, err
			}
			err = readVersions(rows)
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}

	return versionIDByKey, nil
}

func (r *PGRepository) bulkUpsertMediaAssets(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	physicalAssets []bulkPhysicalAsset,
	itemIDByKey map[string]int64,
	versionIDByKey map[versionCacheKey]int64,
	markJobsSynced bool,
) (map[string]int64, map[string]int32, []int64, error) {
	assetIDByPath := make(map[string]int64, len(physicalAssets))
	revByPath := make(map[string]int32, len(physicalAssets))
	var existingAssetIDs []int64

	for start := 0; start < len(physicalAssets); start += maxBulkUnnestRows {
		chunk := physicalAssets[start:min(start+maxBulkUnnestRows, len(physicalAssets))]
		n := len(chunk)
		verIDs := make([]int64, n)
		partIdx := make([]int, n)
		relPaths := make([]string, n)
		fileSizes := make([]int64, n)
		mtimes := make([]int64, n)
		etags := make([]string, n)
		fps := make([]string, n)
		sourceKeys := make([]string, n)
		containers := make([]string, n)
		durations := make([]int64, n)
		bitrates := make([]int64, n)
		revs := make([]int32, n)
		jobsRevs := make([]int32, n)
		probeSrcs := make([]string, n)
		sidecarDigests := make([]string, n)

		for i := range chunk {
			pa := &chunk[i]
			a := &pa.Asset
			if pa.PreservedVersionID > 0 {
				verIDs[i] = pa.PreservedVersionID
				partIdx[i] = max(pa.PreservedPartIndex, 0)
				sourceKeys[i] = pa.PreservedSourceKey
			} else {
				iid := itemIDByKey[pa.PrimaryItemKey]
				verIDs[i] = versionIDByKey[versionCacheKey{itemID: iid, label: pa.PrimaryVersionLabel}]
				partIdx[i] = max(a.Parsed.PartIndex, 0)
				sourceKeys[i] = a.Parsed.CanonicalKey
			}
			relPaths[i] = a.RelPath
			fileSizes[i] = max(a.FileSize, int64(0))
			mtimes[i] = a.MtimeNS
			etags[i] = a.ETag
			fps[i] = a.Fingerprint
			container := a.Facts.Container
			if container == "" {
				container = ContainerHint(a.RelPath)
			}
			containers[i] = container
			durations[i] = max(a.Facts.DurationMS, int64(0))
			bitrates[i] = max(a.Facts.BitrateBPS, int64(0))
			rev := max(a.MediaRevision, int32(1))
			revs[i] = rev
			if markJobsSynced {
				jobsRevs[i] = rev
			}
			probeSrcs[i] = normalizeProbeSource(a.Facts.ProbeSource)
			sidecarDigests[i] = a.SidecarDigest
		}

		aRows, err := tx.Query(ctx, `
			INSERT INTO media_assets (
				version_id, part_index, library_id, rel_path, file_size, mtime_ns, etag,
				fingerprint, source_key, container, duration_ms, bitrate_bps, media_revision,
				jobs_revision, status, probe_source, sidecar_digest, updated_at
			)
			SELECT vid, pi, $1, rp, fs, mt, et, fp, sk, c, dur, br, rev, jrev, 'active', ps, sd, now()
			FROM unnest(
				$2::bigint[], $3::integer[], $4::text[], $5::bigint[], $6::bigint[], $7::text[],
				$8::text[], $9::text[], $10::text[], $11::bigint[], $12::bigint[], $13::integer[],
				$14::integer[], $15::text[], $16::text[]
			) AS u(vid, pi, rp, fs, mt, et, fp, sk, c, dur, br, rev, jrev, ps, sd)
			ON CONFLICT (library_id, rel_path) DO UPDATE SET
				version_id     = EXCLUDED.version_id,
				part_index     = EXCLUDED.part_index,
				file_size      = EXCLUDED.file_size,
				mtime_ns       = EXCLUDED.mtime_ns,
				etag           = EXCLUDED.etag,
				fingerprint    = EXCLUDED.fingerprint,
				source_key     = EXCLUDED.source_key,
				container      = EXCLUDED.container,
				duration_ms    = EXCLUDED.duration_ms,
				bitrate_bps    = EXCLUDED.bitrate_bps,
				media_revision = GREATEST(media_assets.media_revision + 1, EXCLUDED.media_revision),
				jobs_revision  = CASE
					WHEN $17::boolean THEN GREATEST(media_assets.media_revision + 1, EXCLUDED.media_revision)
					ELSE 0
				END,
				index_blob_key = '',
				index_version  = 0,
				status         = 'active',
				probe_source   = EXCLUDED.probe_source,
				sidecar_digest = EXCLUDED.sidecar_digest,
				updated_at     = now()
			RETURNING rel_path, id, media_revision, (xmax = 0)`,
			libraryID, verIDs, partIdx, relPaths, fileSizes, mtimes, etags,
			fps, sourceKeys, containers, durations, bitrates, revs, jobsRevs,
			probeSrcs, sidecarDigests, markJobsSynced,
		)
		if err != nil {
			return nil, nil, nil, err
		}
		for aRows.Next() {
			var rp string
			var aid int64
			var rev int32
			var inserted bool
			if err := aRows.Scan(&rp, &aid, &rev, &inserted); err != nil {
				aRows.Close()
				return nil, nil, nil, err
			}
			assetIDByPath[rp] = aid
			revByPath[rp] = rev
			if !inserted || rev > 1 {
				existingAssetIDs = append(existingAssetIDs, aid)
			}
		}
		aRows.Close()
		if err := aRows.Err(); err != nil {
			return nil, nil, nil, err
		}
	}

	slices.Sort(existingAssetIDs)
	return assetIDByPath, revByPath, existingAssetIDs, nil
}

func queueBulkPlayableSegments(pgBatch *pgx.Batch, segments []bulkPlayableSegment) {
	for start := 0; start < len(segments); start += maxBulkUnnestRows {
		chunk := segments[start:min(start+maxBulkUnnestRows, len(segments))]
		n := len(chunk)
		segVerIDs := make([]int64, n)
		segParts := make([]int, n)
		segAssetIDs := make([]int64, n)
		segStarts := make([]int64, n)
		segEnds := make([]int64, n)
		for i, sr := range chunk {
			segVerIDs[i] = sr.VersionID
			segParts[i] = sr.PartIndex
			segAssetIDs[i] = sr.AssetID
			segStarts[i] = sr.StartMS
			segEnds[i] = sr.EndMS
		}
		pgBatch.Queue(`
			INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms)
			SELECT vid, pi, aid, sms, ems
			FROM unnest($1::bigint[], $2::integer[], $3::bigint[], $4::bigint[], $5::bigint[]) AS u(vid, pi, aid, sms, ems)
			ON CONFLICT (version_id, part_index) DO UPDATE SET
				asset_id = EXCLUDED.asset_id,
				start_ms = EXCLUDED.start_ms,
				end_ms   = EXCLUDED.end_ms
			WHERE playable_segments.asset_id IS DISTINCT FROM EXCLUDED.asset_id
			   OR playable_segments.start_ms IS DISTINCT FROM EXCLUDED.start_ms
			   OR playable_segments.end_ms   IS DISTINCT FROM EXCLUDED.end_ms`,
			segVerIDs, segParts, segAssetIDs, segStarts, segEnds,
		)
	}
}

const bulkInsertMediaStreamsSQL = `
	INSERT INTO media_streams (
		asset_id, stream_index, kind, codec, profile, codec_level, bit_depth, chroma,
		width, height, bitrate_bps, frame_rate, is_interlaced, color_space, color_transfer, dv_profile,
		channels, channel_layout, sample_rate, language, title,
		is_default, is_forced, is_external, blob_key
	)
	SELECT aid, idx, k, c, pr, lvl, bd, chm, w, h, bps, fps, intl, cs, ct, dv, ch, cl, sr, lang, ttl, def, frc, ext, bk
	FROM unnest(
		$1::bigint[], $2::integer[], $3::text[], $4::text[], $5::text[],
		$6::integer[], $7::smallint[], $8::text[], $9::integer[], $10::integer[],
		$11::bigint[], $12::real[], $13::boolean[], $14::text[], $15::text[],
		$16::smallint[], $17::smallint[], $18::text[], $19::integer[], $20::text[],
		$21::text[], $22::boolean[], $23::boolean[], $24::boolean[], $25::text[]
	) AS u(aid, idx, k, c, pr, lvl, bd, chm, w, h, bps, fps, intl, cs, ct, dv, ch, cl, sr, lang, ttl, def, frc, ext, bk)
	ON CONFLICT (asset_id, stream_index) DO UPDATE SET
		kind           = EXCLUDED.kind,
		codec          = EXCLUDED.codec,
		profile        = EXCLUDED.profile,
		codec_level    = EXCLUDED.codec_level,
		bit_depth      = EXCLUDED.bit_depth,
		chroma         = EXCLUDED.chroma,
		width          = EXCLUDED.width,
		height         = EXCLUDED.height,
		bitrate_bps    = EXCLUDED.bitrate_bps,
		frame_rate     = EXCLUDED.frame_rate,
		is_interlaced  = EXCLUDED.is_interlaced,
		color_space    = EXCLUDED.color_space,
		color_transfer = EXCLUDED.color_transfer,
		dv_profile     = EXCLUDED.dv_profile,
		channels       = EXCLUDED.channels,
		channel_layout = EXCLUDED.channel_layout,
		sample_rate    = EXCLUDED.sample_rate,
		language       = EXCLUDED.language,
		title          = EXCLUDED.title,
		is_default     = EXCLUDED.is_default,
		is_forced      = EXCLUDED.is_forced,
		is_external    = EXCLUDED.is_external,
		blob_key       = EXCLUDED.blob_key`

func queueBulkMediaStreams(pgBatch *pgx.Batch, cols bulkMediaStreamColumns) {
	for start := 0; start < len(cols.assetIDs); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(cols.assetIDs))
		pgBatch.Queue(bulkInsertMediaStreamsSQL,
			cols.assetIDs[start:end], cols.indices[start:end], cols.kinds[start:end], cols.codecs[start:end], cols.profiles[start:end],
			cols.codecLevels[start:end], cols.bitDepths[start:end], cols.chromas[start:end], cols.widths[start:end], cols.heights[start:end],
			cols.bitrates[start:end], cols.frameRates[start:end], cols.interlaced[start:end], cols.colorSpaces[start:end], cols.colorTransfers[start:end],
			cols.dvProfiles[start:end], cols.channels[start:end], cols.channelLayouts[start:end], cols.sampleRates[start:end], cols.languages[start:end],
			cols.titles[start:end], cols.isDefaults[start:end], cols.isForced[start:end], cols.isExternal[start:end], cols.blobKeys[start:end],
		)
	}
}

func execPGXBatchTx(ctx context.Context, tx pgx.Tx, pgBatch *pgx.Batch) error {
	if pgBatch.Len() == 0 {
		return nil
	}
	br := tx.SendBatch(ctx, pgBatch)
	for i := 0; i < pgBatch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return err
		}
	}
	return br.Close()
}

const bulkUpsertContainerChaptersSQL = `
	INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
	SELECT aid, 'chapter', sms, ems, ttl, 'container'
	FROM unnest($1::bigint[], $2::bigint[], $3::bigint[], $4::text[]) AS u(aid, sms, ems, ttl)
	ON CONFLICT (asset_id, kind, start_ms) DO UPDATE SET
		end_ms = EXCLUDED.end_ms,
		title  = EXCLUDED.title,
		source = EXCLUDED.source`

func queueBulkContainerChapters(pgBatch *pgx.Batch, chapCols bulkChapterColumns) {
	for start := 0; start < len(chapCols.assetIDs); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(chapCols.assetIDs))
		pgBatch.Queue(bulkUpsertContainerChaptersSQL,
			chapCols.assetIDs[start:end], chapCols.startMS[start:end], chapCols.endMS[start:end], chapCols.titles[start:end],
		)
	}
}

const advisoryLockContainerCountsSQL = `
	WITH ordered AS MATERIALIZED (
		SELECT cid
		FROM unnest($1::bigint[]) AS cid
		ORDER BY cid ASC
	)
	SELECT pg_advisory_xact_lock(
		hashtextextended('goby_container_counts:' || cid::text, 0)
	)
	FROM ordered`

const advisoryLockLibraryContainerCountsSQL = `
	WITH ordered AS MATERIALIZED (
		SELECT id AS cid
		FROM catalog_items
		WHERE library_id = $1
		  AND deleted_at IS NULL
		  AND kind IN ('series', 'season', 'artist', 'album')
		ORDER BY id ASC
	)
	SELECT pg_advisory_xact_lock(
		hashtextextended('goby_container_counts:' || cid::text, 0)
	)
	FROM ordered`

const refreshContainerCountsBodySQL = `
	edges AS (
		SELECT co.parent_id AS container_id, co.scheme, co.item_id, COALESCE(ci.parental_rating, 0) AS parental_rating
		FROM catalog_orderings co
		JOIN target_ids t ON t.cid = co.parent_id
		JOIN catalog_items ci ON ci.id = co.item_id
		WHERE ci.deleted_at IS NULL
		  AND ci.kind IN ('movie', 'episode', 'track', 'other')
		UNION ALL
		SELECT co.series_id AS container_id, co.scheme, co.item_id, COALESCE(ci.parental_rating, 0) AS parental_rating
		FROM catalog_orderings co
		JOIN target_ids t ON t.cid = co.series_id
		JOIN catalog_items ci ON ci.id = co.item_id
		WHERE co.series_id IS DISTINCT FROM co.parent_id
		  AND ci.deleted_at IS NULL
		  AND ci.kind IN ('movie', 'episode', 'track', 'other')
	),
	agg AS (
		SELECT
			e.container_id,
			e.scheme,
			COUNT(*)::integer AS total_count,
			COALESCE(MAX(e.parental_rating), 0)::smallint AS max_parental_rating
		FROM edges e
		GROUP BY e.container_id, e.scheme
		ORDER BY e.container_id ASC, e.scheme ASC
	),
	prune_empty AS (
		DELETE FROM container_item_counts cic
		WHERE cic.container_id IN (SELECT cid FROM target_ids)
		  AND NOT EXISTS (
			  SELECT 1
			  FROM agg a
			  WHERE a.container_id = cic.container_id
			    AND a.scheme = cic.scheme
		  )
	)
	INSERT INTO container_item_counts (container_id, scheme, total_count, max_parental_rating, updated_at)
	SELECT container_id, scheme, total_count, max_parental_rating, now()
	FROM agg
	ON CONFLICT (container_id, scheme) DO UPDATE SET
		total_count         = EXCLUDED.total_count,
		max_parental_rating = EXCLUDED.max_parental_rating,
		updated_at          = now()
	WHERE container_item_counts.total_count IS DISTINCT FROM EXCLUDED.total_count
	   OR container_item_counts.max_parental_rating IS DISTINCT FROM EXCLUDED.max_parental_rating`

const refreshContainerCountsSQL = `
	WITH target_ids AS MATERIALIZED (
		SELECT cid FROM unnest($1::bigint[]) AS cid
	),` + refreshContainerCountsBodySQL

const refreshLibraryContainerCountsSQL = `
	WITH target_ids AS MATERIALIZED (
		SELECT id AS cid
		FROM catalog_items
		WHERE library_id = $1
		  AND deleted_at IS NULL
		  AND kind IN ('series', 'season', 'artist', 'album')
	),` + refreshContainerCountsBodySQL

// queueRefreshContainerItemCounts appends advisory locking (in strict ascending
// container_id order) and container_item_counts recomputation to pgBatch.
func queueRefreshContainerItemCounts(pgBatch *pgx.Batch, rawContainerIDs []int64) {
	ids := dedupSortedPositiveIDs(rawContainerIDs)
	if len(ids) == 0 {
		return
	}
	// Serialize concurrent READ COMMITTED scan batches touching the same containers
	// in strict ascending container_id lock order to prevent lost updates and deadlocks.
	pgBatch.Queue(advisoryLockContainerCountsSQL, ids)
	pgBatch.Queue(refreshContainerCountsSQL, ids)
}
