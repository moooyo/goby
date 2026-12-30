package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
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

func TestResolveNodeStoresWithoutPostgresSharesMemoryStore(t *testing.T) {
	ctx := context.Background()
	custom, derived, artwork, err := ResolveNodeStores(StoreConfig{}, nil, nil, nil)
	if err != nil || artwork != nil {
		t.Fatalf("ResolveNodeStores(nil pool): artwork=%v err=%v", artwork, err)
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
	if err := derived.Walk(ctx, func(bi BlobInfo) error {
		keys = append(keys, bi.Key)
		return nil
	}); err != nil {
		t.Fatalf("derived.Walk: %v", err)
	}
	sort.Strings(keys)
	want := []string{key1, key2}
	sort.Strings(want)
	if len(keys) != 2 || keys[0] != want[0] || keys[1] != want[1] {
		t.Fatalf("derived.Walk keys = %v, want %v", keys, want)
	}
}

func TestSidecarAndRangeOpener(t *testing.T) {
	ctx := context.Background()
	cas, err := NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	stores := []struct {
		name  string
		store Store
	}{
		{name: "LocalCAS", store: cas},
		{name: "MemoryStore", store: NewMemoryStore()},
	}

	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	manifest := []byte(`{"version":1,"window_ms":60000,"windows":[]}`)

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			key, _, err := tc.store.Put(ctx, bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("Put: %v", err)
			}

			// Invalid sidecar suffixes must be rejected.
			for _, bad := range []string{"", "noslash", "../evil", ".foo..bar", ".UPPER", "./x"} {
				if err := PutSidecar(ctx, tc.store, key, bad, manifest); !errors.Is(err, ErrInvalidKey) {
					t.Fatalf("PutSidecar(%q) = %v, want ErrInvalidKey", bad, err)
				}
			}

			// Missing sidecar returns ErrNotFound.
			if _, err := GetSidecar(ctx, tc.store, key, SidecarPGSManifest); !errors.Is(err, ErrNotFound) {
				t.Fatalf("GetSidecar missing = %v, want ErrNotFound", err)
			}

			// Put + Get sidecar round-trip.
			if err := PutSidecar(ctx, tc.store, key, SidecarPGSManifest, manifest); err != nil {
				t.Fatalf("PutSidecar: %v", err)
			}
			got, err := GetSidecar(ctx, tc.store, key, SidecarPGSManifest)
			if err != nil || !bytes.Equal(got, manifest) {
				t.Fatalf("GetSidecar = (%q, %v), want (%q, nil)", got, err, manifest)
			}

			// Walk must only yield the primary CAS blob key, never sidecars.
			var walked []string
			if err := tc.store.Walk(ctx, func(bi BlobInfo) error {
				walked = append(walked, bi.Key)
				return nil
			}); err != nil {
				t.Fatalf("Walk: %v", err)
			}
			if len(walked) != 1 || walked[0] != key {
				t.Fatalf("Walk keys = %v, want [%s]", walked, key)
			}

			// RangeOpener reads exact sub-range without touching preceding bytes.
			ro, ok := tc.store.(RangeOpener)
			if !ok {
				t.Fatalf("%s does not implement RangeOpener", tc.name)
			}
			rc, err := ro.OpenRange(ctx, key, 10, 8)
			if err != nil {
				t.Fatalf("OpenRange: %v", err)
			}
			part, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil || string(part) != "abcdefgh" {
				t.Fatalf("OpenRange(10,8) = (%q, %v), want (%q, nil)", part, err, "abcdefgh")
			}
			if _, err := ro.OpenRange(ctx, key, 30, 10); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("OpenRange out-of-bounds = %v, want ErrUnexpectedEOF", err)
			}

			// Deleting the primary blob cleans up its sidecars as well.
			if err := tc.store.Delete(ctx, key); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if _, err := GetSidecar(ctx, tc.store, key, SidecarPGSManifest); !errors.Is(err, ErrNotFound) {
				t.Fatalf("GetSidecar after Delete = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestPGCustomBlobStoreDualPoolWiringAndFallback(t *testing.T) {
	fg := &pgxpool.Pool{}
	bg := &pgxpool.Pool{}

	dual := NewPGCustomBlobStoreWithPools(fg, bg)
	if dual.readPool != fg || dual.writePool != bg {
		t.Fatalf("dual pool wiring = (%p, %p), want (%p, %p)", dual.readPool, dual.writePool, fg, bg)
	}

	writeOnly := NewPGCustomBlobStoreWithPools(nil, bg)
	if writeOnly.readPool != bg || writeOnly.writePool != bg {
		t.Fatalf("write-only fallback = (%p, %p), want (%p, %p)", writeOnly.readPool, writeOnly.writePool, bg, bg)
	}

	readOnly := NewPGCustomBlobStoreWithPools(fg, nil)
	if readOnly.readPool != fg || readOnly.writePool != fg {
		t.Fatalf("read-only fallback = (%p, %p), want (%p, %p)", readOnly.readPool, readOnly.writePool, fg, fg)
	}

	custom, _, _, err := ResolveNodeStores(StoreConfig{BlobDir: t.TempDir(), ReadPool: fg}, bg, nil, nil)
	if err != nil {
		t.Fatalf("ResolveNodeStores(dual pools): %v", err)
	}
	rtc, ok := custom.(*DiskReadThroughCache)
	if !ok {
		t.Fatalf("custom store type = %T, want *DiskReadThroughCache", custom)
	}
	t.Cleanup(func() { _ = rtc.Close() })
	pgStore, ok := rtc.origin.(*PGCustomBlobStore)
	if !ok {
		t.Fatalf("origin type = %T, want *PGCustomBlobStore", rtc.origin)
	}
	if pgStore.readPool != fg || pgStore.writePool != bg {
		t.Fatalf("ResolveNodeStores PGCustomBlobStore pools = (%p, %p), want (%p, %p)", pgStore.readPool, pgStore.writePool, fg, bg)
	}
}

func TestPGCustomBlobStoreDuplicatePutSkipsRewrite(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	store := NewPGCustomBlobStore(pool)

	payload := bytes.Repeat([]byte("pg-custom-blob-"), 1024)
	key, size, err := store.Put(ctx, bytes.NewReader(payload))
	if err != nil || size != int64(len(payload)) {
		t.Fatalf("initial Put = (%q, %d, %v)", key, size, err)
	}

	readTupleVer := func() string {
		t.Helper()
		var ver string
		if err := pool.QueryRow(ctx, `SELECT xmin::text || ':' || ctid::text FROM custom_blobs WHERE key = $1`, key).Scan(&ver); err != nil {
			t.Fatalf("query tuple version: %v", err)
		}
		return ver
	}
	verBefore := readTupleVer()

	// Duplicate *bytes.Reader Put must hit PK existence probe without rewriting the row.
	if k2, sz2, err := store.Put(ctx, bytes.NewReader(payload)); err != nil || k2 != key || sz2 != size {
		t.Fatalf("duplicate Put(*bytes.Reader) = (%q, %d, %v)", k2, sz2, err)
	}
	if verAfter := readTupleVer(); verAfter != verBefore {
		t.Fatalf("duplicate *bytes.Reader Put rewrote custom_blobs tuple: before=%s after=%s", verBefore, verAfter)
	}

	// Duplicate streaming io.Reader Put must also skip rewriting the row.
	if k3, sz3, err := store.Put(ctx, struct{ io.Reader }{bytes.NewReader(payload)}); err != nil || k3 != key || sz3 != size {
		t.Fatalf("duplicate Put(stream) = (%q, %d, %v)", k3, sz3, err)
	}
	if verAfter := readTupleVer(); verAfter != verBefore {
		t.Fatalf("duplicate stream Put rewrote custom_blobs tuple: before=%s after=%s", verBefore, verAfter)
	}
}


