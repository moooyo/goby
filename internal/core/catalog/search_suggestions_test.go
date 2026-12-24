package catalog

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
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
