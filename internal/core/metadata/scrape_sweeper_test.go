package metadata

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

type fakeMetaScrapeRow struct {
	item        PendingMetadataScrapeItem
	pending     bool
	nextRetryAt time.Time
}

type fakeMetaScrapeRepo struct {
	mu            sync.Mutex
	now           time.Time
	rows          []*fakeMetaScrapeRow
	retries       []time.Duration
	markDoneCalls int
}

func (r *fakeMetaScrapeRepo) ClaimPendingMetadataScrapeItems(_ context.Context, afterID int64, limit int) ([]PendingMetadataScrapeItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []PendingMetadataScrapeItem
	for _, row := range r.rows {
		if row.item.ItemID <= afterID || !row.pending {
			continue
		}
		if row.item.Attempts >= maxMetadataScrapeAttempts {
			continue
		}
		if !row.nextRetryAt.IsZero() && row.nextRetryAt.After(r.now) {
			continue
		}
		out = append(out, row.item)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *fakeMetaScrapeRepo) MarkMetadataScrapeDone(_ context.Context, itemID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markDoneCalls++
	for _, row := range r.rows {
		if row.item.ItemID == itemID {
			row.pending = false
			row.item.Attempts = 0
			row.nextRetryAt = time.Time{}
		}
	}
	return nil
}

func (r *fakeMetaScrapeRepo) RecordMetadataScrapeFailure(_ context.Context, itemID int64, retryAfter time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, row := range r.rows {
		if row.item.ItemID == itemID && row.pending {
			row.item.Attempts++
			r.retries = append(r.retries, retryAfter)
			if row.item.Attempts < maxMetadataScrapeAttempts && retryAfter > 0 {
				row.nextRetryAt = r.now.Add(retryAfter)
			} else {
				row.nextRetryAt = time.Time{}
			}
		}
	}
	return nil
}

func TestPG17ManualMetadataEditPreservesPendingScrape(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Open(t)
	const itemID int64 = 42
	pgtest.SeedItem(t, pool, itemID, 1, "movie", "Original title")
	var retryAt time.Time
	if err := pool.QueryRow(ctx, `
		UPDATE catalog_items
		SET metadata_scrape_pending = true, metadata_scrape_attempts = 2,
		    metadata_scrape_next_retry_at = now() + interval '1 hour'
		WHERE id = $1
		RETURNING metadata_scrape_next_retry_at`, itemID).Scan(&retryAt); err != nil {
		t.Fatal(err)
	}

	provider := &mockScraper{
		name: "test_provider",
		doc:  metacodec.CanonicalMetadata{Kind: metacodec.KindMovie, Title: "Provider title", Overview: "Provider overview"},
	}
	repo := NewPGRepository(pool)
	svc := NewService(repo, nil, WithProvider(provider))
	assertState := func(wantPending bool, wantAttempts int, wantRetryAt *time.Time) {
		t.Helper()
		var pending bool
		var attempts int
		var nextRetryAt *time.Time
		if err := pool.QueryRow(ctx, `SELECT metadata_scrape_pending, metadata_scrape_attempts, metadata_scrape_next_retry_at
			FROM catalog_items WHERE id = $1`, itemID).Scan(&pending, &attempts, &nextRetryAt); err != nil {
			t.Fatal(err)
		}
		if pending != wantPending || attempts != wantAttempts || (nextRetryAt == nil) != (wantRetryAt == nil) ||
			(nextRetryAt != nil && !nextRetryAt.Equal(*wantRetryAt)) {
			t.Fatalf("scrape state = (%v, %d, %v), want (%v, %d, %v)", pending, attempts, nextRetryAt, wantPending, wantAttempts, wantRetryAt)
		}
	}
	if _, err := svc.UpdateManual(ctx, itemID, metacodec.CanonicalMetadata{Title: "Manual title"}, nil); err != nil {
		t.Fatal(err)
	}
	assertState(true, 2, &retryAt)

	// A forced scrape can succeed during backoff; the sweeper must not pick it up again.
	stored, err := svc.RunScraper(ctx, itemID, provider.Name(), ScrapeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Canonical.Title != "Manual title" || stored.Canonical.Overview != "Provider overview" {
		t.Fatalf("scrape did not preserve the manual field and fill the unlocked one: %+v", stored.Canonical)
	}
	assertState(false, 0, nil)
}

func TestBuildScrapeRequest(t *testing.T) {
	epReq := BuildScrapeRequest(PendingMetadataScrapeItem{
		ItemID:        42,
		Kind:          "episode",
		Title:         "Pilot",
		SeriesTitle:   "Andor",
		ReleaseYear:   2022,
		SeasonNumber:  1,
		EpisodeNumber: 2,
	}, "en-US")
	if epReq.Title != "Andor" || epReq.SeasonNumber != 1 || epReq.EpisodeNumber != 2 || epReq.Language != "en-US" {
		t.Fatalf("unexpected episode ScrapeRequest: %+v", epReq)
	}

	movReq := BuildScrapeRequest(PendingMetadataScrapeItem{
		ItemID:      99,
		Kind:        "movie",
		Title:       "Dune",
		ReleaseYear: 2021,
	}, "zh-CN")
	if movReq.Title != "Dune" || movReq.ReleaseYear != 2021 || movReq.Kind != "movie" {
		t.Fatalf("unexpected movie ScrapeRequest: %+v", movReq)
	}
}

func TestMetadataScrapeSweeperRetryBackoffAndNotFoundClearsPending(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	repo := &fakeMetaScrapeRepo{
		now: t0,
		rows: []*fakeMetaScrapeRow{
			{item: PendingMetadataScrapeItem{ItemID: 1, Kind: "movie", Title: "Missing On TMDB"}, pending: true},
			{item: PendingMetadataScrapeItem{ItemID: 2, Kind: "movie", Title: "Failing Item"}, pending: true},
		},
	}

	var calls [3]atomic.Int32
	sweeper := NewMetadataScrapeSweeper(repo, MetadataScrapeSweeperConfig{
		BatchSize:   8,
		Concurrency: 1,
		Process: func(_ context.Context, item PendingMetadataScrapeItem) error {
			calls[item.ItemID].Add(1)
			if item.ItemID == 1 {
				return ErrNotFound
			}
			return errors.New("tmdb 503")
		},
	})

	wantDelays := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 60 * time.Minute, 0}
	for attempt := 0; attempt < maxMetadataScrapeAttempts; attempt++ {
		processed, _, _, err := sweeper.SweepOnce(ctx, 0)
		if err != nil {
			t.Fatalf("attempt %d: SweepOnce err = %v", attempt+1, err)
		}
		if attempt == 0 && processed != 1 {
			t.Fatalf("attempt 1: processed = %d, want 1 (ErrNotFound item cleared)", processed)
		}
		if repo.rows[0].pending {
			t.Fatal("ErrNotFound item must have metadata_scrape_pending cleared immediately")
		}
		if got := int(calls[2].Load()); got != attempt+1 {
			t.Fatalf("attempt %d: item 2 calls = %d, want %d", attempt+1, got, attempt+1)
		}
		if delay := repo.retries[attempt]; delay != wantDelays[attempt] {
			t.Fatalf("attempt %d: retry delay = %v, want %v", attempt+1, delay, wantDelays[attempt])
		}
		if wantDelays[attempt] > 0 {
			repo.mu.Lock()
			repo.now = repo.now.Add(wantDelays[attempt])
			repo.mu.Unlock()
		}
	}

	repo.mu.Lock()
	repo.now = repo.now.Add(24 * time.Hour)
	repo.mu.Unlock()
	if _, _, _, err := sweeper.SweepOnce(ctx, 0); err != nil {
		t.Fatalf("post-cap SweepOnce: %v", err)
	}
	if got := int(calls[2].Load()); got != maxMetadataScrapeAttempts {
		t.Fatalf("post-cap calls = %d, want %d", got, maxMetadataScrapeAttempts)
	}
}

func TestMetadataScrapeSweeperPlaybackPressureCursorSafety(t *testing.T) {
	ctx := context.Background()
	repo := &fakeMetaScrapeRepo{now: time.Now()}
	for id := int64(10); id <= 60; id += 10 {
		repo.rows = append(repo.rows, &fakeMetaScrapeRow{
			item:    PendingMetadataScrapeItem{ItemID: id, Kind: "movie", Title: "Movie"},
			pending: true,
		})
	}

	var (
		pressure atomic.Bool
		tripped  atomic.Bool
		mu       sync.Mutex
		seen     []int64
	)
	sweeper := NewMetadataScrapeSweeper(repo, MetadataScrapeSweeperConfig{
		BatchSize:        6,
		Concurrency:      2,
		PlaybackPressure: pressure.Load,
		Process: func(_ context.Context, item PendingMetadataScrapeItem) error {
			mu.Lock()
			seen = append(seen, item.ItemID)
			n := len(seen)
			mu.Unlock()
			if n >= 2 && tripped.CompareAndSwap(false, true) {
				pressure.Store(true)
			}
			time.Sleep(5 * time.Millisecond)
			return nil
		},
	})

	p1, next1, more1, err := sweeper.SweepOnce(ctx, 0)
	if err != nil || !more1 || p1 >= 6 {
		t.Fatalf("SweepOnce #1 = (%d, %d, %v, %v)", p1, next1, more1, err)
	}
	pressure.Store(false)
	p2, _, _, err := sweeper.SweepOnce(ctx, next1)
	if err != nil || p1+p2 != 6 {
		t.Fatalf("SweepOnce #2 = (%d, %v); total = %d, want 6", p2, err, p1+p2)
	}
	mu.Lock()
	slices.Sort(seen)
	got := slices.Clone(seen)
	mu.Unlock()
	want := []int64{10, 20, 30, 40, 50, 60}
	if !slices.Equal(got, want) {
		t.Fatalf("scraped IDs = %v, want %v", got, want)
	}
}

func TestClaimPendingMetadataScrapeItemsUsesLiteralPartialIndexPredicate(t *testing.T) {
	if maxMetadataScrapeAttempts != 5 {
		t.Fatalf("maxMetadataScrapeAttempts = %d, want 5 to match partial index", maxMetadataScrapeAttempts)
	}
	if !strings.Contains(claimPendingMetadataScrapeItemsSQL, "ci.metadata_scrape_attempts < 5") {
		t.Fatalf("expected literal partial-index predicate in SQL:\n%s", claimPendingMetadataScrapeItemsSQL)
	}
	if strings.Contains(claimPendingMetadataScrapeItemsSQL, "$3") {
		t.Fatalf("claimPendingMetadataScrapeItemsSQL must not parameterize attempts threshold:\n%s", claimPendingMetadataScrapeItemsSQL)
	}
	// O1: single catalog_items UPDATE coalesces metadata, search_updated_at, and scrape completion.
	for _, want := range []string{
		"metadata_scrape_pending       = CASE WHEN $20 THEN FALSE",
		"search_updated_at             = now()",
	} {
		if !strings.Contains(saveCatalogItemMetadataSQL, want) {
			t.Fatalf("saveCatalogItemMetadataSQL missing %q:\n%s", want, saveCatalogItemMetadataSQL)
		}
	}
	// O1: catalog_orderings upsert skips no-op writes with IS DISTINCT FROM.
	if !strings.Contains(upsertCatalogOrderingsMetadataSQL, "IS DISTINCT FROM") {
		t.Fatalf("upsertCatalogOrderingsMetadataSQL missing IS DISTINCT FROM guard:\n%s", upsertCatalogOrderingsMetadataSQL)
	}
}

func TestMetadataScrapeSweeperHierarchyStagingAndZeroRedundantMarkDone(t *testing.T) {
	ctx := context.Background()
	repo := &fakeMetaScrapeRepo{
		now: time.Now(),
		rows: []*fakeMetaScrapeRow{
			// Deliberately unsorted by hierarchy in ascending ItemID order.
			{item: PendingMetadataScrapeItem{ItemID: 1, Kind: "episode", Title: "Ep 1"}, pending: true},
			{item: PendingMetadataScrapeItem{ItemID: 2, Kind: "season", Title: "Season 1"}, pending: true},
			{item: PendingMetadataScrapeItem{ItemID: 3, Kind: "movie", Title: "Missing Movie"}, pending: true},
			{item: PendingMetadataScrapeItem{ItemID: 4, Kind: "series", Title: "Andor"}, pending: true},
			{item: PendingMetadataScrapeItem{ItemID: 5, Kind: "album", Title: "OST"}, pending: true},
		},
	}

	var (
		mu    sync.Mutex
		order []string
	)
	sweeper := NewMetadataScrapeSweeper(repo, MetadataScrapeSweeperConfig{
		BatchSize:   8,
		Concurrency: 4,
		Process: func(_ context.Context, item PendingMetadataScrapeItem) error {
			// Give earlier stages slight work so barrier violations would surface under -race.
			if item.Kind == "series" || item.Kind == "album" {
				time.Sleep(5 * time.Millisecond)
			}
			mu.Lock()
			order = append(order, item.Kind)
			mu.Unlock()
			if item.ItemID == 3 {
				return ErrNotFound
			}
			return nil
		},
	})

	processed, nextID, more, err := sweeper.SweepOnce(ctx, 0)
	if err != nil || processed != 5 || nextID != 5 || more {
		t.Fatalf("SweepOnce = (%d, %d, %v, %v), want (5, 5, false, nil)", processed, nextID, more, err)
	}
	if len(order) != 5 {
		t.Fatalf("order = %v, want 5 items", order)
	}
	// Stage 0 (series, album) must finish before Stage 1 (season), which must finish before Stage 2 (episode, movie).
	for i := 0; i < 2; i++ {
		if order[i] != "series" && order[i] != "album" {
			t.Fatalf("expected stage 0 container at index %d, got order=%v", i, order)
		}
	}
	if order[2] != "season" {
		t.Fatalf("expected stage 1 season at index 2, got order=%v", order)
	}
	for i := 3; i < 5; i++ {
		if order[i] != "episode" && order[i] != "movie" {
			t.Fatalf("expected stage 2 leaf at index %d, got order=%v", i, order)
		}
	}
	// Only the ErrNotFound item (ID 3) should trigger MarkMetadataScrapeDone; the 4 successful items must not.
	if repo.markDoneCalls != 1 {
		t.Fatalf("MarkMetadataScrapeDone calls = %d, want 1 (only ErrNotFound item)", repo.markDoneCalls)
	}
}

type captureReqProvider struct {
	name    string
	lastReq ProviderMetadataRequest
	doc     metacodec.CanonicalMetadata
}

func (p *captureReqProvider) Name() string { return p.name }
func (p *captureReqProvider) Search(context.Context, ProviderSearchRequest) ([]ProviderCandidate, error) {
	return nil, nil
}
func (p *captureReqProvider) Fetch(_ context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
	p.lastReq = req
	return p.doc, nil
}

func TestReidentifyItemPopulatesSeasonEpisodeFromOrderings(t *testing.T) {
	ctx := context.Background()
	repo := &memMetadataRepo{items: make(map[int64]StoredMetadata)}
	// Seed an episode with both absolute and aired orderings (aired must win).
	if _, err := repo.Save(ctx, 201, metacodec.CanonicalMetadata{
		Kind:  metacodec.KindEpisode,
		Title: "Kassa",
		Orderings: []metacodec.Ordering{
			{Scheme: "absolute", GroupNum: 0, ItemNum: 15},
			{Scheme: "aired", GroupNum: 2, ItemNum: 3},
		},
	}, nil); err != nil {
		t.Fatalf("seed episode: %v", err)
	}
	// Seed a season item.
	if _, err := repo.Save(ctx, 202, metacodec.CanonicalMetadata{
		Kind:  metacodec.KindSeason,
		Title: "Season 2",
		Orderings: []metacodec.Ordering{
			{Scheme: "aired", GroupNum: 2, ItemNum: 2},
		},
	}, nil); err != nil {
		t.Fatalf("seed season: %v", err)
	}

	prov := &captureReqProvider{
		name: "tmdb",
		doc:  metacodec.CanonicalMetadata{Kind: metacodec.KindEpisode, Title: "Reidentified"},
	}
	svc := NewService(repo, nil, WithProvider(prov))

	if _, _, err := svc.ReidentifyItem(ctx, 201, "tmdb", "83867", false); err != nil {
		t.Fatalf("ReidentifyItem episode: %v", err)
	}
	if prov.lastReq.SeasonNumber != 2 || prov.lastReq.EpisodeNumber != 3 || prov.lastReq.ItemID != 201 {
		t.Fatalf("episode reidentify req = %+v, want SeasonNumber=2 EpisodeNumber=3 ItemID=201", prov.lastReq)
	}

	prov.doc.Kind = metacodec.KindSeason
	if _, _, err := svc.ReidentifyItem(ctx, 202, "tmdb", "83867", false); err != nil {
		t.Fatalf("ReidentifyItem season: %v", err)
	}
	if prov.lastReq.SeasonNumber != 2 || prov.lastReq.EpisodeNumber != 0 || prov.lastReq.ItemID != 202 {
		t.Fatalf("season reidentify req = %+v, want SeasonNumber=2 EpisodeNumber=0 ItemID=202", prov.lastReq)
	}
}

func TestMetadataScrapeSweeperInvalidTargetAndFailFastAuthOrCircuitOpen(t *testing.T) {
	ctx := context.Background()

	// 1. ErrInvalidScrapeTarget clears pending immediately with 0 retries.
	t.Run("invalid_target_marks_done", func(t *testing.T) {
		repo := &fakeMetaScrapeRepo{
			now: time.Now(),
			rows: []*fakeMetaScrapeRow{
				{item: PendingMetadataScrapeItem{ItemID: 1, Kind: "episode", Title: "Bad Ep", EpisodeNumber: 0}, pending: true},
				{item: PendingMetadataScrapeItem{ItemID: 2, Kind: "movie", Title: "Good Movie"}, pending: true},
			},
		}
		sweeper := NewMetadataScrapeSweeper(repo, MetadataScrapeSweeperConfig{
			BatchSize:   8,
			Concurrency: 1,
			Process: func(_ context.Context, item PendingMetadataScrapeItem) error {
				if item.ItemID == 1 {
					return ErrInvalidScrapeTarget
				}
				return nil
			},
		})
		processed, nextID, more, err := sweeper.SweepOnce(ctx, 0)
		if err != nil || processed != 2 || nextID != 2 || more {
			t.Fatalf("SweepOnce = (%d, %d, %v, %v), want (2, 2, false, nil)", processed, nextID, more, err)
		}
		if repo.rows[0].pending || repo.markDoneCalls != 1 || len(repo.retries) != 0 {
			t.Fatalf("invalid target state: pending=%v markDone=%d retries=%v",
				repo.rows[0].pending, repo.markDoneCalls, repo.retries)
		}
	})

	// 2. ErrProviderAuth stops the rest of the current sweep batch immediately.
	t.Run("provider_auth_aborts_batch", func(t *testing.T) {
		repo := &fakeMetaScrapeRepo{now: time.Now()}
		for id := int64(1); id <= 6; id++ {
			repo.rows = append(repo.rows, &fakeMetaScrapeRow{
				item:    PendingMetadataScrapeItem{ItemID: id, Kind: "movie", Title: "Movie"},
				pending: true,
			})
		}
		var calls atomic.Int32
		sweeper := NewMetadataScrapeSweeper(repo, MetadataScrapeSweeperConfig{
			BatchSize:   6,
			Concurrency: 1,
			Process: func(_ context.Context, item PendingMetadataScrapeItem) error {
				calls.Add(1)
				if item.ItemID == 2 {
					return ErrProviderAuth
				}
				return nil
			},
		})
		processed, nextID, more, err := sweeper.SweepOnce(ctx, 0)
		if !errors.Is(err, ErrProviderAuth) || !more || processed != 1 || nextID != 2 {
			t.Fatalf("SweepOnce = (%d, %d, %v, %v), want (1, 2, true, ErrProviderAuth)", processed, nextID, more, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected sweep to stop after auth failure on item 2, got %d Process calls", calls.Load())
		}
	})

	// 3. ErrProviderCircuitOpen stops the batch immediately without burning attempts or advancing past the un-run item.
	t.Run("circuit_open_aborts_batch_without_burning_attempts", func(t *testing.T) {
		repo := &fakeMetaScrapeRepo{now: time.Now()}
		for id := int64(10); id <= 50; id += 10 {
			repo.rows = append(repo.rows, &fakeMetaScrapeRow{
				item:    PendingMetadataScrapeItem{ItemID: id, Kind: "movie", Title: "Movie"},
				pending: true,
			})
		}
		var calls atomic.Int32
		sweeper := NewMetadataScrapeSweeper(repo, MetadataScrapeSweeperConfig{
			BatchSize:   5,
			Concurrency: 4,
			Process: func(_ context.Context, _ PendingMetadataScrapeItem) error {
				calls.Add(1)
				return ErrProviderCircuitOpen
			},
		})
		processed, nextID, more, err := sweeper.SweepOnce(ctx, 0)
		if !errors.Is(err, ErrProviderCircuitOpen) || !more || processed != 0 || nextID != 0 {
			t.Fatalf("SweepOnce = (%d, %d, %v, %v), want (0, 0, true, ErrProviderCircuitOpen)", processed, nextID, more, err)
		}
		if len(repo.retries) != 0 {
			t.Fatalf("circuit-open should not burn retry attempts, got retries=%v", repo.retries)
		}
		if calls.Load() > 4 {
			t.Fatalf("expected concurrent workers to halt on ErrProviderCircuitOpen, got %d calls", calls.Load())
		}
	})
}

