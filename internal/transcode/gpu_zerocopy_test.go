package transcode

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestCanUseVAAPIZeroCopyFilterMatrix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		decode string
		encode string
		mutate func(*Plan)
		want   bool
	}{
		{
			name:   "vaapi decode and encode 8-bit SDR",
			decode: "vaapi",
			encode: "vaapi",
			want:   true,
		},
		{
			name:   "vaapi decode and encode 10-bit HEVC",
			decode: "vaapi",
			encode: "vaapi",
			mutate: func(p *Plan) { p.VideoCodec, p.VideoBitDepth = "hevc", 10 },
			want:   true,
		},
		{
			name:   "vaapi decode and encode with vaapi deinterlace",
			decode: "vaapi",
			encode: "vaapi",
			mutate: func(p *Plan) { p.VideoFilters = VideoFilters{Backend: "vaapi", Deinterlace: "tff", SourceBitDepth: 8} },
			want:   true,
		},
		{
			name:   "subtitle burn-in disables zero-copy",
			decode: "vaapi",
			encode: "vaapi",
			mutate: func(p *Plan) { p.Subtitle = SubtitlePlan{Mode: "burn", Codec: "ass", StreamIndex: 2} },
			want:   false,
		},
		{
			name:   "vulkan backend disables zero-copy",
			decode: "vaapi",
			encode: "vaapi",
			mutate: func(p *Plan) { p.VideoFilters = VideoFilters{Backend: "vulkan", SourceBitDepth: 10} },
			want:   false,
		},
		{
			name:   "vulkan tone map disables zero-copy",
			decode: "vaapi",
			encode: "vaapi",
			mutate: func(p *Plan) {
				p.VideoFilters = VideoFilters{Backend: "vulkan", ToneMap: "hdr10", SourceBitDepth: 10, SourceTransfer: "smpte2084", SourcePrimaries: "bt2020", SourceMatrix: "bt2020nc", SourceRange: "tv"}
			},
			want: false,
		},
		{
			name:   "software decode to vaapi encode disables zero-copy",
			decode: "software",
			encode: "vaapi",
			want:   false,
		},
		{
			name:   "vaapi decode to software encode disables zero-copy",
			decode: "vaapi",
			encode: "software",
			want:   false,
		},
		{
			name:   "qsv is not vaapi zero-copy",
			decode: "qsv",
			encode: "qsv",
			want:   false,
		},
		{
			name:   "cuda nvenc is not vaapi zero-copy",
			decode: "cuda",
			encode: "nvenc",
			want:   false,
		},
		{
			name:   "software-only deinterlace disables zero-copy",
			decode: "vaapi",
			encode: "vaapi",
			mutate: func(p *Plan) { p.VideoFilters = VideoFilters{Deinterlace: "tff"} },
			want:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := commandPlan()
			if tc.mutate != nil {
				tc.mutate(&p)
			}
			if got := canUseVAAPIZeroCopyFilter(p, tc.decode, tc.encode); got != tc.want {
				t.Fatalf("canUseVAAPIZeroCopyFilter() = %v, want %v (plan=%+v)", got, tc.want, p)
			}
		})
	}
}

func TestVAAPIZeroCopyFilterSDRResizeAndDeinterlace(t *testing.T) {
	t.Run("sdr 8-bit resize", func(t *testing.T) {
		p := commandPlan()
		p.Width, p.Height = 1280, 720
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		vfIdx := slices.Index(args, "-vf")
		if vfIdx < 0 || vfIdx+1 >= len(args) {
			t.Fatalf("missing -vf argument: %v", args)
		}
		filter := args[vfIdx+1]
		if filter != "scale_vaapi=w=1280:h=720:format=nv12" {
			t.Fatalf("unexpected VAAPI zero-copy filter: %q", filter)
		}
		if strings.Contains(filter, "hwdownload") || strings.Contains(filter, "hwupload") {
			t.Fatalf("VAAPI zero-copy filter must not contain CPU round-trip: %q", filter)
		}
		if !hasArgumentPair(args, "-hwaccel", "vaapi") || !hasArgumentPair(args, "-hwaccel_output_format", "vaapi") || !hasArgumentPair(args, "-c:v", "h264_vaapi") {
			t.Fatalf("missing VAAPI decode/encode args: %v", args)
		}
	})

	t.Run("hevc 10-bit resize", func(t *testing.T) {
		p := commandPlan()
		p.Container, p.HLS.SegmentType = "mp4", "fmp4"
		p.VideoCodec, p.VideoBitDepth, p.VideoProfile = "hevc", 10, "main10"
		p.Width, p.Height = 1280, 720
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		filter := args[slices.Index(args, "-vf")+1]
		if filter != "scale_vaapi=w=1280:h=720:format=p010le" {
			t.Fatalf("unexpected 10-bit VAAPI zero-copy filter: %q", filter)
		}
		if strings.Contains(filter, "hwdownload") || strings.Contains(filter, "hwupload") {
			t.Fatalf("10-bit VAAPI zero-copy filter must not contain CPU round-trip: %q", filter)
		}
	})

	t.Run("10-bit SDR source to 8-bit H.264 zero-copy resize", func(t *testing.T) {
		p := commandPlan()
		p.VideoCodec = "h264"
		p.Width, p.Height = 1920, 1080
		p.VideoFilters = VideoFilters{Backend: "vaapi", SourceBitDepth: 10}
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
		if err := ValidatePlan(p); err != nil {
			t.Fatalf("ValidatePlan rejected 10-bit SDR VAAPI zero-copy plan: %v", err)
		}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		filter := args[slices.Index(args, "-vf")+1]
		if filter != "scale_vaapi=w=1920:h=1080:format=nv12" {
			t.Fatalf("unexpected 10-bit SDR to 8-bit VAAPI zero-copy filter: %q", filter)
		}
		if strings.Contains(filter, "hwdownload") || strings.Contains(filter, "hwupload") || slices.Contains(args, "vulkan=gobyvk@gobydrm") {
			t.Fatalf("10-bit SDR VAAPI zero-copy must not use Vulkan or CPU round-trip: %v", args)
		}
	})

	t.Run("deinterlace tff with resize", func(t *testing.T) {
		p := commandPlan()
		p.Width, p.Height = 1280, 720
		p.VideoFilters = VideoFilters{Backend: "vaapi", Deinterlace: "tff", SourceBitDepth: 8}
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		filter := args[slices.Index(args, "-vf")+1]
		want := "setfield=mode=tff,deinterlace_vaapi=mode=default:rate=frame:auto=0,scale_vaapi=w=1280:h=720:format=nv12"
		if filter != want {
			t.Fatalf("VAAPI zero-copy deinterlace filter = %q, want %q", filter, want)
		}
		if strings.Contains(filter, "hwdownload") || strings.Contains(filter, "hwupload") {
			t.Fatalf("VAAPI zero-copy deinterlace must not download/upload: %q", filter)
		}
		if !hasArgumentPair(args, "-field_order", "progressive") {
			t.Fatalf("deinterlace missing progressive field_order tag: %v", args)
		}
	})

	t.Run("deinterlace auto without resize and matching source bit depth", func(t *testing.T) {
		p := commandPlan()
		p.Width, p.Height = 0, 0
		p.VideoFilters = VideoFilters{Backend: "vaapi", Deinterlace: "auto", SourceBitDepth: 8}
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		filter := args[slices.Index(args, "-vf")+1]
		want := "deinterlace_vaapi=mode=default:rate=frame:auto=0"
		if filter != want {
			t.Fatalf("VAAPI zero-copy deinterlace without resize = %q, want %q", filter, want)
		}
	})

	t.Run("no resize with format normalization", func(t *testing.T) {
		p := commandPlan()
		p.Width, p.Height = 0, 0
		p.VideoCodec, p.VideoBitDepth = "hevc", 10
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		filter := args[slices.Index(args, "-vf")+1]
		if filter != "scale_vaapi=format=p010le" {
			t.Fatalf("VAAPI zero-copy format normalization = %q, want scale_vaapi=format=p010le", filter)
		}
	})

	t.Run("no resize no deinterlace matching bit depth omits filter", func(t *testing.T) {
		p := commandPlan()
		p.Width, p.Height = 0, 0
		p.VideoFilters = VideoFilters{SourceBitDepth: 8}
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi"}
		if got := vaapiZeroCopyFilter(p); got != "" {
			t.Fatalf("expected empty zero-copy filter when no transform is needed, got %q", got)
		}
		args := appendHLSVideoFilter(nil, p, "vaapi", "vaapi")
		if slices.Contains(args, "-vf") {
			t.Fatalf("empty filter must not emit -vf: %v", args)
		}
	})
}

func TestVAAPIFallsBackToHWDownloadForSubtitlesAndVulkanToneMapping(t *testing.T) {
	t.Run("vulkan hdr tonemap retains hwdownload and hwupload", func(t *testing.T) {
		p := videoFilterHDRPlan()
		p.VideoFilters.Backend, p.VideoFilters.SourceBitDepth = "vulkan", 10
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
		var err error
		p, err = CaptureExecution(p, DefaultExecutionOptions(0))
		if err != nil {
			t.Fatal(err)
		}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		filter := args[slices.Index(args, "-vf")+1]
		if !strings.Contains(filter, "hwdownload") || !strings.Contains(filter, "libplacebo=") || !strings.Contains(filter, "hwupload=derive_device=vaapi") {
			t.Fatalf("Vulkan HDR tone mapping must retain hwdownload/hwupload path: %s", filter)
		}
		if strings.Contains(filter, "scale_vaapi") {
			t.Fatalf("Vulkan HDR tone mapping must not take VAAPI zero-copy shortcut: %s", filter)
		}
	})

	t.Run("vulkan subtitle burn-in retains hwdownload and hwupload", func(t *testing.T) {
		p := commandPlan()
		p.VideoFilters = VideoFilters{Backend: "vulkan"}
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
		p.Subtitle = SubtitlePlan{Mode: "burn", Codec: "ass", StreamIndex: 2}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		idx := slices.Index(args, "-filter_complex")
		if idx < 0 || idx+1 >= len(args) {
			t.Fatalf("missing -filter_complex for subtitle burn-in: %v", args)
		}
		graph := args[idx+1]
		if !strings.Contains(graph, "hwdownload") || !strings.Contains(graph, "hwupload=derive_device=vaapi") {
			t.Fatalf("subtitle burn-in must retain hwdownload/hwupload path: %s", graph)
		}
	})

	t.Run("cpu text subtitle burn-in filter retains hwdownload and hwupload", func(t *testing.T) {
		p := commandPlan()
		p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi"}
		p.Subtitle = SubtitlePlan{Mode: "burn", Codec: "ass", StreamIndex: 2}
		filter := videoFilter(p, "vaapi", "vaapi")
		if !strings.Contains(filter, "hwdownload,format=nv12") || !strings.Contains(filter, "hwupload=extra_hw_frames=64") {
			t.Fatalf("CPU text subtitle burn-in must retain hwdownload/hwupload path: %s", filter)
		}
		if strings.Contains(filter, "scale_vaapi") {
			t.Fatalf("CPU subtitle burn-in must not use scale_vaapi: %s", filter)
		}
	})

	t.Run("vaapi decode to software encode retains hwdownload", func(t *testing.T) {
		p := commandPlan()
		p.Hardware = Hardware{Decode: "vaapi", Encode: "software"}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		filter := args[slices.Index(args, "-vf")+1]
		if !strings.Contains(filter, "hwdownload,format=nv12") || strings.Contains(filter, "scale_vaapi") {
			t.Fatalf("VAAPI decode -> software encode must retain hwdownload: %s", filter)
		}
	})

	t.Run("software decode to vaapi encode retains hwupload", func(t *testing.T) {
		p := commandPlan()
		p.Hardware = Hardware{Decode: "software", Encode: "vaapi"}
		args, err := BuildArgs(p)
		if err != nil {
			t.Fatal(err)
		}
		filter := args[slices.Index(args, "-vf")+1]
		if !strings.Contains(filter, "hwupload=extra_hw_frames=64") || strings.Contains(filter, "scale_vaapi") {
			t.Fatalf("software decode -> VAAPI encode must retain hwupload: %s", filter)
		}
	})
}

func TestMultiVendorQSVAndNVENCHEVCAv1ArgGeneration(t *testing.T) {
	type encoderCase struct {
		codec      string
		decode     string
		encode     string
		device     string
		depth      int
		wantEnc    string
		wantProf   string
		wantTag    string
		wantFilter string
		wantFlags  [][2]string
	}

	cases := []encoderCase{
		{
			codec: "hevc", decode: "qsv", encode: "qsv", device: "/dev/dri/renderD128", depth: 8,
			wantEnc: "hevc_qsv", wantProf: "main", wantTag: "hvc1",
			wantFilter: "vpp_qsv=w=160:h=90:format=nv12",
			wantFlags:  [][2]string{{"-idr_interval", "0"}, {"-forced_idr", "1"}},
		},
		{
			codec: "hevc", decode: "qsv", encode: "qsv", device: "/dev/dri/renderD128", depth: 10,
			wantEnc: "hevc_qsv", wantProf: "main10", wantTag: "hvc1",
			wantFilter: "vpp_qsv=w=160:h=90:format=p010le",
			wantFlags:  [][2]string{{"-idr_interval", "0"}, {"-forced_idr", "1"}},
		},
		{
			codec: "av1", decode: "qsv", encode: "qsv", device: "/dev/dri/renderD128", depth: 8,
			wantEnc: "av1_qsv", wantProf: "main", wantTag: "av01",
			wantFilter: "vpp_qsv=w=160:h=90:format=nv12",
			wantFlags:  [][2]string{{"-idr_interval", "0"}, {"-forced_idr", "1"}},
		},
		{
			codec: "av1", decode: "qsv", encode: "qsv", device: "/dev/dri/renderD128", depth: 10,
			wantEnc: "av1_qsv", wantProf: "main", wantTag: "av01",
			wantFilter: "vpp_qsv=w=160:h=90:format=p010le",
			wantFlags:  [][2]string{{"-idr_interval", "0"}, {"-forced_idr", "1"}},
		},
		{
			codec: "hevc", decode: "cuda", encode: "nvenc", device: "0", depth: 8,
			wantEnc: "hevc_nvenc", wantProf: "main", wantTag: "hvc1",
			wantFilter: "scale_cuda=w=160:h=90:format=nv12",
			wantFlags:  [][2]string{{"-forced-idr", "1"}},
		},
		{
			codec: "hevc", decode: "cuda", encode: "nvenc", device: "0", depth: 10,
			wantEnc: "hevc_nvenc", wantProf: "main10", wantTag: "hvc1",
			wantFilter: "scale_cuda=w=160:h=90:format=p010le",
			wantFlags:  [][2]string{{"-forced-idr", "1"}},
		},
		{
			codec: "av1", decode: "cuda", encode: "nvenc", device: "0", depth: 8,
			wantEnc: "av1_nvenc", wantProf: "main", wantTag: "av01",
			wantFilter: "scale_cuda=w=160:h=90:format=nv12",
			wantFlags:  [][2]string{{"-forced-idr", "1"}},
		},
		{
			codec: "av1", decode: "cuda", encode: "nvenc", device: "0", depth: 10,
			wantEnc: "av1_nvenc", wantProf: "main", wantTag: "av01",
			wantFilter: "scale_cuda=w=160:h=90:format=p010le",
			wantFlags:  [][2]string{{"-forced-idr", "1"}},
		},
		{
			codec: "hevc", decode: "software", encode: "nvenc", device: "0", depth: 10,
			wantEnc: "hevc_nvenc", wantProf: "main10", wantTag: "hvc1",
			wantFilter: "scale=w=160:h=90,format=p010le,hwupload=extra_hw_frames=64",
			wantFlags:  [][2]string{{"-forced-idr", "1"}},
		},
		{
			codec: "av1", decode: "software", encode: "qsv", device: "/dev/dri/renderD128", depth: 10,
			wantEnc: "av1_qsv", wantProf: "main", wantTag: "av01",
			wantFilter: "scale=w=160:h=90,format=p010le,hwupload=extra_hw_frames=64",
			wantFlags:  [][2]string{{"-idr_interval", "0"}, {"-forced_idr", "1"}},
		},
	}

	for _, tc := range cases {
		name := tc.wantEnc + "/" + tc.decode + "/" + strconv.Itoa(tc.depth) + "bit"
		t.Run(name, func(t *testing.T) {
			if got := VideoEncoder(tc.codec, tc.encode); got != tc.wantEnc {
				t.Fatalf("VideoEncoder(%q, %q) = %q, want %q", tc.codec, tc.encode, got, tc.wantEnc)
			}
			for _, output := range []string{"fmp4", "progressive"} {
				p := commandPlan()
				if output == "progressive" {
					p = progressiveVideoPlan()
				} else {
					p.Container, p.HLS.SegmentType = "mp4", "fmp4"
				}
				p.VideoCodec, p.VideoBitDepth = tc.codec, tc.depth
				p.Hardware = Hardware{Decode: tc.decode, Encode: tc.encode, Device: tc.device}
				args, err := BuildArgs(p)
				if err != nil {
					t.Fatalf("%s BuildArgs failed: %v", output, err)
				}
				for _, pair := range append([][2]string{
					{"-c:v", tc.wantEnc},
					{"-profile:v", tc.wantProf},
					{"-tag:v", tc.wantTag},
					{"-b:v", "256000"},
					{"-maxrate", "256000"},
					{"-bufsize", "512000"},
				}, tc.wantFlags...) {
					if !hasArgumentPair(args, pair[0], pair[1]) {
						t.Fatalf("%s missing arg pair %q %q in %v", output, pair[0], pair[1], args)
					}
				}
				if !hasArgumentPair(args, "-vf", tc.wantFilter) {
					t.Fatalf("%s unexpected -vf (want %q): %v", output, tc.wantFilter, args)
				}
			}
		})
	}

	// AV1 must remain restricted to fMP4/MP4 and rejected on MPEG-TS across all hardware vendors.
	for _, hw := range []Hardware{
		{Decode: "qsv", Encode: "qsv"},
		{Decode: "cuda", Encode: "nvenc"},
		{Decode: "vaapi", Encode: "vaapi"},
	} {
		p := commandPlan()
		p.Container = "ts"
		p.VideoCodec = "av1"
		p.Hardware = hw
		if err := ValidatePlan(p); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("AV1 on MPEG-TS must be rejected for %+v, got %v", hw, err)
		}
	}
}
