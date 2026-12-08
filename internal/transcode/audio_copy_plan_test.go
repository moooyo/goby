package transcode

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestAudioCopyCodecValidationMatrix(t *testing.T) {
	baseFMP4 := func() Plan {
		p, err := CaptureExecution(Plan{
			Container:        "mp4",
			HLS:              HLSPlan{SegmentType: "fmp4"},
			VideoCodec:       "copy",
			VideoCopyCodec:   "h264",
			AudioCodec:       "copy",
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationTicks:    60 * ticksPerSecond,
			SegmentSeconds:   6,
		}, DefaultExecutionOptions(0))
		if err != nil {
			t.Fatalf("CaptureExecution(fmp4): %v", err)
		}
		return p
	}
	baseTS := func() Plan {
		p, err := CaptureExecution(Plan{
			Container:        "ts",
			VideoCodec:       "copy",
			VideoCopyCodec:   "h264",
			AudioCodec:       "copy",
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationTicks:    60 * ticksPerSecond,
			SegmentSeconds:   6,
		}, DefaultExecutionOptions(0))
		if err != nil {
			t.Fatalf("CaptureExecution(ts): %v", err)
		}
		return p
	}

	// Valid fMP4 copy codecs (including empty for backward compatibility).
	for _, codec := range []string{"", "aac", "opus", "ac3", "eac3", "flac"} {
		t.Run("fmp4_valid_"+codec, func(t *testing.T) {
			p := baseFMP4()
			p.AudioCopyCodec = codec
			if err := ValidatePlan(p); err != nil {
				t.Fatalf("expected valid fMP4 audio copy plan for %q, got %v", codec, err)
			}
			if !IsRemuxPlan(p) {
				t.Fatalf("expected IsRemuxPlan=true for audio copy codec %q", codec)
			}
			if got := AudioOutputCodec(p); got != codec {
				t.Fatalf("AudioOutputCodec = %q, want %q", got, codec)
			}
		})
	}

	// Valid MPEG-TS copy codecs (including empty, aac, mp3, ac3, eac3).
	for _, codec := range []string{"", "aac", "mp3", "ac3", "eac3"} {
		t.Run("ts_valid_"+codec, func(t *testing.T) {
			p := baseTS()
			p.AudioCopyCodec = codec
			if err := ValidatePlan(p); err != nil {
				t.Fatalf("expected valid TS audio copy plan for %q, got %v", codec, err)
			}
			if !IsRemuxPlan(p) {
				t.Fatalf("expected IsRemuxPlan=true for TS audio copy codec %q", codec)
			}
		})
	}

	// Invalid combinations must be rejected with ErrInvalidPlan.
	invalidCases := []struct {
		name string
		plan func() Plan
	}{
		{
			name: "fmp4_mp3_copy_rejected",
			plan: func() Plan {
				p := baseFMP4()
				p.AudioCopyCodec = "mp3"
				return p
			},
		},
		{
			name: "ts_opus_copy_rejected",
			plan: func() Plan {
				p := baseTS()
				p.AudioCopyCodec = "opus"
				return p
			},
		},
		{
			name: "ts_flac_copy_rejected",
			plan: func() Plan {
				p := baseTS()
				p.AudioCopyCodec = "flac"
				return p
			},
		},
		{
			name: "unknown_copy_codec_rejected",
			plan: func() Plan {
				p := baseFMP4()
				p.AudioCopyCodec = "dts"
				return p
			},
		},
		{
			name: "uppercase_copy_codec_rejected",
			plan: func() Plan {
				p := baseFMP4()
				p.AudioCopyCodec = "OPUS"
				return p
			},
		},
		{
			name: "unused_copy_codec_when_encoding",
			plan: func() Plan {
				p := baseFMP4()
				p.AudioCodec = "aac"
				p.AudioCopyCodec = "opus"
				p.AudioBitrate = 128_000
				p.AudioChannels = 2
				p.AudioSampleRate = 48_000
				return p
			},
		},
		{
			name: "unused_copy_codec_when_audio_disabled",
			plan: func() Plan {
				p := baseFMP4()
				p.AudioStreamIndex = -1
				p.AudioCodec = ""
				p.AudioCopyCodec = "aac"
				return p
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidatePlan(tc.plan()); !errors.Is(err, ErrInvalidPlan) {
				t.Fatalf("expected ErrInvalidPlan for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestAudioCopyCodecPlanComparabilityAndJSONSerialization(t *testing.T) {
	p1 := Plan{
		Container:        "mp4",
		HLS:              HLSPlan{SegmentType: "fmp4"},
		VideoCodec:       "copy",
		VideoCopyCodec:   "h264",
		AudioCodec:       "copy",
		AudioCopyCodec:   "opus",
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		DurationTicks:    60 * ticksPerSecond,
		SegmentSeconds:   6,
	}
	p2 := p1
	p2.AudioCopyCodec = "eac3"

	if p1 == p2 {
		t.Fatal("plans with different AudioCopyCodec must not compare equal")
	}

	raw1, err := json.Marshal(p1)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := json.Marshal(p2)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw1) == string(raw2) {
		t.Fatal("serialized plans with different AudioCopyCodec must differ")
	}

	var decoded Plan
	if err := json.Unmarshal(raw1, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded != p1 {
		t.Fatalf("round-tripped plan mismatch: got %+v, want %+v", decoded, p1)
	}
}
