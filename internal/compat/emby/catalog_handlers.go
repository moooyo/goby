package emby

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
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

	parentID, ok := parseOptionalLibraryQueryID(w, q, "ParentId")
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
			fetchLimit = max(limit, min(limit*4, 100))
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
	parentID, ok := parseOptionalLibraryQueryID(w, q, "ParentId")
	if !ok {
		return
	}
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))
	fields := parseRequestedFields(queryParam(q, "Fields"))

	fetchLimit := min(startIndex+limit+1, maxEmbyPageLimit)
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
	parentID, ok := parseOptionalLibraryQueryID(w, q, "ParentId")
	if !ok {
		return
	}
	seriesID, ok := parseOptionalQueryID(w, q, "SeriesId")
	if !ok {
		return
	}
	fields := parseRequestedFields(queryParam(q, "Fields"))

	nextUpItems, err := a.catalog.HomeNextUp(r.Context(), access, min(max(startIndex+limit, 100), maxEmbyPageLimit))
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
	return parseItemListFilterFromQuery(r.URL.Query())
}

func parseItemListFilterFromQuery(q url.Values) (itemListFilter, error) {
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
			id, err := ParseFlexibleID(part)
			if err != nil {
				return itemListFilter{}, errors.New("invalid Ids")
			}
			if _, dup := seen[id]; !dup {
				if len(f.ids) >= maxEmbyIDsFilter {
					return itemListFilter{}, errors.New("too many Ids")
				}
				seen[id] = struct{}{}
				f.ids = append(f.ids, id)
			}
		}
	}

	return f, nil
}

func summaryIDs(items []catalog.ItemSummary) []int64 {
	if len(items) == 0 {
		return nil
	}
	ids := make([]int64, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	return ids
}

func buildLongTailFilter(
	parentID int64,
	parentEntity *catalog.EntitySummary,
	ids []int64,
	kinds []catalog.ItemKind,
	f itemListFilter,
	sortBy catalog.SortField,
	desc bool,
	offset, limit int,
) catalog.LongTailFilter {
	lt := catalog.LongTailFilter{
		IDs:            ids,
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
	if parentEntity != nil {
		lt.EntityID = parentEntity.ID
		lt.EntityKind = parentEntity.Kind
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

// GET /emby/Users/{userId}/Items (and GET /emby/Items)
func (a *Adapter) handleUserItems(w http.ResponseWriter, r *http.Request) {
	a.handleUserItemsWithQuery(w, r, r.URL.Query())
}

func (a *Adapter) handleUserItemsWithQuery(w http.ResponseWriter, r *http.Request, q url.Values) {
	_, access, ok := a.requireCatalogAccess(w, r, pathOrQueryUserIDFrom(r, q))
	if !ok {
		return
	}

	startIndex, limit := parsePageParams(q, 50)
	sortBy := parseSortField(queryParam(q, "SortBy"))
	desc := strings.EqualFold(strings.TrimSpace(queryParam(q, "SortOrder")), "Descending")
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))
	searchTerm := strings.TrimSpace(queryParam(q, "SearchTerm"))
	fields := parseRequestedFields(queryParam(q, "Fields"))

	listFilter, err := parseItemListFilterFromQuery(q)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, err.Error())
		return
	}

	var (
		parentLibID, parentItemID int64
		parentEntity              *catalog.EntitySummary
	)
	if rawParent := strings.TrimSpace(queryParam(q, "ParentId")); rawParent != "" {
		if libID, isLib := DecodeLibraryID(rawParent); isLib {
			parentLibID = libID
		} else if entID, isEnt := DecodeEntityID(rawParent); isEnt {
			ent, entErr := a.catalog.GetEntity(r.Context(), access, entID)
			if entErr != nil {
				writeCatalogError(w, entErr)
				return
			}
			parentEntity = &ent
		} else if itemID, parseErr := ParseFlexibleID(rawParent); parseErr == nil {
			parentItemID = itemID
		} else {
			writeEmbyError(w, http.StatusBadRequest, "invalid ParentId")
			return
		}
	}

	// Direct lookup path when Ids= is provided (pushed down to PostgreSQL via LongTailFilter.IDs).
	if len(listFilter.ids) > 0 {
		items, total, err := a.catalog.QueryLongTail(r.Context(), access, buildLongTailFilter(parentLibID, parentEntity, listFilter.ids, kinds, listFilter, sortBy, desc, startIndex, limit))
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		a.writePagedItems(w, r, access, items, total, startIndex, fields)
		return
	}

	// Search path when SearchTerm is provided.
	if searchTerm != "" {
		if listFilter.hasPostFilters() || parentEntity != nil {
			searchAccess := access
			if parentLibID > 0 {
				if !access.AllowsLibrary(parentLibID) {
					a.writePagedItems(w, r, access, nil, 0, startIndex, fields)
					return
				}
				searchAccess.AllLibraries = false
				searchAccess.AllowedLibraries = map[int64]struct{}{parentLibID: {}}
			}
			ids, err := a.catalog.SearchIDs(r.Context(), searchAccess, searchTerm, kinds, maxEmbyPageLimit)
			if err != nil {
				writeCatalogError(w, err)
				return
			}
			if len(ids) == 0 {
				a.writePagedItems(w, r, access, nil, 0, startIndex, fields)
				return
			}
			items, total, err := a.catalog.QueryLongTail(r.Context(), access, buildLongTailFilter(parentLibID, parentEntity, ids, kinds, listFilter, sortBy, desc, startIndex, limit))
			if err != nil {
				writeCatalogError(w, err)
				return
			}
			a.writePagedItems(w, r, access, items, total, startIndex, fields)
			return
		}
		fetchLimit := min(startIndex+limit+1, maxEmbyPageLimit)
		if parentLibID > 0 {
			fetchLimit = max(fetchLimit, 100)
		}
		hits, err := a.catalog.Search(r.Context(), access, searchTerm, kinds, fetchLimit)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		scoped := filterSummaries(hits, parentLibID, nil)
		a.writeSlicedItems(w, r, access, scoped, startIndex, limit, fields)
		return
	}

	// Container drill-down when ParentId is a catalog item ID (strictly disjoint from library IDs).
	if parentItemID > 0 {
		parentSummary, err := a.catalog.GetItemStaticSummary(r.Context(), access, parentItemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		if !parentSummary.Kind.IsContainer() {
			a.writePagedItems(w, r, access, nil, 0, startIndex, fields)
			return
		}
		var children []catalog.ItemSummary
		switch parentSummary.Kind {
		case catalog.KindSeries:
			children, err = a.catalog.SeriesDrillDown(r.Context(), access, parentSummary.ID, 0)
		case catalog.KindSeason:
			children, err = a.catalog.SeriesDrillDown(r.Context(), access, parentSummary.SeriesID, parentSummary.ID)
		case catalog.KindAlbum:
			children, err = a.catalog.AlbumDrillDown(r.Context(), access, parentSummary.ID)
		}
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		scoped := filterSummaries(children, 0, kinds)
		if listFilter.hasPostFilters() {
			ids := summaryIDs(scoped)
			if len(ids) == 0 {
				a.writePagedItems(w, r, access, nil, 0, startIndex, fields)
				return
			}
			items, total, qErr := a.catalog.QueryLongTail(r.Context(), access, buildLongTailFilter(0, nil, ids, kinds, listFilter, sortBy, desc, startIndex, limit))
			if qErr != nil {
				writeCatalogError(w, qErr)
				return
			}
			a.writePagedItems(w, r, access, items, total, startIndex, fields)
			return
		}
		a.writeSlicedItems(w, r, access, scoped, startIndex, limit, fields)
		return
	}

	// Single-library grid when ParentId is a library ID.
	if parentLibID > 0 {
		// Fast path: single library grid served directly from index when no post-filters are active.
		if len(kinds) <= 1 && !listFilter.hasPostFilters() {
			items, total, err := a.catalog.BrowseLibrary(r.Context(), access, parentLibID, singleItemKind(kinds), sortBy, desc, startIndex, limit)
			if err != nil {
				writeCatalogError(w, err)
				return
			}
			a.writePagedItems(w, r, access, items, total, startIndex, fields)
			return
		}

		if !access.AllowsLibrary(parentLibID) {
			writeCatalogError(w, catalog.ErrForbidden)
			return
		}
		items, total, err := a.catalog.QueryLongTail(r.Context(), access, buildLongTailFilter(parentLibID, nil, nil, kinds, listFilter, sortBy, desc, startIndex, limit))
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		a.writePagedItems(w, r, access, items, total, startIndex, fields)
		return
	}

	// Cross-library browse across all authorized libraries.
	if parentEntity == nil && len(kinds) <= 1 && !listFilter.hasPostFilters() && !access.AllLibraries && len(access.AllowedLibraries) == 1 {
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
	items, total, err := a.catalog.QueryLongTail(r.Context(), access, buildLongTailFilter(0, parentEntity, nil, kinds, listFilter, sortBy, desc, startIndex, limit))
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	a.writePagedItems(w, r, access, items, total, startIndex, fields)
}

// GET /emby/Users/{userId}/Items/{itemId}
func (a *Adapter) handleUserItemDetail(w http.ResponseWriter, r *http.Request) {
	_, access, ok := a.requireCatalogAccess(w, r, r.PathValue("userId"))
	if !ok {
		return
	}
	rawID := strings.TrimSpace(r.PathValue("itemId"))
	if libID, isLib := DecodeLibraryID(rawID); isLib {
		views, err := a.catalog.ListLibraries(r.Context(), access)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		for _, v := range views {
			if v.ID == libID {
				writeJSON(w, http.StatusOK, a.toLibraryFolderDto(v))
				return
			}
		}
		writeCatalogError(w, catalog.ErrNotFound)
		return
	}
	if entID, isEnt := DecodeEntityID(rawID); isEnt {
		ent, err := a.catalog.GetEntity(r.Context(), access, entID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, a.toEntityDto(ent, embyEntityType(ent.Kind)))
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
