package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/pg"
)

// withRequestID stores a correlation request ID in ctx.
func withRequestID(ctx context.Context, id string) context.Context {
	return reqid.WithContext(ctx, id)
}

// requestIDFromContext retrieves the correlation request ID stored by the
// observability middleware, or empty string if none is present.
func requestIDFromContext(ctx context.Context) string {
	return reqid.FromContext(ctx)
}

func extractOrGenerateRequestID(r *http.Request) string {
	if r != nil {
		if id := reqid.Sanitize(r.Header.Get(reqid.Header)); id != "" {
			return id
		}
		if tp := strings.TrimSpace(r.Header.Get("traceparent")); tp != "" {
			if traceID := parseTraceparentID(tp); traceID != "" {
				return traceID
			}
			if id := reqid.Sanitize(tp); id != "" {
				return id
			}
		}
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return strconv.FormatInt(time.Now().UTC().UnixNano(), 16)
}

// parseTraceparentID extracts the 32-hex trace-id from a valid W3C traceparent
// header ("00-<32hex>-<16hex>-<2hex>").
func parseTraceparentID(raw string) string {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) != 4 {
		return ""
	}
	ver, traceID, parentID, flags := parts[0], parts[1], parts[2], parts[3]
	if len(ver) != 2 || len(traceID) != 32 || len(parentID) != 16 || len(flags) != 2 {
		return ""
	}
	if !isLowerOrUpperHex(ver) || !isLowerOrUpperHex(traceID) || !isLowerOrUpperHex(parentID) || !isLowerOrUpperHex(flags) {
		return ""
	}
	if isAllZeroHex(traceID) || isAllZeroHex(parentID) {
		return ""
	}
	return strings.ToLower(traceID)
}

func isLowerOrUpperHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return len(s) > 0
}

func isAllZeroHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}

// redactQuery masks credential-bearing query parameters so access logs never
// leak signed tickets, API keys, or Plex tokens.
func redactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, "&")
	changed := false
	for i, part := range parts {
		if part == "" {
			continue
		}
		keyRaw, _, _ := strings.Cut(part, "=")
		key, err := url.QueryUnescape(keyRaw)
		if err != nil {
			key = keyRaw
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "ticket", "api_key", "apikey", "x-plex-token", "token", "access_token", "password":
			parts[i] = keyRaw + "=[REDACTED]"
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return strings.Join(parts, "&")
}

var httpDurationBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

type httpMetricKey struct {
	group  string
	method string
	status string
}

type groupHistogram struct {
	buckets [11]atomic.Uint64 // matches len(httpDurationBuckets)
	count   atomic.Uint64
	sumNS   atomic.Uint64
}

// httpMetrics collects lock-free OpenMetrics HTTP request counts and duration
// histograms with strictly bounded label cardinality.
type httpMetrics struct {
	requests   sync.Map // httpMetricKey -> *atomic.Uint64
	histograms sync.Map // string (group) -> *groupHistogram
}

func newHTTPMetrics() *httpMetrics {
	return &httpMetrics{}
}

func (m *httpMetrics) observe(group, method string, status int, dur time.Duration, recordHistogram bool) {
	if m == nil {
		return
	}
	key := httpMetricKey{
		group:  group,
		method: normalizeMetricMethod(method),
		status: normalizeMetricStatus(status),
	}
	if v, ok := m.requests.Load(key); ok {
		v.(*atomic.Uint64).Add(1)
	} else {
		actual, _ := m.requests.LoadOrStore(key, &atomic.Uint64{})
		actual.(*atomic.Uint64).Add(1)
	}

	if !recordHistogram {
		return
	}

	var hist *groupHistogram
	if v, ok := m.histograms.Load(group); ok {
		hist = v.(*groupHistogram)
	} else {
		actual, _ := m.histograms.LoadOrStore(group, &groupHistogram{})
		hist = actual.(*groupHistogram)
	}
	ns := dur.Nanoseconds()
	if ns < 0 {
		ns = 0
	}
	sec := float64(ns) / float64(time.Second)
	for i, bound := range httpDurationBuckets {
		if sec <= bound {
			hist.buckets[i].Add(1)
			break
		}
	}
	hist.count.Add(1)
	hist.sumNS.Add(uint64(ns))
}

// HTTPMetrics produces a point-in-time snapshot for OpenMetrics rendering.
func (m *httpMetrics) HTTPMetrics() adminapi.HTTPMetricsSnapshot {
	if m == nil {
		return adminapi.HTTPMetricsSnapshot{}
	}
	var snap adminapi.HTTPMetricsSnapshot
	m.requests.Range(func(k, v any) bool {
		mk := k.(httpMetricKey)
		cnt := v.(*atomic.Uint64).Load()
		snap.Requests = append(snap.Requests, adminapi.HTTPMetricCount{
			Group:  mk.group,
			Method: mk.method,
			Status: mk.status,
			Count:  cnt,
		})
		return true
	})
	m.histograms.Range(func(k, v any) bool {
		group := k.(string)
		h := v.(*groupHistogram)
		counts := make([]uint64, len(httpDurationBuckets))
		var cumulative uint64
		for i := range httpDurationBuckets {
			cumulative += h.buckets[i].Load()
			counts[i] = cumulative
		}
		total := h.count.Load()
		if total < cumulative {
			total = cumulative
		}
		sumSec := float64(h.sumNS.Load()) / float64(time.Second)
		snap.Histograms = append(snap.Histograms, adminapi.HTTPHistogramSnapshot{
			Group:        group,
			Buckets:      append([]float64(nil), httpDurationBuckets...),
			BucketCounts: counts,
			Count:        total,
			SumSeconds:   sumSec,
		})
		return true
	})
	return snap
}

func classifyRouteGroup(path, defaultGroup string) string {
	switch {
	case path == "/healthz":
		return "/healthz"
	case path == "/api/v1" || strings.HasPrefix(path, "/api/v1/"):
		return "/api/v1"
	case path == "/admin/v1" || strings.HasPrefix(path, "/admin/v1/"):
		return "/admin/v1"
	case path == "/media/v1" || strings.HasPrefix(path, "/media/v1/"):
		return "/media/v1"
	case strings.HasPrefix(path, "/internal/v1/"):
		return "/internal"
	case path == "/emby" || strings.HasPrefix(path, "/emby/"):
		return "/emby"
	case path == "/plex" || strings.HasPrefix(path, "/plex/"):
		return "/plex"
	default:
		if defaultGroup != "" {
			return defaultGroup
		}
		return "/other"
	}
}

func normalizeMetricMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	default:
		return "OTHER"
	}
}

func normalizeMetricStatus(status int) string {
	if status < 100 || status > 599 {
		return "000"
	}
	return strconv.Itoa(status)
}

// isStreamingOrWebSocketPath reports whether path belongs to a long-lived
// Direct Play media download or WebSocket upgrade that should be excluded from
// the API latency histogram (goby_http_request_duration_seconds).
func isStreamingOrWebSocketPath(path string) bool {
	lower := strings.ToLower(strings.TrimRight(path, "/"))
	if lower == "" {
		return false
	}
	switch lower {
	case "/embywebsocket", "/emby/embywebsocket", "/socket", "/emby/socket":
		return true
	}
	// /media/v1/assets/{assetId}/direct
	if rest, ok := strings.CutPrefix(lower, "/media/v1/assets/"); ok {
		if _, after, found := strings.Cut(rest, "/"); found {
			if after == "direct" || strings.HasPrefix(after, "direct/") {
				return true
			}
		}
	}
	// /emby/videos/{id}/stream*, /videos/{id}/stream*, /emby/audio/{id}/stream*, /audio/{id}/stream*
	embyPath := lower
	if trimmed, ok := strings.CutPrefix(embyPath, "/emby"); ok {
		embyPath = trimmed
	}
	for _, prefix := range []string{"/videos/", "/audio/"} {
		if rest, ok := strings.CutPrefix(embyPath, prefix); ok {
			if _, after, found := strings.Cut(rest, "/"); found {
				if strings.HasPrefix(after, "stream") {
					return true
				}
			}
		}
	}
	// /library/parts/{assetId}/file* or /library/parts/{assetId}/{partId}/file* (with optional /plex prefix)
	plexPath := lower
	if trimmed, ok := strings.CutPrefix(plexPath, "/plex"); ok {
		plexPath = trimmed
	}
	if rest, ok := strings.CutPrefix(plexPath, "/library/parts/"); ok {
		if idx := strings.LastIndexByte(rest, '/'); idx >= 0 {
			if strings.HasPrefix(rest[idx+1:], "file") {
				return true
			}
		}
	}
	return false
}

type writerOnly struct {
	io.Writer
}

type statusResponseWriter struct {
	w           http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
	hijacked    bool
}

func (rw *statusResponseWriter) Header() http.Header {
	return rw.w.Header()
}

func (rw *statusResponseWriter) WriteHeader(code int) {
	if rw.wroteHeader {
		return
	}
	rw.status = code
	rw.wroteHeader = true
	rw.w.WriteHeader(code)
}

func (rw *statusResponseWriter) Write(p []byte) (int, error) {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	n, err := rw.w.Write(p)
	rw.bytes += int64(n)
	return n, err
}

func (rw *statusResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	if rf, ok := rw.w.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(src)
		rw.bytes += n
		return n, err
	}
	return io.Copy(writerOnly{rw}, src)
}

func (rw *statusResponseWriter) Flush() {
	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (rw *statusResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := rw.w.(http.Hijacker); ok {
		conn, brw, err := h.Hijack()
		if err == nil {
			rw.hijacked = true
			if !rw.wroteHeader {
				rw.status = http.StatusSwitchingProtocols
				rw.wroteHeader = true
			}
		}
		return conn, brw, err
	}
	return nil, nil, http.ErrNotSupported
}

func (rw *statusResponseWriter) Unwrap() http.ResponseWriter {
	return rw.w
}

// wrapObservability attaches correlation request IDs, lock-free HTTP metrics,
// and structured JSON access logging to an HTTP listener handler.
func wrapObservability(next http.Handler, logger *slog.Logger, metrics *httpMetrics, defaultGroup string) http.Handler {
	if next == nil {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := extractOrGenerateRequestID(r)
		w.Header().Set(reqid.Header, reqID)

		rw := &statusResponseWriter{w: w, status: http.StatusOK}
		reqWithID := r.WithContext(reqid.WithContext(r.Context(), reqID))
		next.ServeHTTP(rw, reqWithID)

		dur := time.Since(start)
		group := classifyRouteGroup(r.URL.Path, defaultGroup)
		recordHistogram := !rw.hijacked && !isStreamingOrWebSocketPath(r.URL.Path)
		metrics.observe(group, r.Method, rw.status, dur, recordHistogram)

		if logger == nil {
			return
		}
		level := slog.LevelInfo
		if r.URL.Path == "/healthz" {
			switch {
			case rw.status >= 500:
				level = slog.LevelError
			case rw.status >= 400:
				level = slog.LevelWarn
			default:
				level = slog.LevelDebug
			}
		} else if rw.status >= 500 {
			level = slog.LevelError
		}
		if !logger.Enabled(reqWithID.Context(), level) {
			return
		}
		logger.LogAttrs(reqWithID.Context(), level, "http_access",
			slog.String("event", "http_access"),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.String("query", redactQuery(r.URL.RawQuery)),
			slog.Int("status", rw.status),
			slog.Int64("bytes", rw.bytes),
			slog.Float64("duration_ms", float64(dur.Microseconds())/1000.0),
			slog.String("request_id", reqID),
			slog.String("remote_addr", r.RemoteAddr),
		)
	})
}

type pgPoolStatsAdapter struct {
	pools *pg.Pools
}

func (a pgPoolStatsAdapter) PGPoolStats() []adminapi.PGPoolStatsSnapshot {
	if a.pools == nil {
		return nil
	}
	out := make([]adminapi.PGPoolStatsSnapshot, 0, 2)
	if a.pools.Foreground != nil {
		st := a.pools.Foreground.Stat()
		out = append(out, adminapi.PGPoolStatsSnapshot{
			Pool:          "foreground",
			AcquiredConns: st.AcquiredConns(),
			IdleConns:     st.IdleConns(),
			TotalConns:    st.TotalConns(),
			MaxConns:      st.MaxConns(),
		})
	}
	if a.pools.Background != nil {
		st := a.pools.Background.Stat()
		out = append(out, adminapi.PGPoolStatsSnapshot{
			Pool:          "background",
			AcquiredConns: st.AcquiredConns(),
			IdleConns:     st.IdleConns(),
			TotalConns:    st.TotalConns(),
			MaxConns:      st.MaxConns(),
		})
	}
	if a.pools.Direct != nil && a.pools.Direct != a.pools.Background && a.pools.Direct != a.pools.Foreground {
		st := a.pools.Direct.Stat()
		out = append(out, adminapi.PGPoolStatsSnapshot{
			Pool:          "direct",
			AcquiredConns: st.AcquiredConns(),
			IdleConns:     st.IdleConns(),
			TotalConns:    st.TotalConns(),
			MaxConns:      st.MaxConns(),
		})
	}
	return out
}

type indexBlobStatsAdapter struct {
	svc *mediaplane.Service
}

func (a indexBlobStatsAdapter) IndexBlobStats() adminapi.IndexBlobStatsSnapshot {
	if a.svc == nil {
		return adminapi.IndexBlobStatsSnapshot{}
	}
	st := a.svc.IndexStats()
	return adminapi.IndexBlobStatsSnapshot{
		Hits:    st.BlobHits,
		Misses:  st.BlobMisses,
		Corrupt: st.BlobCorrupt,
	}
}

type computeRouterStatsAdapter struct {
	router *computeRouter
}

func (a computeRouterStatsAdapter) ComputeRouterStats() adminapi.ComputeRouterStatsSnapshot {
	if a.router == nil {
		return adminapi.ComputeRouterStatsSnapshot{}
	}
	st := a.router.Stats()
	return adminapi.ComputeRouterStatsSnapshot{
		Forwarded: st.Forwarded,
		Failovers: st.Failovers,
		Local:     st.Local,
	}
}
