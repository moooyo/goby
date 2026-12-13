package media

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/platform/bus"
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

func (r *spyCatalogRepo) QueryLongTail(context.Context, catalog.UserAccess, catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *spyCatalogRepo) QueryLibraryFallback(context.Context, catalog.UserAccess, int64, catalog.ItemKind, catalog.SortField, bool, int, int) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func TestApplyCatalogProjectionAssetOnlyAndInitialCatchUpSuppression(t *testing.T) {
	ctx := context.Background()
	repo := &spyCatalogRepo{}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), repo)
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

	// 1. Live asset-only op=5 batch must invalidate AssetCache surgically without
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

	// 2. InitialCatchUp batch must suppress OnProjected to prevent cold-start WS storms.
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

func TestSubscribeCatalogSyncOutboxDrivenIgnoresDirectWakeups(t *testing.T) {
	ctx := context.Background()
	evBus := bus.NewMemoryBus("node-outbox-driven")
	defer func() { _ = evBus.Close() }()

	repo := &spyCatalogRepo{}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), repo)
	assetSpy := &spyAssetInvalidator{}
	projectedCount := 0

	unsub := SubscribeCatalogSync(CatalogSyncConfig{
		NodeID:        "node-outbox-driven",
		EventBus:      evBus,
		Catalog:       catSvc,
		AssetResolver: assetSpy,
		OutboxDriven:  true,
		OnProjected: func(catalog.CatalogProjectionBatch) {
			projectedCount++
		},
	})
	defer unsub()

	if err := evBus.Publish(ctx, bus.TopicCatalogWakeup, map[string]any{
		"library_id": 1,
		"asset_id":   55,
		"asset_only": true,
	}); err != nil {
		t.Fatalf("Publish wakeup: %v", err)
	}
	if len(assetSpy.assets) != 0 || projectedCount != 0 {
		t.Fatalf("OutboxDriven sync must ignore direct TopicCatalogWakeup bus events; assets=%v projected=%d", assetSpy.assets, projectedCount)
	}
}
