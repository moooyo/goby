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
	rangeProxyTokenBytes        = 32 // 256-bit per-job capability token
	rangeProxyPathPrefix        = "/range/"
	rangeProxyReadHeaderTimeout = 10 * time.Second
	rangeProxyIdleTimeout       = 30 * time.Second
)

// LoopbackRangeProxy exposes a single read-only storage.Backend object over an
// ephemeral 127.0.0.1:0 HTTP/1.1 Range server authenticated by a per-job
// 256-bit random path token. It enables resident Rust helper jobs (libavformat
// probe, BIF, subtitle extraction, marker detection, and pure-Rust goby-index)
// to perform seekable random-access Range reads against non-POSIX backends
// (S3, WebDAV, MemoryBackend) with zero 32 MiB pipe buffering limits.
type LoopbackRangeProxy struct {
	backend      storage.Backend
	relPath      string
	size         int64
	expectedPath string
	url          string

	ln        net.Listener
	srv       *http.Server
	closeOnce sync.Once
	closeErr  error
}

// OpenRangeProxy starts a single-file LoopbackRangeProxy bound strictly to
// 127.0.0.1:0 for (backend, relPath) and returns its ephemeral range URL,
// authoritative object size, and idempotent closeFn.
func OpenRangeProxy(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
) (rangeURL string, size int64, closeFn func(), err error) {
	proxy, err := NewLoopbackRangeProxy(ctx, backend, relPath)
	if err != nil {
		return "", 0, nil, err
	}
	return proxy.URL(), proxy.Size(), func() { _ = proxy.Close() }, nil
}

// NewLoopbackRangeProxy validates (backend, relPath) via Stat and starts an
// ephemeral 127.0.0.1:0 HTTP Range server scoped exclusively to that file.
func NewLoopbackRangeProxy(ctx context.Context, backend storage.Backend, relPath string) (*LoopbackRangeProxy, error) {
	if backend == nil {
		return nil, errors.New("range_proxy: nil storage backend")
	}
	cleanRel, err := storage.CleanRelPath(strings.TrimSpace(relPath))
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	st, err := backend.Stat(ctx, cleanRel)
	if err != nil {
		return nil, err
	}
	if st.IsDir {
		return nil, fmt.Errorf("%w: %q is a directory", storage.ErrInvalidPath, cleanRel)
	}

	var tokenRaw [rangeProxyTokenBytes]byte
	if _, err := rand.Read(tokenRaw[:]); err != nil {
		return nil, fmt.Errorf("range_proxy: generate token: %w", err)
	}
	tokenHex := hex.EncodeToString(tokenRaw[:])
	expectedPath := rangeProxyPathPrefix + tokenHex

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("range_proxy: listen loopback: %w", err)
	}

	p := &LoopbackRangeProxy{
		backend:      backend,
		relPath:      cleanRel,
		size:         st.Size,
		expectedPath: expectedPath,
		url:          "http://" + ln.Addr().String() + expectedPath,
		ln:           ln,
	}
	p.srv = &http.Server{
		Handler:           http.HandlerFunc(p.serveHTTP),
		ReadHeaderTimeout: rangeProxyReadHeaderTimeout,
		IdleTimeout:       rangeProxyIdleTimeout,
	}

	go func() {
		_ = p.srv.Serve(ln)
	}()

	return p, nil
}

// URL returns the ephemeral loopback range URL (http://127.0.0.1:<port>/range/<token>).
func (p *LoopbackRangeProxy) URL() string {
	if p == nil {
		return ""
	}
	return p.url
}

// Size returns the authoritative object size in bytes obtained at proxy creation.
func (p *LoopbackRangeProxy) Size() int64 {
	if p == nil {
		return 0
	}
	return p.size
}

// Close immediately shuts down the ephemeral HTTP listener and closes active connections.
func (p *LoopbackRangeProxy) Close() error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		if p.srv != nil {
			p.closeErr = p.srv.Close()
		}
		if p.ln != nil {
			_ = p.ln.Close()
		}
	})
	return p.closeErr
}

func (p *LoopbackRangeProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.URL.Path), []byte(p.expectedPath)) != 1 {
		if strings.HasPrefix(r.URL.Path, rangeProxyPathPrefix) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(p.size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	if rangeHdr == "" {
		if p.size == 0 {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		rc, err := p.backend.OpenRange(r.Context(), p.relPath, 0, p.size)
		if err != nil {
			writeRangeProxyError(w, err)
			return
		}
		defer func() { _ = rc.Close() }()
		w.Header().Set("Content-Length", strconv.FormatInt(p.size, 10))
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, io.LimitReader(rc, p.size))
		return
	}

	start, end, ok := parseSingleByteRange(rangeHdr, p.size)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", p.size))
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	wantLen := end - start + 1
	rc, err := p.backend.OpenRange(r.Context(), p.relPath, start, wantLen)
	if err != nil {
		writeRangeProxyError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, p.size))
	w.Header().Set("Content-Length", strconv.FormatInt(wantLen, 10))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = io.Copy(w, io.LimitReader(rc, wantLen))
}

func parseSingleByteRange(header string, size int64) (start, end int64, ok bool) {
	if size <= 0 {
		return 0, 0, false
	}
	if !strings.HasPrefix(header, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(header, "bytes="))
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	rawStart, rawEnd, hasDash := strings.Cut(spec, "-")
	if !hasDash {
		return 0, 0, false
	}
	rawStart = strings.TrimSpace(rawStart)
	rawEnd = strings.TrimSpace(rawEnd)

	if rawStart == "" {
		// Suffix byte-range: bytes=-N
		suffix, err := strconv.ParseInt(rawEnd, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false
		}
		if suffix >= size {
			return 0, size - 1, true
		}
		return size - suffix, size - 1, true
	}

	s, err := strconv.ParseInt(rawStart, 10, 64)
	if err != nil || s < 0 || s >= size {
		return 0, 0, false
	}
	if rawEnd == "" {
		return s, size - 1, true
	}
	e, err := strconv.ParseInt(rawEnd, 10, 64)
	if err != nil || e < s {
		return 0, 0, false
	}
	if e >= size {
		e = size - 1
	}
	return s, e, true
}

func writeRangeProxyError(w http.ResponseWriter, err error) {
	if errors.Is(err, storage.ErrNotFound) {
		http.NotFound(w, nil)
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		http.Error(w, "request canceled", http.StatusGatewayTimeout)
		return
	}
	http.Error(w, "backend read error", http.StatusBadGateway)
}
