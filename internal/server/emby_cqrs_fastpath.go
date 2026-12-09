package server

import (
	"context"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/catalogindex"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/library/catalogmodel"
	"github.com/moooyo/goby/internal/library/playstate"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/metadata"
)

const cqrsMinResumeDurationTicks = 120 * media.TicksPerSecond

// cqrsSafeEmbyFields allowlists Emby list Fields that the CQRS read model can
// satisfy without falling back to PostgreSQL. Any field requiring richer item
// columns, entity joins, streams, chapters, or capability checks falls back.
var cqrsSafeEmbyFields = map[string]struct{}{
	"basicsyncinfo":           {},
	"primaryimageaspectratio": {},
	"productionyear":          {},
	"originaltitle":           {},
	"sortname":                {},
	"datecreated":             {},
	"parentid":                {},
	"mediatype":               {},
	"userdata":                {},
	"recursiveitemcount":      {},
	"childcount":              {},
	"isplayed":                {},
}

var cqrsEmbyPhysicalItemTypes = map[string]string{
	"folder":     "Folder",
	"movie":      "Movie",
	"series":     "Series",
	"season":     "Season",
	"episode":    "Episode",
	"video":      "Video",
	"audio":      "Audio",
	"musicalbum": "MusicAlbum",
	"musicvideo": "MusicVideo",
}

var cqrsEmbyLeafMediaTypes = map[string]string{
	"movie":      "Movie",
	"episode":    "Episode",
	"audio":      "Audio",
	"video":      "Video",
	"musicvideo": "MusicVideo",
}

func cqrsEmbyFieldsEligible(fields []string) bool {
	for _, field := range fields {
		trimmed := strings.ToLower(strings.TrimSpace(field))
		if trimmed == "" {
			continue
		}
		if _, ok := cqrsSafeEmbyFields[trimmed]; !ok {
			return false
		}
	}
	return true
}

func cqrsEmbyPrincipalEligible(r *http.Request, userID string) bool {
	principal, ok := r.Context().Value(principalKey).(identity.Principal)
	if !ok || principal.IsApplicationKey() {
		return false
	}
	// Only use principal.User.Policy when the caller is reading their own scope;
	// cross-user admin reads must enforce the target user's policy via PG.
	if userID == "" || principal.User.ID != userID {
		return false
	}
	return cqrsPolicyEligible(principal)
}

func cqrsNormalizeItemTypes(raw []string, allowed map[string]string) ([]string, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		canonical, ok := allowed[strings.ToLower(strings.TrimSpace(entry))]
		if !ok {
			return nil, false
		}
		if _, dup := seen[canonical]; !dup {
			seen[canonical] = struct{}{}
			out = append(out, canonical)
		}
	}
	return out, true
}

func cqrsMediaTypesToIncludeTypes(mediaTypes []string) ([]string, bool) {
	if len(mediaTypes) == 0 {
		return nil, true
	}
	out := make([]string, 0, 5)
	seen := make(map[string]struct{}, 5)
	add := func(kinds ...string) {
		for _, k := range kinds {
			if _, dup := seen[k]; !dup {
				seen[k] = struct{}{}
				out = append(out, k)
			}
		}
	}
	for _, raw := range mediaTypes {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "video":
			add("Movie", "Episode", "Video", "MusicVideo")
		case "audio":
			add("Audio")
		default:
			return nil, false
		}
	}
	return out, true
}

func cqrsHasUnsupportedEntityOrMusicFilters(query library.Query) bool {
	return len(query.Ids) > 0 ||
		query.ParentIndexNumber != nil ||
		len(query.GenreIds) > 0 ||
		len(query.TagIds) > 0 ||
		len(query.StudioIds) > 0 ||
		len(query.ArtistIds) > 0 ||
		len(query.AlbumArtistIds) > 0 ||
		len(query.AlbumIds) > 0 ||
		len(query.ExcludeItemIds) > 0 ||
		len(query.ListItemIds) > 0 ||
		len(query.PersonIds) > 0 ||
		len(query.Genres) > 0 ||
		len(query.Tags) > 0 ||
		len(query.Studios) > 0 ||
		len(query.PersonTypes) > 0 ||
		query.Person != ""
}

func cqrsIsResumePositionEligible(posTicks, durationTicks int64) bool {
	if posTicks <= 0 || durationTicks < cqrsMinResumeDurationTicks || posTicks >= durationTicks {
		return false
	}
	if durationTicks <= math.MaxInt64/100 && posTicks <= math.MaxInt64/100 {
		pos100 := posTicks * 100
		return pos100 >= durationTicks*2 && pos100 < durationTicks*90
	}
	pct := float64(posTicks) / float64(durationTicks)
	return pct >= 0.02 && pct < 0.90
}

func cqrsFilterResumeEntries(rt *cqrsRuntime, userID string, entries []catalogindex.ResumeEntry) []catalogindex.ResumeEntry {
	if len(entries) == 0 {
		return entries
	}
	out := make([]catalogindex.ResumeEntry, 0, len(entries))
	for _, entry := range entries {
		if rt != nil && rt.isHiddenFromResume(userID, entry.Item.ID) {
			continue
		}
		if !cqrsIsResumePositionEligible(entry.PlaybackPositionTicks, entry.Item.RunTimeTicks) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func (s *Server) cqrsListUserLibraries(ctx context.Context, subject library.Subject) ([]library.Library, error) {
	if s.cqrs != nil && s.cqrs.listLibrariesFn != nil {
		return s.cqrs.listLibrariesFn(ctx, subject)
	}
	if s.library == nil {
		return nil, library.ErrUnavailable
	}
	return s.library.ListUserLibrariesFor(ctx, subject)
}

func (s *Server) cqrsImagesForItems(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
	if len(ids) == 0 {
		return map[string][]library.Image{}, nil
	}
	if s.cqrs != nil && s.cqrs.imagesForItemsFn != nil {
		return s.cqrs.imagesForItemsFn(ctx, subject, ids)
	}
	if s.library == nil {
		return map[string][]library.Image{}, nil
	}
	return s.library.ImagesForItemsFor(ctx, subject, ids)
}

func (s *Server) cqrsApplyEmbyImages(w http.ResponseWriter, r *http.Request, userID string, items []map[string]any, presentation itemPresentation) bool {
	if !presentation.enableImages {
		for _, item := range items {
			presentation.applyFieldExclusions(item)
		}
		return true
	}
	if presentation.invalidImageTypeLimit {
		apiError(w, r, http.StatusBadRequest, "invalid_input", "ImageTypeLimit must be a non-negative integer.")
		return false
	}
	if len(items) == 0 {
		return true
	}
	byID := make(map[string][]library.Image, len(items))
	subject := requestLibrarySubject(r, userID)
	for start := 0; start < len(items); start += 256 {
		end := min(start+256, len(items))
		ids := make([]string, 0, end-start)
		seen := make(map[string]struct{}, end-start)
		for _, item := range items[start:end] {
			if id, ok := item["Id"].(string); ok && id != "" {
				if _, dup := seen[id]; !dup {
					seen[id] = struct{}{}
					ids = append(ids, id)
				}
			}
		}
		if len(ids) == 0 {
			continue
		}
		batch, err := s.cqrsImagesForItems(r.Context(), subject, ids)
		if err != nil {
			s.libraryError(w, r, err)
			return false
		}
		for id, images := range batch {
			byID[id] = images
		}
	}
	for _, item := range items {
		id, _ := item["Id"].(string)
		presentation.applyIndexedImageTags(item, byID[id], false)
	}
	return true
}

func cqrsBuildLibraryUserData(rt *cqrsRuntime, userID string, rec catalogindex.ItemRecord, unplayedCount *int, resumeOverride *catalogindex.ResumeEntry) *library.UserData {
	if userID == "" || !playstate.SupportsUserData(rec.Type) {
		return nil
	}
	ud := library.UserData{ItemID: rec.ID}
	if rt != nil {
		if meta, ok := rt.getUserItemMeta(userID, rec.ID); ok {
			ud.Played = meta.Played
			ud.IsFavorite = meta.IsFavorite
			ud.PlaybackPositionTicks = meta.PlaybackPositionTicks
			ud.PlayCount = meta.PlayCount
			ud.HideFromResume = meta.HideFromResume
			if meta.LastPlayedAt != nil {
				t := *meta.LastPlayedAt
				ud.LastPlayedDate = &t
			}
			if meta.Rating != nil {
				v := *meta.Rating
				ud.Rating = &v
			}
			if meta.Likes != nil {
				v := *meta.Likes
				ud.Likes = &v
			}
		}
	}
	if resumeOverride != nil {
		ud.PlaybackPositionTicks = resumeOverride.PlaybackPositionTicks
		ud.PlayCount = resumeOverride.PlayCount
		ud.IsFavorite = resumeOverride.Favorite
		ud.Played = false
		if ud.LastPlayedDate == nil && resumeOverride.LastPlayedUnix > 0 {
			t := time.Unix(resumeOverride.LastPlayedUnix, 0).UTC()
			ud.LastPlayedDate = &t
		}
	}
	if unplayedCount != nil {
		c := *unplayedCount
		ud.UnplayedItemCount = &c
	}
	return &ud
}

func cqrsRecordToLibraryItem(
	rt *cqrsRuntime,
	engine *catalogindex.Engine,
	userID string,
	rec catalogindex.ItemRecord,
	unplayedCount *int,
	resumeOverride *catalogindex.ResumeEntry,
	attachUserData bool,
) library.Item {
	sortName := rec.SortName
	if sortName == "" {
		sortName = rec.Name
	}
	item := library.Item{
		ID:                rec.ID,
		ParentID:          rec.ParentID,
		LibraryID:         rec.LibraryID,
		Name:              rec.Name,
		SortName:          sortName,
		Type:              rec.Type,
		IsFolder:          rec.IsFolder,
		CanPlay:           rec.Playable,
		IndexNumber:       rec.EpisodeNumber,
		ParentIndexNumber: rec.SeasonNumber,
	}
	if rec.CreatedAtUnix > 0 {
		item.CreatedAt = time.Unix(rec.CreatedAtUnix, 0).UTC()
	}
	if rec.PremiereYear > 0 || rec.OriginalTitle != "" || len(rec.Genres) > 0 {
		meta := &metadata.Metadata{
			OriginalTitle: rec.OriginalTitle,
		}
		if rec.PremiereYear > 0 {
			y := rec.PremiereYear
			meta.ProductionYear = &y
		}
		if len(rec.Genres) > 0 {
			meta.Genres = append([]string(nil), rec.Genres...)
		}
		item.Metadata = meta
	}
	if rec.RunTimeTicks > 0 {
		item.Media = &media.Info{
			DurationTicks: rec.RunTimeTicks,
		}
	}
	if engine != nil {
		if rec.SeriesID != "" {
			if sRec, ok := engine.GetItem(rec.SeriesID); ok {
				item.Series = &library.TVParentRef{ID: sRec.ID, Name: sRec.Name}
			} else {
				item.Series = &library.TVParentRef{ID: rec.SeriesID}
			}
		}
		if rec.SeasonID != "" {
			if seRec, ok := engine.GetItem(rec.SeasonID); ok {
				item.Season = &library.TVParentRef{ID: seRec.ID, Name: seRec.Name}
			} else {
				item.Season = &library.TVParentRef{ID: rec.SeasonID}
			}
		}
	}
	if attachUserData {
		item.UserData = cqrsBuildLibraryUserData(rt, userID, rec, unplayedCount, resumeOverride)
	} else if unplayedCount != nil {
		c := *unplayedCount
		item.UserData = &library.UserData{ItemID: rec.ID, UnplayedItemCount: &c}
	}
	return item
}

func cqrsRecordsToLibraryItemsWithRuntime(
	rt *cqrsRuntime,
	userID string,
	records []catalogindex.ItemRecord,
	includeUnplayedCounts bool,
	attachUserData bool,
) []library.Item {
	var engine *catalogindex.Engine
	if rt != nil {
		engine = rt.engine
	}
	var unplayedByID map[string]int
	if includeUnplayedCounts && engine != nil && userID != "" && engine.HasTrackedUser(userID) {
		var containerIDs []string
		for _, rec := range records {
			if rec.IsFolder {
				containerIDs = append(containerIDs, rec.ID)
			}
		}
		if len(containerIDs) > 0 {
			unplayedByID = engine.UnplayedCounts(userID, containerIDs)
		}
	}
	items := make([]library.Item, 0, len(records))
	for _, rec := range records {
		var unplayedPtr *int
		if unplayedByID != nil {
			if count, ok := unplayedByID[rec.ID]; ok {
				c := count
				unplayedPtr = &c
			}
		}
		items = append(items, cqrsRecordToLibraryItem(rt, engine, userID, rec, unplayedPtr, nil, attachUserData))
	}
	return items
}

func cqrsResumeEntriesToLibraryItems(rt *cqrsRuntime, userID string, entries []catalogindex.ResumeEntry) []library.Item {
	var engine *catalogindex.Engine
	if rt != nil {
		engine = rt.engine
	}
	items := make([]library.Item, 0, len(entries))
	for i := range entries {
		entry := &entries[i]
		items = append(items, cqrsRecordToLibraryItem(rt, engine, userID, entry.Item, nil, entry, true))
	}
	return items
}

func cqrsAllowedLibraryIDs(libraries []library.Library, excluded map[string]struct{}) []string {
	allowed := make([]string, 0, len(libraries))
	for _, lib := range libraries {
		if lib.ID == "" {
			continue
		}
		if excluded != nil {
			if _, skip := excluded[lib.ID]; skip {
				continue
			}
		}
		allowed = append(allowed, lib.ID)
	}
	return allowed
}

func cqrsContainsString(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

// tryEmbySearchHintsCQRS serves GET /emby/Search/Hints from the in-memory CQRS
// read model when eligible, returning true if the HTTP response was written.
func (s *Server) tryEmbySearchHintsCQRS(w http.ResponseWriter, r *http.Request, userID string, query library.SearchHintsQuery) bool {
	if s.cqrs == nil {
		return false
	}
	if !s.cqrs.Ready() {
		s.cqrs.recordFallback()
		return false
	}
	if !cqrsEmbyPrincipalEligible(r, userID) {
		s.cqrs.recordFallback()
		return false
	}

	term, validTerm := catalogmodel.NormalizeSearchTerm(query.SearchTerm)
	if !validTerm {
		s.cqrs.recordFallback()
		return false
	}
	if query.IncludeMedia != nil && !*query.IncludeMedia {
		s.cqrs.recordFallback()
		return false
	}
	if len(query.ExcludeItemTypes) > 0 || len(query.MediaTypes) > 0 {
		s.cqrs.recordFallback()
		return false
	}
	if (query.IsMovie != nil && !*query.IsMovie) || (query.IsSeries != nil && !*query.IsSeries) {
		s.cqrs.recordFallback()
		return false
	}

	includeTypes, typesOK := cqrsNormalizeItemTypes(query.IncludeItemTypes, cqrsEmbyPhysicalItemTypes)
	if !typesOK {
		s.cqrs.recordFallback()
		return false
	}

	isMovieTrue := query.IsMovie != nil && *query.IsMovie
	isSeriesTrue := query.IsSeries != nil && *query.IsSeries
	if isMovieTrue && isSeriesTrue {
		s.cqrs.recordHit()
		jsonResponse(w, http.StatusOK, map[string]any{"SearchHints": []map[string]any{}, "TotalRecordCount": 0})
		return true
	}
	if isMovieTrue {
		if len(includeTypes) > 0 && !cqrsContainsString(includeTypes, "Movie") {
			s.cqrs.recordHit()
			jsonResponse(w, http.StatusOK, map[string]any{"SearchHints": []map[string]any{}, "TotalRecordCount": 0})
			return true
		}
		includeTypes = []string{"Movie"}
	} else if isSeriesTrue {
		if len(includeTypes) > 0 && !cqrsContainsString(includeTypes, "Series") {
			s.cqrs.recordHit()
			jsonResponse(w, http.StatusOK, map[string]any{"SearchHints": []map[string]any{}, "TotalRecordCount": 0})
			return true
		}
		includeTypes = []string{"Series"}
	}

	// If entity kinds (Person/Genre/Studio/MusicArtist) could be included in PG
	// results, fall back when catalog_entities is populated or explicitly requested.
	restrictsToPhysicalItems := len(includeTypes) > 0
	if !restrictsToPhysicalItems {
		explicitEntityTrue := (query.IncludePeople != nil && *query.IncludePeople) ||
			(query.IncludeGenres != nil && *query.IncludeGenres) ||
			(query.IncludeStudios != nil && *query.IncludeStudios) ||
			(query.IncludeArtists != nil && *query.IncludeArtists)
		anyEntityImplicit := query.IncludePeople == nil ||
			query.IncludeGenres == nil ||
			query.IncludeStudios == nil ||
			query.IncludeArtists == nil
		if explicitEntityTrue || (anyEntityImplicit && s.cqrs.hasEntities.Load()) || s.cqrs.hasCollections.Load() {
			s.cqrs.recordFallback()
			return false
		}
	}

	subject := requestLibrarySubject(r, userID)
	libraries, err := s.cqrsListUserLibraries(r.Context(), subject)
	if err != nil {
		s.libraryError(w, r, err)
		return true
	}

	if term == "" {
		s.cqrs.recordHit()
		jsonResponse(w, http.StatusOK, map[string]any{"SearchHints": []map[string]any{}, "TotalRecordCount": 0})
		return true
	}

	allowedLibIDs := cqrsAllowedLibraryIDs(libraries, nil)
	if len(allowedLibIDs) == 0 {
		s.cqrs.recordHit()
		jsonResponse(w, http.StatusOK, map[string]any{"SearchHints": []map[string]any{}, "TotalRecordCount": 0})
		return true
	}

	searchLimit := query.Limit
	searchOffset := query.StartIndex
	if query.Limit == 0 {
		searchLimit = 1
		searchOffset = 0
	}
	res := s.cqrs.engine.Search(catalogindex.SearchQuery{
		UserID:            userID,
		Query:             term,
		AllowedLibraryIDs: allowedLibIDs,
		IncludeTypes:      includeTypes,
		Offset:            searchOffset,
		Limit:             searchLimit,
	})

	if query.Limit == 0 {
		s.cqrs.recordHit()
		jsonResponse(w, http.StatusOK, map[string]any{"SearchHints": []map[string]any{}, "TotalRecordCount": res.TotalCount})
		return true
	}

	// Audio/MusicAlbum hints expose artist/album entity names; fall back when
	// entity associations exist in PG.
	if s.cqrs.hasEntities.Load() {
		for _, rec := range res.Items {
			if rec.Type == "Audio" || rec.Type == "MusicAlbum" {
				s.cqrs.recordFallback()
				return false
			}
		}
	}

	items := cqrsRecordsToLibraryItemsWithRuntime(s.cqrs, userID, res.Items, false, false)
	imagesEnabled := !query.Projection.ImagesDisabled
	var imagesByID map[string][]library.Image
	if imagesEnabled && len(items) > 0 {
		ids := make([]string, len(items))
		for i, item := range items {
			ids[i] = item.ID
		}
		imagesByID, err = s.cqrsImagesForItems(r.Context(), subject, ids)
		if err != nil {
			s.libraryError(w, r, err)
			return true
		}
	}

	hints := make([]map[string]any, 0, len(items))
	for i := range items {
		item := items[i]
		hint := library.SearchHint{
			Reference:            library.SearchHintReference{Kind: "Item", ID: item.ID},
			Item:                 &item,
			Images:               imagesByID[item.ID],
			LegacyImageReference: true,
		}
		hints = append(hints, s.searchHintDTO(hint, userID, imagesEnabled))
	}

	s.cqrs.recordHit()
	jsonResponse(w, http.StatusOK, map[string]any{"SearchHints": hints, "TotalRecordCount": res.TotalCount})
	return true
}

// tryEmbyItemsSearchCQRS serves GET /emby/Users/{UserId}/Items?SearchTerm=...
// from the in-memory CQRS read model when eligible.
func (s *Server) tryEmbyItemsSearchCQRS(w http.ResponseWriter, r *http.Request, query library.Query, bare bool, zeroLimit bool) bool {
	// Only intercept recursive search queries; non-search browsing uses PG directly.
	if query.SearchTerm == "" || !query.Recursive {
		return false
	}
	if s.cqrs == nil {
		return false
	}
	if !s.cqrs.Ready() {
		s.cqrs.recordFallback()
		return false
	}
	if query.DisplayMissingEpisodes || !cqrsEmbyPrincipalEligible(r, query.UserID) {
		s.cqrs.recordFallback()
		return false
	}

	presentation := s.readItemPresentation(r)
	if !cqrsEmbyFieldsEligible(presentation.fields) {
		s.cqrs.recordFallback()
		return false
	}

	// Only standard search/name ascending sort is served by the search ranker.
	if query.SortBy != "" && !strings.EqualFold(query.SortBy, "SortName") && !strings.EqualFold(query.SortBy, "Name") {
		s.cqrs.recordFallback()
		return false
	}
	if query.SortOrder != "" && !strings.EqualFold(query.SortOrder, "Ascending") {
		s.cqrs.recordFallback()
		return false
	}

	if hasNavigationFilters(query) ||
		cqrsHasUnsupportedEntityOrMusicFilters(query) ||
		len(query.MediaTypes) > 0 ||
		query.IsFavorite != nil ||
		query.IsFavoriteOrLikes != nil ||
		query.Likes != nil ||
		query.IsFolder != nil ||
		query.IsSpecialSeason != nil ||
		query.IsSpecialEpisode != nil ||
		query.IsStandaloneSpecial != nil ||
		query.Resumable {
		s.cqrs.recordFallback()
		return false
	}

	term, validTerm := catalogmodel.NormalizeSearchTerm(query.SearchTerm)
	if !validTerm || term == "" {
		s.cqrs.recordFallback()
		return false
	}

	includeTypes, typesOK := cqrsNormalizeItemTypes(query.IncludeItemTypes, cqrsEmbyPhysicalItemTypes)
	if !typesOK || !cqrsSearchTypesEligible(includeTypes, s.cqrs.hasCollections.Load()) {
		s.cqrs.recordFallback()
		return false
	}

	ctx := r.Context()
	if query.IsPlayed != nil {
		if !s.cqrs.EnsureUserSeeded(ctx, query.UserID) {
			s.cqrs.recordFallback()
			return false
		}
	} else if presentation.enableUserData && s.cqrs.canSeedUser() {
		if !s.cqrs.EnsureUserSeeded(ctx, query.UserID) {
			s.cqrs.recordFallback()
			return false
		}
	}

	subject := requestLibrarySubject(r, query.UserID)
	libraries, err := s.cqrsListUserLibraries(ctx, subject)
	if err != nil {
		s.libraryError(w, r, err)
		return true
	}
	allowedLibIDs := cqrsAllowedLibraryIDs(libraries, nil)
	if len(allowedLibIDs) == 0 {
		s.cqrs.recordHit()
		if bare {
			jsonResponse(w, http.StatusOK, []map[string]any{})
			return true
		}
		jsonResponse(w, http.StatusOK, map[string]any{"Items": []map[string]any{}, "TotalRecordCount": 0})
		return true
	}

	if query.ParentID != "" && !cqrsContainsString(allowedLibIDs, query.ParentID) {
		parentRec, found := s.cqrs.engine.GetItem(query.ParentID)
		if !found || !cqrsContainsString(allowedLibIDs, parentRec.LibraryID) {
			s.cqrs.recordFallback()
			return false
		}
	}

	searchLimit := query.Limit
	searchOffset := query.StartIndex
	if zeroLimit {
		searchLimit = 1
		searchOffset = 0
	}

	res := s.cqrs.engine.Search(catalogindex.SearchQuery{
		UserID:            query.UserID,
		Query:             term,
		AllowedLibraryIDs: allowedLibIDs,
		IncludeTypes:      includeTypes,
		ParentID:          query.ParentID,
		PlayedFilter:      query.IsPlayed,
		Offset:            searchOffset,
		Limit:             searchLimit,
	})

	items := make([]map[string]any, 0, len(res.Items))
	if !zeroLimit {
		libItems := cqrsRecordsToLibraryItemsWithRuntime(s.cqrs, query.UserID, res.Items, true, presentation.enableUserData)
		for _, entry := range libItems {
			dto := s.itemDTOWithToken(entry, presentation.fields, false, presentation.deliveryToken, presentation.transcoding)
			presentation.applySwitches(dto)
			items = append(items, dto)
		}
	}
	if !s.cqrsApplyEmbyImages(w, r, query.UserID, items, presentation) {
		return true
	}

	s.cqrs.recordHit()
	if bare {
		jsonResponse(w, http.StatusOK, items)
		return true
	}
	jsonResponse(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": res.TotalCount})
	return true
}

// tryEmbyLatestCQRS serves GET /emby/Users/{UserId}/Items/Latest from the
// in-memory CQRS read model when eligible.
func (s *Server) tryEmbyLatestCQRS(
	w http.ResponseWriter,
	r *http.Request,
	query library.Query,
	group bool,
	latestPrefs library.LatestPreferences,
	zeroLimit bool,
) bool {
	if s.cqrs == nil {
		return false
	}
	if !s.cqrs.Ready() {
		s.cqrs.recordFallback()
		return false
	}
	if !cqrsEmbyPrincipalEligible(r, query.UserID) {
		s.cqrs.recordFallback()
		return false
	}

	presentation := s.readItemPresentation(r)
	if !cqrsEmbyFieldsEligible(presentation.fields) {
		s.cqrs.recordFallback()
		return false
	}

	if query.SearchTerm != "" ||
		query.StartIndex != 0 ||
		hasNavigationFilters(query) ||
		cqrsHasUnsupportedEntityOrMusicFilters(query) ||
		len(query.MediaTypes) > 0 ||
		query.IsFavorite != nil ||
		query.IsFavoriteOrLikes != nil ||
		query.Likes != nil ||
		query.IsSpecialSeason != nil ||
		query.IsSpecialEpisode != nil ||
		query.IsStandaloneSpecial != nil ||
		query.Resumable ||
		(query.IsFolder != nil && *query.IsFolder) {
		s.cqrs.recordFallback()
		return false
	}
	if query.IsPlayed != nil && *query.IsPlayed {
		s.cqrs.recordFallback()
		return false
	}

	includeTypes, typesOK := cqrsNormalizeItemTypes(query.IncludeItemTypes, cqrsEmbyLeafMediaTypes)
	if !typesOK {
		s.cqrs.recordFallback()
		return false
	}

	ctx := r.Context()
	excludePlayed := query.IsPlayed != nil && !*query.IsPlayed
	if excludePlayed {
		if !s.cqrs.EnsureUserSeeded(ctx, query.UserID) {
			s.cqrs.recordFallback()
			return false
		}
	} else if presentation.enableUserData && s.cqrs.canSeedUser() {
		if !s.cqrs.EnsureUserSeeded(ctx, query.UserID) {
			s.cqrs.recordFallback()
			return false
		}
	}

	subject := requestLibrarySubject(r, query.UserID)
	libraries, err := s.cqrsListUserLibraries(ctx, subject)
	if err != nil {
		s.libraryError(w, r, err)
		return true
	}

	var excluded map[string]struct{}
	if query.ParentID == "" && len(latestPrefs.ExcludedLibraryIDs) > 0 {
		excluded = make(map[string]struct{}, len(latestPrefs.ExcludedLibraryIDs))
		for _, id := range latestPrefs.ExcludedLibraryIDs {
			excluded[id] = struct{}{}
		}
	}
	allowedLibIDs := cqrsAllowedLibraryIDs(libraries, excluded)
	if query.ParentID != "" {
		// ParentID must be an authorized library root; sub-folder scoping falls back to PG.
		parentAllowed := false
		for _, lib := range libraries {
			if lib.ID == query.ParentID {
				parentAllowed = true
				break
			}
		}
		if !parentAllowed {
			s.cqrs.recordFallback()
			return false
		}
	}

	if zeroLimit || len(allowedLibIDs) == 0 {
		s.cqrs.recordHit()
		jsonResponse(w, http.StatusOK, []map[string]any{})
		return true
	}

	records := s.cqrs.engine.Latest(catalogindex.LatestQuery{
		UserID:            query.UserID,
		AllowedLibraryIDs: allowedLibIDs,
		LibraryID:         query.ParentID,
		IncludeTypes:      includeTypes,
		ExcludePlayed:     excludePlayed,
		GroupBySeries:     group,
		Limit:             query.Limit,
	})

	// Audio grouping by MusicAlbum is handled by PG.
	if group {
		for _, rec := range records {
			if rec.Type == "Audio" {
				s.cqrs.recordFallback()
				return false
			}
		}
	}

	var folderChildCounts map[string]int
	if group {
		var folderIDs []string
		for _, rec := range records {
			if rec.IsFolder {
				folderIDs = append(folderIDs, rec.ID)
			}
		}
		if len(folderIDs) > 0 {
			if excludePlayed {
				folderChildCounts = s.cqrs.engine.UnplayedCounts(query.UserID, folderIDs)
			} else {
				folderChildCounts = s.cqrs.engine.UnplayedCounts("", folderIDs)
			}
		}
	}

	libItems := cqrsRecordsToLibraryItemsWithRuntime(s.cqrs, query.UserID, records, true, presentation.enableUserData)
	items := make([]map[string]any, 0, len(libItems))
	for _, entry := range libItems {
		dto := s.itemDTOWithToken(entry, presentation.fields, false, presentation.deliveryToken, presentation.transcoding)
		if group && entry.IsFolder && folderChildCounts != nil {
			dto["ChildCount"] = folderChildCounts[entry.ID]
		}
		presentation.applySwitches(dto)
		items = append(items, dto)
	}
	if !s.cqrsApplyEmbyImages(w, r, query.UserID, items, presentation) {
		return true
	}

	s.cqrs.recordHit()
	jsonResponse(w, http.StatusOK, items)
	return true
}

// tryEmbyNextUpCQRS serves GET /emby/Shows/NextUp from the in-memory CQRS read
// model after lazily hydrating the caller's playback state.
func (s *Server) tryEmbyNextUpCQRS(w http.ResponseWriter, r *http.Request, userID string, query library.Query) bool {
	if s.cqrs == nil {
		return false
	}
	if !s.cqrs.Ready() {
		s.cqrs.recordFallback()
		return false
	}
	if !cqrsEmbyPrincipalEligible(r, userID) || s.cqrs.hasCustomDisplayOrders.Load() {
		s.cqrs.recordFallback()
		return false
	}
	rawQuery := r.URL.Query()
	if rawQuery.Get("SeriesId") != "" || rawQuery.Get("NextUpDateCutoff") != "" {
		s.cqrs.recordFallback()
		return false
	}

	presentation := s.readItemPresentation(r)
	if !cqrsEmbyFieldsEligible(presentation.fields) {
		s.cqrs.recordFallback()
		return false
	}

	ctx := r.Context()
	if !s.cqrs.EnsureUserSeeded(ctx, userID) {
		s.cqrs.recordFallback()
		return false
	}

	subject := requestLibrarySubject(r, userID)
	libraries, err := s.cqrsListUserLibraries(ctx, subject)
	if err != nil {
		s.libraryError(w, r, err)
		return true
	}
	allowedLibIDs := cqrsAllowedLibraryIDs(libraries, nil)
	if query.ParentID != "" {
		if !cqrsContainsString(allowedLibIDs, query.ParentID) {
			s.cqrs.recordFallback()
			return false
		}
		allowedLibIDs = []string{query.ParentID}
	}
	if len(allowedLibIDs) == 0 {
		s.cqrs.recordHit()
		jsonResponse(w, http.StatusOK, map[string]any{"Items": []map[string]any{}, "TotalRecordCount": 0})
		return true
	}

	allNextUp := s.cqrs.engine.NextUp(catalogindex.NextUpQuery{
		UserID:            userID,
		AllowedLibraryIDs: allowedLibIDs,
		Limit:             0,
	})
	total := len(allNextUp)

	items := make([]map[string]any, 0)
	if query.Limit > 0 && query.StartIndex < total {
		end := min(query.StartIndex+query.Limit, total)
		page := allNextUp[query.StartIndex:end]
		libItems := cqrsRecordsToLibraryItemsWithRuntime(s.cqrs, userID, page, false, presentation.enableUserData)
		items = make([]map[string]any, 0, len(libItems))
		for _, entry := range libItems {
			dto := s.itemDTOWithToken(entry, presentation.fields, false, presentation.deliveryToken, presentation.transcoding)
			presentation.applySwitches(dto)
			items = append(items, dto)
		}
	}
	if !s.cqrsApplyEmbyImages(w, r, userID, items, presentation) {
		return true
	}

	s.cqrs.recordHit()
	jsonResponse(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total})
	return true
}

// tryEmbyResumeCQRS serves GET /emby/Users/{UserId}/Items/Resume from the
// in-memory CQRS read model after lazily hydrating the caller's playback state.
func (s *Server) tryEmbyResumeCQRS(w http.ResponseWriter, r *http.Request, userID string, query library.Query, zeroLimit bool) bool {
	if s.cqrs == nil {
		return false
	}
	if !s.cqrs.Ready() {
		s.cqrs.recordFallback()
		return false
	}
	if !cqrsEmbyPrincipalEligible(r, userID) {
		s.cqrs.recordFallback()
		return false
	}

	presentation := s.readItemPresentation(r)
	if !cqrsEmbyFieldsEligible(presentation.fields) {
		s.cqrs.recordFallback()
		return false
	}

	if query.SearchTerm != "" ||
		hasNavigationFilters(query) ||
		cqrsHasUnsupportedEntityOrMusicFilters(query) ||
		query.IsPlayed != nil ||
		query.IsFavorite != nil ||
		query.IsFavoriteOrLikes != nil ||
		query.Likes != nil ||
		query.IsFolder != nil ||
		query.IsSpecialSeason != nil ||
		query.IsSpecialEpisode != nil ||
		query.IsStandaloneSpecial != nil {
		s.cqrs.recordFallback()
		return false
	}

	includeTypes, typesOK := cqrsNormalizeItemTypes(query.IncludeItemTypes, cqrsEmbyLeafMediaTypes)
	if !typesOK {
		s.cqrs.recordFallback()
		return false
	}
	if len(query.MediaTypes) > 0 {
		if len(includeTypes) > 0 {
			s.cqrs.recordFallback()
			return false
		}
		var mtOK bool
		includeTypes, mtOK = cqrsMediaTypesToIncludeTypes(query.MediaTypes)
		if !mtOK {
			s.cqrs.recordFallback()
			return false
		}
	}

	ctx := r.Context()
	if !s.cqrs.EnsureUserSeeded(ctx, userID) {
		s.cqrs.recordFallback()
		return false
	}

	subject := requestLibrarySubject(r, userID)
	libraries, err := s.cqrsListUserLibraries(ctx, subject)
	if err != nil {
		s.libraryError(w, r, err)
		return true
	}
	allowedLibIDs := cqrsAllowedLibraryIDs(libraries, nil)
	if query.ParentID != "" {
		if !cqrsContainsString(allowedLibIDs, query.ParentID) {
			s.cqrs.recordFallback()
			return false
		}
		allowedLibIDs = []string{query.ParentID}
	}
	if len(allowedLibIDs) == 0 {
		s.cqrs.recordHit()
		jsonResponse(w, http.StatusOK, map[string]any{"Items": []map[string]any{}, "TotalRecordCount": 0})
		return true
	}

	rawEntries := s.cqrs.engine.Resume(catalogindex.ResumeQuery{
		UserID:            userID,
		AllowedLibraryIDs: allowedLibIDs,
		IncludeTypes:      includeTypes,
		Limit:             0,
	})
	filtered := cqrsFilterResumeEntries(s.cqrs, userID, rawEntries)
	total := len(filtered)

	items := make([]map[string]any, 0)
	if !zeroLimit && query.StartIndex < total {
		end := min(query.StartIndex+query.Limit, total)
		page := filtered[query.StartIndex:end]
		libItems := cqrsResumeEntriesToLibraryItems(s.cqrs, userID, page)
		items = make([]map[string]any, 0, len(libItems))
		for _, entry := range libItems {
			dto := s.itemDTOWithToken(entry, presentation.fields, false, presentation.deliveryToken, presentation.transcoding)
			presentation.applySwitches(dto)
			items = append(items, dto)
		}
	}
	if !s.cqrsApplyEmbyImages(w, r, userID, items, presentation) {
		return true
	}

	s.cqrs.recordHit()
	jsonResponse(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total})
	return true
}
