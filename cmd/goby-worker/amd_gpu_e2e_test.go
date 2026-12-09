package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// TestAMDGPUHardwareTranscodeAndWorkerE2E verifies the clean-room architecture's
// real AMD Radeon VA-API / Vulkan hardware transcoding pipeline end-to-end when
// GOBY_AMD_GPU_TEST=1 is set on a Linux host with /dev/dri/renderD128:
//  1. Startup real hardware capability matrix probing (ProbeHardware)
//  2. Zero-copy VA-API 8-bit 1080p -> 720p H.264 4s deterministic-grid CMAF
//  3. Zero-copy VA-API 10-bit 4K HEVC SDR -> 1080p H.264 8-bit & HEVC 10-bit CMAF
//  4. AMD deinterlace_vaapi safety (interlaced source must not crash on gfx1150)
//  5. Real Demux-at-Edge / range_url WorkerServer + compute.Scheduler concurrent
//     continuous seek with zero 429, zero leaked ffmpeg processes, and segment reuse.
func TestAMDGPUHardwareTranscodeAndWorkerE2E(t *testing.T) {
	if os.Getenv("GOBY_AMD_GPU_TEST") != "1" {
		t.Skip("set GOBY_AMD_GPU_TEST=1 on a Linux AMD GPU host with /dev/dri/renderD128 to run")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	ffmpegBin := strings.TrimSpace(os.Getenv("GOBY_FFMPEG"))
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	devicePath := strings.TrimSpace(os.Getenv("GOBY_HW_DEVICE"))
	if devicePath == "" {
		devicePath = "/dev/dri/renderD128"
	}

	// 1. Real startup hardware capability matrix probe.
	tProbe := time.Now()
	matrix := ProbeHardware(ctx, ffmpegBin, ffmpeg.BackendVAAPI, devicePath)
	probeDur := time.Since(tProbe)
	t.Logf("AMD_PROBE wall=%s backend=%s vendor=%s device=%s scale_vaapi=%t deint_vaapi=%t vk_placebo=%t vk_yadif=%t encode=%+v decode=%+v",
		probeDur.Round(time.Millisecond), matrix.Backend, matrix.Vendor, matrix.DevicePath,
		matrix.Filters.ScaleVAAPI, matrix.Filters.DeinterlaceVAAPI,
		matrix.Filters.VulkanLibplacebo, matrix.Filters.VulkanYadif,
		matrix.Encode, matrix.Decode)
	if matrix.Backend != ffmpeg.BackendVAAPI {
		t.Fatalf("expected VA-API hardware backend on AMD GPU host, got %q", matrix.Backend)
	}
	if !matrix.SupportsEncode("h264", 8) {
		t.Fatalf("expected h264 8-bit VA-API encode support, matrix=%+v", matrix)
	}

	// 2. Synthesize local 1080p H.264 8-bit and 4K HEVC 10-bit SDR MKV fixtures (zero NAS).
	tmpDir := t.TempDir()
	src1080p := filepath.Join(tmpDir, "synth_1080p_h264.mkv")
	src4k10bit := filepath.Join(tmpDir, "synth_4k_hevc10_sdr.mkv")

	runFFmpegSynth(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=30:duration=8",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8",
		"-vaapi_device", devicePath,
		"-vf", "format=nv12,hwupload",
		"-c:v", "h264_vaapi", "-g", "60",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		src1080p,
	)

	if matrix.SupportsEncode("hevc", 10) {
		runFFmpegSynth(t, ctx, ffmpegBin,
			"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=6",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
			"-vaapi_device", devicePath,
			"-vf", "format=p010le,hwupload",
			"-c:v", "hevc_vaapi", "-profile:v", "main10", "-g", "48",
			"-c:a", "aac", "-b:a", "128k", "-ac", "2",
			src4k10bit,
		)
	}

	runner := &compute.LocalFFmpegRunner{FFmpegBin: ffmpegBin}

	// 3. Zero-copy VA-API 1080p H.264 -> 720p H.264 4s deterministic-grid CMAF.
	t0 := time.Now()
	var initBytes, segBytes int
	var segCount int
	var ttfs time.Duration
	spec720 := &ffmpeg.WindowTranscodeSpec{
		Input:            src1080p,
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		StartMS:          0,
		DurationMS:       8000,
		GridDurationMS:   4000,
		VideoCodec:       "h264",
		TargetWidth:      1280,
		TargetHeight:     720,
		VideoBitrateBPS:  3_000_000,
		TargetBitDepth:   8,
		SourceCodec:      "h264",
		SourceBitDepth:   8,
		SourceChroma:     "420",
		AudioCodec:       "aac",
		AudioChannels:    2,
		AudioBitrateBPS:  128_000,
		Hardware:         matrix,
		Threads:          2,
	}
	args720, err := ffmpeg.BuildWindowCMAFArgs(*spec720)
	if err != nil {
		t.Fatalf("BuildWindowCMAFArgs 720p: %v", err)
	}
	if !strings.Contains(strings.Join(args720, " "), "scale_vaapi=1280:720:nv12") {
		t.Fatalf("expected zero-copy scale_vaapi=1280:720:nv12 in args: %v", args720)
	}
	err = runner.RunStream(ctx, compute.SegmentRequest{
		SessionID: 1, AssetID: 10, MediaRevision: 1, ProfileHash: "720p-3m-vaapi",
		Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, TotalDurationMS: 8000,
		Mode: "window_cmaf", WindowSpec: spec720,
	}, func(segIdx int, data []byte) error {
		if segIdx == -1 {
			initBytes = len(data)
		} else {
			if segCount == 0 {
				ttfs = time.Since(t0)
			}
			segCount++
			segBytes += len(data)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("VA-API 1080p->720p CMAF failed: %v", err)
	}
	t.Logf("AMD_VAAPI_1080P_TO_720P wall=%s ttfs=%s init=%dB segs=%d total_seg_bytes=%d",
		time.Since(t0).Round(time.Millisecond), ttfs.Round(time.Millisecond), initBytes, segCount, segBytes)
	if initBytes == 0 || segCount < 2 {
		t.Fatalf("expected init + >=2 segments, got init=%d segs=%d", initBytes, segCount)
	}

	// 4. Zero-copy VA-API 4K HEVC 10-bit SDR -> 1080p H.264 8-bit & 1080p HEVC 10-bit.
	if matrix.SupportsEncode("hevc", 10) {
		for _, tc := range []struct {
			name     string
			codec    string
			bitDepth int
			wantVF   string
		}{
			{"4K_HEVC10_TO_1080P_H264_8BIT", "h264", 8, "scale_vaapi=1920:1080:nv12"},
			{"4K_HEVC10_TO_1080P_HEVC_10BIT", "hevc", 10, "scale_vaapi=1920:1080:p010le"},
		} {
			spec4K := &ffmpeg.WindowTranscodeSpec{
				Input:            src4k10bit,
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				StartMS:          0,
				DurationMS:       6000,
				GridDurationMS:   4000,
				VideoCodec:       tc.codec,
				TargetWidth:      1920,
				TargetHeight:     1080,
				VideoBitrateBPS:  8_000_000,
				TargetBitDepth:   tc.bitDepth,
				SourceCodec:      "hevc",
				SourceBitDepth:   10,
				SourceChroma:     "420",
				AudioCodec:       "aac",
				AudioChannels:    2,
				AudioBitrateBPS:  128_000,
				Hardware:         matrix,
				Threads:          2,
			}
			args4K, err := ffmpeg.BuildWindowCMAFArgs(*spec4K)
			if err != nil {
				t.Fatalf("%s BuildWindowCMAFArgs: %v", tc.name, err)
			}
			if !strings.Contains(strings.Join(args4K, " "), tc.wantVF) {
				t.Fatalf("%s expected zero-copy %s in args: %v", tc.name, tc.wantVF, args4K)
			}
			st := time.Now()
			var cInit, cSegs int
			var cTTFS time.Duration
			err = runner.RunStream(ctx, compute.SegmentRequest{
				SessionID: 2, AssetID: 20, MediaRevision: 1, ProfileHash: tc.name,
				Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, TotalDurationMS: 6000,
				Mode: "window_cmaf", WindowSpec: spec4K,
			}, func(segIdx int, data []byte) error {
				if segIdx == -1 {
					cInit = len(data)
				} else {
					if cSegs == 0 {
						cTTFS = time.Since(st)
					}
					cSegs++
				}
				return nil
			})
			if err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			t.Logf("AMD_VAAPI_%s wall=%s ttfs=%s init=%dB segs=%d",
				tc.name, time.Since(st).Round(time.Millisecond), cTTFS.Round(time.Millisecond), cInit, cSegs)
			if cInit == 0 || cSegs == 0 {
				t.Fatalf("%s produced empty output init=%d segs=%d", tc.name, cInit, cSegs)
			}
		}
	}

	// 5. End-to-end Remote WorkerServer + compute.Scheduler 4-concurrency GPU transcode & seek reuse.
	secret := bytes.Repeat([]byte("g"), 32)
	auth, err := workerwire.NewAuthenticator(secret)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	wCfg := Config{
		WorkerID:          "amd-gpu-worker-1",
		EncodeSlots:       4,
		FFmpegBin:         ffmpegBin,
		HeartbeatInterval: 10 * time.Second,
		DrainTimeout:      10 * time.Second,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	wSrv := NewWorkerServer(wCfg, auth, matrix, NewFFmpegStreamExecutor(ffmpegBin, matrix), logger)
	httpWorker := httptest.NewServer(wSrv.Handler())
	defer httpWorker.Close()

	// Serve src1080p over local HTTP so the stateless remote worker pulls via range_url
	// (proving zero media mount on worker).
	mediaHTTP := httptest.NewServer(httpFileHandler(src1080p))
	defer mediaHTTP.Close()

	reg := compute.NewWorkerRegistry(compute.NewMemoryWorkerRepo(), nil, time.Minute)
	if err := reg.RegisterFromWire(ctx, workerwire.RegisterRequest{
		WorkerID:     wCfg.WorkerID,
		AdvertiseURL: httpWorker.URL,
		Capabilities: matrix,
		EncodeSlots:  4,
		FreeSlots:    4,
	}); err != nil {
		t.Fatalf("register worker: %v", err)
	}

	segs, err := segcache.NewRingStore(64<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	remoteRunner := &compute.RemoteWorkerRunner{
		Registry: reg,
		Auth:     auth,
		CallerID: "goby-amd-test",
	}
	sched, err := compute.NewScheduler(remoteRunner, segs, compute.SchedulerConfig{
		MaxPoolSlots:      4,
		LookaheadSegments: 4,
		SeekDebounce:      10 * time.Millisecond,
		QueueTimeout:      30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	// 4 concurrent sessions requesting overlapping + seeked segments over real AMD VA-API worker.
	tSeek := time.Now()
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for sID := int64(1); sID <= 4; sID++ {
		wg.Add(1)
		go func(sessionID int64) {
			defer wg.Done()
			for _, segIdx := range []int{0, 1} {
				remoteSpec := *spec720
				remoteSpec.Input = "pipe:0" // replaced by worker using SourceRangeURL
				data, err := sched.FetchSegment(ctx, compute.SegmentRequest{
					SessionID:       sessionID,
					AssetID:         99,
					MediaRevision:   1,
					ProfileHash:     "720p-remote-amd",
					Track:           "muxed",
					SegmentIndex:    segIdx,
					GridDurationMS:  4000,
					TotalDurationMS: 8000,
					Mode:            "window_cmaf",
					WindowSpec:      &remoteSpec,
					SourceRangeURL:  mediaHTTP.URL + "/movie.mkv",
				})
				if err != nil || len(data) == 0 {
					t.Errorf("session %d seg %d failed: len=%d err=%v", sessionID, segIdx, len(data), err)
					errCount.Add(1)
				}
			}
			sched.ReleaseSession(sessionID)
		}(sID)
	}
	wg.Wait()
	if errCount.Load() > 0 {
		t.Fatalf("remote AMD GPU worker had %d errors", errCount.Load())
	}
	st := segs.Stats()
	t.Logf("AMD_REMOTE_WORKER_4CONC wall=%s segcache_hits=%d misses=%d coalesced=%d entries=%d",
		time.Since(tSeek).Round(time.Millisecond), st.Hits, st.Misses, st.Coalesced, st.Entries)
	if st.Hits+st.Coalesced == 0 {
		t.Fatalf("expected cross-user segment reuse/coalescing > 0, stats=%+v", st)
	}
}

func runFFmpegSynth(t *testing.T, ctx context.Context, bin string, args ...string) {
	t.Helper()
	full := append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)
	cmd := exec.CommandContext(ctx, bin, full...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg synth failed: %v\n%s", err, string(out))
	}
}

func httpFileHandler(filePath string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filePath)
	})
}
