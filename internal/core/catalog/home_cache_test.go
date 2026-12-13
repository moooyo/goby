package catalog

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type homeCacheTestRepo struct {
	mu           sync.RWMutex
	libs         []LibraryView
	resumeByUser map[int64][]ItemSummary
	nextUpByUser map[int64][]ItemSummary
	latest       []ItemSummary
	details      map[int64]*ItemDetail

	homeFallbackCalls atomic.Int64
	homeResumeCalls   atomic.Int64
	homeNextUpCalls   atomic.Int64
	homeLatestCalls   atomic.Int64

	onQueryHomeFallback func()
}

func newHomeCacheTestRepo() *homeCacheTestRepo {
	libs := []LibraryView{
		{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 2},
		{ID: 2, Name: "TV", Kind: LibraryKindTV, ItemCount: 2},
	}
	m1 := ItemSummary{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune", AddedAtUnix: 2000, DurationMS: 9_000_000, Tags: []string{"sci-fi"}}
	m2 := ItemSummary{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Arrival", SortTitle: "arrival", AddedAtUnix: 1000, DurationMS: 7_000_000, ParentalRating: 18, Tags: []string{"mature"}}
	ep2 := ItemSummary{ID: 202, LibraryID: 2, Kind: KindEpisode, Title: "Episode 2", SortTitle: "02", SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 2, AddedAtUnix: 1500, DurationMS: 3_000_000}

	r1 := m1
	r1.UserState = UserItemSummary{PositionMS: 12_000, LastPlayedUnix: 5000}
	n1 := ep2
	n1.UserState = UserItemSummary{LastPlayedUnix: 4000}

	return &homeCacheTestRepo{
		libs: libs,
		resumeByUser: map[int64][]ItemSummary{
			1: {r1},
			2: {r1},
		},
		nextUpByUser: map[int64][]ItemSummary{
			1: {n1},
			2: {n1},
		},
		latest: []ItemSummary{m1, ep2, m2},
		details: map[int64]*ItemDetail{
			101: {ItemSummary: m1, Tags: []string{"sci-fi"}},
			102: {ItemSummary: m2, Tags: []string{"mature"}},
			202: {ItemSummary: ep2},
		},
	}
}

func (r *homeCacheTestRepo) IsPGSingleSource() bool { return true }

func (r *homeCacheTestRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return cloneLibraryViews(r.libs), nil
}

func (r *homeCacheTestRepo) LoadLibraryShard(context.Context, int64) (LibraryShardData, error) {
	return LibraryShardData{}, nil
}

func (r *homeCacheTestRepo) LoadUserState(context.Context, int64) (map[int64]UserItemSummary, error) {
	return map[int64]UserItemSummary{}, nil
}

func (r *homeCacheTestRepo) GetItemDetail(_ context.Context, itemID int64) (*ItemDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.details[itemID]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneItemDetail(d), nil
}

func (r *homeCacheTestRepo) QueryLongTail(context.Context, UserAccess, LongTailFilter) ([]ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *homeCacheTestRepo) QueryLibraryFallback(context.Context, UserAccess, int64, ItemKind, SortField, bool, int, int) ([]ItemSummary, int, error) {
	return nil, 0, nil
}

func filterTestItems(items []ItemSummary, access UserAccess, libIDs []int64, limit int) []ItemSummary {
	libSet := make(map[int64]struct{}, len(libIDs))
	for _, id := range libIDs {
		libSet[id] = struct{}{}
	}
	var out []ItemSummary
	for _, it := range items {
		if _, ok := libSet[it.LibraryID]; !ok {
			continue
		}
		if !access.AllowsItem(&it) {
			continue
		}
		out = append(out, it)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (r *homeCacheTestRepo) QueryHomeFallback(_ context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, []ItemSummary, []ItemSummary, error) {
	r.homeFallbackCalls.Add(1)
	if r.onQueryHomeFallback != nil {
		r.onQueryHomeFallback()
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	resume := filterTestItems(r.resumeByUser[access.UserID], access, libraryIDs, limit)
	nextUp := filterTestItems(r.nextUpByUser[access.UserID], access, libraryIDs, limit)
	latest := filterTestItems(r.latest, access, libraryIDs, limit)
	return resume, nextUp, latest, nil
}

func (r *homeCacheTestRepo) QueryHomeResume(_ context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	r.homeResumeCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	return filterTestItems(r.resumeByUser[access.UserID], access, libraryIDs, limit), nil
}

func (r *homeCacheTestRepo) QueryHomeNextUp(_ context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	r.homeNextUpCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	return filterTestItems(r.nextUpByUser[access.UserID], access, libraryIDs, limit), nil
}

func (r *homeCacheTestRepo) QueryHomeLatest(_ context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	r.homeLatestCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	return filterTestItems(r.latest, access, libraryIDs, limit), nil
}

func TestHomePGCacheHitsAndSliceIsolation(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	acc := UserAccess{UserID: 1, AllLibraries: true}

	// 1. Home() cache hit avoids repeat QueryHomeFallback.
	h1, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home #1: %v", err)
	}
	if len(h1.Views) != 2 || len(h1.Resume) != 1 || len(h1.NextUp) != 1 || len(h1.Latest) != 3 {
		t.Fatalf("unexpected Home #1: %+v", h1)
	}
	// Mutate returned slices to verify shallow-copy isolation.
	h1.Views[0].Name = "MUTATED"
	h1.Resume[0].Title = "MUTATED"
	h1.NextUp[0].Title = "MUTATED"
	h1.Latest[0].Title = "MUTATED"

	h2, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home #2: %v", err)
	}
	if got := repo.homeFallbackCalls.Load(); got != 1 {
		t.Fatalf("expected 1 QueryHomeFallback call across 2 Home() calls, got %d", got)
	}
	if h2.Views[0].Name != "Movies" || h2.Resume[0].Title != "Dune" || h2.NextUp[0].Title != "Episode 2" || h2.Latest[0].Title != "Dune" {
		t.Fatalf("cache was mutated by caller: %+v", h2)
	}

	// 2. HomeResume() cache hit avoids repeat QueryHomeResume.
	r1, err := svc.HomeResume(ctx, acc, 10)
	if err != nil || len(r1) != 1 {
		t.Fatalf("HomeResume #1: %+v err=%v", r1, err)
	}
	r1[0].Title = "MUTATED"
	r2, err := svc.HomeResume(ctx, acc, 10)
	if err != nil || len(r2) != 1 || r2[0].Title != "Dune" {
		t.Fatalf("HomeResume #2: %+v err=%v", r2, err)
	}
	if got := repo.homeResumeCalls.Load(); got != 1 {
		t.Fatalf("expected 1 QueryHomeResume call across 2 HomeResume() calls, got %d", got)
	}

	// 3. HomeNextUp() cache hit avoids repeat QueryHomeNextUp.
	n1, err := svc.HomeNextUp(ctx, acc, 10)
	if err != nil || len(n1) != 1 {
		t.Fatalf("HomeNextUp #1: %+v err=%v", n1, err)
	}
	n1[0].Title = "MUTATED"
	n2, err := svc.HomeNextUp(ctx, acc, 10)
	if err != nil || len(n2) != 1 || n2[0].Title != "Episode 2" {
		t.Fatalf("HomeNextUp #2: %+v err=%v", n2, err)
	}
	if got := repo.homeNextUpCalls.Load(); got != 1 {
		t.Fatalf("expected 1 QueryHomeNextUp call across 2 HomeNextUp() calls, got %d", got)
	}

	// 4. Different limit or AllowedLibraries uses a separate key.
	accOnlyMovies := UserAccess{UserID: 1, AllowedLibraries: map[int64]struct{}{1: {}}}
	hm, err := svc.Home(ctx, accOnlyMovies, 10)
	if err != nil {
		t.Fatalf("Home(only movies): %v", err)
	}
	if len(hm.Views) != 1 || hm.Views[0].ID != 1 || len(hm.NextUp) != 0 {
		t.Fatalf("expected only Movies library in scoped Home, got %+v", hm)
	}
	if got := repo.homeFallbackCalls.Load(); got != 2 {
		t.Fatalf("expected 2 QueryHomeFallback calls after library scope change, got %d", got)
	}
}

func TestHomePGCachePerUserPlaystateInvalidationIsolation(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)

	accA := UserAccess{UserID: 1, AllLibraries: true} // bucket 1
	accB := UserAccess{UserID: 2, AllLibraries: true} // bucket 2

	// Warm both users across Home, HomeResume, and HomeNextUp.
	if _, err := svc.Home(ctx, accA, 10); err != nil {
		t.Fatalf("Home(A) #1: %v", err)
	}
	if _, err := svc.Home(ctx, accB, 10); err != nil {
		t.Fatalf("Home(B) #1: %v", err)
	}
	if _, err := svc.HomeResume(ctx, accA, 10); err != nil {
		t.Fatalf("HomeResume(A) #1: %v", err)
	}
	if _, err := svc.HomeResume(ctx, accB, 10); err != nil {
		t.Fatalf("HomeResume(B) #1: %v", err)
	}
	if _, err := svc.HomeNextUp(ctx, accA, 10); err != nil {
		t.Fatalf("HomeNextUp(A) #1: %v", err)
	}
	if _, err := svc.HomeNextUp(ctx, accB, 10); err != nil {
		t.Fatalf("HomeNextUp(B) #1: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 2 || repo.homeResumeCalls.Load() != 2 || repo.homeNextUpCalls.Load() != 2 {
		t.Fatalf("unexpected warmup calls: fallback=%d resume=%d nextup=%d",
			repo.homeFallbackCalls.Load(), repo.homeResumeCalls.Load(), repo.homeNextUpCalls.Load())
	}

	// ApplyPlaystate for user A immediately invalidates user A, NOT user B.
	svc.ApplyPlaystate(1, 202, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 10_000})

	// User B must still hit cache on all three endpoints.
	if _, err := svc.Home(ctx, accB, 10); err != nil {
		t.Fatalf("Home(B) #2: %v", err)
	}
	if _, err := svc.HomeResume(ctx, accB, 10); err != nil {
		t.Fatalf("HomeResume(B) #2: %v", err)
	}
	if _, err := svc.HomeNextUp(ctx, accB, 10); err != nil {
		t.Fatalf("HomeNextUp(B) #2: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 2 || repo.homeResumeCalls.Load() != 2 || repo.homeNextUpCalls.Load() != 2 {
		t.Fatalf("user B cache was unexpectedly invalidated by user A ApplyPlaystate: fallback=%d resume=%d nextup=%d",
			repo.homeFallbackCalls.Load(), repo.homeResumeCalls.Load(), repo.homeNextUpCalls.Load())
	}

	// User A must miss cache and observe the write-through overlay immediately.
	hA, err := svc.Home(ctx, accA, 10)
	if err != nil {
		t.Fatalf("Home(A) #2: %v", err)
	}
	if len(hA.NextUp) != 0 {
		t.Fatalf("expected watched episode 202 filtered from user A Home.NextUp, got %+v", hA.NextUp)
	}
	nA, err := svc.HomeNextUp(ctx, accA, 10)
	if err != nil {
		t.Fatalf("HomeNextUp(A) #2: %v", err)
	}
	if len(nA) != 0 {
		t.Fatalf("expected watched episode 202 filtered from user A HomeNextUp, got %+v", nA)
	}
	if repo.homeFallbackCalls.Load() != 3 || repo.homeNextUpCalls.Load() != 3 {
		t.Fatalf("expected user A miss after ApplyPlaystate: fallback=%d nextup=%d",
			repo.homeFallbackCalls.Load(), repo.homeNextUpCalls.Load())
	}

	// Subsequent user A call hits cache with the post-overlay result intact!
	hA2, err := svc.Home(ctx, accA, 10)
	if err != nil || len(hA2.NextUp) != 0 || repo.homeFallbackCalls.Load() != 3 {
		t.Fatalf("expected cached post-overlay Home(A): len=%d calls=%d err=%v",
			len(hA2.NextUp), repo.homeFallbackCalls.Load(), err)
	}

	// ApplyProgressDelta for user A immediately invalidates user A, NOT user B.
	svc.ApplyProgressDelta(1, 101, 45_000, 12_000)

	if _, err := svc.Home(ctx, accB, 10); err != nil {
		t.Fatalf("Home(B) #3: %v", err)
	}
	if _, err := svc.HomeResume(ctx, accB, 10); err != nil {
		t.Fatalf("HomeResume(B) #3: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 3 || repo.homeResumeCalls.Load() != 2 {
		t.Fatalf("user B cache was unexpectedly invalidated by user A ApplyProgressDelta: fallback=%d resume=%d",
			repo.homeFallbackCalls.Load(), repo.homeResumeCalls.Load())
	}

	hA3, err := svc.Home(ctx, accA, 10)
	if err != nil {
		t.Fatalf("Home(A) #3: %v", err)
	}
	if len(hA3.Resume) == 0 || hA3.Resume[0].UserState.PositionMS != 45_000 {
		t.Fatalf("expected updated PositionMS=45000 in Home(A).Resume, got %+v", hA3.Resume)
	}
	rA, err := svc.HomeResume(ctx, accA, 10)
	if err != nil {
		t.Fatalf("HomeResume(A) #2: %v", err)
	}
	if len(rA) == 0 || rA[0].UserState.PositionMS != 45_000 {
		t.Fatalf("expected updated PositionMS=45000 in HomeResume(A), got %+v", rA)
	}
	if repo.homeFallbackCalls.Load() != 4 || repo.homeResumeCalls.Load() != 3 {
		t.Fatalf("expected user A miss after ApplyProgressDelta: fallback=%d resume=%d",
			repo.homeFallbackCalls.Load(), repo.homeResumeCalls.Load())
	}

	// InvalidateUser(1) invalidates user A only; Index().InvalidateAllUsers() invalidates both.
	svc.InvalidateUser(1)
	if _, err := svc.Home(ctx, accB, 10); err != nil {
		t.Fatalf("Home(B) #4: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 4 {
		t.Fatalf("expected user B hit after InvalidateUser(1), got %d", repo.homeFallbackCalls.Load())
	}
	if _, err := svc.Home(ctx, accA, 10); err != nil {
		t.Fatalf("Home(A) #4: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 5 {
		t.Fatalf("expected user A miss after InvalidateUser(1), got %d", repo.homeFallbackCalls.Load())
	}

	svc.Index().InvalidateAllUsers()
	if _, err := svc.Home(ctx, accA, 10); err != nil {
		t.Fatalf("Home(A) #5: %v", err)
	}
	if _, err := svc.Home(ctx, accB, 10); err != nil {
		t.Fatalf("Home(B) #5: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 7 {
		t.Fatalf("expected both users to miss after InvalidateAllUsers, got %d", repo.homeFallbackCalls.Load())
	}
}

func TestHomePGCacheCatalogInvalidation(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)

	accA := UserAccess{UserID: 1, AllLibraries: true}
	accB := UserAccess{UserID: 2, AllLibraries: true}

	// Warm both users.
	if _, err := svc.Home(ctx, accA, 10); err != nil {
		t.Fatalf("Home(A): %v", err)
	}
	if _, err := svc.Home(ctx, accB, 10); err != nil {
		t.Fatalf("Home(B): %v", err)
	}
	if repo.homeFallbackCalls.Load() != 2 {
		t.Fatalf("expected 2 warmup calls, got %d", repo.homeFallbackCalls.Load())
	}

	// RefreshLibrary immediately invalidates all users' cached Home.
	if err := svc.RefreshLibrary(ctx, 1); err != nil {
		t.Fatalf("RefreshLibrary: %v", err)
	}
	if _, err := svc.Home(ctx, accA, 10); err != nil {
		t.Fatalf("Home(A) after RefreshLibrary: %v", err)
	}
	if _, err := svc.Home(ctx, accB, 10); err != nil {
		t.Fatalf("Home(B) after RefreshLibrary: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 4 {
		t.Fatalf("expected both users to miss after RefreshLibrary, got %d", repo.homeFallbackCalls.Load())
	}

	// RefreshItems immediately invalidates all users' cached Home.
	if err := svc.RefreshItems(ctx, 1, []int64{101}); err != nil {
		t.Fatalf("RefreshItems: %v", err)
	}
	if _, err := svc.Home(ctx, accA, 10); err != nil {
		t.Fatalf("Home(A) after RefreshItems: %v", err)
	}
	if _, err := svc.Home(ctx, accB, 10); err != nil {
		t.Fatalf("Home(B) after RefreshItems: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 6 {
		t.Fatalf("expected both users to miss after RefreshItems, got %d", repo.homeFallbackCalls.Load())
	}

	// InvalidateDetail also invalidates all users' cached Home.
	svc.InvalidateDetail(101)
	if _, err := svc.Home(ctx, accA, 10); err != nil {
		t.Fatalf("Home(A) after InvalidateDetail: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 7 {
		t.Fatalf("expected miss after InvalidateDetail, got %d", repo.homeFallbackCalls.Load())
	}
}

func TestHomePGCacheBypassesItemFilters(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)

	maxRating := int16(13)
	accRating := UserAccess{UserID: 1, AllLibraries: true, MaxParentalRating: &maxRating}
	accTags := UserAccess{UserID: 1, AllLibraries: true, BlockedTags: []string{"mature"}}

	// MaxParentalRating must bypass cache on Home, HomeResume, and HomeNextUp.
	h1, err := svc.Home(ctx, accRating, 10)
	if err != nil {
		t.Fatalf("Home(rating) #1: %v", err)
	}
	if len(h1.Latest) != 2 {
		t.Fatalf("expected mature item 102 filtered out, got %+v", h1.Latest)
	}
	if _, err := svc.Home(ctx, accRating, 10); err != nil {
		t.Fatalf("Home(rating) #2: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 2 {
		t.Fatalf("expected MaxParentalRating to bypass cache (2 calls), got %d", repo.homeFallbackCalls.Load())
	}

	if _, err := svc.HomeResume(ctx, accRating, 10); err != nil {
		t.Fatalf("HomeResume(rating) #1: %v", err)
	}
	if _, err := svc.HomeResume(ctx, accRating, 10); err != nil {
		t.Fatalf("HomeResume(rating) #2: %v", err)
	}
	if repo.homeResumeCalls.Load() != 2 {
		t.Fatalf("expected MaxParentalRating to bypass HomeResume cache (2 calls), got %d", repo.homeResumeCalls.Load())
	}

	// BlockedTags must bypass cache on Home and HomeNextUp.
	ht, err := svc.Home(ctx, accTags, 10)
	if err != nil {
		t.Fatalf("Home(tags) #1: %v", err)
	}
	if len(ht.Latest) != 2 {
		t.Fatalf("expected blocked-tag item 102 filtered out, got %+v", ht.Latest)
	}
	if _, err := svc.Home(ctx, accTags, 10); err != nil {
		t.Fatalf("Home(tags) #2: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 4 {
		t.Fatalf("expected BlockedTags to bypass cache (4 total calls), got %d", repo.homeFallbackCalls.Load())
	}

	if _, err := svc.HomeNextUp(ctx, accTags, 10); err != nil {
		t.Fatalf("HomeNextUp(tags) #1: %v", err)
	}
	if _, err := svc.HomeNextUp(ctx, accTags, 10); err != nil {
		t.Fatalf("HomeNextUp(tags) #2: %v", err)
	}
	if repo.homeNextUpCalls.Load() != 2 {
		t.Fatalf("expected BlockedTags to bypass HomeNextUp cache (2 calls), got %d", repo.homeNextUpCalls.Load())
	}
}

func TestHomePGCacheTTLAndBoundedLRUAndInFlightFence(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)

	// Custom clock + small bounded cap to verify TTL expiry and LRU cap.
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	svc.homeCache = newUserHomeCacheWithOptions(32, 15*time.Second, func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})

	acc := UserAccess{UserID: 1, AllLibraries: true}
	if _, err := svc.Home(ctx, acc, 10); err != nil {
		t.Fatalf("Home #1: %v", err)
	}
	if _, err := svc.Home(ctx, acc, 10); err != nil {
		t.Fatalf("Home #2: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 1 {
		t.Fatalf("expected 1 call before TTL expiry, got %d", repo.homeFallbackCalls.Load())
	}

	// Advance past 15s TTL -> must miss and reload.
	clockMu.Lock()
	now = now.Add(16 * time.Second)
	clockMu.Unlock()
	if _, err := svc.Home(ctx, acc, 10); err != nil {
		t.Fatalf("Home #3 after TTL: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 2 {
		t.Fatalf("expected 2 calls after TTL expiry, got %d", repo.homeFallbackCalls.Load())
	}

	// Bounded capacity check: insert 100 distinct users into a 32-entry (2/shard) cache.
	for uid := int64(1); uid <= 100; uid++ {
		if _, err := svc.Home(ctx, UserAccess{UserID: uid, AllLibraries: true}, 10); err != nil {
			t.Fatalf("Home(uid=%d): %v", uid, err)
		}
	}
	if got := svc.homeCache.Len(); got > 32 {
		t.Fatalf("expected bounded homeCache.Len() <= 32, got %d", got)
	}

	// Generation fence test: mutation during an in-flight PG query must prevent caching stale result.
	repo2 := newHomeCacheTestRepo()
	svc2 := NewService(NewIndex(DefaultIndexConfig()), repo2)
	var injected atomic.Bool
	repo2.onQueryHomeFallback = func() {
		if injected.CompareAndSwap(false, true) {
			svc2.ApplyPlaystate(1, 202, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 20_000})
		}
	}
	if _, err := svc2.Home(ctx, acc, 10); err != nil {
		t.Fatalf("Home with in-flight mutation: %v", err)
	}
	if svc2.homeCache.Len() != 0 {
		t.Fatalf("expected generation fence to skip caching raced result, got len=%d", svc2.homeCache.Len())
	}
	if _, err := svc2.Home(ctx, acc, 10); err != nil {
		t.Fatalf("Home after raced query: %v", err)
	}
	if repo2.homeFallbackCalls.Load() != 2 || svc2.homeCache.Len() != 1 {
		t.Fatalf("expected clean reload & cache store on retry: calls=%d len=%d",
			repo2.homeFallbackCalls.Load(), svc2.homeCache.Len())
	}
}

func TestHomePGCacheConcurrentRaceStress(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)

	const (
		numReaders = 32
		iterations = 200
	)
	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Background mutators for playstate and catalog.
	wg.Add(2)
	go func() {
		defer wg.Done()
		var step int64
		for {
			select {
			case <-stop:
				return
			default:
			}
			step++
			uid := (step % 8) + 1
			switch step % 3 {
			case 0:
				svc.ApplyPlaystate(uid, 101, UserItemSummary{
					PositionMS:     10_000 + step,
					LastPlayedUnix: 100_000 + step,
				})
			case 1:
				svc.ApplyProgressDelta(uid, 101, 20_000+step, 100_000+step)
			case 2:
				svc.InvalidateUser(uid)
			}
		}
	}()
	go func() {
		defer wg.Done()
		var step int64
		for {
			select {
			case <-stop:
				return
			default:
			}
			step++
			switch step % 3 {
			case 0:
				_ = svc.RefreshLibrary(ctx, 1)
			case 1:
				_ = svc.RefreshItems(ctx, 1, []int64{101})
			case 2:
				svc.InvalidateDetail(101)
			}
		}
	}()

	// 32 concurrent readers exercising Home, HomeResume, and HomeNextUp.
	var readersWG sync.WaitGroup
	readersWG.Add(numReaders)
	for g := 0; g < numReaders; g++ {
		uid := int64((g % 8) + 1)
		go func(userID int64) {
			defer readersWG.Done()
			acc := UserAccess{UserID: userID, AllLibraries: true}
			for i := 0; i < iterations; i++ {
				h, err := svc.Home(ctx, acc, 10)
				if err != nil {
					t.Errorf("Home(uid=%d): %v", userID, err)
					return
				}
				if len(h.Views) > 0 {
					h.Views[0].Name = "local-mutation"
				}
				if len(h.Resume) > 0 {
					h.Resume[0].Title = "local-mutation"
				}
				if _, err := svc.HomeResume(ctx, acc, 10); err != nil {
					t.Errorf("HomeResume(uid=%d): %v", userID, err)
					return
				}
				if _, err := svc.HomeNextUp(ctx, acc, 10); err != nil {
					t.Errorf("HomeNextUp(uid=%d): %v", userID, err)
					return
				}
			}
		}(uid)
	}

	readersWG.Wait()
	close(stop)
	wg.Wait()
}

func BenchmarkHomePGCached(b *testing.B) {
	ctx := context.Background()
	acc := UserAccess{UserID: 1, AllLibraries: true}

	b.Run("Uncached", func(b *testing.B) {
		repo := newHomeCacheTestRepo()
		svc := NewService(NewIndex(DefaultIndexConfig()), repo)
		svc.homeCache = nil // disable cache for baseline comparison
		if _, err := svc.Home(ctx, acc, 20); err != nil {
			b.Fatalf("warmup Home: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := svc.Home(ctx, acc, 20); err != nil {
				b.Fatalf("Home: %v", err)
			}
		}
	})

	b.Run("Cached", func(b *testing.B) {
		repo := newHomeCacheTestRepo()
		svc := NewService(NewIndex(DefaultIndexConfig()), repo)
		if _, err := svc.Home(ctx, acc, 20); err != nil {
			b.Fatalf("warmup Home: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := svc.Home(ctx, acc, 20); err != nil {
				b.Fatalf("Home: %v", err)
			}
		}
	})
}
