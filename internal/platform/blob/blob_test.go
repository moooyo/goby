package blob_test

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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/blob"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type errReader struct {
	prefix []byte
	err    error
	sent   bool
}

func (r *errReader) Read(p []byte) (int, error) {
	if !r.sent && len(r.prefix) > 0 {
		r.sent = true
		n := copy(p, r.prefix)
		return n, nil
	}
	return 0, r.err
}

func TestIsValidKey(t *testing.T) {
	valid := sha256Hex([]byte("goby-clean-room"))
	if !blob.IsValidKey(valid) {
		t.Fatalf("expected %q to be valid", valid)
	}

	cases := []struct {
		name string
		key  string
	}{
		{"empty", ""},
		{"too_short", valid[:63]},
		{"too_long", valid + "0"},
		{"uppercase", strings.ToUpper(valid)},
		{"non_hex", "g" + valid[1:]},
		{"path_traversal", "../" + valid[3:]},
		{"slash", valid[:32] + "/" + valid[33:]},
		{"whitespace", " " + valid[1:]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if blob.IsValidKey(tc.key) {
				t.Errorf("IsValidKey(%q) = true, want false", tc.key)
			}
		})
	}
}

func runStoreConformanceTests(t *testing.T, newStore func(t *testing.T, opts ...blob.Option) blob.Store) {
	t.Helper()

	t.Run("put_get_stat_dedup_walk_delete", func(t *testing.T) {
		ctx := context.Background()
		store := newStore(t)

		payload := []byte("poster-artwork-binary-content")
		wantKey := sha256Hex(payload)

		key1, size1, err := store.Put(ctx, bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("Put 1: %v", err)
		}
		if key1 != wantKey {
			t.Fatalf("key = %q, want %q", key1, wantKey)
		}
		if size1 != int64(len(payload)) {
			t.Fatalf("size = %d, want %d", size1, len(payload))
		}

		// Second identical Put deduplicates.
		key2, size2, err := store.Put(ctx, bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("Put 2 (dedup): %v", err)
		}
		if key2 != wantKey || size2 != int64(len(payload)) {
			t.Fatalf("dedup Put = (%q, %d), want (%q, %d)", key2, size2, wantKey, len(payload))
		}

		// Empty blob is also valid.
		emptyKey, emptySize, err := store.Put(ctx, bytes.NewReader(nil))
		if err != nil {
			t.Fatalf("Put empty: %v", err)
		}
		if emptyKey != sha256Hex(nil) || emptySize != 0 {
			t.Fatalf("empty Put = (%q, %d), want (%q, 0)", emptyKey, emptySize, sha256Hex(nil))
		}

		// Get returns exact bytes and size.
		rc, gotSize, err := store.Get(ctx, wantKey)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		gotBytes, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if gotSize != int64(len(payload)) || !bytes.Equal(gotBytes, payload) {
			t.Fatalf("Get mismatch: size=%d content=%q", gotSize, gotBytes)
		}

		// Stat matches key and size.
		info, err := store.Stat(ctx, wantKey)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if info.Key != wantKey || info.Size != int64(len(payload)) || info.ModTime.IsZero() {
			t.Fatalf("unexpected Stat: %+v", info)
		}

		// Walk sees exactly the two distinct blobs (dedup confirmed).
		seen := make(map[string]blob.BlobInfo)
		if err := store.Walk(ctx, func(bi blob.BlobInfo) error {
			seen[bi.Key] = bi
			return nil
		}); err != nil {
			t.Fatalf("Walk: %v", err)
		}
		if len(seen) != 2 {
			t.Fatalf("Walk saw %d blobs, want 2: %+v", len(seen), seen)
		}
		if _, ok := seen[wantKey]; !ok {
			t.Fatalf("Walk missing %q", wantKey)
		}
		if _, ok := seen[emptyKey]; !ok {
			t.Fatalf("Walk missing empty key %q", emptyKey)
		}

		// Delete removes blob and subsequent Get/Stat/Delete return ErrNotFound.
		if err := store.Delete(ctx, wantKey); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if _, _, err := store.Get(ctx, wantKey); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("Get after Delete err = %v, want ErrNotFound", err)
		}
		if _, err := store.Stat(ctx, wantKey); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("Stat after Delete err = %v, want ErrNotFound", err)
		}
		if err := store.Delete(ctx, wantKey); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("second Delete err = %v, want ErrNotFound", err)
		}
	})

	t.Run("invalid_key_rejection", func(t *testing.T) {
		ctx := context.Background()
		store := newStore(t)

		badKeys := []string{
			"",
			"not-a-sha256",
			strings.ToUpper(sha256Hex([]byte("upper"))),
			"../../etc/passwd" + strings.Repeat("0", 48),
		}
		for _, k := range badKeys {
			if _, _, err := store.Get(ctx, k); !errors.Is(err, blob.ErrInvalidKey) {
				t.Errorf("Get(%q) err = %v, want ErrInvalidKey", k, err)
			}
			if _, err := store.Stat(ctx, k); !errors.Is(err, blob.ErrInvalidKey) {
				t.Errorf("Stat(%q) err = %v, want ErrInvalidKey", k, err)
			}
			if err := store.Delete(ctx, k); !errors.Is(err, blob.ErrInvalidKey) {
				t.Errorf("Delete(%q) err = %v, want ErrInvalidKey", k, err)
			}
		}
	})

	t.Run("max_size_enforcement", func(t *testing.T) {
		ctx := context.Background()
		const limit int64 = 1024
		store := newStore(t, blob.WithMaxBlobBytes(limit))

		exact := bytes.Repeat([]byte("a"), int(limit))
		key, size, err := store.Put(ctx, bytes.NewReader(exact))
		if err != nil {
			t.Fatalf("Put at exact limit failed: %v", err)
		}
		if size != limit || key != sha256Hex(exact) {
			t.Fatalf("Put at exact limit = (%q, %d), want (%q, %d)", key, size, sha256Hex(exact), limit)
		}

		oversize := bytes.Repeat([]byte("b"), int(limit)+1)
		if _, _, err := store.Put(ctx, bytes.NewReader(oversize)); !errors.Is(err, blob.ErrTooLarge) {
			t.Fatalf("Put above limit err = %v, want ErrTooLarge", err)
		}
		if _, err := store.Stat(ctx, sha256Hex(oversize)); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("oversize blob should not be committed; Stat err = %v", err)
		}
	})

	t.Run("context_cancellation", func(t *testing.T) {
		store := newStore(t)
		canceled, cancel := context.WithCancel(context.Background())
		cancel()

		validKey := sha256Hex([]byte("x"))
		if _, _, err := store.Put(canceled, bytes.NewReader([]byte("x"))); !errors.Is(err, context.Canceled) {
			t.Fatalf("Put canceled err = %v, want context.Canceled", err)
		}
		if _, _, err := store.Get(canceled, validKey); !errors.Is(err, context.Canceled) {
			t.Fatalf("Get canceled err = %v, want context.Canceled", err)
		}
		if _, err := store.Stat(canceled, validKey); !errors.Is(err, context.Canceled) {
			t.Fatalf("Stat canceled err = %v, want context.Canceled", err)
		}
		if err := store.Delete(canceled, validKey); !errors.Is(err, context.Canceled) {
			t.Fatalf("Delete canceled err = %v, want context.Canceled", err)
		}
		if err := store.Walk(canceled, func(blob.BlobInfo) error { return nil }); !errors.Is(err, context.Canceled) {
			t.Fatalf("Walk canceled err = %v, want context.Canceled", err)
		}
	})

	t.Run("concurrent_put_dedup_and_read", func(t *testing.T) {
		ctx := context.Background()
		store := newStore(t)

		const workers = 16
		shared := []byte("shared-ass-subtitle-font-payload")
		sharedKey := sha256Hex(shared)

		var wg sync.WaitGroup
		errCh := make(chan error, workers*2)
		for i := 0; i < workers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				// Write shared blob (contention on dedup).
				k, sz, err := store.Put(ctx, bytes.NewReader(shared))
				if err != nil {
					errCh <- fmt.Errorf("worker %d shared Put: %w", i, err)
					return
				}
				if k != sharedKey || sz != int64(len(shared)) {
					errCh <- fmt.Errorf("worker %d shared Put mismatch: %q %d", i, k, sz)
					return
				}

				// Write unique blob and read it back immediately.
				uniq := []byte(fmt.Sprintf("unique-blob-%d", i))
				uk, _, err := store.Put(ctx, bytes.NewReader(uniq))
				if err != nil {
					errCh <- fmt.Errorf("worker %d unique Put: %w", i, err)
					return
				}
				rc, _, err := store.Get(ctx, uk)
				if err != nil {
					errCh <- fmt.Errorf("worker %d Get: %w", i, err)
					return
				}
				got, err := io.ReadAll(rc)
				_ = rc.Close()
				if err != nil || !bytes.Equal(got, uniq) {
					errCh <- fmt.Errorf("worker %d Get mismatch: err=%v got=%q", i, err, got)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Error(err)
		}
	})
}

func TestLocalCAS(t *testing.T) {
	runStoreConformanceTests(t, func(t *testing.T, opts ...blob.Option) blob.Store {
		t.Helper()
		cas, err := blob.NewLocalCAS(t.TempDir(), opts...)
		if err != nil {
			t.Fatalf("NewLocalCAS: %v", err)
		}
		return cas
	})
}

func TestMemoryStore(t *testing.T) {
	runStoreConformanceTests(t, func(t *testing.T, opts ...blob.Option) blob.Store {
		t.Helper()
		return blob.NewMemoryStore(opts...)
	})
}

func TestLocalCASShardedLayoutAndAtomicCleanup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	cas, err := blob.NewLocalCAS(root, blob.WithMaxBlobBytes(64))
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	if cas.MaxBlobBytes() != 64 {
		t.Fatalf("MaxBlobBytes = %d, want 64", cas.MaxBlobBytes())
	}

	payload := []byte("hello-sharded-cas")
	key, size, err := cas.Put(ctx, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if size != int64(len(payload)) {
		t.Fatalf("size = %d, want %d", size, len(payload))
	}

	// Verify exact 2-level sharded path <root>/<key[0:2]>/<key[2:4]>/<key>.
	expectedPath := filepath.Join(root, key[0:2], key[2:4], key)
	raw, err := os.ReadFile(expectedPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", expectedPath, err)
	}
	if !bytes.Equal(raw, payload) {
		t.Fatalf("sharded file content = %q, want %q", raw, payload)
	}

	// Failed Put (reader error and oversize) must leave zero files in .tmp.
	readBoom := errors.New("simulated stream failure")
	if _, _, err := cas.Put(ctx, &errReader{prefix: []byte("partial"), err: readBoom}); !errors.Is(err, readBoom) {
		t.Fatalf("Put error reader = %v, want %v", err, readBoom)
	}
	if _, _, err := cas.Put(ctx, bytes.NewReader(bytes.Repeat([]byte("z"), 65))); !errors.Is(err, blob.ErrTooLarge) {
		t.Fatalf("Put oversize = %v, want ErrTooLarge", err)
	}

	tmpEntries, err := os.ReadDir(filepath.Join(root, ".tmp"))
	if err != nil {
		t.Fatalf("ReadDir(.tmp): %v", err)
	}
	if len(tmpEntries) != 0 {
		t.Fatalf("expected .tmp to be empty after failed writes, found %d files", len(tmpEntries))
	}

	// Walk skips stray files in .tmp and wrongly sharded files.
	if err := os.WriteFile(filepath.Join(root, ".tmp", "inflight-123"), []byte("tmp"), 0o600); err != nil {
		t.Fatalf("write stray tmp file: %v", err)
	}
	strayKey := sha256Hex([]byte("wrong-shard"))
	if err := os.WriteFile(filepath.Join(root, strayKey), []byte("wrong-shard"), 0o600); err != nil {
		t.Fatalf("write stray root file: %v", err)
	}

	var walked []string
	if err := cas.Walk(ctx, func(info blob.BlobInfo) error {
		walked = append(walked, info.Key)
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if len(walked) != 1 || walked[0] != key {
		t.Fatalf("Walk returned %v, want [%s]", walked, key)
	}
}

func TestMarkAndSweepMemoryStoreDeterministic(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := base

	store := blob.NewMemoryStore(blob.WithClock(func() time.Time { return now }))

	// Day 0: write three blobs.
	// - liveOld: referenced in liveKeys, older than grace window -> MUST BE RETAINED.
	// - expiredDead: unreferenced, older than grace window -> MUST BE DELETED.
	// - revivedDead: written on Day 0, re-written on Day 9 (dedup refresh) -> MUST BE RETAINED.
	liveOldKey, _, err := store.Put(ctx, bytes.NewReader([]byte("live-old-blob")))
	if err != nil {
		t.Fatalf("Put liveOld: %v", err)
	}
	expiredPayload := []byte("expired-unreferenced-blob-payload")
	expiredKey, expiredSize, err := store.Put(ctx, bytes.NewReader(expiredPayload))
	if err != nil {
		t.Fatalf("Put expired: %v", err)
	}
	revivedPayload := []byte("revived-shared-font")
	revivedKey, _, err := store.Put(ctx, bytes.NewReader(revivedPayload))
	if err != nil {
		t.Fatalf("Put revived: %v", err)
	}

	// Day 3 (exactly 7 days before GC at Day 10): unreferenced blob at exact grace boundary -> RETAINED.
	now = base.Add(3 * 24 * time.Hour)
	boundaryKey, _, err := store.Put(ctx, bytes.NewReader([]byte("boundary-grace-blob")))
	if err != nil {
		t.Fatalf("Put boundary: %v", err)
	}

	// Day 9 (1 day before GC at Day 10): freshly written in-flight blob & dedup refresh of revivedKey.
	now = base.Add(9 * 24 * time.Hour)
	freshKey, _, err := store.Put(ctx, bytes.NewReader([]byte("fresh-inflight-blob")))
	if err != nil {
		t.Fatalf("Put fresh: %v", err)
	}
	if _, _, err := store.Put(ctx, bytes.NewReader(revivedPayload)); err != nil {
		t.Fatalf("re-Put revived: %v", err)
	}

	// Day 10: run MarkAndSweep with default gracePeriod (0 -> 7 days).
	gcNow := base.Add(10 * 24 * time.Hour)
	liveKeys := map[string]struct{}{
		liveOldKey: {},
	}
	res, err := blob.MarkAndSweep(ctx, store, liveKeys, gcNow, 0)
	if err != nil {
		t.Fatalf("MarkAndSweep: %v", err)
	}

	if res.Scanned != 5 {
		t.Errorf("Scanned = %d, want 5", res.Scanned)
	}
	if res.LiveRetained != 1 {
		t.Errorf("LiveRetained = %d, want 1", res.LiveRetained)
	}
	if res.GraceRetained != 3 {
		t.Errorf("GraceRetained = %d, want 3", res.GraceRetained)
	}
	if res.Deleted != 1 {
		t.Errorf("Deleted = %d, want 1", res.Deleted)
	}
	if res.ReclaimedBytes != expiredSize {
		t.Errorf("ReclaimedBytes = %d, want %d", res.ReclaimedBytes, expiredSize)
	}

	// Verify exact retained vs deleted set.
	for _, retained := range []string{liveOldKey, boundaryKey, freshKey, revivedKey} {
		if _, err := store.Stat(ctx, retained); err != nil {
			t.Errorf("expected key %q to be retained, Stat err = %v", retained, err)
		}
	}
	if _, err := store.Stat(ctx, expiredKey); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("expected expired key %q to be deleted, Stat err = %v", expiredKey, err)
	}
}

func TestMarkAndSweepLocalCAS(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	cas, err := blob.NewLocalCAS(root)
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	liveKey, _, err := cas.Put(ctx, bytes.NewReader([]byte("local-live-old")))
	if err != nil {
		t.Fatalf("Put live: %v", err)
	}
	expiredPayload := []byte("local-expired-unreferenced")
	expiredKey, expiredSize, err := cas.Put(ctx, bytes.NewReader(expiredPayload))
	if err != nil {
		t.Fatalf("Put expired: %v", err)
	}
	recentKey, _, err := cas.Put(ctx, bytes.NewReader([]byte("local-recent-inflight")))
	if err != nil {
		t.Fatalf("Put recent: %v", err)
	}

	now := time.Now().UTC()
	oldTime := now.Add(-blob.DefaultGCGracePeriod - time.Hour)
	for _, k := range []string{liveKey, expiredKey} {
		p := filepath.Join(root, k[0:2], k[2:4], k)
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("Chtimes(%s): %v", k, err)
		}
	}

	res, err := blob.MarkAndSweep(ctx, cas, map[string]struct{}{liveKey: {}}, now, blob.DefaultGCGracePeriod)
	if err != nil {
		t.Fatalf("MarkAndSweep: %v", err)
	}
	if res.Scanned != 3 || res.LiveRetained != 1 || res.GraceRetained != 1 || res.Deleted != 1 || res.ReclaimedBytes != expiredSize {
		t.Fatalf("unexpected GCResult: %+v", res)
	}

	if _, err := cas.Stat(ctx, liveKey); err != nil {
		t.Errorf("live blob was deleted: %v", err)
	}
	if _, err := cas.Stat(ctx, recentKey); err != nil {
		t.Errorf("within-grace blob was deleted: %v", err)
	}
	if _, err := cas.Stat(ctx, expiredKey); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("expired blob was not deleted: %v", err)
	}
}

type walkHookStore struct {
	blob.Store
	cond   blob.ConditionalDeleter
	onWalk func(info blob.BlobInfo)
}

func (w *walkHookStore) Walk(ctx context.Context, fn func(blob.BlobInfo) error) error {
	return w.Store.Walk(ctx, func(info blob.BlobInfo) error {
		if w.onWalk != nil {
			w.onWalk(info)
		}
		return fn(info)
	})
}

func (w *walkHookStore) DeleteIfOlderThan(ctx context.Context, key string, cutoff time.Time) (bool, error) {
	return w.cond.DeleteIfOlderThan(ctx, key, cutoff)
}

func TestMarkAndSweepTOCTOUConcurrentPutRetainsRefreshedBlob(t *testing.T) {
	ctx := context.Background()
	payload := []byte("re-uploaded-between-walk-and-delete-payload")

	t.Run("memory_store", func(t *testing.T) {
		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		now := base
		store := blob.NewMemoryStore(blob.WithClock(func() time.Time { return now }))

		key, _, err := store.Put(ctx, bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("Put initial: %v", err)
		}

		gcNow := base.Add(10 * 24 * time.Hour)
		now = gcNow

		refreshed := false
		hooked := &walkHookStore{
			Store: store,
			cond:  store,
			onWalk: func(info blob.BlobInfo) {
				if info.Key == key && !refreshed {
					refreshed = true
					// Simulate concurrent Put arriving after Walk observed the stale ModTime
					// and before MarkAndSweep attempts DeleteIfOlderThan.
					if _, _, putErr := store.Put(ctx, bytes.NewReader(payload)); putErr != nil {
						t.Errorf("concurrent Put during Walk: %v", putErr)
					}
				}
			},
		}

		res, err := blob.MarkAndSweep(ctx, hooked, map[string]struct{}{}, gcNow, blob.DefaultGCGracePeriod)
		if err != nil {
			t.Fatalf("MarkAndSweep: %v", err)
		}
		if res.Deleted != 0 || res.GraceRetained != 1 {
			t.Fatalf("expected refreshed blob to be retained (Deleted=0, GraceRetained=1), got %+v", res)
		}
		if _, err := store.Stat(ctx, key); err != nil {
			t.Fatalf("refreshed blob was lost: %v", err)
		}
	})

	t.Run("local_cas_deterministic_and_race", func(t *testing.T) {
		root := t.TempDir()
		gcNow := time.Now().UTC()
		cas, err := blob.NewLocalCAS(root, blob.WithClock(func() time.Time { return gcNow }))
		if err != nil {
			t.Fatalf("NewLocalCAS: %v", err)
		}

		key, _, err := cas.Put(ctx, bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("Put initial: %v", err)
		}
		oldTime := gcNow.Add(-blob.DefaultGCGracePeriod - 2*time.Hour)
		p := filepath.Join(root, key[0:2], key[2:4], key)
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}

		refreshed := false
		hooked := &walkHookStore{
			Store: cas,
			cond:  cas,
			onWalk: func(info blob.BlobInfo) {
				if info.Key == key && !refreshed {
					refreshed = true
					if _, _, putErr := cas.Put(ctx, bytes.NewReader(payload)); putErr != nil {
						t.Errorf("concurrent LocalCAS Put during Walk: %v", putErr)
					}
				}
			},
		}

		res, err := blob.MarkAndSweep(ctx, hooked, map[string]struct{}{}, gcNow, blob.DefaultGCGracePeriod)
		if err != nil {
			t.Fatalf("MarkAndSweep: %v", err)
		}
		if res.Deleted != 0 || res.GraceRetained != 1 {
			t.Fatalf("expected LocalCAS refreshed blob retained (Deleted=0, GraceRetained=1), got %+v", res)
		}
		rc, _, err := cas.Get(ctx, key)
		if err != nil {
			t.Fatalf("Get after GC: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, payload) {
			t.Fatalf("blob content corrupted after GC race: got %q", got)
		}

		// Concurrent stress under -race: repeated Put refreshes racing with MarkAndSweep.
		var wg sync.WaitGroup
		stop := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _, _ = cas.Put(ctx, bytes.NewReader(payload))
				}
			}
		}()
		for i := 0; i < 8; i++ {
			if _, err := blob.MarkAndSweep(ctx, cas, map[string]struct{}{}, gcNow, blob.DefaultGCGracePeriod); err != nil {
				close(stop)
				wg.Wait()
				t.Fatalf("stress MarkAndSweep iter %d: %v", i, err)
			}
		}
		close(stop)
		wg.Wait()
		if _, err := cas.Stat(ctx, key); err != nil {
			t.Fatalf("live refreshed blob missing after concurrent stress: %v", err)
		}
	})
}

func TestLocalCASStartupSweepsStaleTmpPutFiles(t *testing.T) {
	root := t.TempDir()
	tmpDir := filepath.Join(root, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	stalePut := filepath.Join(tmpDir, "put-stale-crash")
	freshPut := filepath.Join(tmpDir, "put-fresh-inflight")
	otherOld := filepath.Join(tmpDir, "keep-other-file")

	for _, f := range []string{stalePut, freshPut, otherOld} {
		if err := os.WriteFile(f, []byte("tmp"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", f, err)
		}
	}
	staleTime := now.Add(-2 * time.Hour)
	freshTime := now.Add(-5 * time.Minute)
	if err := os.Chtimes(stalePut, staleTime, staleTime); err != nil {
		t.Fatalf("Chtimes stalePut: %v", err)
	}
	if err := os.Chtimes(otherOld, staleTime, staleTime); err != nil {
		t.Fatalf("Chtimes otherOld: %v", err)
	}
	if err := os.Chtimes(freshPut, freshTime, freshTime); err != nil {
		t.Fatalf("Chtimes freshPut: %v", err)
	}

	if _, err := blob.NewLocalCAS(root, blob.WithClock(func() time.Time { return now })); err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	if _, err := os.Stat(stalePut); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale put-* file to be swept on startup, Stat err = %v", err)
	}
	if _, err := os.Stat(freshPut); err != nil {
		t.Fatalf("expected fresh put-* file to be retained, Stat err = %v", err)
	}
	if _, err := os.Stat(otherOld); err != nil {
		t.Fatalf("expected non-put-* file to be untouched, Stat err = %v", err)
	}
}

func TestLocalCASMinGracePeriodFloorAndOverride(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// Default LocalCAS enforces a 1-hour minimum GC grace floor so accidental
	// tiny grace values (e.g. 1ms) cannot delete in-flight writes.
	cas, err := blob.NewLocalCAS(root)
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	if got := cas.MinGracePeriod(); got != time.Hour {
		t.Fatalf("MinGracePeriod() = %v, want 1h", got)
	}

	key, _, err := cas.Put(ctx, bytes.NewReader([]byte("recent-local-blob")))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	now := time.Now().UTC()
	fiveMinAgo := now.Add(-5 * time.Minute)
	p := filepath.Join(root, key[0:2], key[2:4], key)
	if err := os.Chtimes(p, fiveMinAgo, fiveMinAgo); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	res, err := blob.MarkAndSweep(ctx, cas, map[string]struct{}{}, now, time.Millisecond)
	if err != nil {
		t.Fatalf("MarkAndSweep(1ms): %v", err)
	}
	if res.Deleted != 0 || res.GraceRetained != 1 {
		t.Fatalf("expected 1h floor to retain 5m-old blob, got %+v", res)
	}
	if _, err := cas.Stat(ctx, key); err != nil {
		t.Fatalf("5m-old blob was deleted despite 1h floor: %v", err)
	}

	// Explicit WithMinGracePeriod(0) override enables fast unit-test GC.
	fastCAS, err := blob.NewLocalCAS(root, blob.WithMinGracePeriod(0))
	if err != nil {
		t.Fatalf("NewLocalCAS(0): %v", err)
	}
	if got := fastCAS.MinGracePeriod(); got != 0 {
		t.Fatalf("fastCAS.MinGracePeriod() = %v, want 0", got)
	}
	resFast, err := blob.MarkAndSweep(ctx, fastCAS, map[string]struct{}{}, now, time.Millisecond)
	if err != nil {
		t.Fatalf("MarkAndSweep(fast): %v", err)
	}
	if resFast.Deleted != 1 {
		t.Fatalf("expected fastCAS override to delete 5m-old blob under 1ms grace, got %+v", resFast)
	}
}

type midWalkPinStore struct {
	*blob.MemoryStore
	onWalk func()
}

func (s *midWalkPinStore) Walk(ctx context.Context, fn func(blob.BlobInfo) error) error {
	return s.MemoryStore.Walk(ctx, func(info blob.BlobInfo) error {
		if s.onWalk != nil {
			s.onWalk()
			s.onWalk = nil
		}
		return fn(info)
	})
}

func TestGCPinningProtectsBlobsAndCleansUpExpiredPins(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("local_cas_cross_instance_and_crash_safe_expiry", func(t *testing.T) {
		root := t.TempDir()
		curNow := base
		clock := func() time.Time { return curNow }

		casA, err := blob.NewLocalCAS(root, blob.WithClock(clock), blob.WithMinGracePeriod(0))
		if err != nil {
			t.Fatalf("NewLocalCAS(A): %v", err)
		}
		casB, err := blob.NewLocalCAS(root, blob.WithClock(clock), blob.WithMinGracePeriod(0))
		if err != nil {
			t.Fatalf("NewLocalCAS(B): %v", err)
		}

		key, _, err := casA.Put(ctx, bytes.NewReader([]byte("pinned-custom-poster")))
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		oldTime := base.Add(-10 * 24 * time.Hour)
		blobFile := filepath.Join(root, key[0:2], key[2:4], key)
		if err := os.Chtimes(blobFile, oldTime, oldTime); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}

		// Pin from instance A (e.g. backup CLI), run MarkAndSweep from instance B (e.g. server).
		pin, err := casA.PinKeys(ctx, []string{key}, 2*time.Hour)
		if err != nil {
			t.Fatalf("PinKeys: %v", err)
		}

		res, err := blob.MarkAndSweep(ctx, casB, map[string]struct{}{}, base, 24*time.Hour)
		if err != nil {
			t.Fatalf("MarkAndSweep(pinned): %v", err)
		}
		if res.Deleted != 0 || res.PinnedRetained != 1 {
			t.Fatalf("expected pinned blob retained, got %+v", res)
		}
		if _, err := casB.Stat(ctx, key); err != nil {
			t.Fatalf("pinned blob was deleted: %v", err)
		}

		// Simulate process crash (pin never Released) and advance time past pin TTL.
		_ = pin
		afterExpiry := base.Add(3 * time.Hour)
		resExpired, err := blob.MarkAndSweep(ctx, casB, map[string]struct{}{}, afterExpiry, 24*time.Hour)
		if err != nil {
			t.Fatalf("MarkAndSweep(expired pin): %v", err)
		}
		if resExpired.Deleted != 1 || resExpired.PinnedRetained != 0 {
			t.Fatalf("expected expired pin to be swept and blob deleted, got %+v", resExpired)
		}
		// Verify expired pin file was removed from .pins directory.
		entries, err := os.ReadDir(filepath.Join(root, ".pins"))
		if err != nil {
			t.Fatalf("ReadDir(.pins): %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected .pins dir empty after crash-safe expiry sweep, got %d files", len(entries))
		}
	})

	t.Run("memory_store_release_and_mid_walk_pin_race", func(t *testing.T) {
		curNow := base.Add(-10 * 24 * time.Hour)
		ms := blob.NewMemoryStore(blob.WithClock(func() time.Time { return curNow }))
		key, _, err := ms.Put(ctx, bytes.NewReader([]byte("old-artwork-bytes")))
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		curNow = base

		// Pin arrives AFTER MarkAndSweep begins Walk, right before Delete.
		var handle blob.GCPinHandle
		wrapped := &midWalkPinStore{
			MemoryStore: ms,
			onWalk: func() {
				var perr error
				handle, perr = ms.PinKeys(ctx, []string{key}, time.Hour)
				if perr != nil {
					t.Errorf("mid-walk PinKeys: %v", perr)
				}
			},
		}
		res, err := blob.MarkAndSweep(ctx, wrapped, map[string]struct{}{}, base, 24*time.Hour)
		if err != nil {
			t.Fatalf("MarkAndSweep(mid-walk pin): %v", err)
		}
		if res.Deleted != 0 || res.PinnedRetained != 1 {
			t.Fatalf("expected mid-walk pin to retain blob, got %+v", res)
		}
		if handle == nil {
			t.Fatal("expected mid-walk pin handle")
		}
		if err := handle.Release(ctx); err != nil {
			t.Fatalf("Release: %v", err)
		}

		resAfter, err := blob.MarkAndSweep(ctx, ms, map[string]struct{}{}, base, 24*time.Hour)
		if err != nil {
			t.Fatalf("MarkAndSweep(after release): %v", err)
		}
		if resAfter.Deleted != 1 {
			t.Fatalf("expected blob reclaimed after pin Release, got %+v", resAfter)
		}
	})
}
