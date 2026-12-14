package adminapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	maxJSONBodyBytes      = 1 << 20        // 1 MiB for admin JSON commands
	maxImportBodyBytes    = (4 << 20) + 16 // slightly above metacodec 4 MiB cap so codec reports ErrPayloadTooLarge
	maxArtworkUploadBytes = 32 << 20       // 32 MiB cap for uploaded poster/backdrop/logo artwork
)

var (
	// ErrMetadataNotFound indicates the target item does not exist in the metadata store.
	ErrMetadataNotFound = errors.New("adminapi: metadata not found")
	// ErrUnknownMetadataProvider indicates the requested metadata provider is not registered.
	ErrUnknownMetadataProvider = errors.New("adminapi: unknown metadata provider")
	// ErrInvalidArtworkSlot indicates an unsupported artwork slot was requested.
	ErrInvalidArtworkSlot = errors.New("adminapi: invalid artwork slot")
	// ErrInvalidArtworkImage indicates uploaded artwork bytes failed image validation.
	ErrInvalidArtworkImage = errors.New("adminapi: invalid artwork image")
	// ErrArtworkTooLarge indicates an uploaded artwork image exceeds the maximum size.
	ErrArtworkTooLarge = errors.New("adminapi: artwork payload too large")
	// ErrKeyRingNotConfigured indicates the requested signing or auth key ring is not active on this node.
	ErrKeyRingNotConfigured = identity.ErrKeyRingNotConfigured
)

// KeyRingStatus reports non-secret active epoch metadata for ticket and worker key rings.
type KeyRingStatus struct {
	TicketActiveEpoch uint32 `json:"ticket_active_epoch"`
	TicketKeyCount    int    `json:"ticket_key_count"`
	WorkerActiveEpoch uint32 `json:"worker_active_epoch"`
	WorkerKeyCount    int    `json:"worker_key_count"`
}

// KeyRotator atomically rotates media capability ticket and/or mutual-HMAC
// worker/peer key rings without interrupting in-flight traffic.
type KeyRotator interface {
	RotateTicketKeys(ring ticket.KeyRing) error
	RotateWorkerKeys(ring workerwire.KeyRing) error
	KeyRingStatus() KeyRingStatus
}

// MetadataDocument pairs canonical goby.meta.v1 metadata with its locked field list.
type MetadataDocument struct {
	ItemID       int64                       `json:"item_id"`
	Metadata     metacodec.CanonicalMetadata `json:"metadata"`
	LockedFields []string                    `json:"locked_fields"`
}

// MetadataSearchRequest carries search criteria for metadata provider lookup.
type MetadataSearchRequest struct {
	Query    string
	Kind     string
	Year     int
	Language string
}

// MetadataCandidate describes one candidate match returned by a metadata provider search.
type MetadataCandidate struct {
	Provider      string  `json:"provider"`
	ExternalID    string  `json:"external_id"`
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title,omitempty"`
	Year          int     `json:"year,omitempty"`
	Overview      string  `json:"overview,omitempty"`
	PosterURL     string  `json:"poster_url,omitempty"`
	Kind          string  `json:"kind,omitempty"`
	Confidence    float64 `json:"confidence,omitempty"`
}

// MetadataAdmin abstracts canonical metadata management, codec import/export,
// provider search, re-identification, and field unlocking so adminapi remains
// decoupled from concrete storage implementations.
type MetadataAdmin interface {
	GetMetadata(ctx context.Context, itemID int64) (MetadataDocument, error)
	UpdateMetadata(ctx context.Context, itemID int64, doc metacodec.CanonicalMetadata, lockFields []string) (MetadataDocument, error)
	ImportMetadata(ctx context.Context, itemID int64, format string, r io.Reader) (MetadataDocument, error)
	ExportMetadata(ctx context.Context, itemID int64, format string, w io.Writer) (contentType string, err error)
	ListMetadataProviders(ctx context.Context) []string
	SearchMetadata(ctx context.Context, provider string, req MetadataSearchRequest) ([]MetadataCandidate, error)
	ScrapeMetadata(ctx context.Context, itemID int64, provider, externalID string, unlockAll bool) (MetadataDocument, error)
	UnlockMetadataFields(ctx context.Context, itemID int64, fields []string, unlockAll bool) (MetadataDocument, error)
	UploadItemArtwork(ctx context.Context, itemID int64, slot string, data []byte) (MetadataDocument, error)
	DeleteItemArtwork(ctx context.Context, itemID int64, slot string) (MetadataDocument, error)
}

// SegmentStatsProvider exposes segment cache counters for OpenMetrics rendering.
// Satisfied directly by segcache.Store.
type SegmentStatsProvider interface {
	Stats() segcache.Stats
}

// SchedulerStatsProvider exposes transcode scheduler utilization counters for
// OpenMetrics rendering. Satisfied directly by *compute.Scheduler.
type SchedulerStatsProvider interface {
	Stats() compute.SchedulerStats
}

// CatalogMetricsSnapshot captures point-in-time CQRS catalog shard and cache
// telemetry without coupling adminapi directly to internal/core/catalog.
type CatalogMetricsSnapshot struct {
	LoadedShards   int
	DegradedShards int
	TotalItems     int
	MemoryBytes    int64
	MaxMemoryBytes int64
	CachedUsers    int
	PatchCount     int64
	RebuildCount   int64
}

// CatalogStatsProvider exposes CQRS catalog telemetry for OpenMetrics rendering.
type CatalogStatsProvider interface {
	CatalogMetrics() CatalogMetricsSnapshot
}

// HTTPMetricCount represents a single low-cardinality HTTP request counter sample.
type HTTPMetricCount struct {
	Group  string
	Method string
	Status string
	Count  uint64
}

// HTTPHistogramSnapshot captures cumulative latency histogram buckets for one route group.
type HTTPHistogramSnapshot struct {
	Group        string
	Buckets      []float64
	BucketCounts []uint64
	Count        uint64
	SumSeconds   float64
}

// HTTPMetricsSnapshot captures point-in-time HTTP request counters and latency histograms.
type HTTPMetricsSnapshot struct {
	Requests   []HTTPMetricCount
	Histograms []HTTPHistogramSnapshot
}

// HTTPMetricsProvider exposes HTTP observability metrics for OpenMetrics rendering.
type HTTPMetricsProvider interface {
	HTTPMetrics() HTTPMetricsSnapshot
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

// IndexBlobStatsSnapshot captures precomputed goby.idx.v1 L2 index blob counters.
type IndexBlobStatsSnapshot struct {
	Hits    uint64
	Misses  uint64
	Corrupt uint64
}

// IndexBlobStatsProvider exposes precomputed index blob telemetry for OpenMetrics rendering.
type IndexBlobStatsProvider interface {
	IndexBlobStats() IndexBlobStatsSnapshot
}

// ComputeRouterStatsSnapshot captures consistent-hash compute owner routing counters.
type ComputeRouterStatsSnapshot struct {
	Forwarded uint64
	Failovers uint64
	Local     uint64
}

// ComputeRouterStatsProvider exposes compute owner routing telemetry for OpenMetrics rendering.
type ComputeRouterStatsProvider interface {
	ComputeRouterStats() ComputeRouterStatsSnapshot
}

// Config wires core services and clean interfaces into the /admin/v1 HTTP edge.
type Config struct {
	NodeID              string
	Logger              *slog.Logger
	MetricsToken        string
	WebhookToken        string
	Identity            *identity.Service
	Playstate           *playstate.Service
	Workers             *compute.WorkerRegistry
	Jobs                *jobs.Runner
	JobsQueue           jobs.Queue
	Metadata            MetadataAdmin
	ExportBlobs         blob.Store
	IdentityGraph       IdentityGraphAdmin
	Libraries           LibraryAdmin
	OnLibraryDeleted    func(libraryID int64)
	StopPlaybackSession func(ctx context.Context, sessionID int64) error
	SetupLock           SetupLock
	SegmentStats        SegmentStatsProvider
	Diagnostics         *playback.DecisionLog
	MediaDiagnostics    MediaDiagnosticsAdmin
	SchedulerStats      SchedulerStatsProvider
	CatalogStats        CatalogStatsProvider
	HTTPMetrics         HTTPMetricsProvider
	PGPoolStats         PGPoolStatsProvider
	IndexBlobStats      IndexBlobStatsProvider
	ComputeRouterStats  ComputeRouterStatsProvider
	KeyRotator          KeyRotator
	HealthChecker       func(ctx context.Context) error
	Now                 func() time.Time
}

// Handler serves Goby's protocol-neutral administrative control surface (/admin/v1)
// and unauthenticated liveness/readiness endpoint (/healthz).
type Handler struct {
	nodeID              string
	logger              *slog.Logger
	metricsToken        string
	webhookToken        string
	identity            *identity.Service
	playstate           *playstate.Service
	workers             *compute.WorkerRegistry
	jobs                *jobs.Runner
	jobsQueue           jobs.Queue
	metadata            MetadataAdmin
	exportBlobs         blob.Store
	identityGraph       IdentityGraphAdmin
	libraries           LibraryAdmin
	onLibraryDeleted    func(libraryID int64)
	stopPlaybackSession func(ctx context.Context, sessionID int64) error
	setupLock           SetupLock
	segmentStats        SegmentStatsProvider
	diagnostics         *playback.DecisionLog
	mediaDiagnostics    MediaDiagnosticsAdmin
	schedulerStats      SchedulerStatsProvider
	catalogStats        CatalogStatsProvider
	httpMetrics         HTTPMetricsProvider
	pgPoolStats         PGPoolStatsProvider
	indexBlobStats      IndexBlobStatsProvider
	computeRouterStats  ComputeRouterStatsProvider
	keyRotator          KeyRotator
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
		identity:            cfg.Identity,
		playstate:           cfg.Playstate,
		workers:             cfg.Workers,
		jobs:                cfg.Jobs,
		jobsQueue:           cfg.JobsQueue,
		metadata:            cfg.Metadata,
		exportBlobs:         cfg.ExportBlobs,
		identityGraph:       cfg.IdentityGraph,
		libraries:           cfg.Libraries,
		onLibraryDeleted:    cfg.OnLibraryDeleted,
		stopPlaybackSession: cfg.StopPlaybackSession,
		setupLock:           cfg.SetupLock,
		segmentStats:        cfg.SegmentStats,
		diagnostics:         cfg.Diagnostics,
		mediaDiagnostics:    cfg.MediaDiagnostics,
		schedulerStats:      cfg.SchedulerStats,
		catalogStats:        cfg.CatalogStats,
		httpMetrics:         cfg.HTTPMetrics,
		pgPoolStats:         cfg.PGPoolStats,
		indexBlobStats:      cfg.IndexBlobStats,
		computeRouterStats:  cfg.ComputeRouterStats,
		keyRotator:          cfg.KeyRotator,
		healthChecker:       cfg.HealthChecker,
		now:                 nowFn,
	}
}

// Routes returns a stdlib http.ServeMux mounting /healthz and all /admin/v1 endpoints.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Unauthenticated liveness/readiness probe & first-run bootstrap wizard
	mux.HandleFunc("GET /healthz", h.handleHealthz)
	mux.HandleFunc("GET /admin/v1/setup/status", h.handleSetupStatus)
	mux.HandleFunc("POST /admin/v1/setup/initialize", h.handleSetupInitialize)

	// User RBAC & Session management
	mux.HandleFunc("GET /admin/v1/users", h.requireAdmin(h.handleListUsers))
	mux.HandleFunc("POST /admin/v1/users", h.requireAdmin(h.handleCreateUser))
	mux.HandleFunc("PATCH /admin/v1/users/{userId}/policy", h.requireAdmin(h.handleUpdateUserPolicy))
	mux.HandleFunc("POST /admin/v1/users/{userId}/disable", h.requireAdmin(h.handleDisableUser))
	mux.HandleFunc("POST /admin/v1/users/{userId}/enable", h.requireAdmin(h.handleEnableUser))
	mux.HandleFunc("POST /admin/v1/users/{userId}/password", h.requireAdmin(h.handleResetUserPassword))
	mux.HandleFunc("GET /admin/v1/users/{userId}/sessions", h.requireAdmin(h.handleListUserSessions))
	mux.HandleFunc("DELETE /admin/v1/sessions/{sessionId}", h.requireAdmin(h.handleRevokeSession))

	// Library management
	mux.HandleFunc("GET /admin/v1/libraries", h.requireAdmin(h.handleListLibraries))
	mux.HandleFunc("POST /admin/v1/libraries", h.requireAdmin(h.handleCreateLibrary))
	mux.HandleFunc("PATCH /admin/v1/libraries/{libraryId}", h.requireAdmin(h.handleUpdateLibrary))
	mux.HandleFunc("DELETE /admin/v1/libraries/{libraryId}", h.requireAdmin(h.handleDeleteLibrary))

	// Library operations & background jobs
	mux.HandleFunc("POST /admin/v1/libraries/{libraryId}/scan", h.requireAdmin(h.handleEnqueueLibraryScan))
	mux.HandleFunc("POST /admin/v1/webhooks/ingest", h.requireAdminOrWebhookToken(h.handleWebhookIngest))
	mux.HandleFunc("GET /admin/v1/jobs", h.requireAdmin(h.handleListJobs))

	// Transactional identity graph merge & split
	mux.HandleFunc("POST /admin/v1/items/merge", h.requireAdmin(h.handleMergeItems))
	mux.HandleFunc("POST /admin/v1/items/{itemId}/split", h.requireAdmin(h.handleSplitVersion))

	// Playback observation & remote compute fleet
	mux.HandleFunc("GET /admin/v1/playback/active", h.requireAdmin(h.handleActivePlayback))
	mux.HandleFunc("POST /admin/v1/playback/active/{sessionId}/stop", h.requireAdmin(h.handleStopActivePlayback))
	mux.HandleFunc("GET /admin/v1/playback/diagnostics", h.requireAdmin(h.handlePlaybackDiagnostics))
	mux.HandleFunc("GET /admin/v1/workers", h.requireAdmin(h.handleListWorkers))
	mux.HandleFunc("DELETE /admin/v1/workers/{workerId}", h.requireAdmin(h.handleDeleteWorker))

	// Canonical metadata editing, locking, provider search/re-identification, and codec import/export
	mux.HandleFunc("GET /admin/v1/metadata/providers", h.requireAdmin(h.handleListMetadataProviders))
	mux.HandleFunc("GET /admin/v1/metadata/search", h.requireAdmin(h.handleSearchMetadata))
	mux.HandleFunc("GET /admin/v1/items/{itemId}/metadata", h.requireAdmin(h.handleGetMetadata))
	mux.HandleFunc("PUT /admin/v1/items/{itemId}/metadata", h.requireAdmin(h.handleUpdateMetadata))
	mux.HandleFunc("POST /admin/v1/items/{itemId}/metadata/scrape", h.requireAdmin(h.handleScrapeMetadata))
	mux.HandleFunc("POST /admin/v1/items/{itemId}/metadata/unlock", h.requireAdmin(h.handleUnlockMetadataFields))
	mux.HandleFunc("POST /admin/v1/items/{itemId}/metadata/import", h.requireAdmin(h.handleImportMetadata))
	mux.HandleFunc("GET /admin/v1/items/{itemId}/metadata/export", h.requireAdmin(h.handleExportMetadata))
	mux.HandleFunc("POST /admin/v1/items/{itemId}/artwork/{slot}", h.requireAdmin(h.handleUploadItemArtwork))
	mux.HandleFunc("DELETE /admin/v1/items/{itemId}/artwork/{slot}", h.requireAdmin(h.handleDeleteItemArtwork))
	mux.HandleFunc("POST /admin/v1/libraries/{libraryId}/metadata/export", h.requireAdmin(h.handleEnqueueLibraryMetadataExport))
	mux.HandleFunc("GET /admin/v1/metadata/exports/{blobKey}", h.requireAdmin(h.handleDownloadMetadataExport))

	// Media diagnostics, probe retry, online rescrape & local sidecar re-import
	mux.HandleFunc("GET /admin/v1/diagnostics/media", h.requireAdmin(h.handleMediaDiagnostics))
	mux.HandleFunc("POST /admin/v1/assets/{assetId}/reprobe", h.requireAdmin(h.handleReprobeAsset))
	mux.HandleFunc("POST /admin/v1/libraries/{libraryId}/reprobe", h.requireAdmin(h.handleReprobeLibrary))
	mux.HandleFunc("POST /admin/v1/items/{itemId}/rescrape", h.requireAdmin(h.handleRescrapeItem))
	mux.HandleFunc("POST /admin/v1/items/{itemId}/reimport-sidecars", h.requireAdmin(h.handleReimportItemSidecars))

	// Zero-downtime live key rotation
	mux.HandleFunc("POST /admin/v1/security/rotate-keys", h.requireAdmin(h.handleRotateKeys))

	// Compact OpenMetrics runtime telemetry (admin session OR static metrics scrape token)
	mux.HandleFunc("GET /admin/v1/metrics", h.requireAdminOrMetricsToken(h.handleMetrics))

	return mux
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
			writeJSON(w, http.StatusServiceUnavailable, HealthResponse{
				Status: "unavailable",
				NodeID: h.nodeID,
			})
			return
		}
	}
	writeJSON(w, http.StatusOK, HealthResponse{
		Status: "ok",
		NodeID: h.nodeID,
	})
}

type adminHandler func(w http.ResponseWriter, r *http.Request, principal identity.Principal)

func (h *Handler) requireAdmin(next adminHandler) http.HandlerFunc {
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
		if principal.User.Role != identity.RoleAdmin {
			writeError(w, http.StatusForbidden, "admin_required", "administrator privileges are required")
			return
		}
		next(w, r, principal)
	}
}

func (h *Handler) requireAdminOrMetricsToken(next adminHandler) http.HandlerFunc {
	adminChecked := h.requireAdmin(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if h.metricsToken != "" {
			if tok, ok := extractBearerToken(r.Header.Get("Authorization")); ok {
				if subtle.ConstantTimeCompare([]byte(tok), []byte(h.metricsToken)) == 1 {
					next(w, r, identity.Principal{})
					return
				}
			}
		}
		adminChecked(w, r)
	}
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
