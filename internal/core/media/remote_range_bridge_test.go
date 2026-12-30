package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/platform/netguard"
	"github.com/moooyo/goby/internal/platform/storage"
)

func newTestLoopbackS3Server(t *testing.T, bucket, objKey string, payload []byte) *httptest.Server {
	t.Helper()
	wantPath := "/" + bucket + "/" + objKey
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wantPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"test-etag"`)
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		if rng := r.Header.Get("Range"); rng != "" {
			start, end, ok := ParseSingleByteRange(rng, int64(len(payload)))
			if !ok {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(payload)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			slice := payload[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(slice)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRemoteRangeBridge_HeadGetRangeAndInvalidNonce(t *testing.T) {
	payload := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz")
	s3Srv := newTestLoopbackS3Server(t, "media-bkt", "movies/clip.mkv", payload)

	s3Backend, err := storage.NewS3Backend(storage.S3Config{
		Bucket:          "media-bkt",
		Endpoint:        s3Srv.URL,
		Region:          "us-east-1",
		AccessKeyID:     "test-ak",
		SecretAccessKey: "test-sk",
		UsePathStyle:    true,
		MaxRetries:      -1,
		NetguardOpts:    &netguard.Options{AllowLoopback: true, AllowPrivate: true},
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}
	defer func() { _ = s3Backend.Close() }()

	bridge := new(LoopbackRangeProxy)
	t.Cleanup(func() { _ = bridge.Close() })

	rawURL, release, err := bridge.Register(context.Background(), s3Backend, "movies/clip.mkv")
	if err != nil {
		t.Fatalf("bridge.Register: %v", err)
	}
	if bridge.ActiveLeases() != 1 {
		t.Fatalf("ActiveLeases = %d, want 1", bridge.ActiveLeases())
	}
	if !strings.HasPrefix(rawURL, "http://127.0.0.1:") || !strings.Contains(rawURL, rangeProxyPathPrefix) {
		t.Fatalf("unexpected bridge URL: %q", rawURL)
	}

	client := &http.Client{CheckRedirect: netguard.DisableRedirects}

	// 1. HEAD full
	headReq, _ := http.NewRequest(http.MethodHead, rawURL, nil)
	headResp, err := client.Do(headReq)
	if err != nil {
		t.Fatalf("HEAD: %v", err)
	}
	headBody, _ := io.ReadAll(headResp.Body)
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", headResp.StatusCode)
	}
	if got := headResp.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", got)
	}
	if got := headResp.Header.Get("Content-Length"); got != strconv.Itoa(len(payload)) {
		t.Fatalf("HEAD Content-Length = %q, want %d", got, len(payload))
	}
	if len(headBody) != 0 {
		t.Fatalf("HEAD body len = %d, want 0", len(headBody))
	}

	// 2. GET full
	getResp, err := client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET full: %v", err)
	}
	getBody, err := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if err != nil {
		t.Fatalf("read GET full: %v", err)
	}
	if getResp.StatusCode != http.StatusOK || string(getBody) != string(payload) {
		t.Fatalf("GET full = (%d, %q), want (200, %q)", getResp.StatusCode, string(getBody), string(payload))
	}

	// 3. GET bounded Range: bytes=10-25
	rangeReq, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	rangeReq.Header.Set("Range", "bytes=10-25")
	rangeResp, err := client.Do(rangeReq)
	if err != nil {
		t.Fatalf("GET range 10-25: %v", err)
	}
	rangeBody, err := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if err != nil {
		t.Fatalf("read range body: %v", err)
	}
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range 10-25 status = %d, want 206", rangeResp.StatusCode)
	}
	wantCR := fmt.Sprintf("bytes 10-25/%d", len(payload))
	if got := rangeResp.Header.Get("Content-Range"); got != wantCR {
		t.Fatalf("Content-Range = %q, want %q", got, wantCR)
	}
	if got := rangeResp.Header.Get("Content-Length"); got != "16" {
		t.Fatalf("Content-Length = %q, want 16", got)
	}
	if string(rangeBody) != string(payload[10:26]) {
		t.Fatalf("range 10-25 body = %q, want %q", string(rangeBody), string(payload[10:26]))
	}

	// 4. GET open-ended Range: bytes=50-
	openReq, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	openReq.Header.Set("Range", "bytes=50-")
	openResp, err := client.Do(openReq)
	if err != nil {
		t.Fatalf("GET range 50-: %v", err)
	}
	openBody, _ := io.ReadAll(openResp.Body)
	_ = openResp.Body.Close()
	if openResp.StatusCode != http.StatusPartialContent || string(openBody) != string(payload[50:]) {
		t.Fatalf("range 50- = (%d, %q), want (206, %q)", openResp.StatusCode, string(openBody), string(payload[50:]))
	}

	// 5. GET unsatisfiable Range -> 416
	badRangeReq, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	badRangeReq.Header.Set("Range", "bytes=9999-10000")
	badRangeResp, err := client.Do(badRangeReq)
	if err != nil {
		t.Fatalf("GET bad range: %v", err)
	}
	_ = badRangeResp.Body.Close()
	if badRangeResp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("bad range status = %d, want 416", badRangeResp.StatusCode)
	}

	// 6. Invalid nonce / unknown path -> 403
	baseAddr := "http://" + bridge.addr
	for _, badPath := range []string{
		rangeProxyPathPrefix + strings.Repeat("0", remoteRangeBridgeNonceBytes*2),
		rangeProxyPathPrefix + "short-nonce",
		"/other/path",
	} {
		resp, err := client.Get(baseAddr + badPath)
		if err != nil {
			t.Fatalf("GET %s: %v", badPath, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s status = %d, want 403", badPath, resp.StatusCode)
		}
	}

	// 7. Disallowed method -> 405
	postResp, err := client.Post(rawURL, "application/octet-stream", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", postResp.StatusCode)
	}

	// 8. Release revokes lease immediately -> 403
	release()
	if bridge.ActiveLeases() != 0 {
		t.Fatalf("ActiveLeases after release = %d, want 0", bridge.ActiveLeases())
	}
	revokedResp, err := client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET after release: %v", err)
	}
	_ = revokedResp.Body.Close()
	if revokedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET after release status = %d, want 403", revokedResp.StatusCode)
	}
}

func TestRemoteRangeBridge_BlocksUpstreamRedirectViaNetguard(t *testing.T) {
	var trapHit atomic.Bool
	imdsTrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trapHit.Store(true)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "SECRET-IMDS-CREDENTIALS")
	}))
	defer imdsTrap.Close()

	// Compromised S3 endpoint: allows HEAD (Stat) so a lease is registered,
	// then redirects GET/Range GET to the internal trap URL.
	s3Redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "64")
			w.Header().Set("ETag", `"redir-etag"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, imdsTrap.URL+"/latest/meta-data/", http.StatusFound)
	}))
	defer s3Redirector.Close()

	// Use S3Backend's default netguard-enforced HTTP client (HTTPClient == nil).
	s3Backend, err := storage.NewS3Backend(storage.S3Config{
		Bucket:          "redir-bucket",
		Endpoint:        s3Redirector.URL,
		Region:          "us-east-1",
		AccessKeyID:     "test-ak",
		SecretAccessKey: "test-sk",
		UsePathStyle:    true,
		MaxRetries:      -1,
		NetguardOpts:    &netguard.Options{AllowLoopback: true, AllowPrivate: true},
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}
	defer func() { _ = s3Backend.Close() }()

	bridge := new(LoopbackRangeProxy)
	t.Cleanup(func() { _ = bridge.Close() })

	rawURL, release, err := bridge.Register(context.Background(), s3Backend, "movies/clip.mkv")
	if err != nil {
		t.Fatalf("bridge.Register: %v", err)
	}
	defer release()

	req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req.Header.Set("Range", "bytes=0-15")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("bridge range GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("redirected upstream status = %d (body=%q), want 502 Bad Gateway", resp.StatusCode, string(body))
	}
	if strings.Contains(string(body), "SECRET-IMDS") {
		t.Fatalf("redirect trap payload leaked through bridge: %q", string(body))
	}
	if trapHit.Load() {
		t.Fatal("upstream 302 redirect was followed to trap server; netguard.DisableRedirects did not block it")
	}
}

func TestOpenRustMediaJobInput_RoutesRemoteS3AndWebDAVThroughLoopbackBridge(t *testing.T) {
	bridge := new(LoopbackRangeProxy)
	t.Cleanup(func() { _ = bridge.Close() })
	payload := []byte("goby-remote-object-zero-tmp-download-payload")

	t.Run("S3Backend uses loopback bridge instead of external presigned URL or /tmp", func(t *testing.T) {
		s3Srv := newTestLoopbackS3Server(t, "job-bkt", "shows/ep1.mkv", payload)
		s3Backend, err := storage.NewS3Backend(storage.S3Config{
			Bucket:          "job-bkt",
			Endpoint:        s3Srv.URL,
			Region:          "us-east-1",
			AccessKeyID:     "test-ak",
			SecretAccessKey: "test-sk",
			UsePathStyle:    true,
			MaxRetries:      -1,
			NetguardOpts:    &netguard.Options{AllowLoopback: true, AllowPrivate: true},
		})
		if err != nil {
			t.Fatalf("NewS3Backend: %v", err)
		}
		defer func() { _ = s3Backend.Close() }()

		inFile, rangeURL, cleanup, err := openRustMediaJobInput(context.Background(), bridge, s3Backend, "shows/ep1.mkv")
		if err != nil {
			t.Fatalf("openRustMediaJobInput(S3): %v", err)
		}
		if inFile != nil {
			cleanup()
			t.Fatalf("expected nil inFile (no /tmp download), got %v", inFile.Name())
		}
		if !netguard.IsLoopbackURL(rangeURL) || !strings.Contains(rangeURL, rangeProxyPathPrefix) {
			cleanup()
			t.Fatalf("expected loopback bridge URL, got %q", rangeURL)
		}
		if strings.Contains(rangeURL, "X-Amz-Signature") || strings.HasPrefix(rangeURL, s3Srv.URL) {
			cleanup()
			t.Fatalf("raw S3/presigned URL leaked to worker: %q", rangeURL)
		}

		req, _ := http.NewRequest(http.MethodGet, rangeURL, nil)
		req.Header.Set("Range", "bytes=5-10")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cleanup()
			t.Fatalf("range GET: %v", err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent || string(got) != "remote" {
			cleanup()
			t.Fatalf("range GET = (%d, %q), want (206, %q)", resp.StatusCode, string(got), "remote")
		}

		cleanup()
		afterResp, err := http.Get(rangeURL)
		if err != nil {
			t.Fatalf("GET after cleanup: %v", err)
		}
		_ = afterResp.Body.Close()
		if afterResp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET after cleanup status = %d, want 403", afterResp.StatusCode)
		}
	})

	t.Run("WebDAVBackend uses loopback bridge with zero /tmp download", func(t *testing.T) {
		davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/dav/films/demo.mp4" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Accept-Ranges", "bytes")
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				w.WriteHeader(http.StatusOK)
				return
			}
			if rng := r.Header.Get("Range"); rng != "" {
				start, end, ok := ParseSingleByteRange(rng, int64(len(payload)))
				if !ok {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				slice := payload[start : end+1]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
				w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(slice)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		defer davSrv.Close()

		davBackend, err := storage.NewWebDAVBackend(storage.WebDAVConfig{
			BaseURL:      davSrv.URL + "/dav",
			NetguardOpts: &netguard.Options{AllowLoopback: true, AllowPrivate: true},
		})
		if err != nil {
			t.Fatalf("NewWebDAVBackend: %v", err)
		}
		defer func() { _ = davBackend.Close() }()

		inFile, rangeURL, cleanup, err := openRustMediaJobInput(context.Background(), bridge, davBackend, "films/demo.mp4")
		if err != nil {
			t.Fatalf("openRustMediaJobInput(WebDAV): %v", err)
		}
		defer cleanup()
		if inFile != nil {
			t.Fatalf("expected nil inFile (no /tmp download), got %v", inFile.Name())
		}
		if !netguard.IsLoopbackURL(rangeURL) || !strings.Contains(rangeURL, rangeProxyPathPrefix) {
			t.Fatalf("expected loopback bridge URL, got %q", rangeURL)
		}

		req, _ := http.NewRequest(http.MethodGet, rangeURL, nil)
		req.Header.Set("Range", "bytes=12-17")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("range GET: %v", err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent || string(got) != "object" {
			t.Fatalf("range GET = (%d, %q), want (206, %q)", resp.StatusCode, string(got), "object")
		}
	})
}

func TestRustRemuxEngine_ResolveInputRejectsNonLoopbackRangeURL(t *testing.T) {
	for _, bad := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"https://s3.amazonaws.com/bucket/clip.mkv",
		"http://10.0.0.5:9000/bucket/clip.mkv",
		"https://127.0.0.1:8080/r/abc",
	} {
		if _, _, _, err := resolveRemuxInput(RustRemuxInput{RangeURL: bad}); !errors.Is(err, netguard.ErrBlockedAddress) {
			t.Fatalf("resolveInput(%q) err = %v, want netguard.ErrBlockedAddress", bad, err)
		}
	}

	inFile, mode, urlOut, err := resolveRemuxInput(RustRemuxInput{RangeURL: "http://127.0.0.1:18080/r/abc"})
	if err != nil {
		t.Fatalf("resolveInput(loopback): %v", err)
	}
	if inFile != nil || mode != "range_url" || urlOut != "http://127.0.0.1:18080/r/abc" {
		t.Fatalf("resolveInput(loopback) = (%v, %q, %q), want (nil, range_url, http://127.0.0.1:18080/r/abc)", inFile, mode, urlOut)
	}
}

func TestRustMediaProber_RemoteObjectBlockedByNetguard(t *testing.T) {
	s3Backend, err := storage.NewS3Backend(storage.S3Config{
		Bucket:          "imds-bucket",
		Endpoint:        "http://169.254.169.254",
		Region:          "us-east-1",
		AccessKeyID:     "test-ak",
		SecretAccessKey: "test-sk",
		UsePathStyle:    true,
		MaxRetries:      -1,
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}
	defer func() { _ = s3Backend.Close() }()

	prober := NewRustMediaProber(nil, new(LoopbackRangeProxy), nil)
	_, err = prober.Probe(context.Background(), s3Backend, "movies/clip.mkv")
	if !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Fatalf("Probe(IMDS S3) err = %v, want netguard.ErrBlockedAddress", err)
	}
}

type failingContextReaderAt struct {
	err        error
	blockCh    chan struct{}
	enteredCh  chan struct{}
	canceledCh chan struct{}
	ctxCalled  atomic.Bool
}

func (f *failingContextReaderAt) ReadAt(_ []byte, _ int64) (int, error) {
	return 0, f.err
}

func (f *failingContextReaderAt) ReadAtContext(ctx context.Context, _ []byte, _ int64) (int, error) {
	f.ctxCalled.Store(true)
	if f.enteredCh != nil {
		select {
		case <-f.enteredCh:
		default:
			close(f.enteredCh)
		}
	}
	if f.blockCh != nil {
		select {
		case <-f.blockCh:
		case <-ctx.Done():
			if f.canceledCh != nil {
				select {
				case <-f.canceledCh:
				default:
					close(f.canceledCh)
				}
			}
			return 0, ctx.Err()
		}
	}
	return 0, f.err
}

func TestLoopbackRangeProxy_ReaderAtPreHeaderValidationAndContextCancel(t *testing.T) {
	bridge := new(LoopbackRangeProxy)
	t.Cleanup(func() { _ = bridge.Close() })

	t.Run("not_found_returns_404_not_truncated_206", func(t *testing.T) {
		ra := &failingContextReaderAt{err: storage.ErrNotFound}
		rawURL, cleanup, err := bridge.RegisterReaderAt(ra, 1024, "video/mp4", nil, nil)
		if err != nil {
			t.Fatalf("RegisterReaderAt: %v", err)
		}
		defer cleanup()

		req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
		req.Header.Set("Range", "bytes=0-63")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET range: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (must not commit 206 before first chunk)", resp.StatusCode)
		}
		if !ra.ctxCalled.Load() {
			t.Fatal("expected ReadAtContext to be called")
		}
	})

	t.Run("upstream_io_error_returns_502_not_truncated_206", func(t *testing.T) {
		ra := &failingContextReaderAt{err: errors.New("upstream reset")}
		rawURL, cleanup, err := bridge.RegisterReaderAt(ra, 1024, "video/mp4", nil, nil)
		if err != nil {
			t.Fatalf("RegisterReaderAt: %v", err)
		}
		defer cleanup()

		req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
		req.Header.Set("Range", "bytes=0-63")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET range: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (must not commit 206 before first chunk)", resp.StatusCode)
		}
	})

	t.Run("per_request_cancel_unblocks_ReadAtContext_without_revoking_lease", func(t *testing.T) {
		ra := &failingContextReaderAt{
			err:        errors.New("unreached"),
			blockCh:    make(chan struct{}),
			enteredCh:  make(chan struct{}),
			canceledCh: make(chan struct{}),
		}
		rawURL, cleanup, err := bridge.RegisterReaderAt(ra, 1024, "video/mp4", nil, nil)
		if err != nil {
			t.Fatalf("RegisterReaderAt: %v", err)
		}
		defer cleanup()

		reqCtx, reqCancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		req.Header.Set("Range", "bytes=0-63")

		done := make(chan error, 1)
		go func() {
			resp, rerr := http.DefaultClient.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			done <- rerr
		}()

		select {
		case <-ra.enteredCh:
		case err := <-done:
			t.Fatalf("request exited early: %v", err)
		}
		reqCancel()
		if err := <-done; err == nil {
			t.Fatal("expected canceled client request error")
		}
		<-ra.canceledCh
		if bridge.ActiveLeases() != 1 {
			t.Fatalf("ActiveLeases = %d, want 1 (per-request cancel must not revoke lease)", bridge.ActiveLeases())
		}
	})
}

type spySpanReaderAt struct {
	data         []byte
	spanCalls    atomic.Int32
	readAtCalls  atomic.Int32
	err          error
	maxSpanSeen  atomic.Int64
	pageBoundary int64
}

func (s *spySpanReaderAt) ReadAt(p []byte, off int64) (int, error) {
	s.readAtCalls.Add(1)
	if s.err != nil {
		return 0, s.err
	}
	if off >= int64(len(s.data)) {
		return 0, io.EOF
	}
	n := copy(p, s.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (s *spySpanReaderAt) ReadSpanContext(ctx context.Context, off, length int64) ([]byte, error) {
	s.spanCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	if s.pageBoundary > 0 && off/s.pageBoundary != (off+length-1)/s.pageBoundary {
		return nil, fmt.Errorf("span crossed %d-byte page boundary: off=%d len=%d", s.pageBoundary, off, length)
	}
	if length > s.maxSpanSeen.Load() {
		s.maxSpanSeen.Store(length)
	}
	if off >= int64(len(s.data)) {
		return nil, io.EOF
	}
	end := min(int64(len(s.data)), off+length)
	if end-off < length {
		return s.data[off:end], io.EOF
	}
	return s.data[off:end], nil
}

func TestLoopbackRangeProxy_SpanReaderZeroCopyAndPageAlignment(t *testing.T) {
	var bridge LoopbackRangeProxy
	defer func() { _ = bridge.Close() }()

	payload := make([]byte, (192<<10)+1234) // > 3x 64 KiB pages
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	ra := &spySpanReaderAt{data: payload, pageBoundary: remoteRangeBridgeCopyBufBytes}
	rawURL, cleanup, err := bridge.RegisterReaderAt(ra, int64(len(payload)), "video/mp4", nil, nil)
	if err != nil {
		t.Fatalf("RegisterReaderAt: %v", err)
	}
	defer cleanup()

	// Unaligned range spanning multiple 64 KiB pages must align every ReadSpanContext
	// call inside a single 64 KiB page and never fall back to ReadAt.
	req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=1000-%d", len(payload)-500))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET unaligned range: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	want := payload[1000 : len(payload)-500+1]
	if !bytes.Equal(got, want) {
		t.Fatalf("SpanReader payload mismatch: got %d bytes, want %d", len(got), len(want))
	}
	if ra.readAtCalls.Load() != 0 {
		t.Fatalf("ReadAt called %d times on SpanReader, want 0", ra.readAtCalls.Load())
	}
	if ra.spanCalls.Load() < 3 {
		t.Fatalf("expected >= 3 page-aligned ReadSpanContext calls, got %d", ra.spanCalls.Load())
	}
}

type recordingRangeBackend struct {
	storage.Backend
	data       []byte
	statCalls  atomic.Int64
	maxLenSeen atomic.Int64
	openCalls  atomic.Int64
	totalReq   atomic.Int64
}

func (b *recordingRangeBackend) Stat(_ context.Context, relPath string) (storage.FileEntry, error) {
	b.statCalls.Add(1)
	return storage.FileEntry{RelPath: relPath, Size: int64(len(b.data))}, nil
}

func (b *recordingRangeBackend) OpenRange(_ context.Context, _ string, offset, length int64) (io.ReadCloser, error) {
	b.openCalls.Add(1)
	if length > b.maxLenSeen.Load() {
		b.maxLenSeen.Store(length)
	}
	b.totalReq.Add(length)
	if offset < 0 || offset >= int64(len(b.data)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	end := int64(len(b.data))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(b.data[offset:end])), nil
}

func TestLoopbackRangeProxy_RegisterChunkedBoundsUpstreamRanges(t *testing.T) {
	var bridge LoopbackRangeProxy
	defer func() { _ = bridge.Close() }()

	payload := make([]byte, 1<<20) // 1 MiB
	for i := range payload {
		payload[i] = byte((i*17 + 3) & 0xff)
	}
	be := &recordingRangeBackend{data: payload}

	const chunkBytes int64 = 128 << 10 // 128 KiB
	rawURL, release, err := bridge.RegisterChunked(context.Background(), be, "movies/remux.mkv", chunkBytes)
	if err != nil {
		t.Fatalf("RegisterChunked: %v", err)
	}
	defer release()

	// 1. Open-ended Range ("bytes=100-") must issue bounded <= chunkBytes upstream
	// OpenRange calls while still returning standard HTTP 206 Content-Range and exact bytes.
	req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req.Header.Set("Range", "bytes=100-")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET open-ended range: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	wantCR := fmt.Sprintf("bytes 100-%d/%d", len(payload)-1, len(payload))
	if gotCR := resp.Header.Get("Content-Range"); gotCR != wantCR {
		t.Fatalf("Content-Range = %q, want %q", gotCR, wantCR)
	}
	if !bytes.Equal(got, payload[100:]) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(payload)-100)
	}
	if maxSeen := be.maxLenSeen.Load(); maxSeen > chunkBytes {
		t.Fatalf("upstream OpenRange length = %d, want <= %d", maxSeen, chunkBytes)
	}
	if calls := be.openCalls.Load(); calls != 8 {
		t.Fatalf("upstream OpenRange calls = %d, want 8 for 1 MiB - 100B @ 128 KiB chunks", calls)
	}
}

func TestLoopbackRangeProxy_KnownSizeSkipsStat(t *testing.T) {
	var bridge LoopbackRangeProxy
	defer func() { _ = bridge.Close() }()

	payload := []byte("goby-known-size-zero-stat-range-bridge-payload-0123456789")
	be := &recordingRangeBackend{data: payload}

	// 1. RegisterChunkedWithSize issues 0 Stat calls and serves exact ranges.
	rawURL1, rel1, err := bridge.RegisterChunkedWithSize(context.Background(), be, "movies/ep01.mkv", int64(len(payload)), 64<<10)
	if err != nil {
		t.Fatalf("RegisterChunkedWithSize: %v", err)
	}
	defer rel1()

	req1, _ := http.NewRequest(http.MethodGet, rawURL1, nil)
	req1.Header.Set("Range", "bytes=5-14")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("GET range 1: %v", err)
	}
	got1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusPartialContent || string(got1) != "known-size" {
		t.Fatalf("range 1 = (%d, %q), want (206, known-size)", resp1.StatusCode, string(got1))
	}

	// 2. RegisterChunked with storage.WithKnownSize context issues 0 Stat calls.
	sizedCtx := storage.WithKnownSize(context.Background(), int64(len(payload)))
	rawURL2, rel2, err := bridge.RegisterChunked(sizedCtx, be, "movies/ep01.mkv", 64<<10)
	if err != nil {
		t.Fatalf("RegisterChunked(WithKnownSize): %v", err)
	}
	defer rel2()

	req2, _ := http.NewRequest(http.MethodGet, rawURL2, nil)
	req2.Header.Set("Range", "bytes=16-24")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("GET range 2: %v", err)
	}
	got2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusPartialContent || string(got2) != "zero-stat" {
		t.Fatalf("range 2 = (%d, %q), want (206, zero-stat)", resp2.StatusCode, string(got2))
	}

	// 3. Register with storage.WithKnownSize context also issues 0 Stat calls.
	rawURL3, rel3, err := bridge.Register(sizedCtx, be, "movies/ep01.mkv")
	if err != nil {
		t.Fatalf("Register(WithKnownSize): %v", err)
	}
	defer rel3()
	resp3, err := http.Get(rawURL3)
	if err != nil {
		t.Fatalf("GET full 3: %v", err)
	}
	got3, _ := io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK || !bytes.Equal(got3, payload) {
		t.Fatalf("GET full 3 = (%d, %q), want (200, %q)", resp3.StatusCode, string(got3), string(payload))
	}

	if got := be.statCalls.Load(); got != 0 {
		t.Fatalf("backend.Stat calls = %d, want 0", got)
	}

	// 4. Path validation and cold-origin guard still enforced when skipping Stat.
	if _, _, err := bridge.RegisterChunkedWithSize(context.Background(), be, "../escape.mkv", 10, 64<<10); !errors.Is(err, storage.ErrInvalidPath) {
		t.Fatalf("invalid path err = %v, want ErrInvalidPath", err)
	}
	if _, _, err := bridge.RegisterChunkedWithSize(storage.WithColdOriginDenied(context.Background()), be, "movies/ep01.mkv", 10, 64<<10); !errors.Is(err, storage.ErrColdOriginDenied) {
		t.Fatalf("cold origin err = %v, want ErrColdOriginDenied", err)
	}
}

