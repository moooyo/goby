package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/obs"
	"github.com/moooyo/goby/internal/platform/search"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	DefaultExtendedJobStatsCacheTTL = 5 * time.Second
	extendedJobStatsQueryTimeout    = 250 * time.Millisecond
)

// ExtendedOpsMetricsConfig supplies runtime telemetry dependencies for
// NewExtendedOpsMetricsCollector.
type ExtendedOpsMetricsConfig struct {
	SearchClient *search.Client
	SearchSyncer *catalog.SearchSyncer
	JobQueue     jobs.Queue
	JobCacheTTL  time.Duration
	Now          func() time.Time
}

type extendedOpsMetricsCollector struct {
	searchClient *search.Client
	searchSyncer *catalog.SearchSyncer
	jobQueue     jobs.Queue
	now          func() time.Time

	jobMu         sync.Mutex
	jobCacheTTL   time.Duration
	lastJobSample time.Time
	cachedQueued  int64
	cachedRunning int64
	cachedFailed  int64
}

// NewExtendedOpsMetricsCollector constructs an ExtendedOpsMetricsProvider that
// aggregates search and job queue stats.
func NewExtendedOpsMetricsCollector(cfg ExtendedOpsMetricsConfig) ExtendedOpsMetricsProvider {
	return &extendedOpsMetricsCollector{
		searchClient: cfg.SearchClient,
		searchSyncer: cfg.SearchSyncer,
		jobQueue:     cfg.JobQueue,
		now:          cfg.Now,
		jobCacheTTL:  cfg.JobCacheTTL,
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
		status := a.searchSyncer.Status()
		snap.InvalidationAge = status.InvalidationAge
		snap.SearchVisibilityLag = status.SearchVisibilityLag
		snap.SearchRebuilding = status.SearchRebuilding
		snap.SearchDegraded = status.SearchDegraded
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

// ExtendedOpsMetricsSnapshot reuses obs.ExtendedOpsMetricsSnapshot directly.
type ExtendedOpsMetricsSnapshot = obs.ExtendedOpsMetricsSnapshot

// ExtendedOpsMetricsProvider exposes extended operational telemetry for
// OpenMetrics rendering on GET /admin/v1/metrics.
type ExtendedOpsMetricsProvider interface {
	ExtendedOpsMetrics() ExtendedOpsMetricsSnapshot
}

// SetExtendedOpsMetrics attaches an optional ExtendedOpsMetricsProvider to h
// for OpenMetrics rendering on GET /admin/v1/metrics. Passing nil clears it.
func (h *Handler) SetExtendedOpsMetrics(provider ExtendedOpsMetricsProvider) {
	if h == nil {
		return
	}
	h.extOpsMu.Lock()
	h.extOpsMetrics = provider
	h.extOpsMu.Unlock()
}

func (h *Handler) extendedOpsMetrics() ExtendedOpsMetricsProvider {
	if h == nil {
		return nil
	}
	h.extOpsMu.RLock()
	p := h.extOpsMetrics
	h.extOpsMu.RUnlock()
	return p
}

// ScanLibraryRequest carries optional flags for POST /admin/v1/libraries/{libraryId}/scan.
type ScanLibraryRequest struct {
	Force  bool   `json:"force,omitempty"`
	Prefix string `json:"prefix,omitempty"`
}

// ScanLibraryResponse is returned by POST /admin/v1/libraries/{libraryId}/scan.
type ScanLibraryResponse struct {
	JobID     int64  `json:"job_id"`
	Kind      string `json:"kind"`
	LibraryID int64  `json:"library_id"`
	Prefix    string `json:"prefix,omitempty"`
	Enqueued  bool   `json:"enqueued"`
}

// ActivePlaybackResponse is returned by GET /admin/v1/playback/active.
type ActivePlaybackResponse struct {
	Streams []playstate.ActiveStream `json:"streams"`
	Total   int                      `json:"total"`
}

// PlaybackDiagnosticsResponse is returned by GET /admin/v1/playback/diagnostics.
type PlaybackDiagnosticsResponse struct {
	Summary playback.DecisionSummary `json:"summary"`
	Recent  []playback.DecisionTrace `json:"recent"`
}

// JobSummary is one background job entry returned by GET /admin/v1/jobs.
type JobSummary struct {
	ID          int64           `json:"id"`
	Kind        string          `json:"kind"`
	ResourceKey string          `json:"resource_key"`
	Priority    int16           `json:"priority"`
	State       jobs.JobState   `json:"state"`
	Attempts    int             `json:"attempts"`
	MaxAttempts int             `json:"max_attempts"`
	LastError   string          `json:"last_error,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// JobsResponse is returned by GET /admin/v1/jobs.
type JobsResponse struct {
	Jobs  []JobSummary `json:"jobs"`
	Total int          `json:"total"`
}

// TriggerBlobGCResponse is returned by POST /admin/v1/blobs/gc.
type TriggerBlobGCResponse struct {
	JobID    int64  `json:"job_id,omitempty"`
	Kind     string `json:"kind"`
	Enqueued bool   `json:"enqueued"`
}

func (h *Handler) handleEnqueueBlobGC(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (TriggerBlobGCResponse, error) {
	if h.jobs == nil && h.jobsQueue == nil {
		return TriggerBlobGCResponse{}, httpedge.ServiceUnavailable("job runner unavailable")
	}
	audit.SetTarget("blobs:global")
	req := jobs.EnqueueRequest{
		Kind:        jobs.KindBlobGC,
		ResourceKey: "blob_gc:global",
		Priority:    -10,
	}
	var (
		jobID    int64
		inserted bool
		err      error
	)
	if h.jobs != nil {
		jobID, inserted, err = h.jobs.Enqueue(r.Context(), req)
	} else {
		jobID, inserted, err = h.jobsQueue.Enqueue(r.Context(), req)
	}
	if err != nil {
		return TriggerBlobGCResponse{}, httpedge.InternalError("failed to enqueue blob gc")
	}
	return TriggerBlobGCResponse{
		JobID:    jobID,
		Kind:     jobs.KindBlobGC,
		Enqueued: inserted,
	}, nil
}

func (h *Handler) handleEnqueueLibraryScan(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req ScanLibraryRequest, audit *httpedge.AuditScope) (ScanLibraryResponse, error) {
	if h.jobs == nil {
		return ScanLibraryResponse{}, httpedge.ServiceUnavailable("job runner unavailable")
	}
	libraryID, ok := httpedge.ParsePositiveID(r.PathValue("libraryId"))
	if !ok {
		return ScanLibraryResponse{}, httpedge.BadRequest("invalid libraryId")
	}
	audit.SetTarget(fmt.Sprintf("library:%d", libraryID))

	var cleanPrefix string
	if rawPrefix := strings.TrimSpace(req.Prefix); rawPrefix != "" {
		var err error
		cleanPrefix, err = storage.CleanRelPath(rawPrefix)
		if err != nil {
			return ScanLibraryResponse{}, httpedge.BadRequest("invalid scan prefix")
		}
	}

	resourceKey := fmt.Sprintf("library:%d", libraryID)
	payload := map[string]any{
		"library_id": libraryID,
		"force":      req.Force,
	}
	if cleanPrefix != "" {
		resourceKey = fmt.Sprintf("library:%d:prefix:%s", libraryID, cleanPrefix)
		payload["prefix"] = cleanPrefix
	}

	jobID, inserted, err := h.jobs.Enqueue(r.Context(), jobs.EnqueueRequest{
		Kind:        jobs.KindLibraryScan,
		ResourceKey: resourceKey,
		Priority:    50,
		Payload:     payload,
	})
	if err != nil {
		return ScanLibraryResponse{}, httpedge.InternalError("failed to enqueue library scan")
	}
	return ScanLibraryResponse{
		JobID:     jobID,
		Kind:      jobs.KindLibraryScan,
		LibraryID: libraryID,
		Prefix:    cleanPrefix,
		Enqueued:  inserted,
	}, nil
}

const (
	defaultJobsLimit = 50
	maxJobsLimit     = 200
)

func (h *Handler) handleListJobs(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody) (JobsResponse, error) {
	if h.jobsQueue == nil && h.jobs == nil {
		return JobsResponse{}, httpedge.ServiceUnavailable("job queue unavailable")
	}
	limit, ok := httpedge.ParseIntQuery(r, "limit", defaultJobsLimit, 0, maxJobsLimit)
	if !ok || limit <= 0 {
		return JobsResponse{}, httpedge.BadRequest("limit must be a positive integer")
	}

	q := r.URL.Query()
	stateStr := strings.ToLower(strings.TrimSpace(q.Get("state")))
	var state jobs.JobState
	switch stateStr {
	case "":
	case string(jobs.StateQueued), string(jobs.StateRunning), string(jobs.StateDone), string(jobs.StateFailed):
		state = jobs.JobState(stateStr)
	default:
		return JobsResponse{}, httpedge.BadRequest("state must be one of queued|running|done|failed")
	}
	kind := strings.TrimSpace(q.Get("kind"))

	var (
		list []jobs.Job
		err  error
	)
	if h.jobsQueue != nil {
		list, err = h.jobsQueue.ListRecent(r.Context(), limit, state, kind)
	} else {
		list, err = h.jobs.ListRecent(r.Context(), limit, state, kind)
	}
	if err != nil {
		return JobsResponse{}, httpedge.InternalError("failed to list jobs")
	}
	out := make([]JobSummary, 0, len(list))
	for _, j := range list {
		out = append(out, JobSummary{
			ID:          j.ID,
			Kind:        j.Kind,
			ResourceKey: j.ResourceKey,
			Priority:    j.Priority,
			State:       j.State,
			Attempts:    j.Attempts,
			MaxAttempts: j.MaxAttempts,
			LastError:   j.LastError,
			Payload:     j.Payload,
			CreatedAt:   j.CreatedAt,
			UpdatedAt:   j.UpdatedAt,
		})
	}
	return JobsResponse{Jobs: out, Total: len(out)}, nil
}

func (h *Handler) handleActivePlayback(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, _ httpedge.NoBody) (ActivePlaybackResponse, error) {
	var streams []playstate.ActiveStream
	if h.playstate != nil {
		streams = h.playstate.ActiveStreams(h.now().UTC())
	}
	if streams == nil {
		streams = []playstate.ActiveStream{}
	}
	sort.Slice(streams, func(i, j int) bool {
		if streams[i].SessionID == streams[j].SessionID {
			return streams[i].PlaybackID < streams[j].PlaybackID
		}
		return streams[i].SessionID < streams[j].SessionID
	})
	return ActivePlaybackResponse{Streams: streams, Total: len(streams)}, nil
}

// handleStopActivePlayback stops an active playback instance identified by
// either its playback_id (used by the Admin UI when safe-integer) or its auth
// session_id (stopping all active playback instances belonging to that session).
func (h *Handler) handleStopActivePlayback(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (httpedge.NoBody, error) {
	targetID, ok := httpedge.ParsePositiveID(r.PathValue("sessionId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid sessionId")
	}
	audit.SetTarget(fmt.Sprintf("session:%d", targetID))
	if h.stopPlaybackSession == nil && h.playstate == nil {
		return httpedge.NoBody{}, httpedge.ServiceUnavailable("playback control unavailable")
	}

	now := h.now().UTC()
	var matched []playstate.ActiveStream
	if h.playstate != nil {
		if st, exists := h.playstate.GetPlaybackInstance(targetID, now); exists {
			matched = []playstate.ActiveStream{st}
		} else {
			for _, st := range h.playstate.ActiveStreams(now) {
				if st.SessionID == targetID && st.PlaybackID > 0 {
					matched = append(matched, st)
				}
			}
		}
	}

	if len(matched) == 0 {
		if h.stopPlaybackSession != nil {
			if err := h.stopPlaybackSession(r.Context(), targetID); err != nil {
				return httpedge.NoBody{}, httpedge.InternalError("failed to stop playback session")
			}
		} else {
			h.playstate.ClearActiveStream(r.Context(), targetID)
		}
		return httpedge.NoBody{}, nil
	}

	for _, st := range matched {
		presented := st.Presented
		_, err := h.playstate.StopPlayback(r.Context(), playstate.StopPlaybackRequest{
			PlaybackID: st.PlaybackID, UserID: st.UserID, AuthSessionID: st.SessionID, ItemID: st.ItemID, AssetID: st.AssetID,
			PositionMS: st.PositionMS, Presented: &presented, Reason: playstate.StopReasonAborted,
			TerminalOpID: fmt.Sprintf("admin:%d:%d", targetID, st.PlaybackID), Now: now,
		})
		if err != nil {
			return httpedge.NoBody{}, httpedge.Conflict("stop_failed", "playback has changed")
		}
		if h.stopPlaybackSession != nil {
			if err := h.stopPlaybackSession(r.Context(), st.PlaybackID); err != nil {
				return httpedge.NoBody{}, httpedge.InternalError("failed to stop playback session")
			}
		} else {
			h.playstate.ClearActiveStream(r.Context(), st.PlaybackID)
		}
	}
	return httpedge.NoBody{}, nil
}

const (
	defaultDiagnosticsLimit = 50
	maxDiagnosticsLimit     = 256
)

func (h *Handler) handlePlaybackDiagnostics(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody) (PlaybackDiagnosticsResponse, error) {
	limit, ok := httpedge.ParseIntQuery(r, "limit", defaultDiagnosticsLimit, 0, maxDiagnosticsLimit)
	if !ok || limit <= 0 {
		return PlaybackDiagnosticsResponse{}, httpedge.BadRequest("limit must be a positive integer")
	}
	return PlaybackDiagnosticsResponse{
		Summary: h.diagnostics.Summary(),
		Recent:  h.diagnostics.Recent(limit),
	}, nil
}

func (h *Handler) handleMetrics(w http.ResponseWriter, _ *http.Request, _ identity.Principal) {
	now := h.now().UTC()
	var (
		activeCount int
		tierCounts  map[string]int
	)
	if h.playstate != nil {
		activeCount, tierCounts = h.playstate.CountActiveStreamsByTier(now)
	} else {
		tierCounts = map[string]int{}
	}

	snap := obs.NodeMetricsSnapshot{
		ActiveStreams:        activeCount,
		ActiveStreamsByTier:  tierCounts,
		POSIXRootOpens:       storage.POSIXRootOpens(),
		ColdOriginViolations: storage.ColdOriginViolations(),
	}
	if h.segmentStats != nil {
		cs := h.segmentStats.Stats()
		snap.SegCache = obs.SegCacheMetricsSnapshot{
			Hits: cs.Hits, Misses: cs.Misses, Coalesced: cs.Coalesced,
			Entries: cs.Entries, UsedBytes: cs.UsedBytes, MaxBytes: cs.MaxBytes,
			SpillFiles: cs.SpillFiles, SpillBytes: cs.SpillBytes,
			L2Hits: cs.L2Hits, L2Writes: cs.L2Writes,
		}
	}
	if h.schedulerStats != nil {
		ss := h.schedulerStats.Stats()
		snap.Scheduler = &obs.SchedulerMetricsSnapshot{
			ActiveSessions: ss.ActiveSessions, ActiveStreams: ss.ActiveStreams,
			UsedSlots: ss.UsedSlots, MaxSlots: ss.MaxSlots,
			Preemptions: ss.Preemptions, PoolBusyRejects: ss.PoolBusyRejects,
		}
	}
	if h.catalogStats != nil {
		cat := h.catalogStats.Stats()
		snap.Catalog = &obs.CatalogMetricsSnapshot{
			CachedUsers: cat.CachedUsers, UserStateBytes: cat.UserStateBytes,
			DetailCacheBytes: cat.DetailCacheBytes,
		}
	}
	if h.diagnostics != nil {
		ds := h.diagnostics.Summary()
		snap.PlaybackDiag = &obs.PlaybackDiagMetricsSnapshot{
			ByTier: ds.ByTier, ByReason: ds.ByReason,
		}
	}
	if h.httpMetrics != nil {
		hs := h.httpMetrics.Snapshot()
		snap.HTTP = &hs
	}
	if h.pgPoolStats != nil {
		rawPools := h.pgPoolStats.PGPoolStats()
		snap.PGPools = make([]obs.PGPoolMetricsSnapshot, len(rawPools))
		for i, ps := range rawPools {
			snap.PGPools[i] = obs.PGPoolMetricsSnapshot{
				Pool: ps.Pool, AcquiredConns: ps.AcquiredConns,
				IdleConns: ps.IdleConns, TotalConns: ps.TotalConns, MaxConns: ps.MaxConns,
			}
		}
	}
	if extProvider := h.extendedOpsMetrics(); extProvider != nil {
		ext := extProvider.ExtendedOpsMetrics()
		snap.ExtendedOps = &ext
	}

	w.Header().Set("Content-Type", obs.OpenMetricsContentType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(obs.FormatNodeOpenMetrics(snap)))
}
