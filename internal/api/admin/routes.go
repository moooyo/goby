package adminapi

import (
	"math"
	"net/http"
	"net/http/pprof"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/diagnostics"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/metacodec"
)

// BuildContractRegistry returns the code-first contract registry for Admin API v1
// (/healthz and /admin/v1/*), used to emit docs/api/admin-v1-openapi.json and
// web/shared/generated/adminV1Types.ts.
func BuildContractRegistry() *httpedge.Registry {
	return (&Handler{}).buildRegistry(false)
}

func (h *Handler) buildRegistry(mountPprof bool) *httpedge.Registry {
	reg := httpedge.NewRegistry(httpedge.APIInfo{
		Title:       "Goby Admin API v1",
		Version:     "1.0.0",
		Description: "Administrative control plane (/admin/v1) and liveness/readiness probe (/healthz).",
	})
	reg.SetAuthenticator(h.authenticator())
	reg.SetErrorMapper(mapAdminError)
	reg.SetAuditor(h.audit)

	// Canonical schema name overrides matching adminV1Types.ts.
	reg.RenameType(playback.DecisionSummary{}, "PlaybackDecisionSummary")
	reg.RenameType(playback.DecisionTrace{}, "PlaybackDecisionTrace")
	reg.RenameType(metacodec.Ordering{}, "MetadataOrdering")
	reg.RenameType(metacodec.EntityRef{}, "MetadataEntityRef")
	reg.RenameType(metadata.ProviderCandidate{}, "MetadataCandidate")
	reg.RenameType(catalog.MergeResult{}, "MergeItemsResult")
	reg.RenameType(catalog.SplitResult{}, "SplitVersionResult")
	reg.RenameType(EditionUpdateRequest{}, "EditionUpdate")
	reg.RenameType(webhookFolderRef{}, "WebhookFolderRef")
	reg.RenameType(webhookPathRef{}, "WebhookPathRef")
	reg.RenameType(webhookFileRef{}, "WebhookFileRef")

	// Inline enum declarations matching adminV1Types.ts (driven by typed Go enum fields).
	libraryKinds := []string{"movie", "tv", "music", "mixed"}
	orderingSchemes := []string{"aired", "dvd", "absolute", "custom"}
	canonicalKinds := []string{"movie", "series", "season", "episode", "album", "track", "other"}
	canonicalKindsWithEmpty := []string{"movie", "series", "season", "episode", "album", "track", "other", ""}
	artworkSlots := []string{"poster", "backdrop", "logo", "thumb", "banner", "clearart"}
	diagCategories := []string{"unmatched", "missing_artwork", "probe_failed", "probe_pending", "missing_files", "duplicates"}
	reprobeScopes := []string{"failed", "pending", "all"}

	reg.RegisterEnum(identity.Role(""), "", "admin", "user")
	reg.RegisterEnum(jobs.JobState(""), "", "queued", "running", "done", "failed")
	reg.RegisterEnum(catalog.LibraryKind(""), "", libraryKinds...)
	reg.RegisterEnum(catalog.OrderingScheme(""), "", orderingSchemes...)

	reg.RegisterFieldOverride(identity.User{}, "max_parental_rating", httpedge.FieldOverride{Nullable: true})
	reg.RegisterFieldOverride(identity.User{}, "auth_gen", httpedge.FieldOverride{Optional: true})
	reg.RegisterFieldOverride(CreateUserRequest{}, "max_parental_rating", httpedge.FieldOverride{Nullable: true})
	reg.RegisterFieldOverride(UpdatePolicyRequest{}, "max_parental_rating", httpedge.FieldOverride{Nullable: true})
	reg.RegisterFieldOverride(ScanLibraryRequest{}, "prefix", httpedge.FieldOverride{Description: "Optional relative subdirectory prefix within the library to scan incrementally."})
	reg.RegisterFieldOverride(playstate.ActiveStream{}, "state", httpedge.FieldOverride{Enum: []string{"planned", "presenting", "paused", "seeking", "recovering", "terminal"}})
	reg.RegisterFieldOverride(playstate.ActiveStream{}, "tier", httpedge.FieldOverride{Enum: []string{"direct_play", "cmaf_remux", "demuxed_hybrid", "window_transcode", "transcode"}})
	reg.RegisterFieldOverride(metacodec.Ordering{}, "scheme", httpedge.FieldOverride{Enum: orderingSchemes})
	reg.RegisterFieldOverride(metacodec.EntityRef{}, "kind", httpedge.FieldOverride{Enum: []string{"person", "genre", "studio", "network", "tag"}})
	reg.RegisterFieldOverride(metacodec.CanonicalMetadata{}, "kind", httpedge.FieldOverride{Enum: canonicalKindsWithEmpty})
	reg.RegisterFieldOverride(EditionUpdateRequest{}, "edition_key", httpedge.FieldOverride{Description: "Set a group within this item, or an empty string for automatic matching. Omit for undo."})
	reg.RegisterFieldOverride(diagnostics.MediaDuplicateGroup{}, "match_type", httpedge.FieldOverride{Enum: []string{"external_id", "title_year"}})
	reg.RegisterFieldOverride(diagnostics.MediaDiagnosticsReport{}, "category", httpedge.FieldOverride{Enum: diagCategories})
	reg.RegisterFieldOverride(ReprobeLibraryRequest{}, "scope", httpedge.FieldOverride{Enum: reprobeScopes})
	reg.RegisterFieldOverride(ReprobeLibraryResponse{}, "scope", httpedge.FieldOverride{Enum: reprobeScopes})

	idParam := func(name string) httpedge.ParamSpec {
		return httpedge.ParamSpec{Name: name, Type: "integer", Format: "int64", Required: true}
	}

	// Unauthenticated liveness/readiness probe & first-run bootstrap wizard
	reg.Handle(httpedge.OpMeta{
		OperationID: "getHealthz",
		Method:      http.MethodGet,
		Path:        "/healthz",
		Summary:     "Liveness and readiness check",
		Tags:        []string{"System"},
		Auth:        httpedge.AuthPublic,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: HealthResponse{}}},
	}, h.handleHealthz)

	httpedge.HandleJSON(reg, httpedge.OpMeta{
		OperationID: "getSetupStatus",
		Method:      http.MethodGet,
		Path:        "/admin/v1/setup/status",
		Summary:     "Check whether initial administrator bootstrap has completed",
		Tags:        []string{"Setup"},
		Auth:        httpedge.AuthPublic,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: SetupStatusResponse{}}},
	}, h.handleSetupStatus)

	httpedge.HandleJSON(reg, httpedge.OpMeta{
		OperationID:            "initializeSetup",
		Method:                 http.MethodPost,
		Path:                   "/admin/v1/setup/initialize",
		Summary:                "Create the first administrator (and optional initial library) on a fresh instance",
		Tags:                   []string{"Setup"},
		Auth:                   httpedge.AuthPublic,
		RequireJSONContentType: true,
		DecodeErrorMessage:     "invalid setup payload",
		RequestBody:            InitializeSetupRequest{},
		SuccessStatus:          http.StatusCreated,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusCreated, Body: InitializeSetupResponse{}},
			{Status: http.StatusConflict, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusUnsupportedMediaType, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleSetupInitialize)

	// Library management
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listLibraries",
		Method:      http.MethodGet,
		Path:        "/admin/v1/libraries",
		Summary:     "List configured media libraries",
		Tags:        []string{"Libraries"},
		Auth:        httpedge.AuthAdmin,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: LibrariesResponse{}}},
	}, h.handleListLibraries)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "createLibrary",
		Method:             http.MethodPost,
		Path:               "/admin/v1/libraries",
		Summary:            "Create a read-only media library",
		Tags:               []string{"Libraries"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "library.create",
		DecodeErrorMessage: "invalid library payload",
		RequestBody:        CreateLibraryInput{},
		SuccessStatus:      http.StatusCreated,
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusCreated, Body: LibrarySummary{}}},
	}, h.handleCreateLibrary)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "updateLibrary",
		Method:             http.MethodPatch,
		Path:               "/admin/v1/libraries/{libraryId}",
		Summary:            "Update a media library's name, default ordering scheme, or auto-poster/preview switches",
		Tags:               []string{"Libraries"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "library.update",
		DecodeErrorMessage: "invalid library update payload",
		PathParams:         []httpedge.ParamSpec{idParam("libraryId")},
		RequestBody:        UpdateLibraryInput{},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: LibrarySummary{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusConflict, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleUpdateLibrary)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "deleteLibrary",
		Method:        http.MethodDelete,
		Path:          "/admin/v1/libraries/{libraryId}",
		Summary:       "Delete a media library and evict its CQRS shard across the cluster",
		Tags:          []string{"Libraries"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "library.delete",
		PathParams:    []httpedge.ParamSpec{idParam("libraryId")},
		SuccessStatus: http.StatusNoContent,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusNoContent},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleDeleteLibrary)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:         "enqueueLibraryScan",
		Method:              http.MethodPost,
		Path:                "/admin/v1/libraries/{libraryId}/scan",
		Summary:             "Enqueue a deduplicated distributed library scan job (full library or targeted prefix)",
		Tags:                []string{"Libraries"},
		Auth:                httpedge.AuthAdmin,
		AuditAction:         "library.scan",
		DecodeErrorMessage:  "invalid scan request payload",
		PathParams:          []httpedge.ParamSpec{idParam("libraryId")},
		RequestBody:         ScanLibraryRequest{},
		RequestBodyOptional: true,
		SuccessStatus:       http.StatusAccepted,
		Responses:           []httpedge.ResponseSpec{{Status: http.StatusAccepted, Body: ScanLibraryResponse{}}},
	}, h.handleEnqueueLibraryScan)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "backfillLibraryMedia",
		Method:             http.MethodPost,
		Path:               "/admin/v1/libraries/{libraryId}/backfill-media",
		Summary:            "Reset and trigger background fallback video-frame poster and/or hover preview clip generation for a library",
		Tags:               []string{"Libraries"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "library.backfill_media",
		DecodeErrorMessage: "invalid backfill media request payload",
		PathParams:         []httpedge.ParamSpec{idParam("libraryId")},
		RequestBody:        BackfillLibraryMediaRequest{},
		SuccessStatus:      http.StatusAccepted,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusAccepted, Body: BackfillLibraryMediaResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusConflict, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleBackfillLibraryMedia)

	// Jobs
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listJobs",
		Method:      http.MethodGet,
		Path:        "/admin/v1/jobs",
		Summary:     "List recent, running, queued, done, or failed background jobs",
		Tags:        []string{"Jobs"},
		Auth:        httpedge.AuthAdmin,
		QueryParams: []httpedge.ParamSpec{
			{Name: "limit", Type: "integer"},
			{Name: "state", Type: "string", Enum: []string{"queued", "running", "done", "failed"}},
			{Name: "kind", Type: "string"},
		},
		Responses: []httpedge.ResponseSpec{{Status: http.StatusOK, Body: JobsResponse{}}},
	}, h.handleListJobs)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "enqueueBlobGC",
		Method:        http.MethodPost,
		Path:          "/admin/v1/blobs/gc",
		Summary:       "Enqueue a deduplicated background blob garbage-collection and stale PG cleanup job",
		Tags:          []string{"Jobs"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "blobs.gc",
		SuccessStatus: http.StatusAccepted,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusAccepted, Body: TriggerBlobGCResponse{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleEnqueueBlobGC)

	// User RBAC & Session management
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listUsers",
		Method:      http.MethodGet,
		Path:        "/admin/v1/users",
		Summary:     "List a bounded cursor-paginated page of managed users and normalized RBAC policies",
		Tags:        []string{"Users"},
		Auth:        httpedge.AuthAdmin,
		QueryParams: []httpedge.ParamSpec{
			{Name: "q", Type: "string"},
			{Name: "role", Type: "string", Enum: []string{"admin", "user"}},
			{Name: "status", Type: "string", Enum: []string{"active", "disabled"}},
			{Name: "limit", Type: "integer"},
			{Name: "cursor", Type: "string"},
		},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: UsersResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleListUsers)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "createUser",
		Method:             http.MethodPost,
		Path:               "/admin/v1/users",
		Summary:            "Create a managed user with normalized RBAC settings",
		Tags:               []string{"Users"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "user.create",
		DecodeErrorMessage: "invalid create user payload",
		RequestBody:        CreateUserRequest{},
		SuccessStatus:      http.StatusCreated,
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusCreated, Body: identity.User{}}},
	}, h.handleCreateUser)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "updateUserPolicy",
		Method:             http.MethodPatch,
		Path:               "/admin/v1/users/{userId}/policy",
		Summary:            "Update normalized RBAC policy and bump policy_version",
		Tags:               []string{"Users"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "user.update_policy",
		DecodeErrorMessage: "invalid policy update payload",
		PathParams:         []httpedge.ParamSpec{idParam("userId")},
		RequestBody:        UpdatePolicyRequest{},
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusOK, Body: identity.User{}}},
	}, h.handleUpdateUserPolicy)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "disableUser",
		Method:        http.MethodPost,
		Path:          "/admin/v1/users/{userId}/disable",
		Summary:       "Disable user and broadcast immediate cross-node ticket revocation",
		Tags:          []string{"Users"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "user.disable",
		PathParams:    []httpedge.ParamSpec{idParam("userId")},
		SuccessStatus: http.StatusNoContent,
		Responses:     []httpedge.ResponseSpec{{Status: http.StatusNoContent}},
	}, h.handleDisableUser)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "enableUser",
		Method:        http.MethodPost,
		Path:          "/admin/v1/users/{userId}/enable",
		Summary:       "Re-enable a disabled user account and clear local user-scoped revocation block",
		Tags:          []string{"Users"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "user.enable",
		PathParams:    []httpedge.ParamSpec{idParam("userId")},
		SuccessStatus: http.StatusNoContent,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusNoContent},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleEnableUser)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "resetUserPassword",
		Method:             http.MethodPost,
		Path:               "/admin/v1/users/{userId}/password",
		Summary:            "Reset a user's password with bcrypt and revoke all existing active sessions",
		Tags:               []string{"Users"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "user.reset_password",
		DecodeErrorMessage: "invalid password reset payload",
		PathParams:         []httpedge.ParamSpec{idParam("userId")},
		RequestBody:        ResetPasswordRequest{},
		SuccessStatus:      http.StatusNoContent,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusNoContent},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleResetUserPassword)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listUserSessions",
		Method:      http.MethodGet,
		Path:        "/admin/v1/users/{userId}/sessions",
		Summary:     "List active (non-revoked, unexpired) sessions for a user without exposing token hashes",
		Tags:        []string{"Users"},
		Auth:        httpedge.AuthAdmin,
		PathParams:  []httpedge.ParamSpec{idParam("userId")},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: UserSessionsResponse{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleListUserSessions)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "revokeSession",
		Method:        http.MethodDelete,
		Path:          "/admin/v1/sessions/{sessionId}",
		Summary:       "Revoke a single auth session and broadcast revocation",
		Tags:          []string{"Users"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "session.revoke",
		PathParams:    []httpedge.ParamSpec{idParam("sessionId")},
		SuccessStatus: http.StatusNoContent,
		Responses:     []httpedge.ResponseSpec{{Status: http.StatusNoContent}},
	}, h.handleRevokeSession)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listUserPasskeys",
		Method:      http.MethodGet,
		Path:        "/admin/v1/users/{userId}/passkeys",
		Summary:     "List WebAuthn Passkeys bound to a managed user",
		Tags:        []string{"Users"},
		Auth:        httpedge.AuthAdmin,
		PathParams:  []httpedge.ParamSpec{idParam("userId")},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: UserPasskeysResponse{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleListUserPasskeys)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "clearUserPasskeys",
		Method:        http.MethodDelete,
		Path:          "/admin/v1/users/{userId}/passkeys",
		Summary:       "Remove all bound WebAuthn Passkeys for a user so Web password login is restored",
		Tags:          []string{"Users"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "user.clear_passkeys",
		PathParams:    []httpedge.ParamSpec{idParam("userId")},
		SuccessStatus: http.StatusNoContent,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusNoContent},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleClearUserPasskeys)

	// Playback observation
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listActivePlayback",
		Method:      http.MethodGet,
		Path:        "/admin/v1/playback/active",
		Summary:     "List active playback observations across the cluster",
		Tags:        []string{"Playback"},
		Auth:        httpedge.AuthAdmin,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: ActivePlaybackResponse{}}},
	}, h.handleActivePlayback)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "stopActivePlaybackSession",
		Method:        http.MethodPost,
		Path:          "/admin/v1/playback/active/{sessionId}/stop",
		Summary:       "Cancel transcode scheduler work and clear an active playback stream by session ID",
		Tags:          []string{"Playback"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "playback.stop",
		PathParams:    []httpedge.ParamSpec{idParam("sessionId")},
		SuccessStatus: http.StatusNoContent,
		Responses:     []httpedge.ResponseSpec{{Status: http.StatusNoContent}},
	}, h.handleStopActivePlayback)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getPlaybackDiagnostics",
		Method:      http.MethodGet,
		Path:        "/admin/v1/playback/diagnostics",
		Summary:     "Inspect recent four-tier playback decision traces and summary counts",
		Tags:        []string{"Playback"},
		Auth:        httpedge.AuthAdmin,
		QueryParams: []httpedge.ParamSpec{{Name: "limit", Type: "integer"}},
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: PlaybackDiagnosticsResponse{}}},
	}, h.handlePlaybackDiagnostics)

	// Canonical metadata editing, locking, provider search/re-identification, and codec import
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listMetadataProviders",
		Method:      http.MethodGet,
		Path:        "/admin/v1/metadata/providers",
		Summary:     "List registered built-in and out-of-process HTTP metadata providers",
		Tags:        []string{"Metadata"},
		Auth:        httpedge.AuthAdmin,
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: MetadataProvidersResponse{}}},
	}, h.handleListMetadataProviders)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "searchMetadataCandidates",
		Method:      http.MethodGet,
		Path:        "/admin/v1/metadata/search",
		Summary:     "Search registered metadata providers for candidate matches",
		Tags:        []string{"Metadata"},
		Auth:        httpedge.AuthAdmin,
		QueryParams: []httpedge.ParamSpec{
			{Name: "q", Type: "string", Required: true},
			{Name: "kind", Type: "string", Enum: canonicalKinds},
			{Name: "year", Type: "integer"},
			{Name: "provider", Type: "string"},
			{Name: "language", Type: "string"},
		},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: MetadataSearchResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleSearchMetadata)

	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getItemMetadata",
		Method:      http.MethodGet,
		Path:        "/admin/v1/items/{itemId}/metadata",
		Summary:     "Read canonical goby.meta.v1 metadata and locked fields",
		Tags:        []string{"Metadata"},
		Auth:        httpedge.AuthAdmin,
		PathParams:  []httpedge.ParamSpec{idParam("itemId")},
		Responses:   []httpedge.ResponseSpec{{Status: http.StatusOK, Body: MetadataDocument{}}},
	}, h.handleGetMetadata)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "updateItemMetadata",
		Method:             http.MethodPut,
		Path:               "/admin/v1/items/{itemId}/metadata",
		Summary:            "Manually update canonical metadata and lock edited fields",
		Tags:               []string{"Metadata"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "metadata.update",
		DecodeErrorMessage: "invalid metadata update payload",
		PathParams:         []httpedge.ParamSpec{idParam("itemId")},
		RequestBody:        UpdateMetadataRequest{},
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusOK, Body: MetadataDocument{}}},
	}, h.handleUpdateMetadata)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "scrapeItemMetadata",
		Method:             http.MethodPost,
		Path:               "/admin/v1/items/{itemId}/metadata/scrape",
		Summary:            "Re-identify an item by fetching canonical metadata from a named provider while respecting locked_fields (unless unlock_all is true)",
		Tags:               []string{"Metadata"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "metadata.scrape",
		DecodeErrorMessage: "invalid metadata scrape payload",
		PathParams:         []httpedge.ParamSpec{idParam("itemId")},
		RequestBody:        ScrapeMetadataRequest{},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: MetadataDocument{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleScrapeMetadata)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "unlockItemMetadataFields",
		Method:             http.MethodPost,
		Path:               "/admin/v1/items/{itemId}/metadata/unlock",
		Summary:            "Unlock specific locked metadata fields (or all fields when unlock_all is true) so future scrapes and imports may update them",
		Tags:               []string{"Metadata"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "metadata.unlock",
		DecodeErrorMessage: "invalid metadata unlock payload",
		PathParams:         []httpedge.ParamSpec{idParam("itemId")},
		RequestBody:        UnlockMetadataFieldsRequest{},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: MetadataDocument{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleUnlockMetadataFields)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "importItemMetadata",
		Method:             http.MethodPost,
		Path:               "/admin/v1/items/{itemId}/metadata/import",
		Summary:            "Import metadata using emby_nfo codec respecting locked_fields",
		Tags:               []string{"Metadata"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "metadata.import",
		PathParams:         []httpedge.ParamSpec{idParam("itemId")},
		QueryParams:        []httpedge.ParamSpec{{Name: "format", Type: "string", Enum: []string{"emby_nfo"}}},
		RequestBody:        httpedge.BinaryBody{},
		RequestContentType: "application/xml",
		Responses:          []httpedge.ResponseSpec{{Status: http.StatusOK, Body: MetadataDocument{}}},
	}, h.handleImportMetadata)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID: "uploadItemArtwork",
		Method:      http.MethodPost,
		Path:        "/admin/v1/items/{itemId}/artwork/{slot}",
		Summary:     "Upload a custom JPEG, PNG, or WebP artwork image for an item slot and lock artwork",
		Tags:        []string{"Metadata"},
		Auth:        httpedge.AuthAdmin,
		AuditAction: "metadata.artwork_upload",
		PathParams: []httpedge.ParamSpec{
			idParam("itemId"),
			{Name: "slot", Type: "string", Enum: artworkSlots, Required: true},
		},
		RequestBody:        httpedge.BinaryBody{},
		RequestContentType: "application/octet-stream",
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: MetadataDocument{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusRequestEntityTooLarge, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleUploadItemArtwork)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID: "deleteItemArtwork",
		Method:      http.MethodDelete,
		Path:        "/admin/v1/items/{itemId}/artwork/{slot}",
		Summary:     "Remove an item's artwork slot binding and lock artwork",
		Tags:        []string{"Metadata"},
		Auth:        httpedge.AuthAdmin,
		AuditAction: "metadata.artwork_delete",
		PathParams: []httpedge.ParamSpec{
			idParam("itemId"),
			{Name: "slot", Type: "string", Enum: artworkSlots, Required: true},
		},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: MetadataDocument{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleDeleteItemArtwork)

	// Webhooks & Identity graph
	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "webhookIngest",
		Method:             http.MethodPost,
		Path:               "/admin/v1/webhooks/ingest",
		Summary:            "Trigger event-driven targeted prefix scan jobs from native or Sonarr/Radarr/Lidarr webhooks",
		Tags:               []string{"Libraries"},
		Auth:               httpedge.AuthAdminOrWebhookToken,
		AuditAction:        "webhooks.ingest",
		DecodeErrorMessage: "invalid webhook payload",
		RequestBody:        WebhookIngestRequest{},
		SuccessStatus:      http.StatusAccepted,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusAccepted, Body: WebhookIngestResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleWebhookIngest)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "mergeCatalogItems",
		Method:             http.MethodPost,
		Path:               "/admin/v1/items/merge",
		Summary:            "Transactionally merge duplicate catalog items into one target item while preserving versions, playstates, collections, and external IDs",
		Tags:               []string{"IdentityGraph"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "items.merge",
		DecodeErrorMessage: "invalid merge request payload",
		RequestBody:        MergeItemsRequest{},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: catalog.MergeResult{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleMergeItems)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "updateEdition",
		Method:             http.MethodPut,
		Path:               "/admin/v1/items/{itemId}/edition",
		Summary:            "Assign a reviewed edition group or undo the last change at the expected revision",
		Tags:               []string{"IdentityGraph"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "items.edition",
		DecodeErrorMessage: "specify a version, revision and either an edition key or undo",
		PathParams:         []httpedge.ParamSpec{idParam("itemId")},
		RequestBody:        EditionUpdateRequest{},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: catalog.EditionState{}},
			{Status: http.StatusConflict, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleEdition)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:        "splitCatalogItemVersion",
		Method:             http.MethodPost,
		Path:               "/admin/v1/items/{itemId}/split",
		Summary:            "Transactionally split a media version into a new catalog item while preserving orderings and copying user playstates losslessly",
		Tags:               []string{"IdentityGraph"},
		Auth:               httpedge.AuthAdmin,
		AuditAction:        "items.split",
		DecodeErrorMessage: "invalid split request payload",
		PathParams:         []httpedge.ParamSpec{idParam("itemId")},
		RequestBody:        SplitVersionRequest{},
		SuccessStatus:      http.StatusCreated,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusCreated, Body: SplitVersionResult{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusConflict, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleSplitVersion)

	// Media diagnostics, probe retry, online rescrape & local sidecar re-import
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getMediaDiagnostics",
		Method:      http.MethodGet,
		Path:        "/admin/v1/diagnostics/media",
		Summary:     "Inspect unmatched catalog items, missing artwork, probe failures, pending probes, missing/orphan assets, and duplicate groups",
		Tags:        []string{"Diagnostics"},
		Auth:        httpedge.AuthAdmin,
		QueryParams: []httpedge.ParamSpec{
			{Name: "library_id", Type: "integer", Format: "int64"},
			{Name: "category", Type: "string", Enum: diagCategories},
			{Name: "kind", Type: "string", Enum: canonicalKinds},
			{Name: "q", Type: "string"},
			{Name: "limit", Type: "integer"},
			{Name: "offset", Type: "integer"},
		},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: diagnostics.MediaDiagnosticsReport{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleMediaDiagnostics)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "reprobeMediaAsset",
		Method:        http.MethodPost,
		Path:          "/admin/v1/assets/{assetId}/reprobe",
		Summary:       "Reset an active media asset to probe_source=pending and enqueue a background Rust probe/index build job",
		Tags:          []string{"Diagnostics"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "asset.reprobe",
		PathParams:    []httpedge.ParamSpec{idParam("assetId")},
		SuccessStatus: http.StatusAccepted,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusAccepted, Body: ReprobeAssetResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleReprobeAsset)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "analyzeMediaAsset",
		Method:        http.MethodPost,
		Path:          "/admin/v1/assets/{assetId}/analyze",
		Summary:       "Queue background analysis of a media asset for detail timeline previews",
		Tags:          []string{"Diagnostics"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "asset.analyze",
		PathParams:    []httpedge.ParamSpec{idParam("assetId")},
		SuccessStatus: http.StatusAccepted,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusAccepted, Body: AssetJobEnqueueResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleAnalyzeAsset)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:         "reprobeLibraryAssets",
		Method:              http.MethodPost,
		Path:                "/admin/v1/libraries/{libraryId}/reprobe",
		Summary:             "Reset matching active assets in a library (failed, pending, or all) to probe_source=pending and enqueue Rust probe/index jobs",
		Tags:                []string{"Diagnostics"},
		Auth:                httpedge.AuthAdmin,
		AuditAction:         "library.reprobe",
		DecodeErrorMessage:  "invalid library reprobe payload",
		PathParams: []httpedge.ParamSpec{idParam("libraryId")},
		QueryParams: []httpedge.ParamSpec{
			{Name: "scope", Type: "string", Enum: reprobeScopes},
			{Name: "limit", Type: "integer"},
			{Name: "after_asset_id", Type: "integer", Format: "int64"},
		},
		RequestBody: ReprobeLibraryRequest{},
		RequestBodyOptional: true,
		SuccessStatus:       http.StatusAccepted,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusAccepted, Body: ReprobeLibraryResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleReprobeLibrary)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "rescrapeCatalogItem",
		Method:        http.MethodPost,
		Path:          "/admin/v1/items/{itemId}/rescrape",
		Summary:       "Enqueue a background metadata_scrape job (pure online scraper, zero media storage access) for a catalog item",
		Tags:          []string{"Diagnostics"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "item.rescrape",
		PathParams:    []httpedge.ParamSpec{idParam("itemId")},
		SuccessStatus: http.StatusAccepted,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusAccepted, Body: RescrapeItemResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleRescrapeItem)

	httpedge.HandleAudited(reg, httpedge.OpMeta{
		OperationID:   "reimportCatalogItemSidecars",
		Method:        http.MethodPost,
		Path:          "/admin/v1/items/{itemId}/reimport-sidecars",
		Summary:       "Enqueue a background sidecar_import job to explicitly re-read local sidecar metadata and artwork from media storage",
		Tags:          []string{"Diagnostics"},
		Auth:          httpedge.AuthAdmin,
		AuditAction:   "item.reimport_sidecars",
		PathParams:    []httpedge.ParamSpec{idParam("itemId")},
		SuccessStatus: http.StatusAccepted,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusAccepted, Body: ReimportSidecarsResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleReimportItemSidecars)

	// Compact OpenMetrics runtime telemetry (admin session OR static metrics scrape token)
	reg.HandleAuthed(httpedge.OpMeta{
		OperationID: "getAdminMetrics",
		Method:      http.MethodGet,
		Path:        "/admin/v1/metrics",
		Summary:     "OpenMetrics 1.0.0 runtime telemetry (HTTP, PG pools, CQRS, segcache, scheduler, playback, Go runtime)",
		Tags:        []string{"Observability"},
		Auth:        httpedge.AuthAdminOrMetricsToken,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: httpedge.TextBody{}, ContentType: "application/openmetrics-text; version=1.0.0"},
		},
	}, h.handleMetrics)

	if mountPprof {
		pprofHandler := h.newPprofHandler()
		reg.HandleRaw("/admin/v1/debug/pprof/", pprofHandler)
		reg.HandleRaw("/admin/v1/debug/pprof", pprofHandler)
	}

	return reg
}

const maxPprofSeconds = 60

func validatePprofSeconds(w http.ResponseWriter, r *http.Request) bool {
	vals := r.URL.Query()["seconds"]
	if len(vals) == 0 {
		return true
	}
	if len(vals) > 1 {
		httpedge.WriteError(w, http.StatusBadRequest, "invalid_request", "duplicate seconds parameter")
		return false
	}
	raw := strings.TrimSpace(vals[0])
	if raw == "" {
		return true
	}
	secs, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(secs) || math.IsInf(secs, 0) || secs < 0 || secs > maxPprofSeconds {
		httpedge.WriteError(w, http.StatusBadRequest, "invalid_request", "seconds must be between 0 and 60")
		return false
	}
	return true
}

func (h *Handler) newPprofHandler() http.Handler {
	getOnlyCapped := func(fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				httpedge.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
				return
			}
			if !validatePprofSeconds(w, r) {
				return
			}
			fn(w, r)
		}
	}

	pprofMux := http.NewServeMux()
	pprofMux.HandleFunc("/debug/pprof/", pprof.Index)
	pprofMux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	pprofMux.HandleFunc("/debug/pprof/profile", getOnlyCapped(pprof.Profile))
	pprofMux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	pprofMux.HandleFunc("/debug/pprof/trace", getOnlyCapped(pprof.Trace))
	for _, name := range []string{"heap", "goroutine", "allocs", "block", "mutex", "threadcreate"} {
		pprofMux.Handle("/debug/pprof/"+name, pprof.Handler(name))
	}
	stripped := http.StripPrefix("/admin/v1", pprofMux)

	adminAuth := h.authenticator().Wrap(httpedge.AuthAdmin, "", func(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
		w.Header().Set("Cache-Control", "private, no-store")
		if !validatePprofSeconds(w, r) {
			return
		}
		if r.URL.Path == "/admin/v1/debug/pprof" {
			pprof.Index(w, r)
			return
		}
		stripped.ServeHTTP(w, r)
	})

	// Require Authorization: Bearer (disallow cookie auth and static MetricsToken)
	// so cross-site top-level GET navigations with SameSite=Lax cookies cannot invoke pprof.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := httpedge.ExtractBearerToken(r.Header.Get("Authorization")); !ok {
			if _, hasCookie := httpedge.ExtractSessionCookie(r); hasCookie {
				httpedge.WriteError(w, http.StatusForbidden, "bearer_required", "pprof requires Authorization: Bearer authentication")
				return
			}
			httpedge.WriteError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		adminAuth(w, r)
	})
}
