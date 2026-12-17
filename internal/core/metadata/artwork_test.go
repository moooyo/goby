package metadata

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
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

type memMetadataRepo struct {
	items map[int64]StoredMetadata
}

func (r *memMetadataRepo) Get(_ context.Context, itemID int64) (StoredMetadata, error) {
	st, ok := r.items[itemID]
	if !ok {
		return StoredMetadata{}, ErrNotFound
	}
	return st.Clone(), nil
}

func (r *memMetadataRepo) Save(_ context.Context, itemID int64, doc metacodec.CanonicalMetadata, lockedFields []string) (StoredMetadata, error) {
	st := StoredMetadata{ItemID: itemID, LibraryID: 1, Canonical: doc.Clone(), LockedFields: slices.Clone(lockedFields)}
	r.items[itemID] = st
	return st.Clone(), nil
}

func (r *memMetadataRepo) Update(_ context.Context, itemID int64, fn UpdateFunc) (StoredMetadata, error) {
	existing, ok := r.items[itemID]
	if !ok {
		existing = StoredMetadata{ItemID: itemID, LibraryID: 1}
	}
	doc, locks, err := fn(existing.Clone(), ok)
	if err != nil {
		return StoredMetadata{}, err
	}
	st := StoredMetadata{ItemID: itemID, LibraryID: 1, Canonical: doc.Clone(), LockedFields: slices.Clone(locks)}
	r.items[itemID] = st
	return st.Clone(), nil
}

func (r *memMetadataRepo) UpdateFromProvider(ctx context.Context, itemID int64, fn UpdateFunc) (StoredMetadata, error) {
	return r.Update(ctx, itemID, fn)
}

func (r *memMetadataRepo) ListByLibrary(_ context.Context, _ int64) ([]StoredMetadata, error) {
	return nil, nil
}

func (r *memMetadataRepo) ListByLibraryPage(_ context.Context, _, _ int64, _ int) ([]StoredMetadata, error) {
	return nil, nil
}

type fakeArtworkProvider struct {
	name    string
	doc     metacodec.CanonicalMetadata
	artwork map[string][]byte
}

func (p *fakeArtworkProvider) Name() string { return p.name }
func (p *fakeArtworkProvider) Search(context.Context, ProviderSearchRequest) ([]ProviderCandidate, error) {
	return nil, nil
}
func (p *fakeArtworkProvider) Fetch(context.Context, ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
	return p.doc.Clone(), nil
}
func (p *fakeArtworkProvider) FetchWithArtwork(context.Context, ProviderMetadataRequest) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	return p.doc.Clone(), p.artwork, nil
}

func TestScrapedAndSidecarArtworkUseImportedStore(t *testing.T) {
	ctx := context.Background()
	repo := &memMetadataRepo{
		items: map[int64]StoredMetadata{
			1: {ItemID: 1, LibraryID: 1, Canonical: metacodec.CanonicalMetadata{Version: metacodec.FormatVersion, Kind: "movie", Title: "Dune"}},
			2: {ItemID: 2, LibraryID: 1, Canonical: metacodec.CanonicalMetadata{Version: metacodec.FormatVersion, Kind: "movie", Title: "Arrival"}},
			3: {ItemID: 3, LibraryID: 1, Canonical: metacodec.CanonicalMetadata{Version: metacodec.FormatVersion, Kind: "movie", Title: "Blade Runner"}},
		},
	}
	customBlobs := blob.NewMemoryStore()
	importedArtwork := blob.NewMemoryStore()

	scrapedPNG := append(append([]byte(nil), pngMagic...), 0x01, 0x02, 0x03, 0x04)
	sidecarJPG := append(append([]byte(nil), jpegMagic...), 0xAA, 0xBB, 0xCC, 0xDD)
	uploadedPNG := append(append([]byte(nil), pngMagic...), 0x09, 0x08, 0x07, 0x06)

	svc := NewService(repo, customBlobs,
		WithImportedArtwork(importedArtwork),
		WithProvider(&fakeArtworkProvider{
			name:    "tmdb",
			doc:     metacodec.CanonicalMetadata{Version: metacodec.FormatVersion, Kind: "movie", Title: "Dune"},
			artwork: map[string][]byte{"poster": scrapedPNG},
		}),
	)

	// 1. Scraped artwork -> importedArtwork ONLY (zero writes to customBlobs).
	scraped, err := svc.RunScraper(ctx, 1, "tmdb", ScrapeRequest{Kind: "movie", Title: "Dune"})
	if err != nil {
		t.Fatalf("RunScraper: %v", err)
	}
	scrapedKey := scraped.Canonical.Artwork["poster"]
	if _, err := importedArtwork.Stat(ctx, scrapedKey); err != nil {
		t.Fatalf("expected scraped poster in importedArtwork: %v", err)
	}
	if _, err := customBlobs.Stat(ctx, scrapedKey); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("expected scraped poster absent from customBlobs, got %v", err)
	}

	// 2. Sidecar artwork -> importedArtwork ONLY (zero writes to customBlobs).
	be := storage.NewMemoryBackend()
	if err := be.Put("Arrival (2016)/poster.jpg", sidecarJPG, 1, ""); err != nil {
		t.Fatalf("Put sidecar: %v", err)
	}
	sidecarMeta, err := svc.ImportSidecarWithHints(ctx, 2, be, "Arrival (2016)/Arrival.mkv", SidecarHints{
		Known:       true,
		PosterPaths: []string{"Arrival (2016)/poster.jpg"},
	})
	if err != nil {
		t.Fatalf("ImportSidecarWithHints: %v", err)
	}
	sidecarKey := sidecarMeta.Canonical.Artwork["poster"]
	if _, err := importedArtwork.Stat(ctx, sidecarKey); err != nil {
		t.Fatalf("expected sidecar poster in importedArtwork: %v", err)
	}
	if _, err := customBlobs.Stat(ctx, sidecarKey); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("expected sidecar poster absent from customBlobs, got %v", err)
	}

	// 3. Admin UploadArtwork -> customBlobs ONLY (zero writes to importedArtwork).
	uploaded, err := svc.UploadArtwork(ctx, 3, "poster", uploadedPNG)
	if err != nil {
		t.Fatalf("UploadArtwork: %v", err)
	}
	uploadedKey := uploaded.Canonical.Artwork["poster"]
	if _, err := customBlobs.Stat(ctx, uploadedKey); err != nil {
		t.Fatalf("expected uploaded poster in customBlobs: %v", err)
	}
	if _, err := importedArtwork.Stat(ctx, uploadedKey); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("expected uploaded poster absent from importedArtwork, got %v", err)
	}
}
