package catalog

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/search"
)

type syncTestEngine struct {
	mu            sync.Mutex
	indexDir      string
	ready         bool
	docCount      uint64
	syncWatermark time.Time
	resetCalls    int
	commitCalls   int
	statsCalls    int
	upsertedIDs   []int64
	deletedItems  []int64
	deletedLibs   []int64
	onRestart     func()
	statsErr      error
	commitErr     error
	upsertErr     error
	onCommitStart func()
}

func (e *syncTestEngine) IndexDir() string { return e.indexDir }

func (e *syncTestEngine) Ready() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ready
}

func (e *syncTestEngine) SetReady(ready bool) {
	e.mu.Lock()
	e.ready = ready
	e.mu.Unlock()
}

func (e *syncTestEngine) SetOnRestart(fn func()) {
	e.mu.Lock()
	e.onRestart = fn
	e.mu.Unlock()
}

func (e *syncTestEngine) triggerRestart() {
	e.mu.Lock()
	e.ready = false
	cb := e.onRestart
	e.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (e *syncTestEngine) Stats(context.Context) (search.Stats, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.statsCalls++
	if e.statsErr != nil {
		return search.Stats{}, e.statsErr
	}
	return search.Stats{
		SchemaVersion: search.SchemaVersion,
		DocCount:      e.docCount,
		SegmentCount:  1,
		SyncWatermark: e.syncWatermark,
	}, nil
}

func (e *syncTestEngine) Reset(context.Context) error {
	e.mu.Lock()
	e.resetCalls++
	e.docCount = 0
	e.syncWatermark = time.Time{}
	e.mu.Unlock()
	return nil
}

func (e *syncTestEngine) UpsertBatch(_ context.Context, docs []search.Document, commit bool, watermark ...time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.upsertErr != nil {
		return e.upsertErr
	}
	for _, d := range docs {
		e.upsertedIDs = append(e.upsertedIDs, d.ItemID)
	}
	e.docCount += uint64(len(docs))
	if commit && len(watermark) > 0 && !watermark[0].IsZero() {
		e.syncWatermark = watermark[0].UTC()
	}
	return nil
}

func (e *syncTestEngine) DeleteItems(_ context.Context, itemIDs []int64, commit bool, watermark ...time.Time) error {
	e.mu.Lock()
	e.deletedItems = append(e.deletedItems, itemIDs...)
	if commit && len(watermark) > 0 && !watermark[0].IsZero() {
		e.syncWatermark = watermark[0].UTC()
	}
	e.mu.Unlock()
	return nil
}

func (e *syncTestEngine) DeleteLibrary(_ context.Context, libraryID int64, commit bool, watermark ...time.Time) error {
	e.mu.Lock()
	e.deletedLibs = append(e.deletedLibs, libraryID)
	if commit && len(watermark) > 0 && !watermark[0].IsZero() {
		e.syncWatermark = watermark[0].UTC()
	}
	e.mu.Unlock()
	return nil
}

func (e *syncTestEngine) Commit(_ context.Context, watermark ...time.Time) error {
	e.mu.Lock()
	hook := e.onCommitStart
	e.mu.Unlock()
	if hook != nil {
		hook()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.commitCalls++
	if e.commitErr != nil {
		return e.commitErr
	}
	if len(watermark) > 0 && !watermark[0].IsZero() {
		e.syncWatermark = watermark[0].UTC()
	}
	return nil
}

func (e *syncTestEngine) getWatermark() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.syncWatermark
}

func (e *syncTestEngine) Search(context.Context, search.SearchQuery) ([]int64, error) {
	return nil, nil
}

type syncTestStore struct {
	mu          sync.Mutex
	docsByID    map[int64]search.Document
	updatedAt   map[int64]time.Time
	deletedAt   map[int64]time.Time
	activeLibs  []int64
	pgNow       time.Time
	sweepSince  []time.Time
	sweepErr    error
	fetchDocErr error
}

func (s *syncTestStore) SearchServerNow(context.Context) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pgNow, nil
}

func (s *syncTestStore) FetchSearchItemIDsUpdatedSince(_ context.Context, since time.Time, limit int) ([]int64, []int64, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sweepErr != nil {
		return nil, nil, time.Time{}, s.sweepErr
	}
	s.sweepSince = append(s.sweepSince, since.UTC())
	var upserts, deletes []int64
	for id, ts := range s.updatedAt {
		if !ts.Before(since) {
			if _, del := s.deletedAt[id]; del {
				deletes = append(deletes, id)
			} else {
				upserts = append(upserts, id)
			}
		}
	}
	slices.Sort(upserts)
	slices.Sort(deletes)
	if limit > 0 && len(upserts) > limit {
		upserts = upserts[:limit]
	}
	now := s.pgNow
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return upserts, deletes, now.UTC(), nil
}

func (s *syncTestStore) FetchSearchDocsByItemIDs(_ context.Context, itemIDs []int64) ([]search.Document, []int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fetchDocErr != nil {
		return nil, nil, s.fetchDocErr
	}
	var docs []search.Document
	var missing []int64
	for _, id := range itemIDs {
		if d, ok := s.docsByID[id]; ok {
			docs = append(docs, d)
		} else {
			missing = append(missing, id)
		}
	}
	return docs, missing, nil
}

func (s *syncTestStore) FetchSearchDocsPage(_ context.Context, libraryID int64, afterItemID int64, limit int) ([]search.Document, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []int64
	for id, d := range s.docsByID {
		if id > afterItemID && (libraryID <= 0 || d.LibraryID == libraryID) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	docs := make([]search.Document, 0, len(ids))
	maxID := afterItemID
	for _, id := range ids {
		docs = append(docs, s.docsByID[id])
		maxID = id
	}
	return docs, maxID, nil
}

func (s *syncTestStore) ListActiveSearchLibraryIDs(context.Context) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.activeLibs), nil
}

func (s *syncTestStore) LoadItemSummariesByIDs(context.Context, UserAccess, []int64) ([]ItemSummary, error) {
	return nil, nil
}

// noClockSearchStore wraps syncTestStore without implementing searchClockStore
// so tests can verify the safe Go UTC fallback path.
type noClockSearchStore struct {
	inner *syncTestStore
}

func (n *noClockSearchStore) FetchSearchItemIDsUpdatedSince(ctx context.Context, since time.Time, limit int) ([]int64, []int64, time.Time, error) {
	return n.inner.FetchSearchItemIDsUpdatedSince(ctx, since, limit)
}

func (n *noClockSearchStore) FetchSearchDocsByItemIDs(ctx context.Context, itemIDs []int64) ([]search.Document, []int64, error) {
	return n.inner.FetchSearchDocsByItemIDs(ctx, itemIDs)
}

func (n *noClockSearchStore) FetchSearchDocsPage(ctx context.Context, libraryID int64, afterItemID int64, limit int) ([]search.Document, int64, error) {
	return n.inner.FetchSearchDocsPage(ctx, libraryID, afterItemID, limit)
}

func (n *noClockSearchStore) ListActiveSearchLibraryIDs(ctx context.Context) ([]int64, error) {
	return n.inner.ListActiveSearchLibraryIDs(ctx)
}

func (n *noClockSearchStore) LoadItemSummariesByIDs(ctx context.Context, access UserAccess, itemIDs []int64) ([]ItemSummary, error) {
	return n.inner.LoadItemSummariesByIDs(ctx, access, itemIDs)
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s after %s", desc, timeout)
}

func TestSearchSyncerWakeChEarlyCoalescedFlush(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	eng := &syncTestEngine{indexDir: t.TempDir()}
	store := &syncTestStore{
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Seed"},
		},
		updatedAt:  map[int64]time.Time{},
		deletedAt:  map[int64]time.Time{},
		activeLibs: []int64{1},
	}

	// Use a very long FlushInterval so any flush within 1s proves wakeCh drove it.
	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{
		FlushInterval: 10 * time.Second,
		SweepInterval: time.Hour,
		BatchSize:     3,
	})
	sy.Start(ctx)
	defer sy.Close()

	waitForCondition(t, 2*time.Second, "initial CatchUp ready", func() bool {
		return eng.Ready() && sy.LastSeq() >= 1
	})

	store.mu.Lock()
	store.docsByID[10] = search.Document{ItemID: 10, LibraryID: 1, Kind: "movie", Title: "Ten"}
	store.docsByID[11] = search.Document{ItemID: 11, LibraryID: 1, Kind: "movie", Title: "Eleven"}
	store.docsByID[20] = search.Document{ItemID: 20, LibraryID: 1, Kind: "movie", Title: "Twenty"}
	store.docsByID[21] = search.Document{ItemID: 21, LibraryID: 1, Kind: "movie", Title: "TwentyOne"}
	store.docsByID[22] = search.Document{ItemID: 22, LibraryID: 1, Kind: "movie", Title: "TwentyTwo"}
	store.mu.Unlock()

	eng.mu.Lock()
	eng.upsertedIDs = nil
	commitsAfterStartup := eng.commitCalls
	eng.mu.Unlock()

	// 1. Small burst below BatchSize coalesces over wakeDebounce (~25ms) into one flush,
	// well ahead of the 10s FlushInterval.
	t0 := time.Now()
	sy.EnqueueItems([]int64{10})
	sy.EnqueueItems([]int64{11})
	waitForCondition(t, 500*time.Millisecond, "coalesced wake flush of items 10 and 11", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return slices.Contains(eng.upsertedIDs, int64(10)) && slices.Contains(eng.upsertedIDs, int64(11))
	})
	if elapsed := time.Since(t0); elapsed >= 2*time.Second {
		t.Fatalf("wakeCh flush took %s, expected far below 10s FlushInterval", elapsed)
	}
	eng.mu.Lock()
	burstCommits := eng.commitCalls - commitsAfterStartup
	eng.mu.Unlock()
	if burstCommits != 1 {
		t.Fatalf("expected burst of 2 rapid enqueues to coalesce into 1 commit, got %d", burstCommits)
	}

	// 2. Reaching BatchSize (3) triggers an immediate wake flush without waiting for FlushInterval.
	sy.EnqueueItems([]int64{20, 21, 22})
	waitForCondition(t, 500*time.Millisecond, "batch-threshold immediate flush", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return slices.Contains(eng.upsertedIDs, int64(20)) &&
			slices.Contains(eng.upsertedIDs, int64(21)) &&
			slices.Contains(eng.upsertedIDs, int64(22))
	})
}

func TestSearchSyncerRetainsDirtyIDsOnTransientError(t *testing.T) {
	ctx := context.Background()
	eng := &syncTestEngine{indexDir: t.TempDir()}
	store := &syncTestStore{
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			2: {ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"},
			3: {ItemID: 3, LibraryID: 2, Kind: "movie", Title: "Gamma"},
		},
		updatedAt:  map[int64]time.Time{},
		deletedAt:  map[int64]time.Time{},
		activeLibs: []int64{1, 2},
	}

	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
	if err := sy.FullRebuild(ctx); err != nil {
		t.Fatalf("FullRebuild: %v", err)
	}

	// Reset recorded ops after initial rebuild.
	eng.mu.Lock()
	eng.upsertedIDs = nil
	eng.deletedItems = nil
	eng.deletedLibs = nil
	eng.commitErr = errors.New("transient ipc timeout")
	// While Commit is in-flight, enqueue newer contradicting mutations:
	// item 1 (being upserted) gets deleted, item 99 (being deleted) gets upserted.
	store.docsByID[99] = search.Document{ItemID: 99, LibraryID: 1, Kind: "movie", Title: "Resurrected"}
	var hookOnce sync.Once
	eng.onCommitStart = func() {
		hookOnce.Do(func() {
			sy.EnqueueDeleteItems([]int64{1})
			sy.EnqueueItems([]int64{99})
		})
	}
	eng.mu.Unlock()

	sy.EnqueueItems([]int64{1, 2})
	sy.EnqueueDeleteItems([]int64{99, 100})
	sy.EnqueueDeleteLibrary(5)
	sy.EnqueueReindexLibrary(2)

	if err := sy.FlushDirty(ctx); err == nil {
		t.Fatal("expected FlushDirty to fail on transient commit error")
	}
	if !sy.Status().SearchDegraded || !sy.hasPendingWork() {
		t.Fatalf("expected syncer degraded with retained work, status=%+v pending=%v", sy.Status(), sy.hasPendingWork())
	}

	// Inspect retained pending maps: newer concurrent mutations must not be clobbered.
	sy.mu.Lock()
	_, up1 := sy.pendingUpsert[1]
	_, del1 := sy.pendingDelete[1]
	_, up2 := sy.pendingUpsert[2]
	_, up99 := sy.pendingUpsert[99]
	_, del99 := sy.pendingDelete[99]
	_, del100 := sy.pendingDelete[100]
	_, delLib5 := sy.pendingDeleteLibs[5]
	_, reindexLib2 := sy.pendingReindexLibs[2]
	sy.mu.Unlock()

	if up1 || !del1 {
		t.Fatalf("item 1 newer delete was clobbered by requeued upsert: up1=%v del1=%v", up1, del1)
	}
	if !up2 || !del100 || !delLib5 || !reindexLib2 {
		t.Fatalf("expected failed dirty ops to be retained: up2=%v del100=%v delLib5=%v reindexLib2=%v",
			up2, del100, delLib5, reindexLib2)
	}
	if !up99 || del99 {
		t.Fatalf("item 99 newer upsert was clobbered by requeued delete: up99=%v del99=%v", up99, del99)
	}

	// Clear transient error and retry: everything retained must commit cleanly.
	eng.mu.Lock()
	eng.commitErr = nil
	eng.onCommitStart = nil
	eng.upsertedIDs = nil
	eng.deletedItems = nil
	eng.deletedLibs = nil
	eng.mu.Unlock()

	if err := sy.FlushDirty(ctx); err != nil {
		t.Fatalf("retry FlushDirty: %v", err)
	}
	if sy.Status().SearchDegraded || sy.hasPendingWork() {
		t.Fatalf("expected clean state after retry, status=%+v pending=%v", sy.Status(), sy.hasPendingWork())
	}

	eng.mu.Lock()
	gotUpserts := slices.Clone(eng.upsertedIDs)
	gotDeletes := slices.Clone(eng.deletedItems)
	gotDelLibs := slices.Clone(eng.deletedLibs)
	eng.mu.Unlock()

	for _, id := range []int64{2, 3, 99} {
		if !slices.Contains(gotUpserts, id) {
			t.Fatalf("retry did not upsert retained item %d; got upserts=%v", id, gotUpserts)
		}
	}
	for _, id := range []int64{1, 100} {
		if !slices.Contains(gotDeletes, id) {
			t.Fatalf("retry did not delete retained item %d; got deletes=%v", id, gotDeletes)
		}
	}
	if !slices.Contains(gotDelLibs, int64(5)) || !slices.Contains(gotDelLibs, int64(2)) {
		t.Fatalf("retry did not apply retained delete/reindex library ops; got delLibs=%v", gotDelLibs)
	}

	// Verify map cap enforcement on requeue: overflowing maxCoalescedDirtyItems promotes to needsFullRebuild.
	overflow := make([]int64, maxCoalescedDirtyItems+1)
	for i := range overflow {
		overflow[i] = int64(i + 1)
	}
	sy.requeueDirty(nil, nil, nil, overflow)
	sy.mu.Lock()
	gotRebuild := sy.needsFullRebuild
	gotPending := len(sy.pendingUpsert) + len(sy.pendingDelete)
	sy.mu.Unlock()
	if !gotRebuild || gotPending != 0 {
		t.Fatalf("expected requeue overflow to promote to needsFullRebuild with cleared maps; rebuild=%v pending=%d", gotRebuild, gotPending)
	}
}

func TestSearchSyncerRestartRecoveryIncrementalVsFullRebuild(t *testing.T) {
	ctx := context.Background()

	t.Run("persisted index with valid sync.ts runs incremental sweep without full rebuild", func(t *testing.T) {
		indexDir := t.TempDir()
		t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		eng := &syncTestEngine{indexDir: indexDir}
		store := &syncTestStore{
			pgNow: t1,
			docsByID: map[int64]search.Document{
				1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
				2: {ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"},
			},
			updatedAt:  map[int64]time.Time{1: t1, 2: t1},
			deletedAt:  map[int64]time.Time{},
			activeLibs: []int64{1},
		}

		sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
		if err := sy.CatchUp(ctx); err != nil {
			t.Fatalf("initial CatchUp: %v", err)
		}
		if eng.resetCalls != 1 || !eng.Ready() {
			t.Fatalf("expected 1 cold rebuild; resets=%d ready=%v", eng.resetCalls, eng.Ready())
		}

		// Simulate an outage longer than searchSweepOverlap (30s): item 3 is updated in PG
		// during the outage (not in pendingUpsert), and item 4 is queued explicitly.
		tOutage := t1.Add(5 * time.Second)
		tRestart := t1.Add(35 * time.Second)
		store.mu.Lock()
		store.docsByID[3] = search.Document{ItemID: 3, LibraryID: 1, Kind: "movie", Title: "OutageUpdate"}
		store.updatedAt[3] = tOutage
		store.docsByID[4] = search.Document{ItemID: 4, LibraryID: 1, Kind: "movie", Title: "QueuedDuringOutage"}
		store.pgNow = tRestart
		store.mu.Unlock()

		eng.mu.Lock()
		eng.upsertedIDs = nil
		eng.mu.Unlock()

		sy.EnqueueItems([]int64{4})
		eng.triggerRestart()

		// First simulate a transient Stats error during recovery: must retain restart recovery state.
		eng.mu.Lock()
		eng.statsErr = errors.New("temporary stats error")
		eng.mu.Unlock()
		if err := sy.FlushDirty(ctx); err == nil {
			t.Fatal("expected FlushDirty to fail while Stats returns error")
		}
		if eng.Ready() {
			t.Fatal("engine must remain unready while restart recovery fails")
		}

		// Clear Stats error and retry FlushDirty: must sweep incrementally from sync.ts - 10s,
		// NOT call Reset/FullRebuild, and also flush explicit dirty item 4.
		eng.mu.Lock()
		eng.statsErr = nil
		eng.mu.Unlock()
		if err := sy.FlushDirty(ctx); err != nil {
			t.Fatalf("FlushDirty restart recovery: %v", err)
		}

		eng.mu.Lock()
		resets := eng.resetCalls
		upserted := slices.Clone(eng.upsertedIDs)
		ready := eng.ready
		eng.mu.Unlock()

		if resets != 1 {
			t.Fatalf("persisted restart triggered unnecessary FullRebuild (resetCalls=%d, want 1)", resets)
		}
		if !ready {
			t.Fatal("expected engine Ready() == true after incremental restart recovery")
		}
		if !slices.Contains(upserted, int64(3)) || !slices.Contains(upserted, int64(4)) {
			t.Fatalf("expected both outage sweep item 3 and queued item 4 to be indexed; got %v", upserted)
		}
		if gotTS := eng.getWatermark(); !gotTS.Equal(tRestart) {
			t.Fatalf("commit watermark = %s, want PG restart time %s", gotTS, tRestart)
		}
	})

	t.Run("missing commit watermark or empty index on restart triggers FullRebuild", func(t *testing.T) {
		indexDir := t.TempDir()
		t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		eng := &syncTestEngine{indexDir: indexDir}
		store := &syncTestStore{
			pgNow: t1,
			docsByID: map[int64]search.Document{
				1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			},
			updatedAt:  map[int64]time.Time{1: t1},
			deletedAt:  map[int64]time.Time{},
			activeLibs: []int64{1},
		}

		sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
		if err := sy.CatchUp(ctx); err != nil {
			t.Fatalf("initial CatchUp: %v", err)
		}

		// Simulate format/schema wipe by goby-search: watermark cleared and docCount == 0.
		eng.mu.Lock()
		eng.syncWatermark = time.Time{}
		eng.docCount = 0
		eng.mu.Unlock()
		eng.triggerRestart()

		if err := sy.FlushDirty(ctx); err != nil {
			t.Fatalf("FlushDirty after wipe: %v", err)
		}
		if eng.resetCalls != 2 || !eng.Ready() || eng.docCount != 1 {
			t.Fatalf("expected FullRebuild after missing watermark: resets=%d ready=%v docs=%d", eng.resetCalls, eng.Ready(), eng.docCount)
		}

		// Also verify empty index (docCount == 0 even if watermark exists) triggers FullRebuild.
		eng.mu.Lock()
		eng.docCount = 0
		eng.mu.Unlock()
		eng.triggerRestart()

		if err := sy.FlushDirty(ctx); err != nil {
			t.Fatalf("FlushDirty with empty index: %v", err)
		}
		if eng.resetCalls != 3 || !eng.Ready() || eng.docCount != 1 {
			t.Fatalf("expected FullRebuild on empty index: resets=%d ready=%v docs=%d", eng.resetCalls, eng.Ready(), eng.docCount)
		}
	})

	t.Run("in-RAM mode restart always runs FullRebuild", func(t *testing.T) {
		eng := &syncTestEngine{indexDir: ""}
		store := &syncTestStore{
			pgNow: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC),
			docsByID: map[int64]search.Document{
				1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			},
			updatedAt:  map[int64]time.Time{},
			deletedAt:  map[int64]time.Time{},
			activeLibs: []int64{1},
		}
		sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
		if err := sy.CatchUp(ctx); err != nil {
			t.Fatalf("CatchUp: %v", err)
		}
		eng.triggerRestart()
		if err := sy.FlushDirty(ctx); err != nil {
			t.Fatalf("FlushDirty in-RAM restart: %v", err)
		}
		if eng.resetCalls != 2 || !eng.Ready() {
			t.Fatalf("expected FullRebuild on in-RAM restart: resets=%d ready=%v", eng.resetCalls, eng.Ready())
		}
	})
}

func TestSearchSyncerPGClockWatermarkAndFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("FullRebuild FlushDirty and SweepUpdated stamp strictly in PG clock domain", func(t *testing.T) {
		indexDir := t.TempDir()
		// Skew PG clock far away from Go's wall clock (years in the past).
		pgT0 := time.Date(2024, 3, 10, 8, 0, 0, 0, time.UTC)
		eng := &syncTestEngine{indexDir: indexDir}
		store := &syncTestStore{
			pgNow: pgT0,
			docsByID: map[int64]search.Document{
				1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			},
			updatedAt:  map[int64]time.Time{1: pgT0},
			deletedAt:  map[int64]time.Time{},
			activeLibs: []int64{1},
		}

		sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
		if err := sy.FullRebuild(ctx); err != nil {
			t.Fatalf("FullRebuild: %v", err)
		}
		if got := eng.getWatermark(); !got.Equal(pgT0) {
			t.Fatalf("FullRebuild commit watermark = %s, want PG clock %s", got, pgT0)
		}
		if got := sy.Status().LastIndexedAt; !got.Equal(pgT0) {
			t.Fatalf("FullRebuild LastIndexedAt = %s, want PG clock %s", got, pgT0)
		}

		// FlushDirty must also stamp in PG's clock domain, not Go's time.Now().
		pgT1 := pgT0.Add(30 * time.Second)
		store.mu.Lock()
		store.pgNow = pgT1
		store.docsByID[2] = search.Document{ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"}
		store.updatedAt[2] = pgT1
		store.mu.Unlock()

		sy.EnqueueItems([]int64{2})
		if err := sy.FlushDirty(ctx); err != nil {
			t.Fatalf("FlushDirty: %v", err)
		}
		if got := eng.getWatermark(); !got.Equal(pgT1) {
			t.Fatalf("FlushDirty commit watermark = %s, want PG clock %s", got, pgT1)
		}

		// Item 3 updated in PG 5s before pgT1 (within the 10s overlap window).
		// If FlushDirty had stamped Go's wall clock, SweepUpdated would miss item 3 completely.
		pgT2 := pgT1.Add(15 * time.Second)
		store.mu.Lock()
		store.pgNow = pgT2
		store.docsByID[3] = search.Document{ItemID: 3, LibraryID: 1, Kind: "movie", Title: "Gamma"}
		store.updatedAt[3] = pgT1.Add(-5 * time.Second)
		store.mu.Unlock()

		if err := sy.SweepUpdated(ctx); err != nil {
			t.Fatalf("SweepUpdated: %v", err)
		}
		store.mu.Lock()
		lastSince := store.sweepSince[len(store.sweepSince)-1]
		store.mu.Unlock()
		wantSince := pgT1.Add(-searchSweepOverlap)
		if !lastSince.Equal(wantSince) {
			t.Fatalf("SweepUpdated since = %s, want %s", lastSince, wantSince)
		}
		eng.mu.Lock()
		has3 := slices.Contains(eng.upsertedIDs, int64(3))
		eng.mu.Unlock()
		if !has3 {
			t.Fatalf("SweepUpdated missed item 3 in PG clock domain; upserted=%v", eng.upsertedIDs)
		}
		if got := eng.getWatermark(); !got.Equal(pgT2) {
			t.Fatalf("SweepUpdated commit watermark = %s, want PG clock %s", got, pgT2)
		}

		// A subsequent idle SweepUpdated with zero changed items must advance in-memory
		// LastIndexedAt without triggering an empty Tantivy Commit (which would wake the writer).
		eng.mu.Lock()
		commitsBeforeIdle := eng.commitCalls
		eng.mu.Unlock()
		pgT3 := pgT2.Add(5 * time.Minute)
		store.mu.Lock()
		store.pgNow = pgT3
		store.mu.Unlock()
		if err := sy.SweepUpdated(ctx); err != nil {
			t.Fatalf("idle SweepUpdated: %v", err)
		}
		eng.mu.Lock()
		commitsAfterIdle := eng.commitCalls
		eng.mu.Unlock()
		if commitsAfterIdle != commitsBeforeIdle {
			t.Fatalf("idle SweepUpdated invoked Commit (%d -> %d), want no empty commit", commitsBeforeIdle, commitsAfterIdle)
		}
		if got := sy.Status().LastIndexedAt; !got.Equal(pgT3) {
			t.Fatalf("idle SweepUpdated LastIndexedAt = %s, want %s", got, pgT3)
		}
	})

	t.Run("mock store without searchClockStore falls back safely to Go UTC", func(t *testing.T) {
		indexDir := t.TempDir()
		eng := &syncTestEngine{indexDir: indexDir}
		inner := &syncTestStore{
			docsByID: map[int64]search.Document{
				1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			},
			updatedAt:  map[int64]time.Time{},
			deletedAt:  map[int64]time.Time{},
			activeLibs: []int64{1},
		}
		store := &noClockSearchStore{inner: inner}

		before := time.Now().UTC().Add(-time.Second)
		sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
		if err := sy.FullRebuild(ctx); err != nil {
			t.Fatalf("FullRebuild fallback: %v", err)
		}
		got := eng.getWatermark()
		after := time.Now().UTC().Add(time.Second)
		if got.Before(before) || got.After(after) {
			t.Fatalf("expected Go UTC fallback timestamp between %s and %s, got %s", before, after, got)
		}
	})
}

func TestSearchSyncerCatchUpRetainsNeedsSweepAndResetsLastFlushFailed(t *testing.T) {
	ctx := context.Background()

	t.Run("CatchUp transient sweep error retains needsSweep until retried", func(t *testing.T) {
		indexDir := t.TempDir()
		t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		t1 := t0.Add(2 * time.Minute)

		// Seed persisted commit watermark and non-empty index so CatchUp takes the sweep path.
		eng := &syncTestEngine{indexDir: indexDir, docCount: 1, syncWatermark: t0}
		store := &syncTestStore{
			pgNow: t1,
			docsByID: map[int64]search.Document{
				1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
				2: {ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Downtime Edit"},
			},
			updatedAt:  map[int64]time.Time{1: t0, 2: t0.Add(time.Minute)},
			deletedAt:  map[int64]time.Time{},
			activeLibs: []int64{1},
			sweepErr:   errors.New("transient pg timeout"),
		}

		sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
		if err := sy.CatchUp(ctx); err == nil {
			t.Fatal("expected CatchUp error on transient sweep failure")
		}
		if eng.Ready() {
			t.Fatal("engine must not be marked ready after failed CatchUp sweep")
		}
		if !sy.hasPendingWork() {
			t.Fatal("expected needsSweep=true retained after transient CatchUp failure")
		}

		// Clear transient error and run FlushDirty: must execute the retained sweep,
		// index downtime item 2, and mark engine ready without waiting 5m for sweepTicker.
		store.mu.Lock()
		store.sweepErr = nil
		store.mu.Unlock()

		if err := sy.FlushDirty(ctx); err != nil {
			t.Fatalf("FlushDirty retry: %v", err)
		}
		if !eng.Ready() {
			t.Fatal("expected engine ready after retained sweep succeeded")
		}
		eng.mu.Lock()
		has2 := slices.Contains(eng.upsertedIDs, int64(2))
		eng.mu.Unlock()
		if !has2 {
			t.Fatalf("downtime mutation item 2 lost after CatchUp retry; upserted=%v", eng.upsertedIDs)
		}
	})

	t.Run("runFlush clears lastFlushFailed when pending work already drained", func(t *testing.T) {
		indexDir := t.TempDir()
		t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		eng := &syncTestEngine{indexDir: indexDir, docCount: 1, syncWatermark: t0}
		store := &syncTestStore{
			pgNow: t0,
			docsByID: map[int64]search.Document{
				1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
				2: {ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"},
			},
			updatedAt:  map[int64]time.Time{},
			deletedAt:  map[int64]time.Time{},
			activeLibs: []int64{1},
		}

		sy := NewSearchSyncer(store, eng, SearchSyncerConfig{
			BatchSize:     100,
			FlushInterval: 300 * time.Millisecond,
			SweepInterval: time.Hour,
		})
		sy.Start(ctx)
		defer sy.Close()

		// Wait for startup CatchUp to finish before injecting transient FlushDirty error.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && !eng.Ready() {
			time.Sleep(5 * time.Millisecond)
		}
		if !eng.Ready() {
			t.Fatal("expected initial CatchUp to mark engine ready")
		}

		// 1. Trigger a failed background flush so lastFlushFailed becomes true.
		store.mu.Lock()
		store.fetchDocErr = errors.New("transient pg error")
		store.mu.Unlock()
		sy.EnqueueItems([]int64{1})
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if sy.Status().SearchConsecutiveErrors > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if sy.Status().SearchConsecutiveErrors == 0 {
			t.Fatal("expected background flush to record transient error")
		}

		// 2. Recover externally via direct FlushDirty so pending work is now empty.
		store.mu.Lock()
		store.fetchDocErr = nil
		store.mu.Unlock()
		if err := sy.FlushDirty(ctx); err != nil {
			t.Fatalf("direct FlushDirty: %v", err)
		}

		// 3. Wait past one FlushInterval so runFlush observes !hasPendingWork() and
		//    resets lastFlushFailed = false.
		time.Sleep(350 * time.Millisecond)

		// 4. Enqueue item 2: wakeCh must NOT be suppressed by stale lastFlushFailed;
		//    it should flush promptly via debounce (well below the 300ms FlushInterval).
		tEnqueue := time.Now()
		sy.EnqueueItems([]int64{2})
		deadline = tEnqueue.Add(180 * time.Millisecond)
		found2 := false
		for time.Now().Before(deadline) {
			eng.mu.Lock()
			found2 = slices.Contains(eng.upsertedIDs, int64(2))
			eng.mu.Unlock()
			if found2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !found2 {
			t.Fatalf("item 2 did not flush via wakeCh within 180ms (lastFlushFailed was not reset)")
		}
	})
}
