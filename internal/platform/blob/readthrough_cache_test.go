package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingOriginStore struct {
	inner     Store
	getCalls  atomic.Int64
	statCalls atomic.Int64
	putCalls  atomic.Int64
	delCalls  atomic.Int64
	getDelay  time.Duration
}

func (c *countingOriginStore) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	c.putCalls.Add(1)
	return c.inner.Put(ctx, r)
}

func (c *countingOriginStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	c.getCalls.Add(1)
	if c.getDelay > 0 {
		time.Sleep(c.getDelay)
	}
	return c.inner.Get(ctx, key)
}

func (c *countingOriginStore) Stat(ctx context.Context, key string) (BlobInfo, error) {
	c.statCalls.Add(1)
	return c.inner.Stat(ctx, key)
}

func (c *countingOriginStore) Delete(ctx context.Context, key string) error {
	c.delCalls.Add(1)
	return c.inner.Delete(ctx, key)
}

func (c *countingOriginStore) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	return c.inner.Walk(ctx, fn)
}

func waitForCacheBudget(t *testing.T, store *DiskReadThroughCache, maxBytes int64) int64 {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		store.evictWG.Wait()
		var diskBytes int64
		_ = store.cache.Walk(context.Background(), func(info BlobInfo) error {
			diskBytes += info.Size
			return nil
		})
		if diskBytes <= maxBytes && !store.evictRunning.Load() {
			return diskBytes
		}
		if time.Now().After(deadline) {
			t.Fatalf("cache disk bytes = %d, still exceeds budget %d after async eviction wait", diskBytes, maxBytes)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDiskReadThroughCacheHitMissInvalidationAndEviction(t *testing.T) {
	ctx := context.Background()
	origin := &countingOriginStore{inner: NewMemoryStore()}

	var nowMu sync.Mutex
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	cacheDir := t.TempDir()
	// 1024-byte budget -> maxEntryBytes = 256 bytes.
	store, err := NewDiskReadThroughCache(origin, cacheDir, 1024, WithClock(clock))
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	payload := bytes.Repeat([]byte("A"), 200)
	// Seed directly in origin so step 1 exercises cold read-through population.
	key, size, err := origin.Put(ctx, bytes.NewReader(payload))
	if err != nil || size != 200 {
		t.Fatalf("origin.Put = (%q, %d, %v)", key, size, err)
	}
	originPutsBefore := origin.putCalls.Load()

	// 1. Cold Get reads from origin once, populates local disk, and returns *os.File (ReadSeeker).
	rc1, sz1, err := store.Get(ctx, key)
	if err != nil || sz1 != 200 {
		t.Fatalf("cold Get = (%d, %v)", sz1, err)
	}
	if _, isFile := rc1.(*os.File); !isFile {
		t.Fatalf("expected *os.File for sendfile(2) on read-through cache, got %T", rc1)
	}
	if _, isSeeker := rc1.(io.ReadSeeker); !isSeeker {
		t.Fatalf("expected io.ReadSeeker, got %T", rc1)
	}
	got1, _ := io.ReadAll(rc1)
	_ = rc1.Close()
	if !bytes.Equal(got1, payload) {
		t.Fatalf("cold Get payload mismatch")
	}
	if origin.getCalls.Load() != 1 {
		t.Fatalf("origin.getCalls = %d, want 1", origin.getCalls.Load())
	}

	// 2. Warm Get and Stat hit local disk without touching origin or updating file mtime.
	infoBefore, err := os.Stat(store.cache.blobPath(key))
	if err != nil {
		t.Fatalf("stat cached blob: %v", err)
	}
	advance(2 * time.Hour)
	for range 5 {
		rc2, sz2, err := store.Get(ctx, key)
		if err != nil || sz2 != 200 {
			t.Fatalf("warm Get = (%d, %v)", sz2, err)
		}
		_ = rc2.Close()
	}
	infoAfter, err := os.Stat(store.cache.blobPath(key))
	if err != nil {
		t.Fatalf("stat cached blob after hits: %v", err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("warm cache hit mutated file mtime: before=%v after=%v (os.Chtimes must not run on hits)",
			infoBefore.ModTime(), infoAfter.ModTime())
	}
	if _, err := store.Stat(ctx, key); err != nil {
		t.Fatalf("warm Stat: %v", err)
	}
	if origin.getCalls.Load() != 1 || origin.statCalls.Load() != 0 {
		t.Fatalf("warm hit touched origin: gets=%d stats=%d", origin.getCalls.Load(), origin.statCalls.Load())
	}

	// 3. Re-Put of an already-cached immutable blob preserves the warm local copy
	//    with zero origin Put uploads and zero subsequent origin Gets.
	if k2, sz2, err := store.Put(ctx, bytes.NewReader(payload)); err != nil || k2 != key || sz2 != size {
		t.Fatalf("re-Put = (%q, %d, %v), want (%q, %d, nil)", k2, sz2, err, key, size)
	}
	if origin.putCalls.Load() != originPutsBefore {
		t.Fatalf("duplicate Put uploaded to origin: puts=%d want=%d", origin.putCalls.Load(), originPutsBefore)
	}
	rc3, _, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get after re-Put: %v", err)
	}
	_ = rc3.Close()
	if origin.getCalls.Load() != 1 {
		t.Fatalf("expected re-Put to preserve warm local cache (origin gets=1), got %d", origin.getCalls.Load())
	}

	// 4. Delete removes from both origin and local disk cache.
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := store.Get(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete = %v, want ErrNotFound", err)
	}
	if _, err := store.Stat(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after Delete = %v, want ErrNotFound", err)
	}

	// 5. Async bounded eviction trims least-recently-accessed files when exceeding maxCacheBytes (1024)
	//    while preserving hot entries tracked strictly in memory.
	keys := make([]string, 0, 8)
	for i := range 8 {
		advance(time.Second)
		buf := bytes.Repeat([]byte{byte('a' + i)}, 200)
		k, _, err := store.Put(ctx, bytes.NewReader(buf))
		if err != nil {
			t.Fatalf("Put #%d: %v", i, err)
		}
		rc, _, err := store.Get(ctx, k)
		if err != nil {
			t.Fatalf("Get #%d: %v", i, err)
		}
		_ = rc.Close()
		keys = append(keys, k)
		// Keep key 0 hot via warm Get after key 4 is inserted (before eviction runs).
		if i == 3 {
			advance(time.Second)
			hotRC, _, err := store.Get(ctx, keys[0])
			if err != nil {
				t.Fatalf("hot Get key 0: %v", err)
			}
			_ = hotRC.Close()
		}
	}
	diskBytes := waitForCacheBudget(t, store, 1024)
	if diskBytes > 1024 {
		t.Fatalf("cache disk bytes = %d, exceeds budget 1024", diskBytes)
	}
	// Newest key must still be cached locally.
	if _, err := store.cache.Stat(ctx, keys[len(keys)-1]); err != nil {
		t.Fatalf("expected newest key still cached: %v", err)
	}
}

func TestDiskReadThroughCacheInMemoryLRUPreservesHotEntryWithoutChtimes(t *testing.T) {
	ctx := context.Background()
	origin := &countingOriginStore{inner: NewMemoryStore()}

	var nowMu sync.Mutex
	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	// Budget 800 bytes -> maxEntryBytes = 200 bytes; hysteresis target = 640 bytes (3 entries of 200B).
	store, err := NewDiskReadThroughCache(origin, t.TempDir(), 800, WithClock(clock))
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Fill 4 entries (800B == budget, no eviction yet).
	keys := make([]string, 5)
	for i := range 4 {
		advance(time.Minute)
		buf := bytes.Repeat([]byte{byte('0' + i)}, 200)
		k, _, err := store.Put(ctx, bytes.NewReader(buf))
		if err != nil {
			t.Fatalf("Put #%d: %v", i, err)
		}
		rc, _, err := store.Get(ctx, k)
		if err != nil {
			t.Fatalf("Get #%d: %v", i, err)
		}
		_ = rc.Close()
		keys[i] = k
	}

	// Record key[0]'s on-disk mtime, then advance clock and touch key[0] via warm Get.
	k0Before, err := os.Stat(store.cache.blobPath(keys[0]))
	if err != nil {
		t.Fatalf("stat key[0]: %v", err)
	}
	advance(10 * time.Minute)
	rc, _, err := store.Get(ctx, keys[0])
	if err != nil {
		t.Fatalf("warm Get key[0]: %v", err)
	}
	_ = rc.Close()

	k0After, err := os.Stat(store.cache.blobPath(keys[0]))
	if err != nil {
		t.Fatalf("stat key[0] after warm Get: %v", err)
	}
	if !k0After.ModTime().Equal(k0Before.ModTime()) {
		t.Fatalf("warm Get modified disk mtime: %v -> %v", k0Before.ModTime(), k0After.ModTime())
	}

	// Insert 5th entry (1000B > 800B) to trigger async eviction down to <= 640B (<= 3 entries).
	advance(time.Minute)
	buf4 := bytes.Repeat([]byte{'4'}, 200)
	k4, _, err := store.Put(ctx, bytes.NewReader(buf4))
	if err != nil {
		t.Fatalf("Put #4: %v", err)
	}
	rc4, _, err := store.Get(ctx, k4)
	if err != nil {
		t.Fatalf("Get #4: %v", err)
	}
	_ = rc4.Close()
	keys[4] = k4

	waitForCacheBudget(t, store, 640)

	// Hot key[0] and newest key[4] must survive; untouched oldest key[1] must be evicted.
	if _, err := store.cache.Stat(ctx, keys[0]); err != nil {
		t.Fatalf("expected hot key[0] to survive LRU eviction: %v", err)
	}
	if _, err := store.cache.Stat(ctx, keys[4]); err != nil {
		t.Fatalf("expected newest key[4] to survive LRU eviction: %v", err)
	}
	if _, err := store.cache.Stat(ctx, keys[1]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected untouched oldest key[1] to be evicted, got err=%v", err)
	}
}

func TestDiskReadThroughCacheConcurrentStreamingFill(t *testing.T) {
	ctx := context.Background()
	origin := &countingOriginStore{
		inner:    NewMemoryStore(),
		getDelay: 10 * time.Millisecond,
	}

	// 1 MiB budget -> 256 KiB maxEntryBytes; payload 128 KiB (> 32 KiB stream buffer).
	store, err := NewDiskReadThroughCache(origin, t.TempDir(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	payload := make([]byte, 128<<10)
	for i := range payload {
		payload[i] = byte((i*31 + 17) & 0xff)
	}
	// Seed directly in origin so concurrent store.Get calls exercise cold streaming fill coalescing.
	key, size, err := origin.Put(ctx, bytes.NewReader(payload))
	if err != nil || size != int64(len(payload)) {
		t.Fatalf("origin.Put = (%q, %d, %v)", key, size, err)
	}

	const readers = 16
	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rc, sz, gerr := store.Get(ctx, key)
			if gerr != nil {
				errs <- gerr
				return
			}
			defer rc.Close()
			if sz != int64(len(payload)) {
				errs <- errors.New("unexpected size")
				return
			}
			if _, isFile := rc.(*os.File); !isFile {
				errs <- errors.New("expected *os.File from cached streaming fill")
				return
			}
			got, rerr := io.ReadAll(rc)
			if rerr != nil {
				errs <- rerr
				return
			}
			if !bytes.Equal(got, payload) {
				errs <- errors.New("payload mismatch")
				return
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent Get error: %v", e)
	}
	if got := origin.getCalls.Load(); got != 1 {
		t.Fatalf("origin.getCalls = %d, want 1 (per-shard fill coalescing)", got)
	}
}

type unknownSizeOriginStore struct {
	Store
}

func (u unknownSizeOriginStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	rc, _, err := u.Store.Get(ctx, key)
	return rc, 0, err
}

func TestDiskReadThroughCacheStreamingOverflowFallback(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	origin := unknownSizeOriginStore{Store: mem}

	// Budget 1024 -> maxEntryBytes = 256. Payload 600B > 256B, reported as size 0 by origin.
	store, err := NewDiskReadThroughCache(origin, t.TempDir(), 1024)
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	payload := bytes.Repeat([]byte("Z"), 600)
	key, _, err := mem.Put(ctx, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	rc, _, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get oversized unknown-size blob: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("stitched payload mismatch: len=%d want=%d", len(got), len(payload))
	}
	// Must NOT have been cached on disk because it exceeded maxEntryBytes.
	if _, err := store.cache.Stat(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("oversized blob should not be cached locally, got err=%v", err)
	}
}

func TestDiskReadThroughCacheConcurrentFillEvictAndCloseNoRace(t *testing.T) {
	ctx := context.Background()
	for iter := 0; iter < 10; iter++ {
		origin := NewMemoryStore()
		// Tight 512B budget -> maxEntryBytes 128B, so 100B blobs constantly trigger async eviction.
		store, err := NewDiskReadThroughCache(origin, t.TempDir(), 512)
		if err != nil {
			t.Fatalf("NewDiskReadThroughCache: %v", err)
		}

		keys := make([]string, 16)
		for i := range keys {
			payload := bytes.Repeat([]byte{byte('a' + i)}, 100)
			k, _, err := origin.Put(ctx, bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("origin.Put: %v", err)
			}
			keys[i] = k
		}

		var wg sync.WaitGroup
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for step := 0; step < 24; step++ {
					k := keys[(worker+step)%len(keys)]
					rc, _, gerr := store.Get(ctx, k)
					if gerr == nil && rc != nil {
						_, _ = io.Copy(io.Discard, rc)
						_ = rc.Close()
					}
				}
			}(w)
		}
		// Race Close() directly against concurrent fillAndGet + triggerEvict.
		time.Sleep(time.Millisecond)
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		wg.Wait()
	}
}

func TestDiskReadThroughCacheInvalidateLocalSucceedsOnCanceledContext(t *testing.T) {
	ctx := context.Background()
	origin := NewMemoryStore()
	store, err := NewDiskReadThroughCache(origin, t.TempDir(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	payload := []byte("cached-artwork-bytes")
	key, _, err := origin.Put(ctx, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("origin.Put: %v", err)
	}
	rc, _, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("warm Get: %v", err)
	}
	_, _ = io.Copy(io.Discard, rc)
	_ = rc.Close()

	// Confirm blob is cached on local disk.
	if _, err := store.cache.Stat(ctx, key); err != nil {
		t.Fatalf("expected blob cached on disk before invalidateLocal: %v", err)
	}

	// Cancel ctx and delete from origin, then call invalidateLocal(canceledCtx, key):
	// local disk file must STILL be deleted so no stale cached copy survives!
	_ = origin.Delete(ctx, key)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	store.invalidateLocal(canceledCtx, key)

	if _, err := store.cache.Stat(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("local disk cache still holds stale file after canceled invalidateLocal: err=%v", err)
	}
	if _, _, err := store.Get(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from Get after origin delete + canceled invalidateLocal, got %v", err)
	}
}

func TestDiskReadThroughCacheRunEvictHealsDriftedTotalBytes(t *testing.T) {
	ctx := context.Background()
	origin := NewMemoryStore()
	store, err := NewDiskReadThroughCache(origin, t.TempDir(), 4096)
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	payload := bytes.Repeat([]byte("A"), 256)
	key, _, err := origin.Put(ctx, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("origin.Put: %v", err)
	}
	rc, _, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	_, _ = io.Copy(io.Discard, rc)
	_ = rc.Close()

	// Simulate upward drift of totalBytes above maxCacheBytes while actual cached bytes stay small.
	store.totalBytes.Store(store.maxCacheBytes + 10_000)
	store.runEvict()

	if got := store.totalBytes.Load(); got != int64(len(payload)) {
		t.Fatalf("totalBytes after drift-healing runEvict = %d, want %d", got, len(payload))
	}
	// Cached entry must remain intact because actualTotal <= maxCacheBytes.
	if _, err := store.cache.Stat(ctx, key); err != nil {
		t.Fatalf("expected cached entry retained after drift heal, got err=%v", err)
	}
}

func TestDiskReadThroughCachePutWriteThroughStreamAndDedup(t *testing.T) {
	ctx := context.Background()
	origin := &countingOriginStore{inner: NewMemoryStore()}
	// 1024-byte budget -> maxEntryBytes = 256 bytes.
	store, err := NewDiskReadThroughCache(origin, t.TempDir(), 1024)
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// 1. Fresh *bytes.Reader Put writes through to local cache -> immediate Get hits local disk (0 origin Gets).
	p1 := bytes.Repeat([]byte("W"), 180)
	k1, sz1, err := store.Put(ctx, bytes.NewReader(p1))
	if err != nil || sz1 != 180 {
		t.Fatalf("Put(bytes.Reader) = (%q, %d, %v)", k1, sz1, err)
	}
	rc1, gotSz1, err := store.Get(ctx, k1)
	if err != nil || gotSz1 != 180 {
		t.Fatalf("Get after write-through Put = (%d, %v)", gotSz1, err)
	}
	got1, _ := io.ReadAll(rc1)
	_ = rc1.Close()
	if !bytes.Equal(got1, p1) {
		t.Fatalf("write-through payload mismatch")
	}
	if origin.getCalls.Load() != 0 || origin.putCalls.Load() != 1 {
		t.Fatalf("unexpected origin calls after write-through Put: gets=%d puts=%d", origin.getCalls.Load(), origin.putCalls.Load())
	}

	// 2. Streaming io.Reader Put also writes through without self-eviction.
	p2 := bytes.Repeat([]byte("S"), 150)
	k2, sz2, err := store.Put(ctx, struct{ io.Reader }{bytes.NewReader(p2)})
	if err != nil || sz2 != 150 {
		t.Fatalf("Put(stream) = (%q, %d, %v)", k2, sz2, err)
	}
	// Duplicate stream Put preserves warm local copy.
	if k2Dup, _, err := store.Put(ctx, struct{ io.Reader }{bytes.NewReader(p2)}); err != nil || k2Dup != k2 {
		t.Fatalf("duplicate Put(stream) = (%q, %v), want %q", k2Dup, err, k2)
	}
	rc2, _, err := store.Get(ctx, k2)
	if err != nil {
		t.Fatalf("Get after stream Put: %v", err)
	}
	got2, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if !bytes.Equal(got2, p2) {
		t.Fatalf("stream write-through payload mismatch")
	}
	if origin.getCalls.Load() != 0 {
		t.Fatalf("expected 0 origin Gets after stream write-through, got %d", origin.getCalls.Load())
	}

	// 3. Oversized Put (> maxEntryBytes=256) succeeds on origin without polluting local cache.
	big := bytes.Repeat([]byte("B"), 400)
	kBig, szBig, err := store.Put(ctx, bytes.NewReader(big))
	if err != nil || szBig != 400 {
		t.Fatalf("Put(oversized) = (%q, %d, %v)", kBig, szBig, err)
	}
	if _, err := store.cache.Stat(ctx, kBig); !errors.Is(err, ErrNotFound) {
		t.Fatalf("oversized blob should not be written through to local cache, err=%v", err)
	}

	// 4. Local hit when origin is missing uploads back to origin and keeps local cache warm.
	if err := origin.Delete(ctx, k1); err != nil {
		t.Fatalf("origin.Delete: %v", err)
	}
	putsBeforeHeal := origin.putCalls.Load()
	if k1Healed, _, err := store.Put(ctx, bytes.NewReader(p1)); err != nil || k1Healed != k1 {
		t.Fatalf("healing Put = (%q, %v), want %q", k1Healed, err, k1)
	}
	if origin.putCalls.Load() != putsBeforeHeal+1 {
		t.Fatalf("expected healing Put to upload to origin, puts=%d want=%d", origin.putCalls.Load(), putsBeforeHeal+1)
	}
	if _, err := origin.Stat(ctx, k1); err != nil {
		t.Fatalf("expected origin healed for %q: %v", k1, err)
	}
	if _, err := store.cache.Stat(ctx, k1); err != nil {
		t.Fatalf("expected local cache still warm for %q: %v", k1, err)
	}
}


