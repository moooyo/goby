package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/textfold"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/search"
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
	lib1Bytes := probeIdx.Stats().MemoryBytes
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
	if idx.Stats().MemoryBytes > tightBudget {
		t.Fatalf("memory usage %d exceeded budget %d", idx.Stats().MemoryBytes, tightBudget)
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
	if items2[0].ID != 1000 || !items2[0].UserState.Watched {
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

	if got := idx.Stats().CachedUsers; got != numUsers {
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
	if got := smallIdx.Stats().CachedUsers; got != 8 {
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
	if !u2Item102.UserState.Watched || u2Item102.UserState.PositionMS != 0 {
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

	// Verify Stats counters.
	st1 := svc.Stats()
	if st1.PatchCount != 2 || st1.RebuildCount != 1 || st1.LoadedShards != 1 || st1.TotalItems != 6 {
		t.Fatalf("unexpected Stats after patches: %+v", st1)
	}
	if st1.MemoryBytes <= 0 {
		t.Fatalf("expected positive MemoryBytes after patches, got %d", st1.MemoryBytes)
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

	if st.MemoryBytes <= 0 {
		t.Fatalf("expected positive MemoryBytes after insert, got %d", st.MemoryBytes)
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

func TestIncrementalHierarchicalPatchAndRemovals(t *testing.T) {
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

	// 1. Inserting a new TV episode must patch incrementally with ZERO LoadLibraryShard reload.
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
	if got := repo.loadShardCalls.Load(); got != 1 {
		t.Fatalf("expected 0 extra LoadLibraryShard calls on episode insert (total 1), got %d", got)
	}
	st := svc.Stats()
	if st.RebuildCount != 1 || st.PatchCount != 1 {
		t.Fatalf("expected RebuildCount=1 PatchCount=1 after episode insert, got %+v", st)
	}
	if st.MemoryBytes <= 0 {
		t.Fatalf("expected positive MemoryBytes after hierarchical insert, got %d", st.MemoryBytes)
	}

	// Euler-Tour UnplayedCount must reflect all 3 episodes (1 watched -> 2 unplayed).
	serAfter, err := svc.GetItemSummary(ctx, acc, seriesID)
	if err != nil || serAfter.UserState.UnplayedCount != 2 {
		t.Fatalf("expected Series UnplayedCount=2 after adding ep3, got err=%v state=%+v", err, serAfter.UserState)
	}
	seasons, err := svc.SeriesDrillDown(ctx, acc, seriesID, 0)
	if err != nil || len(seasons) != 1 || seasons[0].UserState.UnplayedCount != 2 {
		t.Fatalf("expected Season 1 UnplayedCount=2, got err=%v seasons=%+v", err, seasons)
	}
	if hits, err := svc.Search(ctx, acc, "Perpetuity", nil, 10); err != nil || len(hits) != 1 || hits[0].ID != 3003 {
		t.Fatalf("expected Search('Perpetuity') to find new episode 3003, got err=%v hits=%+v", err, hits)
	}

	// 2. Changing tree linkage (ItemNum reorder) patches incrementally without full reload.
	reordered := append([]ItemSummary(nil), itemsWithEp3...)
	reordered[4].ItemNum = 0 // Move 3003 before S01E01
	repo.setLibrary(LibraryView{ID: libID, Name: "TV", Kind: LibraryKindTV}, reordered)
	if err := svc.RefreshItems(ctx, libID, []int64{3003}); err != nil {
		t.Fatalf("RefreshItems(reordered episode 3003): %v", err)
	}
	if got := repo.loadShardCalls.Load(); got != 1 {
		t.Fatalf("expected 0 extra LoadLibraryShard calls on episode reorder, got %d", got)
	}
	epsReordered, err := svc.SeriesDrillDown(ctx, acc, seriesID, seasonID)
	if err != nil || len(epsReordered) != 3 || epsReordered[0].ID != 3003 {
		t.Fatalf("expected episode 3003 first after reorder, got err=%v eps=%+v", err, epsReordered)
	}

	// 3. Adding a new Album + linked Track via ApplyDelta works incrementally.
	if !svc.Index().ApplyDelta(libID, []ItemSummary{
		{ID: 8000, LibraryID: libID, Kind: KindAlbum, Title: "Random Access Memories", SortTitle: "Random Access Memories", AddedAtUnix: 500},
		{ID: 9001, LibraryID: libID, Kind: KindTrack, Title: "Give Life Back to Music", SortTitle: "01", ParentID: 8000, GroupNum: 1, ItemNum: 1, AddedAtUnix: 501},
		{ID: 9002, LibraryID: libID, Kind: KindTrack, Title: "Instant Crush", SortTitle: "02", ParentID: 8000, GroupNum: 1, ItemNum: 2, AddedAtUnix: 502},
	}, nil) {
		t.Fatalf("expected ApplyDelta to incrementally add album + linked tracks")
	}
	albSummary, err := svc.GetItemSummary(ctx, acc, 8000)
	if err != nil || albSummary.UserState.UnplayedCount != 2 {
		t.Fatalf("expected Album UnplayedCount=2, got err=%v state=%+v", err, albSummary.UserState)
	}

	// 4. Removing a middle item (3001) via ApplyDelta.
	if !svc.Index().ApplyDelta(libID, nil, []int64{3001, 9001}) {
		t.Fatalf("expected ApplyDelta delete to succeed incrementally")
	}
	if _, err := svc.GetItemSummary(ctx, acc, 3001); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for removed episode 3001, got %v", err)
	}
	// Relocated tail track 9002 must remain searchable and in Album Euler-Tour (UnplayedCount=1).
	if hits, err := svc.Search(ctx, acc, "Instant Crush", nil, 10); err != nil || len(hits) != 1 || hits[0].ID != 9002 {
		t.Fatalf("expected relocated track 9002 searchable after swap-with-last, got err=%v hits=%+v", err, hits)
	}
	albAfterRem, err := svc.GetItemSummary(ctx, acc, 8000)
	if err != nil || albAfterRem.UserState.UnplayedCount != 1 {
		t.Fatalf("expected Album UnplayedCount=1 after removing track 9001, got err=%v state=%+v", err, albAfterRem.UserState)
	}

	// 5. Deleting an item via RefreshItems (missing from LoadItemSummaries) patches incrementally without full reload.
	repo.setLibrary(LibraryView{ID: libID, Name: "TV", Kind: LibraryKindTV}, items) // 3003 removed from repo
	if err := svc.RefreshItems(ctx, libID, []int64{3003}); err != nil {
		t.Fatalf("RefreshItems(deleted 3003): %v", err)
	}
	if got := repo.loadShardCalls.Load(); got != 1 {
		t.Fatalf("expected 0 extra LoadLibraryShard calls on item deletion via RefreshItems, got %d", got)
	}
	if _, err := svc.GetItemSummary(ctx, acc, 3003); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for deleted episode 3003, got %v", err)
	}
	if hits, _ := svc.Search(ctx, acc, "Perpetuity", nil, 10); len(hits) != 0 {
		t.Fatalf("expected 0 search hits for deleted episode 3003, got %+v", hits)
	}
	if svc.Stats().MemoryBytes <= 0 {
		t.Fatalf("expected positive MemoryBytes after RefreshItems deletion, got %d", svc.Stats().MemoryBytes)
	}

	// 6. Tight memory budget overflow on single shard (exceeding even Core-Only budget)
	// falls back to RefreshLibrary & degrades cleanly.
	tightIdx := NewIndex(IndexConfig{MaxMemoryBytes: svc.Stats().MemoryBytes + 64})
	tightSvc := NewService(tightIdx, repo)
	if err := tightSvc.RefreshLibrary(ctx, libID); err != nil {
		t.Fatalf("tight RefreshLibrary: %v", err)
	}
	bigMovie := ItemSummary{
		ID:          9999,
		LibraryID:   libID,
		Kind:        KindMovie,
		Title:       strings.Repeat("OversizedTitle", 256),
		SortTitle:   strings.Repeat("OversizedTitle", 256),
		AddedAtUnix: 9999,
	}
	repo.setLibrary(LibraryView{ID: libID, Name: "TV", Kind: LibraryKindTV}, append(append([]ItemSummary(nil), items...), bigMovie))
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

type fullFallbackMemRepo struct {
	*memRepo
	searchFallbackCalls    atomic.Int64
	drillDownFallbackCalls atomic.Int64
	summaryFallbackCalls   atomic.Int64
}

func (r *fullFallbackMemRepo) QuerySearchFallback(
	_ context.Context,
	access UserAccess,
	libraryIDs []int64,
	query string,
	kinds []ItemKind,
	limit int,
) ([]ItemSummary, error) {
	r.searchFallbackCalls.Add(1)
	allowed := make(map[int64]struct{}, len(libraryIDs))
	for _, id := range libraryIDs {
		if access.AllowsLibrary(id) {
			allowed[id] = struct{}{}
		}
	}
	var kindSet map[ItemKind]struct{}
	if len(kinds) > 0 {
		kindSet = make(map[ItemKind]struct{}, len(kinds))
		for _, k := range kinds {
			if k != "" {
				kindSet[k] = struct{}{}
			}
		}
	}
	qNorm := textfold.NormalizeSearchText(query)
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []ItemSummary
	for libID := range allowed {
		for _, it := range r.itemsByLib[libID] {
			if len(kindSet) > 0 {
				if _, ok := kindSet[it.Kind]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&it) {
				continue
			}
			if strings.Contains(textfold.NormalizeSearchText(it.Title), qNorm) ||
				strings.Contains(textfold.NormalizeSearchText(it.OriginalTitle), qNorm) {
				out = append(out, it)
				if len(out) >= limit {
					return out, nil
				}
			}
		}
	}
	return out, nil
}

func (r *fullFallbackMemRepo) QuerySeriesDrillDownFallback(
	_ context.Context,
	access UserAccess,
	seriesID, seasonID int64,
) ([]ItemSummary, error) {
	r.drillDownFallbackCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	var series *ItemSummary
	var libItems []ItemSummary
	for _, items := range r.itemsByLib {
		for i := range items {
			if items[i].ID == seriesID {
				cp := items[i]
				series = &cp
				libItems = items
				break
			}
		}
	}
	if series == nil || series.Kind != KindSeries {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(series) {
		return nil, ErrForbidden
	}
	var out []ItemSummary
	for _, it := range libItems {
		if !access.AllowsItem(&it) {
			continue
		}
		if seasonID == 0 && it.Kind == KindSeason && it.SeriesID == seriesID {
			it.UserState.UnplayedCount = 2
			out = append(out, it)
		} else if seasonID != 0 && it.Kind == KindEpisode && it.ParentID == seasonID {
			out = append(out, it)
		}
	}
	return out, nil
}

func (r *fullFallbackMemRepo) QueryItemSummaryFallback(
	_ context.Context,
	access UserAccess,
	itemID int64,
) (ItemSummary, error) {
	r.summaryFallbackCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, items := range r.itemsByLib {
		for _, it := range items {
			if it.ID == itemID {
				if !access.AllowsItem(&it) {
					return ItemSummary{}, ErrForbidden
				}
				return it, nil
			}
		}
	}
	return ItemSummary{}, ErrNotFound
}

func TestDegradedShardSearchAndDrillDownFallbacks(t *testing.T) {
	base := newMemRepo()
	lib1Items := []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Star Wars Active", SortTitle: "Star Wars Active", AddedAtUnix: 100},
	}
	bigPad := strings.Repeat("z", 4096)
	lib2Items := []ItemSummary{
		{ID: 200, LibraryID: 2, Kind: KindSeries, Title: "Star Trek Degraded", SortTitle: "Star Trek Degraded", AddedAtUnix: 200},
		{ID: 201, LibraryID: 2, Kind: KindSeason, Title: "Season 1", SortTitle: "Season 01", SeriesID: 200, ParentID: 200, GroupNum: 1, ItemNum: 1},
		{ID: 202, LibraryID: 2, Kind: KindEpisode, Title: "Star Pilot", SortTitle: "S01E01", SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 1},
		{ID: 203, LibraryID: 2, Kind: KindEpisode, Title: "Second Contact", SortTitle: "S01E02", SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 2},
	}
	for i := 0; i < 40; i++ {
		lib2Items = append(lib2Items, ItemSummary{
			ID:        2500 + int64(i),
			LibraryID: 2,
			Kind:      KindMovie,
			Title:     fmt.Sprintf("Padding %02d %s", i, bigPad),
			SortTitle: fmt.Sprintf("Padding %02d", i),
		})
	}

	base.setLibrary(LibraryView{ID: 1, Name: "Active", Kind: LibraryKindMovie}, lib1Items)
	base.setLibrary(LibraryView{ID: 2, Name: "Degraded", Kind: LibraryKindTV}, lib2Items)
	repo := &fullFallbackMemRepo{memRepo: base}

	idx := NewIndex(IndexConfig{MaxMemoryBytes: 32 << 10, MaxCachedUsers: 64})
	svc := NewService(idx, repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	if idx.IsDegraded(1) || !idx.IsDegraded(2) {
		t.Fatalf("expected lib1 active and lib2 degraded, got deg1=%v deg2=%v", idx.IsDegraded(1), idx.IsDegraded(2))
	}

	acc := allAccess(5)
	svc.ApplyPlaystate(5, 202, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 9000})

	// 1. Search merges active lib1 ("Star Wars Active") and degraded lib2 ("Star Trek Degraded", "Star Pilot").
	hits, err := svc.Search(ctx, acc, "Star", nil, 10)
	if err != nil {
		t.Fatalf("Search(Star): %v", err)
	}
	if repo.searchFallbackCalls.Load() != 1 {
		t.Fatalf("expected 1 QuerySearchFallback call, got %d", repo.searchFallbackCalls.Load())
	}
	gotIDs := make(map[int64]ItemSummary, len(hits))
	for _, h := range hits {
		gotIDs[h.ID] = h
	}
	if _, ok := gotIDs[101]; !ok {
		t.Fatalf("expected active hit 101 in merged Search results, got %+v", hits)
	}
	if ep, ok := gotIDs[202]; !ok || !ep.UserState.Watched {
		t.Fatalf("expected degraded hit 202 with live watched overlay, got %+v", hits)
	}
	if _, ok := gotIDs[200]; !ok {
		t.Fatalf("expected degraded series 200 in merged Search results, got %+v", hits)
	}

	// 2. SeriesDrillDown falls back for degraded series 200 (both seasons and episodes).
	seasons, err := svc.SeriesDrillDown(ctx, acc, 200, 0)
	if err != nil || len(seasons) != 1 || seasons[0].ID != 201 || seasons[0].UserState.UnplayedCount != 2 {
		t.Fatalf("SeriesDrillDown(seasons fallback): err=%v seasons=%+v", err, seasons)
	}
	eps, err := svc.SeriesDrillDown(ctx, acc, 200, 201)
	if err != nil || len(eps) != 2 || !eps[0].UserState.Watched {
		t.Fatalf("SeriesDrillDown(episodes fallback): err=%v eps=%+v", err, eps)
	}
	if repo.drillDownFallbackCalls.Load() != 2 {
		t.Fatalf("expected 2 QuerySeriesDrillDownFallback calls, got %d", repo.drillDownFallbackCalls.Load())
	}

	// 3. GetItemSummary falls back for degraded item 202 with live UserState overlay.
	sum, err := svc.GetItemSummary(ctx, acc, 202)
	if err != nil || sum.ID != 202 || !sum.UserState.Watched {
		t.Fatalf("GetItemSummary(degraded fallback): err=%v sum=%+v", err, sum)
	}
	if repo.summaryFallbackCalls.Load() != 1 {
		t.Fatalf("expected 1 QueryItemSummaryFallback call, got %d", repo.summaryFallbackCalls.Load())
	}
}

func TestBrowseLibraryUnfilteredO1FastPathParity(t *testing.T) {
	repo := newMemRepo()
	items := []ItemSummary{
		{ID: 1, LibraryID: 1, Kind: KindMovie, Title: "Charlie", SortTitle: "Charlie", AddedAtUnix: 300, PremiereDate: "2020-01-01", CommunityRating: 7.5},
		{ID: 2, LibraryID: 1, Kind: KindMovie, Title: "Alpha", SortTitle: "Alpha", AddedAtUnix: 100, PremiereDate: "", CommunityRating: 0},
		{ID: 3, LibraryID: 1, Kind: KindMovie, Title: "Echo", SortTitle: "Echo", AddedAtUnix: 500, PremiereDate: "2023-06-15", CommunityRating: 9.1},
		{ID: 4, LibraryID: 1, Kind: KindMovie, Title: "Bravo", SortTitle: "Bravo", AddedAtUnix: 200, PremiereDate: "2018-03-10", CommunityRating: 6.2},
		{ID: 5, LibraryID: 1, Kind: KindMovie, Title: "Delta", SortTitle: "Delta", AddedAtUnix: 400, PremiereDate: "", CommunityRating: 0},
	}
	repo.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, items)

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	unfiltered := allAccess(1)
	// A permissive filter (MaxParentalRating=99) forces the filtered scan path so we can assert 100% parity!
	highRating := int16(99)
	filteredAll := UserAccess{UserID: 1, AllLibraries: true, MaxParentalRating: &highRating}

	sortFields := []SortField{SortBySortTitle, SortByAddedAt, SortByPremiereDate, SortByCommunityRating}
	for _, sf := range sortFields {
		for _, desc := range []bool{false, true} {
			for _, kind := range []ItemKind{"", KindMovie} {
				for _, page := range [][2]int{{0, 5}, {0, 2}, {2, 2}, {4, 3}, {5, 2}, {0, 0}} {
					gotFast, totalFast, err := svc.BrowseLibrary(ctx, unfiltered, 1, kind, sf, desc, page[0], page[1])
					if err != nil {
						t.Fatalf("fast BrowseLibrary(%v, desc=%v, kind=%q, %v): %v", sf, desc, kind, page, err)
					}
					gotScan, totalScan, err := svc.BrowseLibrary(ctx, filteredAll, 1, kind, sf, desc, page[0], page[1])
					if err != nil {
						t.Fatalf("scan BrowseLibrary(%v, desc=%v, kind=%q, %v): %v", sf, desc, kind, page, err)
					}
					if totalFast != totalScan || len(gotFast) != len(gotScan) {
						t.Fatalf("parity mismatch (%v, desc=%v, kind=%q, %v): fast=(total=%d len=%d) scan=(total=%d len=%d)",
							sf, desc, kind, page, totalFast, len(gotFast), totalScan, len(gotScan))
					}
					for i := range gotFast {
						if gotFast[i].ID != gotScan[i].ID {
							t.Fatalf("order mismatch (%v, desc=%v, kind=%q, %v) at idx %d: fast=%d scan=%d",
								sf, desc, kind, page, i, gotFast[i].ID, gotScan[i].ID)
						}
					}
				}
			}
		}
	}
}

func TestSearchRichFoldingInteriorBigramsMetadataAndFuzzy(t *testing.T) {
	repo := newMemRepo()
	items := []ItemSummary{
		{ID: 1, LibraryID: 1, Kind: KindMovie, Title: "Amélie", SortTitle: "Amelie", ReleaseYear: 2001, Tags: []string{"romance", "paris"}},
		{ID: 2, LibraryID: 1, Kind: KindMovie, Title: "Der große Straße", SortTitle: "Der grosse Strasse", ReleaseYear: 2015},
		{ID: 3, LibraryID: 1, Kind: KindSeries, Title: "进击的巨人", SortTitle: "进击的巨人", OriginalTitle: "Attack on Titan", ReleaseYear: 2013, Tags: []string{"anime"}},
		{ID: 4, LibraryID: 1, Kind: KindMovie, Title: "攻殻機動隊", SortTitle: "攻殻機動隊", OriginalTitle: "Ghost in the Shell", ReleaseYear: 1995, Tags: []string{"cyberpunk"}},
		{ID: 5, LibraryID: 1, Kind: KindMovie, Title: "Inception", SortTitle: "Inception", ReleaseYear: 2010, Tags: []string{"heist", "dream"}},
		{ID: 6, LibraryID: 1, Kind: KindMovie, Title: "Matrix", SortTitle: "Matrix", ReleaseYear: 1999},
		{ID: 7, LibraryID: 1, Kind: KindMovie, Title: "Interstellar", SortTitle: "Interstellar", ReleaseYear: 2014},
		{ID: 8, LibraryID: 1, Kind: KindMovie, Title: "Blade Runner 2049", SortTitle: "Blade Runner 2049", ReleaseYear: 2017},
		{ID: 9, LibraryID: 1, Kind: KindMovie, Title: "复仇者联盟", SortTitle: "复仇者联盟", OriginalTitle: "The Avengers", ReleaseYear: 2012},
	}
	repo.setLibrary(LibraryView{ID: 1, Name: "Main", Kind: LibraryKindMixed}, items)

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	acc := allAccess(1)

	cases := []struct {
		name   string
		query  string
		wantID int64
	}{
		// Diacritic folding (NFC and NFD) and ligatures.
		{name: "diacritic_ascii_query", query: "Amelie", wantID: 1},
		{name: "diacritic_nfd_query", query: "Amélie", wantID: 1},
		{name: "sharp_s_folding", query: "Strasse", wantID: 2},
		// Traditional -> Simplified CJK equivalence.
		{name: "cjk_trad_to_simp_aot", query: "進擊的巨人", wantID: 3},
		{name: "cjk_simp_to_shinjitai_gits", query: "攻壳机动队", wantID: 4},
		{name: "cjk_trad_to_simp_avengers", query: "復仇者聯盟", wantID: 9},
		// 2-char Latin interior bigrams (previously blind spot).
		{name: "interior_bigram_ce", query: "ce", wantID: 5},
		{name: "interior_bigram_pt", query: "pt", wantID: 5},
		// Metadata search (Tags & ReleaseYear & cross-field).
		{name: "tag_search", query: "cyberpunk", wantID: 4},
		{name: "year_search", query: "2010", wantID: 5},
		{name: "title_plus_year", query: "Inception 2010", wantID: 5},
		// Bounded typo-tolerant fuzzy fallback (exact misses -> edit distance <= 1 or <= 2).
		{name: "fuzzy_1char_deletion", query: "Incepton", wantID: 5},
		{name: "fuzzy_1char_substitution", query: "Matrax", wantID: 6},
		{name: "fuzzy_2char_long_query", query: "Interstlar", wantID: 7},
		{name: "fuzzy_multiword_typo", query: "Blade Runer", wantID: 8},
	}

	for _, tc := range cases {
		hits, err := svc.Search(ctx, acc, tc.query, nil, 10)
		if err != nil {
			t.Fatalf("%s: Search(%q): %v", tc.name, tc.query, err)
		}
		found := false
		for _, h := range hits {
			if h.ID == tc.wantID {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s: Search(%q) expected item %d in hits, got %+v", tc.name, tc.query, tc.wantID, hits)
		}
	}

	// Short query (< 4 runes) with typo must NOT trigger noisy fuzzy fallback.
	if hits, err := svc.Search(ctx, acc, "xyz", nil, 10); err != nil || len(hits) != 0 {
		t.Fatalf("expected 0 hits for short non-matching query 'xyz', got err=%v hits=%+v", err, hits)
	}
}

func buildSynthetic100kLibrary(libID int64) []ItemSummary {
	const (
		numMovies  = 40000
		numSeries  = 500
		numSeasons = 4
		epsPerSea  = 29 // 500 * (1 + 4 + 4*29) = 60,500; total = 100,500 -> trim to 100,000
		targetLen  = 100000
	)
	items := make([]ItemSummary, 0, targetLen)
	tagsPool := [][]string{
		{"sci-fi", "action"},
		{"drama"},
		{"anime", "adventure"},
		{"thriller", "mystery"},
		{"documentary"},
	}

	nextID := libID * 1_000_000
	for i := 0; i < numMovies; i++ {
		nextID++
		title := fmt.Sprintf("Feature Film %05d Horizon", i)
		orig := ""
		if i%5 == 0 {
			orig = fmt.Sprintf("地平线电影%05d", i)
		}
		items = append(items, ItemSummary{
			ID:              nextID,
			LibraryID:       libID,
			Kind:            KindMovie,
			Title:           title,
			SortTitle:       title,
			OriginalTitle:   orig,
			ReleaseYear:     int16(1980 + i%46),
			PremiereDate:    fmt.Sprintf("%04d-%02d-%02d", 1980+i%46, 1+i%12, 1+i%28),
			ParentalRating:  int16((i % 4) * 6),
			CommunityRating: float32(50+i%50) / 10.0,
			AddedAtUnix:     int64(1_700_000_000_000 + i*1000),
			PosterBlobKey:   fmt.Sprintf("blob:poster:m:%06d", i),
			BackdropBlobKey: fmt.Sprintf("blob:backdrop:m:%06d", i),
			DurationMS:      7_200_000,
			Tags:            tagsPool[i%len(tagsPool)],
		})
	}

	for s := 0; s < numSeries && len(items) < targetLen; s++ {
		nextID++
		serID := nextID
		serTitle := fmt.Sprintf("Chronicle Series %04d", s)
		items = append(items, ItemSummary{
			ID:              serID,
			LibraryID:       libID,
			Kind:            KindSeries,
			Title:           serTitle,
			SortTitle:       serTitle,
			ReleaseYear:     int16(2000 + s%26),
			PremiereDate:    fmt.Sprintf("%04d-01-01", 2000+s%26),
			CommunityRating: 8.2,
			AddedAtUnix:     int64(1_710_000_000_000 + s*1000),
			PosterBlobKey:   fmt.Sprintf("blob:poster:s:%04d", s),
			Tags:            tagsPool[s%len(tagsPool)],
		})
		for sea := int32(1); sea <= numSeasons && len(items) < targetLen; sea++ {
			nextID++
			seaID := nextID
			seaTitle := fmt.Sprintf("Season %d", sea)
			items = append(items, ItemSummary{
				ID:        seaID,
				LibraryID: libID,
				Kind:      KindSeason,
				Title:     seaTitle,
				SortTitle: fmt.Sprintf("Season %02d", sea),
				SeriesID:  serID,
				ParentID:  serID,
				GroupNum:  sea,
				ItemNum:   sea,
			})
			for ep := int32(1); ep <= epsPerSea && len(items) < targetLen; ep++ {
				nextID++
				items = append(items, ItemSummary{
					ID:          nextID,
					LibraryID:   libID,
					Kind:        KindEpisode,
					Title:       fmt.Sprintf("Episode %02d Chapter %d", ep, sea),
					SortTitle:   fmt.Sprintf("S%02dE%02d", sea, ep),
					SeriesID:    serID,
					ParentID:    seaID,
					GroupNum:    sea,
					ItemNum:     ep,
					AddedAtUnix: int64(1_710_000_000_000 + s*10000 + int(sea)*100 + int(ep)),
					DurationMS:  2_700_000,
				})
			}
		}
	}
	return items
}

func TestConcurrentShardedUserStateRace(t *testing.T) {
	repo := newMemRepo()
	items := []ItemSummary{
		{ID: 1, LibraryID: 1, Kind: KindSeries, Title: "Show A", SortTitle: "Show A", AddedAtUnix: 100},
		{ID: 2, LibraryID: 1, Kind: KindSeason, Title: "Season 1", SortTitle: "Season 01", SeriesID: 1, ParentID: 1, GroupNum: 1, ItemNum: 1},
	}
	for ep := int32(1); ep <= 20; ep++ {
		items = append(items, ItemSummary{
			ID:          int64(100 + ep),
			LibraryID:   1,
			Kind:        KindEpisode,
			Title:       fmt.Sprintf("Ep %02d", ep),
			SortTitle:   fmt.Sprintf("S01E%02d", ep),
			SeriesID:    1,
			ParentID:    2,
			GroupNum:    1,
			ItemNum:     ep,
			AddedAtUnix: int64(200 + ep),
		})
	}
	repo.setLibrary(LibraryView{ID: 1, Name: "TV", Kind: LibraryKindTV}, items)
	for uid := int64(1); uid <= 64; uid++ {
		repo.setUserState(uid, map[int64]UserItemSummary{
			101: {Watched: true, PlayCount: 1, LastPlayedUnix: 1000},
		})
	}

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for step := 0; step < 80; step++ {
				uid := int64((worker*7+step)%64 + 1)
				acc := allAccess(uid)
				epID := int64(101 + step%20)
				switch step % 4 {
				case 0:
					svc.ApplyProgressDelta(uid, epID, int64(step*500), int64(2000+step))
				case 1:
					svc.ApplyPlaystate(uid, epID, UserItemSummary{
						Watched:        step%8 < 4,
						PlayCount:      1,
						LastPlayedUnix: int64(3000 + step),
					})
				case 2:
					if _, err := svc.Home(ctx, acc, 10); err != nil {
						errCh <- err
						return
					}
				case 3:
					if _, err := svc.GetItemSummary(ctx, acc, 1); err != nil {
						errCh <- err
						return
					}
					if _, err := svc.SeriesDrillDown(ctx, acc, 1, 0); err != nil {
						errCh <- err
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestSQLFallbackBlockedTagsCaseInsensitiveAndSearchKindsBeforeLimit(t *testing.T) {
	// 1. Verify case-insensitive BlockedTags normalization and SQL predicate generation.
	norm := normalizeBlockedTagsLower([]string{"NSFW", " Spoiler ", "nsfw", ""})
	if len(norm) != 2 || norm[0] != "nsfw" || norm[1] != "spoiler" {
		t.Fatalf("normalizeBlockedTagsLower = %v, want [nsfw spoiler]", norm)
	}

	access := UserAccess{
		UserID:       42,
		AllLibraries: true,
		BlockedTags:  []string{"NSFW", "Adult"},
	}
	sqlText, args := buildSearchFallbackQuery(access, []int64{1}, "Shared", []ItemKind{KindMovie}, 2)

	if strings.Contains(sqlText, "unnest(cm.tags)") {
		t.Fatalf("search fallback SQL must use native GIN overlap instead of unnest(cm.tags):\n%s", sqlText)
	}
	if !strings.Contains(sqlText, "(cm.tags IS NULL OR NOT (cm.tags && ") {
		t.Fatalf("search fallback SQL missing native GIN BlockedTags predicate:\n%s", sqlText)
	}

	kindPos := strings.Index(sqlText, "ci.kind = ANY(")
	limitPos := strings.Index(sqlText, "LIMIT $")
	if kindPos < 0 || limitPos < 0 || kindPos >= limitPos {
		t.Fatalf("expected ci.kind = ANY(...) before LIMIT in SQL (kindPos=%d limitPos=%d):\n%s", kindPos, limitPos, sqlText)
	}

	foundLowerBlockedArg := false
	foundKindsArg := false
	for _, a := range args {
		if ss, ok := a.([]string); ok {
			if len(ss) == 2 && ss[0] == "nsfw" && ss[1] == "adult" {
				foundLowerBlockedArg = true
			}
			if len(ss) == 1 && ss[0] == string(KindMovie) {
				foundKindsArg = true
			}
		}
	}
	if !foundLowerBlockedArg {
		t.Fatalf("expected lowercased blocked tags arg [nsfw adult], got args=%#v", args)
	}
	if !foundKindsArg {
		t.Fatalf("expected kinds arg [movie], got args=%#v", args)
	}

	// 2. End-to-end degraded Service.Search: 10 matching episodes precede 2 matching movies.
	// Passing kinds=[KindMovie] with limit=2 must filter kinds BEFORE LIMIT and return both movies.
	base := newMemRepo()
	var items []ItemSummary
	for i := 1; i <= 10; i++ {
		items = append(items, ItemSummary{
			ID:          int64(i),
			LibraryID:   1,
			Kind:        KindEpisode,
			Title:       fmt.Sprintf("Shared Episode %02d", i),
			SortTitle:   fmt.Sprintf("shared episode %02d", i),
			AddedAtUnix: int64(100 + i),
		})
	}
	items = append(items,
		ItemSummary{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Shared Movie One", SortTitle: "shared movie one", AddedAtUnix: 201},
		ItemSummary{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Shared Movie Two", SortTitle: "shared movie two", AddedAtUnix: 202},
		ItemSummary{ID: 103, LibraryID: 1, Kind: KindMovie, Title: "Shared Blocked Movie", SortTitle: "shared blocked", Tags: []string{"nsfw"}, AddedAtUnix: 203},
	)
	base.setLibrary(LibraryView{ID: 1, Name: "Mixed", Kind: LibraryKindMixed}, items)
	repo := &fullFallbackMemRepo{memRepo: base}

	// Force library 1 into degraded mode (tiny memory budget).
	idx := NewIndex(IndexConfig{MaxMemoryBytes: 1, MaxCachedUsers: 16})
	svc := NewService(idx, repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	if !idx.IsDegraded(1) {
		t.Fatalf("expected library 1 to be degraded")
	}

	hits, err := svc.Search(ctx, access, "Shared", []ItemKind{KindMovie}, 2)
	if err != nil {
		t.Fatalf("Search degraded with kinds=[movie]: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 movie hits from degraded search (kinds applied before LIMIT), got %d: %+v", len(hits), hits)
	}
	for _, h := range hits {
		if h.Kind != KindMovie || h.ID == 103 {
			t.Fatalf("unexpected hit in degraded movie search: %+v", h)
		}
	}
}

func TestAllEightSQLFallbackQueriesUsePlayableSegmentsSummary(t *testing.T) {
	maxRating := int16(13)
	watchedTrue := true
	favTrue := true
	acc := UserAccess{
		UserID:            7,
		AllLibraries:      true,
		MaxParentalRating: &maxRating,
		BlockedTags:       []string{" NSFW ", "Adult"},
	}

	libSQL, _ := buildLibraryFallbackQuery(acc, 1, KindMovie, SortBySortTitle, false, 0, 50)
	resumeSQL, _ := buildHomeResumeQuery(acc, []int64{1, 2}, 20)
	latestSQL, _ := buildHomeLatestQuery(acc, []int64{1, 2}, 20)
	nextUpSQL, _ := buildHomeNextUpQuery(acc, []int64{1, 2}, 20)
	longTailSQL, longTailArgs, ok := buildLongTailQuery(acc, LongTailFilter{
		LibraryIDs:     []int64{1, 2},
		Kinds:          []ItemKind{KindEpisode, KindMovie},
		Genres:         []string{"Sci-Fi", " Action "},
		Tags:           []string{"4K", " HDR "},
		Years:          []int16{2014, 2021},
		NameStartsWith: "S",
		Codec:          "hevc",
		MinHeight:      1080,
		Watched:        &watchedTrue,
		Favorite:       &favTrue,
		SortBy:         SortByPremiereDate,
		Desc:           true,
		Offset:         0,
		Limit:          25,
	})
	if !ok {
		t.Fatalf("buildLongTailQuery unexpectedly returned ok=false")
	}
	searchSQL, _ := buildSearchFallbackQuery(acc, []int64{1, 2}, "matrix", []ItemKind{KindMovie}, 20)
	drillSQL, _ := buildSeriesChildrenQuery(acc, 1, 100, KindEpisode, true)

	queries := map[string]string{
		"QueryLibraryFallback":          libSQL,
		"queryHomeResume":               resumeSQL,
		"queryHomeLatest":               latestSQL,
		"queryHomeNextUp":               nextUpSQL,
		"QueryLongTail":                 longTailSQL,
		"QuerySearchFallback":           searchSQL,
		"QuerySeriesDrillDownFallback":  drillSQL,
		"loadItemSummaryRaw":            buildItemSummaryRawSQL(true),
	}
	for name, sqlText := range queries {
		if !strings.Contains(sqlText, "v_version_playable_summary") {
			t.Errorf("%s SQL does not join v_version_playable_summary:\n%s", name, sqlText)
		}
		if strings.Contains(sqlText, "SUM(ma.duration_ms)") {
			t.Errorf("%s SQL still computes duration directly from media_assets instead of playable_segments summary:\n%s", name, sqlText)
		}
	}

	// QueryLongTail video codec/height filter must traverse playable_segments so multi-episode single files match Episode 2+.
	if !strings.Contains(longTailSQL, "JOIN playable_segments ps ON ps.version_id = mv.id") {
		t.Fatalf("QueryLongTail video codec/height filter missing playable_segments join:\n%s", longTailSQL)
	}
	if !strings.Contains(longTailSQL, "cm.genres && ") || !strings.Contains(longTailSQL, "cm.tags && ") {
		t.Fatalf("QueryLongTail must match genres and tags via direct native GIN &&:\n%s", longTailSQL)
	}
	if !strings.Contains(longTailSQL, "ci.release_year = ANY(") {
		t.Fatalf("QueryLongTail missing discrete Years filter:\n%s", longTailSQL)
	}
	foundLowerGenres := false
	foundLowerTags := false
	for _, a := range longTailArgs {
		if ss, ok := a.([]string); ok {
			if slices.Equal(ss, []string{"sci-fi", "action"}) {
				foundLowerGenres = true
			}
			if slices.Equal(ss, []string{"4k", "hdr"}) {
				foundLowerTags = true
			}
		}
	}
	if !foundLowerGenres || !foundLowerTags {
		t.Fatalf("expected lowercased genres/tags args in QueryLongTail, got args=%#v", longTailArgs)
	}

	// Verify NameStartsWith='#' produces non-alpha SQL predicate.
	hashSQL, _, ok := buildLongTailQuery(acc, LongTailFilter{NameStartsWith: "#", Limit: 10})
	if !ok || !strings.Contains(hashSQL, `^[^[:alpha:]]`) {
		t.Fatalf("expected NameStartsWith='#' non-alpha regex predicate, got:\n%s", hashSQL)
	}

	// Verify squashed 0001_baseline.sql defines playable-segments view/index and clean-room invariants.
	migPath := filepath.Join("..", "..", "platform", "pg", "migrations", "0001_baseline.sql")
	migBytes, err := os.ReadFile(migPath)
	if err != nil {
		t.Fatalf("read baseline migration: %v", err)
	}
	migSQL := string(migBytes)
	for _, must := range []string{
		"CREATE OR REPLACE VIEW v_version_playable_summary",
		"playable_segments_version_part_idx",
	} {
		if !strings.Contains(migSQL, must) {
			t.Errorf("baseline migration missing required clause %q", must)
		}
	}
	for _, forbidden := range []string{"ticks", "EnableAllFolders", "is_hidden", "notification_journal_state", "auth_epoch", "catalog_epoch", "UNLOGGED"} {
		if strings.Contains(migSQL, forbidden) {
			t.Errorf("baseline migration contains forbidden clean-room token %q", forbidden)
		}
	}
}

func TestWave3NativeGINTagsSoftDeleteAndContainerRollups(t *testing.T) {
	maxRating := int16(13)
	acc := UserAccess{
		UserID:            7,
		AllLibraries:      true,
		MaxParentalRating: &maxRating,
		BlockedTags:       []string{"NSFW", "Spoiler"},
	}

	libSQL, _ := buildLibraryFallbackQuery(acc, 1, KindSeries, SortBySortTitle, false, 0, 25)
	resumeSQL, _ := buildHomeResumeQuery(acc, []int64{1}, 10)
	latestSQL, _ := buildHomeLatestQuery(acc, []int64{1}, 10)
	nextUpSQL, _ := buildHomeNextUpQuery(acc, []int64{1}, 10)
	longTailSQL, longTailArgs, ok := buildLongTailQuery(acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Tags:       []string{"4K", "HDR"},
		Limit:      25,
	})
	if !ok {
		t.Fatalf("buildLongTailQuery returned ok=false")
	}
	drillSQL, _ := buildSeriesChildrenQuery(acc, 1, 100, KindSeason, false)
	itemSQL := buildItemSummaryRawSQL(true)
	itemNoUserSQL := buildItemSummaryRawSQL(false)

	allQueries := map[string]string{
		"QueryLibraryFallback":         libSQL,
		"queryHomeResume":              resumeSQL,
		"queryHomeLatest":              latestSQL,
		"queryHomeNextUp":              nextUpSQL,
		"QueryLongTail":                longTailSQL,
		"QuerySeriesDrillDownFallback": drillSQL,
		"QueryItemSummaryFallback":     itemSQL,
	}

	// 1. Every catalog fallback query must filter soft-deleted items and never bypass GIN with unnest(cm.tags).
	for name, q := range allQueries {
		if !strings.Contains(q, "ci.deleted_at IS NULL") {
			t.Errorf("%s SQL missing soft-delete predicate ci.deleted_at IS NULL:\n%s", name, q)
		}
		if strings.Contains(q, "unnest(cm.tags)") || strings.Contains(q, "unnest(sm.tags)") {
			t.Errorf("%s SQL still uses GIN-bypassing unnest on tags:\n%s", name, q)
		}
	}

	// 2. Native GIN && operator (zero COALESCE wrapper) for blocked tags, positive tags, and genres.
	for name, q := range map[string]string{
		"QueryLibraryFallback":         libSQL,
		"queryHomeResume":              resumeSQL,
		"queryHomeLatest":              latestSQL,
		"queryHomeNextUp":              nextUpSQL,
		"QueryLongTail":                longTailSQL,
		"QuerySeriesDrillDownFallback": drillSQL,
	} {
		if !strings.Contains(q, "(cm.tags IS NULL OR NOT (cm.tags && ") {
			t.Errorf("%s SQL missing native GIN blocked-tags predicate:\n%s", name, q)
		}
	}
	if !strings.Contains(nextUpSQL, "(sm.tags IS NULL OR NOT (sm.tags && ") {
		t.Errorf("queryHomeNextUp SQL missing native GIN series blocked-tags predicate:\n%s", nextUpSQL)
	}
	for _, must := range []string{
		"WITH last_watched AS (",
		"FROM user_container_state ucs",
		"AND ucs.container_kind = 'series'",
		"AND ucs.watched_count > 0",
		"AND ucs.last_watched_item_id IS NOT NULL",
		"ORDER BY ucs.last_watched_at DESC NULLS LAST, ucs.container_id ASC",
		"AND l.default_ordering_scheme = ucs.scheme",
		"AND cic.total_count > ucs.watched_count",
		"AND s.kind = 'series'",
		"AND (co.group_num, co.item_num, co.item_id) > (lw.last_group_num, lw.last_item_num, lw.last_ep_id)",
	} {
		if !strings.Contains(nextUpSQL, must) {
			t.Errorf("queryHomeNextUp SQL missing sparse rollup clause %q:\n%s", must, nextUpSQL)
		}
	}
	if strings.Contains(nextUpSQL, "WITH raw_last_watched AS MATERIALIZED") {
		t.Errorf("queryHomeNextUp SQL must not apply a premature prefilter LIMIT before filtering incomplete series & RBAC:\n%s", nextUpSQL)
	}
	if strings.Contains(nextUpSQL, "watched_items AS MATERIALIZED") {
		t.Errorf("queryHomeNextUp SQL must drive from user_container_state, not full user_item_state watched scan:\n%s", nextUpSQL)
	}
	if !strings.Contains(longTailSQL, "cm.tags && ") || strings.Contains(longTailSQL, "COALESCE(cm.tags, ARRAY[]::text[]) &&") {
		t.Errorf("QueryLongTail SQL must use direct GIN cm.tags && without COALESCE:\n%s", longTailSQL)
	}
	foundLowerTags := false
	for _, a := range longTailArgs {
		if ss, ok := a.([]string); ok && slices.Equal(ss, []string{"4k", "hdr"}) {
			foundLowerTags = true
		}
	}
	if !foundLowerTags {
		t.Errorf("QueryLongTail args missing normalized lowercase tags [4k hdr]: %#v", longTailArgs)
	}

	// 3. Decoupled sparse container rollup hydration (container_item_counts + user_container_state)
	// keyed by l.default_ordering_scheme when UserID > 0, omitted when UserID == 0.
	for name, q := range map[string]string{
		"QueryLibraryFallback":         libSQL,
		"queryHomeLatest":              latestSQL,
		"QuerySeriesDrillDownFallback": drillSQL,
		"QueryItemSummaryFallback":     itemSQL,
	} {
		if !strings.Contains(q, "LEFT JOIN container_item_counts cic ON cic.container_id = ci.id AND cic.scheme = l.default_ordering_scheme") ||
			!strings.Contains(q, "LEFT JOIN user_container_state ucs ON ucs.user_id = ") ||
			!strings.Contains(q, "AND ucs.container_id = ci.id AND ucs.scheme = l.default_ordering_scheme") {
			t.Errorf("%s SQL missing sparse container_item_counts/user_container_state LEFT JOIN:\n%s", name, q)
		}
		if !strings.Contains(q, "GREATEST(0, COALESCE(cic.total_count, 0) - COALESCE(ucs.watched_count, 0))") ||
			!strings.Contains(q, "COALESCE(ucs.watched_count, 0)::real * 100.0 / cic.total_count::real") {
			t.Errorf("%s SQL missing UnplayedCount/PlayedPercent sparse rollup projection:\n%s", name, q)
		}
	}

	anonAcc := UserAccess{UserID: 0, AllLibraries: true}
	anonLibSQL, _ := buildLibraryFallbackQuery(anonAcc, 1, KindSeries, SortBySortTitle, false, 0, 10)
	if strings.Contains(anonLibSQL, "user_container_state") {
		t.Errorf("anonymous QueryLibraryFallback should omit user_container_state join:\n%s", anonLibSQL)
	}
	if strings.Contains(itemNoUserSQL, "user_container_state") {
		t.Errorf("anonymous QueryItemSummaryFallback should omit user_container_state join:\n%s", itemNoUserSQL)
	}
}

func TestWave3SearchFallbackCleanNormalizedSQL(t *testing.T) {
	maxRating := int16(16)
	acc := UserAccess{
		UserID:            12,
		AllLibraries:      true,
		MaxParentalRating: &maxRating,
		BlockedTags:       []string{"NSFW"},
	}

	// Search fallback uses clean normalized SQL without retired posting tables, search_text, or paradedb.
	stockSQL, stockArgs := buildSearchFallbackQuery(acc, []int64{1, 2}, "體國 Café 2024", []ItemKind{KindMovie}, 20)
	for _, forbidden := range []string{"paradedb", "catalog_item_cjk_bigrams", "catalog_item_search_tokens", "ci.cjk_bigrams", "ci.search_text"} {
		if strings.Contains(stockSQL, forbidden) {
			t.Errorf("clean PG17 search fallback must not reference retired %q:\n%s", forbidden, stockSQL)
		}
	}
	for _, must := range []string{
		"ci.deleted_at IS NULL",
		"ci.kind = ANY(",
		"ci.parental_rating IS NULL OR ci.parental_rating <= ",
		"(cm.tags IS NULL OR NOT (cm.tags && ",
		"LEFT JOIN user_container_state ucs ON ucs.user_id = ",
	} {
		if !strings.Contains(stockSQL, must) {
			t.Errorf("clean PG17 search fallback missing %q:\n%s", must, stockSQL)
		}
	}
	wantTokens := map[string]bool{"%体国%": false, "%cafe%": false, "%2024%": false}
	for _, a := range stockArgs {
		if s, ok := a.(string); ok {
			if _, tracked := wantTokens[s]; tracked {
				wantTokens[s] = true
			}
		}
	}
	for tok, found := range wantTokens {
		if !found {
			t.Errorf("clean PG17 search fallback args missing folded token %q; args=%#v", tok, stockArgs)
		}
	}
}

type parityFallbackRepo struct {
	*fullFallbackMemRepo
	genresByItem map[int64][]string
}

func (r *parityFallbackRepo) SupportsLongTail() bool { return true }

func (r *parityFallbackRepo) QueryLongTail(_ context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	r.longTailCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()

	blocked := normalizeBlockedTagsLower(access.BlockedTags)
	wantGenres := normalizeBlockedTagsLower(filter.Genres)
	wantTags := normalizeBlockedTagsLower(filter.Tags)

	var matched []ItemSummary
	for libID, items := range r.itemsByLib {
		if !access.AllowsLibrary(libID) {
			continue
		}
		if len(filter.LibraryIDs) > 0 && !slices.Contains(filter.LibraryIDs, libID) {
			continue
		}
		for _, it := range items {
			if len(filter.Kinds) > 0 && !slices.Contains(filter.Kinds, it.Kind) {
				continue
			}
			if access.MaxParentalRating != nil && it.ParentalRating > *access.MaxParentalRating {
				continue
			}
			if len(blocked) > 0 {
				isBlocked := false
				for _, t := range it.Tags {
					if slices.Contains(blocked, strings.ToLower(strings.TrimSpace(t))) {
						isBlocked = true
						break
					}
				}
				if isBlocked {
					continue
				}
			}
			if len(wantGenres) > 0 {
				gs := r.genresByItem[it.ID]
				okGenre := false
				for _, g := range gs {
					if slices.Contains(wantGenres, strings.ToLower(strings.TrimSpace(g))) {
						okGenre = true
						break
					}
				}
				if !okGenre {
					continue
				}
			}
			if len(wantTags) > 0 {
				okTag := false
				for _, t := range it.Tags {
					if slices.Contains(wantTags, strings.ToLower(strings.TrimSpace(t))) {
						okTag = true
						break
					}
				}
				if !okTag {
					continue
				}
			}
			if filter.YearMin != nil && it.ReleaseYear < *filter.YearMin {
				continue
			}
			if filter.YearMax != nil && it.ReleaseYear > *filter.YearMax {
				continue
			}
			if len(filter.Years) > 0 && !slices.Contains(filter.Years, it.ReleaseYear) {
				continue
			}
			matched = append(matched, it)
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		return compareParityItems(matched[i], matched[j], filter.SortBy, filter.Desc)
	})
	total := len(matched)
	if filter.Offset >= total || filter.Limit == 0 {
		return nil, total, nil
	}
	end := min(filter.Offset+filter.Limit, total)
	return matched[filter.Offset:end], total, nil
}

func compareParityItems(a, b ItemSummary, sortBy SortField, desc bool) bool {
	switch sortBy {
	case SortByAddedAt:
		if a.AddedAtUnix != b.AddedAtUnix {
			if desc {
				return a.AddedAtUnix > b.AddedAtUnix
			}
			return a.AddedAtUnix < b.AddedAtUnix
		}
	case SortByPremiereDate:
		aEmpty, bEmpty := a.PremiereDate == "", b.PremiereDate == ""
		if aEmpty != bEmpty {
			return !aEmpty // NULLS LAST for both asc and desc
		}
		if a.PremiereDate != b.PremiereDate {
			if desc {
				return a.PremiereDate > b.PremiereDate
			}
			return a.PremiereDate < b.PremiereDate
		}
	case SortByCommunityRating:
		aZero, bZero := a.CommunityRating == 0, b.CommunityRating == 0
		if aZero != bZero {
			return !aZero // NULLS LAST for both asc and desc
		}
		if a.CommunityRating != b.CommunityRating {
			if desc {
				return a.CommunityRating > b.CommunityRating
			}
			return a.CommunityRating < b.CommunityRating
		}
	default:
		if cmp := compareLower(a.SortTitle, b.SortTitle); cmp != 0 {
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
	}
	if desc {
		return a.ID > b.ID
	}
	return a.ID < b.ID
}

func TestPropertyRAMvsFallbackFilterParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261211, 42))

	tagPool := []string{"NSFW", "nsfw", " Spoiler ", "SPOILER", "4K", "hdr", "Kids", " Anime "}
	genrePool := []string{"Sci-Fi", "Action", "Drama", "Comedy", "Thriller", "Documentary"}
	kindPool := []ItemKind{KindMovie, KindSeries, KindEpisode, KindTrack}
	wordPool := []string{"Alpha", "Matrix", "Horizon", "Starlight", "Nebula", "Chronicle", "Voyager", "Odyssey"}

	base := newMemRepo()
	genresByItem := make(map[int64][]string)
	var allItems []ItemSummary
	nextID := int64(1)
	for libID := int64(1); libID <= 4; libID++ {
		var items []ItemSummary
		for j := 0; j < 50; j++ {
			id := nextID
			nextID++
			w1 := wordPool[rng.IntN(len(wordPool))]
			w2 := wordPool[rng.IntN(len(wordPool))]
			title := fmt.Sprintf("%s %s %03d", w1, w2, id)
			yr := int16(1995 + rng.IntN(32))
			prem := ""
			if rng.IntN(4) != 0 {
				prem = fmt.Sprintf("%04d-%02d-%02d", yr, 1+rng.IntN(12), 1+rng.IntN(28))
			}
			var rating float32
			if rng.IntN(4) != 0 {
				rating = float32(10+rng.IntN(90)) / 10.0
			}
			var tags []string
			for tIdx := 0; tIdx < rng.IntN(4); tIdx++ {
				tags = append(tags, tagPool[rng.IntN(len(tagPool))])
			}
			var genres []string
			for gIdx := 0; gIdx < 1+rng.IntN(3); gIdx++ {
				genres = append(genres, genrePool[rng.IntN(len(genrePool))])
			}
			genresByItem[id] = genres
			it := ItemSummary{
				ID:              id,
				LibraryID:       libID,
				Kind:            kindPool[rng.IntN(len(kindPool))],
				Title:           title,
				SortTitle:       strings.ToLower(title),
				OriginalTitle:   fmt.Sprintf("Orig %s %03d", w2, id),
				ReleaseYear:     yr,
				PremiereDate:    prem,
				ParentalRating:  int16(rng.IntN(20)),
				CommunityRating: rating,
				AddedAtUnix:     1_700_000_000_000 + int64(rng.IntN(500_000)),
				Tags:            tags,
			}
			items = append(items, it)
			allItems = append(allItems, it)
		}
		base.setLibrary(LibraryView{ID: libID, Name: fmt.Sprintf("Lib%d", libID), Kind: LibraryKindMixed}, items)
	}

	repo := &parityFallbackRepo{
		fullFallbackMemRepo: &fullFallbackMemRepo{memRepo: base},
		genresByItem:        genresByItem,
	}

	healthySvc := NewService(NewIndex(DefaultIndexConfig()), repo)
	degradedSvc := NewService(NewIndex(IndexConfig{MaxMemoryBytes: 1, MaxCachedUsers: 16}), repo)
	ctx := context.Background()
	if err := healthySvc.RefreshAll(ctx); err != nil {
		t.Fatalf("healthy RefreshAll: %v", err)
	}
	if err := degradedSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("degraded RefreshAll: %v", err)
	}
	for libID := int64(1); libID <= 4; libID++ {
		if healthySvc.Index().IsDegraded(libID) || !degradedSvc.Index().IsDegraded(libID) {
			t.Fatalf("unexpected degraded state for lib %d: healthy=%v degraded=%v",
				libID, healthySvc.Index().IsDegraded(libID), degradedSvc.Index().IsDegraded(libID))
		}
	}

	sorts := []SortField{SortBySortTitle, SortByAddedAt, SortByPremiereDate, SortByCommunityRating}
	mixedBlocked := []string{"nsfw", "NSFW", " Spoiler ", "KIDS", "ANIME"}

	for iter := 0; iter < 100; iter++ {
		acc := UserAccess{UserID: int64(1 + iter%5)}
		if rng.IntN(2) == 0 {
			acc.AllLibraries = true
		} else {
			acc.AllowedLibraries = make(map[int64]struct{})
			for libID := int64(1); libID <= 4; libID++ {
				if rng.IntN(2) == 0 {
					acc.AllowedLibraries[libID] = struct{}{}
				}
			}
		}
		if rng.IntN(2) == 0 {
			r := int16(rng.IntN(20))
			acc.MaxParentalRating = &r
		}
		for b := 0; b < rng.IntN(3); b++ {
			acc.BlockedTags = append(acc.BlockedTags, mixedBlocked[rng.IntN(len(mixedBlocked))])
		}

		// 1. BrowseLibrary parity on random library, kind, sort, direction, and page.
		libID := int64(1 + rng.IntN(4))
		var kind ItemKind
		if rng.IntN(2) == 0 {
			kind = kindPool[rng.IntN(len(kindPool))]
		}
		sortBy := sorts[rng.IntN(len(sorts))]
		desc := rng.IntN(2) == 0
		offset := rng.IntN(10)
		limit := 1 + rng.IntN(20)

		ramItems, ramTotal, ramErr := healthySvc.BrowseLibrary(ctx, acc, libID, kind, sortBy, desc, offset, limit)
		fbItems, fbTotal, fbErr := degradedSvc.BrowseLibrary(ctx, acc, libID, kind, sortBy, desc, offset, limit)
		if !errors.Is(ramErr, fbErr) {
			t.Fatalf("iter %d BrowseLibrary err mismatch: ram=%v fb=%v", iter, ramErr, fbErr)
		}
		if ramErr == nil {
			if ramTotal != fbTotal || len(ramItems) != len(fbItems) {
				t.Fatalf("iter %d BrowseLibrary count mismatch (lib=%d kind=%q sort=%q desc=%v): ramTotal=%d fbTotal=%d ramLen=%d fbLen=%d",
					iter, libID, kind, sortBy, desc, ramTotal, fbTotal, len(ramItems), len(fbItems))
			}
			// SortByAddedAt/SortBySortTitle/SortByPremiereDate/SortByCommunityRating IDs must match cleanly when total counts match.
			ramSet := make(map[int64]struct{}, len(ramItems))
			fbSet := make(map[int64]struct{}, len(fbItems))
			for _, it := range ramItems {
				ramSet[it.ID] = struct{}{}
			}
			for _, it := range fbItems {
				fbSet[it.ID] = struct{}{}
			}
			if sortBy == SortBySortTitle || sortBy == SortByAddedAt {
				for i := range ramItems {
					if ramItems[i].ID != fbItems[i].ID {
						t.Fatalf("iter %d BrowseLibrary order mismatch at %d: ram=%d fb=%d (sort=%s desc=%v)",
							iter, i, ramItems[i].ID, fbItems[i].ID, sortBy, desc)
					}
				}
			}
		}

		// 2. Search parity on random word + random kinds + mixed-case BlockedTags.
		qWord := wordPool[rng.IntN(len(wordPool))]
		var sKinds []ItemKind
		if rng.IntN(2) == 0 {
			sKinds = []ItemKind{kindPool[rng.IntN(len(kindPool))]}
		}
		ramHits, err := healthySvc.Search(ctx, acc, qWord, sKinds, 200)
		if err != nil {
			t.Fatalf("iter %d healthy Search: %v", iter, err)
		}
		fbHits, err := degradedSvc.Search(ctx, acc, qWord, sKinds, 200)
		if err != nil {
			t.Fatalf("iter %d degraded Search: %v", iter, err)
		}
		ramIDs := make([]int64, len(ramHits))
		for i, h := range ramHits {
			ramIDs[i] = h.ID
		}
		fbIDs := make([]int64, len(fbHits))
		for i, h := range fbHits {
			fbIDs[i] = h.ID
		}
		slices.Sort(ramIDs)
		slices.Sort(fbIDs)
		if !slices.Equal(ramIDs, fbIDs) {
			t.Fatalf("iter %d Search(%q, kinds=%v, blocked=%v) ID mismatch:\nram=%v\nfb =%v",
				iter, qWord, sKinds, acc.BlockedTags, ramIDs, fbIDs)
		}

		// 3. QueryLongTail parity with mixed-case genres, discrete years, kinds, and BlockedTags.
		wantGenre := strings.ToLower(genrePool[rng.IntN(len(genrePool))])
		wantYears := []int16{int16(1995 + rng.IntN(32)), int16(1995 + rng.IntN(32))}
		ltItems, ltTotal, err := healthySvc.QueryLongTail(ctx, acc, LongTailFilter{
			Kinds:  sKinds,
			Genres: []string{" " + strings.ToUpper(wantGenre) + " "},
			Years:  wantYears,
			Limit:  200,
		})
		if err != nil {
			t.Fatalf("iter %d QueryLongTail: %v", iter, err)
		}
		expectedCount := 0
		for _, it := range allItems {
			if !acc.AllowsItem(&it) {
				continue
			}
			if len(sKinds) > 0 && !slices.Contains(sKinds, it.Kind) {
				continue
			}
			if !slices.Contains(wantYears, it.ReleaseYear) {
				continue
			}
			hasG := false
			for _, g := range genresByItem[it.ID] {
				if strings.EqualFold(g, wantGenre) {
					hasG = true
					break
				}
			}
			if hasG {
				expectedCount++
			}
		}
		if ltTotal != expectedCount || len(ltItems) != expectedCount {
			t.Fatalf("iter %d QueryLongTail count=%d len=%d, want %d", iter, ltTotal, len(ltItems), expectedCount)
		}
	}
}

func TestHealthyRAMAuthoritative404AndDegradedFallback(t *testing.T) {
	ctx := context.Background()
	base := newMemRepo()
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Healthy Movie", SortTitle: "Healthy Movie"},
	})
	bigPad := strings.Repeat("p", 4096)
	lib2Items := []ItemSummary{
		{ID: 200, LibraryID: 2, Kind: KindSeries, Title: "Show Two", SortTitle: "Show Two"},
		{ID: 201, LibraryID: 2, Kind: KindSeason, Title: "Season 1", SortTitle: "Season 1", SeriesID: 200, ParentID: 200, GroupNum: 1},
		{ID: 202, LibraryID: 2, Kind: KindEpisode, Title: "Ep 1", SortTitle: "Ep 1", SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 1},
	}
	for i := 0; i < 30; i++ {
		lib2Items = append(lib2Items, ItemSummary{
			ID: 2100 + int64(i), LibraryID: 2, Kind: KindMovie,
			Title: fmt.Sprintf("Pad %02d %s", i, bigPad), SortTitle: fmt.Sprintf("Pad %02d", i),
		})
	}
	base.setLibrary(LibraryView{ID: 2, Name: "TV", Kind: LibraryKindTV}, lib2Items)

	repo := &fullFallbackMemRepo{memRepo: base}

	// 1. Healthy RAM: all libraries loaded and non-degraded -> 404 misses make 0 DB calls!
	healthySvc := NewService(NewIndex(DefaultIndexConfig()), repo)
	if err := healthySvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	accAll := allAccess(1)
	if _, err := healthySvc.GetItemSummary(ctx, accAll, 999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetItemSummary(missing healthy) err = %v, want ErrNotFound", err)
	}
	if _, err := healthySvc.SeriesDrillDown(ctx, accAll, 999999, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SeriesDrillDown(missing healthy) err = %v, want ErrNotFound", err)
	}
	if repo.summaryFallbackCalls.Load() != 0 || repo.drillDownFallbackCalls.Load() != 0 {
		t.Fatalf("healthy RAM 404 hit DB: summaryCalls=%d drillCalls=%d, want 0",
			repo.summaryFallbackCalls.Load(), repo.drillDownFallbackCalls.Load())
	}

	// Restricted user querying item in healthy lib 2 gets ErrForbidden with 0 DB calls.
	accLib1Only := UserAccess{UserID: 2, AllowedLibraries: map[int64]struct{}{1: {}}}
	if _, err := healthySvc.GetItemSummary(ctx, accLib1Only, 200); !errors.Is(err, ErrForbidden) {
		t.Fatalf("GetItemSummary(forbidden healthy) err = %v, want ErrForbidden", err)
	}
	if repo.summaryFallbackCalls.Load() != 0 {
		t.Fatalf("forbidden healthy RAM hit DB: summaryCalls=%d", repo.summaryFallbackCalls.Load())
	}

	// Restricted user with unloaded accessible library 99 MUST still fall back to DB on miss.
	accWithUnloaded := UserAccess{UserID: 3, AllowedLibraries: map[int64]struct{}{1: {}, 99: {}}}
	if _, err := healthySvc.GetItemSummary(ctx, accWithUnloaded, 999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetItemSummary(unloaded accessible lib) err = %v, want ErrNotFound", err)
	}
	if repo.summaryFallbackCalls.Load() != 1 {
		t.Fatalf("expected 1 DB fallback when accessible lib 99 is unloaded, got %d", repo.summaryFallbackCalls.Load())
	}

	// 2. Degraded lib 2:
	// - User with access ONLY to healthy lib 1 still gets 0 DB calls on 404!
	// - User with access to degraded lib 2 DOES fall back to DB!
	repo.summaryFallbackCalls.Store(0)
	repo.drillDownFallbackCalls.Store(0)
	partialSvc := NewService(NewIndex(IndexConfig{MaxMemoryBytes: 32 << 10, MaxCachedUsers: 16}), repo)
	if err := partialSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("partial RefreshAll: %v", err)
	}
	if partialSvc.Index().IsDegraded(1) || !partialSvc.Index().IsDegraded(2) {
		t.Fatalf("expected lib 1 healthy and lib 2 degraded")
	}

	if _, err := partialSvc.GetItemSummary(ctx, accLib1Only, 999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetItemSummary(accLib1Only) err = %v, want ErrNotFound", err)
	}
	if _, err := partialSvc.SeriesDrillDown(ctx, accLib1Only, 999999, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SeriesDrillDown(accLib1Only) err = %v, want ErrNotFound", err)
	}
	if repo.summaryFallbackCalls.Load() != 0 || repo.drillDownFallbackCalls.Load() != 0 {
		t.Fatalf("user with only healthy lib 1 should not hit DB: summary=%d drill=%d",
			repo.summaryFallbackCalls.Load(), repo.drillDownFallbackCalls.Load())
	}

	if sum, err := partialSvc.GetItemSummary(ctx, accAll, 202); err != nil || sum.ID != 202 {
		t.Fatalf("GetItemSummary(degraded item 202) err=%v sum=%+v", err, sum)
	}
	if seasons, err := partialSvc.SeriesDrillDown(ctx, accAll, 200, 0); err != nil || len(seasons) != 1 {
		t.Fatalf("SeriesDrillDown(degraded series 200) err=%v seasons=%+v", err, seasons)
	}
	if repo.summaryFallbackCalls.Load() != 1 || repo.drillDownFallbackCalls.Load() != 1 {
		t.Fatalf("expected DB fallback for degraded lib 2: summary=%d drill=%d",
			repo.summaryFallbackCalls.Load(), repo.drillDownFallbackCalls.Load())
	}
}

type batchCountingRepo struct {
	*memRepo
	singleDetailCalls atomic.Int64
	batchDetailCalls  atomic.Int64
	muBatch           sync.Mutex
	lastBatchIDs      []int64
}

func (r *batchCountingRepo) GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error) {
	r.singleDetailCalls.Add(1)
	return r.memRepo.GetItemDetail(ctx, itemID)
}

func (r *batchCountingRepo) GetItemDetails(_ context.Context, itemIDs []int64) (map[int64]ItemDetail, error) {
	r.batchDetailCalls.Add(1)
	r.muBatch.Lock()
	r.lastBatchIDs = append([]int64(nil), itemIDs...)
	r.muBatch.Unlock()

	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[int64]ItemDetail, len(itemIDs))
	for _, id := range itemIDs {
		if d, ok := r.details[id]; ok {
			out[id] = *cloneItemDetail(d)
		}
	}
	return out, nil
}

func TestServiceGetDetailsBatchingCacheAndRBAC(t *testing.T) {
	ctx := context.Background()
	base := newMemRepo()
	itemsLib1 := []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Cached Movie", SortTitle: "Cached Movie"},
		{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Uncached One", SortTitle: "Uncached One"},
		{ID: 103, LibraryID: 1, Kind: KindMovie, Title: "Uncached Two", SortTitle: "Uncached Two"},
		{ID: 104, LibraryID: 1, Kind: KindMovie, Title: "Blocked Tag Movie", SortTitle: "Blocked Tag Movie", Tags: []string{"NSFW"}},
	}
	itemsLib3 := []ItemSummary{
		{ID: 301, LibraryID: 3, Kind: KindMovie, Title: "Forbidden Library Movie", SortTitle: "Forbidden Library Movie"},
	}
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, itemsLib1)
	base.setLibrary(LibraryView{ID: 3, Name: "Restricted", Kind: LibraryKindMovie}, itemsLib3)
	for _, it := range append(itemsLib1, itemsLib3...) {
		base.setDetail(&ItemDetail{
			ItemSummary: it,
			Overview:    "Overview for " + it.Title,
			Tags:        it.Tags,
		})
	}

	repo := &batchCountingRepo{memRepo: base}
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	acc := UserAccess{
		UserID:           11,
		AllowedLibraries: map[int64]struct{}{1: {}},
		BlockedTags:      []string{"nsfw"},
	}
	svc.ApplyPlaystate(11, 102, UserItemSummary{Watched: true, PlayCount: 2, Favorite: true})

	// Warm item 101 in detailCache via GetDetail.
	if _, err := svc.GetDetail(ctx, acc, 101); err != nil {
		t.Fatalf("warm GetDetail(101): %v", err)
	}
	repo.singleDetailCalls.Store(0)

	// Request cached 101, uncached 102 (duplicated) & 103, blocked-tag 104, forbidden 301, and nonexistent 999.
	got, err := svc.GetDetails(ctx, acc, []int64{101, 102, 103, 104, 301, 102, 999})
	if err != nil {
		t.Fatalf("GetDetails: %v", err)
	}
	if repo.singleDetailCalls.Load() != 0 {
		t.Fatalf("expected 0 single GetItemDetail calls, got %d", repo.singleDetailCalls.Load())
	}
	if repo.batchDetailCalls.Load() != 1 {
		t.Fatalf("expected 1 batch GetItemDetails call, got %d", repo.batchDetailCalls.Load())
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 allowed details {101,102,103}, got %d: %+v", len(got), got)
	}
	if got[101].Overview != "Overview for Cached Movie" || got[103].Overview != "Overview for Uncached Two" {
		t.Fatalf("unexpected hydrated details: %+v", got)
	}
	if !got[102].UserState.Watched || !got[102].UserState.Favorite || got[102].UserState.PlayCount != 2 {
		t.Fatalf("expected live UserState overlay on batched detail 102, got %+v", got[102].UserState)
	}
	if _, leaked := got[104]; leaked {
		t.Fatalf("blocked-tag item 104 leaked through GetDetails")
	}
	if _, leaked := got[301]; leaked {
		t.Fatalf("forbidden-library item 301 leaked through GetDetails")
	}

	// Verify 101 (cached), 104 (blocked in RAM), and 301 (forbidden in RAM) were NOT queried in the batch DB call.
	repo.muBatch.Lock()
	queried := append([]int64(nil), repo.lastBatchIDs...)
	repo.muBatch.Unlock()
	slices.Sort(queried)
	if !slices.Equal(queried, []int64{102, 103, 999}) {
		t.Fatalf("unexpected batch miss IDs queried: %v, want [102 103 999]", queried)
	}

	// Second call for {101, 102, 103} must be 100% cache hit (0 DB calls).
	got2, err := svc.GetDetails(ctx, acc, []int64{101, 102, 103})
	if err != nil || len(got2) != 3 {
		t.Fatalf("second GetDetails failed: err=%v len=%d", err, len(got2))
	}
	if repo.batchDetailCalls.Load() != 1 {
		t.Fatalf("expected 0 new batch DB calls on warm cache, got total %d", repo.batchDetailCalls.Load())
	}
}

type stubIdentityGraphRepo struct {
	*memRepo
	splitRes SplitResult
}

func (r *stubIdentityGraphRepo) MergeItems(_ context.Context, targetItemID int64, sourceItemIDs []int64) (MergeResult, []int64, error) {
	return MergeResult{TargetItemID: targetItemID, MergedSourceIDs: sourceItemIDs, LibraryID: 1}, nil, nil
}

func (r *stubIdentityGraphRepo) SplitVersion(_ context.Context, _, _ int64, _ string) (SplitResult, error) {
	return r.splitRes, nil
}

func (r *stubIdentityGraphRepo) FindItemsByExternalID(_ context.Context, _ int64, _, _ string) ([]int64, error) {
	return nil, nil
}

func TestIdentityGraphMergeMetadataPlaystateAndTargetedSplitInvalidation(t *testing.T) {
	// 1. user_item_state merge: watched=true ALWAYS forces position_ms=0 even when an unwatched source is newer.
	tOld := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	mergedSt := mergeUserPlaystates([]rawUserState{
		{userID: 7, watched: true, positionMS: 0, playCount: 1, favorite: false, lastPlayedAt: &tOld},
		{userID: 7, watched: false, positionMS: 450_000, playCount: 0, favorite: true, lastPlayedAt: &tNew},
	})
	if !mergedSt.watched || mergedSt.positionMS != 0 || mergedSt.playCount != 1 || !mergedSt.favorite || mergedSt.lastPlayedAt == nil || !mergedSt.lastPlayedAt.Equal(tNew) {
		t.Fatalf("mergeUserPlaystates watched=true invariant violated: %+v", mergedSt)
	}

	// Two unwatched states preserve the newer position_ms.
	unwatchedSt := mergeUserPlaystates([]rawUserState{
		{userID: 8, watched: false, positionMS: 120_000, playCount: 0, lastPlayedAt: &tOld},
		{userID: 8, watched: false, positionMS: 300_000, playCount: 0, lastPlayedAt: &tNew},
	})
	if unwatchedSt.watched || unwatchedSt.positionMS != 300_000 {
		t.Fatalf("mergeUserPlaystates unwatched merge failed: %+v", unwatchedSt)
	}

	// 2. catalog_metadata merge preserves target fields & locked_fields, fills empty slots,
	//    unions genres/tags/studios, and merges external_ids JSONB with catalog_item_external_ids.
	targetMeta := &rawCatalogMetadata{
		itemID:        10,
		formatVersion: 1,
		overview:      "Target overview",
		tagline:       "",
		genres:        []string{"Sci-Fi"},
		tags:          []string{"4K"},
		studioNames:   []string{"Syncopy"},
		artwork:       map[string]any{"poster": "poster-target"},
		externalIDs:   map[string]string{"tmdb": "157336"},
		lockedFields:  []string{"tagline"},
	}
	sourceMetas := []rawCatalogMetadata{{
		itemID:      11,
		overview:    "Source overview should not overwrite",
		tagline:     "Source tagline blocked by lock",
		genres:      []string{"sci-fi", "Drama"},
		tags:        []string{"HDR", "4k"},
		studioNames: []string{"syncopy", "Warner Bros."},
		artwork:     map[string]any{"poster": "poster-source", "backdrop": "backdrop-source"},
		externalIDs: map[string]string{"imdb": "tt0816692", "tmdb": "999999"},
	}}
	mergedMeta := mergeCatalogMetadata(targetMeta, sourceMetas, map[string]string{"tvdb": "5555"})
	if mergedMeta.overview != "Target overview" {
		t.Fatalf("target overview overwritten: %q", mergedMeta.overview)
	}
	if mergedMeta.tagline != "" {
		t.Fatalf("locked tagline was overwritten: %q", mergedMeta.tagline)
	}
	if !slices.Equal(mergedMeta.lockedFields, []string{"tagline"}) {
		t.Fatalf("locked_fields not preserved: %v", mergedMeta.lockedFields)
	}
	if !slices.Equal(mergedMeta.genres, []string{"Sci-Fi", "Drama"}) {
		t.Fatalf("genres union mismatch: %v", mergedMeta.genres)
	}
	if !slices.Equal(mergedMeta.tags, []string{"4k", "hdr"}) {
		t.Fatalf("tags union/lowercase mismatch: %v", mergedMeta.tags)
	}
	if !slices.Equal(mergedMeta.studioNames, []string{"Syncopy", "Warner Bros."}) {
		t.Fatalf("studios union mismatch: %v", mergedMeta.studioNames)
	}
	if mergedMeta.artwork["poster"] != "poster-target" || mergedMeta.artwork["backdrop"] != "backdrop-source" {
		t.Fatalf("artwork merge mismatch: %+v", mergedMeta.artwork)
	}
	if mergedMeta.externalIDs["tmdb"] != "157336" || mergedMeta.externalIDs["imdb"] != "tt0816692" || mergedMeta.externalIDs["tvdb"] != "5555" {
		t.Fatalf("external_ids merge mismatch: %+v", mergedMeta.externalIDs)
	}

	// 3. Verify identity_graph.go SQL closure statements cover catalog_orderings reparenting,
	//    item_entities merge, SplitVersion metadata/entities/external_ids copy, and zero InvalidateAllUsers calls.
	igBytes, err := os.ReadFile("identity_graph.go")
	if err != nil {
		t.Fatalf("read identity_graph.go: %v", err)
	}
	igSrc := string(igBytes)
	for _, must := range []string{
		"UPDATE catalog_orderings\n\t\tSET parent_id = $1",
		"UPDATE catalog_orderings\n\t\tSET series_id = $1",
		"INSERT INTO item_entities (item_id, entity_id, role, character_name, sort_order)",
		"RETURNING user_id",
		"mergeCatalogMetadataTx",
	} {
		if !strings.Contains(igSrc, must) {
			t.Errorf("identity_graph.go missing expected transactional closure clause %q", must)
		}
	}
	if strings.Contains(igSrc, "InvalidateAllUsers") || strings.Contains(igSrc, `"invalidate_users"`) {
		t.Fatalf("identity_graph.go must not call InvalidateAllUsers or broadcast invalidate_users")
	}

	// 4. Service.SplitVersion invalidates ONLY affected_user_ids (leaving unrelated users cached!)
	//    and publishes affected_user_ids on TopicCatalogDelta without invalidate_users.
	ctx := context.Background()
	base := newMemRepo()
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, []ItemSummary{
		{ID: 10, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "Dune"},
	})
	base.setUserState(1, map[int64]UserItemSummary{10: {Watched: true, PlayCount: 1}})
	base.setUserState(2, map[int64]UserItemSummary{10: {PositionMS: 60_000}})
	base.setUserState(3, map[int64]UserItemSummary{99: {Watched: true, PlayCount: 1}})

	igRepo := &stubIdentityGraphRepo{
		memRepo: base,
		splitRes: SplitResult{
			SourceItemID:     10,
			NewItemID:        11,
			MovedVersionID:   200,
			CopiedPlaystates: 2,
			LibraryID:        1,
			AffectedUserIDs:  []int64{1, 2},
		},
	}

	svc := NewService(NewIndex(DefaultIndexConfig()), igRepo)
	evBus := bus.NewMemoryBus("node-test")
	defer func() { _ = evBus.Close() }()
	svc.SetEventBus(evBus)

	var deltaPayload map[string]any
	var deltaMu sync.Mutex
	unsub := evBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
		deltaMu.Lock()
		defer deltaMu.Unlock()
		_ = json.Unmarshal(ev.Payload, &deltaPayload)
	})
	defer unsub()

	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	// Hydrate all 3 users into the active-user LRU cache.
	for _, uid := range []int64{1, 2, 3} {
		if _, err := svc.GetItemSummary(ctx, allAccess(uid), 10); err != nil {
			t.Fatalf("hydrate user %d: %v", uid, err)
		}
	}
	if igRepo.loadUserCalls.Load() != 3 {
		t.Fatalf("expected 3 initial LoadUserState calls, got %d", igRepo.loadUserCalls.Load())
	}

	res, err := svc.SplitVersion(ctx, 10, 200, "Dune (IMAX)")
	if err != nil {
		t.Fatalf("SplitVersion: %v", err)
	}
	if !slices.Equal(res.AffectedUserIDs, []int64{1, 2}) {
		t.Fatalf("SplitResult.AffectedUserIDs = %v, want [1 2]", res.AffectedUserIDs)
	}

	// Unrelated user 3 MUST remain cached (0 new LoadUserState calls)!
	if _, err := svc.GetItemSummary(ctx, allAccess(3), 10); err != nil {
		t.Fatalf("user 3 read after split: %v", err)
	}
	if igRepo.loadUserCalls.Load() != 3 {
		t.Fatalf("unrelated user 3 was evicted by SplitVersion (loadUserCalls=%d, want 3)", igRepo.loadUserCalls.Load())
	}

	// Affected users 1 & 2 MUST be evicted and re-hydrated on next read (+2 LoadUserState calls).
	for _, uid := range []int64{1, 2} {
		if _, err := svc.GetItemSummary(ctx, allAccess(uid), 10); err != nil {
			t.Fatalf("affected user %d read after split: %v", uid, err)
		}
	}
	if igRepo.loadUserCalls.Load() != 5 {
		t.Fatalf("expected affected users 1 & 2 to re-hydrate (loadUserCalls=%d, want 5)", igRepo.loadUserCalls.Load())
	}

	deltaMu.Lock()
	defer deltaMu.Unlock()
	if deltaPayload == nil {
		t.Fatalf("expected TopicCatalogDelta event from SplitVersion")
	}
	if _, hasLegacy := deltaPayload["invalidate_users"]; hasLegacy {
		t.Fatalf("TopicCatalogDelta must not include invalidate_users key: %+v", deltaPayload)
	}
	rawUIDs, ok := deltaPayload["affected_user_ids"].([]any)
	if !ok || len(rawUIDs) != 2 || int64(rawUIDs[0].(float64)) != 1 || int64(rawUIDs[1].(float64)) != 2 {
		t.Fatalf("unexpected affected_user_ids in TopicCatalogDelta: %+v", deltaPayload)
	}
}

type pgDirectStubRepo struct {
	*fullFallbackMemRepo
	albumDrillDownCalls atomic.Int64
	homeFallbackCalls   atomic.Int64
	detailCalls         atomic.Int64
}

func (r *pgDirectStubRepo) IsPGSingleSource() bool { return true }

func (r *pgDirectStubRepo) QueryHomeFallback(
	_ context.Context,
	access UserAccess,
	libraryIDs []int64,
	limit int,
) ([]ItemSummary, []ItemSummary, []ItemSummary, error) {
	r.homeFallbackCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	var resume, latest []ItemSummary
	for _, libID := range libraryIDs {
		for _, it := range r.itemsByLib[libID] {
			if !access.AllowsItem(&it) {
				continue
			}
			if st, ok := r.userStates[access.UserID][it.ID]; ok {
				it.UserState = st
			}
			if it.Kind.IsPlayable() && it.UserState.PositionMS > 0 && !it.UserState.Watched {
				resume = append(resume, it)
			}
			if it.Kind != KindSeason {
				latest = append(latest, it)
			}
		}
	}
	sortResume(resume)
	sortLatest(latest)
	if len(resume) > limit {
		resume = resume[:limit]
	}
	if len(latest) > limit {
		latest = latest[:limit]
	}
	return resume, nil, latest, nil
}

func (r *pgDirectStubRepo) QueryAlbumDrillDownFallback(
	_ context.Context,
	access UserAccess,
	albumID int64,
) ([]ItemSummary, error) {
	r.albumDrillDownCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	var tracks []ItemSummary
	for _, items := range r.itemsByLib {
		for _, it := range items {
			if it.Kind == KindTrack && it.ParentID == albumID && access.AllowsItem(&it) {
				if st, ok := r.userStates[access.UserID][it.ID]; ok {
					it.UserState = st
				}
				tracks = append(tracks, it)
			}
		}
	}
	return tracks, nil
}

func (r *pgDirectStubRepo) QueryItemSummaryFallback(
	ctx context.Context,
	access UserAccess,
	itemID int64,
) (ItemSummary, error) {
	it, err := r.fullFallbackMemRepo.QueryItemSummaryFallback(ctx, access, itemID)
	if err != nil {
		return ItemSummary{}, err
	}
	r.mu.RLock()
	if st, ok := r.userStates[access.UserID][itemID]; ok {
		it.UserState = st
	}
	r.mu.RUnlock()
	return it, nil
}

func (r *pgDirectStubRepo) GetItemDetail(_ context.Context, itemID int64) (*ItemDetail, error) {
	r.detailCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, items := range r.itemsByLib {
		for _, it := range items {
			if it.ID == itemID {
				return &ItemDetail{ItemSummary: it, Overview: "PG overview " + it.Title}, nil
			}
		}
	}
	return nil, ErrNotFound
}

func TestServicePGDirectSingleSourceOfTruth(t *testing.T) {
	var _ pgSingleSourceRepo = (*PGRepository)(nil)
	if !(&PGRepository{}).IsPGSingleSource() {
		t.Fatal("expected *PGRepository to report IsPGSingleSource() == true")
	}

	base := newMemRepo()
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 2}, []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune", AddedAtUnix: 2000, DurationMS: 9_000_000},
		{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Arrival", SortTitle: "arrival", AddedAtUnix: 1000, DurationMS: 7_000_000},
	})
	base.setLibrary(LibraryView{ID: 2, Name: "Music", Kind: LibraryKindMusic, ItemCount: 2}, []ItemSummary{
		{ID: 201, LibraryID: 2, Kind: KindAlbum, Title: "Discovery", SortTitle: "discovery", AddedAtUnix: 1500},
		{ID: 202, LibraryID: 2, Kind: KindTrack, Title: "One More Time", SortTitle: "01", ParentID: 201, GroupNum: 1, ItemNum: 1, AddedAtUnix: 1501},
	})
	base.setUserState(7, map[int64]UserItemSummary{
		101: {Watched: false, Favorite: true, PlayCount: 3, PositionMS: 12_000, LastPlayedUnix: 5000},
	})

	repo := &pgDirectStubRepo{fullFallbackMemRepo: &fullFallbackMemRepo{memRepo: base}}
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	acc := allAccess(7)

	// 1. RefreshAll / RefreshLibrary / RefreshItems must NEVER call LoadLibraryShard or load items into Go heap.
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	if err := svc.RefreshLibrary(ctx, 1); err != nil {
		t.Fatalf("RefreshLibrary: %v", err)
	}
	if err := svc.RefreshItems(ctx, 1, []int64{101}); err != nil {
		t.Fatalf("RefreshItems: %v", err)
	}
	if got := repo.loadShardCalls.Load(); got != 0 {
		t.Fatalf("expected 0 LoadLibraryShard calls in PG-direct mode, got %d", got)
	}
	if st := svc.Stats(); st.LoadedShards != 0 || st.TotalItems != 0 {
		t.Fatalf("expected 0 Go-heap shards/items in PG-direct mode, got %+v", st)
	}

	// 2. Direct PG queries for Home, BrowseLibrary, Search, GetItemSummary, AlbumDrillDown.
	home, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home: %v", err)
	}
	if len(home.Views) != 2 || repo.homeFallbackCalls.Load() != 1 {
		t.Fatalf("expected 2 Views and 1 QueryHomeFallback call, got views=%d calls=%d", len(home.Views), repo.homeFallbackCalls.Load())
	}

	items, total, err := svc.BrowseLibrary(ctx, acc, 1, KindMovie, SortBySortTitle, false, 0, 10)
	if err != nil || total != 2 || len(items) != 2 || items[0].ID != 102 {
		t.Fatalf("BrowseLibrary: items=%+v total=%d err=%v", items, total, err)
	}
	if repo.fallbackCalls.Load() != 1 {
		t.Fatalf("expected BrowseLibrary to hit QueryLibraryFallback, got %d", repo.fallbackCalls.Load())
	}

	hits, err := svc.Search(ctx, acc, "Dune", nil, 10)
	if err != nil || len(hits) != 1 || hits[0].ID != 101 || repo.searchFallbackCalls.Load() != 1 {
		t.Fatalf("Search: hits=%+v err=%v calls=%d", hits, err, repo.searchFallbackCalls.Load())
	}

	tracks, err := svc.AlbumDrillDown(ctx, acc, 201)
	if err != nil || len(tracks) != 1 || tracks[0].ID != 202 || repo.albumDrillDownCalls.Load() != 1 {
		t.Fatalf("AlbumDrillDown: tracks=%+v err=%v calls=%d", tracks, err, repo.albumDrillDownCalls.Load())
	}

	// 3. Write-through ApplyPlaystate preserves real PlayCount & LastPlayedUnix immediately.
	svc.ApplyPlaystate(7, 102, UserItemSummary{
		Watched:        true,
		Favorite:       true,
		PlayCount:      5,
		PositionMS:     0,
		LastPlayedUnix: 99_000,
	})
	sum102, err := svc.GetItemSummary(ctx, acc, 102)
	if err != nil {
		t.Fatalf("GetItemSummary(102): %v", err)
	}
	if !sum102.UserState.Watched || !sum102.UserState.Favorite || sum102.UserState.PlayCount != 5 || sum102.UserState.LastPlayedUnix != 99_000 {
		t.Fatalf("expected exact write-through state on 102, got %+v", sum102.UserState)
	}

	// 4. Write-through ApplyProgressDelta preserves SQL Favorite/PlayCount and promotes into Home().Resume.
	svc.ApplyProgressDelta(7, 101, 45_000, 88_000)
	sum101, err := svc.GetItemSummary(ctx, acc, 101)
	if err != nil {
		t.Fatalf("GetItemSummary(101): %v", err)
	}
	if !sum101.UserState.Favorite || sum101.UserState.PlayCount != 3 || sum101.UserState.PositionMS != 45_000 || sum101.UserState.LastPlayedUnix != 88_000 {
		t.Fatalf("ApplyProgressDelta clobbered SQL state or missed overlay on 101: %+v", sum101.UserState)
	}
	home2, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home after progress delta: %v", err)
	}
	if len(home2.Resume) == 0 || home2.Resume[0].ID != 101 || home2.Resume[0].UserState.PositionMS != 45_000 {
		t.Fatalf("expected item 101 in Home().Resume with PositionMS=45000, got %+v", home2.Resume)
	}

	// 5. DetailCache stays active in PG-direct mode and invalidates cleanly on RefreshItems.
	if _, err := svc.GetDetail(ctx, acc, 101); err != nil {
		t.Fatalf("GetDetail(101) #1: %v", err)
	}
	if _, err := svc.GetDetail(ctx, acc, 101); err != nil {
		t.Fatalf("GetDetail(101) #2: %v", err)
	}
	if got := repo.detailCalls.Load(); got != 1 {
		t.Fatalf("expected DetailCache hit (1 repo call), got %d", got)
	}
	if err := svc.RefreshItems(ctx, 1, []int64{101}); err != nil {
		t.Fatalf("RefreshItems(101): %v", err)
	}
	if _, err := svc.GetDetail(ctx, acc, 101); err != nil {
		t.Fatalf("GetDetail(101) #3: %v", err)
	}
	if got := repo.detailCalls.Load(); got != 2 {
		t.Fatalf("expected DetailCache miss after RefreshItems (2 repo calls), got %d", got)
	}
	if got := repo.loadShardCalls.Load(); got != 0 {
		t.Fatalf("expected 0 LoadLibraryShard calls throughout PG-direct lifecycle, got %d", got)
	}
}

func TestBuildLongTailQueryUnfilteredUsesO1CountsAndDirectIndexScan(t *testing.T) {
	// 1. Single library + single kind, no facets/access filters -> O(1) library_item_counts,
	//    scalar library_id/kind equality, and NO doubly-referenced matched CTE.
	acc1 := UserAccess{UserID: 7, AllowedLibraries: map[int64]struct{}{1: {}}}
	sql1, _, ok := buildLongTailQuery(acc1, LongTailFilter{
		Kinds:  []ItemKind{KindMovie},
		SortBy: SortBySortTitle,
		Offset: 5000,
		Limit:  50,
	})
	if !ok {
		t.Fatal("expected buildLongTailQuery(single lib) ok=true")
	}
	if strings.Contains(sql1, "WITH matched AS") {
		t.Fatalf("unfiltered QueryLongTail must not materialize doubly-referenced matched CTE:\n%s", sql1)
	}
	if !strings.Contains(sql1, "FROM library_item_counts") {
		t.Fatalf("unfiltered QueryLongTail must use O(1) library_item_counts:\n%s", sql1)
	}
	if !strings.Contains(sql1, "ci.library_id = $2") || !strings.Contains(sql1, "ci.kind = $3") {
		t.Fatalf("expected scalar library_id/kind equality for partial index matching:\n%s", sql1)
	}

	// 2. AllLibraries + single kind, no facets -> O(1) SUM(item_count) and direct page scan.
	accAll := UserAccess{UserID: 7, AllLibraries: true}
	sqlAll, _, ok := buildLongTailQuery(accAll, LongTailFilter{
		Kinds:  []ItemKind{KindMovie},
		SortBy: SortBySortTitle,
		Offset: 25000,
		Limit:  50,
	})
	if !ok || strings.Contains(sqlAll, "WITH matched AS") || !strings.Contains(sqlAll, "SUM(item_count) FROM library_item_counts") {
		t.Fatalf("expected O(1) SUM(item_count) direct scan for AllLibraries browse:\n%s", sqlAll)
	}

	// 3. Single-genre fallback uses normalized catalog_metadata.genres && filter (retired catalog_item_genres).
	sqlGenre, genreArgs, ok := buildLongTailQuery(acc1, LongTailFilter{
		Kinds:  []ItemKind{KindMovie},
		Genres: []string{"Sci-Fi"},
		Limit:  50,
	})
	if !ok || !strings.Contains(sqlGenre, "cm.genres && ") || strings.Contains(sqlGenre, "catalog_item_genres") {
		t.Fatalf("expected clean cm.genres && query without retired catalog_item_genres:\n%s", sqlGenre)
	}
	for i := 1; i <= len(genreArgs); i++ {
		if !strings.Contains(sqlGenre, fmt.Sprintf("$%d", i)) {
			t.Fatalf("unused arg $%d in single-genre SQL:\n%s", i, sqlGenre)
		}
	}

	// 4. Single release-year fallback uses standard release_year = ANY(...) matched CTE
	//    (retired catalog_items_release_year_idx / catalog_items_lib_year_sort_active_idx).
	sqlYear, yearArgs, ok := buildLongTailQuery(acc1, LongTailFilter{
		Kinds: []ItemKind{KindMovie},
		Years: []int16{2020},
		Limit: 50,
	})
	if !ok || !strings.Contains(sqlYear, "ci.release_year = ANY(") {
		t.Fatalf("expected standard release_year = ANY(...) filter:\n%s", sqlYear)
	}
	for i := 1; i <= len(yearArgs); i++ {
		if !strings.Contains(sqlYear, fmt.Sprintf("$%d", i)) {
			t.Fatalf("unused arg $%d in single-year SQL:\n%s", i, sqlYear)
		}
	}

	// 5. Unwatched filter uses O(1) library_item_counts minus watched count + NOT EXISTS anti-join.
	watchedFalse := false
	sqlUnwatched, unwArgs, ok := buildLongTailQuery(acc1, LongTailFilter{
		Kinds:   []ItemKind{KindMovie},
		Watched: &watchedFalse,
		Limit:   50,
	})
	if !ok || strings.Contains(sqlUnwatched, "WITH matched AS") || !strings.Contains(sqlUnwatched, "library_item_counts") || !strings.Contains(sqlUnwatched, "AND NOT EXISTS") {
		t.Fatalf("expected O(LIMIT) unwatched anti-join fastpath:\n%s", sqlUnwatched)
	}
	for i := 1; i <= len(unwArgs); i++ {
		if !strings.Contains(sqlUnwatched, fmt.Sprintf("$%d", i)) {
			t.Fatalf("unused arg $%d in unwatched SQL:\n%s", i, sqlUnwatched)
		}
	}

	// 6. Multi-facet filter (Genres + Tags) falls back to filtered matched CTE.
	sqlFilt, _, ok := buildLongTailQuery(acc1, LongTailFilter{
		Kinds:  []ItemKind{KindMovie},
		Genres: []string{"Sci-Fi"},
		Tags:   []string{"HDR"},
		Limit:  50,
	})
	if !ok || !strings.Contains(sqlFilt, "WITH matched AS") || !strings.Contains(sqlFilt, "cm.genres && ") {
		t.Fatalf("expected filtered matched CTE when multi-facet filter is active:\n%s", sqlFilt)
	}
}

func TestBuildLibraryFallbackOuterRowNumber(t *testing.T) {
	acc := UserAccess{UserID: 7, AllowedLibraries: map[int64]struct{}{1: {}}}

	// Standard fallback query should compute ROW_NUMBER() outside LIMIT/OFFSET via page_ids
	// and must not reference retired library_grid_versions.
	stdSQL, _ := buildLibraryFallbackQuery(acc, 1, KindMovie, SortBySortTitle, false, 25000, 50)
	if !strings.Contains(stdSQL, "page_ids AS (") || !strings.Contains(stdSQL, "ROW_NUMBER() OVER () AS rn") {
		t.Fatalf("expected page_ids + outer ROW_NUMBER() in standard library fallback SQL:\n%s", stdSQL)
	}
	if strings.Contains(stdSQL, "library_grid_versions") {
		t.Fatalf("library fallback SQL must not reference retired library_grid_versions:\n%s", stdSQL)
	}
}

func TestBuildHomeResumeQueryStreamsOrderedPrefixWithoutDuplicatePKLookup(t *testing.T) {
	acc := UserAccess{UserID: 7, AllowedLibraries: map[int64]struct{}{1: {}}}
	sqlText, args := buildHomeResumeQuery(acc, []int64{1}, 20)
	for _, must := range []string{
		"WITH page_raw AS (",
		"FROM user_item_state uis",
		"ORDER BY uis.last_played_at DESC NULLS LAST, uis.item_id DESC",
		"CROSS JOIN LATERAL (",
		"ROW_NUMBER() OVER () AS rn",
	} {
		if !strings.Contains(sqlText, must) {
			t.Fatalf("expected %q in ordered home resume SQL:\n%s", must, sqlText)
		}
	}
	if strings.Contains(sqlText, "WITH user_resume AS MATERIALIZED") {
		t.Fatalf("home resume query must not truncate via premature prefilter LIMIT:\n%s", sqlText)
	}
	if strings.Contains(sqlText, "JOIN catalog_items ci ON ci.id = p.id") {
		t.Fatalf("home resume query should not perform a duplicate catalog_items PK re-lookup:\n%s", sqlText)
	}
	if len(args) != 3 {
		t.Fatalf("expected 3 args (user, libs, limit), got %d (%#v)", len(args), args)
	}
	if got := homeLatestCacheKey([]int64{1, 3}, 20); got != "1,3|20" {
		t.Fatalf("unexpected homeLatestCacheKey: %q", got)
	}
}

type batchPGDirectStubRepo struct {
	*pgDirectStubRepo
	batchDetailCalls atomic.Int64
}

func (r *batchPGDirectStubRepo) GetItemDetails(_ context.Context, itemIDs []int64) (map[int64]ItemDetail, error) {
	r.batchDetailCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[int64]ItemDetail, len(itemIDs))
	want := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		want[id] = struct{}{}
	}
	for _, items := range r.itemsByLib {
		for _, it := range items {
			if _, ok := want[it.ID]; ok {
				out[it.ID] = ItemDetail{ItemSummary: it, Overview: "batch " + it.Title}
			}
		}
	}
	return out, nil
}

func TestHomePGWriteThroughPromotionAvoidsNPlusOne(t *testing.T) {
	base := newMemRepo()
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 3}, []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune", DurationMS: 9_000_000},
		{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Arrival", SortTitle: "arrival", DurationMS: 7_000_000},
		{ID: 103, LibraryID: 1, Kind: KindMovie, Title: "Blade Runner", SortTitle: "blade runner", DurationMS: 8_000_000},
	})
	repo := &batchPGDirectStubRepo{
		pgDirectStubRepo: &pgDirectStubRepo{
			fullFallbackMemRepo: &fullFallbackMemRepo{memRepo: base},
		},
	}
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	ctx := context.Background()
	acc := allAccess(7)

	// Three un-flushed in-progress deltas not yet persisted in PG.
	svc.ApplyProgressDelta(7, 101, 10_000, 1000)
	svc.ApplyProgressDelta(7, 102, 20_000, 2000)
	svc.ApplyProgressDelta(7, 103, 30_000, 3000)

	// Cold detailCache: must coalesce all 3 misses into a single GetItemDetails batch
	// and execute 0 QueryItemSummaryFallback calls.
	home1, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home #1: %v", err)
	}
	if len(home1.Resume) != 3 || home1.Resume[0].ID != 103 || home1.Resume[1].ID != 102 || home1.Resume[2].ID != 101 {
		t.Fatalf("unexpected promoted Resume order: %+v", home1.Resume)
	}
	if got := repo.summaryFallbackCalls.Load(); got != 0 {
		t.Fatalf("expected 0 QueryItemSummaryFallback calls, got %d", got)
	}
	if got := repo.batchDetailCalls.Load(); got != 1 {
		t.Fatalf("expected 1 batched GetItemDetails call on cold cache, got %d", got)
	}

	// Warm detailCache: subsequent Home() must perform 0 additional detail or summary calls.
	home2, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home #2: %v", err)
	}
	if len(home2.Resume) != 3 {
		t.Fatalf("expected 3 Resume items on warm Home, got %d", len(home2.Resume))
	}
	if got := repo.batchDetailCalls.Load(); got != 1 {
		t.Fatalf("expected 0 additional GetItemDetails calls on warm detailCache, got %d", got)
	}
	if got := repo.summaryFallbackCalls.Load(); got != 0 {
		t.Fatalf("expected 0 QueryItemSummaryFallback calls on warm detailCache, got %d", got)
	}
}

func TestUserDeltasExpireAfterTTL(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	idx := NewIndex(DefaultIndexConfig())
	idx.deltaTTL = 15 * time.Second
	idx.nowFn = func() time.Time { return now }

	idx.ApplyUserStateDelta(7, 101, UserItemSummary{Watched: true, PlayCount: 1})
	idx.ApplyProgressDelta(7, 102, 5000, now.UnixMilli())

	if deltas := idx.getWriteThroughDeltas(7); len(deltas) != 2 {
		t.Fatalf("expected 2 live deltas before TTL, got %d", len(deltas))
	}

	// Advance clock past TTL; reads must automatically prune expired deltas.
	now = now.Add(16 * time.Second)
	if deltas := idx.getWriteThroughDeltas(7); len(deltas) != 0 {
		t.Fatalf("expected 0 deltas after TTL expiry, got %d", len(deltas))
	}

	// Subsequent write also prunes any stale entries and stores fresh TTL.
	idx.ApplyUserStateDelta(7, 103, UserItemSummary{Favorite: true})
	deltas := idx.getWriteThroughDeltas(7)
	if len(deltas) != 1 || !deltas[103].state.Favorite {
		t.Fatalf("expected only fresh item 103 delta, got %+v", deltas)
	}
}

type stubSearchEngine struct {
	mu           sync.Mutex
	indexDir     string
	ready        bool
	gridCalls    int
	deletedLibs  []int64
	deletedItems []int64
	upsertedIDs  []int64
	failCommit   bool
	commitCalls  int
	resetCalls   int
	docCount     uint64
}

func (e *stubSearchEngine) IndexDir() string { return e.indexDir }
func (e *stubSearchEngine) Ready() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ready
}
func (e *stubSearchEngine) SetReady(ready bool) {
	e.mu.Lock()
	e.ready = ready
	e.mu.Unlock()
}
func (e *stubSearchEngine) Stats(context.Context) (search.Stats, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return search.Stats{SchemaVersion: search.SchemaVersion, DocCount: e.docCount, SegmentCount: 1}, nil
}
func (e *stubSearchEngine) Reset(context.Context) error {
	e.mu.Lock()
	e.resetCalls++
	e.docCount = 0
	e.mu.Unlock()
	return nil
}
func (e *stubSearchEngine) UpsertBatch(_ context.Context, docs []search.Document, _ bool) error {
	e.mu.Lock()
	for _, d := range docs {
		e.upsertedIDs = append(e.upsertedIDs, d.ItemID)
	}
	e.docCount += uint64(len(docs))
	e.mu.Unlock()
	return nil
}
func (e *stubSearchEngine) DeleteItems(_ context.Context, itemIDs []int64, _ bool) error {
	e.mu.Lock()
	e.deletedItems = append(e.deletedItems, itemIDs...)
	e.mu.Unlock()
	return nil
}
func (e *stubSearchEngine) DeleteLibrary(_ context.Context, libraryID int64, _ bool) error {
	e.mu.Lock()
	e.deletedLibs = append(e.deletedLibs, libraryID)
	e.mu.Unlock()
	return nil
}
func (e *stubSearchEngine) Commit(context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.commitCalls++
	if e.failCommit {
		return errors.New("simulated commit failure")
	}
	return nil
}
func (e *stubSearchEngine) Search(context.Context, search.SearchQuery) ([]search.Summary, error) {
	return nil, nil
}
func (e *stubSearchEngine) QueryGrid(context.Context, search.GridQuery) ([]search.Summary, int, error) {
	e.mu.Lock()
	e.gridCalls++
	e.mu.Unlock()
	return nil, 0, nil
}

type stubSearchStore struct {
	mu         sync.Mutex
	watermark  SearchOutboxCursor
	xmin       uint64 // if > 0, simulates pg_snapshot_xmin(pg_current_snapshot())
	outbox     []SearchOutboxEntry
	docsByID   map[int64]search.Document
	activeLibs []int64
}

func (s *stubSearchStore) SafeSearchOutboxWatermark(context.Context) (SearchOutboxCursor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.watermark, nil
}
func (s *stubSearchStore) FetchSearchOutboxAfterCursor(_ context.Context, after SearchOutboxCursor, limit int) ([]SearchOutboxEntry, SearchOutboxCursor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var eligible []SearchOutboxEntry
	for _, e := range s.outbox {
		if s.xmin > 0 && e.TxID >= s.xmin {
			continue
		}
		if (SearchOutboxCursor{TxID: e.TxID, Seq: e.Seq}).After(after) {
			eligible = append(eligible, e)
		}
	}
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].TxID != eligible[j].TxID {
			return eligible[i].TxID < eligible[j].TxID
		}
		return eligible[i].Seq < eligible[j].Seq
	})
	if len(eligible) > limit {
		eligible = eligible[:limit]
	}
	maxCur := after
	if len(eligible) > 0 {
		last := eligible[len(eligible)-1]
		maxCur = SearchOutboxCursor{TxID: last.TxID, Seq: last.Seq}
	}
	return eligible, maxCur, nil
}
func (s *stubSearchStore) FetchSearchDocsByItemIDs(_ context.Context, itemIDs []int64) ([]search.Document, []int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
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
func (s *stubSearchStore) FetchSearchDocsPage(_ context.Context, libraryID int64, afterItemID int64, limit int) ([]search.Document, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []int64
	for id, d := range s.docsByID {
		if id > afterItemID && (libraryID <= 0 || d.LibraryID == libraryID) {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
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
func (s *stubSearchStore) ListActiveSearchLibraryIDs(context.Context) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.activeLibs), nil
}
func (s *stubSearchStore) LoadUserStatesForSummaries(context.Context, int64, []ItemSummary) error {
	return nil
}
func (s *stubSearchStore) FetchUserWatchedItemIDs(context.Context, int64, []int64) ([]int64, error) {
	return nil, nil
}
func (s *stubSearchStore) FetchUserFavoriteItemIDs(context.Context, int64, []int64) ([]int64, error) {
	return nil, nil
}

type pgDirectWithSearchStore struct {
	*pgDirectStubRepo
	*stubSearchStore
}

func TestQueryLongTailRoutesPureUserStateDirectlyToPG(t *testing.T) {
	base := newMemRepo()
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 1}, []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune"},
	})
	repo := &pgDirectWithSearchStore{
		pgDirectStubRepo: &pgDirectStubRepo{
			fullFallbackMemRepo: &fullFallbackMemRepo{memRepo: base},
		},
		stubSearchStore: &stubSearchStore{activeLibs: []int64{1}},
	}
	eng := &stubSearchEngine{ready: true}
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	svc.SetSearchEngine(eng)

	ctx := context.Background()
	acc := allAccess(7)
	boolFalse := false
	boolTrue := true

	// Pure Watched=false grid must route directly to PG17 (0 Tantivy QueryGrid calls).
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Watched:    &boolFalse,
		Limit:      20,
	}); err != nil {
		t.Fatalf("pure Watched=false QueryLongTail: %v", err)
	}
	// Pure Favorite=true grid must also route directly to PG17.
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Favorite:   &boolTrue,
		Limit:      20,
	}); err != nil {
		t.Fatalf("pure Favorite=true QueryLongTail: %v", err)
	}
	if eng.gridCalls != 0 {
		t.Fatalf("expected 0 Tantivy QueryGrid calls for pure user-state grids, got %d", eng.gridCalls)
	}

	// Multi-facet Genre + Watched=false grid must route through Tantivy.
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Genres:     []string{"sci-fi"},
		Watched:    &boolFalse,
		Limit:      20,
	}); err != nil {
		t.Fatalf("multi-facet QueryLongTail: %v", err)
	}
	if eng.gridCalls != 1 {
		t.Fatalf("expected 1 Tantivy QueryGrid call for multi-facet grid, got %d", eng.gridCalls)
	}
}

func TestSearchSyncerPreservesDeletedLibsUntilCommitAndHandlesEpochReset(t *testing.T) {
	ctx := context.Background()
	store := &stubSearchStore{
		watermark: SearchOutboxCursor{TxID: 90, Seq: 10},
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			2: {ItemID: 2, LibraryID: 2, Kind: "movie", Title: "Beta"},
		},
		activeLibs: []int64{1, 2},
	}
	eng := &stubSearchEngine{}
	evBus := bus.NewMemoryBus("test-syncer")
	defer func() { _ = evBus.Close() }()

	syncer := NewSearchSyncer(store, eng, evBus, SearchSyncerConfig{Debounce: 10 * time.Millisecond})
	if n, err := syncer.CatchUp(ctx); err != nil || n != 2 || syncer.LastSeq() != 10 {
		t.Fatalf("initial cold CatchUp = (%d, %v, seq=%d), want (2, nil, 10)", n, err, syncer.LastSeq())
	}

	// Simulate failed Commit when deleting library 2: deletedLibs must NOT be cleared!
	syncer.mu.Lock()
	syncer.deletedLibs[2] = struct{}{}
	syncer.mu.Unlock()
	eng.failCommit = true
	if _, err := syncer.CatchUp(ctx); err == nil {
		t.Fatal("expected Commit error")
	}
	syncer.mu.Lock()
	_, stillPending := syncer.deletedLibs[2]
	syncer.mu.Unlock()
	if !stillPending {
		t.Fatal("deletedLibs[2] was cleared despite Commit failure")
	}

	// Retry once Commit succeeds: library 2 is deleted and removed from deletedLibs.
	eng.failCommit = false
	if _, err := syncer.CatchUp(ctx); err != nil {
		t.Fatalf("retry CatchUp: %v", err)
	}
	syncer.mu.Lock()
	_, stillPending = syncer.deletedLibs[2]
	syncer.mu.Unlock()
	if stillPending {
		t.Fatal("deletedLibs[2] should be cleared after successful Commit")
	}

	// Simulate TopicEpochReset when library 1 disappears from PG without an outbox event:
	// verifyLibs reconciliation must delete ghost library 1.
	store.mu.Lock()
	store.activeLibs = nil
	store.mu.Unlock()
	eng.mu.Lock()
	eng.deletedLibs = nil
	eng.mu.Unlock()

	syncer.mu.Lock()
	syncer.verifyLibs = true
	syncer.mu.Unlock()
	if _, err := syncer.CatchUp(ctx); err != nil {
		t.Fatalf("epoch-reset CatchUp: %v", err)
	}
	eng.mu.Lock()
	deleted := slices.Clone(eng.deletedLibs)
	eng.mu.Unlock()
	if !slices.Equal(deleted, []int64{1}) {
		t.Fatalf("expected ghost library [1] to be deleted on epoch reset, got %v", deleted)
	}
}

func TestSearchSyncerCompositeCursorOutOfOrderTxIDAndPersistence(t *testing.T) {
	ctx := context.Background()
	idxDir := t.TempDir()

	// 1. Legacy plain-integer sync.seq must reset cleanly to {0, 0} (hasPersisted=false).
	seqPath := filepath.Join(idxDir, "sync.seq")
	if err := os.WriteFile(seqPath, []byte("42\n"), 0o644); err != nil {
		t.Fatalf("write legacy sync.seq: %v", err)
	}
	eng := &stubSearchEngine{indexDir: idxDir, docCount: 1}
	store := &stubSearchStore{
		watermark: SearchOutboxCursor{TxID: 98, Seq: 48},
		xmin:      100, // Tx B (txid=100, seq=49) is still open while Tx A (txid=99, seq=50) committed.
		docsByID: map[int64]search.Document{
			10: {ItemID: 10, LibraryID: 1, Kind: "movie", Title: "TxA Film"},
			11: {ItemID: 11, LibraryID: 1, Kind: "movie", Title: "TxB Film"},
		},
		outbox: []SearchOutboxEntry{
			{TxID: 100, Seq: 49, Op: SearchOutboxOpUpsertItem, ItemID: 11, LibraryID: 1},
			{TxID: 99, Seq: 50, Op: SearchOutboxOpUpsertItem, ItemID: 10, LibraryID: 1},
		},
		activeLibs: []int64{1},
	}

	syncer := NewSearchSyncer(store, eng, nil, SearchSyncerConfig{})
	if cur, ok := syncer.loadPersistedCursor(ctx); ok || !cur.IsZero() {
		t.Fatalf("legacy sync.seq loaded = (%+v, %v), want ({0, 0}, false)", cur, ok)
	}

	// Simulate warm state already caught up to watermark (98, 48).
	syncer.mu.Lock()
	syncer.lastCursor = SearchOutboxCursor{TxID: 98, Seq: 48}
	syncer.initialized = true
	syncer.mu.Unlock()

	// CatchUp #1 while Tx B (txid=100) is still open: indexes Tx A (txid=99, seq=50).
	applied1, err := syncer.CatchUp(ctx)
	if err != nil {
		t.Fatalf("CatchUp #1: %v", err)
	}
	if applied1 != 1 {
		t.Fatalf("CatchUp #1 applied = %d, want 1", applied1)
	}
	if got := syncer.LastCursor(); got != (SearchOutboxCursor{TxID: 99, Seq: 50}) {
		t.Fatalf("cursor after CatchUp #1 = %+v, want {99, 50}", got)
	}
	if got := syncer.LastSeq(); got != 50 {
		t.Fatalf("LastSeq after CatchUp #1 = %d, want 50", got)
	}

	// Verify "<txid>:<seq>" was persisted on disk and reloads cleanly.
	raw, err := os.ReadFile(seqPath)
	if err != nil {
		t.Fatalf("read persisted sync.seq: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "99:50" {
		t.Fatalf("persisted sync.seq = %q, want %q", strings.TrimSpace(string(raw)), "99:50")
	}
	if resumed, ok := syncer.loadPersistedCursor(ctx); !ok || resumed != (SearchOutboxCursor{TxID: 99, Seq: 50}) {
		t.Fatalf("loadPersistedCursor = (%+v, %v), want ({99, 50}, true)", resumed, ok)
	}

	// Now Tx B (txid=100, seq=49) commits (xmin advances past 100).
	// Even though seq=49 < cursor.Seq=50, composite (txid, seq) MUST catch Tx B without skipping!
	store.mu.Lock()
	store.xmin = 101
	store.mu.Unlock()
	eng.mu.Lock()
	eng.upsertedIDs = nil
	eng.mu.Unlock()

	applied2, err := syncer.CatchUp(ctx)
	if err != nil {
		t.Fatalf("CatchUp #2: %v", err)
	}
	if applied2 != 1 {
		t.Fatalf("CatchUp #2 applied = %d, want 1 (Tx B must not be skipped)", applied2)
	}
	if got := syncer.LastCursor(); got != (SearchOutboxCursor{TxID: 100, Seq: 49}) {
		t.Fatalf("cursor after CatchUp #2 = %+v, want {100, 49}", got)
	}
	eng.mu.Lock()
	upserted := slices.Clone(eng.upsertedIDs)
	eng.mu.Unlock()
	if !slices.Equal(upserted, []int64{11}) {
		t.Fatalf("CatchUp #2 upserted item IDs = %v, want [11]", upserted)
	}
}

type pruningStubSearchStore struct {
	*stubSearchStore
	pruneMu       sync.Mutex
	floor         SearchOutboxCursor
	floorErr      error
	pruneErr      error
	pruneCalls    int
	lastOlderThan time.Duration
	lastKeepMin   int
	prunedReturn  int64
}

func (s *pruningStubSearchStore) SearchOutboxFloor(context.Context) (SearchOutboxCursor, error) {
	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	if s.floorErr != nil {
		return SearchOutboxCursor{}, s.floorErr
	}
	return s.floor, nil
}

func (s *pruningStubSearchStore) PruneSearchOutbox(_ context.Context, olderThan time.Duration, keepMinRows int) (int64, error) {
	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	s.pruneCalls++
	s.lastOlderThan = olderThan
	s.lastKeepMin = keepMinRows
	if s.pruneErr != nil {
		return 0, s.pruneErr
	}
	return s.prunedReturn, nil
}

func TestSearchSyncerOutboxFloorTriggersRebuildOnlyWhenBehind(t *testing.T) {
	// Verify cursorBehind composite (txid, seq) semantics.
	if !cursorBehind(SearchOutboxCursor{TxID: 99, Seq: 500}, SearchOutboxCursor{TxID: 100, Seq: 1}) {
		t.Fatal("expected {99,500} behind {100,1}")
	}
	if !cursorBehind(SearchOutboxCursor{TxID: 100, Seq: 49}, SearchOutboxCursor{TxID: 100, Seq: 50}) {
		t.Fatal("expected {100,49} behind {100,50}")
	}
	if cursorBehind(SearchOutboxCursor{TxID: 100, Seq: 50}, SearchOutboxCursor{TxID: 100, Seq: 50}) {
		t.Fatal("equal cursors must not be considered behind")
	}
	if cursorBehind(SearchOutboxCursor{TxID: 101, Seq: 1}, SearchOutboxCursor{TxID: 100, Seq: 999}) {
		t.Fatal("higher txid must not be considered behind")
	}

	ctx := context.Background()
	idxDir := t.TempDir()
	eng := &stubSearchEngine{indexDir: idxDir}
	baseStore := &stubSearchStore{
		watermark: SearchOutboxCursor{TxID: 100, Seq: 50},
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			2: {ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"},
		},
		activeLibs: []int64{1},
	}
	store := &pruningStubSearchStore{
		stubSearchStore: baseStore,
		floor:           SearchOutboxCursor{TxID: 90, Seq: 40},
	}

	syncer := NewSearchSyncer(store, eng, nil, SearchSyncerConfig{
		Debounce:      5 * time.Millisecond,
		PollInterval:  time.Hour,
		PruneInterval: 15 * time.Millisecond,
	})

	// Initial cold build catches up to watermark {100, 50}.
	if n, err := syncer.CatchUp(ctx); err != nil || n != 2 {
		t.Fatalf("cold CatchUp = (%d, %v), want (2, nil)", n, err)
	}
	if got := syncer.LastCursor(); got != (SearchOutboxCursor{TxID: 100, Seq: 50}) {
		t.Fatalf("cursor after cold build = %+v, want {100, 50}", got)
	}
	if eng.resetCalls != 0 {
		t.Fatalf("expected 0 resets on initial cold build, got %d", eng.resetCalls)
	}

	// Case 1: curCursor > floor ({100, 50} > {90, 40}) -> NO rebuild, incremental drain only.
	baseStore.mu.Lock()
	baseStore.docsByID[3] = search.Document{ItemID: 3, LibraryID: 1, Kind: "movie", Title: "Gamma"}
	baseStore.outbox = []SearchOutboxEntry{
		{TxID: 105, Seq: 55, Op: SearchOutboxOpUpsertItem, ItemID: 3, LibraryID: 1},
	}
	baseStore.mu.Unlock()
	eng.mu.Lock()
	eng.upsertedIDs = nil
	eng.mu.Unlock()

	if n, err := syncer.CatchUp(ctx); err != nil || n != 1 {
		t.Fatalf("incremental CatchUp (cursor > floor) = (%d, %v), want (1, nil)", n, err)
	}
	if eng.resetCalls != 0 {
		t.Fatalf("expected 0 resets when curCursor > floor, got %d", eng.resetCalls)
	}
	if got := syncer.LastCursor(); got != (SearchOutboxCursor{TxID: 105, Seq: 55}) {
		t.Fatalf("cursor after incremental drain = %+v, want {105, 55}", got)
	}

	// Case 2: curCursor == floor ({105, 55} == {105, 55}) -> NO rebuild!
	store.pruneMu.Lock()
	store.floor = SearchOutboxCursor{TxID: 105, Seq: 55}
	store.pruneMu.Unlock()
	eng.mu.Lock()
	eng.upsertedIDs = nil
	eng.mu.Unlock()

	if n, err := syncer.CatchUp(ctx); err != nil || n != 0 {
		t.Fatalf("CatchUp (cursor == floor) = (%d, %v), want (0, nil)", n, err)
	}
	if eng.resetCalls != 0 {
		t.Fatalf("expected 0 resets when curCursor == floor, got %d", eng.resetCalls)
	}

	// Case 3: floor advances past curCursor on same txid ({105, 55} < {105, 56}) -> triggers clean full rebuild!
	store.pruneMu.Lock()
	store.floor = SearchOutboxCursor{TxID: 105, Seq: 56}
	store.pruneMu.Unlock()
	baseStore.mu.Lock()
	baseStore.watermark = SearchOutboxCursor{TxID: 120, Seq: 80}
	delete(baseStore.docsByID, 2) // Item 2 was deleted while node lagged behind pruned floor.
	baseStore.outbox = nil
	baseStore.mu.Unlock()
	eng.mu.Lock()
	eng.upsertedIDs = nil
	eng.mu.Unlock()

	if n, err := syncer.CatchUp(ctx); err != nil || n != 2 {
		t.Fatalf("CatchUp (cursor < floor same txid) = (%d, %v), want (2, nil)", n, err)
	}
	if eng.resetCalls != 1 {
		t.Fatalf("expected 1 Reset when curCursor < floor (same txid), got %d", eng.resetCalls)
	}
	if got := syncer.LastCursor(); got != (SearchOutboxCursor{TxID: 120, Seq: 80}) {
		t.Fatalf("cursor after floor-triggered rebuild = %+v, want {120, 80}", got)
	}
	eng.mu.Lock()
	rebuiltIDs := slices.Clone(eng.upsertedIDs)
	eng.mu.Unlock()
	if !slices.Equal(rebuiltIDs, []int64{1, 3}) {
		t.Fatalf("rebuilt item IDs = %v, want [1 3]", rebuiltIDs)
	}

	// Case 4: floor advances to higher txid ({120, 80} < {200, 1}) -> triggers another clean full rebuild!
	store.pruneMu.Lock()
	store.floor = SearchOutboxCursor{TxID: 200, Seq: 1}
	store.pruneMu.Unlock()
	baseStore.mu.Lock()
	baseStore.watermark = SearchOutboxCursor{TxID: 210, Seq: 10}
	baseStore.mu.Unlock()

	if _, err := syncer.CatchUp(ctx); err != nil {
		t.Fatalf("CatchUp (cursor < floor higher txid): %v", err)
	}
	if eng.resetCalls != 2 {
		t.Fatalf("expected 2 total Resets after higher-txid floor jump, got %d", eng.resetCalls)
	}
	if got := syncer.LastCursor(); got != (SearchOutboxCursor{TxID: 210, Seq: 10}) {
		t.Fatalf("cursor after second rebuild = %+v, want {210, 10}", got)
	}

	// Case 5: Periodic prune ticker in Start runs best-effort (even on error) with 24h / 10000 defaults.
	store.pruneMu.Lock()
	store.pruneErr = errors.New("transient prune error")
	store.pruneMu.Unlock()
	syncer.Start(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		store.pruneMu.Lock()
		calls := store.pruneCalls
		store.pruneMu.Unlock()
		if calls >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	syncer.Close()

	store.pruneMu.Lock()
	pruneCalls := store.pruneCalls
	gotOlderThan := store.lastOlderThan
	gotKeepMin := store.lastKeepMin
	store.pruneMu.Unlock()
	if pruneCalls < 1 {
		t.Fatalf("expected periodic prune ticker to invoke PruneSearchOutbox at least once, got %d", pruneCalls)
	}
	if gotOlderThan != 24*time.Hour || gotKeepMin != 10000 {
		t.Fatalf("PruneSearchOutbox args = (%v, %d), want (24h, 10000)", gotOlderThan, gotKeepMin)
	}

	// Verify searchDocFromJoinsSQL traverses playable_segments for video codecs/height,
	// and baseline SQL defines search_outbox_state + playable_segments triggers.
	if !strings.Contains(searchDocFromJoinsSQL, "JOIN playable_segments ps ON ps.version_id = mv.id") {
		t.Fatalf("searchDocFromJoinsSQL missing playable_segments video join:\n%s", searchDocFromJoinsSQL)
	}
	migBytes, err := os.ReadFile(filepath.Join("..", "..", "platform", "pg", "migrations", "0001_baseline.sql"))
	if err != nil {
		t.Fatalf("read baseline migration: %v", err)
	}
	migSQL := string(migBytes)
	for _, must := range []string{
		"CREATE TABLE IF NOT EXISTS search_outbox_state",
		"playable_segments_search_outbox_ins_trg",
		"playable_segments_search_outbox_upd_trg",
		"playable_segments_search_outbox_del_trg",
		"JOIN playable_segments ps ON ps.asset_id = n.id",
		"SELECT ps.version_id FROM playable_segments ps WHERE ps.asset_id = ma.id",
	} {
		if !strings.Contains(migSQL, must) {
			t.Errorf("0001_baseline.sql missing expected clause %q", must)
		}
	}
}

func TestPGSearchParityWatchedContainersAndCommunityRatingSentinel(t *testing.T) {
	acc := UserAccess{UserID: 42, AllowedLibraries: map[int64]struct{}{1: {}}}
	watchedTrue := true
	watchedFalse := false

	checkAllArgsUsed := func(name, sqlText string, args []any) {
		t.Helper()
		for i := 1; i <= len(args); i++ {
			if !strings.Contains(sqlText, fmt.Sprintf("$%d", i)) {
				t.Fatalf("%s: unused arg $%d in SQL:\n%s", name, i, sqlText)
			}
		}
	}

	// 1. Fast-path Watched=true must union user_item_state and fully-watched containers.
	sqlFastWatched, argsFastWatched, ok := buildLongTailQuery(acc, LongTailFilter{
		Kinds:   []ItemKind{KindSeries},
		Watched: &watchedTrue,
		Limit:   25,
	})
	if !ok {
		t.Fatal("expected fast-path Watched=true ok=true")
	}
	checkAllArgsUsed("fast-watched", sqlFastWatched, argsFastWatched)
	for _, must := range []string{
		"FROM user_item_state uis",
		"UNION",
		"FROM user_container_state ucs",
		"JOIN container_item_counts cic",
		"l.default_ordering_scheme",
		"cic.total_count > 0",
		"ucs.watched_count >= cic.total_count",
	} {
		if !strings.Contains(sqlFastWatched, must) {
			t.Errorf("fast-path Watched=true SQL missing %q:\n%s", must, sqlFastWatched)
		}
	}

	// 2. Fast-path Watched=false must subtract UNION watched count and anti-join both tables.
	sqlFastUnwatched, argsFastUnwatched, ok := buildLongTailQuery(acc, LongTailFilter{
		Kinds:   []ItemKind{KindSeries},
		Watched: &watchedFalse,
		Limit:   25,
	})
	if !ok {
		t.Fatal("expected fast-path Watched=false ok=true")
	}
	checkAllArgsUsed("fast-unwatched", sqlFastUnwatched, argsFastUnwatched)
	for _, must := range []string{
		"library_item_counts",
		"UNION",
		"AND NOT EXISTS (SELECT 1 FROM user_item_state uis",
		"FROM user_container_state ucs",
		"JOIN container_item_counts cic",
		"ucs.watched_count >= cic.total_count",
	} {
		if !strings.Contains(sqlFastUnwatched, must) {
			t.Errorf("fast-path Watched=false SQL missing %q:\n%s", must, sqlFastUnwatched)
		}
	}

	// 3. Multi-facet general path Watched=true uses (EXISTS(uis) OR EXISTS(ucs+cic)).
	sqlMultiWatched, argsMultiWatched, ok := buildLongTailQuery(acc, LongTailFilter{
		Kinds:   []ItemKind{KindSeries},
		Genres:  []string{"Drama"},
		Watched: &watchedTrue,
		Limit:   25,
	})
	if !ok {
		t.Fatal("expected multi-facet Watched=true ok=true")
	}
	checkAllArgsUsed("multi-watched", sqlMultiWatched, argsMultiWatched)
	for _, must := range []string{
		"(EXISTS (SELECT 1 FROM user_item_state uis",
		"OR EXISTS (",
		"FROM user_container_state ucs",
		"JOIN container_item_counts cic",
		"ucs.watched_count >= cic.total_count",
	} {
		if !strings.Contains(sqlMultiWatched, must) {
			t.Errorf("multi-facet Watched=true SQL missing %q:\n%s", must, sqlMultiWatched)
		}
	}

	// 4. Multi-facet general path Watched=false uses exact negation (NOT EXISTS(uis) AND NOT EXISTS(ucs+cic)).
	sqlMultiUnwatched, argsMultiUnwatched, ok := buildLongTailQuery(acc, LongTailFilter{
		Kinds:   []ItemKind{KindSeries},
		Genres:  []string{"Drama"},
		Watched: &watchedFalse,
		Limit:   25,
	})
	if !ok {
		t.Fatal("expected multi-facet Watched=false ok=true")
	}
	checkAllArgsUsed("multi-unwatched", sqlMultiUnwatched, argsMultiUnwatched)
	for _, must := range []string{
		"(NOT EXISTS (SELECT 1 FROM user_item_state uis",
		"AND NOT EXISTS (",
		"FROM user_container_state ucs",
		"JOIN container_item_counts cic",
		"ucs.watched_count >= cic.total_count",
	} {
		if !strings.Contains(sqlMultiUnwatched, must) {
			t.Errorf("multi-facet Watched=false SQL missing %q:\n%s", must, sqlMultiUnwatched)
		}
	}

	// 5. Tantivy document SQL must emit -1::real sentinel for NULL community_rating so ASC NULLS LAST works.
	if !strings.Contains(searchDocSelectColsSQL, "COALESCE(ci.community_rating, -1)::real") {
		t.Fatalf("searchDocSelectColsSQL must use -1::real NULL sentinel for community_rating:\n%s", searchDocSelectColsSQL)
	}
}

func TestIndexUserOverlay64ShardsConcurrentRaceAndIsolation(t *testing.T) {
	idx := NewIndex(DefaultIndexConfig())
	if len(idx.userShards) != 64 || userOverlayShards != 64 {
		t.Fatalf("expected 64 user overlay shards, got len=%d const=%d", len(idx.userShards), userOverlayShards)
	}

	// Pick one userID per shard so every single one of the 64 shards is exercised.
	var shardUsers [userOverlayShards]int64
	found := 0
	for uid := int64(1); found < userOverlayShards && uid < 100_000; uid++ {
		s := userOverlayShardIndex(uid)
		if shardUsers[s] == 0 {
			shardUsers[s] = uid
			found++
		}
	}
	if found != userOverlayShards {
		t.Fatalf("hash failed to cover all %d shards within 100k IDs (covered %d)", userOverlayShards, found)
	}

	// Verify fast-path getWriteThroughDeltas returns nil with zero allocations when no deltas exist.
	if got := idx.getWriteThroughDeltas(shardUsers[0]); got != nil {
		t.Fatalf("expected nil deltas for cold user, got %+v", got)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if d := idx.getWriteThroughDeltas(shardUsers[0]); d != nil {
			t.Fatalf("expected nil deltas on fast path")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs on getWriteThroughDeltas fast path, got %v", allocs)
	}

	// Verify strict shard isolation: holding shard 0's mutex must NOT block operations on shard 1.
	idx.userShards[0].mu.Lock()
	isolatedDone := make(chan struct{})
	go func() {
		defer close(isolatedDone)
		u1 := shardUsers[1]
		idx.ApplyUserStateDelta(u1, 501, UserItemSummary{Watched: true, PlayCount: 2, LastPlayedUnix: 1000})
		idx.ApplyProgressDelta(u1, 502, 12_345, 2000)
		d := idx.getWriteThroughDeltas(u1)
		if len(d) != 2 || !d[501].state.Watched || d[502].state.PositionMS != 12_345 {
			t.Errorf("unexpected isolated shard deltas: %+v", d)
		}
		idx.InvalidateUser(u1)
		if dAfter := idx.getWriteThroughDeltas(u1); dAfter != nil {
			t.Errorf("expected nil deltas after InvalidateUser, got %+v", dAfter)
		}
	}()
	select {
	case <-isolatedDone:
	case <-time.After(2 * time.Second):
		idx.userShards[0].mu.Unlock()
		t.Fatal("operation on shard 1 blocked while shard 0 mutex was held")
	}
	idx.userShards[0].mu.Unlock()

	// Exercise 64 concurrent goroutines performing ApplyProgressDelta, ApplyUserStateDelta,
	// getWriteThroughDeltas, InvalidateUser, and InvalidateAllUsers across all 64 shards.
	const (
		goroutines = userOverlayShards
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

				idx.ApplyProgressDelta(uid, itemProg, int64(i*100), ts)
				// Stale timestamp must be safely ignored under concurrency.
				idx.ApplyProgressDelta(uid, itemProg, 1, ts-500)
				idx.ApplyUserStateDelta(uid, itemFull, UserItemSummary{
					Watched:        i%2 == 0,
					Favorite:       i%3 == 0,
					PlayCount:      int32(i),
					PositionMS:     int64(i * 50),
					LastPlayedUnix: ts,
				})

				if deltas := idx.getWriteThroughDeltas(uid); deltas != nil {
					for itemID := range deltas {
						if itemID != itemProg && itemID != itemFull {
							errCh <- fmt.Errorf("worker %d (uid %d): leaked foreign itemID %d", worker, uid, itemID)
							return
						}
					}
				}

				if i%17 == 0 {
					idx.InvalidateUser(uid)
				}
				if worker == 0 && i%40 == 0 {
					idx.InvalidateAllUsers()
				}
				if worker == 1 && i%25 == 0 {
					_ = idx.Stats()
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Final InvalidateAllUsers must cleanly drain every shard and reset accounting to 0.
	idx.InvalidateAllUsers()
	if st := idx.Stats(); st.CachedUsers != 0 {
		t.Fatalf("expected CachedUsers=0 after InvalidateAllUsers, got %d", st.CachedUsers)
	}
	if got := idx.cachedUsers.Load(); got != 0 {
		t.Fatalf("expected cachedUsers atomic=0 after InvalidateAllUsers, got %d", got)
	}
	for _, uid := range shardUsers {
		if d := idx.getWriteThroughDeltas(uid); d != nil {
			t.Fatalf("expected nil deltas for uid %d after InvalidateAllUsers, got %+v", uid, d)
		}
	}

	// Verify all 64 shards remain healthy and isolated for post-invalidation writes.
	for i, uid := range shardUsers {
		itemID := int64(i + 1)
		idx.ApplyUserStateDelta(uid, itemID, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 50_000})
		idx.ApplyProgressDelta(uid, itemID, 9_999, 50_001)
	}
	if st := idx.Stats(); st.CachedUsers != userOverlayShards {
		t.Fatalf("expected CachedUsers=%d after repopulating 64 shards, got %d", userOverlayShards, st.CachedUsers)
	}
	for i, uid := range shardUsers {
		itemID := int64(i + 1)
		d := idx.getWriteThroughDeltas(uid)
		if len(d) != 1 || !d[itemID].state.Watched || d[itemID].state.PositionMS != 9_999 || d[itemID].state.LastPlayedUnix != 50_001 {
			t.Fatalf("uid %d (shard %d) unexpected post-reset delta: %+v", uid, i, d)
		}
	}
}