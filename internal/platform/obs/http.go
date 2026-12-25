package obs

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/reqid"
)

const hexDigits = "0123456789abcdef"

var (
	reqIDPrefixHex    [16]byte
	reqIDCounter      atomic.Uint64
	httpStatusStrings [500]string
)

func init() {
	var seed [8]byte
	if _, err := rand.Read(seed[:]); err != nil {
		binary.BigEndian.PutUint64(seed[:], uint64(time.Now().UTC().UnixNano()))
	}
	hex.Encode(reqIDPrefixHex[:], seed[:])
	for i := range httpStatusStrings {
		httpStatusStrings[i] = strconv.Itoa(100 + i)
	}
}

func generateRequestID() string {
	seq := reqIDCounter.Add(1)
	var buf [32]byte
	copy(buf[:16], reqIDPrefixHex[:])
	for i := 31; i >= 16; i-- {
		buf[i] = hexDigits[seq&0x0f]
		seq >>= 4
	}
	return string(buf[:])
}

// ExtractOrGenerateRequestID extracts a sanitized X-Request-Id or W3C traceparent
// trace-id from r, generating a fast 32-hex correlation ID if absent or invalid.
func ExtractOrGenerateRequestID(r *http.Request) string {
	if r != nil {
		if id := reqid.Sanitize(r.Header.Get(reqid.Header)); id != "" {
			return id
		}
		if tp := strings.TrimSpace(r.Header.Get("Traceparent")); tp != "" {
			if traceID := ParseTraceparentID(tp); traceID != "" {
				return traceID
			}
			if id := reqid.Sanitize(tp); id != "" {
				return id
			}
		}
	}
	return generateRequestID()
}

// ParseTraceparentID extracts the 32-hex trace-id from a valid W3C traceparent
// header ("00-<32hex>-<16hex>-<2hex>").
func ParseTraceparentID(raw string) string {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) != 4 {
		return ""
	}
	ver, traceID, parentID, flags := parts[0], parts[1], parts[2], parts[3]
	if len(ver) != 2 || len(traceID) != 32 || len(parentID) != 16 || len(flags) != 2 {
		return ""
	}
	if !IsHexString(ver) || !IsHexString(traceID) || !IsHexString(parentID) || !IsHexString(flags) {
		return ""
	}
	if isAllZeroHex(traceID) || isAllZeroHex(parentID) {
		return ""
	}
	return strings.ToLower(traceID)
}

// IsHexString reports whether s is a non-empty ASCII hexadecimal string.
func IsHexString(s string) bool {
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

func equalASCIILower(s, lowerTarget string) bool {
	if len(s) != len(lowerTarget) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerTarget[i] {
			return false
		}
	}
	return true
}

func cutPrefixASCIILower(s, lowerPrefix string) (string, bool) {
	if len(s) < len(lowerPrefix) || !equalASCIILower(s[:len(lowerPrefix)], lowerPrefix) {
		return s, false
	}
	return s[len(lowerPrefix):], true
}

func hasPrefixASCIILower(s, lowerPrefix string) bool {
	return len(s) >= len(lowerPrefix) && equalASCIILower(s[:len(lowerPrefix)], lowerPrefix)
}

func isSensitiveQueryKey(keyRaw string) bool {
	key := keyRaw
	if strings.IndexByte(keyRaw, '%') >= 0 || strings.IndexByte(keyRaw, '+') >= 0 {
		if unescaped, err := url.QueryUnescape(keyRaw); err == nil {
			key = unescaped
		}
	}
	key = strings.TrimSpace(key)
	switch len(key) {
	case 5:
		return equalASCIILower(key, "token")
	case 6:
		return equalASCIILower(key, "ticket") || equalASCIILower(key, "apikey")
	case 7:
		return equalASCIILower(key, "api_key")
	case 8:
		return equalASCIILower(key, "password")
	case 12:
		return equalASCIILower(key, "x-emby-token") || equalASCIILower(key, "x-plex-token") || equalASCIILower(key, "access_token")
	case 20:
		return equalASCIILower(key, "x-mediabrowser-token")
	default:
		return false
	}
}

// RedactQuery masks credential-bearing query parameters so access logs never
// leak signed tickets, API keys, or Emby/Plex tokens.
func RedactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	copied := 0
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i < len(raw) && raw[i] != '&' {
			continue
		}
		part := raw[start:i]
		if part != "" {
			keyRaw := part
			if eq := strings.IndexByte(part, '='); eq >= 0 {
				keyRaw = part[:eq]
			}
			if isSensitiveQueryKey(keyRaw) {
				if b.Cap() == 0 {
					b.Grow(len(raw) + 16)
				}
				b.WriteString(raw[copied:start])
				b.WriteString(keyRaw)
				b.WriteString("=[REDACTED]")
				copied = i
			}
		}
		start = i + 1
	}
	if b.Len() == 0 {
		return raw
	}
	b.WriteString(raw[copied:])
	return b.String()
}

// MetricCount represents a single low-cardinality HTTP request counter sample.
type MetricCount struct {
	Group  string
	Method string
	Status string
	Count  uint64
}

// HistogramSnapshot captures cumulative latency histogram buckets for one route group.
type HistogramSnapshot struct {
	Group        string
	Buckets      []float64
	BucketCounts []uint64
	Count        uint64
	SumSeconds   float64
}

// MetricsSnapshot captures point-in-time HTTP request counters and latency histograms.
type MetricsSnapshot struct {
	Requests   []MetricCount
	Histograms []HistogramSnapshot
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

// HTTPMetrics collects lock-free OpenMetrics HTTP request counts and duration
// histograms with strictly bounded label cardinality and zero allocations on
// steady-state hot hits.
type HTTPMetrics struct {
	writeMu    sync.Mutex
	reqSnap    atomic.Pointer[map[httpMetricKey]*atomic.Uint64]
	histSnap   atomic.Pointer[map[string]*groupHistogram]
	requests   map[httpMetricKey]*atomic.Uint64
	histograms map[string]*groupHistogram
}

// NewHTTPMetrics constructs an empty lock-free HTTP metrics collector.
func NewHTTPMetrics() *HTTPMetrics {
	return &HTTPMetrics{}
}

func (m *HTTPMetrics) getOrCreateCounter(key httpMetricKey) *atomic.Uint64 {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	if m.requests == nil {
		m.requests = make(map[httpMetricKey]*atomic.Uint64, 32)
	}
	if c, ok := m.requests[key]; ok {
		return c
	}
	c := &atomic.Uint64{}
	m.requests[key] = c
	cloned := maps.Clone(m.requests)
	m.reqSnap.Store(&cloned)
	return c
}

func (m *HTTPMetrics) getOrCreateHistogram(group string) *groupHistogram {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	if m.histograms == nil {
		m.histograms = make(map[string]*groupHistogram, 8)
	}
	if h, ok := m.histograms[group]; ok {
		return h
	}
	h := &groupHistogram{}
	m.histograms[group] = h
	cloned := maps.Clone(m.histograms)
	m.histSnap.Store(&cloned)
	return h
}

// Observe records one completed HTTP request in the request counter and, when
// recordHistogram is true, in the route-group duration histogram.
func (m *HTTPMetrics) Observe(group, method string, status int, dur time.Duration, recordHistogram bool) {
	if m == nil {
		return
	}
	key := httpMetricKey{
		group:  group,
		method: normalizeMetricMethod(method),
		status: normalizeMetricStatus(status),
	}
	var counter *atomic.Uint64
	if snap := m.reqSnap.Load(); snap != nil {
		counter = (*snap)[key]
	}
	if counter == nil {
		counter = m.getOrCreateCounter(key)
	}
	counter.Add(1)

	if !recordHistogram {
		return
	}

	var hist *groupHistogram
	if snap := m.histSnap.Load(); snap != nil {
		hist = (*snap)[group]
	}
	if hist == nil {
		hist = m.getOrCreateHistogram(group)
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

// Snapshot produces a point-in-time snapshot for OpenMetrics rendering.
func (m *HTTPMetrics) Snapshot() MetricsSnapshot {
	if m == nil {
		return MetricsSnapshot{}
	}
	var snap MetricsSnapshot
	if reqs := m.reqSnap.Load(); reqs != nil {
		snap.Requests = make([]MetricCount, 0, len(*reqs))
		for mk, cnt := range *reqs {
			snap.Requests = append(snap.Requests, MetricCount{
				Group:  mk.group,
				Method: mk.method,
				Status: mk.status,
				Count:  cnt.Load(),
			})
		}
	}
	if hists := m.histSnap.Load(); hists != nil {
		snap.Histograms = make([]HistogramSnapshot, 0, len(*hists))
		for group, h := range *hists {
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
			snap.Histograms = append(snap.Histograms, HistogramSnapshot{
				Group:        group,
				Buckets:      append([]float64(nil), httpDurationBuckets...),
				BucketCounts: counts,
				Count:        total,
				SumSeconds:   sumSec,
			})
		}
	}
	return snap
}

// ClassifyRouteGroup maps an HTTP request path into a low-cardinality route group label.
func ClassifyRouteGroup(path, defaultGroup string) string {
	switch {
	case path == "/healthz":
		return "/healthz"
	case path == "/api/v1" || strings.HasPrefix(path, "/api/v1/"):
		return "/api/v1"
	case path == "/admin/v1" || strings.HasPrefix(path, "/admin/v1/"):
		return "/admin/v1"
	case path == "/media/v1" || strings.HasPrefix(path, "/media/v1/"):
		return "/media/v1"
	case path == "/emby" || strings.HasPrefix(path, "/emby/"):
		return "/emby"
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
	return httpStatusStrings[status-100]
}

// IsStreamingOrWebSocketPath reports whether path belongs to a long-lived
// Direct Play media download, native progressive stream, or WebSocket upgrade
// that should be excluded from the API latency histogram
// (goby_http_request_duration_seconds).
func IsStreamingOrWebSocketPath(path string) bool {
	end := len(path)
	for end > 0 && path[end-1] == '/' {
		end--
	}
	p := path[:end]
	if p == "" {
		return false
	}
	if equalASCIILower(p, "/api/v1/events") ||
		equalASCIILower(p, "/embywebsocket") ||
		equalASCIILower(p, "/emby/embywebsocket") ||
		equalASCIILower(p, "/socket") ||
		equalASCIILower(p, "/emby/socket") {
		return true
	}
	// /media/v1/assets/{assetId}/{direct,stream,download}
	if rest, ok := cutPrefixASCIILower(p, "/media/v1/assets/"); ok {
		if _, after, found := strings.Cut(rest, "/"); found {
			if equalASCIILower(after, "direct") || hasPrefixASCIILower(after, "direct/") ||
				equalASCIILower(after, "stream") || hasPrefixASCIILower(after, "stream/") ||
				equalASCIILower(after, "download") || hasPrefixASCIILower(after, "download/") {
				return true
			}
		}
	}
	// /emby/videos/{id}/stream*, /videos/{id}/stream*, /emby/audio/{id}/stream*, /audio/{id}/stream*
	embyPath := p
	if trimmed, ok := cutPrefixASCIILower(embyPath, "/emby"); ok {
		embyPath = trimmed
	}
	if rest, ok := cutPrefixASCIILower(embyPath, "/videos/"); ok {
		if _, after, found := strings.Cut(rest, "/"); found && hasPrefixASCIILower(after, "stream") {
			return true
		}
	} else if rest, ok := cutPrefixASCIILower(embyPath, "/audio/"); ok {
		if _, after, found := strings.Cut(rest, "/"); found && hasPrefixASCIILower(after, "stream") {
			return true
		}
	}
	return false
}

type writerOnly struct {
	io.Writer
}

// StatusResponseWriter wraps an http.ResponseWriter to capture HTTP status,
// bytes written, and WebSocket/connection hijack state while preserving
// io.ReaderFrom, http.Flusher, http.Hijacker, and Unwrap.
type StatusResponseWriter struct {
	w           http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
	hijacked    bool
}

// NewStatusResponseWriter wraps w with a default status of 200 OK.
func NewStatusResponseWriter(w http.ResponseWriter) *StatusResponseWriter {
	return &StatusResponseWriter{w: w, status: http.StatusOK}
}

func (rw *StatusResponseWriter) Header() http.Header {
	return rw.w.Header()
}

func (rw *StatusResponseWriter) WriteHeader(code int) {
	if rw.wroteHeader {
		return
	}
	rw.status = code
	rw.wroteHeader = true
	rw.w.WriteHeader(code)
}

func (rw *StatusResponseWriter) Write(p []byte) (int, error) {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	n, err := rw.w.Write(p)
	rw.bytes += int64(n)
	return n, err
}

func (rw *StatusResponseWriter) ReadFrom(src io.Reader) (int64, error) {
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

func (rw *StatusResponseWriter) Flush() {
	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (rw *StatusResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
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

func (rw *StatusResponseWriter) Unwrap() http.ResponseWriter {
	return rw.w
}

// Status returns the recorded HTTP status code.
func (rw *StatusResponseWriter) Status() int { return rw.status }

// Bytes returns the total number of response body bytes written.
func (rw *StatusResponseWriter) Bytes() int64 { return rw.bytes }

// WrapObservability attaches correlation request IDs, lock-free HTTP metrics,
// and structured JSON access logging to an HTTP listener handler. An optional
// client IP resolver may be supplied for proxy-aware access logging when
// trusted proxies are configured.
func WrapObservability(next http.Handler, logger *slog.Logger, metrics *HTTPMetrics, defaultGroup string, clientIP ...func(*http.Request) string) http.Handler {
	if next == nil {
		return nil
	}
	var resolveIP func(*http.Request) string
	if len(clientIP) > 0 {
		resolveIP = clientIP[0]
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := ExtractOrGenerateRequestID(r)
		w.Header().Set(reqid.Header, reqID)

		rw := NewStatusResponseWriter(w)
		reqWithID := r.WithContext(reqid.WithContext(r.Context(), reqID))

		defer func() {
			recovered := recover()
			aborted := false
			if recovered != nil {
				if recovered == http.ErrAbortHandler {
					aborted = true
				} else if !rw.wroteHeader {
					rw.status = http.StatusInternalServerError
				}
			}

			dur := time.Since(start)
			group := ClassifyRouteGroup(r.URL.Path, defaultGroup)
			recordHistogram := !rw.hijacked && !IsStreamingOrWebSocketPath(r.URL.Path)
			metrics.Observe(group, r.Method, rw.status, dur, recordHistogram)

			if logger != nil {
				level := slog.LevelInfo
				switch {
				case aborted:
					level = slog.LevelWarn
				case r.URL.Path == "/healthz":
					switch {
					case rw.status >= 500:
						level = slog.LevelError
					case rw.status >= 400:
						level = slog.LevelWarn
					default:
						level = slog.LevelDebug
					}
				case group == "/media/v1" && (rw.status == http.StatusOK || rw.status == http.StatusPartialContent):
					level = slog.LevelDebug
				case rw.status >= 500:
					level = slog.LevelError
				}
				if logger.Enabled(reqWithID.Context(), level) {
					remoteAddr := r.RemoteAddr
					if resolveIP != nil {
						if resolved := resolveIP(r); resolved != "" {
							remoteAddr = resolved
						}
					}
					durMS := float64(dur.Microseconds()) / 1000.0
					if aborted {
						logger.LogAttrs(reqWithID.Context(), level, "http_access",
							slog.String("event", "http_access"),
							slog.String("method", r.Method),
							slog.String("path", r.URL.Path),
							slog.String("query", RedactQuery(r.URL.RawQuery)),
							slog.Int("status", rw.status),
							slog.Int64("bytes", rw.bytes),
							slog.Float64("duration_ms", durMS),
							slog.String("request_id", reqID),
							slog.String("remote_addr", remoteAddr),
							slog.Bool("aborted", true),
						)
					} else {
						logger.LogAttrs(reqWithID.Context(), level, "http_access",
							slog.String("event", "http_access"),
							slog.String("method", r.Method),
							slog.String("path", r.URL.Path),
							slog.String("query", RedactQuery(r.URL.RawQuery)),
							slog.Int("status", rw.status),
							slog.Int64("bytes", rw.bytes),
							slog.Float64("duration_ms", durMS),
							slog.String("request_id", reqID),
							slog.String("remote_addr", remoteAddr),
						)
					}
				}
			}

			if recovered != nil {
				panic(recovered)
			}
		}()

		next.ServeHTTP(rw, reqWithID)
	})
}
