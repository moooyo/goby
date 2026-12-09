package adminapi

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const openMetricsContentType = "application/openmetrics-text; version=1.0.0; charset=utf-8"

// ScanLibraryRequest carries optional flags for POST /admin/v1/libraries/{libraryId}/scan.
type ScanLibraryRequest struct {
	Force bool `json:"force,omitempty"`
}

// ScanLibraryResponse is returned by POST /admin/v1/libraries/{libraryId}/scan.
type ScanLibraryResponse struct {
	JobID     int64  `json:"job_id"`
	Kind      string `json:"kind"`
	LibraryID int64  `json:"library_id"`
	Enqueued  bool   `json:"enqueued"`
}

// ActivePlaybackResponse is returned by GET /admin/v1/playback/active.
type ActivePlaybackResponse struct {
	Streams []playstate.ActiveStream `json:"streams"`
	Total   int                      `json:"total"`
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

	jobID, inserted, err := h.jobs.Enqueue(r.Context(), jobs.EnqueueRequest{
		Kind:        jobs.KindLibraryScan,
		ResourceKey: fmt.Sprintf("library:%d", libraryID),
		Priority:    50,
		Payload: map[string]any{
			"library_id": libraryID,
			"force":      req.Force,
		},
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to enqueue library scan")
		return
	}
	writeJSON(w, http.StatusAccepted, ScanLibraryResponse{
		JobID:     jobID,
		Kind:      jobs.KindLibraryScan,
		LibraryID: libraryID,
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

	sb.WriteString("# EOF\n")

	w.Header().Set("Content-Type", openMetricsContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}
