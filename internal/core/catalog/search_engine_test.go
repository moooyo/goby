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
	ready         bool
	docCount      uint64
	resetCalls    int
	commitCalls   int
	statsCalls    int
	upsertedIDs   []int64
	deletedItems  []int64
	deletedLibs   []int64
	onRestart     func()
	commitErr     error
	upsertErr     error
	onCommitStart func()
}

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
	return search.Stats{
		SchemaVersion: search.SchemaVersion,
		DocCount:      e.docCount,
		SegmentCount:  1,
	}, nil
}

func (e *syncTestEngine) Reset(context.Context) error {
	e.mu.Lock()
	e.resetCalls++
	e.docCount = 0
	e.mu.Unlock()
	return nil
}

func (e *syncTestEngine) UpsertBatch(_ context.Context, docs []search.Document, _ bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.upsertErr != nil {
		return e.upsertErr
	}
	for _, d := range docs {
		e.upsertedIDs = append(e.upsertedIDs, d.ItemID)
	}
	e.docCount += uint64(len(docs))
	return nil
}

func (e *syncTestEngine) DeleteItems(_ context.Context, itemIDs []int64, _ bool) error {
	e.mu.Lock()
	e.deletedItems = append(e.deletedItems, itemIDs...)
	e.mu.Unlock()
	return nil
}

func (e *syncTestEngine) DeleteLibrary(_ context.Context, libraryID int64, _ bool) error {
	e.mu.Lock()
	e.deletedLibs = append(e.deletedLibs, libraryID)
	e.mu.Unlock()
	return nil
}

func (e *syncTestEngine) Commit(_ context.Context) error {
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
	return nil
}

func (e *syncTestEngine) Search(context.Context, search.SearchQuery) ([]int64, error) {
	return nil, nil
}

type syncTestStore struct {
	mu         sync.Mutex
	pgNow      time.Time
	docsByID   map[int64]search.Document
	updatedAt  map[int64]time.Time
	deletedAt  map[int64]time.Time
	activeLibs []int64
	sweepSince []time.Time
	sweepErr   error
}

func (s *syncTestStore) currentNowLocked() time.Time {
	if !s.pgNow.IsZero() {
		return s.pgNow.UTC()
	}
	return time.Now().UTC()
}

func (s *syncTestStore) SearchServerNow(context.Context) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentNowLocked(), nil
}

func (s *syncTestStore) FetchSearchItemIDsUpdatedSince(_ context.Context, since time.Time, _ int) ([]int64, []int64, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepSince = append(s.sweepSince, since.UTC())
	if s.sweepErr != nil {
		return nil, nil, time.Time{}, s.sweepErr
	}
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
	for id, ts := range s.deletedAt {
		if !ts.Before(since) && !slices.Contains(deletes, id) {
			deletes = append(deletes, id)
		}
	}
	slices.Sort(upserts)
	slices.Sort(deletes)
	return upserts, deletes, s.currentNowLocked(), nil
}

func (s *syncTestStore) FetchSearchDocsByItemIDs(_ context.Context, itemIDs []int64) ([]search.Document, []int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var docs []search.Document
	var missing []int64
	for _, id := range itemIDs {
		if doc, ok := s.docsByID[id]; ok {
			docs = append(docs, doc)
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
	for id, doc := range s.docsByID {
		if doc.LibraryID == libraryID && id > afterItemID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	docs := make([]search.Document, 0, len(ids))
	var maxID int64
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

type noClockSearchStore struct {
	inner *syncTestStore
}

func (s *noClockSearchStore) FetchSearchItemIDsUpdatedSince(ctx context.Context, since time.Time, limit int) ([]int64, []int64, time.Time, error) {
	return s.inner.FetchSearchItemIDsUpdatedSince(ctx, since, limit)
}
func (s *noClockSearchStore) FetchSearchDocsByItemIDs(ctx context.Context, itemIDs []int64) ([]search.Document, []int64, error) {
	return s.inner.FetchSearchDocsByItemIDs(ctx, itemIDs)
}
func (s *noClockSearchStore) FetchSearchDocsPage(ctx context.Context, libraryID int64, afterItemID int64, limit int) ([]search.Document, int64, error) {
	return s.inner.FetchSearchDocsPage(ctx, libraryID, afterItemID, limit)
}
func (s *noClockSearchStore) ListActiveSearchLibraryIDs(ctx context.Context) ([]int64, error) {
	return s.inner.ListActiveSearchLibraryIDs(ctx)
}
func (s *noClockSearchStore) LoadItemSummariesByIDs(ctx context.Context, access UserAccess, itemIDs []int64) ([]ItemSummary, error) {
	return s.inner.LoadItemSummariesByIDs(ctx, access, itemIDs)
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
	t.Fatalf("timed out waiting for %s", desc)
}

func TestSearchSyncerEventDrivenWakeAndCoalescing(t *testing.T) {
	now := time.Now().UTC()
	eng := &syncTestEngine{}
	store := &syncTestStore{
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
		},
		updatedAt:  map[int64]time.Time{1: now},
		deletedAt:  map[int64]time.Time{},
		activeLibs: []int64{1},
	}
	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{
		FlushInterval: 10 * time.Second,
		SweepInterval: time.Hour,
		BatchSize:     100,
	})
	sy.Start(t.Context())
	defer sy.Close()

	waitForCondition(t, 2*time.Second, "initial startup FullRebuild ready", func() bool {
		return eng.Ready() && sy.Status().SearchReady && eng.resetCalls == 1
	})

	store.mu.Lock()
	t1 := time.Now().UTC()
	store.docsByID[10] = search.Document{ItemID: 10, LibraryID: 1, Kind: "movie", Title: "Ten"}
	store.docsByID[11] = search.Document{ItemID: 11, LibraryID: 1, Kind: "movie", Title: "Eleven"}
	store.updatedAt[10] = t1
	store.updatedAt[11] = t1
	store.mu.Unlock()

	start := time.Now()
	sy.EnqueueDelta(CatalogDelta{LibraryID: 1, ItemIDs: []int64{10}})
	sy.EnqueueDelta(CatalogDelta{LibraryID: 1, ItemIDs: []int64{11}})

	waitForCondition(t, 2*time.Second, "event-driven coalesced sweep", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return slices.Contains(eng.upsertedIDs, int64(10)) && slices.Contains(eng.upsertedIDs, int64(11))
	})
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("event-driven wake took %v; expected debounced wake far below 10s FlushInterval", elapsed)
	}
}

func TestSearchSyncerStatelessRestartAlwaysRebuilds(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	eng := &syncTestEngine{}
	store := &syncTestStore{
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			2: {ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"},
		},
		updatedAt:  map[int64]time.Time{1: now, 2: now},
		deletedAt:  map[int64]time.Time{},
		activeLibs: []int64{1},
	}
	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})

	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}
	if !eng.Ready() || eng.resetCalls != 1 || eng.docCount != 2 {
		t.Fatalf("initial build state: ready=%v resets=%d docs=%d", eng.Ready(), eng.resetCalls, eng.docCount)
	}

	// Simulate stateless goby-search subprocess crash & respawn:
	// OnRestart marks engine unready immediately and schedules FullRebuild.
	eng.triggerRestart()
	if eng.Ready() {
		t.Fatal("engine must be marked unready immediately on stateless restart")
	}
	if !sy.hasPendingWork() || !sy.needsRebuildNow() {
		t.Fatal("expected needsFullRebuild=true after subprocess restart")
	}

	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("Sync after restart: %v", err)
	}
	if !eng.Ready() || eng.resetCalls != 2 || eng.docCount != 2 {
		t.Fatalf("post-restart rebuild state: ready=%v resets=%d docs=%d", eng.Ready(), eng.resetCalls, eng.docCount)
	}
}

func TestSearchSyncerHardDeletesAndFailurePromotion(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	eng := &syncTestEngine{}
	store := &syncTestStore{
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			2: {ItemID: 2, LibraryID: 2, Kind: "movie", Title: "Beta"},
		},
		updatedAt:  map[int64]time.Time{1: now, 2: now},
		deletedAt:  map[int64]time.Time{},
		activeLibs: []int64{1, 2},
	}
	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	// Hard delete item + hard delete library with transient commit error promotes
	// cleanly to FullRebuild (no requeue bookkeeping).
	eng.mu.Lock()
	eng.commitErr = errors.New("transient ipc error")
	eng.mu.Unlock()

	sy.EnqueueDelta(CatalogDelta{LibraryID: 1, DeletedItemIDs: []int64{1}})
	sy.EnqueueDelta(CatalogDelta{LibraryID: 2, Deleted: true})
	if err := sy.Sync(ctx); err == nil {
		t.Fatal("expected Sync to fail on commit error")
	}
	if !sy.needsRebuildNow() {
		t.Fatal("expected failed hard-delete sync to promote to needsFullRebuild")
	}

	// Clear error and remove deleted items from PG truth -> next Sync runs clean FullRebuild.
	store.mu.Lock()
	delete(store.docsByID, 1)
	delete(store.docsByID, 2)
	store.activeLibs = []int64{1}
	store.mu.Unlock()
	eng.mu.Lock()
	eng.commitErr = nil
	eng.mu.Unlock()

	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("recovery Sync: %v", err)
	}
	if eng.resetCalls != 2 || !eng.Ready() || sy.hasPendingWork() {
		t.Fatalf("expected clean recovery rebuild: resets=%d ready=%v pending=%v", eng.resetCalls, eng.Ready(), sy.hasPendingWork())
	}
}

func TestSearchSyncerPGClockDomainAndIdleSweepNoCommit(t *testing.T) {
	ctx := t.Context()
	t.Run("FullRebuild and SweepUpdated stay in PG clock domain and idle sweep skips Commit", func(t *testing.T) {
		pgT0 := time.Date(2024, 3, 10, 8, 0, 0, 0, time.UTC)
		eng := &syncTestEngine{}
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
		if got := sy.Status().LastIndexedAt; !got.Equal(pgT0) {
			t.Fatalf("FullRebuild LastIndexedAt = %s, want PG clock %s", got, pgT0)
		}

		// Item 2 updated 5s before pgT0 (within the 10s overlap window).
		pgT1 := pgT0.Add(15 * time.Second)
		store.mu.Lock()
		store.pgNow = pgT1
		store.docsByID[2] = search.Document{ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"}
		store.updatedAt[2] = pgT0.Add(-5 * time.Second)
		store.mu.Unlock()

		if err := sy.SweepUpdated(ctx); err != nil {
			t.Fatalf("SweepUpdated: %v", err)
		}
		wantSince := pgT0.Add(-searchSweepOverlap)
		if got := store.sweepSince[len(store.sweepSince)-1]; !got.Equal(wantSince) {
			t.Fatalf("SweepUpdated since = %s, want %s", got, wantSince)
		}
		if !slices.Contains(eng.upsertedIDs, int64(2)) {
			t.Fatalf("SweepUpdated missed item 2: upserted=%v", eng.upsertedIDs)
		}
		if got := sy.Status().LastIndexedAt; !got.Equal(pgT1) {
			t.Fatalf("SweepUpdated LastIndexedAt = %s, want %s", got, pgT1)
		}

		// Idle SweepUpdated with zero changed items must advance LastIndexedAt
		// without invoking an empty Tantivy Commit (keeps idle writer released).
		commitsBefore := eng.commitCalls
		pgT2 := pgT1.Add(5 * time.Minute)
		store.mu.Lock()
		store.pgNow = pgT2
		store.mu.Unlock()

		if err := sy.SweepUpdated(ctx); err != nil {
			t.Fatalf("idle SweepUpdated: %v", err)
		}
		if eng.commitCalls != commitsBefore {
			t.Fatalf("idle SweepUpdated called Commit (%d -> %d), want no empty commit", commitsBefore, eng.commitCalls)
		}
		if got := sy.Status().LastIndexedAt; !got.Equal(pgT2) {
			t.Fatalf("idle SweepUpdated LastIndexedAt = %s, want %s", got, pgT2)
		}
	})

	t.Run("mock store without searchClockStore falls back safely to Go UTC", func(t *testing.T) {
		eng := &syncTestEngine{}
		inner := &syncTestStore{
			docsByID: map[int64]search.Document{
				1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			},
			updatedAt:  map[int64]time.Time{},
			deletedAt:  map[int64]time.Time{},
			activeLibs: []int64{1},
		}
		store := &noClockSearchStore{inner: inner}

		sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
		before := time.Now().UTC().Add(-time.Second)
		if err := sy.FullRebuild(ctx); err != nil {
			t.Fatalf("FullRebuild fallback: %v", err)
		}
		after := time.Now().UTC().Add(time.Second)
		got := sy.Status().LastIndexedAt
		if got.Before(before) || got.After(after) {
			t.Fatalf("fallback LastIndexedAt = %s, want within [%s, %s]", got, before, after)
		}
	})
}

func TestSearchSyncerTransientSweepErrorRetainsNeedsSweepAndResetsBackoff(t *testing.T) {
	ctx := t.Context()
	t0 := time.Now().UTC()
	eng := &syncTestEngine{}
	store := &syncTestStore{
		pgNow: t0,
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
		},
		updatedAt:  map[int64]time.Time{1: t0},
		deletedAt:  map[int64]time.Time{},
		activeLibs: []int64{1},
	}
	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{
		FlushInterval: 100 * time.Millisecond,
		SweepInterval: time.Hour,
		BatchSize:     100,
	})
	sy.Start(ctx)
	defer sy.Close()

	waitForCondition(t, 2*time.Second, "startup FullRebuild ready", func() bool {
		return eng.Ready() && sy.Status().SearchReady
	})

	// 1. Inject transient sweep error and enqueue delta -> background tick fails & retains needsSweep.
	store.mu.Lock()
	store.sweepErr = errors.New("transient pg timeout")
	store.docsByID[2] = search.Document{ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"}
	store.updatedAt[2] = t0.Add(time.Second)
	store.pgNow = t0.Add(2 * time.Second)
	store.mu.Unlock()

	sy.EnqueueDelta(CatalogDelta{LibraryID: 1, ItemIDs: []int64{2}})
	waitForCondition(t, 2*time.Second, "syncer records degraded error", func() bool {
		return sy.Status().SearchDegraded
	})

	// 2. Clear error -> next tick recovers and indexes item 2.
	store.mu.Lock()
	store.sweepErr = nil
	store.mu.Unlock()
	waitForCondition(t, 2*time.Second, "syncer recovers after transient error", func() bool {
		if sy.Status().SearchDegraded {
			return false
		}
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return slices.Contains(eng.upsertedIDs, int64(2))
	})
}
