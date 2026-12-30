package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestPlaybackAndBackgroundShareRangeListener(t *testing.T) {
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movie.mp4": []byte("0123456789")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	svc, err := NewService(Config{Signer: newTestSigner(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	proxy := svc.RangeProxy()
	bgURL, releaseBG, err := proxy.Register(t.Context(), backend, "movie.mp4")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseBG)
	fgURL, releaseFG, err := svc.OpenRemoteRangeInput(t.Context(), AssetMeta{AssetID: 1, MediaRevision: 1, RelPath: "movie.mp4"}, backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseFG)
	bg, _ := url.Parse(bgURL)
	fg, _ := url.Parse(fgURL)
	if bg.Host != fg.Host || bg.Path == fg.Path || proxy.ActiveLeases() != 2 {
		t.Fatalf("expected two separate leases on one listener, got %s and %s", bg.Host, fg.Host)
	}
	releaseBG()
	if n := proxy.ActiveLeases(); n != 1 {
		t.Fatalf("closing background input left %d leases, want 1", n)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	if proxy.ActiveLeases() != 0 {
		t.Fatal("closing the media service must revoke all worker leases")
	}
}

type rangeProxyCountingBackend struct {
	storage.Backend
	rangeCalls atomic.Int64
	raCalls    atomic.Int64
}

func (b *rangeProxyCountingBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	b.rangeCalls.Add(1)
	return b.Backend.OpenRange(ctx, relPath, offset, length)
}

func (b *rangeProxyCountingBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	b.raCalls.Add(1)
	return b.Backend.OpenReaderAt(ctx, relPath)
}

func TestLoopbackRangeProxy_HTTPMethodsRangesAuthAndLeaseCleanup(t *testing.T) {
	payload := make([]byte, 256*1024+137)
	for i := range payload {
		payload[i] = byte((i*31 + 17) & 0xFF)
	}

	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/remote.mp4": payload,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	counting := &rangeProxyCountingBackend{Backend: mem}
	svc, err := NewService(Config{
		Signer: newTestSigner(t),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	asset := AssetMeta{
		AssetID:       777,
		MediaRevision: 3,
		RelPath:       "movies/remote.mp4",
		FileSize:      int64(len(payload)),
		Container:     "mp4",
	}

	rawURL, cleanup, err := svc.OpenRemoteRangeInput(context.Background(), asset, counting)
	if err != nil {
		t.Fatalf("OpenRemoteRangeInput: %v", err)
	}
	defer cleanup()

	if !strings.HasPrefix(rawURL, "http://127.0.0.1:") || !strings.Contains(rawURL, "/range/") {
		t.Fatalf("unexpected loopback range proxy URL: %q", rawURL)
	}
	if got := svc.RangeProxy().ActiveLeases(); got != 1 {
		t.Fatalf("ActiveLeases = %d, want 1", got)
	}

	client := &http.Client{}

	// 1. HEAD request returns 200 OK, Accept-Ranges: bytes, exact Content-Length, empty body.
	req, _ := http.NewRequest(http.MethodHead, rawURL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HEAD: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD Accept-Ranges = %q, want bytes", resp.Header.Get("Accept-Ranges"))
	}
	if resp.ContentLength != int64(len(payload)) {
		t.Fatalf("HEAD Content-Length = %d, want %d", resp.ContentLength, len(payload))
	}
	if len(body) != 0 {
		t.Fatalf("HEAD body len = %d, want 0", len(body))
	}

	// 2. Full GET returns 200 OK with exact payload.
	resp, err = client.Get(rawURL)
	if err != nil {
		t.Fatalf("full GET: %v", err)
	}
	fullBody, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read full GET body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("full GET status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(fullBody, payload) {
		t.Fatalf("full GET payload mismatch (got %d bytes, want %d)", len(fullBody), len(payload))
	}

	// 3. 206 Partial Content for explicit [start-end], open-ended [start-], clamped [start-huge], and suffix [-N].
	rangeCases := []struct {
		name      string
		hdr       string
		wantStart int64
		wantEnd   int64
	}{
		{"explicit_mid", "bytes=1024-8191", 1024, 8191},
		{"single_byte", "bytes=0-0", 0, 0},
		{"open_ended", fmt.Sprintf("bytes=%d-", len(payload)-512), int64(len(payload) - 512), int64(len(payload) - 1)},
		{"clamped_end", fmt.Sprintf("bytes=%d-%d", len(payload)-64, len(payload)+9999), int64(len(payload) - 64), int64(len(payload) - 1)},
		{"suffix", "bytes=-256", int64(len(payload) - 256), int64(len(payload) - 1)},
		{"suffix_larger_than_file", fmt.Sprintf("bytes=-%d", len(payload)+100), 0, int64(len(payload) - 1)},
	}
	for _, tc := range rangeCases {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := http.NewRequest(http.MethodGet, rawURL, nil)
			r.Header.Set("Range", tc.hdr)
			res, err := client.Do(r)
			if err != nil {
				t.Fatalf("GET %s: %v", tc.hdr, err)
			}
			got, rerr := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if rerr != nil {
				t.Fatalf("read body: %v", rerr)
			}
			if res.StatusCode != http.StatusPartialContent {
				t.Fatalf("status = %d, want 206", res.StatusCode)
			}
			wantCR := fmt.Sprintf("bytes %d-%d/%d", tc.wantStart, tc.wantEnd, len(payload))
			if gotCR := res.Header.Get("Content-Range"); gotCR != wantCR {
				t.Fatalf("Content-Range = %q, want %q", gotCR, wantCR)
			}
			wantSlice := payload[tc.wantStart : tc.wantEnd+1]
			if !bytes.Equal(got, wantSlice) {
				t.Fatalf("range bytes mismatch: got %d bytes, want %d", len(got), len(wantSlice))
			}
		})
	}

	// Verify BlockReadAheadCache served subsequent reads without re-opening origin.
	if calls := counting.raCalls.Load(); calls > 1 {
		t.Fatalf("expected BlockReadAheadCache to avoid repeated OpenReaderAt calls, got %d", calls)
	}

	// 4. Invalid / unsatisfiable ranges -> 416 Range Not Satisfiable with Content-Range: bytes */<size>.
	invalidRanges := []string{
		fmt.Sprintf("bytes=%d-%d", len(payload), len(payload)+10),
		"bytes=500-100",
		"bytes=-0",
		"bytes=abc-def",
		"items=0-10",
		"bytes=0-10,20-30",
	}
	for _, hdr := range invalidRanges {
		r, _ := http.NewRequest(http.MethodGet, rawURL, nil)
		r.Header.Set("Range", hdr)
		res, err := client.Do(r)
		if err != nil {
			t.Fatalf("GET invalid range %q: %v", hdr, err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("range %q status = %d, want 416", hdr, res.StatusCode)
		}
		wantCR := fmt.Sprintf("bytes */%d", len(payload))
		if gotCR := res.Header.Get("Content-Range"); gotCR != wantCR {
			t.Fatalf("range %q Content-Range = %q, want %q", hdr, gotCR, wantCR)
		}
	}

	// 5. Unauthorized / wrong nonce -> 403 Forbidden.
	baseIdx := strings.Index(rawURL, "/range/")
	badURL := rawURL[:baseIdx] + "/range/" + strings.Repeat("a", 64)
	res, err := client.Get(badURL)
	if err != nil {
		t.Fatalf("GET bad nonce: %v", err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("bad nonce status = %d, want 403", res.StatusCode)
	}

	// Mismatched Authorization Bearer header -> 403 Forbidden.
	rBadAuth, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	rBadAuth.Header.Set("Authorization", "Bearer wrong-token")
	res, err = client.Do(rBadAuth)
	if err != nil {
		t.Fatalf("GET bad bearer: %v", err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("bad bearer status = %d, want 403", res.StatusCode)
	}

	// Unsupported HTTP method -> 405 Method Not Allowed.
	rPost, _ := http.NewRequest(http.MethodPost, rawURL, nil)
	res, err = client.Do(rPost)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", res.StatusCode)
	}

	// 6. Lease cleanup revokes the single-use job nonce immediately (subsequent requests -> 403).
	cleanup()
	cleanup() // idempotent
	if got := svc.RangeProxy().ActiveLeases(); got != 0 {
		t.Fatalf("ActiveLeases after cleanup = %d, want 0", got)
	}
	res, err = client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET after cleanup: %v", err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("GET after cleanup status = %d, want 403", res.StatusCode)
	}
}

func TestLoopbackRangeProxy_ZeroSizeStatFallback(t *testing.T) {
	payload := []byte("0123456789abcdef")
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/stat.mkv": payload,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	svc, err := NewService(Config{Signer: newTestSigner(t)})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// FileSize == 0 forces Stat fallback.
	rawURL, cleanup, err := svc.OpenRemoteRangeInput(context.Background(), AssetMeta{
		AssetID:       778,
		MediaRevision: 1,
		RelPath:       "movies/stat.mkv",
		Container:     "mkv",
	}, mem)
	if err != nil {
		t.Fatalf("OpenRemoteRangeInput: %v", err)
	}
	defer cleanup()

	req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req.Header.Set("Range", "bytes=4-9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET range: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(got) != "456789" {
		t.Fatalf("got status=%d body=%q, want 206 %q", resp.StatusCode, string(got), "456789")
	}
}

type failingRangeBackend struct {
	storage.Backend
	err        error
	blockCh    chan struct{}
	enteredCh  chan struct{}
	canceledCh chan struct{}
}

func (b *failingRangeBackend) OpenRange(ctx context.Context, _ string, _, _ int64) (io.ReadCloser, error) {
	if b.enteredCh != nil {
		select {
		case <-b.enteredCh:
		default:
			close(b.enteredCh)
		}
	}
	if b.blockCh != nil {
		select {
		case <-b.blockCh:
		case <-ctx.Done():
			if b.canceledCh != nil {
				select {
				case <-b.canceledCh:
				default:
					close(b.canceledCh)
				}
			}
			return nil, ctx.Err()
		}
	}
	return nil, b.err
}

func (b *failingRangeBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	if _, err := b.OpenRange(ctx, relPath, 0, 1); err != nil {
		return nil, 0, err
	}
	return nil, 0, b.err
}

func TestLoopbackRangeProxy_BlockCachePerRequestCancelAndUpstreamError(t *testing.T) {
	svc, err := NewService(Config{Signer: newTestSigner(t)})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	t.Run("upstream_not_found_returns_404_not_206", func(t *testing.T) {
		be := &failingRangeBackend{err: storage.ErrNotFound}
		rawURL, cleanup, err := svc.OpenRemoteRangeInput(context.Background(), AssetMeta{
			AssetID:       779,
			MediaRevision: 1,
			RelPath:       "movies/missing.mkv",
			FileSize:      4096,
			Container:     "mkv",
		}, be)
		if err != nil {
			t.Fatalf("OpenRemoteRangeInput: %v", err)
		}
		defer cleanup()

		req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
		req.Header.Set("Range", "bytes=0-127")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET range: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (not truncated 206)", resp.StatusCode)
		}
	})

	t.Run("upstream_error_returns_502_not_206", func(t *testing.T) {
		be := &failingRangeBackend{err: errors.New("s3 timeout")}
		rawURL, cleanup, err := svc.OpenRemoteRangeInput(context.Background(), AssetMeta{
			AssetID:       780,
			MediaRevision: 1,
			RelPath:       "movies/err.mkv",
			FileSize:      4096,
			Container:     "mkv",
		}, be)
		if err != nil {
			t.Fatalf("OpenRemoteRangeInput: %v", err)
		}
		defer cleanup()

		req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
		req.Header.Set("Range", "bytes=0-127")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET range: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (not truncated 206)", resp.StatusCode)
		}
	})

	t.Run("per_request_cancel_unblocks_BlockCachedReaderAt", func(t *testing.T) {
		be := &failingRangeBackend{
			err:        errors.New("unreached"),
			blockCh:    make(chan struct{}),
			enteredCh:  make(chan struct{}),
			canceledCh: make(chan struct{}),
		}
		rawURL, cleanup, err := svc.OpenRemoteRangeInput(context.Background(), AssetMeta{
			AssetID:       781,
			MediaRevision: 1,
			RelPath:       "movies/slow.mkv",
			FileSize:      4096,
			Container:     "mkv",
		}, be)
		if err != nil {
			t.Fatalf("OpenRemoteRangeInput: %v", err)
		}
		defer cleanup()

		reqCtx, reqCancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		req.Header.Set("Range", "bytes=0-127")
		done := make(chan error, 1)
		go func() {
			resp, rerr := http.DefaultClient.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			done <- rerr
		}()

		select {
		case <-be.enteredCh:
		case err := <-done:
			t.Fatalf("request exited early: %v", err)
		}
		reqCancel()
		if err := <-done; err == nil {
			t.Fatal("expected canceled client error")
		}
		// Unblocking ReadAtContext drops the sole waiter on the BlockReadAheadCache
		// extent flight, canceling the upstream backend read promptly!
		select {
		case <-be.canceledCh:
		case <-time.After(2 * time.Second):
			close(be.blockCh)
			t.Fatal("per-request cancel did not cancel blocked BlockCachedReaderAt read")
		}
		if svc.RangeProxy().ActiveLeases() != 1 {
			t.Fatalf("ActiveLeases = %d, want 1", svc.RangeProxy().ActiveLeases())
		}
	})

	t.Run("caller_ctx_cancel_aborts_blocked_upstream_flight_immediately", func(t *testing.T) {
		be := &failingRangeBackend{
			err:        errors.New("unreached"),
			blockCh:    make(chan struct{}),
			enteredCh:  make(chan struct{}),
			canceledCh: make(chan struct{}),
		}
		leaseParentCtx, cancelLeaseParent := context.WithCancel(context.Background())
		rawURL, cleanup, err := svc.OpenRemoteRangeInput(leaseParentCtx, AssetMeta{
			AssetID:       782,
			MediaRevision: 1,
			RelPath:       "movies/slow-preempt.mkv",
			FileSize:      4096,
			Container:     "mkv",
		}, be)
		if err != nil {
			t.Fatalf("OpenRemoteRangeInput: %v", err)
		}
		defer cleanup()

		// Worker HTTP request itself does NOT cancel; only the job's caller ctx cancels (simulating OpCancel / seek preemption).
		req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
		req.Header.Set("Range", "bytes=0-127")
		done := make(chan struct{})
		go func() {
			defer close(done)
			resp, rerr := http.DefaultClient.Do(req)
			if rerr == nil && resp != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()

		select {
		case <-be.enteredCh:
		case <-time.After(2 * time.Second):
			cancelLeaseParent()
			t.Fatal("timed out waiting for upstream OpenRange")
		}

		cancelLeaseParent()
		select {
		case <-be.canceledCh:
		case <-time.After(2 * time.Second):
			close(be.blockCh)
			t.Fatal("canceling OpenRemoteRangeInput caller ctx did not immediately abort upstream OpenRange")
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("HTTP request did not unblock after caller ctx cancel")
		}
	})
}

// TestLoopbackRangeProxy_LiveRustRemuxEndToEnd exercises Service.OpenRemoteRangeInput
// (backed by BlockReadAheadCache) directly into a live Rust goby-cpu-worker via
// InputModeRangeURL, verifying build_index, remux_init, and zero-copy ArenaFile
// remux_segment + remux_raw_audio through the nonce-protected loopback Range proxy.
func TestLoopbackRangeProxy_LiveRustRemuxEndToEnd(t *testing.T) {
	workerBin := strings.TrimSpace(os.Getenv("GOBY_TEST_CPU_WORKER_BIN"))
	if workerBin == "" {
		t.Skip("GOBY_TEST_CPU_WORKER_BIN not set")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}

	tmpDir := t.TempDir()
	mp4Path := filepath.Join(tmpDir, "remote.mp4")
	cmd := exec.Command("ffmpeg",
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration=4:size=320x240:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4:sample_rate=48000",
		"-map", "0:v:0", "-map", "1:a:0",
		"-c:v", "libx264", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
		"-c:a", "ac3", "-b:a", "192k",
		mp4Path,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg mp4 failed: %v\n%s", err, string(out))
	}
	mp4Bytes, err := os.ReadFile(mp4Path)
	if err != nil {
		t.Fatalf("read mp4: %v", err)
	}

	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/remote.mp4": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	svc, err := NewService(Config{Signer: newTestSigner(t)})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	rawURL, cleanup, err := svc.OpenRemoteRangeInput(context.Background(), AssetMeta{
		AssetID:       9001,
		MediaRevision: 1,
		RelPath:       "movies/remote.mp4",
		FileSize:      int64(len(mp4Bytes)),
		Container:     "mp4",
	}, mem)
	if err != nil {
		t.Fatalf("OpenRemoteRangeInput: %v", err)
	}

	pool := gpupool.New(gpupool.Config{
		HelperBin:                  workerBin,
		PoolSize:                   1,
		MaxConcurrentJobsPerHelper: 4,
		BackgroundMaxConcurrent:    2,
		EnableSlabIPC:              true,
		StartupTimeout:             10 * time.Second,
		CancelTimeout:              5 * time.Second,
	})
	if err := pool.Start(context.Background()); err != nil {
		cleanup()
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	eng := media.NewRustRemuxEngine(pool)
	ctx := context.Background()
	in := media.RustRemuxInput{RangeURL: rawURL}

	idx, err := eng.BuildIndex(ctx, in, 2000, -1, nil)
	if err != nil {
		cleanup()
		t.Fatalf("BuildIndex via loopback Range proxy: %v", err)
	}
	if idx.Container != "mp4" || idx.VideoTrack == nil || len(idx.AudioTracks) != 1 || len(idx.Segments) < 2 {
		cleanup()
		t.Fatalf("unexpected remote mp4 index: %+v", idx)
	}

	initBytes, err := eng.BuildInit(ctx, in, idx.VideoStreamIndex)
	if err != nil {
		cleanup()
		t.Fatalf("BuildInit via loopback Range proxy: %v", err)
	}
	seenInit := map[string]int{}
	if err := cmaftest.WalkMP4Boxes(initBytes, func(b cmaftest.MP4Box) error { seenInit[b.Type]++; return nil }); err != nil {
		cleanup()
		t.Fatalf("WalkMP4Boxes(init): %v", err)
	}
	if seenInit["ftyp"] != 1 || seenInit["moov"] != 1 {
		cleanup()
		t.Fatalf("unexpected init boxes: %v", seenInit)
	}

	arena, err := segcache.NewArenaFile()
	if err != nil {
		cleanup()
		t.Fatalf("NewArenaFile: %v", err)
	}
	defer func() { _ = arena.Release() }()

	seg0 := idx.Segments[0]
	segRes, err := eng.RemuxSegmentToArena(ctx, in, media.RemuxSegmentRequest{
		StreamIndex:    idx.VideoStreamIndex,
		StartMS:        seg0.StartMS,
		EndMS:          seg0.EndMS,
		SequenceNumber: 1,
	}, arena)
	if err != nil {
		cleanup()
		t.Fatalf("RemuxSegmentToArena via loopback Range proxy: %v", err)
	}
	segBytes, err := arena.ReadRange(segRes.ArenaOffset, segRes.BytesWritten)
	if err != nil {
		cleanup()
		t.Fatalf("arena.ReadRange: %v", err)
	}
	seenSeg := map[string]int{}
	if err := cmaftest.WalkMP4Boxes(segBytes, func(b cmaftest.MP4Box) error { seenSeg[b.Type]++; return nil }); err != nil {
		cleanup()
		t.Fatalf("WalkMP4Boxes(seg): %v", err)
	}
	if seenSeg["styp"] == 0 || seenSeg["moof"] == 0 || seenSeg["mdat"] == 0 {
		cleanup()
		t.Fatalf("unexpected seg boxes: %v", seenSeg)
	}

	gbraBytes, gbraRes, err := eng.RemuxRawAudio(ctx, in, media.RemuxRawAudioRequest{
		StreamIndex: idx.AudioTracks[0].StreamIndex,
		StartMS:     seg0.StartMS,
		EndMS:       seg0.EndMS,
	})
	if err != nil {
		cleanup()
		t.Fatalf("RemuxRawAudio via loopback Range proxy: %v", err)
	}
	parsed, err := cmaf.UnmarshalRawAudioSegment(gbraBytes)
	if err != nil {
		cleanup()
		t.Fatalf("UnmarshalRawAudioSegment: %v", err)
	}
	if parsed.CodecID != cmaf.RawAudioCodecAC3 || len(parsed.Packets) != gbraRes.PacketCount || len(parsed.Packets) == 0 {
		cleanup()
		t.Fatalf("unexpected GBRA parsed=%+v res=%+v", parsed, gbraRes)
	}

	// Verify BlockReadAheadCache was populated by the Range proxy reads.
	if stats := svc.BlockCache().Stats(); stats.Entries == 0 {
		cleanup()
		t.Fatalf("expected BlockReadAheadCache to hold cached blocks from Range proxy reads, got %+v", stats)
	}

	cleanup()
	if got := svc.RangeProxy().ActiveLeases(); got != 0 {
		t.Fatalf("ActiveLeases after cleanup = %d, want 0", got)
	}
}
