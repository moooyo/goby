package blob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLocalCASDeleteRemovesKnownSidecarsDirectly(t *testing.T) {
	ctx := context.Background()
	cas, err := NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	key, _, err := cas.Put(ctx, bytes.NewReader([]byte("subtitle-blob-payload")))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := cas.PutSidecar(ctx, key, SidecarPGSManifest, []byte(`{"windows":[]}`)); err != nil {
		t.Fatalf("PutSidecar PGS: %v", err)
	}
	if err := cas.PutSidecar(ctx, key, SidecarASSFonts, []byte(`{"fonts":[]}`)); err != nil {
		t.Fatalf("PutSidecar ASS: %v", err)
	}

	// Sibling file in the same shard directory must remain untouched.
	siblingPath := filepath.Join(filepath.Dir(cas.blobPath(key)), "unrelated-sibling")
	if err := os.WriteFile(siblingPath, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile sibling: %v", err)
	}

	if err := cas.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := cas.Stat(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after Delete = %v, want ErrNotFound", err)
	}
	for _, suffix := range []string{SidecarPGSManifest, SidecarASSFonts} {
		if _, err := cas.GetSidecar(ctx, key, suffix); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetSidecar(%s) after Delete = %v, want ErrNotFound", suffix, err)
		}
	}
	if _, err := os.Stat(siblingPath); err != nil {
		t.Fatalf("unrelated sibling removed: %v", err)
	}
}

func TestLocalCASPutBytesReaderDuplicateSkipsTempFileWrite(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	cas, err := NewLocalCAS(t.TempDir(), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	payload := bytes.Repeat([]byte("poster-bytes-"), 2048)
	key, size, err := cas.Put(ctx, bytes.NewReader(payload))
	if err != nil || size != int64(len(payload)) {
		t.Fatalf("initial Put = (%q, %d, %v)", key, size, err)
	}

	// Remove .tmp so any temp-file staging attempt fails deterministically (even as root).
	if err := os.RemoveAll(cas.tmpDir); err != nil {
		t.Fatalf("remove tmpDir: %v", err)
	}

	now = now.Add(5 * time.Minute)
	key2, size2, err := cas.Put(ctx, bytes.NewReader(payload))
	if err != nil || key2 != key || size2 != size {
		t.Fatalf("duplicate Put(*bytes.Reader) = (%q, %d, %v), want (%q, %d, nil)", key2, size2, err, key, size)
	}

	// Partially consumed *bytes.Reader hashes only the remaining unread bytes.
	prefixed := append([]byte("skip:"), payload...)
	br := bytes.NewReader(prefixed)
	var prefix [5]byte
	if _, err := br.Read(prefix[:]); err != nil {
		t.Fatalf("Read prefix: %v", err)
	}
	now = now.Add(5 * time.Minute)
	key3, size3, err := cas.Put(ctx, br)
	if err != nil || key3 != key || size3 != size {
		t.Fatalf("duplicate Put(partial *bytes.Reader) = (%q, %d, %v), want (%q, %d, nil)", key3, size3, err, key, size)
	}

	// PutBytes also hits the zero-temp-file fast path and refreshes mtime.
	now = now.Add(5 * time.Minute)
	key4, size4, err := cas.PutBytes(ctx, payload)
	if err != nil || key4 != key || size4 != size {
		t.Fatalf("duplicate PutBytes = (%q, %d, %v), want (%q, %d, nil)", key4, size4, err, key, size)
	}
	info, err := cas.Stat(ctx, key)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if !info.ModTime.Equal(now) {
		t.Fatalf("ModTime = %v, want %v", info.ModTime, now)
	}
}

