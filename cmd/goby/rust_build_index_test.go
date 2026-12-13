package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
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

func TestMockRustBuildIndexHelperProcess(t *testing.T) {
	if os.Getenv("GOBY_TEST_MOCK_BUILD_INDEX_HELPER") != "1" {
		return
	}
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		os.Exit(2)
	}
	defer func() { _ = conn.Close() }()

	hello, files, err := conn.RecvMessage()
	for _, f := range files {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		os.Exit(3)
	}
	if err := conn.Send(helperwire.Message{
		Op:                helperwire.OpReady,
		PID:               os.Getpid(),
		HWBackend:         "none",
		LibavVersion:      "mock",
		SupportedJobs:     []string{helperwire.JobKindBuildIndex},
		MaxConcurrentJobs: 1,
	}); err != nil {
		os.Exit(4)
	}

	for {
		msg, fds, rerr := conn.RecvMessage()
		if rerr != nil {
			os.Exit(0)
		}
		if msg.Op == helperwire.OpShutdown {
			for _, f := range fds {
				_ = f.Close()
			}
			os.Exit(0)
		}
		if msg.Op != helperwire.OpRun || msg.Kind != helperwire.JobKindBuildIndex {
			for _, f := range fds {
				_ = f.Close()
			}
			continue
		}
		var spec media.RustBuildIndexSpec
		_ = json.Unmarshal(msg.Spec, &spec)
		for _, f := range fds {
			_ = f.Close()
		}
		_ = conn.Send(helperwire.Message{
			Op:         helperwire.OpErr,
			ID:         msg.ID,
			JobID:      spec.JobID,
			Code:       "unsupported",
			Message:    "mp4_encrypted",
			FallbackOK: false,
		})
	}
}

func TestRustBuildMediaIndex_UnsupportedMapsToCMAFError(t *testing.T) {
	t.Setenv("GOBY_TEST_MOCK_BUILD_INDEX_HELPER", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	pool := gpupool.New(gpupool.Config{
		HelperBin:      exe,
		HelperArgs:     []string{"-test.run=^TestMockRustBuildIndexHelperProcess$"},
		Lane:           helperwire.LaneBackground,
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		CacheDir:       t.TempDir(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	}()

	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "drm.mp4"), []byte("0123456789abcdef"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer backend.Close()

	_, err = media.RunBuildMediaIndex(ctx, pool, backend, "drm.mp4", 12345, 0, []int{1})
	if !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected cmaf.ErrUnsupported, got %v", err)
	}
	if errors.Is(err, gpupool.ErrFallbackRequired) {
		t.Fatalf("deterministic unsupported error must not wrap ErrFallbackRequired: %v", err)
	}
	if !strings.Contains(err.Error(), "mp4_encrypted") {
		t.Fatalf("expected reason mp4_encrypted in error, got %v", err)
	}
}

func TestRealRustBuildMediaIndexParityAndRemux(t *testing.T) {
	helperBin := strings.TrimSpace(os.Getenv("GOBY_HELPER_BIN"))
	if helperBin == "" {
		t.Skip("set GOBY_HELPER_BIN to run real Rust build_index parity & remux test")
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	// Pick a universally available H.264 encoder (libx264 or openh264) for CMAF-valid fixtures.
	encOut, _ := exec.Command(ffmpegBin, "-hide_banner", "-encoders").CombinedOutput()
	h264Enc := ""
	switch {
	case bytes.Contains(encOut, []byte("libx264")):
		h264Enc = "libx264"
	case bytes.Contains(encOut, []byte("libopenh264")):
		h264Enc = "libopenh264"
	}
	if h264Enc == "" {
		t.Skip("no H.264 encoder available in ffmpeg")
	}

	rootDir := t.TempDir()
	mp4Path := filepath.Join(rootDir, "sample.mp4")
	mkvPath := filepath.Join(rootDir, "sample.mkv")
	srtPath := filepath.Join(rootDir, "sample.srt")
	corruptPath := filepath.Join(rootDir, "corrupt.mkv")

	if err := os.WriteFile(srtPath, []byte("1\n00:00:00,500 --> 00:00:02,000\nHello Rust Indexer\n\n"), 0o600); err != nil {
		t.Fatalf("write srt: %v", err)
	}
	if err := os.WriteFile(corruptPath, []byte("NOT-A-VALID-MEDIA-FILE-AT-ALL-0123456789"), 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}

	// 1. Synthesize MP4 with H.264 + dual AAC audio tracks (English + Japanese).
	mp4Args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=6",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=6",
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
		"-c:v", h264Enc, "-g", "50", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "96k",
		"-metadata:s:a:0", "language=eng",
		"-metadata:s:a:1", "language=jpn",
		"-movflags", "+faststart",
		mp4Path,
	}
	if out, err := exec.Command(ffmpegBin, mp4Args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg mp4: %v\n%s", err, string(out))
	}

	// 2. Synthesize MKV with H.264 + AAC + AC-3 + embedded SRT subtitle track.
	mkvArgs := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=6",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
		"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=6",
		"-i", srtPath,
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0", "-map", "3:s:0",
		"-c:v", h264Enc, "-g", "50", "-pix_fmt", "yuv420p",
		"-c:a:0", "aac", "-b:a:0", "96k",
		"-c:a:1", "ac3", "-b:a:1", "192k",
		"-c:s", "srt",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:0", "title=English AAC",
		"-metadata:s:a:1", "language=zho", "-metadata:s:a:1", "title=Chinese AC3",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "title=English Sub",
		mkvPath,
	}
	if out, err := exec.Command(ffmpegBin, mkvArgs...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg mkv: %v\n%s", err, string(out))
	}

	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer backend.Close()

	pool := gpupool.New(gpupool.Config{
		HelperBin:      helperBin,
		Lane:           helperwire.LaneBackground,
		PoolSize:       1,
		StartupTimeout: 10 * time.Second,
		CancelTimeout:  3 * time.Second,
		CacheDir:       t.TempDir(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start real helper: %v", err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	}()

	verifyParity := func(relPath string, videoIdx int, audioIdxs []int) []byte {
		t.Helper()
		ra, size, err := backend.OpenReaderAt(ctx, relPath)
		if err != nil {
			t.Fatalf("OpenReaderAt(%s): %v", relPath, err)
		}
		defer func() { _ = ra.Close() }()

		goIdx, err := cmaftest.IndexMultiAudio(ra, size, videoIdx, audioIdxs)
		if err != nil {
			t.Fatalf("Go IndexMultiAudio(%s): %v", relPath, err)
		}

		mtimeNS := int64(1735689600_000000000)
		rustBlob, err := media.RunBuildMediaIndex(ctx, pool, backend, relPath, mtimeNS, videoIdx, audioIdxs)
		if err != nil {
			t.Fatalf("Rust media.RunBuildMediaIndex(%s): %v", relPath, err)
		}

		rustIdx, _, err := cmaf.UnmarshalMultiAudioIndex(rustBlob, size)
		if err != nil {
			t.Fatalf("UnmarshalMultiAudioIndex(%s): %v", relPath, err)
		}

		if rustIdx.Container != goIdx.Container {
			t.Fatalf("%s Container: rust=%q go=%q", relPath, rustIdx.Container, goIdx.Container)
		}
		if rustIdx.DurationMS != goIdx.DurationMS || rustIdx.OriginMS != goIdx.OriginMS {
			t.Fatalf("%s Duration/Origin: rust=(%d,%d) go=(%d,%d)",
				relPath, rustIdx.DurationMS, rustIdx.OriginMS, goIdx.DurationMS, goIdx.OriginMS)
		}
		if !reflect.DeepEqual(rustIdx.VideoTrack, goIdx.VideoTrack) {
			t.Fatalf("%s VideoTrack mismatch:\nrust=%+v\ngo  =%+v", relPath, rustIdx.VideoTrack, goIdx.VideoTrack)
		}
		if !reflect.DeepEqual(rustIdx.AudioTracks, goIdx.AudioTracks) {
			t.Fatalf("%s AudioTracks mismatch:\nrust=%+v\ngo  =%+v", relPath, rustIdx.AudioTracks, goIdx.AudioTracks)
		}
		if !reflect.DeepEqual(rustIdx.SubtitleTracks, goIdx.SubtitleTracks) {
			t.Fatalf("%s SubtitleTracks mismatch:\nrust=%+v\ngo  =%+v", relPath, rustIdx.SubtitleTracks, goIdx.SubtitleTracks)
		}
		if !reflect.DeepEqual(rustIdx.Keyframes, goIdx.Keyframes) {
			t.Fatalf("%s Keyframes mismatch: rust=%d go=%d", relPath, len(rustIdx.Keyframes), len(goIdx.Keyframes))
		}
		if rustIdx.GlobalMaxReorderDepth != goIdx.GlobalMaxReorderDepth || rustIdx.VideoReorderShift != goIdx.VideoReorderShift {
			t.Fatalf("%s Reorder mismatch: rust=(%d,%d) go=(%d,%d)",
				relPath, rustIdx.GlobalMaxReorderDepth, rustIdx.VideoReorderShift,
				goIdx.GlobalMaxReorderDepth, goIdx.VideoReorderShift)
		}
		if !bytes.Equal(rustIdx.MKVRawHeader(), goIdx.MKVRawHeader()) {
			t.Fatalf("%s MKVRawHeader mismatch: rust=%d go=%d",
				relPath, len(rustIdx.MKVRawHeader()), len(goIdx.MKVRawHeader()))
		}

		// Verify byte-identical Tier 1 CMAF init.mp4 and seg 0 media segment!
		goVInit, err := goIdx.BuildVideoInitSegment()
		if err != nil {
			t.Fatalf("go BuildVideoInitSegment: %v", err)
		}
		rustVInit, err := rustIdx.BuildVideoInitSegment()
		if err != nil {
			t.Fatalf("rust BuildVideoInitSegment: %v", err)
		}
		if !bytes.Equal(rustVInit, goVInit) {
			t.Fatalf("%s video init.mp4 mismatch", relPath)
		}

		segs := rustIdx.Segments(4000)
		if len(segs) == 0 {
			t.Fatalf("%s expected >=1 segments", relPath)
		}
		goVSeg, err := goIdx.BuildVideoMediaSegment(ra, 1, segs[0])
		if err != nil {
			t.Fatalf("go BuildVideoMediaSegment: %v", err)
		}
		rustVSeg, err := rustIdx.BuildVideoMediaSegment(ra, 1, segs[0])
		if err != nil {
			t.Fatalf("rust BuildVideoMediaSegment: %v", err)
		}
		if !bytes.Equal(rustVSeg, goVSeg) {
			t.Fatalf("%s video seg 0 bytes mismatch (rust=%d go=%d)", relPath, len(rustVSeg), len(goVSeg))
		}

		for aPos := range rustIdx.AudioTracks {
			goAInit, err := goIdx.BuildAudioInitSegment(aPos)
			if err != nil {
				t.Fatalf("go BuildAudioInitSegment(%d): %v", aPos, err)
			}
			rustAInit, err := rustIdx.BuildAudioInitSegment(aPos)
			if err != nil {
				t.Fatalf("rust BuildAudioInitSegment(%d): %v", aPos, err)
			}
			if !bytes.Equal(rustAInit, goAInit) {
				t.Fatalf("%s audio[%d] init.mp4 mismatch", relPath, aPos)
			}
			goASeg, err := goIdx.BuildAudioMediaSegment(ra, aPos, 1, segs[0])
			if err != nil {
				t.Fatalf("go BuildAudioMediaSegment(%d): %v", aPos, err)
			}
			rustASeg, err := rustIdx.BuildAudioMediaSegment(ra, aPos, 1, segs[0])
			if err != nil {
				t.Fatalf("rust BuildAudioMediaSegment(%d): %v", aPos, err)
			}
			if !bytes.Equal(rustASeg, goASeg) {
				t.Fatalf("%s audio[%d] seg 0 bytes mismatch", relPath, aPos)
			}
		}

		if rustIdx.Container == "mkv" {
			var winBuf bytes.Buffer
			if err := cmaf.WriteMKVRawWindow(ctx, ra, rustIdx, 0, 4000, &winBuf); err != nil {
				t.Fatalf("WriteMKVRawWindow from rust index: %v", err)
			}
			if winBuf.Len() == 0 {
				t.Fatal("WriteMKVRawWindow produced empty buffer")
			}
		}

		return rustBlob
	}

	mp4Blob := verifyParity("sample.mp4", 0, []int{1, 2})
	mkvBlob := verifyParity("sample.mkv", 0, []int{1, 2})
	t.Logf("Rust build_index parity PASS: mp4_blob=%dB mkv_blob=%dB", len(mp4Blob), len(mkvBlob))

	// Verify fused Phase 2 probe+build_index executes BOTH in 1 single helper IPC call.
	beforeJobs := pool.Stats().JobsServed
	fusedFacts, fusedBlob, unsupReason, err := media.RunProbeAndBuildMediaIndex(ctx, pool, backend, "sample.mkv", 1735689600_000000000)
	if err != nil {
		t.Fatalf("media.RunProbeAndBuildMediaIndex(sample.mkv): %v", err)
	}
	if pool.Stats().JobsServed != beforeJobs+1 {
		t.Fatalf("expected fused probe+index to consume 1 helper job, got delta=%d", pool.Stats().JobsServed-beforeJobs)
	}
	if unsupReason != "" || len(fusedBlob) == 0 {
		t.Fatalf("expected valid fused MKV index blob, got len=%d reason=%q", len(fusedBlob), unsupReason)
	}
	if fusedFacts.Container != "mkv" || fusedFacts.DurationMS <= 0 || len(fusedFacts.Streams) < 4 {
		t.Fatalf("unexpected fused probe facts: %+v", fusedFacts)
	}
	if _, _, err := cmaf.UnmarshalMultiAudioIndex(fusedBlob, 0); err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex(fusedBlob): %v", err)
	}

	// Corrupt file must deterministically return cmaf.ErrUnsupported (no fallback loop).
	if _, err := media.RunBuildMediaIndex(ctx, pool, backend, "corrupt.mkv", 0, 0, nil); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected cmaf.ErrUnsupported for corrupt.mkv, got %v", err)
	}

	// Verify mediaplane.Service L3 Rust index builder + in-memory PrebuiltInits serving.
	fi, err := os.Stat(mkvPath)
	if err != nil {
		t.Fatalf("stat mkv: %v", err)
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
		RelPath:       "sample.mkv",
		Container:     "mkv",
		FileSize:      fi.Size(),
		MtimeNS:       fi.ModTime().UnixNano(),
		DurationMS:    6000,
		MediaRevision: 1,
		Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 320, Height: 180},
		AudioTracks: []mediaplane.TrackMeta{
			{Index: 1, Codec: "aac", Channels: 1, Language: "eng"},
			{Index: 2, Codec: "ac3", Channels: 1, Language: "zho"},
		},
	}
	resolver := &staticAssetResolver{
		assets:  map[int64]mediaplane.AssetMeta{77: assetMeta},
		backend: backend,
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:   signer,
		Assets:   resolver,
		Segments: segStore,
		Blobs:    blob.NewMemoryStore(),
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	mpSvc.SetMediaIndexBuilder(media.NewRustMediaIndexBuilder(pool))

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
		t.Fatalf("signer.Sign: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/video/init.mp4?ticket="+tok, nil)
	rec := httptest.NewRecorder()
	mpSvc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() < 64 {
		t.Fatalf("remux video/init.mp4 via Rust L3 build_index: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("ftyp")) || !bytes.Contains(rec.Body.Bytes(), []byte("moov")) {
		t.Fatal("remux video/init.mp4 missing ftyp/moov boxes")
	}

	segReq := httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/video/seg/0.m4s?ticket="+tok, nil)
	segRec := httptest.NewRecorder()
	mpSvc.Handler().ServeHTTP(segRec, segReq)
	if segRec.Code != http.StatusOK || segRec.Body.Len() < 64 {
		t.Fatalf("remux video/seg/0.m4s via Rust L3 build_index: status=%d len=%d", segRec.Code, segRec.Body.Len())
	}
	if !bytes.Contains(segRec.Body.Bytes(), []byte("moof")) || !bytes.Contains(segRec.Body.Bytes(), []byte("mdat")) {
		t.Fatal("remux video/seg/0.m4s missing moof/mdat boxes")
	}
}

// testGoMediaIndexBuilder implements mediaplane.MediaIndexBuilder for pure-Go
// cmd/goby unit tests that do not launch a compiled Rust goby-gpu-helper binary.
type testGoMediaIndexBuilder struct{}

var _ mediaplane.MediaIndexBuilder = testGoMediaIndexBuilder{}

func (testGoMediaIndexBuilder) BuildMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
	videoIdx int,
	audioIdxs []int,
) ([]byte, error) {
	ra, size, err := backend.OpenReaderAt(ctx, relPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ra.Close() }()

	opts := cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true}
	blob, err := cmaftest.BuildIndexBlob(ra, size, videoIdx, audioIdxs, sourceMtimeNS, opts)
	if err != nil && len(audioIdxs) > 0 {
		blob, err = cmaftest.BuildIndexBlob(ra, size, videoIdx, nil, sourceMtimeNS, opts)
	}
	return blob, err
}
