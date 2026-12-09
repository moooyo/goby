package adminapi

import (
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const openMetricsContentType = "application/openmetrics-text; version=1.0.0; charset=utf-8"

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

func (h *Handler) handleEnqueueLibraryScan(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.jobs == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "job runner unavailable")
		return
	}
	libraryID, ok := parsePositiveID(r.PathValue("libraryId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid libraryId")
		return
	}
	var req ScanLibraryRequest
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid scan request payload")
		return
	}

	var cleanPrefix string
	if rawPrefix := strings.TrimSpace(req.Prefix); rawPrefix != "" {
		var err error
		cleanPrefix, err = storage.CleanRelPath(rawPrefix)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid scan prefix")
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
		return
	}
	writeJSON(w, http.StatusAccepted, ScanLibraryResponse{
		JobID:     jobID,
		Kind:      jobs.KindLibraryScan,
		LibraryID: libraryID,
		Prefix:    cleanPrefix,
		Enqueued:  inserted,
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

func (h *Handler) handleDeleteWorker(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.workers == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "worker registry unavailable")
		return
	}
	workerID := strings.TrimSpace(r.PathValue("workerId"))
	if workerID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "workerId is required")
		return
	}
	drainOnly := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("drain")), "true") ||
		strings.TrimSpace(r.URL.Query().Get("drain")) == "1"
	if drainOnly {
		if err := h.workers.MarkDraining(r.Context(), workerID, true); err != nil {
			if errors.Is(err, compute.ErrWorkerNotFound) {
				writeError(w, http.StatusNotFound, "not_found", "worker not found")
				return
			}
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to drain worker")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if err := h.workers.Delete(r.Context(), workerID); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to evict worker")
		return
	}
	w.WriteHeader(http.StatusNoContent)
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

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	sb.WriteString("# HELP goby_go_goroutines Current number of active Go goroutines.\n")
	sb.WriteString("# TYPE goby_go_goroutines gauge\n")
	fmt.Fprintf(&sb, "goby_go_goroutines %d\n", runtime.NumGoroutine())

	sb.WriteString("# HELP goby_go_heap_alloc_bytes Current bytes of allocated heap objects.\n")
	sb.WriteString("# TYPE goby_go_heap_alloc_bytes gauge\n")
	fmt.Fprintf(&sb, "goby_go_heap_alloc_bytes %d\n", memStats.HeapAlloc)

	sb.WriteString("# HELP goby_go_gc_cycles_total Total completed Go garbage collection cycles.\n")
	sb.WriteString("# TYPE goby_go_gc_cycles_total counter\n")
	fmt.Fprintf(&sb, "goby_go_gc_cycles_total %d\n", memStats.NumGC)

	sb.WriteString("# EOF\n")

	w.Header().Set("Content-Type", openMetricsContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}
