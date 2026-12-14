package mediaplane

import (
	"container/list"
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	// DefaultBlockCacheBlockSize is the default aligned read-ahead block size (2 MiB).
	DefaultBlockCacheBlockSize int64 = 2 << 20
	// MaxBlockCacheBlockSize caps configurable aligned block sizes at 8 MiB.
	MaxBlockCacheBlockSize int64 = 8 << 20
	// DefaultBlockCacheMaxBytes is the default total unified LRU memory budget (128 MiB).
	DefaultBlockCacheMaxBytes int64 = 128 << 20

	defaultBlockLoadTimeout       = 30 * time.Second
	defaultBlockPrefetchWorkers   = 4
	maxPrefetchBlocksPerCall      = 4
	maxForegroundLoadsForPrefetch = 2 * defaultBlockPrefetchWorkers
	maxCancelBufPoolEntries       = 4
	maxConsecutiveEmptyReads      = 100
)

var errBlockReaderClosed = errors.New("mediaplane: reader closed")

type blockCacheKey struct {
	assetID    int64
	mediaRev   int32
	relPath    string // populated only when assetID == 0 to avoid test collisions
	blockIndex int64
	// Nonzero only for small direct probes, where blockIndex is a byte offset.
	probeBytes int32
}

// A reader retains only this indirection between calls. Clearing it on
// eviction prevents thousands of slow readers from pinning one block each.
type blockHint struct {
	current atomic.Pointer[blockCacheEntry]
}

type blockCacheEntry struct {
	hint *blockHint
	key  blockCacheKey
	data []byte
}

// BlockCacheStats reports cumulative BlockReadAheadCache telemetry.
type BlockCacheStats struct {
	Hits       uint64
	Misses     uint64
	Evictions  uint64
	Prefetches uint64
	UsedBytes  int64
	Entries    int
}

// BlockReadAheadCache is a bounded, singleflight-deduplicated LRU cache of
// fixed-size aligned storage blocks keyed by (assetID, mediaRevision, blockIndex).
// Concurrent video, audio, subtitle, and Direct Play readers over the same file
// share a single backend OpenRange per aligned block, and async Prefetch warms
// subsequent segment blocks in the background without blocking request handlers.
type BlockReadAheadCache struct {
	blockSize int64
	maxBytes  int64

	mu               sync.Mutex
	usedBytes        int64
	items            map[blockCacheKey]*list.Element
	lru              *list.List
	prefetchInFlight map[blockCacheKey]struct{}
	fgInFlight       map[blockCacheKey]int

	flights     *singleflight.Group[blockCacheKey, *blockCacheEntry]
	prefetchSem chan struct{}
	cancelBufs  chan []byte

	ctx       context.Context
	cancel    context.CancelFunc
	closed    atomic.Bool
	closeOnce sync.Once
	wg        sync.WaitGroup

	fgLoading  atomic.Int64
	hits       atomic.Uint64
	misses     atomic.Uint64
	evictions  atomic.Uint64
	prefetches atomic.Uint64
}

// NewBlockReadAheadCache creates a BlockReadAheadCache with fixed aligned block
// size (default 2 MiB, capped at 8 MiB) and total byte budget (default 128 MiB).
func NewBlockReadAheadCache(blockSize, maxBytes int64) *BlockReadAheadCache {
	if blockSize <= 0 {
		blockSize = DefaultBlockCacheBlockSize
	}
	if blockSize > MaxBlockCacheBlockSize {
		blockSize = MaxBlockCacheBlockSize
	}
	if maxBytes <= 0 {
		maxBytes = DefaultBlockCacheMaxBytes
	}
	if maxBytes < blockSize {
		maxBytes = blockSize
	}
	poolCap := int(min(int64(maxCancelBufPoolEntries), max(int64(1), (maxBytes/blockSize)/2)))
	ctx, cancel := context.WithCancel(context.Background())
	return &BlockReadAheadCache{
		blockSize:        blockSize,
		maxBytes:         maxBytes,
		items:            make(map[blockCacheKey]*list.Element),
		lru:              list.New(),
		prefetchInFlight: make(map[blockCacheKey]struct{}, defaultBlockPrefetchWorkers),
		fgInFlight:       make(map[blockCacheKey]int),
		flights:          singleflight.New[blockCacheKey, *blockCacheEntry](defaultBlockLoadTimeout),
		prefetchSem:      make(chan struct{}, defaultBlockPrefetchWorkers),
		cancelBufs:       make(chan []byte, poolCap),
		ctx:              ctx,
		cancel:           cancel,
	}
}

func (c *BlockReadAheadCache) acquireBlockBuf(blkLen int64) []byte {
	if blkLen == c.blockSize {
		select {
		case buf := <-c.cancelBufs:
			if int64(cap(buf)) == blkLen {
				return buf[:blkLen]
			}
		default:
		}
	}
	return make([]byte, blkLen)
}

// releaseBlockBuf recycles a full-block scratch buffer that failed, was
// cancelled, or was trimmed before publication. Buffers published into the LRU
// or returned to callers must never be released back to cancelBufs.
func (c *BlockReadAheadCache) releaseBlockBuf(buf []byte) {
	if int64(cap(buf)) != c.blockSize || c.closed.Load() {
		return
	}
	select {
	case c.cancelBufs <- buf[:c.blockSize]:
		if c.closed.Load() {
			c.drainCancelBufs()
		}
	default:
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

// BlockSize returns the aligned block size in bytes.
func (c *BlockReadAheadCache) BlockSize() int64 {
	if c == nil {
		return DefaultBlockCacheBlockSize
	}
	return c.blockSize
}

// Stats returns a point-in-time snapshot of cache telemetry.
func (c *BlockReadAheadCache) Stats() BlockCacheStats {
	if c == nil {
		return BlockCacheStats{}
	}
	c.mu.Lock()
	used := c.usedBytes
	entries := c.lru.Len()
	c.mu.Unlock()
	return BlockCacheStats{
		Hits:       c.hits.Load(),
		Misses:     c.misses.Load(),
		Evictions:  c.evictions.Load(),
		Prefetches: c.prefetches.Load(),
		UsedBytes:  used,
		Entries:    entries,
	}
}

// Close cancels all in-flight background prefetches, waits for them to exit,
// and releases cached block buffers.
func (c *BlockReadAheadCache) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed.Store(true)
		c.mu.Unlock()
		c.cancel()
		c.wg.Wait()
		c.drainCancelBufs()
		c.mu.Lock()
		c.usedBytes = 0
		for _, el := range c.items {
			el.Value.(*blockCacheEntry).hint.current.Store(nil)
		}
		c.items = make(map[blockCacheKey]*list.Element)
		c.prefetchInFlight = make(map[blockCacheKey]struct{}, defaultBlockPrefetchWorkers)
		c.fgInFlight = make(map[blockCacheKey]int)
		c.lru.Init()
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

func (c *BlockReadAheadCache) getEntry(key blockCacheKey) (*blockCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.lru.MoveToFront(el)
		c.hits.Add(1)
		return el.Value.(*blockCacheEntry), true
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
	c.putEntry(&blockCacheEntry{key: key, data: data})
}

func (c *BlockReadAheadCache) putEntry(ent *blockCacheEntry) {
	n := int64(len(ent.data))
	if n <= 0 || n > c.maxBytes || c.closed.Load() {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return
	}
	ent.hint = &blockHint{}
	ent.hint.current.Store(ent)
	if el, ok := c.items[ent.key]; ok {
		old := el.Value.(*blockCacheEntry)
		old.hint.current.Store(nil)
		c.usedBytes -= int64(len(old.data))
		// Replace the element value with a new immutable entry so readers
		// holding an atomic pointer to the prior entry never observe a data race.
		el.Value = ent
		c.usedBytes += n
		c.lru.MoveToFront(el)
		c.evictLocked()
		return
	}
	el := c.lru.PushFront(ent)
	c.items[ent.key] = el
	c.usedBytes += n
	c.evictLocked()
}

func (c *BlockReadAheadCache) evictLocked() {
	for c.usedBytes > c.maxBytes && c.lru.Len() > 0 {
		victim := c.lru.Back()
		if victim == nil {
			break
		}
		ent := victim.Value.(*blockCacheEntry)
		ent.hint.current.Store(nil)
		c.usedBytes -= int64(len(ent.data))
		delete(c.items, ent.key)
		c.lru.Remove(victim)
		c.evictions.Add(1)
	}
}

func (c *BlockReadAheadCache) resolveBlockBounds(key blockCacheKey, fileSize int64) (blkStart, blkLen int64, ok bool) {
	if key.probeBytes > 0 {
		blkStart = key.blockIndex
		blkLen = int64(key.probeBytes)
	} else {
		if key.blockIndex < 0 || key.blockIndex > math.MaxInt64/c.blockSize {
			return 0, 0, false
		}
		blkStart = key.blockIndex * c.blockSize
		blkLen = c.blockSize
	}
	if blkStart < 0 || blkLen <= 0 {
		return 0, 0, false
	}
	if fileSize > 0 {
		if blkStart >= fileSize {
			return 0, 0, false
		}
		if blkLen > fileSize-blkStart {
			blkLen = fileSize - blkStart
		}
	}
	blkLen = min(blkLen, math.MaxInt64-blkStart)
	return blkStart, blkLen, blkLen > 0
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

func (c *BlockReadAheadCache) loadRangeBlock(
	loadCtx context.Context,
	backend storage.Backend,
	relPath string,
	blkStart, blkLen int64,
) ([]byte, error) {
	if err := loadCtx.Err(); err != nil {
		return nil, err
	}
	rc, err := backend.OpenRange(loadCtx, relPath, blkStart, blkLen)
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

	buf := c.acquireBlockBuf(blkLen)
	n, readErr := readFullContext(loadCtx, rc, buf)
	if err := loadCtx.Err(); err != nil {
		c.releaseBlockBuf(buf)
		return nil, err
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		c.releaseBlockBuf(buf)
		return nil, readErr
	}
	if n == 0 {
		c.releaseBlockBuf(buf)
		return nil, nil
	}
	if n < len(buf) {
		// Trim short tail reads (e.g. unknown fileSize) so small blocks do not
		// pin full-block backing arrays in LRU memory.
		trimmed := make([]byte, n)
		copy(trimmed, buf[:n])
		c.releaseBlockBuf(buf)
		return trimmed, nil
	}
	return buf, nil
}

func (c *BlockReadAheadCache) getOrLoadBlock(
	ctx context.Context,
	key blockCacheKey,
	backend storage.Backend,
	relPath string,
	fileSize int64,
) ([]byte, error) {
	ent, err := c.getOrLoadBlockEntry(ctx, key, fileSize, false, func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error) {
		return c.loadRangeBlock(loadCtx, backend, relPath, blkStart, blkLen)
	})
	if err != nil || ent == nil {
		return nil, err
	}
	return ent.data, nil
}

func (c *BlockReadAheadCache) getOrLoadBlockWith(
	ctx context.Context,
	key blockCacheKey,
	fileSize int64,
	load func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error),
) ([]byte, error) {
	ent, err := c.getOrLoadBlockEntry(ctx, key, fileSize, false, load)
	if err != nil || ent == nil {
		return nil, err
	}
	return ent.data, nil
}

func (c *BlockReadAheadCache) getOrLoadBlockEntry(
	ctx context.Context,
	key blockCacheKey,
	fileSize int64,
	isPrefetch bool,
	load func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error),
) (*blockCacheEntry, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if ent, ok := c.getEntry(key); ok {
		return ent, nil
	}
	if !isPrefetch {
		c.fgLoading.Add(1)
		c.mu.Lock()
		c.fgInFlight[key]++
		c.mu.Unlock()
		defer func() {
			c.fgLoading.Add(-1)
			c.mu.Lock()
			if n := c.fgInFlight[key] - 1; n <= 0 {
				delete(c.fgInFlight, key)
			} else {
				c.fgInFlight[key] = n
			}
			c.mu.Unlock()
		}()
	}
	return c.flights.Do(ctx, key, func(loadCtx context.Context) (*blockCacheEntry, error) {
		if ent, ok := c.getEntry(key); ok {
			return ent, nil
		}
		if err := loadCtx.Err(); err != nil {
			return nil, err
		}
		c.misses.Add(1)
		blkStart, blkLen, ok := c.resolveBlockBounds(key, fileSize)
		if !ok {
			return nil, nil
		}
		data, err := load(loadCtx, blkStart, blkLen)
		if err != nil {
			return nil, err
		}
		if err := loadCtx.Err(); err != nil {
			// Do not admit abandoned seek blocks into the LRU after all waiters cancelled.
			return nil, err
		}
		if fileSize > 0 && int64(len(data)) != blkLen {
			return nil, io.ErrUnexpectedEOF
		}
		ent := &blockCacheEntry{key: key, data: data}
		if len(data) > 0 {
			c.putEntry(ent)
		}
		return ent, nil
	})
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
// reuse one open fd across multiple aligned block reads while avoiding extra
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

// PrefetchRange schedules non-blocking background read-ahead for the aligned
// blocks covering [offset, offset+length).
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
	// already saturating origin I/O so active seeks keep full bandwidth and LRU room.
	if c.fgLoading.Load() >= maxForegroundLoadsForPrefetch {
		return
	}
	// Bound the exclusive end even for unknown sizes, including one-byte
	// blocks near MaxInt64. A loop ending on MaxInt64 would wrap on ++.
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

	for blk := firstBlock; blk <= lastBlock; blk++ {
		if c.fgLoading.Load() >= maxForegroundLoadsForPrefetch {
			return
		}
		key := makeBlockKey(assetID, mediaRevision, relPath, blk)
		// Serialize worker admission with Close: no positive Add after Wait.
		c.mu.Lock()
		if c.closed.Load() {
			c.mu.Unlock()
			return
		}
		if _, ok := c.items[key]; ok {
			c.mu.Unlock()
			continue
		}
		// Skip blocks already loading for foreground readers so background
		// prefetch neither consumes a worker slot nor pins a foreground
		// singleflight against cancellation during rapid seeks.
		if c.fgInFlight[key] > 0 {
			c.mu.Unlock()
			continue
		}
		if _, dup := c.prefetchInFlight[key]; dup {
			c.mu.Unlock()
			continue
		}
		select {
		case c.prefetchSem <- struct{}{}:
			c.prefetchInFlight[key] = struct{}{}
			c.wg.Add(1)
			c.mu.Unlock()
		default:
			c.mu.Unlock()
			return
		}
		c.prefetches.Add(1)
		go func(k blockCacheKey) {
			defer c.wg.Done()
			defer func() {
				c.mu.Lock()
				delete(c.prefetchInFlight, k)
				c.mu.Unlock()
				<-c.prefetchSem
			}()
			pCtx, cancel := context.WithTimeout(c.ctx, defaultBlockLoadTimeout)
			defer cancel()
			_, _ = c.getOrLoadBlockEntry(pCtx, k, size, true, func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error) {
				return c.loadRangeBlock(loadCtx, backend, relPath, blkStart, blkLen)
			})
		}(key)
	}
}

// BlockCachedReaderAt serves random-access reads out of a shared
// BlockReadAheadCache, coalescing small/concurrent reads into aligned blocks.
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

func (r *BlockCachedReaderAt) loadLazyOrRangeBlock(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error) {
	if err := loadCtx.Err(); err != nil {
		return nil, err
	}
	ra, release, err := r.acquireLazyReaderAt(loadCtx)
	if err != nil {
		if errors.Is(err, errBlockReaderClosed) && loadCtx.Err() == nil {
			// Leader closed after cancelling while another coalesced waiter
			// still needs this singleflight block; fall back to OpenRange.
			return r.cache.loadRangeBlock(loadCtx, r.backend, r.relPath, blkStart, blkLen)
		}
		return nil, err
	}
	defer release()

	if err := loadCtx.Err(); err != nil {
		return nil, err
	}
	buf := r.cache.acquireBlockBuf(blkLen)
	n, readErr := ra.ReadAt(buf, blkStart)
	if err := loadCtx.Err(); err != nil {
		r.cache.releaseBlockBuf(buf)
		return nil, err
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		r.cache.releaseBlockBuf(buf)
		return nil, readErr
	}
	if n == 0 {
		r.cache.releaseBlockBuf(buf)
		return nil, nil
	}
	if n < len(buf) {
		trimmed := make([]byte, n)
		copy(trimmed, buf[:n])
		r.cache.releaseBlockBuf(buf)
		return trimmed, nil
	}
	return buf, nil
}

func (r *BlockCachedReaderAt) loadBlock(key blockCacheKey) ([]byte, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if hint := r.lastBlock.Load(); hint != nil {
		if last := hint.current.Load(); last != nil && last.key == key {
			r.cache.hits.Add(1)
			return last.data, nil
		}
	}
	sz := r.fileSize()
	var (
		ent *blockCacheEntry
		err error
	)
	if !r.useLazyOpenReaderAt {
		ent, err = r.cache.getOrLoadBlockEntry(r.ctx, key, sz, false, func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error) {
			return r.cache.loadRangeBlock(loadCtx, r.backend, r.relPath, blkStart, blkLen)
		})
	} else {
		ent, err = r.cache.getOrLoadBlockEntry(r.ctx, key, sz, false, func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error) {
			return r.loadLazyOrRangeBlock(loadCtx, blkStart, blkLen)
		})
	}
	if err != nil || ent == nil {
		return nil, err
	}
	if !r.closedAtom.Load() {
		r.lastBlock.Store(ent.hint)
	}
	return ent.data, nil
}

// ReadAt reads len(p) bytes starting at off from aligned cached blocks.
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

	var copied int64
	bs := r.cache.blockSize
	for copied < want {
		if err := r.ctx.Err(); err != nil {
			return int(copied), err
		}
		curOff := off + copied
		blkIdx := curOff / bs
		inBlk := curOff % bs

		key := makeBlockKey(r.assetID, r.mediaRevision, r.relPath, blkIdx)
		blkData, err := r.loadBlock(key)
		if err != nil {
			return int(copied), err
		}
		if inBlk >= int64(len(blkData)) {
			break
		}
		n := copy(p[copied:want], blkData[inBlk:])
		copied += int64(n)
		if n == 0 {
			break
		}
	}

	if copied < int64(len(p)) {
		return int(copied), io.EOF
	}
	return int(copied), nil
}

// ReadSpan implements cmaf.SpanReaderAt, returning a zero-copy sub-slice when
// [off, off+length) lies inside a single aligned block and assembling across
// cached blocks otherwise.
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

	bs := r.cache.blockSize
	firstBlk := off / bs
	lastBlk := (off + (want - 1)) / bs
	firstKey := makeBlockKey(r.assetID, r.mediaRevision, r.relPath, firstBlk)
	firstData, err := r.loadBlock(firstKey)
	if err != nil {
		return nil, err
	}
	inBlk := off % bs
	if inBlk >= int64(len(firstData)) {
		return nil, io.EOF
	}
	if firstBlk == lastBlk {
		end := inBlk + want
		if end > int64(len(firstData)) {
			return firstData[inBlk:], io.EOF
		}
		if want < length {
			return firstData[inBlk:end], io.EOF
		}
		return firstData[inBlk:end], nil
	}

	// Allocate the multi-block assembly buffer only after the first block
	// succeeds so cancelled seeks do not allocate multi-MiB buffers up front.
	buf := make([]byte, want)
	copied := int64(copy(buf, firstData[inBlk:]))
	if copied < want && inBlk+copied < bs {
		return buf[:copied], io.EOF
	}
	for copied < want {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		curOff := off + copied
		blkIdx := curOff / bs
		blkOff := curOff % bs
		key := makeBlockKey(r.assetID, r.mediaRevision, r.relPath, blkIdx)
		blkData, err := r.loadBlock(key)
		if err != nil {
			return nil, err
		}
		if blkOff >= int64(len(blkData)) {
			break
		}
		n := copy(buf[copied:want], blkData[blkOff:])
		copied += int64(n)
		if n == 0 {
			break
		}
	}
	if copied < length {
		return buf[:copied], io.EOF
	}
	return buf[:copied], nil
}

// Prefetch schedules bounded non-blocking background read-ahead for the aligned
// blocks covering [offset, offset+length).
func (r *BlockCachedReaderAt) Prefetch(ctx context.Context, offset, length int64) {
	if r == nil || r.cache == nil {
		return
	}
	r.cache.PrefetchRange(ctx, r.assetID, r.mediaRevision, r.fileSize(), r.backend, r.relPath, offset, length)
}

// Close releases per-reader state (without evicting shared blocks from cache).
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
