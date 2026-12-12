package playback

import (
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestBuildAssetDescriptorDetectsDVAndHDRConsistently(t *testing.T) {
	desc := BuildAssetDescriptor(catalog.MediaAsset{
		ID:            42,
		MediaRevision: 3,
		Container:     "mkv",
		DurationMS:    7_200_000,
		BitrateBPS:    25_000_000,
		Streams: []catalog.MediaStream{
			{
				StreamIndex:   0,
				Kind:          "video",
				Codec:         "hevc",
				BitDepth:      10,
				Width:         3840,
				Height:        2160,
				DVProfile:     8,
				ColorTransfer: "unknown",
			},
			{
				StreamIndex: 1,
				Kind:        "audio",
				Codec:       "eac3",
				Channels:    6,
				Language:    "eng",
				IsDefault:   true,
			},
			{
				StreamIndex: 2,
				Kind:        "subtitle",
				Codec:       "ass",
				Language:    "zho",
				BlobKey:     "blob-sub-1",
			},
		},
	})

	if desc.Video == nil || !desc.Video.DolbyVision || !desc.Video.HDR {
		t.Fatalf("expected DolbyVision + HDR=true when DVProfile=8, got %+v", desc.Video)
	}
	if len(desc.AudioStreams) != 1 || desc.AudioStreams[0].Codec != "eac3" {
		t.Fatalf("unexpected audio streams: %+v", desc.AudioStreams)
	}
	if len(desc.Subtitles) != 1 || !desc.Subtitles[0].IsExternal {
		t.Fatalf("expected subtitle with BlobKey to be marked external: %+v", desc.Subtitles)
	}
}

func TestBuildTicketClaimsAppliesUserBitrateCapAndBurnInProfile(t *testing.T) {
	principal := identity.Principal{
		SessionID: 99,
		User: identity.User{
			ID:             7,
			PolicyVersion:  2,
			AuthGen:        5,
			AllowTranscode: true,
			AllowDownload:  false,
			MaxBitrateBPS:  8_000_000,
		},
	}
	plan := MediaPlan{
		Tier:             TierWindowTranscode,
		ProfileHash:      "prof-burn-1",
		TargetWidth:      1920,
		TargetHeight:     1080,
		TargetBitrateBPS: 12_000_000,
		SubtitleDelivery: SubtitleBurnIn,
	}

	claims := BuildTicketClaims(principal, 101, 4, plan, true, "/media/v1/assets/101/")
	if claims.AllowDirect || !claims.AllowTranscode || claims.AllowDownload {
		t.Fatalf("unexpected grant flags: %+v", claims)
	}
	if claims.MaxBitrateBPS != 8_000_000 {
		t.Fatalf("MaxBitrateBPS = %d, want user cap 8000000", claims.MaxBitrateBPS)
	}
	if claims.AllowedProfile != "prof-burn-1" {
		t.Fatalf("AllowedProfile = %q, want prof-burn-1", claims.AllowedProfile)
	}
	if claims.AllowedPrefix != "/media/v1/assets/101/" {
		t.Fatalf("AllowedPrefix = %q", claims.AllowedPrefix)
	}
}
