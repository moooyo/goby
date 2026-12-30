package ingest

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/platform/pg"
)

// maxBulkUnnestRows bounds per-statement UNNEST array sizes so even unusually
// large direct UpsertBatch calls stay bounded in parameter count and memory
// while normal Scanner batches (default 512 assets) flush in one RTT per stage.
const maxBulkUnnestRows = 4096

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
				SELECT a.id, a.rel_path, a.source_key
				FROM media_assets a
				WHERE a.library_id = $1
				  AND a.rel_path = ANY($2::text[])
				ORDER BY a.id ASC
				FOR UPDATE
			)
			SELECT
				a.id,
				a.rel_path,
				COALESCE(ps0.version_id, 0),
				COALESCE(ps0.part_index, 0),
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
			LEFT JOIN LATERAL (
				SELECT ps.version_id, ps.part_index
				FROM playable_segments ps
				WHERE ps.asset_id = a.id
				ORDER BY ps.version_id ASC, ps.part_index ASC
				LIMIT 1
			) ps0 ON TRUE
			LEFT JOIN media_versions v ON v.id = ps0.version_id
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

// selectBindingLookupPaths returns the relative paths in assets that require an
// in-transaction FOR UPDATE lock/lookup in media_assets before Stage 1 touches
// catalog_items, preserving global media_assets -> catalog_items lock order
// (including for multi-episode assets) and preserving manual split/merge bindings.
//
// Only when libraryEmpty is true (verified via EXISTS (SELECT 1 FROM media_assets
// WHERE library_id = $1) without status or fingerprint exclusions) can the lookup
// be skipped safely. Non-empty libraries always lock and query PG inside Stage 0
// so concurrent SplitVersion/MergeItems/UpdateAssetProbeFacts transactions cannot
// deadlock or be clobbered.
func selectBindingLookupPaths(assets []ScannedAsset, libraryEmpty bool) []string {
	if libraryEmpty || len(assets) == 0 {
		return nil
	}
	relPaths := make([]string, 0, len(assets))
	for i := range assets {
		relPaths = append(relPaths, assets[i].RelPath)
	}
	return relPaths
}

// partitionPreservedAssetsTx inspects existing media_assets at rel_path and splits
// assets into normal graph-driven assets vs assets whose manual split/merge bindings
// must be preserved in-place.
func (r *PGRepository) partitionPreservedAssetsTx(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	assets []ScannedAsset,
	libraryEmpty bool,
) (map[string]existingAssetBinding, []ScannedAsset, []preservedAssetWork, error) {
	queryPaths := selectBindingLookupPaths(assets, libraryEmpty)
	if len(queryPaths) == 0 {
		return nil, assets, nil, nil
	}

	existingBindings, err := r.loadExistingAssetBindingsTx(ctx, tx, libraryID, queryPaths)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(existingBindings) == 0 {
		return nil, assets, nil, nil
	}

	var mergeCandidateKeys []string
	for i := range assets {
		a := &assets[i]
		if MultiEpisodeSpan(a.Parsed) > 1 {
			continue
		}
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
		return nil, nil, nil, err
	}

	normalAssets := make([]ScannedAsset, 0, len(assets))
	var preservedAssets []preservedAssetWork
	var preservedByPath map[string]preservedAssetWork
	for i := range assets {
		a := assets[i]
		if MultiEpisodeSpan(a.Parsed) <= 1 {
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
	return existingBindings, normalAssets, preservedAssets, nil
}

// upsertAssetsBulkTx flushes a batch of scanned assets in bounded set-based SQL
// stages within tx, preserving safe manual split/merge version bindings,
// cleaning up stale playable_segments on rebind, maintaining strict deterministic
// lock ordering across all tables, and returning one UpsertedRecord per logical entry.
func markDeferredMetadataScrape(items []bulkCatalogItem, assets []ScannedAsset) {
	if len(items) == 0 {
		return
	}
	var hasSidecar map[string]struct{}
	markLocal := func(key string) {
		if key == "" {
			return
		}
		if hasSidecar == nil {
			hasSidecar = make(map[string]struct{}, len(assets))
		}
		hasSidecar[key] = struct{}{}
	}
	for i := range assets {
		a := &assets[i]
		if a.SeriesHasLocalSidecar {
			markLocal(a.Parsed.SeriesCanonicalKey)
		}
		if a.SeasonHasLocalSidecar {
			markLocal(a.Parsed.SeasonCanonicalKey)
		}
		if len(a.SidecarMetadata) == 0 && len(a.SidecarPosters) == 0 && len(a.SidecarBackdrops) == 0 {
			continue
		}
		if span := MultiEpisodeSpan(a.Parsed); span > 1 {
			for j := 0; j < span; j++ {
				epParsed := ExpandMultiEpisodeParsed(a.Parsed, a.Parsed.EpisodeNumber+j)
				markLocal(epParsed.CanonicalKey)
			}
		} else {
			markLocal(a.Parsed.CanonicalKey)
		}
	}
	for i := range items {
		switch normalizeCatalogKind(items[i].Kind) {
		case ItemKindMovie, ItemKindSeries, ItemKindSeason, ItemKindEpisode:
			if _, local := hasSidecar[items[i].CanonicalKey]; !local {
				items[i].MetadataScrapePending = true
			}
		}
	}
}

func (r *PGRepository) upsertAssetsBulkTx(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	assets []ScannedAsset,
	libraryEmpty bool,
	deferMetadataScrape bool,
	touchSearchInBatch bool,
	extraUnstampedItemIDs *[]int64,
) ([]UpsertedRecord, error) {
	if len(assets) == 0 {
		return nil, nil
	}

	// Stage 0: Inspect existing media_assets at rel_path so safe manual split/merge
	// bindings are preserved in-place instead of being undone by path parsing.
	existingBindings, normalAssets, preservedAssets, err := r.partitionPreservedAssetsTx(ctx, tx, libraryID, assets, libraryEmpty)
	if err != nil {
		return nil, err
	}

	graph := buildIngestBatchGraph(normalAssets)
	if deferMetadataScrape {
		markDeferredMetadataScrape(graph.items, normalAssets)
	}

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
				Asset:                 pw.Asset,
				PreservedItemID:       pw.Binding.ItemID,
				PreservedCanonicalKey: pw.Binding.ItemCanonicalKey,
				PreservedVersionID:    pw.Binding.VersionID,
				PreservedPartIndex:    max(pw.Binding.PartIndex, 0),
				PreservedSourceKey:    srcKey,
			})
		}
		slices.SortFunc(allPhysicalAssets, func(a, b bulkPhysicalAsset) int {
			return strings.Compare(a.Asset.RelPath, b.Asset.RelPath)
		})
	}

	assetIDByPath, revByPath, err := r.bulkUpsertMediaAssets(
		ctx, tx, libraryID, allPhysicalAssets, itemIDByKey, versionIDByKey,
	)
	if err != nil {
		return nil, err
	}

	// Stage 4: Clean up stale playable_segments on rebind, bulk COPY-upsert
	// playable_segments, then refresh materialized summaries and search_updated_at
	// in one final batch. Streams and container chapters were already written inline
	// on media_assets during Stage 3.
	preDeleteBatch := &pgx.Batch{}

	// Clean up stale playable_segments in one UNNEST DELETE when existing assets
	// were rebound to a different version or part (e.g. a different work replaced the path).
	var affectedVersionIDs []int64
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
				affectedVersionIDs = append(affectedVersionIDs, ex.VersionID)
				if ex.ItemID > 0 {
					unstampedIDs = append(unstampedIDs, ex.ItemID)
				}
			}
		}
		if len(staleAssetIDs) > 0 {
			preDeleteBatch.Queue(`
				DELETE FROM playable_segments ps
				USING unnest($1::bigint[], $2::bigint[]) AS u(aid, vid)
				WHERE ps.asset_id = u.aid AND ps.version_id = u.vid`,
				staleAssetIDs, staleVersionIDs,
			)
		}
	}
	if err := execPGXBatchTx(ctx, tx, preDeleteBatch); err != nil {
		return nil, err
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
	postBatch := &pgx.Batch{}
	queuePlayableSegmentRows(postBatch, segments)
	for _, seg := range segments {
		affectedVersionIDs = append(affectedVersionIDs, seg.VersionID)
	}
	pg.QueueRefreshVersionSummaries(postBatch, affectedVersionIDs)

	if len(orderings) > 0 {
		affectedContainers := make([]int64, 0, len(orderings)*2)
		for _, o := range orderings {
			if o.ParentID != nil && *o.ParentID > 0 {
				affectedContainers = append(affectedContainers, *o.ParentID)
			}
			if o.SeriesID != nil && *o.SeriesID > 0 {
				affectedContainers = append(affectedContainers, *o.SeriesID)
			}
		}
		pg.QueueRefreshContainerCounts(postBatch, affectedContainers)
	}

	// Collect UpsertedRecords and pipeline search_updated_at.
	records := make([]UpsertedRecord, 0, len(graph.entries)+len(preservedAssets))
	for _, e := range graph.entries {
		itemID := itemIDByKey[e.ItemKey]
		var seriesID, seasonID int64
		if e.SeriesKey != "" {
			seriesID = itemIDByKey[e.SeriesKey]
		}
		if e.SeasonKey != "" {
			seasonID = itemIDByKey[e.SeasonKey]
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

	if len(unstampedIDs) > 0 {
		if touchSearchInBatch {
			queueBulkTouchSearchUpdatedAt(postBatch, dedupSortedPositiveIDs(unstampedIDs))
		} else if extraUnstampedItemIDs != nil {
			*extraUnstampedItemIDs = append(*extraUnstampedItemIDs, unstampedIDs...)
		}
	}

	if err := execPGXBatchTx(ctx, tx, postBatch); err != nil {
		return nil, err
	}
	return records, nil
}

const bulkUpsertCatalogItemsSQL = `
	WITH input AS MATERIALIZED (
		SELECT k, ck, t, st, NULLIF(ry, 0) AS ry, msp
		FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::smallint[], $7::boolean[]) AS u(k, ck, t, st, ry, msp)
	),
	upserted AS (
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year, metadata_scrape_pending)
		SELECT $1, k, ck, t, st, ry, msp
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
		scrapePending := make([]bool, n)
		for i, it := range chunk {
			title := it.Title
			if title == "" {
				title = it.CanonicalKey
			}
			sortTitle := strings.TrimSpace(it.SortTitle)
			if sortTitle == "" {
				sortTitle = strings.TrimSpace(makeSortTitle(title))
			}
			kinds[i] = normalizeCatalogKind(it.Kind)
			canonicalKeys[i] = it.CanonicalKey
			titles[i] = title
			sortTitles[i] = sortTitle
			if it.ReleaseYear > 0 {
				years[i] = it.ReleaseYear
			}
			scrapePending[i] = it.MetadataScrapePending
		}

		rows, err := tx.Query(ctx, bulkUpsertCatalogItemsSQL,
			libraryID, kinds, canonicalKeys, titles, sortTitles, years, scrapePending,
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
			found, err := r.loadActiveItemsByCanonicalKeysTx(ctx, tx, libraryID, missingKeys)
			if err != nil {
				return nil, nil, nil, err
			}
			for ck, id := range found {
				idByKey[ck] = id
				insertedByKey[ck] = false
				if id > 0 {
					unstampedIDs = append(unstampedIDs, id)
				}
			}
		}
	}

	return idByKey, insertedByKey, unstampedIDs, nil
}

func queueBulkItemExternalIDs(pgBatch *pgx.Batch, extByItem map[int64]map[string]string) {
	if len(extByItem) == 0 {
		return
	}

	itemIDs := make([]int64, 0, len(extByItem))
	for iid, m := range extByItem {
		if iid > 0 && len(m) > 0 {
			itemIDs = append(itemIDs, iid)
		}
	}
	if len(itemIDs) == 0 {
		return
	}
	slices.Sort(itemIDs)

	var (
		pairItemIDs = make([]int64, 0, len(itemIDs))
		providers   = make([]string, 0, len(itemIDs))
		extIDs      = make([]string, 0, len(itemIDs))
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
	}
	if len(pairItemIDs) == 0 {
		return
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
	itemID  int64
	label   string
	isFirst bool
}

// bulkLockMediaVersionDefaultsSQL serializes default-version promotion per
// item_id in ascending item_id order before bulkUpsertMediaVersionsSQL runs,
// so concurrent bulk ingests never race on media_versions_item_default_uidx
// (SQLSTATE 23505) while warm scans with existing defaults acquire zero locks.
const bulkLockMediaVersionDefaultsSQL = `
	WITH need_lock AS MATERIALIZED (
		SELECT DISTINCT u.iid
		FROM unnest($1::bigint[]) AS u(iid)
		WHERE NOT EXISTS (
			SELECT 1 FROM media_versions mv
			WHERE mv.item_id = u.iid AND mv.is_default
		)
		ORDER BY u.iid ASC
	)
	SELECT pg_advisory_xact_lock(hashtextextended('goby_mv_def:' || iid::text, 0))
	FROM need_lock`

const bulkUpsertMediaVersionsSQL = `
	WITH input AS MATERIALIZED (
		SELECT iid, lbl, is_first
		FROM unnest($1::bigint[], $2::text[], $3::boolean[]) AS u(iid, lbl, is_first)
	),
	existing_ver AS MATERIALIZED (
		SELECT mv.item_id, mv.label, mv.id, mv.is_default
		FROM media_versions mv
		WHERE mv.item_id = ANY(ARRAY(SELECT DISTINCT iid FROM input))
	),
	inserted AS (
		INSERT INTO media_versions (item_id, label, is_default)
		SELECT
			i.iid,
			i.lbl,
			(i.is_first AND NOT EXISTS (SELECT 1 FROM existing_ver e WHERE e.item_id = i.iid AND e.is_default))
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
	JOIN existing_ver e ON e.item_id = i.iid AND e.label = i.lbl
	WHERE NOT EXISTS (
		SELECT 1 FROM inserted ins WHERE ins.item_id = i.iid AND ins.label = i.lbl
	)`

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
	_ map[string]bool,
) (map[versionCacheKey]int64, error) {
	pgBatch := &pgx.Batch{}
	queueBulkItemExternalIDs(pgBatch, extByItem)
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
			itemID: iid,
			label:  e.VersionLabel,
		})
	}
	slices.SortFunc(uniqueVers, func(a, b bulkVersionInput) int {
		return cmp.Or(cmp.Compare(a.itemID, b.itemID), strings.Compare(a.label, b.label))
	})
	distinctItemIDs := make([]int64, 0, len(uniqueVers))
	for i := range uniqueVers {
		if i == 0 || uniqueVers[i].itemID != uniqueVers[i-1].itemID {
			uniqueVers[i].isFirst = true
			distinctItemIDs = append(distinctItemIDs, uniqueVers[i].itemID)
		}
	}

	for start := 0; start < len(distinctItemIDs); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(distinctItemIDs))
		pgBatch.Queue(bulkLockMediaVersionDefaultsSQL, distinctItemIDs[start:end])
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
		for i, v := range chunk {
			itemIDs[i] = v.itemID
			labels[i] = v.label
			isFirsts[i] = v.isFirst
		}
		pgBatch.Queue(bulkUpsertMediaVersionsSQL, itemIDs, labels, isFirsts).Query(readVersions)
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

func bulkStreamRowsToJSON(rows []bulkMediaStreamRow) []pg.AssetStreamJSON {
	if len(rows) == 0 {
		return nil
	}
	out := make([]pg.AssetStreamJSON, len(rows))
	for i := range rows {
		r := &rows[i]
		out[i] = pg.AssetStreamJSON{
			StreamIndex:   int32(r.StreamIndex),
			Kind:          r.Kind,
			Codec:         r.Codec,
			Profile:       r.Profile,
			CodecLevel:    int32(r.CodecLevel),
			BitDepth:      r.BitDepth,
			Chroma:        r.Chroma,
			Width:         int32(r.Width),
			Height:        int32(r.Height),
			BitrateBPS:    r.BitrateBPS,
			FrameRate:     r.FrameRate,
			IsInterlaced:  r.IsInterlaced,
			ColorSpace:    r.ColorSpace,
			ColorTransfer: r.ColorTransfer,
			DVProfile:     r.DVProfile,
			DVBLCompatID:  r.DVBLCompatID,
			Channels:      r.Channels,
			ChannelLayout: r.ChannelLayout,
			SampleRate:    int32(r.SampleRate),
			Language:      r.Language,
			Title:         r.Title,
			IsDefault:     r.IsDefault,
			IsForced:      r.IsForced,
			IsExternal:    r.IsExternal,
			FromSidecar:   r.FromSidecar,
			BlobKey:       r.BlobKey,
			SidecarStamp:  r.SidecarStamp,
		}
	}
	return out
}

func encodeScannedAssetStreams(a *ScannedAsset) (string, error) {
	if len(a.Facts.Streams) == 0 && (len(a.SidecarSubtitles) == 0 || a.SkipSubLocalIngest) {
		return "[]", nil
	}
	rows := appendAssetStreamRows(nil, 0, a)
	return pg.EncodeAssetStreams(bulkStreamRowsToJSON(rows))
}

func encodeScannedAssetChapters(a *ScannedAsset) (string, error) {
	if len(a.Facts.Chapters) == 0 {
		return "[]", nil
	}
	return pg.EncodeAssetMarkers(buildPromotedContainerChapterMarkers(a.Facts.Chapters))
}

const bulkUpsertMediaAssetsSQL = `
	INSERT INTO media_assets (
		library_id, rel_path, file_size, mtime_ns, etag,
		fingerprint, source_key, container, duration_ms, bitrate_bps, media_revision,
		status, probe_source, sidecar_digest, streams, markers, local_ingest_hints, updated_at
	)
	SELECT $1, rp, fs, mt, et, fp, sk, c, dur, br, rev, 'active', ps, sd, st::jsonb, mk::jsonb, lih::jsonb, now()
	FROM unnest(
		$2::text[], $3::bigint[], $4::bigint[], $5::text[],
		$6::text[], $7::text[], $8::text[], $9::bigint[], $10::bigint[], $11::integer[],
		$12::text[], $13::text[], $14::text[], $15::text[], $16::text[]
	) AS u(rp, fs, mt, et, fp, sk, c, dur, br, rev, ps, sd, st, mk, lih)
	ON CONFLICT (library_id, rel_path) DO UPDATE SET
		file_size      = EXCLUDED.file_size,
		mtime_ns       = EXCLUDED.mtime_ns,
		etag           = EXCLUDED.etag,
		fingerprint    = EXCLUDED.fingerprint,
		source_key     = EXCLUDED.source_key,
		container      = EXCLUDED.container,
		duration_ms    = EXCLUDED.duration_ms,
		bitrate_bps    = EXCLUDED.bitrate_bps,
		media_revision             = GREATEST(media_assets.media_revision + 1, EXCLUDED.media_revision),
		local_ingest_attempts      = 0,
		local_ingest_next_retry_at = NULL,
		local_ingest_hints         = EXCLUDED.local_ingest_hints,
		status                     = 'active',
		probe_source   = EXCLUDED.probe_source,
		sidecar_digest = EXCLUDED.sidecar_digest,
		streams        = CASE
			WHEN media_assets.source_key = EXCLUDED.source_key THEN EXCLUDED.streams || COALESCE((
				SELECT jsonb_agg(s.track || jsonb_build_object('stream_index', fresh.max_index + s.ordinality) ORDER BY s.ordinality)
				FROM jsonb_array_elements(media_assets.streams) WITH ORDINALITY AS s(track, ordinality)
				CROSS JOIN (
					SELECT COALESCE(MAX((t.track->>'stream_index')::integer), -1) AS max_index
					FROM jsonb_array_elements(EXCLUDED.streams) AS t(track)
				) fresh
				WHERE s.track->>'is_external' = 'true'
				  AND (
					s.track->>'from_sidecar' IS DISTINCT FROM 'true'
					OR (
						media_assets.local_ingest_revision >= media_assets.media_revision
						AND split_part(media_assets.sidecar_digest, '|', 2) = split_part(EXCLUDED.sidecar_digest, '|', 2)
						AND split_part(EXCLUDED.sidecar_digest, '|', 2) NOT IN ('', 's:')
						AND NOT EXISTS (
							SELECT 1
							FROM jsonb_array_elements(EXCLUDED.streams) AS ex(track)
							WHERE ex.track->>'from_sidecar' = 'true'
						)
					)
				  )
			), '[]'::jsonb)
			ELSE EXCLUDED.streams
		END,
		markers        = CASE
			WHEN media_assets.markers = '[]'::jsonb THEN EXCLUDED.markers
			WHEN EXCLUDED.markers = '[]'::jsonb THEN COALESCE(
				(SELECT jsonb_agg(old_t.m) FROM jsonb_array_elements(media_assets.markers) AS old_t(m)
				 WHERE COALESCE(old_t.m->>'source', 'auto') <> 'container'),
				'[]'::jsonb
			)
			ELSE COALESCE(
				(SELECT jsonb_agg(merged.m ORDER BY (merged.m->>'start_ms')::bigint ASC, merged.m->>'kind' ASC)
				 FROM (
					SELECT old_t.m AS m FROM jsonb_array_elements(media_assets.markers) AS old_t(m)
					WHERE COALESCE(old_t.m->>'source', 'auto') <> 'container'
					  AND NOT (
						COALESCE(old_t.m->>'source', 'auto') <> 'manual'
						AND EXISTS (
							SELECT 1 FROM jsonb_array_elements(EXCLUDED.markers) AS new_t(nm)
							WHERE new_t.nm->>'kind' = old_t.m->>'kind'
							  AND (new_t.nm->>'start_ms')::bigint = (old_t.m->>'start_ms')::bigint
						)
					  )
					UNION ALL
					SELECT new_t.nm AS m FROM jsonb_array_elements(EXCLUDED.markers) AS new_t(nm)
					WHERE NOT EXISTS (
						SELECT 1 FROM jsonb_array_elements(media_assets.markers) AS old_t(om)
						WHERE old_t.om->>'kind' = new_t.nm->>'kind'
						  AND (old_t.om->>'start_ms')::bigint = (new_t.nm->>'start_ms')::bigint
						  AND COALESCE(old_t.om->>'source', 'auto') = 'manual'
					)
				 ) AS merged),
				'[]'::jsonb
			)
		END,
		updated_at     = now()
	RETURNING rel_path, id, media_revision`

func (r *PGRepository) bulkUpsertMediaAssets(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	physicalAssets []bulkPhysicalAsset,
	itemIDByKey map[string]int64,
	versionIDByKey map[versionCacheKey]int64,
) (map[string]int64, map[string]int32, error) {
	assetIDByPath := make(map[string]int64, len(physicalAssets))
	revByPath := make(map[string]int32, len(physicalAssets))
	seenSidecarKey := make(map[string]struct{})

	for start := 0; start < len(physicalAssets); start += maxBulkUnnestRows {
		chunk := physicalAssets[start:min(start+maxBulkUnnestRows, len(physicalAssets))]
		n := len(chunk)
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
		probeSrcs := make([]string, n)
		sidecarDigests := make([]string, n)
		streamsJSON := make([]string, n)
		markersJSON := make([]string, n)
		localHintsJSON := make([]*string, n)

		for i := range chunk {
			pa := &chunk[i]
			a := &pa.Asset
			if pa.PreservedVersionID > 0 {
				sourceKeys[i] = pa.PreservedSourceKey
			} else {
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
			revs[i] = max(a.MediaRevision, int32(1))
			probeSrcs[i] = normalizeProbeSource(a.Facts.ProbeSource)
			sidecarDigests[i] = a.SidecarDigest
			stEnc, err := encodeScannedAssetStreams(a)
			if err != nil {
				return nil, nil, err
			}
			streamsJSON[i] = stEnc
			mkEnc, err := encodeScannedAssetChapters(a)
			if err != nil {
				return nil, nil, err
			}
			markersJSON[i] = mkEnc
			if hints := buildAssetLocalIngestHints(libraryID, pa, itemIDByKey, seenSidecarKey); !hints.IsEmpty() {
				rawHints, err := json.Marshal(hints)
				if err != nil {
					return nil, nil, err
				}
				s := string(rawHints)
				localHintsJSON[i] = &s
			}
		}

		aRows, err := tx.Query(ctx, bulkUpsertMediaAssetsSQL,
			libraryID, relPaths, fileSizes, mtimes, etags,
			fps, sourceKeys, containers, durations, bitrates, revs,
			probeSrcs, sidecarDigests, streamsJSON, markersJSON, localHintsJSON,
		)
		if err != nil {
			return nil, nil, err
		}
		for aRows.Next() {
			var rp string
			var aid int64
			var rev int32
			if err := aRows.Scan(&rp, &aid, &rev); err != nil {
				aRows.Close()
				return nil, nil, err
			}
			assetIDByPath[rp] = aid
			revByPath[rp] = rev
		}
		aRows.Close()
		if err := aRows.Err(); err != nil {
			return nil, nil, err
		}
	}

	return assetIDByPath, revByPath, nil
}

const bulkUpsertPlayableSegmentsSQL = `
		INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms)
		SELECT u.version_id, u.part_index, u.asset_id, u.start_ms, u.end_ms
		FROM unnest($1::bigint[], $2::integer[], $3::bigint[], $4::bigint[], $5::bigint[])
		    AS u(version_id, part_index, asset_id, start_ms, end_ms)
		ORDER BY u.version_id ASC, u.part_index ASC
		ON CONFLICT (version_id, part_index) DO UPDATE SET
			asset_id = EXCLUDED.asset_id,
			start_ms = EXCLUDED.start_ms,
			end_ms   = EXCLUDED.end_ms
		WHERE playable_segments.asset_id IS DISTINCT FROM EXCLUDED.asset_id
		   OR playable_segments.start_ms IS DISTINCT FROM EXCLUDED.start_ms
		   OR playable_segments.end_ms   IS DISTINCT FROM EXCLUDED.end_ms`

func queuePlayableSegmentRows(pgBatch *pgx.Batch, segments []bulkPlayableSegment) {
	for start := 0; start < len(segments); start += maxBulkUnnestRows {
		chunk := segments[start:min(start+maxBulkUnnestRows, len(segments))]
		n := len(chunk)
		versionIDs := make([]int64, n)
		partIndices := make([]int32, n)
		assetIDs := make([]int64, n)
		startMS := make([]int64, n)
		endMS := make([]int64, n)
		for i, s := range chunk {
			versionIDs[i] = s.VersionID
			partIndices[i] = int32(s.PartIndex)
			assetIDs[i] = s.AssetID
			startMS[i] = s.StartMS
			endMS[i] = s.EndMS
		}
		pgBatch.Queue(bulkUpsertPlayableSegmentsSQL, versionIDs, partIndices, assetIDs, startMS, endMS)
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

func queueBulkIDSlice(pgBatch *pgx.Batch, sql string, ids []int64) {
	for start := 0; start < len(ids); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(ids))
		pgBatch.Queue(sql, ids[start:end])
	}
}

func queueBulkTouchSearchUpdatedAt(pgBatch *pgx.Batch, itemIDs []int64) {
	queueBulkIDSlice(pgBatch, `
		UPDATE catalog_items
		SET search_updated_at = now()
		WHERE id = ANY($1::bigint[])`,
		itemIDs,
	)
}

const bulkUpdateSidecarDigestsSQL = `
	UPDATE media_assets AS a
	SET sidecar_digest = u.digest,
	    updated_at     = now()
	FROM unnest($2::bigint[], $3::text[]) AS u(asset_id, digest)
	WHERE a.id = u.asset_id AND a.library_id = $1`

func queueBulkSidecarDigests(pgBatch *pgx.Batch, libraryID int64, assetIDs []int64, digests []string) {
	for start := 0; start < len(assetIDs); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(assetIDs))
		pgBatch.Queue(bulkUpdateSidecarDigestsSQL, libraryID, assetIDs[start:end], digests[start:end])
	}
}
