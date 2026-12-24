package catalog

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type homeCacheTestRepo struct {
	UnimplementedRepository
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
	onQueryHomeResume   func()
	onQueryHomeNextUp   func()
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

func (r *homeCacheTestRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return cloneLibraryViews(r.libs), nil
}

func (r *homeCacheTestRepo) GetItemDetail(_ context.Context, itemID int64) (*ItemDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.details[itemID]
	if !ok {
		return nil, ErrNotFound
	}
	return shallowCopyItemDetail(d), nil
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

func (r *homeCacheTestRepo) GetItemDetails(_ context.Context, itemIDs []int64) (map[int64]ItemDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[int64]ItemDetail, len(itemIDs))
	for _, id := range itemIDs {
		if d, ok := r.details[id]; ok {
			out[id] = *shallowCopyItemDetail(d)
		}
	}
	return out, nil
}

func (r *homeCacheTestRepo) QueryHome(_ context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, []ItemSummary, []ItemSummary, error) {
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
	if r.onQueryHomeResume != nil {
		r.onQueryHomeResume()
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return filterTestItems(r.resumeByUser[access.UserID], access, libraryIDs, limit), nil
}

func (r *homeCacheTestRepo) QueryHomeNextUp(_ context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	r.homeNextUpCalls.Add(1)
	if r.onQueryHomeNextUp != nil {
		r.onQueryHomeNextUp()
	}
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
	svc := NewService(repo)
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
	svc := NewService(repo)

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

	svc.InvalidateAllUsers()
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
	svc := NewService(repo)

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

func TestHomePGCacheKeysItemFiltersByPolicy(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(repo)

	maxRating13 := int16(13)
	maxRating18 := int16(18)
	accUnfiltered := UserAccess{UserID: 1, AllLibraries: true}
	accRating13 := UserAccess{UserID: 1, AllLibraries: true, MaxParentalRating: &maxRating13}
	accRating18 := UserAccess{UserID: 1, AllLibraries: true, MaxParentalRating: &maxRating18}
	accTags := UserAccess{UserID: 1, AllLibraries: true, BlockedTags: []string{"mature", "gore"}}
	accTagsReordered := UserAccess{UserID: 1, AllLibraries: true, BlockedTags: []string{"  GORE ", "Mature"}}

	// 1. MaxParentalRating hits homeCache on repeat Home, HomeResume, and HomeLatest calls
	// while remaining isolated from unfiltered and other rating levels.
	h1, err := svc.Home(ctx, accRating13, 10)
	if err != nil {
		t.Fatalf("Home(rating13) #1: %v", err)
	}
	if len(h1.Latest) != 2 {
		t.Fatalf("expected mature item 102 filtered out, got %+v", h1.Latest)
	}
	h2, err := svc.Home(ctx, accRating13, 10)
	if err != nil {
		t.Fatalf("Home(rating13) #2: %v", err)
	}
	if len(h2.Latest) != 2 {
		t.Fatalf("expected cached rating13 result to keep item 102 filtered, got %+v", h2.Latest)
	}
	if repo.homeFallbackCalls.Load() != 1 {
		t.Fatalf("expected MaxParentalRating to hit homeCache (1 call), got %d", repo.homeFallbackCalls.Load())
	}

	// Same user with different rating or unfiltered must use distinct policy keys and never leak.
	h18, err := svc.Home(ctx, accRating18, 10)
	if err != nil || len(h18.Latest) != 3 {
		t.Fatalf("Home(rating18): len=%d err=%v, want 3", len(h18.Latest), err)
	}
	hUnf, err := svc.Home(ctx, accUnfiltered, 10)
	if err != nil || len(hUnf.Latest) != 3 {
		t.Fatalf("Home(unfiltered): len=%d err=%v, want 3", len(hUnf.Latest), err)
	}
	if repo.homeFallbackCalls.Load() != 3 {
		t.Fatalf("expected 3 distinct policy cache entries, got %d calls", repo.homeFallbackCalls.Load())
	}

	if _, err := svc.HomeResume(ctx, accRating13, 10); err != nil {
		t.Fatalf("HomeResume(rating13) #1: %v", err)
	}
	if _, err := svc.HomeResume(ctx, accRating13, 10); err != nil {
		t.Fatalf("HomeResume(rating13) #2: %v", err)
	}
	if repo.homeResumeCalls.Load() != 1 {
		t.Fatalf("expected MaxParentalRating to hit HomeResume cache (1 call), got %d", repo.homeResumeCalls.Load())
	}

	// 2. BlockedTags hits homeCache, and equivalent normalized tag sets share the same key.
	ht1, err := svc.Home(ctx, accTags, 10)
	if err != nil {
		t.Fatalf("Home(tags) #1: %v", err)
	}
	if len(ht1.Latest) != 2 {
		t.Fatalf("expected blocked-tag item 102 filtered out, got %+v", ht1.Latest)
	}
	ht2, err := svc.Home(ctx, accTagsReordered, 10)
	if err != nil {
		t.Fatalf("Home(tags reordered) #2: %v", err)
	}
	if len(ht2.Latest) != 2 {
		t.Fatalf("expected cached blocked-tag result, got %+v", ht2.Latest)
	}
	if repo.homeFallbackCalls.Load() != 4 {
		t.Fatalf("expected normalized BlockedTags to share cache entry (4 total calls), got %d", repo.homeFallbackCalls.Load())
	}

	if _, err := svc.HomeNextUp(ctx, accTags, 10); err != nil {
		t.Fatalf("HomeNextUp(tags) #1: %v", err)
	}
	if _, err := svc.HomeNextUp(ctx, accTagsReordered, 10); err != nil {
		t.Fatalf("HomeNextUp(tags) #2: %v", err)
	}
	if repo.homeNextUpCalls.Load() != 1 {
		t.Fatalf("expected BlockedTags to hit HomeNextUp cache (1 call), got %d", repo.homeNextUpCalls.Load())
	}
}

func TestHomePGCacheTTLAndBoundedLRUAndInFlightFence(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(repo)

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
	svc2 := NewService(repo2)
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
	svc := NewService(repo)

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
		svc := NewService(repo)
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
		svc := NewService(repo)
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

func TestHomePGCachePerLibraryCatalogGenIsolation(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(repo)

	accLib1 := UserAccess{UserID: 10, AllowedLibraries: map[int64]struct{}{1: {}}}
	accLib2 := UserAccess{UserID: 20, AllowedLibraries: map[int64]struct{}{2: {}}}
	accAll := UserAccess{UserID: 30, AllLibraries: true}

	// Warm all three users across Home, HomeResume, and HomeNextUp.
	for _, acc := range []UserAccess{accLib1, accLib2, accAll} {
		if _, err := svc.Home(ctx, acc, 10); err != nil {
			t.Fatalf("warmup Home(uid=%d): %v", acc.UserID, err)
		}
		if _, err := svc.HomeResume(ctx, acc, 10); err != nil {
			t.Fatalf("warmup HomeResume(uid=%d): %v", acc.UserID, err)
		}
		if _, err := svc.HomeNextUp(ctx, acc, 10); err != nil {
			t.Fatalf("warmup HomeNextUp(uid=%d): %v", acc.UserID, err)
		}
	}
	if repo.homeFallbackCalls.Load() != 3 || repo.homeResumeCalls.Load() != 3 || repo.homeNextUpCalls.Load() != 3 {
		t.Fatalf("unexpected warmup counts: fallback=%d resume=%d nextup=%d",
			repo.homeFallbackCalls.Load(), repo.homeResumeCalls.Load(), repo.homeNextUpCalls.Load())
	}

	// Mutating Library 1 via RefreshLibrary must keep Library 2 user's HomeCache warm!
	if err := svc.RefreshLibrary(ctx, 1); err != nil {
		t.Fatalf("RefreshLibrary(1): %v", err)
	}
	if _, err := svc.Home(ctx, accLib2, 10); err != nil {
		t.Fatalf("Home(lib2) after RefreshLibrary(1): %v", err)
	}
	if _, err := svc.HomeResume(ctx, accLib2, 10); err != nil {
		t.Fatalf("HomeResume(lib2) after RefreshLibrary(1): %v", err)
	}
	if _, err := svc.HomeNextUp(ctx, accLib2, 10); err != nil {
		t.Fatalf("HomeNextUp(lib2) after RefreshLibrary(1): %v", err)
	}
	if repo.homeFallbackCalls.Load() != 3 || repo.homeResumeCalls.Load() != 3 || repo.homeNextUpCalls.Load() != 3 {
		t.Fatalf("Library 2 user cache was invalidated by Library 1 RefreshLibrary: fallback=%d resume=%d nextup=%d",
			repo.homeFallbackCalls.Load(), repo.homeResumeCalls.Load(), repo.homeNextUpCalls.Load())
	}

	// Library 1 user and AllLibraries user MUST miss after RefreshLibrary(1).
	if _, err := svc.Home(ctx, accLib1, 10); err != nil {
		t.Fatalf("Home(lib1): %v", err)
	}
	if _, err := svc.Home(ctx, accAll, 10); err != nil {
		t.Fatalf("Home(all): %v", err)
	}
	if got := repo.homeFallbackCalls.Load(); got != 5 {
		t.Fatalf("expected lib1 + all users to miss after RefreshLibrary(1), got %d calls", got)
	}

	// Mutating Library 1 via RefreshItems and InvalidateLibraryDetails must ALSO keep Library 2 warm.
	if err := svc.RefreshItems(ctx, 1, []int64{101}); err != nil {
		t.Fatalf("RefreshItems(1): %v", err)
	}
	svc.InvalidateLibraryDetails(1)
	if _, err := svc.Home(ctx, accLib2, 10); err != nil {
		t.Fatalf("Home(lib2) after RefreshItems(1): %v", err)
	}
	if got := repo.homeFallbackCalls.Load(); got != 5 {
		t.Fatalf("Library 2 user cache was invalidated by Library 1 RefreshItems/InvalidateLibraryDetails: got %d calls", got)
	}
	if _, err := svc.Home(ctx, accLib1, 10); err != nil {
		t.Fatalf("Home(lib1) after RefreshItems(1): %v", err)
	}
	if _, err := svc.Home(ctx, accAll, 10); err != nil {
		t.Fatalf("Home(all) after RefreshItems(1): %v", err)
	}
	if got := repo.homeFallbackCalls.Load(); got != 7 {
		t.Fatalf("expected lib1 + all users to miss after RefreshItems(1), got %d calls", got)
	}

	// Global invalidation via RefreshAll and RemoveLibrary invalidates Library 2 too.
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	if _, err := svc.Home(ctx, accLib2, 10); err != nil {
		t.Fatalf("Home(lib2) after RefreshAll: %v", err)
	}
	if got := repo.homeFallbackCalls.Load(); got != 8 {
		t.Fatalf("expected lib2 user to miss after RefreshAll, got %d calls", got)
	}

	svc.RemoveLibrary(999)
	if _, err := svc.Home(ctx, accLib2, 10); err != nil {
		t.Fatalf("Home(lib2) after RemoveLibrary: %v", err)
	}
	if got := repo.homeFallbackCalls.Load(); got != 9 {
		t.Fatalf("expected lib2 user to miss after RemoveLibrary, got %d calls", got)
	}
}

func TestHomePGCache4096PlaystateBuckets(t *testing.T) {
	if playstateGenBuckets != 4096 {
		t.Fatalf("playstateGenBuckets = %d, want 4096", playstateGenBuckets)
	}
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(repo)

	// User 1 and User 257 collided under the old 256-bucket table; under 4096 buckets they are distinct.
	acc1 := UserAccess{UserID: 1, AllLibraries: true}
	acc257 := UserAccess{UserID: 257, AllLibraries: true}
	acc2049 := UserAccess{UserID: 2049, AllLibraries: true}

	for _, acc := range []UserAccess{acc1, acc257, acc2049} {
		if _, err := svc.Home(ctx, acc, 10); err != nil {
			t.Fatalf("warmup Home(uid=%d): %v", acc.UserID, err)
		}
	}
	if got := repo.homeFallbackCalls.Load(); got != 3 {
		t.Fatalf("expected 3 warmup calls, got %d", got)
	}

	svc.ApplyPlaystate(1, 101, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 10_000})
	svc.ApplyProgressDelta(1, 101, 5_000, 11_000)

	if _, err := svc.Home(ctx, acc257, 10); err != nil {
		t.Fatalf("Home(257): %v", err)
	}
	if _, err := svc.Home(ctx, acc2049, 10); err != nil {
		t.Fatalf("Home(2049): %v", err)
	}
	if got := repo.homeFallbackCalls.Load(); got != 3 {
		t.Fatalf("users 257/2049 were invalidated by user 1 playstate mutation (expected 3 calls, got %d)", got)
	}

	if _, err := svc.Home(ctx, acc1, 10); err != nil {
		t.Fatalf("Home(1): %v", err)
	}
	if got := repo.homeFallbackCalls.Load(); got != 4 {
		t.Fatalf("expected user 1 to miss after ApplyPlaystate, got %d calls", got)
	}
}

func TestHomePGCacheSingleflightCoalescing(t *testing.T) {
	ctx := context.Background()
	const workers = 16

	waitCoalesced := func(coalescedFn func() int64, want int64) {
		deadline := time.Now().Add(2 * time.Second)
		for coalescedFn() < want && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}

	t.Run("Home", func(t *testing.T) {
		repo := newHomeCacheTestRepo()
		svc := NewService(repo)
		repo.onQueryHomeFallback = func() {
			waitCoalesced(svc.homeFlight.Coalesced, workers-1)
		}

		acc := UserAccess{UserID: 1, AllLibraries: true}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res, err := svc.Home(ctx, acc, 10)
				if err != nil {
					errCh <- err
					return
				}
				// Mutate returned slices to verify per-caller isolation under -race.
				if len(res.Views) > 0 {
					res.Views[0].Name = "mutated"
				}
				if len(res.Resume) > 0 {
					res.Resume[0].Title = "mutated"
				}
				if len(res.NextUp) > 0 {
					res.NextUp[0].Title = "mutated"
				}
				if len(res.Latest) > 0 {
					res.Latest[0].Title = "mutated"
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent Home: %v", err)
		}
		if got := repo.homeFallbackCalls.Load(); got != 1 {
			t.Fatalf("expected 1 coalesced QueryHomeFallback call for %d callers, got %d", workers, got)
		}
	})

	t.Run("HomeResume", func(t *testing.T) {
		repo := newHomeCacheTestRepo()
		svc := NewService(repo)
		repo.onQueryHomeResume = func() {
			waitCoalesced(svc.sectionFlight.Coalesced, workers-1)
		}

		acc := UserAccess{UserID: 1, AllLibraries: true}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				items, err := svc.HomeResume(ctx, acc, 10)
				if err != nil {
					errCh <- err
					return
				}
				if len(items) > 0 {
					items[0].Title = "mutated"
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent HomeResume: %v", err)
		}
		if got := repo.homeResumeCalls.Load(); got != 1 {
			t.Fatalf("expected 1 coalesced QueryHomeResume call for %d callers, got %d", workers, got)
		}
	})

	t.Run("HomeNextUp", func(t *testing.T) {
		repo := newHomeCacheTestRepo()
		svc := NewService(repo)
		repo.onQueryHomeNextUp = func() {
			waitCoalesced(svc.sectionFlight.Coalesced, workers-1)
		}

		acc := UserAccess{UserID: 1, AllLibraries: true}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				items, err := svc.HomeNextUp(ctx, acc, 10)
				if err != nil {
					errCh <- err
					return
				}
				if len(items) > 0 {
					items[0].Title = "mutated"
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent HomeNextUp: %v", err)
		}
		if got := repo.homeNextUpCalls.Load(); got != 1 {
			t.Fatalf("expected 1 coalesced QueryHomeNextUp call for %d callers, got %d", workers, got)
		}
	})
}

type slowBatchDetailTestRepo struct {
	*homeCacheTestRepo
	singleCalls atomic.Int64
	batchCalls  atomic.Int64
	onSingle    func()
	onBatch     func()
}

func (r *slowBatchDetailTestRepo) GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error) {
	r.singleCalls.Add(1)
	if r.onSingle != nil {
		r.onSingle()
	}
	return r.homeCacheTestRepo.GetItemDetail(ctx, itemID)
}

func (r *slowBatchDetailTestRepo) GetItemDetails(_ context.Context, itemIDs []int64) (map[int64]ItemDetail, error) {
	r.batchCalls.Add(1)
	if r.onBatch != nil {
		r.onBatch()
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[int64]ItemDetail, len(itemIDs))
	for _, id := range itemIDs {
		if d, ok := r.details[id]; ok {
			out[id] = *d
		}
	}
	return out, nil
}

func TestGetDetailsSingleflightCoalescing(t *testing.T) {
	ctx := context.Background()
	const workers = 16
	acc := UserAccess{UserID: 0, AllLibraries: true}

	t.Run("SingleItemMissCoalescesWithGetDetail", func(t *testing.T) {
		repo := &slowBatchDetailTestRepo{homeCacheTestRepo: newHomeCacheTestRepo()}
		release := make(chan struct{})
		entered := make(chan struct{}, 1)
		repo.onSingle = func() {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		svc := NewService(repo)

		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				if idx%2 == 0 {
					got, err := svc.GetDetails(ctx, acc, []int64{101})
					if err != nil {
						errCh <- err
						return
					}
					if det, ok := got[101]; !ok || det.Title != "Dune" {
						errCh <- ErrNotFound
					}
				} else {
					det, err := svc.GetDetail(ctx, acc, 101)
					if err != nil {
						errCh <- err
						return
					}
					if det.Title != "Dune" {
						errCh <- ErrNotFound
					}
				}
			}(i)
		}
		close(start)
		<-entered
		time.Sleep(20 * time.Millisecond)
		close(release)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent single-item GetDetails/GetDetail: %v", err)
		}
		if got := repo.singleCalls.Load(); got != 1 {
			t.Fatalf("expected 1 singleflight GetItemDetail call, got %d", got)
		}
		if got := repo.batchCalls.Load(); got != 0 {
			t.Fatalf("expected 0 batch GetItemDetails calls for single-item miss, got %d", got)
		}
	})

	t.Run("MultiItemMissCoalescesBatchCalls", func(t *testing.T) {
		repo := &slowBatchDetailTestRepo{homeCacheTestRepo: newHomeCacheTestRepo()}
		release := make(chan struct{})
		entered := make(chan struct{}, 1)
		repo.onBatch = func() {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		svc := NewService(repo)

		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				got, err := svc.GetDetails(ctx, acc, []int64{101, 202})
				if err != nil {
					errCh <- err
					return
				}
				if len(got) != 2 {
					errCh <- ErrNotFound
				}
			}()
		}
		close(start)
		<-entered
		time.Sleep(20 * time.Millisecond)
		close(release)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent multi-item GetDetails: %v", err)
		}
		if got := repo.batchCalls.Load(); got != 1 {
			t.Fatalf("expected 1 coalesced batch GetItemDetails call, got %d", got)
		}
	})
}

func TestLatestShelfFencesAndIsolation(t *testing.T) {
	repo := newHomeCacheTestRepo()
	svc := NewService(repo)
	access := UserAccess{UserID: 1, AllLibraries: true}
	load := func(a UserAccess, limit int, calls int64) []ItemSummary {
		t.Helper()
		got, err := svc.HomeLatest(t.Context(), a, limit)
		if err != nil || len(got) == 0 || repo.homeLatestCalls.Load() != calls {
			t.Fatalf("Latest returned %d items, calls=%d want=%d err=%v", len(got), repo.homeLatestCalls.Load(), calls, err)
		}
		return got
	}
	items := load(access, 10, 1)
	items[0].Tags[0] = "changed"
	items[0].UserState.Watched = true
	if got := load(access, 10, 1); got[0].Tags[0] != "sci-fi" || got[0].UserState.Watched {
		t.Fatal("cached data mutated")
	}
	other := UserAccess{UserID: 2, AllLibraries: true}
	load(other, 10, 2)
	svc.ApplyPlaystate(1, 101, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 10000})
	if !load(access, 10, 3)[0].UserState.Watched || load(other, 10, 3)[0].UserState.Watched {
		t.Fatal("playstate leaked between users")
	}
	svc.InvalidateLibraryDetails(1)
	load(access, 10, 4)
	limited := UserAccess{UserID: 1, AllowedLibraries: map[int64]struct{}{2: {}}}
	if got := load(limited, 10, 5); len(got) != 1 || got[0].LibraryID != 2 {
		t.Fatal("library grant changed without filtering")
	}
	access.BlockedTags = []string{"mature"}
	for _, n := range []int64{6, 6} {
		if len(load(access, 10, n)) != 2 {
			t.Fatal("blocked tag bypassed")
		}
	}
	load(other, 101, 7)
	load(other, 101, 8)
}

type sharedLatestTestRepo struct {
	*homeCacheTestRepo
	overlayCalls atomic.Int64
	userWatched  map[int64]map[int64]bool
}

func (r *sharedLatestTestRepo) LoadUserStatesForSummaries(_ context.Context, userID int64, items []ItemSummary) error {
	r.overlayCalls.Add(1)
	w := r.userWatched[userID]
	for i := range items {
		if w[items[i].ID] {
			items[i].UserState.Watched = true
			items[i].UserState.PlayCount = 1
		}
	}
	return nil
}

func TestSharedHomeLatestCrossUserAndPerLibraryInvalidation(t *testing.T) {
	base := newHomeCacheTestRepo()
	repo := &sharedLatestTestRepo{
		homeCacheTestRepo: base,
		userWatched: map[int64]map[int64]bool{
			1: {101: true},
			2: {201: true},
		},
	}
	svc := NewService(repo)
	ctx := t.Context()

	// 20 distinct users with the same library grant must share a single QueryHomeLatest base scan.
	for uid := int64(1); uid <= 20; uid++ {
		got, err := svc.HomeLatest(ctx, UserAccess{UserID: uid, AllLibraries: true}, 10)
		if err != nil || len(got) == 0 {
			t.Fatalf("HomeLatest(uid=%d) = (%d, %v)", uid, len(got), err)
		}
		if uid == 1 && !got[0].UserState.Watched {
			t.Fatalf("expected user 1 item %d watched", got[0].ID)
		}
		if uid == 2 && got[0].UserState.Watched {
			t.Fatalf("user 1 watched state leaked to user 2")
		}
	}
	if calls := repo.homeLatestCalls.Load(); calls != 1 {
		t.Fatalf("QueryHomeLatest calls across 20 users = %d, want 1", calls)
	}
	if ov := repo.overlayCalls.Load(); ov != 20 {
		t.Fatalf("LoadUserStatesForSummaries calls = %d, want 20", ov)
	}

	// Prime detailCache for item 101 (library 1) and HomeLatest for a library-2-only user.
	if _, err := svc.GetDetail(ctx, UserAccess{UserID: 1, AllLibraries: true}, 101); err != nil {
		t.Fatalf("GetDetail(101): %v", err)
	}
	lib2Access := UserAccess{UserID: 99, AllowedLibraries: map[int64]struct{}{2: {}}}
	if _, err := svc.HomeLatest(ctx, lib2Access, 10); err != nil {
		t.Fatalf("HomeLatest(lib2): %v", err)
	}
	callsBefore := repo.homeLatestCalls.Load()

	// Invalidating item 101 (in library 1) must NOT invalidate library 2's HomeLatest cache.
	svc.InvalidateDetail(101)
	if _, err := svc.HomeLatest(ctx, lib2Access, 10); err != nil {
		t.Fatalf("HomeLatest(lib2 after lib1 invalidate): %v", err)
	}
	if repo.homeLatestCalls.Load() != callsBefore {
		t.Fatalf("InvalidateDetail(lib1 item) unexpectedly evicted lib2 HomeLatest cache")
	}

	// Users with the same item-filter policy share a single QueryHomeLatest base scan,
	// isolated from unfiltered users.
	max13 := int16(13)
	callsBeforeFilter := repo.homeLatestCalls.Load()
	for uid := int64(50); uid <= 55; uid++ {
		got, err := svc.HomeLatest(ctx, UserAccess{UserID: uid, AllLibraries: true, MaxParentalRating: &max13}, 10)
		if err != nil || len(got) != 2 {
			t.Fatalf("filtered HomeLatest(uid=%d) = (%d, %v), want 2", uid, len(got), err)
		}
	}
	if repo.homeLatestCalls.Load() != callsBeforeFilter+1 {
		t.Fatalf("expected 1 shared filtered QueryHomeLatest call across 6 users, got %d", repo.homeLatestCalls.Load()-callsBeforeFilter)
	}
}

func TestHomeCacheDefaultSafetyTTLExpiresAbandonedResume(t *testing.T) {
	if defaultHomeCacheTTL <= 0 || defaultHomeCacheTTL > 2*time.Minute {
		t.Fatalf("defaultHomeCacheTTL = %v, want bounded positive safety TTL <= 2m", defaultHomeCacheTTL)
	}

	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(repo)
	var nowMu sync.Mutex
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	svc.homeCache = newUserHomeCacheWithOptions(defaultHomeCacheCap, defaultHomeCacheTTL, func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	})

	acc := UserAccess{UserID: 1, AllLibraries: true}
	h1, err := svc.Home(ctx, acc, 10)
	if err != nil || len(h1.Resume) != 1 || h1.Resume[0].UserState.PositionMS != 12_000 {
		t.Fatalf("initial Home = (%+v, %v), want PositionMS=12000", h1.Resume, err)
	}

	// Simulate abandoned playback flushed to PG without a Stop transition:
	// backing repo now has PositionMS=95_000 while cache still holds 12_000.
	repo.mu.Lock()
	repo.resumeByUser[1][0].UserState.PositionMS = 95_000
	repo.mu.Unlock()

	// Advancing past defaultHomeCacheTTL guarantees stale resume never persists permanently.
	nowMu.Lock()
	now = now.Add(defaultHomeCacheTTL + time.Second)
	nowMu.Unlock()

	h2, err := svc.Home(ctx, acc, 10)
	if err != nil || len(h2.Resume) != 1 || h2.Resume[0].UserState.PositionMS != 95_000 {
		t.Fatalf("Home after safety TTL = (%+v, %v), want flushed PositionMS=95000", h2.Resume, err)
	}
}

