package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func findTestCPUWorkerBin() string {
	for _, key := range []string{"GOBY_CPU_WORKER_BIN", "GOBY_TEST_CPU_WORKER_BIN", "GOBY_CPU_HELPER_BIN"} {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}

func startTestRustRemuxEngine(t *testing.T, ctx context.Context) *media.RustRemuxEngine {
	t.Helper()
	workerBin := findTestCPUWorkerBin()
	if workerBin == "" {
		t.Skip("GOBY_CPU_WORKER_BIN not set; skipping real Rust remux worker test")
	}
	pool := gpupool.New(gpupool.Config{
		HelperBin:        workerBin,
		Lane:             helperwire.LaneInteractive,
		PoolSize:         1,
		MaxJobsPerHelper: 256,
		Logger:           slog.Default(),
		AcquireWait:      5 * time.Second,
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close(context.Background()) })
	return media.NewRustRemuxEngine(pool)
}

func TestRustRemuxEngine_CorruptAndL3MissRemux(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	remuxEng := startTestRustRemuxEngine(t, ctx)

	rootDir := t.TempDir()
	corruptPath := filepath.Join(rootDir, "corrupt.mkv")
	if err := os.WriteFile(corruptPath, []byte("not-a-valid-container-payload"), 0o600); err != nil {
		t.Fatalf("write corrupt fixture: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = backend.Close() }()

	corruptFile, err := os.Open(corruptPath)
	if err != nil {
		t.Fatalf("open corrupt.mkv: %v", err)
	}
	_, corruptErr := remuxEng.BuildIndex(ctx, media.RustRemuxInput{File: corruptFile}, 4000, 0, nil)
	_ = corruptFile.Close()
	if corruptErr == nil {
		t.Fatal("expected error building index for corrupt.mkv")
	}

	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found on PATH; skipping real L3 remux check")
	}
	mp4Path := filepath.Join(rootDir, "sample.mp4")
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-c:v", "libx264", "-g", "24", "-keyint_min", "24", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "64k", "-movflags", "+faststart",
		mp4Path,
	)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Skipf("ffmpeg x264 fixture unavailable: %v (%s)", cerr, string(out))
	}

	fi, err := os.Stat(mp4Path)
	if err != nil {
		t.Fatalf("stat sample.mp4: %v", err)
	}
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("ticket.NewSigner: %v", err)
	}
	segStore, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = segStore.Close() }()

	assetMeta := mediaplane.AssetMeta{
		AssetID:       77,
		LibraryID:     1,
		RelPath:       "sample.mp4",
		Container:     "mp4",
		FileSize:      fi.Size(),
		MtimeNS:       fi.ModTime().UnixNano(),
		DurationMS:    2000,
		MediaRevision: 1,
		Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 160, Height: 90},
		AudioTracks: []mediaplane.TrackMeta{
			{Index: 1, Codec: "aac", Channels: 1, Language: "eng"},
		},
	}
	resolver := &staticAssetResolver{
		assets:  map[int64]mediaplane.AssetMeta{77: assetMeta},
		backend: backend,
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		Assets:       resolver,
		Segments:     segStore,
		DerivedBlobs: blob.NewMemoryStore(),
		RemuxEngine:  remuxEng,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	defer func() { _ = mpSvc.Close() }()

	tok, _, err := signer.Sign(ticket.Claims{
		SessionID:      1,
		UserID:         1,
		AssetID:        77,
		MediaRevision:  1,
		AllowedPrefix:  "/media/v1/assets/77/",
		AllowDirect:    true,
		AllowTranscode: true,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("sign ticket: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/video/init.mp4?ticket="+tok, nil)
	rec := httptest.NewRecorder()
	mpSvc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() < 64 {
		t.Fatalf("remux video/init.mp4 via RustRemuxEngine: status=%d len=%d body=%q", rec.Code, rec.Body.Len(), rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("ftyp")) || !bytes.Contains(rec.Body.Bytes(), []byte("moov")) {
		t.Fatal("remux video/init.mp4 missing ftyp/moov boxes")
	}

	segReq := httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/video/seg/0.m4s?ticket="+tok, nil)
	segRec := httptest.NewRecorder()
	mpSvc.Handler().ServeHTTP(segRec, segReq)
	if segRec.Code != http.StatusOK || segRec.Body.Len() < 64 {
		t.Fatalf("remux video/seg/0.m4s via RustRemuxEngine: status=%d len=%d body=%q", segRec.Code, segRec.Body.Len(), segRec.Body.String())
	}
	if !bytes.Contains(segRec.Body.Bytes(), []byte("moof")) || !bytes.Contains(segRec.Body.Bytes(), []byte("mdat")) {
		t.Fatal("remux video/seg/0.m4s missing moof/mdat boxes")
	}
}

// testStubRemuxEngine provides a lightweight in-memory mediaplane.RemuxEngine
// for pure-Go cmd/goby unit tests without requiring a compiled Linux worker.
type testStubRemuxEngine struct {
	idx *mediaplane.RemuxIndex
}

var _ mediaplane.RemuxEngine = (*testStubRemuxEngine)(nil)

func newTestStubRemuxEngine() *testStubRemuxEngine {
	return &testStubRemuxEngine{
		idx: &mediaplane.RemuxIndex{
			Container:        "mp4",
			DurationMS:       8000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack: &mediaplane.RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   1000,
				Width:       1280,
				Height:      720,
				CodecConfig: makeSampleAVCC(),
			},
			AudioTracks: []mediaplane.RemuxAudioTrack{{
				StreamIndex: 1,
				Codec:       "aac",
				CMAFMuxable: true,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				SampleSize:  16,
				Language:    "eng",
				CodecConfig: []byte{0x11, 0x90},
			}},
			Segments: []mediaplane.RemuxSegmentEntry{
				{Index: 0, StartMS: 0, EndMS: 4000, KeyframeTimeMS: 0, StartSample: 0, EndSample: 4},
				{Index: 1, StartMS: 4000, EndMS: 8000, KeyframeTimeMS: 4000, StartSample: 4, EndSample: 8},
			},
		},
	}
}

func (e *testStubRemuxEngine) BuildIndex(_ context.Context, _ mediaplane.RemuxInput, _ int64, _ int, _ []int) (*mediaplane.RemuxIndex, error) {
	return e.idx, nil
}

func (e *testStubRemuxEngine) BuildInit(_ context.Context, _ mediaplane.RemuxInput, streamIdx int) ([]byte, error) {
	if e.idx.VideoTrack != nil && streamIdx == e.idx.VideoStreamIndex {
		return cmaftest.BuildInitSegment([]cmaf.TrackConfig{*e.idx.VideoTrackConfig()})
	}
	for _, a := range e.idx.AudioTrackMetas() {
		if a.ContainerTrackIndex == streamIdx {
			return cmaftest.BuildInitSegment([]cmaf.TrackConfig{a.Config})
		}
	}
	return nil, errors.New("track not found")
}

func (e *testStubRemuxEngine) buildSeg(req mediaplane.RemuxSegmentRequest) ([]byte, mediaplane.RemuxSegmentResult, error) {
	durMS := max(int64(1), req.EndMS-req.StartMS)
	var track cmaf.SegmentTrack
	if e.idx.VideoTrack != nil && req.StreamIndex == e.idx.VideoStreamIndex {
		track = cmaf.SegmentTrack{
			TrackID:             1,
			Codec:               cmaf.CodecH264,
			Timescale:           1000,
			BaseMediaDecodeTime: uint64(max(int64(0), req.StartMS)),
			Samples:             []cmaf.Sample{{Data: []byte{0, 0, 0, 2, 0x65, 0x88}, Duration: uint32(durMS), IsSync: true}},
		}
	} else {
		track = cmaf.SegmentTrack{
			TrackID:             1,
			Codec:               cmaf.CodecAAC,
			Timescale:           48000,
			BaseMediaDecodeTime: uint64(max(int64(0), req.StartMS)) * 48,
			Samples:             []cmaf.Sample{{Data: []byte{0x21, 0x10, 0x04, 0x60}, Duration: uint32(durMS * 48), IsSync: true}},
		}
	}
	seg, err := cmaftest.BuildMediaSegment(max(req.SequenceNumber, uint32(1)), []cmaf.SegmentTrack{track})
	if err != nil {
		return nil, mediaplane.RemuxSegmentResult{}, err
	}
	return seg, mediaplane.RemuxSegmentResult{
		BytesWritten:       int64(len(seg)),
		ArenaOffset:        req.ArenaOffset,
		FragmentCount:      1,
		SampleCount:        1,
		BaseDecodeTime:     track.BaseMediaDecodeTime,
		Timescale:          track.Timescale,
		NextSequenceNumber: max(req.SequenceNumber, uint32(1)) + 1,
	}, nil
}

func (e *testStubRemuxEngine) RemuxSegment(_ context.Context, _ mediaplane.RemuxInput, req mediaplane.RemuxSegmentRequest) ([]byte, mediaplane.RemuxSegmentResult, error) {
	return e.buildSeg(req)
}

func (e *testStubRemuxEngine) RemuxSegmentToArena(_ context.Context, _ mediaplane.RemuxInput, req mediaplane.RemuxSegmentRequest, arena *segcache.ArenaFile) (mediaplane.RemuxSegmentResult, error) {
	seg, res, err := e.buildSeg(req)
	if err != nil {
		return mediaplane.RemuxSegmentResult{}, err
	}
	if _, err := arena.File().WriteAt(seg, req.ArenaOffset); err != nil {
		return mediaplane.RemuxSegmentResult{}, err
	}
	return res, nil
}

func (e *testStubRemuxEngine) RemuxRawAudio(context.Context, mediaplane.RemuxInput, mediaplane.RemuxRawAudioRequest) ([]byte, mediaplane.RemuxRawAudioResult, error) {
	return nil, mediaplane.RemuxRawAudioResult{}, cmaf.ErrUnsupported
}

func (e *testStubRemuxEngine) RemuxRawAudioToArena(context.Context, mediaplane.RemuxInput, mediaplane.RemuxRawAudioRequest, *segcache.ArenaFile) (mediaplane.RemuxRawAudioResult, error) {
	return mediaplane.RemuxRawAudioResult{}, cmaf.ErrUnsupported
}

func (e *testStubRemuxEngine) ExtractTextSubtitles(context.Context, mediaplane.RemuxInput, int, string, int64, int64) (mediaplane.ExtractTextSubsResult, error) {
	return mediaplane.ExtractTextSubsResult{}, cmaf.ErrUnsupported
}

func (e *testStubRemuxEngine) ExtractPGSWindow(context.Context, mediaplane.RemuxInput, int, int64, int64) (mediaplane.ExtractPGSWindowResult, error) {
	return mediaplane.ExtractPGSWindowResult{}, cmaf.ErrUnsupported
}
