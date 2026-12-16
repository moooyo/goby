package diagnostics

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
)

func TestNormalizeDiagnosticsHelpers(t *testing.T) {
	cat, ok := NormalizeDiagnosticsCategory("")
	if !ok || cat != DiagCategoryUnmatched {
		t.Fatalf("empty category = (%q, %v), want (%q, true)", cat, ok, DiagCategoryUnmatched)
	}
	for _, valid := range []string{
		"unmatched", "MISSING_ARTWORK", " probe_failed ", "probe_pending", "missing_files", "duplicates",
	} {
		if _, ok := NormalizeDiagnosticsCategory(valid); !ok {
			t.Fatalf("expected category %q to be valid", valid)
		}
	}
	if _, ok := NormalizeDiagnosticsCategory("invalid"); ok {
		t.Fatalf("expected invalid category to fail")
	}

	if k, ok := NormalizeDiagnosticsKind(""); !ok || k != "" {
		t.Fatalf("empty kind = (%q, %v), want ('', true)", k, ok)
	}
	for _, valid := range []string{"movie", "SERIES", "season", "episode", "album", "track", "other"} {
		if _, ok := NormalizeDiagnosticsKind(valid); !ok {
			t.Fatalf("expected kind %q to be valid", valid)
		}
	}
	if _, ok := NormalizeDiagnosticsKind("book"); ok {
		t.Fatalf("expected invalid kind to fail")
	}

	if sc, ok := NormalizeReprobeScope(""); !ok || sc != ReprobeScopeFailed {
		t.Fatalf("empty scope = (%q, %v), want (%q, true)", sc, ok, ReprobeScopeFailed)
	}
	for _, valid := range []string{"failed", "PENDING", "all"} {
		if _, ok := NormalizeReprobeScope(valid); !ok {
			t.Fatalf("expected scope %q to be valid", valid)
		}
	}
	if _, ok := NormalizeReprobeScope("none"); ok {
		t.Fatalf("expected invalid scope to fail")
	}
}

func TestEscapeILIKEPattern(t *testing.T) {
	if got := escapeILIKEPattern("   "); got != "" {
		t.Fatalf("expected empty pattern, got %q", got)
	}
	got := escapeILIKEPattern(`100%_foo\bar`)
	want := `%100\%\_foo\\bar%`
	if got != want {
		t.Fatalf("escapeILIKEPattern = %q, want %q", got, want)
	}
}

func TestComputeDiagnosticIssues(t *testing.T) {
	e := MediaDiagnosticEntry{
		ItemID:          10,
		Kind:            "movie",
		AssetID:         20,
		VersionID:       0,
		Status:          "missing",
		ProbeSource:     "failed",
		HasPoster:       false,
		HasOverview:     false,
		ExternalIDCount: 0,
	}
	issues := computeDiagnosticIssues(e)
	for _, expected := range []string{"missing_file", "orphan_asset", "probe_failed", "unmatched", "missing_poster", "missing_overview"} {
		if !slices.Contains(issues, expected) {
			t.Fatalf("expected issue %q in %v", expected, issues)
		}
	}

	// Seasons are excluded from the unmatched issue.
	seasonIssues := computeDiagnosticIssues(MediaDiagnosticEntry{
		ItemID:          11,
		Kind:            "season",
		HasPoster:       true,
		HasOverview:     true,
		ExternalIDCount: 0,
	})
	if len(seasonIssues) != 0 {
		t.Fatalf("expected no issues for complete season, got %v", seasonIssues)
	}
}

func TestDiagnosticsStoreNilPoolGuards(t *testing.T) {
	if store := NewDiagnosticsStore(nil); store != nil {
		t.Fatalf("expected nil store for nil pool")
	}
	var store *DiagnosticsStore
	ctx := context.Background()
	if _, err := store.QueryMediaDiagnostics(ctx, MediaDiagnosticsFilter{}); err == nil {
		t.Fatalf("expected error on nil store QueryMediaDiagnostics")
	}
	if _, err := store.ResetAssetProbePending(ctx, 1); err == nil {
		t.Fatalf("expected error on nil store ResetAssetProbePending")
	}
	if _, err := store.ResetLibraryProbesPending(ctx, 1, "failed", 10); err == nil {
		t.Fatalf("expected error on nil store ResetLibraryProbesPending")
	}
	if _, err := store.GetItemRescrapeTarget(ctx, 1); err == nil {
		t.Fatalf("expected error on nil store GetItemRescrapeTarget")
	}
	store.InvalidateSummary(0)
}

func TestDiagnosticsSummaryCacheTTLCoalescingAndInvalidation(t *testing.T) {
	ctx := context.Background()

	var nowMu sync.Mutex
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	var calls atomic.Int64
	gate := make(chan struct{})
	var gateOnce sync.Once
	store := &DiagnosticsStore{
		summaryCache:  make(map[int64]summaryCacheEntry),
		summaryFlight: singleflight.New[int64, MediaDiagnosticsSummary](5 * time.Second),
		summaryTTL:    30 * time.Second,
		now:           clock,
		querySummaryFn: func(_ context.Context, libraryID int64) (MediaDiagnosticsSummary, error) {
			n := int(calls.Add(1))
			if n == 1 {
				<-gate
			}
			return MediaDiagnosticsSummary{
				UnmatchedItems:    n,
				ProbeFailedAssets: int(libraryID),
			}, nil
		},
	}

	// 1. Concurrent cold requests for library 7 coalesce via singleflight into 1 DB call.
	const callers = 8
	var wg sync.WaitGroup
	results := make([]MediaDiagnosticsSummary, callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = store.getSummary(ctx, 7, false)
		}(i)
	}
	// Let callers attach to singleflight, then release.
	time.Sleep(15 * time.Millisecond)
	gateOnce.Do(func() { close(gate) })
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent cold calls = %d, want 1 (singleflight)", got)
	}
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d err = %v", i, errs[i])
		}
		if results[i].UnmatchedItems != 1 || results[i].ProbeFailedAssets != 7 {
			t.Fatalf("caller %d summary = %+v, want {UnmatchedItems:1 ProbeFailedAssets:7}", i, results[i])
		}
	}

	// 2. Subsequent requests within TTL hit cache without re-running summary SQL.
	for range 5 {
		got, err := store.getSummary(ctx, 7, false)
		if err != nil {
			t.Fatalf("cached getSummary: %v", err)
		}
		if got.UnmatchedItems != 1 {
			t.Fatalf("cached summary = %+v, want UnmatchedItems=1", got)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls after warm hits = %d, want 1", got)
	}

	// 3. Explicit refresh=true bypasses cache and updates stored value.
	refreshed, err := store.getSummary(ctx, 7, true)
	if err != nil {
		t.Fatalf("refresh getSummary: %v", err)
	}
	if refreshed.UnmatchedItems != 2 || calls.Load() != 2 {
		t.Fatalf("refresh = (%+v, calls=%d), want UnmatchedItems=2 calls=2", refreshed, calls.Load())
	}

	// 4. Separate library keys (0 and 9) cache independently; invalidating library 7
	//    evicts library 7 and server-wide 0, while preserving library 9.
	if _, err := store.getSummary(ctx, 0, false); err != nil {
		t.Fatalf("getSummary(0): %v", err)
	}
	if _, err := store.getSummary(ctx, 9, false); err != nil {
		t.Fatalf("getSummary(9): %v", err)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("calls after libs 0 & 9 = %d, want 4", got)
	}

	store.InvalidateSummary(7)
	// Library 9 stays warm.
	if _, err := store.getSummary(ctx, 9, false); err != nil {
		t.Fatalf("getSummary(9) after invalidate(7): %v", err)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("library 9 unexpectedly invalidated: calls=%d want 4", got)
	}
	// Library 7 and server-wide 0 both re-query.
	if _, err := store.getSummary(ctx, 7, false); err != nil {
		t.Fatalf("getSummary(7) after invalidate(7): %v", err)
	}
	if _, err := store.getSummary(ctx, 0, false); err != nil {
		t.Fatalf("getSummary(0) after invalidate(7): %v", err)
	}
	if got := calls.Load(); got != 6 {
		t.Fatalf("expected libs 7 & 0 to re-query after invalidate(7): calls=%d want 6", got)
	}

	// 5. Advancing past TTL expires cached entry.
	advance(31 * time.Second)
	if _, err := store.getSummary(ctx, 7, false); err != nil {
		t.Fatalf("getSummary(7) after TTL: %v", err)
	}
	if got := calls.Load(); got != 7 {
		t.Fatalf("expected TTL expiry to trigger refresh: calls=%d want 7", got)
	}
}
