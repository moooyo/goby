package adminapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/http/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	mpcompute "github.com/moooyo/goby/internal/mediaplane/compute"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/obs"
	"github.com/moooyo/goby/internal/platform/search"
)

// NewPprofHandler exposes net/http/pprof profiles under /admin/v1/debug/pprof/*
// strictly behind admin bearer authentication or constant-time GOBY_METRICS_TOKEN
// verification (matching GET /admin/v1/metrics). Goby never serves
// http.DefaultServeMux, so unauthenticated /debug/pprof is never exposed.
func NewPprofHandler(identitySvc *identity.Service, metricsToken string) http.Handler {
	staticToken := strings.TrimSpace(metricsToken)

	pprofMux := http.NewServeMux()
	pprofMux.HandleFunc("/debug/pprof/", pprof.Index)
	pprofMux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	pprofMux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	pprofMux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	pprofMux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	for _, name := range []string{"heap", "goroutine", "allocs", "block", "mutex", "threadcreate"} {
		pprofMux.Handle("/debug/pprof/"+name, pprof.Handler(name))
	}
	stripped := http.StripPrefix("/admin/v1", pprofMux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		authorized := staticToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(staticToken)) == 1
		if !authorized {
			if identitySvc == nil {
				writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session token")
				return
			}
			principal, err := identitySvc.ResolveToken(r.Context(), tok)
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
		}

		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/admin/v1/debug/pprof" {
			pprof.Index(w, r)
			return
		}
		stripped.ServeHTTP(w, r)
	})
}

// --- Adapter: obs.HTTPMetrics -> HTTPMetricsProvider ---

type httpMetricsAdapter struct {
	metrics *obs.HTTPMetrics
}

// NewHTTPMetricsProvider wraps an *obs.HTTPMetrics collector for OpenMetrics rendering.
func NewHTTPMetricsProvider(m *obs.HTTPMetrics) HTTPMetricsProvider {
	if m == nil {
		return nil
	}
	return httpMetricsAdapter{metrics: m}
}

func (a httpMetricsAdapter) HTTPMetrics() HTTPMetricsSnapshot {
	if a.metrics == nil {
		return HTTPMetricsSnapshot{}
	}
	raw := a.metrics.Snapshot()
	reqs := make([]HTTPMetricCount, len(raw.Requests))
	for i, r := range raw.Requests {
		reqs[i] = HTTPMetricCount{
			Group:  r.Group,
			Method: r.Method,
			Status: r.Status,
			Count:  r.Count,
		}
	}
	hists := make([]HTTPHistogramSnapshot, len(raw.Histograms))
	for i, h := range raw.Histograms {
		hists[i] = HTTPHistogramSnapshot{
			Group:        h.Group,
			Buckets:      h.Buckets,
			BucketCounts: h.BucketCounts,
			Count:        h.Count,
			SumSeconds:   h.SumSeconds,
		}
	}
	return HTTPMetricsSnapshot{
		Requests:   reqs,
		Histograms: hists,
	}
}

// --- Adapter: PGPoolStatsFunc -> PGPoolStatsProvider ---

// PGPoolStatsFunc adapts a snapshot callback to PGPoolStatsProvider without
// coupling adminapi to PostgreSQL drivers.
type PGPoolStatsFunc func() []PGPoolStatsSnapshot

// PGPoolStats invokes f and returns its pool statistics snapshots.
func (f PGPoolStatsFunc) PGPoolStats() []PGPoolStatsSnapshot {
	if f == nil {
		return nil
	}
	return f()
}

// --- Adapter: mediaplane.Service -> IndexBlobStatsProvider ---

type indexBlobStatsAdapter struct {
	svc *mediaplane.Service
}

// NewIndexBlobStatsProvider wraps a *mediaplane.Service as an IndexBlobStatsProvider.
func NewIndexBlobStatsProvider(svc *mediaplane.Service) IndexBlobStatsProvider {
	return indexBlobStatsAdapter{svc: svc}
}

func (a indexBlobStatsAdapter) IndexBlobStats() IndexBlobStatsSnapshot {
	if a.svc == nil {
		return IndexBlobStatsSnapshot{}
	}
	st := a.svc.IndexStats()
	return IndexBlobStatsSnapshot{
		Hits:    st.BlobHits,
		Misses:  st.BlobMisses,
		Corrupt: st.BlobCorrupt,
	}
}

// --- Adapter: mpcompute.Router -> ComputeRouterStatsProvider ---

type computeRouterStatsAdapter struct {
	router *mpcompute.Router
}

// NewComputeRouterStatsProvider wraps a *mpcompute.Router as a ComputeRouterStatsProvider.
func NewComputeRouterStatsProvider(router *mpcompute.Router) ComputeRouterStatsProvider {
	return computeRouterStatsAdapter{router: router}
}

func (a computeRouterStatsAdapter) ComputeRouterStats() ComputeRouterStatsSnapshot {
	if a.router == nil {
		return ComputeRouterStatsSnapshot{}
	}
	st := a.router.Stats()
	return ComputeRouterStatsSnapshot{
		Forwarded: st.Forwarded,
		Failovers: st.Failovers,
		Local:     st.Local,
	}
}

// --- Adapter: identity.KeyRingManager -> KeyRotator ---

type keyRotatorAdapter struct {
	manager    *identity.KeyRingManager
	signer     *ticket.Signer
	workerAuth *workerwire.Authenticator
}

var _ KeyRotator = (*keyRotatorAdapter)(nil)

// NewKeyRotator adapts a KeyRingManager (with optional fallback direct signer
// and worker authenticator) to the adminapi KeyRotator interface.
func NewKeyRotator(mgr *identity.KeyRingManager, signer *ticket.Signer, workerAuth *workerwire.Authenticator) KeyRotator {
	return &keyRotatorAdapter{
		manager:    mgr,
		signer:     signer,
		workerAuth: workerAuth,
	}
}

func (a *keyRotatorAdapter) RotateTicketKeys(ring ticket.KeyRing) error {
	if a.manager != nil {
		return a.manager.RotateTicketKeys(ring)
	}
	if a.signer == nil {
		return ErrKeyRingNotConfigured
	}
	return a.signer.Rotate(ring)
}

func (a *keyRotatorAdapter) RotateTicketKeysContext(ctx context.Context, ring ticket.KeyRing) error {
	if a.manager != nil {
		return a.manager.RotateTicketKeysContext(ctx, ring)
	}
	return a.RotateTicketKeys(ring)
}

func (a *keyRotatorAdapter) RotateWorkerKeys(ring workerwire.KeyRing) error {
	if a.manager != nil {
		return a.manager.RotateWorkerKeys(ring)
	}
	if a.workerAuth == nil {
		return ErrKeyRingNotConfigured
	}
	return a.workerAuth.Rotate(ring)
}

func (a *keyRotatorAdapter) RotateWorkerKeysContext(ctx context.Context, ring workerwire.KeyRing) error {
	if a.manager != nil {
		return a.manager.RotateWorkerKeysContext(ctx, ring)
	}
	return a.RotateWorkerKeys(ring)
}

func (a *keyRotatorAdapter) KeyRingStatus() KeyRingStatus {
	var st KeyRingStatus
	if a.signer != nil {
		st.TicketActiveEpoch, st.TicketKeyCount = a.signer.KeyRingStats()
	}
	if a.workerAuth != nil {
		st.WorkerActiveEpoch, st.WorkerKeyCount = a.workerAuth.KeyRingStats()
	}
	return st
}

// --- Adapter: RestartCountingSearchEngine ---

// RestartCountingSearchEngine wraps *search.Client so SearchSyncer.Start's
// SetOnRestart registration also increments the node's search restart counter.
type RestartCountingSearchEngine struct {
	*search.Client
	restarts *atomic.Int64
}

// NewRestartCountingSearchEngine wraps client so restart callbacks increment restarts.
func NewRestartCountingSearchEngine(client *search.Client, restarts *atomic.Int64) *RestartCountingSearchEngine {
	return &RestartCountingSearchEngine{
		Client:   client,
		restarts: restarts,
	}
}

// SetOnRestart installs a restart callback that increments the restart counter before invoking fn.
func (e *RestartCountingSearchEngine) SetOnRestart(fn func()) {
	e.Client.SetOnRestart(func() {
		if e.restarts != nil {
			e.restarts.Add(1)
		}
		if fn != nil {
			fn()
		}
	})
}

// --- Adapter: ExtendedOpsMetricsCollector ---

const (
	// DefaultExtendedJobStatsCacheTTL bounds how frequently OpenMetrics scrapes
	// query the job queue for per-state counts on PostgreSQL-backed nodes.
	DefaultExtendedJobStatsCacheTTL = 5 * time.Second
	extendedJobStatsQueryTimeout    = 250 * time.Millisecond
)

// ExtendedOpsMetricsConfig supplies runtime telemetry dependencies for
// NewExtendedOpsMetricsCollector.
type ExtendedOpsMetricsConfig struct {
	SearchClient   *search.Client
	SearchSyncer   *catalog.SearchSyncer
	SearchRestarts *atomic.Int64
	ComputeRing    *cluster.Ring
	Identity       *identity.Service
	BusEpochResets *atomic.Int64
	JobQueue       jobs.Queue
	JobCacheTTL    time.Duration
	Now            func() time.Time
}

type extendedOpsMetricsCollector struct {
	searchClient   *search.Client
	searchSyncer   *catalog.SearchSyncer
	searchRestarts *atomic.Int64
	computeRing    *cluster.Ring
	identity       *identity.Service
	busEpochResets *atomic.Int64
	jobQueue       jobs.Queue
	now            func() time.Time

	jobMu         sync.Mutex
	jobCacheTTL   time.Duration
	lastJobSample time.Time
	cachedQueued  int64
	cachedRunning int64
	cachedFailed  int64
}

// NewExtendedOpsMetricsCollector constructs an ExtendedOpsMetricsProvider that
// aggregates search, cluster peer, revocation, event-bus, and job queue stats.
func NewExtendedOpsMetricsCollector(cfg ExtendedOpsMetricsConfig) ExtendedOpsMetricsProvider {
	return &extendedOpsMetricsCollector{
		searchClient:   cfg.SearchClient,
		searchSyncer:   cfg.SearchSyncer,
		searchRestarts: cfg.SearchRestarts,
		computeRing:    cfg.ComputeRing,
		identity:       cfg.Identity,
		busEpochResets: cfg.BusEpochResets,
		jobQueue:       cfg.JobQueue,
		now:            cfg.Now,
		jobCacheTTL:    cfg.JobCacheTTL,
	}
}

func (a *extendedOpsMetricsCollector) ExtendedOpsMetrics() ExtendedOpsMetricsSnapshot {
	if a == nil {
		return ExtendedOpsMetricsSnapshot{}
	}
	now := time.Now().UTC()
	if a.now != nil {
		now = a.now().UTC()
	}

	var snap ExtendedOpsMetricsSnapshot
	if a.searchClient != nil {
		snap.SearchReady = a.searchClient.Ready()
	}
	if a.searchSyncer != nil {
		snap.SearchLastSeq = a.searchSyncer.LastSeq()
	}
	if a.searchRestarts != nil {
		snap.SearchRestarts = a.searchRestarts.Load()
	}
	if a.computeRing != nil {
		snap.ClusterPeersActive = len(a.computeRing.Peers())
	}
	if a.identity != nil {
		if rev := a.identity.RevocationCache(); rev != nil {
			snap.RevocationStale = rev.IsStale(now)
		}
	}
	if a.busEpochResets != nil {
		snap.BusEpochResets = a.busEpochResets.Load()
	}
	snap.JobsQueued, snap.JobsRunning, snap.JobsFailed = a.sampleJobCounts(now)
	return snap
}

func (a *extendedOpsMetricsCollector) sampleJobCounts(now time.Time) (queued, running, failed int64) {
	if a.jobQueue == nil {
		return 0, 0, 0
	}

	a.jobMu.Lock()
	if a.jobCacheTTL > 0 && !a.lastJobSample.IsZero() && now.Sub(a.lastJobSample) < a.jobCacheTTL {
		q, r, f := a.cachedQueued, a.cachedRunning, a.cachedFailed
		a.jobMu.Unlock()
		return q, r, f
	}
	a.jobMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), extendedJobStatsQueryTimeout)
	defer cancel()

	q, r, f, err := a.jobQueue.CountByState(ctx)
	sampled := err == nil

	a.jobMu.Lock()
	a.lastJobSample = now
	if sampled {
		a.cachedQueued = q
		a.cachedRunning = r
		a.cachedFailed = f
	}
	q, r, f = a.cachedQueued, a.cachedRunning, a.cachedFailed
	a.jobMu.Unlock()
	return q, r, f
}
