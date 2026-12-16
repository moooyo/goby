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
