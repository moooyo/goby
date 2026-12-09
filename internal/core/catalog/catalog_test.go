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

	loadUserCalls atomic.Int64
	fallbackCalls atomic.Int64
	longTailCalls atomic.Int64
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
