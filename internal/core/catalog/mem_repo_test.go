package catalog

import (
	"context"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/kernel/textfold"
)

// memRepo is a thread-safe in-memory Repository used for unit and scale testing
// in package catalog.
type memRepo struct {
	mu         sync.RWMutex
	libraries  map[int64]LibraryView
	itemsByLib map[int64][]ItemSummary
	details    map[int64]*ItemDetail
	userStates map[int64]map[int64]UserItemSummary

	fallbackCalls          atomic.Int64
	longTailCalls          atomic.Int64
	homeFallbackCalls      atomic.Int64
	searchFallbackCalls    atomic.Int64
	drillDownFallbackCalls atomic.Int64
	albumDrillDownCalls    atomic.Int64
	summaryFallbackCalls   atomic.Int64
	detailCalls            atomic.Int64
}

func newMemRepo() *memRepo {
	return &memRepo{
		libraries:  make(map[int64]LibraryView),
		itemsByLib: make(map[int64][]ItemSummary),
		details:    make(map[int64]*ItemDetail),
		userStates: make(map[int64]map[int64]UserItemSummary),
	}
}

func (r *memRepo) setLibrary(lib LibraryView, items []ItemSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lib.ItemCount == 0 {
		lib.ItemCount = len(items)
	}
	r.libraries[lib.ID] = lib
	cp := make([]ItemSummary, len(items))
	for i, it := range items {
		if it.LibraryID == 0 {
			it.LibraryID = lib.ID
		}
		if len(it.Tags) > 0 {
			it.Tags = slices.Clone(it.Tags)
		}
		cp[i] = it
	}
	r.itemsByLib[lib.ID] = cp
}

func (r *memRepo) setDetail(d *ItemDetail) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.details[d.ID] = d
}

func (r *memRepo) setUserState(userID int64, states map[int64]UserItemSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make(map[int64]UserItemSummary, len(states))
	for k, v := range states {
		cp[k] = v
	}
	r.userStates[userID] = cp
}

func (r *memRepo) ListLibraries(_ context.Context) ([]LibraryView, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]LibraryView, 0, len(r.libraries))
	for _, l := range r.libraries {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *memRepo) GetItemDetail(_ context.Context, itemID int64) (*ItemDetail, error) {
	r.detailCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if d, ok := r.details[itemID]; ok {
		cp := *d
		cp.Tags = append([]string(nil), d.Tags...)
		cp.ItemSummary.Tags = append([]string(nil), d.ItemSummary.Tags...)
		return &cp, nil
	}
	for _, items := range r.itemsByLib {
		for _, it := range items {
			if it.ID == itemID {
				cp := it
				cp.Tags = slices.Clone(it.Tags)
				return &ItemDetail{
					ItemSummary: cp,
					Tags:        slices.Clone(it.Tags),
					Overview:    "PG overview " + it.Title,
				}, nil
			}
		}
	}
	return nil, ErrNotFound
}

func (r *memRepo) GetItemDetails(ctx context.Context, itemIDs []int64) (map[int64]ItemDetail, error) {
	out := make(map[int64]ItemDetail, len(itemIDs))
	for _, id := range itemIDs {
		d, err := r.GetItemDetail(ctx, id)
		if err == nil && d != nil {
			out[id] = *d
		}
	}
	return out, nil
}

func (r *memRepo) QueryGenreCards(context.Context, UserAccess, []int64) ([]GenreCardSummary, error) {
	return nil, nil
}

func (r *memRepo) SupportsLongTail() bool {
	return true
}

func (r *memRepo) CountItemsByKind(_ context.Context, access UserAccess, libraryIDs []int64) (map[ItemKind]int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[ItemKind]int)
	for _, libID := range libraryIDs {
		if !access.AllowsLibrary(libID) {
			continue
		}
		for _, it := range r.itemsByLib[libID] {
			if !access.AllowsItem(&it) {
				continue
			}
			out[it.Kind]++
		}
	}
	return out, nil
}

func (r *memRepo) QueryLongTail(_ context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	r.longTailCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	states := r.userStates[access.UserID]
	var idSet map[int64]struct{}
	if len(filter.IDs) > 0 {
		idSet = make(map[int64]struct{}, len(filter.IDs))
		for _, id := range filter.IDs {
			if id > 0 {
				idSet[id] = struct{}{}
			}
		}
		if len(idSet) == 0 {
			return nil, 0, nil
		}
	}
	var matched []ItemSummary
	for libID, items := range r.itemsByLib {
		if !access.AllowsLibrary(libID) {
			continue
		}
		for _, it := range items {
			if idSet != nil {
				if _, ok := idSet[it.ID]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&it) {
				continue
			}
			if filter.YearMin != nil && it.ReleaseYear < *filter.YearMin {
				continue
			}
			if filter.YearMax != nil && it.ReleaseYear > *filter.YearMax {
				continue
			}
			it.UserState = testHydrateItemState(items, &it, states, access)
			matched = append(matched, it)
		}
	}
	total := len(matched)
	if filter.Offset >= total || filter.Limit == 0 {
		return nil, total, nil
	}
	end := min(filter.Offset+filter.Limit, total)
	return matched[filter.Offset:end], total, nil
}

func (r *memRepo) QueryLibrary(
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
	r.mu.RLock()
	libItems := append([]ItemSummary(nil), r.itemsByLib[libraryID]...)
	states := r.userStates[access.UserID]
	r.mu.RUnlock()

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
	testSortItems(matched, sortBy, desc)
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

func (r *memRepo) QueryHome(
	_ context.Context,
	access UserAccess,
	libraryIDs []int64,
	limit int,
) (resume []ItemSummary, nextUp []ItemSummary, latest []ItemSummary, err error) {
	r.homeFallbackCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	states := r.userStates[access.UserID]

	type libItem struct {
		libItems []ItemSummary
		it       ItemSummary
	}
	var latestPool []libItem

	for _, libID := range libraryIDs {
		if !access.AllowsLibrary(libID) {
			continue
		}
		libItems := r.itemsByLib[libID]
		if len(libItems) == 0 {
			continue
		}
		byID := make(map[int64]ItemSummary, len(libItems))
		watchedSeries := make(map[int64]struct{})
		for _, it := range libItems {
			byID[it.ID] = it
			if it.Kind != KindSeason && access.AllowsItem(&it) {
				latestPool = append(latestPool, libItem{libItems: libItems, it: it})
			}
			st, ok := states[it.ID]
			if !ok {
				continue
			}
			if it.Kind.IsPlayable() && st.PositionMS > 0 && !st.Watched && access.AllowsItem(&it) {
				cp := it
				cp.UserState = st
				resume = append(resume, cp)
			}
			if it.Kind == KindEpisode && st.Watched {
				sid := it.SeriesID
				if sid == 0 {
					sid = it.ParentID
				}
				if sid > 0 {
					watchedSeries[sid] = struct{}{}
				}
			}
		}

		for seriesID := range watchedSeries {
			series, ok := byID[seriesID]
			if !ok || !access.AllowsItem(&series) {
				continue
			}
			eps := testEpisodesForSeries(libItems, seriesID)
			if len(eps) == 0 {
				continue
			}
			lastWatchedIdx := -1
			var seriesLastPlayed int64
			for i := range eps {
				if !access.AllowsItem(&eps[i]) {
					continue
				}
				st := states[eps[i].ID]
				if !st.Watched {
					continue
				}
				if lastWatchedIdx == -1 ||
					st.LastPlayedUnix > seriesLastPlayed ||
					(st.LastPlayedUnix == seriesLastPlayed && i > lastWatchedIdx) {
					lastWatchedIdx = i
					seriesLastPlayed = st.LastPlayedUnix
				}
			}
			if lastWatchedIdx < 0 {
				continue
			}
			for i := lastWatchedIdx + 1; i < len(eps); i++ {
				ep := eps[i]
				if !access.AllowsItem(&ep) {
					continue
				}
				epSt := states[ep.ID]
				if epSt.Watched {
					continue
				}
				if epSt.PositionMS > 0 {
					break
				}
				epSt.LastPlayedUnix = seriesLastPlayed
				ep.UserState = epSt
				nextUp = append(nextUp, ep)
				break
			}
		}
	}

	sortResume(resume)
	if len(resume) > limit {
		resume = resume[:limit]
	}
	sort.Slice(nextUp, func(i, j int) bool {
		if nextUp[i].UserState.LastPlayedUnix != nextUp[j].UserState.LastPlayedUnix {
			return nextUp[i].UserState.LastPlayedUnix > nextUp[j].UserState.LastPlayedUnix
		}
		if nextUp[i].SeriesID != nextUp[j].SeriesID {
			return nextUp[i].SeriesID < nextUp[j].SeriesID
		}
		return nextUp[i].ID < nextUp[j].ID
	})
	if len(nextUp) > limit {
		nextUp = nextUp[:limit]
	}
	sort.Slice(latestPool, func(i, j int) bool {
		if latestPool[i].it.AddedAtUnix != latestPool[j].it.AddedAtUnix {
			return latestPool[i].it.AddedAtUnix > latestPool[j].it.AddedAtUnix
		}
		return latestPool[i].it.ID > latestPool[j].it.ID
	})
	if len(latestPool) > limit {
		latestPool = latestPool[:limit]
	}
	latest = make([]ItemSummary, len(latestPool))
	for i, c := range latestPool {
		it := c.it
		it.UserState = testHydrateItemState(c.libItems, &it, states, access)
		latest[i] = it
	}
	return resume, nextUp, latest, nil
}

func (r *memRepo) QueryHomeResume(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	resume, _, _, err := r.QueryHome(ctx, access, libraryIDs, limit)
	return resume, err
}

func (r *memRepo) QueryHomeNextUp(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	_, nextUp, _, err := r.QueryHome(ctx, access, libraryIDs, limit)
	return nextUp, err
}

func (r *memRepo) QueryHomeLatest(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	_, _, latest, err := r.QueryHome(ctx, access, libraryIDs, limit)
	return latest, err
}

func (r *memRepo) QuerySearchFallback(
	_ context.Context,
	access UserAccess,
	libraryIDs []int64,
	query string,
	kinds []ItemKind,
	limit int,
) ([]ItemSummary, error) {
	r.searchFallbackCalls.Add(1)
	qNorm := textfold.NormalizeSearchText(query)
	if qNorm == "" {
		return nil, nil
	}
	qTokens := strings.Fields(qNorm)
	qYear := testParseQueryYear(qNorm)
	var kindSet map[ItemKind]struct{}
	if len(kinds) > 0 {
		kindSet = make(map[ItemKind]struct{}, len(kinds))
		for _, k := range kinds {
			if k != "" {
				kindSet[k] = struct{}{}
			}
		}
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	states := r.userStates[access.UserID]

	type hit struct {
		libItems  []ItemSummary
		it        ItemSummary
		score     int
		sortTitle string
	}
	var hits []hit
	for _, libID := range libraryIDs {
		if !access.AllowsLibrary(libID) {
			continue
		}
		libItems := r.itemsByLib[libID]
		for _, it := range libItems {
			if len(kindSet) > 0 {
				if _, ok := kindSet[it.Kind]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&it) {
				continue
			}
			score := testScoreSearchItem(&it, qNorm, qTokens, qYear)
			if score > 0 {
				st := it.SortTitle
				if st == "" {
					st = it.Title
				}
				hits = append(hits, hit{libItems: libItems, it: it, score: score, sortTitle: st})
			}
		}
	}
	if len(hits) == 0 && utf8.RuneCountInString(qNorm) >= 4 {
		qRunes := []rune(qNorm)
		maxDist := 1
		if len(qRunes) >= 7 {
			maxDist = 2
		}
		for _, libID := range libraryIDs {
			if !access.AllowsLibrary(libID) {
				continue
			}
			libItems := r.itemsByLib[libID]
			for _, it := range libItems {
				if len(kindSet) > 0 {
					if _, ok := kindSet[it.Kind]; !ok {
						continue
					}
				}
				if !access.AllowsItem(&it) {
					continue
				}
				score := testScoreFuzzyItem(&it, qRunes, maxDist)
				if score > 0 {
					st := it.SortTitle
					if st == "" {
						st = it.Title
					}
					hits = append(hits, hit{libItems: libItems, it: it, score: score, sortTitle: st})
				}
			}
		}
	}
	if len(hits) == 0 {
		return nil, nil
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if cmp := testCompareLower(hits[i].sortTitle, hits[j].sortTitle); cmp != 0 {
			return cmp < 0
		}
		return hits[i].it.ID < hits[j].it.ID
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]ItemSummary, len(hits))
	for i, h := range hits {
		it := h.it
		it.UserState = testHydrateItemState(h.libItems, &it, states, access)
		out[i] = it
	}
	return out, nil
}

func (r *memRepo) QuerySeriesDrillDown(
	_ context.Context,
	access UserAccess,
	seriesID, seasonID int64,
) ([]ItemSummary, error) {
	r.drillDownFallbackCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	states := r.userStates[access.UserID]

	libItems, series, found := r.findItemLocked(seriesID)
	if !found || series.Kind != KindSeries {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&series) {
		return nil, ErrForbidden
	}
	if seasonID == 0 {
		children := testSeasonsForSeries(libItems, seriesID)
		if len(children) == 0 {
			children = testEpisodesForSeries(libItems, seriesID)
		}
		out := make([]ItemSummary, 0, len(children))
		for _, c := range children {
			if !access.AllowsItem(&c) {
				continue
			}
			c.UserState = testHydrateItemState(libItems, &c, states, access)
			out = append(out, c)
		}
		return out, nil
	}
	var season ItemSummary
	seasonFound := false
	for _, it := range libItems {
		if it.ID == seasonID {
			season = it
			seasonFound = true
			break
		}
	}
	if !seasonFound || season.Kind != KindSeason || (season.SeriesID != seriesID && season.ParentID != seriesID) {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&season) {
		return nil, ErrForbidden
	}
	eps := testEpisodesForSeason(libItems, seasonID)
	out := make([]ItemSummary, 0, len(eps))
	for _, ep := range eps {
		if !access.AllowsItem(&ep) {
			continue
		}
		ep.UserState = testHydrateItemState(libItems, &ep, states, access)
		out = append(out, ep)
	}
	return out, nil
}

func (r *memRepo) QueryAlbumDrillDown(
	_ context.Context,
	access UserAccess,
	albumID int64,
) ([]ItemSummary, error) {
	r.albumDrillDownCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	states := r.userStates[access.UserID]
	libItems, album, found := r.findItemLocked(albumID)
	if !found || album.Kind != KindAlbum {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&album) {
		return nil, ErrForbidden
	}
	tracks := testTracksForAlbum(libItems, albumID)
	out := make([]ItemSummary, 0, len(tracks))
	for _, tr := range tracks {
		if !access.AllowsItem(&tr) {
			continue
		}
		tr.UserState = testHydrateItemState(libItems, &tr, states, access)
		out = append(out, tr)
	}
	return out, nil
}

func (r *memRepo) QueryItemSummary(
	_ context.Context,
	access UserAccess,
	itemID int64,
) (ItemSummary, error) {
	r.summaryFallbackCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	libItems, it, found := r.findItemLocked(itemID)
	if !found {
		return ItemSummary{}, ErrNotFound
	}
	if !access.AllowsItem(&it) {
		return ItemSummary{}, ErrForbidden
	}
	it.UserState = testHydrateItemState(libItems, &it, r.userStates[access.UserID], access)
	return it, nil
}

func (r *memRepo) LoadUserItemStates(
	_ context.Context,
	userID int64,
	itemIDs []int64,
) (map[int64]UserItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	states := r.userStates[userID]
	access := UserAccess{UserID: userID, AllLibraries: true}
	out := make(map[int64]UserItemSummary, len(itemIDs))
	for _, id := range itemIDs {
		if libItems, it, found := r.findItemLocked(id); found {
			st := testHydrateItemState(libItems, &it, states, access)
			if st != (UserItemSummary{}) {
				out[id] = st
			}
		} else if st, ok := states[id]; ok {
			out[id] = st
		}
	}
	return out, nil
}

func (r *memRepo) findItemLocked(itemID int64) ([]ItemSummary, ItemSummary, bool) {
	for _, items := range r.itemsByLib {
		for _, it := range items {
			if it.ID == itemID {
				return items, it, true
			}
		}
	}
	return nil, ItemSummary{}, false
}

func testSeasonsForSeries(libItems []ItemSummary, seriesID int64) []ItemSummary {
	var out []ItemSummary
	for _, it := range libItems {
		if it.Kind == KindSeason && (it.SeriesID == seriesID || it.ParentID == seriesID) {
			out = append(out, it)
		}
	}
	testSortOrderedChildren(out)
	return out
}

func testEpisodesForSeries(libItems []ItemSummary, seriesID int64) []ItemSummary {
	var out []ItemSummary
	for _, it := range libItems {
		if it.Kind == KindEpisode && (it.SeriesID == seriesID || it.ParentID == seriesID) {
			out = append(out, it)
		}
	}
	testSortOrderedChildren(out)
	return out
}

func testEpisodesForSeason(libItems []ItemSummary, seasonID int64) []ItemSummary {
	var out []ItemSummary
	for _, it := range libItems {
		if it.Kind == KindEpisode && it.ParentID == seasonID {
			out = append(out, it)
		}
	}
	testSortOrderedChildren(out)
	return out
}

func testTracksForAlbum(libItems []ItemSummary, albumID int64) []ItemSummary {
	var out []ItemSummary
	for _, it := range libItems {
		if it.Kind == KindTrack && (it.ParentID == albumID || it.SeriesID == albumID) {
			out = append(out, it)
		}
	}
	testSortOrderedChildren(out)
	return out
}

func testSortOrderedChildren(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].GroupNum != items[j].GroupNum {
			return items[i].GroupNum < items[j].GroupNum
		}
		if items[i].ItemNum != items[j].ItemNum {
			return items[i].ItemNum < items[j].ItemNum
		}
		return items[i].ID < items[j].ID
	})
}

func testHydrateItemState(libItems []ItemSummary, it *ItemSummary, states map[int64]UserItemSummary, access UserAccess) UserItemSummary {
	st := states[it.ID]
	if !it.Kind.IsContainer() || len(libItems) == 0 {
		return st
	}
	var leaves []ItemSummary
	switch it.Kind {
	case KindSeries:
		leaves = testEpisodesForSeries(libItems, it.ID)
	case KindSeason:
		leaves = testEpisodesForSeason(libItems, it.ID)
	case KindAlbum:
		leaves = testTracksForAlbum(libItems, it.ID)
	}
	var total, watched int32
	for i := range leaves {
		if !access.AllowsItem(&leaves[i]) {
			continue
		}
		total++
		if states[leaves[i].ID].Watched {
			watched++
		}
	}
	if total > 0 {
		st.UnplayedCount = total - watched
		st.PlayedPercent = float32(watched) * 100 / float32(total)
		st.Watched = (watched == total)
	}
	return st
}

func testSortItems(items []ItemSummary, sortBy SortField, desc bool) {
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		var cmp int
		switch sortBy {
		case SortByAddedAt:
			if a.AddedAtUnix < b.AddedAtUnix {
				cmp = -1
			} else if a.AddedAtUnix > b.AddedAtUnix {
				cmp = 1
			}
		case SortByPremiereDate:
			pa, pb := a.PremiereDate, b.PremiereDate
			if pa == "" && a.ReleaseYear > 0 {
				pa = strconv.Itoa(int(a.ReleaseYear)) + "-01-01"
			}
			if pb == "" && b.ReleaseYear > 0 {
				pb = strconv.Itoa(int(b.ReleaseYear)) + "-01-01"
			}
			if pa == "" && pb != "" {
				return false
			}
			if pa != "" && pb == "" {
				return true
			}
			if pa < pb {
				cmp = -1
			} else if pa > pb {
				cmp = 1
			}
		case SortByCommunityRating:
			if a.CommunityRating < b.CommunityRating {
				cmp = -1
			} else if a.CommunityRating > b.CommunityRating {
				cmp = 1
			}
		default:
			sa, sb := a.SortTitle, b.SortTitle
			if sa == "" {
				sa = a.Title
			}
			if sb == "" {
				sb = b.Title
			}
			cmp = testCompareLower(sa, sb)
		}
		if cmp != 0 {
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
		if desc {
			return a.ID > b.ID
		}
		return a.ID < b.ID
	})
}

func testScoreSearchItem(it *ItemSummary, qNorm string, qTokens []string, qYear int16) int {
	tNorm := textfold.NormalizeSearchText(it.Title)
	oNorm := textfold.NormalizeSearchText(it.OriginalTitle)
	score := 0
	if tNorm == qNorm || (oNorm != "" && oNorm == qNorm) {
		score = 100
	} else if strings.HasPrefix(tNorm, qNorm) || (oNorm != "" && strings.HasPrefix(oNorm, qNorm)) {
		score = 80
	} else if strings.Contains(tNorm, qNorm) || (oNorm != "" && strings.Contains(oNorm, qNorm)) {
		score = 60
	} else if len(qTokens) > 0 {
		combined := tNorm
		if oNorm != "" {
			combined += " " + oNorm
		}
		for _, tag := range it.Tags {
			if nt := textfold.NormalizeSearchText(tag); nt != "" {
				combined += " " + nt
			}
		}
		if it.ReleaseYear > 0 {
			combined += " " + strconv.Itoa(int(it.ReleaseYear))
		}
		allMatch := true
		for _, tok := range qTokens {
			if !strings.Contains(combined, tok) {
				allMatch = false
				break
			}
		}
		if allMatch {
			score = 40
		}
	}
	if score == 0 && qYear > 0 && it.ReleaseYear == qYear {
		score = 20
	}
	return score
}

func testScoreFuzzyItem(it *ItemSummary, qRunes []rune, maxDist int) int {
	tNorm := textfold.NormalizeSearchText(it.Title)
	if tNorm == "" {
		return 0
	}
	if d := textfold.LevenshteinWithin([]rune(tNorm), qRunes, maxDist); d <= maxDist {
		return 20 - d*5
	}
	tWords := strings.Fields(tNorm)
	for _, word := range tWords {
		if d := textfold.LevenshteinWithin([]rune(word), qRunes, maxDist); d <= maxDist {
			return 15 - d*5
		}
	}
	qTokens := strings.Fields(string(qRunes))
	if len(qTokens) > 1 && len(tWords) > 0 {
		totalDist := 0
		for _, qt := range qTokens {
			qtr := []rune(qt)
			tokMax := 1
			if len(qtr) < 4 {
				tokMax = 0
			}
			best := tokMax + 1
			for _, w := range tWords {
				if d := textfold.LevenshteinWithin([]rune(w), qtr, tokMax); d < best {
					best = d
				}
			}
			if best > tokMax {
				return 0
			}
			totalDist += best
		}
		if totalDist <= maxDist {
			return 15 - totalDist*4
		}
	}
	return 0
}

func testParseQueryYear(qNorm string) int16 {
	if len(qNorm) != 4 {
		return 0
	}
	for i := 0; i < 4; i++ {
		if qNorm[i] < '0' || qNorm[i] > '9' {
			return 0
		}
	}
	y, err := strconv.Atoi(qNorm)
	if err != nil || y < 1880 || y > 2100 {
		return 0
	}
	return int16(y)
}

func testCompareLower(a, b string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		ca, cb := a[i], b[i]
		if ca >= utf8.RuneSelf || cb >= utf8.RuneSelf {
			return testCompareLowerUTF8(a[i:], b[i:])
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

func testCompareLowerUTF8(a, b string) int {
	for len(a) > 0 && len(b) > 0 {
		ra, sa := utf8.DecodeRuneInString(a)
		rb, sb := utf8.DecodeRuneInString(b)
		la, lb := unicode.ToLower(ra), unicode.ToLower(rb)
		if la != lb {
			if la < lb {
				return -1
			}
			return 1
		}
		a = a[sa:]
		b = b[sb:]
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}
