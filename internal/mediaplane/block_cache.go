package mediaplane

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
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

	defaultBlockCachePageSize     int64 = 64 << 10 // 64 KiB unified cache page granularity
	defaultBlockLoadTimeout             = 30 * time.Second
	defaultBlockPrefetchWorkers         = 4
	maxPrefetchBlocksPerCall            = 4
	maxForegroundLoadsForPrefetch       = 2 * defaultBlockPrefetchWorkers
	maxCancelBufPoolEntries             = 16
	maxConsecutiveEmptyReads            = 100
	maxSeqTrackerFiles                  = 128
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

// A reader retains only this indirection between calls. Clearing it on
// eviction prevents thousands of slow readers from pinning one page each.
type blockHint struct {
	current atomic.Pointer[blockCacheEntry]
}

type blockCacheEntry struct {
	hint      *blockHint
	key       blockCacheKey
	data      []byte
	protected bool // protected by BlockReadAheadCache.mu
	consumed  bool // protected by BlockReadAheadCache.mu; true after first real read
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
	file        blockFileKey
	startPage   int64
	pageCount   int64
	byteLen     int64
	consumedEnd int64
	isPrefetch  bool

	done    chan struct{}
	cancel  context.CancelFunc
	waiters int // protected by BlockReadAheadCache.mu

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

// BlockReadAheadCache is a bounded, extent-coalesced segmented-LRU (SLRU) cache
// of aligned storage pages keyed by (assetID, mediaRevision, pageIndex).
// Concurrent video, audio, subtitle, and Direct Play readers over the same file
// share overlapping cold reads, adapt fetch extents smoothly between random
// probes and sequential streams without a fixed probe-size cliff, isolate hot
// reused working sets from one-shot cold scans, and enforce bounded foreground
// in-flight bytes and origin storage requests.
type BlockReadAheadCache struct {
	blockSize             int64
	pageSize              int64
	pagesPerBlock         int64
	maxBytes              int64
	protectedCap          int64
	maxInFlightBytes      int64
	maxForegroundRequests int
	fgPressureBytes       int64

	mu               sync.Mutex
	usedBytes        int64
	protectedBytes   int64
	items            map[blockCacheKey]*list.Element
	probation        *list.List
	protected        *list.List
	inFlight         map[blockCacheKey]*extentFlight
	prefetchInFlight map[blockCacheKey]struct{}

	inFlightBytes   int64
	fgInFlightBytes int64
	fgActiveReqs    int
	fgWaiters       int
	budgetChanged   chan struct{}

	seqItems map[blockFileKey]*list.Element
	seqLRU   *list.List
	seqStamp uint64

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
	hits                atomic.Uint64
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
	return &BlockReadAheadCache{
		blockSize:             blockSize,
		pageSize:              pageSize,
		pagesPerBlock:         pagesPerBlock,
		maxBytes:              maxBytes,
		protectedCap:          protectedCap,
		maxInFlightBytes:      maxInFlight,
		maxForegroundRequests: maxFGReqs,
		fgPressureBytes:       fgPressureBytes,
		items:                 make(map[blockCacheKey]*list.Element),
		probation:             list.New(),
		protected:             list.New(),
		inFlight:              make(map[blockCacheKey]*extentFlight),
		prefetchInFlight:      make(map[blockCacheKey]struct{}, defaultBlockPrefetchWorkers),
		seqItems:              make(map[blockFileKey]*list.Element),
		seqLRU:                list.New(),
		flights:               &extentFlightMetrics{},
		prefetchSem:           make(chan struct{}, defaultBlockPrefetchWorkers),
		cancelBufs:            make(chan []byte, poolCap),
		ctx:                   ctx,
		cancel:                cancel,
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
	c.mu.Lock()
	used := c.usedBytes
	prot := c.protectedBytes
	entries := len(c.items)
	inFlight := c.inFlightBytes
	fgReqs := c.fgActiveReqs
	fgWait := c.fgWaiters
	c.mu.Unlock()
	return BlockCacheStats{
		Hits:               c.hits.Load(),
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
		c.mu.Lock()
		c.closed.Store(true)
		c.notifyBudgetLocked()
		c.mu.Unlock()
		c.cancel()
		c.wg.Wait()
		c.drainCancelBufs()
		c.mu.Lock()
		c.usedBytes = 0
		c.protectedBytes = 0
		for _, el := range c.items {
			el.Value.(*blockCacheEntry).hint.current.Store(nil)
		}
		c.items = make(map[blockCacheKey]*list.Element)
		c.probation.Init()
		c.protected.Init()
		c.inFlight = make(map[blockCacheKey]*extentFlight)
		c.prefetchInFlight = make(map[blockCacheKey]struct{}, defaultBlockPrefetchWorkers)
		c.seqItems = make(map[blockFileKey]*list.Element)
		c.seqLRU.Init()
		c.mu.Unlock()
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
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		ent := el.Value.(*blockCacheEntry)
		c.touchLocked(el, ent, allowPromote)
		c.hits.Add(1)
		return ent, true
	}
	return nil, false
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
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return
	}
	c.putEntryLocked(&blockCacheEntry{key: key, data: data, consumed: true})
}

func (c *BlockReadAheadCache) touchLocked(el *list.Element, ent *blockCacheEntry, allowPromote bool) {
	if ent.protected {
		c.protected.MoveToFront(el)
		return
	}
	if !ent.consumed {
		// First real read of a speculatively prefetched or read-ahead page:
		// mark it consumed without promoting so one-shot sequential scans do
		// not pollute the protected hot working set.
		ent.consumed = true
		c.probation.MoveToFront(el)
		return
	}
	n := int64(len(ent.data))
	if !allowPromote || c.protectedCap <= 0 || n > c.protectedCap {
		c.probation.MoveToFront(el)
		return
	}
	c.probation.Remove(el)
	ent.protected = true
	newEl := c.protected.PushFront(ent)
	c.items[ent.key] = newEl
	c.protectedBytes += n
	c.demoteProtectedLocked()
}

func (c *BlockReadAheadCache) demoteProtectedLocked() {
	for c.protectedBytes > c.protectedCap && c.protected.Len() > 0 {
		tail := c.protected.Back()
		if tail == nil {
			break
		}
		dem := tail.Value.(*blockCacheEntry)
		c.protected.Remove(tail)
		c.protectedBytes -= int64(len(dem.data))
		dem.protected = false
		newEl := c.probation.PushFront(dem)
		c.items[dem.key] = newEl
	}
}

func (c *BlockReadAheadCache) putEntryLocked(ent *blockCacheEntry) {
	n := int64(len(ent.data))
	if n <= 0 || n > c.maxBytes || c.closed.Load() {
		return
	}
	ent.hint = &blockHint{}
	ent.hint.current.Store(ent)
	ent.protected = false
	if el, ok := c.items[ent.key]; ok {
		old := el.Value.(*blockCacheEntry)
		old.hint.current.Store(nil)
		oldLen := int64(len(old.data))
		c.usedBytes -= oldLen
		if old.protected {
			c.protected.Remove(el)
			c.protectedBytes -= oldLen
		} else {
			c.probation.Remove(el)
		}
	}
	el := c.probation.PushFront(ent)
	c.items[ent.key] = el
	c.usedBytes += n
	c.evictLocked()
}

func (c *BlockReadAheadCache) evictLocked() {
	for c.usedBytes > c.maxBytes {
		var victim *list.Element
		if c.probation.Len() > 0 {
			victim = c.probation.Back()
			c.probation.Remove(victim)
		} else if c.protected.Len() > 0 {
			victim = c.protected.Back()
			c.protected.Remove(victim)
		} else {
			break
		}
		ent := victim.Value.(*blockCacheEntry)
		ent.hint.current.Store(nil)
		n := int64(len(ent.data))
		c.usedBytes -= n
		if ent.protected {
			c.protectedBytes -= n
		}
		delete(c.items, ent.key)
		c.evictions.Add(1)
	}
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

func (c *BlockReadAheadCache) observeSeqLocked(file blockFileKey, firstPage, demandEnd int64) (streak int, cursorIdx int, state *fileSeqState) {
	el, ok := c.seqItems[file]
	if ok {
		c.seqLRU.MoveToFront(el)
		state = el.Value.(*fileSeqState)
	} else {
		state = &fileSeqState{file: file}
		el = c.seqLRU.PushFront(state)
		c.seqItems[file] = el
		for c.seqLRU.Len() > maxSeqTrackerFiles {
			tail := c.seqLRU.Back()
			if tail == nil {
				break
			}
			old := tail.Value.(*fileSeqState)
			delete(c.seqItems, old.file)
			c.seqLRU.Remove(tail)
		}
	}

	c.seqStamp++
	now := c.seqStamp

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
		return cur.streak, bestIdx, state
	}

	state.cursors[lruIdx] = seqCursor{
		endPage: demandEnd,
		streak:  0,
		stamp:   now,
	}
	return 0, lruIdx, state
}

func (c *BlockReadAheadCache) adaptiveTargetEndLocked(file blockFileKey, firstPage, demandEnd, fileSize int64, forceSequential bool) (targetEnd int64, updateCursor func(fetchedEnd int64)) {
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

	streak, idx, state := c.observeSeqLocked(file, firstPage, firstPage+demandPages)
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
		if fetchedEnd > state.cursors[idx].endPage {
			state.cursors[idx].endPage = fetchedEnd
		}
	}
}

func (c *BlockReadAheadCache) computeColdExtentEndLocked(file blockFileKey, startPage, targetEnd int64) int64 {
	if targetEnd <= startPage {
		return startPage + 1
	}
	if targetEnd-startPage > c.pagesPerBlock {
		targetEnd = startPage + c.pagesPerBlock
	}
	end := startPage + 1
	for end < targetEnd {
		k := makeBlockKey(file.assetID, file.mediaRev, file.relPath, end)
		if _, cached := c.items[k]; cached {
			break
		}
		if _, flying := c.inFlight[k]; flying {
			break
		}
		end++
	}
	return end
}

func (c *BlockReadAheadCache) removeFlightLocked(f *extentFlight) {
	for i := int64(0); i < f.pageCount; i++ {
		k := makeBlockKey(f.file.assetID, f.file.mediaRev, f.file.relPath, f.startPage+i)
		if c.inFlight[k] == f {
			delete(c.inFlight, k)
		}
	}
}

func (c *BlockReadAheadCache) releaseFlightBudgetLocked(f *extentFlight) {
	if f.budgetHeld > 0 {
		c.inFlightBytes -= f.budgetHeld
		if c.inFlightBytes < 0 {
			c.inFlightBytes = 0
		}
		c.inFlightBytesAtom.Store(c.inFlightBytes)
		if f.fgSlotHeld {
			c.fgInFlightBytes -= f.budgetHeld
			if c.fgInFlightBytes < 0 {
				c.fgInFlightBytes = 0
			}
			c.fgInFlightBytesAtom.Store(c.fgInFlightBytes)
		}
		f.budgetHeld = 0
	}
	if f.fgSlotHeld {
		c.fgActiveReqs--
		if c.fgActiveReqs < 0 {
			c.fgActiveReqs = 0
		}
		c.fgActiveReqsAtom.Store(int64(c.fgActiveReqs))
		f.fgSlotHeld = false
	}
	c.notifyBudgetLocked()
}

func (c *BlockReadAheadCache) startExtentFlightLocked(
	file blockFileKey,
	startPage, pageCount, byteLen, fileSize int64,
	isPrefetch bool,
	consumedEnd int64,
	load extentLoadFunc,
) *extentFlight {
	flightCtx, flightCancel := context.WithTimeout(c.ctx, defaultBlockLoadTimeout)
	f := &extentFlight{
		file:        file,
		startPage:   startPage,
		pageCount:   pageCount,
		byteLen:     byteLen,
		consumedEnd: consumedEnd,
		isPrefetch:  isPrefetch,
		done:        make(chan struct{}),
		cancel:      flightCancel,
		waiters:     1,
		budgetHeld:  byteLen,
		fgSlotHeld:  !isPrefetch,
	}
	for i := int64(0); i < pageCount; i++ {
		k := makeBlockKey(file.assetID, file.mediaRev, file.relPath, startPage+i)
		c.inFlight[k] = f
	}
	startOff := startPage * c.pageSize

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
			c.mu.Lock()
			if loadErr == nil && len(pages) > 0 && !c.closed.Load() && flightCtx.Err() == nil {
				entries = make([]*blockCacheEntry, len(pages))
				for i, p := range pages {
					if len(p) == 0 {
						continue
					}
					pIdx := f.startPage + int64(i)
					k := makeBlockKey(f.file.assetID, f.file.mediaRev, f.file.relPath, pIdx)
					ent := &blockCacheEntry{
						key:      k,
						data:     p,
						consumed: pIdx < f.consumedEnd,
					}
					c.putEntryLocked(ent)
					entries[i] = ent
				}
			} else if len(pages) > 0 {
				c.releasePageBufs(pages)
			}
			c.removeFlightLocked(f)
			c.releaseFlightBudgetLocked(f)
			c.mu.Unlock()

			f.entries = entries
			f.err = loadErr
			close(f.done)
			flightCancel()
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

	return f
}

func (c *BlockReadAheadCache) waitForFlight(ctx context.Context, f *extentFlight) ([]*blockCacheEntry, error) {
	select {
	case <-f.done:
		return f.entries, f.err
	case <-ctx.Done():
		c.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			c.removeFlightLocked(f)
			f.cancel()
		}
		c.mu.Unlock()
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

	c.mu.Lock()
	for {
		if err = ctx.Err(); err != nil {
			c.mu.Unlock()
			return nil, nil, err
		}
		if c.closed.Load() {
			c.mu.Unlock()
			return nil, nil, errBlockReaderClosed
		}
		if el, ok := c.items[firstKey]; ok {
			ent := el.Value.(*blockCacheEntry)
			c.touchLocked(el, ent, allowPromote)
			c.hits.Add(1)
			c.mu.Unlock()
			return ent, nil, nil
		}
		if existing, ok := c.inFlight[firstKey]; ok {
			existing.waiters++
			if consumedEnd > existing.consumedEnd {
				existing.consumedEnd = consumedEnd
			}
			c.flights.coalesced.Add(1)
			flight = existing
			c.mu.Unlock()
			break
		}

		// Compute adaptive target extent before checking budget.
		if demandEnd <= startPage {
			demandEnd = startPage + 1
		}
		demandPages := min(demandEnd-startPage, c.pagesPerBlock)
		minPages := demandPages
		if c.maxInFlightBytes < minPages*c.pageSize {
			minPages = max(int64(1), c.maxInFlightBytes/c.pageSize)
		}
		// Compute minimum required bytes for forward progress, stopping at any
		// cached or already-in-flight page so we never reserve or fetch overlaps.
		minColdEnd := c.computeColdExtentEndLocked(file, startPage, startPage+minPages)
		_, minBytes, minActualPages, ok := c.resolveExtentBounds(startPage, minColdEnd-startPage, fileSize)
		if !ok {
			c.mu.Unlock()
			return nil, nil, nil
		}

		availBytes := c.maxInFlightBytes - c.inFlightBytes
		if c.fgActiveReqs < c.maxForegroundRequests && availBytes >= minBytes {
			targetEnd, updateCursor := c.adaptiveTargetEndLocked(file, startPage, demandEnd, fileSize, forceSequential)
			coldEnd := c.computeColdExtentEndLocked(file, startPage, targetEnd)
			admitPages := coldEnd - startPage
			// Under foreground pressure, shed speculative read-ahead back to exact demand.
			if c.fgWaiters > 0 || c.fgInFlightBytes >= c.fgPressureBytes {
				admitPages = minActualPages
			}
			_, admitBytes, admitActualPages, ok := c.resolveExtentBounds(startPage, admitPages, fileSize)
			if !ok {
				c.mu.Unlock()
				return nil, nil, nil
			}
			if admitBytes > availBytes {
				fitPages := max(minActualPages, availBytes/c.pageSize)
				if fitPages > admitActualPages {
					fitPages = admitActualPages
				}
				_, admitBytes, admitActualPages, _ = c.resolveExtentBounds(startPage, fitPages, fileSize)
				if admitBytes > availBytes {
					admitActualPages = minActualPages
					admitBytes = minBytes
				}
			}
			if updateCursor != nil {
				updateCursor(startPage + admitActualPages)
			}

			c.fgActiveReqs++
			c.fgActiveReqsAtom.Store(int64(c.fgActiveReqs))
			c.inFlightBytes += admitBytes
			c.inFlightBytesAtom.Store(c.inFlightBytes)
			c.fgInFlightBytes += admitBytes
			c.fgInFlightBytesAtom.Store(c.fgInFlightBytes)

			flight = c.startExtentFlightLocked(file, startPage, admitActualPages, admitBytes, fileSize, false, consumedEnd, load)
			c.mu.Unlock()
			break
		}

		// Foreground storage requests or in-flight byte budget saturated: wait
		// until capacity frees up or ctx cancels, then re-check cache & inFlight.
		if c.budgetChanged == nil {
			c.budgetChanged = make(chan struct{})
		}
		waitCh := c.budgetChanged
		c.fgWaiters++
		c.fgWaitersAtom.Store(int64(c.fgWaiters))
		c.mu.Unlock()

		select {
		case <-ctx.Done():
			c.mu.Lock()
			c.fgWaiters--
			c.fgWaitersAtom.Store(int64(c.fgWaiters))
			c.mu.Unlock()
			return nil, nil, ctx.Err()
		case <-waitCh:
			c.mu.Lock()
			c.fgWaiters--
			c.fgWaitersAtom.Store(int64(c.fgWaiters))
		}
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

		// Serialize worker admission with Close: no positive Add after Wait.
		c.mu.Lock()
		if c.closed.Load() || c.fgWaiters > 0 {
			c.mu.Unlock()
			return
		}
		// Find the first cold page inside this aligned block window that is
		// neither cached, already in-flight (foreground or prefetch), nor queued.
		startPage := blkFirstPage
		for startPage < blkEndPage {
			k := makeBlockKey(assetID, mediaRevision, relPath, startPage)
			_, cached := c.items[k]
			_, flying := c.inFlight[k]
			_, dup := c.prefetchInFlight[k]
			if !cached && !flying && !dup {
				break
			}
			startPage++
		}
		if startPage >= blkEndPage {
			c.mu.Unlock()
			continue
		}
		coldEnd := startPage + 1
		for coldEnd < blkEndPage {
			k := makeBlockKey(assetID, mediaRevision, relPath, coldEnd)
			if _, cached := c.items[k]; cached {
				break
			}
			if _, flying := c.inFlight[k]; flying {
				break
			}
			if _, dup := c.prefetchInFlight[k]; dup {
				break
			}
			coldEnd++
		}
		fileSizeArg := size
		if fileSizeArg == math.MaxInt64 {
			fileSizeArg = 0
		}
		_, byteLen, actualPages, ok := c.resolveExtentBounds(startPage, coldEnd-startPage, fileSizeArg)
		if !ok {
			c.mu.Unlock()
			continue
		}
		if c.inFlightBytes+byteLen > prefetchLimit {
			c.mu.Unlock()
			return
		}
		select {
		case c.prefetchSem <- struct{}{}:
			for i := int64(0); i < actualPages; i++ {
				c.prefetchInFlight[makeBlockKey(assetID, mediaRevision, relPath, startPage+i)] = struct{}{}
			}
			c.inFlightBytes += byteLen
			c.inFlightBytesAtom.Store(c.inFlightBytes)
			c.wg.Add(1)
			f := c.startExtentFlightLocked(file, startPage, actualPages, byteLen, fileSizeArg, true, startPage, func(loadCtx context.Context, startOff, reqLen, pCount int64) ([][]byte, error) {
				return c.loadRangeExtent(loadCtx, backend, relPath, startOff, reqLen, pCount)
			})
			c.mu.Unlock()

			c.prefetches.Add(1)
			go func(fl *extentFlight, sPage, pCount int64) {
				defer c.wg.Done()
				defer func() {
					c.mu.Lock()
					for i := int64(0); i < pCount; i++ {
						delete(c.prefetchInFlight, makeBlockKey(assetID, mediaRevision, relPath, sPage+i))
					}
					c.mu.Unlock()
					<-c.prefetchSem
				}()
				<-fl.done
			}(f, startPage, actualPages)
		default:
			c.mu.Unlock()
			return
		}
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
			r.cache.hits.Add(1)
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
