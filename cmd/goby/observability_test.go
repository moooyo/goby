package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/platform/obs"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestObservabilityRequestIDAndTraceparent(t *testing.T) {
	var seenCtxID string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCtxID = reqid.FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	metrics := obs.NewHTTPMetrics()
	h := obs.WrapObservability(inner, nil, metrics, "/other")

	// 1. Incoming X-Request-Id is preserved in response header and context.
	req1 := httptest.NewRequest(http.MethodGet, "/api/v1/home", nil)
	req1.Header.Set("X-Request-Id", "req-custom-42")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if got := rec1.Header().Get("X-Request-Id"); got != "req-custom-42" || seenCtxID != "req-custom-42" {
		t.Fatalf("X-Request-Id mismatch: header=%q ctx=%q", got, seenCtxID)
	}

	// 2. Valid W3C traceparent extracts 32-hex trace-id when X-Request-Id is absent.
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/home", nil)
	req2.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if got := rec2.Header().Get("X-Request-Id"); got != "4bf92f3577b34da6a3ce929d0e0e4736" || seenCtxID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("traceparent extraction mismatch: header=%q ctx=%q", got, seenCtxID)
	}

	// 3. Control chars in X-Request-Id are rejected and replaced with a generated hex ID.
	req3 := httptest.NewRequest(http.MethodGet, "/api/v1/home", nil)
	req3.Header.Set("X-Request-Id", "bad\r\ninjected")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	genID := rec3.Header().Get("X-Request-Id")
	if len(genID) != 32 || !obs.IsHexString(genID) || seenCtxID != genID {
		t.Fatalf("expected generated 32-hex ID, got header=%q ctx=%q", genID, seenCtxID)
	}
}

func TestObservabilityStructuredAccessLogRedactionAndHealthzSuppression(t *testing.T) {
	var logBuf bytes.Buffer
	infoLogger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	metrics := obs.NewHTTPMetrics()

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && r.URL.Query().Get("fail") == "1" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("down"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello"))
	})
	h := obs.WrapObservability(inner, infoLogger, metrics, "/other")

	// 1. /healthz 200 OK must NOT emit noisy access log at info level.
	recHealth := httptest.NewRecorder()
	h.ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if logBuf.Len() != 0 {
		t.Fatalf("expected no /healthz log at info level, got: %s", logBuf.String())
	}

	// 2. /healthz 503 error IS logged even at info level.
	recHealthErr := httptest.NewRecorder()
	h.ServeHTTP(recHealthErr, httptest.NewRequest(http.MethodGet, "/healthz?fail=1", nil))
	if !strings.Contains(logBuf.String(), `"event":"http_access"`) || !strings.Contains(logBuf.String(), `"status":503`) {
		t.Fatalf("expected /healthz 503 to be logged, got: %s", logBuf.String())
	}
	logBuf.Reset()

	// 3. Sensitive query params (ticket, api_key, ApiKey, X-Plex-Token, token) are redacted to [REDACTED].
	req := httptest.NewRequest(http.MethodGet, "/media/v1/blobs/abc?ticket=secret1&api_key=secret2&ApiKey=secret5&X-Plex-Token=secret3&token=secret4&limit=25", nil)
	req.RemoteAddr = "10.0.0.5:54321"
	req.Header.Set("X-Request-Id", "req-redact-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal access log JSON: %v (raw=%s)", err, logBuf.String())
	}
	if entry["event"] != "http_access" || entry["method"] != "GET" || entry["path"] != "/media/v1/blobs/abc" {
		t.Fatalf("unexpected access log fields: %+v", entry)
	}
	if entry["status"] != float64(200) || entry["bytes"] != float64(5) || entry["request_id"] != "req-redact-1" || entry["remote_addr"] != "10.0.0.5:54321" {
		t.Fatalf("unexpected access log metrics/metadata: %+v", entry)
	}
	q, _ := entry["query"].(string)
	for _, secret := range []string{"secret1", "secret2", "secret3", "secret4", "secret5"} {
		if strings.Contains(q, secret) {
			t.Fatalf("access log leaked secret %q in query %q", secret, q)
		}
	}
	wantQuery := "ticket=[REDACTED]&api_key=[REDACTED]&ApiKey=[REDACTED]&X-Plex-Token=[REDACTED]&token=[REDACTED]&limit=25"
	if q != wantQuery {
		t.Fatalf("redacted query = %q, want %q", q, wantQuery)
	}

	// 4. At debug level, /healthz 200 OK IS logged.
	var debugBuf bytes.Buffer
	debugLogger := slog.New(slog.NewJSONHandler(&debugBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	hDebug := obs.WrapObservability(inner, debugLogger, metrics, "/other")
	hDebug.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if !strings.Contains(debugBuf.String(), `"/healthz"`) {
		t.Fatalf("expected /healthz logged at debug level, got: %s", debugBuf.String())
	}
}

func TestObservabilityHTTPMetricsConcurrencyAndGrouping(t *testing.T) {
	metrics := obs.NewHTTPMetrics()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("x"))
	})
	h := obs.WrapObservability(inner, nil, metrics, "/emby")

	paths := []string{
		"/api/v1/items/1",
		"/api/v1/items/2",
		"/admin/v1/users",
		"/media/v1/blobs/deadbeef",
		"/healthz",
		"/System/Info", // falls through to defaultGroup=/emby
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, p := range paths {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			}
		}()
	}
	wg.Wait()

	snap := metrics.Snapshot()
	byGroup := map[string]uint64{}
	for _, c := range snap.Requests {
		byGroup[c.Group] += c.Count
	}
	if byGroup["/api/v1"] != 16 || byGroup["/admin/v1"] != 8 || byGroup["/media/v1"] != 8 || byGroup["/healthz"] != 8 || byGroup["/emby"] != 8 {
		t.Fatalf("unexpected grouped HTTP request counts: %+v", byGroup)
	}
	for _, hist := range snap.Histograms {
		if hist.Count == 0 {
			t.Errorf("histogram for %s has count=0", hist.Group)
		}
		var prev uint64
		for _, bc := range hist.BucketCounts {
			if bc < prev || bc > hist.Count {
				t.Errorf("non-monotonic bucket counts for %s: %v (total=%d)", hist.Group, hist.BucketCounts, hist.Count)
			}
			prev = bc
		}
	}
}

type nodeTestLibAdmin struct {
	mu   sync.Mutex
	pool *pgxpool.Pool
	libs map[int64]adminapi.LibrarySummary
}

func (a *nodeTestLibAdmin) ListLibraries(_ context.Context) ([]adminapi.LibrarySummary, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]adminapi.LibrarySummary, 0, len(a.libs))
	for _, l := range a.libs {
		out = append(out, l)
	}
	return out, nil
}

func (a *nodeTestLibAdmin) CreateLibrary(_ context.Context, input adminapi.CreateLibraryInput) (adminapi.LibrarySummary, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := int64(len(a.libs) + 1)
	lib := adminapi.LibrarySummary{ID: id, Name: input.Name, Kind: input.Kind, StorageURI: input.StorageURI, DefaultOrderingScheme: "aired"}
	a.libs[id] = lib
	return lib, nil
}

func (a *nodeTestLibAdmin) UpdateLibrary(_ context.Context, libraryID int64, input adminapi.UpdateLibraryInput) (adminapi.LibrarySummary, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	lib, ok := a.libs[libraryID]
	if !ok {
		return adminapi.LibrarySummary{}, adminapi.ErrLibraryNotFound
	}
	if input.Name != nil {
		lib.Name = *input.Name
	}
	if input.DefaultOrderingScheme != nil {
		lib.DefaultOrderingScheme = *input.DefaultOrderingScheme
	}
	a.libs[libraryID] = lib
	return lib, nil
}

func (a *nodeTestLibAdmin) DeleteLibrary(ctx context.Context, libraryID int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.libs[libraryID]; !ok {
		return adminapi.ErrLibraryNotFound
	}
	if a.pool != nil {
		if _, err := a.pool.Exec(ctx, `UPDATE libraries SET deleted_at = now() WHERE id = $1`, libraryID); err != nil {
			return err
		}
	}
	delete(a.libs, libraryID)
	return nil
}

func TestNodeMetricsScrapeTokenStopPlaybackAndDeleteLibrary(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 10, "Movies", "movie", "/media/movies")
	pgtest.SeedItem(t, pool, 1001, 10, "movie", "Arrival")

	libAdmin := &nodeTestLibAdmin{
		pool: pool,
		libs: map[int64]adminapi.LibrarySummary{
			10: {ID: 10, Name: "Movies", Kind: "movie", StorageURI: "/media/movies", DefaultOrderingScheme: "aired"},
		},
	}

	catRepo := catalog.NewPGRepository(pool)

	node, err := NewNode(Config{
		NodeID:       "node-obs-1",
		LogLevel:     "info",
		MetricsToken: "prometheus-static-token-xyz",
		TicketSecret: strings.Repeat("m", 32),
	}, Dependencies{
		IdentityRepo:   identity.NewPGRepository(pool),
		PlaystateStore: playstate.NewPGStore(pool),
		CatalogRepo:    catRepo,
		LibraryAdmin:   libAdmin,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(ctx) }()

	// Warm library cache + DetailCache for library 10 and seed an active playback stream for session 777.
	allAccess := catalog.UserAccess{UserID: 1, AllLibraries: true}
	if libs, err := node.Catalog().ListLibraries(ctx, allAccess); err != nil || len(libs) != 1 {
		t.Fatalf("expected 1 cached library before delete, got len=%d err=%v", len(libs), err)
	}
	if _, err := node.Catalog().GetDetail(ctx, allAccess, 1001); err != nil {
		t.Fatalf("warm GetDetail(1001): %v", err)
	}
	if _, err := node.Playstate().AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
		PlaybackID: 777, AuthSessionID: 777, UserID: 1, ItemID: 1001, AssetID: 1, Tier: "direct_play", PositionMS: 1000, Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("AdmitPlayback 777: %v", err)
	}

	_, err = node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	adminTok, _, err := node.Identity().Authenticate(ctx, "admin", "admin-password", "AdminUI", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	srv := httptest.NewServer(node.Handler())
	defer srv.Close()

	// 1. Hit /healthz and verify X-Request-Id header is returned.
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz: resp=%v err=%v", resp, err)
	}
	if resp.Header.Get("X-Request-Id") == "" {
		t.Fatal("expected X-Request-Id header on /healthz response")
	}
	_ = resp.Body.Close()

	// 2. Scrape /admin/v1/metrics with static GOBY_METRICS_TOKEN (no user session needed).
	reqMetrics, _ := http.NewRequest(http.MethodGet, srv.URL+"/admin/v1/metrics", nil)
	reqMetrics.Header.Set("Authorization", "Bearer prometheus-static-token-xyz")
	respM, err := http.DefaultClient.Do(reqMetrics)
	if err != nil || respM.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/v1/metrics with static token: resp=%v err=%v", respM, err)
	}
	bodyM, _ := io.ReadAll(respM.Body)
	_ = respM.Body.Close()
	if !strings.Contains(string(bodyM), `goby_http_requests_total{group="/healthz",method="GET",status="200"} 1`) {
		t.Fatalf("expected /healthz counter in OpenMetrics output:\n%s", string(bodyM))
	}
	if !strings.Contains(string(bodyM), `goby_http_request_duration_seconds_bucket{group="/healthz"`) {
		t.Fatalf("expected /healthz histogram in OpenMetrics output:\n%s", string(bodyM))
	}

	// 3. Stop active playback session via admin API.
	reqStop, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/v1/playback/active/777/stop", nil)
	reqStop.Header.Set("Authorization", "Bearer "+adminTok)
	respStop, err := http.DefaultClient.Do(reqStop)
	if err != nil || respStop.StatusCode != http.StatusNoContent {
		t.Fatalf("POST stop playback: resp=%v err=%v", respStop, err)
	}
	_ = respStop.Body.Close()
	if len(node.Playstate().ActiveStreams(time.Now().UTC())) != 0 {
		t.Fatal("expected active stream 777 cleared after admin stop")
	}

	// 4. Delete library via admin API and verify cached library view & DetailCache are evicted immediately.
	if node.Catalog().Stats().DetailCacheBytes == 0 {
		t.Fatal("expected non-zero DetailCacheBytes before library delete")
	}
	reqDel, _ := http.NewRequest(http.MethodDelete, srv.URL+"/admin/v1/libraries/10", nil)
	reqDel.Header.Set("Authorization", "Bearer "+adminTok)
	respDel, err := http.DefaultClient.Do(reqDel)
	if err != nil || respDel.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE library 10: resp=%v err=%v", respDel, err)
	}
	_ = respDel.Body.Close()
	if libs, err := node.Catalog().ListLibraries(ctx, allAccess); err != nil || len(libs) != 0 {
		t.Fatalf("expected 0 cached libraries after library delete, got len=%d err=%v", len(libs), err)
	}
	if node.Catalog().Stats().DetailCacheBytes != 0 {
		t.Fatalf("expected DetailCacheBytes=0 after library delete, got %d", node.Catalog().Stats().DetailCacheBytes)
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestObservabilityExcludesStreamingAndHijackedWSFromHistogram(t *testing.T) {
	var logBuf syncLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	metrics := obs.NewHTTPMetrics()

	var (
		seenMu    sync.Mutex
		seenReqID string
	)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMu.Lock()
		seenReqID = reqid.FromContext(r.Context())
		seenMu.Unlock()
		if r.URL.Path == "/embywebsocket" || r.URL.Path == "/custom-hijack" {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, brw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = brw.Flush()
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("payload"))
	})

	h := obs.WrapObservability(inner, logger, metrics, "/emby")

	// 1. Direct Play / streaming paths must increment request counters but NOT populate duration histograms.
	streamingPaths := []string{
		"/media/v1/assets/42/direct",
		"/emby/videos/123/stream.mkv",
		"/emby/Videos/123/stream",
		"/emby/audio/456/stream.flac",
		"/socket",
	}
	for _, p := range streamingPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set(reqid.Header, "trace-stream-1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		seenMu.Lock()
		gotID := seenReqID
		seenMu.Unlock()
		if gotID != "trace-stream-1" {
			t.Fatalf("path %s: reqid.FromContext = %q, want trace-stream-1", p, gotID)
		}
	}

	snap := metrics.Snapshot()
	if len(snap.Histograms) != 0 {
		t.Fatalf("expected 0 API duration histograms for streaming routes, got %+v", snap.Histograms)
	}
	var totalStreamReqs uint64
	for _, c := range snap.Requests {
		totalStreamReqs += c.Count
	}
	if totalStreamReqs != uint64(len(streamingPaths)) {
		t.Fatalf("streaming request counter = %d, want %d", totalStreamReqs, len(streamingPaths))
	}

	// 2. Real hijacked WebSocket connection over TCP must log status 101 (not 200) and skip duration histogram.
	logBuf.Reset()
	srv := httptest.NewServer(h)
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	for _, wsPath := range []string{"/embywebsocket", "/custom-hijack"} {
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial %s: %v", addr, err)
		}
		key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
		reqStr := "GET " + wsPath + " HTTP/1.1\r\n" +
			"Host: " + addr + "\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" +
			"Sec-WebSocket-Key: " + key + "\r\n" +
			"Sec-WebSocket-Version: 13\r\n" +
			"X-Request-Id: ws-trace-99\r\n\r\n"
		if _, err := conn.Write([]byte(reqStr)); err != nil {
			_ = conn.Close()
			t.Fatalf("write upgrade %s: %v", wsPath, err)
		}
		br := bufio.NewReader(conn)
		statusLine, err := br.ReadString('\n')
		_ = conn.Close()
		if err != nil || !strings.Contains(statusLine, "101") {
			t.Fatalf("wsPath=%s statusLine=%q err=%v", wsPath, statusLine, err)
		}
	}

	// Wait briefly for server handler goroutines to flush access logs.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		lines := strings.Split(strings.TrimSpace(logBuf.String()), "\n")
		if len(lines) >= 2 && lines[0] != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	lines := strings.Split(strings.TrimSpace(logBuf.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected 2 hijacked access logs, got %d: %s", len(lines), logBuf.String())
	}
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		if entry["status"] != float64(http.StatusSwitchingProtocols) {
			t.Fatalf("hijacked WS logged status=%v, want 101 (line=%s)", entry["status"], line)
		}
		if entry["request_id"] != "ws-trace-99" {
			t.Fatalf("hijacked WS logged request_id=%v, want ws-trace-99", entry["request_id"])
		}
	}

	snapAfterWS := metrics.Snapshot()
	if len(snapAfterWS.Histograms) != 0 {
		t.Fatalf("hijacked WebSocket polluted API duration histograms: %+v", snapAfterWS.Histograms)
	}
	found101 := false
	for _, c := range snapAfterWS.Requests {
		if c.Status == "101" && c.Count == 2 {
			found101 = true
		}
	}
	if !found101 {
		t.Fatalf("expected status=101 count=2 in HTTP request counters, got %+v", snapAfterWS.Requests)
	}

	// 3. Regular API calls still record into API duration histograms.
	apiRec := httptest.NewRecorder()
	h.ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, "/api/v1/items/1", nil))
	snapAPI := metrics.Snapshot()
	if len(snapAPI.Histograms) != 1 || snapAPI.Histograms[0].Group != "/api/v1" || snapAPI.Histograms[0].Count != 1 {
		t.Fatalf("expected /api/v1 histogram count=1, got %+v", snapAPI.Histograms)
	}
}

func TestObservabilityStreamingPathExclusions(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/media/v1/assets/1/stream", true},
		{"/media/v1/assets/1/stream/", true},
		{"/media/v1/assets/1/download", true},
		{"/media/v1/assets/1/direct", true},
		{"/api/v1/events", true},
		{"/api/v1/events/", true},
		{"/api/v1/home", false},
		{"/media/v1/assets/1/remux/seg/0.m4s", false},
		{"/media/v1/assets/1/transcode/p0/seg/0.m4s", false},
		{"/media/v1/assets/1/streaming", false},
	}
	for _, tc := range cases {
		if got := obs.IsStreamingOrWebSocketPath(tc.path); got != tc.want {
			t.Errorf("obs.IsStreamingOrWebSocketPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestObservabilityRecordsMetricsAndLogOnErrAbortHandler(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	metrics := obs.NewHTTPMetrics()

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial-segment"))
		panic(http.ErrAbortHandler)
	})
	h := obs.WrapObservability(inner, logger, metrics, "/other")

	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/42/transcode/p0/seg/0.m4s", nil)
	req.RemoteAddr = "10.0.0.9:12345"
	req.Header.Set("X-Request-Id", "req-abort-1")
	rec := httptest.NewRecorder()

	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		h.ServeHTTP(rec, req)
	}()

	if recovered != http.ErrAbortHandler {
		t.Fatalf("expected re-panic http.ErrAbortHandler, got %v", recovered)
	}

	snap := metrics.Snapshot()
	foundReq := false
	for _, c := range snap.Requests {
		if c.Group == "/media/v1" && c.Method == http.MethodGet && c.Status == "200" && c.Count == 1 {
			foundReq = true
		}
	}
	if !foundReq {
		t.Fatalf("expected aborted request recorded in HTTP counters, got %+v", snap.Requests)
	}
	if len(snap.Histograms) != 1 || snap.Histograms[0].Group != "/media/v1" || snap.Histograms[0].Count != 1 {
		t.Fatalf("expected aborted segment request recorded in histogram, got %+v", snap.Histograms)
	}

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal access log JSON: %v (raw=%s)", err, logBuf.String())
	}
	if entry["event"] != "http_access" || entry["level"] != "WARN" || entry["aborted"] != true {
		t.Fatalf("expected WARN http_access log with aborted=true, got: %+v", entry)
	}
	if entry["status"] != float64(200) || entry["bytes"] != float64(len("partial-segment")) || entry["request_id"] != "req-abort-1" {
		t.Fatalf("unexpected aborted log metadata: %+v", entry)
	}
}

func TestObservabilityProxyAwareClientIP(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	metrics := obs.NewHTTPMetrics()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	resolver := identity.NewTrustedProxyIPResolver([]string{"127.0.0.1/32", "10.0.0.0/8"})
	h := obs.WrapObservability(inner, logger, metrics, "/other", resolver)

	// 1. Trusted proxy hop resolves X-Forwarded-For client IP.
	reqTrusted := httptest.NewRequest(http.MethodGet, "/api/v1/home", nil)
	reqTrusted.RemoteAddr = "127.0.0.1:50000"
	reqTrusted.Header.Set("X-Forwarded-For", "203.0.113.42, 10.0.0.2")
	h.ServeHTTP(httptest.NewRecorder(), reqTrusted)

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal trusted log: %v", err)
	}
	if entry["remote_addr"] != "203.0.113.42" {
		t.Fatalf("trusted proxy remote_addr = %v, want 203.0.113.42", entry["remote_addr"])
	}

	// 2. Untrusted direct peer ignores spoofed X-Forwarded-For.
	logBuf.Reset()
	reqUntrusted := httptest.NewRequest(http.MethodGet, "/api/v1/home", nil)
	reqUntrusted.RemoteAddr = "198.51.100.7:50001"
	reqUntrusted.Header.Set("X-Forwarded-For", "1.2.3.4")
	h.ServeHTTP(httptest.NewRecorder(), reqUntrusted)

	entry = nil
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal untrusted log: %v", err)
	}
	if entry["remote_addr"] != "198.51.100.7" {
		t.Fatalf("untrusted peer remote_addr = %v, want 198.51.100.7", entry["remote_addr"])
	}
}

func TestPprofAuthenticationAndNodeMount(t *testing.T) {
	ctx := context.Background()
	node, err := NewNode(Config{
		NodeID:       "node-pprof-1",
		LogLevel:     "info",
		MetricsToken: "pprof-metrics-token-123",
		TicketSecret: strings.Repeat("p", 32),
	}, Dependencies{
		IdentityRepo: identity.NewPGRepository(pgtest.Open(t)),
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(ctx) }()

	if _, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	if _, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "viewer",
		Password: "viewer-password",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser viewer: %v", err)
	}
	adminTok, _, err := node.Identity().Authenticate(ctx, "admin", "admin-password", "AdminUI", "adm-pprof", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate admin: %v", err)
	}
	viewerTok, _, err := node.Identity().Authenticate(ctx, "viewer", "viewer-password", "Web", "usr-pprof", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate viewer: %v", err)
	}

	doPprof := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		node.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Unauthenticated and invalid tokens -> 401 Unauthorized.
	for _, p := range []string{"/admin/v1/debug/pprof/", "/admin/v1/debug/pprof", "/admin/v1/debug/pprof/heap", "/admin/v1/debug/pprof/cmdline"} {
		if rec := doPprof(p, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s unauthenticated status=%d, want 401", p, rec.Code)
		}
		if rec := doPprof(p, "wrong-token"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s wrong token status=%d, want 401", p, rec.Code)
		}
	}

	// 2. Non-admin user -> 403 Forbidden.
	for _, p := range []string{"/admin/v1/debug/pprof/", "/admin/v1/debug/pprof/heap", "/admin/v1/debug/pprof/goroutine?debug=1"} {
		if rec := doPprof(p, viewerTok); rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s viewer status=%d, want 403", p, rec.Code)
		}
	}

	// 3. Admin bearer token -> 200 OK across index and named profiles.
	for _, p := range []string{
		"/admin/v1/debug/pprof/",
		"/admin/v1/debug/pprof",
		"/admin/v1/debug/pprof/cmdline",
		"/admin/v1/debug/pprof/heap",
		"/admin/v1/debug/pprof/goroutine?debug=1",
		"/admin/v1/debug/pprof/allocs",
	} {
		rec := doPprof(p, adminTok)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s with admin token status=%d body=%s", p, rec.Code, rec.Body.String())
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("GET %s with admin token returned empty body", p)
		}
	}

	// 4. Static GOBY_METRICS_TOKEN -> 401 Unauthorized (Decision D4-A: pprof is admin Bearer-only).
	rec := doPprof("/admin/v1/debug/pprof/", "pprof-metrics-token-123")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /admin/v1/debug/pprof/ with metrics token status=%d want 401 body=%s", rec.Code, rec.Body.String())
	}
	recHeap := doPprof("/admin/v1/debug/pprof/heap", "pprof-metrics-token-123")
	if recHeap.Code != http.StatusUnauthorized {
		t.Fatalf("GET /admin/v1/debug/pprof/heap with metrics token status=%d want 401", recHeap.Code)
	}

	// 5. Cookie-only admin auth -> 403 Forbidden (blocks cross-site top-level GET DoS).
	cookieReq := httptest.NewRequest(http.MethodGet, "/admin/v1/debug/pprof/heap", nil)
	cookieReq.AddCookie(&http.Cookie{Name: "goby_session", Value: adminTok})
	cookieRec := httptest.NewRecorder()
	node.Handler().ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusForbidden {
		t.Fatalf("GET /admin/v1/debug/pprof/heap with cookie auth status=%d want 403 body=%s", cookieRec.Code, cookieRec.Body.String())
	}

	// 6. Excessive seconds (>60) -> 400 Bad Request.
	secRec := doPprof("/admin/v1/debug/pprof/profile?seconds=61", adminTok)
	if secRec.Code != http.StatusBadRequest {
		t.Fatalf("GET /admin/v1/debug/pprof/profile?seconds=61 status=%d want 400 body=%s", secRec.Code, secRec.Body.String())
	}
}

func TestNodeExtendedOpenMetricsAndEpochResetCounter(t *testing.T) {
	ctx := context.Background()

	jobQueue := jobs.NewPGQueue(pgtest.Open(t))
	if _, _, err := jobQueue.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindLibraryScan,
		ResourceKey: "library:1",
	}); err != nil {
		t.Fatalf("Enqueue queued job: %v", err)
	}

	node, err := NewNode(Config{
		NodeID:       "node-ext-1",
		LogLevel:     "info",
		MetricsToken: "ext-node-scrape-token",
		TicketSecret: strings.Repeat("e", 32),
	}, Dependencies{
		JobQueue: jobQueue,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(ctx) }()

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/metrics", nil)
	req.Header.Set("Authorization", "Bearer ext-node-scrape-token")
	rec := httptest.NewRecorder()
	node.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/v1/metrics status=%d body=%s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	for _, want := range []string{
		"goby_segcache_spill_bytes 0\n",
		"goby_search_ready 0\n",
		"goby_search_last_seq 0\n",
		"goby_search_restarts_total 0\n",
		"goby_jobs_queued 1\n",
		"goby_jobs_running 0\n",
		"goby_jobs_failed 0\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("node metrics output missing %q:\n%s", want, body)
		}
	}
}
