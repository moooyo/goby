package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

type cacheEntry struct {
	size       int64
	lastAccess atomic.Int64 // UTC unix nanoseconds
}

type cacheShard struct {
	mu      sync.RWMutex
	entries map[string]*cacheEntry
}

// DiskReadThroughCache wraps an authoritative Store (such as PGCustomBlobStore)
// with a bounded local disk LocalCAS read-through and write-through cache.
// Cache hits return an *os.File (implementing io.ReadCloser and io.ReadSeeker
// for sendfile(2)) with zero write syscalls (LRU access timestamps are tracked
// in memory per shard). Because blob keys are immutable SHA-256 digests, Put
// deduplicates warm entries and writes new eligible blobs through to local disk
// without evicting warm copies, while Delete invalidates local entries.
// Eviction runs asynchronously on a single-flight background goroutine.
type DiskReadThroughCache struct {
	origin        Store
	cache         *LocalCAS
	maxCacheBytes int64
	maxEntryBytes int64
	now           func() time.Time

	totalBytes   atomic.Int64
	shards       [256]cacheShard
	fillMu       [256]sync.Mutex
	evictMu      sync.Mutex
	evictPending bool
	evictRunning atomic.Bool
	closed       atomic.Bool
	evictCtx     context.Context
	evictCancel  context.CancelFunc
	evictWG      sync.WaitGroup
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
	evictCtx, evictCancel := context.WithCancel(context.Background())
	c := &DiskReadThroughCache{
		origin:        origin,
		cache:         cas,
		maxCacheBytes: maxCacheBytes,
		maxEntryBytes: maxEntry,
		now:           cfg.Now,
		evictCtx:      evictCtx,
		evictCancel:   evictCancel,
	}
	var existingBytes int64
	_ = cas.Walk(context.Background(), func(info BlobInfo) error {
		ent := &cacheEntry{size: info.Size}
		ent.lastAccess.Store(info.ModTime.UTC().UnixNano())
		sh := &c.shards[shardIndex(info.Key)]
		if sh.entries == nil {
			sh.entries = make(map[string]*cacheEntry)
		}
		sh.entries[info.Key] = ent
		existingBytes += info.Size
		return nil
	})
	c.totalBytes.Store(existingBytes)
	if existingBytes > maxCacheBytes {
		c.triggerEvict()
	}
	return c, nil
}

// Close cancels any in-flight background eviction and waits for it to exit cleanly.
func (c *DiskReadThroughCache) Close() error {
	if c == nil {
		return nil
	}
	c.evictMu.Lock()
	if c.closed.CompareAndSwap(false, true) {
		if c.evictCancel != nil {
			c.evictCancel()
		}
	}
	c.evictMu.Unlock()
	c.evictWG.Wait()
	return nil
}

// CacheDir returns the local disk directory backing this read-through cache.
func (c *DiskReadThroughCache) CacheDir() string {
	if c == nil || c.cache == nil {
		return ""
	}
	return c.cache.Root()
}

// SweepStaleTmp delegates stale staging-file cleanup to the local disk cache.
func (c *DiskReadThroughCache) SweepStaleTmp(ctx context.Context, cutoff time.Time) (int, int64, error) {
	if c == nil || c.cache == nil {
		return 0, 0, nil
	}
	return c.cache.SweepStaleTmp(ctx, cutoff)
}

// Put writes authoritatively to origin and preserves or populates the local
// disk cache for immutable SHA-256 content keys instead of self-invalidating.
// For *bytes.Reader inputs already cached locally and present in origin, Put
// skips both origin BYTEA upload and local disk writes.
func (c *DiskReadThroughCache) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if c == nil || c.origin == nil {
		return "", 0, errors.New("blob: nil read-through origin")
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if r == nil {
		return c.origin.Put(ctx, nil)
	}
	if br, ok := r.(*bytes.Reader); ok {
		return c.putBytesReader(ctx, br)
	}
	return c.putStream(ctx, r)
}

func (c *DiskReadThroughCache) putBytesReader(ctx context.Context, br *bytes.Reader) (string, int64, error) {
	size := int64(br.Len())
	startOff := br.Size() - size

	h := sha256.New()
	if _, err := br.WriteTo(h); err != nil {
		return "", 0, err
	}
	expectedKey := hex.EncodeToString(h.Sum(nil))

	if c.cache != nil {
		if info, err := c.cache.Stat(ctx, expectedKey); err == nil && info.Size == size {
			if _, oerr := c.origin.Stat(ctx, expectedKey); oerr == nil {
				c.touchLocal(expectedKey)
				return expectedKey, size, nil
			}
		}
	}

	if _, err := br.Seek(startOff, io.SeekStart); err != nil {
		return "", 0, err
	}
	key, writtenSize, err := c.origin.Put(ctx, br)
	if err != nil {
		return "", 0, err
	}
	if c.cache == nil || !IsValidKey(key) {
		return key, writtenSize, nil
	}
	if key == expectedKey && writtenSize == size && writtenSize <= c.maxEntryBytes {
		if c.writeThroughBytesReader(ctx, key, writtenSize, startOff, br) {
			c.triggerEvict()
		}
		return key, writtenSize, nil
	}
	c.touchLocal(key)
	return key, writtenSize, nil
}

func (c *DiskReadThroughCache) writeThroughBytesReader(
	ctx context.Context,
	key string,
	size, startOff int64,
	br *bytes.Reader,
) bool {
	mu := &c.fillMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	if info, err := c.cache.Stat(ctx, key); err == nil && info.Size == size {
		c.recordLocal(key, size)
		return c.totalBytes.Load() > c.maxCacheBytes
	}
	if _, err := br.Seek(startOff, io.SeekStart); err != nil {
		return false
	}
	if _, _, err := c.cache.Put(ctx, br); err != nil {
		return false
	}
	c.recordLocal(key, size)
	return c.totalBytes.Load() > c.maxCacheBytes
}

type writeThroughTeeReader struct {
	src        io.Reader
	tmp        *os.File
	hasher     io.Writer
	maxBytes   int64
	written    int64
	overflowed bool
	writeErr   error
}

func (t *writeThroughTeeReader) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	if n > 0 && !t.overflowed && t.writeErr == nil {
		if int64(n) > t.maxBytes-t.written {
			t.overflowed = true
		} else {
			nw, werr := t.tmp.Write(p[:n])
			if werr != nil {
				t.writeErr = werr
			} else if nw != n {
				t.writeErr = io.ErrShortWrite
			} else {
				_, _ = t.hasher.Write(p[:n])
				t.written += int64(n)
			}
		}
	}
	return n, err
}

func (c *DiskReadThroughCache) putStream(ctx context.Context, r io.Reader) (string, int64, error) {
	if c.cache == nil {
		return c.origin.Put(ctx, r)
	}
	tmp, tmpErr := os.CreateTemp(c.cache.tmpDir, "put-*")
	if tmpErr != nil {
		key, size, err := c.origin.Put(ctx, r)
		if err == nil {
			c.touchLocal(key)
		}
		return key, size, err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	tee := &writeThroughTeeReader{
		src:      r,
		tmp:      tmp,
		hasher:   hasher,
		maxBytes: c.maxEntryBytes,
	}
	key, size, err := c.origin.Put(ctx, tee)
	if err != nil {
		_ = tmp.Close()
		return "", 0, err
	}
	closeErr := tmp.Close()
	if !IsValidKey(key) {
		return key, size, nil
	}
	if !tee.overflowed && tee.writeErr == nil && closeErr == nil &&
		size == tee.written && size <= c.maxEntryBytes &&
		hex.EncodeToString(hasher.Sum(nil)) == key {
		mu := &c.fillMu[shardIndex(key)]
		mu.Lock()
		needsEvict := false
		if commitErr := c.commitTempFile(tmpPath, key, size); commitErr == nil {
			cleanupTmp = false
			c.recordLocal(key, size)
			needsEvict = c.totalBytes.Load() > c.maxCacheBytes
		}
		mu.Unlock()
		if needsEvict {
			c.triggerEvict()
		}
		return key, size, nil
	}
	c.touchLocal(key)
	return key, size, nil
}

// Get serves key from local disk (*os.File, supporting ReadSeeker & sendfile(2))
// on cache hit, and streams cold origin reads directly through a temp file into
// the local disk cache without buffering the full blob in Go heap.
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

	rc, size, needsEvict, err := c.fillAndGet(ctx, key)
	if needsEvict {
		c.triggerEvict()
	}
	return rc, size, err
}

func (c *DiskReadThroughCache) fillAndGet(ctx context.Context, key string) (io.ReadCloser, int64, bool, error) {
	shard := shardIndex(key)
	mu := &c.fillMu[shard]
	mu.Lock()
	defer mu.Unlock()

	// Double-check after acquiring per-shard fill lock to coalesce cold bursts.
	if rc, size, err := c.cache.Get(ctx, key); err == nil {
		c.touchLocal(key)
		return rc, size, false, nil
	}

	originRC, size, err := c.origin.Get(ctx, key)
	if err != nil {
		return nil, 0, false, err
	}

	// Skip disk caching for blobs exceeding the per-entry cap so one huge upload
	// cannot evict the entire poster working set.
	if size > c.maxEntryBytes {
		return originRC, size, false, nil
	}

	tmp, err := os.CreateTemp(c.cache.tmpDir, "put-*")
	if err != nil {
		// Disk cache staging unavailable; fall back to streaming directly from origin.
		return originRC, size, false, nil
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	actualSize, overflow, copyErr := streamToTemp(ctx, tmp, hasher, originRC, c.maxEntryBytes)
	if copyErr != nil {
		_ = tmp.Close()
		_ = originRC.Close()
		return nil, 0, false, copyErr
	}
	if overflow != nil {
		// Origin reported size <= maxEntryBytes (e.g., 0/unknown) but actually exceeded cap.
		// Serve seamlessly from temp file + overflow + remaining originRC without RAM buffering.
		if _, seekErr := tmp.Seek(0, io.SeekStart); seekErr != nil {
			_ = tmp.Close()
			_ = originRC.Close()
			return nil, 0, false, seekErr
		}
		cleanupTmp = false
		return &stitchedStreamReadCloser{
			r:       io.MultiReader(tmp, bytes.NewReader(overflow), originRC),
			tmp:     tmp,
			tmpPath: tmpPath,
			origin:  originRC,
		}, size, false, nil
	}
	_ = originRC.Close()

	writtenKey := hex.EncodeToString(hasher.Sum(nil))
	if writtenKey == key {
		if closeErr := tmp.Close(); closeErr == nil {
			if commitErr := c.commitTempFile(tmpPath, key, actualSize); commitErr == nil {
				cleanupTmp = false
				c.recordLocal(key, actualSize)
				needsEvict := c.totalBytes.Load() > c.maxCacheBytes
				if f, fSize, openErr := c.cache.Get(ctx, key); openErr == nil {
					return f, fSize, needsEvict, nil
				}
				// File committed but open failed; re-serve from origin on next attempt.
				return nil, 0, needsEvict, ErrNotFound
			}
		}
		// Commit failed while tmpPath still exists; reopen temp file to serve without RAM copy.
		if f, openErr := os.Open(tmpPath); openErr == nil {
			cleanupTmp = false
			return &tempFileReadCloser{File: f, path: tmpPath}, actualSize, false, nil
		}
		return nil, 0, false, errors.New("blob: failed to open staged read-through temp file")
	}

	// Non-matching digest (non-CAS origin): serve directly from temp file without caching.
	if _, seekErr := tmp.Seek(0, io.SeekStart); seekErr != nil {
		_ = tmp.Close()
		return nil, 0, false, seekErr
	}
	cleanupTmp = false
	return &tempFileReadCloser{File: tmp, path: tmpPath}, actualSize, false, nil
}

func (c *DiskReadThroughCache) commitTempFile(tmpPath, key string, size int64) error {
	dst := c.cache.blobPath(key)
	shardDir := filepath.Dir(dst)

	mu := &c.cache.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	if fi, statErr := os.Stat(dst); statErr == nil && fi.Mode().IsRegular() && fi.Size() == size {
		_ = os.Remove(tmpPath)
		return nil
	}
	if err := os.MkdirAll(shardDir, 0o750); err != nil {
		return fmt.Errorf("blob: create shard dir: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("blob: commit blob: %w", err)
	}
	now := c.now().UTC()
	_ = os.Chtimes(dst, now, now)
	return nil
}

// streamToTemp copies src into tmp (and hashes via hasher) up to maxBytes using
// the pooled 32 KiB buffer. If src exceeds maxBytes, it stops immediately and
// returns the unread overflow bytes so callers can stitch without full RAM buffering.
func streamToTemp(ctx context.Context, tmp *os.File, hasher io.Writer, src io.Reader, maxBytes int64) (int64, []byte, error) {
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	buf := *bufPtr
	mw := io.MultiWriter(tmp, hasher)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, nil, err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if int64(n) > maxBytes-total {
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					return total, nil, rerr
				}
				overflow := make([]byte, n)
				copy(overflow, buf[:n])
				return total, overflow, nil
			}
			nw, werr := mw.Write(buf[:n])
			total += int64(nw)
			if werr != nil {
				return total, nil, werr
			}
			if nw != n {
				return total, nil, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return total, nil, nil
			}
			return total, nil, rerr
		}
	}
}

type tempFileReadCloser struct {
	*os.File
	path string
}

func (t *tempFileReadCloser) Close() error {
	err := t.File.Close()
	_ = os.Remove(t.path)
	return err
}

type stitchedStreamReadCloser struct {
	r       io.Reader
	tmp     *os.File
	tmpPath string
	origin  io.Closer
}

func (s *stitchedStreamReadCloser) Read(p []byte) (int, error) {
	return s.r.Read(p)
}

func (s *stitchedStreamReadCloser) Close() error {
	err1 := s.tmp.Close()
	_ = os.Remove(s.tmpPath)
	err2 := s.origin.Close()
	if err1 != nil {
		return err1
	}
	return err2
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
	nowNS := c.now().UTC().UnixNano()
	sh := &c.shards[shardIndex(key)]
	sh.mu.RLock()
	ent := sh.entries[key]
	sh.mu.RUnlock()
	if ent != nil {
		ent.lastAccess.Store(nowNS)
	}
}

func (c *DiskReadThroughCache) recordLocal(key string, size int64) {
	nowNS := c.now().UTC().UnixNano()
	ent := &cacheEntry{size: size}
	ent.lastAccess.Store(nowNS)
	sh := &c.shards[shardIndex(key)]
	sh.mu.Lock()
	if sh.entries == nil {
		sh.entries = make(map[string]*cacheEntry)
	}
	delta := size
	if prev, exists := sh.entries[key]; exists {
		delta -= prev.size
	}
	sh.entries[key] = ent
	sh.mu.Unlock()
	if delta != 0 {
		if cur := c.totalBytes.Add(delta); cur < 0 {
			c.totalBytes.Store(0)
		}
	}
}

func (c *DiskReadThroughCache) invalidateLocal(ctx context.Context, key string) {
	if !IsValidKey(key) {
		return
	}
	mu := &c.fillMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()
	// Always remove the local disk file even if the caller's ctx was canceled
	// after the authoritative origin mutation succeeded, preventing stale hits.
	_ = c.cache.Delete(context.WithoutCancel(ctx), key)
	sh := &c.shards[shardIndex(key)]
	sh.mu.Lock()
	prev, exists := sh.entries[key]
	if exists {
		delete(sh.entries, key)
	}
	sh.mu.Unlock()
	if exists && prev.size > 0 {
		if cur := c.totalBytes.Add(-prev.size); cur < 0 {
			c.totalBytes.Store(0)
		}
	}
}

func (c *DiskReadThroughCache) triggerEvict() {
	c.evictMu.Lock()
	if c.closed.Load() {
		c.evictMu.Unlock()
		return
	}
	c.evictPending = true
	if c.evictRunning.Load() {
		c.evictMu.Unlock()
		return
	}
	c.evictRunning.Store(true)
	c.evictWG.Add(1)
	c.evictMu.Unlock()

	go func() {
		defer c.evictWG.Done()
		for {
			c.evictMu.Lock()
			c.evictPending = false
			if c.closed.Load() {
				c.evictRunning.Store(false)
				c.evictMu.Unlock()
				return
			}
			c.evictMu.Unlock()

			c.runEvict()

			c.evictMu.Lock()
			if !c.evictPending || c.closed.Load() || c.totalBytes.Load() <= c.maxCacheBytes {
				c.evictRunning.Store(false)
				c.evictMu.Unlock()
				return
			}
			c.evictMu.Unlock()
		}
	}()
}

type evictCandidate struct {
	key        string
	ptr        *cacheEntry
	size       int64
	lastAccess int64
}

func (c *DiskReadThroughCache) runEvict() {
	if c.closed.Load() || c.totalBytes.Load() <= c.maxCacheBytes {
		return
	}
	var candidates []evictCandidate
	var actualTotal int64
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.RLock()
		for k, ent := range sh.entries {
			candidates = append(candidates, evictCandidate{
				key:        k,
				ptr:        ent,
				size:       ent.size,
				lastAccess: ent.lastAccess.Load(),
			})
			actualTotal += ent.size
		}
		sh.mu.RUnlock()
	}
	if actualTotal <= c.maxCacheBytes {
		c.totalBytes.Store(actualTotal)
		return
	}
	slices.SortFunc(candidates, func(a, b evictCandidate) int {
		if a.lastAccess != b.lastAccess {
			if a.lastAccess < b.lastAccess {
				return -1
			}
			return 1
		}
		if a.key < b.key {
			return -1
		}
		if a.key > b.key {
			return 1
		}
		return 0
	})

	target := (c.maxCacheBytes * customBlobCacheHysteresisNum) / customBlobCacheHysteresisDen
	var touched []evictCandidate

	evictOne := func(cand evictCandidate) {
		shard := shardIndex(cand.key)
		mu := &c.fillMu[shard]
		mu.Lock()
		defer mu.Unlock()

		sh := &c.shards[shard]
		sh.mu.RLock()
		cur, ok := sh.entries[cand.key]
		sh.mu.RUnlock()
		if !ok || cur != cand.ptr {
			return
		}

		if err := c.cache.Delete(c.evictCtx, cand.key); err != nil && !errors.Is(err, ErrNotFound) {
			return
		}
		sh.mu.Lock()
		removed := false
		if cur, ok := sh.entries[cand.key]; ok && cur == cand.ptr {
			delete(sh.entries, cand.key)
			removed = true
		}
		sh.mu.Unlock()
		if removed {
			if cur := c.totalBytes.Add(-cand.size); cur < 0 {
				c.totalBytes.Store(0)
			}
		}
	}

	for _, cand := range candidates {
		if c.closed.Load() || c.totalBytes.Load() <= target {
			break
		}
		if cand.ptr.lastAccess.Load() > cand.lastAccess {
			touched = append(touched, cand)
			continue
		}
		evictOne(cand)
	}
	if !c.closed.Load() && c.totalBytes.Load() > c.maxCacheBytes {
		for _, cand := range touched {
			if c.closed.Load() || c.totalBytes.Load() <= target {
				break
			}
			evictOne(cand)
		}
	}
}
