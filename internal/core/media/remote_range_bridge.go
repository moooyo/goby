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
	"time"

	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	rangeProxyPathPrefix           = "/range/"
	remoteRangeBridgeNonceBytes    = 32 // 256-bit per-job nonce
	remoteRangeBridgeCopyBufBytes  = 64 << 10
	remoteRangeBridgeHeaderTimeout = 5 * time.Second

	// DefaultRemoteRandomSeekChunkBytes caps each upstream S3/WebDAV OpenRange
	// fetch for random-seek background jobs (analyze_video, probe, build_bif,
	// detect_markers) so open-ended FFmpeg HTTP ranges ("bytes=X-") never stream
	// multi-MiB tails before seek aborts and keep upstream Keep-Alive connections reusable.
	DefaultRemoteRandomSeekChunkBytes int64 = 256 << 10
)

var remoteRangeBridgeBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, remoteRangeBridgeCopyBufBytes)
		return &buf
	},
}

type rangeProxyLease struct {
	nonce                 string
	size                  int64
	contentType           string
	ra                    io.ReaderAt
	backend               storage.Backend
	relPath               string
	headBuf               []byte
	maxUpstreamChunkBytes int64
	ctx                   context.Context
	cancel                context.CancelFunc
	closeReader           func() error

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

// LoopbackRangeProxy serves remote inputs to the node's Rust workers. Its zero
// value starts one listener on the first lease and needs no socket for POSIX media.
type LoopbackRangeProxy struct {
	mu     sync.RWMutex
	srv    *http.Server
	addr   string
	closed bool
	leases map[string]*rangeProxyLease
}

func (p *LoopbackRangeProxy) startLocked() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("media: listen loopback range proxy: %w", err)
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: remoteRangeBridgeHeaderTimeout}
	p.srv = srv
	p.addr = ln.Addr().String()
	p.leases = make(map[string]*rangeProxyLease)
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// ContextReaderAt is optionally implemented by io.ReaderAt values (such as
// mediaplane.BlockCachedReaderAt) so LoopbackRangeProxy can cancel individual
// range reads promptly when an HTTP client disconnects or seeks without
// revoking the underlying lease.
type ContextReaderAt interface {
	ReadAtContext(ctx context.Context, p []byte, off int64) (int, error)
}

// SpanReader is optionally implemented by io.ReaderAt values (such as
// mediaplane.BlockCachedReaderAt) to serve zero-copy cached page slices
// directly without copying through an intermediate ReadAt buffer.
type SpanReader interface {
	ReadSpanContext(ctx context.Context, off, length int64) ([]byte, error)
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

	leaseCtx, internalCancel := context.WithCancel(context.Background())
	combinedCancel := func() {
		internalCancel()
		if cancel != nil {
			cancel()
		}
	}

	lease := &rangeProxyLease{
		nonce:       nonce,
		size:        size,
		contentType: contentType,
		ra:          ra,
		ctx:         leaseCtx,
		cancel:      combinedCancel,
		closeReader: closeReader,
	}
	return p.insertLease(lease)
}

// Register opens a lease on a remote object for a background media job. The
// backend remains responsible for all upstream requests.
func (p *LoopbackRangeProxy) Register(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
) (rawURL string, release func(), err error) {
	return p.registerBackendLease(ctx, backend, relPath, -1, 0)
}

// RegisterChunked opens a lease on a remote object whose upstream backend reads
// are capped to bounded chunkBytes fetches (defaulting to
// DefaultRemoteRandomSeekChunkBytes when chunkBytes <= 0). Random-seek FFmpeg
// jobs that issue open-ended "Range: bytes=X-" requests still see standard HTTP
// 206 responses while upstream S3/WebDAV only serves bounded chunks lazily.
func (p *LoopbackRangeProxy) RegisterChunked(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	chunkBytes int64,
) (rawURL string, release func(), err error) {
	if chunkBytes <= 0 {
		chunkBytes = DefaultRemoteRandomSeekChunkBytes
	}
	return p.registerBackendLease(ctx, backend, relPath, -1, chunkBytes)
}

// RegisterChunkedWithSize opens a chunked lease using a caller-known file size
// (>= 0) without issuing an upstream backend.Stat / HEAD round-trip.
func (p *LoopbackRangeProxy) RegisterChunkedWithSize(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	size, maxUpstreamChunkBytes int64,
) (rawURL string, release func(), err error) {
	if maxUpstreamChunkBytes <= 0 {
		maxUpstreamChunkBytes = DefaultRemoteRandomSeekChunkBytes
	}
	return p.registerBackendLease(ctx, backend, relPath, size, maxUpstreamChunkBytes)
}

func (p *LoopbackRangeProxy) registerBackendLease(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	knownSize int64,
	maxUpstreamChunkBytes int64,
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

	if knownSize < 0 {
		if ctxSize, ok := storage.KnownSizeFromContext(ctx); ok {
			knownSize = ctxSize
		}
	}

	var (
		objSize      int64
		resolvedPath string
	)
	if knownSize >= 0 {
		if err := storage.CheckOriginContext(ctx); err != nil {
			return "", nil, err
		}
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		clean, err := storage.CleanRelPath(relPath)
		if err != nil {
			return "", nil, err
		}
		objSize = knownSize
		resolvedPath = clean
	} else {
		st, err := backend.Stat(ctx, relPath)
		if err != nil {
			return "", nil, err
		}
		if st.Size < 0 {
			return "", nil, fmt.Errorf("media: negative remote object size %d for %q", st.Size, relPath)
		}
		objSize = st.Size
		resolvedPath = st.RelPath
		if resolvedPath == "" {
			resolvedPath = relPath
		}
	}

	var nonceRaw [remoteRangeBridgeNonceBytes]byte
	if _, err := rand.Read(nonceRaw[:]); err != nil {
		return "", nil, fmt.Errorf("media: generate range proxy nonce: %w", err)
	}
	nonce := hex.EncodeToString(nonceRaw[:])

	var headBuf []byte
	if h, ok := storage.KnownHeadFromContext(ctx); ok && objSize > 0 {
		if int64(len(h)) > objSize {
			h = h[:objSize]
		}
		headBuf = h
	}

	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	lease := &rangeProxyLease{
		nonce:                 nonce,
		size:                  objSize,
		contentType:           "application/octet-stream",
		backend:               backend,
		relPath:               resolvedPath,
		headBuf:               headBuf,
		maxUpstreamChunkBytes: maxUpstreamChunkBytes,
		ctx:                   leaseCtx,
		cancel:                leaseCancel,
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
	if p.srv == nil {
		if err := p.startLocked(); err != nil {
			p.mu.Unlock()
			lease.revoke()
			return "", nil, err
		}
	}
	p.leases[lease.nonce] = lease
	p.mu.Unlock()

	cleanup = func() {
		p.mu.Lock()
		delete(p.leases, lease.nonce)
		p.mu.Unlock()
		lease.revoke()
	}
	return "http://" + p.addr + rangeProxyPathPrefix + lease.nonce, cleanup, nil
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
	old, srv := p.leases, p.srv
	p.leases = nil
	p.mu.Unlock()

	for _, lease := range old {
		lease.revoke()
	}
	if srv != nil {
		return srv.Close()
	}
	return nil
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

func (p *LoopbackRangeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !strings.HasPrefix(r.URL.Path, rangeProxyPathPrefix) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	reqNonce := strings.TrimPrefix(r.URL.Path, rangeProxyPathPrefix)
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		const bearerPrefix = "Bearer "
		if !strings.HasPrefix(auth, bearerPrefix) ||
			subtle.ConstantTimeCompare([]byte(strings.TrimSpace(auth[len(bearerPrefix):])), []byte(reqNonce)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}

	lease := p.lookupLease(reqNonce)
	if lease == nil {
		http.Error(w, "forbidden", http.StatusForbidden)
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
			reqCtx, reqCancel := leaseRequestContext(r.Context(), lease.ctx)
			defer reqCancel()
			serveReaderAtRange(reqCtx, w, lease.ra, http.StatusOK, "", 0, lease.size)
			return
		}
		if serveContainedHeadBuf(w, lease.headBuf, http.StatusOK, "", 0, lease.size) {
			return
		}
		reqCtx, reqCancel := leaseRequestContext(r.Context(), lease.ctx)
		defer reqCancel()
		if lease.maxUpstreamChunkBytes > 0 {
			serveChunkedBackendRange(reqCtx, w, lease, http.StatusOK, "", 0, lease.size)
			return
		}
		serveDirectBackendRange(reqCtx, w, lease, http.StatusOK, "", 0, lease.size)
		return
	}

	start, end, ok := ParseSingleByteRange(rangeHdr, lease.size)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", lease.size))
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	length := end - start + 1
	contentRange := fmt.Sprintf("bytes %d-%d/%d", start, end, lease.size)
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Range", contentRange)
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
		return
	}

	if lease.ra != nil {
		reqCtx, reqCancel := leaseRequestContext(r.Context(), lease.ctx)
		defer reqCancel()
		serveReaderAtRange(reqCtx, w, lease.ra, http.StatusPartialContent, contentRange, start, length)
		return
	}
	if serveContainedHeadBuf(w, lease.headBuf, http.StatusPartialContent, contentRange, start, length) {
		return
	}

	reqCtx, reqCancel := leaseRequestContext(r.Context(), lease.ctx)
	defer reqCancel()
	if lease.maxUpstreamChunkBytes > 0 {
		serveChunkedBackendRange(reqCtx, w, lease, http.StatusPartialContent, contentRange, start, length)
		return
	}
	serveDirectBackendRange(reqCtx, w, lease, http.StatusPartialContent, contentRange, start, length)
}

func serveContainedHeadBuf(
	w http.ResponseWriter,
	headBuf []byte,
	statusCode int,
	contentRange string,
	offset, length int64,
) bool {
	if len(headBuf) == 0 || offset < 0 || length <= 0 {
		return false
	}
	headLen := int64(len(headBuf))
	if offset+length > headLen {
		return false
	}
	if contentRange != "" {
		w.Header().Set("Content-Range", contentRange)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(statusCode)
	_, _ = w.Write(headBuf[offset : offset+length])
	return true
}

func serveDirectBackendRange(
	ctx context.Context,
	w http.ResponseWriter,
	lease *rangeProxyLease,
	statusCode int,
	contentRange string,
	offset, length int64,
) {
	var prefix []byte
	cur := offset
	rem := length
	if headLen := int64(len(lease.headBuf)); headLen > 0 && cur < headLen {
		prefix = lease.headBuf[cur:]
		cur = headLen
		rem -= int64(len(prefix))
	}
	rc, err := lease.backend.OpenRange(ctx, lease.relPath, cur, rem)
	if err != nil {
		writeBridgeUpstreamError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()

	if contentRange != "" {
		w.Header().Set("Content-Range", contentRange)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(statusCode)
	if len(prefix) > 0 {
		if _, err := w.Write(prefix); err != nil {
			return
		}
	}
	copyBridgeStream(w, io.LimitReader(rc, rem))
}

func serveChunkedBackendRange(
	ctx context.Context,
	w http.ResponseWriter,
	lease *rangeProxyLease,
	statusCode int,
	contentRange string,
	offset, length int64,
) {
	bufPtr := remoteRangeBridgeBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer remoteRangeBridgeBufPool.Put(bufPtr)

	flusher, _ := w.(http.Flusher)
	chunkSize := lease.maxUpstreamChunkBytes
	if chunkSize <= 0 {
		chunkSize = DefaultRemoteRandomSeekChunkBytes
	}

	var pendingPrefix []byte
	cur := offset
	rem := length
	if headLen := int64(len(lease.headBuf)); headLen > 0 && cur < headLen {
		pendingPrefix = lease.headBuf[cur:]
		cur = headLen
		rem -= int64(len(pendingPrefix))
	}
	headersWritten := false
	for rem > 0 {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		want := min(rem, chunkSize)
		rc, err := lease.backend.OpenRange(ctx, lease.relPath, cur, want)
		if err != nil {
			if !headersWritten {
				writeBridgeUpstreamError(w, err)
			}
			return
		}
		if !headersWritten {
			if contentRange != "" {
				w.Header().Set("Content-Range", contentRange)
			}
			w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
			w.WriteHeader(statusCode)
			headersWritten = true
			if len(pendingPrefix) > 0 {
				if _, wErr := w.Write(pendingPrefix); wErr != nil {
					_ = rc.Close()
					return
				}
				pendingPrefix = nil
			}
		}

		copied, copyErr := io.CopyBuffer(w, io.LimitReader(rc, want), buf)
		_ = rc.Close()
		cur += copied
		rem -= copied
		if copyErr != nil || copied < want {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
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
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, ErrAssetNotFound) {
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

func serveReaderAtRange(
	ctx context.Context,
	w http.ResponseWriter,
	ra io.ReaderAt,
	statusCode int,
	contentRange string,
	offset, length int64,
) {
	sr, hasSpan := ra.(SpanReader)
	var (
		buf        []byte
		cra        ContextReaderAt
		hasCtxRead bool
	)
	if !hasSpan {
		bufPtr := remoteRangeBridgeBufPool.Get().(*[]byte)
		buf = *bufPtr
		defer remoteRangeBridgeBufPool.Put(bufPtr)
		cra, hasCtxRead = ra.(ContextReaderAt)
	}

	cur := offset
	rem := length
	headersWritten := false
	for rem > 0 {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		var (
			chunk []byte
			rerr  error
		)
		if hasSpan {
			// Clamp each span to the current 64 KiB page boundary so cached
			// page-aligned readers return direct zero-copy slices without assembly.
			want := int64(remoteRangeBridgeCopyBufBytes)
			if remInPage := want - (cur % want); remInPage < want {
				want = remInPage
			}
			if want > rem {
				want = rem
			}
			chunk, rerr = sr.ReadSpanContext(ctx, cur, want)
		} else {
			want := int64(len(buf))
			if want > rem {
				want = rem
			}
			var n int
			if hasCtxRead {
				n, rerr = cra.ReadAtContext(ctx, buf[:want], cur)
			} else {
				n, rerr = ra.ReadAt(buf[:want], cur)
			}
			chunk = buf[:n]
		}
		n := len(chunk)
		if !headersWritten {
			// Read and validate the first chunk before committing 200/206 +
			// Content-Length so upstream 404/502 failures return proper HTTP
			// errors instead of truncated success responses.
			if rerr != nil && (!errors.Is(rerr, io.EOF) || int64(n) < rem) {
				if ctx != nil && ctx.Err() != nil {
					return
				}
				writeBridgeUpstreamError(w, rerr)
				return
			}
			if n == 0 {
				writeBridgeUpstreamError(w, io.ErrUnexpectedEOF)
				return
			}
			if contentRange != "" {
				w.Header().Set("Content-Range", contentRange)
			}
			w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
			w.WriteHeader(statusCode)
			headersWritten = true
		}
		if n > 0 {
			if _, werr := w.Write(chunk); werr != nil {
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
