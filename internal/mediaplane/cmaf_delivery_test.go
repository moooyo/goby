package mediaplane

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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

func (t *progressiveChunkFlushingTranscoder) StreamSegmentFrames(
	_ context.Context,
	req TranscodeRequest,
	onFrame func(mediaframe.Header, []byte) error,
) ([]byte, error) {
	t.calls++
	t.lastReq = req
	t.reqs = append(t.reqs, req)
	var out []byte
	for i, p := range t.parts {
		hdr := mediaframe.Header{
			Version:    mediaframe.Version1,
			Type:       mediaframe.TypePart,
			Flags:      mediaframe.FlagIDR,
			SegIndex:   uint32(max(req.SegmentIndex, 0)),
			PartIndex:  uint16(i),
			StartUS:    (req.StartMS + int64(i)*500) * 1000,
			DurationUS: 500_000,
			PayloadLen: uint32(len(p)),
		}
		if i == len(t.parts)-1 {
			hdr.Flags |= mediaframe.FlagFinalPart
		}
		if err := onFrame(hdr, p); err != nil {
			return nil, err
		}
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
