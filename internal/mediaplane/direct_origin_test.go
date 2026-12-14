package mediaplane

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Exercise real WebDAV HEAD and GET requests without allocating the logical file.
// A non-power-of-two period makes an accidental uint32 offset wrap observable.
type directOrigin struct {
	tile                     []byte
	size                     int64
	heads, gets, transferred atomic.Int64
	truncate                 atomic.Bool
}

func (o *directOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		o.heads.Add(1)
		w.Header().Set("Content-Length", strconv.FormatInt(o.size, 10))
		return
	}
	var start, end int64
	if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil || n != 2 || start < 0 || end >= o.size || start > end {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	o.gets.Add(1)
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, o.size))
	w.WriteHeader(http.StatusPartialContent)
	if o.truncate.Swap(false) {
		end = start + 3
	}
	// Count before the final write can wake a client on another goroutine.
	o.transferred.Add(end - start + 1)
	for start <= end {
		part := o.tile[start%int64(len(o.tile)):]
		n, err := w.Write(part[:min(int64(len(part)), end-start+1)])
		if err != nil {
			return
		}
		start += int64(n)
	}
}

func newDirectOrigin(t testing.TB, size int64) (*Service, *directOrigin) {
	t.Helper()
	o := &directOrigin{tile: make([]byte, (2<<20)+13), size: size}
	for i := range o.tile {
		o.tile[i] = byte(i*17 + i/251)
	}
	server := httptest.NewServer(o)
	t.Cleanup(server.Close)
	backend, err := storage.NewWebDAVBackend(storage.WebDAVConfig{BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte{1}, 32)}})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(Config{Signer: signer, BlockCacheBlockSize: 2 << 20, BlockCacheMaxBytes: 4 << 20, Assets: &mapAssetResolver{backend: backend, assets: map[int64]AssetMeta{1: {AssetID: 1, LibraryID: 1, MediaRevision: 2, FileSize: size, RelPath: "large.mp4"}}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc, o
}

func directRead(t testing.TB, svc *Service, method, span, condition string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/direct", nil)
	req.Header.Set("Range", span)
	if condition != "" {
		req.Header.Set("If-Range", condition)
	}
	if err := svc.ServeDirect(t.Context(), rec, req, 1); err != nil {
		t.Error(err)
	}
	return rec
}

func (o *directOrigin) check(t testing.TB, rec *httptest.ResponseRecorder, start, length int64) {
	t.Helper()
	if rec.Code != 206 || int64(rec.Body.Len()) != length || rec.Header().Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, o.size) {
		t.Errorf("bad range: status=%d length=%d range=%q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Range"))
		return
	}
	for data := rec.Body.Bytes(); len(data) > 0; {
		p := o.tile[start%int64(len(o.tile)):]
		n := min(len(p), len(data))
		if !bytes.Equal(data[:n], p[:n]) {
			t.Errorf("wrong payload at %d", start)
			return
		}
		start += int64(n)
		data = data[n:]
	}
}

func TestDirectOriginLargeOffsets(t *testing.T) {
	const size = int64(40<<30) + 325
	svc, o := newDirectOrigin(t, size)
	const off = int64(32<<30) + 16384
	span := fmt.Sprintf("bytes=%d-%d", off, off+65535)
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() { o.check(t, directRead(t, svc, "GET", span, ""), off, 65536) })
	}
	group.Wait()
	if o.heads.Load() < 1 || o.heads.Load() > 32 || o.gets.Load() != 1 || o.transferred.Load() != 128<<10 {
		t.Fatalf("unexpected origin traffic: HEAD=%d GET=%d bytes=%d", o.heads.Load(), o.gets.Load(), o.transferred.Load())
	}
	o.check(t, directRead(t, svc, "GET", "bytes=-128", ""), size-128, 128)
	o.check(t, directRead(t, svc, "GET", fmt.Sprintf("bytes=%d-%d", size-128, size+100), ""), size-128, 128)
	if rec := directRead(t, svc, "HEAD", span, ""); rec.Code != 206 || rec.Body.Len() != 0 {
		t.Fatal("incorrect HEAD")
	}
	if rec := directRead(t, svc, "GET", "bytes=50000000000-50000000001", ""); rec.Code != 416 {
		t.Fatal("expected 416")
	}
	if o.gets.Load() != 2 || o.transferred.Load() != (128<<10)+325 {
		t.Fatalf("suffix not shared or extra GET: %d/%d", o.gets.Load(), o.transferred.Load())
	}
	for i := range 40 {
		start := off + int64(i+1)*(2<<20)
		o.check(t, directRead(t, svc, "GET", fmt.Sprintf("bytes=%d-%d", start, start+131071), ""), start, 131072)
	}
	if s := svc.blockCache.Stats(); s.Evictions == 0 || s.UsedBytes > 4<<20 {
		t.Fatalf("unbounded cache: %+v", s)
	}
}

func TestDirectOriginRetryAndFallback(t *testing.T) {
	const size = 3 << 20
	svc, o := newDirectOrigin(t, size)
	o.truncate.Store(true)
	if rec := directRead(t, svc, "GET", "bytes=0-999", ""); rec.Body.Len() != 0 || svc.blockCache.Stats().Entries != 0 {
		t.Fatal("truncated probe admitted")
	}
	o.check(t, directRead(t, svc, "GET", "bytes=0-999", ""), 0, 1000)
	if o.gets.Load() != 2 {
		t.Fatal("expected origin retry")
	}
	if rec := directRead(t, svc, "GET", "bytes=0-999", `"stale"`); rec.Code != 200 || rec.Body.Len() != size {
		t.Fatal("If-Range must fall back to full body")
	}
	if rec := directRead(t, svc, "GET", "bytes=0-9,1024-1033", ""); rec.Code != 206 || !bytes.Contains(rec.Body.Bytes(), []byte("Content-Range: bytes 1024-1033/")) {
		t.Fatal("bad multipart response")
	}
	o.check(t, directRead(t, svc, "GET", "bytes=2097150-2097155", ""), 2097150, 6)
	if o.gets.Load() != 4 {
		t.Fatal("hot cross-block range fetched again")
	}
}

// Run with -benchtime=256x on both revisions. Origins are local and synthetic;
// this includes the loopback server, recorder and byte verification costs.
func BenchmarkDirectOrigin(b *testing.B) {
	for _, hot := range []bool{false, true} {
		b.Run(fmt.Sprintf("hot_%t", hot), func(b *testing.B) {
			svc, o := newDirectOrigin(b, 64<<30)
			const length = 64 << 10
			b.SetBytes(length)
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				block := i % 8192
				if hot {
					block = 0
				}
				start := int64(32<<30) + int64(block)*(2<<20) + 12345
				o.check(b, directRead(b, svc, "GET", fmt.Sprintf("bytes=%d-%d", start, start+length-1), ""), start, length)
			}
			b.StopTimer()
			b.ReportMetric(float64(o.transferred.Load())/float64(b.N), "origin-B/op")
			b.ReportMetric(float64(o.gets.Load()), "GETs")
		})
	}
}
