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
	mu      sync.Mutex
	now     time.Time
	rows    []*fakeMetaScrapeRow
	retries []time.Duration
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
}
