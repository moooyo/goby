package compute

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/storage"
)

// TestRealWorkerEndToEnd_SlabAndTranscode exercises the real built Rust
// goby-cpu-worker and goby-video-worker binaries end-to-end when
// GOBY_REAL_VIDEO_WORKER (and sibling goby-cpu-worker) and GOBY_REAL_TEST_MP4
// are provided (used during Linux test-env verification).
func TestRealWorkerEndToEnd_SlabAndTranscode(t *testing.T) {
	videoBin := os.Getenv("GOBY_REAL_VIDEO_WORKER")
	if videoBin == "" {
		t.Skip("GOBY_REAL_VIDEO_WORKER not set; skipping real Rust worker E2E")
	}
	testMP4 := os.Getenv("GOBY_REAL_TEST_MP4")
	if testMP4 == "" {
		t.Skip("GOBY_REAL_TEST_MP4 not set; skipping real Rust worker E2E")
	}

	sw := hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
	rt := BuildHelperPoolsAndRunner(HelperRuntimeConfig{
		NodeID:        "real-e2e",
		HelperBin:     videoBin,
		LocalHardware: &sw,
		GPUCacheDir:   t.TempDir(),
		WarmPoolSize:  1,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rt.Start(ctx)
	defer func() { _ = rt.Close(context.Background()) }()

	// 1. resize_image over resident memfd slab IPC on CPUPool.
	img := image.NewRGBA(image.Rect(0, 0, 128, 128))
	for y := range 128 {
		for x := range 128 {
			img.Set(x, y, color.RGBA{R: uint8(x * 2), G: uint8(y * 2), B: 180, A: 255})
		}
	}
	var srcJPEG bytes.Buffer
	if err := jpeg.Encode(&srcJPEG, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode synthetic JPEG: %v", err)
	}
	resized, ct, err := media.ResizeImage(ctx, rt.CPUPool, srcJPEG.Bytes(), 64, 64, 80, "jpeg")
	if err != nil {
		t.Fatalf("ResizeImage (slab): %v", err)
	}
	if ct != "image/jpeg" || len(resized) < 100 || resized[0] != 0xff || resized[1] != 0xd8 {
		t.Fatalf("unexpected resized JPEG: ct=%q len=%d", ct, len(resized))
	}
	if got := rt.CPUPool.Stats().SlabJobsServed; got < 1 {
		t.Fatalf("expected SlabJobsServed >= 1 after ResizeImage, got %d", got)
	}

	// 2. subset_font over resident memfd slab IPC when a system TTF is available.
	for _, fontPath := range []string{
		os.Getenv("GOBY_TEST_TTF"),
		"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		"/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
	} {
		if fontPath == "" {
			continue
		}
		rawFont, ferr := os.ReadFile(fontPath)
		if ferr != nil {
			continue
		}
		beforeSlab := rt.CPUPool.Stats().SlabJobsServed
		sub, subCT, serr := media.SubsetFont(ctx, rt.CPUPool, rawFont, 0, []uint32{'H', 'e', 'l', 'o', ' '}, "woff2")
		if serr != nil {
			t.Fatalf("SubsetFont (slab): %v", serr)
		}
		if len(sub) == 0 || len(sub) >= len(rawFont) || subCT == "" {
			t.Fatalf("unexpected SubsetFont output: len=%d (orig=%d) ct=%q", len(sub), len(rawFont), subCT)
		}
		if after := rt.CPUPool.Stats().SlabJobsServed; after <= beforeSlab {
			t.Fatalf("expected SlabJobsServed to increment after SubsetFont (before=%d after=%d)", beforeSlab, after)
		}
		break
	}

	// 3. probe over resident memfd slab IPC (using MemoryBackend so input is small io.Reader).
	mp4Bytes, err := os.ReadFile(testMP4)
	if err != nil {
		t.Fatalf("read test MP4: %v", err)
	}
	memBE, err := storage.NewMemoryBackendFromMap(map[string][]byte{"clip.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	beforeProbeSlab := rt.CPUPool.Stats().SlabJobsServed
	prober := media.NewRustMediaProber(rt.CPUPool, nil, nil)
	facts, err := prober.Probe(ctx, memBE, "clip.mp4")
	if err != nil {
		t.Fatalf("RustMediaProber.Probe (slab): %v", err)
	}
	if facts.Container != "mp4" || len(facts.Streams) < 2 {
		t.Fatalf("unexpected probe facts: %+v", facts)
	}
	if after := rt.CPUPool.Stats().SlabJobsServed; after <= beforeProbeSlab {
		t.Fatalf("expected SlabJobsServed to increment after MemoryBackend Probe (before=%d after=%d)", beforeProbeSlab, after)
	}

	// 4. audio_cmaf on CPUPool (verifying lazy cpu-audio thread spawn on the same multiplexed pool!).
	hr := rt.Runner.(*HelperPoolRunner)
	var audioInit, audioMedia int
	if err := hr.RunStreamFrames(ctx, SegmentRequest{
		SessionID:      1,
		AssetID:        1,
		MediaRevision:  1,
		ProfileHash:    "audio-aac",
		Track:          "audio-0",
		SegmentIndex:   0,
		GridDurationMS: 2000,
		Mode:           ModeAudioCMAF,
		AudioSpec: &hwspec.AudioTranscodeSpec{
			Input:             testMP4,
			AudioStreamIndex:  1,
			AudioCodec:        "aac",
			Channels:          2,
			BitrateBPS:        128_000,
			SampleRate:        48_000,
			SegmentDurationMS: 2000,
			DurationMS:        2000,
		},
		MaxBatchSegments: 1,
	}, func(segIdx int, hdr mediaframe.Header, payload []byte, isFinal bool) error {
		if segIdx == -1 && len(payload) > 0 {
			audioInit += len(payload)
		} else if segIdx >= 0 && len(payload) > 0 {
			audioMedia += len(payload)
		}
		return nil
	}); err != nil {
		t.Fatalf("audio_cmaf on multiplexed CPUPool failed: %v", err)
	}
	if audioInit == 0 || audioMedia == 0 {
		t.Fatalf("audio_cmaf emitted empty segments: init=%d media=%d", audioInit, audioMedia)
	}

	// 5. window_cmaf on isolated VideoPool (`goby-video-worker`).
	var videoInit, videoMedia int
	if err := hr.RunStreamFrames(ctx, SegmentRequest{
		SessionID:      1,
		AssetID:        1,
		MediaRevision:  1,
		ProfileHash:    "video-h264",
		Track:          "video",
		SegmentIndex:   0,
		GridDurationMS: 2000,
		Mode:           ModeWindowCMAF,
		WindowSpec: &hwspec.WindowTranscodeSpec{
			Input:            testMP4,
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			TargetWidth:      160,
			TargetHeight:     120,
			VideoBitrateBPS:  300_000,
			GridDurationMS:   2000,
			DurationMS:       2000,
			Threads:          1,
			Hardware:         sw,
		},
		MaxBatchSegments: 1,
	}, func(segIdx int, hdr mediaframe.Header, payload []byte, isFinal bool) error {
		if segIdx == -1 && len(payload) > 0 {
			videoInit += len(payload)
		} else if segIdx >= 0 && len(payload) > 0 {
			videoMedia += len(payload)
		}
		return nil
	}); err != nil {
		t.Fatalf("window_cmaf on VideoPool failed: %v", err)
	}
	if videoInit == 0 || videoMedia == 0 {
		t.Fatalf("window_cmaf emitted empty segments: init=%d media=%d", videoInit, videoMedia)
	}

	t.Logf("E2E OK: cpuBin=%s slabJobs=%d audio=(init=%dB media=%dB) video=(init=%dB media=%dB)",
		filepath.Base(rt.CPUWorkerBin), rt.CPUPool.Stats().SlabJobsServed, audioInit, audioMedia, videoInit, videoMedia)
}
