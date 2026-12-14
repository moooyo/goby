package apiv1

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
)

// LoginRequest is the native credential payload for POST /api/v1/auth/login.
type LoginRequest struct {
	Username   string `json:"username"`
	Password   string `json:"password"`
	ClientName string `json:"client_name,omitempty"`
	DeviceID   string `json:"device_id,omitempty"`
}

// LoginResponse returns an opaque bearer access token and authenticated user profile.
type LoginResponse struct {
	AccessToken string        `json:"access_token"`
	TokenType   string        `json:"token_type"`
	SessionID   int64         `json:"session_id"`
	User        identity.User `json:"user"`
}

// MeResponse describes the currently authenticated session and user.
type MeResponse struct {
	SessionID  int64         `json:"session_id"`
	Protocol   string        `json:"protocol"`
	ClientName string        `json:"client_name,omitempty"`
	DeviceID   string        `json:"device_id,omitempty"`
	User       identity.User `json:"user"`
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if h.identity == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
		return
	}
	var req LoginRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid login payload")
		return
	}
	clientIP := h.loginLimiter.ClientIP(r)
	if h.loginLimiter != nil {
		if ok, retryAfter := h.loginLimiter.Allow(clientIP, req.Username); !ok {
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many failed login attempts; please try again later")
			return
		}
	}
	rawToken, principal, err := h.identity.Authenticate(
		r.Context(),
		req.Username,
		req.Password,
		req.ClientName,
		req.DeviceID,
		identity.DefaultProtocol,
		h.sessionTTL,
	)
	if err != nil {
		if h.loginLimiter != nil && (errors.Is(err, identity.ErrUnauthorized) || errors.Is(err, identity.ErrDisabled)) {
			h.loginLimiter.RecordFailure(clientIP, req.Username)
		}
		switch {
		case errors.Is(err, identity.ErrUnauthorized):
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid username or password")
		case errors.Is(err, identity.ErrDisabled):
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, identity.ErrForbidden):
			writeError(w, http.StatusForbidden, "session_limit_reached", "maximum active sessions reached")
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
		}
		return
	}
	if h.loginLimiter != nil {
		h.loginLimiter.RecordSuccess(clientIP, req.Username)
	}

	writeJSON(w, http.StatusOK, LoginResponse{
		AccessToken: rawToken,
		TokenType:   "Bearer",
		SessionID:   principal.SessionID,
		User:        principal.User,
	})
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if err := h.identity.RevokeSession(r.Context(), principal.SessionID); err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			h.playbackFacade.ReleaseLogin(r.Context(), principal.User.ID, principal.SessionID)
			h.events.revokeSession(principal.SessionID, "logout")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to revoke session")
		return
	}
	h.playbackFacade.ReleaseLogin(r.Context(), principal.User.ID, principal.SessionID)
	h.events.revokeSession(principal.SessionID, "logout")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleMe(w http.ResponseWriter, _ *http.Request, principal identity.Principal) {
	writeJSON(w, http.StatusOK, MeResponse{
		SessionID:  principal.SessionID,
		Protocol:   principal.Protocol,
		ClientName: principal.ClientName,
		DeviceID:   principal.DeviceID,
		User:       principal.User,
	})
}

// ChangePasswordRequest carries credentials for POST /api/v1/auth/me/password.
type ChangePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// UpdatePreferencesRequest carries user UI/playback preferences for PATCH /api/v1/auth/me/preferences.
type UpdatePreferencesRequest struct {
	UIPrefs map[string]any `json:"ui_prefs"`
}

// UserSessionItem describes one active login session owned by the authenticated user.
type UserSessionItem struct {
	ID         int64     `json:"id"`
	Protocol   string    `json:"protocol"`
	ClientName string    `json:"client_name,omitempty"`
	DeviceID   string    `json:"device_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	IsCurrent  bool      `json:"is_current"`
}

// UserSessionsResponse wraps all active login sessions for the current user.
type UserSessionsResponse struct {
	CurrentSessionID int64             `json:"current_session_id"`
	Sessions         []UserSessionItem `json:"sessions"`
}

func (h *Handler) handleChangeOwnPassword(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	var req ChangePasswordRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid password payload")
		return
	}
	if req.CurrentPassword == "" || len(req.NewPassword) < 8 {
		writeError(w, http.StatusBadRequest, "invalid_request", "current_password is required and new_password must be at least 8 characters")
		return
	}
	if err := h.identity.ChangeOwnPassword(r.Context(), principal.User.ID, req.CurrentPassword, req.NewPassword); err != nil {
		switch {
		case errors.Is(err, identity.ErrUnauthorized):
			writeError(w, http.StatusUnauthorized, "invalid_password", "current password is incorrect")
		case errors.Is(err, identity.ErrDisabled):
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		}
		return
	}
	// Mint a fresh replacement session for this device while all prior sessions stay revoked.
	rawToken, nextPrincipal, err := h.identity.Authenticate(
		r.Context(),
		principal.User.Username,
		req.NewPassword,
		principal.ClientName,
		principal.DeviceID,
		principal.Protocol,
		h.sessionTTL,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "password updated, but failed to issue replacement session")
		return
	}
	writeJSON(w, http.StatusOK, LoginResponse{
		AccessToken: rawToken,
		TokenType:   "Bearer",
		SessionID:   nextPrincipal.SessionID,
		User:        nextPrincipal.User,
	})
}

func (h *Handler) handleUpdateOwnPreferences(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	var req UpdatePreferencesRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid preferences payload")
		return
	}
	if req.UIPrefs == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "ui_prefs object is required")
		return
	}
	updated, err := h.identity.UpdateOwnPreferences(r.Context(), principal.User.ID, req.UIPrefs)
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrDisabled):
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, identity.ErrNotFound):
			writeError(w, http.StatusNotFound, "not_found", "user not found")
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, MeResponse{
		SessionID:  principal.SessionID,
		Protocol:   principal.Protocol,
		ClientName: principal.ClientName,
		DeviceID:   principal.DeviceID,
		User:       updated,
	})
}

func (h *Handler) handleListOwnSessions(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	sessions, err := h.identity.ListUserSessions(r.Context(), principal.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list user sessions")
		return
	}
	out := make([]UserSessionItem, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, UserSessionItem{
			ID:         s.ID,
			Protocol:   s.Protocol,
			ClientName: s.ClientName,
			DeviceID:   s.DeviceID,
			CreatedAt:  s.CreatedAt,
			LastSeenAt: s.LastSeenAt,
			ExpiresAt:  s.ExpiresAt,
			IsCurrent:  s.ID == principal.SessionID,
		})
	}
	writeJSON(w, http.StatusOK, UserSessionsResponse{
		CurrentSessionID: principal.SessionID,
		Sessions:         out,
	})
}

func (h *Handler) handleRevokeOwnSession(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	sessionID, ok := parsePositiveID(r.PathValue("sessionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid sessionId")
		return
	}
	if err := h.identity.RevokeOwnSession(r.Context(), principal.User.ID, sessionID); err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "session not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to revoke session")
		return
	}
	h.playbackFacade.ReleaseLogin(r.Context(), principal.User.ID, sessionID)
	h.events.revokeSession(sessionID, "session_revoked")
	w.WriteHeader(http.StatusNoContent)
}
