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
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	_, access, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	views, err := a.catalog.ListLibraries(r.Context(), access)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	items := make([]baseItemDto, 0, len(views))
	for _, v := range views {
		items = append(items, baseItemDto{
			Name:           v.Name,
			ServerID:       a.serverID,
			ID:             idcodec.EncodeHex32(v.ID),
			Type:           "CollectionFolder",
			CollectionType: mapLibraryKindToCollectionType(v.Kind),
			IsFolder:       true,
			ChildCount:     v.ItemCount,
		})
	}
	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            items,
		TotalRecordCount: len(items),
	})
}

// GET /emby/Users/{userId}/Items/Latest
func (a *Adapter) handleUserItemsLatest(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	_, access, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	q := r.URL.Query()
	limit := queryInt(q, "Limit", 16)
	if limit <= 0 {
		limit = 16
	}
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))
	fields := parseRequestedFields(queryParam(q, "Fields"))

	var rawItems []catalog.ItemSummary
	if rawParent := strings.TrimSpace(queryParam(q, "ParentId")); rawParent != "" {
		parentID, err := idcodec.ParseFlexibleID(rawParent)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid ParentId")
			return
		}
		var singleKind catalog.ItemKind
		if len(kinds) == 1 {
			singleKind = kinds[0]
		}
		items, _, err := a.catalog.BrowseLibrary(r.Context(), access, parentID, singleKind, catalog.SortByAddedAt, true, 0, limit)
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
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	_, access, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	q := r.URL.Query()
	startIndex := max(queryInt(q, "StartIndex", 0), 0)
	limit := queryInt(q, "Limit", 20)
	if limit <= 0 {
		limit = 20
	}
	var parentID int64
	if rawParent := strings.TrimSpace(queryParam(q, "ParentId")); rawParent != "" {
		id, err := idcodec.ParseFlexibleID(rawParent)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid ParentId")
			return
		}
		parentID = id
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

	filtered := filterSummaries(resumeItems, parentID, kinds)
	total := len(filtered)
	paged := slicePage(filtered, startIndex, limit)

	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            a.projectItems(r.Context(), access, paged, fields),
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

// GET /emby/Shows/NextUp
func (a *Adapter) handleShowsNextUp(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	q := r.URL.Query()
	_, access, status, msg := a.resolveUserAccess(r.Context(), principal, queryParam(q, "UserId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	startIndex := max(queryInt(q, "StartIndex", 0), 0)
	limit := queryInt(q, "Limit", 20)
	if limit <= 0 {
		limit = 20
	}
	var parentID, seriesID int64
	if rawParent := strings.TrimSpace(queryParam(q, "ParentId")); rawParent != "" {
		id, err := idcodec.ParseFlexibleID(rawParent)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid ParentId")
			return
		}
		parentID = id
	}
	if rawSeries := strings.TrimSpace(queryParam(q, "SeriesId")); rawSeries != "" {
		id, err := idcodec.ParseFlexibleID(rawSeries)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid SeriesId")
			return
		}
		seriesID = id
	}
	fields := parseRequestedFields(queryParam(q, "Fields"))

	nextUpItems, err := a.catalog.HomeNextUp(r.Context(), access, max(startIndex+limit, 100))
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	filtered := make([]catalog.ItemSummary, 0, len(nextUpItems))
	for _, it := range nextUpItems {
		if parentID > 0 && it.LibraryID != parentID {
			continue
		}
		if seriesID > 0 && it.SeriesID != seriesID {
			continue
		}
		filtered = append(filtered, it)
	}
	total := len(filtered)
	paged := slicePage(filtered, startIndex, limit)

	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            a.projectItems(r.Context(), access, paged, fields),
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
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

	if rawFilters := strings.TrimSpace(queryParam(q, "Filters")); rawFilters != "" {
		for _, part := range strings.Split(rawFilters, ",") {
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
	}
	if p := queryBoolPtr(q, "IsPlayed"); p != nil {
		f.wantPlayed = p
	}
	if fav := queryBoolPtr(q, "IsFavorite"); fav != nil && *fav {
		f.wantFavorite = true
	}

	if rawGenres := strings.TrimSpace(queryParam(q, "Genres")); rawGenres != "" {
		for _, part := range strings.FieldsFunc(rawGenres, func(r rune) bool { return r == ',' || r == '|' }) {
			if g := strings.ToLower(strings.TrimSpace(part)); g != "" {
				f.genres = append(f.genres, g)
			}
		}
	}

	if rawYears := strings.TrimSpace(queryParam(q, "Years")); rawYears != "" {
		f.years = make(map[int]struct{})
		for _, part := range strings.Split(rawYears, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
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
			part = strings.TrimSpace(part)
			if part == "" {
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
		end := min(start+embyBrowseChunkSize, len(candidates))
		chunk := candidates[start:end]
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
		name := strings.TrimSpace(it.SortTitle)
		if name == "" {
			name = strings.TrimSpace(it.Title)
		}
		r, _ := utf8.DecodeRuneInString(name)
		if r == utf8.RuneError {
			return false
		}
		return !unicode.IsLetter(r)
	}
	if strings.HasPrefix(strings.ToLower(it.Title), prefixLower) {
		return true
	}
	if it.SortTitle != "" && strings.HasPrefix(strings.ToLower(it.SortTitle), prefixLower) {
		return true
	}
	return false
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
	var singleKind catalog.ItemKind
	if len(kinds) == 1 {
		singleKind = kinds[0]
	}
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
	flushPending := func() {
		if len(pending) == 0 {
			return
		}
		matched := a.filterByGenresBatch(ctx, access, pending, f.genres)
		for _, it := range matched {
			if total >= startIndex && len(paged) < limit {
				paged = append(paged, it)
			}
			total++
		}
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
			for _, it := range filtered {
				if total >= startIndex && len(paged) < limit {
					paged = append(paged, it)
				}
				total++
			}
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
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	rawUserID := r.PathValue("userId")
	if rawUserID == "" {
		rawUserID = queryParam(r.URL.Query(), "UserId")
	}
	_, access, status, msg := a.resolveUserAccess(r.Context(), principal, rawUserID)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	q := r.URL.Query()
	startIndex := max(queryInt(q, "StartIndex", 0), 0)
	limit := queryInt(q, "Limit", 50)
	if limit <= 0 {
		limit = 50
	}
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

	var parentID int64
	if rawParent := strings.TrimSpace(queryParam(q, "ParentId")); rawParent != "" {
		id, err := idcodec.ParseFlexibleID(rawParent)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid ParentId")
			return
		}
		parentID = id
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
		filtered := filterSummaries(resolved, parentID, kinds)
		filtered = a.applyItemListFilter(r.Context(), access, filtered, listFilter)
		if strings.TrimSpace(queryParam(q, "SortBy")) != "" {
			sortItemSummaries(filtered, sortBy, desc)
		}
		total := len(filtered)
		paged := slicePage(filtered, startIndex, limit)
		writeJSON(w, http.StatusOK, itemsResultDto{
			Items:            a.projectItems(r.Context(), access, paged, fields),
			TotalRecordCount: total,
			StartIndex:       startIndex,
		})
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
		filtered := filterSummaries(hits, parentID, nil)
		filtered = a.applyItemListFilter(r.Context(), access, filtered, listFilter)
		total := len(filtered)
		paged := slicePage(filtered, startIndex, limit)
		writeJSON(w, http.StatusOK, itemsResultDto{
			Items:            a.projectItems(r.Context(), access, paged, fields),
			TotalRecordCount: total,
			StartIndex:       startIndex,
		})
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

		// Check if ParentId refers to an existing container item (Series, Season, or MusicAlbum).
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
				if err == nil && (parentSummary.Kind == catalog.KindSeries || parentSummary.Kind == catalog.KindSeason || parentSummary.Kind == catalog.KindAlbum) {
					filtered := filterSummaries(children, 0, kinds)
					filtered = a.applyItemListFilter(r.Context(), access, filtered, listFilter)
					total := len(filtered)
					paged := slicePage(filtered, startIndex, limit)
					writeJSON(w, http.StatusOK, itemsResultDto{
						Items:            a.projectItems(r.Context(), access, paged, fields),
						TotalRecordCount: total,
						StartIndex:       startIndex,
					})
					return
				}
			}
		}

		// Fast path: single library grid served directly from sharded CQRS index when no post-filters are active.
		if len(kinds) <= 1 && !listFilter.hasPostFilters() {
			var kind catalog.ItemKind
			if len(kinds) == 1 {
				kind = kinds[0]
			}
			items, total, err := a.catalog.BrowseLibrary(r.Context(), access, parentID, kind, sortBy, desc, startIndex, limit)
			if err != nil {
				writeCatalogError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, itemsResultDto{
				Items:            a.projectItems(r.Context(), access, items, fields),
				TotalRecordCount: total,
				StartIndex:       startIndex,
			})
			return
		}

		// Filtered single-library browse (multiple IncludeItemTypes or post-filters active).
		if !access.AllowsLibrary(parentID) {
			writeCatalogError(w, catalog.ErrForbidden)
			return
		}
		if a.catalog.SupportsLongTail() {
			ltFilter := buildLongTailFilter(parentID, kinds, listFilter, sortBy, desc, startIndex, limit)
			items, total, err := a.catalog.QueryLongTail(r.Context(), access, ltFilter)
			if err != nil {
				writeCatalogError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, itemsResultDto{
				Items:            a.projectItems(r.Context(), access, items, fields),
				TotalRecordCount: total,
				StartIndex:       startIndex,
			})
			return
		}
		paged, total, err := a.browseLibraryFiltered(r.Context(), access, parentID, kinds, listFilter, sortBy, desc, startIndex, limit)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, itemsResultDto{
			Items:            a.projectItems(r.Context(), access, paged, fields),
			TotalRecordCount: total,
			StartIndex:       startIndex,
		})
		return
	}

	// Cross-library browse across all authorized libraries.
	// When the user has exactly one authorized library and no post-filters, route
	// directly to BrowseLibrary's single-library O(1)-count indexed path.
	if len(kinds) <= 1 && !listFilter.hasPostFilters() && !access.AllLibraries && len(access.AllowedLibraries) == 1 {
		var onlyLibID int64
		for id := range access.AllowedLibraries {
			onlyLibID = id
		}
		var singleKind catalog.ItemKind
		if len(kinds) == 1 {
			singleKind = kinds[0]
		}
		items, total, err := a.catalog.BrowseLibrary(r.Context(), access, onlyLibID, singleKind, sortBy, desc, startIndex, limit)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, itemsResultDto{
			Items:            a.projectItems(r.Context(), access, items, fields),
			TotalRecordCount: total,
			StartIndex:       startIndex,
		})
		return
	}
	if a.catalog.SupportsLongTail() {
		ltFilter := buildLongTailFilter(0, kinds, listFilter, sortBy, desc, startIndex, limit)
		items, total, err := a.catalog.QueryLongTail(r.Context(), access, ltFilter)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, itemsResultDto{
			Items:            a.projectItems(r.Context(), access, items, fields),
			TotalRecordCount: total,
			StartIndex:       startIndex,
		})
		return
	}
	views, err := a.catalog.ListLibraries(r.Context(), access)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	var merged []catalog.ItemSummary
	for _, view := range views {
		var singleKind catalog.ItemKind
		if len(kinds) == 1 {
			singleKind = kinds[0]
		}
		for offset := 0; ; offset += embyBrowseChunkSize {
			chunk, libTotal, err := a.catalog.BrowseLibrary(r.Context(), access, view.ID, singleKind, sortBy, desc, offset, embyBrowseChunkSize)
			if err != nil || len(chunk) == 0 {
				break
			}
			if len(kinds) > 1 {
				chunk = filterSummaries(chunk, 0, kinds)
			}
			chunk = a.applyItemListFilter(r.Context(), access, chunk, listFilter)
			merged = append(merged, chunk...)
			if offset+len(chunk) >= libTotal {
				break
			}
		}
	}
	sortItemSummaries(merged, sortBy, desc)
	total := len(merged)
	paged := slicePage(merged, startIndex, limit)
	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            a.projectItems(r.Context(), access, paged, fields),
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

// GET /emby/Users/{userId}/Items/{itemId}
func (a *Adapter) handleUserItemDetail(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	_, access, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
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
