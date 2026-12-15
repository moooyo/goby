package mediaplane

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type remuxSink struct {
	header http.Header
	io.Writer
}

func (w *remuxSink) Header() http.Header { return w.header }
func (*remuxSink) WriteHeader(int)       {}

// Each request produces its own cold segment from the same synthetic input.
// This times muxing and cache publication, not network writes or source I/O.
func BenchmarkParallelRemuxAdmission(b *testing.B) {
	ra, built, duration := buildVirtualMP4Asset(b, []int{64}, []uint32{32 << 10}, []int64{4000})
	idx, init, err := cmaftest.BuildDirectIndex(built)
	if err != nil {
		b.Fatal(err)
	}
	ring, err := segcache.NewRingStore(64<<20, "")
	if err != nil {
		b.Fatal(err)
	}
	defer ring.Close()
	asset := AssetMeta{AssetID: 1, MediaRevision: 1, Container: "mp4", RelPath: "local.mp4", FileSize: ra.fileSize, DurationMS: duration}
	backend := &virtualFileBackend{files: map[string]virtualFileEntry{asset.RelPath: {ra: ra, size: ra.fileSize}}}
	svc := &Service{gridMS: 4000, segments: ring, assets: &mapAssetResolver{backend: backend, assets: map[int64]AssetMeta{1: asset}}}
	cached := svc.buildCachedMediaIndex(idx, init)
	var seq atomic.Int64
	b.SetBytes(2 << 20)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		sink := &remuxSink{make(http.Header), io.Discard}
		p := remuxStreamParams{asset: asset, cached: cached, isVideo: true, segSpec: cached.segments[0], segCount: 1, relEndMS: duration, admissionLimit: 4 << 20, contentType: "video/mp4"}
		streamFn := makeRemuxStreamFn(p, false)
		for pb.Next() {
			p.key = segcache.SegmentKey{AssetID: seq.Add(1), MediaRevision: 1, Track: "video"}
			if err := svc.serveRemuxChunksStreaming(b.Context(), sink, nil, p, true, streamFn); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	if stats := ring.Stats(); stats.Entries == 0 || stats.Hits != 0 || stats.UsedBytes > stats.MaxBytes {
		b.Fatalf("unexpected admission: %+v", stats)
	}
}
