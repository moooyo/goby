package apiv1

import (
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/playback"
)

func TestBuildNativeStreamManifestVariantsAndAudioTracks(t *testing.T) {
	asset := catalog.MediaAsset{
		ID:         42,
		BitrateBPS: 15_000_000,
		DurationMS: 3_600_000,
		Streams: []catalog.MediaStream{
			{Kind: "video", StreamIndex: 0, Codec: "h264", Width: 1920, Height: 1080},
			{Kind: "audio", StreamIndex: 1, Codec: "aac", Channels: 2, Language: "eng", Title: "English"},
			{Kind: "audio", StreamIndex: 2, Codec: "opus", Channels: 2, Language: "jpn", Title: "Japanese"},
			{Kind: "audio", StreamIndex: 3, Codec: "dts", Channels: 6, Language: "fra", Title: "French DTS"},
		},
	}
	client := playback.ClientCapability{
		VideoCodecs:      []string{"h264"},
		AudioCodecs:      []string{"aac", "opus"},
		MaxAudioChannels: 2,
	}

	t.Run("remux exposes original video and only compatible remux audio tracks", func(t *testing.T) {
		plan := playback.MediaPlan{
			Tier:             playback.TierCMAFRemux,
			GridDurationMS:   4000,
			SelectedAudioIdx: 1,
			TargetVideoCodec: "copy",
			TargetAudioCodec: "copy",
		}
		m := buildNativeStreamManifest(asset, plan, client, "tok123", 3_600_000)
		if m == nil {
			t.Fatal("expected non-nil manifest")
		}
		if len(m.VideoVariants) != 1 || m.VideoVariants[0].ID != "original" || m.VideoVariants[0].Height != 1080 {
			t.Fatalf("VideoVariants = %+v", m.VideoVariants)
		}
		if len(m.AudioTracks) != 2 {
			t.Fatalf("AudioTracks len = %d, want 2 (aac+opus, excluding dts): %+v", len(m.AudioTracks), m.AudioTracks)
		}
		if m.AudioTracks[0].Index != 1 || !m.AudioTracks[0].IsDefault || !strings.Contains(m.AudioTracks[0].StreamURLTemplate, "track=audio-1") {
			t.Fatalf("AudioTracks[0] = %+v", m.AudioTracks[0])
		}
		if m.AudioTracks[1].Index != 2 || m.AudioTracks[1].IsDefault || !strings.Contains(m.AudioTracks[1].StreamURLTemplate, "track=audio-2") {
			t.Fatalf("AudioTracks[1] = %+v", m.AudioTracks[1])
		}
	})

	t.Run("window transcode exposes full lower ABR ladder and all transcoded audio tracks", func(t *testing.T) {
		primaryProfile := playback.EncodeVideoProfileToken(playback.ProfileSpec{
			Label:           "1080p-8m",
			VideoCodec:      "h264",
			TargetWidth:     1920,
			TargetHeight:    1080,
			VideoBitrateBPS: 8_000_000,
			TargetBitDepth:  8,
			BurnSubtitleIdx: -1,
		})
		plan := playback.MediaPlan{
			Tier:             playback.TierWindowTranscode,
			ProfileHash:      primaryProfile,
			AudioProfileHash: playback.EncodeAudioProfileToken("aac", 2, 1),
			GridDurationMS:   4000,
			SelectedAudioIdx: 1,
			TargetVideoCodec: "h264",
			TargetAudioCodec: "aac",
			TargetWidth:      1920,
			TargetHeight:     1080,
			TargetBitrateBPS: 8_000_000,
			TargetChannels:   2,
			TargetBitDepth:   8,
		}
		m := buildNativeStreamManifest(asset, plan, client, "tok123", 3_600_000)
		if m == nil {
			t.Fatal("expected non-nil manifest")
		}
		if len(m.VideoVariants) < 3 {
			t.Fatalf("expected primary + lower ABR rungs, got %d: %+v", len(m.VideoVariants), m.VideoVariants)
		}
		for i := 1; i < len(m.VideoVariants); i++ {
			if m.VideoVariants[i].BitrateBPS >= m.VideoVariants[i-1].BitrateBPS {
				t.Fatalf("variants not descending by bitrate: %+v", m.VideoVariants)
			}
		}
		if len(m.AudioTracks) != 3 {
			t.Fatalf("expected all 3 audio tracks hot-switchable in Tier 3, got %d: %+v", len(m.AudioTracks), m.AudioTracks)
		}
		if !strings.Contains(m.AudioTracks[2].StreamURLTemplate, "audio-aac-c2-a3") {
			t.Fatalf("expected DTS track 3 encoded as audio-aac-c2-a3, got %q", m.AudioTracks[2].StreamURLTemplate)
		}
	})

	t.Run("burn-in subtitle locks video variants to primary rung only", func(t *testing.T) {
		plan := playback.MediaPlan{
			Tier:             playback.TierWindowTranscode,
			ProfileHash:      "1080p-h264-none-1920x1080-b8000-c0-d8-tm0-an-s4",
			GridDurationMS:   4000,
			SelectedAudioIdx: 1,
			SubtitleDelivery: playback.SubtitleBurnIn,
			TargetVideoCodec: "h264",
			TargetAudioCodec: "aac",
			TargetWidth:      1920,
			TargetHeight:     1080,
			TargetBitrateBPS: 8_000_000,
		}
		m := buildNativeStreamManifest(asset, plan, client, "tok123", 3_600_000)
		if len(m.VideoVariants) != 1 {
			t.Fatalf("burn-in must emit only primary variant, got %d", len(m.VideoVariants))
		}
	})
}
