package diagnostics

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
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
	if _, err := store.ResetLibraryProbesPendingAfter(ctx, 1, "all", 5, 10); err == nil {
		t.Fatalf("expected error on nil store ResetLibraryProbesPendingAfter")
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

func TestBuildSummaryQueryAndResetLibraryProbesQuery(t *testing.T) {
	allSQL, allArgs := buildSummaryQuery(0)
	if len(allArgs) != 0 {
		t.Fatalf("buildSummaryQuery(0) args = %v, want empty", allArgs)
	}
	if !strings.Contains(allSQL, "active_items AS MATERIALIZED") ||
		!strings.Contains(allSQL, "active_ext AS MATERIALIZED") ||
		!strings.Contains(allSQL, "probe_source IN ('failed', 'pending')") ||
		!strings.Contains(allSQL, "LEFT JOIN playable_segments ps ON ps.asset_id = ma.id") {
		t.Fatalf("buildSummaryQuery(0) missing expected consolidated clauses:\n%s", allSQL)
	}
	if strings.Contains(allSQL, "$1") {
		t.Fatalf("buildSummaryQuery(0) must not reference $1:\n%s", allSQL)
	}

	libSQL, libArgs := buildSummaryQuery(7)
	if len(libArgs) != 1 || libArgs[0] != int64(7) {
		t.Fatalf("buildSummaryQuery(7) args = %v, want [7]", libArgs)
	}
	if !strings.Contains(libSQL, "ci.library_id = $1") || !strings.Contains(libSQL, "ma.library_id = $1") {
		t.Fatalf("buildSummaryQuery(7) missing library_id predicate:\n%s", libSQL)
	}

	for _, scope := range []string{ReprobeScopePending, ReprobeScopeFailed, ReprobeScopeAll} {
		q0, args0 := buildResetLibraryProbesQuery(scope, 3, 0, 100)
		if len(args0) != 2 || args0[0] != int64(3) || args0[1] != 100 {
			t.Fatalf("scope=%s after=0 args=%v", scope, args0)
		}
		if strings.Contains(q0, "AND id >") || !strings.Contains(q0, "LIMIT $2") {
			t.Fatalf("scope=%s after=0 unexpected SQL:\n%s", scope, q0)
		}

		q1, args1 := buildResetLibraryProbesQuery(scope, 3, 42, 100)
		if len(args1) != 3 || args1[0] != int64(3) || args1[1] != int64(42) || args1[2] != 100 {
			t.Fatalf("scope=%s after=42 args=%v", scope, args1)
		}
		if !strings.Contains(q1, "AND id > $2") || !strings.Contains(q1, "LIMIT $3") {
			t.Fatalf("scope=%s after=42 unexpected SQL:\n%s", scope, q1)
		}
	}
}

func TestPG17DiagnosticsSummaryDuplicatesAndCursorReprobe(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	store := NewDiagnosticsStore(pool)

	pgtest.SeedLibrary(t, pool, 1, "Movies", "movie", "/tmp/movies")
	pgtest.SeedLibrary(t, pool, 2, "TV", "tv", "/tmp/tv")
	pgtest.SeedLibrary(t, pool, 3, "Deleted", "movie", "/tmp/deleted")
	if _, err := pool.Exec(ctx, `UPDATE libraries SET deleted_at = NOW() WHERE id = 3`); err != nil {
		t.Fatalf("soft-delete library 3: %v", err)
	}

	// Library 1 items:
	// - 101, 102: ext_id dup (tmdb:555) AND same title+year -> counts as 1 duplicate group (ext_dups subsumes title_year).
	//   101 has poster; 102 missing poster.
	// - 103, 104: title+year dup ("Heat", 1995), unmatched, missing poster -> counts as 1 title_year duplicate group.
	// - 105: soft-deleted item (must be ignored everywhere).
	// - 106: season without external_id and without poster (excluded from unmatched and missing_artwork).
	pgtest.SeedItem(t, pool, 101, 1, "movie", "Dune")
	pgtest.SeedItem(t, pool, 102, 1, "movie", "  dune ")
	pgtest.SeedItem(t, pool, 103, 1, "movie", "Heat")
	pgtest.SeedItem(t, pool, 104, 1, "movie", "heat")
	pgtest.SeedItem(t, pool, 105, 1, "movie", "Deleted Movie")
	pgtest.SeedItem(t, pool, 106, 1, "season", "Season 1")
	// Library 2 item: unmatched movie with poster.
	pgtest.SeedItem(t, pool, 201, 2, "movie", "Solo")
	// Deleted library 3 item: must be ignored.
	pgtest.SeedItem(t, pool, 301, 3, "movie", "Ghost")

	if _, err := pool.Exec(ctx, `
		UPDATE catalog_items SET release_year = 2021, artwork = '{"poster":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}'::jsonb WHERE id = 101;
		UPDATE catalog_items SET release_year = 2021 WHERE id = 102;
		UPDATE catalog_items SET release_year = 1995 WHERE id IN (103, 104);
		UPDATE catalog_items SET deleted_at = NOW() WHERE id = 105;
		UPDATE catalog_items SET artwork = '{"poster":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}'::jsonb WHERE id = 201;
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id) VALUES
			(101, 'tmdb', '555'),
			(102, 'tmdb', '555');
	`); err != nil {
		t.Fatalf("seed item metadata: %v", err)
	}

	// Media assets in Library 1:
	// - 1001: active, rust, linked to version
	// - 1002: active, failed, linked to version
	// - 1003: active, pending, orphan (no playable_segments)
	// - 1004: missing, failed, orphan (counts as missing + orphan, NOT probe_failed)
	// - 1005: active, rust, linked to version (5th asset to exercise cursor pagination)
	// Media asset in Library 2:
	// - 2001: active, failed, orphan
	// Media asset in deleted Library 3:
	// - 3001: active, failed, orphan (must be ignored)
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_assets (id, library_id, rel_path, file_size, mtime_ns, status, probe_source) VALUES
			(1001, 1, 'dune1.mkv', 100, 1, 'active', 'rust'),
			(1002, 1, 'dune2.mkv', 100, 1, 'active', 'failed'),
			(1003, 1, 'heat1.mkv', 100, 1, 'active', 'pending'),
			(1004, 1, 'heat2.mkv', 100, 1, 'missing', 'failed'),
			(1005, 1, 'extra.mkv', 100, 1, 'active', 'rust'),
			(2001, 2, 'solo.mkv',  100, 1, 'active', 'failed'),
			(3001, 3, 'ghost.mkv', 100, 1, 'active', 'failed');
		INSERT INTO media_versions (id, item_id, label, is_default) VALUES
			(501, 101, 'default', true),
			(502, 102, 'default', true),
			(503, 103, 'default', true);
		INSERT INTO playable_segments (version_id, part_index, asset_id) VALUES
			(501, 0, 1001),
			(502, 0, 1002),
			(503, 0, 1005);
	`); err != nil {
		t.Fatalf("seed assets: %v", err)
	}

	// 1. Verify library 1 summary counts.
	rep1, err := store.QueryMediaDiagnostics(ctx, MediaDiagnosticsFilter{
		LibraryID: 1,
		Category:  DiagCategoryDuplicates,
		Limit:     1,
		Offset:    0,
		Refresh:   true,
	})
	if err != nil {
		t.Fatalf("QueryMediaDiagnostics(lib=1): %v", err)
	}
	wantLib1 := MediaDiagnosticsSummary{
		UnmatchedItems:      2, // 103, 104 (106 is season, 105 deleted)
		MissingArtworkItems: 3, // 102, 103, 104
		ProbeFailedAssets:   1, // 1002
		ProbePendingAssets:  1, // 1003
		MissingAssets:       1, // 1004
		OrphanAssets:        2, // 1003, 1004
		DuplicateGroups:     2, // tmdb:555 + heat (1995)
	}
	if rep1.Summary != wantLib1 {
		t.Fatalf("lib 1 summary = %+v, want %+v", rep1.Summary, wantLib1)
	}
	if rep1.Total != 2 || len(rep1.Duplicates) != 1 || rep1.Duplicates[0].MatchType != "external_id" {
		t.Fatalf("lib 1 page 0 duplicates = (total=%d, len=%d, %+v), want total=2 len=1 external_id",
			rep1.Total, len(rep1.Duplicates), rep1.Duplicates)
	}

	// 2. Verify duplicates second page + out-of-range offset fallback count + zero-match offset=0.
	repPage2, err := store.QueryMediaDiagnostics(ctx, MediaDiagnosticsFilter{
		LibraryID: 1,
		Category:  DiagCategoryDuplicates,
		Limit:     1,
		Offset:    1,
	})
	if err != nil {
		t.Fatalf("QueryMediaDiagnostics(page 2): %v", err)
	}
	if repPage2.Total != 2 || len(repPage2.Duplicates) != 1 || repPage2.Duplicates[0].MatchType != "title_year" {
		t.Fatalf("lib 1 page 1 duplicates = (total=%d, %+v)", repPage2.Total, repPage2.Duplicates)
	}

	repOutOfRange, err := store.QueryMediaDiagnostics(ctx, MediaDiagnosticsFilter{
		LibraryID: 1,
		Category:  DiagCategoryDuplicates,
		Limit:     5,
		Offset:    10,
	})
	if err != nil {
		t.Fatalf("QueryMediaDiagnostics(out of range): %v", err)
	}
	if repOutOfRange.Total != 2 || len(repOutOfRange.Duplicates) != 0 {
		t.Fatalf("out-of-range duplicates = (total=%d, len=%d), want total=2 len=0",
			repOutOfRange.Total, len(repOutOfRange.Duplicates))
	}

	repEmpty, err := store.QueryMediaDiagnostics(ctx, MediaDiagnosticsFilter{
		LibraryID: 1,
		Category:  DiagCategoryDuplicates,
		Query:     "nonexistent_title_xyz",
		Limit:     5,
		Offset:    0,
	})
	if err != nil {
		t.Fatalf("QueryMediaDiagnostics(empty): %v", err)
	}
	if repEmpty.Total != 0 || len(repEmpty.Duplicates) != 0 {
		t.Fatalf("non-matching duplicates = (total=%d, len=%d), want 0/0", repEmpty.Total, len(repEmpty.Duplicates))
	}

	// 3. Verify server-wide summary (libraryID=0) sums active libraries 1+2 and excludes deleted library 3.
	repAll, err := store.QueryMediaDiagnostics(ctx, MediaDiagnosticsFilter{
		LibraryID: 0,
		Category:  DiagCategoryUnmatched,
		Limit:     10,
		Refresh:   true,
	})
	if err != nil {
		t.Fatalf("QueryMediaDiagnostics(all): %v", err)
	}
	wantAll := MediaDiagnosticsSummary{
		UnmatchedItems:      3, // 103, 104, 201
		MissingArtworkItems: 3, // 102, 103, 104 (201 has poster)
		ProbeFailedAssets:   2, // 1002, 2001
		ProbePendingAssets:  1, // 1003
		MissingAssets:       1, // 1004
		OrphanAssets:        3, // 1003, 1004, 2001
		DuplicateGroups:     2,
	}
	if repAll.Summary != wantAll {
		t.Fatalf("server-wide summary = %+v, want %+v", repAll.Summary, wantAll)
	}

	// 4. Verify ResetLibraryProbesPendingAfter cursor pagination for scope=all.
	if _, err := store.ResetLibraryProbesPendingAfter(ctx, 1, ReprobeScopeAll, -1, 2); !errors.Is(err, ErrInvalidDiagnosticsFilter) {
		t.Fatalf("negative afterAssetID err = %v, want ErrInvalidDiagnosticsFilter", err)
	}

	var seenIDs []int64
	var cursor int64
	for page := range 5 {
		targets, err := store.ResetLibraryProbesPendingAfter(ctx, 1, ReprobeScopeAll, cursor, 2)
		if err != nil {
			t.Fatalf("ResetLibraryProbesPendingAfter(page %d, cursor %d): %v", page, cursor, err)
		}
		var maxID int64
		for _, tgt := range targets {
			seenIDs = append(seenIDs, tgt.AssetID)
			if tgt.AssetID > maxID {
				maxID = tgt.AssetID
			}
		}
		if len(targets) < 2 {
			break
		}
		cursor = maxID
	}
	slices.Sort(seenIDs)
	wantActive := []int64{1001, 1002, 1003, 1005}
	if !slices.Equal(seenIDs, wantActive) {
		t.Fatalf("cursor paginated scope=all reset IDs = %v, want %v", seenIDs, wantActive)
	}
}
