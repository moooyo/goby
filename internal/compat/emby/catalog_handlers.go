package emby

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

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
	CanDownload  bool              `json:"CanDownload,omitempty"`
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
	if len(items) == 0 {
		return out
	}
	var details map[int64]catalog.ItemDetail
	if fields.needsDetailHydration() && a.catalog != nil {
		ids := make([]int64, len(items))
		for i := range items {
			ids[i] = items[i].ID
		}
		if batch, err := a.catalog.GetDetails(ctx, access, ids); err == nil {
			details = batch
		}
	}
	for i := range items {
		if detail, ok := details[items[i].ID]; ok {
			out = append(out, a.toBaseItemDtoFromDetail(ctx, &detail, fields))
			continue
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
		var chapters []chapterDto
		for _, m := range detail.Markers {
			if !strings.EqualFold(strings.TrimSpace(m.Kind), "chapter") {
				continue
			}
			chapters = append(chapters, chapterDto{
				StartPositionTicks: msToTicks(m.StartMS),
				Name:               m.Title,
			})
		}
		if len(chapters) > 0 {
			dto.Chapters = chapters
		}
	}
	if (fields.all || fields.mediaSources) && len(detail.Versions) > 0 {
		principal, _ := principalFromContext(ctx)
		dto.MediaSources = a.buildSummaryMediaSources(detail.ID, detail.Versions, principal)
	}
	if principal, ok := principalFromContext(ctx); ok && principal.User.AllowDownload && !detail.Kind.IsContainer() {
		dto.CanDownload = true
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
	var out []mediaSourceDto
	signBlob := func(blobKey string) string {
		return a.mintSubtitleBlobTicket(principal, blobKey)
	}
	for _, v := range versions {
		for _, asset := range v.Assets {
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
				MediaStreams:         buildEmbyMediaStreams(itemID, asset.ID, asset.Container, asset.Streams, nil, nil, signBlob),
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

func (a *Adapter) isAccessibleLibrary(ctx context.Context, access catalog.UserAccess, id int64) bool {
	if id <= 0 || !access.AllowsLibrary(id) || a.catalog == nil {
		return false
	}
	if idx := a.catalog.Index(); idx != nil {
		if idx.ShardGeneration(id) > 0 {
			return true
		}
		stats := idx.Stats()
		if stats.LoadedShards > 0 || stats.DegradedShards > 0 {
			return false
		}
	}
	views, err := a.catalog.ListLibraries(ctx, access)
	if err != nil {
		return false
	}
	for _, v := range views {
		if v.ID == id {
			return true
		}
	}
	return false
}

// requestsOnlyContainerChildren reports whether IncludeItemTypes explicitly and
// exclusively asks for hierarchical container child types (Season, Episode, Audio/Track)
// rather than top-level library entries (Movie, Series, BoxSet, MusicAlbum, etc.).
func requestsOnlyContainerChildren(rawIncludeTypes string, kinds []catalog.ItemKind) bool {
	rawIncludeTypes = strings.TrimSpace(rawIncludeTypes)
	if rawIncludeTypes == "" || len(kinds) == 0 {
		return false
	}
	for _, part := range strings.Split(rawIncludeTypes, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		if p != "season" && p != "episode" && p != "audio" && p != "track" {
			return false
		}
	}
	for _, k := range kinds {
		if k != catalog.KindSeason && k != catalog.KindEpisode && k != catalog.KindTrack {
			return false
		}
	}
	return true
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
