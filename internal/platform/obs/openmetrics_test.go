package obs

import (
	"strings"
	"testing"
	"time"
)

func TestFormatNodeOpenMetrics(t *testing.T) {
	httpSnap := MetricsSnapshot{
		Requests: []MetricCount{
			{Group: "api_v1", Method: "GET", Status: "200", Count: 12},
			{Group: "admin_v1", Method: "POST", Status: "201", Count: 3},
		},
		Histograms: []HistogramSnapshot{
			{
				Group:        "api_v1",
				Buckets:      []float64{0.01, 0.1},
				BucketCounts: []uint64{10, 12},
				Count:        12,
				SumSeconds:   0.25,
			},
		},
	}

	out := FormatNodeOpenMetrics(NodeMetricsSnapshot{
		ActiveStreams:       2,
		ActiveStreamsByTier: map[string]int{"window_transcode": 1, "direct_play": 1},
		SegCache:            SegCacheMetricsSnapshot{Hits: 42, Misses: 5, Entries: 10, SpillFiles: 2},
		Scheduler:           &SchedulerMetricsSnapshot{ActiveSessions: 1, UsedSlots: 1, MaxSlots: 4},
		Catalog:             &CatalogMetricsSnapshot{CachedUsers: 3, DetailCacheBytes: 1024},
		PlaybackDiag:        &PlaybackDiagMetricsSnapshot{ByTier: map[string]int64{"direct_play": 7}},
		HTTP:                &httpSnap,
		PGPools: []PGPoolMetricsSnapshot{
			{Pool: "foreground", AcquiredConns: 2, IdleConns: 3, TotalConns: 5, MaxConns: 16},
		},
		ExtendedOps: &ExtendedOpsMetricsSnapshot{
			SearchReady:         true,
			InvalidationAge:     500 * time.Millisecond,
			SearchVisibilityLag: 250 * time.Millisecond,
			SearchLastSeq:       99,
			JobsQueued:          4,
		},
		POSIXRootOpens: 6,
	})

	for _, needle := range []string{
		"goby_playback_active_streams 2\n",
		"goby_playback_active_streams_by_tier{tier=\"direct_play\"} 1\n",
		"goby_segcache_hits_total 42\n",
		"goby_segcache_spill_files 2\n",
		"goby_scheduler_max_slots 4\n",
		"goby_catalog_cached_users 3\n",
		"goby_playback_plans_total{tier=\"direct_play\"} 7\n",
		"goby_http_requests_total{group=\"admin_v1\",method=\"POST\",status=\"201\"} 3\n",
		"goby_http_request_duration_seconds_bucket{group=\"api_v1\",le=\"+Inf\"} 12\n",
		"goby_pg_pool_acquired_conns{pool=\"foreground\"} 2\n",
		"goby_search_ready 1\n",
		"goby_jobs_queued 4\n",
		"goby_go_goroutines ",
		"goby_storage_posix_root_opens_total 6\n",
		"# EOF\n",
	} {
		if !strings.Contains(out, needle) {
			t.Errorf("OpenMetrics output missing %q\n%s", needle, out)
		}
	}
	if strings.Contains(out, "goby_search_restarts_total") {
		t.Errorf("OpenMetrics output must not emit obsolete goby_search_restarts_total:\n%s", out)
	}
	if strings.Contains(out, "local Tantivy search index") {
		t.Errorf("OpenMetrics output contains stale Tantivy help string:\n%s", out)
	}
	if !strings.Contains(out, "in-process search index") {
		t.Errorf("OpenMetrics output missing updated in-process search help string:\n%s", out)
	}
}
