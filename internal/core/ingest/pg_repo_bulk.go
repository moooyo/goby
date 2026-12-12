package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/kernel/textfold"
)

type bulkCatalogItem struct {
	CanonicalKey string
	Title        string
	SortTitle    string
	ReleaseYear  int16
}

type bulkCatalogOrdering struct {
	ItemID   int64
	Scheme   string
	ParentID *int64
	SeriesID *int64
	GroupNum int
	ItemNum  int
}

type orderingKey struct {
	itemID int64
	scheme string
}

// canUseFlatMovieBulkUpsert reports whether all assets in a batch are flat
// movies with unique canonical keys and no container chapters or sidecar
// subtitles, allowing a 4-statement bulk UNNEST transaction instead of ~450
// single-row round-trips.
func canUseFlatMovieBulkUpsert(assets []ScannedAsset) bool {
	if len(assets) < 2 {
		return false
	}
	seenKeys := make(map[string]struct{}, len(assets))
	seenPaths := make(map[string]struct{}, len(assets))
	for _, a := range assets {
		if a.Parsed.Kind != ItemKindMovie || a.Parsed.CanonicalKey == "" {
			return false
		}
		if _, dup := seenKeys[a.Parsed.CanonicalKey]; dup {
			return false
		}
		seenKeys[a.Parsed.CanonicalKey] = struct{}{}
		if a.RelPath != "" {
			if _, dup := seenPaths[a.RelPath]; dup {
				return false
			}
			seenPaths[a.RelPath] = struct{}{}
		}
	}
	return true
}

// canUseTVEpisodeBulkUpsert reports whether all assets in a batch are TV
// episodes with unique episode canonical keys, non-empty series canonical keys,
// and no container chapters or sidecar subtitles, allowing a bulk UNNEST
// transaction across series, seasons, orderings, episodes, and media tables.
func canUseTVEpisodeBulkUpsert(assets []ScannedAsset) bool {
	if len(assets) < 2 {
		return false
	}
	seenKeys := make(map[string]struct{}, len(assets))
	seenPaths := make(map[string]struct{}, len(assets))
	for _, a := range assets {
		if a.Parsed.Kind != ItemKindEpisode || a.Parsed.CanonicalKey == "" || a.Parsed.SeriesCanonicalKey == "" {
			return false
		}
		if a.Parsed.EndEpisodeNumber > a.Parsed.EpisodeNumber {
			return false
		}
		if _, dup := seenKeys[a.Parsed.CanonicalKey]; dup {
			return false
		}
		seenKeys[a.Parsed.CanonicalKey] = struct{}{}
		if a.RelPath != "" {
			if _, dup := seenPaths[a.RelPath]; dup {
				return false
			}
			seenPaths[a.RelPath] = struct{}{}
		}
	}
	return true
}

// partitionBulkAssets splits a sorted batch into disjoint homogeneous bulk
// slices (flat movies and single-episode TV assets with unique canonical keys
// and paths) plus any remainder (multi-version duplicates, multi-episode files,
// music tracks, or singletons) so mixed libraries still execute bulk UNNEST.
func partitionBulkAssets(assets []ScannedAsset) (flatMovies, tvEpisodes, remainder []ScannedAsset) {
	if len(assets) < 2 {
		return nil, nil, assets
	}
	keyCounts := make(map[string]int, len(assets))
	pathCounts := make(map[string]int, len(assets))
	for _, a := range assets {
		if a.Parsed.CanonicalKey != "" {
			keyCounts[a.Parsed.CanonicalKey]++
		}
		if a.RelPath != "" {
			pathCounts[a.RelPath]++
		}
	}
	for _, a := range assets {
		uniqueKey := a.Parsed.CanonicalKey != "" && keyCounts[a.Parsed.CanonicalKey] == 1
		uniquePath := a.RelPath == "" || pathCounts[a.RelPath] == 1
		if uniqueKey && uniquePath {
			switch a.Parsed.Kind {
			case ItemKindMovie:
				flatMovies = append(flatMovies, a)
				continue
			case ItemKindEpisode:
				if a.Parsed.SeriesCanonicalKey != "" && a.Parsed.EndEpisodeNumber <= a.Parsed.EpisodeNumber {
					tvEpisodes = append(tvEpisodes, a)
					continue
				}
			}
		}
		remainder = append(remainder, a)
	}
	if len(flatMovies) == 1 {
		remainder = append(remainder, flatMovies[0])
		flatMovies = nil
	}
	if len(tvEpisodes) == 1 {
		remainder = append(remainder, tvEpisodes[0])
		tvEpisodes = nil
	}
	return flatMovies, tvEpisodes, remainder
}

// hasEpisodeSeason matches upsertHierarchy's exact condition for creating a
// season catalog_item and parenting the episode under it.
func hasEpisodeSeason(p ParsedMedia) bool {
	return p.SeasonCanonicalKey != ""
}

// buildTVBulkHierarchyItems deduplicates unique series and seasons and returns
// deterministically sorted (by CanonicalKey ASC) bulkCatalogItem slices so
// concurrent workers scanning overlapping series/seasons lock rows in the same
// order and never deadlock.
func buildTVBulkHierarchyItems(assets []ScannedAsset) (series, seasons, episodes []bulkCatalogItem) {
	seriesByKey := make(map[string]bulkCatalogItem)
	seriesHasExplicitTitle := make(map[string]bool)
	seasonByKey := make(map[string]bulkCatalogItem)
	episodes = make([]bulkCatalogItem, 0, len(assets))

	for _, a := range assets {
		p := a.Parsed

		// Series (deduplicated by SeriesCanonicalKey).
		sTitle := p.SeriesTitle
		explicitTitle := sTitle != ""
		if sTitle == "" {
			sTitle = p.Title
		}
		if sTitle == "" {
			sTitle = p.SeriesCanonicalKey
		}
		sSort := p.SeriesSortTitle
		if sSort == "" {
			sSort = makeSortTitle(sTitle)
		}
		if existing, ok := seriesByKey[p.SeriesCanonicalKey]; ok {
			if !seriesHasExplicitTitle[p.SeriesCanonicalKey] && explicitTitle {
				existing.Title = sTitle
				existing.SortTitle = sSort
				seriesHasExplicitTitle[p.SeriesCanonicalKey] = true
			}
			if existing.ReleaseYear == 0 && p.ReleaseYear > 0 {
				existing.ReleaseYear = p.ReleaseYear
			}
			seriesByKey[p.SeriesCanonicalKey] = existing
		} else {
			seriesByKey[p.SeriesCanonicalKey] = bulkCatalogItem{
				CanonicalKey: p.SeriesCanonicalKey,
				Title:        sTitle,
				SortTitle:    sSort,
				ReleaseYear:  p.ReleaseYear,
			}
			seriesHasExplicitTitle[p.SeriesCanonicalKey] = explicitTitle
		}

		// Season (deduplicated by SeasonCanonicalKey when present).
		if hasEpisodeSeason(p) {
			if _, ok := seasonByKey[p.SeasonCanonicalKey]; !ok {
				seasonTitle := p.SeasonTitle
				if seasonTitle == "" {
					seasonTitle = fmt.Sprintf("Season %d", p.SeasonNumber)
				}
				seasonByKey[p.SeasonCanonicalKey] = bulkCatalogItem{
					CanonicalKey: p.SeasonCanonicalKey,
					Title:        seasonTitle,
					SortTitle:    fmt.Sprintf("Season %04d", p.SeasonNumber),
					ReleaseYear:  0,
				}
			}
		}

		// Episode.
		epTitle := p.Title
		if epTitle == "" {
			epTitle = p.CanonicalKey
		}
		epSort := p.SortTitle
		if epSort == "" {
			epSort = makeSortTitle(epTitle)
		}
		episodes = append(episodes, bulkCatalogItem{
			CanonicalKey: p.CanonicalKey,
			Title:        epTitle,
			SortTitle:    epSort,
			ReleaseYear:  p.ReleaseYear,
		})
	}

	series = make([]bulkCatalogItem, 0, len(seriesByKey))
	for _, it := range seriesByKey {
		series = append(series, it)
	}
	sort.Slice(series, func(i, j int) bool {
		return series[i].CanonicalKey < series[j].CanonicalKey
	})

	seasons = make([]bulkCatalogItem, 0, len(seasonByKey))
	for _, it := range seasonByKey {
		seasons = append(seasons, it)
	}
	sort.Slice(seasons, func(i, j int) bool {
		return seasons[i].CanonicalKey < seasons[j].CanonicalKey
	})

	sort.Slice(episodes, func(i, j int) bool {
		return episodes[i].CanonicalKey < episodes[j].CanonicalKey
	})

	return series, seasons, episodes
}

// buildTVSeasonOrderings builds deduplicated (by seasonItemID, scheme) and
// deterministically sorted season catalog_orderings rows matching
// upsertHierarchy's exact semantics (group_num = seasonNum, item_num = seasonNum).
func buildTVSeasonOrderings(
	assets []ScannedAsset,
	seriesIDs map[string]int64,
	seasonIDs map[string]int64,
) []bulkCatalogOrdering {
	seen := make(map[orderingKey]struct{})
	orderings := make([]bulkCatalogOrdering, 0, len(seasonIDs))
	for _, a := range assets {
		p := a.Parsed
		if !hasEpisodeSeason(p) {
			continue
		}
		seasonID := seasonIDs[p.SeasonCanonicalKey]
		if seasonID == 0 {
			continue
		}
		scheme := normalizeOrderingScheme(p.OrderingScheme)
		key := orderingKey{itemID: seasonID, scheme: scheme}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		var parentPtr, seriesPtr *int64
		if sid := seriesIDs[p.SeriesCanonicalKey]; sid > 0 {
			s := sid
			parentPtr = &s
			seriesPtr = &s
		}
		orderings = append(orderings, bulkCatalogOrdering{
			ItemID:   seasonID,
			Scheme:   scheme,
			ParentID: parentPtr,
			SeriesID: seriesPtr,
			GroupNum: p.SeasonNumber,
			ItemNum:  p.SeasonNumber,
		})
	}

	sort.Slice(orderings, func(i, j int) bool {
		if orderings[i].ItemID != orderings[j].ItemID {
			return orderings[i].ItemID < orderings[j].ItemID
		}
		return orderings[i].Scheme < orderings[j].Scheme
	})
	return orderings
}

// buildTVEpisodeOrderings builds deduplicated (by epItemID, scheme) and
// deterministically sorted episode catalog_orderings rows. Episodes without an
// explicit season parent directly to their series, matching upsertHierarchy.
func buildTVEpisodeOrderings(
	assets []ScannedAsset,
	seriesIDs map[string]int64,
	seasonIDs map[string]int64,
	epIDs map[string]int64,
) []bulkCatalogOrdering {
	seen := make(map[orderingKey]struct{}, len(assets))
	orderings := make([]bulkCatalogOrdering, 0, len(assets))
	for _, a := range assets {
		p := a.Parsed
		epID := epIDs[p.CanonicalKey]
		if epID == 0 {
			continue
		}
		scheme := normalizeOrderingScheme(p.OrderingScheme)
		key := orderingKey{itemID: epID, scheme: scheme}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		seriesID := seriesIDs[p.SeriesCanonicalKey]
		var seasonID int64
		if hasEpisodeSeason(p) {
			seasonID = seasonIDs[p.SeasonCanonicalKey]
		}
		var parentPtr, seriesPtr *int64
		if seasonID > 0 {
			parent := seasonID
			parentPtr = &parent
		} else if seriesID > 0 {
			parent := seriesID
			parentPtr = &parent
		}
		if seriesID > 0 {
			s := seriesID
			seriesPtr = &s
		}
		orderings = append(orderings, bulkCatalogOrdering{
			ItemID:   epID,
			Scheme:   scheme,
			ParentID: parentPtr,
			SeriesID: seriesPtr,
			GroupNum: p.SeasonNumber,
			ItemNum:  p.EpisodeNumber,
		})
	}

	sort.Slice(orderings, func(i, j int) bool {
		if orderings[i].ItemID != orderings[j].ItemID {
			return orderings[i].ItemID < orderings[j].ItemID
		}
		return orderings[i].Scheme < orderings[j].Scheme
	})
	return orderings
}

func (r *PGRepository) upsertFlatMovieBatchBulk(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	assets []ScannedAsset,
) ([]UpsertedRecord, error) {
	movieItems := make([]bulkCatalogItem, len(assets))
	for i, a := range assets {
		movieItems[i] = bulkCatalogItem{
			CanonicalKey: a.Parsed.CanonicalKey,
			Title:        a.Parsed.Title,
			SortTitle:    a.Parsed.SortTitle,
			ReleaseYear:  a.Parsed.ReleaseYear,
		}
	}
	sort.Slice(movieItems, func(i, j int) bool {
		return movieItems[i].CanonicalKey < movieItems[j].CanonicalKey
	})

	// 1. Bulk UNNEST upsert movie catalog_items.
	itemIDsByKey, allNewItems, err := r.bulkUpsertCatalogItems(ctx, tx, libraryID, ItemKindMovie, movieItems)
	if err != nil {
		return nil, err
	}

	itemIDs := make([]int64, len(assets))
	var extByItem map[int64]map[string]string
	for i, a := range assets {
		itemIDs[i] = itemIDsByKey[a.Parsed.CanonicalKey]
		if len(a.Parsed.ExternalIDs) > 0 && itemIDs[i] > 0 {
			extByItem = mergeExternalIDsByItem(extByItem, itemIDs[i], a.Parsed.ExternalIDs)
		}
	}
	if len(extByItem) > 0 {
		if err := r.bulkUpsertItemExternalIDs(ctx, tx, extByItem); err != nil {
			return nil, err
		}
	}

	// 2. Shared bulk media_versions, media_assets, and media_streams persistence.
	return r.bulkPersistMediaForItems(ctx, tx, libraryID, assets, itemIDs, allNewItems)
}

func (r *PGRepository) upsertTVEpisodeBatchBulk(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	assets []ScannedAsset,
) ([]UpsertedRecord, error) {
	seriesItems, seasonItems, epItems := buildTVBulkHierarchyItems(assets)

	// 1. Bulk UNNEST upsert unique Series catalog_items.
	seriesIDs, _, err := r.bulkUpsertCatalogItems(ctx, tx, libraryID, ItemKindSeries, seriesItems)
	if err != nil {
		return nil, err
	}

	// 1.5. Bulk UNNEST persist Stage-1 series external IDs (when present).
	var seriesExtByItem map[int64]map[string]string
	for _, a := range assets {
		if len(a.Parsed.ExternalIDs) > 0 {
			if sid := seriesIDs[a.Parsed.SeriesCanonicalKey]; sid > 0 {
				seriesExtByItem = mergeExternalIDsByItem(seriesExtByItem, sid, a.Parsed.ExternalIDs)
			}
		}
	}
	if len(seriesExtByItem) > 0 {
		if err := r.bulkUpsertItemExternalIDs(ctx, tx, seriesExtByItem); err != nil {
			return nil, err
		}
	}

	// 2. Bulk UNNEST upsert unique Season catalog_items (when present).
	seasonIDs, _, err := r.bulkUpsertCatalogItems(ctx, tx, libraryID, ItemKindSeason, seasonItems)
	if err != nil {
		return nil, err
	}

	// 3. Bulk UNNEST upsert deduplicated Season catalog_orderings.
	seasonOrderings := buildTVSeasonOrderings(assets, seriesIDs, seasonIDs)
	if err := r.bulkUpsertCatalogOrderings(ctx, tx, seasonOrderings); err != nil {
		return nil, err
	}

	// 4. Bulk UNNEST upsert Episode catalog_items.
	epIDsByKey, allNewEpisodes, err := r.bulkUpsertCatalogItems(ctx, tx, libraryID, ItemKindEpisode, epItems)
	if err != nil {
		return nil, err
	}

	// 5. Bulk UNNEST upsert Episode catalog_orderings.
	epOrderings := buildTVEpisodeOrderings(assets, seriesIDs, seasonIDs, epIDsByKey)
	if err := r.bulkUpsertCatalogOrderings(ctx, tx, epOrderings); err != nil {
		return nil, err
	}

	// 6. Refresh container_item_counts for affected seasons and series in canonical order.
	containerIDs := make([]int64, 0, len(seriesIDs)+len(seasonIDs))
	for _, id := range seriesIDs {
		if id > 0 {
			containerIDs = append(containerIDs, id)
		}
	}
	for _, id := range seasonIDs {
		if id > 0 {
			containerIDs = append(containerIDs, id)
		}
	}
	if err := r.refreshContainerItemCountsTx(ctx, tx, containerIDs); err != nil {
		return nil, err
	}

	// 7. Shared bulk media_versions, media_assets, media_streams (incl. sidecar subs),
	//    and media_markers (container chapters) persistence.
	itemIDs := make([]int64, len(assets))
	for i, a := range assets {
		itemIDs[i] = epIDsByKey[a.Parsed.CanonicalKey]
	}
	records, err := r.bulkPersistMediaForItems(ctx, tx, libraryID, assets, itemIDs, allNewEpisodes)
	if err != nil {
		return nil, err
	}
	for i, a := range assets {
		records[i].SeriesID = seriesIDs[a.Parsed.SeriesCanonicalKey]
		if hasEpisodeSeason(a.Parsed) {
			records[i].SeasonID = seasonIDs[a.Parsed.SeasonCanonicalKey]
		}
	}
	return records, nil
}

func (r *PGRepository) bulkUpsertCatalogItems(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	kind string,
	items []bulkCatalogItem,
) (map[string]int64, bool, error) {
	idByKey := make(map[string]int64, len(items))
	if len(items) == 0 {
		return idByKey, true, nil
	}

	n := len(items)
	canonicalKeys := make([]string, n)
	titles := make([]string, n)
	sortTitles := make([]string, n)
	years := make([]*int16, n)
	searchTexts := make([]string, n)
	for i, it := range items {
		title := it.Title
		if title == "" {
			title = it.CanonicalKey
		}
		sortTitle := it.SortTitle
		if sortTitle == "" {
			sortTitle = makeSortTitle(title)
		}
		canonicalKeys[i] = it.CanonicalKey
		titles[i] = title
		sortTitles[i] = sortTitle
		if it.ReleaseYear > 0 {
			y := it.ReleaseYear
			years[i] = &y
		}
		searchTexts[i] = buildIngestSearchText(title, it.ReleaseYear)
	}

	rows, err := tx.Query(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year, search_text)
		SELECT $1, $2, ck, t, st, ry, stxt
		FROM unnest($3::text[], $4::text[], $5::text[], $6::smallint[], $7::text[]) AS u(ck, t, st, ry, stxt)
		ON CONFLICT (library_id, canonical_key) WHERE deleted_at IS NULL DO UPDATE SET
			title        = COALESCE(NULLIF(catalog_items.title, ''), EXCLUDED.title),
			sort_title   = COALESCE(NULLIF(catalog_items.sort_title, ''), EXCLUDED.sort_title),
			release_year = COALESCE(catalog_items.release_year, EXCLUDED.release_year),
			search_text  = CASE WHEN catalog_items.search_text = '' THEN EXCLUDED.search_text ELSE catalog_items.search_text END,
			updated_at   = now()
		RETURNING canonical_key, id, (xmax = 0)`,
		libraryID, kind, canonicalKeys, titles, sortTitles, years, searchTexts,
	)
	if err != nil {
		return nil, false, err
	}
	allNew := true
	for rows.Next() {
		var ck string
		var id int64
		var inserted bool
		if err := rows.Scan(&ck, &id, &inserted); err != nil {
			rows.Close()
			return nil, false, err
		}
		idByKey[ck] = id
		if !inserted {
			allNew = false
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return idByKey, allNew, nil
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

	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
		SELECT iid, p, e
		FROM unnest($1::bigint[], $2::text[], $3::text[]) AS u(iid, p, e)
		ON CONFLICT (item_id, provider) DO UPDATE SET
			ext_id = EXCLUDED.ext_id`,
		pairItemIDs, providers, extIDs,
	); err != nil {
		return err
	}

	_, err := tx.Exec(ctx, `
		INSERT INTO catalog_metadata (item_id, external_ids, updated_at)
		SELECT iid, ext::jsonb, now()
		FROM unnest($1::bigint[], $2::text[]) AS u(iid, ext)
		ON CONFLICT (item_id) DO UPDATE SET
			external_ids = COALESCE(catalog_metadata.external_ids, '{}'::jsonb) || EXCLUDED.external_ids,
			updated_at   = now()`,
		metaItemIDs, metaJSONs,
	)
	return err
}

func (r *PGRepository) bulkUpsertCatalogOrderings(
	ctx context.Context,
	tx pgx.Tx,
	orderings []bulkCatalogOrdering,
) error {
	if len(orderings) == 0 {
		return nil
	}

	n := len(orderings)
	itemIDs := make([]int64, n)
	schemes := make([]string, n)
	parentIDs := make([]*int64, n)
	seriesIDs := make([]*int64, n)
	groupNums := make([]int, n)
	itemNums := make([]int, n)
	for i, o := range orderings {
		itemIDs[i] = o.ItemID
		schemes[i] = o.Scheme
		parentIDs[i] = o.ParentID
		seriesIDs[i] = o.SeriesID
		groupNums[i] = o.GroupNum
		itemNums[i] = o.ItemNum
	}

	_, err := tx.Exec(ctx, `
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
	)
	return err
}

// bulkPersistMediaForItems persists media_versions, media_assets,
// playable_segments, media_streams, and media_markers in bulk UNNEST statements
// for both flat movies and TV episodes. When allNewItems is true (cold scans),
// it skips the pre-existing media_versions lookup; when all upserted media_assets
// are newly inserted (xmax = 0), it skips redundant DELETE scans on media_streams
// and media_markers; and it pipelines trailing writes in a single tx.SendBatch.
func (r *PGRepository) bulkPersistMediaForItems(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	assets []ScannedAsset,
	itemIDs []int64,
	allNewItems bool,
) ([]UpsertedRecord, error) {
	n := len(assets)
	labels := make([]string, n)
	for i, a := range assets {
		lbl := a.Parsed.VersionLabel
		if lbl == "" {
			lbl = DefaultVersionLabel
		}
		labels[i] = lbl
	}

	// 1. Bulk lookup existing media_versions (skipped when all catalog_items were
	//    freshly inserted in this transaction), then bulk insert missing ones.
	versionIDs := make([]int64, n)
	existingVer := make(map[versionCacheKey]int64, n)
	itemsWithAnyVer := make(map[int64]bool, n)
	if !allNewItems {
		vRows, err := tx.Query(ctx, `
			SELECT item_id, label, min(id)
			FROM media_versions
			WHERE item_id = ANY($1::bigint[])
			GROUP BY item_id, label`,
			itemIDs,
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

	type pendingVersion struct {
		itemID    int64
		label     string
		isDefault bool
	}
	var insVersions []pendingVersion
	queuedVer := make(map[versionCacheKey]struct{}, n)
	for i := 0; i < n; i++ {
		key := versionCacheKey{itemID: itemIDs[i], label: labels[i]}
		if vid, ok := existingVer[key]; ok {
			versionIDs[i] = vid
			continue
		}
		if _, dup := queuedVer[key]; dup {
			continue
		}
		queuedVer[key] = struct{}{}
		isDef := !itemsWithAnyVer[itemIDs[i]]
		itemsWithAnyVer[itemIDs[i]] = true
		insVersions = append(insVersions, pendingVersion{
			itemID:    itemIDs[i],
			label:     labels[i],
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
		insItemIDs := make([]int64, len(insVersions))
		insLabels := make([]string, len(insVersions))
		insDefaults := make([]bool, len(insVersions))
		for i, pv := range insVersions {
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
		for i := 0; i < n; i++ {
			if versionIDs[i] == 0 {
				versionIDs[i] = existingVer[versionCacheKey{itemID: itemIDs[i], label: labels[i]}]
			}
		}
	}

	// 2. Bulk UNNEST upsert media_assets in deterministic rel_path order.
	assetOrder := make([]int, n)
	for i := range assetOrder {
		assetOrder[i] = i
	}
	sort.Slice(assetOrder, func(i, j int) bool {
		return assets[assetOrder[i]].RelPath < assets[assetOrder[j]].RelPath
	})

	orderedVerIDs := make([]int64, n)
	partIdx := make([]int, n)
	relPaths := make([]string, n)
	fileSizes := make([]int64, n)
	mtimes := make([]int64, n)
	fps := make([]string, n)
	containers := make([]string, n)
	durations := make([]int64, n)
	bitrates := make([]int64, n)
	revs := make([]int32, n)
	probeSrcs := make([]string, n)
	sidecarDigests := make([]string, n)
	for outIdx, srcIdx := range assetOrder {
		a := assets[srcIdx]
		orderedVerIDs[outIdx] = versionIDs[srcIdx]
		partIdx[outIdx] = a.Parsed.PartIndex
		relPaths[outIdx] = a.RelPath
		fileSizes[outIdx] = max(a.FileSize, int64(0))
		mtimes[outIdx] = a.MtimeNS
		fps[outIdx] = a.Fingerprint
		container := a.Facts.Container
		if container == "" {
			container = ContainerHint(a.RelPath)
		}
		containers[outIdx] = container
		durations[outIdx] = max(a.Facts.DurationMS, int64(0))
		bitrates[outIdx] = max(a.Facts.BitrateBPS, int64(0))
		rev := a.MediaRevision
		if rev < 1 {
			rev = 1
		}
		revs[outIdx] = rev
		probeSrcs[outIdx] = normalizeProbeSource(a.Facts.ProbeSource)
		sidecarDigests[outIdx] = a.SidecarDigest
	}

	assetIDByPath := make(map[string]int64, n)
	revByPath := make(map[string]int32, n)
	anyExistingAsset := false
	aRows, err := tx.Query(ctx, `
		INSERT INTO media_assets (
			version_id, part_index, library_id, rel_path, file_size, mtime_ns,
			fingerprint, container, duration_ms, bitrate_bps, media_revision, status, probe_source, sidecar_digest, updated_at
		)
		SELECT vid, pi, $1, rp, fs, mt, fp, c, dur, br, rev, 'active', ps, sd, now()
		FROM unnest(
			$2::bigint[], $3::integer[], $4::text[], $5::bigint[], $6::bigint[],
			$7::text[], $8::text[], $9::bigint[], $10::bigint[], $11::integer[], $12::text[], $13::text[]
		) AS u(vid, pi, rp, fs, mt, fp, c, dur, br, rev, ps, sd)
		ON CONFLICT (library_id, rel_path) DO UPDATE SET
			version_id     = EXCLUDED.version_id,
			part_index     = EXCLUDED.part_index,
			file_size      = EXCLUDED.file_size,
			mtime_ns       = EXCLUDED.mtime_ns,
			fingerprint    = EXCLUDED.fingerprint,
			container      = EXCLUDED.container,
			duration_ms    = EXCLUDED.duration_ms,
			bitrate_bps    = EXCLUDED.bitrate_bps,
			media_revision = GREATEST(media_assets.media_revision + 1, EXCLUDED.media_revision),
			index_blob_key = '',
			index_version  = 0,
			status         = 'active',
			probe_source   = EXCLUDED.probe_source,
			sidecar_digest = EXCLUDED.sidecar_digest,
			updated_at     = now()
		RETURNING rel_path, id, media_revision, (xmax = 0)`,
		libraryID, orderedVerIDs, partIdx, relPaths, fileSizes, mtimes,
		fps, containers, durations, bitrates, revs, probeSrcs, sidecarDigests,
	)
	if err != nil {
		return nil, err
	}
	for aRows.Next() {
		var rp string
		var aid int64
		var rev int32
		var inserted bool
		if err := aRows.Scan(&rp, &aid, &rev, &inserted); err != nil {
			aRows.Close()
			return nil, err
		}
		assetIDByPath[rp] = aid
		revByPath[rp] = rev
		if !inserted {
			anyExistingAsset = true
		}
	}
	aRows.Close()
	if err := aRows.Err(); err != nil {
		return nil, err
	}

	// 2.5 - 4. Pipeline playable_segments, media_streams, and media_markers writes
	// in a single tx.SendBatch (1 RTT instead of 3-5 sequential round-trips), and
	// skip redundant DELETE scans when all assets were freshly inserted (xmax = 0).
	pgBatch := &pgx.Batch{}

	type bulkSegRow struct {
		versionID int64
		partIndex int
		assetID   int64
		endMS     int64
	}
	segRows := make([]bulkSegRow, 0, n)
	type segKey struct {
		versionID int64
		partIndex int
	}
	seenSeg := make(map[segKey]struct{}, n)
	for i := 0; i < n; i++ {
		pi := max(partIdx[i], 0)
		k := segKey{versionID: orderedVerIDs[i], partIndex: pi}
		if _, dup := seenSeg[k]; dup {
			continue
		}
		seenSeg[k] = struct{}{}
		segRows = append(segRows, bulkSegRow{
			versionID: orderedVerIDs[i],
			partIndex: pi,
			assetID:   assetIDByPath[relPaths[i]],
			endMS:     max(durations[i], int64(0)),
		})
	}
	sort.Slice(segRows, func(i, j int) bool {
		if segRows[i].versionID != segRows[j].versionID {
			return segRows[i].versionID < segRows[j].versionID
		}
		return segRows[i].partIndex < segRows[j].partIndex
	})
	if len(segRows) > 0 {
		segVerIDs := make([]int64, len(segRows))
		segParts := make([]int, len(segRows))
		segAssetIDs := make([]int64, len(segRows))
		segEnds := make([]int64, len(segRows))
		for i, sr := range segRows {
			segVerIDs[i] = sr.versionID
			segParts[i] = sr.partIndex
			segAssetIDs[i] = sr.assetID
			segEnds[i] = sr.endMS
		}
		pgBatch.Queue(`
			INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms)
			SELECT vid, pi, aid, 0, ems
			FROM unnest($1::bigint[], $2::integer[], $3::bigint[], $4::bigint[]) AS u(vid, pi, aid, ems)
			ON CONFLICT (version_id, part_index) DO UPDATE SET
				asset_id = EXCLUDED.asset_id,
				start_ms = EXCLUDED.start_ms,
				end_ms   = EXCLUDED.end_ms`,
			segVerIDs, segParts, segAssetIDs, segEnds,
		)
	}

	cols, allAssetIDs, anyUpdated := buildBulkMediaStreamColumns(assets, assetIDByPath, revByPath)
	sort.Slice(allAssetIDs, func(i, j int) bool { return allAssetIDs[i] < allAssetIDs[j] })
	needDeleteExisting := anyExistingAsset || anyUpdated
	if needDeleteExisting {
		pgBatch.Queue(`DELETE FROM media_streams WHERE asset_id = ANY($1::bigint[])`, allAssetIDs)
	}
	if len(cols.assetIDs) > 0 {
		pgBatch.Queue(`
			INSERT INTO media_streams (
				asset_id, stream_index, kind, codec, profile, bit_depth, chroma,
				width, height, is_interlaced, color_space, color_transfer, dv_profile, channels,
				channel_layout, sample_rate, language, title, is_default, is_forced, is_external, blob_key
			)
			SELECT aid, idx, k, c, pr, bd, chm, w, h, intl, cs, ct, dv, ch, cl, sr, lang, ttl, def, frc, ext, ''
			FROM unnest(
				$1::bigint[], $2::integer[], $3::text[], $4::text[], $5::text[],
				$6::smallint[], $7::text[], $8::integer[], $9::integer[], $10::boolean[],
				$11::text[], $12::text[], $13::smallint[], $14::smallint[], $15::text[],
				$16::integer[], $17::text[], $18::text[], $19::boolean[], $20::boolean[], $21::boolean[]
			) AS u(aid, idx, k, c, pr, bd, chm, w, h, intl, cs, ct, dv, ch, cl, sr, lang, ttl, def, frc, ext)`,
			cols.assetIDs, cols.indices, cols.kinds, cols.codecs, cols.profiles, cols.bitDepths, cols.chromas,
			cols.widths, cols.heights, cols.interlaced, cols.colorSpaces, cols.colorTransfers, cols.dvProfiles,
			cols.channels, cols.channelLayouts, cols.sampleRates, cols.languages, cols.titles,
			cols.isDefaults, cols.isForced, cols.isExternal,
		)
	}

	chapCols := buildBulkChapterColumns(assets, assetIDByPath)
	if needDeleteExisting {
		pgBatch.Queue(`
			DELETE FROM media_markers
			WHERE asset_id = ANY($1::bigint[]) AND kind = 'chapter' AND source = 'container'`,
			allAssetIDs,
		)
	}
	if len(chapCols.assetIDs) > 0 {
		pgBatch.Queue(`
			INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
			SELECT aid, 'chapter', sms, ems, ttl, 'container'
			FROM unnest($1::bigint[], $2::bigint[], $3::bigint[], $4::text[]) AS u(aid, sms, ems, ttl)
			ON CONFLICT (asset_id, kind, start_ms) DO UPDATE SET
				end_ms = EXCLUDED.end_ms,
				title  = EXCLUDED.title,
				source = EXCLUDED.source`,
			chapCols.assetIDs, chapCols.startMS, chapCols.endMS, chapCols.titles,
		)
	}

	if pgBatch.Len() > 0 {
		br := tx.SendBatch(ctx, pgBatch)
		for i := 0; i < pgBatch.Len(); i++ {
			if _, err := br.Exec(); err != nil {
				_ = br.Close()
				return nil, err
			}
		}
		if err := br.Close(); err != nil {
			return nil, err
		}
	}

	records := make([]UpsertedRecord, n)
	for i, a := range assets {
		records[i] = UpsertedRecord{
			ItemID:        itemIDs[i],
			VersionID:     versionIDs[i],
			AssetID:       assetIDByPath[a.RelPath],
			RelPath:       a.RelPath,
			MediaRevision: revByPath[a.RelPath],
		}
	}
	return records, nil
}

type bulkMediaStreamColumns struct {
	assetIDs       []int64
	indices        []int
	kinds          []string
	codecs         []string
	profiles       []string
	bitDepths      []int16
	chromas        []string
	widths         []int
	heights        []int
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
		seenIdxPos := make(map[int]int, len(a.Facts.Streams))
		maxIdx := -1
		for si, st := range a.Facts.Streams {
			if st.Kind != "video" && st.Kind != "audio" && st.Kind != "subtitle" {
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
				cols.bitDepths[pos] = int16(st.BitDepth)
				cols.chromas[pos] = st.Chroma
				cols.widths[pos] = st.Width
				cols.heights[pos] = st.Height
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
				continue
			}
			seenIdxPos[idx] = len(cols.assetIDs)
			cols.assetIDs = append(cols.assetIDs, aid)
			cols.indices = append(cols.indices, idx)
			cols.kinds = append(cols.kinds, string(st.Kind))
			cols.codecs = append(cols.codecs, codec)
			cols.profiles = append(cols.profiles, st.Profile)
			cols.bitDepths = append(cols.bitDepths, int16(st.BitDepth))
			cols.chromas = append(cols.chromas, st.Chroma)
			cols.widths = append(cols.widths, st.Width)
			cols.heights = append(cols.heights, st.Height)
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
		}
		nextExternalIdx := maxIdx + 1
		for _, subPath := range a.SidecarSubtitles {
			info, ok := ParseSubtitleSidecar(a.RelPath, subPath)
			if !ok {
				continue
			}
			cols.assetIDs = append(cols.assetIDs, aid)
			cols.indices = append(cols.indices, nextExternalIdx)
			cols.kinds = append(cols.kinds, "subtitle")
			cols.codecs = append(cols.codecs, info.Codec)
			cols.profiles = append(cols.profiles, "")
			cols.bitDepths = append(cols.bitDepths, 0)
			cols.chromas = append(cols.chromas, "")
			cols.widths = append(cols.widths, 0)
			cols.heights = append(cols.heights, 0)
			cols.interlaced = append(cols.interlaced, false)
			cols.colorSpaces = append(cols.colorSpaces, "")
			cols.colorTransfers = append(cols.colorTransfers, "")
			cols.dvProfiles = append(cols.dvProfiles, 0)
			cols.channels = append(cols.channels, 0)
			cols.channelLayouts = append(cols.channelLayouts, "")
			cols.sampleRates = append(cols.sampleRates, 0)
			cols.languages = append(cols.languages, info.Language)
			cols.titles = append(cols.titles, info.Title)
			cols.isDefaults = append(cols.isDefaults, info.IsDefault)
			cols.isForced = append(cols.isForced, info.IsForced)
			cols.isExternal = append(cols.isExternal, true)
			nextExternalIdx++
		}
	}
	return cols, allAssetIDs, anyUpdated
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

func buildIngestSearchText(title string, year int16) string {
	if year > 0 {
		return textfold.NormalizeSearchText(title + " " + strconv.Itoa(int(year)))
	}
	return textfold.NormalizeSearchText(title)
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
