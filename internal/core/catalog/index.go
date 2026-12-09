package catalog

import (
	"container/list"
	"context"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unsafe"
)

const (
	// DefaultMaxMemoryBytes is the default CQRS RAM budget across all loaded library shards (256 MiB).
	DefaultMaxMemoryBytes int64 = 256 << 20
	// DefaultMaxCachedUsers is the default active-user LRU capacity (explicitly beyond 4,096).
	DefaultMaxCachedUsers int = 16384
	// maxPatchItems is the upper bound on item count for incremental Copy-on-Write shard patching.
	maxPatchItems int = 32
)

// IndexConfig configures memory and user-cache budgets for the sharded CQRS Index.
type IndexConfig struct {
	MaxMemoryBytes int64
	MaxCachedUsers int
}

// IndexStats reports live operational metrics for the sharded CQRS Index.
type IndexStats struct {
	LoadedShards   int
	DegradedShards int
	TotalItems     int
	MemoryBytes    int64
	MaxMemoryBytes int64
	CachedUsers    int
	PatchCount     int64
	RebuildCount   int64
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

// libraryShard is an immutable copy-on-write CQRS snapshot for a single library.
// Updating a library swaps only that library's atomic.Pointer[libraryShard].
type libraryShard struct {
	generation     uint64
	library        LibraryView
	degraded       bool
	estimatedBytes int64

	items          []ItemSummary
	normTitles     []string
	normOrigTitles []string
	byID           map[int64]int32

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

// Index is a per-library sharded Copy-on-Write CQRS index with an explicit RAM
// budget, Euler-Tour subtree progress counters, EN+CJK N-gram search, and an
// active-user LRU playstate cache with lazy singleflight hydration.
type Index struct {
	cfg IndexConfig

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

// ReplaceLibrary builds an immutable shard for data.Library.ID and atomically swaps
// it in. If adding/replacing the shard would exceed MaxMemoryBytes, the library is
// marked degraded (releasing its previous RAM if any) so queries seamlessly fall
// back to the Repository instead of OOMing. It returns degraded=true in that case.
func (idx *Index) ReplaceLibrary(data LibraryShardData) (degraded bool) {
	if data.Library.ItemCount == 0 && len(data.Items) > 0 {
		data.Library.ItemCount = len(data.Items)
	}

	idx.shardsMu.Lock()
	idx.nextGen++
	gen := idx.nextGen
	idx.shardsMu.Unlock()

	// Fast pre-check before building index structures if raw item payload alone exceeds budget.
	if quickEstimateItemsBytes(data.Items) > idx.cfg.MaxMemoryBytes {
		return idx.storeDegradedShard(data.Library, gen)
	}

	candidate := buildLibraryShard(data, gen)

	idx.shardsMu.Lock()
	defer idx.shardsMu.Unlock()

	ptr := idx.shards[data.Library.ID]
	if ptr == nil {
		ptr = &atomic.Pointer[libraryShard]{}
		idx.shards[data.Library.ID] = ptr
	}
	var oldBytes int64
	if old := ptr.Load(); old != nil {
		oldBytes = old.estimatedBytes
	}

	projected := idx.totalMemoryBytes - oldBytes + candidate.estimatedBytes
	if candidate.estimatedBytes > idx.cfg.MaxMemoryBytes || projected > idx.cfg.MaxMemoryBytes {
		ptr.Store(&libraryShard{
			generation:     gen,
			library:        data.Library,
			degraded:       true,
			estimatedBytes: 0,
		})
		idx.totalMemoryBytes -= oldBytes
		idx.rebuildCount.Add(1)
		return true
	}

	ptr.Store(candidate)
	idx.totalMemoryBytes = projected
	idx.rebuildCount.Add(1)
	return false
}

func (idx *Index) storeDegradedShard(lib LibraryView, gen uint64) bool {
	idx.shardsMu.Lock()
	defer idx.shardsMu.Unlock()

	ptr := idx.shards[lib.ID]
	if ptr == nil {
		ptr = &atomic.Pointer[libraryShard]{}
		idx.shards[lib.ID] = ptr
	}
	var oldBytes int64
	if old := ptr.Load(); old != nil {
		oldBytes = old.estimatedBytes
	}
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

// PatchItems applies a small incremental batch of item upserts (<= 32 items) to an
// already-loaded, non-degraded shard using Copy-on-Write structural sharing.
// Unchanged sorted slices, Euler-Tour intervals, adjacency maps, and unaffected
// N-gram posting lists are shared directly with the previous shard snapshot.
// Returns false when a full ReplaceLibrary rebuild is required (missing/degraded
// shard, batch > 32, hierarchical tree topology change, or memory budget exceeded).
func (idx *Index) PatchItems(libraryID int64, items []ItemSummary) (patched bool) {
	if len(items) == 0 || len(items) > maxPatchItems {
		return false
	}

	// Deduplicate incoming batch by ID (last write wins) and validate basic invariants.
	dedup := make([]ItemSummary, 0, len(items))
	dedupIdx := make(map[int64]int, len(items))
	for _, it := range items {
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
		if prevIdx, dup := dedupIdx[it.ID]; dup {
			dedup[prevIdx] = it
		} else {
			dedupIdx[it.ID] = len(dedup)
			dedup = append(dedup, it)
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		old := idx.getShard(libraryID)
		if old == nil || old.degraded {
			return false
		}

		next, ok := buildPatchedShard(old, dedup)
		if !ok {
			return false
		}

		idx.shardsMu.Lock()
		ptr := idx.shards[libraryID]
		if ptr == nil {
			idx.shardsMu.Unlock()
			return false
		}
		cur := ptr.Load()
		if cur != old {
			idx.shardsMu.Unlock()
			if cur == nil || cur.degraded {
				return false
			}
			continue
		}

		projected := idx.totalMemoryBytes - old.estimatedBytes + next.estimatedBytes
		if next.estimatedBytes > idx.cfg.MaxMemoryBytes || projected > idx.cfg.MaxMemoryBytes {
			idx.shardsMu.Unlock()
			return false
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
	)

	for i, it := range incoming {
		existingPos, exists := old.byID[it.ID]
		if !exists {
			// Guardrail: new hierarchical items or album-linked tracks require a full rebuild
			// so Euler-Tour intervals and adjacency maps remain exact.
			if isHierarchicalKind(it.Kind) || (it.Kind == KindTrack && it.ParentID != 0) {
				return nil, false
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
		// Guardrail: any tree-linkage change on hierarchical items or album-linked tracks
		// requires a full rebuild to preserve Euler-Tour and adjacency invariants.
		if isHierarchicalKind(prev.Kind) || isHierarchicalKind(it.Kind) ||
			(prev.Kind == KindTrack && prev.ParentID != 0) ||
			(it.Kind == KindTrack && it.ParentID != 0) {
			if prev.Kind != it.Kind ||
				prev.ParentID != it.ParentID ||
				prev.SeriesID != it.SeriesID ||
				prev.GroupNum != it.GroupNum ||
				prev.ItemNum != it.ItemNum {
				return nil, false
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
		if prev.SortTitle != it.SortTitle {
			ngramsChanged = true
			if strings.ToLower(prev.SortTitle) != strings.ToLower(it.SortTitle) {
				sortTitleChanged = true
			}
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

	// Copy the shard struct shallowly so all untouched slices/maps are shared by pointer.
	nextVal := *old
	next := &nextVal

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
		} else {
			prev := &old.items[op.pos]
			bytesDelta += quickEstimateItemBytes(&op.item) - quickEstimateItemBytes(prev)
			bytesDelta += int64(len(op.normTit)) - int64(len(old.normTitles[op.pos]))
			bytesDelta += int64(len(op.normOrig)) - int64(len(old.normOrigTitles[op.pos]))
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
					prev.SortTitle == op.item.SortTitle {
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

		if len(removals) > 0 || len(additions) > 0 {
			nextNgrams := make(map[string][]int32, len(old.ngrams)+len(additions))
			maps.Copy(nextNgrams, old.ngrams)

			affected := make(map[string]struct{}, len(removals)+len(additions))
			for g := range removals {
				affected[g] = struct{}{}
			}
			for g := range additions {
				affected[g] = struct{}{}
			}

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

	next.estimatedBytes = old.estimatedBytes + bytesDelta
	if next.estimatedBytes < 0 {
		next.estimatedBytes = 0
	}
	return next, true
}

func collectItemGrams(it *ItemSummary, normTitle, normOrig string, dst map[string]struct{}) {
	clear(dst)
	collectIndexGrams(normTitle, dst)
	if normOrig != "" {
		collectIndexGrams(normOrig, dst)
	}
	lowerSort := strings.ToLower(it.SortTitle)
	if lowerSort != "" && lowerSort != normTitle {
		collectIndexGrams(normalizeSearchText(it.SortTitle), dst)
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
// (exceeded the RAM budget and must fall back to Repository).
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

// buildLibraryShard constructs an immutable libraryShard with pre-sorted slices,
// Series -> Season -> Episode adjacency, Euler-Tour intervals, and EN+CJK N-gram index.
func buildLibraryShard(data LibraryShardData, gen uint64) *libraryShard {
	n := len(data.Items)
	items := make([]ItemSummary, n)
	normTitles := make([]string, n)
	normOrigTitles := make([]string, n)
	byID := make(map[int64]int32, n)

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
	}

	sh := &libraryShard{
		generation:       gen,
		library:          data.Library,
		degraded:         false,
		items:            items,
		normTitles:       normTitles,
		normOrigTitles:   normOrigTitles,
		byID:             byID,
		bySortTitle:      make([]int32, n),
		byAddedDesc:      make([]int32, n),
		byPremiereDesc:   make([]int32, n),
		byRatingDesc:     make([]int32, n),
		seasonsBySeries:  make(map[int64][]int32),
		episodesByParent: make(map[int64][]int32),
		episodesBySeries: make(map[int64][]int32),
		tracksByAlbum:    make(map[int64][]int32),
		eulerByID:        make(map[int64]eulerInterval),
		leafPosByID:      make(map[int64]int32),
		ngrams:           make(map[string][]int32),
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

	// Build Series -> Season -> Episode and Album -> Track adjacency.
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

	// Build compact EN + CJK bigram/trigram inverted index.
	seen := make(map[string]struct{}, 32)
	for i := 0; i < n; i++ {
		collectItemGrams(&items[i], normTitles[i], normOrigTitles[i], seen)
		idx32 := int32(i)
		for g := range seen {
			sh.ngrams[g] = append(sh.ngrams[g], idx32)
		}
	}

	sh.estimatedBytes = estimateShardBytes(sh)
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

func estimateShardBytes(sh *libraryShard) int64 {
	var total int64 = int64(unsafe.Sizeof(*sh))
	total += quickEstimateItemsBytes(sh.items)

	for _, s := range sh.normTitles {
		total += 16 + int64(len(s))
	}
	for _, s := range sh.normOrigTitles {
		total += 16 + int64(len(s))
	}

	// Four int32 pre-sorted slices + seriesIndices + leaf arrays.
	total += int64(len(sh.bySortTitle)+len(sh.byAddedDesc)+len(sh.byPremiereDesc)+len(sh.byRatingDesc)) * 4
	total += int64(len(sh.seriesIndices)) * 4
	total += int64(len(sh.leafItemIDs)) * 8
	total += int64(len(sh.leafItemIdx)) * 4

	// Map overhead estimates (entries + bucket overhead).
	total += int64(len(sh.byID)) * 32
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

func normalizeSearchText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// collectIndexGrams extracts EN + CJK bigrams/trigrams from normalized text for indexing.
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

		// Latin / numeric run.
		j := i
		for j < len(runes) && runes[j] != ' ' && !isCJKRune(runes[j]) {
			j++
		}
		run := runes[i:j]
		switch len(run) {
		case 1:
			dst[string(run)] = struct{}{}
		case 2:
			dst[string(run)] = struct{}{}
		default:
			// Leading bigram enables 2-character prefix queries.
			dst[string(run[:2])] = struct{}{}
			// All trigrams enable arbitrary substring and >=3-char prefix queries.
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
		score := scoreSearchMatch(sh.normTitles[pos], sh.normOrigTitles[pos], qNorm, qTokens)
		if score <= 0 {
			continue
		}
		out = append(out, searchCandidate{shard: sh, idx: pos, score: score})
	}
	return out
}

func scoreSearchMatch(normTitle, normOrig, qNorm string, qTokens []string) int {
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
	userID int64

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
	return &userEntry{
		userID:     userID,
		states:     states,
		resumeIDs:  resumeIDs,
		watchedIDs: watchedIDs,
		eulerCache: make(map[uint64]cachedEulerWatched),
	}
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
