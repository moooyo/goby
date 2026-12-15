package catalog

import (
	"fmt"
	"testing"
)

func TestOverlayPointRespectsOrderingAndContainerRollups(t *testing.T) {
	svc := NewService(nil, nil)
	svc.ApplyProgressDelta(1, 7, 4000, 2000)
	svc.ApplyPlaystate(1, 8, UserItemSummary{Favorite: true, LastPlayedUnix: 2500})

	item := ItemSummary{ID: 7, UserState: UserItemSummary{Favorite: true, LastPlayedUnix: 3000}}
	svc.overlayWriteThroughItem(1, &item)
	if item.UserState.PositionMS != 0 {
		t.Fatal("stale progress replaced newer state")
	}
	item.UserState.LastPlayedUnix = 1000
	svc.overlayWriteThroughItem(1, &item)
	if item.UserState.PositionMS != 4000 || !item.UserState.Favorite {
		t.Fatal("progress did not preserve favorite")
	}

	series := ItemSummary{
		ID:        8,
		Kind:      KindSeries,
		UserState: UserItemSummary{Watched: true, UnplayedCount: 2, PlayedPercent: 80},
	}
	svc.overlayWriteThroughItem(1, &series)
	if !series.UserState.Favorite || !series.UserState.Watched || series.UserState.UnplayedCount != 2 || series.UserState.PlayedPercent != 80 {
		t.Fatalf("container rollups clobbered by point overlay: %+v", series.UserState)
	}

	svc.InvalidateUser(1)
	other := ItemSummary{ID: 8}
	svc.overlayWriteThroughItem(1, &other)
	if other.UserState.Favorite {
		t.Fatal("invalidated delta still visible")
	}
}

func BenchmarkPointPlaybackOverlay(b *testing.B) {
	for _, size := range []int{1, 64, 1024} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			svc := NewService(nil, nil)
			for i := 1; i <= size; i++ {
				svc.ApplyProgressDelta(1, int64(i), 4000, 2000)
			}
			item := ItemSummary{ID: int64(size)}
			b.ReportAllocs()
			for b.Loop() {
				svc.overlayWriteThroughItem(1, &item)
			}
			if item.UserState.PositionMS != 4000 {
				b.Fatal("overlay missing")
			}
		})
	}
}
