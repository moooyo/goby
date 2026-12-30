package adminapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/diagnostics"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/platform/obs"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	maxImportBodyBytes    = (4 << 20) + 16 // slightly above metacodec 4 MiB cap so codec reports ErrPayloadTooLarge
	maxArtworkUploadBytes = 32 << 20       // 32 MiB cap for uploaded poster/backdrop/logo artwork
)

// Canonical metadata error aliases pointing directly to core/metadata sentinels.
var (
	ErrMetadataNotFound        = metadata.ErrNotFound
	ErrUnknownMetadataProvider = metadata.ErrUnknownProvider
	ErrInvalidArtworkSlot      = metadata.ErrInvalidArtworkSlot
	ErrInvalidArtworkImage     = metadata.ErrInvalidImage
	ErrArtworkTooLarge         = metadata.ErrArtworkTooLarge
)

// MetadataDocument pairs canonical goby.meta.v1 metadata with its locked field list.
type MetadataDocument struct {
	ItemID       int64                       `json:"item_id"`
	Metadata     metacodec.CanonicalMetadata `json:"metadata"`
	LockedFields []string                    `json:"locked_fields"`
}

// MetadataSearchRequest and MetadataCandidate reuse core/metadata DTOs directly.
type (
	MetadataSearchRequest = metadata.ProviderSearchRequest
	MetadataCandidate     = metadata.ProviderCandidate
)

// MetadataAdmin is satisfied directly by *metadata.Service (and unit test fakes).
type MetadataAdmin interface {
	Get(ctx context.Context, itemID int64) (metadata.StoredMetadata, error)
	UpdateManual(ctx context.Context, itemID int64, doc metacodec.CanonicalMetadata, lockFields []string) (metadata.StoredMetadata, error)
	ImportReader(ctx context.Context, itemID int64, format string, r io.Reader) (metadata.StoredMetadata, error)
	ProviderNames() []string
	SearchProviders(ctx context.Context, providerName string, req metadata.ProviderSearchRequest) ([]metadata.ProviderCandidate, error)
	ReidentifyItem(ctx context.Context, itemID int64, providerName, externalID string, unlockAll bool) (metacodec.CanonicalMetadata, []string, error)
	UnlockFields(ctx context.Context, itemID int64, fields []string) (metadata.StoredMetadata, error)
	UnlockAllFields(ctx context.Context, itemID int64) (metadata.StoredMetadata, error)
	UploadArtwork(ctx context.Context, itemID int64, slot string, data []byte) (metadata.StoredMetadata, error)
	DeleteArtwork(ctx context.Context, itemID int64, slot string) (metadata.StoredMetadata, error)
}

// SegmentStatsProvider is satisfied directly by segcache.Store.
type SegmentStatsProvider interface {
	Stats() segcache.Stats
}

// SchedulerStatsProvider is satisfied directly by *compute.Scheduler.
type SchedulerStatsProvider interface {
	Stats() compute.SchedulerStats
}

// CatalogStatsProvider is satisfied directly by *catalog.Service.
type CatalogStatsProvider interface {
	Stats() catalog.ServiceStats
}

// HTTPMetricsProvider is satisfied directly by *obs.HTTPMetrics.
type HTTPMetricsProvider interface {
	Snapshot() obs.MetricsSnapshot
}

// PGPoolStatsSnapshot captures point-in-time connection statistics for one named PG pool.
type PGPoolStatsSnapshot struct {
	Pool          string
	AcquiredConns int32
	IdleConns     int32
	TotalConns    int32
	MaxConns      int32
}

// PGPoolStatsProvider exposes PostgreSQL pool telemetry without coupling adminapi to SQL drivers.
type PGPoolStatsProvider interface {
	PGPoolStats() []PGPoolStatsSnapshot
}

// PGPoolStatsFunc adapts a snapshot callback to PGPoolStatsProvider.
type PGPoolStatsFunc func() []PGPoolStatsSnapshot

// PGPoolStats invokes f and returns its pool statistics snapshots.
func (f PGPoolStatsFunc) PGPoolStats() []PGPoolStatsSnapshot {
	if f == nil {
		return nil
	}
	return f()
}

// Config wires core services and clean interfaces into the /admin/v1 HTTP edge.
type Config struct {
	NodeID              string
	Logger              *slog.Logger
	MetricsToken        string
	WebhookToken        string
	TrustedProxies      []string
	Identity            *identity.Service
	Playstate           *playstate.Service
	Jobs                *jobs.Runner
	JobsQueue           jobs.Queue
	Metadata            MetadataAdmin
	IdentityGraph       IdentityGraphAdmin
	Libraries           LibraryAdmin
	AutoMedia           AutoMediaBackfiller
	OnLibraryDeleted    func(libraryID int64)
	StopPlaybackSession func(ctx context.Context, sessionID int64) error
	SegmentStats        SegmentStatsProvider
	Diagnostics         *playback.DecisionLog
	MediaDiagnostics    MediaDiagnosticsAdmin
	SchedulerStats      SchedulerStatsProvider
	CatalogStats        CatalogStatsProvider
	HTTPMetrics         HTTPMetricsProvider
	PGPoolStats         PGPoolStatsProvider
	HealthChecker       func(ctx context.Context) error
	Now                 func() time.Time
}

// Handler serves Goby's protocol-neutral administrative control surface (/admin/v1),
// authenticated pprof profiles (/admin/v1/debug/pprof/*), and liveness endpoint (/healthz).
type Handler struct {
	nodeID              string
	logger              *slog.Logger
	metricsToken        string
	webhookToken        string
	trustedProxies      []string
	identity            *identity.Service
	playstate           *playstate.Service
	jobs                *jobs.Runner
	jobsQueue           jobs.Queue
	metadata            MetadataAdmin
	identityGraph       IdentityGraphAdmin
	libraries           LibraryAdmin
	autoMedia           AutoMediaBackfiller
	onLibraryDeleted    func(libraryID int64)
	stopPlaybackSession func(ctx context.Context, sessionID int64) error
	segmentStats        SegmentStatsProvider
	diagnostics         *playback.DecisionLog
	mediaDiagnostics    MediaDiagnosticsAdmin
	schedulerStats      SchedulerStatsProvider
	catalogStats        CatalogStatsProvider
	httpMetrics         HTTPMetricsProvider
	pgPoolStats         PGPoolStatsProvider
	healthChecker       func(ctx context.Context) error
	now                 func() time.Time
	extOpsMu            sync.RWMutex
	extOpsMetrics       ExtendedOpsMetricsProvider
}

// NewHandler constructs an adminapi Handler.
func NewHandler(cfg Config) *Handler {
	nodeID := strings.TrimSpace(cfg.NodeID)
	if nodeID == "" {
		nodeID = "goby-node"
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Handler{
		nodeID:              nodeID,
		logger:              logger,
		metricsToken:        strings.TrimSpace(cfg.MetricsToken),
		webhookToken:        strings.TrimSpace(cfg.WebhookToken),
		trustedProxies:      append([]string(nil), cfg.TrustedProxies...),
		identity:            cfg.Identity,
		playstate:           cfg.Playstate,
		jobs:                cfg.Jobs,
		jobsQueue:           cfg.JobsQueue,
		metadata:            cfg.Metadata,
		identityGraph:       cfg.IdentityGraph,
		libraries:           cfg.Libraries,
		autoMedia:           cfg.AutoMedia,
		onLibraryDeleted:    cfg.OnLibraryDeleted,
		stopPlaybackSession: cfg.StopPlaybackSession,
		segmentStats:        cfg.SegmentStats,
		diagnostics:         cfg.Diagnostics,
		mediaDiagnostics:    cfg.MediaDiagnostics,
		schedulerStats:      cfg.SchedulerStats,
		catalogStats:        cfg.CatalogStats,
		httpMetrics:         cfg.HTTPMetrics,
		pgPoolStats:         cfg.PGPoolStats,
		healthChecker:       cfg.HealthChecker,
		now:                 nowFn,
	}
}

// Routes returns a stdlib http.ServeMux mounting /healthz, all /admin/v1 endpoints,
// and authenticated /admin/v1/debug/pprof/* via the code-first contract registry.
func (h *Handler) Routes() http.Handler {
	return h.buildRegistry(true).Handler()
}

// HealthResponse is returned by GET /healthz.
type HealthResponse struct {
	Status string `json:"status"`
	NodeID string `json:"node_id"`
}

func (h *Handler) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if h.healthChecker != nil {
		checkCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := h.healthChecker(checkCtx); err != nil {
			httpedge.WriteJSON(w, http.StatusServiceUnavailable, HealthResponse{
				Status: "unavailable",
				NodeID: h.nodeID,
			})
			return
		}
	}
	httpedge.WriteJSON(w, http.StatusOK, HealthResponse{
		Status: "ok",
		NodeID: h.nodeID,
	})
}

func (h *Handler) authenticator() httpedge.Authenticator {
	return httpedge.Authenticator{
		Identity:       h.identity,
		MetricsToken:   h.metricsToken,
		WebhookToken:   h.webhookToken,
		TrustedProxies: h.trustedProxies,
	}
}

// Audit emits a structured admin_audit log entry compatible with httpedge.Auditor.
func (h *Handler) Audit(w http.ResponseWriter, r *http.Request, principal identity.Principal, action, target string, status int) {
	h.audit(w, r, principal, action, target, status)
}

func (h *Handler) audit(w http.ResponseWriter, r *http.Request, principal identity.Principal, action, target string, status int) {
	if h.logger == nil {
		return
	}
	h.logger.Info("admin_audit",
		slog.String("event", "admin_audit"),
		slog.Int64("actor_user_id", principal.User.ID),
		slog.String("actor_username", principal.User.Username),
		slog.String("action", action),
		slog.String("target", target),
		slog.Int("status", status),
		slog.String("request_id", requestIDFromHTTP(w, r)),
	)
}

func requestIDFromHTTP(w http.ResponseWriter, r *http.Request) string {
	if r != nil {
		if id := reqid.FromContext(r.Context()); id != "" {
			return id
		}
	}
	candidates := []string{}
	if w != nil {
		candidates = append(candidates, w.Header().Get(reqid.Header))
	}
	if r != nil {
		candidates = append(candidates, r.Header.Get(reqid.Header), r.Header.Get("traceparent"))
	}
	for _, raw := range candidates {
		if id := reqid.Sanitize(raw); id != "" {
			return id
		}
	}
	return ""
}

// mapAdminError translates shared metadata and diagnostics domain sentinels into HTTP errors.
func mapAdminError(w http.ResponseWriter, err error) (int, bool) {
	switch {
	case errors.Is(err, ErrMetadataNotFound):
		httpedge.WriteError(w, http.StatusNotFound, "not_found", "item metadata not found")
		return http.StatusNotFound, true
	case errors.Is(err, ErrUnknownMetadataProvider):
		httpedge.WriteError(w, http.StatusBadRequest, "unknown_provider", err.Error())
		return http.StatusBadRequest, true
	case errors.Is(err, ErrInvalidArtworkSlot):
		httpedge.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return http.StatusBadRequest, true
	case errors.Is(err, ErrInvalidArtworkImage):
		httpedge.WriteError(w, http.StatusBadRequest, "invalid_image", err.Error())
		return http.StatusBadRequest, true
	case errors.Is(err, ErrArtworkTooLarge), errors.Is(err, metacodec.ErrPayloadTooLarge):
		httpedge.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large", err.Error())
		return http.StatusRequestEntityTooLarge, true
	case errors.Is(err, metacodec.ErrUnknownCodec),
		errors.Is(err, metacodec.ErrInvalidFormat),
		errors.Is(err, metacodec.ErrUnsupportedVersion),
		errors.Is(err, metacodec.ErrEmptyPayload):
		httpedge.WriteError(w, http.StatusBadRequest, "invalid_metadata", err.Error())
		return http.StatusBadRequest, true
	case errors.Is(err, ErrDiagnosticTargetNotFound):
		httpedge.WriteError(w, http.StatusNotFound, "not_found", "requested media diagnostic target not found")
		return http.StatusNotFound, true
	case errors.Is(err, ErrInvalidMediaDiagnosticsRequest), errors.Is(err, diagnostics.ErrInvalidDiagnosticsFilter):
		httpedge.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return http.StatusBadRequest, true
	case errors.Is(err, catalog.ErrNotFound):
		httpedge.WriteError(w, http.StatusNotFound, "not_found", "requested resource not found")
		return http.StatusNotFound, true
	}
	return 0, false
}
