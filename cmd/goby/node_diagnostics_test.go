package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/diagnostics"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

type fakeDiagnosticsStore struct {
	report          diagnostics.MediaDiagnosticsReport
	queryErr        error
	resetAsset      diagnostics.AssetReprobeTarget
	resetAssetErr   error
	resetLibTargets []diagnostics.AssetReprobeTarget
	resetLibErr     error
	rescrapeTarget  diagnostics.ItemRescrapeTarget
	rescrapeErr     error
}

func (f *fakeDiagnosticsStore) QueryMediaDiagnostics(_ context.Context, _ diagnostics.MediaDiagnosticsFilter) (diagnostics.MediaDiagnosticsReport, error) {
	return f.report, f.queryErr
}

func (f *fakeDiagnosticsStore) GetAssetAnalysisTarget(_ context.Context, assetID int64) (diagnostics.AssetReprobeTarget, error) {
	if assetID != f.resetAsset.AssetID {
		return diagnostics.AssetReprobeTarget{}, catalog.ErrNotFound
	}
	return f.resetAsset, nil
}

func (f *fakeDiagnosticsStore) ResetAssetProbePending(_ context.Context, _ int64) (diagnostics.AssetReprobeTarget, error) {
	return f.resetAsset, f.resetAssetErr
}

func (f *fakeDiagnosticsStore) ResetLibraryProbesPending(_ context.Context, _ int64, _ string, _ int) ([]diagnostics.AssetReprobeTarget, error) {
	return f.resetLibTargets, f.resetLibErr
}

func (f *fakeDiagnosticsStore) GetItemRescrapeTarget(_ context.Context, _ int64) (diagnostics.ItemRescrapeTarget, error) {
	return f.rescrapeTarget, f.rescrapeErr
}

type diagTrackingAssetResolver struct {
	mu          sync.Mutex
	invalidated []int64
}

func (r *diagTrackingAssetResolver) ResolveAsset(_ context.Context, _ int64) (mediaplane.AssetMeta, storage.Backend, error) {
	return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
}

func (r *diagTrackingAssetResolver) InvalidateAsset(assetID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.invalidated = append(r.invalidated, assetID)
}

func TestNewNodeMediaDiagnosticsAdapterNilPools(t *testing.T) {
	got := adminapi.NewMediaDiagnosticsAdmin(nil, nil, nil, nil)
	if got != nil {
		t.Fatalf("expected untyped nil interface when store is nil, got %#v", got)
	}
}

func TestNodeAnalysisRequestIsRevisionScoped(t *testing.T) {
	ctx := context.Background()
	q := jobs.NewPGQueue(pgtest.Open(t))
	runner := jobs.NewRunner(q, jobs.RunnerConfig{NodeID: "analysis-test-node"})
	store := &fakeDiagnosticsStore{resetAsset: diagnostics.AssetReprobeTarget{AssetID: 55, LibraryID: 2, MediaRevision: 3}}
	adapter := adminapi.NewMediaDiagnosticsAdmin(store, runner, nil, nil)
	first, err := adapter.AnalyzeAsset(ctx, 55)
	if err != nil || !first.Enqueued {
		t.Fatalf("first analysis: %+v, %v", first, err)
	}
	second, err := adapter.AnalyzeAsset(ctx, 55)
	if err != nil || second.Enqueued {
		t.Fatalf("duplicate analysis: %+v, %v", second, err)
	}
	store.resetAsset.MediaRevision++
	third, err := adapter.AnalyzeAsset(ctx, 55)
	if err != nil || !third.Enqueued || third.JobID == first.JobID {
		t.Fatalf("new revision analysis: %+v, %v", third, err)
	}
	queued, err := q.ListRecent(ctx, 20, jobs.StateQueued, jobs.KindMediaAnalysis)
	if err != nil || len(queued) != 2 {
		t.Fatalf("queued analyses = %d, %v", len(queued), err)
	}
	for _, j := range queued {
		var p media.AnalysisPayload
		if err := json.Unmarshal(j.Payload, &p); err != nil || p.AssetID != 55 || p.RelPath != "" || p.LibraryID != 0 || p.MediaRevision < 3 || p.MediaRevision > 4 {
			t.Fatalf("invalid analysis payload: %+v, %v", p, err)
		}
	}
}

func TestNodeMediaDiagnosticsAdapterActions(t *testing.T) {
	ctx := context.Background()
	q := jobs.NewPGQueue(pgtest.Open(t))
	runner := jobs.NewRunner(q, jobs.RunnerConfig{NodeID: "diag-test-node"})
	resolver := &diagTrackingAssetResolver{}

	var deltaEvents []catalog.CatalogDelta
	var deltaMu sync.Mutex
	notifier := catalog.CatalogNotifierFunc(func(_ context.Context, d catalog.CatalogDelta) {
		deltaMu.Lock()
		deltaEvents = append(deltaEvents, d)
		deltaMu.Unlock()
	})

	store := &fakeDiagnosticsStore{
		resetAsset: diagnostics.AssetReprobeTarget{
			AssetID:       55,
			LibraryID:     2,
			RelPath:       "Movies/Blade.mkv",
			MediaRevision: 3,
		},
		resetLibTargets: []diagnostics.AssetReprobeTarget{
			{AssetID: 61, LibraryID: 2, RelPath: "Movies/A.mkv", MediaRevision: 1},
			{AssetID: 62, LibraryID: 2, RelPath: "Movies/B.mkv", MediaRevision: 2},
		},
		rescrapeTarget: diagnostics.ItemRescrapeTarget{
			ItemID:       88,
			LibraryID:    2,
			Kind:         ingest.ItemKindSeries,
			CanonicalKey: "series:dark",
			Title:        "Dark",
			ReleaseYear:  2017,
			RelPath:      "TV/Dark/Season 01/S01E01.mkv",
		},
	}

	adapter := adminapi.NewMediaDiagnosticsAdmin(store, runner, resolver.InvalidateAsset, notifier)

	// 1. ReprobeAsset resets probe, invalidates cache, publishes delta, enqueues build_media_index.
	aResp, err := adapter.ReprobeAsset(ctx, 55)
	if err != nil {
		t.Fatalf("ReprobeAsset: %v", err)
	}
	if aResp.AssetID != 55 || !aResp.Enqueued || aResp.Kind != jobs.KindProbeMedia || aResp.JobID <= 0 {
		t.Fatalf("unexpected ReprobeAsset response: %+v", aResp)
	}

	// Second call while queued deduplicates cleanly.
	aRespDup, err := adapter.ReprobeAsset(ctx, 55)
	if err != nil {
		t.Fatalf("ReprobeAsset duplicate: %v", err)
	}
	if aRespDup.Enqueued {
		t.Fatalf("expected duplicate queued reprobe to report Enqueued=false")
	}

	// 2. ReprobeLibrary invalidates and enqueues each target.
	lResp, err := adapter.ReprobeLibrary(ctx, 2, "failed", 500)
	if err != nil {
		t.Fatalf("ReprobeLibrary: %v", err)
	}
	if lResp.MatchedAssets != 2 || lResp.JobsEnqueued != 2 || lResp.Kind != jobs.KindProbeMedia {
		t.Fatalf("unexpected ReprobeLibrary response: %+v", lResp)
	}

	// 3. RescrapeItem enqueues pure online metadata_scrape (zero media storage access) with SeriesTitle set.
	rResp, err := adapter.RescrapeItem(ctx, 88)
	if err != nil {
		t.Fatalf("RescrapeItem: %v", err)
	}
	if rResp.ItemID != 88 || !rResp.Enqueued || rResp.Kind != jobs.KindMetadataScrape {
		t.Fatalf("unexpected RescrapeItem response: %+v", rResp)
	}

	// 3b. ReimportItemSidecars explicitly enqueues sidecar_import with SidecarHintsKnown=false and SidecarOnly=true.
	scResp, err := adapter.ReimportItemSidecars(ctx, 88)
	if err != nil {
		t.Fatalf("ReimportItemSidecars: %v", err)
	}
	if scResp.ItemID != 88 || !scResp.Enqueued || scResp.Kind != jobs.KindSidecarImport {
		t.Fatalf("unexpected ReimportItemSidecars response: %+v", scResp)
	}

	queued, err := q.ListRecent(ctx, 20, jobs.StateQueued, "")
	if err != nil {
		t.Fatalf("ListRecent: %v", err)
	}
	if len(queued) != 5 {
		t.Fatalf("expected 5 queued jobs (3 build_media_index + 1 metadata_scrape + 1 sidecar_import), got %d", len(queued))
	}

	foundRescrape := false
	foundSidecar := false
	foundAsset55 := false
	for _, j := range queued {
		switch j.Kind {
		case jobs.KindMetadataScrape:
			var p ingest.MetadataImportPayload
			if err := json.Unmarshal(j.Payload, &p); err != nil {
				t.Fatalf("unmarshal metadata_scrape payload: %v", err)
			}
			if p.ItemID == 88 && p.SidecarHintsKnown && p.SeriesTitle == "Dark" && p.ReleaseYear == 2017 && p.RelPath == "TV/Dark/Season 01/S01E01.mkv" {
				foundRescrape = true
			}
		case jobs.KindSidecarImport:
			var p ingest.MetadataImportPayload
			if err := json.Unmarshal(j.Payload, &p); err != nil {
				t.Fatalf("unmarshal sidecar_import payload: %v", err)
			}
			if p.ItemID == 88 && !p.SidecarHintsKnown && p.SidecarOnly && p.SeriesTitle == "Dark" && p.RelPath == "TV/Dark/Season 01/S01E01.mkv" {
				foundSidecar = true
			}
		case jobs.KindProbeMedia:
			var p ingest.ProbeMediaPayload
			if err := json.Unmarshal(j.Payload, &p); err != nil {
				t.Fatalf("unmarshal build_media_index payload: %v", err)
			}
			if p.AssetID == 55 && p.LibraryID == 2 && p.RelPath == "Movies/Blade.mkv" && p.MediaRevision == 3 {
				foundAsset55 = true
			}
		}
	}
	if !foundRescrape {
		t.Fatalf("did not find expected metadata_scrape payload in queued jobs")
	}
	if !foundSidecar {
		t.Fatalf("did not find expected sidecar_import payload in queued jobs")
	}
	if !foundAsset55 {
		t.Fatalf("did not find expected build_media_index payload for asset 55")
	}

	resolver.mu.Lock()
	invCount := len(resolver.invalidated)
	resolver.mu.Unlock()
	if invCount < 3 {
		t.Fatalf("expected resolver invalidations for assets 55, 61, 62; got %d", invCount)
	}

	deltaMu.Lock()
	evCount := len(deltaEvents)
	deltaMu.Unlock()
	if evCount < 2 {
		t.Fatalf("expected catalog delta events for asset/library reprobe, got %d", evCount)
	}

	// 4. Not-found error mapping.
	store.resetAssetErr = catalog.ErrNotFound
	if _, err := adapter.ReprobeAsset(ctx, 999); !errors.Is(err, adminapi.ErrDiagnosticTargetNotFound) {
		t.Fatalf("expected ErrDiagnosticTargetNotFound, got %v", err)
	}
	store.resetLibErr = catalog.ErrNotFound
	if _, err := adapter.ReprobeLibrary(ctx, 999, "failed", 10); !errors.Is(err, adminapi.ErrDiagnosticTargetNotFound) {
		t.Fatalf("expected ErrDiagnosticTargetNotFound, got %v", err)
	}
	// Empty rel_path rejects local sidecar re-import cleanly.
	origRelPath := store.rescrapeTarget.RelPath
	store.rescrapeTarget.RelPath = ""
	if _, err := adapter.ReimportItemSidecars(ctx, 88); !errors.Is(err, adminapi.ErrInvalidMediaDiagnosticsRequest) {
		t.Fatalf("expected ErrInvalidMediaDiagnosticsRequest for empty rel_path, got %v", err)
	}
	store.rescrapeTarget.RelPath = origRelPath

	store.rescrapeErr = catalog.ErrNotFound
	if _, err := adapter.RescrapeItem(ctx, 999); !errors.Is(err, adminapi.ErrDiagnosticTargetNotFound) {
		t.Fatalf("expected ErrDiagnosticTargetNotFound, got %v", err)
	}
	if _, err := adapter.ReimportItemSidecars(ctx, 999); !errors.Is(err, adminapi.ErrDiagnosticTargetNotFound) {
		t.Fatalf("expected ErrDiagnosticTargetNotFound for ReimportItemSidecars, got %v", err)
	}

	// 5. QueryMediaDiagnostics report conversion preserves summary and slices.
	now := time.Now().UTC()
	store.report = diagnostics.MediaDiagnosticsReport{
		Summary:  diagnostics.MediaDiagnosticsSummary{UnmatchedItems: 2, DuplicateGroups: 1},
		Category: diagnostics.DiagCategoryUnmatched,
		Total:    1,
		Limit:    50,
		Offset:   0,
		Items: []diagnostics.MediaDiagnosticEntry{
			{ItemID: 1, LibraryID: 2, LibraryName: "Movies", Title: "Unknown", Issues: []string{"unmatched"}, UpdatedAt: now},
		},
		Duplicates: []diagnostics.MediaDuplicateGroup{
			{
				MatchType:   "title_year",
				MatchKey:    "heat (1995)",
				LibraryID:   2,
				LibraryName: "Movies",
				Kind:        "movie",
				Items:       []diagnostics.MediaDuplicateItem{{ItemID: 10, Title: "Heat", ReleaseYear: 1995, VersionCount: 1, AssetCount: 1}},
			},
		},
	}
	rep, err := adapter.QueryMediaDiagnostics(ctx, adminapi.MediaDiagnosticsFilter{Category: "unmatched", Limit: 50})
	if err != nil {
		t.Fatalf("QueryMediaDiagnostics: %v", err)
	}
	if rep.Summary.UnmatchedItems != 2 || len(rep.Items) != 1 || len(rep.Duplicates) != 1 || len(rep.Duplicates[0].Items) != 1 {
		t.Fatalf("unexpected converted report: %+v", rep)
	}
}
