package catalog

import (
	"context"
	"encoding/json"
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

	"github.com/moooyo/goby/internal/platform/bus"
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

	// Default config has MaxCachedUsers = 16,384 (explicitly proving no 4,096 ceiling).
	idx := NewIndex(DefaultIndexConfig())
	svc := NewService(idx, repo)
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

	if got := idx.Stats().CachedUsers; got != numUsers {
		t.Fatalf("expected all %d users resident in 64-shard overlay LRU (no 4,096 ceiling), got %d", numUsers, got)
	}

	// Verify bounded global eviction when MaxCachedUsers is explicitly small.
	smallIdx := NewIndex(IndexConfig{MaxMemoryBytes: DefaultMaxMemoryBytes, MaxCachedUsers: 8})
	smallSvc := NewService(smallIdx, repo)
	for uid := int64(1); uid <= 20; uid++ {
		smallSvc.ApplyPlaystate(uid, 10, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: uid})
	}
	if got := smallIdx.Stats().CachedUsers; got != 8 {
		t.Fatalf("expected bounded LRU size 8, got %d", got)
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

func TestSQLFallbackBlockedTagsCaseInsensitiveAndSingleSearchEngineContract(t *testing.T) {
	// 1. Verify case-insensitive BlockedTags normalization and SQL predicate generation on library browse.
	norm := normalizeBlockedTagsLower([]string{"NSFW", " Spoiler ", "nsfw", ""})
	if len(norm) != 2 || norm[0] != "nsfw" || norm[1] != "spoiler" {
		t.Fatalf("normalizeBlockedTagsLower = %v, want [nsfw spoiler]", norm)
	}

	access := UserAccess{
		UserID:       42,
		AllLibraries: true,
		BlockedTags:  []string{"NSFW", "Adult"},
	}
	sqlText, args := buildLibraryFallbackQuery(access, 1, KindMovie, SortBySortTitle, false, 0, 2)

	if strings.Contains(sqlText, "unnest(cm.tags)") {
		t.Fatalf("library browse SQL must use native GIN overlap instead of unnest(cm.tags):\n%s", sqlText)
	}
	if !strings.Contains(sqlText, "(cm.tags IS NULL OR NOT (cm.tags && ") {
		t.Fatalf("library browse SQL missing native GIN BlockedTags predicate:\n%s", sqlText)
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

	// 2. Single search engine contract: PGRepository does NOT implement SearchFallbackRepository
	//    and returns ErrSearchUnavailable for static multi-facet QueryLongTail when Tantivy is not ready.
	var pgRepo any = &PGRepository{}
	if _, ok := pgRepo.(SearchFallbackRepository); ok {
		t.Fatal("PGRepository must not implement retired SearchFallbackRepository")
	}
	for _, tc := range []struct {
		name   string
		filter LongTailFilter
	}{
		{"genres", LongTailFilter{Genres: []string{"Sci-Fi"}}},
		{"tags", LongTailFilter{Tags: []string{"4K"}}},
		{"entity", LongTailFilter{EntityID: 12}},
		{"years", LongTailFilter{Years: []int16{2024}}},
		{"codec", LongTailFilter{Codec: "hevc"}},
		{"min_height", LongTailFilter{MinHeight: 1080}},
		{"name_starts_with", LongTailFilter{NameStartsWith: "A"}},
	} {
		if !HasStaticFacet(tc.filter) {
			t.Fatalf("HasStaticFacet(%s) = false, want true", tc.name)
		}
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

	idx := NewIndex(IndexConfig{MaxMemoryBytes: DefaultMaxMemoryBytes, MaxCachedUsers: 16})
	svc := NewService(idx, base)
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
	longTailSQL, _, ok := buildLongTailQuery(acc, LongTailFilter{
		LibraryIDs: []int64{1, 2},
		Kinds:      []ItemKind{KindEpisode, KindMovie},
		Watched:    &watchedTrue,
		Favorite:   &favTrue,
		SortBy:     SortByPremiereDate,
		Desc:       true,
		Offset:     0,
		Limit:      25,
	})
	if !ok {
		t.Fatalf("buildLongTailQuery unexpectedly returned ok=false")
	}
	drillSQL, _ := buildSeriesChildrenQuery(acc, 1, 100, KindEpisode, true)

	queries := map[string]string{
		"QueryLibraryFallback":         libSQL,
		"queryHomeResume":              resumeSQL,
		"queryHomeLatest":              latestSQL,
		"queryHomeNextUp":              nextUpSQL,
		"QueryLongTail":                longTailSQL,
		"QuerySeriesDrillDownFallback": drillSQL,
		"loadItemSummaryRaw":           buildItemSummaryRawSQL(true),
	}
	for name, sqlText := range queries {
		if !strings.Contains(sqlText, "v_version_playable_summary") {
			t.Errorf("%s SQL does not join v_version_playable_summary:\n%s", name, sqlText)
		}
		if strings.Contains(sqlText, "SUM(ma.duration_ms)") {
			t.Errorf("%s SQL still computes duration directly from media_assets instead of playable_segments summary:\n%s", name, sqlText)
		}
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
	watchedTrue := true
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
	longTailSQL, _, ok := buildLongTailQuery(acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Watched:    &watchedTrue,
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

	// 1. Every catalog query must filter soft-deleted items and never bypass GIN with unnest(cm.tags).
	for name, q := range allQueries {
		if !strings.Contains(q, "ci.deleted_at IS NULL") {
			t.Errorf("%s SQL missing soft-delete predicate ci.deleted_at IS NULL:\n%s", name, q)
		}
		if strings.Contains(q, "unnest(cm.tags)") || strings.Contains(q, "unnest(sm.tags)") {
			t.Errorf("%s SQL still uses GIN-bypassing unnest on tags:\n%s", name, q)
		}
	}

	// 2. Native GIN && operator (zero COALESCE wrapper) for blocked tags.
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

	svc := NewService(NewIndex(DefaultIndexConfig()), igRepo)
	evBus := bus.NewMemoryBus("node-test")
	defer func() { _ = evBus.Close() }()
	svc.SetEventBus(evBus)

	var deltaPayload map[string]any
	var deltaMu sync.Mutex
	unsub := evBus.Subscribe(bus.TopicCatalogWakeup, func(_ context.Context, ev bus.Event) {
		deltaMu.Lock()
		defer deltaMu.Unlock()
		_ = json.Unmarshal(ev.Payload, &deltaPayload)
	})
	defer unsub()

	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	// Seed write-through overlay deltas for all 3 users.
	svc.ApplyPlaystate(1, 10, UserItemSummary{Watched: true, PlayCount: 1})
	svc.ApplyPlaystate(2, 10, UserItemSummary{PositionMS: 60_000})
	svc.ApplyPlaystate(3, 99, UserItemSummary{Watched: true, PlayCount: 1})
	if got := svc.Index().Stats().CachedUsers; got != 3 {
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
	if got := svc.Index().Stats().CachedUsers; got != 1 {
		t.Fatalf("expected only unrelated user 3 cached after SplitVersion, got CachedUsers=%d", got)
	}
	if deltas := svc.Index().getWriteThroughDeltas(3); len(deltas) != 1 || !deltas[99].state.Watched {
		t.Fatalf("unrelated user 3 delta was evicted by SplitVersion: %+v", deltas)
	}
	for _, uid := range []int64{1, 2} {
		if deltas := svc.Index().getWriteThroughDeltas(uid); len(deltas) != 0 {
			t.Fatalf("affected user %d delta was not evicted by SplitVersion: %+v", uid, deltas)
		}
	}

	deltaMu.Lock()
	defer deltaMu.Unlock()
	if deltaPayload == nil {
		t.Fatalf("expected TopicCatalogWakeup event from SplitVersion")
	}
	if _, hasLegacy := deltaPayload["invalidate_users"]; hasLegacy {
		t.Fatalf("TopicCatalogWakeup must not include invalidate_users key: %+v", deltaPayload)
	}
	rawUIDs, ok := deltaPayload["affected_user_ids"].([]any)
	if !ok || len(rawUIDs) != 2 || int64(rawUIDs[0].(float64)) != 1 || int64(rawUIDs[1].(float64)) != 2 {
		t.Fatalf("unexpected affected_user_ids in TopicCatalogWakeup: %+v", deltaPayload)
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

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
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

	// 3. Unwatched filter uses O(1) library_item_counts minus watched count + NOT EXISTS anti-join.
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

	// 4. Favorite filter uses filtered matched CTE on user_item_state.
	favTrue := true
	sqlFav, favArgs, ok := buildLongTailQuery(acc1, LongTailFilter{
		Kinds:    []ItemKind{KindMovie},
		Favorite: &favTrue,
		Limit:    50,
	})
	if !ok || !strings.Contains(sqlFav, "WITH matched AS") || !strings.Contains(sqlFav, "uis.favorite") {
		t.Fatalf("expected favorite matched CTE:\n%s", sqlFav)
	}
	for i := 1; i <= len(favArgs); i++ {
		if !strings.Contains(sqlFav, fmt.Sprintf("$%d", i)) {
			t.Fatalf("unused arg $%d in favorite SQL:\n%s", i, sqlFav)
		}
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
	searchErr    error
	gridErr      error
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
	e.mu.Lock()
	err := e.searchErr
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return nil, nil
}
func (e *stubSearchEngine) QueryGrid(context.Context, search.GridQuery) ([]search.Summary, int, error) {
	e.mu.Lock()
	e.gridCalls++
	err := e.gridErr
	e.mu.Unlock()
	if err != nil {
		return nil, 0, err
	}
	return nil, 0, nil
}

type stubSearchStore struct {
	mu         sync.Mutex
	docsByID   map[int64]search.Document
	updatedAt  map[int64]time.Time
	deletedAt  map[int64]time.Time
	activeLibs []int64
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
	*memRepo
	*stubSearchStore
}

func TestQueryLongTailRoutesPureUserStateDirectlyToPG(t *testing.T) {
	base := newMemRepo()
	base.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie, ItemCount: 1}, []ItemSummary{
		{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Dune", SortTitle: "dune"},
	})
	repo := &pgDirectWithSearchStore{
		memRepo:         base,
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

	// 3. Access-filtered Watched=true uses (EXISTS(uis) OR EXISTS(ucs+cic)).
	accBlocked := UserAccess{UserID: 42, AllowedLibraries: map[int64]struct{}{1: {}}, BlockedTags: []string{"nsfw"}}
	sqlMultiWatched, argsMultiWatched, ok := buildLongTailQuery(accBlocked, LongTailFilter{
		Kinds:   []ItemKind{KindSeries},
		Watched: &watchedTrue,
		Limit:   25,
	})
	if !ok {
		t.Fatal("expected access-filtered Watched=true ok=true")
	}
	checkAllArgsUsed("blocked-watched", sqlMultiWatched, argsMultiWatched)
	for _, must := range []string{
		"(EXISTS (SELECT 1 FROM user_item_state uis",
		"OR EXISTS (",
		"FROM user_container_state ucs",
		"JOIN container_item_counts cic",
		"ucs.watched_count >= cic.total_count",
	} {
		if !strings.Contains(sqlMultiWatched, must) {
			t.Errorf("access-filtered Watched=true SQL missing %q:\n%s", must, sqlMultiWatched)
		}
	}

	// 4. Access-filtered Watched=false uses exact negation (NOT EXISTS(uis) AND NOT EXISTS(ucs+cic)).
	sqlMultiUnwatched, argsMultiUnwatched, ok := buildLongTailQuery(accBlocked, LongTailFilter{
		Kinds:   []ItemKind{KindSeries},
		Watched: &watchedFalse,
		Limit:   25,
	})
	if !ok {
		t.Fatal("expected access-filtered Watched=false ok=true")
	}
	checkAllArgsUsed("blocked-unwatched", sqlMultiUnwatched, argsMultiUnwatched)
	for _, must := range []string{
		"(NOT EXISTS (SELECT 1 FROM user_item_state uis",
		"AND NOT EXISTS (",
		"FROM user_container_state ucs",
		"JOIN container_item_counts cic",
		"ucs.watched_count >= cic.total_count",
	} {
		if !strings.Contains(sqlMultiUnwatched, must) {
			t.Errorf("access-filtered Watched=false SQL missing %q:\n%s", must, sqlMultiUnwatched)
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

func TestSearchAndStaticFacetFailFastWithoutPGFallback(t *testing.T) {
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
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	svc.SetSearchEngine(eng)
	acc := allAccess(7)

	if !svc.SupportsLongTail() {
		t.Fatal("expected SupportsLongTail()=true when Tantivy searchEngine is attached")
	}

	// 1. When Tantivy is attached but not yet ready, full-text Search and static-facet QueryLongTail
	// must fail fast with ErrSearchUnavailable instead of falling through to repo fallback.
	if _, err := svc.Search(ctx, acc, "dune", nil, 10); !errors.Is(err, ErrSearchUnavailable) {
		t.Fatalf("Search while unready = %v, want ErrSearchUnavailable", err)
	}
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Genres:     []string{"Sci-Fi"},
		Limit:      10,
	}); !errors.Is(err, ErrSearchUnavailable) {
		t.Fatalf("static-facet QueryLongTail while unready = %v, want ErrSearchUnavailable", err)
	}

	// 2. When Tantivy is ready and returns an error, propagate the error instead of silently falling back.
	wantSearchErr := errors.New("tantivy search ipc broken")
	wantGridErr := errors.New("tantivy grid ipc broken")
	eng.SetReady(true)
	eng.searchErr = wantSearchErr
	eng.gridErr = wantGridErr

	if _, err := svc.Search(ctx, acc, "dune", nil, 10); !errors.Is(err, wantSearchErr) {
		t.Fatalf("Search engine error = %v, want %v", err, wantSearchErr)
	}
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1},
		Genres:     []string{"Sci-Fi"},
		Limit:      10,
	}); !errors.Is(err, wantGridErr) {
		t.Fatalf("static-facet QueryLongTail engine error = %v, want %v", err, wantGridErr)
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
	evBus := bus.NewMemoryBus("single-1")
	defer func() { _ = evBus.Close() }()

	sy := NewSearchSyncer(store, eng, evBus, SearchSyncerConfig{
		FlushInterval: 20 * time.Millisecond,
		SweepInterval: time.Hour,
		BatchSize:     100,
	})

	// 1. Cold CatchUp triggers FullRebuild and persists sync.ts.
	if err := sy.CatchUp(ctx); err != nil {
		t.Fatalf("cold CatchUp: %v", err)
	}
	if !eng.Ready() || eng.resetCalls != 1 {
		t.Fatalf("expected cold rebuild: ready=%v resets=%d", eng.Ready(), eng.resetCalls)
	}
	if _, err := os.Stat(filepath.Join(indexDir, searchTimestampFileName)); err != nil {
		t.Fatalf("expected persisted sync.ts: %v", err)
	}

	// 2. Coalesced dirty queue handles upserts, missing deletions, and library deletes.
	store.mu.Lock()
	store.docsByID[3] = search.Document{ItemID: 3, LibraryID: 1, Kind: "movie", Title: "Gamma"}
	delete(store.docsByID, 2)
	store.mu.Unlock()

	sy.EnqueueItems([]int64{3, 2})
	if err := sy.FlushDirty(ctx); err != nil {
		t.Fatalf("FlushDirty: %v", err)
	}
	eng.mu.Lock()
	upserted := slices.Clone(eng.upsertedIDs)
	deleted := slices.Clone(eng.deletedItems)
	eng.mu.Unlock()
	if !slices.Contains(upserted, int64(3)) || !slices.Contains(deleted, int64(2)) {
		t.Fatalf("dirty flush mismatch: upserted=%v deleted=%v", upserted, deleted)
	}

	// 3. Safety-net sweep catches mutations written directly to PG without a bus signal.
	store.mu.Lock()
	store.docsByID[4] = search.Document{ItemID: 4, LibraryID: 1, Kind: "movie", Title: "Delta"}
	store.updatedAt[4] = time.Now().UTC()
	store.mu.Unlock()

	if err := sy.SweepUpdated(ctx); err != nil {
		t.Fatalf("SweepUpdated: %v", err)
	}
	eng.mu.Lock()
	has4 := slices.Contains(eng.upsertedIDs, int64(4))
	eng.mu.Unlock()
	if !has4 {
		t.Fatalf("SweepUpdated did not pick up item 4: upserted=%v", eng.upsertedIDs)
	}
}
