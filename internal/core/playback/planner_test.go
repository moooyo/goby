package playback

import "testing"

func TestPlanAllFourTiersAndLadderSnapping(t *testing.T) {
	baseClient := ClientCapability{
		Containers:       []string{"mp4"},
		VideoCodecs:      []string{"h264", "hevc"},
		AudioCodecs:      []string{"aac", "opus"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    20_000_000,
		MaxAudioChannels: 2,
		Supports10Bit:    true,
		ClientASS:        true,
		ClientPGS:        true,
		ClientVTT:        true,
	}

	// Tier 0: Direct Play (MP4 H264 + AAC).
	p0, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:    1,
			Container:  "mp4",
			DurationMS: 600_000,
			Video:      &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{
				{Index: 1, Codec: "aac", Channels: 2, IsDefault: true},
			},
		},
		Client:         baseClient,
		AllowTranscode: true,
	})
	if err != nil || p0.Tier != TierDirectPlay {
		t.Fatalf("Tier 0: got (%+v, %v)", p0, err)
	}

	// Tier 1: Pure-Go CMAF Remux (MKV H264 + AAC, client only supports MP4 container).
	p1, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:    2,
			Container:  "mkv",
			DurationMS: 600_000,
			Video:      &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{
				{Index: 1, Codec: "aac", Channels: 2, IsDefault: true},
			},
		},
		Client:         baseClient,
		AllowTranscode: true,
	})
	if err != nil || p1.Tier != TierCMAFRemux {
		t.Fatalf("Tier 1: got (%+v, %v)", p1, err)
	}

	// Tier 2: Demuxed Hybrid (MKV HEVC video compatible, TrueHD 7.1 audio incompatible).
	p2, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:    3,
			Container:  "mkv",
			DurationMS: 600_000,
			Video:      &VideoStream{Index: 0, Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10},
			AudioStreams: []AudioStream{
				{Index: 1, Codec: "truehd", Channels: 8, IsDefault: true},
			},
		},
		Client:         baseClient,
		AllowTranscode: true,
	})
	if err != nil || p2.Tier != TierDemuxedHybrid || p2.TargetAudioCodec != "aac" || p2.TargetChannels != 2 {
		t.Fatalf("Tier 2 Demuxed Hybrid: got (%+v, %v)", p2, err)
	}

	// Tier 3: Two clients with slightly different arbitrary bitrates snap to the
	// EXACT SAME canonical ladder rung and identical ProfileHash for cross-user reuse.
	cA := baseClient
	cA.MaxBitrateBPS = 9_123_456
	cB := baseClient
	cB.MaxBitrateBPS = 8_000_000
	asset4K := AssetDescriptor{
		AssetID:    4,
		Container:  "mkv",
		DurationMS: 600_000,
		BitrateBPS: 45_000_000,
		Video:      &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true},
		AudioStreams: []AudioStream{
			{Index: 1, Codec: "truehd", Channels: 8, IsDefault: true},
		},
	}
	p3A, err := Plan(PlanRequest{Asset: asset4K, Client: cA, AllowTranscode: true})
	if err != nil || p3A.Tier != TierWindowTranscode || p3A.TargetBitrateBPS != 8_000_000 {
		t.Fatalf("Tier 3A: got (%+v, %v)", p3A, err)
	}
	p3B, err := Plan(PlanRequest{Asset: asset4K, Client: cB, AllowTranscode: true})
	if err != nil || p3B.ProfileHash != p3A.ProfileHash {
		t.Fatalf("expected identical snapped ProfileHash, A=%q B=%q err=%v", p3A.ProfileHash, p3B.ProfileHash, err)
	}
}
