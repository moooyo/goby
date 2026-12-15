package main

import (
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/playstate"
)

func TestPlaystateCatalogOverlayAdapterZeroAllocAndParity(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	psSvc := playstate.NewService(playstate.NewMemoryStore(), playstate.Config{
		NodeID: "adapter-test",
		Now:    func() time.Time { return now },
	})
	adapter := newPlaystateOverlayAdapter(psSvc)
	var ov catalog.LivePlaystateOverlay = adapter

	psSvc.ApplyOverlayState(7, 101, playstate.OverlayState{
		Watched:        true,
		Favorite:       true,
		PlayCount:      2,
		PositionMS:     0,
		LastPlayedUnix: 10_000,
	})
	psSvc.ApplyOverlayProgress(7, 102, 45_000, 12_000)

	// Point overlay must be 0 allocs and preserve stale ordering.
	var dst catalog.UserItemSummary
	if !ov.OverlayItem(7, 101, &dst) || !dst.Watched || !dst.Favorite || dst.PlayCount != 2 {
		t.Fatalf("OverlayItem(101) = %+v", dst)
	}
	pointAllocs := testing.AllocsPerRun(100, func() {
		ov.OverlayItem(7, 102, &dst)
	})
	if pointAllocs != 0 {
		t.Fatalf("expected 0 allocs for OverlayItem through adapter, got %v", pointAllocs)
	}

	// Page overlay (24 items) through the catalog.LivePlaystateOverlay interface must be 0 allocs
	// and preserve container rollup fields.
	page := make([]catalog.ItemSummary, 24)
	for i := range page {
		page[i].ID = int64(101 + i)
	}
	page[0].Kind = catalog.KindSeries
	page[0].UserState = catalog.UserItemSummary{UnplayedCount: 3, PlayedPercent: 70}

	ov.OverlayItems(7, page)
	if !page[0].UserState.Favorite || !page[0].UserState.Watched || page[0].UserState.UnplayedCount != 3 || page[0].UserState.PlayedPercent != 70 {
		t.Fatalf("container overlay mismatch: %+v", page[0].UserState)
	}
	if page[1].UserState.PositionMS != 45_000 || page[1].UserState.LastPlayedUnix != 12_000 {
		t.Fatalf("progress overlay mismatch: %+v", page[1].UserState)
	}
	pageAllocs := testing.AllocsPerRun(100, func() {
		ov.OverlayItems(7, page)
	})
	if pageAllocs != 0 {
		t.Fatalf("expected 0 allocs for OverlayItems(24) through adapter, got %v", pageAllocs)
	}

	// RecentUserDeltas, Stats, InvalidateUser, InvalidateAllUsers delegation.
	if deltas := ov.RecentUserDeltas(7); len(deltas) != 2 {
		t.Fatalf("RecentUserDeltas(7) len = %d, want 2", len(deltas))
	}
	if coldAllocs := testing.AllocsPerRun(100, func() {
		if d := ov.RecentUserDeltas(999); d != nil {
			t.Fatalf("expected nil for cold user")
		}
	}); coldAllocs != 0 {
		t.Fatalf("expected 0 allocs for cold RecentUserDeltas through adapter, got %v", coldAllocs)
	}
	if users, bytes := ov.Stats(); users != 1 || bytes <= 0 {
		t.Fatalf("unexpected Stats: users=%d bytes=%d", users, bytes)
	}
	ov.InvalidateUser(7)
	if users, _ := ov.Stats(); users != 0 {
		t.Fatalf("expected 0 users after InvalidateUser, got %d", users)
	}
	psSvc.ApplyOverlayState(8, 200, playstate.OverlayState{Watched: true})
	ov.InvalidateAllUsers()
	if users, _ := ov.Stats(); users != 0 {
		t.Fatalf("expected 0 users after InvalidateAllUsers, got %d", users)
	}
}
