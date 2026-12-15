package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	// DefaultBlockCacheBlockSize is the default max aligned read-ahead extent size (2 MiB).
	DefaultBlockCacheBlockSize int64 = 2 << 20
	// MaxBlockCacheBlockSize caps configurable max aligned read-ahead extent sizes at 8 MiB.
	MaxBlockCacheBlockSize int64 = 8 << 20
	// DefaultBlockCacheMaxBytes is the default total unified SLRU memory budget (128 MiB).
	DefaultBlockCacheMaxBytes int64 = 128 << 20
	// DefaultBlockCacheMaxInFlightBytes bounds total concurrent in-flight origin read
	// bytes across active foreground and background loads (32 MiB).
	DefaultBlockCacheMaxInFlightBytes int64 = 32 << 20
	// DefaultBlockCacheMaxForegroundRequests bounds concurrent foreground origin
	// storage requests issued by BlockReadAheadCache.
	DefaultBlockCacheMaxForegroundRequests = 16

	blockCacheShards              = 64
	blockSeqShards                = 16
	maxSeqFilesPerShard           = 16
	defaultBlockCachePageSize     int64 = 64 << 10 // 64 KiB unified cache page granularity
	defaultBlockLoadTimeout             = 30 * time.Second
	defaultBlockPrefetchWorkers         = 4
	maxPrefetchBlocksPerCall            = 4
	maxForegroundLoadsForPrefetch       = 2 * defaultBlockPrefetchWorkers
	maxCancelBufPoolEntries             = 16
	maxConsecutiveEmptyReads            = 100
	maxSeqCursorsPerFile                = 4
)

var errBlockReaderClosed = errors.New("mediaplane: reader closed")

type blockFileKey struct {
	assetID  int64
	mediaRev int32
	relPath  string // populated only when assetID == 0 to avoid test collisions
}

type blockCacheKey struct {
	assetID    int64
	mediaRev   int32
	relPath    string // populated only when assetID == 0 to avoid test collisions
	blockIndex int64  // aligned page index (byteOffset / pageSize)
}

func (k blockCacheKey) fileKey() blockFileKey {
	return blockFileKey{
		assetID:  k.assetID,
		mediaRev: k.mediaRev,
		relPath:  k.relPath,
	}
}

func blockShardIndex(k blockCacheKey) uint32 {
	h := uint64(k.assetID)*0x9e3779b97f4a7c15 ^
		uint64(uint32(k.mediaRev))*0xbf58476d1ce4e5b9 ^
		uint64(k.blockIndex)*0x94d049bb133111eb
	if k.relPath != "" {
		for i := 0; i < len(k.relPath); i++ {
			h = (h ^ uint64(k.relPath[i])) * 0x100000001b3
		}
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	return uint32(h) & (blockCacheShards - 1)
}

func fileSeqShardIndex(k blockFileKey) uint32 {
	h := uint64(k.assetID)*0x9e3779b97f4a7c15 ^
		uint64(uint32(k.mediaRev))*0xbf58476d1ce4e5b9
	if k.relPath != "" {
		for i := 0; i < len(k.relPath); i++ {
			h = (h ^ uint64(k.relPath[i])) * 0x100000001b3
		}
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	return uint32(h) & (blockSeqShards - 1)
}

// A reader retains only this indirection between calls. Clearing it on
// eviction prevents thousands of slow readers from pinning one page each.
type blockHint struct {
	current atomic.Pointer[blockCacheEntry]
}

type blockCacheEntry struct {
	hint      *blockHint
	key       blockCacheKey
	data      []byte
	shardIdx  uint32
	prev      *blockCacheEntry // protected by shard.mu
	next      *blockCacheEntry // protected by shard.mu
	touchSeq  uint64           // protected by shard.mu
	protected bool             // protected by shard.mu
	consumed  bool             // protected by shard.mu; true after first real read
}

// BlockCacheOptions configures BlockReadAheadCache sizing and in-flight limits.
type BlockCacheOptions struct {
	BlockSize             int64 // max aligned read-ahead extent size (default 2 MiB, max 8 MiB)
	MaxBytes              int64 // total unified SLRU byte budget (default 128 MiB)
	MaxInFlightBytes      int64 // max concurrent in-flight origin read bytes (default 32 MiB)
	MaxForegroundRequests int   // max concurrent foreground origin storage requests (default 16)
}

// BlockCacheStats reports cumulative and point-in-time BlockReadAheadCache telemetry.
type BlockCacheStats struct {
	Hits               uint64
	Misses             uint64
	Evictions          uint64
	Prefetches         uint64
	CoalescedReads     uint64
	UsedBytes          int64
	ProtectedBytes     int64
	ProbationBytes     int64
	InFlightBytes      int64
	ForegroundInFlight int
	ForegroundWaiters  int
	Entries            int
}

type extentFlightMetrics struct {
	coalesced atomic.Int64
}

// Coalesced returns the total number of callers that joined an already
// in-flight extent covering their requested page.
func (m *extentFlightMetrics) Coalesced() int64 {
	if m == nil {
		return 0
	}
	return m.coalesced.Load()
}

type extentLoadFunc func(loadCtx context.Context, startOff, byteLen, pageCount int64) ([][]byte, error)

type extentFlight struct {
	file       blockFileKey
	startPage  int64
	pageCount  int64 // finalized before goroutine launch / waitForFlight
	byteLen    int64
	isPrefetch bool

	done   chan struct{}
	cancel context.CancelFunc

	// mu is strictly ordered AFTER shard.mu: never acquire a shard lock while holding f.mu.
	mu          sync.Mutex
	waiters     int
	consumedEnd int64
	abandoned   bool

	budgetHeld int64
	fgSlotHeld bool

	entries []*blockCacheEntry
	err     error
}

type seqCursor struct {
	endPage int64
	streak  int
	stamp   uint64
}

type fileSeqState struct {
	file    blockFileKey
	cursors [maxSeqCursorsPerFile]seqCursor
}

type blockSeqShard struct {
	mu    sync.Mutex
	files []*fileSeqState // MRU-ordered slice, capped at maxSeqFilesPerShard
	stamp uint64
}

type blockLRUList struct {
	head        *blockCacheEntry
	tail        *blockCacheEntry
	oldestTouch atomic.Uint64
}

func (l *blockLRUList) resetLocked() {
	l.head = nil
	l.tail = nil
	l.oldestTouch.Store(0)
}

func (l *blockLRUList) updateOldestLocked() {
	if l.tail == nil {
		l.oldestTouch.Store(0)
		return
	}
	l.oldestTouch.Store(l.tail.touchSeq)
}

func (l *blockLRUList) pushFrontLocked(e *blockCacheEntry) {
	e.prev = nil
	e.next = l.head
	if l.head != nil {
		l.head.prev = e
	} else {
		l.tail = e
	}
	l.head = e
	l.updateOldestLocked()
}

func (l *blockLRUList) unlinkLocked(e *blockCacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		l.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.tail = e.prev
	}
	e.prev = nil
	e.next = nil
	l.updateOldestLocked()
}

func (l *blockLRUList) moveToFrontLocked(e *blockCacheEntry) {
	if l.head == e {
		if l.tail == e {
			l.updateOldestLocked()
		}
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.tail = e.prev
	}
	e.prev = nil
	e.next = l.head
	if l.head != nil {
		l.head.prev = e
	} else {
		l.tail = e
	}
	l.head = e
	l.updateOldestLocked()
}

type blockCacheShard struct {
	mu               sync.Mutex
	items            map[blockCacheKey]*blockCacheEntry
	prob             blockLRUList
	prot             blockLRUList
	inFlight         map[blockCacheKey]*extentFlight
	prefetchInFlight map[blockCacheKey]struct{}
	hits             atomic.Uint64
	_                [24]byte // pad across 64B/128B cache lines to prevent false sharing
}

func (sh *blockCacheShard) segment(protected bool) *blockLRUList {
	if protected {
		return &sh.prot
	}
	return &sh.prob
}

// BlockReadAheadCache is a bounded, sharded, extent-coalesced segmented-LRU
// (SLRU) cache of aligned storage pages keyed by (assetID, mediaRevision,
// pageIndex). Concurrent video, audio, subtitle, and Direct Play readers over
// the same or different files operate across 64 independent page shards without
// serializing on a single global cache mutex, adapt fetch extents smoothly
// between random probes and sequential streams without a fixed probe-size
// cliff, isolate hot reused working sets from one-shot cold scans, and enforce
// bounded foreground in-flight bytes and origin storage requests.
type BlockReadAheadCache struct {
	blockSize             int64
	pageSize              int64
	pagesPerBlock         int64
	maxBytes              int64
	protectedCap          int64
	maxInFlightBytes      int64
	maxForegroundRequests int
	fgPressureBytes       int64

	shards    [blockCacheShards]blockCacheShard
	seqShards [blockSeqShards]blockSeqShard

	// Global SLRU byte accounting across shards.
	// Invariant: 0 <= usedBytes <= cacheBytes <= maxBytes.
	touchSeq       atomic.Uint64
	cacheBytes     atomic.Int64 // resident bytes + bytes reserved for in-progress inserts
	usedBytes      atomic.Int64 // resident bytes currently in shards
	protectedBytes atomic.Int64 // resident protected bytes across shards
	entryCount     atomic.Int64

	// Foreground admission and shutdown coordination (never nested with shard locks).
	budgetMu        sync.Mutex
	inFlightBytes   int64
	fgInFlightBytes int64
	fgActiveReqs    int
	fgWaiters       int
	budgetChanged   chan struct{}

	flights     *extentFlightMetrics
	prefetchSem chan struct{}
	cancelBufs  chan []byte

	ctx       context.Context
	cancel    context.CancelFunc
	closed    atomic.Bool
	closeOnce sync.Once
	wg        sync.WaitGroup

	fgLoading           atomic.Int64
	fgActiveReqsAtom    atomic.Int64
	fgWaitersAtom       atomic.Int64
	fgInFlightBytesAtom atomic.Int64
	inFlightBytesAtom   atomic.Int64
	misses              atomic.Uint64
	evictions           atomic.Uint64
	prefetches          atomic.Uint64
}

// NewBlockReadAheadCache creates a BlockReadAheadCache with max aligned extent
// size (default 2 MiB, capped at 8 MiB) and total byte budget (default 128 MiB).
func NewBlockReadAheadCache(blockSize, maxBytes int64) *BlockReadAheadCache {
	return NewBlockReadAheadCacheWithOptions(BlockCacheOptions{
		BlockSize: blockSize,
		MaxBytes:  maxBytes,
	})
}

// NewBlockReadAheadCacheWithOptions creates a BlockReadAheadCache with explicit
// sizing and in-flight foreground byte/request limits.
func NewBlockReadAheadCacheWithOptions(opts BlockCacheOptions) *BlockReadAheadCache {
	blockSize := opts.BlockSize
	if blockSize <= 0 {
		blockSize = DefaultBlockCacheBlockSize
	}
	if blockSize > MaxBlockCacheBlockSize {
		blockSize = MaxBlockCacheBlockSize
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultBlockCacheMaxBytes
	}
	if maxBytes < blockSize {
		maxBytes = blockSize
	}

	pageSize := blockSize
	if blockSize > defaultBlockCachePageSize && blockSize%defaultBlockCachePageSize == 0 {
		pageSize = defaultBlockCachePageSize
	}
	pagesPerBlock := blockSize / pageSize

	var protectedCap int64
	switch {
	case maxBytes >= 4*pageSize:
		protectedCap = (maxBytes * 3) / 4
	case maxBytes >= 2*pageSize:
		protectedCap = maxBytes / 2
	default:
		protectedCap = 0
	}

	maxInFlight := opts.MaxInFlightBytes
	if maxInFlight <= 0 {
		maxInFlight = max(blockSize, min(DefaultBlockCacheMaxInFlightBytes, maxBytes))
	} else if maxInFlight < pageSize {
		maxInFlight = pageSize
	}
	maxFGReqs := opts.MaxForegroundRequests
	if maxFGReqs <= 0 {
		maxFGReqs = DefaultBlockCacheMaxForegroundRequests
	}
	fgPressureBytes := max(pageSize, (maxInFlight*3)/4)

	poolCap := int(min(int64(maxCancelBufPoolEntries), max(int64(1), (maxBytes/pageSize)/2)))
	ctx, cancel := context.WithCancel(context.Background())
	c := &BlockReadAheadCache{
		blockSize:             blockSize,
		pageSize:              pageSize,
		pagesPerBlock:         pagesPerBlock,
		maxBytes:              maxBytes,
		protectedCap:          protectedCap,
		maxInFlightBytes:      maxInFlight,
		maxForegroundRequests: maxFGReqs,
		fgPressureBytes:       fgPressureBytes,
		flights:               &extentFlightMetrics{},
		prefetchSem:           make(chan struct{}, defaultBlockPrefetchWorkers),
		cancelBufs:            make(chan []byte, poolCap),
		ctx:                   ctx,
		cancel:                cancel,
	}
	for i := range c.shards {
		c.shards[i].items = make(map[blockCacheKey]*blockCacheEntry)
		c.shards[i].inFlight = make(map[blockCacheKey]*extentFlight)
		c.shards[i].prefetchInFlight = make(map[blockCacheKey]struct{})
	}
	return c
}

func (c *BlockReadAheadCache) acquirePageBuf(length int64) []byte {
	if length == c.pageSize {
		select {
		case buf := <-c.cancelBufs:
			if int64(cap(buf)) == length {
				return buf[:length]
			}
		default:
		}
	}
	return make([]byte, length)
}

// releasePageBuf recycles a full-page scratch buffer that failed, was
// cancelled, or was trimmed before publication. Buffers published into the SLRU
// or returned to callers must never be released back to cancelBufs.
func (c *BlockReadAheadCache) releasePageBuf(buf []byte) {
	if int64(cap(buf)) != c.pageSize || c.closed.Load() {
		return
	}
	select {
	case c.cancelBufs <- buf[:c.pageSize]:
		if c.closed.Load() {
			c.drainCancelBufs()
		}
	default:
	}
}

func (c *BlockReadAheadCache) releasePageBufs(bufs [][]byte) {
	for _, b := range bufs {
		c.releasePageBuf(b)
	}
}

func (c *BlockReadAheadCache) drainCancelBufs() {
	for {
		select {
		case <-c.cancelBufs:
		default:
			return
		}
	}
}

// BlockSize returns the maximum aligned read-ahead extent size in bytes.
func (c *BlockReadAheadCache) BlockSize() int64 {
	if c == nil {
		return DefaultBlockCacheBlockSize
	}
	return c.blockSize
}

// PageSize returns the aligned cache page granularity in bytes.
func (c *BlockReadAheadCache) PageSize() int64 {
	if c == nil {
		return defaultBlockCachePageSize
	}
	return c.pageSize
}

// IOPressure reports whether foreground origin I/O is currently under
// contention (queued foreground waiters, saturated foreground storage request
// slots, or foreground in-flight origin bytes at or above the high-water mark).
// Idle readers and background prefetch alone return false.
// Safe on a nil receiver; lock-free and allocation-free.
func (c *BlockReadAheadCache) IOPressure() bool {
	if c == nil {
		return false
	}
	return c.fgWaitersAtom.Load() > 0 ||
		c.fgActiveReqsAtom.Load() >= int64(c.maxForegroundRequests) ||
		c.fgInFlightBytesAtom.Load() >= c.fgPressureBytes
}

// Stats returns a point-in-time snapshot of cache telemetry.
func (c *BlockReadAheadCache) Stats() BlockCacheStats {
	if c == nil {
		return BlockCacheStats{}
	}
	var hits uint64
	for i := range c.shards {
		hits += c.shards[i].hits.Load()
	}
	c.budgetMu.Lock()
	inFlight := c.inFlightBytes
	fgReqs := c.fgActiveReqs
	fgWait := c.fgWaiters
	c.budgetMu.Unlock()

	used := max(int64(0), c.usedBytes.Load())
	prot := max(int64(0), min(used, c.protectedBytes.Load()))
	entries := max(0, int(c.entryCount.Load()))
	return BlockCacheStats{
		Hits:               hits,
		Misses:             c.misses.Load(),
		Evictions:          c.evictions.Load(),
		Prefetches:         c.prefetches.Load(),
		CoalescedReads:     uint64(c.flights.Coalesced()),
		UsedBytes:          used,
		ProtectedBytes:     prot,
		ProbationBytes:     used - prot,
		InFlightBytes:      inFlight,
		ForegroundInFlight: fgReqs,
		ForegroundWaiters:  fgWait,
		Entries:            entries,
	}
}

func (c *BlockReadAheadCache) notifyBudgetLocked() {
	if c.budgetChanged != nil {
		close(c.budgetChanged)
		c.budgetChanged = nil
	}
}

// Close cancels all in-flight background prefetches, wakes queued waiters,
// waits for background workers to exit, and releases cached page buffers.
func (c *BlockReadAheadCache) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.budgetMu.Lock()
		c.closed.Store(true)
		c.notifyBudgetLocked()
		c.budgetMu.Unlock()
		c.cancel()
		c.wg.Wait()
		c.drainCancelBufs()
		for i := range c.shards {
			sh := &c.shards[i]
			sh.mu.Lock()
			var shUsed, shProt, shEntries int64
			for _, ent := range sh.items {
				ent.hint.current.Store(nil)
				n := int64(len(ent.data))
				shUsed += n
				if ent.protected {
					shProt += n
				}
				shEntries++
			}
			sh.items = make(map[blockCacheKey]*blockCacheEntry)
			sh.prob.resetLocked()
			sh.prot.resetLocked()
			sh.inFlight = make(map[blockCacheKey]*extentFlight)
			sh.prefetchInFlight = make(map[blockCacheKey]struct{})
			if shProt > 0 {
				c.protectedBytes.Add(-shProt)
			}
			if shUsed > 0 {
				c.usedBytes.Add(-shUsed)
				c.cacheBytes.Add(-shUsed)
			}
			if shEntries > 0 {
				c.entryCount.Add(-shEntries)
			}
			sh.mu.Unlock()
		}
		for i := range c.seqShards {
			sq := &c.seqShards[i]
			sq.mu.Lock()
			sq.files = nil
			sq.mu.Unlock()
		}
	})
	return nil
}

func makeBlockKey(assetID int64, mediaRev int32, relPath string, blockIndex int64) blockCacheKey {
	k := blockCacheKey{
		assetID:    assetID,
		mediaRev:   mediaRev,
		blockIndex: blockIndex,
	}
	if assetID == 0 {
		k.relPath = relPath
	}
	return k
}

func makeFileKey(assetID int64, mediaRev int32, relPath string) blockFileKey {
	k := blockFileKey{
		assetID:  assetID,
		mediaRev: mediaRev,
	}
	if assetID == 0 {
		k.relPath = relPath
	}
	return k
}

func (c *BlockReadAheadCache) getEntry(key blockCacheKey) (*blockCacheEntry, bool) {
	return c.getEntryWithPromotion(key, true)
}

func (c *BlockReadAheadCache) getEntryWithPromotion(key blockCacheKey, allowPromote bool) (*blockCacheEntry, bool) {
	sh := &c.shards[blockShardIndex(key)]
	sh.mu.Lock()
	ent, ok := sh.items[key]
	if !ok {
		sh.mu.Unlock()
		return nil, false
	}
	needDemote := c.touchLocked(sh, ent, allowPromote)
	sh.hits.Add(1)
	sh.mu.Unlock()
	if needDemote {
		c.demoteProtectedToCap()
	}
	return ent, true
}

func (c *BlockReadAheadCache) get(key blockCacheKey) ([]byte, bool) {
	if ent, ok := c.getEntry(key); ok {
		return ent.data, true
	}
	return nil, false
}

func (c *BlockReadAheadCache) put(key blockCacheKey, data []byte) {
	n := int64(len(data))
	if n <= 0 || n > c.maxBytes || c.closed.Load() {
		return
	}
	c.putEntry(&blockCacheEntry{key: key, data: data, consumed: true})
}

func (c *BlockReadAheadCache) touchLocked(sh *blockCacheShard, ent *blockCacheEntry, allowPromote bool) (needDemote bool) {
	touch := c.touchSeq.Load() | 1
	if ent.protected {
		ent.touchSeq = touch
		sh.prot.moveToFrontLocked(ent)
		return false
	}
	if !ent.consumed {
		// First real read of a speculatively prefetched or read-ahead page:
		// mark it consumed without promoting so one-shot sequential scans do
		// not pollute the protected hot working set.
		ent.consumed = true
		ent.touchSeq = touch
		sh.prob.moveToFrontLocked(ent)
		return false
	}
	n := int64(len(ent.data))
	if !allowPromote || c.protectedCap <= 0 || n > c.protectedCap {
		ent.touchSeq = touch
		sh.prob.moveToFrontLocked(ent)
		return false
	}
	sh.prob.unlinkLocked(ent)
	ent.protected = true
	ent.touchSeq = touch
	sh.prot.pushFrontLocked(ent)
	return c.protectedBytes.Add(n) > c.protectedCap
}

// lockOldestShard finds and locks the shard with the smallest non-zero oldest
// touch timestamp in either probation (fromProtected=false) or protected
// (fromProtected=true). Never holds more than one shard lock at a time.
func (c *BlockReadAheadCache) lockOldestShard(fromProtected bool) (*blockCacheShard, bool) {
	var (
		skipMask    uint64
		firstVictim = -1
	)
	for range 4 {
		cand := -1
		var minTouch uint64
		for i := range c.shards {
			if skipMask&(uint64(1)<<uint(i)) != 0 {
				continue
			}
			t := c.shards[i].segment(fromProtected).oldestTouch.Load()
			if t == 0 {
				continue
			}
			if cand < 0 || t < minTouch {
				minTouch = t
				cand = i
			}
		}
		if cand < 0 {
			break
		}
		if firstVictim < 0 {
			firstVictim = cand
		}
		if c.shards[cand].mu.TryLock() {
			return &c.shards[cand], true
		}
		skipMask |= uint64(1) << uint(cand)
	}
	if firstVictim < 0 {
		return nil, false
	}
	sh := &c.shards[firstVictim]
	sh.mu.Lock()
	return sh, true
}

func (c *BlockReadAheadCache) demoteProtectedToCap() {
	for c.protectedBytes.Load() > c.protectedCap {
		sh, ok := c.lockOldestShard(true)
		if !ok {
			return
		}
		demoted := false
		if c.protectedBytes.Load() > c.protectedCap && sh.prot.tail != nil {
			dem := sh.prot.tail
			sh.prot.unlinkLocked(dem)
			dem.protected = false
			dem.touchSeq = c.touchSeq.Load() | 1
			sh.prob.pushFrontLocked(dem)
			c.protectedBytes.Add(-int64(len(dem.data)))
			demoted = true
		}
		sh.mu.Unlock()
		if !demoted {
			hasAny := false
			for i := range c.shards {
				if c.shards[i].prot.oldestTouch.Load() != 0 {
					hasAny = true
					break
				}
			}
			if !hasAny {
				return
			}
		}
	}
}

func (c *BlockReadAheadCache) tryReserveCacheBytes(n int64) bool {
	for {
		cur := c.cacheBytes.Load()
		if cur+n > c.maxBytes {
			return false
		}
		if c.cacheBytes.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (c *BlockReadAheadCache) evictOldestFromSegment(fromProtected bool) bool {
	for range 4 {
		sh, ok := c.lockOldestShard(fromProtected)
		if !ok {
			return false
		}
		seg := sh.segment(fromProtected)
		victim := seg.tail
		if victim == nil {
			sh.mu.Unlock()
			continue
		}
		seg.unlinkLocked(victim)
		victim.hint.current.Store(nil)
		delete(sh.items, victim.key)
		vLen := int64(len(victim.data))
		if fromProtected {
			c.protectedBytes.Add(-vLen)
		}
		c.usedBytes.Add(-vLen)
		c.entryCount.Add(-1)
		c.cacheBytes.Add(-vLen)
		c.evictions.Add(1)
		sh.mu.Unlock()
		return true
	}
	return false
}

func (c *BlockReadAheadCache) evictOneFromShards() bool {
	if c.evictOldestFromSegment(false) {
		return true
	}
	return c.evictOldestFromSegment(true)
}

func (c *BlockReadAheadCache) reserveCacheBytes(n int64) bool {
	const maxIdleSpins = 64
	idleSpins := 0
	for {
		if c.closed.Load() {
			return false
		}
		if c.tryReserveCacheBytes(n) {
			return true
		}
		if c.evictOneFromShards() {
			idleSpins = 0
			continue
		}
		idleSpins++
		if idleSpins >= maxIdleSpins {
			return false
		}
		runtime.Gosched()
	}
}

func (c *BlockReadAheadCache) insertEntryLocked(sh *blockCacheShard, sIdx uint32, ent *blockCacheEntry, touch uint64) {
	n := int64(len(ent.data))
	ent.shardIdx = sIdx
	ent.hint = &blockHint{}
	ent.hint.current.Store(ent)
	ent.protected = false
	ent.touchSeq = touch
	if old, ok := sh.items[ent.key]; ok {
		old.hint.current.Store(nil)
		oldLen := int64(len(old.data))
		sh.segment(old.protected).unlinkLocked(old)
		if old.protected {
			c.protectedBytes.Add(-oldLen)
		}
		c.usedBytes.Add(n - oldLen)
		c.cacheBytes.Add(-oldLen)
	} else {
		c.usedBytes.Add(n)
		c.entryCount.Add(1)
	}
	sh.prob.pushFrontLocked(ent)
	sh.items[ent.key] = ent
}

func (c *BlockReadAheadCache) putEntry(ent *blockCacheEntry) {
	n := int64(len(ent.data))
	if n <= 0 || n > c.maxBytes || c.closed.Load() {
		return
	}
	if !c.reserveCacheBytes(n) {
		return
	}
	touch := c.touchSeq.Add(2)
	sIdx := blockShardIndex(ent.key)
	sh := &c.shards[sIdx]
	sh.mu.Lock()
	if c.closed.Load() {
		sh.mu.Unlock()
		c.cacheBytes.Add(-n)
		return
	}
	c.insertEntryLocked(sh, sIdx, ent, touch)
	sh.mu.Unlock()
}

// publishFlightPage atomically installs ent into its shard and removes f from
// sh.inFlight under the same shard lock so readers never see a cold gap between
// flight completion and page publication.
func (c *BlockReadAheadCache) publishFlightPage(ent *blockCacheEntry, f *extentFlight) {
	n := int64(len(ent.data))
	reserved := false
	if n > 0 && n <= c.maxBytes && !c.closed.Load() {
		reserved = c.reserveCacheBytes(n)
	}
	var touch uint64
	if reserved {
		touch = c.touchSeq.Add(2)
	}
	sIdx := blockShardIndex(ent.key)
	sh := &c.shards[sIdx]
	sh.mu.Lock()
	if sh.inFlight[ent.key] == f {
		delete(sh.inFlight, ent.key)
	}
	if reserved && !c.closed.Load() {
		c.insertEntryLocked(sh, sIdx, ent, touch)
	} else if reserved {
		c.cacheBytes.Add(-n)
	}
	sh.mu.Unlock()
}

func (c *BlockReadAheadCache) resolveExtentBounds(startPage, pageCount, fileSize int64) (startOff, byteLen, actualPages int64, ok bool) {
	if startPage < 0 || pageCount <= 0 || startPage > math.MaxInt64/c.pageSize {
		return 0, 0, 0, false
	}
	if pageCount > c.pagesPerBlock {
		pageCount = c.pagesPerBlock
	}
	startOff = startPage * c.pageSize
	if fileSize > 0 && startOff >= fileSize {
		return 0, 0, 0, false
	}
	maxLen := math.MaxInt64 - startOff
	if fileSize > 0 && fileSize-startOff < maxLen {
		maxLen = fileSize - startOff
	}
	if maxLen <= 0 {
		return 0, 0, 0, false
	}
	wantLen := pageCount * c.pageSize
	if wantLen > maxLen {
		wantLen = maxLen
	}
	actualPages = (wantLen + c.pageSize - 1) / c.pageSize
	return startOff, wantLen, actualPages, actualPages > 0 && wantLen > 0
}

func (c *BlockReadAheadCache) observeSeq(file blockFileKey, firstPage, demandEnd int64) (streak int, cursorIdx int, state *fileSeqState, seqSh *blockSeqShard) {
	sq := &c.seqShards[fileSeqShardIndex(file)]
	sq.mu.Lock()
	defer sq.mu.Unlock()

	foundIdx := -1
	for i, st := range sq.files {
		if st.file == file {
			foundIdx = i
			state = st
			break
		}
	}
	if foundIdx > 0 {
		copy(sq.files[1:foundIdx+1], sq.files[:foundIdx])
		sq.files[0] = state
	} else if foundIdx < 0 {
		state = &fileSeqState{file: file}
		if len(sq.files) < maxSeqFilesPerShard {
			sq.files = append(sq.files, nil)
		}
		copy(sq.files[1:], sq.files[:len(sq.files)-1])
		sq.files[0] = state
	}

	sq.stamp++
	now := sq.stamp

	bestIdx := -1
	bestDist := int64(math.MaxInt64)
	lruIdx := 0
	lruStamp := uint64(math.MaxUint64)
	for i := range state.cursors {
		cur := &state.cursors[i]
		if cur.stamp < lruStamp {
			lruStamp = cur.stamp
			lruIdx = i
		}
		if cur.stamp == 0 {
			continue
		}
		// Treat exact continuation, 1-page boundary overlap, or small forward skip
		// (up to 2 pages / 128 KiB, e.g., interleaved track reads) as sequential.
		if firstPage >= cur.endPage-1 && firstPage <= cur.endPage+2 {
			dist := firstPage - cur.endPage
			if dist < 0 {
				dist = -dist
			}
			if dist < bestDist {
				bestDist = dist
				bestIdx = i
			}
		}
	}
	if bestIdx >= 0 {
		cur := &state.cursors[bestIdx]
		if cur.streak < 8 {
			cur.streak++
		}
		if demandEnd > cur.endPage {
			cur.endPage = demandEnd
		}
		cur.stamp = now
		return cur.streak, bestIdx, state, sq
	}

	state.cursors[lruIdx] = seqCursor{
		endPage: demandEnd,
		streak:  0,
		stamp:   now,
	}
	return 0, lruIdx, state, sq
}

func (c *BlockReadAheadCache) adaptiveTargetEnd(file blockFileKey, firstPage, demandEnd, fileSize int64, forceSequential bool) (targetEnd int64, updateCursor func(fetchedEnd int64)) {
	if demandEnd <= firstPage {
		demandEnd = firstPage + 1
	}
	demandPages := min(demandEnd-firstPage, c.pagesPerBlock)
	if c.pagesPerBlock <= 1 || fileSize <= 0 {
		// Unknown file size or single-page block cache: stay on exact demand.
		return firstPage + demandPages, nil
	}
	if forceSequential {
		// Align sequential full/open-ended reads to blockSize boundaries so a
		// full stream fetches in full aligned blockSize extents (e.g. 2 MiB).
		blockEnd := ((firstPage / c.pagesPerBlock) + 1) * c.pagesPerBlock
		targetPages := max(demandPages, blockEnd-firstPage)
		if targetPages > c.pagesPerBlock {
			targetPages = c.pagesPerBlock
		}
		return firstPage + targetPages, nil
	}

	streak, idx, state, sq := c.observeSeq(file, firstPage, firstPage+demandPages)
	targetPages := demandPages
	switch {
	case streak <= 1:
		// Isolated probe, random seek, or first continuation (e.g., overlapping
		// tail or probe-then-expand): fetch exact demand pages with no over-read.
		targetPages = demandPages
	case streak == 2:
		targetPages = max(demandPages, max(int64(8), demandPages*2))
	case streak == 3:
		targetPages = max(demandPages, max(int64(16), demandPages*2))
	default:
		targetPages = c.pagesPerBlock
	}
	if targetPages > c.pagesPerBlock {
		targetPages = c.pagesPerBlock
	}
	return firstPage + targetPages, func(fetchedEnd int64) {
		sq.mu.Lock()
		if fetchedEnd > state.cursors[idx].endPage {
			state.cursors[idx].endPage = fetchedEnd
		}
		sq.mu.Unlock()
	}
}

func (c *BlockReadAheadCache) isPageHotOrFlying(k blockCacheKey, checkPrefetch bool) bool {
	sh := &c.shards[blockShardIndex(k)]
	sh.mu.Lock()
	if _, cached := sh.items[k]; cached {
		sh.mu.Unlock()
		return true
	}
	if existing, flying := sh.inFlight[k]; flying {
		existing.mu.Lock()
		abandoned := existing.abandoned
		existing.mu.Unlock()
		if !abandoned {
			sh.mu.Unlock()
			return true
		}
		delete(sh.inFlight, k)
	}
	if checkPrefetch {
		if _, dup := sh.prefetchInFlight[k]; dup {
			sh.mu.Unlock()
			return true
		}
	}
	sh.mu.Unlock()
	return false
}

func (c *BlockReadAheadCache) peekColdExtentEnd(file blockFileKey, startPage, targetEnd int64, checkPrefetch bool) int64 {
	if targetEnd <= startPage {
		return startPage + 1
	}
	if targetEnd-startPage > c.pagesPerBlock {
		targetEnd = startPage + c.pagesPerBlock
	}
	end := startPage + 1
	for end < targetEnd {
		k := makeBlockKey(file.assetID, file.mediaRev, file.relPath, end)
		if c.isPageHotOrFlying(k, checkPrefetch) {
			break
		}
		end++
	}
	return end
}

func (c *BlockReadAheadCache) removeFlight(f *extentFlight) {
	for i := int64(0); i < f.pageCount; i++ {
		k := makeBlockKey(f.file.assetID, f.file.mediaRev, f.file.relPath, f.startPage+i)
		sh := &c.shards[blockShardIndex(k)]
		sh.mu.Lock()
		if sh.inFlight[k] == f {
			delete(sh.inFlight, k)
		}
		sh.mu.Unlock()
	}
}

func (c *BlockReadAheadCache) releaseReservedBudget(bytes int64, fgSlot bool) {
	c.budgetMu.Lock()
	if bytes > 0 {
		c.inFlightBytes -= bytes
		if c.inFlightBytes < 0 {
			c.inFlightBytes = 0
		}
		c.inFlightBytesAtom.Store(c.inFlightBytes)
		if fgSlot {
			c.fgInFlightBytes -= bytes
			if c.fgInFlightBytes < 0 {
				c.fgInFlightBytes = 0
			}
			c.fgInFlightBytesAtom.Store(c.fgInFlightBytes)
		}
	}
	if fgSlot {
		c.fgActiveReqs--
		if c.fgActiveReqs < 0 {
			c.fgActiveReqs = 0
		}
		c.fgActiveReqsAtom.Store(int64(c.fgActiveReqs))
	}
	c.notifyBudgetLocked()
	c.budgetMu.Unlock()
}

func (c *BlockReadAheadCache) refundBudgetBytes(bytes int64, fgSlot bool) {
	if bytes <= 0 {
		return
	}
	c.budgetMu.Lock()
	c.inFlightBytes -= bytes
	if c.inFlightBytes < 0 {
		c.inFlightBytes = 0
	}
	c.inFlightBytesAtom.Store(c.inFlightBytes)
	if fgSlot {
		c.fgInFlightBytes -= bytes
		if c.fgInFlightBytes < 0 {
			c.fgInFlightBytes = 0
		}
		c.fgInFlightBytesAtom.Store(c.fgInFlightBytes)
	}
	c.notifyBudgetLocked()
	c.budgetMu.Unlock()
}

func (c *BlockReadAheadCache) releaseFlightBudget(f *extentFlight) {
	c.releaseReservedBudget(f.budgetHeld, f.fgSlotHeld)
	f.budgetHeld = 0
	f.fgSlotHeld = false
}

func (c *BlockReadAheadCache) launchExtentFlight(
	flightCtx context.Context,
	f *extentFlight,
	fileSize int64,
	load extentLoadFunc,
) {
	startOff := f.startPage * c.pageSize
	byteLen := f.byteLen
	pageCount := f.pageCount

	go func() {
		var (
			pages   [][]byte
			entries []*blockCacheEntry
			loadErr error
		)
		defer func() {
			if r := recover(); r != nil {
				c.releasePageBufs(pages)
				entries = nil
				loadErr = fmt.Errorf("mediaplane block load panic: %v", r)
			}
			if loadErr == nil && len(pages) > 0 && !c.closed.Load() && flightCtx.Err() == nil {
				f.mu.Lock()
				consumedEnd := f.consumedEnd
				f.mu.Unlock()
				entries = make([]*blockCacheEntry, len(pages))
				for i, p := range pages {
					pIdx := f.startPage + int64(i)
					k := makeBlockKey(f.file.assetID, f.file.mediaRev, f.file.relPath, pIdx)
					if len(p) == 0 {
						sh := &c.shards[blockShardIndex(k)]
						sh.mu.Lock()
						if sh.inFlight[k] == f {
							delete(sh.inFlight, k)
						}
						sh.mu.Unlock()
						continue
					}
					ent := &blockCacheEntry{
						key:      k,
						data:     p,
						consumed: pIdx < consumedEnd,
					}
					c.publishFlightPage(ent, f)
					entries[i] = ent
				}
				// Clear any remaining tail page slots (e.g., short EOF with unknown fileSize).
				for i := int64(len(pages)); i < f.pageCount; i++ {
					k := makeBlockKey(f.file.assetID, f.file.mediaRev, f.file.relPath, f.startPage+i)
					sh := &c.shards[blockShardIndex(k)]
					sh.mu.Lock()
					if sh.inFlight[k] == f {
						delete(sh.inFlight, k)
					}
					sh.mu.Unlock()
				}
			} else {
				if len(pages) > 0 {
					c.releasePageBufs(pages)
				}
				c.removeFlight(f)
			}
			c.releaseFlightBudget(f)

			f.entries = entries
			f.err = loadErr
			close(f.done)
			f.cancel()
		}()

		if err := flightCtx.Err(); err != nil {
			loadErr = err
			return
		}
		c.misses.Add(1)
		pages, loadErr = load(flightCtx, startOff, byteLen, pageCount)
		if loadErr != nil {
			c.releasePageBufs(pages)
			pages = nil
			return
		}
		if err := flightCtx.Err(); err != nil {
			// Do not admit abandoned seek pages into the SLRU after all waiters cancelled.
			c.releasePageBufs(pages)
			pages = nil
			loadErr = err
			return
		}
		var total int64
		for _, p := range pages {
			total += int64(len(p))
		}
		if fileSize > 0 && total != byteLen {
			c.releasePageBufs(pages)
			pages = nil
			loadErr = io.ErrUnexpectedEOF
			return
		}
	}()
}

func (c *BlockReadAheadCache) waitForFlight(ctx context.Context, f *extentFlight) ([]*blockCacheEntry, error) {
	select {
	case <-f.done:
		return f.entries, f.err
	case <-ctx.Done():
		f.mu.Lock()
		f.waiters--
		shouldCancel := f.waiters == 0
		if shouldCancel {
			f.abandoned = true
		}
		f.mu.Unlock()
		if shouldCancel {
			c.removeFlight(f)
			f.cancel()
		}
		return nil, ctx.Err()
	}
}

func readFullContext(ctx context.Context, r io.Reader, buf []byte) (int, error) {
	var (
		total      int
		emptyReads int
	)
	for total < len(buf) {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) {
				if total == 0 {
					return 0, io.EOF
				}
				if total < len(buf) {
					return total, io.ErrUnexpectedEOF
				}
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			emptyReads++
			if emptyReads >= maxConsecutiveEmptyReads {
				return total, io.ErrNoProgress
			}
			continue
		}
		emptyReads = 0
	}
	return total, nil
}

func (c *BlockReadAheadCache) loadRangeExtent(
	loadCtx context.Context,
	backend storage.Backend,
	relPath string,
	startOff, byteLen, pageCount int64,
) ([][]byte, error) {
	if err := loadCtx.Err(); err != nil {
		return nil, err
	}
	rc, err := backend.OpenRange(loadCtx, relPath, startOff, byteLen)
	if err != nil {
		return nil, mapStorageError(err)
	}
	// Exactly one side owns Close: either cancellation or normal return.
	// In particular a departing waiter does not own the shared read.
	stopCancel := context.AfterFunc(loadCtx, func() { _ = rc.Close() })
	defer func() {
		if stopCancel() {
			_ = rc.Close()
		}
	}()
	if err := loadCtx.Err(); err != nil {
		return nil, err
	}

	pages := make([][]byte, 0, pageCount)
	var readTotal int64
	for i := int64(0); i < pageCount && readTotal < byteLen; i++ {
		if err := loadCtx.Err(); err != nil {
			c.releasePageBufs(pages)
			return nil, err
		}
		want := min(c.pageSize, byteLen-readTotal)
		buf := c.acquirePageBuf(want)
		n, readErr := readFullContext(loadCtx, rc, buf)
		if err := loadCtx.Err(); err != nil {
			c.releasePageBuf(buf)
			c.releasePageBufs(pages)
			return nil, err
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			c.releasePageBuf(buf)
			c.releasePageBufs(pages)
			return nil, readErr
		}
		if n == 0 {
			c.releasePageBuf(buf)
			break
		}
		if n < len(buf) {
			// Trim short tail reads so small pages do not pin full-page backing arrays.
			trimmed := make([]byte, n)
			copy(trimmed, buf[:n])
			c.releasePageBuf(buf)
			pages = append(pages, trimmed)
			readTotal += int64(n)
			break
		}
		pages = append(pages, buf)
		readTotal += int64(n)
	}
	return pages, nil
}

func (c *BlockReadAheadCache) getOrLoadBlockWith(
	ctx context.Context,
	key blockCacheKey,
	fileSize int64,
	load func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error),
) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ent, _, err := c.getOrLoadExtent(
		ctx,
		key.fileKey(),
		key.blockIndex,
		key.blockIndex+1,
		key.blockIndex+1,
		fileSize,
		false,
		true,
		func(loadCtx context.Context, startOff, byteLen, _ int64) ([][]byte, error) {
			data, err := load(loadCtx, startOff, byteLen)
			if err != nil {
				return nil, err
			}
			if len(data) == 0 {
				return nil, nil
			}
			return [][]byte{data}, nil
		},
	)
	if err != nil || ent == nil {
		return nil, err
	}
	return ent.data, nil
}

func (c *BlockReadAheadCache) tryHitOrJoinFlight(
	key blockCacheKey,
	consumedEnd int64,
	allowPromote bool,
) (ent *blockCacheEntry, flight *extentFlight, ok bool) {
	sh := &c.shards[blockShardIndex(key)]
	sh.mu.Lock()
	if hit, exists := sh.items[key]; exists {
		needDemote := c.touchLocked(sh, hit, allowPromote)
		sh.hits.Add(1)
		sh.mu.Unlock()
		if needDemote {
			c.demoteProtectedToCap()
		}
		return hit, nil, true
	}
	if existing, flying := sh.inFlight[key]; flying {
		existing.mu.Lock()
		if !existing.abandoned {
			existing.waiters++
			if consumedEnd > existing.consumedEnd {
				existing.consumedEnd = consumedEnd
			}
			existing.mu.Unlock()
			sh.mu.Unlock()
			c.flights.coalesced.Add(1)
			return nil, existing, true
		}
		existing.mu.Unlock()
		delete(sh.inFlight, key)
	}
	sh.mu.Unlock()
	return nil, nil, false
}

// getOrLoadExtent returns the cached or newly loaded page entry at startPage,
// plus any subsequent contiguous entries from the same newly completed extent
// flight (nil on cache hits to keep the fast path allocation-free).
// demandEnd is the exclusive page needed by the current request (including any
// HTTP Range hint), and consumedEnd is the exclusive page being read
// immediately by this call (pages >= consumedEnd stay marked unconsumed until
// actually read so one-shot scans do not self-promote into protected).
func (c *BlockReadAheadCache) getOrLoadExtent(
	ctx context.Context,
	file blockFileKey,
	startPage, demandEnd, consumedEnd, fileSize int64,
	forceSequential bool,
	allowPromote bool,
	load extentLoadFunc,
) (*blockCacheEntry, []*blockCacheEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	firstKey := makeBlockKey(file.assetID, file.mediaRev, file.relPath, startPage)
	if ent, ok := c.getEntryWithPromotion(firstKey, allowPromote); ok {
		return ent, nil, nil
	}

	c.fgLoading.Add(1)
	defer c.fgLoading.Add(-1)

	var (
		flight *extentFlight
		err    error
	)

	for {
		if err = ctx.Err(); err != nil {
			return nil, nil, err
		}
		if c.closed.Load() {
			return nil, nil, errBlockReaderClosed
		}
		if ent, existing, ok := c.tryHitOrJoinFlight(firstKey, consumedEnd, allowPromote); ok {
			if ent != nil {
				return ent, nil, nil
			}
			flight = existing
			break
		}

		// Compute minimum required bytes for forward progress, stopping at any
		// cached or already-in-flight page so we never reserve or fetch overlaps.
		if demandEnd <= startPage {
			demandEnd = startPage + 1
		}
		demandPages := min(demandEnd-startPage, c.pagesPerBlock)
		minPages := demandPages
		if c.maxInFlightBytes < minPages*c.pageSize {
			minPages = max(int64(1), c.maxInFlightBytes/c.pageSize)
		}
		minColdEnd := c.peekColdExtentEnd(file, startPage, startPage+minPages, false)
		_, minBytes, minActualPages, ok := c.resolveExtentBounds(startPage, minColdEnd-startPage, fileSize)
		if !ok {
			return nil, nil, nil
		}

		// Acquire a foreground slot and minimum byte reservation under budgetMu
		// (never nested with any shard lock).
		c.budgetMu.Lock()
		if c.closed.Load() {
			c.budgetMu.Unlock()
			return nil, nil, errBlockReaderClosed
		}
		availBytes := c.maxInFlightBytes - c.inFlightBytes
		if c.fgActiveReqs >= c.maxForegroundRequests || availBytes < minBytes {
			if c.budgetChanged == nil {
				c.budgetChanged = make(chan struct{})
			}
			waitCh := c.budgetChanged
			c.fgWaiters++
			c.fgWaitersAtom.Store(int64(c.fgWaiters))
			c.budgetMu.Unlock()

			select {
			case <-ctx.Done():
				c.budgetMu.Lock()
				c.fgWaiters--
				c.fgWaitersAtom.Store(int64(c.fgWaiters))
				c.budgetMu.Unlock()
				return nil, nil, ctx.Err()
			case <-waitCh:
				c.budgetMu.Lock()
				c.fgWaiters--
				c.fgWaitersAtom.Store(int64(c.fgWaiters))
				c.budgetMu.Unlock()
				continue
			}
		}

		underPressure := c.fgWaiters > 0 || c.fgInFlightBytes >= c.fgPressureBytes
		c.fgActiveReqs++
		c.fgActiveReqsAtom.Store(int64(c.fgActiveReqs))
		c.inFlightBytes += minBytes
		c.inFlightBytesAtom.Store(c.inFlightBytes)
		c.fgInFlightBytes += minBytes
		c.fgInFlightBytesAtom.Store(c.fgInFlightBytes)
		c.budgetMu.Unlock()

		// Compute adaptive target extent and expand byte reservation if desired.
		targetEnd, updateCursor := c.adaptiveTargetEnd(file, startPage, demandEnd, fileSize, forceSequential)
		admitActualPages := minActualPages
		admitBytes := minBytes
		if !underPressure && targetEnd > startPage+minActualPages {
			coldEnd := c.peekColdExtentEnd(file, startPage, targetEnd, false)
			wantPages := coldEnd - startPage
			if wantPages > minActualPages {
				_, wantBytes, wantActualPages, wantOK := c.resolveExtentBounds(startPage, wantPages, fileSize)
				if wantOK && wantBytes > minBytes {
					c.budgetMu.Lock()
					extraAvail := max(int64(0), c.maxInFlightBytes-c.inFlightBytes)
					if wantBytes-minBytes > extraAvail {
						fitPages := max(minActualPages, (minBytes+extraAvail)/c.pageSize)
						if fitPages > wantActualPages {
							fitPages = wantActualPages
						}
						_, wantBytes, wantActualPages, _ = c.resolveExtentBounds(startPage, fitPages, fileSize)
						if wantBytes-minBytes > extraAvail {
							wantActualPages = minActualPages
							wantBytes = minBytes
						}
					}
					if extra := wantBytes - minBytes; extra > 0 {
						c.inFlightBytes += extra
						c.inFlightBytesAtom.Store(c.inFlightBytes)
						c.fgInFlightBytes += extra
						c.fgInFlightBytesAtom.Store(c.fgInFlightBytes)
						admitBytes = wantBytes
						admitActualPages = wantActualPages
					}
					c.budgetMu.Unlock()
				}
			}
		}
		reservedBytes := admitBytes

		// Claim startPage under its shard lock (atomic hit / join / claim).
		sh0 := &c.shards[blockShardIndex(firstKey)]
		sh0.mu.Lock()
		if c.closed.Load() {
			sh0.mu.Unlock()
			c.releaseReservedBudget(reservedBytes, true)
			return nil, nil, errBlockReaderClosed
		}
		if hit, exists := sh0.items[firstKey]; exists {
			needDemote := c.touchLocked(sh0, hit, allowPromote)
			sh0.hits.Add(1)
			sh0.mu.Unlock()
			c.releaseReservedBudget(reservedBytes, true)
			if needDemote {
				c.demoteProtectedToCap()
			}
			return hit, nil, nil
		}
		if existing, flying := sh0.inFlight[firstKey]; flying {
			existing.mu.Lock()
			if !existing.abandoned {
				existing.waiters++
				if consumedEnd > existing.consumedEnd {
					existing.consumedEnd = consumedEnd
				}
				existing.mu.Unlock()
				sh0.mu.Unlock()
				c.flights.coalesced.Add(1)
				c.releaseReservedBudget(reservedBytes, true)
				flight = existing
				break
			}
			existing.mu.Unlock()
			delete(sh0.inFlight, firstKey)
		}

		flightCtx, flightCancel := context.WithTimeout(c.ctx, defaultBlockLoadTimeout)
		f := &extentFlight{
			file:        file,
			startPage:   startPage,
			consumedEnd: consumedEnd,
			done:        make(chan struct{}),
			cancel:      flightCancel,
			waiters:     1,
		}
		sh0.inFlight[firstKey] = f
		sh0.mu.Unlock()

		// Claim remaining contiguous cold pages one shard at a time (never holding two shard locks).
		claimedPages := int64(1)
		for p := startPage + 1; p < startPage+admitActualPages; p++ {
			kP := makeBlockKey(file.assetID, file.mediaRev, file.relPath, p)
			shP := &c.shards[blockShardIndex(kP)]
			shP.mu.Lock()
			if c.closed.Load() {
				shP.mu.Unlock()
				break
			}
			if _, cached := shP.items[kP]; cached {
				shP.mu.Unlock()
				break
			}
			if existing, flying := shP.inFlight[kP]; flying {
				existing.mu.Lock()
				abandoned := existing.abandoned
				existing.mu.Unlock()
				if !abandoned {
					shP.mu.Unlock()
					break
				}
				delete(shP.inFlight, kP)
			}
			shP.inFlight[kP] = f
			shP.mu.Unlock()
			claimedPages++
		}

		_, finalBytes, finalPages, _ := c.resolveExtentBounds(startPage, claimedPages, fileSize)
		if finalBytes < reservedBytes {
			c.refundBudgetBytes(reservedBytes-finalBytes, true)
		}
		if updateCursor != nil {
			updateCursor(startPage + finalPages)
		}
		f.pageCount = finalPages
		f.byteLen = finalBytes
		f.budgetHeld = finalBytes
		f.fgSlotHeld = true
		c.launchExtentFlight(flightCtx, f, fileSize, load)
		flight = f
		break
	}

	entries, err := c.waitForFlight(ctx, flight)
	if err != nil {
		return nil, nil, err
	}
	idx := startPage - flight.startPage
	if idx < 0 || int(idx) >= len(entries) || entries[idx] == nil {
		return nil, nil, nil
	}
	var extra []*blockCacheEntry
	if int(idx)+1 < len(entries) {
		extra = entries[idx+1:]
	}
	return entries[idx], extra, nil
}

// WrapReaderAt returns a BlockCachedReaderAt implementing io.ReaderAt,
// io.Closer, cmaf.SpanReaderAt, and async Prefetch over backend.OpenRange.
func (c *BlockReadAheadCache) WrapReaderAt(
	ctx context.Context,
	assetID int64,
	mediaRevision int32,
	size int64,
	backend storage.Backend,
	relPath string,
) *BlockCachedReaderAt {
	if ctx == nil {
		ctx = context.Background()
	}
	return &BlockCachedReaderAt{
		ctx:           ctx,
		cache:         c,
		backend:       backend,
		assetID:       assetID,
		mediaRevision: mediaRevision,
		relPath:       relPath,
		size:          size,
	}
}

// WrapLazyReaderAt returns a BlockCachedReaderAt that lazily opens
// backend.OpenReaderAt on the first cache miss (for POSIX/local backends to
// reuse one open fd across multiple aligned extent reads while avoiding extra
// HEAD calls on S3/WebDAV, which use OpenRange directly).
func (c *BlockReadAheadCache) WrapLazyReaderAt(
	ctx context.Context,
	assetID int64,
	mediaRevision int32,
	size int64,
	backend storage.Backend,
	relPath string,
) *BlockCachedReaderAt {
	r := c.WrapReaderAt(ctx, assetID, mediaRevision, size, backend, relPath)
	switch backend.(type) {
	case *storage.S3Backend, *storage.WebDAVBackend:
		r.useLazyOpenReaderAt = false
	default:
		r.useLazyOpenReaderAt = true
	}
	return r
}

func (c *BlockReadAheadCache) prefetchBudgetLimit() int64 {
	return min(c.maxInFlightBytes, max(c.blockSize, c.maxInFlightBytes/2))
}

// PrefetchRange schedules non-blocking background read-ahead for the aligned
// extents covering [offset, offset+length).
func (c *BlockReadAheadCache) PrefetchRange(
	ctx context.Context,
	assetID int64,
	mediaRevision int32,
	size int64,
	backend storage.Backend,
	relPath string,
	offset, length int64,
) {
	if c == nil || backend == nil || length <= 0 || offset < 0 {
		return
	}
	if c.closed.Load() {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	// Shed speculative background prefetch while foreground cold reads/seeks are
	// saturating origin I/O or queued on in-flight budgets.
	if c.fgLoading.Load() >= maxForegroundLoadsForPrefetch || c.IOPressure() {
		return
	}
	if size <= 0 {
		size = math.MaxInt64
	}
	if offset >= size {
		return
	}
	length = min(length, size-offset)
	maxBlocks := min(int64(maxPrefetchBlocksPerCall), max(int64(1), c.maxBytes/c.blockSize/2))
	firstBlock := offset / c.blockSize
	length = min(length, maxBlocks*c.blockSize-offset%c.blockSize)
	lastBlock := (offset + length - 1) / c.blockSize
	file := makeFileKey(assetID, mediaRevision, relPath)
	prefetchLimit := c.prefetchBudgetLimit()

	for blk := firstBlock; blk <= lastBlock; blk++ {
		if c.fgLoading.Load() >= maxForegroundLoadsForPrefetch || c.IOPressure() {
			return
		}
		blkFirstPage := blk * c.pagesPerBlock
		maxPageIdx := math.MaxInt64 / c.pageSize
		if blkFirstPage > maxPageIdx {
			return
		}
		blkEndPage := blkFirstPage + c.pagesPerBlock
		if blkFirstPage > maxPageIdx-c.pagesPerBlock {
			blkEndPage = maxPageIdx
		}
		if size != math.MaxInt64 {
			maxPages := (size + c.pageSize - 1) / c.pageSize
			if blkFirstPage >= maxPages {
				return
			}
			if blkEndPage > maxPages {
				blkEndPage = maxPages
			}
		}

		// Find the first cold page inside this aligned block window that is
		// neither cached, already in-flight (foreground or prefetch), nor queued.
		startPage := blkFirstPage
		for startPage < blkEndPage {
			k := makeBlockKey(assetID, mediaRevision, relPath, startPage)
			if !c.isPageHotOrFlying(k, true) {
				break
			}
			startPage++
		}
		if startPage >= blkEndPage {
			continue
		}
		coldEnd := c.peekColdExtentEnd(file, startPage, blkEndPage, true)
		fileSizeArg := size
		if fileSizeArg == math.MaxInt64 {
			fileSizeArg = 0
		}
		_, byteLen, actualPages, ok := c.resolveExtentBounds(startPage, coldEnd-startPage, fileSizeArg)
		if !ok {
			continue
		}

		// Serialize worker admission with Close under budgetMu: no positive Add after Wait.
		c.budgetMu.Lock()
		if c.closed.Load() || c.fgWaiters > 0 || c.inFlightBytes+byteLen > prefetchLimit {
			c.budgetMu.Unlock()
			return
		}
		select {
		case c.prefetchSem <- struct{}{}:
			c.inFlightBytes += byteLen
			c.inFlightBytesAtom.Store(c.inFlightBytes)
			c.wg.Add(1)
			c.budgetMu.Unlock()
		default:
			c.budgetMu.Unlock()
			return
		}

		// Claim startPage under its shard lock.
		firstKey := makeBlockKey(assetID, mediaRevision, relPath, startPage)
		sh0 := &c.shards[blockShardIndex(firstKey)]
		sh0.mu.Lock()
		skipFirst := c.closed.Load()
		if !skipFirst {
			if _, cached := sh0.items[firstKey]; cached {
				skipFirst = true
			} else if _, dup := sh0.prefetchInFlight[firstKey]; dup {
				skipFirst = true
			} else if existing, flying := sh0.inFlight[firstKey]; flying {
				existing.mu.Lock()
				abandoned := existing.abandoned
				existing.mu.Unlock()
				if !abandoned {
					skipFirst = true
				} else {
					delete(sh0.inFlight, firstKey)
				}
			}
		}
		if skipFirst {
			sh0.mu.Unlock()
			c.refundBudgetBytes(byteLen, false)
			<-c.prefetchSem
			c.wg.Done()
			if c.closed.Load() {
				return
			}
			continue
		}

		flightCtx, flightCancel := context.WithTimeout(c.ctx, defaultBlockLoadTimeout)
		f := &extentFlight{
			file:        file,
			startPage:   startPage,
			consumedEnd: startPage,
			isPrefetch:  true,
			done:        make(chan struct{}),
			cancel:      flightCancel,
			waiters:     1,
		}
		sh0.inFlight[firstKey] = f
		sh0.prefetchInFlight[firstKey] = struct{}{}
		sh0.mu.Unlock()

		// Extend prefetch extent one shard at a time.
		claimedPages := int64(1)
		for p := startPage + 1; p < startPage+actualPages; p++ {
			kP := makeBlockKey(assetID, mediaRevision, relPath, p)
			shP := &c.shards[blockShardIndex(kP)]
			shP.mu.Lock()
			if c.closed.Load() {
				shP.mu.Unlock()
				break
			}
			if _, cached := shP.items[kP]; cached {
				shP.mu.Unlock()
				break
			}
			if _, dup := shP.prefetchInFlight[kP]; dup {
				shP.mu.Unlock()
				break
			}
			if existing, flying := shP.inFlight[kP]; flying {
				existing.mu.Lock()
				abandoned := existing.abandoned
				existing.mu.Unlock()
				if !abandoned {
					shP.mu.Unlock()
					break
				}
				delete(shP.inFlight, kP)
			}
			shP.inFlight[kP] = f
			shP.prefetchInFlight[kP] = struct{}{}
			shP.mu.Unlock()
			claimedPages++
		}

		_, finalBytes, finalPages, _ := c.resolveExtentBounds(startPage, claimedPages, fileSizeArg)
		if finalBytes < byteLen {
			c.refundBudgetBytes(byteLen-finalBytes, false)
		}
		f.pageCount = finalPages
		f.byteLen = finalBytes
		f.budgetHeld = finalBytes
		f.fgSlotHeld = false
		c.launchExtentFlight(flightCtx, f, fileSizeArg, func(loadCtx context.Context, startOff, reqLen, pCount int64) ([][]byte, error) {
			return c.loadRangeExtent(loadCtx, backend, relPath, startOff, reqLen, pCount)
		})

		c.prefetches.Add(1)
		go func(fl *extentFlight, sPage, pCount int64) {
			defer c.wg.Done()
			defer func() {
				for i := int64(0); i < pCount; i++ {
					k := makeBlockKey(assetID, mediaRevision, relPath, sPage+i)
					sh := &c.shards[blockShardIndex(k)]
					sh.mu.Lock()
					delete(sh.prefetchInFlight, k)
					sh.mu.Unlock()
				}
				<-c.prefetchSem
			}()
			<-fl.done
		}(f, startPage, finalPages)
	}
}

// BlockCachedReaderAt serves random-access and sequential reads out of a shared
// BlockReadAheadCache, coalescing overlapping cold reads into adaptive extents.
type BlockCachedReaderAt struct {
	ctx                 context.Context
	cache               *BlockReadAheadCache
	backend             storage.Backend
	assetID             int64
	mediaRevision       int32
	relPath             string
	size                int64
	lazySize            atomic.Int64
	useLazyOpenReaderAt bool
	hasRangeHint        bool
	rangeStart          int64
	rangeEnd            int64
	forceSequential     bool
	noPromote           bool
	lastBlock           atomic.Pointer[blockHint]
	closedAtom          atomic.Bool

	mu         sync.Mutex
	closed     bool
	lazyRA     storage.ReaderAtCloser
	lazyActive int
}

var (
	_ io.ReaderAt       = (*BlockCachedReaderAt)(nil)
	_ io.Closer         = (*BlockCachedReaderAt)(nil)
	_ cmaf.SpanReaderAt = (*BlockCachedReaderAt)(nil)
)

func (r *BlockCachedReaderAt) fileSize() int64 {
	if r.size > 0 {
		return r.size
	}
	return r.lazySize.Load()
}

func (r *BlockCachedReaderAt) setRangeHint(start, end int64, sequential bool) {
	if r == nil {
		return
	}
	r.hasRangeHint = end > start
	r.rangeStart = start
	r.rangeEnd = end
	r.forceSequential = sequential
}

func (r *BlockCachedReaderAt) setNoPromote(noPromote bool) {
	if r == nil {
		return
	}
	r.noPromote = noPromote
}

func (r *BlockCachedReaderAt) acquireLazyReaderAt(ctx context.Context) (storage.ReaderAtCloser, func(), error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, errBlockReaderClosed
	}
	if r.lazyRA != nil {
		ra := r.lazyRA
		r.lazyActive++
		r.mu.Unlock()
		return ra, r.releaseLazyReaderAt, nil
	}
	r.mu.Unlock()

	ra, sz, err := r.backend.OpenReaderAt(ctx, r.relPath)
	if err != nil {
		return nil, nil, mapStorageError(err)
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = ra.Close()
		return nil, nil, errBlockReaderClosed
	}
	if r.lazyRA != nil {
		existing := r.lazyRA
		r.lazyActive++
		r.mu.Unlock()
		_ = ra.Close()
		return existing, r.releaseLazyReaderAt, nil
	}
	r.lazyRA = ra
	r.lazyActive++
	if r.size <= 0 && sz > 0 {
		r.lazySize.Store(sz)
	}
	r.mu.Unlock()
	return ra, r.releaseLazyReaderAt, nil
}

func (r *BlockCachedReaderAt) releaseLazyReaderAt() {
	r.mu.Lock()
	r.lazyActive--
	var toClose storage.ReaderAtCloser
	if r.closed && r.lazyActive == 0 && r.lazyRA != nil {
		toClose = r.lazyRA
		r.lazyRA = nil
	}
	r.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

func (r *BlockCachedReaderAt) loadLazyOrRangeExtent(loadCtx context.Context, startOff, byteLen, pageCount int64) ([][]byte, error) {
	if err := loadCtx.Err(); err != nil {
		return nil, err
	}
	ra, release, err := r.acquireLazyReaderAt(loadCtx)
	if err != nil {
		if errors.Is(err, errBlockReaderClosed) && loadCtx.Err() == nil {
			// Leader closed after cancelling while another coalesced waiter
			// still needs this extent; fall back to OpenRange.
			return r.cache.loadRangeExtent(loadCtx, r.backend, r.relPath, startOff, byteLen, pageCount)
		}
		return nil, err
	}
	defer release()

	if err := loadCtx.Err(); err != nil {
		return nil, err
	}
	if pageCount <= 1 {
		buf := r.cache.acquirePageBuf(byteLen)
		n, readErr := ra.ReadAt(buf, startOff)
		if err := loadCtx.Err(); err != nil {
			r.cache.releasePageBuf(buf)
			return nil, err
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			r.cache.releasePageBuf(buf)
			return nil, readErr
		}
		if n == 0 {
			r.cache.releasePageBuf(buf)
			return nil, nil
		}
		if n < len(buf) {
			trimmed := make([]byte, n)
			copy(trimmed, buf[:n])
			r.cache.releasePageBuf(buf)
			return [][]byte{trimmed}, nil
		}
		return [][]byte{buf}, nil
	}

	// Perform one ReadAt for the contiguous extent, then split into independent
	// page-sized slices so individual pages never pin multi-page backing arrays.
	tmp := make([]byte, byteLen)
	n, readErr := ra.ReadAt(tmp, startOff)
	if err := loadCtx.Err(); err != nil {
		return nil, err
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, readErr
	}
	if n == 0 {
		return nil, nil
	}
	ps := r.cache.pageSize
	pages := make([][]byte, 0, pageCount)
	for off := int64(0); off < int64(n); off += ps {
		chunkLen := min(ps, int64(n)-off)
		buf := r.cache.acquirePageBuf(chunkLen)
		copy(buf, tmp[off:off+chunkLen])
		pages = append(pages, buf)
	}
	return pages, nil
}

func (r *BlockCachedReaderAt) loadExtentAt(pageIdx, demandEndPage, consumedEndPage int64) (*blockCacheEntry, []*blockCacheEntry, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, nil, err
	}
	key := makeBlockKey(r.assetID, r.mediaRevision, r.relPath, pageIdx)
	if hint := r.lastBlock.Load(); hint != nil {
		if last := hint.current.Load(); last != nil && last.key == key {
			r.cache.shards[last.shardIdx].hits.Add(1)
			return last, nil, nil
		}
	}
	sz := r.fileSize()
	file := makeFileKey(r.assetID, r.mediaRevision, r.relPath)
	var loadFn extentLoadFunc
	if !r.useLazyOpenReaderAt {
		loadFn = func(loadCtx context.Context, startOff, byteLen, pageCount int64) ([][]byte, error) {
			return r.cache.loadRangeExtent(loadCtx, r.backend, r.relPath, startOff, byteLen, pageCount)
		}
	} else {
		loadFn = r.loadLazyOrRangeExtent
	}

	first, extra, err := r.cache.getOrLoadExtent(
		r.ctx,
		file,
		pageIdx,
		demandEndPage,
		consumedEndPage,
		sz,
		r.forceSequential,
		!r.noPromote,
		loadFn,
	)
	if err != nil || first == nil {
		return nil, nil, err
	}
	if !r.closedAtom.Load() && first.hint != nil {
		r.lastBlock.Store(first.hint)
	}
	return first, extra, nil
}

func (r *BlockCachedReaderAt) demandPagesFor(off, want, sz int64) (demandEndPage, consumedEndPage int64) {
	ps := r.cache.pageSize
	callEnd := off + want
	consumedEndPage = (callEnd-1)/ps + 1
	demandEnd := callEnd
	if r.hasRangeHint && off >= r.rangeStart && off < r.rangeEnd && r.rangeEnd > demandEnd {
		demandEnd = r.rangeEnd
	}
	if sz > 0 && demandEnd > sz {
		demandEnd = sz
	}
	if demandEnd <= off {
		demandEnd = callEnd
	}
	demandEndPage = (demandEnd-1)/ps + 1
	return demandEndPage, consumedEndPage
}

// ReadAt reads len(p) bytes starting at off from aligned cached pages.
func (r *BlockCachedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, errors.New("mediaplane: negative ReadAt offset")
	}
	sz := r.fileSize()
	if sz > 0 && off >= sz {
		return 0, io.EOF
	}

	want := int64(len(p))
	if sz > 0 && want > sz-off {
		want = sz - off
	}
	if off > math.MaxInt64-(want-1) {
		return 0, errors.New("mediaplane: ReadAt offset overflow")
	}

	demandEndPage, consumedEndPage := r.demandPagesFor(off, want, sz)
	ps := r.cache.pageSize
	var copied int64
	for copied < want {
		if err := r.ctx.Err(); err != nil {
			return int(copied), err
		}
		curOff := off + copied
		pageIdx := curOff / ps
		first, extra, err := r.loadExtentAt(pageIdx, demandEndPage, consumedEndPage)
		if err != nil {
			return int(copied), err
		}
		if first == nil {
			break
		}
		inPage := curOff % ps
		if inPage >= int64(len(first.data)) {
			break
		}
		n := copy(p[copied:want], first.data[inPage:])
		copied += int64(n)
		progressed := int64(n)
		if int64(len(first.data)) == ps {
			for _, ent := range extra {
				if copied >= want || ent == nil {
					break
				}
				pOff := (off + copied) % ps
				if pOff >= int64(len(ent.data)) {
					break
				}
				m := copy(p[copied:want], ent.data[pOff:])
				copied += int64(m)
				progressed += int64(m)
				if !r.closedAtom.Load() && ent.hint != nil {
					r.lastBlock.Store(ent.hint)
				}
				if int64(len(ent.data)) < ps {
					break
				}
			}
		}
		if progressed == 0 {
			break
		}
	}

	if copied < int64(len(p)) {
		return int(copied), io.EOF
	}
	return int(copied), nil
}

// ReadSpan implements cmaf.SpanReaderAt, returning a zero-copy sub-slice when
// [off, off+length) lies inside a single aligned page and assembling across
// cached pages otherwise.
func (r *BlockCachedReaderAt) ReadSpan(off, length int64) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if off < 0 {
		return nil, errors.New("mediaplane: negative ReadSpan offset")
	}
	sz := r.fileSize()
	if sz > 0 && off >= sz {
		return nil, io.EOF
	}

	want := length
	if sz > 0 && want > sz-off {
		want = sz - off
	}
	if off > math.MaxInt64-(want-1) {
		return nil, errors.New("mediaplane: ReadSpan offset overflow")
	}

	demandEndPage, consumedEndPage := r.demandPagesFor(off, want, sz)
	ps := r.cache.pageSize
	firstPage := off / ps
	lastPage := (off + (want - 1)) / ps

	firstEnt, firstExtra, err := r.loadExtentAt(firstPage, demandEndPage, consumedEndPage)
	if err != nil {
		return nil, err
	}
	if firstEnt == nil {
		return nil, io.EOF
	}
	firstData := firstEnt.data
	inPage := off % ps
	if inPage >= int64(len(firstData)) {
		return nil, io.EOF
	}
	if firstPage == lastPage {
		end := inPage + want
		if end > int64(len(firstData)) {
			return firstData[inPage:], io.EOF
		}
		if want < length {
			return firstData[inPage:end], io.EOF
		}
		return firstData[inPage:end], nil
	}

	// Allocate the multi-page assembly buffer only after the first extent
	// succeeds so cancelled seeks do not allocate multi-MiB buffers up front.
	buf := make([]byte, want)
	copied := int64(copy(buf, firstData[inPage:]))
	if copied < want && int64(len(firstData)) < ps {
		return buf[:copied], io.EOF
	}
	for _, ent := range firstExtra {
		if copied >= want || ent == nil {
			break
		}
		pOff := (off + copied) % ps
		if pOff >= int64(len(ent.data)) {
			return buf[:copied], io.EOF
		}
		n := copy(buf[copied:want], ent.data[pOff:])
		copied += int64(n)
		if !r.closedAtom.Load() && ent.hint != nil {
			r.lastBlock.Store(ent.hint)
		}
		if int64(len(ent.data)) < ps && copied < want {
			return buf[:copied], io.EOF
		}
	}

	for copied < want {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		curOff := off + copied
		pageIdx := curOff / ps
		first, extra, err := r.loadExtentAt(pageIdx, demandEndPage, consumedEndPage)
		if err != nil {
			return nil, err
		}
		if first == nil {
			break
		}
		pOff := curOff % ps
		if pOff >= int64(len(first.data)) {
			break
		}
		n := copy(buf[copied:want], first.data[pOff:])
		copied += int64(n)
		progressed := int64(n)
		if int64(len(first.data)) == ps {
			for _, ent := range extra {
				if copied >= want || ent == nil {
					break
				}
				eOff := (off + copied) % ps
				if eOff >= int64(len(ent.data)) {
					break
				}
				m := copy(buf[copied:want], ent.data[eOff:])
				copied += int64(m)
				progressed += int64(m)
				if !r.closedAtom.Load() && ent.hint != nil {
					r.lastBlock.Store(ent.hint)
				}
				if int64(len(ent.data)) < ps {
					break
				}
			}
		}
		if progressed == 0 {
			break
		}
	}
	if copied < length {
		return buf[:copied], io.EOF
	}
	return buf[:copied], nil
}

// Prefetch schedules bounded non-blocking background read-ahead for the aligned
// extents covering [offset, offset+length).
func (r *BlockCachedReaderAt) Prefetch(ctx context.Context, offset, length int64) {
	if r == nil || r.cache == nil {
		return
	}
	r.cache.PrefetchRange(ctx, r.assetID, r.mediaRevision, r.fileSize(), r.backend, r.relPath, offset, length)
}

// Close releases per-reader state (without evicting shared pages from cache).
func (r *BlockCachedReaderAt) Close() error {
	if r == nil {
		return nil
	}
	r.closedAtom.Store(true)
	r.lastBlock.Store(nil)
	r.mu.Lock()
	r.closed = true
	var ra storage.ReaderAtCloser
	if r.lazyActive == 0 {
		ra = r.lazyRA
		r.lazyRA = nil
	}
	r.mu.Unlock()
	if ra != nil {
		return ra.Close()
	}
	return nil
}
