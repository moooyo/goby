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
