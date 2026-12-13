package diagnostics

import (
	"context"
	"slices"
	"testing"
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
}
