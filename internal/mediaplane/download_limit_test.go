package mediaplane

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/obs"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

type heldRange struct {
	*httptest.ResponseRecorder
	started, resume, done chan struct{}
}

func (w *heldRange) Write(data []byte) (int, error) {
	close(w.started)
	<-w.resume
	return w.ResponseRecorder.Write(data)
}

func TestDownloadLimitOnLiveHTTPRanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"a.mp4": []byte("0123456789")})
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewService(Config{MaxDownloadsPerUser: 2, Signer: newTestSigner(t), Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{7: {AssetID: 7, LibraryID: 1, RelPath: "a.mp4", FileSize: 10, Container: "mp4", MediaRevision: 1}}, backend: backend,
		}})
		if err != nil {
			t.Fatal(err)
		}
		url := func(id int64) string {
			tok, _, err := s.MintAssetTicket(ticket.Claims{UserID: 1, SessionID: 2, PlaybackID: id, AssetID: 7, MediaRevision: 1, AllowDirect: true}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			return "/media/v1/assets/7/direct?ticket=" + tok
		}
		h := s.Handler()
		begin := func(ctx context.Context, path string) *heldRange {
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
			r.Header.Set("Range", "bytes=2-5")
			w := &heldRange{httptest.NewRecorder(), make(chan struct{}), make(chan struct{}), make(chan struct{})}
			go func() { defer close(w.done); h.ServeHTTP(w, r) }()
			synctest.Wait()
			return w
		}
		check := func(w *heldRange, want string) {
			t.Helper()
			synctest.Wait()
			select {
			case <-w.started:
				if got := w.Header().Get(parallelLimitHeader); want == "" || got != want || w.Code != 206 {
					t.Fatalf("range admitted: status=%d limit=%s, want %q", w.Code, got, want)
				}
			case <-w.done:
				t.Fatalf("unexpected return: status=%d", w.Code)
			default:
				if want != "" {
					t.Fatalf("range blocked, want limit %s", want)
				}
			}
		}
		finish := func(w *heldRange) {
			close(w.resume)
			<-w.done
			if w.Body.String() != "2345" {
				t.Fatalf("incorrect partial response: %q", w.Body.String())
			}
		}
		path := url(8)
		a0 := begin(t.Context(), path)
		check(a0, "2")
		a1 := begin(t.Context(), path)
		check(a1, "2")
		next := begin(t.Context(), path)
		check(next, "")
		finish(a0)
		check(next, "2")

		other := begin(t.Context(), url(9))
		check(other, "2")
		finish(other)

		ctx, cancel := context.WithCancel(t.Context())
		queued := begin(ctx, path)
		check(queued, "")
		cancel()
		<-queued.done

		head := httptest.NewRecorder()
		h.ServeHTTP(head, httptest.NewRequest(http.MethodHead, path, nil))
		if head.Header().Get(parallelLimitHeader) != "2" || head.Code != 200 {
			t.Fatalf("HEAD: %d", head.Code)
		}

		finish(a1)
		finish(next)
		for i := range s.downloads.shards {
			if len(s.downloads.shards[i].lanes) != 0 {
				t.Fatal("download lanes leaked after completion")
			}
		}
	})
}

type spyReaderFromWriter struct {
	*httptest.ResponseRecorder
	readFromCalls int
	sawDirectFile int
	chunkSizes    []int64
}

func (s *spyReaderFromWriter) ReadFrom(src io.Reader) (int64, error) {
	s.readFromCalls++
	if lr, ok := src.(*io.LimitedReader); ok {
		if _, isFile := lr.R.(*os.File); isFile {
			s.sawDirectFile++
		}
	}
	n, err := io.Copy(s.ResponseRecorder, src)
	s.chunkSizes = append(s.chunkSizes, n)
	return n, err
}

func TestThrottledResponseWriterReadFromPreservesSendfileAndPacing(t *testing.T) {
	t.Run("bounded_limited_os_file_unwraps_single_limited_reader", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "throttle-*.bin")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		const total = (512 << 10) + 12345 // 2 full 256 KiB chunks + 1 partial chunk
		payload := make([]byte, total)
		_, _ = rand.Read(payload)
		if _, err := f.Write(payload); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}

		spy := &spyReaderFromWriter{ResponseRecorder: httptest.NewRecorder()}
		var bl bandwidthLimiter
		bucket := bl.bucketFor(1, 50<<20) // fast rate so test stays instant
		tw := &throttledResponseWriter{
			ResponseWriter: spy,
			ctx:            context.Background(),
			bucket:         bucket,
		}

		src := &io.LimitedReader{R: f, N: total}
		n, err := tw.ReadFrom(src)
		if err != nil {
			t.Fatalf("ReadFrom: %v", err)
		}
		if n != total || src.N != 0 {
			t.Fatalf("ReadFrom = %d (remaining %d), want %d (remaining 0)", n, src.N, total)
		}
		if spy.readFromCalls != 3 || spy.sawDirectFile != 3 {
			t.Fatalf("expected 3 paced ReadFrom calls with single LimitedReader->*os.File, got calls=%d directFile=%d chunks=%v",
				spy.readFromCalls, spy.sawDirectFile, spy.chunkSizes)
		}
		if !bytes.Equal(spy.Body.Bytes(), payload) {
			t.Fatal("ReadFrom payload mismatch")
		}
	})

	t.Run("unbounded_exact_chunk_multiple_terminates_cleanly", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "throttle-exact-*.bin")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		const total = 512 << 10 // exact multiple of 256 KiB
		payload := make([]byte, total)
		_, _ = rand.Read(payload)
		if _, err := f.Write(payload); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}

		spy := &spyReaderFromWriter{ResponseRecorder: httptest.NewRecorder()}
		var bl bandwidthLimiter
		tw := &throttledResponseWriter{
			ResponseWriter: spy,
			ctx:            context.Background(),
			bucket:         bl.bucketFor(2, 50<<20),
		}
		n, err := tw.ReadFrom(f)
		if err != nil || n != total {
			t.Fatalf("ReadFrom(unbounded exact) = (%d, %v), want (%d, nil)", n, err, total)
		}
		if !bytes.Equal(spy.Body.Bytes(), payload) {
			t.Fatal("unbounded payload mismatch")
		}
	})

	t.Run("fallback_without_readerfrom_and_context_cancel", func(t *testing.T) {
		payload := bytes.Repeat([]byte("ABCD"), 40<<10) // 160 KiB
		rec := httptest.NewRecorder()
		var bl bandwidthLimiter
		tw := &throttledResponseWriter{
			ResponseWriter: rec,
			ctx:            context.Background(),
			bucket:         bl.bucketFor(3, 50<<20),
		}
		n, err := io.Copy(tw, bytes.NewReader(payload))
		if err != nil || n != int64(len(payload)) || !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("fallback io.Copy = (%d, %v)", n, err)
		}

		// Canceled context must abort ReadFrom promptly.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		spy := &spyReaderFromWriter{ResponseRecorder: httptest.NewRecorder()}
		twCanceled := &throttledResponseWriter{
			ResponseWriter: spy,
			ctx:            ctx,
			bucket:         bl.bucketFor(4, 1<<10),
		}
		_, err = twCanceled.ReadFrom(&io.LimitedReader{R: bytes.NewReader(payload), N: int64(len(payload))})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("http_server_arena_sendfile_with_status_and_throttle", func(t *testing.T) {
		arena, err := segcache.NewArenaFile()
		if err != nil {
			t.Fatalf("NewArenaFile: %v", err)
		}
		defer arena.Release()

		const segLen = (300 << 10) + 17
		payload := make([]byte, segLen)
		_, _ = rand.Read(payload)
		if _, err := arena.File().Write(payload); err != nil {
			t.Fatal(err)
		}

		var bl bandwidthLimiter
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rw := obs.NewStatusResponseWriter(w)
			tw := &throttledResponseWriter{
				ResponseWriter: rw,
				ctx:            r.Context(),
				bucket:         bl.bucketFor(5, 50<<20),
			}
			tw.Header().Set("Content-Type", "video/iso.segment")
			tw.Header().Set("Content-Length", strconv.Itoa(segLen))
			tw.WriteHeader(http.StatusOK)
			n, werr := arena.WriteRangeTo(tw, 0, segLen)
			if werr != nil || n != segLen {
				t.Errorf("arena.WriteRangeTo(throttled) = (%d, %v)", n, werr)
			}
		}))
		defer srv.Close()

		resp, err := srv.Client().Get(srv.URL)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("throttled HTTP Arena payload mismatch: got %d bytes", len(got))
		}
	})
}

func TestBandwidthLimiterIdleEvictionAndMaxCap(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	bl := &bandwidthLimiter{
		maxBuckets: 4,
		idleTTL:    5 * time.Minute,
		sweepEvery: 30 * time.Second,
		now:        func() time.Time { return now },
	}

	// Create 3 user buckets at t=0.
	b1 := bl.bucketFor(1, 10<<20)
	_ = bl.bucketFor(2, 10<<20)
	_ = bl.bucketFor(3, 10<<20)

	// Keep user 1 active via wait() at t+4m (active stream must NOT be treated as idle).
	now = now.Add(4 * time.Minute)
	if err := b1.wait(context.Background(), 1024); err != nil {
		t.Fatalf("b1.wait: %v", err)
	}

	// Advance to t+6m (users 2 & 3 idle for 6m > 5m TTL; user 1 idle only 2m).
	now = now.Add(2 * time.Minute)
	_ = bl.bucketFor(4, 10<<20)

	_, has1 := bl.buckets.Peek(1, 0)
	_, has2 := bl.buckets.Peek(2, 0)
	_, has3 := bl.buckets.Peek(3, 0)
	_, has4 := bl.buckets.Peek(4, 0)
	count := bl.buckets.Len()
	if !has1 || has2 || has3 || !has4 || count != 2 {
		t.Fatalf("after idle eviction: has1=%v has2=%v has3=%v has4=%v count=%d, want (true,false,false,true,2)", has1, has2, has3, has4, count)
	}

	// Hammer 20 distinct active users within TTL -> total buckets MUST remain strictly <= maxBuckets (4).
	for uid := int64(100); uid < 120; uid++ {
		now = now.Add(time.Second)
		_ = bl.bucketFor(uid, 10<<20)
		if n := bl.buckets.Len(); n > bl.maxBuckets {
			t.Fatalf("bucket count %d exceeded maxBuckets %d at uid=%d", n, bl.maxBuckets, uid)
		}
	}

	// Verify sharded default bandwidthLimiter stays race-free and bounded under high concurrent user fan-out.
	var sharded bandwidthLimiter
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(base int64) {
			defer wg.Done()
			for i := range int64(200) {
				b := sharded.bucketFor(base*1000+i, 10<<20)
				if b == nil {
					t.Errorf("bucketFor returned nil")
					return
				}
			}
		}(int64(g + 1))
	}
	wg.Wait()
	if sharded.buckets.Cap() != defaultMaxBandwidthBuckets {
		t.Fatalf("default sharded bandwidthLimiter cap = %d, want %d", sharded.buckets.Cap(), defaultMaxBandwidthBuckets)
	}
}

func TestUserTokenBucketSustainedRateSingleAndConcurrentStreams(t *testing.T) {
	const rateBps = 2 << 20 // 2 MiB/s
	const chunk = 256 << 10 // 256 KiB

	t.Run("single_stream_exact_1x_sustained_rate", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var bl bandwidthLimiter
			tb := bl.bucketFor(1, rateBps)

			// Drain the initial 1-second burst (2 MiB).
			if err := tb.wait(context.Background(), rateBps); err != nil {
				t.Fatalf("drain burst: %v", err)
			}

			// Transfer 20 MiB at 2 MiB/s -> must take ~10.0s (NOT 5.0s / 2x!).
			start := time.Now()
			const totalBytes = 20 << 20
			for sent := 0; sent < totalBytes; sent += chunk {
				if err := tb.wait(context.Background(), chunk); err != nil {
					t.Fatalf("wait: %v", err)
				}
			}
			elapsed := time.Since(start)
			if elapsed < 9800*time.Millisecond || elapsed > 10200*time.Millisecond {
				t.Fatalf("single stream 20 MiB @ 2 MiB/s took %s, want ~10s (effective %.2fx)",
					elapsed, 10.0/elapsed.Seconds())
			}
		})
	})

	t.Run("four_concurrent_streams_exact_1x_aggregate_rate", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var bl bandwidthLimiter
			tb := bl.bucketFor(2, rateBps)

			// Drain the initial 1-second burst (2 MiB).
			if err := tb.wait(context.Background(), rateBps); err != nil {
				t.Fatalf("drain burst: %v", err)
			}

			// 4 concurrent streams x 5 MiB = 20 MiB total @ 2 MiB/s -> must take ~10.0s (NOT 2.0s / 5x!).
			start := time.Now()
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					const perStream = 5 << 20
					for sent := 0; sent < perStream; sent += chunk {
						if err := tb.wait(context.Background(), chunk); err != nil {
							t.Errorf("concurrent wait: %v", err)
							return
						}
					}
				}()
			}
			wg.Wait()
			elapsed := time.Since(start)
			if elapsed < 9800*time.Millisecond || elapsed > 10200*time.Millisecond {
				t.Fatalf("4 concurrent streams 20 MiB @ 2 MiB/s took %s, want ~10s (effective %.2fx)",
					elapsed, 10.0/elapsed.Seconds())
			}
		})
	})

	t.Run("canceled_waiter_refunds_reserved_tokens", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var bl bandwidthLimiter
			tb := bl.bucketFor(3, rateBps)
			if err := tb.wait(context.Background(), rateBps); err != nil {
				t.Fatalf("drain burst: %v", err)
			}
			cctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- tb.wait(cctx, rateBps)
			}()
			synctest.Wait()
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled wait err = %v, want context.Canceled", err)
			}
			// After refund, requesting 2 MiB must wait only 1s, not 2s.
			start := time.Now()
			if err := tb.wait(context.Background(), rateBps); err != nil {
				t.Fatalf("follow-up wait: %v", err)
			}
			if elapsed := time.Since(start); elapsed < 950*time.Millisecond || elapsed > 1050*time.Millisecond {
				t.Fatalf("follow-up wait after cancel refund took %s, want ~1s", elapsed)
			}
		})
	})
}

func TestDownloadLimitOuterPerUserCapAcrossManyPlaybackIDs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"a.mp4": []byte("0123456789")})
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewService(Config{MaxDownloadsPerUser: 2, Signer: newTestSigner(t), Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{7: {AssetID: 7, LibraryID: 1, RelPath: "a.mp4", FileSize: 10, Container: "mp4", MediaRevision: 1}}, backend: backend,
		}})
		if err != nil {
			t.Fatal(err)
		}
		mintURL := func(userID, playbackID int64) string {
			tok, _, err := s.MintAssetTicket(ticket.Claims{UserID: userID, SessionID: 1, PlaybackID: playbackID, AssetID: 7, MediaRevision: 1, AllowDirect: true}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			return "/media/v1/assets/7/direct?ticket=" + tok
		}
		h := s.Handler()
		begin := func(ctx context.Context, path string) *heldRange {
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
			r.Header.Set("Range", "bytes=0-3")
			w := &heldRange{httptest.NewRecorder(), make(chan struct{}), make(chan struct{}), make(chan struct{})}
			go func() { defer close(w.done); h.ServeHTTP(w, r) }()
			synctest.Wait()
			return w
		}

		// User 1 opens 4 distinct PlaybackIDs -> all 4 admitted (outer per-user cap = 2*2 = 4).
		var active []*heldRange
		for pb := int64(10); pb < 14; pb++ {
			w := begin(t.Context(), mintURL(1, pb))
			select {
			case <-w.started:
			default:
				t.Fatalf("expected user 1 playback %d to be admitted within outer cap 4", pb)
			}
			active = append(active, w)
		}

		// 4 more distinct PlaybackIDs queue on the outer per-user cap (waiting = 4).
		var queued []*heldRange
		for pb := int64(20); pb < 24; pb++ {
			w := begin(t.Context(), mintURL(1, pb))
			select {
			case <-w.started:
				t.Fatalf("user 1 playback %d bypassed outer per-user cap!", pb)
			case <-w.done:
				t.Fatalf("user 1 playback %d returned early: status=%d", pb, w.Code)
			default:
			}
			queued = append(queued, w)
		}

		// 9th distinct PlaybackID MUST be rejected immediately with 503 Service Unavailable!
		overflow := httptest.NewRecorder()
		overflowReq := httptest.NewRequest(http.MethodGet, mintURL(1, 99), nil)
		overflowReq.Header.Set("Range", "bytes=0-3")
		h.ServeHTTP(overflow, overflowReq)
		if overflow.Code != http.StatusServiceUnavailable {
			t.Fatalf("overflow playback status = %d, want 503", overflow.Code)
		}

		// User 2 is completely isolated and admitted immediately.
		u2 := begin(t.Context(), mintURL(2, 1))
		select {
		case <-u2.started:
		default:
			t.Fatal("user 2 blocked by user 1 outer cap")
		}
		close(u2.resume)
		<-u2.done

		// Release all active + queued downloads and verify zero map leaks.
		for _, w := range active {
			close(w.resume)
			<-w.done
		}
		for _, w := range queued {
			synctest.Wait()
			close(w.resume)
			<-w.done
		}
		for i := range s.downloads.shards {
			if len(s.downloads.shards[i].lanes) != 0 || len(s.downloads.shards[i].users) != 0 {
				t.Fatalf("download shard %d leaked lanes=%d users=%d", i, len(s.downloads.shards[i].lanes), len(s.downloads.shards[i].users))
			}
		}
	})
}
