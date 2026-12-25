package emby

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/compat"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/httputil"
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

	maxEmbyJSONBodyBytes = httputil.MaxJSONBodyBytes

	maxEmbyPageLimit  = 500
	maxEmbyStartIndex = 1_000_000
	maxEmbyIDsFilter  = 500
)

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

	Identity         *identity.Service
	LoginRateLimiter *identity.LoginRateLimiter
	Catalog          *catalog.Service
	Collections      *collections.Service
	Playstate        *playstate.Service
	MediaPlane       *mediaplane.Service
	PlaybackFacade   *playback.SessionFacade
	Diagnostics      *playback.DecisionLog
	ReleaseSession   func(sessionID int64)
	Now              func() time.Time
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

	identity       *identity.Service
	loginLimiter   *identity.LoginRateLimiter
	catalog        *catalog.Service
	collections    *collections.Service
	playstate      *playstate.Service
	mediaPlane     *mediaplane.Service
	diagnostics    *playback.DecisionLog
	releaseSession func(sessionID int64)
	playbackFacade *playback.SessionFacade
	now            func() time.Time

	accessCache *identity.UserAccessCache

	wsHub *embyWSHub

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
			ServerVideoCodecs:         cfg.ServerVideoCodecs,
			ServerVideoCodecsProvider: cfg.ServerVideoCodecsProvider,
			GridDurationMS:            cfg.GridDurationMS,
			TicketTTL:                 ticketTTL,
			Now:                       nowFn,
		})
	}
	a := &Adapter{
		serverID:       firstNonEmpty(cfg.ServerID, EncodeHex32(1)),
		serverName:     firstNonEmpty(cfg.ServerName, "Goby"),
		version:        firstNonEmpty(cfg.Version, DefaultVersion),
		listenAddr:     firstNonEmpty(cfg.ListenAddr, DefaultListenAddr),
		ticketTTL:      ticketTTL,
		identity:       cfg.Identity,
		loginLimiter:   loginLimiter,
		catalog:        cfg.Catalog,
		collections:    cfg.Collections,
		playstate:      cfg.Playstate,
		mediaPlane:     cfg.MediaPlane,
		diagnostics:    cfg.Diagnostics,
		releaseSession: cfg.ReleaseSession,
		now:            nowFn,
		accessCache:    newUserAccessCache(),
		wsHub:          newEmbyWSHub(),
		playbackFacade: facade,
	}
	if a.identity != nil {
		a.identity.OnRevocation(a.NotifyRevocation)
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

// Handler returns the HTTP handler serving Emby consumption routes.
func (a *Adapter) Handler() http.Handler { return a.handler }

// Start is a no-op for the stateless single-instance Emby adapter.
func (a *Adapter) Start(_ context.Context) error { return nil }

// Close closes active Emby WebSocket connections owned by the adapter.
func (a *Adapter) Close() error {
	if a != nil && a.wsHub != nil {
		a.wsHub.closeAll()
	}
	return nil
}

// --- Edge Conversions & Shared HTTP Helpers ---

func decodeEmbyJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	return httputil.DecodeJSONBody(w, r, dst, httputil.MaxJSONBodyBytes, allowEmpty)
}

func writeEmbyDecodeError(w http.ResponseWriter, err error, badReqMsg string) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeEmbyError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	writeEmbyError(w, http.StatusBadRequest, badReqMsg)
}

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

func parsePathID(w http.ResponseWriter, r *http.Request, param, label string) (int64, bool) {
	id, err := ParseFlexibleID(strings.TrimSpace(r.PathValue(param)))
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
	id, err := ParseFlexibleID(raw)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid "+name)
		return 0, false
	}
	return id, true
}

func parseOptionalLibraryQueryID(w http.ResponseWriter, q url.Values, name string) (int64, bool) {
	raw := strings.TrimSpace(queryParam(q, name))
	if raw == "" {
		return 0, true
	}
	if id, ok := DecodeLibraryID(raw); ok {
		return id, true
	}
	if len(raw) < hexIDLen {
		if id, err := ParseFlexibleID(raw); err == nil {
			return id, true
		}
	}
	writeEmbyError(w, http.StatusBadRequest, "invalid "+name)
	return 0, false
}

func parsePageParams(q url.Values, defaultLimit int) (startIndex, limit int) {
	startIndex = queryInt(q, "StartIndex", 0)
	if startIndex < 0 {
		startIndex = 0
	} else if startIndex > maxEmbyStartIndex {
		startIndex = maxEmbyStartIndex
	}
	limit = queryInt(q, "Limit", defaultLimit)
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxEmbyPageLimit {
		limit = maxEmbyPageLimit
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
	return httputil.QueryParamCI(q, name)
}

func queryInt(q url.Values, name string, def int) int {
	return httputil.QueryInt(q, name, def)
}

func queryInt64(q url.Values, name string, def int64) int64 {
	return httputil.QueryInt64(q, name, def)
}

func queryBoolPtr(q url.Values, name string) *bool {
	return httputil.QueryBoolPtr(q, name)
}

func queryIntPtr(q url.Values, name string) *int {
	return httputil.QueryIntPtr(q, name)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	httputil.WriteJSON(w, status, payload)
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
