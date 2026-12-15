package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type stubSearchProvider struct {
	name  string
	delay time.Duration
	cands []ProviderCandidate
	err   error
	calls atomic.Int32
}

func (p *stubSearchProvider) Name() string { return p.name }

func (p *stubSearchProvider) Search(ctx context.Context, _ ProviderSearchRequest) ([]ProviderCandidate, error) {
	p.calls.Add(1)
	if p.delay > 0 {
		if err := sleepContext(ctx, p.delay); err != nil {
			return nil, err
		}
	}
	if p.err != nil {
		return nil, p.err
	}
	return slices.Clone(p.cands), nil
}

func (p *stubSearchProvider) Fetch(_ context.Context, _ ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
	return metacodec.CanonicalMetadata{}, ErrNotFound
}

func TestCircuitBreakerStateTransitions(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	cb := newCircuitBreaker(5, 30*time.Second, clk.Now)

	if cb.State() != circuitClosed {
		t.Fatalf("initial state = %s, want closed", cb.State())
	}

	// 4 consecutive failures keep circuit closed.
	for i := 0; i < 4; i++ {
		if err := cb.Allow(); err != nil {
			t.Fatalf("Allow() before threshold (i=%d): %v", i, err)
		}
		cb.RecordFailure()
		if cb.State() != circuitClosed {
			t.Fatalf("state after %d failures = %s, want closed", i+1, cb.State())
		}
	}

	// 5th consecutive failure opens the circuit.
	if err := cb.Allow(); err != nil {
		t.Fatalf("Allow() on 5th call: %v", err)
	}
	cb.RecordFailure()
	if cb.State() != circuitOpen {
		t.Fatalf("state after 5 failures = %s, want open", cb.State())
	}

	// Short-circuits during cooldown.
	clk.Advance(29 * time.Second)
	if err := cb.Allow(); !errors.Is(err, ErrProviderCircuitOpen) {
		t.Fatalf("Allow() before cooldown = %v, want ErrProviderCircuitOpen", err)
	}

	// After cooldown elapses, strictly 1 half-open probe is permitted.
	clk.Advance(1 * time.Second)
	if err := cb.Allow(); err != nil {
		t.Fatalf("Allow() for first half-open probe: %v", err)
	}
	if cb.State() != circuitHalfOpen {
		t.Fatalf("state after cooldown probe = %s, want half-open", cb.State())
	}
	if err := cb.Allow(); !errors.Is(err, ErrProviderCircuitOpen) {
		t.Fatalf("concurrent Allow() during half-open probe = %v, want ErrProviderCircuitOpen", err)
	}

	// Releasing an abandoned probe frees the slot without tripping or closing.
	cb.ReleaseProbe()
	if cb.State() != circuitHalfOpen {
		t.Fatalf("state after ReleaseProbe = %s, want half-open", cb.State())
	}
	if err := cb.Allow(); err != nil {
		t.Fatalf("Allow() after ReleaseProbe: %v", err)
	}

	// A failed half-open probe immediately re-opens the circuit.
	cb.RecordFailure()
	if cb.State() != circuitOpen {
		t.Fatalf("state after failed half-open probe = %s, want open", cb.State())
	}
	if err := cb.Allow(); !errors.Is(err, ErrProviderCircuitOpen) {
		t.Fatalf("Allow() immediately after re-open = %v, want ErrProviderCircuitOpen", err)
	}

	// Advance past second cooldown and succeed on probe -> circuit closes and resets.
	clk.Advance(30 * time.Second)
	if err := cb.Allow(); err != nil {
		t.Fatalf("Allow() after second cooldown: %v", err)
	}
	cb.RecordSuccess()
	if cb.State() != circuitClosed {
		t.Fatalf("state after successful half-open probe = %s, want closed", cb.State())
	}

	// Single failure after reset must not re-open the circuit.
	cb.RecordFailure()
	if cb.State() != circuitClosed {
		t.Fatalf("state after 1 failure post-recovery = %s, want closed", cb.State())
	}
}

func TestSearchProvidersConcurrentFanOutAndDeterministicOrder(t *testing.T) {
	// Deliberately make earlier sorted providers slower so goroutines finish in
	// reverse alphabetical order (gamma -> beta -> alpha). Output order for equal
	// confidence must still deterministically follow sorted provider order.
	alpha := &stubSearchProvider{
		name:  "alpha",
		delay: 120 * time.Millisecond,
		cands: []ProviderCandidate{
			{ExternalID: "a1", Title: "Alpha Hit", Confidence: 0.85},
		},
	}
	beta := &stubSearchProvider{
		name:  "beta",
		delay: 110 * time.Millisecond,
		cands: []ProviderCandidate{
			{ExternalID: "b-top", Title: "Beta Top", Confidence: 0.95},
			{ExternalID: "b1", Title: "Beta Hit", Confidence: 0.85},
		},
	}
	gamma := &stubSearchProvider{
		name:  "gamma",
		delay: 100 * time.Millisecond,
		cands: []ProviderCandidate{
			{ExternalID: "g1", Title: "Gamma Hit", Confidence: 0.85},
		},
	}

	svc := NewService(
		nil,
		nil,
		WithProvider(gamma),
		WithProvider(alpha),
		WithProvider(beta),
	)

	start := time.Now()
	cands, err := svc.SearchProviders(context.Background(), "", ProviderSearchRequest{Query: "Dune"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("SearchProviders fan-out: %v", err)
	}
	if elapsed >= 260*time.Millisecond {
		t.Fatalf("SearchProviders took %v, expected concurrent execution < 260ms", elapsed)
	}

	gotIDs := make([]string, len(cands))
	for i, c := range cands {
		gotIDs[i] = c.Provider + ":" + c.ExternalID
	}
	wantIDs := []string{
		"beta:b-top",
		"alpha:a1",
		"beta:b1",
		"gamma:g1",
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("candidate order = %v, want %v", gotIDs, wantIDs)
	}

	// Partial failure / open-circuit resilience: healthy providers still succeed
	// while explicit single-provider lookup surfaces the provider error.
	broken := &stubSearchProvider{
		name: "broken",
		err:  ErrProviderCircuitOpen,
	}
	if err := svc.RegisterProvider(broken); err != nil {
		t.Fatalf("RegisterProvider(broken): %v", err)
	}

	partial, err := svc.SearchProviders(context.Background(), "", ProviderSearchRequest{Query: "Dune"})
	if err != nil {
		t.Fatalf("SearchProviders with one open-circuit provider: %v", err)
	}
	if len(partial) != 4 {
		t.Fatalf("expected 4 candidates from healthy providers, got %d", len(partial))
	}
	if _, err := svc.SearchProviders(context.Background(), "broken", ProviderSearchRequest{Query: "Dune"}); !errors.Is(err, ErrProviderCircuitOpen) {
		t.Fatalf("explicit SearchProviders(broken) err = %v, want ErrProviderCircuitOpen", err)
	}

	// Per-provider timeout bounds a hung provider without failing healthy peers.
	slow := &stubSearchProvider{
		name:  "slow",
		delay: 500 * time.Millisecond,
		cands: []ProviderCandidate{{ExternalID: "s1", Title: "Slow", Confidence: 1.0}},
	}
	fast := &stubSearchProvider{
		name:  "fast",
		delay: 10 * time.Millisecond,
		cands: []ProviderCandidate{{ExternalID: "f1", Title: "Fast", Confidence: 0.9}},
	}
	timeoutSvc := NewService(
		nil,
		nil,
		WithProviderSearchTimeout(80*time.Millisecond),
		WithProvider(slow),
		WithProvider(fast),
	)
	tStart := time.Now()
	tCands, err := timeoutSvc.SearchProviders(context.Background(), "", ProviderSearchRequest{Query: "Dune"})
	tElapsed := time.Since(tStart)
	if err != nil {
		t.Fatalf("SearchProviders with timed-out peer: %v", err)
	}
	if tElapsed >= 250*time.Millisecond {
		t.Fatalf("SearchProviders did not bound slow provider timeout: elapsed=%v", tElapsed)
	}
	if len(tCands) != 1 || tCands[0].ExternalID != "f1" {
		t.Fatalf("expected only fast provider candidate, got %+v", tCands)
	}
}

func TestHTTPProviderCircuitBreakerAndRecovery(t *testing.T) {
	var (
		status atomic.Int32
		hits   atomic.Int32
	)
	status.Store(http.StatusServiceUnavailable)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		code := int(status.Load())
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []ProviderCandidate{
				{ExternalID: "ok-1", Title: "Recovered", Confidence: 0.9},
			},
		})
	}))
	defer srv.Close()

	clk := newFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	hp, err := NewHTTPProvider(HTTPProviderConfig{
		Name:           "flaky",
		BaseURL:        srv.URL,
		RetryBaseDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHTTPProvider: %v", err)
	}
	hp.breaker.now = clk.Now

	ctx := context.Background()

	// 5 consecutive 503 calls (each with 1 initial + 2 retries = 3 hits) open the breaker.
	for i := 0; i < 5; i++ {
		if _, err := hp.Search(ctx, ProviderSearchRequest{Query: "test"}); err == nil {
			t.Fatalf("call %d expected 503 error", i+1)
		}
	}
	if hp.breaker.State() != circuitOpen {
		t.Fatalf("breaker state = %s, want open", hp.breaker.State())
	}
	hitsWhenOpened := hits.Load()
	if hitsWhenOpened != 15 {
		t.Fatalf("server hits before open = %d, want 15 (5 calls * 3 attempts)", hitsWhenOpened)
	}

	// Subsequent calls before cooldown short-circuit without touching the HTTP server.
	for i := 0; i < 3; i++ {
		if _, err := hp.Search(ctx, ProviderSearchRequest{Query: "test"}); !errors.Is(err, ErrProviderCircuitOpen) {
			t.Fatalf("short-circuit call %d err = %v, want ErrProviderCircuitOpen", i+1, err)
		}
	}
	if hits.Load() != hitsWhenOpened {
		t.Fatalf("open circuit still hit HTTP server: hits=%d want=%d", hits.Load(), hitsWhenOpened)
	}

	// Advance past cooldown and restore HTTP 200 -> half-open probe succeeds and closes circuit.
	clk.Advance(defaultBreakerCooldown)
	status.Store(http.StatusOK)

	cands, err := hp.Search(ctx, ProviderSearchRequest{Query: "test"})
	if err != nil {
		t.Fatalf("half-open probe failed: %v", err)
	}
	if len(cands) != 1 || cands[0].ExternalID != "ok-1" {
		t.Fatalf("unexpected recovery candidates: %+v", cands)
	}
	if hp.breaker.State() != circuitClosed {
		t.Fatalf("breaker state after recovery = %s, want closed", hp.breaker.State())
	}
	if hits.Load() != hitsWhenOpened+1 {
		t.Fatalf("expected exactly 1 probe hit, got %d", hits.Load()-hitsWhenOpened)
	}
}

func TestTMDBScraperCircuitBreakerAndRecovery(t *testing.T) {
	var (
		status atomic.Int32
		hits   atomic.Int32
	)
	status.Store(http.StatusBadGateway)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		code := int(status.Load())
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/movie/603":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           603,
				"title":        "The Matrix",
				"overview":     "Simulation.",
				"release_date": "1999-03-31",
			})
		case "/3/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 603, "title": "The Matrix", "release_date": "1999-03-31"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	clk := newFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	tmdb, err := NewTMDBScraper(TMDBConfig{
		APIKey:          "tmdb-cb-test-key",
		BaseURL:         srv.URL + "/3",
		DisableArtwork:  true,
		RateLimitPerSec: -1,
		RetryBaseDelay:  time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}
	tmdb.breaker.now = clk.Now

	svc := NewService(nil, nil, WithScraper(tmdb))
	ctx := context.Background()

	// 5 consecutive 502 failures open the TMDB breaker.
	for i := 0; i < 5; i++ {
		if _, _, err := tmdb.Fetch(ctx, ScrapeRequest{
			Kind:        metacodec.KindMovie,
			ExternalIDs: map[string]string{"tmdb": "603"},
		}); err == nil {
			t.Fatalf("tmdb call %d expected 502 error", i+1)
		}
	}
	if tmdb.breaker.State() != circuitOpen {
		t.Fatalf("tmdb breaker state = %s, want open", tmdb.breaker.State())
	}
	hitsWhenOpened := hits.Load()
	if hitsWhenOpened != 15 {
		t.Fatalf("tmdb hits before open = %d, want 15 (5 calls * 3 attempts)", hitsWhenOpened)
	}

	// Both direct Fetch and SearchProviders short-circuit immediately without hitting HTTP server.
	if _, _, err := tmdb.Fetch(ctx, ScrapeRequest{
		Kind:        metacodec.KindMovie,
		ExternalIDs: map[string]string{"tmdb": "603"},
	}); !errors.Is(err, ErrProviderCircuitOpen) {
		t.Fatalf("tmdb Fetch while open err = %v, want ErrProviderCircuitOpen", err)
	}
	if _, err := svc.SearchProviders(ctx, "tmdb", ProviderSearchRequest{
		Query: "The Matrix",
		Kind:  metacodec.KindMovie,
	}); !errors.Is(err, ErrProviderCircuitOpen) {
		t.Fatalf("SearchProviders(tmdb) while open err = %v, want ErrProviderCircuitOpen", err)
	}
	if hits.Load() != hitsWhenOpened {
		t.Fatalf("open TMDB breaker still hit HTTP server: hits=%d want=%d", hits.Load(), hitsWhenOpened)
	}

	// Advance past cooldown and restore HTTP 200 -> probe recovers cleanly.
	clk.Advance(defaultBreakerCooldown)
	status.Store(http.StatusOK)

	cands, err := svc.SearchProviders(ctx, "tmdb", ProviderSearchRequest{
		Query: "The Matrix",
		Kind:  metacodec.KindMovie,
		Year:  1999,
	})
	if err != nil {
		t.Fatalf("SearchProviders(tmdb) half-open recovery: %v", err)
	}
	if len(cands) != 1 || cands[0].ExternalID != "603" {
		t.Fatalf("unexpected TMDB recovery candidates: %+v", cands)
	}
	if tmdb.breaker.State() != circuitClosed {
		t.Fatalf("tmdb breaker state after recovery = %s, want closed", tmdb.breaker.State())
	}
}

func TestClientErrors404And400DoNotTripCircuitBreaker(t *testing.T) {
	var (
		status atomic.Int32
		hits   atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()

	hp, err := NewHTTPProvider(HTTPProviderConfig{
		Name:           "clienterr",
		BaseURL:        srv.URL,
		RetryBaseDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHTTPProvider: %v", err)
	}
	tmdb, err := NewTMDBScraper(TMDBConfig{
		APIKey:          "tmdb-clienterr-key",
		BaseURL:         srv.URL + "/3",
		DisableArtwork:  true,
		RateLimitPerSec: -1,
		RetryBaseDelay:  time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	ctx := context.Background()

	for _, code := range []int32{http.StatusNotFound, http.StatusBadRequest} {
		status.Store(code)
		for i := 0; i < 8; i++ {
			_, hpErr := hp.Fetch(ctx, ProviderMetadataRequest{ExternalID: "missing"})
			if hpErr == nil {
				t.Fatalf("HTTPProvider expected error for HTTP %d", code)
			}
			if errors.Is(hpErr, ErrProviderCircuitOpen) {
				t.Fatalf("HTTPProvider tripped circuit on HTTP %d (call %d)", code, i+1)
			}
			if code == http.StatusNotFound && !errors.Is(hpErr, ErrNotFound) {
				t.Fatalf("HTTPProvider 404 err = %v, want ErrNotFound", hpErr)
			}

			_, _, tmdbErr := tmdb.Fetch(ctx, ScrapeRequest{
				Kind:        metacodec.KindMovie,
				ExternalIDs: map[string]string{"tmdb": "999999"},
			})
			if tmdbErr == nil {
				t.Fatalf("TMDBScraper expected error for HTTP %d", code)
			}
			if errors.Is(tmdbErr, ErrProviderCircuitOpen) {
				t.Fatalf("TMDBScraper tripped circuit on HTTP %d (call %d)", code, i+1)
			}
			if code == http.StatusNotFound && !errors.Is(tmdbErr, ErrNotFound) {
				t.Fatalf("TMDBScraper 404 err = %v, want ErrNotFound", tmdbErr)
			}
		}
	}

	if hp.breaker.State() != circuitClosed {
		t.Fatalf("HTTPProvider breaker state = %s, want closed", hp.breaker.State())
	}
	if tmdb.breaker.State() != circuitClosed {
		t.Fatalf("TMDBScraper breaker state = %s, want closed", tmdb.breaker.State())
	}
	// 2 status codes * 8 iterations * 2 providers = 32 single-attempt hits (no retries on 4xx).
	if got := hits.Load(); got != 32 {
		t.Fatalf("total hits = %d, want 32 (no retries and no short-circuits on 404/400)", got)
	}
}

func TestBoundedTransientRetryRecoversFrom503WithoutOpeningCircuit(t *testing.T) {
	var (
		httpAttempts atomic.Int32
		tmdbAttempts atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/search":
			if httpAttempts.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []ProviderCandidate{
					{ExternalID: "retry-ok", Title: "Recovered Movie", Confidence: 0.95},
				},
			})
		case "/3/movie/603":
			if tmdbAttempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           603,
				"title":        "The Matrix",
				"overview":     "Recovered after transient 503.",
				"release_date": "1999-03-31",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	hp, err := NewHTTPProvider(HTTPProviderConfig{
		Name:           "retryhttp",
		BaseURL:        srv.URL,
		RetryBaseDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHTTPProvider: %v", err)
	}
	tmdb, err := NewTMDBScraper(TMDBConfig{
		APIKey:          "tmdb-retry-key",
		BaseURL:         srv.URL + "/3",
		DisableArtwork:  true,
		RateLimitPerSec: -1,
		RetryBaseDelay:  time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewTMDBScraper: %v", err)
	}

	ctx := context.Background()

	// HTTPProvider recovers after two 503 responses on its 2nd retry (3rd attempt).
	cands, err := hp.Search(ctx, ProviderSearchRequest{Query: "Recovered"})
	if err != nil {
		t.Fatalf("HTTPProvider.Search after transient 503s: %v", err)
	}
	if len(cands) != 1 || cands[0].ExternalID != "retry-ok" {
		t.Fatalf("unexpected HTTPProvider candidates: %+v", cands)
	}
	if got := httpAttempts.Load(); got != 3 {
		t.Fatalf("HTTPProvider attempts = %d, want 3", got)
	}
	if hp.breaker.State() != circuitClosed {
		t.Fatalf("HTTPProvider breaker state = %s, want closed", hp.breaker.State())
	}

	// TMDBScraper recovers after a transient 503 on its 1st retry (2nd attempt).
	doc, _, err := tmdb.Fetch(ctx, ScrapeRequest{
		Kind:        metacodec.KindMovie,
		ExternalIDs: map[string]string{"tmdb": "603"},
	})
	if err != nil {
		t.Fatalf("TMDBScraper.Fetch after transient 503: %v", err)
	}
	if doc.Title != "The Matrix" {
		t.Fatalf("unexpected TMDB doc: %+v", doc)
	}
	if got := tmdbAttempts.Load(); got != 2 {
		t.Fatalf("TMDBScraper attempts = %d, want 2", got)
	}
	if tmdb.breaker.State() != circuitClosed {
		t.Fatalf("TMDBScraper breaker state = %s, want closed", tmdb.breaker.State())
	}
}

func TestRegisterScraperBridgesIntoUnifiedProviderPipeline(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 301, 1, "movie", "Old Title")
	repo := NewPGRepository(pool)
	blobs := blob.NewMemoryStore()

	pngBytes := samplePNG()
	customScraper := &mockScraper{
		name: "musicbrainz",
		doc: metacodec.CanonicalMetadata{
			Kind:        metacodec.KindMovie,
			Title:       "Bridged Title",
			Overview:    "Fetched through unified scraper->provider bridge.",
			ReleaseYear: 2024,
		},
		artwork: map[string][]byte{
			"poster": pngBytes,
		},
	}
	failingSearch := &stubSearchProvider{
		name: "failing",
		err:  errors.New("upstream unavailable"),
	}

	svc := NewService(repo, blobs, WithScraper(customScraper), WithProvider(failingSearch))

	if got := svc.ScraperNames(); !slices.Equal(got, []string{"musicbrainz"}) {
		t.Fatalf("ScraperNames() = %v, want [musicbrainz]", got)
	}
	if got := svc.ProviderNames(); !slices.Equal(got, []string{"failing", "musicbrainz"}) {
		t.Fatalf("ProviderNames() = %v, want [failing musicbrainz]", got)
	}

	// Fetch-only bridged scrapers are skipped during SearchProviders("") fan-out so
	// they never mask errors from searchable providers.
	if _, err := svc.SearchProviders(ctx, "", ProviderSearchRequest{Query: "test"}); err == nil {
		t.Fatal("expected SearchProviders fan-out to propagate error from sole searchable provider")
	}

	// ReidentifyItem works seamlessly against any bridged Scraper including artwork persistence.
	if _, err := repo.Save(ctx, 301, metacodec.CanonicalMetadata{
		Format:  metacodec.FormatTag,
		Version: metacodec.FormatVersion,
		Kind:    metacodec.KindMovie,
		Title:   "Old Title",
	}, nil); err != nil {
		t.Fatalf("seed item: %v", err)
	}

	doc, _, err := svc.ReidentifyItem(ctx, 301, "musicbrainz", "mbid-42", false)
	if err != nil {
		t.Fatalf("ReidentifyItem via bridged scraper: %v", err)
	}
	if doc.Title != "Bridged Title" || doc.ExternalIDs["musicbrainz"] != "mbid-42" {
		t.Fatalf("unexpected reidentified doc: %+v", doc)
	}
	if customScraper.lastReq.ExternalIDs["musicbrainz"] != "mbid-42" {
		t.Fatalf("bridged scraper did not receive external_id hint: %+v", customScraper.lastReq)
	}
	if doc.Artwork["poster"] != sha256Hex(pngBytes) {
		t.Fatalf("expected bridged scraper poster blob key %q, got %q", sha256Hex(pngBytes), doc.Artwork["poster"])
	}
}
