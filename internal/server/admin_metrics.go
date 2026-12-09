package server

import (
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
)

const prometheusContentType = "text/plain; version=0.0.4; charset=utf-8"

func (s *Server) adminObservabilityMetrics(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "Metrics endpoint does not accept query parameters.")
		return
	}
	principal := observabilityPrincipal(r)
	if err := s.checkObservabilityAdministrator(r.Context(), principal, identity.AdministratorNative); err != nil {
		s.observabilityError(w, r, err, true)
		return
	}

	body := s.renderOpenMetrics()
	w.Header().Set("Content-Type", prometheusContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func escapeMetricLabelValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	return v
}

func (s *Server) renderOpenMetrics() string {
	var b strings.Builder
	b.Grow(16 * 1024)

	// Build & process runtime
	fmt.Fprintf(&b, "# HELP goby_build_info Goby server build metadata.\n# TYPE goby_build_info gauge\n")
	fmt.Fprintf(&b, "goby_build_info{version=%q} 1\n", escapeMetricLabelValue(s.version))

	if s.observability != nil && !s.observability.startedAt.IsZero() {
		fmt.Fprintf(&b, "# HELP goby_uptime_seconds Seconds elapsed since server initialization.\n# TYPE goby_uptime_seconds gauge\n")
		fmt.Fprintf(&b, "goby_uptime_seconds %.6f\n", time.Since(s.observability.startedAt).Seconds())
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	fmt.Fprintf(&b, "# HELP go_goroutines Number of goroutines that currently exist.\n# TYPE go_goroutines gauge\n")
	fmt.Fprintf(&b, "go_goroutines %d\n", runtime.NumGoroutine())
	fmt.Fprintf(&b, "# HELP go_gomaxprocs Current GOMAXPROCS setting.\n# TYPE go_gomaxprocs gauge\n")
	fmt.Fprintf(&b, "go_gomaxprocs %d\n", runtime.GOMAXPROCS(0))
	fmt.Fprintf(&b, "# HELP go_memstats_alloc_bytes Number of bytes allocated and still in use.\n# TYPE go_memstats_alloc_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_alloc_bytes %d\n", mem.Alloc)
	fmt.Fprintf(&b, "# HELP go_memstats_heap_inuse_bytes Number of heap bytes that are in use.\n# TYPE go_memstats_heap_inuse_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_heap_inuse_bytes %d\n", mem.HeapInuse)
	fmt.Fprintf(&b, "# HELP go_memstats_sys_bytes Number of bytes obtained from system.\n# TYPE go_memstats_sys_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_sys_bytes %d\n", mem.Sys)
	fmt.Fprintf(&b, "# HELP go_gc_cycles_total Total number of completed GC cycles.\n# TYPE go_gc_cycles_total counter\n")
	fmt.Fprintf(&b, "go_gc_cycles_total %d\n", mem.NumGC)
	fmt.Fprintf(&b, "# HELP go_gc_pause_seconds_total Cumulative GC stop-the-world pause seconds.\n# TYPE go_gc_pause_seconds_total counter\n")
	fmt.Fprintf(&b, "go_gc_pause_seconds_total %.9f\n", float64(mem.PauseTotalNs)/1e9)

	// HTTP request metrics
	if o := s.observability; o != nil {
		fmt.Fprintf(&b, "# HELP goby_http_requests_in_flight Currently active HTTP requests per surface.\n# TYPE goby_http_requests_in_flight gauge\n")
		for surface := httpSurface(0); surface < httpSurfaceCount; surface++ {
			fmt.Fprintf(&b, "goby_http_requests_in_flight{surface=%q} %d\n", httpSurfaceNames[surface], o.inFlight[surface].Load())
		}
		fmt.Fprintf(&b, "# HELP goby_http_requests_total Completed HTTP requests by surface and status class.\n# TYPE goby_http_requests_total counter\n")
		for surface := httpSurface(0); surface < httpSurfaceCount; surface++ {
			for sc := httpStatusClass(0); sc < httpStatusClassCount; sc++ {
				if n := o.requests[surface][sc].Load(); n > 0 {
					fmt.Fprintf(&b, "goby_http_requests_total{surface=%q,status_class=%q} %d\n",
						httpSurfaceNames[surface], httpStatusClassNames[sc], n)
				}
			}
		}
		fmt.Fprintf(&b, "# HELP goby_http_response_bytes_total Total HTTP response bytes accepted by ResponseWriter.\n# TYPE goby_http_response_bytes_total counter\n")
		for surface := httpSurface(0); surface < httpSurfaceCount; surface++ {
			if n := o.responseBytes[surface].Load(); n > 0 {
				fmt.Fprintf(&b, "goby_http_response_bytes_total{surface=%q} %d\n", httpSurfaceNames[surface], n)
			}
		}
		fmt.Fprintf(&b, "# HELP goby_http_request_duration_seconds HTTP request latency histogram per surface.\n# TYPE goby_http_request_duration_seconds histogram\n")
		for surface := httpSurface(0); surface < httpSurfaceCount; surface++ {
			totalCount := o.durationCount[surface].Load()
			if totalCount == 0 {
				continue
			}
			name := httpSurfaceNames[surface]
			var cumulative uint64
			for i, label := range httpLatencyBucketLabels {
				cumulative += o.buckets[surface][i].Load()
				fmt.Fprintf(&b, "goby_http_request_duration_seconds_bucket{surface=%q,le=%q} %d\n", name, label, cumulative)
			}
			cumulative += o.buckets[surface][len(httpLatencyBucketsSec)].Load()
			fmt.Fprintf(&b, "goby_http_request_duration_seconds_bucket{surface=%q,le=\"+Inf\"} %d\n", name, cumulative)
			fmt.Fprintf(&b, "goby_http_request_duration_seconds_sum{surface=%q} %.9f\n", name, float64(o.durationNanos[surface].Load())/1e9)
			fmt.Fprintf(&b, "goby_http_request_duration_seconds_count{surface=%q} %d\n", name, totalCount)
		}
	}

	// PostgreSQL connection pools
	type namedPool struct {
		name string
		pool *pgxpool.Pool
	}
	var pools []namedPool
	if s.db != nil {
		pools = append(pools, namedPool{name: "data", pool: s.db})
	}
	if s.playbackControlDB != nil {
		pools = append(pools, namedPool{name: "playback_control", pool: s.playbackControlDB})
	}
	if len(pools) > 0 {
		fmt.Fprintf(&b, "# HELP goby_db_pool_max_conns Configured maximum connections per pool.\n# TYPE goby_db_pool_max_conns gauge\n")
		fmt.Fprintf(&b, "# HELP goby_db_pool_total_conns Current total connections per pool.\n# TYPE goby_db_pool_total_conns gauge\n")
		fmt.Fprintf(&b, "# HELP goby_db_pool_idle_conns Current idle connections per pool.\n# TYPE goby_db_pool_idle_conns gauge\n")
		fmt.Fprintf(&b, "# HELP goby_db_pool_acquired_conns Current acquired connections per pool.\n# TYPE goby_db_pool_acquired_conns gauge\n")
		fmt.Fprintf(&b, "# HELP goby_db_pool_constructing_conns Current constructing connections per pool.\n# TYPE goby_db_pool_constructing_conns gauge\n")
		fmt.Fprintf(&b, "# HELP goby_db_pool_acquire_total Total successful connection acquisitions.\n# TYPE goby_db_pool_acquire_total counter\n")
		fmt.Fprintf(&b, "# HELP goby_db_pool_acquire_duration_seconds_total Cumulative wait duration for connection acquisitions.\n# TYPE goby_db_pool_acquire_duration_seconds_total counter\n")
		fmt.Fprintf(&b, "# HELP goby_db_pool_empty_acquire_total Total acquisitions that waited because the pool was empty.\n# TYPE goby_db_pool_empty_acquire_total counter\n")
		fmt.Fprintf(&b, "# HELP goby_db_pool_empty_acquire_wait_seconds_total Cumulative wait duration for empty-pool acquisitions.\n# TYPE goby_db_pool_empty_acquire_wait_seconds_total counter\n")
		fmt.Fprintf(&b, "# HELP goby_db_pool_canceled_acquire_total Total canceled connection acquisitions.\n# TYPE goby_db_pool_canceled_acquire_total counter\n")
		for _, p := range pools {
			st := p.pool.Stat()
			fmt.Fprintf(&b, "goby_db_pool_max_conns{pool=%q} %d\n", p.name, st.MaxConns())
			fmt.Fprintf(&b, "goby_db_pool_total_conns{pool=%q} %d\n", p.name, st.TotalConns())
			fmt.Fprintf(&b, "goby_db_pool_idle_conns{pool=%q} %d\n", p.name, st.IdleConns())
			fmt.Fprintf(&b, "goby_db_pool_acquired_conns{pool=%q} %d\n", p.name, st.AcquiredConns())
			fmt.Fprintf(&b, "goby_db_pool_constructing_conns{pool=%q} %d\n", p.name, st.ConstructingConns())
			fmt.Fprintf(&b, "goby_db_pool_acquire_total{pool=%q} %d\n", p.name, st.AcquireCount())
			fmt.Fprintf(&b, "goby_db_pool_acquire_duration_seconds_total{pool=%q} %.9f\n", p.name, st.AcquireDuration().Seconds())
			fmt.Fprintf(&b, "goby_db_pool_empty_acquire_total{pool=%q} %d\n", p.name, st.EmptyAcquireCount())
			fmt.Fprintf(&b, "goby_db_pool_empty_acquire_wait_seconds_total{pool=%q} %.9f\n", p.name, st.EmptyAcquireWaitTime().Seconds())
			fmt.Fprintf(&b, "goby_db_pool_canceled_acquire_total{pool=%q} %d\n", p.name, st.CanceledAcquireCount())
		}
	}

	// Epoch verification, single-writer ownership lock, identity management lock,
	// VersionBus commits, and hot caches
	var idMetrics identity.ResolveCacheMetrics
	var idLockMetrics identity.ManagementLockMetrics
	if s.identity != nil {
		idMetrics = s.identity.ResolveCacheMetrics()
		idLockMetrics = s.identity.ManagementLockMetrics()
	}
	var libMetrics library.MetricsSnapshot
	if s.library != nil {
		libMetrics = s.library.Metrics()
	}

	fmt.Fprintf(&b, "# HELP goby_library_ownership_acquisitions_total Total single-writer catalog ownership lock acquisitions.\n# TYPE goby_library_ownership_acquisitions_total counter\n")
	fmt.Fprintf(&b, "goby_library_ownership_acquisitions_total %d\n", libMetrics.Ownership.Acquisitions)
	fmt.Fprintf(&b, "# HELP goby_library_ownership_wait_seconds_total Cumulative seconds spent waiting for the single-writer ownership lock.\n# TYPE goby_library_ownership_wait_seconds_total counter\n")
	fmt.Fprintf(&b, "goby_library_ownership_wait_seconds_total %.9f\n", float64(libMetrics.Ownership.WaitNanoseconds)/1e9)
	fmt.Fprintf(&b, "# HELP goby_library_ownership_waiting Goroutines currently waiting on the single-writer ownership lock.\n# TYPE goby_library_ownership_waiting gauge\n")
	fmt.Fprintf(&b, "goby_library_ownership_waiting %d\n", libMetrics.Ownership.Waiting)

	fmt.Fprintf(&b, "# HELP goby_identity_management_lock_acquisitions_total Total identity management advisory lock acquisitions.\n# TYPE goby_identity_management_lock_acquisitions_total counter\n")
	fmt.Fprintf(&b, "goby_identity_management_lock_acquisitions_total %d\n", idLockMetrics.Acquisitions)
	fmt.Fprintf(&b, "# HELP goby_identity_management_lock_wait_seconds_total Cumulative seconds spent waiting for the identity management advisory lock.\n# TYPE goby_identity_management_lock_wait_seconds_total counter\n")
	fmt.Fprintf(&b, "goby_identity_management_lock_wait_seconds_total %.9f\n", float64(idLockMetrics.WaitNanoseconds)/1e9)
	fmt.Fprintf(&b, "# HELP goby_identity_management_lock_waiting Goroutines currently waiting on the identity management advisory lock.\n# TYPE goby_identity_management_lock_waiting gauge\n")
	fmt.Fprintf(&b, "goby_identity_management_lock_waiting %d\n", idLockMetrics.Waiting)

	fmt.Fprintf(&b, "# HELP goby_version_bus_commits_total Cumulative committed writes recorded on the in-process VersionBus per scope.\n# TYPE goby_version_bus_commits_total counter\n")
	fmt.Fprintf(&b, "goby_version_bus_commits_total{scope=\"library\"} %d\n", libMetrics.VersionBus.LibraryCommits)
	fmt.Fprintf(&b, "goby_version_bus_commits_total{scope=\"item\"} %d\n", libMetrics.VersionBus.ItemCommits)
	fmt.Fprintf(&b, "goby_version_bus_commits_total{scope=\"user\"} %d\n", libMetrics.VersionBus.UserCommits)
	fmt.Fprintf(&b, "goby_version_bus_commits_total{scope=\"session\"} %d\n", libMetrics.VersionBus.SessionCommits)
	fmt.Fprintf(&b, "goby_version_bus_commits_total{scope=\"global_catalog\"} %d\n", libMetrics.VersionBus.GlobalCatalogCommits)
	fmt.Fprintf(&b, "goby_version_bus_commits_total{scope=\"global_auth\"} %d\n", libMetrics.VersionBus.GlobalAuthCommits)

	fmt.Fprintf(&b, "# HELP goby_epoch_checks_total Total PostgreSQL sequence epoch checks executed.\n# TYPE goby_epoch_checks_total counter\n")
	fmt.Fprintf(&b, "goby_epoch_checks_total{scope=\"auth\"} %d\n", idMetrics.EpochChecks)
	fmt.Fprintf(&b, "goby_epoch_checks_total{scope=\"runtime\"} %d\n", libMetrics.RuntimeEpochs.Checks)
	fmt.Fprintf(&b, "# HELP goby_epoch_coalesced_total Total epoch check callers coalesced behind an in-flight batch.\n# TYPE goby_epoch_coalesced_total counter\n")
	fmt.Fprintf(&b, "goby_epoch_coalesced_total{scope=\"auth\"} %d\n", idMetrics.EpochCoalesced)
	fmt.Fprintf(&b, "goby_epoch_coalesced_total{scope=\"runtime\"} %d\n", libMetrics.RuntimeEpochs.Coalesced)

	type cacheRow struct {
		name  string
		stats library.CacheStats
	}
	caches := []cacheRow{
		{"identity_emby_resolve", library.CacheStats{
			Entries:       idMetrics.Entries,
			Hits:          idMetrics.Hits,
			Misses:        idMetrics.Misses,
			Invalidations: idMetrics.Invalidations,
		}},
		{"library_now_playing_subjects", libMetrics.NowPlayingSubjects},
		{"library_now_playing_items", libMetrics.NowPlayingItems},
		{"library_now_playing_images", libMetrics.NowPlayingImages},
		{"library_latest_shape", libMetrics.LatestShape},
		{"library_item_cap_actors", libMetrics.ItemCapActors},
		{"library_item_cap_items", libMetrics.ItemCapItems},
		{"library_hls_verify", libMetrics.HLSVerify},
		{"library_direct_play", libMetrics.DirectPlay},
	}
	fmt.Fprintf(&b, "# HELP goby_cache_entries Current number of entries in each hot cache.\n# TYPE goby_cache_entries gauge\n")
	for _, c := range caches {
		fmt.Fprintf(&b, "goby_cache_entries{cache=%q} %d\n", c.name, c.stats.Entries)
	}
	fmt.Fprintf(&b, "goby_cache_entries{cache=\"library_media_info\"} %d\n", libMetrics.MediaInfoEntries)
	fmt.Fprintf(&b, "goby_cache_entries{cache=\"library_image_sessions\"} %d\n", libMetrics.ImageSessions)
	fmt.Fprintf(&b, "goby_cache_entries{cache=\"library_image_descriptors\"} %d\n", libMetrics.ImageDescriptors)

	fmt.Fprintf(&b, "# HELP goby_cache_hits_total Cumulative hot cache hits.\n# TYPE goby_cache_hits_total counter\n")
	for _, c := range caches {
		fmt.Fprintf(&b, "goby_cache_hits_total{cache=%q} %d\n", c.name, c.stats.Hits)
	}
	fmt.Fprintf(&b, "# HELP goby_cache_misses_total Cumulative hot cache misses.\n# TYPE goby_cache_misses_total counter\n")
	for _, c := range caches {
		fmt.Fprintf(&b, "goby_cache_misses_total{cache=%q} %d\n", c.name, c.stats.Misses)
	}
	fmt.Fprintf(&b, "# HELP goby_cache_invalidations_total Cumulative hot cache clears or epoch invalidations.\n# TYPE goby_cache_invalidations_total counter\n")
	for _, c := range caches {
		fmt.Fprintf(&b, "goby_cache_invalidations_total{cache=%q} %d\n", c.name, c.stats.Invalidations)
	}

	// Transcoding & HLS runtime
	tc := s.adminTranscodingMetrics()
	if tc.Available {
		fmt.Fprintf(&b, "# HELP goby_transcode_jobs Currently active transcode or remux jobs.\n# TYPE goby_transcode_jobs gauge\n")
		if tc.HardwareActive != nil {
			fmt.Fprintf(&b, "goby_transcode_jobs{pool=\"hardware\"} %d\n", *tc.HardwareActive)
		}
		if tc.SoftwareActive != nil {
			fmt.Fprintf(&b, "goby_transcode_jobs{pool=\"software\"} %d\n", *tc.SoftwareActive)
		}
		if tc.RemuxActive != nil {
			fmt.Fprintf(&b, "goby_transcode_jobs{pool=\"remux\"} %d\n", *tc.RemuxActive)
		}
		fmt.Fprintf(&b, "# HELP goby_transcode_jobs_limit Configured transcode or remux concurrency limit.\n# TYPE goby_transcode_jobs_limit gauge\n")
		if tc.Limit != nil {
			fmt.Fprintf(&b, "goby_transcode_jobs_limit{pool=\"encode\"} %d\n", *tc.Limit)
		}
		if tc.RemuxLimit != nil {
			fmt.Fprintf(&b, "goby_transcode_jobs_limit{pool=\"remux\"} %d\n", *tc.RemuxLimit)
		}
	}

	if s.hls != nil {
		s.hls.mu.RLock()
		activeSessions := len(s.hls.sessions)
		activeProducers := 0
		for _, sess := range s.hls.sessions {
			sess.mu.Lock()
			activeProducers += len(sess.producers)
			sess.mu.Unlock()
		}
		s.hls.mu.RUnlock()
		fmt.Fprintf(&b, "# HELP goby_hls_sessions_active Active HLS playback sessions.\n# TYPE goby_hls_sessions_active gauge\n")
		fmt.Fprintf(&b, "goby_hls_sessions_active %d\n", activeSessions)
		fmt.Fprintf(&b, "# HELP goby_hls_sessions_limit Maximum concurrent HLS playback sessions.\n# TYPE goby_hls_sessions_limit gauge\n")
		fmt.Fprintf(&b, "goby_hls_sessions_limit %d\n", maxHLSSessions)
		fmt.Fprintf(&b, "# HELP goby_hls_producers_active Active HLS FFmpeg producers across all sessions.\n# TYPE goby_hls_producers_active gauge\n")
		fmt.Fprintf(&b, "goby_hls_producers_active %d\n", activeProducers)

		nativeIdx, nativeSeg := s.hls.nativeRemuxMetrics()
		fmt.Fprintf(&b, "# HELP goby_hls_native_remux_index_entries Cached native fMP4 remux container indices.\n# TYPE goby_hls_native_remux_index_entries gauge\n")
		fmt.Fprintf(&b, "goby_hls_native_remux_index_entries %d\n", nativeIdx.Entries)
		fmt.Fprintf(&b, "# HELP goby_hls_native_remux_index_bytes Retained RAM bytes in the native fMP4 remux index cache.\n# TYPE goby_hls_native_remux_index_bytes gauge\n")
		fmt.Fprintf(&b, "goby_hls_native_remux_index_bytes %d\n", nativeIdx.Bytes)
		fmt.Fprintf(&b, "# HELP goby_hls_native_remux_index_hits_total Cumulative native fMP4 remux index cache hits.\n# TYPE goby_hls_native_remux_index_hits_total counter\n")
		fmt.Fprintf(&b, "goby_hls_native_remux_index_hits_total %d\n", nativeIdx.Hits)
		fmt.Fprintf(&b, "# HELP goby_hls_native_remux_index_misses_total Cumulative native fMP4 remux index cache misses.\n# TYPE goby_hls_native_remux_index_misses_total counter\n")
		fmt.Fprintf(&b, "goby_hls_native_remux_index_misses_total %d\n", nativeIdx.Misses)
		fmt.Fprintf(&b, "# HELP goby_hls_native_remux_segments_entries Cached native fMP4 remux segments in the in-memory ring.\n# TYPE goby_hls_native_remux_segments_entries gauge\n")
		fmt.Fprintf(&b, "goby_hls_native_remux_segments_entries %d\n", nativeSeg.Entries)
		fmt.Fprintf(&b, "# HELP goby_hls_native_remux_segments_bytes Retained RAM bytes in the native fMP4 remux segment ring.\n# TYPE goby_hls_native_remux_segments_bytes gauge\n")
		fmt.Fprintf(&b, "goby_hls_native_remux_segments_bytes %d\n", nativeSeg.Bytes)
		fmt.Fprintf(&b, "# HELP goby_hls_native_remux_segments_hits_total Cumulative native fMP4 remux segment ring hits.\n# TYPE goby_hls_native_remux_segments_hits_total counter\n")
		fmt.Fprintf(&b, "goby_hls_native_remux_segments_hits_total %d\n", nativeSeg.Hits)
		fmt.Fprintf(&b, "# HELP goby_hls_native_remux_segments_misses_total Cumulative native fMP4 remux segment ring misses.\n# TYPE goby_hls_native_remux_segments_misses_total counter\n")
		fmt.Fprintf(&b, "goby_hls_native_remux_segments_misses_total %d\n", nativeSeg.Misses)
		fmt.Fprintf(&b, "# HELP goby_hls_native_remux_segments_evictions_total Cumulative native fMP4 remux segment ring LRU evictions.\n# TYPE goby_hls_native_remux_segments_evictions_total counter\n")
		fmt.Fprintf(&b, "goby_hls_native_remux_segments_evictions_total %d\n", nativeSeg.Evictions)

		pipeMetrics := s.hls.pipeFMP4Metrics()
		fmt.Fprintf(&b, "# HELP goby_hls_pipe_fmp4_sessions_started_total Cumulative zero-disk pipe fMP4 HLS sessions started.\n# TYPE goby_hls_pipe_fmp4_sessions_started_total counter\n")
		fmt.Fprintf(&b, "goby_hls_pipe_fmp4_sessions_started_total %d\n", pipeMetrics.SessionsStarted)
		fmt.Fprintf(&b, "# HELP goby_hls_pipe_fmp4_sessions_active Currently active zero-disk pipe fMP4 HLS sessions.\n# TYPE goby_hls_pipe_fmp4_sessions_active gauge\n")
		fmt.Fprintf(&b, "goby_hls_pipe_fmp4_sessions_active %d\n", pipeMetrics.SessionsActive)
		fmt.Fprintf(&b, "# HELP goby_hls_pipe_fmp4_init_served_total Cumulative pipe fMP4 initialization segments served from RAM.\n# TYPE goby_hls_pipe_fmp4_init_served_total counter\n")
		fmt.Fprintf(&b, "goby_hls_pipe_fmp4_init_served_total %d\n", pipeMetrics.InitServed)
		fmt.Fprintf(&b, "# HELP goby_hls_pipe_fmp4_segments_served_total Cumulative pipe fMP4 media segments served from RAM.\n# TYPE goby_hls_pipe_fmp4_segments_served_total counter\n")
		fmt.Fprintf(&b, "goby_hls_pipe_fmp4_segments_served_total %d\n", pipeMetrics.SegmentsServed)
		fmt.Fprintf(&b, "# HELP goby_hls_pipe_fmp4_fallbacks_total Cumulative fMP4 HLS requests that fell back to disk-backed transcoding.\n# TYPE goby_hls_pipe_fmp4_fallbacks_total counter\n")
		fmt.Fprintf(&b, "goby_hls_pipe_fmp4_fallbacks_total %d\n", pipeMetrics.Fallbacks)
		fmt.Fprintf(&b, "# HELP goby_hls_pipe_fmp4_bytes_served_total Cumulative bytes served from pipe fMP4 RAM segment rings.\n# TYPE goby_hls_pipe_fmp4_bytes_served_total counter\n")
		fmt.Fprintf(&b, "goby_hls_pipe_fmp4_bytes_served_total %d\n", pipeMetrics.BytesServed)

		remoteMetrics := s.hls.remoteWorkerMetrics()
		fmt.Fprintf(&b, "# HELP goby_hls_remote_worker_dispatched_total Cumulative HLS transcode jobs dispatched to remote workers.\n# TYPE goby_hls_remote_worker_dispatched_total counter\n")
		fmt.Fprintf(&b, "goby_hls_remote_worker_dispatched_total %d\n", remoteMetrics.Dispatched)
		fmt.Fprintf(&b, "# HELP goby_hls_remote_worker_active Currently active remote worker HLS transcode sessions.\n# TYPE goby_hls_remote_worker_active gauge\n")
		fmt.Fprintf(&b, "goby_hls_remote_worker_active %d\n", remoteMetrics.Active)
		fmt.Fprintf(&b, "# HELP goby_hls_remote_worker_artifacts_served_total Cumulative HLS artifacts served from remote workers.\n# TYPE goby_hls_remote_worker_artifacts_served_total counter\n")
		fmt.Fprintf(&b, "goby_hls_remote_worker_artifacts_served_total %d\n", remoteMetrics.ArtifactsServed)
		fmt.Fprintf(&b, "# HELP goby_hls_remote_worker_fallbacks_total Cumulative remote worker HLS offload attempts that fell back to local transcoding.\n# TYPE goby_hls_remote_worker_fallbacks_total counter\n")
		fmt.Fprintf(&b, "goby_hls_remote_worker_fallbacks_total %d\n", remoteMetrics.Fallbacks)
		fmt.Fprintf(&b, "# HELP goby_hls_remote_worker_errors_total Cumulative remote worker HLS execution or artifact fetch errors.\n# TYPE goby_hls_remote_worker_errors_total counter\n")
		fmt.Fprintf(&b, "goby_hls_remote_worker_errors_total %d\n", remoteMetrics.Errors)
	}

	// Stream / subtitle admission slots
	fmt.Fprintf(&b, "# HELP goby_slots_in_use Currently occupied HTTP delivery slots.\n# TYPE goby_slots_in_use gauge\n")
	fmt.Fprintf(&b, "goby_slots_in_use{kind=\"stream\"} %d\n", len(s.streamSlots))
	fmt.Fprintf(&b, "goby_slots_in_use{kind=\"subtitle\"} %d\n", len(s.subtitleSlots))
	fmt.Fprintf(&b, "# HELP goby_slots_limit Configured HTTP delivery slot limits.\n# TYPE goby_slots_limit gauge\n")
	fmt.Fprintf(&b, "goby_slots_limit{kind=\"stream\"} %d\n", cap(s.streamSlots))
	fmt.Fprintf(&b, "goby_slots_limit{kind=\"subtitle\"} %d\n", cap(s.subtitleSlots))

	// Media helper process admission
	mp := media.GetProcessCapacityStats()
	fmt.Fprintf(&b, "# HELP goby_media_processes_active Active media helper subprocesses.\n# TYPE goby_media_processes_active gauge\n")
	fmt.Fprintf(&b, "goby_media_processes_active %d\n", mp.Active)
	fmt.Fprintf(&b, "# HELP goby_media_processes_background Active background media helper subprocesses.\n# TYPE goby_media_processes_background gauge\n")
	fmt.Fprintf(&b, "goby_media_processes_background %d\n", mp.Background)
	fmt.Fprintf(&b, "# HELP goby_media_processes_queued Queued media helper subprocess requests.\n# TYPE goby_media_processes_queued gauge\n")
	fmt.Fprintf(&b, "goby_media_processes_queued %d\n", mp.Queued)
	fmt.Fprintf(&b, "# HELP goby_media_processes_retirement_unknown_total Subprocess retirements whose process-group exit could not be proven.\n# TYPE goby_media_processes_retirement_unknown_total counter\n")
	fmt.Fprintf(&b, "goby_media_processes_retirement_unknown_total %d\n", mp.RetirementUnknown)

	// WebSocket Event Hub
	if s.eventHub != nil {
		hm := s.eventHub.Metrics()
		fmt.Fprintf(&b, "# HELP goby_events_connections Active WebSocket event hub subscriptions.\n# TYPE goby_events_connections gauge\n")
		fmt.Fprintf(&b, "goby_events_connections %d\n", hm.Connections)
		fmt.Fprintf(&b, "# HELP goby_events_connections_limit Maximum WebSocket event hub subscriptions.\n# TYPE goby_events_connections_limit gauge\n")
		fmt.Fprintf(&b, "goby_events_connections_limit %d\n", hm.MaxConnections)
	}

	// Embedded subtitle extraction cache
	if s.subtitleExtractions != nil {
		sm := s.subtitleExtractions.Metrics()
		fmt.Fprintf(&b, "# HELP goby_subtitle_extraction_entries Cached embedded subtitle extraction entries.\n# TYPE goby_subtitle_extraction_entries gauge\n")
		fmt.Fprintf(&b, "goby_subtitle_extraction_entries %d\n", sm.Entries)
		fmt.Fprintf(&b, "# HELP goby_subtitle_extraction_bytes Retained RAM bytes in the embedded subtitle cache.\n# TYPE goby_subtitle_extraction_bytes gauge\n")
		fmt.Fprintf(&b, "goby_subtitle_extraction_bytes %d\n", sm.Bytes)
		fmt.Fprintf(&b, "# HELP goby_subtitle_extraction_queued Pending embedded subtitle extractions in queue.\n# TYPE goby_subtitle_extraction_queued gauge\n")
		fmt.Fprintf(&b, "goby_subtitle_extraction_queued %d\n", sm.Queued)
		fmt.Fprintf(&b, "# HELP goby_subtitle_extraction_in_flight Active embedded subtitle extraction workers.\n# TYPE goby_subtitle_extraction_in_flight gauge\n")
		fmt.Fprintf(&b, "goby_subtitle_extraction_in_flight %d\n", sm.InFlight)
	}

	// Remote transcode and media-analysis workers
	if enabled, registered, healthy, encodeMax, encodeActive, analysisMax, analysisActive := s.remoteWorkerMetrics(); enabled {
		fmt.Fprintf(&b, "# HELP goby_remote_workers_registered Currently registered remote transcode and analysis workers.\n# TYPE goby_remote_workers_registered gauge\n")
		fmt.Fprintf(&b, "goby_remote_workers_registered %d\n", registered)
		fmt.Fprintf(&b, "# HELP goby_remote_workers_healthy Currently healthy registered remote workers.\n# TYPE goby_remote_workers_healthy gauge\n")
		fmt.Fprintf(&b, "goby_remote_workers_healthy %d\n", healthy)
		fmt.Fprintf(&b, "# HELP goby_remote_workers_slots Remote worker encode and analysis slot counts by kind and state.\n# TYPE goby_remote_workers_slots gauge\n")
		fmt.Fprintf(&b, "goby_remote_workers_slots{kind=\"encode\",state=\"active\"} %d\n", encodeActive)
		fmt.Fprintf(&b, "goby_remote_workers_slots{kind=\"encode\",state=\"limit\"} %d\n", encodeMax)
		fmt.Fprintf(&b, "goby_remote_workers_slots{kind=\"analysis\",state=\"active\"} %d\n", analysisActive)
		fmt.Fprintf(&b, "goby_remote_workers_slots{kind=\"analysis\",state=\"limit\"} %d\n", analysisMax)
	}

	// CQRS in-memory catalog read model
	cqrsStats := s.cqrsStatus()
	cqrsReadyVal := 0
	if cqrsStats.Ready {
		cqrsReadyVal = 1
	}
	fmt.Fprintf(&b, "# HELP goby_cqrs_index_ready Whether the in-memory CQRS catalog read model is populated and enabled (1 = ready, 0 = not ready).\n# TYPE goby_cqrs_index_ready gauge\n")
	fmt.Fprintf(&b, "goby_cqrs_index_ready %d\n", cqrsReadyVal)
	fmt.Fprintf(&b, "# HELP goby_cqrs_index_items Active catalog items indexed in the in-memory CQRS read model.\n# TYPE goby_cqrs_index_items gauge\n")
	fmt.Fprintf(&b, "goby_cqrs_index_items %d\n", cqrsStats.DocCount)
	fmt.Fprintf(&b, "# HELP goby_cqrs_index_tracked_users Users whose playback state is currently cached in the CQRS read model.\n# TYPE goby_cqrs_index_tracked_users gauge\n")
	fmt.Fprintf(&b, "goby_cqrs_index_tracked_users %d\n", cqrsStats.TrackedUsers)
	fmt.Fprintf(&b, "# HELP goby_cqrs_hits_total Cumulative read requests served by the in-memory CQRS fast path.\n# TYPE goby_cqrs_hits_total counter\n")
	fmt.Fprintf(&b, "goby_cqrs_hits_total %d\n", cqrsStats.Hits)
	fmt.Fprintf(&b, "# HELP goby_cqrs_fallbacks_total Cumulative eligible read requests that fell back to PostgreSQL.\n# TYPE goby_cqrs_fallbacks_total counter\n")
	fmt.Fprintf(&b, "goby_cqrs_fallbacks_total %d\n", cqrsStats.Fallbacks)
	fmt.Fprintf(&b, "# HELP goby_cqrs_user_seeds_total Cumulative lazy per-user playback state hydrations into the CQRS read model.\n# TYPE goby_cqrs_user_seeds_total counter\n")
	fmt.Fprintf(&b, "goby_cqrs_user_seeds_total %d\n", cqrsStats.UserSeeds)
	fmt.Fprintf(&b, "# HELP goby_cqrs_notify_received_total Cumulative PostgreSQL LISTEN/NOTIFY invalidation events processed by the CQRS runtime.\n# TYPE goby_cqrs_notify_received_total counter\n")
	fmt.Fprintf(&b, "goby_cqrs_notify_received_total %d\n", cqrsStats.NotifyReceived)
	fmt.Fprintf(&b, "# HELP goby_cqrs_notify_published_total Cumulative PostgreSQL LISTEN/NOTIFY invalidation events published by the CQRS runtime.\n# TYPE goby_cqrs_notify_published_total counter\n")
	fmt.Fprintf(&b, "goby_cqrs_notify_published_total %d\n", cqrsStats.NotifyPublished)

	return b.String()
}
