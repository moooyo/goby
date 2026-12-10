package catalog

import (
	"context"
	"maps"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

const (
	// DefaultMaxMemoryBytes is the default unified CQRS RAM budget across all four pools:
	// LibraryShard Core, LibraryShard Search, UserStateCache, and DetailCache (256 MiB).
	DefaultMaxMemoryBytes int64 = 256 << 20
	// DefaultMaxCachedUsers is the default active-user LRU capacity (explicitly beyond 4,096).
	DefaultMaxCachedUsers int = 16384
	// maxPatchItems is the upper bound on item count for a single incremental ApplyDelta call.
	maxPatchItems int = 64
	// maxDeltaOverlay is the cumulative delta threshold triggering automatic compactShard.
	maxDeltaOverlay int = 256
	// maxDeltaOverlayBytes is the overlay RAM threshold triggering automatic compactShard.
	maxDeltaOverlayBytes int64 = 256 << 10
	// maxFuzzyCandidates bounds candidate Levenshtein evaluations on typo-tolerant fallback search.
	maxFuzzyCandidates int = 256
	// maxFuzzyGramPostings skips ultra-high-frequency bigrams (e.g. "th", "in", "er") in fuzzy search.
	maxFuzzyGramPostings int = 4096
	// maxFuzzyAccumEntries caps the candidate frequency map in fuzzy search.
	maxFuzzyAccumEntries int = 4096
)

// IndexConfig configures memory and user-cache budgets for the sharded CQRS Index.
type IndexConfig struct {
	MaxMemoryBytes int64
	MaxCachedUsers int
}

// IndexStats reports live operational metrics for the sharded CQRS Index,
// covering all four unified memory pools (Core, Search, UserState, DetailCache).
type IndexStats struct {
	LoadedShards      int
	CoreOnlyShards    int
	DegradedShards    int
	TotalItems        int
	MemoryBytes       int64
	SearchMemoryBytes int64
	UserStateBytes    int64
	DetailCacheBytes  int64
	TotalMemoryBytes  int64
	MaxMemoryBytes    int64
	CachedUsers       int
	PatchCount        int64
	RebuildCount      int64
}

// DefaultIndexConfig returns production defaults for Index.
func DefaultIndexConfig() IndexConfig {
	return IndexConfig{
		MaxMemoryBytes: DefaultMaxMemoryBytes,
		MaxCachedUsers: DefaultMaxCachedUsers,
	}
}

// eulerInterval represents the half-open DFS Euler-Tour leaf interval [tin, tout)
// for a container item (series, season, or album).
type eulerInterval struct {
	tin  int32
	tout int32
}

const (
	kindCodeMovie uint8 = iota
	kindCodeSeries
	kindCodeSeason
	kindCodeEpisode
	kindCodeAlbum
	kindCodeTrack
	kindCodeOther
	kindCodeCustom
	kindCountSlots = 8
)

var canonicalKinds = [7]ItemKind{
	KindMovie,
	KindSeries,
	KindSeason,
	KindEpisode,
	KindAlbum,
	KindTrack,
	KindOther,
}

func kindCodeFor(k ItemKind) uint8 {
	switch k {
	case KindMovie:
		return kindCodeMovie
	case KindSeries:
		return kindCodeSeries
	case KindSeason:
		return kindCodeSeason
	case KindEpisode:
		return kindCodeEpisode
	case KindAlbum:
		return kindCodeAlbum
	case KindTrack:
		return kindCodeTrack
	case KindOther:
		return kindCodeOther
	default:
		return kindCodeCustom
	}
}

func kindSlot(k ItemKind) int {
	return int(kindCodeFor(k))
}

// compactItem is a pointer-free (noscan) 128-byte item record stored inside baseShard.
// All variable-length text is packed into base.arena (stringArena), reducing GC pointers
// from ~10 per item to 0 per item.
type compactItem struct {
	id              int64
	addedAtUnix     int64
	durationMS      int64
	seriesID        int64
	parentID        int64
	title           arenaSpan
	sortTitle       arenaSpan
	originalTitle   arenaSpan
	premiereDate    arenaSpan
	posterBlobKey   arenaSpan
	backdropBlobKey arenaSpan
	normTitle       arenaSpan
	normOrigTitle   arenaSpan
	groupNum        int32
	itemNum         int32
	communityRating float32
	tagOff          uint32
	tagLen          uint16
	releaseYear     int16
	parentalRating  int16
	kindCode        uint8
	_               uint8
}

// baseShard is a strictly immutable, pointer-free CQRS base snapshot for a single library.
// Incremental ApplyDelta calls NEVER copy or mutate baseShard; they record changes into a
// small shardDeltaOverlay until automatic compaction builds a fresh baseShard.
type baseShard struct {
	arena       stringArena
	items       []compactItem
	tagSpans    []arenaSpan
	customKinds map[int32]arenaSpan // nil unless non-canonical ItemKind is present
	byID        int64Int32Map
	kindCounts  [kindCountSlots]int

	// Compact pre-sorted index slices (4 bytes per entry).
	bySortTitle      []int32
	byAddedDesc      []int32
	byPremiereDesc   []int32
	premiereNonEmpty int
	byRatingDesc     []int32
	ratingNonZero    int

	// Tree adjacency (CSR) and Euler-Tour intervals (pointer-free flat tables).
	seriesIndices    []int32
	seasonsBySeries  csrInt32Index
	episodesByParent csrInt32Index
	episodesBySeries csrInt32Index
	tracksByAlbum    csrInt32Index
	eulerByID        int64EulerMap
	leafItemIDs      []int64
	leafItemIdx      []int32
	leafPosByID      int64Int32Map

	// Search Tier CSR (nil when Search Tier has been shed).
	searchIdx *ngramCSR
}

// deltaItem is an immutable record stored in shardDeltaOverlay for an upserted item.
type deltaItem struct {
	summary   ItemSummary
	normTitle string
	normOrig  string
	kindCode  uint8
}

// shardDeltaOverlay is a small, immutable, readable overlay placed on top of an
// immutable baseShard. It eliminates O(N) base.items / sorted-slice copies and
// unbounded stringArena.delta / tagSpans growth on incremental ApplyDelta updates.
type shardDeltaOverlay struct {
	upserts       map[int64]*deltaItem
	hiddenBasePos map[int32]struct{} // base positions overridden by upserts or deleted
	deletedIDs    map[int64]struct{} // base itemIDs explicitly removed

	// Pre-sorted slices over upserts (at most maxDeltaOverlay entries).
	bySortTitle      []*deltaItem
	byAddedDesc      []*deltaItem
	byPremiereDesc   []*deltaItem
	premiereNonEmpty int
	byRatingDesc     []*deltaItem
	ratingNonZero    int

	// Exact count deltas so totalItems and kindCount remain O(1).
	totalDelta      int
	kindCountsDelta [kindCountSlots]int

	// Incremental hierarchy overlay: populated only for containers affected by
	// hierarchical add/remove/re-link operations.
	hierarchyDirty   bool
	affectedSeries   map[int64]struct{}
	affectedSeasons  map[int64]struct{}
	affectedAlbums   map[int64]struct{}
	seasonsBySeries  map[int64][]itemRef
	episodesByParent map[int64][]itemRef
	episodesBySeries map[int64][]itemRef
	tracksByAlbum    map[int64][]itemRef

	opsCount  int
	coreBytes int64
}

// itemRef addresses a live item inside a libraryShard without heap allocation:
// either directly in sh.base.items[basePos] (delta == nil, basePos >= 0) or
// in sh.delta.upserts (delta != nil, basePos == -1).
type itemRef struct {
	basePos int32
	delta   *deltaItem
}

func baseRef(pos int32) itemRef {
	return itemRef{basePos: pos}
}

func deltaRef(di *deltaItem) itemRef {
	return itemRef{basePos: -1, delta: di}
}

// libraryShard is an immutable copy-on-write CQRS snapshot for a single library,
// combining an immutable baseShard with an optional compact shardDeltaOverlay.
type libraryShard struct {
	generation     uint64
	baseGen        uint64
	library        LibraryView
	degraded       bool
	searchDegraded bool
	coreBytes      int64
	searchBytes    int64
	estimatedBytes int64
	lastAccessUnix atomic.Int64

	base  *baseShard
	delta *shardDeltaOverlay
}

func cloneShardShell(old *libraryShard) *libraryShard {
	next := &libraryShard{
		generation:     old.generation,
		baseGen:        old.baseGen,
		library:        old.library,
		degraded:       old.degraded,
		searchDegraded: old.searchDegraded,
		coreBytes:      old.coreBytes,
		searchBytes:    old.searchBytes,
		estimatedBytes: old.estimatedBytes,
		base:           old.base,
		delta:          old.delta,
	}
	next.lastAccessUnix.Store(old.lastAccessUnix.Load())
	return next
}

// dropSearchTier detaches the Search Tier (ngramCSR) without mutating any shared
// baseShard so GC can reclaim Search RAM cleanly.
func (sh *libraryShard) dropSearchTier() {
	if sh.base != nil && sh.base.searchIdx != nil {
		baseCopy := *sh.base
		baseCopy.searchIdx = nil
		sh.base = &baseCopy
	}
	sh.searchDegraded = true
	sh.searchBytes = 0
	sh.estimatedBytes = sh.coreBytes
}

func (sh *libraryShard) totalItems() int {
	if sh == nil || sh.degraded || sh.base == nil {
		return 0
	}
	n := len(sh.base.items)
	if sh.delta != nil {
		n += sh.delta.totalDelta
	}
	return n
}

func (sh *libraryShard) kindCount(k ItemKind) (int, bool) {
	slot := kindSlot(k)
	if slot >= 7 {
		return 0, false
	}
	if sh == nil || sh.base == nil {
		return 0, true
	}
	c := sh.base.kindCounts[slot]
	if sh.delta != nil {
		c += sh.delta.kindCountsDelta[slot]
	}
	return c, true
}

func (sh *libraryShard) baseItemKind(pos int32) ItemKind {
	c := sh.base.items[pos].kindCode
	if c < 7 {
		return canonicalKinds[c]
	}
	if sh.base.customKinds != nil {
		if sp, ok := sh.base.customKinds[pos]; ok {
			return ItemKind(sh.base.arena.Get(sp))
		}
	}
	return ""
}

func (sh *libraryShard) baseItemTitle(pos int32) string {
	return sh.base.arena.Get(sh.base.items[pos].title)
}

func (sh *libraryShard) baseItemSortTitle(pos int32) string {
	return sh.base.arena.Get(sh.base.items[pos].sortTitle)
}

func (sh *libraryShard) baseItemOriginalTitle(pos int32) string {
	return sh.base.arena.Get(sh.base.items[pos].originalTitle)
}

func (sh *libraryShard) baseItemPremiereDate(pos int32) string {
	return sh.base.arena.Get(sh.base.items[pos].premiereDate)
}

func (sh *libraryShard) baseItemNormTitle(pos int32) string {
	return sh.base.arena.Get(sh.base.items[pos].normTitle)
}

func (sh *libraryShard) baseItemNormOrigTitle(pos int32) string {
	return sh.base.arena.Get(sh.base.items[pos].normOrigTitle)
}

func (sh *libraryShard) lookupItem(itemID int64) (itemRef, bool) {
	if sh == nil || sh.degraded || sh.base == nil {
		return itemRef{basePos: -1}, false
	}
	if sh.delta != nil {
		if di, ok := sh.delta.upserts[itemID]; ok {
			return deltaRef(di), true
		}
		if _, del := sh.delta.deletedIDs[itemID]; del {
			return itemRef{basePos: -1}, false
		}
	}
	if pos, ok := sh.base.byID.Get(itemID); ok {
		return baseRef(pos), true
	}
	return itemRef{basePos: -1}, false
}

// resolveBasePos maps a base item index to its live itemRef, returning false if
// the item was removed in sh.delta.
func (sh *libraryShard) resolveBasePos(basePos int32) (itemRef, bool) {
	if sh.delta != nil {
		if _, hidden := sh.delta.hiddenBasePos[basePos]; hidden {
			id := sh.base.items[basePos].id
			if di, ok := sh.delta.upserts[id]; ok {
				return deltaRef(di), true
			}
			return itemRef{basePos: -1}, false
		}
	}
	return baseRef(basePos), true
}

// locateItem returns coordinates of itemID within sh for O(1) per-library bitset updates.
func (sh *libraryShard) locateItem(itemID int64) (itemLocation, bool) {
	if sh == nil || sh.degraded || sh.base == nil {
		return itemLocation{basePos: -1, leafPos: -1}, false
	}
	if sh.delta != nil {
		if di, ok := sh.delta.upserts[itemID]; ok {
			basePos := int32(-1)
			leafPos := int32(-1)
			if bp, inBase := sh.base.byID.Get(itemID); inBase {
				basePos = bp
				if lp, isLeaf := sh.base.leafPosByID.Get(itemID); isLeaf {
					leafPos = lp
				}
			}
			var sid int64
			if di.kindCode == kindCodeEpisode {
				sid = di.summary.SeriesID
			}
			return itemLocation{
				found:     true,
				libraryID: sh.library.ID,
				baseGen:   sh.baseGen,
				basePos:   basePos,
				leafPos:   leafPos,
				seriesID:  sid,
			}, true
		}
		if _, del := sh.delta.deletedIDs[itemID]; del {
			return itemLocation{basePos: -1, leafPos: -1}, false
		}
	}
	if pos, ok := sh.base.byID.Get(itemID); ok {
		leafPos := int32(-1)
		if lp, isLeaf := sh.base.leafPosByID.Get(itemID); isLeaf {
			leafPos = lp
		}
		var sid int64
		if sh.base.items[pos].kindCode == kindCodeEpisode {
			sid = sh.base.items[pos].seriesID
		}
		return itemLocation{
			found:     true,
			libraryID: sh.library.ID,
			baseGen:   sh.baseGen,
			basePos:   pos,
			leafPos:   leafPos,
			seriesID:  sid,
		}, true
	}
	return itemLocation{basePos: -1, leafPos: -1}, false
}

func (sh *libraryShard) refID(ref itemRef) int64 {
	if ref.delta != nil {
		return ref.delta.summary.ID
	}
	return sh.base.items[ref.basePos].id
}

func (sh *libraryShard) refKind(ref itemRef) ItemKind {
	if ref.delta != nil {
		return ref.delta.summary.Kind
	}
	return sh.baseItemKind(ref.basePos)
}

func (sh *libraryShard) refKindCode(ref itemRef) uint8 {
	if ref.delta != nil {
		return ref.delta.kindCode
	}
	return sh.base.items[ref.basePos].kindCode
}

func (sh *libraryShard) refSortTitle(ref itemRef) string {
	if ref.delta != nil {
		return ref.delta.summary.SortTitle
	}
	return sh.baseItemSortTitle(ref.basePos)
}

func (sh *libraryShard) refAddedAt(ref itemRef) int64 {
	if ref.delta != nil {
		return ref.delta.summary.AddedAtUnix
	}
	return sh.base.items[ref.basePos].addedAtUnix
}

func (sh *libraryShard) refPremiereDate(ref itemRef) string {
	if ref.delta != nil {
		return ref.delta.summary.PremiereDate
	}
	return sh.baseItemPremiereDate(ref.basePos)
}

func (sh *libraryShard) refReleaseYear(ref itemRef) int16 {
	if ref.delta != nil {
		return ref.delta.summary.ReleaseYear
	}
	return sh.base.items[ref.basePos].releaseYear
}

func (sh *libraryShard) refCommunityRating(ref itemRef) float32 {
	if ref.delta != nil {
		return ref.delta.summary.CommunityRating
	}
	return sh.base.items[ref.basePos].communityRating
}

func (sh *libraryShard) refSeriesID(ref itemRef) int64 {
	if ref.delta != nil {
		return ref.delta.summary.SeriesID
	}
	return sh.base.items[ref.basePos].seriesID
}

func (sh *libraryShard) refParentID(ref itemRef) int64 {
	if ref.delta != nil {
		return ref.delta.summary.ParentID
	}
	return sh.base.items[ref.basePos].parentID
}

func (sh *libraryShard) refGroupNum(ref itemRef) int32 {
	if ref.delta != nil {
		return ref.delta.summary.GroupNum
	}
	return sh.base.items[ref.basePos].groupNum
}

func (sh *libraryShard) refItemNum(ref itemRef) int32 {
	if ref.delta != nil {
		return ref.delta.summary.ItemNum
	}
	return sh.base.items[ref.basePos].itemNum
}

func (sh *libraryShard) materializeRef(ref itemRef) ItemSummary {
	if ref.delta != nil {
		cp := ref.delta.summary
		if len(cp.Tags) > 0 {
			cp.Tags = append([]string(nil), cp.Tags...)
		}
		return cp
	}
	return sh.materializeBaseItem(ref.basePos)
}

func (sh *libraryShard) materializeBaseItem(pos int32) ItemSummary {
	it := &sh.base.items[pos]
	var tags []string
	if it.tagLen > 0 {
		tags = make([]string, it.tagLen)
		base := int(it.tagOff)
		for i := 0; i < int(it.tagLen); i++ {
			tags[i] = sh.base.arena.Get(sh.base.tagSpans[base+i])
		}
	}
	return ItemSummary{
		ID:              it.id,
		LibraryID:       sh.library.ID,
		Kind:            sh.baseItemKind(pos),
		Title:           sh.base.arena.Get(it.title),
		SortTitle:       sh.base.arena.Get(it.sortTitle),
		OriginalTitle:   sh.base.arena.Get(it.originalTitle),
		ReleaseYear:     it.releaseYear,
		PremiereDate:    sh.base.arena.Get(it.premiereDate),
		ParentalRating:  it.parentalRating,
		CommunityRating: it.communityRating,
		AddedAtUnix:     it.addedAtUnix,
		PosterBlobKey:   sh.base.arena.Get(it.posterBlobKey),
		BackdropBlobKey: sh.base.arena.Get(it.backdropBlobKey),
		DurationMS:      it.durationMS,
		SeriesID:        it.seriesID,
		ParentID:        it.parentID,
		GroupNum:        it.groupNum,
		ItemNum:         it.itemNum,
		Tags:            tags,
	}
}

// allowsRef evaluates UserAccess against either a compact baseItem or a deltaItem
// without materializing an ItemSummary or allocating a tag slice.
func (sh *libraryShard) allowsRef(access UserAccess, ref itemRef) bool {
	if ref.delta != nil {
		return access.AllowsItem(&ref.delta.summary)
	}
	return allowsCompactItem(access, sh, ref.basePos)
}

// allowsCompactItem evaluates UserAccess directly against a compactItem in sh.base
// without materializing an ItemSummary or allocating a tag slice.
func allowsCompactItem(access UserAccess, sh *libraryShard, pos int32) bool {
	if !access.AllowsLibrary(sh.library.ID) {
		return false
	}
	it := &sh.base.items[pos]
	if access.MaxParentalRating != nil && it.parentalRating > *access.MaxParentalRating {
		return false
	}
	if len(access.BlockedTags) > 0 && it.tagLen > 0 {
		base := int(it.tagOff)
		for i := 0; i < int(it.tagLen); i++ {
			tag := strings.TrimSpace(sh.base.arena.Get(sh.base.tagSpans[base+i]))
			if tag == "" {
				continue
			}
			for _, blocked := range access.BlockedTags {
				b := strings.TrimSpace(blocked)
				if b != "" && strings.EqualFold(tag, b) {
					return false
				}
			}
		}
	}
	return true
}

// baseSortedIndexAt returns the base item index at rank k (0 <= k < len(sh.base.items))
// matching PostgreSQL NULLS LAST semantics for ascending PremiereDate and CommunityRating.
func (sh *libraryShard) baseSortedIndexAt(sortBy SortField, desc bool, k int) int32 {
	b := sh.base
	n := len(b.items)
	switch sortBy {
	case SortByAddedAt:
		if desc {
			return b.byAddedDesc[k]
		}
		return b.byAddedDesc[n-1-k]
	case SortByPremiereDate:
		if desc {
			return b.byPremiereDesc[k]
		}
		if k < b.premiereNonEmpty {
			return b.byPremiereDesc[b.premiereNonEmpty-1-k]
		}
		return b.byPremiereDesc[k]
	case SortByCommunityRating:
		if desc {
			return b.byRatingDesc[k]
		}
		if k < b.ratingNonZero {
			return b.byRatingDesc[b.ratingNonZero-1-k]
		}
		return b.byRatingDesc[k]
	default: // SortBySortTitle
		if !desc {
			return b.bySortTitle[k]
		}
		return b.bySortTitle[n-1-k]
	}
}

// deltaSortedAt returns the upserted *deltaItem at rank k (0 <= k < len(d.bySortTitle))
// in exact parity with baseSortedIndexAt.
func (sh *libraryShard) deltaSortedAt(sortBy SortField, desc bool, k int) *deltaItem {
	d := sh.delta
	n := len(d.bySortTitle)
	switch sortBy {
	case SortByAddedAt:
		if desc {
			return d.byAddedDesc[k]
		}
		return d.byAddedDesc[n-1-k]
	case SortByPremiereDate:
		if desc {
			return d.byPremiereDesc[k]
		}
		if k < d.premiereNonEmpty {
			return d.byPremiereDesc[d.premiereNonEmpty-1-k]
		}
		return d.byPremiereDesc[k]
	case SortByCommunityRating:
		if desc {
			return d.byRatingDesc[k]
		}
		if k < d.ratingNonZero {
			return d.byRatingDesc[d.ratingNonZero-1-k]
		}
		return d.byRatingDesc[k]
	default: // SortBySortTitle
		if !desc {
			return d.bySortTitle[k]
		}
		return d.bySortTitle[n-1-k]
	}
}

// compareRefs reports whether item a precedes item b for (sortBy, desc), matching
// baseSortedIndexAt and PostgreSQL NULLS LAST ordering with zero allocations.
func (sh *libraryShard) compareRefs(sortBy SortField, desc bool, a, b itemRef) bool {
	switch sortBy {
	case SortByAddedAt:
		aa, ba := sh.refAddedAt(a), sh.refAddedAt(b)
		if aa != ba {
			if desc {
				return aa > ba
			}
			return aa < ba
		}
		if desc {
			return sh.refID(a) > sh.refID(b)
		}
		return sh.refID(a) < sh.refID(b)

	case SortByPremiereDate:
		aPrem, bPrem := sh.refPremiereDate(a), sh.refPremiereDate(b)
		aYear, bYear := sh.refReleaseYear(a), sh.refReleaseYear(b)
		aHas := aPrem != "" || aYear > 0
		bHas := bPrem != "" || bYear > 0
		if aHas != bHas {
			return aHas // NULLS LAST in both ASC and DESC
		}
		if !aHas {
			// Both empty/null: baseSortedIndexAt keeps DESC id tie-break in both directions.
			return sh.refID(a) > sh.refID(b)
		}
		if aPrem != bPrem {
			if desc {
				return aPrem > bPrem
			}
			return aPrem < bPrem
		}
		if aYear != bYear {
			if desc {
				return aYear > bYear
			}
			return aYear < bYear
		}
		if desc {
			return sh.refID(a) > sh.refID(b)
		}
		return sh.refID(a) < sh.refID(b)

	case SortByCommunityRating:
		ar, br := sh.refCommunityRating(a), sh.refCommunityRating(b)
		aHas := ar > 0
		bHas := br > 0
		if aHas != bHas {
			return aHas // NULLS LAST in both ASC and DESC
		}
		if !aHas {
			return sh.refID(a) > sh.refID(b)
		}
		if ar != br {
			if desc {
				return ar > br
			}
			return ar < br
		}
		if desc {
			return sh.refID(a) > sh.refID(b)
		}
		return sh.refID(a) < sh.refID(b)

	default: // SortBySortTitle
		cmp := compareLower(sh.refSortTitle(a), sh.refSortTitle(b))
		if cmp != 0 {
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
		if desc {
			return sh.refID(a) > sh.refID(b)
		}
		return sh.refID(a) < sh.refID(b)
	}
}

// seasonsForSeries returns ordered season refs for seriesID, transparently reflecting deltaOverlay.
func (sh *libraryShard) seasonsForSeries(seriesID int64) []itemRef {
	if sh.delta != nil && sh.delta.hierarchyDirty {
		if _, affected := sh.delta.affectedSeries[seriesID]; affected {
			return sh.delta.seasonsBySeries[seriesID]
		}
	}
	baseList := sh.base.seasonsBySeries.Get(seriesID)
	if len(baseList) == 0 {
		return nil
	}
	out := make([]itemRef, 0, len(baseList))
	for _, pos := range baseList {
		if ref, ok := sh.resolveBasePos(pos); ok {
			out = append(out, ref)
		}
	}
	return out
}

// episodesForSeries returns ordered episode refs for seriesID, transparently reflecting deltaOverlay.
func (sh *libraryShard) episodesForSeries(seriesID int64) []itemRef {
	if sh.delta != nil && sh.delta.hierarchyDirty {
		if _, affected := sh.delta.affectedSeries[seriesID]; affected {
			return sh.delta.episodesBySeries[seriesID]
		}
	}
	baseList := sh.base.episodesBySeries.Get(seriesID)
	if len(baseList) == 0 {
		return nil
	}
	out := make([]itemRef, 0, len(baseList))
	for _, pos := range baseList {
		if ref, ok := sh.resolveBasePos(pos); ok {
			out = append(out, ref)
		}
	}
	return out
}

// episodesForSeason returns ordered episode refs for seasonID, transparently reflecting deltaOverlay.
func (sh *libraryShard) episodesForSeason(seasonID int64) []itemRef {
	if sh.delta != nil && sh.delta.hierarchyDirty {
		if _, affected := sh.delta.affectedSeasons[seasonID]; affected {
			return sh.delta.episodesByParent[seasonID]
		}
	}
	baseList := sh.base.episodesByParent.Get(seasonID)
	if len(baseList) == 0 {
		return nil
	}
	out := make([]itemRef, 0, len(baseList))
	for _, pos := range baseList {
		if ref, ok := sh.resolveBasePos(pos); ok {
			out = append(out, ref)
		}
	}
	return out
}

// tracksForAlbum returns ordered track refs for albumID, transparently reflecting deltaOverlay.
func (sh *libraryShard) tracksForAlbum(albumID int64) []itemRef {
	if sh.delta != nil && sh.delta.hierarchyDirty {
		if _, affected := sh.delta.affectedAlbums[albumID]; affected {
			return sh.delta.tracksByAlbum[albumID]
		}
	}
	baseList := sh.base.tracksByAlbum.Get(albumID)
	if len(baseList) == 0 {
		return nil
	}
	out := make([]itemRef, 0, len(baseList))
	for _, pos := range baseList {
		if ref, ok := sh.resolveBasePos(pos); ok {
			out = append(out, ref)
		}
	}
	return out
}

// Index is a per-library sharded Copy-on-Write CQRS index with a unified RAM
// budget enforced across all four pools (Core, Search, UserState, DetailCache)
// via strict tiered progressive eviction (DetailCache -> Search -> UserState -> Core),
// Euler-Tour subtree progress bitsets, EN+CJK CSR N-gram search, immutable baseShard +
// readable deltaOverlay with auto-compaction, and a 16-shard active-user LRU cache.
type Index struct {
	cfg     IndexConfig
	nowNano func() int64

	shardsMu         sync.RWMutex
	shards           map[int64]*atomic.Pointer[libraryShard]
	totalMemoryBytes int64
	shardBytesAtomic atomic.Int64
	nextGen          uint64

	patchCount   atomic.Int64
	rebuildCount atomic.Int64

	users       *userStateCache
	detailCache *detailCache
}

// NewIndex constructs a sharded CQRS Index with the given configuration.
func NewIndex(cfg IndexConfig) *Index {
	if cfg.MaxMemoryBytes <= 0 {
		cfg.MaxMemoryBytes = DefaultMaxMemoryBytes
	}
	if cfg.MaxCachedUsers <= 0 {
		cfg.MaxCachedUsers = DefaultMaxCachedUsers
	}
	idx := &Index{
		cfg:         cfg,
		shards:      make(map[int64]*atomic.Pointer[libraryShard]),
		users:       newUserStateCache(cfg.MaxCachedUsers),
		detailCache: newDetailCache(defaultDetailCacheCap),
	}
	idx.users.nowNano = idx.currentTimeNano
	idx.detailCache.now = func() time.Time { return time.Unix(0, idx.currentTimeNano()) }
	return idx
}

func (idx *Index) currentTimeNano() int64 {
	if idx.nowNano != nil {
		return idx.nowNano()
	}
	return time.Now().UnixNano()
}

func (idx *Index) touchShard(sh *libraryShard) {
	if sh == nil || sh.degraded {
		return
	}
	now := idx.currentTimeNano()
	if prev := sh.lastAccessUnix.Load(); now > prev {
		sh.lastAccessUnix.Store(now)
	}
}

func (idx *Index) allocGen() uint64 {
	idx.shardsMu.Lock()
	idx.nextGen++
	gen := idx.nextGen
	idx.shardsMu.Unlock()
	return gen
}

// ReplaceLibrary builds an immutable shard for data.Library.ID and atomically swaps
// it in. Stale out-of-order snapshots (generation <= current) are discarded cleanly.
// Under memory pressure it applies strict 4-tier progressive eviction across all pools:
//  1. Evict coldest DetailCache entries first.
//  2. Shed coldest library Search Tiers (then candidate's own Search Tier if needed).
//  3. Evict coldest UserStateCache users.
//  4. Evict coldest library Core Tiers only as last resort.
func (idx *Index) ReplaceLibrary(data LibraryShardData) (degraded bool) {
	if data.Library.ItemCount == 0 && len(data.Items) > 0 {
		data.Library.ItemCount = len(data.Items)
	}

	gen := idx.allocGen()

	// Pre-allocation Core Tier lower-bound check to avoid transient heap spikes on oversized shards.
	if preEstimateMinCoreBytes(data.Items) > idx.cfg.MaxMemoryBytes {
		return idx.commitShard(data.Library, nil, gen)
	}

	candidate := buildLibraryShard(data, gen, idx.cfg.MaxMemoryBytes, true)
	return idx.commitShard(data.Library, candidate, gen)
}

func (idx *Index) commitShard(lib LibraryView, candidate *libraryShard, gen uint64) (degraded bool) {
	idx.shardsMu.Lock()
	defer idx.shardsMu.Unlock()

	ptr := idx.shards[lib.ID]
	if ptr == nil {
		ptr = &atomic.Pointer[libraryShard]{}
		idx.shards[lib.ID] = ptr
	}
	cur := ptr.Load()
	// ABA / out-of-order overwrite guard: discard snapshots older than the active generation.
	if cur != nil && gen <= cur.generation {
		return cur.degraded
	}

	var oldBytes int64
	if cur != nil {
		oldBytes = cur.estimatedBytes
	}

	if candidate == nil || candidate.coreBytes > idx.cfg.MaxMemoryBytes {
		deg := &libraryShard{
			generation:     gen,
			baseGen:        gen,
			library:        lib,
			degraded:       true,
			searchDegraded: true,
			estimatedBytes: 0,
		}
		ptr.Store(deg)
		idx.totalMemoryBytes -= oldBytes
		idx.shardBytesAtomic.Store(idx.totalMemoryBytes)
		if cur != nil && !cur.degraded {
			idx.users.RemapLibraryShard(cur, deg)
		}
		idx.rebuildCount.Add(1)
		return true
	}

	projectedShards, ok := idx.enforceBudgetForShardSwapLocked(lib.ID, oldBytes, candidate)
	if !ok {
		deg := &libraryShard{
			generation:     gen,
			baseGen:        gen,
			library:        lib,
			degraded:       true,
			searchDegraded: true,
			estimatedBytes: 0,
		}
		ptr.Store(deg)
		idx.totalMemoryBytes -= oldBytes
		idx.shardBytesAtomic.Store(idx.totalMemoryBytes)
		if cur != nil && !cur.degraded {
			idx.users.RemapLibraryShard(cur, deg)
		}
		idx.rebuildCount.Add(1)
		return true
	}

	candidate.lastAccessUnix.Store(idx.currentTimeNano())
	ptr.Store(candidate)
	idx.totalMemoryBytes = projectedShards
	idx.shardBytesAtomic.Store(projectedShards)
	if cur != nil && !cur.degraded && cur.baseGen != candidate.baseGen {
		idx.users.RemapLibraryShard(cur, candidate)
	}
	idx.rebuildCount.Add(1)
	return false
}

// enforceBudgetForShardSwapLocked runs strict 4-tier progressive eviction so the
// combined RAM footprint across Core, Search, UserState, and DetailCache stays
// <= idx.cfg.MaxMemoryBytes when replacing libID (oldBytes -> candidate).
// Caller holds idx.shardsMu.
func (idx *Index) enforceBudgetForShardSwapLocked(libID int64, oldBytes int64, candidate *libraryShard) (int64, bool) {
	calc := func() (projectedShards int64, combined int64) {
		projectedShards = idx.totalMemoryBytes - oldBytes + candidate.estimatedBytes
		combined = projectedShards + idx.users.EstimatedBytes() + idx.detailCache.EstimatedBytes()
		return projectedShards, combined
	}

	projectedShards, combined := calc()
	if combined <= idx.cfg.MaxMemoryBytes {
		return projectedShards, true
	}

	// Tier 1: Evict coldest DetailCache entries first.
	if idx.detailCache != nil {
		curDetail := idx.detailCache.EstimatedBytes()
		if curDetail > 0 {
			excess := combined - idx.cfg.MaxMemoryBytes
			target := max(int64(0), curDetail-excess)
			idx.detailCache.EvictToBytes(target)
			projectedShards, combined = calc()
		}
	}

	// Tier 2a: Shed coldest other shards' Search Tiers.
	if combined > idx.cfg.MaxMemoryBytes {
		idx.shedColdSearchTiersLocked(libID, combined-idx.cfg.MaxMemoryBytes)
		projectedShards, combined = calc()
	}

	// Tier 2b: Drop candidate's own Search Tier (Core-Only) before evicting user state or other Cores.
	if combined > idx.cfg.MaxMemoryBytes && !candidate.searchDegraded {
		candidate.dropSearchTier()
		projectedShards, combined = calc()
	}

	// Tier 3: Evict coldest UserStateCache users.
	if combined > idx.cfg.MaxMemoryBytes && idx.users != nil {
		curUser := idx.users.EstimatedBytes()
		if curUser > 0 {
			excess := combined - idx.cfg.MaxMemoryBytes
			target := max(int64(0), curUser-excess)
			idx.users.EvictToBytes(target)
			projectedShards, combined = calc()
		}
	}

	// Tier 4: Evict coldest other shards' Core Tiers only as last resort.
	if combined > idx.cfg.MaxMemoryBytes {
		idx.evictColdShardsLocked(libID, combined-idx.cfg.MaxMemoryBytes)
		projectedShards, combined = calc()
	}

	return projectedShards, combined <= idx.cfg.MaxMemoryBytes
}

// enforceBudgetAfterUserWrite enforces the unified MaxMemoryBytes budget after
// UserStateCache growth, applying Tier 1 (DetailCache) -> Tier 2 (Search Tier) ->
// Tier 3 (UserStateCache) without destroying library Core Tiers.
func (idx *Index) enforceBudgetAfterUserWrite(protectUserID int64) {
	if idx == nil {
		return
	}
	if idx.shardBytesAtomic.Load()+idx.users.EstimatedBytes()+idx.detailCache.EstimatedBytes() <= idx.cfg.MaxMemoryBytes {
		return
	}

	idx.shardsMu.Lock()
	defer idx.shardsMu.Unlock()

	combined := idx.totalMemoryBytes + idx.users.EstimatedBytes() + idx.detailCache.EstimatedBytes()
	if combined <= idx.cfg.MaxMemoryBytes {
		return
	}

	// Tier 1: Evict coldest DetailCache entries first.
	if idx.detailCache != nil {
		if curDetail := idx.detailCache.EstimatedBytes(); curDetail > 0 {
			target := max(int64(0), curDetail-(combined-idx.cfg.MaxMemoryBytes))
			idx.detailCache.EvictToBytes(target)
			combined = idx.totalMemoryBytes + idx.users.EstimatedBytes() + idx.detailCache.EstimatedBytes()
		}
	}

	// Tier 2: Shed coldest library Search Tiers.
	if combined > idx.cfg.MaxMemoryBytes {
		idx.shedColdSearchTiersLocked(0, combined-idx.cfg.MaxMemoryBytes)
		combined = idx.totalMemoryBytes + idx.users.EstimatedBytes() + idx.detailCache.EstimatedBytes()
	}

	// Tier 3: Evict coldest UserStateCache users to stay strictly within budget.
	if combined > idx.cfg.MaxMemoryBytes && idx.users != nil {
		target := max(int64(0), idx.cfg.MaxMemoryBytes-idx.totalMemoryBytes-idx.detailCache.EstimatedBytes())
		idx.users.EvictToBytesExcluding(target, protectUserID)
	}
}

// enforceBudgetAfterDetailWrite enforces the unified MaxMemoryBytes budget after
// DetailCache insertion by evicting coldest DetailCache entries (Tier 1).
func (idx *Index) enforceBudgetAfterDetailWrite() {
	if idx == nil || idx.detailCache == nil {
		return
	}
	if idx.shardBytesAtomic.Load()+idx.users.EstimatedBytes()+idx.detailCache.EstimatedBytes() <= idx.cfg.MaxMemoryBytes {
		return
	}

	idx.shardsMu.Lock()
	avail := idx.cfg.MaxMemoryBytes - idx.totalMemoryBytes - idx.users.EstimatedBytes()
	idx.shardsMu.Unlock()

	if avail < 0 {
		avail = 0
	}
	idx.detailCache.EvictToBytes(avail)
}

// shedColdSearchTiersLocked unloads only the Search Tier (ngramCSR + delta gramIndex)
// of least-recently-used non-degraded shards other than excludeLibID, keeping their
// Core Tiers 100% resident in RAM until at least bytesNeeded bytes are freed.
// Caller holds idx.shardsMu.
func (idx *Index) shedColdSearchTiersLocked(excludeLibID int64, bytesNeeded int64) {
	if bytesNeeded <= 0 {
		return
	}
	type evictCand struct {
		libID      int64
		ptr        *atomic.Pointer[libraryShard]
		sh         *libraryShard
		lastAccess int64
	}
	cands := make([]evictCand, 0, len(idx.shards))
	for libID, ptr := range idx.shards {
		if libID == excludeLibID {
			continue
		}
		sh := ptr.Load()
		if sh == nil || sh.degraded || sh.searchDegraded || sh.searchBytes <= 0 {
			continue
		}
		cands = append(cands, evictCand{
			libID:      libID,
			ptr:        ptr,
			sh:         sh,
			lastAccess: sh.lastAccessUnix.Load(),
		})
	}
	if len(cands) == 0 {
		return
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].lastAccess != cands[j].lastAccess {
			return cands[i].lastAccess < cands[j].lastAccess
		}
		return cands[i].libID < cands[j].libID
	})

	var freed int64
	for _, c := range cands {
		if freed >= bytesNeeded {
			break
		}
		coreOnly := cloneShardShell(c.sh)
		idx.nextGen++
		coreOnly.generation = idx.nextGen
		coreOnly.dropSearchTier()
		c.ptr.Store(coreOnly)
		idx.totalMemoryBytes -= c.sh.searchBytes
		freed += c.sh.searchBytes
	}
	idx.shardBytesAtomic.Store(idx.totalMemoryBytes)
}

// evictColdShardsLocked evicts least-recently-used non-degraded shards' Core Tiers
// other than excludeLibID, marking them fully degraded and freeing their RAM until
// at least bytesNeeded bytes have been reclaimed. Caller holds idx.shardsMu.
func (idx *Index) evictColdShardsLocked(excludeLibID int64, bytesNeeded int64) {
	if bytesNeeded <= 0 {
		return
	}
	type evictCand struct {
		libID      int64
		ptr        *atomic.Pointer[libraryShard]
		sh         *libraryShard
		lastAccess int64
	}
	cands := make([]evictCand, 0, len(idx.shards))
	for libID, ptr := range idx.shards {
		if libID == excludeLibID {
			continue
		}
		sh := ptr.Load()
		if sh == nil || sh.degraded || sh.estimatedBytes <= 0 {
			continue
		}
		cands = append(cands, evictCand{
			libID:      libID,
			ptr:        ptr,
			sh:         sh,
			lastAccess: sh.lastAccessUnix.Load(),
		})
	}
	if len(cands) == 0 {
		return
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].lastAccess != cands[j].lastAccess {
			return cands[i].lastAccess < cands[j].lastAccess
		}
		return cands[i].libID < cands[j].libID
	})

	var freed int64
	for _, c := range cands {
		if freed >= bytesNeeded {
			break
		}
		idx.nextGen++
		deg := &libraryShard{
			generation:     idx.nextGen,
			baseGen:        idx.nextGen,
			library:        c.sh.library,
			degraded:       true,
			searchDegraded: true,
			estimatedBytes: 0,
		}
		c.ptr.Store(deg)
		idx.totalMemoryBytes -= c.sh.estimatedBytes
		idx.users.RemapLibraryShard(c.sh, deg)
		freed += c.sh.estimatedBytes
	}
	idx.shardBytesAtomic.Store(idx.totalMemoryBytes)
}

// Stats returns live operational metrics for the sharded CQRS Index across all
// four unified memory pools (Core, Search, UserState, DetailCache).
func (idx *Index) Stats() IndexStats {
	idx.shardsMu.RLock()
	var stats IndexStats
	stats.MemoryBytes = idx.totalMemoryBytes
	stats.MaxMemoryBytes = idx.cfg.MaxMemoryBytes
	for _, ptr := range idx.shards {
		sh := ptr.Load()
		if sh == nil {
			continue
		}
		if sh.degraded {
			stats.DegradedShards++
		} else {
			stats.LoadedShards++
			stats.TotalItems += sh.totalItems()
			if sh.searchDegraded {
				stats.CoreOnlyShards++
			} else {
				stats.SearchMemoryBytes += sh.searchBytes
			}
		}
	}
	idx.shardsMu.RUnlock()

	stats.CachedUsers = idx.users.Len()
	stats.UserStateBytes = idx.users.EstimatedBytes()
	stats.DetailCacheBytes = idx.detailCache.EstimatedBytes()
	stats.TotalMemoryBytes = stats.MemoryBytes + stats.UserStateBytes + stats.DetailCacheBytes
	stats.PatchCount = idx.patchCount.Load()
	stats.RebuildCount = idx.rebuildCount.Load()
	return stats
}

func isHierarchicalKind(k ItemKind) bool {
	switch k {
	case KindSeries, KindSeason, KindEpisode, KindAlbum:
		return true
	default:
		return false
	}
}

func isHierarchicalOrLinked(it *ItemSummary) bool {
	return isHierarchicalKind(it.Kind) || (it.Kind == KindTrack && it.ParentID != 0)
}

func isRefHierarchicalOrLinked(sh *libraryShard, ref itemRef) bool {
	if ref.delta != nil {
		return isHierarchicalOrLinked(&ref.delta.summary)
	}
	it := &sh.base.items[ref.basePos]
	switch it.kindCode {
	case kindCodeSeries, kindCodeSeason, kindCodeEpisode, kindCodeAlbum:
		return true
	case kindCodeTrack:
		return it.parentID != 0
	default:
		return false
	}
}

// PatchItems applies a small incremental batch of flat or hierarchical item upserts
// (<= maxPatchItems) to an already-loaded, non-degraded shard using the compact
// shardDeltaOverlay without copying baseShard.
func (idx *Index) PatchItems(libraryID int64, items []ItemSummary) (patched bool) {
	if len(items) == 0 {
		return false
	}
	return idx.ApplyDelta(libraryID, items, nil)
}

// RemoveItems incrementally removes up to maxPatchItems items from an already-loaded,
// non-degraded shard without re-querying PostgreSQL or copying baseShard.
func (idx *Index) RemoveItems(libraryID int64, itemIDs []int64) (removed bool) {
	if len(itemIDs) == 0 {
		return false
	}
	return idx.ApplyDelta(libraryID, nil, itemIDs)
}

// ApplyDelta atomically applies a small incremental batch of item upserts and/or
// removals (combined <= maxPatchItems) to a non-degraded library shard via an
// immutable shardDeltaOverlay on top of the immutable baseShard (O(1) with zero
// base.items / sorted-slice copy). When the overlay exceeds maxDeltaOverlay ops
// or maxDeltaOverlayBytes, it automatically compacts into a fresh pointer-free
// baseShard, reclaiming all dead strings and tagSpans.
func (idx *Index) ApplyDelta(libraryID int64, upserts []ItemSummary, removeIDs []int64) bool {
	if len(upserts) == 0 && len(removeIDs) == 0 {
		return false
	}

	dedupUpserts := make([]ItemSummary, 0, len(upserts))
	upsertIdx := make(map[int64]int, len(upserts))
	for _, it := range upserts {
		if it.ID <= 0 {
			return false
		}
		if it.LibraryID == 0 {
			it.LibraryID = libraryID
		} else if it.LibraryID != libraryID {
			return false
		}
		if it.SortTitle == "" {
			it.SortTitle = it.Title
		}
		if len(it.Tags) > 0 {
			tagsCopy := make([]string, len(it.Tags))
			copy(tagsCopy, it.Tags)
			it.Tags = tagsCopy
		}
		it.UserState = UserItemSummary{}
		if prevIdx, dup := upsertIdx[it.ID]; dup {
			dedupUpserts[prevIdx] = it
		} else {
			upsertIdx[it.ID] = len(dedupUpserts)
			dedupUpserts = append(dedupUpserts, it)
		}
	}

	dedupRemovals := make([]int64, 0, len(removeIDs))
	remSeen := make(map[int64]struct{}, len(removeIDs))
	for _, id := range removeIDs {
		if id <= 0 {
			continue
		}
		if _, isUpsert := upsertIdx[id]; isUpsert {
			continue
		}
		if _, dup := remSeen[id]; dup {
			continue
		}
		remSeen[id] = struct{}{}
		dedupRemovals = append(dedupRemovals, id)
	}

	totalOps := len(dedupUpserts) + len(dedupRemovals)
	if totalOps == 0 || totalOps > maxPatchItems {
		return false
	}

	for attempt := 0; attempt < 2; attempt++ {
		old := idx.getShard(libraryID)
		if old == nil || old.degraded || old.base == nil {
			return false
		}

		next, changed := buildOverlayShard(old, dedupUpserts, dedupRemovals)
		if !changed {
			return true
		}

		compacted := false
		if next.delta != nil && shouldCompactDelta(next.delta) {
			compactedShard := compactShard(next, 0, idx.cfg.MaxMemoryBytes)
			if compactedShard == nil {
				return false
			}
			next = compactedShard
			compacted = true
		}

		idx.shardsMu.Lock()
		ptr := idx.shards[libraryID]
		if ptr == nil {
			idx.shardsMu.Unlock()
			return false
		}
		active := ptr.Load()
		if active != old {
			idx.shardsMu.Unlock()
			if active == nil || active.degraded {
				return false
			}
			continue
		}

		if next.coreBytes > idx.cfg.MaxMemoryBytes {
			idx.shardsMu.Unlock()
			return false
		}

		projectedShards, ok := idx.enforceBudgetForShardSwapLocked(libraryID, old.estimatedBytes, next)
		if !ok {
			idx.shardsMu.Unlock()
			return false
		}

		idx.nextGen++
		next.generation = idx.nextGen
		if compacted {
			next.baseGen = idx.nextGen
		}
		next.lastAccessUnix.Store(idx.currentTimeNano())
		ptr.Store(next)
		idx.totalMemoryBytes = projectedShards
		idx.shardBytesAtomic.Store(projectedShards)
		if compacted && old.baseGen != next.baseGen {
			idx.users.RemapLibraryShard(old, next)
		}
		idx.patchCount.Add(1)
		idx.shardsMu.Unlock()
		return true
	}

	return false
}

func shouldCompactDelta(d *shardDeltaOverlay) bool {
	if d == nil {
		return false
	}
	return d.opsCount >= maxDeltaOverlay ||
		len(d.upserts)+len(d.deletedIDs) >= maxDeltaOverlay ||
		d.coreBytes >= maxDeltaOverlayBytes
}

func newDeltaItem(it ItemSummary) *deltaItem {
	normTitle := normalizeSearchText(it.Title)
	var normOrig string
	if it.OriginalTitle != "" {
		normOrig = normalizeSearchText(it.OriginalTitle)
	}
	return &deltaItem{
		summary:   it,
		normTitle: normTitle,
		normOrig:  normOrig,
		kindCode:  kindCodeFor(it.Kind),
	}
}

// buildOverlayShard produces a new immutable libraryShard sharing old.base with
// an updated immutable shardDeltaOverlay. Never copies old.base.items or base
// sorted slices.
func buildOverlayShard(old *libraryShard, upserts []ItemSummary, removeIDs []int64) (*libraryShard, bool) {
	oldDelta := old.delta
	base := old.base

	nextUpserts := make(map[int64]*deltaItem, len(upserts)+deltaUpsertCount(oldDelta))
	nextHidden := make(map[int32]struct{}, len(upserts)+len(removeIDs)+deltaHiddenCount(oldDelta))
	nextDeleted := make(map[int64]struct{}, len(removeIDs)+deltaDeletedCount(oldDelta))
	var nextAffectedSeries map[int64]struct{}
	var nextAffectedSeasons map[int64]struct{}
	var nextAffectedAlbums map[int64]struct{}
	var totalDelta int
	var kindCountsDelta [kindCountSlots]int
	var opsCount int
	var hierarchyDirty bool

	if oldDelta != nil {
		maps.Copy(nextUpserts, oldDelta.upserts)
		maps.Copy(nextHidden, oldDelta.hiddenBasePos)
		maps.Copy(nextDeleted, oldDelta.deletedIDs)
		totalDelta = oldDelta.totalDelta
		kindCountsDelta = oldDelta.kindCountsDelta
		opsCount = oldDelta.opsCount
		hierarchyDirty = oldDelta.hierarchyDirty
		if len(oldDelta.affectedSeries) > 0 {
			nextAffectedSeries = make(map[int64]struct{}, len(oldDelta.affectedSeries)+2)
			maps.Copy(nextAffectedSeries, oldDelta.affectedSeries)
		}
		if len(oldDelta.affectedSeasons) > 0 {
			nextAffectedSeasons = make(map[int64]struct{}, len(oldDelta.affectedSeasons)+2)
			maps.Copy(nextAffectedSeasons, oldDelta.affectedSeasons)
		}
		if len(oldDelta.affectedAlbums) > 0 {
			nextAffectedAlbums = make(map[int64]struct{}, len(oldDelta.affectedAlbums)+2)
			maps.Copy(nextAffectedAlbums, oldDelta.affectedAlbums)
		}
	}

	markSeries := func(sid int64) {
		if sid == 0 {
			return
		}
		if nextAffectedSeries == nil {
			nextAffectedSeries = make(map[int64]struct{}, 4)
		}
		nextAffectedSeries[sid] = struct{}{}
		hierarchyDirty = true
	}
	markSeason := func(seaID int64) {
		if seaID == 0 {
			return
		}
		if nextAffectedSeasons == nil {
			nextAffectedSeasons = make(map[int64]struct{}, 4)
		}
		nextAffectedSeasons[seaID] = struct{}{}
		hierarchyDirty = true
	}
	markAlbum := func(albID int64) {
		if albID == 0 {
			return
		}
		if nextAffectedAlbums == nil {
			nextAffectedAlbums = make(map[int64]struct{}, 4)
		}
		nextAffectedAlbums[albID] = struct{}{}
		hierarchyDirty = true
	}
	markHierarchyForItem := func(id int64, kc uint8, seriesID, parentID int64) {
		switch kc {
		case kindCodeSeries:
			markSeries(id)
		case kindCodeSeason:
			sid := seriesID
			if sid == 0 {
				sid = parentID
			}
			markSeries(sid)
			markSeason(id)
		case kindCodeEpisode:
			markSeries(seriesID)
			markSeason(parentID)
		case kindCodeAlbum:
			markAlbum(id)
		case kindCodeTrack:
			markAlbum(parentID)
		}
	}

	changed := false

	// 1. Apply removals.
	for _, id := range removeIDs {
		prevRef, existed := old.lookupItem(id)
		if !existed {
			continue
		}
		changed = true
		opsCount++
		prevKC := old.refKindCode(prevRef)
		totalDelta--
		kindCountsDelta[int(prevKC)]--

		if isRefHierarchicalOrLinked(old, prevRef) {
			markHierarchyForItem(id, prevKC, old.refSeriesID(prevRef), old.refParentID(prevRef))
		}

		delete(nextUpserts, id)
		if basePos, inBase := base.byID.Get(id); inBase {
			nextHidden[basePos] = struct{}{}
			nextDeleted[id] = struct{}{}
		}
	}

	// 2. Apply upserts.
	for _, it := range upserts {
		di := newDeltaItem(it)
		prevRef, existed := old.lookupItem(it.ID)
		changed = true
		opsCount++

		if !existed {
			totalDelta++
			kindCountsDelta[int(di.kindCode)]++
			if isHierarchicalOrLinked(&it) {
				markHierarchyForItem(it.ID, di.kindCode, it.SeriesID, it.ParentID)
			}
		} else {
			prevKC := old.refKindCode(prevRef)
			if prevKC != di.kindCode {
				kindCountsDelta[int(prevKC)]--
				kindCountsDelta[int(di.kindCode)]++
			}
			prevHier := isRefHierarchicalOrLinked(old, prevRef)
			newHier := isHierarchicalOrLinked(&it)
			if prevHier || newHier {
				prevKind := old.refKind(prevRef)
				prevParent := old.refParentID(prevRef)
				prevSeries := old.refSeriesID(prevRef)
				prevGroup := old.refGroupNum(prevRef)
				prevNum := old.refItemNum(prevRef)
				if prevKind != it.Kind ||
					prevParent != it.ParentID ||
					prevSeries != it.SeriesID ||
					prevGroup != it.GroupNum ||
					prevNum != it.ItemNum {
					if prevHier {
						markHierarchyForItem(it.ID, prevKC, prevSeries, prevParent)
					}
					if newHier {
						markHierarchyForItem(it.ID, di.kindCode, it.SeriesID, it.ParentID)
					}
				}
			}
		}

		nextUpserts[it.ID] = di
		delete(nextDeleted, it.ID)
		if basePos, inBase := base.byID.Get(it.ID); inBase {
			nextHidden[basePos] = struct{}{}
		}
	}

	if !changed {
		return old, false
	}

	next := cloneShardShell(old)

	// If all overlay entries cancelled out (e.g., inserted then removed), clear delta.
	if len(nextUpserts) == 0 && len(nextDeleted) == 0 {
		next.delta = nil
		next.library.ItemCount = len(base.items)
		next.coreBytes = estimateCoreBytes(next)
		next.searchBytes = estimateSearchBytes(next)
		next.estimatedBytes = next.coreBytes + next.searchBytes
		return next, true
	}

	d := &shardDeltaOverlay{
		upserts:         nextUpserts,
		hiddenBasePos:   nextHidden,
		deletedIDs:      nextDeleted,
		totalDelta:      totalDelta,
		kindCountsDelta: kindCountsDelta,
		hierarchyDirty:  hierarchyDirty,
		affectedSeries:  nextAffectedSeries,
		affectedSeasons: nextAffectedSeasons,
		affectedAlbums:  nextAffectedAlbums,
		opsCount:        opsCount,
	}

	// Build sorted slices over the small upserts set (<= maxDeltaOverlay items).
	if len(nextUpserts) > 0 {
		list := make([]*deltaItem, 0, len(nextUpserts))
		for _, di := range nextUpserts {
			list = append(list, di)
		}

		d.bySortTitle = make([]*deltaItem, len(list))
		copy(d.bySortTitle, list)
		sort.Slice(d.bySortTitle, func(i, j int) bool {
			if cmp := compareLower(d.bySortTitle[i].summary.SortTitle, d.bySortTitle[j].summary.SortTitle); cmp != 0 {
				return cmp < 0
			}
			return d.bySortTitle[i].summary.ID < d.bySortTitle[j].summary.ID
		})

		d.byAddedDesc = make([]*deltaItem, len(list))
		copy(d.byAddedDesc, list)
		sort.Slice(d.byAddedDesc, func(i, j int) bool {
			if d.byAddedDesc[i].summary.AddedAtUnix != d.byAddedDesc[j].summary.AddedAtUnix {
				return d.byAddedDesc[i].summary.AddedAtUnix > d.byAddedDesc[j].summary.AddedAtUnix
			}
			return d.byAddedDesc[i].summary.ID > d.byAddedDesc[j].summary.ID
		})

		d.byPremiereDesc = make([]*deltaItem, len(list))
		copy(d.byPremiereDesc, list)
		sort.Slice(d.byPremiereDesc, func(i, j int) bool {
			a, b := &d.byPremiereDesc[i].summary, &d.byPremiereDesc[j].summary
			aHas := a.PremiereDate != "" || a.ReleaseYear > 0
			bHas := b.PremiereDate != "" || b.ReleaseYear > 0
			if aHas != bHas {
				return aHas
			}
			if a.PremiereDate != b.PremiereDate {
				return a.PremiereDate > b.PremiereDate
			}
			if a.ReleaseYear != b.ReleaseYear {
				return a.ReleaseYear > b.ReleaseYear
			}
			return a.ID > b.ID
		})
		for _, di := range d.byPremiereDesc {
			if di.summary.PremiereDate != "" || di.summary.ReleaseYear > 0 {
				d.premiereNonEmpty++
			} else {
				break
			}
		}

		d.byRatingDesc = make([]*deltaItem, len(list))
		copy(d.byRatingDesc, list)
		sort.Slice(d.byRatingDesc, func(i, j int) bool {
			a, b := &d.byRatingDesc[i].summary, &d.byRatingDesc[j].summary
			aHas := a.CommunityRating > 0
			bHas := b.CommunityRating > 0
			if aHas != bHas {
				return aHas
			}
			if a.CommunityRating != b.CommunityRating {
				return a.CommunityRating > b.CommunityRating
			}
			return a.ID > b.ID
		})
		for _, di := range d.byRatingDesc {
			if di.summary.CommunityRating > 0 {
				d.ratingNonZero++
			} else {
				break
			}
		}
	}

	next.delta = d
	if d.hierarchyDirty {
		rebuildAffectedHierarchy(next)
	}

	d.coreBytes = estimateDeltaCoreBytes(d)
	next.library.ItemCount = next.totalItems()
	next.coreBytes = estimateCoreBytes(next)
	next.searchBytes = estimateSearchBytes(next)
	next.estimatedBytes = next.coreBytes + next.searchBytes
	return next, true
}

func deltaUpsertCount(d *shardDeltaOverlay) int {
	if d == nil {
		return 0
	}
	return len(d.upserts)
}

func deltaHiddenCount(d *shardDeltaOverlay) int {
	if d == nil {
		return 0
	}
	return len(d.hiddenBasePos)
}

func deltaDeletedCount(d *shardDeltaOverlay) int {
	if d == nil {
		return 0
	}
	return len(d.deletedIDs)
}

// rebuildAffectedHierarchy recomputes child lists ONLY for containers touched in
// sh.delta (never scanning the full base shard).
func rebuildAffectedHierarchy(sh *libraryShard) {
	d := sh.delta
	base := sh.base

	sortRefsByOrder := func(list []itemRef) {
		sort.Slice(list, func(i, j int) bool {
			ag, bg := sh.refGroupNum(list[i]), sh.refGroupNum(list[j])
			if ag != bg {
				return ag < bg
			}
			an, bn := sh.refItemNum(list[i]), sh.refItemNum(list[j])
			if an != bn {
				return an < bn
			}
			return sh.refID(list[i]) < sh.refID(list[j])
		})
	}

	// 1. Rebuild affected seasons' episode lists.
	if len(d.affectedSeasons) > 0 {
		d.episodesByParent = make(map[int64][]itemRef, len(d.affectedSeasons))
		for seaID := range d.affectedSeasons {
			var eps []itemRef
			for _, bp := range base.episodesByParent.Get(seaID) {
				if _, hidden := d.hiddenBasePos[bp]; !hidden {
					eps = append(eps, baseRef(bp))
				}
			}
			for _, di := range d.upserts {
				if di.kindCode == kindCodeEpisode && di.summary.ParentID == seaID {
					eps = append(eps, deltaRef(di))
				}
			}
			sortRefsByOrder(eps)
			d.episodesByParent[seaID] = eps
		}
	}

	// 2. Rebuild affected series' season lists and full episode lists.
	if len(d.affectedSeries) > 0 {
		d.seasonsBySeries = make(map[int64][]itemRef, len(d.affectedSeries))
		d.episodesBySeries = make(map[int64][]itemRef, len(d.affectedSeries))
		for sid := range d.affectedSeries {
			var seasons []itemRef
			seasonSet := make(map[int64]struct{}, 4)
			for _, bp := range base.seasonsBySeries.Get(sid) {
				if _, hidden := d.hiddenBasePos[bp]; !hidden {
					seasons = append(seasons, baseRef(bp))
					seasonSet[base.items[bp].id] = struct{}{}
				}
			}
			for _, di := range d.upserts {
				if di.kindCode == kindCodeSeason {
					dsid := di.summary.SeriesID
					if dsid == 0 {
						dsid = di.summary.ParentID
					}
					if dsid == sid {
						seasons = append(seasons, deltaRef(di))
						seasonSet[di.summary.ID] = struct{}{}
					}
				}
			}
			sortRefsByOrder(seasons)
			d.seasonsBySeries[sid] = seasons

			// Collect episodes across live seasons in season order.
			var allEps []itemRef
			includedEpIDs := make(map[int64]struct{}, 16)
			for _, seaRef := range seasons {
				seaID := sh.refID(seaRef)
				var seaEps []itemRef
				if _, affSea := d.affectedSeasons[seaID]; affSea {
					seaEps = d.episodesByParent[seaID]
				} else {
					for _, bp := range base.episodesByParent.Get(seaID) {
						if ref, ok := sh.resolveBasePos(bp); ok {
							seaEps = append(seaEps, ref)
						}
					}
				}
				for _, epRef := range seaEps {
					epID := sh.refID(epRef)
					if _, dup := includedEpIDs[epID]; !dup {
						includedEpIDs[epID] = struct{}{}
						allEps = append(allEps, epRef)
					}
				}
			}

			// Collect direct episodes (episodes with seriesID == sid not under a live season).
			var directEps []itemRef
			for _, bp := range base.episodesBySeries.Get(sid) {
				if _, hidden := d.hiddenBasePos[bp]; hidden {
					continue
				}
				epID := base.items[bp].id
				if _, dup := includedEpIDs[epID]; dup {
					continue
				}
				pID := base.items[bp].parentID
				if pID != 0 {
					if _, liveSea := seasonSet[pID]; liveSea {
						continue
					}
				}
				includedEpIDs[epID] = struct{}{}
				directEps = append(directEps, baseRef(bp))
			}
			for _, di := range d.upserts {
				if di.kindCode != kindCodeEpisode || di.summary.SeriesID != sid {
					continue
				}
				if _, dup := includedEpIDs[di.summary.ID]; dup {
					continue
				}
				pID := di.summary.ParentID
				if pID != 0 {
					if pRef, ok := sh.lookupItem(pID); ok && sh.refKindCode(pRef) == kindCodeSeason {
						continue
					}
				}
				includedEpIDs[di.summary.ID] = struct{}{}
				directEps = append(directEps, deltaRef(di))
			}
			sortRefsByOrder(directEps)
			allEps = append(allEps, directEps...)
			d.episodesBySeries[sid] = allEps
		}
	}

	// 3. Rebuild affected albums' track lists.
	if len(d.affectedAlbums) > 0 {
		d.tracksByAlbum = make(map[int64][]itemRef, len(d.affectedAlbums))
		for albID := range d.affectedAlbums {
			var tracks []itemRef
			for _, bp := range base.tracksByAlbum.Get(albID) {
				if _, hidden := d.hiddenBasePos[bp]; !hidden {
					tracks = append(tracks, baseRef(bp))
				}
			}
			for _, di := range d.upserts {
				if di.kindCode == kindCodeTrack && di.summary.ParentID == albID {
					tracks = append(tracks, deltaRef(di))
				}
			}
			sortRefsByOrder(tracks)
			d.tracksByAlbum[albID] = tracks
		}
	}
}

// compactShard folds sh.base + sh.delta into a brand-new, clean, pointer-free
// baseShard with sh.delta == nil, reclaiming all dead strings and tagSpans.
func compactShard(sh *libraryShard, newGen uint64, maxMemoryBytes int64) *libraryShard {
	total := sh.totalItems()
	items := make([]ItemSummary, 0, total)
	base := sh.base
	d := sh.delta

	for i := range base.items {
		pos := int32(i)
		if d != nil {
			if _, hidden := d.hiddenBasePos[pos]; hidden {
				continue
			}
		}
		items = append(items, sh.materializeBaseItem(pos))
	}
	if d != nil {
		for _, di := range d.bySortTitle {
			items = append(items, di.summary)
		}
	}

	lib := sh.library
	lib.ItemCount = len(items)
	return buildLibraryShard(LibraryShardData{
		Library: lib,
		Items:   items,
	}, newGen, maxMemoryBytes, !sh.searchDegraded)
}

func collectBaseItemGrams(b *baseShard, pos int32, dst map[string]struct{}) {
	clear(dst)
	it := &b.items[pos]
	collectIndexGrams(b.arena.Get(it.normTitle), dst)
	if it.normOrigTitle.len > 0 {
		collectIndexGrams(b.arena.Get(it.normOrigTitle), dst)
	}
	if it.tagLen > 0 {
		base := int(it.tagOff)
		for i := 0; i < int(it.tagLen); i++ {
			if nt := normalizeSearchText(b.arena.Get(b.tagSpans[base+i])); nt != "" {
				collectIndexGrams(nt, dst)
			}
		}
	}
	if it.releaseYear > 0 {
		collectIndexGrams(strconv.Itoa(int(it.releaseYear)), dst)
	}
}

func encodeCompactItem(
	ab *stringArenaBuilder,
	it *ItemSummary,
	normTitle, normOrig string,
	kc uint8,
	tagSpans *[]arenaSpan,
) compactItem {
	titleSp := ab.Add(it.Title)
	var sortSp arenaSpan
	if it.SortTitle == it.Title {
		sortSp = titleSp
	} else {
		sortSp = ab.Add(it.SortTitle)
	}
	origSp := ab.Add(it.OriginalTitle)
	var normTitSp arenaSpan
	if normTitle == it.Title {
		normTitSp = titleSp
	} else {
		normTitSp = ab.Add(normTitle)
	}
	var normOrigSp arenaSpan
	if normOrig == it.OriginalTitle {
		normOrigSp = origSp
	} else {
		normOrigSp = ab.Add(normOrig)
	}

	var tagOff uint32
	var tagLen uint16
	if len(it.Tags) > 0 {
		tagOff = uint32(len(*tagSpans))
		nTags := min(len(it.Tags), math.MaxUint16)
		tagLen = uint16(nTags)
		for i := 0; i < nTags; i++ {
			*tagSpans = append(*tagSpans, ab.Add(it.Tags[i]))
		}
	}

	return compactItem{
		id:              it.ID,
		addedAtUnix:     it.AddedAtUnix,
		durationMS:      it.DurationMS,
		seriesID:        it.SeriesID,
		parentID:        it.ParentID,
		title:           titleSp,
		sortTitle:       sortSp,
		originalTitle:   origSp,
		premiereDate:    ab.Add(it.PremiereDate),
		posterBlobKey:   ab.Add(it.PosterBlobKey),
		backdropBlobKey: ab.Add(it.BackdropBlobKey),
		normTitle:       normTitSp,
		normOrigTitle:   normOrigSp,
		groupNum:        it.GroupNum,
		itemNum:         it.ItemNum,
		communityRating: it.CommunityRating,
		tagOff:          tagOff,
		tagLen:          tagLen,
		releaseYear:     it.ReleaseYear,
		parentalRating:  it.ParentalRating,
		kindCode:        kc,
	}
}

// RemoveLibrary removes a library shard from the index and reclaims its RAM accounting.
func (idx *Index) RemoveLibrary(libraryID int64) {
	idx.shardsMu.Lock()
	defer idx.shardsMu.Unlock()

	ptr, ok := idx.shards[libraryID]
	if !ok {
		return
	}
	if old := ptr.Load(); old != nil {
		idx.totalMemoryBytes -= old.estimatedBytes
		idx.shardBytesAtomic.Store(idx.totalMemoryBytes)
	}
	delete(idx.shards, libraryID)
	idx.users.RemoveLibrary(libraryID)
}

// MemoryUsageBytes returns the current estimated RAM bytes held by loaded CQRS shards.
func (idx *Index) MemoryUsageBytes() int64 {
	idx.shardsMu.RLock()
	defer idx.shardsMu.RUnlock()
	return idx.totalMemoryBytes
}

// IsDegraded reports whether libraryID is registered in the index as fully degraded
// (Core Tier unloaded; all operations must fall back to Repository).
func (idx *Index) IsDegraded(libraryID int64) bool {
	sh := idx.getShard(libraryID)
	return sh != nil && sh.degraded
}

// IsSearchDegraded reports whether libraryID's Search Tier is unloaded (either
// Core-Only or fully degraded), requiring Search to fall back to Repository.
func (idx *Index) IsSearchDegraded(libraryID int64) bool {
	sh := idx.getShard(libraryID)
	return sh != nil && (sh.degraded || sh.searchDegraded)
}

// ShardGeneration returns the monotonic generation of a loaded shard (0 if absent).
func (idx *Index) ShardGeneration(libraryID int64) uint64 {
	sh := idx.getShard(libraryID)
	if sh == nil {
		return 0
	}
	return sh.generation
}

// CachedUserCount returns the number of active users currently resident in the LRU cache.
func (idx *Index) CachedUserCount() int {
	return idx.users.Len()
}

func (idx *Index) locateItem(itemID int64) itemLocation {
	shards := idx.snapshotShards()
	return locateItemInShards(shards, itemID)
}

// ApplyUserStateDelta synchronously writes a user's item playstate transition into
// the active-user LRU (or pending delta map if not yet hydrated) for instant Read-Your-Writes,
// updating only the affected library's chunked bitset without touching other libraries.
func (idx *Index) ApplyUserStateDelta(userID, itemID int64, state UserItemSummary) {
	if userID == 0 {
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		loc := idx.locateItem(itemID)
		if idx.users.ApplyDelta(userID, itemID, state, loc) {
			break
		}
	}
	idx.enforceBudgetAfterUserWrite(userID)
}

// ApplyProgressDelta synchronously merges an incremental playback position update
// into the active-user LRU (or pending delta map if not yet hydrated), preserving
// watched, favorite, and play_count metadata.
func (idx *Index) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	if userID == 0 {
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		loc := idx.locateItem(itemID)
		if idx.users.ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix, loc) {
			break
		}
	}
	idx.enforceBudgetAfterUserWrite(userID)
}

// InvalidateUser evicts a user's cached playstate bitsets so their next read
// re-hydrates from persistence (used after transactional identity merges).
func (idx *Index) InvalidateUser(userID int64) {
	if idx == nil || idx.users == nil || userID == 0 {
		return
	}
	idx.users.Invalidate(userID)
}

// InvalidateAllUsers evicts all cached user playstate bitsets.
func (idx *Index) InvalidateAllUsers() {
	if idx == nil || idx.users == nil {
		return
	}
	idx.users.InvalidateAll()
}

func (idx *Index) getShard(libraryID int64) *libraryShard {
	idx.shardsMu.RLock()
	ptr := idx.shards[libraryID]
	idx.shardsMu.RUnlock()
	if ptr == nil {
		return nil
	}
	return ptr.Load()
}

func (idx *Index) snapshotShards() []*libraryShard {
	idx.shardsMu.RLock()
	ptrs := make([]*atomic.Pointer[libraryShard], 0, len(idx.shards))
	for _, ptr := range idx.shards {
		ptrs = append(ptrs, ptr)
	}
	idx.shardsMu.RUnlock()

	out := make([]*libraryShard, 0, len(ptrs))
	for _, ptr := range ptrs {
		if sh := ptr.Load(); sh != nil {
			out = append(out, sh)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].library.ID < out[j].library.ID
	})
	return out
}

func (idx *Index) findItem(itemID int64) (*libraryShard, itemRef, bool) {
	shards := idx.snapshotShards()
	for _, sh := range shards {
		if sh.degraded {
			continue
		}
		if ref, ok := sh.lookupItem(itemID); ok {
			idx.touchShard(sh)
			return sh, ref, true
		}
	}
	return nil, itemRef{basePos: -1}, false
}

// allAccessibleShardsHealthy reports whether every library accessible to access
// is currently loaded in RAM and non-degraded. When true, an item miss in RAM
// is an authoritative ErrNotFound without hitting PostgreSQL.
func (idx *Index) allAccessibleShardsHealthy(access UserAccess) bool {
	shards := idx.snapshotShards()
	if len(shards) == 0 {
		return false
	}
	if access.AllLibraries || len(access.AllowedLibraries) == 0 {
		for _, sh := range shards {
			if sh.degraded {
				return false
			}
		}
		return true
	}
	for libID := range access.AllowedLibraries {
		sh := idx.getShard(libID)
		if sh == nil || sh.degraded {
			return false
		}
	}
	return true
}

func (idx *Index) getOrLoadUser(ctx context.Context, userID int64, loader func(context.Context, int64) (map[int64]UserItemSummary, error)) (*userEntry, error) {
	if userID == 0 {
		return nil, nil
	}
	entry, err := idx.users.GetOrLoad(ctx, userID, loader, idx.snapshotShards)
	if err != nil {
		return nil, err
	}
	idx.enforceBudgetAfterUserWrite(userID)
	return entry, nil
}

// buildHierarchyAndEuler constructs pointer-free CSR Series -> Season -> Episode and
// Album -> Track adjacency tables and Euler-Tour DFS intervals on b from b.items.
func buildHierarchyAndEuler(b *baseShard) {
	items := b.items
	n := len(items)

	b.seriesIndices = nil
	b.leafItemIDs = nil
	b.leafItemIdx = nil

	seasonsBySeriesTmp := make(map[int64][]int32)
	episodesByParentTmp := make(map[int64][]int32)
	episodesBySeriesTmp := make(map[int64][]int32)
	tracksByAlbumTmp := make(map[int64][]int32)
	directEpisodesBySeries := make(map[int64][]int32)
	var albumIndices []int32

	for i := 0; i < n; i++ {
		it := &items[i]
		idx32 := int32(i)
		switch it.kindCode {
		case kindCodeSeries:
			b.seriesIndices = append(b.seriesIndices, idx32)
		case kindCodeSeason:
			sid := it.seriesID
			if sid == 0 {
				sid = it.parentID
			}
			if sid != 0 {
				seasonsBySeriesTmp[sid] = append(seasonsBySeriesTmp[sid], idx32)
			}
		case kindCodeEpisode:
			if it.parentID != 0 {
				if pIdx, ok := b.byID.Get(it.parentID); ok && items[pIdx].kindCode == kindCodeSeason {
					episodesByParentTmp[it.parentID] = append(episodesByParentTmp[it.parentID], idx32)
				} else if it.seriesID != 0 {
					directEpisodesBySeries[it.seriesID] = append(directEpisodesBySeries[it.seriesID], idx32)
				} else {
					episodesByParentTmp[it.parentID] = append(episodesByParentTmp[it.parentID], idx32)
				}
			} else if it.seriesID != 0 {
				directEpisodesBySeries[it.seriesID] = append(directEpisodesBySeries[it.seriesID], idx32)
			}
		case kindCodeAlbum:
			albumIndices = append(albumIndices, idx32)
		case kindCodeTrack:
			if it.parentID != 0 {
				tracksByAlbumTmp[it.parentID] = append(tracksByAlbumTmp[it.parentID], idx32)
			}
		}
	}

	sortByOrder := func(list []int32) {
		sort.Slice(list, func(i, j int) bool {
			a, c := &items[list[i]], &items[list[j]]
			if a.groupNum != c.groupNum {
				return a.groupNum < c.groupNum
			}
			if a.itemNum != c.itemNum {
				return a.itemNum < c.itemNum
			}
			return a.id < c.id
		})
	}

	sort.Slice(b.seriesIndices, func(i, j int) bool {
		return items[b.seriesIndices[i]].id < items[b.seriesIndices[j]].id
	})
	for _, list := range seasonsBySeriesTmp {
		sortByOrder(list)
	}
	for _, list := range episodesByParentTmp {
		sortByOrder(list)
	}
	for _, list := range directEpisodesBySeries {
		sortByOrder(list)
	}
	sort.Slice(albumIndices, func(i, j int) bool {
		return items[albumIndices[i]].id < items[albumIndices[j]].id
	})
	for _, list := range tracksByAlbumTmp {
		sortByOrder(list)
	}

	estContainers := len(b.seriesIndices) + len(albumIndices)
	for _, list := range seasonsBySeriesTmp {
		estContainers += len(list)
	}
	eulerMap := newInt64EulerMap(estContainers)

	// Build Euler-Tour DFS intervals over playable leaves for Series -> Season -> Episode.
	for _, sIdx := range b.seriesIndices {
		seriesID := items[sIdx].id
		seriesTin := int32(len(b.leafItemIDs))
		var allEps []int32

		for _, seaIdx := range seasonsBySeriesTmp[seriesID] {
			seasonID := items[seaIdx].id
			seasonTin := int32(len(b.leafItemIDs))
			for _, epIdx := range episodesByParentTmp[seasonID] {
				epID := items[epIdx].id
				b.leafItemIDs = append(b.leafItemIDs, epID)
				b.leafItemIdx = append(b.leafItemIdx, epIdx)
				allEps = append(allEps, epIdx)
			}
			seasonTout := int32(len(b.leafItemIDs))
			eulerMap.Set(seasonID, eulerInterval{tin: seasonTin, tout: seasonTout})
		}

		for _, epIdx := range directEpisodesBySeries[seriesID] {
			epID := items[epIdx].id
			b.leafItemIDs = append(b.leafItemIDs, epID)
			b.leafItemIdx = append(b.leafItemIdx, epIdx)
			allEps = append(allEps, epIdx)
		}

		seriesTout := int32(len(b.leafItemIDs))
		eulerMap.Set(seriesID, eulerInterval{tin: seriesTin, tout: seriesTout})
		if len(allEps) > 0 {
			episodesBySeriesTmp[seriesID] = allEps
		}
	}

	// Build Euler-Tour intervals for Album -> Track.
	for _, albIdx := range albumIndices {
		albumID := items[albIdx].id
		albTin := int32(len(b.leafItemIDs))
		for _, trIdx := range tracksByAlbumTmp[albumID] {
			trID := items[trIdx].id
			b.leafItemIDs = append(b.leafItemIDs, trID)
			b.leafItemIdx = append(b.leafItemIdx, trIdx)
		}
		albTout := int32(len(b.leafItemIDs))
		eulerMap.Set(albumID, eulerInterval{tin: albTin, tout: albTout})
	}

	leafPosMap := newInt64Int32Map(len(b.leafItemIDs))
	for pos, id := range b.leafItemIDs {
		leafPosMap.Set(id, int32(pos))
	}

	b.seasonsBySeries = buildCSRInt32Index(seasonsBySeriesTmp)
	b.episodesByParent = buildCSRInt32Index(episodesByParentTmp)
	b.episodesBySeries = buildCSRInt32Index(episodesBySeriesTmp)
	b.tracksByAlbum = buildCSRInt32Index(tracksByAlbumTmp)
	b.eulerByID = eulerMap
	b.leafPosByID = leafPosMap
}

// buildLibraryShard constructs an immutable compact libraryShard wrapping a fresh
// pointer-free baseShard with flat tables, stringArena, CSR hierarchy, Euler-Tour
// intervals, and optional CSR EN+CJK N-gram index.
func buildLibraryShard(data LibraryShardData, gen uint64, maxMemoryBytes int64, buildSearch bool) *libraryShard {
	n := len(data.Items)
	items := make([]compactItem, n)
	byID := newInt64Int32Map(n)
	var kindCounts [kindCountSlots]int
	var customKinds map[int32]arenaSpan

	ab := newStringArenaBuilder(n*96, true)
	var tagSpans []arenaSpan

	for i, it := range data.Items {
		if it.SortTitle == "" {
			it.SortTitle = it.Title
		}
		normTitle := normalizeSearchText(it.Title)
		var normOrig string
		if it.OriginalTitle != "" {
			normOrig = normalizeSearchText(it.OriginalTitle)
		}
		kc := kindCodeFor(it.Kind)
		items[i] = encodeCompactItem(ab, &it, normTitle, normOrig, kc, &tagSpans)
		if kc == kindCodeCustom {
			if customKinds == nil {
				customKinds = make(map[int32]arenaSpan)
			}
			customKinds[int32(i)] = ab.Add(string(it.Kind))
		}
		byID.Set(it.ID, int32(i))
		kindCounts[int(kc)]++
	}

	b := &baseShard{
		arena:          ab.Build(),
		items:          items,
		tagSpans:       tagSpans,
		customKinds:    customKinds,
		byID:           byID,
		kindCounts:     kindCounts,
		bySortTitle:    make([]int32, n),
		byAddedDesc:    make([]int32, n),
		byPremiereDesc: make([]int32, n),
		byRatingDesc:   make([]int32, n),
	}

	for i := 0; i < n; i++ {
		idx32 := int32(i)
		b.bySortTitle[i] = idx32
		b.byAddedDesc[i] = idx32
		b.byPremiereDesc[i] = idx32
		b.byRatingDesc[i] = idx32
	}

	// Sort using zero-allocation compareLower (never allocates O(N) lowercased strings).
	sort.Slice(b.bySortTitle, func(i, j int) bool {
		ai, bi := b.bySortTitle[i], b.bySortTitle[j]
		if cmp := compareLower(b.arena.Get(items[ai].sortTitle), b.arena.Get(items[bi].sortTitle)); cmp != 0 {
			return cmp < 0
		}
		return items[ai].id < items[bi].id
	})

	sort.Slice(b.byAddedDesc, func(i, j int) bool {
		ai, bi := b.byAddedDesc[i], b.byAddedDesc[j]
		if items[ai].addedAtUnix != items[bi].addedAtUnix {
			return items[ai].addedAtUnix > items[bi].addedAtUnix
		}
		return items[ai].id > items[bi].id
	})

	sort.Slice(b.byPremiereDesc, func(i, j int) bool {
		ai, bi := b.byPremiereDesc[i], b.byPremiereDesc[j]
		aPrem := b.arena.Get(items[ai].premiereDate)
		bPrem := b.arena.Get(items[bi].premiereDate)
		aHas := aPrem != "" || items[ai].releaseYear > 0
		bHas := bPrem != "" || items[bi].releaseYear > 0
		if aHas != bHas {
			return aHas
		}
		if aPrem != bPrem {
			return aPrem > bPrem
		}
		if items[ai].releaseYear != items[bi].releaseYear {
			return items[ai].releaseYear > items[bi].releaseYear
		}
		return items[ai].id > items[bi].id
	})
	for _, pos := range b.byPremiereDesc {
		if items[pos].premiereDate.len > 0 || items[pos].releaseYear > 0 {
			b.premiereNonEmpty++
		} else {
			break
		}
	}

	sort.Slice(b.byRatingDesc, func(i, j int) bool {
		ai, bi := b.byRatingDesc[i], b.byRatingDesc[j]
		aHas := items[ai].communityRating > 0
		bHas := items[bi].communityRating > 0
		if aHas != bHas {
			return aHas
		}
		if items[ai].communityRating != items[bi].communityRating {
			return items[ai].communityRating > items[bi].communityRating
		}
		return items[ai].id > items[bi].id
	})
	for _, pos := range b.byRatingDesc {
		if items[pos].communityRating > 0 {
			b.ratingNonZero++
		} else {
			break
		}
	}

	buildHierarchyAndEuler(b)

	sh := &libraryShard{
		generation: gen,
		baseGen:    gen,
		library:    data.Library,
		degraded:   false,
		base:       b,
	}

	// Exact Core Tier footprint check before allocating Search Tier.
	sh.coreBytes = estimateCoreBytes(sh)
	if maxMemoryBytes > 0 && sh.coreBytes > maxMemoryBytes {
		return nil
	}

	if !buildSearch {
		sh.dropSearchTier()
		return sh
	}

	// Build compact EN + CJK bigram/trigram CSR index with streaming budget check.
	// If Search Tier pushes this single shard over maxMemoryBytes, drop Search Tier
	// early and return a Core-Only shard instead of failing completely.
	runningSearchBytes := int64(unsafe.Sizeof(ngramCSR{})) + 8 // sentinel offsets
	gramMap := make(map[string][]int32)
	seen := make(map[string]struct{}, 32)
	searchAborted := false
	for i := 0; i < n; i++ {
		collectBaseItemGrams(b, int32(i), seen)
		idx32 := int32(i)
		for g := range seen {
			prev := gramMap[g]
			if prev == nil {
				runningSearchBytes += int64(len(g)) + 8 // keyData + keyOff + postOff
			}
			gramMap[g] = append(prev, idx32)
			runningSearchBytes += 4
		}
		if maxMemoryBytes > 0 && sh.coreBytes+runningSearchBytes > maxMemoryBytes {
			searchAborted = true
			break
		}
	}

	if searchAborted {
		sh.dropSearchTier()
	} else {
		b.searchIdx = buildNgramCSR(gramMap)
		sh.searchBytes = b.searchIdx.MemoryBytes()
		sh.estimatedBytes = sh.coreBytes + sh.searchBytes
	}
	return sh
}

// preEstimateMinCoreBytes computes a conservative lower bound on the Core Tier
// footprint before any allocation. Never overestimates so tight budgets that fit
// exact Core Tier size are never rejected prematurely.
func preEstimateMinCoreBytes(items []ItemSummary) int64 {
	n := int64(len(items))
	total := int64(unsafe.Sizeof(libraryShard{})) + int64(unsafe.Sizeof(baseShard{}))
	total += n * int64(unsafe.Sizeof(compactItem{}))
	total += n * 16 // 4 int32 sorted slices
	if n > 0 {
		total += int64(tableCapFor(int(n))) * 12 // byID int64Int32Map
	}
	for i := range items {
		it := &items[i]
		if len(it.Title) > arenaMaxDedupLen {
			total += int64(len(it.Title))
		}
		if len(it.PosterBlobKey) > arenaMaxDedupLen {
			total += int64(len(it.PosterBlobKey))
		}
		if len(it.BackdropBlobKey) > arenaMaxDedupLen {
			total += int64(len(it.BackdropBlobKey))
		}
	}
	return total
}

func estimateBaseHierarchyBytes(b *baseShard) int64 {
	var total int64
	total += int64(len(b.seriesIndices)) * 4
	total += int64(len(b.leafItemIDs)) * 8
	total += int64(len(b.leafItemIdx)) * 4
	total += b.eulerByID.MemoryBytes()
	total += b.leafPosByID.MemoryBytes()
	total += b.seasonsBySeries.MemoryBytes()
	total += b.episodesByParent.MemoryBytes()
	total += b.episodesBySeries.MemoryBytes()
	total += b.tracksByAlbum.MemoryBytes()
	return total
}

func estimateBaseCoreBytes(b *baseShard) int64 {
	if b == nil {
		return 0
	}
	var total int64 = int64(unsafe.Sizeof(*b))
	total += int64(len(b.items)) * int64(unsafe.Sizeof(compactItem{}))
	total += b.arena.MemoryBytes()
	total += int64(len(b.tagSpans)) * int64(unsafe.Sizeof(arenaSpan{}))
	if len(b.customKinds) > 0 {
		total += int64(len(b.customKinds)) * 32
	}
	total += int64(len(b.bySortTitle)+len(b.byAddedDesc)+len(b.byPremiereDesc)+len(b.byRatingDesc)) * 4
	total += b.byID.MemoryBytes()
	total += estimateBaseHierarchyBytes(b)
	return total
}

func estimateDeltaCoreBytes(d *shardDeltaOverlay) int64 {
	if d == nil {
		return 0
	}
	total := int64(unsafe.Sizeof(*d))
	for _, di := range d.upserts {
		s := &di.summary
		total += int64(unsafe.Sizeof(*di)) + 48
		total += int64(len(s.Title) + len(s.SortTitle) + len(s.OriginalTitle) +
			len(s.PremiereDate) + len(s.PosterBlobKey) + len(s.BackdropBlobKey) +
			len(di.normTitle) + len(di.normOrig))
		for _, tag := range s.Tags {
			total += 16 + int64(len(tag))
		}
	}
	total += int64(len(d.hiddenBasePos)) * 16
	total += int64(len(d.deletedIDs)) * 20
	total += int64(len(d.bySortTitle)+len(d.byAddedDesc)+len(d.byPremiereDesc)+len(d.byRatingDesc)) * 8
	if d.hierarchyDirty {
		total += int64(len(d.affectedSeries)+len(d.affectedSeasons)+len(d.affectedAlbums)) * 20
		for _, list := range d.seasonsBySeries {
			total += 40 + int64(len(list))*int64(unsafe.Sizeof(itemRef{}))
		}
		for _, list := range d.episodesByParent {
			total += 40 + int64(len(list))*int64(unsafe.Sizeof(itemRef{}))
		}
		for _, list := range d.episodesBySeries {
			total += 40 + int64(len(list))*int64(unsafe.Sizeof(itemRef{}))
		}
		for _, list := range d.tracksByAlbum {
			total += 40 + int64(len(list))*int64(unsafe.Sizeof(itemRef{}))
		}
	}
	return total
}

func estimateCoreBytes(sh *libraryShard) int64 {
	if sh == nil || sh.degraded {
		return 0
	}
	return int64(unsafe.Sizeof(*sh)) + estimateBaseCoreBytes(sh.base) + estimateDeltaCoreBytes(sh.delta)
}

func estimateSearchBytes(sh *libraryShard) int64 {
	if sh == nil || sh.degraded || sh.searchDegraded || sh.base == nil {
		return 0
	}
	return sh.base.searchIdx.MemoryBytes()
}

func estimateShardBytes(sh *libraryShard) int64 {
	return estimateCoreBytes(sh) + estimateSearchBytes(sh)
}

// -----------------------------------------------------------------------------
// EN + CJK N-gram tokenization and shard search
// -----------------------------------------------------------------------------

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

// collectIndexGrams extracts EN + CJK bigrams/trigrams (including all interior
// Latin bigrams) from normalized text for indexing.
func collectIndexGrams(norm string, dst map[string]struct{}) {
	if norm == "" {
		return
	}
	runes := []rune(norm)
	i := 0
	for i < len(runes) {
		r := runes[i]
		if r == ' ' {
			i++
			continue
		}
		if isCJKRune(r) {
			j := i
			for j < len(runes) && isCJKRune(runes[j]) {
				j++
			}
			run := runes[i:j]
			if len(run) == 1 {
				dst[string(run)] = struct{}{}
			} else {
				for k := 0; k+2 <= len(run); k++ {
					dst[string(run[k:k+2])] = struct{}{}
				}
				for k := 0; k+3 <= len(run); k++ {
					dst[string(run[k:k+3])] = struct{}{}
				}
			}
			i = j
			continue
		}

		j := i
		for j < len(runes) && runes[j] != ' ' && !isCJKRune(runes[j]) {
			j++
		}
		run := runes[i:j]
		if len(run) == 1 {
			dst[string(run)] = struct{}{}
		} else {
			for k := 0; k+2 <= len(run); k++ {
				dst[string(run[k:k+2])] = struct{}{}
			}
			for k := 0; k+3 <= len(run); k++ {
				dst[string(run[k:k+3])] = struct{}{}
			}
		}
		i = j
	}
}

// extractQueryGrams extracts selective N-grams for a normalized search query.
// Returns nil if the query contains only single-character tokens (handled via
// O(log N + K) sorted prefix binary search + bounded CSR prefix lookup).
func extractQueryGrams(norm string) []string {
	if norm == "" {
		return nil
	}
	seen := make(map[string]struct{}, 16)
	runes := []rune(norm)
	i := 0
	for i < len(runes) {
		r := runes[i]
		if r == ' ' {
			i++
			continue
		}
		if isCJKRune(r) {
			j := i
			for j < len(runes) && isCJKRune(runes[j]) {
				j++
			}
			run := runes[i:j]
			if len(run) >= 3 {
				for k := 0; k+3 <= len(run); k++ {
					seen[string(run[k:k+3])] = struct{}{}
				}
			} else if len(run) == 2 {
				seen[string(run)] = struct{}{}
			}
			i = j
			continue
		}

		j := i
		for j < len(runes) && runes[j] != ' ' && !isCJKRune(runes[j]) {
			j++
		}
		run := runes[i:j]
		if len(run) >= 3 {
			for k := 0; k+3 <= len(run); k++ {
				seen[string(run[k:k+3])] = struct{}{}
			}
		} else if len(run) == 2 {
			seen[string(run)] = struct{}{}
		}
		i = j
	}
	if len(seen) == 0 {
		return nil
	}
	grams := make([]string, 0, len(seen))
	for g := range seen {
		grams = append(grams, g)
	}
	return grams
}

// extractFuzzyBigrams extracts all overlapping 2-rune bigrams (plus unigrams for 1-rune runs)
// from a normalized query for relaxed typo-tolerant candidate generation.
func extractFuzzyBigrams(norm string) []string {
	if norm == "" {
		return nil
	}
	seen := make(map[string]struct{}, 16)
	runes := []rune(norm)
	i := 0
	for i < len(runes) {
		r := runes[i]
		if r == ' ' {
			i++
			continue
		}
		if isCJKRune(r) {
			j := i
			for j < len(runes) && isCJKRune(runes[j]) {
				j++
			}
			run := runes[i:j]
			if len(run) == 1 {
				seen[string(run)] = struct{}{}
			} else {
				for k := 0; k+2 <= len(run); k++ {
					seen[string(run[k:k+2])] = struct{}{}
				}
			}
			i = j
			continue
		}
		j := i
		for j < len(runes) && runes[j] != ' ' && !isCJKRune(runes[j]) {
			j++
		}
		run := runes[i:j]
		if len(run) == 1 {
			seen[string(run)] = struct{}{}
		} else {
			for k := 0; k+2 <= len(run); k++ {
				seen[string(run[k:k+2])] = struct{}{}
			}
		}
		i = j
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for g := range seen {
		out = append(out, g)
	}
	return out
}

type searchCandidate struct {
	shard *libraryShard
	ref   itemRef
	score int
}

func parseQueryYear(qNorm string) int16 {
	if len(qNorm) != 4 {
		return 0
	}
	var y int
	for i := 0; i < 4; i++ {
		c := qNorm[i]
		if c < '0' || c > '9' {
			return 0
		}
		y = y*10 + int(c-'0')
	}
	if y <= 0 || y > math.MaxInt16 {
		return 0
	}
	return int16(y)
}

// compareLower compares strings a and b in Unicode lowercase order with ZERO
// heap allocations for both ASCII and multi-byte UTF-8 strings.
func compareLower(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ca, cb := a[i], b[i]
		if ca >= 0x80 || cb >= 0x80 {
			return compareLowerUTF8(a[i:], b[i:])
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

func compareLowerUTF8(a, b string) int {
	for len(a) > 0 && len(b) > 0 {
		ra, sa := utf8.DecodeRuneInString(a)
		rb, sb := utf8.DecodeRuneInString(b)
		la := unicode.ToLower(ra)
		lb := unicode.ToLower(rb)
		if la != lb {
			if la < lb {
				return -1
			}
			return 1
		}
		a = a[sa:]
		b = b[sb:]
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

// hasLowerPrefix reports whether lowercase(s) starts with already-lowercased prefix
// with zero heap allocations.
func hasLowerPrefix(s, lowerPrefix string) bool {
	if len(lowerPrefix) == 0 {
		return true
	}
	i := 0
	for len(lowerPrefix) > 0 {
		if i >= len(s) {
			return false
		}
		cs := s[i]
		cp := lowerPrefix[0]
		if cs < 0x80 && cp < 0x80 {
			if cs >= 'A' && cs <= 'Z' {
				cs += 'a' - 'A'
			}
			if cs != cp {
				return false
			}
			i++
			lowerPrefix = lowerPrefix[1:]
			continue
		}
		rs, ss := utf8.DecodeRuneInString(s[i:])
		rp, sp := utf8.DecodeRuneInString(lowerPrefix)
		if unicode.ToLower(rs) != rp {
			return false
		}
		i += ss
		lowerPrefix = lowerPrefix[sp:]
	}
	return true
}

type searchTopHit struct {
	shard     *libraryShard
	ref       itemRef
	score     int
	sortTitle string
	id        int64
}

// searchTopK maintains the best `limit` search hits in a min-heap ordered so
// index 0 is the worst retained hit (lowest score, or highest sortTitle/id on tie).
type searchTopK struct {
	limit int
	hits  []searchTopHit
}

func newSearchTopK(limit int) searchTopK {
	if limit <= 0 {
		limit = 25
	}
	return searchTopK{
		limit: limit,
		hits:  make([]searchTopHit, 0, min(limit, 64)),
	}
}

// hitBetter reports whether a ranks strictly ahead of b in final search order.
func hitBetter(a, b searchTopHit) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if cmp := compareLower(a.sortTitle, b.sortTitle); cmp != 0 {
		return cmp < 0
	}
	return a.id < b.id
}

func (k *searchTopK) push(sh *libraryShard, ref itemRef, score int) {
	if len(k.hits) >= k.limit && score < k.hits[0].score {
		return
	}
	cand := searchTopHit{
		shard:     sh,
		ref:       ref,
		score:     score,
		sortTitle: sh.refSortTitle(ref),
		id:        sh.refID(ref),
	}
	if len(k.hits) < k.limit {
		k.hits = append(k.hits, cand)
		k.siftUp(len(k.hits) - 1)
		return
	}
	if hitBetter(cand, k.hits[0]) {
		k.hits[0] = cand
		k.siftDown(0)
	}
}

func (k *searchTopK) siftUp(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if hitBetter(k.hits[p], k.hits[i]) {
			k.hits[p], k.hits[i] = k.hits[i], k.hits[p]
			i = p
		} else {
			break
		}
	}
}

func (k *searchTopK) siftDown(i int) {
	n := len(k.hits)
	for {
		l := 2*i + 1
		if l >= n {
			break
		}
		worst := l
		if r := l + 1; r < n && hitBetter(k.hits[l], k.hits[r]) {
			worst = r
		}
		if hitBetter(k.hits[i], k.hits[worst]) {
			k.hits[i], k.hits[worst] = k.hits[worst], k.hits[i]
			i = worst
		} else {
			break
		}
	}
}

func (k *searchTopK) sortedHits() []searchTopHit {
	sort.Slice(k.hits, func(i, j int) bool {
		return hitBetter(k.hits[i], k.hits[j])
	})
	return k.hits
}

func (sh *libraryShard) searchInto(qNorm string, qTokens []string, qGrams []string, qYear int16, access UserAccess, kindSet map[ItemKind]struct{}, top *searchTopK) {
	if sh.degraded || sh.searchDegraded || sh.totalItems() == 0 || !access.AllowsLibrary(sh.library.ID) {
		return
	}

	if len(qGrams) == 0 {
		sh.searchSingleCharInto(qNorm, qTokens, qYear, access, kindSet, top)
		return
	}

	// 1. Search immutable base.searchIdx (skipping hiddenBasePos if delta != nil).
	var baseCandidates []int32
	switch len(qGrams) {
	case 1:
		baseCandidates = sh.base.searchIdx.Lookup(qGrams[0])
	default:
		lists := make([][]int32, 0, len(qGrams))
		allFound := true
		for _, g := range qGrams {
			p := sh.base.searchIdx.Lookup(g)
			if len(p) == 0 {
				allFound = false
				break
			}
			lists = append(lists, p)
		}
		if allFound {
			sort.Slice(lists, func(i, j int) bool {
				return len(lists[i]) < len(lists[j])
			})
			baseCandidates = intersectSortedInt32(lists)
		}
	}

	var hidden map[int32]struct{}
	if sh.delta != nil {
		hidden = sh.delta.hiddenBasePos
	}
	for _, pos := range baseCandidates {
		if len(hidden) > 0 {
			if _, skip := hidden[pos]; skip {
				continue
			}
		}
		if len(kindSet) > 0 {
			if _, ok := kindSet[sh.baseItemKind(pos)]; !ok {
				continue
			}
		}
		if !allowsCompactItem(access, sh, pos) {
			continue
		}
		score := scoreBaseSearchMatch(sh, pos, qNorm, qTokens, qYear)
		if score > 0 {
			top.push(sh, baseRef(pos), score)
		}
	}

	// 2. Scan small delta overlay upserts (at most maxDeltaOverlay items).
	if sh.delta != nil && len(sh.delta.bySortTitle) > 0 {
		for _, di := range sh.delta.bySortTitle {
			if len(kindSet) > 0 {
				if _, ok := kindSet[di.summary.Kind]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&di.summary) {
				continue
			}
			score := scoreSearchMatch(&di.summary, di.normTitle, di.normOrig, qNorm, qTokens)
			if score > 0 {
				top.push(sh, deltaRef(di), score)
			}
		}
	}
}

// searchSingleCharInto handles single-character (or all-1-char-token) queries in
// O(log N + K) instead of linearly scanning every item in the shard:
//  1. Unigram lookup in base.searchIdx (exact 1-char word tokens like "X" or "A").
//  2. Binary search on sorted base.bySortTitle prefix range with early stop once
//     top-K prefix matches (score >= 80) are satisfied.
//  3. Bounded CSR prefix scan (ForEachPrefixPosting) only if top-K still needs hits
//     (e.g., CJK titles with English SortTitle, diacritics, or OriginalTitle matches).
//  4. Scan small delta.upserts (<= maxDeltaOverlay items).
func (sh *libraryShard) searchSingleCharInto(qNorm string, qTokens []string, qYear int16, access UserAccess, kindSet map[ItemKind]struct{}, top *searchTopK) {
	if len(qTokens) == 0 {
		return
	}
	p0 := qTokens[0]
	var hidden map[int32]struct{}
	if sh.delta != nil {
		hidden = sh.delta.hiddenBasePos
	}

	var seenBase map[int32]struct{}
	evalBase := func(pos int32, dedup bool) {
		if len(hidden) > 0 {
			if _, skip := hidden[pos]; skip {
				return
			}
		}
		if dedup {
			if seenBase == nil {
				seenBase = make(map[int32]struct{}, top.limit*2)
			}
			if _, dup := seenBase[pos]; dup {
				return
			}
			seenBase[pos] = struct{}{}
		}
		if len(kindSet) > 0 {
			if _, ok := kindSet[sh.baseItemKind(pos)]; !ok {
				return
			}
		}
		if !allowsCompactItem(access, sh, pos) {
			return
		}
		score := scoreBaseSearchMatch(sh, pos, qNorm, qTokens, qYear)
		if score > 0 {
			top.push(sh, baseRef(pos), score)
		}
	}

	// Step 1: Exact unigram hits from base.searchIdx (e.g. "a" in "A Quiet Place", "x" in "X-Men").
	unigramHits := sh.base.searchIdx.Lookup(p0)
	maxUnigramWalk := max(top.limit*64, 4096)
	for i, pos := range unigramHits {
		if i >= maxUnigramWalk && len(top.hits) >= top.limit {
			break
		}
		evalBase(pos, true)
	}

	// Step 2: O(log N + K) binary search on base.bySortTitle prefix range.
	bySort := sh.base.bySortTitle
	lo := sort.Search(len(bySort), func(i int) bool {
		return compareLower(sh.baseItemSortTitle(bySort[i]), p0) >= 0
	})
	maxPrefixWalk := max(top.limit*64, 4096)
	walked := 0
	needDedup := len(seenBase) > 0
	for i := lo; i < len(bySort); i++ {
		pos := bySort[i]
		if !hasLowerPrefix(sh.baseItemSortTitle(pos), p0) {
			break
		}
		// bySortTitle is already ordered by (lower(sortTitle), id), so once top-K is full
		// with score >= 80, later prefix items (score <= 80) cannot enter top-K.
		if len(top.hits) >= top.limit && top.hits[0].score >= 80 {
			break
		}
		walked++
		if walked > maxPrefixWalk && len(top.hits) >= top.limit {
			break
		}
		evalBase(pos, needDedup)
	}

	// Step 3: If top-K is not yet full with high-confidence hits, check bounded CSR
	// prefix postings (handles CJK titles with English SortTitle, OriginalTitle, Tags).
	if len(top.hits) < top.limit {
		// Record already-pushed base hits so Step 3 never duplicates Step 2 hits.
		if seenBase == nil && len(top.hits) > 0 {
			seenBase = make(map[int32]struct{}, len(top.hits)*2)
			for _, h := range top.hits {
				if h.shard == sh && h.ref.basePos >= 0 {
					seenBase[h.ref.basePos] = struct{}{}
				}
			}
		}
		maxCSRPostings := max(top.limit*64, 2048)
		sh.base.searchIdx.ForEachPrefixPosting(p0, maxCSRPostings, func(pos int32) bool {
			evalBase(pos, true)
			return true
		})
	}

	// Step 4: Check small delta overlay upserts (<= maxDeltaOverlay items).
	if sh.delta != nil && len(sh.delta.bySortTitle) > 0 {
		for _, di := range sh.delta.bySortTitle {
			if len(kindSet) > 0 {
				if _, ok := kindSet[di.summary.Kind]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&di.summary) {
				continue
			}
			score := scoreSearchMatch(&di.summary, di.normTitle, di.normOrig, qNorm, qTokens)
			if score > 0 {
				top.push(sh, deltaRef(di), score)
			}
		}
	}
}

// searchFuzzy performs a bounded relaxed-gram union (>= 60% selective bigram overlap,
// skipping ultra-high-frequency bigrams > maxFuzzyGramPostings and capping the
// accumulator at maxFuzzyAccumEntries) scored with Levenshtein edit distance <= 1
// (or <= 2 for queries >= 8 runes).
func (sh *libraryShard) searchFuzzy(qNorm string, qTokens []string, access UserAccess, kindSet map[ItemKind]struct{}) []searchCandidate {
	if sh.degraded || sh.searchDegraded || sh.totalItems() == 0 || !access.AllowsLibrary(sh.library.ID) {
		return nil
	}
	qRuneLen := utf8.RuneCountInString(qNorm)
	if qRuneLen < 4 {
		return nil
	}

	fuzzyGrams := extractFuzzyBigrams(qNorm)
	if len(fuzzyGrams) == 0 {
		return nil
	}

	maxDist := 1
	if qRuneLen >= 8 {
		maxDist = 2
	}
	qRunes := []rune(qNorm)
	qTokRunes := make([][]rune, len(qTokens))
	for i, tok := range qTokens {
		qTokRunes[i] = []rune(tok)
	}

	var hidden map[int32]struct{}
	if sh.delta != nil {
		hidden = sh.delta.hiddenBasePos
	}

	type gramList struct {
		list []int32
	}
	allLists := make([]gramList, 0, len(fuzzyGrams))
	selective := make([]gramList, 0, len(fuzzyGrams))
	for _, g := range fuzzyGrams {
		p := sh.base.searchIdx.Lookup(g)
		if len(p) == 0 {
			continue
		}
		allLists = append(allLists, gramList{list: p})
		if len(p) <= maxFuzzyGramPostings {
			selective = append(selective, gramList{list: p})
		}
	}

	var out []searchCandidate
	if len(allLists) > 0 {
		skippedHighFreq := false
		active := selective
		if len(active) == 0 {
			// All bigrams were ultra-high-frequency: pick up to 2 shortest lists, truncated to cap.
			sort.Slice(allLists, func(i, j int) bool {
				return len(allLists[i].list) < len(allLists[j].list)
			})
			if len(allLists) > 2 {
				allLists = allLists[:2]
			}
			for i := range allLists {
				if len(allLists[i].list) > maxFuzzyGramPostings {
					allLists[i].list = allLists[i].list[:maxFuzzyGramPostings]
				}
			}
			active = allLists
			skippedHighFreq = true
		} else {
			if len(active) < len(fuzzyGrams) {
				skippedHighFreq = true
			}
			sort.Slice(active, func(i, j int) bool {
				return len(active[i].list) < len(active[j].list)
			})
		}

		ratio := 0.6
		if skippedHighFreq {
			ratio = 0.5
		}
		minHits := int(math.Ceil(float64(len(active)) * ratio))
		if minHits < 1 {
			minHits = 1
		}

		initCap := min(len(active[0].list), maxFuzzyAccumEntries)
		if initCap < 64 {
			initCap = 64
		}
		counts := make(map[int32]int, initCap)
		for _, gl := range active {
			for _, pos := range gl.list {
				if len(hidden) > 0 {
					if _, skip := hidden[pos]; skip {
						continue
					}
				}
				if c, exists := counts[pos]; exists {
					counts[pos] = c + 1
				} else if len(counts) < maxFuzzyAccumEntries {
					counts[pos] = 1
				}
			}
		}

		type fuzzyCand struct {
			pos     int32
			overlap int
		}
		cands := make([]fuzzyCand, 0, min(len(counts), maxFuzzyCandidates))
		for pos, c := range counts {
			if c >= minHits {
				cands = append(cands, fuzzyCand{pos: pos, overlap: c})
			}
		}
		if len(cands) > maxFuzzyCandidates {
			sort.Slice(cands, func(i, j int) bool {
				if cands[i].overlap != cands[j].overlap {
					return cands[i].overlap > cands[j].overlap
				}
				return cands[i].pos < cands[j].pos
			})
			cands = cands[:maxFuzzyCandidates]
		}

		out = make([]searchCandidate, 0, min(len(cands), 16))
		for _, c := range cands {
			if len(kindSet) > 0 {
				if _, ok := kindSet[sh.baseItemKind(c.pos)]; !ok {
					continue
				}
			}
			if !allowsCompactItem(access, sh, c.pos) {
				continue
			}
			score := scoreFuzzyMatch(sh.baseItemNormTitle(c.pos), sh.baseItemNormOrigTitle(c.pos), qRunes, qTokRunes, maxDist)
			if score <= 0 {
				continue
			}
			out = append(out, searchCandidate{shard: sh, ref: baseRef(c.pos), score: score})
		}
	}

	// Also evaluate delta overlay upserts (<= maxDeltaOverlay items).
	if sh.delta != nil && len(sh.delta.bySortTitle) > 0 {
		for _, di := range sh.delta.bySortTitle {
			if len(kindSet) > 0 {
				if _, ok := kindSet[di.summary.Kind]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&di.summary) {
				continue
			}
			score := scoreFuzzyMatch(di.normTitle, di.normOrig, qRunes, qTokRunes, maxDist)
			if score <= 0 {
				continue
			}
			out = append(out, searchCandidate{shard: sh, ref: deltaRef(di), score: score})
		}
	}

	return out
}

func scoreFuzzyMatch(normTitle, normOrig string, qRunes []rune, qTokRunes [][]rune, maxDist int) int {
	best := scoreFuzzyField(normTitle, qRunes, qTokRunes, maxDist)
	if normOrig != "" {
		if s := scoreFuzzyField(normOrig, qRunes, qTokRunes, maxDist); s > best {
			best = s
		}
	}
	return best
}

func scoreFuzzyField(field string, qRunes []rune, qTokRunes [][]rune, maxDist int) int {
	if field == "" {
		return 0
	}
	best := 0
	fieldRunes := []rune(field)
	if d := levenshteinWithin(qRunes, fieldRunes, maxDist); d <= maxDist {
		best = 24 - d*6
	}

	words := strings.Fields(field)
	if len(qTokRunes) == 1 {
		for _, w := range words {
			if d := levenshteinWithin(qRunes, []rune(w), maxDist); d <= maxDist {
				if s := 22 - d*6; s > best {
					best = s
				}
			}
		}
		return best
	}

	if len(qTokRunes) > 1 && len(words) >= len(qTokRunes) {
		wordRunes := make([][]rune, len(words))
		for i, w := range words {
			wordRunes[i] = []rune(w)
		}
		totalDist := 0
		matchedAll := true
		for _, qt := range qTokRunes {
			budget := maxDist - totalDist
			tokMin := budget + 1
			for _, wr := range wordRunes {
				if d := levenshteinWithin(qt, wr, budget); d < tokMin {
					tokMin = d
					if tokMin == 0 {
						break
					}
				}
			}
			if tokMin > budget {
				matchedAll = false
				break
			}
			totalDist += tokMin
		}
		if matchedAll && totalDist <= maxDist {
			if s := 20 - totalDist*6; s > best {
				best = s
			}
		}
	}
	return best
}

func scoreBaseSearchMatch(sh *libraryShard, pos int32, qNorm string, qTokens []string, qYear int16) int {
	b := sh.base
	it := &b.items[pos]
	normTitle := b.arena.Get(it.normTitle)
	normOrig := b.arena.Get(it.normOrigTitle)

	best := scoreFieldMatch(normTitle, qNorm, qTokens)
	if normOrig != "" {
		if s := scoreFieldMatch(normOrig, qNorm, qTokens); s > best {
			best = s
		}
	}
	if best == 0 && len(qTokens) > 1 && normOrig != "" {
		combined := normTitle + " " + normOrig
		if allTokensPresent(combined, qTokens) {
			best = 35
		}
	}

	// Year and tag boosts cap at score 30; skip them when title/original title already scored >= 30.
	if best < 30 {
		if qYear > 0 && it.releaseYear == qYear {
			best = 30
		}
		if best < 30 && it.tagLen > 0 {
			base := int(it.tagOff)
			for i := 0; i < int(it.tagLen); i++ {
				nt := normalizeSearchText(b.arena.Get(b.tagSpans[base+i]))
				if nt == "" {
					continue
				}
				if nt == qNorm && best < 30 {
					best = 30
					break
				} else if strings.HasPrefix(nt, qNorm) && best < 28 {
					best = 28
				} else if strings.Contains(nt, qNorm) && best < 25 {
					best = 25
				}
			}
		}
	}
	if best == 0 && len(qTokens) > 1 && (it.tagLen > 0 || it.releaseYear > 0) {
		var sb strings.Builder
		sb.WriteString(normTitle)
		if normOrig != "" {
			sb.WriteByte(' ')
			sb.WriteString(normOrig)
		}
		if it.tagLen > 0 {
			base := int(it.tagOff)
			for i := 0; i < int(it.tagLen); i++ {
				if nt := normalizeSearchText(b.arena.Get(b.tagSpans[base+i])); nt != "" {
					sb.WriteByte(' ')
					sb.WriteString(nt)
				}
			}
		}
		if it.releaseYear > 0 {
			sb.WriteByte(' ')
			sb.WriteString(strconv.Itoa(int(it.releaseYear)))
		}
		if allTokensPresent(sb.String(), qTokens) {
			best = 32
		}
	}
	return best
}

func scoreSearchMatch(it *ItemSummary, normTitle, normOrig, qNorm string, qTokens []string) int {
	best := scoreFieldMatch(normTitle, qNorm, qTokens)
	if normOrig != "" {
		if s := scoreFieldMatch(normOrig, qNorm, qTokens); s > best {
			best = s
		}
	}
	if best == 0 && len(qTokens) > 1 && normOrig != "" {
		combined := normTitle + " " + normOrig
		if allTokensPresent(combined, qTokens) {
			best = 35
		}
	}

	if it != nil {
		if it.ReleaseYear > 0 {
			yearStr := strconv.Itoa(int(it.ReleaseYear))
			if yearStr == qNorm && best < 30 {
				best = 30
			}
		}
		for _, tag := range it.Tags {
			nt := normalizeSearchText(tag)
			if nt == "" {
				continue
			}
			if nt == qNorm && best < 30 {
				best = 30
			} else if strings.HasPrefix(nt, qNorm) && best < 28 {
				best = 28
			} else if strings.Contains(nt, qNorm) && best < 25 {
				best = 25
			}
		}
		if best == 0 && len(qTokens) > 1 && (len(it.Tags) > 0 || it.ReleaseYear > 0) {
			var b strings.Builder
			b.WriteString(normTitle)
			if normOrig != "" {
				b.WriteByte(' ')
				b.WriteString(normOrig)
			}
			for _, tag := range it.Tags {
				if nt := normalizeSearchText(tag); nt != "" {
					b.WriteByte(' ')
					b.WriteString(nt)
				}
			}
			if it.ReleaseYear > 0 {
				b.WriteByte(' ')
				b.WriteString(strconv.Itoa(int(it.ReleaseYear)))
			}
			if allTokensPresent(b.String(), qTokens) {
				best = 32
			}
		}
	}
	return best
}

func scoreFieldMatch(field, qNorm string, qTokens []string) int {
	if field == "" {
		return 0
	}
	if field == qNorm {
		return 100
	}
	if strings.HasPrefix(field, qNorm) {
		return 80
	}
	if strings.Contains(field, " "+qNorm) {
		return 65
	}
	if strings.Contains(field, qNorm) {
		return 50
	}
	if len(qTokens) > 1 && allTokensPresent(field, qTokens) {
		return 40
	}
	return 0
}

func allTokensPresent(field string, tokens []string) bool {
	for _, tok := range tokens {
		if !strings.Contains(field, tok) {
			return false
		}
	}
	return true
}

func intersectSortedInt32(lists [][]int32) []int32 {
	if len(lists) == 0 {
		return nil
	}
	cur := make([]int32, len(lists[0]))
	copy(cur, lists[0])
	for _, next := range lists[1:] {
		if len(cur) == 0 {
			return nil
		}
		dst := cur[:0]
		i, j := 0, 0
		for i < len(cur) && j < len(next) {
			if cur[i] == next[j] {
				dst = append(dst, cur[i])
				i++
				j++
			} else if cur[i] < next[j] {
				i++
			} else {
				j++
			}
		}
		cur = dst
	}
	return cur
}

// hydrateItemUserState populates UserState for a single item, using per-library
// chunkedBitset Euler-Tour range counting for unaffected containers, incremental
// delta child lists for delta-affected containers, and direct lookup for playable items.
func hydrateItemUserState(sh *libraryShard, ref itemRef, it *ItemSummary, u *userEntry, access UserAccess) UserItemSummary {
	var st UserItemSummary
	if u != nil {
		if sh != nil {
			st, _ = u.getStateInShard(sh, ref)
		} else {
			st, _ = u.getState(it.ID)
		}
	}

	if !it.Kind.IsContainer() || sh == nil || sh.base == nil {
		return st
	}

	// If this container's hierarchy was modified in sh.delta, compute exact counts
	// over the small updated child list.
	if sh.delta != nil && sh.delta.hierarchyDirty {
		var children []itemRef
		affected := false
		switch it.Kind {
		case KindSeries:
			if _, ok := sh.delta.affectedSeries[it.ID]; ok {
				children = sh.delta.episodesBySeries[it.ID]
				affected = true
			}
		case KindSeason:
			if _, ok := sh.delta.affectedSeasons[it.ID]; ok {
				children = sh.delta.episodesByParent[it.ID]
				affected = true
			}
		case KindAlbum:
			if _, ok := sh.delta.affectedAlbums[it.ID]; ok {
				children = sh.delta.tracksByAlbum[it.ID]
				affected = true
			}
		}
		if affected {
			hasFilters := access.HasItemFilters()
			var accessibleTotal, watchedCount int32
			if u != nil {
				u.mu.RLock()
			}
			for _, childRef := range children {
				if hasFilters && !sh.allowsRef(access, childRef) {
					continue
				}
				accessibleTotal++
				if u != nil && u.isWatchedInShardLocked(sh, childRef) {
					watchedCount++
				}
			}
			if u != nil {
				u.mu.RUnlock()
			}
			if accessibleTotal == 0 {
				st.UnplayedCount = 0
				st.PlayedPercent = 0
				st.Watched = false
				return st
			}
			st.UnplayedCount = accessibleTotal - watchedCount
			st.PlayedPercent = float32(watchedCount) * 100.0 / float32(accessibleTotal)
			st.Watched = st.UnplayedCount == 0
			return st
		}
	}

	iv, ok := sh.base.eulerByID.Get(it.ID)
	if !ok {
		return st
	}
	total := iv.tout - iv.tin
	if total <= 0 {
		st.UnplayedCount = 0
		st.PlayedPercent = 0
		return st
	}

	if !access.HasItemFilters() {
		watchedCount := u.countWatchedRangeForShard(sh, iv.tin, iv.tout)
		st.UnplayedCount = total - watchedCount
		st.PlayedPercent = float32(watchedCount) * 100.0 / float32(total)
		st.Watched = st.UnplayedCount == 0 && total > 0
		return st
	}

	// Policy-filtered subtree count (parental rating / blocked tags active):
	// scan only this container's contiguous Euler-Tour leaf slice with zero allocations.
	var accessibleTotal, watchedCount int32
	if u != nil {
		u.mu.RLock()
	}
	for p := iv.tin; p < iv.tout; p++ {
		leafRef, live := sh.resolveBasePos(sh.base.leafItemIdx[p])
		if !live || !sh.allowsRef(access, leafRef) {
			continue
		}
		accessibleTotal++
		if u != nil && u.isWatchedInShardLocked(sh, leafRef) {
			watchedCount++
		}
	}
	if u != nil {
		u.mu.RUnlock()
	}

	if accessibleTotal == 0 {
		st.UnplayedCount = 0
		st.PlayedPercent = 0
		st.Watched = false
		return st
	}
	st.UnplayedCount = accessibleTotal - watchedCount
	st.PlayedPercent = float32(watchedCount) * 100.0 / float32(accessibleTotal)
	st.Watched = st.UnplayedCount == 0
	return st
}
