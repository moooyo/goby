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

type originalResolver struct {
	backend        storage.Backend
	revision       int32
	lookups, opens int
}

func (r *originalResolver) ResolveAsset(context.Context, int64) (AssetMeta, storage.Backend, error) {
	return AssetMeta{}, nil, ErrAssetNotFound
}

func (r *originalResolver) ResolveDirectMeta(_ context.Context, id int64) (AssetMeta, error) {
	r.lookups++
	return AssetMeta{AssetID: id, RelPath: "test.mp4", StorageURI: "local", MediaRevision: r.revision}, nil
}

func (r *originalResolver) BackendForURI(uri string) (storage.Backend, error) {
	r.opens++
	if uri != "local" {
		return nil, storage.ErrNotFound
	}
	return r.backend, nil
}

func TestOriginalChecksRevisionAfterDownloadAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy, err := playstate.NewBufferingPolicy(t.Context(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer policy.Close()
		if err := policy.Update(t.Context(), playstate.BufferingSettings{Enabled: false, MaxParallelDownloads: 2}); err != nil {
			t.Fatal(err)
		}
		backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"test.mp4": []byte("abcdefgh")})
		if err != nil {
			t.Fatal(err)
		}
		defer backend.Close()
		r := &originalResolver{backend: backend, revision: 1}
		svc, err := NewService(Config{Signer: newTestSigner(t), Assets: r, BufferingPolicy: policy})
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Close()
		h := svc.Handler()
		tok, prefix, err := svc.MintAssetTicket(ticket.Claims{UserID: 1, SessionID: 2, AssetID: 3, PlaybackID: 9, MediaRevision: 1, AllowDirect: true, AllowDownload: true}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		request := func(route string) *http.Request {
			req := httptest.NewRequest(http.MethodGet, prefix+route+"?ticket="+tok, nil)
			req.Header.Set("Range", "bytes=0-2")
			return req
		}
		download := httptest.NewRecorder()
		h.ServeHTTP(download, request("download"))
		if download.Code != 206 || download.Body.String() != "abc" || download.Header().Get("Content-Disposition") == "" || r.lookups != 1 || r.opens != 1 {
			t.Fatal("download did not use exactly one snapshot")
		}
		first := &heldRange{httptest.NewRecorder(), make(chan struct{}), make(chan struct{}), make(chan struct{})}
		go func() { defer close(first.done); h.ServeHTTP(first, request("direct")) }()
		<-first.started
		queued := httptest.NewRecorder()
		go h.ServeHTTP(queued, request("direct"))
		synctest.Wait()
		r.revision = 2
		close(first.resume)
		<-first.done
		synctest.Wait()
		if queued.Code != http.StatusForbidden || r.lookups != 3 || r.opens != 2 {
			t.Fatalf("queued status=%d lookups=%d opens=%d", queued.Code, r.lookups, r.opens)
		}
	})
}
