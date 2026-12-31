package apiv1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/identity"
)

func isEmptyJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// PasskeyChallengeResponse carries a single-use challenge ID and WebAuthn
// creation/request options JSON for Passkey ceremonies.
type PasskeyChallengeResponse struct {
	ChallengeID string          `json:"challenge_id"`
	Options     json.RawMessage `json:"options"`
}

// BeginPasskeyLoginRequest is the JSON object payload ("{}") for
// POST /api/v1/auth/passkeys/login/begin; an empty body with
// Content-Type: application/json is also accepted.
type BeginPasskeyLoginRequest struct{}

// FinishPasskeyLoginRequest carries a browser Passkey assertion response for
// POST /api/v1/auth/passkeys/login/finish.
type FinishPasskeyLoginRequest struct {
	ChallengeID  string          `json:"challenge_id"`
	Credential   json.RawMessage `json:"credential"`
	ClientName   string          `json:"client_name,omitempty"`
	DeviceID     string          `json:"device_id,omitempty"`
	RequireAdmin bool            `json:"require_admin,omitempty"`
}

// BeginPasskeyRegistrationRequest is the JSON object payload ("{}") for
// POST /api/v1/auth/me/passkeys/register/begin; an empty body with
// Content-Type: application/json is also accepted.
type BeginPasskeyRegistrationRequest struct{}

// FinishPasskeyRegistrationRequest carries a browser Passkey attestation
// response and display label for POST /api/v1/auth/me/passkeys/register/finish.
type FinishPasskeyRegistrationRequest struct {
	ChallengeID string          `json:"challenge_id"`
	Name        string          `json:"name,omitempty"`
	Credential  json.RawMessage `json:"credential"`
}

// PasskeysResponse wraps all Passkeys bound to the authenticated user.
type PasskeysResponse struct {
	Passkeys []identity.PasskeySummary `json:"passkeys"`
}

func (h *Handler) resolveWebAuthnRP(r *http.Request) (rpID, origin string) {
	if r == nil {
		return "", ""
	}
	scheme := "http"
	if h.trustedProxies.IsSecureRequest(r) {
		scheme = "https"
	}
	hostname, port, ok := httpedge.NormalizeHostPort(scheme, h.trustedProxies.EffectiveHost(r))
	if !ok {
		return "", ""
	}

	formattedHost := hostname
	if strings.Contains(hostname, ":") {
		formattedHost = "[" + hostname + "]"
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		return hostname, scheme + "://" + formattedHost
	}
	return hostname, scheme + "://" + formattedHost + ":" + port
}

func (h *Handler) clientIP(r *http.Request) string {
	if h.loginLimiter != nil && h.loginLimiter.HasTrustedProxies() {
		if ip := h.loginLimiter.ClientIP(r); ip != "" {
			return ip
		}
	}
	if h.trustedProxies.HasPrefixes() {
		return h.trustedProxies.ClientIP(r)
	}
	if h.loginLimiter != nil {
		if ip := h.loginLimiter.ClientIP(r); ip != "" {
			return ip
		}
	}
	return h.trustedProxies.ClientIP(r)
}

func (h *Handler) handleBeginPasskeyLogin(_ http.ResponseWriter, r *http.Request, _ BeginPasskeyLoginRequest) (PasskeyChallengeResponse, error) {
	if h.webAuthn == nil || h.identity == nil {
		return PasskeyChallengeResponse{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	clientIP := h.clientIP(r)
	if h.loginLimiter != nil {
		if blocked, retryAfter := h.loginLimiter.IsIPBlocked(clientIP); blocked {
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			return PasskeyChallengeResponse{}, httpedge.NewError(
				http.StatusTooManyRequests,
				"rate_limited",
				"too many failed login attempts; please try again later",
			).WithHeader("Retry-After", strconv.Itoa(secs))
		}
	}

	rpID, origin := h.resolveWebAuthnRP(r)
	challengeID, options, err := h.webAuthn.BeginLogin(rpID, origin, clientIP)
	if err != nil {
		return PasskeyChallengeResponse{}, mapPasskeyLoginError(err)
	}
	return PasskeyChallengeResponse{
		ChallengeID: challengeID,
		Options:     options,
	}, nil
}

func (h *Handler) handleFinishPasskeyLogin(w http.ResponseWriter, r *http.Request, req FinishPasskeyLoginRequest) (LoginResponse, error) {
	if h.webAuthn == nil || h.identity == nil {
		return LoginResponse{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	if strings.TrimSpace(req.ChallengeID) == "" || isEmptyJSONValue(req.Credential) {
		return LoginResponse{}, httpedge.BadRequest("challenge_id and credential are required")
	}

	clientIP := h.clientIP(r)
	var ipAttempt identity.LoginAttempt
	if h.loginLimiter != nil {
		var (
			ok         bool
			retryAfter time.Duration
		)
		ipAttempt, ok, retryAfter = h.loginLimiter.AllowIPTracked(clientIP)
		if !ok {
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			return LoginResponse{}, httpedge.NewError(
				http.StatusTooManyRequests,
				"rate_limited",
				"too many failed login attempts; please try again later",
			).WithHeader("Retry-After", strconv.Itoa(secs))
		}
	}

	rpID, origin := h.resolveWebAuthnRP(r)
	rawToken, principal, err := h.webAuthn.FinishLoginWithOptions(
		r.Context(),
		req.ChallengeID,
		req.Credential,
		rpID,
		origin,
		req.ClientName,
		req.DeviceID,
		h.sessionTTL,
		identity.AuthenticateOptions{RequireAdmin: req.RequireAdmin},
	)
	if err != nil {
		if h.loginLimiter != nil {
			if errors.Is(err, identity.ErrUnauthorized) ||
				errors.Is(err, identity.ErrDisabled) ||
				errors.Is(err, identity.ErrAdminRequired) ||
				errors.Is(err, identity.ErrPasskeyChallengeInvalid) ||
				errors.Is(err, identity.ErrPasskeyCloned) {
				h.loginLimiter.RecordFailureTracked(ipAttempt)
			} else {
				h.loginLimiter.EndAttemptTracked(ipAttempt)
			}
		}
		return LoginResponse{}, mapPasskeyLoginError(err)
	}
	if h.loginLimiter != nil {
		h.loginLimiter.RecordIPSuccessForUser(ipAttempt, principal.User.Username)
	}
	h.trustedProxies.SetSessionCookie(w, r, rawToken, h.sessionTTL)
	return LoginResponse{
		AccessToken: rawToken,
		TokenType:   "Bearer",
		SessionID:   principal.SessionID,
		User:        principal.User,
	}, nil
}

func (h *Handler) handleListOwnPasskeys(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (PasskeysResponse, error) {
	if h.identity == nil {
		return PasskeysResponse{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	passkeys, err := h.identity.ListUserPasskeys(r.Context(), principal.User.ID)
	if err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			return PasskeysResponse{}, httpedge.Unauthorized("session has been revoked")
		}
		return PasskeysResponse{}, mapPasskeyRegistrationError(err)
	}
	out := make([]identity.PasskeySummary, 0, len(passkeys))
	for _, pk := range passkeys {
		out = append(out, pk.Summary())
	}
	return PasskeysResponse{Passkeys: out}, nil
}

func (h *Handler) handleBeginPasskeyRegistration(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ BeginPasskeyRegistrationRequest) (PasskeyChallengeResponse, error) {
	if h.webAuthn == nil || h.identity == nil {
		return PasskeyChallengeResponse{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	rpID, origin := h.resolveWebAuthnRP(r)
	challengeID, options, err := h.webAuthn.BeginRegistration(r.Context(), principal.User, rpID, origin)
	if err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			return PasskeyChallengeResponse{}, httpedge.Unauthorized("session has been revoked")
		}
		return PasskeyChallengeResponse{}, mapPasskeyRegistrationError(err)
	}
	return PasskeyChallengeResponse{
		ChallengeID: challengeID,
		Options:     options,
	}, nil
}

func (h *Handler) handleFinishPasskeyRegistration(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req FinishPasskeyRegistrationRequest) (identity.PasskeySummary, error) {
	if h.webAuthn == nil || h.identity == nil {
		return identity.PasskeySummary{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	if strings.TrimSpace(req.ChallengeID) == "" || isEmptyJSONValue(req.Credential) {
		return identity.PasskeySummary{}, httpedge.BadRequest("challenge_id and credential are required")
	}
	rpID, origin := h.resolveWebAuthnRP(r)
	created, err := h.webAuthn.FinishRegistration(
		r.Context(),
		principal.User,
		req.ChallengeID,
		req.Name,
		req.Credential,
		rpID,
		origin,
	)
	if err != nil {
		return identity.PasskeySummary{}, mapPasskeyRegistrationError(err)
	}
	return created.Summary(), nil
}

func (h *Handler) handleDeleteOwnPasskey(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (httpedge.NoBody, error) {
	if h.identity == nil {
		return httpedge.NoBody{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	passkeyID, ok := httpedge.ParsePositiveID(r.PathValue("passkeyId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid passkeyId")
	}
	if err := h.identity.DeleteOwnPasskey(r.Context(), principal.User.ID, passkeyID); err != nil {
		return httpedge.NoBody{}, mapPasskeyRegistrationError(err)
	}
	return httpedge.NoBody{}, nil
}

func mapPasskeyLoginError(err error) error {
	switch {
	case errors.Is(err, identity.ErrPasskeyChallengeInvalid):
		return httpedge.NewError(http.StatusUnauthorized, "invalid_challenge", "passkey challenge is invalid or expired")
	case errors.Is(err, identity.ErrUnauthorized), errors.Is(err, identity.ErrNotFound):
		return httpedge.Unauthorized("passkey verification failed")
	case errors.Is(err, identity.ErrPasskeyCloned):
		return httpedge.NewError(http.StatusForbidden, "passkey_cloned", "passkey authenticator counter anomaly detected; please contact an administrator")
	case errors.Is(err, identity.ErrDisabled):
		return httpedge.NewError(http.StatusForbidden, "user_disabled", "user account is disabled")
	case errors.Is(err, identity.ErrAdminRequired):
		return httpedge.NewError(http.StatusForbidden, "admin_required", "administrator privileges are required")
	case errors.Is(err, identity.ErrForbidden):
		return httpedge.NewError(http.StatusForbidden, "session_limit_reached", "maximum active sessions reached")
	case errors.Is(err, identity.ErrRateLimited):
		secs := 30
		var rlErr *identity.PasskeyRateLimitError
		if errors.As(err, &rlErr) && rlErr.RetryAfter > 0 {
			secs = max(int(math.Ceil(rlErr.RetryAfter.Seconds())), 1)
		}
		return httpedge.NewError(
			http.StatusTooManyRequests,
			"rate_limited",
			"too many active passkey login ceremonies; please try again later",
		).WithHeader("Retry-After", strconv.Itoa(secs))
	case errors.Is(err, identity.ErrPasskeyOriginInvalid):
		return httpedge.BadRequest("unable to determine valid WebAuthn origin for request")
	case errors.Is(err, identity.ErrPasskeyUnsupported):
		return httpedge.ServiceUnavailable("passkey authentication unavailable")
	case errors.Is(err, context.Canceled):
		return err
	default:
		return httpedge.InternalError("passkey login failed")
	}
}

func mapPasskeyRegistrationError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, identity.ErrSessionRevoked):
		return httpedge.Unauthorized("session has been revoked")
	case errors.Is(err, identity.ErrPasskeyChallengeInvalid):
		return httpedge.NewError(http.StatusBadRequest, "invalid_challenge", "passkey registration challenge is invalid or expired")
	case errors.Is(err, identity.ErrUnauthorized):
		return httpedge.NewError(http.StatusBadRequest, "attestation_failed", "passkey registration verification failed")
	case errors.Is(err, identity.ErrDisabled):
		return httpedge.NewError(http.StatusForbidden, "user_disabled", "user account is disabled")
	case errors.Is(err, identity.ErrConflict):
		return httpedge.Conflict("passkey_exists", "passkey is already registered")
	case errors.Is(err, identity.ErrPasskeyLimitReached):
		return httpedge.BadRequest("maximum number of passkeys reached for this account")
	case errors.Is(err, identity.ErrRateLimited):
		secs := 30
		var rlErr *identity.PasskeyRateLimitError
		if errors.As(err, &rlErr) && rlErr.RetryAfter > 0 {
			secs = max(int(math.Ceil(rlErr.RetryAfter.Seconds())), 1)
		}
		return httpedge.NewError(
			http.StatusTooManyRequests,
			"rate_limited",
			"too many active passkey registration ceremonies; please try again later",
		).WithHeader("Retry-After", strconv.Itoa(secs))
	case errors.Is(err, identity.ErrPasskeyOriginInvalid):
		return httpedge.BadRequest("unable to determine valid WebAuthn origin for request")
	case errors.Is(err, identity.ErrNotFound):
		return httpedge.NotFound("passkey not found")
	case errors.Is(err, identity.ErrPasskeyUnsupported):
		return httpedge.ServiceUnavailable("passkey authentication unavailable")
	default:
		return httpedge.InternalError("passkey operation failed")
	}
}
