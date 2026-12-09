package server

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/catalogindex"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/metadata"
)

const (
	nativeHomeDefaultResumeLimit = 12
	nativeHomeDefaultNextUpLimit = 12
	nativeHomeDefaultLatestLimit = 16
	nativeHomeMaxSectionLimit    = 50

	nativeSearchDefaultLimit  = 24
	nativeSearchMaxLimit      = 100
	nativeSearchMaxOffset     = 10000
	nativeSearchMaxQueryRunes = 200
	nativeSearchMaxTypes      = 32

	nativeCatalogImageBatchSize = 256
)

var nativeCatalogSupportedItemTypes = map[string]string{
	"collectionfolder": "CollectionFolder",
	"folder":           "Folder",
	"movie":            "Movie",
	"series":           "Series",
	"season":           "Season",
	"episode":          "Episode",
	"video":            "Video",
	"audio":            "Audio",
	"musicalbum":       "MusicAlbum",
	"musicartist":      "MusicArtist",
	"playlist":         "Playlist",
	"boxset":           "BoxSet",
	"musicvideo":       "MusicVideo",
	"trailer":          "Trailer",
}

type nativeCatalogViewDTO struct {
	ID               string `json:"Id"`
	Name             string `json:"Name"`
	CollectionType   string `json:"CollectionType,omitempty"`
	PrimaryImageTag  string `json:"PrimaryImageTag,omitempty"`
	BackdropImageTag string `json:"BackdropImageTag,omitempty"`
}

type nativeCatalogUserDataDTO struct {
	Played                bool  `json:"Played"`
	IsFavorite            bool  `json:"IsFavorite"`
	PlaybackPositionTicks int64 `json:"PlaybackPositionTicks"`
	UnplayedItemCount     *int  `json:"UnplayedItemCount,omitempty"`
}

type nativeCatalogItemDTO struct {
	ID                string                    `json:"Id"`
	Name              string                    `json:"Name"`
	Type              string                    `json:"Type"`
	SeriesID          string                    `json:"SeriesId,omitempty"`
	SeriesName        string                    `json:"SeriesName,omitempty"`
	SeasonName        string                    `json:"SeasonName,omitempty"`
	ParentIndexNumber *int                      `json:"ParentIndexNumber,omitempty"`
	IndexNumber       *int                      `json:"IndexNumber,omitempty"`
	ProductionYear    *int                      `json:"ProductionYear,omitempty"`
	RunTimeTicks      int64                     `json:"RunTimeTicks,omitempty"`
	PrimaryImageTag   string                    `json:"PrimaryImageTag,omitempty"`
	BackdropImageTag  string                    `json:"BackdropImageTag,omitempty"`
	UserData          *nativeCatalogUserDataDTO `json:"UserData,omitempty"`
}

type nativeHomeResponse struct {
	ServerID string                 `json:"ServerId"`
	UserID   string                 `json:"UserId"`
	Views    []nativeCatalogViewDTO `json:"Views"`
	Resume   []nativeCatalogItemDTO `json:"Resume"`
	NextUp   []nativeCatalogItemDTO `json:"NextUp"`
	Latest   []nativeCatalogItemDTO `json:"Latest"`
}

type nativeCatalogSearchResponse struct {
	Query      string                 `json:"Query"`
	TotalCount int                    `json:"TotalCount"`
	Limit      int                    `json:"Limit"`
	Offset     int                    `json:"Offset"`
	Items      []nativeCatalogItemDTO `json:"Items"`
}

type nativeCatalogMediaSummaryDTO struct {
	Container           string `json:"Container,omitempty"`
	RunTimeTicks        int64  `json:"RunTimeTicks,omitempty"`
	Bitrate             int64  `json:"Bitrate,omitempty"`
	Size                int64  `json:"Size,omitempty"`
	VideoCodec          string `json:"VideoCodec,omitempty"`
	Width               int    `json:"Width,omitempty"`
	Height              int    `json:"Height,omitempty"`
	VideoRange          string `json:"VideoRange,omitempty"`
	AudioCodec          string `json:"AudioCodec,omitempty"`
	AudioChannels       int    `json:"AudioChannels,omitempty"`
	AudioStreamCount    int    `json:"AudioStreamCount"`
	SubtitleStreamCount int    `json:"SubtitleStreamCount"`
}

type nativeCatalogArtworkDTO struct {
	PrimaryTag   string   `json:"PrimaryTag,omitempty"`
	BackdropTags []string `json:"BackdropTags,omitempty"`
	ThumbTag     string   `json:"ThumbTag,omitempty"`
	LogoTag      string   `json:"LogoTag,omitempty"`
	BannerTag    string   `json:"BannerTag,omitempty"`
}

type nativeCatalogItemDetailDTO struct {
	ID                string                        `json:"Id"`
	ParentID          string                        `json:"ParentId,omitempty"`
	LibraryID         string                        `json:"LibraryId,omitempty"`
	Name              string                        `json:"Name"`
	OriginalTitle     string                        `json:"OriginalTitle,omitempty"`
	Type              string                        `json:"Type"`
	IsFolder          bool                          `json:"IsFolder"`
	CanPlay           bool                          `json:"CanPlay"`
	Overview          string                        `json:"Overview,omitempty"`
	SeriesID          string                        `json:"SeriesId,omitempty"`
	SeriesName        string                        `json:"SeriesName,omitempty"`
	SeasonID          string                        `json:"SeasonId,omitempty"`
	SeasonName        string                        `json:"SeasonName,omitempty"`
	ParentIndexNumber *int                          `json:"ParentIndexNumber,omitempty"`
	IndexNumber       *int                          `json:"IndexNumber,omitempty"`
	ProductionYear    *int                          `json:"ProductionYear,omitempty"`
	PremiereDate      *time.Time                    `json:"PremiereDate,omitempty"`
	OfficialRating    string                        `json:"OfficialRating,omitempty"`
	CommunityRating   *float64                      `json:"CommunityRating,omitempty"`
	Genres            []string                      `json:"Genres"`
	RunTimeTicks      int64                         `json:"RunTimeTicks,omitempty"`
	PrimaryImageTag   string                        `json:"PrimaryImageTag,omitempty"`
	BackdropImageTag  string                        `json:"BackdropImageTag,omitempty"`
	Artwork           nativeCatalogArtworkDTO       `json:"Artwork"`
	UserData          *nativeCatalogUserDataDTO     `json:"UserData,omitempty"`
	Media             *nativeCatalogMediaSummaryDTO `json:"Media,omitempty"`
}

// nativeCatalogDeps isolates database-backed catalog lookups for unit tests
// while production handlers bind directly to Server's authorized store methods.
type nativeCatalogDeps struct {
	listUserLibraries          func(ctx context.Context, subject library.Subject) ([]library.Library, error)
	userConfiguration          func(ctx context.Context, r *http.Request, userID string) (identity.UserConfiguration, error)
	queryResume                func(ctx context.Context, query library.Query) (library.ItemResult, error)
	queryNextUp                func(ctx context.Context, query library.NextUpQuery) (library.ItemResult, error)
	queryLatest                func(ctx context.Context, query library.Query, group bool, preferences ...library.LatestPreferences) ([]library.LatestItem, error)
	queryItems                 func(ctx context.Context, query library.Query) (library.ItemResult, error)
	getItemDetail              func(ctx context.Context, actor identity.Principal, subject library.Subject, itemID string, projection library.QueryProjection) (library.Item, *library.ItemCapabilities, error)
	imagesForCollectionFolders func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error)
	imagesForItems             func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error)
}

func (s *Server) defaultNativeCatalogDeps() nativeCatalogDeps {
	return nativeCatalogDeps{
		listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
			if s.library == nil {
				return nil, library.ErrUnavailable
			}
			return s.library.ListUserLibrariesFor(ctx, subject)
		},
		userConfiguration: s.requestUserConfiguration,
		queryResume: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
			if s.library == nil {
				return library.ItemResult{}, library.ErrUnavailable
			}
			return s.library.QueryResume(ctx, query)
		},
		queryNextUp: func(ctx context.Context, query library.NextUpQuery) (library.ItemResult, error) {
			if s.library == nil {
				return library.ItemResult{}, library.ErrUnavailable
			}
			return s.library.NextUp(ctx, query)
		},
		queryLatest: func(ctx context.Context, query library.Query, group bool, preferences ...library.LatestPreferences) ([]library.LatestItem, error) {
			if s.library == nil {
				return nil, library.ErrUnavailable
			}
			return s.library.QueryLatest(ctx, query, group, preferences...)
		},
		queryItems: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
			if s.library == nil {
				return library.ItemResult{}, library.ErrUnavailable
			}
			return s.library.QueryItems(ctx, query)
		},
		getItemDetail: func(ctx context.Context, actor identity.Principal, subject library.Subject, itemID string, projection library.QueryProjection) (library.Item, *library.ItemCapabilities, error) {
			if s.library == nil {
				return library.Item{}, nil, library.ErrUnavailable
			}
			return s.library.GetItemDetailFor(ctx, actor, subject, itemID, projection)
		},
		imagesForCollectionFolders: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
			if s.library == nil {
				return map[string][]library.Image{}, nil
			}
			return s.library.ImagesForCollectionFoldersFor(ctx, subject, ids)
		},
		imagesForItems: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
			if s.library == nil {
				return map[string][]library.Image{}, nil
			}
			return s.library.ImagesForItemsFor(ctx, subject, ids)
		},
	}
}

func (s *Server) registerNativeCatalogRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/home", s.requireEmby(s.nativeHome))
	mux.HandleFunc("GET /api/v1/catalog/search", s.requireEmby(s.nativeCatalogSearch))
	mux.HandleFunc("GET /api/v1/catalog/items/{itemId}", s.requireEmby(s.nativeCatalogItem))
}

func nativeCompactCatalogProjection() library.QueryProjection {
	return library.QueryProjection{
		Browse:                   true,
		EntitiesDisabled:         true,
		MarkersDisabled:          true,
		SubtitlesDisabled:        true,
		MediaSummaryOnly:         true,
		CollectionSharesDisabled: true,
	}
}

func nativeDetailCatalogProjection() library.QueryProjection {
	return library.QueryProjection{
		Browse:                     true,
		EntitySourceCountsDisabled: true,
		PeopleDisabled:             true,
		MarkersDisabled:            true,
		SubtitlesDisabled:          true,
		CollectionSharesDisabled:   true,
	}
}

func (s *Server) nativeHome(w http.ResponseWriter, r *http.Request) {
	s.handleNativeHome(w, r, s.defaultNativeCatalogDeps())
}

func (s *Server) handleNativeHome(w http.ResponseWriter, r *http.Request, deps nativeCatalogDeps) {
	principal, ok := requireNativePrincipal(w, r)
	if !ok {
		return
	}

	values := r.URL.Query()
	resumeLimit, ok := parseNativeBoundedInt(values, "resumeLimit", nativeHomeDefaultResumeLimit, 0, nativeHomeMaxSectionLimit)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_resume_limit", "resumeLimit must be an integer between 0 and 50.")
		return
	}
	nextUpLimit, ok := parseNativeBoundedInt(values, "nextUpLimit", nativeHomeDefaultNextUpLimit, 0, nativeHomeMaxSectionLimit)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_next_up_limit", "nextUpLimit must be an integer between 0 and 50.")
		return
	}
	latestLimit, ok := parseNativeBoundedInt(values, "latestLimit", nativeHomeDefaultLatestLimit, 0, nativeHomeMaxSectionLimit)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_latest_limit", "latestLimit must be an integer between 0 and 50.")
		return
	}
	parentID, ok := parseNativeParentID(values)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_parent_id", "parentId must be a valid library or folder identifier.")
		return
	}

	ctx := r.Context()
	userID := principal.User.ID
	subject := librarySubject(principal, userID)

	libraries, err := deps.listUserLibraries(ctx, subject)
	if err != nil {
		s.libraryError(w, r, err)
		return
	}
	var preferences identity.UserConfiguration
	if deps.userConfiguration != nil {
		preferences, err = deps.userConfiguration(ctx, r, userID)
		if err != nil {
			s.identityError(w, r, err)
			return
		}
	}

	visibleLibraries := filterAndOrderNativeViews(libraries, preferences)
	viewIDs := make([]string, 0, len(visibleLibraries))
	for _, entry := range visibleLibraries {
		viewIDs = append(viewIDs, entry.ID)
	}
	viewImages, err := fetchNativeImagesBatched(ctx, subject, viewIDs, deps.imagesForCollectionFolders)
	if err != nil {
		s.libraryError(w, r, err)
		return
	}
	views := make([]nativeCatalogViewDTO, 0, len(visibleLibraries))
	for _, entry := range visibleLibraries {
		primaryTag, backdropTag := extractNativePrimaryAndBackdropTags(viewImages[entry.ID])
		collectionType := entry.CollectionType
		if collectionType == "mixed" {
			collectionType = ""
		}
		views = append(views, nativeCatalogViewDTO{
			ID:               entry.ID,
			Name:             entry.Name,
			CollectionType:   collectionType,
			PrimaryImageTag:  primaryTag,
			BackdropImageTag: backdropTag,
		})
	}

	projection := nativeCompactCatalogProjection()
	var (
		resumeItems []library.Item
		nextUpItems []library.Item
		latestItems []library.Item
	)

	if resumeLimit > 0 {
		if items, handled := s.tryNativeHomeResumeCQRS(ctx, principal, userID, libraries, resumeLimit); handled {
			resumeItems = items
		} else {
			resumeRes, err := deps.queryResume(ctx, library.Query{
				UserID:                  userID,
				ApplicationCredentialID: subject.ApplicationCredentialID,
				Limit:                   resumeLimit,
				Projection:              projection,
			})
			if err != nil {
				s.libraryError(w, r, err)
				return
			}
			resumeItems = resumeRes.Items
		}
	}

	if nextUpLimit > 0 {
		if items, handled := s.tryNativeHomeNextUpCQRS(ctx, principal, userID, libraries, nextUpLimit); handled {
			nextUpItems = items
		} else {
			nextUpRes, err := deps.queryNextUp(ctx, library.NextUpQuery{
				UserID:                  userID,
				ApplicationCredentialID: subject.ApplicationCredentialID,
				Limit:                   nextUpLimit,
				Projection:              projection,
			})
			if err != nil {
				s.libraryError(w, r, err)
				return
			}
			nextUpItems = nextUpRes.Items
		}
	}

	if latestLimit > 0 {
		if items, handled := s.tryNativeHomeLatestCQRS(ctx, principal, userID, libraries, preferences, parentID, latestLimit); handled {
			latestItems = items
		} else {
			latestQuery := library.Query{
				UserID:                  userID,
				ApplicationCredentialID: subject.ApplicationCredentialID,
				ParentID:                parentID,
				Recursive:               true,
				SortBy:                  "DateCreated",
				SortOrder:               "Descending",
				Limit:                   latestLimit,
				IncludeItemTypes:        []string{"Movie", "Episode", "Audio", "Video"},
				Projection:              projection,
			}
			latestPrefs := library.LatestPreferences{}
			if !principal.IsApplicationKey() {
				if preferences.HidePlayedInLatest {
					unplayed := false
					latestQuery.IsPlayed = &unplayed
				}
				if parentID == "" {
					latestPrefs.ExcludedLibraryIDs = preferences.LatestItemsExcludes
				}
			}
			latestEntries, err := deps.queryLatest(ctx, latestQuery, true, latestPrefs)
			if err != nil {
				s.libraryError(w, r, err)
				return
			}
			latestItems = make([]library.Item, 0, len(latestEntries))
			for _, entry := range latestEntries {
				latestItems = append(latestItems, entry.Item)
			}
		}
	}

	itemIDs := collectUniqueNativeItemIDs(resumeItems, nextUpItems, latestItems)
	itemImages, err := fetchNativeImagesBatched(ctx, subject, itemIDs, deps.imagesForItems)
	if err != nil {
		s.libraryError(w, r, err)
		return
	}

	jsonResponse(w, http.StatusOK, nativeHomeResponse{
		ServerID: s.serverID,
		UserID:   userID,
		Views:    views,
		Resume:   buildNativeCatalogItems(resumeItems, itemImages),
		NextUp:   buildNativeCatalogItems(nextUpItems, itemImages),
		Latest:   buildNativeCatalogItems(latestItems, itemImages),
	})
}

func (s *Server) nativeCatalogSearch(w http.ResponseWriter, r *http.Request) {
	s.handleNativeCatalogSearch(w, r, s.defaultNativeCatalogDeps())
}

func (s *Server) handleNativeCatalogSearch(w http.ResponseWriter, r *http.Request, deps nativeCatalogDeps) {
	principal, ok := requireNativePrincipal(w, r)
	if !ok {
		return
	}

	values := r.URL.Query()
	rawQueries, present := values["q"]
	if !present || len(rawQueries) != 1 {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "q is required and must be a single non-empty search term.")
		return
	}
	searchTerm := strings.TrimSpace(rawQueries[0])
	if searchTerm == "" || strings.ContainsRune(searchTerm, '\x00') || utf8.RuneCountInString(searchTerm) > nativeSearchMaxQueryRunes {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "q must be a non-empty search term of at most 200 characters.")
		return
	}

	types, ok := parseNativeCatalogTypes(values)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_types", "types must be a comma-separated list of supported item types.")
		return
	}
	parentID, ok := parseNativeParentID(values)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_parent_id", "parentId must be a valid library or folder identifier.")
		return
	}
	limit, ok := parseNativeBoundedInt(values, "limit", nativeSearchDefaultLimit, 1, nativeSearchMaxLimit)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_limit", "limit must be an integer between 1 and 100.")
		return
	}
	offset, ok := parseNativeBoundedInt(values, "offset", 0, 0, nativeSearchMaxOffset)
	if !ok {
		apiError(w, r, http.StatusBadRequest, "invalid_offset", "offset must be an integer between 0 and 10000.")
		return
	}

	ctx := r.Context()
	userID := principal.User.ID
	subject := librarySubject(principal, userID)

	var preferences identity.UserConfiguration
	var err error
	if deps.userConfiguration != nil {
		preferences, err = deps.userConfiguration(ctx, r, userID)
		if err != nil {
			s.identityError(w, r, err)
			return
		}
	}

	if resp, handled, err := s.tryNativeCatalogSearchCQRS(ctx, principal, subject, preferences, searchTerm, types, parentID, limit, offset, deps); err != nil {
		s.libraryError(w, r, err)
		return
	} else if handled {
		jsonResponse(w, http.StatusOK, resp)
		return
	}

	query := library.Query{
		UserID:                  userID,
		ApplicationCredentialID: subject.ApplicationCredentialID,
		ParentID:                parentID,
		SearchTerm:              searchTerm,
		Recursive:               true,
		StartIndex:              offset,
		Limit:                   limit,
		IncludeItemTypes:        types,
		DisplayMissingEpisodes:  preferences.DisplayMissingEpisodes,
		Projection:              nativeCompactCatalogProjection(),
	}

	result, err := deps.queryItems(ctx, query)
	if err != nil {
		s.libraryError(w, r, err)
		return
	}

	itemIDs := collectUniqueNativeItemIDs(result.Items)
	itemImages, err := fetchNativeImagesBatched(ctx, subject, itemIDs, deps.imagesForItems)
	if err != nil {
		s.libraryError(w, r, err)
		return
	}

	jsonResponse(w, http.StatusOK, nativeCatalogSearchResponse{
		Query:      searchTerm,
		TotalCount: result.TotalRecordCount,
		Limit:      limit,
		Offset:     offset,
		Items:      buildNativeCatalogItems(result.Items, itemImages),
	})
}

func (s *Server) nativeCatalogItem(w http.ResponseWriter, r *http.Request) {
	s.handleNativeCatalogItem(w, r, s.defaultNativeCatalogDeps())
}

func (s *Server) handleNativeCatalogItem(w http.ResponseWriter, r *http.Request, deps nativeCatalogDeps) {
	principal, ok := requireNativePrincipal(w, r)
	if !ok {
		return
	}

	itemID := r.PathValue("itemId")
	if !isValidNativeTicketItemID(itemID) {
		apiError(w, r, http.StatusBadRequest, "invalid_item_id", "itemId must be a valid item identifier.")
		return
	}

	ctx := r.Context()
	userID := principal.User.ID
	subject := librarySubject(principal, userID)

	item, _, err := deps.getItemDetail(ctx, principal, subject, itemID, nativeDetailCatalogProjection())
	if err != nil {
		s.libraryError(w, r, err)
		return
	}

	var imageFetcher func(context.Context, library.Subject, []string) (map[string][]library.Image, error)
	if item.Type == "CollectionFolder" {
		imageFetcher = deps.imagesForCollectionFolders
	} else {
		imageFetcher = deps.imagesForItems
	}
	imagesByID, err := fetchNativeImagesBatched(ctx, subject, []string{item.ID}, imageFetcher)
	if err != nil {
		s.libraryError(w, r, err)
		return
	}

	jsonResponse(w, http.StatusOK, buildNativeCatalogItemDetail(item, imagesByID[item.ID]))
}

func cqrsPolicyEligible(principal identity.Principal) bool {
	if principal.IsApplicationKey() {
		return true
	}
	if len(principal.User.Policy) == 0 {
		return true
	}
	policy, err := identity.ParseRuntimePolicy(principal.User.Policy)
	if err != nil {
		return false
	}
	return len(policy.ExcludedSubFolders) == 0 &&
		policy.MaxParentalRating == nil &&
		len(policy.BlockUnratedItems) == 0 &&
		len(policy.BlockedTags) == 0 &&
		len(policy.IncludeTags) == 0
}

func cqrsSearchTypesEligible(types []string, hasCollections bool) bool {
	if len(types) == 0 {
		return !hasCollections
	}
	for _, kind := range types {
		switch kind {
		case "CollectionFolder", "Playlist", "BoxSet", "Trailer":
			return false
		}
	}
	return true
}

func (s *Server) tryNativeCatalogSearchCQRS(
	ctx context.Context,
	principal identity.Principal,
	subject library.Subject,
	preferences identity.UserConfiguration,
	searchTerm string,
	types []string,
	parentID string,
	limit int,
	offset int,
	deps nativeCatalogDeps,
) (nativeCatalogSearchResponse, bool, error) {
	if s.cqrs == nil {
		return nativeCatalogSearchResponse{}, false, nil
	}
	if !s.cqrs.Ready() {
		s.cqrs.recordFallback()
		return nativeCatalogSearchResponse{}, false, nil
	}
	if preferences.DisplayMissingEpisodes ||
		!cqrsPolicyEligible(principal) ||
		!cqrsSearchTypesEligible(types, s.cqrs.hasCollections.Load()) ||
		deps.listUserLibraries == nil {
		s.cqrs.recordFallback()
		return nativeCatalogSearchResponse{}, false, nil
	}

	libraries, err := deps.listUserLibraries(ctx, subject)
	if err != nil {
		return nativeCatalogSearchResponse{}, false, err
	}
	allowedLibIDs := make([]string, 0, len(libraries))
	for _, entry := range libraries {
		if entry.ID != "" {
			allowedLibIDs = append(allowedLibIDs, entry.ID)
		}
	}
	if len(allowedLibIDs) == 0 {
		s.cqrs.recordHit()
		return nativeCatalogSearchResponse{
			Query:      searchTerm,
			TotalCount: 0,
			Limit:      limit,
			Offset:     offset,
			Items:      []nativeCatalogItemDTO{},
		}, true, nil
	}

	res := s.cqrs.engine.Search(catalogindex.SearchQuery{
		UserID:            subject.UserID,
		Query:             searchTerm,
		AllowedLibraryIDs: allowedLibIDs,
		IncludeTypes:      types,
		ParentID:          parentID,
		Offset:            offset,
		Limit:             limit,
	})

	items := cqrsRecordsToLibraryItems(s.cqrs.engine, subject.UserID, res.Items, false)
	itemIDs := collectUniqueNativeItemIDs(items)
	itemImages, err := fetchNativeImagesBatched(ctx, subject, itemIDs, deps.imagesForItems)
	if err != nil {
		return nativeCatalogSearchResponse{}, false, err
	}

	s.cqrs.recordHit()
	return nativeCatalogSearchResponse{
		Query:      searchTerm,
		TotalCount: res.TotalCount,
		Limit:      limit,
		Offset:     offset,
		Items:      buildNativeCatalogItems(items, itemImages),
	}, true, nil
}

func (s *Server) tryNativeHomeResumeCQRS(
	ctx context.Context,
	principal identity.Principal,
	userID string,
	libraries []library.Library,
	limit int,
) ([]library.Item, bool) {
	if s.cqrs == nil {
		return nil, false
	}
	if !s.cqrs.Ready() {
		s.cqrs.recordFallback()
		return nil, false
	}
	if principal.IsApplicationKey() || !cqrsPolicyEligible(principal) {
		s.cqrs.recordFallback()
		return nil, false
	}
	if !s.cqrs.EnsureUserSeeded(ctx, userID) {
		s.cqrs.recordFallback()
		return nil, false
	}

	allowedLibIDs := cqrsAllowedLibraryIDs(libraries, nil)
	if len(allowedLibIDs) == 0 {
		s.cqrs.recordHit()
		return []library.Item{}, true
	}

	rawEntries := s.cqrs.engine.Resume(catalogindex.ResumeQuery{
		UserID:            userID,
		AllowedLibraryIDs: allowedLibIDs,
		Limit:             0,
	})
	filtered := cqrsFilterResumeEntries(s.cqrs, userID, rawEntries)
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}
	items := cqrsResumeEntriesToLibraryItems(s.cqrs, userID, filtered)
	s.cqrs.recordHit()
	return items, true
}

func (s *Server) tryNativeHomeNextUpCQRS(
	ctx context.Context,
	principal identity.Principal,
	userID string,
	libraries []library.Library,
	limit int,
) ([]library.Item, bool) {
	if s.cqrs == nil {
		return nil, false
	}
	if !s.cqrs.Ready() {
		s.cqrs.recordFallback()
		return nil, false
	}
	if principal.IsApplicationKey() || !cqrsPolicyEligible(principal) || s.cqrs.hasCustomDisplayOrders.Load() {
		s.cqrs.recordFallback()
		return nil, false
	}
	if !s.cqrs.EnsureUserSeeded(ctx, userID) {
		s.cqrs.recordFallback()
		return nil, false
	}

	allowedLibIDs := cqrsAllowedLibraryIDs(libraries, nil)
	if len(allowedLibIDs) == 0 {
		s.cqrs.recordHit()
		return []library.Item{}, true
	}

	records := s.cqrs.engine.NextUp(catalogindex.NextUpQuery{
		UserID:            userID,
		AllowedLibraryIDs: allowedLibIDs,
		Limit:             limit,
	})
	items := cqrsRecordsToLibraryItemsWithRuntime(s.cqrs, userID, records, false, true)
	s.cqrs.recordHit()
	return items, true
}

func (s *Server) tryNativeHomeLatestCQRS(
	ctx context.Context,
	principal identity.Principal,
	userID string,
	libraries []library.Library,
	preferences identity.UserConfiguration,
	parentID string,
	limit int,
) ([]library.Item, bool) {
	if s.cqrs == nil {
		return nil, false
	}
	if !s.cqrs.Ready() {
		s.cqrs.recordFallback()
		return nil, false
	}
	if !cqrsPolicyEligible(principal) {
		s.cqrs.recordFallback()
		return nil, false
	}
	excludePlayed := !principal.IsApplicationKey() && preferences.HidePlayedInLatest
	if excludePlayed {
		if !s.cqrs.EnsureUserSeeded(ctx, userID) {
			s.cqrs.recordFallback()
			return nil, false
		}
	} else if !principal.IsApplicationKey() && s.cqrs.canSeedUser() {
		s.cqrs.EnsureUserSeeded(ctx, userID)
	}

	excluded := make(map[string]struct{})
	if parentID == "" && !principal.IsApplicationKey() {
		for _, id := range preferences.LatestItemsExcludes {
			excluded[id] = struct{}{}
		}
	}

	allowedLibIDs := make([]string, 0, len(libraries))
	parentIsAllowedLibrary := false
	for _, entry := range libraries {
		if entry.ID == "" {
			continue
		}
		if entry.ID == parentID {
			parentIsAllowedLibrary = true
		}
		if _, skip := excluded[entry.ID]; skip {
			continue
		}
		allowedLibIDs = append(allowedLibIDs, entry.ID)
	}
	if parentID != "" && !parentIsAllowedLibrary {
		s.cqrs.recordFallback()
		return nil, false
	}
	if len(allowedLibIDs) == 0 {
		s.cqrs.recordHit()
		return []library.Item{}, true
	}

	records := s.cqrs.engine.Latest(catalogindex.LatestQuery{
		UserID:            userID,
		AllowedLibraryIDs: allowedLibIDs,
		LibraryID:         parentID,
		IncludeTypes:      []string{"Movie", "Episode", "Audio", "Video"},
		ExcludePlayed:     excludePlayed,
		GroupBySeries:     true,
		Limit:             limit,
	})
	items := cqrsRecordsToLibraryItemsWithRuntime(s.cqrs, userID, records, true, s.cqrs.engine.HasTrackedUser(userID))
	s.cqrs.recordHit()
	return items, true
}

func cqrsRecordsToLibraryItems(engine *catalogindex.Engine, userID string, records []catalogindex.ItemRecord, includeUnplayedCounts bool) []library.Item {
	items := make([]library.Item, 0, len(records))
	var containerIDs []string
	trackUnplayed := includeUnplayedCounts && engine != nil && userID != "" && engine.HasTrackedUser(userID)
	if trackUnplayed {
		for _, rec := range records {
			if rec.IsFolder {
				containerIDs = append(containerIDs, rec.ID)
			}
		}
	}
	var unplayedByID map[string]int
	if len(containerIDs) > 0 {
		unplayedByID = engine.UnplayedCounts(userID, containerIDs)
	}
	for _, rec := range records {
		item := library.Item{
			ID:                rec.ID,
			ParentID:          rec.ParentID,
			LibraryID:         rec.LibraryID,
			Name:              rec.Name,
			Type:              rec.Type,
			IsFolder:          rec.IsFolder,
			CanPlay:           rec.Playable,
			IndexNumber:       rec.EpisodeNumber,
			ParentIndexNumber: rec.SeasonNumber,
		}
		if rec.PremiereYear > 0 {
			y := rec.PremiereYear
			item.Metadata = &metadata.Metadata{
				OriginalTitle:  rec.OriginalTitle,
				ProductionYear: &y,
			}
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
		if unplayedByID != nil {
			if count, ok := unplayedByID[rec.ID]; ok {
				c := count
				item.UserData = &library.UserData{UnplayedItemCount: &c}
			}
		}
		items = append(items, item)
	}
	return items
}

func requireNativePrincipal(w http.ResponseWriter, r *http.Request) (identity.Principal, bool) {
	principal, ok := r.Context().Value(principalKey).(identity.Principal)
	if !ok || strings.TrimSpace(principal.SessionID) == "" {
		embyTextError(w, r, http.StatusUnauthorized, embyInvalidTokenMessage)
		return identity.Principal{}, false
	}
	return principal, true
}

func parseNativeBoundedInt(values url.Values, name string, defaultVal, minVal, maxVal int) (int, bool) {
	entries, present := values[name]
	if !present {
		return defaultVal, true
	}
	if len(entries) != 1 || entries[0] == "" {
		return 0, false
	}
	val, err := strconv.Atoi(entries[0])
	if err != nil || val < minVal || val > maxVal {
		return 0, false
	}
	return val, true
}

func parseNativeParentID(values url.Values) (string, bool) {
	entries, present := values["parentId"]
	if !present {
		return "", true
	}
	if len(entries) != 1 {
		return "", false
	}
	raw := entries[0]
	if raw == "" || raw == virtualRootID() {
		return "", true
	}
	if !isValidNativeTicketItemID(raw) {
		return "", false
	}
	return raw, true
}

func parseNativeCatalogTypes(values url.Values) ([]string, bool) {
	entries, present := values["types"]
	if !present {
		return nil, true
	}
	if len(entries) > nativeSearchMaxTypes {
		return nil, false
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		for _, part := range strings.Split(entry, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				return nil, false
			}
			canonical, ok := nativeCatalogSupportedItemTypes[strings.ToLower(trimmed)]
			if !ok {
				return nil, false
			}
			if _, dup := seen[canonical]; !dup {
				seen[canonical] = struct{}{}
				out = append(out, canonical)
				if len(out) > nativeSearchMaxTypes {
					return nil, false
				}
			}
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func filterAndOrderNativeViews(libraries []library.Library, preferences identity.UserConfiguration) []library.Library {
	excluded := make(map[string]bool, len(preferences.MyMediaExcludes))
	for _, id := range preferences.MyMediaExcludes {
		excluded[id] = true
	}
	visible := make([]library.Library, 0, len(libraries))
	for _, entry := range libraries {
		if !excluded[entry.ID] {
			visible = append(visible, entry)
		}
	}
	ranks := make(map[string]int, len(preferences.OrderedViews))
	for idx, id := range preferences.OrderedViews {
		if _, exists := ranks[id]; !exists {
			ranks[id] = idx
		}
	}
	rank := func(id string) int {
		if pos, ok := ranks[id]; ok {
			return pos
		}
		return len(preferences.OrderedViews)
	}
	sort.SliceStable(visible, func(i, j int) bool {
		return rank(visible[i].ID) < rank(visible[j].ID)
	})
	return visible
}

func collectUniqueNativeItemIDs(groups ...[]library.Item) []string {
	total := 0
	for _, group := range groups {
		total += len(group)
	}
	seen := make(map[string]struct{}, total)
	ids := make([]string, 0, total)
	for _, group := range groups {
		for _, item := range group {
			if item.ID == "" {
				continue
			}
			if _, ok := seen[item.ID]; !ok {
				seen[item.ID] = struct{}{}
				ids = append(ids, item.ID)
			}
		}
	}
	return ids
}

func fetchNativeImagesBatched(
	ctx context.Context,
	subject library.Subject,
	ids []string,
	fetcher func(context.Context, library.Subject, []string) (map[string][]library.Image, error),
) (map[string][]library.Image, error) {
	result := make(map[string][]library.Image, len(ids))
	if len(ids) == 0 || fetcher == nil {
		return result, nil
	}
	for start := 0; start < len(ids); start += nativeCatalogImageBatchSize {
		end := min(start+nativeCatalogImageBatchSize, len(ids))
		batch, err := fetcher(ctx, subject, ids[start:end])
		if err != nil {
			return nil, err
		}
		for id, images := range batch {
			result[id] = images
		}
	}
	return result, nil
}

func extractNativePrimaryAndBackdropTags(images []library.Image) (string, string) {
	var primaryTag, backdropTag string
	for _, img := range images {
		if img.Tag == "" {
			continue
		}
		if img.ImageType == "Primary" && primaryTag == "" {
			primaryTag = img.Tag
		} else if img.ImageType == "Backdrop" && backdropTag == "" {
			backdropTag = img.Tag
		}
		if primaryTag != "" && backdropTag != "" {
			break
		}
	}
	return primaryTag, backdropTag
}

func buildNativeCatalogArtwork(images []library.Image) nativeCatalogArtworkDTO {
	artwork := nativeCatalogArtworkDTO{}
	for _, img := range images {
		if img.Tag == "" {
			continue
		}
		switch img.ImageType {
		case "Primary":
			if artwork.PrimaryTag == "" {
				artwork.PrimaryTag = img.Tag
			}
		case "Backdrop":
			artwork.BackdropTags = append(artwork.BackdropTags, img.Tag)
		case "Thumb":
			if artwork.ThumbTag == "" {
				artwork.ThumbTag = img.Tag
			}
		case "Logo":
			if artwork.LogoTag == "" {
				artwork.LogoTag = img.Tag
			}
		case "Banner":
			if artwork.BannerTag == "" {
				artwork.BannerTag = img.Tag
			}
		}
	}
	return artwork
}

func buildNativeUserDataDTO(ud *library.UserData) *nativeCatalogUserDataDTO {
	if ud == nil {
		return nil
	}
	dto := &nativeCatalogUserDataDTO{
		Played:                ud.Played,
		IsFavorite:            ud.IsFavorite,
		PlaybackPositionTicks: ud.PlaybackPositionTicks,
	}
	if ud.UnplayedItemCount != nil {
		count := *ud.UnplayedItemCount
		dto.UnplayedItemCount = &count
	}
	return dto
}

func buildNativeCatalogItems(items []library.Item, imagesByID map[string][]library.Image) []nativeCatalogItemDTO {
	out := make([]nativeCatalogItemDTO, 0, len(items))
	for _, item := range items {
		out = append(out, buildNativeCatalogItem(item, imagesByID[item.ID]))
	}
	return out
}

func buildNativeCatalogItem(item library.Item, images []library.Image) nativeCatalogItemDTO {
	primaryTag, backdropTag := extractNativePrimaryAndBackdropTags(images)
	dto := nativeCatalogItemDTO{
		ID:               item.ID,
		Name:             item.Name,
		Type:             item.Type,
		PrimaryImageTag:  primaryTag,
		BackdropImageTag: backdropTag,
		UserData:         buildNativeUserDataDTO(item.UserData),
	}
	if item.Series != nil {
		dto.SeriesID = item.Series.ID
		dto.SeriesName = item.Series.Name
	}
	if item.Season != nil {
		dto.SeasonName = item.Season.Name
	}
	if item.Type == "Season" || item.Type == "Episode" || item.Type == "Audio" {
		idx := item.IndexNumber
		dto.IndexNumber = &idx
	}
	if item.Type == "Episode" || item.Type == "Audio" {
		parentIdx := item.ParentIndexNumber
		dto.ParentIndexNumber = &parentIdx
	}
	if item.Metadata != nil && item.Metadata.ProductionYear != nil {
		year := *item.Metadata.ProductionYear
		dto.ProductionYear = &year
	}
	if item.Media != nil && item.Media.DurationTicks > 0 {
		dto.RunTimeTicks = item.Media.DurationTicks
	}
	return dto
}

func buildNativeCatalogMediaSummary(item library.Item) *nativeCatalogMediaSummaryDTO {
	if item.Media == nil {
		return nil
	}
	info := item.Media
	summary := &nativeCatalogMediaSummaryDTO{
		Container:    media.CanonicalContainer(*info, item.Path),
		RunTimeTicks: info.DurationTicks,
		Bitrate:      info.Bitrate,
		Size:         info.Size,
	}
	hasPrimaryVideo := false
	hasPrimaryAudio := false
	for _, stream := range info.Streams {
		switch strings.ToLower(stream.CodecType) {
		case "video":
			if !hasPrimaryVideo {
				hasPrimaryVideo = true
				summary.VideoCodec = stream.Codec
				summary.Width = stream.Width
				summary.Height = stream.Height
				if stream.VideoRangeKnown && stream.VideoRange != "" {
					summary.VideoRange = stream.VideoRange
				}
			}
		case "audio":
			summary.AudioStreamCount++
			if !hasPrimaryAudio {
				hasPrimaryAudio = true
				summary.AudioCodec = stream.Codec
				summary.AudioChannels = stream.Channels
			}
		case "subtitle":
			summary.SubtitleStreamCount++
		}
	}
	return summary
}

func buildNativeCatalogItemDetail(item library.Item, images []library.Image) nativeCatalogItemDetailDTO {
	artwork := buildNativeCatalogArtwork(images)
	backdropTag := ""
	if len(artwork.BackdropTags) > 0 {
		backdropTag = artwork.BackdropTags[0]
	}

	var metaGenres []string
	var originalTitle, officialRating string
	var productionYear *int
	var premiereDate *time.Time
	var communityRating *float64
	if item.Metadata != nil {
		metaGenres = item.Metadata.Genres
		originalTitle = item.Metadata.OriginalTitle
		officialRating = item.Metadata.OfficialRating
		if item.Metadata.ProductionYear != nil {
			y := *item.Metadata.ProductionYear
			productionYear = &y
		}
		if item.Metadata.PremiereDate != nil {
			t := item.Metadata.PremiereDate.UTC()
			premiereDate = &t
		}
		if item.Metadata.CommunityRating != nil {
			r := *item.Metadata.CommunityRating
			communityRating = &r
		}
	}
	genreRefs := localMetadataRefs(metaGenres, item.Entities.Genres)
	genres := make([]string, 0, len(genreRefs))
	for _, ref := range genreRefs {
		if ref.Name != "" {
			genres = append(genres, ref.Name)
		}
	}

	dto := nativeCatalogItemDetailDTO{
		ID:               item.ID,
		ParentID:         item.ParentID,
		LibraryID:        item.LibraryID,
		Name:             item.Name,
		OriginalTitle:    originalTitle,
		Type:             item.Type,
		IsFolder:         item.IsFolder,
		CanPlay:          item.CanPlay,
		Overview:         item.Overview,
		ProductionYear:   productionYear,
		PremiereDate:     premiereDate,
		OfficialRating:   officialRating,
		CommunityRating:  communityRating,
		Genres:           genres,
		PrimaryImageTag:  artwork.PrimaryTag,
		BackdropImageTag: backdropTag,
		Artwork:          artwork,
		UserData:         buildNativeUserDataDTO(item.UserData),
		Media:            buildNativeCatalogMediaSummary(item),
	}
	if item.Series != nil {
		dto.SeriesID = item.Series.ID
		dto.SeriesName = item.Series.Name
	}
	if item.Season != nil {
		dto.SeasonID = item.Season.ID
		dto.SeasonName = item.Season.Name
	}
	if item.Type == "Season" || item.Type == "Episode" || item.Type == "Audio" {
		idx := item.IndexNumber
		dto.IndexNumber = &idx
	}
	if item.Type == "Episode" || item.Type == "Audio" {
		parentIdx := item.ParentIndexNumber
		dto.ParentIndexNumber = &parentIdx
	}
	if item.Media != nil && item.Media.DurationTicks > 0 {
		dto.RunTimeTicks = item.Media.DurationTicks
	}
	return dto
}
