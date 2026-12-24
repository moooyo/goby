package blob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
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
