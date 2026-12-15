package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestTMDBScraperMovieSearchDetailsAndServiceIntegration(t *testing.T) {
	ctx := context.Background()
	posterBytes := sampleJPEG()
	backdropBytes := sampleWebP()

	var (
		searchCalls int32
		detailCalls int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/search/movie":
			atomic.AddInt32(&searchCalls, 1)
			if got := r.URL.Query().Get("query"); got != "Inception" {
				t.Errorf("search query = %q, want Inception", got)
			}
			if got := r.URL.Query().Get("year"); got != "2010" {
				t.Errorf("search year = %q, want 2010", got)
			}
			if got := r.URL.Query().Get("api_key"); got != "v3-test-key" {
				t.Errorf("api_key = %q, want v3-test-key", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":             99999,
						"title":          "Inception: The Cobol Job",
						"original_title": "Inception: The Cobol Job",
						"release_date":   "2010-12-07",
					},
					{
						"id":             27205,
						"title":          "盗梦空间",
						"original_title": "Inception",
						"release_date":   "2010-07-16",
					},
				},
			})

		case "/3/movie/27205":
			atomic.AddInt32(&detailCalls, 1)
			if got := r.URL.Query().Get("append_to_response"); got != "credits,external_ids,release_dates" {
				t.Errorf("append_to_response = %q, want credits,external_ids,release_dates", got)
			}
			if got := r.URL.Query().Get("language"); got != "zh-CN" {
				t.Errorf("language = %q, want zh-CN", got)
			}

			cast := make([]map[string]any, 0, 15)
			for i := 14; i >= 0; i-- {
				cast = append(cast, map[string]any{
					"name":      fmt.Sprintf("Actor %02d", i),
					"character": fmt.Sprintf("Role %02d", i),
					"order":     i,
				})
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             27205,
				"title":          "盗梦空间",
				"original_title": "Inception",
				"overview":       "一位技艺高超的窃贼潜入他人梦境盗取机密。",
				"tagline":        "你的大脑就是犯罪现场。",
				"release_date":   "2010-07-16",
				"vote_average":   8.4,
				"imdb_id":        "tt1375666",
				"poster_path":    "/inception-poster.jpg",
				"backdrop_path":  "/inception-backdrop.webp",
				"genres": []map[string]any{
					{"id": 28, "name": "动作"},
					{"id": 878, "name": "科幻"},
				},
				"production_companies": []map[string]any{
					{"id": 923, "name": "Legendary Pictures"},
					{"id": 9996, "name": "Syncopy"},
				},
				"credits": map[string]any{
					"cast": cast,
					"crew": []map[string]any{
						{"name": "Christopher Nolan", "department": "Directing", "job": "Director"},
						{"name": "Christopher Nolan", "department": "Writing", "job": "Writer"},
						{"name": "Hans Zimmer", "department": "Sound", "job": "Original Music Composer"},
					},
				},
				"external_ids": map[string]any{
					"imdb_id": "tt1375666",
				},
				"release_dates": map[string]any{
					"results": []map[string]any{
						{
							"iso_3166_1": "US",
							"release_dates": []map[string]any{
								{"certification": "PG-13", "type": 3},
							},
						},
					},
				},
			})

		case "/images/inception-poster.jpg":
			if r.Header.Get("Authorization") != "" || r.URL.Query().Get("api_key") != "" {
				t.Errorf("image request must not carry TMDB credentials")
			}
			_, _ = w.Write(posterBytes)

		case "/images/inception-backdrop.webp":
			_, _ = w.Write(backdropBytes)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	scraper, err := NewTMDBScraper(TMDBConfig{
		APIKey:       "v3-test-key",
		BaseURL:      srv.URL + "/3",
		ImageBaseURL: srv.URL + "/images",
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}
	if scraper.Name() != "tmdb" {
		t.Fatalf("Name() = %q, want tmdb", scraper.Name())
	}

	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 401, 9, "movie", "Inception")
	repo := NewPGRepository(pool)
	blobs := blob.NewMemoryStore()

	var (
		mu     sync.Mutex
		events []CatalogDeltaEvent
	)
	svc := NewService(repo, blobs, WithProvider(scraper), WithCatalogDeltaHook(func(_ context.Context, delta CatalogDeltaEvent) {
		mu.Lock()
		events = append(events, delta)
		mu.Unlock()
	}))

	// Pre-seed a locked title so RunScraper must preserve it while enriching everything else.
	if _, err := svc.UpdateManual(ctx, 401, metacodec.CanonicalMetadata{
		Kind:        metacodec.KindMovie,
		Title:       "Inception",
		ReleaseYear: 2010,
	}, []string{"title"}); err != nil {
		t.Fatalf("seed UpdateManual: %v", err)
	}

	stored, err := svc.RunScraper(ctx, 401, "tmdb", ScrapeRequest{})
	if err != nil {
		t.Fatalf("RunScraper(tmdb): %v", err)
	}

	if atomic.LoadInt32(&searchCalls) != 1 || atomic.LoadInt32(&detailCalls) != 1 {
		t.Fatalf("unexpected call counts: search=%d detail=%d", searchCalls, detailCalls)
	}

	doc := stored.Canonical
	if doc.Format != metacodec.FormatTag || doc.Version != metacodec.FormatVersion {
		t.Fatalf("unexpected canonical format/version: %q / %d", doc.Format, doc.Version)
	}
	if doc.Title != "Inception" {
		t.Fatalf("locked title overwritten: got %q, want Inception", doc.Title)
	}
	if doc.OriginalTitle != "Inception" || doc.ReleaseYear != 2010 || doc.PremiereDate != "2010-07-16" {
		t.Fatalf("unexpected title/date fields: %+v", doc)
	}
	if doc.Overview != "一位技艺高超的窃贼潜入他人梦境盗取机密。" || doc.Tagline != "你的大脑就是犯罪现场。" {
		t.Fatalf("unexpected overview/tagline: %+v", doc)
	}
	if doc.CommunityRating != 8.4 || doc.Ratings["tmdb"] != 8.4 {
		t.Fatalf("unexpected rating: community=%v ratings=%v", doc.CommunityRating, doc.Ratings)
	}
	if !slices.Equal(doc.Genres, []string{"动作", "科幻"}) {
		t.Fatalf("genres = %v, want [动作 科幻]", doc.Genres)
	}
	if !slices.Equal(doc.Studios, []string{"Legendary Pictures", "Syncopy"}) {
		t.Fatalf("studios = %v, want [Legendary Pictures Syncopy]", doc.Studios)
	}
	if doc.ExternalIDs["tmdb"] != "27205" || doc.ExternalIDs["imdb"] != "tt1375666" {
		t.Fatalf("external_ids = %v", doc.ExternalIDs)
	}
	if doc.ParentalRating != "PG-13" {
		t.Fatalf("parental_rating = %q, want PG-13", doc.ParentalRating)
	}

	var directors, writers []string
	var actors []metacodec.EntityRef
	for _, e := range doc.Entities {
		switch e.Role {
		case "director":
			directors = append(directors, e.Name)
		case "writer":
			writers = append(writers, e.Name)
		case "actor":
			actors = append(actors, e)
		}
	}
	if !slices.Equal(directors, []string{"Christopher Nolan"}) {
		t.Fatalf("directors = %v, want [Christopher Nolan]", directors)
	}
	if !slices.Equal(writers, []string{"Christopher Nolan"}) {
		t.Fatalf("writers = %v, want [Christopher Nolan]", writers)
	}
	if len(actors) != maxTMDBCastCount {
		t.Fatalf("actor count = %d, want %d", len(actors), maxTMDBCastCount)
	}
	if actors[0].Name != "Actor 00" || actors[0].Character != "Role 00" || actors[0].SortOrder != 0 {
		t.Fatalf("first actor = %+v, want Actor 00 / Role 00 / order 0", actors[0])
	}
	if actors[11].Name != "Actor 11" || actors[11].SortOrder != 11 {
		t.Fatalf("12th actor = %+v, want Actor 11 / order 11", actors[11])
	}

	// Verify CAS artwork storage in blob.Store.
	wantPosterKey := sha256Hex(posterBytes)
	wantBackdropKey := sha256Hex(backdropBytes)
	if doc.Artwork["poster"] != wantPosterKey {
		t.Fatalf("poster blob key = %q, want %q", doc.Artwork["poster"], wantPosterKey)
	}
	if doc.Artwork["backdrop"] != wantBackdropKey {
		t.Fatalf("backdrop blob key = %q, want %q", doc.Artwork["backdrop"], wantBackdropKey)
	}
	for slot, want := range map[string]struct {
		key  string
		data []byte
	}{
		"poster":   {key: wantPosterKey, data: posterBytes},
		"backdrop": {key: wantBackdropKey, data: backdropBytes},
	} {
		rc, size, err := blobs.Get(ctx, want.key)
		if err != nil {
			t.Fatalf("blobs.Get(%s): %v", slot, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || size != int64(len(want.data)) || !bytes.Equal(got, want.data) {
			t.Fatalf("blob %s mismatch: size=%d err=%v", slot, size, err)
		}
	}

	// Verify bus.TopicCatalogWakeup received both manual_update (seed) and scrape events.
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("expected 2 catalog delta events, got %+v", events)
	}
	last := events[len(events)-1]
	if last.ItemID != 401 || last.LibraryID != 9 || last.Reason != "scrape" {
		t.Fatalf("unexpected scrape delta event: %+v", last)
	}
}

func TestTMDBScraperSeriesSeasonEpisodeAndStillArtwork(t *testing.T) {
	ctx := context.Background()
	posterBytes := samplePNG()
	stillBytes := sampleJPEG()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/1396":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             1396,
				"name":           "绝命毒师",
				"original_name":  "Breaking Bad",
				"overview":       "一位高中化学教师走上制毒之路。",
				"tagline":        "All Hail the King.",
				"first_air_date": "2008-01-20",
				"vote_average":   8.9,
				"poster_path":    "/bb-poster.png",
				"backdrop_path":  "/bb-broken-backdrop.jpg",
				"genres": []map[string]any{
					{"id": 18, "name": "剧情"},
					{"id": 80, "name": "犯罪"},
				},
				"production_companies": []map[string]any{
					{"id": 2605, "name": "High Bridge Productions"},
				},
				"networks": []map[string]any{
					{"id": 174, "name": "AMC"},
				},
				"credits": map[string]any{
					"cast": []map[string]any{
						{"name": "Bryan Cranston", "character": "Walter White", "order": 0},
						{"name": "Aaron Paul", "character": "Jesse Pinkman", "order": 1},
					},
					"crew": []map[string]any{
						{"name": "Vince Gilligan", "department": "Writing", "job": "Writer"},
					},
				},
				"external_ids": map[string]any{
					"imdb_id": "tt0903747",
					"tvdb_id": 81189,
				},
			})

		case "/3/tv/1396/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            3572,
				"name":          "第 1 季",
				"overview":      "第一季简介。",
				"air_date":      "2008-01-20",
				"season_number": 1,
				"vote_average":  8.3,
				"poster_path":   "/bb-s1-poster.png",
				"external_ids": map[string]any{
					"tvdb_id": 30272,
				},
			})

		case "/3/tv/1396/season/1/episode/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             62085,
				"name":           "Pilot",
				"overview":       "Walter White receives a life-changing diagnosis.",
				"air_date":       "2008-01-20",
				"season_number":  1,
				"episode_number": 1,
				"vote_average":   8.5,
				"still_path":     "/bb-s1e1-still.jpg",
				"crew": []map[string]any{
					{"name": "Vince Gilligan", "department": "Directing", "job": "Director"},
					{"name": "Vince Gilligan", "department": "Writing", "job": "Writer"},
				},
				"guest_stars": []map[string]any{
					{"name": "Steven Michael Quezada", "character": "Steven Gomez", "order": 10},
				},
				"credits": map[string]any{
					"cast": []map[string]any{
						{"name": "Bryan Cranston", "character": "Walter White", "order": 0},
					},
				},
				"external_ids": map[string]any{
					"imdb_id": "tt0959621",
					"tvdb_id": 349232,
				},
			})

		case "/images/bb-poster.png", "/images/bb-s1-poster.png":
			_, _ = w.Write(posterBytes)

		case "/images/bb-broken-backdrop.jpg":
			// Simulate CDN returning 502 error for optional backdrop; scrape must still succeed.
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>bad gateway</html>"))

		case "/images/bb-s1e1-still.jpg":
			_, _ = w.Write(stillBytes)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	scraper, err := NewTMDBScraper(TMDBConfig{
		APIKey:       "v3-key-series",
		BaseURL:      srv.URL + "/3",
		ImageBaseURL: srv.URL + "/images",
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	// 1. Series fetch by TMDB ID; broken optional backdrop is skipped best-effort.
	seriesDoc, seriesArt, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:        "SERIES",
		ExternalIDs: map[string]string{"tmdb": "1396"},
	})
	if err != nil {
		t.Fatalf("Fetch(series): %v", err)
	}
	if seriesDoc.Kind != metacodec.KindSeries || seriesDoc.Title != "绝命毒师" || seriesDoc.OriginalTitle != "Breaking Bad" {
		t.Fatalf("unexpected series doc: %+v", seriesDoc)
	}
	if !slices.Equal(seriesDoc.Studios, []string{"High Bridge Productions", "AMC"}) {
		t.Fatalf("series studios = %v, want [High Bridge Productions AMC]", seriesDoc.Studios)
	}
	if seriesDoc.ExternalIDs["tmdb"] != "1396" || seriesDoc.ExternalIDs["imdb"] != "tt0903747" || seriesDoc.ExternalIDs["tvdb"] != "81189" {
		t.Fatalf("series external_ids = %v", seriesDoc.ExternalIDs)
	}
	if !bytes.Equal(seriesArt["poster"], posterBytes) {
		t.Fatalf("series poster artwork mismatch")
	}
	if _, hasBackdrop := seriesArt["backdrop"]; hasBackdrop {
		t.Fatalf("expected failed optional backdrop to be omitted")
	}

	// 2. Season fetch by tmdb_series ID.
	seasonDoc, seasonArt, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:         metacodec.KindSeason,
		ExternalIDs:  map[string]string{"tmdb_series": "1396"},
		SeasonNumber: 1,
	})
	if err != nil {
		t.Fatalf("Fetch(season): %v", err)
	}
	if seasonDoc.Kind != metacodec.KindSeason || seasonDoc.Title != "第 1 季" {
		t.Fatalf("unexpected season doc: %+v", seasonDoc)
	}
	if len(seasonDoc.Orderings) != 1 || seasonDoc.Orderings[0].GroupNum != 1 {
		t.Fatalf("unexpected season orderings: %+v", seasonDoc.Orderings)
	}
	if seasonDoc.ExternalIDs["tmdb"] != "3572" || seasonDoc.ExternalIDs["tmdb_series"] != "1396" {
		t.Fatalf("season external_ids = %v", seasonDoc.ExternalIDs)
	}
	if !bytes.Equal(seasonArt["poster"], posterBytes) {
		t.Fatalf("season poster artwork mismatch")
	}

	// 3. Episode fetch by series TMDB ID + still artwork.
	epDoc, epArt, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:          metacodec.KindEpisode,
		ExternalIDs:   map[string]string{"tmdb_series": "1396"},
		SeasonNumber:  1,
		EpisodeNumber: 1,
	})
	if err != nil {
		t.Fatalf("Fetch(episode): %v", err)
	}
	if epDoc.Kind != metacodec.KindEpisode || epDoc.Title != "Pilot" || epDoc.ReleaseYear != 2008 {
		t.Fatalf("unexpected episode doc: %+v", epDoc)
	}
	if len(epDoc.Orderings) != 1 || epDoc.Orderings[0].GroupNum != 1 || epDoc.Orderings[0].ItemNum != 1 {
		t.Fatalf("unexpected episode orderings: %+v", epDoc.Orderings)
	}
	if epDoc.ExternalIDs["tmdb"] != "62085" || epDoc.ExternalIDs["tmdb_series"] != "1396" || epDoc.ExternalIDs["imdb"] != "tt0959621" {
		t.Fatalf("episode external_ids = %v", epDoc.ExternalIDs)
	}
	if !bytes.Equal(epArt["thumb"], stillBytes) {
		t.Fatalf("episode still thumb mismatch")
	}
	var foundGuest bool
	for _, e := range epDoc.Entities {
		if e.Role == "actor" && e.Name == "Steven Michael Quezada" {
			foundGuest = true
		}
	}
	if !foundGuest {
		t.Fatalf("expected episode guest star in entities: %+v", epDoc.Entities)
	}
}

func TestTMDBScraperIMDbFindResolution(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/find/tt1375666":
			if got := r.URL.Query().Get("external_source"); got != "imdb_id" {
				t.Errorf("external_source = %q, want imdb_id", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []map[string]any{
					{"id": 27205, "title": "Inception"},
				},
			})

		case "/3/movie/27205":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           27205,
				"title":        "Inception",
				"overview":     "Dream heist.",
				"release_date": "2010-07-16",
				"imdb_id":      "tt1375666",
			})

		case "/3/find/tt0959621":
			if got := r.URL.Query().Get("external_source"); got != "imdb_id" {
				t.Errorf("external_source = %q, want imdb_id", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tv_episode_results": []map[string]any{
					{"id": 62085, "show_id": 1396, "season_number": 1, "episode_number": 1},
				},
			})

		case "/3/tv/1396/season/1/episode/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             62085,
				"name":           "Pilot",
				"overview":       "Episode one.",
				"air_date":       "2008-01-20",
				"season_number":  1,
				"episode_number": 1,
				"external_ids":   map[string]any{"imdb_id": "tt0959621"},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	scraper, err := NewTMDBScraper(TMDBConfig{
		APIKey:         "v3-imdb-key",
		BaseURL:        srv.URL + "/3",
		DisableArtwork: true,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	movieDoc, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:        metacodec.KindMovie,
		ExternalIDs: map[string]string{"imdb": "tt1375666"},
	})
	if err != nil {
		t.Fatalf("Fetch(movie via imdb): %v", err)
	}
	if movieDoc.ExternalIDs["tmdb"] != "27205" || movieDoc.Title != "Inception" {
		t.Fatalf("unexpected movie doc via imdb: %+v", movieDoc)
	}

	epDoc, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:        metacodec.KindEpisode,
		ExternalIDs: map[string]string{"imdb": "tt0959621"},
	})
	if err != nil {
		t.Fatalf("Fetch(episode via imdb): %v", err)
	}
	if epDoc.ExternalIDs["tmdb"] != "62085" || epDoc.ExternalIDs["tmdb_series"] != "1396" {
		t.Fatalf("unexpected episode doc via imdb: %+v", epDoc)
	}
	if len(epDoc.Orderings) != 1 || epDoc.Orderings[0].GroupNum != 1 || epDoc.Orderings[0].ItemNum != 1 {
		t.Fatalf("unexpected episode orderings via imdb: %+v", epDoc.Orderings)
	}
}

func TestTMDBScraperAuthModesAndNoSecretLeak(t *testing.T) {
	ctx := context.Background()

	if _, err := NewTMDBScraper(TMDBConfig{APIKey: "   "}); err == nil {
		t.Fatalf("expected error for blank API key")
	}

	v3Secret := "super_secret_v3_key_12345"
	v4Secret := "eyJhbGciOiJIUzI1NiJ9.eyJhdWQiOiJnb2J5LXRlc3QiLCJzdWIiOiJ0bWRiIn0.very_secret_signature_value"

	var (
		seenV3Query  string
		seenV3Auth   string
		seenV4Query  string
		seenV4Auth   string
		returnStatus int32 = http.StatusOK
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/3/movie/10" {
			seenV3Query = r.URL.Query().Get("api_key")
			seenV3Auth = r.Header.Get("Authorization")
		}
		if r.URL.Path == "/3/movie/20" {
			seenV4Query = r.URL.Query().Get("api_key")
			seenV4Auth = r.Header.Get("Authorization")
		}

		status := int(atomic.LoadInt32(&returnStatus))
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       10,
			"title":    "Auth OK",
			"overview": "Authenticated response.",
		})
	}))
	defer srv.Close()

	v3Scraper, err := NewTMDBScraper(TMDBConfig{
		APIKey:          v3Secret,
		BaseURL:         srv.URL + "/3",
		DisableArtwork:  true,
		RateLimitPerSec: -1,
		RetryBaseDelay:  time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper(v3): %v", err)
	}
	v4Scraper, err := NewTMDBScraper(TMDBConfig{
		APIKey:          v4Secret,
		BaseURL:         srv.URL + "/3",
		DisableArtwork:  true,
		RateLimitPerSec: -1,
		RetryBaseDelay:  time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper(v4): %v", err)
	}

	if _, _, err := v3Scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{ExternalIDs: map[string]string{"tmdb": "10"}}); err != nil {
		t.Fatalf("v3 Fetch: %v", err)
	}
	if seenV3Query != v3Secret || seenV3Auth != "" {
		t.Fatalf("v3 auth mismatch: query=%q auth=%q", seenV3Query, seenV3Auth)
	}

	if _, _, err := v4Scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{ExternalIDs: map[string]string{"tmdb": "20"}}); err != nil {
		t.Fatalf("v4 Fetch: %v", err)
	}
	if seenV4Query != "" || seenV4Auth != "Bearer "+v4Secret {
		t.Fatalf("v4 auth mismatch: query=%q auth=%q", seenV4Query, seenV4Auth)
	}

	// Verify 401, 429, and 503 errors never leak credentials.
	for _, code := range []int32{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		atomic.StoreInt32(&returnStatus, code)
		_, _, errV3 := v3Scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{ExternalIDs: map[string]string{"tmdb": "10"}})
		if errV3 == nil {
			t.Fatalf("expected error for HTTP %d (v3)", code)
		}
		if strings.Contains(errV3.Error(), v3Secret) {
			t.Fatalf("v3 secret leaked in HTTP %d error: %v", code, errV3)
		}

		_, _, errV4 := v4Scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{ExternalIDs: map[string]string{"tmdb": "20"}})
		if errV4 == nil {
			t.Fatalf("expected error for HTTP %d (v4)", code)
		}
		if strings.Contains(errV4.Error(), v4Secret) {
			t.Fatalf("v4 secret leaked in HTTP %d error: %v", code, errV4)
		}
	}

	// Close server to trigger a transport-level *url.Error and verify api_key is never leaked.
	srv.Close()
	_, _, transportErr := v3Scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{ExternalIDs: map[string]string{"tmdb": "10"}})
	if transportErr == nil {
		t.Fatalf("expected transport error against closed server")
	}
	if strings.Contains(transportErr.Error(), v3Secret) {
		t.Fatalf("v3 secret leaked in transport error: %v", transportErr)
	}
}

func TestTMDBScraperLanguageFallback(t *testing.T) {
	ctx := context.Background()

	var requestedLangs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/3/movie/438631" {
			http.NotFound(w, r)
			return
		}
		lang := r.URL.Query().Get("language")
		requestedLangs = append(requestedLangs, lang)
		switch lang {
		case "zh-CN":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             438631,
				"title":          "沙丘",
				"original_title": "Dune",
				"overview":       "",
				"tagline":        "",
				"release_date":   "2021-09-15",
				"vote_average":   7.8,
			})
		case "en-US":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             438631,
				"title":          "Dune",
				"original_title": "Dune",
				"overview":       "Paul Atreides journeys to the most dangerous planet in the universe.",
				"tagline":        "It begins.",
				"release_date":   "2021-09-15",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	scraper, err := NewTMDBScraper(TMDBConfig{
		APIKey:         "v3-lang-key",
		BaseURL:        srv.URL + "/3",
		Language:       "zh-CN",
		DisableArtwork: true,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	doc, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:        metacodec.KindMovie,
		ExternalIDs: map[string]string{"tmdb": "438631"},
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	if !slices.Equal(requestedLangs, []string{"zh-CN", "en-US"}) {
		t.Fatalf("requested languages = %v, want [zh-CN en-US]", requestedLangs)
	}
	if doc.Title != "沙丘" {
		t.Fatalf("localized title overwritten by fallback: got %q, want 沙丘", doc.Title)
	}
	if doc.Overview != "Paul Atreides journeys to the most dangerous planet in the universe." {
		t.Fatalf("overview not filled from en-US fallback: got %q", doc.Overview)
	}
	if doc.Tagline != "It begins." {
		t.Fatalf("tagline not filled from en-US fallback: got %q", doc.Tagline)
	}
}

func TestTMDBScraperNotFoundAndDisableArtwork(t *testing.T) {
	ctx := context.Background()

	var imageHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/999999":
			http.NotFound(w, r)
		case "/3/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case "/3/find/tt0000000":
			_ = json.NewEncoder(w).Encode(map[string]any{"movie_results": []any{}})
		case "/3/movie/550":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            550,
				"title":         "Fight Club",
				"overview":      "An insomniac office worker forms an underground club.",
				"poster_path":   "/fc-poster.jpg",
				"backdrop_path": "/fc-backdrop.jpg",
			})
		case "/images/fc-poster.jpg", "/images/fc-backdrop.jpg":
			atomic.AddInt32(&imageHits, 1)
			_, _ = w.Write(sampleJPEG())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	scraper, err := NewTMDBScraper(TMDBConfig{
		APIKey:         "v3-nf-key",
		BaseURL:        srv.URL + "/3",
		ImageBaseURL:   srv.URL + "/images",
		DisableArtwork: true,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	if _, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{ExternalIDs: map[string]string{"tmdb": "999999"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for 404 movie, got %v", err)
	}
	if _, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{Title: "Nonexistent Film 9999"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for empty search, got %v", err)
	}
	if _, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{ExternalIDs: map[string]string{"imdb": "tt0000000"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for empty imdb find, got %v", err)
	}

	doc, art, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{ExternalIDs: map[string]string{"tmdb": "550"}})
	if err != nil {
		t.Fatalf("Fetch(550): %v", err)
	}
	if doc.Title != "Fight Club" {
		t.Fatalf("title = %q, want Fight Club", doc.Title)
	}
	if len(art) != 0 || atomic.LoadInt32(&imageHits) != 0 {
		t.Fatalf("expected no artwork downloads when DisableArtwork=true: art=%d hits=%d", len(art), imageHits)
	}
}

func TestTMDBScraper429RetryContentRatingsAndParentSeriesIDReuse(t *testing.T) {
	ctx := context.Background()

	var (
		movieAttempts int32
		tvSearchCalls int32
		epDetailCalls int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/603":
			n := atomic.AddInt32(&movieAttempts, 1)
			if n <= 2 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           603,
				"title":        "The Matrix",
				"overview":     "A computer hacker learns about the true nature of reality.",
				"release_date": "1999-03-31",
				"release_dates": map[string]any{
					"results": []map[string]any{
						{
							"iso_3166_1": "US",
							"release_dates": []map[string]any{
								{"certification": "R", "type": 3},
							},
						},
					},
				},
			})

		case "/3/tv/1396":
			if got := r.URL.Query().Get("append_to_response"); !strings.Contains(got, "content_ratings") {
				t.Errorf("series append_to_response = %q, want content_ratings", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             1396,
				"name":           "Breaking Bad",
				"overview":       "A chemistry teacher turned meth cook.",
				"first_air_date": "2008-01-20",
				"content_ratings": map[string]any{
					"results": []map[string]any{
						{"iso_3166_1": "US", "rating": "TV-MA"},
					},
				},
			})

		case "/3/search/tv":
			atomic.AddInt32(&tvSearchCalls, 1)
			http.Error(w, "should not search tv when parent series has tmdb id", http.StatusInternalServerError)

		case "/3/tv/1396/season/1/episode/2":
			atomic.AddInt32(&epDetailCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             62086,
				"name":           "Cat's in the Bag...",
				"overview":       "Walt and Jesse clean up.",
				"air_date":       "2008-01-27",
				"season_number":  1,
				"episode_number": 2,
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	scraper, err := NewTMDBScraper(TMDBConfig{
		APIKey:          "v3-hardening-key",
		BaseURL:         srv.URL + "/3",
		DisableArtwork:  true,
		RateLimitPerSec: 20, // fast token bucket for test
		MaxRetries:      3,
		RetryBaseDelay:  5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	// 1. Movie fetch recovers from two HTTP 429 responses via Retry-After and populates ParentalRating.
	movieDoc, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:        metacodec.KindMovie,
		ExternalIDs: map[string]string{"tmdb": "603"},
	})
	if err != nil {
		t.Fatalf("Fetch movie after 429 retries: %v", err)
	}
	if atomic.LoadInt32(&movieAttempts) != 3 {
		t.Fatalf("movie attempts = %d, want 3", movieAttempts)
	}
	if movieDoc.ParentalRating != "R" {
		t.Fatalf("movie parental_rating = %q, want R", movieDoc.ParentalRating)
	}

	// 2. Series fetch populates ParentalRating from content_ratings.
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 100, 1, "series", "Breaking Bad")
	pgtest.SeedItem(t, pool, 102, 1, "episode", "Cat's in the Bag...")
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_orderings (item_id, scheme, series_id, group_num, item_num)
		VALUES (102, 'aired', 100, 1, 2)`); err != nil {
		t.Fatalf("seed episode ordering: %v", err)
	}
	repo := NewPGRepository(pool)
	svc := NewService(repo, blob.NewMemoryStore(), WithProvider(scraper))

	seriesStored, err := svc.RunScraper(ctx, 100, "tmdb", ScrapeRequest{
		Kind:        metacodec.KindSeries,
		ExternalIDs: map[string]string{"tmdb": "1396"},
	})
	if err != nil {
		t.Fatalf("RunScraper(series): %v", err)
	}
	if seriesStored.Canonical.ParentalRating != "TV-MA" {
		t.Fatalf("series parental_rating = %q, want TV-MA", seriesStored.Canonical.ParentalRating)
	}

	// 3. Episode scrape reuses parent series' TMDB ID directly without hitting /search/tv.
	epStored, err := svc.RunScraper(ctx, 102, "tmdb", ScrapeRequest{
		Kind:          metacodec.KindEpisode,
		Title:         "Breaking Bad",
		SeasonNumber:  1,
		EpisodeNumber: 2,
	})
	if err != nil {
		t.Fatalf("RunScraper(episode): %v", err)
	}
	if atomic.LoadInt32(&tvSearchCalls) != 0 {
		t.Fatalf("expected 0 /search/tv calls when parent series has tmdb id, got %d", tvSearchCalls)
	}
	if atomic.LoadInt32(&epDetailCalls) != 1 {
		t.Fatalf("expected 1 episode detail call, got %d", epDetailCalls)
	}
	if epStored.Canonical.Title != "Cat's in the Bag..." || epStored.Canonical.ExternalIDs["tmdb_series"] != "1396" {
		t.Fatalf("unexpected episode metadata: %+v", epStored.Canonical)
	}

	// 4. Rate limiter respects context cancellation.
	slowBucket := newTokenBucket(0.5, 1)
	if err := slowBucket.wait(ctx); err != nil {
		t.Fatalf("first token should succeed immediately: %v", err)
	}
	cancelCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if err := slowBucket.wait(cancelCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("rate limiter cancel err = %v, want context.DeadlineExceeded", err)
	}
}

func TestTMDBZeroScoreSearchReturnsNotFoundAndSeasonEpisodeIgnoreOwnTMDBID(t *testing.T) {
	ctx := context.Background()

	// 1. pickBestTMDBSearchResult must return (_, false) when neither title nor year matches.
	unrelated := []tmdbSearchResult{
		{ID: 101, Title: "Completely Different Movie", ReleaseDate: "1995-05-01"},
		{ID: 102, Title: "Another Unrelated Film", ReleaseDate: "2001-03-15"},
	}
	if got, ok := pickBestTMDBSearchResult(unrelated, "Unknown Home Video", 2024); ok {
		t.Fatalf("pickBestTMDBSearchResult returned match (%+v) for zero-score results, want (_, false)", got)
	}

	var wrongSeriesPathHit int32
	var tvSearchHit int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 999, "title": "Totally Unrelated Popular Movie", "release_date": "1999-01-01"},
				},
			})
		case "/3/tv/62085/season/1", "/3/tv/62085/season/1/episode/1", "/3/tv/3572/season/1":
			atomic.AddInt32(&wrongSeriesPathHit, 1)
			http.Error(w, "episode/season tmdb id was misused as series id", http.StatusBadRequest)
		case "/3/search/tv":
			atomic.AddInt32(&tvSearchHit, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 1396, "name": "Breaking Bad", "first_air_date": "2008-01-20"},
				},
			})
		case "/3/tv/1396/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            3572,
				"name":          "Season 1",
				"season_number": 1,
			})
		case "/3/tv/1396/season/1/episode/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             62085,
				"name":           "Pilot",
				"season_number":  1,
				"episode_number": 1,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	scraper, err := NewTMDBScraper(TMDBConfig{
		APIKey:         "test-key",
		BaseURL:        srv.URL + "/3",
		DisableArtwork: true,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	// 2. Unmatched movie search must return ErrNotFound rather than stamping results[0].
	if _, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:  metacodec.KindMovie,
		Title: "Nonexistent Indie Short",
		Year:  2025,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unmatched movie Fetch err = %v, want ErrNotFound", err)
	}

	// 3. Episode with only its own "tmdb" ID (no "tmdb_series") must NOT call /tv/62085/...
	// Instead it falls through to /search/tv using Title and resolves series 1396.
	epDoc, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:          metacodec.KindEpisode,
		Title:         "Breaking Bad",
		ExternalIDs:   map[string]string{"tmdb": "62085"},
		SeasonNumber:  1,
		EpisodeNumber: 1,
	})
	if err != nil {
		t.Fatalf("episode Fetch with own tmdb id: %v", err)
	}
	if epDoc.ExternalIDs["tmdb_series"] != "1396" || epDoc.Title != "Pilot" {
		t.Fatalf("unexpected episode doc: %+v", epDoc)
	}

	// 4. Season with only its own "tmdb" ID and no Title/IMDb must return ErrNotFound,
	// never calling /tv/3572/season/1.
	if _, _, err := scraper.FetchWithArtwork(ctx, ProviderMetadataRequest{
		Kind:         metacodec.KindSeason,
		ExternalIDs:  map[string]string{"tmdb": "3572"},
		SeasonNumber: 1,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("season Fetch with only own tmdb id err = %v, want ErrNotFound", err)
	}

	if got := atomic.LoadInt32(&wrongSeriesPathHit); got != 0 {
		t.Fatalf("season/episode own tmdb ID was erroneously used as series ID %d times", got)
	}
	if got := atomic.LoadInt32(&tvSearchHit); got != 1 {
		t.Fatalf("expected 1 /search/tv fallback call, got %d", got)
	}
}
