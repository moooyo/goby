package catalogindex

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

func boolPtr(v bool) *bool { return &v }

func TestDocBitsetOperations(t *testing.T) {
	var bs docBitset
	if bs.Count() != 0 || bs.Has(0) || bs.Has(128) {
		t.Fatalf("zero bitset should be empty: count=%d", bs.Count())
	}

	targets := []uint32{0, 1, 63, 64, 65, 127, 128, 513, 4099}
	for _, doc := range targets {
		bs.Set(doc)
	}
	if bs.Count() != len(targets) {
		t.Fatalf("Count = %d, want %d", bs.Count(), len(targets))
	}
	for _, doc := range targets {
		if !bs.Has(doc) {
			t.Fatalf("Has(%d) = false, want true", doc)
		}
	}
	if bs.Has(2) || bs.Has(62) || bs.Has(5000) {
		t.Fatal("unset bit reported as set")
	}

	var visited []uint32
	bs.ForEachSet(func(doc uint32) bool {
		visited = append(visited, doc)
		return true
	})
	if !reflect.DeepEqual(visited, targets) {
		t.Fatalf("ForEachSet = %v, want %v", visited, targets)
	}

	// Early stop in ForEachSet.
	var firstThree []uint32
	bs.ForEachSet(func(doc uint32) bool {
		firstThree = append(firstThree, doc)
		return len(firstThree) < 3
	})
	if !reflect.DeepEqual(firstThree, targets[:3]) {
		t.Fatalf("early-stop ForEachSet = %v, want %v", firstThree, targets[:3])
	}

	// Clone independence and Clear.
	cloned := bs.Clone()
	bs.Clear(64)
	bs.Clear(99999) // out of bounds no-op
	if bs.Has(64) || bs.Count() != len(targets)-1 {
		t.Fatalf("Clear(64) failed: has=%v count=%d", bs.Has(64), bs.Count())
	}
	if !cloned.Has(64) || cloned.Count() != len(targets) {
		t.Fatalf("Clone mutated when original cleared: has=%v count=%d", cloned.Has(64), cloned.Count())
	}
}

func TestIntersectPostingsGalloping(t *testing.T) {
	large := make([]uint32, 20000)
	for i := range large {
		large[i] = uint32(i * 3)
	}
	small := []uint32{0, 6, 15, 29997, 59997, 60000}
	mid := []uint32{0, 3, 6, 9, 15, 29997, 59997}

	got := intersectPostings([][]uint32{large, small, mid})
	want := []uint32{0, 6, 15, 29997, 59997}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("intersectPostings = %v, want %v", got, want)
	}

	// Disjoint returns empty.
	if res := intersectPostings([][]uint32{{1, 3, 5}, {2, 4, 6}}); len(res) != 0 {
		t.Fatalf("disjoint intersection = %v, want empty", res)
	}
	// Single list returns exact elements.
	if res := intersectPostings([][]uint32{{4, 9}}); !reflect.DeepEqual(res, []uint32{4, 9}) {
		t.Fatalf("single-list intersection = %v, want [4 9]", res)
	}
}

func TestSearchCJKAndEnglishRanking(t *testing.T) {
	eng := NewEngine()
	eng.Rebuild([]ItemRecord{
		{ID: "m1", LibraryID: "lib-movies", Type: "Movie", Name: "Matrix", SortName: "Matrix", Genres: []string{"Sci-Fi"}, Playable: true},
		{ID: "m2", LibraryID: "lib-movies", Type: "Movie", Name: "Matrix Reloaded", SortName: "Matrix Reloaded", Genres: []string{"Sci-Fi", "Action"}, Playable: true},
		{ID: "m3", LibraryID: "lib-movies", Type: "Movie", Name: "The Matrix", SortName: "Matrix, The", Genres: []string{"Sci-Fi"}, Playable: true},
		{ID: "m4", LibraryID: "lib-movies", Type: "Movie", Name: "千与千寻", OriginalTitle: "Spirited Away", SortName: "千与千寻", Genres: []string{"Animation"}, Playable: true},
		{ID: "m5", LibraryID: "lib-movies", Type: "Movie", Name: "流浪地球2", OriginalTitle: "The Wandering Earth II", SortName: "流浪地球2", Genres: []string{"Sci-Fi"}, Playable: true},
		{ID: "m6", LibraryID: "lib-movies", Type: "Movie", Name: "电影世界奇遇", SortName: "电影世界奇遇", Genres: []string{"Drama"}, Playable: true},
		{ID: "m7", LibraryID: "lib-movies", Type: "Movie", Name: "Straße der Träume", SortName: "Straße der Träume", Playable: true},
		{ID: "m8", LibraryID: "lib-movies", Type: "Movie", Name: "İstanbul Nights", SortName: "İstanbul Nights", Playable: true},
		{ID: "m9", LibraryID: "lib-movies", Type: "Movie", Name: "The Extremely Long Title That Exceeds Thirty Two Runes And Ends With Uniqueword", Playable: true},
		{ID: "m10", LibraryID: "lib-movies", Type: "Movie", Name: "Up", Playable: true},
	}, 1)

	// 1. Exact > Prefix > Substring ranking for ASCII.
	res := eng.Search(SearchQuery{Query: "MATRIX"})
	gotIDs := extractIDs(res.Items)
	wantIDs := []string{"m1", "m2", "m3"}
	if res.TotalCount != 3 || !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("Search(MATRIX) = (%v, total=%d), want (%v, 3)", gotIDs, res.TotalCount, wantIDs)
	}

	// 2. CJK 2-rune bigram search.
	res = eng.Search(SearchQuery{Query: "千寻"})
	if res.TotalCount != 1 || res.Items[0].ID != "m4" {
		t.Fatalf("Search(千寻) = %+v, want m4", res)
	}

	// 3. CJK 3+ rune trigram search.
	res = eng.Search(SearchQuery{Query: "流浪地球"})
	if res.TotalCount != 1 || res.Items[0].ID != "m5" {
		t.Fatalf("Search(流浪地球) = %+v, want m5", res)
	}

	// 4. CJK 1-rune fallback search.
	res = eng.Search(SearchQuery{Query: "影"})
	if res.TotalCount != 1 || res.Items[0].ID != "m6" {
		t.Fatalf("Search(影) = %+v, want m6", res)
	}

	// 5. 2-char ASCII bigram search.
	res = eng.Search(SearchQuery{Query: "up"})
	if res.TotalCount != 1 || res.Items[0].ID != "m10" {
		t.Fatalf("Search(up) = %+v, want m10", res)
	}

	// 6. OriginalTitle search + cross-field CJK+English multi-token intersection.
	res = eng.Search(SearchQuery{Query: "spirited"})
	if res.TotalCount != 1 || res.Items[0].ID != "m4" {
		t.Fatalf("Search(spirited) = %+v, want m4", res)
	}
	res = eng.Search(SearchQuery{Query: "千寻 away"})
	if res.TotalCount != 1 || res.Items[0].ID != "m4" {
		t.Fatalf("Search(千寻 away) = %+v, want m4", res)
	}
	res = eng.Search(SearchQuery{Query: "reloaded matrix"})
	if res.TotalCount != 1 || res.Items[0].ID != "m2" {
		t.Fatalf("Search(reloaded matrix) = %+v, want m2", res)
	}

	// 7. Special Unicode fallback matching catalogmodel.SearchGrams rules.
	res = eng.Search(SearchQuery{Query: "Straße"})
	if res.TotalCount != 1 || res.Items[0].ID != "m7" {
		t.Fatalf("Search(Straße) = %+v, want m7", res)
	}
	res = eng.Search(SearchQuery{Query: "İstanbul"})
	if res.TotalCount != 1 || res.Items[0].ID != "m8" {
		t.Fatalf("Search(İstanbul) = %+v, want m8", res)
	}

	// 8. Long title (>32 runes) tail word is fully indexed.
	res = eng.Search(SearchQuery{Query: "uniqueword"})
	if res.TotalCount != 1 || res.Items[0].ID != "m9" {
		t.Fatalf("Search(uniqueword) = %+v, want m9", res)
	}

	// 9. Invalid search terms rejected cleanly.
	if bad := eng.Search(SearchQuery{Query: "bad\x00term"}); bad.TotalCount != 0 || len(bad.Items) != 0 {
		t.Fatalf("NUL query should return empty, got %+v", bad)
	}
	if bad := eng.Search(SearchQuery{Query: "bad\xffutf8"}); bad.TotalCount != 0 || len(bad.Items) != 0 {
		t.Fatalf("invalid UTF-8 query should return empty, got %+v", bad)
	}
}

func TestSearchFiltersAndPagination(t *testing.T) {
	eng := NewEngine()
	eng.Rebuild([]ItemRecord{
		{ID: "folder-a", LibraryID: "lib-1", Type: "Folder", Name: "Folder A", IsFolder: true},
		{ID: "m1", LibraryID: "lib-1", ParentID: "folder-a", Type: "Movie", Name: "Star Alpha", Genres: []string{"Sci-Fi"}, Playable: true},
		{ID: "m2", LibraryID: "lib-1", ParentID: "folder-a", Type: "Movie", Name: "Star Beta", Genres: []string{"Sci-Fi", "Drama"}, Playable: true},
		{ID: "m3", LibraryID: "lib-1", ParentID: "folder-a", Type: "Movie", Name: "Star Gamma", Genres: []string{"Comedy"}, Playable: true},
		{ID: "m4", LibraryID: "lib-2", Type: "Episode", Name: "Star Delta", Genres: []string{"Sci-Fi"}, Playable: true},
		{ID: "m5", LibraryID: "lib-1", ParentID: "folder-a", Type: "Movie", Name: "Star Hidden", Genres: []string{"Sci-Fi"}, Hidden: true, Playable: true},
	}, 1)

	eng.SeedUser("u1", []UserItemState{
		{ItemID: "m1", Played: true},
	})

	// Library filter + Type filter + Genre filter.
	res := eng.Search(SearchQuery{
		Query:             "star",
		AllowedLibraryIDs: []string{"lib-1"},
		IncludeTypes:      []string{"Movie"},
		Genre:             "sci-fi",
	})
	if got := extractIDs(res.Items); res.TotalCount != 2 || !reflect.DeepEqual(got, []string{"m1", "m2"}) {
		t.Fatalf("filtered search = (%v, %d), want ([m1 m2], 2)", got, res.TotalCount)
	}

	// PlayedFilter true / false.
	playedRes := eng.Search(SearchQuery{UserID: "u1", Query: "star", AllowedLibraryIDs: []string{"lib-1"}, PlayedFilter: boolPtr(true)})
	if got := extractIDs(playedRes.Items); !reflect.DeepEqual(got, []string{"m1"}) {
		t.Fatalf("played filter = %v, want [m1]", got)
	}
	unplayedRes := eng.Search(SearchQuery{UserID: "u1", Query: "star", AllowedLibraryIDs: []string{"lib-1"}, PlayedFilter: boolPtr(false)})
	if got := extractIDs(unplayedRes.Items); !reflect.DeepEqual(got, []string{"m2", "m3"}) {
		t.Fatalf("unplayed filter = %v, want [m2 m3]", got)
	}

	// ParentID filter.
	parentRes := eng.Search(SearchQuery{Query: "star", ParentID: "folder-a"})
	if got := extractIDs(parentRes.Items); !reflect.DeepEqual(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("parent filter = %v, want [m1 m2 m3]", got)
	}
	if missing := eng.Search(SearchQuery{Query: "star", ParentID: "nonexistent"}); missing.TotalCount != 0 {
		t.Fatalf("missing parent should return 0, got %d", missing.TotalCount)
	}

	// IncludeHidden = true reveals m5.
	hiddenRes := eng.Search(SearchQuery{Query: "star", ParentID: "folder-a", IncludeHidden: true})
	if hiddenRes.TotalCount != 4 {
		t.Fatalf("IncludeHidden total = %d, want 4", hiddenRes.TotalCount)
	}

	// Pagination preserves TotalCount.
	page := eng.Search(SearchQuery{Query: "star", ParentID: "folder-a", Offset: 1, Limit: 1})
	if page.TotalCount != 3 || !reflect.DeepEqual(extractIDs(page.Items), []string{"m2"}) {
		t.Fatalf("page(1,1) = (%v, total=%d), want ([m2], 3)", extractIDs(page.Items), page.TotalCount)
	}
	pastEnd := eng.Search(SearchQuery{Query: "star", ParentID: "folder-a", Offset: 10, Limit: 5})
	if pastEnd.TotalCount != 3 || len(pastEnd.Items) != 0 {
		t.Fatalf("pastEnd = (%v, total=%d), want ([], 3)", pastEnd.Items, pastEnd.TotalCount)
	}

	// Empty query browses in SortFold order with filters.
	browse := eng.Search(SearchQuery{AllowedLibraryIDs: []string{"lib-1"}, IncludeTypes: []string{"Movie"}, Limit: 2})
	if browse.TotalCount != 3 || !reflect.DeepEqual(extractIDs(browse.Items), []string{"m1", "m2"}) {
		t.Fatalf("empty-query browse = (%v, total=%d), want ([m1 m2], 3)", extractIDs(browse.Items), browse.TotalCount)
	}
}

func TestLatestOrderingExclusionAndSeriesGrouping(t *testing.T) {
	eng := NewEngine()
	eng.Rebuild([]ItemRecord{
		{ID: "s1", LibraryID: "tv", Type: "Series", Name: "Show One", IsFolder: true, CreatedAtUnix: 100},
		{ID: "s2", LibraryID: "tv", Type: "Series", Name: "Show Two", IsFolder: true, CreatedAtUnix: 100},
		{ID: "s1-e1", LibraryID: "tv", ParentID: "s1", SeriesID: "s1", Type: "Episode", Name: "S1E1", SeasonNumber: 1, EpisodeNumber: 1, CreatedAtUnix: 200, Playable: true},
		{ID: "s1-e2", LibraryID: "tv", ParentID: "s1", SeriesID: "s1", Type: "Episode", Name: "S1E2", SeasonNumber: 1, EpisodeNumber: 2, CreatedAtUnix: 500, Playable: true},
		{ID: "s2-e1", LibraryID: "tv", ParentID: "s2", SeriesID: "s2", Type: "Episode", Name: "S2E1", SeasonNumber: 1, EpisodeNumber: 1, CreatedAtUnix: 400, Playable: true},
		{ID: "m1", LibraryID: "movies", Type: "Movie", Name: "Movie One", CreatedAtUnix: 450, Playable: true},
		{ID: "m2", LibraryID: "movies", Type: "Movie", Name: "Movie Two", CreatedAtUnix: 300, Playable: true},
	}, 1)

	// Ungrouped latest across all libraries.
	ungrouped := eng.Latest(LatestQuery{Limit: 4})
	if got := extractIDs(ungrouped); !reflect.DeepEqual(got, []string{"s1-e2", "m1", "s2-e1", "m2"}) {
		t.Fatalf("ungrouped Latest = %v, want [s1-e2 m1 s2-e1 m2]", got)
	}

	// Grouped by series: s1-e2 promotes s1 to timestamp 500, s1-e1 is collapsed.
	grouped := eng.Latest(LatestQuery{GroupBySeries: true, Limit: 10})
	if got := extractIDs(grouped); !reflect.DeepEqual(got, []string{"s1", "m1", "s2", "m2"}) {
		t.Fatalf("grouped Latest = %v, want [s1 m1 s2 m2]", got)
	}

	// ExcludePlayed: marking s1-e2 played drops s1 down to s1-e1's timestamp (200), below m1/s2/m2!
	eng.SeedUser("u1", []UserItemState{
		{ItemID: "s1-e2", Played: true},
		{ItemID: "m1", Played: true},
	})
	groupedUnplayed := eng.Latest(LatestQuery{UserID: "u1", ExcludePlayed: true, GroupBySeries: true, Limit: 10})
	if got := extractIDs(groupedUnplayed); !reflect.DeepEqual(got, []string{"s2", "m2", "s1"}) {
		t.Fatalf("grouped ExcludePlayed Latest = %v, want [s2 m2 s1]", got)
	}

	// Library filter & ACL enforcement.
	tvOnly := eng.Latest(LatestQuery{LibraryID: "tv", GroupBySeries: true})
	if got := extractIDs(tvOnly); !reflect.DeepEqual(got, []string{"s1", "s2"}) {
		t.Fatalf("TV Latest = %v, want [s1 s2]", got)
	}
	denied := eng.Latest(LatestQuery{LibraryID: "tv", AllowedLibraryIDs: []string{"movies"}})
	if len(denied) != 0 {
		t.Fatalf("disallowed library returned %v, want empty", denied)
	}
}

func TestNextUpCursorProgressionAndEdgeCases(t *testing.T) {
	eng := NewEngine()
	eng.Rebuild([]ItemRecord{
		// Series A: S1E1, S1E2, S2E1, S2E2
		{ID: "sa", LibraryID: "tv", Type: "Series", Name: "Alpha Show", IsFolder: true},
		{ID: "sa-s1e1", LibraryID: "tv", SeriesID: "sa", Type: "Episode", Name: "A S1E1", SeasonNumber: 1, EpisodeNumber: 1, Playable: true},
		{ID: "sa-s1e2", LibraryID: "tv", SeriesID: "sa", Type: "Episode", Name: "A S1E2", SeasonNumber: 1, EpisodeNumber: 2, Playable: true},
		{ID: "sa-s2e1", LibraryID: "tv", SeriesID: "sa", Type: "Episode", Name: "A S2E1", SeasonNumber: 2, EpisodeNumber: 1, Playable: true},
		{ID: "sa-s2e2", LibraryID: "tv", SeriesID: "sa", Type: "Episode", Name: "A S2E2", SeasonNumber: 2, EpisodeNumber: 2, Playable: true},

		// Series B: S1E1 (in progress), S1E2
		{ID: "sb", LibraryID: "tv", Type: "Series", Name: "Beta Show", IsFolder: true},
		{ID: "sb-s1e1", LibraryID: "tv", SeriesID: "sb", Type: "Episode", Name: "B S1E1", SeasonNumber: 1, EpisodeNumber: 1, Playable: true},
		{ID: "sb-s1e2", LibraryID: "tv", SeriesID: "sb", Type: "Episode", Name: "B S1E2", SeasonNumber: 1, EpisodeNumber: 2, Playable: true},

		// Series C: completed (all watched)
		{ID: "sc", LibraryID: "tv", Type: "Series", Name: "Completed Show", IsFolder: true},
		{ID: "sc-s1e1", LibraryID: "tv", SeriesID: "sc", Type: "Episode", Name: "C S1E1", SeasonNumber: 1, EpisodeNumber: 1, Playable: true},
		{ID: "sc-s1e2", LibraryID: "tv", SeriesID: "sc", Type: "Episode", Name: "C S1E2", SeasonNumber: 1, EpisodeNumber: 2, Playable: true},

		// Series D: unwatched (should not appear)
		{ID: "sd", LibraryID: "tv", Type: "Series", Name: "Unwatched Show", IsFolder: true},
		{ID: "sd-s1e1", LibraryID: "tv", SeriesID: "sd", Type: "Episode", Name: "D S1E1", SeasonNumber: 1, EpisodeNumber: 1, Playable: true},
	}, 1)

	eng.SeedUser("u1", []UserItemState{
		// Series A: watched S1E1, skipped S1E2, watched S2E1 (out-of-order season jump!).
		{ItemID: "sa-s1e1", Played: true, LastPlayedUnix: 1000},
		{ItemID: "sa-s2e1", Played: true, LastPlayedUnix: 2000},
		// Series B: currently in progress on S1E1, more recent than Series A!
		{ItemID: "sb-s1e1", Played: false, PlaybackPositionTicks: 600_000_000, LastPlayedUnix: 3000},
		// Series C: completed!
		{ItemID: "sc-s1e1", Played: true, LastPlayedUnix: 4000},
		{ItemID: "sc-s1e2", Played: true, LastPlayedUnix: 4500},
	})

	// Most-recently-watched series first: sb (3000) -> sb-s1e1, then sa (2000) -> sa-s2e2.
	// Completed sc and unwatched sd must not appear.
	next := eng.NextUp(NextUpQuery{UserID: "u1"})
	if got := extractIDs(next); !reflect.DeepEqual(got, []string{"sb-s1e1", "sa-s2e2"}) {
		t.Fatalf("NextUp = %v, want [sb-s1e1 sa-s2e2]", got)
	}

	// Series-scoped NextUp.
	scoped := eng.NextUp(NextUpQuery{UserID: "u1", SeriesID: "sa"})
	if got := extractIDs(scoped); !reflect.DeepEqual(got, []string{"sa-s2e2"}) {
		t.Fatalf("NextUp(SeriesID=sa) = %v, want [sa-s2e2]", got)
	}

	// Finishing sb-s1e1 advances Series B to sb-s1e2.
	eng.ApplyUserDataDelta(UserDataDelta{
		UserID: "u1",
		Changes: []UserItemState{
			{ItemID: "sb-s1e1", Played: true, PlaybackPositionTicks: 0, LastPlayedUnix: 5000},
		},
	})
	next = eng.NextUp(NextUpQuery{UserID: "u1"})
	if got := extractIDs(next); !reflect.DeepEqual(got, []string{"sb-s1e2", "sa-s2e2"}) {
		t.Fatalf("NextUp after finishing sb-s1e1 = %v, want [sb-s1e2 sa-s2e2]", got)
	}

	// Adding a brand-new episode S1E3 to completed Series C revives it in NextUp!
	eng.ApplyCatalogDelta(CatalogDelta{
		Epoch: 2,
		Upserts: []ItemRecord{
			{ID: "sc-s1e3", LibraryID: "tv", SeriesID: "sc", Type: "Episode", Name: "C S1E3", SeasonNumber: 1, EpisodeNumber: 3, Playable: true},
		},
	})
	next = eng.NextUp(NextUpQuery{UserID: "u1"})
	if got := extractIDs(next); !reflect.DeepEqual(got, []string{"sb-s1e2", "sc-s1e3", "sa-s2e2"}) {
		t.Fatalf("NextUp after adding sc-s1e3 = %v, want [sb-s1e2 sc-s1e3 sa-s2e2]", got)
	}
}

func TestResumeOrderingAndFiltering(t *testing.T) {
	eng := NewEngine()
	eng.Rebuild([]ItemRecord{
		{ID: "m1", LibraryID: "movies", Type: "Movie", Name: "Movie 1", Playable: true},
		{ID: "m2", LibraryID: "movies", Type: "Movie", Name: "Movie 2", Playable: true},
		{ID: "e1", LibraryID: "tv", Type: "Episode", Name: "Episode 1", Playable: true},
		{ID: "f1", LibraryID: "movies", Type: "Folder", Name: "Folder", IsFolder: true},
	}, 1)

	eng.SeedUser("u1", []UserItemState{
		{ItemID: "m1", Played: false, PlaybackPositionTicks: 1000, LastPlayedUnix: 100, Favorite: true},
		{ItemID: "m2", Played: true, PlaybackPositionTicks: 2000, LastPlayedUnix: 300}, // played -> excluded
		{ItemID: "e1", Played: false, PlaybackPositionTicks: 5000, LastPlayedUnix: 250, PlayCount: 1},
		{ItemID: "f1", Played: false, PlaybackPositionTicks: 100, LastPlayedUnix: 400}, // folder -> excluded
	})

	got := eng.Resume(ResumeQuery{UserID: "u1"})
	if len(got) != 2 || got[0].Item.ID != "e1" || got[1].Item.ID != "m1" {
		t.Fatalf("Resume = %+v, want [e1, m1]", got)
	}
	if got[0].PlaybackPositionTicks != 5000 || !got[1].Favorite {
		t.Fatalf("Resume metadata mismatch: %+v", got)
	}

	// Filter by type and library.
	moviesOnly := eng.Resume(ResumeQuery{UserID: "u1", AllowedLibraryIDs: []string{"movies"}, IncludeTypes: []string{"Movie"}})
	if len(moviesOnly) != 1 || moviesOnly[0].Item.ID != "m1" {
		t.Fatalf("filtered Resume = %+v, want [m1]", moviesOnly)
	}

	// Completing e1 removes it from Resume.
	eng.ApplyUserDataDelta(UserDataDelta{
		UserID: "u1",
		Changes: []UserItemState{
			{ItemID: "e1", Played: true, PlaybackPositionTicks: 0, LastPlayedUnix: 500},
		},
	})
	got = eng.Resume(ResumeQuery{UserID: "u1"})
	if len(got) != 1 || got[0].Item.ID != "m1" {
		t.Fatalf("Resume after completing e1 = %+v, want [m1]", got)
	}
}

func TestUnplayedCountsNestedHierarchyAndLargeContainer(t *testing.T) {
	items := []ItemRecord{
		{ID: "root", LibraryID: "lib-1", Type: "Folder", Name: "Root", IsFolder: true},
		{ID: "sub", LibraryID: "lib-1", ParentID: "root", Type: "Folder", Name: "Sub", IsFolder: true},
		{ID: "series-1", LibraryID: "lib-1", ParentID: "sub", Type: "Series", Name: "S1", IsFolder: true},
		{ID: "season-1", LibraryID: "lib-1", ParentID: "series-1", SeriesID: "series-1", Type: "Season", Name: "Season 1", IsFolder: true},
		{ID: "ep-1", LibraryID: "lib-1", ParentID: "season-1", SeriesID: "series-1", SeasonID: "season-1", Type: "Episode", Name: "E1", Playable: true},
		{ID: "ep-2", LibraryID: "lib-1", ParentID: "season-1", SeriesID: "series-1", SeasonID: "season-1", Type: "Episode", Name: "E2", Playable: true},
		{ID: "ep-hidden", LibraryID: "lib-1", ParentID: "season-1", SeriesID: "series-1", SeasonID: "season-1", Type: "Episode", Name: "Hidden", Hidden: true, Playable: true},
		{ID: "m-root", LibraryID: "lib-1", ParentID: "root", Type: "Movie", Name: "Movie Root", Playable: true},
		// Corrupt parent cycle must not hang or panic.
		{ID: "cyc-a", LibraryID: "lib-cyc", ParentID: "cyc-b", Type: "Folder", Name: "Cycle A", IsFolder: true},
		{ID: "cyc-b", LibraryID: "lib-cyc", ParentID: "cyc-a", Type: "Folder", Name: "Cycle B", IsFolder: true},
	}

	// Add a large container (400 playable items) to exercise the ForEachSet bitset path.
	items = append(items, ItemRecord{ID: "big-folder", LibraryID: "lib-big", Type: "Folder", Name: "Big", IsFolder: true})
	for i := 0; i < 400; i++ {
		items = append(items, ItemRecord{
			ID:        fmt.Sprintf("big-m-%03d", i),
			LibraryID: "lib-big",
			ParentID:  "big-folder",
			Type:      "Movie",
			Name:      fmt.Sprintf("Big Movie %03d", i),
			Playable:  true,
		})
	}

	eng := NewEngine()
	eng.Rebuild(items, 1)

	// Untracked user sees all playable non-hidden descendants.
	counts := eng.UnplayedCounts("unknown", []string{"root", "sub", "series-1", "season-1", "lib-1", "big-folder", "missing"})
	wantUntracked := map[string]int{
		"root":       3, // ep-1, ep-2, m-root (ep-hidden excluded)
		"sub":        2, // ep-1, ep-2
		"series-1":   2,
		"season-1":   2,
		"lib-1":      3, // virtual library root covers root's subtree
		"big-folder": 400,
		"missing":    0,
	}
	if !reflect.DeepEqual(counts, wantUntracked) {
		t.Fatalf("untracked UnplayedCounts = %v, want %v", counts, wantUntracked)
	}

	// Mark ep-1 and 7 items in big-folder as played (exercises both scan and ForEachSet paths).
	states := []UserItemState{{ItemID: "ep-1", Played: true}}
	for i := 0; i < 7; i++ {
		states = append(states, UserItemState{ItemID: fmt.Sprintf("big-m-%03d", i), Played: true})
	}
	eng.SeedUser("u1", states)

	counts = eng.UnplayedCounts("u1", []string{"root", "sub", "series-1", "season-1", "lib-1", "big-folder"})
	wantTracked := map[string]int{
		"root":       2,
		"sub":        1,
		"series-1":   1,
		"season-1":   1,
		"lib-1":      2,
		"big-folder": 393,
	}
	if !reflect.DeepEqual(counts, wantTracked) {
		t.Fatalf("tracked UnplayedCounts = %v, want %v", counts, wantTracked)
	}
}

func TestIncrementalApplyCatalogDeltaAndPreSeededUser(t *testing.T) {
	eng := NewEngine()
	// Pre-seed user BEFORE catalog exists to verify lazy binding on snapshot swap.
	eng.SeedUser("u1", []UserItemState{
		{ItemID: "m2", Played: true, LastPlayedUnix: 100},
	})

	genres := []string{"Sci-Fi"}
	eng.Rebuild([]ItemRecord{
		{ID: "m1", LibraryID: "lib-a", Type: "Movie", Name: "Old Title", Genres: genres, CreatedAtUnix: 100, Playable: true},
		{ID: "m2", LibraryID: "lib-a", Type: "Movie", Name: "Second Film", CreatedAtUnix: 200, Playable: true},
	}, 10)

	// Mutating caller's slice must not mutate internal snapshot.
	genres[0] = "Mutated"
	gotM1, ok := eng.GetItem("m1")
	if !ok || !reflect.DeepEqual(gotM1.Genres, []string{"Sci-Fi"}) {
		t.Fatalf("snapshot mutated by caller input slice: %+v", gotM1)
	}
	gotM1.Genres[0] = "OutputMutated"
	gotM1Again, _ := eng.GetItem("m1")
	if !reflect.DeepEqual(gotM1Again.Genres, []string{"Sci-Fi"}) {
		t.Fatalf("snapshot mutated by caller output slice: %+v", gotM1Again)
	}

	// Pre-seeded played state for m2 must be active.
	if c := eng.UnplayedCounts("u1", []string{"lib-a"})["lib-a"]; c != 1 {
		t.Fatalf("pre-seeded user UnplayedCount = %d, want 1", c)
	}

	// Incremental delta: rename m1 & move to lib-b, delete m2, insert m3.
	eng.ApplyCatalogDelta(CatalogDelta{
		Epoch:   11,
		Deletes: []string{"m2", "nonexistent"},
		Upserts: []ItemRecord{
			{ID: "m1", LibraryID: "lib-b", Type: "Movie", Name: "Renamed Cosmic Odyssey", CreatedAtUnix: 150, Playable: true},
			{ID: "m3", LibraryID: "lib-a", Type: "Movie", Name: "星际穿越", CreatedAtUnix: 300, Playable: true},
		},
	})

	stats := eng.Stats()
	if stats.DocCount != 2 || stats.CatalogEpoch != 11 {
		t.Fatalf("Stats after delta = %+v, want DocCount=2 Epoch=11", stats)
	}
	if _, found := eng.GetItem("m2"); found {
		t.Fatal("deleted item m2 still found")
	}
	if old := eng.Search(SearchQuery{Query: "Old Title"}); old.TotalCount != 0 {
		t.Fatalf("old title still matched after rename: %+v", old)
	}
	if renamed := eng.Search(SearchQuery{Query: "cosmic", AllowedLibraryIDs: []string{"lib-b"}}); renamed.TotalCount != 1 || renamed.Items[0].ID != "m1" {
		t.Fatalf("renamed item search failed: %+v", renamed)
	}
	if cjk := eng.Search(SearchQuery{Query: "星际"}); cjk.TotalCount != 1 || cjk.Items[0].ID != "m3" {
		t.Fatalf("new CJK item search failed: %+v", cjk)
	}
	if libA := eng.Latest(LatestQuery{LibraryID: "lib-a"}); !reflect.DeepEqual(extractIDs(libA), []string{"m3"}) {
		t.Fatalf("lib-a Latest = %v, want [m3]", extractIDs(libA))
	}
	if libB := eng.Latest(LatestQuery{LibraryID: "lib-b"}); !reflect.DeepEqual(extractIDs(libB), []string{"m1"}) {
		t.Fatalf("lib-b Latest = %v, want [m1]", extractIDs(libB))
	}

	// Trigger compaction threshold (>25% tombstones on >64 items).
	bulk := make([]ItemRecord, 100)
	for i := range bulk {
		bulk[i] = ItemRecord{
			ID:            fmt.Sprintf("item-%03d", i),
			LibraryID:     "lib-bulk",
			Type:          "Movie",
			Name:          fmt.Sprintf("Bulk Movie %03d", i),
			CreatedAtUnix: int64(i + 1),
			Playable:      true,
		}
	}
	eng.Rebuild(bulk, 20)
	toDelete := make([]string, 40)
	for i := range toDelete {
		toDelete[i] = fmt.Sprintf("item-%03d", i)
	}
	eng.ApplyCatalogDelta(CatalogDelta{Epoch: 21, Deletes: toDelete})
	if st := eng.Stats(); st.DocCount != 60 || st.CatalogEpoch != 21 {
		t.Fatalf("Stats after compaction = %+v, want DocCount=60 Epoch=21", st)
	}
	if got := eng.Search(SearchQuery{Query: "Bulk Movie 099"}); got.TotalCount != 1 || got.Items[0].ID != "item-099" {
		t.Fatalf("post-compaction search failed: %+v", got)
	}
	if got := eng.Search(SearchQuery{Query: "Bulk Movie 005"}); got.TotalCount != 0 {
		t.Fatalf("deleted item returned after compaction: %+v", got)
	}
}

func TestUserStoreClockEvictionAndBounds(t *testing.T) {
	eng := NewEngineWithOptions(Options{MaxTrackedUsers: 4})
	eng.Rebuild([]ItemRecord{
		{ID: "m1", LibraryID: "lib", Type: "Movie", Name: "Test Movie", Playable: true},
	}, 1)

	// Fill all 4 user slots.
	for i := 1; i <= 4; i++ {
		eng.SeedUser(fmt.Sprintf("u%d", i), []UserItemState{{ItemID: "m1", Played: true}})
	}
	if got := eng.Stats().TrackedUsers; got != 4 {
		t.Fatalf("TrackedUsers = %d, want 4", got)
	}

	// Query u1 to set its Clock visited bit (making u1 hot).
	if c := eng.UnplayedCounts("u1", []string{"lib"})["lib"]; c != 0 {
		t.Fatalf("u1 unplayed count = %d, want 0", c)
	}

	// Inserting u5 should evict cold u2 while keeping hot u1.
	eng.SeedUser("u5", []UserItemState{{ItemID: "m1", Played: true}})
	if got := eng.Stats().TrackedUsers; got != 4 {
		t.Fatalf("TrackedUsers after eviction = %d, want 4", got)
	}
	if !eng.HasTrackedUser("u1") {
		t.Fatal("hot user u1 was unexpectedly evicted")
	}
	if eng.HasTrackedUser("u2") {
		t.Fatal("cold user u2 should have been evicted")
	}

	// Heavy churn across 20,000+ users must stay strictly bounded.
	bounded := NewEngineWithOptions(Options{MaxTrackedUsers: 64})
	bounded.Rebuild([]ItemRecord{
		{ID: "m1", LibraryID: "lib", Type: "Movie", Name: "M1", Playable: true},
	}, 1)
	for i := 0; i < 20050; i++ {
		bounded.ApplyUserDataDelta(UserDataDelta{
			UserID:  fmt.Sprintf("user-%d", i),
			Changes: []UserItemState{{ItemID: "m1", Played: true}},
		})
	}
	if got := bounded.Stats().TrackedUsers; got != 64 {
		t.Fatalf("TrackedUsers after 20k churn = %d, want 64", got)
	}
}

func TestInvalidationEventNotifyValidation(t *testing.T) {
	validEvents := []InvalidationEvent{
		{
			Version:       InvalidationVersionV1,
			Kind:          InvalidationKindCatalogDelta,
			Epoch:         42,
			CatalogIDs:    []string{"m1", "m2"},
			EmittedUnixMs: 1700000000000,
		},
		{
			Version:       InvalidationVersionV1,
			Kind:          InvalidationKindUserDataDelta,
			Epoch:         43,
			UserID:        "user-1",
			EmittedUnixMs: 1700000000100,
		},
		{
			Version:       InvalidationVersionV1,
			Kind:          InvalidationKindEpochBump,
			Epoch:         44,
			EmittedUnixMs: 1700000000200,
		},
		{
			Version:       InvalidationVersionV1,
			Kind:          InvalidationKindFullRebuild,
			Epoch:         45,
			EmittedUnixMs: 1700000000300,
		},
	}

	for _, ev := range validEvents {
		if err := ev.Validate(); err != nil {
			t.Fatalf("Validate(%+v) failed: %v", ev, err)
		}
		raw, err := ev.MarshalNotifyPayload()
		if err != nil {
			t.Fatalf("MarshalNotifyPayload(%+v) failed: %v", ev, err)
		}
		if len(raw) > MaxNotifyPayloadBytes {
			t.Fatalf("payload too large: %d", len(raw))
		}
		decoded, err := UnmarshalNotifyPayload(raw)
		if err != nil {
			t.Fatalf("UnmarshalNotifyPayload(%s) failed: %v", string(raw), err)
		}
		if !reflect.DeepEqual(decoded, ev) {
			t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, ev)
		}
	}

	// Oversized catalog_delta exceeds PostgreSQL's 8,000-byte NOTIFY limit.
	manyIDs := make([]string, 300)
	for i := range manyIDs {
		manyIDs[i] = fmt.Sprintf("item-uuid-%024d", i)
	}
	oversized := InvalidationEvent{
		Version:       InvalidationVersionV1,
		Kind:          InvalidationKindCatalogDelta,
		Epoch:         99,
		CatalogIDs:    manyIDs,
		EmittedUnixMs: 1700000000999,
	}
	if err := oversized.Validate(); !errors.Is(err, ErrNotifyPayloadTooLarge) {
		t.Fatalf("oversized Validate = %v, want ErrNotifyPayloadTooLarge", err)
	}
	if _, err := oversized.MarshalNotifyPayload(); !errors.Is(err, ErrNotifyPayloadTooLarge) {
		t.Fatalf("oversized MarshalNotifyPayload = %v, want ErrNotifyPayloadTooLarge", err)
	}

	// FallbackEpochBump cleanly degrades oversized event under 8KB.
	degraded := oversized.FallbackEpochBump()
	raw, err := degraded.MarshalNotifyPayload()
	if err != nil || degraded.Kind != InvalidationKindEpochBump || degraded.Epoch != 99 || len(raw) >= 128 {
		t.Fatalf("FallbackEpochBump failed: ev=%+v len=%d err=%v", degraded, len(raw), err)
	}

	// Reject oversized raw bytes on UnmarshalNotifyPayload.
	if _, err := UnmarshalNotifyPayload([]byte(strings.Repeat("a", MaxNotifyPayloadBytes+1))); !errors.Is(err, ErrNotifyPayloadTooLarge) {
		t.Fatalf("oversized Unmarshal = %v, want ErrNotifyPayloadTooLarge", err)
	}

	// Reject malformed events.
	badEvents := []InvalidationEvent{
		{Version: 99, Kind: InvalidationKindEpochBump, Epoch: 1},
		{Version: 1, Kind: "unknown", Epoch: 1},
		{Version: 1, Kind: InvalidationKindCatalogDelta, Epoch: 1},
		{Version: 1, Kind: InvalidationKindCatalogDelta, Epoch: 1, CatalogIDs: []string{""}},
		{Version: 1, Kind: InvalidationKindCatalogDelta, Epoch: 1, CatalogIDs: []string{"m1"}, UserID: "u1"},
		{Version: 1, Kind: InvalidationKindUserDataDelta, Epoch: 1},
		{Version: 1, Kind: InvalidationKindUserDataDelta, Epoch: 1, UserID: "u1", CatalogIDs: []string{"m1"}},
		{Version: 1, Kind: InvalidationKindEpochBump, Epoch: 1, UserID: "u1"},
		{Version: 1, Kind: InvalidationKindFullRebuild, Epoch: 1, EmittedUnixMs: -1},
	}
	for _, bad := range badEvents {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidInvalidationEvent) {
			t.Fatalf("bad event %+v Validate = %v, want ErrInvalidInvalidationEvent", bad, err)
		}
	}
}

func TestConcurrentReadWriteRaceStress(t *testing.T) {
	eng := NewEngineWithOptions(Options{MaxTrackedUsers: 32})

	baseItems := make([]ItemRecord, 0, 200)
	baseItems = append(baseItems, ItemRecord{ID: "s1", LibraryID: "tv", Type: "Series", Name: "并发剧集", IsFolder: true})
	for i := 1; i <= 40; i++ {
		baseItems = append(baseItems, ItemRecord{
			ID:            fmt.Sprintf("s1-e%02d", i),
			LibraryID:     "tv",
			ParentID:      "s1",
			SeriesID:      "s1",
			Type:          "Episode",
			Name:          fmt.Sprintf("并发剧集 第%d集", i),
			SeasonNumber:  1,
			EpisodeNumber: i,
			CreatedAtUnix: int64(1000 + i),
			Playable:      true,
		})
	}
	for i := 1; i <= 100; i++ {
		baseItems = append(baseItems, ItemRecord{
			ID:            fmt.Sprintf("m-%03d", i),
			LibraryID:     "movies",
			Type:          "Movie",
			Name:          fmt.Sprintf("Concurrent Matrix %03d", i),
			Genres:        []string{"Action", "Sci-Fi"},
			CreatedAtUnix: int64(2000 + i),
			Playable:      true,
		})
	}
	eng.Rebuild(baseItems, 1)

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// 8 concurrent lock-free readers exercising every query path.
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			userID := fmt.Sprintf("user-%d", id%16)
			for i := 0; i < 400; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_ = eng.Search(SearchQuery{UserID: userID, Query: "Matrix", PlayedFilter: boolPtr(i%2 == 0), Limit: 10})
				_ = eng.Search(SearchQuery{UserID: userID, Query: "并发", Limit: 10})
				_ = eng.Latest(LatestQuery{UserID: userID, ExcludePlayed: true, GroupBySeries: i%2 == 0, Limit: 10})
				_ = eng.NextUp(NextUpQuery{UserID: userID, Limit: 5})
				_ = eng.Resume(ResumeQuery{UserID: userID, Limit: 5})
				_ = eng.UnplayedCounts(userID, []string{"s1", "movies", "tv"})
				_ = eng.Stats()
			}
		}(r)
	}

	// 2 catalog delta writers + periodic full rebuild.
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 80; i++ {
				id := fmt.Sprintf("dyn-%d-%d", worker, i%20)
				eng.ApplyCatalogDelta(CatalogDelta{
					Epoch: uint64(10 + worker*100 + i),
					Upserts: []ItemRecord{
						{
							ID:            id,
							LibraryID:     "movies",
							Type:          "Movie",
							Name:          fmt.Sprintf("Dynamic Matrix %d-%d", worker, i),
							CreatedAtUnix: int64(5000 + i),
							Playable:      true,
						},
					},
					Deletes: []string{fmt.Sprintf("dyn-%d-%d", worker, (i+10)%20)},
				})
				if worker == 0 && i == 40 {
					eng.Rebuild(baseItems, 999)
				}
			}
		}(w)
	}

	// 2 user data writers churning across 64 users (> MaxTrackedUsers=32 to stress eviction under read concurrency).
	for u := 0; u < 2; u++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				uid := fmt.Sprintf("user-%d", (worker*31+i)%64)
				eng.ApplyUserDataDelta(UserDataDelta{
					UserID: uid,
					Changes: []UserItemState{
						{
							ItemID:                fmt.Sprintf("s1-e%02d", (i%40)+1),
							Played:                i%3 == 0,
							PlaybackPositionTicks: int64((i % 5) * 1000),
							LastPlayedUnix:        int64(10000 + i),
						},
						{
							ItemID:         fmt.Sprintf("m-%03d", (i%100)+1),
							Played:         i%2 == 0,
							LastPlayedUnix: int64(10000 + i),
						},
					},
				})
			}
		}(u)
	}

	wg.Wait()
	close(stop)

	if st := eng.Stats(); st.TrackedUsers > 32 {
		t.Fatalf("TrackedUsers exceeded cap 32: %+v", st)
	}
	if _, ok := eng.GetItem("s1"); !ok {
		t.Fatal("base series s1 missing after stress test")
	}
}

func extractIDs(items []ItemRecord) []string {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	return slices.Clone(ids)
}
