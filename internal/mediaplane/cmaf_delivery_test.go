package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

type progressiveChunkFlushingTranscoder struct {
	initBytes []byte
	parts     [][]byte
	calls     int
	lastReq   TranscodeRequest
	reqs      []TranscodeRequest
}

func (t *progressiveChunkFlushingTranscoder) EnsureSegment(_ context.Context, req TranscodeRequest) ([]byte, error) {
	t.calls++
	t.lastReq = req
	t.reqs = append(t.reqs, req)
	if req.SegmentIndex == -1 {
		return append([]byte(nil), t.initBytes...), nil
	}
	var out []byte
	for _, p := range t.parts {
		out = append(out, p...)
	}
	return out, nil
}

func TestUnifiedChunkedCMAFDeliveryHeadersProgressiveAndSeekByTime(t *testing.T) {
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	tc := &progressiveChunkFlushingTranscoder{
		initBytes: []byte{0, 0, 0, 12, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'},
		parts: [][]byte{
			{0, 0, 0, 8, 'm', 'o', 'o', 'f', 0, 0, 0, 10, 'm', 'd', 'a', 't', 1, 2},
			{0, 0, 0, 8, 'm', 'o', 'o', 'f', 0, 0, 0, 10, 'm', 'd', 'a', 't', 3, 4},
		},
	}
	mem := storage.NewMemoryBackend()
	defer func() { _ = mem.Close() }()
	resolver := &mapAssetResolver{
		backend: mem,
		assets: map[int64]AssetMeta{
			901: {
				AssetID:       901,
				ItemID:        91,
				LibraryID:     1,
				RelPath:       "movie.mkv",
				Container:     "mkv",
				DurationMS:    12_000,
				MediaRevision: 1,
				AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
			},
		},
	}
	svc, err := NewService(Config{
		Signer:         signer,
		Assets:         resolver,
		Segments:       ring,
		Transcoder:     tc,
		GridDurationMS: 4000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:         7,
		SessionID:      77,
		AssetID:        901,
		MediaRevision:  1,
		AllowDirect:    true,
		AllowTranscode: true,
		AllowedPrefix:  "/media/v1/assets/901/",
		AuthGen:        1,
		PolicyVersion:  1,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	wantBody := bytes.Join(tc.parts, nil)

	// 1. Tier 3 Transcode cold miss -> progressive chunked CMAF with X-Goby-Cache: MISS and exact seg headers.
	rec1 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/media/v1/assets/901/transcode/720p-h264/seg/1.m4s?ticket="+tok, nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("cold transcode status=%d body=%q", rec1.Code, rec1.Body.String())
	}
	if !bytes.Equal(rec1.Body.Bytes(), wantBody) {
		t.Fatalf("cold transcode body mismatch")
	}
	if got := rec1.Header().Get(headerGobyCache); got != "MISS" {
		t.Fatalf("cold transcode X-Goby-Cache = %q, want MISS", got)
	}
	if got := rec1.Header().Get(headerGobySegIndex); got != "1" {
		t.Fatalf("cold transcode X-Goby-Seg-Index = %q, want 1", got)
	}
	if got := rec1.Header().Get(headerGobySegCount); got != "3" {
		t.Fatalf("cold transcode X-Goby-Seg-Count = %q, want 3", got)
	}
	if got := rec1.Header().Get(headerGobySegEndMS); got != "8000" {
		t.Fatalf("cold transcode X-Goby-Seg-End-MS = %q, want 8000", got)
	}

	// 2. Warm Tier 3 hit -> X-Goby-Cache: HIT, immutable Cache-Control, zero transcoder invocation.
	callsBefore := tc.calls
	rec2 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/media/v1/assets/901/transcode/720p-h264/seg/1.m4s?ticket="+tok, nil))
	if rec2.Code != http.StatusOK || tc.calls != callsBefore {
		t.Fatalf("warm transcode status=%d calls=%d (before=%d)", rec2.Code, tc.calls, callsBefore)
	}
	if got := rec2.Header().Get(headerGobyCache); got != "HIT" {
		t.Fatalf("warm transcode X-Goby-Cache = %q, want HIT", got)
	}
	if got := rec2.Header().Get("Cache-Control"); got != cacheControlImmutable {
		t.Fatalf("warm transcode Cache-Control = %q, want %q", got, cacheControlImmutable)
	}

	// 3. Seek-by-time alias at.m4s?from_ms=5200 resolves to seg 1 with Cache-Control: no-store.
	recSeek := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recSeek, httptest.NewRequest(http.MethodGet, "/media/v1/assets/901/transcode/720p-h264/seg/at.m4s?from_ms=5200&ticket="+tok, nil))
	if recSeek.Code != http.StatusOK {
		t.Fatalf("seek transcode status=%d body=%q", recSeek.Code, recSeek.Body.String())
	}
	if got := recSeek.Header().Get(headerGobySegIndex); got != "1" {
		t.Fatalf("seek X-Goby-Seg-Index = %q, want 1", got)
	}
	if got := recSeek.Header().Get("Cache-Control"); got != cacheControlNoStore {
		t.Fatalf("seek Cache-Control = %q, want %q", got, cacheControlNoStore)
	}

	// 4. Tier 2 / Tier 3 Hybrid Audio cold miss -> progressive chunked CMAF + default "audio" track resolution!
	recAudio := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recAudio, httptest.NewRequest(http.MethodGet, "/media/v1/assets/901/hybrid/audio-aac-2ch/audio/audio/seg/0.m4s?ticket="+tok, nil))
	if recAudio.Code != http.StatusOK {
		t.Fatalf("cold hybrid audio status=%d body=%q", recAudio.Code, recAudio.Body.String())
	}
	if !bytes.Equal(recAudio.Body.Bytes(), wantBody) {
		t.Fatalf("cold hybrid audio body mismatch")
	}
	if got := recAudio.Header().Get(headerGobyCache); got != "MISS" {
		t.Fatalf("cold hybrid audio X-Goby-Cache = %q, want MISS", got)
	}
	if got := recAudio.Header().Get(headerGobySegCount); got != "3" {
		t.Fatalf("cold hybrid audio X-Goby-Seg-Count = %q, want 3", got)
	}

	// 5. Legacy /stream route is gone (404).
	recOld := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recOld, httptest.NewRequest(http.MethodGet, "/media/v1/assets/901/stream?ticket="+tok, nil))
	if recOld.Code != http.StatusNotFound {
		t.Fatalf("legacy /stream status = %d, want 404", recOld.Code)
	}
}

func TestSeekByTimeAliasColdPathMarksSeekByTimeAndSharesCacheKey(t *testing.T) {
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	tc := &progressiveChunkFlushingTranscoder{
		initBytes: []byte{0, 0, 0, 12, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'},
		parts: [][]byte{
			{0, 0, 0, 8, 'm', 'o', 'o', 'f', 0, 0, 0, 10, 'm', 'd', 'a', 't', 1, 2},
			{0, 0, 0, 8, 'm', 'o', 'o', 'f', 0, 0, 0, 10, 'm', 'd', 'a', 't', 3, 4},
		},
	}
	mem := storage.NewMemoryBackend()
	defer func() { _ = mem.Close() }()
	resolver := &mapAssetResolver{
		backend: mem,
		assets: map[int64]AssetMeta{
			902: {
				AssetID:       902,
				ItemID:        92,
				LibraryID:     1,
				RelPath:       "cold-seek.mkv",
				Container:     "mkv",
				DurationMS:    20_000,
				MediaRevision: 1,
				AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
			},
		},
	}
	svc, err := NewService(Config{
		Signer:         signer,
		Assets:         resolver,
		Segments:       ring,
		Transcoder:     tc,
		GridDurationMS: 4000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:         8,
		SessionID:      88,
		AssetID:        902,
		MediaRevision:  1,
		AllowDirect:    true,
		AllowTranscode: true,
		AllowedPrefix:  "/media/v1/assets/902/",
		AuthGen:        1,
		PolicyVersion:  1,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	wantBody := bytes.Join(tc.parts, nil)

	cases := []struct {
		name           string
		coldURL        string
		numberedURL    string
		wantMode       string
		wantSegIndex   int
		wantSegHeader  string
		wantSeekByTime bool
	}{
		{
			name:           "video_cold_seek_nonzero_seg",
			coldURL:        "/media/v1/assets/902/transcode/720p-h264/seg/at.m4s?from_ms=8500&ticket=" + tok,
			numberedURL:    "/media/v1/assets/902/transcode/720p-h264/seg/2.m4s?ticket=" + tok,
			wantMode:       TranscodeModeWindowCMAF,
			wantSegIndex:   2,
			wantSegHeader:  "2",
			wantSeekByTime: true,
		},
		{
			name:           "video_cold_seek_zero_seg",
			coldURL:        "/media/v1/assets/902/transcode/720p-h264/seg/at.m4s?from_ms=1500&ticket=" + tok,
			numberedURL:    "/media/v1/assets/902/transcode/720p-h264/seg/0.m4s?ticket=" + tok,
			wantMode:       TranscodeModeWindowCMAF,
			wantSegIndex:   0,
			wantSegHeader:  "0",
			wantSeekByTime: true,
		},
		{
			name:           "video_cold_numbered_seg",
			coldURL:        "/media/v1/assets/902/transcode/720p-h264/seg/1.m4s?ticket=" + tok,
			numberedURL:    "/media/v1/assets/902/transcode/720p-h264/seg/1.m4s?ticket=" + tok,
			wantMode:       TranscodeModeWindowCMAF,
			wantSegIndex:   1,
			wantSegHeader:  "1",
			wantSeekByTime: false,
		},
		{
			name:           "audio_cold_seek_nonzero_seg",
			coldURL:        "/media/v1/assets/902/hybrid/audio-aac-2ch/audio/audio/seg/at.m4s?from_ms=8500&ticket=" + tok,
			numberedURL:    "/media/v1/assets/902/hybrid/audio-aac-2ch/audio/audio/seg/2.m4s?ticket=" + tok,
			wantMode:       TranscodeModeAudioCMAF,
			wantSegIndex:   2,
			wantSegHeader:  "2",
			wantSeekByTime: true,
		},
		{
			name:           "audio_cold_seek_zero_seg",
			coldURL:        "/media/v1/assets/902/hybrid/audio-aac-2ch/audio/audio/seg/at.m4s?from_ms=0&ticket=" + tok,
			numberedURL:    "/media/v1/assets/902/hybrid/audio-aac-2ch/audio/audio/seg/0.m4s?ticket=" + tok,
			wantMode:       TranscodeModeAudioCMAF,
			wantSegIndex:   0,
			wantSegHeader:  "0",
			wantSeekByTime: true,
		},
		{
			name:           "audio_cold_numbered_seg",
			coldURL:        "/media/v1/assets/902/hybrid/audio-aac-2ch/audio/audio/seg/1.m4s?ticket=" + tok,
			numberedURL:    "/media/v1/assets/902/hybrid/audio-aac-2ch/audio/audio/seg/1.m4s?ticket=" + tok,
			wantMode:       TranscodeModeAudioCMAF,
			wantSegIndex:   1,
			wantSegHeader:  "1",
			wantSeekByTime: false,
		},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			callsBefore := tc.calls
			rec := httptest.NewRecorder()
			svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tcCase.coldURL, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("cold status=%d body=%q", rec.Code, rec.Body.String())
			}
			if !bytes.Equal(rec.Body.Bytes(), wantBody) {
				t.Fatalf("cold body mismatch")
			}
			if tc.calls != callsBefore+1 {
				t.Fatalf("transcoder calls = %d, want %d", tc.calls, callsBefore+1)
			}
			if got := rec.Header().Get(headerGobyCache); got != "MISS" {
				t.Fatalf("X-Goby-Cache = %q, want MISS", got)
			}
			if got := rec.Header().Get(headerGobySegIndex); got != tcCase.wantSegHeader {
				t.Fatalf("X-Goby-Seg-Index = %q, want %q", got, tcCase.wantSegHeader)
			}
			wantCC := cacheControlImmutable
			if tcCase.wantSeekByTime {
				wantCC = cacheControlNoStore
			}
			if got := rec.Header().Get("Cache-Control"); got != wantCC {
				t.Fatalf("Cache-Control = %q, want %q", got, wantCC)
			}
			if tc.lastReq.Mode != tcCase.wantMode || tc.lastReq.SegmentIndex != tcCase.wantSegIndex || tc.lastReq.SeekByTime != tcCase.wantSeekByTime {
				t.Fatalf("transcoder req = (mode=%q seg=%d seekByTime=%v), want (mode=%q seg=%d seekByTime=%v)",
					tc.lastReq.Mode, tc.lastReq.SegmentIndex, tc.lastReq.SeekByTime,
					tcCase.wantMode, tcCase.wantSegIndex, tcCase.wantSeekByTime)
			}

			// Canonical cache key must be shared with numbered segment requests.
			callsAfterCold := tc.calls
			recWarm := httptest.NewRecorder()
			svc.Handler().ServeHTTP(recWarm, httptest.NewRequest(http.MethodGet, tcCase.numberedURL, nil))
			if recWarm.Code != http.StatusOK {
				t.Fatalf("warm numbered status=%d body=%q", recWarm.Code, recWarm.Body.String())
			}
			if tc.calls != callsAfterCold {
				t.Fatalf("numbered follow-up invoked transcoder (%d -> %d); expected warm cache hit", callsAfterCold, tc.calls)
			}
			if got := recWarm.Header().Get(headerGobyCache); got != "HIT" {
				t.Fatalf("warm numbered X-Goby-Cache = %q, want HIT", got)
			}
			if got := recWarm.Header().Get("Cache-Control"); got != cacheControlImmutable {
				t.Fatalf("warm numbered Cache-Control = %q, want %q", got, cacheControlImmutable)
			}
		})
	}
}

func TestLocalPOSIXBackendBypassesBlockCacheOnTier1Remux(t *testing.T) {
	t.Parallel()

	mp4Bytes, _ := buildStandardMP4StubFixture("posix-mp4", 3, 2048, 256)
	mkvBytes, _ := buildTestMultiTrackMKVFixture(t, 3)

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "local.mp4"), mp4Bytes, 0o600); err != nil {
		t.Fatalf("write local.mp4: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "local.mkv"), mkvBytes, 0o600); err != nil {
		t.Fatalf("write local.mkv: %v", err)
	}
	posix, err := storage.NewPOSIXBackend(root)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posix.Close() }()

	ring, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:              signer,
		Segments:            ring,
		BlockCacheBlockSize: 256 << 10,
		BlockCacheMaxBytes:  8 << 20,
		RemuxEngine:         newTestRemuxEngine(),
		Assets: &mapAssetResolver{
			backend: posix,
			assets: map[int64]AssetMeta{
				801: {
					AssetID: 801, LibraryID: 1, RelPath: "local.mp4", Container: "mp4",
					FileSize: int64(len(mp4Bytes)), DurationMS: 12_000, MediaRevision: 1,
					Video:       &VideoTrackMeta{Index: 0, Codec: "h264", Width: 640, Height: 360},
					AudioTracks: []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, Language: "eng", IsDefault: true}},
				},
				802: {
					AssetID: 802, LibraryID: 1, RelPath: "local.mkv", Container: "mkv",
					FileSize: int64(len(mkvBytes)), DurationMS: 12_000, MediaRevision: 1,
					Video:       &VideoTrackMeta{Index: 0, Codec: "h264", Width: 640, Height: 360},
					AudioTracks: []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, Language: "eng", IsDefault: true}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	for _, tc := range []struct {
		assetID int64
		path    string
	}{
		{801, "/media/v1/assets/801/remux/video/seg/0.m4s"},
		{801, "/media/v1/assets/801/remux/audio-1/seg/0.m4s"},
		{802, "/media/v1/assets/802/remux/video/seg/0.m4s"},
		{802, "/media/v1/assets/802/remux/audio-1/seg/0.m4s"},
	} {
		tok := mintRemuxTestTicket(t, signer, tc.assetID, 0, 0)
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path+"?ticket="+tok, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s status=%d len=%d body=%q", tc.path, rec.Code, rec.Body.Len(), rec.Body.String())
		}
	}

	// Give any hypothetical background prefetch goroutine a chance to run.
	time.Sleep(20 * time.Millisecond)
	if svc.blockCachePtr.Load() != nil {
		t.Fatal("local POSIX Tier-1 remux must not lazily allocate BlockReadAheadCache")
	}
	bcStats := svc.BlockCache().Stats()
	if bcStats.Entries != 0 || bcStats.Misses != 0 || bcStats.Prefetches != 0 {
		t.Fatalf("local POSIX Tier-1 remux must bypass BlockReadAheadCache completely, got stats=%+v", bcStats)
	}

	// Verify non-POSIX (remote/synthetic) backends populate BlockReadAheadCache via loopbackRangeProxy.
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"remote.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()
	remoteSvc, err := NewService(Config{
		Signer:              signer,
		BlockCacheBlockSize: 256 << 10,
		BlockCacheMaxBytes:  8 << 20,
		RemuxEngine:         newTestRemuxEngine(),
		Assets: &mapAssetResolver{
			backend: mem,
			assets: map[int64]AssetMeta{
				803: {
					AssetID: 803, LibraryID: 1, RelPath: "remote.mkv", Container: "mkv",
					FileSize: int64(len(mkvBytes)), DurationMS: 12_000, MediaRevision: 1,
					Video:       &VideoTrackMeta{Index: 0, Codec: "h264", Width: 640, Height: 360},
					AudioTracks: []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, Language: "eng", IsDefault: true}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService(remote): %v", err)
	}
	defer func() { _ = remoteSvc.Close() }()
	tok803 := mintRemuxTestTicket(t, signer, 803, 0, 0)
	recRemote := httptest.NewRecorder()
	remoteSvc.Handler().ServeHTTP(recRemote, httptest.NewRequest(http.MethodGet, "/media/v1/assets/803/remux/video/seg/0.m4s?ticket="+tok803, nil))
	if recRemote.Code != http.StatusOK || recRemote.Body.Len() == 0 {
		t.Fatalf("remote MKV remux status=%d len=%d", recRemote.Code, recRemote.Body.Len())
	}
	if remoteSvc.BlockCache().Stats().Entries == 0 {
		t.Fatalf("expected non-POSIX backend to populate BlockReadAheadCache, got %+v", remoteSvc.BlockCache().Stats())
	}
}

type batchTestRunner struct {
	batch int
}

func (r *batchTestRunner) BatchSize() int { return r.batch }

func (r *batchTestRunner) RunStreamFrames(_ context.Context, req compute.SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
	count := r.batch
	if req.MaxBatchSegments > 0 && req.MaxBatchSegments < count {
		count = req.MaxBatchSegments
	}
	for i := range count {
		idx := req.SegmentIndex + i
		payload := []byte(fmt.Sprintf("SEG-%d", idx))
		if err := emit(idx, mediaframe.Header{
			Type:       mediaframe.TypePart,
			Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
			SegIndex:   uint32(idx),
			PayloadLen: uint32(len(payload)),
		}, payload, true); err != nil {
			return err
		}
	}
	return nil
}

func TestWarmCacheHitAtWatermarkTriggersAsyncPrefetch(t *testing.T) {
	ring, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer ring.Close()

	sched, err := compute.NewScheduler(&batchTestRunner{batch: 4}, ring, compute.SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 4,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{Scheduler: sched})
	mem := storage.NewMemoryBackend()
	defer mem.Close()

	asset := AssetMeta{
		AssetID:       911,
		MediaRevision: 1,
		RelPath:       "movie.mkv",
		Container:     "mkv",
		DurationMS:    40_000, // 10 x 4s segments
		Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
	}
	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:         signer,
		Assets:         &mapAssetResolver{backend: mem, assets: map[int64]AssetMeta{911: asset}},
		Segments:       ring,
		Transcoder:     adapter,
		GridDurationMS: 4000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	tok, _, err := signer.Sign(ticket.Claims{
		AssetID:        911,
		MediaRevision:  1,
		UserID:         1,
		SessionID:      42,
		PlaybackID:     4200,
		IntentRevision: 1,
		AllowTranscode: true,
		AllowedPrefix:  "/media/v1/assets/911/",
		AuthGen:        1,
		PolicyVersion:  1,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	h := svc.Handler()
	segURL := func(idx int) string {
		return fmt.Sprintf("/media/v1/assets/911/transcode/720p-h264/seg/%d.m4s?ticket=%s", idx, tok)
	}
	segKey := func(idx int) segcache.SegmentKey {
		return segcache.SegmentKey{
			Timeline:      segcache.Timeline{GridMS: 4000},
			AssetID:       911,
			MediaRevision: 1,
			ProfileHash:   "720p-h264",
			Track:         "video",
			Index:         idx,
		}
	}

	// 1. Cold miss on seg 0 produces batch 0..3.
	rec0 := httptest.NewRecorder()
	h.ServeHTTP(rec0, httptest.NewRequest(http.MethodGet, segURL(0), nil))
	if rec0.Code != http.StatusOK || rec0.Header().Get(headerGobyCache) != "MISS" {
		t.Fatalf("seg 0: status=%d cache=%q body=%q", rec0.Code, rec0.Header().Get(headerGobyCache), rec0.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !ring.Resident(segKey(3)) {
		time.Sleep(5 * time.Millisecond)
	}
	if !ring.Resident(segKey(3)) {
		t.Fatal("expected initial batch 0..3 in segcache")
	}

	// 2. Warm hit on seg 1 (< 50% watermark): must NOT trigger batch 4..7 yet.
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, segURL(1), nil))
	if rec1.Code != http.StatusOK || rec1.Header().Get(headerGobyCache) != "HIT" {
		t.Fatalf("seg 1: status=%d cache=%q", rec1.Code, rec1.Header().Get(headerGobyCache))
	}
	time.Sleep(30 * time.Millisecond)
	if ring.Resident(segKey(4)) {
		t.Fatal("below-watermark warm hit at seg 1 unexpectedly triggered prefetch of seg 4")
	}

	// 3. Warm hit on seg 2 (>= 50% watermark): MUST asynchronously prefetch batch 4..7!
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, segURL(2), nil))
	if rec2.Code != http.StatusOK || rec2.Header().Get(headerGobyCache) != "HIT" {
		t.Fatalf("seg 2: status=%d cache=%q", rec2.Code, rec2.Header().Get(headerGobyCache))
	}
	pfDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(pfDeadline) && !ring.Resident(segKey(4)) {
		time.Sleep(5 * time.Millisecond)
	}
	if !ring.Resident(segKey(4)) {
		t.Fatal("warm cache hit at 50% watermark (seg 2) failed to trigger async prefetch of seg 4")
	}
}

func TestResolveRemuxAndRawAudioTrackStrictContainerIndex(t *testing.T) {
	idx := &cmaf.MultiAudioIndex{
		VideoTrack:    &cmaf.TrackConfig{Codec: cmaf.CodecH264},
		VideoTrackIdx: 0,
		AudioTracks: []cmaf.MultiAudioTrack{
			{
				ContainerTrackIndex: 2,
				CMAFMuxable:         true,
				Config:              cmaf.TrackConfig{Codec: cmaf.CodecAAC},
			},
			{
				ContainerTrackIndex: 5,
				CMAFMuxable:         false,
				RawAudioCodecID:     cmaf.RawAudioCodecTrueHD,
				Config:              cmaf.TrackConfig{Codec: cmaf.CodecTrueHD},
			},
		},
	}

	// Positional indices 0 and 1 do NOT exist as ContainerTrackIndex and MUST return ErrTrackNotFound.
	for _, bad := range []string{"audio-0", "audio-1", "audio-5", "audio-9"} {
		if _, _, _, err := resolveRemuxTrack(idx, bad); !errors.Is(err, ErrTrackNotFound) {
			t.Fatalf("resolveRemuxTrack(%q) err = %v, want ErrTrackNotFound", bad, err)
		}
	}
	isVid, pos, canonical, err := resolveRemuxTrack(idx, "audio-2")
	if err != nil || isVid || pos != 0 || canonical != "audio-2" {
		t.Fatalf("resolveRemuxTrack(audio-2) = (%v, %d, %q, %v)", isVid, pos, canonical, err)
	}

	for _, bad := range []string{"raw-audio-0", "raw-audio-1", "raw-audio-2", "raw-audio-9"} {
		if _, _, err := resolveRawAudioTrack(idx, bad); !errors.Is(err, ErrTrackNotFound) {
			t.Fatalf("resolveRawAudioTrack(%q) err = %v, want ErrTrackNotFound", bad, err)
		}
	}
	rawPos, rawCanonical, err := resolveRawAudioTrack(idx, "raw-audio-5")
	if err != nil || rawPos != 1 || rawCanonical != "raw-audio-5" {
		t.Fatalf("resolveRawAudioTrack(raw-audio-5) = (%d, %q, %v)", rawPos, rawCanonical, err)
	}
}

type recordingLastSegRemuxEngine struct {
	RemuxEngine
	mu       sync.Mutex
	recorded []RemuxSegmentRequest
}

func (e *recordingLastSegRemuxEngine) RemuxSegment(ctx context.Context, input RemuxInput, req RemuxSegmentRequest) ([]byte, RemuxSegmentResult, error) {
	e.mu.Lock()
	e.recorded = append(e.recorded, req)
	e.mu.Unlock()
	return e.RemuxEngine.RemuxSegment(ctx, input, req)
}

func (e *recordingLastSegRemuxEngine) RemuxSegmentToArena(ctx context.Context, input RemuxInput, req RemuxSegmentRequest, arena *segcache.ArenaFile) (RemuxSegmentResult, error) {
	e.mu.Lock()
	e.recorded = append(e.recorded, req)
	e.mu.Unlock()
	return e.RemuxEngine.RemuxSegmentToArena(ctx, input, req, arena)
}

func TestFixedAudioGridSetsIsLastSegmentOnFinalAudioSegment(t *testing.T) {
	mp4Bytes, _ := buildStandardMP4StubFixture("fixed-audio-eof", 3, 2048, 256)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movie.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer mem.Close()

	recEngine := &recordingLastSegRemuxEngine{RemuxEngine: newTestRemuxEngine()}
	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:         signer,
		RemuxEngine:    recEngine,
		GridDurationMS: 4000,
		Assets: &mapAssetResolver{
			backend: mem,
			assets: map[int64]AssetMeta{
				920: {
					AssetID: 920, LibraryID: 1, RelPath: "movie.mp4", Container: "mp4",
					FileSize: int64(len(mp4Bytes)), DurationMS: 12_000, MediaRevision: 1,
					Video:       &VideoTrackMeta{Index: 0, Codec: "h264", Width: 640, Height: 360},
					AudioTracks: []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	// Full-file FixedAudioGrid (3 segments: 0, 1, 2): seg 0 -> IsLastSegment=false, seg 2 -> IsLastSegment=true.
	tokFull, _, err := signer.Sign(ticket.Claims{
		AssetID:        920,
		MediaRevision:  1,
		UserID:         1,
		SessionID:      1,
		FixedAudioGrid: true,
		AllowedPrefix:  "/media/v1/assets/920/",
		AuthGen:        1,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign full: %v", err)
	}
	for _, segIdx := range []int{0, 2} {
		rec := httptest.NewRecorder()
		url := fmt.Sprintf("/media/v1/assets/920/remux/audio-1/seg/%d.m4s?ticket=%s", segIdx, tokFull)
		svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("full seg %d status=%d body=%q", segIdx, rec.Code, rec.Body.String())
		}
	}

	// Sub-window FixedAudioGrid [0, 8000ms) (win.active == true): seg 1 -> IsLastSegment=false.
	tokWin, _, err := signer.Sign(ticket.Claims{
		AssetID:        920,
		MediaRevision:  1,
		UserID:         1,
		SessionID:      2,
		FixedAudioGrid: true,
		SegmentStartMS: 0,
		SegmentEndMS:   8000,
		AllowedPrefix:  "/media/v1/assets/920/",
		AuthGen:        1,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign window: %v", err)
	}
	recWin := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recWin, httptest.NewRequest(http.MethodGet, "/media/v1/assets/920/remux/audio-1/seg/1.m4s?ticket="+tokWin, nil))
	if recWin.Code != http.StatusOK {
		t.Fatalf("sub-window seg 1 status=%d body=%q", recWin.Code, recWin.Body.String())
	}

	recEngine.mu.Lock()
	defer recEngine.mu.Unlock()
	if len(recEngine.recorded) != 3 {
		t.Fatalf("recorded %d remux calls, want 3", len(recEngine.recorded))
	}
	if recEngine.recorded[0].IsLastSegment {
		t.Fatal("seg 0 of 3 unexpectedly set IsLastSegment=true")
	}
	if !recEngine.recorded[1].IsLastSegment {
		t.Fatal("final FixedAudioGrid seg 2 of 3 must set IsLastSegment=true")
	}
	if recEngine.recorded[2].IsLastSegment {
		t.Fatal("sub-window FixedAudioGrid seg must keep IsLastSegment=false")
	}
}
