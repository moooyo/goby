package emby

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

// GET /emby/Items/{itemId}/ThemeMedia
func (a *Adapter) handleItemThemeMedia(w http.ResponseWriter, r *http.Request) {
	if _, ok := parsePathID(w, r, "itemId", "itemId"); !ok {
		return
	}
	writeJSON(w, http.StatusOK, themeMediaResultDto{
		ThemeVideosResult:     emptyItemsResult(),
		ThemeSongsResult:      emptyItemsResult(),
		SoundtrackSongsResult: emptyItemsResult(),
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
	_, access, ok := a.requireCatalogAccess(w, r, pathOrQueryUserID(r))
	if !ok {
		return
	}
	byKind, err := a.catalog.CountItemsByKind(r.Context(), access)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	counts := itemCountsDto{
		MovieCount:   byKind[catalog.KindMovie],
		SeriesCount:  byKind[catalog.KindSeries],
		EpisodeCount: byKind[catalog.KindEpisode],
		AlbumCount:   byKind[catalog.KindAlbum],
		SongCount:    byKind[catalog.KindTrack],
	}
	counts.ItemCount = counts.MovieCount + counts.SeriesCount + counts.EpisodeCount + counts.AlbumCount + counts.SongCount
	writeJSON(w, http.StatusOK, counts)
}

// GET /emby/Items/{itemId}/Ancestors
func (a *Adapter) handleItemAncestors(w http.ResponseWriter, r *http.Request) {
	_, access, ok := a.requireCatalogAccess(w, r, queryParam(r.URL.Query(), "UserId"))
	if !ok {
		return
	}
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}

	cur, err := a.catalog.GetItemSummary(r.Context(), access, itemID)
	if err != nil {
		if !errors.Is(err, catalog.ErrNotFound) {
			writeCatalogError(w, err)
			return
		}
		detail, detErr := a.catalog.GetDetail(r.Context(), access, itemID)
		if detErr != nil {
			writeCatalogError(w, detErr)
			return
		}
		cur = detail.ItemSummary
	}

	ancestors := make([]baseItemDto, 0, 4)
	visited := map[int64]struct{}{cur.ID: {}}
	libraryID := cur.LibraryID

	for range 8 {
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
						parent, pErr = series, nil
					}
				}
			}
			if pErr != nil {
				break
			}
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
					ancestors = append(ancestors, a.toLibraryFolderDto(v))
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

var markerKindToSegmentType = map[string]string{
	"intro":      "Intro",
	"recap":      "Recap",
	"credits":    "Outro",
	"outro":      "Outro",
	"commercial": "Commercial",
	"preview":    "Preview",
}

// GET /emby/MediaSegments/{itemId}
func (a *Adapter) handleMediaSegments(w http.ResponseWriter, r *http.Request) {
	_, access, ok := a.requireCatalogAccess(w, r, "")
	if !ok {
		return
	}
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}

	detail, err := a.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	allowTypes := splitListLower(queryParam(r.URL.Query(), "includeSegmentTypes"))
	itemHex := idcodec.EncodeHex32(detail.ID)
	segments := make([]mediaSegmentDto, 0, len(detail.Markers))
	for i, m := range detail.Markers {
		segType, ok := markerKindToSegmentType[strings.ToLower(strings.TrimSpace(m.Kind))]
		if !ok {
			continue
		}
		if len(allowTypes) > 0 && !slices.Contains(allowTypes, strings.ToLower(segType)) {
			continue
		}
		segments = append(segments, mediaSegmentDto{
			ID:         fmt.Sprintf("%s-%d", itemHex, i),
			ItemID:     itemHex,
			Type:       segType,
			StartTicks: msToTicks(m.StartMS),
			EndTicks:   msToTicks(m.EndMS),
		})
	}

	writeJSON(w, http.StatusOK, mediaSegmentsResultDto{Items: segments, TotalRecordCount: len(segments)})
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
	_, access, ok := a.requireCatalogAccess(w, r, "")
	if !ok {
		return
	}
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}

	detail, err := a.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	dto := introTimestampsDto{EpisodeID: idcodec.EncodeHex32(detail.ID)}
	for _, m := range detail.Markers {
		if m.EndMS <= m.StartMS {
			continue
		}
		startSec, endSec := float64(m.StartMS)/1000.0, float64(m.EndMS)/1000.0
		switch strings.ToLower(strings.TrimSpace(m.Kind)) {
		case "intro":
			if !dto.Valid {
				dto.Valid = true
				dto.IntroStart, dto.IntroEnd = startSec, endSec
				dto.ShowSkipPromptAt = startSec
				dto.HideSkipPromptAt = min(startSec+8.0, endSec)
			}
		case "recap":
			if dto.RecapEnd == 0 {
				dto.RecapStart, dto.RecapEnd = startSec, endSec
			}
		case "credits", "outro":
			if dto.CreditsEnd == 0 {
				dto.CreditsStart, dto.CreditsEnd = startSec, endSec
			}
		}
	}

	writeJSON(w, http.StatusOK, dto)
}

// GET /emby/Shows/{seriesId}/Seasons
func (a *Adapter) handleShowSeasons(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, access, ok := a.requireCatalogAccess(w, r, queryParam(q, "UserId"))
	if !ok {
		return
	}
	seriesID, ok := parsePathID(w, r, "seriesId", "seriesId")
	if !ok {
		return
	}

	seasons, err := a.catalog.SeriesDrillDown(r.Context(), access, seriesID, 0)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	a.writePagedItems(w, r, access, seasons, len(seasons), 0, parseRequestedFields(queryParam(q, "Fields")))
}

// GET /emby/Shows/{seriesId}/Episodes
func (a *Adapter) handleShowEpisodes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, access, ok := a.requireCatalogAccess(w, r, queryParam(q, "UserId"))
	if !ok {
		return
	}
	seriesID, ok := parsePathID(w, r, "seriesId", "seriesId")
	if !ok {
		return
	}

	startIndex, limit := parsePageParams(q, 200)
	fields := parseRequestedFields(queryParam(q, "Fields"))
	seasonID, ok := parseOptionalQueryID(w, q, "SeasonId")
	if !ok {
		return
	}

	episodes, err := a.catalog.SeriesEpisodes(r.Context(), access, seriesID, seasonID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if seasonID == 0 {
		if seasonFilter := queryIntPtr(q, "Season"); seasonFilter != nil {
			filtered := make([]catalog.ItemSummary, 0, len(episodes))
			for _, ep := range episodes {
				if int(ep.GroupNum) == *seasonFilter {
					filtered = append(filtered, ep)
				}
			}
			episodes = filtered
		}
	}

	a.writeSlicedItems(w, r, access, episodes, startIndex, limit, fields)
}

// GET /emby/Search/Hints
func (a *Adapter) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, access, ok := a.requireCatalogAccess(w, r, queryParam(q, "UserId"))
	if !ok {
		return
	}

	term := strings.TrimSpace(queryParam(q, "SearchTerm"))
	if term == "" {
		writeJSON(w, http.StatusOK, searchHintResultDto{SearchHints: []searchHintDto{}})
		return
	}
	_, limit := parsePageParams(q, 25)
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))
	parentID, ok := parseOptionalQueryID(w, q, "ParentId")
	if !ok {
		return
	}

	hits, err := a.catalog.Search(r.Context(), access, term, kinds, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	hits = filterSummaries(hits, parentID, nil)

	hints := make([]searchHintDto, 0, len(hits))
	for _, it := range hits {
		idHex := idcodec.EncodeHex32(it.ID)
		h := searchHintDto{
			ItemID:         idHex,
			ID:             idHex,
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
	writeJSON(w, http.StatusOK, searchHintResultDto{SearchHints: hints, TotalRecordCount: len(hints)})
}

type queryFiltersLegacyDto struct {
	Genres          []string `json:"Genres"`
	Tags            []string `json:"Tags"`
	OfficialRatings []string `json:"OfficialRatings"`
	Years           []int    `json:"Years"`
}

// GET /emby/Genres, /emby/Persons, /emby/Studios
func (a *Adapter) handleListEntities(kind, embyType string) http.HandlerFunc {
	isFolder := embyType == "Genre" || embyType == "Studio"
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		_, access, ok := a.requireCatalogAccess(w, r, queryParam(q, "UserId"))
		if !ok {
			return
		}

		startIndex, limit := parsePageParams(q, 100)
		searchTerm := strings.ToLower(strings.TrimSpace(queryParam(q, "SearchTerm")))
		nameStartsWith := strings.ToLower(strings.TrimSpace(queryParam(q, "NameStartsWith")))
		hasFilter := searchTerm != "" || nameStartsWith != ""

		fetchLimit, fetchOffset := limit, startIndex
		if hasFilter {
			fetchLimit, fetchOffset = max(startIndex+limit, 1000), 0
		}

		entities, total, err := a.catalog.ListEntities(r.Context(), access, kind, fetchLimit, fetchOffset)
		if err != nil {
			writeCatalogError(w, err)
			return
		}

		if hasFilter {
			filtered := make([]catalog.EntitySummary, 0, len(entities))
			for _, ent := range entities {
				lowerName := strings.ToLower(ent.Name)
				if (searchTerm != "" && !strings.Contains(lowerName, searchTerm)) ||
					(nameStartsWith != "" && !strings.HasPrefix(lowerName, nameStartsWith)) {
					continue
				}
				filtered = append(filtered, ent)
			}
			total = len(filtered)
			entities = slicePage(filtered, startIndex, limit)
		}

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
	q := r.URL.Query()
	_, access, ok := a.requireCatalogAccess(w, r, queryParam(q, "UserId"))
	if !ok {
		return
	}

	parentID, ok := parseOptionalQueryID(w, q, "ParentId")
	if !ok {
		return
	}
	kinds := parseIncludeItemTypes(queryParam(q, "IncludeItemTypes"))

	facets, err := a.catalog.ListFacets(r.Context(), access, parentID, kinds)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, queryFiltersLegacyDto{
		Genres:          facets.Genres,
		Tags:            facets.Tags,
		OfficialRatings: []string{},
		Years:           facets.Years,
	})
}

// GET /emby/Users/{userId}/Items/{itemId}/{Intros|SpecialFeatures|LocalTrailers}
func (a *Adapter) handleEmptyUserItems(asArray bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := a.resolveAccess(w, r, r.PathValue("userId")); !ok {
			return
		}
		if asArray {
			writeJSON(w, http.StatusOK, []baseItemDto{})
			return
		}
		writeJSON(w, http.StatusOK, emptyItemsResult())
	}
}

// GET /emby/Items/{itemId}/Similar, /Movies/{itemId}/Similar, /Shows/{itemId}/Similar
func (a *Adapter) handleItemSimilar(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, access, ok := a.requireCatalogAccess(w, r, queryParam(q, "UserId"))
	if !ok {
		return
	}
	itemID, ok := parsePathID(w, r, "itemId", "itemId")
	if !ok {
		return
	}
	sum, err := a.catalog.GetItemSummary(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	_, limit := parsePageParams(q, 12)
	limit = min(limit, 50)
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
	writeJSON(w, http.StatusOK, itemsResultDto{Items: out, TotalRecordCount: len(out)})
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
	writeJSON(w, http.StatusOK, displayPreferencesDto{
		ID:                 firstNonEmpty(r.PathValue("displayPreferencesId"), "usersettings"),
		PrimaryImageHeight: 250,
		PrimaryImageWidth:  250,
		CustomPrefs:        map[string]string{},
		ScrollDirection:    "Horizontal",
		ShowBackdrop:       true,
		SortOrder:          "Ascending",
		Client:             strings.TrimSpace(queryParam(r.URL.Query(), "client")),
	})
}
