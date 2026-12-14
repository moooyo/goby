package mediaplane

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/moooyo/goby/internal/platform/storage"
)

type heldStatTransport struct {
	calls  atomic.Int64
	resume chan struct{}
}

func (h *heldStatTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	h.calls.Add(1)
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-h.resume:
		return &http.Response{StatusCode: 200, ContentLength: 200 << 30, Body: http.NoBody}, nil
	}
}

func TestRemoteSizeFlightOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &heldStatTransport{resume: make(chan struct{})}
		makeBackend := func() *storage.WebDAVBackend {
			b, err := storage.NewWebDAVBackend(storage.WebDAVConfig{BaseURL: "http://unused.invalid", HTTPClient: &http.Client{Transport: h}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = b.Close() })
			return b
		}
		first, second := makeBackend(), makeBackend()
		var svc Service
		run := func(ctx context.Context, b storage.Backend, rev int32) chan error {
			done := make(chan error, 1)
			go func() {
				size, err := svc.originSize(ctx, b, AssetMeta{AssetID: 1, RelPath: "movie.mp4", MediaRevision: rev})
				if err == nil && size != 200<<30 {
					t.Errorf("size=%d", size)
				}
				done <- err
			}()
			synctest.Wait()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		leader := run(ctx, first, 1)
		next := run(t.Context(), first, 1)
		cancel()
		if !errors.Is(<-leader, context.Canceled) {
			t.Fatal("leader did not cancel")
		}
		changed := run(t.Context(), first, 2)
		replaced := run(t.Context(), second, 1)
		if h.calls.Load() != 3 || svc.originSizes.Coalesced() != 1 {
			t.Fatalf("calls=%d joined=%d", h.calls.Load(), svc.originSizes.Coalesced())
		}
		close(h.resume)
		synctest.Wait()
		for _, ch := range []chan error{next, changed, replaced, run(t.Context(), first, 1)} {
			if err := <-ch; err != nil {
				t.Fatal(err)
			}
		}
		if h.calls.Load() != 4 {
			t.Fatal("completed size probe was reused")
		}
	})
}
