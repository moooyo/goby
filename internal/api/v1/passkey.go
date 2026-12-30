package apiv1

import (
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/identity"
)

const passkeyRateLimitBucket = "__passkey__"

// PasskeyChallengeResponse carries a single-use challenge ID and WebAuthn
// creation/request options JSON for Passkey ceremonies.
type PasskeyChallengeResponse struct {
	ChallengeID string          `json:"challenge_id"`
	Options     json.RawMessage `json:"options"`
}

// BeginPasskeyLoginRequest is the optional payload for POST /api/v1/auth/passkeys/login/begin.
type BeginPasskeyLoginRequest struct{}

// FinishPasskeyLoginRequest carries a browser Passkey assertion response for
// POST /api/v1/auth/passkeys/login/finish.
type FinishPasskeyLoginRequest struct {
	ChallengeID string          `json:"challenge_id"`
	Credential  json.RawMessage `json:"credential"`
	ClientName  string          `json:"client_name,omitempty"`
	DeviceID    string          `json:"device_id,omitempty"`
}

// BeginPasskeyRegistrationRequest is the optional payload for
// POST /api/v1/auth/me/passkeys/register/begin.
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
	host := strings.TrimSpace(r.Host)
	if h.trustedProxies.ContainsRequest(r) {
		if fh := rightmostForwardedHost(r); fh != "" {
			host = fh
		}
	}
	host = strings.TrimSpace(host)
	if host == "" || strings.ContainsAny(host, " \t\r\n/@") {
		return "", ""
	}

	scheme := "http"
	if h.trustedProxies.IsSecureRequest(r) {
		scheme = "https"
	}

	hostname := host
	port := ""
	if hPart, pPart, err := net.SplitHostPort(host); err == nil {
		hostname = hPart
		port = pPart
	} else {
		hostname = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	}
	hostname = strings.ToLower(strings.TrimSpace(hostname))
	if hostname == "" {
		return "", ""
	}

	canonicalHost := host
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		if strings.Contains(hostname, ":") {
			canonicalHost = "[" + hostname + "]"
		} else {
			canonicalHost = hostname
		}
	} else if port != "" {
		if strings.Contains(hostname, ":") {
			canonicalHost = "[" + hostname + "]:" + port
		} else {
			canonicalHost = hostname + ":" + port
		}
	} else if strings.Contains(hostname, ":") {
		canonicalHost = "[" + hostname + "]"
	} else {
		canonicalHost = hostname
	}

	return hostname, scheme + "://" + canonicalHost
}

func rightmostForwardedHost(r *http.Request) string {
	vals := r.Header.Values("X-Forwarded-Host")
	for i := len(vals) - 1; i >= 0; i-- {
		parts := strings.Split(vals[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			if p := strings.TrimSpace(parts[j]); p != "" {
				return p
			}
		}
	}
	return ""
}

func (h *Handler) handleBeginPasskeyLogin(_ http.ResponseWriter, r *http.Request, _ BeginPasskeyLoginRequest) (PasskeyChallengeResponse, error) {
	if h.webAuthn == nil || h.identity == nil {
		return PasskeyChallengeResponse{}, httpedge.ServiceUnavailable("identity service unavailable")
	}
	if h.loginLimiter != nil {
		clientIP := h.loginLimiter.ClientIP(r)
		if ok, retryAfter := h.loginLimiter.Allow(clientIP, passkeyRateLimitBucket); !ok {
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			return PasskeyChallengeResponse{}, httpedge.NewError(
				http.StatusTooManyRequests,
				"rate_limited",
				"too many failed login attempts; please try again later",
			).WithHeader("Retry-After", strconv.Itoa(secs))
		}
		h.loginLimiter.EndAttempt(clientIP, passkeyRateLimitBucket)
	}

	rpID, origin := h.resolveWebAuthnRP(r)
	challengeID, options, err := h.webAuthn.BeginLogin(rpID, origin)
	if err != nil {
		return PasskeyChallengeResponse{}, mapPasskeyError(err)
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
	if strings.TrimSpace(req.ChallengeID) == "" || len(req.Credential) == 0 {
		return LoginResponse{}, httpedge.BadRequest("challenge_id and credential are required")
	}

	var clientIP string
	if h.loginLimiter != nil {
		clientIP = h.loginLimiter.ClientIP(r)
		if ok, retryAfter := h.loginLimiter.Allow(clientIP, passkeyRateLimitBucket); !ok {
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			return LoginResponse{}, httpedge.NewError(
				http.StatusTooManyRequests,
				"rate_limited",
				"too many failed login attempts; please try again later",
			).WithHeader("Retry-After", strconv.Itoa(secs))
		}
	}

	rpID, origin := h.resolveWebAuthnRP(r)
	rawToken, principal, err := h.webAuthn.FinishLogin(
		r.Context(),
		req.ChallengeID,
		req.Credential,
		rpID,
		origin,
		req.ClientName,
		req.DeviceID,
		h.sessionTTL,
	)
	if err != nil {
		if h.loginLimiter != nil {
			if errors.Is(err, identity.ErrUnauthorized) || errors.Is(err, identity.ErrDisabled) || errors.Is(err, identity.ErrPasskeyChallengeInvalid) {
				h.loginLimiter.RecordFailure(clientIP, passkeyRateLimitBucket)
			} else {
				h.loginLimiter.EndAttempt(clientIP, passkeyRateLimitBucket)
			}
		}
		return LoginResponse{}, mapPasskeyError(err)
	}
	if h.loginLimiter != nil {
		h.loginLimiter.RecordSuccess(clientIP, passkeyRateLimitBucket)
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
		return PasskeysResponse{}, mapPasskeyError(err)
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
		return PasskeyChallengeResponse{}, mapPasskeyError(err)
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
	if strings.TrimSpace(req.ChallengeID) == "" || len(req.Credential) == 0 {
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
		return identity.PasskeySummary{}, mapPasskeyError(err)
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
		return httpedge.NoBody{}, mapPasskeyError(err)
	}
	return httpedge.NoBody{}, nil
}

func mapPasskeyError(err error) error {
	switch {
	case errors.Is(err, identity.ErrPasskeyChallengeInvalid):
		return httpedge.NewError(http.StatusUnauthorized, "invalid_challenge", "passkey challenge is invalid or expired")
	case errors.Is(err, identity.ErrUnauthorized):
		return httpedge.Unauthorized("passkey verification failed")
	case errors.Is(err, identity.ErrDisabled):
		return httpedge.NewError(http.StatusForbidden, "user_disabled", "user account is disabled")
	case errors.Is(err, identity.ErrConflict):
		return httpedge.Conflict("passkey_exists", "passkey is already registered")
	case errors.Is(err, identity.ErrPasskeyLimitReached):
		return httpedge.BadRequest("maximum number of passkeys reached for this account")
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
