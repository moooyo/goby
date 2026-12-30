package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

type countingRangeBackend struct {
	storage.Backend
	rangeCalls atomic.Int64
	gate       chan struct{} // optional gate to synchronize concurrent singleflight tests
	onRange    func(relPath string, offset, length int64)
}

func (c *countingRangeBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	if c.gate != nil {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.rangeCalls.Add(1)
	if c.onRange != nil {
		c.onRange(relPath, offset, length)
	}
	return c.Backend.OpenRange(ctx, relPath, offset, length)
}

func (c *countingRangeBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	st, err := c.Backend.Stat(ctx, relPath)
	if err != nil {
		return nil, 0, err
	}
	return &countingRangeReaderAt{ctx: ctx, backend: c, relPath: relPath, size: st.Size}, st.Size, nil
}

type countingRangeReaderAt struct {
	ctx     context.Context
	backend *countingRangeBackend
	relPath string
	size    int64
}

func (r *countingRangeReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.size {
		return 0, io.EOF
	}
	want := int64(len(p))
	if off+want > r.size {
		want = r.size - off
	}
	rc, err := r.backend.OpenRange(r.ctx, r.relPath, off, want)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rc.Close() }()
	n, rerr := io.ReadFull(rc, p[:want])
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		return n, rerr
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *countingRangeReaderAt) Close() error { return nil }

type gatedReaderBackend struct {
	storage.Backend
	opening, release chan struct{}
	closed           atomic.Int32
}

type gatedReader struct {
	*bytes.Reader
	owner *gatedReaderBackend
}

func (r *gatedReader) Close() error {
	r.owner.closed.Add(1)
	return nil
}

func (b *gatedReaderBackend) OpenReaderAt(ctx context.Context, _ string) (storage.ReaderAtCloser, int64, error) {
	close(b.opening)
	select {
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	case <-b.release:
		return &gatedReader{bytes.NewReader([]byte{1}), b}, 1, nil
	}
}

func TestBlockReadAheadCloseDuringLazyOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	b := &gatedReaderBackend{opening: make(chan struct{}), release: make(chan struct{})}
	cache := NewBlockReadAheadCache(64<<10, 1<<20)
	defer cache.Close()
	r := cache.WrapLazyReaderAt(ctx, 1, 1, 1, b, "fixture")
	done := make(chan error, 1)
	go func() {
		_, release, err := r.acquireLazyReaderAt(ctx)
		if err == nil {
			release()
		}
		done <- err
	}()
	select {
	case <-b.opening:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	close(b.release)
	if err := <-done; err == nil || b.closed.Load() != 1 {
		t.Fatalf("late descriptor: err=%v closes=%d", err, b.closed.Load())
	}
}

func TestBlockReadAheadDuplicatePrefetchDoesNotConsumeWorkers(t *testing.T) {
	const block = 64 << 10
	cache := NewBlockReadAheadCache(block, 4*block)
	defer cache.Close()
	b := &countingRangeBackend{gate: make(chan struct{})}
	for range 100 {
		cache.PrefetchRange(t.Context(), 1, 1, 2*block, b, "fixture", 0, block)
	}
	cache.PrefetchRange(t.Context(), 1, 1, 2*block, b, "fixture", block, block)
	if got := cache.prefetches.Load(); got != 2 {
		t.Fatalf("scheduled %d prefetches for two unique blocks", got)
	}
}

func TestBlockReadAheadCache_SingleflightAndEviction(t *testing.T) {
	t.Parallel()

	const blockSize = 64 << 10 // 64 KiB
	const totalSize = 4 * blockSize
	payload := make([]byte, totalSize)
	for i := range payload {
		payload[i] = byte((i * 31) ^ (i >> 8))
	}

	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"file.bin": payload})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	gate := make(chan struct{})
	cb := &countingRangeBackend{Backend: mem, gate: gate}

	// Budget holds 2 blocks (128 KiB).
	cache := NewBlockReadAheadCache(blockSize, 2*blockSize)
	defer func() { _ = cache.Close() }()

	ra := cache.WrapReaderAt(context.Background(), 101, 1, totalSize, cb, "file.bin")
	defer func() { _ = ra.Close() }()

	// 1. 16 concurrent readers hitting different offsets in block 0 -> ONE OpenRange call!
	const readers = 16
	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			off := int64(idx * 1024)
			buf := make([]byte, 2048)
			n, rerr := ra.ReadAt(buf, off)
			if rerr != nil || n != len(buf) {
				errs <- errors.New("short/error concurrent read")
				return
			}
			if !bytes.Equal(buf, payload[off:off+int64(len(buf))]) {
				errs <- errors.New("concurrent read payload mismatch")
			}
		}(i)
	}

	// Release the gate once goroutines have queued on singleflight.
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent reader error: %v", err)
	}

	if got := cb.rangeCalls.Load(); got != 1 {
		t.Fatalf("concurrent singleflight OpenRange calls = %d, want 1", got)
	}

	// 2. Deterministic LRU eviction (budget = 2 blocks) on a clean cache so
	//    concurrent singleflight scheduling in step 1 cannot promote block 0
	//    into SLRU protected before step 2 begins.
	evictCache := NewBlockReadAheadCache(blockSize, 2*blockSize)
	defer func() { _ = evictCache.Close() }()
	cb.gate = nil
	cb.rangeCalls.Store(0)
	evictRA := evictCache.WrapReaderAt(context.Background(), 102, 1, totalSize, cb, "file.bin")
	defer func() { _ = evictRA.Close() }()

	buf := make([]byte, 512)
	if _, err := evictRA.ReadAt(buf, 0); err != nil {
		t.Fatalf("ReadAt block 0: %v", err)
	}
	if _, err := evictRA.ReadAt(buf, blockSize+100); err != nil {
		t.Fatalf("ReadAt block 1: %v", err)
	}
	if _, err := evictRA.ReadAt(buf, 2*blockSize+200); err != nil {
		t.Fatalf("ReadAt block 2: %v", err)
	}
	st := evictCache.Stats()
	if st.UsedBytes > 2*blockSize {
		t.Fatalf("LRU UsedBytes = %d exceeds budget %d", st.UsedBytes, 2*blockSize)
	}
	if st.Evictions < 1 {
		t.Fatalf("expected >= 1 LRU eviction, got %+v", st)
	}

	// Re-reading evicted block 0 must trigger a fresh OpenRange call.
	before := cb.rangeCalls.Load()
	if _, err := evictRA.ReadAt(buf, 0); err != nil {
		t.Fatalf("ReadAt evicted block 0: %v", err)
	}
	if cb.rangeCalls.Load() != before+1 {
		t.Fatalf("expected OpenRange on evicted block 0: before=%d after=%d", before, cb.rangeCalls.Load())
	}
}

func TestBlockReadAheadCacheConcurrentCloseAndPrefetch(t *testing.T) {
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"clip": make([]byte, 4096)})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	for range 50 {
		cache := NewBlockReadAheadCache(1024, 4096)
		var group sync.WaitGroup
		for id := range 8 {
			group.Go(func() { cache.PrefetchRange(t.Context(), int64(id+1), 1, 4096, mem, "clip", 0, 4096) })
		}
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}
		group.Wait()
		if s := cache.Stats(); s.Entries != 0 || len(cache.prefetchSem) != 0 {
			t.Fatalf("prefetch survived shutdown: %+v", s)
		}
	}
}

func TestBlockReadAheadCache_AsyncPrefetch(t *testing.T) {
	t.Parallel()

	const blockSize = 64 << 10
	payload := bytes.Repeat([]byte("PREFETCH-BLOCK-DATA!"), 10_000) // ~200 KiB (4 blocks)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"video.mp4": payload})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	cb := &countingRangeBackend{Backend: mem}
	cache := NewBlockReadAheadCache(blockSize, 16*blockSize)
	defer func() { _ = cache.Close() }()

	ra := cache.WrapReaderAt(context.Background(), 202, 1, int64(len(payload)), cb, "video.mp4")
	defer func() { _ = ra.Close() }()

	// Prefetch block 1 and block 2 asynchronously.
	ra.Prefetch(context.Background(), blockSize, blockSize+1024)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cb.rangeCalls.Load() >= 2 && cache.Stats().Entries >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	callsAfterPrefetch := cb.rangeCalls.Load()
	if callsAfterPrefetch != 2 {
		t.Fatalf("prefetch OpenRange calls = %d, want 2", callsAfterPrefetch)
	}

	// Now read across block 1 -> block 2 boundary: must be 100% cache hits (0 new OpenRange calls).
	buf := make([]byte, 8192)
	off := int64(blockSize + blockSize - 4096)
	n, err := ra.ReadAt(buf, off)
	if err != nil || n != len(buf) {
		t.Fatalf("ReadAt prefetched boundary = (%d, %v)", n, err)
	}
	if !bytes.Equal(buf, payload[off:off+int64(len(buf))]) {
		t.Fatalf("ReadAt prefetched payload mismatch")
	}
	if cb.rangeCalls.Load() != callsAfterPrefetch {
		t.Fatalf("expected 0 new OpenRange calls after prefetch, got %d -> %d", callsAfterPrefetch, cb.rangeCalls.Load())
	}
}

func TestBlockReadAheadCache_MP4CrossTrackVideoAudioSharing(t *testing.T) {
	t.Parallel()

	mp4Bytes := buildMultiGOPSyntheticAVMP4(3, 4, 2048, 512)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/av.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	cb := &countingRangeBackend{Backend: mem}
	segStore, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	svc, err := NewService(Config{
		Signer:              newTestSigner(t),
		Segments:            segStore,
		RemuxEngine:         newTestRemuxEngine(),
		BlockCacheBlockSize: 2 << 20, // 2 MiB aligned blocks (covers entire synthetic MP4 in 1 block)
		BlockCacheMaxBytes:  16 << 20,
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				7001: {
					AssetID:       7001,
					LibraryID:     1,
					RelPath:       "movies/av.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    12_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true},
					},
				},
			},
			backend: cb,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	ctx := context.Background()

	// Warm index first so we measure only Tier 1 Remux segment reads.
	asset, err := svc.resolveAssetMeta(ctx, 7001)
	if err != nil {
		t.Fatalf("resolveAsset: %v", err)
	}
	if _, err := svc.getOrLoadIndex(ctx, asset); err != nil {
		t.Fatalf("getOrLoadIndex: %v", err)
	}

	// BuildIndex already fetched aligned 2 MiB block 0 once through BlockReadAheadCache.
	// Both video seg 0 and audio seg 0 MUST reuse that exact cached block (total = 1 OpenRange call).
	recV := httptest.NewRecorder()
	reqV := httptest.NewRequest(http.MethodGet, "/media/v1/assets/7001/cmaf/remux/video/0.m4s", nil)
	if err := svc.ServeRemuxSegment(ctx, recV, reqV, 7001, "video", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 0): %v", err)
	}
	if recV.Code != http.StatusOK || recV.Body.Len() == 0 {
		t.Fatalf("video seg 0 status=%d len=%d", recV.Code, recV.Body.Len())
	}
	if callsAfterVideo := cb.rangeCalls.Load(); callsAfterVideo != 1 {
		t.Fatalf("total OpenRange calls after index + video seg 0 = %d, want 1", callsAfterVideo)
	}

	// 2. Serve audio seg 0 -> MUST share the exact same cached block (0 extra OpenRange calls!).
	recA := httptest.NewRecorder()
	reqA := httptest.NewRequest(http.MethodGet, "/media/v1/assets/7001/cmaf/remux/audio-1/0.m4s", nil)
	if err := svc.ServeRemuxSegment(ctx, recA, reqA, 7001, "audio-1", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(audio-1, 0): %v", err)
	}
	if recA.Code != http.StatusOK || recA.Body.Len() == 0 {
		t.Fatalf("audio seg 0 status=%d len=%d", recA.Code, recA.Body.Len())
	}
	if callsAfterAudio := cb.rangeCalls.Load(); callsAfterAudio != 1 {
		t.Fatalf("expected audio seg 0 to share video block with 0 extra OpenRange calls, got total %d", callsAfterAudio)
	}
}

func TestServeDirect_NonSeekableBackendCoalescesIntoAlignedBlocks(t *testing.T) {
	t.Parallel()

	// 3 MiB file: unbuffered http.ServeContent io.Copy (32 KiB chunks) would make
	// ~96 ReadAt/OpenRange calls. With 2 MiB BlockReadAheadCache it makes ONLY 2!
	const fileSize = 3 << 20
	payload := make([]byte, fileSize)
	for i := 0; i < fileSize; i += 4096 {
		payload[i] = byte(i >> 12)
		payload[i+1] = 0xAB
	}

	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/big.mkv": payload})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	cb := &countingRangeBackend{Backend: mem}
	svc, err := NewService(Config{
		Signer:              newTestSigner(t),
		BlockCacheBlockSize: 2 << 20, // 2 MiB
		BlockCacheMaxBytes:  16 << 20,
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				7002: {
					AssetID:       7002,
					LibraryID:     1,
					RelPath:       "movies/big.mkv",
					FileSize:      fileSize,
					Container:     "mkv",
					MediaRevision: 2,
				},
			},
			backend: cb,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Full GET via ServeDirect -> 2 aligned 2 MiB Range reads instead of ~96 32 KiB reads.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/7002/direct", nil)
	if err := svc.ServeDirect(context.Background(), rec, req, 7002); err != nil {
		t.Fatalf("ServeDirect full: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("ServeDirect status = %d, want 200", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("ServeDirect full body mismatch (len=%d)", rec.Body.Len())
	}
	if got := cb.rangeCalls.Load(); got != 2 {
		t.Fatalf("ServeDirect 3 MiB OpenRange calls = %d, want 2", got)
	}

	// Subsequent HTTP 206 Range request inside cached file -> 0 extra OpenRange calls!
	recRange := httptest.NewRecorder()
	reqRange := httptest.NewRequest(http.MethodGet, "/media/v1/assets/7002/direct", nil)
	reqRange.Header.Set("Range", "bytes=1048576-1179647")
	if err := svc.ServeDirect(context.Background(), recRange, reqRange, 7002); err != nil {
		t.Fatalf("ServeDirect 206: %v", err)
	}
	if recRange.Code != http.StatusPartialContent {
		t.Fatalf("ServeDirect range status = %d, want 206", recRange.Code)
	}
	if !bytes.Equal(recRange.Body.Bytes(), payload[1048576:1179648]) {
		t.Fatalf("ServeDirect 206 body mismatch")
	}
	if got := cb.rangeCalls.Load(); got != 2 {
		t.Fatalf("expected 0 extra OpenRange calls for cached 206 range, total = %d", got)
	}
}

func TestSegmentByteRangeLookup(t *testing.T) {
	t.Parallel()

	mp4Bytes, fix := buildStandardMP4StubFixture("byte-range", 2, 2048, 512)
	idx := fix.Index.ToMultiAudioIndex(int64(len(mp4Bytes)))
	segs := idx.Segments(4000)
	if len(segs) == 0 {
		t.Fatal("expected >= 1 segment")
	}
	off, length, ok := idx.SegmentByteRange(segs[0])
	if !ok || off < 0 || length <= 0 || off+length > int64(len(mp4Bytes)) {
		t.Fatalf("SegmentByteRange = (%d, %d, %v) invalid for len=%d", off, length, ok, len(mp4Bytes))
	}
}

func TestBlockReadAheadCache_LargeOffsetContinuousSeekStress(t *testing.T) {
	t.Parallel()

	const (
		fileSize  = int64(64<<30) + 777 // > 64 GiB with unaligned tail
		blockSize = int64(256 << 10)    // 256 KiB blocks so stress exercises many evictions fast
		maxBytes  = 4 * blockSize       // 1 MiB strict LRU budget
	)
	backend := newSyntheticLargeFileBackend(fileSize)
	cache := NewBlockReadAheadCache(blockSize, maxBytes)

	// Offsets spanning 0, uint32 boundary (4 GiB - 17), 32 GiB+, and unaligned EOF tail.
	anchors := []int64{
		0,
		blockSize - 37,
		(4 << 30) - 17,
		(4 << 30) + blockSize - 11,
		(32 << 30) + 12345,
		(48 << 30) + 3*blockSize - 99,
		fileSize - 512,
		fileSize - blockSize - 13,
	}

	const (
		workers = 24
		rounds  = 48
	)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			ra := cache.WrapReaderAt(ctx, 9001, 1, fileSize, backend, "huge.mkv")
			defer func() { _ = ra.Close() }()

			buf := make([]byte, 4096)
			for r := range rounds {
				base := anchors[(id*7+r*3)%len(anchors)]
				off := base + int64((id+r)%5)*1024
				if off >= fileSize {
					off = fileSize - 128
				}
				wantLen := min(int64(len(buf)), fileSize-off)

				switch (id + r) % 3 {
				case 0:
					// ReadAt across block and uint32 boundaries.
					n, err := ra.ReadAt(buf, off)
					if wantLen < int64(len(buf)) {
						if !errors.Is(err, io.EOF) || int64(n) != wantLen {
							t.Errorf("ReadAt tail off=%d got (%d,%v) want (%d,EOF)", off, n, err, wantLen)
							return
						}
					} else if err != nil || int64(n) != wantLen {
						t.Errorf("ReadAt off=%d got (%d,%v)", off, n, err)
						return
					}
					backend.verify(t, buf[:n], off)
				case 1:
					// ReadSpan (both single-block zero-copy and multi-block assembly).
					spanLen := int64(8192)
					if (id+r)%6 == 1 {
						spanLen = blockSize + 1500 // cross-block span
					}
					span, err := ra.ReadSpan(off, spanLen)
					expLen := min(spanLen, fileSize-off)
					if expLen < spanLen {
						if !errors.Is(err, io.EOF) || int64(len(span)) != expLen {
							t.Errorf("ReadSpan tail off=%d got (%d,%v) want (%d,EOF)", off, len(span), err, expLen)
							return
						}
					} else if err != nil || int64(len(span)) != expLen {
						t.Errorf("ReadSpan off=%d len=%d got (%d,%v)", off, spanLen, len(span), err)
						return
					}
					backend.verify(t, span, off)
				default:
					// Interleave Prefetch with immediate ReadAt.
					ra.Prefetch(ctx, off, blockSize*2)
					n, err := ra.ReadAt(buf[:1024], off)
					expLen := min(int64(1024), fileSize-off)
					if (expLen < 1024 && !errors.Is(err, io.EOF)) || (expLen == 1024 && err != nil) || int64(n) != expLen {
						t.Errorf("ReadAt after prefetch off=%d got (%d,%v)", off, n, err)
						return
					}
					backend.verify(t, buf[:n], off)
				}

				if st := cache.Stats(); st.UsedBytes > maxBytes {
					t.Errorf("LRU UsedBytes=%d exceeded budget=%d", st.UsedBytes, maxBytes)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	if st := cache.Stats(); st.UsedBytes > maxBytes || st.Evictions == 0 {
		t.Fatalf("unexpected cache stats after stress: %+v", st)
	}
	if err := cache.Close(); err != nil {
		t.Fatalf("cache.Close: %v", err)
	}
	if st := cache.Stats(); st.Entries != 0 || st.UsedBytes != 0 || len(cache.prefetchSem) != 0 || cache.fgLoading.Load() != 0 || len(cache.cancelBufs) != 0 {
		t.Fatalf("cache state leaked after Close: stats=%+v prefetchSem=%d fgLoading=%d cancelBufs=%d",
			st, len(cache.prefetchSem), cache.fgLoading.Load(), len(cache.cancelBufs))
	}
}

func TestBlockReadAheadCache_CancelAbortsMidBlockReadAndSkipsLRU(t *testing.T) {
	t.Parallel()

	const (
		blockSize = int64(256 << 10)
		fileSize  = int64(40 << 30)
		chunkStep = 16 << 10
	)
	backend := newSyntheticLargeFileBackend(fileSize)
	cache := NewBlockReadAheadCache(blockSize, blockSize) // budget = 1 block so any pollution evicts block 0
	defer func() { _ = cache.Close() }()

	// Warm block 0 so it sits hot in the 1-block LRU.
	warmRA := cache.WrapReaderAt(context.Background(), 501, 1, fileSize, backend, "seek.mkv")
	defer func() { _ = warmRA.Close() }()
	warmBuf := make([]byte, 4096)
	if _, err := warmRA.ReadAt(warmBuf, 0); err != nil {
		t.Fatalf("warm ReadAt: %v", err)
	}
	backend.verify(t, warmBuf, 0)
	bytesAfterWarm := backend.readBytes.Load()

	// Configure the backend to pause after the first 16 KiB chunk on a large-offset seek.
	firstChunkDone := make(chan struct{})
	readExited := make(chan struct{})
	var firstOnce, exitOnce sync.Once
	backend.chunkStep = chunkStep
	backend.onRead = func(ctx context.Context, _ int64, delivered int) error {
		if delivered >= chunkStep {
			firstOnce.Do(func() { close(firstChunkDone) })
			<-ctx.Done()
			exitOnce.Do(func() { close(readExited) })
			return ctx.Err()
		}
		return nil
	}

	seekCtx, cancelSeek := context.WithCancel(context.Background())
	seekRA := cache.WrapReaderAt(seekCtx, 501, 1, fileSize, backend, "seek.mkv")
	defer func() { _ = seekRA.Close() }()

	seekOff := int64(32<<30) + 4096
	errCh := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		_, err := seekRA.ReadAt(buf, seekOff)
		errCh <- err
	}()

	select {
	case <-firstChunkDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first chunk of seek read")
	}
	cancelSeek()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled seek err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled seek did not return promptly")
	}
	select {
	case <-readExited:
	case <-time.After(3 * time.Second):
		t.Fatal("backend read goroutine did not observe cancellation")
	}

	// Wait for the singleflight goroutine to recycle its scratch buffer.
	deadline := time.Now().Add(2 * time.Second)
	for len(cache.cancelBufs) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}

	// Backend must NOT have drained the full 256 KiB block.
	extraRead := backend.readBytes.Load() - bytesAfterWarm
	if extraRead >= blockSize {
		t.Fatalf("cancelled seek drained %d bytes (full block=%d); expected early abort", extraRead, blockSize)
	}
	// Cancelled block must NOT have evicted hot block 0 from the 1-block LRU.
	if st := cache.Stats(); st.Evictions != 0 {
		t.Fatalf("cancelled seek polluted LRU and caused %d evictions", st.Evictions)
	}
	opensBeforeRecheck := backend.openCalls.Load()
	if _, err := warmRA.ReadAt(warmBuf, 128); err != nil {
		t.Fatalf("re-read hot block 0: %v", err)
	}
	if backend.openCalls.Load() != opensBeforeRecheck {
		t.Fatalf("hot block 0 was evicted by cancelled seek")
	}

	// Subsequent seek reuses the recycled cancelBuf safely with exact byte accuracy.
	backend.onRead = nil
	backend.chunkStep = 0
	nextRA := cache.WrapReaderAt(context.Background(), 501, 1, fileSize, backend, "seek.mkv")
	defer func() { _ = nextRA.Close() }()
	got := make([]byte, int(blockSize))
	nextOff := int64(36 << 30)
	if n, err := nextRA.ReadAt(got, nextOff); err != nil || n != len(got) {
		t.Fatalf("subsequent ReadAt = (%d,%v)", n, err)
	}
	backend.verify(t, got, nextOff)
}

func TestBlockReadAheadCache_PrefetchSkipsForegroundInFlightAndShedsUnderLoad(t *testing.T) {
	t.Parallel()

	const blockSize = int64(64 << 10)
	const fileSize = 64 * blockSize

	t.Run("skips_foreground_inflight_no_ghost_waiter", func(t *testing.T) {
		started := make(chan struct{})
		loadCtxCanceled := make(chan struct{})
		backend := newSyntheticLargeFileBackend(fileSize)
		var startOnce sync.Once
		backend.onRead = func(ctx context.Context, _ int64, _ int) error {
			startOnce.Do(func() { close(started) })
			<-ctx.Done()
			close(loadCtxCanceled)
			return ctx.Err()
		}

		cache := NewBlockReadAheadCache(blockSize, 16*blockSize)
		defer func() { _ = cache.Close() }()

		fgCtx, cancelFG := context.WithCancel(context.Background())
		ra := cache.WrapReaderAt(fgCtx, 601, 1, fileSize, backend, "movie.mkv")
		defer func() { _ = ra.Close() }()

		errCh := make(chan error, 1)
		go func() {
			buf := make([]byte, 1024)
			_, err := ra.ReadAt(buf, 0)
			errCh <- err
		}()

		<-started
		// Prefetching the same block that is actively loading for a foreground
		// reader must skip it instead of attaching a non-cancellable waiter.
		cache.PrefetchRange(context.Background(), 601, 1, fileSize, backend, "movie.mkv", 0, blockSize)
		if got := cache.Stats().Prefetches; got != 0 {
			t.Fatalf("PrefetchRange scheduled %d workers for a foreground in-flight block, want 0", got)
		}

		// Cancelling the foreground request must cancel the backend load immediately.
		cancelFG()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("fg err = %v, want context.Canceled", err)
		}
		select {
		case <-loadCtxCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("backend loadCtx was not cancelled after foreground cancellation (ghost waiter leaked)")
		}
	})

	t.Run("sheds_prefetch_under_foreground_seek_storm", func(t *testing.T) {
		gate := make(chan struct{})
		var entered atomic.Int64
		allEntered := make(chan struct{})
		backend := newSyntheticLargeFileBackend(fileSize)
		backend.onRead = func(ctx context.Context, _ int64, _ int) error {
			if entered.Add(1) == maxForegroundLoadsForPrefetch {
				close(allEntered)
			}
			select {
			case <-gate:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		cache := NewBlockReadAheadCache(blockSize, 32*blockSize)
		defer func() { _ = cache.Close() }()

		var wg sync.WaitGroup
		for i := range maxForegroundLoadsForPrefetch {
			wg.Add(1)
			go func(blk int64) {
				defer wg.Done()
				ra := cache.WrapReaderAt(context.Background(), 602, 1, fileSize, backend, "storm.mkv")
				defer func() { _ = ra.Close() }()
				buf := make([]byte, 256)
				_, _ = ra.ReadAt(buf, blk*blockSize)
			}(int64(i))
		}

		select {
		case <-allEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for foreground loads to saturate")
		}

		// While foreground loads are saturated, speculative prefetch must yield.
		cache.PrefetchRange(context.Background(), 602, 1, fileSize, backend, "storm.mkv", 20*blockSize, blockSize)
		if got := cache.Stats().Prefetches; got != 0 {
			t.Fatalf("PrefetchRange scheduled %d under foreground saturation, want 0", got)
		}

		close(gate)
		wg.Wait()

		// Once foreground pressure clears, prefetch resumes normally.
		backend.onRead = nil
		cache.PrefetchRange(context.Background(), 602, 1, fileSize, backend, "storm.mkv", 20*blockSize, blockSize)
		if got := cache.Stats().Prefetches; got != 1 {
			t.Fatalf("PrefetchRange after foreground drain = %d, want 1", got)
		}
	})

	t.Run("caps_prefetch_blocks_to_avoid_self_eviction", func(t *testing.T) {
		cache := NewBlockReadAheadCache(blockSize, 2*blockSize) // 2-block budget -> cap to 1 prefetch block
		defer func() { _ = cache.Close() }()
		b := &countingRangeBackend{gate: make(chan struct{})}
		cache.PrefetchRange(context.Background(), 603, 1, fileSize, b, "tiny.mkv", 0, 4*blockSize)
		if got := cache.Stats().Prefetches; got != 1 {
			t.Fatalf("2-block cache scheduled %d prefetches in one call, want 1", got)
		}
	})
}

type lazyRaceBackend struct {
	storage.Backend
	payload       []byte
	openStarted   chan struct{}
	openRelease   chan struct{}
	readStarted   chan struct{}
	readRelease   chan struct{}
	openOnce      sync.Once
	readOnce      sync.Once
	readerCloses  atomic.Int32
	openRangeHits atomic.Int32
}

type lazyRaceReaderAt struct {
	owner  *lazyRaceBackend
	closed atomic.Bool
}

func (r *lazyRaceReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if r.owner.readStarted != nil {
		r.owner.readOnce.Do(func() { close(r.owner.readStarted) })
		<-r.owner.readRelease
	}
	if r.closed.Load() {
		return 0, errors.New("use of closed file")
	}
	if off >= int64(len(r.owner.payload)) {
		return 0, io.EOF
	}
	n := copy(p, r.owner.payload[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *lazyRaceReaderAt) Close() error {
	if r.closed.CompareAndSwap(false, true) {
		r.owner.readerCloses.Add(1)
	}
	return nil
}

func (b *lazyRaceBackend) OpenReaderAt(ctx context.Context, _ string) (storage.ReaderAtCloser, int64, error) {
	if b.openStarted != nil {
		b.openOnce.Do(func() { close(b.openStarted) })
		select {
		case <-b.openRelease:
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	return &lazyRaceReaderAt{owner: b}, int64(len(b.payload)), nil
}

func (b *lazyRaceBackend) OpenRange(ctx context.Context, _ string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.openRangeHits.Add(1)
	if offset >= int64(len(b.payload)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	end := min(int64(len(b.payload)), offset+length)
	return io.NopCloser(bytes.NewReader(b.payload[offset:end])), nil
}

func TestBlockReadAheadCache_LazyReaderLeaderCancelClosePreservesWaiter(t *testing.T) {
	t.Parallel()

	const blockSize = int64(64 << 10)
	payload := make([]byte, blockSize)
	for i := range payload {
		payload[i] = byte((i * 19) ^ (i >> 6))
	}

	t.Run("leader_closes_during_open_waiter_falls_back_to_OpenRange", func(t *testing.T) {
		b := &lazyRaceBackend{
			payload:     payload,
			openStarted: make(chan struct{}),
			openRelease: make(chan struct{}),
		}
		cache := NewBlockReadAheadCache(blockSize, 4*blockSize)
		defer func() { _ = cache.Close() }()

		ctxA, cancelA := context.WithCancel(context.Background())
		raA := cache.WrapLazyReaderAt(ctxA, 701, 1, blockSize, b, "a.mp4")
		raB := cache.WrapLazyReaderAt(context.Background(), 701, 1, blockSize, b, "a.mp4")
		defer func() { _ = raB.Close() }()

		errA := make(chan error, 1)
		go func() {
			buf := make([]byte, 1024)
			_, err := raA.ReadAt(buf, 0)
			errA <- err
		}()
		<-b.openStarted

		gotB := make([]byte, 1024)
		errB := make(chan error, 1)
		go func() {
			_, err := raB.ReadAt(gotB, 512)
			errB <- err
		}()

		// Wait until waiter B has joined the singleflight before cancelling leader A.
		deadline := time.Now().Add(2 * time.Second)
		for cache.flights.Coalesced() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader A err = %v, want context.Canceled", err)
		}
		if err := raA.Close(); err != nil {
			t.Fatalf("raA.Close: %v", err)
		}
		close(b.openRelease)

		if err := <-errB; err != nil {
			t.Fatalf("waiter B failed after leader A Close: %v", err)
		}
		if !bytes.Equal(gotB, payload[512:1536]) {
			t.Fatalf("waiter B payload mismatch")
		}
		if b.readerCloses.Load() != 1 {
			t.Fatalf("late lazy descriptor closes = %d, want 1", b.readerCloses.Load())
		}
		if b.openRangeHits.Load() != 1 {
			t.Fatalf("expected fallback OpenRange hit=1, got %d", b.openRangeHits.Load())
		}
	})

	t.Run("leader_closes_during_ReadAt_pins_descriptor_until_complete", func(t *testing.T) {
		b := &lazyRaceBackend{
			payload:     payload,
			readStarted: make(chan struct{}),
			readRelease: make(chan struct{}),
		}
		cache := NewBlockReadAheadCache(blockSize, 4*blockSize)
		defer func() { _ = cache.Close() }()

		ctxA, cancelA := context.WithCancel(context.Background())
		raA := cache.WrapLazyReaderAt(ctxA, 702, 1, blockSize, b, "b.mp4")
		raB := cache.WrapLazyReaderAt(context.Background(), 702, 1, blockSize, b, "b.mp4")
		defer func() { _ = raB.Close() }()

		errA := make(chan error, 1)
		go func() {
			buf := make([]byte, 1024)
			_, err := raA.ReadAt(buf, 0)
			errA <- err
		}()
		<-b.readStarted

		gotB := make([]byte, 2048)
		errB := make(chan error, 1)
		go func() {
			_, err := raB.ReadAt(gotB, 1024)
			errB <- err
		}()

		deadline := time.Now().Add(2 * time.Second)
		for cache.flights.Coalesced() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader A err = %v, want context.Canceled", err)
		}
		// Close leader A while ReadAt is still executing for waiter B.
		if err := raA.Close(); err != nil {
			t.Fatalf("raA.Close: %v", err)
		}
		if b.readerCloses.Load() != 0 {
			t.Fatalf("descriptor closed prematurely while ReadAt in flight")
		}
		close(b.readRelease)

		if err := <-errB; err != nil {
			t.Fatalf("waiter B failed after leader A Close during ReadAt: %v", err)
		}
		if !bytes.Equal(gotB, payload[1024:3072]) {
			t.Fatalf("waiter B payload mismatch")
		}
		deadline = time.Now().Add(2 * time.Second)
		for b.readerCloses.Load() != 1 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if b.readerCloses.Load() != 1 {
			t.Fatalf("lazy descriptor not closed after ReadAt completed: closes=%d", b.readerCloses.Load())
		}
	})
}

func TestBlockReadAheadCache_ReadSpanCancelAndOverflowGuards(t *testing.T) {
	t.Parallel()

	const blockSize = int64(64 << 10)
	backend := newSyntheticLargeFileBackend(10 * blockSize)
	cache := NewBlockReadAheadCache(blockSize, 4*blockSize)
	defer func() { _ = cache.Close() }()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	raCanceled := cache.WrapReaderAt(canceledCtx, 801, 1, 10*blockSize, backend, "x.mkv")
	defer func() { _ = raCanceled.Close() }()
	if _, err := raCanceled.ReadSpan(0, 4*blockSize); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadSpan on cancelled ctx = %v, want context.Canceled", err)
	}
	if backend.openCalls.Load() != 0 {
		t.Fatalf("cancelled ReadSpan issued %d backend calls, want 0", backend.openCalls.Load())
	}

	// Overflow guards at extreme int64 offsets (unknown file size = 0).
	raUnknown := cache.WrapReaderAt(context.Background(), 802, 1, 0, backend, "x.mkv")
	defer func() { _ = raUnknown.Close() }()
	if _, err := raUnknown.ReadAt(make([]byte, 16), math.MaxInt64-4); err == nil {
		t.Fatal("expected overflow error for ReadAt near math.MaxInt64")
	}
	if _, err := raUnknown.ReadSpan(math.MaxInt64-4, 16); err == nil {
		t.Fatal("expected overflow error for ReadSpan near math.MaxInt64")
	}
	// PrefetchRange must not panic or overflow with huge length at huge offset.
	cache.PrefetchRange(context.Background(), 802, 1, 0, backend, "x.mkv", int64(40<<30)+123, math.MaxInt64)
}

func TestRemuxLargeOffsetCO64InterleavedMP4AndRangeProxyCancel(t *testing.T) {
	t.Parallel()

	// Build a virtual >40 GiB MP4 where video and audio reads at >40 GiB offsets
	// share the exact same aligned 2 MiB blocks inside BlockReadAheadCache via
	// loopbackRangeProxy.
	const (
		baseOff    = int64(40<<30) + 4096
		numFrames  = 16
		videoSize  = 200 << 10
		audioSize  = 512
		totalDurMS = int64(4_000)
	)
	var (
		vOffsets = make([]int64, numFrames)
		aOffsets = make([]int64, numFrames)
		curOff   = baseOff
	)
	for i := range numFrames {
		vOffsets[i] = curOff
		curOff += videoSize
		aOffsets[i] = curOff
		curOff += audioSize
	}
	fileSize := curOff

	synth := newSyntheticLargeFileBackend(fileSize)
	sampleRA := &largeOffsetAVReaderAt{
		fileSize: fileSize,
		vOffsets: vOffsets,
		vSize:    videoSize,
		aOffsets: aOffsets,
		aSize:    audioSize,
		fallback: synth,
	}
	backend := &virtualFileBackend{
		files: map[string]virtualFileEntry{
			"movies/40gib-4k.mp4": {ra: sampleRA, size: fileSize},
		},
	}

	fix := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mp4",
			DurationMS:       totalDurMS,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack: &RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   90_000,
				Width:       3840,
				Height:      2160,
				CodecConfig: []byte{0x01, 0x64, 0x00, 0x33, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x33, 0x01, 0x00, 0x02, 0x68, 0xEE},
			},
			AudioTracks: []RemuxAudioTrack{{
				StreamIndex: 1,
				Codec:       "aac",
				CMAFMuxable: true,
				Timescale:   48_000,
				SampleRate:  48_000,
				Channels:    2,
				SampleSize:  16,
				Language:    "eng",
				CodecConfig: []byte{0x11, 0x90},
			}},
			Segments: []RemuxSegmentEntry{
				{Index: 0, StartMS: 0, EndMS: totalDurMS, ByteOffset: baseOff},
			},
		},
		VideoPayloadSize: map[int64]int{0: numFrames * videoSize},
		AudioPayloadSize: map[int64]int{0: numFrames * audioSize},
	}
	segStore, err := segcache.NewRingStore(32<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = segStore.Close() }()

	svc, err := NewService(Config{
		Signer:              newTestSigner(t),
		Segments:            segStore,
		BlockCacheBlockSize: 2 << 20,
		BlockCacheMaxBytes:  8 << 20,
		RemuxEngine:         newFixedStubRemuxEngine(fix),
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				9401: {
					AssetID:       9401,
					LibraryID:     1,
					RelPath:       "movies/40gib-4k.mp4",
					FileSize:      fileSize,
					Container:     "mp4",
					DurationMS:    totalDurMS,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 3840, Height: 2160},
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Serve video segment at > 40 GiB offset via loopback Range proxy + BlockReadAheadCache.
	recV := httptest.NewRecorder()
	reqV := httptest.NewRequest(http.MethodGet, "/media/v1/assets/9401/remux/video/seg/0.m4s", nil)
	if err := svc.ServeRemuxSegment(context.Background(), recV, reqV, 9401, "video", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 0): %v", err)
	}
	if recV.Code != http.StatusOK || recV.Body.Len() < numFrames*videoSize {
		t.Fatalf("video seg status=%d len=%d", recV.Code, recV.Body.Len())
	}
	readsAfterVideo := backend.readCalls.Load()

	// Serve interleaved audio segment from the exact same cached 2 MiB blocks: 0 extra origin reads!
	recA := httptest.NewRecorder()
	reqA := httptest.NewRequest(http.MethodGet, "/media/v1/assets/9401/remux/audio-1/seg/0.m4s", nil)
	if err := svc.ServeRemuxSegment(context.Background(), recA, reqA, 9401, "audio-1", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(audio-1, 0): %v", err)
	}
	if recA.Code != http.StatusOK || recA.Body.Len() < numFrames*audioSize {
		t.Fatalf("audio seg status=%d len=%d", recA.Code, recA.Body.Len())
	}
	if backend.readCalls.Load() != readsAfterVideo {
		t.Fatalf("interleaved audio remux issued %d extra origin reads, want 0", backend.readCalls.Load()-readsAfterVideo)
	}

	// Verify loopbackRangeProxy cleanup() immediately cancels in-flight backend OpenRange calls.
	readStarted := make(chan struct{})
	loadCanceled := make(chan struct{})
	var startOnce sync.Once
	mkvBytes, _ := buildMultiClusterBlockTestMKV(t)
	memMKV, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/pipe.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memMKV.Close() }()
	blockingMKV := &countingOpenRangeBackend{
		Backend: memMKV,
		openRangeHook: func(ctx context.Context, _, _ int64) error {
			startOnce.Do(func() { close(readStarted) })
			<-ctx.Done()
			close(loadCanceled)
			return ctx.Err()
		},
	}
	svcMKV, err := NewService(Config{
		Signer:              newTestSigner(t),
		BlockCacheBlockSize: 64 << 10,
		BlockCacheMaxBytes:  4 << 20,
	})
	if err != nil {
		t.Fatalf("NewService(mkv): %v", err)
	}
	defer func() { _ = svcMKV.Close() }()

	rangeURL, cleanup, err := svcMKV.OpenRemoteRangeInput(context.Background(), AssetMeta{
		AssetID:       9402,
		RelPath:       "movies/pipe.mkv",
		FileSize:      int64(len(mkvBytes)),
		Container:     "mkv",
		MediaRevision: 1,
	}, blockingMKV)
	if err != nil {
		t.Fatalf("OpenRemoteRangeInput: %v", err)
	}
	go func() {
		resp, gerr := http.Get(rangeURL)
		if gerr == nil && resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-readStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for range proxy OpenRange")
	}
	cleanup()
	select {
	case <-loadCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("closing range proxy lease did not cancel in-flight OpenRange")
	}
}

type largeOffsetAVReaderAt struct {
	fileSize int64
	vOffsets []int64
	vSize    int
	aOffsets []int64
	aSize    int
	fallback *syntheticLargeFileBackend
}

func (r *largeOffsetAVReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.fileSize {
		return 0, io.EOF
	}
	n := r.fallback.fillPattern(p, off)
	// Overlay deterministic AVCC4 H.264 video frames and AAC audio frames in [off, off+n).
	end := off + int64(n)
	for i, vo := range r.vOffsets {
		ve := vo + int64(r.vSize)
		if ve <= off || vo >= end {
			continue
		}
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(r.vSize-4))
		hdr[4] = 0x65
		hdr[5] = byte(0xA0 + i)
		hdr[6] = byte(i ^ 0x55)
		hdr[7] = 0xCC
		for k := range len(hdr) {
			pos := vo + int64(k)
			if pos >= off && pos < end {
				p[pos-off] = hdr[k]
			}
		}
	}
	for i, ao := range r.aOffsets {
		ae := ao + int64(r.aSize)
		if ae <= off || ao >= end {
			continue
		}
		hdr := [4]byte{0x21, byte(0x40 + i), byte(i ^ 0x33), 0x77}
		for k := range len(hdr) {
			pos := ao + int64(k)
			if pos >= off && pos < end {
				p[pos-off] = hdr[k]
			}
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func TestReaderHintDoesNotPinEvictedBlocks(t *testing.T) {
	c := NewBlockReadAheadCache(4096, 4096)
	defer c.Close()
	backend := newSyntheticLargeFileBackend(8192)
	r := c.WrapReaderAt(t.Context(), 1, 1, 8192, backend, "movie")
	defer r.Close()
	data, err := r.ReadSpan(0, 32)
	if err != nil {
		t.Fatal(err)
	}
	hint := r.lastBlock.Load()
	if hint == nil || hint.current.Load() == nil {
		t.Fatal("missing local hint")
	}
	c.put(makeBlockKey(1, 1, "movie", 1), make([]byte, 4096))
	if hint.current.Load() != nil {
		t.Fatal("reader pinned evicted cache data")
	}
	backend.verify(t, data, 0)
	if _, err := r.ReadSpan(0, 32); err != nil || backend.openCalls.Load() != 2 {
		t.Fatalf("reload: %v opens=%d", err, backend.openCalls.Load())
	}
}

func TestBlockReadAheadCache_CancelablePrefetches(t *testing.T) {
	const blockSize = 64 << 10
	const fileSize = 64 * blockSize

	t.Run("non_adjacent_prefetch_cancels_superseded_flight_while_adjacent_stays_alive", func(t *testing.T) {
		b0Started := make(chan struct{})
		b0Canceled := make(chan struct{})
		b1Started := make(chan struct{})
		b1Canceled := make(chan struct{})
		b10Done := make(chan struct{})

		backend := newSyntheticLargeFileBackend(fileSize)
		var b0Once, b0CancelOnce, b1Once, b1CancelOnce, b10Once sync.Once
		backend.onRead = func(ctx context.Context, off int64, _ int) error {
			switch off / blockSize {
			case 0:
				b0Once.Do(func() { close(b0Started) })
				<-ctx.Done()
				b0CancelOnce.Do(func() { close(b0Canceled) })
				return ctx.Err()
			case 1:
				b1Once.Do(func() { close(b1Started) })
				<-ctx.Done()
				b1CancelOnce.Do(func() { close(b1Canceled) })
				return ctx.Err()
			case 10:
				b10Once.Do(func() { close(b10Done) })
				return nil
			default:
				return nil
			}
		}

		c := NewBlockReadAheadCache(blockSize, 16*blockSize)
		defer func() { _ = c.Close() }()

		// Prefetch block 0, then adjacent block 1: block 0 MUST stay alive.
		c.PrefetchRange(context.Background(), 9101, 1, fileSize, backend, "seek.mkv", 0, blockSize)
		<-b0Started
		c.PrefetchRange(context.Background(), 9101, 1, fileSize, backend, "seek.mkv", blockSize, blockSize)
		<-b1Started
		select {
		case <-b0Canceled:
			t.Fatal("adjacent block 1 prefetch unexpectedly canceled block 0 prefetch")
		default:
		}

		// Jump far away to block 10: both superseded blocks 0 and 1 MUST cancel promptly.
		c.PrefetchRange(context.Background(), 9101, 1, fileSize, backend, "seek.mkv", 10*blockSize, blockSize)
		for name, ch := range map[string]chan struct{}{"block0": b0Canceled, "block1": b1Canceled, "block10": b10Done} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for %s after far-away prefetch jump", name)
			}
		}
	})

	t.Run("foreground_seek_cancels_stale_prefetch_and_joined_waiter_is_protected", func(t *testing.T) {
		b0Started := make(chan struct{})
		b0Canceled := make(chan struct{})
		b20Started := make(chan struct{})
		b20Canceled := make(chan struct{})

		backend := newSyntheticLargeFileBackend(fileSize)
		var b0Once, b0CancelOnce, b20Once, b20CancelOnce sync.Once
		backend.onRead = func(ctx context.Context, off int64, _ int) error {
			switch off / blockSize {
			case 0:
				b0Once.Do(func() { close(b0Started) })
				<-ctx.Done()
				b0CancelOnce.Do(func() { close(b0Canceled) })
				return ctx.Err()
			case 20:
				b20Once.Do(func() { close(b20Started) })
				<-ctx.Done()
				b20CancelOnce.Do(func() { close(b20Canceled) })
				return ctx.Err()
			default:
				return nil
			}
		}

		c := NewBlockReadAheadCache(blockSize, 16*blockSize)
		defer func() { _ = c.Close() }()

		// 1. Unjoined prefetch at block 0 is canceled immediately when foreground seeks to block 30.
		c.PrefetchRange(context.Background(), 9102, 1, fileSize, backend, "seek2.mkv", 0, blockSize)
		<-b0Started
		ra := c.WrapReaderAt(context.Background(), 9102, 1, fileSize, backend, "seek2.mkv")
		defer func() { _ = ra.Close() }()
		buf := make([]byte, 128)
		if _, err := ra.ReadAt(buf, 30*blockSize); err != nil {
			t.Fatalf("foreground seek ReadAt(block 30): %v", err)
		}
		select {
		case <-b0Canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("stale unjoined prefetch at block 0 was not canceled by foreground seek to block 30")
		}

		// 2. Prefetch at block 20 joined by a foreground waiter MUST NOT be canceled by CancelPrefetches;
		//    once that foreground waiter cancels, the flight MUST cancel immediately.
		c.PrefetchRange(context.Background(), 9102, 1, fileSize, backend, "seek2.mkv", 20*blockSize, blockSize)
		<-b20Started

		fgCtx, cancelFG := context.WithCancel(context.Background())
		fgDone := make(chan error, 1)
		go func() {
			fgRA := c.WrapReaderAt(fgCtx, 9102, 1, fileSize, backend, "seek2.mkv")
			defer func() { _ = fgRA.Close() }()
			_, err := fgRA.ReadAt(make([]byte, 64), 20*blockSize)
			fgDone <- err
		}()
		// Wait until foreground waiter has coalesced onto the block 20 prefetch flight.
		deadline := time.Now().Add(2 * time.Second)
		for c.Stats().CoalescedReads == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if c.Stats().CoalescedReads == 0 {
			cancelFG()
			t.Fatal("foreground reader did not coalesce onto block 20 prefetch")
		}

		if canceled := c.CancelPrefetches(9102, 1, "seek2.mkv"); canceled != 0 {
			cancelFG()
			t.Fatalf("CancelPrefetches canceled %d flights with active foreground waiter, want 0", canceled)
		}
		select {
		case <-b20Canceled:
			cancelFG()
			t.Fatal("block 20 prefetch canceled despite active foreground waiter")
		default:
		}

		// Now cancel the foreground waiter -> waiters drops to 0 -> upstream flight aborts immediately.
		cancelFG()
		if err := <-fgDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("joined foreground err = %v, want context.Canceled", err)
		}
		select {
		case <-b20Canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("block 20 prefetch did not cancel after sole foreground waiter canceled")
		}
	})
}
