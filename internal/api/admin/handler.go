package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	maxJSONBodyBytes   = 1 << 20        // 1 MiB for admin JSON commands
	maxImportBodyBytes = (4 << 20) + 16 // slightly above metacodec 4 MiB cap so codec reports ErrPayloadTooLarge
)

// ErrMetadataNotFound indicates the target item does not exist in the metadata store.
var ErrMetadataNotFound = errors.New("adminapi: metadata not found")

// MetadataDocument pairs canonical goby.meta.v1 metadata with its locked field list.
type MetadataDocument struct {
	ItemID       int64                       `json:"item_id"`
	Metadata     metacodec.CanonicalMetadata `json:"metadata"`
	LockedFields []string                    `json:"locked_fields"`
}

// MetadataAdmin abstracts canonical metadata management and codec import/export
// so adminapi remains decoupled from concrete storage implementations.
type MetadataAdmin interface {
	GetMetadata(ctx context.Context, itemID int64) (MetadataDocument, error)
	UpdateMetadata(ctx context.Context, itemID int64, doc metacodec.CanonicalMetadata, lockFields []string) (MetadataDocument, error)
	ImportMetadata(ctx context.Context, itemID int64, format string, r io.Reader) (MetadataDocument, error)
	ExportMetadata(ctx context.Context, itemID int64, format string, w io.Writer) (contentType string, err error)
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

// Config wires core services and clean interfaces into the /admin/v1 HTTP edge.
type Config struct {
	NodeID         string
	Identity       *identity.Service
	Playstate      *playstate.Service
	Workers        *compute.WorkerRegistry
	Jobs           *jobs.Runner
	Metadata       MetadataAdmin
	Libraries      LibraryAdmin
	SetupLock      SetupLock
	SegmentStats   SegmentStatsProvider
	Diagnostics    *playback.DecisionLog
	SchedulerStats SchedulerStatsProvider
	CatalogStats   CatalogStatsProvider
	Now            func() time.Time
}

// Handler serves Goby's protocol-neutral administrative control surface (/admin/v1)
// and unauthenticated liveness/readiness endpoint (/healthz).
type Handler struct {
	nodeID         string
	identity       *identity.Service
	playstate      *playstate.Service
	workers        *compute.WorkerRegistry
	jobs           *jobs.Runner
	metadata       MetadataAdmin
	libraries      LibraryAdmin
	setupLock      SetupLock
	segmentStats   SegmentStatsProvider
	diagnostics    *playback.DecisionLog
	schedulerStats SchedulerStatsProvider
	catalogStats   CatalogStatsProvider
	now            func() time.Time
}

// NewHandler constructs an adminapi Handler.
func NewHandler(cfg Config) *Handler {
	nodeID := strings.TrimSpace(cfg.NodeID)
	if nodeID == "" {
		nodeID = "goby-node"
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Handler{
		nodeID:         nodeID,
		identity:       cfg.Identity,
		playstate:      cfg.Playstate,
		workers:        cfg.Workers,
		jobs:           cfg.Jobs,
		metadata:       cfg.Metadata,
		libraries:      cfg.Libraries,
		setupLock:      cfg.SetupLock,
		segmentStats:   cfg.SegmentStats,
		diagnostics:    cfg.Diagnostics,
		schedulerStats: cfg.SchedulerStats,
		catalogStats:   cfg.CatalogStats,
		now:            nowFn,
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
	mux.HandleFunc("DELETE /admin/v1/sessions/{sessionId}", h.requireAdmin(h.handleRevokeSession))

	// Library management
	mux.HandleFunc("GET /admin/v1/libraries", h.requireAdmin(h.handleListLibraries))
	mux.HandleFunc("POST /admin/v1/libraries", h.requireAdmin(h.handleCreateLibrary))

	// Library operations
	mux.HandleFunc("POST /admin/v1/libraries/{libraryId}/scan", h.requireAdmin(h.handleEnqueueLibraryScan))

	// Playback observation & remote compute fleet
	mux.HandleFunc("GET /admin/v1/playback/active", h.requireAdmin(h.handleActivePlayback))
	mux.HandleFunc("GET /admin/v1/playback/diagnostics", h.requireAdmin(h.handlePlaybackDiagnostics))
	mux.HandleFunc("GET /admin/v1/workers", h.requireAdmin(h.handleListWorkers))
	mux.HandleFunc("DELETE /admin/v1/workers/{workerId}", h.requireAdmin(h.handleDeleteWorker))

	// Canonical metadata editing, locking, and codec import/export
	mux.HandleFunc("GET /admin/v1/items/{itemId}/metadata", h.requireAdmin(h.handleGetMetadata))
	mux.HandleFunc("PUT /admin/v1/items/{itemId}/metadata", h.requireAdmin(h.handleUpdateMetadata))
	mux.HandleFunc("POST /admin/v1/items/{itemId}/metadata/import", h.requireAdmin(h.handleImportMetadata))
	mux.HandleFunc("GET /admin/v1/items/{itemId}/metadata/export", h.requireAdmin(h.handleExportMetadata))

	// Compact OpenMetrics runtime telemetry
	mux.HandleFunc("GET /admin/v1/metrics", h.requireAdmin(h.handleMetrics))

	return mux
}

// HealthResponse is returned by GET /healthz.
type HealthResponse struct {
	Status string `json:"status"`
	NodeID string `json:"node_id"`
}

func (h *Handler) handleHealthz(w http.ResponseWriter, _ *http.Request) {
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
