package httpedge

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
)

// SessionCookieName is the HttpOnly session cookie issued on login and accepted
// by HTTP auth middleware when no Authorization: Bearer header is sent.
const SessionCookieName = "goby_session"

// CSRFHeaderName is the non-safelisted custom header sent by first-party web
// clients on unsafe requests as defense-in-depth when proxies strip Origin and
// Sec-Fetch-Site headers.
const CSRFHeaderName = "X-Goby-CSRF"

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

type authedHandlerWithMeta func(w http.ResponseWriter, r *http.Request, principal identity.Principal, fromCookie bool)

// Authenticator provides unified Bearer, Admin, and static-token HTTP auth middlewares
// shared by /api/v1, /admin/v1, and /admin/v1/debug/pprof.
type Authenticator struct {
	Identity       *identity.Service
	MetricsToken   string
	WebhookToken   string
	TrustedProxies []string
}

// TrustedProxyMatcher matches direct peer addresses (r.RemoteAddr) against
// configured reverse-proxy IPs or CIDR prefixes so forwarding headers like
// X-Forwarded-Proto are trusted strictly from verified proxy hops.
type TrustedProxyMatcher struct {
	prefixes []netip.Prefix
}

// NewTrustedProxyMatcher parses IP addresses and CIDR prefixes into a reusable matcher.
func NewTrustedProxyMatcher(entries []string) TrustedProxyMatcher {
	return TrustedProxyMatcher{prefixes: identity.ParseTrustedProxyPrefixes(entries)}
}

// HasPrefixes reports whether any trusted reverse-proxy IPs or CIDRs are configured.
func (m TrustedProxyMatcher) HasPrefixes() bool {
	return len(m.prefixes) > 0
}

// ContainsRequest reports whether r.RemoteAddr belongs to a configured trusted proxy.
func (m TrustedProxyMatcher) ContainsRequest(r *http.Request) bool {
	if r == nil || len(m.prefixes) == 0 {
		return false
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return identity.IsTrustedProxyAddr(addr, m.prefixes)
}

// IsSecureRequest reports whether r arrived over direct TLS or via a trusted
// reverse proxy whose rightmost X-Forwarded-Proto value is "https".
func (m TrustedProxyMatcher) IsSecureRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if !m.ContainsRequest(r) {
		return false
	}
	return strings.EqualFold(rightmostForwardedProto(r), "https")
}

// EffectiveHost returns the request host for r (r.Host, falling back to
// r.URL.Host). Reverse proxies must preserve Host (e.g. Caddy default or Nginx
// `proxy_set_header Host $http_host`); untrusted X-Forwarded-Host headers are
// deliberately ignored to prevent host spoofing behind proxies that do not strip them.
func (m TrustedProxyMatcher) EffectiveHost(r *http.Request) string {
	if r == nil {
		return ""
	}
	if r.Host != "" {
		return r.Host
	}
	if r.URL != nil {
		return r.URL.Host
	}
	return ""
}

// ClientIP returns the canonical client IP for r, honoring X-Forwarded-For /
// X-Real-IP strictly when r.RemoteAddr belongs to a configured trusted proxy.
func (m TrustedProxyMatcher) ClientIP(r *http.Request) string {
	return identity.ClientIPWithTrustedProxies(r, m.prefixes)
}

// SetSessionCookie writes the HttpOnly, SameSite=Lax goby_session cookie on w,
// computing Secure from direct TLS or trusted reverse-proxy X-Forwarded-Proto.
func (m TrustedProxyMatcher) SetSessionCookie(w http.ResponseWriter, r *http.Request, token string, ttl time.Duration) {
	writeSessionCookie(w, token, ttl, m.IsSecureRequest(r))
}

// ClearSessionCookie expires the goby_session cookie on w, computing Secure
// from direct TLS or trusted reverse-proxy X-Forwarded-Proto.
func (m TrustedProxyMatcher) ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	clearSessionCookie(w, m.IsSecureRequest(r))
}

// ClearMatchingSessionCookie expires the goby_session cookie on w only when r
// authenticated via the session cookie (no Authorization: Bearer header) or
// when the browser's goby_session cookie matches the Bearer token being revoked.
func (m TrustedProxyMatcher) ClearMatchingSessionCookie(w http.ResponseWriter, r *http.Request) {
	if r == nil {
		return
	}
	if bearerTok, ok := ExtractBearerToken(r.Header.Get("Authorization")); ok {
		cookieTok, hasCookie := ExtractSessionCookie(r)
		if !hasCookie || subtle.ConstantTimeCompare([]byte(bearerTok), []byte(cookieTok)) != 1 {
			return
		}
	}
	m.ClearSessionCookie(w, r)
}

func rightmostForwardedProto(r *http.Request) string {
	vals := r.Header.Values("X-Forwarded-Proto")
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

// Wrap enforces mode automatically for next so declared OpMeta.Auth and runtime
// middleware stay guaranteed in sync. When queryParam is non-empty on AuthBearer
// routes (e.g. SSE EventSource), it falls back to that query parameter if no
// Authorization: Bearer header is present.
func (a Authenticator) Wrap(mode AuthMode, queryParam string, next AuthedHandler) http.HandlerFunc {
	return a.wrapWithMeta(mode, queryParam, func(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ bool) {
		next(w, r, principal)
	})
}

func (a Authenticator) wrapWithMeta(mode AuthMode, queryParam string, next authedHandlerWithMeta) http.HandlerFunc {
	switch mode {
	case "", AuthPublic, AuthMediaTicket:
		return func(w http.ResponseWriter, r *http.Request) {
			next(w, r, identity.Principal{}, false)
		}
	case AuthBearer:
		param := strings.TrimSpace(queryParam)
		return a.requireAuthWithExtractor(func(r *http.Request) (string, bool) {
			return resolveSessionToken(r, param)
		}, next)
	case AuthAdmin:
		return a.requireAdminWithMeta(next)
	case AuthAdminOrMetricsToken:
		return a.requireAdminOrStaticTokenWithMeta(a.MetricsToken, nil, next)
	case AuthAdminOrWebhookToken:
		return a.requireAdminOrStaticTokenWithMeta(a.WebhookToken, ExtractWebhookToken, next)
	default:
		panic(fmt.Sprintf("httpedge: unsupported AuthMode %q", mode))
	}
}

// ExtractSessionCookie returns the trimmed non-empty session cookie value if present.
func ExtractSessionCookie(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	c, err := r.Cookie(SessionCookieName)
	if err != nil {
		return "", false
	}
	tok := strings.TrimSpace(c.Value)
	if tok == "" {
		return "", false
	}
	return tok, true
}

// IsSecureRequest reports whether r arrived over direct HTTPS (TLS).
// Callers behind reverse proxies should use TrustedProxyMatcher.IsSecureRequest
// so untrusted clients cannot spoof X-Forwarded-Proto.
func IsSecureRequest(r *http.Request) bool {
	return r != nil && r.TLS != nil
}

// SetSessionCookie writes the HttpOnly, SameSite=Lax goby_session cookie on w.
func SetSessionCookie(w http.ResponseWriter, r *http.Request, token string, ttl time.Duration) {
	writeSessionCookie(w, token, ttl, IsSecureRequest(r))
}

func writeSessionCookie(w http.ResponseWriter, token string, ttl time.Duration, secure bool) {
	if w == nil {
		return
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		return
	}
	maxAge := int(ttl / time.Second)
	if maxAge <= 0 {
		maxAge = int((24 * time.Hour) / time.Second)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   maxAge,
	})
}

// ClearSessionCookie expires the goby_session cookie on w.
func ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	clearSessionCookie(w, IsSecureRequest(r))
}

func clearSessionCookie(w http.ResponseWriter, secure bool) {
	if w == nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
	})
}

func resolveSessionToken(r *http.Request, queryParam string) (token string, fromCookie bool) {
	if tok, ok := ExtractBearerToken(r.Header.Get("Authorization")); ok {
		return tok, false
	}
	if tok, ok := ExtractSessionCookie(r); ok {
		return tok, true
	}
	if queryParam != "" {
		if tok := strings.TrimSpace(r.URL.Query().Get(queryParam)); tok != "" {
			return tok, false
		}
	}
	return "", false
}

func isSafeHTTPMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

// validateCookieSameOrigin enforces strict same-origin CSRF protection for
// cookie-authenticated unsafe HTTP requests.
func validateCookieSameOrigin(r *http.Request, trusted TrustedProxyMatcher) bool {
	if r == nil {
		return false
	}
	secFetchVals := r.Header.Values("Sec-Fetch-Site")
	originVals := r.Header.Values("Origin")
	refererVals := r.Header.Values("Referer")
	csrfVals := r.Header.Values(CSRFHeaderName)
	if len(secFetchVals) > 1 || len(originVals) > 1 || len(refererVals) > 1 || len(csrfVals) > 1 {
		return false
	}

	secFetchSite := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	origin := strings.TrimSpace(r.Header.Get("Origin"))

	if secFetchSite != "" {
		if !strings.EqualFold(secFetchSite, "same-origin") {
			return false
		}
		if origin != "" {
			return matchesRequestOrigin(origin, r, true, trusted)
		}
		return true
	}

	if origin != "" {
		return matchesRequestOrigin(origin, r, true, trusted)
	}

	// Both Sec-Fetch-Site and Origin are absent: require either an exact
	// same-origin Referer or the non-safelisted X-Goby-CSRF: 1 header.
	if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
		return matchesRequestOrigin(referer, r, false, trusted)
	}
	return strings.TrimSpace(r.Header.Get(CSRFHeaderName)) == "1"
}

func matchesRequestOrigin(rawURL string, r *http.Request, strictOrigin bool, trusted TrustedProxyMatcher) bool {
	reqScheme := "http"
	if trusted.IsSecureRequest(r) {
		reqScheme = "https"
	}
	reqHost := trusted.EffectiveHost(r)
	wantHost, wantPort, ok := NormalizeHostPort(reqScheme, reqHost)
	if !ok {
		return false
	}

	if strictOrigin && strings.ContainsAny(rawURL, "?#%") {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil {
		return false
	}
	if strictOrigin && (u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "") {
		return false
	}
	gotScheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if gotScheme != reqScheme {
		return false
	}
	gotHost, gotPort, ok := NormalizeHostPort(gotScheme, u.Host)
	if !ok {
		return false
	}
	return gotHost == wantHost && gotPort == wantPort
}

// NormalizeHostPort validates and normalizes an HTTP/HTTPS host[:port] value,
// enforcing lowercase hostname syntax, valid bracketed IPv6 literals, and
// explicit numeric ports in [1, 65535].
func NormalizeHostPort(scheme, hostport string) (host, port string, ok bool) {
	if hostport == "" {
		return "", "", false
	}
	for i := 0; i < len(hostport); i++ {
		if hostport[i] <= 0x20 || hostport[i] >= 0x7f {
			return "", "", false
		}
	}
	hasPortDelimiter := false
	if strings.HasPrefix(hostport, "[") {
		if strings.HasSuffix(hostport, "]") {
			host = hostport[1 : len(hostport)-1]
		} else {
			var err error
			host, port, err = net.SplitHostPort(hostport)
			if err != nil {
				return "", "", false
			}
			hasPortDelimiter = true
		}
		if strings.ContainsAny(host, "[]") {
			return "", "", false
		}
		// Parse with netip.ParseAddr (without Unmap) so bracketed IPv4-mapped IPv6
		// addresses like [::ffff:127.0.0.1] keep distinct IPv6 form rather than
		// collapsing to bare IPv4 "127.0.0.1" (which browsers treat as cross-origin).
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", "", false
		}
		host = addr.String()
	} else if strings.Contains(hostport, ":") {
		var err error
		host, port, err = net.SplitHostPort(hostport)
		if err != nil {
			return "", "", false
		}
		hasPortDelimiter = true
	} else {
		host = hostport
	}

	host = strings.ToLower(host)
	if host == "" {
		return "", "", false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		if c <= 0x20 || c == 0x7f || c == '/' || c == '\\' || c == '@' || c == '?' || c == '#' || c == '%' || c == '[' || c == ']' {
			return "", "", false
		}
	}
	if hasPortDelimiter && port == "" {
		return "", "", false
	}
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return "", "", false
		}
	} else {
		if port[0] == '0' {
			return "", "", false
		}
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return "", "", false
			}
		}
		n, err := strconv.Atoi(port)
		if err != nil || n <= 0 || n > 65535 {
			return "", "", false
		}
		port = strconv.Itoa(n)
	}
	return host, port, true
}

// RequireAuth validates an Authorization: Bearer token or, when absent, the
// HttpOnly goby_session cookie via Identity.ResolveToken.
func (a Authenticator) RequireAuth(next AuthedHandler) http.HandlerFunc {
	return a.requireAuthWithExtractor(func(r *http.Request) (string, bool) {
		return resolveSessionToken(r, "")
	}, func(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ bool) {
		next(w, r, principal)
	})
}

// RequireAuthWithQueryParam validates an Authorization: Bearer token, falling back
// to the HttpOnly goby_session cookie and finally to the named URL query parameter
// (for cross-origin EventSource SSE clients).
func (a Authenticator) RequireAuthWithQueryParam(queryParam string, next AuthedHandler) http.HandlerFunc {
	param := strings.TrimSpace(queryParam)
	return a.requireAuthWithExtractor(func(r *http.Request) (string, bool) {
		return resolveSessionToken(r, param)
	}, func(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ bool) {
		next(w, r, principal)
	})
}

func (a Authenticator) requireAuthWithExtractor(extract func(*http.Request) (string, bool), next authedHandlerWithMeta) http.HandlerFunc {
	trusted := NewTrustedProxyMatcher(a.TrustedProxies)
	return func(w http.ResponseWriter, r *http.Request) {
		if a.Identity == nil {
			WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
			return
		}
		tok, fromCookie := extract(r)
		if tok == "" {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		if fromCookie && !isSafeHTTPMethod(r.Method) && !validateCookieSameOrigin(r, trusted) {
			WriteError(w, http.StatusForbidden, "csrf_rejected", "cross-origin cookie request rejected")
			return
		}
		principal, err := a.Identity.ResolveToken(r.Context(), tok)
		if err != nil {
			switch {
			case errors.Is(err, context.Canceled):
				return
			case errors.Is(err, identity.ErrDisabled):
				WriteError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
			case errors.Is(err, identity.ErrUnauthorized):
				WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session token")
			default:
				WriteError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
			}
			return
		}
		// Keep third-party compatibility protocol tokens (e.g. Emby) isolated from
		// native /api/v1 and /admin/v1 endpoints so Emby password auth (or any
		// session missing an explicit native protocol) cannot bypass Web Passkey
		// enforcement or manage Passkey credentials.
		if !strings.EqualFold(strings.TrimSpace(principal.Protocol), identity.DefaultProtocol) {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "session protocol not allowed on native endpoints")
			return
		}
		next(w, r, principal, fromCookie)
	}
}

// RequireAdmin validates a Bearer token and requires administrator privileges.
func (a Authenticator) RequireAdmin(next AuthedHandler) http.HandlerFunc {
	return a.requireAdminWithMeta(func(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ bool) {
		next(w, r, principal)
	})
}

func (a Authenticator) requireAdminWithMeta(next authedHandlerWithMeta) http.HandlerFunc {
	return a.requireAuthWithExtractor(func(r *http.Request) (string, bool) {
		return resolveSessionToken(r, "")
	}, func(w http.ResponseWriter, r *http.Request, principal identity.Principal, fromCookie bool) {
		if !principal.User.IsAdmin() {
			WriteError(w, http.StatusForbidden, "admin_required", "administrator privileges are required")
			return
		}
		next(w, r, principal, fromCookie)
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
	return a.requireAdminOrStaticTokenWithMeta(staticToken, extract, func(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ bool) {
		next(w, r, principal)
	})
}

func (a Authenticator) requireAdminOrStaticTokenWithMeta(
	staticToken string,
	extract func(*http.Request) (string, bool),
	next authedHandlerWithMeta,
) http.HandlerFunc {
	trimmed := strings.TrimSpace(staticToken)
	if extract == nil {
		extract = func(r *http.Request) (string, bool) {
			return ExtractBearerToken(r.Header.Get("Authorization"))
		}
	}
	adminChecked := a.requireAdminWithMeta(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if trimmed != "" {
			if tok, ok := extract(r); ok && subtle.ConstantTimeCompare([]byte(tok), []byte(trimmed)) == 1 {
				next(w, r, identity.Principal{}, false)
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
