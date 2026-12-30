package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	// DefaultBlockCacheBlockSize is the default max aligned read-ahead extent size (2 MiB).
	DefaultBlockCacheBlockSize int64 = 2 << 20
	// MaxBlockCacheBlockSize caps configurable max aligned read-ahead extent sizes at 8 MiB.
	MaxBlockCacheBlockSize int64 = 8 << 20
	// DefaultBlockCacheMaxBytes is the default total unified cache memory budget (128 MiB).
	DefaultBlockCacheMaxBytes int64 = 128 << 20
	// DefaultBlockCacheMaxInFlightBytes bounds total concurrent in-flight origin read bytes (32 MiB).
	DefaultBlockCacheMaxInFlightBytes int64 = 32 << 20
	// DefaultBlockCacheMaxForegroundRequests bounds concurrent foreground origin storage requests.
	DefaultBlockCacheMaxForegroundRequests = 16

	blockCacheShards                    = 64
	blockSeqShards                      = 16
	maxSeqFilesTotal                    = blockSeqShards * 16
	defaultBlockCachePageSize     int64 = 64 << 10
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
	blockFileKey
	blockIndex int64 // aligned page index (byteOffset / pageSize)
}

func (k blockCacheKey) fileKey() blockFileKey { return k.blockFileKey }

func (f blockFileKey) page(idx int64) blockCacheKey {
	return blockCacheKey{blockFileKey: f, blockIndex: idx}
}

func blockKeyHash(k blockCacheKey) uint64 {
	h := uint64(k.assetID)*0x9e3779b97f4a7c15 ^
		uint64(uint32(k.mediaRev))*0xbf58476d1ce4e5b9 ^
		uint64(k.blockIndex)*0x94d049bb133111eb
	for i := 0; i < len(k.relPath); i++ {
		h = (h ^ uint64(k.relPath[i])) * 0x100000001b3
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	return h ^ (h >> 27)
}

func makeFileKey(assetID int64, mediaRev int32, relPath string) blockFileKey {
	if assetID != 0 {
		relPath = ""
	}
	return blockFileKey{assetID: assetID, mediaRev: mediaRev, relPath: relPath}
}

func makeBlockKey(assetID int64, mediaRev int32, relPath string, blockIndex int64) blockCacheKey {
	return makeFileKey(assetID, mediaRev, relPath).page(blockIndex)
}

// A reader retains only this indirection between calls; clearing it on eviction
// prevents thousands of slow readers from pinning one page each.
type blockHint struct {
	current atomic.Pointer[blockCacheEntry]
}

type blockCacheEntry struct {
	hint     *blockHint
	key      blockCacheKey
	data     []byte
	consumed atomic.Bool // true after first real foreground read
}

// BlockCacheOptions configures BlockReadAheadCache sizing and in-flight limits.
type BlockCacheOptions struct {
	BlockSize             int64 // max aligned read-ahead extent size (default 2 MiB, max 8 MiB)
	MaxBytes              int64 // total unified cache byte budget (default 128 MiB)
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
	pageCount  int64
	byteLen    int64
	isPrefetch bool
	done       chan struct{}
	cancel     context.CancelFunc

	// mu is strictly ordered AFTER flightMu.
	mu          sync.Mutex
	waiters     int
	consumedEnd int64
	abandoned   bool

	budgetHeld int64
	fgSlotHeld bool
	entries    []*blockCacheEntry
	err        error
}

type seqCursor struct {
	endPage int64
	streak  int
	stamp   uint64
}

type fileSeqState struct {
	mu      sync.Mutex
	stamp   uint64
	cursors [maxSeqCursorsPerFile]seqCursor
}

// BlockReadAheadCache is a bounded, sharded, extent-coalesced page cache built
// on top of weighted cache.ShardedSIEVE with scan-resistant protection, adaptive
// sequential read-ahead, and bounded foreground in-flight byte/request budgets.
type BlockReadAheadCache struct {
	blockSize             int64
	pageSize              int64
	pagesPerBlock         int64
	maxBytes              int64
	maxInFlightBytes      int64
	maxForegroundRequests int
	fgPressureBytes       int64

	pages     *cache.ShardedSIEVE[blockCacheKey, *blockCacheEntry]
	seqStates *cache.ShardedSIEVE[blockFileKey, *fileSeqState]

	// Extent flight coalescing table (touched only on cache misses; lock order: flightMu -> pages.RLock -> f.mu).
	flightMu            sync.Mutex
	inFlight            map[blockCacheKey]*extentFlight
	prefetchInFlight    map[blockCacheKey]*extentFlight
	activePrefetches    map[blockFileKey]map[*extentFlight]struct{}
	activePrefetchCount atomic.Int32

	// Foreground admission and shutdown coordination (never nested with flightMu or pages).
	budgetMu        sync.Mutex
	budgetChanged   chan struct{}
	inFlightBytes   atomic.Int64
	fgInFlightBytes atomic.Int64
	fgActiveReqs    atomic.Int64
	fgWaiters       atomic.Int64

	flights       *extentFlightMetrics
	prefetchSem   chan struct{}
	cancelBufs    chan []byte
	extentBufPool sync.Pool

	ctx       context.Context
	cancel    context.CancelFunc
	closed    atomic.Bool
	closeOnce sync.Once
	wg        sync.WaitGroup

	fgLoading  atomic.Int64
	hintHits   atomic.Uint64
	misses     atomic.Uint64
	prefetches atomic.Uint64
}

// NewBlockReadAheadCache creates a BlockReadAheadCache with max aligned extent
// size (default 2 MiB, capped at 8 MiB) and total byte budget (default 128 MiB).
func NewBlockReadAheadCache(blockSize, maxBytes int64) *BlockReadAheadCache {
	return NewBlockReadAheadCacheWithOptions(BlockCacheOptions{BlockSize: blockSize, MaxBytes: maxBytes})
}

// NewBlockReadAheadCacheWithOptions creates a BlockReadAheadCache with explicit
// sizing and in-flight foreground byte/request limits.
func NewBlockReadAheadCacheWithOptions(opts BlockCacheOptions) *BlockReadAheadCache {
	blockSize := opts.BlockSize
	if blockSize <= 0 {
		blockSize = DefaultBlockCacheBlockSize
	}
	blockSize = min(blockSize, MaxBlockCacheBlockSize)

	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultBlockCacheMaxBytes
	}
	maxBytes = max(maxBytes, blockSize)

	pageSize := blockSize
	if blockSize > defaultBlockCachePageSize && blockSize%defaultBlockCachePageSize == 0 {
		pageSize = defaultBlockCachePageSize
	}

	var protectedCap int64
	switch {
	case maxBytes >= 4*pageSize:
		protectedCap = (maxBytes * 3) / 4
	case maxBytes >= 2*pageSize:
		protectedCap = maxBytes / 2
	}

	maxInFlight := opts.MaxInFlightBytes
	if maxInFlight <= 0 {
		maxInFlight = max(blockSize, min(DefaultBlockCacheMaxInFlightBytes, maxBytes))
	} else {
		maxInFlight = max(maxInFlight, pageSize)
	}
	maxFGReqs := opts.MaxForegroundRequests
	if maxFGReqs <= 0 {
		maxFGReqs = DefaultBlockCacheMaxForegroundRequests
	}

	poolCap := int(min(int64(maxCancelBufPoolEntries), max(int64(1), (maxBytes/pageSize)/2)))
	ctx, cancel := context.WithCancel(context.Background())
	return &BlockReadAheadCache{
		blockSize:             blockSize,
		pageSize:              pageSize,
		pagesPerBlock:         blockSize / pageSize,
		maxBytes:              maxBytes,
		maxInFlightBytes:      maxInFlight,
		maxForegroundRequests: maxFGReqs,
		fgPressureBytes:       max(pageSize, (maxInFlight*3)/4),
		pages: cache.NewWeightedShardedSIEVE(cache.WeightedConfig[blockCacheKey, *blockCacheEntry]{
			ShardCount:        blockCacheShards,
			MaxBytes:          maxBytes,
			ProtectedMaxBytes: protectedCap,
			Hash:              blockKeyHash,
			Weight: func(e *blockCacheEntry) int64 {
				if e == nil {
					return 0
				}
				return int64(len(e.data))
			},
			OnRemove: func(_ blockCacheKey, e *blockCacheEntry, _ bool) {
				if e != nil && e.hint != nil {
					e.hint.current.Store(nil)
				}
			},
		}),
		seqStates:        cache.NewShardedSIEVE[blockFileKey, *fileSeqState](blockSeqShards, maxSeqFilesTotal, nil),
		inFlight:         make(map[blockCacheKey]*extentFlight),
		prefetchInFlight: make(map[blockCacheKey]*extentFlight),
		activePrefetches: make(map[blockFileKey]map[*extentFlight]struct{}),
		flights:          &extentFlightMetrics{},
		prefetchSem:      make(chan struct{}, defaultBlockPrefetchWorkers),
		cancelBufs:       make(chan []byte, poolCap),
		ctx:              ctx,
		cancel:           cancel,
	}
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

func (c *BlockReadAheadCache) acquireExtentBuf(length int64) (*[]byte, []byte) {
	if length <= c.blockSize {
		if ptr, ok := c.extentBufPool.Get().(*[]byte); ok && ptr != nil && int64(cap(*ptr)) >= length {
			return ptr, (*ptr)[:length]
		}
		b := make([]byte, c.blockSize)
		return &b, b[:length]
	}
	b := make([]byte, length)
	return nil, b
}

func (c *BlockReadAheadCache) releaseExtentBuf(ptr *[]byte) {
	if ptr == nil || int64(cap(*ptr)) != c.blockSize || c.closed.Load() {
		return
	}
	c.extentBufPool.Put(ptr)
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

// IOPressure reports whether foreground origin I/O is currently under contention.
// Safe on a nil receiver; lock-free and allocation-free.
func (c *BlockReadAheadCache) IOPressure() bool {
	if c == nil {
		return false
	}
	return c.fgWaiters.Load() > 0 ||
		c.fgActiveReqs.Load() >= int64(c.maxForegroundRequests) ||
		c.fgInFlightBytes.Load() >= c.fgPressureBytes
}

// Stats returns a point-in-time snapshot of cache telemetry.
func (c *BlockReadAheadCache) Stats() BlockCacheStats {
	if c == nil {
		return BlockCacheStats{}
	}
	used := c.pages.UsedBytes()
	prot := c.pages.ProtectedBytes()
	return BlockCacheStats{
		Hits:               c.pages.Hits() + c.hintHits.Load(),
		Misses:             c.misses.Load(),
		Evictions:          c.pages.Evictions(),
		Prefetches:         c.prefetches.Load(),
		CoalescedReads:     uint64(c.flights.Coalesced()),
		UsedBytes:          used,
		ProtectedBytes:     prot,
		ProbationBytes:     used - prot,
		InFlightBytes:      c.inFlightBytes.Load(),
		ForegroundInFlight: int(c.fgActiveReqs.Load()),
		ForegroundWaiters:  int(c.fgWaiters.Load()),
		Entries:            c.pages.Len(),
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
		c.pages.Clear()
		c.seqStates.Clear()
		c.flightMu.Lock()
		clear(c.inFlight)
		clear(c.prefetchInFlight)
		clear(c.activePrefetches)
		c.activePrefetchCount.Store(0)
		c.flightMu.Unlock()
	})
	return nil
}

func newBlockEntry(key blockCacheKey, data []byte, consumed bool) *blockCacheEntry {
	ent := &blockCacheEntry{hint: &blockHint{}, key: key, data: data}
	ent.consumed.Store(consumed)
	ent.hint.current.Store(ent)
	return ent
}

func (c *BlockReadAheadCache) getEntryWithPromotion(key blockCacheKey, allowPromote bool) (*blockCacheEntry, bool) {
	return c.pages.GetTouch(key, 0, func(e *blockCacheEntry) bool {
		if !e.consumed.Load() {
			e.consumed.Store(true)
			return false
		}
		return allowPromote
	})
}

func (c *BlockReadAheadCache) get(key blockCacheKey) ([]byte, bool) {
	if ent, ok := c.getEntryWithPromotion(key, true); ok {
		return ent.data, true
	}
	return nil, false
}

func (c *BlockReadAheadCache) put(key blockCacheKey, data []byte) {
	if n := int64(len(data)); n > 0 && n <= c.maxBytes && !c.closed.Load() {
		c.pages.Put(key, newBlockEntry(key, data, true), 0)
	}
}

func (c *BlockReadAheadCache) resolveExtentBounds(startPage, pageCount, fileSize int64) (startOff, byteLen, actualPages int64, ok bool) {
	if startPage < 0 || pageCount <= 0 || startPage > math.MaxInt64/c.pageSize {
		return 0, 0, 0, false
	}
	startOff = startPage * c.pageSize
	if fileSize > 0 && startOff >= fileSize {
		return 0, 0, 0, false
	}
	maxLen := math.MaxInt64 - startOff
	if fileSize > 0 {
		maxLen = min(maxLen, fileSize-startOff)
	}
	if maxLen <= 0 {
		return 0, 0, 0, false
	}
	wantLen := min(min(pageCount, c.pagesPerBlock)*c.pageSize, maxLen)
	actualPages = (wantLen + c.pageSize - 1) / c.pageSize
	return startOff, wantLen, actualPages, actualPages > 0 && wantLen > 0
}

func (c *BlockReadAheadCache) adaptiveTargetEnd(file blockFileKey, firstPage, demandEnd, fileSize int64, forceSequential bool) (int64, func(int64)) {
	demandPages := min(max(demandEnd, firstPage+1)-firstPage, c.pagesPerBlock)
	if c.pagesPerBlock <= 1 || fileSize <= 0 {
		return firstPage + demandPages, nil
	}
	if forceSequential {
		blockEnd := ((firstPage / c.pagesPerBlock) + 1) * c.pagesPerBlock
		return firstPage + min(c.pagesPerBlock, max(demandPages, blockEnd-firstPage)), nil
	}

	st, ok := c.seqStates.Get(file, 0)
	if !ok {
		st = &fileSeqState{}
		c.seqStates.Put(file, st, 0)
	}
	st.mu.Lock()
	st.stamp++
	now := st.stamp
	bestIdx, bestDist := -1, int64(math.MaxInt64)
	lruIdx, lruStamp := 0, uint64(math.MaxUint64)
	for i := range st.cursors {
		cur := &st.cursors[i]
		if cur.stamp < lruStamp {
			lruStamp, lruIdx = cur.stamp, i
		}
		if cur.stamp != 0 && firstPage >= cur.endPage-1 && firstPage <= cur.endPage+2 {
			d := firstPage - cur.endPage
			if d < 0 {
				d = -d
			}
			if d < bestDist {
				bestDist, bestIdx = d, i
			}
		}
	}
	var streak, idx int
	if bestIdx >= 0 {
		cur := &st.cursors[bestIdx]
		cur.streak = min(cur.streak+1, 8)
		cur.endPage = max(cur.endPage, firstPage+demandPages)
		cur.stamp = now
		streak, idx = cur.streak, bestIdx
	} else {
		st.cursors[lruIdx] = seqCursor{endPage: firstPage + demandPages, stamp: now}
		idx = lruIdx
	}
	st.mu.Unlock()

	targetPages := demandPages
	switch {
	case streak <= 1:
	case streak == 2:
		targetPages = max(demandPages, max(int64(8), demandPages*2))
	case streak == 3:
		targetPages = max(demandPages, max(int64(16), demandPages*2))
	default:
		targetPages = c.pagesPerBlock
	}
	return firstPage + min(targetPages, c.pagesPerBlock), func(fetchedEnd int64) {
		st.mu.Lock()
		st.cursors[idx].endPage = max(st.cursors[idx].endPage, fetchedEnd)
		st.mu.Unlock()
	}
}

func (c *BlockReadAheadCache) isPageHotOrFlyingLocked(k blockCacheKey, checkPrefetch bool) bool {
	if _, cached := c.pages.Peek(k, 0); cached {
		return true
	}
	if existing, flying := c.inFlight[k]; flying {
		existing.mu.Lock()
		abandoned := existing.abandoned
		existing.mu.Unlock()
		if !abandoned {
			return true
		}
		delete(c.inFlight, k)
	}
	if checkPrefetch {
		if existing, dup := c.prefetchInFlight[k]; dup {
			existing.mu.Lock()
			abandoned := existing.abandoned
			existing.mu.Unlock()
			if !abandoned {
				return true
			}
			delete(c.prefetchInFlight, k)
		}
	}
	return false
}

// scanColdWindow finds the first cold page >= startPage (when skipLeadingHot is
// true) and extends up to targetEnd stopping before any cached or in-flight page.
func (c *BlockReadAheadCache) scanColdWindow(file blockFileKey, startPage, targetEnd int64, checkPrefetch, skipLeadingHot bool) (coldStart, coldEnd int64) {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	coldStart = startPage
	if skipLeadingHot {
		for coldStart < targetEnd && c.isPageHotOrFlyingLocked(file.page(coldStart), checkPrefetch) {
			coldStart++
		}
		if coldStart >= targetEnd {
			return coldStart, coldStart
		}
	}
	limit := min(targetEnd, coldStart+c.pagesPerBlock)
	coldEnd = coldStart + 1
	for coldEnd < limit && !c.isPageHotOrFlyingLocked(file.page(coldEnd), checkPrefetch) {
		coldEnd++
	}
	return coldStart, coldEnd
}

func (c *BlockReadAheadCache) removeFlight(f *extentFlight) {
	c.flightMu.Lock()
	for i := int64(0); i < f.pageCount; i++ {
		k := f.file.page(f.startPage + i)
		if c.inFlight[k] == f {
			delete(c.inFlight, k)
		}
		if f.isPrefetch && c.prefetchInFlight[k] == f {
			delete(c.prefetchInFlight, k)
		}
	}
	if f.isPrefetch {
		if flights := c.activePrefetches[f.file]; flights != nil {
			if _, exists := flights[f]; exists {
				delete(flights, f)
				c.activePrefetchCount.Add(-1)
				if len(flights) == 0 {
					delete(c.activePrefetches, f.file)
				}
			}
		}
	}
	c.flightMu.Unlock()
}

// CancelPrefetches cancels active speculative prefetch flights for the asset
// whose foreground waiter count is zero. Flights already joined by a foreground
// reader are left running.
func (c *BlockReadAheadCache) CancelPrefetches(assetID int64, mediaRevision int32, relPath string) int {
	if c == nil || c.activePrefetchCount.Load() == 0 {
		return 0
	}
	return c.cancelFilePrefetchesOutside(makeFileKey(assetID, mediaRevision, relPath), -1, -1)
}

// cancelFilePrefetchesOutside cancels unjoined active prefetch flights for file
// whose page range is non-adjacent to [keepStart, keepEnd). When keepStart < 0,
// all unjoined active prefetch flights for file are canceled.
func (c *BlockReadAheadCache) cancelFilePrefetchesOutside(file blockFileKey, keepStart, keepEnd int64) int {
	if c == nil || c.activePrefetchCount.Load() == 0 {
		return 0
	}
	var toCancel []*extentFlight
	c.flightMu.Lock()
	flights := c.activePrefetches[file]
	for f := range flights {
		if keepStart >= 0 && keepEnd > keepStart {
			fEnd := f.startPage + max(f.pageCount, int64(1))
			beforeKeep := keepStart > fEnd && keepStart-fEnd >= c.pagesPerBlock
			afterKeep := f.startPage > keepEnd && f.startPage-keepEnd >= c.pagesPerBlock
			if !beforeKeep && !afterKeep {
				continue
			}
		}
		f.mu.Lock()
		shouldCancel := !f.abandoned && f.waiters == 0
		if shouldCancel {
			f.abandoned = true
		}
		f.mu.Unlock()
		if !shouldCancel {
			continue
		}
		for i := int64(0); i < f.pageCount; i++ {
			k := f.file.page(f.startPage + i)
			if c.inFlight[k] == f {
				delete(c.inFlight, k)
			}
			if c.prefetchInFlight[k] == f {
				delete(c.prefetchInFlight, k)
			}
		}
		delete(flights, f)
		c.activePrefetchCount.Add(-1)
		toCancel = append(toCancel, f)
	}
	if len(flights) == 0 && flights != nil {
		delete(c.activePrefetches, file)
	}
	c.flightMu.Unlock()

	for _, f := range toCancel {
		f.cancel()
	}
	return len(toCancel)
}

func (c *BlockReadAheadCache) adjustBudgetLocked(deltaBytes int64, fgSlot bool, deltaFGReqs int64) {
	if deltaBytes != 0 {
		c.inFlightBytes.Store(max(int64(0), c.inFlightBytes.Load()+deltaBytes))
		if fgSlot {
			c.fgInFlightBytes.Store(max(int64(0), c.fgInFlightBytes.Load()+deltaBytes))
		}
	}
	if deltaFGReqs != 0 {
		c.fgActiveReqs.Store(max(int64(0), c.fgActiveReqs.Load()+deltaFGReqs))
	}
}

func (c *BlockReadAheadCache) releaseBudget(bytes int64, fgSlot, releaseSlot bool) {
	if bytes <= 0 && !releaseSlot {
		return
	}
	c.budgetMu.Lock()
	var deltaReqs int64
	if releaseSlot && fgSlot {
		deltaReqs = -1
	}
	c.adjustBudgetLocked(-bytes, fgSlot, deltaReqs)
	c.notifyBudgetLocked()
	c.budgetMu.Unlock()
}

func (c *BlockReadAheadCache) startExtentFlight(
	flightCtx context.Context,
	f *extentFlight,
	claimedPages, fileSize, reservedBytes int64,
	fgSlot bool,
	updateCursor func(int64),
	load extentLoadFunc,
) int64 {
	_, finalBytes, finalPages, _ := c.resolveExtentBounds(f.startPage, claimedPages, fileSize)
	if finalBytes < reservedBytes {
		c.releaseBudget(reservedBytes-finalBytes, fgSlot, false)
	}
	if updateCursor != nil {
		updateCursor(f.startPage + finalPages)
	}
	f.byteLen, f.budgetHeld, f.fgSlotHeld = finalBytes, finalBytes, fgSlot
	c.launchExtentFlight(flightCtx, f, fileSize, load)
	return finalPages
}

func (c *BlockReadAheadCache) launchExtentFlight(flightCtx context.Context, f *extentFlight, fileSize int64, load extentLoadFunc) {
	startOff, byteLen, pageCount := f.startPage*c.pageSize, f.byteLen, f.pageCount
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
					if len(p) == 0 {
						continue
					}
					pIdx := f.startPage + int64(i)
					k := f.file.page(pIdx)
					ent := newBlockEntry(k, p, pIdx < consumedEnd)
					if int64(len(p)) <= c.maxBytes && !c.closed.Load() {
						c.pages.Put(k, ent, 0)
					}
					entries[i] = ent
				}
			} else if len(pages) > 0 {
				c.releasePageBufs(pages)
			}
			c.removeFlight(f)
			c.releaseBudget(f.budgetHeld, f.fgSlotHeld, f.fgSlotHeld)
			f.budgetHeld, f.fgSlotHeld = 0, false
			f.entries, f.err = entries, loadErr
			close(f.done)
			f.cancel()
		}()

		if err := flightCtx.Err(); err != nil {
			loadErr = err
			return
		}
		c.misses.Add(1)
		pages, loadErr = load(flightCtx, startOff, byteLen, pageCount)
		if loadErr != nil || flightCtx.Err() != nil {
			if loadErr == nil {
				loadErr = flightCtx.Err()
			}
			c.releasePageBufs(pages)
			pages = nil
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
		shouldCancel := !f.abandoned && f.waiters == 0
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
	var total, empty int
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
			if empty++; empty >= maxConsecutiveEmptyReads {
				return total, io.ErrNoProgress
			}
			continue
		}
		empty = 0
	}
	return total, nil
}

func (c *BlockReadAheadCache) loadRangeExtent(loadCtx context.Context, backend storage.Backend, relPath string, startOff, byteLen, pageCount int64) ([][]byte, error) {
	if err := loadCtx.Err(); err != nil {
		return nil, err
	}
	rc, err := backend.OpenRange(loadCtx, relPath, startOff, byteLen)
	if err != nil {
		return nil, mapStorageError(err)
	}
	stopCancel := context.AfterFunc(loadCtx, func() { _ = rc.Close() })
	defer func() {
		if stopCancel() {
			_ = rc.Close()
		}
	}()

	pages := make([][]byte, 0, pageCount)
	for readTotal := int64(0); int64(len(pages)) < pageCount && readTotal < byteLen; {
		buf := c.acquirePageBuf(min(c.pageSize, byteLen-readTotal))
		n, readErr := readFullContext(loadCtx, rc, buf)
		if cerr := loadCtx.Err(); cerr != nil {
			c.releasePageBuf(buf)
			c.releasePageBufs(pages)
			return nil, cerr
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
			trimmed := make([]byte, n)
			copy(trimmed, buf[:n])
			c.releasePageBuf(buf)
			pages = append(pages, trimmed)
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
	ent, _, err := c.getOrLoadExtent(
		ctx, key.fileKey(), key.blockIndex, key.blockIndex+1, key.blockIndex+1, fileSize, false, true,
		func(loadCtx context.Context, startOff, byteLen, _ int64) ([][]byte, error) {
			data, err := load(loadCtx, startOff, byteLen)
			if err != nil || len(data) == 0 {
				return nil, err
			}
			return [][]byte{data}, nil
		},
	)
	if err != nil || ent == nil {
		return nil, err
	}
	return ent.data, nil
}

// claimExtent atomically checks for a cache hit / active flight on startPage;
// if createMaxPages > 0 and cold, it also claims up to createMaxPages contiguous
// cold pages under the same flightMu critical section.
func (c *BlockReadAheadCache) claimExtent(
	file blockFileKey,
	startPage, createMaxPages, consumedEnd int64,
	isPrefetch, allowPromote bool,
) (hit *blockCacheEntry, joined, created *extentFlight, flightCtx context.Context, claimedPages int64, closed bool) {
	firstKey := file.page(startPage)
	c.flightMu.Lock()
	defer c.flightMu.Unlock()

	if c.closed.Load() {
		return nil, nil, nil, nil, 0, true
	}
	if existing, flying := c.inFlight[firstKey]; flying {
		existing.mu.Lock()
		abandoned := existing.abandoned
		if !abandoned && !isPrefetch {
			existing.waiters++
			existing.consumedEnd = max(existing.consumedEnd, consumedEnd)
		}
		existing.mu.Unlock()
		if !abandoned {
			if !isPrefetch {
				c.flights.coalesced.Add(1)
			}
			return nil, existing, nil, nil, 0, false
		}
		delete(c.inFlight, firstKey)
	}
	if isPrefetch {
		if existing, dup := c.prefetchInFlight[firstKey]; dup {
			existing.mu.Lock()
			abandoned := existing.abandoned
			existing.mu.Unlock()
			if !abandoned {
				return nil, nil, nil, nil, 0, false
			}
			delete(c.prefetchInFlight, firstKey)
		}
		if _, cached := c.pages.Peek(firstKey, 0); cached {
			return nil, nil, nil, nil, 0, false
		}
	} else if h, exists := c.getEntryWithPromotion(firstKey, allowPromote); exists {
		return h, nil, nil, nil, 0, false
	}
	if createMaxPages <= 0 {
		return nil, nil, nil, nil, 0, false
	}

	var flightCancel context.CancelFunc
	flightCtx, flightCancel = context.WithTimeout(c.ctx, defaultBlockLoadTimeout)
	initialWaiters := 1
	if isPrefetch {
		initialWaiters = 0
	}
	created = &extentFlight{
		file: file, startPage: startPage, consumedEnd: consumedEnd,
		isPrefetch: isPrefetch, done: make(chan struct{}), cancel: flightCancel, waiters: initialWaiters,
	}
	for p := startPage; p < startPage+createMaxPages; p++ {
		kP := file.page(p)
		if p > startPage && c.isPageHotOrFlyingLocked(kP, isPrefetch) {
			break
		}
		c.inFlight[kP] = created
		if isPrefetch {
			c.prefetchInFlight[kP] = created
		}
		claimedPages++
	}
	created.pageCount = claimedPages
	if isPrefetch {
		if c.activePrefetches[file] == nil {
			c.activePrefetches[file] = make(map[*extentFlight]struct{})
		}
		c.activePrefetches[file][created] = struct{}{}
		c.activePrefetchCount.Add(1)
	}
	return nil, nil, created, flightCtx, claimedPages, false
}

func (c *BlockReadAheadCache) getOrLoadExtent(
	ctx context.Context,
	file blockFileKey,
	startPage, demandEnd, consumedEnd, fileSize int64,
	forceSequential, allowPromote bool,
	load extentLoadFunc,
) (*blockCacheEntry, []*blockCacheEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if ent, ok := c.getEntryWithPromotion(file.page(startPage), allowPromote); ok {
		return ent, nil, nil
	}

	c.fgLoading.Add(1)
	defer c.fgLoading.Add(-1)

	// Cancel any obsolete unjoined speculative prefetches for the same file when
	// a foreground miss jumps to a non-adjacent offset (seek preemption).
	c.cancelFilePrefetchesOutside(file, startPage, max(demandEnd, startPage+1))

	var flight *extentFlight
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if ent, joined, _, _, _, closed := c.claimExtent(file, startPage, 0, consumedEnd, false, allowPromote); closed {
			return nil, nil, errBlockReaderClosed
		} else if ent != nil {
			return ent, nil, nil
		} else if joined != nil {
			flight = joined
			break
		}

		demandEnd = max(demandEnd, startPage+1)
		minPages := min(demandEnd-startPage, c.pagesPerBlock)
		if c.maxInFlightBytes < minPages*c.pageSize {
			minPages = max(int64(1), c.maxInFlightBytes/c.pageSize)
		}
		_, minColdEnd := c.scanColdWindow(file, startPage, startPage+minPages, false, false)
		_, minBytes, minActualPages, ok := c.resolveExtentBounds(startPage, minColdEnd-startPage, fileSize)
		if !ok {
			return nil, nil, nil
		}

		c.budgetMu.Lock()
		if c.closed.Load() {
			c.budgetMu.Unlock()
			return nil, nil, errBlockReaderClosed
		}
		if c.fgActiveReqs.Load() >= int64(c.maxForegroundRequests) || c.maxInFlightBytes-c.inFlightBytes.Load() < minBytes {
			if c.budgetChanged == nil {
				c.budgetChanged = make(chan struct{})
			}
			waitCh := c.budgetChanged
			c.fgWaiters.Add(1)
			c.budgetMu.Unlock()
			var waitErr error
			select {
			case <-ctx.Done():
				waitErr = ctx.Err()
			case <-waitCh:
			}
			c.budgetMu.Lock()
			c.fgWaiters.Add(-1)
			c.budgetMu.Unlock()
			if waitErr != nil {
				return nil, nil, waitErr
			}
			continue
		}
		underPressure := c.fgWaiters.Load() > 0 || c.fgInFlightBytes.Load() >= c.fgPressureBytes
		c.adjustBudgetLocked(minBytes, true, 1)
		c.budgetMu.Unlock()

		targetEnd, updateCursor := c.adaptiveTargetEnd(file, startPage, demandEnd, fileSize, forceSequential)
		admitActualPages, admitBytes := minActualPages, minBytes
		if !underPressure && targetEnd > startPage+minActualPages {
			_, coldEnd := c.scanColdWindow(file, startPage, targetEnd, false, false)
			if wantPages := coldEnd - startPage; wantPages > minActualPages {
				if _, wantBytes, wantActualPages, wantOK := c.resolveExtentBounds(startPage, wantPages, fileSize); wantOK && wantBytes > minBytes {
					c.budgetMu.Lock()
					extraAvail := max(int64(0), c.maxInFlightBytes-c.inFlightBytes.Load())
					if wantBytes-minBytes > extraAvail {
						fitPages := min(wantActualPages, max(minActualPages, (minBytes+extraAvail)/c.pageSize))
						_, wantBytes, wantActualPages, _ = c.resolveExtentBounds(startPage, fitPages, fileSize)
						if wantBytes-minBytes > extraAvail {
							wantActualPages, wantBytes = minActualPages, minBytes
						}
					}
					if extra := wantBytes - minBytes; extra > 0 {
						c.adjustBudgetLocked(extra, true, 0)
						admitBytes, admitActualPages = wantBytes, wantActualPages
					}
					c.budgetMu.Unlock()
				}
			}
		}

		hit, joined, created, flightCtx, claimedPages, closed := c.claimExtent(file, startPage, admitActualPages, consumedEnd, false, allowPromote)
		if closed || hit != nil || joined != nil {
			c.releaseBudget(admitBytes, true, true)
			if closed {
				return nil, nil, errBlockReaderClosed
			}
			if hit != nil {
				return hit, nil, nil
			}
			flight = joined
			break
		}
		c.startExtentFlight(flightCtx, created, claimedPages, fileSize, admitBytes, true, updateCursor, load)
		flight = created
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
	if int(idx)+1 < len(entries) {
		return entries[idx], entries[idx+1:], nil
	}
	return entries[idx], nil, nil
}

// WrapReaderAt returns a BlockCachedReaderAt over backend.OpenRange.
func (c *BlockReadAheadCache) WrapReaderAt(ctx context.Context, assetID int64, mediaRevision int32, size int64, backend storage.Backend, relPath string) *BlockCachedReaderAt {
	if ctx == nil {
		ctx = context.Background()
	}
	return &BlockCachedReaderAt{ctx: ctx, cache: c, backend: backend, file: makeFileKey(assetID, mediaRevision, relPath), relPath: relPath, size: size}
}

// WrapLazyReaderAt returns a BlockCachedReaderAt that lazily opens
// backend.OpenReaderAt on the first cache miss for non-HTTP/S3 backends.
func (c *BlockReadAheadCache) WrapLazyReaderAt(ctx context.Context, assetID int64, mediaRevision int32, size int64, backend storage.Backend, relPath string) *BlockCachedReaderAt {
	r := c.WrapReaderAt(ctx, assetID, mediaRevision, size, backend, relPath)
	switch backend.(type) {
	case *storage.S3Backend, *storage.WebDAVBackend:
	default:
		r.useLazyOpenReaderAt = true
	}
	return r
}

func (c *BlockReadAheadCache) prefetchBudgetLimit() int64 {
	return min(c.maxInFlightBytes, max(c.blockSize, c.maxInFlightBytes/2))
}

// PrefetchRange schedules non-blocking background read-ahead for aligned extents covering [offset, offset+length).
func (c *BlockReadAheadCache) PrefetchRange(ctx context.Context, assetID int64, mediaRevision int32, size int64, backend storage.Backend, relPath string, offset, length int64) {
	if c == nil || backend == nil || length <= 0 || offset < 0 || c.closed.Load() || (ctx != nil && ctx.Err() != nil) {
		return
	}
	if size <= 0 {
		size = math.MaxInt64
	}
	if offset >= size {
		return
	}
	maxBlocks := min(int64(maxPrefetchBlocksPerCall), max(int64(1), c.maxBytes/c.blockSize/2))
	length = min(min(length, size-offset), maxBlocks*c.blockSize-offset%c.blockSize)
	firstBlock, lastBlock := offset/c.blockSize, (offset+length-1)/c.blockSize
	file := makeFileKey(assetID, mediaRevision, relPath)
	maxPageIdx := math.MaxInt64 / c.pageSize
	if firstBlock <= maxPageIdx/c.pagesPerBlock {
		keepStart := firstBlock * c.pagesPerBlock
		keepEnd := maxPageIdx
		if lastBlock+1 <= maxPageIdx/c.pagesPerBlock {
			keepEnd = (lastBlock + 1) * c.pagesPerBlock
		}
		c.cancelFilePrefetchesOutside(file, keepStart, keepEnd)
	}
	if c.fgLoading.Load() >= maxForegroundLoadsForPrefetch || c.IOPressure() {
		return
	}
	prefetchLimit := c.prefetchBudgetLimit()

	for blk := firstBlock; blk <= lastBlock; blk++ {
		if c.fgLoading.Load() >= maxForegroundLoadsForPrefetch || c.IOPressure() {
			return
		}
		blkFirstPage := blk * c.pagesPerBlock
		if blkFirstPage > maxPageIdx {
			return
		}
		blkEndPage := min(blkFirstPage+c.pagesPerBlock, maxPageIdx)
		fileSizeArg := int64(0)
		if size != math.MaxInt64 {
			fileSizeArg = size
			maxPages := (size + c.pageSize - 1) / c.pageSize
			if blkFirstPage >= maxPages {
				return
			}
			blkEndPage = min(blkEndPage, maxPages)
		}

		startPage, coldEnd := c.scanColdWindow(file, blkFirstPage, blkEndPage, true, true)
		if startPage >= blkEndPage {
			continue
		}
		_, byteLen, actualPages, ok := c.resolveExtentBounds(startPage, coldEnd-startPage, fileSizeArg)
		if !ok {
			continue
		}

		c.budgetMu.Lock()
		if c.closed.Load() || c.fgWaiters.Load() > 0 || c.inFlightBytes.Load()+byteLen > prefetchLimit {
			c.budgetMu.Unlock()
			return
		}
		select {
		case c.prefetchSem <- struct{}{}:
			c.adjustBudgetLocked(byteLen, false, 0)
			c.wg.Add(1)
			c.budgetMu.Unlock()
		default:
			c.budgetMu.Unlock()
			return
		}

		_, _, created, flightCtx, claimedPages, closed := c.claimExtent(file, startPage, actualPages, startPage, true, false)
		if created == nil {
			c.releaseBudget(byteLen, false, false)
			<-c.prefetchSem
			c.wg.Done()
			if closed {
				return
			}
			continue
		}

		c.startExtentFlight(flightCtx, created, claimedPages, fileSizeArg, byteLen, false, nil, func(loadCtx context.Context, startOff, reqLen, pCount int64) ([][]byte, error) {
			return c.loadRangeExtent(loadCtx, backend, relPath, startOff, reqLen, pCount)
		})
		c.prefetches.Add(1)
		go func(fl *extentFlight) {
			defer c.wg.Done()
			defer func() {
				<-c.prefetchSem
			}()
			<-fl.done
		}(created)
	}
}

// BlockCachedReaderAt serves random-access and sequential reads out of a shared
// BlockReadAheadCache, coalescing overlapping cold reads into adaptive extents.
type BlockCachedReaderAt struct {
	ctx                 context.Context
	cache               *BlockReadAheadCache
	backend             storage.Backend
	file                blockFileKey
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
	_ io.ReaderAt = (*BlockCachedReaderAt)(nil)
	_ io.Closer   = (*BlockCachedReaderAt)(nil)
)

func (r *BlockCachedReaderAt) fileSize() int64 {
	if r.size > 0 {
		return r.size
	}
	return r.lazySize.Load()
}

func (r *BlockCachedReaderAt) setRangeHint(start, end int64, sequential bool) {
	if r != nil {
		r.hasRangeHint, r.rangeStart, r.rangeEnd, r.forceSequential = end > start, start, end, sequential
	}
}

func (r *BlockCachedReaderAt) setNoPromote(noPromote bool) {
	if r != nil {
		r.noPromote = noPromote
	}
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
	defer r.mu.Unlock()
	if r.closed {
		_ = ra.Close()
		return nil, nil, errBlockReaderClosed
	}
	if r.lazyRA != nil {
		_ = ra.Close()
		r.lazyActive++
		return r.lazyRA, r.releaseLazyReaderAt, nil
	}
	r.lazyRA = ra
	r.lazyActive++
	if r.size <= 0 && sz > 0 {
		r.lazySize.Store(sz)
	}
	return ra, r.releaseLazyReaderAt, nil
}

func (r *BlockCachedReaderAt) releaseLazyReaderAt() {
	r.mu.Lock()
	r.lazyActive--
	var toClose storage.ReaderAtCloser
	if r.closed && r.lazyActive == 0 {
		toClose, r.lazyRA = r.lazyRA, nil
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
			return r.cache.loadRangeExtent(loadCtx, r.backend, r.relPath, startOff, byteLen, pageCount)
		}
		return nil, err
	}
	defer release()

	var (
		buf, pooled []byte
		extPtr      *[]byte
	)
	if pageCount <= 1 {
		buf = r.cache.acquirePageBuf(byteLen)
		pooled = buf
		defer func() {
			if pooled != nil {
				r.cache.releasePageBuf(pooled)
			}
		}()
	} else {
		extPtr, buf = r.cache.acquireExtentBuf(byteLen)
		defer r.cache.releaseExtentBuf(extPtr)
	}
	n, readErr := ra.ReadAt(buf, startOff)
	if cerr := loadCtx.Err(); cerr != nil {
		return nil, cerr
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, readErr
	}
	if n == 0 {
		return nil, nil
	}
	if pageCount <= 1 {
		if n < len(buf) {
			trimmed := make([]byte, n)
			copy(trimmed, buf[:n])
			return [][]byte{trimmed}, nil
		}
		pooled = nil
		return [][]byte{buf}, nil
	}
	ps := r.cache.pageSize
	pages := make([][]byte, 0, pageCount)
	for off := int64(0); off < int64(n); off += ps {
		chunkLen := min(ps, int64(n)-off)
		p := r.cache.acquirePageBuf(chunkLen)
		copy(p, buf[off:off+chunkLen])
		pages = append(pages, p)
	}
	return pages, nil
}

func (r *BlockCachedReaderAt) loadExtentAt(ctx context.Context, pageIdx, demandEndPage, consumedEndPage int64) (*blockCacheEntry, []*blockCacheEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r.ctx != nil && r.ctx != ctx {
		if err := r.ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	key := r.file.page(pageIdx)
	if hint := r.lastBlock.Load(); hint != nil {
		if last := hint.current.Load(); last != nil && last.key == key {
			r.cache.hintHits.Add(1)
			return last, nil, nil
		}
	}
	if ent, ok := r.cache.getEntryWithPromotion(key, !r.noPromote); ok {
		if !r.closedAtom.Load() && ent.hint != nil {
			r.lastBlock.Store(ent.hint)
		}
		return ent, nil, nil
	}
	callCtx := ctx
	if r.ctx != nil && r.ctx != ctx {
		combined, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(r.ctx, cancel)
		defer func() {
			stop()
			cancel()
		}()
		callCtx = combined
	}
	loadFn := r.loadLazyOrRangeExtent
	if !r.useLazyOpenReaderAt {
		loadFn = func(loadCtx context.Context, startOff, byteLen, pageCount int64) ([][]byte, error) {
			return r.cache.loadRangeExtent(loadCtx, r.backend, r.relPath, startOff, byteLen, pageCount)
		}
	}
	first, extra, err := r.cache.getOrLoadExtent(
		callCtx, r.file,
		pageIdx, demandEndPage, consumedEndPage, r.fileSize(),
		r.forceSequential, !r.noPromote, loadFn,
	)
	if err != nil || first == nil {
		return nil, nil, err
	}
	if !r.closedAtom.Load() && first.hint != nil {
		r.lastBlock.Store(first.hint)
	}
	return first, extra, nil
}

func (r *BlockCachedReaderAt) validateRange(ctx context.Context, off, length int64, op string) (want, demandEndPage, consumedEndPage int64, err error) {
	if err = ctx.Err(); err != nil {
		return 0, 0, 0, err
	}
	if r.ctx != nil && r.ctx != ctx {
		if err = r.ctx.Err(); err != nil {
			return 0, 0, 0, err
		}
	}
	if off < 0 {
		return 0, 0, 0, errors.New("mediaplane: negative " + op + " offset")
	}
	sz := r.fileSize()
	if sz > 0 && off >= sz {
		return 0, 0, 0, io.EOF
	}
	want = length
	if sz > 0 {
		want = min(want, sz-off)
	}
	if off > math.MaxInt64-(want-1) {
		return 0, 0, 0, errors.New("mediaplane: " + op + " offset overflow")
	}
	ps := r.cache.pageSize
	callEnd := off + want
	consumedEndPage = (callEnd-1)/ps + 1
	demandEnd := callEnd
	if r.hasRangeHint && off >= r.rangeStart && off < r.rangeEnd && r.rangeEnd > demandEnd {
		demandEnd = r.rangeEnd
	}
	if sz > 0 {
		demandEnd = min(demandEnd, sz)
	}
	if demandEnd <= off {
		demandEnd = callEnd
	}
	return want, (demandEnd-1)/ps + 1, consumedEndPage, nil
}

func (r *BlockCachedReaderAt) copyExtentInto(dst []byte, off, copied, want int64, first *blockCacheEntry, extra []*blockCacheEntry) (int64, bool) {
	ps := r.cache.pageSize
	inPage := (off + copied) % ps
	if inPage >= int64(len(first.data)) {
		return copied, true
	}
	n := copy(dst[copied:want], first.data[inPage:])
	copied += int64(n)
	if int64(len(first.data)) < ps {
		return copied, true
	}
	for _, ent := range extra {
		if copied >= want || ent == nil {
			break
		}
		pOff := (off + copied) % ps
		if pOff >= int64(len(ent.data)) {
			return copied, true
		}
		copied += int64(copy(dst[copied:want], ent.data[pOff:]))
		if !r.closedAtom.Load() && ent.hint != nil {
			r.lastBlock.Store(ent.hint)
		}
		if int64(len(ent.data)) < ps {
			return copied, true
		}
	}
	return copied, n == 0
}

func (r *BlockCachedReaderAt) readPagesLoop(ctx context.Context, dst []byte, off, copied, want, demandEndPage, consumedEndPage int64) (int64, error) {
	ps := r.cache.pageSize
	for copied < want {
		if err := ctx.Err(); err != nil {
			return copied, err
		}
		first, extra, err := r.loadExtentAt(ctx, (off+copied)/ps, demandEndPage, consumedEndPage)
		if err != nil {
			return copied, err
		}
		if first == nil {
			break
		}
		var eof bool
		copied, eof = r.copyExtentInto(dst, off, copied, want, first, extra)
		if eof {
			break
		}
	}
	return copied, nil
}

// ReadAt reads len(p) bytes starting at off from aligned cached pages.
func (r *BlockCachedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return r.ReadAtContext(r.ctx, p, off)
}

// ReadAtContext reads len(p) bytes starting at off from aligned cached pages,
// canceling promptly if either ctx (e.g. per-request HTTP context) or the
// reader's lease context is canceled.
func (r *BlockCachedReaderAt) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if ctx == nil {
		ctx = r.ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	want, demandEndPage, consumedEndPage, err := r.validateRange(ctx, off, int64(len(p)), "ReadAt")
	if err != nil {
		return 0, err
	}
	copied, err := r.readPagesLoop(ctx, p, off, 0, want, demandEndPage, consumedEndPage)
	if err != nil {
		return int(copied), err
	}
	if copied < int64(len(p)) {
		return int(copied), io.EOF
	}
	return int(copied), nil
}

// ReadSpan returns a zero-copy sub-slice when [off, off+length) lies inside a
// single aligned page and assembles across cached pages otherwise.
func (r *BlockCachedReaderAt) ReadSpan(off, length int64) ([]byte, error) {
	return r.ReadSpanContext(r.ctx, off, length)
}

// ReadSpanContext returns a zero-copy sub-slice when [off, off+length) lies
// inside a single aligned page and assembles across cached pages otherwise,
// canceling promptly if either ctx or the reader's lease context is canceled.
func (r *BlockCachedReaderAt) ReadSpanContext(ctx context.Context, off, length int64) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = r.ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	want, demandEndPage, consumedEndPage, err := r.validateRange(ctx, off, length, "ReadSpan")
	if err != nil {
		return nil, err
	}
	ps := r.cache.pageSize
	firstPage, lastPage := off/ps, (off+want-1)/ps

	first, extra, err := r.loadExtentAt(ctx, firstPage, demandEndPage, consumedEndPage)
	if err != nil {
		return nil, err
	}
	if first == nil {
		return nil, io.EOF
	}
	inPage := off % ps
	if inPage >= int64(len(first.data)) {
		return nil, io.EOF
	}
	if firstPage == lastPage {
		end := inPage + want
		if end > int64(len(first.data)) {
			return first.data[inPage:], io.EOF
		}
		if want < length {
			return first.data[inPage:end], io.EOF
		}
		return first.data[inPage:end], nil
	}

	buf := make([]byte, want)
	copied, eof := r.copyExtentInto(buf, off, 0, want, first, extra)
	if !eof && copied < want {
		copied, err = r.readPagesLoop(ctx, buf, off, copied, want, demandEndPage, consumedEndPage)
		if err != nil {
			return nil, err
		}
	}
	if copied < length {
		return buf[:copied], io.EOF
	}
	return buf[:copied], nil
}

// Prefetch schedules bounded non-blocking background read-ahead for [offset, offset+length).
func (r *BlockCachedReaderAt) Prefetch(ctx context.Context, offset, length int64) {
	if r != nil && r.cache != nil {
		r.cache.PrefetchRange(ctx, r.file.assetID, r.file.mediaRev, r.fileSize(), r.backend, r.relPath, offset, length)
	}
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
		ra, r.lazyRA = r.lazyRA, nil
	}
	r.mu.Unlock()
	if ra != nil {
		return ra.Close()
	}
	return nil
}
