package mediaplane

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Simulate the size of a large file with a sparse local fixture. Each reader
// opens a separate file description, including when they share an asset.
func BenchmarkPOSIXRangeOpen(b *testing.B) {
	root := b.TempDir()
	f, err := os.Create(filepath.Join(root, "movie.mp4"))
	if err != nil {
		b.Fatal(err)
	}
	const size = 200 << 30
	if err := f.Truncate(size); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	backend, err := storage.NewPOSIXBackend(root)
	if err != nil {
		b.Fatal(err)
	}
	defer backend.Close()
	b.ReportAllocs()
	for b.Loop() {
		fd, sz, err := backend.OpenSeekable(b.Context(), "movie.mp4")
		if err != nil || sz != size {
			b.Fatalf("open %d %v", sz, err)
		}
		if err := fd.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDownloadLanes(b *testing.B) {
	var d downloadLimiter
	var id atomic.Int64
	b.ReportAllocs()
	b.SetParallelism(16)
	b.RunParallel(func(pb *testing.PB) {
		key := downloadKey{id.Add(1), 1}
		for pb.Next() {
			if err := d.acquire(b.Context(), key, func() int { return 4 }); err != nil {
				b.Error(err)
				return
			}
			d.release(key)
		}
	})
}

// Count actual upstream requests with 32 concurrent readers of a single
// remote object. The synthetic origin deliberately holds each HEAD for 5ms.
func TestRemoteRangeFanIn(t *testing.T) {
	const size = int64(200<<30) + 337
	const off = size - (64 << 10)
	o := &directOrigin{tile: bytes.Repeat([]byte{0x93}, 65535), size: size}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			time.Sleep(5 * time.Millisecond)
		}
		o.ServeHTTP(w, r)
	}))
	defer origin.Close()
	backend, err := storage.NewWebDAVBackend(storage.WebDAVConfig{BaseURL: origin.URL, HTTPClient: origin.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	svc, err := NewService(Config{Signer: newTestSigner(t), Assets: &mapAssetResolver{backend: backend, assets: map[int64]AssetMeta{1: {AssetID: 1, LibraryID: 1, MediaRevision: 1, RelPath: "large.mp4"}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	server := httptest.NewServer(svc.Handler())
	defer server.Close()
	client := server.Client()
	client.Timeout = 10 * time.Second
	var urls []string
	for id := int64(1); id <= 32; id++ {
		tok, _, err := svc.MintAssetTicket(ticket.Claims{UserID: id, SessionID: id, PlaybackID: id, AssetID: 1, MediaRevision: 1, AllowDirect: true}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		urls = append(urls, server.URL+"/media/v1/assets/1/direct?ticket="+tok)
	}
	want := bytes.Repeat([]byte{0x93}, 64<<10)
	start := time.Now()
	for range 10 {
		var wg sync.WaitGroup
		begin := make(chan struct{})
		for _, url := range urls {
			wg.Go(func() {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
				if err != nil {
					t.Error("request")
					return
				}
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, size-1))
				<-begin
				resp, err := client.Do(req)
				if err != nil {
					t.Error("range failed")
					return
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(want))+1))
				if err != nil || resp.StatusCode != 206 || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", off, size-1, size) || !bytes.Equal(body, want) {
					t.Errorf("response %d len=%d err=%v", resp.StatusCode, len(body), err)
				}
			})
		}
		close(begin)
		wg.Wait()
	}
	t.Logf("REMOTE ranges=320 heads=%d gets=%d bytes=%d wall_us=%d", o.heads.Load(), o.gets.Load(), o.transferred.Load(), time.Since(start).Microseconds())
	if o.gets.Load() != 1 || o.heads.Load() < 10 {
		t.Fatal("unexpected origin cache lifetime")
	}
}
