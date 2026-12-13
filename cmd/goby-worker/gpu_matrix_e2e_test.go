package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// TestMultiVendorGPUMatrixE2E executes the 7-case vendor-agnostic GPU
// verification matrix on any AMD VA-API, Intel QSV/VA-API, or NVIDIA CUDA/NVENC
// host using purely local synthetic fixtures (zero NAS access):
//  1. 8-bit H.264 1080p -> 720p zero-copy
//  2. 10-bit HEVC 4K -> 8-bit H.264 same resolution (P010LE -> NV12)
//  3. HDR10 4K -> SDR 1080p GPU tone-map + BT.709 VUI + non-blank signalstats
//  4. HDR10 4K + ASS text subtitle burn-in (tone-map before subtitle burn-in)
//  5. Dolby Vision P8.1 HDR10-compat -> SDR 1080p
//  6. 1080i H.264 interlaced -> 720p progressive
//  7. 10-bit HEVC HDR10 PreserveHDR -> 10-bit HEVC (BT.2020 + mdcv/clli preserved)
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
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, tmpDir, "case1.mp4", &ffmpeg.WindowTranscodeSpec{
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
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 2: 10-bit HEVC 4K -> 8-bit H.264 same resolution (P010LE -> NV12).
	t.Run("Case2_10bit_HEVC_4K_to_8bit_H264_SameRes", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, tmpDir, "case2.mp4", &ffmpeg.WindowTranscodeSpec{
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
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 3: HDR10 4K -> SDR 1080p GPU tone-map + BT.709 VUI + non-blank signalstats.
	t.Run("Case3_HDR10_4K_to_SDR_1080p_Tonemap_BT709", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, tmpDir, "case3.mp4", &ffmpeg.WindowTranscodeSpec{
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
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 4: HDR10 4K + ASS text subtitle burn-in (tone-map before subtitle burn-in).
	t.Run("Case4_HDR10_4K_ASS_Subtitle_BurnIn", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, tmpDir, "case4.mp4", &ffmpeg.WindowTranscodeSpec{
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
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 5: Dolby Vision P8.1 HDR10-compat -> SDR 1080p.
	t.Run("Case5_DolbyVision_P81_to_SDR_1080p", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, tmpDir, "case5.mp4", &ffmpeg.WindowTranscodeSpec{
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
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 6: 1080i H.264 interlaced -> 720p progressive.
	t.Run("Case6_1080i_H264_Interlaced_to_720p_Progressive", func(t *testing.T) {
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, tmpDir, "case6.mp4", &ffmpeg.WindowTranscodeSpec{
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
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})

	// Case 7: 10-bit HEVC HDR10 PreserveHDR -> 10-bit HEVC (BT.2020 + mdcv/clli preserved).
	t.Run("Case7_10bit_HEVC_HDR10_PreserveHDR", func(t *testing.T) {
		if !matrix.SupportsEncode("hevc", 10) {
			t.Skipf("host GPU (%s/%s) does not support 10-bit HEVC encode", matrix.Backend, matrix.Vendor)
		}
		outMP4 := gpuMatrixRunWindowCMAF(t, ctx, runner, tmpDir, "case7.mp4", &ffmpeg.WindowTranscodeSpec{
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
		gpuMatrixAssertNonBlank(t, ctx, ffmpegBin, outMP4)
	})
}

type gpuMatrixFixtures struct {
	h264_1080p     string
	h264_1080i     string
	hevc4k10_sdr   string
	hevc4k10_hdr10 string
	assSubtitle    string
}

func gpuMatrixBuildSyntheticFixtures(t *testing.T, ctx context.Context, ffmpegBin, dir string) gpuMatrixFixtures {
	t.Helper()
	f := gpuMatrixFixtures{
		h264_1080p:     filepath.Join(dir, "synth_1080p_h264.mkv"),
		h264_1080i:     filepath.Join(dir, "synth_1080i_h264.mkv"),
		hevc4k10_sdr:   filepath.Join(dir, "synth_4k_hevc10_sdr.mkv"),
		hevc4k10_hdr10: filepath.Join(dir, "synth_4k_hevc10_hdr10.mkv"),
		assSubtitle:    filepath.Join(dir, "synth_sub.ass"),
	}

	gpuMatrixRunFFmpeg(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=30:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "30",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		f.h264_1080p,
	)

	gpuMatrixRunFFmpeg(t, ctx, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=30:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5",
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

func gpuMatrixRunWindowCMAF(
	t *testing.T,
	ctx context.Context,
	runner *compute.HelperPoolRunner,
	outDir string,
	outName string,
	spec *ffmpeg.WindowTranscodeSpec,
) string {
	t.Helper()
	var buf bytes.Buffer
	var initBytes, segCount int
	err := runner.RunStreamFrames(ctx, compute.SegmentRequest{
		SessionID:       1,
		AssetID:         1,
		MediaRevision:   1,
		ProfileHash:     strings.TrimSuffix(outName, filepath.Ext(outName)),
		Track:           "muxed",
		SegmentIndex:    0,
		GridDurationMS:  spec.GridDurationMS,
		TotalDurationMS: spec.DurationMS,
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
		t.Fatalf("%s: RunStreamFrames failed: %v", outName, err)
	}
	if initBytes == 0 || segCount == 0 {
		t.Fatalf("%s: expected non-empty init + >=1 segment, got init=%dB segs=%d", outName, initBytes, segCount)
	}
	outPath := filepath.Join(outDir, outName)
	if err := os.WriteFile(outPath, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write %s: %v", outPath, err)
	}
	return outPath
}

type gpuMatrixVideoInfo struct {
	CodecName            string
	PixFmt               string
	Width                int
	Height               int
	FieldOrder           string
	ColorPrimaries       string
	ColorTransfer        string
	ColorSpace           string
	HasMasteringDisplay  bool
	HasContentLightLevel bool
	SideDataTypes        []string
}

func gpuMatrixParseFFprobeJSON(raw []byte) (gpuMatrixVideoInfo, error) {
	var doc struct {
		Streams []struct {
			CodecType      string `json:"codec_type"`
			CodecName      string `json:"codec_name"`
			PixFmt         string `json:"pix_fmt"`
			Width          int    `json:"width"`
			Height         int    `json:"height"`
			FieldOrder     string `json:"field_order"`
			ColorPrimaries string `json:"color_primaries"`
			ColorTransfer  string `json:"color_transfer"`
			ColorSpace     string `json:"color_space"`
			SideDataList   []struct {
				SideDataType string `json:"side_data_type"`
			} `json:"side_data_list"`
		} `json:"streams"`
		Frames []struct {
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
		info.FieldOrder = strings.ToLower(strings.TrimSpace(st.FieldOrder))
		info.ColorPrimaries = strings.ToLower(strings.TrimSpace(st.ColorPrimaries))
		info.ColorTransfer = strings.ToLower(strings.TrimSpace(st.ColorTransfer))
		info.ColorSpace = strings.ToLower(strings.TrimSpace(st.ColorSpace))
		for _, sd := range st.SideDataList {
			recordSD(sd.SideDataType)
		}
		break
	}
	for _, fr := range doc.Frames {
		for _, sd := range fr.SideDataList {
			recordSD(sd.SideDataType)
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
		"-select_streams", "v:0",
		"-read_intervals", "%+#2",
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
			"field_order": "progressive",
			"color_primaries": "bt2020",
			"color_transfer": "smpte2084",
			"color_space": "bt2020nc",
			"side_data_list": [
				{"side_data_type": "Mastering display metadata"},
				{"side_data_type": "Content light level metadata"}
			]
		}]
	}`)
	info, err := gpuMatrixParseFFprobeJSON(sample)
	if err != nil {
		t.Fatalf("gpuMatrixParseFFprobeJSON: %v", err)
	}
	if info.CodecName != "hevc" || info.PixFmt != "yuv420p10le" || !info.HasMasteringDisplay || !info.HasContentLightLevel {
		t.Fatalf("unexpected parsed video info: %+v", info)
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
