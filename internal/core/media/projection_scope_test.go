package media

import (
	"context"
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
)

type scopedHomeRepo struct {
	spyCatalogRepo
	loads int
}

func (r *scopedHomeRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return []catalog.LibraryView{{ID: 1}, {ID: 2}}, nil
}

func (r *scopedHomeRepo) QueryHome(_ context.Context, _ catalog.UserAccess, _ []int64, _ int) ([]catalog.ItemSummary, []catalog.ItemSummary, []catalog.ItemSummary, error) {
	r.loads++
	return nil, nil, nil, nil
}

func TestProjectionOnlyInvalidatesAffectedHomes(t *testing.T) {
	repo := &scopedHomeRepo{}
	s := catalog.NewService(repo)
	notify := 0
	cfg := CatalogSyncConfig{Catalog: s, OnProjected: func(catalog.CatalogProjectionBatch) { notify++ }}
	read := func(want int) {
		t.Helper()
		for _, access := range []catalog.UserAccess{{UserID: 1, AllowedLibraries: map[int64]struct{}{1: {}}}, {UserID: 2, AllowedLibraries: map[int64]struct{}{2: {}}}, {UserID: 3, AllLibraries: true}} {
			if _, err := s.Home(t.Context(), access, 12); err != nil {
				t.Fatal(err)
			}
		}
		if repo.loads != want {
			t.Fatalf("home loads=%d, want %d", repo.loads, want)
		}
	}
	read(3)
	read(3)
	ApplyCatalogProjection(t.Context(), cfg, catalog.CatalogProjectionBatch{CacheOnly: true, Libraries: []catalog.LibraryProjectionDelta{{LibraryID: 1, UpsertedItemIDs: []int64{9, 10}, DeletedItemIDs: []int64{11}, InvalidatedItems: []int64{9, 12}}}})
	read(5)
	if notify != 0 {
		t.Fatal("cache invalidation announced an uncommitted search change")
	}
	ApplyCatalogProjection(t.Context(), cfg, catalog.CatalogProjectionBatch{Libraries: []catalog.LibraryProjectionDelta{{LibraryID: 2, InvalidatedItems: []int64{22}, AssetOnly: true}}})
	read(5)
	if notify != 1 {
		t.Fatal("committed projection did not notify")
	}
	ApplyCatalogProjection(t.Context(), cfg, catalog.CatalogProjectionBatch{Libraries: []catalog.LibraryProjectionDelta{{LibraryID: 2, UpsertedItemIDs: []int64{22}}}})
	read(7)
	if notify != 2 {
		t.Fatal("committed library 2 projection did not notify")
	}
	ApplyCatalogProjection(t.Context(), cfg, catalog.CatalogProjectionBatch{Libraries: []catalog.LibraryProjectionDelta{{LibraryID: 1, Reindexed: true, UpsertedItemIDs: []int64{9}}}})
	read(9)
	ApplyCatalogProjection(t.Context(), cfg, catalog.CatalogProjectionBatch{Libraries: []catalog.LibraryProjectionDelta{{UpsertedItemIDs: []int64{9}}}})
	read(12)
	ApplyCatalogProjection(t.Context(), cfg, catalog.CatalogProjectionBatch{FullReset: true})
	read(15)
}

func BenchmarkProjectionItemBurst(b *testing.B) {
	cfg := CatalogSyncConfig{Catalog: catalog.NewService(&scopedHomeRepo{})}
	ids := make([]int64, 4096)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	batch := catalog.CatalogProjectionBatch{Libraries: []catalog.LibraryProjectionDelta{{LibraryID: 1, UpsertedItemIDs: ids, InvalidatedItems: ids[:128]}}}
	b.ReportAllocs()
	for b.Loop() {
		ApplyCatalogProjection(b.Context(), cfg, batch)
	}
}
