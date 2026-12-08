package playback

import (
	"testing"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func fmp4AudioCopyTestSource(audioCodec string, channels, sampleRate int, audioBitrate int64) Source {
	return Source{
		ItemID:        "fmp4-audio-item",
		MediaSourceID: media.SourceID("fmp4-audio-item"),
		Path:          "/media/movie.mkv",
		ItemType:      "Movie",
		Info: media.Info{
			Container:     "matroska,webm",
			DurationTicks: 120 * media.TicksPerSecond,
			Bitrate:       4_000_000 + audioBitrate,
			Streams: []media.Stream{
				{
					Index:            0,
					CodecType:        "video",
					Codec:            "h264",
					Width:            1920,
					Height:           1080,
					Profile:          "High",
					Level:            41,
					AverageFrameRate: "24000/1001",
					Bitrate:          4_000_000,
					BitDepth:         8,
					PixelFormat:      "yuv420p",
					InterlaceKnown:   true,
					VideoRangeKnown:  true,
					VideoRange:       "SDR",
				},
				{
					Index:      1,
					CodecType:  "audio",
					Codec:      audioCodec,
					IsDefault:  true,
					Channels:   channels,
					SampleRate: sampleRate,
					Bitrate:    audioBitrate,
				},
			},
		},
	}
}

func fmp4AudioCopyTestRequest(container, audioCodecs string) Request {
	return Request{
		ID:            "fmp4-audio-item",
		MediaSourceID: media.SourceID("fmp4-audio-item"),
		DeviceProfile: &DeviceProfile{
			Name:                "fMP4 multi-codec client",
			SupportedMediaTypes: "Video",
			TranscodingProfiles: []TranscodingProfile{{
				Type:       DlnaProfileTypeVideo,
				Container:  container,
				Protocol:   "hls",
				Context:    EncodingContextStreaming,
				VideoCodec: "h264,hevc",
				AudioCodec: audioCodecs,
			}},
		},
	}
}

func TestPlanConversionFMP4MultiCodecAudioCopy(t *testing.T) {
	cases := []struct {
		name       string
		codec      string
		channels   int
		sampleRate int
		bitrate    int64
	}{
		{name: "aac", codec: "aac", channels: 2, sampleRate: 48_000, bitrate: 192_000},
		{name: "opus", codec: "opus", channels: 6, sampleRate: 48_000, bitrate: 256_000},
		{name: "ac3", codec: "ac3", channels: 6, sampleRate: 48_000, bitrate: 640_000},
		{name: "eac3", codec: "eac3", channels: 6, sampleRate: 48_000, bitrate: 768_000},
		{name: "flac", codec: "flac", channels: 2, sampleRate: 96_000, bitrate: 1_500_000},
	}

	for _, tc := range cases {
		t.Run(tc.name+"_copied_when_client_accepts", func(t *testing.T) {
			source := fmp4AudioCopyTestSource(tc.codec, tc.channels, tc.sampleRate, tc.bitrate)
			request := fmp4AudioCopyTestRequest("fmp4", "aac,opus,ac3,eac3,flac")
			limits := ConversionLimits{AllowRemux: true, AllowAudioTranscode: true, AllowVideoTranscode: true}

			decision := conversionTestPlan(t, source, request, limits)
			plan := decision.Plan
			if decision.Method != "DirectStream" {
				t.Fatalf("expected DirectStream remux for %s in fMP4, got %q", tc.codec, decision.Method)
			}
			if plan.HLS.SegmentType != "fmp4" || plan.Container != "mp4" {
				t.Fatalf("expected fMP4 plan, got container=%q segmentType=%q", plan.Container, plan.HLS.SegmentType)
			}
			if plan.VideoCodec != "copy" || plan.AudioCodec != "copy" || plan.AudioCopyCodec != tc.codec {
				t.Fatalf("expected copy with AudioCopyCodec=%q, got video=%q audio=%q audioCopy=%q",
					tc.codec, plan.VideoCodec, plan.AudioCodec, plan.AudioCopyCodec)
			}
			if !transcode.IsRemuxPlan(*plan) {
				t.Fatalf("expected IsRemuxPlan=true for fMP4 %s copy plan", tc.codec)
			}
		})

		if tc.codec == "aac" {
			continue
		}

		t.Run(tc.name+"_transcodes_to_aac_when_client_only_accepts_aac", func(t *testing.T) {
			source := fmp4AudioCopyTestSource(tc.codec, tc.channels, tc.sampleRate, tc.bitrate)
			request := fmp4AudioCopyTestRequest("fmp4", "aac")
			limits := ConversionLimits{AllowRemux: true, AllowAudioTranscode: true, AllowVideoTranscode: true}

			decision := conversionTestPlan(t, source, request, limits)
			plan := decision.Plan
			if decision.Method != "Transcode" {
				t.Fatalf("expected Transcode fallback for %s when client only accepts AAC, got %q", tc.codec, decision.Method)
			}
			if plan.VideoCodec != "copy" || plan.AudioCodec != "aac" || plan.AudioCopyCodec != "" {
				t.Fatalf("expected audio transcode to AAC without AudioCopyCodec, got video=%q audio=%q audioCopy=%q",
					plan.VideoCodec, plan.AudioCodec, plan.AudioCopyCodec)
			}
		})
	}
}

func TestPlanConversionFMP4AudioCopyRejectsUnsupportedCodecAndKeepsTSRulesIntact(t *testing.T) {
	limits := ConversionLimits{AllowRemux: true, AllowAudioTranscode: true, AllowVideoTranscode: true}

	// MP3 cannot be stream-copied into fMP4; falls back to AAC transcode.
	t.Run("fmp4_mp3_falls_back_to_aac_transcode", func(t *testing.T) {
		source := fmp4AudioCopyTestSource("mp3", 2, 48_000, 192_000)
		request := fmp4AudioCopyTestRequest("fmp4", "aac,mp3")
		decision := conversionTestPlan(t, source, request, limits)
		if decision.Method != "Transcode" || decision.Plan.AudioCodec != "aac" || decision.Plan.AudioCopyCodec != "" {
			t.Fatalf("expected MP3 in fMP4 to transcode to AAC, got method=%q plan=%+v", decision.Method, decision.Plan)
		}
	})

	// MPEG-TS audio copy rules remain untouched: Opus/AC3/EAC3/FLAC are not copied into TS.
	for _, codec := range []string{"opus", "ac3", "eac3", "flac"} {
		t.Run("mpegts_"+codec+"_transcodes_not_copied", func(t *testing.T) {
			source := fmp4AudioCopyTestSource(codec, 2, 48_000, 192_000)
			request := fmp4AudioCopyTestRequest("ts", "aac,"+codec)
			decision := conversionTestPlan(t, source, request, limits)
			if decision.Method != "Transcode" || decision.Plan.AudioCodec != "aac" || decision.Plan.AudioCopyCodec != "" {
				t.Fatalf("expected %s in MPEG-TS to transcode to AAC, got method=%q plan=%+v", codec, decision.Method, decision.Plan)
			}
		})
	}

	// Remux-only user (AllowAudioTranscode=false) succeeds when client accepts Opus in fMP4.
	t.Run("remux_only_user_succeeds_with_fmp4_opus_copy", func(t *testing.T) {
		source := fmp4AudioCopyTestSource("opus", 2, 48_000, 192_000)
		request := fmp4AudioCopyTestRequest("fmp4", "opus,aac")
		remuxOnly := ConversionLimits{AllowRemux: true, AllowAudioTranscode: false, AllowVideoTranscode: false}
		decision := conversionTestPlan(t, source, request, remuxOnly)
		if decision.Method != "DirectStream" || decision.Plan.AudioCodec != "copy" || decision.Plan.AudioCopyCodec != "opus" {
			t.Fatalf("expected DirectStream opus copy for remux-only user, got method=%q plan=%+v", decision.Method, decision.Plan)
		}
	})
}
