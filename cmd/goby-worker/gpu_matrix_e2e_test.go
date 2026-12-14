package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
)

// TestMultiVendorGPUMatrixE2E executes the vendor-agnostic GPU verification
// matrix (RFC v6 §9 / G10) on any AMD VA-API, Intel QSV/VA-API, or NVIDIA
// CUDA/NVENC host using purely local synthetic fixtures (zero NAS access):
//  1. 8-bit H.264 1080p -> 720p zero-copy
//  2. 10-bit HEVC 4K -> 8-bit H.264 same resolution (P010LE -> NV12)
//  3. HDR10 4K -> SDR 1080p GPU tone-map + BT.709 VUI + non-blank signalstats
//  4. HDR10 4K + ASS text subtitle burn-in (tone-map before subtitle burn-in)
//  5. Dolby Vision P8.1 HDR10-compat base-layer routing -> SDR 1080p
//  6. 1080i H.264 interlaced -> 720p progressive
//  7. 10-bit HEVC HDR10 PreserveHDR -> 10-bit HEVC (BT.2020 + mdcv/clli preserved)
//  8. HDR10 4K + PGS bitmap subtitle burn-in (GPU overlay + brightness check)
//  9. Consecutive 1080i interlaced seeks verifying stateful session reuse
// 10. 10-bit HEVC HDR10 PreserveHDR + text (ASS) and bitmap (PGS) overlays
// 11. Authentic Dolby Vision Profile 5 with real dynamic RPU metadata (env-gated)
func TestMultiVendorGPUMatrixE2E(t *testing.T) {
	if os.Getenv("GOBY_GPU_MATRIX_E2E") != "1" {
		t.Skip("set GOBY_GPU_MATRIX_E2E=1 on a GPU host (AMD VA-API, Intel QSV/VA-API, or NVIDIA CUDA/NVENC) to run")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	ffmpegBin := gpuMatrixResolveBin("GOBY_FFMPEG", "ffmpeg")
	ffprobeBin := gpuMatrixResolveBin("GOBY_FFPROBE", "ffprobe")
	helperBin := gpuMatrixResolveBin("GOBY_GPU_HELPER", "goby-gpu-helper")
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		t.Skipf("ffmpeg (%s) not found on PATH: %v", ffmpegBin, err)
	}
	if _, err := exec.LookPath(ffprobeBin); err != nil {
		t.Skipf("ffprobe (%s) not found on PATH: %v", ffprobeBin, err)
	}
	if _, err := exec.LookPath(helperBin); err != nil {
		t.Skipf("goby-gpu-helper (%s) not found on PATH: %v", helperBin, err)
	}

	matrix := gpuMatrixAutoProbe(ctx, t, helperBin)
	if matrix.Backend == "" || matrix.Backend == ffmpeg.BackendSoftware {
		t.Skipf("no usable hardware GPU backend detected on host (probed=%+v)", matrix)
	}
	t.Logf("GPU_MATRIX_PROBE backend=%s vendor=%s device=%s filters=%+v decode=%+v encode=%+v",
		matrix.Backend, matrix.Vendor, matrix.DevicePath, matrix.Filters, matrix.Decode, matrix.Encode)

	tmpDir := t.TempDir()
	fixtures := gpuMatrixBuildSyntheticFixtures(t, ctx, ffmpegBin, tmpDir)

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

	// Case 1: 8-bit H.264 1080p -> 720p zero-copy.
	t.Run("Case1_8bit_H264_1080p_to_720p_ZeroCopy", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case1.mp4", 0, &ffmpeg.WindowTranscodeSpec{
			Input:            fixtures.h264_1080p,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationMS:       4000,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			TargetWidth:      1280,
			TargetHeight:     720,
			VideoBitrateBPS:  3_000_000,
			TargetBitDepth:   8,
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceChroma:     ffmpeg.Chroma420,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			Hardware:         matrix,
			Threads:          2,
		})
		info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
		if info.CodecName != "h264" || info.Width != 1280 || info.Height != 720 {
			t.Fatalf("case 1 unexpected output stream: %+v", info)
		}
		gpuMatrixAssertClosedGOPAndAVSync(t, "case 1", info)
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 2: 10-bit HEVC 4K -> 8-bit H.264 same resolution (P010LE -> NV12).
	t.Run("Case2_10bit_HEVC_4K_to_8bit_H264_SameRes", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case2.mp4", 0, &ffmpeg.WindowTranscodeSpec{
			Input:            fixtures.hevc4k10_sdr,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationMS:       4000,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			TargetWidth:      3840,
			TargetHeight:     2160,
			VideoBitrateBPS:  12_000_000,
			TargetBitDepth:   8,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     ffmpeg.Chroma420,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			Hardware:         matrix,
			Threads:          2,
		})
		info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
		if info.CodecName != "h264" || info.Width != 3840 || info.Height != 2160 {
			t.Fatalf("case 2 unexpected output stream: %+v", info)
		}
		if strings.Contains(info.PixFmt, "10") {
			t.Fatalf("case 2 expected 8-bit pixel format, got %q", info.PixFmt)
		}
		gpuMatrixAssertClosedGOPAndAVSync(t, "case 2", info)
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 3: HDR10 4K -> SDR 1080p GPU tone-map + BT.709 VUI + non-blank signalstats.
	t.Run("Case3_HDR10_4K_to_SDR_1080p_Tonemap_BT709", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case3.mp4", 0, &ffmpeg.WindowTranscodeSpec{
			Input:            fixtures.hevc4k10_hdr10,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationMS:       4000,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			VideoBitrateBPS:  8_000_000,
			TargetBitDepth:   8,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     ffmpeg.Chroma420,
			SourceHDR:        ffmpeg.HDR10,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			Hardware:         matrix,
			Threads:          2,
		})
		info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
		if info.CodecName != "h264" || info.Width != 1920 || info.Height != 1080 {
			t.Fatalf("case 3 unexpected output stream: %+v", info)
		}
		gpuMatrixAssertBT709VUI(t, "case 3", info)
		gpuMatrixAssertClosedGOPAndAVSync(t, "case 3", info)
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 4: HDR10 4K + ASS text subtitle burn-in (tone-map before subtitle burn-in).
	t.Run("Case4_HDR10_4K_ASS_Subtitle_BurnIn", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case4.mp4", 0, &ffmpeg.WindowTranscodeSpec{
			Input:            fixtures.hevc4k10_hdr10,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationMS:       4000,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			VideoBitrateBPS:  8_000_000,
			TargetBitDepth:   8,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     ffmpeg.Chroma420,
			SourceHDR:        ffmpeg.HDR10,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			BurnSubtitlePath: fixtures.assSubtitle,
			Hardware:         matrix,
			Threads:          2,
		})
		info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
		if info.CodecName != "h264" || info.Width != 1920 || info.Height != 1080 {
			t.Fatalf("case 4 unexpected output stream: %+v", info)
		}
		gpuMatrixAssertBT709VUI(t, "case 4", info)
		gpuMatrixAssertClosedGOPAndAVSync(t, "case 4", info)
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 5: Dolby Vision P8.1 HDR10-compat base-layer routing -> SDR 1080p.
	// Note: this validates P8.1 HDR10-compatible routing; authentic DV Profile 5
	// dynamic metadata validation is covered separately by Case 11.
	t.Run("Case5_DolbyVision_P81_to_SDR_1080p", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case5.mp4", 0, &ffmpeg.WindowTranscodeSpec{
			Input:            fixtures.hevc4k10_hdr10,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationMS:       4000,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			VideoBitrateBPS:  8_000_000,
			TargetBitDepth:   8,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     ffmpeg.Chroma420,
			SourceHDR:        ffmpeg.HDRDolbyVision,
			DVProfile:        8,
			DVBLCompatID:     1,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			Hardware:         matrix,
			Threads:          2,
		})
		info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
		if info.CodecName != "h264" || info.Width != 1920 || info.Height != 1080 {
			t.Fatalf("case 5 unexpected output stream: %+v", info)
		}
		gpuMatrixAssertBT709VUI(t, "case 5", info)
		gpuMatrixAssertClosedGOPAndAVSync(t, "case 5", info)
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 6: 1080i H.264 interlaced -> 720p progressive.
	t.Run("Case6_1080i_H264_Interlaced_to_720p_Progressive", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case6.mp4", 0, &ffmpeg.WindowTranscodeSpec{
			Input:            fixtures.h264_1080i,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationMS:       4000,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			TargetWidth:      1280,
			TargetHeight:     720,
			VideoBitrateBPS:  3_000_000,
			TargetBitDepth:   8,
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceChroma:     ffmpeg.Chroma420,
			SourceInterlaced: true,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			Hardware:         matrix,
			Threads:          2,
		})
		info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
		if info.CodecName != "h264" || info.Width != 1280 || info.Height != 720 {
			t.Fatalf("case 6 unexpected output stream: %+v", info)
		}
		if info.FieldOrder != "" && info.FieldOrder != "progressive" && info.FieldOrder != "unknown" {
			t.Fatalf("case 6 expected progressive output, got field_order=%q", info.FieldOrder)
		}
		gpuMatrixAssertClosedGOPAndAVSync(t, "case 6", info)
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 7: 10-bit HEVC HDR10 PreserveHDR -> 10-bit HEVC (BT.2020 + mdcv/clli preserved).
	t.Run("Case7_10bit_HEVC_HDR10_PreserveHDR", func(t *testing.T) {
		if !matrix.SupportsEncode("hevc", 10) {
			t.Skipf("host GPU (%s/%s) does not support 10-bit HEVC encode", matrix.Backend, matrix.Vendor)
		}
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case7.mp4", 0, &ffmpeg.WindowTranscodeSpec{
			Input:            fixtures.hevc4k10_hdr10,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationMS:       4000,
			GridDurationMS:   4000,
			VideoCodec:       "hevc",
			TargetWidth:      1920,
			TargetHeight:     1080,
			VideoBitrateBPS:  10_000_000,
			TargetBitDepth:   10,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     ffmpeg.Chroma420,
			SourceHDR:        ffmpeg.HDR10,
			PreserveHDR:      true,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			Hardware:         matrix,
			Threads:          2,
		})
		info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
		if info.CodecName != "hevc" || info.Width != 1920 || info.Height != 1080 {
			t.Fatalf("case 7 unexpected output stream: %+v", info)
		}
		if !strings.Contains(info.PixFmt, "10") {
			t.Fatalf("case 7 expected 10-bit pixel format, got %q", info.PixFmt)
		}
		if info.ColorPrimaries != "bt2020" || info.ColorTransfer != "smpte2084" {
			t.Fatalf("case 7 expected BT.2020/SMPTE2084 HDR VUI, got primaries=%q trc=%q space=%q",
				info.ColorPrimaries, info.ColorTransfer, info.ColorSpace)
		}
		if !info.HasMasteringDisplay || !info.HasContentLightLevel {
			t.Fatalf("case 7 expected mdcv and clli side-data preserved, got mdcv=%v clli=%v (side_data=%v)",
				info.HasMasteringDisplay, info.HasContentLightLevel, info.SideDataTypes)
		}
		gpuMatrixAssertClosedGOPAndAVSync(t, "case 7", info)
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 8: HDR10 4K + PGS bitmap subtitle burn-in -> SDR 1080p + subtitle brightness check.
	t.Run("Case8_HDR10_4K_PGS_Bitmap_Subtitle_BurnIn", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case8_pgs.mp4", 0, &ffmpeg.WindowTranscodeSpec{
			Input:                   fixtures.hevc4k10_hdr10_pgs,
			VideoStreamIndex:        0,
			AudioStreamIndex:        1,
			DurationMS:              4000,
			GridDurationMS:          4000,
			VideoCodec:              "h264",
			TargetWidth:             1920,
			TargetHeight:            1080,
			VideoBitrateBPS:         8_000_000,
			TargetBitDepth:          8,
			SourceCodec:             "hevc",
			SourceBitDepth:          10,
			SourceChroma:            ffmpeg.Chroma420,
			SourceHDR:               ffmpeg.HDR10,
			AudioCodec:              "aac",
			AudioChannels:           2,
			AudioBitrateBPS:         128_000,
			BurnSubtitleCodec:       "pgs",
			BurnSubtitleStreamIndex: 2,
			Hardware:                matrix,
			Threads:                 2,
		})
		info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
		if info.CodecName != "h264" || info.Width != 1920 || info.Height != 1080 {
			t.Fatalf("case 8 unexpected output stream: %+v", info)
		}
		gpuMatrixAssertBT709VUI(t, "case 8", info)
		gpuMatrixAssertClosedGOPAndAVSync(t, "case 8", info)
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
		gpuMatrixAssertBrightSubtitlePeakAt(t, ctx, ffmpegBin, outMP4, "1.5", 180.0)
	})

	// Case 9: Consecutive 1080i interlaced seeks verifying stateful session reuse
	// and progressive closed-GOP output across both seek windows.
	t.Run("Case9_Consecutive_Interlaced_Seeks_SessionReuse", func(t *testing.T) {
		spec := &ffmpeg.WindowTranscodeSpec{
			Input:            fixtures.h264_1080i,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationMS:       4000,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			TargetWidth:      1280,
			TargetHeight:     720,
			VideoBitrateBPS:  3_000_000,
			TargetBitDepth:   8,
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceChroma:     ffmpeg.Chroma420,
			SourceInterlaced: true,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			Hardware:         matrix,
			Threads:          2,
		}
		out0 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case9_seek.mp4", 0, spec)
		hitsBefore := pool.Stats().SessionHits
		out1 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case9_seek.mp4", 1, spec)
		hitsAfter := pool.Stats().SessionHits

		for idx, p := range []string{out0, out1} {
			label := fmt.Sprintf("case 9 seg%d", idx)
			info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, p)
			if info.CodecName != "h264" || info.Width != 1280 || info.Height != 720 {
				t.Fatalf("%s unexpected output stream: %+v", label, info)
			}
			if info.FieldOrder != "" && info.FieldOrder != "progressive" && info.FieldOrder != "unknown" {
				t.Fatalf("%s expected progressive output, got field_order=%q", label, info.FieldOrder)
			}
			gpuMatrixAssertClosedGOPAndAVSync(t, label, info)
			gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, p)
		}
		if hitsAfter <= hitsBefore {
			t.Fatalf("case 9 expected helper session affinity reuse across consecutive interlaced seeks (hits before=%d after=%d)",
				hitsBefore, hitsAfter)
		}
	})

	// Case 10: 10-bit HEVC HDR10 PreserveHDR with ASS text and PGS bitmap overlays.
	t.Run("Case10_HDR10_PreserveHDR_Text_And_PGS_Overlays", func(t *testing.T) {
		if !matrix.SupportsEncode("hevc", 10) {
			t.Skipf("host GPU (%s/%s) does not support 10-bit HEVC encode", matrix.Backend, matrix.Vendor)
		}
		for _, subCase := range []struct {
			name string
			spec *ffmpeg.WindowTranscodeSpec
		}{
			{
				name: "case10_hdr_ass.mp4",
				spec: &ffmpeg.WindowTranscodeSpec{
					Input:            fixtures.hevc4k10_hdr10,
					VideoStreamIndex: 0,
					AudioStreamIndex: 1,
					DurationMS:       4000,
					GridDurationMS:   4000,
					VideoCodec:       "hevc",
					TargetWidth:      1920,
					TargetHeight:     1080,
					VideoBitrateBPS:  10_000_000,
					TargetBitDepth:   10,
					SourceCodec:      "hevc",
					SourceBitDepth:   10,
					SourceChroma:     ffmpeg.Chroma420,
					SourceHDR:        ffmpeg.HDR10,
					PreserveHDR:      true,
					BurnSubtitlePath: fixtures.assSubtitle,
					AudioCodec:       "aac",
					AudioChannels:    2,
					AudioBitrateBPS:  128_000,
					Hardware:         matrix,
					Threads:          2,
				},
			},
			{
				name: "case10_hdr_pgs.mp4",
				spec: &ffmpeg.WindowTranscodeSpec{
					Input:                   fixtures.hevc4k10_hdr10_pgs,
					VideoStreamIndex:        0,
					AudioStreamIndex:        1,
					DurationMS:              4000,
					GridDurationMS:          4000,
					VideoCodec:              "hevc",
					TargetWidth:             1920,
					TargetHeight:            1080,
					VideoBitrateBPS:         10_000_000,
					TargetBitDepth:          10,
					SourceCodec:             "hevc",
					SourceBitDepth:          10,
					SourceChroma:            ffmpeg.Chroma420,
					SourceHDR:               ffmpeg.HDR10,
					PreserveHDR:             true,
					BurnSubtitleCodec:       "pgs",
					BurnSubtitleStreamIndex: 2,
					AudioCodec:              "aac",
					AudioChannels:           2,
					AudioBitrateBPS:         128_000,
					Hardware:                matrix,
					Threads:                 2,
				},
			},
		} {
			outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, subCase.name, 0, subCase.spec)
			info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
			if info.CodecName != "hevc" || info.Width != 1920 || info.Height != 1080 {
				t.Fatalf("%s unexpected output stream: %+v", subCase.name, info)
			}
			if !strings.Contains(info.PixFmt, "10") {
				t.Fatalf("%s expected 10-bit pixel format, got %q", subCase.name, info.PixFmt)
			}
			if info.ColorPrimaries != "bt2020" || info.ColorTransfer != "smpte2084" {
				t.Fatalf("%s expected BT.2020/SMPTE2084 HDR VUI, got primaries=%q trc=%q space=%q",
					subCase.name, info.ColorPrimaries, info.ColorTransfer, info.ColorSpace)
			}
			if !info.HasMasteringDisplay || !info.HasContentLightLevel {
				t.Fatalf("%s expected mdcv and clli side-data preserved, got mdcv=%v clli=%v",
					subCase.name, info.HasMasteringDisplay, info.HasContentLightLevel)
			}
			gpuMatrixAssertClosedGOPAndAVSync(t, subCase.name, info)
			gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
		}
	})

	// Case 11: Authentic Dolby Vision Profile 5 with real dynamic RPU metadata.
	// Never substitutes a synthetic flag on an HDR10 file (RFC v6 §9).
	t.Run("Case11_Authentic_DolbyVision_P5_DynamicMetadata", func(t *testing.T) {
		p5Path := strings.TrimSpace(os.Getenv("GOBY_GPU_MATRIX_DOVI_P5_FIXTURE"))
		if p5Path == "" {
			t.Skip("set GOBY_GPU_MATRIX_DOVI_P5_FIXTURE to an authentic local Dolby Vision Profile 5 clip with real DOVI RPU metadata")
		}
		if !matrix.Filters.VulkanLibplacebo {
			t.Skipf("host GPU (%s/%s) does not advertise Vulkan libplacebo required for DV Profile 5", matrix.Backend, matrix.Vendor)
		}
		srcInfo := gpuMatrixProbeVideo(t, ctx, ffprobeBin, p5Path)
		if !srcInfo.HasDolbyVisionMetadata {
			t.Fatalf("GOBY_GPU_MATRIX_DOVI_P5_FIXTURE (%s) does not carry authentic Dolby Vision RPU/configuration metadata (side_data=%v)",
				p5Path, srcInfo.SideDataTypes)
		}
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, pool, matrix, tmpDir, "case11_dovi_p5.mp4", 0, &ffmpeg.WindowTranscodeSpec{
			Input:            p5Path,
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			DurationMS:       4000,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			VideoBitrateBPS:  8_000_000,
			TargetBitDepth:   8,
			SourceCodec:      srcInfo.CodecName,
			SourceBitDepth:   10,
			SourceChroma:     ffmpeg.Chroma420,
			SourceHDR:        ffmpeg.HDRDolbyVision,
			DVProfile:        5,
			DVBLCompatID:     0,
			Hardware:         matrix,
			Threads:          2,
		})
		info := gpuMatrixProbeVideo(t, ctx, ffprobeBin, outMP4)
		if info.CodecName != "h264" || info.Width != 1920 || info.Height != 1080 {
			t.Fatalf("case 11 unexpected output stream: %+v", info)
		}
		gpuMatrixAssertBT709VUI(t, "case 11", info)
		gpuMatrixAssertClosedGOPAndAVSync(t, "case 11", info)
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})
}

type gpuMatrixFixtures struct {
	h264_1080p         string
	h264_1080i         string
	hevc4k10_sdr       string
	hevc4k10_hdr10     string
	hevc4k10_hdr10_pgs string
	assSubtitle        string
}

func gpuMatrixBuildSyntheticFixtures(t *testing.T, ctx context.Context, ffmpegBin, dir string) gpuMatrixFixtures {
	t.Helper()
	f := gpuMatrixFixtures{
		h264_1080p:         filepath.Join(dir, "synth_1080p_h264.mkv"),
		h264_1080i:         filepath.Join(dir, "synth_1080i_h264.mkv"),
		hevc4k10_sdr:       filepath.Join(dir, "synth_4k_hevc10_sdr.mkv"),
		hevc4k10_hdr10:     filepath.Join(dir, "synth_4k_hevc10_hdr10.mkv"),
		hevc4k10_hdr10_pgs: filepath.Join(dir, "synth_4k_hevc10_hdr10_pgs.mkv"),
		assSubtitle:        filepath.Join(dir, "synth_sub.ass"),
	}

	gpuMatrixRunFFmpeg(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=30:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "30",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		f.h264_1080p,
	)

	// 10s interlaced fixture so Case 9 can verify consecutive seek windows (0s and 4s).
	gpuMatrixRunFFmpeg(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=30:duration=10",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=10",
		"-vf", "interlace=scan=tff:lowpass=vertical",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-flags", "+ilme+ildct", "-top", "1", "-g", "30",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		f.h264_1080i,
	)

	gpuMatrixRunFFmpeg(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5",
		"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-g", "24",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		f.hevc4k10_sdr,
	)

	// HDR10 4K 10-bit HEVC with explicit BT.2020/SMPTE2084 VUI + mdcv + clli SEI metadata.
	gpuMatrixRunFFmpeg(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5",
		"-vf", "setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc:range=tv",
		"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-g", "24",
		"-x265-params", "hdr10=1:hdr10-opt=1:repeat-headers=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc", "-color_range", "tv",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		f.hevc4k10_hdr10,
	)

	// Mux a local synthetic PGS bitmap subtitle stream alongside the HDR10 video + audio.
	pgsPath := filepath.Join(dir, "synth_hdr10_box.sup")
	if err := os.WriteFile(pgsPath, gpuMatrixMakeSyntheticPGSBoxSUP(1920, 1080, 660, 820, 600, 140), 0o600); err != nil {
		t.Fatalf("write synthetic PGS SUP: %v", err)
	}
	gpuMatrixRunFFmpeg(t, ctx, ffmpegBin,
		"-i", f.hevc4k10_hdr10,
		"-f", "sup", "-i", pgsPath,
		"-map", "0:v:0", "-map", "0:a:0", "-map", "1:s:0",
		"-c", "copy",
		f.hevc4k10_hdr10_pgs,
	)

	assContent := `[Script Info]
Title: Goby GPU Matrix Subtitle Test
ScriptType: v4.00+
PlayResX: 1920
PlayResY: 1080

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,DejaVu Sans,64,&H00FFFFFF,&H000000FF,&H00000000,&H64000000,0,0,0,0,100,100,0,0,1,2,0,2,20,20,40,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.00,0:00:05.00,Default,,0,0,0,,Goby Multi-Vendor GPU Subtitle Burn-In
`
	if err := os.WriteFile(f.assSubtitle, []byte(assContent), 0o600); err != nil {
		t.Fatalf("write synthetic ASS subtitle: %v", err)
	}
	return f
}

// gpuMatrixMakeSyntheticPGSBoxSUP builds a minimal Blu-ray PGS (.sup) stream
// displaying a bright white box from t=0.5s to t=3.0s for local GPU overlay E2E.
func gpuMatrixMakeSyntheticPGSBoxSUP(canvasW, canvasH, boxX, boxY, boxW, boxH uint16) []byte {
	var out bytes.Buffer
	appendSeg := func(pts90k uint32, segType byte, payload []byte) {
		var hdr [13]byte
		hdr[0], hdr[1] = 'P', 'G'
		binary.BigEndian.PutUint32(hdr[2:6], pts90k)
		binary.BigEndian.PutUint32(hdr[6:10], 0)
		hdr[10] = segType
		binary.BigEndian.PutUint16(hdr[11:13], uint16(len(payload)))
		out.Write(hdr[:])
		out.Write(payload)
	}

	ptsShow := uint32(45_000)
	var pcs []byte
	pcs = binary.BigEndian.AppendUint16(pcs, canvasW)
	pcs = binary.BigEndian.AppendUint16(pcs, canvasH)
	pcs = append(pcs, 0x10)
	pcs = binary.BigEndian.AppendUint16(pcs, 1)
	pcs = append(pcs, 0x80, 0x00, 0x00, 1)
	pcs = binary.BigEndian.AppendUint16(pcs, 0)
	pcs = append(pcs, 0, 0)
	pcs = binary.BigEndian.AppendUint16(pcs, boxX)
	pcs = binary.BigEndian.AppendUint16(pcs, boxY)
	appendSeg(ptsShow, 0x16, pcs)

	var wds []byte
	wds = append(wds, 1, 0)
	wds = binary.BigEndian.AppendUint16(wds, boxX)
	wds = binary.BigEndian.AppendUint16(wds, boxY)
	wds = binary.BigEndian.AppendUint16(wds, boxW)
	wds = binary.BigEndian.AppendUint16(wds, boxH)
	appendSeg(ptsShow, 0x17, wds)

	// PDS: palette_id=0, version=0, entry 1 = bright white (Y=235, Cr=128, Cb=128, Alpha=255).
	appendSeg(ptsShow, 0x14, []byte{0, 0, 1, 235, 128, 128, 255})

	var rle []byte
	for row := uint16(0); row < boxH; row++ {
		rem := boxW
		for rem > 0 {
			run := rem
			if run > 63 {
				run = 63
			}
			rle = append(rle, 0x00, byte(0x80|run), 1)
			rem -= run
		}
		rle = append(rle, 0x00, 0x00)
	}
	var ods []byte
	ods = binary.BigEndian.AppendUint16(ods, 0)
	ods = append(ods, 0, 0xC0)
	dataLen := uint32(4 + len(rle))
	ods = append(ods, byte(dataLen>>16), byte(dataLen>>8), byte(dataLen))
	ods = binary.BigEndian.AppendUint16(ods, boxW)
	ods = binary.BigEndian.AppendUint16(ods, boxH)
	ods = append(ods, rle...)
	appendSeg(ptsShow, 0x15, ods)
	appendSeg(ptsShow, 0x80, nil)

	ptsClear := uint32(270_000)
	var clearPCS []byte
	clearPCS = binary.BigEndian.AppendUint16(clearPCS, canvasW)
	clearPCS = binary.BigEndian.AppendUint16(clearPCS, canvasH)
	clearPCS = append(clearPCS, 0x10)
	clearPCS = binary.BigEndian.AppendUint16(clearPCS, 2)
	clearPCS = append(clearPCS, 0x00, 0x00, 0x00, 0)
	appendSeg(ptsClear, 0x16, clearPCS)
	appendSeg(ptsClear, 0x80, nil)

	return out.Bytes()
}

func gpuMatrixResolveBin(envKey, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v
	}
	return fallback
}

func gpuMatrixAutoProbe(ctx context.Context, t *testing.T, helperBin string) ffmpeg.HardwareMatrix {
	t.Helper()
	if reqBackend := strings.TrimSpace(os.Getenv("GOBY_HW_BACKEND")); reqBackend != "" {
		return ProbeHardware(ctx, helperBin, reqBackend, strings.TrimSpace(os.Getenv("GOBY_HW_DEVICE")))
	}
	dev := strings.TrimSpace(os.Getenv("GOBY_HW_DEVICE"))
	for _, candidate := range []struct {
		backend string
		defDev  string
	}{
		{ffmpeg.BackendVAAPI, "/dev/dri/renderD128"},
		{ffmpeg.BackendQSV, "/dev/dri/renderD128"},
		{ffmpeg.BackendNVENC, "0"},
	} {
		useDev := dev
		if useDev == "" {
			useDev = candidate.defDev
		}
		m := ProbeHardware(ctx, helperBin, candidate.backend, useDev)
		if m.Backend != "" && m.Backend != ffmpeg.BackendSoftware && len(m.Encode) > 0 {
			return m
		}
	}
	return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
}

func gpuMatrixRunFFmpeg(t *testing.T, ctx context.Context, ffmpegBin string, args ...string) {
	t.Helper()
	full := append([]string{"-y", "-hide_banner", "-loglevel", "error"}, args...)
	cmd := exec.CommandContext(ctx, ffmpegBin, full...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v failed: %v\n%s", args, err, string(out))
	}
}

func gpuMatrixSelectBackendForSpec(matrix ffmpeg.HardwareMatrix, spec *ffmpeg.WindowTranscodeSpec) (ffmpeg.BackendSelection, error) {
	if spec == nil {
		return ffmpeg.BackendSelection{}, fmt.Errorf("nil WindowTranscodeSpec")
	}
	sel := matrix.SelectBackend(ffmpeg.BackendRequest{
		SourceCodec:      spec.SourceCodec,
		SourceBitDepth:   spec.SourceBitDepth,
		SourceChroma:     spec.SourceChroma,
		SourceHDR:        spec.SourceHDR,
		DVProfile:        spec.DVProfile,
		DVBLCompatID:     spec.DVBLCompatID,
		SourceInterlaced: spec.SourceInterlaced,
		PreserveHDR:      spec.PreserveHDR,
		TargetCodec:      spec.VideoCodec,
		TargetBitDepth:   spec.TargetBitDepth,
		BurnSubtitle:     spec.BurnSubtitlePath != "" || spec.BurnSubtitleCodec != "",
	})
	if sel.Encode == "" || sel.Encode == ffmpeg.BackendSoftware {
		return sel, fmt.Errorf("expected hardware encode backend for matrix %q, got software fallback (%+v)", matrix.Backend, sel)
	}
	return sel, nil
}

func gpuMatrixRunWindowCMAF(
	t *testing.T,
	ctx context.Context,
	runner *compute.HelperPoolRunner,
	pool *gpupool.Pool,
	matrix ffmpeg.HardwareMatrix,
	outDir string,
	outName string,
	segmentIndex int,
	spec *ffmpeg.WindowTranscodeSpec,
) string {
	t.Helper()
	sel, selErr := gpuMatrixSelectBackendForSpec(matrix, spec)
	if selErr != nil {
		t.Fatalf("%s: %v", outName, selErr)
	}
	t.Logf("GPU_MATRIX_CASE_BACKEND name=%s seg=%d decode=%s filter=%s encode=%s zero_copy_vaapi=%v",
		outName, segmentIndex, sel.Decode, sel.Filter, sel.Encode, sel.ZeroCopyVAAPI)

	before := pool.Stats()
	var buf bytes.Buffer
	var initBytes, segCount int
	err := runner.RunStreamFrames(ctx, compute.SegmentRequest{
		SessionID:       1,
		AssetID:         1,
		MediaRevision:   1,
		ProfileHash:     strings.TrimSuffix(outName, filepath.Ext(outName)),
		Track:           "muxed",
		SegmentIndex:    segmentIndex,
		GridDurationMS:  spec.GridDurationMS,
		TotalDurationMS: spec.DurationMS * int64(segmentIndex+1),
		Mode:            "window_cmaf",
		WindowSpec:      spec,
	}, func(segIdx int, _ mediaframe.Header, data []byte, isFinal bool) error {
		if len(data) > 0 {
			buf.Write(data)
		}
		if segIdx == -1 {
			initBytes += len(data)
		} else if isFinal {
			segCount++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s (seg %d): RunStreamFrames failed: %v", outName, segmentIndex, err)
	}
	after := pool.Stats()
	if after.FallbackJobs > before.FallbackJobs {
		t.Fatalf("%s (seg %d): unexpected helper fallback during GPU matrix run (before=%d after=%d)",
			outName, segmentIndex, before.FallbackJobs, after.FallbackJobs)
	}
	if after.Respawns > before.Respawns {
		t.Fatalf("%s (seg %d): unexpected helper crash/respawn during GPU matrix run (before=%d after=%d)",
			outName, segmentIndex, before.Respawns, after.Respawns)
	}
	if initBytes == 0 || segCount == 0 {
		t.Fatalf("%s (seg %d): expected non-empty init + >=1 segment, got init=%dB segs=%d", outName, segmentIndex, initBytes, segCount)
	}
	fileName := outName
	if segmentIndex > 0 {
		ext := filepath.Ext(outName)
		fileName = fmt.Sprintf("%s_seg%d%s", strings.TrimSuffix(outName, ext), segmentIndex, ext)
	}
	outPath := filepath.Join(outDir, fileName)
	if err := os.WriteFile(outPath, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write %s: %v", outPath, err)
	}
	return outPath
}

type gpuMatrixVideoInfo struct {
	CodecName              string
	PixFmt                 string
	Width                  int
	Height                 int
	FrameRate              float64
	FieldOrder             string
	ColorPrimaries         string
	ColorTransfer          string
	ColorSpace             string
	HasMasteringDisplay    bool
	HasContentLightLevel   bool
	HasDolbyVisionMetadata bool
	FirstFrameKeyFrame     bool
	HasVideoFrame          bool
	HasVideoStart          bool
	VideoStartSec          float64
	HasAudioStart          bool
	AudioStartSec          float64
	SideDataTypes          []string
}

func gpuMatrixParseRationalFPS(raw string) float64 {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0/0" {
		return 0
	}
	if numStr, denStr, ok := strings.Cut(s, "/"); ok {
		num, err1 := strconv.ParseFloat(numStr, 64)
		den, err2 := strconv.ParseFloat(denStr, 64)
		if err1 == nil && err2 == nil && den > 0 && num > 0 {
			return num / den
		}
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func gpuMatrixParseFFprobeJSON(raw []byte) (gpuMatrixVideoInfo, error) {
	var doc struct {
		Streams []struct {
			CodecType      string `json:"codec_type"`
			CodecName      string `json:"codec_name"`
			PixFmt         string `json:"pix_fmt"`
			Width          int    `json:"width"`
			Height         int    `json:"height"`
			RFrameRate     string `json:"r_frame_rate"`
			AvgFrameRate   string `json:"avg_frame_rate"`
			FieldOrder     string `json:"field_order"`
			ColorPrimaries string `json:"color_primaries"`
			ColorTransfer  string `json:"color_transfer"`
			ColorSpace     string `json:"color_space"`
			SideDataList   []struct {
				SideDataType string `json:"side_data_type"`
			} `json:"side_data_list"`
		} `json:"streams"`
		Frames []struct {
			MediaType    string `json:"media_type"`
			KeyFrame     int    `json:"key_frame"`
			Flags        string `json:"flags"`
			BestEffortTS string `json:"best_effort_timestamp_time"`
			PTSTime      string `json:"pts_time"`
			SideDataList []struct {
				SideDataType string `json:"side_data_type"`
			} `json:"side_data_list"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return gpuMatrixVideoInfo{}, err
	}
	var info gpuMatrixVideoInfo
	found := false
	recordSD := func(sdType string) {
		lower := strings.ToLower(strings.TrimSpace(sdType))
		if lower == "" {
			return
		}
		info.SideDataTypes = append(info.SideDataTypes, sdType)
		if strings.Contains(lower, "mastering display") {
			info.HasMasteringDisplay = true
		}
		if strings.Contains(lower, "content light level") {
			info.HasContentLightLevel = true
		}
		if strings.Contains(lower, "dovi") || strings.Contains(lower, "dolby vision") {
			info.HasDolbyVisionMetadata = true
		}
	}
	for _, st := range doc.Streams {
		if st.CodecType != "video" {
			continue
		}
		found = true
		info.CodecName = strings.ToLower(strings.TrimSpace(st.CodecName))
		info.PixFmt = strings.ToLower(strings.TrimSpace(st.PixFmt))
		info.Width = st.Width
		info.Height = st.Height
		if fps := gpuMatrixParseRationalFPS(st.AvgFrameRate); fps > 0 && fps <= 240 {
			info.FrameRate = fps
		} else if fps := gpuMatrixParseRationalFPS(st.RFrameRate); fps > 0 && fps <= 240 {
			info.FrameRate = fps
		}
		info.FieldOrder = strings.ToLower(strings.TrimSpace(st.FieldOrder))
		info.ColorPrimaries = strings.ToLower(strings.TrimSpace(st.ColorPrimaries))
		info.ColorTransfer = strings.ToLower(strings.TrimSpace(st.ColorTransfer))
		info.ColorSpace = strings.ToLower(strings.TrimSpace(st.ColorSpace))
		for _, sd := range st.SideDataList {
			recordSD(sd.SideDataType)
		}
		break
	}
	parseFrameTime := func(best, pts string) (float64, bool) {
		for _, cand := range []string{best, pts} {
			if s := strings.TrimSpace(cand); s != "" {
				if v, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
					return v, true
				}
			}
		}
		return 0, false
	}
	for _, fr := range doc.Frames {
		mt := strings.ToLower(strings.TrimSpace(fr.MediaType))
		if mt == "" || mt == "video" {
			if !info.HasVideoFrame {
				info.HasVideoFrame = true
				info.FirstFrameKeyFrame = fr.KeyFrame == 1 || strings.Contains(fr.Flags, "K")
			}
			if !info.HasVideoStart {
				if ts, ok := parseFrameTime(fr.BestEffortTS, fr.PTSTime); ok {
					info.HasVideoStart = true
					info.VideoStartSec = ts
				}
			}
			for _, sd := range fr.SideDataList {
				recordSD(sd.SideDataType)
			}
		} else if mt == "audio" && !info.HasAudioStart {
			if ts, ok := parseFrameTime(fr.BestEffortTS, fr.PTSTime); ok {
				info.HasAudioStart = true
				info.AudioStartSec = ts
			}
		}
	}
	if !found {
		return gpuMatrixVideoInfo{}, fmt.Errorf("no video stream found in ffprobe output")
	}
	return info, nil
}

func gpuMatrixProbeVideo(t *testing.T, ctx context.Context, ffprobeBin, filePath string) gpuMatrixVideoInfo {
	t.Helper()
	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-read_intervals", "%+#4",
		"-show_streams",
		"-show_frames",
		"-of", "json",
		filePath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe %s failed: %v\n%s", filePath, err, string(out))
	}
	info, err := gpuMatrixParseFFprobeJSON(out)
	if err != nil {
		t.Fatalf("parse ffprobe JSON for %s: %v\n%s", filePath, err, string(out))
	}
	return info
}

func gpuMatrixValidateClosedGOPAndAVSync(info gpuMatrixVideoInfo) error {
	if !info.HasVideoFrame {
		return fmt.Errorf("no decoded video frames observed")
	}
	if !info.FirstFrameKeyFrame {
		return fmt.Errorf("first decoded video frame is not a closed-GOP keyframe")
	}
	if info.HasVideoStart && info.HasAudioStart {
		driftMS := math.Abs(info.VideoStartSec-info.AudioStartSec) * 1000.0
		limitMS := 45.0
		if info.FrameRate > 0 {
			oneFrameMS := 1000.0 / info.FrameRate
			if oneFrameMS < limitMS {
				limitMS = oneFrameMS
			}
		}
		if driftMS >= limitMS {
			return fmt.Errorf("A/V start drift %.2fms exceeds one-frame bound %.2fms (video=%.4fs audio=%.4fs fps=%.2f)",
				driftMS, limitMS, info.VideoStartSec, info.AudioStartSec, info.FrameRate)
		}
	}
	return nil
}

func gpuMatrixAssertClosedGOPAndAVSync(t *testing.T, label string, info gpuMatrixVideoInfo) {
	t.Helper()
	if err := gpuMatrixValidateClosedGOPAndAVSync(info); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
}

func gpuMatrixAssertBrightSubtitlePeakAt(t *testing.T, ctx context.Context, ffmpegBin, filePath, atSec string, minYMax float64) {
	t.Helper()
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner", "-v", "info",
		"-ss", atSec,
		"-i", filePath,
		"-vf", "signalstats,metadata=mode=print:key=lavfi.signalstats.YMIN,metadata=mode=print:key=lavfi.signalstats.YMAX",
		"-frames:v", "1",
		"-f", "null", "-",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("subtitle signalstats check failed for %s at %ss: %v\n%s", filePath, atSec, err, string(out))
	}
	_, ymin, ymax := gpuMatrixParseSignalStatsNonBlank(string(out))
	if ymax < minYMax {
		t.Fatalf("expected bright burned subtitle peak in %s at %ss (ymax >= %.1f), got ymin=%.1f ymax=%.1f",
			filePath, atSec, minYMax, ymin, ymax)
	}
}

func gpuMatrixAssertBT709VUI(t *testing.T, label string, info gpuMatrixVideoInfo) {
	t.Helper()
	if info.ColorPrimaries != "bt709" || info.ColorTransfer != "bt709" || info.ColorSpace != "bt709" {
		t.Fatalf("%s expected BT.709 VUI tags, got primaries=%q trc=%q space=%q",
			label, info.ColorPrimaries, info.ColorTransfer, info.ColorSpace)
	}
}

func gpuMatrixParseSignalStatsNonBlank(stderr string) (bool, float64, float64) {
	var minSeen = 255.0
	var maxSeen = 0.0
	var gotAny bool
	for _, line := range strings.Split(stderr, "\n") {
		if idx := strings.Index(line, "lavfi.signalstats.YMIN="); idx >= 0 {
			if v, err := strconv.ParseFloat(strings.TrimSpace(line[idx+len("lavfi.signalstats.YMIN="):]), 64); err == nil {
				if v < minSeen {
					minSeen = v
				}
				gotAny = true
			}
		}
		if idx := strings.Index(line, "lavfi.signalstats.YMAX="); idx >= 0 {
			if v, err := strconv.ParseFloat(strings.TrimSpace(line[idx+len("lavfi.signalstats.YMAX="):]), 64); err == nil {
				if v > maxSeen {
					maxSeen = v
				}
				gotAny = true
			}
		}
	}
	return gotAny && (maxSeen-minSeen) >= 16.0, minSeen, maxSeen
}

func gpuMatrixAssertNonBlank(t *testing.T, ctx context.Context, ffmpegBin, filePath string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner", "-v", "info",
		"-i", filePath,
		"-vf", "signalstats,metadata=mode=print:key=lavfi.signalstats.YMIN,metadata=mode=print:key=lavfi.signalstats.YMAX",
		"-frames:v", "12",
		"-f", "null", "-",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("signalstats check failed for %s: %v\n%s", filePath, err, string(out))
	}
	ok, ymin, ymax := gpuMatrixParseSignalStatsNonBlank(string(out))
	if !ok {
		t.Fatalf("blank or flat luma detected in %s: ymin=%.1f ymax=%.1f", filePath, ymin, ymax)
	}
}

func TestGPUMatrixOutputInspectionHelpers(t *testing.T) {
	sample := []byte(`{
		"streams": [{
			"codec_type": "video",
			"codec_name": "hevc",
			"pix_fmt": "yuv420p10le",
			"width": 1920,
			"height": 1080,
			"avg_frame_rate": "24000/1001",
			"field_order": "progressive",
			"color_primaries": "bt2020",
			"color_transfer": "smpte2084",
			"color_space": "bt2020nc",
			"side_data_list": [
				{"side_data_type": "Mastering display metadata"},
				{"side_data_type": "Content light level metadata"},
				{"side_data_type": "DOVI configuration record"}
			]
		}],
		"frames": [
			{"media_type": "video", "key_frame": 1, "best_effort_timestamp_time": "0.000000"},
			{"media_type": "audio", "best_effort_timestamp_time": "0.010000"}
		]
	}`)
	info, err := gpuMatrixParseFFprobeJSON(sample)
	if err != nil {
		t.Fatalf("gpuMatrixParseFFprobeJSON: %v", err)
	}
	if info.CodecName != "hevc" || info.PixFmt != "yuv420p10le" ||
		!info.HasMasteringDisplay || !info.HasContentLightLevel || !info.HasDolbyVisionMetadata {
		t.Fatalf("unexpected parsed video info: %+v", info)
	}
	if err := gpuMatrixValidateClosedGOPAndAVSync(info); err != nil {
		t.Fatalf("expected valid closed-GOP and A/V sync control: %v", err)
	}

	// Reject non-keyframe first frame (open GOP / broken seek boundary).
	nonKF := info
	nonKF.FirstFrameKeyFrame = false
	if err := gpuMatrixValidateClosedGOPAndAVSync(nonKF); err == nil {
		t.Fatal("expected non-keyframe first frame to fail closed-GOP check")
	}

	// Reject A/V drift >= one frame (at 23.976fps, 1 frame ~= 41.7ms).
	drifted := info
	drifted.AudioStartSec = 0.050
	if err := gpuMatrixValidateClosedGOPAndAVSync(drifted); err == nil {
		t.Fatal("expected 50ms A/V drift at 24fps to fail one-frame sync check")
	}

	// Backend route selection must reject silent software fallback on hardware matrices.
	nvencMatrix := ffmpeg.HardwareMatrix{
		Backend: ffmpeg.BackendNVENC,
		Vendor:  ffmpeg.VendorNVIDIA,
		Decode:  []ffmpeg.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{ffmpeg.Chroma420}}},
		Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
		Filters: ffmpeg.FilterCap{VulkanLibplacebo: true, ScaleCUDA: true},
	}
	sel, err := gpuMatrixSelectBackendForSpec(nvencMatrix, &ffmpeg.WindowTranscodeSpec{
		SourceCodec:    "hevc",
		SourceBitDepth: 10,
		SourceChroma:   ffmpeg.Chroma420,
		SourceHDR:      ffmpeg.HDR10,
		VideoCodec:     "h264",
		TargetBitDepth: 8,
	})
	if err != nil || sel.Encode != ffmpeg.BackendNVENC {
		t.Fatalf("expected NVENC hardware encode selection, got sel=%+v err=%v", sel, err)
	}
	if _, err := gpuMatrixSelectBackendForSpec(nvencMatrix, &ffmpeg.WindowTranscodeSpec{
		SourceCodec:    "hevc",
		SourceBitDepth: 10,
		SourceChroma:   ffmpeg.Chroma420,
		VideoCodec:     "av1",
		TargetBitDepth: 10,
	}); err == nil {
		t.Fatal("expected unsupported target codec on GPU matrix to reject silent software fallback")
	}

	// Synthetic PGS SUP builder emits valid PG-prefixed show+clear display sets.
	sup := gpuMatrixMakeSyntheticPGSBoxSUP(1920, 1080, 660, 820, 600, 140)
	if len(sup) < 40 || sup[0] != 'P' || sup[1] != 'G' {
		t.Fatalf("expected valid PG-prefixed PGS SUP bytes, got len=%d", len(sup))
	}

	ok, ymin, ymax := gpuMatrixParseSignalStatsNonBlank("lavfi.signalstats.YMIN=16\nlavfi.signalstats.YMAX=235\n")
	if !ok || ymin != 16 || ymax != 235 {
		t.Fatalf("expected non-blank signalstats, got ok=%v ymin=%.1f ymax=%.1f", ok, ymin, ymax)
	}
	blank, _, _ := gpuMatrixParseSignalStatsNonBlank("lavfi.signalstats.YMIN=16\nlavfi.signalstats.YMAX=16\n")
	if blank {
		t.Fatal("expected flat black signalstats to be rejected as blank")
	}
}
