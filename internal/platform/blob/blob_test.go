package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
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
