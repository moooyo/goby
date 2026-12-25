package catalog

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog/searchsync"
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
	pageLibIDs []int64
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
	s.pageLibIDs = append(s.pageLibIDs, libraryID)
	var ids []int64
	for id, doc := range s.docsByID {
		if id <= afterItemID {
			continue
		}
		if libraryID <= 0 {
			if len(s.activeLibs) > 0 && !slices.Contains(s.activeLibs, doc.LibraryID) {
				continue
			}
		} else if doc.LibraryID != libraryID {
			continue
		}
		ids = append(ids, id)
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

	waitForCondition(t, 2*time.Second, "event-driven coalesced direct upsert", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return slices.Contains(eng.upsertedIDs, int64(10)) && slices.Contains(eng.upsertedIDs, int64(11))
	})
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("event-driven wake took %v; expected debounced wake far below 10s FlushInterval", elapsed)
	}
	store.mu.Lock()
	sweeps := len(store.sweepSince)
	store.mu.Unlock()
	if sweeps != 0 {
		t.Fatalf("explicit ItemIDs delta triggered %d search_updated_at sweeps, want 0 (direct FetchSearchDocsByItemIDs)", sweeps)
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
		wantSince := pgT0.Add(-searchsync.SweepOverlap)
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

	// 1. Inject transient sweep error and enqueue library-level delta -> background tick fails & retains needsSweep.
	store.mu.Lock()
	store.sweepErr = errors.New("transient pg timeout")
	store.docsByID[2] = search.Document{ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"}
	store.updatedAt[2] = t0.Add(time.Second)
	store.pgNow = t0.Add(2 * time.Second)
	store.mu.Unlock()

	sy.EnqueueDelta(CatalogDelta{LibraryID: 1})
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

	// 3. Inject transient upsert error on direct ItemIDs delta -> requeues ItemIDs and recovers.
	store.mu.Lock()
	store.docsByID[3] = search.Document{ItemID: 3, LibraryID: 1, Kind: "movie", Title: "Gamma"}
	store.mu.Unlock()
	eng.mu.Lock()
	eng.upsertErr = errors.New("transient engine error")
	eng.mu.Unlock()

	sy.EnqueueDelta(CatalogDelta{LibraryID: 1, ItemIDs: []int64{3}})
	waitForCondition(t, 2*time.Second, "syncer records degraded error on direct upsert", func() bool {
		return sy.Status().SearchDegraded
	})

	eng.mu.Lock()
	eng.upsertErr = nil
	eng.mu.Unlock()
	waitForCondition(t, 2*time.Second, "syncer recovers direct ItemIDs upsert", func() bool {
		if sy.Status().SearchDegraded {
			return false
		}
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return slices.Contains(eng.upsertedIDs, int64(3))
	})
}

type diskAwareTestEngine struct {
	syncTestEngine
	insertedIDs       []int64
	watermarks        []int64
	watermarkReady    bool
	watermarkMS       int64
	everMarkedUnready bool
	setWatermarkCalls int
}

func (e *diskAwareTestEngine) SetReady(ready bool) {
	e.mu.Lock()
	if !ready {
		e.everMarkedUnready = true
	}
	e.ready = ready
	e.mu.Unlock()
}

func (e *diskAwareTestEngine) Stats(context.Context) (search.Stats, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.statsCalls++
	return search.Stats{
		SchemaVersion:   search.SchemaVersion,
		DocCount:        e.docCount,
		SegmentCount:    1,
		LastIndexedAtMS: e.watermarkMS,
		Ready:           e.watermarkReady,
	}, nil
}

func (e *diskAwareTestEngine) InsertBatch(_ context.Context, docs []search.Document, _ bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, d := range docs {
		e.insertedIDs = append(e.insertedIDs, d.ItemID)
	}
	e.docCount += uint64(len(docs))
	return nil
}

func (e *diskAwareTestEngine) SetWatermark(_ context.Context, lastIndexedAtMS int64, ready bool, commit bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.setWatermarkCalls++
	if commit {
		e.commitCalls++
		if e.commitErr != nil {
			return e.commitErr
		}
	}
	if !ready {
		e.everMarkedUnready = true
	}
	e.watermarkMS = lastIndexedAtMS
	e.watermarkReady = ready
	e.ready = ready
	e.watermarks = append(e.watermarks, lastIndexedAtMS)
	return nil
}

func (e *diskAwareTestEngine) PersistedWatermark() (int64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.watermarkMS, e.watermarkReady
}

type pagedSweepRow struct {
	id        int64
	updatedAt time.Time
	deleted   bool
}

type pagedSyncTestStore struct {
	syncTestStore
	rows         []pagedSweepRow
	pageCalls    int
	failOnCall   int
	maxPageLimit int
}

func (s *pagedSyncTestStore) FetchSearchItemIDsUpdatedPage(
	_ context.Context,
	afterUpdatedAt time.Time,
	afterItemID int64,
	limit int,
) ([]int64, []int64, searchSweepCursor, int, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pageCalls++
	if limit > s.maxPageLimit {
		s.maxPageLimit = limit
	}
	if s.failOnCall > 0 && s.pageCalls == s.failOnCall {
		return nil, nil, searchSweepCursor{}, 0, time.Time{}, errors.New("injected page error")
	}
	sorted := slices.Clone(s.rows)
	slices.SortFunc(sorted, func(a, b pagedSweepRow) int {
		if a.updatedAt.Before(b.updatedAt) {
			return -1
		}
		if a.updatedAt.After(b.updatedAt) {
			return 1
		}
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})
	var (
		upserts  []int64
		deletes  []int64
		cursor   = searchSweepCursor{UpdatedAt: afterUpdatedAt.UTC(), ItemID: afterItemID}
		rowCount int
	)
	for _, r := range sorted {
		if r.updatedAt.Before(afterUpdatedAt) || (r.updatedAt.Equal(afterUpdatedAt) && r.id <= afterItemID) {
			continue
		}
		if rowCount >= limit {
			break
		}
		rowCount++
		cursor = searchSweepCursor{UpdatedAt: r.updatedAt.UTC(), ItemID: r.id}
		if r.deleted {
			deletes = append(deletes, r.id)
		} else {
			upserts = append(upserts, r.id)
		}
	}
	return upserts, deletes, cursor, rowCount, s.currentNowLocked(), nil
}

func TestSearchSyncerWarmStartupSkipsRebuildWithZeroDowntime(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(30 * time.Second)

	eng := &diskAwareTestEngine{
		watermarkMS:    t0.UnixMilli(),
		watermarkReady: true,
	}
	eng.ready = true
	eng.docCount = 100

	store := &syncTestStore{
		pgNow: t1,
		docsByID: map[int64]search.Document{
			500: {ItemID: 500, LibraryID: 1, Kind: "movie", Title: "Added While Offline"},
		},
		updatedAt:  map[int64]time.Time{500: t0.Add(5 * time.Second)},
		deletedAt:  map[int64]time.Time{},
		activeLibs: []int64{1},
	}

	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 100})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("warm startup Sync: %v", err)
	}
	if eng.resetCalls != 0 {
		t.Fatalf("warm startup called Reset %d times, want 0", eng.resetCalls)
	}
	if eng.everMarkedUnready {
		t.Fatal("warm startup must never mark ready=false")
	}
	if !eng.Ready() {
		t.Fatal("engine must remain Ready throughout warm startup")
	}
	if !slices.Contains(eng.upsertedIDs, int64(500)) {
		t.Fatalf("warm catch-up sweep missed offline item 500: upserted=%v", eng.upsertedIDs)
	}
	if got := eng.watermarkMS; got != t1.UnixMilli() {
		t.Fatalf("persisted watermark = %d, want %d", got, t1.UnixMilli())
	}

	// Simulate warm crash-restart where disk-backed index survived with watermark.
	eng.triggerRestart()
	if eng.everMarkedUnready || !eng.Ready() {
		t.Fatal("warm crash-restart must keep engine Ready with zero downtime")
	}
	if sy.needsRebuildNow() {
		t.Fatal("warm crash-restart must schedule incremental sweep, not FullRebuild")
	}
}

func TestSearchSyncerColdRebuildUsesInsertBatchAndPersistsWatermark(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)

	eng := &diskAwareTestEngine{}
	store := &syncTestStore{
		pgNow: t0,
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "One"},
			2: {ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Two"},
			3: {ItemID: 3, LibraryID: 1, Kind: "movie", Title: "Three"},
		},
		updatedAt:  map[int64]time.Time{},
		deletedAt:  map[int64]time.Time{},
		activeLibs: []int64{1},
	}

	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 2})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("cold Sync: %v", err)
	}
	if eng.resetCalls != 1 {
		t.Fatalf("resetCalls = %d, want 1", eng.resetCalls)
	}
	if len(eng.upsertedIDs) != 0 {
		t.Fatalf("cold rebuild called UpsertBatch (%v), want InsertBatch only", eng.upsertedIDs)
	}
	if !slices.Equal(eng.insertedIDs, []int64{1, 2, 3}) {
		t.Fatalf("insertedIDs = %v, want [1 2 3]", eng.insertedIDs)
	}
	if !eng.Ready() || !eng.watermarkReady || eng.watermarkMS != t0.UnixMilli() {
		t.Fatalf("post-rebuild watermark = (%d, ready=%v), want (%d, true)", eng.watermarkMS, eng.watermarkReady, t0.UnixMilli())
	}
}

func TestSearchSyncerBoundedKeysetSweepAndResumableWatermark(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	tEnd := t0.Add(60 * time.Second)

	eng := &diskAwareTestEngine{
		watermarkMS:    t0.UnixMilli(),
		watermarkReady: true,
	}
	eng.ready = true

	store := &pagedSyncTestStore{
		syncTestStore: syncTestStore{
			pgNow: tEnd,
			docsByID: map[int64]search.Document{
				10: {ItemID: 10, LibraryID: 1, Kind: "movie", Title: "M10"},
				11: {ItemID: 11, LibraryID: 1, Kind: "movie", Title: "M11"},
				12: {ItemID: 12, LibraryID: 1, Kind: "movie", Title: "M12"},
				13: {ItemID: 13, LibraryID: 1, Kind: "movie", Title: "M13"},
				14: {ItemID: 14, LibraryID: 1, Kind: "movie", Title: "M14"},
			},
			updatedAt:  map[int64]time.Time{},
			deletedAt:  map[int64]time.Time{},
			activeLibs: []int64{1},
		},
		rows: []pagedSweepRow{
			{id: 10, updatedAt: t0.Add(1 * time.Second)},
			{id: 11, updatedAt: t0.Add(2 * time.Second)},
			{id: 12, updatedAt: t0.Add(3 * time.Second)},
			{id: 99, updatedAt: t0.Add(4 * time.Second), deleted: true},
			{id: 13, updatedAt: t0.Add(5 * time.Second)},
			{id: 14, updatedAt: t0.Add(6 * time.Second)},
		},
	}

	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{
		BatchSize:     2,
		SweepPageSize: 2,
	})
	// Fail on page 2 to verify page 1's watermark was already persisted & committed.
	store.failOnCall = 2
	if err := sy.SweepUpdated(ctx); err == nil {
		t.Fatal("expected SweepUpdated to fail on injected page 2 error")
	}
	if got := eng.watermarkMS; got != t0.Add(2*time.Second).UnixMilli() {
		t.Fatalf("watermark after page 1 = %d, want %d", got, t0.Add(2*time.Second).UnixMilli())
	}

	// Clear injected error and finish remaining pages.
	store.failOnCall = 0
	if err := sy.SweepUpdated(ctx); err != nil {
		t.Fatalf("recovery SweepUpdated: %v", err)
	}
	if store.maxPageLimit != 2 {
		t.Fatalf("maxPageLimit = %d, want 2", store.maxPageLimit)
	}
	if store.pageCalls < 4 {
		t.Fatalf("expected >=4 bounded keyset page queries, got %d", store.pageCalls)
	}
	for _, id := range []int64{10, 11, 12, 13, 14} {
		if !slices.Contains(eng.upsertedIDs, id) {
			t.Fatalf("missing upserted id %d in %v", id, eng.upsertedIDs)
		}
	}
	if !slices.Contains(eng.deletedItems, int64(99)) {
		t.Fatalf("missing soft-deleted id 99 in %v", eng.deletedItems)
	}
	if got := eng.watermarkMS; got != tEnd.UnixMilli() {
		t.Fatalf("final persisted watermark = %d, want %d", got, tEnd.UnixMilli())
	}
}

func TestSearchDocsQueriesUseBatchedEntitiesCTEWithoutLateral(t *testing.T) {
	for name, sqlText := range map[string]string{
		"by_ids":          searchsync.SearchDocsByIDsSQL,
		"page_all":        searchsync.SearchDocsPageAllSQL,
		"page_by_library": searchsync.SearchDocsPageByLibrarySQL,
	} {
		upper := strings.ToUpper(sqlText)
		if strings.Contains(upper, "LATERAL") {
			t.Fatalf("%s query still contains LATERAL:\n%s", name, sqlText)
		}
		if !strings.Contains(upper, "ENTS AS (") || !strings.Contains(upper, "WHERE IE.ITEM_ID IN (SELECT ID FROM PAGE)") || !strings.Contains(upper, "GROUP BY IE.ITEM_ID") {
			t.Fatalf("%s query missing batched page-scoped ents CTE:\n%s", name, sqlText)
		}
	}
}

func TestSearchSyncerFullRebuildStreamsAllLibrariesViaPrimaryKeyIndex(t *testing.T) {
	ctx := context.Background()
	store := &syncTestStore{
		pgNow:      time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
		activeLibs: []int64{1, 2},
		docsByID: map[int64]search.Document{
			10: {ItemID: 10, LibraryID: 1, Kind: "movie", Title: "Lib1 Alpha"},
			20: {ItemID: 20, LibraryID: 2, Kind: "movie", Title: "Lib2 Beta"},
			30: {ItemID: 30, LibraryID: 3, Kind: "movie", Title: "Deleted Lib3"},
			40: {ItemID: 40, LibraryID: 1, Kind: "series", Title: "Lib1 Gamma"},
		},
	}
	eng := &syncTestEngine{}
	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 2})
	if err := sy.FullRebuild(ctx); err != nil {
		t.Fatalf("FullRebuild: %v", err)
	}
	// Every FetchSearchDocsPage call must use libraryID=0 (searchDocsPageAllSQL over catalog_items_pkey).
	store.mu.Lock()
	pageLibs := slices.Clone(store.pageLibIDs)
	store.mu.Unlock()
	if len(pageLibs) == 0 {
		t.Fatal("expected at least one FetchSearchDocsPage call")
	}
	for _, libID := range pageLibs {
		if libID != 0 {
			t.Fatalf("FullRebuild called FetchSearchDocsPage with libraryID=%d, want 0 (indexed all-libraries scan): %v", libID, pageLibs)
		}
	}
	slices.Sort(eng.upsertedIDs)
	if !slices.Equal(eng.upsertedIDs, []int64{10, 20, 40}) {
		t.Fatalf("FullRebuild indexed IDs = %v, want [10 20 40]", eng.upsertedIDs)
	}
}
