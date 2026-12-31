package apiv1

import (
	"net/http"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/mediaplane"
)

// BuildContractRegistry returns the unified code-first contract registry for
// both Native API v1 (/api/v1/*) and MediaPlane v1 (/media/v1/*), used to emit
// docs/api/v1-openapi.json and web/shared/generated/v1Types.ts.
func BuildContractRegistry() *httpedge.Registry {
	return (&Handler{}).buildRegistry(true)
}

func (h *Handler) buildRegistry(includeMediaPlane bool) *httpedge.Registry {
	reg := httpedge.NewRegistry(httpedge.APIInfo{
		Title:       "Goby Native API & MediaPlane v1",
		Version:     "1.0.0",
		Description: "Protocol-neutral native HTTP/JSON API (/api/v1) and stateless signed MediaPlane delivery (/media/v1).",
	})
	reg.SetAuthenticator(httpedge.Authenticator{
		Identity:       h.identity,
		TrustedProxies: h.trustedProxiesRaw,
	})
	reg.SetErrorMapper(mapV1Error)
	reg.SetAuditor(h.auditor)

	// Canonical schema name overrides & enum declarations matching v1Types.ts.
	reg.RenameType(catalog.HomeResult{}, "HomeResponse")
	reg.RenameType(playback.ClientCapability{}, "PlaybackClientCapability")
	reg.RenameType(CreatePlaybackSessionRequest{}, "PlaybackSessionRequest")
	reg.RenameType(AudioTrackDTO{}, "PlaybackAudioTrack")
	reg.RenameType(SubtitleTrackDTO{}, "PlaybackSubtitleTrack")
	reg.RenameType(MarkerDTO{}, "PlaybackMarker")
	reg.RenameType(CollectionEntryResponse{}, "CollectionEntry")
	reg.RenameType(collections.Share{}, "CollectionShare")
	reg.RenameType(CollectionDetailResponse{}, "CollectionDetail")
	reg.RenameType(collections.CreateInput{}, "CollectionCreateRequest")
	reg.RenameType(collections.UpdateInput{}, "CollectionUpdateRequest")
	reg.RenameType(collectionItemsRequest{}, "CollectionItemsRequest")
	reg.RenameType(collectionShareRequest{}, "CollectionShareRequest")

	reg.RegisterEnum(identity.Role(""), "", "admin", "user")
	reg.RegisterEnum(catalog.ItemKind(""), "ItemKind", "movie", "series", "season", "episode", "album", "track", "other")
	reg.RegisterEnum(catalog.LibraryKind(""), "LibraryKind", "movie", "tv", "music", "mixed")
	reg.RegisterEnum(catalog.OrderingScheme(""), "OrderingScheme", "aired", "dvd", "absolute", "custom")
	reg.RegisterEnum(catalog.SortField(""), "SortField", "sort_title", "added_at", "premiere_date", "community_rating")
	reg.RegisterEnum(catalog.VideoRange(""), "VideoRange", "hdr", "hlg", "dv")
	reg.RegisterEnum(playback.DeliveryTier(""), "DeliveryTier", "direct_play", "cmaf_remux", "demuxed_hybrid", "window_transcode")
	reg.RegisterEnum(playback.SubtitleDelivery(""), "SubtitleDelivery", "none", "external", "burn_in")
	reg.RegisterEnum(collections.Kind(""), "CollectionKind", "boxset", "playlist")
	reg.RegisterEnum(collections.Visibility(""), "CollectionVisibility", "private", "shared", "public")
	reg.RegisterEnum(PlaybackSelection(""), "", "auto", "version", "asset")
	reg.RegisterEnum(PlaybackStopReason(""), "", "normal", "completed", "error", "aborted", "superseded")
	reg.RegisterEnum(RealtimeEventType(""), "", "connected", "catalog_changed", "playstate_changed", "session_revoked", "live_sessions_changed", "jobs_changed")
	reg.RegisterEnum(ManualMarkerKind(""), "", "intro", "credits", "recap")

	reg.RegisterFieldOverride(identity.User{}, "max_parental_rating", httpedge.FieldOverride{Nullable: true})
	reg.RegisterFieldOverride(identity.User{}, "auth_gen", httpedge.FieldOverride{Optional: true})
	reg.RegisterFieldOverride(catalog.ItemSummary{}, "added_at_unix", httpedge.FieldOverride{Optional: true})
	reg.RegisterFieldOverride(CapabilitiesResponse{}, "parallel_limit", httpedge.FieldOverride{Optional: true, Description: "Maximum concurrent video downloads per playback (1–4)."})
	reg.RegisterFieldOverride(PlaybackSessionResponse{}, "parallel_limit", httpedge.FieldOverride{Optional: true, Description: "Authoritative upper bound on video concurrency for this viewing."})
	reg.RegisterSchema(RealtimeEvent{})

	idParam := func(name string) httpedge.ParamSpec {
		return httpedge.ParamSpec{Name: name, Type: "integer", Format: "int64", Required: true}
	}

	// Auth (native Authorization: Bearer <token>)
	httpedge.HandleJSON(reg, httpedge.OpMeta{
		OperationID:        "loginNative",
		Method:             http.MethodPost,
		Path:               "/api/v1/auth/login",
		Summary:            "Authenticate user and issue a protocol-neutral Bearer token",
		Tags:               []string{"Auth"},
		Auth:                   httpedge.AuthPublic,
		DecodeErrorMessage:     "invalid login payload",
		RequestBody:            LoginRequest{},
		RequireJSONContentType: true,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: LoginResponse{}},
			{Status: http.StatusUnauthorized, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusUnsupportedMediaType, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleLogin)

	httpedge.HandleJSON(reg, httpedge.OpMeta{
		OperationID:            "beginPasskeyLogin",
		Method:                 http.MethodPost,
		Path:                   "/api/v1/auth/passkeys/login/begin",
		Summary:                "Start a passwordless WebAuthn Passkey login ceremony",
		Tags:                   []string{"Auth"},
		Auth:                   httpedge.AuthPublic,
		DecodeErrorMessage:     "invalid passkey login begin payload",
		RequestBody:            BeginPasskeyLoginRequest{},
		RequireJSONContentType: true,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: PasskeyChallengeResponse{}},
			{Status: http.StatusUnsupportedMediaType, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleBeginPasskeyLogin)

	httpedge.HandleJSON(reg, httpedge.OpMeta{
		OperationID:            "finishPasskeyLogin",
		Method:                 http.MethodPost,
		Path:                   "/api/v1/auth/passkeys/login/finish",
		Summary:                "Verify a WebAuthn Passkey assertion and issue a native session",
		Tags:                   []string{"Auth"},
		Auth:                   httpedge.AuthPublic,
		DecodeErrorMessage:     "invalid passkey login payload",
		RequestBody:            FinishPasskeyLoginRequest{},
		RequireJSONContentType: true,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: LoginResponse{}},
			{Status: http.StatusUnauthorized, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusUnsupportedMediaType, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleFinishPasskeyLogin)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listOwnPasskeys",
		Method:      http.MethodGet,
		Path:        "/api/v1/auth/me/passkeys",
		Summary:     "List WebAuthn Passkeys bound to the authenticated user",
		Tags:        []string{"Auth"},
		Auth:        httpedge.AuthBearer,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: PasskeysResponse{}}},
	}, h.handleListOwnPasskeys)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:            "beginPasskeyRegistration",
		Method:                 http.MethodPost,
		Path:                   "/api/v1/auth/me/passkeys/register/begin",
		Summary:                "Start a WebAuthn Passkey registration ceremony for the authenticated user",
		Tags:                   []string{"Auth"},
		Auth:                   httpedge.AuthBearer,
		DecodeErrorMessage:     "invalid passkey registration begin payload",
		RequestBody:            BeginPasskeyRegistrationRequest{},
		RequestBodyOptional:    true,
		RequireJSONContentType: true,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: PasskeyChallengeResponse{}},
			{Status: http.StatusUnsupportedMediaType, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleBeginPasskeyRegistration)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:            "finishPasskeyRegistration",
		Method:                 http.MethodPost,
		Path:                   "/api/v1/auth/me/passkeys/register/finish",
		Summary:                "Verify and persist a newly bound WebAuthn Passkey",
		Tags:                   []string{"Auth"},
		Auth:                   httpedge.AuthBearer,
		DecodeErrorMessage:     "invalid passkey registration payload",
		RequestBody:            FinishPasskeyRegistrationRequest{},
		RequireJSONContentType: true,
		SuccessStatus:          http.StatusCreated,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusCreated, Body: identity.PasskeySummary{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusConflict, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusUnsupportedMediaType, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleFinishPasskeyRegistration)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:   "deleteOwnPasskey",
		Method:        http.MethodDelete,
		Path:          "/api/v1/auth/me/passkeys/{passkeyId}",
		Summary:       "Remove a bound WebAuthn Passkey owned by the authenticated user",
		Tags:          []string{"Auth"},
		Auth:          httpedge.AuthBearer,
		PathParams:    []httpedge.ParamSpec{idParam("passkeyId")},
		SuccessStatus: http.StatusNoContent,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusNoContent},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleDeleteOwnPasskey)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:   "logoutNative",
		Method:        http.MethodPost,
		Path:          "/api/v1/auth/logout",
		Summary:       "Revoke current session and broadcast immediate cross-node ticket invalidation",
		Tags:          []string{"Auth"},
		Auth:          httpedge.AuthBearer,
		SuccessStatus: http.StatusNoContent,
		Responses:     []httpedge.ResponseSpec{{Status: http.StatusNoContent}},
	}, h.handleLogout)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getCurrentUser",
		Method:      http.MethodGet,
		Path:        "/api/v1/auth/me",
		Summary:     "Return authenticated principal and normalized RBAC policy",
		Tags:        []string{"Auth"},
		Auth:        httpedge.AuthBearer,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: MeResponse{}}},
	}, h.handleMe)

	h.registerViewingStatsRoutes(reg)
	h.registerRecentViewingRoutes(reg)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:        "changeOwnPassword",
		Method:             http.MethodPost,
		Path:               "/api/v1/auth/me/password",
		Summary:            "Verify current password, rotate user password, revoke prior sessions, and issue a fresh replacement session",
		Tags:               []string{"Auth"},
		Auth:               httpedge.AuthBearer,
		DecodeErrorMessage: "invalid password payload",
		RequestBody:        ChangePasswordRequest{},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: LoginResponse{}},
			{Status: http.StatusUnauthorized, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleChangeOwnPassword)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:        "updateOwnPreferences",
		Method:             http.MethodPatch,
		Path:               "/api/v1/auth/me/preferences",
		Summary:            "Merge user playback and subtitle UI preferences into users.ui_prefs",
		Tags:               []string{"Auth"},
		Auth:               httpedge.AuthBearer,
		DecodeErrorMessage: "invalid preferences payload",
		RequestBody:        UpdatePreferencesRequest{},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: MeResponse{}},
		},
	}, h.handleUpdateOwnPreferences)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listOwnSessions",
		Method:      http.MethodGet,
		Path:        "/api/v1/auth/me/sessions",
		Summary:     "List all active, unexpired login sessions belonging to the authenticated user",
		Tags:        []string{"Auth"},
		Auth:        httpedge.AuthBearer,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: UserSessionsResponse{}}},
	}, h.handleListOwnSessions)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:   "revokeOwnSession",
		Method:        http.MethodDelete,
		Path:          "/api/v1/auth/me/sessions/{sessionId}",
		Summary:       "Revoke one active login session owned by the authenticated user and push session_revoked over SSE",
		Tags:          []string{"Auth"},
		Auth:          httpedge.AuthBearer,
		PathParams:    []httpedge.ParamSpec{idParam("sessionId")},
		SuccessStatus: http.StatusNoContent,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusNoContent},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleRevokeOwnSession)

	// Realtime SSE state synchronization
	reg.HandleAuthed(httpedge.OpMeta{
		OperationID:    "subscribeRealtimeEvents",
		Method:         http.MethodGet,
		Path:           "/api/v1/events",
		Summary:        "Server-Sent Events (text/event-stream) feed for RBAC-filtered catalog, playstate, and session revocation events",
		Tags:           []string{"Events"},
		Auth:           httpedge.AuthBearer,
		AuthQueryParam: "access_token",
		QueryParams:    []httpedge.ParamSpec{{Name: "access_token", Type: "string"}},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: httpedge.BinaryBody{}, ContentType: "text/event-stream"},
			{Status: http.StatusUnauthorized, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleEvents)

	// Catalog & Search
	h.registerCatalogBrowseRoute(reg)
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getHome",
		Method:      http.MethodGet,
		Path:        "/api/v1/home",
		Summary:     "Aggregated Home views (Views, Resume, NextUp, Latest) served from sharded CQRS index",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		QueryParams: []httpedge.ParamSpec{{Name: "limit", Type: "integer"}},
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: catalog.HomeResult{}}},
	}, h.handleHome)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "browseLibrary",
		Method:      http.MethodGet,
		Path:        "/api/v1/libraries/{libraryId}/items",
		Summary:     "Browse and multi-facet filter a single library grid sorted by sort_title, added_at, premiere_date, or community_rating",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("libraryId")},
		QueryParams: []httpedge.ParamSpec{
			{Name: "kind", EnumTypeName: "ItemKind"},
			{Name: "sort_by", EnumTypeName: "SortField"},
			{Name: "desc", Type: "boolean"},
			{Name: "offset", Type: "integer"},
			{Name: "limit", Type: "integer"},
			{Name: "cursor", Type: "string"},
			{Name: "after_sort_key", Type: "string"},
			{Name: "after_id", Type: "integer", Format: "int64"},
			{Name: "skip_total", Type: "boolean"},
			{Name: "genre", Type: "string", MultiValue: true},
			{Name: "tag", Type: "string", MultiValue: true},
			{Name: "year", Type: "integer", MultiValue: true},
			{Name: "year_min", Type: "integer"},
			{Name: "year_max", Type: "integer"},
			{Name: "codec", Type: "string"},
			{Name: "min_height", Type: "integer"},
			{Name: "max_height", Type: "integer"},
			{Name: "video_range", EnumTypeName: "VideoRange"},
			{Name: "watched", Type: "boolean"},
			{Name: "favorite", Type: "boolean"},
			{Name: "starts_with", Type: "string"},
			{Name: "pinyin", Type: "boolean"},
			{Name: "start_letter", Type: "string"},
		},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: ItemPageResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleLibraryItems)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listSeriesSeasons",
		Method:      http.MethodGet,
		Path:        "/api/v1/series/{seriesId}/seasons",
		Summary:     "List seasons of a series with O(1) Euler-Tour unplayed counts",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("seriesId")},
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: ItemListResponse{}}},
	}, h.handleSeriesSeasons)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listSeriesEpisodes",
		Method:      http.MethodGet,
		Path:        "/api/v1/series/{seriesId}/episodes",
		Summary:     "List episodes of a series (optionally filtered by season_id)",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("seriesId")},
		QueryParams: []httpedge.ParamSpec{{Name: "season_id", Type: "integer", Format: "int64"}},
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: ItemListResponse{}}},
	}, h.handleSeriesEpisodes)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getItemDetail",
		Method:      http.MethodGet,
		Path:        "/api/v1/items/{itemId}",
		Summary:     "Hydrate full ItemDetail including metadata, multi-version assets, streams, and markers",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("itemId")},
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: catalog.ItemDetail{}}},
	}, h.handleGetItem)

	h.registerRecommendationsRoutes(reg, idParam)
	h.registerMediaTimelineRoutes(reg, idParam)
	h.registerThemePreviewRoute(reg, idParam)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getItemDownloadUrl",
		Method:      http.MethodGet,
		Path:        "/api/v1/items/{itemId}/download",
		Summary:     "Mint short-lived signed original file URLs for attachment download and external playback by users with allow_download enabled",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("itemId")},
		QueryParams: []httpedge.ParamSpec{
			{Name: "asset_id", Type: "integer", Format: "int64"},
			{Name: "version_id", Type: "integer", Format: "int64"},
		},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: ItemDownloadResponse{}},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleItemDownload)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "upsertManualMarker",
		Method:             http.MethodPut,
		Path:               "/api/v1/items/{itemId}/markers",
		Summary:            "Admin-only upsert of a manual intro/credits/recap marker (source=manual, never overwritten by auto-detect)",
		Tags:               []string{"Catalog"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "item.marker_upsert",
		DecodeErrorMessage: "invalid marker payload",
		PathParams:         []httpedge.ParamSpec{idParam("itemId")},
		RequestBody:        UpsertMarkerRequest{},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: catalog.MediaMarker{}},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleUpsertMarker)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID: "deleteManualMarker",
		Method:      http.MethodDelete,
		Path:        "/api/v1/items/{itemId}/markers/{kind}",
		Summary:     "Admin-only deletion of intro/credits/recap markers for an item asset",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthAdmin,
		AuditAction: "item.marker_delete",
		PathParams: []httpedge.ParamSpec{
			idParam("itemId"),
			{Name: "kind", Type: "string", Enum: []string{"intro", "credits", "recap"}, Required: true},
		},
		QueryParams:   []httpedge.ParamSpec{{Name: "asset_id", Type: "integer", Format: "int64"}},
		SuccessStatus: http.StatusNoContent,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusNoContent},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleDeleteMarker)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "uploadExternalSubtitle",
		Method:             http.MethodPost,
		Path:               "/api/v1/items/{itemId}/subtitles",
		Summary:            "Admin-only upload of an external subtitle file (.srt, .vtt, .ass, .ssa, .sup/.pgs) stored in CAS blobs",
		Tags:               []string{"Catalog"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "item.subtitle_upload",
		DecodeErrorMessage: "invalid subtitle upload JSON payload",
		MaxBodyBytes:       maxSubtitleRequestBytes,
		PathParams:         []httpedge.ParamSpec{idParam("itemId")},
		RequestBody:        UploadExternalSubtitleRequest{},
		SuccessStatus:      http.StatusCreated,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusCreated, Body: catalog.MediaStream{}},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleUploadExternalSubtitle)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "searchCatalog",
		Method:      http.MethodGet,
		Path:        "/api/v1/search",
		Summary:     "EN + CJK N-gram catalog search across authorized library shards",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		QueryParams: []httpedge.ParamSpec{
			{Name: "q", Type: "string", Required: true},
			{Name: "limit", Type: "integer"},
			{Name: "kinds", Type: "array", ItemsEnumTypeName: "ItemKind"},
		},
		Responses: []httpedge.ResponseSpec{{Status: http.StatusOK, Body: ItemListResponse{}}},
	}, h.handleSearch)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listGenreCards",
		Method:      http.MethodGet,
		Path:        "/api/v1/genres",
		Summary:     "List the eight most common genres of visible movies and series with signed artwork",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: GenreCardsResponse{}}},
	}, h.handleGenreCards)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "browseGenre",
		Method:      http.MethodGet,
		Path:        "/api/v1/genres/items",
		Summary:     "Browse visible movies and series by an exact case-insensitive genre",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		QueryParams: []httpedge.ParamSpec{
			{Name: "genre", Type: "string", Required: true},
			{Name: "offset", Type: "integer"},
			{Name: "limit", Type: "integer"},
		},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: ItemPageResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleBrowseGenre)

	// Collections & Playlists
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listCollections",
		Method:      http.MethodGet,
		Path:        "/api/v1/collections",
		Summary:     "List collections and playlists accessible to the authenticated user",
		Tags:        []string{"Collections"},
		Auth:        httpedge.AuthBearer,
		QueryParams: []httpedge.ParamSpec{
			{Name: "kind", EnumTypeName: "CollectionKind"},
			{Name: "offset", Type: "integer"},
			{Name: "limit", Type: "integer"},
		},
		Responses: []httpedge.ResponseSpec{{Status: http.StatusOK, Body: CollectionListResponse{}}},
	}, h.handleListCollections)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:        "createCollection",
		Method:             http.MethodPost,
		Path:               "/api/v1/collections",
		Summary:            "Create a new boxset or ordered playlist owned by the authenticated user",
		Tags:               []string{"Collections"},
		Auth:               httpedge.AuthBearer,
		DecodeErrorMessage: "invalid JSON request body",
		RequestBody:        collections.CreateInput{},
		SuccessStatus:      http.StatusCreated,
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusCreated, Body: CollectionDetailResponse{}}},
	}, h.handleCreateCollection)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getCollection",
		Method:      http.MethodGet,
		Path:        "/api/v1/collections/{collectionId}",
		Summary:     "Fetch a collection or playlist with RBAC-hydrated ordered items and shares",
		Tags:        []string{"Collections"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("collectionId")},
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: CollectionDetailResponse{}}},
	}, h.handleGetCollection)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:        "updateCollection",
		Method:             http.MethodPatch,
		Path:               "/api/v1/collections/{collectionId}",
		Summary:            "Update collection metadata (visibility change restricted to owner or admin)",
		Tags:               []string{"Collections"},
		Auth:               httpedge.AuthBearer,
		DecodeErrorMessage: "invalid JSON request body",
		PathParams:         []httpedge.ParamSpec{idParam("collectionId")},
		RequestBody:        collections.UpdateInput{},
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusOK, Body: collections.Collection{}}},
	}, h.handleUpdateCollection)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:   "deleteCollection",
		Method:        http.MethodDelete,
		Path:          "/api/v1/collections/{collectionId}",
		Summary:       "Delete a collection or playlist (owner or admin only)",
		Tags:          []string{"Collections"},
		Auth:          httpedge.AuthBearer,
		PathParams:    []httpedge.ParamSpec{idParam("collectionId")},
		SuccessStatus: http.StatusNoContent,
		Responses:     []httpedge.ResponseSpec{{Status: http.StatusNoContent}},
	}, h.handleDeleteCollection)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:        "addCollectionItems",
		Method:             http.MethodPost,
		Path:               "/api/v1/collections/{collectionId}/items",
		Summary:            "Deduplicate and append items to a collection or playlist",
		Tags:               []string{"Collections"},
		Auth:               httpedge.AuthBearer,
		DecodeErrorMessage: "invalid JSON request body",
		PathParams:         []httpedge.ParamSpec{idParam("collectionId")},
		RequestBody:        collectionItemsRequest{},
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusOK, Body: CollectionDetailResponse{}}},
	}, h.handleAddCollectionItems)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "removeCollectionItem",
		Method:      http.MethodDelete,
		Path:        "/api/v1/collections/{collectionId}/items/{itemId}",
		Summary:     "Remove an item from a collection or playlist and compact entry positions",
		Tags:        []string{"Collections"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("collectionId"), idParam("itemId")},
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: CollectionDetailResponse{}}},
	}, h.handleRemoveCollectionItem)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:        "reorderCollectionItems",
		Method:             http.MethodPut,
		Path:               "/api/v1/collections/{collectionId}/items/order",
		Summary:            "Reorder entries in a collection or playlist atomically",
		Tags:               []string{"Collections"},
		Auth:               httpedge.AuthBearer,
		DecodeErrorMessage: "invalid JSON request body",
		PathParams:         []httpedge.ParamSpec{idParam("collectionId")},
		RequestBody:        collectionItemsRequest{},
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusOK, Body: CollectionDetailResponse{}}},
	}, h.handleReorderCollectionItems)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:         "setCollectionShare",
		Method:              http.MethodPut,
		Path:                "/api/v1/collections/{collectionId}/shares/{userId}",
		Summary:             "Grant or update a user share on a collection or playlist (owner or admin only)",
		Tags:                []string{"Collections"},
		Auth:                httpedge.AuthBearer,
		DecodeErrorMessage:  "invalid JSON request body",
		PathParams:          []httpedge.ParamSpec{idParam("collectionId"), idParam("userId")},
		RequestBody:         collectionShareRequest{},
		RequestBodyOptional: true,
		Responses:           []httpedge.ResponseSpec{{Status: http.StatusOK, Body: collections.Share{}}},
	}, h.handleSetCollectionShare)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:   "removeCollectionShare",
		Method:        http.MethodDelete,
		Path:          "/api/v1/collections/{collectionId}/shares/{userId}",
		Summary:       "Revoke a user share on a collection or playlist (owner or admin only)",
		Tags:          []string{"Collections"},
		Auth:          httpedge.AuthBearer,
		PathParams:    []httpedge.ParamSpec{idParam("collectionId"), idParam("userId")},
		SuccessStatus: http.StatusNoContent,
		Responses:     []httpedge.ResponseSpec{{Status: http.StatusNoContent}},
	}, h.handleRemoveCollectionShare)

	// Playback
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getPlaybackCapabilities",
		Method:      http.MethodGet,
		Path:        "/api/v1/playback/capabilities",
		Summary:     "Advertise server four-tier CMAF media capabilities",
		Tags:        []string{"Playback"},
		Auth:        httpedge.AuthBearer,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: CapabilitiesResponse{}}},
	}, h.handlePlaybackCapabilities)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:        "createPlaybackSession",
		Method:             http.MethodPost,
		Path:               "/api/v1/playback/sessions",
		Summary:            "1-RTT playback negotiation across Tier 0/1/2/3 returning signed /media/v1 URLs",
		Tags:               []string{"Playback"},
		Auth:               httpedge.AuthBearer,
		AllowColdOrigin:    true,
		DecodeErrorMessage: "valid item_id and playback payload are required",
		RequestBody:        CreatePlaybackSessionRequest{},
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusOK, Body: PlaybackSessionResponse{}}},
	}, h.handleCreatePlaybackSession)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:        "reportPlaybackProgress",
		Method:             http.MethodPost,
		Path:               "/api/v1/playback/progress",
		Summary:            "Write-through heartbeat updating local CQRS immediately with 5-10s batched PG flush",
		Tags:               []string{"Playback"},
		Auth:               httpedge.AuthBearer,
		DecodeErrorMessage: "valid item_id and non-negative position_ms are required",
		RequestBody:        PlaybackProgressRequest{},
		SuccessStatus:      http.StatusNoContent,
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusNoContent}},
	}, h.handlePlaybackProgress)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:        "reportPlaybackStop",
		Method:             http.MethodPost,
		Path:               "/api/v1/playback/stop",
		Summary:            "Synchronous stop commit with cross-node Read-Your-Writes broadcast",
		Tags:               []string{"Playback"},
		Auth:               httpedge.AuthBearer,
		DecodeErrorMessage: "valid item_id and non-negative position_ms are required",
		RequestBody:        PlaybackStopRequest{},
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusOK, Body: PlaystateResponse{}}},
	}, h.handlePlaybackStop)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:         "setItemWatched",
		Method:              http.MethodPost,
		Path:                "/api/v1/items/{itemId}/watched",
		Summary:             "Mark an item watched or unwatched synchronously",
		Tags:                []string{"Playstate"},
		Auth:                httpedge.AuthBearer,
		DecodeErrorMessage:  "invalid watched payload",
		PathParams:          []httpedge.ParamSpec{idParam("itemId")},
		RequestBody:         WatchedRequest{},
		RequestBodyOptional: true,
		Responses:           []httpedge.ResponseSpec{{Status: http.StatusOK, Body: PlaystateResponse{}}},
	}, h.handleSetWatched)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID:         "setItemFavorite",
		Method:              http.MethodPost,
		Path:                "/api/v1/items/{itemId}/favorite",
		Summary:             "Mark or unmark an item as favorite synchronously",
		Tags:                []string{"Playstate"},
		Auth:                httpedge.AuthBearer,
		DecodeErrorMessage:  "invalid favorite payload",
		PathParams:          []httpedge.ParamSpec{idParam("itemId")},
		RequestBody:         FavoriteRequest{},
		RequestBodyOptional: true,
		Responses:           []httpedge.ResponseSpec{{Status: http.StatusOK, Body: PlaystateResponse{}}},
	}, h.handleSetFavorite)

	if includeMediaPlane {
		for _, mc := range mediaplane.RouteContracts() {
			pathParams := make([]httpedge.ParamSpec, len(mc.PathParams))
			for i, p := range mc.PathParams {
				pathParams[i] = httpedge.ParamSpec{
					Name:        p.Name,
					Type:        p.Type,
					Format:      p.Format,
					Enum:        p.Enum,
					Required:    p.Required,
					Description: p.Description,
				}
			}
			queryParams := make([]httpedge.ParamSpec, len(mc.QueryParams))
			for i, q := range mc.QueryParams {
				queryParams[i] = httpedge.ParamSpec{
					Name:        q.Name,
					Type:        q.Type,
					Format:      q.Format,
					Enum:        q.Enum,
					Required:    q.Required,
					Description: q.Description,
				}
			}
			resps := make([]httpedge.ResponseSpec, len(mc.Statuses))
			for i, status := range mc.Statuses {
				var body any = httpedge.BinaryBody{}
				if status == http.StatusNotModified || status == http.StatusNoContent {
					body = nil
				}
				resps[i] = httpedge.ResponseSpec{Status: status, Body: body}
			}
			reg.Handle(httpedge.OpMeta{
				OperationID: mc.OperationID,
				Method:      mc.Method,
				Path:        mc.Path,
				Summary:     mc.Summary,
				Tags:        []string{"MediaPlane"},
				Auth:        httpedge.AuthMediaTicket,
				PathParams:  pathParams,
				QueryParams: queryParams,
				Responses:   resps,
			}, nil)
		}
	}

	return reg
}
