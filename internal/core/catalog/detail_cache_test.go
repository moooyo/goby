package catalog

import (
	"context"
	"sync/atomic"
	"testing"
)

type countingDetailRepo struct {
	calls atomic.Int64
	title atomic.Value
}

func (r *countingDetailRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	return []LibraryView{{ID: 1, Name: "Movies", Kind: "movie"}}, nil
}

func (r *countingDetailRepo) LoadLibraryShard(context.Context, int64) (LibraryShardData, error) {
	t, _ := r.title.Load().(string)
	return LibraryShardData{
		Library: LibraryView{ID: 1, Name: "Movies", Kind: "movie"},
		Items:   []ItemSummary{{ID: 42, LibraryID: 1, Kind: KindMovie, Title: t}},
	}, nil
}

func (r *countingDetailRepo) LoadUserState(context.Context, int64) (map[int64]UserItemSummary, error) {
	return map[int64]UserItemSummary{}, nil
}

func (r *countingDetailRepo) GetItemDetail(_ context.Context, itemID int64) (*ItemDetail, error) {
	r.calls.Add(1)
	t, _ := r.title.Load().(string)
	return &ItemDetail{
		ItemSummary: ItemSummary{
			ID:        itemID,
			LibraryID: 1,
			Kind:      KindMovie,
			Title:     t,
		},
		Overview: "overview-" + t,
	}, nil
}

func (r *countingDetailRepo) QueryLongTail(context.Context, UserAccess, LongTailFilter) ([]ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *countingDetailRepo) QueryLibraryFallback(context.Context, UserAccess, int64, ItemKind, SortField, bool, int, int) ([]ItemSummary, int, error) {
	return nil, 0, nil
}

func TestGetDetailCacheHitAndDeltaInvalidation(t *testing.T) {
	ctx := context.Background()
	repo := &countingDetailRepo{}
	repo.title.Store("Initial")

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	access1 := UserAccess{UserID: 1, AllLibraries: true}
	accessDenied := UserAccess{UserID: 2, AllowedLibraries: map[int64]struct{}{99: {}}}

	// First call loads from repo; subsequent calls hit cache with zero repo calls.
	d1, err := svc.GetDetail(ctx, access1, 42)
	if err != nil || d1.Title != "Initial" {
		t.Fatalf("first GetDetail: %+v err=%v", d1, err)
	}
	for i := 0; i < 10; i++ {
		d, err := svc.GetDetail(ctx, access1, 42)
		if err != nil || d.Title != "Initial" {
			t.Fatalf("cached GetDetail #%d: %+v err=%v", i, d, err)
		}
	}
	if got := repo.calls.Load(); got != 1 {
		t.Fatalf("expected 1 repo call with warm detail cache, got %d", got)
	}

	// Cached entries must still enforce per-user RBAC.
	if _, err := svc.GetDetail(ctx, accessDenied, 42); err != ErrForbidden {
		t.Fatalf("expected ErrForbidden for unauthorized user on cached detail, got %v", err)
	}

	// Playstate writes must reflect immediately even when ItemDetail is cached.
	svc.ApplyPlaystate(1, 42, UserItemSummary{PositionMS: 12345})
	dPlay, err := svc.GetDetail(ctx, access1, 42)
	if err != nil || dPlay.UserState.PositionMS != 12345 {
		t.Fatalf("expected live playstate overlay on cached detail, got %+v err=%v", dPlay, err)
	}

	// Single-item invalidation forces fresh reload.
	repo.title.Store("UpdatedItem")
	svc.InvalidateDetail(42)
	d2, err := svc.GetDetail(ctx, access1, 42)
	if err != nil || d2.Title != "UpdatedItem" {
		t.Fatalf("expected fresh detail after InvalidateDetail, got %+v err=%v", d2, err)
	}
	if got := repo.calls.Load(); got != 2 {
		t.Fatalf("expected 2 repo calls after InvalidateDetail, got %d", got)
	}

	// Library refresh invalidates all cached details for that library.
	repo.title.Store("RefreshedLib")
	if err := svc.RefreshLibrary(ctx, 1); err != nil {
		t.Fatalf("RefreshLibrary: %v", err)
	}
	d3, err := svc.GetDetail(ctx, access1, 42)
	if err != nil || d3.Title != "RefreshedLib" {
		t.Fatalf("expected fresh detail after RefreshLibrary, got %+v err=%v", d3, err)
	}
	if got := repo.calls.Load(); got != 3 {
		t.Fatalf("expected 3 repo calls after RefreshLibrary, got %d", got)
	}
}
