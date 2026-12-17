package media

import (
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
			start, end, ok := parseRemoteByteRange(rng, int64(len(payload)))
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

	bridge, err := newRemoteRangeBridge()
	if err != nil {
		t.Fatalf("newRemoteRangeBridge: %v", err)
	}
	defer func() { _ = bridge.Close() }()

	rawURL, release, err := bridge.Register(context.Background(), s3Backend, "movies/clip.mkv")
	if err != nil {
		t.Fatalf("bridge.Register: %v", err)
	}
	if bridge.ActiveLeases() != 1 {
		t.Fatalf("ActiveLeases = %d, want 1", bridge.ActiveLeases())
	}
	if !strings.HasPrefix(rawURL, "http://127.0.0.1:") || !strings.Contains(rawURL, remoteRangeBridgePathPrefix) {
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

	// 6. Invalid nonce / unknown path -> 404
	baseAddr := "http://" + bridge.addr
	for _, badPath := range []string{
		"/r/" + strings.Repeat("0", remoteRangeBridgeNonceBytes*2),
		"/r/short-nonce",
		"/other/path",
	} {
		resp, err := client.Get(baseAddr + badPath)
		if err != nil {
			t.Fatalf("GET %s: %v", badPath, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", badPath, resp.StatusCode)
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

	// 8. Release revokes lease immediately -> 404
	release()
	if bridge.ActiveLeases() != 0 {
		t.Fatalf("ActiveLeases after release = %d, want 0", bridge.ActiveLeases())
	}
	revokedResp, err := client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET after release: %v", err)
	}
	_ = revokedResp.Body.Close()
	if revokedResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET after release status = %d, want 404", revokedResp.StatusCode)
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

	bridge, err := newRemoteRangeBridge()
	if err != nil {
		t.Fatalf("newRemoteRangeBridge: %v", err)
	}
	defer func() { _ = bridge.Close() }()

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

		inFile, rangeURL, cleanup, err := openRustMediaJobInput(context.Background(), s3Backend, "shows/ep1.mkv")
		if err != nil {
			t.Fatalf("openRustMediaJobInput(S3): %v", err)
		}
		if inFile != nil {
			cleanup()
			t.Fatalf("expected nil inFile (no /tmp download), got %v", inFile.Name())
		}
		if !netguard.IsLoopbackURL(rangeURL) || !strings.Contains(rangeURL, remoteRangeBridgePathPrefix) {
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
		if afterResp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET after cleanup status = %d, want 404", afterResp.StatusCode)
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
				start, end, ok := parseRemoteByteRange(rng, int64(len(payload)))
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

		inFile, rangeURL, cleanup, err := openRustMediaJobInput(context.Background(), davBackend, "films/demo.mp4")
		if err != nil {
			t.Fatalf("openRustMediaJobInput(WebDAV): %v", err)
		}
		defer cleanup()
		if inFile != nil {
			t.Fatalf("expected nil inFile (no /tmp download), got %v", inFile.Name())
		}
		if !netguard.IsLoopbackURL(rangeURL) || !strings.Contains(rangeURL, remoteRangeBridgePathPrefix) {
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
	eng := NewRustRemuxEngine(nil)
	ctx := context.Background()

	for _, bad := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"https://s3.amazonaws.com/bucket/clip.mkv",
		"http://10.0.0.5:9000/bucket/clip.mkv",
		"https://127.0.0.1:8080/r/abc",
	} {
		if _, _, _, _, err := eng.resolveInput(ctx, RustRemuxInput{RangeURL: bad}); !errors.Is(err, netguard.ErrBlockedAddress) {
			t.Fatalf("resolveInput(%q) err = %v, want netguard.ErrBlockedAddress", bad, err)
		}
	}

	inFile, mode, urlOut, cleanup, err := eng.resolveInput(ctx, RustRemuxInput{RangeURL: "http://127.0.0.1:18080/r/abc"})
	if err != nil {
		t.Fatalf("resolveInput(loopback): %v", err)
	}
	defer cleanup()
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

	prober := NewRustMediaProber(nil, nil)
	_, err = prober.Probe(context.Background(), s3Backend, "movies/clip.mkv")
	if !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Fatalf("Probe(IMDS S3) err = %v, want netguard.ErrBlockedAddress", err)
	}
}
