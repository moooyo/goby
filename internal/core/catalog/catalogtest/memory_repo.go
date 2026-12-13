// Package catalogtest provides an in-memory catalog.Repository and pure query
// helpers strictly for unit and integration tests. Production code must never
// import this package.
package catalogtest

import (
	"context"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/kernel/textfold"
)

// LibraryData pairs a LibraryView with its ItemSummary records for test fixtures.
type LibraryData struct {
	Library catalog.LibraryView
	Items   []catalog.ItemSummary
}

var (
	_ catalog.Repository                       = (*MemoryRepository)(nil)
	_ catalog.HomeFallbackRepository           = (*MemoryRepository)(nil)
	_ catalog.SearchFallbackRepository         = (*MemoryRepository)(nil)
	_ catalog.DrillDownFallbackRepository      = (*MemoryRepository)(nil)
	_ catalog.AlbumDrillDownFallbackRepository = (*MemoryRepository)(nil)
	_ catalog.UserItemStatePointLoader         = (*MemoryRepository)(nil)
)

// MemoryRepository is a thread-safe in-memory catalog.Repository for tests.
type MemoryRepository struct {
	mu         sync.RWMutex
	libraries  map[int64]catalog.LibraryView
	itemsByLib map[int64][]catalog.ItemSummary
	details    map[int64]*catalog.ItemDetail
	userStates map[int64]map[int64]catalog.UserItemSummary
}

// NewMemoryRepository creates an empty MemoryRepository.
func NewMemoryRepository() *MemoryRepository {
	return &MemoryRepository{
		libraries:  make(map[int64]catalog.LibraryView),
		itemsByLib: make(map[int64][]catalog.ItemSummary),
		details:    make(map[int64]*catalog.ItemDetail),
		userStates: make(map[int64]map[int64]catalog.UserItemSummary),
	}
}

// SetLibrary replaces the items and metadata for lib.ID.
func (r *MemoryRepository) SetLibrary(lib catalog.LibraryView, items []catalog.ItemSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lib.ItemCount == 0 && len(items) > 0 {
		lib.ItemCount = len(items)
	}
	r.libraries[lib.ID] = lib
	cp := make([]catalog.ItemSummary, len(items))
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

// RemoveLibrary removes a library and its items.
func (r *MemoryRepository) RemoveLibrary(libraryID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.libraries, libraryID)
	delete(r.itemsByLib, libraryID)
}

// SetDetail stores an explicit ItemDetail record.
func (r *MemoryRepository) SetDetail(d *catalog.ItemDetail) {
	if d == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.details[d.ID] = d
}

// SetUserState replaces all persisted UserItemSummary rows for userID.
func (r *MemoryRepository) SetUserState(userID int64, states map[int64]catalog.UserItemSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make(map[int64]catalog.UserItemSummary, len(states))
	for k, v := range states {
		cp[k] = v
	}
	r.userStates[userID] = cp
}

// ListLibraries returns all libraries sorted by ID.
func (r *MemoryRepository) ListLibraries(_ context.Context) ([]catalog.LibraryView, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]catalog.LibraryView, 0, len(r.libraries))
	for _, l := range r.libraries {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// GetItemDetail returns an explicit ItemDetail or synthesizes one from the
// stored ItemSummary if the item exists in any library.
func (r *MemoryRepository) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if d, ok := r.details[itemID]; ok {
		cp := *d
		cp.Tags = slices.Clone(d.Tags)
		cp.ItemSummary.Tags = slices.Clone(d.ItemSummary.Tags)
		return &cp, nil
	}
	for _, items := range r.itemsByLib {
		for _, it := range items {
			if it.ID == itemID {
				cp := it
				cp.Tags = slices.Clone(it.Tags)
				return &catalog.ItemDetail{
					ItemSummary: cp,
					Tags:        slices.Clone(it.Tags),
				}, nil
			}
		}
	}
	return nil, catalog.ErrNotFound
}

// QueryLongTail implements basic year/RBAC filtering for MemoryRepository.
func (r *MemoryRepository) QueryLongTail(_ context.Context, access catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	states := r.userStates[access.UserID]
	var matched []catalog.ItemSummary
	for libID, items := range r.itemsByLib {
		if !access.AllowsLibrary(libID) {
			continue
		}
		if len(filter.LibraryIDs) > 0 && !slices.Contains(filter.LibraryIDs, libID) {
			continue
		}
		for _, it := range items {
			if !access.AllowsItem(&it) {
				continue
			}
			if len(filter.Kinds) > 0 && !slices.Contains(filter.Kinds, it.Kind) {
				continue
			}
			if filter.YearMin != nil && it.ReleaseYear < *filter.YearMin {
				continue
			}
			if filter.YearMax != nil && it.ReleaseYear > *filter.YearMax {
				continue
			}
			it.UserState = HydrateItemState(items, &it, states, access)
			matched = append(matched, it)
		}
	}
	SortItems(matched, filter.SortBy, filter.Desc)
	total := len(matched)
	if filter.Offset >= total || filter.Limit == 0 {
		return nil, total, nil
	}
	end := min(filter.Offset+filter.Limit, total)
	return matched[filter.Offset:end], total, nil
}

// QueryLibraryFallback returns a sorted, paginated library browse slice.
func (r *MemoryRepository) QueryLibraryFallback(
	_ context.Context,
	access catalog.UserAccess,
	libraryID int64,
	kind catalog.ItemKind,
	sortBy catalog.SortField,
	desc bool,
	offset, limit int,
) ([]catalog.ItemSummary, int, error) {
	if !access.AllowsLibrary(libraryID) {
		return nil, 0, catalog.ErrForbidden
	}
	r.mu.RLock()
	items, ok := r.itemsByLib[libraryID]
	states := r.userStates[access.UserID]
	r.mu.RUnlock()
	if !ok {
		return nil, 0, nil
	}
	res, total := QueryLibrary(items, states, access, kind, sortBy, desc, offset, limit)
	return res, total, nil
}

// QueryHomeFallback computes Resume, NextUp, and Latest across libraryIDs.
func (r *MemoryRepository) QueryHomeFallback(
	_ context.Context,
	access catalog.UserAccess,
	libraryIDs []int64,
	limit int,
) ([]catalog.ItemSummary, []catalog.ItemSummary, []catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	resume, nextUp, latest := QueryHome(r.itemsByLib, r.userStates[access.UserID], access, libraryIDs, limit)
	return resume, nextUp, latest, nil
}

// QuerySearchFallback executes in-memory search across libraryIDs.
func (r *MemoryRepository) QuerySearchFallback(
	_ context.Context,
	access catalog.UserAccess,
	libraryIDs []int64,
	query string,
	kinds []catalog.ItemKind,
	limit int,
) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return QuerySearch(r.itemsByLib, r.userStates[access.UserID], access, libraryIDs, query, kinds, limit), nil
}

// QuerySeriesDrillDownFallback returns seasons or episodes for seriesID/seasonID.
func (r *MemoryRepository) QuerySeriesDrillDownFallback(
	_ context.Context,
	access catalog.UserAccess,
	seriesID, seasonID int64,
) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return QuerySeriesDrillDown(r.itemsByLib, r.userStates[access.UserID], access, seriesID, seasonID)
}

// QueryAlbumDrillDownFallback returns ordered tracks for albumID.
func (r *MemoryRepository) QueryAlbumDrillDownFallback(
	_ context.Context,
	access catalog.UserAccess,
	albumID int64,
) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return QueryAlbumDrillDown(r.itemsByLib, r.userStates[access.UserID], access, albumID)
}

// QueryItemSummaryFallback returns a single hydrated ItemSummary.
func (r *MemoryRepository) QueryItemSummaryFallback(
	_ context.Context,
	access catalog.UserAccess,
	itemID int64,
) (catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return QueryItemSummary(r.itemsByLib, r.userStates[access.UserID], access, itemID)
}

// LoadUserItemStates point-loads hydrated UserItemSummary rows for itemIDs.
func (r *MemoryRepository) LoadUserItemStates(
	_ context.Context,
	userID int64,
	itemIDs []int64,
) (map[int64]catalog.UserItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return LoadUserItemStates(r.itemsByLib, r.userStates[userID], catalog.UserAccess{UserID: userID, AllLibraries: true}, itemIDs), nil
}

// --- Pure Query Helpers Reusable by Custom Test Stubs ---

// QueryLibrary filters, sorts, paginates, and hydrates a library's items.
func QueryLibrary(
	libItems []catalog.ItemSummary,
	states map[int64]catalog.UserItemSummary,
	access catalog.UserAccess,
	kind catalog.ItemKind,
	sortBy catalog.SortField,
	desc bool,
	offset, limit int,
) ([]catalog.ItemSummary, int) {
	matched := make([]catalog.ItemSummary, 0, len(libItems))
	for _, it := range libItems {
		if kind != "" && it.Kind != kind {
			continue
		}
		if !access.AllowsItem(&it) {
			continue
		}
		matched = append(matched, it)
	}
	SortItems(matched, sortBy, desc)
	total := len(matched)
	if offset < 0 {
		offset = 0
	}
	if offset >= total || limit <= 0 {
		return nil, total
	}
	end := min(offset+limit, total)
	page := make([]catalog.ItemSummary, end-offset)
	for i := range page {
		it := matched[offset+i]
		it.UserState = HydrateItemState(libItems, &it, states, access)
		page[i] = it
	}
	return page, total
}

// QueryHome computes Resume, NextUp, and Latest shelves across libraryIDs.
func QueryHome(
	itemsByLib map[int64][]catalog.ItemSummary,
	states map[int64]catalog.UserItemSummary,
	access catalog.UserAccess,
	libraryIDs []int64,
	limit int,
) (resume, nextUp, latest []catalog.ItemSummary) {
	if limit <= 0 {
		limit = 20
	}
	type libItem struct {
		libItems []catalog.ItemSummary
		it       catalog.ItemSummary
	}
	var latestPool []libItem

	for _, libID := range libraryIDs {
		if !access.AllowsLibrary(libID) {
			continue
		}
		libItems := itemsByLib[libID]
		if len(libItems) == 0 {
			continue
		}
		byID := make(map[int64]catalog.ItemSummary, len(libItems))
		watchedSeries := make(map[int64]struct{})
		for _, it := range libItems {
			byID[it.ID] = it
			if it.Kind != catalog.KindSeason && access.AllowsItem(&it) {
				latestPool = append(latestPool, libItem{libItems: libItems, it: it})
			}
			if len(states) == 0 {
				continue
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
			if it.Kind == catalog.KindEpisode && st.Watched {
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
			eps := episodesForSeries(libItems, seriesID)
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

	sort.Slice(resume, func(i, j int) bool {
		if resume[i].UserState.LastPlayedUnix != resume[j].UserState.LastPlayedUnix {
			return resume[i].UserState.LastPlayedUnix > resume[j].UserState.LastPlayedUnix
		}
		return resume[i].ID > resume[j].ID
	})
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
	latest = make([]catalog.ItemSummary, len(latestPool))
	for i, c := range latestPool {
		it := c.it
		it.UserState = HydrateItemState(c.libItems, &it, states, access)
		latest[i] = it
	}
	return resume, nextUp, latest
}

// QuerySearch scores, ranks, and hydrates matching items across libraryIDs.
func QuerySearch(
	itemsByLib map[int64][]catalog.ItemSummary,
	states map[int64]catalog.UserItemSummary,
	access catalog.UserAccess,
	libraryIDs []int64,
	query string,
	kinds []catalog.ItemKind,
	limit int,
) []catalog.ItemSummary {
	if limit <= 0 {
		limit = 25
	}
	qNorm := textfold.NormalizeSearchText(query)
	if qNorm == "" {
		return nil
	}
	qTokens := strings.Fields(qNorm)
	qYear := parseQueryYear(qNorm)
	var kindSet map[catalog.ItemKind]struct{}
	if len(kinds) > 0 {
		kindSet = make(map[catalog.ItemKind]struct{}, len(kinds))
		for _, k := range kinds {
			kindSet[k] = struct{}{}
		}
	}

	type searchHit struct {
		libItems  []catalog.ItemSummary
		it        catalog.ItemSummary
		score     int
		sortTitle string
	}
	var hits []searchHit
	for _, libID := range libraryIDs {
		if !access.AllowsLibrary(libID) {
			continue
		}
		libItems := itemsByLib[libID]
		for _, it := range libItems {
			if len(kindSet) > 0 {
				if _, ok := kindSet[it.Kind]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&it) {
				continue
			}
			score := scoreSearchItem(&it, qNorm, qTokens, qYear)
			if score > 0 {
				st := it.SortTitle
				if st == "" {
					st = it.Title
				}
				hits = append(hits, searchHit{libItems: libItems, it: it, score: score, sortTitle: st})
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
			libItems := itemsByLib[libID]
			for _, it := range libItems {
				if len(kindSet) > 0 {
					if _, ok := kindSet[it.Kind]; !ok {
						continue
					}
				}
				if !access.AllowsItem(&it) {
					continue
				}
				score := scoreFuzzyItem(&it, qRunes, maxDist)
				if score > 0 {
					st := it.SortTitle
					if st == "" {
						st = it.Title
					}
					hits = append(hits, searchHit{libItems: libItems, it: it, score: score, sortTitle: st})
				}
			}
		}
	}

	if len(hits) == 0 {
		return nil
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if cmp := compareLower(hits[i].sortTitle, hits[j].sortTitle); cmp != 0 {
			return cmp < 0
		}
		return hits[i].it.ID < hits[j].it.ID
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}

	out := make([]catalog.ItemSummary, len(hits))
	for i, h := range hits {
		it := h.it
		it.UserState = HydrateItemState(h.libItems, &it, states, access)
		out[i] = it
	}
	return out
}

// QuerySeriesDrillDown returns ordered seasons or episodes for a series.
func QuerySeriesDrillDown(
	itemsByLib map[int64][]catalog.ItemSummary,
	states map[int64]catalog.UserItemSummary,
	access catalog.UserAccess,
	seriesID, seasonID int64,
) ([]catalog.ItemSummary, error) {
	libItems, series, found := findItem(itemsByLib, seriesID)
	if !found || series.Kind != catalog.KindSeries {
		return nil, catalog.ErrNotFound
	}
	if !access.AllowsItem(&series) {
		return nil, catalog.ErrForbidden
	}

	if seasonID == 0 {
		children := seasonsForSeries(libItems, seriesID)
		if len(children) == 0 {
			children = episodesForSeries(libItems, seriesID)
		}
		out := make([]catalog.ItemSummary, 0, len(children))
		for _, c := range children {
			if !access.AllowsItem(&c) {
				continue
			}
			c.UserState = HydrateItemState(libItems, &c, states, access)
			out = append(out, c)
		}
		return out, nil
	}

	var season catalog.ItemSummary
	seasonFound := false
	for _, it := range libItems {
		if it.ID == seasonID {
			season = it
			seasonFound = true
			break
		}
	}
	if !seasonFound || season.Kind != catalog.KindSeason || (season.SeriesID != seriesID && season.ParentID != seriesID) {
		return nil, catalog.ErrNotFound
	}
	if !access.AllowsItem(&season) {
		return nil, catalog.ErrForbidden
	}

	eps := episodesForSeason(libItems, seasonID)
	out := make([]catalog.ItemSummary, 0, len(eps))
	for _, ep := range eps {
		if !access.AllowsItem(&ep) {
			continue
		}
		ep.UserState = HydrateItemState(libItems, &ep, states, access)
		out = append(out, ep)
	}
	return out, nil
}

// QueryAlbumDrillDown returns ordered playable tracks for albumID.
func QueryAlbumDrillDown(
	itemsByLib map[int64][]catalog.ItemSummary,
	states map[int64]catalog.UserItemSummary,
	access catalog.UserAccess,
	albumID int64,
) ([]catalog.ItemSummary, error) {
	libItems, album, found := findItem(itemsByLib, albumID)
	if !found || album.Kind != catalog.KindAlbum {
		return nil, catalog.ErrNotFound
	}
	if !access.AllowsItem(&album) {
		return nil, catalog.ErrForbidden
	}
	tracks := tracksForAlbum(libItems, albumID)
	out := make([]catalog.ItemSummary, 0, len(tracks))
	for _, tr := range tracks {
		if !access.AllowsItem(&tr) {
			continue
		}
		tr.UserState = HydrateItemState(libItems, &tr, states, access)
		out = append(out, tr)
	}
	return out, nil
}

// QueryItemSummary returns a single hydrated ItemSummary.
func QueryItemSummary(
	itemsByLib map[int64][]catalog.ItemSummary,
	states map[int64]catalog.UserItemSummary,
	access catalog.UserAccess,
	itemID int64,
) (catalog.ItemSummary, error) {
	libItems, it, found := findItem(itemsByLib, itemID)
	if !found {
		return catalog.ItemSummary{}, catalog.ErrNotFound
	}
	if !access.AllowsItem(&it) {
		return catalog.ItemSummary{}, catalog.ErrForbidden
	}
	it.UserState = HydrateItemState(libItems, &it, states, access)
	return it, nil
}

// LoadUserItemStates returns hydrated UserItemSummary rows for itemIDs.
func LoadUserItemStates(
	itemsByLib map[int64][]catalog.ItemSummary,
	states map[int64]catalog.UserItemSummary,
	access catalog.UserAccess,
	itemIDs []int64,
) map[int64]catalog.UserItemSummary {
	out := make(map[int64]catalog.UserItemSummary, len(itemIDs))
	for _, id := range itemIDs {
		if libItems, it, found := findItem(itemsByLib, id); found {
			st := HydrateItemState(libItems, &it, states, access)
			if st != (catalog.UserItemSummary{}) {
				out[id] = st
			}
		} else if st, ok := states[id]; ok {
			out[id] = st
		}
	}
	return out
}

// HydrateItemState computes per-item UserState including container rollups.
func HydrateItemState(
	libItems []catalog.ItemSummary,
	it *catalog.ItemSummary,
	states map[int64]catalog.UserItemSummary,
	access catalog.UserAccess,
) catalog.UserItemSummary {
	st := states[it.ID]
	if !it.Kind.IsContainer() || len(libItems) == 0 {
		return st
	}
	var leaves []catalog.ItemSummary
	switch it.Kind {
	case catalog.KindSeries:
		leaves = episodesForSeries(libItems, it.ID)
	case catalog.KindSeason:
		leaves = episodesForSeason(libItems, it.ID)
	case catalog.KindAlbum:
		leaves = tracksForAlbum(libItems, it.ID)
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

// SortItems sorts items in-place according to sortBy and desc.
func SortItems(items []catalog.ItemSummary, sortBy catalog.SortField, desc bool) {
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		var cmp int
		switch sortBy {
		case catalog.SortByAddedAt:
			if a.AddedAtUnix < b.AddedAtUnix {
				cmp = -1
			} else if a.AddedAtUnix > b.AddedAtUnix {
				cmp = 1
			}
		case catalog.SortByPremiereDate:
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
		case catalog.SortByCommunityRating:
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
			cmp = compareLower(sa, sb)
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

func findItem(itemsByLib map[int64][]catalog.ItemSummary, itemID int64) ([]catalog.ItemSummary, catalog.ItemSummary, bool) {
	for _, items := range itemsByLib {
		for _, it := range items {
			if it.ID == itemID {
				return items, it, true
			}
		}
	}
	return nil, catalog.ItemSummary{}, false
}

func seasonsForSeries(libItems []catalog.ItemSummary, seriesID int64) []catalog.ItemSummary {
	var out []catalog.ItemSummary
	for _, it := range libItems {
		if it.Kind == catalog.KindSeason && (it.SeriesID == seriesID || it.ParentID == seriesID) {
			out = append(out, it)
		}
	}
	sortOrderedChildren(out)
	return out
}

func episodesForSeries(libItems []catalog.ItemSummary, seriesID int64) []catalog.ItemSummary {
	var out []catalog.ItemSummary
	for _, it := range libItems {
		if it.Kind == catalog.KindEpisode && (it.SeriesID == seriesID || it.ParentID == seriesID) {
			out = append(out, it)
		}
	}
	sortOrderedChildren(out)
	return out
}

func episodesForSeason(libItems []catalog.ItemSummary, seasonID int64) []catalog.ItemSummary {
	var out []catalog.ItemSummary
	for _, it := range libItems {
		if it.Kind == catalog.KindEpisode && it.ParentID == seasonID {
			out = append(out, it)
		}
	}
	sortOrderedChildren(out)
	return out
}

func tracksForAlbum(libItems []catalog.ItemSummary, albumID int64) []catalog.ItemSummary {
	var out []catalog.ItemSummary
	for _, it := range libItems {
		if it.Kind == catalog.KindTrack && (it.ParentID == albumID || it.SeriesID == albumID) {
			out = append(out, it)
		}
	}
	sortOrderedChildren(out)
	return out
}

func sortOrderedChildren(items []catalog.ItemSummary) {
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

func scoreSearchItem(it *catalog.ItemSummary, qNorm string, qTokens []string, qYear int16) int {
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

func scoreFuzzyItem(it *catalog.ItemSummary, qRunes []rune, maxDist int) int {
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

func parseQueryYear(qNorm string) int16 {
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

func compareLower(a, b string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		ca, cb := a[i], b[i]
		if ca >= utf8.RuneSelf || cb >= utf8.RuneSelf {
			return compareLowerUTF8(a[i:], b[i:])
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

func compareLowerUTF8(a, b string) int {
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
