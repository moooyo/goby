package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
)

func TestObservabilityRequestIDAndTraceparent(t *testing.T) {
	var seenCtxID string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCtxID = requestIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	metrics := newHTTPMetrics()
	h := wrapObservability(inner, nil, metrics, "/other")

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
	if len(genID) != 32 || !isLowerOrUpperHex(genID) || seenCtxID != genID {
		t.Fatalf("expected generated 32-hex ID, got header=%q ctx=%q", genID, seenCtxID)
	}
}

func TestObservabilityStructuredAccessLogRedactionAndHealthzSuppression(t *testing.T) {
	var logBuf bytes.Buffer
	infoLogger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	metrics := newHTTPMetrics()

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && r.URL.Query().Get("fail") == "1" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("down"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello"))
	})
	h := wrapObservability(inner, infoLogger, metrics, "/other")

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
	hDebug := wrapObservability(inner, debugLogger, metrics, "/other")
	hDebug.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if !strings.Contains(debugBuf.String(), `"/healthz"`) {
		t.Fatalf("expected /healthz logged at debug level, got: %s", debugBuf.String())
	}
}

func TestObservabilityHTTPMetricsConcurrencyAndGrouping(t *testing.T) {
	metrics := newHTTPMetrics()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("x"))
	})
	h := wrapObservability(inner, nil, metrics, "/emby")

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

	snap := metrics.HTTPMetrics()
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

func (a *nodeTestLibAdmin) DeleteLibrary(_ context.Context, libraryID int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.libs[libraryID]; !ok {
		return adminapi.ErrLibraryNotFound
	}
	delete(a.libs, libraryID)
	return nil
}

func TestNodeMetricsScrapeTokenStopPlaybackAndDeleteLibrary(t *testing.T) {
	ctx := context.Background()
	libAdmin := &nodeTestLibAdmin{
		libs: map[int64]adminapi.LibrarySummary{
			10: {ID: 10, Name: "Movies", Kind: "movie", StorageURI: "/media/movies", DefaultOrderingScheme: "aired"},
		},
	}

	node, err := NewNode(Config{
		NodeID:       "node-obs-1",
		LogLevel:     "info",
		MetricsToken: "prometheus-static-token-xyz",
		TicketSecret: strings.Repeat("m", 32),
	}, Dependencies{
		LibraryAdmin: libAdmin,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(ctx) }()

	// Seed a catalog shard for library 10 and an active playback stream for session 777.
	node.Catalog().Index().ReplaceLibrary(catalog.LibraryShardData{
		Library: catalog.LibraryView{ID: 10, Name: "Movies", Kind: "movie"},
		Items:   []catalog.ItemSummary{{ID: 1001, LibraryID: 10, Kind: catalog.KindMovie, Title: "Arrival", SortTitle: "arrival"}},
	})
	node.Playstate().ReportHeartbeat(ctx, playstate.ActiveStream{
		SessionID: 777, UserID: 1, ItemID: 1001, AssetID: 1, Tier: "direct_play", PositionMS: 1000,
	}, time.Now().UTC())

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

	// 4. Delete library via admin API and verify CQRS catalog shard is evicted immediately.
	if node.Catalog().Stats().LoadedShards != 1 {
		t.Fatalf("expected 1 loaded shard before delete, got %d", node.Catalog().Stats().LoadedShards)
	}
	reqDel, _ := http.NewRequest(http.MethodDelete, srv.URL+"/admin/v1/libraries/10", nil)
	reqDel.Header.Set("Authorization", "Bearer "+adminTok)
	respDel, err := http.DefaultClient.Do(reqDel)
	if err != nil || respDel.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE library 10: resp=%v err=%v", respDel, err)
	}
	_ = respDel.Body.Close()
	if node.Catalog().Stats().LoadedShards != 0 {
		t.Fatalf("expected 0 loaded shards after library delete, got %d", node.Catalog().Stats().LoadedShards)
	}
}
