package obs

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestWrapObservabilityAndHelpers(t *testing.T) {
	if got := ParseTraceparentID("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("ParseTraceparentID = %q", got)
	}
	if got := ParseTraceparentID("00-00000000000000000000000000000000-00f067aa0ba902b7-01"); got != "" {
		t.Fatalf("expected empty for all-zero trace id, got %q", got)
	}
	if got := RedactQuery("ticket=abc&limit=10&token=xyz&X-Emby-Token=sec1&X-MediaBrowser-Token=sec2"); got != "ticket=[REDACTED]&limit=10&token=[REDACTED]&X-Emby-Token=[REDACTED]&X-MediaBrowser-Token=[REDACTED]" {
		t.Fatalf("RedactQuery = %q", got)
	}
	if got := ClassifyRouteGroup("/api/v1/items", "/other"); got != "/api/v1" {
		t.Fatalf("ClassifyRouteGroup = %q", got)
	}
	if !IsStreamingOrWebSocketPath("/media/v1/assets/1/stream") || IsStreamingOrWebSocketPath("/api/v1/home") {
		t.Fatal("unexpected IsStreamingOrWebSocketPath result")
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	metrics := NewHTTPMetrics()
	h := WrapObservability(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("ok"))
	}), logger, metrics, "/other", func(*http.Request) string { return "203.0.113.9" })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/items?token=secret&limit=5", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	snap := metrics.Snapshot()
	if len(snap.Requests) != 1 || snap.Requests[0].Count != 1 || snap.Requests[0].Status != "201" {
		t.Fatalf("unexpected request snapshot: %+v", snap.Requests)
	}
	if len(snap.Histograms) != 1 || snap.Histograms[0].Count != 1 {
		t.Fatalf("unexpected histogram snapshot: %+v", snap.Histograms)
	}
	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal log: %v", err)
	}
	if entry["remote_addr"] != "203.0.113.9" || entry["query"] != "token=[REDACTED]&limit=5" {
		t.Fatalf("unexpected log entry: %+v", entry)
	}
}

func TestExtractOrGenerateRequestIDConcurrencyAndFormat(t *testing.T) {
	const workers = 8
	const perWorker = 128

	results := make([][]string, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/home", nil)
			ids := make([]string, perWorker)
			for i := range perWorker {
				id := ExtractOrGenerateRequestID(req)
				if len(id) != 32 || !IsHexString(id) || isAllZeroHex(id) {
					t.Errorf("invalid generated request ID %q", id)
				}
				ids[i] = id
			}
			results[idx] = ids
		}(w)
	}
	wg.Wait()

	seen := make(map[string]struct{}, workers*perWorker)
	for _, ids := range results {
		for _, id := range ids {
			if _, dup := seen[id]; dup {
				t.Fatalf("duplicate generated request ID %q", id)
			}
			seen[id] = struct{}{}
		}
	}
}

func TestRedactQueryEdgeCasesAndZeroAllocClean(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"&", "&"},
		{"limit=10&offset=20&sort=title", "limit=10&offset=20&sort=title"},
		{"ticket=t1.secret_payload_1234567890", "ticket=[REDACTED]"},
		{"TICKET=abc&limit=5", "TICKET=[REDACTED]&limit=5"},
		{"api_key=k1&ApiKey=k2&x-plex-token=k3&X-Emby-Token=k4&X-MediaBrowser-Token=k5&token=k6&access_token=k7&password=k8",
			"api_key=[REDACTED]&ApiKey=[REDACTED]&x-plex-token=[REDACTED]&X-Emby-Token=[REDACTED]&X-MediaBrowser-Token=[REDACTED]&token=[REDACTED]&access_token=[REDACTED]&password=[REDACTED]"},
		{"&&ticket=abc&&limit=5&", "&&ticket=[REDACTED]&&limit=5&"},
		{"ticket&limit=10", "ticket=[REDACTED]&limit=10"},
		{"ticket=&limit=10", "ticket=[REDACTED]&limit=10"},
		{"%20ticket%20=abc&ok=1", "%20ticket%20=[REDACTED]&ok=1"},
		{"x%2Demby%2Dtoken=sec&ok=1", "x%2Demby%2Dtoken=[REDACTED]&ok=1"},
		{"+token+=sec&foo=bar", "+token+=[REDACTED]&foo=bar"},
		{"%ZZbad=1&limit=2", "%ZZbad=1&limit=2"},
		{"foo&bar=baz", "foo&bar=baz"},
	}
	for _, tc := range cases {
		if got := RedactQuery(tc.raw); got != tc.want {
			t.Errorf("RedactQuery(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	if allocs := testing.AllocsPerRun(100, func() {
		if got := RedactQuery("limit=50&offset=100&sort_by=added_at"); got != "limit=50&offset=100&sort_by=added_at" {
			t.Fatalf("unexpected %q", got)
		}
	}); allocs != 0 {
		t.Fatalf("RedactQuery(clean) allocs = %.1f, want 0", allocs)
	}
}

func TestIsStreamingOrWebSocketPathCasesAndZeroAlloc(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"", false},
		{"/", false},
		{"///", false},
		{"/api/v1/home", false},
		{"/api/v1/events", true},
		{"/API/V1/EVENTS/", true},
		{"/embywebsocket", true},
		{"/EmbyWebSocket/", true},
		{"/emby/embywebsocket", true},
		{"/socket", true},
		{"/EMBY/SOCKET///", true},
		{"/media/v1/assets/42/direct", true},
		{"/media/v1/assets/42/DIRECT/", true},
		{"/media/v1/assets/42/direct/file.mkv", true},
		{"/media/v1/assets/42/stream", true},
		{"/media/v1/assets/42/stream/master.m3u8", true},
		{"/media/v1/assets/42/download", true},
		{"/media/v1/assets/42/download/movie.mp4", true},
		{"/media/v1/assets/42/directx", false},
		{"/media/v1/assets/42/seg/0.m4s", false},
		{"/media/v1/assets/42/init.mp4", false},
		{"/emby/Videos/123/stream.mp4", true},
		{"/EMBY/VIDEOS/123/STREAM", true},
		{"/videos/123/stream.mkv", true},
		{"/emby/Audio/123/stream.flac", true},
		{"/audio/123/stream", true},
		{"/emby/Videos/123/original.mp4", false},
		{"/emby/Items/123/PlaybackInfo", false},
	}
	for _, tc := range cases {
		if got := IsStreamingOrWebSocketPath(tc.path); got != tc.want {
			t.Errorf("IsStreamingOrWebSocketPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	if allocs := testing.AllocsPerRun(100, func() {
		_ = IsStreamingOrWebSocketPath("/media/v1/assets/42/seg/123.m4s")
		_ = IsStreamingOrWebSocketPath("/EMBY/Videos/0000000000000001/Stream.mp4/")
	}); allocs != 0 {
		t.Fatalf("IsStreamingOrWebSocketPath allocs = %.1f, want 0", allocs)
	}
}

func TestHTTPMetricsObserveZeroAllocsAndMediaDebugLogging(t *testing.T) {
	metrics := NewHTTPMetrics()
	// Warm the key and histogram buckets.
	metrics.Observe("/media/v1", http.MethodGet, http.StatusOK, 5*time.Millisecond, true)
	metrics.Observe("/media/v1", http.MethodGet, http.StatusPartialContent, 2*time.Millisecond, false)

	if allocs := testing.AllocsPerRun(100, func() {
		metrics.Observe("/media/v1", http.MethodGet, http.StatusOK, 5*time.Millisecond, true)
		metrics.Observe("/media/v1", http.MethodGet, http.StatusPartialContent, 2*time.Millisecond, false)
	}); allocs != 0 {
		t.Fatalf("HTTPMetrics.Observe hot path allocs = %.1f, want 0", allocs)
	}

	// 200 and 206 /media/v1/ hits are suppressed at LevelInfo, logged at LevelDebug;
	// 404/500 /media/v1/ hits remain logged at LevelInfo.
	var infoBuf bytes.Buffer
	infoLogger := slog.New(slog.NewJSONHandler(&infoBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	hInfo := WrapObservability(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/v1/assets/1/seg/0.m4s":
			w.WriteHeader(http.StatusOK)
		case "/media/v1/assets/1/direct":
			w.WriteHeader(http.StatusPartialContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), infoLogger, metrics, "/other")

	hInfo.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/media/v1/assets/1/seg/0.m4s", nil))
	hInfo.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/media/v1/assets/1/direct", nil))
	if infoBuf.Len() != 0 {
		t.Fatalf("expected 200/206 /media/v1/ hits to log at Debug (not Info), got: %s", infoBuf.String())
	}

	hInfo.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/media/v1/blobs/missing", nil))
	if !bytes.Contains(infoBuf.Bytes(), []byte(`"status":404`)) {
		t.Fatalf("expected 404 /media/v1/ hit to log at Info, got: %s", infoBuf.String())
	}

	var debugBuf bytes.Buffer
	debugLogger := slog.New(slog.NewJSONHandler(&debugBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	hDebug := WrapObservability(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), debugLogger, metrics, "/other")
	hDebug.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/media/v1/assets/1/seg/0.m4s", nil))
	if !bytes.Contains(debugBuf.Bytes(), []byte(`"/media/v1/assets/1/seg/0.m4s"`)) {
		t.Fatalf("expected 200 /media/v1/ hit to log at Debug, got: %s", debugBuf.String())
	}
}

func BenchmarkExtractOrGenerateRequestID(b *testing.B) {
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/1/seg/0.m4s", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = ExtractOrGenerateRequestID(req)
	}
}

func BenchmarkIsStreamingOrWebSocketPath(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = IsStreamingOrWebSocketPath("/media/v1/assets/42/seg/120.m4s")
	}
}

func BenchmarkRedactQueryTicket(b *testing.B) {
	raw := "ticket=t1.eyJ1IjoxLCJhIjo0Mn0.aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&limit=50"
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = RedactQuery(raw)
	}
}

func BenchmarkRedactQueryClean(b *testing.B) {
	raw := "limit=50&offset=100&sort_by=added_at"
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = RedactQuery(raw)
	}
}
