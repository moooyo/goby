package playstate_test

import (
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/playstateoverlay"
)

func TestPlaystateCatalogOverlayDirectWiringZeroAllocAndParity(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	psSvc := playstate.NewService(nil, playstate.Config{
		NodeID: "direct-overlay-test",
		Now:    func() time.Time { return now },
	})
	var ov playstateoverlay.Reader = psSvc.LiveOverlay()
	catSvc := catalog.NewService(nil)
	catSvc.SetPlaystateOverlay(ov)

	psSvc.ApplyOverlayState(7, 101, playstate.OverlayState{
		Watched:        true,
		Favorite:       true,
		PlayCount:      2,
		PositionMS:     0,
		LastPlayedUnix: 10_000,
	})
	psSvc.ApplyOverlayProgress(7, 102, 45_000, 12_000)

	// Point overlay must be 0 allocs and preserve stale ordering.
	entry101, ok := ov.LookupOverlay(7, 101)
	if !ok || !entry101.State.Watched || !entry101.State.Favorite || entry101.State.PlayCount != 2 {
		t.Fatalf("LookupOverlay(101) = (%+v, %v)", entry101, ok)
	}
	pointAllocs := testing.AllocsPerRun(100, func() {
		if e, hit := ov.LookupOverlay(7, 102); !hit || e.State.PositionMS != 45_000 {
			t.Fatalf("unexpected LookupOverlay(102): %+v hit=%v", e, hit)
		}
	})
	if pointAllocs != 0 {
		t.Fatalf("expected 0 allocs for LookupOverlay through playstateoverlay.Reader, got %v", pointAllocs)
	}

	// Page overlay (24 items) through playstateoverlay.Reader + catalog.ApplyOverlayEntry
	// must be 0 allocs and preserve container rollup fields.
	page := make([]catalog.ItemSummary, 24)
	for i := range page {
		page[i].ID = int64(101 + i)
	}
	page[0].Kind = catalog.KindSeries
	page[0].UserState = catalog.UserItemSummary{UnplayedCount: 3, PlayedPercent: 70}

	overlayPage := func(userID int64, items []catalog.ItemSummary) {
		if !ov.HasUserOverlay(userID) {
			return
		}
		for i := range items {
			if e, hit := ov.LookupOverlay(userID, items[i].ID); hit {
				catalog.ApplyOverlayEntry(&items[i], e)
			}
		}
	}
	overlayPage(7, page)
	if !page[0].UserState.Favorite || !page[0].UserState.Watched || page[0].UserState.UnplayedCount != 3 || page[0].UserState.PlayedPercent != 70 {
		t.Fatalf("container overlay mismatch: %+v", page[0].UserState)
	}
	if page[1].UserState.PositionMS != 45_000 || page[1].UserState.LastPlayedUnix != 12_000 {
		t.Fatalf("progress overlay mismatch: %+v", page[1].UserState)
	}
	pageAllocs := testing.AllocsPerRun(100, func() {
		overlayPage(7, page)
	})
	if pageAllocs != 0 {
		t.Fatalf("expected 0 allocs for 24-item page overlay through playstateoverlay.Reader, got %v", pageAllocs)
	}

	// RecentUserDeltas, Stats, InvalidateUser, InvalidateAllUsers delegation via catalog.Service.
	if deltas := ov.RecentUserDeltas(7); len(deltas) != 2 {
		t.Fatalf("RecentUserDeltas(7) len = %d, want 2", len(deltas))
	}
	if coldAllocs := testing.AllocsPerRun(100, func() {
		if d := ov.RecentUserDeltas(999); d != nil {
			t.Fatalf("expected nil for cold user")
		}
	}); coldAllocs != 0 {
		t.Fatalf("expected 0 allocs for cold RecentUserDeltas, got %v", coldAllocs)
	}
	if st := catSvc.Stats(); st.CachedUsers != 1 || st.UserStateBytes <= 0 {
		t.Fatalf("unexpected catalog Stats: %+v", st)
	}
	catSvc.InvalidateUser(7)
	if st := catSvc.Stats(); st.CachedUsers != 0 {
		t.Fatalf("expected 0 users after InvalidateUser, got %d", st.CachedUsers)
	}
	psSvc.ApplyOverlayState(8, 200, playstate.OverlayState{Watched: true})
	catSvc.InvalidateAllUsers()
	if st := catSvc.Stats(); st.CachedUsers != 0 {
		t.Fatalf("expected 0 users after InvalidateAllUsers, got %d", st.CachedUsers)
	}
}
