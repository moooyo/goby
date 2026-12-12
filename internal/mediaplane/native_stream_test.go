package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestNativeStreamProgressiveTranscodeSeekAndCache(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	segStore, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	part0 := buildSyntheticMOOFMDAT(1, []byte("seg0-part0-idr"))
	part1 := buildSyntheticMOOFMDAT(2, []byte("seg0-part1"))
	seg1 := buildSyntheticMOOFMDAT(3, []byte("seg1-part0-idr"))

	var streamCalls int
	tc := &stubProgressiveTranscoder{
		streamFn: func(_ context.Context, req TranscodeRequest, writeChunk func([]byte) error) (bool, error) {
			streamCalls++
			if req.SegmentIndex == 0 {
				if err := writeChunk(part0); err != nil {
					return false, err
				}
				return false, writeChunk(part1)
			}
			return false, writeChunk(seg1)
		},
	}

	profile := "1080p-h264"
	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				701: {AssetID: 701, RelPath: "movie.mkv", Container: "mkv", DurationMS: 8_000, MediaRevision: 1},
			},
			backend: posixStore,
		},
		Segments:       segStore,
		Transcoder:     tc,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		SessionID:      10,
		UserID:         2,
		AssetID:        701,
		MediaRevision:  1,
		AllowTranscode: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// 1. Cold progressive stream from 0ms with epoch=7 -> INIT, PART(0,0), PART(0,1), SEG_DONE(0), PART(1,0), SEG_DONE(1), EOS.
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/701/stream?tier=transcode&track=video&profile="+profile+"&from_ms=0&epoch=7&ticket="+tok, nil)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != mediaframe.ContentType {
		t.Fatalf("Content-Type = %q, want %q", ct, mediaframe.ContentType)
	}

	frames := readAllMediaFrames(t, rec.Body.Bytes())
	if len(frames) != 7 {
		t.Fatalf("got %d frames, want 7", len(frames))
	}
	if frames[0].hdr.Type != mediaframe.TypeInit || len(frames[0].payload) == 0 || frames[0].hdr.StreamEpoch != 7 {
		t.Fatalf("frame[0] = %+v payload_len=%d", frames[0].hdr, len(frames[0].payload))
	}
	if frames[1].hdr.Type != mediaframe.TypePart || frames[1].hdr.SegIndex != 0 || frames[1].hdr.PartIndex != 0 || frames[1].hdr.Flags&mediaframe.FlagIDR == 0 || !bytes.Equal(frames[1].payload, part0) {
		t.Fatalf("frame[1] = %+v", frames[1].hdr)
	}
	if frames[2].hdr.Type != mediaframe.TypePart || frames[2].hdr.SegIndex != 0 || frames[2].hdr.PartIndex != 1 || !bytes.Equal(frames[2].payload, part1) {
		t.Fatalf("frame[2] = %+v", frames[2].hdr)
	}
	if frames[3].hdr.Type != mediaframe.TypeSegDone || frames[3].hdr.SegIndex != 0 {
		t.Fatalf("frame[3] = %+v", frames[3].hdr)
	}
	if frames[6].hdr.Type != mediaframe.TypeEOS || frames[6].hdr.StreamEpoch != 7 {
		t.Fatalf("frame[6] = %+v", frames[6].hdr)
	}
	if streamCalls != 2 {
		t.Fatalf("streamCalls = %d, want 2", streamCalls)
	}

	// 2. Seek to 4500ms with epoch=8 -> starts at segment 1, warm cache hit with FlagCached, zero new transcoder calls!
	req2 := httptest.NewRequest(http.MethodGet, "/media/v1/assets/701/stream?tier=transcode&track=video&profile="+profile+"&from_ms=4500&epoch=8&ticket="+tok, nil)
	rec2 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusOK {
		t.Fatalf("seek status = %d, want 200", rec2.Code)
	}
	frames2 := readAllMediaFrames(t, rec2.Body.Bytes())
	if len(frames2) != 3 {
		t.Fatalf("seek got %d frames, want 3 (INIT + cached PART seg1 + EOS)", len(frames2))
	}
	if frames2[1].hdr.SegIndex != 1 || frames2[1].hdr.StreamEpoch != 8 || frames2[1].hdr.Flags&mediaframe.FlagCached == 0 || !bytes.Equal(frames2[1].payload, seg1) {
		t.Fatalf("cached seg1 frame = %+v", frames2[1].hdr)
	}
	if streamCalls != 2 {
		t.Fatalf("warm seek invoked transcoder: streamCalls = %d, want 2", streamCalls)
	}
}

func TestNativeStreamMidStreamErrorEmitsTypeErrorFrame(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "broken.mkv"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	segStore, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	tc := &stubProgressiveTranscoder{
		streamFn: func(_ context.Context, _ TranscodeRequest, _ func([]byte) error) (bool, error) {
			return false, errors.New("gpu helper disconnected")
		},
	}

	profile := "720p-h264"
	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				702: {AssetID: 702, RelPath: "broken.mkv", Container: "mkv", DurationMS: 4_000, MediaRevision: 1},
			},
			backend: posixStore,
		},
		Segments:       segStore,
		Transcoder:     tc,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		SessionID:      11,
		UserID:         2,
		AssetID:        702,
		MediaRevision:  1,
		AllowTranscode: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/702/stream?tier=transcode&track=video&profile="+profile+"&epoch=3&ticket="+tok, nil)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)

	frames := readAllMediaFrames(t, rec.Body.Bytes())
	if len(frames) != 2 {
		t.Fatalf("got %d frames, want 2 (INIT + ERROR)", len(frames))
	}
	if frames[1].hdr.Type != mediaframe.TypeError || frames[1].hdr.StreamEpoch != 3 {
		t.Fatalf("frame[1] = %+v, want TypeError epoch=3", frames[1].hdr)
	}
	ep, err := mediaframe.DecodeErrorPayload(frames[1].payload)
	if err != nil {
		t.Fatalf("DecodeErrorPayload: %v", err)
	}
	if ep.Code != "transcode_failed" || !ep.Retryable {
		t.Fatalf("error payload = %+v", ep)
	}
}

func TestNativeStreamErrorCodeClassification(t *testing.T) {
	if got := nativeStreamErrorCode(ErrRequestPreempted, "transcode_failed"); got != "request_preempted" {
		t.Fatalf("ErrRequestPreempted code = %q, want request_preempted", got)
	}
	if got := nativeStreamErrorCode(ErrPoolExhausted, "transcode_failed"); got != "pool_exhausted" {
		t.Fatalf("ErrPoolExhausted code = %q, want pool_exhausted", got)
	}
	if got := nativeStreamErrorCode(errors.New("boom"), "hybrid_audio_failed"); got != "hybrid_audio_failed" {
		t.Fatalf("generic error code = %q, want hybrid_audio_failed", got)
	}
}

type stubMediaFrameTranscoder struct {
	ensureFn func(ctx context.Context, req TranscodeRequest) ([]byte, error)
	framesFn func(ctx context.Context, req TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error)
	caches   bool
}

func (s *stubMediaFrameTranscoder) EnsureSegment(ctx context.Context, req TranscodeRequest) ([]byte, error) {
	if s.ensureFn != nil {
		return s.ensureFn(ctx, req)
	}
	return []byte("ftypmoov-init"), nil
}

func (s *stubMediaFrameTranscoder) ServeProgressive(context.Context, http.ResponseWriter, *http.Request, ProgressiveRequest) error {
	return nil
}

func (s *stubMediaFrameTranscoder) StreamSegmentFrames(ctx context.Context, req TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error) {
	return s.framesFn(ctx, req, writePart)
}

func (s *stubMediaFrameTranscoder) CachesSegments() bool { return s.caches }

type putCountingSegStore struct {
	segcache.Store
	initPuts atomic.Int32
}

func (p *putCountingSegStore) Put(ctx context.Context, key segcache.SegmentKey, data []byte) error {
	if key.Index == -1 {
		p.initPuts.Add(1)
	}
	return p.Store.Put(ctx, key, data)
}

func TestNativeStreamVerbatimMediaFrameColdAndBundleWarmHit(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	segStore, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	p0 := []byte("real-part0-bytes")
	p1 := []byte("real-part1-bytes")
	var frameCalls atomic.Int32
	tc := &stubMediaFrameTranscoder{
		framesFn: func(_ context.Context, req TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error) {
			frameCalls.Add(1)
			if err := writePart(mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR,
				SegIndex:   uint32(req.SegmentIndex),
				PartIndex:  0,
				StartUS:    0,
				DurationUS: 333_333,
			}, p0); err != nil {
				return false, err
			}
			return false, writePart(mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagVideo | mediaframe.FlagFinalPart,
				SegIndex:   uint32(req.SegmentIndex),
				PartIndex:  1,
				StartUS:    333_333,
				DurationUS: 666_667,
			}, p1)
		},
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				710: {AssetID: 710, RelPath: "movie.mkv", Container: "mkv", DurationMS: 4_000, MediaRevision: 1},
			},
			backend: posixStore,
		},
		Segments:       segStore,
		Transcoder:     tc,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		SessionID: 1, UserID: 1, AssetID: 710, MediaRevision: 1, AllowTranscode: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// 1. Cold stream emits exact verbatim durations (333_333 / 666_667) instead of fake 250_000 / 500_000.
	rec1 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/media/v1/assets/710/stream?tier=transcode&track=video&profile=1080p-h264&epoch=5&ticket="+tok, nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("cold status = %d", rec1.Code)
	}
	frames1 := readAllMediaFrames(t, rec1.Body.Bytes())
	if len(frames1) != 5 { // INIT, PART0, PART1, SEG_DONE, EOS
		t.Fatalf("cold got %d frames, want 5", len(frames1))
	}
	if frames1[1].hdr.DurationUS != 333_333 || frames1[1].hdr.StartUS != 0 || !frames1[1].hdr.IsIDR() || !bytes.Equal(frames1[1].payload, p0) {
		t.Fatalf("cold part0 = %+v %q", frames1[1].hdr, frames1[1].payload)
	}
	if frames1[2].hdr.DurationUS != 666_667 || frames1[2].hdr.StartUS != 333_333 || frames1[2].hdr.IsIDR() || !frames1[2].hdr.IsFinalPart() || !bytes.Equal(frames1[2].payload, p1) {
		t.Fatalf("cold part1 = %+v %q", frames1[2].hdr, frames1[2].payload)
	}

	// Verify SegmentBundle is stored in segcache.
	rawCached, err := segStore.Get(context.Background(), segcache.SegmentKey{
		AssetID: 710, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: 0,
	})
	if err != nil || !mediaframe.IsBundle(rawCached) {
		t.Fatalf("expected SegmentBundle in segcache, err=%v isBundle=%v", err, mediaframe.IsBundle(rawCached))
	}

	// 2. Warm hit streams EVERY PartMeta verbatim with FlagCached and ZERO new transcoder calls!
	rec2 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/media/v1/assets/710/stream?tier=transcode&track=video&profile=1080p-h264&epoch=6&ticket="+tok, nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("warm status = %d", rec2.Code)
	}
	frames2 := readAllMediaFrames(t, rec2.Body.Bytes())
	if len(frames2) != 4 { // INIT, cached PART0, cached PART1, EOS
		t.Fatalf("warm got %d frames, want 4", len(frames2))
	}
	if frames2[1].hdr.DurationUS != 333_333 || frames2[1].hdr.Flags&mediaframe.FlagCached == 0 || !frames2[1].hdr.IsIDR() || !bytes.Equal(frames2[1].payload, p0) {
		t.Fatalf("warm part0 = %+v %q", frames2[1].hdr, frames2[1].payload)
	}
	if frames2[2].hdr.DurationUS != 666_667 || frames2[2].hdr.Flags&mediaframe.FlagCached == 0 || frames2[2].hdr.IsIDR() || !frames2[2].hdr.IsFinalPart() || !bytes.Equal(frames2[2].payload, p1) {
		t.Fatalf("warm part1 = %+v %q", frames2[2].hdr, frames2[2].payload)
	}
	if frameCalls.Load() != 1 {
		t.Fatalf("warm hit called transcoder again: frameCalls=%d, want 1", frameCalls.Load())
	}
}

func TestNativeStreamColdInitHeartbeatsErrorAndAuthBeforeHeaders(t *testing.T) {
	origInterval := nativeStreamHeartbeatInterval
	nativeStreamHeartbeatInterval = 15 * time.Millisecond
	t.Cleanup(func() { nativeStreamHeartbeatInterval = origInterval })

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	var failInit atomic.Bool
	tc := &stubMediaFrameTranscoder{
		ensureFn: func(_ context.Context, req TranscodeRequest) ([]byte, error) {
			if req.SegmentIndex == -1 {
				time.Sleep(55 * time.Millisecond)
				if failInit.Load() {
					return nil, errors.New("cold gpu init failed")
				}
				return []byte("init-ok"), nil
			}
			return []byte("seg-ok"), nil
		},
		framesFn: func(_ context.Context, _ TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error) {
			return false, writePart(mediaframe.Header{
				Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart, DurationUS: 4_000_000,
			}, []byte("seg0"))
		},
	}

	segStore, _ := segcache.NewRingStore(4<<20, "")
	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets:  map[int64]AssetMeta{711: {AssetID: 711, RelPath: "movie.mkv", Container: "mkv", DurationMS: 4_000, MediaRevision: 1}},
			backend: posixStore,
		},
		Segments:       segStore,
		Transcoder:     tc,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. Missing ticket MUST still return HTTP 401 BEFORE streaming headers!
	rec401 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec401, httptest.NewRequest(http.MethodGet, "/media/v1/assets/711/stream?tier=transcode&profile=1080p-h264", nil))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("missing ticket status = %d, want 401", rec401.Code)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		SessionID: 1, UserID: 1, AssetID: 711, MediaRevision: 1, AllowTranscode: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// 2. Slow cold init emits TypeHeartbeat frame(s) before TypeInit.
	recHB := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recHB, httptest.NewRequest(http.MethodGet, "/media/v1/assets/711/stream?tier=transcode&profile=1080p-h264&epoch=9&ticket="+tok, nil))
	if recHB.Code != http.StatusOK {
		t.Fatalf("heartbeat stream status = %d, want 200", recHB.Code)
	}
	hbFrames := readAllMediaFrames(t, recHB.Body.Bytes())
	heartbeats := 0
	initIdx := -1
	for i, f := range hbFrames {
		if f.hdr.Type == mediaframe.TypeHeartbeat {
			heartbeats++
		}
		if f.hdr.Type == mediaframe.TypeInit {
			initIdx = i
			break
		}
	}
	if heartbeats == 0 || initIdx <= 0 {
		t.Fatalf("expected >=1 TypeHeartbeat before TypeInit, got heartbeats=%d initIdx=%d", heartbeats, initIdx)
	}

	// 3. Failed cold init emits TypeError cleanly after HTTP 200 headers.
	failInit.Store(true)
	_ = segStore.DeletePrefix(context.Background(), 711, 1)
	recErr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recErr, httptest.NewRequest(http.MethodGet, "/media/v1/assets/711/stream?tier=transcode&profile=1080p-h264&epoch=10&ticket="+tok, nil))
	if recErr.Code != http.StatusOK {
		t.Fatalf("init error stream status = %d, want 200 with TypeError frame", recErr.Code)
	}
	errFrames := readAllMediaFrames(t, recErr.Body.Bytes())
	last := errFrames[len(errFrames)-1]
	if last.hdr.Type != mediaframe.TypeError || last.hdr.StreamEpoch != 10 {
		t.Fatalf("last frame = %+v, want TypeError epoch=10", last.hdr)
	}
	ep, decErr := mediaframe.DecodeErrorPayload(last.payload)
	if decErr != nil || ep.Code != "init_failed" {
		t.Fatalf("error payload = (%+v, %v), want code=init_failed", ep, decErr)
	}
}

func TestNativeStreamRespectsCachesSegmentsOnInitAndAttachesAudioDemux(t *testing.T) {
	tmpDir := t.TempDir()
	mp4Fixture := buildSyntheticAVMP4()
	if err := os.WriteFile(filepath.Join(tmpDir, "clip.mp4"), mp4Fixture, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	baseSeg, _ := segcache.NewRingStore(4<<20, "")
	countingStore := &putCountingSegStore{Store: baseSeg}

	var sawAudioDemux atomic.Bool
	tc := &stubMediaFrameTranscoder{
		caches: true, // CachesSegments() == true -> mediaplane must NOT call segments.Put on init.mp4!
		ensureFn: func(_ context.Context, req TranscodeRequest) ([]byte, error) {
			if req.Mode == TranscodeModeAudioCMAF && req.DemuxWindowReader != nil {
				sawAudioDemux.Store(true)
			}
			return []byte("cached-by-scheduler"), nil
		},
		framesFn: func(_ context.Context, req TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error) {
			if req.Mode == TranscodeModeAudioCMAF && req.DemuxWindowReader != nil {
				sawAudioDemux.Store(true)
			}
			return false, writePart(mediaframe.Header{
				Type: mediaframe.TypePart, Flags: mediaframe.FlagAudio | mediaframe.FlagIDR | mediaframe.FlagFinalPart, DurationUS: 4_000_000,
			}, []byte("aud0"))
		},
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				712: {
					AssetID:       712,
					RelPath:       "clip.mp4",
					Container:     "mp4",
					FileSize:      int64(len(mp4Fixture)),
					DurationMS:    8_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
			},
			backend: posixStore,
		},
		Segments:       countingStore,
		Transcoder:     tc,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		SessionID: 1, UserID: 1, AssetID: 712, MediaRevision: 1, AllowTranscode: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/712/stream?tier=transcode&track=audio&profile=audio-aac-2ch&epoch=2&ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("audio native stream status = %d", rec.Code)
	}
	if countingStore.initPuts.Load() != 0 {
		t.Fatalf("duplicate init.mp4 Put count = %d, want 0 when CachesSegments()==true", countingStore.initPuts.Load())
	}
	if !sawAudioDemux.Load() {
		t.Fatal("expected DemuxWindowReader attached on Tier 3 native audio stream")
	}
}

func TestBuildTranscodeRequestPropagatesAuthGenAndPolicyVersion(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets:  map[int64]AssetMeta{713: {AssetID: 713, RelPath: "movie.mkv", Container: "mkv", DurationMS: 8_000, MediaRevision: 2}},
			backend: posixStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. Direct propagation via InternalTranscodeParams.
	req1, err := svc.BuildTranscodeRequest(context.Background(), InternalTranscodeParams{
		SessionID: 9, UserID: 4, PolicyVersion: 7, AuthGen: 42, AssetID: 713, MediaRevision: 2,
		ProfileHash: "1080p-h264", Track: "video", SegmentIndex: 0, Mode: TranscodeModeWindowCMAF,
	})
	if err != nil {
		t.Fatalf("BuildTranscodeRequest(params): %v", err)
	}
	if req1.Claims.AuthGen != 42 || req1.Claims.PolicyVersion != 7 {
		t.Fatalf("claims from params = %+v, want AuthGen=42 PolicyVersion=7", req1.Claims)
	}

	// 2. Context fallback propagation via WithTicketClaims.
	ctx := WithTicketClaims(context.Background(), ticket.Claims{PolicyVersion: 11, AuthGen: 99})
	req2, err := svc.BuildTranscodeRequest(ctx, InternalTranscodeParams{
		SessionID: 9, UserID: 4, AssetID: 713, MediaRevision: 2,
		ProfileHash: "1080p-h264", Track: "video", SegmentIndex: 0, Mode: TranscodeModeWindowCMAF,
	})
	if err != nil {
		t.Fatalf("BuildTranscodeRequest(ctx): %v", err)
	}
	if req2.Claims.AuthGen != 99 || req2.Claims.PolicyVersion != 11 {
		t.Fatalf("claims from ctx = %+v, want AuthGen=99 PolicyVersion=11", req2.Claims)
	}
}

func TestNativeStreamBoundedMaxSegsAndSkipInit(t *testing.T) {
	tmpDir := t.TempDir()
	mp4Fixture := buildSyntheticAVMP4()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mp4"), mp4Fixture, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	segStore, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	var initEnsureCalls atomic.Int32
	var frameCalls atomic.Int32
	tc := &stubMediaFrameTranscoder{
		ensureFn: func(_ context.Context, req TranscodeRequest) ([]byte, error) {
			if req.SegmentIndex == -1 {
				initEnsureCalls.Add(1)
			}
			return []byte("ftyp-init-seg"), nil
		},
		framesFn: func(_ context.Context, req TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error) {
			frameCalls.Add(1)
			if err := writePart(mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR,
				SegIndex:   uint32(req.SegmentIndex),
				PartIndex:  0,
				StartUS:    req.StartMS * 1000,
				DurationUS: 250_000,
			}, []byte("p0")); err != nil {
				return false, err
			}
			return false, writePart(mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagVideo | mediaframe.FlagFinalPart,
				SegIndex:   uint32(req.SegmentIndex),
				PartIndex:  1,
				StartUS:    req.StartMS*1000 + 250_000,
				DurationUS: 3_750_000,
			}, []byte("p1"))
		},
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				720: {
					AssetID:       720,
					RelPath:       "movie.mp4",
					Container:     "mp4",
					FileSize:      int64(len(mp4Fixture)),
					DurationMS:    12_000, // 3 x 4s grid segments (0, 1, 2)
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
			},
			backend: posixStore,
		},
		Segments:       segStore,
		Transcoder:     tc,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		SessionID:      20,
		UserID:         3,
		AssetID:        720,
		MediaRevision:  1,
		AllowTranscode: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// 1. Segment 0 with max_segs=1 -> INIT + PART0 + PART1 + SEG_DONE + EOS (NO FlagFinalPart).
	rec0 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec0, httptest.NewRequest(
		http.MethodGet,
		"/media/v1/assets/720/stream?tier=transcode&track=video&profile=1080p-h264&from_ms=0&epoch=1&max_segs=1&ticket="+tok,
		nil,
	))
	if rec0.Code != http.StatusOK {
		t.Fatalf("seg0 status = %d, want 200", rec0.Code)
	}
	frames0 := readAllMediaFrames(t, rec0.Body.Bytes())
	if len(frames0) != 5 {
		t.Fatalf("seg0 got %d frames, want 5 (INIT, PART0, PART1, SEG_DONE, EOS)", len(frames0))
	}
	if frames0[0].hdr.Type != mediaframe.TypeInit {
		t.Fatalf("seg0 frame[0] = %+v, want TypeInit", frames0[0].hdr)
	}
	if frames0[1].hdr.SegIndex != 0 || frames0[2].hdr.SegIndex != 0 {
		t.Fatalf("seg0 parts had unexpected seg index: %+v %+v", frames0[1].hdr, frames0[2].hdr)
	}
	eos0 := frames0[4].hdr
	if eos0.Type != mediaframe.TypeEOS {
		t.Fatalf("seg0 last frame = %+v, want TypeEOS", eos0)
	}
	if eos0.Flags&mediaframe.FlagFinalPart != 0 {
		t.Fatalf("seg0 EOS unexpectedly set FlagFinalPart: flags=0x%x", eos0.Flags)
	}
	if initEnsureCalls.Load() != 1 || frameCalls.Load() != 1 {
		t.Fatalf("after seg0: initEnsureCalls=%d frameCalls=%d, want 1, 1", initEnsureCalls.Load(), frameCalls.Load())
	}

	// 2. Segment 1 with max_segs=1&skip_init=1 -> NO TypeInit, NO EnsureSegment(-1), EOS without FlagFinalPart.
	_ = segStore.DeletePrefix(context.Background(), 720, 1) // Clear init cache to prove EnsureSegment(-1) is truly skipped!
	rec1 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec1, httptest.NewRequest(
		http.MethodGet,
		"/media/v1/assets/720/stream?tier=transcode&track=video&profile=1080p-h264&from_ms=4000&epoch=1&max_segs=1&skip_init=1&ticket="+tok,
		nil,
	))
	if rec1.Code != http.StatusOK {
		t.Fatalf("seg1 status = %d, want 200", rec1.Code)
	}
	frames1 := readAllMediaFrames(t, rec1.Body.Bytes())
	if len(frames1) != 4 {
		t.Fatalf("seg1 got %d frames, want 4 (PART0, PART1, SEG_DONE, EOS)", len(frames1))
	}
	if frames1[0].hdr.Type != mediaframe.TypePart || frames1[0].hdr.SegIndex != 1 {
		t.Fatalf("seg1 frame[0] = %+v, want TypePart seg=1", frames1[0].hdr)
	}
	if frames1[3].hdr.Type != mediaframe.TypeEOS || frames1[3].hdr.Flags&mediaframe.FlagFinalPart != 0 {
		t.Fatalf("seg1 EOS = %+v, want TypeEOS without FlagFinalPart", frames1[3].hdr)
	}
	if initEnsureCalls.Load() != 1 {
		t.Fatalf("skip_init=1 still invoked EnsureSegment(-1): initEnsureCalls=%d, want 1", initEnsureCalls.Load())
	}

	// 3. Final segment (seg 2, from_ms=8000) with max_segs=1&skip_init=true -> EOS WITH FlagFinalPart.
	rec2 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec2, httptest.NewRequest(
		http.MethodGet,
		"/media/v1/assets/720/stream?tier=transcode&track=video&profile=1080p-h264&from_ms=8000&epoch=1&max_segs=1&skip_init=true&ticket="+tok,
		nil,
	))
	if rec2.Code != http.StatusOK {
		t.Fatalf("seg2 status = %d, want 200", rec2.Code)
	}
	frames2 := readAllMediaFrames(t, rec2.Body.Bytes())
	if len(frames2) != 4 {
		t.Fatalf("seg2 got %d frames, want 4", len(frames2))
	}
	if frames2[0].hdr.Type != mediaframe.TypePart || frames2[0].hdr.SegIndex != 2 {
		t.Fatalf("seg2 frame[0] = %+v, want TypePart seg=2", frames2[0].hdr)
	}
	if frames2[3].hdr.Type != mediaframe.TypeEOS || frames2[3].hdr.Flags&mediaframe.FlagFinalPart == 0 {
		t.Fatalf("final seg2 EOS = %+v, want TypeEOS WITH FlagFinalPart", frames2[3].hdr)
	}

	// 4. Remux path also honors skip_init=1 and max_segs=1.
	recRemux := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recRemux, httptest.NewRequest(
		http.MethodGet,
		"/media/v1/assets/720/stream?tier=remux&track=video&from_ms=0&epoch=2&max_segs=1&skip_init=1&ticket="+tok,
		nil,
	))
	if recRemux.Code != http.StatusOK {
		t.Fatalf("remux skip_init status = %d, want 200", recRemux.Code)
	}
	remuxFrames := readAllMediaFrames(t, recRemux.Body.Bytes())
	if len(remuxFrames) != 2 || remuxFrames[0].hdr.Type != mediaframe.TypePart || remuxFrames[1].hdr.Type != mediaframe.TypeEOS {
		t.Fatalf("remux skip_init frames = %d (first=%+v), want [TypePart, TypeEOS]", len(remuxFrames), remuxFrames[0].hdr)
	}

	// 5. Invalid max_segs and skip_init values return HTTP 400.
	for _, badQuery := range []string{"max_segs=-1", "max_segs=notanint", "skip_init=maybe"} {
		recBad := httptest.NewRecorder()
		svc.Handler().ServeHTTP(recBad, httptest.NewRequest(
			http.MethodGet,
			"/media/v1/assets/720/stream?tier=transcode&track=video&profile=1080p-h264&"+badQuery+"&ticket="+tok,
			nil,
		))
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", badQuery, recBad.Code)
		}
	}
}

func TestNativeStreamExplicitSegIdxAcrossAllTiers(t *testing.T) {
	tmpDir := t.TempDir()
	mp4Fixture := buildSyntheticAVMP4() // 8s, 2 GOP segments: [0, 4000ms) and [4000ms, 8000ms)
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mp4"), mp4Fixture, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	segStore, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	var requestedTranscodeSegs []int
	var requestedHybridSegs []int
	tc := &stubMediaFrameTranscoder{
		ensureFn: func(_ context.Context, req TranscodeRequest) ([]byte, error) {
			if req.SegmentIndex == -1 {
				return []byte("ftyp-init"), nil
			}
			requestedHybridSegs = append(requestedHybridSegs, req.SegmentIndex)
			var bb mediaframe.BundleBuilder
			bb.AddPart(mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagAudio | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
				SegIndex:   uint32(req.SegmentIndex),
				PartIndex:  0,
				StartUS:    req.StartMS * 1000,
				DurationUS: uint32((req.DurationMS - 16) * 1000), // AAC boundary slightly before GOP EndMS
			}, []byte("aac-seg"))
			return bb.Build(), nil
		},
		framesFn: func(_ context.Context, req TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error) {
			requestedTranscodeSegs = append(requestedTranscodeSegs, req.SegmentIndex)
			return false, writePart(mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
				SegIndex:   uint32(req.SegmentIndex),
				PartIndex:  0,
				StartUS:    req.StartMS * 1000,
				DurationUS: uint32(req.DurationMS * 1000),
			}, []byte("vid-seg"))
		},
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				721: {
					AssetID:       721,
					RelPath:       "movie.mp4",
					Container:     "mp4",
					FileSize:      int64(len(mp4Fixture)),
					DurationMS:    8_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
			},
			backend: posixStore,
		},
		Segments:       segStore,
		Transcoder:     tc,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		SessionID:      21,
		UserID:         3,
		AssetID:        721,
		MediaRevision:  1,
		AllowTranscode: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// 1. Hybrid audio: seg_idx=1 overrides from_ms=3984 (still < seg0.EndMS=4000) and serves seg 1 directly.
	recHybrid := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recHybrid, httptest.NewRequest(
		http.MethodGet,
		"/media/v1/assets/721/stream?tier=hybrid&track=audio-0&profile=audio-aac-2ch&seg_idx=1&from_ms=3984&epoch=3&max_segs=1&skip_init=1&ticket="+tok,
		nil,
	))
	if recHybrid.Code != http.StatusOK {
		t.Fatalf("hybrid seg_idx=1 status = %d, want 200; body=%s", recHybrid.Code, recHybrid.Body.String())
	}
	hybridFrames := readAllMediaFrames(t, recHybrid.Body.Bytes())
	if len(hybridFrames) != 2 || hybridFrames[0].hdr.Type != mediaframe.TypePart || hybridFrames[0].hdr.SegIndex != 1 {
		t.Fatalf("hybrid seg_idx=1 frames = %+v, want [TypePart(seg=1), TypeEOS]", hybridFrames)
	}
	if hybridFrames[1].hdr.Type != mediaframe.TypeEOS || hybridFrames[1].hdr.Flags&mediaframe.FlagFinalPart == 0 {
		t.Fatalf("hybrid seg_idx=1 EOS = %+v, want TypeEOS with FlagFinalPart", hybridFrames[1].hdr)
	}
	if len(requestedHybridSegs) != 1 || requestedHybridSegs[0] != 1 {
		t.Fatalf("hybrid requested segs = %v, want [1]", requestedHybridSegs)
	}

	// 2. Remux video: seg_idx=1 with omitted from_ms serves segment 1 directly.
	recRemux := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recRemux, httptest.NewRequest(
		http.MethodGet,
		"/media/v1/assets/721/stream?tier=remux&track=video&seg_idx=1&epoch=4&max_segs=1&skip_init=1&ticket="+tok,
		nil,
	))
	if recRemux.Code != http.StatusOK {
		t.Fatalf("remux seg_idx=1 status = %d, want 200", recRemux.Code)
	}
	remuxFrames := readAllMediaFrames(t, recRemux.Body.Bytes())
	if len(remuxFrames) != 2 || remuxFrames[0].hdr.Type != mediaframe.TypePart || remuxFrames[0].hdr.SegIndex != 1 {
		t.Fatalf("remux seg_idx=1 frames = %+v, want [TypePart(seg=1), TypeEOS]", remuxFrames)
	}
	if remuxFrames[1].hdr.Type != mediaframe.TypeEOS || remuxFrames[1].hdr.Flags&mediaframe.FlagFinalPart == 0 {
		t.Fatalf("remux seg_idx=1 EOS = %+v, want TypeEOS with FlagFinalPart", remuxFrames[1].hdr)
	}

	// 3. Transcode video: seg_idx=1 with earlier from_ms=0 serves segment 1 directly.
	recTrans := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recTrans, httptest.NewRequest(
		http.MethodGet,
		"/media/v1/assets/721/stream?tier=transcode&track=video&profile=1080p-h264&seg_idx=1&from_ms=0&epoch=5&max_segs=1&skip_init=1&ticket="+tok,
		nil,
	))
	if recTrans.Code != http.StatusOK {
		t.Fatalf("transcode seg_idx=1 status = %d, want 200", recTrans.Code)
	}
	transFrames := readAllMediaFrames(t, recTrans.Body.Bytes())
	if len(transFrames) != 3 || transFrames[0].hdr.Type != mediaframe.TypePart || transFrames[0].hdr.SegIndex != 1 {
		t.Fatalf("transcode seg_idx=1 frames = %+v, want [TypePart(seg=1), TypeSegDone(1), TypeEOS]", transFrames)
	}
	if transFrames[2].hdr.Type != mediaframe.TypeEOS || transFrames[2].hdr.Flags&mediaframe.FlagFinalPart == 0 {
		t.Fatalf("transcode seg_idx=1 EOS = %+v, want TypeEOS with FlagFinalPart", transFrames[2].hdr)
	}
	if len(requestedTranscodeSegs) != 1 || requestedTranscodeSegs[0] != 1 {
		t.Fatalf("transcode requested segs = %v, want [1]", requestedTranscodeSegs)
	}

	// 4. seg_idx >= totalSegs emits immediate TypeEOS with FlagFinalPart across all three tiers without invoking transcoder.
	for _, tcCase := range []struct {
		name  string
		query string
	}{
		{"remux", "tier=remux&track=video&seg_idx=2&epoch=6&max_segs=1&skip_init=1"},
		{"hybrid", "tier=hybrid&track=audio-0&profile=audio-aac-2ch&seg_idx=2&epoch=6&max_segs=1&skip_init=1"},
		{"transcode", "tier=transcode&track=video&profile=1080p-h264&seg_idx=2&epoch=6&max_segs=1&skip_init=1"},
	} {
		recEOF := httptest.NewRecorder()
		svc.Handler().ServeHTTP(recEOF, httptest.NewRequest(
			http.MethodGet,
			"/media/v1/assets/721/stream?"+tcCase.query+"&ticket="+tok,
			nil,
		))
		if recEOF.Code != http.StatusOK {
			t.Fatalf("%s out-of-range seg_idx status = %d, want 200", tcCase.name, recEOF.Code)
		}
		eofFrames := readAllMediaFrames(t, recEOF.Body.Bytes())
		if len(eofFrames) != 1 || eofFrames[0].hdr.Type != mediaframe.TypeEOS || eofFrames[0].hdr.Flags&mediaframe.FlagFinalPart == 0 {
			t.Fatalf("%s out-of-range seg_idx frames = %+v, want single TypeEOS with FlagFinalPart", tcCase.name, eofFrames)
		}
	}
	if len(requestedHybridSegs) != 1 || len(requestedTranscodeSegs) != 1 {
		t.Fatalf("out-of-range seg_idx unexpectedly invoked transcoder: hybrid=%v transcode=%v", requestedHybridSegs, requestedTranscodeSegs)
	}

	// 5. Invalid seg_idx returns HTTP 400.
	for _, badQuery := range []string{"seg_idx=-1", "seg_idx=notanint"} {
		recBad := httptest.NewRecorder()
		svc.Handler().ServeHTTP(recBad, httptest.NewRequest(
			http.MethodGet,
			"/media/v1/assets/721/stream?tier=transcode&track=video&profile=1080p-h264&"+badQuery+"&ticket="+tok,
			nil,
		))
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", badQuery, recBad.Code)
		}
	}
}

type decodedMediaFrame struct {
	hdr     mediaframe.Header
	payload []byte
}

func readAllMediaFrames(t *testing.T, data []byte) []decodedMediaFrame {
	t.Helper()
	r := mediaframe.NewReader(bytes.NewReader(data))
	var out []decodedMediaFrame
	for {
		fr, err := r.ReadFrame()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		out = append(out, decodedMediaFrame{hdr: fr.Header, payload: fr.Payload})
	}
}
