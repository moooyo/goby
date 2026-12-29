package obs

import (
	"fmt"
	"runtime"
	runtimemetrics "runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"time"
)

// OpenMetricsContentType is the canonical OpenMetrics 1.0.0 text exposition content type.
const OpenMetricsContentType = "application/openmetrics-text; version=1.0.0; charset=utf-8"

// SegCacheMetricsSnapshot holds CMAF segment cache telemetry for OpenMetrics exposition.
type SegCacheMetricsSnapshot struct {
	Hits       int64
	Misses     int64
	Coalesced  int64
	Entries    int
	UsedBytes  int64
	MaxBytes   int64
	SpillFiles int64
	SpillBytes int64
	L2Hits     int64
	L2Writes   int64
}

// SchedulerMetricsSnapshot holds compute transcode scheduler telemetry for OpenMetrics exposition.
type SchedulerMetricsSnapshot struct {
	ActiveSessions  int
	ActiveStreams   int
	UsedSlots       int
	MaxSlots        int
	Preemptions     int64
	PoolBusyRejects int64
}

// CatalogMetricsSnapshot holds catalog memory-cache telemetry for OpenMetrics exposition.
type CatalogMetricsSnapshot struct {
	CachedUsers      int
	UserStateBytes   int64
	DetailCacheBytes int64
}

// PlaybackDiagMetricsSnapshot holds four-tier playback decision counts for OpenMetrics exposition.
type PlaybackDiagMetricsSnapshot struct {
	ByTier   map[string]int64
	ByReason map[string]int64
}

// PGPoolMetricsSnapshot holds connection statistics for one named PostgreSQL pool.
type PGPoolMetricsSnapshot struct {
	Pool          string
	AcquiredConns int32
	IdleConns     int32
	TotalConns    int32
	MaxConns      int32
}

// ExtendedOpsMetricsSnapshot holds search-sync and background job queue telemetry.
type ExtendedOpsMetricsSnapshot struct {
	InvalidationAge     time.Duration
	SearchVisibilityLag time.Duration
	SearchRebuilding    bool
	SearchDegraded      bool
	SearchReady         bool
	SearchLastSeq       int64
	JobsQueued          int64
	JobsRunning         int64
	JobsFailed          int64
}

// NodeMetricsSnapshot aggregates all runtime telemetry sections rendered by FormatNodeOpenMetrics.
type NodeMetricsSnapshot struct {
	ActiveStreams      int
	ActiveStreamsByTier map[string]int
	SegCache           SegCacheMetricsSnapshot
	Scheduler          *SchedulerMetricsSnapshot
	Catalog            *CatalogMetricsSnapshot
	PlaybackDiag       *PlaybackDiagMetricsSnapshot
	HTTP               *MetricsSnapshot
	PGPools              []PGPoolMetricsSnapshot
	ExtendedOps          *ExtendedOpsMetricsSnapshot
	POSIXRootOpens       int64
	ColdOriginViolations int64
}

// OpenMetricsWriter writes OpenMetrics 1.0.0 text exposition families into a strings.Builder.
type OpenMetricsWriter struct {
	sb strings.Builder
}

// GaugeInt writes an integer gauge metric family.
func (w *OpenMetricsWriter) GaugeInt(name, help string, val int64) {
	w.writeHeader(name, help, "gauge")
	fmt.Fprintf(&w.sb, "%s %d\n", name, val)
}

// GaugeUint writes an unsigned integer gauge metric family.
func (w *OpenMetricsWriter) GaugeUint(name, help string, val uint64) {
	w.writeHeader(name, help, "gauge")
	fmt.Fprintf(&w.sb, "%s %d\n", name, val)
}

// GaugeFloat writes a floating-point gauge metric family.
func (w *OpenMetricsWriter) GaugeFloat(name, help string, val float64) {
	w.writeHeader(name, help, "gauge")
	fmt.Fprintf(&w.sb, "%s %g\n", name, val)
}

// CounterInt writes an integer counter metric family.
func (w *OpenMetricsWriter) CounterInt(name, help string, val int64) {
	w.writeHeader(name, help, "counter")
	fmt.Fprintf(&w.sb, "%s %d\n", name, val)
}

// CounterUint writes an unsigned integer counter metric family.
func (w *OpenMetricsWriter) CounterUint(name, help string, val uint64) {
	w.writeHeader(name, help, "counter")
	fmt.Fprintf(&w.sb, "%s %d\n", name, val)
}

// LabeledInt writes a single-label metric family sorted deterministically by label value.
func (w *OpenMetricsWriter) LabeledInt(name, help, kind, labelKey string, vals map[string]int64) {
	if len(vals) == 0 {
		return
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	w.writeHeader(name, help, kind)
	for _, k := range keys {
		fmt.Fprintf(&w.sb, "%s{%s=%q} %d\n", name, labelKey, k, vals[k])
	}
}

func (w *OpenMetricsWriter) writeHeader(name, help, kind string) {
	if help != "" {
		w.sb.WriteString("# HELP ")
		w.sb.WriteString(name)
		w.sb.WriteByte(' ')
		w.sb.WriteString(help)
		w.sb.WriteByte('\n')
	}
	w.sb.WriteString("# TYPE ")
	w.sb.WriteString(name)
	w.sb.WriteByte(' ')
	w.sb.WriteString(kind)
	w.sb.WriteByte('\n')
}

// Finish appends the OpenMetrics EOF sentinel and returns the formatted exposition text.
func (w *OpenMetricsWriter) Finish() string {
	w.sb.WriteString("# EOF\n")
	return w.sb.String()
}

// FormatNodeOpenMetrics serializes snap and live Go runtime metrics into OpenMetrics 1.0.0 text.
func FormatNodeOpenMetrics(snap NodeMetricsSnapshot) string {
	var w OpenMetricsWriter

	w.GaugeInt("goby_playback_active_streams", "Number of active playback streams observed across the cluster.", int64(snap.ActiveStreams))
	if len(snap.ActiveStreamsByTier) > 0 {
		tierVals := make(map[string]int64, len(snap.ActiveStreamsByTier))
		for k, v := range snap.ActiveStreamsByTier {
			tierVals[k] = int64(v)
		}
		w.LabeledInt("goby_playback_active_streams_by_tier", "Active playback streams partitioned by delivery tier.", "gauge", "tier", tierVals)
	}

	sc := snap.SegCache
	w.CounterInt("goby_segcache_hits_total", "Total CMAF segment cache hits.", sc.Hits)
	w.CounterInt("goby_segcache_misses_total", "Total CMAF segment cache misses.", sc.Misses)
	w.CounterInt("goby_segcache_coalesced_total", "Total singleflight-coalesced segment computations.", sc.Coalesced)
	w.GaugeInt("goby_segcache_entries", "Current number of cached CMAF segments.", int64(sc.Entries))
	w.GaugeInt("goby_segcache_used_bytes", "Current RAM bytes occupied by the CMAF segment cache.", sc.UsedBytes)
	w.GaugeInt("goby_segcache_max_bytes", "Configured RAM budget in bytes for the CMAF segment cache.", sc.MaxBytes)
	w.GaugeInt("goby_segcache_spill_files", "Current number of NVMe spilled segment files.", sc.SpillFiles)
	w.GaugeInt("goby_segcache_spill_bytes", "Current bytes occupied by NVMe spilled segment files.", sc.SpillBytes)
	w.CounterInt("goby_segcache_l2_hits_total", "Total L2 persistent segment cache hits.", sc.L2Hits)
	w.CounterInt("goby_segcache_l2_writes_total", "Total L2 persistent segment cache writes.", sc.L2Writes)

	if sched := snap.Scheduler; sched != nil {
		w.GaugeInt("goby_scheduler_active_sessions", "Current number of active transcode scheduler sessions.", int64(sched.ActiveSessions))
		w.GaugeInt("goby_scheduler_active_streams", "Current number of running transcode scheduler streams.", int64(sched.ActiveStreams))
		w.GaugeInt("goby_scheduler_used_slots", "Currently occupied hardware transcode pool slots.", int64(sched.UsedSlots))
		w.GaugeInt("goby_scheduler_max_slots", "Configured maximum hardware transcode pool slots.", int64(sched.MaxSlots))
		w.CounterInt("goby_scheduler_preemptions_total", "Total seek-preempted transcode streams.", sched.Preemptions)
		w.CounterInt("goby_scheduler_pool_busy_rejects_total", "Total transcode requests rejected due to busy pool.", sched.PoolBusyRejects)
	}

	if cat := snap.Catalog; cat != nil {
		w.GaugeInt("goby_catalog_cached_users", "Number of user playstate overlays cached in memory.", int64(cat.CachedUsers))
		w.GaugeInt("goby_catalog_user_state_bytes", "Estimated memory bytes occupied by cached user playstate overlays.", cat.UserStateBytes)
		w.GaugeInt("goby_catalog_detail_cache_bytes", "Estimated memory bytes occupied by the item detail cache.", cat.DetailCacheBytes)
	}

	if diag := snap.PlaybackDiag; diag != nil {
		w.LabeledInt("goby_playback_plans_total", "Total playback decisions partitioned by delivery tier.", "counter", "tier", diag.ByTier)
		w.LabeledInt("goby_playback_transcode_reasons_total", "Total transcode decisions partitioned by reason.", "counter", "reason", diag.ByReason)
	}

	if httpSnap := snap.HTTP; httpSnap != nil {
		writeHTTPMetrics(&w, *httpSnap)
	}

	if len(snap.PGPools) > 0 {
		writePGPoolMetrics(&w, snap.PGPools)
	}

	if ext := snap.ExtendedOps; ext != nil {
		w.GaugeInt("goby_search_ready", "Whether the in-process search index is ready and caught up (1=ready, 0=not ready).", boolInt(ext.SearchReady))
		w.GaugeFloat("goby_catalog_invalidation_age_seconds", "", ext.InvalidationAge.Seconds())
		w.GaugeFloat("goby_search_visibility_lag_seconds", "", ext.SearchVisibilityLag.Seconds())
		w.GaugeInt("goby_search_rebuilding", "", boolInt(ext.SearchRebuilding))
		w.GaugeInt("goby_search_degraded", "", boolInt(ext.SearchDegraded))
		w.GaugeInt("goby_search_last_seq", "Highest search sync timestamp committed to the in-process search index.", ext.SearchLastSeq)
		w.GaugeInt("goby_jobs_queued", "Number of queued background jobs.", ext.JobsQueued)
		w.GaugeInt("goby_jobs_running", "Number of currently running background jobs.", ext.JobsRunning)
		w.GaugeInt("goby_jobs_failed", "Number of failed background jobs.", ext.JobsFailed)
	}

	writeGoRuntimeMetrics(&w)
	w.CounterInt("goby_storage_posix_root_opens_total", "Total lazy POSIX media root descriptor opens.", snap.POSIXRootOpens)
	w.CounterInt("goby_storage_cold_origin_violations_total", "Total blocked cold-origin storage I/O attempts from hot-plane contexts.", snap.ColdOriginViolations)
	return w.Finish()
}

func writeHTTPMetrics(w *OpenMetricsWriter, httpSnap MetricsSnapshot) {
	if len(httpSnap.Requests) > 0 {
		reqs := append([]MetricCount(nil), httpSnap.Requests...)
		sort.Slice(reqs, func(i, j int) bool {
			if reqs[i].Group != reqs[j].Group {
				return reqs[i].Group < reqs[j].Group
			}
			if reqs[i].Method != reqs[j].Method {
				return reqs[i].Method < reqs[j].Method
			}
			return reqs[i].Status < reqs[j].Status
		})
		w.writeHeader("goby_http_requests_total", "Total HTTP requests handled partitioned by route group, method, and status code.", "counter")
		for _, c := range reqs {
			fmt.Fprintf(&w.sb, "goby_http_requests_total{group=%q,method=%q,status=%q} %d\n", c.Group, c.Method, c.Status, c.Count)
		}
	}
	if len(httpSnap.Histograms) > 0 {
		hists := append([]HistogramSnapshot(nil), httpSnap.Histograms...)
		sort.Slice(hists, func(i, j int) bool {
			return hists[i].Group < hists[j].Group
		})
		w.writeHeader("goby_http_request_duration_seconds", "HTTP request duration histogram in seconds partitioned by route group.", "histogram")
		for _, hist := range hists {
			n := min(len(hist.Buckets), len(hist.BucketCounts))
			for i := 0; i < n; i++ {
				fmt.Fprintf(&w.sb, "goby_http_request_duration_seconds_bucket{group=%q,le=%q} %d\n",
					hist.Group, strconv.FormatFloat(hist.Buckets[i], 'f', -1, 64), hist.BucketCounts[i])
			}
			fmt.Fprintf(&w.sb, "goby_http_request_duration_seconds_bucket{group=%q,le=\"+Inf\"} %d\n", hist.Group, hist.Count)
			fmt.Fprintf(&w.sb, "goby_http_request_duration_seconds_sum{group=%q} %s\n", hist.Group, strconv.FormatFloat(hist.SumSeconds, 'f', 6, 64))
			fmt.Fprintf(&w.sb, "goby_http_request_duration_seconds_count{group=%q} %d\n", hist.Group, hist.Count)
		}
	}
}

func writePGPoolMetrics(w *OpenMetricsWriter, raw []PGPoolMetricsSnapshot) {
	poolStats := append([]PGPoolMetricsSnapshot(nil), raw...)
	sort.Slice(poolStats, func(i, j int) bool {
		return poolStats[i].Pool < poolStats[j].Pool
	})

	w.writeHeader("goby_pg_pool_acquired_conns", "Currently acquired PostgreSQL connection pool connections.", "gauge")
	for _, ps := range poolStats {
		fmt.Fprintf(&w.sb, "goby_pg_pool_acquired_conns{pool=%q} %d\n", ps.Pool, ps.AcquiredConns)
	}
	w.writeHeader("goby_pg_pool_idle_conns", "Currently idle PostgreSQL connection pool connections.", "gauge")
	for _, ps := range poolStats {
		fmt.Fprintf(&w.sb, "goby_pg_pool_idle_conns{pool=%q} %d\n", ps.Pool, ps.IdleConns)
	}
	w.writeHeader("goby_pg_pool_total_conns", "Total open PostgreSQL connection pool connections.", "gauge")
	for _, ps := range poolStats {
		fmt.Fprintf(&w.sb, "goby_pg_pool_total_conns{pool=%q} %d\n", ps.Pool, ps.TotalConns)
	}
	w.writeHeader("goby_pg_pool_max_conns", "Configured maximum PostgreSQL connection pool connections.", "gauge")
	for _, ps := range poolStats {
		fmt.Fprintf(&w.sb, "goby_pg_pool_max_conns{pool=%q} %d\n", ps.Pool, ps.MaxConns)
	}
}

func writeGoRuntimeMetrics(w *OpenMetricsWriter) {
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
	w.GaugeInt("goby_go_goroutines", "Current number of active Go goroutines.", int64(runtime.NumGoroutine()))
	w.GaugeUint("goby_go_heap_alloc_bytes", "Current bytes of allocated heap objects.", heapAllocBytes)
	w.GaugeUint("goby_go_memory_total_bytes", "Total bytes of memory mapped by the Go runtime.", memoryTotalBytes)
	w.CounterUint("goby_go_gc_cycles_total", "Total completed Go garbage collection cycles.", gcCycles)
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
