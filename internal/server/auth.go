package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/embydto"
	"github.com/moooyo/goby/internal/identity"
)

const sessionCookie = "goby_session"

type embyAuthEpochKey struct{}

func csrfToken(token string) string {
	sum := sha256.Sum256([]byte("goby:admin:csrf:" + token))
	return hex.EncodeToString(sum[:])
}

func (s *Server) sameOrigin(w http.ResponseWriter, r *http.Request) bool {
	for _, value := range r.Header.Values("Sec-Fetch-Site") {
		if strings.EqualFold(value, "cross-site") {
			apiError(w, r, 403, "origin_denied", "The request origin is not allowed.")
			return false
		}
	}
	origins := r.Header.Values("Origin")
	if len(origins) > 1 {
		apiError(w, r, 403, "origin_denied", "The request origin is not allowed.")
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.User != nil || origin != s.cfg.PublicURL && !s.directHTTPOriginAllowed(r, origin) {
			apiError(w, r, 403, "origin_denied", "The request origin is not allowed.")
			return false
		}
	}
	return true
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return s.authorizeAdmin(next, true)
}

// requirePassiveAdmin keeps the native access checks without recording activity.
func (s *Server) requirePassiveAdmin(next http.HandlerFunc) http.HandlerFunc {
	return s.authorizeAdmin(next, false)
}

func (s *Server) authorizeAdmin(next http.HandlerFunc, recordActivity bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookie)
		if err != nil || cookie.Value == "" {
			apiError(w, r, 401, "authentication_required", "Sign in as an administrator.")
			return
		}
		principal, err := s.identity.ResolveWithPeer(r.Context(), cookie.Value, "admin", s.policyClientAddress(r))
		if err != nil {
			s.identityError(w, r, err)
			return
		}
		if !principal.User.IsAdministrator {
			apiError(w, r, 403, "administrator_required", "Administrator access is required.")
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			if !s.sameOrigin(w, r) {
				return
			}
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(csrfToken(cookie.Value))) != 1 {
				apiError(w, r, 403, "csrf_invalid", "Refresh the session and try again.")
				return
			}
		}
		if recordActivity && time.Since(principal.LastSeenAt) >= identity.ClientSessionTouchInterval {
			if err := s.identity.TouchAdministratorActivity(r.Context(), principal); err != nil {
				s.identityError(w, r, err)
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey, principal)))
	}
}

func (s *Server) requireEmby(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, client, err := parseEmbyCredentials(r)
		if err != nil || token == "" {
			embyTextError(w, r, http.StatusUnauthorized, embyInvalidTokenMessage)
			return
		}
		peer := s.policyClientAddress(r)
		users, err := s.identity.ForPlaybackControl(r.Context())
		if err != nil {
			s.identityError(w, r, err)
			return
		}
		authEpoch := s.originals.currentAuthEpoch()
		principal, err := users.ResolveEmbyForClientWithPeer(r.Context(), token, client, peer)
		if err != nil {
			if errors.Is(err, identity.ErrInvalidInput) {
				apiError(w, r, http.StatusBadRequest, "invalid_client", "Check the client metadata and application key client-session limit.")
				return
			}
			s.identityError(w, r, err)
			return
		}
		// An explicit application client is bound, reauthorized and touched by
		// ResolveEmbyForClientWithPeer. Metadata-free media URLs restore their
		// persisted playback context before recording that context's activity.
		applicationActivityRecorded := principal.IsApplicationKey() && client != (identity.Client{})
		if principal.IsApplicationKey() {
			r = r.WithContext(context.WithValue(r.Context(), keyPlaybackBindingContextKey{}, &keyPlaybackBinding{}))
			if playID := playbackContextHint(r); playID != "" {
				principal, err = s.bindKeyPlaybackContext(r, principal, playID)
				if err != nil {
					s.identityError(w, r, err)
					return
				}
			}
		}
		if (principal.IsApplicationKey() && !applicationActivityRecorded) ||
			(!principal.IsApplicationKey() && time.Since(principal.LastSeenAt) >= identity.ClientSessionTouchInterval) {
			if err := users.TouchClientSessionFromAddress(r.Context(), principal, peer); err != nil {
				s.identityError(w, r, err)
				return
			}
		}
		ctx := context.WithValue(r.Context(), principalKey, principal)
		ctx = context.WithValue(ctx, embyAuthEpochKey{}, authEpoch)
		next(w, r.WithContext(ctx))
	}
}

func parseEmbyCredentials(r *http.Request) (string, identity.Client, error) {
	creds, err := embydto.ParseCredentials(r)
	if err != nil {
		return "", identity.Client{}, err
	}
	return creds.Token, identity.Client{
		Name:     creds.Client.Name,
		DeviceID: creds.Client.DeviceID,
		Device:   creds.Client.Device,
		Version:  creds.Client.Version,
	}, nil
}

type loginWindow struct {
	count   int
	expires time.Time
}
type loginLimiter struct {
	mu          sync.Mutex
	windows     map[string]loginWindow
	nextCleanup time.Time
}

func newLoginLimiter() *loginLimiter { return &loginLimiter{windows: map[string]loginWindow{}} }
func (l *loginLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.allowLocked(key, time.Now())
}

func (l *loginLimiter) allowLocked(key string, now time.Time) bool {
	// Bound maintenance even when denied requests retain a high-cardinality map.
	// Expired slots at capacity become eligible for cleanup within one second;
	// the next request performs the due pass. Existing addresses reset below.
	if len(l.windows) > 10000 && !now.Before(l.nextCleanup) {
		l.nextCleanup = now.Add(time.Second)
		for k, v := range l.windows {
			if now.After(v.expires) {
				delete(l.windows, k)
			}
		}
	}
	window, found := l.windows[key]
	if !found && len(l.windows) >= 20000 {
		return false
	}
	if now.After(window.expires) {
		window = loginWindow{expires: now.Add(time.Minute)}
	}
	window.count++
	l.windows[key] = window
	return window.count <= 10
}
func (s *Server) allowLogin(w http.ResponseWriter, r *http.Request) bool {
	host := s.clientAddress(r)
	if !s.limiter.allow(host) {
		w.Header().Set("Retry-After", "60")
		apiError(w, r, 429, "rate_limited", "Too many attempts. Try again in a minute.")
		return false
	}
	return true
}

// clientAddress walks a trusted proxy chain from the immediate peer toward the
// client. Headers from untrusted peers never influence authentication limits.
func (s *Server) clientAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	peer = peer.Unmap()
	trusted := func(address netip.Addr) bool {
		for _, prefix := range s.cfg.TrustedProxies {
			if prefix.Contains(address) {
				return true
			}
		}
		return false
	}
	if !trusted(peer) {
		return peer.String()
	}
	forwarded := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	if len(forwarded) > 32 {
		return peer.String()
	}
	current := peer
	for i := len(forwarded) - 1; i >= 0 && trusted(current); i-- {
		address, parseErr := netip.ParseAddr(strings.TrimSpace(forwarded[i]))
		if parseErr != nil {
			return peer.String()
		}
		current = address.Unmap()
	}
	return current.String()
}

// policyClientAddress uses the configured proxy trust boundary, but never
// treats an unknown or malformed forwarded client as the proxy's local IP.
// That conservative distinction prevents a remote-access policy bypass.
func (s *Server) policyClientAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	peer = peer.Unmap()
	trusted := func(address netip.Addr) bool {
		for _, prefix := range s.cfg.TrustedProxies {
			if prefix.Contains(address) {
				return true
			}
		}
		return false
	}
	if !trusted(peer) {
		return peer.String()
	}
	forwarded := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	if len(forwarded) > 32 {
		return ""
	}
	current := peer
	for index := len(forwarded) - 1; index >= 0 && trusted(current); index-- {
		address, err := netip.ParseAddr(strings.TrimSpace(forwarded[index]))
		if err != nil {
			return ""
		}
		current = address.Unmap()
	}
	return current.String()
}
