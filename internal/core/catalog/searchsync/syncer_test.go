package searchsync

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/search"
)

type stubStore struct {
	docs []search.Document
	now  time.Time
}

func (s *stubStore) SearchServerNow(context.Context) (time.Time, error) { return s.now, nil }
func (s *stubStore) FetchSearchItemIDsUpdatedSince(context.Context, time.Time, int) ([]int64, []int64, time.Time, error) {
	return nil, nil, s.now, nil
}
func (s *stubStore) FetchSearchDocsByItemIDs(_ context.Context, ids []int64) ([]search.Document, []int64, error) {
	var docs []search.Document
	var missing []int64
	for _, id := range ids {
		found := false
		for _, d := range s.docs {
			if d.ItemID == id {
				docs = append(docs, d)
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, id)
		}
	}
	return docs, missing, nil
}
func (s *stubStore) FetchSearchDocsPage(_ context.Context, _ int64, afterID int64, limit int) ([]search.Document, int64, error) {
	var out []search.Document
	maxID := afterID
	for _, d := range s.docs {
		if d.ItemID > afterID {
			out = append(out, d)
			if d.ItemID > maxID {
				maxID = d.ItemID
			}
			if len(out) >= limit {
				break
			}
		}
	}
	return out, maxID, nil
}
func (s *stubStore) ListActiveSearchLibraryIDs(context.Context) ([]int64, error) {
	return []int64{1}, nil
}

func TestSyncerRebuildAndDeltaEviction(t *testing.T) {
	ctx := context.Background()
	eng := search.NewClient(search.Config{})
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close(ctx) }()

	store := &stubStore{
		now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
		docs: []search.Document{
			{ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Arrival"},
			{ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Blade Runner"},
		},
	}
	sy := NewSyncer(store, eng, Config{BatchSize: 16})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}
	if !sy.Status().SearchReady || sy.LastSeq() != 1 {
		t.Fatalf("unexpected syncer status after rebuild: %+v seq=%d", sy.Status(), sy.LastSeq())
	}

	sy.EnqueueDelta(Delta{LibraryID: 1, DeletedItemIDs: []int64{2}})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("delta delete Sync: %v", err)
	}
	ids, err := eng.Search(ctx, search.SearchQuery{Q: "Arrival", Access: search.AccessFilter{AllLibraries: true}, Limit: 10})
	if err != nil || !slices.Equal(ids, []int64{1}) {
		t.Fatalf("Search(Arrival) = (%v, %v), want [1]", ids, err)
	}
	ids, err = eng.Search(ctx, search.SearchQuery{Q: "Blade", Access: search.AccessFilter{AllLibraries: true}, Limit: 10})
	if err != nil || len(ids) != 0 {
		t.Fatalf("Search(Blade) after delete = (%v, %v), want []", ids, err)
	}
}

type spyDeferredEngine struct {
	*search.Client
	mu                 sync.Mutex
	deferredCalls      int
	deferredCommitTrue int
	fullCommitTrue     int
	fullCommitFalse    int
}

func (e *spyDeferredEngine) SetWatermark(ctx context.Context, lastIndexedAtMS int64, ready bool, commit bool) error {
	e.mu.Lock()
	if commit {
		e.fullCommitTrue++
	} else {
		e.fullCommitFalse++
	}
	e.mu.Unlock()
	return e.Client.SetWatermark(ctx, lastIndexedAtMS, ready, commit)
}

func (e *spyDeferredEngine) SetWatermarkDeferred(ctx context.Context, lastIndexedAtMS int64, ready bool, commit bool) error {
	e.mu.Lock()
	e.deferredCalls++
	if commit {
		e.deferredCommitTrue++
	}
	e.mu.Unlock()
	return e.Client.SetWatermarkDeferred(ctx, lastIndexedAtMS, ready, commit)
}

type timestampedTestStore struct {
	mu           sync.Mutex
	now          time.Time
	docs         map[int64]search.Document
	rows         map[int64]SweepRow
	pageCalls    int
	docsPageCnt  int
	fetchDocsCnt int
	fetchErr     error
}

func (s *timestampedTestStore) SearchServerNow(context.Context) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now, nil
}

func (s *timestampedTestStore) FetchSearchItemIDsUpdatedSince(context.Context, time.Time, int) ([]int64, []int64, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return nil, nil, s.now, nil
}

func (s *timestampedTestStore) FetchSearchDocsByItemIDs(_ context.Context, ids []int64) ([]search.Document, []int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fetchErr != nil {
		return nil, nil, s.fetchErr
	}
	s.fetchDocsCnt += len(ids)
	var docs []search.Document
	var missing []int64
	for _, id := range ids {
		if d, ok := s.docs[id]; ok {
			docs = append(docs, d)
		} else {
			missing = append(missing, id)
		}
	}
	return docs, missing, nil
}

func (s *timestampedTestStore) FetchSearchDocsWithTimestampsByItemIDs(_ context.Context, ids []int64) ([]search.Document, map[int64]time.Time, []int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fetchErr != nil {
		return nil, nil, nil, s.fetchErr
	}
	s.fetchDocsCnt += len(ids)
	var docs []search.Document
	var missing []int64
	ts := make(map[int64]time.Time, len(ids))
	for _, id := range ids {
		if d, ok := s.docs[id]; ok {
			docs = append(docs, d)
			if r, rok := s.rows[id]; rok {
				ts[id] = r.UpdatedAt
			} else {
				ts[id] = s.now
			}
		} else {
			missing = append(missing, id)
		}
	}
	return docs, ts, missing, nil
}

func (s *timestampedTestStore) FetchSearchItemRowsUpdatedPage(_ context.Context, afterUpdatedAt time.Time, afterItemID int64, limit int) ([]SweepRow, SweepCursor, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pageCalls++
	var matched []SweepRow
	for _, r := range s.rows {
		if r.UpdatedAt.After(afterUpdatedAt) || (r.UpdatedAt.Equal(afterUpdatedAt) && r.ItemID > afterItemID) {
			matched = append(matched, r)
		}
	}
	slices.SortFunc(matched, func(a, b SweepRow) int {
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			if a.UpdatedAt.Before(b.UpdatedAt) {
				return -1
			}
			return 1
		}
		if a.ItemID < b.ItemID {
			return -1
		}
		if a.ItemID > b.ItemID {
			return 1
		}
		return 0
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	cursor := SweepCursor{UpdatedAt: afterUpdatedAt, ItemID: afterItemID}
	if len(matched) > 0 {
		last := matched[len(matched)-1]
		cursor = SweepCursor{UpdatedAt: last.UpdatedAt, ItemID: last.ItemID}
	}
	return matched, cursor, s.now, nil
}

func (s *timestampedTestStore) FetchSearchDocsPage(_ context.Context, _ int64, afterID int64, limit int) ([]search.Document, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.docsPageCnt++
	var ids []int64
	for id := range s.docs {
		if id > afterID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	out := make([]search.Document, 0, len(ids))
	maxID := afterID
	for _, id := range ids {
		out = append(out, s.docs[id])
		maxID = id
	}
	return out, maxID, nil
}

func (s *timestampedTestStore) ListActiveSearchLibraryIDs(context.Context) ([]int64, error) {
	return []int64{1}, nil
}

func TestSyncerWarmRestartFromDiskSnapshotSkipsColdRebuild(t *testing.T) {
	ctx := context.Background()
	snapPath := filepath.Join(t.TempDir(), "syncer.snap")
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	store := &timestampedTestStore{
		now: t0,
		docs: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Arrival"},
			2: {ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Dune"},
		},
		rows: map[int64]SweepRow{
			1: {ItemID: 1, UpdatedAt: t0},
			2: {ItemID: 2, UpdatedAt: t0},
		},
	}

	eng1 := search.NewClient(search.Config{SnapshotPath: snapPath})
	if err := eng1.Start(ctx); err != nil {
		t.Fatalf("eng1.Start: %v", err)
	}
	sy1 := NewSyncer(store, eng1, Config{BatchSize: 16})
	if err := sy1.Sync(ctx); err != nil {
		t.Fatalf("sy1 cold Sync: %v", err)
	}
	if err := eng1.Close(ctx); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}

	// Simulate an item added while the node was offline.
	t1 := t0.Add(30 * time.Second)
	store.mu.Lock()
	store.docsPageCnt = 0
	store.now = t1
	store.docs[3] = search.Document{ItemID: 3, LibraryID: 1, Kind: "movie", Title: "Interstellar"}
	store.rows[3] = SweepRow{ItemID: 3, UpdatedAt: t0.Add(15 * time.Second)}
	store.mu.Unlock()

	eng2 := search.NewClient(search.Config{SnapshotPath: snapPath})
	if err := eng2.Start(ctx); err != nil {
		t.Fatalf("eng2.Start: %v", err)
	}
	defer func() { _ = eng2.Close(ctx) }()

	sy2 := NewSyncer(store, eng2, Config{BatchSize: 16})
	if err := sy2.Sync(ctx); err != nil {
		t.Fatalf("sy2 warm Sync: %v", err)
	}
	if store.docsPageCnt != 0 {
		t.Fatalf("warm restart triggered cold FetchSearchDocsPage %d times, want 0", store.docsPageCnt)
	}
	for _, tc := range []struct {
		q    string
		want []int64
	}{
		{"Arrival", []int64{1}},
		{"Dune", []int64{2}},
		{"Interstellar", []int64{3}},
	} {
		ids, err := eng2.Search(ctx, search.SearchQuery{Q: tc.q, Access: search.AccessFilter{AllLibraries: true}, Limit: 10})
		if err != nil || !slices.Equal(ids, tc.want) {
			t.Fatalf("warm Search(%q) = (%v, %v), want %v", tc.q, ids, err, tc.want)
		}
	}
}

func TestSyncerMultiPageSweepDefersCompactionAndSkipsAlreadyDeletedCommits(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	store := &timestampedTestStore{
		now:  t0,
		docs: make(map[int64]search.Document),
		rows: make(map[int64]SweepRow),
	}
	for id := int64(1); id <= 10; id++ {
		store.docs[id] = search.Document{ItemID: id, LibraryID: 1, Kind: "movie", Title: "Seed Movie"}
		store.rows[id] = SweepRow{ItemID: id, UpdatedAt: t0.Add(-time.Minute)}
	}

	raw := search.NewClient(search.Config{})
	if err := raw.Start(ctx); err != nil {
		t.Fatalf("raw.Start: %v", err)
	}
	defer func() { _ = raw.Close(ctx) }()
	eng := &spyDeferredEngine{Client: raw}

	sy := NewSyncer(store, eng, Config{BatchSize: 4, SweepPageSize: 3})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}
	// Reset spy counters after initial rebuild.
	eng.mu.Lock()
	eng.deferredCalls = 0
	eng.deferredCommitTrue = 0
	eng.fullCommitTrue = 0
	eng.fullCommitFalse = 0
	eng.mu.Unlock()

	// Update 10 items so SweepPageSize=3 spans 4 pages (3 intermediate + 1 final).
	t1 := t0.Add(time.Minute)
	store.mu.Lock()
	store.now = t1
	for id := int64(1); id <= 10; id++ {
		store.docs[id] = search.Document{ItemID: id, LibraryID: 1, Kind: "movie", Title: "Updated Sweep Film"}
		store.rows[id] = SweepRow{ItemID: id, UpdatedAt: t0.Add(time.Duration(id) * time.Second)}
	}
	store.mu.Unlock()

	if err := sy.SweepUpdated(ctx); err != nil {
		t.Fatalf("multi-page SweepUpdated: %v", err)
	}
	if eng.deferredCommitTrue != 3 {
		t.Fatalf("intermediate SetWatermarkDeferred(commit=true) calls = %d, want 3", eng.deferredCommitTrue)
	}
	if eng.fullCommitTrue != 1 {
		t.Fatalf("final SetWatermark(commit=true) calls = %d, want 1 (single compaction at sweep end)", eng.fullCommitTrue)
	}

	// Delete item 2 via EnqueueDelta -> must record delete in deltaIndexed.
	t2 := t1.Add(time.Minute)
	store.mu.Lock()
	store.now = t2
	delete(store.docs, 2)
	store.rows[2] = SweepRow{ItemID: 2, UpdatedAt: t2, Deleted: true}
	// Also add an already-absent soft-deleted item 999 outside deltaIndexed.
	store.rows[999] = SweepRow{ItemID: 999, UpdatedAt: t2, Deleted: true}
	store.mu.Unlock()

	sy.EnqueueDelta(Delta{LibraryID: 1, DeletedItemIDs: []int64{2}})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("delta delete Sync: %v", err)
	}
	if sy.DeltaIndexedCount() != 1 {
		t.Fatalf("expected deleted item 2 recorded in deltaIndexed, got count=%d", sy.DeltaIndexedCount())
	}

	// Next SweepUpdated sees deleted item 2 (in deltaIndexed) and absent deleted item 999
	// -> MUST execute ZERO full commits!
	eng.mu.Lock()
	commitsBefore := eng.fullCommitTrue
	deferredBefore := eng.deferredCommitTrue
	eng.mu.Unlock()
	seqBefore := sy.LastSeq()

	t3 := t2.Add(5 * time.Minute)
	store.mu.Lock()
	store.now = t3
	store.mu.Unlock()

	if err := sy.SweepUpdated(ctx); err != nil {
		t.Fatalf("idle delete SweepUpdated: %v", err)
	}
	if eng.fullCommitTrue != commitsBefore || eng.deferredCommitTrue != deferredBefore || sy.LastSeq() != seqBefore {
		t.Fatalf("idle sweep on already-deleted items unexpectedly committed: full=%d->%d deferred=%d->%d seq=%d->%d",
			commitsBefore, eng.fullCommitTrue, deferredBefore, eng.deferredCommitTrue, seqBefore, sy.LastSeq())
	}
}

func TestSyncerIdleDoesNotSpinFlushTickerAndRetriesOnError(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	store := &timestampedTestStore{
		now: t0,
		docs: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
		},
		rows: map[int64]SweepRow{
			1: {ItemID: 1, UpdatedAt: t0},
		},
	}

	raw := search.NewClient(search.Config{})
	if err := raw.Start(ctx); err != nil {
		t.Fatalf("raw.Start: %v", err)
	}
	defer func() { _ = raw.Close(ctx) }()

	var statsCalls atomic.Int32
	eng := &statsCountingEngine{Client: raw, statsCalls: &statsCalls}

	sy := NewSyncer(store, eng, Config{
		FlushInterval: 15 * time.Millisecond,
		SweepInterval: time.Hour,
		BatchSize:     16,
	})
	sy.Start(ctx)
	defer sy.Close()

	deadline := time.Now().Add(2 * time.Second)
	for !sy.Status().SearchReady && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !sy.Status().SearchReady {
		t.Fatal("syncer did not become ready")
	}

	// While idle for 120ms (> 8x FlushInterval), no periodic flush polling may occur.
	statsBefore := statsCalls.Load()
	seqBefore := sy.LastSeq()
	time.Sleep(120 * time.Millisecond)
	if statsCalls.Load() != statsBefore || sy.LastSeq() != seqBefore {
		t.Fatalf("idle syncer unexpectedly polled: stats=%d->%d seq=%d->%d",
			statsBefore, statsCalls.Load(), seqBefore, sy.LastSeq())
	}

	// Inject a transient fetch error on a delta -> one-shot retry timer must arm and recover.
	store.mu.Lock()
	store.docs[2] = search.Document{ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Recovered"}
	store.rows[2] = SweepRow{ItemID: 2, UpdatedAt: t0.Add(time.Second)}
	store.fetchErr = errors.New("transient pg error")
	store.mu.Unlock()

	sy.EnqueueDelta(Delta{LibraryID: 1, ItemIDs: []int64{2}})
	deadline = time.Now().Add(2 * time.Second)
	for !sy.Status().SearchDegraded && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !sy.Status().SearchDegraded {
		t.Fatal("expected syncer to enter degraded state on transient error")
	}

	store.mu.Lock()
	store.fetchErr = nil
	store.mu.Unlock()

	deadline = time.Now().Add(2 * time.Second)
	for sy.Status().SearchDegraded && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if sy.Status().SearchDegraded {
		t.Fatal("expected one-shot retry timer to recover syncer after error cleared")
	}
	ids, err := raw.Search(ctx, search.SearchQuery{Q: "Recovered", Access: search.AccessFilter{AllLibraries: true}, Limit: 10})
	if err != nil || !slices.Equal(ids, []int64{2}) {
		t.Fatalf("Search('Recovered') = (%v, %v), want [2]", ids, err)
	}
}

type statsCountingEngine struct {
	*search.Client
	statsCalls *atomic.Int32
}

func (e *statsCountingEngine) Stats(ctx context.Context) (search.Stats, error) {
	e.statsCalls.Add(1)
	return e.Client.Stats(ctx)
}
