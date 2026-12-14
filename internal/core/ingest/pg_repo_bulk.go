package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
)

// maxBulkUnnestRows bounds per-statement UNNEST array sizes so even unusually
// large direct UpsertBatch calls stay bounded in parameter count and memory
// while normal Scanner batches (default 512 assets) flush in one RTT per table.
const maxBulkUnnestRows = 4096

type catalogItemLevel uint8

const (
	catalogLevelRoot catalogItemLevel = 0 // series, album
	catalogLevelSub  catalogItemLevel = 1 // season
	catalogLevelLeaf catalogItemLevel = 2 // movie, episode, track, other
)

type bulkCatalogItem struct {
	Level        catalogItemLevel
	Kind         string
	CanonicalKey string
	Title        string
	SortTitle    string
	ReleaseYear  int16
}

type bulkOrderingSpec struct {
	ItemKey   string
	Scheme    string
	ParentKey string
	SeriesKey string
	GroupNum  int
	ItemNum   int
}

type orderingSpecKey struct {
	itemKey string
	scheme  string
}

type bulkCatalogOrdering struct {
	ItemID   int64
	Scheme   string
	ParentID *int64
	SeriesID *int64
	GroupNum int
	ItemNum  int
}

type bulkPlayableSegment struct {
	VersionID int64
	PartIndex int
	AssetID   int64
	StartMS   int64
	EndMS     int64
}

type bulkLogicalEntry struct {
	RelPath        string
	ItemKey        string
	SeriesKey      string
	SeasonKey      string
	VersionLabel   string
	PartIndex      int
	SegmentStartMS int64
	SegmentEndMS   int64
	EpisodeNumber  int
}

type bulkPhysicalAsset struct {
	Asset               ScannedAsset
	PrimaryItemKey      string
	PrimaryVersionLabel string
	PreservedVersionID  int64
	PreservedPartIndex  int
	PreservedSourceKey  string
}

type existingAssetBinding struct {
	AssetID             int64
	RelPath             string
	VersionID           int64
	PartIndex           int
	SourceKey           string
	ItemID              int64
	SeriesID            int64
	SeasonID            int64
	VersionLabel        string
	ItemKind            string
	ItemCanonicalKey    string
	ItemActive          bool
	SegmentVersionCount int
	ItemExternalIDs     map[string]string
}

type preservedAssetWork struct {
	Asset   ScannedAsset
	Binding existingAssetBinding
}

func externalIDsConflict(existing, incoming map[string]string) bool {
	if len(existing) == 0 || len(incoming) == 0 {
		return false
	}
	normExisting := normalizeExternalIDs(existing)
	normIncoming := normalizeExternalIDs(incoming)
	for provider, inID := range normIncoming {
		if exID, ok := normExisting[provider]; ok && exID != "" && exID != inID {
			return true
		}
	}
	return false
}

// shouldPreserveExistingAssetBinding decides whether an existing physical asset's
// manual split or merge version binding should be preserved on rescan/replacement
// without hijacking a different work.
func shouldPreserveExistingAssetBinding(
	asset ScannedAsset,
	ex existingAssetBinding,
	conflictingActiveItemExists bool,
) bool {
	if ex.AssetID <= 0 || ex.VersionID <= 0 || ex.ItemID <= 0 || !ex.ItemActive {
		return false
	}
	if MultiEpisodeSpan(asset.Parsed) > 1 || ex.SegmentVersionCount > 1 {
		return false
	}
	if normalizeCatalogKind(asset.Parsed.Kind) != ex.ItemKind {
		return false
	}
	if externalIDsConflict(ex.ItemExternalIDs, asset.Parsed.ExternalIDs) {
		return false
	}
	parsedKey := asset.Parsed.CanonicalKey
	if ex.SourceKey != "" && ex.SourceKey != parsedKey {
		return false
	}
	if ex.ItemCanonicalKey == parsedKey {
		parsedLabel := asset.Parsed.VersionLabel
		if parsedLabel == "" {
			parsedLabel = DefaultVersionLabel
		}
		return ex.VersionLabel != parsedLabel || ex.PartIndex != max(asset.Parsed.PartIndex, 0)
	}
	if strings.HasPrefix(ex.ItemCanonicalKey, "split:") {
		return true
	}
	return !conflictingActiveItemExists
}

type ingestBatchGraph struct {
	items            []bulkCatalogItem
	orderingSpecs    []bulkOrderingSpec
	externalIDsByKey map[string]map[string]string
	physicalAssets   []bulkPhysicalAsset
	entries          []bulkLogicalEntry
}

// buildIngestBatchGraph constructs the complete, deduplicated, deterministically
// sorted persistence graph for any IngestBatch (flat movies, TV episodes with or
// without seasons, music albums/tracks, multi-episode files, multi-part files,
// multi-version items, external IDs, streams, and chapters).
func buildIngestBatchGraph(assets []ScannedAsset) ingestBatchGraph {
	if len(assets) == 0 {
		return ingestBatchGraph{}
	}

	// Process assets in deterministic canonical order to eliminate cross-transaction
	// row-lock inversion when multiple batches execute concurrently.
	sorted := make([]ScannedAsset, len(assets))
	copy(sorted, assets)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Parsed.CanonicalKey != sorted[j].Parsed.CanonicalKey {
			return sorted[i].Parsed.CanonicalKey < sorted[j].Parsed.CanonicalKey
		}
		return sorted[i].RelPath < sorted[j].RelPath
	})

	itemsByKey := make(map[string]bulkCatalogItem, len(sorted))
	itemHasExplicitTitle := make(map[string]bool, len(sorted))
	orderingSpecsByKey := make(map[orderingSpecKey]bulkOrderingSpec)
	var extByKey map[string]map[string]string
	physByPath := make(map[string]int, len(sorted))
	physList := make([]bulkPhysicalAsset, 0, len(sorted))
	entries := make([]bulkLogicalEntry, 0, len(sorted))

	addItem := func(level catalogItemLevel, kind, key, rawTitle, fallbackTitle, rawSort string, explicitTitle bool, year int16) {
		title := rawTitle
		if title == "" {
			title = fallbackTitle
		}
		if title == "" {
			title = key
		}
		sortTitle := rawSort
		if sortTitle == "" {
			sortTitle = makeSortTitle(title)
		}
		if existing, ok := itemsByKey[key]; ok {
			if !itemHasExplicitTitle[key] && explicitTitle {
				existing.Title = title
				existing.SortTitle = sortTitle
				itemHasExplicitTitle[key] = true
			}
			if existing.ReleaseYear == 0 && year > 0 {
				existing.ReleaseYear = year
			}
			itemsByKey[key] = existing
			return
		}
		itemsByKey[key] = bulkCatalogItem{
			Level:        level,
			Kind:         kind,
			CanonicalKey: key,
			Title:        title,
			SortTitle:    sortTitle,
			ReleaseYear:  year,
		}
		itemHasExplicitTitle[key] = explicitTitle
	}

	addOrdering := func(itemKey, scheme, parentKey, seriesKey string, groupNum, itemNum int) {
		k := orderingSpecKey{itemKey: itemKey, scheme: scheme}
		if _, dup := orderingSpecsByKey[k]; dup {
			return
		}
		orderingSpecsByKey[k] = bulkOrderingSpec{
			ItemKey:   itemKey,
			Scheme:    scheme,
			ParentKey: parentKey,
			SeriesKey: seriesKey,
			GroupNum:  groupNum,
			ItemNum:   itemNum,
		}
	}

	addExternalIDs := func(targetKey string, raw map[string]string) {
		norm := normalizeExternalIDs(raw)
		if len(norm) == 0 {
			return
		}
		if extByKey == nil {
			extByKey = make(map[string]map[string]string)
		}
		cur := extByKey[targetKey]
		if cur == nil {
			extByKey[targetKey] = norm
			return
		}
		for p, id := range norm {
			cur[p] = id
		}
	}

	addHierarchy := func(p ParsedMedia) (seriesKey, seasonKey string) {
		scheme := normalizeOrderingScheme(p.OrderingScheme)
		switch p.Kind {
		case ItemKindEpisode:
			if p.SeriesCanonicalKey != "" {
				addItem(
					catalogLevelRoot, ItemKindSeries, p.SeriesCanonicalKey,
					p.SeriesTitle, p.Title, p.SeriesSortTitle, p.SeriesTitle != "", p.ReleaseYear,
				)
				seriesKey = p.SeriesCanonicalKey
			}
			if p.SeasonCanonicalKey != "" {
				seasonFallback := fmt.Sprintf("Season %d", p.SeasonNumber)
				seasonSort := fmt.Sprintf("Season %04d", p.SeasonNumber)
				addItem(
					catalogLevelSub, ItemKindSeason, p.SeasonCanonicalKey,
					p.SeasonTitle, seasonFallback, seasonSort, p.SeasonTitle != "", 0,
				)
				seasonKey = p.SeasonCanonicalKey
				addOrdering(p.SeasonCanonicalKey, scheme, seriesKey, seriesKey, p.SeasonNumber, p.SeasonNumber)
			}
			addItem(
				catalogLevelLeaf, ItemKindEpisode, p.CanonicalKey,
				p.Title, p.CanonicalKey, p.SortTitle, p.Title != "", p.ReleaseYear,
			)
			epParent := seasonKey
			if epParent == "" {
				epParent = seriesKey
			}
			addOrdering(p.CanonicalKey, scheme, epParent, seriesKey, p.SeasonNumber, p.EpisodeNumber)
			if len(p.ExternalIDs) > 0 {
				targetKey := seriesKey
				if targetKey == "" {
					targetKey = p.CanonicalKey
				}
				addExternalIDs(targetKey, p.ExternalIDs)
			}
			return seriesKey, seasonKey

		case ItemKindTrack:
			if p.AlbumCanonicalKey != "" {
				addItem(
					catalogLevelRoot, ItemKindAlbum, p.AlbumCanonicalKey,
					p.AlbumTitle, p.Title, p.AlbumSortTitle, p.AlbumTitle != "", p.ReleaseYear,
				)
				seriesKey = p.AlbumCanonicalKey
			}
			addItem(
				catalogLevelLeaf, ItemKindTrack, p.CanonicalKey,
				p.Title, p.CanonicalKey, p.SortTitle, p.Title != "", p.ReleaseYear,
			)
			if seriesKey != "" {
				addOrdering(p.CanonicalKey, scheme, seriesKey, seriesKey, p.DiscNumber, p.TrackNumber)
			}
			if len(p.ExternalIDs) > 0 {
				addExternalIDs(p.CanonicalKey, p.ExternalIDs)
			}
			return seriesKey, ""

		default:
			kind := normalizeCatalogKind(p.Kind)
			addItem(
				catalogLevelLeaf, kind, p.CanonicalKey,
				p.Title, p.CanonicalKey, p.SortTitle, p.Title != "", p.ReleaseYear,
			)
			if len(p.ExternalIDs) > 0 {
				addExternalIDs(p.CanonicalKey, p.ExternalIDs)
			}
			return "", ""
		}
	}

	registerPhysicalAsset := func(asset ScannedAsset, primaryItemKey, primaryVersionLabel string) {
		pa := bulkPhysicalAsset{
			Asset:               asset,
			PrimaryItemKey:      primaryItemKey,
			PrimaryVersionLabel: primaryVersionLabel,
		}
		if idx, exists := physByPath[asset.RelPath]; exists {
			physList[idx] = pa
			return
		}
		physByPath[asset.RelPath] = len(physList)
		physList = append(physList, pa)
	}

	for _, asset := range sorted {
		label := asset.Parsed.VersionLabel
		if label == "" {
			label = DefaultVersionLabel
		}

		if span := MultiEpisodeSpan(asset.Parsed); span > 1 {
			slices := ComputeMultiEpisodeSlices(asset.Facts.DurationMS, asset.Facts.Chapters, span)
			for i := 0; i < span; i++ {
				ep := asset.Parsed.EpisodeNumber + i
				epParsed := ExpandMultiEpisodeParsed(asset.Parsed, ep)
				seriesKey, seasonKey := addHierarchy(epParsed)
				if i == 0 {
					registerPhysicalAsset(asset, epParsed.CanonicalKey, label)
				}
				entries = append(entries, bulkLogicalEntry{
					RelPath:        asset.RelPath,
					ItemKey:        epParsed.CanonicalKey,
					SeriesKey:      seriesKey,
					SeasonKey:      seasonKey,
					VersionLabel:   label,
					PartIndex:      0,
					SegmentStartMS: slices[i].StartMS,
					SegmentEndMS:   slices[i].EndMS,
					EpisodeNumber:  ep,
				})
			}
			continue
		}

		seriesKey, seasonKey := addHierarchy(asset.Parsed)
		registerPhysicalAsset(asset, asset.Parsed.CanonicalKey, label)
		entries = append(entries, bulkLogicalEntry{
			RelPath:        asset.RelPath,
			ItemKey:        asset.Parsed.CanonicalKey,
			SeriesKey:      seriesKey,
			SeasonKey:      seasonKey,
			VersionLabel:   label,
			PartIndex:      max(asset.Parsed.PartIndex, 0),
			SegmentStartMS: 0,
			SegmentEndMS:   max(asset.Facts.DurationMS, int64(0)),
			EpisodeNumber:  asset.Parsed.EpisodeNumber,
		})
	}

	items := make([]bulkCatalogItem, 0, len(itemsByKey))
	for _, it := range itemsByKey {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Level != items[j].Level {
			return items[i].Level < items[j].Level
		}
		return items[i].CanonicalKey < items[j].CanonicalKey
	})

	orderingSpecs := make([]bulkOrderingSpec, 0, len(orderingSpecsByKey))
	for _, spec := range orderingSpecsByKey {
		orderingSpecs = append(orderingSpecs, spec)
	}
	sort.Slice(orderingSpecs, func(i, j int) bool {
		if orderingSpecs[i].ItemKey != orderingSpecs[j].ItemKey {
			return orderingSpecs[i].ItemKey < orderingSpecs[j].ItemKey
		}
		return orderingSpecs[i].Scheme < orderingSpecs[j].Scheme
	})

	sort.Slice(physList, func(i, j int) bool {
		return physList[i].Asset.RelPath < physList[j].Asset.RelPath
	})

	return ingestBatchGraph{
		items:            items,
		orderingSpecs:    orderingSpecs,
		externalIDsByKey: extByKey,
		physicalAssets:   physList,
		entries:          entries,
	}
}

// resolveBulkCatalogOrderings maps canonical-key ordering specs to resolved
// database IDs, sorted strictly by (ItemID ASC, Scheme ASC) for deadlock-free
// PK lock ordering.
func resolveBulkCatalogOrderings(
	specs []bulkOrderingSpec,
	itemIDByKey map[string]int64,
) []bulkCatalogOrdering {
	if len(specs) == 0 {
		return nil
	}
	out := make([]bulkCatalogOrdering, 0, len(specs))
	for _, spec := range specs {
		itemID := itemIDByKey[spec.ItemKey]
		if itemID <= 0 {
			continue
		}
		var parentPtr, seriesPtr *int64
		if spec.ParentKey != "" {
			if pid := itemIDByKey[spec.ParentKey]; pid > 0 {
				p := pid
				parentPtr = &p
			}
		}
		if spec.SeriesKey != "" {
			if sid := itemIDByKey[spec.SeriesKey]; sid > 0 {
				s := sid
				seriesPtr = &s
			}
		}
		out = append(out, bulkCatalogOrdering{
			ItemID:   itemID,
			Scheme:   spec.Scheme,
			ParentID: parentPtr,
			SeriesID: seriesPtr,
			GroupNum: spec.GroupNum,
			ItemNum:  spec.ItemNum,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ItemID != out[j].ItemID {
			return out[i].ItemID < out[j].ItemID
		}
		return out[i].Scheme < out[j].Scheme
	})
	return out
}

func resolveBulkExternalIDs(
	extByKey map[string]map[string]string,
	itemIDByKey map[string]int64,
) map[int64]map[string]string {
	if len(extByKey) == 0 {
		return nil
	}
	var out map[int64]map[string]string
	for key, ext := range extByKey {
		if iid := itemIDByKey[key]; iid > 0 {
			out = mergeExternalIDsByItem(out, iid, ext)
		}
	}
	return out
}

// buildBulkPlayableSegments resolves and normalizes deduplicated playable_segments
// rows sorted strictly by (VersionID ASC, PartIndex ASC) for deterministic PK
// lock ordering.
func buildBulkPlayableSegments(
	entries []bulkLogicalEntry,
	itemIDByKey map[string]int64,
	versionIDByKey map[versionCacheKey]int64,
	assetIDByPath map[string]int64,
) []bulkPlayableSegment {
	if len(entries) == 0 {
		return nil
	}
	type segKey struct {
		versionID int64
		partIndex int
	}
	segPos := make(map[segKey]int, len(entries))
	segs := make([]bulkPlayableSegment, 0, len(entries))
	for _, e := range entries {
		iid := itemIDByKey[e.ItemKey]
		vid := versionIDByKey[versionCacheKey{itemID: iid, label: e.VersionLabel}]
		aid := assetIDByPath[e.RelPath]
		if vid <= 0 || aid <= 0 {
			continue
		}
		partIndex := max(e.PartIndex, 0)
		startMS := max(e.SegmentStartMS, int64(0))
		endMS := e.SegmentEndMS
		if endMS < 0 || (endMS > 0 && endMS <= startMS) {
			endMS = 0
		}
		row := bulkPlayableSegment{
			VersionID: vid,
			PartIndex: partIndex,
			AssetID:   aid,
			StartMS:   startMS,
			EndMS:     endMS,
		}
		k := segKey{versionID: vid, partIndex: partIndex}
		if pos, dup := segPos[k]; dup {
			segs[pos] = row
			continue
		}
		segPos[k] = len(segs)
		segs = append(segs, row)
	}
	sort.Slice(segs, func(i, j int) bool {
		if segs[i].VersionID != segs[j].VersionID {
			return segs[i].VersionID < segs[j].VersionID
		}
		return segs[i].PartIndex < segs[j].PartIndex
	})
	return segs
}

func (r *PGRepository) loadExistingAssetBindingsTx(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	relPaths []string,
) (map[string]existingAssetBinding, error) {
	out := make(map[string]existingAssetBinding)
	if len(relPaths) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(relPaths))
	sortedPaths := make([]string, 0, len(relPaths))
	for _, rp := range relPaths {
		if rp == "" {
			continue
		}
		if _, dup := seen[rp]; dup {
			continue
		}
		seen[rp] = struct{}{}
		sortedPaths = append(sortedPaths, rp)
	}
	sort.Strings(sortedPaths)

	for start := 0; start < len(sortedPaths); start += maxBulkUnnestRows {
		chunk := sortedPaths[start:min(start+maxBulkUnnestRows, len(sortedPaths))]
		rows, err := tx.Query(ctx, `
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
			FROM media_assets a
			LEFT JOIN media_versions v ON v.id = a.version_id
			LEFT JOIN catalog_items ci ON ci.id = v.item_id
			LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = 'aired'
			LEFT JOIN catalog_items p ON p.id = co.parent_id
			WHERE a.library_id = $1
			  AND a.rel_path = ANY($2::text[])
			ORDER BY a.id ASC
			FOR UPDATE OF a`,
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
	out := make(map[string]int64)
	if len(canonicalKeys) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(canonicalKeys))
	sortedKeys := make([]string, 0, len(canonicalKeys))
	for _, k := range canonicalKeys {
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)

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

// upsertAssetsBulkTx flushes a batch of scanned assets in bounded bulk UNNEST
// statements within tx, preserving safe manual split/merge version bindings,
// cleaning up stale playable_segments on rebind, maintaining strict deterministic
// lock ordering across all tables, and returning one UpsertedRecord per logical entry.
func (r *PGRepository) upsertAssetsBulkTx(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	assets []ScannedAsset,
	markJobsSynced bool,
	countDeltas map[pg.LibraryCountKey]int,
	affectedItemIDs *[]int64,
) ([]UpsertedRecord, error) {
	if len(assets) == 0 {
		return nil, nil
	}

	// 0. Inspect existing media_assets at rel_path so safe manual split/merge
	//    bindings are preserved in-place instead of being undone by path parsing.
	relPaths := make([]string, len(assets))
	for i, a := range assets {
		relPaths[i] = a.RelPath
	}
	existingBindings, err := r.loadExistingAssetBindingsTx(ctx, tx, libraryID, relPaths)
	if err != nil {
		return nil, err
	}

	var mergeCandidateKeys []string
	for _, a := range assets {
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

	normalAssets := make([]ScannedAsset, 0, len(assets))
	preservedByPath := make(map[string]preservedAssetWork)
	preservedAssets := make([]preservedAssetWork, 0)
	for _, a := range assets {
		if ex, ok := existingBindings[a.RelPath]; ok {
			activeID, hasActive := activeItemByKey[a.Parsed.CanonicalKey]
			conflictingActive := hasActive && activeID != ex.ItemID
			if shouldPreserveExistingAssetBinding(a, ex, conflictingActive) {
				pw := preservedAssetWork{Asset: a, Binding: ex}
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
		sort.Slice(preservedAssets, func(i, j int) bool {
			return preservedAssets[i].Asset.RelPath < preservedAssets[j].Asset.RelPath
		})
	}
	for i := range preservedAssets {
		preservedAssets[i] = preservedByPath[preservedAssets[i].Asset.RelPath]
	}

	graph := buildIngestBatchGraph(normalAssets)

	var (
		itemIDByKey    map[string]int64
		insertedByKey  map[string]bool
		versionIDByKey map[versionCacheKey]int64
	)
	if len(graph.entries) > 0 {
		// 1. Bulk UNNEST upsert all catalog_items across levels (root -> sub -> leaf).
		itemIDByKey, insertedByKey, err = r.bulkUpsertCatalogItems(ctx, tx, libraryID, graph.items, countDeltas, affectedItemIDs)
		if err != nil {
			return nil, err
		}
	}

	// 2. Bulk UNNEST persist Stage-1 external IDs (normal + non-conflicting preserved items).
	extByItem := resolveBulkExternalIDs(graph.externalIDsByKey, itemIDByKey)
	for _, pw := range preservedAssets {
		if affectedItemIDs != nil && pw.Binding.ItemID > 0 {
			*affectedItemIDs = append(*affectedItemIDs, pw.Binding.ItemID)
		}
		if len(pw.Asset.Parsed.ExternalIDs) > 0 {
			extByItem = mergeExternalIDsByItem(extByItem, pw.Binding.ItemID, pw.Asset.Parsed.ExternalIDs)
		}
	}
	if len(extByItem) > 0 {
		if err := r.bulkUpsertItemExternalIDs(ctx, tx, extByItem); err != nil {
			return nil, err
		}
	}

	if len(graph.entries) > 0 {
		// 3. Bulk UNNEST upsert all catalog_orderings (seasons, episodes, tracks).
		if orderings := resolveBulkCatalogOrderings(graph.orderingSpecs, itemIDByKey); len(orderings) > 0 {
			if err := r.bulkUpsertCatalogOrderings(ctx, tx, orderings); err != nil {
				return nil, err
			}
		}

		// 4. Bulk lookup (only for pre-existing leaf items) + UNNEST insert media_versions.
		versionIDByKey, err = r.bulkEnsureMediaVersions(ctx, tx, graph.entries, itemIDByKey, insertedByKey)
		if err != nil {
			return nil, err
		}
	}

	// 5. Bulk UNNEST upsert all physical media_assets (normal + preserved) in deterministic rel_path order.
	allPhysicalAssets := make([]bulkPhysicalAsset, 0, len(graph.physicalAssets)+len(preservedAssets))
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
	sort.Slice(allPhysicalAssets, func(i, j int) bool {
		return allPhysicalAssets[i].Asset.RelPath < allPhysicalAssets[j].Asset.RelPath
	})

	assetIDByPath, revByPath, existingAssetIDs, err := r.bulkUpsertMediaAssets(
		ctx, tx, libraryID, allPhysicalAssets, itemIDByKey, versionIDByKey, markJobsSynced,
	)
	if err != nil {
		return nil, err
	}

	// 6. Pipeline stale segment cleanup, playable_segments, media_streams, and
	//    media_markers writes in one tx.SendBatch, skipping DELETE scans for
	//    freshly inserted assets (xmax = 0).
	pgBatch := &pgx.Batch{}

	// Clean up stale playable_segments if an existing physical asset was rebound
	// to a different version or part (e.g. a different work replaced the path).
	for _, pa := range graph.physicalAssets {
		ex, hadEx := existingBindings[pa.Asset.RelPath]
		if !hadEx || ex.VersionID <= 0 || MultiEpisodeSpan(pa.Asset.Parsed) > 1 {
			continue
		}
		aid := assetIDByPath[pa.Asset.RelPath]
		newIID := itemIDByKey[pa.PrimaryItemKey]
		newVID := versionIDByKey[versionCacheKey{itemID: newIID, label: pa.PrimaryVersionLabel}]
		newPart := max(pa.Asset.Parsed.PartIndex, 0)
		if aid > 0 && newVID > 0 && (newVID != ex.VersionID || newPart != ex.PartIndex) {
			pgBatch.Queue(`
				DELETE FROM playable_segments
				WHERE asset_id = $1 AND version_id = $2`,
				aid, ex.VersionID,
			)
			if affectedItemIDs != nil && ex.ItemID > 0 {
				*affectedItemIDs = append(*affectedItemIDs, ex.ItemID)
			}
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
		sort.Slice(segments, func(i, j int) bool {
			if segments[i].VersionID != segments[j].VersionID {
				return segments[i].VersionID < segments[j].VersionID
			}
			return segments[i].PartIndex < segments[j].PartIndex
		})
	}
	queueBulkPlayableSegments(pgBatch, segments)

	// Build stream and chapter columns in ascending asset_id order.
	orderedPhys := make([]ScannedAsset, len(allPhysicalAssets))
	for i, pa := range allPhysicalAssets {
		orderedPhys[i] = pa.Asset
	}
	sort.Slice(orderedPhys, func(i, j int) bool {
		return assetIDByPath[orderedPhys[i].RelPath] < assetIDByPath[orderedPhys[j].RelPath]
	})

	streamCols, _, _ := buildBulkMediaStreamColumns(orderedPhys, assetIDByPath, revByPath)
	if len(existingAssetIDs) > 0 {
		for start := 0; start < len(existingAssetIDs); start += maxBulkUnnestRows {
			end := min(start+maxBulkUnnestRows, len(existingAssetIDs))
			pgBatch.Queue(`DELETE FROM media_streams WHERE asset_id = ANY($1::bigint[])`, existingAssetIDs[start:end])
		}
	}
	queueBulkMediaStreams(pgBatch, streamCols)

	chapCols := buildBulkChapterColumns(orderedPhys, assetIDByPath)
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

	if err := execPGXBatchTx(ctx, tx, pgBatch); err != nil {
		return nil, err
	}

	// 7. Refresh container_item_counts once for all touched series, seasons, and albums.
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
		if err := r.refreshContainerItemCountsTx(ctx, tx, touchedContainers); err != nil {
			return nil, err
		}
	}

	return records, nil
}

func (r *PGRepository) bulkUpsertCatalogItems(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	items []bulkCatalogItem,
	countDeltas map[pg.LibraryCountKey]int,
	affectedItemIDs *[]int64,
) (map[string]int64, map[string]bool, error) {
	idByKey := make(map[string]int64, len(items))
	insertedByKey := make(map[string]bool, len(items))
	if len(items) == 0 {
		return idByKey, insertedByKey, nil
	}

	for start := 0; start < len(items); start += maxBulkUnnestRows {
		chunk := items[start:min(start+maxBulkUnnestRows, len(items))]
		n := len(chunk)
		kinds := make([]string, n)
		canonicalKeys := make([]string, n)
		titles := make([]string, n)
		sortTitles := make([]string, n)
		years := make([]*int16, n)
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
				y := it.ReleaseYear
				years[i] = &y
			}
		}

		rows, err := tx.Query(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year)
			SELECT $1, k, ck, t, st, ry
			FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::smallint[]) AS u(k, ck, t, st, ry)
			ON CONFLICT (library_id, canonical_key) WHERE deleted_at IS NULL DO UPDATE SET
				title        = COALESCE(NULLIF(catalog_items.title, ''), EXCLUDED.title),
				sort_title   = COALESCE(NULLIF(catalog_items.sort_title, ''), EXCLUDED.sort_title),
				release_year = COALESCE(catalog_items.release_year, EXCLUDED.release_year),
				updated_at   = now()
			RETURNING canonical_key, kind, id, (xmax = 0)`,
			libraryID, kinds, canonicalKeys, titles, sortTitles, years,
		)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var ck, kind string
			var id int64
			var inserted bool
			if err := rows.Scan(&ck, &kind, &id, &inserted); err != nil {
				rows.Close()
				return nil, nil, err
			}
			idByKey[ck] = id
			insertedByKey[ck] = inserted
			if affectedItemIDs != nil && id > 0 {
				*affectedItemIDs = append(*affectedItemIDs, id)
			}
			if inserted && countDeltas != nil {
				countDeltas[pg.LibraryCountKey{LibraryID: libraryID, Kind: kind}]++
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}

	return idByKey, insertedByKey, nil
}

func mergeExternalIDsByItem(dst map[int64]map[string]string, itemID int64, raw map[string]string) map[int64]map[string]string {
	norm := normalizeExternalIDs(raw)
	if itemID <= 0 || len(norm) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[int64]map[string]string)
	}
	cur := dst[itemID]
	if cur == nil {
		dst[itemID] = norm
		return dst
	}
	for p, id := range norm {
		cur[p] = id
	}
	return dst
}

// bulkUpsertItemExternalIDs persists Stage-1 provider IDs for multiple items in
// deterministic (item_id ASC, provider ASC) lock order into both
// catalog_item_external_ids and catalog_metadata.external_ids JSONB (using
// text-cast JSON for pgx SimpleProtocol safety).
func (r *PGRepository) bulkUpsertItemExternalIDs(
	ctx context.Context,
	tx pgx.Tx,
	extByItem map[int64]map[string]string,
) error {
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
	sort.Slice(itemIDs, func(i, j int) bool { return itemIDs[i] < itemIDs[j] })

	var (
		pairItemIDs []int64
		providers   []string
		extIDs      []string
		metaItemIDs = make([]int64, 0, len(itemIDs))
		metaJSONs   = make([]string, 0, len(itemIDs))
	)
	for _, iid := range itemIDs {
		norm := normalizeExternalIDs(extByItem[iid])
		if len(norm) == 0 {
			continue
		}
		keys := make([]string, 0, len(norm))
		for p := range norm {
			keys = append(keys, p)
		}
		sort.Strings(keys)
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
		if _, err := tx.Exec(ctx, `
			INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
			SELECT iid, p, e
			FROM unnest($1::bigint[], $2::text[], $3::text[]) AS u(iid, p, e)
			ON CONFLICT (item_id, provider) DO UPDATE SET
				ext_id = EXCLUDED.ext_id`,
			pairItemIDs[start:end], providers[start:end], extIDs[start:end],
		); err != nil {
			return err
		}
	}

	for start := 0; start < len(metaItemIDs); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(metaItemIDs))
		if _, err := tx.Exec(ctx, `
			INSERT INTO catalog_metadata (item_id, external_ids, updated_at)
			SELECT iid, ext::jsonb, now()
			FROM unnest($1::bigint[], $2::text[]) AS u(iid, ext)
			ON CONFLICT (item_id) DO UPDATE SET
				external_ids = COALESCE(catalog_metadata.external_ids, '{}'::jsonb) || EXCLUDED.external_ids,
				updated_at   = now()`,
			metaItemIDs[start:end], metaJSONs[start:end],
		); err != nil {
			return err
		}
	}
	return nil
}

func (r *PGRepository) bulkUpsertCatalogOrderings(
	ctx context.Context,
	tx pgx.Tx,
	orderings []bulkCatalogOrdering,
) error {
	if len(orderings) == 0 {
		return nil
	}

	for start := 0; start < len(orderings); start += maxBulkUnnestRows {
		chunk := orderings[start:min(start+maxBulkUnnestRows, len(orderings))]
		n := len(chunk)
		itemIDs := make([]int64, n)
		schemes := make([]string, n)
		parentIDs := make([]*int64, n)
		seriesIDs := make([]*int64, n)
		groupNums := make([]int, n)
		itemNums := make([]int, n)
		for i, o := range chunk {
			itemIDs[i] = o.ItemID
			schemes[i] = o.Scheme
			parentIDs[i] = o.ParentID
			seriesIDs[i] = o.SeriesID
			groupNums[i] = o.GroupNum
			itemNums[i] = o.ItemNum
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
			SELECT iid, sch, pid, sid, gn, inum
			FROM unnest(
				$1::bigint[], $2::text[], $3::bigint[], $4::bigint[], $5::integer[], $6::integer[]
			) AS u(iid, sch, pid, sid, gn, inum)
			ON CONFLICT (item_id, scheme) DO UPDATE SET
				parent_id = EXCLUDED.parent_id,
				series_id = EXCLUDED.series_id,
				group_num = EXCLUDED.group_num,
				item_num  = EXCLUDED.item_num`,
			itemIDs, schemes, parentIDs, seriesIDs, groupNums, itemNums,
		); err != nil {
			return err
		}
	}
	return nil
}

func (r *PGRepository) bulkEnsureMediaVersions(
	ctx context.Context,
	tx pgx.Tx,
	entries []bulkLogicalEntry,
	itemIDByKey map[string]int64,
	insertedByKey map[string]bool,
) (map[versionCacheKey]int64, error) {
	existingVer := make(map[versionCacheKey]int64, len(entries))
	itemsWithAnyVer := make(map[int64]bool, len(entries))

	// Only query pre-existing media_versions for leaf items that already existed
	// prior to this transaction; freshly inserted items (xmax = 0) have none.
	seenPreExisting := make(map[int64]struct{})
	var preExistingItemIDs []int64
	for _, e := range entries {
		if insertedByKey[e.ItemKey] {
			continue
		}
		iid := itemIDByKey[e.ItemKey]
		if iid <= 0 {
			continue
		}
		if _, dup := seenPreExisting[iid]; dup {
			continue
		}
		seenPreExisting[iid] = struct{}{}
		preExistingItemIDs = append(preExistingItemIDs, iid)
	}
	if len(preExistingItemIDs) > 0 {
		sort.Slice(preExistingItemIDs, func(i, j int) bool { return preExistingItemIDs[i] < preExistingItemIDs[j] })
		for start := 0; start < len(preExistingItemIDs); start += maxBulkUnnestRows {
			end := min(start+maxBulkUnnestRows, len(preExistingItemIDs))
			vRows, err := tx.Query(ctx, `
				SELECT item_id, label, min(id)
				FROM media_versions
				WHERE item_id = ANY($1::bigint[])
				GROUP BY item_id, label`,
				preExistingItemIDs[start:end],
			)
			if err != nil {
				return nil, err
			}
			for vRows.Next() {
				var iid, vid int64
				var lbl string
				if err := vRows.Scan(&iid, &lbl, &vid); err != nil {
					vRows.Close()
					return nil, err
				}
				existingVer[versionCacheKey{itemID: iid, label: lbl}] = vid
				itemsWithAnyVer[iid] = true
			}
			vRows.Close()
			if err := vRows.Err(); err != nil {
				return nil, err
			}
		}
	}

	type pendingVersion struct {
		itemID    int64
		label     string
		isDefault bool
	}
	var insVersions []pendingVersion
	queuedVer := make(map[versionCacheKey]struct{}, len(entries))
	for _, e := range entries {
		iid := itemIDByKey[e.ItemKey]
		if iid <= 0 {
			continue
		}
		key := versionCacheKey{itemID: iid, label: e.VersionLabel}
		if _, ok := existingVer[key]; ok {
			continue
		}
		if _, dup := queuedVer[key]; dup {
			continue
		}
		queuedVer[key] = struct{}{}
		isDef := !itemsWithAnyVer[iid]
		itemsWithAnyVer[iid] = true
		insVersions = append(insVersions, pendingVersion{
			itemID:    iid,
			label:     e.VersionLabel,
			isDefault: isDef,
		})
	}
	if len(insVersions) > 0 {
		sort.Slice(insVersions, func(i, j int) bool {
			if insVersions[i].itemID != insVersions[j].itemID {
				return insVersions[i].itemID < insVersions[j].itemID
			}
			return insVersions[i].label < insVersions[j].label
		})
		for start := 0; start < len(insVersions); start += maxBulkUnnestRows {
			chunk := insVersions[start:min(start+maxBulkUnnestRows, len(insVersions))]
			insItemIDs := make([]int64, len(chunk))
			insLabels := make([]string, len(chunk))
			insDefaults := make([]bool, len(chunk))
			for i, pv := range chunk {
				insItemIDs[i] = pv.itemID
				insLabels[i] = pv.label
				insDefaults[i] = pv.isDefault
			}
			ivRows, err := tx.Query(ctx, `
				INSERT INTO media_versions (item_id, label, is_default)
				SELECT iid, lbl, is_def
				FROM unnest($1::bigint[], $2::text[], $3::boolean[]) AS u(iid, lbl, is_def)
				ON CONFLICT (item_id, label) DO UPDATE SET label = EXCLUDED.label
				RETURNING item_id, label, id`,
				insItemIDs, insLabels, insDefaults,
			)
			if err != nil {
				return nil, err
			}
			for ivRows.Next() {
				var iid, vid int64
				var lbl string
				if err := ivRows.Scan(&iid, &lbl, &vid); err != nil {
					ivRows.Close()
					return nil, err
				}
				existingVer[versionCacheKey{itemID: iid, label: lbl}] = vid
			}
			ivRows.Close()
			if err := ivRows.Err(); err != nil {
				return nil, err
			}
		}
	}

	return existingVer, nil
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

		for i, pa := range chunk {
			a := pa.Asset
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
			rev := a.MediaRevision
			if rev < 1 {
				rev = 1
			}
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

	sort.Slice(existingAssetIDs, func(i, j int) bool { return existingAssetIDs[i] < existingAssetIDs[j] })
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
				end_ms   = EXCLUDED.end_ms`,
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

func (r *PGRepository) bulkInsertMediaStreamsTx(ctx context.Context, tx pgx.Tx, cols bulkMediaStreamColumns) error {
	if len(cols.assetIDs) == 0 {
		return nil
	}
	pgBatch := &pgx.Batch{}
	queueBulkMediaStreams(pgBatch, cols)
	return execPGXBatchTx(ctx, tx, pgBatch)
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

func (r *PGRepository) replaceContainerMarkersBulkTx(
	ctx context.Context,
	tx pgx.Tx,
	assetIDs []int64,
	chapCols bulkChapterColumns,
) error {
	if len(assetIDs) == 0 && len(chapCols.assetIDs) == 0 {
		return nil
	}
	pgBatch := &pgx.Batch{}
	for start := 0; start < len(assetIDs); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(assetIDs))
		pgBatch.Queue(`
			DELETE FROM media_markers
			WHERE asset_id = ANY($1::bigint[]) AND kind = 'chapter' AND source = 'container'`,
			assetIDs[start:end],
		)
	}
	queueBulkContainerChapters(pgBatch, chapCols)
	return execPGXBatchTx(ctx, tx, pgBatch)
}

type bulkMediaStreamColumns struct {
	assetIDs       []int64
	indices        []int
	kinds          []string
	codecs         []string
	profiles       []string
	codecLevels    []int
	bitDepths      []int16
	chromas        []string
	widths         []int
	heights        []int
	bitrates       []int64
	frameRates     []float32
	interlaced     []bool
	colorSpaces    []string
	colorTransfers []string
	dvProfiles     []int16
	channels       []int16
	channelLayouts []string
	sampleRates    []int
	languages      []string
	titles         []string
	isDefaults     []bool
	isForced       []bool
	isExternal     []bool
	blobKeys       []string
}

func (cols *bulkMediaStreamColumns) appendEmbeddedStreams(assetID int64, streams []probe.StreamFacts) int {
	seenIdxPos := make(map[int]int, len(streams))
	maxIdx := -1
	for si, st := range streams {
		if st.Kind != probe.KindVideo && st.Kind != probe.KindAudio && st.Kind != probe.KindSubtitle {
			continue
		}
		idx := st.Index
		if idx < 0 {
			idx = si
		}
		if idx > maxIdx {
			maxIdx = idx
		}
		codec := st.Codec
		if codec == "" {
			codec = "unknown"
		}
		if pos, dup := seenIdxPos[idx]; dup {
			cols.kinds[pos] = string(st.Kind)
			cols.codecs[pos] = codec
			cols.profiles[pos] = st.Profile
			cols.codecLevels[pos] = max(st.CodecLevel, 0)
			cols.bitDepths[pos] = int16(st.BitDepth)
			cols.chromas[pos] = st.Chroma
			cols.widths[pos] = st.Width
			cols.heights[pos] = st.Height
			cols.bitrates[pos] = max(st.BitrateBPS, int64(0))
			cols.frameRates[pos] = max(st.FrameRate, float32(0))
			cols.interlaced[pos] = st.Interlaced
			cols.colorSpaces[pos] = st.ColorSpace
			cols.colorTransfers[pos] = st.ColorTransfer
			cols.dvProfiles[pos] = int16(st.DVProfile)
			cols.channels[pos] = int16(st.Channels)
			cols.channelLayouts[pos] = st.ChannelLayout
			cols.sampleRates[pos] = st.SampleRate
			cols.languages[pos] = st.Language
			cols.titles[pos] = st.Title
			cols.isDefaults[pos] = st.IsDefault
			cols.isForced[pos] = st.IsForced
			cols.isExternal[pos] = false
			cols.blobKeys[pos] = ""
			continue
		}
		seenIdxPos[idx] = len(cols.assetIDs)
		cols.assetIDs = append(cols.assetIDs, assetID)
		cols.indices = append(cols.indices, idx)
		cols.kinds = append(cols.kinds, string(st.Kind))
		cols.codecs = append(cols.codecs, codec)
		cols.profiles = append(cols.profiles, st.Profile)
		cols.codecLevels = append(cols.codecLevels, max(st.CodecLevel, 0))
		cols.bitDepths = append(cols.bitDepths, int16(st.BitDepth))
		cols.chromas = append(cols.chromas, st.Chroma)
		cols.widths = append(cols.widths, st.Width)
		cols.heights = append(cols.heights, st.Height)
		cols.bitrates = append(cols.bitrates, max(st.BitrateBPS, int64(0)))
		cols.frameRates = append(cols.frameRates, max(st.FrameRate, float32(0)))
		cols.interlaced = append(cols.interlaced, st.Interlaced)
		cols.colorSpaces = append(cols.colorSpaces, st.ColorSpace)
		cols.colorTransfers = append(cols.colorTransfers, st.ColorTransfer)
		cols.dvProfiles = append(cols.dvProfiles, int16(st.DVProfile))
		cols.channels = append(cols.channels, int16(st.Channels))
		cols.channelLayouts = append(cols.channelLayouts, st.ChannelLayout)
		cols.sampleRates = append(cols.sampleRates, st.SampleRate)
		cols.languages = append(cols.languages, st.Language)
		cols.titles = append(cols.titles, st.Title)
		cols.isDefaults = append(cols.isDefaults, st.IsDefault)
		cols.isForced = append(cols.isForced, st.IsForced)
		cols.isExternal = append(cols.isExternal, false)
		cols.blobKeys = append(cols.blobKeys, "")
	}
	return maxIdx
}

func (cols *bulkMediaStreamColumns) appendExternalStream(
	assetID int64,
	idx int,
	kind, codec, language, title string,
	isDefault, isForced bool,
	blobKey string,
) {
	cols.assetIDs = append(cols.assetIDs, assetID)
	cols.indices = append(cols.indices, idx)
	cols.kinds = append(cols.kinds, kind)
	cols.codecs = append(cols.codecs, codec)
	cols.profiles = append(cols.profiles, "")
	cols.codecLevels = append(cols.codecLevels, 0)
	cols.bitDepths = append(cols.bitDepths, 0)
	cols.chromas = append(cols.chromas, "")
	cols.widths = append(cols.widths, 0)
	cols.heights = append(cols.heights, 0)
	cols.bitrates = append(cols.bitrates, 0)
	cols.frameRates = append(cols.frameRates, 0)
	cols.interlaced = append(cols.interlaced, false)
	cols.colorSpaces = append(cols.colorSpaces, "")
	cols.colorTransfers = append(cols.colorTransfers, "")
	cols.dvProfiles = append(cols.dvProfiles, 0)
	cols.channels = append(cols.channels, 0)
	cols.channelLayouts = append(cols.channelLayouts, "")
	cols.sampleRates = append(cols.sampleRates, 0)
	cols.languages = append(cols.languages, language)
	cols.titles = append(cols.titles, title)
	cols.isDefaults = append(cols.isDefaults, isDefault)
	cols.isForced = append(cols.isForced, isForced)
	cols.isExternal = append(cols.isExternal, true)
	cols.blobKeys = append(cols.blobKeys, blobKey)
}

func buildBulkMediaStreamColumns(
	assets []ScannedAsset,
	assetIDByPath map[string]int64,
	revByPath map[string]int32,
) (bulkMediaStreamColumns, []int64, bool) {
	var cols bulkMediaStreamColumns
	allAssetIDs := make([]int64, len(assets))
	anyUpdated := false
	for i, a := range assets {
		aid := assetIDByPath[a.RelPath]
		allAssetIDs[i] = aid
		if revByPath[a.RelPath] > 1 {
			anyUpdated = true
		}
		if len(a.Facts.Streams) == 0 && len(a.SidecarSubtitles) == 0 {
			continue
		}
		maxIdx := cols.appendEmbeddedStreams(aid, a.Facts.Streams)
		nextExternalIdx := maxIdx + 1
		for _, subPath := range a.SidecarSubtitles {
			info, ok := ParseSubtitleSidecar(a.RelPath, subPath)
			if !ok {
				continue
			}
			cols.appendExternalStream(aid, nextExternalIdx, "subtitle", info.Codec, info.Language, info.Title, info.IsDefault, info.IsForced, "")
			nextExternalIdx++
		}
	}
	return cols, allAssetIDs, anyUpdated
}

func buildProbedMediaStreamColumns(
	assetID int64,
	streams []probe.StreamFacts,
	externalStreams []preservedExternalStream,
) bulkMediaStreamColumns {
	var cols bulkMediaStreamColumns
	maxIdx := cols.appendEmbeddedStreams(assetID, streams)
	nextExtIdx := maxIdx + 1
	for _, es := range externalStreams {
		cols.appendExternalStream(assetID, nextExtIdx, es.kind, es.codec, es.language, es.title, es.isDefault, es.isForced, es.blobKey)
		nextExtIdx++
	}
	return cols
}

type bulkChapterColumns struct {
	assetIDs []int64
	startMS  []int64
	endMS    []int64
	titles   []string
}

func buildBulkChapterColumns(assets []ScannedAsset, assetIDByPath map[string]int64) bulkChapterColumns {
	type chapRow struct {
		assetID int64
		startMS int64
		endMS   int64
		title   string
	}
	type chapKey struct {
		assetID int64
		startMS int64
	}
	var rows []chapRow
	seen := make(map[chapKey]int)
	for _, a := range assets {
		if len(a.Facts.Chapters) == 0 {
			continue
		}
		aid := assetIDByPath[a.RelPath]
		if aid <= 0 {
			continue
		}
		for _, ch := range a.Facts.Chapters {
			s := max(ch.StartMS, int64(0))
			e := max(ch.EndMS, s)
			k := chapKey{assetID: aid, startMS: s}
			if idx, dup := seen[k]; dup {
				rows[idx].endMS = e
				rows[idx].title = ch.Title
				continue
			}
			seen[k] = len(rows)
			rows = append(rows, chapRow{assetID: aid, startMS: s, endMS: e, title: ch.Title})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].assetID != rows[j].assetID {
			return rows[i].assetID < rows[j].assetID
		}
		return rows[i].startMS < rows[j].startMS
	})
	cols := bulkChapterColumns{
		assetIDs: make([]int64, len(rows)),
		startMS:  make([]int64, len(rows)),
		endMS:    make([]int64, len(rows)),
		titles:   make([]string, len(rows)),
	}
	for i, r := range rows {
		cols.assetIDs[i] = r.assetID
		cols.startMS[i] = r.startMS
		cols.endMS[i] = r.endMS
		cols.titles[i] = r.title
	}
	return cols
}

func (r *PGRepository) refreshContainerItemCountsTx(ctx context.Context, tx pgx.Tx, rawContainerIDs []int64) error {
	if len(rawContainerIDs) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(rawContainerIDs))
	ids := make([]int64, 0, len(rawContainerIDs))
	for _, id := range rawContainerIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	// Serialize concurrent READ COMMITTED scan batches touching the same containers
	// in strict ascending container_id lock order to prevent lost updates and deadlocks.
	if _, err := tx.Exec(ctx, `
		WITH ordered AS MATERIALIZED (
			SELECT cid
			FROM unnest($1::bigint[]) AS cid
			ORDER BY cid ASC
		)
		SELECT pg_advisory_xact_lock(
			hashtextextended('goby_container_counts:' || cid::text, 0)
		)
		FROM ordered`,
		ids,
	); err != nil {
		return err
	}

	_, err := tx.Exec(ctx, `
		WITH target_ids AS (
			SELECT DISTINCT cid FROM unnest($1::bigint[]) AS cid
		),
		edges AS (
			SELECT co.parent_id AS container_id, co.scheme, co.item_id
			FROM catalog_orderings co
			JOIN target_ids t ON t.cid = co.parent_id
			JOIN catalog_items ci ON ci.id = co.item_id
			WHERE ci.deleted_at IS NULL
			  AND ci.kind IN ('movie', 'episode', 'track', 'other')
			UNION
			SELECT co.series_id AS container_id, co.scheme, co.item_id
			FROM catalog_orderings co
			JOIN target_ids t ON t.cid = co.series_id
			JOIN catalog_items ci ON ci.id = co.item_id
			WHERE ci.deleted_at IS NULL
			  AND ci.kind IN ('movie', 'episode', 'track', 'other')
		),
		agg AS (
			SELECT
				e.container_id,
				e.scheme,
				COUNT(e.item_id)::integer AS total_count,
				COALESCE(MAX(COALESCE(ci.parental_rating, 0)), 0)::smallint AS max_parental_rating
			FROM edges e
			JOIN catalog_items ci ON ci.id = e.item_id
			GROUP BY e.container_id, e.scheme
			ORDER BY e.container_id ASC, e.scheme ASC
		),
		prune_empty AS (
			DELETE FROM container_item_counts cic
			WHERE cic.container_id = ANY($1::bigint[])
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
			updated_at          = now()`,
		ids,
	)
	return err
}
