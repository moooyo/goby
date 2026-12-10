package catalog

import (
	"container/list"
	"context"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
)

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
// Compact userEntry with Bitmap Euler Cache & Incremental Series Tip Cache
// -----------------------------------------------------------------------------

const (
	userFlagWatched  uint8 = 1 << 0
	userFlagFavorite uint8 = 1 << 1
)

// userItemMeta is a compact 24-byte per-item playstate record (zero GC pointers).
// Pure watched-only items (Watched && PlayCount == 1 && PositionMS == 0 &&
// !Favorite && LastPlayedUnix == 0) are stored solely in watchedIDs without a
// meta entry.
type userItemMeta struct {
	positionMS     int64
	lastPlayedUnix int64
	playCount      int32
	flags          uint8
}

type cachedShardBitset struct {
	watchedVer uint64
	bs         *chunkedBitset
}

type cachedWatchedSeries struct {
	watchedVer uint64
	seriesIDs  []int64
}

type userEntry struct {
	userID   int64
	estBytes atomic.Int64

	mu                 sync.RWMutex
	meta               map[int64]userItemMeta
	resumeIDs          map[int64]struct{} // itemIDs with PositionMS > 0 && !Watched
	watchedIDs         map[int64]struct{} // itemIDs with Watched == true
	watchedVer         uint64
	shardBitsets       map[uint64]cachedShardBitset
	watchedSeriesCache map[uint64]cachedWatchedSeries
}

func isPureWatchedOnly(st UserItemSummary) bool {
	return st.Watched && st.PositionMS == 0 && !st.Favorite && st.PlayCount == 1 && st.LastPlayedUnix == 0
}

func newUserEntry(userID int64, states map[int64]UserItemSummary) *userEntry {
	u := &userEntry{
		userID:             userID,
		meta:               make(map[int64]userItemMeta, len(states)),
		resumeIDs:          make(map[int64]struct{}),
		watchedIDs:         make(map[int64]struct{}),
		shardBitsets:       make(map[uint64]cachedShardBitset),
		watchedSeriesCache: make(map[uint64]cachedWatchedSeries),
	}
	for itemID, st := range states {
		u.setStateLocked(itemID, st)
	}
	u.recomputeEstBytesLocked()
	return u
}

func (u *userEntry) recomputeEstBytesLocked() {
	total := int64(unsafe.Sizeof(*u)) + 128
	total += int64(len(u.meta)) * (int64(unsafe.Sizeof(userItemMeta{})) + 24)
	total += int64(len(u.resumeIDs)) * 20
	total += int64(len(u.watchedIDs)) * 20
	for _, c := range u.shardBitsets {
		total += 48 + c.bs.MemoryBytes()
	}
	for _, c := range u.watchedSeriesCache {
		total += 48 + int64(len(c.seriesIDs))*8
	}
	u.estBytes.Store(total)
}

func (u *userEntry) setStateLocked(itemID int64, st UserItemSummary) {
	if isPureWatchedOnly(st) {
		delete(u.meta, itemID)
		u.watchedIDs[itemID] = struct{}{}
		delete(u.resumeIDs, itemID)
		return
	}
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
	if _, ok := u.watchedIDs[itemID]; ok {
		return UserItemSummary{
			Watched:   true,
			PlayCount: 1,
		}, true
	}
	return UserItemSummary{}, false
}

func (u *userEntry) isWatchedLocked(itemID int64) bool {
	_, ok := u.watchedIDs[itemID]
	return ok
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

func (u *userEntry) applyDelta(itemID int64, state UserItemSummary) {
	u.mu.Lock()
	prev, _ := u.getStateLocked(itemID)
	if prev.LastPlayedUnix > 0 && state.LastPlayedUnix > 0 && state.LastPlayedUnix < prev.LastPlayedUnix {
		u.mu.Unlock()
		return
	}
	u.setStateLocked(itemID, state)
	if prev.Watched != state.Watched {
		u.watchedVer++
	}
	u.recomputeEstBytesLocked()
	u.mu.Unlock()
}

func (u *userEntry) applyProgressDelta(itemID, positionMS, lastPlayedUnix int64) {
	pos := max(positionMS, 0)
	u.mu.Lock()
	st, _ := u.getStateLocked(itemID)
	if lastPlayedUnix == 0 || st.LastPlayedUnix == 0 || lastPlayedUnix >= st.LastPlayedUnix {
		st.PositionMS = pos
		if lastPlayedUnix > st.LastPlayedUnix {
			st.LastPlayedUnix = lastPlayedUnix
		}
		u.setStateLocked(itemID, st)
		u.recomputeEstBytesLocked()
	}
	u.mu.Unlock()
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

// watchedBitsetForShard returns an immutable chunkedBitset of watched Euler-Tour
// leaf positions in sh, cached per (shard.generation, user.watchedVer).
func (u *userEntry) watchedBitsetForShard(sh *libraryShard) *chunkedBitset {
	if u == nil || len(sh.leafItemIDs) == 0 {
		return nil
	}

	u.mu.RLock()
	if c, ok := u.shardBitsets[sh.generation]; ok && c.watchedVer == u.watchedVer {
		u.mu.RUnlock()
		return c.bs
	}
	u.mu.RUnlock()

	u.mu.Lock()
	defer u.mu.Unlock()

	if c, ok := u.shardBitsets[sh.generation]; ok && c.watchedVer == u.watchedVer {
		return c.bs
	}

	bs := &chunkedBitset{}
	if len(u.watchedIDs) <= len(sh.leafItemIDs) {
		for itemID := range u.watchedIDs {
			if pos, ok := sh.leafPosByID.Get(itemID); ok {
				bs.Set(pos)
			}
		}
	} else {
		for pos, itemID := range sh.leafItemIDs {
			if _, ok := u.watchedIDs[itemID]; ok {
				bs.Set(int32(pos))
			}
		}
	}

	if len(u.shardBitsets) >= 32 {
		clear(u.shardBitsets)
	}
	u.shardBitsets[sh.generation] = cachedShardBitset{
		watchedVer: u.watchedVer,
		bs:         bs,
	}
	u.recomputeEstBytesLocked()
	return bs
}

// watchedSeriesForShard returns the deduplicated slice of seriesIDs in sh that
// have at least one watched episode for this user, cached per (shard.generation, watchedVer).
func (u *userEntry) watchedSeriesForShard(sh *libraryShard) []int64 {
	if u == nil || len(sh.seriesIndices) == 0 {
		return nil
	}

	u.mu.RLock()
	if c, ok := u.watchedSeriesCache[sh.generation]; ok && c.watchedVer == u.watchedVer {
		u.mu.RUnlock()
		return c.seriesIDs
	}
	u.mu.RUnlock()

	u.mu.Lock()
	defer u.mu.Unlock()

	if c, ok := u.watchedSeriesCache[sh.generation]; ok && c.watchedVer == u.watchedVer {
		return c.seriesIDs
	}

	var seriesIDs []int64
	if len(u.watchedIDs) > 0 {
		seen := make(map[int64]struct{}, 16)
		if len(u.watchedIDs) <= len(sh.leafItemIdx) {
			for itemID := range u.watchedIDs {
				if pos, ok := sh.byID.Get(itemID); ok {
					it := &sh.items[pos]
					if it.kindCode == kindCodeEpisode && it.seriesID != 0 {
						if _, dup := seen[it.seriesID]; !dup {
							seen[it.seriesID] = struct{}{}
							seriesIDs = append(seriesIDs, it.seriesID)
						}
					}
				}
			}
		} else {
			for _, leafPos := range sh.leafItemIdx {
				it := &sh.items[leafPos]
				if it.kindCode != kindCodeEpisode || it.seriesID == 0 {
					continue
				}
				if _, ok := u.watchedIDs[it.id]; ok {
					if _, dup := seen[it.seriesID]; !dup {
						seen[it.seriesID] = struct{}{}
						seriesIDs = append(seriesIDs, it.seriesID)
					}
				}
			}
		}
	}

	if len(u.watchedSeriesCache) >= 32 {
		clear(u.watchedSeriesCache)
	}
	u.watchedSeriesCache[sh.generation] = cachedWatchedSeries{
		watchedVer: u.watchedVer,
		seriesIDs:  seriesIDs,
	}
	u.recomputeEstBytesLocked()
	return seriesIDs
}

// -----------------------------------------------------------------------------
// 16-Shard Active-User LRU Cache with Per-Shard Singleflight Hydration
// -----------------------------------------------------------------------------

const userCacheShardCount = 16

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

type userCacheShard struct {
	maxUsers int

	mu           sync.Mutex
	ll           *list.List
	entries      map[int64]*list.Element
	pending      map[int64]map[int64]pendingItemDelta
	pendingOrder []int64
	inflight     map[int64]*userLoadCall
}

func (s *userCacheShard) init(maxUsers int) {
	if maxUsers < 1 {
		maxUsers = 1
	}
	s.maxUsers = maxUsers
	s.ll = list.New()
	s.entries = make(map[int64]*list.Element)
	s.pending = make(map[int64]map[int64]pendingItemDelta)
	s.inflight = make(map[int64]*userLoadCall)
}

func (s *userCacheShard) getOrCreatePendingLocked(userID int64) map[int64]pendingItemDelta {
	m, ok := s.pending[userID]
	if !ok {
		for len(s.pending) >= s.maxUsers && len(s.pendingOrder) > 0 {
			oldest := s.pendingOrder[0]
			s.pendingOrder = s.pendingOrder[1:]
			delete(s.pending, oldest)
		}
		m = make(map[int64]pendingItemDelta, 4)
		s.pending[userID] = m
		s.pendingOrder = append(s.pendingOrder, userID)
	}
	return m
}

func (s *userCacheShard) applyDelta(userID, itemID int64, state UserItemSummary) {
	s.mu.Lock()
	if elem, ok := s.entries[userID]; ok {
		entry := elem.Value.(*userEntry)
		s.ll.MoveToFront(elem)
		s.mu.Unlock()
		entry.applyDelta(itemID, state)
		return
	}

	m := s.getOrCreatePendingLocked(userID)
	if cur, ok := m[itemID]; ok && cur.hasFull && cur.full.LastPlayedUnix > 0 && state.LastPlayedUnix > 0 && state.LastPlayedUnix < cur.full.LastPlayedUnix {
		s.mu.Unlock()
		return
	}
	m[itemID] = pendingItemDelta{
		hasFull: true,
		full:    state,
	}
	s.mu.Unlock()
}

func (s *userCacheShard) applyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	pos := max(positionMS, 0)
	s.mu.Lock()
	if elem, ok := s.entries[userID]; ok {
		entry := elem.Value.(*userEntry)
		s.ll.MoveToFront(elem)
		s.mu.Unlock()
		entry.applyProgressDelta(itemID, pos, lastPlayedUnix)
		return
	}

	m := s.getOrCreatePendingLocked(userID)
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
	s.mu.Unlock()
}

func (s *userCacheShard) getOrLoad(ctx context.Context, userID int64, loader func(context.Context, int64) (map[int64]UserItemSummary, error)) (*userEntry, error) {
	s.mu.Lock()
	if elem, ok := s.entries[userID]; ok {
		entry := elem.Value.(*userEntry)
		s.ll.MoveToFront(elem)
		s.mu.Unlock()
		return entry, nil
	}

	if call, ok := s.inflight[userID]; ok {
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.entry, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	call := &userLoadCall{done: make(chan struct{})}
	s.inflight[userID] = call
	s.mu.Unlock()

	var loaded map[int64]UserItemSummary
	var err error
	if loader != nil {
		loaded, err = loader(ctx, userID)
	}

	s.mu.Lock()
	delete(s.inflight, userID)
	if err != nil {
		call.err = err
		close(call.done)
		s.mu.Unlock()
		return nil, err
	}

	if loaded == nil {
		loaded = make(map[int64]UserItemSummary)
	}
	if deltas, ok := s.pending[userID]; ok {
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
		delete(s.pending, userID)
	}

	entry := newUserEntry(userID, loaded)
	if existing, ok := s.entries[userID]; ok {
		s.ll.MoveToFront(existing)
		entry = existing.Value.(*userEntry)
	} else {
		elem := s.ll.PushFront(entry)
		s.entries[userID] = elem
		for s.ll.Len() > s.maxUsers {
			tail := s.ll.Back()
			if tail == nil {
				break
			}
			evicted := tail.Value.(*userEntry)
			delete(s.entries, evicted.userID)
			s.ll.Remove(tail)
		}
	}

	call.entry = entry
	close(call.done)
	s.mu.Unlock()
	return entry, nil
}

type userStateCache struct {
	shards    [userCacheShardCount]userCacheShard
	shardMask uint64
}

func newUserStateCache(maxUsers int) *userStateCache {
	if maxUsers <= 0 {
		maxUsers = DefaultMaxCachedUsers
	}
	c := &userStateCache{}
	if maxUsers < userCacheShardCount {
		// Tiny test budgets (< 16 users) route through shard 0 to preserve exact global LRU cap.
		c.shardMask = 0
		c.shards[0].init(maxUsers)
		for i := 1; i < userCacheShardCount; i++ {
			c.shards[i].init(1)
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
		c.shards[i].init(capI)
	}
	return c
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

func (c *userStateCache) EstimatedBytes() int64 {
	var total int64
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		for _, elem := range sh.entries {
			entry := elem.Value.(*userEntry)
			total += entry.estBytes.Load() + 64
		}
		for _, m := range sh.pending {
			total += 64 + int64(len(m))*(int64(unsafe.Sizeof(pendingItemDelta{}))+32)
		}
		sh.mu.Unlock()
	}
	return total
}

func (c *userStateCache) ApplyDelta(userID, itemID int64, state UserItemSummary) {
	if userID == 0 {
		return
	}
	c.shardFor(userID).applyDelta(userID, itemID, state)
}

func (c *userStateCache) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	if userID == 0 {
		return
	}
	c.shardFor(userID).applyProgressDelta(userID, itemID, positionMS, lastPlayedUnix)
}

func (c *userStateCache) GetOrLoad(ctx context.Context, userID int64, loader func(context.Context, int64) (map[int64]UserItemSummary, error)) (*userEntry, error) {
	return c.shardFor(userID).getOrLoad(ctx, userID, loader)
}

func (c *userStateCache) Invalidate(userID int64) {
	if userID == 0 {
		return
	}
	sh := c.shardFor(userID)
	sh.mu.Lock()
	if elem, ok := sh.entries[userID]; ok {
		sh.ll.Remove(elem)
		delete(sh.entries, userID)
	}
	delete(sh.pending, userID)
	sh.mu.Unlock()
}

func (c *userStateCache) InvalidateAll() {
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		sh.ll.Init()
		clear(sh.entries)
		clear(sh.pending)
		sh.pendingOrder = sh.pendingOrder[:0]
		sh.mu.Unlock()
	}
}
