package emby

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

// GET /emby/Items/{itemId}/ThemeMedia
func (a *Adapter) handleItemThemeMedia(w http.ResponseWriter, r *http.Request) {
	if _, err := idcodec.ParseFlexibleID(r.PathValue("itemId")); err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}
	writeJSON(w, http.StatusOK, themeMediaResultDto{
		ThemeVideosResult:     itemsResultDto{Items: []baseItemDto{}, TotalRecordCount: 0},
		ThemeSongsResult:      itemsResultDto{Items: []baseItemDto{}, TotalRecordCount: 0},
		SoundtrackSongsResult: itemsResultDto{Items: []baseItemDto{}, TotalRecordCount: 0},
	})
}

type itemCountsDto struct {
	MovieCount   int `json:"MovieCount"`
	SeriesCount  int `json:"SeriesCount"`
	EpisodeCount int `json:"EpisodeCount"`
	AlbumCount   int `json:"AlbumCount"`
	SongCount    int `json:"SongCount"`
	ItemCount    int `json:"ItemCount"`
}

// GET /emby/Users/{userId}/Items/Counts (and GET /emby/Items/Counts)
func (a *Adapter) handleItemCounts(w http.ResponseWriter, r *http.Request) {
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

	views, err := a.catalog.ListLibraries(r.Context(), access)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	var counts itemCountsDto
	for _, v := range views {
		if _, n, err := a.catalog.BrowseLibrary(r.Context(), access, v.ID, catalog.KindMovie, catalog.SortBySortTitle, false, 0, 0); err == nil {
			counts.MovieCount += n
		}
		if _, n, err := a.catalog.BrowseLibrary(r.Context(), access, v.ID, catalog.KindSeries, catalog.SortBySortTitle, false, 0, 0); err == nil {
			counts.SeriesCount += n
		}
		if _, n, err := a.catalog.BrowseLibrary(r.Context(), access, v.ID, catalog.KindEpisode, catalog.SortBySortTitle, false, 0, 0); err == nil {
			counts.EpisodeCount += n
		}
		if _, n, err := a.catalog.BrowseLibrary(r.Context(), access, v.ID, catalog.KindAlbum, catalog.SortBySortTitle, false, 0, 0); err == nil {
			counts.AlbumCount += n
		}
		if _, n, err := a.catalog.BrowseLibrary(r.Context(), access, v.ID, catalog.KindTrack, catalog.SortBySortTitle, false, 0, 0); err == nil {
			counts.SongCount += n
		}
	}
	counts.ItemCount = counts.MovieCount + counts.SeriesCount + counts.EpisodeCount + counts.AlbumCount + counts.SongCount
	writeJSON(w, http.StatusOK, counts)
}

// GET /emby/Items/{itemId}/Ancestors
func (a *Adapter) handleItemAncestors(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	_, access, status, msg := a.resolveUserAccess(r.Context(), principal, queryParam(r.URL.Query(), "UserId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	cur, err := a.catalog.GetItemSummary(r.Context(), access, itemID)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			detail, detErr := a.catalog.GetDetail(r.Context(), access, itemID)
			if detErr != nil {
				writeCatalogError(w, detErr)
				return
			}
			cur = detail.ItemSummary
		} else {
			writeCatalogError(w, err)
			return
		}
	}

	ancestors := make([]baseItemDto, 0, 4)
	visited := map[int64]struct{}{cur.ID: {}}
	libraryID := cur.LibraryID

	for depth := 0; depth < 8; depth++ {
		nextID := cur.ParentID
		if nextID <= 0 && cur.SeriesID > 0 && cur.SeriesID != cur.ID {
			nextID = cur.SeriesID
		}
		if nextID <= 0 || nextID == libraryID {
			break
		}
		if _, seen := visited[nextID]; seen {
			break
		}
		visited[nextID] = struct{}{}

		parent, pErr := a.catalog.GetItemSummary(r.Context(), access, nextID)
		if pErr != nil {
			// Fall back to SeriesID if intermediate season node was omitted.
			if cur.SeriesID > 0 && cur.SeriesID != nextID {
				if _, seen := visited[cur.SeriesID]; !seen {
					visited[cur.SeriesID] = struct{}{}
					if series, sErr := a.catalog.GetItemSummary(r.Context(), access, cur.SeriesID); sErr == nil {
						ancestors = append(ancestors, a.toBaseItemDtoFromSummary(&series, requestedFields{}))
						cur = series
						if cur.LibraryID > 0 {
							libraryID = cur.LibraryID
						}
						continue
					}
				}
			}
			break
		}
		ancestors = append(ancestors, a.toBaseItemDtoFromSummary(&parent, requestedFields{}))
		cur = parent
		if cur.LibraryID > 0 {
			libraryID = cur.LibraryID
		}
	}

	if libraryID > 0 {
		if views, hErr := a.catalog.ListLibraries(r.Context(), access); hErr == nil {
			for _, v := range views {
				if v.ID == libraryID {
					ancestors = append(ancestors, baseItemDto{
						Name:           v.Name,
						ServerID:       a.serverID,
						ID:             idcodec.EncodeHex32(v.ID),
						Type:           "CollectionFolder",
						CollectionType: mapLibraryKindToCollectionType(v.Kind),
						IsFolder:       true,
						ChildCount:     v.ItemCount,
					})
					break
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, ancestors)
}

type mediaSegmentDto struct {
	ID         string `json:"Id"`
	ItemID     string `json:"ItemId"`
	Type       string `json:"Type"`
	StartTicks int64  `json:"StartTicks"`
	EndTicks   int64  `json:"EndTicks"`
}

type mediaSegmentsResultDto struct {
	Items            []mediaSegmentDto `json:"Items"`
	TotalRecordCount int               `json:"TotalRecordCount"`
}

// GET /emby/MediaSegments/{itemId}
func (a *Adapter) handleMediaSegments(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	access := userAccessFromUser(principal.User)

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	detail, err := a.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	var allowTypes map[string]struct{}
	if rawTypes := strings.TrimSpace(queryParam(r.URL.Query(), "includeSegmentTypes")); rawTypes != "" {
		allowTypes = make(map[string]struct{})
		for _, part := range strings.Split(rawTypes, ",") {
			if t := strings.ToLower(strings.TrimSpace(part)); t != "" {
				allowTypes[t] = struct{}{}
			}
		}
	}

	itemHex := idcodec.EncodeHex32(detail.ID)
	segments := make([]mediaSegmentDto, 0, len(detail.Markers))
	for i, m := range detail.Markers {
		segType, ok := mapMarkerKindToSegmentType(m.Kind)
		if !ok {
			continue
		}
		if len(allowTypes) > 0 {
			if _, want := allowTypes[strings.ToLower(segType)]; !want {
				continue
			}
		}
		segments = append(segments, mediaSegmentDto{
			ID:         fmt.Sprintf("%s-%d", itemHex, i),
			ItemID:     itemHex,
			Type:       segType,
			StartTicks: msToTicks(m.StartMS),
			EndTicks:   msToTicks(m.EndMS),
		})
	}

	writeJSON(w, http.StatusOK, mediaSegmentsResultDto{
		Items:            segments,
		TotalRecordCount: len(segments),
	})
}

func mapMarkerKindToSegmentType(kind string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "intro":
		return "Intro", true
	case "recap":
		return "Recap", true
	case "credits", "outro":
		return "Outro", true
	case "commercial":
		return "Commercial", true
	case "preview":
		return "Preview", true
	default:
		return "", false
	}
}

type introTimestampsDto struct {
	EpisodeID        string  `json:"EpisodeId"`
	Valid            bool    `json:"Valid"`
	IntroStart       float64 `json:"IntroStart"`
	IntroEnd         float64 `json:"IntroEnd"`
	ShowSkipPromptAt float64 `json:"ShowSkipPromptAt"`
	HideSkipPromptAt float64 `json:"HideSkipPromptAt"`
	RecapStart       float64 `json:"RecapStart,omitempty"`
	RecapEnd         float64 `json:"RecapEnd,omitempty"`
	CreditsStart     float64 `json:"CreditsStart,omitempty"`
	CreditsEnd       float64 `json:"CreditsEnd,omitempty"`
}

// GET /emby/Episode/{itemId}/IntroTimestamps
func (a *Adapter) handleEpisodeIntroTimestamps(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	access := userAccessFromUser(principal.User)

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	detail, err := a.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	dto := introTimestampsDto{
		EpisodeID: idcodec.EncodeHex32(detail.ID),
	}
	for _, m := range detail.Markers {
		startSec := float64(m.StartMS) / 1000.0
		endSec := float64(m.EndMS) / 1000.0
		switch strings.ToLower(strings.TrimSpace(m.Kind)) {
		case "intro":
			if !dto.Valid && m.EndMS > m.StartMS {
				dto.Valid = true
				dto.IntroStart = startSec
				dto.IntroEnd = endSec
				dto.ShowSkipPromptAt = startSec
				hideAt := startSec + 8.0
				if hideAt > endSec {
					hideAt = endSec
				}
				dto.HideSkipPromptAt = hideAt
			}
		case "recap":
			if dto.RecapEnd == 0 && m.EndMS > m.StartMS {
				dto.RecapStart = startSec
				dto.RecapEnd = endSec
			}
		case "credits", "outro":
			if dto.CreditsEnd == 0 && m.EndMS > m.StartMS {
				dto.CreditsStart = startSec
				dto.CreditsEnd = endSec
			}
		}
	}

	writeJSON(w, http.StatusOK, dto)
}

// GET /emby/Shows/{seriesId}/Seasons
func (a *Adapter) handleShowSeasons(w http.ResponseWriter, r *http.Request) {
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

	seriesID, err := idcodec.ParseFlexibleID(r.PathValue("seriesId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid seriesId")
		return
	}

	fields := parseRequestedFields(queryParam(q, "Fields"))
	seasons, err := a.catalog.SeriesDrillDown(r.Context(), access, seriesID, 0)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            a.projectItems(r.Context(), access, seasons, fields),
		TotalRecordCount: len(seasons),
	})
}

// GET /emby/Shows/{seriesId}/Episodes
func (a *Adapter) handleShowEpisodes(w http.ResponseWriter, r *http.Request) {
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

	seriesID, err := idcodec.ParseFlexibleID(r.PathValue("seriesId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid seriesId")
		return
	}

	startIndex := max(queryInt(q, "StartIndex", 0), 0)
	limit := queryInt(q, "Limit", 200)
	if limit <= 0 {
		limit = 200
	}
	fields := parseRequestedFields(queryParam(q, "Fields"))

	var episodes []catalog.ItemSummary
	if rawSeasonID := strings.TrimSpace(queryParam(q, "SeasonId")); rawSeasonID != "" {
		seasonID, err := idcodec.ParseFlexibleID(rawSeasonID)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid SeasonId")
			return
		}
		episodes, err = a.catalog.SeriesDrillDown(r.Context(), access, seriesID, seasonID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
	} else {
		children, err := a.catalog.SeriesDrillDown(r.Context(), access, seriesID, 0)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		seasonFilter := queryIntPtr(q, "Season")
		for _, ch := range children {
			if ch.Kind == catalog.KindEpisode {
				if seasonFilter != nil && int(ch.GroupNum) != *seasonFilter {
					continue
				}
				episodes = append(episodes, ch)
				continue
			}
			if ch.Kind == catalog.KindSeason {
				if seasonFilter != nil && int(ch.GroupNum) != *seasonFilter {
					continue
				}
				eps, err := a.catalog.SeriesDrillDown(r.Context(), access, seriesID, ch.ID)
				if err != nil {
					continue
				}
				episodes = append(episodes, eps...)
			}
		}
	}

	total := len(episodes)
	paged := slicePage(episodes, startIndex, limit)
	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            a.projectItems(r.Context(), access, paged, fields),
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

// GET /emby/Search/Hints
func (a *Adapter) handleSearchHints(w http.ResponseWriter, r *http.Request) {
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

	term := strings.TrimSpace(queryParam(q, "SearchTerm"))
	if term == "" {
		writeJSON(w, http.StatusOK, searchHintResultDto{SearchHints: []searchHintDto{}})
		return
	}
	limit := queryInt(q, "Limit", 25)
	if limit <= 0 {
		limit = 25
	}
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))
	var parentID int64
	if rawParent := strings.TrimSpace(queryParam(q, "ParentId")); rawParent != "" {
		id, err := idcodec.ParseFlexibleID(rawParent)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid ParentId")
			return
		}
		parentID = id
	}

	hits, err := a.catalog.Search(r.Context(), access, term, kinds, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	hits = filterSummaries(hits, parentID, nil)

	hints := make([]searchHintDto, 0, len(hits))
	for _, it := range hits {
		h := searchHintDto{
			ItemID:         idcodec.EncodeHex32(it.ID),
			ID:             idcodec.EncodeHex32(it.ID),
			Name:           it.Title,
			Type:           mapItemKindToEmbyType(it.Kind),
			MediaType:      mapItemKindToMediaType(it.Kind),
			ProductionYear: int(it.ReleaseYear),
			RunTimeTicks:   msToTicks(it.DurationMS),
		}
		if it.PosterBlobKey != "" {
			h.PrimaryImageTag = shortBlobTag(it.PosterBlobKey)
		}
		if it.SeriesID > 0 {
			h.SeriesID = idcodec.EncodeHex32(it.SeriesID)
		}
		hints = append(hints, h)
	}
	writeJSON(w, http.StatusOK, searchHintResultDto{
		SearchHints:      hints,
		TotalRecordCount: len(hints),
	})
}

type queryFiltersLegacyDto struct {
	Genres          []string `json:"Genres"`
	Tags            []string `json:"Tags"`
	OfficialRatings []string `json:"OfficialRatings"`
	Years           []int    `json:"Years"`
}

// GET /emby/Genres, /emby/Persons, /emby/Studios
func (a *Adapter) handleListEntities(kind, embyType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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
		limit := queryInt(q, "Limit", 100)
		if limit <= 0 {
			limit = 100
		}
		searchTerm := strings.ToLower(strings.TrimSpace(queryParam(q, "SearchTerm")))
		nameStartsWith := strings.ToLower(strings.TrimSpace(queryParam(q, "NameStartsWith")))

		fetchLimit := limit
		fetchOffset := startIndex
		if searchTerm != "" || nameStartsWith != "" {
			fetchLimit = max(startIndex+limit, 1000)
			fetchOffset = 0
		}

		entities, total, err := a.catalog.ListEntities(r.Context(), access, kind, fetchLimit, fetchOffset)
		if err != nil {
			writeCatalogError(w, err)
			return
		}

		if searchTerm != "" || nameStartsWith != "" {
			filtered := make([]catalog.EntitySummary, 0, len(entities))
			for _, ent := range entities {
				lowerName := strings.ToLower(ent.Name)
				if searchTerm != "" && !strings.Contains(lowerName, searchTerm) {
					continue
				}
				if nameStartsWith != "" && !strings.HasPrefix(lowerName, nameStartsWith) {
					continue
				}
				filtered = append(filtered, ent)
			}
			total = len(filtered)
			if startIndex >= len(filtered) {
				entities = nil
			} else {
				end := min(startIndex+limit, len(filtered))
				entities = filtered[startIndex:end]
			}
		}

		isFolder := embyType == "Genre" || embyType == "Studio"
		items := make([]baseItemDto, 0, len(entities))
		for _, ent := range entities {
			dto := baseItemDto{
				Name:       ent.Name,
				ServerID:   a.serverID,
				ID:         idcodec.EncodeHex32(ent.ID),
				Type:       embyType,
				IsFolder:   isFolder,
				ChildCount: ent.ItemCount,
			}
			if ent.ImageBlobKey != "" {
				dto.ImageTags = map[string]string{"Primary": shortBlobTag(ent.ImageBlobKey)}
			}
			items = append(items, dto)
		}

		writeJSON(w, http.StatusOK, itemsResultDto{
			Items:            items,
			TotalRecordCount: total,
			StartIndex:       startIndex,
		})
	}
}

// GET /emby/Items/Filters
func (a *Adapter) handleItemsFilters(w http.ResponseWriter, r *http.Request) {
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

	var parentID int64
	if rawParent := strings.TrimSpace(queryParam(q, "ParentId")); rawParent != "" {
		id, err := idcodec.ParseFlexibleID(rawParent)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid ParentId")
			return
		}
		if !access.AllowsLibrary(id) {
			writeCatalogError(w, catalog.ErrForbidden)
			return
		}
		parentID = id
	}
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))

	var libIDs []int64
	if parentID > 0 {
		libIDs = []int64{parentID}
	} else {
		views, err := a.catalog.ListLibraries(r.Context(), access)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		for _, v := range views {
			libIDs = append(libIDs, v.ID)
		}
	}

	genreSet := make(map[string]string) // lower -> canonical display name
	tagSet := make(map[string]string)
	yearSet := make(map[int]struct{})

	// Fast path for genres when unfiltered by ParentId/IncludeItemTypes.
	if parentID == 0 && len(kinds) == 0 {
		if ents, _, err := a.catalog.ListEntities(r.Context(), access, "genre", 1000, 0); err == nil {
			for _, ent := range ents {
				if name := strings.TrimSpace(ent.Name); name != "" {
					genreSet[strings.ToLower(name)] = name
				}
			}
		}
	}
	needDetailGenres := len(genreSet) == 0

	var singleKind catalog.ItemKind
	if len(kinds) == 1 {
		singleKind = kinds[0]
	}

	const maxDetailGenreHydration = 1024
	hydratedForGenres := 0
	for _, libID := range libIDs {
		for off := 0; ; off += embyBrowseChunkSize {
			chunk, libTotal, err := a.catalog.BrowseLibrary(r.Context(), access, libID, singleKind, catalog.SortBySortTitle, false, off, embyBrowseChunkSize)
			if err != nil || len(chunk) == 0 {
				break
			}
			filtered := chunk
			if len(kinds) > 1 {
				filtered = filterSummaries(filtered, 0, kinds)
			}
			for _, it := range filtered {
				if it.ReleaseYear > 0 {
					yearSet[int(it.ReleaseYear)] = struct{}{}
				}
				for _, t := range it.Tags {
					if trimmed := strings.TrimSpace(t); trimmed != "" {
						tagSet[strings.ToLower(trimmed)] = trimmed
					}
				}
			}
			if needDetailGenres && hydratedForGenres < maxDetailGenreHydration && len(filtered) > 0 {
				take := min(len(filtered), maxDetailGenreHydration-hydratedForGenres)
				ids := make([]int64, take)
				for i := 0; i < take; i++ {
					ids[i] = filtered[i].ID
				}
				hydratedForGenres += take
				if details, dErr := a.catalog.GetDetails(r.Context(), access, ids); dErr == nil {
					for _, det := range details {
						for _, g := range det.Genres {
							if trimmed := strings.TrimSpace(g); trimmed != "" {
								genreSet[strings.ToLower(trimmed)] = trimmed
							}
						}
						for _, ec := range det.Entities {
							if strings.EqualFold(ec.Kind, "genre") {
								if trimmed := strings.TrimSpace(ec.Name); trimmed != "" {
									genreSet[strings.ToLower(trimmed)] = trimmed
								}
							}
						}
					}
				}
			}
			if off+len(chunk) >= libTotal {
				break
			}
		}
	}

	genres := make([]string, 0, len(genreSet))
	for _, g := range genreSet {
		genres = append(genres, g)
	}
	sort.Slice(genres, func(i, j int) bool {
		return strings.ToLower(genres[i]) < strings.ToLower(genres[j])
	})

	tags := make([]string, 0, len(tagSet))
	for _, t := range tagSet {
		tags = append(tags, t)
	}
	sort.Slice(tags, func(i, j int) bool {
		return strings.ToLower(tags[i]) < strings.ToLower(tags[j])
	})

	years := make([]int, 0, len(yearSet))
	for y := range yearSet {
		years = append(years, y)
	}
	sort.Slice(years, func(i, j int) bool {
		return years[i] > years[j]
	})

	writeJSON(w, http.StatusOK, queryFiltersLegacyDto{
		Genres:          genres,
		Tags:            tags,
		OfficialRatings: []string{},
		Years:           years,
	})
}

// GET /emby/Users/{userId}/Items/{itemId}/Intros
// Emby iOS / Apple TV / Android TV / Web query pre-roll intros before playback.
func (a *Adapter) handleItemIntros(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	if _, _, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId")); status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            []baseItemDto{},
		TotalRecordCount: 0,
	})
}

// GET /emby/Users/{userId}/Items/{itemId}/SpecialFeatures & /LocalTrailers
func (a *Adapter) handleItemEmptyArray(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	if _, _, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId")); status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, []baseItemDto{})
}

// GET /emby/Items/{itemId}/Similar, /Movies/{itemId}/Similar, /Shows/{itemId}/Similar
func (a *Adapter) handleItemSimilar(w http.ResponseWriter, r *http.Request) {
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
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}
	sum, err := a.catalog.GetItemSummary(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	limit := queryInt(q, "Limit", 12)
	if limit <= 0 {
		limit = 12
	}
	if limit > 50 {
		limit = 50
	}
	items, _, err := a.catalog.BrowseLibrary(r.Context(), access, sum.LibraryID, sum.Kind, catalog.SortByCommunityRating, true, 0, limit+1)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	fields := parseRequestedFields(queryParam(q, "Fields"))
	out := make([]baseItemDto, 0, limit)
	for i := range items {
		if items[i].ID == itemID {
			continue
		}
		out = append(out, a.toBaseItemDtoFromSummary(&items[i], fields))
		if len(out) >= limit {
			break
		}
	}
	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            out,
		TotalRecordCount: len(out),
	})
}

type displayPreferencesDto struct {
	ID                 string            `json:"Id"`
	ViewType           string            `json:"ViewType,omitempty"`
	SortBy             string            `json:"SortBy,omitempty"`
	IndexBy            string            `json:"IndexBy,omitempty"`
	RememberIndexing   bool              `json:"RememberIndexing"`
	PrimaryImageHeight int               `json:"PrimaryImageHeight"`
	PrimaryImageWidth  int               `json:"PrimaryImageWidth"`
	CustomPrefs        map[string]string `json:"CustomPrefs"`
	ScrollDirection    string            `json:"ScrollDirection"`
	ShowBackdrop       bool              `json:"ShowBackdrop"`
	RememberSorting    bool              `json:"RememberSorting"`
	SortOrder          string            `json:"SortOrder"`
	Client             string            `json:"Client,omitempty"`
}

// GET /emby/DisplayPreferences/{displayPreferencesId}
func (a *Adapter) handleGetDisplayPreferences(w http.ResponseWriter, r *http.Request) {
	prefID := strings.TrimSpace(r.PathValue("displayPreferencesId"))
	if prefID == "" {
		prefID = "usersettings"
	}
	client := strings.TrimSpace(queryParam(r.URL.Query(), "client"))
	writeJSON(w, http.StatusOK, displayPreferencesDto{
		ID:                 prefID,
		PrimaryImageHeight: 250,
		PrimaryImageWidth:  250,
		CustomPrefs:        map[string]string{},
		ScrollDirection:    "Horizontal",
		ShowBackdrop:       true,
		SortOrder:          "Ascending",
		Client:             client,
	})
}

// POST /emby/DisplayPreferences/{displayPreferencesId}
func (a *Adapter) handlePostDisplayPreferences(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}
