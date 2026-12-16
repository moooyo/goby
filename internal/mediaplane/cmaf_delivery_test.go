package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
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

	// 6. totalGridSegments matches gridSlotBounds tail-sliver folding (e.g. 16021ms -> 4 segments, not 5).
	if got := svc.totalGridSegments(16_021); got != 4 {
		t.Fatalf("totalGridSegments(16021) = %d, want 4", got)
	}
	if _, _, err := svc.gridSlotBounds(16_021, 3); err != nil {
		t.Fatalf("gridSlotBounds(16021, 3) unexpected err: %v", err)
	}
	if _, _, err := svc.gridSlotBounds(16_021, 4); err == nil {
		t.Fatalf("gridSlotBounds(16021, 4) expected ErrInvalidSegment")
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

	mp4Bytes, mp4Built := buildMultiGOPSyntheticAVMP4Fixture(3, 4, 2048, 256)
	mkvBytes, mkvBuilt := buildTestMultiTrackMKVFixture(t, 3)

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
		IndexBuilder: &staticIndexBuilder{blobs: map[string]*cmaftest.BuiltIndex{
			"local.mp4": mp4Built,
			"local.mkv": mkvBuilt,
		}},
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

	// Verify non-POSIX (remote/synthetic) backends still populate BlockReadAheadCache.
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"remote.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()
	remoteSvc, err := NewService(Config{
		Signer:              signer,
		BlockCacheBlockSize: 256 << 10,
		BlockCacheMaxBytes:  8 << 20,
		IndexBuilder:        &staticIndexBuilder{blobs: map[string]*cmaftest.BuiltIndex{"remote.mkv": mkvBuilt}},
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

func TestStreamDemuxWindowMP4ModesAndMKV(t *testing.T) {
	t.Parallel()

	mp4Bytes, mp4Built := buildMultiGOPSyntheticAVMP4Fixture(3, 4, 2048, 256)
	memMP4, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/av.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memMP4.Close() }()

	idxMP4, err := cmaftest.UnmarshalBuiltIndex(mp4Built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	svc, err := NewService(Config{Signer: newTestSigner(t), BlockCacheMaxBytes: 4 << 20})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()
	cachedMP4 := svc.buildCachedMediaIndex(idxMP4, nil)
	assetMP4 := AssetMeta{AssetID: 810, RelPath: "movies/av.mp4", Container: "mp4", FileSize: int64(len(mp4Bytes))}

	for _, tc := range []struct {
		name              string
		includeVideo      bool
		audioPos          int
		wantMoofCount     int
		wantTrackTrafCnts map[uint32]int // trackID -> expected traf count across 2 selected GOPs
		wantDualTrackMoof bool
	}{
		{"video_only", true, -1, 2, map[uint32]int{1: 2}, false},
		{"audio_only", false, 0, 2, map[uint32]int{1: 2}, false},
		{"video_and_audio", true, 0, 8, map[uint32]int{1: 8, 2: 8}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, preRoll, err := svc.streamDemuxWindow(context.Background(), assetMP4, memMP4, cachedMP4, tc.includeVideo, tc.audioPos, 0, 8_000)
			if err != nil {
				t.Fatalf("streamDemuxWindow(%s): %v", tc.name, err)
			}
			raw, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil || preRoll != 0 {
				t.Fatalf("read=%v preRoll=%d", readErr, preRoll)
			}

			var (
				sawFtyp, sawMoov bool
				lastSeq          uint32
				moofCount        int
				trafByTrack      = make(map[uint32]int)
				mdatCount        int
			)
			if err := cmaf.WalkMP4Boxes(raw, func(box cmaf.MP4Box) error {
				switch box.Type {
				case "ftyp":
					sawFtyp = true
				case "moov":
					sawMoov = true
				case "moof":
					moofCount++
					moofTracks := make(map[uint32]int)
					if err := cmaf.WalkMP4Boxes(box.Payload, func(child cmaf.MP4Box) error {
						switch child.Type {
						case "mfhd":
							seq := binary.BigEndian.Uint32(child.Payload[4:8])
							if seq <= lastSeq {
								t.Fatalf("%s non-monotonic sequence_number %d after %d", tc.name, seq, lastSeq)
							}
							lastSeq = seq
						case "traf":
							return cmaf.WalkMP4Boxes(child.Payload, func(tb cmaf.MP4Box) error {
								if tb.Type == "tfhd" {
									tid := binary.BigEndian.Uint32(tb.Payload[4:8])
									trafByTrack[tid]++
									moofTracks[tid]++
								}
								return nil
							})
						}
						return nil
					}); err != nil {
						return err
					}
					if tc.wantDualTrackMoof && (moofTracks[1] != 1 || moofTracks[2] != 1) {
						t.Fatalf("%s moof #%d must interleave track_ID=1 and track_ID=2, got %v", tc.name, moofCount, moofTracks)
					}
				case "mdat":
					if len(box.Payload) == 0 {
						t.Fatalf("%s empty mdat", tc.name)
					}
					mdatCount++
				}
				return nil
			}); err != nil {
				t.Fatalf("%s WalkMP4Boxes: %v", tc.name, err)
			}
			if !sawFtyp || !sawMoov {
				t.Fatalf("%s missing init boxes: ftyp=%v moov=%v", tc.name, sawFtyp, sawMoov)
			}
			if moofCount != tc.wantMoofCount {
				t.Fatalf("%s moof count = %d, want %d", tc.name, moofCount, tc.wantMoofCount)
			}
			for tid, want := range tc.wantTrackTrafCnts {
				if trafByTrack[tid] != want {
					t.Fatalf("%s track %d traf count = %d, want %d (all=%v)", tc.name, tid, trafByTrack[tid], want, trafByTrack)
				}
			}
			if mdatCount != tc.wantMoofCount {
				t.Fatalf("%s mdat count = %d, want %d", tc.name, mdatCount, tc.wantMoofCount)
			}
		})
	}

	// Verify MKV raw window also bypasses BlockReadAheadCache for local POSIX backend.
	mkvBytes, mkvBuilt := buildTestMultiTrackMKVFixture(t, 2)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "win.mkv"), mkvBytes, 0o600); err != nil {
		t.Fatalf("write win.mkv: %v", err)
	}
	posix, err := storage.NewPOSIXBackend(root)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posix.Close() }()
	idxMKV, err := cmaftest.UnmarshalBuiltIndex(mkvBuilt)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex(mkv): %v", err)
	}
	cachedMKV := svc.buildCachedMediaIndex(idxMKV, nil)
	rcMKV, _, err := svc.streamMKVRawWindow(context.Background(), AssetMeta{
		AssetID: 811, RelPath: "win.mkv", Container: "mkv", FileSize: int64(len(mkvBytes)),
	}, posix, cachedMKV, 0, 4_000, 0)
	if err != nil {
		t.Fatalf("streamMKVRawWindow: %v", err)
	}
	winBytes, err := io.ReadAll(rcMKV)
	_ = rcMKV.Close()
	if err != nil || len(winBytes) < 4 || !bytes.Equal(winBytes[:4], []byte{0x1A, 0x45, 0xDF, 0xA3}) {
		t.Fatalf("streamMKVRawWindow invalid output: len=%d err=%v", len(winBytes), err)
	}
	if svc.BlockCache().Stats().Entries != 0 {
		t.Fatalf("local POSIX streamMKVRawWindow populated BlockReadAheadCache: %+v", svc.BlockCache().Stats())
	}
}

func TestStreamDemuxWindowMP4InterleavesAudioAndVideoPerFragment(t *testing.T) {
	t.Parallel()

	// Single 4s GOP: 96 video frames at 24fps (3750 ticks / 90kHz) + 188 AAC frames
	// at 48kHz (1024 ticks / 48kHz). Verify streamDemuxWindow interleaves video
	// (track_ID=1) and audio (track_ID=2) inside every <=1s moof+mdat fragment
	// rather than dumping the full GOP of video before the first audio packet.
	const (
		videoFrames = 96
		audioFrames = 188
	)
	videoSamples := make([][]byte, videoFrames)
	for i := range videoFrames {
		nal := make([]byte, 512)
		if i == 0 {
			nal[0] = 0x65
		} else {
			nal[0] = 0x41
		}
		nal[1] = byte(i)
		videoSamples[i] = append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}
	audioSamples := make([][]byte, audioFrames)
	for i := range audioFrames {
		s := make([]byte, 128)
		s[0] = 0x21
		s[1] = byte(i)
		audioSamples[i] = s
	}

	mp4Bytes, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
		MovieTimescale: 1000,
		MovieDuration:  4000,
		Video: &cmaftest.SyntheticMP4TrackSpec{
			ContainerTrackIndex: 0,
			Config: cmaf.TrackConfig{
				TrackID:       1,
				Codec:         cmaf.CodecH264,
				Timescale:     90_000,
				Width:         1280,
				Height:        720,
				Language:      "und",
				CodecConfig:   makeSampleAVCC(),
				NALLengthSize: 4,
			},
			Samples:     videoSamples,
			STTS:        []cmaftest.MP4STTSEntry{{Count: videoFrames, Delta: 3750}},
			STSS:        []uint32{1},
			ChunkStride: 8,
		},
		Audios: []cmaftest.SyntheticMP4TrackSpec{
			{
				ContainerTrackIndex: 1,
				Config: cmaf.TrackConfig{
					TrackID:     2,
					Codec:       cmaf.CodecAAC,
					Timescale:   48_000,
					SampleRate:  48_000,
					Channels:    2,
					Language:    "eng",
					CodecConfig: []byte{0x11, 0x90},
				},
				Samples:     audioSamples,
				STTS:        []cmaftest.MP4STTSEntry{{Count: audioFrames, Delta: 1024}},
				ChunkStride: 16,
			},
		},
	})
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/gop4s.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	svc, err := NewService(Config{Signer: newTestSigner(t), BlockCacheMaxBytes: 4 << 20})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	cached := svc.buildCachedMediaIndex(idx, nil)
	asset := AssetMeta{AssetID: 812, RelPath: "movies/gop4s.mp4", Container: "mp4", FileSize: int64(len(mp4Bytes))}
	rc, preRoll, err := svc.streamDemuxWindow(context.Background(), asset, mem, cached, true, 0, 0, 4_000)
	if err != nil {
		t.Fatalf("streamDemuxWindow: %v", err)
	}
	raw, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || preRoll != 0 {
		t.Fatalf("read=%v preRoll=%d", err, preRoll)
	}

	type fragInfo struct {
		seq          uint32
		hasVideo     bool
		hasAudio     bool
		videoTFDTMS  int64
		audioTFDTMS  int64
		videoSamples int
		audioSamples int
	}
	var (
		frags            []fragInfo
		totalVideoSample int
		totalAudioSample int
	)
	if err := cmaf.WalkMP4Boxes(raw, func(box cmaf.MP4Box) error {
		if box.Type != "moof" {
			return nil
		}
		var fi fragInfo
		if err := cmaf.WalkMP4Boxes(box.Payload, func(child cmaf.MP4Box) error {
			switch child.Type {
			case "mfhd":
				fi.seq = binary.BigEndian.Uint32(child.Payload[4:8])
			case "traf":
				var tid uint32
				var tfdt uint64
				var scnt int
				if err := cmaf.WalkMP4Boxes(child.Payload, func(tb cmaf.MP4Box) error {
					switch tb.Type {
					case "tfhd":
						tid = binary.BigEndian.Uint32(tb.Payload[4:8])
					case "tfdt":
						tfdt = binary.BigEndian.Uint64(tb.Payload[4:12])
					case "trun":
						scnt = int(binary.BigEndian.Uint32(tb.Payload[4:8]))
					}
					return nil
				}); err != nil {
					return err
				}
				switch tid {
				case 1:
					fi.hasVideo = true
					fi.videoTFDTMS = int64(tfdt) * 1000 / 90_000
					fi.videoSamples = scnt
					totalVideoSample += scnt
				case 2:
					fi.hasAudio = true
					fi.audioTFDTMS = int64(tfdt) * 1000 / 48_000
					fi.audioSamples = scnt
					totalAudioSample += scnt
				}
			}
			return nil
		}); err != nil {
			return err
		}
		frags = append(frags, fi)
		return nil
	}); err != nil {
		t.Fatalf("WalkMP4Boxes: %v", err)
	}

	if len(frags) < 4 {
		t.Fatalf("expected >= 4 <=1s interleaved fragments for 4s GOP, got %d", len(frags))
	}
	if totalVideoSample != videoFrames || totalAudioSample != audioFrames {
		t.Fatalf("sample totals video=%d (want %d) audio=%d (want %d)", totalVideoSample, videoFrames, totalAudioSample, audioFrames)
	}
	for i, fi := range frags {
		if i > 0 && fi.seq <= frags[i-1].seq {
			t.Fatalf("frag %d non-monotonic seq %d after %d", i, fi.seq, frags[i-1].seq)
		}
		if fi.hasVideo && !fi.hasAudio {
			t.Fatalf("frag %d (video=%d samples) missing interleaved audio track_ID=2", i, fi.videoSamples)
		}
		if fi.hasVideo && fi.hasAudio {
			skew := fi.videoTFDTMS - fi.audioTFDTMS
			if skew < 0 {
				skew = -skew
			}
			if skew > 100 {
				t.Fatalf("frag %d A/V tfdt skew = %dms (video=%dms audio=%dms), want <= 100ms", i, skew, fi.videoTFDTMS, fi.audioTFDTMS)
			}
		}
	}
	// Fragment 0 must carry BOTH video and audio (never full-GOP video before first audio).
	if !frags[0].hasVideo || !frags[0].hasAudio || frags[0].videoSamples >= videoFrames {
		t.Fatalf("frag 0 must be a sub-GOP interleaved fragment, got %+v", frags[0])
	}
}
