package playstate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/platform/bus"
)

func TestWriteThroughCoalescingAndReadYourWrites(t *testing.T) {
	store := NewMemoryStore()
	b := bus.NewMemoryBus("node-1")
	defer b.Close()

	svc := NewService(store, b, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     time.Minute,
	})

	var lastHook ItemState
	svc.OnDelta(func(st ItemState) { lastHook = st })

	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()

	// 10 rapid continuous-seek heartbeats must coalesce into 0 immediate DB writes,
	// while synchronously updating the write-through hook for Read-Your-Writes.
	for i := 1; i <= 10; i++ {
		svc.ReportHeartbeat(ctx, ActiveStream{
			SessionID:  100,
			UserID:     7,
			ItemID:     42,
			AssetID:    99,
			Tier:       "cmaf_remux",
			PositionMS: int64(i * 15_000),
		}, now.Add(time.Duration(i)*time.Second))
	}
	if store.BatchCount() != 0 {
		t.Fatalf("expected 0 DB writes before flush, got %d", store.BatchCount())
	}
	if lastHook.PositionMS != 150_000 {
		t.Fatalf("write-through hook pos = %d, want 150000", lastHook.PositionMS)
	}
	if got := svc.ActiveCountForUser(7, now.Add(12*time.Second)); got != 1 {
		t.Fatalf("ActiveCountForUser = %d, want 1", got)
	}

	// Single batch flush writes only the coalesced final state.
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if store.BatchCount() != 1 {
		t.Fatalf("expected 1 batch flush, got %d", store.BatchCount())
	}

	// ReportStopped at >=90% marks watched immediately and removes active stream.
	stopped, err := svc.ReportStopped(ctx, 100, 7, 42, 950_000, 1_000_000, now.Add(20*time.Second))
	if err != nil {
		t.Fatalf("ReportStopped: %v", err)
	}
	if !stopped.Watched || stopped.PositionMS != 0 || stopped.PlayCount != 1 {
		t.Fatalf("unexpected stopped state: %+v", stopped)
	}
	if got := svc.ActiveCountForUser(7, now.Add(21*time.Second)); got != 0 {
		t.Fatalf("expected 0 active streams after stop, got %d", got)
	}
}

func TestHeartbeatZeroDBReadsAndProgressHooks(t *testing.T) {
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     time.Minute,
	})

	var fullHookCalls atomic.Int64
	var progressHookCalls atomic.Int64
	var lastDelta ProgressDelta
	svc.OnDelta(func(ItemState) {
		fullHookCalls.Add(1)
	})
	svc.OnProgressDelta(func(d ProgressDelta) {
		progressHookCalls.Add(1)
		lastDelta = d
	})

	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	for i := 1; i <= 50; i++ {
		svc.ReportHeartbeat(ctx, ActiveStream{
			SessionID:  int64(100 + i%5),
			UserID:     int64(1 + i%3),
			ItemID:     int64(10 + i%4),
			PositionMS: int64(i * 1000),
		}, now.Add(time.Duration(i)*time.Second))
	}

	if got := store.GetCount(); got != 0 {
		t.Fatalf("ReportHeartbeat executed %d store.Get calls, want 0", got)
	}
	if got := store.BatchCount(); got != 0 {
		t.Fatalf("ReportHeartbeat executed %d store batches before Flush, want 0", got)
	}
	if got := progressHookCalls.Load(); got != 50 {
		t.Fatalf("OnProgressDelta calls = %d, want 50", got)
	}
	if got := fullHookCalls.Load(); got != 0 {
		t.Fatalf("OnDelta should not fire on heartbeats when OnProgressDelta is registered, got %d", got)
	}
	if lastDelta.PositionMS != 50_000 {
		t.Fatalf("lastDelta.PositionMS = %d, want 50000", lastDelta.PositionMS)
	}

	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := store.GetCount(); got != 0 {
		t.Fatalf("Flush via ProgressStore executed %d store.Get calls, want 0", got)
	}
	if got := store.BatchCount(); got != 1 {
		t.Fatalf("Flush BatchCount = %d, want 1", got)
	}
}

type legacyOnlyStore struct {
	mu   sync.Mutex
	gets atomic.Int64
	data map[userItemKey]ItemState
}

func (l *legacyOnlyStore) UpsertBatch(_ context.Context, states []ItemState) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, st := range states {
		l.data[userItemKey{userID: st.UserID, itemID: st.ItemID}] = st
	}
	return nil
}

func (l *legacyOnlyStore) Get(_ context.Context, userID, itemID int64) (ItemState, bool, error) {
	l.gets.Add(1)
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.data[userItemKey{userID: userID, itemID: itemID}]
	return st, ok, nil
}

func TestConcurrentFavoriteWatchedAndFlushNeverClobbers(t *testing.T) {
	store := NewMemoryStore()
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()

	// Pre-populate watched + favorite + play_count in store.
	if err := store.UpsertBatch(ctx, []ItemState{{
		UserID:         7,
		ItemID:         42,
		Watched:        true,
		Favorite:       true,
		PlayCount:      3,
		PositionMS:     0,
		LastPlayedUnix: now.UnixMilli(),
	}}); err != nil {
		t.Fatalf("seed UpsertBatch: %v", err)
	}

	svc := NewService(store, nil, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     time.Minute,
	})

	// Heartbeat + Flush must never clobber Watched, Favorite, or PlayCount.
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  200,
		UserID:     7,
		ItemID:     42,
		PositionMS: 90_000,
	}, now.Add(5*time.Second))
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	st, ok, err := store.Get(ctx, 7, 42)
	if err != nil || !ok {
		t.Fatalf("store.Get: ok=%v err=%v", ok, err)
	}
	if !st.Watched || !st.Favorite || st.PlayCount != 3 || st.PositionMS != 90_000 {
		t.Fatalf("heartbeat flush clobbered state: %+v", st)
	}

	// SetFavorite while a heartbeat is pending must preserve the buffered PositionMS.
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  200,
		UserID:     7,
		ItemID:     42,
		PositionMS: 120_000,
	}, now.Add(10*time.Second))
	favSt, err := svc.SetFavorite(ctx, 7, 42, false)
	if err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if favSt.Favorite || !favSt.Watched || favSt.PlayCount != 3 || favSt.PositionMS != 120_000 {
		t.Fatalf("SetFavorite lost pending position or metadata: %+v", favSt)
	}

	// Concurrent heartbeats + Flush + SetFavorite/SetWatched must never lose Favorite/Watched.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= 100; i++ {
			svc.ReportHeartbeat(ctx, ActiveStream{
				SessionID:  201,
				UserID:     9,
				ItemID:     99,
				PositionMS: int64(i * 1000),
			}, now.Add(time.Duration(i)*time.Second))
			if i%5 == 0 {
				_ = svc.Flush(ctx)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			_, _ = svc.SetFavorite(ctx, 9, 99, true)
			_, _ = svc.SetWatched(ctx, 9, 99, true, now.Add(time.Duration(200+i)*time.Second))
		}
	}()
	wg.Wait()
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("final Flush: %v", err)
	}

	finalSt, ok, err := store.Get(ctx, 9, 99)
	if err != nil || !ok {
		t.Fatalf("final store.Get: ok=%v err=%v", ok, err)
	}
	if !finalSt.Favorite || !finalSt.Watched || finalSt.PlayCount == 0 {
		t.Fatalf("concurrent Flush clobbered Favorite/Watched: %+v", finalSt)
	}

	// Also verify custom Store without ProgressStore: zero Get in ReportHeartbeat, merges cleanly on Flush.
	legacy := &legacyOnlyStore{
		data: map[userItemKey]ItemState{
			{userID: 5, itemID: 55}: {
				UserID: 5, ItemID: 55, Watched: true, Favorite: true, PlayCount: 2, LastPlayedUnix: now.UnixMilli(),
			},
		},
	}
	legacySvc := NewService(legacy, nil, Config{NodeID: "node-legacy", FlushInterval: time.Hour})
	legacySvc.ReportHeartbeat(ctx, ActiveStream{
		SessionID: 300, UserID: 5, ItemID: 55, PositionMS: 45_000,
	}, now.Add(10*time.Second))
	if legacy.gets.Load() != 0 {
		t.Fatalf("legacy ReportHeartbeat called Get %d times, want 0", legacy.gets.Load())
	}
	if err := legacySvc.Flush(ctx); err != nil {
		t.Fatalf("legacy Flush: %v", err)
	}
	lst, ok, _ := legacy.Get(ctx, 5, 55)
	if !ok || !lst.Watched || !lst.Favorite || lst.PlayCount != 2 || lst.PositionMS != 45_000 {
		t.Fatalf("legacy Flush did not preserve metadata: %+v", lst)
	}
}

func TestCrossNodeLiveSessionThrottledBroadcast(t *testing.T) {
	sharedBus := bus.NewMemoryBus("cluster")
	defer sharedBus.Close()

	var broadcasts atomic.Int64
	unsubSpy := sharedBus.Subscribe(bus.TopicLiveSession, func(_ context.Context, _ bus.Event) {
		broadcasts.Add(1)
	})
	defer unsubSpy()

	nodeA := NewService(NewMemoryStore(), sharedBus, Config{
		NodeID:                "node-a",
		FlushInterval:         time.Hour,
		ActiveTTL:             2 * time.Minute,
		LiveBroadcastInterval: 15 * time.Second,
	})
	nodeB := NewService(NewMemoryStore(), sharedBus, Config{
		NodeID:                "node-b",
		FlushInterval:         time.Hour,
		ActiveTTL:             2 * time.Minute,
		LiveBroadcastInterval: 15 * time.Second,
	})

	ctx := context.Background()
	nodeA.Start(ctx)
	defer nodeA.Stop()
	nodeB.Start(ctx)
	defer nodeB.Stop()

	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", desc)
	}

	t0 := time.Unix(1_700_000_000, 0).UTC()

	// 1. First heartbeat broadcasts immediately; Node B observes Node A's active stream.
	nodeA.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  501,
		UserID:     11,
		ItemID:     100,
		PositionMS: 10_000,
		Paused:     false,
	}, t0)
	waitFor("initial broadcast on Node B", func() bool {
		return broadcasts.Load() == 1 && nodeB.ActiveCountForUser(11, t0) == 1
	})

	// 2. Heartbeat within 15s throttle window (no pause/item change) must NOT broadcast.
	nodeA.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  501,
		UserID:     11,
		ItemID:     100,
		PositionMS: 15_000,
		Paused:     false,
	}, t0.Add(5*time.Second))
	time.Sleep(25 * time.Millisecond)
	if got := broadcasts.Load(); got != 1 {
		t.Fatalf("expected throttled heartbeat not to broadcast, got %d broadcasts", got)
	}

	// 3. Pause toggle bypasses throttle and broadcasts immediately.
	nodeA.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  501,
		UserID:     11,
		ItemID:     100,
		PositionMS: 18_000,
		Paused:     true,
	}, t0.Add(8*time.Second))
	waitFor("pause toggle broadcast on Node B", func() bool {
		if broadcasts.Load() != 2 {
			return false
		}
		streams := nodeB.ActiveStreams(t0.Add(8 * time.Second))
		return len(streams) == 1 && streams[0].Paused && streams[0].NodeID == "node-a"
	})

	// 4. Item change bypasses throttle and broadcasts immediately.
	nodeA.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  501,
		UserID:     11,
		ItemID:     101,
		PositionMS: 1_000,
		Paused:     false,
	}, t0.Add(10*time.Second))
	waitFor("item change broadcast on Node B", func() bool {
		if broadcasts.Load() != 3 {
			return false
		}
		streams := nodeB.ActiveStreams(t0.Add(10 * time.Second))
		return len(streams) == 1 && streams[0].ItemID == 101 && !streams[0].Paused
	})

	// 5. Heartbeat 10s later (< 15s since t0+10s) stays throttled.
	nodeA.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  501,
		UserID:     11,
		ItemID:     101,
		PositionMS: 11_000,
		Paused:     false,
	}, t0.Add(20*time.Second))
	time.Sleep(25 * time.Millisecond)
	if got := broadcasts.Load(); got != 3 {
		t.Fatalf("expected heartbeat at +10s to stay throttled, got %d broadcasts", got)
	}

	// 6. Heartbeat at +15s since last broadcast triggers periodic broadcast.
	nodeA.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  501,
		UserID:     11,
		ItemID:     101,
		PositionMS: 16_000,
		Paused:     false,
	}, t0.Add(25*time.Second))
	waitFor("periodic throttle broadcast on Node B", func() bool {
		if broadcasts.Load() != 4 {
			return false
		}
		streams := nodeB.ActiveStreams(t0.Add(25 * time.Second))
		return len(streams) == 1 && streams[0].PositionMS == 16_000
	})

	// 7. ReportStopped broadcasts removal and clears Node B's active count.
	if _, err := nodeA.ReportStopped(ctx, 501, 11, 101, 16_000, 100_000, t0.Add(26*time.Second)); err != nil {
		t.Fatalf("ReportStopped: %v", err)
	}
	waitFor("stop removal on Node B", func() bool {
		return broadcasts.Load() == 5 && nodeB.ActiveCountForUser(11, t0.Add(26*time.Second)) == 0
	})
}

type errorInjectingStore struct {
	inner     *MemoryStore
	getErr    error
	upsertCnt atomic.Int64
}

func (e *errorInjectingStore) UpsertBatch(ctx context.Context, states []ItemState) error {
	e.upsertCnt.Add(1)
	return e.inner.UpsertBatch(ctx, states)
}

func (e *errorInjectingStore) Get(ctx context.Context, userID, itemID int64) (ItemState, bool, error) {
	if e.getErr != nil {
		return ItemState{}, false, e.getErr
	}
	return e.inner.Get(ctx, userID, itemID)
}

func TestTransientDBReadErrorNeverWipesWatchHistory(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	inner := NewMemoryStore()
	seed := ItemState{
		UserID:         7,
		ItemID:         42,
		Watched:        true,
		PositionMS:     12_345,
		PlayCount:      4,
		Favorite:       true,
		LastPlayedUnix: now.UnixMilli(),
	}
	if err := inner.UpsertBatch(ctx, []ItemState{seed}); err != nil {
		t.Fatalf("seed UpsertBatch: %v", err)
	}

	dbErr := errors.New("connection timeout")
	store := &errorInjectingStore{inner: inner, getErr: dbErr}
	svc := NewService(store, nil, Config{NodeID: "node-1", FlushInterval: time.Hour})

	var hookCalls atomic.Int64
	svc.OnDelta(func(ItemState) { hookCalls.Add(1) })

	// Critical writes must abort and propagate the read error without writing zeroed state.
	if _, err := svc.SetFavorite(ctx, 7, 42, false); !errors.Is(err, dbErr) {
		t.Fatalf("SetFavorite err = %v, want %v", err, dbErr)
	}
	if _, err := svc.SetWatched(ctx, 7, 42, false, now.Add(time.Second)); !errors.Is(err, dbErr) {
		t.Fatalf("SetWatched err = %v, want %v", err, dbErr)
	}
	if _, err := svc.ReportStopped(ctx, 1, 7, 42, 50_000, 1_000_000, now.Add(2*time.Second)); !errors.Is(err, dbErr) {
		t.Fatalf("ReportStopped err = %v, want %v", err, dbErr)
	}
	if got := store.upsertCnt.Load(); got != 0 {
		t.Fatalf("expected 0 UpsertBatch writes on Get errors, got %d", got)
	}
	if got := hookCalls.Load(); got != 0 {
		t.Fatalf("expected 0 DeltaHook calls on Get errors, got %d", got)
	}

	// Legacy store Flush fallback (no ProgressStore) must also abort on Get error without wiping state.
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID: 1, UserID: 7, ItemID: 42, PositionMS: 60_000,
	}, now.Add(3*time.Second))
	if err := svc.Flush(ctx); !errors.Is(err, dbErr) {
		t.Fatalf("legacy Flush err = %v, want %v", err, dbErr)
	}
	if got := store.upsertCnt.Load(); got != 0 {
		t.Fatalf("expected 0 UpsertBatch writes after failed legacy Flush, got %d", got)
	}

	// Verify persisted watch history is completely intact once DB recovers.
	store.getErr = nil
	got, ok, err := store.Get(ctx, 7, 42)
	if err != nil || !ok {
		t.Fatalf("store.Get after recovery: ok=%v err=%v", ok, err)
	}
	if got != seed {
		t.Fatalf("watch history mutated after transient DB error: got %+v, want %+v", got, seed)
	}
}

func TestSameSecondReportStoppedBeatsDelayedHeartbeat(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{NodeID: "node-1", FlushInterval: time.Hour})

	var progressCalls atomic.Int64
	svc.OnProgressDelta(func(ProgressDelta) { progressCalls.Add(1) })

	// Both timestamps fall within the exact same Unix second (1700000000.xxx).
	tHeartbeat := time.Unix(1_700_000_000, 200*int64(time.Millisecond)).UTC()
	tStopped := time.Unix(1_700_000_000, 500*int64(time.Millisecond)).UTC()

	// 1. ReportStopped commits completion (>=90%) at +500ms -> Watched=true, PositionMS=0.
	stopped, err := svc.ReportStopped(ctx, 100, 7, 42, 950_000, 1_000_000, tStopped)
	if err != nil {
		t.Fatalf("ReportStopped: %v", err)
	}
	if !stopped.Watched || stopped.PositionMS != 0 || stopped.LastPlayedUnix != tStopped.UnixMilli() {
		t.Fatalf("unexpected stopped state: %+v", stopped)
	}

	// 2. Delayed heartbeat from earlier in the same second (+200ms) and exact same ms (+500ms)
	// must NOT overwrite PositionMS or emit stale progress hooks.
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID: 100, UserID: 7, ItemID: 42, PositionMS: 880_000,
	}, tHeartbeat)
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID: 100, UserID: 7, ItemID: 42, PositionMS: 890_000,
	}, tStopped)
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := progressCalls.Load(); got != 0 {
		t.Fatalf("delayed heartbeats emitted %d progress hooks, want 0", got)
	}

	// 3. Even a direct out-of-order UpsertProgressBatch (e.g., in-flight flush from another node)
	// at <= stopped timestamp must NOT overwrite PositionMS or Watched.
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{
		{UserID: 7, ItemID: 42, PositionMS: 880_000, LastPlayedUnix: tHeartbeat.UnixMilli()},
		{UserID: 7, ItemID: 42, PositionMS: 890_000, LastPlayedUnix: tStopped.UnixMilli()},
	}); err != nil {
		t.Fatalf("UpsertProgressBatch: %v", err)
	}

	got, ok, err := store.Get(ctx, 7, 42)
	if err != nil || !ok {
		t.Fatalf("store.Get: ok=%v err=%v", ok, err)
	}
	if !got.Watched || got.PositionMS != 0 || got.PlayCount != 1 || got.LastPlayedUnix != tStopped.UnixMilli() {
		t.Fatalf("delayed same-second heartbeat clobbered stopped state: %+v", got)
	}

	// 4. A genuinely newer heartbeat in the same second (+750ms) IS accepted.
	tReplay := time.Unix(1_700_000_000, 750*int64(time.Millisecond)).UTC()
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID: 101, UserID: 7, ItemID: 42, PositionMS: 30_000,
	}, tReplay)
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush replay: %v", err)
	}
	got, _, _ = store.Get(ctx, 7, 42)
	if !got.Watched || got.PositionMS != 30_000 || got.LastPlayedUnix != tReplay.UnixMilli() {
		t.Fatalf("newer replay heartbeat was not applied cleanly: %+v", got)
	}
}

func TestStalePeerDeltaAndUpsertBatchDoNotClobberNewerState(t *testing.T) {
	ctx := context.Background()
	sharedBus := bus.NewMemoryBus("node-a")
	defer sharedBus.Close()

	store := NewMemoryStore()
	svc := NewService(store, sharedBus, Config{NodeID: "node-a", FlushInterval: time.Hour})
	svc.Start(ctx)
	defer svc.Stop()

	var mu sync.Mutex
	var hookStates []ItemState
	svc.OnDelta(func(st ItemState) {
		mu.Lock()
		hookStates = append(hookStates, st)
		mu.Unlock()
	})

	tNewer := time.Unix(1_700_000_010, 500*int64(time.Millisecond)).UTC()
	tStale := time.Unix(1_700_000_010, 100*int64(time.Millisecond)).UTC()

	// Commit newer stopped state locally on node-a.
	if _, err := svc.ReportStopped(ctx, 1, 7, 42, 950_000, 1_000_000, tNewer); err != nil {
		t.Fatalf("ReportStopped: %v", err)
	}

	// Stale UpsertBatch must not overwrite newer state in store.
	if err := store.UpsertBatch(ctx, []ItemState{{
		UserID: 7, ItemID: 42, Watched: false, PositionMS: 500_000, PlayCount: 0, LastPlayedUnix: tStale.UnixMilli(),
	}}); err != nil {
		t.Fatalf("stale UpsertBatch: %v", err)
	}
	got, _, _ := store.Get(ctx, 7, 42)
	if !got.Watched || got.PositionMS != 0 || got.LastPlayedUnix != tNewer.UnixMilli() {
		t.Fatalf("stale UpsertBatch clobbered newer state: %+v", got)
	}

	// Stale peer delta arriving over bus from node-b must be ignored and not emitted to local hooks.
	rawStale, err := json.Marshal(ItemState{
		UserID: 7, ItemID: 42, Watched: false, PositionMS: 500_000, LastPlayedUnix: tStale.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if err := sharedBus.Dispatch(ctx, bus.Event{
		Topic:     bus.TopicPlaystate,
		NodeID:    "node-b",
		Timestamp: tStale,
		Payload:   rawStale,
	}); err != nil {
		t.Fatalf("Dispatch stale peer delta: %v", err)
	}
	mu.Lock()
	count := len(hookStates)
	mu.Unlock()
	if count != 1 {
		t.Fatalf("expected stale peer delta to be ignored (hook count=1), got %d", count)
	}
}

func TestClearActiveStreamBroadcastsRemoval(t *testing.T) {
	ctx := context.Background()
	sharedBus := bus.NewMemoryBus("node-a")
	defer sharedBus.Close()

	nodeA := NewService(NewMemoryStore(), sharedBus, Config{NodeID: "node-a", FlushInterval: time.Hour})
	nodeB := NewService(NewMemoryStore(), sharedBus, Config{NodeID: "node-b", FlushInterval: time.Hour})
	nodeA.Start(ctx)
	nodeB.Start(ctx)
	defer nodeA.Stop()
	defer nodeB.Stop()

	now := time.Now().UTC()
	nodeA.ReportHeartbeat(ctx, ActiveStream{
		SessionID: 555, UserID: 7, ItemID: 42, AssetID: 100, Tier: "transcode", PositionMS: 12_000,
	}, now)

	deadline := time.Now().Add(time.Second)
	for len(nodeB.ActiveStreams(now)) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(nodeB.ActiveStreams(now)) != 1 {
		t.Fatalf("expected peer nodeB to observe active stream 555")
	}

	if !nodeA.ClearActiveStream(ctx, 555) {
		t.Fatal("expected ClearActiveStream(555) to return true")
	}
	if len(nodeA.ActiveStreams(now)) != 0 {
		t.Fatalf("nodeA still has active stream after ClearActiveStream")
	}
	deadline = time.Now().Add(time.Second)
	for len(nodeB.ActiveStreams(now)) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(nodeB.ActiveStreams(now)) != 0 {
		t.Fatalf("peer nodeB still has active stream after ClearActiveStream broadcast")
	}
}

func TestProgressBatchDeletedItemDoesNotPoisonSurvivingItems(t *testing.T) {
	if !strings.Contains(pgUpsertProgressBatchSQL, "JOIN catalog_items ci ON ci.id = u.item_id") {
		t.Fatalf("pgUpsertProgressBatchSQL must guard UNNEST with INNER JOIN catalog_items ci ON ci.id = u.item_id")
	}

	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{NodeID: "node-1", FlushInterval: time.Hour})

	now := time.Unix(1_700_000_000, 0).UTC()
	svc.ReportHeartbeat(ctx, ActiveStream{SessionID: 1, UserID: 7, ItemID: 101, PositionMS: 11_000}, now)
	svc.ReportHeartbeat(ctx, ActiveStream{SessionID: 2, UserID: 7, ItemID: 999, PositionMS: 99_000}, now.Add(time.Second))
	svc.ReportHeartbeat(ctx, ActiveStream{SessionID: 3, UserID: 8, ItemID: 102, PositionMS: 22_000}, now.Add(2*time.Second))

	// Item 999 is deleted/merged before Flush executes.
	store.MarkItemDeleted(999)

	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush failed on deleted item (poison pill): %v", err)
	}

	// Surviving items persisted cleanly, deleted item skipped, pending queue drained.
	st1, ok1, err := store.Get(ctx, 7, 101)
	if err != nil || !ok1 || st1.PositionMS != 11_000 {
		t.Fatalf("surviving item 101 = (%+v, %v, %v), want pos=11000", st1, ok1, err)
	}
	st2, ok2, err := store.Get(ctx, 8, 102)
	if err != nil || !ok2 || st2.PositionMS != 22_000 {
		t.Fatalf("surviving item 102 = (%+v, %v, %v), want pos=22000", st2, ok2, err)
	}
	if _, okDel, _ := store.Get(ctx, 7, 999); okDel {
		t.Fatal("deleted item 999 should have been silently skipped")
	}
	svc.pendingMu.Lock()
	remaining := len(svc.pendingProgress)
	svc.pendingMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected pendingProgress to drain to 0 after Flush, got %d", remaining)
	}
}

func TestSetFavoriteAndSetWatchedFalseSucceedDuringNewerHeartbeats(t *testing.T) {
	// Verify PGStore SQL decouples favorite & watched(false) from last_played_at.
	if strings.Contains(pgSetFavoriteStateSQL, "user_item_state.last_played_at") {
		t.Fatalf("pgSetFavoriteStateSQL must gate on favorite_updated_at, not last_played_at")
	}
	if strings.Contains(pgSetWatchedFalseSQL, "user_item_state.last_played_at") {
		t.Fatalf("pgSetWatchedFalseSQL must gate on watched_updated_at, not last_played_at")
	}

	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{NodeID: "node-1", FlushInterval: time.Hour})

	tSeed := time.Now().UTC().Add(-10 * time.Minute)
	if err := store.UpsertBatch(ctx, []ItemState{{
		UserID:         7,
		ItemID:         42,
		Watched:        true,
		Favorite:       false,
		PlayCount:      2,
		PositionMS:     10_000,
		LastPlayedUnix: tSeed.UnixMilli(),
	}}); err != nil {
		t.Fatalf("seed UpsertBatch: %v", err)
	}

	// Flush a playback heartbeat with a strictly newer (future-skewed) last_played_at.
	tHeartbeat := time.Now().UTC().Add(time.Hour)
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  301,
		UserID:     7,
		ItemID:     42,
		PositionMS: 75_000,
	}, tHeartbeat)
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush heartbeat: %v", err)
	}

	// SetFavorite must succeed even though DB last_played_at is 1h in the future.
	favSt, err := svc.SetFavorite(ctx, 7, 42, true)
	if err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if !favSt.Favorite || favSt.PositionMS != 75_000 {
		t.Fatalf("SetFavorite returned unexpected state: %+v", favSt)
	}
	got, ok, err := store.Get(ctx, 7, 42)
	if err != nil || !ok || !got.Favorite || got.PositionMS != 75_000 || got.LastPlayedUnix != tHeartbeat.UnixMilli() {
		t.Fatalf("store.Get after SetFavorite = %+v (ok=%v err=%v)", got, ok, err)
	}

	// SetWatched(false) with a timestamp older than the heartbeat's last_played_at
	// must also succeed without regressing PositionMS or LastPlayedUnix.
	tUnwatch := tSeed.Add(time.Minute)
	unwatchSt, err := svc.SetWatched(ctx, 7, 42, false, tUnwatch)
	if err != nil {
		t.Fatalf("SetWatched(false): %v", err)
	}
	if unwatchSt.Watched || !unwatchSt.Favorite || unwatchSt.PositionMS != 75_000 {
		t.Fatalf("SetWatched(false) returned unexpected state: %+v", unwatchSt)
	}
	got, ok, err = store.Get(ctx, 7, 42)
	if err != nil || !ok || got.Watched || !got.Favorite || got.PositionMS != 75_000 || got.LastPlayedUnix != tHeartbeat.UnixMilli() {
		t.Fatalf("store.Get after SetWatched(false) = %+v (ok=%v err=%v)", got, ok, err)
	}

	// A subsequent newer heartbeat must preserve Favorite=true and Watched=false.
	tNext := tHeartbeat.Add(15 * time.Second)
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  301,
		UserID:     7,
		ItemID:     42,
		PositionMS: 90_000,
	}, tNext)
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush next heartbeat: %v", err)
	}
	got, ok, _ = store.Get(ctx, 7, 42)
	if !ok || got.Watched || !got.Favorite || got.PositionMS != 90_000 || got.PlayCount != 2 {
		t.Fatalf("subsequent heartbeat clobbered favorite/watched: %+v", got)
	}
}

type blockingProgressStore struct {
	*MemoryStore
	sawDeadline atomic.Bool
	entered     chan struct{}
}

func (b *blockingProgressStore) UpsertProgressBatch(ctx context.Context, _ []ProgressDelta) error {
	if _, ok := ctx.Deadline(); ok {
		b.sawDeadline.Store(true)
	}
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestShutdownFlushRespectsTimeout(t *testing.T) {
	origTimeout := shutdownFlushTimeout
	shutdownFlushTimeout = 60 * time.Millisecond
	t.Cleanup(func() { shutdownFlushTimeout = origTimeout })

	store := &blockingProgressStore{
		MemoryStore: NewMemoryStore(),
		entered:     make(chan struct{}, 1),
	}
	svc := NewService(store, nil, Config{
		NodeID:        "node-timeout",
		FlushInterval: time.Hour,
	})

	ctx := context.Background()
	svc.Start(ctx)
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID:  1,
		UserID:     7,
		ItemID:     42,
		PositionMS: 12_000,
	}, time.Now().UTC())

	start := time.Now()
	svc.Stop()
	elapsed := time.Since(start)

	if !store.sawDeadline.Load() {
		t.Fatal("shutdown Flush context must carry a bounded timeout deadline")
	}
	if elapsed > time.Second {
		t.Fatalf("Stop took %v, expected bounded shutdown flush timeout", elapsed)
	}
}

func TestLastCriticalPrunesOldestWithoutRegressionWindow(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{NodeID: "node-prune-crit", FlushInterval: time.Hour})
	svc.maxCriticalEntries = 8

	base := time.Unix(1_700_000_000, 0).UTC()
	for i := int64(1); i <= 9; i++ {
		if _, err := svc.ReportStopped(ctx, i, 1, i, 950_000, 1_000_000, base.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("ReportStopped item %d: %v", i, err)
		}
	}

	svc.pendingMu.Lock()
	count := len(svc.lastCritical)
	_, hasOldest := svc.lastCritical[userItemKey{userID: 1, itemID: 1}]
	_, hasRecent := svc.lastCritical[userItemKey{userID: 1, itemID: 8}]
	_, hasNewest := svc.lastCritical[userItemKey{userID: 1, itemID: 9}]
	svc.pendingMu.Unlock()

	if count > 8 || count < 6 {
		t.Fatalf("expected pruned lastCritical count in [6,8], got %d", count)
	}
	if hasOldest {
		t.Fatal("expected oldest critical entry (item 1) to be pruned")
	}
	if !hasRecent || !hasNewest {
		t.Fatalf("expected recent critical entries to survive pruning (hasRecent=%v hasNewest=%v)", hasRecent, hasNewest)
	}

	// Delayed heartbeat for recently stopped item 8 must still be rejected (no regression window).
	var progressHookFired atomic.Int64
	svc.OnProgressDelta(func(ProgressDelta) { progressHookFired.Add(1) })
	svc.ReportHeartbeat(ctx, ActiveStream{
		SessionID: 8, UserID: 1, ItemID: 8, PositionMS: 800_000,
	}, base.Add(7*time.Second))
	if progressHookFired.Load() != 0 {
		t.Fatalf("delayed heartbeat for recently stopped item 8 was accepted after pruning")
	}
}

func TestRefreshContainerRollupsAndPlaybackEventSQL(t *testing.T) {
	// Verify RefreshContainerRollups reconciliation SQL targets user_container_state
	// with container_kind and NextUp last_watched_* columns in canonical lock order.
	for _, must := range []string{
		"WITH affected_containers AS",
		"co.parent_id AS container_id",
		"co.series_id AS container_id",
		"ci.kind AS container_kind",
		"ci.deleted_at IS NULL",
		"child_ci.deleted_at IS NULL",
		"AS watched_count",
		"MAX(cc.last_played_at) AS last_played_at",
		"last_watched_item_id",
		"last_watched_group_num",
		"last_watched_item_num",
		"last_watched_at",
		"cc.last_played_at DESC NULLS LAST",
		"cc.group_num DESC",
		"cc.item_num DESC",
		"cc.item_id DESC",
		"ORDER BY user_id ASC, container_id ASC, scheme ASC",
		"INSERT INTO user_container_state",
		"ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET",
	} {
		if !strings.Contains(pgRefreshContainerRollupsSQL, must) {
			t.Errorf("pgRefreshContainerRollupsSQL missing %q:\n%s", must, pgRefreshContainerRollupsSQL)
		}
	}

	for _, must := range []string{
		"WITH ordered AS MATERIALIZED",
		"ORDER BY container_id ASC",
		"pg_advisory_xact_lock(",
		"hashtextextended(",
	} {
		if !strings.Contains(pgLockContainerRollupsSQL, must) {
			t.Errorf("pgLockContainerRollupsSQL missing %q:\n%s", must, pgLockContainerRollupsSQL)
		}
	}
	for name, stmt := range map[string]string{
		"pgSetFavoriteStateSQL":       pgSetFavoriteStateSQL,
		"pgSetWatchedTrueSQL":         pgSetWatchedTrueSQL,
		"pgSetWatchedFalseSQL":        pgSetWatchedFalseSQL,
		"pgRecordStoppedCompletedSQL": pgRecordStoppedCompletedSQL,
		"pgRecordStoppedProgressSQL":  pgRecordStoppedProgressSQL,
	} {
		if !strings.Contains(stmt, "now())") || !strings.Contains(stmt, "COALESCE($") {
			t.Errorf("%s should fallback to PG server now() via COALESCE($ts::timestamptz, now()):\n%s", name, stmt)
		}
	}

	// Verify playback_events insert SQL matches PlaybackEvent fields.
	for _, must := range []string{
		"INSERT INTO playback_events",
		"user_id, item_id, asset_id, session_id, event_kind",
		"position_ms, duration_ms, client_name, device_id, delivery_tier",
		"NULLIF($3::bigint, 0)",
		"NULLIF($4::bigint, 0)",
	} {
		if !strings.Contains(pgInsertPlaybackEventSQL, must) {
			t.Errorf("pgInsertPlaybackEventSQL missing %q:\n%s", must, pgInsertPlaybackEventSQL)
		}
	}

	// Verify nil-pool / empty-input guards do not panic or error.
	ctx := context.Background()
	store := NewPGStore(nil)
	if err := store.RefreshContainerRollups(ctx, 7, nil); err != nil {
		t.Fatalf("RefreshContainerRollups(nil pool, empty) = %v, want nil", err)
	}
	if err := store.RefreshContainerRollups(ctx, 0, []int64{1}); err != nil {
		t.Fatalf("RefreshContainerRollups(userID=0) = %v, want nil", err)
	}
	if err := RefreshUserContainerStateTx(ctx, nil, 7, []int64{1}); err != nil {
		t.Fatalf("RefreshUserContainerStateTx(nil tx) = %v, want nil", err)
	}
	if err := RefreshUserContainerStateTx(ctx, nil, 0, nil); err != nil {
		t.Fatalf("RefreshUserContainerStateTx(empty) = %v, want nil", err)
	}
	if err := RefreshUserContainerStateByContainerIDsTx(ctx, nil, 7, []int64{10, 20}); err != nil {
		t.Fatalf("RefreshUserContainerStateByContainerIDsTx(nil tx) = %v, want nil", err)
	}
	if err := RefreshUserContainerStateByContainerIDsTx(ctx, nil, 0, nil); err != nil {
		t.Fatalf("RefreshUserContainerStateByContainerIDsTx(empty) = %v, want nil", err)
	}
	for _, must := range []string{
		"pg_advisory_xact_lock",
		"'goby_ucs:' || $1::bigint::text || ':' || container_id::text",
		"ORDER BY container_id ASC",
	} {
		if !strings.Contains(pgLockContainerRollupsByIDsSQL, must) {
			t.Errorf("pgLockContainerRollupsByIDsSQL missing %q:\n%s", must, pgLockContainerRollupsByIDsSQL)
		}
	}
	for _, must := range []string{
		"FROM user_container_state ucs",
		"UNION",
		"FROM catalog_orderings co",
		"DELETE FROM user_container_state ucs",
		"INSERT INTO user_container_state",
	} {
		if !strings.Contains(pgRefreshContainerRollupsByIDsSQL, must) {
			t.Errorf("pgRefreshContainerRollupsByIDsSQL missing %q:\n%s", must, pgRefreshContainerRollupsByIDsSQL)
		}
	}
	if err := store.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:       7,
		ItemID:       42,
		AssetID:      99,
		SessionID:    100,
		EventKind:    "stop",
		PositionMS:   12_000,
		DurationMS:   60_000,
		ClientName:   "goby-web",
		DeviceID:     "dev-1",
		DeliveryTier: "direct_play",
	}); err != nil {
		t.Fatalf("RecordPlaybackEvent(nil pool) = %v, want nil", err)
	}
}

func TestRecordPeerCriticalAcceptsFavoriteAndUnwatchWithOlderLastPlayed(t *testing.T) {
	ctx := context.Background()
	sharedBus := bus.NewMemoryBus("node-a")
	defer sharedBus.Close()

	store := NewMemoryStore()
	svc := NewService(store, sharedBus, Config{NodeID: "node-a", FlushInterval: time.Hour})
	svc.Start(ctx)
	defer svc.Stop()

	var mu sync.Mutex
	var hookStates []ItemState
	svc.OnDelta(func(st ItemState) {
		mu.Lock()
		hookStates = append(hookStates, st)
		mu.Unlock()
	})

	tEarlier := time.Unix(1_700_000_000, 0).UTC()
	tStop := tEarlier.Add(30 * time.Second)
	tFav := tStop.Add(2 * time.Second)
	tUnwatch := tStop.Add(4 * time.Second)
	tStale := tStop.Add(-5 * time.Second)

	// 1. Local node commits ReportStopped at tStop -> sets lastCritical to tStop.
	stopped, err := svc.ReportStopped(ctx, 10, 7, 42, 950_000, 1_000_000, tStop)
	if err != nil {
		t.Fatalf("ReportStopped: %v", err)
	}
	if stopped.EventUnixMS != tStop.UnixMilli() {
		t.Fatalf("stopped.EventUnixMS = %d, want %d", stopped.EventUnixMS, tStop.UnixMilli())
	}

	// 2. Peer sends SetFavorite(true) with EventUnixMS > tStop even though LastPlayedUnix < tStop.
	rawFav, err := json.Marshal(ItemState{
		UserID:         7,
		ItemID:         42,
		Watched:        true,
		Favorite:       true,
		PlayCount:      1,
		LastPlayedUnix: tEarlier.UnixMilli(),
		EventUnixMS:    tFav.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("marshal fav: %v", err)
	}
	if err := sharedBus.Dispatch(ctx, bus.Event{
		Topic:     bus.TopicPlaystate,
		NodeID:    "node-b",
		Timestamp: tFav,
		Payload:   rawFav,
	}); err != nil {
		t.Fatalf("dispatch peer fav: %v", err)
	}

	// 3. Peer sends SetWatched(false) with EventUnixMS > tFav even though LastPlayedUnix < tStop.
	rawUnwatch, err := json.Marshal(ItemState{
		UserID:         7,
		ItemID:         42,
		Watched:        false,
		Favorite:       true,
		PlayCount:      1,
		LastPlayedUnix: tEarlier.UnixMilli(),
		EventUnixMS:    tUnwatch.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("marshal unwatch: %v", err)
	}
	if err := sharedBus.Dispatch(ctx, bus.Event{
		Topic:     bus.TopicPlaystate,
		NodeID:    "node-b",
		Timestamp: tUnwatch,
		Payload:   rawUnwatch,
	}); err != nil {
		t.Fatalf("dispatch peer unwatch: %v", err)
	}

	// 4. Stale peer event with EventUnixMS < tUnwatch must still be rejected.
	rawStale, err := json.Marshal(ItemState{
		UserID:         7,
		ItemID:         42,
		Watched:        true,
		Favorite:       false,
		LastPlayedUnix: tStop.UnixMilli(),
		EventUnixMS:    tStale.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("marshal stale: %v", err)
	}
	if err := sharedBus.Dispatch(ctx, bus.Event{
		Topic:     bus.TopicPlaystate,
		NodeID:    "node-b",
		Timestamp: tStale,
		Payload:   rawStale,
	}); err != nil {
		t.Fatalf("dispatch stale peer: %v", err)
	}

	mu.Lock()
	got := append([]ItemState(nil), hookStates...)
	mu.Unlock()

	if len(got) != 3 {
		t.Fatalf("expected 3 hook calls (local stop + peer fav + peer unwatch, stale rejected), got %d: %+v", len(got), got)
	}
	if !got[1].Favorite || got[1].EventUnixMS != tFav.UnixMilli() {
		t.Fatalf("peer SetFavorite hook mismatch: %+v", got[1])
	}
	if got[2].Watched || !got[2].Favorite || got[2].EventUnixMS != tUnwatch.UnixMilli() {
		t.Fatalf("peer SetWatched(false) hook mismatch: %+v", got[2])
	}
}

func TestTelemetryBatcherMicroBatchFlushAndGracefulStop(t *testing.T) {
	// Verify bulk UNNEST SQL structure for playback_events.
	for _, must := range []string{
		"INSERT INTO playback_events",
		"FROM unnest(",
		"NULLIF(u.asset_id, 0)",
		"NULLIF(u.session_id, 0)",
		"$10::text[]",
	} {
		if !strings.Contains(pgInsertPlaybackEventBatchSQL, must) {
			t.Errorf("pgInsertPlaybackEventBatchSQL missing %q:\n%s", must, pgInsertPlaybackEventBatchSQL)
		}
	}

	var (
		mu      sync.Mutex
		batches [][]PlaybackEvent
		total   atomic.Int64
	)
	store := NewPGStore(nil)
	store.telemetryBatchSize = 4
	store.telemetryFlushInterval = 40 * time.Millisecond
	store.telemetryQueueSize = 64
	store.telemetryFlushFn = func(_ context.Context, batch []PlaybackEvent) error {
		mu.Lock()
		batches = append(batches, batch)
		mu.Unlock()
		total.Add(int64(len(batch)))
		return nil
	}

	ctx := context.Background()

	// 1. When telemetry is not running, RecordPlaybackEvent falls back to direct single-row insert.
	if err := store.RecordPlaybackEvent(ctx, PlaybackEvent{UserID: 1, ItemID: 10, EventKind: "start"}); err != nil {
		t.Fatalf("direct fallback RecordPlaybackEvent: %v", err)
	}
	if got := total.Load(); got != 1 {
		t.Fatalf("direct fallback flushed %d events, want 1", got)
	}

	// Reset recorded batches and wire store into Service so Start/Stop manage telemetry lifecycle.
	mu.Lock()
	batches = nil
	mu.Unlock()
	total.Store(0)

	svc := NewService(store, nil, Config{NodeID: "node-telem", FlushInterval: time.Hour})
	svc.Start(ctx)

	// 2. Enqueue 5 events: first 4 must flush immediately on batch-size threshold,
	//    remaining 1 must flush on periodic timer.
	for i := int64(1); i <= 5; i++ {
		if err := store.RecordPlaybackEvent(ctx, PlaybackEvent{
			UserID:     7,
			ItemID:     i,
			EventKind:  "stop",
			PositionMS: i * 1000,
		}); err != nil {
			t.Fatalf("RecordPlaybackEvent(%d): %v", i, err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for total.Load() < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := total.Load(); got != 5 {
		t.Fatalf("expected 5 flushed events after threshold + timer, got %d", got)
	}
	mu.Lock()
	firstBatchLen := len(batches[0])
	mu.Unlock()
	if firstBatchLen != 4 {
		t.Fatalf("first micro-batch size = %d, want 4", firstBatchLen)
	}

	// 3. Enqueue 3 more events (< batchSize, with long timer) and immediately call svc.Stop().
	//    Graceful shutdown must drain and flush all 3 buffered events before Stop() returns.
	for i := int64(6); i <= 8; i++ {
		if err := store.RecordPlaybackEvent(ctx, PlaybackEvent{
			UserID:     7,
			ItemID:     i,
			EventKind:  "watched",
			PositionMS: 0,
		}); err != nil {
			t.Fatalf("RecordPlaybackEvent(%d): %v", i, err)
		}
	}
	svc.Stop()

	if got := total.Load(); got != 8 {
		t.Fatalf("expected Stop() to drain all 8 buffered events, got %d", got)
	}
	if store.telemetryRunning.Load() {
		t.Fatal("telemetryRunning should be false after Service.Stop()")
	}

	// 4. Non-blocking drop when buffer is full so telemetry never stalls stop storms.
	blockCh := make(chan struct{})
	entered := make(chan struct{}, 1)
	dropStore := NewPGStore(nil)
	dropStore.telemetryBatchSize = 1
	dropStore.telemetryFlushInterval = time.Hour
	dropStore.telemetryQueueSize = 2
	dropStore.telemetryFlushFn = func(_ context.Context, _ []PlaybackEvent) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-blockCh
		return nil
	}
	dropStore.StartTelemetry(ctx)
	_ = dropStore.RecordPlaybackEvent(ctx, PlaybackEvent{UserID: 1, ItemID: 1, EventKind: "stop"})
	<-entered
	start := time.Now()
	for i := int64(2); i <= 50; i++ {
		if err := dropStore.RecordPlaybackEvent(ctx, PlaybackEvent{UserID: 1, ItemID: i, EventKind: "stop"}); err != nil {
			t.Fatalf("overflow RecordPlaybackEvent(%d): %v", i, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("full telemetry buffer stalled RecordPlaybackEvent for %v", elapsed)
	}
	close(blockCh)
	if err := dropStore.StopTelemetry(ctx); err != nil {
		t.Fatalf("StopTelemetry: %v", err)
	}
}

type spyTxBus struct {
	*bus.MemoryBus
	pubCount    atomic.Int64
	txPubCount  atomic.Int64
	lastPayload atomic.Value
}

func (s *spyTxBus) Publish(ctx context.Context, topic bus.Topic, payload any) error {
	if topic == bus.TopicPlaystate {
		s.pubCount.Add(1)
		s.lastPayload.Store(payload)
	}
	return s.MemoryBus.Publish(ctx, topic, payload)
}

func (s *spyTxBus) PublishTx(_ context.Context, _ pgx.Tx, topic bus.Topic, payload any) (int64, error) {
	if topic == bus.TopicPlaystate {
		s.txPubCount.Add(1)
		s.lastPayload.Store(payload)
	}
	return 1, nil
}

type txAwareFieldStore struct {
	*MemoryStore
	txPub TxEventPublisher
}

func (t *txAwareFieldStore) SetTxPublisher(pub TxEventPublisher) {
	t.txPub = pub
}

func (t *txAwareFieldStore) PublishesPlaystateInTx() bool {
	return t.txPub != nil
}

func TestPublishesPlaystateInTxSkipsDuplicateExternalPublish(t *testing.T) {
	ctx := context.Background()

	// 1. PGStore auto-wiring in NewService when eventBus implements TxEventPublisher.
	memBus := bus.NewMemoryBus("node-mem")
	defer memBus.Close()
	pgNoTx := NewPGStore(nil)
	_ = NewService(pgNoTx, memBus, Config{NodeID: "node-mem"})
	if pgNoTx.PublishesPlaystateInTx() {
		t.Fatal("PGStore.PublishesPlaystateInTx() should be false with non-transactional MemoryBus")
	}

	txBus := &spyTxBus{MemoryBus: bus.NewMemoryBus("node-tx")}
	defer txBus.Close()
	pgWithTx := NewPGStore(nil)
	_ = NewService(pgWithTx, txBus, Config{NodeID: "node-tx"})
	if !pgWithTx.PublishesPlaystateInTx() {
		t.Fatal("PGStore.PublishesPlaystateInTx() should be true when wired with TxEventPublisher")
	}

	// 2. Service skips redundant external eventBus.Publish when store publishes in tx.
	inTxStore := &txAwareFieldStore{MemoryStore: NewMemoryStore()}
	svcInTx := NewService(inTxStore, txBus, Config{NodeID: "node-tx", FlushInterval: time.Hour})
	if !inTxStore.PublishesPlaystateInTx() {
		t.Fatal("expected NewService to auto-wire SetTxPublisher on txAwareFieldStore")
	}

	var localHooks atomic.Int64
	svcInTx.OnDelta(func(st ItemState) {
		if st.EventUnixMS <= 0 {
			t.Errorf("expected EventUnixMS > 0 in local hook, got %+v", st)
		}
		localHooks.Add(1)
	})

	now := time.Unix(1_700_000_000, 0).UTC()
	if _, err := svcInTx.ReportStopped(ctx, 1, 7, 42, 950_000, 1_000_000, now); err != nil {
		t.Fatalf("ReportStopped: %v", err)
	}
	if _, err := svcInTx.SetWatched(ctx, 7, 42, false, now.Add(time.Second)); err != nil {
		t.Fatalf("SetWatched(false): %v", err)
	}
	if _, err := svcInTx.SetFavorite(ctx, 7, 42, true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}

	if got := localHooks.Load(); got != 3 {
		t.Fatalf("local hooks fired %d times, want 3", got)
	}
	if got := txBus.pubCount.Load(); got != 0 {
		t.Fatalf("expected 0 external TopicPlaystate publishes when store publishes in tx, got %d", got)
	}

	// 3. When store does NOT publish in tx, Service publishes every critical transition externally.
	plainBus := &spyTxBus{MemoryBus: bus.NewMemoryBus("node-plain")}
	defer plainBus.Close()
	svcPlain := NewService(NewMemoryStore(), plainBus, Config{NodeID: "node-plain", FlushInterval: time.Hour})
	if _, err := svcPlain.ReportStopped(ctx, 2, 7, 43, 50_000, 1_000_000, now); err != nil {
		t.Fatalf("plain ReportStopped: %v", err)
	}
	if _, err := svcPlain.SetWatched(ctx, 7, 43, true, now.Add(time.Second)); err != nil {
		t.Fatalf("plain SetWatched: %v", err)
	}
	if _, err := svcPlain.SetFavorite(ctx, 7, 43, true); err != nil {
		t.Fatalf("plain SetFavorite: %v", err)
	}
	if got := plainBus.pubCount.Load(); got != 3 {
		t.Fatalf("expected 3 external TopicPlaystate publishes for non-tx store, got %d", got)
	}
}
