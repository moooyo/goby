package emby

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/compat"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

const (
	// DefaultListenAddr is the standard Emby HTTP listen address.
	DefaultListenAddr = ":8096"

	// DefaultVersion is the advertised Emby-compatible server version string.
	DefaultVersion = "4.8.10.0"

	// TicksPerMillisecond converts canonical millisecond timestamps/durations to
	// Emby's 100-nanosecond tick unit (1 ms = 10,000 ticks) exclusively at the edge.
	TicksPerMillisecond int64 = 10_000

	// maxEmbyJSONBodyBytes caps JSON request bodies accepted by Emby compatibility
	// endpoints (including unauthenticated /Users/AuthenticateByName) to prevent OOM DoS.
	maxEmbyJSONBodyBytes int64 = 1 << 20
)

func decodeEmbyJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return io.EOF
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxEmbyJSONBodyBytes)).Decode(dst)
	if allowEmpty && errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func writeEmbyDecodeError(w http.ResponseWriter, err error, badReqMsg string) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeEmbyError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	writeEmbyError(w, http.StatusBadRequest, badReqMsg)
}

// Config configures the first-class Emby playback & consumption protocol adapter.
type Config struct {
	ServerID                  string
	ServerName                string
	Version                   string
	ListenAddr                string
	TicketTTL                 time.Duration
	ServerVideoCodecs         []string
	ServerVideoCodecsProvider func() []string
	GridDurationMS            int64
	TrustedProxies            []string

	Identity            *identity.Service
	LoginRateLimiter    *identity.LoginRateLimiter
	Catalog             *catalog.Service
	Collections         *collections.Service
	Playstate           *playstate.Service
	MediaPlane          *mediaplane.Service
	Diagnostics         *playback.DecisionLog
	ObserveMediaRequest func(method string, status int, dur time.Duration, recordHistogram bool)
	ReleaseSession      func(sessionID int64)
	Now                 func() time.Time
}

// Adapter implements compat.Adapter for the Emby playback & consumption protocol.
// Legacy Emby administration, plugin, and server-management endpoints are
// intentionally excluded (handled exclusively by Goby's native /admin/v1).
type Adapter struct {
	serverID   string
	serverName string
	version    string
	listenAddr string
	ticketTTL  time.Duration

	identity            *identity.Service
	loginLimiter        *identity.LoginRateLimiter
	catalog             *catalog.Service
	collections         *collections.Service
	playstate           *playstate.Service
	mediaPlane          *mediaplane.Service
	diagnostics         *playback.DecisionLog
	observeMediaRequest func(method string, status int, dur time.Duration, recordHistogram bool)
	releaseSession      func(sessionID int64)
	playbackFacade      *playback.SessionFacade
	now                 func() time.Time

	handler http.Handler
}

var _ compat.Adapter = (*Adapter)(nil)

// NewAdapter constructs an Emby consumption protocol adapter.
func NewAdapter(cfg Config) *Adapter {
	ticketTTL := cfg.TicketTTL
	if ticketTTL <= 0 {
		ticketTTL = ticket.DefaultTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	loginLimiter := cfg.LoginRateLimiter
	if loginLimiter == nil {
		rlCfg := identity.DefaultLoginRateLimiterConfig()
		rlCfg.Now = nowFn
		loginLimiter = identity.NewLoginRateLimiter(rlCfg)
	}

	var ticketMinter playback.TicketMinter
	if cfg.MediaPlane != nil {
		ticketMinter = cfg.MediaPlane
	}
	a := &Adapter{
		serverID:       firstNonEmpty(cfg.ServerID, idcodec.EncodeHex32(1)),
		serverName:     firstNonEmpty(cfg.ServerName, "Goby"),
		version:        firstNonEmpty(cfg.Version, DefaultVersion),
		listenAddr:     firstNonEmpty(cfg.ListenAddr, DefaultListenAddr),
		ticketTTL:      ticketTTL,
		identity:       cfg.Identity,
		loginLimiter:   loginLimiter,
		catalog:             cfg.Catalog,
		collections:         cfg.Collections,
		playstate:           cfg.Playstate,
		mediaPlane:          cfg.MediaPlane,
		diagnostics:         cfg.Diagnostics,
		observeMediaRequest: cfg.ObserveMediaRequest,
		releaseSession:      cfg.ReleaseSession,
		now:                 nowFn,
		playbackFacade: playback.NewSessionFacade(playback.FacadeConfig{
			Catalog:                   cfg.Catalog,
			Playstate:                 cfg.Playstate,
			Tickets:                   ticketMinter,
			Diagnostics:               cfg.Diagnostics,
			ReleaseSession:            cfg.ReleaseSession,
			ServerVideoCodecs:         cfg.ServerVideoCodecs,
			ServerVideoCodecsProvider: cfg.ServerVideoCodecsProvider,
			GridDurationMS:            cfg.GridDurationMS,
			TicketTTL:                 ticketTTL,
			Now:                       nowFn,
		}),
	}
	a.handler = a.buildHandler()
	return a
}

// Name returns the unique protocol adapter name ("emby").
func (a *Adapter) Name() string { return "emby" }

// SetOnDemandProber attaches a playback-boundary fallback prober invoked only
// when Emby PlaybackInfo targets an asset still in probe_source='pending'.
func (a *Adapter) SetOnDemandProber(fn func(ctx context.Context, detail *catalog.ItemDetail) bool) {
	if a != nil && a.playbackFacade != nil {
		a.playbackFacade.SetOnDemandProber(fn)
	}
}

// DefaultListenAddr returns the default HTTP bind address (":8096").
func (a *Adapter) DefaultListenAddr() string { return a.listenAddr }

// Handler returns the HTTP handler serving Emby consumption routes (plus direct
// /media/v1/ ticketed delivery when MediaPlane is configured).
func (a *Adapter) Handler() http.Handler { return a.handler }

// Start is a no-op for the stateless single-instance Emby adapter.
func (a *Adapter) Start(_ context.Context) error { return nil }

// Close is a no-op for the stateless single-instance Emby adapter.
func (a *Adapter) Close() error { return nil }

func (a *Adapter) buildHandler() http.Handler {
	mux := http.NewServeMux()
	auth := func(pat string, h http.HandlerFunc) { mux.Handle(pat, a.requireAuth(h)) }

	// Public identification, ping, branding & authentication.
	mux.HandleFunc("GET /emby/system/ping", a.handleSystemPing)
	mux.HandleFunc("POST /emby/system/ping", a.handleSystemPing)
	mux.HandleFunc("GET /emby/system/info/public", a.handleSystemInfoPublic)
	mux.HandleFunc("GET /emby/branding/configuration", a.handleBrandingConfiguration)
	auth("GET /emby/system/info", a.handleSystemInfo)
	mux.HandleFunc("GET /emby/users/public", a.handleUsersPublic)
	auth("GET /emby/users/me", a.handleGetCurrentUser)
	auth("GET /emby/users/{userId}", a.handleGetUser)
	mux.HandleFunc("POST /emby/users/authenticatebyname", a.handleAuthenticateByName)

	// WebSocket keep-alive endpoints.
	auth("GET /emby/embywebsocket", a.handleWebSocket)
	auth("GET /emby/socket", a.handleWebSocket)

	// Catalog & browse consumption endpoints (authenticated).
	auth("GET /emby/users/{userId}/views", a.handleUserViews)
	auth("GET /emby/users/{userId}/items/counts", a.handleItemCounts)
	auth("GET /emby/items/counts", a.handleItemCounts)
	auth("GET /emby/users/{userId}/items/latest", a.handleUserItemsLatest)
	auth("GET /emby/users/{userId}/items/resume", a.handleUserItemsResume)
	auth("GET /emby/shows/nextup", a.handleShowsNextUp)
	auth("GET /emby/items", a.handleUserItemsOrCollections)
	auth("GET /emby/items/filters", a.handleItemsFilters)
	auth("GET /emby/genres", a.handleListEntities("genre", "Genre"))
	auth("GET /emby/persons", a.handleListEntities("person", "Person"))
	auth("GET /emby/studios", a.handleListEntities("studio", "Studio"))
	auth("GET /emby/users/{userId}/items", a.handleUserItemsOrCollections)
	auth("GET /emby/users/{userId}/items/{itemId}", a.handleUserItemDetailOrCollection)
	auth("GET /emby/items/{itemId}", a.handleUserItemDetailOrCollection)
	auth("GET /emby/users/{userId}/items/{itemId}/intros", a.handleEmptyUserItems(false))
	auth("GET /emby/users/{userId}/items/{itemId}/specialfeatures", a.handleEmptyUserItems(true))
	auth("GET /emby/users/{userId}/items/{itemId}/localtrailers", a.handleEmptyUserItems(true))
	auth("GET /emby/items/{itemId}/similar", a.handleItemSimilar)
	auth("GET /emby/movies/{itemId}/similar", a.handleItemSimilar)
	auth("GET /emby/shows/{itemId}/similar", a.handleItemSimilar)
	auth("GET /emby/displaypreferences/{displayPreferencesId}", a.handleGetDisplayPreferences)
	auth("POST /emby/displaypreferences/{displayPreferencesId}", handleNoContent)

	// Read-only Collections (BoxSets) & Playlists.
	auth("GET /emby/playlists/{collectionId}/items", a.handleGetPlaylistItems)
	auth("GET /emby/items/{itemId}/ancestors", a.handleItemAncestors)
	auth("GET /emby/items/{itemId}/thememedia", a.handleItemThemeMedia)
	auth("GET /emby/mediasegments/{itemId}", a.handleMediaSegments)
	auth("GET /emby/episode/{itemId}/introtimestamps", a.handleEpisodeIntroTimestamps)
	auth("GET /emby/shows/{seriesId}/seasons", a.handleShowSeasons)
	auth("GET /emby/shows/{seriesId}/episodes", a.handleShowEpisodes)
	auth("GET /emby/search/hints", a.handleSearchHints)

	// Playback negotiation, subtitle delivery & in-process zero-copy mediaplane delegation.
	auth("POST /emby/items/{itemId}/playbackinfo", a.handlePlaybackInfo)
	auth("GET /emby/items/{itemId}/playbackinfo", a.handlePlaybackInfo)
	auth("GET /emby/items/{itemId}/download", a.handleItemDownload)
	auth("GET /emby/items/{itemId}/file", a.handleItemDownload)
	mux.HandleFunc("GET /emby/items/{itemId}/trickplay.bif", a.handleTrickplayBIF)
	mux.HandleFunc("GET /emby/videos/{itemId}/trickplay.bif", a.handleTrickplayBIF)
	mux.HandleFunc("GET /emby/videos/{itemId}/index.bif", a.handleTrickplayBIF)
	mux.HandleFunc("GET /emby/videos/{itemId}/trickplay/{width}/{bifFile}", a.handleTrickplayBIF)
	auth("GET /emby/videos/{itemId}/{streamFile}", a.handleVideoStream)
	auth("GET /emby/audio/{itemId}/{streamFile}", a.handleAudioStream)
	auth("HEAD /emby/audio/{itemId}/{streamFile}", a.handleAudioStream)
	auth("DELETE /emby/videos/activeencodings", a.handleDeleteActiveEncodings)
	mux.HandleFunc("GET /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("HEAD /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("GET /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{startPosTicks}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("HEAD /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{startPosTicks}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("GET /emby/items/{itemId}/images/{imageType}", a.handleItemImage)
	mux.HandleFunc("HEAD /emby/items/{itemId}/images/{imageType}", a.handleItemImage)
	mux.HandleFunc("GET /emby/items/{itemId}/images/{imageType}/{imageIndex}", a.handleItemImage)
	mux.HandleFunc("HEAD /emby/items/{itemId}/images/{imageType}/{imageIndex}", a.handleItemImage)

	// Playstate write-through & active sessions.
	auth("POST /emby/sessions/logout", a.handleSessionLogout)
	auth("POST /emby/sessions/playing", a.handlePlaybackHeartbeat)
	auth("POST /emby/sessions/playing/progress", a.handlePlaybackHeartbeat)
	auth("POST /emby/sessions/playing/stopped", a.handleSessionPlayingStopped)
	auth("POST /emby/users/{userId}/playeditems/{itemId}", a.handleSetWatched(true))
	auth("DELETE /emby/users/{userId}/playeditems/{itemId}", a.handleSetWatched(false))
	auth("POST /emby/users/{userId}/favoriteitems/{itemId}", a.handleSetFavorite(true))
	auth("DELETE /emby/users/{userId}/favoriteitems/{itemId}", a.handleSetFavorite(false))
	auth("GET /emby/sessions", a.handleGetSessions)
	auth("POST /emby/sessions/capabilities", handleNoContent)
	auth("POST /emby/sessions/capabilities/full", handleNoContent)
	auth("POST /emby/sessions/{sessionId}/playing/{command}", a.handleRemotePlayCommand)

	var mpHandler http.Handler
	if a.mediaPlane != nil {
		mpHandler = a.mediaPlane.Handler()
	}
	return canonicalizeEmbyPath(mux, mpHandler)
}

// canonicalizeEmbyPath routes /media/v1/* directly to the stateless mediaplane
// handler (preserving exact path casing and skipping Emby auth), and normalizes
// both /emby/... and bare /... Emby paths in arbitrary casing to lowercase /emby/...
func canonicalizeEmbyPath(embyMux, mediaPlaneHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origPath := r.URL.Path
		if strings.HasPrefix(origPath, "/media/v1/") {
			if mediaPlaneHandler != nil {
				mediaPlaneHandler.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
			return
		}

		canon := normalizeEmbyPath(origPath)
		if canon == origPath {
			embyMux.ServeHTTP(w, r)
			return
		}
		// Routing only rewrites the URL. Share the read-only headers and
		// body instead of cloning the whole request on every media range.
		r2 := r.WithContext(r.Context())
		u := *r.URL
		u.Path = canon
		u.RawPath = ""
		r2.URL = &u
		embyMux.ServeHTTP(w, r2)
	})
}

func normalizeEmbyPath(p string) string {
	if p == "" {
		return "/emby/"
	}
	lower := strings.ToLower(p)
	for strings.Contains(lower, "//") {
		lower = strings.ReplaceAll(lower, "//", "/")
	}
	if !strings.HasPrefix(lower, "/") {
		lower = "/" + lower
	}
	if len(lower) > 1 && strings.HasSuffix(lower, "/") {
		lower = strings.TrimRight(lower, "/")
	}
	if lower == "/emby" {
		return "/emby/"
	}
	if strings.HasPrefix(lower, "/emby/") {
		return lower
	}
	return "/emby" + lower
}

type principalCtxKey struct{}

func withPrincipal(ctx context.Context, p identity.Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, p)
}

func principalFromContext(ctx context.Context) (identity.Principal, bool) {
	p, ok := ctx.Value(principalCtxKey{}).(identity.Principal)
	return p, ok
}

func (a *Adapter) resolveEmbyToken(w http.ResponseWriter, r *http.Request, tok string) (identity.Principal, bool) {
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return identity.Principal{}, false
	}
	p, err := a.identity.ResolveToken(r.Context(), tok)
	if err != nil {
		if errors.Is(err, identity.ErrDisabled) {
			writeEmbyError(w, http.StatusForbidden, "user account disabled")
		} else {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired token")
		}
		return identity.Principal{}, false
	}
	return p, true
}

// requireAuth extracts Emby authentication tokens from X-Emby-Token,
// X-MediaBrowser-Token, Authorization / X-Emby-Authorization MediaBrowser
// headers, or api_key query param and resolves the Principal via identity.Service.
func (a *Adapter) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		tok := extractEmbyToken(r)
		if tok == "" {
			writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
			return
		}
		p, ok := a.resolveEmbyToken(w, r, tok)
		if !ok {
			return
		}
		next(w, r.WithContext(withPrincipal(r.Context(), p)))
	})
}

func (a *Adapter) verifyTicketUser(w http.ResponseWriter, r *http.Request, userID int64, policyVersion int32, allowZeroPolicy bool) (identity.User, bool) {
	if userID <= 0 {
		writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
		return identity.User{}, false
	}
	u, err := a.identity.GetUser(r.Context(), userID)
	if err != nil {
		writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
		return identity.User{}, false
	}
	if u.Disabled {
		writeEmbyError(w, http.StatusForbidden, "user account disabled")
		return identity.User{}, false
	}
	if (!allowZeroPolicy || policyVersion > 0) && policyVersion < u.PolicyVersion {
		writeEmbyError(w, http.StatusUnauthorized, "stale ticket policy")
		return identity.User{}, false
	}
	return u, true
}

func (a *Adapter) authorizeBlobTicketForUser(w http.ResponseWriter, r *http.Request, blobKey string) (identity.User, bool) {
	claims, err := a.mediaPlane.AuthorizeBlobRequest(r, blobKey)
	if err != nil {
		if errors.Is(err, mediaplane.ErrForbidden) {
			writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
		} else {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		}
		return identity.User{}, false
	}
	return a.verifyTicketUser(w, r, claims.UserID, claims.PolicyVersion, false)
}

type embyAuthHeader struct {
	Client   string
	Device   string
	DeviceID string
	Version  string
	Token    string
}

func extractEmbyToken(r *http.Request) string {
	if tok := firstNonEmpty(r.Header.Get("X-Emby-Token"), r.Header.Get("X-MediaBrowser-Token")); tok != "" {
		return tok
	}
	for _, hdrName := range []string{"Authorization", "X-Emby-Authorization"} {
		if raw := strings.TrimSpace(r.Header.Get(hdrName)); raw != "" {
			if parsed := parseMediaBrowserHeader(raw); parsed.Token != "" {
				return parsed.Token
			}
		}
	}
	q := r.URL.Query()
	for _, key := range []string{"api_key", "ApiKey", "X-Emby-Token", "X-MediaBrowser-Token"} {
		if tok := strings.TrimSpace(queryParam(q, key)); tok != "" {
			return tok
		}
	}
	return ""
}

func extractClientHeader(r *http.Request) embyAuthHeader {
	var out embyAuthHeader
	for _, hdrName := range []string{"Authorization", "X-Emby-Authorization"} {
		if raw := strings.TrimSpace(r.Header.Get(hdrName)); raw != "" {
			if p := parseMediaBrowserHeader(raw); p.Client != "" || p.Device != "" || p.DeviceID != "" || p.Token != "" {
				out = p
				break
			}
		}
	}
	q := r.URL.Query()
	hdrOrQuery := func(cur, name string) string {
		if cur != "" {
			return cur
		}
		return firstNonEmpty(r.Header.Get(name), queryParam(q, name))
	}
	out.Client = hdrOrQuery(out.Client, "X-Emby-Client")
	out.Device = hdrOrQuery(out.Device, "X-Emby-Device-Name")
	out.DeviceID = hdrOrQuery(out.DeviceID, "X-Emby-Device-Id")
	out.Version = hdrOrQuery(out.Version, "X-Emby-Client-Version")
	return out
}

// parseMediaBrowserHeader parses headers such as:
//
//	MediaBrowser Client="Emby Web", Device="Chrome", DeviceId="dev-1", Version="4.8.0", Token="abc"
func parseMediaBrowserHeader(raw string) embyAuthHeader {
	var out embyAuthHeader
	rest := strings.TrimSpace(raw)
	if idx := strings.IndexByte(rest, ' '); idx > 0 {
		if scheme := strings.ToLower(rest[:idx]); scheme == "mediabrowser" || scheme == "emby" {
			rest = strings.TrimSpace(rest[idx+1:])
		}
	}

	for len(rest) > 0 {
		rest = strings.TrimLeft(rest, " ,\t")
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = strings.TrimLeft(rest[eq+1:], " \t")
		var val string
		if len(rest) > 0 && rest[0] == '"' {
			val, rest, _ = strings.Cut(rest[1:], `"`)
		} else {
			val, rest, _ = strings.Cut(rest, ",")
			val = strings.TrimSpace(val)
		}

		switch key {
		case "client":
			out.Client = val
		case "device":
			out.Device = val
		case "deviceid":
			out.DeviceID = val
		case "version":
			out.Version = val
		case "token":
			out.Token = val
		}
	}
	return out
}

// --- Public System Info & Login ---

type publicSystemInfoDto struct {
	ID              string `json:"Id"`
	ServerName      string `json:"ServerName"`
	Version         string `json:"Version"`
	LocalAddress    string `json:"LocalAddress,omitempty"`
	OperatingSystem string `json:"OperatingSystem,omitempty"`
}

type systemInfoDto struct {
	ID                     string `json:"Id"`
	ServerName             string `json:"ServerName"`
	Version                string `json:"Version"`
	OperatingSystem        string `json:"OperatingSystem"`
	HasPendingRestart      bool   `json:"HasPendingRestart"`
	SupportsLibraryMonitor bool   `json:"SupportsLibraryMonitor"`
}

type brandingConfigDto struct {
	LoginDisclaimer     string `json:"LoginDisclaimer"`
	CustomCSS           string `json:"CustomCss"`
	SplashscreenEnabled bool   `json:"SplashscreenEnabled"`
}

func (a *Adapter) handleSystemPing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte("Emby Server"))
	}
}

func (a *Adapter) handleSystemInfoPublic(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, publicSystemInfoDto{
		ID:              a.serverID,
		ServerName:      a.serverName,
		Version:         a.version,
		OperatingSystem: "Linux",
	})
}

func (a *Adapter) handleSystemInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, systemInfoDto{
		ID:                     a.serverID,
		ServerName:             a.serverName,
		Version:                a.version,
		OperatingSystem:        "Linux",
		SupportsLibraryMonitor: true,
	})
}

func (a *Adapter) handleBrandingConfiguration(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, brandingConfigDto{})
}

func handleNoContent(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

// POST /emby/Sessions/Logout
func (a *Adapter) handleSessionLogout(w http.ResponseWriter, r *http.Request) {
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return
	}
	principal, ok := principalFromContext(r.Context())
	if !ok || principal.SessionID <= 0 {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if err := a.identity.RevokeSession(r.Context(), principal.SessionID); err != nil && !errors.Is(err, identity.ErrNotFound) {
		writeEmbyError(w, http.StatusInternalServerError, "failed to revoke session")
		return
	}
	a.playbackFacade.ReleaseLogin(r.Context(), principal.User.ID, principal.SessionID)
	w.WriteHeader(http.StatusNoContent)
}

func (a *Adapter) handleUsersPublic(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []embyUserDto{})
}

// GET /emby/Users/Me
func (a *Adapter) handleGetCurrentUser(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	writeJSON(w, http.StatusOK, a.toEmbyUserDto(principal.User))
}

func (a *Adapter) handleGetUser(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	targetID, ok := parsePathID(w, r, "userId", "userId")
	if !ok {
		return
	}
	if targetID == principal.User.ID {
		writeJSON(w, http.StatusOK, a.toEmbyUserDto(principal.User))
		return
	}
	if !principal.User.IsAdmin() {
		writeEmbyError(w, http.StatusForbidden, "cannot access another user's profile")
		return
	}
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return
	}
	targetUser, err := a.identity.GetUser(r.Context(), targetID)
	if err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeEmbyError(w, http.StatusNotFound, "user not found")
		} else {
			writeEmbyError(w, http.StatusInternalServerError, "failed to load user")
		}
		return
	}
	writeJSON(w, http.StatusOK, a.toEmbyUserDto(targetUser))
}

type authenticateByNameRequest struct {
	Username string `json:"Username"`
	Pw       string `json:"Pw"`
	Password string `json:"Password"`
}

type embyUserPolicyDto struct {
	IsAdministrator                bool     `json:"IsAdministrator"`
	IsDisabled                     bool     `json:"IsDisabled"`
	EnableMediaPlayback            bool     `json:"EnableMediaPlayback"`
	EnableAudioPlaybackTranscoding bool     `json:"EnableAudioPlaybackTranscoding"`
	EnableVideoPlaybackTranscoding bool     `json:"EnableVideoPlaybackTranscoding"`
	EnablePlaybackRemuxing         bool     `json:"EnablePlaybackRemuxing"`
	EnableContentDownloading       bool     `json:"EnableContentDownloading"`
	EnableAllFolders               bool     `json:"EnableAllFolders"`
	EnabledFolders                 []string `json:"EnabledFolders,omitempty"`
	RemoteClientBitrateLimit       int64    `json:"RemoteClientBitrateLimit,omitempty"`
}

type embyUserConfigDto struct {
	AudioLanguagePreference    string `json:"AudioLanguagePreference,omitempty"`
	PlayDefaultAudioTrack      bool   `json:"PlayDefaultAudioTrack"`
	SubtitleLanguagePreference string `json:"SubtitleLanguagePreference,omitempty"`
	SubtitleMode               string `json:"SubtitleMode"`
	EnableNextEpisodeAutoPlay  bool   `json:"EnableNextEpisodeAutoPlay"`
}

type embyUserDto struct {
	Name                  string            `json:"Name"`
	ServerID              string            `json:"ServerId"`
	ID                    string            `json:"Id"`
	HasPassword           bool              `json:"HasPassword"`
	HasConfiguredPassword bool              `json:"HasConfiguredPassword"`
	Configuration         embyUserConfigDto `json:"Configuration"`
	Policy                embyUserPolicyDto `json:"Policy"`
}

type authenticationResultDto struct {
	User        embyUserDto    `json:"User"`
	SessionInfo sessionInfoDto `json:"SessionInfo"`
	AccessToken string         `json:"AccessToken"`
	ServerID    string         `json:"ServerId"`
}

func (a *Adapter) handleAuthenticateByName(w http.ResponseWriter, r *http.Request) {
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return
	}
	var req authenticateByNameRequest
	if err := decodeEmbyJSON(w, r, &req, false); err != nil {
		writeEmbyDecodeError(w, err, "invalid request body")
		return
	}
	var clientIP string
	if a.loginLimiter != nil {
		clientIP = a.loginLimiter.ClientIP(r)
		if ok, retryAfter := a.loginLimiter.Allow(clientIP, req.Username); !ok {
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeEmbyError(w, http.StatusTooManyRequests, "too many failed login attempts; please try again later")
			return
		}
	}
	pw := req.Pw
	if pw == "" {
		pw = req.Password
	}
	hdr := extractClientHeader(r)
	clientName := firstNonEmpty(hdr.Client, "EmbyClient")
	deviceID := firstNonEmpty(hdr.DeviceID, "emby-device")
	deviceName := firstNonEmpty(hdr.Device, clientName)

	rawToken, principal, err := a.identity.Authenticate(
		r.Context(), req.Username, pw, clientName, deviceID, "emby", 0,
	)
	if err != nil {
		if a.loginLimiter != nil && (errors.Is(err, identity.ErrUnauthorized) || errors.Is(err, identity.ErrDisabled)) {
			a.loginLimiter.RecordFailure(clientIP, req.Username)
		}
		switch {
		case errors.Is(err, identity.ErrUnauthorized):
			writeEmbyError(w, http.StatusUnauthorized, "invalid username or password")
		case errors.Is(err, identity.ErrDisabled):
			writeEmbyError(w, http.StatusForbidden, "user account disabled")
		case errors.Is(err, identity.ErrForbidden):
			writeEmbyError(w, http.StatusForbidden, "session limit reached")
		default:
			writeEmbyError(w, http.StatusInternalServerError, "authentication failed")
		}
		return
	}
	if a.loginLimiter != nil {
		a.loginLimiter.RecordSuccess(clientIP, req.Username)
	}

	writeJSON(w, http.StatusOK, authenticationResultDto{
		User: a.toEmbyUserDto(principal.User),
		SessionInfo: sessionInfoDto{
			ID:               idcodec.EncodeHex32(principal.SessionID),
			UserID:           idcodec.EncodeHex32(principal.User.ID),
			UserName:         principal.User.Username,
			Client:           clientName,
			DeviceID:         deviceID,
			DeviceName:       deviceName,
			ServerID:         a.serverID,
			LastActivityDate: a.now().UTC().Format(time.RFC3339Nano),
		},
		AccessToken: rawToken,
		ServerID:    a.serverID,
	})
}

func (a *Adapter) toEmbyUserDto(u identity.User) embyUserDto {
	enabledFolders := make([]string, 0, len(u.AllowedLibraries))
	for _, libID := range u.AllowedLibraries {
		enabledFolders = append(enabledFolders, idcodec.EncodeHex32(libID))
	}
	audioLang, _ := u.UIPrefs["preferred_audio_lang"].(string)
	audioLang = strings.TrimSpace(audioLang)
	subLang, _ := u.UIPrefs["preferred_sub_lang"].(string)
	subLang = strings.TrimSpace(subLang)
	autoPlayNext := true
	if v, ok := u.UIPrefs["auto_play_next"].(bool); ok {
		autoPlayNext = v
	}
	subtitleMode := "Default"
	if strings.EqualFold(subLang, "off") {
		subtitleMode = "None"
		subLang = ""
	}
	return embyUserDto{
		Name:                  u.Username,
		ServerID:              a.serverID,
		ID:                    idcodec.EncodeHex32(u.ID),
		HasPassword:           true,
		HasConfiguredPassword: true,
		Configuration: embyUserConfigDto{
			AudioLanguagePreference:    audioLang,
			PlayDefaultAudioTrack:      audioLang == "",
			SubtitleLanguagePreference: subLang,
			SubtitleMode:               subtitleMode,
			EnableNextEpisodeAutoPlay:  autoPlayNext,
		},
		Policy: embyUserPolicyDto{
			IsAdministrator:                u.IsAdmin(),
			IsDisabled:                     u.Disabled,
			EnableMediaPlayback:            !u.Disabled,
			EnableAudioPlaybackTranscoding: u.AllowTranscode,
			EnableVideoPlaybackTranscoding: u.AllowTranscode,
			EnablePlaybackRemuxing:         true,
			EnableContentDownloading:       u.AllowDownload,
			EnableAllFolders:               u.IsAdmin(),
			EnabledFolders:                 enabledFolders,
			RemoteClientBitrateLimit:       u.MaxBitrateBPS,
		},
	}
}

// --- Edge Conversions & Shared HTTP Helpers ---

func msToTicks(ms int64) int64 {
	if ms <= 0 {
		return 0
	}
	return ms * TicksPerMillisecond
}

func ticksToMS(ticks int64) int64 {
	if ticks <= 0 {
		return 0
	}
	return ticks / TicksPerMillisecond
}

func formatUnixTimestamp(ts int64) string {
	if ts <= 0 {
		return ""
	}
	if ts >= 1_000_000_000_000 {
		return time.UnixMilli(ts).UTC().Format(time.RFC3339)
	}
	return time.Unix(ts, 0).UTC().Format(time.RFC3339)
}

func userAccessFromUser(u identity.User) catalog.UserAccess {
	acc := catalog.UserAccess{
		UserID:            u.ID,
		AllLibraries:      u.IsAdmin(),
		MaxParentalRating: u.MaxParentalRating,
		BlockedTags:       u.BlockedTags,
	}
	if !acc.AllLibraries {
		acc.AllowedLibraries = make(map[int64]struct{}, len(u.AllowedLibraries))
		for _, id := range u.AllowedLibraries {
			acc.AllowedLibraries[id] = struct{}{}
		}
	}
	return acc
}

// resolveUserAccess checks that the authenticated principal is allowed to act on
// rawUserID (matching their own ID or holding the admin role) and returns the
// target user's catalog.UserAccess. When rawUserID is empty, it defaults to the
// authenticated principal.
func (a *Adapter) resolveUserAccess(ctx context.Context, principal identity.Principal, rawUserID string) (int64, catalog.UserAccess, int, string) {
	rawUserID = strings.TrimSpace(rawUserID)
	if rawUserID == "" {
		return principal.User.ID, userAccessFromUser(principal.User), 0, ""
	}
	targetID, err := idcodec.ParseFlexibleID(rawUserID)
	if err != nil {
		return 0, catalog.UserAccess{}, http.StatusBadRequest, "invalid userId"
	}
	if targetID == principal.User.ID {
		return targetID, userAccessFromUser(principal.User), 0, ""
	}
	if !principal.User.IsAdmin() {
		return 0, catalog.UserAccess{}, http.StatusForbidden, "cannot access another user's resources"
	}
	if a.identity != nil {
		if targetUser, err := a.identity.GetUser(ctx, targetID); err == nil {
			return targetID, userAccessFromUser(targetUser), 0, ""
		}
	}
	acc := userAccessFromUser(principal.User)
	acc.UserID = targetID
	return targetID, acc, 0, ""
}

func pathOrQueryUserID(r *http.Request) string {
	if id := r.PathValue("userId"); id != "" {
		return id
	}
	return queryParam(r.URL.Query(), "UserId")
}

func (a *Adapter) resolveAccess(w http.ResponseWriter, r *http.Request, rawUserID string) (int64, catalog.UserAccess, bool) {
	principal, _ := principalFromContext(r.Context())
	userID, access, status, msg := a.resolveUserAccess(r.Context(), principal, rawUserID)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return 0, catalog.UserAccess{}, false
	}
	return userID, access, true
}

func (a *Adapter) requireCatalogAccess(w http.ResponseWriter, r *http.Request, rawUserID string) (int64, catalog.UserAccess, bool) {
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return 0, catalog.UserAccess{}, false
	}
	return a.resolveAccess(w, r, rawUserID)
}

func parsePathID(w http.ResponseWriter, r *http.Request, param, label string) (int64, bool) {
	id, err := idcodec.ParseFlexibleID(strings.TrimSpace(r.PathValue(param)))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid "+label)
		return 0, false
	}
	return id, true
}

func parseOptionalQueryID(w http.ResponseWriter, q url.Values, name string) (int64, bool) {
	raw := strings.TrimSpace(queryParam(q, name))
	if raw == "" {
		return 0, true
	}
	id, err := idcodec.ParseFlexibleID(raw)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid "+name)
		return 0, false
	}
	return id, true
}

func parsePageParams(q url.Values, defaultLimit int) (startIndex, limit int) {
	startIndex = max(queryInt(q, "StartIndex", 0), 0)
	limit = queryInt(q, "Limit", defaultLimit)
	if limit <= 0 {
		limit = defaultLimit
	}
	return startIndex, limit
}

func (a *Adapter) writePagedItems(
	w http.ResponseWriter, r *http.Request, access catalog.UserAccess,
	items []catalog.ItemSummary, total, startIndex int, fields requestedFields,
) {
	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            a.projectItems(r.Context(), access, items, fields),
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

func (a *Adapter) writeSlicedItems(
	w http.ResponseWriter, r *http.Request, access catalog.UserAccess,
	all []catalog.ItemSummary, startIndex, limit int, fields requestedFields,
) {
	a.writePagedItems(w, r, access, slicePage(all, startIndex, limit), len(all), startIndex, fields)
}

func queryParam(q url.Values, name string) string {
	if v := q.Get(name); v != "" {
		return v
	}
	for k, vals := range q {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func queryInt(q url.Values, name string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(queryParam(q, name))); err == nil {
		return v
	}
	return def
}

func queryInt64(q url.Values, name string, def int64) int64 {
	if v, err := strconv.ParseInt(strings.TrimSpace(queryParam(q, name)), 10, 64); err == nil {
		return v
	}
	return def
}

func queryBoolPtr(q url.Values, name string) *bool {
	if b, err := strconv.ParseBool(strings.TrimSpace(queryParam(q, name))); err == nil {
		return &b
	}
	return nil
}

func queryIntPtr(q url.Values, name string) *int {
	if v, err := strconv.Atoi(strings.TrimSpace(queryParam(q, name))); err == nil {
		return &v
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeEmbyError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"error":   http.StatusText(status),
		"message": msg,
	})
}

func writeCatalogError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, catalog.ErrNotFound):
		writeEmbyError(w, http.StatusNotFound, "item not found")
	case errors.Is(err, catalog.ErrForbidden):
		writeEmbyError(w, http.StatusForbidden, "access denied")
	case errors.Is(err, catalog.ErrSearchUnavailable):
		w.Header().Set("Retry-After", "1")
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog search index warming up")
	default:
		writeEmbyError(w, http.StatusInternalServerError, "catalog error")
	}
}
