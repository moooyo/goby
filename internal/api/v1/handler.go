package apiv1

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

// Config wires protocol-neutral core services into the native /api/v1 HTTP edge.
type Config struct {
	NodeID                    string
	Identity                  *identity.Service
	LoginRateLimiter          *identity.LoginRateLimiter
	Catalog                   *catalog.Service
	Collections               *collections.Service
	Playstate                 *playstate.Service
	MediaPlane                *mediaplane.Service
	Curator                   MediaCurator
	WSPingInterval            time.Duration
	WSReadTimeout             time.Duration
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
		Catalog:                   cfg.Catalog,
		Playstate:                 cfg.Playstate,
		Tickets:                   ticketMinter,
		Diagnostics:               cfg.Diagnostics,
		ReleaseSession:            cfg.ReleaseSession,
		ReleaseSessionIntent:      cfg.ReleaseSessionIntent,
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
		events:                    newEventHub(nowFn, cfg.WSPingInterval, cfg.WSReadTimeout),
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
// standard library http.ServeMux via the code-first contract registry.
func (h *Handler) Routes() http.Handler {
	return h.buildRegistry(false).Handler()
}

type authedHandler = httpedge.AuthedHandler

func (h *Handler) withAuth(next authedHandler) http.HandlerFunc {
	return httpedge.Authenticator{Identity: h.identity}.RequireAuth(next)
}

func (h *Handler) withAdmin(next authedHandler) http.HandlerFunc {
	return httpedge.Authenticator{Identity: h.identity}.RequireAdmin(next)
}

func extractBearerToken(authHeader string) (string, bool) {
	return httpedge.ExtractBearerToken(authHeader)
}

func userAccessFromPrincipal(p identity.Principal) catalog.UserAccess {
	return p.User.CatalogAccess()
}

type (
	apiErrorEnvelope = httpedge.ErrorEnvelope
	apiErrorDetail   = httpedge.ErrorDetail
)

func writeJSON(w http.ResponseWriter, status int, payload any) {
	httpedge.WriteJSON(w, status, payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	httpedge.WriteError(w, status, code, message)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	return httpedge.DecodeJSONBody(w, r, dst, allowEmpty)
}

func parsePositiveID(raw string) (int64, bool) {
	return httpedge.ParsePositiveID(raw)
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
