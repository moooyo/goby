package catalog

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// memRepo is a thread-safe in-memory Repository used for unit and scale testing.
type memRepo struct {
	mu            sync.RWMutex
	libraries     map[int64]LibraryView
	itemsByLib    map[int64][]ItemSummary
	details       map[int64]*ItemDetail
	userStates    map[int64]map[int64]UserItemSummary
	loadUserDelay time.Duration

	loadShardCalls atomic.Int64
	loadItemsCalls atomic.Int64
	loadUserCalls  atomic.Int64
	fallbackCalls  atomic.Int64
	longTailCalls  atomic.Int64
}

func newMemRepo() *memRepo {
	return &memRepo{
		libraries:  make(map[int64]LibraryView),
		itemsByLib: make(map[int64][]ItemSummary),
		details:    make(map[int64]*ItemDetail),
		userStates: make(map[int64]map[int64]UserItemSummary),
	}
}

func (r *memRepo) setLibrary(lib LibraryView, items []ItemSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lib.ItemCount == 0 {
		lib.ItemCount = len(items)
	}
	r.libraries[lib.ID] = lib
	cp := make([]ItemSummary, len(items))
	copy(cp, items)
	r.itemsByLib[lib.ID] = cp
}

func (r *memRepo) setDetail(d *ItemDetail) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.details[d.ID] = d
}

func (r *memRepo) setUserState(userID int64, states map[int64]UserItemSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make(map[int64]UserItemSummary, len(states))
	for k, v := range states {
		cp[k] = v
	}
	r.userStates[userID] = cp
}

func (r *memRepo) ListLibraries(_ context.Context) ([]LibraryView, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]LibraryView, 0, len(r.libraries))
	for _, l := range r.libraries {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *memRepo) LoadLibraryShard(_ context.Context, libraryID int64) (LibraryShardData, error) {
	r.loadShardCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	lib, ok := r.libraries[libraryID]
	if !ok {
		return LibraryShardData{}, ErrNotFound
	}
	items := r.itemsByLib[libraryID]
	cp := make([]ItemSummary, len(items))
	copy(cp, items)
	return LibraryShardData{Library: lib, Items: cp}, nil
}

func (r *memRepo) LoadItemSummaries(_ context.Context, libraryID int64, itemIDs []int64) ([]ItemSummary, error) {
	r.loadItemsCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.libraries[libraryID]; !ok {
		return nil, ErrNotFound
	}
	want := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		want[id] = struct{}{}
	}
	var out []ItemSummary
	for _, it := range r.itemsByLib[libraryID] {
		if _, ok := want[it.ID]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

func (r *memRepo) LoadUserState(_ context.Context, userID int64) (map[int64]UserItemSummary, error) {
	r.loadUserCalls.Add(1)
	if r.loadUserDelay > 0 {
		time.Sleep(r.loadUserDelay)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	src := r.userStates[userID]
	cp := make(map[int64]UserItemSummary, len(src))
	for k, v := range src {
		cp[k] = v
	}
	return cp, nil
}

func (r *memRepo) GetItemDetail(_ context.Context, itemID int64) (*ItemDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.details[itemID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *d
	cp.Tags = append([]string(nil), d.Tags...)
	cp.ItemSummary.Tags = append([]string(nil), d.ItemSummary.Tags...)
	return &cp, nil
}

func (r *memRepo) QueryLongTail(_ context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	r.longTailCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	var matched []ItemSummary
	for libID, items := range r.itemsByLib {
		if !access.AllowsLibrary(libID) {
			continue
		}
		for _, it := range items {
			if !access.AllowsItem(&it) {
				continue
			}
			if filter.YearMin != nil && it.ReleaseYear < *filter.YearMin {
				continue
			}
			if filter.YearMax != nil && it.ReleaseYear > *filter.YearMax {
				continue
			}
			matched = append(matched, it)
		}
	}
	total := len(matched)
	if filter.Offset >= total || filter.Limit == 0 {
		return nil, total, nil
	}
	end := min(filter.Offset+filter.Limit, total)
	return matched[filter.Offset:end], total, nil
}

func (r *memRepo) QueryLibraryFallback(
	_ context.Context,
	access UserAccess,
	libraryID int64,
	kind ItemKind,
	sortBy SortField,
	desc bool,
	offset, limit int,
) ([]ItemSummary, int, error) {
	r.fallbackCalls.Add(1)
	if !access.AllowsLibrary(libraryID) {
		return nil, 0, ErrForbidden
	}
	r.mu.RLock()
	items := append([]ItemSummary(nil), r.itemsByLib[libraryID]...)
	userSt := r.userStates[access.UserID]
	r.mu.RUnlock()

	filtered := make([]ItemSummary, 0, len(items))
	for _, it := range items {
		if kind != "" && it.Kind != kind {
			continue
		}
		if !access.AllowsItem(&it) {
			continue
		}
		if userSt != nil {
			it.UserState = userSt[it.ID]
		}
		filtered = append(filtered, it)
	}

	sort.Slice(filtered, func(i, j int) bool {
		a, b := filtered[i], filtered[j]
		switch sortBy {
		case SortByAddedAt:
			if a.AddedAtUnix != b.AddedAtUnix {
				if desc {
					return a.AddedAtUnix > b.AddedAtUnix
				}
				return a.AddedAtUnix < b.AddedAtUnix
			}
		case SortByCommunityRating:
			if a.CommunityRating != b.CommunityRating {
				if desc {
					return a.CommunityRating > b.CommunityRating
				}
				return a.CommunityRating < b.CommunityRating
			}
		default:
			la, lb := strings.ToLower(a.SortTitle), strings.ToLower(b.SortTitle)
			if la != lb {
				if desc {
					return la > lb
				}
				return la < lb
			}
		}
		return a.ID < b.ID
	})

	total := len(filtered)
	if offset >= total || limit == 0 {
		return nil, total, nil
	}
	end := min(offset+limit, total)
	return filtered[offset:end], total, nil
}

func allAccess(userID int64) UserAccess {
	return UserAccess{UserID: userID, AllLibraries: true}
}

func TestShardedAtomicSwap(t *testing.T) {
	repo := newMemRepo()
	lib1ItemsV1 := []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Alpha", SortTitle: "Alpha", AddedAtUnix: 1000},
		{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Beta", SortTitle: "Beta", AddedAtUnix: 2000},
	}
	lib2Items := []ItemSummary{
		{ID: 201, LibraryID: 2, Kind: KindMovie, Title: "Gamma", SortTitle: "Gamma", AddedAtUnix: 3000},
		{ID: 202, LibraryID: 2, Kind: KindMovie, Title: "Delta", SortTitle: "Delta", AddedAtUnix: 4000},
	}
	repo.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, lib1ItemsV1)
	repo.setLibrary(LibraryView{ID: 2, Name: "Docs", Kind: LibraryKindMovie}, lib2Items)

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	genLib1Before := svc.Index().ShardGeneration(1)
	genLib2Before := svc.Index().ShardGeneration(2)
	if genLib1Before == 0 || genLib2Before == 0 {
		t.Fatalf("expected non-zero shard generations, got lib1=%d lib2=%d", genLib1Before, genLib2Before)
	}

	// Concurrently read both libraries while atomically swapping only Library 1.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	errCh := make(chan error, 8)

	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			acc := allAccess(int64(worker + 1))
			for {
				select {
				case <-stop:
					return
				default:
				}
				items1, total1, err := svc.BrowseLibrary(ctx, acc, 1, KindMovie, SortBySortTitle, false, 0, 100)
				if err != nil {
					errCh <- fmt.Errorf("browse lib1: %w", err)
					return
				}
				// Every atomic snapshot of lib1 has either 2 items (v1) or 3 items (swapped versions).
				if total1 != len(items1) || (total1 != 2 && total1 != 3) {
					errCh <- fmt.Errorf("inconsistent lib1 snapshot: total=%d len=%d", total1, len(items1))
					return
				}
				items2, total2, err := svc.BrowseLibrary(ctx, acc, 2, KindMovie, SortBySortTitle, false, 0, 100)
				if err != nil {
					errCh <- fmt.Errorf("browse lib2: %w", err)
					return
				}
				if total2 != 2 || len(items2) != 2 || items2[0].ID != 202 || items2[1].ID != 201 {
					errCh <- fmt.Errorf("lib2 disturbed during lib1 swap: %+v", items2)
					return
				}
			}
		}(g)
	}

	for iter := 1; iter <= 25; iter++ {
		updated := []ItemSummary{
			{ID: 101, LibraryID: 1, Kind: KindMovie, Title: fmt.Sprintf("Alpha v%d", iter), SortTitle: "Alpha", AddedAtUnix: 1000 + int64(iter)},
			{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Beta", SortTitle: "Beta", AddedAtUnix: 2000},
			{ID: 103, LibraryID: 1, Kind: KindMovie, Title: "Zeta", SortTitle: "Zeta", AddedAtUnix: 2500},
		}
		repo.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, updated)
		if err := svc.RefreshLibrary(ctx, 1); err != nil {
			t.Fatalf("RefreshLibrary(1) iter %d: %v", iter, err)
		}
	}

	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if svc.Index().ShardGeneration(1) <= genLib1Before {
		t.Fatalf("expected lib1 generation to advance: before=%d after=%d", genLib1Before, svc.Index().ShardGeneration(1))
	}
	if svc.Index().ShardGeneration(2) != genLib2Before {
		t.Fatalf("expected lib2 generation unchanged: before=%d after=%d", genLib2Before, svc.Index().ShardGeneration(2))
	}
}

func TestMemoryBudgetGracefulFallback(t *testing.T) {
	repo := newMemRepo()
	lib1Items := []ItemSummary{
		{ID: 1, LibraryID: 1, Kind: KindMovie, Title: "Small Movie A", SortTitle: "Small Movie A", AddedAtUnix: 100, PremiereDate: "2020-01-01", CommunityRating: 7.5},
		{ID: 2, LibraryID: 1, Kind: KindMovie, Title: "Small Movie B", SortTitle: "Small Movie B", AddedAtUnix: 200, PremiereDate: "2023-05-10", CommunityRating: 8.9},
		{ID: 3, LibraryID: 1, Kind: KindMovie, Title: "Small Movie C", SortTitle: "Small Movie C", AddedAtUnix: 150, PremiereDate: "", CommunityRating: 0},
	}

	// Build a larger Library 2 that will exceed the tight memory budget.
	lib2Items := make([]ItemSummary, 250)
	for i := range lib2Items {
		lib2Items[i] = ItemSummary{
			ID:              int64(1000 + i),
			LibraryID:       2,
			Kind:            KindMovie,
			Title:           fmt.Sprintf("Oversized Library Feature Film Number %04d", i),
			SortTitle:       fmt.Sprintf("Oversized Library Feature Film Number %04d", i),
			OriginalTitle:   fmt.Sprintf("Original Feature Title %04d", i),
			AddedAtUnix:     int64(10000 + i),
			CommunityRating: 7.0,
		}
	}

	repo.setLibrary(LibraryView{ID: 1, Name: "Compact", Kind: LibraryKindMovie}, lib1Items)
	repo.setLibrary(LibraryView{ID: 2, Name: "Oversized", Kind: LibraryKindMovie}, lib2Items)

	// Measure Library 1 shard size with an unrestricted index, then set budget slightly above it.
	probeIdx := NewIndex(DefaultIndexConfig())
	probeIdx.ReplaceLibrary(LibraryShardData{Library: LibraryView{ID: 1, Name: "Compact", Kind: LibraryKindMovie}, Items: lib1Items})
	lib1Bytes := probeIdx.MemoryUsageBytes()
	if lib1Bytes <= 0 {
		t.Fatalf("expected positive estimated shard bytes, got %d", lib1Bytes)
	}

	tightBudget := lib1Bytes + 1024
	idx := NewIndex(IndexConfig{MaxMemoryBytes: tightBudget, MaxCachedUsers: 128})
	svc := NewService(idx, repo)
	ctx := context.Background()

	if err := svc.RefreshLibrary(ctx, 1); err != nil {
		t.Fatalf("RefreshLibrary(1): %v", err)
	}
	if err := svc.RefreshLibrary(ctx, 2); err != nil {
		t.Fatalf("RefreshLibrary(2): %v", err)
	}

	if idx.IsDegraded(1) {
		t.Fatalf("expected library 1 to remain in-memory (not degraded)")
	}
	if !idx.IsDegraded(2) {
		t.Fatalf("expected library 2 to be marked degraded due to MaxMemoryBytes=%d", tightBudget)
	}
	if idx.MemoryUsageBytes() > tightBudget {
		t.Fatalf("memory usage %d exceeded budget %d", idx.MemoryUsageBytes(), tightBudget)
	}

	acc := allAccess(42)

	// Browse Library 1 -> served from CQRS with zero fallback calls.
	items1, total1, err := svc.BrowseLibrary(ctx, acc, 1, KindMovie, SortByPremiereDate, false, 0, 10)
	if err != nil {
		t.Fatalf("BrowseLibrary(1): %v", err)
	}
	if total1 != 3 || len(items1) != 3 {
		t.Fatalf("expected 3 items from lib1, got total=%d len=%d", total1, len(items1))
	}
	// Ascending PremiereDate with NULLS LAST: 2020-01-01 (ID 1), 2023-05-10 (ID 2), "" (ID 3).
	if items1[0].ID != 1 || items1[1].ID != 2 || items1[2].ID != 3 {
		t.Fatalf("unexpected premiere asc order (NULLS LAST): %d, %d, %d", items1[0].ID, items1[1].ID, items1[2].ID)
	}
	if got := repo.fallbackCalls.Load(); got != 0 {
		t.Fatalf("expected 0 fallback calls for non-degraded lib1, got %d", got)
	}

	// Write-through playstate on an item inside degraded Library 2.
	svc.ApplyPlaystate(42, 1000, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 99999})

	// Browse Library 2 -> seamlessly falls back to Repository with live user state overlaid.
	items2, total2, err := svc.BrowseLibrary(ctx, acc, 2, KindMovie, SortBySortTitle, false, 0, 5)
	if err != nil {
		t.Fatalf("BrowseLibrary(2) fallback: %v", err)
	}
	if total2 != 250 || len(items2) != 5 {
		t.Fatalf("expected total=250 len=5 from fallback, got total=%d len=%d", total2, len(items2))
	}
	if got := repo.fallbackCalls.Load(); got != 1 {
		t.Fatalf("expected 1 fallback call for degraded lib2, got %d", got)
	}
	if items2[0].ID != 1000 || !items2[0].UserState.Watched || items2[0].UserState.LastPlayedUnix != 99999 {
		t.Fatalf("expected live playstate overlay on degraded fallback item, got %+v", items2[0].UserState)
	}
}

func TestActiveUserLRUScalesPast5000Users(t *testing.T) {
	repo := newMemRepo()
	items := []ItemSummary{
		{ID: 10, LibraryID: 1, Kind: KindMovie, Title: "Movie One", SortTitle: "Movie One", AddedAtUnix: 1000},
		{ID: 11, LibraryID: 1, Kind: KindMovie, Title: "Movie Two", SortTitle: "Movie Two", AddedAtUnix: 2000},
	}
	repo.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, items)

	const numUsers = 5500
	for uid := int64(1); uid <= numUsers; uid++ {
		if uid%2 == 0 {
			repo.setUserState(uid, map[int64]UserItemSummary{
				10: {PositionMS: uid * 1000, LastPlayedUnix: uid * 10},
			})
		}
	}

	// Default config has MaxCachedUsers = 16,384 (explicitly proving no 4,096 ceiling).
	idx := NewIndex(DefaultIndexConfig())
	svc := NewService(idx, repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	// Concurrently hydrate and query 5,500 distinct users.
	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for uid := int64(workerID + 1); uid <= numUsers; uid += workers {
				acc := allAccess(uid)
				home, err := svc.Home(ctx, acc, 10)
				if err != nil {
					errCh <- fmt.Errorf("user %d home: %w", uid, err)
					return
				}
				if uid%2 == 0 {
					if len(home.Resume) != 1 || home.Resume[0].ID != 10 || home.Resume[0].UserState.PositionMS != uid*1000 {
						errCh <- fmt.Errorf("user %d resume mismatch: %+v", uid, home.Resume)
						return
					}
				} else if len(home.Resume) != 0 {
					errCh <- fmt.Errorf("user %d expected empty resume, got %+v", uid, home.Resume)
					return
				}
				// Write-through delta for odd users.
				if uid%2 == 1 {
					svc.ApplyPlaystate(uid, 11, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: uid})
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if got := idx.CachedUserCount(); got != numUsers {
		t.Fatalf("expected all %d users resident in LRU (no 4,096 ceiling), got %d", numUsers, got)
	}

	// Verify singleflight deduplication on cold user hydration.
	repo.loadUserDelay = 15 * time.Millisecond
	beforeLoads := repo.loadUserCalls.Load()
	const coldUserID int64 = 99999
	var sfWG sync.WaitGroup
	for i := 0; i < 40; i++ {
		sfWG.Add(1)
		go func() {
			defer sfWG.Done()
			if _, err := svc.Home(ctx, allAccess(coldUserID), 5); err != nil {
				t.Errorf("singleflight Home: %v", err)
			}
		}()
	}
	sfWG.Wait()
	if delta := repo.loadUserCalls.Load() - beforeLoads; delta != 1 {
		t.Fatalf("expected singleflight to coalesce 40 cold loads into 1 Repository call, got %d", delta)
	}

	// Verify bounded eviction when MaxCachedUsers is explicitly small.
	smallIdx := NewIndex(IndexConfig{MaxMemoryBytes: DefaultMaxMemoryBytes, MaxCachedUsers: 8})
	smallSvc := NewService(smallIdx, repo)
	repo.loadUserDelay = 0
	_ = smallSvc.RefreshAll(ctx)
	for uid := int64(1); uid <= 20; uid++ {
		if _, err := smallSvc.Home(ctx, allAccess(uid), 5); err != nil {
			t.Fatalf("small LRU user %d: %v", uid, err)
		}
	}
	if got := smallIdx.CachedUserCount(); got != 8 {
		t.Fatalf("expected bounded LRU size 8, got %d", got)
	}
}

func TestEulerTourUnplayedAndPlayedPercent(t *testing.T) {
	repo := newMemRepo()
	const (
		libID    int64 = 10
		seriesID int64 = 1000
	)

	items := []ItemSummary{
		{ID: seriesID, LibraryID: libID, Kind: KindSeries, Title: "Test Show", SortTitle: "Test Show", AddedAtUnix: 100},
	}
	// 3 Seasons x 4 Episodes = 12 Episodes.
	seasonIDs := []int64{2001, 2002, 2003}
	var epIDs [][]int64
	nextEpID := int64(3001)
	for sIdx, sid := range seasonIDs {
		sNum := int32(sIdx + 1)
		items = append(items, ItemSummary{
			ID:        sid,
			LibraryID: libID,
			Kind:      KindSeason,
			Title:     fmt.Sprintf("Season %d", sNum),
			SortTitle: fmt.Sprintf("Season %02d", sNum),
			SeriesID:  seriesID,
			ParentID:  seriesID,
			GroupNum:  sNum,
			ItemNum:   sNum,
		})
		var seasonEps []int64
		for e := int32(1); e <= 4; e++ {
			id := nextEpID
			nextEpID++
			rating := int16(12)
			if sNum == 3 && e == 4 {
				rating = 18 // Mature finale to test policy-filtered Euler-Tour counts.
			}
			items = append(items, ItemSummary{
				ID:             id,
				LibraryID:      libID,
				Kind:           KindEpisode,
				Title:          fmt.Sprintf("S%02dE%02d", sNum, e),
				SortTitle:      fmt.Sprintf("S%02dE%02d", sNum, e),
				SeriesID:       seriesID,
				ParentID:       sid,
				GroupNum:       sNum,
				ItemNum:        e,
				ParentalRating: rating,
				AddedAtUnix:    int64(200 + id),
			})
			seasonEps = append(seasonEps, id)
		}
		epIDs = append(epIDs, seasonEps)
	}

	repo.setLibrary(LibraryView{ID: libID, Name: "TV", Kind: LibraryKindTV}, items)

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	const userID int64 = 7
	acc := allAccess(userID)

	// Initially: 12 unplayed, 0% played.
	ser, err := svc.GetItemSummary(ctx, acc, seriesID)
	if err != nil {
		t.Fatalf("GetItemSummary(series): %v", err)
	}
	if ser.UserState.UnplayedCount != 12 || ser.UserState.PlayedPercent != 0 || ser.UserState.Watched {
		t.Fatalf("initial series state mismatch: %+v", ser.UserState)
	}

	// Mark 2 episodes in Season 1 and all 4 episodes in Season 2 watched, plus 1 in-progress in Season 3.
	svc.ApplyPlaystate(userID, epIDs[0][0], UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 1000})
	svc.ApplyPlaystate(userID, epIDs[0][1], UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 2000})
	for i, epID := range epIDs[1] {
		svc.ApplyPlaystate(userID, epID, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: int64(3000 + i*100)})
	}
	svc.ApplyPlaystate(userID, epIDs[2][0], UserItemSummary{Watched: false, PositionMS: 120_000, LastPlayedUnix: 4000})

	// Check Series Euler-Tour progress: 6/12 watched = 50%.
	ser, err = svc.GetItemSummary(ctx, acc, seriesID)
	if err != nil {
		t.Fatalf("GetItemSummary(series) after deltas: %v", err)
	}
	if ser.UserState.UnplayedCount != 6 || math.Abs(float64(ser.UserState.PlayedPercent-50.0)) > 0.01 || ser.UserState.Watched {
		t.Fatalf("expected series unplayed=6 playedPct=50 watched=false, got %+v", ser.UserState)
	}

	// Check Season drill-down Euler-Tour progress.
	seasons, err := svc.SeriesDrillDown(ctx, acc, seriesID, 0)
	if err != nil {
		t.Fatalf("SeriesDrillDown(seasons): %v", err)
	}
	if len(seasons) != 3 {
		t.Fatalf("expected 3 seasons, got %d", len(seasons))
	}
	if seasons[0].UserState.UnplayedCount != 2 || math.Abs(float64(seasons[0].UserState.PlayedPercent-50.0)) > 0.01 || seasons[0].UserState.Watched {
		t.Fatalf("season 1 mismatch: %+v", seasons[0].UserState)
	}
	if seasons[1].UserState.UnplayedCount != 0 || math.Abs(float64(seasons[1].UserState.PlayedPercent-100.0)) > 0.01 || !seasons[1].UserState.Watched {
		t.Fatalf("season 2 mismatch: %+v", seasons[1].UserState)
	}
	if seasons[2].UserState.UnplayedCount != 4 || seasons[2].UserState.PlayedPercent != 0 || seasons[2].UserState.Watched {
		t.Fatalf("season 3 mismatch: %+v", seasons[2].UserState)
	}

	// Check Episode drill-down for Season 1.
	s1Eps, err := svc.SeriesDrillDown(ctx, acc, seriesID, seasonIDs[0])
	if err != nil {
		t.Fatalf("SeriesDrillDown(season1): %v", err)
	}
	if len(s1Eps) != 4 || !s1Eps[0].UserState.Watched || !s1Eps[1].UserState.Watched || s1Eps[2].UserState.Watched {
		t.Fatalf("season 1 episodes mismatch: %+v", s1Eps)
	}

	// Policy-filtered Euler-Tour check (child user MaxParentalRating = 13 excludes S03E04):
	// Accessible total = 11, watched = 6 -> unplayed = 5.
	maxRating := int16(13)
	childAcc := UserAccess{UserID: userID, AllLibraries: true, MaxParentalRating: &maxRating}
	childSer, err := svc.GetItemSummary(ctx, childAcc, seriesID)
	if err != nil {
		t.Fatalf("GetItemSummary(child): %v", err)
	}
	if childSer.UserState.UnplayedCount != 5 {
		t.Fatalf("expected child accessible unplayed=5, got %+v", childSer.UserState)
	}

	// Mark remaining 6 episodes watched -> Series becomes 100% watched.
	svc.ApplyPlaystate(userID, epIDs[0][2], UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 5000})
	svc.ApplyPlaystate(userID, epIDs[0][3], UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 5100})
	for i, epID := range epIDs[2] {
		svc.ApplyPlaystate(userID, epID, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: int64(5200 + i*100)})
	}
	ser, _ = svc.GetItemSummary(ctx, acc, seriesID)
	if ser.UserState.UnplayedCount != 0 || math.Abs(float64(ser.UserState.PlayedPercent-100.0)) > 0.01 || !ser.UserState.Watched {
		t.Fatalf("expected 100%% watched series, got %+v", ser.UserState)
	}

	// Unmark one episode -> immediately flips back to UnplayedCount=1, Watched=false.
	svc.ApplyPlaystate(userID, epIDs[2][3], UserItemSummary{Watched: false})
	ser, _ = svc.GetItemSummary(ctx, acc, seriesID)
	if ser.UserState.UnplayedCount != 1 || ser.UserState.Watched {
		t.Fatalf("expected unplayed=1 after unmark, got %+v", ser.UserState)
	}

	// Test write-through delta BEFORE initial hydration (cold user 88):
	// Historical DB has epIDs[0][0] watched; delta before first read marks epIDs[0][1] watched.
	const coldUser int64 = 88
	repo.setUserState(coldUser, map[int64]UserItemSummary{
		epIDs[0][0]: {Watched: true, PlayCount: 1, LastPlayedUnix: 100},
	})
	svc.ApplyPlaystate(coldUser, epIDs[0][1], UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 200})
	coldSer, err := svc.GetItemSummary(ctx, allAccess(coldUser), seriesID)
	if err != nil {
		t.Fatalf("GetItemSummary(coldUser): %v", err)
	}
	if coldSer.UserState.UnplayedCount != 10 {
		t.Fatalf("expected merged DB + pending delta to yield unplayed=10, got %+v", coldSer.UserState)
	}
}

func TestHomeResumeAndNextUpLastPlayedUnixForContinueWatching(t *testing.T) {
	repo := newMemRepo()
	items := []ItemSummary{
		// Movie A (in-progress)
		{ID: 100, LibraryID: 1, Kind: KindMovie, Title: "Movie A", SortTitle: "Movie A", AddedAtUnix: 1000},
		// Movie B (newest added, unplayed)
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Movie B", SortTitle: "Movie B", AddedAtUnix: 9000},

		// Series 1: S01E01 watched (t=4000), S01E02 unwatched -> NextUp with LastPlayedUnix=4000
		{ID: 200, LibraryID: 1, Kind: KindSeries, Title: "Series One", SortTitle: "Series One", AddedAtUnix: 1100},
		{ID: 201, LibraryID: 1, Kind: KindSeason, Title: "Season 1", SortTitle: "Season 01", SeriesID: 200, ParentID: 200, GroupNum: 1, ItemNum: 1},
		{ID: 202, LibraryID: 1, Kind: KindEpisode, Title: "S1 E1", SortTitle: "S1 E1", SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 1, AddedAtUnix: 1101},
		{ID: 203, LibraryID: 1, Kind: KindEpisode, Title: "S1 E2", SortTitle: "S1 E2", SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 2, AddedAtUnix: 1102},

		// Series 2: S01E01 watched (t=2000), S01E02 in-progress (t=5000) -> Resume (5000), NOT duplicated in NextUp
		{ID: 300, LibraryID: 1, Kind: KindSeries, Title: "Series Two", SortTitle: "Series Two", AddedAtUnix: 1200},
		{ID: 301, LibraryID: 1, Kind: KindSeason, Title: "Season 1", SortTitle: "Season 01", SeriesID: 300, ParentID: 300, GroupNum: 1, ItemNum: 1},
		{ID: 302, LibraryID: 1, Kind: KindEpisode, Title: "S2 E1", SortTitle: "S2 E1", SeriesID: 300, ParentID: 301, GroupNum: 1, ItemNum: 1, AddedAtUnix: 1201},
		{ID: 303, LibraryID: 1, Kind: KindEpisode, Title: "S2 E2", SortTitle: "S2 E2", SeriesID: 300, ParentID: 301, GroupNum: 1, ItemNum: 2, AddedAtUnix: 1202},

		// Series 3: Finale already watched -> should NOT appear in NextUp
		{ID: 400, LibraryID: 1, Kind: KindSeries, Title: "Series Three", SortTitle: "Series Three", AddedAtUnix: 1300},
		{ID: 401, LibraryID: 1, Kind: KindSeason, Title: "Season 1", SortTitle: "Season 01", SeriesID: 400, ParentID: 400, GroupNum: 1, ItemNum: 1},
		{ID: 402, LibraryID: 1, Kind: KindEpisode, Title: "S3 E1", SortTitle: "S3 E1", SeriesID: 400, ParentID: 401, GroupNum: 1, ItemNum: 1, AddedAtUnix: 1301},
		{ID: 403, LibraryID: 1, Kind: KindEpisode, Title: "S3 E2", SortTitle: "S3 E2", SeriesID: 400, ParentID: 401, GroupNum: 1, ItemNum: 2, AddedAtUnix: 1302},
	}

	repo.setLibrary(LibraryView{ID: 1, Name: "Mixed", Kind: LibraryKindMixed}, items)
	repo.setUserState(1, map[int64]UserItemSummary{
		100: {Watched: false, PositionMS: 600_000, LastPlayedUnix: 3000},
		202: {Watched: true, PlayCount: 1, LastPlayedUnix: 4000},
		302: {Watched: true, PlayCount: 1, LastPlayedUnix: 2000},
		303: {Watched: false, PositionMS: 300_000, LastPlayedUnix: 5000},
		402: {Watched: true, PlayCount: 1, LastPlayedUnix: 1000},
		403: {Watched: true, PlayCount: 1, LastPlayedUnix: 1500},
	})

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	home, err := svc.Home(ctx, allAccess(1), 10)
	if err != nil {
		t.Fatalf("Home: %v", err)
	}

	if len(home.Views) != 1 || home.Views[0].ID != 1 {
		t.Fatalf("unexpected views: %+v", home.Views)
	}

	// Verify Resume order and LastPlayedUnix.
	if len(home.Resume) != 2 {
		t.Fatalf("expected 2 resume items, got %d: %+v", len(home.Resume), home.Resume)
	}
	if home.Resume[0].ID != 303 || home.Resume[0].UserState.LastPlayedUnix != 5000 {
		t.Fatalf("expected Resume[0]=303(t=5000), got %+v", home.Resume[0])
	}
	if home.Resume[1].ID != 100 || home.Resume[1].UserState.LastPlayedUnix != 3000 {
		t.Fatalf("expected Resume[1]=100(t=3000), got %+v", home.Resume[1])
	}

	// Verify NextUp contains ONLY Series 1 S01E02 (ID 203) with LastPlayedUnix=4000.
	if len(home.NextUp) != 1 {
		t.Fatalf("expected 1 nextUp item, got %d: %+v", len(home.NextUp), home.NextUp)
	}
	if home.NextUp[0].ID != 203 || home.NextUp[0].UserState.LastPlayedUnix != 4000 {
		t.Fatalf("expected NextUp[0]=203(t=4000), got %+v", home.NextUp[0])
	}

	// Demonstrate O(k) merge of Resume + NextUp into Plex Continue Watching by LastPlayedUnix DESC.
	merged := make([]ItemSummary, 0, len(home.Resume)+len(home.NextUp))
	i, j := 0, 0
	for i < len(home.Resume) && j < len(home.NextUp) {
		if home.Resume[i].UserState.LastPlayedUnix >= home.NextUp[j].UserState.LastPlayedUnix {
			merged = append(merged, home.Resume[i])
			i++
		} else {
			merged = append(merged, home.NextUp[j])
			j++
		}
	}
	merged = append(merged, home.Resume[i:]...)
	merged = append(merged, home.NextUp[j:]...)

	wantMergedIDs := []int64{303, 203, 100}
	if len(merged) != len(wantMergedIDs) {
		t.Fatalf("merged length mismatch: %+v", merged)
	}
	for idx, wantID := range wantMergedIDs {
		if merged[idx].ID != wantID {
			t.Fatalf("merged[%d]: want ID %d, got %d (t=%d)", idx, wantID, merged[idx].ID, merged[idx].UserState.LastPlayedUnix)
		}
	}

	// Verify Latest starts with newest AddedAtUnix (Movie B = 9000).
	if len(home.Latest) == 0 || home.Latest[0].ID != 101 {
		t.Fatalf("expected Latest[0]=101, got %+v", home.Latest)
	}
}

func TestSearchENCJKAndAccessIsolation(t *testing.T) {
	repo := newMemRepo()
	lib1Items := []ItemSummary{
		{ID: 1, LibraryID: 1, Kind: KindMovie, Title: "Inception", SortTitle: "Inception", ParentalRating: 13, AddedAtUnix: 1000},
		{ID: 2, LibraryID: 1, Kind: KindMovie, Title: "Blade Runner 2049", SortTitle: "Blade Runner 2049", ParentalRating: 18, AddedAtUnix: 2000},
		{ID: 3, LibraryID: 1, Kind: KindMovie, Title: "千与千寻", SortTitle: "千与千寻", OriginalTitle: "Spirited Away", ParentalRating: 0, AddedAtUnix: 3000},
		{ID: 4, LibraryID: 1, Kind: KindSeries, Title: "进击的巨人", SortTitle: "进击的巨人", OriginalTitle: "Attack on Titan", ParentalRating: 16, Tags: []string{"gore"}, AddedAtUnix: 4000},
		{ID: 5, LibraryID: 1, Kind: KindMovie, Title: "攻殻機動隊", SortTitle: "攻殻機動隊", OriginalTitle: "Ghost in the Shell", ParentalRating: 16, Tags: []string{"cyberpunk"}, AddedAtUnix: 5000},
	}
	lib2Items := []ItemSummary{
		{ID: 6, LibraryID: 2, Kind: KindMovie, Title: "Inception Behind The Scenes", SortTitle: "Inception Behind The Scenes", ParentalRating: 0, AddedAtUnix: 6000},
	}

	repo.setLibrary(LibraryView{ID: 1, Name: "Main", Kind: LibraryKindMixed}, lib1Items)
	repo.setLibrary(LibraryView{ID: 2, Name: "Private", Kind: LibraryKindMovie}, lib2Items)
	repo.setDetail(&ItemDetail{
		ItemSummary: lib1Items[1], // Blade Runner 2049 (rating 18)
		Overview:    "Neo-noir sci-fi sequel",
		Genres:      []string{"Sci-Fi"},
		Tags:        []string{"noir"},
	})
	repo.setDetail(&ItemDetail{
		ItemSummary: lib1Items[3], // Attack on Titan (tag "gore")
		Overview:    "Humanity inside the walls",
		Tags:        []string{"gore"},
	})
	repo.setDetail(&ItemDetail{
		ItemSummary: lib2Items[0], // Private library item
		Overview:    "Restricted bonus feature",
	})

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	admin := allAccess(1)

	// EN prefix, EN substring, CJK bigram, CJK trigram, CJK single-rune, OriginalTitle search.
	cases := []struct {
		query   string
		kinds   []ItemKind
		wantIDs []int64
	}{
		{query: "in", wantIDs: []int64{1, 6, 5}}, // Inception, Inception BTS, Ghost in the Shell ("in" word)
		{query: "incep", wantIDs: []int64{1, 6}},
		{query: "cept", wantIDs: []int64{1, 6}},
		{query: "runner", wantIDs: []int64{2}},
		{query: "千寻", wantIDs: []int64{3}},
		{query: "千与千", wantIDs: []int64{3}},
		{query: "巨人", wantIDs: []int64{4}},
		{query: "攻", wantIDs: []int64{5}},
		{query: "Spirited Away", wantIDs: []int64{3}},
		{query: "titan", kinds: []ItemKind{KindSeries}, wantIDs: []int64{4}},
		{query: "titan", kinds: []ItemKind{KindMovie}, wantIDs: nil},
	}

	for _, tc := range cases {
		hits, err := svc.Search(ctx, admin, tc.query, tc.kinds, 20)
		if err != nil {
			t.Fatalf("Search(%q): %v", tc.query, err)
		}
		gotIDs := make([]int64, len(hits))
		for i, h := range hits {
			gotIDs[i] = h.ID
		}
		if len(gotIDs) != len(tc.wantIDs) {
			t.Fatalf("Search(%q, kinds=%v): want IDs %v, got %v", tc.query, tc.kinds, tc.wantIDs, gotIDs)
		}
		for i := range tc.wantIDs {
			if gotIDs[i] != tc.wantIDs[i] {
				t.Fatalf("Search(%q): want IDs %v, got %v", tc.query, tc.wantIDs, gotIDs)
			}
		}
	}

	// Restricted user: only Library 1, MaxParentalRating = 16, BlockedTags = ["gore"].
	maxRating := int16(16)
	restricted := UserAccess{
		UserID:            2,
		AllowedLibraries:  map[int64]struct{}{1: {}},
		AllLibraries:      false,
		MaxParentalRating: &maxRating,
		BlockedTags:       []string{"GORE"}, // case-insensitive check
	}

	// Library grant isolation: lib2 item 6 must NOT appear in search or home, and direct access returns ErrForbidden.
	hits, err := svc.Search(ctx, restricted, "incep", nil, 10)
	if err != nil {
		t.Fatalf("restricted Search(incep): %v", err)
	}
	if len(hits) != 1 || hits[0].ID != 1 {
		t.Fatalf("expected only lib1 Inception (ID 1) for restricted user, got %+v", hits)
	}
	if _, _, err := svc.BrowseLibrary(ctx, restricted, 2, "", SortBySortTitle, false, 0, 10); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden browsing unauthorized lib2, got %v", err)
	}
	if _, err := svc.GetDetail(ctx, restricted, 6); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on GetDetail for unauthorized lib2 item, got %v", err)
	}

	// Parental rating isolation: Blade Runner 2049 (rating 18 > 16) hidden in Search, BrowseLibrary, and GetDetail.
	hits, _ = svc.Search(ctx, restricted, "runner", nil, 10)
	if len(hits) != 0 {
		t.Fatalf("expected Blade Runner 2049 hidden by parental rating, got %+v", hits)
	}
	if _, err := svc.GetDetail(ctx, restricted, 2); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on GetDetail for over-rated item, got %v", err)
	}

	// Blocked tags isolation: Attack on Titan (tag "gore") hidden in Search, BrowseLibrary, and GetDetail.
	hits, _ = svc.Search(ctx, restricted, "巨人", nil, 10)
	if len(hits) != 0 {
		t.Fatalf("expected Attack on Titan hidden by blocked tag, got %+v", hits)
	}
	if _, err := svc.GetDetail(ctx, restricted, 4); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on GetDetail for blocked-tag item, got %v", err)
	}

	// BrowseLibrary for restricted user should return only IDs 1, 3, 5 (excluding rating 18 item 2 and gore item 4).
	browsed, total, err := svc.BrowseLibrary(ctx, restricted, 1, "", SortBySortTitle, false, 0, 20)
	if err != nil {
		t.Fatalf("restricted BrowseLibrary(1): %v", err)
	}
	if total != 3 || len(browsed) != 3 {
		t.Fatalf("expected 3 accessible items in lib1 for restricted user, got total=%d len=%d", total, len(browsed))
	}

	// Admin can still access GetDetail for all items and gets live playstate overlay.
	svc.ApplyPlaystate(1, 2, UserItemSummary{Favorite: true, PositionMS: 45_000, LastPlayedUnix: 7777})
	det, err := svc.GetDetail(ctx, admin, 2)
	if err != nil {
		t.Fatalf("admin GetDetail(2): %v", err)
	}
	if !det.UserState.Favorite || det.UserState.PositionMS != 45_000 {
		t.Fatalf("expected live user state overlaid on GetDetail, got %+v", det.UserState)
	}
}

func TestApplyProgressDeltaPreservesWatchedAndFavorite(t *testing.T) {
	repo := newMemRepo()
	repo.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, []ItemSummary{
		{ID: 100, LibraryID: 1, Kind: KindMovie, Title: "Movie 100", SortTitle: "Movie 100", AddedAtUnix: 1000},
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Movie 101", SortTitle: "Movie 101", AddedAtUnix: 2000},
		{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Movie 102", SortTitle: "Movie 102", AddedAtUnix: 3000},
	})

	// User 1 will be hydrated before ApplyProgressDelta.
	repo.setUserState(1, map[int64]UserItemSummary{
		100: {Watched: true, Favorite: true, PlayCount: 2, PositionMS: 0, LastPlayedUnix: 1000},
		101: {Watched: false, Favorite: true, PlayCount: 0, PositionMS: 10_000, LastPlayedUnix: 1000},
	})
	// User 2 will receive pending deltas BEFORE hydration.
	repo.setUserState(2, map[int64]UserItemSummary{
		100: {Watched: true, Favorite: true, PlayCount: 3, PositionMS: 0, LastPlayedUnix: 1000},
		101: {Watched: false, Favorite: true, PlayCount: 0, PositionMS: 5_000, LastPlayedUnix: 500},
	})

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	// --- Case 1: Hydrated user ---
	if _, err := svc.Home(ctx, allAccess(1), 10); err != nil {
		t.Fatalf("initial Home(user 1): %v", err)
	}

	svc.ApplyProgressDelta(1, 100, 50_000, 2000)
	svc.ApplyProgressDelta(1, 101, 60_000, 3000)
	// Stale progress delta must be ignored.
	svc.ApplyProgressDelta(1, 101, 5_000, 1500)
	// New item with no prior state.
	svc.ApplyProgressDelta(1, 102, 25_000, 4000)

	it100, err := svc.GetItemSummary(ctx, allAccess(1), 100)
	if err != nil {
		t.Fatalf("GetItemSummary(1, 100): %v", err)
	}
	if !it100.UserState.Watched || !it100.UserState.Favorite || it100.UserState.PlayCount != 2 ||
		it100.UserState.PositionMS != 50_000 || it100.UserState.LastPlayedUnix != 2000 {
		t.Fatalf("hydrated ApplyProgressDelta clobbered item 100 state: %+v", it100.UserState)
	}

	it101, err := svc.GetItemSummary(ctx, allAccess(1), 101)
	if err != nil {
		t.Fatalf("GetItemSummary(1, 101): %v", err)
	}
	if it101.UserState.Watched || !it101.UserState.Favorite ||
		it101.UserState.PositionMS != 60_000 || it101.UserState.LastPlayedUnix != 3000 {
		t.Fatalf("hydrated ApplyProgressDelta unexpected item 101 state: %+v", it101.UserState)
	}

	home1, err := svc.Home(ctx, allAccess(1), 10)
	if err != nil {
		t.Fatalf("Home(user 1): %v", err)
	}
	// Resume must contain 102 (t=4000) then 101 (t=3000), and NOT watched item 100.
	if len(home1.Resume) != 2 || home1.Resume[0].ID != 102 || home1.Resume[1].ID != 101 {
		t.Fatalf("unexpected user 1 Resume: %+v", home1.Resume)
	}
	if !home1.Resume[1].UserState.Favorite || home1.Resume[1].UserState.PositionMS != 60_000 {
		t.Fatalf("Resume item 101 lost favorite or position: %+v", home1.Resume[1].UserState)
	}

	// --- Case 2: Pre-hydration pending states ---
	// 2a. Progress delta before hydration on already-watched+favorite DB item.
	svc.ApplyProgressDelta(2, 100, 40_000, 2000)
	// 2b. Full delta followed by progress delta before hydration.
	svc.ApplyPlaystate(2, 101, UserItemSummary{Favorite: true, PlayCount: 1, PositionMS: 10_000, LastPlayedUnix: 1500})
	svc.ApplyProgressDelta(2, 101, 55_000, 2500)
	// 2c. Progress delta superseded by full watched delta before hydration.
	svc.ApplyProgressDelta(2, 102, 15_000, 1000)
	svc.ApplyPlaystate(2, 102, UserItemSummary{Watched: true, PlayCount: 1, PositionMS: 0, LastPlayedUnix: 3000})

	// Hydrate user 2 now.
	home2, err := svc.Home(ctx, allAccess(2), 10)
	if err != nil {
		t.Fatalf("Home(user 2): %v", err)
	}

	u2Item100, err := svc.GetItemSummary(ctx, allAccess(2), 100)
	if err != nil {
		t.Fatalf("GetItemSummary(2, 100): %v", err)
	}
	if !u2Item100.UserState.Watched || !u2Item100.UserState.Favorite || u2Item100.UserState.PlayCount != 3 ||
		u2Item100.UserState.PositionMS != 40_000 || u2Item100.UserState.LastPlayedUnix != 2000 {
		t.Fatalf("pre-hydration ApplyProgressDelta clobbered item 100: %+v", u2Item100.UserState)
	}

	u2Item101, err := svc.GetItemSummary(ctx, allAccess(2), 101)
	if err != nil {
		t.Fatalf("GetItemSummary(2, 101): %v", err)
	}
	if u2Item101.UserState.Watched || !u2Item101.UserState.Favorite || u2Item101.UserState.PlayCount != 1 ||
		u2Item101.UserState.PositionMS != 55_000 || u2Item101.UserState.LastPlayedUnix != 2500 {
		t.Fatalf("pre-hydration full+progress delta mismatch on item 101: %+v", u2Item101.UserState)
	}

	u2Item102, err := svc.GetItemSummary(ctx, allAccess(2), 102)
	if err != nil {
		t.Fatalf("GetItemSummary(2, 102): %v", err)
	}
	if !u2Item102.UserState.Watched || u2Item102.UserState.PositionMS != 0 || u2Item102.UserState.LastPlayedUnix != 3000 {
		t.Fatalf("pre-hydration full delta failed to supersede progress on item 102: %+v", u2Item102.UserState)
	}

	if len(home2.Resume) != 1 || home2.Resume[0].ID != 101 {
		t.Fatalf("expected user 2 Resume to contain only item 101, got %+v", home2.Resume)
	}
}

type homeFallbackMemRepo struct {
	*memRepo
	homeFallbackCalls atomic.Int64
	lastLibIDs        []int64
	fallbackResume    []ItemSummary
	fallbackNextUp    []ItemSummary
	fallbackLatest    []ItemSummary
}

func (r *homeFallbackMemRepo) QueryHomeFallback(
	_ context.Context,
	access UserAccess,
	libraryIDs []int64,
	limit int,
) ([]ItemSummary, []ItemSummary, []ItemSummary, error) {
	r.homeFallbackCalls.Add(1)
	r.mu.Lock()
	r.lastLibIDs = append([]int64(nil), libraryIDs...)
	r.mu.Unlock()

	allowed := make(map[int64]struct{}, len(libraryIDs))
	for _, id := range libraryIDs {
		if access.AllowsLibrary(id) {
			allowed[id] = struct{}{}
		}
	}
	filter := func(src []ItemSummary) []ItemSummary {
		var out []ItemSummary
		for _, it := range src {
			if _, ok := allowed[it.LibraryID]; !ok {
				continue
			}
			if !access.AllowsItem(&it) {
				continue
			}
			out = append(out, it)
			if len(out) >= limit {
				break
			}
		}
		return out
	}
	return filter(r.fallbackResume), filter(r.fallbackNextUp), filter(r.fallbackLatest), nil
}

func TestHomeDegradedShardFallbackMerge(t *testing.T) {
	base := newMemRepo()

	// Library 1 (small, stays active in CQRS).
	lib1Items := []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Active Movie A", SortTitle: "Active Movie A", AddedAtUnix: 5000},
		{ID: 102, LibraryID: 1, Kind: KindSeries, Title: "Active Show", SortTitle: "Active Show", AddedAtUnix: 2000},
		{ID: 103, LibraryID: 1, Kind: KindSeason, Title: "S1", SortTitle: "S1", SeriesID: 102, ParentID: 102, GroupNum: 1, AddedAtUnix: 2001},
		{ID: 104, LibraryID: 1, Kind: KindEpisode, Title: "S1E1", SortTitle: "S1E1", SeriesID: 102, ParentID: 103, GroupNum: 1, ItemNum: 1, AddedAtUnix: 2002},
		{ID: 105, LibraryID: 1, Kind: KindEpisode, Title: "S1E2", SortTitle: "S1E2", SeriesID: 102, ParentID: 103, GroupNum: 1, ItemNum: 2, AddedAtUnix: 2003},
	}

	// Library 2 (oversized, exceeds tight MaxMemoryBytes and becomes degraded).
	bigPad := strings.Repeat("x", 4096)
	lib2Items := make([]ItemSummary, 64)
	for i := range lib2Items {
		lib2Items[i] = ItemSummary{
			ID:          2000 + int64(i),
			LibraryID:   2,
			Kind:        KindMovie,
			Title:       fmt.Sprintf("Degraded Movie %02d %s", i, bigPad),
			SortTitle:   fmt.Sprintf("Degraded Movie %02d", i),
			AddedAtUnix: 6000 + int64(i),
		}
	}
	// Library 3 (unauthorized degraded library; must NOT be queried in fallback).
	lib3Items := make([]ItemSummary, 64)
	for i := range lib3Items {
		lib3Items[i] = ItemSummary{
			ID:          3000 + int64(i),
			LibraryID:   3,
			Kind:        KindMovie,
			Title:       fmt.Sprintf("Restricted %02d %s", i, bigPad),
			SortTitle:   fmt.Sprintf("Restricted %02d", i),
			AddedAtUnix: 9000 + int64(i),
		}
	}

	base.setLibrary(LibraryView{ID: 1, Name: "Active Lib", Kind: LibraryKindMixed}, lib1Items)
	base.setLibrary(LibraryView{ID: 2, Name: "Degraded Lib", Kind: LibraryKindMixed}, lib2Items)
	base.setLibrary(LibraryView{ID: 3, Name: "Private Lib", Kind: LibraryKindMovie}, lib3Items)
	base.setUserState(7, map[int64]UserItemSummary{
		101: {Watched: false, PositionMS: 20_000, LastPlayedUnix: 4000},
		104: {Watched: true, PlayCount: 1, LastPlayedUnix: 3000},
	})

	repo := &homeFallbackMemRepo{
		memRepo: base,
		fallbackResume: []ItemSummary{
			{
				ID: 2001, LibraryID: 2, Kind: KindMovie, Title: "Degraded Resume Newer",
				UserState: UserItemSummary{PositionMS: 90_000, LastPlayedUnix: 8000},
			},
			{
				ID: 2002, LibraryID: 2, Kind: KindMovie, Title: "Degraded Resume Older",
				UserState: UserItemSummary{PositionMS: 30_000, LastPlayedUnix: 1000},
			},
		},
		fallbackNextUp: []ItemSummary{
			{
				ID: 2502, LibraryID: 2, Kind: KindEpisode, Title: "Degraded Show S1E2", SeriesID: 2500,
				UserState: UserItemSummary{LastPlayedUnix: 7000},
			},
		},
		fallbackLatest: []ItemSummary{
			{ID: 2063, LibraryID: 2, Kind: KindMovie, Title: "Degraded Newest", AddedAtUnix: 9500},
			{ID: 2062, LibraryID: 2, Kind: KindMovie, Title: "Degraded Second", AddedAtUnix: 4500},
		},
	}

	// 64 KiB budget: Library 1 fits, Libraries 2 and 3 degrade cleanly.
	idx := NewIndex(IndexConfig{MaxMemoryBytes: 64 << 10, MaxCachedUsers: 128})
	svc := NewService(idx, repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	if idx.IsDegraded(1) {
		t.Fatalf("expected Library 1 active, got degraded")
	}
	if !idx.IsDegraded(2) || !idx.IsDegraded(3) {
		t.Fatalf("expected Libraries 2 and 3 degraded, got deg2=%v deg3=%v", idx.IsDegraded(2), idx.IsDegraded(3))
	}

	// User 7 is authorized for Libraries 1 and 2 only.
	access := UserAccess{
		UserID:           7,
		AllowedLibraries: map[int64]struct{}{1: {}, 2: {}},
	}

	home, err := svc.Home(ctx, access, 2)
	if err != nil {
		t.Fatalf("Home: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 1 {
		t.Fatalf("expected 1 QueryHomeFallback call, got %d", repo.homeFallbackCalls.Load())
	}
	if len(repo.lastLibIDs) != 1 || repo.lastLibIDs[0] != 2 {
		t.Fatalf("expected QueryHomeFallback called with [2], got %v", repo.lastLibIDs)
	}

	// Resume merged and truncated to limit=2: 2001 (t=8000), 101 (t=4000); 2002 (t=1000) truncated.
	if len(home.Resume) != 2 || home.Resume[0].ID != 2001 || home.Resume[1].ID != 101 {
		t.Fatalf("unexpected merged Resume: %+v", home.Resume)
	}
	// NextUp merged and sorted: 2502 (t=7000) from degraded lib, 105 (t=3000) from active lib.
	if len(home.NextUp) != 2 || home.NextUp[0].ID != 2502 || home.NextUp[1].ID != 105 {
		t.Fatalf("unexpected merged NextUp: %+v", home.NextUp)
	}
	// Latest merged and truncated to limit=2: 2063 (added=9500), 101 (added=5000); 2062 (added=4500) truncated.
	if len(home.Latest) != 2 || home.Latest[0].ID != 2063 || home.Latest[1].ID != 101 {
		t.Fatalf("unexpected merged Latest: %+v", home.Latest)
	}
}

func TestHomeZeroCloneLargeWatchedHistory(t *testing.T) {
	const numWatchedMovies = 5000
	repo := newMemRepo()
	items := make([]ItemSummary, 0, numWatchedMovies+10)
	states := make(map[int64]UserItemSummary, numWatchedMovies+5)

	for i := 1; i <= numWatchedMovies; i++ {
		id := int64(i)
		items = append(items, ItemSummary{
			ID:          id,
			LibraryID:   1,
			Kind:        KindMovie,
			Title:       fmt.Sprintf("Movie %04d", i),
			SortTitle:   fmt.Sprintf("Movie %04d", i),
			AddedAtUnix: int64(i),
		})
		states[id] = UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: int64(i * 10)}
	}

	// 2 in-progress resume movies.
	items = append(items,
		ItemSummary{ID: 9001, LibraryID: 1, Kind: KindMovie, Title: "Resume A", SortTitle: "Resume A", AddedAtUnix: 9001},
		ItemSummary{ID: 9002, LibraryID: 1, Kind: KindMovie, Title: "Resume B", SortTitle: "Resume B", AddedAtUnix: 9002},
		// Series with watched S1E1 -> NextUp S1E2.
		ItemSummary{ID: 9100, LibraryID: 1, Kind: KindSeries, Title: "Show X", SortTitle: "Show X", AddedAtUnix: 9100},
		ItemSummary{ID: 9101, LibraryID: 1, Kind: KindSeason, Title: "S1", SortTitle: "S1", SeriesID: 9100, ParentID: 9100, GroupNum: 1, AddedAtUnix: 9101},
		ItemSummary{ID: 9102, LibraryID: 1, Kind: KindEpisode, Title: "S1E1", SortTitle: "S1E1", SeriesID: 9100, ParentID: 9101, GroupNum: 1, ItemNum: 1, AddedAtUnix: 9102},
		ItemSummary{ID: 9103, LibraryID: 1, Kind: KindEpisode, Title: "S1E2", SortTitle: "S1E2", SeriesID: 9100, ParentID: 9101, GroupNum: 1, ItemNum: 2, AddedAtUnix: 9103},
	)
	states[9001] = UserItemSummary{PositionMS: 120_000, LastPlayedUnix: 100_000}
	states[9002] = UserItemSummary{PositionMS: 240_000, LastPlayedUnix: 200_000}
	states[9102] = UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 150_000}

	repo.setLibrary(LibraryView{ID: 1, Name: "MegaLib", Kind: LibraryKindMixed}, items)
	repo.setUserState(1, states)

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	home, err := svc.Home(ctx, allAccess(1), 10)
	if err != nil {
		t.Fatalf("Home: %v", err)
	}
	if len(home.Resume) != 2 || home.Resume[0].ID != 9002 || home.Resume[1].ID != 9001 {
		t.Fatalf("unexpected Resume: %+v", home.Resume)
	}
	if len(home.NextUp) != 1 || home.NextUp[0].ID != 9103 || home.NextUp[0].UserState.LastPlayedUnix != 150_000 {
		t.Fatalf("unexpected NextUp: %+v", home.NextUp)
	}
	if len(home.Latest) == 0 || home.Latest[0].ID != 9103 {
		t.Fatalf("unexpected Latest[0]: %+v", home.Latest)
	}

	// Verify secondary sets on userEntry are exact (2 resumeIDs, 5001 watchedIDs).
	u, err := svc.hydrateUser(ctx, 1)
	if err != nil || u == nil {
		t.Fatalf("hydrateUser: %v", err)
	}
	u.mu.RLock()
	resumeLen := len(u.resumeIDs)
	watchedLen := len(u.watchedIDs)
	u.mu.RUnlock()
	if resumeLen != 2 || watchedLen != numWatchedMovies+1 {
		t.Fatalf("secondary sets mismatch: resumeIDs=%d (want 2), watchedIDs=%d (want %d)", resumeLen, watchedLen, numWatchedMovies+1)
	}

	// Marking 9002 watched must remove it from resumeIDs and add it to watchedIDs.
	svc.ApplyPlaystate(1, 9002, UserItemSummary{Watched: true, PlayCount: 1, PositionMS: 0, LastPlayedUnix: 250_000})
	home2, err := svc.Home(ctx, allAccess(1), 10)
	if err != nil {
		t.Fatalf("Home after watch: %v", err)
	}
	if len(home2.Resume) != 1 || home2.Resume[0].ID != 9001 {
		t.Fatalf("expected only 9001 in Resume after 9002 watched, got %+v", home2.Resume)
	}

	// Verify concurrent Home reads + ApplyProgressDelta writes are race-free.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if id%2 == 0 {
					_, _ = svc.Home(ctx, allAccess(1), 10)
				} else {
					svc.ApplyProgressDelta(1, 9001, int64(130_000+i*100), int64(300_000+i))
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestIncrementalPatchItemsMetadataAndTitleUpdate(t *testing.T) {
	repo := newMemRepo()
	const libID int64 = 1
	items := []ItemSummary{
		{
			ID:              101,
			LibraryID:       libID,
			Kind:            KindMovie,
			Title:           "Solaris",
			SortTitle:       "Solaris",
			OriginalTitle:   "Solyaris",
			ReleaseYear:     1972,
			PremiereDate:    "1972-05-13",
			CommunityRating: 7.2,
			AddedAtUnix:     1000,
			PosterBlobKey:   "poster-solaris-v1",
		},
		{
			ID:              102,
			LibraryID:       libID,
			Kind:            KindMovie,
			Title:           "Arrival",
			SortTitle:       "Arrival",
			ReleaseYear:     2016,
			PremiereDate:    "2016-11-11",
			CommunityRating: 8.5,
			AddedAtUnix:     2000,
			PosterBlobKey:   "poster-arrival-v1",
		},
		{
			ID:              103,
			LibraryID:       libID,
			Kind:            KindMovie,
			Title:           "Metropolis",
			SortTitle:       "Metropolis",
			CommunityRating: 0,
			AddedAtUnix:     1500,
		},
		// Include a series/season/episode to confirm in-place metadata updates on existing
		// hierarchical items patch incrementally without disturbing Euler-Tour counts.
		{ID: 200, LibraryID: libID, Kind: KindSeries, Title: "Andor", SortTitle: "Andor", AddedAtUnix: 1200},
		{ID: 201, LibraryID: libID, Kind: KindSeason, Title: "Season 1", SortTitle: "Season 01", SeriesID: 200, ParentID: 200, GroupNum: 1, ItemNum: 1},
		{ID: 202, LibraryID: libID, Kind: KindEpisode, Title: "Kassa", SortTitle: "Kassa", SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 1, AddedAtUnix: 1201, PosterBlobKey: "ep1-v1"},
	}
	repo.setLibrary(LibraryView{ID: libID, Name: "Cinema", Kind: LibraryKindMixed}, items)
	repo.setDetail(&ItemDetail{
		ItemSummary: items[0],
		Overview:    "Original overview v1",
	})

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	acc := allAccess(1)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	if got := repo.loadShardCalls.Load(); got != 1 {
		t.Fatalf("expected 1 LoadLibraryShard call after initial RefreshAll, got %d", got)
	}
	st0 := svc.Stats()
	if st0.LoadedShards != 1 || st0.DegradedShards != 0 || st0.TotalItems != 6 || st0.RebuildCount != 1 || st0.PatchCount != 0 {
		t.Fatalf("unexpected initial Stats: %+v", st0)
	}

	// Warm detailCache for item 101 so we can verify RefreshItems invalidates it.
	detV1, err := svc.GetDetail(ctx, acc, 101)
	if err != nil || detV1.Overview != "Original overview v1" {
		t.Fatalf("initial GetDetail(101): err=%v det=%+v", err, detV1)
	}

	// Update item 101 title, original title, poster, rating, premiere date, and added timestamp.
	updatedItems := append([]ItemSummary(nil), items...)
	updatedItems[0] = ItemSummary{
		ID:              101,
		LibraryID:       libID,
		Kind:            KindMovie,
		Title:           "Dune Messiah",
		SortTitle:       "Dune Messiah",
		OriginalTitle:   "沙丘救世主",
		ReleaseYear:     2026,
		PremiereDate:    "2026-12-18",
		CommunityRating: 9.4,
		AddedAtUnix:     5000,
		PosterBlobKey:   "poster-dune-v2",
	}
	repo.setLibrary(LibraryView{ID: libID, Name: "Cinema", Kind: LibraryKindMixed}, updatedItems)
	repo.setDetail(&ItemDetail{
		ItemSummary: updatedItems[0],
		Overview:    "Updated overview v2",
	})

	genBefore := svc.Index().ShardGeneration(libID)
	if err := svc.RefreshItems(ctx, libID, []int64{101, 101}); err != nil {
		t.Fatalf("RefreshItems(101): %v", err)
	}

	// Must have performed 0 additional LoadLibraryShard calls.
	if got := repo.loadShardCalls.Load(); got != 1 {
		t.Fatalf("expected 0 extra LoadLibraryShard calls (total 1), got %d", got)
	}
	if got := repo.loadItemsCalls.Load(); got != 1 {
		t.Fatalf("expected 1 LoadItemSummaries call, got %d", got)
	}
	if svc.Index().ShardGeneration(libID) <= genBefore {
		t.Fatalf("expected shard generation to advance after patch")
	}

	// Verify GetItemSummary reflects updated metadata.
	got101, err := svc.GetItemSummary(ctx, acc, 101)
	if err != nil {
		t.Fatalf("GetItemSummary(101): %v", err)
	}
	if got101.Title != "Dune Messiah" || got101.PosterBlobKey != "poster-dune-v2" || got101.CommunityRating != 9.4 {
		t.Fatalf("unexpected patched item 101: %+v", got101)
	}

	// Verify detailCache was evicted for item 101.
	detV2, err := svc.GetDetail(ctx, acc, 101)
	if err != nil || detV2.Overview != "Updated overview v2" || detV2.Title != "Dune Messiah" {
		t.Fatalf("expected fresh GetDetail after RefreshItems eviction, got err=%v det=%+v", err, detV2)
	}

	// Verify BrowseLibrary sort orders:
	// 1. SortBySortTitle ASC: Arrival (102), Dune Messiah (101), Metropolis (103)
	byTitle, total, err := svc.BrowseLibrary(ctx, acc, libID, KindMovie, SortBySortTitle, false, 0, 10)
	if err != nil || total != 3 {
		t.Fatalf("BrowseLibrary(SortTitle): err=%v total=%d", err, total)
	}
	if byTitle[0].ID != 102 || byTitle[1].ID != 101 || byTitle[2].ID != 103 {
		t.Fatalf("unexpected SortTitle order: %d, %d, %d", byTitle[0].ID, byTitle[1].ID, byTitle[2].ID)
	}
	// 2. SortByCommunityRating DESC: Dune Messiah (101, 9.4), Arrival (102, 8.5), Metropolis (103, 0)
	byRatingDesc, _, err := svc.BrowseLibrary(ctx, acc, libID, KindMovie, SortByCommunityRating, true, 0, 10)
	if err != nil {
		t.Fatalf("BrowseLibrary(Rating DESC): %v", err)
	}
	if byRatingDesc[0].ID != 101 || byRatingDesc[1].ID != 102 || byRatingDesc[2].ID != 103 {
		t.Fatalf("unexpected Rating DESC order: %d, %d, %d", byRatingDesc[0].ID, byRatingDesc[1].ID, byRatingDesc[2].ID)
	}
	// 3. SortByPremiereDate ASC (NULLS LAST): Arrival (102, 2016), Dune Messiah (101, 2026), Metropolis (103, empty)
	byPremiereAsc, _, err := svc.BrowseLibrary(ctx, acc, libID, KindMovie, SortByPremiereDate, false, 0, 10)
	if err != nil {
		t.Fatalf("BrowseLibrary(Premiere ASC): %v", err)
	}
	if byPremiereAsc[0].ID != 102 || byPremiereAsc[1].ID != 101 || byPremiereAsc[2].ID != 103 {
		t.Fatalf("unexpected Premiere ASC order: %d, %d, %d", byPremiereAsc[0].ID, byPremiereAsc[1].ID, byPremiereAsc[2].ID)
	}

	// Verify Search: old title stops matching, new EN and CJK titles match.
	oldHits, err := svc.Search(ctx, acc, "Solaris", nil, 10)
	if err != nil {
		t.Fatalf("Search(Solaris): %v", err)
	}
	if len(oldHits) != 0 {
		t.Fatalf("expected 0 hits for old title 'Solaris', got %+v", oldHits)
	}
	oldOrigHits, _ := svc.Search(ctx, acc, "Solyaris", nil, 10)
	if len(oldOrigHits) != 0 {
		t.Fatalf("expected 0 hits for old original title 'Solyaris', got %+v", oldOrigHits)
	}
	newENHits, err := svc.Search(ctx, acc, "Messiah", nil, 10)
	if err != nil || len(newENHits) != 1 || newENHits[0].ID != 101 {
		t.Fatalf("expected item 101 for Search('Messiah'), got err=%v hits=%+v", err, newENHits)
	}
	newCJKHits, err := svc.Search(ctx, acc, "沙丘", nil, 10)
	if err != nil || len(newCJKHits) != 1 || newCJKHits[0].ID != 101 {
		t.Fatalf("expected item 101 for Search('沙丘'), got err=%v hits=%+v", err, newCJKHits)
	}

	// Verify Home.Latest shows updated item 101 first.
	home, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home: %v", err)
	}
	if len(home.Latest) == 0 || home.Latest[0].ID != 101 || home.Latest[0].PosterBlobKey != "poster-dune-v2" {
		t.Fatalf("expected Home.Latest[0]=101 with updated poster, got %+v", home.Latest)
	}

	// Patch metadata-only on existing movie 102 and existing episode 202 (no tree-link change).
	updatedItems[1].PosterBlobKey = "poster-arrival-v2"
	updatedItems[5].Title = "Kassa (Director's Cut)"
	updatedItems[5].SortTitle = "Kassa (Director's Cut)"
	updatedItems[5].PosterBlobKey = "ep1-v2"
	repo.setLibrary(LibraryView{ID: libID, Name: "Cinema", Kind: LibraryKindMixed}, updatedItems)

	if err := svc.RefreshItems(ctx, libID, []int64{102, 202}); err != nil {
		t.Fatalf("RefreshItems(102, 202): %v", err)
	}
	if got := repo.loadShardCalls.Load(); got != 1 {
		t.Fatalf("expected 0 extra LoadLibraryShard calls for metadata-only/episode-metadata patch, got %d", got)
	}
	ep202, err := svc.GetItemSummary(ctx, acc, 202)
	if err != nil || ep202.PosterBlobKey != "ep1-v2" || ep202.Title != "Kassa (Director's Cut)" {
		t.Fatalf("expected patched episode 202, got err=%v item=%+v", err, ep202)
	}
	ser200, err := svc.GetItemSummary(ctx, acc, 200)
	if err != nil || ser200.UserState.UnplayedCount != 1 {
		t.Fatalf("expected intact Euler-Tour UnplayedCount=1 on series 200, got err=%v state=%+v", err, ser200.UserState)
	}

	// Verify Stats counters and exact memory byte accounting.
	st1 := svc.Stats()
	if st1.PatchCount != 2 || st1.RebuildCount != 1 || st1.LoadedShards != 1 || st1.TotalItems != 6 {
		t.Fatalf("unexpected Stats after patches: %+v", st1)
	}
	exactBytes := estimateShardBytes(svc.Index().getShard(libID))
	if st1.MemoryBytes != exactBytes {
		t.Fatalf("incremental MemoryBytes drift: got %d, exact estimateShardBytes=%d", st1.MemoryBytes, exactBytes)
	}
}

func TestIncrementalPatchItemsNewMovieInsert(t *testing.T) {
	repo := newMemRepo()
	const libID int64 = 1
	items := []ItemSummary{
		{
			ID:              101,
			LibraryID:       libID,
			Kind:            KindMovie,
			Title:           "Alpha",
			SortTitle:       "Alpha",
			ReleaseYear:     2010,
			PremiereDate:    "2010-07-16",
			CommunityRating: 8.8,
			AddedAtUnix:     1000,
		},
		{
			ID:              102,
			LibraryID:       libID,
			Kind:            KindMovie,
			Title:           "Zeta",
			SortTitle:       "Zeta",
			ReleaseYear:     2020,
			PremiereDate:    "2020-09-03",
			CommunityRating: 7.4,
			AddedAtUnix:     2000,
		},
	}
	repo.setLibrary(LibraryView{ID: libID, Name: "Movies", Kind: LibraryKindMovie}, items)

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	acc := allAccess(1)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	if repo.loadShardCalls.Load() != 1 {
		t.Fatalf("expected 1 initial LoadLibraryShard call, got %d", repo.loadShardCalls.Load())
	}

	// Insert a new movie with EN + CJK titles into repo and call RefreshItems.
	newMovie := ItemSummary{
		ID:              103,
		LibraryID:       libID,
		Kind:            KindMovie,
		Title:           "星际穿越",
		SortTitle:       "Interstellar",
		OriginalTitle:   "Interstellar",
		ReleaseYear:     2014,
		PremiereDate:    "2014-11-07",
		CommunityRating: 8.7,
		AddedAtUnix:     9000,
		PosterBlobKey:   "poster-interstellar",
	}
	itemsWithNew := append(append([]ItemSummary(nil), items...), newMovie)
	repo.setLibrary(LibraryView{ID: libID, Name: "Movies", Kind: LibraryKindMovie}, itemsWithNew)

	if err := svc.RefreshItems(ctx, libID, []int64{103}); err != nil {
		t.Fatalf("RefreshItems(103): %v", err)
	}

	// Must have 0 additional LoadLibraryShard calls.
	if got := repo.loadShardCalls.Load(); got != 1 {
		t.Fatalf("expected 0 extra LoadLibraryShard calls for new movie insert, got %d", got)
	}
	st := svc.Stats()
	if st.PatchCount != 1 || st.RebuildCount != 1 || st.TotalItems != 3 {
		t.Fatalf("unexpected Stats after new movie insert: %+v", st)
	}

	// Verify sorted grids include the new movie in exact order:
	// SortTitle ASC: Alpha (101), Interstellar (103), Zeta (102)
	byTitle, total, err := svc.BrowseLibrary(ctx, acc, libID, KindMovie, SortBySortTitle, false, 0, 10)
	if err != nil || total != 3 || len(byTitle) != 3 {
		t.Fatalf("BrowseLibrary(SortTitle): err=%v total=%d len=%d", err, total, len(byTitle))
	}
	if byTitle[0].ID != 101 || byTitle[1].ID != 103 || byTitle[2].ID != 102 {
		t.Fatalf("unexpected SortTitle order after insert: %d, %d, %d", byTitle[0].ID, byTitle[1].ID, byTitle[2].ID)
	}

	// CommunityRating DESC: Alpha (8.8), Interstellar (8.7), Zeta (7.4)
	byRating, _, err := svc.BrowseLibrary(ctx, acc, libID, KindMovie, SortByCommunityRating, true, 0, 10)
	if err != nil {
		t.Fatalf("BrowseLibrary(Rating): %v", err)
	}
	if byRating[0].ID != 101 || byRating[1].ID != 103 || byRating[2].ID != 102 {
		t.Fatalf("unexpected Rating order after insert: %d, %d, %d", byRating[0].ID, byRating[1].ID, byRating[2].ID)
	}

	// PremiereDate DESC: Zeta (2020), Interstellar (2014), Alpha (2010)
	byPremiere, _, err := svc.BrowseLibrary(ctx, acc, libID, KindMovie, SortByPremiereDate, true, 0, 10)
	if err != nil {
		t.Fatalf("BrowseLibrary(Premiere): %v", err)
	}
	if byPremiere[0].ID != 102 || byPremiere[1].ID != 103 || byPremiere[2].ID != 101 {
		t.Fatalf("unexpected Premiere order after insert: %d, %d, %d", byPremiere[0].ID, byPremiere[1].ID, byPremiere[2].ID)
	}

	// Home.Latest has new movie first and Views[0].ItemCount updated to 3.
	home, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home: %v", err)
	}
	if len(home.Latest) == 0 || home.Latest[0].ID != 103 {
		t.Fatalf("expected Latest[0]=103, got %+v", home.Latest)
	}
	if len(home.Views) != 1 || home.Views[0].ItemCount != 3 {
		t.Fatalf("expected Views[0].ItemCount=3, got %+v", home.Views)
	}

	// EN and CJK N-gram search both find the newly inserted movie.
	for _, q := range []string{"Interstellar", "stel", "星际", "际穿越"} {
		hits, err := svc.Search(ctx, acc, q, nil, 10)
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		if len(hits) != 1 || hits[0].ID != 103 {
			t.Fatalf("Search(%q): expected [103], got %+v", q, hits)
		}
	}

	// Exact memory accounting check.
	exactBytes := estimateShardBytes(svc.Index().getShard(libID))
	if st.MemoryBytes != exactBytes {
		t.Fatalf("incremental MemoryBytes drift after insert: got %d, exact=%d", st.MemoryBytes, exactBytes)
	}

	// Concurrent lock-free readers while incrementally inserting 20 more movies under -race.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	errCh := make(chan error, 8)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			wAcc := allAccess(int64(worker + 10))
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, _, err := svc.BrowseLibrary(ctx, wAcc, libID, KindMovie, SortBySortTitle, false, 0, 50); err != nil {
					errCh <- err
					return
				}
				if _, err := svc.Search(ctx, wAcc, "星际", nil, 10); err != nil {
					errCh <- err
					return
				}
				if _, err := svc.Home(ctx, wAcc, 5); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}

	curItems := itemsWithNew
	for i := 0; i < 20; i++ {
		id := int64(200 + i)
		curItems = append(curItems, ItemSummary{
			ID:          id,
			LibraryID:   libID,
			Kind:        KindMovie,
			Title:       fmt.Sprintf("Concurrent Movie %02d", i),
			SortTitle:   fmt.Sprintf("Concurrent Movie %02d", i),
			AddedAtUnix: int64(10000 + i),
		})
		repo.setLibrary(LibraryView{ID: libID, Name: "Movies", Kind: LibraryKindMovie}, curItems)
		if err := svc.RefreshItems(ctx, libID, []int64{id}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("concurrent RefreshItems(%d): %v", id, err)
		}
	}

	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if got := repo.loadShardCalls.Load(); got != 1 {
		t.Fatalf("expected 0 extra LoadLibraryShard calls across 20 concurrent inserts, got %d", got)
	}
	if stFinal := svc.Stats(); stFinal.TotalItems != 23 || stFinal.PatchCount != 21 || stFinal.RebuildCount != 1 {
		t.Fatalf("unexpected final Stats: %+v", stFinal)
	}
}

func TestIncrementalPatchItemsStructuralChangeFallsBackToRebuild(t *testing.T) {
	repo := newMemRepo()
	const (
		libID    int64 = 10
		seriesID int64 = 1000
		seasonID int64 = 2001
	)
	items := []ItemSummary{
		{ID: seriesID, LibraryID: libID, Kind: KindSeries, Title: "Severance", SortTitle: "Severance", AddedAtUnix: 100},
		{ID: seasonID, LibraryID: libID, Kind: KindSeason, Title: "Season 1", SortTitle: "Season 01", SeriesID: seriesID, ParentID: seriesID, GroupNum: 1, ItemNum: 1},
		{ID: 3001, LibraryID: libID, Kind: KindEpisode, Title: "Good News About Hell", SortTitle: "S01E01", SeriesID: seriesID, ParentID: seasonID, GroupNum: 1, ItemNum: 1, AddedAtUnix: 200},
		{ID: 3002, LibraryID: libID, Kind: KindEpisode, Title: "Half Loop", SortTitle: "S01E02", SeriesID: seriesID, ParentID: seasonID, GroupNum: 1, ItemNum: 2, AddedAtUnix: 300},
	}
	repo.setLibrary(LibraryView{ID: libID, Name: "TV", Kind: LibraryKindTV}, items)

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	acc := allAccess(7)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	// Mark Episode 1 watched -> UnplayedCount = 1.
	svc.ApplyPlaystate(7, 3001, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 1000})
	serBefore, err := svc.GetItemSummary(ctx, acc, seriesID)
	if err != nil || serBefore.UserState.UnplayedCount != 1 {
		t.Fatalf("expected initial UnplayedCount=1, got err=%v state=%+v", err, serBefore.UserState)
	}

	// 1. Inserting a new episode (hierarchical structural change) must fall back to LoadLibraryShard.
	itemsWithEp3 := append(append([]ItemSummary(nil), items...), ItemSummary{
		ID:          3003,
		LibraryID:   libID,
		Kind:        KindEpisode,
		Title:       "In Perpetuity",
		SortTitle:   "S01E03",
		SeriesID:    seriesID,
		ParentID:    seasonID,
		GroupNum:    1,
		ItemNum:     3,
		AddedAtUnix: 400,
	})
	repo.setLibrary(LibraryView{ID: libID, Name: "TV", Kind: LibraryKindTV}, itemsWithEp3)

	if err := svc.RefreshItems(ctx, libID, []int64{3003}); err != nil {
		t.Fatalf("RefreshItems(new episode 3003): %v", err)
	}
	if got := repo.loadShardCalls.Load(); got != 2 {
		t.Fatalf("expected fallback to LoadLibraryShard (total 2 calls), got %d", got)
	}
	st := svc.Stats()
	if st.RebuildCount != 2 || st.PatchCount != 0 {
		t.Fatalf("expected RebuildCount=2 PatchCount=0 after episode insert fallback, got %+v", st)
	}

	// Euler-Tour UnplayedCount must now reflect all 3 episodes (1 watched -> 2 unplayed).
	serAfter, err := svc.GetItemSummary(ctx, acc, seriesID)
	if err != nil {
		t.Fatalf("GetItemSummary(series) after rebuild: %v", err)
	}
	if serAfter.UserState.UnplayedCount != 2 {
		t.Fatalf("expected Series UnplayedCount=2 after adding ep3, got %+v", serAfter.UserState)
	}
	seasons, err := svc.SeriesDrillDown(ctx, acc, seriesID, 0)
	if err != nil || len(seasons) != 1 || seasons[0].UserState.UnplayedCount != 2 {
		t.Fatalf("expected Season 1 UnplayedCount=2, got err=%v seasons=%+v", err, seasons)
	}

	// 2. Changing tree linkage (ItemNum) on an existing episode must also fall back to rebuild.
	reordered := append([]ItemSummary(nil), itemsWithEp3...)
	reordered[4].ItemNum = 10
	repo.setLibrary(LibraryView{ID: libID, Name: "TV", Kind: LibraryKindTV}, reordered)
	if err := svc.RefreshItems(ctx, libID, []int64{3003}); err != nil {
		t.Fatalf("RefreshItems(reordered episode 3003): %v", err)
	}
	if got := repo.loadShardCalls.Load(); got != 3 {
		t.Fatalf("expected fallback to LoadLibraryShard on episode ItemNum change (total 3), got %d", got)
	}

	// 3. Deleting an item (LoadItemSummaries returns fewer items than requested) falls back cleanly.
	withoutEp3 := itemsWithEp3[:4]
	repo.setLibrary(LibraryView{ID: libID, Name: "TV", Kind: LibraryKindTV}, withoutEp3)
	if err := svc.RefreshItems(ctx, libID, []int64{3003}); err != nil {
		t.Fatalf("RefreshItems(deleted 3003): %v", err)
	}
	if got := repo.loadShardCalls.Load(); got != 4 {
		t.Fatalf("expected fallback to LoadLibraryShard on deleted item (total 4), got %d", got)
	}
	serAfterDelete, err := svc.GetItemSummary(ctx, acc, seriesID)
	if err != nil || serAfterDelete.UserState.UnplayedCount != 1 {
		t.Fatalf("expected UnplayedCount=1 after ep3 deletion rebuild, got err=%v state=%+v", err, serAfterDelete.UserState)
	}

	// 4. Direct PatchItems guardrail check: new album-linked track returns false, and memory budget overflow returns false.
	if svc.Index().PatchItems(libID, []ItemSummary{{ID: 9001, LibraryID: libID, Kind: KindTrack, Title: "Track 1", ParentID: 8000}}) {
		t.Fatalf("expected PatchItems to reject new album-linked track")
	}

	tightIdx := NewIndex(IndexConfig{MaxMemoryBytes: estimateShardBytes(svc.Index().getShard(libID)) + 64})
	tightSvc := NewService(tightIdx, repo)
	if err := tightSvc.RefreshLibrary(ctx, libID); err != nil {
		t.Fatalf("tight RefreshLibrary: %v", err)
	}
	// Inserting a movie with a large title exceeds the tight memory budget -> PatchItems returns false -> RefreshItems falls back & degrades cleanly.
	bigMovie := ItemSummary{
		ID:          9999,
		LibraryID:   libID,
		Kind:        KindMovie,
		Title:       strings.Repeat("OversizedTitle", 64),
		SortTitle:   strings.Repeat("OversizedTitle", 64),
		AddedAtUnix: 9999,
	}
	repo.setLibrary(LibraryView{ID: libID, Name: "TV", Kind: LibraryKindTV}, append(append([]ItemSummary(nil), withoutEp3...), bigMovie))
	if err := tightSvc.RefreshItems(ctx, libID, []int64{9999}); err != nil {
		t.Fatalf("tight RefreshItems: %v", err)
	}
	if !tightIdx.IsDegraded(libID) {
		t.Fatalf("expected shard to degrade via RefreshLibrary fallback when patch exceeds MaxMemoryBytes")
	}
	if tightStats := tightSvc.Stats(); tightStats.DegradedShards != 1 || tightStats.LoadedShards != 0 || tightStats.PatchCount != 0 {
		t.Fatalf("unexpected tight Stats after degradation: %+v", tightStats)
	}
}
