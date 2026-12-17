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
	defaultRangeProxyPathPrefix    = "/range/"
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

// RangeReaderFactory optionally wraps a remote storage object in a cached
// io.ReaderAt (such as mediaplane's BlockReadAheadCache) for LoopbackRangeProxy.
// Returning ok=false falls back to direct backend.OpenRange streaming.
type RangeReaderFactory func(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	size int64,
) (ra io.ReaderAt, cancel context.CancelFunc, closeReader func() error, ok bool)

// LoopbackRangeProxyConfig configures a unified process-local 127.0.0.1
// HTTP/1.1 Range server shared by mediaplane and core/media workers.
type LoopbackRangeProxyConfig struct {
	PathPrefix    string             // defaults to "/range/"
	RejectStatus  int                // status code for invalid/revoked nonces (defaults to 403)
	ReaderFactory RangeReaderFactory // optional cached ReaderAt factory for Register()
}

type rangeProxyLease struct {
	nonce       string
	size        int64
	contentType string
	ra          io.ReaderAt
	backend     storage.Backend
	relPath     string
	ctx         context.Context
	cancel      context.CancelFunc
	closeReader func() error

	mu     sync.Mutex
	active int
	closed bool
}

func (l *rangeProxyLease) acquire() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.active++
	return true
}

func (l *rangeProxyLease) release() {
	l.mu.Lock()
	l.active--
	shouldClose := l.closed && l.active == 0
	closeFn := l.closeReader
	if shouldClose {
		l.closeReader = nil
	}
	l.mu.Unlock()
	if shouldClose && closeFn != nil {
		_ = closeFn()
	}
}

func (l *rangeProxyLease) revoke() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	cancel := l.cancel
	shouldClose := l.active == 0
	closeFn := l.closeReader
	if shouldClose {
		l.closeReader = nil
	}
	l.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if shouldClose && closeFn != nil {
		_ = closeFn()
	}
}

// LoopbackRangeProxy is the single unified 127.0.0.1 HTTP/1.1 Range server that
// bridges remote (S3/WebDAV/non-POSIX) storage assets to local Rust workers via
// InputModeRangeURL. Leases may be backed directly by an io.ReaderAt (such as
// BlockReadAheadCache) or by storage.Backend.OpenRange, ensuring Go's netguard
// dialer and DisableRedirects policy govern every upstream read without
// downloading full files to /tmp.
type LoopbackRangeProxy struct {
	ln            net.Listener
	srv           *http.Server
	addr          string
	pathPrefix    string
	rejectStatus  int
	readerFactory RangeReaderFactory

	mu     sync.RWMutex
	closed bool
	leases map[string]*rangeProxyLease
}

// NewLoopbackRangeProxy creates a LoopbackRangeProxy with default settings
// (path prefix "/range/", 403 Forbidden on invalid/revoked nonces).
func NewLoopbackRangeProxy() (*LoopbackRangeProxy, error) {
	return NewLoopbackRangeProxyWithConfig(LoopbackRangeProxyConfig{})
}

// NewLoopbackRangeProxyWithConfig creates a LoopbackRangeProxy using cfg.
func NewLoopbackRangeProxyWithConfig(cfg LoopbackRangeProxyConfig) (*LoopbackRangeProxy, error) {
	prefix := cfg.PathPrefix
	if prefix == "" {
		prefix = defaultRangeProxyPathPrefix
	}
	rejectStatus := cfg.RejectStatus
	if rejectStatus <= 0 {
		rejectStatus = http.StatusForbidden
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("media: listen loopback range proxy: %w", err)
	}
	p := &LoopbackRangeProxy{
		ln:            ln,
		addr:          ln.Addr().String(),
		pathPrefix:    prefix,
		rejectStatus:  rejectStatus,
		readerFactory: cfg.ReaderFactory,
		leases:        make(map[string]*rangeProxyLease),
	}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: remoteRangeBridgeHeaderTimeout,
	}
	go func() {
		_ = p.srv.Serve(ln)
	}()
	return p, nil
}

func newRemoteRangeBridge() (*LoopbackRangeProxy, error) {
	return NewLoopbackRangeProxyWithConfig(LoopbackRangeProxyConfig{
		PathPrefix:   remoteRangeBridgePathPrefix,
		RejectStatus: http.StatusNotFound,
	})
}

// RegisterReaderAt registers an io.ReaderAt (for example backed by
// BlockReadAheadCache) under a fresh 256-bit single-use job nonce.
// Callers must invoke cleanup once the job finishes or cancels.
func (p *LoopbackRangeProxy) RegisterReaderAt(
	ra io.ReaderAt,
	size int64,
	contentType string,
	cancel context.CancelFunc,
	closeReader func() error,
) (rawURL string, cleanup func(), err error) {
	if p == nil || ra == nil || size < 0 {
		if cancel != nil {
			cancel()
		}
		if closeReader != nil {
			_ = closeReader()
		}
		return "", nil, fmt.Errorf("%w: invalid range proxy registration", storage.ErrInvalidPath)
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	var nonceRaw [remoteRangeBridgeNonceBytes]byte
	if _, err := rand.Read(nonceRaw[:]); err != nil {
		if cancel != nil {
			cancel()
		}
		if closeReader != nil {
			_ = closeReader()
		}
		return "", nil, fmt.Errorf("media: generate range proxy nonce: %w", err)
	}
	nonce := hex.EncodeToString(nonceRaw[:])

	lease := &rangeProxyLease{
		nonce:       nonce,
		size:        size,
		contentType: contentType,
		ra:          ra,
		cancel:      cancel,
		closeReader: closeReader,
	}
	return p.insertLease(lease)
}

// Register validates relPath via backend.Stat and mints a single-job loopback
// Range URL backed by the proxy's RangeReaderFactory (when configured) or
// backend.OpenRange. Callers must invoke release once the job finishes or cancels.
func (p *LoopbackRangeProxy) Register(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
) (rawURL string, release func(), err error) {
	if p == nil {
		return "", nil, errors.New("media: nil loopback range proxy")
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

	factory := p.readerFactory
	if factory == nil {
		if f := defaultRangeReaderFactoryPtr.Load(); f != nil {
			factory = *f
		}
	}
	if factory != nil {
		if ra, cancel, closeReader, ok := factory(ctx, backend, resolvedPath, st.Size); ok && ra != nil {
			return p.RegisterReaderAt(ra, st.Size, "application/octet-stream", cancel, closeReader)
		}
	}

	var nonceRaw [remoteRangeBridgeNonceBytes]byte
	if _, err := rand.Read(nonceRaw[:]); err != nil {
		return "", nil, fmt.Errorf("media: generate range proxy nonce: %w", err)
	}
	nonce := hex.EncodeToString(nonceRaw[:])

	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	lease := &rangeProxyLease{
		nonce:       nonce,
		size:        st.Size,
		contentType: "application/octet-stream",
		backend:     backend,
		relPath:     resolvedPath,
		ctx:         leaseCtx,
		cancel:      leaseCancel,
	}
	return p.insertLease(lease)
}

func (p *LoopbackRangeProxy) insertLease(lease *rangeProxyLease) (rawURL string, cleanup func(), err error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		lease.revoke()
		return "", nil, errors.New("media: loopback range proxy closed")
	}
	p.leases[lease.nonce] = lease
	p.mu.Unlock()

	var once sync.Once
	cleanup = func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.leases, lease.nonce)
			p.mu.Unlock()
			lease.revoke()
		})
	}
	return "http://" + p.addr + p.pathPrefix + lease.nonce, cleanup, nil
}

// ActiveLeases returns the number of currently registered Range leases.
func (p *LoopbackRangeProxy) ActiveLeases() int {
	if p == nil {
		return 0
	}
	p.mu.RLock()
	n := len(p.leases)
	p.mu.RUnlock()
	return n
}

// Close revokes all active leases and shuts down the loopback HTTP listener.
func (p *LoopbackRangeProxy) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	old := p.leases
	p.leases = nil
	p.mu.Unlock()

	for _, lease := range old {
		lease.revoke()
	}
	return p.srv.Close()
}

func (p *LoopbackRangeProxy) lookupLease(reqNonce string) *rangeProxyLease {
	if len(reqNonce) != remoteRangeBridgeNonceBytes*2 {
		return nil
	}
	p.mu.RLock()
	lease := p.leases[reqNonce]
	p.mu.RUnlock()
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

func (p *LoopbackRangeProxy) writeReject(w http.ResponseWriter) {
	if p.rejectStatus == http.StatusNotFound {
		http.NotFound(w, &http.Request{})
		return
	}
	http.Error(w, "forbidden", p.rejectStatus)
}

func (p *LoopbackRangeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !strings.HasPrefix(r.URL.Path, p.pathPrefix) {
		p.writeReject(w)
		return
	}
	reqNonce := strings.TrimPrefix(r.URL.Path, p.pathPrefix)
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		const bearerPrefix = "Bearer "
		if !strings.HasPrefix(auth, bearerPrefix) ||
			subtle.ConstantTimeCompare([]byte(strings.TrimSpace(auth[len(bearerPrefix):])), []byte(reqNonce)) != 1 {
			p.writeReject(w)
			return
		}
	}

	lease := p.lookupLease(reqNonce)
	if lease == nil {
		p.writeReject(w)
		return
	}
	defer lease.release()

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", lease.contentType)
	w.Header().Set("Cache-Control", "no-store")

	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	if rangeHdr == "" {
		if r.Method == http.MethodHead || lease.size == 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(lease.size, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		if lease.ra != nil {
			w.Header().Set("Content-Length", strconv.FormatInt(lease.size, 10))
			w.WriteHeader(http.StatusOK)
			streamReaderAtRange(r.Context(), w, lease.ra, 0, lease.size)
			return
		}
		reqCtx, reqCancel := leaseRequestContext(r.Context(), lease.ctx)
		defer reqCancel()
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

	start, end, ok := ParseSingleByteRange(rangeHdr, lease.size)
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

	if lease.ra != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, lease.size))
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
		streamReaderAtRange(r.Context(), w, lease.ra, start, length)
		return
	}

	reqCtx, reqCancel := leaseRequestContext(r.Context(), lease.ctx)
	defer reqCancel()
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

func leaseRequestContext(parent, leaseCtx context.Context) (context.Context, context.CancelFunc) {
	reqCtx, reqCancel := context.WithCancel(parent)
	if leaseCtx == nil {
		return reqCtx, reqCancel
	}
	stop := context.AfterFunc(leaseCtx, reqCancel)
	return reqCtx, func() {
		stop()
		reqCancel()
	}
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

func streamReaderAtRange(ctx context.Context, w http.ResponseWriter, ra io.ReaderAt, offset, length int64) {
	bufPtr := remoteRangeBridgeBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer remoteRangeBridgeBufPool.Put(bufPtr)

	cur := offset
	rem := length
	for rem > 0 {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		want := int64(len(buf))
		if want > rem {
			want = rem
		}
		n, rerr := ra.ReadAt(buf[:want], cur)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			cur += int64(n)
			rem -= int64(n)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && rem == 0 {
				return
			}
			return
		}
		if n == 0 {
			return
		}
	}
}

// ParseSingleByteRange parses an RFC 9110 Section 14.1.2 single byte-range
// header ("bytes=start-end", "bytes=start-", or "bytes=-suffix") against size.
func ParseSingleByteRange(hdr string, size int64) (start, end int64, ok bool) {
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

func parseRemoteByteRange(hdr string, size int64) (start, end int64, ok bool) {
	return ParseSingleByteRange(hdr, size)
}

var (
	defaultRemoteRangeBridgeMu   sync.Mutex
	defaultRemoteRangeBridgePtr  atomic.Pointer[LoopbackRangeProxy]
	defaultRangeReaderFactoryPtr atomic.Pointer[RangeReaderFactory]
)

// SetDefaultRangeReaderFactory installs an optional process-wide cached
// ReaderAt factory (such as mediaplane's BlockReadAheadCache) used by
// core/media background probes and jobs when serving remote objects through
// the shared loopback Range proxy. Passing nil clears the factory.
func SetDefaultRangeReaderFactory(fn RangeReaderFactory) {
	if fn == nil {
		defaultRangeReaderFactoryPtr.Store(nil)
		return
	}
	defaultRangeReaderFactoryPtr.Store(&fn)
}

func ensureDefaultRemoteRangeBridge() (*LoopbackRangeProxy, error) {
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
// netguard-enforced loopback Range proxy.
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
