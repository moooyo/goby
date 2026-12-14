package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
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
	go func() { _, err := r.ensureLazyReaderAt(ctx); done <- err }()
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

	// 2. Load block 1 and block 2 -> block 0 must be evicted (LRU budget = 2 blocks).
	cb.gate = nil
	buf := make([]byte, 512)
	if _, err := ra.ReadAt(buf, blockSize+100); err != nil {
		t.Fatalf("ReadAt block 1: %v", err)
	}
	if _, err := ra.ReadAt(buf, 2*blockSize+200); err != nil {
		t.Fatalf("ReadAt block 2: %v", err)
	}
	st := cache.Stats()
	if st.UsedBytes > 2*blockSize {
		t.Fatalf("LRU UsedBytes = %d exceeds budget %d", st.UsedBytes, 2*blockSize)
	}
	if st.Evictions < 1 {
		t.Fatalf("expected >= 1 LRU eviction, got %+v", st)
	}

	// Re-reading evicted block 0 must trigger a fresh OpenRange call.
	before := cb.rangeCalls.Load()
	if _, err := ra.ReadAt(buf, 0); err != nil {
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
		IndexBuilder:        testGoMediaIndexBuilder{},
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

	callsBeforeRemux := cb.rangeCalls.Load()

	// 1. Serve video seg 0 -> loads aligned block 0 once.
	recV := httptest.NewRecorder()
	reqV := httptest.NewRequest(http.MethodGet, "/media/v1/assets/7001/cmaf/remux/video/0.m4s", nil)
	if err := svc.ServeRemuxSegment(ctx, recV, reqV, 7001, "video", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 0): %v", err)
	}
	if recV.Code != http.StatusOK || recV.Body.Len() == 0 {
		t.Fatalf("video seg 0 status=%d len=%d", recV.Code, recV.Body.Len())
	}
	callsAfterVideo := cb.rangeCalls.Load() - callsBeforeRemux
	if callsAfterVideo != 1 {
		t.Fatalf("video seg 0 OpenRange calls = %d, want 1", callsAfterVideo)
	}

	// 2. Serve audio seg 0 -> MUST share the exact same cached mdat block (0 extra OpenRange calls!).
	recA := httptest.NewRecorder()
	reqA := httptest.NewRequest(http.MethodGet, "/media/v1/assets/7001/cmaf/remux/audio-1/0.m4s", nil)
	if err := svc.ServeRemuxSegment(ctx, recA, reqA, 7001, "audio-1", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(audio-1, 0): %v", err)
	}
	if recA.Code != http.StatusOK || recA.Body.Len() == 0 {
		t.Fatalf("audio seg 0 status=%d len=%d", recA.Code, recA.Body.Len())
	}
	callsAfterAudio := cb.rangeCalls.Load() - callsBeforeRemux
	if callsAfterAudio != 1 {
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

func TestCoalescePolicy_RemoteVsDefault(t *testing.T) {
	t.Parallel()

	mp4Bytes := buildMultiGOPSyntheticAVMP4(2, 4, 2048, 512)
	idx, _, err := cmaf.UnmarshalMultiAudioIndex(mustBuildTestMP4Index(t, mp4Bytes), int64(len(mp4Bytes)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex: %v", err)
	}
	segs := idx.Segments(4000)
	if len(segs) == 0 {
		t.Fatal("expected >= 1 segment")
	}

	// Verify BuildVideoMediaSegmentWithPolicy produces byte-identical fMP4 to BuildVideoMediaSegment.
	r := bytes.NewReader(mp4Bytes)
	defBytes, err := idx.BuildVideoMediaSegment(r, 1, segs[0])
	if err != nil {
		t.Fatalf("BuildVideoMediaSegment: %v", err)
	}
	remBytes, err := idx.BuildVideoMediaSegmentWithPolicy(r, 1, segs[0], cmaf.RemoteCoalescePolicy())
	if err != nil {
		t.Fatalf("BuildVideoMediaSegmentWithPolicy: %v", err)
	}
	if !bytes.Equal(defBytes, remBytes) {
		t.Fatalf("RemoteCoalescePolicy segment bytes differ from default")
	}

	off, length, ok := idx.SegmentByteRange(segs[0])
	if !ok || off < 0 || length <= 0 || off+length > int64(len(mp4Bytes)) {
		t.Fatalf("SegmentByteRange = (%d, %d, %v) invalid for len=%d", off, length, ok, len(mp4Bytes))
	}
}

func mustBuildTestMP4Index(t *testing.T, mp4Bytes []byte) []byte {
	t.Helper()
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"t.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()
	blob, err := (testGoMediaIndexBuilder{}).BuildMediaIndex(context.Background(), mem, "t.mp4", 0, 0, []int{1})
	if err != nil {
		t.Fatalf("BuildMediaIndex: %v", err)
	}
	return blob
}
