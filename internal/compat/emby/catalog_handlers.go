package emby

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

// --- Emby Catalog DTOs ---

type itemsResultDto struct {
	Items            []baseItemDto `json:"Items"`
	TotalRecordCount int           `json:"TotalRecordCount"`
	StartIndex       int           `json:"StartIndex,omitempty"`
}

type userItemDataDto struct {
	PlaybackPositionTicks int64    `json:"PlaybackPositionTicks"`
	PlayCount             int32    `json:"PlayCount"`
	IsFavorite            bool     `json:"IsFavorite"`
	Played                bool     `json:"Played"`
	UnplayedItemCount     *int32   `json:"UnplayedItemCount,omitempty"`
	PlayedPercentage      *float32 `json:"PlayedPercentage,omitempty"`
	LastPlayedDate        string   `json:"LastPlayedDate,omitempty"`
	Key                   string   `json:"Key,omitempty"`
}

type nameIDDto struct {
	Name string `json:"Name"`
	ID   string `json:"Id,omitempty"`
}

type personDto struct {
	Name            string `json:"Name"`
	ID              string `json:"Id,omitempty"`
	Role            string `json:"Role,omitempty"`
	Type            string `json:"Type,omitempty"`
	PrimaryImageTag string `json:"PrimaryImageTag,omitempty"`
}

type chapterDto struct {
	StartPositionTicks int64  `json:"StartPositionTicks"`
	Name               string `json:"Name,omitempty"`
}

type baseItemDto struct {
	Name              string            `json:"Name"`
	OriginalTitle     string            `json:"OriginalTitle,omitempty"`
	SortName          string            `json:"SortName,omitempty"`
	ServerID          string            `json:"ServerId"`
	ID                string            `json:"Id"`
	Type              string            `json:"Type"`
	CollectionType    string            `json:"CollectionType,omitempty"`
	MediaType         string            `json:"MediaType,omitempty"`
	IsFolder          bool              `json:"IsFolder"`
	ChildCount        int               `json:"ChildCount,omitempty"`
	ParentID          string            `json:"ParentId,omitempty"`
	SeriesID          string            `json:"SeriesId,omitempty"`
	SeasonID          string            `json:"SeasonId,omitempty"`
	IndexNumber       *int32            `json:"IndexNumber,omitempty"`
	ParentIndexNumber *int32            `json:"ParentIndexNumber,omitempty"`
	ProductionYear    int               `json:"ProductionYear,omitempty"`
	PremiereDate      string            `json:"PremiereDate,omitempty"`
	DateCreated       string            `json:"DateCreated,omitempty"`
	RunTimeTicks      int64             `json:"RunTimeTicks,omitempty"`
	CommunityRating   float32           `json:"CommunityRating,omitempty"`
	ImageTags         map[string]string `json:"ImageTags,omitempty"`
	BackdropImageTags []string          `json:"BackdropImageTags,omitempty"`
	UserData          *userItemDataDto  `json:"UserData,omitempty"`

	// On-demand hydrated fields (only populated when requested via Fields= or single-item GetDetail).
	Overview     string            `json:"Overview,omitempty"`
	Taglines     []string          `json:"Taglines,omitempty"`
	Genres       []string          `json:"Genres,omitempty"`
	Tags         []string          `json:"Tags,omitempty"`
	Studios      []nameIDDto       `json:"Studios,omitempty"`
	People       []personDto       `json:"People,omitempty"`
	ProviderIDs  map[string]string `json:"ProviderIds,omitempty"`
	MediaSources []mediaSourceDto  `json:"MediaSources,omitempty"`
	Chapters     []chapterDto      `json:"Chapters,omitempty"`
	Path         string            `json:"Path,omitempty"`
}

type searchHintDto struct {
	ItemID          string `json:"ItemId"`
	ID              string `json:"Id"`
	Name            string `json:"Name"`
	Type            string `json:"Type"`
	MediaType       string `json:"MediaType,omitempty"`
	ProductionYear  int    `json:"ProductionYear,omitempty"`
	RunTimeTicks    int64  `json:"RunTimeTicks,omitempty"`
	PrimaryImageTag string `json:"PrimaryImageTag,omitempty"`
	SeriesID        string `json:"SeriesId,omitempty"`
}

type searchHintResultDto struct {
	SearchHints      []searchHintDto `json:"SearchHints"`
	TotalRecordCount int             `json:"TotalRecordCount"`
}

type themeMediaResultDto struct {
	ThemeVideosResult     itemsResultDto `json:"ThemeVideosResult"`
	ThemeSongsResult      itemsResultDto `json:"ThemeSongsResult"`
	SoundtrackSongsResult itemsResultDto `json:"SoundtrackSongsResult"`
}

// --- Zero-Redundancy Fields= Projection ---

type requestedFields struct {
	overview     bool
	mediaSources bool
	people       bool
	genres       bool
	studios      bool
	tags         bool
	providerIDs  bool
	taglines     bool
	chapters     bool
	path         bool
	all          bool
}

func parseRequestedFields(raw string) requestedFields {
	var f requestedFields
	if strings.TrimSpace(raw) == "" {
		return f
	}
	for _, part := range strings.Split(raw, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "overview":
			f.overview = true
		case "mediasources", "mediastreams":
			f.mediaSources = true
		case "people":
			f.people = true
		case "genres":
			f.genres = true
		case "studios":
			f.studios = true
		case "tags":
			f.tags = true
		case "providerids":
			f.providerIDs = true
		case "taglines":
			f.taglines = true
		case "chapters":
			f.chapters = true
		case "path":
			f.path = true
		}
	}
	return f
}

func (f requestedFields) needsDetailHydration() bool {
	return f.all || f.overview || f.mediaSources || f.people || f.genres ||
		f.studios || f.providerIDs || f.taglines || f.chapters || f.path
}

func (a *Adapter) projectItems(
	ctx context.Context,
	access catalog.UserAccess,
	items []catalog.ItemSummary,
	fields requestedFields,
) []baseItemDto {
	out := make([]baseItemDto, 0, len(items))
	hydrate := fields.needsDetailHydration() && a.catalog != nil
	for i := range items {
		if hydrate {
			if detail, err := a.catalog.GetDetail(ctx, access, items[i].ID); err == nil && detail != nil {
				out = append(out, a.toBaseItemDtoFromDetail(ctx, detail, fields))
				continue
			}
		}
		out = append(out, a.toBaseItemDtoFromSummary(&items[i], fields))
	}
	return out
}

func (a *Adapter) toBaseItemDtoFromSummary(it *catalog.ItemSummary, fields requestedFields) baseItemDto {
	dto := baseItemDto{
		Name:            it.Title,
		OriginalTitle:   it.OriginalTitle,
		SortName:        it.SortTitle,
		ServerID:        a.serverID,
		ID:              idcodec.EncodeHex32(it.ID),
		Type:            mapItemKindToEmbyType(it.Kind),
		MediaType:       mapItemKindToMediaType(it.Kind),
		IsFolder:        it.Kind.IsContainer(),
		ProductionYear:  int(it.ReleaseYear),
		PremiereDate:    formatPremiereDate(it.PremiereDate),
		DateCreated:     formatUnixTimestamp(it.AddedAtUnix),
		RunTimeTicks:    msToTicks(it.DurationMS),
		CommunityRating: it.CommunityRating,
		UserData:        toUserItemDataDto(it.ID, it.Kind.IsContainer(), it.UserState),
	}
	if it.ParentID > 0 {
		dto.ParentID = idcodec.EncodeHex32(it.ParentID)
	} else if it.LibraryID > 0 {
		dto.ParentID = idcodec.EncodeHex32(it.LibraryID)
	}
	if it.SeriesID > 0 {
		dto.SeriesID = idcodec.EncodeHex32(it.SeriesID)
	}
	if it.Kind == catalog.KindEpisode {
		if it.ParentID > 0 {
			dto.SeasonID = idcodec.EncodeHex32(it.ParentID)
		}
		if it.ItemNum > 0 {
			v := it.ItemNum
			dto.IndexNumber = &v
		}
		if it.GroupNum > 0 {
			v := it.GroupNum
			dto.ParentIndexNumber = &v
		}
	} else if it.Kind == catalog.KindSeason && it.GroupNum > 0 {
		v := it.GroupNum
		dto.IndexNumber = &v
	} else if it.Kind == catalog.KindTrack && it.ItemNum > 0 {
		v := it.ItemNum
		dto.IndexNumber = &v
	}
	if it.PosterBlobKey != "" {
		dto.ImageTags = map[string]string{"Primary": shortBlobTag(it.PosterBlobKey)}
	}
	if it.BackdropBlobKey != "" {
		dto.BackdropImageTags = []string{shortBlobTag(it.BackdropBlobKey)}
	}
	if (fields.all || fields.tags) && len(it.Tags) > 0 {
		dto.Tags = it.Tags
	}
	return dto
}

func (a *Adapter) toBaseItemDtoFromDetail(ctx context.Context, detail *catalog.ItemDetail, fields requestedFields) baseItemDto {
	dto := a.toBaseItemDtoFromSummary(&detail.ItemSummary, fields)
	if (fields.all || fields.overview) && detail.Overview != "" {
		dto.Overview = detail.Overview
	}
	if (fields.all || fields.taglines) && detail.Tagline != "" {
		dto.Taglines = []string{detail.Tagline}
	}
	if (fields.all || fields.genres) && len(detail.Genres) > 0 {
		dto.Genres = detail.Genres
	}
	if (fields.all || fields.tags) && len(detail.Tags) > 0 {
		dto.Tags = detail.Tags
	}
	if fields.all || fields.studios {
		dto.Studios = buildStudioDtos(detail)
	}
	if fields.all || fields.people {
		dto.People = buildPeopleDtos(detail.Entities)
	}
	if (fields.all || fields.providerIDs) && len(detail.ExternalIDs) > 0 {
		dto.ProviderIDs = detail.ExternalIDs
	}
	if (fields.all || fields.chapters) && len(detail.Markers) > 0 {
		chapters := make([]chapterDto, 0, len(detail.Markers))
		for _, m := range detail.Markers {
			chapters = append(chapters, chapterDto{
				StartPositionTicks: msToTicks(m.StartMS),
				Name:               m.Title,
			})
		}
		dto.Chapters = chapters
	}
	if (fields.all || fields.mediaSources) && len(detail.Versions) > 0 {
		principal, _ := principalFromContext(ctx)
		dto.MediaSources = a.buildSummaryMediaSources(detail.ID, detail.Versions, principal)
	}
	if (fields.all || fields.path) && len(detail.Versions) > 0 && len(detail.Versions[0].Assets) > 0 {
		dto.Path = detail.Versions[0].Assets[0].RelPath
	}
	return dto
}

func toUserItemDataDto(itemID int64, isContainer bool, st catalog.UserItemSummary) *userItemDataDto {
	dto := &userItemDataDto{
		PlaybackPositionTicks: msToTicks(st.PositionMS),
		PlayCount:             st.PlayCount,
		IsFavorite:            st.Favorite,
		Played:                st.Watched,
		LastPlayedDate:        formatUnixTimestamp(st.LastPlayedUnix),
		Key:                   idcodec.EncodeHex32(itemID),
	}
	if isContainer {
		unplayed := st.UnplayedCount
		dto.UnplayedItemCount = &unplayed
		if st.PlayedPercent > 0 {
			pct := st.PlayedPercent
			dto.PlayedPercentage = &pct
		}
	}
	return dto
}

func buildStudioDtos(detail *catalog.ItemDetail) []nameIDDto {
	var out []nameIDDto
	seen := make(map[string]struct{})
	for _, ent := range detail.Entities {
		if strings.EqualFold(ent.Kind, "studio") || strings.EqualFold(ent.Kind, "network") {
			key := strings.ToLower(ent.Name)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, nameIDDto{
				Name: ent.Name,
				ID:   idcodec.EncodeHex32(ent.EntityID),
			})
		}
	}
	for _, name := range detail.Studios {
		key := strings.ToLower(name)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, nameIDDto{Name: name})
	}
	return out
}

func buildPeopleDtos(entities []catalog.EntityCredit) []personDto {
	var out []personDto
	for _, ent := range entities {
		if !strings.EqualFold(ent.Kind, "person") {
			continue
		}
		roleType := ent.Role
		if roleType == "" {
			roleType = "Actor"
		}
		p := personDto{
			Name: ent.Name,
			ID:   idcodec.EncodeHex32(ent.EntityID),
			Role: ent.CharacterName,
			Type: roleType,
		}
		if ent.ImageBlobKey != "" {
			p.PrimaryImageTag = shortBlobTag(ent.ImageBlobKey)
		}
		out = append(out, p)
	}
	return out
}

func (a *Adapter) buildSummaryMediaSources(itemID int64, versions []catalog.MediaVersion, principal identity.Principal) []mediaSourceDto {
	var (
		out      []mediaSourceDto
		subToken string
	)
	for _, v := range versions {
		for _, asset := range v.Assets {
			var tok string
			if hasBlobSubtitle(asset.Streams) {
				if subToken == "" {
					subToken = a.mintSubtitleTicket(principal, itemID, asset)
				}
				tok = subToken
			}
			ms := mediaSourceDto{
				Protocol:             "File",
				ID:                   idcodec.EncodeHex32(asset.ID),
				Path:                 asset.RelPath,
				Type:                 "Default",
				Container:            asset.Container,
				Size:                 asset.FileSize,
				Name:                 v.Label,
				RunTimeTicks:         msToTicks(asset.DurationMS),
				Bitrate:              asset.BitrateBPS,
				SupportsDirectPlay:   true,
				SupportsDirectStream: true,
				SupportsTranscoding:  principal.User.AllowTranscode,
				MediaStreams:         buildEmbyMediaStreams(itemID, asset.ID, asset.Streams, nil, nil, tok),
			}
			out = append(out, ms)
		}
	}
	return out
}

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

	home, err := a.catalog.Home(r.Context(), access, 1)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	items := make([]baseItemDto, 0, len(home.Views))
	for _, v := range home.Views {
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
		home, err := a.catalog.Home(r.Context(), access, fetchLimit)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		rawItems = filterSummaries(home.Latest, 0, kinds)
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

	home, err := a.catalog.Home(r.Context(), access, max(startIndex+limit, 100))
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	filtered := filterSummaries(home.Resume, parentID, kinds)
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

	home, err := a.catalog.Home(r.Context(), access, max(startIndex+limit, 100))
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	filtered := make([]catalog.ItemSummary, 0, len(home.NextUp))
	for _, it := range home.NextUp {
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

	var parentID int64
	if rawParent := strings.TrimSpace(queryParam(q, "ParentId")); rawParent != "" {
		id, err := idcodec.ParseFlexibleID(rawParent)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid ParentId")
			return
		}
		parentID = id
	}

	// Search path when SearchTerm is provided.
	if searchTerm != "" {
		hits, err := a.catalog.Search(r.Context(), access, searchTerm, kinds, max(startIndex+limit, 100))
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		filtered := filterSummaries(hits, parentID, nil)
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
		// Check if ParentId refers to an existing container item (Series or Season).
		if parentSummary, err := a.catalog.GetItemSummary(r.Context(), access, parentID); err == nil {
			var children []catalog.ItemSummary
			switch parentSummary.Kind {
			case catalog.KindSeries:
				children, err = a.catalog.SeriesDrillDown(r.Context(), access, parentSummary.ID, 0)
			case catalog.KindSeason:
				children, err = a.catalog.SeriesDrillDown(r.Context(), access, parentSummary.SeriesID, parentSummary.ID)
			}
			if err == nil && (parentSummary.Kind == catalog.KindSeries || parentSummary.Kind == catalog.KindSeason) {
				filtered := filterSummaries(children, 0, kinds)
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

		// Fast path: single library grid served directly from sharded CQRS index.
		if len(kinds) <= 1 {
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

		// Multiple IncludeItemTypes within one library: browse library and filter.
		allItems, _, err := a.catalog.BrowseLibrary(r.Context(), access, parentID, "", sortBy, desc, 0, 10000)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		filtered := filterSummaries(allItems, 0, kinds)
		total := len(filtered)
		paged := slicePage(filtered, startIndex, limit)
		writeJSON(w, http.StatusOK, itemsResultDto{
			Items:            a.projectItems(r.Context(), access, paged, fields),
			TotalRecordCount: total,
			StartIndex:       startIndex,
		})
		return
	}

	// Cross-library browse across all authorized libraries.
	home, err := a.catalog.Home(r.Context(), access, 1)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	var merged []catalog.ItemSummary
	for _, view := range home.Views {
		var kind catalog.ItemKind
		if len(kinds) == 1 {
			kind = kinds[0]
		}
		libItems, _, err := a.catalog.BrowseLibrary(r.Context(), access, view.ID, kind, sortBy, desc, 0, 10000)
		if err != nil {
			continue
		}
		if len(kinds) > 1 {
			libItems = filterSummaries(libItems, 0, kinds)
		}
		merged = append(merged, libItems...)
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

// --- Mapping & Filtering Helpers ---

func mapItemKindToEmbyType(kind catalog.ItemKind) string {
	switch kind {
	case catalog.KindMovie:
		return "Movie"
	case catalog.KindSeries:
		return "Series"
	case catalog.KindSeason:
		return "Season"
	case catalog.KindEpisode:
		return "Episode"
	case catalog.KindAlbum:
		return "MusicAlbum"
	case catalog.KindTrack:
		return "Audio"
	default:
		return "Video"
	}
}

func mapItemKindToMediaType(kind catalog.ItemKind) string {
	switch kind {
	case catalog.KindMovie, catalog.KindEpisode, catalog.KindOther:
		return "Video"
	case catalog.KindTrack:
		return "Audio"
	default:
		return ""
	}
}

func mapLibraryKindToCollectionType(kind catalog.LibraryKind) string {
	switch kind {
	case catalog.LibraryKindMovie:
		return "movies"
	case catalog.LibraryKindTV:
		return "tvshows"
	case catalog.LibraryKindMusic:
		return "music"
	default:
		return ""
	}
}

func parseIncludeItemTypes(raw string) []catalog.ItemKind {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var kinds []catalog.ItemKind
	for _, part := range strings.Split(raw, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "movie":
			kinds = append(kinds, catalog.KindMovie)
		case "series":
			kinds = append(kinds, catalog.KindSeries)
		case "season":
			kinds = append(kinds, catalog.KindSeason)
		case "episode":
			kinds = append(kinds, catalog.KindEpisode)
		case "musicalbum", "album":
			kinds = append(kinds, catalog.KindAlbum)
		case "audio", "track":
			kinds = append(kinds, catalog.KindTrack)
		case "video":
			kinds = append(kinds, catalog.KindOther)
		}
	}
	return kinds
}

func parseSortField(raw string) catalog.SortField {
	first := strings.TrimSpace(strings.Split(raw, ",")[0])
	switch strings.ToLower(first) {
	case "datecreated", "dateadded":
		return catalog.SortByAddedAt
	case "premieredate", "productionyear", "releasedate":
		return catalog.SortByPremiereDate
	case "communityrating", "rating":
		return catalog.SortByCommunityRating
	default:
		return catalog.SortBySortTitle
	}
}

func filterSummaries(items []catalog.ItemSummary, libraryID int64, kinds []catalog.ItemKind) []catalog.ItemSummary {
	if libraryID == 0 && len(kinds) == 0 {
		return items
	}
	out := make([]catalog.ItemSummary, 0, len(items))
	for _, it := range items {
		if libraryID > 0 && it.LibraryID != libraryID {
			continue
		}
		if len(kinds) > 0 && !slices.Contains(kinds, it.Kind) {
			continue
		}
		out = append(out, it)
	}
	return out
}

func slicePage(items []catalog.ItemSummary, start, limit int) []catalog.ItemSummary {
	if start >= len(items) {
		return nil
	}
	end := start + limit
	if end > len(items) {
		end = len(items)
	}
	return items[start:end]
}

func sortItemSummaries(items []catalog.ItemSummary, sortBy catalog.SortField, desc bool) {
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		var less bool
		switch sortBy {
		case catalog.SortByAddedAt:
			if a.AddedAtUnix != b.AddedAtUnix {
				less = a.AddedAtUnix < b.AddedAtUnix
			} else {
				less = a.ID < b.ID
			}
		case catalog.SortByPremiereDate:
			if a.PremiereDate != b.PremiereDate {
				less = a.PremiereDate < b.PremiereDate
			} else {
				less = a.ID < b.ID
			}
		case catalog.SortByCommunityRating:
			if a.CommunityRating != b.CommunityRating {
				less = a.CommunityRating < b.CommunityRating
			} else {
				less = a.ID < b.ID
			}
		default:
			la, lb := strings.ToLower(a.SortTitle), strings.ToLower(b.SortTitle)
			if la != lb {
				less = la < lb
			} else {
				less = a.ID < b.ID
			}
		}
		if desc {
			return !less
		}
		return less
	})
}

func shortBlobTag(blobKey string) string {
	if len(blobKey) > 16 {
		return blobKey[:16]
	}
	return blobKey
}

func formatPremiereDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) == 10 && strings.Count(raw, "-") == 2 {
		return raw + "T00:00:00.0000000Z"
	}
	return raw
}

func parsePositiveInt(raw string) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return 0
	}
	return v
}
