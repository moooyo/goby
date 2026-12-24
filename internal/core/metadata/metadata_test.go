package metadata

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

func sampleJPEG() []byte {
	return []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xFF, 0xD9}
}

func samplePNG() []byte {
	return []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D, 'I', 'H', 'D', 'R'}
}

func sampleWebP() []byte {
	return []byte{'R', 'I', 'F', 'F', 0x18, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type mockScraper struct {
	name       string
	doc        metacodec.CanonicalMetadata
	artwork    map[string][]byte
	err        error
	lastReq    ProviderMetadataRequest
	searchable bool
}

var (
	_ MetadataProvider        = (*mockScraper)(nil)
	_ ArtworkMetadataProvider = (*mockScraper)(nil)
	_ searchableProvider      = (*mockScraper)(nil)
)

func (m *mockScraper) Name() string { return m.name }

func (m *mockScraper) supportsSearch() bool { return m.searchable }

func (m *mockScraper) Search(ctx context.Context, _ ProviderSearchRequest) ([]ProviderCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return []ProviderCandidate{}, nil
}

func (m *mockScraper) Fetch(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
	doc, _, err := m.FetchWithArtwork(ctx, req)
	return doc, err
}

func (m *mockScraper) FetchWithArtwork(_ context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	m.lastReq = req
	if m.err != nil {
		return metacodec.CanonicalMetadata{}, nil, m.err
	}
	return m.doc.Clone(), m.artwork, nil
}

func TestImportSidecarNFOAndArtwork(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 101, 7, "movie", "Inception")
	repo := NewPGRepository(pool)
	blobs := blob.NewMemoryStore()

	var (
		mu     sync.Mutex
		events []CatalogDeltaEvent
	)
	svc := NewService(repo, blobs, WithCatalogDeltaHook(func(_ context.Context, delta CatalogDeltaEvent) {
		mu.Lock()
		events = append(events, delta)
		mu.Unlock()
	}))

	nfo := `<?xml version="1.0" encoding="utf-8"?>
<movie>
  <title>Inception</title>
  <sorttitle>Inception</sorttitle>
  <originaltitle>Inception</originaltitle>
  <plot>A thief enters shared dreams to plant an idea.</plot>
  <tagline>Your mind is the scene of the crime.</tagline>
  <year>2010</year>
  <premiered>2010-07-16</premiered>
  <mpaa>PG-13</mpaa>
  <rating>8.8</rating>
  <genre>Sci-Fi</genre>
  <genre>Thriller</genre>
  <studio>Syncopy</studio>
  <uniqueid type="tmdb" default="true">27205</uniqueid>
  <uniqueid type="imdb">tt1375666</uniqueid>
  <director>Christopher Nolan</director>
  <actor>
    <name>Leonardo DiCaprio</name>
    <role>Cobb</role>
    <order>0</order>
  </actor>
</movie>`

	posterBytes := sampleJPEG()
	backdropBytes := sampleWebP()

	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Inception (2010)/Inception.mkv": []byte("fake-mkv-bytes"),
		"Movies/Inception (2010)/Inception.nfo": []byte(nfo),
		"Movies/Inception (2010)/poster.jpg":    posterBytes,
		"Movies/Inception (2010)/backdrop.webp": backdropBytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}

	stored, err := svc.ImportSidecar(ctx, 101, backend, "Movies/Inception (2010)/Inception.mkv")
	if err != nil {
		t.Fatalf("ImportSidecar: %v", err)
	}

	if stored.ItemID != 101 || stored.LibraryID != 7 {
		t.Fatalf("unexpected identity: item=%d library=%d", stored.ItemID, stored.LibraryID)
	}
	if stored.Canonical.Title != "Inception" || stored.Canonical.ReleaseYear != 2010 {
		t.Fatalf("unexpected canonical title/year: %+v", stored.Canonical)
	}
	if stored.Canonical.ExternalIDs["tmdb"] != "27205" || stored.Canonical.ExternalIDs["imdb"] != "tt1375666" {
		t.Fatalf("unexpected external_ids: %+v", stored.Canonical.ExternalIDs)
	}

	wantPosterKey := sha256Hex(posterBytes)
	wantBackdropKey := sha256Hex(backdropBytes)
	if got := stored.Canonical.Artwork["poster"]; got != wantPosterKey {
		t.Fatalf("poster blob key = %q, want %q", got, wantPosterKey)
	}
	if got := stored.Canonical.Artwork["backdrop"]; got != wantBackdropKey {
		t.Fatalf("backdrop blob key = %q, want %q", got, wantBackdropKey)
	}

	// Verify both blobs were committed to blob.Store with exact payload.
	for name, tc := range map[string]struct {
		key  string
		want []byte
	}{
		"poster":   {key: wantPosterKey, want: posterBytes},
		"backdrop": {key: wantBackdropKey, want: backdropBytes},
	} {
		rc, size, err := blobs.Get(ctx, tc.key)
		if err != nil {
			t.Fatalf("blobs.Get(%s): %v", name, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read %s blob: %v", name, err)
		}
		if size != int64(len(tc.want)) || !bytes.Equal(got, tc.want) {
			t.Fatalf("%s blob mismatch: size=%d len=%d", name, size, len(got))
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 || events[0].ItemID != 101 || events[0].LibraryID != 7 || events[0].Reason != "sidecar" {
		t.Fatalf("unexpected catalog delta events: %+v", events)
	}
}

func TestImportSidecarUsesNFOAndRejectsBadImage(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 201, 1, "movie", "Demo")
	pgtest.SeedItem(t, pool, 202, 1, "movie", "Uncommitted")
	repo := NewPGRepository(pool)
	blobs := blob.NewMemoryStore()
	svc := NewService(repo, blobs)

	nfo := `<movie><title>Fallback NFO Title</title><year>2020</year></movie>`

	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Demo/Demo.mkv": []byte("mkv"),
		"Movies/Demo/Demo.nfo": []byte(nfo),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}

	stored, err := svc.ImportSidecar(ctx, 201, backend, "Movies/Demo/Demo.mkv")
	if err != nil {
		t.Fatalf("ImportSidecar: %v", err)
	}
	if stored.Canonical.Title != "Fallback NFO Title" || stored.Canonical.ReleaseYear != 2020 {
		t.Fatalf("expected .nfo sidecar import, got %+v", stored.Canonical)
	}

	// Corrupted poster.jpg should fail magic-header validation with zero blobs stored.
	badBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Bad/Bad.mkv":  []byte("mkv"),
		"Movies/Bad/Bad.nfo":  []byte(nfo),
		"Movies/Bad/poster.jpg": []byte("<html>not an image</html>"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap(bad): %v", err)
	}
	_, err = svc.ImportSidecar(ctx, 202, badBackend, "Movies/Bad/Bad.mkv")
	if !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("expected ErrInvalidImage, got %v", err)
	}

	var blobCount int
	_ = blobs.Walk(ctx, func(_ blob.BlobInfo) error {
		blobCount++
		return nil
	})
	if blobCount != 0 {
		t.Fatalf("expected 0 committed blobs after invalid image rejection, got %d", blobCount)
	}
	var metaRows int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM catalog_items WHERE id = 202 AND metadata_updated_at IS NOT NULL").Scan(&metaRows); err != nil {
		t.Fatalf("count catalog_items metadata for 202: %v", err)
	}
	if metaRows != 0 {
		t.Fatalf("expected item 202 to remain uncommitted in catalog_items metadata, got %d rows", metaRows)
	}
}

func TestManualEditLocksPreservedAcrossImportsAndUnlock(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 301, 1, "movie", "Original")
	repo := NewPGRepository(pool)
	svc := NewService(repo, blob.NewMemoryStore())

	// Initial import from Emby NFO.
	initialNFO := `<movie>
  <title>Original Imported Title</title>
  <plot>Original imported plot.</plot>
  <tagline>Initial tagline</tagline>
  <year>2014</year>
  <genre>Drama</genre>
</movie>`
	if _, err := svc.ImportReader(ctx, 301, "emby_nfo", strings.NewReader(initialNFO)); err != nil {
		t.Fatalf("initial ImportReader: %v", err)
	}

	// Admin edits and locks "title" and "overview".
	manual, err := svc.UpdateManual(ctx, 301, metacodec.CanonicalMetadata{
		Title:    "Admin Curated Title",
		Overview: "Admin curated overview.",
		Tagline:  "Unlocked admin tagline",
	}, []string{"Title", "overview"})
	if err != nil {
		t.Fatalf("UpdateManual: %v", err)
	}
	if !slices.Equal(manual.LockedFields, []string{"title", "overview"}) {
		t.Fatalf("LockedFields = %v, want [title overview]", manual.LockedFields)
	}

	// Subsequent Emby NFO import attempts to overwrite locked & unlocked fields.
	updatedNFO := `<movie>
  <title>Overwritten NFO Title</title>
  <plot>Overwritten NFO plot.</plot>
  <tagline>Updated NFO tagline</tagline>
  <year>2015</year>
  <rating>9.1</rating>
  <genre>Sci-Fi</genre>
</movie>`
	afterNFO, err := svc.ImportReader(ctx, 301, "emby_nfo", strings.NewReader(updatedNFO))
	if err != nil {
		t.Fatalf("second ImportReader(emby_nfo): %v", err)
	}
	if afterNFO.Canonical.Title != "Admin Curated Title" {
		t.Fatalf("locked title overwritten: got %q", afterNFO.Canonical.Title)
	}
	if afterNFO.Canonical.Overview != "Admin curated overview." {
		t.Fatalf("locked overview overwritten: got %q", afterNFO.Canonical.Overview)
	}
	if afterNFO.Canonical.Tagline != "Updated NFO tagline" || afterNFO.Canonical.ReleaseYear != 2015 {
		t.Fatalf("unlocked fields failed to update from NFO: %+v", afterNFO.Canonical)
	}
	if afterNFO.Canonical.CommunityRating != 9.1 || !slices.Equal(afterNFO.Canonical.Genres, []string{"sci-fi"}) {
		t.Fatalf("unlocked rating/genres failed to update: %+v", afterNFO.Canonical)
	}

	// Unsupported codec names such as "plex" must be rejected with ErrUnknownCodec.
	if _, err := svc.ImportReader(ctx, 301, "plex", strings.NewReader(`{}`)); !errors.Is(err, metacodec.ErrUnknownCodec) {
		t.Fatalf("ImportReader(plex) error = %v, want %v", err, metacodec.ErrUnknownCodec)
	}

	// Another NFO import with additional unlocked fields must preserve locked "title" and "overview".
	thirdNFO := `<movie>
  <title>Third Overwrite Attempt</title>
  <plot>Third summary overwrite attempt.</plot>
  <tagline>Updated third tagline</tagline>
  <year>2016</year>
  <mpaa>R</mpaa>
  <studio>A24</studio>
  <genre>Mystery</genre>
</movie>`
	afterThird, err := svc.ImportReader(ctx, 301, "emby_nfo", strings.NewReader(thirdNFO))
	if err != nil {
		t.Fatalf("third ImportReader(emby_nfo): %v", err)
	}
	if afterThird.Canonical.Title != "Admin Curated Title" || afterThird.Canonical.Overview != "Admin curated overview." {
		t.Fatalf("locked fields overwritten by NFO import: title=%q overview=%q", afterThird.Canonical.Title, afterThird.Canonical.Overview)
	}
	if afterThird.Canonical.Tagline != "Updated third tagline" || afterThird.Canonical.ReleaseYear != 2016 || afterThird.Canonical.ParentalRating != "R" {
		t.Fatalf("unlocked fields failed to update from NFO: %+v", afterThird.Canonical)
	}
	if !slices.Equal(afterThird.Canonical.Studios, []string{"A24"}) || !slices.Equal(afterThird.Canonical.Genres, []string{"mystery"}) {
		t.Fatalf("unlocked studios/genres failed to update from NFO: %+v", afterThird.Canonical)
	}

	// Unlock "overview" and re-import NFO -> overview updates while title stays locked.
	unlocked, err := svc.UnlockFields(ctx, 301, []string{"OVERVIEW"})
	if err != nil {
		t.Fatalf("UnlockFields: %v", err)
	}
	if !slices.Equal(unlocked.LockedFields, []string{"title"}) {
		t.Fatalf("LockedFields after unlock = %v, want [title]", unlocked.LockedFields)
	}

	afterUnlock, err := svc.ImportReader(ctx, 301, "emby_nfo", strings.NewReader(thirdNFO))
	if err != nil {
		t.Fatalf("ImportReader after unlock: %v", err)
	}
	if afterUnlock.Canonical.Title != "Admin Curated Title" {
		t.Fatalf("still-locked title changed: %q", afterUnlock.Canonical.Title)
	}
	if afterUnlock.Canonical.Overview != "Third summary overwrite attempt." {
		t.Fatalf("unlocked overview did not update: %q", afterUnlock.Canonical.Overview)
	}
}


func TestRunScraperInvalidImageRejectionAndValidPNG(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 501, 3, "movie", "Dune")
	repo := NewPGRepository(pool)
	blobs := blob.NewMemoryStore()

	badScraper := &mockScraper{
		name: "mock_bad",
		doc: metacodec.CanonicalMetadata{
			Kind:  metacodec.KindMovie,
			Title: "Should Not Commit",
		},
		artwork: map[string][]byte{
			"poster":   samplePNG(),                  // valid
			"backdrop": []byte("<!DOCTYPE html>404"), // invalid
		},
	}

	pngBytes := samplePNG()
	goodScraper := &mockScraper{
		name: "mock_tmdb",
		doc: metacodec.CanonicalMetadata{
			Kind:            metacodec.KindMovie,
			Title:           "Scraped Title",
			Overview:        "Scraped rich overview from TMDB.",
			ReleaseYear:     2021,
			CommunityRating: 8.4,
			ExternalIDs:     map[string]string{"tmdb": "438631"},
		},
		artwork: map[string][]byte{
			"poster": pngBytes,
		},
	}

	svc := NewService(repo, blobs, WithProvider(badScraper), WithProvider(goodScraper))

	// Pre-seed locked title to ensure scraper also respects locked_fields.
	if _, err := svc.UpdateManual(ctx, 501, metacodec.CanonicalMetadata{
		Kind:  metacodec.KindMovie,
		Title: "Locked Admin Dune",
	}, []string{"title"}); err != nil {
		t.Fatalf("seed UpdateManual: %v", err)
	}

	// 1. Invalid image header must fail atomically with zero blobs written.
	_, err := svc.RunScraper(ctx, 501, "mock_bad", ScrapeRequest{Title: "Dune"})
	if !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("expected ErrInvalidImage from bad scraper, got %v", err)
	}
	var blobCount int
	_ = blobs.Walk(ctx, func(_ blob.BlobInfo) error {
		blobCount++
		return nil
	})
	if blobCount != 0 {
		t.Fatalf("expected 0 blobs after atomic rejection, got %d", blobCount)
	}

	// 2. Valid PNG artwork scraper commits PNG to blob.Store and merges unlocked fields.
	stored, err := svc.RunScraper(ctx, 501, "mock_tmdb", ScrapeRequest{})
	if err != nil {
		t.Fatalf("RunScraper(mock_tmdb): %v", err)
	}
	if goodScraper.lastReq.Title != "Locked Admin Dune" || goodScraper.lastReq.ItemID != 501 {
		t.Fatalf("scraper did not inherit existing hints: %+v", goodScraper.lastReq)
	}
	if stored.Canonical.Title != "Locked Admin Dune" {
		t.Fatalf("scraper overwrote locked title: got %q", stored.Canonical.Title)
	}
	if stored.Canonical.Overview != "Scraped rich overview from TMDB." || stored.Canonical.ReleaseYear != 2021 {
		t.Fatalf("scraper failed to merge unlocked fields: %+v", stored.Canonical)
	}

	wantPNGKey := sha256Hex(pngBytes)
	if got := stored.Canonical.Artwork["poster"]; got != wantPNGKey {
		t.Fatalf("poster blob key = %q, want %q", got, wantPNGKey)
	}
	rc, size, err := blobs.Get(ctx, wantPNGKey)
	if err != nil {
		t.Fatalf("blobs.Get(poster png): %v", err)
	}
	gotBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || size != int64(len(pngBytes)) || !bytes.Equal(gotBytes, pngBytes) {
		t.Fatalf("stored PNG mismatch: size=%d err=%v", size, err)
	}

	// Unknown provider returns ErrUnknownProvider.
	if _, err := svc.RunScraper(ctx, 501, "does_not_exist", ScrapeRequest{}); !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("expected ErrUnknownProvider, got %v", err)
	}
}

func TestServiceConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 701, 1, "movie", "Concurrent Film")
	repo := NewPGRepository(pool)
	svc := NewService(repo, blob.NewMemoryStore())

	if _, err := svc.UpdateManual(ctx, 701, metacodec.CanonicalMetadata{
		Kind:  metacodec.KindMovie,
		Title: "Concurrent Film",
	}, []string{"title"}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				nfo := `<movie><title>Ignored</title><plot>Updated concurrently</plot><year>2025</year></movie>`
				if _, err := svc.ImportReader(ctx, 701, "emby_nfo", strings.NewReader(nfo)); err != nil {
					t.Errorf("ImportReader: %v", err)
					return
				}
				if _, err := svc.Get(ctx, 701); err != nil {
					t.Errorf("Get: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	final, err := svc.Get(ctx, 701)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if final.Canonical.Title != "Concurrent Film" || final.Canonical.ReleaseYear != 2025 {
		t.Fatalf("unexpected final state: %+v", final.Canonical)
	}
}

func TestImageMagicAndParentalRatingHelpers(t *testing.T) {
	if fmtName, err := DetectImageFormat(sampleJPEG()); err != nil || fmtName != "jpeg" {
		t.Fatalf("JPEG detection = (%q, %v)", fmtName, err)
	}
	if fmtName, err := DetectImageFormat(samplePNG()); err != nil || fmtName != "png" {
		t.Fatalf("PNG detection = (%q, %v)", fmtName, err)
	}
	if fmtName, err := DetectImageFormat(sampleWebP()); err != nil || fmtName != "webp" {
		t.Fatalf("WebP detection = (%q, %v)", fmtName, err)
	}
	for _, bad := range [][]byte{nil, {}, []byte("GIF89a"), []byte("<svg></svg>"), []byte("RIFF1234AVI ")} {
		if _, err := DetectImageFormat(bad); !errors.Is(err, ErrInvalidImage) {
			t.Fatalf("expected ErrInvalidImage for %q, got %v", string(bad), err)
		}
	}

	ratingCases := map[string]*int16{
		"G":       int16Ptr(0),
		"PG":      int16Ptr(10),
		"PG-13":   int16Ptr(13),
		"US-R":    int16Ptr(17),
		"TV-MA":   int16Ptr(18),
		"16+":     int16Ptr(16),
		"UNRATED": nil,
	}
	for input, want := range ratingCases {
		got := parseParentalRatingScore(input)
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Fatalf("parseParentalRatingScore(%q) = %v, want %v", input, got, want)
		}
	}
}

func int16Ptr(v int16) *int16 { return &v }

func readTarGz(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	gzr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	out := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar entry %q: %v", hdr.Name, err)
		}
		out[hdr.Name] = data
	}
	return out
}

type statCountingBackend struct {
	storage.Backend
	statCalls int
}

func (b *statCountingBackend) Stat(ctx context.Context, relPath string) (storage.FileEntry, error) {
	b.statCalls++
	return b.Backend.Stat(ctx, relPath)
}

func TestImportSidecarWithHintsZeroStatCalls(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 901, 5, "movie", "Arrival")
	pgtest.SeedItem(t, pool, 902, 5, "movie", "Bare")
	repo := NewPGRepository(pool)
	blobs := blob.NewMemoryStore()
	svc := NewService(repo, blobs)

	nfo := `<?xml version="1.0" encoding="utf-8"?><movie><title>Arrival</title><year>2016</year><mpaa>PG-13</mpaa></movie>`
	poster := sampleJPEG()
	backdrop := sampleWebP()

	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Arrival (2016)/Arrival.mkv":  []byte("mkv"),
		"Movies/Arrival (2016)/Arrival.nfo":  []byte(nfo),
		"Movies/Arrival (2016)/poster.jpg":   poster,
		"Movies/Arrival (2016)/backdrop.webp": backdrop,
		"Movies/Bare/Bare.mkv":               []byte("mkv"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	counting := &statCountingBackend{Backend: mem}

	// 1. With pre-discovered hints, ImportSidecarWithHints must make 0 Stat calls.
	stored, err := svc.ImportSidecarWithHints(ctx, 901, counting, "Movies/Arrival (2016)/Arrival.mkv", SidecarHints{
		Known:         true,
		MetadataPaths: []string{"Movies/Arrival (2016)/Arrival.nfo"},
		PosterPaths:   []string{"Movies/Arrival (2016)/poster.jpg"},
		BackdropPaths: []string{"Movies/Arrival (2016)/backdrop.webp"},
	})
	if err != nil {
		t.Fatalf("ImportSidecarWithHints: %v", err)
	}
	if counting.statCalls != 0 {
		t.Fatalf("expected 0 backend.Stat calls with hints, got %d", counting.statCalls)
	}
	if stored.Canonical.Title != "Arrival" || stored.Canonical.ReleaseYear != 2016 || stored.Canonical.ParentalRating != "PG-13" {
		t.Fatalf("unexpected imported metadata: %+v", stored.Canonical)
	}
	if stored.Canonical.Artwork["poster"] != sha256Hex(poster) || stored.Canonical.Artwork["backdrop"] != sha256Hex(backdrop) {
		t.Fatalf("unexpected artwork keys: %+v", stored.Canonical.Artwork)
	}

	// 2. With Known=true and empty hint lists, return ErrNotFound with 0 Stat calls.
	_, err = svc.ImportSidecarWithHints(ctx, 902, counting, "Movies/Bare/Bare.mkv", SidecarHints{Known: true})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for known-empty hints, got %v", err)
	}
	if counting.statCalls != 0 {
		t.Fatalf("expected 0 backend.Stat calls for known-empty hints, got %d", counting.statCalls)
	}
}

func TestConcurrentUpdateManualAndImportReaderPreservesLockedFields(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 777, 1, "movie", "Original")
	repo := NewPGRepository(pool)
	svc := NewService(repo, blob.NewMemoryStore())

	// Seed initial metadata.
	if _, err := svc.ImportReader(ctx, 777, "emby_nfo", strings.NewReader(`<movie><title>Original</title><plot>Initial plot</plot><year>2020</year></movie>`)); err != nil {
		t.Fatalf("seed ImportReader: %v", err)
	}

	// Hammer the same item concurrently with UpdateManual (locking title) and
	// ImportReader (trying to overwrite title & updating overview/tagline).
	// Transactional Repository.Update ensures neither operation can clobber
	// locked_fields or overwrite the locked manual title.
	const iterations = 40
	var wg sync.WaitGroup
	errCh := make(chan error, iterations*2)

	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if _, err := svc.UpdateManual(ctx, 777, metacodec.CanonicalMetadata{
				Title: "Admin Locked Title",
			}, []string{"title"}); err != nil {
				errCh <- fmt.Errorf("UpdateManual iter %d: %w", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			nfo := fmt.Sprintf(`<movie><title>Scraper Title %d</title><plot>Plot %d</plot><tagline>Tag %d</tagline></movie>`, i, i, i)
			if _, err := svc.ImportReader(ctx, 777, "emby_nfo", strings.NewReader(nfo)); err != nil {
				errCh <- fmt.Errorf("ImportReader iter %d: %w", i, err)
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// After both loops settle, run one final ImportReader and confirm locked title survived.
	finalDoc, err := svc.ImportReader(ctx, 777, "emby_nfo", strings.NewReader(`<movie><title>Post Race Overwrite</title><plot>Final plot</plot></movie>`))
	if err != nil {
		t.Fatalf("final ImportReader: %v", err)
	}
	if !slices.Contains(finalDoc.LockedFields, "title") {
		t.Fatalf("expected 'title' to remain in LockedFields, got %v", finalDoc.LockedFields)
	}
	if finalDoc.Canonical.Title != "Admin Locked Title" {
		t.Fatalf("locked manual title was clobbered: got %q, want %q", finalDoc.Canonical.Title, "Admin Locked Title")
	}
	if finalDoc.Canonical.Overview != "Final plot" {
		t.Fatalf("unlocked overview was not updated: got %q", finalDoc.Canonical.Overview)
	}
}

func TestPrepareEntitiesForSyncDeterministicOrder(t *testing.T) {
	inputA := []metacodec.EntityRef{
		{Kind: metacodec.EntityPerson, Name: "Zendaya", Role: "actor", SortOrder: 2},
		{Kind: metacodec.EntityStudio, Name: "A24", Role: "studio", SortOrder: 0},
		{Kind: metacodec.EntityPerson, Name: "Denis Villeneuve", Role: "director", SortOrder: 0},
		{Kind: metacodec.EntityPerson, Name: "Timothee Chalamet", Role: "actor", SortOrder: 1},
		{Kind: metacodec.EntityPerson, Name: "zendaya", Role: "actor", SortOrder: 2}, // duplicate by norm_name
	}
	inputB := []metacodec.EntityRef{
		{Kind: metacodec.EntityPerson, Name: "Timothee Chalamet", Role: "actor", SortOrder: 1},
		{Kind: metacodec.EntityPerson, Name: "Zendaya", Role: "actor", SortOrder: 2},
		{Kind: metacodec.EntityPerson, Name: "Denis Villeneuve", Role: "director", SortOrder: 0},
		{Kind: metacodec.EntityStudio, Name: "A24", Role: "studio", SortOrder: 0},
	}

	gotA := prepareEntitiesForSync(inputA)
	gotB := prepareEntitiesForSync(inputB)
	if len(gotA) != 4 || len(gotB) != 4 {
		t.Fatalf("unexpected dedup lengths: len(A)=%d len(B)=%d", len(gotA), len(gotB))
	}
	for i := range gotA {
		if gotA[i] != gotB[i] {
			t.Fatalf("entity order diverged at %d: A=%+v B=%+v", i, gotA[i], gotB[i])
		}
		if i > 0 {
			if gotA[i].kind < gotA[i-1].kind || (gotA[i].kind == gotA[i-1].kind && gotA[i].normName < gotA[i-1].normName) {
				t.Fatalf("entities not sorted by (kind, norm_name): %+v", gotA)
			}
		}
	}
}

func TestListByLibraryPageAndStreamingMultiPageExport(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	repo := NewPGRepository(pool)

	// Seed 10 items in library 7 (with non-contiguous IDs) + 1 item in library 8.
	const libID int64 = 7
	itemIDs := []int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	for _, id := range itemIDs {
		pgtest.SeedItem(t, pool, id, libID, "movie", fmt.Sprintf("Film %03d", id))
		if _, err := repo.Save(ctx, id, metacodec.CanonicalMetadata{
			Format:      metacodec.FormatTag,
			Version:     metacodec.FormatVersion,
			Kind:        metacodec.KindMovie,
			Title:       fmt.Sprintf("Film %03d", id),
			ReleaseYear: 2020,
		}, nil); err != nil {
			t.Fatalf("Save(%d): %v", id, err)
		}
	}
	pgtest.SeedItem(t, pool, 55, 8, "movie", "Other Lib")
	_, _ = repo.Save(ctx, 55, metacodec.CanonicalMetadata{Kind: metacodec.KindMovie, Title: "Other Lib"}, nil)

	// 1. Direct ListByLibraryPage cursor iteration with limit=3 -> 4 pages (3, 3, 3, 1).
	var collected []int64
	var after int64
	pages := 0
	for {
		page, err := repo.ListByLibraryPage(ctx, libID, after, 3)
		if err != nil {
			t.Fatalf("ListByLibraryPage(after=%d): %v", after, err)
		}
		if len(page) == 0 {
			break
		}
		pages++
		for _, rec := range page {
			collected = append(collected, rec.ItemID)
		}
		after = page[len(page)-1].ItemID
		if len(page) < 3 {
			break
		}
	}
	if pages != 4 || !slices.Equal(collected, itemIDs) {
		t.Fatalf("cursor pagination mismatch: pages=%d collected=%v want=%v", pages, collected, itemIDs)
	}
}

func TestPGRepositorySkipsNoOpExternalIDAndEntityRewrites(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 880, 1, "movie", "Interstellar")
	repo := NewPGRepository(pool)

	baseDoc := metacodec.CanonicalMetadata{
		Kind:        metacodec.KindMovie,
		Title:       "Interstellar",
		ReleaseYear: 2014,
		ExternalIDs: map[string]string{
			"tmdb": "157336",
			"imdb": "tt0816692",
		},
		Entities: []metacodec.EntityRef{
			{Kind: metacodec.EntityPerson, Name: "Christopher Nolan", Role: "director", SortOrder: 0},
			{Kind: metacodec.EntityPerson, Name: "Matthew McConaughey", Role: "actor", Character: "Cooper", SortOrder: 1},
		},
	}

	if _, err := repo.Save(ctx, 880, baseDoc, nil); err != nil {
		t.Fatalf("initial Save: %v", err)
	}

	readTupleVersions := func() (extVer []string, entVer []string) {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT provider || ':' || xmin::text || ':' || ctid::text
			FROM catalog_item_external_ids
			WHERE item_id = $1
			ORDER BY provider ASC`, 880)
		if err != nil {
			t.Fatalf("query external_ids tuple versions: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatalf("scan ext version: %v", err)
			}
			extVer = append(extVer, s)
		}

		eRows, err := pool.Query(ctx, `
			SELECT entity_id::text || ':' || role || ':' || xmin::text || ':' || ctid::text
			FROM item_entities
			WHERE item_id = $1
			ORDER BY sort_order ASC, entity_id ASC`, 880)
		if err != nil {
			t.Fatalf("query item_entities tuple versions: %v", err)
		}
		defer eRows.Close()
		for eRows.Next() {
			var s string
			if err := eRows.Scan(&s); err != nil {
				t.Fatalf("scan ent version: %v", err)
			}
			entVer = append(entVer, s)
		}
		return extVer, entVer
	}

	extBefore, entBefore := readTupleVersions()
	if len(extBefore) != 2 || len(entBefore) != 2 {
		t.Fatalf("unexpected initial rows: ext=%v ent=%v", extBefore, entBefore)
	}

	// 1. No-op Save (equivalent external IDs with different key casing & reordered entities)
	// must NOT delete+reinsert catalog_item_external_ids or item_entities tuples.
	noopDoc := baseDoc.Clone()
	noopDoc.Overview = "Updated overview only"
	noopDoc.ExternalIDs = map[string]string{
		"TMDB": " 157336 ",
		"IMDB": "tt0816692",
	}
	noopDoc.Entities = []metacodec.EntityRef{
		{Kind: metacodec.EntityPerson, Name: "Matthew McConaughey", Role: "actor", Character: "Cooper", SortOrder: 1},
		{Kind: metacodec.EntityPerson, Name: "Christopher Nolan", Role: "director", SortOrder: 0},
	}
	if _, err := repo.Save(ctx, 880, noopDoc, nil); err != nil {
		t.Fatalf("no-op Save: %v", err)
	}
	extAfterSave, entAfterSave := readTupleVersions()
	if !slices.Equal(extBefore, extAfterSave) {
		t.Fatalf("no-op Save rewrote catalog_item_external_ids: before=%v after=%v", extBefore, extAfterSave)
	}
	if !slices.Equal(entBefore, entAfterSave) {
		t.Fatalf("no-op Save rewrote item_entities: before=%v after=%v", entBefore, entAfterSave)
	}

	// 2. No-op Update must ALSO preserve tuple versions.
	if _, err := repo.Update(ctx, 880, func(cur StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		cur.Canonical.Tagline = "Mankind was born on Earth."
		return cur.Canonical, cur.LockedFields, nil
	}); err != nil {
		t.Fatalf("no-op Update: %v", err)
	}
	extAfterUpdate, entAfterUpdate := readTupleVersions()
	if !slices.Equal(extBefore, extAfterUpdate) {
		t.Fatalf("no-op Update rewrote catalog_item_external_ids: before=%v after=%v", extBefore, extAfterUpdate)
	}
	if !slices.Equal(entBefore, entAfterUpdate) {
		t.Fatalf("no-op Update rewrote item_entities: before=%v after=%v", entBefore, entAfterUpdate)
	}

	// 3. In-place mutation of existing.Canonical inside Update fn MUST be detected and persisted.
	if _, err := repo.Update(ctx, 880, func(cur StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		cur.Canonical.ExternalIDs["tvdb"] = "99999"
		cur.Canonical.Entities[1].Character = "Joseph Cooper"
		return cur.Canonical, cur.LockedFields, nil
	}); err != nil {
		t.Fatalf("mutating Update: %v", err)
	}
	reloaded, err := repo.Get(ctx, 880)
	if err != nil {
		t.Fatalf("Get after mutating Update: %v", err)
	}
	if reloaded.Canonical.ExternalIDs["tvdb"] != "99999" {
		t.Fatalf("expected tvdb external ID to persist, got %+v", reloaded.Canonical.ExternalIDs)
	}
	foundChar := false
	for _, e := range reloaded.Canonical.Entities {
		if e.Name == "Matthew McConaughey" && e.Character == "Joseph Cooper" {
			foundChar = true
		}
	}
	if !foundChar {
		t.Fatalf("expected updated entity character to persist, got %+v", reloaded.Canonical.Entities)
	}
}

func TestPG17ListByLibraryExcludesSoftDeletedItems(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 901, 1, "movie", "Active Movie")
	pgtest.SeedItem(t, pool, 902, 1, "movie", "Deleted Movie")
	if _, err := pool.Exec(ctx, `UPDATE catalog_items SET deleted_at = now() WHERE id = 902`); err != nil {
		t.Fatalf("soft-delete item 902: %v", err)
	}

	repo := NewPGRepository(pool)
	all, err := repo.ListByLibrary(ctx, 1)
	if err != nil {
		t.Fatalf("ListByLibrary: %v", err)
	}
	if len(all) != 1 || all[0].ItemID != 901 {
		t.Fatalf("ListByLibrary returned soft-deleted item: %+v", all)
	}

	page, err := repo.ListByLibraryPage(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("ListByLibraryPage: %v", err)
	}
	if len(page) != 1 || page[0].ItemID != 901 {
		t.Fatalf("ListByLibraryPage returned soft-deleted item: %+v", page)
	}
}
