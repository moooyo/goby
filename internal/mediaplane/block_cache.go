package mediaplane

import (
	"container/list"
	"context"
	"errors"
	"io"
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

	defaultBlockLoadTimeout     = 30 * time.Second
	defaultBlockPrefetchWorkers = 4
	maxPrefetchBlocksPerCall    = 4
)

type blockCacheKey struct {
	assetID    int64
	mediaRev   int32
	relPath    string // populated only when assetID == 0 to avoid test collisions
	blockIndex int64
	// Nonzero only for small direct probes, where blockIndex is a byte offset.
	probeBytes int32
}

type blockCacheEntry struct {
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

	flights     *singleflight.Group[blockCacheKey, []byte]
	prefetchSem chan struct{}

	ctx       context.Context
	cancel    context.CancelFunc
	closed    atomic.Bool
	closeOnce sync.Once
	wg        sync.WaitGroup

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
	ctx, cancel := context.WithCancel(context.Background())
	return &BlockReadAheadCache{
		blockSize:        blockSize,
		maxBytes:         maxBytes,
		items:            make(map[blockCacheKey]*list.Element),
		lru:              list.New(),
		prefetchInFlight: make(map[blockCacheKey]struct{}, defaultBlockPrefetchWorkers),
		flights:          singleflight.New[blockCacheKey, []byte](defaultBlockLoadTimeout),
		prefetchSem:      make(chan struct{}, defaultBlockPrefetchWorkers),
		ctx:              ctx,
		cancel:           cancel,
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
		c.mu.Lock()
		c.usedBytes = 0
		c.items = make(map[blockCacheKey]*list.Element)
		c.prefetchInFlight = make(map[blockCacheKey]struct{}, defaultBlockPrefetchWorkers)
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

func (c *BlockReadAheadCache) get(key blockCacheKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.lru.MoveToFront(el)
		c.hits.Add(1)
		return el.Value.(*blockCacheEntry).data, true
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
	if el, ok := c.items[key]; ok {
		old := el.Value.(*blockCacheEntry)
		c.usedBytes -= int64(len(old.data))
		old.data = data
		c.usedBytes += n
		c.lru.MoveToFront(el)
		c.evictLocked()
		return
	}
	el := c.lru.PushFront(&blockCacheEntry{key: key, data: data})
	c.items[key] = el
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
		c.usedBytes -= int64(len(ent.data))
		delete(c.items, ent.key)
		c.lru.Remove(victim)
		c.evictions.Add(1)
	}
}

func (c *BlockReadAheadCache) getOrLoadBlock(
	ctx context.Context,
	key blockCacheKey,
	backend storage.Backend,
	relPath string,
	fileSize int64,
) ([]byte, error) {
	return c.getOrLoadBlockWith(ctx, key, fileSize, func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error) {
		rc, err := backend.OpenRange(loadCtx, relPath, blkStart, blkLen)
		if err != nil {
			return nil, mapStorageError(err)
		}
		defer func() { _ = rc.Close() }()

		buf := make([]byte, blkLen)
		n, readErr := io.ReadFull(rc, buf)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return nil, readErr
		}
		if n > 0 && n < len(buf) {
			// Trim short tail reads (e.g. unknown fileSize) so small blocks do not
			// pin full-block backing arrays in LRU memory.
			trimmed := make([]byte, n)
			copy(trimmed, buf[:n])
			return trimmed, nil
		}
		return buf[:n], nil
	})
}

func (c *BlockReadAheadCache) getOrLoadBlockWith(
	ctx context.Context,
	key blockCacheKey,
	fileSize int64,
	load func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error),
) ([]byte, error) {
	if data, ok := c.get(key); ok {
		return data, nil
	}
	return c.flights.Do(ctx, key, func(loadCtx context.Context) ([]byte, error) {
		if data, ok := c.get(key); ok {
			return data, nil
		}
		c.misses.Add(1)
		blkStart, blkLen := key.blockIndex, int64(key.probeBytes)
		if blkLen == 0 {
			blkStart, blkLen = key.blockIndex*c.blockSize, c.blockSize
		}
		if fileSize > 0 && blkLen > fileSize-blkStart {
			blkLen = fileSize - blkStart
		}
		if blkLen <= 0 {
			return nil, nil
		}
		data, err := load(loadCtx, blkStart, blkLen)
		if err != nil {
			return nil, err
		}
		if fileSize > 0 && int64(len(data)) != blkLen {
			return nil, io.ErrUnexpectedEOF
		}
		if len(data) > 0 {
			c.put(key, data)
		}
		return data, nil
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
	if size > 0 {
		if offset >= size {
			return
		}
		if length > size-offset {
			length = size - offset
		}
	}
	firstBlock := offset / c.blockSize
	lastBlock := (offset + length - 1) / c.blockSize
	if lastBlock-firstBlock+1 > maxPrefetchBlocksPerCall {
		lastBlock = firstBlock + maxPrefetchBlocksPerCall - 1
	}

	for blk := firstBlock; blk <= lastBlock; blk++ {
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
			_, _ = c.getOrLoadBlock(pCtx, k, backend, relPath, size)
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
	useLazyOpenReaderAt bool

	mu     sync.Mutex
	closed bool
	lazyRA storage.ReaderAtCloser
}

var (
	_ io.ReaderAt       = (*BlockCachedReaderAt)(nil)
	_ io.Closer         = (*BlockCachedReaderAt)(nil)
	_ cmaf.SpanReaderAt = (*BlockCachedReaderAt)(nil)
)

func (r *BlockCachedReaderAt) ensureLazyReaderAt(ctx context.Context) (storage.ReaderAtCloser, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errors.New("mediaplane: reader closed")
	}
	if r.lazyRA != nil {
		ra := r.lazyRA
		r.mu.Unlock()
		return ra, nil
	}
	r.mu.Unlock()

	ra, sz, err := r.backend.OpenReaderAt(ctx, r.relPath)
	if err != nil {
		return nil, mapStorageError(err)
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = ra.Close()
		return nil, errors.New("mediaplane: reader closed")
	}
	if r.lazyRA != nil {
		existing := r.lazyRA
		r.mu.Unlock()
		_ = ra.Close()
		return existing, nil
	}
	r.lazyRA = ra
	if r.size <= 0 && sz > 0 {
		r.size = sz
	}
	r.mu.Unlock()
	return ra, nil
}

func (r *BlockCachedReaderAt) loadBlock(key blockCacheKey) ([]byte, error) {
	if !r.useLazyOpenReaderAt {
		return r.cache.getOrLoadBlock(r.ctx, key, r.backend, r.relPath, r.size)
	}
	return r.cache.getOrLoadBlockWith(r.ctx, key, r.size, func(loadCtx context.Context, blkStart, blkLen int64) ([]byte, error) {
		ra, err := r.ensureLazyReaderAt(loadCtx)
		if err != nil {
			return nil, err
		}
		buf := make([]byte, blkLen)
		n, readErr := ra.ReadAt(buf, blkStart)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return nil, readErr
		}
		if n > 0 && n < len(buf) {
			trimmed := make([]byte, n)
			copy(trimmed, buf[:n])
			return trimmed, nil
		}
		return buf[:n], nil
	})
}

// ReadAt reads len(p) bytes starting at off from aligned cached blocks.
func (r *BlockCachedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, errors.New("mediaplane: negative ReadAt offset")
	}
	if r.size > 0 && off >= r.size {
		return 0, io.EOF
	}

	want := int64(len(p))
	if r.size > 0 && off+want > r.size {
		want = r.size - off
	}

	var copied int64
	bs := r.cache.blockSize
	for copied < want {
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
	if off < 0 {
		return nil, errors.New("mediaplane: negative ReadSpan offset")
	}
	if r.size > 0 && off >= r.size {
		return nil, io.EOF
	}

	want := length
	if r.size > 0 && off+want > r.size {
		want = r.size - off
	}

	bs := r.cache.blockSize
	firstBlk := off / bs
	lastBlk := (off + want - 1) / bs
	if firstBlk == lastBlk {
		key := makeBlockKey(r.assetID, r.mediaRevision, r.relPath, firstBlk)
		blkData, err := r.loadBlock(key)
		if err != nil {
			return nil, err
		}
		inBlk := off % bs
		if inBlk >= int64(len(blkData)) {
			return nil, io.EOF
		}
		end := inBlk + want
		if end > int64(len(blkData)) {
			return blkData[inBlk:], io.EOF
		}
		if want < length {
			return blkData[inBlk:end], io.EOF
		}
		return blkData[inBlk:end], nil
	}

	buf := make([]byte, want)
	n, err := r.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if int64(n) < length {
		return buf[:n], io.EOF
	}
	return buf[:n], nil
}

// Prefetch schedules bounded non-blocking background read-ahead for the aligned
// blocks covering [offset, offset+length).
func (r *BlockCachedReaderAt) Prefetch(ctx context.Context, offset, length int64) {
	if r == nil || r.cache == nil {
		return
	}
	r.cache.PrefetchRange(ctx, r.assetID, r.mediaRevision, r.size, r.backend, r.relPath, offset, length)
}

// Close releases per-reader state (without evicting shared blocks from cache).
func (r *BlockCachedReaderAt) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed = true
	ra := r.lazyRA
	r.lazyRA = nil
	r.mu.Unlock()
	if ra != nil {
		return ra.Close()
	}
	return nil
}
