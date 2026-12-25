package catalog

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/search"
)

func TestEntityRBACAndFilteredPushdownSQL(t *testing.T) {
	maxRating := int16(12)
	restricted := UserAccess{
		UserID:            7,
		AllLibraries:      false,
		AllowedLibraries:  map[int64]struct{}{10: {}, 20: {}},
		MaxParentalRating: &maxRating,
		BlockedTags:       []string{"NSFW"},
	}

	// Empty allowed library set must short-circuit with ok=false (returns ErrNotFound / empty list).
	if _, _, ok := buildGetEntitySQL(UserAccess{UserID: 7}, 99); ok {
		t.Fatal("expected buildGetEntitySQL to reject empty library access")
	}
	if _, _, ok := buildListEntitiesFilteredSQL(UserAccess{UserID: 7}, "person", "", "", 20, 0); ok {
		t.Fatal("expected buildListEntitiesFilteredSQL to reject empty library access")
	}

	getQ, getArgs, ok := buildGetEntitySQL(restricted, 99)
	if !ok {
		t.Fatal("expected buildGetEntitySQL ok=true")
	}
	for _, want := range []string{
		"EXISTS (",
		"FROM item_entities ie",
		"JOIN catalog_items ci ON ci.id = ie.item_id",
		"ci.deleted_at IS NULL",
		"l.deleted_at IS NULL",
		"ci.library_id = ANY(",
		"ci.parental_rating <=",
	} {
		if !strings.Contains(getQ, want) {
			t.Fatalf("buildGetEntitySQL missing %q:\n%s", want, getQ)
		}
	}
	if len(getArgs) < 4 || getArgs[0] != int64(99) {
		t.Fatalf("unexpected buildGetEntitySQL args: %v", getArgs)
	}

	listQ, listArgs, ok := buildListEntitiesFilteredSQL(restricted, "Person", "Vill", "De", 25, 50)
	if !ok {
		t.Fatal("expected buildListEntitiesFilteredSQL ok=true")
	}
	for _, want := range []string{
		`e.norm_name COLLATE "C" >=`,
		`e.norm_name COLLATE "C" <`,
		`strpos(e.norm_name,`,
		`strpos(lower(e.name),`,
		`ORDER BY norm_name COLLATE "C", id`,
	} {
		if !strings.Contains(listQ, want) {
			t.Fatalf("buildListEntitiesFilteredSQL missing %q:\n%s", want, listQ)
		}
	}
	foundPrefixLo, foundPrefixHi, foundSearch := false, false, false
	for _, a := range listArgs {
		switch a {
		case "de":
			foundPrefixLo = true
		case "df":
			foundPrefixHi = true
		case "vill":
			foundSearch = true
		}
	}
	if !foundPrefixLo || !foundPrefixHi || !foundSearch {
		t.Fatalf("unexpected filter args %v (want de, df, vill)", listArgs)
	}
}

type plainEntityRepo struct {
	UnimplementedRepository
	entities   []EntitySummary
	lastAccess UserAccess
}

func (r *plainEntityRepo) GetEntity(_ context.Context, access UserAccess, entityID int64) (EntitySummary, error) {
	r.lastAccess = access
	for _, e := range r.entities {
		if e.ID == entityID {
			return e, nil
		}
	}
	return EntitySummary{}, ErrNotFound
}

func (r *plainEntityRepo) ListEntities(_ context.Context, _ UserAccess, kind string, _, _ int) ([]EntitySummary, int, error) {
	var out []EntitySummary
	for _, e := range r.entities {
		if kind == "" || e.Kind == kind {
			out = append(out, e)
		}
	}
	return out, len(out), nil
}

func TestServiceEntityRBACAndFilteredFallback(t *testing.T) {
	ctx := context.Background()
	repo := &plainEntityRepo{
		entities: []EntitySummary{
			{ID: 1, Kind: "person", Name: "Denis Villeneuve"},
			{ID: 2, Kind: "person", Name: "David Lynch"},
			{ID: 3, Kind: "person", Name: "Christopher Nolan"},
		},
	}
	svc := NewService(repo)
	acc := UserAccess{UserID: 42, AllLibraries: true}

	ent, err := svc.GetEntity(ctx, acc, 1)
	if err != nil || ent.Name != "Denis Villeneuve" || repo.lastAccess.UserID != 42 {
		t.Fatalf("GetEntity = (%+v, %v), lastAccess=%+v", ent, err, repo.lastAccess)
	}

	got, total, err := svc.ListEntitiesFiltered(ctx, acc, "person", "vill", "d", 10, 0)
	if err != nil || total != 1 || len(got) != 1 || got[0].ID != 1 {
		t.Fatalf("ListEntitiesFiltered fallback = (%+v, total=%d, err=%v), want [Denis Villeneuve]", got, total, err)
	}
}

func TestIdentityGraphMergeSQLContractsAndHelpers(t *testing.T) {
	for _, want := range []string{"FROM unnest(", "ORDER BY u.user_id ASC", "ON CONFLICT (user_id, item_id) DO UPDATE"} {
		if !strings.Contains(mergeUserItemStateBatchSQL, want) {
			t.Fatalf("mergeUserItemStateBatchSQL missing %q:\n%s", want, mergeUserItemStateBatchSQL)
		}
	}
	for _, want := range []string{"FROM user_container_state", "FROM catalog_orderings", "JOIN user_item_state"} {
		if !strings.Contains(collectContainerAffectedUsersSQL, want) {
			t.Fatalf("collectContainerAffectedUsersSQL missing %q:\n%s", want, collectContainerAffectedUsersSQL)
		}
	}
	merged := mergeSortedUniqueIDs([]int64{9, 2, 0, -1, 5}, []int64{5, 1, 9, 3})
	if !slices.Equal(merged, []int64{1, 2, 3, 5, 9}) {
		t.Fatalf("mergeSortedUniqueIDs = %v, want [1 2 3 5 9]", merged)
	}
}

func TestPeopleCTEOmitsRedundantExactSort(t *testing.T) {
	q, _, ok := buildCatalogSuggestionsSQL(UserAccess{AllLibraries: true}, "alice", []string{"action"}, true, false)
	if !ok {
		t.Fatal("expected ok=true")
	}
	peopleStart := strings.Index(q, "people AS (")
	peopleEnd := strings.Index(q[peopleStart:], "),")
	if peopleStart < 0 || peopleEnd < 0 {
		t.Fatalf("people CTE not found in:\n%s", q)
	}
	peopleSQL := q[peopleStart : peopleStart+peopleEnd]
	if strings.Contains(peopleSQL, "ORDER BY exact DESC") {
		t.Fatalf("peopleCTE must not include redundant exact DESC (breaks index early-stop):\n%s", peopleSQL)
	}
	if !strings.Contains(peopleSQL, `ORDER BY e.norm_name COLLATE "C", e.id LIMIT`) {
		t.Fatalf("peopleCTE missing COLLATE C ordered LIMIT:\n%s", peopleSQL)
	}
}

type spyHomeBatchRepo struct {
	UnimplementedRepository
	mu              sync.Mutex
	libs            []LibraryView
	latestCalls     int
	userBatchCalls  int
	resumeCalls     int
	nextUpCalls     int
	userStatesCalls int
}

func (r *spyHomeBatchRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	return slices.Clone(r.libs), nil
}

func (r *spyHomeBatchRepo) QueryHomeLatest(context.Context, UserAccess, []int64, int) ([]ItemSummary, error) {
	r.mu.Lock()
	r.latestCalls++
	r.mu.Unlock()
	return []ItemSummary{{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune"}}, nil
}

func (r *spyHomeBatchRepo) LoadUserStatesForSummaries(_ context.Context, _ int64, items []ItemSummary) error {
	r.mu.Lock()
	r.userStatesCalls++
	r.mu.Unlock()
	for i := range items {
		items[i].UserState.Favorite = true
	}
	return nil
}

func (r *spyHomeBatchRepo) QueryHomeUserBatch(_ context.Context, access UserAccess, _ []int64, _ int, latest []ItemSummary) ([]ItemSummary, []ItemSummary, error) {
	r.mu.Lock()
	r.userBatchCalls++
	r.mu.Unlock()
	for i := range latest {
		latest[i].UserState.PlayCount = int32(access.UserID)
	}
	return []ItemSummary{{ID: 201, LibraryID: 1, Kind: KindMovie, Title: "ResumeFilm"}},
		[]ItemSummary{{ID: 301, LibraryID: 1, Kind: KindEpisode, Title: "NextEp"}}, nil
}

func (r *spyHomeBatchRepo) QueryHomeResume(context.Context, UserAccess, []int64, int) ([]ItemSummary, error) {
	r.mu.Lock()
	r.resumeCalls++
	r.mu.Unlock()
	return nil, nil
}

func (r *spyHomeBatchRepo) QueryHomeNextUp(context.Context, UserAccess, []int64, int) ([]ItemSummary, error) {
	r.mu.Lock()
	r.nextUpCalls++
	r.mu.Unlock()
	return nil, nil
}

func TestHomeUsesCoalescedUserBatch(t *testing.T) {
	ctx := context.Background()
	repo := &spyHomeBatchRepo{libs: []LibraryView{{ID: 1, Name: "Movies", Kind: LibraryKindMovie}}}
	svc := NewService(repo)

	u1 := UserAccess{UserID: 11, AllLibraries: true}
	res1, err := svc.Home(ctx, u1, 20)
	if err != nil {
		t.Fatalf("Home(u1): %v", err)
	}
	if len(res1.Resume) != 1 || len(res1.NextUp) != 1 || len(res1.Latest) != 1 || res1.Latest[0].UserState.PlayCount != 11 {
		t.Fatalf("unexpected Home(u1) result: %+v", res1)
	}

	u2 := UserAccess{UserID: 22, AllLibraries: true}
	res2, err := svc.Home(ctx, u2, 20)
	if err != nil {
		t.Fatalf("Home(u2): %v", err)
	}
	if len(res2.Latest) != 1 || res2.Latest[0].UserState.PlayCount != 22 {
		t.Fatalf("unexpected Home(u2) latest: %+v", res2.Latest)
	}

	if repo.latestCalls != 1 {
		t.Fatalf("QueryHomeLatest calls = %d, want 1 (shared across users)", repo.latestCalls)
	}
	if repo.userBatchCalls != 2 {
		t.Fatalf("QueryHomeUserBatch calls = %d, want 2 (1 pipelined batch per user)", repo.userBatchCalls)
	}
	if repo.resumeCalls != 0 || repo.nextUpCalls != 0 || repo.userStatesCalls != 0 {
		t.Fatalf("expected 0 unbatched calls, got resume=%d nextUp=%d userStates=%d", repo.resumeCalls, repo.nextUpCalls, repo.userStatesCalls)
	}
}

type spyAnalyticsRepo struct {
	UnimplementedRepository
	libs            []LibraryView
	genreCardsCalls atomic.Int32
	facetsCalls     atomic.Int32
	recsCalls       atomic.Int32
	userStatesCalls atomic.Int32
}

func (r *spyAnalyticsRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	return slices.Clone(r.libs), nil
}

func (r *spyAnalyticsRepo) QueryGenreCards(context.Context, UserAccess, []int64) ([]GenreCardSummary, error) {
	r.genreCardsCalls.Add(1)
	return []GenreCardSummary{{Name: "sci-fi", Count: 12}}, nil
}

func (r *spyAnalyticsRepo) QueryFacets(context.Context, UserAccess, []int64, []ItemKind) (CatalogFacets, error) {
	r.facetsCalls.Add(1)
	return CatalogFacets{Genres: []string{"sci-fi"}, Tags: []string{"hdr"}, Years: []int{2024}}, nil
}

func (r *spyAnalyticsRepo) QueryRecommendations(context.Context, UserAccess, []int64, int64) ([]ItemSummary, error) {
	r.recsCalls.Add(1)
	return []ItemSummary{{ID: 500, LibraryID: 1, Kind: KindMovie, Title: "Arrival"}}, nil
}

func (r *spyAnalyticsRepo) LoadUserStatesForSummaries(_ context.Context, userID int64, items []ItemSummary) error {
	r.userStatesCalls.Add(1)
	for i := range items {
		items[i].UserState.PlayCount = int32(userID)
	}
	return nil
}

func TestQueryCacheGenreCardsFacetsAndRecommendations(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	repo := &spyAnalyticsRepo{
		libs: []LibraryView{
			{ID: 1, Name: "Movies", Kind: LibraryKindMovie},
			{ID: 2, Name: "TV", Kind: LibraryKindTV},
		},
	}
	svc := NewService(repo)
	svc.queryCache = newCatalogQueryCache(30*time.Second, func() time.Time { return now })

	u1 := UserAccess{UserID: 1, AllLibraries: true}
	u2 := UserAccess{UserID: 2, AllLibraries: true}

	// 1. GenreCards: cached across calls & users, invalidated by RefreshLibrary and TTL.
	c1, err := svc.ListGenreCards(ctx, u1)
	if err != nil || len(c1) != 1 {
		t.Fatalf("ListGenreCards #1: %v, %v", c1, err)
	}
	c1[0].Name = "mutated"
	c2, err := svc.ListGenreCards(ctx, u2)
	if err != nil || c2[0].Name != "sci-fi" {
		t.Fatalf("ListGenreCards #2 (isolation): %+v, %v", c2, err)
	}
	if repo.genreCardsCalls.Load() != 1 {
		t.Fatalf("QueryGenreCards calls = %d, want 1", repo.genreCardsCalls.Load())
	}
	_ = svc.RefreshLibrary(ctx, 1)
	if _, err := svc.ListGenreCards(ctx, u1); err != nil {
		t.Fatalf("ListGenreCards after RefreshLibrary: %v", err)
	}
	if repo.genreCardsCalls.Load() != 2 {
		t.Fatalf("QueryGenreCards after RefreshLibrary = %d, want 2", repo.genreCardsCalls.Load())
	}

	// 2. Facets: scoped to library 1 so RefreshLibrary(2) does not evict library 1 facets!
	f1, err := svc.ListFacets(ctx, u1, 1, []ItemKind{KindMovie})
	if err != nil || len(f1.Genres) != 1 {
		t.Fatalf("ListFacets #1: %+v, %v", f1, err)
	}
	_ = svc.RefreshLibrary(ctx, 2)
	if _, err := svc.ListFacets(ctx, u1, 1, []ItemKind{KindMovie}); err != nil {
		t.Fatalf("ListFacets #2: %v", err)
	}
	if repo.facetsCalls.Load() != 1 {
		t.Fatalf("QueryFacets calls after unrelated lib 2 refresh = %d, want 1", repo.facetsCalls.Load())
	}
	now = now.Add(31 * time.Second)
	if _, err := svc.ListFacets(ctx, u1, 1, []ItemKind{KindMovie}); err != nil {
		t.Fatalf("ListFacets after TTL: %v", err)
	}
	if repo.facetsCalls.Load() != 2 {
		t.Fatalf("QueryFacets calls after TTL = %d, want 2", repo.facetsCalls.Load())
	}

	// 3. Recommendations: same user repeat hit = 0 DB calls; second user reuses static ranking (1 QueryRecommendations total, 2 LoadUserStatesForSummaries).
	r1, err := svc.ListRecommendations(ctx, u1, 99)
	if err != nil || len(r1) != 1 || r1[0].UserState.PlayCount != 1 {
		t.Fatalf("ListRecommendations(u1 #1) = %+v, %v", r1, err)
	}
	if _, err := svc.ListRecommendations(ctx, u1, 99); err != nil {
		t.Fatalf("ListRecommendations(u1 #2): %v", err)
	}
	r2, err := svc.ListRecommendations(ctx, u2, 99)
	if err != nil || len(r2) != 1 || r2[0].UserState.PlayCount != 2 {
		t.Fatalf("ListRecommendations(u2 #1) = %+v, %v", r2, err)
	}
	if repo.recsCalls.Load() != 1 {
		t.Fatalf("QueryRecommendations calls across u1+u2 = %d, want 1 (static ranking reused)", repo.recsCalls.Load())
	}
	if repo.userStatesCalls.Load() != 2 {
		t.Fatalf("LoadUserStatesForSummaries calls = %d, want 2 (1 per user)", repo.userStatesCalls.Load())
	}
	// Playstate invalidation for u1 refreshes u1's UserState without re-running QueryRecommendations!
	svc.InvalidateUser(1)
	if _, err := svc.ListRecommendations(ctx, u1, 99); err != nil {
		t.Fatalf("ListRecommendations(u1 post-InvalidateUser): %v", err)
	}
	if repo.recsCalls.Load() != 1 || repo.userStatesCalls.Load() != 3 {
		t.Fatalf("post-InvalidateUser: recsCalls=%d userStatesCalls=%d, want (1, 3)", repo.recsCalls.Load(), repo.userStatesCalls.Load())
	}
}

type timestampedStubSearchStore struct {
	mu           sync.Mutex
	now          time.Time
	docs         map[int64]search.Document
	updatedAt    map[int64]time.Time
	deleted      map[int64]bool
	fetchByIDs   int
	fetchWithTS  int
	sweepPageCnt int
}

func (s *timestampedStubSearchStore) SearchServerNow(context.Context) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now, nil
}

func (s *timestampedStubSearchStore) FetchSearchItemIDsUpdatedSince(context.Context, time.Time, int) ([]int64, []int64, time.Time, error) {
	return nil, nil, s.now, nil
}

func (s *timestampedStubSearchStore) FetchSearchDocsByItemIDs(_ context.Context, itemIDs []int64) ([]search.Document, []int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchByIDs += len(itemIDs)
	var out []search.Document
	var missing []int64
	for _, id := range itemIDs {
		if d, ok := s.docs[id]; ok && !s.deleted[id] {
			out = append(out, d)
		} else {
			missing = append(missing, id)
		}
	}
	return out, missing, nil
}

func (s *timestampedStubSearchStore) FetchSearchDocsWithTimestampsByItemIDs(_ context.Context, itemIDs []int64) ([]search.Document, map[int64]time.Time, []int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchWithTS += len(itemIDs)
	var out []search.Document
	var missing []int64
	ts := make(map[int64]time.Time, len(itemIDs))
	for _, id := range itemIDs {
		if d, ok := s.docs[id]; ok && !s.deleted[id] {
			out = append(out, d)
			ts[id] = s.updatedAt[id]
		} else {
			missing = append(missing, id)
		}
	}
	return out, ts, missing, nil
}

func (s *timestampedStubSearchStore) FetchSearchItemRowsUpdatedPage(_ context.Context, afterUpdatedAt time.Time, afterItemID int64, limit int) ([]searchSweepRow, searchSweepCursor, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepPageCnt++
	var rows []searchSweepRow
	for id, ts := range s.updatedAt {
		if ts.After(afterUpdatedAt) || (ts.Equal(afterUpdatedAt) && id > afterItemID) {
			rows = append(rows, searchSweepRow{ItemID: id, UpdatedAt: ts, Deleted: s.deleted[id]})
		}
	}
	slices.SortFunc(rows, func(a, b searchSweepRow) int {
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
	if len(rows) > limit {
		rows = rows[:limit]
	}
	cursor := searchSweepCursor{UpdatedAt: afterUpdatedAt, ItemID: afterItemID}
	if len(rows) > 0 {
		last := rows[len(rows)-1]
		cursor = searchSweepCursor{UpdatedAt: last.UpdatedAt, ItemID: last.ItemID}
	}
	return rows, cursor, s.now, nil
}

func (s *timestampedStubSearchStore) FetchSearchDocsPage(_ context.Context, _ int64, afterItemID int64, _ int) ([]search.Document, int64, error) {
	if afterItemID > 0 {
		return nil, afterItemID, nil
	}
	return nil, 0, nil
}

func (s *timestampedStubSearchStore) ListActiveSearchLibraryIDs(context.Context) ([]int64, error) {
	return []int64{1}, nil
}

func (s *timestampedStubSearchStore) LoadItemSummariesByIDs(context.Context, UserAccess, []int64) ([]ItemSummary, error) {
	return nil, nil
}

func TestSearchSyncerDeltaTrackingSkipsRedundantSweepReindex(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	store := &timestampedStubSearchStore{
		now:       t0,
		docs:      make(map[int64]search.Document),
		updatedAt: make(map[int64]time.Time),
		deleted:   make(map[int64]bool),
	}
	eng := search.NewClient(search.Config{})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	syncer := NewSearchSyncer(store, eng, SearchSyncerConfig{BatchSize: 64, SweepPageSize: 128})
	// Initial FullRebuild sets watermark = t0.
	if err := syncer.Sync(ctx); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	// Simulate 50 items arriving via bulk scan EnqueueDelta at t0 + 1m.
	t1 := t0.Add(time.Minute)
	store.mu.Lock()
	store.now = t1
	var deltaIDs []int64
	for id := int64(1); id <= 50; id++ {
		store.docs[id] = search.Document{ItemID: id, LibraryID: 1, Kind: "movie", Title: "Delta Title"}
		store.updatedAt[id] = t1
		deltaIDs = append(deltaIDs, id)
	}
	store.mu.Unlock()

	syncer.EnqueueDelta(CatalogDelta{LibraryID: 1, ItemIDs: deltaIDs})
	if err := syncer.Sync(ctx); err != nil {
		t.Fatalf("delta Sync: %v", err)
	}
	if store.fetchWithTS != 50 {
		t.Fatalf("fetchWithTS = %d, want 50", store.fetchWithTS)
	}

	// 5 minutes later, SweepUpdated runs with 1 untouched batch (items 1..49) and 1 item (50) modified again at t2 > t1.
	t2 := t0.Add(5 * time.Minute)
	store.mu.Lock()
	store.now = t2
	store.docs[50] = search.Document{ItemID: 50, LibraryID: 1, Kind: "movie", Title: "Updated Title Fifty"}
	store.updatedAt[50] = t2
	store.mu.Unlock()

	if err := syncer.SweepUpdated(ctx); err != nil {
		t.Fatalf("SweepUpdated: %v", err)
	}
	// Items 1..49 MUST be skipped (already delta-indexed at t1); ONLY item 50 is fetched during SweepUpdated!
	if store.fetchByIDs != 1 {
		t.Fatalf("SweepUpdated FetchSearchDocsByItemIDs count = %d, want 1 (items 1..49 skipped via deltaIndexed)", store.fetchByIDs)
	}
	// Pruned after watermark advanced to t2 (t1 < t2 - 10s).
	if len(syncer.deltaIndexed) != 0 {
		t.Fatalf("expected deltaIndexed pruned after watermark advance, got %d entries", len(syncer.deltaIndexed))
	}
	ids, err := eng.Search(ctx, search.SearchQuery{
		Q:      "Updated Title Fifty",
		Access: search.AccessFilter{AllLibraries: true},
		Limit:  10,
	})
	if err != nil || !slices.Equal(ids, []int64{50}) {
		t.Fatalf("Search('Updated Title Fifty') = (%v, %v), want [50]", ids, err)
	}
}
