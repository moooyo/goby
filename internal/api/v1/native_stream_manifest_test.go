package apiv1

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/segcache"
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
		if m.AudioTracks[0].Index != 1 || !m.AudioTracks[0].IsDefault || !strings.Contains(m.AudioTracks[0].SegmentURLTemplate, "/remux/audio-1/seg/{index}.m4s") {
			t.Fatalf("AudioTracks[0] = %+v", m.AudioTracks[0])
		}
		if m.AudioTracks[1].Index != 2 || m.AudioTracks[1].IsDefault || !strings.Contains(m.AudioTracks[1].SegmentURLTemplate, "/remux/audio-2/seg/{index}.m4s") {
			t.Fatalf("AudioTracks[1] = %+v", m.AudioTracks[1])
		}
		if !strings.Contains(m.VideoVariants[0].InitURL, "/remux/video/init.mp4") || !strings.Contains(m.VideoVariants[0].SeekURLTemplate, "/remux/video/seg/at.m4s?from_ms={ms}") {
			t.Fatalf("VideoVariants[0] = %+v", m.VideoVariants[0])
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
		if !strings.Contains(m.AudioTracks[2].SegmentURLTemplate, "/hybrid/audio-aac-c2-a3/audio/audio-3/seg/{index}.m4s") {
			t.Fatalf("expected DTS track 3 encoded as /hybrid/audio-aac-c2-a3/audio/audio-3/seg/{index}.m4s, got %q", m.AudioTracks[2].SegmentURLTemplate)
		}
		if !strings.Contains(m.VideoVariants[0].InitURL, "/transcode/") || !strings.Contains(m.VideoVariants[0].SegmentURLTemplate, "/seg/{index}.m4s") || !strings.Contains(m.VideoVariants[0].SeekURLTemplate, "/seg/at.m4s?from_ms={ms}") {
			t.Fatalf("unexpected deterministic-grid VideoVariants[0]: %+v", m.VideoVariants[0])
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

func TestRFC6381CodecStrings(t *testing.T) {
	cases := []struct {
		name     string
		target   string
		asset    catalog.MediaAsset
		bitDepth int
		height   int
		want     string
	}{
		{
			name:     "HEVC 10-bit 2160p",
			target:   "hevc",
			bitDepth: 10,
			height:   2160,
			want:     "hvc1.2.4.L150.B0",
		},
		{
			name:     "HEVC 10-bit 1080p",
			target:   "h265",
			bitDepth: 10,
			height:   1080,
			want:     "hvc1.2.4.L120.B0",
		},
		{
			name:     "HEVC 8-bit 2160p",
			target:   "hevc",
			bitDepth: 8,
			height:   2160,
			want:     "hvc1.1.6.L150.90",
		},
		{
			name:     "HEVC 8-bit 1080p",
			target:   "hevc",
			bitDepth: 8,
			height:   1080,
			want:     "hvc1.1.6.L120.90",
		},
		{
			name:     "AV1 10-bit 2160p",
			target:   "av1",
			bitDepth: 10,
			height:   2160,
			want:     "av01.0.12M.10",
		},
		{
			name:     "AV1 10-bit 1080p",
			target:   "av1",
			bitDepth: 10,
			height:   1080,
			want:     "av01.0.08M.10",
		},
		{
			name:     "AV1 8-bit 2160p",
			target:   "av1",
			bitDepth: 8,
			height:   2160,
			want:     "av01.0.12M.08",
		},
		{
			name:     "AV1 8-bit 1080p",
			target:   "av1",
			bitDepth: 8,
			height:   1080,
			want:     "av01.0.04M.08",
		},
		{
			name:     "H264 2160p",
			target:   "h264",
			bitDepth: 8,
			height:   2160,
			want:     "avc1.640033",
		},
		{
			name:     "H264 1080p",
			target:   "avc",
			bitDepth: 8,
			height:   1080,
			want:     "avc1.640028",
		},
		{
			name:   "copy inherits source 10-bit 2160p HEVC",
			target: "copy",
			asset: catalog.MediaAsset{
				Streams: []catalog.MediaStream{
					{Kind: "video", StreamIndex: 0, Codec: "hevc", BitDepth: 10, Width: 3840, Height: 2160},
				},
			},
			want: "hvc1.2.4.L150.B0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			if tc.target == "copy" {
				variants := playback.BuildVideoVariantLadder(playback.BuildAssetDescriptor(tc.asset), playback.MediaPlan{
					Tier:             playback.TierCMAFRemux,
					TargetVideoCodec: "copy",
					TargetBitDepth:   tc.bitDepth,
					TargetHeight:     tc.height,
				})
				if len(variants) != 1 {
					t.Fatalf("expected 1 remux variant, got %+v", variants)
				}
				got = variants[0].Codec
			} else {
				got = playback.RFC6381VideoCodec(tc.target, tc.bitDepth, tc.height)
			}
			if got != tc.want {
				t.Fatalf("RFC6381VideoCodec(%q, bd=%d, h=%d) = %q, want %q", tc.target, tc.bitDepth, tc.height, got, tc.want)
			}
		})
	}

	flacAsset := catalog.MediaAsset{
		Streams: []catalog.MediaStream{
			{Kind: "audio", StreamIndex: 0, Codec: "flac", Channels: 2},
		},
	}
	if got := playback.RFC6381AudioCodec("flac"); got != "fLaC" {
		t.Fatalf("RFC6381AudioCodec(flac) = %q, want %q", got, "fLaC")
	}
	if got := playback.SelectedAudioRFC6381Codec(playback.BuildAssetDescriptor(flacAsset), playback.MediaPlan{
		SelectedAudioIdx: 0,
		TargetAudioCodec: "copy",
	}); got != "fLaC" {
		t.Fatalf("SelectedAudioRFC6381Codec(copy from flac) = %q, want %q", got, "fLaC")
	}
}

func TestBuildNativeStreamManifestAudioOnlyAnd10BitVideo(t *testing.T) {
	t.Run("audio-only FLAC remux omits Video and VideoVariants and emits fLaC", func(t *testing.T) {
		audioAsset := catalog.MediaAsset{
			ID:         77,
			BitrateBPS: 1_411_200,
			DurationMS: 240_000,
			Streams: []catalog.MediaStream{
				{Kind: "audio", StreamIndex: 0, Codec: "flac", Channels: 2, Language: "und", Title: "Stereo FLAC"},
			},
		}
		client := playback.ClientCapability{
			AudioCodecs:      []string{"flac", "aac"},
			MaxAudioChannels: 2,
		}
		plan := playback.MediaPlan{
			Tier:             playback.TierCMAFRemux,
			GridDurationMS:   4000,
			SelectedAudioIdx: 0,
			TargetVideoCodec: "",
			TargetAudioCodec: "flac",
		}
		m := buildNativeStreamManifest(audioAsset, plan, client, "tok-audio", 240_000)
		if m == nil {
			t.Fatal("expected non-nil audio-only manifest")
		}
		if m.Video != nil {
			t.Fatalf("expected Video == nil for audio-only asset, got %+v", m.Video)
		}
		if len(m.VideoVariants) != 0 {
			t.Fatalf("expected no VideoVariants for audio-only asset, got %+v", m.VideoVariants)
		}
		if m.Audio == nil {
			t.Fatal("expected non-nil Audio track")
		}
		if m.Audio.Codec != "fLaC" {
			t.Fatalf("Audio.Codec = %q, want %q", m.Audio.Codec, "fLaC")
		}
		if len(m.AudioTracks) != 1 || m.AudioTracks[0].Codec != "fLaC" {
			t.Fatalf("AudioTracks = %+v, want single fLaC track", m.AudioTracks)
		}
	})

	t.Run("audio-only window transcode omits Video even if TargetVideoCodec is populated", func(t *testing.T) {
		audioAsset := catalog.MediaAsset{
			ID:         78,
			BitrateBPS: 1_411_200,
			DurationMS: 180_000,
			Streams: []catalog.MediaStream{
				{Kind: "audio", StreamIndex: 0, Codec: "flac", Channels: 2},
			},
		}
		client := playback.ClientCapability{
			AudioCodecs:      []string{"aac"},
			MaxAudioChannels: 2,
		}
		plan := playback.MediaPlan{
			Tier:             playback.TierWindowTranscode,
			ProfileHash:      "audio-only",
			AudioProfileHash: playback.EncodeAudioProfileToken("aac", 2, 0),
			GridDurationMS:   4000,
			SelectedAudioIdx: 0,
			TargetVideoCodec: "h264",
			TargetAudioCodec: "aac",
			TargetChannels:   2,
		}
		m := buildNativeStreamManifest(audioAsset, plan, client, "tok-audio", 180_000)
		if m == nil {
			t.Fatal("expected non-nil audio-only manifest")
		}
		if m.Video != nil || len(m.VideoVariants) != 0 {
			t.Fatalf("expected no video fields for audio-only transcode, got Video=%+v Variants=%+v", m.Video, m.VideoVariants)
		}
		if m.Audio == nil || m.Audio.Codec != "mp4a.40.2" {
			t.Fatalf("Audio = %+v, want mp4a.40.2", m.Audio)
		}
	})

	t.Run("4K 10-bit HEVC transcode emits per-rung RFC 6381 codec strings", func(t *testing.T) {
		uhdAsset := catalog.MediaAsset{
			ID:         99,
			BitrateBPS: 40_000_000,
			DurationMS: 5_400_000,
			Streams: []catalog.MediaStream{
				{Kind: "video", StreamIndex: 0, Codec: "hevc", BitDepth: 10, Width: 3840, Height: 2160},
				{Kind: "audio", StreamIndex: 1, Codec: "aac", Channels: 2},
			},
		}
		client := playback.ClientCapability{
			VideoCodecs:      []string{"hevc"},
			AudioCodecs:      []string{"aac"},
			MaxAudioChannels: 2,
			Supports10Bit:    true,
		}
		primaryProfile := playback.EncodeVideoProfileToken(playback.ProfileSpec{
			Label:           "2160p-20m",
			VideoCodec:      "hevc",
			TargetWidth:     3840,
			TargetHeight:    2160,
			VideoBitrateBPS: 20_000_000,
			TargetBitDepth:  10,
			BurnSubtitleIdx: -1,
		})
		plan := playback.MediaPlan{
			Tier:             playback.TierWindowTranscode,
			ProfileHash:      primaryProfile,
			AudioProfileHash: playback.EncodeAudioProfileToken("aac", 2, 1),
			GridDurationMS:   4000,
			SelectedAudioIdx: 1,
			TargetVideoCodec: "hevc",
			TargetAudioCodec: "aac",
			TargetWidth:      3840,
			TargetHeight:     2160,
			TargetBitrateBPS: 20_000_000,
			TargetBitDepth:   10,
			TargetChannels:   2,
		}
		m := buildNativeStreamManifest(uhdAsset, plan, client, "tok-uhd", 5_400_000)
		if m == nil || m.Video == nil {
			t.Fatalf("expected non-nil manifest with Video, got %+v", m)
		}
		if m.Video.Codec != "hvc1.2.4.L150.B0" {
			t.Fatalf("Video.Codec = %q, want %q", m.Video.Codec, "hvc1.2.4.L150.B0")
		}
		if len(m.VideoVariants) < 2 {
			t.Fatalf("expected multiple ABR rungs, got %+v", m.VideoVariants)
		}
		if m.VideoVariants[0].Codec != "hvc1.2.4.L150.B0" {
			t.Fatalf("primary variant codec = %q, want hvc1.2.4.L150.B0", m.VideoVariants[0].Codec)
		}
		if m.VideoVariants[1].Height <= 1080 && m.VideoVariants[1].Codec != "hvc1.2.4.L120.B0" {
			t.Fatalf("1080p variant codec = %q, want hvc1.2.4.L120.B0", m.VideoVariants[1].Codec)
		}
	})
}

func TestNativeTranscodePrimaryAudioUsesApprovedCopy(t *testing.T) {
	asset := catalog.MediaAsset{ID: 9, Container: "mp4", Streams: []catalog.MediaStream{{Kind: "audio", StreamIndex: 1, Codec: "aac", Channels: 2}}}
	plan := playback.MediaPlan{Tier: playback.TierWindowTranscode, AudioAction: playback.TrackActionCopy, SelectedAudioIdx: 1, TargetAudioCodec: "aac", AudioProfileHash: "audio-aac-c2-a1"}
	m := buildNativeStreamManifest(asset, plan, playback.ClientCapability{AudioCodecs: []string{"aac"}}, "test", 8000)
	if m.Audio == nil || len(m.AudioTracks) != 1 || m.Audio.SegmentURLTemplate != m.AudioTracks[0].SegmentURLTemplate || !strings.Contains(m.Audio.InitURL, "/remux/audio-1/") {
		t.Fatalf("primary track unexpectedly re-encoded: %+v", m)
	}
}

func TestSignItemDetailPreservesSharedEntities(t *testing.T) {
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: bytes.Repeat([]byte("k"), 32)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Now:    func() time.Time { return time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	h := NewHandler(Config{MediaPlane: mpSvc, TicketTTL: 5 * time.Minute})

	// Shared immutable DetailCache snapshot template.
	shared := catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{
			ID:              101,
			LibraryID:       1,
			Title:           "Dune",
			PosterBlobKey:   "blob-poster-101",
			BackdropBlobKey: "blob-backdrop-101",
		},
		Entities: []catalog.EntityCredit{
			{EntityID: 1, Kind: "person", Name: "Actor A", ImageBlobKey: "blob-actor-1"},
			{EntityID: 2, Kind: "person", Name: "Actor B"},
		},
	}

	const workers = 8
	urls := make([]string, workers)
	var wg sync.WaitGroup
	for i := range workers {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each caller gets a shallow copy sharing shared.Entities, matching DetailCache.Get.
			cp := shared
			p := identity.Principal{
				User:      identity.User{ID: int64(idx + 1), PolicyVersion: 1, AuthGen: 1},
				SessionID: int64(100 + idx),
			}
			h.signItemDetail(p, &cp)
			if cp.Entities[0].ImageURL == "" {
				t.Errorf("worker %d: expected signed entity ImageURL", idx)
				return
			}
			if cp.Entities[1].ImageURL != "" {
				t.Errorf("worker %d: unexpected ImageURL for entity without blob key: %q", idx, cp.Entities[1].ImageURL)
				return
			}
			urls[idx] = cp.Entities[0].ImageURL
		}()
	}
	wg.Wait()

	if shared.Entities[0].ImageURL != "" {
		t.Fatalf("shared immutable Entities slice was mutated: %q", shared.Entities[0].ImageURL)
	}
	if urls[0] == "" || urls[1] == "" || urls[0] == urls[1] {
		t.Fatalf("expected distinct per-principal signed URLs, got u0=%q u1=%q", urls[0], urls[1])
	}
}

func TestPopulateInlineInitSegmentsWarmAndCold(t *testing.T) {
	ctx := context.Background()
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: bytes.Repeat([]byte("k"), 32)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	segStore, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer segStore.Close()

	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:         signer,
		Segments:       segStore,
		GridDurationMS: 4000,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	defer mpSvc.Close()

	asset := catalog.MediaAsset{
		ID:            77,
		MediaRevision: 2,
		Container:     "mkv",
		DurationMS:    120_000,
		Streams: []catalog.MediaStream{
			{Kind: "video", StreamIndex: 0, Codec: "h264", Width: 1920, Height: 1080},
			{Kind: "audio", StreamIndex: 1, Codec: "aac", Channels: 2, Language: "eng"},
		},
	}
	plan := playback.MediaPlan{
		Tier:             playback.TierCMAFRemux,
		ProfileHash:      "cmaf-remux",
		GridDurationMS:   4000,
		SelectedAudioIdx: 1,
		TargetVideoCodec: "h264",
		TargetAudioCodec: "aac",
		TargetChannels:   2,
	}
	client := playback.ClientCapability{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}

	// Cold cache: InitMP4B64 remains empty (omitted).
	cold := buildNativeStreamManifest(asset, plan, client, "tok", 120_000)
	populateInlineInitSegments(ctx, mpSvc, cold, asset, plan, false, 0, 0)
	if cold.Video.InitMP4B64 != "" || cold.Audio.InitMP4B64 != "" || cold.VideoVariants[0].InitMP4B64 != "" || cold.AudioTracks[0].InitMP4B64 != "" {
		t.Fatalf("expected empty InitMP4B64 on cold cache, got %+v", cold)
	}

	// Warm segcache with video and audio init.mp4 segments -> both are inlined as base64.
	videoInit := []byte("\x00\x00\x00\x18ftypiso6\x00\x00\x00\x00moov-vid")
	audioInit := []byte("\x00\x00\x00\x18ftypiso6\x00\x00\x00\x00moov-aud")
	tl := segcache.Timeline{GridMS: 4000, Natural: true}
	if err := segStore.Put(ctx, segcache.SegmentKey{Timeline: tl, AssetID: 77, MediaRevision: 2, ProfileHash: "cmaf-remux", Track: "video", Index: -1}, videoInit); err != nil {
		t.Fatalf("Put(video init): %v", err)
	}
	if err := segStore.Put(ctx, segcache.SegmentKey{Timeline: tl, AssetID: 77, MediaRevision: 2, ProfileHash: "cmaf-remux", Track: "audio-1", Index: -1}, audioInit); err != nil {
		t.Fatalf("Put(audio init): %v", err)
	}

	warm := buildNativeStreamManifest(asset, plan, client, "tok", 120_000)
	populateInlineInitSegments(ctx, mpSvc, warm, asset, plan, false, 0, 0)
	wantVidB64 := base64.StdEncoding.EncodeToString(videoInit)
	wantAudB64 := base64.StdEncoding.EncodeToString(audioInit)
	if warm.Video.InitMP4B64 != wantVidB64 || warm.VideoVariants[0].InitMP4B64 != wantVidB64 {
		t.Fatalf("video InitMP4B64 mismatch: video=%q variant=%q want=%q", warm.Video.InitMP4B64, warm.VideoVariants[0].InitMP4B64, wantVidB64)
	}
	if warm.Audio.InitMP4B64 != wantAudB64 || warm.AudioTracks[0].InitMP4B64 != wantAudB64 {
		t.Fatalf("audio InitMP4B64 mismatch: audio=%q track=%q want=%q", warm.Audio.InitMP4B64, warm.AudioTracks[0].InitMP4B64, wantAudB64)
	}
}

type memSubDedupCatalogRepo struct {
	catalog.UnimplementedRepository
	details map[int64]*catalog.ItemDetail
}

func (r *memSubDedupCatalogRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie}}, nil
}

func (r *memSubDedupCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	d, ok := r.details[itemID]
	if !ok {
		return nil, catalog.ErrNotFound
	}
	return d, nil
}

func TestHandleCreatePlaybackSessionSubtitleExtractDedup(t *testing.T) {
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: bytes.Repeat([]byte("s"), 32)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{Signer: signer})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	defer func() { _ = mpSvc.Close() }()

	repo := &memSubDedupCatalogRepo{
		details: map[int64]*catalog.ItemDetail{
			401: {
				ItemSummary: catalog.ItemSummary{ID: 401, LibraryID: 1, Kind: catalog.KindMovie, Title: "Anime MKV", DurationMS: 1_440_000},
				Versions: []catalog.MediaVersion{{
					ID: 4010, ItemID: 401, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 601, VersionID: 4010, LibraryID: 1, RelPath: "movies/anime.mkv",
						FileSize: 100 << 20, Container: "mkv", DurationMS: 1_440_000, MediaRevision: 1, Status: "active",
						Streams: []catalog.MediaStream{
							{StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn", IsDefault: true},
							{StreamIndex: 2, Kind: "subtitle", Codec: "ass", Language: "eng", IsDefault: true},
							{StreamIndex: 3, Kind: "subtitle", Codec: "subrip", Language: "zho"},
						},
					}},
				}},
			},
			402: {
				ItemSummary: catalog.ItemSummary{ID: 402, LibraryID: 1, Kind: catalog.KindMovie, Title: "MovText MP4", DurationMS: 1_440_000},
				Versions: []catalog.MediaVersion{{
					ID: 4020, ItemID: 402, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 602, VersionID: 4020, LibraryID: 1, RelPath: "movies/movtext.mp4",
						FileSize: 100 << 20, Container: "mp4", DurationMS: 1_440_000, MediaRevision: 1, Status: "active",
						Streams: []catalog.MediaStream{
							{StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true},
							{StreamIndex: 2, Kind: "subtitle", Codec: "mov_text", Language: "eng", IsDefault: true},
						},
					}},
				}},
			},
		},
	}
	catSvc := catalog.NewService(repo)

	enqueued := make(map[int64][]int)
	h := NewHandler(Config{
		NodeID:     "node-sub-dedup",
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		OnEmbeddedSubtitlesNeeded: func(_, _, assetID int64, _ string, _ int32, streamIndices []int) {
			enqueued[assetID] = append([]int(nil), streamIndices...)
		},
		Now: func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) },
	})
	defer func() { _ = h.Close() }()

	principal := identity.Principal{
		SessionID: 1,
		User:      identity.User{ID: 7, Role: identity.RoleAdmin, AllowTranscode: true},
	}

	subIdx2 := 2
	// 1. MKV with live subtitle URLs for embedded ASS + SRT (external/client ASS delivery): must NOT enqueue KindSubtitleExtract.
	resp, err := h.handleCreatePlaybackSession(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/v1/playback/sessions", nil),
		principal,
		CreatePlaybackSessionRequest{
			ItemID:          401,
			PreferredSubIdx: &subIdx2,
			Client: playback.ClientCapability{
				Containers:  []string{"mkv", "mp4", "cmaf"},
				VideoCodecs: []string{"h264"},
				AudioCodecs: []string{"aac"},
				ClientASS:   true,
				ClientVTT:   true,
			},
		},
	)
	if err != nil {
		t.Fatalf("handleCreatePlaybackSession(MKV live): %v", err)
	}
	if resp.SelectedSubIdx != 2 || resp.SubtitleDelivery == playback.SubtitleBurnIn {
		t.Fatalf("expected selected sub 2 with non-burn-in delivery, got idx=%d delivery=%q", resp.SelectedSubIdx, resp.SubtitleDelivery)
	}
	if len(resp.SubtitleTracks) != 2 || !strings.Contains(resp.SubtitleTracks[0].URL, "/sub/2/sub.ass") {
		t.Fatalf("expected live /sub/2/sub.ass URL, got %+v", resp.SubtitleTracks)
	}
	if got := enqueued[601]; len(got) != 0 {
		t.Fatalf("MKV with live subtitle URLs unexpectedly enqueued KindSubtitleExtract for streams %v", got)
	}

	// 2. MKV when client requires burn-in for selected ASS track 2: MUST enqueue stream 2 (not stream 3).
	respBurn, err := h.handleCreatePlaybackSession(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/v1/playback/sessions", nil),
		principal,
		CreatePlaybackSessionRequest{
			ItemID:          401,
			PreferredSubIdx: &subIdx2,
			Client: playback.ClientCapability{
				Containers:  []string{"mp4", "cmaf"},
				VideoCodecs: []string{"h264"},
				AudioCodecs: []string{"aac"},
				ClientASS:   false,
				ClientVTT:   false,
			},
		},
	)
	if err != nil {
		t.Fatalf("handleCreatePlaybackSession(MKV burn-in): %v", err)
	}
	if respBurn.SubtitleDelivery != playback.SubtitleBurnIn {
		t.Fatalf("expected burn-in delivery when client lacks ASS/VTT support, got %q", respBurn.SubtitleDelivery)
	}
	if got := enqueued[601]; !slices.Equal(got, []int{2}) {
		t.Fatalf("MKV burn-in enqueued streams = %v, want [2]", got)
	}

	// 3. MP4 with embedded mov_text (no live URL): MUST still enqueue KindSubtitleExtract for stream 2.
	if _, err := h.handleCreatePlaybackSession(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/v1/playback/sessions", nil),
		principal,
		CreatePlaybackSessionRequest{
			ItemID: 402,
			Client: playback.ClientCapability{
				Containers:  []string{"mp4", "cmaf"},
				VideoCodecs: []string{"h264"},
				AudioCodecs: []string{"aac"},
			},
		},
	); err != nil {
		t.Fatalf("handleCreatePlaybackSession(MP4 mov_text): %v", err)
	}
	if got := enqueued[602]; !slices.Equal(got, []int{2}) {
		t.Fatalf("MP4 mov_text enqueued streams = %v, want [2]", got)
	}
}
