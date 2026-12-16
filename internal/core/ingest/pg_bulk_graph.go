package ingest

import (
	"cmp"
	"slices"
	"strings"

	"github.com/moooyo/goby/internal/kernel/probe"
)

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

func normalizeExternalPair(rawProvider, rawID string) (string, string) {
	provider := rawProvider
	if provider != "tmdb" && provider != "imdb" && provider != "tvdb" && provider != "anidb" {
		provider = strings.ToLower(strings.TrimSpace(rawProvider))
	}
	extID := strings.TrimSpace(rawID)
	if provider == "" || extID == "" {
		return "", ""
	}
	if provider == "imdb" {
		extID = strings.ToLower(extID)
	}
	return provider, extID
}

func normalizeExternalIDs(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	return mergeNormalizedExternalIDs(nil, raw)
}

func mergeNormalizedExternalIDs(cur, raw map[string]string) map[string]string {
	for k, v := range raw {
		provider, extID := normalizeExternalPair(k, v)
		if provider == "" {
			continue
		}
		if cur == nil {
			cur = make(map[string]string, len(raw))
		}
		cur[provider] = extID
	}
	return cur
}

func resolveCatalogItemTitle(rawTitle, fallbackTitle, key, rawSort string) (string, string) {
	title := rawTitle
	if title == "" {
		title = fallbackTitle
	}
	if title == "" {
		title = key
	}
	sortTitle := strings.TrimSpace(rawSort)
	if sortTitle == "" {
		sortTitle = strings.TrimSpace(makeSortTitle(title))
	}
	return title, sortTitle
}

// buildIngestBatchGraph constructs the complete, deduplicated, deterministically
// sorted persistence graph for any IngestBatch (flat movies, TV episodes with or
// without seasons, music albums/tracks, multi-episode files, multi-part files,
// multi-version items, external IDs, streams, and chapters).
func buildIngestBatchGraph(assets []ScannedAsset) ingestBatchGraph {
	if len(assets) == 0 {
		return ingestBatchGraph{}
	}

	// Sort an index permutation instead of copying ScannedAsset structs by value
	// to establish deterministic canonical order and prevent cross-transaction lock inversion.
	order := make([]int, len(assets))
	alreadySorted := true
	for i := range assets {
		order[i] = i
		if i > 0 && alreadySorted {
			prev, cur := &assets[i-1], &assets[i]
			if prev.Parsed.CanonicalKey > cur.Parsed.CanonicalKey ||
				(prev.Parsed.CanonicalKey == cur.Parsed.CanonicalKey && prev.RelPath > cur.RelPath) {
				alreadySorted = false
			}
		}
	}
	if !alreadySorted {
		slices.SortFunc(order, func(i, j int) int {
			if c := strings.Compare(assets[i].Parsed.CanonicalKey, assets[j].Parsed.CanonicalKey); c != 0 {
				return c
			}
			return strings.Compare(assets[i].RelPath, assets[j].RelPath)
		})
	}

	itemsByKey := make(map[string]bulkCatalogItem, len(assets))
	itemHasExplicitTitle := make(map[string]bool, len(assets))
	orderingSpecsByKey := make(map[orderingSpecKey]bulkOrderingSpec, len(assets))
	var extByKey map[string]map[string]string
	physByPath := make(map[string]int, len(assets))
	physList := make([]bulkPhysicalAsset, 0, len(assets))
	entries := make([]bulkLogicalEntry, 0, len(assets))

	addItem := func(level catalogItemLevel, kind, key, rawTitle, fallbackTitle, rawSort string, explicitTitle bool, year int16) {
		if existing, ok := itemsByKey[key]; ok {
			changed := false
			if !itemHasExplicitTitle[key] && explicitTitle {
				existing.Title, existing.SortTitle = resolveCatalogItemTitle(rawTitle, fallbackTitle, key, rawSort)
				itemHasExplicitTitle[key] = true
				changed = true
			}
			if existing.ReleaseYear == 0 && year > 0 {
				existing.ReleaseYear = year
				changed = true
			}
			if changed {
				itemsByKey[key] = existing
			}
			return
		}
		title, sortTitle := resolveCatalogItemTitle(rawTitle, fallbackTitle, key, rawSort)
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
		if len(raw) == 0 {
			return
		}
		if extByKey == nil {
			extByKey = make(map[string]map[string]string)
		}
		merged := mergeNormalizedExternalIDs(extByKey[targetKey], raw)
		if len(merged) > 0 {
			extByKey[targetKey] = merged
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
				if _, exists := itemsByKey[p.SeasonCanonicalKey]; !exists || (!itemHasExplicitTitle[p.SeasonCanonicalKey] && p.SeasonTitle != "") {
					seasonFallback := ""
					if p.SeasonTitle == "" {
						seasonFallback = formatSeasonTitle(p.SeasonNumber)
					}
					addItem(
						catalogLevelSub, ItemKindSeason, p.SeasonCanonicalKey,
						p.SeasonTitle, seasonFallback, formatSeasonSortTitle(p.SeasonNumber), p.SeasonTitle != "", 0,
					)
				}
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

	for _, idx := range order {
		asset := assets[idx]
		label := asset.Parsed.VersionLabel
		if label == "" {
			label = DefaultVersionLabel
		}

		if span := MultiEpisodeSpan(asset.Parsed); span > 1 {
			epSlices := ComputeMultiEpisodeSlices(asset.Facts.DurationMS, asset.Facts.Chapters, span)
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
					SegmentStartMS: epSlices[i].StartMS,
					SegmentEndMS:   epSlices[i].EndMS,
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
	slices.SortFunc(items, func(a, b bulkCatalogItem) int {
		return cmp.Or(cmp.Compare(a.Level, b.Level), strings.Compare(a.CanonicalKey, b.CanonicalKey))
	})

	orderingSpecs := make([]bulkOrderingSpec, 0, len(orderingSpecsByKey))
	for _, spec := range orderingSpecsByKey {
		orderingSpecs = append(orderingSpecs, spec)
	}
	slices.SortFunc(orderingSpecs, func(a, b bulkOrderingSpec) int {
		return cmp.Or(strings.Compare(a.ItemKey, b.ItemKey), strings.Compare(a.Scheme, b.Scheme))
	})

	slices.SortFunc(physList, func(a, b bulkPhysicalAsset) int {
		return strings.Compare(a.Asset.RelPath, b.Asset.RelPath)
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
	idBacking := make([]int64, 0, len(specs)*2)
	for _, spec := range specs {
		itemID := itemIDByKey[spec.ItemKey]
		if itemID <= 0 {
			continue
		}
		var parentPtr, seriesPtr *int64
		if spec.ParentKey != "" {
			if pid := itemIDByKey[spec.ParentKey]; pid > 0 {
				idBacking = append(idBacking, pid)
				parentPtr = &idBacking[len(idBacking)-1]
			}
		}
		if spec.SeriesKey != "" {
			if sid := itemIDByKey[spec.SeriesKey]; sid > 0 {
				idBacking = append(idBacking, sid)
				seriesPtr = &idBacking[len(idBacking)-1]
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
	slices.SortFunc(out, func(a, b bulkCatalogOrdering) int {
		return cmp.Or(cmp.Compare(a.ItemID, b.ItemID), strings.Compare(a.Scheme, b.Scheme))
	})
	return out
}

func mergeExternalIDsByItem(dst map[int64]map[string]string, itemID int64, raw map[string]string) map[int64]map[string]string {
	if itemID <= 0 || len(raw) == 0 {
		return dst
	}
	var cur map[string]string
	if dst != nil {
		cur = dst[itemID]
	}
	merged := mergeNormalizedExternalIDs(cur, raw)
	if len(merged) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[int64]map[string]string)
	}
	dst[itemID] = merged
	return dst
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
	slices.SortFunc(segs, func(a, b bulkPlayableSegment) int {
		return cmp.Or(cmp.Compare(a.VersionID, b.VersionID), cmp.Compare(a.PartIndex, b.PartIndex))
	})
	return segs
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
	dvBLCompatIDs  []int16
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

func (cols *bulkMediaStreamColumns) reserve(n int) {
	if n <= 0 {
		return
	}
	cols.assetIDs = make([]int64, 0, n)
	cols.indices = make([]int, 0, n)
	cols.kinds = make([]string, 0, n)
	cols.codecs = make([]string, 0, n)
	cols.profiles = make([]string, 0, n)
	cols.codecLevels = make([]int, 0, n)
	cols.bitDepths = make([]int16, 0, n)
	cols.chromas = make([]string, 0, n)
	cols.widths = make([]int, 0, n)
	cols.heights = make([]int, 0, n)
	cols.bitrates = make([]int64, 0, n)
	cols.frameRates = make([]float32, 0, n)
	cols.interlaced = make([]bool, 0, n)
	cols.colorSpaces = make([]string, 0, n)
	cols.colorTransfers = make([]string, 0, n)
	cols.dvProfiles = make([]int16, 0, n)
	cols.dvBLCompatIDs = make([]int16, 0, n)
	cols.channels = make([]int16, 0, n)
	cols.channelLayouts = make([]string, 0, n)
	cols.sampleRates = make([]int, 0, n)
	cols.languages = make([]string, 0, n)
	cols.titles = make([]string, 0, n)
	cols.isDefaults = make([]bool, 0, n)
	cols.isForced = make([]bool, 0, n)
	cols.isExternal = make([]bool, 0, n)
	cols.blobKeys = make([]string, 0, n)
}

func (cols *bulkMediaStreamColumns) appendRow(
	assetID int64,
	idx int,
	st *probe.StreamFacts,
	codec string,
	isExternal bool,
	blobKey string,
) {
	cols.assetIDs = append(cols.assetIDs, assetID)
	cols.indices = append(cols.indices, idx)
	cols.kinds = append(cols.kinds, st.Kind)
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
	cols.dvBLCompatIDs = append(cols.dvBLCompatIDs, int16(st.DVBLCompatID))
	cols.channels = append(cols.channels, int16(st.Channels))
	cols.channelLayouts = append(cols.channelLayouts, st.ChannelLayout)
	cols.sampleRates = append(cols.sampleRates, st.SampleRate)
	cols.languages = append(cols.languages, st.Language)
	cols.titles = append(cols.titles, st.Title)
	cols.isDefaults = append(cols.isDefaults, st.IsDefault)
	cols.isForced = append(cols.isForced, st.IsForced)
	cols.isExternal = append(cols.isExternal, isExternal)
	cols.blobKeys = append(cols.blobKeys, blobKey)
}

func (cols *bulkMediaStreamColumns) setEmbeddedAt(pos int, st *probe.StreamFacts, codec string) {
	cols.kinds[pos] = st.Kind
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
	cols.dvBLCompatIDs[pos] = int16(st.DVBLCompatID)
	cols.channels[pos] = int16(st.Channels)
	cols.channelLayouts[pos] = st.ChannelLayout
	cols.sampleRates[pos] = st.SampleRate
	cols.languages[pos] = st.Language
	cols.titles[pos] = st.Title
	cols.isDefaults[pos] = st.IsDefault
	cols.isForced[pos] = st.IsForced
	cols.isExternal[pos] = false
	cols.blobKeys[pos] = ""
}

func (cols *bulkMediaStreamColumns) appendEmbeddedStreams(assetID int64, streams []probe.StreamFacts) int {
	if len(streams) == 0 {
		return -1
	}
	basePos := len(cols.assetIDs)
	var seenIdxPos map[int]int
	maxIdx := -1
	for si := range streams {
		st := &streams[si]
		if st.Kind != probe.KindVideo && st.Kind != probe.KindAudio && st.Kind != probe.KindSubtitle {
			continue
		}
		idx := st.Index
		if idx < 0 {
			idx = si
		}
		codec := st.Codec
		if codec == "" {
			codec = "unknown"
		}

		// Fast path: stream indices are normally strictly ascending (0, 1, 2, ...),
		// so idx > maxIdx guarantees uniqueness without allocating a per-asset map.
		dupPos := -1
		if idx <= maxIdx {
			if seenIdxPos == nil {
				seenIdxPos = make(map[int]int, len(streams))
				for p := basePos; p < len(cols.assetIDs); p++ {
					seenIdxPos[cols.indices[p]] = p
				}
			}
			if pos, dup := seenIdxPos[idx]; dup {
				dupPos = pos
			}
		} else {
			maxIdx = idx
		}

		if dupPos >= 0 {
			cols.setEmbeddedAt(dupPos, st, codec)
			continue
		}
		if seenIdxPos != nil {
			seenIdxPos[idx] = len(cols.assetIDs)
		}
		cols.appendRow(assetID, idx, st, codec, false, "")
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
	st := probe.StreamFacts{
		Kind:      kind,
		Language:  language,
		Title:     title,
		IsDefault: isDefault,
		IsForced:  isForced,
	}
	cols.appendRow(assetID, idx, &st, codec, true, blobKey)
}

func (cols *bulkMediaStreamColumns) appendAssetStreams(aid int64, a *ScannedAsset) {
	if len(a.Facts.Streams) == 0 && len(a.SidecarSubtitles) == 0 {
		return
	}
	maxIdx := cols.appendEmbeddedStreams(aid, a.Facts.Streams)
	nextExternalIdx := maxIdx + 1
	cleanMedia := normalizeRelPath(a.RelPath)
	for _, subPath := range a.SidecarSubtitles {
		info, ok := parseSubtitleSidecarClean(cleanMedia, normalizeRelPath(subPath))
		if !ok {
			continue
		}
		cols.appendExternalStream(aid, nextExternalIdx, "subtitle", info.Codec, info.Language, info.Title, info.IsDefault, info.IsForced, "")
		nextExternalIdx++
	}
}

func buildBulkMediaStreamColumnsIter(
	n int,
	get func(i int) (assetID int64, asset *ScannedAsset),
) bulkMediaStreamColumns {
	var cols bulkMediaStreamColumns
	totalEst := 0
	for i := 0; i < n; i++ {
		_, a := get(i)
		totalEst += len(a.Facts.Streams) + len(a.SidecarSubtitles)
	}
	if totalEst == 0 {
		return cols
	}
	cols.reserve(totalEst)
	for i := 0; i < n; i++ {
		aid, a := get(i)
		cols.appendAssetStreams(aid, a)
	}
	return cols
}

func buildBulkMediaStreamColumns(
	assets []ScannedAsset,
	assetIDByPath map[string]int64,
	revByPath map[string]int32,
) (bulkMediaStreamColumns, []int64, bool) {
	allAssetIDs := make([]int64, len(assets))
	anyUpdated := false
	for i := range assets {
		rp := assets[i].RelPath
		allAssetIDs[i] = assetIDByPath[rp]
		if revByPath[rp] > 1 {
			anyUpdated = true
		}
	}
	cols := buildBulkMediaStreamColumnsIter(len(assets), func(i int) (int64, *ScannedAsset) {
		return allAssetIDs[i], &assets[i]
	})
	return cols, allAssetIDs, anyUpdated
}

func buildBulkMediaStreamColumnsFromPhysical(
	physicalAssets []bulkPhysicalAsset,
	assetIDByPath map[string]int64,
) bulkMediaStreamColumns {
	return buildBulkMediaStreamColumnsIter(len(physicalAssets), func(i int) (int64, *ScannedAsset) {
		a := &physicalAssets[i].Asset
		return assetIDByPath[a.RelPath], a
	})
}

func buildProbedMediaStreamColumns(
	assetID int64,
	streams []probe.StreamFacts,
	externalStreams []preservedExternalStream,
) bulkMediaStreamColumns {
	var cols bulkMediaStreamColumns
	cols.reserve(len(streams) + len(externalStreams))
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

func buildBulkChapterColumnsIter(
	n int,
	get func(i int) (assetID int64, chapters []probe.ChapterFacts),
) bulkChapterColumns {
	totalChaps := 0
	for i := 0; i < n; i++ {
		_, chs := get(i)
		totalChaps += len(chs)
	}
	if totalChaps == 0 {
		return bulkChapterColumns{}
	}

	// Fast path: assets are ordered by ascending assetID and chapters per asset
	// have strictly ascending startMS (the common case for probed containers).
	cols := bulkChapterColumns{
		assetIDs: make([]int64, 0, totalChaps),
		startMS:  make([]int64, 0, totalChaps),
		endMS:    make([]int64, 0, totalChaps),
		titles:   make([]string, 0, totalChaps),
	}
	var lastAID int64 = -1
	var lastStart int64 = -1
	inOrder := true

	for i := 0; i < n; i++ {
		aid, chs := get(i)
		if len(chs) == 0 || aid <= 0 {
			continue
		}
		if aid < lastAID {
			inOrder = false
			break
		}
		if aid != lastAID {
			lastAID = aid
			lastStart = -1
		}
		for _, ch := range chs {
			s := max(ch.StartMS, int64(0))
			if s <= lastStart {
				inOrder = false
				break
			}
			lastStart = s
			e := max(ch.EndMS, s)
			cols.assetIDs = append(cols.assetIDs, aid)
			cols.startMS = append(cols.startMS, s)
			cols.endMS = append(cols.endMS, e)
			cols.titles = append(cols.titles, ch.Title)
		}
		if !inOrder {
			break
		}
	}
	if inOrder {
		return cols
	}

	// Slow path: deduplicate by (assetID, startMS) (last-write-wins) and sort.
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
	rows := make([]chapRow, 0, totalChaps)
	seen := make(map[chapKey]int, totalChaps)
	for i := 0; i < n; i++ {
		aid, chs := get(i)
		if len(chs) == 0 || aid <= 0 {
			continue
		}
		for _, ch := range chs {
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
	slices.SortFunc(rows, func(a, b chapRow) int {
		return cmp.Or(cmp.Compare(a.assetID, b.assetID), cmp.Compare(a.startMS, b.startMS))
	})
	cols = bulkChapterColumns{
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

func buildBulkChapterColumnsForAsset(assetID int64, chapters []probe.ChapterFacts) bulkChapterColumns {
	if assetID <= 0 || len(chapters) == 0 {
		return bulkChapterColumns{}
	}
	return buildBulkChapterColumnsIter(1, func(int) (int64, []probe.ChapterFacts) {
		return assetID, chapters
	})
}

func buildBulkChapterColumns(assets []ScannedAsset, assetIDByPath map[string]int64) bulkChapterColumns {
	return buildBulkChapterColumnsIter(len(assets), func(i int) (int64, []probe.ChapterFacts) {
		return assetIDByPath[assets[i].RelPath], assets[i].Facts.Chapters
	})
}

func buildBulkChapterColumnsFromPhysical(physicalAssets []bulkPhysicalAsset, assetIDByPath map[string]int64) bulkChapterColumns {
	return buildBulkChapterColumnsIter(len(physicalAssets), func(i int) (int64, []probe.ChapterFacts) {
		a := &physicalAssets[i].Asset
		return assetIDByPath[a.RelPath], a.Facts.Chapters
	})
}

func dedupSorted[T cmp.Ordered](raw []T, keep func(T) bool) []T {
	if len(raw) == 0 {
		return nil
	}
	out := make([]T, 0, len(raw))
	for _, v := range raw {
		if keep(v) {
			out = append(out, v)
		}
	}
	if len(out) <= 1 {
		return out
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func dedupSortedNonEmptyStrings(raw []string) []string {
	return dedupSorted(raw, func(s string) bool { return s != "" })
}

func dedupSortedPositiveIDs(raw []int64) []int64 {
	return dedupSorted(raw, func(id int64) bool { return id > 0 })
}
