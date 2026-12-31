package apiv1

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/identity"
)

// LoginRequest is the native credential payload for POST /api/v1/auth/login.
type LoginRequest struct {
	Username     string `json:"username"`
	Password     string `json:"password"`
	ClientName   string `json:"client_name,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
	RequireAdmin bool   `json:"require_admin,omitempty"`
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

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request, req LoginRequest) (LoginResponse, error) {
	if h.identity == nil {
		return LoginResponse{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	rawToken, principal, retryAfter, err := h.loginLimiter.AuthenticateWithClientIPOptions(
		r.Context(),
		h.identity,
		h.clientIP(r),
		req.Username,
		req.Password,
		req.ClientName,
		req.DeviceID,
		identity.DefaultProtocol,
		h.sessionTTL,
		identity.AuthenticateOptions{RequireAdmin: req.RequireAdmin},
	)
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrRateLimited):
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			return LoginResponse{}, httpedge.NewError(
				http.StatusTooManyRequests,
				"rate_limited",
				"too many failed login attempts; please try again later",
			).WithHeader("Retry-After", strconv.Itoa(secs))
		case errors.Is(err, identity.ErrPasskeyRequired):
			return LoginResponse{}, httpedge.NewError(
				http.StatusForbidden,
				"passkey_required",
				"this account requires passkey sign-in",
			)
		case errors.Is(err, identity.ErrAdminRequired):
			return LoginResponse{}, httpedge.NewError(
				http.StatusForbidden,
				"admin_required",
				"administrator privileges are required",
			)
		case errors.Is(err, identity.ErrUnauthorized):
			return LoginResponse{}, httpedge.Unauthorized("invalid username or password")
		case errors.Is(err, identity.ErrDisabled):
			return LoginResponse{}, httpedge.NewError(http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, context.Canceled):
			return LoginResponse{}, err
		case errors.Is(err, identity.ErrForbidden):
			return LoginResponse{}, httpedge.NewError(http.StatusForbidden, "session_limit_reached", "maximum active sessions reached")
		default:
			return LoginResponse{}, httpedge.InternalError("authentication failed")
		}
	}

	h.trustedProxies.SetSessionCookie(w, r, rawToken, h.sessionTTL)
	return LoginResponse{
		AccessToken: rawToken,
		TokenType:   "Bearer",
		SessionID:   principal.SessionID,
		User:        principal.User,
	}, nil
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (httpedge.NoBody, error) {
	if err := h.identity.RevokeSession(r.Context(), principal.SessionID); err != nil && !errors.Is(err, identity.ErrNotFound) {
		if errors.Is(err, context.Canceled) {
			return httpedge.NoBody{}, err
		}
		return httpedge.NoBody{}, httpedge.InternalError("failed to revoke session")
	}
	h.trustedProxies.ClearMatchingSessionCookie(w, r)
	return httpedge.NoBody{}, nil
}

func (h *Handler) handleMe(_ http.ResponseWriter, _ *http.Request, principal identity.Principal, _ httpedge.NoBody) (MeResponse, error) {
	return MeResponse{
		SessionID:  principal.SessionID,
		Protocol:   principal.Protocol,
		ClientName: principal.ClientName,
		DeviceID:   principal.DeviceID,
		User:       principal.User,
	}, nil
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

func (h *Handler) handleChangeOwnPassword(w http.ResponseWriter, r *http.Request, principal identity.Principal, req ChangePasswordRequest) (LoginResponse, error) {
	if req.CurrentPassword == "" || len(req.NewPassword) < 8 {
		return LoginResponse{}, httpedge.BadRequest("current_password is required and new_password must be at least 8 characters")
	}
	if len(req.NewPassword) > 72 {
		return LoginResponse{}, httpedge.BadRequest("new_password must be at most 72 bytes")
	}
	var pwAttempt identity.LoginAttempt
	if h.loginLimiter != nil {
		clientIP := h.clientIP(r)
		var (
			ok         bool
			retryAfter time.Duration
		)
		pwAttempt, ok, retryAfter = h.loginLimiter.BeginAttemptTracked(clientIP, principal.User.Username)
		if !ok {
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			return LoginResponse{}, httpedge.NewError(
				http.StatusTooManyRequests,
				"rate_limited",
				"too many failed password attempts; please try again later",
			).WithHeader("Retry-After", strconv.Itoa(secs))
		}
	}
	rawToken, nextPrincipal, err := h.identity.ChangeOwnPasswordWithSession(
		r.Context(),
		principal.User.ID,
		principal.SessionID,
		req.CurrentPassword,
		req.NewPassword,
		principal.ClientName,
		principal.DeviceID,
		principal.Protocol,
		h.sessionTTL,
	)
	if err != nil {
		if h.loginLimiter != nil {
			if errors.Is(err, identity.ErrUnauthorized) || errors.Is(err, identity.ErrDisabled) {
				h.loginLimiter.RecordFailureTracked(pwAttempt)
			} else {
				h.loginLimiter.EndAttemptTracked(pwAttempt)
			}
		}
		switch {
		case errors.Is(err, context.Canceled):
			return LoginResponse{}, err
		case errors.Is(err, identity.ErrSessionRevoked), errors.Is(err, identity.ErrNotFound):
			return LoginResponse{}, httpedge.Unauthorized("session is no longer active")
		case errors.Is(err, identity.ErrUnauthorized):
			return LoginResponse{}, httpedge.NewError(http.StatusUnauthorized, "invalid_password", "current password is incorrect")
		case errors.Is(err, identity.ErrDisabled):
			return LoginResponse{}, httpedge.NewError(http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, bcrypt.ErrPasswordTooLong):
			return LoginResponse{}, httpedge.BadRequest("new_password must be at most 72 bytes")
		default:
			return LoginResponse{}, httpedge.InternalError("internal server error")
		}
	}
	if h.loginLimiter != nil {
		h.loginLimiter.RecordSuccessTracked(pwAttempt)
	}
	h.trustedProxies.SetSessionCookie(w, r, rawToken, h.sessionTTL)
	return LoginResponse{
		AccessToken: rawToken,
		TokenType:   "Bearer",
		SessionID:   nextPrincipal.SessionID,
		User:        nextPrincipal.User,
	}, nil
}

func (h *Handler) handleUpdateOwnPreferences(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req UpdatePreferencesRequest) (MeResponse, error) {
	if req.UIPrefs == nil {
		return MeResponse{}, httpedge.BadRequest("ui_prefs object is required")
	}
	updated, err := h.identity.UpdateOwnPreferences(r.Context(), principal.User.ID, principal.SessionID, req.UIPrefs)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return MeResponse{}, err
		case errors.Is(err, identity.ErrDisabled):
			return MeResponse{}, httpedge.NewError(http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, identity.ErrSessionRevoked), errors.Is(err, identity.ErrNotFound):
			return MeResponse{}, httpedge.Unauthorized("session is no longer active")
		case isUIPrefsValidationError(err):
			return MeResponse{}, httpedge.BadRequest(err.Error())
		default:
			return MeResponse{}, httpedge.InternalError("internal server error")
		}
	}
	return MeResponse{
		SessionID:  principal.SessionID,
		Protocol:   principal.Protocol,
		ClientName: principal.ClientName,
		DeviceID:   principal.DeviceID,
		User:       updated,
	}, nil
}

func isUIPrefsValidationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "identity: ui_prefs ") || strings.HasPrefix(msg, "identity: marshal ui_prefs:")
}

func (h *Handler) handleListOwnSessions(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (UserSessionsResponse, error) {
	sessions, err := h.identity.ListOwnSessions(r.Context(), principal.User.ID, principal.SessionID)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return UserSessionsResponse{}, err
		case errors.Is(err, identity.ErrDisabled):
			return UserSessionsResponse{}, httpedge.NewError(http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, identity.ErrSessionRevoked), errors.Is(err, identity.ErrNotFound):
			return UserSessionsResponse{}, httpedge.Unauthorized("session is no longer active")
		default:
			return UserSessionsResponse{}, httpedge.InternalError("failed to list user sessions")
		}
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
	return UserSessionsResponse{
		CurrentSessionID: principal.SessionID,
		Sessions:         out,
	}, nil
}

func (h *Handler) handleRevokeOwnSession(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (httpedge.NoBody, error) {
	sessionID, ok := httpedge.ParsePositiveID(r.PathValue("sessionId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid sessionId")
	}
	if err := h.identity.RevokeOwnSession(r.Context(), principal.User.ID, sessionID, principal.SessionID); err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return httpedge.NoBody{}, err
		case errors.Is(err, identity.ErrSessionRevoked):
			return httpedge.NoBody{}, httpedge.Unauthorized("session is no longer active")
		case errors.Is(err, identity.ErrDisabled):
			return httpedge.NoBody{}, httpedge.NewError(http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, identity.ErrNotFound):
			return httpedge.NoBody{}, httpedge.NotFound("session not found")
		default:
			return httpedge.NoBody{}, httpedge.InternalError("failed to revoke session")
		}
	}
	if sessionID == principal.SessionID {
		h.trustedProxies.ClearMatchingSessionCookie(w, r)
	}
	return httpedge.NoBody{}, nil
}
