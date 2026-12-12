package wshub

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// DefaultQueueCap is the default bounded outbound queue depth per WebSocket connection.
	DefaultQueueCap = 64
	// DefaultWriteTimeout bounds each individual WebSocket frame write.
	DefaultWriteTimeout = 5 * time.Second
	// DefaultPingInterval is the default WebSocket keepalive ping interval.
	DefaultPingInterval = 30 * time.Second
	// DefaultReadTimeout bounds how long a ping/pong round-trip may wait.
	DefaultReadTimeout = 75 * time.Second
)

var (
	// ErrForbiddenOrigin indicates a cross-origin or cross-scheme browser WebSocket upgrade.
	ErrForbiddenOrigin = errors.New("wshub: cross-origin WebSocket connection rejected")
	// ErrInvalidOrigin indicates a syntactically invalid Origin header.
	ErrInvalidOrigin = errors.New("wshub: invalid Origin header")
	// ErrMissingHost indicates the HTTP upgrade request has an empty Host header.
	ErrMissingHost = errors.New("wshub: missing request Host header")
)

// TrustedProxySet stores parsed IP/CIDR prefixes for reverse proxies that are
// authorized to supply forwarding headers such as X-Forwarded-Proto.
// A nil or empty TrustedProxySet fails closed and trusts no forwarding headers.
type TrustedProxySet struct {
	prefixes []netip.Prefix
}

// NewTrustedProxySet parses IP addresses and/or CIDR strings into a TrustedProxySet,
// silently skipping empty or malformed entries.
func NewTrustedProxySet(entries []string) *TrustedProxySet {
	if len(entries) == 0 {
		return &TrustedProxySet{}
	}
	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if p, err := parseProxyPrefix(raw); err == nil {
			prefixes = append(prefixes, p)
		}
	}
	return &TrustedProxySet{prefixes: prefixes}
}

// ParseTrustedProxySet parses IP addresses and/or CIDR strings into a TrustedProxySet,
// returning an error if any non-empty entry is invalid.
func ParseTrustedProxySet(entries []string) (*TrustedProxySet, error) {
	if len(entries) == 0 {
		return &TrustedProxySet{}, nil
	}
	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		p, err := parseProxyPrefix(raw)
		if err != nil {
			return nil, err
		}
		prefixes = append(prefixes, p)
	}
	return &TrustedProxySet{prefixes: prefixes}, nil
}

func parseProxyPrefix(raw string) (netip.Prefix, error) {
	if strings.Contains(raw, "/") {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return netip.Prefix{}, err
		}
		return p.Masked(), nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Prefix{}, err
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// IsEmpty reports whether no trusted proxy prefixes are configured.
func (s *TrustedProxySet) IsEmpty() bool {
	return s == nil || len(s.prefixes) == 0
}

// ContainsAddr reports whether addr falls within any configured trusted proxy prefix.
func (s *TrustedProxySet) ContainsAddr(addr netip.Addr) bool {
	if s == nil || len(s.prefixes) == 0 || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	for _, p := range s.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// ContainsRemoteAddr parses a host:port or bare IP remote address (e.g. r.RemoteAddr)
// and reports whether it belongs to the trusted proxy set.
func (s *TrustedProxySet) ContainsRemoteAddr(remoteAddr string) bool {
	if s == nil || len(s.prefixes) == 0 {
		return false
	}
	raw := strings.TrimSpace(remoteAddr)
	if raw == "" {
		return false
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return false
	}
	return s.ContainsAddr(addr)
}

// RequestScheme determines the effective external scheme ("http" or "https") for r.
// Direct TLS connections always return "https". X-Forwarded-Proto is honored ONLY
// when r.RemoteAddr belongs to s.
func (s *TrustedProxySet) RequestScheme(r *http.Request) string {
	if r == nil {
		return "http"
	}
	if r.TLS != nil {
		return "https"
	}
	if s != nil && s.ContainsRemoteAddr(r.RemoteAddr) {
		if proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); strings.EqualFold(proto, "https") {
			return "https"
		}
	}
	return "http"
}

// ValidateOrigin enforces same-scheme, same-host/port origin policy for browser
// WebSocket upgrades. Non-browser clients that omit the Origin header are permitted.
func (s *TrustedProxySet) ValidateOrigin(r *http.Request) error {
	if r == nil {
		return ErrMissingHost
	}
	rawOrigin := strings.TrimSpace(r.Header.Get("Origin"))
	if rawOrigin == "" {
		// Non-browser native clients omit Origin.
		return nil
	}
	u, err := url.Parse(rawOrigin)
	if err != nil {
		return ErrInvalidOrigin
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return ErrInvalidOrigin
	}
	reqHost := strings.TrimSpace(r.Host)
	if reqHost == "" {
		return ErrMissingHost
	}
	if !SameOriginHost(scheme, u.Host, s.RequestScheme(r), reqHost) {
		return ErrForbiddenOrigin
	}
	return nil
}

// SameOriginHost strictly compares an Origin's (scheme, host) pair against a
// request's (scheme, host) pair. Schemes must match case-insensitively and hosts
// must match after normalizing case and implicit default ports (80/443).
func SameOriginHost(originScheme, originHost, reqScheme, reqHost string) bool {
	originScheme = strings.ToLower(strings.TrimSpace(originScheme))
	reqScheme = strings.ToLower(strings.TrimSpace(reqScheme))
	if originScheme == "" || reqScheme == "" || originScheme != reqScheme {
		return false
	}
	oHost, oPort, ok := splitHostOptionalPort(originHost)
	if !ok {
		return false
	}
	rHost, rPort, ok := splitHostOptionalPort(reqHost)
	if !ok {
		return false
	}
	if !strings.EqualFold(oHost, rHost) {
		return false
	}
	if oPort == "" {
		oPort = defaultPortForScheme(originScheme)
	}
	if rPort == "" {
		rPort = defaultPortForScheme(reqScheme)
	}
	return oPort == rPort
}

func defaultPortForScheme(scheme string) string {
	if strings.EqualFold(scheme, "https") {
		return "443"
	}
	return "80"
}

func splitHostOptionalPort(hostport string) (string, string, bool) {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return "", "", false
	}
	if strings.HasPrefix(hostport, "[") {
		if strings.HasSuffix(hostport, "]") {
			inner := hostport[1 : len(hostport)-1]
			return inner, "", inner != ""
		}
		h, p, err := net.SplitHostPort(hostport)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	if strings.Contains(hostport, ":") {
		h, p, err := net.SplitHostPort(hostport)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	return hostport, "", true
}

type outboundFrame struct {
	payload     []byte
	closeStatus websocket.StatusCode
	closeReason string
}

// Conn wraps a coder/websocket *websocket.Conn with a bounded, non-blocking
// outbound send queue and a dedicated write loop so slow or stalled clients
// never block event-bus fan-out.
type Conn struct {
	raw          *websocket.Conn
	sendCh       chan outboundFrame
	writeTimeout time.Duration
	done         chan struct{}
	closeOnce    sync.Once
}

// NewConn creates a bounded async WebSocket connection wrapper.
// If queueCap <= 0, DefaultQueueCap is used; if writeTimeout <= 0, DefaultWriteTimeout is used.
func NewConn(raw *websocket.Conn, queueCap int, writeTimeout time.Duration) *Conn {
	if queueCap <= 0 {
		queueCap = DefaultQueueCap
	}
	if writeTimeout <= 0 {
		writeTimeout = DefaultWriteTimeout
	}
	return &Conn{
		raw:          raw,
		sendCh:       make(chan outboundFrame, queueCap),
		writeTimeout: writeTimeout,
		done:         make(chan struct{}),
	}
}

// Raw returns the underlying *websocket.Conn.
func (c *Conn) Raw() *websocket.Conn {
	if c == nil {
		return nil
	}
	return c.raw
}

// Done returns a channel that is closed when Close or CloseNow is invoked.
func (c *Conn) Done() <-chan struct{} {
	if c == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return c.done
}

// Read reads the next WebSocket message from the underlying connection.
func (c *Conn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	if c == nil || c.raw == nil {
		return 0, nil, context.Canceled
	}
	return c.raw.Read(ctx)
}

// TrySend attempts a non-blocking enqueue of msg onto the bounded outbound queue.
// If the queue is full, CloseNow is invoked immediately so slow consumers never
// stall event-bus fan-out, and TrySend returns false.
func (c *Conn) TrySend(msg []byte) bool {
	return c.trySendFrame(outboundFrame{payload: msg})
}

// TrySendJSON marshals v as JSON and enqueues it via TrySend.
// Returns context.Canceled if the connection is closed or dropped for backpressure.
func (c *Conn) TrySendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if !c.TrySend(raw) {
		return context.Canceled
	}
	return nil
}

// TrySendAndClose enqueues a final text payload followed by a graceful WebSocket
// close frame with (code, reason). If the queue is full, CloseNow is called immediately.
func (c *Conn) TrySendAndClose(msg []byte, code websocket.StatusCode, reason string) bool {
	return c.trySendFrame(outboundFrame{
		payload:     msg,
		closeStatus: code,
		closeReason: reason,
	})
}

func (c *Conn) trySendFrame(frame outboundFrame) bool {
	if c == nil || c.sendCh == nil {
		if c != nil {
			c.CloseNow()
		}
		return false
	}
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case <-c.done:
		return false
	case c.sendCh <- frame:
		return true
	default:
		// Slow or stalled consumer: disconnect immediately instead of blocking fan-out.
		c.CloseNow()
		return false
	}
}

// Close gracefully closes the WebSocket connection with status code and reason.
// Safe to call concurrently and multiple times.
func (c *Conn) Close(code websocket.StatusCode, reason string) {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		close(c.done)
		if c.raw != nil {
			_ = c.raw.Close(code, reason)
		}
	})
}

// CloseNow immediately aborts the WebSocket connection without waiting for a close handshake.
// Safe to call concurrently and multiple times.
func (c *Conn) CloseNow() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		close(c.done)
		if c.raw != nil {
			_ = c.raw.CloseNow()
		}
	})
}

// RunWriteLoop drains the outbound queue in a dedicated goroutine, writing each
// payload as websocket.MessageText bounded by writeTimeout. It returns cleanly
// when ctx is canceled, Close/CloseNow is called, or a write error occurs.
func (c *Conn) RunWriteLoop(ctx context.Context) {
	if c == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		default:
		}
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case frame := <-c.sendCh:
			if len(frame.payload) > 0 && c.raw != nil {
				wCtx, wCancel := context.WithTimeout(ctx, c.writeTimeout)
				err := c.raw.Write(wCtx, websocket.MessageText, frame.payload)
				wCancel()
				if err != nil {
					c.CloseNow()
					return
				}
			}
			if frame.closeStatus != 0 {
				c.Close(frame.closeStatus, frame.closeReason)
				return
			}
		}
	}
}

// RunPingLoop sends periodic WebSocket Ping frames bounded by timeout so dead or
// half-open connections always terminate and reclaim their goroutines.
func (c *Conn) RunPingLoop(ctx context.Context, interval, timeout time.Duration) {
	if c == nil || c.raw == nil || interval <= 0 {
		return
	}
	if timeout <= 0 {
		timeout = DefaultReadTimeout
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case <-ticker.C:
			pCtx, pCancel := context.WithTimeout(ctx, timeout)
			err := c.raw.Ping(pCtx)
			pCancel()
			if err != nil {
				c.CloseNow()
				return
			}
		}
	}
}

// Hub manages active WebSocket connections indexed by auth session ID with
// lock-free fan-out snapshots and clean shutdown semantics.
type Hub[T comparable] struct {
	mu     sync.RWMutex
	closed bool
	conns  map[int64]map[T]struct{}
}

// NewHub constructs an empty session-indexed WebSocket Hub.
func NewHub[T comparable]() *Hub[T] {
	return &Hub[T]{
		conns: make(map[int64]map[T]struct{}),
	}
}

// Register adds client under sessionID. Returns false if the Hub has been closed.
func (h *Hub[T]) Register(sessionID int64, client T) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	if h.conns == nil {
		h.conns = make(map[int64]map[T]struct{})
	}
	set := h.conns[sessionID]
	if set == nil {
		set = make(map[T]struct{})
		h.conns[sessionID] = set
	}
	set[client] = struct{}{}
	return true
}

// Unregister removes client from sessionID.
func (h *Hub[T]) Unregister(sessionID int64, client T) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if set, ok := h.conns[sessionID]; ok {
		delete(set, client)
		if len(set) == 0 {
			delete(h.conns, sessionID)
		}
	}
}

// Session returns a snapshot of all registered clients for sessionID.
func (h *Hub[T]) Session(sessionID int64) []T {
	h.mu.RLock()
	defer h.mu.RUnlock()
	set := h.conns[sessionID]
	if len(set) == 0 {
		return nil
	}
	out := make([]T, 0, len(set))
	for client := range set {
		out = append(out, client)
	}
	return out
}

// Match returns a snapshot of all registered clients satisfying pred.
func (h *Hub[T]) Match(pred func(T) bool) []T {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []T
	for _, set := range h.conns {
		for client := range set {
			if pred == nil || pred(client) {
				out = append(out, client)
			}
		}
	}
	return out
}

// RemoveSession atomically detaches and returns all clients for sessionID.
func (h *Hub[T]) RemoveSession(sessionID int64) []T {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.conns[sessionID]
	if len(set) == 0 {
		return nil
	}
	delete(h.conns, sessionID)
	out := make([]T, 0, len(set))
	for client := range set {
		out = append(out, client)
	}
	return out
}

// RemoveMatching atomically detaches and returns all clients satisfying pred.
func (h *Hub[T]) RemoveMatching(pred func(T) bool) []T {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []T
	for sid, set := range h.conns {
		for client := range set {
			if pred(client) {
				out = append(out, client)
				delete(set, client)
			}
		}
		if len(set) == 0 {
			delete(h.conns, sid)
		}
	}
	return out
}

// CloseAll marks the Hub closed, clears all registrations, and returns every
// previously registered client so the caller can close them outside the lock.
func (h *Hub[T]) CloseAll() []T {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	var out []T
	for _, set := range h.conns {
		for client := range set {
			out = append(out, client)
		}
	}
	h.conns = nil
	return out
}

// Len returns the total number of registered clients across all sessions.
func (h *Hub[T]) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for _, set := range h.conns {
		n += len(set)
	}
	return n
}
