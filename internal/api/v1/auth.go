package apiv1

import (
	"errors"
	"math"
	"net/http"
	"strconv"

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
			h.events.revokeSession(principal.SessionID, "logout")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to revoke session")
		return
	}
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
