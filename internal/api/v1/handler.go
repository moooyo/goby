package apiv1

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	maxJSONBodyBytes   = 1 << 20 // 1 MiB
	maxWorkerBodyBytes = 1 << 20 // 1 MiB
)

// Config wires protocol-neutral core services into the native /api/v1 HTTP edge.
type Config struct {
	PlaybackRollout           playback.Rollout
	NodeID                    string
	Identity                  *identity.Service
	LoginRateLimiter          *identity.LoginRateLimiter
	Catalog                   *catalog.Service
	Collections               *collections.Service
	Playstate                 *playstate.Service
	MediaPlane                *mediaplane.Service
	Curator                   MediaCurator
	EventBus                  bus.Bus
	WSPingInterval            time.Duration
	WSReadTimeout             time.Duration
	Workers                   *compute.WorkerRegistry
	WorkerAuth                *workerwire.Authenticator
	Diagnostics               *playback.DecisionLog
	ReleaseSession            func(sessionID int64)
	ReleaseSessionIntent      func(playbackID, intentRevision int64)
	ServerVideoCodecs         []string
	ServerVideoCodecsProvider func() []string
	GridDurationMS            int64
	TicketTTL                 time.Duration
	SessionTTL                time.Duration
	Now                       func() time.Time
}

// Handler serves Goby's protocol-neutral native /api/v1 HTTP API using stdlib net/http.
type Handler struct {
	nodeID                    string
	identity                  *identity.Service
	loginLimiter              *identity.LoginRateLimiter
	catalog                   *catalog.Service
	collections               *collections.Service
	playstate                 *playstate.Service
	mediaPlane                *mediaplane.Service
	curator                   MediaCurator
	events                    *eventHub
	workers                   *compute.WorkerRegistry
	workerAuth                *workerwire.Authenticator
	diagnostics               *playback.DecisionLog
	releaseSession            func(sessionID int64)
	releaseSessionIntent      func(playbackID, intentRevision int64)
	playbackFacade            *playback.SessionFacade
	serverVideoCodecs         []string
	serverVideoCodecsProvider func() []string
	gridDurationMS            int64
	ticketTTL                 time.Duration
	sessionTTL                time.Duration
	now                       func() time.Time
}

// NewHandler constructs a native /api/v1 Handler with sensible defaults.
func NewHandler(cfg Config) *Handler {
	nodeID := strings.TrimSpace(cfg.NodeID)
	if nodeID == "" {
		nodeID = "goby-node"
	}
	ticketTTL := cfg.TicketTTL
	if ticketTTL <= 0 {
		ticketTTL = ticket.DefaultTTL
	}
	if ticketTTL > ticket.MaxTTL {
		ticketTTL = ticket.MaxTTL
	}
	sessionTTL := cfg.SessionTTL
	if sessionTTL <= 0 {
		sessionTTL = identity.DefaultSessionTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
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
	facade := playback.NewSessionFacade(playback.FacadeConfig{
		Rollout:                   cfg.PlaybackRollout,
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
	})
	return &Handler{
		nodeID:                    nodeID,
		identity:                  cfg.Identity,
		loginLimiter:              loginLimiter,
		catalog:                   cfg.Catalog,
		collections:               cfg.Collections,
		playstate:                 cfg.Playstate,
		mediaPlane:                cfg.MediaPlane,
		curator:                   cfg.Curator,
		events:                    newEventHub(cfg.EventBus, nowFn, cfg.WSPingInterval, cfg.WSReadTimeout),
		workers:                   cfg.Workers,
		workerAuth:                cfg.WorkerAuth,
		diagnostics:               cfg.Diagnostics,
		releaseSession:            cfg.ReleaseSession,
		releaseSessionIntent:      cfg.ReleaseSessionIntent,
		playbackFacade:            facade,
		serverVideoCodecs:         append([]string(nil), cfg.ServerVideoCodecs...),
		serverVideoCodecsProvider: cfg.ServerVideoCodecsProvider,
		gridDurationMS:            cfg.GridDurationMS,
		ticketTTL:                 ticketTTL,
		sessionTTL:                sessionTTL,
		now:                       nowFn,
	}
}

// SetOnDemandProber attaches a playback-boundary fallback prober invoked only
// when starting playback on an asset still in probe_source='pending'.
func (h *Handler) SetOnDemandProber(fn func(ctx context.Context, detail *catalog.ItemDetail) bool) {
	if h != nil && h.playbackFacade != nil {
		h.playbackFacade.SetOnDemandProber(fn)
	}
}

// PlaybackFacade returns the handler's underlying playback SessionFacade.
func (h *Handler) PlaybackFacade() *playback.SessionFacade {
	if h == nil {
		return nil
	}
	return h.playbackFacade
}

// Close detaches event-bus subscriptions and cleanly closes open WebSocket connections.
func (h *Handler) Close() error {
	if h == nil || h.events == nil {
		return nil
	}
	return h.events.Close()
}

// Routes returns an http.Handler mounting all native /api/v1 endpoints on a
// standard library http.ServeMux.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Auth (native Authorization: Bearer <token>)
	mux.HandleFunc("POST /api/v1/auth/login", h.handleLogin)
	mux.HandleFunc("POST /api/v1/auth/logout", h.withAuth(h.handleLogout))
	mux.HandleFunc("GET /api/v1/auth/me", h.withAuth(h.handleMe))
	mux.HandleFunc("POST /api/v1/auth/me/password", h.withAuth(h.handleChangeOwnPassword))
	mux.HandleFunc("PATCH /api/v1/auth/me/preferences", h.withAuth(h.handleUpdateOwnPreferences))
	mux.HandleFunc("GET /api/v1/auth/me/sessions", h.withAuth(h.handleListOwnSessions))
	mux.HandleFunc("DELETE /api/v1/auth/me/sessions/{sessionId}", h.withAuth(h.handleRevokeOwnSession))

	// Realtime WebSocket state synchronization (RFC 6455)
	mux.HandleFunc("GET /api/v1/events", h.handleEvents)

	// Catalog & Search (all timestamps/durations in ms, IDs as int64)
	mux.HandleFunc("GET /api/v1/home", h.withAuth(h.handleHome))
	mux.HandleFunc("GET /api/v1/libraries/{libraryId}/items", h.withAuth(h.handleLibraryItems))
	mux.HandleFunc("GET /api/v1/series/{seriesId}/seasons", h.withAuth(h.handleSeriesSeasons))
	mux.HandleFunc("GET /api/v1/series/{seriesId}/episodes", h.withAuth(h.handleSeriesEpisodes))
	mux.HandleFunc("GET /api/v1/items/{itemId}", h.withAuth(h.handleGetItem))
	mux.HandleFunc("GET /api/v1/items/{itemId}/download", h.withAuth(h.handleItemDownload))
	mux.HandleFunc("PUT /api/v1/items/{itemId}/markers", h.withAdmin(h.handleUpsertMarker))
	mux.HandleFunc("DELETE /api/v1/items/{itemId}/markers/{kind}", h.withAdmin(h.handleDeleteMarker))
	mux.HandleFunc("POST /api/v1/items/{itemId}/subtitles", h.withAdmin(h.handleUploadExternalSubtitle))
	mux.HandleFunc("GET /api/v1/search", h.withAuth(h.handleSearch))

	// Collections & Playlists (boxsets + ordered playlists with per-user ACL shares)
	mux.HandleFunc("GET /api/v1/collections", h.withAuth(h.handleListCollections))
	mux.HandleFunc("POST /api/v1/collections", h.withAuth(h.handleCreateCollection))
	mux.HandleFunc("GET /api/v1/collections/{collectionId}", h.withAuth(h.handleGetCollection))
	mux.HandleFunc("PATCH /api/v1/collections/{collectionId}", h.withAuth(h.handleUpdateCollection))
	mux.HandleFunc("DELETE /api/v1/collections/{collectionId}", h.withAuth(h.handleDeleteCollection))
	mux.HandleFunc("POST /api/v1/collections/{collectionId}/items", h.withAuth(h.handleAddCollectionItems))
	mux.HandleFunc("DELETE /api/v1/collections/{collectionId}/items/{itemId}", h.withAuth(h.handleRemoveCollectionItem))
	mux.HandleFunc("PUT /api/v1/collections/{collectionId}/items/order", h.withAuth(h.handleReorderCollectionItems))
	mux.HandleFunc("PUT /api/v1/collections/{collectionId}/shares/{userId}", h.withAuth(h.handleSetCollectionShare))
	mux.HandleFunc("DELETE /api/v1/collections/{collectionId}/shares/{userId}", h.withAuth(h.handleRemoveCollectionShare))

	// Playback (1-RTT bootstrap minting /media/v1/... signed ?ticket= URLs)
	mux.HandleFunc("GET /api/v1/playback/capabilities", h.withAuth(h.handlePlaybackCapabilities))
	mux.HandleFunc("POST /api/v1/playback/sessions", h.withAuth(h.handleCreatePlaybackSession))
	mux.HandleFunc("POST /api/v1/playback/progress", h.withAuth(h.handlePlaybackProgress))
	mux.HandleFunc("POST /api/v1/playback/stop", h.withAuth(h.handlePlaybackStop))
	mux.HandleFunc("POST /api/v1/items/{itemId}/watched", h.withAuth(h.handleSetWatched))
	mux.HandleFunc("POST /api/v1/items/{itemId}/favorite", h.withAuth(h.handleSetFavorite))

	// Remote Worker Fleet Control (mutual HMAC-SHA256 via workerwire.Authenticator)
	mux.HandleFunc("POST /api/v1/workers/register", h.handleWorkerRegister)
	mux.HandleFunc("POST /api/v1/workers/heartbeat", h.handleWorkerHeartbeat)
	mux.HandleFunc("DELETE /api/v1/workers/{workerId}", h.handleWorkerDelete)

	return mux
}

type authedHandler func(w http.ResponseWriter, r *http.Request, principal identity.Principal)

func (h *Handler) withAuth(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.identity == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
			return
		}
		tok, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		principal, err := h.identity.ResolveToken(r.Context(), tok)
		if err != nil {
			switch {
			case errors.Is(err, identity.ErrDisabled):
				writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
			case errors.Is(err, identity.ErrUnauthorized):
				writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session token")
			default:
				writeError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
			}
			return
		}
		next(w, r, principal)
	}
}

func (h *Handler) withAdmin(next authedHandler) http.HandlerFunc {
	return h.withAuth(func(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
		if !principal.User.IsAdmin() {
			writeError(w, http.StatusForbidden, "forbidden", "administrator privileges required")
			return
		}
		next(w, r, principal)
	})
}

func extractBearerToken(authHeader string) (string, bool) {
	authHeader = strings.TrimSpace(authHeader)
	if len(authHeader) < 7 || !strings.EqualFold(authHeader[:7], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(authHeader[7:])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func userAccessFromPrincipal(p identity.Principal) catalog.UserAccess {
	u := p.User
	access := catalog.UserAccess{
		UserID:            u.ID,
		AllLibraries:      u.IsAdmin(),
		MaxParentalRating: u.MaxParentalRating,
		BlockedTags:       u.BlockedTags,
	}
	if !access.AllLibraries {
		allowed := make(map[int64]struct{}, len(u.AllowedLibraries))
		for _, id := range u.AllowedLibraries {
			allowed[id] = struct{}{}
		}
		access.AllowedLibraries = allowed
	}
	return access
}

type apiErrorEnvelope struct {
	Error apiErrorDetail `json:"error"`
}

type apiErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":{"code":"internal_error","message":"failed to encode response"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiErrorEnvelope{
		Error: apiErrorDetail{
			Code:    code,
			Message: message,
		},
	})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return io.EOF
	}
	limited := http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		if allowEmpty {
			return nil
		}
		return io.EOF
	}
	return json.Unmarshal(raw, dst)
}

func parsePositiveID(raw string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func parseIntQuery(r *http.Request, name string, defaultVal, minVal, maxVal int) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return defaultVal, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	if v < minVal {
		v = minVal
	}
	if maxVal > 0 && v > maxVal {
		v = maxVal
	}
	return v, true
}

func writeCatalogError(w http.ResponseWriter, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	switch {
	case errors.Is(err, catalog.ErrForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "access denied")
	case errors.Is(err, catalog.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "resource not found")
	case errors.Is(err, catalog.ErrSearchUnavailable):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "search_unavailable", "catalog search index warming up")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "catalog query failed")
	}
}
