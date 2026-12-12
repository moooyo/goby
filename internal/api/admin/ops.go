package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	runtimemetrics "runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const openMetricsContentType = "application/openmetrics-text; version=1.0.0; charset=utf-8"

// ExtendedOpsMetricsSnapshot captures point-in-time search sync, cluster peer,
// background job queue, revocation freshness, and event-bus epoch reset telemetry.
type ExtendedOpsMetricsSnapshot struct {
	SearchReady        bool
	SearchLastSeq      int64
	SearchRestarts     int64
	ClusterPeersActive int
	JobsQueued         int64
	JobsRunning        int64
	JobsFailed         int64
	RevocationStale    bool
	BusEpochResets     int64
}

// ExtendedOpsMetricsProvider exposes extended operational telemetry for
// OpenMetrics rendering on GET /admin/v1/metrics.
type ExtendedOpsMetricsProvider interface {
	ExtendedOpsMetrics() ExtendedOpsMetricsSnapshot
}

var extendedOpsMetricsRegistry sync.Map // weak.Pointer[Handler] -> ExtendedOpsMetricsProvider

// SetExtendedOpsMetrics attaches an optional ExtendedOpsMetricsProvider to h
// for OpenMetrics rendering on GET /admin/v1/metrics. Passing nil clears it.
func (h *Handler) SetExtendedOpsMetrics(provider ExtendedOpsMetricsProvider) {
	if h == nil {
		return
	}
	key := weak.Make(h)
	if provider == nil {
		extendedOpsMetricsRegistry.Delete(key)
		return
	}
	if _, existed := extendedOpsMetricsRegistry.Swap(key, provider); !existed {
		runtime.AddCleanup(h, func(k weak.Pointer[Handler]) {
			extendedOpsMetricsRegistry.Delete(k)
		}, key)
	}
}

func (h *Handler) extendedOpsMetrics() ExtendedOpsMetricsProvider {
	if h == nil {
		return nil
	}
	if v, ok := extendedOpsMetricsRegistry.Load(weak.Make(h)); ok {
		if p, ok := v.(ExtendedOpsMetricsProvider); ok {
			return p
		}
	}
	return nil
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

// WorkersResponse is returned by GET /admin/v1/workers.
type WorkersResponse struct {
	Workers []compute.WorkerRecord `json:"workers"`
	Total   int                    `json:"total"`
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

// RotateKeysRequest carries one or both multi-epoch key ring specifications
// for POST /admin/v1/security/rotate-keys.
type RotateKeysRequest struct {
	TicketKeys string `json:"ticket_keys,omitempty"`
	WorkerKeys string `json:"worker_keys,omitempty"`
}

// RotateKeysResponse reports active epoch metadata after live key rotation.
// Secret key material is never echoed.
type RotateKeysResponse struct {
	TicketActiveEpoch uint32 `json:"ticket_active_epoch"`
	TicketKeyCount    int    `json:"ticket_key_count"`
	WorkerActiveEpoch uint32 `json:"worker_active_epoch"`
	WorkerKeyCount    int    `json:"worker_key_count"`
}

func (h *Handler) handleEnqueueLibraryScan(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.jobs == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "job runner unavailable")
		h.audit(w, r, principal, "library.scan", "", http.StatusServiceUnavailable)
		return
	}
	libraryID, ok := parsePositiveID(r.PathValue("libraryId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid libraryId")
		h.audit(w, r, principal, "library.scan", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("library:%d", libraryID)
	var req ScanLibraryRequest
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid scan request payload")
		h.audit(w, r, principal, "library.scan", target, http.StatusBadRequest)
		return
	}

	var cleanPrefix string
	if rawPrefix := strings.TrimSpace(req.Prefix); rawPrefix != "" {
		var err error
		cleanPrefix, err = storage.CleanRelPath(rawPrefix)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid scan prefix")
			h.audit(w, r, principal, "library.scan", target, http.StatusBadRequest)
			return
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
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to enqueue library scan")
		h.audit(w, r, principal, "library.scan", target, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusAccepted, ScanLibraryResponse{
		JobID:     jobID,
		Kind:      jobs.KindLibraryScan,
		LibraryID: libraryID,
		Prefix:    cleanPrefix,
		Enqueued:  inserted,
	})
	h.audit(w, r, principal, "library.scan", target, http.StatusAccepted)
}

const (
	defaultJobsLimit = 50
	maxJobsLimit     = 200
)

func (h *Handler) handleListJobs(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.jobsQueue == nil && h.jobs == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "job queue unavailable")
		return
	}
	limit := defaultJobsLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be a positive integer")
			return
		}
		limit = parsed
	}
	if limit > maxJobsLimit {
		limit = maxJobsLimit
	}

	stateStr := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("state")))
	var state jobs.JobState
	switch stateStr {
	case "":
	case string(jobs.StateQueued), string(jobs.StateRunning), string(jobs.StateDone), string(jobs.StateFailed):
		state = jobs.JobState(stateStr)
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "state must be one of queued|running|done|failed")
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))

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
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list jobs")
		return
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
	writeJSON(w, http.StatusOK, JobsResponse{
		Jobs:  out,
		Total: len(out),
	})
}

func (h *Handler) handleActivePlayback(w http.ResponseWriter, _ *http.Request, _ identity.Principal) {
	var streams []playstate.ActiveStream
	if h.playstate != nil {
		streams = h.playstate.ActiveStreams(h.now().UTC())
	}
	if streams == nil {
		streams = []playstate.ActiveStream{}
	}
	sort.Slice(streams, func(i, j int) bool {
		return streams[i].SessionID < streams[j].SessionID
	})
	writeJSON(w, http.StatusOK, ActivePlaybackResponse{
		Streams: streams,
		Total:   len(streams),
	})
}

func (h *Handler) handleStopActivePlayback(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	sessionID, ok := parsePositiveID(r.PathValue("sessionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid sessionId")
		h.audit(w, r, principal, "playback.stop", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("session:%d", sessionID)
	if h.stopPlaybackSession == nil && h.playstate == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playback control unavailable")
		h.audit(w, r, principal, "playback.stop", target, http.StatusServiceUnavailable)
		return
	}
	if h.stopPlaybackSession != nil {
		if err := h.stopPlaybackSession(r.Context(), sessionID); err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to stop playback session")
			h.audit(w, r, principal, "playback.stop", target, http.StatusInternalServerError)
			return
		}
	} else {
		h.playstate.ClearActiveStream(r.Context(), sessionID)
	}
	w.WriteHeader(http.StatusNoContent)
	h.audit(w, r, principal, "playback.stop", target, http.StatusNoContent)
}

const (
	defaultDiagnosticsLimit = 50
	maxDiagnosticsLimit     = 256
)

func (h *Handler) handlePlaybackDiagnostics(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	limit := defaultDiagnosticsLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be a positive integer")
			return
		}
		limit = parsed
	}
	if limit > maxDiagnosticsLimit {
		limit = maxDiagnosticsLimit
	}

	writeJSON(w, http.StatusOK, PlaybackDiagnosticsResponse{
		Summary: h.diagnostics.Summary(),
		Recent:  h.diagnostics.Recent(limit),
	})
}

func (h *Handler) handleListWorkers(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	var workers []compute.WorkerRecord
	if h.workers != nil {
		var err error
		workers, err = h.workers.ListActive(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to list compute workers")
			return
		}
	}
	if workers == nil {
		workers = []compute.WorkerRecord{}
	}
	writeJSON(w, http.StatusOK, WorkersResponse{
		Workers: workers,
		Total:   len(workers),
	})
}

func (h *Handler) handleDeleteWorker(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.workers == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "worker registry unavailable")
		h.audit(w, r, principal, "worker.evict", "", http.StatusServiceUnavailable)
		return
	}
	workerID := strings.TrimSpace(r.PathValue("workerId"))
	if workerID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "workerId is required")
		h.audit(w, r, principal, "worker.evict", "", http.StatusBadRequest)
		return
	}
	target := "worker:" + workerID
	drainOnly := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("drain")), "true") ||
		strings.TrimSpace(r.URL.Query().Get("drain")) == "1"
	if drainOnly {
		if err := h.workers.MarkDraining(r.Context(), workerID, true); err != nil {
			if errors.Is(err, compute.ErrWorkerNotFound) {
				writeError(w, http.StatusNotFound, "not_found", "worker not found")
				h.audit(w, r, principal, "worker.drain", target, http.StatusNotFound)
				return
			}
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to drain worker")
			h.audit(w, r, principal, "worker.drain", target, http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		h.audit(w, r, principal, "worker.drain", target, http.StatusNoContent)
		return
	}

	if err := h.workers.Delete(r.Context(), workerID); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to evict worker")
		h.audit(w, r, principal, "worker.evict", target, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	h.audit(w, r, principal, "worker.evict", target, http.StatusNoContent)
}

func (h *Handler) handleRotateKeys(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	var req RotateKeysRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid key rotation payload")
		h.audit(w, r, principal, "security.rotate_keys", "", http.StatusBadRequest)
		return
	}

	rawTicket := strings.TrimSpace(req.TicketKeys)
	rawWorker := strings.TrimSpace(req.WorkerKeys)
	if rawTicket == "" && rawWorker == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "at least one of ticket_keys or worker_keys must be provided")
		h.audit(w, r, principal, "security.rotate_keys", "", http.StatusBadRequest)
		return
	}

	var (
		ticketRing ticket.KeyRing
		workerRing workerwire.KeyRing
		targets    []string
	)
	if rawTicket != "" {
		parsed, err := ticket.ParseKeyRing(rawTicket, "")
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid ticket_keys ring (expected <epoch>:<secret> with >=32-byte secrets)")
			h.audit(w, r, principal, "security.rotate_keys", "ticket", http.StatusBadRequest)
			return
		}
		ticketRing = parsed
		targets = append(targets, "ticket")
	}
	if rawWorker != "" {
		parsed, err := workerwire.ParseKeyRing(rawWorker, "")
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid worker_keys ring (expected <epoch>:<secret> with >=32-byte secrets)")
			h.audit(w, r, principal, "security.rotate_keys", "worker", http.StatusBadRequest)
			return
		}
		workerRing = parsed
		targets = append(targets, "worker")
	}

	target := strings.Join(targets, ",")
	if h.keyRotator == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "key rotation unavailable")
		h.audit(w, r, principal, "security.rotate_keys", target, http.StatusServiceUnavailable)
		return
	}

	// Rotate worker keys first when both rings are requested: worker auth may be
	// unconfigured on standalone nodes, so checking it first avoids partial rotation.
	type contextKeyRotator interface {
		RotateTicketKeysContext(ctx context.Context, ring ticket.KeyRing) error
		RotateWorkerKeysContext(ctx context.Context, ring workerwire.KeyRing) error
	}
	ctxRotator, hasCtxRotator := h.keyRotator.(contextKeyRotator)

	if rawWorker != "" {
		var err error
		if hasCtxRotator {
			err = ctxRotator.RotateWorkerKeysContext(r.Context(), workerRing)
		} else {
			err = h.keyRotator.RotateWorkerKeys(workerRing)
		}
		if err != nil {
			if errors.Is(err, ErrKeyRingNotConfigured) {
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "worker key ring is not configured on this node")
				h.audit(w, r, principal, "security.rotate_keys", target, http.StatusServiceUnavailable)
				return
			}
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to rotate worker key ring")
			h.audit(w, r, principal, "security.rotate_keys", target, http.StatusInternalServerError)
			return
		}
	}
	if rawTicket != "" {
		var err error
		if hasCtxRotator {
			err = ctxRotator.RotateTicketKeysContext(r.Context(), ticketRing)
		} else {
			err = h.keyRotator.RotateTicketKeys(ticketRing)
		}
		if err != nil {
			if errors.Is(err, ErrKeyRingNotConfigured) {
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "ticket key ring is not configured on this node")
				h.audit(w, r, principal, "security.rotate_keys", target, http.StatusServiceUnavailable)
				return
			}
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to rotate ticket key ring")
			h.audit(w, r, principal, "security.rotate_keys", target, http.StatusInternalServerError)
			return
		}
	}

	st := h.keyRotator.KeyRingStatus()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, RotateKeysResponse{
		TicketActiveEpoch: st.TicketActiveEpoch,
		TicketKeyCount:    st.TicketKeyCount,
		WorkerActiveEpoch: st.WorkerActiveEpoch,
		WorkerKeyCount:    st.WorkerKeyCount,
	})
	h.audit(w, r, principal, "security.rotate_keys", target, http.StatusOK)
}

func (h *Handler) handleMetrics(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	now := h.now().UTC()

	var activeStreams []playstate.ActiveStream
	if h.playstate != nil {
		activeStreams = h.playstate.ActiveStreams(now)
	}
	tierCounts := map[string]int{}
	for _, st := range activeStreams {
		tier := strings.TrimSpace(st.Tier)
		if tier == "" {
			tier = "unknown"
		}
		tierCounts[tier]++
	}

	var workers []compute.WorkerRecord
	if h.workers != nil {
		if list, err := h.workers.ListActive(r.Context()); err == nil {
			workers = list
		}
	}
	totalSlots := 0
	freeSlots := 0
	for _, wk := range workers {
		totalSlots += wk.EncodeSlots
		freeSlots += wk.FreeSlots
	}

	var cacheStats segcache.Stats
	if h.segmentStats != nil {
		cacheStats = h.segmentStats.Stats()
	}

	var sb strings.Builder
	sb.WriteString("# HELP goby_playback_active_streams Number of active playback streams observed across the cluster.\n")
	sb.WriteString("# TYPE goby_playback_active_streams gauge\n")
	fmt.Fprintf(&sb, "goby_playback_active_streams %d\n", len(activeStreams))

	if len(tierCounts) > 0 {
		tiers := make([]string, 0, len(tierCounts))
		for t := range tierCounts {
			tiers = append(tiers, t)
		}
		sort.Strings(tiers)
		sb.WriteString("# HELP goby_playback_active_streams_by_tier Active playback streams partitioned by delivery tier.\n")
		sb.WriteString("# TYPE goby_playback_active_streams_by_tier gauge\n")
		for _, t := range tiers {
			fmt.Fprintf(&sb, "goby_playback_active_streams_by_tier{tier=%q} %d\n", t, tierCounts[t])
		}
	}

	sb.WriteString("# HELP goby_compute_workers_active Number of healthy non-draining remote compute workers.\n")
	sb.WriteString("# TYPE goby_compute_workers_active gauge\n")
	fmt.Fprintf(&sb, "goby_compute_workers_active %d\n", len(workers))

	sb.WriteString("# HELP goby_compute_worker_encode_slots Total advertised encode slots across active workers.\n")
	sb.WriteString("# TYPE goby_compute_worker_encode_slots gauge\n")
	fmt.Fprintf(&sb, "goby_compute_worker_encode_slots %d\n", totalSlots)

	sb.WriteString("# HELP goby_compute_worker_free_slots Total currently free encode slots across active workers.\n")
	sb.WriteString("# TYPE goby_compute_worker_free_slots gauge\n")
	fmt.Fprintf(&sb, "goby_compute_worker_free_slots %d\n", freeSlots)

	sb.WriteString("# HELP goby_segcache_hits_total Total CMAF segment cache hits.\n")
	sb.WriteString("# TYPE goby_segcache_hits_total counter\n")
	fmt.Fprintf(&sb, "goby_segcache_hits_total %d\n", cacheStats.Hits)

	sb.WriteString("# HELP goby_segcache_misses_total Total CMAF segment cache misses.\n")
	sb.WriteString("# TYPE goby_segcache_misses_total counter\n")
	fmt.Fprintf(&sb, "goby_segcache_misses_total %d\n", cacheStats.Misses)

	sb.WriteString("# HELP goby_segcache_coalesced_total Total singleflight-coalesced segment computations.\n")
	sb.WriteString("# TYPE goby_segcache_coalesced_total counter\n")
	fmt.Fprintf(&sb, "goby_segcache_coalesced_total %d\n", cacheStats.Coalesced)

	sb.WriteString("# HELP goby_segcache_entries Current number of cached CMAF segments.\n")
	sb.WriteString("# TYPE goby_segcache_entries gauge\n")
	fmt.Fprintf(&sb, "goby_segcache_entries %d\n", cacheStats.Entries)

	sb.WriteString("# HELP goby_segcache_used_bytes Current RAM bytes occupied by the CMAF segment cache.\n")
	sb.WriteString("# TYPE goby_segcache_used_bytes gauge\n")
	fmt.Fprintf(&sb, "goby_segcache_used_bytes %d\n", cacheStats.UsedBytes)

	sb.WriteString("# HELP goby_segcache_max_bytes Configured RAM budget in bytes for the CMAF segment cache.\n")
	sb.WriteString("# TYPE goby_segcache_max_bytes gauge\n")
	fmt.Fprintf(&sb, "goby_segcache_max_bytes %d\n", cacheStats.MaxBytes)

	sb.WriteString("# HELP goby_segcache_spill_files Current number of NVMe spilled segment files.\n")
	sb.WriteString("# TYPE goby_segcache_spill_files gauge\n")
	fmt.Fprintf(&sb, "goby_segcache_spill_files %d\n", cacheStats.SpillFiles)

	sb.WriteString("# HELP goby_segcache_spill_bytes Current bytes occupied by NVMe spilled segment files.\n")
	sb.WriteString("# TYPE goby_segcache_spill_bytes gauge\n")
	fmt.Fprintf(&sb, "goby_segcache_spill_bytes %d\n", cacheStats.SpillBytes)

	sb.WriteString("# HELP goby_segcache_l2_hits_total Total L2 persistent segment cache hits.\n")
	sb.WriteString("# TYPE goby_segcache_l2_hits_total counter\n")
	fmt.Fprintf(&sb, "goby_segcache_l2_hits_total %d\n", cacheStats.L2Hits)

	sb.WriteString("# HELP goby_segcache_l2_writes_total Total L2 persistent segment cache writes.\n")
	sb.WriteString("# TYPE goby_segcache_l2_writes_total counter\n")
	fmt.Fprintf(&sb, "goby_segcache_l2_writes_total %d\n", cacheStats.L2Writes)

	sb.WriteString("# HELP goby_segcache_peer_hits_total Total cluster peer segment cache hits.\n")
	sb.WriteString("# TYPE goby_segcache_peer_hits_total counter\n")
	fmt.Fprintf(&sb, "goby_segcache_peer_hits_total %d\n", cacheStats.PeerHits)

	if h.schedulerStats != nil {
		sched := h.schedulerStats.Stats()
		sb.WriteString("# HELP goby_scheduler_active_sessions Current number of active transcode scheduler sessions.\n")
		sb.WriteString("# TYPE goby_scheduler_active_sessions gauge\n")
		fmt.Fprintf(&sb, "goby_scheduler_active_sessions %d\n", sched.ActiveSessions)

		sb.WriteString("# HELP goby_scheduler_active_streams Current number of running transcode scheduler streams.\n")
		sb.WriteString("# TYPE goby_scheduler_active_streams gauge\n")
		fmt.Fprintf(&sb, "goby_scheduler_active_streams %d\n", sched.ActiveStreams)

		sb.WriteString("# HELP goby_scheduler_used_slots Currently occupied hardware transcode pool slots.\n")
		sb.WriteString("# TYPE goby_scheduler_used_slots gauge\n")
		fmt.Fprintf(&sb, "goby_scheduler_used_slots %d\n", sched.UsedSlots)

		sb.WriteString("# HELP goby_scheduler_max_slots Configured maximum hardware transcode pool slots.\n")
		sb.WriteString("# TYPE goby_scheduler_max_slots gauge\n")
		fmt.Fprintf(&sb, "goby_scheduler_max_slots %d\n", sched.MaxSlots)

		sb.WriteString("# HELP goby_scheduler_preemptions_total Total seek-preempted transcode streams.\n")
		sb.WriteString("# TYPE goby_scheduler_preemptions_total counter\n")
		fmt.Fprintf(&sb, "goby_scheduler_preemptions_total %d\n", sched.Preemptions)

		sb.WriteString("# HELP goby_scheduler_pool_busy_rejects_total Total transcode requests rejected due to busy pool.\n")
		sb.WriteString("# TYPE goby_scheduler_pool_busy_rejects_total counter\n")
		fmt.Fprintf(&sb, "goby_scheduler_pool_busy_rejects_total %d\n", sched.PoolBusyRejects)
	}

	if h.catalogStats != nil {
		cat := h.catalogStats.CatalogMetrics()
		sb.WriteString("# HELP goby_cqrs_loaded_shards Number of CQRS catalog library shards loaded in memory.\n")
		sb.WriteString("# TYPE goby_cqrs_loaded_shards gauge\n")
		fmt.Fprintf(&sb, "goby_cqrs_loaded_shards %d\n", cat.LoadedShards)

		sb.WriteString("# HELP goby_cqrs_degraded_shards Number of CQRS catalog library shards in degraded fallback mode.\n")
		sb.WriteString("# TYPE goby_cqrs_degraded_shards gauge\n")
		fmt.Fprintf(&sb, "goby_cqrs_degraded_shards %d\n", cat.DegradedShards)

		sb.WriteString("# HELP goby_cqrs_items_total Current total items indexed across loaded CQRS shards.\n")
		sb.WriteString("# TYPE goby_cqrs_items_total gauge\n")
		fmt.Fprintf(&sb, "goby_cqrs_items_total %d\n", cat.TotalItems)

		sb.WriteString("# HELP goby_cqrs_memory_bytes Estimated memory bytes occupied by loaded CQRS catalog shards.\n")
		sb.WriteString("# TYPE goby_cqrs_memory_bytes gauge\n")
		fmt.Fprintf(&sb, "goby_cqrs_memory_bytes %d\n", cat.MemoryBytes)

		sb.WriteString("# HELP goby_cqrs_max_memory_bytes Configured memory budget in bytes for CQRS catalog shards.\n")
		sb.WriteString("# TYPE goby_cqrs_max_memory_bytes gauge\n")
		fmt.Fprintf(&sb, "goby_cqrs_max_memory_bytes %d\n", cat.MaxMemoryBytes)

		sb.WriteString("# HELP goby_cqrs_cached_users Number of user state overlays cached in memory.\n")
		sb.WriteString("# TYPE goby_cqrs_cached_users gauge\n")
		fmt.Fprintf(&sb, "goby_cqrs_cached_users %d\n", cat.CachedUsers)

		sb.WriteString("# HELP goby_cqrs_patches_total Total incremental CQRS shard patch operations applied.\n")
		sb.WriteString("# TYPE goby_cqrs_patches_total counter\n")
		fmt.Fprintf(&sb, "goby_cqrs_patches_total %d\n", cat.PatchCount)

		sb.WriteString("# HELP goby_cqrs_rebuilds_total Total full CQRS shard rebuild operations executed.\n")
		sb.WriteString("# TYPE goby_cqrs_rebuilds_total counter\n")
		fmt.Fprintf(&sb, "goby_cqrs_rebuilds_total %d\n", cat.RebuildCount)
	}

	if h.diagnostics != nil {
		diagSummary := h.diagnostics.Summary()
		if len(diagSummary.ByTier) > 0 {
			tiers := make([]string, 0, len(diagSummary.ByTier))
			for t := range diagSummary.ByTier {
				tiers = append(tiers, t)
			}
			sort.Strings(tiers)
			sb.WriteString("# HELP goby_playback_plans_total Total playback decisions partitioned by delivery tier.\n")
			sb.WriteString("# TYPE goby_playback_plans_total counter\n")
			for _, t := range tiers {
				fmt.Fprintf(&sb, "goby_playback_plans_total{tier=%q} %d\n", t, diagSummary.ByTier[t])
			}
		}
		if len(diagSummary.ByReason) > 0 {
			reasons := make([]string, 0, len(diagSummary.ByReason))
			for r := range diagSummary.ByReason {
				reasons = append(reasons, r)
			}
			sort.Strings(reasons)
			sb.WriteString("# HELP goby_playback_transcode_reasons_total Total transcode decisions partitioned by reason.\n")
			sb.WriteString("# TYPE goby_playback_transcode_reasons_total counter\n")
			for _, r := range reasons {
				fmt.Fprintf(&sb, "goby_playback_transcode_reasons_total{reason=%q} %d\n", r, diagSummary.ByReason[r])
			}
		}
	}

	if h.httpMetrics != nil {
		httpSnap := h.httpMetrics.HTTPMetrics()
		if len(httpSnap.Requests) > 0 {
			reqs := append([]HTTPMetricCount(nil), httpSnap.Requests...)
			sort.Slice(reqs, func(i, j int) bool {
				if reqs[i].Group != reqs[j].Group {
					return reqs[i].Group < reqs[j].Group
				}
				if reqs[i].Method != reqs[j].Method {
					return reqs[i].Method < reqs[j].Method
				}
				return reqs[i].Status < reqs[j].Status
			})
			sb.WriteString("# HELP goby_http_requests_total Total HTTP requests handled partitioned by route group, method, and status code.\n")
			sb.WriteString("# TYPE goby_http_requests_total counter\n")
			for _, c := range reqs {
				fmt.Fprintf(&sb, "goby_http_requests_total{group=%q,method=%q,status=%q} %d\n", c.Group, c.Method, c.Status, c.Count)
			}
		}
		if len(httpSnap.Histograms) > 0 {
			hists := append([]HTTPHistogramSnapshot(nil), httpSnap.Histograms...)
			sort.Slice(hists, func(i, j int) bool {
				return hists[i].Group < hists[j].Group
			})
			sb.WriteString("# HELP goby_http_request_duration_seconds HTTP request duration histogram in seconds partitioned by route group.\n")
			sb.WriteString("# TYPE goby_http_request_duration_seconds histogram\n")
			for _, hist := range hists {
				n := min(len(hist.Buckets), len(hist.BucketCounts))
				for i := 0; i < n; i++ {
					fmt.Fprintf(&sb, "goby_http_request_duration_seconds_bucket{group=%q,le=%q} %d\n",
						hist.Group, strconv.FormatFloat(hist.Buckets[i], 'f', -1, 64), hist.BucketCounts[i])
				}
				fmt.Fprintf(&sb, "goby_http_request_duration_seconds_bucket{group=%q,le=\"+Inf\"} %d\n", hist.Group, hist.Count)
				fmt.Fprintf(&sb, "goby_http_request_duration_seconds_sum{group=%q} %s\n", hist.Group, strconv.FormatFloat(hist.SumSeconds, 'f', 6, 64))
				fmt.Fprintf(&sb, "goby_http_request_duration_seconds_count{group=%q} %d\n", hist.Group, hist.Count)
			}
		}
	}

	if h.pgPoolStats != nil {
		poolStats := append([]PGPoolStatsSnapshot(nil), h.pgPoolStats.PGPoolStats()...)
		if len(poolStats) > 0 {
			sort.Slice(poolStats, func(i, j int) bool {
				return poolStats[i].Pool < poolStats[j].Pool
			})
			sb.WriteString("# HELP goby_pg_pool_acquired_conns Currently acquired PostgreSQL connection pool connections.\n")
			sb.WriteString("# TYPE goby_pg_pool_acquired_conns gauge\n")
			for _, ps := range poolStats {
				fmt.Fprintf(&sb, "goby_pg_pool_acquired_conns{pool=%q} %d\n", ps.Pool, ps.AcquiredConns)
			}

			sb.WriteString("# HELP goby_pg_pool_idle_conns Currently idle PostgreSQL connection pool connections.\n")
			sb.WriteString("# TYPE goby_pg_pool_idle_conns gauge\n")
			for _, ps := range poolStats {
				fmt.Fprintf(&sb, "goby_pg_pool_idle_conns{pool=%q} %d\n", ps.Pool, ps.IdleConns)
			}

			sb.WriteString("# HELP goby_pg_pool_total_conns Total open PostgreSQL connection pool connections.\n")
			sb.WriteString("# TYPE goby_pg_pool_total_conns gauge\n")
			for _, ps := range poolStats {
				fmt.Fprintf(&sb, "goby_pg_pool_total_conns{pool=%q} %d\n", ps.Pool, ps.TotalConns)
			}

			sb.WriteString("# HELP goby_pg_pool_max_conns Configured maximum PostgreSQL connection pool connections.\n")
			sb.WriteString("# TYPE goby_pg_pool_max_conns gauge\n")
			for _, ps := range poolStats {
				fmt.Fprintf(&sb, "goby_pg_pool_max_conns{pool=%q} %d\n", ps.Pool, ps.MaxConns)
			}
		}
	}

	if h.indexBlobStats != nil {
		idxStats := h.indexBlobStats.IndexBlobStats()
		sb.WriteString("# HELP goby_index_blob_hits_total Total precomputed goby.idx.v1 L2 index blob hits.\n")
		sb.WriteString("# TYPE goby_index_blob_hits_total counter\n")
		fmt.Fprintf(&sb, "goby_index_blob_hits_total %d\n", idxStats.Hits)

		sb.WriteString("# HELP goby_index_blob_misses_total Total precomputed goby.idx.v1 L2 index blob misses.\n")
		sb.WriteString("# TYPE goby_index_blob_misses_total counter\n")
		fmt.Fprintf(&sb, "goby_index_blob_misses_total %d\n", idxStats.Misses)

		sb.WriteString("# HELP goby_index_blob_corrupt_total Total corrupt or mismatched precomputed goby.idx.v1 index blobs rejected.\n")
		sb.WriteString("# TYPE goby_index_blob_corrupt_total counter\n")
		fmt.Fprintf(&sb, "goby_index_blob_corrupt_total %d\n", idxStats.Corrupt)
	}

	if h.computeRouterStats != nil {
		crStats := h.computeRouterStats.ComputeRouterStats()
		sb.WriteString("# HELP goby_compute_owner_forwarded_total Total segment compute requests forwarded to a remote consistent-hash owner.\n")
		sb.WriteString("# TYPE goby_compute_owner_forwarded_total counter\n")
		fmt.Fprintf(&sb, "goby_compute_owner_forwarded_total %d\n", crStats.Forwarded)

		sb.WriteString("# HELP goby_compute_owner_failovers_total Total segment compute requests failed over after primary owner error or open circuit.\n")
		sb.WriteString("# TYPE goby_compute_owner_failovers_total counter\n")
		fmt.Fprintf(&sb, "goby_compute_owner_failovers_total %d\n", crStats.Failovers)

		sb.WriteString("# HELP goby_compute_owner_local_total Total segment compute requests executed locally on this node.\n")
		sb.WriteString("# TYPE goby_compute_owner_local_total counter\n")
		fmt.Fprintf(&sb, "goby_compute_owner_local_total %d\n", crStats.Local)
	}

	if extProvider := h.extendedOpsMetrics(); extProvider != nil {
		ext := extProvider.ExtendedOpsMetrics()
		searchReady := 0
		if ext.SearchReady {
			searchReady = 1
		}
		revocationStale := 0
		if ext.RevocationStale {
			revocationStale = 1
		}

		sb.WriteString("# HELP goby_search_ready Whether the local Tantivy search index is running and caught up (1=ready, 0=not ready).\n")
		sb.WriteString("# TYPE goby_search_ready gauge\n")
		fmt.Fprintf(&sb, "goby_search_ready %d\n", searchReady)

		sb.WriteString("# HELP goby_search_last_seq Highest search_outbox sequence number committed to the local Tantivy search index.\n")
		sb.WriteString("# TYPE goby_search_last_seq gauge\n")
		fmt.Fprintf(&sb, "goby_search_last_seq %d\n", ext.SearchLastSeq)

		sb.WriteString("# HELP goby_search_restarts_total Total automatic goby-search subprocess restarts.\n")
		sb.WriteString("# TYPE goby_search_restarts_total counter\n")
		fmt.Fprintf(&sb, "goby_search_restarts_total %d\n", ext.SearchRestarts)

		sb.WriteString("# HELP goby_cluster_peers_active Number of active cluster peers currently in the consistent-hash ring.\n")
		sb.WriteString("# TYPE goby_cluster_peers_active gauge\n")
		fmt.Fprintf(&sb, "goby_cluster_peers_active %d\n", ext.ClusterPeersActive)

		sb.WriteString("# HELP goby_jobs_queued Number of queued background jobs.\n")
		sb.WriteString("# TYPE goby_jobs_queued gauge\n")
		fmt.Fprintf(&sb, "goby_jobs_queued %d\n", ext.JobsQueued)

		sb.WriteString("# HELP goby_jobs_running Number of currently running background jobs.\n")
		sb.WriteString("# TYPE goby_jobs_running gauge\n")
		fmt.Fprintf(&sb, "goby_jobs_running %d\n", ext.JobsRunning)

		sb.WriteString("# HELP goby_jobs_failed Number of failed background jobs.\n")
		sb.WriteString("# TYPE goby_jobs_failed gauge\n")
		fmt.Fprintf(&sb, "goby_jobs_failed %d\n", ext.JobsFailed)

		sb.WriteString("# HELP goby_identity_revocation_stale Whether the identity revocation cache freshness fuse has tripped (1=stale, 0=fresh).\n")
		sb.WriteString("# TYPE goby_identity_revocation_stale gauge\n")
		fmt.Fprintf(&sb, "goby_identity_revocation_stale %d\n", revocationStale)

		sb.WriteString("# HELP goby_bus_epoch_resets_total Total event-bus epoch reset notifications observed by this node.\n")
		sb.WriteString("# TYPE goby_bus_epoch_resets_total counter\n")
		fmt.Fprintf(&sb, "goby_bus_epoch_resets_total %d\n", ext.BusEpochResets)
	}

	samples := []runtimemetrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	runtimemetrics.Read(samples)
	var heapAllocBytes, memoryTotalBytes, gcCycles uint64
	if samples[0].Value.Kind() == runtimemetrics.KindUint64 {
		heapAllocBytes = samples[0].Value.Uint64()
	}
	if samples[1].Value.Kind() == runtimemetrics.KindUint64 {
		memoryTotalBytes = samples[1].Value.Uint64()
	}
	if samples[2].Value.Kind() == runtimemetrics.KindUint64 {
		gcCycles = samples[2].Value.Uint64()
	}

	sb.WriteString("# HELP goby_go_goroutines Current number of active Go goroutines.\n")
	sb.WriteString("# TYPE goby_go_goroutines gauge\n")
	fmt.Fprintf(&sb, "goby_go_goroutines %d\n", runtime.NumGoroutine())

	sb.WriteString("# HELP goby_go_heap_alloc_bytes Current bytes of allocated heap objects.\n")
	sb.WriteString("# TYPE goby_go_heap_alloc_bytes gauge\n")
	fmt.Fprintf(&sb, "goby_go_heap_alloc_bytes %d\n", heapAllocBytes)

	sb.WriteString("# HELP goby_go_memory_total_bytes Total bytes of memory mapped by the Go runtime.\n")
	sb.WriteString("# TYPE goby_go_memory_total_bytes gauge\n")
	fmt.Fprintf(&sb, "goby_go_memory_total_bytes %d\n", memoryTotalBytes)

	sb.WriteString("# HELP goby_go_gc_cycles_total Total completed Go garbage collection cycles.\n")
	sb.WriteString("# TYPE goby_go_gc_cycles_total counter\n")
	fmt.Fprintf(&sb, "goby_go_gc_cycles_total %d\n", gcCycles)

	sb.WriteString("# EOF\n")

	w.Header().Set("Content-Type", openMetricsContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}
