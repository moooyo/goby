package playback

import "testing"

func TestRFC6381VideoAndAudioCodecs(t *testing.T) {
	videoCases := []struct {
		codec    string
		bitDepth int
		height   int
		want     string
	}{
		{"hevc", 10, 2160, "hvc1.2.4.L150.B0"},
		{"h265", 10, 1080, "hvc1.2.4.L120.B0"},
		{"hevc", 8, 2160, "hvc1.1.6.L150.90"},
		{"hevc", 8, 1080, "hvc1.1.6.L120.90"},
		{"av1", 10, 2160, "av01.0.12M.10"},
		{"av01", 10, 1080, "av01.0.08M.10"},
		{"av1", 8, 2160, "av01.0.12M.08"},
		{"av1", 8, 1080, "av01.0.04M.08"},
		{"vp9", 10, 1080, "vp09.02.41.10"},
		{"vp9", 8, 1080, "vp09.00.41.08"},
		{"h264", 8, 2160, "avc1.640033"},
		{"avc", 8, 1080, "avc1.640028"},
	}
	for _, tc := range videoCases {
		if got := RFC6381VideoCodec(tc.codec, tc.bitDepth, tc.height); got != tc.want {
			t.Errorf("RFC6381VideoCodec(%q, %d, %d) = %q, want %q", tc.codec, tc.bitDepth, tc.height, got, tc.want)
		}
	}

	audioCases := []struct {
		codec string
		want  string
	}{
		{"opus", "opus"},
		{"libopus", "opus"},
		{"ac3", "ac-3"},
		{"ac-3", "ac-3"},
		{"eac3", "ec-3"},
		{"ec-3", "ec-3"},
		{"flac", "fLaC"},
		{"aac", "mp4a.40.2"},
		{"unknown", "mp4a.40.2"},
	}
	for _, tc := range audioCases {
		if got := RFC6381AudioCodec(tc.codec); got != tc.want {
			t.Errorf("RFC6381AudioCodec(%q) = %q, want %q", tc.codec, got, tc.want)
		}
	}
}

func TestBuildVideoVariantLadder(t *testing.T) {
	desc4K := AssetDescriptor{
		AssetID:    99,
		BitrateBPS: 40_000_000,
		Video: &VideoStream{
			Index:    0,
			Codec:    "hevc",
			BitDepth: 10,
			Width:    3840,
			Height:   2160,
		},
	}

	t.Run("remux copies source codec and bit depth", func(t *testing.T) {
		plan := MediaPlan{
			Tier:             TierCMAFRemux,
			TargetVideoCodec: "copy",
		}
		variants := BuildVideoVariantLadder(desc4K, plan)
		if len(variants) != 1 {
			t.Fatalf("variants len = %d, want 1", len(variants))
		}
		v := variants[0]
		if v.ID != "original" || v.Codec != "hvc1.2.4.L150.B0" || v.Width != 3840 || v.Height != 2160 {
			t.Fatalf("unexpected remux variant: %+v", v)
		}
	})

	t.Run("window transcode builds descending ABR ladder with per-rung codecs", func(t *testing.T) {
		primaryProfile := EncodeVideoProfileToken(ProfileSpec{
			Label:           "2160p-20m",
			VideoCodec:      "hevc",
			TargetWidth:     3840,
			TargetHeight:    2160,
			VideoBitrateBPS: 20_000_000,
			TargetBitDepth:  10,
			BurnSubtitleIdx: -1,
		})
		plan := MediaPlan{
			Tier:             TierWindowTranscode,
			ProfileHash:      primaryProfile,
			TargetVideoCodec: "hevc",
			TargetWidth:      3840,
			TargetHeight:     2160,
			TargetBitrateBPS: 20_000_000,
			TargetBitDepth:   10,
		}
		variants := BuildVideoVariantLadder(desc4K, plan)
		if len(variants) < 3 {
			t.Fatalf("expected >= 3 variants, got %d: %+v", len(variants), variants)
		}
		if variants[0].Codec != "hvc1.2.4.L150.B0" || variants[0].ProfileHash != primaryProfile {
			t.Fatalf("unexpected primary variant: %+v", variants[0])
		}
		for i := 1; i < len(variants); i++ {
			if variants[i].BitrateBPS >= variants[i-1].BitrateBPS {
				t.Fatalf("variants not strictly descending by bitrate: %+v", variants)
			}
			want := map[int]string{1080: "hvc1.2.4.L120.B0", 720: "hvc1.2.4.L93.B0", 480: "hvc1.2.4.L90.B0"}[variants[i].Height]
			if variants[i].Codec != want {
				t.Fatalf("variant[%d] codec = %q, want %q", i, variants[i].Codec, want)
			}
		}
	})

	t.Run("burn-in locks ladder to primary variant only", func(t *testing.T) {
		plan := MediaPlan{
			Tier:             TierWindowTranscode,
			ProfileHash:      "1080p-h264-none-1920x1080-b8000-c0-d8-tm0-an-s4",
			SubtitleDelivery: SubtitleBurnIn,
			TargetVideoCodec: "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			TargetBitrateBPS: 8_000_000,
		}
		variants := BuildVideoVariantLadder(desc4K, plan)
		if len(variants) != 1 {
			t.Fatalf("burn-in variants len = %d, want 1", len(variants))
		}
	})

	t.Run("audio-only asset emits no video variants", func(t *testing.T) {
		audioOnly := AssetDescriptor{
			AssetID: 77,
			AudioStreams: []AudioStream{
				{Index: 0, Codec: "flac", Channels: 2},
			},
		}
		plan := MediaPlan{
			Tier:             TierWindowTranscode,
			TargetVideoCodec: "h264",
		}
		if variants := BuildVideoVariantLadder(audioOnly, plan); len(variants) != 0 {
			t.Fatalf("expected no video variants for audio-only asset, got %+v", variants)
		}
	})
}

func TestFilterCMAFAudioTracks(t *testing.T) {
	desc := AssetDescriptor{
		AssetID: 42,
		AudioStreams: []AudioStream{
			{Index: 1, Codec: "aac", Channels: 2, Language: "eng", Title: "English"},
			{Index: 2, Codec: "opus", Channels: 2, Language: "jpn", Title: "Japanese"},
			{Index: 3, Codec: "dts", Channels: 6, Language: "fra", Title: "French DTS"},
			{Index: 4, Codec: "eac3", Channels: 6, Language: "spa", Title: "Spanish 5.1"},
		},
	}
	client := ClientCapability{
		AudioCodecs:      []string{"aac", "opus", "eac3"},
		MaxAudioChannels: 2,
	}

	t.Run("remux excludes non-CMAF and over-channel tracks", func(t *testing.T) {
		tracks := FilterCMAFAudioTracks(desc, MediaPlan{
			Tier:             TierCMAFRemux,
			SelectedAudioIdx: 1,
			TargetAudioCodec: "copy",
		}, client)
		if len(tracks) != 2 {
			t.Fatalf("remux tracks len = %d, want 2: %+v", len(tracks), tracks)
		}
		if tracks[0].Index != 1 || !tracks[0].IsDefault || tracks[0].Codec != "mp4a.40.2" {
			t.Fatalf("track[0] = %+v", tracks[0])
		}
		if tracks[1].Index != 2 || tracks[1].IsDefault || tracks[1].Codec != "opus" {
			t.Fatalf("track[1] = %+v", tracks[1])
		}
	})

	t.Run("hybrid exposes transcoded selected track plus compatible remux siblings", func(t *testing.T) {
		tracks := FilterCMAFAudioTracks(desc, MediaPlan{
			Tier:             TierDemuxedHybrid,
			ProfileHash:      "hybrid-none-aac-0x0-b0-c2-d8-tm0-a3-sn",
			SelectedAudioIdx: 3,
			TargetAudioCodec: "aac",
		}, client)
		if len(tracks) != 3 {
			t.Fatalf("hybrid tracks len = %d, want 3: %+v", len(tracks), tracks)
		}
		if tracks[2].Index != 3 || tracks[2].Tier != TierDemuxedHybrid || tracks[2].Codec != "mp4a.40.2" {
			t.Fatalf("selected hybrid track = %+v", tracks[2])
		}
	})

	t.Run("window transcode exposes all audio tracks downmixed to TargetChannels", func(t *testing.T) {
		tracks := FilterCMAFAudioTracks(desc, MediaPlan{
			Tier:             TierWindowTranscode,
			SelectedAudioIdx: 1,
			TargetAudioCodec: "aac",
			TargetChannels:   2,
		}, client)
		if len(tracks) != 4 {
			t.Fatalf("transcode tracks len = %d, want 4", len(tracks))
		}
		if tracks[2].Channels != 2 || tracks[2].ProfileHash != "audio-aac-c2-a3" {
			t.Fatalf("transcoded DTS track = %+v", tracks[2])
		}
	})

	t.Run("SelectedAudioRFC6381Codec inherits source flac on copy", func(t *testing.T) {
		flacDesc := AssetDescriptor{
			AudioStreams: []AudioStream{{Index: 0, Codec: "flac", Channels: 2}},
		}
		got := SelectedAudioRFC6381Codec(flacDesc, MediaPlan{
			SelectedAudioIdx: 0,
			TargetAudioCodec: "copy",
		})
		if got != "fLaC" {
			t.Fatalf("SelectedAudioRFC6381Codec = %q, want fLaC", got)
		}
	})

	t.Run("window transcode copies compatible audio tracks on full-file CMAF-indexable container", func(t *testing.T) {
		mkvDesc := desc
		mkvDesc.Container = "mkv"
		tracks := FilterCMAFAudioTracks(mkvDesc, MediaPlan{
			Tier:             TierWindowTranscode,
			AudioAction:      TrackActionCopy,
			AudioProfileHash: "audio-aac-c2-a1",
			SelectedAudioIdx: 1,
			TargetAudioCodec: "aac",
			TargetChannels:   2,
		}, client)
		if len(tracks) != 4 {
			t.Fatalf("expected 4 tracks, got %d: %+v", len(tracks), tracks)
		}
		if tracks[0].Tier != TierCMAFRemux || tracks[0].Codec != "mp4a.40.2" || tracks[0].ProfileHash != "" {
			t.Fatalf("expected compatible AAC track 1 to copy via TierCMAFRemux, got %+v", tracks[0])
		}
		if tracks[1].Tier != TierCMAFRemux || tracks[1].Codec != "opus" || tracks[1].ProfileHash != "" {
			t.Fatalf("expected compatible Opus track 2 to copy via TierCMAFRemux, got %+v", tracks[1])
		}
		if tracks[2].Tier != TierWindowTranscode || tracks[2].ProfileHash != "audio-aac-c2-a3" {
			t.Fatalf("expected incompatible DTS track 3 to transcode, got %+v", tracks[2])
		}
		if tracks[3].Tier != TierWindowTranscode || tracks[3].Channels != 2 || tracks[3].ProfileHash != "audio-aac-c2-a4" {
			t.Fatalf("expected over-channel EAC3 5.1 track 4 to transcode to 2ch AAC, got %+v", tracks[3])
		}
	})

	t.Run("window transcode disables audio copy for sub-windows, ForceTranscode, and AllowDirectStream=false", func(t *testing.T) {
		mkvDesc := desc
		mkvDesc.Container = "mp4"

		for _, tc := range []struct {
			name   string
			plan   MediaPlan
			client ClientCapability
		}{
			{
				name: "HasSubWindow",
				plan: MediaPlan{
					Tier:             TierWindowTranscode,
					HasSubWindow:     true,
					SelectedAudioIdx: 1,
					TargetAudioCodec: "aac",
					TargetChannels:   2,
				},
				client: client,
			},
			{
				name: "ForceTranscode",
				plan: MediaPlan{
					Tier:             TierWindowTranscode,
					ForceTranscode:   true,
					SelectedAudioIdx: 1,
					TargetAudioCodec: "aac",
					TargetChannels:   2,
				},
				client: client,
			},
			{
				name: "AllowDirectStream=false",
				plan: MediaPlan{
					Tier:             TierWindowTranscode,
					SelectedAudioIdx: 1,
					TargetAudioCodec: "aac",
					TargetChannels:   2,
				},
				client: ClientCapability{
					AudioCodecs:       client.AudioCodecs,
					MaxAudioChannels:  client.MaxAudioChannels,
					AllowDirectStream: boolPtr(false),
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tracks := FilterCMAFAudioTracks(mkvDesc, tc.plan, tc.client)
				if len(tracks) != 4 {
					t.Fatalf("tracks len = %d, want 4", len(tracks))
				}
				for _, tr := range tracks {
					if tr.Tier != TierWindowTranscode {
						t.Fatalf("%s: expected all tracks to transcode, got %+v", tc.name, tr)
					}
				}
			})
		}
	})

	t.Run("FilterCMAFAudioTracks respects separate TranscodeAudioCodecs and TranscodeMaxAudioChannels", func(t *testing.T) {
		mkvDesc := desc
		mkvDesc.Container = "mkv"
		sepClient := ClientCapability{
			AudioCodecs:               []string{"aac", "opus", "eac3"},
			MaxAudioChannels:          6,
			TranscodeAudioCodecs:      []string{"aac"},
			TranscodeMaxAudioChannels: 2,
		}
		tracks := FilterCMAFAudioTracks(mkvDesc, MediaPlan{
			Tier:             TierWindowTranscode,
			AudioAction:      TrackActionCopy,
			AudioProfileHash: "audio-aac-c2-a1",
			SelectedAudioIdx: 1,
			TargetAudioCodec: "aac",
			TargetChannels:   2,
		}, sepClient)
		if len(tracks) != 4 {
			t.Fatalf("tracks len = %d, want 4: %+v", len(tracks), tracks)
		}
		// Track 1 (aac 2ch) copies; Track 2 (opus, not in TranscodeAudioCodecs) transcodes to aac!
		if tracks[0].Tier != TierCMAFRemux {
			t.Fatalf("aac track 1 should copy, got %+v", tracks[0])
		}
		if tracks[1].Tier != TierWindowTranscode || tracks[1].Codec != "mp4a.40.2" {
			t.Fatalf("opus track 2 must transcode when TranscodeAudioCodecs=[aac], got %+v", tracks[1])
		}
	})
}

func TestTranscodeVideoRFC6381Codec(t *testing.T) {
	cases := []struct {
		vcodec   string
		w, h     int
		bitDepth int
		want     string
	}{
		// H.264 across all 5 resolution tiers
		{"h264", 854, 480, 8, "avc1.64001E"},
		{"h264", 1280, 720, 8, "avc1.64001F"},
		{"h264", 1920, 1080, 8, "avc1.640028"},
		{"h264", 3840, 2160, 8, "avc1.640033"},
		{"h264", 7680, 4320, 8, "avc1.640034"},
		// HEVC 8-bit and 10-bit across tiers
		{"hevc", 854, 480, 8, "hvc1.1.6.L90.B0"},
		{"hevc", 1280, 720, 8, "hvc1.1.6.L93.B0"},
		{"h265", 1920, 1080, 10, "hvc1.2.4.L120.B0"},
		{"hevc", 3840, 2160, 10, "hvc1.2.4.L150.B0"},
		{"hevc", 7680, 4320, 10, "hvc1.2.4.L153.B0"},
		// AV1 8-bit and 10-bit across tiers
		{"av1", 854, 480, 8, "av01.0.04M.08"},
		{"av1", 1280, 720, 8, "av01.0.05M.08"},
		{"av1", 1920, 1080, 8, "av01.0.08M.08"},
		{"av1", 3840, 2160, 10, "av01.0.12M.10"},
		{"av1", 7680, 4320, 10, "av01.0.13M.10"},
	}
	for _, tc := range cases {
		got := TranscodeVideoRFC6381Codec(tc.vcodec, tc.bitDepth, tc.w, tc.h)
		if got != tc.want {
			t.Errorf("TranscodeVideoRFC6381Codec(%q,%d,%dx%d) = %q, want %q",
				tc.vcodec, tc.bitDepth, tc.w, tc.h, got, tc.want)
		}
	}
}
