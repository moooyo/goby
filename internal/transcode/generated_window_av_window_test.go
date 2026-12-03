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
	return p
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
	args0, err := BuildArgs(slot0, 1)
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
	args15, err := BuildArgs(slot15, 2)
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
	argsTail, err := BuildArgs(tail, 1)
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
}
