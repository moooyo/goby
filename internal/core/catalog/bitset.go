package catalog

import (
	"container/list"
	"context"
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const singleflightLoadTimeout = 30 * time.Second

// -----------------------------------------------------------------------------
// chunkedBitset: Roaring-style hybrid 4,096-bit chunked bitset
// -----------------------------------------------------------------------------

const (
	bitsetChunkBits  = 4096 // 64 * 64 bits = 512 bytes per dense chunk
	bitsetChunkShift = 12
	bitsetChunkMask  = bitsetChunkBits - 1
	bitsetPromoteAt  = 32 // promote sparse -> dense when len(sparse) > 32
	bitsetDemoteAt   = 16 // demote dense -> sparse when count <= 16
)

type bitsetChunk struct {
	sparse []uint16    // sorted ascending offsets in [0, 4096) when dense == nil
	dense  *[64]uint64 // non-nil when promoted to 512-byte dense bitmap
	count  uint16      // exact set-bit count in this chunk
}

// chunkedBitset is a compact Roaring-style bitset using 4,096-bit hybrid chunks
// (sorted uint16 sparse arrays for <= 32 bits, 512-byte [64]uint64 dense bitmaps
// with POPCNT range counting above 32 bits).
type chunkedBitset struct {
	chunks []bitsetChunk
	count  int32
}

func (b *chunkedBitset) Set(pos int32) {
	if pos < 0 {
		return
	}
	ci := int(pos >> bitsetChunkShift)
	off := uint16(pos & bitsetChunkMask)
	if ci >= len(b.chunks) {
		grow := make([]bitsetChunk, ci+1)
		copy(grow, b.chunks)
		b.chunks = grow
	}
	ch := &b.chunks[ci]
	if ch.dense != nil {
		w := off >> 6
		mask := uint64(1) << (off & 63)
		if ch.dense[w]&mask == 0 {
			ch.dense[w] |= mask
			ch.count++
			b.count++
		}
		return
	}

	idx, found := slices.BinarySearch(ch.sparse, off)
	if found {
		return
	}
	ch.sparse = slices.Insert(ch.sparse, idx, off)
	ch.count++
	b.count++
	if len(ch.sparse) > bitsetPromoteAt {
		d := new([64]uint64)
		for _, v := range ch.sparse {
			d[v>>6] |= uint64(1) << (v & 63)
		}
		ch.dense = d
		ch.sparse = nil
	}
}

func (b *chunkedBitset) Clear(pos int32) {
	if pos < 0 {
		return
	}
	ci := int(pos >> bitsetChunkShift)
	if ci >= len(b.chunks) {
		return
	}
	off := uint16(pos & bitsetChunkMask)
	ch := &b.chunks[ci]
	if ch.dense != nil {
		w := off >> 6
		mask := uint64(1) << (off & 63)
		if ch.dense[w]&mask == 0 {
			return
		}
		ch.dense[w] &^= mask
		ch.count--
		b.count--
		if ch.count <= bitsetDemoteAt {
			if ch.count == 0 {
				ch.dense = nil
			} else {
				sp := make([]uint16, 0, ch.count)
				for wi := 0; wi < 64; wi++ {
					word := ch.dense[wi]
					for word != 0 {
						tz := bits.TrailingZeros64(word)
						sp = append(sp, uint16(wi*64+tz))
						word &= word - 1
					}
				}
				ch.sparse = sp
				ch.dense = nil
			}
		}
		return
	}

	idx, found := slices.BinarySearch(ch.sparse, off)
	if !found {
		return
	}
	ch.sparse = slices.Delete(ch.sparse, idx, idx+1)
	ch.count--
	b.count--
	if len(ch.sparse) == 0 {
		ch.sparse = nil
	}
}

func (b *chunkedBitset) Has(pos int32) bool {
	if b == nil || pos < 0 {
		return false
	}
	ci := int(pos >> bitsetChunkShift)
	if ci >= len(b.chunks) {
		return false
	}
	off := uint16(pos & bitsetChunkMask)
	ch := &b.chunks[ci]
	if ch.dense != nil {
		return ch.dense[off>>6]&(uint64(1)<<(off&63)) != 0
	}
	_, found := slices.BinarySearch(ch.sparse, off)
	return found
}

func (b *chunkedBitset) Count() int32 {
	if b == nil {
		return 0
	}
	return b.count
}

// ForEach invokes fn for every set bit position in ascending order.
func (b *chunkedBitset) ForEach(fn func(pos int32)) {
	if b == nil || b.count == 0 {
		return
	}
	for ci := range b.chunks {
		ch := &b.chunks[ci]
		if ch.count == 0 {
			continue
		}
		base := int32(ci << bitsetChunkShift)
		if ch.dense != nil {
			for wi := 0; wi < 64; wi++ {
				word := ch.dense[wi]
				wordBase := base + int32(wi<<6)
				for word != 0 {
					tz := bits.TrailingZeros64(word)
					fn(wordBase + int32(tz))
					word &= word - 1
				}
			}
			continue
		}
		for _, off := range ch.sparse {
			fn(base + int32(off))
		}
	}
}

// CountRange counts set bits in the half-open interval [lo, hi) using hardware
// POPCNT over overlapping uint64 words for dense chunks and binary search for
// sparse chunks.
func (b *chunkedBitset) CountRange(lo, hi int32) int32 {
	if b == nil || hi <= lo || hi <= 0 || len(b.chunks) == 0 {
		return 0
	}
	if lo < 0 {
		lo = 0
	}
	firstChunk := int(lo >> bitsetChunkShift)
	lastChunk := int((hi - 1) >> bitsetChunkShift)
	if firstChunk >= len(b.chunks) {
		return 0
	}
	if lastChunk >= len(b.chunks) {
		lastChunk = len(b.chunks) - 1
	}

	var total int32
	for ci := firstChunk; ci <= lastChunk; ci++ {
		ch := &b.chunks[ci]
		if ch.count == 0 {
			continue
		}
		chunkBase := int32(ci << bitsetChunkShift)
		cLo := max(lo-chunkBase, 0)
		cHi := min(hi-chunkBase, bitsetChunkBits)
		if cLo == 0 && cHi == bitsetChunkBits {
			total += int32(ch.count)
			continue
		}
		if ch.dense != nil {
			total += countDenseRange(ch.dense, cLo, cHi)
			continue
		}
		iLo, _ := slices.BinarySearch(ch.sparse, uint16(cLo))
		iHi, _ := slices.BinarySearch(ch.sparse, uint16(cHi))
		total += int32(iHi - iLo)
	}
	return total
}

func countDenseRange(d *[64]uint64, lo, hi int32) int32 {
	wLo := lo >> 6
	bLo := uint(lo & 63)
	wHi := (hi - 1) >> 6
	bHi := uint((hi - 1) & 63)

	loMask := ^uint64(0) << bLo
	hiMask := ^uint64(0) >> (63 - bHi)
	if wLo == wHi {
		return int32(bits.OnesCount64(d[wLo] & loMask & hiMask))
	}
	sum := bits.OnesCount64(d[wLo] & loMask)
	for w := wLo + 1; w < wHi; w++ {
		sum += bits.OnesCount64(d[w])
	}
	sum += bits.OnesCount64(d[wHi] & hiMask)
	return int32(sum)
}

func (b *chunkedBitset) MemoryBytes() int64 {
	if b == nil {
		return 0
	}
	total := int64(unsafe.Sizeof(*b)) + int64(cap(b.chunks))*int64(unsafe.Sizeof(bitsetChunk{}))
	for i := range b.chunks {
		if b.chunks[i].dense != nil {
			total += 512
		} else {
			total += int64(cap(b.chunks[i].sparse)) * 2
		}
	}
	return total
}

// -----------------------------------------------------------------------------
// Compact userEntry with Per-Library Chunked Bitsets & Minimal Metadata Map
// -----------------------------------------------------------------------------

const (
	userFlagWatched  uint8 = 1 << 0
	userFlagFavorite uint8 = 1 << 1
)

// userItemMeta is a compact 24-byte per-item playstate record (zero GC pointers).
// It is stored ONLY for items with PositionMS > 0 || Favorite, keeping u.meta
// tiny (~tens of entries per user instead of thousands of watched items).
type userItemMeta struct {
	positionMS     int64
	lastPlayedUnix int64
	playCount      int32
	flags          uint8
}

// itemLocation describes an item's coordinates inside an active libraryShard for
// O(1) per-library bitset updates without cross-library invalidation.
type itemLocation struct {
	found     bool
	libraryID int64
	baseGen   uint64
	basePos   int32 // >= 0 when in sh.base; -1 when delta-only
	leafPos   int32 // >= 0 when in sh.base.leafPosByID; -1 otherwise
	seriesID  int64 // non-zero for episodes belonging to a series
}

// libUserBitset stores a user's watched items for a single loaded library in
// compact Roaring-style chunked bitsets aligned to that library's immutable baseShard.
type libUserBitset struct {
	baseGen      uint64
	watchedVer   uint64
	itemBits     chunkedBitset      // watched bits indexed by base item position [0, len(base.items))
	leafBits     chunkedBitset      // watched bits indexed by base Euler-Tour leaf position
	deltaWatched map[int64]struct{} // nil in common case; watched items added only in shardDeltaOverlay
}

type cachedWatchedSeries struct {
	shardGen      uint64
	libWatchedVer uint64
	seriesIDs     []int64
}

type userEntry struct {
	userID         int64
	estBytes       atomic.Int64
	lastAccessNano int64 // guarded by owning userCacheShard.mu

	mu                 sync.RWMutex
	cacheBytes         *atomic.Int64
	meta               map[int64]userItemMeta        // ONLY items with PositionMS > 0 || Favorite
	resumeIDs          map[int64]struct{}            // itemIDs with PositionMS > 0 && !Watched
	unmappedWatched    map[int64]struct{}            // watched itemIDs whose library shard is unloaded/degraded
	libBitsets         map[int64]*libUserBitset      // per-library watched chunked bitsets
	watchedSeriesCache map[int64]cachedWatchedSeries // per-library cached watched series IDs
	seriesLastPlayed   map[int64]int64               // seriesID -> max LastPlayedUnix across watched episodes
}

func needsMetaEntry(st UserItemSummary) bool {
	return st.PositionMS > 0 || st.Favorite
}

func newUserEntry(userID int64, states map[int64]UserItemSummary, activeShards ...*libraryShard) *userEntry {
	u := &userEntry{
		userID:             userID,
		meta:               make(map[int64]userItemMeta),
		resumeIDs:          make(map[int64]struct{}),
		libBitsets:         make(map[int64]*libUserBitset),
		watchedSeriesCache: make(map[int64]cachedWatchedSeries),
	}
	for itemID, st := range states {
		loc := locateItemInShards(activeShards, itemID)
		u.setStateWithLocLocked(itemID, st, loc)
	}
	u.recomputeEstBytesLocked()
	return u
}

func locateItemInShards(shards []*libraryShard, itemID int64) itemLocation {
	for _, sh := range shards {
		if sh == nil || sh.degraded {
			continue
		}
		if loc, ok := sh.locateItem(itemID); ok {
			return loc
		}
	}
	return itemLocation{basePos: -1, leafPos: -1}
}

func (u *userEntry) attachCacheBytes(cb *atomic.Int64) {
	u.mu.Lock()
	if u.cacheBytes == nil {
		u.cacheBytes = cb
		cb.Add(u.estBytes.Load() + 64)
	}
	u.mu.Unlock()
}

func (u *userEntry) detachCacheBytes() {
	u.mu.Lock()
	if u.cacheBytes != nil {
		u.cacheBytes.Add(-(u.estBytes.Load() + 64))
		u.cacheBytes = nil
	}
	u.mu.Unlock()
}

func (u *userEntry) recomputeEstBytesLocked() int64 {
	total := int64(unsafe.Sizeof(*u)) + 128
	total += int64(len(u.meta)) * (int64(unsafe.Sizeof(userItemMeta{})) + 24)
	total += int64(len(u.resumeIDs)) * 20
	total += int64(len(u.unmappedWatched)) * 20
	total += int64(len(u.seriesLastPlayed)) * 24
	for _, lb := range u.libBitsets {
		total += int64(unsafe.Sizeof(*lb)) + 32 + lb.itemBits.MemoryBytes() + lb.leafBits.MemoryBytes()
		total += int64(len(lb.deltaWatched)) * 20
	}
	for _, c := range u.watchedSeriesCache {
		total += 48 + int64(len(c.seriesIDs))*8
	}
	prev := u.estBytes.Swap(total)
	delta := total - prev
	if u.cacheBytes != nil && delta != 0 {
		u.cacheBytes.Add(delta)
	}
	return delta
}

func (u *userEntry) setStateWithLocLocked(itemID int64, st UserItemSummary, loc itemLocation) bool {
	// If loc points to a loaded shard whose baseGen no longer matches our cached bitset,
	// signal caller to re-locate against the current shard generation.
	if loc.found {
		if lb, ok := u.libBitsets[loc.libraryID]; ok && lb.baseGen != loc.baseGen {
			return false
		}
	}

	if needsMetaEntry(st) {
		var flags uint8
		if st.Watched {
			flags |= userFlagWatched
		}
		if st.Favorite {
			flags |= userFlagFavorite
		}
		u.meta[itemID] = userItemMeta{
			positionMS:     st.PositionMS,
			lastPlayedUnix: st.LastPlayedUnix,
			playCount:      st.PlayCount,
			flags:          flags,
		}
	} else {
		delete(u.meta, itemID)
	}

	if st.PositionMS > 0 && !st.Watched {
		u.resumeIDs[itemID] = struct{}{}
	} else {
		delete(u.resumeIDs, itemID)
	}

	if loc.found {
		if u.unmappedWatched != nil {
			delete(u.unmappedWatched, itemID)
		}
		lb := u.libBitsets[loc.libraryID]
		if lb == nil && st.Watched {
			lb = &libUserBitset{baseGen: loc.baseGen}
			u.libBitsets[loc.libraryID] = lb
		}
		if lb != nil {
			var wasWatched bool
			if loc.basePos >= 0 {
				wasWatched = lb.itemBits.Has(loc.basePos)
				if st.Watched {
					lb.itemBits.Set(loc.basePos)
					if loc.leafPos >= 0 {
						lb.leafBits.Set(loc.leafPos)
					}
				} else {
					lb.itemBits.Clear(loc.basePos)
					if loc.leafPos >= 0 {
						lb.leafBits.Clear(loc.leafPos)
					}
				}
			} else {
				if lb.deltaWatched != nil {
					_, wasWatched = lb.deltaWatched[itemID]
				}
				if st.Watched {
					if lb.deltaWatched == nil {
						lb.deltaWatched = make(map[int64]struct{}, 4)
					}
					lb.deltaWatched[itemID] = struct{}{}
				} else if lb.deltaWatched != nil {
					delete(lb.deltaWatched, itemID)
				}
			}
			if wasWatched != st.Watched {
				lb.watchedVer++
				delete(u.watchedSeriesCache, loc.libraryID)
			}
		}
		if loc.seriesID != 0 && st.Watched && st.LastPlayedUnix > 0 {
			if u.seriesLastPlayed == nil {
				u.seriesLastPlayed = make(map[int64]int64, 8)
			}
			if st.LastPlayedUnix > u.seriesLastPlayed[loc.seriesID] {
				u.seriesLastPlayed[loc.seriesID] = st.LastPlayedUnix
			}
		}
		return true
	}

	// Unloaded or degraded library: keep in unmappedWatched until shard is loaded.
	if st.Watched {
		if u.unmappedWatched == nil {
			u.unmappedWatched = make(map[int64]struct{}, 8)
		}
		u.unmappedWatched[itemID] = struct{}{}
	} else if u.unmappedWatched != nil {
		delete(u.unmappedWatched, itemID)
	}
	return true
}

func (u *userEntry) isWatchedWithLocLocked(itemID int64, loc itemLocation) bool {
	if loc.found {
		if lb, ok := u.libBitsets[loc.libraryID]; ok && lb.baseGen == loc.baseGen {
			if loc.basePos >= 0 {
				if lb.itemBits.Has(loc.basePos) {
					return true
				}
			} else if lb.deltaWatched != nil {
				if _, ok := lb.deltaWatched[itemID]; ok {
					return true
				}
			}
		}
	}
	if u.unmappedWatched != nil {
		if _, ok := u.unmappedWatched[itemID]; ok {
			return true
		}
	}
	return false
}

func (u *userEntry) isWatchedInShardLocked(sh *libraryShard, ref itemRef) bool {
	if u == nil || sh == nil {
		return false
	}
	itemID := sh.refID(ref)
	if lb, ok := u.libBitsets[sh.library.ID]; ok && lb.baseGen == sh.baseGen {
		if ref.basePos >= 0 {
			if lb.itemBits.Has(ref.basePos) {
				return true
			}
		} else {
			if basePos, inBase := sh.base.byID.Get(itemID); inBase {
				if lb.itemBits.Has(basePos) {
					return true
				}
			} else if lb.deltaWatched != nil {
				if _, ok := lb.deltaWatched[itemID]; ok {
					return true
				}
			}
		}
	}
	if u.unmappedWatched != nil {
		if _, ok := u.unmappedWatched[itemID]; ok {
			return true
		}
	}
	return false
}

func (u *userEntry) getStateWithLocLocked(itemID int64, loc itemLocation) (UserItemSummary, bool) {
	if m, ok := u.meta[itemID]; ok {
		watched := m.flags&userFlagWatched != 0 || u.isWatchedWithLocLocked(itemID, loc)
		return UserItemSummary{
			Watched:        watched,
			Favorite:       m.flags&userFlagFavorite != 0,
			PositionMS:     m.positionMS,
			PlayCount:      m.playCount,
			LastPlayedUnix: m.lastPlayedUnix,
		}, true
	}
	if u.isWatchedWithLocLocked(itemID, loc) {
		return UserItemSummary{
			Watched:   true,
			PlayCount: 1,
		}, true
	}
	return UserItemSummary{}, false
}

func (u *userEntry) getStateInShardLocked(sh *libraryShard, ref itemRef) (UserItemSummary, bool) {
	itemID := sh.refID(ref)
	if m, ok := u.meta[itemID]; ok {
		watched := m.flags&userFlagWatched != 0 || u.isWatchedInShardLocked(sh, ref)
		return UserItemSummary{
			Watched:        watched,
			Favorite:       m.flags&userFlagFavorite != 0,
			PositionMS:     m.positionMS,
			PlayCount:      m.playCount,
			LastPlayedUnix: m.lastPlayedUnix,
		}, true
	}
	if u.isWatchedInShardLocked(sh, ref) {
		return UserItemSummary{
			Watched:   true,
			PlayCount: 1,
		}, true
	}
	return UserItemSummary{}, false
}

func (u *userEntry) getStateInShard(sh *libraryShard, ref itemRef) (UserItemSummary, bool) {
	if u == nil {
		return UserItemSummary{}, false
	}
	u.mu.RLock()
	st, ok := u.getStateInShardLocked(sh, ref)
	u.mu.RUnlock()
	return st, ok
}

// getState returns playstate for an item when no active libraryShard is in hand
// (e.g., degraded fallback reads or standalone unit tests).
func (u *userEntry) getStateLocked(itemID int64) (UserItemSummary, bool) {
	if m, ok := u.meta[itemID]; ok {
		return UserItemSummary{
			Watched:        m.flags&userFlagWatched != 0,
			Favorite:       m.flags&userFlagFavorite != 0,
			PositionMS:     m.positionMS,
			PlayCount:      m.playCount,
			LastPlayedUnix: m.lastPlayedUnix,
		}, true
	}
	if u.unmappedWatched != nil {
		if _, ok := u.unmappedWatched[itemID]; ok {
			return UserItemSummary{
				Watched:   true,
				PlayCount: 1,
			}, true
		}
	}
	return UserItemSummary{}, false
}

func (u *userEntry) getState(itemID int64) (UserItemSummary, bool) {
	if u == nil {
		return UserItemSummary{}, false
	}
	u.mu.RLock()
	st, ok := u.getStateLocked(itemID)
	u.mu.RUnlock()
	return st, ok
}

// watchedCountLocked returns total watched items tracked across all per-library
// bitsets and unmappedWatched. Caller holds u.mu.RLock or Lock.
func (u *userEntry) watchedCountLocked() int {
	total := len(u.unmappedWatched)
	for _, lb := range u.libBitsets {
		total += int(lb.itemBits.Count()) + len(lb.deltaWatched)
	}
	return total
}

func (u *userEntry) applyDelta(itemID int64, state UserItemSummary, loc itemLocation) bool {
	u.mu.Lock()
	prev, _ := u.getStateWithLocLocked(itemID, loc)
	if prev.LastPlayedUnix > 0 && state.LastPlayedUnix > 0 && state.LastPlayedUnix < prev.LastPlayedUnix {
		u.mu.Unlock()
		return true
	}
	ok := u.setStateWithLocLocked(itemID, state, loc)
	if ok {
		u.recomputeEstBytesLocked()
	}
	u.mu.Unlock()
	return ok
}

func (u *userEntry) applyProgressDelta(itemID, positionMS, lastPlayedUnix int64, loc itemLocation) bool {
	pos := max(positionMS, 0)
	u.mu.Lock()
	st, _ := u.getStateWithLocLocked(itemID, loc)
	ok := true
	if lastPlayedUnix == 0 || st.LastPlayedUnix == 0 || lastPlayedUnix >= st.LastPlayedUnix {
		st.PositionMS = pos
		if lastPlayedUnix > st.LastPlayedUnix {
			st.LastPlayedUnix = lastPlayedUnix
		}
		ok = u.setStateWithLocLocked(itemID, st, loc)
		if ok {
			u.recomputeEstBytesLocked()
		}
	}
	u.mu.Unlock()
	return ok
}

// withReadLock invokes fn while holding u's read lock without cloning maps.
// Callers must not mutate internal fields, perform I/O, or re-enter locking methods.
func (u *userEntry) withReadLock(fn func(u *userEntry)) {
	if u == nil {
		return
	}
	u.mu.RLock()
	fn(u)
	u.mu.RUnlock()
}

// ensureLibBitsetLocked ensures u.libBitsets[sh.library.ID] exists for sh.baseGen
// and migrates any matching watched IDs out of u.unmappedWatched into the compact
// per-library chunked bitsets. Caller holds u.mu.Lock.
func (u *userEntry) ensureLibBitsetLocked(sh *libraryShard) (*libUserBitset, bool) {
	lb := u.libBitsets[sh.library.ID]
	changed := false
	if lb == nil || lb.baseGen != sh.baseGen {
		lb = &libUserBitset{baseGen: sh.baseGen}
		u.libBitsets[sh.library.ID] = lb
		changed = true
	}
	if len(u.unmappedWatched) > 0 {
		for itemID := range u.unmappedWatched {
			if loc, ok := sh.locateItem(itemID); ok {
				if loc.basePos >= 0 {
					lb.itemBits.Set(loc.basePos)
					if loc.leafPos >= 0 {
						lb.leafBits.Set(loc.leafPos)
					}
				} else {
					if lb.deltaWatched == nil {
						lb.deltaWatched = make(map[int64]struct{}, 4)
					}
					lb.deltaWatched[itemID] = struct{}{}
				}
				delete(u.unmappedWatched, itemID)
				lb.watchedVer++
				delete(u.watchedSeriesCache, sh.library.ID)
				changed = true
			}
		}
		if len(u.unmappedWatched) == 0 {
			u.unmappedWatched = nil
		}
	}
	if changed {
		u.recomputeEstBytesLocked()
	}
	return lb, changed
}

// countWatchedRangeForShard counts watched Euler-Tour leaf positions in [tin, tout)
// for sh safely under u.mu.RLock (upgrading to Lock only on initial bitset creation
// or unmapped-item migration).
func (u *userEntry) countWatchedRangeForShard(sh *libraryShard, tin, tout int32) int32 {
	if u == nil || sh == nil || sh.base == nil || len(sh.base.leafItemIDs) == 0 || tout <= tin {
		return 0
	}

	u.mu.RLock()
	if lb, ok := u.libBitsets[sh.library.ID]; ok && lb.baseGen == sh.baseGen && len(u.unmappedWatched) == 0 {
		cnt := lb.leafBits.CountRange(tin, tout)
		u.mu.RUnlock()
		return cnt
	}
	u.mu.RUnlock()

	u.mu.Lock()
	lb, _ := u.ensureLibBitsetLocked(sh)
	cnt := lb.leafBits.CountRange(tin, tout)
	u.mu.Unlock()
	return cnt
}

// watchedSeriesForShard returns the deduplicated slice of seriesIDs in sh that
// have at least one watched episode for this user, cached per libraryID and
// invalidated ONLY when that library's watchedVer or shard.generation changes.
func (u *userEntry) watchedSeriesForShard(sh *libraryShard) []int64 {
	if u == nil || sh == nil || sh.base == nil {
		return nil
	}
	if len(sh.base.seriesIndices) == 0 && (sh.delta == nil || !sh.delta.hierarchyDirty) {
		return nil
	}

	u.mu.RLock()
	if lb, ok := u.libBitsets[sh.library.ID]; ok && lb.baseGen == sh.baseGen && len(u.unmappedWatched) == 0 {
		if c, cok := u.watchedSeriesCache[sh.library.ID]; cok && c.shardGen == sh.generation && c.libWatchedVer == lb.watchedVer {
			u.mu.RUnlock()
			return c.seriesIDs
		}
	}
	u.mu.RUnlock()

	u.mu.Lock()
	defer u.mu.Unlock()

	lb, _ := u.ensureLibBitsetLocked(sh)
	if c, ok := u.watchedSeriesCache[sh.library.ID]; ok && c.shardGen == sh.generation && c.libWatchedVer == lb.watchedVer {
		return c.seriesIDs
	}

	var seriesIDs []int64
	seen := make(map[int64]struct{}, 16)
	addSeries := func(sid int64) {
		if sid == 0 {
			return
		}
		if _, dup := seen[sid]; !dup {
			seen[sid] = struct{}{}
			seriesIDs = append(seriesIDs, sid)
		}
	}

	// Visit only set bits in this library's Euler-Tour leaf bitset.
	lb.leafBits.ForEach(func(leafPos int32) {
		if int(leafPos) >= len(sh.base.leafItemIdx) {
			return
		}
		basePos := sh.base.leafItemIdx[leafPos]
		itemID := sh.base.items[basePos].id
		if sh.delta != nil {
			if _, deleted := sh.delta.deletedIDs[itemID]; deleted {
				return
			}
			if di, overridden := sh.delta.upserts[itemID]; overridden {
				if di.kindCode == kindCodeEpisode {
					addSeries(di.summary.SeriesID)
				}
				return
			}
		}
		it := &sh.base.items[basePos]
		if it.kindCode == kindCodeEpisode {
			addSeries(it.seriesID)
		}
	})

	// Also check watched delta-only items (at most maxDeltaOverlay items).
	if len(lb.deltaWatched) > 0 && sh.delta != nil {
		for itemID := range lb.deltaWatched {
			if di, ok := sh.delta.upserts[itemID]; ok && di.kindCode == kindCodeEpisode {
				addSeries(di.summary.SeriesID)
			}
		}
	}

	u.watchedSeriesCache[sh.library.ID] = cachedWatchedSeries{
		shardGen:      sh.generation,
		libWatchedVer: lb.watchedVer,
		seriesIDs:     seriesIDs,
	}
	u.recomputeEstBytesLocked()
	return seriesIDs
}

// remapLibraryShard remaps u.libBitsets[oldSh.library.ID] from oldSh's base
// positions to newSh's base positions when ReplaceLibrary or compactShard runs.
// If newSh is nil or degraded, watched IDs are preserved in u.unmappedWatched.
func (u *userEntry) remapLibraryShard(oldSh, newSh *libraryShard) {
	if oldSh == nil || oldSh.base == nil {
		return
	}
	libID := oldSh.library.ID

	u.mu.Lock()
	defer u.mu.Unlock()

	lb, ok := u.libBitsets[libID]
	if !ok {
		return
	}
	if newSh == nil || newSh.degraded || newSh.base == nil {
		// Preserve watched IDs in unmappedWatched for degraded fallback reads.
		if lb.itemBits.Count() > 0 || len(lb.deltaWatched) > 0 {
			if u.unmappedWatched == nil {
				u.unmappedWatched = make(map[int64]struct{}, int(lb.itemBits.Count())+len(lb.deltaWatched))
			}
			lb.itemBits.ForEach(func(oldPos int32) {
				if int(oldPos) < len(oldSh.base.items) {
					u.unmappedWatched[oldSh.base.items[oldPos].id] = struct{}{}
				}
			})
			for id := range lb.deltaWatched {
				u.unmappedWatched[id] = struct{}{}
			}
		}
		delete(u.libBitsets, libID)
		delete(u.watchedSeriesCache, libID)
		u.recomputeEstBytesLocked()
		return
	}

	if lb.baseGen == newSh.baseGen {
		return
	}

	nextLB := &libUserBitset{
		baseGen:    newSh.baseGen,
		watchedVer: lb.watchedVer + 1,
	}
	mapID := func(itemID int64) {
		if loc, exists := newSh.locateItem(itemID); exists {
			if loc.basePos >= 0 {
				nextLB.itemBits.Set(loc.basePos)
				if loc.leafPos >= 0 {
					nextLB.leafBits.Set(loc.leafPos)
				}
			} else {
				if nextLB.deltaWatched == nil {
					nextLB.deltaWatched = make(map[int64]struct{}, 4)
				}
				nextLB.deltaWatched[itemID] = struct{}{}
			}
		}
	}
	lb.itemBits.ForEach(func(oldPos int32) {
		if int(oldPos) < len(oldSh.base.items) {
			mapID(oldSh.base.items[oldPos].id)
		}
	})
	for id := range lb.deltaWatched {
		mapID(id)
	}

	u.libBitsets[libID] = nextLB
	delete(u.watchedSeriesCache, libID)
	u.recomputeEstBytesLocked()
}

func (u *userEntry) removeLibrary(libraryID int64) {
	u.mu.Lock()
	_, hadBS := u.libBitsets[libraryID]
	_, hadWS := u.watchedSeriesCache[libraryID]
	if hadBS || hadWS {
		delete(u.libBitsets, libraryID)
		delete(u.watchedSeriesCache, libraryID)
		u.recomputeEstBytesLocked()
	}
	u.mu.Unlock()
}

// -----------------------------------------------------------------------------
// 16-Shard Active-User LRU Cache with Per-Shard Singleflight Hydration
// -----------------------------------------------------------------------------

const userCacheShardCount = 16

type userLoadCall struct {
	done           chan struct{}
	startGen       uint64
	startGlobalGen uint64
	invalidated    bool
	entry          *userEntry
	err            error
}

type pendingItemDelta struct {
	hasFull        bool
	full           UserItemSummary
	hasProgress    bool
	positionMS     int64
	lastPlayedUnix int64
}

const pendingDeltaEntryBytes = int64(unsafe.Sizeof(pendingItemDelta{})) + 32

type pendingUserEntry struct {
	userID   int64
	deltas   map[int64]pendingItemDelta
	estBytes int64
	elem     *list.Element
}

type userCacheShard struct {
	maxUsers int
	cache    *userStateCache

	remapEpoch atomic.Uint64

	mu        sync.Mutex
	loadGen   uint64 // monotonic per-shard generation incremented on Invalidate / InvalidateAll
	globalGen uint64 // monotonic generation incremented on InvalidateAll
	ll        *list.List
	entries   map[int64]*list.Element
	pending   map[int64]*pendingUserEntry
	pendingLL *list.List // O(1) intrusive FIFO/LRU list; pruned cleanly on remove/invalidate
	inflight  map[int64]*userLoadCall
}

func (s *userCacheShard) init(maxUsers int, cache *userStateCache) {
	if maxUsers < 1 {
		maxUsers = 1
	}
	s.maxUsers = maxUsers
	s.cache = cache
	s.ll = list.New()
	s.entries = make(map[int64]*list.Element)
	s.pending = make(map[int64]*pendingUserEntry)
	s.pendingLL = list.New()
	s.inflight = make(map[int64]*userLoadCall)
}

func (s *userCacheShard) removePendingLocked(userID int64) *pendingUserEntry {
	pe, ok := s.pending[userID]
	if !ok {
		return nil
	}
	delete(s.pending, userID)
	s.pendingLL.Remove(pe.elem)
	if s.cache != nil && pe.estBytes > 0 {
		s.cache.estBytes.Add(-pe.estBytes)
	}
	return pe
}

func (s *userCacheShard) getOrCreatePendingLocked(userID int64) *pendingUserEntry {
	if pe, ok := s.pending[userID]; ok {
		s.pendingLL.MoveToBack(pe.elem)
		return pe
	}
	for len(s.pending) >= s.maxUsers && s.pendingLL.Len() > 0 {
		front := s.pendingLL.Front()
		old := front.Value.(*pendingUserEntry)
		delete(s.pending, old.userID)
		s.pendingLL.Remove(front)
		if s.cache != nil && old.estBytes > 0 {
			s.cache.estBytes.Add(-old.estBytes)
		}
	}
	pe := &pendingUserEntry{
		userID:   userID,
		deltas:   make(map[int64]pendingItemDelta, 4),
		estBytes: 64,
	}
	pe.elem = s.pendingLL.PushBack(pe)
	s.pending[userID] = pe
	if s.cache != nil {
		s.cache.estBytes.Add(pe.estBytes)
	}
	return pe
}

func (s *userCacheShard) updatePendingBytesLocked(pe *pendingUserEntry) {
	newEst := 64 + int64(len(pe.deltas))*pendingDeltaEntryBytes
	if diff := newEst - pe.estBytes; diff != 0 {
		pe.estBytes = newEst
		if s.cache != nil {
			s.cache.estBytes.Add(diff)
		}
	}
}

func (s *userCacheShard) applyDelta(userID, itemID int64, state UserItemSummary, loc itemLocation) bool {
	s.mu.Lock()
	if elem, ok := s.entries[userID]; ok {
		entry := elem.Value.(*userEntry)
		entry.lastAccessNano = s.cache.currentTimeNano()
		s.ll.MoveToFront(elem)
		s.mu.Unlock()
		return entry.applyDelta(itemID, state, loc)
	}

	pe := s.getOrCreatePendingLocked(userID)
	if cur, ok := pe.deltas[itemID]; ok && cur.hasFull && cur.full.LastPlayedUnix > 0 && state.LastPlayedUnix > 0 && state.LastPlayedUnix < cur.full.LastPlayedUnix {
		s.mu.Unlock()
		return true
	}
	pe.deltas[itemID] = pendingItemDelta{
		hasFull: true,
		full:    state,
	}
	s.updatePendingBytesLocked(pe)
	s.mu.Unlock()
	return true
}

func (s *userCacheShard) applyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64, loc itemLocation) bool {
	pos := max(positionMS, 0)
	s.mu.Lock()
	if elem, ok := s.entries[userID]; ok {
		entry := elem.Value.(*userEntry)
		entry.lastAccessNano = s.cache.currentTimeNano()
		s.ll.MoveToFront(elem)
		s.mu.Unlock()
		return entry.applyProgressDelta(itemID, pos, lastPlayedUnix, loc)
	}

	pe := s.getOrCreatePendingLocked(userID)
	d := pe.deltas[itemID]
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
	pe.deltas[itemID] = d
	s.updatePendingBytesLocked(pe)
	s.mu.Unlock()
	return true
}

func (s *userCacheShard) getOrLoad(
	ctx context.Context,
	userID int64,
	loader func(context.Context, int64) (map[int64]UserItemSummary, error),
	activeShardsFn func() []*libraryShard,
) (*userEntry, error) {
	const maxInvalidationRetries = 4

	for attempt := 0; attempt <= maxInvalidationRetries; attempt++ {
		s.mu.Lock()
		if elem, ok := s.entries[userID]; ok {
			entry := elem.Value.(*userEntry)
			entry.lastAccessNano = s.cache.currentTimeNano()
			s.ll.MoveToFront(elem)
			s.mu.Unlock()
			return entry, nil
		}

		call, joining := s.inflight[userID]
		if !joining {
			if err := ctx.Err(); err != nil {
				s.mu.Unlock()
				return nil, err
			}
			call = &userLoadCall{
				done:           make(chan struct{}),
				startGen:       s.loadGen,
				startGlobalGen: s.globalGen,
			}
			s.inflight[userID] = call
			s.mu.Unlock()

			// Execute loader with context.WithoutCancel(ctx) bounded by a 30s timeout so
			// Caller 1 canceling its request never fails coalesced waiters.
			loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
			go func(c *userLoadCall) {
				defer cancel()
				s.runLoad(loadCtx, userID, c, loader, activeShardsFn)
			}(call)
		} else {
			s.mu.Unlock()
		}

		select {
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			if call.invalidated {
				if attempt < maxInvalidationRetries {
					continue
				}
				// Bounded fallback under continuous invalidation storms: return uncached snapshot.
				return call.entry, nil
			}
			return call.entry, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, ctx.Err()
}

func (s *userCacheShard) runLoad(
	loadCtx context.Context,
	userID int64,
	call *userLoadCall,
	loader func(context.Context, int64) (map[int64]UserItemSummary, error),
	activeShardsFn func() []*libraryShard,
) {
	var loaded map[int64]UserItemSummary
	var err error
	if loader != nil {
		loaded, err = loader(loadCtx, userID)
	}

	if err != nil {
		s.mu.Lock()
		if s.inflight[userID] == call {
			delete(s.inflight, userID)
		}
		call.err = err
		close(call.done)
		s.mu.Unlock()
		return
	}

	if loaded == nil {
		loaded = make(map[int64]UserItemSummary)
	}

	// Capture active shards with a remapEpoch seqlock check so no RemapLibraryShard
	// can slip between snapshotting activeShards and publishing entry into s.entries.
	var activeShards []*libraryShard
	for {
		epoch0 := s.remapEpoch.Load()
		if activeShardsFn != nil {
			activeShards = activeShardsFn()
		}
		s.mu.Lock()
		if s.remapEpoch.Load() == epoch0 {
			break
		}
		s.mu.Unlock()
	}

	if s.inflight[userID] == call {
		delete(s.inflight, userID)
	}

	// If Invalidate(userID) or InvalidateAll() arrived while loader was executing,
	// NEVER commit the stale pre-invalidation snapshot into s.entries and NEVER
	// consume post-invalidation pending deltas!
	if call.invalidated || s.globalGen != call.startGlobalGen {
		call.invalidated = true
		call.entry = newUserEntry(userID, loaded, activeShards...)
		close(call.done)
		s.mu.Unlock()
		return
	}

	if pe := s.removePendingLocked(userID); pe != nil {
		for itemID, d := range pe.deltas {
			if d.hasFull {
				prev := loaded[itemID]
				if prev.LastPlayedUnix == 0 || d.full.LastPlayedUnix == 0 || d.full.LastPlayedUnix >= prev.LastPlayedUnix {
					loaded[itemID] = d.full
				}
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
	}

	entry := newUserEntry(userID, loaded, activeShards...)
	entry.lastAccessNano = s.cache.currentTimeNano()

	if existing, ok := s.entries[userID]; ok {
		s.ll.MoveToFront(existing)
		entry = existing.Value.(*userEntry)
		entry.lastAccessNano = s.cache.currentTimeNano()
	} else {
		elem := s.ll.PushFront(entry)
		s.entries[userID] = elem
		if s.cache != nil {
			entry.attachCacheBytes(&s.cache.estBytes)
		}
		for s.ll.Len() > s.maxUsers {
			tail := s.ll.Back()
			if tail == nil {
				break
			}
			evicted := tail.Value.(*userEntry)
			delete(s.entries, evicted.userID)
			s.ll.Remove(tail)
			evicted.detachCacheBytes()
		}
	}

	call.entry = entry
	close(call.done)
	s.mu.Unlock()
}

type userStateCache struct {
	shards    [userCacheShardCount]userCacheShard
	shardMask uint64
	estBytes  atomic.Int64
	nowNano   func() int64
}

func newUserStateCache(maxUsers int) *userStateCache {
	if maxUsers <= 0 {
		maxUsers = DefaultMaxCachedUsers
	}
	c := &userStateCache{}
	if maxUsers < userCacheShardCount {
		// Tiny test budgets (< 16 users) route through shard 0 to preserve exact global LRU cap.
		c.shardMask = 0
		c.shards[0].init(maxUsers, c)
		for i := 1; i < userCacheShardCount; i++ {
			c.shards[i].init(1, c)
		}
		return c
	}
	c.shardMask = userCacheShardCount - 1
	base := maxUsers / userCacheShardCount
	rem := maxUsers % userCacheShardCount
	for i := 0; i < userCacheShardCount; i++ {
		capI := base
		if i < rem {
			capI++
		}
		c.shards[i].init(capI, c)
	}
	return c
}

func (c *userStateCache) currentTimeNano() int64 {
	if c != nil && c.nowNano != nil {
		return c.nowNano()
	}
	return time.Now().UnixNano()
}

func (c *userStateCache) shardFor(userID int64) *userCacheShard {
	return &c.shards[uint64(userID)&c.shardMask]
}

func (c *userStateCache) Len() int {
	total := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		total += len(sh.entries)
		sh.mu.Unlock()
	}
	return total
}

// EstimatedBytes returns the exact live estimated RAM footprint of all cached
// user entries and pending deltas in O(1).
func (c *userStateCache) EstimatedBytes() int64 {
	if c == nil {
		return 0
	}
	v := c.estBytes.Load()
	if v < 0 {
		return 0
	}
	return v
}

func (c *userStateCache) ApplyDelta(userID, itemID int64, state UserItemSummary, loc ...itemLocation) bool {
	if userID == 0 {
		return true
	}
	var l itemLocation
	if len(loc) > 0 {
		l = loc[0]
	} else {
		l = itemLocation{basePos: -1, leafPos: -1}
	}
	return c.shardFor(userID).applyDelta(userID, itemID, state, l)
}

func (c *userStateCache) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64, loc ...itemLocation) bool {
	if userID == 0 {
		return true
	}
	var l itemLocation
	if len(loc) > 0 {
		l = loc[0]
	} else {
		l = itemLocation{basePos: -1, leafPos: -1}
	}
	return c.shardFor(userID).applyProgressDelta(userID, itemID, positionMS, lastPlayedUnix, l)
}

func (c *userStateCache) GetOrLoad(
	ctx context.Context,
	userID int64,
	loader func(context.Context, int64) (map[int64]UserItemSummary, error),
	activeShardsFn ...func() []*libraryShard,
) (*userEntry, error) {
	var fn func() []*libraryShard
	if len(activeShardsFn) > 0 {
		fn = activeShardsFn[0]
	}
	return c.shardFor(userID).getOrLoad(ctx, userID, loader, fn)
}

// EvictToBytes evicts the globally coldest (least-recently-used) cached users
// across all 16 shards until EstimatedBytes() <= targetBytes (or the cache is empty).
// Returns total bytes reclaimed.
func (c *userStateCache) EvictToBytes(targetBytes int64) int64 {
	return c.evictToBytesInternal(targetBytes, 0)
}

// EvictToBytesExcluding evicts coldest cached users while attempting to retain
// protectUserID; if targetBytes still cannot be met, protectUserID is also evicted
// so the unified memory budget invariant is never violated.
func (c *userStateCache) EvictToBytesExcluding(targetBytes int64, protectUserID int64) int64 {
	freed := c.evictToBytesInternal(targetBytes, protectUserID)
	if protectUserID != 0 && c.EstimatedBytes() > targetBytes {
		freed += c.evictToBytesInternal(targetBytes, 0)
	}
	return freed
}

func (c *userStateCache) evictToBytesInternal(targetBytes int64, protectUserID int64) int64 {
	if c == nil {
		return 0
	}
	if targetBytes < 0 {
		targetBytes = 0
	}
	startBytes := c.EstimatedBytes()
	if startBytes <= targetBytes {
		return 0
	}

	// Fast path: flush everything when targetBytes == 0 and no user is protected.
	if targetBytes == 0 && protectUserID == 0 {
		for i := range c.shards {
			sh := &c.shards[i]
			sh.mu.Lock()
			for _, elem := range sh.entries {
				elem.Value.(*userEntry).detachCacheBytes()
			}
			sh.ll.Init()
			clear(sh.entries)
			for _, pe := range sh.pending {
				if pe.estBytes > 0 {
					c.estBytes.Add(-pe.estBytes)
				}
			}
			clear(sh.pending)
			sh.pendingLL.Init()
			sh.mu.Unlock()
		}
		after := c.EstimatedBytes()
		if startBytes > after {
			return startBytes - after
		}
		return 0
	}

	// Phase 1: Evict coldest resident userEntry records across all shards.
	for c.EstimatedBytes() > targetBytes {
		coldIdx := -1
		var minAccess int64 = math.MaxInt64
		var secondMin int64 = math.MaxInt64

		for i := range c.shards {
			sh := &c.shards[i]
			sh.mu.Lock()
			cand := sh.ll.Back()
			if cand != nil && protectUserID != 0 && cand.Value.(*userEntry).userID == protectUserID {
				cand = cand.Prev()
			}
			if cand != nil {
				ts := cand.Value.(*userEntry).lastAccessNano
				if ts < minAccess {
					secondMin = minAccess
					minAccess = ts
					coldIdx = i
				} else if ts < secondMin {
					secondMin = ts
				}
			}
			sh.mu.Unlock()
		}
		if coldIdx < 0 {
			break
		}

		sh := &c.shards[coldIdx]
		sh.mu.Lock()
		evictedAny := false
		for c.EstimatedBytes() > targetBytes {
			cand := sh.ll.Back()
			if cand != nil && protectUserID != 0 && cand.Value.(*userEntry).userID == protectUserID {
				cand = cand.Prev()
			}
			if cand == nil {
				break
			}
			ent := cand.Value.(*userEntry)
			if evictedAny && ent.lastAccessNano > secondMin {
				break
			}
			delete(sh.entries, ent.userID)
			sh.ll.Remove(cand)
			ent.detachCacheBytes()
			evictedAny = true
		}
		sh.mu.Unlock()
		if !evictedAny {
			break
		}
	}

	// Phase 2: If still over targetBytes due to pending deltas, evict oldest pending entries.
	if c.EstimatedBytes() > targetBytes && protectUserID == 0 {
		for c.EstimatedBytes() > targetBytes {
			evictedAny := false
			for i := range c.shards {
				if c.EstimatedBytes() <= targetBytes {
					break
				}
				sh := &c.shards[i]
				sh.mu.Lock()
				for c.EstimatedBytes() > targetBytes && sh.pendingLL.Len() > 0 {
					front := sh.pendingLL.Front()
					old := front.Value.(*pendingUserEntry)
					delete(sh.pending, old.userID)
					sh.pendingLL.Remove(front)
					if old.estBytes > 0 {
						c.estBytes.Add(-old.estBytes)
					}
					evictedAny = true
				}
				sh.mu.Unlock()
			}
			if !evictedAny {
				break
			}
		}
	}

	after := c.EstimatedBytes()
	if startBytes > after {
		return startBytes - after
	}
	return 0
}

// RemapLibraryShard remaps per-library watched bitsets across all cached users
// when a library's baseShard is replaced or compacted.
func (c *userStateCache) RemapLibraryShard(oldSh, newSh *libraryShard) {
	if c == nil || oldSh == nil || oldSh.degraded {
		return
	}
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		sh.remapEpoch.Add(1)
		for _, elem := range sh.entries {
			elem.Value.(*userEntry).remapLibraryShard(oldSh, newSh)
		}
		sh.mu.Unlock()
	}
}

// RemoveLibrary drops per-library bitsets and watchedSeries caches for a removed library.
func (c *userStateCache) RemoveLibrary(libraryID int64) {
	if c == nil || libraryID == 0 {
		return
	}
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		sh.remapEpoch.Add(1)
		for _, elem := range sh.entries {
			elem.Value.(*userEntry).removeLibrary(libraryID)
		}
		sh.mu.Unlock()
	}
}

func (c *userStateCache) Invalidate(userID int64) {
	if userID == 0 {
		return
	}
	sh := c.shardFor(userID)
	sh.mu.Lock()
	sh.loadGen++
	if elem, ok := sh.entries[userID]; ok {
		ent := elem.Value.(*userEntry)
		sh.ll.Remove(elem)
		delete(sh.entries, userID)
		ent.detachCacheBytes()
	}
	sh.removePendingLocked(userID)
	if call, ok := sh.inflight[userID]; ok {
		call.invalidated = true
		delete(sh.inflight, userID)
	}
	sh.mu.Unlock()
}

func (c *userStateCache) InvalidateAll() {
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		sh.loadGen++
		sh.globalGen++
		for _, elem := range sh.entries {
			elem.Value.(*userEntry).detachCacheBytes()
		}
		sh.ll.Init()
		clear(sh.entries)
		for _, pe := range sh.pending {
			if pe.estBytes > 0 {
				c.estBytes.Add(-pe.estBytes)
			}
		}
		clear(sh.pending)
		sh.pendingLL.Init()
		for uid, call := range sh.inflight {
			call.invalidated = true
			delete(sh.inflight, uid)
		}
		sh.mu.Unlock()
	}
}
