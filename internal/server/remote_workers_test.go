package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
)

const testWorkerSharedSecret = "0123456789abcdef0123456789abcdef-worker-secret"

func newRemoteWorkerTestServer(t *testing.T, secret string, ttl time.Duration, nowFn func() time.Time) (*Server, *workerproto.Signer) {
	t.Helper()
	var (
		rw     *remoteWorkerRuntime
		signer *workerproto.Signer
		err    error
	)
	if secret != "" {
		rw, err = newRemoteWorkerRuntimeWithOptions(secret, ttl, nowFn)
		if err != nil {
			t.Fatalf("newRemoteWorkerRuntimeWithOptions: %v", err)
		}
		signer, err = workerproto.NewSigner([]byte(secret))
		if err != nil {
			t.Fatalf("workerproto.NewSigner: %v", err)
		}
	}
	srv := &Server{
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		version:       "test-workers",
		streamSlots:   make(chan struct{}, defaultStreamSlotLimit),
		subtitleSlots: make(chan struct{}, defaultSubtitleSlotLimit),
		observability: newObservabilityRuntime(),
		remoteWorkers: rw,
	}
	return srv, signer
}

func signedWorkerRequest(t *testing.T, signer *workerproto.Signer, method, path, workerID string, body []byte, ts time.Time) *http.Request {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, bodyReader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if signer != nil {
		hdrs, err := signer.SignHeaders(method, req.URL.EscapedPath(), body, workerID, ts)
		if err != nil {
			t.Fatalf("SignHeaders(%s %s): %v", method, path, err)
		}
		for k, vals := range hdrs {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
	}
	return req
}

func TestRemoteWorkerRuntimeInitValidation(t *testing.T) {
	rw, err := newRemoteWorkerRuntime("")
	if err != nil || rw != nil {
		t.Fatalf("newRemoteWorkerRuntime(\"\") = (%v, %v), want (nil, nil)", rw, err)
	}
	if _, err := newRemoteWorkerRuntime("too-short"); !errors.Is(err, workerproto.ErrInvalidSecret) {
		t.Fatalf("short secret error = %v, want ErrInvalidSecret", err)
	}
	rw, err = newRemoteWorkerRuntime(testWorkerSharedSecret)
	if err != nil || rw == nil || rw.registry == nil || rw.signer == nil {
		t.Fatalf("valid secret init failed: (%v, %v)", rw, err)
	}
}

func TestRemoteWorkersDisabledMode(t *testing.T) {
	srv, _ := newRemoteWorkerTestServer(t, "", 0, nil)
	handler := srv.Handler()

	// All worker-facing endpoints return 503 remote_workers_disabled.
	for _, tc := range []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodPost, "/api/v1/workers/register", []byte(`{}`)},
		{http.MethodPost, "/api/v1/workers/heartbeat", []byte(`{}`)},
		{http.MethodDelete, "/api/v1/workers/worker-1", nil},
	} {
		rec := httptest.NewRecorder()
		req := signedWorkerRequest(t, nil, tc.method, tc.path, "", tc.body, time.Now().UTC())
		handler.ServeHTTP(rec, req)
		expectAPIError(t, rec, http.StatusServiceUnavailable, "remote_workers_disabled", false)
	}

	// Admin list returns {Enabled: false, Workers: []} with non-null empty array.
	listRec := httptest.NewRecorder()
	srv.writeAdminRemoteWorkers(listRec)
	expectStatus(t, listRec, http.StatusOK)
	if !strings.Contains(listRec.Body.String(), `"Enabled":false`) || !strings.Contains(listRec.Body.String(), `"Workers":[]`) {
		t.Fatalf("disabled admin list body = %s, want Enabled:false and Workers:[]", listRec.Body.String())
	}

	// Admin eviction returns 503 remote_workers_disabled.
	evictRec := httptest.NewRecorder()
	evictReq := httptest.NewRequest(http.MethodDelete, "/admin/v1/workers/worker-1", nil)
	srv.writeAdminEvictRemoteWorker(evictRec, evictReq, "worker-1")
	expectAPIError(t, evictRec, http.StatusServiceUnavailable, "remote_workers_disabled", false)

	// Metrics helper reports disabled.
	enabled, reg, healthy, encMax, encAct, anaMax, anaAct := srv.remoteWorkerMetrics()
	if enabled || reg != 0 || healthy != 0 || encMax != 0 || encAct != 0 || anaMax != 0 || anaAct != 0 {
		t.Fatalf("disabled remoteWorkerMetrics() = (%t,%d,%d,%d,%d,%d,%d), want all false/0", enabled, reg, healthy, encMax, encAct, anaMax, anaAct)
	}

	// Unauthorized admin requests to /admin/v1/workers* are rejected with 401.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/admin/v1/workers"},
		{http.MethodDelete, "/admin/v1/workers/worker-1"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		handler.ServeHTTP(rec, req)
		expectStatus(t, rec, http.StatusUnauthorized)
	}
}

func TestRemoteWorkersFullLifecycleAndMetrics(t *testing.T) {
	var nowUnix atomic.Int64
	baseTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	nowUnix.Store(baseTime.Unix())
	nowFn := func() time.Time { return time.Unix(nowUnix.Load(), 0).UTC() }

	srv, signer := newRemoteWorkerTestServer(t, testWorkerSharedSecret, 30*time.Second, nowFn)
	handler := srv.Handler()

	// 1. Register worker-1 and worker-2.
	reg1Body, err := json.Marshal(workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        "worker-1",
		BaseURL:         "https://worker-1.lan:9443",
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendVAAPI, workerproto.BackendSoftware},
			Encoders:         []string{"h264_vaapi", "hevc_vaapi"},
			Decoders:         []string{"h264", "hevc"},
			MaxEncodeSlots:   4,
			MaxAnalysisSlots: 2,
		},
		RegisteredAt: baseTime,
	})
	if err != nil {
		t.Fatalf("marshal reg1: %v", err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", "worker-1", reg1Body, baseTime))
	expectStatus(t, rec, http.StatusOK)

	reg2Body, err := json.Marshal(workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        "worker-2",
		BaseURL:         "https://worker-2.lan:9443",
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendNVENC},
			Encoders:         []string{"h264_nvenc"},
			MaxEncodeSlots:   3,
			MaxAnalysisSlots: 1,
		},
		RegisteredAt: baseTime,
	})
	if err != nil {
		t.Fatalf("marshal reg2: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", "worker-2", reg2Body, baseTime))
	expectStatus(t, rec, http.StatusOK)

	// 2. Heartbeat updates load, active slots, and health.
	t1 := baseTime.Add(5 * time.Second)
	nowUnix.Store(t1.Unix())
	hb1Body, err := json.Marshal(workerproto.WorkerHeartbeat{
		WorkerID:       "worker-1",
		ActiveEncode:   2,
		ActiveAnalysis: 1,
		LoadAverage:    1.25,
		Healthy:        true,
		ObservedAt:     t1,
	})
	if err != nil {
		t.Fatalf("marshal hb1: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/heartbeat", "worker-1", hb1Body, t1))
	expectStatus(t, rec, http.StatusOK)

	hb2Body, err := json.Marshal(workerproto.WorkerHeartbeat{
		WorkerID:       "worker-2",
		ActiveEncode:   1,
		ActiveAnalysis: 0,
		LoadAverage:    4.5,
		Healthy:        false,
		ObservedAt:     t1,
	})
	if err != nil {
		t.Fatalf("marshal hb2: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/heartbeat", "worker-2", hb2Body, t1))
	expectStatus(t, rec, http.StatusOK)

	// 3. Admin list returns safe redacted metadata and never exposes the shared secret.
	listRec := httptest.NewRecorder()
	srv.writeAdminRemoteWorkers(listRec)
	expectStatus(t, listRec, http.StatusOK)
	if strings.Contains(listRec.Body.String(), testWorkerSharedSecret) {
		t.Fatalf("admin workers payload leaked shared secret")
	}
	var listResp adminRemoteWorkersResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal admin workers list: %v", err)
	}
	if !listResp.Enabled || len(listResp.Workers) != 2 {
		t.Fatalf("admin list = %+v, want Enabled=true and 2 workers", listResp)
	}
	if listResp.Workers[0].WorkerID != "worker-1" || !listResp.Workers[0].Healthy || listResp.Workers[0].ActiveEncode != 2 {
		t.Fatalf("worker-1 snapshot mismatch: %+v", listResp.Workers[0])
	}
	if listResp.Workers[1].WorkerID != "worker-2" || listResp.Workers[1].Healthy || listResp.Workers[1].ActiveEncode != 1 {
		t.Fatalf("worker-2 snapshot mismatch: %+v", listResp.Workers[1])
	}

	// 4. OpenMetrics reflects registered, healthy, and slot counts.
	metricsText := srv.renderOpenMetrics()
	for _, needle := range []string{
		`goby_remote_workers_registered 2`,
		`goby_remote_workers_healthy 1`,
		`goby_remote_workers_slots{kind="encode",state="active"} 3`,
		`goby_remote_workers_slots{kind="encode",state="limit"} 7`,
		`goby_remote_workers_slots{kind="analysis",state="active"} 1`,
		`goby_remote_workers_slots{kind="analysis",state="limit"} 3`,
	} {
		if !strings.Contains(metricsText, needle) {
			t.Errorf("OpenMetrics missing %q", needle)
		}
	}

	// 5. Worker-1 self-unregisters via DELETE /api/v1/workers/worker-1.
	t2 := baseTime.Add(10 * time.Second)
	nowUnix.Store(t2.Unix())
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodDelete, "/api/v1/workers/worker-1", "worker-1", nil, t2))
	expectStatus(t, rec, http.StatusNoContent)

	afterSelf := srv.adminRemoteWorkersSnapshot()
	if len(afterSelf.Workers) != 1 || afterSelf.Workers[0].WorkerID != "worker-2" {
		t.Fatalf("after self-unregister workers = %+v, want only worker-2", afterSelf.Workers)
	}

	// 6. Admin evicts worker-2.
	evictRec := httptest.NewRecorder()
	evictReq := httptest.NewRequest(http.MethodDelete, "/admin/v1/workers/worker-2", nil)
	srv.writeAdminEvictRemoteWorker(evictRec, evictReq, "worker-2")
	expectStatus(t, evictRec, http.StatusNoContent)

	afterEvict := srv.adminRemoteWorkersSnapshot()
	if !afterEvict.Enabled || len(afterEvict.Workers) != 0 {
		t.Fatalf("after admin eviction workers = %+v, want empty", afterEvict.Workers)
	}

	// 7. Re-register worker-1 and verify TTL expiration pruning on admin list.
	t3 := baseTime.Add(15 * time.Second)
	nowUnix.Store(t3.Unix())
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", "worker-1", reg1Body, t3))
	expectStatus(t, rec, http.StatusOK)

	nowUnix.Store(t3.Add(31 * time.Second).Unix())
	afterExpiry := srv.adminRemoteWorkersSnapshot()
	if len(afterExpiry.Workers) != 0 {
		t.Fatalf("expired worker was not pruned: %+v", afterExpiry.Workers)
	}
}

func TestRemoteWorkersSecurityRejections(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)
	srv, signer := newRemoteWorkerTestServer(t, testWorkerSharedSecret, 30*time.Second, func() time.Time { return baseTime })
	handler := srv.Handler()

	wrongSigner, err := workerproto.NewSigner([]byte(strings.Repeat("x", 32)))
	if err != nil {
		t.Fatalf("wrongSigner: %v", err)
	}

	validRegBody, err := json.Marshal(workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        "worker-a",
		BaseURL:         "https://worker-a.lan:9443",
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendSoftware},
			MaxEncodeSlots:   2,
			MaxAnalysisSlots: 1,
		},
		RegisteredAt: baseTime,
	})
	if err != nil {
		t.Fatalf("marshal validRegBody: %v", err)
	}

	// Missing HMAC headers -> 401.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, nil, http.MethodPost, "/api/v1/workers/register", "worker-a", validRegBody, baseTime))
	expectAPIError(t, rec, http.StatusUnauthorized, "invalid_worker_signature", false)

	// Invalid HMAC (wrong secret) -> 401.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, wrongSigner, http.MethodPost, "/api/v1/workers/register", "worker-a", validRegBody, baseTime))
	expectAPIError(t, rec, http.StatusUnauthorized, "invalid_worker_signature", false)

	// Tampered body after signing -> 401.
	tamperedReq := signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", "worker-a", validRegBody, baseTime)
	tamperedBody := bytes.ReplaceAll(validRegBody, []byte("worker-a.lan"), []byte("evil-a.lan"))
	tamperedReq.Body = io.NopCloser(bytes.NewReader(tamperedBody))
	tamperedReq.ContentLength = int64(len(tamperedBody))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, tamperedReq)
	expectAPIError(t, rec, http.StatusUnauthorized, "invalid_worker_signature", false)

	// Expired timestamp (> 30s skew) -> 401.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", "worker-a", validRegBody, baseTime.Add(-31*time.Second)))
	expectAPIError(t, rec, http.StatusUnauthorized, "invalid_worker_signature", false)

	// Valid registration succeeds once, then exact replay and uppercase-hex replay are rejected with 401.
	firstReq := signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", "worker-a", validRegBody, baseTime)
	savedSig := firstReq.Header.Get(workerproto.HeaderSignature)
	savedTS := firstReq.Header.Get(workerproto.HeaderTimestamp)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, firstReq)
	expectStatus(t, rec, http.StatusOK)

	replayReq := httptest.NewRequest(http.MethodPost, "/api/v1/workers/register", bytes.NewReader(validRegBody))
	replayReq.Header.Set("Content-Type", "application/json")
	replayReq.Header.Set(workerproto.HeaderSignature, savedSig)
	replayReq.Header.Set(workerproto.HeaderTimestamp, savedTS)
	replayReq.Header.Set(workerproto.HeaderWorkerID, "worker-a")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, replayReq)
	expectAPIError(t, rec, http.StatusUnauthorized, "replayed_worker_signature", false)

	upperReplayReq := httptest.NewRequest(http.MethodPost, "/api/v1/workers/register", bytes.NewReader(validRegBody))
	upperReplayReq.Header.Set("Content-Type", "application/json")
	upperReplayReq.Header.Set(workerproto.HeaderSignature, strings.ToUpper(savedSig))
	upperReplayReq.Header.Set(workerproto.HeaderTimestamp, savedTS)
	upperReplayReq.Header.Set(workerproto.HeaderWorkerID, "worker-a")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, upperReplayReq)
	expectAPIError(t, rec, http.StatusUnauthorized, "replayed_worker_signature", false)

	// Mismatched workerID spoofing on register -> 403.
	spoofRegBody, err := json.Marshal(workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        "worker-b",
		BaseURL:         "https://worker-b.lan:9443",
		Capabilities: workerproto.HardwareCapabilities{
			Backends:       []string{workerproto.BackendSoftware},
			MaxEncodeSlots: 1,
		},
		RegisteredAt: baseTime,
	})
	if err != nil {
		t.Fatalf("marshal spoofRegBody: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", "worker-a", spoofRegBody, baseTime.Add(time.Second)))
	expectAPIError(t, rec, http.StatusForbidden, "worker_id_mismatch", false)

	// Mismatched workerID spoofing on heartbeat -> 403.
	spoofHBBody, err := json.Marshal(workerproto.WorkerHeartbeat{
		WorkerID:       "worker-b",
		ActiveEncode:   0,
		ActiveAnalysis: 0,
		LoadAverage:    0.1,
		Healthy:        true,
		ObservedAt:     baseTime,
	})
	if err != nil {
		t.Fatalf("marshal spoofHBBody: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/heartbeat", "worker-a", spoofHBBody, baseTime.Add(2*time.Second)))
	expectAPIError(t, rec, http.StatusForbidden, "worker_id_mismatch", false)

	// Mismatched workerID spoofing on DELETE /api/v1/workers/{workerId} -> 403.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodDelete, "/api/v1/workers/worker-b", "worker-a", nil, baseTime.Add(3*time.Second)))
	expectAPIError(t, rec, http.StatusForbidden, "worker_id_mismatch", false)

	// Heartbeat for unregistered worker -> 404.
	unknownHBBody, err := json.Marshal(workerproto.WorkerHeartbeat{
		WorkerID:       "worker-ghost",
		ActiveEncode:   0,
		ActiveAnalysis: 0,
		LoadAverage:    0.2,
		Healthy:        true,
		ObservedAt:     baseTime,
	})
	if err != nil {
		t.Fatalf("marshal unknownHBBody: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/heartbeat", "worker-ghost", unknownHBBody, baseTime.Add(4*time.Second)))
	expectAPIError(t, rec, http.StatusNotFound, "worker_not_found", false)

	// Oversized request body (> 64 KiB) -> 413.
	oversized := bytes.Repeat([]byte("a"), int(maxWorkerRequestBodyBytes)+1)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", "worker-a", oversized, baseTime.Add(5*time.Second)))
	expectAPIError(t, rec, http.StatusRequestEntityTooLarge, "payload_too_large", false)

	// Query string on worker route -> 400.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register?foo=1", "worker-a", validRegBody, baseTime.Add(6*time.Second)))
	expectAPIError(t, rec, http.StatusBadRequest, "invalid_query", false)

	// Invalid worker ID on admin eviction -> 400.
	evictRec := httptest.NewRecorder()
	evictReq := httptest.NewRequest(http.MethodDelete, "/admin/v1/workers/bad", nil)
	srv.writeAdminEvictRemoteWorker(evictRec, evictReq, "bad/worker")
	expectAPIError(t, evictRec, http.StatusBadRequest, "invalid_worker_id", false)

	// Unauthorized admin access -> 401.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/admin/v1/workers"},
		{http.MethodDelete, "/admin/v1/workers/worker-a"},
	} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		expectStatus(t, rec, http.StatusUnauthorized)
	}

	// Defensive BaseURL redaction strips userinfo, query, and fragment.
	if got := redactWorkerBaseURL("https://user:pass@worker.lan:9443/rpc?token=secret#frag"); got != "https://worker.lan:9443/rpc" {
		t.Fatalf("redactWorkerBaseURL = %q, want https://worker.lan:9443/rpc", got)
	}
}

func TestRemoteWorkersConcurrentAccessRace(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv, signer := newRemoteWorkerTestServer(t, testWorkerSharedSecret, 30*time.Second, func() time.Time { return baseTime })
	handler := srv.Handler()

	const workers = 12
	type workerPlan struct {
		id     string
		regReq *http.Request
		hbReq  *http.Request
		delReq *http.Request
	}
	plans := make([]workerPlan, 0, workers)
	for i := 0; i < workers; i++ {
		id := fmt.Sprintf("worker-%02d", i)
		regBody, err := json.Marshal(workerproto.WorkerRegistration{
			ProtocolVersion: workerproto.ProtocolVersion,
			WorkerID:        id,
			BaseURL:         fmt.Sprintf("https://worker-%02d.lan:9443", i),
			Capabilities: workerproto.HardwareCapabilities{
				Backends:         []string{workerproto.BackendSoftware},
				MaxEncodeSlots:   2,
				MaxAnalysisSlots: 1,
			},
			RegisteredAt: baseTime,
		})
		if err != nil {
			t.Fatalf("marshal reg %s: %v", id, err)
		}
		hbBody, err := json.Marshal(workerproto.WorkerHeartbeat{
			WorkerID:       id,
			ActiveEncode:   i % 2,
			ActiveAnalysis: 0,
			LoadAverage:    0.5,
			Healthy:        true,
			ObservedAt:     baseTime,
		})
		if err != nil {
			t.Fatalf("marshal hb %s: %v", id, err)
		}
		plans = append(plans, workerPlan{
			id:     id,
			regReq: signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", id, regBody, baseTime),
			hbReq:  signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/heartbeat", id, hbBody, baseTime.Add(time.Second)),
			delReq: signedWorkerRequest(t, signer, http.MethodDelete, "/api/v1/workers/"+id, id, nil, baseTime.Add(2*time.Second)),
		})
	}

	var wg sync.WaitGroup
	for _, p := range plans {
		p := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, p.regReq)
			if rec.Code != http.StatusOK {
				t.Errorf("register %s status = %d", p.id, rec.Code)
				return
			}

			rec = httptest.NewRecorder()
			handler.ServeHTTP(rec, p.hbReq)
			if rec.Code != http.StatusOK {
				t.Errorf("heartbeat %s status = %d", p.id, rec.Code)
			}

			_ = srv.adminRemoteWorkersSnapshot()
			_ = srv.renderOpenMetrics()

			rec = httptest.NewRecorder()
			handler.ServeHTTP(rec, p.delReq)
			if rec.Code != http.StatusNoContent {
				t.Errorf("unregister %s status = %d", p.id, rec.Code)
			}
		}()
	}
	wg.Wait()

	final := srv.adminRemoteWorkersSnapshot()
	if len(final.Workers) != 0 {
		t.Fatalf("remaining workers after concurrent lifecycle = %d, want 0", len(final.Workers))
	}
}

func TestHTTPAdminRemoteWorkersIntegration(t *testing.T) {
	f := newServerFixture(t)
	f.bootstrap(t)
	cookie, csrf := f.adminLogin(t)

	// Unauthenticated requests -> 401.
	expectStatus(t, f.request(t, http.MethodGet, "/admin/v1/workers", nil, nil), http.StatusUnauthorized)
	expectStatus(t, f.request(t, http.MethodDelete, "/admin/v1/workers/worker-1", nil, nil), http.StatusUnauthorized)

	// Emby credentials cannot access native admin worker endpoints.
	emby := f.embyLogin(t, "Administrator", "administrator-password")
	embyToken := stringValue(t, emby, "AccessToken")
	expectStatus(t, f.request(t, http.MethodGet, "/admin/v1/workers", nil, http.Header{"X-Emby-Token": {embyToken}}), http.StatusUnauthorized)

	// Disabled by default: admin list returns Enabled=false and empty Workers slice.
	disabledResp := f.request(t, http.MethodGet, "/admin/v1/workers", nil, nil, cookie)
	expectStatus(t, disabledResp, http.StatusOK)
	if got := disabledResp.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if !strings.Contains(disabledResp.Body.String(), `"Enabled":false`) || !strings.Contains(disabledResp.Body.String(), `"Workers":[]`) {
		t.Fatalf("unexpected disabled admin workers response: %s", disabledResp.Body.String())
	}

	// Enable remote workers on the server and register a worker via HMAC.
	rw, err := newRemoteWorkerRuntime(testWorkerSharedSecret)
	if err != nil {
		t.Fatalf("newRemoteWorkerRuntime: %v", err)
	}
	f.app.remoteWorkers = rw
	signer, err := workerproto.NewSigner([]byte(testWorkerSharedSecret))
	if err != nil {
		t.Fatalf("workerproto.NewSigner: %v", err)
	}
	now := time.Now().UTC()
	regBody, err := json.Marshal(workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        "worker-int-1",
		BaseURL:         "https://worker-int-1.lan:9443",
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendVAAPI},
			MaxEncodeSlots:   2,
			MaxAnalysisSlots: 1,
		},
		RegisteredAt: now,
	})
	if err != nil {
		t.Fatalf("marshal registration: %v", err)
	}
	regRec := httptest.NewRecorder()
	f.handler.ServeHTTP(regRec, signedWorkerRequest(t, signer, http.MethodPost, "/api/v1/workers/register", "worker-int-1", regBody, now))
	expectStatus(t, regRec, http.StatusOK)

	// Admin lists registered worker.
	listResp := f.request(t, http.MethodGet, "/admin/v1/workers", nil, nil, cookie)
	expectStatus(t, listResp, http.StatusOK)
	if strings.Contains(listResp.Body.String(), testWorkerSharedSecret) {
		t.Fatalf("admin workers list leaked shared secret")
	}
	var list adminRemoteWorkersResponse
	if err := json.Unmarshal(listResp.Body.Bytes(), &list); err != nil {
		t.Fatalf("unmarshal admin list: %v", err)
	}
	if !list.Enabled || len(list.Workers) != 1 || list.Workers[0].WorkerID != "worker-int-1" {
		t.Fatalf("admin list = %+v, want Enabled=true with worker-int-1", list)
	}

	// Admin evicts worker with CSRF + Origin headers.
	evictResp := f.request(t, http.MethodDelete, "/admin/v1/workers/worker-int-1", nil, http.Header{
		"Origin":       {f.cfg.PublicURL},
		"X-CSRF-Token": {csrf},
	}, cookie)
	expectStatus(t, evictResp, http.StatusNoContent)

	afterResp := f.request(t, http.MethodGet, "/admin/v1/workers", nil, nil, cookie)
	expectStatus(t, afterResp, http.StatusOK)
	var after adminRemoteWorkersResponse
	if err := json.Unmarshal(afterResp.Body.Bytes(), &after); err != nil {
		t.Fatalf("unmarshal after eviction: %v", err)
	}
	if len(after.Workers) != 0 {
		t.Fatalf("workers after eviction = %+v, want empty", after.Workers)
	}
}
