package apiv1

import (
	"context"
	"errors"
	"net/http"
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
	PlaybackFacade            *playback.SessionFacade
	Curator                   MediaCurator
	Auditor                   httpedge.Auditor
	EventsPingInterval        time.Duration
	Diagnostics               *playback.DecisionLog
	ReleaseSession            func(sessionID int64)
	ReleaseSessionIntent      func(playbackID, intentRevision int64)
	OnEmbeddedSubtitlesNeeded func(libraryID, itemID, assetID int64, relPath string, mediaRevision int32, streamIndices []int)
	ServerVideoCodecs         []string
	ServerVideoCodecsProvider func() []string
	GridDurationMS            int64
	TicketTTL                 time.Duration
	SessionTTL                time.Duration
	TrustedProxies            []string
	WebAuthnRPID              string
	WebAuthnRPOrigins         []string
	Now                       func() time.Time
}

// Handler serves Goby's protocol-neutral native /api/v1 HTTP API using stdlib net/http.
type Handler struct {
	nodeID                    string
	identity                  *identity.Service
	webAuthn                  *identity.WebAuthnManager
	passkeyLoginBeginLimiter  *passkeyBeginLimiter
	passkeyRegBeginLimiter    *passkeyBeginLimiter
	loginLimiter              *identity.LoginRateLimiter
	catalog                   *catalog.Service
	collections               *collections.Service
	playstate                 *playstate.Service
	mediaPlane                *mediaplane.Service
	curator                   MediaCurator
	auditor                   httpedge.Auditor
	events                    *eventHub
	diagnostics               *playback.DecisionLog
	releaseSession            func(sessionID int64)
	releaseSessionIntent      func(playbackID, intentRevision int64)
	onEmbeddedSubtitlesNeeded func(libraryID, itemID, assetID int64, relPath string, mediaRevision int32, streamIndices []int)
	playbackFacade            *playback.SessionFacade
	serverVideoCodecs         []string
	serverVideoCodecsProvider func() []string
	gridDurationMS            int64
	ticketTTL                 time.Duration
	sessionTTL                time.Duration
	trustedProxiesRaw         []string
	trustedProxies            httpedge.TrustedProxyMatcher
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
		nowFn = time.Now
	}
	loginLimiter := cfg.LoginRateLimiter
	if loginLimiter == nil {
		rlCfg := identity.DefaultLoginRateLimiterConfig()
		rlCfg.Now = nowFn
		rlCfg.TrustedProxies = cfg.TrustedProxies
		loginLimiter = identity.NewLoginRateLimiter(rlCfg)
	}
	facade := cfg.PlaybackFacade
	if facade == nil {
		var ticketMinter playback.TicketMinter
		if cfg.MediaPlane != nil {
			ticketMinter = cfg.MediaPlane
		}
		facade = playback.NewSessionFacade(playback.FacadeConfig{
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
	}
	var webAuthnMgr *identity.WebAuthnManager
	if cfg.Identity != nil {
		webAuthnMgr = identity.NewWebAuthnManager(identity.WebAuthnConfig{
			Identity:      cfg.Identity,
			RPDisplayName: "Goby",
			RPID:          cfg.WebAuthnRPID,
			RPOrigins:     cfg.WebAuthnRPOrigins,
			Now:           nowFn,
		})
	}
	return &Handler{
		nodeID:                    nodeID,
		identity:                  cfg.Identity,
		webAuthn:                  webAuthnMgr,
		passkeyLoginBeginLimiter:  newPasskeyBeginLimiter(passkeyLoginBeginLimit, passkeyLoginBeginWindow, nowFn),
		passkeyRegBeginLimiter:    newPasskeyBeginLimiter(passkeyRegBeginLimit, passkeyRegBeginWindow, nowFn),
		loginLimiter:              loginLimiter,
		catalog:                   cfg.Catalog,
		collections:               cfg.Collections,
		playstate:                 cfg.Playstate,
		mediaPlane:                cfg.MediaPlane,
		curator:                   cfg.Curator,
		auditor:                   cfg.Auditor,
		events:                    newEventHub(nowFn, cfg.EventsPingInterval),
		diagnostics:               cfg.Diagnostics,
		releaseSession:            cfg.ReleaseSession,
		releaseSessionIntent:      cfg.ReleaseSessionIntent,
		onEmbeddedSubtitlesNeeded: cfg.OnEmbeddedSubtitlesNeeded,
		playbackFacade:            facade,
		serverVideoCodecs:         append([]string(nil), cfg.ServerVideoCodecs...),
		serverVideoCodecsProvider: cfg.ServerVideoCodecsProvider,
		gridDurationMS:            cfg.GridDurationMS,
		ticketTTL:                 ticketTTL,
		sessionTTL:                sessionTTL,
		trustedProxiesRaw:         append([]string(nil), cfg.TrustedProxies...),
		trustedProxies:            httpedge.NewTrustedProxyMatcher(cfg.TrustedProxies),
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

// Close detaches event subscriptions and cleanly closes open SSE connections.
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

func userAccessFromPrincipal(p identity.Principal) catalog.UserAccess {
	return p.User.CatalogAccess()
}

// mapV1Error translates core domain sentinel errors into canonical ErrorEnvelope responses.
func mapV1Error(w http.ResponseWriter, err error) (int, bool) {
	switch {
	// Catalog errors
	case errors.Is(err, catalog.ErrForbidden):
		httpedge.WriteError(w, http.StatusForbidden, "forbidden", "access denied")
		return http.StatusForbidden, true
	case errors.Is(err, catalog.ErrNotFound):
		httpedge.WriteError(w, http.StatusNotFound, "not_found", "resource not found")
		return http.StatusNotFound, true
	case errors.Is(err, catalog.ErrSearchUnavailable):
		w.Header().Set("Retry-After", "1")
		httpedge.WriteError(w, http.StatusServiceUnavailable, "search_unavailable", "catalog search index warming up")
		return http.StatusServiceUnavailable, true

	// Collections errors
	case errors.Is(err, collections.ErrInvalidInput):
		httpedge.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return http.StatusBadRequest, true
	case errors.Is(err, collections.ErrForbidden):
		httpedge.WriteError(w, http.StatusForbidden, "forbidden", "access denied")
		return http.StatusForbidden, true
	case errors.Is(err, collections.ErrNotFound):
		httpedge.WriteError(w, http.StatusNotFound, "not_found", "collection not found")
		return http.StatusNotFound, true
	case errors.Is(err, collections.ErrConflict):
		httpedge.WriteError(w, http.StatusConflict, "conflict", "collection conflict")
		return http.StatusConflict, true

	// Playstate instance errors
	case errors.Is(err, playstate.ErrConcurrencyLimit):
		w.Header().Set("Retry-After", "5")
		httpedge.WriteError(w, http.StatusTooManyRequests, "concurrency_limit", "maximum concurrent playback sessions reached")
		return http.StatusTooManyRequests, true
	case errors.Is(err, playstate.ErrPlaybackNotFound), errors.Is(err, playstate.ErrPlaybackMismatch):
		httpedge.WriteError(w, http.StatusNotFound, "unknown_playback", "playback instance not found")
		return http.StatusNotFound, true
	case errors.Is(err, playstate.ErrPlaybackTerminal), errors.Is(err, playstate.ErrStaleIntentRevision), errors.Is(err, playstate.ErrStaleStop), errors.Is(err, playstate.ErrTerminalOpConflict):
		httpedge.WriteError(w, http.StatusConflict, "stale_playback", "playback is terminal or has been superseded")
		return http.StatusConflict, true
	case errors.Is(err, playstate.ErrInvalidPlaybackID), errors.Is(err, playstate.ErrInvalidStopReason):
		httpedge.WriteError(w, http.StatusBadRequest, "invalid_playback", "invalid playback event")
		return http.StatusBadRequest, true
	}
	return 0, false
}
