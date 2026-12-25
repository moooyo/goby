package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog/identitygraph"
	"github.com/moooyo/goby/internal/kernel/playstateoverlay"
	"github.com/moooyo/goby/internal/platform/search"
)

func allAccess(userID int64) UserAccess {
	return UserAccess{UserID: userID, AllLibraries: true}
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

	svc := NewService(repo)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	// Concurrently write-through and query 5,500 distinct users across the 64-shard overlay.
	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for uid := int64(workerID + 1); uid <= numUsers; uid += workers {
				acc := allAccess(uid)
				if uid%2 == 0 {
					svc.ApplyProgressDelta(uid, 10, uid*1000, uid*10)
				} else {
					svc.ApplyPlaystate(uid, 11, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: uid})
				}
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
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if got := svc.Stats().CachedUsers; got != numUsers {
		t.Fatalf("expected all %d users resident in overlay, got %d", numUsers, got)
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

	svc := NewService(repo)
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

	svc := NewService(repo)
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

	svc := NewService(repo)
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

	svc := NewService(repo)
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

	svc := NewService(repo)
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

	svc := NewService(repo)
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

func TestSQLFallbackBlockedTagsCaseInsensitiveAndSingleSearchEngineContract(t *testing.T) {
	// 1. Verify case-insensitive BlockedTags normalization and SQL predicate generation on Home Latest.
	norm := normalizeBlockedTagsLower([]string{"NSFW", " Spoiler ", "nsfw", ""})
	if len(norm) != 2 || norm[0] != "nsfw" || norm[1] != "spoiler" {
		t.Fatalf("normalizeBlockedTagsLower = %v, want [nsfw spoiler]", norm)
	}

	access := UserAccess{
		UserID:       42,
		AllLibraries: true,
		BlockedTags:  []string{"NSFW", "Adult"},
	}
	sqlText, args := buildHomeLatestQuery(access, []int64{1}, 2)

	if strings.Contains(sqlText, "unnest(ci.tags)") || strings.Contains(sqlText, "catalog_metadata") {
		t.Fatalf("home latest SQL must use array overlap on catalog_items.tags without catalog_metadata join:\n%s", sqlText)
	}
	if !strings.Contains(sqlText, "(ci.tags IS NULL OR NOT (ci.tags && ") {
		t.Fatalf("home latest SQL missing BlockedTags predicate:\n%s", sqlText)
	}
	foundLowerBlockedArg := false
	for _, a := range args {
		if ss, ok := a.([]string); ok && len(ss) == 2 && ss[0] == "nsfw" && ss[1] == "adult" {
			foundLowerBlockedArg = true
		}
	}
	if !foundLowerBlockedArg {
		t.Fatalf("expected lowercased blocked tags arg [nsfw adult], got args=%#v", args)
	}

	// 2. Decision 1B search vs grid boundary:
	//    - PGRepository implements the unified Repository contract.
	//    - PGRepository does NOT implement SearchFallbackRepository; full-text Search requires SearchEngine.
	var pgRepo any = &PGRepository{}
	if _, ok := pgRepo.(SearchFallbackRepository); ok {
		t.Fatal("PGRepository must not implement retired SearchFallbackRepository")
	}
	if _, ok := pgRepo.(Repository); !ok {
		t.Fatal("PGRepository must implement unified Repository")
	}
	pgOnlySvc := NewService(&PGRepository{})
	if pgOnlySvc.SupportsLongTail() {
		t.Fatal("expected SupportsLongTail()=false on nil-pool PGRepository")
	}
	if _, err := pgOnlySvc.Search(context.Background(), access, "matrix", nil, 10); !errors.Is(err, ErrSearchUnavailable) {
		t.Fatalf("Search without SearchEngine: got %v, want ErrSearchUnavailable", err)
	}

	// 3. In-memory unit-test repo implementing SearchFallbackRepository continues to work cleanly.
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

	svc := NewService(base)
	ctx := context.Background()
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	hits, err := svc.Search(ctx, access, "Shared", []ItemKind{KindMovie}, 2)
	if err != nil {
		t.Fatalf("Search with in-memory repo: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 movie hits, got %d: %+v", len(hits), hits)
	}
	for _, h := range hits {
		if h.Kind != KindMovie || h.ID == 103 {
			t.Fatalf("unexpected hit in movie search: %+v", h)
		}
	}
}

func TestAllSQLQueriesUsePlayableSegmentsSummary(t *testing.T) {
	maxRating := int16(13)
	acc := UserAccess{
		UserID:            7,
		AllLibraries:      true,
		MaxParentalRating: &maxRating,
		BlockedTags:       []string{" NSFW ", "Adult"},
	}

	resumeSQL, _ := buildHomeResumeQuery(acc, []int64{1, 2}, 20)
	latestSQL, _ := buildHomeLatestQuery(acc, []int64{1, 2}, 20)
	nextUpSQL, _ := buildHomeNextUpQuery(acc, []int64{1, 2}, 20)
	drillSQL, _ := buildSeriesChildrenQuery(acc, 1, 100, KindEpisode, true)

	queries := map[string]string{
		"queryHomeResume":              resumeSQL,
		"queryHomeLatest":              latestSQL,
		"queryHomeNextUp":              nextUpSQL,
		"QuerySeriesDrillDownFallback": drillSQL,
		"loadItemSummaryRaw":           buildItemSummaryRawSQL(true),
	}
	for name, sqlText := range queries {
		if !strings.Contains(sqlText, "mv.primary_asset_id IS NOT NULL") {
			t.Errorf("%s SQL does not read materialized media_versions duration:\n%s", name, sqlText)
		}
		if strings.Contains(sqlText, "v_version_playable_summary") {
			t.Errorf("%s SQL still references retired v_version_playable_summary view:\n%s", name, sqlText)
		}
		if strings.Contains(sqlText, "SUM(ma.duration_ms)") {
			t.Errorf("%s SQL still computes duration directly from media_assets instead of materialized media_versions:\n%s", name, sqlText)
		}
	}

	// Verify squashed 0001_baseline.sql defines materialized columns/tables and clean-room invariants.
	migPath := filepath.Join("..", "..", "platform", "pg", "migrations", "0001_baseline.sql")
	migBytes, err := os.ReadFile(migPath)
	if err != nil {
		t.Fatalf("read baseline migration: %v", err)
	}
	migSQL := string(migBytes)
	for _, must := range []string{
		"CREATE TABLE IF NOT EXISTS catalog_container_counts",
		"catalog_items_lib_sort_active_idx",
		"catalog_items_lib_kind_sort_active_idx",
		"catalog_items_lib_added_all_active_idx",
		"catalog_items_lib_premiere_year_idx",
		"catalog_items_lib_rating_active_idx",
		"catalog_items_genres_gin_idx",
		"catalog_items_tags_gin_idx",
	} {
		if !strings.Contains(migSQL, must) {
			t.Errorf("baseline migration missing required clause %q", must)
		}
	}
	for _, forbidden := range []string{
		"ticks",
		"EnableAllFolders",
		"is_hidden",
		"notification_journal_state",
		"auth_epoch",
		"catalog_epoch",
		"UNLOGGED",
	} {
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

	resumeSQL, _ := buildHomeResumeQuery(acc, []int64{1}, 10)
	latestSQL, _ := buildHomeLatestQuery(acc, []int64{1}, 10)
	nextUpSQL, _ := buildHomeNextUpQuery(acc, []int64{1}, 10)
	drillSQL, _ := buildSeriesChildrenQuery(acc, 1, 100, KindSeason, false)
	itemSQL := buildItemSummaryRawSQL(true)
	itemNoUserSQL := buildItemSummaryRawSQL(false)

	allQueries := map[string]string{
		"queryHomeResume":              resumeSQL,
		"queryHomeLatest":              latestSQL,
		"queryHomeNextUp":              nextUpSQL,
		"QuerySeriesDrillDownFallback": drillSQL,
		"QueryItemSummaryFallback":     itemSQL,
	}

	// 1. Every catalog query must filter soft-deleted items and avoid unnest(ci.tags) / catalog_metadata joins.
	for name, q := range allQueries {
		if !strings.Contains(q, "ci.deleted_at IS NULL") {
			t.Errorf("%s SQL missing soft-delete predicate ci.deleted_at IS NULL:\n%s", name, q)
		}
		if strings.Contains(q, "unnest(ci.tags)") || strings.Contains(q, "unnest(s.tags)") || strings.Contains(q, "catalog_metadata") {
			t.Errorf("%s SQL still uses unnest on tags or retired catalog_metadata join:\n%s", name, q)
		}
	}

	// 2. Native array overlap && operator (zero COALESCE wrapper) for blocked tags.
	for name, q := range map[string]string{
		"queryHomeResume":              resumeSQL,
		"queryHomeLatest":              latestSQL,
		"queryHomeNextUp":              nextUpSQL,
		"QuerySeriesDrillDownFallback": drillSQL,
	} {
		if !strings.Contains(q, "(ci.tags IS NULL OR NOT (ci.tags && ") {
			t.Errorf("%s SQL missing blocked-tags overlap predicate:\n%s", name, q)
		}
	}
	if !strings.Contains(nextUpSQL, "(s.tags IS NULL OR NOT (s.tags && ") {
		t.Errorf("queryHomeNextUp SQL missing series blocked-tags overlap predicate:\n%s", nextUpSQL)
	}
	for _, must := range []string{
		"WITH last_watched AS (",
		"FROM user_container_state ucs",
		"AND ucs.container_kind = 'series'",
		"AND ucs.watched_count > 0",
		"AND ucs.last_watched_item_id IS NOT NULL",
		"ORDER BY ucs.last_watched_at DESC NULLS LAST, ucs.container_id ASC",
		"AND l.default_ordering_scheme = ucs.scheme",
		"JOIN catalog_container_counts ccc",
		"AND ccc.leaf_count > ucs.watched_count",
		"AND ci.kind = 'episode'",
		"AND s.kind = 'series'",
		"LEFT JOIN catalog_items sp",
		"ON sp.id = co.parent_id AND sp.kind = 'season'",
		"(sp.id IS NULL OR (sp.deleted_at IS NULL",
		"(sp.parental_rating IS NULL OR sp.parental_rating <= ",
		"(sp.tags IS NULL OR NOT (sp.tags && ",
		"AND (co.group_num, co.item_num, co.item_id) > (lw.last_group_num, lw.last_item_num, lw.last_ep_id)",
	} {
		if !strings.Contains(nextUpSQL, must) {
			t.Errorf("queryHomeNextUp SQL missing sparse rollup / season RBAC clause %q:\n%s", must, nextUpSQL)
		}
	}
	unfilteredNextUpSQL, _ := buildHomeNextUpQuery(UserAccess{UserID: 7, AllLibraries: true}, []int64{1}, 10)
	if !strings.Contains(unfilteredNextUpSQL, "(sp.id IS NULL OR (sp.deleted_at IS NULL))") {
		t.Errorf("unfiltered queryHomeNextUp SQL must still enforce season deleted_at IS NULL:\n%s", unfilteredNextUpSQL)
	}
	if strings.Contains(nextUpSQL, "container_item_counts") {
		t.Errorf("queryHomeNextUp SQL must not reference retired container_item_counts table:\n%s", nextUpSQL)
	}
	if strings.Contains(nextUpSQL, "WITH raw_last_watched AS MATERIALIZED") {
		t.Errorf("queryHomeNextUp SQL must not apply a premature prefilter LIMIT before filtering incomplete series & RBAC:\n%s", nextUpSQL)
	}
	if strings.Contains(nextUpSQL, "watched_items AS MATERIALIZED") {
		t.Errorf("queryHomeNextUp SQL must drive from user_container_state, not full user_item_state watched scan:\n%s", nextUpSQL)
	}

	// 3. Materialized container rollup hydration (catalog_container_counts + user_container_state)
	// keyed by l.default_ordering_scheme when UserID > 0, omitted when UserID == 0.
	for name, q := range map[string]string{
		"queryHomeLatest":              latestSQL,
		"QuerySeriesDrillDownFallback": drillSQL,
		"QueryItemSummaryFallback":     itemSQL,
	} {
		if strings.Contains(q, "container_item_counts") {
			t.Errorf("%s SQL must not reference retired container_item_counts table:\n%s", name, q)
		}
		if !strings.Contains(q, "LEFT JOIN catalog_container_counts cic") ||
			!strings.Contains(q, "LEFT JOIN user_container_state ucs ON ucs.user_id = ") ||
			!strings.Contains(q, "AND ucs.container_id = ci.id AND ucs.scheme = l.default_ordering_scheme") {
			t.Errorf("%s SQL missing materialized catalog_container_counts/user_container_state LEFT JOIN:\n%s", name, q)
		}
		if strings.Contains(q, "LEFT JOIN LATERAL (") {
			t.Errorf("%s SQL must not perform per-row LATERAL COUNT(*) now that catalog_container_counts is materialized:\n%s", name, q)
		}
		if !strings.Contains(q, "GREATEST(0, COALESCE(cic.leaf_count, 0) - COALESCE(ucs.watched_count, 0))") ||
			!strings.Contains(q, "COALESCE(ucs.watched_count, 0)::real * 100.0 / cic.leaf_count::real") {
			t.Errorf("%s SQL missing UnplayedCount/PlayedPercent sparse rollup projection:\n%s", name, q)
		}
	}

	anonAcc := UserAccess{UserID: 0, AllLibraries: true}
	anonLatestSQL, _ := buildHomeLatestQuery(anonAcc, []int64{1}, 10)
	if strings.Contains(anonLatestSQL, "user_container_state") {
		t.Errorf("anonymous queryHomeLatest should omit user_container_state join:\n%s", anonLatestSQL)
	}
	if strings.Contains(itemNoUserSQL, "user_container_state") {
		t.Errorf("anonymous QueryItemSummaryFallback should omit user_container_state join:\n%s", itemNoUserSQL)
	}

	// 4. Container-watched EXISTS and UNION builders join materialized catalog_container_counts
	//    directly with zero LATERAL COUNT(*) scans.
	existsSQL := buildContainerWatchedExistsSQL("$1")
	unionSQL := buildUserWatchedItemIDsUnionSQL("$1", "ci.deleted_at IS NULL")
	for name, q := range map[string]string{
		"buildContainerWatchedExistsSQL":  existsSQL,
		"buildUserWatchedItemIDsUnionSQL": unionSQL,
	} {
		for _, want := range []string{
			"JOIN catalog_container_counts cic",
			"AND cic.leaf_count > 0",
			"AND ucs.watched_count >= cic.leaf_count",
		} {
			if !strings.Contains(q, want) {
				t.Errorf("%s missing materialized container count clause %q:\n%s", name, want, q)
			}
		}
		if strings.Contains(q, "container_item_counts") || strings.Contains(q, "LATERAL") {
			t.Errorf("%s must not reference retired container_item_counts or LATERAL:\n%s", name, q)
		}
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
			out[id] = *d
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
	svc := NewService(repo)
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

	// Verify 101 (already cached) was NOT re-queried in the batch DB call and
	// duplicates were coalesced (RBAC filtering on 104/301 runs post-load).
	repo.muBatch.Lock()
	queried := append([]int64(nil), repo.lastBatchIDs...)
	repo.muBatch.Unlock()
	slices.Sort(queried)
	if !slices.Equal(queried, []int64{102, 103, 104, 301, 999}) {
		t.Fatalf("unexpected batch miss IDs queried: %v, want [102 103 104 301 999]", queried)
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
	mergedSt := identitygraph.MergeUserPlaystates([]identitygraph.RawUserState{
		{UserID: 7, Watched: true, PositionMS: 0, PlayCount: 1, Favorite: false, LastPlayedAt: &tOld},
		{UserID: 7, Watched: false, PositionMS: 450_000, PlayCount: 0, Favorite: true, LastPlayedAt: &tNew},
	})
	if !mergedSt.Watched || mergedSt.PositionMS != 0 || mergedSt.PlayCount != 1 || !mergedSt.Favorite || mergedSt.LastPlayedAt == nil || !mergedSt.LastPlayedAt.Equal(tNew) {
		t.Fatalf("MergeUserPlaystates watched=true invariant violated: %+v", mergedSt)
	}

	// Two unwatched states preserve the newer position_ms.
	unwatchedSt := identitygraph.MergeUserPlaystates([]identitygraph.RawUserState{
		{UserID: 8, Watched: false, PositionMS: 120_000, PlayCount: 0, LastPlayedAt: &tOld},
		{UserID: 8, Watched: false, PositionMS: 300_000, PlayCount: 0, LastPlayedAt: &tNew},
	})
	if unwatchedSt.Watched || unwatchedSt.PositionMS != 300_000 {
		t.Fatalf("MergeUserPlaystates unwatched merge failed: %+v", unwatchedSt)
	}

	// 2. catalog metadata merge preserves target fields & locked_fields, fills empty slots,
	//    and unions genres/tags/studios/artwork (external_ids are solely in catalog_item_external_ids).
	targetMeta := &identitygraph.RawCatalogMetadata{
		ItemID:       10,
		Overview:     "Target overview",
		Tagline:      "",
		Genres:       []string{"Sci-Fi"},
		Tags:         []string{"4K"},
		StudioNames:  []string{"Syncopy"},
		Artwork:      map[string]any{"poster": "poster-target"},
		LockedFields: []string{"tagline"},
	}
	sourceMetas := []identitygraph.RawCatalogMetadata{{
		ItemID:      11,
		Overview:    "Source overview should not overwrite",
		Tagline:     "Source tagline blocked by lock",
		Genres:      []string{"sci-fi", "Drama"},
		Tags:        []string{"HDR", "4k"},
		StudioNames: []string{"syncopy", "Warner Bros."},
		Artwork:     map[string]any{"poster": "poster-source", "backdrop": "backdrop-source"},
	}}
	mergedMeta := identitygraph.MergeCatalogMetadata(targetMeta, sourceMetas)
	if mergedMeta.Overview != "Target overview" {
		t.Fatalf("target overview overwritten: %q", mergedMeta.Overview)
	}
	if mergedMeta.Tagline != "" {
		t.Fatalf("locked tagline was overwritten: %q", mergedMeta.Tagline)
	}
	if !slices.Equal(mergedMeta.LockedFields, []string{"tagline"}) {
		t.Fatalf("locked_fields not preserved: %v", mergedMeta.LockedFields)
	}
	if !slices.Equal(mergedMeta.Genres, []string{"Sci-Fi", "Drama"}) {
		t.Fatalf("genres union mismatch: %v", mergedMeta.Genres)
	}
	if !slices.Equal(mergedMeta.Tags, []string{"4k", "hdr"}) {
		t.Fatalf("tags union/lowercase mismatch: %v", mergedMeta.Tags)
	}
	if !slices.Equal(mergedMeta.StudioNames, []string{"Syncopy", "Warner Bros."}) {
		t.Fatalf("studios union mismatch: %v", mergedMeta.StudioNames)
	}
	if mergedMeta.Artwork["poster"] != "poster-target" || mergedMeta.Artwork["backdrop"] != "backdrop-source" {
		t.Fatalf("artwork merge mismatch: %+v", mergedMeta.Artwork)
	}

	// 3. Verify identitygraph/graph.go SQL closure statements cover catalog_orderings reparenting,
	//    item_entities merge, SplitVersion metadata/entities/external_ids copy, and zero InvalidateAllUsers calls.
	igBytes, err := os.ReadFile(filepath.Join("identitygraph", "graph.go"))
	if err != nil {
		t.Fatalf("read identitygraph/graph.go: %v", err)
	}
	igFacadeBytes, err := os.ReadFile("identity_graph.go")
	if err != nil {
		t.Fatalf("read identity_graph.go: %v", err)
	}
	igSrc := string(igBytes) + "\n" + string(igFacadeBytes)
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
	//    and publishes affected_user_ids on TopicCatalogWakeup without invalidate_users.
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

	svc := NewService(igRepo)

	var gotDelta *CatalogDelta
	var deltaMu sync.Mutex
	svc.SetCatalogNotifier(CatalogNotifierFunc(func(_ context.Context, d CatalogDelta) {
		deltaMu.Lock()
		cp := d
		gotDelta = &cp
		deltaMu.Unlock()
	}))

	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	// Seed write-through overlay deltas for all 3 users.
	svc.ApplyPlaystate(1, 10, UserItemSummary{Watched: true, PlayCount: 1})
	svc.ApplyPlaystate(2, 10, UserItemSummary{PositionMS: 60_000})
	svc.ApplyPlaystate(3, 99, UserItemSummary{Watched: true, PlayCount: 1})
	if got := svc.Stats().CachedUsers; got != 3 {
		t.Fatalf("expected 3 cached overlay users before SplitVersion, got %d", got)
	}

	res, err := svc.SplitVersion(ctx, 10, 200, "Dune (IMAX)")
	if err != nil {
		t.Fatalf("SplitVersion: %v", err)
	}
	if !slices.Equal(res.AffectedUserIDs, []int64{1, 2}) {
		t.Fatalf("SplitResult.AffectedUserIDs = %v, want [1 2]", res.AffectedUserIDs)
	}

	// Unrelated user 3 MUST remain cached in the write-through overlay while affected users 1 & 2 are evicted!
	if got := svc.Stats().CachedUsers; got != 1 {
		t.Fatalf("expected only unrelated user 3 cached after SplitVersion, got CachedUsers=%d", got)
	}
	if deltas := svc.getWriteThroughDeltas(3); len(deltas) != 1 || !deltas[99].State.Watched {
		t.Fatalf("unrelated user 3 delta was evicted by SplitVersion: %+v", deltas)
	}
	for _, uid := range []int64{1, 2} {
		if deltas := svc.getWriteThroughDeltas(uid); len(deltas) != 0 {
			t.Fatalf("affected user %d delta was not evicted by SplitVersion: %+v", uid, deltas)
		}
	}

	deltaMu.Lock()
	defer deltaMu.Unlock()
	if gotDelta == nil {
		t.Fatalf("expected CatalogDelta notification from SplitVersion")
	}
	if gotDelta.InvalidateUsers {
		t.Fatalf("SplitVersion CatalogDelta must not set InvalidateUsers: %+v", *gotDelta)
	}
	if !slices.Equal(gotDelta.AffectedUserIDs, []int64{1, 2}) {
		t.Fatalf("unexpected AffectedUserIDs in CatalogDelta: %+v", *gotDelta)
	}
}

func TestServicePGDirectSingleSourceOfTruth(t *testing.T) {
	repo := newMemRepo()
	repo.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 2}, []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune", AddedAtUnix: 2000, DurationMS: 9_000_000},
		{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Arrival", SortTitle: "arrival", AddedAtUnix: 1000, DurationMS: 7_000_000},
	})
	repo.setLibrary(LibraryView{ID: 2, Name: "Music", Kind: LibraryKindMusic, ItemCount: 2}, []ItemSummary{
		{ID: 201, LibraryID: 2, Kind: KindAlbum, Title: "Discovery", SortTitle: "discovery", AddedAtUnix: 1500},
		{ID: 202, LibraryID: 2, Kind: KindTrack, Title: "One More Time", SortTitle: "01", ParentID: 201, GroupNum: 1, ItemNum: 1, AddedAtUnix: 1501},
	})
	repo.setUserState(7, map[int64]UserItemSummary{
		101: {Watched: false, Favorite: true, PlayCount: 3, PositionMS: 12_000, LastPlayedUnix: 5000},
	})

	svc := NewService(repo)
	ctx := context.Background()
	acc := allAccess(7)

	// 1. RefreshAll / RefreshLibrary / RefreshItems keep Go-heap shards/items at 0.
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	if err := svc.RefreshLibrary(ctx, 1); err != nil {
		t.Fatalf("RefreshLibrary: %v", err)
	}
	if err := svc.RefreshItems(ctx, 1, []int64{101}); err != nil {
		t.Fatalf("RefreshItems: %v", err)
	}
	if st := svc.Stats(); st.CachedUsers != 0 {
		t.Fatalf("expected 0 cached users before playstate writes, got %+v", st)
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
}

type batchPGDirectStubRepo struct {
	*memRepo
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
	repo := &batchPGDirectStubRepo{memRepo: base}
	svc := NewService(repo)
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

type testExternalOverlay struct {
	mu          sync.Mutex
	entries     map[int64]map[int64]playstateoverlay.Entry
	invUser     []int64
	invAllCalls int
}

func (o *testExternalOverlay) set(userID, itemID int64, entry playstateoverlay.Entry) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.entries == nil {
		o.entries = make(map[int64]map[int64]playstateoverlay.Entry)
	}
	u := o.entries[userID]
	if u == nil {
		u = make(map[int64]playstateoverlay.Entry)
		o.entries[userID] = u
	}
	u[itemID] = entry
}

func (o *testExternalOverlay) HasUserOverlay(userID int64) bool {
	o.mu.Lock()
	has := len(o.entries[userID]) > 0
	o.mu.Unlock()
	return has
}

func (o *testExternalOverlay) LookupOverlay(userID, itemID int64) (playstateoverlay.Entry, bool) {
	o.mu.Lock()
	d, ok := o.entries[userID][itemID]
	o.mu.Unlock()
	return d, ok
}

func (o *testExternalOverlay) RecentUserDeltas(userID int64) map[int64]playstateoverlay.Entry {
	o.mu.Lock()
	defer o.mu.Unlock()
	u := o.entries[userID]
	if len(u) == 0 {
		return nil
	}
	cp := make(map[int64]playstateoverlay.Entry, len(u))
	for k, v := range u {
		cp[k] = v
	}
	return cp
}

func (o *testExternalOverlay) InvalidateUserOverlay(userID int64) {
	o.mu.Lock()
	delete(o.entries, userID)
	o.invUser = append(o.invUser, userID)
	o.mu.Unlock()
}

func (o *testExternalOverlay) InvalidateAllUserOverlays() {
	o.mu.Lock()
	clear(o.entries)
	o.invAllCalls++
	o.mu.Unlock()
}

func (o *testExternalOverlay) OverlayStats() (int, int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var bytes int64
	for _, u := range o.entries {
		bytes += 128 + int64(len(u))*64
	}
	return len(o.entries), bytes
}

func TestSetPlaystateOverlayDelegatesReadsInvalidationAndStats(t *testing.T) {
	repo := newMemRepo()
	repo.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 2}, []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune", AddedAtUnix: 2000},
		{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Arrival", SortTitle: "arrival", AddedAtUnix: 1000},
	})
	svc := NewService(repo)
	ext := &testExternalOverlay{}
	svc.SetPlaystateOverlay(ext)

	ext.set(7, 101, playstateoverlay.Entry{
		State:        playstateoverlay.State{PositionMS: 55_000, LastPlayedUnix: 9000},
		ProgressOnly: true,
	})
	ext.set(7, 102, playstateoverlay.Entry{
		State: playstateoverlay.State{Watched: true, Favorite: true, PlayCount: 3, LastPlayedUnix: 9500},
	})
	svc.BumpUserPlaystateGen(7)

	ctx := context.Background()
	acc := allAccess(7)
	home, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home: %v", err)
	}
	if len(home.Resume) != 1 || home.Resume[0].ID != 101 || home.Resume[0].UserState.PositionMS != 55_000 {
		t.Fatalf("expected external overlay to promote 101 into Resume, got %+v", home.Resume)
	}
	sum102, err := svc.GetItemSummary(ctx, acc, 102)
	if err != nil || !sum102.UserState.Watched || !sum102.UserState.Favorite || sum102.UserState.PlayCount != 3 {
		t.Fatalf("expected external point overlay on 102, got %+v err=%v", sum102.UserState, err)
	}
	if st := svc.Stats(); st.CachedUsers != 1 || st.UserStateBytes != 128+2*64 {
		t.Fatalf("unexpected delegated Stats: %+v", st)
	}

	svc.InvalidateUser(7)
	if len(ext.invUser) != 1 || ext.invUser[0] != 7 {
		t.Fatalf("expected delegated InvalidateUser(7), got %v", ext.invUser)
	}
	svc.InvalidateAllUsers()
	if ext.invAllCalls != 1 {
		t.Fatalf("expected delegated InvalidateAllUsers, got %d", ext.invAllCalls)
	}
	if st := svc.Stats(); st.CachedUsers != 0 {
		t.Fatalf("expected 0 cached users after InvalidateAllUsers, got %d", st.CachedUsers)
	}
}

type stubSearchEngine struct {
	mu            sync.Mutex
	indexDir      string
	ready         bool
	searchCalls   int
	searchIDs     []int64
	deletedLibs   []int64
	deletedItems  []int64
	upsertedIDs   []int64
	failCommit    bool
	commitCalls   int
	resetCalls    int
	docCount      uint64
	syncWatermark time.Time
	searchErr     error
}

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
func (e *stubSearchEngine) Commit(_ context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.commitCalls++
	if e.failCommit {
		return errors.New("simulated commit failure")
	}
	return nil
}
func (e *stubSearchEngine) Search(context.Context, search.SearchQuery) ([]int64, error) {
	e.mu.Lock()
	e.searchCalls++
	err := e.searchErr
	ids := slices.Clone(e.searchIDs)
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return ids, nil
}

type stubSearchStore struct {
	mu          sync.Mutex
	docsByID    map[int64]search.Document
	summaries   map[int64]ItemSummary
	updatedAt   map[int64]time.Time
	deletedAt   map[int64]time.Time
	activeLibs  []int64
	hydrateCall int
}

func (s *stubSearchStore) FetchSearchItemIDsUpdatedSince(_ context.Context, since time.Time, limit int) ([]int64, []int64, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var upserts, deletes []int64
	for id, ts := range s.updatedAt {
		if !ts.Before(since) {
			if _, del := s.deletedAt[id]; del {
				deletes = append(deletes, id)
			} else {
				upserts = append(upserts, id)
			}
		}
	}
	slices.Sort(upserts)
	slices.Sort(deletes)
	if limit > 0 && len(upserts) > limit {
		upserts = upserts[:limit]
	}
	return upserts, deletes, time.Now().UTC(), nil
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
func (s *stubSearchStore) LoadItemSummariesByIDs(_ context.Context, _ UserAccess, itemIDs []int64) ([]ItemSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hydrateCall++
	out := make([]ItemSummary, 0, len(itemIDs))
	for _, id := range itemIDs {
		if it, ok := s.summaries[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

type pgDirectWithSearchStore struct {
	*memRepo
	*stubSearchStore
}

func TestGridsRouteDirectlyToRepoWhileSearchUsesSearchEngineAndHydratesInOrder(t *testing.T) {
	base := newMemRepo()
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 2}, []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune"},
		{ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Arrival", SortTitle: "arrival"},
	})
	store := &stubSearchStore{
		activeLibs: []int64{1},
		summaries: map[int64]ItemSummary{
			101: {ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune"},
			102: {ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Arrival", SortTitle: "arrival"},
		},
	}
	repo := &pgDirectWithSearchStore{
		memRepo:         base,
		stubSearchStore: store,
	}
	eng := &stubSearchEngine{ready: false, searchIDs: []int64{102, 101}}
	svc := NewService(repo)
	svc.SetSearchEngine(eng)

	ctx := context.Background()
	acc := allAccess(7)
	boolFalse := false
	boolTrue := true

	// 1. Even while SearchEngine is not ready, BrowseLibrary and QueryLongTail serve directly from Repository.
	if _, _, err := svc.BrowseLibrary(ctx, acc, 1, KindMovie, SortBySortTitle, false, 0, 20); err != nil {
		t.Fatalf("BrowseLibrary while SearchEngine unready: %v", err)
	}
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Watched:    &boolFalse,
		Limit:      20,
	}); err != nil {
		t.Fatalf("pure Watched=false QueryLongTail while SearchEngine unready: %v", err)
	}
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Favorite:   &boolTrue,
		Limit:      20,
	}); err != nil {
		t.Fatalf("pure Favorite=true QueryLongTail while SearchEngine unready: %v", err)
	}
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Genres:     []string{"sci-fi"},
		Watched:    &boolFalse,
		Limit:      20,
	}); err != nil {
		t.Fatalf("multi-facet QueryLongTail while SearchEngine unready: %v", err)
	}
	if base.fallbackCalls.Load() != 1 || base.longTailCalls.Load() != 3 {
		t.Fatalf("expected grids to hit repo directly (fallback=1, longTail=3), got fallback=%d longTail=%d",
			base.fallbackCalls.Load(), base.longTailCalls.Load())
	}

	// 2. Search uses SearchEngine ranked IDs -> LoadItemSummariesByIDs preserving order + live playstate overlay.
	eng.SetReady(true)
	svc.ApplyProgressDelta(acc.UserID, 102, 42_000, 999)
	hits, err := svc.Search(ctx, acc, "dune", nil, 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 2 || hits[0].ID != 102 || hits[1].ID != 101 {
		t.Fatalf("Search did not preserve SearchEngine rank order [102, 101]: %+v", hits)
	}
	if hits[0].UserState.PositionMS != 42_000 {
		t.Fatalf("Search did not apply live playstate overlay: %+v", hits[0].UserState)
	}
	if eng.searchCalls != 1 || store.hydrateCall != 1 {
		t.Fatalf("expected 1 search + 1 hydration call, got search=%d hydrate=%d", eng.searchCalls, store.hydrateCall)
	}
}

func TestBuildLongTailQueryAndRankedHydrationSQL(t *testing.T) {
	yMin := int16(2010)
	yMax := int16(2024)
	watched := false
	fav := true
	maxRating := int16(13)
	acc := UserAccess{
		UserID:            5,
		AllowedLibraries:  map[int64]struct{}{1: {}, 2: {}},
		MaxParentalRating: &maxRating,
		BlockedTags:       []string{"NSFW"},
	}

	sqlText, args, ok := buildLongTailQuery(acc, LongTailFilter{
		LibraryIDs:     []int64{1, 2},
		Kinds:          []ItemKind{KindMovie, KindSeries},
		Genres:         []string{"Sci-Fi"},
		Tags:           []string{"IMAX"},
		EntityID:       42,
		Years:          []int16{2014, 2020},
		YearMin:        &yMin,
		YearMax:        &yMax,
		NameStartsWith: "Star",
		Codec:          "hevc",
		MinHeight:      1080,
		MaxHeight:      2160,
		VideoRange:     VideoRangeDV,
		Watched:        &watched,
		Favorite:       &fav,
		SortBy:         SortByCommunityRating,
		Desc:           true,
		Offset:         24,
		Limit:          48,
	})
	if !ok || len(args) == 0 {
		t.Fatalf("expected valid long-tail query, got ok=%v args=%v", ok, args)
	}
	for _, want := range []string{
		"ci.genres &&",
		"ci.tags &&",
		"item_entities ie",
		"ci.release_year = ANY(",
		"ci.release_year >=",
		"ci.release_year <=",
		`lower(ci.sort_title) COLLATE "C" LIKE`,
		"ci.primary_video_codec = lower(",
		"ci.max_video_height >=",
		"ci.max_video_height > 0 AND ci.max_video_height <=",
		"ci.has_dolby_vision = TRUE",
		"uis.watched",
		"uis.favorite",
		"ci.community_rating DESC NULLS LAST",
	} {
		if !strings.Contains(sqlText, want) {
			t.Errorf("buildLongTailQuery missing clause %q:\n%s", want, sqlText)
		}
	}

	aggSQL, _, ok := buildLongTailQuery(acc, LongTailFilter{
		VideoRange:            VideoRangeHLG,
		AggregateSeriesHeight: true,
		Limit:                 10,
	})
	if !ok {
		t.Fatal("expected valid series-aggregated HLG query")
	}
	for _, want := range []string{
		"ci.kind <> 'series' AND ci.has_hlg = TRUE",
		"ep.has_hlg = TRUE",
		"ep.parental_rating <=",
	} {
		if !strings.Contains(aggSQL, want) {
			t.Errorf("series-aggregated VideoRange SQL missing %q:\n%s", want, aggSQL)
		}
	}
	if _, _, ok := buildLongTailQuery(acc, LongTailFilter{VideoRange: VideoRange("sdr"), Limit: 10}); ok {
		t.Fatal("expected invalid VideoRange to fail buildLongTailQuery")
	}

	hashSQL, _, ok := buildLongTailQuery(acc, LongTailFilter{NameStartsWith: "#", Limit: 10})
	if !ok || !strings.Contains(hashSQL, `~ '^[^[:alpha:]]'`) {
		t.Fatalf("expected # prefix regex in SQL, got ok=%v sql=%s", ok, hashSQL)
	}

	// Ranked search hydration must preserve unnest WITH ORDINALITY rank order and enforce RBAC.
	hydSQL, hydArgs, ok := buildLoadItemSummariesByIDsQuery(acc, []int64{9, 3, 7})
	if !ok || len(hydArgs) == 0 {
		t.Fatalf("expected valid hydration query, got ok=%v args=%v", ok, hydArgs)
	}
	for _, want := range []string{
		"WITH ORDINALITY AS u(id, rn)",
		"ci.deleted_at IS NULL",
		"l.deleted_at IS NULL",
		"ci.parental_rating <= ",
		"ORDER BY p.rn ASC",
	} {
		if !strings.Contains(hydSQL, want) {
			t.Errorf("buildLoadItemSummariesByIDsQuery missing %q:\n%s", want, hydSQL)
		}
	}
}

func TestServiceColdOverlayFastPathZeroAllocs(t *testing.T) {
	svc := NewService(nil)
	if got := svc.getWriteThroughDeltas(1); got != nil {
		t.Fatalf("expected nil deltas for cold service, got %+v", got)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if d := svc.getWriteThroughDeltas(1); d != nil {
			t.Fatalf("expected nil deltas on fast path")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs on cold getWriteThroughDeltas fast path, got %v", allocs)
	}
}

func TestSearchFailFastWithoutPGFallback(t *testing.T) {
	ctx := context.Background()
	base := newMemRepo()
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 1}, []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune"},
	})
	repo := &pgDirectWithSearchStore{
		memRepo:         base,
		stubSearchStore: &stubSearchStore{activeLibs: []int64{1}},
	}
	eng := &stubSearchEngine{ready: false}
	svc := NewService(repo)
	svc.SetSearchEngine(eng)
	acc := allAccess(7)

	// 1. When SearchEngine is attached but not yet ready, full-text Search fails fast
	//    with ErrSearchUnavailable instead of falling through to repo fallback.
	if _, err := svc.Search(ctx, acc, "dune", nil, 10); !errors.Is(err, ErrSearchUnavailable) {
		t.Fatalf("Search while unready = %v, want ErrSearchUnavailable", err)
	}

	// 2. When SearchEngine is ready and returns an error, propagate the error instead of falling back.
	wantSearchErr := errors.New("search engine backend broken")
	eng.SetReady(true)
	eng.searchErr = wantSearchErr

	if _, err := svc.Search(ctx, acc, "dune", nil, 10); !errors.Is(err, wantSearchErr) {
		t.Fatalf("Search engine error = %v, want %v", err, wantSearchErr)
	}
}


func TestSingleNodeSearchSyncerQueueSweepAndRebuild(t *testing.T) {
	ctx := context.Background()
	indexDir := t.TempDir()
	eng := &stubSearchEngine{indexDir: indexDir}
	now := time.Now().UTC()
	store := &stubSearchStore{
		docsByID: map[int64]search.Document{
			1: {ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Alpha"},
			2: {ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Beta"},
		},
		updatedAt:  map[int64]time.Time{1: now, 2: now},
		deletedAt:  map[int64]time.Time{},
		activeLibs: []int64{1},
	}
	sy := NewSearchSyncer(store, eng, SearchSyncerConfig{
		FlushInterval: 20 * time.Millisecond,
		SweepInterval: time.Hour,
		BatchSize:     100,
	})

	// 1. Cold Sync triggers FullRebuild and marks engine ready.
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("cold Sync: %v", err)
	}
	if !eng.Ready() || eng.resetCalls != 1 {
		t.Fatalf("expected cold rebuild: ready=%v resets=%d", eng.Ready(), eng.resetCalls)
	}
	if sy.Status().LastIndexedAt.IsZero() {
		t.Fatal("expected LastIndexedAt set after cold FullRebuild")
	}

	// 2. EnqueueDelta sweeps updated items and evicts hard-deleted item IDs.
	store.mu.Lock()
	store.docsByID[3] = search.Document{ItemID: 3, LibraryID: 1, Kind: "movie", Title: "Gamma"}
	store.updatedAt[3] = time.Now().UTC()
	delete(store.docsByID, 2)
	store.mu.Unlock()

	sy.EnqueueDelta(CatalogDelta{LibraryID: 1, ItemIDs: []int64{3}, DeletedItemIDs: []int64{2}})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	eng.mu.Lock()
	upserted := slices.Clone(eng.upsertedIDs)
	deleted := slices.Clone(eng.deletedItems)
	eng.mu.Unlock()
	if !slices.Contains(upserted, int64(3)) || !slices.Contains(deleted, int64(2)) {
		t.Fatalf("sync mismatch: upserted=%v deleted=%v", upserted, deleted)
	}

	// 3. Library-wide EnqueueDelta without explicit ItemIDs sets needsSweep so
	// Sync executes an incremental sweep immediately instead of waiting for SweepInterval.
	store.mu.Lock()
	store.docsByID[4] = search.Document{ItemID: 4, LibraryID: 1, Kind: "movie", Title: "Delta"}
	store.updatedAt[4] = time.Now().UTC()
	store.mu.Unlock()

	sy.EnqueueDelta(CatalogDelta{LibraryID: 1, Upserted: 50})
	if !sy.hasPendingWork() {
		t.Fatal("expected hasPendingWork() == true after library-wide EnqueueDelta")
	}
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("Sync (needsSweep): %v", err)
	}
	if sy.hasPendingWork() {
		t.Fatal("expected hasPendingWork() == false after Sync sweep")
	}
	eng.mu.Lock()
	has4 := slices.Contains(eng.upsertedIDs, int64(4))
	eng.mu.Unlock()
	if !has4 {
		t.Fatalf("Sync needsSweep did not pick up item 4: upserted=%v", eng.upsertedIDs)
	}
}

type countingKindRepo struct {
	UnimplementedRepository
	libs        []LibraryView
	countsByLib map[int64]map[ItemKind]int
	countCalls  atomic.Int64
	browseCalls atomic.Int64
	lastLibIDs  []int64
}

func (r *countingKindRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	return r.libs, nil
}

func (r *countingKindRepo) GetItemDetail(context.Context, int64) (*ItemDetail, error) {
	return nil, ErrNotFound
}

func (r *countingKindRepo) CountItemsByKind(_ context.Context, _ UserAccess, libraryIDs []int64) (map[ItemKind]int, error) {
	r.countCalls.Add(1)
	r.lastLibIDs = slices.Clone(libraryIDs)
	out := make(map[ItemKind]int)
	for _, id := range libraryIDs {
		for k, n := range r.countsByLib[id] {
			out[k] += n
		}
	}
	return out, nil
}

func (r *countingKindRepo) QueryLongTail(context.Context, UserAccess, LongTailFilter) ([]ItemSummary, int, error) {
	r.browseCalls.Add(1)
	return nil, 0, nil
}

func (r *countingKindRepo) QueryLibrary(context.Context, UserAccess, int64, ItemKind, SortField, bool, int, int) ([]ItemSummary, int, error) {
	r.browseCalls.Add(1)
	return nil, 0, nil
}

func TestBuildCountItemsByKindQuery(t *testing.T) {
	q, args := buildCountItemsByKindQuery(UserAccess{AllLibraries: true}, []int64{1, 2})
	want := "SELECT ci.kind, COUNT(*)::int FROM catalog_items ci WHERE ci.library_id = ANY($1::bigint[]) AND ci.deleted_at IS NULL GROUP BY ci.kind"
	if q != want {
		t.Fatalf("unfiltered SQL =\n%s\nwant:\n%s", q, want)
	}
	if len(args) != 1 {
		t.Fatalf("unfiltered args len = %d, want 1", len(args))
	}

	maxRating := int16(13)
	q2, args2 := buildCountItemsByKindQuery(UserAccess{
		AllLibraries:      true,
		MaxParentalRating: &maxRating,
		BlockedTags:       []string{"NSFW"},
	}, []int64{1})
	if strings.Contains(q2, "catalog_metadata") ||
		!strings.Contains(q2, "ci.parental_rating <= $2") ||
		!strings.Contains(q2, "(ci.tags IS NULL OR NOT (ci.tags && $3::text[]))") {
		t.Fatalf("filtered SQL missing expected RBAC predicates:\n%s", q2)
	}
	if len(args2) != 3 {
		t.Fatalf("filtered args len = %d, want 3", len(args2))
	}
}

func TestServiceCountItemsByKindSingleQueryAndFallback(t *testing.T) {
	ctx := context.Background()

	// 1. Repository implementing ItemKindCountRepository executes in 1 query with 0 BrowseLibrary calls.
	repo := &countingKindRepo{
		libs: []LibraryView{
			{ID: 1, Name: "Movies", Kind: LibraryKindMovie},
			{ID: 2, Name: "TV", Kind: LibraryKindTV},
			{ID: 3, Name: "Music", Kind: LibraryKindMusic},
		},
		countsByLib: map[int64]map[ItemKind]int{
			1: {KindMovie: 7},
			2: {KindSeries: 2, KindSeason: 4, KindEpisode: 30},
			3: {KindAlbum: 5, KindTrack: 48},
		},
	}
	svc := NewService(repo)

	allCounts, err := svc.CountItemsByKind(ctx, UserAccess{UserID: 1, AllLibraries: true})
	if err != nil {
		t.Fatalf("CountItemsByKind(all): %v", err)
	}
	if repo.countCalls.Load() != 1 || repo.browseCalls.Load() != 0 {
		t.Fatalf("expected 1 count call and 0 browse calls, got count=%d browse=%d", repo.countCalls.Load(), repo.browseCalls.Load())
	}
	if allCounts[KindMovie] != 7 || allCounts[KindSeries] != 2 || allCounts[KindEpisode] != 30 || allCounts[KindAlbum] != 5 || allCounts[KindTrack] != 48 {
		t.Fatalf("unexpected allCounts: %+v", allCounts)
	}

	// Restricted user only passes authorized library IDs.
	subCounts, err := svc.CountItemsByKind(ctx, UserAccess{UserID: 2, AllowedLibraries: map[int64]struct{}{1: {}, 3: {}}})
	if err != nil {
		t.Fatalf("CountItemsByKind(restricted): %v", err)
	}
	if repo.countCalls.Load() != 2 || !slices.Equal(repo.lastLibIDs, []int64{1, 3}) {
		t.Fatalf("expected 2nd count call with libs [1 3], got calls=%d libs=%v", repo.countCalls.Load(), repo.lastLibIDs)
	}
	if subCounts[KindMovie] != 7 || subCounts[KindSeries] != 0 || subCounts[KindAlbum] != 5 || subCounts[KindTrack] != 48 {
		t.Fatalf("unexpected subCounts: %+v", subCounts)
	}

	// 2. Fallback path when repository does not implement ItemKindCountRepository.
	mem := newMemRepo()
	mem.setLibrary(LibraryView{ID: 10, Name: "Movies", Kind: LibraryKindMovie}, []ItemSummary{
		{ID: 1, LibraryID: 10, Kind: KindMovie, Title: "A", SortTitle: "a"},
		{ID: 2, LibraryID: 10, Kind: KindMovie, Title: "B", SortTitle: "b"},
	})
	mem.setLibrary(LibraryView{ID: 20, Name: "Music", Kind: LibraryKindMusic}, []ItemSummary{
		{ID: 3, LibraryID: 20, Kind: KindAlbum, Title: "Al", SortTitle: "al"},
		{ID: 4, LibraryID: 20, Kind: KindTrack, Title: "Tr", SortTitle: "tr"},
	})
	fbSvc := NewService(mem)
	fbCounts, err := fbSvc.CountItemsByKind(ctx, UserAccess{UserID: 1, AllLibraries: true})
	if err != nil {
		t.Fatalf("CountItemsByKind(fallback): %v", err)
	}
	if fbCounts[KindMovie] != 2 || fbCounts[KindAlbum] != 1 || fbCounts[KindTrack] != 1 {
		t.Fatalf("unexpected fallback counts: %+v", fbCounts)
	}
}

func TestLongTailFilterIDsAndPushdownServiceMethods(t *testing.T) {
	// 1. Verify buildLongTailQuery emits ci.id = ANY(...) for LongTailFilter.IDs.
	q, args, ok := buildLongTailQuery(UserAccess{UserID: 1, AllLibraries: true}, LongTailFilter{
		IDs:    []int64{10, 20, 10, -5},
		Limit:  10,
		SortBy: SortBySortTitle,
	})
	if !ok {
		t.Fatal("buildLongTailQuery with valid IDs returned ok=false")
	}
	if !strings.Contains(q, "ci.id = ANY(") {
		t.Fatalf("expected ci.id = ANY(...) in SQL:\n%s", q)
	}
	if len(args) == 0 {
		t.Fatal("expected non-empty SQL args")
	}
	if _, _, ok := buildLongTailQuery(UserAccess{UserID: 1, AllLibraries: true}, LongTailFilter{IDs: []int64{0, -1}}); ok {
		t.Fatal("expected ok=false when IDs contains only non-positive values")
	}

	// 2. Verify GetItemSummaries, SeriesEpisodes, and ListFacets via Service.
	mem := newMemRepo()
	mem.setLibrary(LibraryView{ID: 1, Name: "TV", Kind: LibraryKindTV}, []ItemSummary{
		{ID: 100, LibraryID: 1, Kind: KindSeries, Title: "Show", SortTitle: "show", ReleaseYear: 2024, Tags: []string{"Sci-Fi"}},
		{ID: 101, LibraryID: 1, Kind: KindSeason, Title: "Season 1", SortTitle: "s01", SeriesID: 100, ParentID: 100, GroupNum: 1},
		{ID: 102, LibraryID: 1, Kind: KindEpisode, Title: "Ep 1", SortTitle: "e01", SeriesID: 100, ParentID: 101, GroupNum: 1, ItemNum: 1, ReleaseYear: 2024},
		{ID: 103, LibraryID: 1, Kind: KindEpisode, Title: "Ep 2", SortTitle: "e02", SeriesID: 100, ParentID: 101, GroupNum: 1, ItemNum: 2, ReleaseYear: 2025},
	})
	mem.setLibrary(LibraryView{ID: 2, Name: "Restricted", Kind: LibraryKindMovie}, []ItemSummary{
		{ID: 200, LibraryID: 2, Kind: KindMovie, Title: "Secret", SortTitle: "secret", ReleaseYear: 2020},
	})
	mem.setDetail(&ItemDetail{
		ItemSummary: ItemSummary{ID: 100, LibraryID: 1, Kind: KindSeries, Title: "Show", ReleaseYear: 2024, Tags: []string{"Sci-Fi"}},
		Genres:      []string{"Drama", "drama", "Action"},
	})

	svc := NewService(mem)
	ctx := context.Background()
	acc := UserAccess{UserID: 7, AllowedLibraries: map[int64]struct{}{1: {}}}

	batch, err := svc.GetItemSummaries(ctx, acc, []int64{100, 102, 200, 100})
	if err != nil {
		t.Fatalf("GetItemSummaries: %v", err)
	}
	if len(batch) != 2 || batch[100].Title != "Show" || batch[102].Title != "Ep 1" {
		t.Fatalf("unexpected GetItemSummaries result: %+v", batch)
	}
	if _, leaked := batch[200]; leaked {
		t.Fatal("GetItemSummaries leaked item from unauthorized library")
	}

	eps, err := svc.SeriesEpisodes(ctx, acc, 100, 0)
	if err != nil {
		t.Fatalf("SeriesEpisodes: %v", err)
	}
	if len(eps) != 2 || eps[0].ID != 102 || eps[1].ID != 103 {
		t.Fatalf("unexpected SeriesEpisodes: %+v", eps)
	}

	facets, err := svc.ListFacets(ctx, acc, 1, nil)
	if err != nil {
		t.Fatalf("ListFacets: %v", err)
	}
	if !slices.Equal(facets.Genres, []string{"Action", "Drama"}) ||
		!slices.Equal(facets.Tags, []string{"Sci-Fi"}) ||
		!slices.Equal(facets.Years, []int{2025, 2024}) {
		t.Fatalf("unexpected ListFacets: %+v", facets)
	}
	if _, err := svc.ListFacets(ctx, acc, 2, nil); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ListFacets unauthorized lib err = %v, want ErrForbidden", err)
	}
}
