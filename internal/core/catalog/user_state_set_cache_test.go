package catalog

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/search"
)

type countingUserSetSearchStore struct {
	*stubSearchStore
	watchedCalls  atomic.Int64
	favoriteCalls atomic.Int64
	watchedIDs    []int64
	favoriteIDs   []int64
}

func (s *countingUserSetSearchStore) FetchUserWatchedItemIDs(_ context.Context, _ int64, _ []int64) ([]int64, error) {
	s.watchedCalls.Add(1)
	return slices.Clone(s.watchedIDs), nil
}

func (s *countingUserSetSearchStore) FetchUserFavoriteItemIDs(_ context.Context, _ int64, _ []int64) ([]int64, error) {
	s.favoriteCalls.Add(1)
	return slices.Clone(s.favoriteIDs), nil
}

type recordingGridEngine struct {
	stubSearchEngine
	lastQuery search.GridQuery
}

func (e *recordingGridEngine) QueryGrid(_ context.Context, q search.GridQuery) ([]search.Summary, int, error) {
	e.gridCalls++
	e.lastQuery = q
	return nil, 0, nil
}

type countingUserSetRepo struct {
	*memRepo
	*countingUserSetSearchStore
}

func TestUserStateSetCacheHitsInvalidatesAndAppliesWriteThrough(t *testing.T) {
	base := newMemRepo()
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 3}, nil)

	cs := &countingUserSetSearchStore{
		stubSearchStore: &stubSearchStore{activeLibs: []int64{1}},
		watchedIDs:      []int64{30, 10, 10},
		favoriteIDs:     []int64{20, 10},
	}
	repo := &countingUserSetRepo{memRepo: base, countingUserSetSearchStore: cs}
	eng := &recordingGridEngine{stubSearchEngine: stubSearchEngine{ready: true}}

	idx := NewIndex(DefaultIndexConfig())
	svc := NewService(idx, repo)
	svc.SetSearchEngine(eng)

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	svc.userSetCache = newUserStateSetCacheWithOptions(64, 15*time.Second, func() time.Time { return now })

	ctx := context.Background()
	acc := allAccess(7)
	boolTrue := true
	boolFalse := false

	// 1. First Watched=true page loads from PG, normalizes/sorts/deduplicates, and caches.
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Watched:    &boolTrue,
		Offset:     0,
		Limit:      20,
	}); err != nil {
		t.Fatalf("page 1 Watched=true: %v", err)
	}
	if cs.watchedCalls.Load() != 1 {
		t.Fatalf("expected 1 PG watched fetch, got %d", cs.watchedCalls.Load())
	}
	if eng.lastQuery.IncludeIDs == nil || !slices.Equal(*eng.lastQuery.IncludeIDs, []int64{10, 30}) {
		t.Fatalf("unexpected normalized IncludeIDs: %v", eng.lastQuery.IncludeIDs)
	}

	// 2. Second page (offset=20) reuses cached watched set with ZERO PG queries.
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Watched:    &boolTrue,
		Offset:     20,
		Limit:      20,
	}); err != nil {
		t.Fatalf("page 2 Watched=true: %v", err)
	}
	if cs.watchedCalls.Load() != 1 {
		t.Fatalf("expected cache hit (still 1 PG fetch), got %d", cs.watchedCalls.Load())
	}

	// 3. Playstate delta bumps userInvalidGen -> next query refreshes and reflects new watched item.
	idx.ApplyUserStateDelta(7, 40, UserItemSummary{Watched: true})
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Watched:    &boolTrue,
		Offset:     0,
		Limit:      20,
	}); err != nil {
		t.Fatalf("after ApplyUserStateDelta: %v", err)
	}
	if cs.watchedCalls.Load() != 2 {
		t.Fatalf("expected invalidation on ApplyUserStateDelta (2 PG fetches), got %d", cs.watchedCalls.Load())
	}
	if eng.lastQuery.IncludeIDs == nil || !slices.Equal(*eng.lastQuery.IncludeIDs, []int64{10, 30, 40}) {
		t.Fatalf("expected write-through watched ID 40 in IncludeIDs, got %v", eng.lastQuery.IncludeIDs)
	}

	// 4. Watched=false + Favorite=false unions both cached sets without mutating cached slices.
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Watched:    &boolFalse,
		Favorite:   &boolFalse,
		Limit:      20,
	}); err != nil {
		t.Fatalf("Watched=false + Favorite=false: %v", err)
	}
	if cs.watchedCalls.Load() != 2 || cs.favoriteCalls.Load() != 1 {
		t.Fatalf("unexpected fetch counts: watched=%d favorite=%d", cs.watchedCalls.Load(), cs.favoriteCalls.Load())
	}
	if !slices.Equal(eng.lastQuery.ExcludeIDs, []int64{10, 20, 30, 40}) {
		t.Fatalf("expected sorted union ExcludeIDs [10 20 30 40], got %v", eng.lastQuery.ExcludeIDs)
	}

	// 5. Watched=true + Favorite=true intersects cleanly.
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Watched:    &boolTrue,
		Favorite:   &boolTrue,
		Limit:      20,
	}); err != nil {
		t.Fatalf("Watched=true + Favorite=true: %v", err)
	}
	if eng.lastQuery.IncludeIDs == nil || !slices.Equal(*eng.lastQuery.IncludeIDs, []int64{10}) {
		t.Fatalf("expected intersection IncludeIDs [10], got %v", eng.lastQuery.IncludeIDs)
	}

	// 6. Library catalog invalidation evicts cached set.
	svc.InvalidateLibraryDetails(1)
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Favorite:   &boolTrue,
		Limit:      20,
	}); err != nil {
		t.Fatalf("after InvalidateLibraryDetails: %v", err)
	}
	if cs.favoriteCalls.Load() != 2 {
		t.Fatalf("expected invalidation on InvalidateLibraryDetails (2 favorite fetches), got %d", cs.favoriteCalls.Load())
	}

	// 7. Safety TTL expiration evicts cached set.
	now = now.Add(16 * time.Second)
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Favorite:   &boolTrue,
		Limit:      20,
	}); err != nil {
		t.Fatalf("after TTL expiry: %v", err)
	}
	if cs.favoriteCalls.Load() != 3 {
		t.Fatalf("expected invalidation after TTL expiry (3 favorite fetches), got %d", cs.favoriteCalls.Load())
	}
}
