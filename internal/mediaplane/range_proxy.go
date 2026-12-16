package mediaplane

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
	rangeProxyPathPrefix    = "/range/"
	rangeProxyNonceBytes    = 32 // 256-bit single-use job nonce
	rangeProxyCopyBufBytes  = 64 << 10
	rangeProxyHeaderTimeout = 5 * time.Second
)

var rangeProxyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, rangeProxyCopyBufBytes)
		return &buf
	},
}

type rangeProxyLease struct {
	nonce       string
	size        int64
	contentType string
	ra          io.ReaderAt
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

// loopbackRangeProxy is a service-owned 127.0.0.1 HTTP/1.1 Range server that
// exposes remote (S3/WebDAV/non-POSIX) storage assets backed directly by
// BlockReadAheadCache to local Rust libavformat workers via InputModeRangeURL,
// eliminating Go fMP4 re-muxing and io.Pipe double-copies.
type loopbackRangeProxy struct {
	ln   net.Listener
	srv  *http.Server
	addr string

	mu     sync.RWMutex
	closed bool
	leases map[string]*rangeProxyLease
}

func newLoopbackRangeProxy() (*loopbackRangeProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("mediaplane: listen loopback range proxy: %w", err)
	}
	p := &loopbackRangeProxy{
		ln:     ln,
		addr:   ln.Addr().String(),
		leases: make(map[string]*rangeProxyLease),
	}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: rangeProxyHeaderTimeout,
	}
	go func() {
		_ = p.srv.Serve(ln)
	}()
	return p, nil
}

func (p *loopbackRangeProxy) Register(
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
		return "", nil, ErrInvalidRequest
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	var nonceRaw [rangeProxyNonceBytes]byte
	if _, err := rand.Read(nonceRaw[:]); err != nil {
		if cancel != nil {
			cancel()
		}
		if closeReader != nil {
			_ = closeReader()
		}
		return "", nil, fmt.Errorf("mediaplane: generate range proxy nonce: %w", err)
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

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		lease.revoke()
		return "", nil, errors.New("mediaplane: loopback range proxy closed")
	}
	p.leases[nonce] = lease
	p.mu.Unlock()

	var once sync.Once
	cleanup = func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.leases, nonce)
			p.mu.Unlock()
			lease.revoke()
		})
	}
	return "http://" + p.addr + rangeProxyPathPrefix + nonce, cleanup, nil
}

func (p *loopbackRangeProxy) ActiveLeases() int {
	if p == nil {
		return 0
	}
	p.mu.RLock()
	n := len(p.leases)
	p.mu.RUnlock()
	return n
}

func (p *loopbackRangeProxy) Close() error {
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

func (p *loopbackRangeProxy) lookupLease(reqNonce string) *rangeProxyLease {
	if len(reqNonce) != rangeProxyNonceBytes*2 {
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

func (p *loopbackRangeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	w.Header().Set("Cache-Control", cacheControlNoStore)

	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	if rangeHdr == "" {
		w.Header().Set("Content-Length", strconv.FormatInt(lease.size, 10))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead || lease.size == 0 {
			return
		}
		streamReaderAtRange(r.Context(), w, lease.ra, 0, lease.size)
		return
	}

	start, end, ok := parseSingleByteRange(rangeHdr, lease.size)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", lease.size))
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	length := end - start + 1
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, lease.size))
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(http.StatusPartialContent)
	if r.Method == http.MethodHead {
		return
	}
	streamReaderAtRange(r.Context(), w, lease.ra, start, length)
}

// parseSingleByteRange parses an RFC 9110 Section 14.1.2 single byte-range
// header ("bytes=start-end", "bytes=start-", or "bytes=-suffix") against size.
func parseSingleByteRange(hdr string, size int64) (start, end int64, ok bool) {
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
		// Suffix byte range: "-N" -> last N bytes.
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

func streamReaderAtRange(ctx context.Context, w http.ResponseWriter, ra io.ReaderAt, offset, length int64) {
	bufPtr := rangeProxyBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer rangeProxyBufPool.Put(bufPtr)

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

// ensureRangeProxy lazily starts the Service's loopback HTTP Range proxy on
// first remote-asset transcode/remux request so POSIX-only deployments never
// bind a loopback socket.
func (s *Service) ensureRangeProxy() (*loopbackRangeProxy, error) {
	if s == nil {
		return nil, ErrInvalidRequest
	}
	if p := s.rangeProxyPtr.Load(); p != nil {
		return p, nil
	}
	s.rangeProxyMu.Lock()
	defer s.rangeProxyMu.Unlock()
	if s.rangeProxyClosed {
		return nil, errors.New("mediaplane: service closed")
	}
	if s.rangeProxy == nil {
		p, err := newLoopbackRangeProxy()
		if err != nil {
			return nil, err
		}
		s.rangeProxy = p
		s.rangeProxyPtr.Store(p)
	}
	return s.rangeProxy, nil
}

// OpenRemoteRangeInput registers a single-use loopback HTTP Range URL backed by
// Service's BlockReadAheadCache (WrapLazyReaderAt) so Rust libavformat can
// seek and demux remote MP4/MKV/exotic assets directly via InputModeRangeURL
// with zero Go fMP4 re-muxing and zero io.Pipe copies.
// Callers must invoke cleanup() once the job finishes or cancels.
func (s *Service) OpenRemoteRangeInput(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
) (rawURL string, cleanup func(), err error) {
	if s == nil || backend == nil || strings.TrimSpace(asset.RelPath) == "" {
		return "", nil, ErrInvalidRequest
	}
	size := asset.FileSize
	if size <= 0 {
		info, serr := backend.Stat(ctx, asset.RelPath)
		if serr != nil {
			return "", nil, mapStorageError(serr)
		}
		size = info.Size
	}

	proxy, err := s.ensureRangeProxy()
	if err != nil {
		return "", nil, err
	}

	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	var (
		ra          io.ReaderAt
		closeReader func() error
	)
	if bc := s.ensureBlockCache(); bc != nil {
		bcra := bc.WrapLazyReaderAt(leaseCtx, asset.AssetID, asset.MediaRevision, size, backend, asset.RelPath)
		ra = wrapContextReaderAt(leaseCtx, bcra)
		closeReader = bcra.Close
	} else {
		rac, openedSize, openErr := backend.OpenReaderAt(leaseCtx, asset.RelPath)
		if openErr != nil {
			leaseCancel()
			return "", nil, mapStorageError(openErr)
		}
		if size <= 0 && openedSize > 0 {
			size = openedSize
		}
		ra = wrapContextReaderAt(leaseCtx, rac)
		closeReader = rac.Close
	}

	return proxy.Register(ra, size, resolveAssetContentType(asset), leaseCancel, closeReader)
}

type contextReaderAt struct {
	ctx context.Context
	r   io.ReaderAt
}

func (c contextReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.ReadAt(p, off)
}

func wrapContextReaderAt(ctx context.Context, r io.ReaderAt) io.ReaderAt {
	if ctx == nil || r == nil {
		return r
	}
	return contextReaderAt{ctx: ctx, r: r}
}
