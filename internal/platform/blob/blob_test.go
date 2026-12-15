package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestStorePutGetStatDeleteWalk(t *testing.T) {
	ctx := context.Background()
	for name, makeStore := range map[string]func(t *testing.T) Store{
		"memory": func(t *testing.T) Store { return NewMemoryStore() },
		"local": func(t *testing.T) Store {
			s, err := NewLocalCAS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := makeStore(t)
			payload := []byte("hello goby blob store")
			key, size, err := s.Put(ctx, bytes.NewReader(payload))
			if err != nil || !IsValidKey(key) || size != int64(len(payload)) {
				t.Fatalf("Put = (%q, %d, %v)", key, size, err)
			}
			// Dedup put returns same key.
			key2, size2, err := s.Put(ctx, bytes.NewReader(payload))
			if err != nil || key2 != key || size2 != size {
				t.Fatalf("dedup Put = (%q, %d, %v)", key2, size2, err)
			}
			rc, gotSize, err := s.Get(ctx, key)
			if err != nil || gotSize != size {
				t.Fatalf("Get = (%d, %v)", gotSize, err)
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if !bytes.Equal(got, payload) {
				t.Fatalf("Get payload mismatch: %q", got)
			}
			info, err := s.Stat(ctx, key)
			if err != nil || info.Size != size || info.Key != key {
				t.Fatalf("Stat = (%+v, %v)", info, err)
			}
			var walked []string
			if err := s.Walk(ctx, func(bi BlobInfo) error {
				walked = append(walked, bi.Key)
				return nil
			}); err != nil || len(walked) != 1 || walked[0] != key {
				t.Fatalf("Walk = (%v, %v)", walked, err)
			}
			if err := s.Delete(ctx, key); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if _, _, err := s.Get(ctx, key); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get after Delete err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestStoreMaxBlobBytes(t *testing.T) {
	ctx := context.Background()
	s, err := NewLocalCAS(t.TempDir(), WithMaxBlobBytes(16))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(ctx, bytes.NewReader(bytes.Repeat([]byte("a"), 17))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Put oversized err = %v, want ErrTooLarge", err)
	}
}

func TestDerivativeCachePutGetAndPruneToBudget(t *testing.T) {
	dc, err := NewDerivativeCache(t.TempDir(), 20)
	if err != nil {
		t.Fatal(err)
	}
	p1, err := dc.Put(10, 1, "index", "idx.bin", bytes.Repeat([]byte("1"), 12))
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(p1, old, old)

	if _, err := dc.Put(11, 2, "bif", "trickplay.bif", bytes.Repeat([]byte("2"), 12)); err != nil {
		t.Fatal(err)
	}
	if got, err := dc.Get(11, 2, "bif", "trickplay.bif"); err != nil || len(got) != 12 {
		t.Fatalf("Get derivative = (%d, %v)", len(got), err)
	}
	removed, freed, err := dc.PruneToBudget()
	if err != nil || removed != 1 || freed != 12 {
		t.Fatalf("PruneToBudget = (%d, %d, %v), want (1, 12, nil)", removed, freed, err)
	}
	if _, err := dc.Get(10, 1, "index", "idx.bin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected oldest derivative evicted, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dc.Path(11, 2, "bif", "trickplay.bif"))); err != nil {
		t.Fatalf("expected newer derivative preserved: %v", err)
	}
}

type errStubStore struct {
	err error
}

func (e errStubStore) Put(context.Context, io.Reader) (string, int64, error) { return "", 0, e.err }
func (e errStubStore) Get(context.Context, string) (io.ReadCloser, int64, error) {
	return nil, 0, e.err
}
func (e errStubStore) Stat(context.Context, string) (BlobInfo, error)   { return BlobInfo{}, e.err }
func (e errStubStore) Delete(context.Context, string) error             { return e.err }
func (e errStubStore) Walk(context.Context, func(BlobInfo) error) error { return e.err }

func TestLayeredStorePutGetStatDeleteWalk(t *testing.T) {
	ctx := context.Background()
	primaryTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fallbackTime := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	primary := NewMemoryStore(WithClock(func() time.Time { return primaryTime }))
	fallback := NewMemoryStore(WithClock(func() time.Time { return fallbackTime }))
	layered := NewLayeredStore(primary, fallback)

	// Put writes only to primary, never to fallback.
	customPayload := []byte("custom-curated-poster-bytes")
	customKey, customSize, err := layered.Put(ctx, bytes.NewReader(customPayload))
	if err != nil || customSize != int64(len(customPayload)) {
		t.Fatalf("layered.Put = (%q, %d, %v)", customKey, customSize, err)
	}
	if _, err := primary.Stat(ctx, customKey); err != nil {
		t.Fatalf("expected custom key in primary: %v", err)
	}
	if _, err := fallback.Stat(ctx, customKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected custom key absent from fallback, got %v", err)
	}

	// Put a derived-only blob directly in fallback.
	derivedPayload := []byte("derived-subtitle-vtt")
	derivedKey, _, err := fallback.Put(ctx, bytes.NewReader(derivedPayload))
	if err != nil {
		t.Fatalf("fallback.Put: %v", err)
	}

	// Put a shared duplicate key in both stores to verify primary precedence & Walk dedup.
	sharedPayload := []byte("shared-blob-content")
	sharedKey, _, err := primary.Put(ctx, bytes.NewReader(sharedPayload))
	if err != nil {
		t.Fatalf("primary.Put(shared): %v", err)
	}
	if _, _, err := fallback.Put(ctx, bytes.NewReader(sharedPayload)); err != nil {
		t.Fatalf("fallback.Put(shared): %v", err)
	}

	// Get and Stat succeed for both primary-only and fallback-only keys.
	for _, tc := range []struct {
		name    string
		key     string
		want    []byte
		wantMod time.Time
	}{
		{"primary", customKey, customPayload, primaryTime},
		{"fallback", derivedKey, derivedPayload, fallbackTime},
		{"shared-prefers-primary", sharedKey, sharedPayload, primaryTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, sz, err := layered.Get(ctx, tc.key)
			if err != nil || sz != int64(len(tc.want)) {
				t.Fatalf("Get(%s) = (%d, %v)", tc.key, sz, err)
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("Get payload = %q, want %q", got, tc.want)
			}
			info, err := layered.Stat(ctx, tc.key)
			if err != nil || info.Key != tc.key || info.Size != int64(len(tc.want)) || !info.ModTime.Equal(tc.wantMod) {
				t.Fatalf("Stat(%s) = (%+v, %v), want mod=%v", tc.key, info, err, tc.wantMod)
			}
		})
	}

	// Missing key returns ErrNotFound; invalid key returns ErrInvalidKey.
	missingKey := strings.Repeat("a", 64)
	if _, _, err := layered.Get(ctx, missingKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing = %v, want ErrNotFound", err)
	}
	if _, err := layered.Stat(ctx, missingKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing = %v, want ErrNotFound", err)
	}
	if err := layered.Delete(ctx, missingKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete missing = %v, want ErrNotFound", err)
	}
	if _, _, err := layered.Get(ctx, "bad-key"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Get invalid = %v, want ErrInvalidKey", err)
	}
	if _, err := layered.Stat(ctx, "bad-key"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Stat invalid = %v, want ErrInvalidKey", err)
	}
	if err := layered.Delete(ctx, "bad-key"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Delete invalid = %v, want ErrInvalidKey", err)
	}

	// Walk returns primary + deduplicated fallback keys (primary metadata wins on duplicates).
	walked := make(map[string]BlobInfo)
	var walkedCount int
	if err := layered.Walk(ctx, func(bi BlobInfo) error {
		walked[bi.Key] = bi
		walkedCount++
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if walkedCount != 3 || len(walked) != 3 {
		t.Fatalf("Walk visited %d entries (%d unique), want 3", walkedCount, len(walked))
	}
	if !walked[sharedKey].ModTime.Equal(primaryTime) {
		t.Fatalf("Walk shared ModTime = %v, want primaryTime %v", walked[sharedKey].ModTime, primaryTime)
	}

	// Walk stops early when callback returns error.
	stopErr := errors.New("stop")
	var earlyCount int
	if err := layered.Walk(ctx, func(BlobInfo) error {
		earlyCount++
		return stopErr
	}); !errors.Is(err, stopErr) || earlyCount != 1 {
		t.Fatalf("Walk early stop = (%d, %v), want (1, stop)", earlyCount, err)
	}
	if err := layered.Walk(ctx, nil); err != nil {
		t.Fatalf("Walk(nil) = %v", err)
	}

	// Delete removes from primary first; fallback-only key deletes from fallback.
	if err := layered.Delete(ctx, customKey); err != nil {
		t.Fatalf("Delete(customKey): %v", err)
	}
	if _, err := primary.Stat(ctx, customKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("customKey still in primary after Delete: %v", err)
	}
	if err := layered.Delete(ctx, derivedKey); err != nil {
		t.Fatalf("Delete(derivedKey): %v", err)
	}
	if _, err := fallback.Stat(ctx, derivedKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("derivedKey still in fallback after Delete: %v", err)
	}
	if err := layered.Delete(ctx, derivedKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Delete(derivedKey) = %v, want ErrNotFound", err)
	}

	// Non-ErrNotFound errors from primary must not silently fall back.
	boom := errors.New("pg connection reset")
	brokenLayered := NewLayeredStore(errStubStore{err: boom}, fallback)
	if _, _, err := brokenLayered.Get(ctx, sharedKey); !errors.Is(err, boom) {
		t.Fatalf("broken Get = %v, want %v", err, boom)
	}
	if _, err := brokenLayered.Stat(ctx, sharedKey); !errors.Is(err, boom) {
		t.Fatalf("broken Stat = %v, want %v", err, boom)
	}
	if err := brokenLayered.Delete(ctx, sharedKey); !errors.Is(err, boom) {
		t.Fatalf("broken Delete = %v, want %v", err, boom)
	}

	// Nil primary / nil fallback / nil receiver edge cases.
	fallbackOnly := NewLayeredStore(nil, fallback)
	if _, _, err := fallbackOnly.Put(ctx, bytes.NewReader([]byte("x"))); err == nil {
		t.Fatal("expected error on Put with nil primary")
	}
	if rc, _, err := fallbackOnly.Get(ctx, sharedKey); err != nil {
		t.Fatalf("fallbackOnly.Get: %v", err)
	} else {
		_ = rc.Close()
	}
	if _, err := fallbackOnly.Stat(ctx, sharedKey); err != nil {
		t.Fatalf("fallbackOnly.Stat: %v", err)
	}
	var fbKeys []string
	if err := fallbackOnly.Walk(ctx, func(bi BlobInfo) error {
		fbKeys = append(fbKeys, bi.Key)
		return nil
	}); err != nil || len(fbKeys) != 1 || fbKeys[0] != sharedKey {
		t.Fatalf("fallbackOnly.Walk = (%v, %v)", fbKeys, err)
	}

	var nilLayered *LayeredStore
	if _, _, err := nilLayered.Put(ctx, bytes.NewReader([]byte("x"))); err == nil {
		t.Fatal("nilLayered.Put should error")
	}
	if _, _, err := nilLayered.Get(ctx, sharedKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nilLayered.Get = %v, want ErrNotFound", err)
	}
	if _, err := nilLayered.Stat(ctx, sharedKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nilLayered.Stat = %v, want ErrNotFound", err)
	}
	if err := nilLayered.Delete(ctx, sharedKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nilLayered.Delete = %v, want ErrNotFound", err)
	}
	if err := nilLayered.Walk(ctx, func(BlobInfo) error { return nil }); err != nil {
		t.Fatalf("nilLayered.Walk = %v", err)
	}
}

func TestPGCustomBlobStoreEdgeCases(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	validKey := strings.Repeat("b", 64)

	s := NewPGCustomBlobStore(nil, WithMaxBlobBytes(32))
	if s.maxBlobBytes != 32 {
		t.Fatalf("maxBlobBytes = %d, want 32", s.maxBlobBytes)
	}

	// Nil reader -> io.ErrUnexpectedEOF.
	if _, _, err := s.Put(ctx, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Put(nil) = %v, want io.ErrUnexpectedEOF", err)
	}
	// Nil pool -> explicit error on Put, Get, Stat, Delete, Walk.
	if _, _, err := s.Put(ctx, bytes.NewReader([]byte("abc"))); err == nil {
		t.Fatal("Put with nil pool should fail")
	}
	if _, _, err := s.Get(ctx, validKey); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Get with nil pool = %v, want nil-pool error", err)
	}
	if _, err := s.Stat(ctx, validKey); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Stat with nil pool = %v, want nil-pool error", err)
	}
	if err := s.Delete(ctx, validKey); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Delete with nil pool = %v, want nil-pool error", err)
	}
	if err := s.Walk(ctx, func(BlobInfo) error { return nil }); err == nil {
		t.Fatal("Walk with nil pool and non-nil fn should fail")
	}
	if err := s.Walk(ctx, nil); err != nil {
		t.Fatalf("Walk(nil fn) = %v, want nil", err)
	}

	// Invalid key rejected with ErrInvalidKey even before DB access.
	if _, _, err := s.Get(ctx, "not-a-sha256"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Get invalid key = %v, want ErrInvalidKey", err)
	}
	if _, err := s.Stat(ctx, "not-a-sha256"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Stat invalid key = %v, want ErrInvalidKey", err)
	}
	if err := s.Delete(ctx, "not-a-sha256"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Delete invalid key = %v, want ErrInvalidKey", err)
	}

	// Canceled context short-circuits all operations.
	if _, _, err := s.Put(canceledCtx, bytes.NewReader([]byte("abc"))); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled = %v, want context.Canceled", err)
	}
	if _, _, err := s.Get(canceledCtx, validKey); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get canceled = %v, want context.Canceled", err)
	}
	if _, err := s.Stat(canceledCtx, validKey); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat canceled = %v, want context.Canceled", err)
	}
	if err := s.Delete(canceledCtx, validKey); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete canceled = %v, want context.Canceled", err)
	}
	if err := s.Walk(canceledCtx, func(BlobInfo) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Walk canceled = %v, want context.Canceled", err)
	}

	// Nil receiver handled cleanly without panic.
	var nilStore *PGCustomBlobStore
	if _, _, err := nilStore.Put(ctx, bytes.NewReader([]byte("x"))); err == nil {
		t.Fatal("nilStore.Put should fail")
	}
	if _, _, err := nilStore.Get(ctx, validKey); err == nil {
		t.Fatal("nilStore.Get should fail")
	}
	if _, err := nilStore.Stat(ctx, validKey); err == nil {
		t.Fatal("nilStore.Stat should fail")
	}
	if err := nilStore.Delete(ctx, validKey); err == nil {
		t.Fatal("nilStore.Delete should fail")
	}
	if err := nilStore.Walk(ctx, func(BlobInfo) error { return nil }); err == nil {
		t.Fatal("nilStore.Walk should fail")
	}
}

func TestBuildStoresNilPool(t *testing.T) {
	ctx := context.Background()
	custom, derived, reader, err := BuildStores(StoreConfig{BlobDir: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("BuildStores(nil pool): %v", err)
	}
	key1, _, err := custom.Put(ctx, bytes.NewReader([]byte("one")))
	if err != nil {
		t.Fatalf("custom.Put: %v", err)
	}
	key2, _, err := derived.Put(ctx, bytes.NewReader([]byte("two")))
	if err != nil {
		t.Fatalf("derived.Put: %v", err)
	}
	var keys []string
	if err := reader.Walk(ctx, func(bi BlobInfo) error {
		keys = append(keys, bi.Key)
		return nil
	}); err != nil {
		t.Fatalf("reader.Walk: %v", err)
	}
	sort.Strings(keys)
	want := []string{key1, key2}
	sort.Strings(want)
	if len(keys) != 2 || keys[0] != want[0] || keys[1] != want[1] {
		t.Fatalf("reader.Walk keys = %v, want %v", keys, want)
	}
}
