package metadata

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestUploadAndDeleteArtwork(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 42, 7, "movie", "Arrival")
	repo := NewPGRepository(pool)
	blobs := blob.NewMemoryStore()
	svc := NewService(repo, blobs)

	if _, err := repo.Save(ctx, 42, metacodec.CanonicalMetadata{
		Version: metacodec.FormatVersion,
		Kind:    "movie",
		Title:   "Arrival",
	}, nil); err != nil {
		t.Fatalf("seed item: %v", err)
	}

	pngBytes := append([]byte(nil), pngMagic...)
	pngBytes = append(pngBytes, 0x00, 0x00, 0x00, 0x0D)

	// 1. Upload valid PNG poster -> stores blob, updates artwork map, locks "artwork".
	updated, err := svc.UploadArtwork(ctx, 42, "Poster", pngBytes)
	if err != nil {
		t.Fatalf("UploadArtwork(poster): %v", err)
	}
	posterKey := updated.Canonical.Artwork["poster"]
	if !blob.IsValidKey(posterKey) {
		t.Fatalf("expected valid blob key, got %q", posterKey)
	}
	if !slices.Contains(updated.LockedFields, "artwork") {
		t.Fatalf("expected 'artwork' to be locked, got %v", updated.LockedFields)
	}

	// 2. Upload valid JPEG backdrop -> preserves existing poster.
	jpegBytes := append([]byte(nil), jpegMagic...)
	jpegBytes = append(jpegBytes, 0xE0, 0x00, 0x10)
	updated, err = svc.UploadArtwork(ctx, 42, "backdrop", jpegBytes)
	if err != nil {
		t.Fatalf("UploadArtwork(backdrop): %v", err)
	}
	if updated.Canonical.Artwork["poster"] != posterKey {
		t.Fatalf("poster key lost after backdrop upload: %+v", updated.Canonical.Artwork)
	}
	if !blob.IsValidKey(updated.Canonical.Artwork["backdrop"]) {
		t.Fatalf("expected valid backdrop blob key, got %q", updated.Canonical.Artwork["backdrop"])
	}

	// 3. Reject invalid image magic bytes without modifying stored metadata.
	if _, err := svc.UploadArtwork(ctx, 42, "poster", []byte("not-an-image")); !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("expected ErrInvalidImage, got %v", err)
	}

	// 4. Reject unsupported artwork slot.
	if _, err := svc.UploadArtwork(ctx, 42, "avatar", pngBytes); !errors.Is(err, ErrInvalidArtworkSlot) {
		t.Fatalf("expected ErrInvalidArtworkSlot, got %v", err)
	}

	// 5. Reject nonexistent item without leaking error type.
	if _, err := svc.UploadArtwork(ctx, 9999, "poster", pngBytes); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// 6. Delete poster -> keeps backdrop, keeps "artwork" locked.
	deleted, err := svc.DeleteArtwork(ctx, 42, "poster")
	if err != nil {
		t.Fatalf("DeleteArtwork(poster): %v", err)
	}
	if _, exists := deleted.Canonical.Artwork["poster"]; exists {
		t.Fatalf("expected poster removed, got %+v", deleted.Canonical.Artwork)
	}
	if deleted.Canonical.Artwork["backdrop"] == "" {
		t.Fatalf("expected backdrop preserved after poster delete")
	}
	if !slices.Contains(deleted.LockedFields, "artwork") {
		t.Fatalf("expected 'artwork' lock retained, got %v", deleted.LockedFields)
	}
}
