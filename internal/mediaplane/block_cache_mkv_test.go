package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/storage"
)

type countingOpenRangeBackend struct {
	storage.Backend
	openRangeCalls atomic.Int64
	openRangeHook  func(ctx context.Context, offset, length int64) error
}

func (c *countingOpenRangeBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	c.openRangeCalls.Add(1)
	if c.openRangeHook != nil {
		if err := c.openRangeHook(ctx, offset, length); err != nil {
			return nil, err
		}
	}
	return c.Backend.OpenRange(ctx, relPath, offset, length)
}

func (c *countingOpenRangeBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	st, err := c.Backend.Stat(ctx, relPath)
	if err != nil {
		return nil, 0, err
	}
	return &countingOpenRangeRA{ctx: ctx, backend: c, relPath: relPath, size: st.Size}, st.Size, nil
}

type countingOpenRangeRA struct {
	ctx     context.Context
	backend *countingOpenRangeBackend
	relPath string
	size    int64
}

func (r *countingOpenRangeRA) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.size {
		return 0, io.EOF
	}
	want := min(int64(len(p)), r.size-off)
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

func (r *countingOpenRangeRA) Close() error { return nil }

func buildTestMultiTrackMKVFixture(t *testing.T, numClusters int) ([]byte, *stubRemuxFixture) {
	t.Helper()
	if numClusters <= 0 {
		numClusters = 1
	}
	const clusterStride = 8192
	totalSize := 4096 + numClusters*clusterStride
	hdr := append([]byte{0x1A, 0x45, 0xDF, 0xA3}, []byte("STUB-MKV-"+strconv.Itoa(numClusters)+"-A_TRUEHD-")...)
	data := makeStubMediaBytes(string(hdr), totalSize)

	segs := make([]RemuxSegmentEntry, numClusters)
	kfs := make([]RemuxKeyframe, numClusters)
	for i := 0; i < numClusters; i++ {
		startMS := int64(i) * 4000
		endMS := int64(i+1) * 4000
		off := int64(4096 + i*clusterStride)
		segs[i] = RemuxSegmentEntry{
			Index:          i,
			StartMS:        startMS,
			EndMS:          endMS,
			KeyframeTimeMS: startMS,
			ByteOffset:     off,
		}
		kfs[i] = RemuxKeyframe{SampleIndex: i, PTS: startMS, DTS: startMS, TimeMS: startMS, Offset: off}
	}

	avcc := []byte{
		0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04,
		0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x04, 0x68, 0xEE, 0x3C, 0x80,
	}
	assBody := "[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.60,0:00:02.40,Default,,0,0,0,,{\\i1}Hello{\\i0} ASS\n"
	fix := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mkv",
			DurationMS:       int64(numClusters) * 4000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack: &RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   1000,
				Width:       1920,
				Height:      1080,
				CodecConfig: avcc,
			},
			AudioTracks: []RemuxAudioTrack{
				{
					StreamIndex: 1,
					Codec:       "aac",
					CodecID:     "A_AAC",
					CMAFMuxable: true,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    2,
					SampleSize:  16,
					Language:    "eng",
					IsDefault:   true,
					CodecConfig: []byte{0x11, 0x90},
				},
				{
					StreamIndex:     2,
					Codec:           "truehd",
					CodecID:         "A_TRUEHD",
					CMAFMuxable:     false,
					RawAudioCodecID: cmaf.RawAudioCodecTrueHD,
					Timescale:       48000,
					SampleRate:      48000,
					Channels:        8,
					SampleSize:      24,
					Language:        "eng",
				},
			},
			SubtitleTracks: []RemuxSubtitleTrack{
				{StreamIndex: 3, Codec: "srt", IsText: true, Language: "eng"},
				{StreamIndex: 4, Codec: "ass", IsText: true, Language: "zho"},
				{StreamIndex: 5, Codec: "pgs", IsText: false, Language: "eng"},
			},
			Keyframes: kfs,
			Segments:  segs,
		},
		TextSubs: map[int]map[string][]byte{
			3: {"vtt": []byte("WEBVTT\n\n00:00:00.500 --> 00:00:02.500\nMKV cue line\n")},
			4: {"ass": []byte(assBody)},
		},
	}
	registerStubRemuxFixture(data, fix)
	return data, fix
}

func buildTestMultiTrackMKV(t *testing.T, numClusters int) []byte {
	data, _ := buildTestMultiTrackMKVFixture(t, numClusters)
	return data
}

func buildMultiClusterBlockTestMKV(t *testing.T) ([]byte, *stubRemuxFixture) {
	t.Helper()
	// Place cluster 0 at offset 4 KiB and cluster 1 at offset 128 KiB so 64 KiB
	// aligned blocks cleanly separate cluster 0 from cluster 1.
	const totalSize = 192 << 10
	data := makeStubMediaBytes("\x1a\x45\xdf\xa3STUB-MKV-PREFETCH-", totalSize)
	segs := []RemuxSegmentEntry{
		{Index: 0, StartMS: 0, EndMS: 4000, KeyframeTimeMS: 0, ByteOffset: 4 << 10},
		{Index: 1, StartMS: 4000, EndMS: 8000, KeyframeTimeMS: 4000, ByteOffset: 128 << 10},
	}
	fix := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mkv",
			DurationMS:       8000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack: &RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   1000,
				Width:       1920,
				Height:      1080,
				CodecConfig: []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x04, 0x68, 0xEE, 0x3C, 0x80},
			},
			AudioTracks: []RemuxAudioTrack{{
				StreamIndex: 1,
				Codec:       "aac",
				CodecID:     "A_AAC",
				CMAFMuxable: true,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				SampleSize:  16,
				Language:    "eng",
				CodecConfig: []byte{0x11, 0x90},
			}},
			Segments: segs,
		},
	}
	registerStubRemuxFixture(data, fix)
	return data, fix
}

func TestMKVClusterLRUCacheDeduplicatesVideoAudioAndSubtitleReads(t *testing.T) {
	// Single-cluster MKV with video (H.264), AAC, TrueHD, and SRT/ASS subtitles.
	mkvBytes, origFix := buildTestMultiTrackMKVFixture(t, 1)

	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/single.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()
	counting := &countingOpenRangeBackend{Backend: memStore}

	svc, err := NewService(Config{
		Signer:             newTestSigner(t),
		BlockCacheMaxBytes: 8 << 20,
		RemuxEngine:        newFixedStubRemuxEngine(origFix),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				701: {
					AssetID:       701,
					LibraryID:     1,
					RelPath:       "movies/single.mkv",
					FileSize:      int64(len(mkvBytes)),
					Container:     "mkv",
					DurationMS:    4000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true},
						{Index: 2, Codec: "truehd", Language: "eng", Channels: 8},
					},
					Subtitles: []SubtitleMeta{
						{Index: 3, Codec: "srt", Language: "eng"},
						{Index: 4, Codec: "ass", Language: "zho"},
					},
				},
			},
			backend: counting,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// 1. Tier 1 Remux master playlist exposes ONLY CMAF-muxable AAC (audio-1), NOT TrueHD (audio-2).
	rec := httptest.NewRecorder()
	if err := svc.ServeRemuxMaster(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, ""); err != nil {
		t.Fatalf("ServeRemuxMaster: %v", err)
	}
	masterBody := rec.Body.String()
	if !strings.Contains(masterBody, "audio-1/main.m3u8") || strings.Contains(masterBody, "audio-2/main.m3u8") {
		t.Fatalf("Tier 1 Remux master must expose only CMAF-muxable tracks, got:\n%s", masterBody)
	}

	// 2. Serve Tier 1 video seg 0 -> reads aligned block via loopback Range proxy + BlockReadAheadCache ONCE.
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, "video", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 0): %v", err)
	}
	if calls := counting.openRangeCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 OpenRange call after video seg 0, got %d", calls)
	}

	// 3. Serve Tier 1 audio seg 0 from the SAME cached block -> 0 additional OpenRange calls!
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, "audio-1", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(audio-1, 0): %v", err)
	}
	if calls := counting.openRangeCalls.Load(); calls != 1 {
		t.Fatalf("expected OpenRange call count to remain 1 after audio seg 0 (BlockReadAheadCache hit), got %d", calls)
	}

	// 4. On-the-fly MKV text subtitle extraction from the SAME cached block -> still 1 total OpenRange call!
	rec = httptest.NewRecorder()
	if err := svc.ServeEmbeddedSubtitle(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, 3, "vtt"); err != nil {
		t.Fatalf("ServeEmbeddedSubtitle(vtt): %v", err)
	}
	if !strings.Contains(rec.Body.String(), "WEBVTT") || !strings.Contains(rec.Body.String(), "MKV cue line") {
		t.Fatalf("unexpected WebVTT subtitle body:\n%s", rec.Body.String())
	}
	if calls := counting.openRangeCalls.Load(); calls != 1 {
		t.Fatalf("expected OpenRange call count to remain 1 after subtitle extraction, got %d", calls)
	}

	// 5. ASS subtitle extraction preserves [Script Info] and Dialogue line.
	rec = httptest.NewRecorder()
	if err := svc.ServeEmbeddedSubtitle(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, 4, "ass"); err != nil {
		t.Fatalf("ServeEmbeddedSubtitle(ass): %v", err)
	}
	if !strings.Contains(rec.Body.String(), "[Script Info]") || !strings.Contains(rec.Body.String(), `Dialogue: 0,0:00:00.60,0:00:02.40,Default,,0,0,0,,{\i1}Hello{\i0} ASS`) {
		t.Fatalf("unexpected ASS subtitle body:\n%s", rec.Body.String())
	}

	// 6. Serve raw GBRA TrueHD segment (track 2) from the SAME cached MKV block -> still 1 total OpenRange call!
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxRawAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 701, "raw-audio-2", 0); err != nil {
		t.Fatalf("ServeRemuxRawAudioSegment(raw-audio-2, 0): %v", err)
	}
	if rec.Header().Get("Content-Type") != "application/vnd.goby.raw-audio" {
		t.Fatalf("unexpected raw audio Content-Type: %q", rec.Header().Get("Content-Type"))
	}
	parsedRaw, err := cmaf.UnmarshalRawAudioSegment(rec.Body.Bytes())
	if err != nil {
		t.Fatalf("UnmarshalRawAudioSegment: %v", err)
	}
	if parsedRaw.CodecID != cmaf.RawAudioCodecTrueHD || parsedRaw.Channels != 8 || len(parsedRaw.Packets) == 0 {
		t.Fatalf("unexpected TrueHD GBRA payload: %+v", parsedRaw)
	}
	if calls := counting.openRangeCalls.Load(); calls != 1 {
		t.Fatalf("expected OpenRange call count to remain 1 after raw TrueHD segment (unified BlockReadAheadCache hit), got %d", calls)
	}
}

func TestUnifiedBlockCacheDefaultBudgetAndSingleflightSurvivesCancel(t *testing.T) {
	if DefaultBlockCacheMaxBytes != 128<<20 {
		t.Fatalf("DefaultBlockCacheMaxBytes = %d, want 128 MiB", DefaultBlockCacheMaxBytes)
	}

	payload := bytes.Repeat([]byte{0x5A}, 128<<10)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/sf.mkv": payload})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	started := make(chan struct{})
	release := make(chan struct{})
	var hookOnce sync.Once
	counting := &countingOpenRangeBackend{
		Backend: memStore,
		openRangeHook: func(ctx context.Context, _, _ int64) error {
			hookOnce.Do(func() { close(started) })
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}

	bc := NewBlockReadAheadCache(64<<10, 4<<20)
	defer func() { _ = bc.Close() }()

	ctxA, cancelA := context.WithCancel(context.Background())
	raA := bc.WrapReaderAt(ctxA, 1, 1, int64(len(payload)), counting, "movies/sf.mkv")
	defer func() { _ = raA.Close() }()
	raB := bc.WrapReaderAt(context.Background(), 1, 1, int64(len(payload)), counting, "movies/sf.mkv")
	defer func() { _ = raB.Close() }()

	errACh := make(chan error, 1)
	go func() {
		buf := make([]byte, 32)
		_, rerr := raA.ReadAt(buf, 0)
		errACh <- rerr
	}()

	<-started

	var (
		gotB = make([]byte, 32)
		errB error
		wg   sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errB = raB.ReadAt(gotB, 0)
	}()

	time.Sleep(15 * time.Millisecond)
	cancelA()
	if errA := <-errACh; !errors.Is(errA, context.Canceled) {
		t.Fatalf("expected caller A to observe context.Canceled, got %v", errA)
	}
	close(release)
	wg.Wait()

	if errB != nil {
		t.Fatalf("expected waiter B to succeed after caller A cancelled, got %v", errB)
	}
	if !bytes.Equal(gotB, bytes.Repeat([]byte{0x5A}, 32)) {
		t.Fatalf("waiter B read corrupted bytes: %x", gotB)
	}
	if calls := counting.openRangeCalls.Load(); calls != 1 {
		t.Fatalf("expected exactly 1 coalesced OpenRange call, got %d", calls)
	}
}

func TestUnifiedBlockCacheMKVPrefetchWarmsNextSegment(t *testing.T) {
	// Build a 3-cluster MKV where cluster 0 (4 KiB) and cluster 1 (128 KiB) live in separate 64 KiB aligned blocks.
	mkvBytes, fix := buildMultiClusterBlockTestMKV(t)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/prefetch.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()
	counting := &countingOpenRangeBackend{Backend: memStore}

	svc, err := NewService(Config{
		Signer:              newTestSigner(t),
		GridDurationMS:      4000,
		BlockCacheBlockSize: 64 << 10, // 64 KiB aligned blocks so cluster 0 & cluster 1 span distinct blocks
		BlockCacheMaxBytes:  8 << 20,
		RemuxEngine:         newFixedStubRemuxEngine(fix),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				702: {
					AssetID:       702,
					LibraryID:     1,
					RelPath:       "movies/prefetch.mkv",
					FileSize:      int64(len(mkvBytes)),
					Container:     "mkv",
					DurationMS:    12000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true},
					},
				},
			},
			backend: counting,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Serve seg 0 -> loads cluster 0's blocks and triggers async PrefetchRange for seg 1.
	rec := httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 702, "video", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 0): %v", err)
	}

	// Wait briefly for the background prefetch worker to populate cluster 1's blocks.
	deadline := time.Now().Add(2 * time.Second)
	for svc.BlockCache().Stats().Prefetches == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if svc.BlockCache().Stats().Prefetches == 0 {
		t.Fatal("expected async PrefetchRange to warm seg 1 blocks in unified BlockReadAheadCache")
	}
	time.Sleep(30 * time.Millisecond)
	beforeSeg1 := counting.openRangeCalls.Load()

	// Serving seg 1 video + audio MUST hit the prefetched unified BlockReadAheadCache with ZERO extra OpenRange calls!
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 702, "video", 1); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 1): %v", err)
	}
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), 702, "audio-1", 1); err != nil {
		t.Fatalf("ServeRemuxSegment(audio-1, 1): %v", err)
	}
	if afterSeg1 := counting.openRangeCalls.Load(); afterSeg1 != beforeSeg1 {
		t.Fatalf("expected 0 foreground OpenRange calls for prefetched MKV seg 1, got %d extra (%d -> %d)",
			afterSeg1-beforeSeg1, beforeSeg1, afterSeg1)
	}
}

func TestMediaIndexCacheSingleflightSurvivesFirstCallerCancel(t *testing.T) {
	ic := newMediaIndexCache(16, 1<<20)
	key := indexCacheKey{assetID: 42, mediaRev: 1}
	started := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int64
	want := &cachedMediaIndex{sizeBytes: 2048, videoCodec: "avc1.640028"}

	ctxA, cancelA := context.WithCancel(context.Background())
	errACh := make(chan error, 1)
	go func() {
		_, err := ic.getOrLoad(ctxA, key, func(loadCtx context.Context) (*cachedMediaIndex, error) {
			loads.Add(1)
			close(started)
			<-release
			if loadCtx.Err() != nil {
				return nil, loadCtx.Err()
			}
			return want, nil
		})
		errACh <- err
	}()

	<-started
	var (
		gotB *cachedMediaIndex
		errB error
		wg   sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		gotB, errB = ic.getOrLoad(context.Background(), key, func(context.Context) (*cachedMediaIndex, error) {
			t.Error("waiter B should coalesce on existing flight")
			return nil, errors.New("duplicate load")
		})
	}()

	time.Sleep(15 * time.Millisecond)
	cancelA()
	if errA := <-errACh; !errors.Is(errA, context.Canceled) {
		t.Fatalf("expected caller A to observe context.Canceled, got %v", errA)
	}
	close(release)
	wg.Wait()

	if errB != nil || gotB != want {
		t.Fatalf("expected waiter B to receive cached index after caller A cancel, got (%v, %v)", gotB, errB)
	}
	if loads.Load() != 1 {
		t.Fatalf("expected 1 singleflight load, got %d", loads.Load())
	}
}

func TestRawMKVDemuxAtEdgeSupportsTrueHDAndSubtitlesInTier2AndTier3(t *testing.T) {
	mkvBytes := buildTestMultiTrackMKV(t, 3)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/remux.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	mockTC := &mockTranscodeProvider{nodeTag: "mkv-demux"}
	svc, err := NewService(Config{
		Signer:      newTestSigner(t),
		Transcoder:  mockTC,
		RemuxEngine: newTestRemuxEngine(),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				702: {
					AssetID:       702,
					LibraryID:     1,
					RelPath:       "movies/remux.mkv",
					FileSize:      int64(len(mkvBytes)),
					Container:     "mkv",
					DurationMS:    12_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Channels: 2},
						{Index: 2, Codec: "truehd", Language: "eng", Channels: 8, IsDefault: true},
					},
					Subtitles: []SubtitleMeta{
						{Index: 5, Codec: "pgs", Language: "eng", IsExternal: false},
					},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	claims := ticket.Claims{UserID: 1, SessionID: 1, AssetID: 702, MediaRevision: 1, AllowTranscode: true}
	defer func() { _ = svc.Close() }()

	// 1. Tier 2 Audio-Only Hybrid on remote MKV TrueHD track (audio-2) attaches OpenRemoteRangeURL.
	rec := httptest.NewRecorder()
	if err := svc.ServeHybridAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 702, "hybrid-h264-aac-111111", "audio-2", 1); err != nil {
		t.Fatalf("ServeHybridAudioSegment(truehd): %v", err)
	}
	calls := mockTC.snapshotCalls()
	tier2Req := calls[len(calls)-1]
	if tier2Req.OpenRemoteRangeURL == nil || tier2Req.DemuxWindowReader != nil {
		t.Fatalf("Tier 2 remote MKV TrueHD expected OpenRemoteRangeURL without DemuxWindowReader, got rangeURL=%v demux=%v",
			tier2Req.OpenRemoteRangeURL != nil, tier2Req.DemuxWindowReader != nil)
	}
	rawURL, cleanup, err := tier2Req.OpenRemoteRangeURL(context.Background())
	if err != nil {
		t.Fatalf("OpenRemoteRangeURL(mkv): %v", err)
	}
	resp, err := http.Get(rawURL)
	if err != nil {
		cleanup()
		t.Fatalf("GET range proxy mkv: %v", err)
	}
	rawWin, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	cleanup()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ReadAll MKV via range proxy: status=%d err=%v", resp.StatusCode, err)
	}
	if !bytes.HasPrefix(rawWin, []byte{0x1A, 0x45, 0xDF, 0xA3}) || !bytes.Contains(rawWin, []byte("A_TRUEHD")) {
		t.Fatalf("expected valid Matroska stream containing A_TRUEHD, got %d bytes", len(rawWin))
	}

	// 2. Tier 3 Window Transcode with TrueHD + embedded PGS burn-in attaches OpenRemoteRangeURL.
	burnProfile := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "1080p-8m",
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		TargetWidth:      1920,
		TargetHeight:     1080,
		VideoBitrateBPS:  8_000_000,
		AudioChannels:    6,
		TargetBitDepth:   8,
		SelectedAudioIdx: 2,
		BurnSubtitleIdx:  5,
	})
	rec = httptest.NewRecorder()
	if err := svc.ServeTranscodeSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 702, burnProfile, 1); err != nil {
		t.Fatalf("ServeTranscodeSegment(mkv truehd+pgs): %v", err)
	}
	calls = mockTC.snapshotCalls()
	tier3Req := calls[len(calls)-1]
	if tier3Req.OpenRemoteRangeURL == nil || tier3Req.DemuxWindowReader != nil {
		t.Fatalf("Tier 3 remote MKV TrueHD+PGS expected OpenRemoteRangeURL without DemuxWindowReader, got rangeURL=%v demux=%v",
			tier3Req.OpenRemoteRangeURL != nil, tier3Req.DemuxWindowReader != nil)
	}
}
