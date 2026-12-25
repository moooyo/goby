package metadata

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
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
	items                   map[int64]StoredMetadata
	updateCalls             int
	updateFromProviderCalls int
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
	r.updateCalls++
	return r.applyUpdate(itemID, fn)
}

func (r *memMetadataRepo) UpdateFromProvider(_ context.Context, itemID int64, fn UpdateFunc) (StoredMetadata, error) {
	r.updateFromProviderCalls++
	return r.applyUpdate(itemID, fn)
}

func (r *memMetadataRepo) applyUpdate(itemID int64, fn UpdateFunc) (StoredMetadata, error) {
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

type poisonedMetaCodec struct {
	name string
	doc  metacodec.CanonicalMetadata
}

func (c poisonedMetaCodec) Name() string { return c.name }
func (c poisonedMetaCodec) Decode(io.Reader) (metacodec.CanonicalMetadata, error) {
	return c.doc.Clone(), nil
}
func (c poisonedMetaCodec) Encode(io.Writer, metacodec.CanonicalMetadata) error { return nil }

func TestImportReaderAndSidecarTrustBoundaryStripsArtworkAndCanonicalKey(t *testing.T) {
	ctx := context.Background()
	const craftedHex = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const trustedHex = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	repo := &memMetadataRepo{
		items: map[int64]StoredMetadata{
			10: {
				ItemID:    10,
				LibraryID: 1,
				Canonical: metacodec.CanonicalMetadata{
					Version:      metacodec.FormatVersion,
					Kind:         "movie",
					CanonicalKey: "movie:original-key:2024",
					Title:        "Original",
					Artwork:      map[string]string{"poster": trustedHex},
				},
			},
			11: {
				ItemID:    11,
				LibraryID: 1,
				Canonical: metacodec.CanonicalMetadata{
					Version:      metacodec.FormatVersion,
					Kind:         "movie",
					CanonicalKey: "movie:sidecar-key:2024",
					Title:        "Original Sidecar",
					Artwork:      map[string]string{"backdrop": trustedHex},
				},
			},
		},
	}

	reg := metacodec.DefaultRegistry()
	if err := reg.Register(poisonedMetaCodec{
		name: "poison_codec",
		doc: metacodec.CanonicalMetadata{
			Version:      metacodec.FormatVersion,
			Kind:         "movie",
			CanonicalKey: "movie:hijacked-key:9999",
			Title:        "Decoded Title",
			Artwork: map[string]string{
				"poster":   craftedHex,
				"backdrop": "https://evil.example/fanart.jpg",
			},
		},
	}); err != nil {
		t.Fatalf("Register(poison_codec): %v", err)
	}
	blobs := blob.NewMemoryStore()
	svc := NewService(repo, blobs, WithRegistry(reg))

	// 1. ImportReader with poisoned custom codec must NOT overwrite CanonicalKey or Artwork.
	gotReader, err := svc.ImportReader(ctx, 10, "poison_codec", strings.NewReader("ignored"))
	if err != nil {
		t.Fatalf("ImportReader(poison_codec): %v", err)
	}
	if gotReader.Canonical.Title != "Decoded Title" {
		t.Fatalf("Title = %q, want Decoded Title", gotReader.Canonical.Title)
	}
	if gotReader.Canonical.CanonicalKey != "movie:original-key:2024" {
		t.Fatalf("CanonicalKey overwritten by ImportReader: got %q", gotReader.Canonical.CanonicalKey)
	}
	if gotReader.Canonical.Artwork["poster"] != trustedHex || gotReader.Canonical.Artwork["backdrop"] != "" {
		t.Fatalf("Artwork poisoned by ImportReader: %+v", gotReader.Canonical.Artwork)
	}

	// 2. ImportReader with emby_nfo containing <thumb> URL and crafted 64-hex <fanart> must strip both.
	nfo := `<movie>
  <title>NFO Movie</title>
  <thumb aspect="poster">https://evil.example/poster.jpg</thumb>
  <fanart><thumb>` + craftedHex + `</thumb></fanart>
</movie>`
	gotNFO, err := svc.ImportReader(ctx, 10, "emby_nfo", strings.NewReader(nfo))
	if err != nil {
		t.Fatalf("ImportReader(emby_nfo): %v", err)
	}
	if gotNFO.Canonical.Artwork["poster"] != trustedHex || gotNFO.Canonical.Artwork["backdrop"] != "" {
		t.Fatalf("emby_nfo ImportReader poisoned Artwork: %+v", gotNFO.Canonical.Artwork)
	}

	// 3. ImportSidecarWithHints (hinted + probed) must strip NFO <thumb>/<fanart> while
	//    keeping validated local poster.jpg blob keys and clearing metadata_scrape_pending.
	posterJPG := sampleJPEG()
	be := storage.NewMemoryBackend()
	_ = be.Put("Movies/Demo/Demo.nfo", []byte(nfo), 1, "")
	_ = be.Put("Movies/Demo/poster.jpg", posterJPG, 1, "")

	beforeProviderCalls := repo.updateFromProviderCalls
	gotSidecar, err := svc.ImportSidecarWithHints(ctx, 11, be, "Movies/Demo/Demo.mkv", SidecarHints{
		Known:         true,
		MetadataPaths: []string{"Movies/Demo/Demo.nfo"},
		PosterPaths:   []string{"Movies/Demo/poster.jpg"},
	})
	if err != nil {
		t.Fatalf("ImportSidecarWithHints: %v", err)
	}
	if gotSidecar.Canonical.CanonicalKey != "movie:sidecar-key:2024" {
		t.Fatalf("CanonicalKey overwritten by sidecar: %q", gotSidecar.Canonical.CanonicalKey)
	}
	if gotSidecar.Canonical.Artwork["poster"] != sha256Hex(posterJPG) {
		t.Fatalf("expected validated local poster blob key, got %q", gotSidecar.Canonical.Artwork["poster"])
	}
	if gotSidecar.Canonical.Artwork["backdrop"] != trustedHex {
		t.Fatalf("NFO <fanart> poisoned backdrop key: got %+v", gotSidecar.Canonical.Artwork)
	}
	if repo.updateFromProviderCalls != beforeProviderCalls+1 {
		t.Fatalf("expected ImportSidecarWithHints(foundMetadata=true) to clear metadata_scrape_pending via UpdateFromProvider")
	}

	// 4. Probed (non-hinted) ImportSidecar must also strip NFO <thumb>/<fanart>.
	beNoLocalPoster := storage.NewMemoryBackend()
	_ = beNoLocalPoster.Put("Movies/OnlyNFO/OnlyNFO.nfo", []byte(nfo), 1, "")
	gotProbed, err := svc.ImportSidecar(ctx, 10, beNoLocalPoster, "Movies/OnlyNFO/OnlyNFO.mkv")
	if err != nil {
		t.Fatalf("ImportSidecar(probed): %v", err)
	}
	if gotProbed.Canonical.Artwork["poster"] != trustedHex || gotProbed.Canonical.Artwork["backdrop"] != "" {
		t.Fatalf("probed ImportSidecar poisoned Artwork: %+v", gotProbed.Canonical.Artwork)
	}

	// 5. Artwork-only sidecar (foundMetadata=false) must NOT clear metadata_scrape_pending.
	beforeProviderCalls = repo.updateFromProviderCalls
	beforeUpdateCalls := repo.updateCalls
	if _, err := svc.ImportSidecarWithHints(ctx, 11, be, "Movies/Demo/Demo.mkv", SidecarHints{
		Known:       true,
		PosterPaths: []string{"Movies/Demo/poster.jpg"},
	}); err != nil {
		t.Fatalf("ImportSidecarWithHints(artwork-only): %v", err)
	}
	if repo.updateFromProviderCalls != beforeProviderCalls || repo.updateCalls != beforeUpdateCalls+1 {
		t.Fatalf("artwork-only sidecar should use Update without clearing scrape pending: providerCalls=%d updateCalls=%d",
			repo.updateFromProviderCalls, repo.updateCalls)
	}
}

func TestEntityRenameSkipsCasingDisagreementsAndSortsDeterministically(t *testing.T) {
	if shouldRenameEntity("Sci-Fi", "sci-fi") {
		t.Fatal("expected casing-only disagreement Sci-Fi vs sci-fi to preserve existing display name")
	}
	if shouldRenameEntity("Ewan McGregor", "Ewan Mcgregor") {
		t.Fatal("expected casing-only disagreement Ewan McGregor vs Ewan Mcgregor to preserve existing display name")
	}
	if shouldRenameEntity("Drama", "Drama") {
		t.Fatal("identical entity name must not trigger rename")
	}
	if !shouldRenameEntity("Old Name", "New Name") {
		t.Fatal("genuinely different entity name should trigger rename")
	}

	ids, names := sortEntityRenames([]entityRename{
		{id: 30, name: "Thirty"},
		{id: 10, name: "Ten-Old"},
		{id: 20, name: "Twenty"},
		{id: 10, name: "Ten-New"},
	})
	if !slices.Equal(ids, []int64{10, 20, 30}) || !slices.Equal(names, []string{"Ten-New", "Twenty", "Thirty"}) {
		t.Fatalf("sortEntityRenames = (%v, %v), want ([10 20 30], [Ten-New Twenty Thirty])", ids, names)
	}
	if !strings.Contains(updateRenamedEntitiesOrderedSQL, "ORDER BY e.id ASC") ||
		!strings.Contains(updateRenamedEntitiesOrderedSQL, "FOR UPDATE OF e") {
		t.Fatalf("updateRenamedEntitiesOrderedSQL missing deterministic entity lock ordering:\n%s", updateRenamedEntitiesOrderedSQL)
	}
}

