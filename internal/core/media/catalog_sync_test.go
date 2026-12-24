package media

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/platform/storage"
)

type spyAssetInvalidator struct {
	mu       sync.Mutex
	assets   []int64
	libs     []int64
	allCount int
}

func (s *spyAssetInvalidator) ResolveAsset(context.Context, int64) (AssetMeta, storage.Backend, error) {
	return AssetMeta{}, nil, ErrAssetNotFound
}

func (s *spyAssetInvalidator) InvalidateAsset(assetID int64) {
	s.mu.Lock()
	s.assets = append(s.assets, assetID)
	s.mu.Unlock()
}

func (s *spyAssetInvalidator) InvalidateLibrary(libraryID int64) {
	s.mu.Lock()
	s.libs = append(s.libs, libraryID)
	s.mu.Unlock()
}

func (s *spyAssetInvalidator) InvalidateAll() {
	s.mu.Lock()
	s.allCount++
	s.mu.Unlock()
}

type spyCatalogRepo struct {
	catalog.UnimplementedRepository
	mu           sync.Mutex
	listLibCalls int
}

func (r *spyCatalogRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	r.mu.Lock()
	r.listLibCalls++
	r.mu.Unlock()
	return []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie}}, nil
}

func (r *spyCatalogRepo) GetItemDetail(context.Context, int64) (*catalog.ItemDetail, error) {
	return nil, catalog.ErrNotFound
}

func TestApplyCatalogProjectionAssetOnlyAndInitialCatchUpSuppression(t *testing.T) {
	ctx := context.Background()
	repo := &spyCatalogRepo{}
	catSvc := catalog.NewService(repo)
	assetSpy := &spyAssetInvalidator{}

	var projected []catalog.CatalogProjectionBatch
	cfg := CatalogSyncConfig{
		NodeID:        "node-proj-test",
		Catalog:       catSvc,
		AssetResolver: assetSpy,
		OnProjected: func(b catalog.CatalogProjectionBatch) {
			projected = append(projected, b)
		},
	}

	// 1. Live asset-only batch must invalidate AssetCache surgically without
	//    calling RefreshLibrary, and must invoke OnProjected strictly afterward.
	ApplyCatalogProjection(ctx, cfg, catalog.CatalogProjectionBatch{
		AssetIDs: []int64{777},
		Libraries: []catalog.LibraryProjectionDelta{
			{
				LibraryID:        1,
				InvalidatedItems: []int64{42},
				AssetIDs:         []int64{777},
				AssetOnly:        true,
			},
		},
	})
	if !slices.Equal(assetSpy.assets, []int64{777}) {
		t.Fatalf("invalidated assets = %v, want [777]", assetSpy.assets)
	}
	if len(assetSpy.libs) != 0 || assetSpy.allCount != 0 {
		t.Fatalf("asset-only batch unexpectedly invalidated library/all: libs=%v all=%d", assetSpy.libs, assetSpy.allCount)
	}
	if repo.listLibCalls != 0 {
		t.Fatalf("asset-only batch must not call RefreshLibrary/ListLibraries, got %d", repo.listLibCalls)
	}
	if len(projected) != 1 {
		t.Fatalf("expected 1 OnProjected notification, got %d", len(projected))
	}

	// 2. InitialCatchUp batch must suppress OnProjected to prevent cold-start SSE storms.
	ApplyCatalogProjection(ctx, cfg, catalog.CatalogProjectionBatch{
		InitialCatchUp: true,
		AssetIDs:       []int64{888},
		Libraries: []catalog.LibraryProjectionDelta{
			{LibraryID: 1, AssetIDs: []int64{888}, AssetOnly: true},
		},
	})
	if len(projected) != 1 {
		t.Fatalf("InitialCatchUp must suppress OnProjected, got %d calls", len(projected))
	}
}

func TestCatalogProjectorAppliesDeltasAndSearchHook(t *testing.T) {
	ctx := context.Background()
	repo := &spyCatalogRepo{}
	catSvc := catalog.NewService(repo)
	assetSpy := &spyAssetInvalidator{}
	projectedCount := 0
	var searchDeltas []catalog.CatalogDelta

	projector := NewCatalogProjector(CatalogSyncConfig{
		NodeID:        "node-single",
		Catalog:       catSvc,
		AssetResolver: assetSpy,
		OnProjected: func(catalog.CatalogProjectionBatch) {
			projectedCount++
		},
		OnSearchDelta: func(d catalog.CatalogDelta) {
			searchDeltas = append(searchDeltas, d)
		},
	})

	// Asset-only delta invalidates asset cache + notifies projected, but skips search syncer.
	projector.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
		LibraryID: 1,
		AssetIDs:  []int64{55},
		AssetOnly: true,
		Reason:    "rust_probe",
	})
	if len(assetSpy.assets) != 1 || assetSpy.assets[0] != 55 || projectedCount != 1 {
		t.Fatalf("CatalogProjector did not apply asset-only delta; assets=%v projected=%d", assetSpy.assets, projectedCount)
	}
	if len(searchDeltas) != 0 {
		t.Fatalf("asset-only delta must not trigger OnSearchDelta, got %+v", searchDeltas)
	}

	// Non-asset-only metadata scrape delta forwards to OnSearchDelta without
	// wiping the entire library's PGAssetResolver cache.
	projector.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
		LibraryID: 1,
		ItemIDs:   []int64{101},
		Upserted:  1,
		Reason:    "metadata_scrape",
	})
	if len(searchDeltas) != 1 || !slices.Equal(searchDeltas[0].ItemIDs, []int64{101}) {
		t.Fatalf("expected 1 search delta for item 101, got %+v", searchDeltas)
	}
	if len(assetSpy.libs) != 0 || assetSpy.allCount != 0 {
		t.Fatalf("metadata_scrape delta must not wipe library asset cache: libs=%v all=%d", assetSpy.libs, assetSpy.allCount)
	}
}

func TestApplyCatalogProjectionPreservesAssetCacheOnPureMetadataEdits(t *testing.T) {
	ctx := context.Background()
	repo := &spyCatalogRepo{}
	catSvc := catalog.NewService(repo)
	assetSpy := &spyAssetInvalidator{}
	projector := NewCatalogProjector(CatalogSyncConfig{
		NodeID:        "node-meta-test",
		Catalog:       catSvc,
		AssetResolver: assetSpy,
	})

	// Pure metadata/curation item deltas must NOT wipe the library from PGAssetResolver.
	noWipeDeltas := []catalog.CatalogDelta{
		{LibraryID: 1, ItemIDs: []int64{10}, Reason: "scrape"},
		{LibraryID: 1, ItemIDs: []int64{11}, Reason: "manual_update"},
		{LibraryID: 1, ItemIDs: []int64{12}, Reason: "sidecar"},
		{LibraryID: 1, ItemIDs: []int64{13}, Reason: "artwork_upload"},
		{LibraryID: 1, ItemIDs: []int64{14}, Reason: "reidentify"},
		{LibraryID: 1, ItemIDs: []int64{15}, Reason: "edition"},
		{LibraryID: 1, ItemIDs: []int64{16}, AssetOnly: true, Reason: "manual_marker"},
	}
	for _, d := range noWipeDeltas {
		projector.NotifyCatalogChanged(ctx, d)
	}
	if len(assetSpy.libs) != 0 || assetSpy.allCount != 0 {
		t.Fatalf("pure metadata/curation deltas unexpectedly wiped asset cache: libs=%v all=%d", assetSpy.libs, assetSpy.allCount)
	}

	// Structural, scan, relocation, missing-asset, library deletion, and subtitle upload
	// deltas MUST still invalidate the library in PGAssetResolver.
	wipeCases := []struct {
		name  string
		delta catalog.CatalogDelta
	}{
		{name: "library_wide_scan", delta: catalog.CatalogDelta{LibraryID: 2, Upserted: 50}},
		{name: "small_scan_relocation", delta: catalog.CatalogDelta{LibraryID: 3, ItemIDs: []int64{20}}},
		{name: "missing_sweep", delta: catalog.CatalogDelta{LibraryID: 4, ItemIDs: []int64{21}, MarkedMissing: 1, Reason: "scrape"}},
		{name: "library_deleted", delta: catalog.CatalogDelta{LibraryID: 5, Deleted: true}},
		{name: "library_reindexed", delta: catalog.CatalogDelta{LibraryID: 6, ItemIDs: []int64{22}, Reindexed: true, Reason: "scrape"}},
		{name: "subtitle_upload", delta: catalog.CatalogDelta{LibraryID: 7, ItemIDs: []int64{23}, AssetOnly: true, Reason: "upload_subtitle"}},
		{name: "item_merge", delta: catalog.CatalogDelta{LibraryID: 8, ItemIDs: []int64{24}, DeletedItemIDs: []int64{25}}},
	}
	wantLibs := make([]int64, 0, len(wipeCases))
	for _, tc := range wipeCases {
		projector.NotifyCatalogChanged(ctx, tc.delta)
		wantLibs = append(wantLibs, tc.delta.LibraryID)
	}
	if !slices.Equal(assetSpy.libs, wantLibs) {
		t.Fatalf("invalidated libraries = %v, want %v", assetSpy.libs, wantLibs)
	}
}
