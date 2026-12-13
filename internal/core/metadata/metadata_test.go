package metadata

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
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
	name    string
	doc     metacodec.CanonicalMetadata
	artwork map[string][]byte
	err     error
	lastReq ScrapeRequest
}

func (m *mockScraper) Name() string { return m.name }

func (m *mockScraper) Fetch(_ context.Context, req ScrapeRequest) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	m.lastReq = req
	if m.err != nil {
		return metacodec.CanonicalMetadata{}, nil, m.err
	}
	return m.doc.Clone(), m.artwork, nil
}

func TestImportSidecarNFOAndArtwork(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	repo.SetItemLibrary(101, 7)
	blobs := blob.NewMemoryStore()
	eventBus := bus.NewMemoryBus("node-1")
	svc := NewService(repo, blobs, eventBus)

	var (
		mu     sync.Mutex
		events []CatalogDeltaEvent
	)
	unsub := eventBus.Subscribe(bus.TopicCatalogWakeup, func(_ context.Context, ev bus.Event) {
		var delta CatalogDeltaEvent
		if err := json.Unmarshal(ev.Payload, &delta); err == nil {
			mu.Lock()
			events = append(events, delta)
			mu.Unlock()
		}
	})
	defer unsub()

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

func TestImportSidecarPrefersGobyJSONAndRejectsBadImage(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	blobs := blob.NewMemoryStore()
	svc := NewService(repo, blobs, nil)

	gobyJSON := `{
  "format": "goby.meta.v1",
  "version": 1,
  "kind": "movie",
  "title": "Preferred Goby Title",
  "release_year": 2024
}`
	nfo := `<movie><title>Fallback NFO Title</title><year>2020</year></movie>`

	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Demo/Demo.mkv":       []byte("mkv"),
		"Movies/Demo/Demo.goby.json": []byte(gobyJSON),
		"Movies/Demo/Demo.nfo":       []byte(nfo),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}

	stored, err := svc.ImportSidecar(ctx, 201, backend, "Movies/Demo/Demo.mkv")
	if err != nil {
		t.Fatalf("ImportSidecar: %v", err)
	}
	if stored.Canonical.Title != "Preferred Goby Title" || stored.Canonical.ReleaseYear != 2024 {
		t.Fatalf("expected .goby.json precedence over .nfo, got %+v", stored.Canonical)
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
	if _, err := repo.Get(ctx, 202); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected item 202 to remain uncommitted, got err=%v", err)
	}
}

func TestManualEditLocksPreservedAcrossImportsAndUnlock(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	repo.SetItemLibrary(301, 1)
	eventBus := bus.NewMemoryBus("node-1")
	svc := NewService(repo, blob.NewMemoryStore(), eventBus)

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
	if afterNFO.Canonical.CommunityRating != 9.1 || !slices.Equal(afterNFO.Canonical.Genres, []string{"Sci-Fi"}) {
		t.Fatalf("unlocked rating/genres failed to update: %+v", afterNFO.Canonical)
	}

	// Subsequent Plex JSON import must also preserve locked "title" and "overview".
	plexJSON := `{
  "MediaContainer": {
    "size": 1,
    "Metadata": [{
      "type": "movie",
      "title": "Plex Overwrite Attempt",
      "summary": "Plex summary overwrite attempt.",
      "tagline": "Updated Plex tagline",
      "year": 2016,
      "contentRating": "R",
      "studio": "A24",
      "Genre": [{"tag": "Mystery"}]
    }]
  }
}`
	afterPlex, err := svc.ImportReader(ctx, 301, "plex", strings.NewReader(plexJSON))
	if err != nil {
		t.Fatalf("ImportReader(plex): %v", err)
	}
	if afterPlex.Canonical.Title != "Admin Curated Title" || afterPlex.Canonical.Overview != "Admin curated overview." {
		t.Fatalf("locked fields overwritten by Plex import: title=%q overview=%q", afterPlex.Canonical.Title, afterPlex.Canonical.Overview)
	}
	if afterPlex.Canonical.Tagline != "Updated Plex tagline" || afterPlex.Canonical.ReleaseYear != 2016 || afterPlex.Canonical.ParentalRating != "R" {
		t.Fatalf("unlocked fields failed to update from Plex: %+v", afterPlex.Canonical)
	}
	if !slices.Equal(afterPlex.Canonical.Studios, []string{"A24"}) || !slices.Equal(afterPlex.Canonical.Genres, []string{"Mystery"}) {
		t.Fatalf("unlocked studios/genres failed to update from Plex: %+v", afterPlex.Canonical)
	}

	// Unlock "overview" and re-import Plex JSON -> overview updates while title stays locked.
	unlocked, err := svc.UnlockFields(ctx, 301, []string{"OVERVIEW"})
	if err != nil {
		t.Fatalf("UnlockFields: %v", err)
	}
	if !slices.Equal(unlocked.LockedFields, []string{"title"}) {
		t.Fatalf("LockedFields after unlock = %v, want [title]", unlocked.LockedFields)
	}

	afterUnlock, err := svc.ImportReader(ctx, 301, "plex", strings.NewReader(plexJSON))
	if err != nil {
		t.Fatalf("ImportReader after unlock: %v", err)
	}
	if afterUnlock.Canonical.Title != "Admin Curated Title" {
		t.Fatalf("still-locked title changed: %q", afterUnlock.Canonical.Title)
	}
	if afterUnlock.Canonical.Overview != "Plex summary overwrite attempt." {
		t.Fatalf("unlocked overview did not update: %q", afterUnlock.Canonical.Overview)
	}
}

func TestExportItemAndLibraryArchiveRoundTrip(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	fixedTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	repo.SetClock(func() time.Time { return fixedTime })

	repo.SetItemLibrary(10, 42)
	repo.SetItemLibrary(20, 42)
	repo.SetItemLibrary(30, 99) // Different library; must be excluded from library 42 export.

	svc := NewService(repo, blob.NewMemoryStore(), nil)

	doc1 := metacodec.CanonicalMetadata{
		Format:          metacodec.FormatTag,
		Version:         metacodec.FormatVersion,
		Kind:            metacodec.KindMovie,
		Title:           "Blade Runner 2049",
		SortTitle:       "Blade Runner 2049",
		OriginalTitle:   "Blade Runner 2049",
		Overview:        "A young blade runner unearths a long-buried secret.",
		Tagline:         "More human than human.",
		ReleaseYear:     2017,
		PremiereDate:    "2017-10-06",
		ParentalRating:  "R",
		CommunityRating: 8.0,
		Genres:          []string{"Sci-Fi", "Drama"},
		Tags:            []string{"cyberpunk"},
		Studios:         []string{"Alcon Entertainment"},
		ExternalIDs:     map[string]string{"tmdb": "335984", "imdb": "tt1856101"},
		Entities: []metacodec.EntityRef{
			{Kind: metacodec.EntityPerson, Name: "Denis Villeneuve", Role: "director"},
			{Kind: metacodec.EntityPerson, Name: "Ryan Gosling", Role: "actor", Character: "K", SortOrder: 0},
		},
	}
	doc2 := metacodec.CanonicalMetadata{
		Format:          metacodec.FormatTag,
		Version:         metacodec.FormatVersion,
		Kind:            metacodec.KindSeries,
		Title:           "Severance",
		SortTitle:       "Severance",
		Overview:        "Mark leads a team of office workers whose memories have been surgically divided.",
		ReleaseYear:     2022,
		PremiereDate:    "2022-02-18",
		ParentalRating:  "TV-MA",
		CommunityRating: 8.7,
		Genres:          []string{"Drama", "Sci-Fi"},
		Studios:         []string{"Apple Studios"},
		ExternalIDs:     map[string]string{"tmdb": "95396"},
	}
	docOther := metacodec.CanonicalMetadata{
		Format:  metacodec.FormatTag,
		Version: metacodec.FormatVersion,
		Kind:    metacodec.KindMovie,
		Title:   "Other Library Film",
	}

	if _, err := repo.Save(ctx, 10, doc1, nil); err != nil {
		t.Fatalf("save doc1: %v", err)
	}
	if _, err := repo.Save(ctx, 20, doc2, nil); err != nil {
		t.Fatalf("save doc2: %v", err)
	}
	if _, err := repo.Save(ctx, 30, docOther, nil); err != nil {
		t.Fatalf("save docOther: %v", err)
	}

	codecs := []struct {
		name string
		ext  string
	}{
		{name: "goby", ext: ".goby.json"},
		{name: "emby_nfo", ext: ".nfo"},
		{name: "plex", ext: ".plex.json"},
	}

	for _, tc := range codecs {
		t.Run(tc.name, func(t *testing.T) {
			// 1. ExportItem + round-trip re-import.
			var itemBuf bytes.Buffer
			if err := svc.ExportItem(ctx, 10, tc.name, &itemBuf); err != nil {
				t.Fatalf("ExportItem(%s): %v", tc.name, err)
			}

			reimportRepo := NewMemoryRepository()
			reimportSvc := NewService(reimportRepo, blob.NewMemoryStore(), nil)
			reimported, err := reimportSvc.ImportReader(ctx, 1000, tc.name, bytes.NewReader(itemBuf.Bytes()))
			if err != nil {
				t.Fatalf("round-trip ImportReader(%s): %v", tc.name, err)
			}
			if reimported.Canonical.Title != doc1.Title ||
				reimported.Canonical.Kind != doc1.Kind ||
				reimported.Canonical.ReleaseYear != doc1.ReleaseYear ||
				reimported.Canonical.Overview != doc1.Overview ||
				reimported.Canonical.ParentalRating != doc1.ParentalRating {
				t.Fatalf("round-trip mismatch for %s: got %+v", tc.name, reimported.Canonical)
			}
			if reimported.Canonical.ExternalIDs["tmdb"] != "335984" {
				t.Fatalf("round-trip tmdb id lost for %s: %+v", tc.name, reimported.Canonical.ExternalIDs)
			}

			// 2. ExportLibraryArchive (.tar.gz) for library 42.
			var archiveBuf bytes.Buffer
			if err := svc.ExportLibraryArchive(ctx, 42, tc.name, &archiveBuf); err != nil {
				t.Fatalf("ExportLibraryArchive(%s): %v", tc.name, err)
			}

			files := readTarGz(t, archiveBuf.Bytes())
			manifestRaw, ok := files["manifest.json"]
			if !ok {
				t.Fatalf("missing manifest.json in %s archive", tc.name)
			}
			var manifest ArchiveManifest
			if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
				t.Fatalf("unmarshal manifest: %v", err)
			}
			if manifest.Format != ArchiveFormatTag || manifest.LibraryID != 42 || manifest.Codec != tc.name || manifest.ItemCount != 2 {
				t.Fatalf("unexpected manifest: %+v", manifest)
			}
			if len(files) != 3 { // manifest.json + items/10 + items/20 (excludes item 30 from lib 99)
				t.Fatalf("archive file count = %d, want 3", len(files))
			}

			for _, entry := range manifest.Items {
				if !strings.HasSuffix(entry.Path, tc.ext) {
					t.Fatalf("entry path %q missing expected suffix %q", entry.Path, tc.ext)
				}
				payload, exists := files[entry.Path]
				if !exists {
					t.Fatalf("archive missing entry %q listed in manifest", entry.Path)
				}
				roundTrip, err := reimportSvc.ImportReader(ctx, entry.ItemID+5000, tc.name, bytes.NewReader(payload))
				if err != nil {
					t.Fatalf("re-import archive entry %q (%s): %v", entry.Path, tc.name, err)
				}
				if roundTrip.Canonical.Title != entry.Title {
					t.Fatalf("re-imported title %q != manifest title %q", roundTrip.Canonical.Title, entry.Title)
				}
			}
		})
	}
}

func TestRunScraperInvalidImageRejectionAndValidPNG(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	repo.SetItemLibrary(501, 3)
	blobs := blob.NewMemoryStore()
	eventBus := bus.NewMemoryBus("node-1")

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

	svc := NewService(repo, blobs, eventBus, WithScraper(badScraper), WithScraper(goodScraper))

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

	// Unknown scraper returns ErrUnknownScraper.
	if _, err := svc.RunScraper(ctx, 501, "does_not_exist", ScrapeRequest{}); !errors.Is(err, ErrUnknownScraper) {
		t.Fatalf("expected ErrUnknownScraper, got %v", err)
	}
}

func TestServiceConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	repo.SetItemLibrary(701, 1)
	svc := NewService(repo, blob.NewMemoryStore(), bus.NewMemoryBus("node-race"))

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
				var buf bytes.Buffer
				if err := svc.ExportItem(ctx, 701, "goby", &buf); err != nil {
					t.Errorf("ExportItem: %v", err)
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
	repo := NewMemoryRepository()
	repo.SetItemLibrary(901, 5)
	repo.SetItemLibrary(902, 5)
	blobs := blob.NewMemoryStore()
	svc := NewService(repo, blobs, nil)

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
	repo := NewMemoryRepository()
	repo.SetItemLibrary(777, 1)
	svc := NewService(repo, blob.NewMemoryStore(), nil)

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

type pageSpyRepo struct {
	*MemoryRepository
	pageCalls     int
	fullListCalls int
	cursors       []int64
}

func (r *pageSpyRepo) ListByLibrary(ctx context.Context, libraryID int64) ([]StoredMetadata, error) {
	r.fullListCalls++
	return r.MemoryRepository.ListByLibrary(ctx, libraryID)
}

func (r *pageSpyRepo) ListByLibraryPage(ctx context.Context, libraryID, afterItemID int64, limit int) ([]StoredMetadata, error) {
	r.pageCalls++
	r.cursors = append(r.cursors, afterItemID)
	return r.MemoryRepository.ListByLibraryPage(ctx, libraryID, afterItemID, limit)
}

func TestListByLibraryPageAndStreamingMultiPageExport(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryRepository()
	spy := &pageSpyRepo{MemoryRepository: mem}

	// Seed 10 items in library 7 (with non-contiguous IDs) + 2 items in library 8.
	const libID int64 = 7
	itemIDs := []int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	for _, id := range itemIDs {
		mem.SetItemLibrary(id, libID)
		if _, err := mem.Save(ctx, id, metacodec.CanonicalMetadata{
			Format:      metacodec.FormatTag,
			Version:     metacodec.FormatVersion,
			Kind:        metacodec.KindMovie,
			Title:       fmt.Sprintf("Film %03d", id),
			ReleaseYear: 2020,
		}, nil); err != nil {
			t.Fatalf("Save(%d): %v", id, err)
		}
	}
	mem.SetItemLibrary(55, 8)
	_, _ = mem.Save(ctx, 55, metacodec.CanonicalMetadata{Kind: metacodec.KindMovie, Title: "Other Lib"}, nil)

	// 1. Direct ListByLibraryPage cursor iteration with limit=3 -> 4 pages (3, 3, 3, 1).
	var collected []int64
	var after int64
	pages := 0
	for {
		page, err := mem.ListByLibraryPage(ctx, libID, after, 3)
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

	// 2. ExportLibraryArchive streams across multiple pages using ListByLibraryPage only (0 ListByLibrary calls).
	svc := NewService(spy, blob.NewMemoryStore(), nil, WithExportPageSize(3))
	var archiveBuf bytes.Buffer
	if err := svc.ExportLibraryArchive(ctx, libID, "goby", &archiveBuf); err != nil {
		t.Fatalf("ExportLibraryArchive: %v", err)
	}
	if spy.fullListCalls != 0 {
		t.Fatalf("expected 0 ListByLibrary calls during streaming export, got %d", spy.fullListCalls)
	}
	if spy.pageCalls != 4 {
		t.Fatalf("expected 4 ListByLibraryPage calls (10 items / pageSize 3), got %d (cursors=%v)", spy.pageCalls, spy.cursors)
	}
	wantCursors := []int64{0, 30, 60, 90}
	if !slices.Equal(spy.cursors, wantCursors) {
		t.Fatalf("cursors = %v, want %v", spy.cursors, wantCursors)
	}

	files := readTarGz(t, archiveBuf.Bytes())
	var manifest ArchiveManifest
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if manifest.ItemCount != len(itemIDs) || len(manifest.Items) != len(itemIDs) {
		t.Fatalf("manifest item count = (%d, %d), want %d", manifest.ItemCount, len(manifest.Items), len(itemIDs))
	}
	if len(files) != len(itemIDs)+1 {
		t.Fatalf("archive entry count = %d, want %d", len(files), len(itemIDs)+1)
	}
	for i, wantID := range itemIDs {
		gotItem := manifest.Items[i]
		if gotItem.ItemID != wantID || gotItem.Title != fmt.Sprintf("Film %03d", wantID) {
			t.Fatalf("manifest item[%d] = %+v, want id=%d", i, gotItem, wantID)
		}
		if _, ok := files[gotItem.Path]; !ok {
			t.Fatalf("missing tar entry %q", gotItem.Path)
		}
	}

	// 3. Default page size (250) streaming across >1 full page (300 items -> 2 pages).
	largeMem := NewMemoryRepository()
	largeSpy := &pageSpyRepo{MemoryRepository: largeMem}
	for i := int64(1); i <= 300; i++ {
		largeMem.SetItemLibrary(i, 99)
		if _, err := largeMem.Save(ctx, i, metacodec.CanonicalMetadata{
			Kind:  metacodec.KindMovie,
			Title: fmt.Sprintf("Large %03d", i),
		}, nil); err != nil {
			t.Fatalf("Save large %d: %v", i, err)
		}
	}
	largeSvc := NewService(largeSpy, blob.NewMemoryStore(), nil)
	var largeBuf bytes.Buffer
	if err := largeSvc.ExportLibraryArchive(ctx, 99, "goby", &largeBuf); err != nil {
		t.Fatalf("ExportLibraryArchive(300): %v", err)
	}
	if largeSpy.pageCalls != 2 || largeSpy.fullListCalls != 0 {
		t.Fatalf("expected 2 pages for 300 items (default page size 250), got pageCalls=%d fullListCalls=%d", largeSpy.pageCalls, largeSpy.fullListCalls)
	}
	largeFiles := readTarGz(t, largeBuf.Bytes())
	var largeManifest ArchiveManifest
	if err := json.Unmarshal(largeFiles["manifest.json"], &largeManifest); err != nil {
		t.Fatalf("unmarshal large manifest: %v", err)
	}
	if largeManifest.ItemCount != 300 || len(largeFiles) != 301 {
		t.Fatalf("unexpected large archive counts: manifest=%d files=%d", largeManifest.ItemCount, len(largeFiles))
	}
}
