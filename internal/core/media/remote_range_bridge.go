package media

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	remoteRangeBridgePathPrefix    = "/r/"
	remoteRangeBridgeNonceBytes    = 32 // 256-bit per-job nonce
	remoteRangeBridgeCopyBufBytes  = 64 << 10
	remoteRangeBridgeHeaderTimeout = 5 * time.Second
)

var remoteRangeBridgeBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, remoteRangeBridgeCopyBufBytes)
		return &buf
	},
}

type remoteRangeLease struct {
	nonce   string
	backend storage.Backend
	relPath string
	size    int64
	ctx     context.Context
	cancel  context.CancelFunc

	mu     sync.Mutex
	active int
	closed bool
}

func (l *remoteRangeLease) acquire() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.active++
	return true
}

func (l *remoteRangeLease) release() {
	l.mu.Lock()
	l.active--
	l.mu.Unlock()
}

func (l *remoteRangeLease) revoke() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	cancel := l.cancel
	l.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

// remoteRangeBridge is a process-local 127.0.0.1 HTTP/1.1 Range server that
// bridges remote storage.Backend implementations (S3, WebDAV) to local Rust
// libavformat workers. Every read delegates strictly to backend.Stat and
// backend.OpenRange so Go's netguard dialer (IP/DNS rebinding protection) and
// DisableRedirects policy are enforced on every upstream request while avoiding
// full-file /tmp downloads.
type remoteRangeBridge struct {
	ln   net.Listener
	srv  *http.Server
	addr string

	mu     sync.RWMutex
	closed bool
	leases map[string]*remoteRangeLease
}

func newRemoteRangeBridge() (*remoteRangeBridge, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("media: listen remote range bridge: %w", err)
	}
	b := &remoteRangeBridge{
		ln:     ln,
		addr:   ln.Addr().String(),
		leases: make(map[string]*remoteRangeLease),
	}
	b.srv = &http.Server{
		Handler:           b,
		ReadHeaderTimeout: remoteRangeBridgeHeaderTimeout,
	}
	go func() {
		_ = b.srv.Serve(ln)
	}()
	return b, nil
}

// Register validates relPath via backend.Stat and mints a single-job loopback
// Range URL (/r/<nonce>) backed by backend.OpenRange. Callers must invoke
// release once the job finishes or cancels.
func (b *remoteRangeBridge) Register(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
) (rawURL string, release func(), err error) {
	if b == nil {
		return "", nil, errors.New("media: nil remote range bridge")
	}
	if backend == nil {
		return "", nil, errors.New("media: nil storage backend")
	}
	if strings.TrimSpace(relPath) == "" {
		return "", nil, fmt.Errorf("%w: empty relPath", storage.ErrInvalidPath)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	st, err := backend.Stat(ctx, relPath)
	if err != nil {
		return "", nil, err
	}
	if st.Size < 0 {
		return "", nil, fmt.Errorf("media: negative remote object size %d for %q", st.Size, relPath)
	}
	resolvedPath := st.RelPath
	if resolvedPath == "" {
		resolvedPath = relPath
	}

	var nonceRaw [remoteRangeBridgeNonceBytes]byte
	if _, err := rand.Read(nonceRaw[:]); err != nil {
		return "", nil, fmt.Errorf("media: generate remote range bridge nonce: %w", err)
	}
	nonce := hex.EncodeToString(nonceRaw[:])

	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	lease := &remoteRangeLease{
		nonce:   nonce,
		backend: backend,
		relPath: resolvedPath,
		size:    st.Size,
		ctx:     leaseCtx,
		cancel:  leaseCancel,
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		lease.revoke()
		return "", nil, errors.New("media: remote range bridge closed")
	}
	b.leases[nonce] = lease
	b.mu.Unlock()

	var once sync.Once
	release = func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.leases, nonce)
			b.mu.Unlock()
			lease.revoke()
		})
	}
	return "http://" + b.addr + remoteRangeBridgePathPrefix + nonce, release, nil
}

func (b *remoteRangeBridge) ActiveLeases() int {
	if b == nil {
		return 0
	}
	b.mu.RLock()
	n := len(b.leases)
	b.mu.RUnlock()
	return n
}

func (b *remoteRangeBridge) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	old := b.leases
	b.leases = nil
	b.mu.Unlock()

	for _, lease := range old {
		lease.revoke()
	}
	return b.srv.Close()
}

func (b *remoteRangeBridge) lookupLease(reqNonce string) *remoteRangeLease {
	if len(reqNonce) != remoteRangeBridgeNonceBytes*2 {
		return nil
	}
	b.mu.RLock()
	lease := b.leases[reqNonce]
	b.mu.RUnlock()
	if lease == nil {
		return nil
	}
	if subtle.ConstantTimeCompare([]byte(lease.nonce), []byte(reqNonce)) != 1 {
		return nil
	}
	if !lease.acquire() {
		return nil
	}
	return lease
}

func (b *remoteRangeBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !strings.HasPrefix(r.URL.Path, remoteRangeBridgePathPrefix) {
		http.NotFound(w, r)
		return
	}
	reqNonce := strings.TrimPrefix(r.URL.Path, remoteRangeBridgePathPrefix)
	lease := b.lookupLease(reqNonce)
	if lease == nil {
		http.NotFound(w, r)
		return
	}
	defer lease.release()

	reqCtx, reqCancel := context.WithCancel(r.Context())
	defer reqCancel()
	stopCancel := context.AfterFunc(lease.ctx, reqCancel)
	defer stopCancel()

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")

	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	if rangeHdr == "" {
		if r.Method == http.MethodHead || lease.size == 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(lease.size, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		rc, err := lease.backend.OpenRange(reqCtx, lease.relPath, 0, lease.size)
		if err != nil {
			writeBridgeUpstreamError(w, err)
			return
		}
		defer func() { _ = rc.Close() }()

		w.Header().Set("Content-Length", strconv.FormatInt(lease.size, 10))
		w.WriteHeader(http.StatusOK)
		copyBridgeStream(w, io.LimitReader(rc, lease.size))
		return
	}

	start, end, ok := parseRemoteByteRange(rangeHdr, lease.size)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", lease.size))
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	length := end - start + 1
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, lease.size))
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
		return
	}

	rc, err := lease.backend.OpenRange(reqCtx, lease.relPath, start, length)
	if err != nil {
		writeBridgeUpstreamError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, lease.size))
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(http.StatusPartialContent)
	copyBridgeStream(w, io.LimitReader(rc, length))
}

func writeBridgeUpstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, storage.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	http.Error(w, "upstream read failed", http.StatusBadGateway)
}

func copyBridgeStream(w io.Writer, r io.Reader) {
	bufPtr := remoteRangeBridgeBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer remoteRangeBridgeBufPool.Put(bufPtr)
	_, _ = io.CopyBuffer(w, r, buf)
}

// parseRemoteByteRange parses an RFC 9110 Section 14.1.2 single byte-range
// header ("bytes=start-end", "bytes=start-", or "bytes=-suffix") against size.
func parseRemoteByteRange(hdr string, size int64) (start, end int64, ok bool) {
	if size <= 0 {
		return 0, 0, false
	}
	if len(hdr) < 6 || !strings.EqualFold(hdr[:6], "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(hdr[6:])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, 0, false
	}
	startStr := strings.TrimSpace(spec[:dash])
	endStr := strings.TrimSpace(spec[dash+1:])

	if startStr == "" {
		if endStr == "" {
			return 0, 0, false
		}
		suffixLen, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffixLen <= 0 {
			return 0, 0, false
		}
		if suffixLen >= size {
			return 0, size - 1, true
		}
		return size - suffixLen, size - 1, true
	}

	s, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || s < 0 || s >= size {
		return 0, 0, false
	}
	if endStr == "" {
		return s, size - 1, true
	}
	e, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || e < s {
		return 0, 0, false
	}
	if e >= size {
		e = size - 1
	}
	return s, e, true
}

var (
	defaultRemoteRangeBridgeMu  sync.Mutex
	defaultRemoteRangeBridgePtr atomic.Pointer[remoteRangeBridge]
)

func ensureDefaultRemoteRangeBridge() (*remoteRangeBridge, error) {
	if b := defaultRemoteRangeBridgePtr.Load(); b != nil {
		return b, nil
	}
	defaultRemoteRangeBridgeMu.Lock()
	defer defaultRemoteRangeBridgeMu.Unlock()
	if b := defaultRemoteRangeBridgePtr.Load(); b != nil {
		return b, nil
	}
	b, err := newRemoteRangeBridge()
	if err != nil {
		return nil, err
	}
	defaultRemoteRangeBridgePtr.Store(b)
	return b, nil
}

// registerRemoteRangeInput registers (backend, relPath) on the shared lazy
// netguard-enforced loopback Range bridge.
func registerRemoteRangeInput(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
) (rawURL string, release func(), err error) {
	b, err := ensureDefaultRemoteRangeBridge()
	if err != nil {
		return "", nil, err
	}
	return b.Register(ctx, backend, relPath)
}
