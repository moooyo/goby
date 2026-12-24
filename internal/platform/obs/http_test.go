package obs

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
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
