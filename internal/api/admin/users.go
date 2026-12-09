package adminapi

import (
	"errors"
	"net/http"

	"github.com/moooyo/goby/internal/core/identity"
)

// UsersResponse is returned by GET /admin/v1/users.
type UsersResponse struct {
	Users []identity.User `json:"users"`
	Total int             `json:"total"`
}

// CreateUserRequest is the payload for POST /admin/v1/users.
type CreateUserRequest struct {
	Username          string         `json:"username"`
	Password          string         `json:"password"`
	Role              identity.Role  `json:"role,omitempty"`
	Disabled          bool           `json:"disabled,omitempty"`
	MaxParentalRating *int16         `json:"max_parental_rating,omitempty"`
	BlockedTags       []string       `json:"blocked_tags,omitempty"`
	MaxBitrateBPS     int64          `json:"max_bitrate_bps,omitempty"`
	MaxActiveSessions int            `json:"max_active_sessions,omitempty"`
	AllowTranscode    *bool          `json:"allow_transcode,omitempty"`
	AllowDownload     bool           `json:"allow_download,omitempty"`
	UIPrefs           map[string]any `json:"ui_prefs,omitempty"`
	AllowedLibraries  []int64        `json:"allowed_libraries,omitempty"`
}

// UpdatePolicyRequest is the payload for PATCH /admin/v1/users/{userId}/policy.
type UpdatePolicyRequest struct {
	Role              *identity.Role `json:"role,omitempty"`
	MaxParentalRating *int16         `json:"max_parental_rating,omitempty"`
	ClearMaxParental  bool           `json:"clear_max_parental,omitempty"`
	BlockedTags       *[]string      `json:"blocked_tags,omitempty"`
	MaxBitrateBPS     *int64         `json:"max_bitrate_bps,omitempty"`
	MaxActiveSessions *int           `json:"max_active_sessions,omitempty"`
	AllowTranscode    *bool          `json:"allow_transcode,omitempty"`
	AllowDownload     *bool          `json:"allow_download,omitempty"`
	UIPrefs           map[string]any `json:"ui_prefs,omitempty"`
	AllowedLibraries  *[]int64       `json:"allowed_libraries,omitempty"`
}

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	users, err := h.identity.ListUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list users")
		return
	}
	if users == nil {
		users = []identity.User{}
	}
	writeJSON(w, http.StatusOK, UsersResponse{
		Users: users,
		Total: len(users),
	})
}

func (h *Handler) handleCreateUser(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	var req CreateUserRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid create user payload")
		return
	}
	user, err := h.identity.CreateUser(r.Context(), identity.CreateUserInput{
		Username:          req.Username,
		Password:          req.Password,
		Role:              req.Role,
		Disabled:          req.Disabled,
		MaxParentalRating: req.MaxParentalRating,
		BlockedTags:       req.BlockedTags,
		MaxBitrateBPS:     req.MaxBitrateBPS,
		MaxActiveSessions: req.MaxActiveSessions,
		AllowTranscode:    req.AllowTranscode,
		AllowDownload:     req.AllowDownload,
		UIPrefs:           req.UIPrefs,
		AllowedLibraries:  req.AllowedLibraries,
	})
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrConflict):
			writeError(w, http.StatusConflict, "user_exists", "username already exists")
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		}
		return
	}
	writeJSON(w, http.StatusCreated, user)
}

func (h *Handler) handleUpdateUserPolicy(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	userID, ok := parsePositiveID(r.PathValue("userId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid userId")
		return
	}
	var req UpdatePolicyRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid policy update payload")
		return
	}
	updated, err := h.identity.UpdateUserPolicy(r.Context(), userID, identity.PolicyUpdate{
		Role:              req.Role,
		MaxParentalRating: req.MaxParentalRating,
		ClearMaxParental:  req.ClearMaxParental,
		BlockedTags:       req.BlockedTags,
		MaxBitrateBPS:     req.MaxBitrateBPS,
		MaxActiveSessions: req.MaxActiveSessions,
		AllowTranscode:    req.AllowTranscode,
		AllowDownload:     req.AllowDownload,
		UIPrefs:           req.UIPrefs,
		AllowedLibraries:  req.AllowedLibraries,
	})
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrNotFound):
			writeError(w, http.StatusNotFound, "not_found", "user not found")
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) handleDisableUser(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	userID, ok := parsePositiveID(r.PathValue("userId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid userId")
		return
	}
	if err := h.identity.DisableUser(r.Context(), userID); err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to disable user")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleRevokeSession(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	sessionID, ok := parsePositiveID(r.PathValue("sessionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid sessionId")
		return
	}
	if err := h.identity.RevokeSession(r.Context(), sessionID); err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "session not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to revoke session")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
