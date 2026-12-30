package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestHTTPProviderSearchFetchAndSubtitles(t *testing.T) {
	const wantToken = "secret-provider-token-99"

	var (
		mu              sync.Mutex
		seenAuthHeaders []string
		seenPaths       []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuthHeaders = append(seenAuthHeaders, r.Header.Get("Authorization"))
		seenPaths = append(seenPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()

		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/search":
			var req ProviderSearchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []ProviderCandidate{
					{
						ExternalID:    "ext-42",
						Title:         "Dune: Part Two",
						OriginalTitle: "Dune: Part Two",
						Year:          2024,
						Overview:      "Paul Atreides unites with the Fremen.",
						PosterURL:     "https://img.example/dune2.jpg",
						Kind:          metacodec.KindMovie,
						Confidence:    0.98,
					},
				},
			})
		case "/v1/metadata":
			var req ProviderMetadataRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch req.ExternalID {
			case "ext-42":
				_ = json.NewEncoder(w).Encode(metacodec.CanonicalMetadata{
					Format:          metacodec.FormatTag,
					Version:         metacodec.FormatVersion,
					Kind:            metacodec.KindMovie,
					Title:           "Dune: Part Two",
					OriginalTitle:   "Dune: Part Two",
					Overview:        "Paul Atreides unites with the Fremen.",
					ReleaseYear:     2024,
					PremiereDate:    "2024-03-01",
					ParentalRating:  "PG-13",
					CommunityRating: 8.6,
					Genres:          []string{"Sci-Fi", "Adventure"},
					ExternalIDs:     map[string]string{"imdb": "tt15239678"},
				})
			case "bad-meta":
				_ = json.NewEncoder(w).Encode(metacodec.CanonicalMetadata{
					Format:  "invalid.format",
					Version: 99,
					Kind:    metacodec.KindMovie,
					Title:   "Broken",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "/v1/subtitles/search":
			var req ProviderSubtitleSearchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []ProviderSubtitleResult{
					{
						ID:              "sub-1",
						Language:        req.Language,
						Format:          "srt",
						DownloadURL:     "https://subs.example/sub-1.srt",
						Title:           "English SDH",
						HearingImpaired: true,
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	provider, err := NewHTTPProvider(HTTPProviderConfig{
		Name:    "Anidb-Proxy",
		BaseURL: srv.URL + "/",
		Token:   wantToken,
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPProvider: %v", err)
	}
	if provider.Name() != "anidb-proxy" {
		t.Fatalf("Name() = %q, want %q", provider.Name(), "anidb-proxy")
	}

	ctx := context.Background()

	// 1. Search
	cands, err := provider.Search(ctx, ProviderSearchRequest{
		Query: "Dune",
		Kind:  metacodec.KindMovie,
		Year:  2024,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(cands) != 1 || cands[0].ExternalID != "ext-42" || cands[0].Provider != "anidb-proxy" || cands[0].Confidence != 0.98 {
		t.Fatalf("unexpected candidates: %+v", cands)
	}

	// 2. Fetch valid CanonicalMetadata
	doc, err := provider.Fetch(ctx, ProviderMetadataRequest{
		ExternalID: "ext-42",
		Kind:       metacodec.KindMovie,
	})
	if err != nil {
		t.Fatalf("Fetch valid: %v", err)
	}
	if doc.Title != "Dune: Part Two" || doc.ReleaseYear != 2024 || doc.ExternalIDs["imdb"] != "tt15239678" {
		t.Fatalf("unexpected metadata: %+v", doc)
	}

	// 3. Fetch invalid CanonicalMetadata fails validation
	if _, err := provider.Fetch(ctx, ProviderMetadataRequest{ExternalID: "bad-meta"}); err == nil {
		t.Fatal("expected validation error for invalid canonical metadata")
	} else if !errors.Is(err, metacodec.ErrInvalidFormat) {
		t.Fatalf("expected ErrInvalidFormat, got %v", err)
	}

	// 4. Fetch 404 maps to ErrNotFound
	if _, err := provider.Fetch(ctx, ProviderMetadataRequest{ExternalID: "missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for 404, got %v", err)
	}

	// 5. SearchSubtitles
	subs, err := provider.SearchSubtitles(ctx, ProviderSubtitleSearchRequest{
		Title:    "Dune: Part Two",
		Year:     2024,
		Kind:     metacodec.KindMovie,
		Language: "en",
	})
	if err != nil {
		t.Fatalf("SearchSubtitles: %v", err)
	}
	if len(subs) != 1 || subs[0].Provider != "anidb-proxy" || subs[0].ID != "sub-1" || !subs[0].HearingImpaired {
		t.Fatalf("unexpected subtitles: %+v", subs)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, h := range seenAuthHeaders {
		if h != "Bearer "+wantToken {
			t.Fatalf("expected Bearer auth header on every request, got %q", h)
		}
	}
	wantPaths := []string{
		"POST /v1/search",
		"POST /v1/metadata",
		"POST /v1/metadata",
		"POST /v1/metadata",
		"POST /v1/subtitles/search",
	}
	if !slices.Equal(seenPaths, wantPaths) {
		t.Fatalf("seenPaths = %v, want %v", seenPaths, wantPaths)
	}
}

func TestHTTPProviderBodyCapAndSchemeValidation(t *testing.T) {
	// 1. Reject invalid schemes and malformed URLs
	badConfigs := []HTTPProviderConfig{
		{Name: "", BaseURL: "https://example.com"},
		{Name: "bad name", BaseURL: "https://example.com"},
		{Name: "p1", BaseURL: "file:///etc/passwd"},
		{Name: "p2", BaseURL: "ftp://example.com"},
		{Name: "p3", BaseURL: "javascript:alert(1)"},
		{Name: "p4", BaseURL: "http://"},
		{Name: "p5", BaseURL: "https://example.com\nX-Injected: 1"},
		{Name: "p6", BaseURL: "https://example.com", Token: "tok\r\nX-Bad: 1"},
	}
	for _, cfg := range badConfigs {
		if _, err := NewHTTPProvider(cfg); err == nil {
			t.Fatalf("expected error for invalid config %+v", cfg)
		}
	}

	// 2. Enforce 2 MiB JSON body cap
	oversizedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"title":"`))
		_, _ = w.Write([]byte(strings.Repeat("a", maxHTTPProviderJSONBytes+1024)))
		_, _ = w.Write([]byte(`"}]}`))
	}))
	defer oversizedSrv.Close()

	hp, err := NewHTTPProvider(HTTPProviderConfig{
		Name:    "huge",
		BaseURL: oversizedSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewHTTPProvider: %v", err)
	}
	if _, err := hp.Search(context.Background(), ProviderSearchRequest{Query: "test"}); !errors.Is(err, metacodec.ErrPayloadTooLarge) {
		t.Fatalf("expected ErrPayloadTooLarge for >2MiB body, got %v", err)
	}
}

func TestParseProviderSpecs(t *testing.T) {
	specs, err := ParseProviderSpecs("")
	if err != nil || len(specs) != 0 {
		t.Fatalf("empty spec: got (%v, %v)", specs, err)
	}

	specs, err = ParseProviderSpecs(" Douban = https://meta.local:8443/ , bangumi = http://127.0.0.1:9100 | tok-abc-123 ")
	if err != nil {
		t.Fatalf("ParseProviderSpecs valid: %v", err)
	}
	if len(specs) != 2 {
		t.Fatalf("expected 2 specs, got %d", len(specs))
	}
	if specs[0].Name != "douban" || specs[0].BaseURL != "https://meta.local:8443" || specs[0].Token != "" {
		t.Fatalf("unexpected specs[0]: %+v", specs[0])
	}
	if specs[1].Name != "bangumi" || specs[1].BaseURL != "http://127.0.0.1:9100" || specs[1].Token != "tok-abc-123" {
		t.Fatalf("unexpected specs[1]: %+v", specs[1])
	}

	badRaw := []string{
		"no-equals-sign",
		"=https://example.com",
		"p1=file:///tmp/x",
		"p1=https://example.com|",
		"p1=https://a.example,p1=https://b.example",
		"p1=https://a.example,,p2=https://b.example",
	}
	for _, raw := range badRaw {
		if _, err := ParseProviderSpecs(raw); err == nil {
			t.Fatalf("expected error for invalid provider specs %q", raw)
		}
	}
}

func TestTMDBProviderAdapterSearchFetchAndAutoRegister(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":             603,
						"title":          "The Matrix",
						"original_title": "The Matrix",
						"overview":       "A hacker discovers reality is a simulation.",
						"poster_path":    "/matrix.jpg",
						"release_date":   "1999-03-31",
					},
				},
			})
		case "/3/search/multi":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":         999,
						"media_type": "person",
						"name":       "Keanu Reeves",
					},
					{
						"id":             1396,
						"media_type":     "tv",
						"name":           "Breaking Bad",
						"original_name":  "Breaking Bad",
						"overview":       "Chemistry teacher turns to crime.",
						"poster_path":    "/bb.jpg",
						"first_air_date": "2008-01-20",
					},
				},
			})
		case "/3/movie/603":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             603,
				"title":          "The Matrix",
				"original_title": "The Matrix",
				"overview":       "A hacker discovers reality is a simulation.",
				"release_date":   "1999-03-31",
				"vote_average":   8.7,
				"imdb_id":        "tt0133093",
				"genres":         []map[string]any{{"id": 1, "name": "Sci-Fi"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmdb, err := NewTMDBScraper(TMDBConfig{
		APIKey:          "tmdb-test-key",
		BaseURL:         srv.URL + "/3",
		ImageBaseURL:    "https://image.tmdb.org/t/p/original",
		DisableArtwork:  true,
		RateLimitPerSec: -1,
		MaxRetries:      -1,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 10, 1, "movie", "Wrong Local Title")
	repo := NewPGRepository(pool)
	svc := NewService(repo, nil, WithProvider(tmdb))

	// Directly registered *TMDBScraper implements ArtworkMetadataProvider.
	if got := svc.ProviderNames(); !slices.Equal(got, []string{"tmdb"}) {
		t.Fatalf("ProviderNames() = %v, want [tmdb]", got)
	}

	ctx := context.Background()
	movieCands, err := svc.SearchProviders(ctx, "tmdb", ProviderSearchRequest{
		Query: "The Matrix",
		Kind:  metacodec.KindMovie,
		Year:  1999,
	})
	if err != nil {
		t.Fatalf("SearchProviders movie: %v", err)
	}
	if len(movieCands) != 1 || movieCands[0].ExternalID != "603" || movieCands[0].Confidence != 1.0 || movieCands[0].PosterURL != "https://image.tmdb.org/t/p/original/matrix.jpg" {
		t.Fatalf("unexpected movie candidates: %+v", movieCands)
	}

	multiCands, err := svc.SearchProviders(ctx, "", ProviderSearchRequest{Query: "Breaking Bad"})
	if err != nil {
		t.Fatalf("SearchProviders multi: %v", err)
	}
	if len(multiCands) != 1 || multiCands[0].ExternalID != "1396" || multiCands[0].Kind != metacodec.KindSeries {
		t.Fatalf("unexpected multi candidates (person should be filtered): %+v", multiCands)
	}

	if _, err := repo.Save(ctx, 10, metacodec.CanonicalMetadata{
		Format:  metacodec.FormatTag,
		Version: metacodec.FormatVersion,
		Kind:    metacodec.KindMovie,
		Title:   "Wrong Local Title",
	}, []string{"title"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}

	// Re-identify respecting lock on "title"
	doc, locks, err := svc.ReidentifyItem(ctx, 10, "tmdb", "603", false)
	if err != nil {
		t.Fatalf("ReidentifyItem locked: %v", err)
	}
	if doc.Title != "Wrong Local Title" {
		t.Fatalf("locked title was overwritten: %q", doc.Title)
	}
	if doc.ReleaseYear != 1999 || doc.ExternalIDs["tmdb"] != "603" || doc.ExternalIDs["imdb"] != "tt0133093" {
		t.Fatalf("unlocked fields not merged: %+v", doc)
	}
	if !slices.Equal(locks, []string{"title"}) {
		t.Fatalf("locks = %v, want [title]", locks)
	}

	// Re-identify with unlockAll=true overwrites locked fields and clears locks
	doc2, locks2, err := svc.ReidentifyItem(ctx, 10, "tmdb", "603", true)
	if err != nil {
		t.Fatalf("ReidentifyItem unlockAll: %v", err)
	}
	if doc2.Title != "The Matrix" {
		t.Fatalf("unlockAll did not overwrite title: %q", doc2.Title)
	}
	if len(locks2) != 0 {
		t.Fatalf("expected empty locks after unlockAll, got %v", locks2)
	}
}

func TestServiceReidentifyFanOutAndUnlockAll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []ProviderCandidate{
					{ExternalID: "bg-77", Title: "Spirited Away", Year: 2001, Kind: metacodec.KindMovie, Confidence: 0.92},
				},
			})
		case "/v1/metadata":
			_ = json.NewEncoder(w).Encode(metacodec.CanonicalMetadata{
				Format:      metacodec.FormatTag,
				Version:     metacodec.FormatVersion,
				Kind:        metacodec.KindMovie,
				Title:       "Spirited Away",
				Overview:    "Chihiro enters the spirit world.",
				ReleaseYear: 2001,
			})
		}
	}))
	defer srv.Close()

	hp, err := NewHTTPProvider(HTTPProviderConfig{Name: "bangumi", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewHTTPProvider: %v", err)
	}

	var (
		mu      sync.Mutex
		reasons []string
	)
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 55, 1, "movie", "Manual Title")
	repo := NewPGRepository(pool)
	svc := NewService(repo, nil, WithProvider(hp), WithCatalogDeltaHook(func(_ context.Context, d CatalogDeltaEvent) {
		mu.Lock()
		reasons = append(reasons, d.Reason)
		mu.Unlock()
	}))

	ctx := context.Background()
	if _, err := repo.Save(ctx, 55, metacodec.CanonicalMetadata{
		Format:   metacodec.FormatTag,
		Version:  metacodec.FormatVersion,
		Kind:     metacodec.KindMovie,
		Title:    "Manual Title",
		Overview: "Manual Overview",
	}, []string{"title", "overview"}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if _, err := svc.SearchProviders(ctx, "unknown-prov", ProviderSearchRequest{Query: "test"}); !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("expected ErrUnknownProvider, got %v", err)
	}
	if _, _, err := svc.ReidentifyItem(ctx, 999, "bangumi", "bg-77", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing item, got %v", err)
	}

	// UnlockAllFields clears all locks
	unlocked, err := svc.UnlockAllFields(ctx, 55)
	if err != nil {
		t.Fatalf("UnlockAllFields: %v", err)
	}
	if len(unlocked.LockedFields) != 0 {
		t.Fatalf("expected 0 locked fields, got %v", unlocked.LockedFields)
	}

	// Re-identify now updates previously locked fields and records provider external_id
	doc, locks, err := svc.ReidentifyItem(ctx, 55, "bangumi", "bg-77", false)
	if err != nil {
		t.Fatalf("ReidentifyItem: %v", err)
	}
	if doc.Title != "Spirited Away" || doc.ExternalIDs["bangumi"] != "bg-77" || len(locks) != 0 {
		t.Fatalf("unexpected reidentified doc=%+v locks=%v", doc, locks)
	}

	mu.Lock()
	gotReasons := slices.Clone(reasons)
	mu.Unlock()
	if !slices.Contains(gotReasons, "unlock") || !slices.Contains(gotReasons, "reidentify") {
		t.Fatalf("expected unlock and reidentify catalog delta events, got %v", gotReasons)
	}
}

func TestHTTPProviderSecurityBoundaries(t *testing.T) {
	// 1. HTTP redirects must be blocked (no silent SSRF redirect following).
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirectSrv.Close()

	hpRedirect, err := NewHTTPProvider(HTTPProviderConfig{Name: "redir", BaseURL: redirectSrv.URL})
	if err != nil {
		t.Fatalf("NewHTTPProvider(redir): %v", err)
	}
	if _, err := hpRedirect.Search(context.Background(), ProviderSearchRequest{Query: "test"}); err == nil {
		t.Fatal("expected HTTP 302 redirect from external provider to be rejected")
	}

	// 2. Dangerous URL schemes in PosterURL/DownloadURL must be stripped, and
	// ReidentifyItem must never allow external providers to overwrite CanonicalKey
	// or inject internal Artwork blob keys.
	untrustedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []ProviderCandidate{
					{ExternalID: "1", Title: "BadURL", PosterURL: "javascript:alert(1)"},
					{ExternalID: "2", Title: "GoodURL", PosterURL: "https://img.example.test/p.jpg"},
				},
			})
		case "/v1/subtitles/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []ProviderSubtitleResult{
					{ID: "s1", DownloadURL: "file:///etc/passwd"},
					{ID: "s2", DownloadURL: "https://sub.example.test/s2.srt"},
				},
			})
		case "/v1/metadata":
			_ = json.NewEncoder(w).Encode(metacodec.CanonicalMetadata{
				Format:       metacodec.FormatTag,
				Version:      metacodec.FormatVersion,
				Kind:         metacodec.KindMovie,
				CanonicalKey: "hijacked-key",
				Title:        "Safe Title",
				Artwork:      map[string]string{"poster": "injected-blob-key"},
			})
		}
	}))
	defer untrustedSrv.Close()

	hp, err := NewHTTPProvider(HTTPProviderConfig{Name: "ext", BaseURL: untrustedSrv.URL})
	if err != nil {
		t.Fatalf("NewHTTPProvider(ext): %v", err)
	}
	ctx := context.Background()

	cands, err := hp.Search(ctx, ProviderSearchRequest{Query: "x"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if cands[0].PosterURL != "" || cands[1].PosterURL != "https://img.example.test/p.jpg" {
		t.Fatalf("unexpected sanitized PosterURLs: %+v", cands)
	}

	subs, err := hp.SearchSubtitles(ctx, ProviderSubtitleSearchRequest{Title: "x"})
	if err != nil {
		t.Fatalf("SearchSubtitles: %v", err)
	}
	if subs[0].DownloadURL != "" || subs[1].DownloadURL != "https://sub.example.test/s2.srt" {
		t.Fatalf("unexpected sanitized DownloadURLs: %+v", subs)
	}

	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 88, 1, "movie", "Original")
	repo := NewPGRepository(pool)
	svc := NewService(repo, nil, WithProvider(hp))
	if _, err := repo.Save(ctx, 88, metacodec.CanonicalMetadata{
		Format:       metacodec.FormatTag,
		Version:      metacodec.FormatVersion,
		Kind:         metacodec.KindMovie,
		CanonicalKey: "original-key",
		Title:        "Original",
		Artwork:      map[string]string{"poster": "trusted-blob-key"},
	}, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}

	got, _, err := svc.ReidentifyItem(ctx, 88, "ext", "2", false)
	if err != nil {
		t.Fatalf("ReidentifyItem: %v", err)
	}
	if got.CanonicalKey != "original-key" {
		t.Fatalf("external provider overwrote CanonicalKey: got %q, want %q", got.CanonicalKey, "original-key")
	}
	if got.Artwork["poster"] != "trusted-blob-key" {
		t.Fatalf("external provider overwrote internal Artwork blob key: got %+v", got.Artwork)
	}
}

func TestReidentifyItemPreservesTMDBArtworkAndRespectsArtworkLock(t *testing.T) {
	validPNG := append(append([]byte(nil), pngMagic...), []byte("fake-png-payload")...)
	validJPEG := append(append([]byte(nil), jpegMagic...), []byte("fake-jpeg-payload")...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/603":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             603,
				"title":          "The Matrix",
				"original_title": "The Matrix",
				"overview":       "A hacker discovers reality is a simulation.",
				"release_date":   "1999-03-31",
				"poster_path":    "/matrix-poster.png",
				"backdrop_path":  "/matrix-backdrop.jpg",
			})
		case "/img/matrix-poster.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(validPNG)
		case "/img/matrix-backdrop.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(validJPEG)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmdb, err := NewTMDBScraper(TMDBConfig{
		APIKey:          "tmdb-test-key",
		BaseURL:         srv.URL + "/3",
		ImageBaseURL:    srv.URL + "/img",
		RateLimitPerSec: -1,
		MaxRetries:      -1,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 101, 1, "movie", "Wrong Title")
	pgtest.SeedItem(t, pool, 102, 1, "movie", "Old Title")
	repo := NewPGRepository(pool)
	blobStore := blob.NewMemoryStore()
	svc := NewService(repo, blobStore, WithProvider(tmdb))
	ctx := context.Background()

	// 1. Unlocked item: ReidentifyItem downloads, validates, stores, and wires poster & backdrop blob keys.
	if _, err := repo.Save(ctx, 101, metacodec.CanonicalMetadata{
		Format:  metacodec.FormatTag,
		Version: metacodec.FormatVersion,
		Kind:    metacodec.KindMovie,
		Title:   "Wrong Title",
		Artwork: map[string]string{"poster": "old-poster-key"},
	}, nil); err != nil {
		t.Fatalf("seed unlocked item: %v", err)
	}

	doc, locks, err := svc.ReidentifyItem(ctx, 101, "tmdb", "603", false)
	if err != nil {
		t.Fatalf("ReidentifyItem(unlocked): %v", err)
	}
	if len(locks) != 0 {
		t.Fatalf("unexpected locks: %v", locks)
	}
	posterKey := doc.Artwork["poster"]
	backdropKey := doc.Artwork["backdrop"]
	if posterKey == "" || posterKey == "old-poster-key" {
		t.Fatalf("expected updated poster blob key, got %q", posterKey)
	}
	if backdropKey == "" {
		t.Fatalf("expected backdrop blob key, got empty")
	}

	readBlob := func(key string) []byte {
		t.Helper()
		rc, _, err := blobStore.Get(ctx, key)
		if err != nil {
			t.Fatalf("blobStore.Get(%q): %v", key, err)
		}
		defer func() { _ = rc.Close() }()
		raw, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read blob %q: %v", key, err)
		}
		return raw
	}
	if !bytes.Equal(readBlob(posterKey), validPNG) {
		t.Fatalf("persisted poster blob bytes mismatch")
	}
	if !bytes.Equal(readBlob(backdropKey), validJPEG) {
		t.Fatalf("persisted backdrop blob bytes mismatch")
	}

	// 2. Locked "artwork": ReidentifyItem updates metadata fields but leaves existing artwork untouched.
	if _, err := repo.Save(ctx, 102, metacodec.CanonicalMetadata{
		Format:  metacodec.FormatTag,
		Version: metacodec.FormatVersion,
		Kind:    metacodec.KindMovie,
		Title:   "Old Title",
		Artwork: map[string]string{"poster": "custom-locked-poster"},
	}, []string{"artwork"}); err != nil {
		t.Fatalf("seed locked-artwork item: %v", err)
	}

	lockedDoc, lockedFields, err := svc.ReidentifyItem(ctx, 102, "tmdb", "603", false)
	if err != nil {
		t.Fatalf("ReidentifyItem(artwork locked): %v", err)
	}
	if lockedDoc.Title != "The Matrix" {
		t.Fatalf("unlocked title was not updated: got %q", lockedDoc.Title)
	}
	if lockedDoc.Artwork["poster"] != "custom-locked-poster" || lockedDoc.Artwork["backdrop"] != "" {
		t.Fatalf("locked artwork was modified: got %+v", lockedDoc.Artwork)
	}
	if !slices.Equal(lockedFields, []string{"artwork"}) {
		t.Fatalf("expected artwork lock preserved, got %v", lockedFields)
	}

	// 3. unlockAll=true clears artwork lock and persists new TMDB artwork into BlobStore.
	unlockedDoc, unlockedLocks, err := svc.ReidentifyItem(ctx, 102, "tmdb", "603", true)
	if err != nil {
		t.Fatalf("ReidentifyItem(unlockAll): %v", err)
	}
	if len(unlockedLocks) != 0 {
		t.Fatalf("expected locks cleared on unlockAll, got %v", unlockedLocks)
	}
	if unlockedDoc.Artwork["poster"] != posterKey || unlockedDoc.Artwork["backdrop"] != backdropKey {
		t.Fatalf("expected unlockAll to store TMDB artwork keys (%q, %q), got %+v", posterKey, backdropKey, unlockedDoc.Artwork)
	}
}

type rewriteHostRoundTripper struct {
	targetHost string
	base       http.RoundTripper
}

func (rt rewriteHostRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cp := req.Clone(req.Context())
	cp.URL.Scheme = "http"
	cp.URL.Host = rt.targetHost
	return rt.base.RoundTrip(cp)
}

func TestReidentifyItemHTTPProviderArtworkSafetyAndPersistence(t *testing.T) {
	validPNG := append(append([]byte(nil), pngMagic...), []byte("http-provider-poster")...)

	var srvURL string
	const publicArtBase = "https://artwork.example"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/metadata":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"format":       metacodec.FormatTag,
				"version":      metacodec.FormatVersion,
				"kind":         metacodec.KindMovie,
				"title":        "Spirited Away",
				"release_year": 2001,
				"artwork": map[string]string{
					"poster":   publicArtBase + "/assets/poster.png",
					"backdrop": publicArtBase + "/assets/redirect.png",
					"logo":     publicArtBase + "/assets/not-an-image.html",
					"loopback": srvURL + "/assets/poster.png",
					"banner":   "file:///etc/passwd",
					"thumb":    "injected-internal-blob-key",
				},
			})
		case "/assets/poster.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(validPNG)
		case "/assets/redirect.png":
			http.Redirect(w, r, publicArtBase+"/assets/poster.png", http.StatusFound)
		case "/assets/not-an-image.html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>not an image</html>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	parsedSrv, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse srv URL: %v", err)
	}
	hp, err := NewHTTPProvider(HTTPProviderConfig{
		Name:    "extart",
		BaseURL: srv.URL,
		HTTPClient: &http.Client{
			Transport: rewriteHostRoundTripper{
				targetHost: parsedSrv.Host,
				base:       srv.Client().Transport,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewHTTPProvider: %v", err)
	}

	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 201, 1, "movie", "Old")
	repo := NewPGRepository(pool)
	blobStore := blob.NewMemoryStore()
	svc := NewService(repo, blobStore, WithProvider(hp))
	ctx := context.Background()

	if _, err := repo.Save(ctx, 201, metacodec.CanonicalMetadata{
		Format:  metacodec.FormatTag,
		Version: metacodec.FormatVersion,
		Kind:    metacodec.KindMovie,
		Title:   "Old",
	}, nil); err != nil {
		t.Fatalf("seed item: %v", err)
	}

	doc, _, err := svc.ReidentifyItem(ctx, 201, "extart", "ext-1", false)
	if err != nil {
		t.Fatalf("ReidentifyItem: %v", err)
	}
	if len(doc.Artwork) != 1 || doc.Artwork["poster"] == "" {
		t.Fatalf("expected only valid external poster artwork to be persisted, got %+v", doc.Artwork)
	}
	rc, _, err := blobStore.Get(ctx, doc.Artwork["poster"])
	if err != nil {
		t.Fatalf("blobStore.Get(poster): %v", err)
	}
	defer func() { _ = rc.Close() }()
	gotBytes, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read poster blob: %v", err)
	}
	if !bytes.Equal(gotBytes, validPNG) {
		t.Fatalf("persisted HTTPProvider poster bytes mismatch")
	}
}

func TestMetadataProviderAndTMDBSSRFGuards(t *testing.T) {
	// 1. ParseProviderSpecs and NewHTTPProvider reject cloud IMDS and private IPs.
	for _, badURL := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://[::ffff:169.254.169.254]/latest/meta-data",
		"http://10.0.0.5:8080",
		"http://192.168.1.20:8080",
		"http://0.0.0.0:8080",
	} {
		if _, err := ParseProviderSpecs("evil=" + badURL); err == nil {
			t.Errorf("ParseProviderSpecs(%q) succeeded, want SSRF error", badURL)
		}
		if _, err := NewHTTPProvider(HTTPProviderConfig{Name: "evil", BaseURL: badURL}); err == nil {
			t.Errorf("NewHTTPProvider(%q) succeeded, want SSRF error", badURL)
		}
	}

	// 2. NewTMDBScraper rejects IMDS and private IPs for BaseURL and ImageBaseURL.
	for _, badURL := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://10.1.2.3:8080",
	} {
		if _, err := NewTMDBScraper(TMDBConfig{APIKey: "test-key", BaseURL: badURL}); err == nil {
			t.Errorf("NewTMDBScraper(BaseURL=%q) succeeded, want SSRF error", badURL)
		}
		if _, err := NewTMDBScraper(TMDBConfig{APIKey: "test-key", ImageBaseURL: badURL}); err == nil {
			t.Errorf("NewTMDBScraper(ImageBaseURL=%q) succeeded, want SSRF error", badURL)
		}
	}

	// 3. HTTPProvider.FetchWithArtwork refuses loopback, IMDS, and private artwork
	// URLs even when the provider BaseURL itself is a local loopback server.
	validPNG := append(append([]byte(nil), pngMagic...), []byte("loopback-secret")...)
	var loopbackArtHits atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/metadata":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"format":       metacodec.FormatTag,
				"version":      metacodec.FormatVersion,
				"kind":         metacodec.KindMovie,
				"title":        "SSRF Guard Test",
				"release_year": 2025,
				"artwork_urls": map[string]string{
					"loopback":      srvURL + "/ok.png",
					"localhost":     "http://localhost/ok.png",
					"loopback_v6":   "http://[::1]/ok.png",
					"imds":          "http://169.254.169.254/latest/meta-data/iam/security-credentials/",
					"imds_v6":       "http://[::ffff:169.254.169.254]/latest/meta-data/",
					"lan_priv":      "http://10.0.0.1/internal.png",
					"cgnat":         "http://100.64.0.1/internal.png",
				},
			})
		case "/v1/search":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []ProviderCandidate{
					{ExternalID: "1", Title: "Loopback Poster", PosterURL: srvURL + "/ok.png"},
				},
			})
		case "/ok.png":
			loopbackArtHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(validPNG)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	hp, err := NewHTTPProvider(HTTPProviderConfig{Name: "ssrf", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewHTTPProvider: %v", err)
	}
	_, art, err := hp.FetchWithArtwork(context.Background(), ProviderMetadataRequest{ExternalID: "1"})
	if err != nil {
		t.Fatalf("FetchWithArtwork: %v", err)
	}
	if len(art) != 0 {
		t.Fatalf("expected all loopback/IMDS/private artwork URLs to be rejected, got keys=%v", art)
	}
	if hits := loopbackArtHits.Load(); hits != 0 {
		t.Fatalf("loopback artwork endpoint was dialed %d times, want 0", hits)
	}
	cands, err := hp.Search(context.Background(), ProviderSearchRequest{Query: "test"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(cands) != 1 || cands[0].PosterURL != "" {
		t.Fatalf("expected loopback PosterURL stripped, got %+v", cands)
	}
}

func TestHTTPProviderAuthTripsBreakerAndRemoteArtworkDedup(t *testing.T) {
	ctx := context.Background()

	// 1. HTTP 401/403 returns ErrProviderAuth and trips circuit breaker.
	var authHits atomic.Int32
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := authHits.Add(1)
		if n%2 == 1 {
			w.WriteHeader(http.StatusUnauthorized)
		} else {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer authSrv.Close()

	hpAuth, err := NewHTTPProvider(HTTPProviderConfig{
		Name:                    "authprov",
		BaseURL:                 authSrv.URL,
		MaxRetries:              -1,
		BreakerFailureThreshold: 3,
		BreakerCooldown:         time.Minute,
	})
	if err != nil {
		t.Fatalf("NewHTTPProvider(auth): %v", err)
	}
	for i := range 3 {
		if _, err := hpAuth.Fetch(ctx, ProviderMetadataRequest{ExternalID: "1"}); !errors.Is(err, ErrProviderAuth) {
			t.Fatalf("call %d err = %v, want ErrProviderAuth", i+1, err)
		}
	}
	if _, err := hpAuth.Fetch(ctx, ProviderMetadataRequest{ExternalID: "1"}); !errors.Is(err, ErrProviderCircuitOpen) {
		t.Fatalf("4th call err = %v, want ErrProviderCircuitOpen", err)
	}
	if authHits.Load() != 3 {
		t.Fatalf("authHits = %d, want 3", authHits.Load())
	}

	// 2. HTTPProvider honors ResolveCachedArtwork and ReportDownloadedArtwork callbacks.
	validPNG := append(append([]byte(nil), pngMagic...), []byte("http-dedup-poster")...)
	const publicBase = "https://art-dedup.example"
	var artHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/metadata":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"format":       metacodec.FormatTag,
				"version":      metacodec.FormatVersion,
				"kind":         metacodec.KindMovie,
				"title":        "Dedup Movie",
				"artwork_urls": map[string]string{"poster": publicBase + "/p.png"},
			})
		case "/p.png":
			artHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(validPNG)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	parsedSrv, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse srv URL: %v", err)
	}
	hpArt, err := NewHTTPProvider(HTTPProviderConfig{
		Name:    "artprov",
		BaseURL: srv.URL,
		HTTPClient: &http.Client{
			Transport: rewriteHostRoundTripper{targetHost: parsedSrv.Host, base: srv.Client().Transport},
		},
	})
	if err != nil {
		t.Fatalf("NewHTTPProvider(art): %v", err)
	}
	repo := &memMetadataRepo{
		items: map[int64]StoredMetadata{
			1: {ItemID: 1, LibraryID: 1, Canonical: metacodec.CanonicalMetadata{Version: metacodec.FormatVersion, Kind: "movie", Title: "A"}},
			2: {ItemID: 2, LibraryID: 1, Canonical: metacodec.CanonicalMetadata{Version: metacodec.FormatVersion, Kind: "movie", Title: "B"}},
		},
	}
	blobs := &countingBlobStore{inner: blob.NewMemoryStore()}
	svc := NewService(repo, blobs, WithProvider(hpArt))

	doc1, _, err := svc.ReidentifyItem(ctx, 1, "artprov", "ext-1", false)
	if err != nil {
		t.Fatalf("ReidentifyItem(1): %v", err)
	}
	doc2, _, err := svc.ReidentifyItem(ctx, 2, "artprov", "ext-1", false)
	if err != nil {
		t.Fatalf("ReidentifyItem(2): %v", err)
	}
	wantKey := sha256Hex(validPNG)
	if doc1.Artwork["poster"] != wantKey || doc2.Artwork["poster"] != wantKey {
		t.Fatalf("artwork keys mismatch: doc1=%+v doc2=%+v want=%q", doc1.Artwork, doc2.Artwork, wantKey)
	}
	if artHits.Load() != 1 || blobs.putCalls.Load() != 1 {
		t.Fatalf("expected 1 artwork download and 1 blob put, got artHits=%d blobPuts=%d",
			artHits.Load(), blobs.putCalls.Load())
	}
}

