package ffmpeg

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func amdVAAPIMatrix() HardwareMatrix {
	return HardwareMatrix{
		Backend:    BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Vendor:     VendorAMD,
		Decode: []CodecCap{
			{Codec: "h264", Profiles: []string{"main", "high"}, MaxBitDepth: 8, Chroma: []string{Chroma420}},
			{Codec: "hevc", Profiles: []string{"main", "main10"}, MaxBitDepth: 10, Chroma: []string{Chroma420}},
			{Codec: "av1", Profiles: []string{"main"}, MaxBitDepth: 10, Chroma: []string{Chroma420}},
		},
		Encode: []CodecCap{
			{Codec: "h264", Profiles: []string{"main", "high"}, MaxBitDepth: 8, Chroma: []string{Chroma420}},
			{Codec: "hevc", Profiles: []string{"main", "main10"}, MaxBitDepth: 10, Chroma: []string{Chroma420}},
			{Codec: "av1", Profiles: []string{"main"}, MaxBitDepth: 10, Chroma: []string{Chroma420}},
		},
		Filters: FilterCap{
			ScaleVAAPI:       true,
			DeinterlaceVAAPI: false, // AMD radeonsi gfx1150 broken VPP deinterlace
			VulkanLibplacebo: true,
			VulkanYadif:      true,
		},
	}
}

func flagValue(t *testing.T, args []string, flag string) string {
	t.Helper()
	idx := slices.Index(args, flag)
	if idx < 0 || idx+1 >= len(args) {
		t.Fatalf("flag %q not found in args: %v", flag, args)
	}
	return args[idx+1]
}

func allFlagValues(args []string, flag string) []string {
	var vals []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			vals = append(vals, args[i+1])
		}
	}
	return vals
}

func TestVAAPIZeroCopy8BitAnd10BitSDR(t *testing.T) {
	t.Run("8-bit SDR uses scale_vaapi=1920:1080:nv12 without hwdownload/hwupload", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/movie.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			TargetBitDepth:   8,
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceChroma:     Chroma420,
			Hardware:         amdVAAPIMatrix(),
			Threads:          4,
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}

		vf := flagValue(t, args, "-vf")
		if vf != "scale_vaapi=1920:1080:nv12" {
			t.Fatalf("-vf = %q, want %q", vf, "scale_vaapi=1920:1080:nv12")
		}
		if strings.Contains(vf, "hwdownload") || strings.Contains(vf, "hwupload") {
			t.Fatalf("zero-copy VA-API filter must not transfer via CPU: %q", vf)
		}
		if got := flagValue(t, args, "-hwaccel"); got != "vaapi" {
			t.Fatalf("-hwaccel = %q, want vaapi", got)
		}
		if got := flagValue(t, args, "-c:v"); got != "h264_vaapi" {
			t.Fatalf("-c:v = %q, want h264_vaapi", got)
		}
	})

	t.Run("10-bit SDR uses scale_vaapi=1920:1080:p010le without hwdownload/hwupload", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/anime10bit.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "hevc",
			TargetWidth:      1920,
			TargetHeight:     1080,
			TargetBitDepth:   10,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     Chroma420,
			Hardware:         amdVAAPIMatrix(),
			Threads:          4,
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}

		vf := flagValue(t, args, "-vf")
		if vf != "scale_vaapi=1920:1080:p010le" {
			t.Fatalf("-vf = %q, want %q", vf, "scale_vaapi=1920:1080:p010le")
		}
		if strings.Contains(vf, "hwdownload") || strings.Contains(vf, "hwupload") {
			t.Fatalf("zero-copy 10-bit VA-API filter must not transfer via CPU: %q", vf)
		}
		if got := flagValue(t, args, "-c:v"); got != "hevc_vaapi" {
			t.Fatalf("-c:v = %q, want hevc_vaapi", got)
		}
		if got := flagValue(t, args, "-profile:v"); got != "main10" {
			t.Fatalf("-profile:v = %q, want main10", got)
		}
		if got := flagValue(t, args, "-tag:v"); got != "hvc1" {
			t.Fatalf("-tag:v = %q, want hvc1 for vaapi hevc", got)
		}
	})
}

func TestAMDDeinterlaceSafety(t *testing.T) {
	t.Run("AMD DeinterlaceVAAPI=false routes interlaced through Vulkan YADIF", func(t *testing.T) {
		hw := amdVAAPIMatrix()
		hw.Filters.DeinterlaceVAAPI = false
		hw.Filters.VulkanYadif = true

		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/interlaced.ts",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceChroma:     Chroma420,
			SourceInterlaced: true,
			Hardware:         hw,
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}

		vf := flagValue(t, args, "-vf")
		if strings.Contains(vf, "deinterlace_vaapi") {
			t.Fatalf("AMD with DeinterlaceVAAPI=false must never emit deinterlace_vaapi: %q", vf)
		}
		if !strings.Contains(vf, "libplacebo=") || !strings.Contains(vf, "deinterlace=yadif:send_fields=0") {
			t.Fatalf("expected Vulkan libplacebo YADIF filter, got %q", vf)
		}
		if got := flagValue(t, args, "-field_order"); got != "progressive" {
			t.Fatalf("-field_order = %q, want progressive", got)
		}
	})

	t.Run("AMD DeinterlaceVAAPI=false without VulkanYadif falls back to software bwdif", func(t *testing.T) {
		hw := amdVAAPIMatrix()
		hw.Filters.DeinterlaceVAAPI = false
		hw.Filters.VulkanYadif = false

		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/interlaced.ts",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceChroma:     Chroma420,
			SourceInterlaced: true,
			Hardware:         hw,
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}

		vf := flagValue(t, args, "-vf")
		if strings.Contains(vf, "deinterlace_vaapi") {
			t.Fatalf("must never emit deinterlace_vaapi when DeinterlaceVAAPI=false: %q", vf)
		}
		if !strings.Contains(vf, "bwdif=mode=send_frame:parity=auto:deint=all") {
			t.Fatalf("expected software bwdif fallback, got %q", vf)
		}
	})

	t.Run("verified DeinterlaceVAAPI=true allows zero-copy deinterlace_vaapi", func(t *testing.T) {
		hw := amdVAAPIMatrix()
		hw.Vendor = VendorIntel
		hw.Filters.DeinterlaceVAAPI = true

		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/interlaced.ts",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceChroma:     Chroma420,
			SourceInterlaced: true,
			Hardware:         hw,
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}

		vf := flagValue(t, args, "-vf")
		want := "deinterlace_vaapi=mode=default:rate=frame:auto=0,scale_vaapi=1920:1080:nv12"
		if vf != want {
			t.Fatalf("-vf = %q, want %q", vf, want)
		}
	})
}

func TestHDRToneMappingVulkanAndSoftwareFallback(t *testing.T) {
	t.Run("HDR10 uses Vulkan libplacebo when supported", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/hdr10.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     Chroma420,
			SourceHDR:        HDR10,
			Hardware:         amdVAAPIMatrix(),
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}

		vf := flagValue(t, args, "-vf")
		if !strings.HasPrefix(vf, "hwmap=derive_device=vulkan,") {
			t.Fatalf("expected zero-copy VA-API->Vulkan hwmap input, got %q", vf)
		}
		if !strings.Contains(vf, "libplacebo=w=1920:h=1080:format=nv12:colorspace=bt709:color_primaries=bt709:color_trc=bt709:range=tv:apply_dolbyvision=0:tonemapping=bt.2390:peak_detect=0") {
			t.Fatalf("expected Vulkan libplacebo GPU-scaled HDR10 tone-map, got %q", vf)
		}
		if strings.Contains(vf, "scale=w=1920:h=1080") {
			t.Fatalf("must not fall back to CPU scale when libplacebo already scaled on GPU: %q", vf)
		}
		if !strings.Contains(vf, "hwupload=derive_device=vaapi:extra_hw_frames=64") {
			t.Fatalf("expected derived VA-API upload after Vulkan libplacebo, got %q", vf)
		}
		initDevs := allFlagValues(args, "-init_hw_device")
		if !slices.Contains(initDevs, "vulkan=gobyvk@gobydrm") {
			t.Fatalf("expected derived Vulkan hw device, got %v", initDevs)
		}
		if got := flagValue(t, args, "-color_primaries"); got != "bt709" {
			t.Fatalf("-color_primaries = %q, want bt709", got)
		}
	})

	t.Run("Dolby Vision forces software decode and Vulkan libplacebo apply_dolbyvision=1", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/dovi.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     Chroma420,
			SourceHDR:        HDRDolbyVision,
			Hardware:         amdVAAPIMatrix(),
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}

		if slices.Contains(args, "-hwaccel") {
			t.Fatalf("Dolby Vision must decode in software to preserve RPU side data: %v", args)
		}
		vf := flagValue(t, args, "-vf")
		if !strings.Contains(vf, "apply_dolbyvision=1") {
			t.Fatalf("expected apply_dolbyvision=1 in libplacebo filter, got %q", vf)
		}
		if !strings.Contains(vf, "sidedata=mode=delete:type=DOVI_RPU_BUFFER") {
			t.Fatalf("expected DOVI_RPU_BUFFER side-data deletion, got %q", vf)
		}
	})

	t.Run("HDR10 falls back to software zscale+tonemap when VulkanLibplacebo is false", func(t *testing.T) {
		hw := amdVAAPIMatrix()
		hw.Filters.VulkanLibplacebo = false

		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/hdr10.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     Chroma420,
			SourceHDR:        HDR10,
			Hardware:         hw,
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}

		vf := flagValue(t, args, "-vf")
		if strings.Contains(vf, "libplacebo") {
			t.Fatalf("must not emit libplacebo when VulkanLibplacebo=false: %q", vf)
		}
		if !strings.Contains(vf, "zscale=transferin=smpte2084") || !strings.Contains(vf, "tonemap=tonemap=hable:desat=2.0") {
			t.Fatalf("expected software zscale/tonemap HDR fallback, got %q", vf)
		}
	})
}

func Test10Bit422GracefulFallbackOn420OnlyGPU(t *testing.T) {
	hw := amdVAAPIMatrix()

	if hw.SupportsDecode("hevc", 10, Chroma422) {
		t.Fatalf("4:2:0-only GPU must report SupportsDecode(hevc, 10, 422) == false")
	}
	if !hw.SupportsDecode("hevc", 10, Chroma420) {
		t.Fatalf("GPU must report SupportsDecode(hevc, 10, 420) == true")
	}

	sel := hw.SelectBackend(BackendRequest{
		SourceCodec:    "hevc",
		SourceBitDepth: 10,
		SourceChroma:   Chroma422,
		TargetCodec:    "hevc",
		TargetBitDepth: 10,
	})
	if sel.Decode != BackendSoftware {
		t.Fatalf("Decode = %q, want software fallback for 10-bit 4:2:2", sel.Decode)
	}
	if sel.Encode != BackendVAAPI {
		t.Fatalf("Encode = %q, want vaapi (GPU still supports 10-bit HEVC encode)", sel.Encode)
	}
	if sel.ZeroCopyVAAPI {
		t.Fatalf("ZeroCopyVAAPI = true, want false when decode falls back to software")
	}

	args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
		Input:            "/media/prores_hevc_422_10bit.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "hevc",
		TargetWidth:      1920,
		TargetHeight:     1080,
		TargetBitDepth:   10,
		SourceCodec:      "hevc",
		SourceBitDepth:   10,
		SourceChroma:     "4:2:2",
		Hardware:         hw,
	})
	if err != nil {
		t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
	}
	if slices.Contains(args, "-hwaccel") {
		t.Fatalf("10-bit 4:2:2 must not emit -hwaccel on 4:2:0-only GPU: %v", args)
	}
	vf := flagValue(t, args, "-vf")
	if strings.Contains(vf, "scale_vaapi") || strings.Contains(vf, "hwdownload") {
		t.Fatalf("software decode fallback must not use scale_vaapi or hwdownload: %q", vf)
	}
	if !strings.Contains(vf, "format=p010le,hwupload=extra_hw_frames=64") {
		t.Fatalf("expected p010le upload to VA-API encoder, got %q", vf)
	}
}

func TestTier2AudioOnlyCMAF(t *testing.T) {
	t.Run("file input with pre-roll seek and accurate trim to pipe:1", func(t *testing.T) {
		args, err := BuildAudioCMAFArgs(AudioTranscodeSpec{
			Input:             "/media/truehd.mkv",
			InputFormat:       "matroska",
			AudioStreamIndex:  2,
			AudioCodec:        "aac",
			Channels:          6,
			BitrateBPS:        384_000,
			SampleRate:        48000,
			StartMS:           60_000,
			PreRollMS:         1_500,
			SegmentDurationMS: 4_000,
			Threads:           2,
		})
		if err != nil {
			t.Fatalf("BuildAudioCMAFArgs failed: %v", err)
		}

		for _, flag := range []string{"-vn", "-sn", "-dn"} {
			if !slices.Contains(args, flag) {
				t.Fatalf("expected %q in audio CMAF args: %v", flag, args)
			}
		}
		if got := flagValue(t, args, "-movflags"); got != "frag_keyframe+empty_moov+delay_moov+default_base_moof+frag_discont" {
			t.Fatalf("-movflags = %q, want CMAF flags", got)
		}
		if got := flagValue(t, args, "-frag_duration"); got != "4000000" {
			t.Fatalf("-frag_duration = %q, want 4000000", got)
		}
		if got := flagValue(t, args, "-map"); got != "0:2" {
			t.Fatalf("-map = %q, want 0:2", got)
		}
		if got := flagValue(t, args, "-c:a"); got != "aac" {
			t.Fatalf("-c:a = %q, want aac", got)
		}
		if got := flagValue(t, args, "-output_ts_offset"); got != "60.000" {
			t.Fatalf("-output_ts_offset = %q, want 60.000", got)
		}
		if args[len(args)-1] != "pipe:1" {
			t.Fatalf("output = %q, want pipe:1", args[len(args)-1])
		}

		// Verify pre-input seek is 58.500 and post-input trim is 1.500.
		ssVals := allFlagValues(args, "-ss")
		if !slices.Equal(ssVals, []string{"58.500", "1.500"}) {
			t.Fatalf("-ss values = %v, want [58.500 1.500]", ssVals)
		}
		iIdx := slices.Index(args, "-i")
		firstSS := slices.Index(args, "-ss")
		if firstSS >= iIdx {
			t.Fatalf("expected fast seek -ss before -i: %v", args)
		}
	})

	t.Run("pipe:0 opus input applies only post-input pre-roll trim", func(t *testing.T) {
		args, err := BuildAudioCMAFArgs(AudioTranscodeSpec{
			Input:            "pipe:0",
			InputFormat:      "matroska",
			AudioStreamIndex: 0,
			AudioCodec:       "opus",
			StartMS:          120_000,
			PreRollMS:        500,
		})
		if err != nil {
			t.Fatalf("BuildAudioCMAFArgs failed: %v", err)
		}
		if got := flagValue(t, args, "-c:a"); got != "libopus" {
			t.Fatalf("-c:a = %q, want libopus", got)
		}
		if got := flagValue(t, args, "-output_ts_offset"); got != "120.000" {
			t.Fatalf("-output_ts_offset = %q, want 120.000", got)
		}
		ssVals := allFlagValues(args, "-ss")
		if !slices.Equal(ssVals, []string{"0.500"}) {
			t.Fatalf("pipe:0 -ss values = %v, want [0.500]", ssVals)
		}
		iIdx := slices.Index(args, "-i")
		ssIdx := slices.Index(args, "-ss")
		if ssIdx <= iIdx {
			t.Fatalf("pipe:0 pre-roll -ss must come after -i: %v", args)
		}
	})
}

func TestTier3DeterministicGridAndPreRoll(t *testing.T) {
	args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
		Input:            "/media/movie.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		StartMS:          120_000,
		PreRollMS:        2_500,
		DurationMS:       24_000,
		GridDurationMS:   4_000,
		VideoCodec:       "h264",
		VideoBitrateBPS:  6_000_000,
		AudioCodec:       "aac",
		AudioChannels:    2,
		AudioBitrateBPS:  192_000,
		Threads:          4,
	})
	if err != nil {
		t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
	}

	if got := flagValue(t, args, "-force_key_frames"); got != "expr:gte(t,n_forced*4.000)" {
		t.Fatalf("-force_key_frames = %q, want expr:gte(t,n_forced*4.000)", got)
	}
	if got := flagValue(t, args, "-t"); got != "24.000" {
		t.Fatalf("-t = %q, want 24.000", got)
	}
	ssVals := allFlagValues(args, "-ss")
	if !slices.Equal(ssVals, []string{"117.500", "2.500"}) {
		t.Fatalf("-ss values = %v, want [117.500 2.500]", ssVals)
	}
	if got := flagValue(t, args, "-movflags"); got != cmafChunkedMovFlags {
		t.Fatalf("-movflags = %q, want %q", got, cmafChunkedMovFlags)
	}
	if got := flagValue(t, args, "-frag_duration"); got != "500000" {
		t.Fatalf("-frag_duration = %q, want 500000", got)
	}
	if got := flagValue(t, args, "-flush_packets"); got != "1" {
		t.Fatalf("-flush_packets = %q, want 1", got)
	}
	if got := flagValue(t, args, "-output_ts_offset"); got != "120.000" {
		t.Fatalf("-output_ts_offset = %q, want 120.000", got)
	}
	if slices.Contains(args, "-bf") {
		t.Fatalf("closed-GOP transcode must not emit -bf 0: %v", args)
	}
	if got := flagValue(t, args, "-crf"); got != "21" {
		t.Fatalf("-crf = %q, want 21", got)
	}
	if slices.Contains(args, "-b:v") {
		t.Fatalf("software libx264 should use quality-capped VBV without -b:v: %v", args)
	}
	if got := flagValue(t, args, "-maxrate"); got != "6000000" {
		t.Fatalf("-maxrate = %q, want 6000000", got)
	}
	if got := flagValue(t, args, "-bufsize"); got != "12000000" {
		t.Fatalf("-bufsize = %q, want 12000000", got)
	}
	if got := flagValue(t, args, "-threads"); got != "4" {
		t.Fatalf("-threads = %q, want 4", got)
	}
	if args[len(args)-1] != "pipe:1" {
		t.Fatalf("output = %q, want pipe:1", args[len(args)-1])
	}
}

func TestWindowCMAFChunkDurationModes(t *testing.T) {
	t.Run("disabled_negative_uses_frag_keyframe", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/movie.mkv",
			VideoStreamIndex: 0,
			GridDurationMS:   4_000,
			ChunkDurationMS:  -1,
			VideoCodec:       "h264",
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs: %v", err)
		}
		if got := flagValue(t, args, "-movflags"); got != cmafMovFlags {
			t.Fatalf("-movflags = %q, want %q", got, cmafMovFlags)
		}
		if slices.Contains(args, "-frag_duration") {
			t.Fatalf("expected no -frag_duration when chunking disabled: %v", args)
		}
		if slices.Contains(args, "-flush_packets") {
			t.Fatalf("expected no -flush_packets when chunking disabled: %v", args)
		}
	})

	t.Run("custom_chunk_duration_emits_chunked_flags", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/movie.mkv",
			VideoStreamIndex: 0,
			GridDurationMS:   4_000,
			ChunkDurationMS:  1_000,
			VideoCodec:       "h264",
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs: %v", err)
		}
		if got := flagValue(t, args, "-force_key_frames"); got != "expr:gte(t,n_forced*4.000)" {
			t.Fatalf("-force_key_frames = %q, want 4.000 grid", got)
		}
		if got := flagValue(t, args, "-movflags"); got != cmafChunkedMovFlags {
			t.Fatalf("-movflags = %q, want %q", got, cmafChunkedMovFlags)
		}
		if got := flagValue(t, args, "-frag_duration"); got != "1000000" {
			t.Fatalf("-frag_duration = %q, want 1000000", got)
		}
		if got := flagValue(t, args, "-flush_packets"); got != "1" {
			t.Fatalf("-flush_packets = %q, want 1", got)
		}
	})

	t.Run("short_grid_under_2s_defaults_to_non_chunked", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/movie.mkv",
			VideoStreamIndex: 0,
			GridDurationMS:   1_000,
			VideoCodec:       "h264",
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs: %v", err)
		}
		if got := flagValue(t, args, "-movflags"); got != cmafMovFlags {
			t.Fatalf("-movflags = %q, want %q", got, cmafMovFlags)
		}
		if slices.Contains(args, "-frag_duration") {
			t.Fatalf("expected no -frag_duration on 1s grid by default: %v", args)
		}
	})
}

func TestClosedGOPBFramesAndQualityCappedVBV(t *testing.T) {
	t.Run("software libx265 uses crf 21 + VBV and preserves closed-GOP B-frames", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/movie.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "hevc",
			TargetBitDepth:   10,
			VideoBitrateBPS:  8_000_000,
			Threads:          4,
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}
		if slices.Contains(args, "-bf") {
			t.Fatalf("libx265 must not emit -bf 0: %v", args)
		}
		if slices.Contains(args, "-output_ts_offset") {
			t.Fatalf("StartMS=0 must not emit -output_ts_offset: %v", args)
		}
		if got := flagValue(t, args, "-crf"); got != "21" {
			t.Fatalf("-crf = %q, want 21", got)
		}
		if slices.Contains(args, "-b:v") {
			t.Fatalf("software libx265 should use quality-capped VBV without -b:v: %v", args)
		}
		if got := flagValue(t, args, "-maxrate"); got != "8000000" {
			t.Fatalf("-maxrate = %q, want 8000000", got)
		}
		if got := flagValue(t, args, "-bufsize"); got != "16000000" {
			t.Fatalf("-bufsize = %q, want 16000000", got)
		}
		if got := flagValue(t, args, "-flags"); got != "+cgop" {
			t.Fatalf("-flags = %q, want +cgop", got)
		}
		if got := flagValue(t, args, "-x265-params"); !strings.Contains(got, "open-gop=0") {
			t.Fatalf("-x265-params = %q, want open-gop=0", got)
		}
	})

	t.Run("hardware VAAPI and software AV1 keep -b:v + VBV and omit -bf 0", func(t *testing.T) {
		vaapiArgs, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/movie.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
			VideoBitrateBPS:  4_000_000,
			Hardware:         amdVAAPIMatrix(),
		})
		if err != nil {
			t.Fatalf("VAAPI BuildWindowCMAFArgs failed: %v", err)
		}
		if slices.Contains(vaapiArgs, "-bf") {
			t.Fatalf("VAAPI must not emit -bf 0: %v", vaapiArgs)
		}
		if slices.Contains(vaapiArgs, "-crf") {
			t.Fatalf("VAAPI must not emit -crf: %v", vaapiArgs)
		}
		if got := flagValue(t, vaapiArgs, "-b:v"); got != "4000000" {
			t.Fatalf("VAAPI -b:v = %q, want 4000000", got)
		}
		if got := flagValue(t, vaapiArgs, "-maxrate"); got != "4000000" {
			t.Fatalf("VAAPI -maxrate = %q, want 4000000", got)
		}
		if got := flagValue(t, vaapiArgs, "-bufsize"); got != "8000000" {
			t.Fatalf("VAAPI -bufsize = %q, want 8000000", got)
		}

		av1Args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/movie.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "av1",
			VideoBitrateBPS:  3_000_000,
		})
		if err != nil {
			t.Fatalf("AV1 BuildWindowCMAFArgs failed: %v", err)
		}
		if slices.Contains(av1Args, "-bf") || slices.Contains(av1Args, "-crf") {
			t.Fatalf("AV1 must not emit -bf or -crf: %v", av1Args)
		}
		if got := flagValue(t, av1Args, "-b:v"); got != "3000000" {
			t.Fatalf("AV1 -b:v = %q, want 3000000", got)
		}
	})

	t.Run("audio CMAF omits -output_ts_offset when StartMS is zero", func(t *testing.T) {
		args, err := BuildAudioCMAFArgs(AudioTranscodeSpec{
			Input:            "/media/audio.mkv",
			AudioStreamIndex: 1,
			AudioCodec:       "aac",
		})
		if err != nil {
			t.Fatalf("BuildAudioCMAFArgs failed: %v", err)
		}
		if slices.Contains(args, "-output_ts_offset") {
			t.Fatalf("StartMS=0 must not emit -output_ts_offset: %v", args)
		}
	})
}

func TestHardwareBackendsNVENCQSVAndSoftwareEncoders(t *testing.T) {
	t.Run("NVENC full hardware", func(t *testing.T) {
		hw := HardwareMatrix{
			Backend:    BackendNVENC,
			DevicePath: "0",
			Vendor:     VendorNVIDIA,
			Decode:     []CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{Chroma420}}},
			Encode:     []CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{Chroma420}}},
		}
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/test.mp4",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
			Hardware:         hw,
		})
		if err != nil {
			t.Fatalf("NVENC build failed: %v", err)
		}
		if got := flagValue(t, args, "-hwaccel"); got != "cuda" {
			t.Fatalf("-hwaccel = %q, want cuda", got)
		}
		if got := flagValue(t, args, "-c:v"); got != "h264_nvenc" {
			t.Fatalf("-c:v = %q, want h264_nvenc", got)
		}
	})

	t.Run("QSV full hardware", func(t *testing.T) {
		hw := HardwareMatrix{
			Backend:    BackendQSV,
			DevicePath: "/dev/dri/renderD128",
			Vendor:     VendorIntel,
			Decode:     []CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}}},
			Encode:     []CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}}},
		}
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/test.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "hevc",
			TargetBitDepth:   10,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			Hardware:         hw,
		})
		if err != nil {
			t.Fatalf("QSV build failed: %v", err)
		}
		if got := flagValue(t, args, "-hwaccel"); got != "qsv" {
			t.Fatalf("-hwaccel = %q, want qsv", got)
		}
		if got := flagValue(t, args, "-c:v"); got != "hevc_qsv" {
			t.Fatalf("-c:v = %q, want hevc_qsv", got)
		}
	})

	t.Run("software AV1 and subtitle burn-in disables VA-API zero-copy", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/sub.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "av1",
			SourceCodec:      "h264",
			BurnSubtitlePath: "/tmp/sub:1 [en].ass",
			Threads:          6,
		})
		if err != nil {
			t.Fatalf("software AV1 build failed: %v", err)
		}
		if got := flagValue(t, args, "-c:v"); got != "libaom-av1" {
			t.Fatalf("-c:v = %q, want libaom-av1", got)
		}
		vf := flagValue(t, args, "-vf")
		if !strings.Contains(vf, `subtitles=filename=/tmp/sub\:1 \[en\].ass`) {
			t.Fatalf("subtitle burn-in path not properly escaped: %q", vf)
		}
	})
}

func TestBuildProgressiveArgs(t *testing.T) {
	args, err := BuildProgressiveArgs(ProgressiveSpec{
		Input:            "/media/movie.mkv",
		Container:        "webm",
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		StartMS:          45_250,
		DurationMS:       60_000,
		VideoCodec:       "vp9",
		TargetWidth:      1280,
		TargetHeight:     720,
		AudioCodec:       "opus",
		AudioChannels:    2,
		Threads:          4,
	})
	if err != nil {
		t.Fatalf("BuildProgressiveArgs failed: %v", err)
	}
	if got := flagValue(t, args, "-ss"); got != "45.250" {
		t.Fatalf("-ss = %q, want 45.250", got)
	}
	if got := flagValue(t, args, "-t"); got != "60.000" {
		t.Fatalf("-t = %q, want 60.000", got)
	}
	if got := flagValue(t, args, "-c:v"); got != "libvpx-vp9" {
		t.Fatalf("-c:v = %q, want libvpx-vp9", got)
	}
	if got := flagValue(t, args, "-c:a"); got != "libopus" {
		t.Fatalf("-c:a = %q, want libopus", got)
	}
	if got := flagValue(t, args, "-f"); got != "webm" {
		t.Fatalf("-f = %q, want webm", got)
	}
	if args[len(args)-1] != "pipe:1" {
		t.Fatalf("output = %q, want pipe:1", args[len(args)-1])
	}
}

func TestBuildSubtitleExtractArgs(t *testing.T) {
	t.Run("single-pass subtitles and explicit attachment targets", func(t *testing.T) {
		args, err := BuildSubtitleExtractArgs(SubtitleExtractSpec{
			Input:       "/media/anime.mkv",
			InputFormat: "matroska",
			Attachments: []AttachmentExtractTarget{
				{StreamIndex: 5, OutputPath: "/tmp/fonts/NotoSans.ttf"},
				{StreamIndex: 6, OutputPath: "/tmp/fonts/NotoSerif.otf"},
			},
			Tracks: []SubtitleExtractTrack{
				{StreamIndex: 2, Codec: "copy", OutputPath: "/tmp/subs/en.ass"},
				{StreamIndex: 3, Codec: "webvtt", OutputPath: "/tmp/subs/zh.vtt"},
			},
			Threads: 2,
		})
		if err != nil {
			t.Fatalf("BuildSubtitleExtractArgs failed: %v", err)
		}

		iIdx := slices.Index(args, "-i")
		if iIdx < 0 {
			t.Fatalf("missing -i in %v", args)
		}
		att5Idx := slices.Index(args, "-dump_attachment:5")
		att6Idx := slices.Index(args, "-dump_attachment:6")
		if att5Idx < 0 || att6Idx < 0 || att5Idx >= iIdx || att6Idx >= iIdx {
			t.Fatalf("-dump_attachment options must precede -i: %v", args)
		}
		maps := allFlagValues(args, "-map")
		if !slices.Equal(maps, []string{"0:2", "0:3"}) {
			t.Fatalf("-map values = %v, want [0:2 0:3]", maps)
		}
		if !slices.Contains(args, "/tmp/subs/en.ass") || !slices.Contains(args, "/tmp/subs/zh.vtt") {
			t.Fatalf("missing subtitle output paths in %v", args)
		}
	})

	t.Run("DumpAttachmentsDir emits -dump_attachment:t empty string before -i", func(t *testing.T) {
		args, err := BuildSubtitleExtractArgs(SubtitleExtractSpec{
			Input:              "/media/anime.mkv",
			DumpAttachmentsDir: "/tmp/att",
			Tracks: []SubtitleExtractTrack{
				{StreamIndex: 2, Codec: "copy", OutputPath: "/tmp/subs/en.ass"},
			},
		})
		if err != nil {
			t.Fatalf("BuildSubtitleExtractArgs failed: %v", err)
		}
		iIdx := slices.Index(args, "-i")
		dumpIdx := slices.Index(args, "-dump_attachment:t")
		if dumpIdx < 0 || dumpIdx >= iIdx || args[dumpIdx+1] != "" {
			t.Fatalf("expected -dump_attachment:t \"\" before -i, got %v", args)
		}
	})
}

func TestPreserveHDRPipeline(t *testing.T) {
	t.Run("HDR10 with PreserveHDR stays on zero-copy VA-API 10-bit without VulkanLibplacebo", func(t *testing.T) {
		hw := amdVAAPIMatrix()
		hw.Filters.VulkanLibplacebo = false

		sel := hw.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceChroma:   Chroma420,
			SourceHDR:      HDR10,
			PreserveHDR:    true,
			TargetCodec:    "hevc",
		})
		if !sel.ZeroCopyVAAPI || sel.Filter != BackendVAAPI || sel.Decode != BackendVAAPI || sel.Encode != BackendVAAPI {
			t.Fatalf("expected zero-copy VA-API for PreserveHDR HDR10, got %+v", sel)
		}

		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/hdr10.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "hevc",
			TargetWidth:      1920,
			TargetHeight:     1080,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     Chroma420,
			SourceHDR:        HDR10,
			PreserveHDR:      true,
			Hardware:         hw,
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}
		vf := flagValue(t, args, "-vf")
		if vf != "scale_vaapi=1920:1080:p010le" {
			t.Fatalf("-vf = %q, want scale_vaapi=1920:1080:p010le", vf)
		}
		if strings.Contains(vf, "libplacebo") || strings.Contains(vf, "sidedata=mode=delete") {
			t.Fatalf("PreserveHDR must not tone-map or strip HDR side data: %q", vf)
		}
		if got := flagValue(t, args, "-color_primaries"); got != "bt2020" {
			t.Fatalf("-color_primaries = %q, want bt2020", got)
		}
		if got := flagValue(t, args, "-color_trc"); got != "smpte2084" {
			t.Fatalf("-color_trc = %q, want smpte2084", got)
		}
		if got := flagValue(t, args, "-colorspace"); got != "bt2020nc" {
			t.Fatalf("-colorspace = %q, want bt2020nc", got)
		}
		if got := flagValue(t, args, "-profile:v"); got != "main10" {
			t.Fatalf("-profile:v = %q, want main10", got)
		}
		if got := flagValue(t, args, "-tag:v"); got != "hvc1" {
			t.Fatalf("-tag:v = %q, want hvc1", got)
		}
	})

	t.Run("HLG with PreserveHDR emits arib-std-b67 and 10-bit software format", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/hlg.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "hevc",
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceHDR:        HDRHLG,
			PreserveHDR:      true,
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}
		vf := flagValue(t, args, "-vf")
		if strings.Contains(vf, "tonemap") || strings.Contains(vf, "zscale") || strings.Contains(vf, "sidedata=mode=delete") {
			t.Fatalf("PreserveHDR HLG must not tone-map: %q", vf)
		}
		if got := flagValue(t, args, "-pix_fmt"); got != "yuv420p10le" {
			t.Fatalf("-pix_fmt = %q, want yuv420p10le", got)
		}
		if got := flagValue(t, args, "-color_trc"); got != "arib-std-b67" {
			t.Fatalf("-color_trc = %q, want arib-std-b67", got)
		}
		if got := flagValue(t, args, "-colorspace"); got != "bt2020nc" {
			t.Fatalf("-colorspace = %q, want bt2020nc", got)
		}
	})

	t.Run("Dolby Vision still tone-maps even when PreserveHDR is true", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/dovi.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "hevc",
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceHDR:        HDRDolbyVision,
			PreserveHDR:      true,
			Hardware:         amdVAAPIMatrix(),
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}
		vf := flagValue(t, args, "-vf")
		if !strings.Contains(vf, "apply_dolbyvision=1") {
			t.Fatalf("Dolby Vision must still tone-map via libplacebo: %q", vf)
		}
		if got := flagValue(t, args, "-color_primaries"); got != "bt709" {
			t.Fatalf("-color_primaries = %q, want bt709", got)
		}
	})

	t.Run("SDR source with PreserveHDR is treated as non-HDR", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:            "/media/sdr.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "hevc",
			SourceCodec:      "hevc",
			SourceBitDepth:   8,
			SourceHDR:        "sdr",
			PreserveHDR:      true,
			Hardware:         amdVAAPIMatrix(),
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}
		if slices.Contains(args, "-color_primaries") {
			t.Fatalf("SDR source must not emit HDR color_primaries: %v", args)
		}
	})
}

func TestBitmapSubtitleBurnInFilterComplex(t *testing.T) {
	t.Run("PGS burn-in with scaling on VA-API + Vulkan HDR tone-map", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:                   "/media/bluray_hdr.mkv",
			VideoStreamIndex:        0,
			AudioStreamIndex:        1,
			AudioCodec:              "aac",
			VideoCodec:              "h264",
			TargetWidth:             1920,
			TargetHeight:            1080,
			SourceCodec:             "hevc",
			SourceBitDepth:          10,
			SourceChroma:            Chroma420,
			SourceHDR:               HDR10,
			BurnSubtitleStreamIndex: 3,
			BurnSubtitleCodec:       "pgs",
			Hardware:                amdVAAPIMatrix(),
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}
		if slices.Contains(args, "-vf") {
			t.Fatalf("bitmap burn-in must use -filter_complex, not -vf: %v", args)
		}
		fc := flagValue(t, args, "-filter_complex")
		if strings.Contains(fc, "shortest=1") {
			t.Fatalf("bitmap burn-in must not use shortest=1 (would truncate video after last dialogue cue): %q", fc)
		}
		if !strings.Contains(fc, "[0:0]") ||
			!strings.Contains(fc, "libplacebo=w=1920:h=1080:format=yuv420p:") ||
			!strings.Contains(fc, "[0:3]scale=w=1920:h=1080:force_original_aspect_ratio=decrease[sub]") ||
			!strings.Contains(fc, "[vbase][sub]overlay=x=(W-w)/2:y=(H-h)/2:eof_action=pass,format=nv12,hwupload=derive_device=vaapi:extra_hw_frames=64[vout]") {
			t.Fatalf("unexpected -filter_complex for PGS burn-in: %q", fc)
		}
		maps := allFlagValues(args, "-map")
		if !slices.Equal(maps, []string{"[vout]", "0:1"}) {
			t.Fatalf("-map values = %v, want [[vout] 0:1]", maps)
		}
	})

	t.Run("VobSub burn-in without scaling disables VA-API zero-copy", func(t *testing.T) {
		args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
			Input:                   "/media/dvd.mkv",
			VideoStreamIndex:        0,
			AudioStreamIndex:        -1,
			VideoCodec:              "h264",
			SourceCodec:             "h264",
			SourceBitDepth:          8,
			SourceChroma:            Chroma420,
			BurnSubtitleStreamIndex: 2,
			BurnSubtitleCodec:       "dvdsub",
			Hardware:                amdVAAPIMatrix(),
		})
		if err != nil {
			t.Fatalf("BuildWindowCMAFArgs failed: %v", err)
		}
		fc := flagValue(t, args, "-filter_complex")
		if strings.Contains(fc, "scale_vaapi") {
			t.Fatalf("bitmap burn-in must disable zero-copy scale_vaapi: %q", fc)
		}
		if !strings.Contains(fc, "[0:0]hwdownload,format=nv12[vbase];[vbase][0:2]overlay=x=(W-w)/2:y=(H-h)/2:eof_action=pass,format=nv12,hwupload=extra_hw_frames=64[vout]") {
			t.Fatalf("unexpected unscaled dvdsub -filter_complex: %q", fc)
		}
	})
}

func TestWindowPipeInputPreRollTrim(t *testing.T) {
	args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
		Input:            "pipe:0",
		InputFormat:      "matroska",
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		AudioCodec:       "aac",
		StartMS:          60_000,
		PreRollMS:        2_000,
		DurationMS:       16_000,
		GridDurationMS:   4_000,
		VideoCodec:       "h264",
	})
	if err != nil {
		t.Fatalf("BuildWindowCMAFArgs pipe:0 failed: %v", err)
	}
	ssVals := allFlagValues(args, "-ss")
	if !slices.Equal(ssVals, []string{"2.000"}) {
		t.Fatalf("pipe:0 -ss values = %v, want [2.000]", ssVals)
	}
	iIdx := slices.Index(args, "-i")
	ssIdx := slices.Index(args, "-ss")
	if ssIdx <= iIdx {
		t.Fatalf("pipe:0 pre-roll -ss must come after -i: %v", args)
	}
	if got := flagValue(t, args, "-output_ts_offset"); got != "60.000" {
		t.Fatalf("-output_ts_offset = %q, want 60.000", got)
	}
}

func TestProbeCommand(t *testing.T) {
	for _, tc := range []struct {
		name      string
		backend   string
		device    string
		encoder   string
		wantFlags []string
	}{
		{
			name:      "vaapi h264",
			backend:   BackendVAAPI,
			device:    "/dev/dri/renderD128",
			encoder:   "h264_vaapi",
			wantFlags: []string{"vaapi=probe:/dev/dri/renderD128", "color=c=black:s=256x144:d=0.2:r=25", "h264_vaapi", "null"},
		},
		{
			name:      "vaapi deinterlace probe",
			backend:   BackendVAAPI,
			device:    "/dev/dri/renderD128",
			encoder:   "deinterlace_vaapi",
			wantFlags: []string{"deinterlace_vaapi=mode=default:rate=frame:auto=0", "rawvideo", "null"},
		},
		{
			name:      "vulkan libplacebo",
			backend:   BackendVulkan,
			device:    "/dev/dri/renderD128",
			encoder:   "libplacebo",
			wantFlags: []string{"vulkan=probevk@probedrm", "libplacebo=format=yuv420p", "null"},
		},
		{
			name:      "nvenc hevc",
			backend:   BackendNVENC,
			device:    "0",
			encoder:   "hevc_nvenc",
			wantFlags: []string{"cuda=probe:0", "hevc_nvenc", "null"},
		},
		{
			name:      "qsv h264",
			backend:   BackendQSV,
			device:    "/dev/dri/renderD128",
			encoder:   "h264_qsv",
			wantFlags: []string{"qsv=probe@probeva", "h264_qsv", "null"},
		},
		{
			name:      "software libx264",
			backend:   BackendSoftware,
			encoder:   "libx264",
			wantFlags: []string{"libx264", "null"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := ProbeCommand(tc.backend, tc.device, tc.encoder)
			joined := strings.Join(args, " ")
			for _, want := range tc.wantFlags {
				if !strings.Contains(joined, want) {
					t.Fatalf("ProbeCommand(%s) = %q, missing %q", tc.name, joined, want)
				}
			}
			if args[len(args)-1] != "-" {
				t.Fatalf("ProbeCommand(%s) must output to null '-', got %v", tc.name, args)
			}
		})
	}
}

func TestDecodeAndEncodeBitDepthProbeCommands(t *testing.T) {
	t.Run("EncodeProbeCommand 10-bit uses p010le and profile", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			backend   string
			device    string
			encoder   string
			wantFlags []string
		}{
			{
				name:      "vaapi hevc 10bit",
				backend:   BackendVAAPI,
				device:    "/dev/dri/renderD128",
				encoder:   "hevc_vaapi",
				wantFlags: []string{"vaapi=probe:/dev/dri/renderD128", "format=p010le,hwupload", "-c:v hevc_vaapi", "-profile:v main10"},
			},
			{
				name:      "qsv av1 10bit",
				backend:   BackendQSV,
				device:    "/dev/dri/renderD128",
				encoder:   "av1_qsv",
				wantFlags: []string{"qsv=probe@probeva", "format=p010le,hwupload=extra_hw_frames=16", "-c:v av1_qsv", "-profile:v main"},
			},
			{
				name:      "nvenc hevc 10bit",
				backend:   BackendNVENC,
				device:    "0",
				encoder:   "hevc_nvenc",
				wantFlags: []string{"cuda=probe:0", "format=p010le", "-c:v hevc_nvenc", "-profile:v main10"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				args := EncodeProbeCommand(tc.backend, tc.device, tc.encoder, 10)
				joined := strings.Join(args, " ")
				for _, want := range tc.wantFlags {
					if !strings.Contains(joined, want) {
						t.Fatalf("EncodeProbeCommand(%s) = %q, missing %q", tc.name, joined, want)
					}
				}
			})
		}
	})

	t.Run("DecodeProbeSampleCommand produces synthetic matroska to pipe:1", func(t *testing.T) {
		for _, tc := range []struct {
			codec     string
			depth     int
			wantFlags []string
		}{
			{codec: "h264", depth: 8, wantFlags: []string{"-f lavfi", "format=yuv420p", "-c:v libx264", "-f matroska pipe:1"}},
			{codec: "hevc", depth: 8, wantFlags: []string{"format=yuv420p", "-c:v libx265", "-profile:v main", "-f matroska pipe:1"}},
			{codec: "hevc", depth: 10, wantFlags: []string{"format=yuv420p10le", "-c:v libx265", "-profile:v main10", "-f matroska pipe:1"}},
			{codec: "av1", depth: 10, wantFlags: []string{"format=yuv420p10le", "-c:v libaom-av1", "-f matroska pipe:1"}},
		} {
			args := DecodeProbeSampleCommand(tc.codec, tc.depth)
			joined := strings.Join(args, " ")
			for _, want := range tc.wantFlags {
				if !strings.Contains(joined, want) {
					t.Fatalf("DecodeProbeSampleCommand(%s,%d) = %q, missing %q", tc.codec, tc.depth, joined, want)
				}
			}
		}
	})

	t.Run("DecodeProbeCommand enforces hwaccel and hwdownload", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			backend   string
			device    string
			codec     string
			depth     int
			wantFlags []string
		}{
			{
				name:      "vaapi av1 10bit",
				backend:   BackendVAAPI,
				device:    "/dev/dri/renderD128",
				codec:     "av1",
				depth:     10,
				wantFlags: []string{"-init_hw_device vaapi=probe:/dev/dri/renderD128", "-hwaccel vaapi", "-hwaccel_output_format vaapi", "-c:v av1 -i pipe:0", "-vf hwdownload,format=p010le", "-frames:v 1 -f null -"},
			},
			{
				name:      "nvenc hevc 10bit",
				backend:   BackendNVENC,
				device:    "0",
				codec:     "hevc",
				depth:     10,
				wantFlags: []string{"-init_hw_device cuda=probe:0", "-hwaccel cuda", "-hwaccel_output_format cuda", "-c:v hevc -i pipe:0", "-vf hwdownload,format=p010le"},
			},
			{
				name:      "qsv h264 8bit",
				backend:   BackendQSV,
				device:    "/dev/dri/renderD128",
				codec:     "h264",
				depth:     8,
				wantFlags: []string{"-init_hw_device qsv=probe@probeva", "-hwaccel qsv", "-hwaccel_output_format qsv", "-c:v h264 -i pipe:0", "-vf hwdownload,format=nv12"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				args := DecodeProbeCommand(tc.backend, tc.device, tc.codec, tc.depth)
				joined := strings.Join(args, " ")
				for _, want := range tc.wantFlags {
					if !strings.Contains(joined, want) {
						t.Fatalf("DecodeProbeCommand(%s) = %q, missing %q", tc.name, joined, want)
					}
				}
			})
		}
	})
}

func TestValidationRejectsInvalidSpecs(t *testing.T) {
	t.Run("AudioTranscodeSpec validation", func(t *testing.T) {
		base := AudioTranscodeSpec{
			Input:            "/media/a.mkv",
			AudioStreamIndex: 0,
			AudioCodec:       "aac",
		}
		cases := []struct {
			name   string
			mutate func(*AudioTranscodeSpec)
		}{
			{"empty input", func(s *AudioTranscodeSpec) { s.Input = "" }},
			{"leading dash input", func(s *AudioTranscodeSpec) { s.Input = "-evil" }},
			{"unsupported codec", func(s *AudioTranscodeSpec) { s.AudioCodec = "flac" }},
			{"negative start", func(s *AudioTranscodeSpec) { s.StartMS = -1 }},
			{"negative preroll", func(s *AudioTranscodeSpec) { s.PreRollMS = -50 }},
			{"negative duration", func(s *AudioTranscodeSpec) { s.DurationMS = -100 }},
			{"negative segment duration", func(s *AudioTranscodeSpec) { s.SegmentDurationMS = -4000 }},
			{"negative stream index", func(s *AudioTranscodeSpec) { s.AudioStreamIndex = -1 }},
			{"opus invalid sample rate", func(s *AudioTranscodeSpec) { s.AudioCodec = "opus"; s.SampleRate = 44100 }},
			{"threads out of bounds", func(s *AudioTranscodeSpec) { s.Threads = 128 }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				spec := base
				tc.mutate(&spec)
				_, err := BuildAudioCMAFArgs(spec)
				if !errors.Is(err, ErrInvalidSpec) {
					t.Fatalf("expected ErrInvalidSpec for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("WindowTranscodeSpec validation", func(t *testing.T) {
		base := WindowTranscodeSpec{
			Input:            "/media/v.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
		}
		cases := []struct {
			name   string
			mutate func(*WindowTranscodeSpec)
		}{
			{"empty input", func(s *WindowTranscodeSpec) { s.Input = "" }},
			{"unsupported video codec", func(s *WindowTranscodeSpec) { s.VideoCodec = "mpeg2video" }},
			{"negative duration", func(s *WindowTranscodeSpec) { s.DurationMS = -1 }},
			{"negative grid duration", func(s *WindowTranscodeSpec) { s.GridDurationMS = -4000 }},
			{"odd width", func(s *WindowTranscodeSpec) { s.TargetWidth = 1921; s.TargetHeight = 1080 }},
			{"width without height", func(s *WindowTranscodeSpec) { s.TargetWidth = 1920; s.TargetHeight = 0 }},
			{"h264 10-bit", func(s *WindowTranscodeSpec) { s.VideoCodec = "h264"; s.TargetBitDepth = 10 }},
			{"unsupported hdr", func(s *WindowTranscodeSpec) { s.SourceHDR = "unknown_hdr" }},
			{"unsupported chroma", func(s *WindowTranscodeSpec) { s.SourceChroma = "411" }},
			{"same video and audio stream index", func(s *WindowTranscodeSpec) { s.AudioCodec = "aac"; s.AudioStreamIndex = 0 }},
			{"unsupported audio codec", func(s *WindowTranscodeSpec) { s.AudioCodec = "dts"; s.AudioStreamIndex = 1 }},
			{"negative bitmap burn stream index", func(s *WindowTranscodeSpec) { s.BurnSubtitleCodec = "pgs"; s.BurnSubtitleStreamIndex = -1 }},
			{"bitmap burn stream same as video", func(s *WindowTranscodeSpec) { s.BurnSubtitleCodec = "pgs"; s.BurnSubtitleStreamIndex = 0 }},
			{"unsupported bitmap burn codec", func(s *WindowTranscodeSpec) { s.BurnSubtitleCodec = "ass"; s.BurnSubtitleStreamIndex = 2 }},
			{"both text and bitmap burn-in", func(s *WindowTranscodeSpec) { s.BurnSubtitlePath = "/tmp/a.ass"; s.BurnSubtitleCodec = "pgs"; s.BurnSubtitleStreamIndex = 2 }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				spec := base
				tc.mutate(&spec)
				_, err := BuildWindowCMAFArgs(spec)
				if !errors.Is(err, ErrInvalidSpec) {
					t.Fatalf("expected ErrInvalidSpec for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("ProgressiveSpec validation", func(t *testing.T) {
		base := ProgressiveSpec{
			Input:            "/media/v.mkv",
			Container:        "mp4",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
		}
		cases := []struct {
			name   string
			mutate func(*ProgressiveSpec)
		}{
			{"empty input", func(s *ProgressiveSpec) { s.Input = "" }},
			{"unsupported container", func(s *ProgressiveSpec) { s.Container = "avi" }},
			{"webm with h264", func(s *ProgressiveSpec) { s.Container = "webm"; s.VideoCodec = "h264" }},
			{"webm with aac", func(s *ProgressiveSpec) { s.Container = "webm"; s.VideoCodec = "vp9"; s.AudioStreamIndex = 1; s.AudioCodec = "aac" }},
			{"negative duration", func(s *ProgressiveSpec) { s.DurationMS = -10 }},
			{"no streams enabled", func(s *ProgressiveSpec) { s.VideoStreamIndex = -1; s.VideoCodec = "" }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				spec := base
				tc.mutate(&spec)
				_, err := BuildProgressiveArgs(spec)
				if !errors.Is(err, ErrInvalidSpec) {
					t.Fatalf("expected ErrInvalidSpec for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("SubtitleExtractSpec validation", func(t *testing.T) {
		cases := []struct {
			name string
			spec SubtitleExtractSpec
		}{
			{"empty input", SubtitleExtractSpec{Tracks: []SubtitleExtractTrack{{StreamIndex: 2, OutputPath: "/tmp/a.srt"}}}},
			{"no tracks or attachments", SubtitleExtractSpec{Input: "/media/a.mkv"}},
			{"negative track stream", SubtitleExtractSpec{Input: "/media/a.mkv", Tracks: []SubtitleExtractTrack{{StreamIndex: -1, OutputPath: "/tmp/a.srt"}}}},
			{"unsupported sub codec", SubtitleExtractSpec{Input: "/media/a.mkv", Tracks: []SubtitleExtractTrack{{StreamIndex: 2, Codec: "h264", OutputPath: "/tmp/a.srt"}}}},
			{"empty output path", SubtitleExtractSpec{Input: "/media/a.mkv", Tracks: []SubtitleExtractTrack{{StreamIndex: 2, OutputPath: ""}}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := BuildSubtitleExtractArgs(tc.spec)
				if !errors.Is(err, ErrInvalidSpec) {
					t.Fatalf("expected ErrInvalidSpec for %s, got %v", tc.name, err)
				}
			})
		}
	})
}

func TestCMAFChunkedMovFlagsIncludesFragKeyframeAndDoViRejectsSoftwareZscale(t *testing.T) {
	if !strings.Contains(cmafChunkedMovFlags, "frag_keyframe") {
		t.Fatalf("cmafChunkedMovFlags = %q, must include frag_keyframe", cmafChunkedMovFlags)
	}

	hwNoVulkan := amdVAAPIMatrix()
	hwNoVulkan.Filters.VulkanLibplacebo = false

	// Window CMAF DoVi without Vulkan libplacebo must fail explicitly instead of corrupting IPTPQc2 via zscale.
	if _, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
		Input:            "/media/dovi_p5.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
		SourceCodec:      "hevc",
		SourceBitDepth:   10,
		SourceChroma:     Chroma420,
		SourceHDR:        HDRDolbyVision,
		Hardware:         hwNoVulkan,
	}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("BuildWindowCMAFArgs(DoVi without Vulkan libplacebo) = %v, want ErrInvalidSpec", err)
	}

	// Software-only backend must also reject DoVi tone-mapping explicitly.
	if _, err := BuildProgressiveArgs(ProgressiveSpec{
		Input:            "/media/dovi_p5.mkv",
		Container:        "mp4",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
		SourceCodec:      "hevc",
		SourceBitDepth:   10,
		SourceChroma:     Chroma420,
		SourceHDR:        HDRDolbyVision,
		Hardware:         HardwareMatrix{Backend: BackendSoftware},
	}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("BuildProgressiveArgs(DoVi software) = %v, want ErrInvalidSpec", err)
	}
}

func TestWave2SubtitleBurnInSeekPTSBitmapAspectAndVideoOnly(t *testing.T) {
	// 1. Seek to 10:00 (StartMS = 600_000) with text subtitle burn-in MUST shift PTS
	// forward before subtitles= and back afterward, AND emit -an with zero audio args
	// when AudioStreamIndex < 0 (decoupled Tier 3 video-only).
	args, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
		Input:            "/media/movie.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		AudioCodec:       "aac", // ignored when AudioStreamIndex < 0
		StartMS:          600_000,
		DurationMS:       4_000,
		VideoCodec:       "h264",
		TargetWidth:      1920,
		TargetHeight:     800,
		BurnSubtitlePath: "/tmp/sub.ass",
		Hardware:         HardwareMatrix{Backend: BackendSoftware},
	})
	if err != nil {
		t.Fatalf("BuildWindowCMAFArgs(seek + text burn-in + video-only): %v", err)
	}
	vf := flagValue(t, args, "-vf")
	wantSubChain := "setpts=PTS+600.000/TB,subtitles=filename=/tmp/sub.ass,setpts=PTS-600.000/TB"
	if !strings.Contains(vf, wantSubChain) {
		t.Fatalf("expected PTS-shifted subtitle filter %q in -vf, got %q", wantSubChain, vf)
	}
	if !slices.Contains(args, "-an") {
		t.Fatalf("expected video-only Tier 3 to emit -an: %v", args)
	}
	for _, forbidden := range []string{"-c:a", "-b:a", "-ac", "-ar"} {
		if slices.Contains(args, forbidden) {
			t.Fatalf("video-only Tier 3 must not emit %s: %v", forbidden, args)
		}
	}

	// 2. Bitmap burn-in omits shortest=1 and preserves aspect ratio with centered overlay.
	bmArgs, err := BuildWindowCMAFArgs(WindowTranscodeSpec{
		Input:                   "/media/bluray.mkv",
		VideoStreamIndex:        0,
		AudioStreamIndex:        -1,
		VideoCodec:              "h264",
		TargetWidth:             1920,
		TargetHeight:            800,
		BurnSubtitleStreamIndex: 3,
		BurnSubtitleCodec:       "pgs",
		Hardware:                HardwareMatrix{Backend: BackendSoftware},
	})
	if err != nil {
		t.Fatalf("BuildWindowCMAFArgs(bitmap burn-in): %v", err)
	}
	fc := flagValue(t, bmArgs, "-filter_complex")
	if strings.Contains(fc, "shortest=1") {
		t.Fatalf("bitmap burn-in must omit shortest=1: %q", fc)
	}
	if !strings.Contains(fc, "scale=w=1920:h=800:force_original_aspect_ratio=decrease[sub]") {
		t.Fatalf("bitmap burn-in must preserve aspect ratio: %q", fc)
	}
	if !strings.Contains(fc, "overlay=x=(W-w)/2:y=(H-h)/2:eof_action=pass") {
		t.Fatalf("bitmap burn-in must center overlay with eof_action=pass: %q", fc)
	}

	// 3. Inline BurnSubtitleData validates <= 4 MiB and rejects oversized/invalid payloads.
	validInline := WindowTranscodeSpec{
		Input:            "/media/movie.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
		BurnSubtitleData: []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nHello\n"),
		BurnSubtitleExt:  ".vtt",
	}
	if err := validInline.Validate(); err != nil {
		t.Fatalf("valid inline BurnSubtitleData failed Validate: %v", err)
	}
	oversized := validInline
	oversized.BurnSubtitleData = make([]byte, MaxInlineBurnSubtitleBytes+1)
	if err := oversized.Validate(); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("oversized BurnSubtitleData = %v, want ErrInvalidSpec", err)
	}
	badExt := validInline
	badExt.BurnSubtitleExt = ".exe"
	if err := badExt.Validate(); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("invalid BurnSubtitleExt = %v, want ErrInvalidSpec", err)
	}
}
