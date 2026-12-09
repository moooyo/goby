package catalog

import (
	"container/list"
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
	LoadedShards     int
	DegradedShards   int
	TotalItems       int
	MemoryBytes      int64
	UserStateBytes   int64
	DetailCacheBytes int64
	TotalMemoryBytes int64
	MaxMemoryBytes   int64
	CachedUsers      int
	PatchCount       int64
	RebuildCount     int64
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

const kindCountSlots = 8

func kindSlot(k ItemKind) int {
	switch k {
	case KindMovie:
		return 0
	case KindSeries:
		return 1
	case KindSeason:
		return 2
	case KindEpisode:
		return 3
	case KindAlbum:
		return 4
	case KindTrack:
		return 5
	case KindOther:
		return 6
	default:
		return 7
	}
}

// libraryShard is an immutable copy-on-write CQRS snapshot for a single library.
// Updating a library swaps only that library's atomic.Pointer[libraryShard].
type libraryShard struct {
	generation     uint64
	library        LibraryView
	degraded       bool
	estimatedBytes int64
	lastAccessUnix atomic.Int64

	items          []ItemSummary
	normTitles     []string
	normOrigTitles []string
	byID           map[int64]int32
	kindCounts     [kindCountSlots]int

	// Compact pre-sorted index slices (4 bytes per entry).
	bySortTitle      []int32
	byAddedDesc      []int32
	byPremiereDesc   []int32
	premiereNonEmpty int
	byRatingDesc     []int32
	ratingNonZero    int

	// Tree adjacency and Euler-Tour intervals.
	seriesIndices    []int32
	seasonsBySeries  map[int64][]int32
	episodesByParent map[int64][]int32
	episodesBySeries map[int64][]int32
	tracksByAlbum    map[int64][]int32
	eulerByID        map[int64]eulerInterval
	leafItemIDs      []int64
	leafItemIdx      []int32
	leafPosByID      map[int64]int32

	// Compact EN + CJK bigram/trigram inverted index (sorted item indices).
	ngrams map[string][]int32
}

func cloneShardShell(old *libraryShard) *libraryShard {
	next := &libraryShard{
		generation:       old.generation,
		library:          old.library,
		degraded:         old.degraded,
		estimatedBytes:   old.estimatedBytes,
		items:            old.items,
		normTitles:       old.normTitles,
		normOrigTitles:   old.normOrigTitles,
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
		ngrams:           old.ngrams,
	}
	next.lastAccessUnix.Store(old.lastAccessUnix.Load())
	return next
}

func (sh *libraryShard) kindCount(k ItemKind) (int, bool) {
	slot := kindSlot(k)
	if slot >= 7 {
		return 0, false
	}
	return sh.kindCounts[slot], true
}

// Index is a per-library sharded Copy-on-Write CQRS index with an explicit RAM
// budget, cold-shard LRU eviction, Euler-Tour subtree progress counters, EN+CJK
// N-gram search, and an active-user LRU playstate cache with lazy singleflight hydration.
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
// If the single shard exceeds MaxMemoryBytes, only that library is marked degraded.
// If adding/replacing a fitting shard would exceed MaxMemoryBytes, least-recently-used
// cold shards are evicted (marked degraded) until the new hot shard fits.
func (idx *Index) ReplaceLibrary(data LibraryShardData) (degraded bool) {
	if data.Library.ItemCount == 0 && len(data.Items) > 0 {
		data.Library.ItemCount = len(data.Items)
	}

	gen := idx.allocGen()

	// Pre-allocation lower-bound budget check to avoid transient heap spikes on oversized shards.
	if preEstimateMinShardBytes(data.Items) > idx.cfg.MaxMemoryBytes {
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

	if candidate == nil || candidate.estimatedBytes > idx.cfg.MaxMemoryBytes {
		ptr.Store(&libraryShard{
			generation:     gen,
			library:        lib,
			degraded:       true,
			estimatedBytes: 0,
		})
		idx.totalMemoryBytes -= oldBytes
		idx.rebuildCount.Add(1)
		return true
	}

	projected := idx.totalMemoryBytes - oldBytes + candidate.estimatedBytes
	if projected > idx.cfg.MaxMemoryBytes {
		idx.evictColdShardsLocked(lib.ID, projected-idx.cfg.MaxMemoryBytes)
		projected = idx.totalMemoryBytes - oldBytes + candidate.estimatedBytes
		if projected > idx.cfg.MaxMemoryBytes {
			ptr.Store(&libraryShard{
				generation:     gen,
				library:        lib,
				degraded:       true,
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

// evictColdShardsLocked evicts least-recently-used non-degraded shards other than
// excludeLibID, marking them degraded and freeing their RAM until at least bytesNeeded
// bytes have been reclaimed (or no evictable shards remain). Caller holds idx.shardsMu.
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

// PatchItems applies a small incremental batch of flat or hierarchical item upserts
// (<= maxPatchItems) to an already-loaded, non-degraded shard using Copy-on-Write
// structural sharing. Unchanged sorted slices, unaffected N-gram posting lists, and
// (when tree topology is unchanged) Euler-Tour / adjacency maps are shared directly.
// Returns false when a full ReplaceLibrary rebuild is required (missing/degraded
// shard, batch > maxPatchItems, or single-shard memory budget exceeded).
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
// Copy-on-Write, rebuilding only hierarchy/Euler-Tour structures when hierarchical
// items or tree links change.
func (idx *Index) ApplyDelta(libraryID int64, upserts []ItemSummary, removeIDs []int64) bool {
	if len(upserts) == 0 && len(removeIDs) == 0 {
		return false
	}

	// Deduplicate incoming upserts by ID (last write wins) and validate basic invariants.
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

	// Deduplicate removals, excluding any ID that is also being upserted.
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
			// All requested removals were already absent and there were no upserts.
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

		if next.estimatedBytes > idx.cfg.MaxMemoryBytes {
			idx.shardsMu.Unlock()
			return false
		}

		projected := idx.totalMemoryBytes - old.estimatedBytes + next.estimatedBytes
		if projected > idx.cfg.MaxMemoryBytes {
			idx.evictColdShardsLocked(libraryID, projected-idx.cfg.MaxMemoryBytes)
			projected = idx.totalMemoryBytes - old.estimatedBytes + next.estimatedBytes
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
	pos      int32
	isNew    bool
	item     ItemSummary
	normTit  string
	normOrig string
}

func buildPatchedShard(old *libraryShard, incoming []ItemSummary) (*libraryShard, bool) {
	ops := make([]patchOp, len(incoming))
	newCount := 0
	var (
		normTitleChanged bool
		normOrigChanged  bool
		ngramsChanged    bool
		sortTitleChanged bool
		addedChanged     bool
		premiereChanged  bool
		ratingChanged    bool
		hierarchyChanged bool
	)

	for i, it := range incoming {
		existingPos, exists := old.byID[it.ID]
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
			ops[i] = patchOp{
				pos:      pos,
				isNew:    true,
				item:     it,
				normTit:  normTit,
				normOrig: normOrig,
			}
			normTitleChanged = true
			normOrigChanged = true
			ngramsChanged = true
			sortTitleChanged = true
			addedChanged = true
			premiereChanged = true
			ratingChanged = true
			continue
		}

		prev := &old.items[existingPos]
		if isHierarchicalOrLinked(prev) || isHierarchicalOrLinked(&it) {
			if prev.Kind != it.Kind ||
				prev.ParentID != it.ParentID ||
				prev.SeriesID != it.SeriesID ||
				prev.GroupNum != it.GroupNum ||
				prev.ItemNum != it.ItemNum {
				hierarchyChanged = true
			}
		}

		normTit := old.normTitles[existingPos]
		if prev.Title != it.Title {
			normTit = normalizeSearchText(it.Title)
			normTitleChanged = true
			ngramsChanged = true
		}
		normOrig := old.normOrigTitles[existingPos]
		if prev.OriginalTitle != it.OriginalTitle {
			if it.OriginalTitle != "" {
				normOrig = normalizeSearchText(it.OriginalTitle)
			} else {
				normOrig = ""
			}
			normOrigChanged = true
			ngramsChanged = true
		}
		if prev.ReleaseYear != it.ReleaseYear || !slices.Equal(prev.Tags, it.Tags) {
			ngramsChanged = true
		}
		if strings.ToLower(prev.SortTitle) != strings.ToLower(it.SortTitle) {
			sortTitleChanged = true
		}
		if prev.AddedAtUnix != it.AddedAtUnix {
			addedChanged = true
		}
		if prev.PremiereDate != it.PremiereDate || prev.ReleaseYear != it.ReleaseYear {
			premiereChanged = true
		}
		if prev.CommunityRating != it.CommunityRating {
			ratingChanged = true
		}

		ops[i] = patchOp{
			pos:      existingPos,
			isNew:    false,
			item:     it,
			normTit:  normTit,
			normOrig: normOrig,
		}
	}

	next := cloneShardShell(old)

	nextLen := len(old.items) + newCount
	nextItems := make([]ItemSummary, nextLen)
	copy(nextItems, old.items)

	var nextByID map[int64]int32
	if newCount > 0 {
		nextByID = make(map[int64]int32, len(old.byID)+newCount)
		maps.Copy(nextByID, old.byID)
	} else {
		nextByID = old.byID
	}

	var nextNormTitles []string
	if normTitleChanged {
		nextNormTitles = make([]string, nextLen)
		copy(nextNormTitles, old.normTitles)
	} else {
		nextNormTitles = old.normTitles
	}

	var nextNormOrigTitles []string
	if normOrigChanged {
		nextNormOrigTitles = make([]string, nextLen)
		copy(nextNormOrigTitles, old.normOrigTitles)
	} else {
		nextNormOrigTitles = old.normOrigTitles
	}

	var bytesDelta int64
	if newCount > 0 {
		// Four int32 pre-sorted slices (4 * 4 = 16 bytes) + byID map entry (32 bytes) per new item.
		bytesDelta += int64(newCount) * (16 + 32)
	}

	for i := range ops {
		op := &ops[i]
		if op.isNew {
			bytesDelta += quickEstimateItemBytes(&op.item)
			bytesDelta += 16 + int64(len(op.normTit))
			bytesDelta += 16 + int64(len(op.normOrig))
			nextByID[op.item.ID] = op.pos
			next.kindCounts[kindSlot(op.item.Kind)]++
		} else {
			prev := &old.items[op.pos]
			bytesDelta += quickEstimateItemBytes(&op.item) - quickEstimateItemBytes(prev)
			bytesDelta += int64(len(op.normTit)) - int64(len(old.normTitles[op.pos]))
			bytesDelta += int64(len(op.normOrig)) - int64(len(old.normOrigTitles[op.pos]))
			if prev.Kind != op.item.Kind {
				next.kindCounts[kindSlot(prev.Kind)]--
				next.kindCounts[kindSlot(op.item.Kind)]++
			}
		}
		nextItems[op.pos] = op.item
		if normTitleChanged {
			nextNormTitles[op.pos] = op.normTit
		}
		if normOrigChanged {
			nextNormOrigTitles[op.pos] = op.normOrig
		}
	}

	next.items = nextItems
	next.byID = nextByID
	next.normTitles = nextNormTitles
	next.normOrigTitles = nextNormOrigTitles
	next.library.ItemCount = nextLen

	// Update N-gram inverted index with Copy-on-Write cloning of only affected posting lists.
	if ngramsChanged {
		removals := make(map[string][]int32)
		additions := make(map[string][]int32)
		oldGrams := make(map[string]struct{}, 32)
		newGrams := make(map[string]struct{}, 32)

		for i := range ops {
			op := &ops[i]
			clear(oldGrams)
			clear(newGrams)
			if !op.isNew {
				prev := &old.items[op.pos]
				if prev.Title == op.item.Title &&
					prev.OriginalTitle == op.item.OriginalTitle &&
					prev.ReleaseYear == op.item.ReleaseYear &&
					slices.Equal(prev.Tags, op.item.Tags) {
					continue
				}
				collectItemGrams(prev, old.normTitles[op.pos], old.normOrigTitles[op.pos], oldGrams)
			}
			collectItemGrams(&op.item, op.normTit, op.normOrig, newGrams)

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

		bytesDelta += applyNgramPatches(old, next, removals, additions)
	}

	// Patch only the pre-sorted slices whose keys changed (O(N) merge; untouched slices shared).
	if sortTitleChanged {
		removed := make(map[int32]struct{}, len(ops))
		inserted := make([]int32, 0, len(ops))
		for i := range ops {
			op := &ops[i]
			if op.isNew {
				inserted = append(inserted, op.pos)
			} else if strings.ToLower(old.items[op.pos].SortTitle) != strings.ToLower(op.item.SortTitle) {
				removed[op.pos] = struct{}{}
				inserted = append(inserted, op.pos)
			}
		}
		next.bySortTitle = patchSortedSlice(old.bySortTitle, removed, inserted, func(a, b int32) bool {
			la := strings.ToLower(nextItems[a].SortTitle)
			lb := strings.ToLower(nextItems[b].SortTitle)
			if la != lb {
				return la < lb
			}
			return nextItems[a].ID < nextItems[b].ID
		})
	}

	if addedChanged {
		removed := make(map[int32]struct{}, len(ops))
		inserted := make([]int32, 0, len(ops))
		for i := range ops {
			op := &ops[i]
			if op.isNew {
				inserted = append(inserted, op.pos)
			} else if old.items[op.pos].AddedAtUnix != op.item.AddedAtUnix {
				removed[op.pos] = struct{}{}
				inserted = append(inserted, op.pos)
			}
		}
		next.byAddedDesc = patchSortedSlice(old.byAddedDesc, removed, inserted, func(a, b int32) bool {
			if nextItems[a].AddedAtUnix != nextItems[b].AddedAtUnix {
				return nextItems[a].AddedAtUnix > nextItems[b].AddedAtUnix
			}
			return nextItems[a].ID > nextItems[b].ID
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
				prev := &old.items[op.pos]
				if prev.PremiereDate != op.item.PremiereDate || prev.ReleaseYear != op.item.ReleaseYear {
					removed[op.pos] = struct{}{}
					inserted = append(inserted, op.pos)
					oldHas := prev.PremiereDate != "" || prev.ReleaseYear > 0
					if newHas && !oldHas {
						nonEmpty++
					} else if !newHas && oldHas {
						nonEmpty--
					}
				}
			}
		}
		next.byPremiereDesc = patchSortedSlice(old.byPremiereDesc, removed, inserted, func(a, b int32) bool {
			aHas := nextItems[a].PremiereDate != "" || nextItems[a].ReleaseYear > 0
			bHas := nextItems[b].PremiereDate != "" || nextItems[b].ReleaseYear > 0
			if aHas != bHas {
				return aHas
			}
			if nextItems[a].PremiereDate != nextItems[b].PremiereDate {
				return nextItems[a].PremiereDate > nextItems[b].PremiereDate
			}
			if nextItems[a].ReleaseYear != nextItems[b].ReleaseYear {
				return nextItems[a].ReleaseYear > nextItems[b].ReleaseYear
			}
			return nextItems[a].ID > nextItems[b].ID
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
				prev := &old.items[op.pos]
				if prev.CommunityRating != op.item.CommunityRating {
					removed[op.pos] = struct{}{}
					inserted = append(inserted, op.pos)
					oldHas := prev.CommunityRating > 0
					if newHas && !oldHas {
						nonZero++
					} else if !newHas && oldHas {
						nonZero--
					}
				}
			}
		}
		next.byRatingDesc = patchSortedSlice(old.byRatingDesc, removed, inserted, func(a, b int32) bool {
			aHas := nextItems[a].CommunityRating > 0
			bHas := nextItems[b].CommunityRating > 0
			if aHas != bHas {
				return aHas
			}
			if nextItems[a].CommunityRating != nextItems[b].CommunityRating {
				return nextItems[a].CommunityRating > nextItems[b].CommunityRating
			}
			return nextItems[a].ID > nextItems[b].ID
		})
		next.ratingNonZero = nonZero
	}

	if hierarchyChanged {
		oldHierBytes := estimateHierarchyBytes(old)
		buildHierarchyAndEuler(next)
		bytesDelta += estimateHierarchyBytes(next) - oldHierBytes
	}

	next.estimatedBytes = old.estimatedBytes + bytesDelta
	if next.estimatedBytes < 0 {
		next.estimatedBytes = 0
	}
	return next, true
}

// buildRemovedShard incrementally removes the specified itemIDs from old using
// swap-with-last compaction so only removed items and at most len(removeIDs)
// relocated tail items touch the N-gram postings, while preserving CoW immutability.
func buildRemovedShard(old *libraryShard, removeIDs []int64) (*libraryShard, bool) {
	removedPosSet := make(map[int32]struct{}, len(removeIDs))
	for _, id := range removeIDs {
		if pos, ok := old.byID[id]; ok {
			removedPosSet[pos] = struct{}{}
		}
	}
	if len(removedPosSet) == 0 {
		return old, false
	}

	oldLen := len(old.items)
	remCount := len(removedPosSet)
	nextLen := oldLen - remCount

	// Pair vacated slots in [0, nextLen) with surviving tail items in [nextLen, oldLen).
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
	nextItems := make([]ItemSummary, nextLen)
	copy(nextItems, old.items[:nextLen])
	nextNormTitles := make([]string, nextLen)
	copy(nextNormTitles, old.normTitles[:nextLen])
	nextNormOrigTitles := make([]string, nextLen)
	copy(nextNormOrigTitles, old.normOrigTitles[:nextLen])

	nextByID := make(map[int64]int32, nextLen)
	maps.Copy(nextByID, old.byID)

	var bytesDelta int64 = -int64(remCount) * (16 + 32)
	var hierarchyChanged bool

	for pos := range removedPosSet {
		remItem := &old.items[pos]
		delete(nextByID, remItem.ID)
		next.kindCounts[kindSlot(remItem.Kind)]--
		bytesDelta -= quickEstimateItemBytes(remItem)
		bytesDelta -= 16 + int64(len(old.normTitles[pos]))
		bytesDelta -= 16 + int64(len(old.normOrigTitles[pos]))
		if remItem.PremiereDate != "" || remItem.ReleaseYear > 0 {
			next.premiereNonEmpty--
		}
		if remItem.CommunityRating > 0 {
			next.ratingNonZero--
		}
		if isHierarchicalOrLinked(remItem) {
			hierarchyChanged = true
		}
	}

	for oldTailPos, newPos := range remapOldToNew {
		moved := old.items[oldTailPos]
		nextItems[newPos] = moved
		nextNormTitles[newPos] = old.normTitles[oldTailPos]
		nextNormOrigTitles[newPos] = old.normOrigTitles[oldTailPos]
		nextByID[moved.ID] = newPos
		if isHierarchicalOrLinked(&moved) {
			hierarchyChanged = true
		}
	}

	next.items = nextItems
	next.normTitles = nextNormTitles
	next.normOrigTitles = nextNormOrigTitles
	next.byID = nextByID
	next.library.ItemCount = nextLen

	// Update N-grams only for removed items and relocated tail items.
	removals := make(map[string][]int32)
	additions := make(map[string][]int32)
	gramBuf := make(map[string]struct{}, 32)

	for pos := range removedPosSet {
		collectItemGrams(&old.items[pos], old.normTitles[pos], old.normOrigTitles[pos], gramBuf)
		for g := range gramBuf {
			removals[g] = append(removals[g], pos)
		}
	}
	for oldTailPos, newPos := range remapOldToNew {
		collectItemGrams(&old.items[oldTailPos], old.normTitles[oldTailPos], old.normOrigTitles[oldTailPos], gramBuf)
		for g := range gramBuf {
			removals[g] = append(removals[g], oldTailPos)
			additions[g] = append(additions[g], newPos)
		}
	}
	bytesDelta += applyNgramPatches(old, next, removals, additions)

	// Filter removed positions and remap moved tail positions in-place across sorted slices.
	next.bySortTitle = filterAndRemapSortedSlice(old.bySortTitle, removedPosSet, remapOldToNew, nextLen)
	next.byAddedDesc = filterAndRemapSortedSlice(old.byAddedDesc, removedPosSet, remapOldToNew, nextLen)
	next.byPremiereDesc = filterAndRemapSortedSlice(old.byPremiereDesc, removedPosSet, remapOldToNew, nextLen)
	next.byRatingDesc = filterAndRemapSortedSlice(old.byRatingDesc, removedPosSet, remapOldToNew, nextLen)

	if hierarchyChanged {
		oldHierBytes := estimateHierarchyBytes(old)
		buildHierarchyAndEuler(next)
		bytesDelta += estimateHierarchyBytes(next) - oldHierBytes
	}

	next.estimatedBytes = old.estimatedBytes + bytesDelta
	if next.estimatedBytes < 0 {
		next.estimatedBytes = 0
	}
	return next, true
}

func applyNgramPatches(old, next *libraryShard, removals, additions map[string][]int32) int64 {
	if len(removals) == 0 && len(additions) == 0 {
		return 0
	}
	nextNgrams := make(map[string][]int32, len(old.ngrams)+len(additions))
	maps.Copy(nextNgrams, old.ngrams)

	affected := make(map[string]struct{}, len(removals)+len(additions))
	for g := range removals {
		affected[g] = struct{}{}
	}
	for g := range additions {
		affected[g] = struct{}{}
	}

	var bytesDelta int64
	for g := range affected {
		oldList, existed := old.ngrams[g]
		var oldBytes int64
		if existed {
			oldBytes = 48 + int64(len(g)) + int64(len(oldList))*4
		}
		updatedList := patchSortedInt32(oldList, removals[g], additions[g])
		if len(updatedList) == 0 {
			delete(nextNgrams, g)
			bytesDelta -= oldBytes
		} else {
			nextNgrams[g] = updatedList
			newBytes := 48 + int64(len(g)) + int64(len(updatedList))*4
			bytesDelta += newBytes - oldBytes
		}
	}
	next.ngrams = nextNgrams
	return bytesDelta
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

func collectItemGrams(it *ItemSummary, normTitle, normOrig string, dst map[string]struct{}) {
	clear(dst)
	collectIndexGrams(normTitle, dst)
	if normOrig != "" {
		collectIndexGrams(normOrig, dst)
	}
	for _, tag := range it.Tags {
		if nt := normalizeSearchText(tag); nt != "" {
			collectIndexGrams(nt, dst)
		}
	}
	if it.ReleaseYear > 0 {
		collectIndexGrams(strconv.Itoa(int(it.ReleaseYear)), dst)
	}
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

// IsDegraded reports whether libraryID is registered in the index as degraded
// (exceeded the RAM budget or evicted as cold and must fall back to Repository).
func (idx *Index) IsDegraded(libraryID int64) bool {
	sh := idx.getShard(libraryID)
	return sh != nil && sh.degraded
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
		if pos, ok := sh.byID[itemID]; ok {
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

// buildHierarchyAndEuler constructs fresh Series -> Season -> Episode and Album -> Track
// adjacency maps and Euler-Tour DFS intervals on sh from sh.items and sh.byID.
func buildHierarchyAndEuler(sh *libraryShard) {
	items := sh.items
	byID := sh.byID
	n := len(items)

	sh.seriesIndices = nil
	sh.seasonsBySeries = make(map[int64][]int32)
	sh.episodesByParent = make(map[int64][]int32)
	sh.episodesBySeries = make(map[int64][]int32)
	sh.tracksByAlbum = make(map[int64][]int32)
	sh.eulerByID = make(map[int64]eulerInterval)
	sh.leafItemIDs = nil
	sh.leafItemIdx = nil
	sh.leafPosByID = make(map[int64]int32)

	var albumIndices []int32
	directEpisodesBySeries := make(map[int64][]int32)

	for i := 0; i < n; i++ {
		it := &items[i]
		idx32 := int32(i)
		switch it.Kind {
		case KindSeries:
			sh.seriesIndices = append(sh.seriesIndices, idx32)
		case KindSeason:
			sid := it.SeriesID
			if sid == 0 {
				sid = it.ParentID
			}
			if sid != 0 {
				sh.seasonsBySeries[sid] = append(sh.seasonsBySeries[sid], idx32)
			}
		case KindEpisode:
			if it.ParentID != 0 {
				if pIdx, ok := byID[it.ParentID]; ok && items[pIdx].Kind == KindSeason {
					sh.episodesByParent[it.ParentID] = append(sh.episodesByParent[it.ParentID], idx32)
				} else if it.SeriesID != 0 {
					directEpisodesBySeries[it.SeriesID] = append(directEpisodesBySeries[it.SeriesID], idx32)
				} else {
					sh.episodesByParent[it.ParentID] = append(sh.episodesByParent[it.ParentID], idx32)
				}
			} else if it.SeriesID != 0 {
				directEpisodesBySeries[it.SeriesID] = append(directEpisodesBySeries[it.SeriesID], idx32)
			}
		case KindAlbum:
			albumIndices = append(albumIndices, idx32)
		case KindTrack:
			if it.ParentID != 0 {
				sh.tracksByAlbum[it.ParentID] = append(sh.tracksByAlbum[it.ParentID], idx32)
			}
		}
	}

	sortByOrder := func(list []int32) {
		sort.Slice(list, func(i, j int) bool {
			a, b := &items[list[i]], &items[list[j]]
			if a.GroupNum != b.GroupNum {
				return a.GroupNum < b.GroupNum
			}
			if a.ItemNum != b.ItemNum {
				return a.ItemNum < b.ItemNum
			}
			return a.ID < b.ID
		})
	}

	sort.Slice(sh.seriesIndices, func(i, j int) bool {
		return items[sh.seriesIndices[i]].ID < items[sh.seriesIndices[j]].ID
	})
	for _, list := range sh.seasonsBySeries {
		sortByOrder(list)
	}
	for _, list := range sh.episodesByParent {
		sortByOrder(list)
	}
	for _, list := range directEpisodesBySeries {
		sortByOrder(list)
	}
	sort.Slice(albumIndices, func(i, j int) bool {
		return items[albumIndices[i]].ID < items[albumIndices[j]].ID
	})
	for _, list := range sh.tracksByAlbum {
		sortByOrder(list)
	}

	// Build Euler-Tour DFS intervals over playable leaves for Series -> Season -> Episode.
	for _, sIdx := range sh.seriesIndices {
		seriesID := items[sIdx].ID
		seriesTin := int32(len(sh.leafItemIDs))
		var allEps []int32

		for _, seaIdx := range sh.seasonsBySeries[seriesID] {
			seasonID := items[seaIdx].ID
			seasonTin := int32(len(sh.leafItemIDs))
			for _, epIdx := range sh.episodesByParent[seasonID] {
				pos := int32(len(sh.leafItemIDs))
				epID := items[epIdx].ID
				sh.leafItemIDs = append(sh.leafItemIDs, epID)
				sh.leafItemIdx = append(sh.leafItemIdx, epIdx)
				sh.leafPosByID[epID] = pos
				allEps = append(allEps, epIdx)
			}
			seasonTout := int32(len(sh.leafItemIDs))
			sh.eulerByID[seasonID] = eulerInterval{tin: seasonTin, tout: seasonTout}
		}

		for _, epIdx := range directEpisodesBySeries[seriesID] {
			pos := int32(len(sh.leafItemIDs))
			epID := items[epIdx].ID
			sh.leafItemIDs = append(sh.leafItemIDs, epID)
			sh.leafItemIdx = append(sh.leafItemIdx, epIdx)
			sh.leafPosByID[epID] = pos
			allEps = append(allEps, epIdx)
		}

		seriesTout := int32(len(sh.leafItemIDs))
		sh.eulerByID[seriesID] = eulerInterval{tin: seriesTin, tout: seriesTout}
		if len(allEps) > 0 {
			sh.episodesBySeries[seriesID] = allEps
		}
	}

	// Build Euler-Tour intervals for Album -> Track.
	for _, albIdx := range albumIndices {
		albumID := items[albIdx].ID
		albTin := int32(len(sh.leafItemIDs))
		for _, trIdx := range sh.tracksByAlbum[albumID] {
			pos := int32(len(sh.leafItemIDs))
			trID := items[trIdx].ID
			sh.leafItemIDs = append(sh.leafItemIDs, trID)
			sh.leafItemIdx = append(sh.leafItemIdx, trIdx)
			sh.leafPosByID[trID] = pos
		}
		albTout := int32(len(sh.leafItemIDs))
		sh.eulerByID[albumID] = eulerInterval{tin: albTin, tout: albTout}
	}
}

// buildLibraryShard constructs an immutable libraryShard with pre-sorted slices,
// Series -> Season -> Episode adjacency, Euler-Tour intervals, and EN+CJK N-gram index.
// When maxMemoryBytes > 0, it checks base footprint before allocating N-grams and aborts
// early during N-gram construction if the shard exceeds maxMemoryBytes, returning nil.
func buildLibraryShard(data LibraryShardData, gen uint64, maxMemoryBytes int64) *libraryShard {
	n := len(data.Items)
	items := make([]ItemSummary, n)
	normTitles := make([]string, n)
	normOrigTitles := make([]string, n)
	byID := make(map[int64]int32, n)
	var kindCounts [kindCountSlots]int

	for i, it := range data.Items {
		if it.SortTitle == "" {
			it.SortTitle = it.Title
		}
		if len(it.Tags) > 0 {
			tagsCopy := make([]string, len(it.Tags))
			copy(tagsCopy, it.Tags)
			it.Tags = tagsCopy
		}
		// CQRS shard holds protocol-neutral shared metadata; user playstate is overlaid per user.
		it.UserState = UserItemSummary{}
		items[i] = it
		normTitles[i] = normalizeSearchText(it.Title)
		if it.OriginalTitle != "" {
			normOrigTitles[i] = normalizeSearchText(it.OriginalTitle)
		}
		byID[it.ID] = int32(i)
		kindCounts[kindSlot(it.Kind)]++
	}

	sh := &libraryShard{
		generation:     gen,
		library:        data.Library,
		degraded:       false,
		items:          items,
		normTitles:     normTitles,
		normOrigTitles: normOrigTitles,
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
		lowerSortTitles[i] = strings.ToLower(items[i].SortTitle)
	}

	sort.Slice(sh.bySortTitle, func(i, j int) bool {
		a, b := sh.bySortTitle[i], sh.bySortTitle[j]
		if lowerSortTitles[a] != lowerSortTitles[b] {
			return lowerSortTitles[a] < lowerSortTitles[b]
		}
		return items[a].ID < items[b].ID
	})

	sort.Slice(sh.byAddedDesc, func(i, j int) bool {
		a, b := sh.byAddedDesc[i], sh.byAddedDesc[j]
		if items[a].AddedAtUnix != items[b].AddedAtUnix {
			return items[a].AddedAtUnix > items[b].AddedAtUnix
		}
		return items[a].ID > items[b].ID
	})

	sort.Slice(sh.byPremiereDesc, func(i, j int) bool {
		a, b := sh.byPremiereDesc[i], sh.byPremiereDesc[j]
		aHas := items[a].PremiereDate != "" || items[a].ReleaseYear > 0
		bHas := items[b].PremiereDate != "" || items[b].ReleaseYear > 0
		if aHas != bHas {
			return aHas
		}
		if items[a].PremiereDate != items[b].PremiereDate {
			return items[a].PremiereDate > items[b].PremiereDate
		}
		if items[a].ReleaseYear != items[b].ReleaseYear {
			return items[a].ReleaseYear > items[b].ReleaseYear
		}
		return items[a].ID > items[b].ID
	})
	for _, pos := range sh.byPremiereDesc {
		if items[pos].PremiereDate != "" || items[pos].ReleaseYear > 0 {
			sh.premiereNonEmpty++
		} else {
			break
		}
	}

	sort.Slice(sh.byRatingDesc, func(i, j int) bool {
		a, b := sh.byRatingDesc[i], sh.byRatingDesc[j]
		aHas := items[a].CommunityRating > 0
		bHas := items[b].CommunityRating > 0
		if aHas != bHas {
			return aHas
		}
		if items[a].CommunityRating != items[b].CommunityRating {
			return items[a].CommunityRating > items[b].CommunityRating
		}
		return items[a].ID > items[b].ID
	})
	for _, pos := range sh.byRatingDesc {
		if items[pos].CommunityRating > 0 {
			sh.ratingNonZero++
		} else {
			break
		}
	}

	buildHierarchyAndEuler(sh)

	// Check exact base footprint BEFORE allocating the N-gram inverted index.
	runningBytes := estimateShardBytesWithoutNgrams(sh)
	if maxMemoryBytes > 0 && runningBytes > maxMemoryBytes {
		return nil
	}

	// Build compact EN + CJK bigram/trigram inverted index with streaming budget check.
	sh.ngrams = make(map[string][]int32)
	seen := make(map[string]struct{}, 32)
	for i := 0; i < n; i++ {
		collectItemGrams(&items[i], normTitles[i], normOrigTitles[i], seen)
		idx32 := int32(i)
		for g := range seen {
			prev := sh.ngrams[g]
			if prev == nil {
				runningBytes += 48 + int64(len(g))
			}
			sh.ngrams[g] = append(prev, idx32)
			runningBytes += 4
		}
		if maxMemoryBytes > 0 && runningBytes > maxMemoryBytes {
			return nil
		}
	}

	sh.estimatedBytes = runningBytes
	return sh
}

func quickEstimateItemBytes(it *ItemSummary) int64 {
	total := int64(unsafe.Sizeof(ItemSummary{}))
	total += int64(len(it.Title) + len(it.SortTitle) + len(it.OriginalTitle) +
		len(it.PremiereDate) + len(it.PosterBlobKey) + len(it.BackdropBlobKey))
	for _, t := range it.Tags {
		total += 16 + int64(len(t))
	}
	return total
}

func quickEstimateItemsBytes(items []ItemSummary) int64 {
	var total int64
	for i := range items {
		total += quickEstimateItemBytes(&items[i])
	}
	return total
}

// preEstimateMinShardBytes computes a conservative lower bound on the full shard
// footprint (items + sorted slices + byID + norm string headers) before any allocation.
// Never overestimates so tight budgets that fit exact shard size are never rejected.
func preEstimateMinShardBytes(items []ItemSummary) int64 {
	n := int64(len(items))
	total := int64(unsafe.Sizeof(libraryShard{}))
	total += quickEstimateItemsBytes(items)
	// normTitles + normOrigTitles string headers (32B) + 4 int32 sorted slices (16B) + byID (32B).
	total += n * (32 + 16 + 32)
	return total
}

func estimateHierarchyBytes(sh *libraryShard) int64 {
	var total int64
	total += int64(len(sh.seriesIndices)) * 4
	total += int64(len(sh.leafItemIDs)) * 8
	total += int64(len(sh.leafItemIdx)) * 4
	total += int64(len(sh.eulerByID)) * 32
	total += int64(len(sh.leafPosByID)) * 32
	for _, list := range sh.seasonsBySeries {
		total += 48 + int64(len(list))*4
	}
	for _, list := range sh.episodesByParent {
		total += 48 + int64(len(list))*4
	}
	for _, list := range sh.episodesBySeries {
		total += 48 + int64(len(list))*4
	}
	for _, list := range sh.tracksByAlbum {
		total += 48 + int64(len(list))*4
	}
	return total
}

func estimateShardBytesWithoutNgrams(sh *libraryShard) int64 {
	var total int64 = int64(unsafe.Sizeof(*sh))
	total += quickEstimateItemsBytes(sh.items)

	for _, s := range sh.normTitles {
		total += 16 + int64(len(s))
	}
	for _, s := range sh.normOrigTitles {
		total += 16 + int64(len(s))
	}

	// Four int32 pre-sorted slices + byID map + hierarchy/Euler structures.
	total += int64(len(sh.bySortTitle)+len(sh.byAddedDesc)+len(sh.byPremiereDesc)+len(sh.byRatingDesc)) * 4
	total += int64(len(sh.byID)) * 32
	total += estimateHierarchyBytes(sh)
	return total
}

func estimateShardBytes(sh *libraryShard) int64 {
	total := estimateShardBytesWithoutNgrams(sh)
	for g, postings := range sh.ngrams {
		total += 48 + int64(len(g)) + int64(len(postings))*4
	}
	return total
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

		// Latin / numeric run: index all bigrams (fixing interior 2-char blind spot) and trigrams.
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

func (sh *libraryShard) search(qNorm string, qTokens []string, qGrams []string, access UserAccess, kindSet map[ItemKind]struct{}) []searchCandidate {
	if sh.degraded || len(sh.items) == 0 || !access.AllowsLibrary(sh.library.ID) {
		return nil
	}

	var candidates []int32
	if len(qGrams) > 0 {
		lists := make([][]int32, 0, len(qGrams))
		for _, g := range qGrams {
			p := sh.ngrams[g]
			if len(p) == 0 {
				return nil
			}
			lists = append(lists, p)
		}
		sort.Slice(lists, func(i, j int) bool {
			return len(lists[i]) < len(lists[j])
		})
		candidates = intersectSortedInt32(lists)
		if len(candidates) == 0 {
			return nil
		}
	} else {
		// Single-rune query (e.g. single CJK kanji or single letter): fast scan over shard.
		candidates = make([]int32, len(sh.items))
		for i := range sh.items {
			candidates[i] = int32(i)
		}
	}

	out := make([]searchCandidate, 0, min(len(candidates), 32))
	for _, pos := range candidates {
		it := &sh.items[pos]
		if len(kindSet) > 0 {
			if _, ok := kindSet[it.Kind]; !ok {
				continue
			}
		}
		if !access.AllowsItem(it) {
			continue
		}
		score := scoreSearchMatch(it, sh.normTitles[pos], sh.normOrigTitles[pos], qNorm, qTokens)
		if score <= 0 {
			continue
		}
		out = append(out, searchCandidate{shard: sh, idx: pos, score: score})
	}
	return out
}

// searchFuzzy performs a bounded relaxed-gram union (>= 60% query bigram overlap,
// capped candidate evaluation) scored with Levenshtein edit distance <= 1
// (or <= 2 for queries >= 8 runes).
func (sh *libraryShard) searchFuzzy(qNorm string, qTokens []string, access UserAccess, kindSet map[ItemKind]struct{}) []searchCandidate {
	if sh.degraded || len(sh.items) == 0 || !access.AllowsLibrary(sh.library.ID) {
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
		for _, pos := range sh.ngrams[g] {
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
		it := &sh.items[c.pos]
		if len(kindSet) > 0 {
			if _, ok := kindSet[it.Kind]; !ok {
				continue
			}
		}
		if !access.AllowsItem(it) {
			continue
		}
		score := scoreFuzzyMatch(sh.normTitles[c.pos], sh.normOrigTitles[c.pos], qRunes, qTokRunes, maxDist)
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

	// Score release year and tags when matched directly.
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
		// Multi-token cross-field match combining title, original title, tags, and release year.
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

// -----------------------------------------------------------------------------
// Active-User LRU Cache with Singleflight Hydration & Euler-Tour Cache
// -----------------------------------------------------------------------------

type cachedEulerWatched struct {
	watchedVer uint64
	positions  []int32 // immutable sorted Euler-Tour leaf positions watched by user
}

type userEntry struct {
	userID   int64
	estBytes atomic.Int64

	mu         sync.RWMutex
	states     map[int64]UserItemSummary
	resumeIDs  map[int64]struct{} // itemIDs with PositionMS > 0 && !Watched
	watchedIDs map[int64]struct{} // itemIDs with Watched == true
	watchedVer uint64
	eulerCache map[uint64]cachedEulerWatched
}

func newUserEntry(userID int64, states map[int64]UserItemSummary) *userEntry {
	if states == nil {
		states = make(map[int64]UserItemSummary)
	}
	resumeIDs := make(map[int64]struct{})
	watchedIDs := make(map[int64]struct{})
	for itemID, st := range states {
		if st.Watched {
			watchedIDs[itemID] = struct{}{}
		} else if st.PositionMS > 0 {
			resumeIDs[itemID] = struct{}{}
		}
	}
	u := &userEntry{
		userID:     userID,
		states:     states,
		resumeIDs:  resumeIDs,
		watchedIDs: watchedIDs,
		eulerCache: make(map[uint64]cachedEulerWatched),
	}
	u.recomputeEstBytesLocked()
	return u
}

func (u *userEntry) recomputeEstBytesLocked() {
	total := int64(unsafe.Sizeof(*u)) + 128
	total += int64(len(u.states)) * (int64(unsafe.Sizeof(UserItemSummary{})) + 32)
	total += int64(len(u.resumeIDs)) * 24
	total += int64(len(u.watchedIDs)) * 24
	for _, c := range u.eulerCache {
		total += 48 + int64(len(c.positions))*4
	}
	u.estBytes.Store(total)
}

func (u *userEntry) updateSecondaryLocked(itemID int64, st UserItemSummary) {
	if st.Watched {
		u.watchedIDs[itemID] = struct{}{}
		delete(u.resumeIDs, itemID)
	} else {
		delete(u.watchedIDs, itemID)
		if st.PositionMS > 0 {
			u.resumeIDs[itemID] = struct{}{}
		} else {
			delete(u.resumeIDs, itemID)
		}
	}
}

func (u *userEntry) getState(itemID int64) (UserItemSummary, bool) {
	if u == nil {
		return UserItemSummary{}, false
	}
	u.mu.RLock()
	st, ok := u.states[itemID]
	u.mu.RUnlock()
	return st, ok
}

func (u *userEntry) applyDelta(itemID int64, state UserItemSummary) {
	u.mu.Lock()
	prev := u.states[itemID]
	if prev.LastPlayedUnix > 0 && state.LastPlayedUnix > 0 && state.LastPlayedUnix < prev.LastPlayedUnix {
		u.mu.Unlock()
		return
	}
	u.states[itemID] = state
	u.updateSecondaryLocked(itemID, state)
	if prev.Watched != state.Watched {
		u.watchedVer++
	}
	u.recomputeEstBytesLocked()
	u.mu.Unlock()
}

func (u *userEntry) applyProgressDelta(itemID, positionMS, lastPlayedUnix int64) {
	pos := max(positionMS, 0)
	u.mu.Lock()
	st := u.states[itemID]
	if lastPlayedUnix == 0 || st.LastPlayedUnix == 0 || lastPlayedUnix >= st.LastPlayedUnix {
		st.PositionMS = pos
		if lastPlayedUnix > st.LastPlayedUnix {
			st.LastPlayedUnix = lastPlayedUnix
		}
		u.states[itemID] = st
		u.updateSecondaryLocked(itemID, st)
		u.recomputeEstBytesLocked()
	}
	u.mu.Unlock()
}

// withReadLock invokes fn while holding u's read lock, exposing the underlying
// state map and secondary resume/watched ID sets without cloning. Callers must
// not mutate the passed maps, perform I/O, or re-enter u's methods inside fn.
func (u *userEntry) withReadLock(fn func(states map[int64]UserItemSummary, resumeIDs, watchedIDs map[int64]struct{})) {
	if u == nil {
		return
	}
	u.mu.RLock()
	fn(u.states, u.resumeIDs, u.watchedIDs)
	u.mu.RUnlock()
}

// watchedPositionsForShard returns an immutable sorted slice of Euler-Tour leaf positions
// watched by this user in shard, cached per (shard.generation, user.watchedVer).
func (u *userEntry) watchedPositionsForShard(sh *libraryShard) []int32 {
	if u == nil || len(sh.leafItemIDs) == 0 {
		return nil
	}

	u.mu.RLock()
	if c, ok := u.eulerCache[sh.generation]; ok && c.watchedVer == u.watchedVer {
		u.mu.RUnlock()
		return c.positions
	}
	u.mu.RUnlock()

	u.mu.Lock()
	defer u.mu.Unlock()

	if c, ok := u.eulerCache[sh.generation]; ok && c.watchedVer == u.watchedVer {
		return c.positions
	}

	var positions []int32
	if len(u.watchedIDs) <= len(sh.leafItemIDs) {
		for itemID := range u.watchedIDs {
			if pos, ok := sh.leafPosByID[itemID]; ok {
				positions = append(positions, pos)
			}
		}
		slices.Sort(positions)
	} else {
		for pos, itemID := range sh.leafItemIDs {
			if _, ok := u.watchedIDs[itemID]; ok {
				positions = append(positions, int32(pos))
			}
		}
	}

	// Keep per-user euler cache bounded so obsolete shard generations are reclaimed.
	if len(u.eulerCache) >= 32 {
		clear(u.eulerCache)
	}
	u.eulerCache[sh.generation] = cachedEulerWatched{
		watchedVer: u.watchedVer,
		positions:  positions,
	}
	u.recomputeEstBytesLocked()
	return positions
}

// hydrateItemUserState populates UserState for a single item, using Euler-Tour intervals
// for containers (series, season, album) and direct map lookup for playable items.
func hydrateItemUserState(sh *libraryShard, it *ItemSummary, u *userEntry, access UserAccess) UserItemSummary {
	var st UserItemSummary
	if u != nil {
		st, _ = u.getState(it.ID)
	}

	if !it.Kind.IsContainer() || sh == nil {
		return st
	}

	iv, ok := sh.eulerByID[it.ID]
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
		watchedPos := u.watchedPositionsForShard(sh)
		var watchedCount int32
		if len(watchedPos) > 0 {
			lo := sort.Search(len(watchedPos), func(i int) bool { return watchedPos[i] >= iv.tin })
			hi := sort.Search(len(watchedPos), func(i int) bool { return watchedPos[i] >= iv.tout })
			watchedCount = int32(hi - lo)
		}
		st.UnplayedCount = total - watchedCount
		st.PlayedPercent = float32(watchedCount) * 100.0 / float32(total)
		st.Watched = st.UnplayedCount == 0 && total > 0
		return st
	}

	// Policy-filtered subtree count (parental rating / blocked tags active):
	// scan only this container's contiguous Euler-Tour leaf slice with zero recursion.
	var accessibleTotal, watchedCount int32
	if u != nil {
		u.mu.RLock()
	}
	for p := iv.tin; p < iv.tout; p++ {
		leaf := &sh.items[sh.leafItemIdx[p]]
		if !access.AllowsItem(leaf) {
			continue
		}
		accessibleTotal++
		if u != nil {
			if lst, ok := u.states[leaf.ID]; ok && lst.Watched {
				watchedCount++
			}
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

type userLoadCall struct {
	done  chan struct{}
	entry *userEntry
	err   error
}

type pendingItemDelta struct {
	hasFull        bool
	full           UserItemSummary
	hasProgress    bool
	positionMS     int64
	lastPlayedUnix int64
}

type userStateCache struct {
	maxUsers int

	mu           sync.Mutex
	ll           *list.List
	entries      map[int64]*list.Element
	pending      map[int64]map[int64]pendingItemDelta
	pendingOrder []int64
	inflight     map[int64]*userLoadCall
}

func newUserStateCache(maxUsers int) *userStateCache {
	if maxUsers <= 0 {
		maxUsers = DefaultMaxCachedUsers
	}
	return &userStateCache{
		maxUsers: maxUsers,
		ll:       list.New(),
		entries:  make(map[int64]*list.Element),
		pending:  make(map[int64]map[int64]pendingItemDelta),
		inflight: make(map[int64]*userLoadCall),
	}
}

func (c *userStateCache) Len() int {
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	return n
}

func (c *userStateCache) EstimatedBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var total int64
	for _, elem := range c.entries {
		entry := elem.Value.(*userEntry)
		total += entry.estBytes.Load() + 64 // list.Element + map entry overhead
	}
	for _, m := range c.pending {
		total += 64 + int64(len(m))*(int64(unsafe.Sizeof(pendingItemDelta{}))+32)
	}
	return total
}

func (c *userStateCache) getOrCreatePendingLocked(userID int64) map[int64]pendingItemDelta {
	m, ok := c.pending[userID]
	if !ok {
		for len(c.pending) >= c.maxUsers && len(c.pendingOrder) > 0 {
			oldest := c.pendingOrder[0]
			c.pendingOrder = c.pendingOrder[1:]
			delete(c.pending, oldest)
		}
		m = make(map[int64]pendingItemDelta, 4)
		c.pending[userID] = m
		c.pendingOrder = append(c.pendingOrder, userID)
	}
	return m
}

func (c *userStateCache) ApplyDelta(userID, itemID int64, state UserItemSummary) {
	if userID == 0 {
		return
	}
	c.mu.Lock()
	if elem, ok := c.entries[userID]; ok {
		entry := elem.Value.(*userEntry)
		c.ll.MoveToFront(elem)
		c.mu.Unlock()
		entry.applyDelta(itemID, state)
		return
	}

	// User not yet hydrated in LRU: record full delta so it is overlaid atomically upon hydration.
	m := c.getOrCreatePendingLocked(userID)
	if cur, ok := m[itemID]; ok && cur.hasFull && cur.full.LastPlayedUnix > 0 && state.LastPlayedUnix > 0 && state.LastPlayedUnix < cur.full.LastPlayedUnix {
		c.mu.Unlock()
		return
	}
	m[itemID] = pendingItemDelta{
		hasFull: true,
		full:    state,
	}
	c.mu.Unlock()
}

func (c *userStateCache) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	if userID == 0 {
		return
	}
	pos := max(positionMS, 0)
	c.mu.Lock()
	if elem, ok := c.entries[userID]; ok {
		entry := elem.Value.(*userEntry)
		c.ll.MoveToFront(elem)
		c.mu.Unlock()
		entry.applyProgressDelta(itemID, pos, lastPlayedUnix)
		return
	}

	// User not yet hydrated in LRU: record incremental progress delta without clobbering
	// persisted watched/favorite/play_count fields when hydration runs.
	m := c.getOrCreatePendingLocked(userID)
	d := m[itemID]
	if d.hasFull {
		if lastPlayedUnix == 0 || d.full.LastPlayedUnix == 0 || lastPlayedUnix >= d.full.LastPlayedUnix {
			d.full.PositionMS = pos
			if lastPlayedUnix > d.full.LastPlayedUnix {
				d.full.LastPlayedUnix = lastPlayedUnix
			}
		}
	} else if !d.hasProgress || lastPlayedUnix == 0 || d.lastPlayedUnix == 0 || lastPlayedUnix >= d.lastPlayedUnix {
		d.hasProgress = true
		d.positionMS = pos
		if lastPlayedUnix > d.lastPlayedUnix {
			d.lastPlayedUnix = lastPlayedUnix
		}
	}
	m[itemID] = d
	c.mu.Unlock()
}

func (c *userStateCache) GetOrLoad(ctx context.Context, userID int64, loader func(context.Context, int64) (map[int64]UserItemSummary, error)) (*userEntry, error) {
	c.mu.Lock()
	if elem, ok := c.entries[userID]; ok {
		entry := elem.Value.(*userEntry)
		c.ll.MoveToFront(elem)
		c.mu.Unlock()
		return entry, nil
	}

	if call, ok := c.inflight[userID]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.entry, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	call := &userLoadCall{done: make(chan struct{})}
	c.inflight[userID] = call
	c.mu.Unlock()

	var loaded map[int64]UserItemSummary
	var err error
	if loader != nil {
		loaded, err = loader(ctx, userID)
	}

	c.mu.Lock()
	delete(c.inflight, userID)
	if err != nil {
		call.err = err
		close(call.done)
		c.mu.Unlock()
		return nil, err
	}

	if loaded == nil {
		loaded = make(map[int64]UserItemSummary)
	}
	// Overlay any synchronous deltas written before or during hydration.
	if deltas, ok := c.pending[userID]; ok {
		for itemID, d := range deltas {
			if d.hasFull {
				loaded[itemID] = d.full
			} else if d.hasProgress {
				st := loaded[itemID]
				if d.lastPlayedUnix == 0 || st.LastPlayedUnix == 0 || d.lastPlayedUnix >= st.LastPlayedUnix {
					st.PositionMS = d.positionMS
					if d.lastPlayedUnix > st.LastPlayedUnix {
						st.LastPlayedUnix = d.lastPlayedUnix
					}
					loaded[itemID] = st
				}
			}
		}
		delete(c.pending, userID)
	}

	entry := newUserEntry(userID, loaded)
	if existing, ok := c.entries[userID]; ok {
		c.ll.MoveToFront(existing)
		entry = existing.Value.(*userEntry)
	} else {
		elem := c.ll.PushFront(entry)
		c.entries[userID] = elem
		for c.ll.Len() > c.maxUsers {
			tail := c.ll.Back()
			if tail == nil {
				break
			}
			evicted := tail.Value.(*userEntry)
			delete(c.entries, evicted.userID)
			c.ll.Remove(tail)
		}
	}

	call.entry = entry
	close(call.done)
	c.mu.Unlock()
	return entry, nil
}
