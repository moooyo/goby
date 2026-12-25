package playback

import (
	"errors"
	"strings"
	"testing"
)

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
	if p3A.ProfileHash != "1080p-hevc-none-1920x1080-b8000-c0-d10-tm1-an-sn" {
		t.Fatalf("unexpected Tier 3 ProfileHash: %q", p3A.ProfileHash)
	}
	if p3A.AudioProfileHash != "audio-aac-c2-a1" {
		t.Fatalf("unexpected Tier 3 AudioProfileHash: %q", p3A.AudioProfileHash)
	}
	if !p3A.ToneMapSDR || p3A.TargetBitDepth != 10 {
		t.Fatalf("expected ToneMapSDR=true TargetBitDepth=10, got ToneMapSDR=%v TargetBitDepth=%d", p3A.ToneMapSDR, p3A.TargetBitDepth)
	}
}

func TestStructuredDirectPlayProfilesPreventCartesianFalsePositives(t *testing.T) {
	client := ClientCapability{
		Containers:    []string{"mp4", "webm"},
		VideoCodecs:   []string{"h264", "vp9"},
		AudioCodecs:   []string{"aac", "opus"},
		MaxWidth:      1920,
		MaxHeight:     1080,
		MaxBitrateBPS: 20_000_000,
		DirectPlayProfiles: []ContainerProfile{
			{Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
			{Containers: []string{"webm"}, VideoCodecs: []string{"vp9"}, AudioCodecs: []string{"opus"}},
		},
	}

	// Valid MP4 + H264 + AAC -> Direct Play.
	pMP4, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:      1,
			Container:    "mp4",
			Video:        &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
		},
		Client:         client,
		AllowTranscode: true,
	})
	if err != nil || pMP4.Tier != TierDirectPlay {
		t.Fatalf("mp4+h264+aac: got (%+v, %v), want TierDirectPlay", pMP4, err)
	}

	// Valid WebM + VP9 + Opus -> Direct Play.
	pWebM, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:      2,
			Container:    "webm",
			Video:        &VideoStream{Index: 0, Codec: "vp9", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{{Index: 1, Codec: "opus", Channels: 2, IsDefault: true}},
		},
		Client:         client,
		AllowTranscode: true,
	})
	if err != nil || pWebM.Tier != TierDirectPlay {
		t.Fatalf("webm+vp9+opus: got (%+v, %v), want TierDirectPlay", pWebM, err)
	}

	// Cross-product MP4 + VP9 + AAC is NOT in any single ContainerProfile -> must NOT Direct Play.
	pBadCombo, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:      3,
			Container:    "mp4",
			Video:        &VideoStream{Index: 0, Codec: "vp9", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
		},
		Client:         client,
		AllowTranscode: true,
	})
	if err != nil || pBadCombo.Tier == TierDirectPlay {
		t.Fatalf("mp4+vp9+aac must not DirectPlay: got (%+v, %v)", pBadCombo, err)
	}

	// Cross-product MP4 + H264 + Opus is NOT in any single ContainerProfile -> falls through to CMAF remux.
	pCrossAudio, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:      4,
			Container:    "mp4",
			Video:        &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{{Index: 1, Codec: "opus", Channels: 2, IsDefault: true}},
		},
		Client:         client,
		AllowTranscode: true,
	})
	if err != nil || pCrossAudio.Tier != TierCMAFRemux {
		t.Fatalf("mp4+h264+opus: got (%+v, %v), want TierCMAFRemux", pCrossAudio, err)
	}
}

func TestPerCodecVideoAndAudioConstraints(t *testing.T) {
	client := ClientCapability{
		Containers:       []string{"mp4", "mkv"},
		VideoCodecs:      []string{"h264", "hevc"},
		AudioCodecs:      []string{"aac", "eac3"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    50_000_000,
		MaxAudioChannels: 2,
		Supports10Bit:    true,
		SupportsHDR:      false,
		VideoConstraints: map[string]CodecConstraint{
			"h264": {MaxWidth: 1920, MaxHeight: 1080, MaxBitDepth: 8, SupportsHDR: false, SupportsDV: false},
			"hevc": {MaxWidth: 3840, MaxHeight: 2160, MaxBitDepth: 10, SupportsHDR: true, SupportsDV: false},
		},
		AudioConstraints: map[string]CodecConstraint{
			"aac":  {MaxAudioChannels: 2},
			"eac3": {MaxAudioChannels: 6},
		},
	}

	// 4K 10-bit HDR HEVC + 5.1 EAC3 must Direct Play despite global 1080p / SDR / 2ch fields.
	pHEVC4K, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:      10,
			Container:    "mkv",
			Video:        &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true},
			AudioStreams: []AudioStream{{Index: 1, Codec: "eac3", Channels: 6, IsDefault: true}},
		},
		Client:         client,
		AllowTranscode: true,
	})
	if err != nil || pHEVC4K.Tier != TierDirectPlay || pHEVC4K.TargetBitDepth != 10 || pHEVC4K.ToneMapSDR {
		t.Fatalf("4K HDR HEVC + 5.1 EAC3 should Direct Play: got (%+v, %v)", pHEVC4K, err)
	}

	// 1080p 10-bit H.264 Hi10P must NOT Direct Play even though global Supports10Bit=true!
	pHi10P, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:      11,
			Container:    "mkv",
			Video:        &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 10},
			AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
		},
		Client:         client,
		AllowTranscode: true,
	})
	if err != nil || pHi10P.Tier != TierWindowTranscode {
		t.Fatalf("10-bit H.264 Hi10P must transcode: got (%+v, %v)", pHi10P, err)
	}

	// 4K Dolby Vision HEVC must transcode with ToneMapSDR=true because HEVC SupportsDV=false.
	pDV, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:      12,
			Container:    "mkv",
			Video:        &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true, DolbyVision: true},
			AudioStreams: []AudioStream{{Index: 1, Codec: "eac3", Channels: 6, IsDefault: true}},
		},
		Client:         client,
		AllowTranscode: true,
	})
	if err != nil || pDV.Tier != TierWindowTranscode || !pDV.ToneMapSDR {
		t.Fatalf("Dolby Vision on non-DV HEVC client must transcode with ToneMapSDR=true: got (%+v, %v)", pDV, err)
	}

	// 1080p 8-bit H.264 + 5.1 AAC (exceeds AudioConstraints["aac"].MaxAudioChannels=2) -> Tier 2 Demuxed Hybrid.
	pAAC51, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:      13,
			Container:    "mkv",
			Video:        &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 6, IsDefault: true}},
		},
		Client:         client,
		AllowTranscode: true,
	})
	if err != nil || pAAC51.Tier != TierDemuxedHybrid || pAAC51.TargetChannels != 2 {
		t.Fatalf("5.1 AAC with aac MaxAudioChannels=2 should be TierDemuxedHybrid 2ch: got (%+v, %v)", pAAC51, err)
	}
}

func TestWidescreenSnapToLadderAndFitDimensions(t *testing.T) {
	t.Run("SnapToLadder preserves native tier for widescreen sources", func(t *testing.T) {
		// 1920x800 (2.40:1 1080p movie) on 1080p client must stay at 1080p-8m, not drop to 720p-3m.
		r1 := SnapToLadder(1920, 800, 1920, 1080, 20_000_000)
		if r1.Name != "1080p-8m" {
			t.Fatalf("1920x800 @ 1080p client = %q, want 1080p-8m", r1.Name)
		}

		// 3840x1600 (2.40:1 4K movie) on 4K client must stay at 2160p-20m.
		r2 := SnapToLadder(3840, 1600, 3840, 2160, 25_000_000)
		if r2.Name != "2160p-20m" {
			t.Fatalf("3840x1600 @ 4K client = %q, want 2160p-20m", r2.Name)
		}

		// 3840x1600 on 1080p client strictly enforces client ceiling -> 1080p-8m.
		r3 := SnapToLadder(3840, 1600, 1920, 1080, 20_000_000)
		if r3.Name != "1080p-8m" {
			t.Fatalf("3840x1600 @ 1080p client = %q, want 1080p-8m", r3.Name)
		}

		// 1920x800 on 720p client strictly enforces client height ceiling -> 720p-3m.
		r4 := SnapToLadder(1920, 800, 0, 720, 20_000_000)
		if r4.Name != "720p-3m" {
			t.Fatalf("1920x800 @ 720p maxHeight = %q, want 720p-3m", r4.Name)
		}

		// 1280x720 source on 4K client must NOT upscale -> 720p-3m.
		r5 := SnapToLadder(1280, 720, 3840, 2160, 25_000_000)
		if r5.Name != "720p-3m" {
			t.Fatalf("1280x720 @ 4K client = %q, want 720p-3m", r5.Name)
		}
	})

	t.Run("FitDimensions preserves aspect ratio with even alignment", func(t *testing.T) {
		cases := []struct {
			srcW, srcH, maxW, maxH int
			wantW, wantH           int
		}{
			{3840, 1600, 1920, 1080, 1920, 800},
			{1920, 800, 1920, 1080, 1920, 800},
			{3840, 1600, 3840, 2160, 3840, 1600},
			{3840, 1600, 1280, 720, 1280, 534},
			{1440, 1080, 1920, 1080, 1440, 1080},
			{1440, 1080, 1280, 720, 960, 720},
			{1080, 1920, 1920, 1080, 608, 1080},
		}
		for _, tc := range cases {
			gotW, gotH := FitDimensions(tc.srcW, tc.srcH, tc.maxW, tc.maxH)
			if gotW != tc.wantW || gotH != tc.wantH {
				t.Errorf("FitDimensions(%d,%d -> %d,%d) = (%d,%d), want (%d,%d)",
					tc.srcW, tc.srcH, tc.maxW, tc.maxH, gotW, gotH, tc.wantW, tc.wantH)
			}
			if gotW%2 != 0 || gotH%2 != 0 {
				t.Errorf("FitDimensions(%d,%d -> %d,%d) produced odd dims (%d,%d)",
					tc.srcW, tc.srcH, tc.maxW, tc.maxH, gotW, gotH)
			}
		}
	})

	t.Run("Plan transcodes 3840x1600 to 1920x800 at 1080p", func(t *testing.T) {
		p, err := Plan(PlanRequest{
			Asset: AssetDescriptor{
				AssetID:   20,
				Container: "mkv",
				Video:     &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10, HDR: true},
				AudioStreams: []AudioStream{
					{Index: 1, Codec: "aac", Channels: 2, IsDefault: true},
				},
			},
			Client: ClientCapability{
				Containers:    []string{"mp4"},
				VideoCodecs:   []string{"h264"},
				AudioCodecs:   []string{"aac"},
				MaxWidth:      1920,
				MaxHeight:     1080,
				MaxBitrateBPS: 10_000_000,
			},
			AllowTranscode: true,
		})
		if err != nil {
			t.Fatalf("Plan failed: %v", err)
		}
		if p.Tier != TierWindowTranscode || p.TargetWidth != 1920 || p.TargetHeight != 800 || p.TargetBitrateBPS != 8_000_000 {
			t.Fatalf("unexpected plan for 3840x1600->1080p: %+v", p)
		}
		if p.ProfileHash != "1080p-h264-none-1920x800-b8000-c0-d8-tm1-an-sn" {
			t.Fatalf("unexpected ProfileHash: %q", p.ProfileHash)
		}
		if p.TargetBitDepth != 8 || !p.ToneMapSDR {
			t.Fatalf("expected TargetBitDepth=8 ToneMapSDR=true, got %+v", p)
		}
	})
}

func TestProfileHashCollisionFreeAcrossAudioSubsBitDepthAndToneMap(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	asset := AssetDescriptor{
		AssetID:    30,
		Container:  "mkv",
		DurationMS: 600_000,
		BitrateBPS: 40_000_000,
		Video:      &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true},
		AudioStreams: []AudioStream{
			{Index: 1, Codec: "truehd", Channels: 8, Language: "eng", IsDefault: true},
			{Index: 2, Codec: "truehd", Channels: 8, Language: "jpn"},
		},
		Subtitles: []SubtitleStream{
			{Index: 3, Codec: "pgs", Language: "eng"},
			{Index: 4, Codec: "pgs", Language: "jpn"},
			{Index: 5, Codec: "srt", Language: "eng"},
		},
	}

	baseClient := ClientCapability{
		Containers:       []string{"mp4"},
		VideoCodecs:      []string{"h264", "hevc"},
		AudioCodecs:      []string{"aac"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    8_000_000,
		MaxAudioChannels: 2,
		Supports10Bit:    true,
		SupportsHDR:      false,
		ClientPGS:        false, // forces PGS burn-in
		ClientVTT:        true,  // external SRT
	}

	// 1. Different burned-in subtitle tracks must produce distinct ProfileHashes.
	pNoSub, err := Plan(PlanRequest{Asset: asset, Client: baseClient, AllowTranscode: true})
	if err != nil {
		t.Fatalf("pNoSub: %v", err)
	}
	pBurn3, err := Plan(PlanRequest{Asset: asset, Client: baseClient, PreferredSubIdx: intPtr(3), AllowTranscode: true})
	if err != nil {
		t.Fatalf("pBurn3: %v", err)
	}
	pBurn4, err := Plan(PlanRequest{Asset: asset, Client: baseClient, PreferredSubIdx: intPtr(4), AllowTranscode: true})
	if err != nil {
		t.Fatalf("pBurn4: %v", err)
	}
	if pNoSub.ProfileHash == pBurn3.ProfileHash || pBurn3.ProfileHash == pBurn4.ProfileHash || pNoSub.ProfileHash == pBurn4.ProfileHash {
		t.Fatalf("burned-in subtitle tracks collided: noSub=%q burn3=%q burn4=%q",
			pNoSub.ProfileHash, pBurn3.ProfileHash, pBurn4.ProfileHash)
	}

	// External subtitle (not burned in) MUST share the same ProfileHash as no subtitles.
	pExt5, err := Plan(PlanRequest{Asset: asset, Client: baseClient, PreferredSubIdx: intPtr(5), AllowTranscode: true})
	if err != nil {
		t.Fatalf("pExt5: %v", err)
	}
	if pExt5.SubtitleDelivery != SubtitleExternal || pExt5.ProfileHash != pNoSub.ProfileHash {
		t.Fatalf("external subtitle should share ProfileHash with noSub: ext=(%s,%q) noSub=%q",
			pExt5.SubtitleDelivery, pExt5.ProfileHash, pNoSub.ProfileHash)
	}

	// 2. Different selected audio tracks must produce distinct ProfileHashes (Tier 3 and Tier 2).
	pAudio2, err := Plan(PlanRequest{Asset: asset, Client: baseClient, PreferredAudioIdx: intPtr(2), AllowTranscode: true})
	if err != nil {
		t.Fatalf("pAudio2: %v", err)
	}
	// 2. Different audio tracks on Tier 3 MUST share the EXACT SAME video ProfileHash
	// (full-tier video/audio decoupling) while producing distinct AudioProfileHash tokens.
	if pAudio2.ProfileHash != pNoSub.ProfileHash {
		t.Fatalf("Tier 3 video ProfileHash must be decoupled from audio selection: a1=%q a2=%q", pNoSub.ProfileHash, pAudio2.ProfileHash)
	}
	if pAudio2.AudioProfileHash == pNoSub.AudioProfileHash {
		t.Fatalf("Tier 3 AudioProfileHash must distinguish audio tracks: a1=%q a2=%q", pNoSub.AudioProfileHash, pAudio2.AudioProfileHash)
	}

	hybridClient := baseClient
	hybridClient.MaxWidth = 3840
	hybridClient.MaxHeight = 2160
	hybridClient.MaxBitrateBPS = 60_000_000
	hybridClient.SupportsHDR = true
	pHyb1, err := Plan(PlanRequest{Asset: asset, Client: hybridClient, PreferredAudioIdx: intPtr(1), AllowTranscode: true})
	if err != nil || pHyb1.Tier != TierDemuxedHybrid {
		t.Fatalf("pHyb1: got (%+v, %v)", pHyb1, err)
	}
	pHyb2, err := Plan(PlanRequest{Asset: asset, Client: hybridClient, PreferredAudioIdx: intPtr(2), AllowTranscode: true})
	if err != nil || pHyb2.Tier != TierDemuxedHybrid {
		t.Fatalf("pHyb2: got (%+v, %v)", pHyb2, err)
	}
	if pHyb1.ProfileHash == pHyb2.ProfileHash {
		t.Fatalf("different Tier 2 hybrid audio tracks collided: a1=%q a2=%q", pHyb1.ProfileHash, pHyb2.ProfileHash)
	}
	if pHyb1.ProfileHash != "hybrid-hevc-aac-3840x2160-b0-c2-d10-tm0-a1-sn" {
		t.Fatalf("unexpected Tier 2 hybrid ProfileHash: %q", pHyb1.ProfileHash)
	}

	// 3. 8-bit vs 10-bit target must produce distinct ProfileHashes and readable bit-depth tag.
	client8Bit := baseClient
	client8Bit.Supports10Bit = false
	p8Bit, err := Plan(PlanRequest{Asset: asset, Client: client8Bit, AllowTranscode: true})
	if err != nil {
		t.Fatalf("p8Bit: %v", err)
	}
	if p8Bit.TargetBitDepth != 8 || !strings.Contains(p8Bit.ProfileHash, "-d8-") {
		t.Fatalf("expected 8-bit plan with -d8-, got (%d, %q)", p8Bit.TargetBitDepth, p8Bit.ProfileHash)
	}
	if p8Bit.ProfileHash == pNoSub.ProfileHash {
		t.Fatalf("8-bit and 10-bit targets collided: 8bit=%q 10bit=%q", p8Bit.ProfileHash, pNoSub.ProfileHash)
	}

	// 4. HDR->SDR tone-mapping vs HDR passthrough transcode must produce distinct ProfileHashes.
	clientHDR := baseClient
	clientHDR.SupportsHDR = true
	pHDRKeep, err := Plan(PlanRequest{Asset: asset, Client: clientHDR, AllowTranscode: true})
	if err != nil {
		t.Fatalf("pHDRKeep: %v", err)
	}
	if pHDRKeep.ToneMapSDR || !pNoSub.ToneMapSDR {
		t.Fatalf("expected pHDRKeep.ToneMapSDR=false and pNoSub.ToneMapSDR=true, got %v / %v",
			pHDRKeep.ToneMapSDR, pNoSub.ToneMapSDR)
	}
	if pHDRKeep.ProfileHash == pNoSub.ProfileHash {
		t.Fatalf("HDR keep and HDR->SDR tone-map collided: hdr=%q sdr=%q", pHDRKeep.ProfileHash, pNoSub.ProfileHash)
	}
}

func TestPlanClientVobSubExternalVsBurnIn(t *testing.T) {
	asset := AssetDescriptor{
		AssetID:       91,
		MediaRevision: 1,
		Container:     "mkv",
		DurationMS:    5400_000,
		BitrateBPS:    5_000_000,
		Video:         &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
		AudioStreams:  []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
		Subtitles:     []SubtitleStream{{Index: 2, Codec: "vobsub", Language: "en"}},
	}

	subIdx := 2
	clientExt := ClientCapability{
		Containers:       []string{"mp4"},
		VideoCodecs:      []string{"h264"},
		AudioCodecs:      []string{"aac"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    20_000_000,
		MaxAudioChannels: 2,
		ClientVobSub:     true,
	}
	pExt, err := Plan(PlanRequest{Asset: asset, Client: clientExt, PreferredSubIdx: &subIdx, AllowTranscode: true})
	if err != nil {
		t.Fatalf("Plan(ClientVobSub=true): %v", err)
	}
	if pExt.SubtitleDelivery != SubtitleExternal || pExt.Tier != TierCMAFRemux {
		t.Fatalf("expected external VobSub on TierCMAFRemux, got delivery=%s tier=%s", pExt.SubtitleDelivery, pExt.Tier)
	}

	clientBurn := clientExt
	clientBurn.ClientVobSub = false
	pBurn, err := Plan(PlanRequest{Asset: asset, Client: clientBurn, PreferredSubIdx: &subIdx, AllowTranscode: true})
	if err != nil {
		t.Fatalf("Plan(ClientVobSub=false): %v", err)
	}
	if pBurn.SubtitleDelivery != SubtitleBurnIn || pBurn.Tier != TierWindowTranscode {
		t.Fatalf("expected server burn-in when ClientVobSub=false, got delivery=%s tier=%s", pBurn.SubtitleDelivery, pBurn.Tier)
	}
}

func TestServerVideoCodecsIntersection(t *testing.T) {
	asset := AssetDescriptor{
		AssetID:      42,
		Container:    "mp4",
		DurationMS:   16_000,
		BitrateBPS:   4_000_000,
		Video:        &VideoStream{Index: 0, Codec: "av1", Width: 1280, Height: 720, BitDepth: 8},
		AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
	}
	client := ClientCapability{
		Containers:    []string{"mp4", "cmaf"},
		VideoCodecs:   []string{"h264", "av1"},
		AudioCodecs:   []string{"aac", "opus"},
		MaxWidth:      854,
		MaxHeight:     480,
		MaxBitrateBPS: 1_500_000,
	}

	// Without ServerVideoCodecs restriction, planner prefers h264 over av1.
	pDefault, err := Plan(PlanRequest{Asset: asset, Client: client, AllowTranscode: true})
	if err != nil {
		t.Fatalf("default Plan failed: %v", err)
	}
	if pDefault.TargetVideoCodec != "h264" {
		t.Fatalf("default TargetVideoCodec = %q, want h264", pDefault.TargetVideoCodec)
	}

	// On a host with only AV1 encoder compiled in, planner intersects and selects av1.
	pAV1Only, err := Plan(PlanRequest{
		Asset:             asset,
		Client:            client,
		AllowTranscode:    true,
		ServerVideoCodecs: []string{"av1"},
	})
	if err != nil {
		t.Fatalf("AV1-only Plan failed: %v", err)
	}
	if pAV1Only.Tier != TierWindowTranscode || pAV1Only.TargetVideoCodec != "av1" {
		t.Fatalf("AV1-only plan = %+v, want TierWindowTranscode + av1", pAV1Only)
	}
}

func TestProfileTokenRoundTripAndValidation(t *testing.T) {
	cases := []struct {
		name string
		spec ProfileSpec
		want string
	}{
		{
			name: "widescreen_1080p_tonemap_no_sub",
			spec: ProfileSpec{
				Label:            "1080p-8m",
				VideoCodec:       "h264",
				AudioCodec:       "aac",
				TargetWidth:      1920,
				TargetHeight:     800,
				VideoBitrateBPS:  8_000_000,
				AudioChannels:    2,
				TargetBitDepth:   8,
				ToneMapSDR:       true,
				SelectedAudioIdx: 1,
				BurnSubtitleIdx:  -1,
			},
			want: "1080p-h264-aac-1920x800-b8000-c2-d8-tm1-a1-sn",
		},
		{
			name: "4k_hevc_10bit_hdr_preserve_burn_sub",
			spec: ProfileSpec{
				Label:            "2160p-20m",
				VideoCodec:       "hevc",
				AudioCodec:       "opus",
				TargetWidth:      3840,
				TargetHeight:     1600,
				VideoBitrateBPS:  20_000_000,
				AudioChannels:    6,
				TargetBitDepth:   10,
				ToneMapSDR:       false,
				SelectedAudioIdx: 2,
				BurnSubtitleIdx:  4,
			},
			want: "2160p-hevc-opus-3840x1600-b20000-c6-d10-tm0-a2-s4",
		},
		{
			name: "hybrid_audio_only",
			spec: ProfileSpec{
				Label:            "hybrid",
				VideoCodec:       "hevc",
				AudioCodec:       "aac",
				TargetWidth:      3840,
				TargetHeight:     2160,
				VideoBitrateBPS:  0,
				AudioChannels:    2,
				TargetBitDepth:   10,
				ToneMapSDR:       false,
				SelectedAudioIdx: 1,
				BurnSubtitleIdx:  -1,
			},
			want: "hybrid-hevc-aac-3840x2160-b0-c2-d10-tm0-a1-sn",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok := EncodeProfileToken(tc.spec)
			if tok != tc.want {
				t.Fatalf("EncodeProfileToken = %q, want %q", tok, tc.want)
			}
			if len(tok) > 80 {
				t.Fatalf("token length %d exceeds 80 chars: %q", len(tok), tok)
			}
			got, ok := DecodeProfileToken(tok)
			if !ok {
				t.Fatalf("DecodeProfileToken(%q) failed", tok)
			}
			wantDecoded := tc.spec
			wantDecoded.Label = RungLabel(tc.spec.Label, tc.spec.TargetHeight)
			if got != wantDecoded {
				t.Fatalf("DecodeProfileToken mismatch:\n got: %+v\nwant: %+v", got, wantDecoded)
			}
		})
	}

	for _, bad := range []string{
		"",
		"1080p-8m-h264-aac-abcdef123456",
		"1080p-h264-aac-1920x800-b8000-c2-d9-tm1-a1-sn",
		"1080p-h264-aac-1920x800-b8000-c2-d8-tm2-a1-sn",
		"1080p-h264-aac-bad-b8000-c2-d8-tm1-a1-sn",
		"1080p-H264-aac-1920x800-b8000-c2-d8-tm1-a1-sn",
		"../etc/passwd",
	} {
		if _, ok := DecodeProfileToken(bad); ok {
			t.Fatalf("expected DecodeProfileToken(%q) to fail", bad)
		}
	}
}

func TestPlanGridDurationMSPropagation(t *testing.T) {
	asset := AssetDescriptor{
		AssetID:      99,
		Container:    "mkv",
		DurationMS:   60_000,
		BitrateBPS:   10_000_000,
		Video:        &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
		AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
	}
	client := ClientCapability{
		Containers:    []string{"mp4"},
		VideoCodecs:   []string{"h264"},
		AudioCodecs:   []string{"aac"},
		MaxBitrateBPS: 4_000_000,
	}

	pDefault, err := Plan(PlanRequest{Asset: asset, Client: client, AllowTranscode: true})
	if err != nil {
		t.Fatalf("Plan default grid: %v", err)
	}
	if pDefault.GridDurationMS != DefaultGridDurationMS {
		t.Fatalf("default GridDurationMS = %d, want %d", pDefault.GridDurationMS, DefaultGridDurationMS)
	}

	pCustom, err := Plan(PlanRequest{Asset: asset, Client: client, AllowTranscode: true, GridDurationMS: 4000})
	if err != nil {
		t.Fatalf("Plan custom grid: %v", err)
	}
	if pCustom.GridDurationMS != 4000 {
		t.Fatalf("custom GridDurationMS = %d, want 4000", pCustom.GridDurationMS)
	}
}

func TestPlanner422And444ChromaProfileTriggersTranscode(t *testing.T) {
	client := ClientCapability{
		Containers:    []string{"mp4", "mkv"},
		VideoCodecs:   []string{"h264", "hevc"},
		AudioCodecs:   []string{"aac"},
		Supports10Bit: true,
		MaxWidth:      3840,
		MaxHeight:     2160,
		MaxBitrateBPS: 40_000_000,
	}

	for _, tc := range []struct {
		name    string
		video   VideoStream
		wantDir bool
	}{
		{
			name:    "420_high_direct_plays",
			video:   VideoStream{Index: 0, Codec: "h264", Profile: "High", BitDepth: 8, Chroma: "4:2:0", Width: 1920, Height: 1080},
			wantDir: true,
		},
		{
			name:    "chroma_422_triggers_transcode",
			video:   VideoStream{Index: 0, Codec: "h264", Profile: "High", BitDepth: 8, Chroma: "4:2:2", Width: 1920, Height: 1080},
			wantDir: false,
		},
		{
			name:    "chroma_444_triggers_transcode",
			video:   VideoStream{Index: 0, Codec: "hevc", Profile: "Main", BitDepth: 10, Chroma: "444", Width: 1920, Height: 1080},
			wantDir: false,
		},
		{
			name:    "profile_Hi422P_triggers_transcode",
			video:   VideoStream{Index: 0, Codec: "h264", Profile: "Hi422P", BitDepth: 8, Width: 1920, Height: 1080},
			wantDir: false,
		},
		{
			name:    "profile_Hi444PP_triggers_transcode",
			video:   VideoStream{Index: 0, Codec: "h264", Profile: "Hi444PP", BitDepth: 8, Width: 1920, Height: 1080},
			wantDir: false,
		},
		{
			name:    "profile_High_422_triggers_transcode",
			video:   VideoStream{Index: 0, Codec: "h264", Profile: "High 4:2:2", BitDepth: 8, Width: 1920, Height: 1080},
			wantDir: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.video
			plan, err := Plan(PlanRequest{
				Asset: AssetDescriptor{
					AssetID:      1,
					Container:    "mp4",
					DurationMS:   60_000,
					BitrateBPS:   6_000_000,
					Video:        &v,
					AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
				Client:         client,
				AllowTranscode: true,
			})
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if tc.wantDir && plan.Tier != TierDirectPlay {
				t.Fatalf("got tier=%s, want %s", plan.Tier, TierDirectPlay)
			}
			if !tc.wantDir && plan.Tier != TierWindowTranscode {
				t.Fatalf("got tier=%s, want %s for 4:2:2/4:4:4 stream", plan.Tier, TierWindowTranscode)
			}
		})
	}
}

func TestSnapToLadderRespectsLowBitrateCapAndTightProfileBounds(t *testing.T) {
	r800 := SnapToLadder(1920, 1080, 0, 0, 800_000)
	if r800.BitrateBPS != 800_000 {
		t.Fatalf("SnapToLadder(800k) BitrateBPS = %d, want 800000", r800.BitrateBPS)
	}
	r500 := SnapToLadder(1920, 1080, 640, 360, 500_000)
	if r500.BitrateBPS != 500_000 || r500.Width != 640 || r500.Height != 360 {
		t.Fatalf("SnapToLadder(500k, 640x360) = %+v, want 640x360 @ 500000", r500)
	}
	rTiny := SnapToLadder(1920, 1080, 0, 0, 10_000)
	if rTiny.BitrateBPS != 64_000 {
		t.Fatalf("SnapToLadder(10k) BitrateBPS = %d, want floor 64000", rTiny.BitrateBPS)
	}

	plan, err := Plan(PlanRequest{
		Asset: AssetDescriptor{
			AssetID:      10,
			Container:    "mkv",
			DurationMS:   60_000,
			BitrateBPS:   8_000_000,
			Video:        &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
		},
		Client:            ClientCapability{Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
		UserMaxBitrateBPS: 700_000,
		AllowTranscode:    true,
	})
	if err != nil {
		t.Fatalf("Plan(700k): %v", err)
	}
	if plan.Tier != TierWindowTranscode || plan.TargetBitrateBPS != 700_000 {
		t.Fatalf("Plan(700k) = (%s, %d), want (window_transcode, 700000)", plan.Tier, plan.TargetBitrateBPS)
	}

	// Tightened DecodeProfileToken bounds must reject forged oversized/invalid tokens.
	for _, bad := range []string{
		"8k-h264-aac-16384x16384-b8000-c2-d8-tm0-a1-sn",
		"1080p-h264-aac-1921x1080-b8000-c2-d8-tm0-a1-sn",
		"1080p-h264-aac-1920x1080-b500000-c2-d8-tm0-a1-sn",
		"1080p-h264-aac-1920x1080-b8000-c32-d8-tm0-a1-sn",
		"1080p-hevc-aac-1920x1080-b8000-c2-d12-tm0-a1-sn",
		"1080p-h264-aac-1920x1080-b8000-c2-d10-tm0-a1-sn",
		"1080p-evilcodec-aac-1920x1080-b8000-c2-d8-tm0-a1-sn",
		"1080p-h264-evilacodec-1920x1080-b8000-c2-d8-tm0-a1-sn",
	} {
		if _, ok := DecodeProfileToken(bad); ok {
			t.Fatalf("expected tightened DecodeProfileToken(%q) to fail", bad)
		}
	}
}

func TestPlanForceTranscodeSkipsRemuxAndRespectsPolicy(t *testing.T) {
	asset := AssetDescriptor{
		AssetID:      77,
		Container:    "mkv",
		DurationMS:   120_000,
		BitrateBPS:   6_000_000,
		Video:        &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
		AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
	}
	client := ClientCapability{
		Containers:    []string{"mp4", "mkv", "cmaf"},
		VideoCodecs:   []string{"h264"},
		AudioCodecs:   []string{"aac"},
		MaxWidth:      1920,
		MaxHeight:     1080,
		MaxBitrateBPS: 20_000_000,
		PreferCMAFHLS: true,
	}

	normal, err := Plan(PlanRequest{Asset: asset, Client: client, AllowTranscode: true})
	if err != nil {
		t.Fatalf("normal Plan: %v", err)
	}
	if normal.Tier != TierCMAFRemux {
		t.Fatalf("normal Tier = %s, want %s", normal.Tier, TierCMAFRemux)
	}

	forced, err := Plan(PlanRequest{Asset: asset, Client: client, AllowTranscode: true, ForceTranscode: true})
	if err != nil {
		t.Fatalf("forced Plan: %v", err)
	}
	if forced.Tier != TierWindowTranscode {
		t.Fatalf("forced Tier = %s, want %s", forced.Tier, TierWindowTranscode)
	}

	if _, err := Plan(PlanRequest{Asset: asset, Client: client, AllowTranscode: false, ForceTranscode: true}); err == nil {
		t.Fatalf("expected ForceTranscode with AllowTranscode=false to fail")
	}
}

func TestWave2DecoupledProfileTokensAndAudioShareVideoProfile(t *testing.T) {
	// Round-trip compact 4-part audio tokens and 10-part video-only tokens.
	aTok := EncodeAudioProfileToken("opus", 6, 2)
	if aTok != "audio-opus-c6-a2" {
		t.Fatalf("EncodeAudioProfileToken = %q, want audio-opus-c6-a2", aTok)
	}
	aDec, ok := DecodeProfileToken(aTok)
	if !ok || !aDec.IsAudioOnly() || aDec.AudioCodec != "opus" || aDec.AudioChannels != 6 || aDec.SelectedAudioIdx != 2 {
		t.Fatalf("DecodeProfileToken(%q) = (%+v, %v)", aTok, aDec, ok)
	}
	vTok := EncodeVideoProfileToken(ProfileSpec{
		Label:            "1080p-8m",
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		TargetWidth:      1920,
		TargetHeight:     1080,
		VideoBitrateBPS:  8_000_000,
		AudioChannels:    6,
		TargetBitDepth:   8,
		SelectedAudioIdx: 2,
		BurnSubtitleIdx:  -1,
	})
	if vTok != "1080p-h264-none-1920x1080-b8000-c0-d8-tm0-an-sn" {
		t.Fatalf("EncodeVideoProfileToken = %q", vTok)
	}
	vDec, ok := DecodeProfileToken(vTok)
	if !ok || !vDec.IsVideoOnly() || vDec.AudioCodec != "" || vDec.SelectedAudioIdx != -1 {
		t.Fatalf("DecodeProfileToken(%q) = (%+v, %v)", vTok, vDec, ok)
	}

	// Two users watching the same 1080p-8M movie with English (a1) vs Japanese (a2)
	// MUST receive the EXACT SAME video ProfileHash and distinct AudioProfileHash.
	asset := AssetDescriptor{
		AssetID:    501,
		Container:  "mkv",
		DurationMS: 600_000,
		BitrateBPS: 30_000_000,
		Video:      &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
		AudioStreams: []AudioStream{
			{Index: 1, Codec: "truehd", Channels: 8, Language: "eng", IsDefault: true},
			{Index: 2, Codec: "dts", Channels: 6, Language: "jpn"},
		},
	}
	client := ClientCapability{
		Containers:       []string{"mp4"},
		VideoCodecs:      []string{"h264"},
		AudioCodecs:      []string{"aac"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    8_000_000,
		MaxAudioChannels: 2,
	}
	engIdx, jpnIdx := 1, 2
	pEng, err := Plan(PlanRequest{Asset: asset, Client: client, PreferredAudioIdx: &engIdx, AllowTranscode: true})
	if err != nil {
		t.Fatalf("Plan(eng): %v", err)
	}
	pJpn, err := Plan(PlanRequest{Asset: asset, Client: client, PreferredAudioIdx: &jpnIdx, AllowTranscode: true})
	if err != nil {
		t.Fatalf("Plan(jpn): %v", err)
	}
	if pEng.ProfileHash != pJpn.ProfileHash {
		t.Fatalf("English and Japanese sessions must share exact same video ProfileHash: eng=%q jpn=%q", pEng.ProfileHash, pJpn.ProfileHash)
	}
	if pEng.AudioProfileHash != "audio-aac-c2-a1" || pJpn.AudioProfileHash != "audio-aac-c2-a2" {
		t.Fatalf("unexpected AudioProfileHash: eng=%q jpn=%q", pEng.AudioProfileHash, pJpn.AudioProfileHash)
	}
}

func TestPlanAudioOnlyAssetTranscode(t *testing.T) {
	flacAsset := AssetDescriptor{
		AssetID:    401,
		Container:  "flac",
		DurationMS: 240_000,
		BitrateBPS: 1_100_000,
		Video:      nil,
		AudioStreams: []AudioStream{
			{Index: 0, Codec: "flac", Channels: 2, SampleRate: 44100, IsDefault: true},
		},
	}

	aacOnlyClient := ClientCapability{
		Containers:       []string{"mp4"},
		VideoCodecs:      []string{"h264"},
		AudioCodecs:      []string{"aac"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxAudioChannels: 2,
	}

	pFlac, err := Plan(PlanRequest{
		Asset:          flacAsset,
		Client:         aacOnlyClient,
		AllowTranscode: true,
	})
	if err != nil {
		t.Fatalf("Plan(audio-only FLAC -> AAC): %v", err)
	}
	if pFlac.Tier != TierWindowTranscode {
		t.Fatalf("Tier = %s, want %s", pFlac.Tier, TierWindowTranscode)
	}
	if pFlac.TargetVideoCodec != "" || pFlac.TargetWidth != 0 || pFlac.TargetHeight != 0 ||
		pFlac.TargetBitDepth != 0 || pFlac.TargetBitrateBPS != 0 {
		t.Fatalf("audio-only transcode fabricated video fields: %+v", pFlac)
	}
	if pFlac.TargetAudioCodec != "aac" || pFlac.TargetChannels != 2 || pFlac.SelectedAudioIdx != 0 {
		t.Fatalf("unexpected audio target: %+v", pFlac)
	}
	if pFlac.TranscodeReason != "audio_codec_incompatible" {
		t.Fatalf("TranscodeReason = %q, want audio_codec_incompatible", pFlac.TranscodeReason)
	}
	if pFlac.AudioProfileHash != "audio-aac-c2-a0" || pFlac.ProfileHash != pFlac.AudioProfileHash {
		t.Fatalf("unexpected profile hashes: profile=%q audio=%q", pFlac.ProfileHash, pFlac.AudioProfileHash)
	}
	dec, ok := DecodeProfileToken(pFlac.ProfileHash)
	if !ok || !dec.IsAudioOnly() || dec.VideoCodec != "" || dec.AudioCodec != "aac" || dec.AudioChannels != 2 || dec.SelectedAudioIdx != 0 {
		t.Fatalf("DecodeProfileToken(%q) = (%+v, %v), want audio-only AAC 2ch idx 0", pFlac.ProfileHash, dec, ok)
	}

	// Audio-only 5.1 DTS track on stereo Opus-only client downmixes to 2ch Opus with zero video fields.
	dtsAsset := AssetDescriptor{
		AssetID:    402,
		Container:  "mkv",
		DurationMS: 300_000,
		BitrateBPS: 1_536_000,
		Video:      nil,
		AudioStreams: []AudioStream{
			{Index: 0, Codec: "dts", Channels: 6, SampleRate: 48000, IsDefault: true},
		},
	}
	opusClient := ClientCapability{
		Containers:       []string{"webm"},
		AudioCodecs:      []string{"opus"},
		MaxAudioChannels: 2,
	}
	pDTS, err := Plan(PlanRequest{
		Asset:          dtsAsset,
		Client:         opusClient,
		AllowTranscode: true,
	})
	if err != nil {
		t.Fatalf("Plan(audio-only DTS 5.1 -> Opus 2ch): %v", err)
	}
	if pDTS.TargetVideoCodec != "" || pDTS.TargetWidth != 0 || pDTS.TargetHeight != 0 || pDTS.TargetBitDepth != 0 {
		t.Fatalf("DTS audio-only transcode fabricated video fields: %+v", pDTS)
	}
	if pDTS.TargetAudioCodec != "opus" || pDTS.TargetChannels != 2 {
		t.Fatalf("expected opus 2ch, got codec=%q ch=%d", pDTS.TargetAudioCodec, pDTS.TargetChannels)
	}
	if pDTS.ProfileHash != "audio-opus-c2-a0" {
		t.Fatalf("ProfileHash = %q, want audio-opus-c2-a0", pDTS.ProfileHash)
	}

	// Compatible audio-only FLAC client still gets TierDirectPlay with empty video codec.
	flacClient := ClientCapability{
		Containers:       []string{"flac", "mp4"},
		AudioCodecs:      []string{"flac", "aac"},
		MaxAudioChannels: 2,
	}
	pDirect, err := Plan(PlanRequest{
		Asset:          flacAsset,
		Client:         flacClient,
		AllowTranscode: false,
	})
	if err != nil {
		t.Fatalf("Plan(audio-only FLAC direct play): %v", err)
	}
	if pDirect.Tier != TierDirectPlay || pDirect.TargetVideoCodec != "" || pDirect.TargetAudioCodec != "flac" {
		t.Fatalf("unexpected FLAC direct play plan: %+v", pDirect)
	}

	// Disallowed transcode on incompatible audio-only asset must error cleanly.
	if _, err := Plan(PlanRequest{
		Asset:          flacAsset,
		Client:         aacOnlyClient,
		AllowTranscode: false,
	}); err == nil {
		t.Fatal("expected error when audio-only transcode is required but AllowTranscode=false")
	}
}

func TestDolbyVisionProfiles5_7_8PlanningAcrossClients(t *testing.T) {
	hdr10OnlyClient := ClientCapability{
		Containers:       []string{"mp4", "mkv"},
		VideoCodecs:      []string{"h264", "hevc", "av1"},
		AudioCodecs:      []string{"aac", "eac3"},
		MaxWidth:         3840,
		MaxHeight:        2160,
		MaxBitrateBPS:    50_000_000,
		MaxAudioChannels: 6,
		Supports10Bit:    true,
		SupportsHDR:      true,
		SupportsDV:       false,
	}
	dvClient := hdr10OnlyClient
	dvClient.SupportsDV = true

	sdrClient := hdr10OnlyClient
	sdrClient.SupportsHDR = false
	sdrClient.SupportsDV = false

	mkAsset := func(container, audioCodec string, v VideoStream) AssetDescriptor {
		return AssetDescriptor{
			AssetID:      700,
			Container:    container,
			DurationMS:   600_000,
			BitrateBPS:   25_000_000,
			Video:        &v,
			AudioStreams: []AudioStream{{Index: 1, Codec: audioCodec, Channels: 6, IsDefault: true}},
		}
	}

	dvP81 := VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true, DolbyVision: true, DVProfile: 8, DVBLCompatID: 1}
	dvP7 := VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true, DolbyVision: true, DVProfile: 7, DVBLCompatID: 6}
	dvP5 := VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true, DolbyVision: true, DVProfile: 5, DVBLCompatID: 0}
	dvUnknown := VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true, DolbyVision: true, DVProfile: 0, DVBLCompatID: 0}

	t.Run("HDR10-only client allows Direct Play, Remux, Hybrid, and 10-bit PreserveHDR for P8.1 and P7", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			v    VideoStream
		}{
			{"Profile_8.1", dvP81},
			{"Profile_7", dvP7},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Tier 0 Direct Play
				p0, err := Plan(PlanRequest{Asset: mkAsset("mp4", "eac3", tc.v), Client: hdr10OnlyClient, AllowTranscode: false})
				if err != nil || p0.Tier != TierDirectPlay || p0.ToneMapSDR {
					t.Fatalf("Tier 0: got (%+v, %v), want TierDirectPlay with ToneMapSDR=false", p0, err)
				}

				// Tier 1 CMAF Remux (container not in client.Containers)
				remuxClient := hdr10OnlyClient
				remuxClient.Containers = []string{"mp4"}
				p1, err := Plan(PlanRequest{Asset: mkAsset("mkv", "eac3", tc.v), Client: remuxClient, AllowTranscode: false})
				if err != nil || p1.Tier != TierCMAFRemux || p1.ToneMapSDR {
					t.Fatalf("Tier 1: got (%+v, %v), want TierCMAFRemux with ToneMapSDR=false", p1, err)
				}

				// Tier 2 Demuxed Hybrid (incompatible TrueHD audio, video copied verbatim)
				p2, err := Plan(PlanRequest{Asset: mkAsset("mkv", "truehd", tc.v), Client: remuxClient, AllowTranscode: true})
				if err != nil || p2.Tier != TierDemuxedHybrid || p2.ToneMapSDR {
					t.Fatalf("Tier 2: got (%+v, %v), want TierDemuxedHybrid with ToneMapSDR=false", p2, err)
				}

				// Tier 3 Transcode (forced by bitrate ceiling) keeps 10-bit HDR (ToneMapSDR=false -> PreserveHDR)
				p3, err := Plan(PlanRequest{
					Asset:             mkAsset("mkv", "eac3", tc.v),
					Client:            hdr10OnlyClient,
					UserMaxBitrateBPS: 8_000_000,
					AllowTranscode:    true,
				})
				if err != nil || p3.Tier != TierWindowTranscode || p3.TargetVideoCodec != "hevc" || p3.TargetBitDepth != 10 || p3.ToneMapSDR {
					t.Fatalf("Tier 3 PreserveHDR: got (%+v, %v), want hevc 10-bit ToneMapSDR=false", p3, err)
				}
			})
		}
	})

	t.Run("HDR10-only client strictly rejects P5 and legacy unknown DV from DirectPlay/Remux/PreserveHDR", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			v    VideoStream
		}{
			{"Profile_5", dvP5},
			{"Legacy_Unknown_DV", dvUnknown},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, err := Plan(PlanRequest{
					Asset:          mkAsset("mp4", "eac3", tc.v),
					Client:         hdr10OnlyClient,
					AllowTranscode: true,
				})
				if err != nil {
					t.Fatalf("Plan: %v", err)
				}
				if p.Tier != TierWindowTranscode || !p.ToneMapSDR {
					t.Fatalf("expected TierWindowTranscode + ToneMapSDR=true for %s on HDR10-only client, got %+v", tc.name, p)
				}
			})
		}
	})

	t.Run("DV-capable client Tier 3 transcode forces ToneMapSDR for DV Profile 5 and shares cache key with HDR10-only client", func(t *testing.T) {
		pDV, err := Plan(PlanRequest{
			Asset:             mkAsset("mkv", "eac3", dvP5),
			Client:            dvClient,
			UserMaxBitrateBPS: 8_000_000,
			AllowTranscode:    true,
		})
		if err != nil {
			t.Fatalf("Plan DV client P5 Tier 3: %v", err)
		}
		if pDV.Tier != TierWindowTranscode || !pDV.ToneMapSDR {
			t.Fatalf("DV client P5 Tier 3 must set ToneMapSDR=true (no DV RPU re-synthesis), got %+v", pDV)
		}

		pHDR10, err := Plan(PlanRequest{
			Asset:             mkAsset("mkv", "eac3", dvP5),
			Client:            hdr10OnlyClient,
			UserMaxBitrateBPS: 8_000_000,
			AllowTranscode:    true,
		})
		if err != nil {
			t.Fatalf("Plan HDR10 client P5 Tier 3: %v", err)
		}
		if pDV.ProfileHash != pHDR10.ProfileHash {
			t.Fatalf("DV P5 Tier 3 cache split: dvClient=%q hdr10Client=%q", pDV.ProfileHash, pHDR10.ProfileHash)
		}

		// Profile 8.1 (HDR10-compatible base layer) still preserves 10-bit HDR10 on Tier 3.
		pDV81, err := Plan(PlanRequest{
			Asset:             mkAsset("mkv", "eac3", dvP81),
			Client:            dvClient,
			UserMaxBitrateBPS: 8_000_000,
			AllowTranscode:    true,
		})
		if err != nil || pDV81.Tier != TierWindowTranscode || pDV81.ToneMapSDR || pDV81.TargetBitDepth != 10 {
			t.Fatalf("DV P8.1 Tier 3 should preserve 10-bit HDR10: got (%+v, %v)", pDV81, err)
		}
	})

	t.Run("DV-capable client Direct Plays P5, P7, and P8.1", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			v    VideoStream
		}{
			{"Profile_5", dvP5},
			{"Profile_7", dvP7},
			{"Profile_8.1", dvP81},
		} {
			p, err := Plan(PlanRequest{
				Asset:          mkAsset("mp4", "eac3", tc.v),
				Client:         dvClient,
				AllowTranscode: false,
			})
			if err != nil || p.Tier != TierDirectPlay {
				t.Fatalf("DV client %s: got (%+v, %v), want TierDirectPlay", tc.name, p, err)
			}
		}
	})

	t.Run("SDR client tone-maps P5, P7, and P8.1 to SDR", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			v    VideoStream
		}{
			{"Profile_5", dvP5},
			{"Profile_7", dvP7},
			{"Profile_8.1", dvP81},
		} {
			p, err := Plan(PlanRequest{
				Asset:          mkAsset("mp4", "eac3", tc.v),
				Client:         sdrClient,
				AllowTranscode: true,
			})
			if err != nil || p.Tier != TierWindowTranscode || !p.ToneMapSDR {
				t.Fatalf("SDR client %s: got (%+v, %v), want TierWindowTranscode + ToneMapSDR=true", tc.name, p, err)
			}
		}
	})
}

func TestAllowTranscodeFalseZeroTranscodePassthroughPolicies(t *testing.T) {
	// Typical 1080p SDR Chrome browser reporting 10-bit HEVC/AV1 decode, 40 Mbps soft cap, 2ch stereo cap.
	sdrBrowser := ClientCapability{
		Containers:       []string{"mp4", "webm", "cmaf"},
		VideoCodecs:      []string{"h264", "hevc", "av1"},
		AudioCodecs:      []string{"aac", "opus", "flac"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    40_000_000,
		MaxAudioChannels: 2,
		Supports10Bit:    true,
		SupportsHDR:      false,
		SupportsDV:       false,
		ClientVTT:        true,
		ClientASS:        true,
		ClientPGS:        true,
		ClientVobSub:     false,
		PreferCMAFHLS:    true,
	}

	t.Run("multi-track MKV auto-selects compatible audio when default is TrueHD", func(t *testing.T) {
		asset := AssetDescriptor{
			AssetID:    901,
			Container:  "mkv",
			DurationMS: 7_200_000,
			BitrateBPS: 65_000_000, // exceeds 40 Mbps soft client cap
			Video:      &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true},
			AudioStreams: []AudioStream{
				{Index: 1, Codec: "truehd", Channels: 8, IsDefault: true},
				{Index: 2, Codec: "aac", Channels: 6, IsDefault: false},
			},
		}
		plan, err := Plan(PlanRequest{
			Asset:          asset,
			Client:         sdrBrowser,
			AllowTranscode: false,
		})
		if err != nil {
			t.Fatalf("expected zero-transcode Tier 1 Remux, got error: %v", err)
		}
		if plan.Tier != TierCMAFRemux || plan.SelectedAudioIdx != 2 || plan.TargetAudioCodec != "aac" {
			t.Fatalf("unexpected plan: %+v", plan)
		}
	})

	t.Run("prefers strict stereo compatible track over 5.1 fallback when both exist", func(t *testing.T) {
		asset := AssetDescriptor{
			AssetID:    902,
			Container:  "mkv",
			DurationMS: 600_000,
			Video:      &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{
				{Index: 1, Codec: "dts", Channels: 6, IsDefault: true},
				{Index: 2, Codec: "aac", Channels: 6},
				{Index: 3, Codec: "aac", Channels: 2},
			},
		}
		plan, err := Plan(PlanRequest{
			Asset:          asset,
			Client:         sdrBrowser,
			AllowTranscode: false,
		})
		if err != nil || plan.Tier != TierCMAFRemux || plan.SelectedAudioIdx != 3 {
			t.Fatalf("expected strict 2ch track 3 via TierCMAFRemux, got (%+v, %v)", plan, err)
		}
	})

	t.Run("allows DV Profile 8.1 and drops incompatible VobSub burn-in instead of failing", func(t *testing.T) {
		vobSubIdx := 4
		asset := AssetDescriptor{
			AssetID:    903,
			Container:  "mkv",
			DurationMS: 600_000,
			BitrateBPS: 55_000_000,
			Video: &VideoStream{
				Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10,
				HDR: true, DolbyVision: true, DVProfile: 8, DVBLCompatID: 1,
			},
			AudioStreams: []AudioStream{{Index: 1, Codec: "opus", Channels: 6, IsDefault: true}},
			Subtitles:    []SubtitleStream{{Index: 4, Codec: "vobsub", Language: "eng"}},
		}
		plan, err := Plan(PlanRequest{
			Asset:           asset,
			Client:          sdrBrowser,
			PreferredSubIdx: &vobSubIdx,
			AllowTranscode:  false,
		})
		if err != nil {
			t.Fatalf("expected Tier 1 Remux with dropped burn-in, got err: %v", err)
		}
		if plan.Tier != TierCMAFRemux || plan.SubtitleDelivery != SubtitleNone || plan.SelectedSubIdx != -1 {
			t.Fatalf("expected SubtitleNone without burn-in, got %+v", plan)
		}
	})

	t.Run("still enforces hard guardrails: DV P5, UserMaxBitrateBPS, 8-bit decoder, explicit TrueHD", func(t *testing.T) {
		// 1. DV Profile 5 without DV support must still fail.
		dvP5 := AssetDescriptor{
			AssetID:      904,
			Container:    "mkv",
			DurationMS:   600_000,
			Video:        &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true, DolbyVision: true, DVProfile: 5},
			AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
		}
		if _, err := Plan(PlanRequest{Asset: dvP5, Client: sdrBrowser, AllowTranscode: false}); err == nil {
			t.Fatal("expected DV Profile 5 on non-DV client with AllowTranscode=false to fail")
		}

		// 2. Explicit admin UserMaxBitrateBPS must still be enforced.
		highBitrate := AssetDescriptor{
			AssetID:      905,
			Container:    "mkv",
			DurationMS:   600_000,
			BitrateBPS:   60_000_000,
			Video:        &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true},
			AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
		}
		if _, err := Plan(PlanRequest{Asset: highBitrate, Client: sdrBrowser, UserMaxBitrateBPS: 20_000_000, AllowTranscode: false}); err == nil {
			t.Fatal("expected UserMaxBitrateBPS cap to be enforced when AllowTranscode=false")
		}

		// 3. 10-bit video on 8-bit-only client must still fail.
		eightBitClient := sdrBrowser
		eightBitClient.Supports10Bit = false
		if _, err := Plan(PlanRequest{Asset: highBitrate, Client: eightBitClient, AllowTranscode: false}); err == nil {
			t.Fatal("expected 10-bit video on 8-bit client with AllowTranscode=false to fail")
		}

		// 4. Explicitly requested incompatible TrueHD track must not silently swap to another track.
		reqTrueHD := 1
		multiAudio := AssetDescriptor{
			AssetID:    906,
			Container:  "mkv",
			DurationMS: 600_000,
			Video:      &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []AudioStream{
				{Index: 1, Codec: "truehd", Channels: 8, IsDefault: true},
				{Index: 2, Codec: "aac", Channels: 2},
			},
		}
		if _, err := Plan(PlanRequest{Asset: multiAudio, Client: sdrBrowser, PreferredAudioIdx: &reqTrueHD, AllowTranscode: false}); err == nil {
			t.Fatal("expected explicitly requested incompatible TrueHD track to fail when AllowTranscode=false")
		}
	})
}

func TestClientWasmAudioTier1RemuxWithAndWithoutAllowTranscode(t *testing.T) {
	wasmBrowser := ClientCapability{
		Containers:            []string{"mp4", "webm", "cmaf"},
		VideoCodecs:           []string{"h264", "hevc", "av1"},
		AudioCodecs:           []string{"aac", "opus", "flac"},
		ClientWasmAudioCodecs: []string{"truehd", "mlp", "dts", "ac3", "eac3"},
		MaxWidth:              3840,
		MaxHeight:             2160,
		MaxBitrateBPS:         80_000_000,
		MaxAudioChannels:      2,
		Supports10Bit:         true,
		SupportsHDR:           true,
		ClientVTT:             true,
		ClientASS:             true,
		ClientPGS:             true,
		PreferCMAFHLS:         true,
	}

	singleTrueHD := AssetDescriptor{
		AssetID:    950,
		Container:  "mkv",
		DurationMS: 7_200_000,
		BitrateBPS: 45_000_000,
		Video:      &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: true},
		AudioStreams: []AudioStream{
			{Index: 1, Codec: "truehd", Channels: 8, Language: "eng", IsDefault: true},
			{Index: 2, Codec: "dts", Channels: 6, Language: "jpn"},
		},
	}

	// 1. Even with AllowTranscode=true, WASM-capable browser gets zero-CPU Tier 1 CMAF Remux!
	planAllow, err := Plan(PlanRequest{Asset: singleTrueHD, Client: wasmBrowser, AllowTranscode: true})
	if err != nil {
		t.Fatalf("Plan(AllowTranscode=true): %v", err)
	}
	if planAllow.Tier != TierCMAFRemux || !planAllow.ClientWasmAudio || planAllow.TargetAudioCodec != "flac" || planAllow.TargetChannels != 2 {
		t.Fatalf("expected TierCMAFRemux + ClientWasmAudio=true + flac 2ch, got %+v", planAllow)
	}
	if got := SelectedAudioRFC6381Codec(singleTrueHD, planAllow); got != "fLaC" {
		t.Fatalf("SelectedAudioRFC6381Codec = %q, want fLaC", got)
	}

	// 2. With AllowTranscode=false on a TrueHD-only Blu-ray MKV (even on SDR 1080p browser), Tier 1 WASM Remux succeeds!
	sdrWasm := wasmBrowser
	sdrWasm.SupportsHDR = false
	sdrWasm.MaxWidth = 1920
	sdrWasm.MaxHeight = 1080
	planNoTC, err := Plan(PlanRequest{Asset: singleTrueHD, Client: sdrWasm, AllowTranscode: false})
	if err != nil {
		t.Fatalf("Plan(AllowTranscode=false): %v", err)
	}
	if planNoTC.Tier != TierCMAFRemux || !planNoTC.ClientWasmAudio || planNoTC.SelectedAudioIdx != 1 {
		t.Fatalf("expected AllowTranscode=false WASM Tier 1 Remux on TrueHD track 1, got %+v", planNoTC)
	}

	// 3. FilterCMAFAudioTracks exposes both TrueHD and DTS as WasmRaw fLaC tracks.
	tracks := FilterCMAFAudioTracks(singleTrueHD, planNoTC, sdrWasm)
	if len(tracks) != 2 || !tracks[0].WasmRaw || !tracks[1].WasmRaw || tracks[0].Codec != "fLaC" || tracks[1].Codec != "fLaC" {
		t.Fatalf("unexpected FilterCMAFAudioTracks: %+v", tracks)
	}
}

func boolPtr(v bool) *bool { return &v }

func TestRFCv6E2SeparateDirectVsTranscodeCapabilitiesAndDirectFlags(t *testing.T) {
	// Receiver allows HEVC in MKV direct play, but only H.264/AAC over HLS/CMAF output.
	client := ClientCapability{
		Containers: []string{"mkv"},
		DirectPlayProfiles: []ContainerProfile{
			{Containers: []string{"mkv"}, VideoCodecs: []string{"hevc", "h264"}, AudioCodecs: []string{"aac", "eac3"}},
		},
		VideoCodecs:               []string{"hevc", "h264"},
		AudioCodecs:               []string{"aac", "eac3"},
		TranscodeVideoCodecs:      []string{"h264"},
		TranscodeAudioCodecs:      []string{"aac"},
		TranscodeMaxAudioChannels: 2,
		MaxWidth:                  3840,
		MaxHeight:                 2160,
		MaxBitrateBPS:             40_000_000,
		MaxAudioChannels:          6,
		Supports10Bit:             true,
	}

	hevcMKV := AssetDescriptor{
		AssetID:      2001,
		Container:    "mkv",
		DurationMS:   600_000,
		BitrateBPS:   20_000_000,
		Video:        &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
		AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
	}
	h264MKV := AssetDescriptor{
		AssetID:      2002,
		Container:    "mkv",
		DurationMS:   600_000,
		BitrateBPS:   8_000_000,
		Video:        &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
		AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
	}

	t.Run("direct play uses DirectPlayProfiles and preserves 6ch direct audio", func(t *testing.T) {
		hevcEAC3 := hevcMKV
		hevcEAC3.AudioStreams = []AudioStream{{Index: 1, Codec: "eac3", Channels: 6, IsDefault: true}}
		p, err := Plan(PlanRequest{
			Asset:             hevcEAC3,
			Client:            client,
			AllowTranscode:    false,
			ServerVideoCodecs: []string{"h264"},
		})
		if err != nil || p.Tier != TierDirectPlay || p.VideoAction != TrackActionDirect || p.AudioAction != TrackActionDirect || p.TargetChannels != 6 {
			t.Fatalf("expected TierDirectPlay with 6ch eac3, got (%+v, %v)", p, err)
		}
	})

	t.Run("direct play disabled forces H264 HLS transcode instead of HEVC remux or speculative HEVC encode", func(t *testing.T) {
		noDP := client
		noDP.AllowDirectPlay = boolPtr(false)
		p, err := Plan(PlanRequest{
			Asset:             hevcMKV,
			Client:            noDP,
			AllowTranscode:    true,
			ServerVideoCodecs: []string{"h264"},
		})
		if err != nil {
			t.Fatalf("Plan(noDP, h264 server): %v", err)
		}
		if p.Tier != TierWindowTranscode || p.TargetVideoCodec != "h264" || p.VideoAction != TrackActionTranscode {
			t.Fatalf("expected TierWindowTranscode h264, got %+v", p)
		}
		if p.AudioAction != TrackActionCopy || p.TargetAudioCodec != "aac" {
			t.Fatalf("expected compatible AAC audio to copy on full-file MKV transcode, got %+v", p)
		}

		// With AllowTranscode=false, HEVC cannot remux into H.264-only HLS output.
		if _, err := Plan(PlanRequest{
			Asset:             hevcMKV,
			Client:            noDP,
			AllowTranscode:    false,
			ServerVideoCodecs: []string{"h264"},
		}); err == nil {
			t.Fatal("expected error when HEVC direct play is disabled and HLS output only accepts H.264")
		}
	})

	t.Run("toggling AllowDirectStream with AllowDirectPlay=false changes remux decision", func(t *testing.T) {
		remuxAllowed := client
		remuxAllowed.AllowDirectPlay = boolPtr(false)
		remuxAllowed.AllowDirectStream = boolPtr(true)
		pRemux, err := Plan(PlanRequest{
			Asset:             h264MKV,
			Client:            remuxAllowed,
			AllowTranscode:    true,
			ServerVideoCodecs: []string{"h264"},
		})
		if err != nil || pRemux.Tier != TierCMAFRemux {
			t.Fatalf("AllowDirectStream=true: got (%+v, %v), want TierCMAFRemux", pRemux, err)
		}

		remuxDisabled := client
		remuxDisabled.AllowDirectPlay = boolPtr(false)
		remuxDisabled.AllowDirectStream = boolPtr(false)
		pTC, err := Plan(PlanRequest{
			Asset:             h264MKV,
			Client:            remuxDisabled,
			AllowTranscode:    true,
			ServerVideoCodecs: []string{"h264"},
		})
		if err != nil || pTC.Tier != TierWindowTranscode || pTC.AudioAction != TrackActionTranscode {
			t.Fatalf("AllowDirectStream=false with AllowTranscode=true: got (%+v, %v), want TierWindowTranscode + AudioAction=transcode", pTC, err)
		}

		if _, err := Plan(PlanRequest{
			Asset:             h264MKV,
			Client:            remuxDisabled,
			AllowTranscode:    false,
			ServerVideoCodecs: []string{"h264"},
		}); err == nil {
			t.Fatal("expected error when AllowDirectPlay=false, AllowDirectStream=false, AllowTranscode=false")
		}

		// Hybrid must also be skipped when AllowDirectStream=false.
		h264TrueHD := h264MKV
		h264TrueHD.AudioStreams = []AudioStream{{Index: 1, Codec: "truehd", Channels: 8, IsDefault: true}}
		pHybSkipped, err := Plan(PlanRequest{
			Asset:             h264TrueHD,
			Client:            remuxDisabled,
			AllowTranscode:    true,
			ServerVideoCodecs: []string{"h264"},
		})
		if err != nil || pHybSkipped.Tier != TierWindowTranscode {
			t.Fatalf("AllowDirectStream=false must skip TierDemuxedHybrid: got (%+v, %v)", pHybSkipped, err)
		}
	})
}

func TestRFCv6EmptyEncoderIntersectionYieldsErrorNeverSpeculativeChoice(t *testing.T) {
	asset := AssetDescriptor{
		AssetID:      2100,
		Container:    "mkv",
		DurationMS:   600_000,
		BitrateBPS:   20_000_000,
		Video:        &VideoStream{Index: 0, Codec: "mpeg2", Width: 1920, Height: 1080, BitDepth: 8},
		AudioStreams: []AudioStream{{Index: 1, Codec: "dts", Channels: 6, IsDefault: true}},
	}

	t.Run("empty video encoder intersection fails with ErrNoCompatibleEncoder", func(t *testing.T) {
		hevcOnlyClient := ClientCapability{
			Containers:           []string{"mp4"},
			VideoCodecs:          []string{"hevc"},
			AudioCodecs:          []string{"aac"},
			TranscodeVideoCodecs: []string{"hevc"},
			TranscodeAudioCodecs: []string{"aac"},
		}
		_, err := Plan(PlanRequest{
			Asset:             asset,
			Client:            hevcOnlyClient,
			AllowTranscode:    true,
			ServerVideoCodecs: []string{"h264"},
		})
		if !errors.Is(err, ErrNoCompatibleEncoder) {
			t.Fatalf("expected ErrNoCompatibleEncoder for empty video intersection, got %v", err)
		}
	})

	t.Run("unknown empty client video codecs do not speculatively pick h264", func(t *testing.T) {
		unknownVideoClient := ClientCapability{
			Containers:  []string{"mp4"},
			AudioCodecs: []string{"aac"},
		}
		_, err := Plan(PlanRequest{
			Asset:             asset,
			Client:            unknownVideoClient,
			AllowTranscode:    true,
			ServerVideoCodecs: []string{"h264"},
		})
		if !errors.Is(err, ErrNoCompatibleEncoder) {
			t.Fatalf("expected ErrNoCompatibleEncoder when client video codecs are unknown, got %v", err)
		}
	})

	t.Run("empty audio encoder intersection fails for transcode, hybrid, and audio-only", func(t *testing.T) {
		ac3OnlyClient := ClientCapability{
			Containers:           []string{"mp4"},
			VideoCodecs:          []string{"h264"},
			AudioCodecs:          []string{"ac3"},
			TranscodeVideoCodecs: []string{"h264"},
			TranscodeAudioCodecs: []string{"ac3"},
		}
		// Tier 3 (video + audio transcode)
		if _, err := Plan(PlanRequest{Asset: asset, Client: ac3OnlyClient, AllowTranscode: true, ServerVideoCodecs: []string{"h264"}}); !errors.Is(err, ErrNoCompatibleEncoder) {
			t.Fatalf("Tier 3 empty audio intersection: got %v, want ErrNoCompatibleEncoder", err)
		}
		// Tier 2 (hybrid audio transcode)
		hybAsset := asset
		hybAsset.Video = &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8}
		if _, err := Plan(PlanRequest{Asset: hybAsset, Client: ac3OnlyClient, AllowTranscode: true, ServerVideoCodecs: []string{"h264"}}); !errors.Is(err, ErrNoCompatibleEncoder) {
			t.Fatalf("Tier 2 empty audio intersection: got %v, want ErrNoCompatibleEncoder", err)
		}
		// Audio-only transcode
		audioOnly := asset
		audioOnly.Video = nil
		if _, err := Plan(PlanRequest{Asset: audioOnly, Client: ac3OnlyClient, AllowTranscode: true}); !errors.Is(err, ErrNoCompatibleEncoder) {
			t.Fatalf("Audio-only empty audio intersection: got %v, want ErrNoCompatibleEncoder", err)
		}
		// Compatible AC3 audio copied while video transcodes succeeds without needing AAC/Opus encoder!
		ac3CopyAsset := asset
		ac3CopyAsset.AudioStreams = []AudioStream{{Index: 1, Codec: "ac3", Channels: 6, IsDefault: true}}
		p, err := Plan(PlanRequest{Asset: ac3CopyAsset, Client: ac3OnlyClient, AllowTranscode: true, ServerVideoCodecs: []string{"h264"}})
		if err != nil || p.Tier != TierWindowTranscode || p.AudioAction != TrackActionCopy || p.TargetAudioCodec != "ac3" {
			t.Fatalf("expected compatible AC3 audio copy during video transcode, got (%+v, %v)", p, err)
		}
	})
}

func TestRFCv6RequireAudioSelectionSubWindowAndRequiredSubtitles(t *testing.T) {
	mp4Client := ClientCapability{
		Containers:            []string{"mp4"},
		VideoCodecs:           []string{"h264"},
		AudioCodecs:           []string{"aac"},
		MaxWidth:              1920,
		MaxHeight:             1080,
		MaxBitrateBPS:         20_000_000,
		MaxAudioChannels:      2,
		PreferCMAFHLS:         false,
		RequireAudioSelection: true,
		ClientVTT:             true,
		ClientVobSub:          false,
	}

	singleAudioMP4 := AssetDescriptor{
		AssetID:      2201,
		Container:    "mp4",
		DurationMS:   600_000,
		BitrateBPS:   6_000_000,
		Video:        &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
		AudioStreams: []AudioStream{{Index: 1, Codec: "aac", Channels: 2, Language: "eng", IsDefault: true}},
	}
	multiAudioMP4 := singleAudioMP4
	multiAudioMP4.AssetID = 2202
	multiAudioMP4.AudioStreams = []AudioStream{
		{Index: 1, Codec: "aac", Channels: 2, Language: "eng", IsDefault: true},
		{Index: 2, Codec: "aac", Channels: 2, Language: "jpn"},
	}

	t.Run("RequireAudioSelection allows single-audio direct play and forbids multi-audio direct play", func(t *testing.T) {
		pSingle, err := Plan(PlanRequest{Asset: singleAudioMP4, Client: mp4Client, AllowTranscode: false})
		if err != nil || pSingle.Tier != TierDirectPlay {
			t.Fatalf("single-audio MP4 should DirectPlay, got (%+v, %v)", pSingle, err)
		}

		pMulti, err := Plan(PlanRequest{Asset: multiAudioMP4, Client: mp4Client, AllowTranscode: true})
		if err != nil || pMulti.Tier != TierCMAFRemux {
			t.Fatalf("multi-audio MP4 with RequireAudioSelection must use TierCMAFRemux, got (%+v, %v)", pMulti, err)
		}

		// Also forbidden in zero-transcode passthrough (e.g. soft bitrate exceeded, AllowTranscode=false).
		highBitrateMulti := multiAudioMP4
		highBitrateMulti.BitrateBPS = 35_000_000
		pPass, err := Plan(PlanRequest{Asset: highBitrateMulti, Client: mp4Client, AllowTranscode: false})
		if err != nil || pPass.Tier != TierCMAFRemux {
			t.Fatalf("multi-audio passthrough with RequireAudioSelection must forbid DirectPlay, got (%+v, %v)", pPass, err)
		}
	})

	t.Run("HasSubWindow forbids direct play irrespective of PreferCMAFHLS and disables Tier 3 audio copy", func(t *testing.T) {
		plainClient := mp4Client
		plainClient.RequireAudioSelection = false
		plainClient.PreferCMAFHLS = false
		pWin, err := Plan(PlanRequest{
			Asset:          singleAudioMP4,
			Client:         plainClient,
			HasSubWindow:   true,
			AllowTranscode: false,
		})
		if err != nil || pWin.Tier != TierCMAFRemux {
			t.Fatalf("HasSubWindow must forbid DirectPlay even with PreferCMAFHLS=false, got (%+v, %v)", pWin, err)
		}

		// Sub-windowed Tier 3 video transcode must NOT mix unrebased remux audio copy.
		hevcWin := singleAudioMP4
		hevcWin.Video = &VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10}
		pWinTC, err := Plan(PlanRequest{
			Asset:          hevcWin,
			Client:         plainClient,
			HasSubWindow:   true,
			AllowTranscode: true,
		})
		if err != nil || pWinTC.Tier != TierWindowTranscode || pWinTC.AudioAction != TrackActionTranscode {
			t.Fatalf("HasSubWindow Tier 3 must transcode audio for timeline alignment, got (%+v, %v)", pWinTC, err)
		}
	})

	t.Run("RequireSubtitle refuses to silently drop burn-in subtitle when AllowTranscode=false", func(t *testing.T) {
		subIdx := 3
		withVobSub := singleAudioMP4
		withVobSub.Subtitles = []SubtitleStream{{Index: 3, Codec: "vobsub", Language: "eng"}}
		if _, err := Plan(PlanRequest{
			Asset:           withVobSub,
			Client:          mp4Client,
			PreferredSubIdx: &subIdx,
			RequireSubtitle: true,
			AllowTranscode:  false,
		}); err == nil {
			t.Fatal("expected RequireSubtitle=true with burn-in-only subtitle and AllowTranscode=false to fail")
		}
	})
}

func TestPlanHi10PH264WithoutExplicitConstraintForcesTranscode(t *testing.T) {
	hi10pVideo := &VideoStream{Index: 0, Codec: "h264", Profile: "High 10", Width: 1920, Height: 1080, BitDepth: 10, BitrateBPS: 6_000_000}
	aacAudio := []AudioStream{{Index: 1, Codec: "aac", Channels: 2, Language: "jpn", IsDefault: true}}

	// Client supports 10-bit globally (e.g. HEVC/AV1 10-bit) but has NO explicit VideoConstraints["h264"].
	global10BitClient := ClientCapability{
		Containers:    []string{"mp4", "mkv", "cmaf"},
		VideoCodecs:   []string{"h264", "hevc"},
		AudioCodecs:   []string{"aac"},
		Supports10Bit: true,
		MaxWidth:      3840,
		MaxHeight:     2160,
	}

	// 1. MP4 Hi10P must NOT Direct Play; must force Tier 3 transcode.
	pMP4, err := Plan(PlanRequest{
		Asset:          AssetDescriptor{AssetID: 1, Container: "mp4", DurationMS: 120_000, Video: hi10pVideo, AudioStreams: aacAudio},
		Client:         global10BitClient,
		AllowTranscode: true,
	})
	if err != nil || pMP4.Tier != TierWindowTranscode || pMP4.VideoAction != TrackActionTranscode {
		t.Fatalf("MP4 Hi10P without h264 VideoConstraint must transcode: got (%+v, %v)", pMP4, err)
	}

	// 2. MKV Hi10P must NOT Tier-1 CMAF remux; must force Tier 3 transcode.
	pMKV, err := Plan(PlanRequest{
		Asset:          AssetDescriptor{AssetID: 2, Container: "mkv", DurationMS: 120_000, Video: hi10pVideo, AudioStreams: aacAudio},
		Client:         global10BitClient,
		AllowTranscode: true,
	})
	if err != nil || pMKV.Tier != TierWindowTranscode || pMKV.VideoAction != TrackActionTranscode {
		t.Fatalf("MKV Hi10P without h264 VideoConstraint must transcode: got (%+v, %v)", pMKV, err)
	}

	// 3. VideoConstraints["h264"] with MaxBitDepth == 0 (only dims set) must STILL force transcode.
	dimsOnlyClient := global10BitClient
	dimsOnlyClient.VideoConstraints = map[string]CodecConstraint{
		"h264": {MaxWidth: 3840, MaxHeight: 2160},
	}
	pDimsOnly, err := Plan(PlanRequest{
		Asset:          AssetDescriptor{AssetID: 3, Container: "mp4", DurationMS: 120_000, Video: hi10pVideo, AudioStreams: aacAudio},
		Client:         dimsOnlyClient,
		AllowTranscode: true,
	})
	if err != nil || pDimsOnly.Tier != TierWindowTranscode {
		t.Fatalf("MP4 Hi10P with MaxBitDepth=0 h264 constraint must transcode: got (%+v, %v)", pDimsOnly, err)
	}

	// 4. Explicit VideoConstraints["h264"].MaxBitDepth >= 10 permits Direct Play / CMAF Remux.
	explicitHi10PClient := global10BitClient
	explicitHi10PClient.VideoConstraints = map[string]CodecConstraint{
		"h264": {MaxWidth: 3840, MaxHeight: 2160, MaxBitDepth: 10},
	}
	pAllowed, err := Plan(PlanRequest{
		Asset:          AssetDescriptor{AssetID: 4, Container: "mp4", DurationMS: 120_000, Video: hi10pVideo, AudioStreams: aacAudio},
		Client:         explicitHi10PClient,
		AllowTranscode: true,
	})
	if err != nil || pAllowed.Tier != TierDirectPlay {
		t.Fatalf("MP4 Hi10P with explicit MaxBitDepth=10 should Direct Play: got (%+v, %v)", pAllowed, err)
	}
}
