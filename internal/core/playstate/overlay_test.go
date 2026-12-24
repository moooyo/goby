package playstate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

type benchOverlayItem struct {
	ID            int64
	IsContainer   bool
	State         OverlayState
	UnplayedCount int
	PlayedPercent int
}

func benchOverlayItemID(it *benchOverlayItem) int64 { return it.ID }

func applyBenchOverlayItem(it *benchOverlayItem, d OverlayEntry) {
	if d.ProgressOnly {
		if d.State.LastPlayedUnix >= it.State.LastPlayedUnix || it.State.LastPlayedUnix == 0 {
			it.State.PositionMS = d.State.PositionMS
			it.State.LastPlayedUnix = d.State.LastPlayedUnix
		}
		return
	}
	st := d.State
	if it.IsContainer && it.State.Watched {
		st.Watched = true
	}
	it.State = st
}

func TestOverlayPageExpiryAndIsolation(t *testing.T) {
	for _, n := range []int{24, 128, 129} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			now := time.Unix(100, 0)
			svc := NewService(nil, Config{
				NodeID:     "node-overlay",
				OverlayTTL: DefaultOverlayTTL,
				Now:        func() time.Time { return now },
			})
			svc.ApplyOverlayState(1, 7, OverlayState{Watched: true, Favorite: true, LastPlayedUnix: 200})
			svc.ApplyOverlayProgress(1, 8, 1000, 500)
			svc.ApplyOverlayState(1, 90, OverlayState{Watched: true})
			svc.ApplyOverlayState(2, 8, OverlayState{Favorite: true})
			now = now.Add(time.Second)
			svc.ApplyOverlayProgress(1, 7, 2000, 300)
			svc.ApplyOverlayProgress(1, 7, 3000, 100) // stale timestamp ignored

			page := make([]benchOverlayItem, n)
			page[0] = benchOverlayItem{ID: 7, IsContainer: true, UnplayedCount: 4, PlayedPercent: 60}
			page[1] = benchOverlayItem{ID: 8, State: OverlayState{PositionMS: 9000, LastPlayedUnix: 600}}
			page[2] = benchOverlayItem{ID: 8}
			OverlaySlice(svc, 1, page, benchOverlayItemID, applyBenchOverlayItem)
			if !page[0].State.Favorite || !page[0].State.Watched || page[0].State.PositionMS != 2000 ||
				page[0].UnplayedCount != 4 || page[0].PlayedPercent != 60 ||
				page[1].State.PositionMS != 9000 || page[2].State.PositionMS != 1000 || page[2].State.Favorite {
				t.Fatalf("bad page overlay: %+v", page[:3])
			}

			now = now.Add(DefaultOverlayTTL - time.Second)
			clear(page)
			page[0].ID = 7
			page[1].ID = 8
			OverlaySlice(svc, 1, page, benchOverlayItemID, applyBenchOverlayItem)
			if !page[0].State.Watched || page[1].State.PositionMS != 0 {
				t.Fatal("refresh and expiry crossed")
			}
			if deltas := svc.RecentUserDeltas(1); len(deltas) != 1 || !deltas[7].State.Watched {
				t.Fatalf("expired off-page state survived sweep: %+v", deltas)
			}

			now = now.Add(time.Second)
			svc.ApplyOverlayProgress(1, 7, 100, 1)
			if got := svc.RecentUserDeltas(1)[7]; !got.ProgressOnly || got.State.PositionMS != 100 {
				t.Fatal("expired state suppressed fresh progress")
			}

			svc.InvalidateUserOverlay(1)
			clear(page)
			page[0].ID = 7
			OverlaySlice(svc, 1, page, benchOverlayItemID, applyBenchOverlayItem)
			if page[0].State.PositionMS != 0 {
				t.Fatal("invalidated state visible")
			}
		})
	}
}

func TestOverlayPointRespectsExpiryAndOrdering(t *testing.T) {
	now := time.Unix(100, 0)
	svc := NewService(nil, Config{
		NodeID:     "node-point",
		OverlayTTL: DefaultOverlayTTL,
		Now:        func() time.Time { return now },
	})
	svc.ApplyOverlayProgress(1, 7, 4000, 2000)
	svc.ApplyOverlayState(1, 8, OverlayState{Watched: true})

	entry, ok := svc.LookupOverlay(1, 7)
	if !ok || !entry.ProgressOnly || entry.State.PositionMS != 4000 || entry.State.LastPlayedUnix != 2000 {
		t.Fatalf("unexpected point lookup: entry=%+v ok=%v", entry, ok)
	}
	item := benchOverlayItem{ID: 7, State: OverlayState{Favorite: true, LastPlayedUnix: 3000}}
	applyBenchOverlayItem(&item, entry)
	if item.State.PositionMS != 0 {
		t.Fatal("stale progress replaced newer state")
	}
	item.State.LastPlayedUnix = 1000
	applyBenchOverlayItem(&item, entry)
	if item.State.PositionMS != 4000 || !item.State.Favorite {
		t.Fatal("progress did not preserve favorite")
	}

	now = now.Add(DefaultOverlayTTL)
	if _, ok := svc.LookupOverlay(1, 8); ok {
		t.Fatal("expired delta still visible")
	}
}

func TestOverlayBoundedLRUAndLargeUserScale(t *testing.T) {
	const numUsers = 5500
	svc := NewService(nil, Config{NodeID: "node-scale"})

	const workers = 16
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for uid := int64(workerID + 1); uid <= numUsers; uid += workers {
				if uid%2 == 0 {
					svc.ApplyOverlayProgress(uid, 10, uid*1000, uid*10)
				} else {
					svc.ApplyOverlayState(uid, 11, OverlayState{Watched: true, PlayCount: 1, LastPlayedUnix: uid})
				}
			}
		}(w)
	}
	wg.Wait()

	if cached, _ := svc.OverlayStats(); cached != numUsers {
		t.Fatalf("expected all %d users resident in 64-shard overlay LRU, got %d", numUsers, cached)
	}

	smallSvc := NewService(nil, Config{NodeID: "node-small", MaxCachedUsers: 8})
	for uid := int64(1); uid <= 20; uid++ {
		smallSvc.ApplyOverlayState(uid, 10, OverlayState{Watched: true, PlayCount: 1, LastPlayedUnix: uid})
	}
	if cached, _ := smallSvc.OverlayStats(); cached != 8 {
		t.Fatalf("expected bounded LRU size 8, got %d", cached)
	}
}

func TestOverlay64ShardConcurrencyAndIsolation(t *testing.T) {
	svc := NewService(nil, Config{NodeID: "node-shards"})

	var shardUsers [overlayShards]int64
	found := 0
	for uid := int64(1); found < overlayShards && uid < 100_000; uid++ {
		s := overlayShardIndex(uid)
		if shardUsers[s] == 0 {
			shardUsers[s] = uid
			found++
		}
	}
	if found != overlayShards {
		t.Fatalf("hash failed to cover all %d shards within 100k IDs (covered %d)", overlayShards, found)
	}

	if got := svc.RecentUserDeltas(shardUsers[0]); got != nil {
		t.Fatalf("expected nil deltas for cold user, got %+v", got)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if d := svc.RecentUserDeltas(shardUsers[0]); d != nil {
			t.Fatalf("expected nil deltas on fast path")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs on RecentUserDeltas fast path, got %v", allocs)
	}

	// Verify strict shard isolation: holding shard 0's mutex must NOT block shard 1.
	svc.overlay.shards[0].mu.Lock()
	isolatedDone := make(chan struct{})
	go func() {
		defer close(isolatedDone)
		u1 := shardUsers[1]
		svc.ApplyOverlayState(u1, 501, OverlayState{Watched: true, PlayCount: 2, LastPlayedUnix: 1000})
		svc.ApplyOverlayProgress(u1, 502, 12_345, 2000)
		d := svc.RecentUserDeltas(u1)
		if len(d) != 2 || !d[501].State.Watched || d[502].State.PositionMS != 12_345 {
			t.Errorf("unexpected isolated shard deltas: %+v", d)
		}
		svc.InvalidateUserOverlay(u1)
		if dAfter := svc.RecentUserDeltas(u1); dAfter != nil {
			t.Errorf("expected nil deltas after InvalidateUserOverlay, got %+v", dAfter)
		}
	}()
	select {
	case <-isolatedDone:
	case <-time.After(2 * time.Second):
		svc.overlay.shards[0].mu.Unlock()
		t.Fatal("operation on shard 1 blocked while shard 0 mutex was held")
	}
	svc.overlay.shards[0].mu.Unlock()

	const (
		goroutines = overlayShards
		iters      = 250
	)
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			uid := shardUsers[worker]
			baseItem := int64((worker + 1) * 1000)
			for i := 1; i <= iters; i++ {
				itemProg := baseItem + 1
				itemFull := baseItem + 2
				ts := int64(10_000 + i)

				svc.ApplyOverlayProgress(uid, itemProg, int64(i*100), ts)
				svc.ApplyOverlayProgress(uid, itemProg, 1, ts-500)
				svc.ApplyOverlayState(uid, itemFull, OverlayState{
					Watched:        i%2 == 0,
					Favorite:       i%3 == 0,
					PlayCount:      int32(i),
					PositionMS:     int64(i * 50),
					LastPlayedUnix: ts,
				})

				if deltas := svc.RecentUserDeltas(uid); deltas != nil {
					for itemID := range deltas {
						if itemID != itemProg && itemID != itemFull {
							errCh <- fmt.Errorf("worker %d (uid %d): leaked foreign itemID %d", worker, uid, itemID)
							return
						}
					}
				}
				if i%17 == 0 {
					svc.InvalidateUserOverlay(uid)
				}
				if worker == 0 && i%40 == 0 {
					svc.InvalidateAllUserOverlays()
				}
				if worker == 1 && i%25 == 0 {
					_, _ = svc.OverlayStats()
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	svc.InvalidateAllUserOverlays()
	if cached, _ := svc.OverlayStats(); cached != 0 {
		t.Fatalf("expected CachedUsers=0 after InvalidateAllUserOverlays, got %d", cached)
	}
	if got := svc.overlay.cachedUsers.Load(); got != 0 {
		t.Fatalf("expected cachedUsers atomic=0 after InvalidateAllUserOverlays, got %d", got)
	}
	for _, uid := range shardUsers {
		if d := svc.RecentUserDeltas(uid); d != nil {
			t.Fatalf("expected nil deltas for uid %d after InvalidateAllUserOverlays, got %+v", uid, d)
		}
	}

	for i, uid := range shardUsers {
		itemID := int64(i + 1)
		svc.ApplyOverlayState(uid, itemID, OverlayState{Watched: true, PlayCount: 1, LastPlayedUnix: 50_000})
		svc.ApplyOverlayProgress(uid, itemID, 9_999, 50_001)
	}
	if cached, _ := svc.OverlayStats(); cached != overlayShards {
		t.Fatalf("expected CachedUsers=%d after repopulating 64 shards, got %d", overlayShards, cached)
	}
	for i, uid := range shardUsers {
		itemID := int64(i + 1)
		d := svc.RecentUserDeltas(uid)
		if len(d) != 1 || !d[itemID].State.Watched || d[itemID].State.PositionMS != 9_999 || d[itemID].State.LastPlayedUnix != 50_001 {
			t.Fatalf("uid %d (shard %d) unexpected post-reset delta: %+v", uid, i, d)
		}
	}
}

type failingFlushProgressStore struct {
	*PGStore
	failErr error
}

func (s *failingFlushProgressStore) UpsertProgressBatch(ctx context.Context, deltas []ProgressDelta) error {
	if s.failErr != nil {
		return s.failErr
	}
	return s.PGStore.UpsertProgressBatch(ctx, deltas)
}

func TestOverlayServiceMutationsAndFlushEviction(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 10, "", "")
	pgtest.SeedItem(t, pool, 100, 1, "movie", "")
	store := &failingFlushProgressStore{PGStore: NewPGStore(pool)}
	svc := NewService(store, Config{
		NodeID:        "node-sync",
		FlushInterval: time.Hour,
		ActiveTTL:     5 * time.Minute,
		Now:           func() time.Time { return now },
	})

	// 1. ReportPlaybackProgress updates overlay directly without any hooks.
	adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID:     1,
		UserID:            10,
		ItemID:            100,
		LogicalDurationMS: 600_000,
		Now:               now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}
	if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID:    adm.PlaybackID,
		AuthSessionID: 1,
		UserID:        10,
		ItemID:        100,
		EventSeq:      1,
		PositionMS:    45_000,
		Presented:     true,
		Now:           now.Add(time.Second),
	}); !res.Accepted {
		t.Fatalf("ReportPlaybackProgress: %+v", res)
	}
	entry, ok := svc.LookupOverlay(10, 100)
	if !ok || !entry.ProgressOnly || entry.State.PositionMS != 45_000 {
		t.Fatalf("expected live progress overlay entry, got %+v ok=%v", entry, ok)
	}

	// 2. Failed Flush must NOT evict uncommitted progress from overlay.
	store.failErr = errors.New("pg down")
	if err := svc.Flush(ctx); err == nil {
		t.Fatal("expected Flush failure")
	}
	if _, ok := svc.LookupOverlay(10, 100); !ok {
		t.Fatal("failed Flush evicted uncommitted progress overlay")
	}

	// 3. Successful Flush keeps the bounded TTL overlay entry so concurrent
	// catalog reads with an older PG MVCC snapshot still observe Read-Your-Writes.
	store.failErr = nil
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if entry, ok := svc.LookupOverlay(10, 100); !ok || !entry.ProgressOnly || entry.State.PositionMS != 45_000 {
		t.Fatalf("expected flushed progress-only overlay entry to remain within TTL, got %+v ok=%v", entry, ok)
	}

	// 4. SetFavorite + ReportPlaybackProgress preserves Favorite across Flush.
	if _, err := svc.SetFavorite(ctx, 10, 100, true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID:    adm.PlaybackID,
		AuthSessionID: 1,
		UserID:        10,
		ItemID:        100,
		EventSeq:      2,
		PositionMS:    90_000,
		Presented:     true,
		Now:           now.Add(2 * time.Second),
	}); !res.Accepted {
		t.Fatalf("ReportPlaybackProgress #2: %+v", res)
	}
	entry, ok = svc.LookupOverlay(10, 100)
	if !ok || entry.ProgressOnly || !entry.State.Favorite || entry.State.PositionMS != 90_000 {
		t.Fatalf("expected full state with Favorite=true and PositionMS=90000, got %+v ok=%v", entry, ok)
	}
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush #2: %v", err)
	}
	entry, ok = svc.LookupOverlay(10, 100)
	if !ok || !entry.State.Favorite || entry.State.PositionMS != 90_000 {
		t.Fatalf("Flush must not evict full-state entry with Favorite=true, got %+v ok=%v", entry, ok)
	}

	// 5. StopPlayback updates overlay synchronously.
	if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID:        adm.PlaybackID,
		AuthSessionID:     1,
		UserID:            10,
		ItemID:            100,
		EventSeq:          3,
		PositionMS:        590_000,
		LogicalDurationMS: 600_000,
		Reason:            StopReasonNormal,
		Now:               now.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("StopPlayback: %v", err)
	}
	entry, ok = svc.LookupOverlay(10, 100)
	if !ok || !entry.State.Watched || entry.State.PositionMS != 0 || entry.State.PlayCount != 1 {
		t.Fatalf("expected watched state after StopPlayback, got %+v ok=%v", entry, ok)
	}

	// 6. SetWatched updates overlay synchronously.
	if _, err := svc.SetWatched(ctx, 10, 100, false, now.Add(4*time.Second)); err != nil {
		t.Fatalf("SetWatched(false): %v", err)
	}
	entry, ok = svc.LookupOverlay(10, 100)
	if !ok || entry.State.Watched {
		t.Fatalf("expected unwatched state after SetWatched(false), got %+v ok=%v", entry, ok)
	}
}

func TestOverlaySameMillisecondHeartbeatDoesNotOverwriteStoppedZeroPosition(t *testing.T) {
	now := time.Unix(100, 0)
	svc := NewService(nil, Config{
		NodeID:     "node-same-ms",
		OverlayTTL: DefaultOverlayTTL,
		Now:        func() time.Time { return now },
	})

	// Completed state (Watched=true, PositionMS=0) at t=5000ms.
	svc.ApplyOverlayState(1, 101, OverlayState{
		Watched:        true,
		PositionMS:     0,
		PlayCount:      1,
		LastPlayedUnix: 5000,
	})
	// Same-millisecond heartbeat MUST NOT overwrite PositionMS=0.
	svc.ApplyOverlayProgress(1, 101, 45_000, 5000)
	if got, ok := svc.LookupOverlay(1, 101); !ok || got.State.PositionMS != 0 || !got.State.Watched {
		t.Fatalf("same-ms heartbeat overwrote completed state: %+v ok=%v", got, ok)
	}

	// Stopped state (Watched=false, PositionMS=0) at t=6000ms.
	svc.ApplyOverlayState(1, 102, OverlayState{
		Watched:        false,
		PositionMS:     0,
		LastPlayedUnix: 6000,
	})
	svc.ApplyOverlayProgress(1, 102, 12_000, 6000)
	if got, ok := svc.LookupOverlay(1, 102); !ok || got.State.PositionMS != 0 {
		t.Fatalf("same-ms heartbeat overwrote stopped zero-position state: %+v ok=%v", got, ok)
	}

	// A strictly newer millisecond heartbeat (t=6001ms) IS allowed to advance PositionMS.
	svc.ApplyOverlayProgress(1, 102, 15_000, 6001)
	if got, ok := svc.LookupOverlay(1, 102); !ok || got.State.PositionMS != 15_000 || got.State.LastPlayedUnix != 6001 {
		t.Fatalf("strictly newer heartbeat failed to update position: %+v ok=%v", got, ok)
	}
}

func BenchmarkGridPlaybackOverlay(b *testing.B) {
	for _, size := range []int{0, 8, 1024, 8192} {
		now := time.Unix(100, 0)
		svc := NewService(nil, Config{
			NodeID:     "bench",
			OverlayTTL: DefaultOverlayTTL,
			Now:        func() time.Time { return now },
		})
		for i := 1; i <= size; i++ {
			svc.ApplyOverlayProgress(1, int64(i), 4000, 2000)
		}
		page := make([]benchOverlayItem, 24)
		for i := range page {
			page[i].ID = int64(i + 1)
		}
		b.Run(fmt.Sprintf("page/%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				OverlaySlice(svc, 1, page, benchOverlayItemID, applyBenchOverlayItem)
			}
			if size != 0 && page[0].State.PositionMS != 4000 {
				b.Fatal("missing delta")
			}
		})
		if size > 0 {
			b.Run(fmt.Sprintf("heartbeat/%d", size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					svc.ApplyOverlayProgress(1, 1, 4000, 2000)
				}
			})
		}
	}
}

func BenchmarkPointPlaybackOverlay(b *testing.B) {
	for _, size := range []int{1, 64, 1024} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			now := time.Unix(100, 0)
			svc := NewService(nil, Config{
				NodeID:     "bench",
				OverlayTTL: DefaultOverlayTTL,
				Now:        func() time.Time { return now },
			})
			for i := 1; i <= size; i++ {
				svc.ApplyOverlayProgress(1, int64(i), 4000, 2000)
			}
			item := benchOverlayItem{ID: int64(size)}
			b.ReportAllocs()
			for b.Loop() {
				if e, ok := svc.LookupOverlay(1, item.ID); ok {
					applyBenchOverlayItem(&item, e)
				}
			}
			if item.State.PositionMS != 4000 {
				b.Fatal("overlay missing")
			}
		})
	}
}
