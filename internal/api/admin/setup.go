package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
)

// ErrAlreadyInitialized indicates the server already has at least one user.
var ErrAlreadyInitialized = errors.New("adminapi: server already initialized")

// ErrInvalidStorageURI indicates a library storage_uri failed path confinement
// or syntax validation.
var ErrInvalidStorageURI = errors.New("adminapi: invalid storage_uri")

// ErrLibraryNotFound indicates the target library does not exist.
var ErrLibraryNotFound = errors.New("adminapi: library not found")

// ErrLibraryConflict indicates a library with the requested name already exists.
var ErrLibraryConflict = errors.New("adminapi: library already exists")

// LibrarySummary describes a configured media library in /admin/v1.
type LibrarySummary struct {
	ID                    int64                  `json:"id"`
	Name                  string                 `json:"name"`
	Kind                  catalog.LibraryKind    `json:"kind"`
	StorageURI            string                 `json:"storage_uri"`
	DefaultOrderingScheme catalog.OrderingScheme `json:"default_ordering_scheme,omitempty"`
	AutoPosterEnabled     bool                   `json:"auto_poster_enabled"`
	AutoPreviewEnabled    bool                   `json:"auto_preview_enabled"`
	ItemCount             int                    `json:"item_count"`
}

// CreateLibraryInput specifies parameters for creating a media library.
type CreateLibraryInput struct {
	Name               string              `json:"name"`
	Kind               catalog.LibraryKind `json:"kind"`
	StorageURI         string              `json:"storage_uri"`
	AutoPosterEnabled  bool                `json:"auto_poster_enabled,omitempty"`
	AutoPreviewEnabled bool                `json:"auto_preview_enabled,omitempty"`
}

// UpdateLibraryInput specifies mutable library attributes for PATCH /admin/v1/libraries/{libraryId}.
type UpdateLibraryInput struct {
	Name                  *string                 `json:"name,omitempty"`
	DefaultOrderingScheme *catalog.OrderingScheme `json:"default_ordering_scheme,omitempty"`
	AutoPosterEnabled     *bool                   `json:"auto_poster_enabled,omitempty"`
	AutoPreviewEnabled    *bool                   `json:"auto_preview_enabled,omitempty"`
}

// AutoMediaBackfiller resets and schedules background fallback poster capture
// and hover preview clip sweeps for a library.
type AutoMediaBackfiller interface {
	BackfillLibrary(ctx context.Context, libraryID int64, posters, previews, force bool) (postersReset int, previewsReset int, err error)
	Wake()
}

// BackfillLibraryMediaRequest specifies parameters for POST /admin/v1/libraries/{libraryId}/backfill-media.
type BackfillLibraryMediaRequest struct {
	Posters  bool `json:"posters,omitempty"`
	Previews bool `json:"previews,omitempty"`
	Force    bool `json:"force,omitempty"`
}

// BackfillLibraryMediaResponse reports how many active probed assets were queued
// for background fallback poster or hover preview clip generation.
type BackfillLibraryMediaResponse struct {
	LibraryID     int64 `json:"library_id"`
	PostersReset  int   `json:"posters_reset"`
	PreviewsReset int   `json:"previews_reset"`
}

// LibraryAdmin abstracts media library CRUD for /admin/v1 and initial bootstrap
// setup without importing SQL drivers into the edge layer.
type LibraryAdmin interface {
	ListLibraries(ctx context.Context) ([]LibrarySummary, error)
	CreateLibrary(ctx context.Context, input CreateLibraryInput) (LibrarySummary, error)
	UpdateLibrary(ctx context.Context, libraryID int64, input UpdateLibraryInput) (LibrarySummary, error)
	DeleteLibrary(ctx context.Context, libraryID int64) error
}

// SetupStatusResponse is returned by GET /admin/v1/setup/status.
type SetupStatusResponse struct {
	Initialized bool `json:"initialized"`
}

// InitializeSetupRequest is the payload for POST /admin/v1/setup/initialize.
type InitializeSetupRequest struct {
	Username    string              `json:"username"`
	Password    string              `json:"password"`
	LibraryName string              `json:"library_name,omitempty"`
	LibraryKind catalog.LibraryKind `json:"library_kind,omitempty"`
	LibraryPath string              `json:"library_path,omitempty"`
}

// InitializeSetupResponse is returned by POST /admin/v1/setup/initialize.
type InitializeSetupResponse struct {
	AccessToken string          `json:"access_token"`
	TokenType   string          `json:"token_type"`
	SessionID   int64           `json:"session_id"`
	User        identity.User   `json:"user"`
	Library     *LibrarySummary `json:"library,omitempty"`
	ScanJobID   int64           `json:"scan_job_id,omitempty"`
}

// LibrariesResponse is returned by GET /admin/v1/libraries.
type LibrariesResponse struct {
	Libraries []LibrarySummary `json:"libraries"`
	Total     int              `json:"total"`
}

var processSetupMu sync.Mutex

func (h *Handler) handleSetupStatus(_ http.ResponseWriter, r *http.Request, _ httpedge.NoBody) (SetupStatusResponse, error) {
	if h.identity == nil {
		return SetupStatusResponse{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	initialized, err := h.identity.HasAnyUser(r.Context())
	if err != nil {
		return SetupStatusResponse{}, httpedge.InternalError("failed to inspect initialization status")
	}
	return SetupStatusResponse{Initialized: initialized}, nil
}

func (h *Handler) handleSetupInitialize(w http.ResponseWriter, r *http.Request, req InitializeSetupRequest) (InitializeSetupResponse, error) {
	if h.identity == nil {
		return InitializeSetupResponse{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	username := strings.TrimSpace(req.Username)
	if username == "" || len(req.Password) < 8 || len(req.Password) > 72 {
		return InitializeSetupResponse{}, httpedge.BadRequest("username is required and password must be between 8 and 72 bytes")
	}

	var resp InitializeSetupResponse
	run := func(lockCtx context.Context) error {
		initialized, err := h.identity.HasAnyUser(lockCtx)
		if err != nil {
			return err
		}
		if initialized {
			return ErrAlreadyInitialized
		}

		var createdLib *LibrarySummary
		var allowedLibs []int64
		libName := strings.TrimSpace(req.LibraryName)
		libPath := strings.TrimSpace(req.LibraryPath)
		if libName != "" || libPath != "" {
			if h.libraries == nil {
				return errors.New("library management unavailable")
			}
			if libName == "" {
				libName = "Movies"
			}
			libKind := catalog.LibraryKind(strings.ToLower(strings.TrimSpace(string(req.LibraryKind))))
			if libKind == "" {
				libKind = catalog.LibraryKindMovie
			}
			if !isValidLibraryKind(libKind) {
				return fmt.Errorf("%w: invalid library_kind %q", errBadSetupInput, libKind)
			}
			if libPath == "" {
				libPath = "/media"
			}
			lib, err := h.libraries.CreateLibrary(lockCtx, CreateLibraryInput{
				Name:       libName,
				Kind:       libKind,
				StorageURI: libPath,
			})
			if err != nil {
				return err
			}
			createdLib = &lib
			allowedLibs = []int64{lib.ID}
		}

		allowTranscode := true
		user, err := h.identity.CreateUser(lockCtx, identity.CreateUserInput{
			Username:         username,
			Password:         req.Password,
			Role:             identity.RoleAdmin,
			AllowTranscode:   &allowTranscode,
			AllowDownload:    true,
			AllowedLibraries: allowedLibs,
		})
		if err != nil {
			if createdLib != nil && h.libraries != nil {
				_ = h.libraries.DeleteLibrary(context.WithoutCancel(lockCtx), createdLib.ID)
			}
			return err
		}

		rawToken, principal, err := h.identity.Authenticate(
			lockCtx,
			username,
			req.Password,
			"goby-admin-setup",
			"setup",
			identity.DefaultProtocol,
			24*time.Hour,
		)
		if err != nil {
			return err
		}

		var scanJobID int64
		if createdLib != nil && h.jobs != nil {
			jobID, _, err := h.jobs.Enqueue(lockCtx, jobs.EnqueueRequest{
				Kind:        jobs.KindLibraryScan,
				ResourceKey: fmt.Sprintf("library:%d", createdLib.ID),
				Priority:    50,
				Payload: map[string]any{
					"library_id": createdLib.ID,
					"force":      true,
				},
			})
			if err == nil {
				scanJobID = jobID
			}
		}

		resp = InitializeSetupResponse{
			AccessToken: rawToken,
			TokenType:   "Bearer",
			SessionID:   principal.SessionID,
			User:        user,
			Library:     createdLib,
			ScanJobID:   scanJobID,
		}
		return nil
	}

	processSetupMu.Lock()
	err := run(r.Context())
	processSetupMu.Unlock()
	if err != nil {
		var apiErr *httpedge.APIError
		switch {
		case errors.Is(err, ErrAlreadyInitialized):
			apiErr = httpedge.Conflict("already_initialized", "server is already initialized")
		case errors.Is(err, errBadSetupInput), errors.Is(err, ErrInvalidStorageURI):
			apiErr = httpedge.BadRequest(err.Error())
		case errors.Is(err, identity.ErrConflict):
			apiErr = httpedge.Conflict("already_initialized", "user already exists")
		default:
			apiErr = httpedge.InternalError("failed to initialize server")
		}
		h.audit(w, r, identity.Principal{}, "setup.initialize", "username:"+username, apiErr.Status)
		return InitializeSetupResponse{}, apiErr
	}

	httpedge.NewTrustedProxyMatcher(h.trustedProxies).SetSessionCookie(w, r, resp.AccessToken, 24*time.Hour)
	h.audit(w, r, identity.Principal{User: resp.User, SessionID: resp.SessionID}, "setup.initialize", fmt.Sprintf("user:%d", resp.User.ID), http.StatusCreated)
	return resp, nil
}

var errBadSetupInput = errors.New("invalid setup input")

func (h *Handler) handleListLibraries(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody) (LibrariesResponse, error) {
	if h.libraries == nil {
		return LibrariesResponse{}, httpedge.ServiceUnavailable("library management unavailable")
	}
	libs, err := h.libraries.ListLibraries(r.Context())
	if err != nil {
		return LibrariesResponse{}, httpedge.InternalError("failed to list libraries")
	}
	if libs == nil {
		libs = []LibrarySummary{}
	}
	return LibrariesResponse{Libraries: libs, Total: len(libs)}, nil
}

func (h *Handler) handleCreateLibrary(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req CreateLibraryInput, audit *httpedge.AuditScope) (LibrarySummary, error) {
	if h.libraries == nil {
		return LibrarySummary{}, httpedge.ServiceUnavailable("library management unavailable")
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Kind = catalog.LibraryKind(strings.ToLower(strings.TrimSpace(string(req.Kind))))
	req.StorageURI = strings.TrimSpace(req.StorageURI)
	audit.SetTarget("name:" + req.Name)
	if req.Name == "" || !isValidLibraryKind(req.Kind) || req.StorageURI == "" {
		return LibrarySummary{}, httpedge.BadRequest("name, valid kind (movie|tv|music|mixed), and storage_uri are required")
	}
	created, err := h.libraries.CreateLibrary(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidStorageURI):
			return LibrarySummary{}, httpedge.NewError(http.StatusBadRequest, "invalid_storage_uri", err.Error())
		case errors.Is(err, ErrLibraryConflict):
			return LibrarySummary{}, httpedge.Conflict("conflict", "library name already exists")
		default:
			return LibrarySummary{}, httpedge.InternalError("failed to create library")
		}
	}
	audit.SetTarget(fmt.Sprintf("library:%d", created.ID))
	return created, nil
}

func (h *Handler) handleUpdateLibrary(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req UpdateLibraryInput, audit *httpedge.AuditScope) (LibrarySummary, error) {
	if h.libraries == nil {
		return LibrarySummary{}, httpedge.ServiceUnavailable("library management unavailable")
	}
	libraryID, ok := httpedge.ParsePositiveID(r.PathValue("libraryId"))
	if !ok {
		return LibrarySummary{}, httpedge.BadRequest("invalid libraryId")
	}
	audit.SetTarget(fmt.Sprintf("library:%d", libraryID))
	if req.Name == nil && req.DefaultOrderingScheme == nil && req.AutoPosterEnabled == nil && req.AutoPreviewEnabled == nil {
		return LibrarySummary{}, httpedge.BadRequest("at least one of name, default_ordering_scheme, auto_poster_enabled, or auto_preview_enabled is required")
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" {
			return LibrarySummary{}, httpedge.BadRequest("name must not be empty")
		}
		req.Name = &trimmed
	}
	if req.DefaultOrderingScheme != nil {
		scheme := catalog.OrderingScheme(strings.ToLower(strings.TrimSpace(string(*req.DefaultOrderingScheme))))
		if !isValidOrderingScheme(scheme) {
			return LibrarySummary{}, httpedge.BadRequest("default_ordering_scheme must be one of aired|dvd|absolute|custom")
		}
		req.DefaultOrderingScheme = &scheme
	}
	updated, err := h.libraries.UpdateLibrary(r.Context(), libraryID, req)
	if err != nil {
		switch {
		case errors.Is(err, ErrLibraryNotFound):
			return LibrarySummary{}, httpedge.NotFound("library not found")
		case errors.Is(err, ErrLibraryConflict):
			return LibrarySummary{}, httpedge.Conflict("conflict", "library name already exists")
		default:
			return LibrarySummary{}, httpedge.InternalError("failed to update library")
		}
	}
	if h.autoMedia != nil && ((req.AutoPosterEnabled != nil && *req.AutoPosterEnabled && updated.AutoPosterEnabled) ||
		(req.AutoPreviewEnabled != nil && *req.AutoPreviewEnabled && updated.AutoPreviewEnabled)) {
		h.autoMedia.Wake()
	}
	return updated, nil
}

func (h *Handler) handleBackfillLibraryMedia(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req BackfillLibraryMediaRequest, audit *httpedge.AuditScope) (BackfillLibraryMediaResponse, error) {
	if h.autoMedia == nil {
		return BackfillLibraryMediaResponse{}, httpedge.ServiceUnavailable("auto media generation unavailable")
	}
	libraryID, ok := httpedge.ParsePositiveID(r.PathValue("libraryId"))
	if !ok {
		return BackfillLibraryMediaResponse{}, httpedge.BadRequest("invalid libraryId")
	}
	audit.SetTarget(fmt.Sprintf("library:%d", libraryID))
	if !req.Posters && !req.Previews {
		return BackfillLibraryMediaResponse{}, httpedge.BadRequest("at least one of posters or previews must be true")
	}
	pReset, vReset, err := h.autoMedia.BackfillLibrary(r.Context(), libraryID, req.Posters, req.Previews, req.Force)
	if err != nil {
		switch {
		case errors.Is(err, catalog.ErrLibraryNotFound):
			return BackfillLibraryMediaResponse{}, httpedge.NotFound("library not found")
		case errors.Is(err, media.ErrAutoMediaNotApplicable):
			return BackfillLibraryMediaResponse{}, httpedge.BadRequest("auto posters and hover previews are not supported for music libraries")
		case errors.Is(err, media.ErrAutoMediaDisabled):
			return BackfillLibraryMediaResponse{}, httpedge.Conflict("auto_media_disabled", "enable the corresponding auto-media toggle on this library before backfilling")
		default:
			return BackfillLibraryMediaResponse{}, httpedge.InternalError("failed to schedule library media backfill")
		}
	}
	return BackfillLibraryMediaResponse{
		LibraryID:     libraryID,
		PostersReset:  pReset,
		PreviewsReset: vReset,
	}, nil
}

func (h *Handler) handleDeleteLibrary(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (httpedge.NoBody, error) {
	if h.libraries == nil {
		return httpedge.NoBody{}, httpedge.ServiceUnavailable("library management unavailable")
	}
	libraryID, ok := httpedge.ParsePositiveID(r.PathValue("libraryId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid libraryId")
	}
	audit.SetTarget(fmt.Sprintf("library:%d", libraryID))
	if err := h.libraries.DeleteLibrary(r.Context(), libraryID); err != nil {
		if errors.Is(err, ErrLibraryNotFound) {
			return httpedge.NoBody{}, httpedge.NotFound("library not found")
		}
		return httpedge.NoBody{}, httpedge.InternalError("failed to delete library")
	}
	if h.onLibraryDeleted != nil {
		h.onLibraryDeleted(libraryID)
	}
	return httpedge.NoBody{}, nil
}

func isValidLibraryKind(kind catalog.LibraryKind) bool {
	switch kind {
	case catalog.LibraryKindMovie, catalog.LibraryKindTV, catalog.LibraryKindMusic, catalog.LibraryKindMixed:
		return true
	default:
		return false
	}
}

func isValidOrderingScheme(scheme catalog.OrderingScheme) bool {
	switch scheme {
	case catalog.OrderingAired, catalog.OrderingDVD, catalog.OrderingAbsolute, catalog.OrderingCustom:
		return true
	default:
		return false
	}
}
