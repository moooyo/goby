package catalog

import (
	"fmt"
	"testing"
	"time"
)

func TestPageOverlayExpiryAndIsolation(t *testing.T) {
	for _, n := range []int{24, 128, 129} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s := NewService(nil, nil)
			now := time.Unix(100, 0)
			s.index.nowFn = func() time.Time { return now }
			s.ApplyPlaystate(1, 7, UserItemSummary{Watched: true, Favorite: true, LastPlayedUnix: 200})
			s.ApplyProgressDelta(1, 8, 1000, 500)
			s.ApplyPlaystate(1, 90, UserItemSummary{Watched: true})
			s.ApplyPlaystate(2, 8, UserItemSummary{Favorite: true})
			now = now.Add(time.Second)
			s.ApplyProgressDelta(1, 7, 2000, 300)
			s.ApplyProgressDelta(1, 7, 3000, 100)
			page := make([]ItemSummary, n)
			page[0] = ItemSummary{ID: 7, Kind: KindSeries, UserState: UserItemSummary{UnplayedCount: 4, PlayedPercent: 60}}
			page[1] = ItemSummary{ID: 8, UserState: UserItemSummary{PositionMS: 9000, LastPlayedUnix: 600}}
			page[2] = ItemSummary{ID: 8}
			s.overlayWriteThroughList(1, page)
			if !page[0].UserState.Favorite || !page[0].UserState.Watched || page[0].UserState.PositionMS != 2000 || page[0].UserState.UnplayedCount != 4 || page[0].UserState.PlayedPercent != 60 || page[1].UserState.PositionMS != 9000 || page[2].UserState.PositionMS != 1000 || page[2].UserState.Favorite {
				t.Fatalf("bad page overlay: %+v", page[:3])
			}
			now = now.Add(defaultUserDeltaTTL - time.Second)
			clear(page)
			page[0].ID = 7
			page[1].ID = 8
			s.overlayWriteThroughList(1, page)
			if !page[0].UserState.Watched || page[1].UserState.PositionMS != 0 {
				t.Fatal("refresh and expiry crossed")
			}
			if deltas := s.index.getWriteThroughDeltas(1); len(deltas) != 1 || !deltas[7].state.Watched {
				t.Fatalf("expired off-page state survived sweep: %+v", deltas)
			}
			now = now.Add(time.Second)
			s.ApplyProgressDelta(1, 7, 100, 1)
			if got := s.index.getWriteThroughDeltas(1)[7]; !got.progressOnly || got.state.PositionMS != 100 {
				t.Fatal("expired state suppressed fresh progress")
			}
			s.index.InvalidateUser(1)
			clear(page)
			page[0].ID = 7
			s.overlayWriteThroughList(1, page)
			if page[0].UserState.PositionMS != 0 {
				t.Fatal("invalidated state visible")
			}
		})
	}
}

func BenchmarkGridPlaybackOverlay(b *testing.B) {
	for _, size := range []int{0, 8, 1024, 8192} {
		s := NewService(nil, nil)
		now := time.Unix(100, 0)
		s.index.nowFn = func() time.Time { return now }
		for i := 1; i <= size; i++ {
			s.ApplyProgressDelta(1, int64(i), 4000, 2000)
		}
		page := make([]ItemSummary, 24)
		for i := range page {
			page[i].ID = int64(i + 1)
		}
		b.Run(fmt.Sprintf("page/%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s.overlayWriteThroughList(1, page)
			}
			if size != 0 && page[0].UserState.PositionMS != 4000 {
				b.Fatal("missing delta")
			}
		})
		if size > 0 {
			b.Run(fmt.Sprintf("heartbeat/%d", size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					s.ApplyProgressDelta(1, 1, 4000, 2000)
				}
			})
		}
	}
}
