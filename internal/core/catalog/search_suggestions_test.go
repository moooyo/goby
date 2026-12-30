package catalog

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type spySuggestionsRepo struct {
	UnimplementedRepository

	mu             sync.Mutex
	libs           []LibraryView
	genresByLib    map[int64][]string
	genreQueries   map[int64]int
	suggestCalls   int
	lastCandidates []string
	lastVerify     bool
}

func (r *spySuggestionsRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.libs), nil
}

func (r *spySuggestionsRepo) QueryLibraryGenres(_ context.Context, libraryID int64) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.genreQueries == nil {
		r.genreQueries = make(map[int64]int)
	}
	r.genreQueries[libraryID]++
	return slices.Clone(r.genresByLib[libraryID]), nil
}

func (r *spySuggestionsRepo) QueryCatalogSuggestionsWithGenres(
	_ context.Context,
	_ UserAccess,
	_ string,
	candidateGenres []string,
	verifyGenres bool,
) ([]CatalogSuggestion, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.suggestCalls++
	r.lastCandidates = slices.Clone(candidateGenres)
	r.lastVerify = verifyGenres
	out := make([]CatalogSuggestion, 0, len(candidateGenres))
	for _, g := range candidateGenres {
		out = append(out, CatalogSuggestion{Kind: "genre", Name: g})
	}
	return out, nil
}

func TestSearchCatalogSuggestionsShortCircuitsEmptyAndCachesLibraryGenres(t *testing.T) {
	ctx := context.Background()
	repo := &spySuggestionsRepo{
		libs: []LibraryView{
			{ID: 1, Name: "Movies", Kind: LibraryKindMovie},
			{ID: 2, Name: "TV", Kind: LibraryKindTV},
		},
		genresByLib: map[int64][]string{
			1: {"action", "action comedy", "adventure", "animation", "anime", "drama"},
			2: {"action", "documentary"},
		},
	}
	svc := NewService(repo)
	openAccess := UserAccess{AllLibraries: true}

	// Empty / whitespace prefix short-circuits with zero DB calls.
	got, err := svc.SearchCatalogSuggestions(ctx, openAccess, "   \t ")
	if err != nil || len(got) != 0 {
		t.Fatalf("empty prefix = (%v, %v), want (nil, nil)", got, err)
	}
	if repo.suggestCalls != 0 || len(repo.genreQueries) != 0 {
		t.Fatalf("empty prefix hit repo: suggestCalls=%d genreQueries=%v", repo.suggestCalls, repo.genreQueries)
	}

	// First keystroke populates per-library genre cache and limits unrestricted matches to 4 (exact match first).
	got, err = svc.SearchCatalogSuggestions(ctx, openAccess, "Action")
	if err != nil {
		t.Fatalf("SearchCatalogSuggestions('Action'): %v", err)
	}
	if !slices.Equal(repo.lastCandidates, []string{"action", "action comedy"}) || repo.lastVerify {
		t.Fatalf("candidates=%v verify=%v, want [action action comedy] verify=false", repo.lastCandidates, repo.lastVerify)
	}
	if repo.genreQueries[1] != 1 || repo.genreQueries[2] != 1 {
		t.Fatalf("expected 1 genre query per library, got %v", repo.genreQueries)
	}

	// Subsequent keystrokes reuse cached genres with zero additional QueryLibraryGenres calls.
	if _, err := svc.SearchCatalogSuggestions(ctx, openAccess, "a"); err != nil {
		t.Fatalf("SearchCatalogSuggestions('a'): %v", err)
	}
	if !slices.Equal(repo.lastCandidates, []string{"action", "action comedy", "adventure", "animation"}) {
		t.Fatalf("top-4 prefix 'a' candidates = %v", repo.lastCandidates)
	}
	if repo.genreQueries[1] != 1 || repo.genreQueries[2] != 1 {
		t.Fatalf("expected cached genres on second keystroke, got %v", repo.genreQueries)
	}

	// Restricted user (MaxParentalRating) requests GIN verification only for matching candidates.
	maxRating := int16(12)
	restricted := UserAccess{AllLibraries: true, MaxParentalRating: &maxRating}
	if _, err := svc.SearchCatalogSuggestions(ctx, restricted, "doc"); err != nil {
		t.Fatalf("SearchCatalogSuggestions restricted 'doc': %v", err)
	}
	if !slices.Equal(repo.lastCandidates, []string{"documentary"}) || !repo.lastVerify {
		t.Fatalf("restricted 'doc' candidates=%v verify=%v, want [documentary] verify=true", repo.lastCandidates, repo.lastVerify)
	}
	// Restricted user typing a non-genre prefix skips genre verification completely.
	if _, err := svc.SearchCatalogSuggestions(ctx, restricted, "zzz"); err != nil {
		t.Fatalf("SearchCatalogSuggestions restricted 'zzz': %v", err)
	}
	if len(repo.lastCandidates) != 0 || repo.lastVerify {
		t.Fatalf("restricted 'zzz' candidates=%v verify=%v, want empty verify=false", repo.lastCandidates, repo.lastVerify)
	}

	// RefreshLibrary invalidates only that library's cached genre list.
	repo.mu.Lock()
	repo.genresByLib[1] = append(repo.genresByLib[1], "arthouse")
	slices.Sort(repo.genresByLib[1])
	repo.mu.Unlock()
	if err := svc.RefreshLibrary(ctx, 1); err != nil {
		t.Fatalf("RefreshLibrary(1): %v", err)
	}
	if _, err := svc.SearchCatalogSuggestions(ctx, openAccess, "art"); err != nil {
		t.Fatalf("SearchCatalogSuggestions('art'): %v", err)
	}
	if !slices.Equal(repo.lastCandidates, []string{"arthouse"}) {
		t.Fatalf("post-refresh candidates = %v, want [arthouse]", repo.lastCandidates)
	}
	if repo.genreQueries[1] != 2 || repo.genreQueries[2] != 1 {
		t.Fatalf("expected only library 1 to reload genres, got %v", repo.genreQueries)
	}
}

func TestBuildCatalogSuggestionsSQLUsesCollateCRangeAndGIN(t *testing.T) {
	access := UserAccess{AllLibraries: true}

	// Unrestricted with cached genres: zero catalog_items unnest, COLLATE "C" range scan on entities.
	q, args, ok := buildCatalogSuggestionsSQL(access, "alice", []string{"alice genre"}, true, false)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if !strings.Contains(q, `e.norm_name COLLATE "C" >= $1 AND e.norm_name COLLATE "C" < $2`) {
		t.Fatalf("expected COLLATE C prefix range scan in SQL:\n%s", q)
	}
	if strings.Contains(q, "unnest(ci.genres)") {
		t.Fatalf("cached-genre SQL must not unnest ci.genres:\n%s", q)
	}
	if len(args) != 3 || args[0] != "alice" || args[1] != "alicf" {
		t.Fatalf("unexpected args: %v", args)
	}

	// Restricted with cached candidates: uses GIN @> existence check instead of unnest(ci.genres).
	maxRating := int16(12)
	qRestr, _, ok := buildCatalogSuggestionsSQL(UserAccess{AllLibraries: true, MaxParentalRating: &maxRating}, "alice", []string{"alice age", "alice genre"}, true, true)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if !strings.Contains(qRestr, "ci.genres @> ARRAY[g.name]") {
		t.Fatalf("expected GIN @> predicate for restricted genre verification:\n%s", qRestr)
	}
	if strings.Contains(qRestr, "unnest(ci.genres)") {
		t.Fatalf("restricted cached-genre SQL must not unnest ci.genres:\n%s", qRestr)
	}
}

type blockingSuggestionsRepo struct {
	UnimplementedRepository

	mu           sync.Mutex
	libs         []LibraryView
	genresByLib  map[int64][]string
	genreQueries map[int64]int
	onQuery      map[int64]func(call int)
	homeCalls    atomic.Int32
	detailCalls  map[int64]int
	details      map[int64]*ItemDetail
}

func (r *blockingSuggestionsRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.libs), nil
}

func (r *blockingSuggestionsRepo) GetItemDetail(_ context.Context, itemID int64) (*ItemDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.detailCalls == nil {
		r.detailCalls = make(map[int64]int)
	}
	r.detailCalls[itemID]++
	if d, ok := r.details[itemID]; ok {
		cp := *d
		return &cp, nil
	}
	return nil, ErrNotFound
}

func (r *blockingSuggestionsRepo) QueryHome(context.Context, UserAccess, []int64, int) ([]ItemSummary, []ItemSummary, []ItemSummary, error) {
	r.homeCalls.Add(1)
	return nil, nil, nil, nil
}

func (r *blockingSuggestionsRepo) QueryLibraryGenres(_ context.Context, libraryID int64) ([]string, error) {
	r.mu.Lock()
	if r.genreQueries == nil {
		r.genreQueries = make(map[int64]int)
	}
	r.genreQueries[libraryID]++
	call := r.genreQueries[libraryID]
	hook := r.onQuery[libraryID]
	r.mu.Unlock()

	if hook != nil {
		hook(call)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.genresByLib[libraryID]), nil
}

func (r *blockingSuggestionsRepo) QueryCatalogSuggestionsWithGenres(
	_ context.Context,
	_ UserAccess,
	_ string,
	candidateGenres []string,
	_ bool,
) ([]CatalogSuggestion, error) {
	out := make([]CatalogSuggestion, 0, len(candidateGenres))
	for _, g := range candidateGenres {
		out = append(out, CatalogSuggestion{Kind: "genre", Name: g})
	}
	return out, nil
}

func (r *blockingSuggestionsRepo) UpdateEdition(_ context.Context, _, _, rev int64, key string, _ bool) (EditionState, int64, error) {
	return EditionState{Key: key, Revision: rev + 1, CanUndo: true}, 1, nil
}

func (r *blockingSuggestionsRepo) MergeItems(_ context.Context, targetItemID int64, sourceItemIDs []int64) (MergeResult, []int64, error) {
	return MergeResult{TargetItemID: targetItemID, MergedSourceIDs: sourceItemIDs, LibraryID: 1}, nil, nil
}

func (r *blockingSuggestionsRepo) SplitVersion(_ context.Context, sourceItemID, versionID int64, _ string) (SplitResult, error) {
	return SplitResult{SourceItemID: sourceItemID, NewItemID: 999, MovedVersionID: versionID, LibraryID: 1}, nil
}

func (r *blockingSuggestionsRepo) FindItemsByExternalID(context.Context, int64, string, string) ([]int64, error) {
	return nil, nil
}

func TestLibraryGenresSingleflightAndPerLibraryEpochIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent getLibraryGenres coalesces into one query", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		repo := &blockingSuggestionsRepo{
			libs:        []LibraryView{{ID: 1, Name: "Movies", Kind: LibraryKindMovie}},
			genresByLib: map[int64][]string{1: {"action", "adventure", "drama"}},
			onQuery: map[int64]func(int){
				1: func(call int) {
					if call == 1 {
						entered <- struct{}{}
						<-release
					}
				},
			},
		}
		svc := NewService(repo)
		access := UserAccess{UserID: 1, AllowedLibraries: map[int64]struct{}{1: {}}}

		const callers = 12
		var wg sync.WaitGroup
		errCh := make(chan error, callers)
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := svc.SearchCatalogSuggestions(ctx, access, "act")
				if err != nil {
					errCh <- err
					return
				}
				if len(got) != 1 || got[0].Name != "action" {
					errCh <- context.DeadlineExceeded
				}
			}()
		}

		<-entered
		time.Sleep(25 * time.Millisecond)
		close(release)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent SearchCatalogSuggestions error: %v", err)
		}

		repo.mu.Lock()
		calls := repo.genreQueries[1]
		repo.mu.Unlock()
		if calls != 1 {
			t.Fatalf("QueryLibraryGenres(1) calls = %d, want 1 (singleflight coalesced)", calls)
		}
	})

	t.Run("invalidating library A does not discard in-flight genre query for library B", func(t *testing.T) {
		lib2Entered := make(chan struct{}, 1)
		lib2Release := make(chan struct{})
		repo := &blockingSuggestionsRepo{
			libs: []LibraryView{
				{ID: 1, Name: "Movies", Kind: LibraryKindMovie},
				{ID: 2, Name: "TV", Kind: LibraryKindTV},
			},
			genresByLib: map[int64][]string{
				1: {"action"},
				2: {"documentary"},
			},
			onQuery: map[int64]func(int){
				2: func(call int) {
					if call == 1 {
						lib2Entered <- struct{}{}
						<-lib2Release
					}
				},
			},
		}
		svc := NewService(repo)
		lib2Access := UserAccess{UserID: 2, AllowedLibraries: map[int64]struct{}{2: {}}}

		done := make(chan error, 1)
		go func() {
			_, err := svc.SearchCatalogSuggestions(ctx, lib2Access, "doc")
			done <- err
		}()

		<-lib2Entered
		// Invalidate Library 1 while Library 2's genre query is still in-flight.
		svc.InvalidateItemInLibrary(1, 555)
		if err := svc.RefreshLibrary(ctx, 1); err != nil {
			t.Fatalf("RefreshLibrary(1): %v", err)
		}
		close(lib2Release)
		if err := <-done; err != nil {
			t.Fatalf("lib2 SearchCatalogSuggestions: %v", err)
		}

		// Library 2's result MUST be cached (second call must not re-query PG).
		if _, err := svc.SearchCatalogSuggestions(ctx, lib2Access, "doc"); err != nil {
			t.Fatalf("lib2 second SearchCatalogSuggestions: %v", err)
		}
		repo.mu.Lock()
		lib2Calls := repo.genreQueries[2]
		repo.mu.Unlock()
		if lib2Calls != 1 {
			t.Fatalf("QueryLibraryGenres(2) calls = %d, want 1 (library 1 invalidation must not discard library 2 flight)", lib2Calls)
		}
	})

	t.Run("invalidating same library fences stale in-flight genre query", func(t *testing.T) {
		lib1Entered := make(chan struct{}, 1)
		lib1Release := make(chan struct{})
		repo := &blockingSuggestionsRepo{
			libs:        []LibraryView{{ID: 1, Name: "Movies", Kind: LibraryKindMovie}},
			genresByLib: map[int64][]string{1: {"stale"}},
			onQuery: map[int64]func(int){
				1: func(call int) {
					if call == 1 {
						lib1Entered <- struct{}{}
						<-lib1Release
					}
				},
			},
		}
		svc := NewService(repo)
		lib1Access := UserAccess{UserID: 1, AllowedLibraries: map[int64]struct{}{1: {}}}

		done := make(chan error, 1)
		go func() {
			_, err := svc.SearchCatalogSuggestions(ctx, lib1Access, "sta")
			done <- err
		}()

		<-lib1Entered
		repo.mu.Lock()
		repo.genresByLib[1] = []string{"fresh"}
		repo.mu.Unlock()
		if err := svc.RefreshItems(ctx, 1, []int64{10}); err != nil {
			t.Fatalf("RefreshItems(1): %v", err)
		}
		close(lib1Release)
		if err := <-done; err != nil {
			t.Fatalf("first SearchCatalogSuggestions: %v", err)
		}

		// Stale flight must not have poisoned cache; next call reloads "fresh".
		got, err := svc.SearchCatalogSuggestions(ctx, lib1Access, "fre")
		if err != nil {
			t.Fatalf("post-invalidation SearchCatalogSuggestions: %v", err)
		}
		if len(got) != 1 || got[0].Name != "fresh" {
			t.Fatalf("post-invalidation genres = %+v, want [fresh]", got)
		}
		repo.mu.Lock()
		calls := repo.genreQueries[1]
		repo.mu.Unlock()
		if calls != 2 {
			t.Fatalf("QueryLibraryGenres(1) calls = %d, want 2", calls)
		}
	})
}

func TestScopedInvalidationEditionAndIdentityGraphPreserveOtherLibraryCaches(t *testing.T) {
	ctx := context.Background()
	repo := &blockingSuggestionsRepo{
		libs: []LibraryView{
			{ID: 1, Name: "Movies", Kind: LibraryKindMovie},
			{ID: 2, Name: "TV", Kind: LibraryKindTV},
		},
		genresByLib: map[int64][]string{
			1: {"action"},
			2: {"documentary"},
		},
		details: map[int64]*ItemDetail{
			10: {ItemSummary: ItemSummary{ID: 10, LibraryID: 1, Kind: KindMovie, Title: "Dune"}},
			20: {ItemSummary: ItemSummary{ID: 20, LibraryID: 2, Kind: KindMovie, Title: "Planet Earth"}},
		},
	}
	svc := NewService(repo)
	lib2Access := UserAccess{UserID: 2, AllowedLibraries: map[int64]struct{}{2: {}}}

	// Warm Library 2 HomeCache, genre cache, and item 20 detailCache.
	if _, err := svc.Home(ctx, lib2Access, 10); err != nil {
		t.Fatalf("Home(lib2): %v", err)
	}
	if _, err := svc.SearchCatalogSuggestions(ctx, lib2Access, "doc"); err != nil {
		t.Fatalf("SearchCatalogSuggestions(lib2): %v", err)
	}
	if _, err := svc.GetDetailStatic(ctx, lib2Access, 20); err != nil {
		t.Fatalf("GetDetailStatic(20): %v", err)
	}
	homeBefore := repo.homeCalls.Load()

	// Exercise cold-item invalidations in Library 1 (items 10, 11, 999 NOT in detailCache).
	svc.InvalidateItemInLibrary(1, 777)
	svc.RefreshAssetItems(1, []int64{10})
	if _, err := svc.UpdateEdition(ctx, 10, 1, 0, "directors-cut", false); err != nil {
		t.Fatalf("UpdateEdition: %v", err)
	}
	if _, err := svc.MergeItems(ctx, 10, []int64{11}); err != nil {
		t.Fatalf("MergeItems: %v", err)
	}
	if _, err := svc.SplitVersion(ctx, 10, 1, "Split Cut"); err != nil {
		t.Fatalf("SplitVersion: %v", err)
	}

	// Library 2 caches (Home, genres, detail) must be completely untouched.
	if _, err := svc.Home(ctx, lib2Access, 10); err != nil {
		t.Fatalf("Home(lib2) after lib1 mutations: %v", err)
	}
	if _, err := svc.SearchCatalogSuggestions(ctx, lib2Access, "doc"); err != nil {
		t.Fatalf("SearchCatalogSuggestions(lib2) after lib1 mutations: %v", err)
	}
	if _, err := svc.GetDetailStatic(ctx, lib2Access, 20); err != nil {
		t.Fatalf("GetDetailStatic(20) after lib1 mutations: %v", err)
	}
	if repo.homeCalls.Load() != homeBefore {
		t.Fatalf("Library 1 mutations wiped Library 2 HomeCache: homeCalls=%d, want %d", repo.homeCalls.Load(), homeBefore)
	}
	repo.mu.Lock()
	lib2Genres := repo.genreQueries[2]
	det20 := repo.detailCalls[20]
	repo.mu.Unlock()
	if lib2Genres != 1 || det20 != 1 {
		t.Fatalf("Library 1 mutations evicted Library 2 caches: genreQueries[2]=%d detailCalls[20]=%d, want (1, 1)", lib2Genres, det20)
	}
}
