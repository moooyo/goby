package transcode

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func generatedAVWindowTestPlan(segmentType string, renditions int, start, end int64, startNum int, fps float64, withAudio bool) Plan {
	p := Plan{
		Container:        "mp4",
		VideoStreamIndex: 0,
		VideoCodec:       "h264",
		VideoBitrate:     1_500_000,
		Width:            160,
		Height:           96,
		FrameRate:        fps,
		AudioStreamIndex: -1,
		DurationTicks:    1_001_000_000, // 100.1s = 2400 frames @ 24000/1001
		StartTicks:       start,
		SegmentSeconds:   6,
		HLS: HLSPlan{
			SegmentType:    segmentType,
			RenditionCount: renditions,
			Window: HLSWindow{
				EndTicks:           end,
				StartNumber:        startNum,
				NativeClockVersion: GeneratedWindowNativeClockV3,
			},
		},
	}
	if segmentType == "mpegts" {
		p.Container = "ts"
	}
	if renditions == 2 {
		p.HLS.Renditions[0] = HLSRendition{Width: 160, Height: 96, VideoBitrate: 1_500_000}
		p.HLS.Renditions[1] = HLSRendition{Width: 128, Height: 72, VideoBitrate: 500_000}
	}
	if withAudio {
		p.AudioStreamIndex = 1
		p.AudioCodec = "aac"
		p.AudioBitrate = 128_000
		p.AudioChannels = 2
		p.AudioSampleRate = 48_000
	}
	return mustCaptureTestPlan(p, 1)
}

func TestGeneratedWindowFrameRateAndTimeline(t *testing.T) {
	for _, tc := range []struct {
		fps     float64
		wantNum int64
		wantDen int64
		wantStr string
		wantOK  bool
	}{
		{24, 24, 1, "24", true},
		{25, 25, 1, "25", true},
		{30, 30, 1, "30", true},
		{60, 60, 1, "60", true},
		{24000.0 / 1001.0, 24000, 1001, "24000/1001", true},
		{23.976, 24000, 1001, "24000/1001", true},
		{23.976024, 24000, 1001, "24000/1001", true},
		{30000.0 / 1001.0, 30000, 1001, "30000/1001", true},
		{29.97, 30000, 1001, "30000/1001", true},
		{60000.0 / 1001.0, 60000, 1001, "60000/1001", true},
		{59.94, 60000, 1001, "60000/1001", true},
		{23.5, 0, 0, "", false},
		{0, 0, 0, "", false},
		{120, 0, 0, "", false},
	} {
		num, den, ok := GeneratedWindowFrameRate(tc.fps)
		if ok != tc.wantOK || num != tc.wantNum || den != tc.wantDen {
			t.Fatalf("GeneratedWindowFrameRate(%v) = (%d,%d,%t), want (%d,%d,%t)", tc.fps, num, den, ok, tc.wantNum, tc.wantDen, tc.wantOK)
		}
		gotStr, _ := GeneratedWindowFrameRateString(tc.fps)
		if gotStr != tc.wantStr {
			t.Fatalf("GeneratedWindowFrameRateString(%v) = %q, want %q", tc.fps, gotStr, tc.wantStr)
		}
	}

	timeline, err := BuildGeneratedAVWindowTimeline(1_001_000_000, 6, 24000.0/1001.0)
	if err != nil {
		t.Fatal(err)
	}
	if len(timeline.Segments) != 17 || timeline.TargetDuration != 7 {
		t.Fatalf("NTSC timeline = %d segments, target=%d, want 17, 7", len(timeline.Segments), timeline.TargetDuration)
	}
	if timeline.Segments[15].StartTicks != 900_900_000 || timeline.Segments[15].DurationTicks != 60_060_000 {
		t.Fatalf("slot 15 = %+v, want start=900900000 dur=60060000", timeline.Segments[15])
	}
	if timeline.Segments[16].StartTicks != 960_960_000 || timeline.Segments[16].DurationTicks != 40_040_000 {
		t.Fatalf("tail slot 16 = %+v, want start=960960000 dur=40040000", timeline.Segments[16])
	}
	frames15, exact15 := GeneratedWindowSlotFrameCount(900_900_000, 960_960_000, 24000.0/1001.0)
	if frames15 != 144 || !exact15 {
		t.Fatalf("slot 15 frames = (%d,%t), want (144,true)", frames15, exact15)
	}
	frames16, exact16 := GeneratedWindowSlotFrameCount(960_960_000, 1_001_000_000, 24000.0/1001.0)
	if frames16 != 96 || !exact16 {
		t.Fatalf("slot 16 frames = (%d,%t), want (96,true)", frames16, exact16)
	}
}

func TestGeneratedWindowAVBuildArgs(t *testing.T) {
	// Slot 0 with AAC audio in MPEG-TS uses a 40ms positive offset with avoid_negative_ts=disabled
	// to avoid both 33-bit MPEG-TS wrap and frame-0 duration stretching.
	slot0 := generatedAVWindowTestPlan("mpegts", 0, 0, 60_060_000, 0, 24000.0/1001.0, true)
	if GeneratedWindowClosureEligible(slot0) {
		t.Fatal("A/V rational plan must not claim strict v1/v2 video-only closure eligibility")
	}
	args0, err := BuildArgs(slot0)
	if err != nil {
		t.Fatal(err)
	}
	if !hasArgumentPair(args0, "-r", "24000/1001") || !hasArgumentPair(args0, "-g", "144") ||
		!hasArgumentPair(args0, "-frames:v", "144") || !hasArgumentPair(args0, "-force_key_frames", "expr:eq(n,0)") ||
		!hasArgumentPair(args0, "-af", "aresample=async=1:first_pts=0") ||
		!hasArgumentPair(args0, "-avoid_negative_ts", "disabled") || !hasArgumentPair(args0, "-output_ts_offset", "0.0400000") ||
		!hasArgumentPair(args0, "-hls_time", "7") || slices.Contains(args0, "-ss") {
		t.Fatalf("unexpected slot 0 A/V args: %v", args0)
	}

	// Distant slot 15 in fMP4 ABR uses -ss, -output_ts_offset, avoid_negative_ts=disabled, and frag_discont.
	slot15 := generatedAVWindowTestPlan("fmp4", 2, 900_900_000, 960_960_000, 15, 24000.0/1001.0, true)
	args15, err := BuildArgs(slot15)
	if err != nil {
		t.Fatal(err)
	}
	joined15 := strings.Join(args15, " ")
	if !hasArgumentPair(args15, "-ss", "90.0900000") ||
		strings.Count(joined15, "-output_ts_offset 90.0900000") != 2 ||
		strings.Count(joined15, "-r 24000/1001") != 2 ||
		strings.Count(joined15, "-frames:v 144") != 2 ||
		strings.Count(joined15, "-start_number 15") != 2 ||
		strings.Count(joined15, "-hls_time 7") != 2 ||
		strings.Count(joined15, "use_editlist=0:avoid_negative_ts=disabled:movflags=+frag_discont") != 2 {
		t.Fatalf("unexpected distant slot 15 ABR fMP4 args: %v", args15)
	}

	// Tail slot omits -frames:v so non-integral real-world tail durations finish cleanly at EOF.
	tail := generatedAVWindowTestPlan("fmp4", 0, 960_960_000, 1_001_000_000, 16, 24000.0/1001.0, true)
	argsTail, err := BuildArgs(tail)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(argsTail, "-frames:v") || !hasArgumentPair(argsTail, "-t", "4.0040000") {
		t.Fatalf("unexpected tail slot args: %v", argsTail)
	}
}

func TestValidateGeneratedAVWindowClosure(t *testing.T) {
	plan := generatedAVWindowTestPlan("fmp4", 2, 900_900_000, 960_960_000, 15, 24000.0/1001.0, true)
	var mux [MaxHLSRenditions]HLSMuxClock
	var outputs [MaxHLSRenditions]GeneratedSegmentBounds
	var lists [MaxHLSRenditions]MediaPlaylist
	for v := 0; v < 2; v++ {
		mux[v] = HLSMuxClock{Rendition: v, TimeBaseNumerator: 1, TimeBaseDenominator: 24000, PTS: 0}
		lists[v] = MediaPlaylist{
			Type:     "EVENT",
			Sequence: 15,
			Ended:    true,
			InitName: "v" + string(rune('0'+v)) + "-init.mp4",
			Segments: []MediaSegment{{Number: 15, DurationTicks: 60_060_000, Discontinuity: true, Name: "v" + string(rune('0'+v)) + "-segment-000015.m4s"}},
		}
		outputs[v] = GeneratedSegmentBounds{
			InitializationSHA256: [32]byte{byte(v + 1)},
			SegmentSHA256:        [32]byte{byte(v + 11)},
			Video: GeneratedTrackBounds{
				Present:                   true,
				Kind:                      "video",
				Codec:                     "h264",
				TimeBase:                  GeneratedRational{Num: 1, Den: 24000},
				FirstPTS:                  2_162_160, // 90.090s
				LastPTS:                   2_305_303, // 96.054292s
				EndPTS:                    2_306_304, // 96.096s
				FirstPacketPTS:            2_162_160,
				LastPacketPTS:             2_305_303,
				FirstDTS:                  2_162_160,
				LastDTS:                   2_305_303,
				EndDTS:                    2_306_304,
				MinPacketDuration:         1001,
				MaxPacketDuration:         1001,
				PresentationDecodeAligned: true,
				PacketCount:               144,
				FirstKey:                  true,
			},
			Audio: GeneratedTrackBounds{
				Present:     true,
				Kind:        "audio",
				Codec:       "aac",
				TimeBase:    GeneratedRational{Num: 1, Den: 48000},
				SampleRate:  48000,
				FirstPTS:    4_323_296, // 90.090s - 1024 samples
				EndPTS:      4_612_608, // 96.096s
				PacketCount: 283,
			},
		}
	}
	closure, err := ValidateGeneratedAVWindowClosure(plan, mux, outputs, lists)
	if err != nil || closure.NativeClockVersion != GeneratedWindowNativeClockV3 || closure.RenditionCount != 2 {
		t.Fatalf("valid V3 ABR closure rejected: %+v %v", closure, err)
	}

	// Reject missing audio on an A/V plan.
	badAudio := outputs
	badAudio[1].Audio.Present = false
	if _, err := ValidateGeneratedAVWindowClosure(plan, mux, badAudio, lists); !errors.Is(err, ErrInvalidTimeline) {
		t.Fatalf("missing audio was accepted: %v", err)
	}

	// Reject drifted audio start (>2048 samples off).
	driftedAudio := outputs
	driftedAudio[0].Audio.FirstPTS += 5000
	if _, err := ValidateGeneratedAVWindowClosure(plan, mux, driftedAudio, lists); !errors.Is(err, ErrInvalidTimeline) {
		t.Fatalf("drifted audio start was accepted: %v", err)
	}

	// Reject ABR rendition frame count mismatch.
	mismatch := outputs
	mismatch[1].Video.PacketCount = 143
	if _, err := ValidateGeneratedAVWindowClosure(plan, mux, mismatch, lists); !errors.Is(err, ErrInvalidTimeline) {
		t.Fatalf("mismatched rendition frame count was accepted: %v", err)
	}

	// Verify HEVC and AV1 fMP4 closures validate matching output codec and reject codec mismatch.
	for _, codec := range []string{"hevc", "av1"} {
		cp := generatedAVWindowTestPlan("fmp4", 0, 900_900_000, 960_960_000, 15, 24000.0/1001.0, true)
		cp.VideoCodec = codec
		var cMux [MaxHLSRenditions]HLSMuxClock
		var cOut [MaxHLSRenditions]GeneratedSegmentBounds
		var cLists [MaxHLSRenditions]MediaPlaylist
		cMux[0] = mux[0]
		cOut[0] = outputs[0]
		cOut[0].Video.Codec = codec
		cLists[0] = lists[0]
		cLists[0].InitName = "init.mp4"
		cLists[0].Segments = []MediaSegment{{Number: 15, DurationTicks: 60_060_000, Discontinuity: true, Name: "segment-000015.m4s"}}
		if _, err := ValidateGeneratedAVWindowClosure(cp, cMux, cOut, cLists); err != nil {
			t.Fatalf("valid %s V3 closure rejected: %v", codec, err)
		}
		wrongCodec := cOut
		wrongCodec[0].Video.Codec = "h264"
		if _, err := ValidateGeneratedAVWindowClosure(cp, cMux, wrongCodec, cLists); !errors.Is(err, ErrInvalidTimeline) {
			t.Fatalf("%s closure accepted mismatched h264 output: %v", codec, err)
		}
	}
}

func TestGeneratedWindowAVHardwareCodecsAndVideoFilters(t *testing.T) {
	hdr10 := VideoFilters{
		ToneMap: "hdr10", SourceTransfer: "smpte2084", SourcePrimaries: "bt2020",
		SourceMatrix: "bt2020nc", SourceRange: "tv", SourceBitDepth: 10,
	}
	vaapiDeint := VideoFilters{Backend: "vaapi", Deinterlace: "tff", SourceBitDepth: 8}
	vulkanHDR := hdr10
	vulkanHDR.Backend = "vulkan"
	vulkanDV := VideoFilters{
		Backend: "vulkan", ToneMap: "dolbyvision", DVProfile: 8,
		SourceBitDepth: 10, SourceTransfer: "smpte2084", SourcePrimaries: "bt2020",
		SourceMatrix: "bt2020nc", SourceRange: "tv",
	}

	for _, tc := range []struct {
		name        string
		mutate      func(*Plan)
		wantArgs    [][2]string
		wantContain []string
	}{
		{
			name: "vaapi_h264_fmp4",
			mutate: func(p *Plan) {
				p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
			},
			wantArgs:    [][2]string{{"-c:v", "h264_vaapi"}, {"-r", "24000/1001"}, {"-frames:v", "144"}, {"-output_ts_offset", "90.0900000"}},
			wantContain: []string{"scale_vaapi"},
		},
		{
			name: "vaapi_hevc_10bit_fmp4",
			mutate: func(p *Plan) {
				p.VideoCodec, p.VideoBitDepth, p.VideoProfile = "hevc", 10, "main10"
				p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
			},
			wantArgs:    [][2]string{{"-c:v", "hevc_vaapi"}, {"-tag:v", "hev1"}, {"-profile:v", "main10"}},
			wantContain: []string{"p010le"},
		},
		{
			name: "vaapi_av1_fmp4",
			mutate: func(p *Plan) {
				p.VideoCodec = "av1"
				p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
			},
			wantArgs: [][2]string{{"-c:v", "av1_vaapi"}, {"-tag:v", "av01"}},
		},
		{
			name: "qsv_h264_mpegts",
			mutate: func(p *Plan) {
				p.Container, p.HLS.SegmentType = "ts", "mpegts"
				p.Hardware = Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"}
			},
			wantArgs:    [][2]string{{"-c:v", "h264_qsv"}, {"-forced_idr", "1"}, {"-r", "24000/1001"}},
			wantContain: []string{"vpp_qsv"},
		},
		{
			name: "qsv_hevc_10bit_fmp4",
			mutate: func(p *Plan) {
				p.VideoCodec, p.VideoBitDepth, p.VideoProfile = "hevc", 10, "main10"
				p.Hardware = Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"}
			},
			wantArgs:    [][2]string{{"-c:v", "hevc_qsv"}, {"-tag:v", "hvc1"}, {"-profile:v", "main10"}, {"-forced_idr", "1"}},
			wantContain: []string{"vpp_qsv", "p010le"},
		},
		{
			name: "qsv_av1_fmp4",
			mutate: func(p *Plan) {
				p.VideoCodec = "av1"
				p.Hardware = Hardware{Decode: "qsv", Encode: "qsv", Device: "/dev/dri/renderD128"}
			},
			wantArgs:    [][2]string{{"-c:v", "av1_qsv"}, {"-tag:v", "av01"}, {"-forced_idr", "1"}},
			wantContain: []string{"vpp_qsv"},
		},
		{
			name: "nvenc_h264_fmp4",
			mutate: func(p *Plan) {
				p.Hardware = Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"}
			},
			wantArgs:    [][2]string{{"-c:v", "h264_nvenc"}, {"-forced-idr", "1"}},
			wantContain: []string{"scale_cuda"},
		},
		{
			name: "nvenc_hevc_10bit_fmp4",
			mutate: func(p *Plan) {
				p.VideoCodec, p.VideoBitDepth, p.VideoProfile = "hevc", 10, "main10"
				p.Hardware = Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"}
			},
			wantArgs:    [][2]string{{"-c:v", "hevc_nvenc"}, {"-tag:v", "hvc1"}, {"-profile:v", "main10"}, {"-forced-idr", "1"}},
			wantContain: []string{"scale_cuda", "p010le"},
		},
		{
			name: "nvenc_av1_fmp4",
			mutate: func(p *Plan) {
				p.VideoCodec = "av1"
				p.Hardware = Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"}
			},
			wantArgs:    [][2]string{{"-c:v", "av1_nvenc"}, {"-tag:v", "av01"}, {"-forced-idr", "1"}},
			wantContain: []string{"scale_cuda"},
		},
		{
			name: "software_deinterlace_and_hdr_tonemap",
			mutate: func(p *Plan) {
				p.VideoFilters = hdr10
				p.VideoFilters.Deinterlace = "tff"
			},
			wantArgs:    [][2]string{{"-c:v", "libx264"}, {"-field_order", "progressive"}},
			wantContain: []string{"bwdif=mode=send_frame:parity=tff:deint=all", "zscale=", "tonemap="},
		},
		{
			name: "vaapi_deinterlace",
			mutate: func(p *Plan) {
				p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
				p.VideoFilters = vaapiDeint
			},
			wantArgs:    [][2]string{{"-c:v", "h264_vaapi"}, {"-field_order", "progressive"}},
			wantContain: []string{"deinterlace_vaapi="},
		},
		{
			name: "vulkan_libplacebo_hdr10_and_vaapi_encode",
			mutate: func(p *Plan) {
				p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
				p.VideoFilters = vulkanHDR
			},
			wantArgs:    [][2]string{{"-c:v", "h264_vaapi"}, {"-color_primaries", "bt709"}},
			wantContain: []string{"libplacebo=", "tonemapping=bt.2390"},
		},
		{
			name: "vulkan_libplacebo_dolby_vision",
			mutate: func(p *Plan) {
				p.Hardware = Hardware{Decode: "software", Encode: "vaapi", Device: "/dev/dri/renderD128"}
				p.VideoFilters = vulkanDV
			},
			wantArgs:    [][2]string{{"-c:v", "h264_vaapi"}},
			wantContain: []string{"libplacebo="},
		},
		{
			name: "software_hevc_fmp4",
			mutate: func(p *Plan) {
				p.VideoCodec = "hevc"
			},
			wantArgs: [][2]string{{"-c:v", "libx265"}, {"-tag:v", "hvc1"}, {"-forced-idr", "1"}},
		},
		{
			name: "software_av1_fmp4",
			mutate: func(p *Plan) {
				p.VideoCodec = "av1"
			},
			wantArgs: [][2]string{{"-c:v", "libaom-av1"}, {"-tag:v", "av01"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := generatedAVWindowTestPlan("fmp4", 0, 900_900_000, 960_960_000, 15, 24000.0/1001.0, true)
			tc.mutate(&p)
			p = mustCaptureTestPlan(p, 2)
			if !GeneratedWindowAVEligible(p) || !GeneratedWindowAVNativeClockEligible(p) {
				t.Fatalf("expected V3 eligibility for %+v", p)
			}
			if GeneratedWindowClosureEligible(p) {
				t.Fatalf("hardware/filtered/AV plan must not claim strict V1/V2 video-only closure")
			}
			args, err := BuildArgs(p)
			if err != nil {
				t.Fatalf("BuildArgs failed: %v", err)
			}
			for _, pair := range tc.wantArgs {
				if !hasArgumentPair(args, pair[0], pair[1]) {
					t.Fatalf("missing arg pair %q %q in %v", pair[0], pair[1], args)
				}
			}
			joined := strings.Join(args, " ")
			for _, substr := range tc.wantContain {
				if !strings.Contains(joined, substr) {
					t.Fatalf("missing %q in %s", substr, joined)
				}
			}
		})
	}

	// Negative eligibility checks.
	for name, mutate := range map[string]func(*Plan){
		"av1 on mpegts": func(p *Plan) {
			p.Container, p.HLS.SegmentType, p.VideoCodec = "ts", "mpegts", "av1"
		},
		"av1 on nvenc mpegts": func(p *Plan) {
			p.Container, p.HLS.SegmentType, p.VideoCodec = "ts", "mpegts", "av1"
			p.Hardware = Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"}
		},
		"dolbyvision with hw decode": func(p *Plan) {
			p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
			p.VideoFilters = vulkanDV
		},
		"mixed hardware backends": func(p *Plan) {
			p.Hardware = Hardware{Decode: "cuda", Encode: "vaapi"}
		},
		"invalid hardware device": func(p *Plan) {
			p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/etc/passwd"}
		},
		"video copy": func(p *Plan) {
			p.VideoCodec, p.VideoCopyCodec = "copy", "h264"
		},
		"burn subtitle with nvenc": func(p *Plan) {
			p.Hardware = Hardware{Decode: "cuda", Encode: "nvenc", Device: "0"}
			p.Subtitle = SubtitlePlan{Mode: "burn", StreamIndex: 2, Codec: "subrip"}
		},
		"burn subtitle with vaapi without vulkan": func(p *Plan) {
			p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
			p.Subtitle = SubtitlePlan{Mode: "burn", StreamIndex: 2, Codec: "subrip"}
		},
		"burn subtitle mixed with hls sidecar": func(p *Plan) {
			p.Subtitle = SubtitlePlan{Mode: "burn", StreamIndex: 2, Codec: "subrip"}
			p.HLS.Subtitles = HLSSubtitlePlan{Count: 1, Tracks: [MaxHLSSubtitleTracks]HLSSubtitleTrack{{StreamIndex: 3, Codec: "ass"}}}
		},
		"audio copy with transcode bitrate": func(p *Plan) {
			p.AudioCodec = "copy"
			p.AudioBitrate = 128_000
		},
		"audio mp3 transcode": func(p *Plan) {
			p.Container, p.HLS.SegmentType = "ts", "mpegts"
			p.AudioCodec = "mp3"
		},
	} {
		t.Run("reject_"+name, func(t *testing.T) {
			p := generatedAVWindowTestPlan("fmp4", 0, 900_900_000, 960_960_000, 15, 24000.0/1001.0, true)
			mutate(&p)
			if GeneratedWindowAVEligible(p) {
				t.Fatalf("unsupported V3 plan was accepted: %+v", p)
			}
		})
	}
}

func TestGeneratedWindowAVAudioCopyAndSidecarSubtitles(t *testing.T) {
	makeAudioCopyPlan := func(segmentType string, start, end int64, startNum int) Plan {
		p := generatedAVWindowTestPlan(segmentType, 0, start, end, startNum, 24000.0/1001.0, false)
		p.AudioStreamIndex = 1
		p.AudioCodec = "copy"
		p.HLS.Subtitles = HLSSubtitlePlan{
			Count: 2,
			Tracks: [MaxHLSSubtitleTracks]HLSSubtitleTrack{
				{StreamIndex: 2, Codec: "subrip"},
				{StreamIndex: 3, Codec: "ass"},
			},
		}
		return p
	}

	// Slot 0 audio copy + HLS sidecar subtitles: keeps +40ms output offset, -c:a copy, -sn, no -af.
	slot0 := makeAudioCopyPlan("fmp4", 0, 60_060_000, 0)
	if !GeneratedWindowAVEligible(slot0) || !GeneratedWindowAVNativeClockEligible(slot0) || GeneratedWindowClosureEligible(slot0) {
		t.Fatalf("expected V3 eligibility for audio copy + sidecar subtitles: %+v", slot0)
	}
	args0, err := BuildArgs(slot0)
	if err != nil {
		t.Fatalf("BuildArgs slot 0 audio copy failed: %v", err)
	}
	if !hasArgumentPair(args0, "-c:a", "copy") || !hasArgumentPair(args0, "-output_ts_offset", "0.0400000") ||
		!slices.Contains(args0, "-sn") || slices.Contains(args0, "-af") {
		t.Fatalf("unexpected slot 0 audio copy args: %v", args0)
	}

	// Slot 15 audio copy + sidecar HLS subtitle on MPEG-TS.
	slot15TS := generatedAVWindowTestPlan("mpegts", 0, 900_900_000, 960_960_000, 15, 24000.0/1001.0, false)
	slot15TS.AudioStreamIndex = 1
	slot15TS.AudioCodec = "copy"
	slot15TS.HLS.Subtitles = HLSSubtitlePlan{Count: 1, Tracks: [MaxHLSSubtitleTracks]HLSSubtitleTrack{{StreamIndex: 2, Codec: "subrip"}}}
	if !GeneratedWindowAVEligible(slot15TS) || !GeneratedWindowAVNativeClockEligible(slot15TS) {
		t.Fatalf("expected V3 eligibility for MPEG-TS audio copy + HLS subtitle: %+v", slot15TS)
	}
	args15TS, err := BuildArgs(slot15TS)
	if err != nil {
		t.Fatalf("BuildArgs slot 15 TS audio copy failed: %v", err)
	}
	if !hasArgumentPair(args15TS, "-c:a", "copy") || !hasArgumentPair(args15TS, "-output_ts_offset", "90.0900000") ||
		!slices.Contains(args15TS, "-sn") || slices.Contains(args15TS, "-af") {
		t.Fatalf("unexpected slot 15 TS audio copy args: %v", args15TS)
	}

	// ValidateGeneratedAVWindowClosure with audio copy across compatible codecs & 44.1kHz TS dither.
	for _, tc := range []struct {
		name        string
		segmentType string
		audioCodec  string
		sampleRate  int64
		gapTicks    int64
		wantOK      bool
	}{
		{"fmp4_aac_48k", "fmp4", "aac", 48000, 0, true},
		{"fmp4_eac3_48k", "fmp4", "eac3", 48000, 0, true},
		{"fmp4_mp3_rejected", "fmp4", "mp3", 48000, 0, false},
		{"ts_mp3_44k_dither", "mpegts", "mp3", 44100, 1, true},
		{"ts_mkv_aac_1ms_jitter", "mpegts", "aac", 48000, 60, true},
		{"ts_mkv_aac_dropped_frame_rejected", "mpegts", "aac", 48000, 1920, false},
		{"ts_ac3_48k", "mpegts", "ac3", 48000, 0, true},
		{"ts_pcm_rejected", "mpegts", "pcm_s16le", 48000, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := makeAudioCopyPlan(tc.segmentType, 900_900_000, 960_960_000, 15)
			var mux [MaxHLSRenditions]HLSMuxClock
			var out [MaxHLSRenditions]GeneratedSegmentBounds
			var lists [MaxHLSRenditions]MediaPlaylist
			mux[0] = HLSMuxClock{Rendition: 0, TimeBaseNumerator: 1, TimeBaseDenominator: 24000, PTS: 0}
			segName := "segment-000015.m4s"
			initName := "init.mp4"
			if tc.segmentType == "mpegts" {
				segName, initName = "segment-000015.ts", ""
			}
			lists[0] = MediaPlaylist{
				Type: "EVENT", Sequence: 15, Ended: true, InitName: initName,
				Segments: []MediaSegment{{Number: 15, DurationTicks: 60_060_000, Discontinuity: true, Name: segName}},
			}
			audioTB := tc.sampleRate
			firstAudioPTS := (900_900_000 * audioTB) / 10_000_000
			endAudioPTS := (960_960_000 * audioTB) / 10_000_000
			out[0] = GeneratedSegmentBounds{
				InitializationSHA256: [32]byte{1},
				SegmentSHA256:        [32]byte{2},
				Video: GeneratedTrackBounds{
					Present: true, Kind: "video", Codec: "h264",
					TimeBase: GeneratedRational{Num: 1, Den: 24000},
					FirstPTS: 2_162_160, LastPTS: 2_305_303, EndPTS: 2_306_304,
					FirstPacketPTS: 2_162_160, LastPacketPTS: 2_305_303,
					FirstDTS: 2_162_160, LastDTS: 2_305_303, EndDTS: 2_306_304,
					MinPacketDuration: 1001, MaxPacketDuration: 1001,
					PresentationDecodeAligned: true, PacketCount: 144, FirstKey: true,
				},
				Audio: GeneratedTrackBounds{
					Present: true, Kind: "audio", Codec: tc.audioCodec,
					TimeBase: GeneratedRational{Num: 1, Den: audioTB}, SampleRate: tc.sampleRate,
					FirstPTS: firstAudioPTS, EndPTS: endAudioPTS, PacketCount: 250,
					MaxPresentationGapTicks: tc.gapTicks, TotalPresentationGapTicks: tc.gapTicks * 10,
				},
			}
			_, err := ValidateGeneratedAVWindowClosure(p, mux, out, lists)
			if tc.wantOK && err != nil {
				t.Fatalf("expected valid audio copy closure, got %v", err)
			}
			if !tc.wantOK && !errors.Is(err, ErrInvalidTimeline) {
				t.Fatalf("expected ErrInvalidTimeline for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestGeneratedWindowAVBurnSubtitles(t *testing.T) {
	extTag := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name        string
		segmentType string
		renditions  int
		start, end  int64
		startNum    int
		mutate      func(*Plan)
		wantArgs    [][2]string
		wantContain []string
	}{
		{
			name:        "embedded_ass_with_fonts_and_offset_distant_slot",
			segmentType: "fmp4",
			start:       900_900_000,
			end:         960_960_000,
			startNum:    15,
			mutate: func(p *Plan) {
				p.Subtitle = SubtitlePlan{
					Mode:        "burn",
					Codec:       "ass",
					StreamIndex: 2,
					OffsetTicks: 5_000_000, // +0.5s caption delay
					FontStreams: "3,4",
				}
			},
			wantArgs: [][2]string{{"-ss", "90.0900000"}, {"-output_ts_offset", "90.0900000"}, {"-frames:v", "144"}},
			wantContain: []string{
				"settb=AVTB,setpts=PTS+(89.5900000)/TB,subtitles=filename='subtitle.ass':fontsdir='.',setpts=PTS-(89.5900000)/TB",
			},
		},
		{
			name:        "external_text_srt_slot0",
			segmentType: "mpegts",
			start:       0,
			end:         60_060_000,
			startNum:    0,
			mutate: func(p *Plan) {
				p.Subtitle = SubtitlePlan{
					Mode:        "burn",
					Codec:       "srt",
					StreamIndex: 100,
					ExternalTag: extTag,
				}
			},
			wantArgs:    [][2]string{{"-output_ts_offset", "0.0400000"}, {"-frames:v", "144"}},
			wantContain: []string{"subtitles=filename='subtitle.ass'"},
		},
		{
			name:        "embedded_pgs_bitmap_abr_distant_slot",
			segmentType: "fmp4",
			renditions:  2,
			start:       900_900_000,
			end:         960_960_000,
			startNum:    15,
			mutate: func(p *Plan) {
				p.Subtitle = SubtitlePlan{
					Mode:        "burn",
					Codec:       "hdmv_pgs_subtitle",
					StreamIndex: 2,
				}
			},
			wantArgs: [][2]string{{"-discard:v", "all"}, {"-discard:a", "all"}, {"-itsoffset", "-90.0900000"}},
			wantContain: []string{
				"overlay=eof_action=pass:shortest=0:repeatlast=0",
				"[goby_v0_video]",
				"[goby_v1_video]",
			},
		},
		{
			name:        "external_pgs_sup_distant_slot",
			segmentType: "fmp4",
			start:       900_900_000,
			end:         960_960_000,
			startNum:    15,
			mutate: func(p *Plan) {
				p.Subtitle = SubtitlePlan{
					Mode:                 "burn",
					Codec:                "hdmv_pgs_subtitle",
					StreamIndex:          100,
					ExternalTag:          extTag,
					ExternalStreamIndex:  0,
					ExternalCanvasWidth:  320,
					ExternalCanvasHeight: 192,
				}
			},
			wantArgs:    [][2]string{{"-f", "sup"}, {"-seek_timestamp", "1"}, {"-itsoffset", "-90.0900000"}, {"-i", "subtitle.sup"}},
			wantContain: []string{"scale=w=320:h=192:flags=bilinear,setsar=1", "overlay=eof_action=pass:shortest=0:repeatlast=0"},
		},
		{
			name:        "external_vobsub_distant_slot",
			segmentType: "mpegts",
			start:       900_900_000,
			end:         960_960_000,
			startNum:    15,
			mutate: func(p *Plan) {
				p.Subtitle = SubtitlePlan{
					Mode:                 "burn",
					Codec:                "dvd_subtitle",
					StreamIndex:          101,
					ExternalTag:          extTag,
					ExternalStreamIndex:  1,
					ExternalCanvasWidth:  720,
					ExternalCanvasHeight: 480,
				}
			},
			wantArgs:    [][2]string{{"-f", "vobsub"}, {"-sub_name", "subtitle.sub"}, {"-i", "subtitle.idx"}, {"-itsoffset", "-90.0900000"}},
			wantContain: []string{"[1:1]settb=AVTB,format=rgba,scale=w=720:h=480"},
		},
		{
			name:        "vulkan_gpu_libplacebo_text_and_vaapi_encode",
			segmentType: "fmp4",
			start:       900_900_000,
			end:         960_960_000,
			startNum:    15,
			mutate: func(p *Plan) {
				p.Hardware = Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
				p.VideoFilters = VideoFilters{Backend: "vulkan", SourceBitDepth: 8}
				p.Subtitle = SubtitlePlan{Mode: "burn", Codec: "ass", StreamIndex: 2}
			},
			wantArgs:    [][2]string{{"-c:v", "h264_vaapi"}, {"-output_ts_offset", "90.0900000"}},
			wantContain: []string{"subtitles=filename='subtitle.ass':alpha=1", "libplacebo=inputs=2:"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := generatedAVWindowTestPlan(tc.segmentType, tc.renditions, tc.start, tc.end, tc.startNum, 24000.0/1001.0, true)
			tc.mutate(&p)
			if !GeneratedWindowAVEligible(p) || !GeneratedWindowAVNativeClockEligible(p) {
				t.Fatalf("expected V3 eligibility for burn-in subtitle plan %+v", p)
			}
			if GeneratedWindowClosureEligible(p) {
				t.Fatalf("burn-in subtitle plan must not claim strict V1/V2 video-only closure")
			}
			args, err := BuildArgs(p)
			if err != nil {
				t.Fatalf("BuildArgs failed: %v", err)
			}
			for _, pair := range tc.wantArgs {
				if !hasArgumentPair(args, pair[0], pair[1]) {
					t.Fatalf("missing arg pair %q %q in %v", pair[0], pair[1], args)
				}
			}
			joined := strings.Join(args, " ")
			for _, substr := range tc.wantContain {
				if !strings.Contains(joined, substr) {
					t.Fatalf("missing %q in %s", substr, joined)
				}
			}
		})
	}
}
