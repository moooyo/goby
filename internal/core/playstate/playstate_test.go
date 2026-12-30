package playstate

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

type countingPGStore struct {
	*PGStore
	batches atomic.Int64
	gets    atomic.Int64
}

func (c *countingPGStore) UpsertBatch(ctx context.Context, states []ItemState) error {
	c.batches.Add(1)
	return c.PGStore.UpsertBatch(ctx, states)
}

func (c *countingPGStore) UpsertProgressBatch(ctx context.Context, deltas []ProgressDelta) error {
	c.batches.Add(1)
	return c.PGStore.UpsertProgressBatch(ctx, deltas)
}

func (c *countingPGStore) Get(ctx context.Context, userID, itemID int64) (ItemState, bool, error) {
	c.gets.Add(1)
	return c.PGStore.Get(ctx, userID, itemID)
}

func (c *countingPGStore) BatchCount() int { return int(c.batches.Load()) }
func (c *countingPGStore) GetCount() int64 { return c.gets.Load() }

func TestWriteThroughCoalescingAndReadYourWrites(t *testing.T) {
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "")
	store := &countingPGStore{PGStore: NewPGStore(pool)}

	svc := NewService(store, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     time.Minute,
	})

	var lastHook ItemState
	svc.OnDelta(func(st ItemState) { lastHook = st })

	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()

	admitted, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID:     100,
		UserID:            7,
		ItemID:            42,
		AssetID:           99,
		LogicalDurationMS: 1_000_000,
		Tier:              "cmaf_remux",
		Now:               now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}

	// 10 rapid continuous-seek heartbeats must coalesce into 0 immediate DB writes,
	// while synchronously updating the write-through hook for Read-Your-Writes.
	for i := 1; i <= 10; i++ {
		res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
			PlaybackID:    admitted.PlaybackID,
			AuthSessionID: 100,
			UserID:        7,
			ItemID:        42,
			AssetID:       99,
			Tier:          "cmaf_remux",
			EventSeq:      int64(i),
			PositionMS:    int64(i * 15_000),
			Presented:     true,
			Now:           now.Add(time.Duration(i) * time.Second),
		})
		if !res.Accepted {
			t.Fatalf("ReportPlaybackProgress[%d]: %+v", i, res)
		}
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

	// StopPlayback at >=90% marks watched immediately and removes active stream.
	stopped, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID:        admitted.PlaybackID,
		AuthSessionID:     100,
		UserID:            7,
		ItemID:            42,
		EventSeq:          11,
		PositionMS:        950_000,
		LogicalDurationMS: 1_000_000,
		Reason:            StopReasonNormal,
		Now:               now.Add(20 * time.Second),
	})
	if err != nil {
		t.Fatalf("StopPlayback: %v", err)
	}
	if !stopped.State.Watched || stopped.State.PositionMS != 0 || stopped.State.PlayCount != 1 {
		t.Fatalf("unexpected stopped state: %+v", stopped.State)
	}
	if got := svc.ActiveCountForUser(7, now.Add(21*time.Second)); got != 0 {
		t.Fatalf("expected 0 active streams after stop, got %d", got)
	}
}

func TestHeartbeatZeroDBReadsAndProgressHooks(t *testing.T) {
	pool := pgtest.Open(t)
	for uid := int64(1); uid <= 3; uid++ {
		pgtest.SeedUser(t, pool, uid, "", "")
	}
	for iid := int64(10); iid <= 13; iid++ {
		pgtest.SeedItem(t, pool, iid, 1, "movie", "")
	}
	store := &countingPGStore{PGStore: NewPGStore(pool)}
	svc := NewService(store, Config{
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
	admittedIDs := make(map[[3]int64]int64)
	for i := 1; i <= 50; i++ {
		sessID := int64(100 + i%5)
		userID := int64(1 + i%3)
		itemID := int64(10 + i%4)
		k := [3]int64{sessID, userID, itemID}
		pid, ok := admittedIDs[k]
		if !ok {
			adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
				AuthSessionID: sessID,
				UserID:        userID,
				ItemID:        itemID,
				Now:           now,
			})
			if err != nil {
				t.Fatalf("AdmitPlayback: %v", err)
			}
			pid = adm.PlaybackID
			admittedIDs[k] = pid
		}
		res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
			PlaybackID:    pid,
			AuthSessionID: sessID,
			UserID:        userID,
			ItemID:        itemID,
			PositionMS:    int64(i * 1000),
			Presented:     true,
			Now:           now.Add(time.Duration(i) * time.Second),
		})
		if !res.Accepted {
			t.Fatalf("ReportPlaybackProgress[%d]: %+v", i, res)
		}
	}

	if got := store.GetCount(); got != 0 {
		t.Fatalf("ReportPlaybackProgress executed %d store.Get calls, want 0", got)
	}
	if got := store.BatchCount(); got != 0 {
		t.Fatalf("ReportPlaybackProgress executed %d store batches before Flush, want 0", got)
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
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedUser(t, pool, 9, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "")
	pgtest.SeedItem(t, pool, 99, 1, "movie", "")
	store := NewPGStore(pool)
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

	svc := NewService(store, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     time.Minute,
	})

	adm1, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 200, UserID: 7, ItemID: 42, Now: now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback 7/42: %v", err)
	}

	// Heartbeat + Flush must never clobber Watched, Favorite, or PlayCount.
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID:    adm1.PlaybackID,
		AuthSessionID: 200,
		UserID:        7,
		ItemID:        42,
		PositionMS:    90_000,
		EventSeq:      1,
		Presented:     true,
		Now:           now.Add(5 * time.Second),
	})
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
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID:    adm1.PlaybackID,
		AuthSessionID: 200,
		UserID:        7,
		ItemID:        42,
		PositionMS:    120_000,
		EventSeq:      2,
		Presented:     true,
		Now:           now.Add(10 * time.Second),
	})
	favSt, err := svc.SetFavorite(ctx, 7, 42, false)
	if err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if favSt.Favorite || !favSt.Watched || favSt.PlayCount != 3 || favSt.PositionMS != 120_000 {
		t.Fatalf("SetFavorite lost pending position or metadata: %+v", favSt)
	}

	adm2, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 201, UserID: 9, ItemID: 99, Now: now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback 9/99: %v", err)
	}

	// Concurrent heartbeats + Flush + SetFavorite/SetWatched must never lose Favorite/Watched.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= 100; i++ {
			svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
				PlaybackID:    adm2.PlaybackID,
				AuthSessionID: 201,
				UserID:        9,
				ItemID:        99,
				PositionMS:    int64(i * 1000),
				EventSeq:      int64(i),
				Presented:     true,
				Now:           now.Add(time.Duration(i) * time.Second),
			})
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

	// Also verify custom Store without ProgressStore: zero Get in ReportPlaybackProgress, merges cleanly on Flush.
	legacy := &legacyOnlyStore{
		data: map[userItemKey]ItemState{
			{userID: 5, itemID: 55}: {
				UserID: 5, ItemID: 55, Watched: true, Favorite: true, PlayCount: 2, LastPlayedUnix: now.UnixMilli(),
			},
		},
	}
	legacySvc := NewService(legacy, Config{NodeID: "node-legacy", FlushInterval: time.Hour})
	legacyAdm, err := legacySvc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 300, UserID: 5, ItemID: 55, Now: now,
	})
	if err != nil {
		t.Fatalf("legacy AdmitPlayback: %v", err)
	}
	legacySvc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: legacyAdm.PlaybackID, AuthSessionID: 300, UserID: 5, ItemID: 55, PositionMS: 45_000, EventSeq: 1, Presented: true, Now: now.Add(10 * time.Second),
	})
	if legacy.gets.Load() != 0 {
		t.Fatalf("legacy ReportPlaybackProgress called Get %d times, want 0", legacy.gets.Load())
	}
	if err := legacySvc.Flush(ctx); err != nil {
		t.Fatalf("legacy Flush: %v", err)
	}
	lst, ok, _ := legacy.Get(ctx, 5, 55)
	if !ok || !lst.Watched || !lst.Favorite || lst.PlayCount != 2 || lst.PositionMS != 45_000 {
		t.Fatalf("legacy Flush did not preserve metadata: %+v", lst)
	}
}

type errorInjectingStore struct {
	inner     Store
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
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "")
	inner := NewPGStore(pool)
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
	svc := NewService(store, Config{NodeID: "node-1", FlushInterval: time.Hour})

	var hookCalls atomic.Int64
	svc.OnDelta(func(ItemState) { hookCalls.Add(1) })

	// Critical writes must abort and propagate the read error without writing zeroed state.
	if _, err := svc.SetFavorite(ctx, 7, 42, false); !errors.Is(err, dbErr) {
		t.Fatalf("SetFavorite err = %v, want %v", err, dbErr)
	}
	if _, err := svc.SetWatched(ctx, 7, 42, false, now.Add(time.Second)); !errors.Is(err, dbErr) {
		t.Fatalf("SetWatched err = %v, want %v", err, dbErr)
	}
	adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 1, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000, Now: now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}
	presented := true
	if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID:        adm.PlaybackID,
		AuthSessionID:     1,
		UserID:            7,
		ItemID:            42,
		PositionMS:        50_000,
		LogicalDurationMS: 1_000_000,
		Reason:            StopReasonNormal,
		Presented:         &presented,
		Now:               now.Add(2 * time.Second),
	}); !errors.Is(err, dbErr) {
		t.Fatalf("StopPlayback err = %v, want %v", err, dbErr)
	}
	if got := store.upsertCnt.Load(); got != 0 {
		t.Fatalf("expected 0 UpsertBatch writes on Get errors, got %d", got)
	}
	if got := hookCalls.Load(); got != 0 {
		t.Fatalf("expected 0 DeltaHook calls on Get errors, got %d", got)
	}

	// Store Flush fallback (no ProgressStore) must also abort on Get error without wiping state.
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: adm.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42, PositionMS: 60_000, EventSeq: 1, Presented: true, Now: now.Add(3 * time.Second),
	})
	if err := svc.Flush(ctx); !errors.Is(err, dbErr) {
		t.Fatalf("Flush fallback err = %v, want %v", err, dbErr)
	}
	if got := store.upsertCnt.Load(); got != 0 {
		t.Fatalf("expected 0 UpsertBatch writes after failed Flush fallback, got %d", got)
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

func TestSameSecondStopPlaybackBeatsDelayedProgress(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "")
	store := NewPGStore(pool)
	svc := NewService(store, Config{NodeID: "node-1", FlushInterval: time.Hour})

	var progressCalls atomic.Int64
	svc.OnProgressDelta(func(ProgressDelta) { progressCalls.Add(1) })

	// Both timestamps fall within the exact same Unix second (1700000000.xxx).
	tHeartbeat := time.Unix(1_700_000_000, 200*int64(time.Millisecond)).UTC()
	tStopped := time.Unix(1_700_000_000, 500*int64(time.Millisecond)).UTC()

	// 1. StopPlayback commits completion (>=90%) at +500ms -> Watched=true, PositionMS=0.
	adm1, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 100, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000, Now: tHeartbeat,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback 1: %v", err)
	}
	presented := true
	stopped, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID:        adm1.PlaybackID,
		AuthSessionID:     100,
		UserID:            7,
		ItemID:            42,
		PositionMS:        950_000,
		LogicalDurationMS: 1_000_000,
		Reason:            StopReasonNormal,
		Presented:         &presented,
		Now:               tStopped,
	})
	if err != nil {
		t.Fatalf("StopPlayback: %v", err)
	}
	if !stopped.State.Watched || stopped.State.PositionMS != 0 || stopped.State.LastPlayedUnix != tStopped.UnixMilli() {
		t.Fatalf("unexpected stopped state: %+v", stopped.State)
	}

	// 2. Delayed progress from earlier in the same second (+200ms) and exact same ms (+500ms)
	// must NOT overwrite PositionMS or emit stale progress hooks.
	adm2, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 101, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000, Now: tHeartbeat,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback 2: %v", err)
	}
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: adm2.PlaybackID, AuthSessionID: 101, UserID: 7, ItemID: 42, PositionMS: 880_000, EventSeq: 1, Presented: true, Now: tHeartbeat,
	})
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: adm2.PlaybackID, AuthSessionID: 101, UserID: 7, ItemID: 42, PositionMS: 890_000, EventSeq: 2, Presented: true, Now: tStopped,
	})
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
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: adm2.PlaybackID, AuthSessionID: 101, UserID: 7, ItemID: 42, PositionMS: 30_000, EventSeq: 3, Presented: true, Now: tReplay,
	})
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush replay: %v", err)
	}
	got, _, _ = store.Get(ctx, 7, 42)
	if !got.Watched || got.PositionMS != 30_000 || got.LastPlayedUnix != tReplay.UnixMilli() {
		t.Fatalf("newer replay heartbeat was not applied cleanly: %+v", got)
	}
}

func TestStaleUpsertBatchDoesNotClobberNewerState(t *testing.T) {
	ctx := context.Background()

	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "")
	store := NewPGStore(pool)
	svc := NewService(store, Config{NodeID: "node-a", FlushInterval: time.Hour})
	svc.Start(ctx)
	defer svc.Stop()

	var mu sync.Mutex
	var hookStates []ItemState
	svc.OnDelta(func(st ItemState) {
		mu.Lock()
		hookStates = append(hookStates, st)
		mu.Unlock()
	})
	var liveChanges atomic.Int32
	svc.OnLiveSessionChanged(func() {
		liveChanges.Add(1)
	})

	tNewer := time.Unix(1_700_000_010, 500*int64(time.Millisecond)).UTC()
	tStale := time.Unix(1_700_000_010, 100*int64(time.Millisecond)).UTC()

	// Commit newer stopped state locally on node-a.
	adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 1, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000, Now: tNewer,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}
	presented := true
	if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID:        adm.PlaybackID,
		AuthSessionID:     1,
		UserID:            7,
		ItemID:            42,
		PositionMS:        950_000,
		LogicalDurationMS: 1_000_000,
		Reason:            StopReasonNormal,
		Presented:         &presented,
		Now:               tNewer,
	}); err != nil {
		t.Fatalf("StopPlayback: %v", err)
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

	mu.Lock()
	count := len(hookStates)
	mu.Unlock()
	if count != 1 {
		t.Fatalf("expected hook count=1, got %d", count)
	}
	if liveChanges.Load() < 2 {
		t.Fatalf("expected OnLiveSessionChanged to fire on admit and stop, got %d", liveChanges.Load())
	}
}

func TestProgressBatchDeletedItemDoesNotPoisonSurvivingItems(t *testing.T) {
	if !strings.Contains(pgUpsertProgressBatchSQL, "JOIN catalog_items ci ON ci.id = u.item_id") {
		t.Fatalf("pgUpsertProgressBatchSQL must guard UNNEST with INNER JOIN catalog_items ci ON ci.id = u.item_id")
	}

	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedUser(t, pool, 8, "", "")
	pgtest.SeedItem(t, pool, 101, 1, "movie", "")
	pgtest.SeedItem(t, pool, 102, 1, "movie", "")
	pgtest.SeedItem(t, pool, 999, 1, "movie", "")
	store := NewPGStore(pool)
	svc := NewService(store, Config{NodeID: "node-1", FlushInterval: time.Hour})

	now := time.Unix(1_700_000_000, 0).UTC()
	a1, _ := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 1, UserID: 7, ItemID: 101, Now: now})
	a2, _ := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 2, UserID: 7, ItemID: 999, Now: now})
	a3, _ := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 3, UserID: 8, ItemID: 102, Now: now})
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{PlaybackID: a1.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 101, PositionMS: 11_000, EventSeq: 1, Presented: true, Now: now})
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{PlaybackID: a2.PlaybackID, AuthSessionID: 2, UserID: 7, ItemID: 999, PositionMS: 99_000, EventSeq: 1, Presented: true, Now: now.Add(time.Second)})
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{PlaybackID: a3.PlaybackID, AuthSessionID: 3, UserID: 8, ItemID: 102, PositionMS: 22_000, EventSeq: 1, Presented: true, Now: now.Add(2 * time.Second)})

	// Item 999 is deleted/merged before Flush executes.
	if _, err := pool.Exec(ctx, `UPDATE catalog_items SET deleted_at = now() WHERE id = 999`); err != nil {
		t.Fatalf("soft-delete item 999: %v", err)
	}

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
	remaining := svc.pendingProgressCount()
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
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "")
	store := NewPGStore(pool)
	svc := NewService(store, Config{NodeID: "node-1", FlushInterval: time.Hour})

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
	adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 301, UserID: 7, ItemID: 42, Now: tHeartbeat,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID:    adm.PlaybackID,
		AuthSessionID: 301,
		UserID:        7,
		ItemID:        42,
		PositionMS:    75_000,
		EventSeq:      1,
		Presented:     true,
		Now:           tHeartbeat,
	})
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
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID:    adm.PlaybackID,
		AuthSessionID: 301,
		UserID:        7,
		ItemID:        42,
		PositionMS:    90_000,
		EventSeq:      2,
		Presented:     true,
		Now:           tNext,
	})
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush next heartbeat: %v", err)
	}
	got, ok, _ = store.Get(ctx, 7, 42)
	if !ok || got.Watched || !got.Favorite || got.PositionMS != 90_000 || got.PlayCount != 2 {
		t.Fatalf("subsequent heartbeat clobbered favorite/watched: %+v", got)
	}
}

type blockingProgressStore struct {
	sawDeadline atomic.Bool
	entered     chan struct{}
}

func (b *blockingProgressStore) UpsertBatch(context.Context, []ItemState) error { return nil }
func (b *blockingProgressStore) Get(context.Context, int64, int64) (ItemState, bool, error) {
	return ItemState{}, false, nil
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
		entered: make(chan struct{}, 1),
	}
	svc := NewService(store, Config{
		NodeID:        "node-timeout",
		FlushInterval: time.Hour,
	})

	ctx := context.Background()
	svc.Start(ctx)
	now := time.Now().UTC()
	adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 1, UserID: 7, ItemID: 42, Now: now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID:    adm.PlaybackID,
		AuthSessionID: 1,
		UserID:        7,
		ItemID:        42,
		PositionMS:    12_000,
		EventSeq:      1,
		Presented:     true,
		Now:           now,
	})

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

	svc := NewService(store, Config{NodeID: "node-telem", FlushInterval: time.Hour})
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

func TestHeartbeatHotPathHookSnapshotConcurrencyAndBGPool(t *testing.T) {
	ctx := context.Background()
	svc := NewService(nil, Config{NodeID: "node-hot", FlushInterval: time.Hour})

	var progressHits atomic.Int64
	svc.OnProgressDelta(func(ProgressDelta) { progressHits.Add(1) })

	now := time.Unix(1_700_000_000, 0).UTC()
	adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 1,
		UserID:        11,
		ItemID:        22,
		Now:           now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}
	if _, err := svc.ConfirmPlaybackPresented(ctx, ConfirmPresentedRequest{
		PlaybackID:    adm.PlaybackID,
		AuthSessionID: 1,
		UserID:        11,
		ItemID:        22,
		Now:           now,
	}); err != nil {
		t.Fatalf("ConfirmPlaybackPresented: %v", err)
	}

	// Concurrent hook registration + steady-state heartbeats must be race-free
	// and preserve pidShard mapping + coalesced pending progress.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= 100; i++ {
			res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
				PlaybackID:    adm.PlaybackID,
				AuthSessionID: 1,
				UserID:        11,
				ItemID:        22,
				PositionMS:    int64(i * 1000),
				EventSeq:      int64(i),
				Presented:     true,
				Now:           now.Add(time.Duration(i) * time.Second),
			})
			if !res.Accepted {
				t.Errorf("heartbeat %d rejected: %+v", i, res)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 8 {
			svc.OnProgressDelta(func(ProgressDelta) {})
			svc.OnDelta(func(ItemState) {})
			svc.OnLiveSessionChanged(func() {})
		}
	}()
	wg.Wait()

	if progressHits.Load() != 100 {
		t.Fatalf("progress hook hits = %d, want 100", progressHits.Load())
	}
	if got := svc.pendingProgressCount(); got != 1 {
		t.Fatalf("coalesced pendingProgressCount = %d, want 1", got)
	}
	if st, ok := svc.GetPlaybackInstance(adm.PlaybackID, now.Add(100*time.Second)); !ok || st.PositionMS != 100_000 {
		t.Fatalf("GetPlaybackInstance = (%+v, %v), want pos=100000", st, ok)
	}
}

func TestPG17UpsertProgressBatchUsesBackgroundPool(t *testing.T) {
	ctx := context.Background()
	pools := pgtest.OpenPools(t)
	pgtest.SeedUser(t, pools.Background, 7, "", "")
	pgtest.SeedItem(t, pools.Background, 42, 1, "movie", "")

	// Construct PGStore with nil foreground pool and non-nil background pool to
	// prove UpsertProgressBatch executes strictly on the background pool.
	store := NewPGStore(nil)
	store.SetBackgroundPool(pools.Background)

	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID:         7,
		ItemID:         42,
		PlaybackID:     9001,
		PositionMS:     33_000,
		LastPlayedUnix: now.UnixMilli(),
	}}); err != nil {
		t.Fatalf("UpsertProgressBatch on bg pool: %v", err)
	}

	readStore := NewPGStore(pools.Foreground)
	st, ok, err := readStore.Get(ctx, 7, 42)
	if err != nil || !ok || st.PositionMS != 33_000 || st.ActivePlaybackID != 9001 {
		t.Fatalf("Get after bg UpsertProgressBatch = (%+v, %v, %v)", st, ok, err)
	}
}

type blockingFlushStore struct {
	mu      sync.Mutex
	states  map[userItemKey]ItemState
	entered chan struct{}
	release chan struct{}
	failErr error
}

func (s *blockingFlushStore) UpsertBatch(_ context.Context, states []ItemState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range states {
		s.states[userItemKey{userID: st.UserID, itemID: st.ItemID}] = st
	}
	return nil
}

func (s *blockingFlushStore) Get(_ context.Context, userID, itemID int64) (ItemState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[userItemKey{userID: userID, itemID: itemID}]
	return st, ok, nil
}

func (s *blockingFlushStore) UpsertProgressBatch(_ context.Context, deltas []ProgressDelta) error {
	if s.entered != nil {
		select {
		case s.entered <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		<-s.release
	}
	if s.failErr != nil {
		return s.failErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range deltas {
		k := userItemKey{userID: d.UserID, itemID: d.ItemID}
		cur := s.states[k]
		cur.UserID = d.UserID
		cur.ItemID = d.ItemID
		cur.PositionMS = d.PositionMS
		cur.LastPlayedUnix = d.LastPlayedUnix
		cur.ActivePlaybackID = d.PlaybackID
		s.states[k] = cur
	}
	return nil
}

func (s *blockingFlushStore) SetFavoriteState(_ context.Context, userID, itemID int64, favorite bool, _ time.Time) (ItemState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := userItemKey{userID: userID, itemID: itemID}
	cur := s.states[k]
	cur.UserID = userID
	cur.ItemID = itemID
	cur.Favorite = favorite
	s.states[k] = cur
	return cur, nil
}

func (s *blockingFlushStore) SetWatchedState(_ context.Context, userID, itemID int64, watched bool, updatedAt time.Time) (ItemState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := userItemKey{userID: userID, itemID: itemID}
	cur := s.states[k]
	cur.UserID = userID
	cur.ItemID = itemID
	cur.Watched = watched
	if watched {
		cur.PositionMS = 0
		cur.LastPlayedUnix = updatedAt.UTC().UnixMilli()
	}
	s.states[k] = cur
	return cur, nil
}

func TestFlushInvokesOnProgressFlushedAndSetFavoritePreservesInFlightProgress(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	store := &blockingFlushStore{
		states:  make(map[userItemKey]ItemState),
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	svc := NewService(store, Config{
		NodeID:        "node-flush-race",
		FlushInterval: time.Hour,
		Now:           func() time.Time { return now },
	})

	var flushedMu sync.Mutex
	var flushedBatches [][]int64
	svc.OnProgressFlushed(func(userIDs []int64) {
		flushedMu.Lock()
		flushedBatches = append(flushedBatches, append([]int64(nil), userIDs...))
		flushedMu.Unlock()
	})

	// Empty flush must not fire OnProgressFlushed.
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("empty Flush: %v", err)
	}
	if len(flushedBatches) != 0 {
		t.Fatalf("empty Flush fired OnProgressFlushed: %v", flushedBatches)
	}

	adm1, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 1, UserID: 7, ItemID: 101, Now: now})
	if err != nil {
		t.Fatalf("AdmitPlayback u7/i101: %v", err)
	}
	adm2, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 2, UserID: 7, ItemID: 102, Now: now})
	if err != nil {
		t.Fatalf("AdmitPlayback u7/i102: %v", err)
	}
	adm3, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 3, UserID: 8, ItemID: 103, Now: now})
	if err != nil {
		t.Fatalf("AdmitPlayback u8/i103: %v", err)
	}

	for _, rep := range []PlaybackProgressReport{
		{PlaybackID: adm1.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 101, EventSeq: 1, PositionMS: 45_000, Presented: true, Now: now.Add(time.Second)},
		{PlaybackID: adm2.PlaybackID, AuthSessionID: 2, UserID: 7, ItemID: 102, EventSeq: 1, PositionMS: 20_000, Presented: true, Now: now.Add(time.Second)},
		{PlaybackID: adm3.PlaybackID, AuthSessionID: 3, UserID: 8, ItemID: 103, EventSeq: 1, PositionMS: 30_000, Presented: true, Now: now.Add(time.Second)},
	} {
		if res := svc.ReportPlaybackProgress(ctx, rep); !res.Accepted {
			t.Fatalf("ReportPlaybackProgress: %+v", res)
		}
	}

	flushDone := make(chan error, 1)
	go func() {
		flushDone <- svc.Flush(ctx)
	}()

	// Wait until Flush detached pendingProgress and is blocked inside UpsertProgressBatch.
	<-store.entered

	// Concurrent SetFavorite reads pre-flush PositionMS=0 from store; in-flight guard MUST preserve PositionMS=45000!
	favSt, err := svc.SetFavorite(ctx, 7, 101, true)
	if err != nil {
		t.Fatalf("SetFavorite during in-flight Flush: %v", err)
	}
	if !favSt.Favorite || favSt.PositionMS != 45_000 {
		t.Fatalf("SetFavorite during in-flight Flush clobbered position: %+v", favSt)
	}
	if ov, ok := svc.LookupOverlay(7, 101); !ok || !ov.State.Favorite || ov.State.PositionMS != 45_000 {
		t.Fatalf("overlay clobbered by concurrent SetFavorite during Flush: %+v ok=%v", ov, ok)
	}

	close(store.release)
	if err := <-flushDone; err != nil {
		t.Fatalf("Flush: %v", err)
	}

	flushedMu.Lock()
	defer flushedMu.Unlock()
	if len(flushedBatches) != 1 || len(flushedBatches[0]) != 2 {
		t.Fatalf("OnProgressFlushed batches = %v, want 1 batch with 2 deduplicated user IDs", flushedBatches)
	}
	gotUsers := map[int64]bool{}
	for _, uid := range flushedBatches[0] {
		gotUsers[uid] = true
	}
	if !gotUsers[7] || !gotUsers[8] {
		t.Fatalf("OnProgressFlushed users = %v, want {7, 8}", flushedBatches[0])
	}
}

func TestAdmitPlaybackConcurrentPreMintedIDCollisionAndSameShardExpiry(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	svc := NewService(nil, Config{
		ActiveTTL: 30 * time.Second,
		NodeID:    "node-shard-race",
	})

	// 1. Concurrent cross-user collision on the SAME pre-minted PlaybackID across
	//    distinct activeShards: strictly ONE user must win, all others must get
	//    ErrPlaybackMismatch, and pidShard + activeShards must stay 100% consistent.
	var diffUsers []int64
	seenShards := make(map[int]bool)
	for uid := int64(1); len(diffUsers) < 8; uid++ {
		idx := overlayShardIndex(uid)
		if !seenShards[idx] {
			seenShards[idx] = true
			diffUsers = append(diffUsers, uid)
		}
	}

	for round := 0; round < 20; round++ {
		pid := int64(900_000 + round)
		startCh := make(chan struct{})
		var (
			wg         sync.WaitGroup
			mu         sync.Mutex
			winners    []int64
			mismatches int
			otherErrs  []error
		)
		for _, uid := range diffUsers {
			wg.Add(1)
			go func(u int64) {
				defer wg.Done()
				<-startCh
				_, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
					PlaybackID:        pid,
					AuthSessionID:     u * 100,
					UserID:            u,
					ItemID:            42,
					AssetID:           420,
					MaxActiveSessions: 5,
					Now:               t0,
				})
				mu.Lock()
				switch {
				case err == nil:
					winners = append(winners, u)
				case errors.Is(err, ErrPlaybackMismatch):
					mismatches++
				default:
					otherErrs = append(otherErrs, err)
				}
				mu.Unlock()
			}(uid)
		}
		close(startCh)
		wg.Wait()

		if len(otherErrs) > 0 {
			t.Fatalf("round %d unexpected errors: %v", round, otherErrs)
		}
		if len(winners) != 1 || mismatches != len(diffUsers)-1 {
			t.Fatalf("round %d winners=%v mismatches=%d, want 1 winner and %d mismatches", round, winners, mismatches, len(diffUsers)-1)
		}
		winner := winners[0]
		ownerUID, ok := svc.lookupPlaybackUser(pid)
		if !ok || ownerUID != winner {
			t.Fatalf("round %d pidShard owner=(%d,%v), want (%d,true)", round, ownerUID, ok, winner)
		}
		activeCount := 0
		for _, uid := range diffUsers {
			sh := svc.activeShardForUser(uid)
			sh.mu.RLock()
			if st, exists := sh.active[pid]; exists {
				activeCount++
				if st.UserID != winner {
					t.Errorf("round %d stale cross-user entry in shard for uid=%d: %+v", round, uid, st)
				}
			}
			sh.mu.RUnlock()
		}
		if activeCount != 1 {
			t.Fatalf("round %d playbackID %d present in %d shards, want exactly 1", round, pid, activeCount)
		}
		if !svc.ReleasePlayback(ctx, pid) {
			t.Fatalf("round %d ReleasePlayback(%d) returned false, want true", round, pid)
		}
		if _, exists := svc.lookupPlaybackUser(pid); exists {
			t.Fatalf("round %d pidShard still contains released playbackID %d", round, pid)
		}
	}

	// 2. Same-shard expired cross-user entry must be evicted identically to
	//    cross-shard expired entries (never ErrPlaybackMismatch).
	userA := int64(10)
	targetShard := overlayShardIndex(userA)
	var userB int64
	for uid := int64(11); uid < 10_000; uid++ {
		if overlayShardIndex(uid) == targetShard {
			userB = uid
			break
		}
	}
	if userB == 0 {
		t.Fatal("failed to find two users hashing to the same activeShard")
	}

	const sharedPID int64 = 777_001
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:        sharedPID,
		AuthSessionID:     1000,
		UserID:            userA,
		ItemID:            55,
		AssetID:           550,
		MaxActiveSessions: 2,
		Now:               t0,
	}); err != nil {
		t.Fatalf("userA admit: %v", err)
	}
	// While live: userB gets ErrPlaybackMismatch.
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:        sharedPID,
		AuthSessionID:     2000,
		UserID:            userB,
		ItemID:            56,
		AssetID:           560,
		MaxActiveSessions: 2,
		Now:               t0.Add(10 * time.Second),
	}); !errors.Is(err, ErrPlaybackMismatch) {
		t.Fatalf("same-shard live collision err = %v, want ErrPlaybackMismatch", err)
	}
	// Once expired (beyond ActiveTTL=30s): userB evicts userA's expired entry and succeeds!
	tExpired := t0.Add(60 * time.Second)
	res, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:        sharedPID,
		AuthSessionID:     2000,
		UserID:            userB,
		ItemID:            56,
		AssetID:           560,
		MaxActiveSessions: 2,
		Now:               tExpired,
	})
	if err != nil {
		t.Fatalf("same-shard expired cross-user admit err = %v, want nil", err)
	}
	if res.UserID != userB || res.PlaybackID != sharedPID {
		t.Fatalf("unexpected admit result: %+v", res)
	}
	if got := len(svc.ActiveStreamsForUser(userA, tExpired)); got != 0 {
		t.Fatalf("userA active stream count = %d, want 0", got)
	}
	if got := len(svc.ActiveStreamsForUser(userB, tExpired)); got != 1 {
		t.Fatalf("userB active stream count = %d, want 1", got)
	}
}

func TestOwnerVersionMonotonicWithoutShardLeak(t *testing.T) {
	ctx := context.Background()
	svc := NewService(nil, Config{NodeID: "leak-test", ActiveTTL: 30 * time.Second})
	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	var prevVer int64
	for i := int64(1); i <= 500; i++ {
		pid := MinPlaybackID + i
		admit, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
			PlaybackID:        pid,
			AuthSessionID:     i,
			UserID:            (i % 10) + 1,
			ItemID:            i,
			AssetID:           i * 10,
			LogicalDurationMS: 600_000,
			Now:               t0.Add(time.Duration(i) * time.Second),
		})
		if err != nil {
			t.Fatalf("AdmitPlayback(%d): %v", i, err)
		}
		if admit.OwnerVersion <= prevVer {
			t.Fatalf("OwnerVersion not strictly monotonic at %d: got %d <= %d", i, admit.OwnerVersion, prevVer)
		}
		prevVer = admit.OwnerVersion

		if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
			PlaybackID:        pid,
			AuthSessionID:     i,
			UserID:            (i % 10) + 1,
			ItemID:            i,
			PositionMS:        30_000,
			LogicalDurationMS: 600_000,
			Reason:            StopReasonNormal,
			Now:               t0.Add(time.Duration(i)*time.Second + 500*time.Millisecond),
		}); err != nil {
			t.Fatalf("StopPlayback(%d): %v", i, err)
		}
	}

	for i := range svc.activeShards {
		sh := &svc.activeShards[i]
		sh.mu.RLock()
		activeLen := len(sh.active)
		ownersLen := len(sh.activeOwners)
		userActiveLen := len(sh.userActive)
		sh.mu.RUnlock()
		if activeLen != 0 || ownersLen != 0 || userActiveLen != 0 {
			t.Fatalf("shard %d leaked entries after stop: active=%d owners=%d userActive=%d", i, activeLen, ownersLen, userActiveLen)
		}
	}

	reopen, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:        MinPlaybackID + 9999,
		AuthSessionID:     9999,
		UserID:            2,
		ItemID:            1,
		AssetID:           10,
		LogicalDurationMS: 600_000,
		Now:               t0.Add(1000 * time.Second),
	})
	if err != nil {
		t.Fatalf("reopen AdmitPlayback: %v", err)
	}
	if reopen.OwnerVersion <= prevVer {
		t.Fatalf("reopen OwnerVersion = %d, want > %d", reopen.OwnerVersion, prevVer)
	}
}

type countingGetStore struct {
	mu    sync.Mutex
	items map[userItemKey]ItemState
	gets  atomic.Int64
}

func (s *countingGetStore) UpsertBatch(_ context.Context, states []ItemState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		s.items = make(map[userItemKey]ItemState)
	}
	for _, st := range states {
		s.items[userItemKey{userID: st.UserID, itemID: st.ItemID}] = st
	}
	return nil
}

func (s *countingGetStore) Get(_ context.Context, userID, itemID int64) (ItemState, bool, error) {
	s.gets.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.items[userItemKey{userID: userID, itemID: itemID}]
	return st, ok, nil
}

func TestV13ReportPlaybackProgressAutoRestoreQuotaAndNegativeCache(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC)

	const restoredPID int64 = MinPlaybackID + 7001
	store := &countingGetStore{
		items: map[userItemKey]ItemState{
			{userID: 7, itemID: 101}: {
				UserID:           7,
				ItemID:           101,
				PositionMS:       45_000,
				ActivePlaybackID: restoredPID,
			},
		},
	}
	svc := NewService(store, Config{NodeID: "n1", ActiveTTL: 90 * time.Second, FlushInterval: time.Hour})

	// 1. User already at MaxActiveSessions=1 on item 202: PG auto-restore for item 101 must fail with RejectConcurrencyLimit.
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 1, UserID: 7, ItemID: 202, MaxActiveSessions: 1, Now: now,
	}); err != nil {
		t.Fatalf("AdmitPlayback item 202: %v", err)
	}
	blocked := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: restoredPID, AuthSessionID: 2, UserID: 7, ItemID: 101,
		PositionMS: 50_000, EventSeq: 1, Presented: true, MaxActiveSessions: 1, Now: now.Add(time.Second),
	})
	if blocked.Accepted || blocked.RejectReason != RejectConcurrencyLimit {
		t.Fatalf("auto-restore at quota = %+v, want RejectConcurrencyLimit", blocked)
	}

	// 2. With MaxActiveSessions=2, auto-restore succeeds and registers in memory.
	allowed := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: restoredPID, AuthSessionID: 2, UserID: 7, ItemID: 101,
		PositionMS: 50_000, EventSeq: 1, Presented: true, MaxActiveSessions: 2, Now: now.Add(2 * time.Second),
	})
	if !allowed.Accepted {
		t.Fatalf("auto-restore below quota rejected: %+v", allowed)
	}

	// 3. Repeated misses for unknown PlaybackID hit the bounded negative cache (only 1 store.Get in 30s).
	beforeGets := store.gets.Load()
	const roguePID int64 = MinPlaybackID + 99999
	for i := range 10 {
		res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
			PlaybackID: roguePID, AuthSessionID: 3, UserID: 7, ItemID: 303,
			PositionMS: 1000, EventSeq: int64(i + 1), Presented: true, Now: now.Add(time.Duration(i) * time.Second),
		})
		if res.Accepted || res.RejectReason != RejectUnknownPlayback {
			t.Fatalf("rogue heartbeat #%d = %+v, want RejectUnknownPlayback", i, res)
		}
	}
	if got := store.gets.Load() - beforeGets; got != 1 {
		t.Fatalf("10 unknown heartbeats executed %d store.Get calls, want 1", got)
	}

	// After missCacheTTL (30s), one more store.Get is allowed.
	_ = svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: roguePID, AuthSessionID: 3, UserID: 7, ItemID: 303,
		PositionMS: 1000, EventSeq: 11, Presented: true, Now: now.Add(progressMissCacheTTL + 5*time.Second),
	})
	if got := store.gets.Load() - beforeGets; got != 2 {
		t.Fatalf("post-TTL unknown heartbeat store.Get count = %d, want 2", got)
	}
}

func TestV13StartStopConcurrentRaceFree(t *testing.T) {
	svc := NewService(nil, Config{NodeID: "lifecycle-race", FlushInterval: 10 * time.Millisecond})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 15 {
				if id%2 == 0 {
					svc.Start(context.Background())
				} else {
					svc.Stop()
				}
			}
		}(i)
	}
	wg.Wait()
	svc.Stop()
}

func TestV13PausedHeartbeatsSkipWriteAmplificationAndHelpers(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 16, 30, 0, 0, time.UTC)
	store := &countingGetStore{}
	svc := NewService(store, Config{NodeID: "n1", ActiveTTL: 90 * time.Second, FlushInterval: time.Hour})

	a1, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 10, UserID: 7, ItemID: 101, Tier: "direct_play", Now: now})
	if err != nil {
		t.Fatalf("AdmitPlayback a1: %v", err)
	}
	a2, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 20, UserID: 7, ItemID: 102, Tier: "transcode", Now: now})
	if err != nil {
		t.Fatalf("AdmitPlayback a2: %v", err)
	}
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 30, UserID: 8, ItemID: 103, Tier: "", Now: now}); err != nil {
		t.Fatalf("AdmitPlayback a3: %v", err)
	}

	// Present & pause a1 at 30_000ms -> enqueues initial pause position.
	if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: a1.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 101,
		PositionMS: 30_000, Paused: true, State: PlaybackStatePaused, EventSeq: 1, Presented: true, Now: now.Add(time.Second),
	}); !res.Accepted {
		t.Fatalf("initial paused heartbeat rejected: %+v", res)
	}
	if got := svc.pendingProgressCount(); got != 1 {
		t.Fatalf("pendingProgressCount after initial pause = %d, want 1", got)
	}
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Repeated unchanged paused heartbeats keep lease alive without re-enqueuing pendingProgress.
	for seq := int64(2); seq <= 6; seq++ {
		ts := now.Add(time.Duration(seq*15) * time.Second)
		if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
			PlaybackID: a1.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 101,
			PositionMS: 30_000, Paused: true, State: PlaybackStatePaused, EventSeq: seq, Presented: true, Now: ts,
		}); !res.Accepted {
			t.Fatalf("paused heartbeat seq=%d rejected: %+v", seq, res)
		}
	}
	if got := svc.pendingProgressCount(); got != 0 {
		t.Fatalf("unchanged paused heartbeats re-enqueued %d deltas, want 0", got)
	}
	// Verify UpdatedAt advanced on the active stream.
	if st, ok := svc.GetPlaybackInstance(a1.PlaybackID, now.Add(95*time.Second)); !ok || st.UpdatedAt != now.Add(90*time.Second).Unix() {
		t.Fatalf("paused active lease not refreshed: st=%+v ok=%v", st, ok)
	}

	// Seeking while paused MUST enqueue the new position.
	if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: a1.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 101,
		PositionMS: 45_000, Paused: true, State: PlaybackStatePaused, EventSeq: 7, Presented: true, Now: now.Add(95 * time.Second),
	}); !res.Accepted {
		t.Fatalf("paused seek rejected: %+v", res)
	}
	if got := svc.pendingProgressCount(); got != 1 {
		t.Fatalf("paused seek pendingProgressCount = %d, want 1", got)
	}

	// CountActiveStreamsByTier counts non-expired streams accurately without slice copy.
	total, byTier := svc.CountActiveStreamsByTier(now.Add(10 * time.Second))
	if total != 3 || byTier["direct_play"] != 1 || byTier["transcode"] != 1 || byTier["unknown"] != 1 {
		t.Fatalf("CountActiveStreamsByTier = (%d, %v), want (3, direct_play:1 transcode:1 unknown:1)", total, byTier)
	}

	// ClearActiveStreamsForUserSession removes only (user=7, authSession=10), leaving (7, 20) and (8, 30).
	if removed := svc.ClearActiveStreamsForUserSession(ctx, 7, 10); removed != 1 {
		t.Fatalf("ClearActiveStreamsForUserSession = %d, want 1", removed)
	}
	if _, live := svc.GetPlaybackInstance(a1.PlaybackID, now.Add(95*time.Second)); live {
		t.Fatal("a1 should have been cleared")
	}
	if _, live := svc.GetPlaybackInstance(a2.PlaybackID, now.Add(10*time.Second)); !live {
		t.Fatal("sibling session a2 should remain active")
	}
}

func TestV13OverlayApplyStateMonotonicity(t *testing.T) {
	now := time.Unix(1000, 0).UTC()
	svc := NewService(nil, Config{NodeID: "n1", Now: func() time.Time { return now }})
	svc.ApplyOverlayProgress(7, 42, 55_000, 2000)
	// Stale full-state write with older LastPlayedUnix must not regress PositionMS/LastPlayedUnix.
	svc.ApplyOverlayState(7, 42, OverlayState{Watched: false, Favorite: true, PositionMS: 10_000, LastPlayedUnix: 1000})
	ov, ok := svc.LookupOverlay(7, 42)
	if !ok || !ov.State.Favorite || ov.State.PositionMS != 55_000 || ov.State.LastPlayedUnix != 2000 {
		t.Fatalf("stale ApplyOverlayState regressed overlay: %+v ok=%v", ov, ok)
	}
}

func TestTelemetryLazyTimerIdleAndReArm(t *testing.T) {
	ctx := context.Background()
	var (
		flushCalls atomic.Int64
		total      atomic.Int64
	)
	store := NewPGStore(nil)
	store.telemetryBatchSize = 3
	store.telemetryFlushInterval = 25 * time.Millisecond
	store.telemetryQueueSize = 32
	store.telemetryFlushFn = func(_ context.Context, batch []PlaybackEvent) error {
		flushCalls.Add(1)
		total.Add(int64(len(batch)))
		return nil
	}

	store.StartTelemetry(ctx)
	// Idle for multiple flush intervals: zero flushes must occur.
	time.Sleep(80 * time.Millisecond)
	if got := flushCalls.Load(); got != 0 {
		t.Fatalf("idle telemetry invoked flush %d times, want 0", got)
	}

	// Enqueue 1 event (< batchSize) -> arms lazy timer and flushes after flushInterval.
	if err := store.RecordPlaybackEvent(ctx, PlaybackEvent{UserID: 1, ItemID: 1, EventKind: "start"}); err != nil {
		t.Fatalf("RecordPlaybackEvent #1: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for total.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if total.Load() != 1 || flushCalls.Load() != 1 {
		t.Fatalf("after first lazy flush: total=%d calls=%d, want 1/1", total.Load(), flushCalls.Load())
	}

	// Full batch (3 events) disarms timer and flushes once immediately, followed by idle silence.
	for i := int64(2); i <= 4; i++ {
		if err := store.RecordPlaybackEvent(ctx, PlaybackEvent{UserID: 1, ItemID: i, EventKind: "stop"}); err != nil {
			t.Fatalf("RecordPlaybackEvent #%d: %v", i, err)
		}
	}
	deadline = time.Now().Add(time.Second)
	for total.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	if total.Load() != 4 || flushCalls.Load() != 2 {
		t.Fatalf("after full batch + idle: total=%d calls=%d, want 4/2", total.Load(), flushCalls.Load())
	}

	// Re-arm after idle with another single event.
	if err := store.RecordPlaybackEvent(ctx, PlaybackEvent{UserID: 1, ItemID: 5, EventKind: "watched"}); err != nil {
		t.Fatalf("RecordPlaybackEvent #5: %v", err)
	}
	deadline = time.Now().Add(time.Second)
	for total.Load() < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if total.Load() != 5 || flushCalls.Load() != 3 {
		t.Fatalf("after re-arm flush: total=%d calls=%d, want 5/3", total.Load(), flushCalls.Load())
	}

	if err := store.StopTelemetry(ctx); err != nil {
		t.Fatalf("StopTelemetry: %v", err)
	}
}
