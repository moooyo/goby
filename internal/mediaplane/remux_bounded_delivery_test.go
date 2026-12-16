package mediaplane

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// virtualReaderAtCloser adapts any io.ReaderAt into storage.ReaderAtCloser.
type virtualReaderAtCloser struct {
	io.ReaderAt
}

func (virtualReaderAtCloser) Close() error { return nil }

// virtualFileBackend implements storage.Backend over procedural io.ReaderAt
// fixtures so multi-GiB tests run with tiny fixture memory.
type virtualFileBackend struct {
	files     map[string]virtualFileEntry
	openCalls atomic.Int64
	readCalls atomic.Int64
	readBytes atomic.Int64
}

type virtualFileEntry struct {
	ra   io.ReaderAt
	size int64
}

func (b *virtualFileBackend) Walk(context.Context, string, string, int) (storage.WalkPage, error) {
	return storage.WalkPage{}, nil
}

func (b *virtualFileBackend) Stat(_ context.Context, relPath string) (storage.FileEntry, error) {
	ent, ok := b.files[relPath]
	if !ok {
		return storage.FileEntry{}, storage.ErrNotFound
	}
	return storage.FileEntry{RelPath: relPath, Size: ent.size, MtimeNS: 1}, nil
}

func (b *virtualFileBackend) OpenRange(_ context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	ent, ok := b.files[relPath]
	if !ok {
		return nil, storage.ErrNotFound
	}
	b.openCalls.Add(1)
	if offset >= ent.size {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	rem := ent.size - offset
	if length > 0 && length < rem {
		rem = length
	}
	return io.NopCloser(io.NewSectionReader(&countingVirtualRA{b: b, ra: ent.ra}, offset, rem)), nil
}

func (b *virtualFileBackend) OpenReaderAt(_ context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	ent, ok := b.files[relPath]
	if !ok {
		return nil, 0, storage.ErrNotFound
	}
	b.openCalls.Add(1)
	return virtualReaderAtCloser{&countingVirtualRA{b: b, ra: ent.ra}}, ent.size, nil
}

func (b *virtualFileBackend) Close() error { return nil }

type countingVirtualRA struct {
	b  *virtualFileBackend
	ra io.ReaderAt
}

func (c *countingVirtualRA) ReadAt(p []byte, off int64) (int, error) {
	c.b.readCalls.Add(1)
	n, err := c.ra.ReadAt(p, off)
	c.b.readBytes.Add(int64(n))
	return n, err
}

func mintRemuxTestTicket(t *testing.T, signer *ticket.Signer, assetID int64, winStartMS, winEndMS int64) string {
	t.Helper()
	tok, _, err := signer.Sign(ticket.Claims{
		UserID:         1,
		SessionID:      10,
		AssetID:        assetID,
		MediaRevision:  1,
		AllowDirect:    true,
		AllowedPrefix:  "/media/v1/assets/" + strconv.FormatInt(assetID, 10) + "/",
		SegmentStartMS: winStartMS,
		SegmentEndMS:   winEndMS,
		AuthGen:        1,
		PolicyVersion:  1,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return tok
}

func TestRemuxBoundedDelivery_CacheAdmissionLimitAndArenaZeroCopy(t *testing.T) {
	t.Parallel()

	// Configure a 4 MiB segcache while serving a 12 MiB segment (exceeds 4 MiB cache
	// admission limit) alongside a 128 KiB cacheable segment.
	mp4Bytes := makeStubMediaBytes("STUB-TIGHT-CACHE-", 64<<10)
	fix := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mp4",
			DurationMS:       8_000,
			GridMS:           4_000,
			VideoStreamIndex: 0,
			VideoTrack: &RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   90_000,
				Width:       1920,
				Height:      1080,
				CodecConfig: []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
			},
			Segments: []RemuxSegmentEntry{
				{Index: 0, StartMS: 0, EndMS: 4_000, ByteOffset: 4096},
				{Index: 1, StartMS: 4_000, EndMS: 8_000, ByteOffset: 32768},
			},
		},
		VideoPayloadSize: map[int64]int{
			0:     12 << 20,  // oversized (> 4 MiB cache)
			4_000: 128 << 10, // normal cacheable
		},
	}
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/tightcache.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = backend.Close() }()
	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:      signer,
		Segments:    ring,
		RemuxEngine: newFixedStubRemuxEngine(fix),
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				503: {
					AssetID:       503,
					RelPath:       "movies/tightcache.mp4",
					Container:     "mp4",
					FileSize:      int64(len(mp4Bytes)),
					DurationMS:    8_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()
	tok := mintRemuxTestTicket(t, signer, 503, 0, 0)

	// 1. Warm seg 1 (128 KiB) -> stored directly in segcache via zero-copy ArenaFile!
	recWarm := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recWarm, httptest.NewRequest(http.MethodGet, "/media/v1/assets/503/remux/video/seg/1.m4s?ticket="+tok, nil))
	if recWarm.Code != http.StatusOK || recWarm.Header().Get(headerGobyCache) != "MISS" {
		t.Fatalf("warm seg 1 status=%d cache=%q", recWarm.Code, recWarm.Header().Get(headerGobyCache))
	}
	seg1Key := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: svc.gridMS, Natural: true},
		AssetID:       503,
		MediaRevision: 1,
		ProfileHash:   "cmaf-remux",
		Track:         "video",
		Index:         1,
	}
	h, err := segcache.OpenSegment(context.Background(), ring, seg1Key)
	if err != nil {
		t.Fatalf("OpenSegment(seg1): %v", err)
	}
	if !h.IsArenaBacked() {
		_ = h.Close()
		t.Fatal("expected Tier-1 remux segment in RingStore to be backed by zero-copy ArenaFile")
	}
	_ = h.Close()

	before := ring.Stats()

	// 2. Serve 12 MiB seg 0 -> must serve 200 MISS without evicting seg 1.
	recBig := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recBig, httptest.NewRequest(http.MethodGet, "/media/v1/assets/503/remux/video/seg/0.m4s?ticket="+tok, nil))
	if recBig.Code != http.StatusOK || recBig.Header().Get(headerGobyCache) != "MISS" {
		t.Fatalf("12 MiB seg 0 status=%d cache=%q", recBig.Code, recBig.Header().Get(headerGobyCache))
	}
	if recBig.Body.Len() < 12<<20 {
		t.Fatalf("12 MiB seg 0 truncated: len=%d", recBig.Body.Len())
	}
	after := ring.Stats()
	if after.Entries != before.Entries || after.UsedBytes != before.UsedBytes {
		t.Fatalf("12 MiB seg 0 evicted/mutated 4 MiB cache: before=%+v after=%+v", before, after)
	}

	// 3. Verify seg 1 is still a warm HIT with exact Content-Length.
	recHit := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recHit, httptest.NewRequest(http.MethodGet, "/media/v1/assets/503/remux/video/seg/1.m4s?ticket="+tok, nil))
	if recHit.Code != http.StatusOK || recHit.Header().Get(headerGobyCache) != "HIT" {
		t.Fatalf("seg 1 expected HIT after 12 MiB seg 0, got status=%d cache=%q", recHit.Code, recHit.Header().Get(headerGobyCache))
	}
	if !bytes.Equal(recWarm.Body.Bytes(), recHit.Body.Bytes()) {
		t.Fatal("warm HIT bytes differ from cold MISS bytes")
	}
}

func TestRemuxBoundedDelivery_OversizedSingleSampleReturns422ZeroPartialBytes(t *testing.T) {
	t.Parallel()

	mp4Bytes := makeStubMediaBytes("STUB-OVERSIZE-", 16<<10)
	fix := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mp4",
			DurationMS:       4_000,
			GridMS:           4_000,
			VideoStreamIndex: 0,
			VideoTrack: &RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   90_000,
				Width:       1920,
				Height:      1080,
				CodecConfig: []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
			},
			Segments: []RemuxSegmentEntry{{Index: 0, StartMS: 0, EndMS: 4_000}},
		},
		RemuxErr: cmaf.ErrOversizedSample{TrackID: 1, BoxType: "mdat", MaxBoxBytes: cmaf.MaxBrowserBoxBytes},
	}
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"oversize.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = backend.Close() }()
	ring, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:      signer,
		Segments:    ring,
		RemuxEngine: newFixedStubRemuxEngine(fix),
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				504: {
					AssetID: 504, RelPath: "oversize.mp4", Container: "mp4",
					FileSize: int64(len(mp4Bytes)), DurationMS: 4_000, MediaRevision: 1,
					Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()
	tok := mintRemuxTestTicket(t, signer, 504, 0, 0)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, httptest.NewRequest(method, "/media/v1/assets/504/remux/video/seg/0.m4s?ticket="+tok, nil))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s oversized MP4 status = %d, want 422 (body=%q)", method, rec.Code, rec.Body.String())
		}
	}
	if ring.Stats().Entries != 0 {
		t.Fatalf("oversized MP4 must not cache anything, entries=%d", ring.Stats().Entries)
	}
}

func TestRemuxBoundedDelivery_WindowedTimelineAndSeekByTimeHeaders(t *testing.T) {
	t.Parallel()

	mp4Bytes := makeStubMediaBytes("STUB-WIN-", 64<<10)
	fix := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mp4",
			DurationMS:       16_000,
			GridMS:           4_000,
			VideoStreamIndex: 0,
			VideoTrack: &RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   90_000,
				Width:       1920,
				Height:      1080,
				CodecConfig: []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
			},
			Segments: []RemuxSegmentEntry{
				{Index: 0, StartMS: 0, EndMS: 4_000, ByteOffset: 4096},
				{Index: 1, StartMS: 4_000, EndMS: 12_000, ByteOffset: 16384},
				{Index: 2, StartMS: 12_000, EndMS: 16_000, ByteOffset: 32768},
			},
		},
		VideoPayloadSize: map[int64]int{
			4_000: 128 << 10,
		},
	}
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"win.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = backend.Close() }()
	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:      signer,
		Segments:    ring,
		RemuxEngine: newFixedStubRemuxEngine(fix),
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				509: {
					AssetID: 509, RelPath: "win.mp4", Container: "mp4",
					FileSize: int64(len(mp4Bytes)), DurationMS: 16_000, MediaRevision: 1,
					Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Logical window [4000, 16000) ms -> seg 0 is physical seg 1 ([4000, 12000)), segCount = 2, relEndMS = 8000.
	tokWin := mintRemuxTestTicket(t, signer, 509, 4_000, 16_000)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/509/remux/video/seg/at.m4s?from_ms=1500&ticket="+tokWin, nil)
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("windowed seek status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get(headerGobyCache); got != "MISS" {
		t.Fatalf("X-Goby-Cache = %q, want MISS", got)
	}
	if got := rec.Header().Get(headerGobySegIndex); got != "0" {
		t.Fatalf("X-Goby-Seg-Index = %q, want 0", got)
	}
	if got := rec.Header().Get(headerGobySegCount); got != "2" {
		t.Fatalf("X-Goby-Seg-Count = %q, want 2", got)
	}
	if got := rec.Header().Get(headerGobySegEndMS); got != "8000" {
		t.Fatalf("X-Goby-Seg-End-MS = %q, want 8000", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != cacheControlNoStore {
		t.Fatalf("Cache-Control = %q, want %q", got, cacheControlNoStore)
	}
	if rec.Body.Len() < 128<<10 {
		t.Fatalf("windowed seg body len = %d, want >= 128 KiB", rec.Body.Len())
	}
}

// statsCountingStore wraps a RingStore to verify zero Stats() calls on warm
// hits and zero origin reads on cached Tier-1 remux segments.
type statsCountingStore struct {
	*segcache.RingStore
	statsCalls atomic.Int64
	getCalls   atomic.Int64
}

func (s *statsCountingStore) Stats() segcache.Stats {
	s.statsCalls.Add(1)
	return s.RingStore.Stats()
}

func (s *statsCountingStore) Get(ctx context.Context, key segcache.SegmentKey) ([]byte, error) {
	s.getCalls.Add(1)
	return s.RingStore.Get(ctx, key)
}

func TestRemuxBoundedDelivery_WarmHitHotPathNoStatsOrOriginRead(t *testing.T) {
	t.Parallel()

	mp4Bytes, fix := buildStandardMP4StubFixture("hot-hit", 2, 64<<10, 8<<10)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"hot.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()
	counting := &countingOpenRangeBackend{Backend: mem}

	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()
	store := &statsCountingStore{RingStore: ring}

	remuxEng := newFixedStubRemuxEngine(fix)
	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:      signer,
		Segments:    store,
		RemuxEngine: remuxEng,
		Assets: &mapAssetResolver{
			backend: counting,
			assets: map[int64]AssetMeta{
				510: {
					AssetID: 510, RelPath: "hot.mp4", Container: "mp4",
					FileSize: int64(len(mp4Bytes)), DurationMS: 8_000, MediaRevision: 1,
					Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()
	tok := mintRemuxTestTicket(t, signer, 510, 0, 0)

	// 1. Cold miss on cacheable seg 1: 1 remux call, 0 outer Get calls (uses OpenSegment + PutArenaSegment).
	recCold := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recCold, httptest.NewRequest(http.MethodGet, "/media/v1/assets/510/remux/video/seg/1.m4s?ticket="+tok, nil))
	if recCold.Code != http.StatusOK || recCold.Header().Get(headerGobyCache) != "MISS" {
		t.Fatalf("cold seg 1 status=%d cache=%q", recCold.Code, recCold.Header().Get(headerGobyCache))
	}
	if store.getCalls.Load() != 0 || remuxEng.remuxCalls.Load() != 1 {
		t.Fatalf("cold miss issued get=%d remux=%d, want 0 and 1", store.getCalls.Load(), remuxEng.remuxCalls.Load())
	}

	// 2. 50 warm hits on seg 1: ZERO Stats() calls, ZERO origin reads, ZERO remux calls!
	statsBefore := store.statsCalls.Load()
	readsBefore := counting.openRangeCalls.Load()
	remuxBefore := remuxEng.remuxCalls.Load()
	for i := range 50 {
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/510/remux/video/seg/1.m4s?ticket="+tok, nil))
		if rec.Code != http.StatusOK || rec.Header().Get(headerGobyCache) != "HIT" {
			t.Fatalf("warm hit %d status=%d cache=%q", i, rec.Code, rec.Header().Get(headerGobyCache))
		}
	}
	if store.statsCalls.Load() != statsBefore {
		t.Fatalf("warm hits called Stats() %d times, want 0", store.statsCalls.Load()-statsBefore)
	}
	if counting.openRangeCalls.Load() != readsBefore {
		t.Fatalf("warm hits read origin %d times, want 0", counting.openRangeCalls.Load()-readsBefore)
	}
	if remuxEng.remuxCalls.Load() != remuxBefore {
		t.Fatalf("warm hits invoked remux %d times, want 0", remuxEng.remuxCalls.Load()-remuxBefore)
	}
}
