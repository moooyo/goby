package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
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
}

func (c *countingOriginStore) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	c.putCalls.Add(1)
	return c.inner.Put(ctx, r)
}

func (c *countingOriginStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	c.getCalls.Add(1)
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

func TestDiskReadThroughCacheHitMissInvalidationAndEviction(t *testing.T) {
	ctx := context.Background()
	origin := &countingOriginStore{inner: NewMemoryStore()}

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	cacheDir := t.TempDir()
	// 1024-byte budget -> maxEntryBytes = 256 bytes.
	store, err := NewDiskReadThroughCache(origin, cacheDir, 1024, WithClock(clock))
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}

	payload := bytes.Repeat([]byte("A"), 200)
	key, size, err := store.Put(ctx, bytes.NewReader(payload))
	if err != nil || size != 200 {
		t.Fatalf("Put = (%q, %d, %v)", key, size, err)
	}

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

	// 2. Warm Get and Stat hit local disk without touching origin.
	rc2, sz2, err := store.Get(ctx, key)
	if err != nil || sz2 != 200 {
		t.Fatalf("warm Get = (%d, %v)", sz2, err)
	}
	_ = rc2.Close()
	if _, err := store.Stat(ctx, key); err != nil {
		t.Fatalf("warm Stat: %v", err)
	}
	if origin.getCalls.Load() != 1 || origin.statCalls.Load() != 0 {
		t.Fatalf("warm hit touched origin: gets=%d stats=%d", origin.getCalls.Load(), origin.statCalls.Load())
	}

	// 3. Re-Put invalidates local cache entry so next Get reads through fresh.
	if _, _, err := store.Put(ctx, bytes.NewReader(payload)); err != nil {
		t.Fatalf("re-Put: %v", err)
	}
	rc3, _, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get after re-Put: %v", err)
	}
	_ = rc3.Close()
	if origin.getCalls.Load() != 2 {
		t.Fatalf("expected re-Put to invalidate local cache (origin gets=2), got %d", origin.getCalls.Load())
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

	// 5. Bounded eviction trims oldest files when exceeding maxCacheBytes (1024).
	keys := make([]string, 0, 8)
	for i := range 8 {
		now = now.Add(time.Second)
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
	}
	var diskBytes int64
	_ = store.cache.Walk(ctx, func(info BlobInfo) error {
		diskBytes += info.Size
		return nil
	})
	if diskBytes > 1024 {
		t.Fatalf("cache disk bytes = %d, exceeds budget 1024", diskBytes)
	}
	// Newest key must still be cached locally.
	if _, err := store.cache.Stat(ctx, keys[len(keys)-1]); err != nil {
		t.Fatalf("expected newest key still cached: %v", err)
	}
}
