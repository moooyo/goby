package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultCustomBlobCacheMaxBytes is the default local NVMe read-through cache
	// budget for PostgreSQL custom_blobs (512 MiB).
	DefaultCustomBlobCacheMaxBytes int64 = 512 << 20
	customBlobCacheHysteresisNum         = 4
	customBlobCacheHysteresisDen         = 5
)

// DiskReadThroughCache wraps an authoritative Store (such as PGCustomBlobStore)
// with a bounded local disk LocalCAS read-through cache. Cache hits return an
// *os.File (implementing io.ReadCloser and io.ReadSeeker for sendfile(2)),
// while Put and Delete invalidate local entries to preserve authoritative state.
type DiskReadThroughCache struct {
	origin        Store
	cache         *LocalCAS
	maxCacheBytes int64
	maxEntryBytes int64
	now           func() time.Time

	totalBytes atomic.Int64
	evictMu    sync.Mutex
	fillMu     [256]sync.Mutex
}

var (
	_ Store       = (*DiskReadThroughCache)(nil)
	_ RangeOpener = (*DiskReadThroughCache)(nil)
)

// NewDiskReadThroughCache creates a bounded local disk read-through cache backed
// by origin. When maxCacheBytes <= 0, DefaultCustomBlobCacheMaxBytes is used.
func NewDiskReadThroughCache(origin Store, cacheDir string, maxCacheBytes int64, opts ...Option) (*DiskReadThroughCache, error) {
	if origin == nil {
		return nil, errors.New("blob: nil origin store")
	}
	if maxCacheBytes <= 0 {
		maxCacheBytes = DefaultCustomBlobCacheMaxBytes
	}
	cfg := resolveConfig(opts)
	cas, err := NewLocalCAS(cacheDir, opts...)
	if err != nil {
		return nil, fmt.Errorf("blob: init read-through cache dir: %w", err)
	}
	maxEntry := maxCacheBytes / 4
	if maxEntry <= 0 {
		maxEntry = maxCacheBytes
	}
	c := &DiskReadThroughCache{
		origin:        origin,
		cache:         cas,
		maxCacheBytes: maxCacheBytes,
		maxEntryBytes: maxEntry,
		now:           cfg.Now,
	}
	var existingBytes int64
	_ = cas.Walk(context.Background(), func(info BlobInfo) error {
		existingBytes += info.Size
		return nil
	})
	c.totalBytes.Store(existingBytes)
	if existingBytes > maxCacheBytes {
		c.maybeEvict(context.Background())
	}
	return c, nil
}

// CacheDir returns the local disk directory backing this read-through cache.
func (c *DiskReadThroughCache) CacheDir() string {
	if c == nil || c.cache == nil {
		return ""
	}
	return c.cache.Root()
}

// Put writes authoritatively to origin and invalidates any local cached copy
// for the resulting key.
func (c *DiskReadThroughCache) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if c == nil || c.origin == nil {
		return "", 0, errors.New("blob: nil read-through origin")
	}
	key, size, err := c.origin.Put(ctx, r)
	if err != nil {
		return "", 0, err
	}
	c.invalidateLocal(ctx, key)
	return key, size, nil
}

// Get serves key from local disk (*os.File, supporting ReadSeeker & sendfile(2))
// on cache hit, and populates the local disk cache on cold origin reads.
func (c *DiskReadThroughCache) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if !IsValidKey(key) {
		return nil, 0, ErrInvalidKey
	}
	if c == nil || c.origin == nil {
		return nil, 0, errors.New("blob: nil read-through origin")
	}
	if rc, size, err := c.cache.Get(ctx, key); err == nil {
		c.touchLocal(key)
		return rc, size, nil
	}

	mu := &c.fillMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	// Double-check after acquiring per-shard fill lock to coalesce cold bursts.
	if rc, size, err := c.cache.Get(ctx, key); err == nil {
		c.touchLocal(key)
		return rc, size, nil
	}

	originRC, size, err := c.origin.Get(ctx, key)
	if err != nil {
		return nil, 0, err
	}

	// Skip disk caching for blobs exceeding the per-entry cap so one huge upload
	// cannot evict the entire poster working set.
	if size > c.maxEntryBytes {
		return originRC, size, nil
	}

	data, readErr := io.ReadAll(originRC)
	_ = originRC.Close()
	if readErr != nil {
		return nil, 0, readErr
	}
	actualSize := int64(len(data))
	if actualSize > c.maxEntryBytes {
		return io.NopCloser(bytes.NewReader(data)), actualSize, nil
	}

	if writtenKey, writtenSize, putErr := c.cache.Put(ctx, bytes.NewReader(data)); putErr == nil && writtenKey == key {
		c.totalBytes.Add(writtenSize)
		if c.totalBytes.Load() > c.maxCacheBytes {
			c.maybeEvict(ctx)
		}
		if f, fSize, openErr := c.cache.Get(ctx, key); openErr == nil {
			return f, fSize, nil
		}
	}
	return io.NopCloser(bytes.NewReader(data)), actualSize, nil
}

// OpenRange serves a byte range directly from local disk cache via pread(2) on
// hit, or delegates to origin's RangeOpener / Get on miss.
func (c *DiskReadThroughCache) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !IsValidKey(key) {
		return nil, ErrInvalidKey
	}
	if offset < 0 || length < 0 {
		return nil, io.ErrUnexpectedEOF
	}
	if c == nil || c.origin == nil {
		return nil, errors.New("blob: nil read-through origin")
	}
	if rc, err := c.cache.OpenRange(ctx, key, offset, length); err == nil {
		c.touchLocal(key)
		return rc, nil
	}
	if ro, ok := c.origin.(RangeOpener); ok {
		return ro.OpenRange(ctx, key, offset, length)
	}
	rc, size, err := c.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if offset > size || length > size-offset {
		_ = rc.Close()
		return nil, io.ErrUnexpectedEOF
	}
	if f, ok := rc.(*os.File); ok {
		return &sectionFileReadCloser{
			SectionReader: io.NewSectionReader(f, offset, length),
			f:             f,
		}, nil
	}
	if offset > 0 {
		if _, err := io.CopyN(io.Discard, rc, offset); err != nil {
			_ = rc.Close()
			return nil, err
		}
	}
	return struct {
		io.Reader
		io.Closer
	}{Reader: io.LimitReader(rc, length), Closer: rc}, nil
}

// Stat returns cached local file metadata on hit, falling back to origin on miss.
func (c *DiskReadThroughCache) Stat(ctx context.Context, key string) (BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return BlobInfo{}, err
	}
	if !IsValidKey(key) {
		return BlobInfo{}, ErrInvalidKey
	}
	if c == nil || c.origin == nil {
		return BlobInfo{}, errors.New("blob: nil read-through origin")
	}
	if info, err := c.cache.Stat(ctx, key); err == nil {
		return info, nil
	}
	return c.origin.Stat(ctx, key)
}

// Delete removes key from the authoritative origin store and invalidates any
// local cached copy.
func (c *DiskReadThroughCache) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsValidKey(key) {
		return ErrInvalidKey
	}
	if c == nil || c.origin == nil {
		return errors.New("blob: nil read-through origin")
	}
	err := c.origin.Delete(ctx, key)
	c.invalidateLocal(ctx, key)
	return err
}

// Walk iterates authoritative entries in origin.
func (c *DiskReadThroughCache) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	if c == nil || c.origin == nil {
		return errors.New("blob: nil read-through origin")
	}
	return c.origin.Walk(ctx, fn)
}

func (c *DiskReadThroughCache) touchLocal(key string) {
	now := c.now().UTC()
	_ = os.Chtimes(c.cache.blobPath(key), now, now)
}

func (c *DiskReadThroughCache) invalidateLocal(ctx context.Context, key string) {
	if !IsValidKey(key) {
		return
	}
	mu := &c.fillMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()
	if info, err := c.cache.Stat(ctx, key); err == nil {
		if delErr := c.cache.Delete(ctx, key); delErr == nil {
			if cur := c.totalBytes.Add(-info.Size); cur < 0 {
				c.totalBytes.Store(0)
			}
		}
	}
}

func (c *DiskReadThroughCache) maybeEvict(ctx context.Context) {
	if !c.evictMu.TryLock() {
		return
	}
	defer c.evictMu.Unlock()

	if c.totalBytes.Load() <= c.maxCacheBytes {
		return
	}
	var entries []BlobInfo
	var actualTotal int64
	_ = c.cache.Walk(ctx, func(info BlobInfo) error {
		entries = append(entries, info)
		actualTotal += info.Size
		return nil
	})
	if actualTotal <= c.maxCacheBytes {
		c.totalBytes.Store(actualTotal)
		return
	}
	slices.SortFunc(entries, func(a, b BlobInfo) int {
		if !a.ModTime.Equal(b.ModTime) {
			if a.ModTime.Before(b.ModTime) {
				return -1
			}
			return 1
		}
		if a.Key < b.Key {
			return -1
		}
		if a.Key > b.Key {
			return 1
		}
		return 0
	})
	target := (c.maxCacheBytes * customBlobCacheHysteresisNum) / customBlobCacheHysteresisDen
	for _, ent := range entries {
		if actualTotal <= target {
			break
		}
		if err := c.cache.Delete(ctx, ent.Key); err == nil {
			actualTotal -= ent.Size
		}
	}
	if actualTotal < 0 {
		actualTotal = 0
	}
	c.totalBytes.Store(actualTotal)
}
