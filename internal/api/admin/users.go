package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/api/httpedge"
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

// UserPasskeysResponse is returned by GET /admin/v1/users/{userId}/passkeys.
type UserPasskeysResponse struct {
	Passkeys []identity.PasskeySummary `json:"passkeys"`
	Total    int                       `json:"total"`
}

func (h *Handler) handleListUsers(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody) (UsersResponse, error) {
	q := r.URL.Query()
	filter := identity.ListUsersFilter{
		Query:  strings.TrimSpace(q.Get("q")),
		Cursor: strings.TrimSpace(q.Get("cursor")),
		Limit:  identity.DefaultListUsersLimit,
	}

	limit, ok := httpedge.ParseIntQuery(r, "limit", identity.DefaultListUsersLimit, 0, identity.MaxListUsersLimit)
	if !ok || limit <= 0 {
		return UsersResponse{}, httpedge.BadRequest("limit must be a positive integer")
	}
	filter.Limit = limit

	if rawRole := strings.TrimSpace(q.Get("role")); rawRole != "" {
		role := identity.Role(strings.ToLower(rawRole))
		if !role.Valid() {
			return UsersResponse{}, httpedge.BadRequest("role must be admin or user")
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
			return UsersResponse{}, httpedge.BadRequest("status must be active or disabled")
		}
	}

	page, err := h.identity.ListUsersPage(r.Context(), filter)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return UsersResponse{}, err
		}
		if errors.Is(err, identity.ErrInvalidCursor) {
			return UsersResponse{}, httpedge.BadRequest("invalid pagination cursor")
		}
		return UsersResponse{}, httpedge.InternalError("failed to list users")
	}
	users := page.Users
	if users == nil {
		users = []identity.User{}
	}
	return UsersResponse{
		Users:      users,
		Total:      len(users),
		Limit:      page.Limit,
		HasMore:    page.HasMore,
		NextCursor: page.NextCursor,
	}, nil
}

func (h *Handler) handleCreateUser(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req CreateUserRequest, audit *httpedge.AuditScope) (identity.User, error) {
	audit.SetTarget("username:" + req.Username)
	if strings.TrimSpace(req.Username) == "" {
		return identity.User{}, httpedge.BadRequest("username must not be empty")
	}
	if req.Password == "" {
		return identity.User{}, httpedge.BadRequest("password must not be empty")
	}
	if len(req.Password) > 72 {
		return identity.User{}, httpedge.BadRequest("password must be at most 72 bytes")
	}
	if req.Role != "" && !req.Role.Valid() {
		return identity.User{}, httpedge.BadRequest("role must be admin or user")
	}
	if req.MaxBitrateBPS < 0 {
		return identity.User{}, httpedge.BadRequest("max_bitrate_bps must be >= 0")
	}
	if req.MaxActiveSessions < 0 {
		return identity.User{}, httpedge.BadRequest("max_active_sessions must be >= 0")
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
		case errors.Is(err, context.Canceled):
			return identity.User{}, err
		case errors.Is(err, identity.ErrConflict):
			return identity.User{}, httpedge.Conflict("user_exists", "username already exists")
		case errors.Is(err, bcrypt.ErrPasswordTooLong):
			return identity.User{}, httpedge.BadRequest("password must be at most 72 bytes")
		default:
			return identity.User{}, httpedge.InternalError("internal server error")
		}
	}
	audit.SetTarget(fmt.Sprintf("user:%d", user.ID))
	return user, nil
}

func (h *Handler) handleUpdateUserPolicy(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req UpdatePolicyRequest, audit *httpedge.AuditScope) (identity.User, error) {
	userID, ok := httpedge.ParsePositiveID(r.PathValue("userId"))
	if !ok {
		return identity.User{}, httpedge.BadRequest("invalid userId")
	}
	audit.SetTarget(fmt.Sprintf("user:%d", userID))
	if req.Role != nil && !req.Role.Valid() {
		return identity.User{}, httpedge.BadRequest("role must be admin or user")
	}
	if req.MaxBitrateBPS != nil && *req.MaxBitrateBPS < 0 {
		return identity.User{}, httpedge.BadRequest("max_bitrate_bps must be >= 0")
	}
	if req.MaxActiveSessions != nil && *req.MaxActiveSessions < 0 {
		return identity.User{}, httpedge.BadRequest("max_active_sessions must be >= 0")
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
		if errors.Is(err, context.Canceled) {
			return identity.User{}, err
		}
		if errors.Is(err, identity.ErrNotFound) {
			return identity.User{}, httpedge.NotFound("user not found")
		}
		return identity.User{}, httpedge.InternalError("internal server error")
	}
	return updated, nil
}

func (h *Handler) clearSelfSessionCookie(w http.ResponseWriter, r *http.Request, targetUserID, callerUserID int64) {
	if targetUserID == callerUserID {
		httpedge.NewTrustedProxyMatcher(h.trustedProxies).ClearMatchingSessionCookie(w, r)
	}
}

func (h *Handler) handleDisableUser(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (httpedge.NoBody, error) {
	userID, ok := httpedge.ParsePositiveID(r.PathValue("userId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid userId")
	}
	audit.SetTarget(fmt.Sprintf("user:%d", userID))
	if err := h.identity.DisableUser(r.Context(), userID); err != nil {
		if errors.Is(err, context.Canceled) {
			return httpedge.NoBody{}, err
		}
		if errors.Is(err, identity.ErrNotFound) {
			return httpedge.NoBody{}, httpedge.NotFound("user not found")
		}
		return httpedge.NoBody{}, httpedge.InternalError("failed to disable user")
	}
	h.clearSelfSessionCookie(w, r, userID, principal.User.ID)
	return httpedge.NoBody{}, nil
}

func (h *Handler) handleEnableUser(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (httpedge.NoBody, error) {
	userID, ok := httpedge.ParsePositiveID(r.PathValue("userId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid userId")
	}
	audit.SetTarget(fmt.Sprintf("user:%d", userID))
	if err := h.identity.EnableUser(r.Context(), userID); err != nil {
		if errors.Is(err, context.Canceled) {
			return httpedge.NoBody{}, err
		}
		if errors.Is(err, identity.ErrNotFound) {
			return httpedge.NoBody{}, httpedge.NotFound("user not found")
		}
		return httpedge.NoBody{}, httpedge.InternalError("failed to enable user")
	}
	return httpedge.NoBody{}, nil
}

func (h *Handler) handleResetUserPassword(w http.ResponseWriter, r *http.Request, principal identity.Principal, req ResetPasswordRequest, audit *httpedge.AuditScope) (httpedge.NoBody, error) {
	userID, ok := httpedge.ParsePositiveID(r.PathValue("userId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid userId")
	}
	audit.SetTarget(fmt.Sprintf("user:%d", userID))
	if len(req.Password) < 8 {
		return httpedge.NoBody{}, httpedge.BadRequest("password must be at least 8 characters")
	}
	if len(req.Password) > 72 {
		return httpedge.NoBody{}, httpedge.BadRequest("password must be at most 72 bytes")
	}
	if err := h.identity.ResetPassword(r.Context(), userID, req.Password); err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return httpedge.NoBody{}, err
		case errors.Is(err, identity.ErrNotFound):
			return httpedge.NoBody{}, httpedge.NotFound("user not found")
		case errors.Is(err, bcrypt.ErrPasswordTooLong):
			return httpedge.NoBody{}, httpedge.BadRequest("password must be at most 72 bytes")
		default:
			return httpedge.NoBody{}, httpedge.InternalError("failed to reset password")
		}
	}
	h.clearSelfSessionCookie(w, r, userID, principal.User.ID)
	return httpedge.NoBody{}, nil
}

func (h *Handler) handleListUserSessions(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody) (UserSessionsResponse, error) {
	userID, ok := httpedge.ParsePositiveID(r.PathValue("userId"))
	if !ok {
		return UserSessionsResponse{}, httpedge.BadRequest("invalid userId")
	}
	sessions, err := h.identity.ListUserSessions(r.Context(), userID)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return UserSessionsResponse{}, err
		}
		if errors.Is(err, identity.ErrNotFound) {
			return UserSessionsResponse{}, httpedge.NotFound("user not found")
		}
		return UserSessionsResponse{}, httpedge.InternalError("failed to list user sessions")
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
	return UserSessionsResponse{Sessions: out, Total: len(out)}, nil
}

func (h *Handler) handleRevokeSession(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (httpedge.NoBody, error) {
	sessionID, ok := httpedge.ParsePositiveID(r.PathValue("sessionId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid sessionId")
	}
	audit.SetTarget(fmt.Sprintf("session:%d", sessionID))
	if err := h.identity.RevokeSession(r.Context(), sessionID); err != nil {
		if errors.Is(err, context.Canceled) {
			return httpedge.NoBody{}, err
		}
		if errors.Is(err, identity.ErrNotFound) {
			return httpedge.NoBody{}, httpedge.NotFound("session not found")
		}
		return httpedge.NoBody{}, httpedge.InternalError("failed to revoke session")
	}
	if sessionID == principal.SessionID {
		httpedge.NewTrustedProxyMatcher(h.trustedProxies).ClearMatchingSessionCookie(w, r)
	}
	return httpedge.NoBody{}, nil
}

func (h *Handler) handleListUserPasskeys(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody) (UserPasskeysResponse, error) {
	userID, ok := httpedge.ParsePositiveID(r.PathValue("userId"))
	if !ok {
		return UserPasskeysResponse{}, httpedge.BadRequest("invalid userId")
	}
	passkeys, err := h.identity.ListUserPasskeys(r.Context(), userID)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return UserPasskeysResponse{}, err
		case errors.Is(err, identity.ErrNotFound):
			return UserPasskeysResponse{}, httpedge.NotFound("user not found")
		case errors.Is(err, identity.ErrPasskeyUnsupported):
			return UserPasskeysResponse{}, httpedge.ServiceUnavailable("passkey authentication unavailable")
		default:
			return UserPasskeysResponse{}, httpedge.InternalError("failed to list user passkeys")
		}
	}
	out := make([]identity.PasskeySummary, 0, len(passkeys))
	for _, pk := range passkeys {
		out = append(out, pk.Summary())
	}
	return UserPasskeysResponse{Passkeys: out, Total: len(out)}, nil
}

func (h *Handler) handleClearUserPasskeys(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (httpedge.NoBody, error) {
	userID, ok := httpedge.ParsePositiveID(r.PathValue("userId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid userId")
	}
	audit.SetTarget(fmt.Sprintf("user:%d", userID))
	if _, err := h.identity.ClearUserPasskeys(r.Context(), userID); err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return httpedge.NoBody{}, err
		case errors.Is(err, identity.ErrNotFound):
			return httpedge.NoBody{}, httpedge.NotFound("user not found")
		case errors.Is(err, identity.ErrPasskeyUnsupported):
			return httpedge.NoBody{}, httpedge.ServiceUnavailable("passkey authentication unavailable")
		default:
			return httpedge.NoBody{}, httpedge.InternalError("failed to clear user passkeys")
		}
	}
	h.clearSelfSessionCookie(w, r, userID, principal.User.ID)
	return httpedge.NoBody{}, nil
}
