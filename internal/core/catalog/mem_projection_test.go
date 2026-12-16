package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// projectionParityRepo wraps memRepo with rich ProjectionSource/ProjectionBatchSource
// and full filter/facet support so unit tests can assert 100% parity between
// lock-free in-memory projection reads and direct Repository reads while counting
// every backing Repository call.
type projectionParityRepo struct {
	*memRepo
	mu                 sync.RWMutex
	projItemsByLib     map[int64][]ProjectionItem
	countCalls         atomic.Int64
	facetsCalls        atomic.Int64
	latestCalls        atomic.Int64
	userStateLoadCalls atomic.Int64
}

func newProjectionParityRepo() *projectionParityRepo {
	return &projectionParityRepo{
		memRepo:        newMemRepo(),
		projItemsByLib: make(map[int64][]ProjectionItem),
	}
}

func (r *projectionParityRepo) setProjectionLibrary(lib LibraryView, items []ProjectionItem) {
	r.mu.Lock()
	cp := make([]ProjectionItem, len(items))
	summaries := make([]ItemSummary, len(items))
	for i, it := range items {
		if it.Summary.LibraryID == 0 {
			it.Summary.LibraryID = lib.ID
		}
		cp[i] = it
		summaries[i] = it.Summary
	}
	r.projItemsByLib[lib.ID] = cp
	r.mu.Unlock()
	r.memRepo.setLibrary(lib, summaries)
	for _, it := range cp {
		det := &ItemDetail{
			ItemSummary: it.Summary,
			Genres:      slices.Clone(it.Genres),
			Tags:        slices.Clone(it.Summary.Tags),
		}
		for _, eg := range it.EntityGenres {
			det.Entities = append(det.Entities, EntityCredit{Kind: "genre", Name: eg})
		}
		r.memRepo.setDetail(det)
	}
}

func (r *projectionParityRepo) LoadLibraryProjectionItems(_ context.Context, libraryID int64) ([]ProjectionItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	src := r.projItemsByLib[libraryID]
	out := make([]ProjectionItem, len(src))
	copy(out, src)
	return out, nil
}

func (r *projectionParityRepo) LoadProjectionItemsByIDs(_ context.Context, itemIDs []int64) ([]ProjectionItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	want := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		want[id] = struct{}{}
	}
	var out []ProjectionItem
	for _, items := range r.projItemsByLib {
		for _, it := range items {
			if _, ok := want[it.Summary.ID]; ok {
				out = append(out, it)
			}
		}
	}
	return out, nil
}

func (r *projectionParityRepo) CountItemsByKind(ctx context.Context, access UserAccess, libraryIDs []int64) (map[ItemKind]int, error) {
	r.countCalls.Add(1)
	return r.memRepo.CountItemsByKind(ctx, access, libraryIDs)
}

func (r *projectionParityRepo) QueryLibrary(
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
	r.memRepo.mu.RLock()
	libItems := append([]ItemSummary(nil), r.memRepo.itemsByLib[libraryID]...)
	states := r.memRepo.userStates[access.UserID]
	r.memRepo.mu.RUnlock()

	matched := make([]ItemSummary, 0, len(libItems))
	for _, it := range libItems {
		if kind != "" && it.Kind != kind {
			continue
		}
		if !access.AllowsItem(&it) {
			continue
		}
		matched = append(matched, it)
	}
	slices.SortFunc(matched, func(a, b ItemSummary) int {
		ra := &projectedRecord{summary: a, sortTitleLower: strings.ToLower(a.SortTitle)}
		rb := &projectedRecord{summary: b, sortTitleLower: strings.ToLower(b.SortTitle)}
		return compareRecords(ra, rb, sortBy, desc)
	})
	total := len(matched)
	if offset >= total || limit == 0 {
		return nil, total, nil
	}
	end := min(offset+limit, total)
	page := matched[offset:end]
	for i := range page {
		page[i].UserState = testHydrateItemState(libItems, &page[i], states, access)
	}
	return page, total, nil
}

func (r *projectionParityRepo) QueryHomeLatest(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	r.latestCalls.Add(1)
	return r.memRepo.QueryHomeLatest(ctx, access, libraryIDs, limit)
}

func (r *projectionParityRepo) LoadUserStatesForSummaries(_ context.Context, userID int64, items []ItemSummary) error {
	r.userStateLoadCalls.Add(1)
	if userID <= 0 || len(items) == 0 {
		return nil
	}
	r.memRepo.mu.RLock()
	states := r.memRepo.userStates[userID]
	r.memRepo.mu.RUnlock()
	for i := range items {
		if st, ok := states[items[i].ID]; ok {
			items[i].UserState = st
		}
	}
	return nil
}

func (r *projectionParityRepo) QueryFacets(_ context.Context, access UserAccess, libraryIDs []int64, kinds []ItemKind) (CatalogFacets, error) {
	r.facetsCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	var kindSet map[ItemKind]struct{}
	if len(kinds) > 0 {
		kindSet = make(map[ItemKind]struct{}, len(kinds))
		for _, k := range kinds {
			if k != "" {
				kindSet[k] = struct{}{}
			}
		}
	}
	var (
		rawGenres []string
		rawTags   []string
		yearSet   = make(map[int]struct{})
	)
	for _, libID := range libraryIDs {
		if !access.AllowsLibrary(libID) {
			continue
		}
		for _, pi := range r.projItemsByLib[libID] {
			if kindSet != nil {
				if _, ok := kindSet[pi.Summary.Kind]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&pi.Summary) {
				continue
			}
			rawGenres = append(rawGenres, pi.Genres...)
			rawGenres = append(rawGenres, pi.EntityGenres...)
			rawTags = append(rawTags, pi.Summary.Tags...)
			if pi.Summary.ReleaseYear > 0 {
				yearSet[int(pi.Summary.ReleaseYear)] = struct{}{}
			}
		}
	}
	years := make([]int, 0, len(yearSet))
	for y := range yearSet {
		years = append(years, y)
	}
	slices.SortFunc(years, func(a, b int) int { return b - a })
	return CatalogFacets{
		Genres: dedupSortStringsCI(rawGenres),
		Tags:   dedupSortStringsCI(rawTags),
		Years:  years,
	}, nil
}

func (r *projectionParityRepo) resetCallCounters() {
	r.fallbackCalls.Store(0)
	r.longTailCalls.Store(0)
	r.homeFallbackCalls.Store(0)
	r.summaryFallbackCalls.Store(0)
	r.detailCalls.Store(0)
	r.countCalls.Store(0)
	r.facetsCalls.Store(0)
	r.latestCalls.Store(0)
	r.userStateLoadCalls.Store(0)
}

func seedProjectionTestDataset(t *testing.T) *projectionParityRepo {
	t.Helper()
	repo := newProjectionParityRepo()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	lib1Items := []ProjectionItem{
		{
			Summary: ItemSummary{
				ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Alpha", SortTitle: "Alpha",
				ReleaseYear: 2020, PremiereDate: "2020-05-01", ParentalRating: 13,
				CommunityRating: 8.5, hasCommunityRating: true,
				AddedAtUnix: base.Add(100 * time.Microsecond).UnixMilli(), addedAtExact: base.Add(100 * time.Microsecond),
				DurationMS: 7_200_000, Tags: []string{"Sci-Fi", "4K"},
			},
			Genres: []string{"Action", "Sci-Fi"}, PrimaryVideoCodec: "hevc", MaxVideoHeight: 2160, HasHDR: true,
		},
		{
			Summary: ItemSummary{
				ID: 102, LibraryID: 1, Kind: KindMovie, Title: "Alpha Redux", SortTitle: "alpha",
				ReleaseYear: 2020, PremiereDate: "2020-05-01", ParentalRating: 18,
				CommunityRating: 8.5, hasCommunityRating: true,
				AddedAtUnix: base.Add(250 * time.Microsecond).UnixMilli(), addedAtExact: base.Add(250 * time.Microsecond),
				DurationMS: 5_400_000, Tags: []string{"Adult", "DirectorCut"},
			},
			Genres: []string{"Thriller"}, EntityGenres: []string{"Neo-Noir"}, PrimaryVideoCodec: "h264", MaxVideoHeight: 1080, HasHDR: false,
		},
		{
			Summary: ItemSummary{
				ID: 103, LibraryID: 1, Kind: KindMovie, Title: "Bravo", SortTitle: "bravo",
				ReleaseYear: 2021, PremiereDate: "", ParentalRating: 7,
				CommunityRating: 7.2, hasCommunityRating: true,
				AddedAtUnix: base.Add(250 * time.Microsecond).UnixMilli(), addedAtExact: base.Add(250 * time.Microsecond),
				DurationMS: 6_100_000, Tags: []string{"Family"},
			},
			Genres: []string{"Adventure"}, PrimaryVideoCodec: "av1", MaxVideoHeight: 2160, HasHDR: true,
		},
		{
			Summary: ItemSummary{
				ID: 104, LibraryID: 1, Kind: KindMovie, Title: "Charlie", SortTitle: "charlie",
				ReleaseYear: 0, PremiereDate: "", ParentalRating: 0,
				CommunityRating: 0, hasCommunityRating: false,
				AddedAtUnix: base.Add(2 * time.Millisecond).UnixMilli(), addedAtExact: base.Add(2 * time.Millisecond),
				DurationMS: 4_800_000,
			},
			Genres: []string{"Drama"}, PrimaryVideoCodec: "h264", MaxVideoHeight: 720, HasHDR: false,
		},
		{
			Summary: ItemSummary{
				ID: 105, LibraryID: 1, Kind: KindMovie, Title: "Delta", SortTitle: "delta",
				ReleaseYear: 2019, PremiereDate: "2019-01-10", ParentalRating: 13,
				CommunityRating: 0, hasCommunityRating: false,
				AddedAtUnix: base.Add(3 * time.Millisecond).UnixMilli(), addedAtExact: base.Add(3 * time.Millisecond),
				DurationMS: 5_000_000, Tags: []string{"Classic"},
			},
			Genres: []string{"Drama", "Sci-Fi"}, PrimaryVideoCodec: "hevc", MaxVideoHeight: 1080, HasHDR: false,
		},
		{
			Summary: ItemSummary{
				ID: 106, LibraryID: 1, Kind: KindMovie, Title: "2001 Space", SortTitle: "2001 space",
				ReleaseYear: 1968, PremiereDate: "1968-04-02", ParentalRating: 7,
				CommunityRating: 9.1, hasCommunityRating: true,
				AddedAtUnix: base.Add(5 * time.Millisecond).UnixMilli(), addedAtExact: base.Add(5 * time.Millisecond),
				DurationMS: 8_940_000, Tags: []string{"Classic", "4K"},
			},
			Genres: []string{"Sci-Fi"}, PrimaryVideoCodec: "hevc", MaxVideoHeight: 2160, HasHDR: true,
		},
	}

	lib2Items := []ProjectionItem{
		{
			Summary: ItemSummary{
				ID: 201, LibraryID: 2, Kind: KindSeries, Title: "Andor", SortTitle: "andor",
				ReleaseYear: 2022, PremiereDate: "2022-09-21", ParentalRating: 13,
				CommunityRating: 8.8, hasCommunityRating: true,
				AddedAtUnix: base.Add(4 * time.Millisecond).UnixMilli(), addedAtExact: base.Add(4 * time.Millisecond),
				Tags: []string{"Sci-Fi"},
			},
			Genres: []string{"Sci-Fi", "Drama"}, PrimaryVideoCodec: "hevc", MaxVideoHeight: 2160, HasHDR: true,
		},
		{
			Summary: ItemSummary{
				ID: 202, LibraryID: 2, Kind: KindSeason, Title: "Season 1", SortTitle: "season 0001",
				ReleaseYear: 2022, PremiereDate: "2022-09-21", ParentalRating: 13,
				AddedAtUnix: base.Add(6 * time.Millisecond).UnixMilli(), addedAtExact: base.Add(6 * time.Millisecond),
				SeriesID: 201, ParentID: 201, GroupNum: 1,
			},
		},
		{
			Summary: ItemSummary{
				ID: 203, LibraryID: 2, Kind: KindEpisode, Title: "Kassa", SortTitle: "kassa",
				ReleaseYear: 2022, PremiereDate: "2022-09-21", ParentalRating: 13,
				CommunityRating: 8.2, hasCommunityRating: true,
				AddedAtUnix: base.Add(7 * time.Millisecond).UnixMilli(), addedAtExact: base.Add(7 * time.Millisecond),
				SeriesID: 201, ParentID: 202, GroupNum: 1, ItemNum: 1, DurationMS: 2_500_000,
			},
			Genres: []string{"Sci-Fi"}, PrimaryVideoCodec: "hevc", MaxVideoHeight: 2160, HasHDR: true,
		},
	}

	repo.setProjectionLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, lib1Items)
	repo.setProjectionLibrary(LibraryView{ID: 2, Name: "TV", Kind: LibraryKindTV}, lib2Items)
	repo.setUserState(7, map[int64]UserItemSummary{
		101: {Watched: true, PlayCount: 2, Favorite: true, LastPlayedUnix: 10_000},
		203: {PositionMS: 90_000, LastPlayedUnix: 20_000},
	})
	return repo
}

func extractIDs(items []ItemSummary) []int64 {
	out := make([]int64, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func TestMemProjectionBrowseLibraryParityAndZeroRepoQueries(t *testing.T) {
	ctx := context.Background()
	repo := seedProjectionTestDataset(t)

	baselineSvc := NewService(repo)
	projSvc := NewService(repo)
	if err := projSvc.WarmProjection(ctx); err != nil {
		t.Fatalf("WarmProjection: %v", err)
	}

	st := projSvc.ProjectionStats()
	if !st.Enabled || !st.Warmed || !st.Complete || st.Libraries != 2 || st.TotalItems != 9 || st.EstimatedBytes <= 0 {
		t.Fatalf("unexpected ProjectionStats: %+v", st)
	}

	max13 := int16(13)
	accesses := []struct {
		name   string
		access UserAccess
	}{
		{"anon_all", UserAccess{UserID: 0, AllLibraries: true}},
		{"user7_all", UserAccess{UserID: 7, AllLibraries: true}},
		{"rbac_rating_and_tags", UserAccess{UserID: 7, AllLibraries: true, MaxParentalRating: &max13, BlockedTags: []string{"classic"}}},
	}

	for _, ac := range accesses {
		for _, sf := range []SortField{SortBySortTitle, SortByAddedAt, SortByPremiereDate, SortByCommunityRating} {
			for _, desc := range []bool{false, true} {
				for _, offset := range []int{0, 2, 10} {
					want, wantTotal, err := baselineSvc.BrowseLibrary(ctx, ac.access, 1, "", sf, desc, offset, 3)
					if err != nil {
						t.Fatalf("baseline BrowseLibrary(%s, %s, desc=%v, off=%d): %v", ac.name, sf, desc, offset, err)
					}

					repo.resetCallCounters()
					got, gotTotal, err := projSvc.BrowseLibrary(ctx, ac.access, 1, "", sf, desc, offset, 3)
					if err != nil {
						t.Fatalf("proj BrowseLibrary(%s, %s, desc=%v, off=%d): %v", ac.name, sf, desc, offset, err)
					}
					if repo.fallbackCalls.Load() != 0 || repo.longTailCalls.Load() != 0 {
						t.Fatalf("expected ZERO repo browse queries on warm projection, got fallback=%d longTail=%d",
							repo.fallbackCalls.Load(), repo.longTailCalls.Load())
					}
					if ac.access.UserID == 0 && repo.userStateLoadCalls.Load() != 0 {
						t.Fatalf("expected ZERO user-state loads for anon user, got %d", repo.userStateLoadCalls.Load())
					}
					if gotTotal != wantTotal {
						t.Fatalf("total mismatch(%s, %s, desc=%v, off=%d): got=%d want=%d", ac.name, sf, desc, offset, gotTotal, wantTotal)
					}
					if !slices.Equal(extractIDs(got), extractIDs(want)) {
						t.Fatalf("IDs mismatch(%s, %s, desc=%v, off=%d):\n got=%v\nwant=%v",
							ac.name, sf, desc, offset, extractIDs(got), extractIDs(want))
					}
					// Verify playstate hydration parity for authenticated user.
					if ac.access.UserID == 7 {
						for _, it := range got {
							if it.ID == 101 && (!it.UserState.Watched || !it.UserState.Favorite || it.UserState.PlayCount != 2) {
								t.Fatalf("item 101 missing hydrated UserState: %+v", it.UserState)
							}
						}
					}
				}
			}
		}
	}

	// Verify PG NULLS LAST parity explicitly for PremiereDate ASC and CommunityRating ASC.
	premAsc, total, err := projSvc.BrowseLibrary(ctx, UserAccess{AllLibraries: true}, 1, "", SortByPremiereDate, false, 0, 20)
	if err != nil || total != 6 {
		t.Fatalf("PremiereDate ASC: total=%d err=%v", total, err)
	}
	// Expected: 106 (1968-04-02), 105 (2019-01-10), 101 (2020-05-01, id 101), 102 (2020-05-01, id 102),
	// then NULL premiere_date ordered by release_year ASC NULLS LAST: 103 (year 2021), 104 (year NULL).
	wantPremAsc := []int64{106, 105, 101, 102, 103, 104}
	if !slices.Equal(extractIDs(premAsc), wantPremAsc) {
		t.Fatalf("PremiereDate ASC NULLS LAST = %v, want %v", extractIDs(premAsc), wantPremAsc)
	}

	ratAsc, _, err := projSvc.BrowseLibrary(ctx, UserAccess{AllLibraries: true}, 1, "", SortByCommunityRating, false, 0, 20)
	if err != nil {
		t.Fatalf("CommunityRating ASC: %v", err)
	}
	// Expected: 103 (7.2), 101 (8.5, id 101), 102 (8.5, id 102), 106 (9.1), then NULL ratings: 104, 105.
	wantRatAsc := []int64{103, 101, 102, 106, 104, 105}
	if !slices.Equal(extractIDs(ratAsc), wantRatAsc) {
		t.Fatalf("CommunityRating ASC NULLS LAST = %v, want %v", extractIDs(ratAsc), wantRatAsc)
	}

	// Verify live write-through overlay supersedes persisted UserState on projected BrowseLibrary.
	projSvc.ApplyProgressDelta(7, 103, 45_000, 99_999)
	items, _, err := projSvc.BrowseLibrary(ctx, UserAccess{UserID: 7, AllLibraries: true}, 1, "", SortBySortTitle, false, 0, 20)
	if err != nil {
		t.Fatalf("BrowseLibrary with overlay: %v", err)
	}
	found103 := false
	for _, it := range items {
		if it.ID == 103 {
			found103 = true
			if it.UserState.PositionMS != 45_000 || it.UserState.LastPlayedUnix != 99_999 {
				t.Fatalf("item 103 missing live overlay: %+v", it.UserState)
			}
		}
	}
	if !found103 {
		t.Fatal("item 103 not returned by BrowseLibrary")
	}

	// Verify unauthorized library returns ErrForbidden.
	if _, _, err := projSvc.BrowseLibrary(ctx, UserAccess{AllowedLibraries: map[int64]struct{}{2: {}}}, 1, "", SortBySortTitle, false, 0, 10); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unauthorized BrowseLibrary err = %v, want ErrForbidden", err)
	}
}

func TestMemProjectionQueryLongTailKeysetFacetsAndFallback(t *testing.T) {
	ctx := context.Background()
	repo := seedProjectionTestDataset(t)
	svc := NewService(repo)
	if err := svc.EnableMemoryProjection(ctx); err != nil {
		t.Fatalf("EnableMemoryProjection: %v", err)
	}
	acc := UserAccess{UserID: 0, AllLibraries: true}

	// 1. Keyset cursor pagination parity against offset scan across ALL 4 sort fields (ASC + DESC),
	//    both single-library and multi-library.
	for _, libs := range [][]int64{{1}, {1, 2}} {
		for _, sf := range []SortField{SortBySortTitle, SortByAddedAt, SortByPremiereDate, SortByCommunityRating} {
			for _, desc := range []bool{false, true} {
				repo.resetCallCounters()
				full, total, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
					LibraryIDs: libs,
					SortBy:     sf,
					Desc:       desc,
					Limit:      100,
				})
				if err != nil {
					t.Fatalf("offset(%v, %s, desc=%v): %v", libs, sf, desc, err)
				}
				if repo.longTailCalls.Load() != 0 {
					t.Fatalf("expected 0 repo QueryLongTail calls, got %d", repo.longTailCalls.Load())
				}
				wantIDs := extractIDs(full)
				if total != len(wantIDs) {
					t.Fatalf("total=%d, want %d", total, len(wantIDs))
				}

				var gotIDs []int64
				var afterKey string
				var afterID int64
				for pageNum := 0; pageNum < 20; pageNum++ {
					page, pTotal, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
						LibraryIDs:   libs,
						SortBy:       sf,
						Desc:         desc,
						AfterSortKey: afterKey,
						AfterID:      afterID,
						SkipTotal:    true,
						Limit:        2,
					})
					if err != nil {
						t.Fatalf("keyset(%v, %s, desc=%v) page %d: %v", libs, sf, desc, pageNum, err)
					}
					if pTotal != -1 {
						t.Fatalf("SkipTotal returned %d, want -1", pTotal)
					}
					if len(page) == 0 {
						break
					}
					gotIDs = append(gotIDs, extractIDs(page)...)
					last := page[len(page)-1]
					afterKey = BrowseSortKey(sf, last)
					afterID = last.ID
				}
				if !slices.Equal(gotIDs, wantIDs) {
					t.Fatalf("keyset parity mismatch(libs=%v, %s, desc=%v):\n got=%v\nwant=%v",
						libs, sf, desc, gotIDs, wantIDs)
				}
			}
		}
	}

	// 2. Static facet filters: codec, height, genres, tags, years, prefix, '#'.
	repo.resetCallCounters()
	hevc4k, total, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1}, Codec: "HEVC", MinHeight: 2160, Limit: 20,
	})
	if err != nil || total != 2 || !slices.Equal(extractIDs(hevc4k), []int64{106, 101}) {
		t.Fatalf("HEVC 4K = (%v, total=%d, err=%v), want [106, 101]", extractIDs(hevc4k), total, err)
	}

	maxHD, total, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1}, MaxHeight: 1080, Limit: 20,
	})
	if err != nil || total != 3 || len(maxHD) != 3 {
		t.Fatalf("MaxHeight<=1080 = (len=%d total=%d err=%v), want 3", len(maxHD), total, err)
	}

	hashItems, total, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1}, NameStartsWith: "#", Limit: 20,
	})
	if err != nil || total != 1 || !slices.Equal(extractIDs(hashItems), []int64{106}) {
		t.Fatalf("NameStartsWith=# = (%v, total=%d, err=%v), want [106]", extractIDs(hashItems), total, err)
	}

	prefixItems, total, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1}, NameStartsWith: "al", Limit: 20,
	})
	if err != nil || total != 2 || !slices.Equal(extractIDs(prefixItems), []int64{101, 102}) {
		t.Fatalf("NameStartsWith=al = (%v, total=%d, err=%v), want [101, 102]", extractIDs(prefixItems), total, err)
	}

	scifi, total, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1, 2}, Genres: []string{"sci-fi"}, Kinds: []ItemKind{KindMovie, KindSeries}, Limit: 20,
	})
	if err != nil || total != 4 || len(scifi) != 4 {
		t.Fatalf("Genres=sci-fi movies+series = (len=%d total=%d err=%v), want 4", len(scifi), total, err)
	}

	yearMax := int16(2020)
	byYearMax, total, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1}, YearMax: &yearMax, Limit: 20,
	})
	// NULL release_year (104) MUST be excluded (matching SQL ci.release_year <= 2020).
	if err != nil || total != 4 || slices.Contains(extractIDs(byYearMax), 104) {
		t.Fatalf("YearMax=2020 = (%v, total=%d, err=%v), want 4 items excluding NULL-year 104", extractIDs(byYearMax), total, err)
	}
	if repo.longTailCalls.Load() != 0 {
		t.Fatalf("projected facet queries unexpectedly hit repo: %d calls", repo.longTailCalls.Load())
	}

	// 3. Unprojected filters (EntityID, Watched, Favorite) MUST transparently fall back to repo.
	watchedTrue := true
	if _, _, err := svc.QueryLongTail(ctx, UserAccess{UserID: 7, AllLibraries: true}, LongTailFilter{
		LibraryIDs: []int64{1}, Watched: &watchedTrue, Limit: 10,
	}); err != nil {
		t.Fatalf("Watched fallback: %v", err)
	}
	if repo.longTailCalls.Load() != 1 {
		t.Fatalf("expected Watched filter to fall back to repo (calls=1), got %d", repo.longTailCalls.Load())
	}
	if _, _, err := svc.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{1}, EntityID: 55, Limit: 10,
	}); err != nil {
		t.Fatalf("EntityID fallback: %v", err)
	}
	if repo.longTailCalls.Load() != 2 {
		t.Fatalf("expected EntityID filter to fall back to repo (calls=2), got %d", repo.longTailCalls.Load())
	}
}

func TestMemProjectionCountsSummariesFacetsAndHomeLatestParity(t *testing.T) {
	ctx := context.Background()
	repo := seedProjectionTestDataset(t)
	baseSvc := NewService(repo)
	projSvc := NewService(repo)
	if err := projSvc.WarmProjection(ctx); err != nil {
		t.Fatalf("WarmProjection: %v", err)
	}

	max13 := int16(13)
	accs := []UserAccess{
		{UserID: 0, AllLibraries: true},
		{UserID: 7, AllLibraries: true},
		{UserID: 7, AllowedLibraries: map[int64]struct{}{1: {}}, MaxParentalRating: &max13, BlockedTags: []string{"classic"}},
	}

	// 1. CountItemsByKind parity with ZERO repo CountItemsByKind calls.
	for _, acc := range accs {
		wantCounts, err := baseSvc.CountItemsByKind(ctx, acc)
		if err != nil {
			t.Fatalf("baseline CountItemsByKind: %v", err)
		}
		repo.resetCallCounters()
		gotCounts, err := projSvc.CountItemsByKind(ctx, acc)
		if err != nil {
			t.Fatalf("proj CountItemsByKind: %v", err)
		}
		if repo.countCalls.Load() != 0 {
			t.Fatalf("expected 0 repo CountItemsByKind calls, got %d", repo.countCalls.Load())
		}
		if len(gotCounts) != len(wantCounts) {
			t.Fatalf("CountItemsByKind mismatch: got=%v want=%v", gotCounts, wantCounts)
		}
		for k, v := range wantCounts {
			if gotCounts[k] != v {
				t.Fatalf("CountItemsByKind[%s] = %d, want %d", k, gotCounts[k], v)
			}
		}
	}

	// 2. GetItemStaticSummary & GetItemSummaries parity with ZERO repo detail/summary calls.
	repo.resetCallCounters()
	s101, err := projSvc.GetItemStaticSummary(ctx, UserAccess{AllLibraries: true}, 101)
	if err != nil || s101.ID != 101 || s101.Title != "Alpha" || s101.UserState.Watched {
		t.Fatalf("GetItemStaticSummary(101) = (%+v, err=%v)", s101, err)
	}
	if _, err := projSvc.GetItemStaticSummary(ctx, UserAccess{AllLibraries: true, MaxParentalRating: &max13}, 102); !errors.Is(err, ErrForbidden) {
		t.Fatalf("GetItemStaticSummary(102, max13) err = %v, want ErrForbidden", err)
	}
	if _, err := projSvc.GetItemStaticSummary(ctx, UserAccess{AllLibraries: true}, 9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetItemStaticSummary(9999) err = %v, want ErrNotFound", err)
	}
	batch, err := projSvc.GetItemSummaries(ctx, UserAccess{UserID: 7, AllLibraries: true, MaxParentalRating: &max13}, []int64{101, 102, 203, 9999, 101})
	if err != nil {
		t.Fatalf("GetItemSummaries: %v", err)
	}
	if len(batch) != 2 || !batch[101].UserState.Watched || batch[203].UserState.PositionMS != 90_000 {
		t.Fatalf("unexpected GetItemSummaries result: %+v", batch)
	}
	if repo.detailCalls.Load() != 0 || repo.summaryFallbackCalls.Load() != 0 {
		t.Fatalf("expected 0 repo detail/summary calls, got detail=%d summary=%d",
			repo.detailCalls.Load(), repo.summaryFallbackCalls.Load())
	}

	// 3. ListFacets parity with ZERO repo QueryFacets calls.
	for _, acc := range accs {
		for _, libID := range []int64{0, 1} {
			if libID == 1 && !acc.AllowsLibrary(1) {
				continue
			}
			for _, kinds := range [][]ItemKind{nil, {KindMovie}, {KindMovie, KindSeries}} {
				wantF, err := baseSvc.ListFacets(ctx, acc, libID, kinds)
				if err != nil {
					t.Fatalf("baseline ListFacets: %v", err)
				}
				repo.resetCallCounters()
				gotF, err := projSvc.ListFacets(ctx, acc, libID, kinds)
				if err != nil {
					t.Fatalf("proj ListFacets: %v", err)
				}
				if repo.facetsCalls.Load() != 0 {
					t.Fatalf("expected 0 repo QueryFacets calls, got %d", repo.facetsCalls.Load())
				}
				if !slices.Equal(gotF.Genres, wantF.Genres) ||
					!slices.Equal(gotF.Tags, wantF.Tags) ||
					!slices.Equal(gotF.Years, wantF.Years) {
					t.Fatalf("ListFacets(lib=%d, kinds=%v) mismatch:\n got=%+v\nwant=%+v", libID, kinds, gotF, wantF)
				}
			}
		}
	}

	// 4. HomeLatest parity (excludes KindSeason, merges across libraries in added_at DESC, id DESC) with ZERO QueryHomeLatest calls.
	for _, acc := range accs {
		wantLatest, err := baseSvc.HomeLatest(ctx, acc, 5)
		if err != nil {
			t.Fatalf("baseline HomeLatest: %v", err)
		}
		repo.resetCallCounters()
		gotLatest, err := projSvc.HomeLatest(ctx, acc, 5)
		if err != nil {
			t.Fatalf("proj HomeLatest: %v", err)
		}
		if repo.latestCalls.Load() != 0 {
			t.Fatalf("expected 0 repo QueryHomeLatest calls, got %d", repo.latestCalls.Load())
		}
		if !slices.Equal(extractIDs(gotLatest), extractIDs(wantLatest)) {
			t.Fatalf("HomeLatest mismatch:\n got=%v\nwant=%v", extractIDs(gotLatest), extractIDs(wantLatest))
		}
		for _, it := range gotLatest {
			if it.Kind == KindSeason {
				t.Fatalf("HomeLatest unexpectedly included KindSeason item %d", it.ID)
			}
		}
	}
}

func TestMemProjectionIncrementalRefreshAndInvalidation(t *testing.T) {
	ctx := context.Background()
	repo := seedProjectionTestDataset(t)
	svc := NewService(repo)
	if err := svc.WarmProjection(ctx); err != nil {
		t.Fatalf("WarmProjection: %v", err)
	}
	acc := UserAccess{AllLibraries: true}

	// 1. Mutate item 101, add item 107, and delete item 104 in repo, then call RefreshItems.
	repo.mu.Lock()
	items := slices.Clone(repo.projItemsByLib[1])
	var next []ProjectionItem
	for _, pi := range items {
		if pi.Summary.ID == 104 {
			continue // deleted
		}
		if pi.Summary.ID == 101 {
			pi.Summary.Title = "Alpha Updated"
			pi.Summary.SortTitle = "zzzz alpha updated"
			pi.Genres = []string{"Documentary"}
		}
		next = append(next, pi)
	}
	next = append(next, ProjectionItem{
		Summary: ItemSummary{
			ID: 107, LibraryID: 1, Kind: KindMovie, Title: "Aardvark", SortTitle: "aardvark",
			ReleaseYear: 2025, PremiereDate: "2025-02-02",
			AddedAtUnix: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixMilli(),
			Tags:        []string{"NewTag"},
		},
		Genres: []string{"Animation"}, PrimaryVideoCodec: "av1", MaxVideoHeight: 2160, HasHDR: true,
	})
	repo.mu.Unlock()
	repo.setProjectionLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, next)

	genBefore := svc.ProjectionStats().Generation
	if err := svc.RefreshItems(ctx, 1, []int64{101, 104, 107}); err != nil {
		t.Fatalf("RefreshItems: %v", err)
	}
	if svc.ProjectionStats().Generation <= genBefore {
		t.Fatal("expected RefreshItems to advance projection generation")
	}

	repo.resetCallCounters()
	// Deleted item 104 returns ErrNotFound from snapshot with 0 repo calls.
	if _, err := svc.GetItemStaticSummary(ctx, acc, 104); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted item 104 err = %v, want ErrNotFound", err)
	}
	// Updated item 101 reflects new title and moved to end of sort_title order.
	s101, err := svc.GetItemStaticSummary(ctx, acc, 101)
	if err != nil || s101.Title != "Alpha Updated" {
		t.Fatalf("updated item 101 = (%+v, err=%v)", s101, err)
	}
	// New item 107 appears first in HomeLatest and has its facet indexed.
	latest, err := svc.HomeLatest(ctx, acc, 3)
	if err != nil || len(latest) == 0 || latest[0].ID != 107 {
		t.Fatalf("HomeLatest after RefreshItems = %+v (err=%v), want 107 first", latest, err)
	}
	facets, err := svc.ListFacets(ctx, acc, 1, nil)
	if err != nil || !slices.Contains(facets.Genres, "Animation") || !slices.Contains(facets.Tags, "NewTag") {
		t.Fatalf("ListFacets after RefreshItems missing new facets: %+v (err=%v)", facets, err)
	}
	if repo.fallbackCalls.Load() != 0 || repo.latestCalls.Load() != 0 || repo.facetsCalls.Load() != 0 {
		t.Fatalf("expected 0 repo calls after synchronous RefreshItems patch")
	}

	// 2. RemoveLibrary immediately evicts library 2 from snapshot.
	svc.RemoveLibrary(2)
	if _, err := svc.GetItemStaticSummary(ctx, acc, 201); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed library item 201 err = %v, want ErrNotFound", err)
	}
	if st := svc.ProjectionStats(); st.Libraries != 1 || st.TotalItems != 6 {
		t.Fatalf("ProjectionStats after RemoveLibrary(2) = %+v, want libs=1 items=6", st)
	}

	// 3. InvalidateDetail evicts the item's library so subsequent reads safely fall back to repo.
	svc.InvalidateDetail(101)
	repo.resetCallCounters()
	if _, _, err := svc.BrowseLibrary(ctx, acc, 1, "", SortBySortTitle, false, 0, 5); err != nil {
		t.Fatalf("BrowseLibrary fallback after InvalidateDetail: %v", err)
	}
	if repo.fallbackCalls.Load() != 1 {
		t.Fatalf("expected BrowseLibrary to fall back to repo after InvalidateDetail, got %d calls", repo.fallbackCalls.Load())
	}

	// 4. RefreshLibrary re-warms library 1 atomically.
	if err := svc.RefreshLibrary(ctx, 1); err != nil {
		t.Fatalf("RefreshLibrary(1): %v", err)
	}
	repo.resetCallCounters()
	if _, total, err := svc.BrowseLibrary(ctx, acc, 1, "", SortBySortTitle, false, 0, 5); err != nil || total != 6 {
		t.Fatalf("BrowseLibrary after RefreshLibrary(1) = (total=%d err=%v)", total, err)
	}
	if repo.fallbackCalls.Load() != 0 {
		t.Fatalf("expected warm projection after RefreshLibrary(1), got %d repo calls", repo.fallbackCalls.Load())
	}
}

func TestMemProjectionRefreshItemsLibraryIDZeroDiscoversNewItems(t *testing.T) {
	ctx := context.Background()
	repo := seedProjectionTestDataset(t)
	svc := NewService(repo)
	if err := svc.WarmProjection(ctx); err != nil {
		t.Fatalf("WarmProjection: %v", err)
	}
	acc := UserAccess{AllLibraries: true}

	// Insert a brand-new item 999 into library 1 in the backing repo without passing libraryID.
	repo.mu.Lock()
	items := slices.Clone(repo.projItemsByLib[1])
	items = append(items, ProjectionItem{
		Summary: ItemSummary{
			ID:          999,
			LibraryID:   1,
			Kind:        KindMovie,
			Title:       "Zeta Arrival",
			SortTitle:   "zeta arrival",
			ReleaseYear: 2026,
			AddedAtUnix: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC).UnixMilli(),
		},
		Genres: []string{"Sci-Fi"}, PrimaryVideoCodec: "av1", MaxVideoHeight: 2160,
	})
	repo.mu.Unlock()
	repo.setProjectionLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, items)

	genBefore := svc.ProjectionStats().Generation
	if err := svc.RefreshItems(ctx, 0, []int64{999}); err != nil {
		t.Fatalf("RefreshItems(libraryID=0, [999]): %v", err)
	}
	if svc.ProjectionStats().Generation <= genBefore {
		t.Fatal("expected RefreshItems(libraryID=0) to discover new item's library and advance generation")
	}

	repo.resetCallCounters()
	gotSummary, err := svc.GetItemStaticSummary(ctx, acc, 999)
	if err != nil {
		t.Fatalf("GetItemStaticSummary(999): %v", err)
	}
	if gotSummary.ID != 999 || gotSummary.Title != "Zeta Arrival" || gotSummary.LibraryID != 1 {
		t.Fatalf("GetItemStaticSummary(999) = %+v", gotSummary)
	}

	browsed, total, err := svc.BrowseLibrary(ctx, acc, 1, "", SortBySortTitle, false, 0, 20)
	if err != nil {
		t.Fatalf("BrowseLibrary(1): %v", err)
	}
	if total != 7 || !slices.Contains(extractIDs(browsed), 999) {
		t.Fatalf("BrowseLibrary(1) after RefreshItems(0, [999]) = (total=%d ids=%v), want total=7 containing 999", total, extractIDs(browsed))
	}
	if repo.fallbackCalls.Load() != 0 || repo.summaryFallbackCalls.Load() != 0 || repo.detailCalls.Load() != 0 {
		t.Fatalf("expected 0 repo calls reading projected item 999, got fallback=%d summary=%d detail=%d",
			repo.fallbackCalls.Load(), repo.summaryFallbackCalls.Load(), repo.detailCalls.Load())
	}

	// Refreshing unknown/unwarmed IDs with libraryID == 0 must be a clean no-op without bumping generation.
	genAfter := svc.ProjectionStats().Generation
	if err := svc.RefreshItems(ctx, 0, []int64{888888}); err != nil {
		t.Fatalf("RefreshItems(libraryID=0, unknown): %v", err)
	}
	if svc.ProjectionStats().Generation != genAfter {
		t.Fatalf("expected unknown ID refresh to leave generation at %d, got %d", genAfter, svc.ProjectionStats().Generation)
	}
}

func TestMemProjectionConcurrentReadsAndMutationsRace(t *testing.T) {
	ctx := context.Background()
	repo := seedProjectionTestDataset(t)
	svc := NewService(repo)
	if err := svc.WarmProjection(ctx); err != nil {
		t.Fatalf("WarmProjection: %v", err)
	}

	acc := UserAccess{UserID: 7, AllLibraries: true}
	var wg sync.WaitGroup
	stop := make(chan struct{})

	// 6 concurrent lock-free readers across all projected operations.
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _, _ = svc.BrowseLibrary(ctx, acc, 1, "", SortBySortTitle, false, 0, 4)
					_, _, _ = svc.QueryLongTail(ctx, acc, LongTailFilter{
						LibraryIDs: []int64{1, 2}, SortBy: SortByPremiereDate, Desc: true, Limit: 4,
					})
					_, _ = svc.CountItemsByKind(ctx, acc)
					_, _ = svc.GetItemStaticSummary(ctx, acc, 101)
					_, _ = svc.GetItemSummaries(ctx, acc, []int64{101, 103, 203})
					_, _ = svc.ListFacets(ctx, acc, 0, nil)
					_, _ = svc.HomeLatest(ctx, acc, 5)
				}
			}
		}()
	}

	// 2 concurrent writers rotating snapshots via RefreshItems / RefreshLibrary / WarmProjection.
	for w := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 30 {
				switch (iter + id) % 4 {
				case 0:
					_ = svc.RefreshItems(ctx, 1, []int64{101, 105})
				case 1:
					_ = svc.RefreshLibrary(ctx, 1)
				case 2:
					svc.ApplyProgressDelta(7, 103, int64(iter*1000), int64(1000+iter))
				case 3:
					_ = svc.WarmProjection(ctx)
				}
			}
		}(w)
	}

	time.Sleep(80 * time.Millisecond)
	close(stop)
	wg.Wait()
}

func seedBenchmarkProjectionService(b *testing.B, itemCount int) (*Service, string, int64) {
	b.Helper()
	repo := newProjectionParityRepo()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	items := make([]ProjectionItem, itemCount)
	genresPool := []string{"Action", "Drama", "Sci-Fi", "Comedy", "Thriller"}
	codecsPool := []string{"hevc", "h264", "av1"}
	heightsPool := []int32{2160, 1080, 720}
	for i := range itemCount {
		id := int64(i + 1)
		title := fmt.Sprintf("Movie %06d", i)
		ts := base.Add(time.Duration(i) * time.Second)
		items[i] = ProjectionItem{
			Summary: ItemSummary{
				ID:                 id,
				LibraryID:          1,
				Kind:               KindMovie,
				Title:              title,
				SortTitle:          fmt.Sprintf("movie %06d", i),
				ReleaseYear:        int16(1980 + (i % 46)),
				PremiereDate:       fmt.Sprintf("%04d-06-15", 1980+(i%46)),
				ParentalRating:     int16((i % 4) * 6),
				CommunityRating:    float32(50+(i%50)) / 10.0,
				hasCommunityRating: true,
				AddedAtUnix:        ts.UnixMilli(),
				addedAtExact:       ts,
				DurationMS:         6_000_000,
				Tags:               []string{"hd"},
			},
			Genres:            []string{genresPool[i%len(genresPool)]},
			PrimaryVideoCodec: codecsPool[i%len(codecsPool)],
			MaxVideoHeight:    heightsPool[i%len(heightsPool)],
			HasHDR:            i%3 == 0,
		}
	}
	repo.setProjectionLibrary(LibraryView{ID: 1, Name: "BenchMovies", Kind: LibraryKindMovie}, items)
	svc := NewService(repo)
	if err := svc.WarmProjection(context.Background()); err != nil {
		b.Fatalf("WarmProjection: %v", err)
	}
	mid := items[itemCount/2].Summary
	return svc, BrowseSortKey(SortBySortTitle, mid), mid.ID
}

func BenchmarkMemProjectionBrowseLibrary(b *testing.B) {
	ctx := context.Background()
	svc, midKey, midID := seedBenchmarkProjectionService(b, 10_000)
	acc := UserAccess{UserID: 0, AllLibraries: true}

	b.Run("UnfilteredOffsetPage50", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			items, total, err := svc.BrowseLibrary(ctx, acc, 1, "", SortBySortTitle, false, 5000, 50)
			if err != nil || total != 10_000 || len(items) != 50 {
				b.Fatalf("unexpected result: len=%d total=%d err=%v", len(items), total, err)
			}
		}
	})

	b.Run("KeysetMidSeekSkipTotal", func(b *testing.B) {
		filter := LongTailFilter{
			LibraryIDs:   []int64{1},
			SortBy:       SortBySortTitle,
			AfterSortKey: midKey,
			AfterID:      midID,
			SkipTotal:    true,
			Limit:        50,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			items, total, err := svc.QueryLongTail(ctx, acc, filter)
			if err != nil || total != -1 || len(items) != 50 {
				b.Fatalf("unexpected result: len=%d total=%d err=%v", len(items), total, err)
			}
		}
	})

	b.Run("ParallelUnfilteredPage50", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				items, _, err := svc.BrowseLibrary(ctx, acc, 1, "", SortByAddedAt, true, 0, 50)
				if err != nil || len(items) != 50 {
					b.Fatalf("unexpected result: len=%d err=%v", len(items), err)
				}
			}
		})
	})
}
