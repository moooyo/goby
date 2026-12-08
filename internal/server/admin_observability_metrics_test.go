package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/events"
	"github.com/moooyo/goby/internal/hlsruntime"
	"github.com/moooyo/goby/internal/subtitlecache"
	"github.com/moooyo/goby/internal/workerproto"
)

func TestClassifyHTTPSurface(t *testing.T) {
	cases := []struct {
		path string
		want httpSurface
	}{
		{"/healthz", surfaceHealth},
		{"/readyz", surfaceHealth},
		{"/admin/v1/overview", surfaceAdmin},
		{"/admin/v1/observability/metrics", surfaceAdmin},
		{"/emby/Users/u1/Items/Latest", surfaceEmby},
		{"/emby/Videos/i1/hls1/main/0.ts", surfaceHLS},
		{"/emby/Videos/i1/master.m3u8", surfaceHLS},
		{"/emby/Videos/i1/stream.mp4", surfaceStream},
		{"/emby/Items/i1/Download", surfaceStream},
		{"/emby/Videos/i1/mediasource_i1/Subtitles/2/0/Stream.vtt", surfaceSubtitles},
		{"/emby/Items/i1/Images/Primary", surfaceImages},
		{"/embywebsocket", surfaceEmby},
		{"/admin/", surfaceOther},
	}
	for _, tc := range cases {
		if got := classifyHTTPSurface(tc.path); got != tc.want {
			t.Errorf("classifyHTTPSurface(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestRenderOpenMetricsFormat(t *testing.T) {
	hub, err := events.New(events.Options{})
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
	defer hub.Close()
	subs := subtitlecache.NewExtractionCache(nil, nil)
	defer subs.Close(context.Background())

	obs := newObservabilityRuntime()
	surf := obs.beginRequest("/emby/Videos/i1/hls1/main/0.ts")
	obs.finishRequest(surf, http.StatusOK, 65536, 12*time.Millisecond)

	s := &Server{
		version:             "test-v1",
		streamSlots:         make(chan struct{}, defaultStreamSlotLimit),
		subtitleSlots:       make(chan struct{}, defaultSubtitleSlotLimit),
		eventHub:            hub,
		subtitleExtractions: subs,
		observability:       obs,
		hls: &hlsRuntime{
			nativeIndex:    hlsruntime.NewNativeIndexCache(),
			nativeSegments: hlsruntime.NewNativeSegmentRing(),
		},
	}

	out := s.renderOpenMetrics()
	required := []string{
		`goby_build_info{version="test-v1"} 1`,
		`goby_uptime_seconds `,
		`go_goroutines `,
		`goby_http_requests_total{surface="hls",status_class="2xx"} 1`,
		`goby_http_response_bytes_total{surface="hls"} 65536`,
		`goby_http_request_duration_seconds_bucket{surface="hls",le="0.025"} 1`,
		`goby_http_request_duration_seconds_count{surface="hls"} 1`,
		`goby_library_ownership_acquisitions_total 0`,
		`goby_identity_management_lock_acquisitions_total 0`,
		`goby_identity_management_lock_wait_seconds_total 0.000000000`,
		`goby_identity_management_lock_waiting 0`,
		`goby_version_bus_commits_total{scope="library"} 0`,
		`goby_version_bus_commits_total{scope="item"} 0`,
		`goby_version_bus_commits_total{scope="user"} 0`,
		`goby_version_bus_commits_total{scope="session"} 0`,
		`goby_version_bus_commits_total{scope="global_catalog"} 0`,
		`goby_version_bus_commits_total{scope="global_auth"} 0`,
		`goby_epoch_checks_total{scope="auth"} 0`,
		`goby_epoch_checks_total{scope="runtime"} 0`,
		`goby_cache_entries{cache="identity_emby_resolve"} 0`,
		`goby_hls_native_remux_index_entries 0`,
		`goby_hls_native_remux_index_bytes 0`,
		`goby_hls_native_remux_index_hits_total 0`,
		`goby_hls_native_remux_index_misses_total 0`,
		`goby_hls_native_remux_segments_entries 0`,
		`goby_hls_native_remux_segments_bytes 0`,
		`goby_hls_native_remux_segments_hits_total 0`,
		`goby_hls_native_remux_segments_misses_total 0`,
		`goby_hls_native_remux_segments_evictions_total 0`,
		`goby_slots_limit{kind="stream"} 256`,
		`goby_slots_limit{kind="subtitle"} 128`,
		`goby_events_connections_limit 128`,
		`goby_subtitle_extraction_entries 0`,
	}
	for _, needle := range required {
		if !strings.Contains(out, needle) {
			t.Errorf("metrics output missing %q", needle)
		}
	}
	if strings.Contains(out, "goby_remote_workers_") {
		t.Errorf("disabled remote workers should not emit goby_remote_workers_* metrics")
	}
}

func TestRenderOpenMetricsRemoteWorkers(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	rw, err := newRemoteWorkerRuntimeWithOptions(strings.Repeat("w", 32), 30*time.Second, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newRemoteWorkerRuntimeWithOptions: %v", err)
	}
	if err := rw.registry.Register(workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        "worker-alpha",
		BaseURL:         "https://worker-alpha.internal:8443",
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendVAAPI},
			Encoders:         []string{"h264_vaapi"},
			MaxEncodeSlots:   4,
			MaxAnalysisSlots: 2,
		},
		RegisteredAt: now,
	}); err != nil {
		t.Fatalf("register worker-alpha: %v", err)
	}
	if err := rw.registry.Heartbeat(workerproto.WorkerHeartbeat{
		WorkerID:       "worker-alpha",
		ActiveEncode:   1,
		ActiveAnalysis: 1,
		LoadAverage:    0.5,
		Healthy:        true,
		ObservedAt:     now,
	}); err != nil {
		t.Fatalf("heartbeat worker-alpha: %v", err)
	}
	release, err := rw.registry.ReserveSlot("worker-alpha", workerproto.JobKindTranscode)
	if err != nil {
		t.Fatalf("reserve encode slot: %v", err)
	}
	defer release()

	if err := rw.registry.Register(workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        "worker-beta",
		BaseURL:         "https://worker-beta.internal:8443",
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendSoftware},
			MaxEncodeSlots:   2,
			MaxAnalysisSlots: 3,
		},
		RegisteredAt: now,
	}); err != nil {
		t.Fatalf("register worker-beta: %v", err)
	}
	if err := rw.registry.Heartbeat(workerproto.WorkerHeartbeat{
		WorkerID:       "worker-beta",
		ActiveEncode:   1,
		ActiveAnalysis: 0,
		LoadAverage:    2.0,
		Healthy:        false,
		ObservedAt:     now,
	}); err != nil {
		t.Fatalf("heartbeat worker-beta: %v", err)
	}

	s := &Server{
		version:       "test-v1",
		streamSlots:   make(chan struct{}, defaultStreamSlotLimit),
		subtitleSlots: make(chan struct{}, defaultSubtitleSlotLimit),
		observability: newObservabilityRuntime(),
		remoteWorkers: rw,
	}

	out := s.renderOpenMetrics()
	required := []string{
		`goby_remote_workers_registered 2`,
		`goby_remote_workers_healthy 1`,
		`goby_remote_workers_slots{kind="encode",state="active"} 3`,
		`goby_remote_workers_slots{kind="encode",state="limit"} 6`,
		`goby_remote_workers_slots{kind="analysis",state="active"} 1`,
		`goby_remote_workers_slots{kind="analysis",state="limit"} 5`,
	}
	for _, needle := range required {
		if !strings.Contains(out, needle) {
			t.Errorf("metrics output missing %q\nfull output:\n%s", needle, out)
		}
	}
}

func TestServeLookupAndCPUProfileValidation(t *testing.T) {
	s := &Server{observability: newObservabilityRuntime()}

	// Valid goroutine text profile (debug=1)
	req := httptest.NewRequest(http.MethodGet, "/admin/v1/observability/pprof/goroutine?debug=1", nil)
	rec := httptest.NewRecorder()
	s.serveLookupProfile(rec, req, "goroutine")
	if rec.Code != http.StatusOK {
		t.Fatalf("goroutine debug=1 status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("goroutine debug=1 Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Body.String(), "goroutine profile:") {
		t.Errorf("unexpected goroutine profile body")
	}

	// Binary heap profile (debug=0) with gc=1
	req = httptest.NewRequest(http.MethodGet, "/admin/v1/observability/pprof/heap?gc=1", nil)
	rec = httptest.NewRecorder()
	s.serveLookupProfile(rec, req, "heap")
	if rec.Code != http.StatusOK {
		t.Fatalf("heap gc=1 status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("heap binary Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	if rec.Body.Len() == 0 {
		t.Errorf("heap binary body is empty")
	}

	// Invalid debug query rejected
	req = httptest.NewRequest(http.MethodGet, "/admin/v1/observability/pprof/goroutine?debug=9", nil)
	rec = httptest.NewRecorder()
	s.serveLookupProfile(rec, req, "goroutine")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid debug status = %d, want 400", rec.Code)
	}

	// Invalid CPU seconds rejected
	req = httptest.NewRequest(http.MethodGet, "/admin/v1/observability/pprof/cpu?seconds=99", nil)
	rec = httptest.NewRecorder()
	s.serveCPUProfile(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid cpu seconds status = %d, want 400", rec.Code)
	}

	// Single-flight CPU profile guard returns 409 Conflict
	s.observability.cpuProfileActive.Store(true)
	req = httptest.NewRequest(http.MethodGet, "/admin/v1/observability/pprof/cpu?seconds=1", nil)
	rec = httptest.NewRecorder()
	s.serveCPUProfile(rec, req)
	s.observability.cpuProfileActive.Store(false)
	if rec.Code != http.StatusConflict {
		t.Errorf("concurrent cpu profile status = %d, want 409", rec.Code)
	}

	// Metrics endpoint rejects query parameters
	req = httptest.NewRequest(http.MethodGet, "/admin/v1/observability/metrics?foo=1", nil)
	rec = httptest.NewRecorder()
	s.adminObservabilityMetrics(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("metrics with query status = %d, want 400", rec.Code)
	}
}

func TestHTTPAdminObservabilityMetricsAndPprof(t *testing.T) {
	f := newServerFixture(t)
	f.bootstrap(t)
	cookie, _ := f.adminLogin(t)

	// Unauthenticated requests are rejected.
	expectStatus(t, f.request(t, http.MethodGet, "/admin/v1/observability/metrics", nil, nil), http.StatusUnauthorized)
	expectStatus(t, f.request(t, http.MethodGet, "/admin/v1/observability/pprof/goroutine?debug=1", nil, nil), http.StatusUnauthorized)

	// Emby credentials cannot access native observability endpoints.
	emby := f.embyLogin(t, "Administrator", "administrator-password")
	embyToken := stringValue(t, emby, "AccessToken")
	expectStatus(t, f.request(t, http.MethodGet, "/admin/v1/observability/metrics", nil, http.Header{"X-Emby-Token": {embyToken}}), http.StatusUnauthorized)
	expectStatus(t, f.request(t, http.MethodGet, "/admin/v1/observability/pprof/heap", nil, http.Header{"X-Emby-Token": {embyToken}}), http.StatusUnauthorized)

	// Authorized native admin gets valid OpenMetrics text with live PG pool & HTTP counters.
	metricsResp := f.request(t, http.MethodGet, "/admin/v1/observability/metrics", nil, nil, cookie)
	expectStatus(t, metricsResp, http.StatusOK)
	if got := metricsResp.Header().Get("Content-Type"); got != prometheusContentType {
		t.Fatalf("metrics Content-Type = %q, want %q", got, prometheusContentType)
	}
	if got := metricsResp.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("metrics Cache-Control = %q, want no-store", got)
	}
	body := metricsResp.Body.String()
	for _, needle := range []string{
		`goby_db_pool_max_conns{pool="data"}`,
		`goby_http_requests_total{surface="admin"`,
		`goby_library_ownership_acquisitions_total`,
		`goby_identity_management_lock_acquisitions_total`,
		`goby_version_bus_commits_total{scope="library"}`,
		`goby_version_bus_commits_total{scope="global_catalog"}`,
		`goby_cache_entries{cache="identity_emby_resolve"}`,
	} {
		if !strings.Contains(body, needle) {
			t.Errorf("live metrics output missing %q", needle)
		}
	}

	// Authorized native admin can fetch allowlisted profiles and unknown profiles return 404.
	goroutineResp := f.request(t, http.MethodGet, "/admin/v1/observability/pprof/goroutine?debug=1", nil, nil, cookie)
	expectStatus(t, goroutineResp, http.StatusOK)
	if !strings.Contains(goroutineResp.Body.String(), "goroutine profile:") {
		t.Errorf("expected goroutine text profile body")
	}
	heapResp := f.request(t, http.MethodGet, "/admin/v1/observability/pprof/heap", nil, nil, cookie)
	expectStatus(t, heapResp, http.StatusOK)
	if heapResp.Header().Get("Content-Type") != "application/octet-stream" || heapResp.Body.Len() == 0 {
		t.Errorf("unexpected heap profile response")
	}
	expectStatus(t, f.request(t, http.MethodGet, "/admin/v1/observability/pprof/unknown", nil, nil, cookie), http.StatusNotFound)

	// Demoted administrator loses access immediately.
	actor, err := f.users.ResolveEmby(f.ctx, embyToken)
	if err != nil {
		t.Fatalf("resolve administrator: %v", err)
	}
	if _, err := f.pool.Exec(f.ctx, "UPDATE users SET is_administrator=false WHERE id=$1", actor.User.ID); err != nil {
		t.Fatalf("demote administrator: %v", err)
	}
	denied := f.request(t, http.MethodGet, "/admin/v1/observability/metrics", nil, nil, cookie)
	if denied.Code != http.StatusUnauthorized && denied.Code != http.StatusForbidden {
		t.Fatalf("demoted admin got %d on metrics, want 401/403", denied.Code)
	}
	deniedPprof := f.request(t, http.MethodGet, "/admin/v1/observability/pprof/goroutine?debug=1", nil, nil, cookie)
	if deniedPprof.Code != http.StatusUnauthorized && deniedPprof.Code != http.StatusForbidden {
		t.Fatalf("demoted admin got %d on pprof, want 401/403", deniedPprof.Code)
	}
}
