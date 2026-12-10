package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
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
	ID                    int64  `json:"id"`
	Name                  string `json:"name"`
	Kind                  string `json:"kind"`
	StorageURI            string `json:"storage_uri"`
	DefaultOrderingScheme string `json:"default_ordering_scheme,omitempty"`
	ItemCount             int    `json:"item_count"`
}

// CreateLibraryInput specifies parameters for creating a media library.
type CreateLibraryInput struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	StorageURI string `json:"storage_uri"`
}

// UpdateLibraryInput specifies mutable library attributes for PATCH /admin/v1/libraries/{libraryId}.
type UpdateLibraryInput struct {
	Name                  *string `json:"name,omitempty"`
	DefaultOrderingScheme *string `json:"default_ordering_scheme,omitempty"`
}

// LibraryAdmin abstracts media library CRUD for /admin/v1 and initial bootstrap
// setup without importing SQL drivers into the edge layer.
type LibraryAdmin interface {
	ListLibraries(ctx context.Context) ([]LibrarySummary, error)
	CreateLibrary(ctx context.Context, input CreateLibraryInput) (LibrarySummary, error)
	UpdateLibrary(ctx context.Context, libraryID int64, input UpdateLibraryInput) (LibrarySummary, error)
	DeleteLibrary(ctx context.Context, libraryID int64) error
}

// SetupLock optionally coordinates first-run initialization across homogeneous
// replicas (e.g. via a PostgreSQL advisory lock).
type SetupLock interface {
	WithSetupLock(ctx context.Context, fn func(context.Context) error) error
}

// SetupStatusResponse is returned by GET /admin/v1/setup/status.
type SetupStatusResponse struct {
	Initialized bool `json:"initialized"`
}

// InitializeSetupRequest is the payload for POST /admin/v1/setup/initialize.
type InitializeSetupRequest struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	LibraryName string `json:"library_name,omitempty"`
	LibraryKind string `json:"library_kind,omitempty"`
	LibraryPath string `json:"library_path,omitempty"`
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

func (h *Handler) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	if h.identity == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
		return
	}
	initialized, err := h.identity.HasAnyUser(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to inspect initialization status")
		return
	}
	writeJSON(w, http.StatusOK, SetupStatusResponse{Initialized: initialized})
}

func (h *Handler) handleSetupInitialize(w http.ResponseWriter, r *http.Request) {
	if h.identity == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
		return
	}
	var req InitializeSetupRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid setup payload")
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" || len(req.Password) < 8 {
		writeError(w, http.StatusBadRequest, "invalid_request", "username is required and password must be at least 8 characters")
		return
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
			libKind := strings.ToLower(strings.TrimSpace(req.LibraryKind))
			if libKind == "" {
				libKind = "movie"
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

	var err error
	if h.setupLock != nil {
		err = h.setupLock.WithSetupLock(r.Context(), run)
	} else {
		processSetupMu.Lock()
		err = run(r.Context())
		processSetupMu.Unlock()
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrAlreadyInitialized):
			writeError(w, http.StatusConflict, "already_initialized", "server is already initialized")
			h.audit(w, r, identity.Principal{}, "setup.initialize", "username:"+username, http.StatusConflict)
		case errors.Is(err, errBadSetupInput), errors.Is(err, ErrInvalidStorageURI):
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			h.audit(w, r, identity.Principal{}, "setup.initialize", "username:"+username, http.StatusBadRequest)
		case errors.Is(err, identity.ErrConflict):
			writeError(w, http.StatusConflict, "already_initialized", "user already exists")
			h.audit(w, r, identity.Principal{}, "setup.initialize", "username:"+username, http.StatusConflict)
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to initialize server")
			h.audit(w, r, identity.Principal{}, "setup.initialize", "username:"+username, http.StatusInternalServerError)
		}
		return
	}

	writeJSON(w, http.StatusCreated, resp)
	h.audit(w, r, identity.Principal{User: resp.User, SessionID: resp.SessionID}, "setup.initialize", fmt.Sprintf("user:%d", resp.User.ID), http.StatusCreated)
}

var errBadSetupInput = errors.New("invalid setup input")

func (h *Handler) handleListLibraries(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.libraries == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library management unavailable")
		return
	}
	libs, err := h.libraries.ListLibraries(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list libraries")
		return
	}
	if libs == nil {
		libs = []LibrarySummary{}
	}
	writeJSON(w, http.StatusOK, LibrariesResponse{
		Libraries: libs,
		Total:     len(libs),
	})
}

func (h *Handler) handleCreateLibrary(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.libraries == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library management unavailable")
		h.audit(w, r, principal, "library.create", "", http.StatusServiceUnavailable)
		return
	}
	var req CreateLibraryInput
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid library payload")
		h.audit(w, r, principal, "library.create", "", http.StatusBadRequest)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	req.StorageURI = strings.TrimSpace(req.StorageURI)
	if req.Name == "" || !isValidLibraryKind(req.Kind) || req.StorageURI == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name, valid kind (movie|tv|music|mixed), and storage_uri are required")
		h.audit(w, r, principal, "library.create", "name:"+req.Name, http.StatusBadRequest)
		return
	}
	created, err := h.libraries.CreateLibrary(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidStorageURI):
			writeError(w, http.StatusBadRequest, "invalid_storage_uri", err.Error())
			h.audit(w, r, principal, "library.create", "name:"+req.Name, http.StatusBadRequest)
		case errors.Is(err, ErrLibraryConflict):
			writeError(w, http.StatusConflict, "conflict", "library name already exists")
			h.audit(w, r, principal, "library.create", "name:"+req.Name, http.StatusConflict)
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to create library")
			h.audit(w, r, principal, "library.create", "name:"+req.Name, http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, http.StatusCreated, created)
	h.audit(w, r, principal, "library.create", fmt.Sprintf("library:%d", created.ID), http.StatusCreated)
}

func (h *Handler) handleUpdateLibrary(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.libraries == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library management unavailable")
		h.audit(w, r, principal, "library.update", "", http.StatusServiceUnavailable)
		return
	}
	libraryID, ok := parsePositiveID(r.PathValue("libraryId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid libraryId")
		h.audit(w, r, principal, "library.update", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("library:%d", libraryID)
	var req UpdateLibraryInput
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid library update payload")
		h.audit(w, r, principal, "library.update", target, http.StatusBadRequest)
		return
	}
	if req.Name == nil && req.DefaultOrderingScheme == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "at least one of name or default_ordering_scheme is required")
		h.audit(w, r, principal, "library.update", target, http.StatusBadRequest)
		return
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "name must not be empty")
			h.audit(w, r, principal, "library.update", target, http.StatusBadRequest)
			return
		}
		req.Name = &trimmed
	}
	if req.DefaultOrderingScheme != nil {
		scheme := strings.ToLower(strings.TrimSpace(*req.DefaultOrderingScheme))
		if !isValidOrderingScheme(scheme) {
			writeError(w, http.StatusBadRequest, "invalid_request", "default_ordering_scheme must be one of aired|dvd|absolute|custom")
			h.audit(w, r, principal, "library.update", target, http.StatusBadRequest)
			return
		}
		req.DefaultOrderingScheme = &scheme
	}
	updated, err := h.libraries.UpdateLibrary(r.Context(), libraryID, req)
	if err != nil {
		switch {
		case errors.Is(err, ErrLibraryNotFound):
			writeError(w, http.StatusNotFound, "not_found", "library not found")
			h.audit(w, r, principal, "library.update", target, http.StatusNotFound)
		case errors.Is(err, ErrLibraryConflict):
			writeError(w, http.StatusConflict, "conflict", "library name already exists")
			h.audit(w, r, principal, "library.update", target, http.StatusConflict)
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to update library")
			h.audit(w, r, principal, "library.update", target, http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, http.StatusOK, updated)
	h.audit(w, r, principal, "library.update", target, http.StatusOK)
}

func (h *Handler) handleDeleteLibrary(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.libraries == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library management unavailable")
		h.audit(w, r, principal, "library.delete", "", http.StatusServiceUnavailable)
		return
	}
	libraryID, ok := parsePositiveID(r.PathValue("libraryId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid libraryId")
		h.audit(w, r, principal, "library.delete", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("library:%d", libraryID)
	if err := h.libraries.DeleteLibrary(r.Context(), libraryID); err != nil {
		if errors.Is(err, ErrLibraryNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "library not found")
			h.audit(w, r, principal, "library.delete", target, http.StatusNotFound)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete library")
		h.audit(w, r, principal, "library.delete", target, http.StatusInternalServerError)
		return
	}
	if h.onLibraryDeleted != nil {
		h.onLibraryDeleted(libraryID)
	}
	w.WriteHeader(http.StatusNoContent)
	h.audit(w, r, principal, "library.delete", target, http.StatusNoContent)
}

func isValidLibraryKind(kind string) bool {
	switch kind {
	case "movie", "tv", "music", "mixed":
		return true
	default:
		return false
	}
}

func isValidOrderingScheme(scheme string) bool {
	switch scheme {
	case "aired", "dvd", "absolute", "custom":
		return true
	default:
		return false
	}
}
