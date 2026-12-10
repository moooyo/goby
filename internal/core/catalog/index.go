package catalog

import (
	"context"
	"maps"
	"math"
	"slices"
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
	// DefaultMaxMemoryBytes is the default CQRS RAM budget across all loaded library shards (256 MiB).
	DefaultMaxMemoryBytes int64 = 256 << 20
	// DefaultMaxCachedUsers is the default active-user LRU capacity (explicitly beyond 4,096).
	DefaultMaxCachedUsers int = 16384
	// maxPatchItems is the upper bound on item count for incremental Copy-on-Write shard patching.
	maxPatchItems int = 64
	// maxFuzzyCandidates bounds candidate Levenshtein evaluations on typo-tolerant fallback search.
	maxFuzzyCandidates int = 256
)

// IndexConfig configures memory and user-cache budgets for the sharded CQRS Index.
type IndexConfig struct {
	MaxMemoryBytes int64
	MaxCachedUsers int
}

// IndexStats reports live operational metrics for the sharded CQRS Index.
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

// compactItem is a pointer-free (noscan) 128-byte item record stored inside libraryShard.
// All variable-length text is packed into sh.arena (stringArena), reducing GC pointers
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

// libraryShard is an immutable copy-on-write CQRS snapshot for a single library.
// Updating a library swaps only that library's atomic.Pointer[libraryShard].
type libraryShard struct {
	generation     uint64
	library        LibraryView
	degraded       bool
	searchDegraded bool
	coreBytes      int64
	searchBytes    int64
	estimatedBytes int64
	lastAccessUnix atomic.Int64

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

	// Search Tier: compact CSR inverted index + small immutable CoW delta overlay.
	// Both are nil when searchDegraded == true.
	searchIdx   *ngramCSR
	searchDelta *searchDeltaOverlay
}

func cloneShardShell(old *libraryShard) *libraryShard {
	next := &libraryShard{
		generation:       old.generation,
		library:          old.library,
		degraded:         old.degraded,
		searchDegraded:   old.searchDegraded,
		coreBytes:        old.coreBytes,
		searchBytes:      old.searchBytes,
		estimatedBytes:   old.estimatedBytes,
		arena:            old.arena,
		items:            old.items,
		tagSpans:         old.tagSpans,
		customKinds:      old.customKinds,
		byID:             old.byID,
		kindCounts:       old.kindCounts,
		bySortTitle:      old.bySortTitle,
		byAddedDesc:      old.byAddedDesc,
		byPremiereDesc:   old.byPremiereDesc,
		premiereNonEmpty: old.premiereNonEmpty,
		byRatingDesc:     old.byRatingDesc,
		ratingNonZero:    old.ratingNonZero,
		seriesIndices:    old.seriesIndices,
		seasonsBySeries:  old.seasonsBySeries,
		episodesByParent: old.episodesByParent,
		episodesBySeries: old.episodesBySeries,
		tracksByAlbum:    old.tracksByAlbum,
		eulerByID:        old.eulerByID,
		leafItemIDs:      old.leafItemIDs,
		leafItemIdx:      old.leafItemIdx,
		leafPosByID:      old.leafPosByID,
		searchIdx:        old.searchIdx,
		searchDelta:      old.searchDelta,
	}
	next.lastAccessUnix.Store(old.lastAccessUnix.Load())
	return next
}

func (sh *libraryShard) dropSearchTier() {
	sh.searchIdx = nil
	sh.searchDelta = nil
	sh.searchDegraded = true
	sh.searchBytes = 0
	sh.estimatedBytes = sh.coreBytes
}

func (sh *libraryShard) kindCount(k ItemKind) (int, bool) {
	slot := kindSlot(k)
	if slot >= 7 {
		return 0, false
	}
	return sh.kindCounts[slot], true
}

func (sh *libraryShard) itemKind(pos int32) ItemKind {
	c := sh.items[pos].kindCode
	if c < 7 {
		return canonicalKinds[c]
	}
	if sh.customKinds != nil {
		if sp, ok := sh.customKinds[pos]; ok {
			return ItemKind(sh.arena.Get(sp))
		}
	}
	return ""
}

func (sh *libraryShard) itemTitle(pos int32) string {
	return sh.arena.Get(sh.items[pos].title)
}

func (sh *libraryShard) itemSortTitle(pos int32) string {
	return sh.arena.Get(sh.items[pos].sortTitle)
}

func (sh *libraryShard) itemOriginalTitle(pos int32) string {
	return sh.arena.Get(sh.items[pos].originalTitle)
}

func (sh *libraryShard) itemPremiereDate(pos int32) string {
	return sh.arena.Get(sh.items[pos].premiereDate)
}

func (sh *libraryShard) itemNormTitle(pos int32) string {
	return sh.arena.Get(sh.items[pos].normTitle)
}

func (sh *libraryShard) itemNormOrigTitle(pos int32) string {
	return sh.arena.Get(sh.items[pos].normOrigTitle)
}

func (sh *libraryShard) materializeItem(pos int32) ItemSummary {
	it := &sh.items[pos]
	var tags []string
	if it.tagLen > 0 {
		tags = make([]string, it.tagLen)
		base := int(it.tagOff)
		for i := 0; i < int(it.tagLen); i++ {
			tags[i] = sh.arena.Get(sh.tagSpans[base+i])
		}
	}
	return ItemSummary{
		ID:              it.id,
		LibraryID:       sh.library.ID,
		Kind:            sh.itemKind(pos),
		Title:           sh.arena.Get(it.title),
		SortTitle:       sh.arena.Get(it.sortTitle),
		OriginalTitle:   sh.arena.Get(it.originalTitle),
		ReleaseYear:     it.releaseYear,
		PremiereDate:    sh.arena.Get(it.premiereDate),
		ParentalRating:  it.parentalRating,
		CommunityRating: it.communityRating,
		AddedAtUnix:     it.addedAtUnix,
		PosterBlobKey:   sh.arena.Get(it.posterBlobKey),
		BackdropBlobKey: sh.arena.Get(it.backdropBlobKey),
		DurationMS:      it.durationMS,
		SeriesID:        it.seriesID,
		ParentID:        it.parentID,
		GroupNum:        it.groupNum,
		ItemNum:         it.itemNum,
		Tags:            tags,
	}
}

// allowsCompactItem evaluates UserAccess directly against a compactItem in sh
// without materializing an ItemSummary or allocating a tag slice.
func allowsCompactItem(access UserAccess, sh *libraryShard, pos int32) bool {
	if !access.AllowsLibrary(sh.library.ID) {
		return false
	}
	it := &sh.items[pos]
	if access.MaxParentalRating != nil && it.parentalRating > *access.MaxParentalRating {
		return false
	}
	if len(access.BlockedTags) > 0 && it.tagLen > 0 {
		base := int(it.tagOff)
		for i := 0; i < int(it.tagLen); i++ {
			tag := sh.arena.Get(sh.tagSpans[base+i])
			for _, blocked := range access.BlockedTags {
				if strings.EqualFold(tag, blocked) {
					return false
				}
			}
		}
	}
	return true
}

func (sh *libraryShard) lookupGram(gram string) []int32 {
	if sh.searchDegraded {
		return nil
	}
	return sh.searchDelta.LookupMerged(sh.searchIdx, gram)
}

func compactTagsEqual(sh *libraryShard, pos int32, tags []string) bool {
	it := &sh.items[pos]
	if int(it.tagLen) != len(tags) {
		return false
	}
	base := int(it.tagOff)
	for i, tag := range tags {
		if sh.arena.Get(sh.tagSpans[base+i]) != tag {
			return false
		}
	}
	return true
}

// Index is a per-library sharded Copy-on-Write CQRS index with an explicit RAM
// budget, two-tier progressive memory eviction (Search Tier shed before Core Tier),
// Euler-Tour subtree progress bitsets, EN+CJK CSR N-gram search, and a 16-shard
// active-user LRU playstate cache with lazy singleflight hydration.
type Index struct {
	cfg     IndexConfig
	nowNano func() int64

	shardsMu         sync.RWMutex
	shards           map[int64]*atomic.Pointer[libraryShard]
	totalMemoryBytes int64
	nextGen          uint64

	patchCount   atomic.Int64
	rebuildCount atomic.Int64

	users *userStateCache
}

// NewIndex constructs a sharded CQRS Index with the given configuration.
func NewIndex(cfg IndexConfig) *Index {
	if cfg.MaxMemoryBytes <= 0 {
		cfg.MaxMemoryBytes = DefaultMaxMemoryBytes
	}
	if cfg.MaxCachedUsers <= 0 {
		cfg.MaxCachedUsers = DefaultMaxCachedUsers
	}
	return &Index{
		cfg:    cfg,
		shards: make(map[int64]*atomic.Pointer[libraryShard]),
		users:  newUserStateCache(cfg.MaxCachedUsers),
	}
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
// Under memory pressure it applies two-tier progressive eviction:
//  1. Shed cold shards' Search Tiers first (keeping their Core Tiers hot in RAM).
//  2. If still over budget, drop the candidate's own Search Tier (Core-Only).
//  3. Only if Core Tiers themselves exceed budget, evict cold shards' Core Tiers.
func (idx *Index) ReplaceLibrary(data LibraryShardData) (degraded bool) {
	if data.Library.ItemCount == 0 && len(data.Items) > 0 {
		data.Library.ItemCount = len(data.Items)
	}

	gen := idx.allocGen()

	// Pre-allocation Core Tier lower-bound check to avoid transient heap spikes on oversized shards.
	if preEstimateMinCoreBytes(data.Items) > idx.cfg.MaxMemoryBytes {
		return idx.commitShard(data.Library, nil, gen)
	}

	candidate := buildLibraryShard(data, gen, idx.cfg.MaxMemoryBytes)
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
		ptr.Store(&libraryShard{
			generation:     gen,
			library:        lib,
			degraded:       true,
			searchDegraded: true,
			estimatedBytes: 0,
		})
		idx.totalMemoryBytes -= oldBytes
		idx.rebuildCount.Add(1)
		return true
	}

	projected := idx.totalMemoryBytes - oldBytes + candidate.estimatedBytes
	if projected > idx.cfg.MaxMemoryBytes {
		// Phase 1: Shed cold shards' Search Tiers first, keeping their Core Tiers hot in RAM.
		idx.shedColdSearchTiersLocked(lib.ID, projected-idx.cfg.MaxMemoryBytes)
		projected = idx.totalMemoryBytes - oldBytes + candidate.estimatedBytes

		// Phase 2: If still over budget, drop candidate's own Search Tier (Core-Only).
		if projected > idx.cfg.MaxMemoryBytes && !candidate.searchDegraded {
			candidate.dropSearchTier()
			projected = idx.totalMemoryBytes - oldBytes + candidate.estimatedBytes
		}

		// Phase 3: Evict cold shards' Core Tiers only if Core Tiers still exceed budget.
		if projected > idx.cfg.MaxMemoryBytes {
			idx.evictColdShardsLocked(lib.ID, projected-idx.cfg.MaxMemoryBytes)
			projected = idx.totalMemoryBytes - oldBytes + candidate.estimatedBytes
		}

		if projected > idx.cfg.MaxMemoryBytes {
			ptr.Store(&libraryShard{
				generation:     gen,
				library:        lib,
				degraded:       true,
				searchDegraded: true,
				estimatedBytes: 0,
			})
			idx.totalMemoryBytes -= oldBytes
			idx.rebuildCount.Add(1)
			return true
		}
	}

	candidate.lastAccessUnix.Store(idx.currentTimeNano())
	ptr.Store(candidate)
	idx.totalMemoryBytes = projected
	idx.rebuildCount.Add(1)
	return false
}

// shedColdSearchTiersLocked unloads only the Search Tier (ngramCSR + searchDelta)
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
		c.ptr.Store(&libraryShard{
			generation:     idx.nextGen,
			library:        c.sh.library,
			degraded:       true,
			searchDegraded: true,
			estimatedBytes: 0,
		})
		idx.totalMemoryBytes -= c.sh.estimatedBytes
		freed += c.sh.estimatedBytes
	}
}

// Stats returns live operational metrics for the sharded CQRS Index.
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
			stats.TotalItems += len(sh.items)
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
	stats.TotalMemoryBytes = stats.MemoryBytes + stats.UserStateBytes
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

func isCompactHierarchicalOrLinked(sh *libraryShard, pos int32) bool {
	it := &sh.items[pos]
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
// (<= maxPatchItems) to an already-loaded, non-degraded shard using Copy-on-Write
// structural sharing. Returns false when a full ReplaceLibrary rebuild is required.
func (idx *Index) PatchItems(libraryID int64, items []ItemSummary) (patched bool) {
	if len(items) == 0 {
		return false
	}
	return idx.ApplyDelta(libraryID, items, nil)
}

// RemoveItems incrementally removes up to maxPatchItems items from an already-loaded,
// non-degraded shard without re-querying PostgreSQL.
func (idx *Index) RemoveItems(libraryID int64, itemIDs []int64) (removed bool) {
	if len(itemIDs) == 0 {
		return false
	}
	return idx.ApplyDelta(libraryID, nil, itemIDs)
}

// ApplyDelta atomically applies a small incremental batch of item upserts and/or
// removals (combined <= maxPatchItems) to a non-degraded library shard via
// Copy-on-Write, using searchDeltaOverlay for incremental N-gram updates and
// rebuilding hierarchy/Euler-Tour structures only when tree links change.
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
		if old == nil || old.degraded {
			return false
		}

		cur := old
		changed := false
		if len(dedupRemovals) > 0 {
			var remChanged bool
			cur, remChanged = buildRemovedShard(cur, dedupRemovals)
			if remChanged {
				changed = true
			}
		}
		if len(dedupUpserts) > 0 {
			var ok bool
			cur, ok = buildPatchedShard(cur, dedupUpserts)
			if !ok {
				return false
			}
			changed = true
		}
		if !changed {
			return true
		}

		next := cur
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

		projected := idx.totalMemoryBytes - old.estimatedBytes + next.estimatedBytes
		if projected > idx.cfg.MaxMemoryBytes {
			idx.shedColdSearchTiersLocked(libraryID, projected-idx.cfg.MaxMemoryBytes)
			projected = idx.totalMemoryBytes - old.estimatedBytes + next.estimatedBytes

			if projected > idx.cfg.MaxMemoryBytes && !next.searchDegraded {
				next.dropSearchTier()
				projected = idx.totalMemoryBytes - old.estimatedBytes + next.estimatedBytes
			}

			if projected > idx.cfg.MaxMemoryBytes {
				idx.evictColdShardsLocked(libraryID, projected-idx.cfg.MaxMemoryBytes)
				projected = idx.totalMemoryBytes - old.estimatedBytes + next.estimatedBytes
			}

			if projected > idx.cfg.MaxMemoryBytes {
				idx.shardsMu.Unlock()
				return false
			}
		}

		idx.nextGen++
		next.generation = idx.nextGen
		ptr.Store(next)
		idx.totalMemoryBytes = projected
		idx.patchCount.Add(1)
		idx.shardsMu.Unlock()
		return true
	}

	return false
}

type patchOp struct {
	pos         int32
	isNew       bool
	item        ItemSummary
	normTit     string
	normOrig    string
	tagsChanged bool
}

func buildPatchedShard(old *libraryShard, incoming []ItemSummary) (*libraryShard, bool) {
	ops := make([]patchOp, len(incoming))
	newCount := 0
	var (
		ngramsChanged    bool
		sortTitleChanged bool
		addedChanged     bool
		premiereChanged  bool
		ratingChanged    bool
		hierarchyChanged bool
		anyTagsChanged   bool
		anyCustomKind    bool
	)

	for i, it := range incoming {
		if kindCodeFor(it.Kind) == kindCodeCustom {
			anyCustomKind = true
		}
		existingPos, exists := old.byID.Get(it.ID)
		if !exists {
			if isHierarchicalOrLinked(&it) {
				hierarchyChanged = true
			}
			pos := int32(len(old.items) + newCount)
			newCount++
			normTit := normalizeSearchText(it.Title)
			var normOrig string
			if it.OriginalTitle != "" {
				normOrig = normalizeSearchText(it.OriginalTitle)
			}
			tChanged := len(it.Tags) > 0
			if tChanged {
				anyTagsChanged = true
			}
			ops[i] = patchOp{
				pos:         pos,
				isNew:       true,
				item:        it,
				normTit:     normTit,
				normOrig:    normOrig,
				tagsChanged: tChanged,
			}
			ngramsChanged = true
			sortTitleChanged = true
			addedChanged = true
			premiereChanged = true
			ratingChanged = true
			continue
		}

		prev := &old.items[existingPos]
		prevKind := old.itemKind(existingPos)
		if isCompactHierarchicalOrLinked(old, existingPos) || isHierarchicalOrLinked(&it) {
			if prevKind != it.Kind ||
				prev.parentID != it.ParentID ||
				prev.seriesID != it.SeriesID ||
				prev.groupNum != it.GroupNum ||
				prev.itemNum != it.ItemNum {
				hierarchyChanged = true
			}
		}

		normTit := old.itemNormTitle(existingPos)
		if old.itemTitle(existingPos) != it.Title {
			normTit = normalizeSearchText(it.Title)
			ngramsChanged = true
		}
		normOrig := old.itemNormOrigTitle(existingPos)
		if old.itemOriginalTitle(existingPos) != it.OriginalTitle {
			if it.OriginalTitle != "" {
				normOrig = normalizeSearchText(it.OriginalTitle)
			} else {
				normOrig = ""
			}
			ngramsChanged = true
		}
		tChanged := !compactTagsEqual(old, existingPos, it.Tags)
		if tChanged {
			anyTagsChanged = true
			ngramsChanged = true
		}
		if prev.releaseYear != it.ReleaseYear {
			ngramsChanged = true
		}
		if strings.ToLower(old.itemSortTitle(existingPos)) != strings.ToLower(it.SortTitle) {
			sortTitleChanged = true
		}
		if prev.addedAtUnix != it.AddedAtUnix {
			addedChanged = true
		}
		if old.itemPremiereDate(existingPos) != it.PremiereDate || prev.releaseYear != it.ReleaseYear {
			premiereChanged = true
		}
		if prev.communityRating != it.CommunityRating {
			ratingChanged = true
		}

		ops[i] = patchOp{
			pos:         existingPos,
			isNew:       false,
			item:        it,
			normTit:     normTit,
			normOrig:    normOrig,
			tagsChanged: tChanged,
		}
	}

	next := cloneShardShell(old)

	nextLen := len(old.items) + newCount
	nextItems := make([]compactItem, nextLen)
	copy(nextItems, old.items)

	var nextByID int64Int32Map
	if newCount > 0 {
		nextByID = old.byID.CloneWithExtra(newCount)
	} else {
		nextByID = old.byID
	}

	ab := newStringArenaAppender(old.arena, len(ops)*128)
	var nextTagSpans []arenaSpan
	if anyTagsChanged {
		extraTags := 0
		for i := range ops {
			if ops[i].tagsChanged {
				extraTags += len(ops[i].item.Tags)
			}
		}
		nextTagSpans = make([]arenaSpan, len(old.tagSpans), len(old.tagSpans)+extraTags)
		copy(nextTagSpans, old.tagSpans)
	} else {
		nextTagSpans = old.tagSpans
	}

	var nextCustomKinds map[int32]arenaSpan
	if anyCustomKind || old.customKinds != nil {
		nextCustomKinds = make(map[int32]arenaSpan, len(old.customKinds)+1)
		maps.Copy(nextCustomKinds, old.customKinds)
	}

	for i := range ops {
		op := &ops[i]
		kc := kindCodeFor(op.item.Kind)
		var ci compactItem
		if op.isNew {
			ci = encodeCompactItem(ab, &op.item, op.normTit, op.normOrig, kc, &nextTagSpans)
			nextByID.Set(op.item.ID, op.pos)
			next.kindCounts[int(kc)]++
		} else {
			prev := &old.items[op.pos]
			ci = encodeUpdatedCompactItem(old, ab, op.pos, &op.item, op.normTit, op.normOrig, kc, op.tagsChanged, &nextTagSpans)
			if prev.kindCode != kc {
				next.kindCounts[int(prev.kindCode)]--
				next.kindCounts[int(kc)]++
			}
		}
		if kc == kindCodeCustom {
			nextCustomKinds[op.pos] = ab.Add(string(op.item.Kind))
		} else if nextCustomKinds != nil {
			delete(nextCustomKinds, op.pos)
		}
		nextItems[op.pos] = ci
	}

	next.arena = ab.Build()
	next.items = nextItems
	next.tagSpans = nextTagSpans
	if len(nextCustomKinds) == 0 {
		next.customKinds = nil
	} else {
		next.customKinds = nextCustomKinds
	}
	next.byID = nextByID
	next.library.ItemCount = nextLen

	// Update Search Tier (only if Search Tier is currently loaded).
	if !old.searchDegraded && ngramsChanged {
		if old.searchDelta.OpsCount()+len(ops) > maxPatchItems {
			next.searchIdx = buildNgramCSRFromShard(next)
			next.searchDelta = nil
		} else {
			removals := make(map[string][]int32)
			additions := make(map[string][]int32)
			oldGrams := make(map[string]struct{}, 32)
			newGrams := make(map[string]struct{}, 32)

			for i := range ops {
				op := &ops[i]
				clear(oldGrams)
				clear(newGrams)
				if !op.isNew {
					if old.itemTitle(op.pos) == op.item.Title &&
						old.itemOriginalTitle(op.pos) == op.item.OriginalTitle &&
						old.items[op.pos].releaseYear == op.item.ReleaseYear &&
						!op.tagsChanged {
						continue
					}
					collectCompactItemGrams(old, op.pos, oldGrams)
				}
				collectCompactItemGrams(next, op.pos, newGrams)

				for g := range oldGrams {
					if _, still := newGrams[g]; !still {
						removals[g] = append(removals[g], op.pos)
					}
				}
				for g := range newGrams {
					if _, had := oldGrams[g]; !had {
						additions[g] = append(additions[g], op.pos)
					}
				}
			}
			next.searchDelta = old.searchDelta.Apply(old.searchIdx, removals, additions, len(ops))
		}
	}

	// Patch only the pre-sorted slices whose keys changed (O(N) merge; untouched slices shared).
	if sortTitleChanged {
		removed := make(map[int32]struct{}, len(ops))
		inserted := make([]int32, 0, len(ops))
		for i := range ops {
			op := &ops[i]
			if op.isNew {
				inserted = append(inserted, op.pos)
			} else if strings.ToLower(old.itemSortTitle(op.pos)) != strings.ToLower(op.item.SortTitle) {
				removed[op.pos] = struct{}{}
				inserted = append(inserted, op.pos)
			}
		}
		next.bySortTitle = patchSortedSlice(old.bySortTitle, removed, inserted, func(a, b int32) bool {
			la := strings.ToLower(next.itemSortTitle(a))
			lb := strings.ToLower(next.itemSortTitle(b))
			if la != lb {
				return la < lb
			}
			return nextItems[a].id < nextItems[b].id
		})
	}

	if addedChanged {
		removed := make(map[int32]struct{}, len(ops))
		inserted := make([]int32, 0, len(ops))
		for i := range ops {
			op := &ops[i]
			if op.isNew {
				inserted = append(inserted, op.pos)
			} else if old.items[op.pos].addedAtUnix != op.item.AddedAtUnix {
				removed[op.pos] = struct{}{}
				inserted = append(inserted, op.pos)
			}
		}
		next.byAddedDesc = patchSortedSlice(old.byAddedDesc, removed, inserted, func(a, b int32) bool {
			if nextItems[a].addedAtUnix != nextItems[b].addedAtUnix {
				return nextItems[a].addedAtUnix > nextItems[b].addedAtUnix
			}
			return nextItems[a].id > nextItems[b].id
		})
	}

	if premiereChanged {
		removed := make(map[int32]struct{}, len(ops))
		inserted := make([]int32, 0, len(ops))
		nonEmpty := old.premiereNonEmpty
		for i := range ops {
			op := &ops[i]
			newHas := op.item.PremiereDate != "" || op.item.ReleaseYear > 0
			if op.isNew {
				inserted = append(inserted, op.pos)
				if newHas {
					nonEmpty++
				}
			} else {
				oldPrem := old.itemPremiereDate(op.pos)
				oldYear := old.items[op.pos].releaseYear
				if oldPrem != op.item.PremiereDate || oldYear != op.item.ReleaseYear {
					removed[op.pos] = struct{}{}
					inserted = append(inserted, op.pos)
					oldHas := oldPrem != "" || oldYear > 0
					if newHas && !oldHas {
						nonEmpty++
					} else if !newHas && oldHas {
						nonEmpty--
					}
				}
			}
		}
		next.byPremiereDesc = patchSortedSlice(old.byPremiereDesc, removed, inserted, func(a, b int32) bool {
			aPrem := next.itemPremiereDate(a)
			bPrem := next.itemPremiereDate(b)
			aHas := aPrem != "" || nextItems[a].releaseYear > 0
			bHas := bPrem != "" || nextItems[b].releaseYear > 0
			if aHas != bHas {
				return aHas
			}
			if aPrem != bPrem {
				return aPrem > bPrem
			}
			if nextItems[a].releaseYear != nextItems[b].releaseYear {
				return nextItems[a].releaseYear > nextItems[b].releaseYear
			}
			return nextItems[a].id > nextItems[b].id
		})
		next.premiereNonEmpty = nonEmpty
	}

	if ratingChanged {
		removed := make(map[int32]struct{}, len(ops))
		inserted := make([]int32, 0, len(ops))
		nonZero := old.ratingNonZero
		for i := range ops {
			op := &ops[i]
			newHas := op.item.CommunityRating > 0
			if op.isNew {
				inserted = append(inserted, op.pos)
				if newHas {
					nonZero++
				}
			} else {
				oldRating := old.items[op.pos].communityRating
				if oldRating != op.item.CommunityRating {
					removed[op.pos] = struct{}{}
					inserted = append(inserted, op.pos)
					oldHas := oldRating > 0
					if newHas && !oldHas {
						nonZero++
					} else if !newHas && oldHas {
						nonZero--
					}
				}
			}
		}
		next.byRatingDesc = patchSortedSlice(old.byRatingDesc, removed, inserted, func(a, b int32) bool {
			aHas := nextItems[a].communityRating > 0
			bHas := nextItems[b].communityRating > 0
			if aHas != bHas {
				return aHas
			}
			if nextItems[a].communityRating != nextItems[b].communityRating {
				return nextItems[a].communityRating > nextItems[b].communityRating
			}
			return nextItems[a].id > nextItems[b].id
		})
		next.ratingNonZero = nonZero
	}

	if hierarchyChanged {
		buildHierarchyAndEuler(next)
	}

	next.coreBytes = estimateCoreBytes(next)
	next.searchBytes = estimateSearchBytes(next)
	next.estimatedBytes = next.coreBytes + next.searchBytes
	return next, true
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

func encodeUpdatedCompactItem(
	old *libraryShard,
	ab *stringArenaBuilder,
	pos int32,
	it *ItemSummary,
	normTitle, normOrig string,
	kc uint8,
	tagsChanged bool,
	tagSpans *[]arenaSpan,
) compactItem {
	prev := &old.items[pos]

	reuseOrAdd := func(prevSp arenaSpan, newVal string) arenaSpan {
		if old.arena.Get(prevSp) == newVal {
			return prevSp
		}
		return ab.Add(newVal)
	}

	titleSp := reuseOrAdd(prev.title, it.Title)
	var sortSp arenaSpan
	if it.SortTitle == it.Title {
		sortSp = titleSp
	} else {
		sortSp = reuseOrAdd(prev.sortTitle, it.SortTitle)
	}
	origSp := reuseOrAdd(prev.originalTitle, it.OriginalTitle)
	var normTitSp arenaSpan
	if normTitle == it.Title {
		normTitSp = titleSp
	} else {
		normTitSp = reuseOrAdd(prev.normTitle, normTitle)
	}
	var normOrigSp arenaSpan
	if normOrig == it.OriginalTitle {
		normOrigSp = origSp
	} else {
		normOrigSp = reuseOrAdd(prev.normOrigTitle, normOrig)
	}

	tagOff := prev.tagOff
	tagLen := prev.tagLen
	if tagsChanged {
		if len(it.Tags) == 0 {
			tagOff = 0
			tagLen = 0
		} else {
			tagOff = uint32(len(*tagSpans))
			nTags := min(len(it.Tags), math.MaxUint16)
			tagLen = uint16(nTags)
			for i := 0; i < nTags; i++ {
				*tagSpans = append(*tagSpans, ab.Add(it.Tags[i]))
			}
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
		premiereDate:    reuseOrAdd(prev.premiereDate, it.PremiereDate),
		posterBlobKey:   reuseOrAdd(prev.posterBlobKey, it.PosterBlobKey),
		backdropBlobKey: reuseOrAdd(prev.backdropBlobKey, it.BackdropBlobKey),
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

// buildRemovedShard incrementally removes the specified itemIDs from old using
// swap-with-last compaction so only removed items and at most len(removeIDs)
// relocated tail items touch the N-gram delta overlay, while preserving CoW immutability.
func buildRemovedShard(old *libraryShard, removeIDs []int64) (*libraryShard, bool) {
	removedPosSet := make(map[int32]struct{}, len(removeIDs))
	for _, id := range removeIDs {
		if pos, ok := old.byID.Get(id); ok {
			removedPosSet[pos] = struct{}{}
		}
	}
	if len(removedPosSet) == 0 {
		return old, false
	}

	oldLen := len(old.items)
	remCount := len(removedPosSet)
	nextLen := oldLen - remCount

	vacated := make([]int32, 0, remCount)
	for pos := range removedPosSet {
		if int(pos) < nextLen {
			vacated = append(vacated, pos)
		}
	}
	slices.Sort(vacated)

	tailSurvivors := make([]int32, 0, len(vacated))
	for i := nextLen; i < oldLen; i++ {
		pos := int32(i)
		if _, removed := removedPosSet[pos]; !removed {
			tailSurvivors = append(tailSurvivors, pos)
		}
	}

	remapOldToNew := make(map[int32]int32, len(vacated))
	for i, newPos := range vacated {
		remapOldToNew[tailSurvivors[i]] = newPos
	}

	next := cloneShardShell(old)
	nextItems := make([]compactItem, nextLen)
	copy(nextItems, old.items[:nextLen])
	nextByID := old.byID.CloneWithExtra(0)

	var nextCustomKinds map[int32]arenaSpan
	if old.customKinds != nil {
		nextCustomKinds = make(map[int32]arenaSpan, len(old.customKinds))
		maps.Copy(nextCustomKinds, old.customKinds)
	}

	var hierarchyChanged bool
	for pos := range removedPosSet {
		remItem := &old.items[pos]
		nextByID.Delete(remItem.id)
		next.kindCounts[int(remItem.kindCode)]--
		if remItem.premiereDate.len > 0 || remItem.releaseYear > 0 {
			next.premiereNonEmpty--
		}
		if remItem.communityRating > 0 {
			next.ratingNonZero--
		}
		if isCompactHierarchicalOrLinked(old, pos) {
			hierarchyChanged = true
		}
		if nextCustomKinds != nil {
			delete(nextCustomKinds, pos)
		}
	}

	for oldTailPos, newPos := range remapOldToNew {
		moved := old.items[oldTailPos]
		nextItems[newPos] = moved
		nextByID.Set(moved.id, newPos)
		if isCompactHierarchicalOrLinked(old, oldTailPos) {
			hierarchyChanged = true
		}
		if nextCustomKinds != nil {
			if sp, ok := old.customKinds[oldTailPos]; ok {
				nextCustomKinds[newPos] = sp
				delete(nextCustomKinds, oldTailPos)
			}
		}
	}

	next.items = nextItems
	next.byID = nextByID
	if len(nextCustomKinds) == 0 {
		next.customKinds = nil
	} else {
		next.customKinds = nextCustomKinds
	}
	next.library.ItemCount = nextLen

	// Update Search Tier via delta overlay (or compact CSR if delta exceeds threshold).
	if !old.searchDegraded {
		deltaOps := len(removedPosSet) + len(remapOldToNew)
		if old.searchDelta.OpsCount()+deltaOps > maxPatchItems {
			next.searchIdx = buildNgramCSRFromShard(next)
			next.searchDelta = nil
		} else {
			removals := make(map[string][]int32)
			additions := make(map[string][]int32)
			gramBuf := make(map[string]struct{}, 32)

			for pos := range removedPosSet {
				collectCompactItemGrams(old, pos, gramBuf)
				for g := range gramBuf {
					removals[g] = append(removals[g], pos)
				}
			}
			for oldTailPos, newPos := range remapOldToNew {
				collectCompactItemGrams(old, oldTailPos, gramBuf)
				for g := range gramBuf {
					removals[g] = append(removals[g], oldTailPos)
					additions[g] = append(additions[g], newPos)
				}
			}
			next.searchDelta = old.searchDelta.Apply(old.searchIdx, removals, additions, deltaOps)
		}
	}

	next.bySortTitle = filterAndRemapSortedSlice(old.bySortTitle, removedPosSet, remapOldToNew, nextLen)
	next.byAddedDesc = filterAndRemapSortedSlice(old.byAddedDesc, removedPosSet, remapOldToNew, nextLen)
	next.byPremiereDesc = filterAndRemapSortedSlice(old.byPremiereDesc, removedPosSet, remapOldToNew, nextLen)
	next.byRatingDesc = filterAndRemapSortedSlice(old.byRatingDesc, removedPosSet, remapOldToNew, nextLen)

	if hierarchyChanged {
		buildHierarchyAndEuler(next)
	}

	next.coreBytes = estimateCoreBytes(next)
	next.searchBytes = estimateSearchBytes(next)
	next.estimatedBytes = next.coreBytes + next.searchBytes
	return next, true
}

func filterAndRemapSortedSlice(oldSlice []int32, removed map[int32]struct{}, remap map[int32]int32, nextLen int) []int32 {
	out := make([]int32, 0, nextLen)
	for _, pos := range oldSlice {
		if _, skip := removed[pos]; skip {
			continue
		}
		if newPos, moved := remap[pos]; moved {
			out = append(out, newPos)
		} else {
			out = append(out, pos)
		}
	}
	return out
}

func collectCompactItemGrams(sh *libraryShard, pos int32, dst map[string]struct{}) {
	clear(dst)
	it := &sh.items[pos]
	collectIndexGrams(sh.arena.Get(it.normTitle), dst)
	if it.normOrigTitle.len > 0 {
		collectIndexGrams(sh.arena.Get(it.normOrigTitle), dst)
	}
	if it.tagLen > 0 {
		base := int(it.tagOff)
		for i := 0; i < int(it.tagLen); i++ {
			if nt := normalizeSearchText(sh.arena.Get(sh.tagSpans[base+i])); nt != "" {
				collectIndexGrams(nt, dst)
			}
		}
	}
	if it.releaseYear > 0 {
		collectIndexGrams(strconv.Itoa(int(it.releaseYear)), dst)
	}
}

func buildNgramCSRFromShard(sh *libraryShard) *ngramCSR {
	n := len(sh.items)
	if n == 0 {
		return &ngramCSR{}
	}
	gramMap := make(map[string][]int32)
	seen := make(map[string]struct{}, 32)
	for i := 0; i < n; i++ {
		collectCompactItemGrams(sh, int32(i), seen)
		idx32 := int32(i)
		for g := range seen {
			gramMap[g] = append(gramMap[g], idx32)
		}
	}
	return buildNgramCSR(gramMap)
}

func patchSortedSlice(oldSlice []int32, removed map[int32]struct{}, inserted []int32, less func(a, b int32) bool) []int32 {
	if len(inserted) > 1 {
		sort.Slice(inserted, func(i, j int) bool {
			return less(inserted[i], inserted[j])
		})
	}
	out := make([]int32, 0, len(oldSlice)-len(removed)+len(inserted))
	i, j := 0, 0
	remLeft := len(removed)
	for i < len(oldSlice) && j < len(inserted) {
		oldPos := oldSlice[i]
		if remLeft > 0 {
			if _, skip := removed[oldPos]; skip {
				i++
				remLeft--
				continue
			}
		}
		if less(inserted[j], oldPos) {
			out = append(out, inserted[j])
			j++
		} else {
			out = append(out, oldPos)
			i++
		}
	}
	for i < len(oldSlice) {
		if remLeft == 0 {
			out = append(out, oldSlice[i:]...)
			break
		}
		oldPos := oldSlice[i]
		if _, skip := removed[oldPos]; skip {
			remLeft--
		} else {
			out = append(out, oldPos)
		}
		i++
	}
	if j < len(inserted) {
		out = append(out, inserted[j:]...)
	}
	return out
}

func patchSortedInt32(oldList, rem, add []int32) []int32 {
	if len(rem) > 1 {
		slices.Sort(rem)
	}
	if len(add) > 1 {
		slices.Sort(add)
	}
	capHint := len(oldList) - len(rem) + len(add)
	if capHint < 0 {
		capHint = 0
	}
	out := make([]int32, 0, capHint)
	i, r, a := 0, 0, 0
	for i < len(oldList) {
		v := oldList[i]
		for r < len(rem) && rem[r] < v {
			r++
		}
		if r < len(rem) && rem[r] == v {
			i++
			r++
			continue
		}
		for a < len(add) && add[a] < v {
			if len(out) == 0 || out[len(out)-1] != add[a] {
				out = append(out, add[a])
			}
			a++
		}
		if a < len(add) && add[a] == v {
			a++
		}
		out = append(out, v)
		i++
	}
	for a < len(add) {
		if len(out) == 0 || out[len(out)-1] != add[a] {
			out = append(out, add[a])
		}
		a++
	}
	return out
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
	}
	delete(idx.shards, libraryID)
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

// ApplyUserStateDelta synchronously writes a user's item playstate transition into
// the active-user LRU (or pending delta map if not yet hydrated) for instant Read-Your-Writes.
func (idx *Index) ApplyUserStateDelta(userID, itemID int64, state UserItemSummary) {
	idx.users.ApplyDelta(userID, itemID, state)
}

// ApplyProgressDelta synchronously merges an incremental playback position update
// into the active-user LRU (or pending delta map if not yet hydrated), preserving
// watched, favorite, and play_count metadata.
func (idx *Index) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	idx.users.ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix)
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

func (idx *Index) findItem(itemID int64) (*libraryShard, int32, bool) {
	shards := idx.snapshotShards()
	for _, sh := range shards {
		if sh.degraded {
			continue
		}
		if pos, ok := sh.byID.Get(itemID); ok {
			idx.touchShard(sh)
			return sh, pos, true
		}
	}
	return nil, 0, false
}

func (idx *Index) getOrLoadUser(ctx context.Context, userID int64, loader func(context.Context, int64) (map[int64]UserItemSummary, error)) (*userEntry, error) {
	if userID == 0 {
		return nil, nil
	}
	return idx.users.GetOrLoad(ctx, userID, loader)
}

// buildHierarchyAndEuler constructs pointer-free CSR Series -> Season -> Episode and
// Album -> Track adjacency tables and Euler-Tour DFS intervals on sh from sh.items.
func buildHierarchyAndEuler(sh *libraryShard) {
	items := sh.items
	n := len(items)

	sh.seriesIndices = nil
	sh.leafItemIDs = nil
	sh.leafItemIdx = nil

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
			sh.seriesIndices = append(sh.seriesIndices, idx32)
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
				if pIdx, ok := sh.byID.Get(it.parentID); ok && items[pIdx].kindCode == kindCodeSeason {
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
			a, b := &items[list[i]], &items[list[j]]
			if a.groupNum != b.groupNum {
				return a.groupNum < b.groupNum
			}
			if a.itemNum != b.itemNum {
				return a.itemNum < b.itemNum
			}
			return a.id < b.id
		})
	}

	sort.Slice(sh.seriesIndices, func(i, j int) bool {
		return items[sh.seriesIndices[i]].id < items[sh.seriesIndices[j]].id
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

	estContainers := len(sh.seriesIndices) + len(albumIndices)
	for _, list := range seasonsBySeriesTmp {
		estContainers += len(list)
	}
	eulerMap := newInt64EulerMap(estContainers)

	// Build Euler-Tour DFS intervals over playable leaves for Series -> Season -> Episode.
	for _, sIdx := range sh.seriesIndices {
		seriesID := items[sIdx].id
		seriesTin := int32(len(sh.leafItemIDs))
		var allEps []int32

		for _, seaIdx := range seasonsBySeriesTmp[seriesID] {
			seasonID := items[seaIdx].id
			seasonTin := int32(len(sh.leafItemIDs))
			for _, epIdx := range episodesByParentTmp[seasonID] {
				epID := items[epIdx].id
				sh.leafItemIDs = append(sh.leafItemIDs, epID)
				sh.leafItemIdx = append(sh.leafItemIdx, epIdx)
				allEps = append(allEps, epIdx)
			}
			seasonTout := int32(len(sh.leafItemIDs))
			eulerMap.Set(seasonID, eulerInterval{tin: seasonTin, tout: seasonTout})
		}

		for _, epIdx := range directEpisodesBySeries[seriesID] {
			epID := items[epIdx].id
			sh.leafItemIDs = append(sh.leafItemIDs, epID)
			sh.leafItemIdx = append(sh.leafItemIdx, epIdx)
			allEps = append(allEps, epIdx)
		}

		seriesTout := int32(len(sh.leafItemIDs))
		eulerMap.Set(seriesID, eulerInterval{tin: seriesTin, tout: seriesTout})
		if len(allEps) > 0 {
			episodesBySeriesTmp[seriesID] = allEps
		}
	}

	// Build Euler-Tour intervals for Album -> Track.
	for _, albIdx := range albumIndices {
		albumID := items[albIdx].id
		albTin := int32(len(sh.leafItemIDs))
		for _, trIdx := range tracksByAlbumTmp[albumID] {
			trID := items[trIdx].id
			sh.leafItemIDs = append(sh.leafItemIDs, trID)
			sh.leafItemIdx = append(sh.leafItemIdx, trIdx)
		}
		albTout := int32(len(sh.leafItemIDs))
		eulerMap.Set(albumID, eulerInterval{tin: albTin, tout: albTout})
	}

	leafPosMap := newInt64Int32Map(len(sh.leafItemIDs))
	for pos, id := range sh.leafItemIDs {
		leafPosMap.Set(id, int32(pos))
	}

	sh.seasonsBySeries = buildCSRInt32Index(seasonsBySeriesTmp)
	sh.episodesByParent = buildCSRInt32Index(episodesByParentTmp)
	sh.episodesBySeries = buildCSRInt32Index(episodesBySeriesTmp)
	sh.tracksByAlbum = buildCSRInt32Index(tracksByAlbumTmp)
	sh.eulerByID = eulerMap
	sh.leafPosByID = leafPosMap
}

// buildLibraryShard constructs an immutable compact libraryShard with flat
// pointer-free tables, stringArena, CSR hierarchy, Euler-Tour intervals, and
// CSR EN+CJK N-gram index.
// When maxMemoryBytes > 0:
//   - If Core Tier itself exceeds maxMemoryBytes, returns nil (fully degraded).
//   - If Core Tier fits but Core + Search exceeds maxMemoryBytes, aborts N-gram
//     construction early and returns a Core-Only shard (searchDegraded == true).
func buildLibraryShard(data LibraryShardData, gen uint64, maxMemoryBytes int64) *libraryShard {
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

	sh := &libraryShard{
		generation:     gen,
		library:        data.Library,
		degraded:       false,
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

	lowerSortTitles := make([]string, n)
	for i := 0; i < n; i++ {
		idx32 := int32(i)
		sh.bySortTitle[i] = idx32
		sh.byAddedDesc[i] = idx32
		sh.byPremiereDesc[i] = idx32
		sh.byRatingDesc[i] = idx32
		lowerSortTitles[i] = strings.ToLower(sh.itemSortTitle(idx32))
	}

	sort.Slice(sh.bySortTitle, func(i, j int) bool {
		a, b := sh.bySortTitle[i], sh.bySortTitle[j]
		if lowerSortTitles[a] != lowerSortTitles[b] {
			return lowerSortTitles[a] < lowerSortTitles[b]
		}
		return items[a].id < items[b].id
	})

	sort.Slice(sh.byAddedDesc, func(i, j int) bool {
		a, b := sh.byAddedDesc[i], sh.byAddedDesc[j]
		if items[a].addedAtUnix != items[b].addedAtUnix {
			return items[a].addedAtUnix > items[b].addedAtUnix
		}
		return items[a].id > items[b].id
	})

	sort.Slice(sh.byPremiereDesc, func(i, j int) bool {
		a, b := sh.byPremiereDesc[i], sh.byPremiereDesc[j]
		aPrem := sh.itemPremiereDate(a)
		bPrem := sh.itemPremiereDate(b)
		aHas := aPrem != "" || items[a].releaseYear > 0
		bHas := bPrem != "" || items[b].releaseYear > 0
		if aHas != bHas {
			return aHas
		}
		if aPrem != bPrem {
			return aPrem > bPrem
		}
		if items[a].releaseYear != items[b].releaseYear {
			return items[a].releaseYear > items[b].releaseYear
		}
		return items[a].id > items[b].id
	})
	for _, pos := range sh.byPremiereDesc {
		if items[pos].premiereDate.len > 0 || items[pos].releaseYear > 0 {
			sh.premiereNonEmpty++
		} else {
			break
		}
	}

	sort.Slice(sh.byRatingDesc, func(i, j int) bool {
		a, b := sh.byRatingDesc[i], sh.byRatingDesc[j]
		aHas := items[a].communityRating > 0
		bHas := items[b].communityRating > 0
		if aHas != bHas {
			return aHas
		}
		if items[a].communityRating != items[b].communityRating {
			return items[a].communityRating > items[b].communityRating
		}
		return items[a].id > items[b].id
	})
	for _, pos := range sh.byRatingDesc {
		if items[pos].communityRating > 0 {
			sh.ratingNonZero++
		} else {
			break
		}
	}

	buildHierarchyAndEuler(sh)

	// Exact Core Tier footprint check before allocating Search Tier.
	sh.coreBytes = estimateCoreBytes(sh)
	if maxMemoryBytes > 0 && sh.coreBytes > maxMemoryBytes {
		return nil
	}

	// Build compact EN + CJK bigram/trigram CSR index with streaming budget check.
	// If Search Tier pushes this single shard over maxMemoryBytes, drop Search Tier
	// early and return a Core-Only shard instead of failing completely.
	runningSearchBytes := int64(unsafe.Sizeof(ngramCSR{})) + 8 // sentinel offsets
	gramMap := make(map[string][]int32)
	seen := make(map[string]struct{}, 32)
	searchAborted := false
	for i := 0; i < n; i++ {
		collectCompactItemGrams(sh, int32(i), seen)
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
		sh.searchIdx = buildNgramCSR(gramMap)
		sh.searchBytes = sh.searchIdx.MemoryBytes()
		sh.estimatedBytes = sh.coreBytes + sh.searchBytes
	}
	return sh
}

// preEstimateMinCoreBytes computes a conservative lower bound on the Core Tier
// footprint before any allocation. Never overestimates so tight budgets that fit
// exact Core Tier size are never rejected prematurely.
func preEstimateMinCoreBytes(items []ItemSummary) int64 {
	n := int64(len(items))
	total := int64(unsafe.Sizeof(libraryShard{}))
	total += n * int64(unsafe.Sizeof(compactItem{}))
	total += n * 16 // 4 int32 sorted slices
	if n > 0 {
		total += int64(tableCapFor(int(n))) * 12 // byID int64Int32Map
	}
	for i := range items {
		it := &items[i]
		// Strings > arenaMaxDedupLen are never deduplicated, so their raw byte lengths are a strict lower bound.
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

func estimateHierarchyBytes(sh *libraryShard) int64 {
	var total int64
	total += int64(len(sh.seriesIndices)) * 4
	total += int64(len(sh.leafItemIDs)) * 8
	total += int64(len(sh.leafItemIdx)) * 4
	total += sh.eulerByID.MemoryBytes()
	total += sh.leafPosByID.MemoryBytes()
	total += sh.seasonsBySeries.MemoryBytes()
	total += sh.episodesByParent.MemoryBytes()
	total += sh.episodesBySeries.MemoryBytes()
	total += sh.tracksByAlbum.MemoryBytes()
	return total
}

func estimateCoreBytes(sh *libraryShard) int64 {
	if sh == nil || sh.degraded {
		return 0
	}
	var total int64 = int64(unsafe.Sizeof(*sh))
	total += int64(len(sh.items)) * int64(unsafe.Sizeof(compactItem{}))
	total += sh.arena.MemoryBytes()
	total += int64(len(sh.tagSpans)) * int64(unsafe.Sizeof(arenaSpan{}))
	if len(sh.customKinds) > 0 {
		total += int64(len(sh.customKinds)) * 32
	}
	total += int64(len(sh.bySortTitle)+len(sh.byAddedDesc)+len(sh.byPremiereDesc)+len(sh.byRatingDesc)) * 4
	total += sh.byID.MemoryBytes()
	total += estimateHierarchyBytes(sh)
	return total
}

func estimateSearchBytes(sh *libraryShard) int64 {
	if sh == nil || sh.degraded || sh.searchDegraded {
		return 0
	}
	return sh.searchIdx.MemoryBytes() + sh.searchDelta.MemoryBytes()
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
// Returns nil if the query contains only single-character tokens (which fall back to a fast scan).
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
	idx   int32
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

// compareLowerASCII compares strings a and b in lowercase order (matching
// strings.ToLower(a) < strings.ToLower(b)) with zero allocations when both
// strings are ASCII, falling back to strings.ToLower on non-ASCII bytes.
func compareLowerASCII(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ca, cb := a[i], b[i]
		if ca >= 0x80 || cb >= 0x80 {
			la, lb := strings.ToLower(a), strings.ToLower(b)
			if la < lb {
				return -1
			}
			if la > lb {
				return 1
			}
			return 0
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

type searchTopHit struct {
	shard     *libraryShard
	idx       int32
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
	if cmp := compareLowerASCII(a.sortTitle, b.sortTitle); cmp != 0 {
		return cmp < 0
	}
	return a.id < b.id
}

func (k *searchTopK) push(sh *libraryShard, pos int32, score int) {
	if len(k.hits) >= k.limit && score < k.hits[0].score {
		return
	}
	cand := searchTopHit{
		shard:     sh,
		idx:       pos,
		score:     score,
		sortTitle: sh.itemSortTitle(pos),
		id:        sh.items[pos].id,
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
		// Min-heap of quality: parent must be worse than (or equal to) child.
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
	if sh.degraded || sh.searchDegraded || len(sh.items) == 0 || !access.AllowsLibrary(sh.library.ID) {
		return
	}

	var candidates []int32
	switch len(qGrams) {
	case 0:
		for i := range sh.items {
			pos := int32(i)
			if len(kindSet) > 0 {
				if _, ok := kindSet[sh.itemKind(pos)]; !ok {
					continue
				}
			}
			if !allowsCompactItem(access, sh, pos) {
				continue
			}
			score := scoreCompactSearchMatch(sh, pos, qNorm, qTokens, qYear)
			if score > 0 {
				top.push(sh, pos, score)
			}
		}
		return
	case 1:
		candidates = sh.lookupGram(qGrams[0])
		if len(candidates) == 0 {
			return
		}
	default:
		lists := make([][]int32, 0, len(qGrams))
		for _, g := range qGrams {
			p := sh.lookupGram(g)
			if len(p) == 0 {
				return
			}
			lists = append(lists, p)
		}
		sort.Slice(lists, func(i, j int) bool {
			return len(lists[i]) < len(lists[j])
		})
		candidates = intersectSortedInt32(lists)
		if len(candidates) == 0 {
			return
		}
	}

	for _, pos := range candidates {
		if len(kindSet) > 0 {
			if _, ok := kindSet[sh.itemKind(pos)]; !ok {
				continue
			}
		}
		if !allowsCompactItem(access, sh, pos) {
			continue
		}
		score := scoreCompactSearchMatch(sh, pos, qNorm, qTokens, qYear)
		if score > 0 {
			top.push(sh, pos, score)
		}
	}
}

// searchFuzzy performs a bounded relaxed-gram union (>= 60% query bigram overlap,
// capped candidate evaluation) scored with Levenshtein edit distance <= 1
// (or <= 2 for queries >= 8 runes).
func (sh *libraryShard) searchFuzzy(qNorm string, qTokens []string, access UserAccess, kindSet map[ItemKind]struct{}) []searchCandidate {
	if sh.degraded || sh.searchDegraded || len(sh.items) == 0 || !access.AllowsLibrary(sh.library.ID) {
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

	minHits := int(math.Ceil(float64(len(fuzzyGrams)) * 0.6))
	if minHits < 1 {
		minHits = 1
	}

	counts := make(map[int32]int, 64)
	for _, g := range fuzzyGrams {
		for _, pos := range sh.lookupGram(g) {
			counts[pos]++
		}
	}
	if len(counts) == 0 {
		return nil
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
	if len(cands) == 0 {
		return nil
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

	maxDist := 1
	if qRuneLen >= 8 {
		maxDist = 2
	}
	qRunes := []rune(qNorm)
	qTokRunes := make([][]rune, len(qTokens))
	for i, tok := range qTokens {
		qTokRunes[i] = []rune(tok)
	}

	out := make([]searchCandidate, 0, min(len(cands), 16))
	for _, c := range cands {
		if len(kindSet) > 0 {
			if _, ok := kindSet[sh.itemKind(c.pos)]; !ok {
				continue
			}
		}
		if !allowsCompactItem(access, sh, c.pos) {
			continue
		}
		score := scoreFuzzyMatch(sh.itemNormTitle(c.pos), sh.itemNormOrigTitle(c.pos), qRunes, qTokRunes, maxDist)
		if score <= 0 {
			continue
		}
		out = append(out, searchCandidate{shard: sh, idx: c.pos, score: score})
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

func scoreCompactSearchMatch(sh *libraryShard, pos int32, qNorm string, qTokens []string, qYear int16) int {
	it := &sh.items[pos]
	normTitle := sh.arena.Get(it.normTitle)
	normOrig := sh.arena.Get(it.normOrigTitle)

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
				nt := normalizeSearchText(sh.arena.Get(sh.tagSpans[base+i]))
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
		var b strings.Builder
		b.WriteString(normTitle)
		if normOrig != "" {
			b.WriteByte(' ')
			b.WriteString(normOrig)
		}
		if it.tagLen > 0 {
			base := int(it.tagOff)
			for i := 0; i < int(it.tagLen); i++ {
				if nt := normalizeSearchText(sh.arena.Get(sh.tagSpans[base+i])); nt != "" {
					b.WriteByte(' ')
					b.WriteString(nt)
				}
			}
		}
		if it.releaseYear > 0 {
			b.WriteByte(' ')
			b.WriteString(strconv.Itoa(int(it.releaseYear)))
		}
		if allTokensPresent(b.String(), qTokens) {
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

// hydrateItemUserState populates UserState for a single item, using chunkedBitset
// Euler-Tour range counting for containers (series, season, album) and direct
// lookup for playable items.
func hydrateItemUserState(sh *libraryShard, it *ItemSummary, u *userEntry, access UserAccess) UserItemSummary {
	var st UserItemSummary
	if u != nil {
		st, _ = u.getState(it.ID)
	}

	if !it.Kind.IsContainer() || sh == nil {
		return st
	}

	iv, ok := sh.eulerByID.Get(it.ID)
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
		bs := u.watchedBitsetForShard(sh)
		watchedCount := bs.CountRange(iv.tin, iv.tout)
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
		leafPos := sh.leafItemIdx[p]
		if !allowsCompactItem(access, sh, leafPos) {
			continue
		}
		accessibleTotal++
		if u != nil && u.isWatchedLocked(sh.items[leafPos].id) {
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
