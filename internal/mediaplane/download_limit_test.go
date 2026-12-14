package mediaplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Hold the actual HTTP handler inside a partial response, not just at admission.
type heldRange struct {
	*httptest.ResponseRecorder
	started, resume, done chan struct{}
}

func (w *heldRange) Write(data []byte) (int, error) {
	close(w.started)
	<-w.resume
	return w.ResponseRecorder.Write(data)
}

func TestDownloadPolicyOnLiveHTTPRanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy, err := playstate.NewBufferingPolicy(t.Context(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer policy.Close()
		backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"a.mp4": []byte("0123456789")})
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewService(Config{BufferingPolicy: policy, Signer: newTestSigner(t), Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{7: {AssetID: 7, LibraryID: 1, RelPath: "a.mp4", FileSize: 10, Container: "mp4", MediaRevision: 1}}, backend: backend,
		}})
		if err != nil {
			t.Fatal(err)
		}
		url := func(id int64, worker bool) string {
			tok, _, err := s.MintAssetTicket(ticket.Claims{UserID: 1, SessionID: 2, PlaybackID: id, WorkerSource: worker, AssetID: 7, MediaRevision: 1, AllowDirect: true}, time.Minute)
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
		path := url(8, false)
		var active [4]*heldRange
		for i := range active {
			active[i] = begin(t.Context(), path)
			check(active[i], "4")
		}
		next := begin(t.Context(), path)
		check(next, "")
		if err := policy.Update(t.Context(), playstate.BufferingSettings{Enabled: true, MaxParallelDownloads: 3}); err != nil {
			t.Fatal(err)
		}
		finish(active[0])
		check(next, "")
		finish(active[1])
		check(next, "3")
		third := next
		next = begin(t.Context(), path)
		check(next, "")
		if err := policy.Update(t.Context(), playstate.BufferingSettings{Enabled: true, MaxParallelDownloads: 2}); err != nil {
			t.Fatal(err)
		}
		finish(active[2])
		check(next, "")
		finish(third)
		check(next, "2")
		second := next
		next = begin(t.Context(), path)
		check(next, "")
		if err := policy.Update(t.Context(), playstate.BufferingSettings{Enabled: false, MaxParallelDownloads: 2}); err != nil {
			t.Fatal(err)
		}
		finish(second)
		check(next, "")
		finish(active[3])
		check(next, "1")
		// A worker can still read the input while the output lane is occupied.
		source := begin(t.Context(), url(8, true))
		finish(source)
		other := begin(t.Context(), url(9, false))
		check(other, "1")
		finish(other)
		ctx, cancel := context.WithCancel(t.Context())
		queued := begin(ctx, path)
		check(queued, "")
		cancel()
		<-queued.done
		head := httptest.NewRecorder()
		h.ServeHTTP(head, httptest.NewRequest(http.MethodHead, path, nil))
		if head.Header().Get(parallelLimitHeader) != "1" || head.Code != 200 {
			t.Fatalf("HEAD: %d", head.Code)
		}
		last := begin(t.Context(), path)
		check(last, "")
		finish(next)
		check(last, "1")
		finish(last)
		for i := range s.downloads.shards {
			if len(s.downloads.shards[i].lanes) != 0 {
				t.Fatal("download lanes leaked after completion")
			}
		}
	})
}
