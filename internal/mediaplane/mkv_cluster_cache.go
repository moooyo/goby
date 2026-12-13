package mediaplane

import (
	"container/list"
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultMKVClusterCacheMaxBytes int64 = 64 << 20 // 64 MiB
	defaultMKVClusterLoadTimeout         = 30 * time.Second
)

type mkvClusterCacheKey struct {
	assetID  int64
	mediaRev int32
	offset   int64
	length   int64
}

type mkvClusterAssetKey struct {
	assetID  int64
	mediaRev int32
}

type mkvClusterEntry struct {
	key  mkvClusterCacheKey
	data []byte
}

// mkvClusterCache is a bounded, singleflight-deduplicated, mutex-safe LRU cache
// keyed by (assetID, mediaRev, offset, length) wrapping storage.Backend.OpenRange
// as a cached io.ReaderAt for MKV cluster reads. When Tier 1 remux serves video
// seg N, audio seg N, and on-the-fly subtitles from the same MKV clusters, the
// underlying storage backend OpenRange is invoked only once per cluster span.
type mkvClusterCache struct {
	maxBytes      int64
	maxEntryBytes int64

	mu        sync.Mutex
	usedBytes int64
	items     map[mkvClusterCacheKey]*list.Element
	byAsset   map[mkvClusterAssetKey]map[mkvClusterCacheKey]*list.Element
	lru       *list.List

	flights *singleflight.Group[mkvClusterCacheKey, []byte]
}

func newMKVClusterCache(maxBytes int64) *mkvClusterCache {
	if maxBytes <= 0 {
		maxBytes = defaultMKVClusterCacheMaxBytes
	}
	maxEntry := maxBytes / 2
	if maxEntry < 1<<20 {
		maxEntry = maxBytes
	}
	return &mkvClusterCache{
		maxBytes:      maxBytes,
		maxEntryBytes: maxEntry,
		items:         make(map[mkvClusterCacheKey]*list.Element),
		byAsset:       make(map[mkvClusterAssetKey]map[mkvClusterCacheKey]*list.Element),
		lru:           list.New(),
		flights:       singleflight.New[mkvClusterCacheKey, []byte](defaultMKVClusterLoadTimeout),
	}
}

func (c *mkvClusterCache) get(key mkvClusterCacheKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if el, ok := c.items[key]; ok {
		c.lru.MoveToFront(el)
		return el.Value.(*mkvClusterEntry).data, true
	}

	// Sub-range hit check: if a previously cached cluster span for the same
	// (assetID, mediaRev) covers [key.offset, key.offset+key.length), serve the
	// sub-slice directly with zero underlying storage I/O.
	ak := mkvClusterAssetKey{assetID: key.assetID, mediaRev: key.mediaRev}
	if spans, ok := c.byAsset[ak]; ok {
		wantEnd := key.offset + key.length
		for k, el := range spans {
			ent := el.Value.(*mkvClusterEntry)
			entEnd := k.offset + int64(len(ent.data))
			if key.offset >= k.offset && wantEnd <= entEnd {
				c.lru.MoveToFront(el)
				start := key.offset - k.offset
				return ent.data[start : start+key.length], true
			}
		}
	}
	return nil, false
}

func (c *mkvClusterCache) put(key mkvClusterCacheKey, data []byte) {
	n := int64(len(data))
	if n <= 0 || n > c.maxEntryBytes {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	ak := mkvClusterAssetKey{assetID: key.assetID, mediaRev: key.mediaRev}
	if el, ok := c.items[key]; ok {
		old := el.Value.(*mkvClusterEntry)
		c.usedBytes -= int64(len(old.data))
		old.data = data
		c.usedBytes += n
		c.lru.MoveToFront(el)
		c.evictLocked()
		return
	}

	el := c.lru.PushFront(&mkvClusterEntry{key: key, data: data})
	c.items[key] = el
	spans := c.byAsset[ak]
	if spans == nil {
		spans = make(map[mkvClusterCacheKey]*list.Element)
		c.byAsset[ak] = spans
	}
	spans[key] = el
	c.usedBytes += n
	c.evictLocked()
}

func (c *mkvClusterCache) evictLocked() {
	for c.usedBytes > c.maxBytes && c.lru.Len() > 0 {
		victim := c.lru.Back()
		if victim == nil {
			break
		}
		ent := victim.Value.(*mkvClusterEntry)
		c.usedBytes -= int64(len(ent.data))
		delete(c.items, ent.key)
		ak := mkvClusterAssetKey{assetID: ent.key.assetID, mediaRev: ent.key.mediaRev}
		if spans, ok := c.byAsset[ak]; ok {
			delete(spans, ent.key)
			if len(spans) == 0 {
				delete(c.byAsset, ak)
			}
		}
		c.lru.Remove(victim)
	}
}

func (c *mkvClusterCache) getOrLoad(
	ctx context.Context,
	key mkvClusterCacheKey,
	load func(context.Context) ([]byte, error),
) ([]byte, error) {
	if data, ok := c.get(key); ok {
		return data, nil
	}
	return c.flights.Do(ctx, key, func(loadCtx context.Context) ([]byte, error) {
		if data, ok := c.get(key); ok {
			return data, nil
		}
		data, err := load(loadCtx)
		if err != nil {
			return nil, err
		}
		c.put(key, data)
		return data, nil
	})
}

func (c *mkvClusterCache) newReaderAt(
	ctx context.Context,
	backend storage.Backend,
	asset AssetMeta,
) io.ReaderAt {
	if ctx == nil {
		ctx = context.Background()
	}
	return &cachedMKVReaderAt{
		ctx:      ctx,
		cache:    c,
		backend:  backend,
		assetID:  asset.AssetID,
		mediaRev: asset.MediaRevision,
		relPath:  asset.RelPath,
		fileSize: asset.FileSize,
	}
}

type cachedMKVReaderAt struct {
	ctx      context.Context
	cache    *mkvClusterCache
	backend  storage.Backend
	assetID  int64
	mediaRev int32
	relPath  string
	fileSize int64
}

func (r *cachedMKVReaderAt) loadSpan(off, wantLen int64) ([]byte, error) {
	key := mkvClusterCacheKey{
		assetID:  r.assetID,
		mediaRev: r.mediaRev,
		offset:   off,
		length:   wantLen,
	}
	return r.cache.getOrLoad(r.ctx, key, func(loadCtx context.Context) ([]byte, error) {
		rc, openErr := r.backend.OpenRange(loadCtx, r.relPath, off, wantLen)
		if openErr != nil {
			return nil, mapStorageError(openErr)
		}
		defer func() { _ = rc.Close() }()
		buf := make([]byte, wantLen)
		n, readErr := io.ReadFull(rc, buf)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return nil, readErr
		}
		return buf[:n], nil
	})
}

// ReadSpan implements cmaf.SpanReaderAt, returning an immutable borrowed slice
// directly from mkvClusterCache with zero allocation and zero copy on cache hit.
func (r *cachedMKVReaderAt) ReadSpan(off, length int64) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}
	if off < 0 {
		return nil, errors.New("mediaplane: negative ReadSpan offset")
	}
	if r.fileSize > 0 && off >= r.fileSize {
		return nil, io.EOF
	}
	wantLen := length
	if r.fileSize > 0 && off+wantLen > r.fileSize {
		wantLen = r.fileSize - off
	}
	data, err := r.loadSpan(off, wantLen)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) < length {
		return data, io.EOF
	}
	return data, nil
}

func (r *cachedMKVReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, errors.New("mediaplane: negative ReadAt offset")
	}
	if r.fileSize > 0 && off >= r.fileSize {
		return 0, io.EOF
	}

	wantLen := int64(len(p))
	if r.fileSize > 0 && off+wantLen > r.fileSize {
		wantLen = r.fileSize - off
	}

	data, err := r.loadSpan(off, wantLen)
	if err != nil {
		return 0, err
	}

	n := copy(p, data)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
