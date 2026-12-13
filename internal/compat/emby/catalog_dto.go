package emby

import (
	"context"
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
