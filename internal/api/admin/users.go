package adminapi

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
)

// UsersResponse is returned by GET /admin/v1/users.
type UsersResponse struct {
	Users      []identity.User `json:"users"`
	Total      int             `json:"total"`
	Limit      int             `json:"limit"`
	HasMore    bool            `json:"has_more"`
	NextCursor string          `json:"next_cursor,omitempty"`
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

// ResetPasswordRequest is the payload for POST /admin/v1/users/{userId}/password.
type ResetPasswordRequest struct {
	Password string `json:"password"`
}

// UserSessionSummary is a redacted active session view returned by
// GET /admin/v1/users/{userId}/sessions. It never exposes token_hash.
type UserSessionSummary struct {
	ID         int64     `json:"id"`
	ClientName string    `json:"client_name"`
	DeviceID   string    `json:"device_id"`
	Protocol   string    `json:"protocol"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

// UserSessionsResponse is returned by GET /admin/v1/users/{userId}/sessions.
type UserSessionsResponse struct {
	Sessions []UserSessionSummary `json:"sessions"`
	Total    int                  `json:"total"`
}

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	q := r.URL.Query()
	filter := identity.ListUsersFilter{
		Query:  strings.TrimSpace(q.Get("q")),
		Cursor: strings.TrimSpace(q.Get("cursor")),
		Limit:  identity.DefaultListUsersLimit,
	}

	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be a positive integer")
			return
		}
		if parsed > identity.MaxListUsersLimit {
			parsed = identity.MaxListUsersLimit
		}
		filter.Limit = parsed
	}

	if rawRole := strings.TrimSpace(q.Get("role")); rawRole != "" {
		role := identity.Role(strings.ToLower(rawRole))
		if !role.Valid() {
			writeError(w, http.StatusBadRequest, "invalid_request", "role must be admin or user")
			return
		}
		filter.Role = role
	}

	if rawStatus := strings.TrimSpace(q.Get("status")); rawStatus != "" {
		switch strings.ToLower(rawStatus) {
		case "active":
			disabled := false
			filter.Disabled = &disabled
		case "disabled":
			disabled := true
			filter.Disabled = &disabled
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", "status must be active or disabled")
			return
		}
	}

	page, err := h.identity.ListUsersPage(r.Context(), filter)
	if err != nil {
		if errors.Is(err, identity.ErrInvalidCursor) {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid pagination cursor")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list users")
		return
	}
	users := page.Users
	if users == nil {
		users = []identity.User{}
	}
	writeJSON(w, http.StatusOK, UsersResponse{
		Users:      users,
		Total:      len(users),
		Limit:      page.Limit,
		HasMore:    page.HasMore,
		NextCursor: page.NextCursor,
	})
}

func (h *Handler) handleCreateUser(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	var req CreateUserRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid create user payload")
		h.audit(w, r, principal, "user.create", "", http.StatusBadRequest)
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
			h.audit(w, r, principal, "user.create", "username:"+req.Username, http.StatusConflict)
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			h.audit(w, r, principal, "user.create", "username:"+req.Username, http.StatusBadRequest)
		}
		return
	}
	writeJSON(w, http.StatusCreated, user)
	h.audit(w, r, principal, "user.create", fmt.Sprintf("user:%d", user.ID), http.StatusCreated)
}

func (h *Handler) handleUpdateUserPolicy(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	userID, ok := parsePositiveID(r.PathValue("userId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid userId")
		h.audit(w, r, principal, "user.update_policy", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("user:%d", userID)
	var req UpdatePolicyRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid policy update payload")
		h.audit(w, r, principal, "user.update_policy", target, http.StatusBadRequest)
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
			h.audit(w, r, principal, "user.update_policy", target, http.StatusNotFound)
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			h.audit(w, r, principal, "user.update_policy", target, http.StatusBadRequest)
		}
		return
	}
	writeJSON(w, http.StatusOK, updated)
	h.audit(w, r, principal, "user.update_policy", target, http.StatusOK)
}

func (h *Handler) handleDisableUser(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	userID, ok := parsePositiveID(r.PathValue("userId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid userId")
		h.audit(w, r, principal, "user.disable", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("user:%d", userID)
	if err := h.identity.DisableUser(r.Context(), userID); err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			h.audit(w, r, principal, "user.disable", target, http.StatusNotFound)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to disable user")
		h.audit(w, r, principal, "user.disable", target, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	h.audit(w, r, principal, "user.disable", target, http.StatusNoContent)
}

func (h *Handler) handleEnableUser(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	userID, ok := parsePositiveID(r.PathValue("userId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid userId")
		h.audit(w, r, principal, "user.enable", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("user:%d", userID)
	if err := h.identity.EnableUser(r.Context(), userID); err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			h.audit(w, r, principal, "user.enable", target, http.StatusNotFound)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to enable user")
		h.audit(w, r, principal, "user.enable", target, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	h.audit(w, r, principal, "user.enable", target, http.StatusNoContent)
}

func (h *Handler) handleResetUserPassword(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	userID, ok := parsePositiveID(r.PathValue("userId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid userId")
		h.audit(w, r, principal, "user.reset_password", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("user:%d", userID)
	var req ResetPasswordRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid password reset payload")
		h.audit(w, r, principal, "user.reset_password", target, http.StatusBadRequest)
		return
	}
	if len(req.Password) < 8 {
		writeError(w, http.StatusBadRequest, "invalid_request", "password must be at least 8 characters")
		h.audit(w, r, principal, "user.reset_password", target, http.StatusBadRequest)
		return
	}
	if err := h.identity.ResetPassword(r.Context(), userID, req.Password); err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			h.audit(w, r, principal, "user.reset_password", target, http.StatusNotFound)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to reset password")
		h.audit(w, r, principal, "user.reset_password", target, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	h.audit(w, r, principal, "user.reset_password", target, http.StatusNoContent)
}

func (h *Handler) handleListUserSessions(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	userID, ok := parsePositiveID(r.PathValue("userId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid userId")
		return
	}
	sessions, err := h.identity.ListUserSessions(r.Context(), userID)
	if err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list user sessions")
		return
	}
	out := make([]UserSessionSummary, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, UserSessionSummary{
			ID:         s.ID,
			ClientName: s.ClientName,
			DeviceID:   s.DeviceID,
			Protocol:   s.Protocol,
			ExpiresAt:  s.ExpiresAt,
			LastSeenAt: s.LastSeenAt,
		})
	}
	writeJSON(w, http.StatusOK, UserSessionsResponse{
		Sessions: out,
		Total:    len(out),
	})
}

func (h *Handler) handleRevokeSession(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	sessionID, ok := parsePositiveID(r.PathValue("sessionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid sessionId")
		h.audit(w, r, principal, "session.revoke", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("session:%d", sessionID)
	if err := h.identity.RevokeSession(r.Context(), sessionID); err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "session not found")
			h.audit(w, r, principal, "session.revoke", target, http.StatusNotFound)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to revoke session")
		h.audit(w, r, principal, "session.revoke", target, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	h.audit(w, r, principal, "session.revoke", target, http.StatusNoContent)
}
