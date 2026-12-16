package httpedge

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/identity"
)

// AuthMode declares the authentication mechanism enforced by a registered HTTP operation.
type AuthMode string

const (
	AuthPublic              AuthMode = "public"
	AuthBearer              AuthMode = "bearer"
	AuthAdmin               AuthMode = "admin"
	AuthAdminOrMetricsToken AuthMode = "admin_or_metrics_token"
	AuthAdminOrWebhookToken AuthMode = "admin_or_webhook_token"
	AuthMediaTicket         AuthMode = "media_ticket"
)

// AuthedHandler handles an authenticated HTTP request with a resolved identity principal.
type AuthedHandler func(w http.ResponseWriter, r *http.Request, principal identity.Principal)

// Authenticator provides unified Bearer, Admin, and static-token HTTP auth middlewares
// shared by /api/v1, /admin/v1, and /admin/v1/debug/pprof.
type Authenticator struct {
	Identity     *identity.Service
	MetricsToken string
	WebhookToken string
}

// Wrap enforces mode automatically for next so declared OpMeta.Auth and runtime
// middleware stay guaranteed in sync. When queryParam is non-empty on AuthBearer
// routes (e.g. SSE EventSource), it falls back to that query parameter if no
// Authorization: Bearer header is present.
func (a Authenticator) Wrap(mode AuthMode, queryParam string, next AuthedHandler) http.HandlerFunc {
	switch mode {
	case "", AuthPublic, AuthMediaTicket:
		return func(w http.ResponseWriter, r *http.Request) {
			next(w, r, identity.Principal{})
		}
	case AuthBearer:
		if strings.TrimSpace(queryParam) != "" {
			return a.RequireAuthWithQueryParam(queryParam, next)
		}
		return a.RequireAuth(next)
	case AuthAdmin:
		return a.RequireAdmin(next)
	case AuthAdminOrMetricsToken:
		return a.RequireAdminOrStaticToken(a.MetricsToken, nil, next)
	case AuthAdminOrWebhookToken:
		return a.RequireAdminOrStaticToken(a.WebhookToken, ExtractWebhookToken, next)
	default:
		panic(fmt.Sprintf("httpedge: unsupported AuthMode %q", mode))
	}
}

// RequireAuth validates an Authorization: Bearer token via Identity.ResolveToken.
func (a Authenticator) RequireAuth(next AuthedHandler) http.HandlerFunc {
	return a.requireAuthWithExtractor(func(r *http.Request) (string, bool) {
		return ExtractBearerToken(r.Header.Get("Authorization"))
	}, next)
}

// RequireAuthWithQueryParam validates an Authorization: Bearer token or, when absent,
// falls back to the named URL query parameter (used for browser EventSource SSE feeds).
func (a Authenticator) RequireAuthWithQueryParam(queryParam string, next AuthedHandler) http.HandlerFunc {
	param := strings.TrimSpace(queryParam)
	return a.requireAuthWithExtractor(func(r *http.Request) (string, bool) {
		if tok, ok := ExtractBearerToken(r.Header.Get("Authorization")); ok {
			return tok, true
		}
		if param != "" {
			if tok := strings.TrimSpace(r.URL.Query().Get(param)); tok != "" {
				return tok, true
			}
		}
		return "", false
	}, next)
}

func (a Authenticator) requireAuthWithExtractor(extract func(*http.Request) (string, bool), next AuthedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.Identity == nil {
			WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
			return
		}
		tok, ok := extract(r)
		if !ok {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		principal, err := a.Identity.ResolveToken(r.Context(), tok)
		if err != nil {
			switch {
			case errors.Is(err, identity.ErrDisabled):
				WriteError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
			case errors.Is(err, identity.ErrUnauthorized):
				WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session token")
			default:
				WriteError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
			}
			return
		}
		next(w, r, principal)
	}
}

// RequireAdmin validates a Bearer token and requires administrator privileges.
func (a Authenticator) RequireAdmin(next AuthedHandler) http.HandlerFunc {
	return a.RequireAuth(func(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
		if !principal.User.IsAdmin() {
			WriteError(w, http.StatusForbidden, "admin_required", "administrator privileges are required")
			return
		}
		next(w, r, principal)
	})
}

// RequireAdminOrStaticToken authorizes requests presenting a constant-time match
// against staticToken (extracted via extract, defaulting to Bearer Authorization)
// or falls back to RequireAdmin.
func (a Authenticator) RequireAdminOrStaticToken(
	staticToken string,
	extract func(*http.Request) (string, bool),
	next AuthedHandler,
) http.HandlerFunc {
	trimmed := strings.TrimSpace(staticToken)
	if extract == nil {
		extract = func(r *http.Request) (string, bool) {
			return ExtractBearerToken(r.Header.Get("Authorization"))
		}
	}
	adminChecked := a.RequireAdmin(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if trimmed != "" {
			if tok, ok := extract(r); ok && subtle.ConstantTimeCompare([]byte(tok), []byte(trimmed)) == 1 {
				next(w, r, identity.Principal{})
				return
			}
		}
		adminChecked(w, r)
	}
}

// ExtractWebhookToken extracts a webhook credential from Authorization: Bearer,
// X-Webhook-Token, or X-Api-Key headers.
func ExtractWebhookToken(r *http.Request) (string, bool) {
	if tok, ok := ExtractBearerToken(r.Header.Get("Authorization")); ok {
		return tok, true
	}
	for _, hdr := range []string{"X-Webhook-Token", "X-Api-Key"} {
		if tok := strings.TrimSpace(r.Header.Get(hdr)); tok != "" {
			return tok, true
		}
	}
	return "", false
}
