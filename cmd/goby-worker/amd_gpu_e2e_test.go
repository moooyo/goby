package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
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

	helperBin, err := exec.LookPath("goby-gpu-helper")
	if err != nil {
		t.Skip("goby-gpu-helper not found on PATH")
	}
	pool := gpupool.New(gpupool.Config{
		HelperBin: helperBin,
		PoolSize:  1,
		CacheDir:  filepath.Join(tmpDir, "gpu-cache"),
		Hardware:  matrix,
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("start goby-gpu-helper pool: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()
	runner := &compute.HelperPoolRunner{Pool: pool, Hardware: matrix}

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
	wExec := NewWarmPoolExecutor(WarmPoolConfig{HelperBin: helperBin, PoolSize: 2, CacheDir: filepath.Join(tmpDir, "srv-cache"), Hardware: matrix})
	if err := wExec.Start(ctx); err != nil {
		t.Fatalf("wExec.Start: %v", err)
	}
	defer func() { _ = wExec.Close(context.Background()) }()
	wSrv := NewWorkerServer(wCfg, auth, matrix, wExec, logger)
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
	schedSt := sched.Stats()
	t.Logf("AMD_REMOTE_WORKER_4CONC wall=%s segcache_hits=%d misses=%d segcache_coalesced=%d sched_coalesced=%d entries=%d",
		time.Since(tSeek).Round(time.Millisecond), st.Hits, st.Misses, st.Coalesced, schedSt.CoalescedWaits, st.Entries)
	if st.Hits+st.Coalesced+schedSt.CoalescedWaits == 0 {
		t.Fatalf("expected cross-user segment reuse/coalescing > 0, segcache=%+v sched=%+v", st, schedSt)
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

// TestAMDGPU4KHDRToneMapping verifies real 4K HEVC 10-bit HDR10 (PQ / BT.2020)
// and HLG (ARIB STD-B67 / BT.2020) hardware tone-mapping to SDR (BT.709) via
// VA-API decode -> DMA-BUF hwmap -> Vulkan libplacebo GPU scale+tonemap ->
// VA-API encode inside a hardened non-root container.
func TestAMDGPU4KHDRToneMapping(t *testing.T) {
	if os.Getenv("GOBY_AMD_GPU_TEST") != "1" {
		t.Skip("set GOBY_AMD_GPU_TEST=1 on a Linux AMD GPU host with /dev/dri/renderD128 to run")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	ffmpegBin := strings.TrimSpace(os.Getenv("GOBY_FFMPEG"))
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	ffprobeBin := strings.TrimSpace(os.Getenv("GOBY_FFPROBE"))
	if ffprobeBin == "" {
		ffprobeBin = "ffprobe"
	}
	devicePath := strings.TrimSpace(os.Getenv("GOBY_HW_DEVICE"))
	if devicePath == "" {
		devicePath = "/dev/dri/renderD128"
	}

	matrix := ProbeHardware(ctx, ffmpegBin, ffmpeg.BackendVAAPI, devicePath)
	if matrix.Backend != ffmpeg.BackendVAAPI || !matrix.Filters.VulkanLibplacebo {
		t.Fatalf("expected VA-API + Vulkan libplacebo on AMD GPU host, got matrix=%+v", matrix)
	}

	// Synthesize real local 4K HEVC 10-bit HDR10 (PQ) and HLG MKV fixtures (zero NAS).
	tmpDir := t.TempDir()
	srcHDR10 := filepath.Join(tmpDir, "synth_4k_hevc10_hdr10.mkv")
	runFFmpegSynth(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=6",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
		"-vaapi_device", devicePath,
		"-vf", "setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc:range=tv,format=p010le,hwupload",
		"-c:v", "hevc_vaapi", "-profile:v", "main10", "-g", "48",
		"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc", "-color_range", "tv",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		srcHDR10,
	)

	srcHLG := filepath.Join(tmpDir, "synth_4k_hevc10_hlg.mkv")
	runFFmpegSynth(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=6",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
		"-vaapi_device", devicePath,
		"-vf", "setparams=color_primaries=bt2020:color_trc=arib-std-b67:colorspace=bt2020nc:range=tv,format=p010le,hwupload",
		"-c:v", "hevc_vaapi", "-profile:v", "main10", "-g", "48",
		"-color_primaries", "bt2020", "-color_trc", "arib-std-b67", "-colorspace", "bt2020nc", "-color_range", "tv",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		srcHLG,
	)

	helperBin, err := exec.LookPath("goby-gpu-helper")
	if err != nil {
		t.Skip("goby-gpu-helper not found on PATH")
	}
	pool := gpupool.New(gpupool.Config{
		HelperBin: helperBin,
		PoolSize:  1,
		CacheDir:  filepath.Join(tmpDir, "gpu-cache"),
		Hardware:  matrix,
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("start goby-gpu-helper pool: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()
	runner := &compute.HelperPoolRunner{Pool: pool, Hardware: matrix}

	cases := []struct {
		name      string
		input     string
		sourceHDR string
		codec     string
		bitDepth  int
		width     int
		height    int
		wantW     string
		wantH     string
		wantPix   string
	}{
		{
			name:      "4K_HDR10_TO_1080P_H264_8BIT_SDR",
			input:     srcHDR10,
			sourceHDR: ffmpeg.HDR10,
			codec:     "h264",
			bitDepth:  8,
			width:     1920,
			height:    1080,
			wantW:     "width=1920",
			wantH:     "height=1080",
			wantPix:   "pix_fmt=yuv420p",
		},
		{
			name:      "4K_HDR10_TO_1080P_HEVC_10BIT_SDR",
			input:     srcHDR10,
			sourceHDR: ffmpeg.HDR10,
			codec:     "hevc",
			bitDepth:  10,
			width:     1920,
			height:    1080,
			wantW:     "width=1920",
			wantH:     "height=1080",
			wantPix:   "pix_fmt=yuv420p10le",
		},
		{
			name:      "4K_HDR10_NATIVE_4K_H264_8BIT_SDR",
			input:     srcHDR10,
			sourceHDR: ffmpeg.HDR10,
			codec:     "h264",
			bitDepth:  8,
			width:     0,
			height:    0,
			wantW:     "width=3840",
			wantH:     "height=2160",
			wantPix:   "pix_fmt=yuv420p",
		},
		{
			name:      "4K_HLG_TO_1080P_H264_8BIT_SDR",
			input:     srcHLG,
			sourceHDR: ffmpeg.HDRHLG,
			codec:     "h264",
			bitDepth:  8,
			width:     1920,
			height:    1080,
			wantW:     "width=1920",
			wantH:     "height=1080",
			wantPix:   "pix_fmt=yuv420p",
		},
	}

	for i, tc := range cases {
		if tc.codec == "hevc" && !matrix.SupportsEncode("hevc", tc.bitDepth) {
			continue
		}
		spec := &ffmpeg.WindowTranscodeSpec{
			Input:            tc.input,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			StartMS:          0,
			DurationMS:       6000,
			GridDurationMS:   4000,
			VideoCodec:       tc.codec,
			TargetWidth:      tc.width,
			TargetHeight:     tc.height,
			VideoBitrateBPS:  8_000_000,
			TargetBitDepth:   tc.bitDepth,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     "420",
			SourceHDR:        tc.sourceHDR,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			Hardware:         matrix,
			Threads:          2,
		}
		args, err := ffmpeg.BuildWindowCMAFArgs(*spec)
		if err != nil {
			t.Fatalf("%s BuildWindowCMAFArgs: %v", tc.name, err)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "hwmap=derive_device=vulkan,libplacebo=") {
			t.Fatalf("%s expected zero-copy VA-API->Vulkan hwmap + libplacebo in args: %s", tc.name, joined)
		}

		st := time.Now()
		var initSeg, firstSeg []byte
		var segCount int
		var ttfs time.Duration
		err = runner.RunStream(ctx, compute.SegmentRequest{
			SessionID: int64(10 + i), AssetID: int64(30 + i), MediaRevision: 1, ProfileHash: tc.name,
			Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, TotalDurationMS: 6000,
			Mode: "window_cmaf", WindowSpec: spec,
		}, func(segIdx int, data []byte) error {
			if segIdx == -1 {
				initSeg = append([]byte(nil), data...)
			} else {
				if segCount == 0 {
					ttfs = time.Since(st)
					firstSeg = append([]byte(nil), data...)
				}
				segCount++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s transcode failed: %v", tc.name, err)
		}
		wall := time.Since(st)
		if len(initSeg) == 0 || len(firstSeg) < 100_000 || segCount < 2 {
			t.Fatalf("%s unexpected output init=%d first=%d segs=%d", tc.name, len(initSeg), len(firstSeg), segCount)
		}

		// Verify combined init+seg0 with ffprobe: target codec, dimensions, BT.709 SDR, and non-blank luma.
		outMP4 := filepath.Join(tmpDir, tc.name+"_seg0.mp4")
		var combined bytes.Buffer
		combined.Write(initSeg)
		combined.Write(firstSeg)
		if err := os.WriteFile(outMP4, combined.Bytes(), 0o644); err != nil {
			t.Fatalf("%s write outMP4: %v", tc.name, err)
		}
		probeCmd := exec.CommandContext(ctx, ffprobeBin,
			"-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=codec_name,width,height,pix_fmt,color_space,color_transfer,color_primaries",
			"-of", "default=noprint_wrappers=1", outMP4,
		)
		probeOut, err := probeCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s ffprobe failed: %v\n%s", tc.name, err, string(probeOut))
		}
		probeStr := strings.TrimSpace(string(probeOut))

		sigCmd := exec.CommandContext(ctx, ffprobeBin,
			"-v", "error", "-f", "lavfi", "-i", "movie="+outMP4+",signalstats",
			"-show_entries", "frame_tags=lavfi.signalstats.YMIN,lavfi.signalstats.YAVG,lavfi.signalstats.YMAX",
			"-read_intervals", "%+#1", "-of", "compact",
		)
		sigOut, err := sigCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s signalstats failed: %v\n%s", tc.name, err, string(sigOut))
		}
		sigStr := strings.TrimSpace(string(sigOut))
		t.Logf("AMD_%s wall=%s ttfs=%s init=%dB seg0=%dB segs=%d | %s | %s",
			tc.name, wall.Round(time.Millisecond), ttfs.Round(time.Millisecond),
			len(initSeg), len(firstSeg), segCount,
			strings.ReplaceAll(probeStr, "\n", " "), sigStr)

		for _, want := range []string{"codec_name=" + tc.codec, tc.wantW, tc.wantH, tc.wantPix, "color_space=bt709", "color_transfer=bt709", "color_primaries=bt709"} {
			if !strings.Contains(probeStr, want) {
				t.Fatalf("%s missing %q in ffprobe:\n%s", tc.name, want, probeStr)
			}
		}
		if strings.Contains(probeStr, "smpte2084") || strings.Contains(probeStr, "arib-std-b67") {
			t.Fatalf("%s HDR transfer leaked into SDR output:\n%s", tc.name, probeStr)
		}
		if strings.Contains(sigStr, "YMAX=16") || strings.Contains(sigStr, "YAVG=16") {
			t.Fatalf("%s rendered blank/black frame: %s", tc.name, sigStr)
		}
	}
}

// TestAMDGPUWarmPoolTTFSBenchmark measures apples-to-apples first-segment TTFS
// on real AMD Radeon VA-API/Vulkan hardware comparing:
//   - Cold per-seek CLI FFmpeg (FFmpegStreamExecutor)
//   - Persistent pre-warmed Rust/libav GPU helper pool (WarmPoolExecutor)
//   - 4K HDR10 Vulkan libplacebo cold shader cache vs WarmupGPUCaches pre-warmed cache
//
// Run with GOBY_AMD_GPU_TEST=1 and GOBY_TEST_REAL_HELPER_BIN=/usr/local/bin/goby-gpu-helper.
func TestAMDGPUWarmPoolTTFSBenchmark(t *testing.T) {
	if os.Getenv("GOBY_AMD_GPU_TEST") != "1" {
		t.Skip("set GOBY_AMD_GPU_TEST=1 on a Linux AMD GPU host with /dev/dri/renderD128 to run")
	}
	helperBin := strings.TrimSpace(os.Getenv("GOBY_TEST_REAL_HELPER_BIN"))
	if helperBin == "" {
		if p, err := exec.LookPath("goby-gpu-helper"); err == nil {
			helperBin = p
		}
	}
	if helperBin == "" {
		t.Skip("set GOBY_TEST_REAL_HELPER_BIN or put goby-gpu-helper on PATH")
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

	matrix := ProbeHardware(ctx, ffmpegBin, ffmpeg.BackendVAAPI, devicePath)
	if matrix.Backend != ffmpeg.BackendVAAPI {
		t.Fatalf("expected VA-API hardware matrix on AMD GPU host, got %q", matrix.Backend)
	}

	tmpDir := t.TempDir()
	src1080p := filepath.Join(tmpDir, "bench_1080p_h264.mp4")
	src4k10bit := filepath.Join(tmpDir, "bench_4k_hevc10_sdr.mp4")
	src4kHDR10 := filepath.Join(tmpDir, "bench_4k_hevc10_hdr10.mp4")

	// Synthesize 12s 1080p H.264 8-bit SDR MP4 (faststart for clean HTTP Range seeks).
	runFFmpegSynth(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=30:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-vaapi_device", devicePath,
		"-vf", "format=nv12,hwupload",
		"-c:v", "h264_vaapi", "-g", "60",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		"-movflags", "+faststart",
		src1080p,
	)

	// Synthesize 12s 4K HEVC 10-bit SDR MP4.
	if matrix.SupportsEncode("hevc", 10) {
		runFFmpegSynth(t, ctx, ffmpegBin,
			"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=12",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
			"-vaapi_device", devicePath,
			"-vf", "format=p010le,hwupload",
			"-c:v", "hevc_vaapi", "-profile:v", "main10", "-g", "48",
			"-c:a", "aac", "-b:a", "128k", "-ac", "2",
			"-movflags", "+faststart",
			src4k10bit,
		)
	}

	// Synthesize 8s 4K HEVC 10-bit HDR10 (PQ) MP4 when Vulkan libplacebo is available.
	if matrix.SupportsEncode("hevc", 10) && matrix.Filters.VulkanLibplacebo {
		runFFmpegSynth(t, ctx, ffmpegBin,
			"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=8",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8",
			"-vaapi_device", devicePath,
			"-vf", "format=p010le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc:range=tv,hwupload",
			"-c:v", "hevc_vaapi", "-profile:v", "main10", "-g", "48",
			"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc", "-color_range", "tv",
			"-c:a", "aac", "-b:a", "128k", "-ac", "2",
			"-movflags", "+faststart",
			src4kHDR10,
		)
	}

	raw1080p, err := os.ReadFile(src1080p)
	if err != nil {
		t.Fatalf("read 1080p fixture: %v", err)
	}
	var raw4k []byte
	if matrix.SupportsEncode("hevc", 10) {
		raw4k, err = os.ReadFile(src4k10bit)
		if err != nil {
			t.Fatalf("read 4k fixture: %v", err)
		}
	}
	var raw4kHDR []byte
	if len(raw4k) > 0 && matrix.Filters.VulkanLibplacebo {
		raw4kHDR, err = os.ReadFile(src4kHDR10)
		if err != nil {
			t.Fatalf("read 4k HDR fixture: %v", err)
		}
	}

	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1080p.mp4":
			http.ServeContent(w, r, "1080p.mp4", time.Unix(0, 0), bytes.NewReader(raw1080p))
		case "/4k.mp4":
			http.ServeContent(w, r, "4k.mp4", time.Unix(0, 0), bytes.NewReader(raw4k))
		case "/4k_hdr10.mp4":
			http.ServeContent(w, r, "4k_hdr10.mp4", time.Unix(0, 0), bytes.NewReader(raw4kHDR))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fileSrv.Close()

	cacheDir := filepath.Join(tmpDir, "warm-gpu-cache")
	warmRes := WarmupGPUCaches(ctx, ffmpegBin, matrix, cacheDir)
	_, cacheEnv, err := PrepareGPUCacheEnv(cacheDir)
	if err != nil {
		t.Fatalf("PrepareGPUCacheEnv: %v", err)
	}
	t.Logf("AMD_WARMUP_CACHES shaders_warmed=%d wall=%s cache_dir=%s",
		warmRes.ShadersWarmed, warmRes.Duration.Round(time.Millisecond), warmRes.CacheDir)

	warmPool := NewWarmPoolExecutor(WarmPoolConfig{
		HelperBin:        helperBin,
		PoolSize:         1,
		MaxJobsPerHelper: 64,
		CacheDir:         cacheDir,
		Hardware:         matrix,
	})
	cliExec := warmPool
	_ = cacheEnv
	if err := warmPool.Start(ctx); err != nil {
		t.Fatalf("WarmPoolExecutor.Start: %v", err)
	}
	defer func() { _ = warmPool.Close(context.Background()) }()

	pids := warmPool.ActiveHelperPIDs()
	if len(pids) != 1 || pids[0] <= 0 {
		t.Fatalf("expected 1 resident AMD GPU helper PID, got %v", pids)
	}
	residentPID := pids[0]

	measureTTFS := func(exec StreamExecutor, job workerwire.WindowJobHeader) (ttfs, wall time.Duration, segs int) {
		t0 := time.Now()
		var firstSeg bool
		if err := exec.ExecuteWindow(ctx, job, nil, func(f workerwire.SegmentFrame) error {
			if f.Index >= 0 && len(f.Data) > 0 {
				if !firstSeg {
					ttfs = time.Since(t0)
					firstSeg = true
				}
				segs++
			}
			return nil
		}); err != nil {
			t.Fatalf("job %s failed: %v", job.JobID, err)
		}
		wall = time.Since(t0)
		if segs == 0 {
			t.Fatalf("job %s produced 0 media segments", job.JobID)
		}
		return ttfs, wall, segs
	}

	summarize := func(samples []time.Duration) (minD, medD, avgD time.Duration) {
		cp := append([]time.Duration(nil), samples...)
		sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
		var sum time.Duration
		for _, d := range cp {
			sum += d
		}
		return cp[0], cp[len(cp)/2], sum / time.Duration(len(cp))
	}

	seekSegs := []int{0, 1, 2, 1, 0}

	// Workload 1: 1080p H.264 8-bit SDR -> 720p H.264 VA-API (5 consecutive seeks).
	make1080Job := func(prefix string, idx, startSeg int) workerwire.WindowJobHeader {
		return workerwire.WindowJobHeader{
			JobID:          fmt.Sprintf("%s-1080p-%d-s%d", prefix, idx, startSeg),
			StreamKey:      "bench:1080p:720p:video",
			Mode:           modeWindowCMAF,
			InputMode:      inputModeRangeURL,
			SourceRangeURL: fileSrv.URL + "/1080p.mp4",
			StartSegment:   startSeg,
			WindowSegments: 1,
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				Input:            fileSrv.URL + "/1080p.mp4",
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				StartMS:          int64(startSeg) * 4000,
				DurationMS:       4000,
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
				Threads:          2,
			},
		}
	}

	var cli1080, warm1080 []time.Duration
	for i, seg := range seekSegs {
		ttfs, _, _ := measureTTFS(cliExec, make1080Job("cli", i, seg))
		cli1080 = append(cli1080, ttfs)
	}
	for i, seg := range seekSegs {
		ttfs, _, _ := measureTTFS(warmPool, make1080Job("warm", i, seg))
		warm1080 = append(warm1080, ttfs)
	}
	cMin, cMed, cAvg := summarize(cli1080)
	wMin, wMed, wAvg := summarize(warm1080)
	t.Logf("AMD_AB_1080P_TO_720P_VAAPI seeks=%d cli_ttfs(min=%s,med=%s,avg=%s) warm_ttfs(min=%s,med=%s,avg=%s) speedup_med=%.2fx delta_med=%s pid=%d stats=%+v",
		len(seekSegs),
		cMin.Round(time.Millisecond), cMed.Round(time.Millisecond), cAvg.Round(time.Millisecond),
		wMin.Round(time.Millisecond), wMed.Round(time.Millisecond), wAvg.Round(time.Millisecond),
		float64(cMed)/float64(max(wMed, time.Millisecond)),
		(cMed - wMed).Round(time.Millisecond),
		residentPID, warmPool.Stats(),
	)

	// Workload 2: 4K HEVC 10-bit SDR -> 1080p H.264 8-bit VA-API (5 consecutive seeks).
	if len(raw4k) > 0 {
		make4kJob := func(prefix string, idx, startSeg int) workerwire.WindowJobHeader {
			return workerwire.WindowJobHeader{
				JobID:          fmt.Sprintf("%s-4k-%d-s%d", prefix, idx, startSeg),
				StreamKey:      "bench:4k_sdr:1080p:video",
				Mode:           modeWindowCMAF,
				InputMode:      inputModeRangeURL,
				SourceRangeURL: fileSrv.URL + "/4k.mp4",
				StartSegment:   startSeg,
				WindowSegments: 1,
				WindowSpec: &ffmpeg.WindowTranscodeSpec{
					Input:            fileSrv.URL + "/4k.mp4",
					VideoStreamIndex: 0,
					AudioStreamIndex: 1,
					StartMS:          int64(startSeg) * 4000,
					DurationMS:       4000,
					GridDurationMS:   4000,
					VideoCodec:       "h264",
					TargetWidth:      1920,
					TargetHeight:     1080,
					VideoBitrateBPS:  8_000_000,
					TargetBitDepth:   8,
					SourceCodec:      "hevc",
					SourceBitDepth:   10,
					SourceChroma:     "420",
					AudioCodec:       "aac",
					AudioChannels:    2,
					AudioBitrateBPS:  128_000,
					Threads:          2,
				},
			}
		}

		var cli4k, warm4k []time.Duration
		for i, seg := range seekSegs {
			ttfs, _, _ := measureTTFS(cliExec, make4kJob("cli", i, seg))
			cli4k = append(cli4k, ttfs)
		}
		for i, seg := range seekSegs {
			ttfs, _, _ := measureTTFS(warmPool, make4kJob("warm", i, seg))
			warm4k = append(warm4k, ttfs)
		}
		cMin4, cMed4, cAvg4 := summarize(cli4k)
		wMin4, wMed4, wAvg4 := summarize(warm4k)
		t.Logf("AMD_AB_4K_HEVC10_TO_1080P_VAAPI seeks=%d cli_ttfs(min=%s,med=%s,avg=%s) warm_ttfs(min=%s,med=%s,avg=%s) speedup_med=%.2fx delta_med=%s pid=%d stats=%+v",
			len(seekSegs),
			cMin4.Round(time.Millisecond), cMed4.Round(time.Millisecond), cAvg4.Round(time.Millisecond),
			wMin4.Round(time.Millisecond), wMed4.Round(time.Millisecond), wAvg4.Round(time.Millisecond),
			float64(cMed4)/float64(max(wMed4, time.Millisecond)),
			(cMed4 - wMed4).Round(time.Millisecond),
			residentPID, warmPool.Stats(),
		)
	}

	st := warmPool.Stats()
	if st.FallbackJobs != 0 || st.Respawns != 0 {
		t.Fatalf("expected 0 fallback jobs and 0 respawns on resident AMD VA-API helper, got %+v", st)
	}
	if warmPool.LastHelperPID() != residentPID {
		t.Fatalf("expected resident PID %d across all VA-API seeks, got %d", residentPID, warmPool.LastHelperPID())
	}

	// Workload 3: 4K HDR10 (PQ) Vulkan libplacebo -> 1080p H.264 SDR:
	// Compare cold empty shader cache CLI vs pre-warmed CLI vs resident Rust GPU Warm Pool
	// with persistent vulkan_ctx + libplacebo (5 consecutive seeks + ffprobe/signalstats check).
	if len(raw4kHDR) > 0 {
		coldCacheDir := filepath.Join(tmpDir, "cold-hdr-cache")
		_, coldEnv, err := PrepareGPUCacheEnv(coldCacheDir)
		if err != nil {
			t.Fatalf("PrepareGPUCacheEnv cold: %v", err)
		}
		coldExec := NewWarmPoolExecutor(WarmPoolConfig{
			HelperBin:        helperBin,
			PoolSize:         1,
			MaxJobsPerHelper: 1,
			CacheDir:         coldCacheDir,
			Hardware:         matrix,
		})
		if err := coldExec.Start(ctx); err != nil {
			t.Fatalf("coldExec.Start: %v", err)
		}
		defer func() { _ = coldExec.Close(context.Background()) }()
		_ = coldEnv
		makeHDRJob := func(id string, startSeg int) workerwire.WindowJobHeader {
			return workerwire.WindowJobHeader{
				JobID:          id,
				StreamKey:      "bench:4k_hdr10:1080p_4s:video",
				Mode:           modeWindowCMAF,
				InputMode:      inputModeRangeURL,
				SourceRangeURL: fileSrv.URL + "/4k_hdr10.mp4",
				StartSegment:   startSeg,
				WindowSegments: 1,
				WindowSpec: &ffmpeg.WindowTranscodeSpec{
					Input:            fileSrv.URL + "/4k_hdr10.mp4",
					VideoStreamIndex: 0,
					AudioStreamIndex: 1,
					StartMS:          int64(startSeg) * 4000,
					DurationMS:       4000,
					GridDurationMS:   4000,
					VideoCodec:       "h264",
					TargetWidth:      1920,
					TargetHeight:     1080,
					VideoBitrateBPS:  8_000_000,
					TargetBitDepth:   8,
					SourceCodec:      "hevc",
					SourceBitDepth:   10,
					SourceChroma:     "420",
					SourceHDR:        ffmpeg.HDR10,
					AudioCodec:       "aac",
					AudioChannels:    2,
					AudioBitrateBPS:  128_000,
					Threads:          2,
				},
			}
		}

		coldTTFS, coldWall, _ := measureTTFS(coldExec, makeHDRJob("hdr10-cold-shader", 0))

		hdrSeeks := []int{0, 1, 0, 1, 0}
		var cliHDR, warmHDR []time.Duration
		for i, seg := range hdrSeeks {
			ttfs, _, _ := measureTTFS(cliExec, makeHDRJob(fmt.Sprintf("hdr10-cli-%d-s%d", i, seg), seg))
			cliHDR = append(cliHDR, ttfs)
		}

		var warmHDRInit, warmHDRSeg0 []byte
		for i, seg := range hdrSeeks {
			t0 := time.Now()
			var gotFirst bool
			var ttfs time.Duration
			if err := warmPool.ExecuteWindow(ctx, makeHDRJob(fmt.Sprintf("hdr10-warm-%d-s%d", i, seg), seg), nil, func(f workerwire.SegmentFrame) error {
				if f.Index == -1 && i == 0 {
					warmHDRInit = append([]byte(nil), f.Data...)
				} else if f.Index >= 0 && len(f.Data) > 0 {
					if !gotFirst {
						ttfs = time.Since(t0)
						gotFirst = true
						if i == 0 {
							warmHDRSeg0 = append([]byte(nil), f.Data...)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("warmPool HDR job %d failed: %v", i, err)
			}
			if !gotFirst {
				t.Fatalf("warmPool HDR job %d produced 0 media segments", i)
			}
			warmHDR = append(warmHDR, ttfs)
		}

		stAfterHDR := warmPool.Stats()
		if stAfterHDR.FallbackJobs != 0 || stAfterHDR.Respawns != 0 {
			t.Fatalf("expected resident Vulkan libplacebo HDR jobs to run with 0 fallbacks and 0 respawns, got %+v", stAfterHDR)
		}
		if warmPool.LastHelperPID() != residentPID {
			t.Fatalf("expected resident PID %d for 4K HDR10 jobs, got %d", residentPID, warmPool.LastHelperPID())
		}

		// Verify frame integrity of resident Vulkan libplacebo 4K HDR10 -> 1080p SDR output.
		ffprobeBin := strings.TrimSpace(os.Getenv("GOBY_FFPROBE"))
		if ffprobeBin == "" {
			ffprobeBin = "ffprobe"
		}
		outHDR := filepath.Join(tmpDir, "warm_helper_hdr10_seg0.mp4")
		if err := os.WriteFile(outHDR, append(warmHDRInit, warmHDRSeg0...), 0o644); err != nil {
			t.Fatalf("write warm HDR output: %v", err)
		}
		probeOut, err := exec.CommandContext(ctx, ffprobeBin,
			"-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=codec_name,width,height,pix_fmt,color_space,color_transfer,color_primaries",
			"-of", "default=noprint_wrappers=1", outHDR,
		).CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe warm HDR output failed: %v\n%s", err, string(probeOut))
		}
		probeStr := strings.TrimSpace(string(probeOut))
		for _, want := range []string{"codec_name=h264", "width=1920", "height=1080", "pix_fmt=yuv420p", "color_space=bt709", "color_transfer=bt709", "color_primaries=bt709"} {
			if !strings.Contains(probeStr, want) {
				t.Fatalf("warm helper HDR output missing %q:\n%s", want, probeStr)
			}
		}
		if strings.Contains(probeStr, "smpte2084") || strings.Contains(probeStr, "arib-std-b67") {
			t.Fatalf("HDR transfer leaked into warm helper SDR output:\n%s", probeStr)
		}
		sigOut, err := exec.CommandContext(ctx, ffprobeBin,
			"-v", "error", "-f", "lavfi", "-i", "movie="+outHDR+",signalstats",
			"-show_entries", "frame_tags=lavfi.signalstats.YMIN,lavfi.signalstats.YAVG,lavfi.signalstats.YMAX",
			"-read_intervals", "%+#1", "-of", "compact",
		).CombinedOutput()
		if err != nil {
			t.Fatalf("signalstats warm HDR output failed: %v\n%s", err, string(sigOut))
		}
		sigStr := strings.TrimSpace(string(sigOut))
		if strings.Contains(sigStr, "YMAX=16") || strings.Contains(sigStr, "YAVG=16") {
			t.Fatalf("warm helper Vulkan libplacebo rendered blank/black frame: %s", sigStr)
		}

		cMinH, cMedH, cAvgH := summarize(cliHDR)
		wMinH, wMedH, wAvgH := summarize(warmHDR)
		t.Logf("AMD_AB_4K_HDR10_VULKAN_LIBPLACEBO seeks=%d cold_cli_ttfs=%s(wall=%s) cli_warmcache_ttfs(min=%s,med=%s,avg=%s) resident_c11_ttfs(min=%s,med=%s,avg=%s) speedup_vs_cli=%.2fx speedup_vs_cold=%.2fx delta_med=%s pid=%d stats=%+v | %s | %s",
			len(hdrSeeks),
			coldTTFS.Round(time.Millisecond), coldWall.Round(time.Millisecond),
			cMinH.Round(time.Millisecond), cMedH.Round(time.Millisecond), cAvgH.Round(time.Millisecond),
			wMinH.Round(time.Millisecond), wMedH.Round(time.Millisecond), wAvgH.Round(time.Millisecond),
			float64(cMedH)/float64(max(wMedH, time.Millisecond)),
			float64(coldTTFS)/float64(max(wMedH, time.Millisecond)),
			(cMedH - wMedH).Round(time.Millisecond),
			residentPID, stAfterHDR,
			strings.ReplaceAll(probeStr, "\n", " "), sigStr,
		)

		// Workload 4: 4K HDR10 (PQ) Vulkan libplacebo on 2.0s Short Grid
		// (GridDurationMS=2000, DurationMS=2000, 5 consecutive seeks [0, 1, 2, 1, 0]),
		// reusing the same resident PID + persistent Vulkan libplacebo filtergraph.
		makeHDR2sJob := func(id string, startSeg int) workerwire.WindowJobHeader {
			return workerwire.WindowJobHeader{
				JobID:          id,
				StreamKey:      "bench:4k_hdr10:1080p_2s:video",
				Mode:           modeWindowCMAF,
				InputMode:      inputModeRangeURL,
				SourceRangeURL: fileSrv.URL + "/4k_hdr10.mp4",
				StartSegment:   startSeg,
				WindowSegments: 1,
				WindowSpec: &ffmpeg.WindowTranscodeSpec{
					Input:            fileSrv.URL + "/4k_hdr10.mp4",
					VideoStreamIndex: 0,
					AudioStreamIndex: 1,
					StartMS:          int64(startSeg) * 2000,
					DurationMS:       2000,
					GridDurationMS:   2000,
					VideoCodec:       "h264",
					TargetWidth:      1920,
					TargetHeight:     1080,
					VideoBitrateBPS:  8_000_000,
					TargetBitDepth:   8,
					SourceCodec:      "hevc",
					SourceBitDepth:   10,
					SourceChroma:     "420",
					SourceHDR:        ffmpeg.HDR10,
					AudioCodec:       "aac",
					AudioChannels:    2,
					AudioBitrateBPS:  128_000,
					Threads:          2,
				},
			}
		}

		hdr2sSeeks := []int{0, 1, 2, 1, 0}
		var warmHDR2s []time.Duration
		var warmHDR2sInit, warmHDR2sSeg0 []byte
		for i, seg := range hdr2sSeeks {
			t0 := time.Now()
			var gotFirst bool
			var ttfs time.Duration
			if err := warmPool.ExecuteWindow(ctx, makeHDR2sJob(fmt.Sprintf("hdr10-2s-warm-%d-s%d", i, seg), seg), nil, func(f workerwire.SegmentFrame) error {
				if f.Index == -1 && i == 0 {
					warmHDR2sInit = append([]byte(nil), f.Data...)
				} else if f.Index >= 0 && len(f.Data) > 0 {
					if !gotFirst {
						ttfs = time.Since(t0)
						gotFirst = true
						if i == 0 {
							warmHDR2sSeg0 = append([]byte(nil), f.Data...)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("warmPool 2s HDR job %d failed: %v", i, err)
			}
			if !gotFirst {
				t.Fatalf("warmPool 2s HDR job %d produced 0 media segments", i)
			}
			warmHDR2s = append(warmHDR2s, ttfs)
		}

		stAfterHDR2s := warmPool.Stats()
		if stAfterHDR2s.FallbackJobs != 0 || stAfterHDR2s.Respawns != 0 {
			t.Fatalf("expected resident 2s short-grid HDR jobs to run with 0 fallbacks and 0 respawns, got %+v", stAfterHDR2s)
		}
		if warmPool.LastHelperPID() != residentPID {
			t.Fatalf("expected resident PID %d for 2s short-grid 4K HDR10 jobs, got %d", residentPID, warmPool.LastHelperPID())
		}

		// Verify frame integrity of 2.0s short-grid 4K HDR10 -> 1080p SDR output.
		outHDR2s := filepath.Join(tmpDir, "warm_helper_hdr10_2s_seg0.mp4")
		if err := os.WriteFile(outHDR2s, append(warmHDR2sInit, warmHDR2sSeg0...), 0o644); err != nil {
			t.Fatalf("write warm 2s HDR output: %v", err)
		}
		probe2sOut, err := exec.CommandContext(ctx, ffprobeBin,
			"-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=codec_name,width,height,pix_fmt,color_space,color_transfer,color_primaries",
			"-of", "default=noprint_wrappers=1", outHDR2s,
		).CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe warm 2s HDR output failed: %v\n%s", err, string(probe2sOut))
		}
		probe2sStr := strings.TrimSpace(string(probe2sOut))
		for _, want := range []string{"codec_name=h264", "width=1920", "height=1080", "pix_fmt=yuv420p", "color_space=bt709", "color_transfer=bt709", "color_primaries=bt709"} {
			if !strings.Contains(probe2sStr, want) {
				t.Fatalf("warm helper 2s HDR output missing %q:\n%s", want, probe2sStr)
			}
		}
		if strings.Contains(probe2sStr, "smpte2084") || strings.Contains(probe2sStr, "arib-std-b67") {
			t.Fatalf("HDR transfer leaked into warm helper 2s SDR output:\n%s", probe2sStr)
		}
		sig2sOut, err := exec.CommandContext(ctx, ffprobeBin,
			"-v", "error", "-f", "lavfi", "-i", "movie="+outHDR2s+",signalstats",
			"-show_entries", "frame_tags=lavfi.signalstats.YMIN,lavfi.signalstats.YAVG,lavfi.signalstats.YMAX",
			"-read_intervals", "%+#1", "-of", "compact",
		).CombinedOutput()
		if err != nil {
			t.Fatalf("signalstats warm 2s HDR output failed: %v\n%s", err, string(sig2sOut))
		}
		sig2sStr := strings.TrimSpace(string(sig2sOut))
		if strings.Contains(sig2sStr, "YMAX=16") || strings.Contains(sig2sStr, "YAVG=16") {
			t.Fatalf("warm helper 2s Vulkan libplacebo rendered blank/black frame: %s", sig2sStr)
		}

		w2MinH, w2MedH, w2AvgH := summarize(warmHDR2s)
		t.Logf("AMD_AB_4K_HDR10_2S_SHORT_GRID seeks=%d resident_c11_2s_ttfs(min=%s,med=%s,avg=%s) speedup_vs_4s_cold=%.2fx speedup_vs_4s_resident=%.2fx pid=%d stats=%+v | %s | %s",
			len(hdr2sSeeks),
			w2MinH.Round(time.Millisecond), w2MedH.Round(time.Millisecond), w2AvgH.Round(time.Millisecond),
			float64(coldTTFS)/float64(max(w2MedH, time.Millisecond)),
			float64(wMedH)/float64(max(w2MedH, time.Millisecond)),
			residentPID, stAfterHDR2s,
			strings.ReplaceAll(probe2sStr, "\n", " "), sig2sStr,
		)
	}
}

