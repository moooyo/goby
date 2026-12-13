package compute

import (
	"context"
	"testing"

	"github.com/moooyo/goby/internal/mediaplane"
)

func TestDefaultAudioBitrateBPS(t *testing.T) {
	cases := []struct {
		codec    string
		channels int
		want     int64
	}{
		// AAC
		{"aac", 0, 192_000},
		{"aac", 1, 192_000},
		{"aac", 2, 192_000},
		{"aac", 3, 256_000},
		{"aac", 4, 256_000},
		{"aac", 5, 384_000},
		{"aac", 6, 384_000},
		{"aac", 8, 512_000},
		// Opus
		{"opus", 0, 128_000},
		{"opus", 1, 128_000},
		{"opus", 2, 128_000},
		{"opus", 4, 192_000},
		{"opus", 6, 256_000},
		{"libopus", 8, 384_000},
	}

	for _, tc := range cases {
		got := DefaultAudioBitrateBPS(tc.codec, tc.channels)
		if got != tc.want {
			t.Errorf("DefaultAudioBitrateBPS(%q, %d) = %d, want %d", tc.codec, tc.channels, got, tc.want)
		}
	}
}

func TestAdapterBuildSegmentRequestAudioBitrateScaling(t *testing.T) {
	adapter := NewAdapter(AdapterConfig{})
	ctx := context.Background()

	t.Run("AudioCMAF scales 6ch AAC to 384kbps and 6ch Opus to 256kbps", func(t *testing.T) {
		aacReq, err := adapter.BuildSegmentRequest(ctx, mediaplane.TranscodeRequest{
			Mode:          mediaplane.TranscodeModeAudioCMAF,
			AudioTrackIdx: 1,
			GridMS:        4000,
			Spec: &mediaplane.TranscodeSpec{
				AudioCodec:    "aac",
				AudioChannels: 6,
			},
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest(aac 6ch): %v", err)
		}
		if aacReq.AudioSpec == nil || aacReq.AudioSpec.BitrateBPS != 384_000 {
			t.Fatalf("expected 384000 bps for 6ch AAC AudioSpec, got %+v", aacReq.AudioSpec)
		}

		opusReq, err := adapter.BuildSegmentRequest(ctx, mediaplane.TranscodeRequest{
			Mode:          mediaplane.TranscodeModeAudioCMAF,
			AudioTrackIdx: 1,
			GridMS:        4000,
			Spec: &mediaplane.TranscodeSpec{
				AudioCodec:    "opus",
				AudioChannels: 6,
			},
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest(opus 6ch): %v", err)
		}
		if opusReq.AudioSpec == nil || opusReq.AudioSpec.BitrateBPS != 256_000 {
			t.Fatalf("expected 256000 bps for 6ch Opus AudioSpec, got %+v", opusReq.AudioSpec)
		}
	})

	t.Run("WindowCMAF scales multi-channel audio bitrate and leaves video-only at 0", func(t *testing.T) {
		winReq, err := adapter.BuildSegmentRequest(ctx, mediaplane.TranscodeRequest{
			Mode:          mediaplane.TranscodeModeWindowCMAF,
			Track:         "av",
			AudioTrackIdx: 1,
			GridMS:        4000,
			Spec: &mediaplane.TranscodeSpec{
				VideoCodec:       "h264",
				AudioCodec:       "aac",
				AudioChannels:    8,
				SelectedAudioIdx: 1,
				BurnSubtitleIdx:  -1,
			},
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest(window 8ch): %v", err)
		}
		if winReq.WindowSpec == nil || winReq.WindowSpec.AudioBitrateBPS != 512_000 {
			t.Fatalf("expected 512000 bps for 8ch AAC WindowSpec, got %+v", winReq.WindowSpec)
		}

		videoOnlyReq, err := adapter.BuildSegmentRequest(ctx, mediaplane.TranscodeRequest{
			Mode:          mediaplane.TranscodeModeWindowCMAF,
			Track:         "video",
			AudioTrackIdx: -1,
			GridMS:        4000,
			Spec: &mediaplane.TranscodeSpec{
				VideoCodec:       "h264",
				AudioCodec:       "aac",
				AudioChannels:    6,
				SelectedAudioIdx: -1,
				BurnSubtitleIdx:  -1,
			},
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest(video-only): %v", err)
		}
		if videoOnlyReq.WindowSpec == nil || videoOnlyReq.WindowSpec.AudioBitrateBPS != 0 {
			t.Fatalf("expected 0 audio bitrate for video-only WindowSpec, got %+v", videoOnlyReq.WindowSpec)
		}
	})
}
