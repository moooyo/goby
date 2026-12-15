package emby

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

// --- Catalog HTTP Handlers ---

// GET /emby/Users/{userId}/Views
func (a *Adapter) handleUserViews(w http.ResponseWriter, r *http.Request) {
	_, access, ok := a.requireCatalogAccess(w, r, r.PathValue("userId"))
	if !ok {
		return
	}
	views, err := a.catalog.ListLibraries(r.Context(), access)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	items := make([]baseItemDto, 0, len(views))
	for _, v := range views {
		items = append(items, a.toLibraryFolderDto(v))
	}
	writeJSON(w, http.StatusOK, itemsResultDto{Items: items, TotalRecordCount: len(items)})
}

// GET /emby/Users/{userId}/Items/Latest
func (a *Adapter) handleUserItemsLatest(w http.ResponseWriter, r *http.Request) {
	_, access, ok := a.requireCatalogAccess(w, r, r.PathValue("userId"))
	if !ok {
		return
	}

	q := r.URL.Query()
	_, limit := parsePageParams(q, 16)
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))
	fields := parseRequestedFields(queryParam(q, "Fields"))

	parentID, ok := parseOptionalQueryID(w, q, "ParentId")
	if !ok {
		return
	}

	var rawItems []catalog.ItemSummary
	if parentID > 0 {
		items, _, err := a.catalog.BrowseLibrary(r.Context(), access, parentID, singleItemKind(kinds), catalog.SortByAddedAt, true, 0, limit)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		rawItems = filterSummaries(items, 0, kinds)
	} else {
		fetchLimit := limit
		if len(kinds) > 0 {
			fetchLimit = limit * 4
		}
		latest, err := a.catalog.HomeLatest(r.Context(), access, fetchLimit)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		rawItems = filterSummaries(latest, 0, kinds)
	}
	if len(rawItems) > limit {
		rawItems = rawItems[:limit]
	}

	// Emby's /Users/{userId}/Items/Latest returns a bare JSON array of BaseItemDto.
	writeJSON(w, http.StatusOK, a.projectItems(r.Context(), access, rawItems, fields))
}

// GET /emby/Users/{userId}/Items/Resume
func (a *Adapter) handleUserItemsResume(w http.ResponseWriter, r *http.Request) {
	_, access, ok := a.requireCatalogAccess(w, r, r.PathValue("userId"))
	if !ok {
		return
	}

	q := r.URL.Query()
	startIndex, limit := parsePageParams(q, 20)
	parentID, ok := parseOptionalQueryID(w, q, "ParentId")
	if !ok {
		return
	}
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))
	fields := parseRequestedFields(queryParam(q, "Fields"))

	fetchLimit := startIndex + limit + 1
	if parentID > 0 || len(kinds) > 0 {
		fetchLimit = max(fetchLimit, 100)
	}
	resumeItems, err := a.catalog.HomeResume(r.Context(), access, fetchLimit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	a.writeSlicedItems(w, r, access, filterSummaries(resumeItems, parentID, kinds), startIndex, limit, fields)
}

// GET /emby/Shows/NextUp
func (a *Adapter) handleShowsNextUp(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, access, ok := a.requireCatalogAccess(w, r, queryParam(q, "UserId"))
	if !ok {
		return
	}

	startIndex, limit := parsePageParams(q, 20)
	parentID, ok := parseOptionalQueryID(w, q, "ParentId")
	if !ok {
		return
	}
	seriesID, ok := parseOptionalQueryID(w, q, "SeriesId")
	if !ok {
		return
	}
	fields := parseRequestedFields(queryParam(q, "Fields"))

	nextUpItems, err := a.catalog.HomeNextUp(r.Context(), access, max(startIndex+limit, 100))
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	filtered := make([]catalog.ItemSummary, 0, len(nextUpItems))
	for _, it := range nextUpItems {
		if (parentID > 0 && it.LibraryID != parentID) || (seriesID > 0 && it.SeriesID != seriesID) {
			continue
		}
		filtered = append(filtered, it)
	}
	a.writeSlicedItems(w, r, access, filtered, startIndex, limit, fields)
}

type itemListFilter struct {
	wantPlayed     *bool
	wantFavorite   bool
	genres         []string
	years          map[int]struct{}
	nameStartsWith string
	ids            []int64
}

func (f itemListFilter) hasPostFilters() bool {
	return f.wantPlayed != nil || f.wantFavorite || len(f.genres) > 0 || len(f.years) > 0 || f.nameStartsWith != ""
}

func parseItemListFilter(r *http.Request) (itemListFilter, error) {
	q := r.URL.Query()
	var f itemListFilter

	for _, part := range strings.Split(queryParam(q, "Filters"), ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "isunplayed":
			v := false
			f.wantPlayed = &v
		case "isplayed":
			v := true
			f.wantPlayed = &v
		case "isfavorite":
			f.wantFavorite = true
		}
	}
	if p := queryBoolPtr(q, "IsPlayed"); p != nil {
		f.wantPlayed = p
	}
	if fav := queryBoolPtr(q, "IsFavorite"); fav != nil && *fav {
		f.wantFavorite = true
	}

	f.genres = splitListLower(queryParam(q, "Genres"))

	if rawYears := strings.TrimSpace(queryParam(q, "Years")); rawYears != "" {
		f.years = make(map[int]struct{})
		for _, part := range strings.Split(rawYears, ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			yr, err := strconv.Atoi(part)
			if err != nil {
				return itemListFilter{}, errors.New("invalid Years")
			}
			f.years[yr] = struct{}{}
		}
	}

	f.nameStartsWith = strings.TrimSpace(queryParam(q, "NameStartsWith"))

	if rawIDs := strings.TrimSpace(queryParam(q, "Ids")); rawIDs != "" {
		seen := make(map[int64]struct{})
		for _, part := range strings.Split(rawIDs, ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			id, err := idcodec.ParseFlexibleID(part)
			if err != nil {
				return itemListFilter{}, errors.New("invalid Ids")
			}
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				f.ids = append(f.ids, id)
			}
		}
	}

	return f, nil
}

const embyBrowseChunkSize = 256

func (a *Adapter) applyItemListFilter(
	ctx context.Context,
	access catalog.UserAccess,
	items []catalog.ItemSummary,
	f itemListFilter,
) []catalog.ItemSummary {
	if !f.hasPostFilters() || len(items) == 0 {
		return items
	}
	prefixLower := strings.ToLower(f.nameStartsWith)
	candidates := make([]catalog.ItemSummary, 0, len(items))
	for _, it := range items {
		if f.wantPlayed != nil && it.UserState.Watched != *f.wantPlayed {
			continue
		}
		if f.wantFavorite && !it.UserState.Favorite {
			continue
		}
		if len(f.years) > 0 {
			if _, ok := f.years[int(it.ReleaseYear)]; !ok {
				continue
			}
		}
		if prefixLower != "" && !matchesNameStartsWith(it, prefixLower) {
			continue
		}
		candidates = append(candidates, it)
	}
	if len(f.genres) == 0 || len(candidates) == 0 {
		return candidates
	}
	return a.filterByGenresBatch(ctx, access, candidates, f.genres)
}

func (a *Adapter) filterByGenresBatch(
	ctx context.Context,
	access catalog.UserAccess,
	candidates []catalog.ItemSummary,
	wantGenres []string,
) []catalog.ItemSummary {
	if len(wantGenres) == 0 || len(candidates) == 0 {
		return candidates
	}
	if a.catalog == nil {
		return nil
	}
	out := make([]catalog.ItemSummary, 0, len(candidates))
	for start := 0; start < len(candidates); start += embyBrowseChunkSize {
		chunk := candidates[start:min(start+embyBrowseChunkSize, len(candidates))]
		ids := make([]int64, len(chunk))
		for i := range chunk {
			ids[i] = chunk[i].ID
		}
		details, err := a.catalog.GetDetails(ctx, access, ids)
		if err != nil {
			continue
		}
		for i := range chunk {
			if det, ok := details[chunk[i].ID]; ok && detailMatchesGenres(&det, wantGenres) {
				out = append(out, chunk[i])
			}
		}
	}
	return out
}

func matchesNameStartsWith(it catalog.ItemSummary, prefixLower string) bool {
	if prefixLower == "#" {
		name := firstNonEmpty(it.SortTitle, it.Title)
		r, _ := utf8.DecodeRuneInString(name)
		return r != utf8.RuneError && !unicode.IsLetter(r)
	}
	return strings.HasPrefix(strings.ToLower(it.Title), prefixLower) ||
		(it.SortTitle != "" && strings.HasPrefix(strings.ToLower(it.SortTitle), prefixLower))
}

func detailMatchesGenres(detail *catalog.ItemDetail, wantGenres []string) bool {
	if detail == nil {
		return false
	}
	for _, g := range detail.Genres {
		if slices.Contains(wantGenres, strings.ToLower(strings.TrimSpace(g))) {
			return true
		}
	}
	for _, ent := range detail.Entities {
		if strings.EqualFold(ent.Kind, "genre") && slices.Contains(wantGenres, strings.ToLower(strings.TrimSpace(ent.Name))) {
			return true
		}
	}
	return false
}

func buildLongTailFilter(
	parentID int64,
	kinds []catalog.ItemKind,
	f itemListFilter,
	sortBy catalog.SortField,
	desc bool,
	offset, limit int,
) catalog.LongTailFilter {
	lt := catalog.LongTailFilter{
		Kinds:          kinds,
		Genres:         f.genres,
		NameStartsWith: f.nameStartsWith,
		Watched:        f.wantPlayed,
		SortBy:         sortBy,
		Desc:           desc,
		Offset:         offset,
		Limit:          limit,
	}
	if parentID > 0 {
		lt.LibraryIDs = []int64{parentID}
	}
	if f.wantFavorite {
		v := true
		lt.Favorite = &v
	}
	if len(f.years) > 0 {
		yrs := make([]int16, 0, len(f.years))
		for yr := range f.years {
			yrs = append(yrs, int16(yr))
		}
		slices.Sort(yrs)
		lt.Years = yrs
	}
	return lt
}

func (a *Adapter) browseLibraryFiltered(
	ctx context.Context,
	access catalog.UserAccess,
	libraryID int64,
	kinds []catalog.ItemKind,
	f itemListFilter,
	sortBy catalog.SortField,
	desc bool,
	startIndex, limit int,
) ([]catalog.ItemSummary, int, error) {
	singleKind := singleItemKind(kinds)
	var (
		paged   []catalog.ItemSummary
		total   int
		pending []catalog.ItemSummary
	)
	if limit > 0 {
		paged = make([]catalog.ItemSummary, 0, min(limit, embyBrowseChunkSize))
	}
	summaryFilter := f
	summaryFilter.genres = nil
	collect := func(items []catalog.ItemSummary) {
		for _, it := range items {
			if total >= startIndex && len(paged) < limit {
				paged = append(paged, it)
			}
			total++
		}
	}
	flushPending := func() {
		if len(pending) == 0 {
			return
		}
		collect(a.filterByGenresBatch(ctx, access, pending, f.genres))
		pending = pending[:0]
	}
	for offset := 0; ; offset += embyBrowseChunkSize {
		chunk, libTotal, err := a.catalog.BrowseLibrary(ctx, access, libraryID, singleKind, sortBy, desc, offset, embyBrowseChunkSize)
		if err != nil {
			return nil, 0, err
		}
		if len(chunk) == 0 {
			break
		}
		filtered := chunk
		if len(kinds) > 1 {
			filtered = filterSummaries(filtered, 0, kinds)
		}
		filtered = a.applyItemListFilter(ctx, access, filtered, summaryFilter)
		if len(f.genres) > 0 {
			pending = append(pending, filtered...)
			if len(pending) >= embyBrowseChunkSize {
				flushPending()
			}
		} else {
			collect(filtered)
		}
		if offset+len(chunk) >= libTotal {
			break
		}
	}
	flushPending()
	return paged, total, nil
}

// GET /emby/Users/{userId}/Items (and GET /emby/Items)
func (a *Adapter) handleUserItems(w http.ResponseWriter, r *http.Request) {
	_, access, ok := a.requireCatalogAccess(w, r, pathOrQueryUserID(r))
	if !ok {
		return
	}

	q := r.URL.Query()
	startIndex, limit := parsePageParams(q, 50)
	sortBy := parseSortField(queryParam(q, "SortBy"))
	desc := strings.EqualFold(strings.TrimSpace(queryParam(q, "SortOrder")), "Descending")
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))
	searchTerm := strings.TrimSpace(queryParam(q, "SearchTerm"))
	fields := parseRequestedFields(queryParam(q, "Fields"))

	listFilter, err := parseItemListFilter(r)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, err.Error())
		return
	}
	parentID, ok := parseOptionalQueryID(w, q, "ParentId")
	if !ok {
		return
	}

	// Direct lookup path when Ids= is provided.
	if len(listFilter.ids) > 0 {
		resolved := make([]catalog.ItemSummary, 0, len(listFilter.ids))
		for _, id := range listFilter.ids {
			summary, sumErr := a.catalog.GetItemSummary(r.Context(), access, id)
			if sumErr != nil {
				if errors.Is(sumErr, catalog.ErrNotFound) {
					if detail, detErr := a.catalog.GetDetail(r.Context(), access, id); detErr == nil && detail != nil {
						summary = detail.ItemSummary
					} else {
						continue
					}
				} else {
					continue
				}
			}
			resolved = append(resolved, summary)
		}
		filtered := a.applyItemListFilter(r.Context(), access, filterSummaries(resolved, parentID, kinds), listFilter)
		if strings.TrimSpace(queryParam(q, "SortBy")) != "" {
			sortItemSummaries(filtered, sortBy, desc)
		}
		a.writeSlicedItems(w, r, access, filtered, startIndex, limit, fields)
		return
	}

	// Search path when SearchTerm is provided.
	if searchTerm != "" {
		fetchLimit := startIndex + limit + 1
		if parentID > 0 {
			fetchLimit = max(fetchLimit, 100)
		}
		if listFilter.hasPostFilters() {
			fetchLimit = max(fetchLimit, 500)
		}
		hits, err := a.catalog.Search(r.Context(), access, searchTerm, kinds, fetchLimit)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		filtered := a.applyItemListFilter(r.Context(), access, filterSummaries(hits, parentID, nil), listFilter)
		a.writeSlicedItems(w, r, access, filtered, startIndex, limit, fields)
		return
	}

	// Single-library or container drill-down when ParentId is provided.
	if parentID > 0 {
		// libraries.id and catalog_items.id are independent sequences that both start
		// at 1. When ParentId matches an accessible library, treat it as a library-root
		// grid unless the caller is explicitly drilling down non-recursively into
		// hierarchical child types (Season/Episode).
		recursive := strings.EqualFold(strings.TrimSpace(queryParam(q, "Recursive")), "true")
		isLib := a.isAccessibleLibrary(r.Context(), access, parentID)
		tryContainerDrillDown := !isLib || (!recursive && requestsOnlyContainerChildren(queryParam(q, "IncludeItemTypes"), kinds))

		if tryContainerDrillDown {
			if parentSummary, err := a.catalog.GetItemSummary(r.Context(), access, parentID); err == nil {
				var children []catalog.ItemSummary
				switch parentSummary.Kind {
				case catalog.KindSeries:
					children, err = a.catalog.SeriesDrillDown(r.Context(), access, parentSummary.ID, 0)
				case catalog.KindSeason:
					children, err = a.catalog.SeriesDrillDown(r.Context(), access, parentSummary.SeriesID, parentSummary.ID)
				case catalog.KindAlbum:
					children, err = a.catalog.AlbumDrillDown(r.Context(), access, parentSummary.ID)
				}
				if err == nil && parentSummary.Kind.IsContainer() {
					filtered := a.applyItemListFilter(r.Context(), access, filterSummaries(children, 0, kinds), listFilter)
					a.writeSlicedItems(w, r, access, filtered, startIndex, limit, fields)
					return
				}
			}
		}

		// Fast path: single library grid served directly from index when no post-filters are active.
		if len(kinds) <= 1 && !listFilter.hasPostFilters() {
			items, total, err := a.catalog.BrowseLibrary(r.Context(), access, parentID, singleItemKind(kinds), sortBy, desc, startIndex, limit)
			if err != nil {
				writeCatalogError(w, err)
				return
			}
			a.writePagedItems(w, r, access, items, total, startIndex, fields)
			return
		}

		if !access.AllowsLibrary(parentID) {
			writeCatalogError(w, catalog.ErrForbidden)
			return
		}
		if a.catalog.SupportsLongTail() {
			items, total, err := a.catalog.QueryLongTail(r.Context(), access, buildLongTailFilter(parentID, kinds, listFilter, sortBy, desc, startIndex, limit))
			if err != nil {
				writeCatalogError(w, err)
				return
			}
			a.writePagedItems(w, r, access, items, total, startIndex, fields)
			return
		}
		paged, total, err := a.browseLibraryFiltered(r.Context(), access, parentID, kinds, listFilter, sortBy, desc, startIndex, limit)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		a.writePagedItems(w, r, access, paged, total, startIndex, fields)
		return
	}

	// Cross-library browse across all authorized libraries.
	if len(kinds) <= 1 && !listFilter.hasPostFilters() && !access.AllLibraries && len(access.AllowedLibraries) == 1 {
		var onlyLibID int64
		for id := range access.AllowedLibraries {
			onlyLibID = id
		}
		items, total, err := a.catalog.BrowseLibrary(r.Context(), access, onlyLibID, singleItemKind(kinds), sortBy, desc, startIndex, limit)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		a.writePagedItems(w, r, access, items, total, startIndex, fields)
		return
	}
	if a.catalog.SupportsLongTail() {
		items, total, err := a.catalog.QueryLongTail(r.Context(), access, buildLongTailFilter(0, kinds, listFilter, sortBy, desc, startIndex, limit))
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		a.writePagedItems(w, r, access, items, total, startIndex, fields)
		return
	}
	views, err := a.catalog.ListLibraries(r.Context(), access)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	singleKind := singleItemKind(kinds)
	var merged []catalog.ItemSummary
	for _, view := range views {
		for offset := 0; ; offset += embyBrowseChunkSize {
			chunk, libTotal, err := a.catalog.BrowseLibrary(r.Context(), access, view.ID, singleKind, sortBy, desc, offset, embyBrowseChunkSize)
			if err != nil || len(chunk) == 0 {
				break
			}
			if len(kinds) > 1 {
				chunk = filterSummaries(chunk, 0, kinds)
			}
			merged = append(merged, a.applyItemListFilter(r.Context(), access, chunk, listFilter)...)
			if offset+len(chunk) >= libTotal {
				break
			}
		}
	}
	sortItemSummaries(merged, sortBy, desc)
	a.writeSlicedItems(w, r, access, merged, startIndex, limit, fields)
}

// GET /emby/Users/{userId}/Items/{itemId}
func (a *Adapter) handleUserItemDetail(w http.ResponseWriter, r *http.Request) {
	_, access, ok := a.requireCatalogAccess(w, r, r.PathValue("userId"))
	if !ok {
		return
	}
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}

	fullFields := requestedFields{all: true}
	detail, err := a.catalog.GetDetail(r.Context(), access, itemID)
	if err == nil && detail != nil {
		writeJSON(w, http.StatusOK, a.toBaseItemDtoFromDetail(r.Context(), detail, fullFields))
		return
	}
	if errors.Is(err, catalog.ErrForbidden) {
		writeCatalogError(w, err)
		return
	}

	summary, sumErr := a.catalog.GetItemSummary(r.Context(), access, itemID)
	if sumErr != nil {
		writeCatalogError(w, sumErr)
		return
	}
	writeJSON(w, http.StatusOK, a.toBaseItemDtoFromSummary(&summary, fullFields))
}
