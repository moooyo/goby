package playback

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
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
				DVBLCompatID:  2,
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

	if desc.Video == nil || !desc.Video.DolbyVision || !desc.Video.HDR || desc.Video.DVProfile != 8 || desc.Video.DVBLCompatID != 2 {
		t.Fatalf("expected DolbyVision + HDR=true + DVProfile=8 + DVBLCompatID=2, got %+v", desc.Video)
	}
	if hasHDR10CompatibleBaseLayer(*desc.Video) {
		t.Fatalf("DV Profile 8.2 (DVBLCompatID=2) must NOT be classified as HDR10-compatible")
	}
	desc84 := BuildAssetDescriptor(catalog.MediaAsset{
		ID: 43,
		Streams: []catalog.MediaStream{{
			StreamIndex:  0,
			Kind:         "video",
			Codec:        "hevc",
			BitDepth:     10,
			DVProfile:    8,
			DVBLCompatID: 4,
		}},
	})
	if desc84.Video == nil || desc84.Video.DVBLCompatID != 4 || hasHDR10CompatibleBaseLayer(*desc84.Video) {
		t.Fatalf("DV Profile 8.4 (DVBLCompatID=4) must preserve compat ID and NOT be HDR10-compatible: %+v", desc84.Video)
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
	if claims.AllowDirect || !claims.AllowTranscode || claims.AllowDownload || !claims.FixedAudioGrid {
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

	// Verify GridMS propagation and AllowTranscode policy clamp (request cannot broaden user policy).
	plan.GridDurationMS = 2000
	principal.User.AllowTranscode = false
	clamped := BuildTicketClaims(principal, 101, 4, plan, true, "/media/v1/assets/101/")
	if clamped.GridMS != 2000 {
		t.Fatalf("GridMS = %d, want 2000", clamped.GridMS)
	}
	if clamped.AllowTranscode {
		t.Fatalf("expected BuildTicketClaims to clamp AllowTranscode=false when principal.User.AllowTranscode=false")
	}
}

type stubCatalogRepo struct {
	catalog.UnimplementedRepository
	details map[int64]*catalog.ItemDetail
}

func (r *stubCatalogRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie}}, nil
}

func (r *stubCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	d, ok := r.details[itemID]
	if !ok {
		return nil, catalog.ErrNotFound
	}
	return d, nil
}

type stubTicketMinter struct {
	err    error
	minted []ticket.Claims
	failOn int64
}

func (m *stubTicketMinter) MintAssetTicket(claims ticket.Claims, _ time.Duration) (string, string, error) {
	if m.err != nil && (m.failOn == 0 || m.failOn == claims.AssetID) {
		return "", "", m.err
	}
	m.minted = append(m.minted, claims)
	return fmt.Sprintf("tok-a%d-p%d-g%d", claims.AssetID, claims.PlaybackID, claims.GridMS), claims.AllowedPrefix, nil
}

func newTestFacade(t *testing.T, details map[int64]*catalog.ItemDetail, ps *playstate.Service, minter *stubTicketMinter) *SessionFacade {
	t.Helper()
	catSvc := catalog.NewService(&stubCatalogRepo{details: details})
	return NewSessionFacade(FacadeConfig{
		Catalog:        catSvc,
		Playstate:      ps,
		Tickets:        minter,
		Diagnostics:    NewDecisionLog(32),
		GridDurationMS: 4000,
		Now:            func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) },
	})
}

func mkTestAsset(id, verID int64, container, codec string, w, h, bd int, durMS int64, audio []catalog.MediaStream, subs []catalog.MediaStream) catalog.MediaAsset {
	streams := []catalog.MediaStream{
		{AssetID: id, StreamIndex: 0, Kind: "video", Codec: codec, Width: int32(w), Height: int32(h), BitDepth: int16(bd)},
	}
	for _, a := range audio {
		a.AssetID = id
		streams = append(streams, a)
	}
	for _, s := range subs {
		s.AssetID = id
		streams = append(streams, s)
	}
	return catalog.MediaAsset{
		ID:            id,
		VersionID:     verID,
		LibraryID:     1,
		RelPath:       fmt.Sprintf("movies/asset-%d.%s", id, container),
		Container:     container,
		DurationMS:    durMS,
		BitrateBPS:    12_000_000,
		MediaRevision: 1,
		Status:        "active",
		ProbeSource:   "rust",
		Streams:       streams,
	}
}

func TestRFCv6E1AutoSelectionPinBindingAndAllSourcesBothOrders(t *testing.T) {
	ctx := context.Background()
	const itemID int64 = 1001
	engAAC := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true}}
	asset4K := mkTestAsset(501, 11, "mkv", "hevc", 3840, 2160, 10, 600_000, engAAC, nil)
	asset1080 := mkTestAsset(502, 12, "mp4", "h264", 1920, 1080, 8, 600_500, engAAC, nil)

	h264OnlyClient := ClientCapability{
		Containers:       []string{"mp4"},
		VideoCodecs:      []string{"h264"},
		AudioCodecs:      []string{"aac"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    20_000_000,
		MaxAudioChannels: 2,
	}
	hevc4KClient := ClientCapability{
		Containers:       []string{"mp4", "mkv"},
		VideoCodecs:      []string{"h264", "hevc"},
		AudioCodecs:      []string{"aac"},
		MaxWidth:         3840,
		MaxHeight:        2160,
		MaxBitrateBPS:    40_000_000,
		MaxAudioChannels: 6,
		Supports10Bit:    true,
	}

	userNoTC := identity.Principal{
		SessionID: 77,
		User:      identity.User{ID: 7, AllowTranscode: false},
	}
	userAllowTC := identity.Principal{
		SessionID: 77,
		User:      identity.User{ID: 7, AllowTranscode: true},
	}
	access := catalog.UserAccess{UserID: 7, AllLibraries: true}

	orders := []struct {
		name     string
		versions []catalog.MediaVersion
	}{
		{
			name: "4K_default_first_then_1080p_alt",
			versions: []catalog.MediaVersion{
				{ID: 11, ItemID: itemID, Label: "4K REMUX", IsDefault: true, Assets: []catalog.MediaAsset{asset4K}},
				{ID: 12, ItemID: itemID, Label: "1080p H.264", IsDefault: false, Assets: []catalog.MediaAsset{asset1080}},
			},
		},
		{
			name: "1080p_alt_first_then_4K_default",
			versions: []catalog.MediaVersion{
				{ID: 12, ItemID: itemID, Label: "1080p H.264", IsDefault: false, Assets: []catalog.MediaAsset{asset1080}},
				{ID: 11, ItemID: itemID, Label: "4K REMUX", IsDefault: true, Assets: []catalog.MediaAsset{asset4K}},
			},
		},
	}

	for _, ord := range orders {
		t.Run(ord.name, func(t *testing.T) {
			detail := &catalog.ItemDetail{
				ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, Title: "E1 Movie", DurationMS: 600_000},
				Versions:    ord.versions,
			}

			// 1. Single-source Auto with AllowTranscode=false picks compatible 1080p H.264 and mints only 1 ticket.
			minter := &stubTicketMinter{}
			fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, nil, minter)
			got, err := fac.PlanSingle(ctx, SingleSessionRequest{
				Protocol:  "native",
				Principal: userNoTC,
				Access:    access,
				ItemID:    itemID,
				Client:    h264OnlyClient,
			})
			if err != nil {
				t.Fatalf("PlanSingle Auto (AllowTranscode=false): %v", err)
			}
			if got.Asset.ID != asset1080.ID || got.Plan.Tier != TierDirectPlay {
				t.Fatalf("expected compatible 1080p asset %d TierDirectPlay, got asset %d tier %s", asset1080.ID, got.Asset.ID, got.Plan.Tier)
			}
			if len(minter.minted) != 1 || minter.minted[0].AssetID != asset1080.ID {
				t.Fatalf("expected exactly 1 minted ticket for winner, got %+v", minter.minted)
			}
			if len(got.Rejections) != 1 || got.Rejections[0].AssetID != asset4K.ID {
				t.Fatalf("expected 4K rejection recorded, got %+v", got.Rejections)
			}

			// 2. Single-source Auto with AllowTranscode=true still prefers compatible 1080p over transcoding 4K!
			gotAllow, err := fac.PlanSingle(ctx, SingleSessionRequest{
				Protocol:  "native",
				Principal: userAllowTC,
				Access:    access,
				ItemID:    itemID,
				Client:    h264OnlyClient,
			})
			if err != nil || gotAllow.Asset.ID != asset1080.ID || gotAllow.Plan.Tier != TierDirectPlay {
				t.Fatalf("expected Auto with AllowTranscode=true to prefer compatible 1080p DirectPlay, got (%+v, %v)", gotAllow, err)
			}

			// 3. 4K HEVC-capable client keeps default 4K HEVC (stable tie-break favors primary/default).
			got4K, err := fac.PlanSingle(ctx, SingleSessionRequest{
				Protocol:  "native",
				Principal: userNoTC,
				Access:    access,
				ItemID:    itemID,
				Client:    hevc4KClient,
			})
			if err != nil || got4K.Asset.ID != asset4K.ID || got4K.Plan.Tier != TierDirectPlay {
				t.Fatalf("4K HEVC client must keep default 4K asset %d, got (%+v, %v)", asset4K.ID, got4K, err)
			}

			// 4. Explicit pin (AssetID, VersionID, or SelectionPinned) is binding and NEVER switches!
			for _, pinReq := range []SingleSessionRequest{
				{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, AssetID: asset4K.ID, Client: h264OnlyClient},
				{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, VersionID: 11, Client: h264OnlyClient},
				{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, SelectionMode: SelectionPinned, Client: h264OnlyClient},
			} {
				if _, err := fac.PlanSingle(ctx, pinReq); !errors.Is(err, ErrTranscodeDisallowed) {
					t.Fatalf("pinned 4K request must fail with ErrTranscodeDisallowed, got %v", err)
				}
			}

			// 5. All-sources (Emby) skips incompatible 4K candidate and returns surviving 1080p source.
			allRes, err := fac.PlanAllSources(ctx, AllSourcesRequest{
				Protocol:  "emby",
				Principal: userNoTC,
				Access:    access,
				ItemID:    itemID,
				Client:    h264OnlyClient,
			})
			if err != nil {
				t.Fatalf("PlanAllSources: %v", err)
			}
			if len(allRes.Sources) != 1 || allRes.Sources[0].Asset.ID != asset1080.ID {
				t.Fatalf("expected 1 surviving compatible source (%d), got %+v", asset1080.ID, allRes.Sources)
			}
			if len(allRes.Rejections) != 1 || allRes.Rejections[0].AssetID != asset4K.ID {
				t.Fatalf("expected 4K rejection in PlanAllSources, got %+v", allRes.Rejections)
			}

			// 6. All-sources explicit RequestedAssetID pin fails when incompatible.
			if _, err := fac.PlanAllSources(ctx, AllSourcesRequest{
				Protocol:         "emby",
				Principal:        userNoTC,
				Access:           access,
				ItemID:           itemID,
				RequestedAssetID: asset4K.ID,
				Client:           h264OnlyClient,
			}); !errors.Is(err, ErrTranscodeDisallowed) {
				t.Fatalf("PlanAllSources explicit bad asset must fail with ErrTranscodeDisallowed, got %v", err)
			}
		})
	}
}

func TestRFCv6G1EquivalenceGuardrailsNeverSwapEditionsOrDropTracks(t *testing.T) {
	ctx := context.Background()
	const itemID int64 = 1002
	h264Client := ClientCapability{
		Containers:       []string{"mp4"},
		VideoCodecs:      []string{"h264"},
		AudioCodecs:      []string{"aac"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    20_000_000,
		MaxAudioChannels: 2,
		ClientVTT:        true,
	}
	userNoTC := identity.Principal{SessionID: 1, User: identity.User{ID: 1, AllowTranscode: false}}
	access := catalog.UserAccess{UserID: 1, AllLibraries: true}
	engAAC := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true}}

	t.Run("distinct edition labels are never assumed equivalent", func(t *testing.T) {
		detail := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions: []catalog.MediaVersion{
				{ID: 1, ItemID: itemID, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{mkTestAsset(101, 1, "mkv", "hevc", 3840, 2160, 10, 600_000, engAAC, nil)}},
				{ID: 2, ItemID: itemID, Label: "Director's Cut 1080p", IsDefault: false, Assets: []catalog.MediaAsset{mkTestAsset(102, 2, "mp4", "h264", 1920, 1080, 8, 600_000, engAAC, nil)}},
			},
		}
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, nil, &stubTicketMinter{})
		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, Client: h264Client}); !errors.Is(err, ErrTranscodeDisallowed) {
			t.Fatalf("must not silently swap 4K default to Director's Cut, got err=%v", err)
		}
	})

	t.Run("matching edition signature with different quality tags IS equivalent", func(t *testing.T) {
		detail := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions: []catalog.MediaVersion{
				{ID: 1, ItemID: itemID, Label: "Director's Cut 4K", IsDefault: true, Assets: []catalog.MediaAsset{mkTestAsset(101, 1, "mkv", "hevc", 3840, 2160, 10, 600_000, engAAC, nil)}},
				{ID: 2, ItemID: itemID, Label: "Director's Cut 1080p", IsDefault: false, Assets: []catalog.MediaAsset{mkTestAsset(102, 2, "mp4", "h264", 1920, 1080, 8, 600_000, engAAC, nil)}},
			},
		}
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, nil, &stubTicketMinter{})
		got, err := fac.PlanSingle(ctx, SingleSessionRequest{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, Client: h264Client})
		if err != nil || got.Asset.ID != 102 {
			t.Fatalf("same edition Director's Cut 1080p should be selected, got (%+v, %v)", got, err)
		}
	})

	t.Run("duration mismatch rejects mislabeled different cut", func(t *testing.T) {
		detail := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions: []catalog.MediaVersion{
				{ID: 1, ItemID: itemID, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{mkTestAsset(101, 1, "mkv", "hevc", 3840, 2160, 10, 600_000, engAAC, nil)}},
				{ID: 2, ItemID: itemID, Label: "1080p", IsDefault: false, Assets: []catalog.MediaAsset{mkTestAsset(102, 2, "mp4", "h264", 1920, 1080, 8, 720_000, engAAC, nil)}},
			},
		}
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, nil, &stubTicketMinter{})
		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, Client: h264Client}); !errors.Is(err, ErrTranscodeDisallowed) {
			t.Fatalf("must reject duration-mismatched cut, got err=%v", err)
		}
	})

	t.Run("semantic audio remapping resolves alternate language by metadata not stream number", func(t *testing.T) {
		primaryAudio := []catalog.MediaStream{
			{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true},
			{StreamIndex: 2, Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn"},
		}
		altAudioReordered := []catalog.MediaStream{
			{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "ja"}, // ISO-639-1 at index 1!
			{StreamIndex: 2, Kind: "audio", Codec: "aac", Channels: 2, Language: "en", IsDefault: true},
		}
		detail := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions: []catalog.MediaVersion{
				{ID: 1, ItemID: itemID, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{mkTestAsset(101, 1, "mkv", "hevc", 3840, 2160, 10, 600_000, primaryAudio, nil)}},
				{ID: 2, ItemID: itemID, Label: "1080p", IsDefault: false, Assets: []catalog.MediaAsset{mkTestAsset(102, 2, "mp4", "h264", 1920, 1080, 8, 600_000, altAudioReordered, nil)}},
			},
		}
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, nil, &stubTicketMinter{})
		wantJpnOnPrimary := 2
		got, err := fac.PlanSingle(ctx, SingleSessionRequest{
			Protocol:          "native",
			Principal:         userNoTC,
			Access:            access,
			ItemID:            itemID,
			Client:            h264Client,
			PreferredAudioIdx: &wantJpnOnPrimary,
		})
		if err != nil || got.Asset.ID != 102 || got.Plan.SelectedAudioIdx != 1 {
			t.Fatalf("expected semantic remap to alt asset 102 audio idx 1 (jpn), got (%+v, %v)", got, err)
		}
	})

	t.Run("missing alternate language, commentary, or forced/required subtitle rejects alternative", func(t *testing.T) {
		primaryMulti := []catalog.MediaStream{
			{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true},
			{StreamIndex: 2, Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn"},
			{StreamIndex: 3, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Title: "Director Commentary"},
		}
		primarySubs := []catalog.MediaStream{
			{StreamIndex: 4, Kind: "subtitle", Codec: "srt", Language: "zho"},
		}
		detail := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions: []catalog.MediaVersion{
				{ID: 1, ItemID: itemID, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{mkTestAsset(101, 1, "mkv", "hevc", 3840, 2160, 10, 600_000, primaryMulti, primarySubs)}},
				{ID: 2, ItemID: itemID, Label: "1080p", IsDefault: false, Assets: []catalog.MediaAsset{mkTestAsset(102, 2, "mp4", "h264", 1920, 1080, 8, 600_000, engAAC, nil)}},
			},
		}
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, nil, &stubTicketMinter{})

		jpnIdx := 2
		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, Client: h264Client, PreferredAudioIdx: &jpnIdx}); !errors.Is(err, ErrTranscodeDisallowed) {
			t.Fatalf("must reject alt missing jpn audio, got %v", err)
		}
		commIdx := 3
		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, Client: h264Client, PreferredAudioIdx: &commIdx}); !errors.Is(err, ErrTranscodeDisallowed) {
			t.Fatalf("must reject alt missing commentary track, got %v", err)
		}
		subIdx := 4
		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, Client: h264Client, PreferredSubIdx: &subIdx}); !errors.Is(err, ErrTranscodeDisallowed) {
			t.Fatalf("must reject alt missing requested subtitle, got %v", err)
		}

		forcedSubs := []catalog.MediaStream{{StreamIndex: 4, Kind: "subtitle", Codec: "srt", Language: "eng", IsForced: true}}
		detailForced := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions: []catalog.MediaVersion{
				{ID: 1, ItemID: itemID, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{mkTestAsset(101, 1, "mkv", "hevc", 3840, 2160, 10, 600_000, engAAC, forcedSubs)}},
				{ID: 2, ItemID: itemID, Label: "1080p", IsDefault: false, Assets: []catalog.MediaAsset{mkTestAsset(102, 2, "mp4", "h264", 1920, 1080, 8, 600_000, engAAC, nil)}},
			},
		}
		facForced := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detailForced}, nil, &stubTicketMinter{})
		if _, err := facForced.PlanSingle(ctx, SingleSessionRequest{Protocol: "native", Principal: userNoTC, Access: access, ItemID: itemID, Client: h264Client}); !errors.Is(err, ErrTranscodeDisallowed) {
			t.Fatalf("must reject alt missing forced subtitle, got %v", err)
		}
	})
}

func TestRFCv6FacadePolicyClampOwnershipClaimsConcurrencyAndErrors(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	const itemID int64 = 1003
	engAAC := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true}}
	assetHEVC := mkTestAsset(601, 21, "mkv", "hevc", 3840, 2160, 10, 600_000, engAAC, nil)
	assetH264 := mkTestAsset(602, 22, "mp4", "h264", 1920, 1080, 8, 600_000, engAAC, nil)

	h264Client := ClientCapability{
		Containers:       []string{"mp4"},
		VideoCodecs:      []string{"h264"},
		AudioCodecs:      []string{"aac"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    20_000_000,
		MaxAudioChannels: 2,
	}
	access := catalog.UserAccess{UserID: 7, AllLibraries: true}

	t.Run("policy clamp forbids request AllowTranscode=true from broadening user AllowTranscode=false", func(t *testing.T) {
		detail := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions:    []catalog.MediaVersion{{ID: 21, ItemID: itemID, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{assetHEVC}}},
		}
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, nil, &stubTicketMinter{})
		userNoTC := identity.Principal{SessionID: 5, User: identity.User{ID: 7, AllowTranscode: false}}

		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{
			Protocol:       "native",
			Principal:      userNoTC,
			Access:         access,
			ItemID:         itemID,
			Client:         h264Client,
			AllowTranscode: boolPtr(true),
		}); !errors.Is(err, ErrTranscodeDisallowed) {
			t.Fatalf("PlanSingle must clamp AllowTranscode to user policy, got %v", err)
		}

		if _, err := fac.PlanAllSources(ctx, AllSourcesRequest{
			Protocol:       "emby",
			Principal:      userNoTC,
			Access:         access,
			ItemID:         itemID,
			Client:         h264Client,
			AllowTranscode: boolPtr(true),
		}); !errors.Is(err, ErrTranscodeDisallowed) {
			t.Fatalf("PlanAllSources must clamp AllowTranscode to user policy, got %v", err)
		}
	})

	t.Run("PlaybackID, GridMS, Claims exposure, CheckPlaybackConcurrency, and SkipConcurrencyCheck", func(t *testing.T) {
		detail := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions:    []catalog.MediaVersion{{ID: 22, ItemID: itemID, Label: "1080p", IsDefault: true, Assets: []catalog.MediaAsset{assetH264}}},
		}
		ps := playstate.NewService(nil, playstate.Config{NodeID: "test"})
		if _, err := ps.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
			PlaybackID:        9001,
			AuthSessionID:     55,
			UserID:            7,
			ItemID:            itemID,
			AssetID:           assetH264.ID,
			LogicalDurationMS: 600_000,
			Tier:              string(TierDirectPlay),
			MaxActiveSessions: 1,
			StrictAdmission:   true,
			Now:               now,
		}); err != nil {
			t.Fatalf("AdmitPlayback(9001): %v", err)
		}

		minter := &stubTicketMinter{}
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, ps, minter)
		cappedUser := identity.Principal{
			SessionID: 55, // same login session as playback 9001!
			User:      identity.User{ID: 7, AllowTranscode: true, MaxActiveSessions: 1},
		}

		if err := fac.CheckPlaybackConcurrency(cappedUser, 9001, now); err != nil {
			t.Fatalf("same playbackID renegotiation must pass, got %v", err)
		}
		if err := fac.CheckPlaybackConcurrency(cappedUser, 9002, now); !errors.Is(err, ErrConcurrencyLimit) {
			t.Fatalf("distinct playbackID sharing login at cap must fail with ErrConcurrencyLimit, got %v", err)
		}
		if err := fac.CheckConcurrency(cappedUser, now); !errors.Is(err, ErrConcurrencyLimit) {
			t.Fatalf("CheckConcurrency without playbackID must not bypass playback-tracked cap, got %v", err)
		}

		request := SingleSessionRequest{Protocol: "native", Principal: cappedUser, Access: access, ItemID: itemID, PlaybackID: 9002, Client: h264Client}
		if _, err := fac.PlanSingle(ctx, request); !errors.Is(err, ErrConcurrencyLimit) {
			t.Fatalf("a fresh ID alone cannot skip admission, got %v", err)
		}
		request.SkipConcurrencyCheck = true // The caller will perform atomic admission.
		planned, err := fac.PlanSingle(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if planned.Claims.PlaybackID != 9002 || planned.Claims.GridMS != 4000 {
			t.Fatalf("unexpected PlannedSource.Claims: %+v", planned.Claims)
		}
		if len(minter.minted) != 1 || minter.minted[0].PlaybackID != 9002 || minter.minted[0].GridMS != 4000 {
			t.Fatalf("unexpected minted claims: %+v", minter.minted)
		}

		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{
			Protocol:             "native",
			Principal:            cappedUser,
			Access:               access,
			ItemID:               itemID,
			SkipConcurrencyCheck: true,
			Client:               h264Client,
		}); err != nil {
			t.Fatalf("PlanSingle with SkipConcurrencyCheck=true failed: %v", err)
		}

		allRes, err := fac.PlanAllSources(ctx, AllSourcesRequest{
			Protocol:             "emby",
			Principal:            cappedUser,
			Access:               access,
			ItemID:               itemID,
			PlaybackID:           9003,
			SkipConcurrencyCheck: true,
			Client:               h264Client,
		})
		if err != nil || len(allRes.Sources) != 1 {
			t.Fatalf("PlanAllSources: got (%+v, %v)", allRes, err)
		}
		if allRes.Sources[0].Claims.PlaybackID != 9003 || allRes.Sources[0].Claims.GridMS != 4000 {
			t.Fatalf("unexpected PlanAllSources Claims: %+v", allRes.Sources[0].Claims)
		}
	})

	t.Run("PlanAllSources does not disguise ticket signing error as codec mismatch", func(t *testing.T) {
		detail := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions: []catalog.MediaVersion{
				{ID: 22, ItemID: itemID, Label: "1080p", IsDefault: true, Assets: []catalog.MediaAsset{assetH264}},
			},
		}
		minter := &stubTicketMinter{err: errors.New("signer unavailable")}
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, nil, minter)
		user := identity.Principal{SessionID: 1, User: identity.User{ID: 7, AllowTranscode: true}}
		if _, err := fac.PlanAllSources(ctx, AllSourcesRequest{Protocol: "emby", Principal: user, Access: access, ItemID: itemID, Client: h264Client}); !errors.Is(err, ErrTicketSignFailed) {
			t.Fatalf("expected ErrTicketSignFailed, got %v", err)
		}
	})

	t.Run("explicitly pinned ready asset does not wait for unrelated pending alternative probe", func(t *testing.T) {
		pendingHEVC := assetHEVC
		pendingHEVC.ProbeSource = "pending"
		detail := &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, DurationMS: 600_000},
			Versions: []catalog.MediaVersion{
				{ID: 21, ItemID: itemID, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{pendingHEVC}},
				{ID: 22, ItemID: itemID, Label: "1080p", IsDefault: false, Assets: []catalog.MediaAsset{assetH264}},
			},
		}
		probeCalls := 0
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{itemID: detail}, nil, &stubTicketMinter{})
		fac.SetOnDemandProber(func(context.Context, *catalog.ItemDetail) bool {
			probeCalls++
			return false
		})
		user := identity.Principal{SessionID: 1, User: identity.User{ID: 7, AllowTranscode: false}}
		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{
			Protocol:  "native",
			Principal: user,
			Access:    access,
			ItemID:    itemID,
			AssetID:   assetH264.ID,
			Client:    h264Client,
		}); err != nil {
			t.Fatalf("PlanSingle pinned ready asset failed: %v", err)
		}
		if probeCalls != 0 {
			t.Fatalf("pinned ready asset must not trigger probe for pending alternative, got %d probe calls", probeCalls)
		}
	})
}

func TestAutoSelectsCheaperEquivalentSourceWithoutExtraTickets(t *testing.T) {
	audio := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Language: "eng", Codec: "aac", Channels: 2, IsDefault: true}}
	primary := mkTestAsset(11, 1, "mp4", "hevc", 3840, 2160, 10, 300000, audio, nil)
	alt := mkTestAsset(12, 2, "mp4", "h264", 1280, 720, 8, 300000, audio, nil)
	detail := &catalog.ItemDetail{ItemSummary: catalog.ItemSummary{ID: 5, LibraryID: 1, Kind: catalog.KindMovie}, Versions: []catalog.MediaVersion{
		{ID: 1, ItemID: 5, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{primary}}, {ID: 2, ItemID: 5, Label: "720p", Assets: []catalog.MediaAsset{alt}},
	}}
	request := SingleSessionRequest{Protocol: "native", Principal: identity.Principal{SessionID: 1, User: identity.User{ID: 1, AllowTranscode: true}}, Access: catalog.UserAccess{UserID: 1, AllLibraries: true}, ItemID: 5, Client: ClientCapability{Containers: []string{"mp4", "cmaf"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, RequireAudioSelection: true}}
	mint := &stubTicketMinter{}
	f := newTestFacade(t, map[int64]*catalog.ItemDetail{5: detail}, nil, mint)
	result, err := f.PlanSingle(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Asset.ID != 12 || result.Plan.Tier != TierDirectPlay || result.Plan.AudioAction != TrackActionDirect {
		t.Fatalf("got asset %d plan %+v, want asset 12 DirectPlay", result.Asset.ID, result.Plan)
	}
	if len(mint.minted) != 1 {
		t.Fatalf("expected 1 minted ticket, got %d", len(mint.minted))
	}
}

func TestParallelBufferingPrefersRemuxWithoutForcingConversion(t *testing.T) {
	audio := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true}}
	f := NewSessionFacade(FacadeConfig{})
	for _, tc := range []struct {
		container              string
		enabled, allow, ranges bool
		want                   DeliveryTier
	}{
		{"mp4", false, true, false, TierDirectPlay},
		{"mp4", true, true, false, TierCMAFRemux},
		{"mp4", true, false, false, TierCMAFRemux},
		{"mp4", true, false, true, TierDirectPlay},
		{"avi", true, true, false, TierDirectPlay},
	} {
		asset := mkTestAsset(11, 1, tc.container, "h264", 1280, 720, 8, 300000, audio, nil)
		client := ClientCapability{Containers: []string{tc.container, "cmaf"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, PreferParallelBuffering: tc.enabled, SupportsDirectRanges: tc.ranges}
		got, err := f.planCandidate(identity.Principal{}, asset, 0, 0, false, client, nil, nil, "", "", false, false, tc.allow, false)
		if err != nil || got.plan.Tier != tc.want {
			t.Errorf("%+v got %s: %v", tc, got.plan.Tier, err)
		}
	}
}

type countedResumeRepo struct {
	stubCatalogRepo
	reads int
}

func (r *countedResumeRepo) LoadUserItemStates(context.Context, int64, []int64) (map[int64]catalog.UserItemSummary, error) {
	r.reads++
	return map[int64]catalog.UserItemSummary{5: {PositionMS: 9100}}, nil
}

func TestExplicitPlaybackPositionSkipsOnlyResumeLookup(t *testing.T) {
	asset := mkTestAsset(11, 1, "mp4", "h264", 1280, 720, 8, 300000, nil, nil)
	repo := &countedResumeRepo{stubCatalogRepo: stubCatalogRepo{details: map[int64]*catalog.ItemDetail{5: {ItemSummary: catalog.ItemSummary{ID: 5, LibraryID: 1, Kind: catalog.KindMovie}, Versions: []catalog.MediaVersion{{ID: 1, ItemID: 5, Assets: []catalog.MediaAsset{asset}}}}}}}
	f := NewSessionFacade(FacadeConfig{Catalog: catalog.NewService(repo), Tickets: &stubTicketMinter{}})
	req := SingleSessionRequest{Protocol: "native", Principal: identity.Principal{SessionID: 1, User: identity.User{ID: 1}}, Access: catalog.UserAccess{UserID: 1, AllLibraries: true}, ItemID: 5, Client: ClientCapability{Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}}}
	for _, pos := range []int64{0, 1234} {
		req.StartPositionMS = &pos
		if _, err := f.PlanSingle(t.Context(), req); err != nil || repo.reads != 0 {
			t.Fatalf("explicit %d: reads=%d err=%v", pos, repo.reads, err)
		}
	}
	req.Access.AllLibraries = false
	if _, err := f.PlanSingle(t.Context(), req); !errors.Is(err, catalog.ErrForbidden) {
		t.Fatalf("grant check: %v", err)
	}
	req.Access.AllLibraries = true
	req.StartPositionMS = nil
	if src, err := f.PlanSingle(t.Context(), req); err != nil || repo.reads != 1 || src.Detail.UserState.PositionMS != 9100 {
		t.Fatalf("resume reads=%d err=%v", repo.reads, err)
	}
}

func TestSessionFacadePopulatesStatelessDirectRouteClaims(t *testing.T) {
	ctx := context.Background()
	audio := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true}}
	asset := mkTestAsset(701, 10, "mp4", "h264", 1920, 1080, 8, 120_000, audio, nil)
	asset.LibraryID = 7
	asset.RelPath = "Movies/Stateless.mp4"
	asset.FileSize = 65536
	asset.MediaRevision = 4

	details := map[int64]*catalog.ItemDetail{
		99: {
			ItemSummary: catalog.ItemSummary{ID: 99, LibraryID: 7, Kind: catalog.KindMovie, Title: "Stateless"},
			Versions:    []catalog.MediaVersion{{ID: 10, ItemID: 99, IsDefault: true, Assets: []catalog.MediaAsset{asset}}},
		},
	}
	minter := &stubTicketMinter{}
	fac := newTestFacade(t, details, nil, minter)

	principal := identity.Principal{
		SessionID: 55,
		User:      identity.User{ID: 3, PolicyVersion: 1, AuthGen: 2, AllowTranscode: true},
	}
	access := catalog.UserAccess{UserID: 3, AllLibraries: true}
	client := ClientCapability{
		Containers:    []string{"mp4"},
		VideoCodecs:   []string{"h264"},
		AudioCodecs:   []string{"aac"},
		MaxWidth:      1920,
		MaxHeight:     1080,
		MaxBitrateBPS: 20_000_000,
	}

	single, err := fac.PlanSingle(ctx, SingleSessionRequest{
		Protocol:  "native",
		Principal: principal,
		Access:    access,
		ItemID:    99,
		Client:    client,
	})
	if err != nil {
		t.Fatalf("PlanSingle: %v", err)
	}
	all, err := fac.PlanAllSources(ctx, AllSourcesRequest{
		Protocol:  "emby",
		Principal: principal,
		Access:    access,
		ItemID:    99,
		Client:    client,
	})
	if err != nil || len(all.Sources) != 1 {
		t.Fatalf("PlanAllSources: (%+v, %v)", all, err)
	}

	wantETag := ticket.DirectETag(701, 4, 65536)
	for _, tc := range []struct {
		name   string
		claims ticket.Claims
	}{
		{name: "native PlanSingle", claims: single.Claims},
		{name: "emby PlanAllSources", claims: all.Sources[0].Claims},
	} {
		c := tc.claims
		if !c.HasDirectRoute(701) ||
			c.LibraryID != 7 ||
			c.RelPath != "Movies/Stateless.mp4" ||
			c.FileSize != 65536 ||
			c.ETag != wantETag ||
			c.Container != "mp4" ||
			c.MediaRevision != 4 {
			t.Fatalf("%s missing direct route claims: %+v", tc.name, c)
		}
	}
}

func TestPlanPreferredLanguageTrackNegotiationAndFacadeLifecycle(t *testing.T) {
	client := ClientCapability{
		Containers:  []string{"mp4", "cmaf"},
		VideoCodecs: []string{"h264"},
		AudioCodecs: []string{"aac"},
		ClientVTT:   true,
	}
	asset := AssetDescriptor{
		AssetID:   500,
		Container: "mkv",
		Video:     &VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
		AudioStreams: []AudioStream{
			{Index: 1, Codec: "aac", Channels: 2, Language: "eng", Title: "English", IsDefault: true},
			{Index: 2, Codec: "aac", Channels: 2, Language: "jpn", Title: "Director's Commentary"},
			{Index: 3, Codec: "aac", Channels: 2, Language: "jpn", Title: "Japanese Main"},
		},
		Subtitles: []SubtitleStream{
			{Index: 4, Codec: "vtt", Language: "eng", IsDefault: true},
			{Index: 5, Codec: "vtt", Language: "zh-Hans", IsForced: true, IsExternal: true},
			{Index: 6, Codec: "vtt", Language: "zh-Hans", IsForced: false, IsExternal: true},
		},
	}

	// 1. Language hints select non-commentary Japanese audio (idx 3) and non-forced Chinese subtitle (idx 6) in 1 RTT.
	plan, err := Plan(PlanRequest{
		Asset:              asset,
		Client:             client,
		PreferredAudioLang: "ja",
		PreferredSubLang:   "zho",
		AllowTranscode:     true,
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if plan.SelectedAudioIdx != 3 {
		t.Fatalf("SelectedAudioIdx = %d, want 3 (non-commentary jpn)", plan.SelectedAudioIdx)
	}
	if plan.SelectedSubIdx != 6 || plan.SubtitleDelivery != SubtitleExternal {
		t.Fatalf("SelectedSubIdx=%d delivery=%s, want 6 external (non-forced zho)", plan.SelectedSubIdx, plan.SubtitleDelivery)
	}

	// 2. PreferredSubDisabled suppresses subtitle selection even when PreferredSubLang is set.
	planOff, err := Plan(PlanRequest{
		Asset:                asset,
		Client:               client,
		PreferredAudioLang:   "jpn",
		PreferredSubLang:     "zho",
		PreferredSubDisabled: true,
		AllowTranscode:       true,
	})
	if err != nil {
		t.Fatalf("Plan(sub disabled): %v", err)
	}
	if planOff.SelectedSubIdx != -1 || planOff.SubtitleDelivery != SubtitleNone {
		t.Fatalf("expected disabled subtitle, got idx=%d delivery=%s", planOff.SelectedSubIdx, planOff.SubtitleDelivery)
	}

	// 3. Explicit stream index takes strict precedence over language hint.
	explicitAudio := 1
	explicitSub := 4
	planExplicit, err := Plan(PlanRequest{
		Asset:              asset,
		Client:             client,
		PreferredAudioIdx:  &explicitAudio,
		PreferredSubIdx:    &explicitSub,
		PreferredAudioLang: "jpn",
		PreferredSubLang:   "zho",
		AllowTranscode:     true,
	})
	if err != nil {
		t.Fatalf("Plan(explicit): %v", err)
	}
	if planExplicit.SelectedAudioIdx != 1 || planExplicit.SelectedSubIdx != 4 {
		t.Fatalf("explicit index override failed: audio=%d sub=%d, want 1/4", planExplicit.SelectedAudioIdx, planExplicit.SelectedSubIdx)
	}

	// 4. SessionFacade.AdmitPlayback + StopPlayback orchestrate playstate and release hooks cleanly.
	var releasedIntents []int64
	var releasedSessions []int64
	ps := playstate.NewService(nil, playstate.Config{
		NodeID: "test-node", ActiveTTL: 5 * time.Minute, FlushInterval: time.Hour,
	})
	minter := &stubTicketMinter{}
	fac := NewSessionFacade(FacadeConfig{
		Playstate: ps,
		Tickets:   minter,
		ReleaseSession: func(id int64) {
			releasedSessions = append(releasedSessions, id)
		},
		ReleaseSessionIntent: func(playbackID, intentRev int64) {
			releasedIntents = append(releasedIntents, playbackID*100+intentRev)
		},
	})
	principal := identity.Principal{
		SessionID: 44,
		User:      identity.User{ID: 7, MaxActiveSessions: 2, PolicyVersion: 1, AuthGen: 1},
	}
	admitted, err := fac.AdmitPlayback(context.Background(), AdmitPlaybackRequest{
		Principal:         principal,
		PlaybackID:        9001,
		ItemID:            101,
		AssetID:           500,
		Tier:              string(TierCMAFRemux),
		LogicalDurationMS: 120_000,
		PositionMS:        10_000,
		IntentRevision:    1,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}
	if admitted.Admission.PlaybackID != 9001 {
		t.Fatalf("PlaybackID = %d, want 9001", admitted.Admission.PlaybackID)
	}
	presented := true
	if _, err := fac.StopPlayback(context.Background(), playstate.StopPlaybackRequest{
		PlaybackID:     9001,
		TerminalOpID:   "op-9001",
		AuthSessionID:  44,
		UserID:         7,
		ItemID:         101,
		AssetID:        500,
		PositionMS:     25_000,
		Reason:         playstate.StopReasonNormal,
		EventSeq:       2,
		IntentRevision: 1,
		PlanRevision:   1,
		Presented:      &presented,
	}, 44); err != nil {
		t.Fatalf("StopPlayback: %v", err)
	}
	if len(releasedIntents) != 1 || releasedIntents[0] != 900101 {
		t.Fatalf("releasedIntents = %v, want [900101]", releasedIntents)
	}
	if len(releasedSessions) != 1 || releasedSessions[0] != 44 {
		t.Fatalf("releasedSessions (fallback) = %v, want [44]", releasedSessions)
	}
}

func TestSessionFacadeReleaseUserDetachesAllDevices(t *testing.T) {
	ctx := context.Background()
	var released []int64
	ps := playstate.NewService(nil, playstate.Config{
		NodeID: "test-node", ActiveTTL: 5 * time.Minute, FlushInterval: time.Hour,
	})
	fac := NewSessionFacade(FacadeConfig{
		Playstate: ps,
		ReleaseSession: func(id int64) {
			released = append(released, id)
		},
	})

	for _, s := range []struct {
		userID, authID, playbackID, itemID int64
	}{
		{7, 101, 5001, 10},
		{7, 102, 5002, 11},
		{8, 201, 6001, 12},
	} {
		if _, err := fac.AdmitPlayback(ctx, AdmitPlaybackRequest{
			Principal: identity.Principal{
				SessionID: s.authID,
				User:      identity.User{ID: s.userID, MaxActiveSessions: 5},
			},
			PlaybackID:        s.playbackID,
			ItemID:            s.itemID,
			AssetID:           s.itemID * 10,
			Tier:              string(TierWindowTranscode),
			LogicalDurationMS: 60_000,
			IntentRevision:    1,
		}); err != nil {
			t.Fatalf("AdmitPlayback(%+v): %v", s, err)
		}
	}

	fac.ReleaseUser(ctx, 7)

	if got := len(ps.ActiveStreamsForUser(7, time.Now().UTC())); got != 0 {
		t.Fatalf("user 7 active streams after ReleaseUser = %d, want 0", got)
	}
	if got := len(ps.ActiveStreamsForUser(8, time.Now().UTC())); got != 1 {
		t.Fatalf("unrelated user 8 active streams = %d, want 1", got)
	}
	seen := make(map[int64]bool, len(released))
	for _, id := range released {
		seen[id] = true
	}
	for _, want := range []int64{5001, 5002, 101, 102} {
		if !seen[want] {
			t.Fatalf("expected session %d released by ReleaseUser, got %v", want, released)
		}
	}
	if seen[6001] || seen[201] {
		t.Fatalf("ReleaseUser touched unrelated user 8 sessions: %v", released)
	}
}

func TestFacadeInvalidatesStalePendingCacheWhenOnDemandProberReturnsFalse(t *testing.T) {
	ctx := context.Background()
	audio := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true}}
	pendingAsset := mkTestAsset(801, 1, "mp4", "h264", 1920, 1080, 8, 120_000, audio, nil)
	pendingAsset.ProbeSource = "pending"

	repo := &stubCatalogRepo{
		details: map[int64]*catalog.ItemDetail{
			88: {
				ItemSummary: catalog.ItemSummary{ID: 88, LibraryID: 1, Kind: catalog.KindMovie, Title: "Failed Asset"},
				Versions:    []catalog.MediaVersion{{ID: 1, ItemID: 88, IsDefault: true, Assets: []catalog.MediaAsset{pendingAsset}}},
			},
		},
	}
	catSvc := catalog.NewService(repo)
	access := catalog.UserAccess{UserID: 7, AllLibraries: true}

	// 1. Warm detailCache with stale ProbeSource="pending".
	warm, err := catSvc.GetDetailStatic(ctx, access, 88)
	if err != nil || warm.Versions[0].Assets[0].ProbeSource != "pending" {
		t.Fatalf("warm GetDetailStatic = (%+v, %v)", warm, err)
	}

	// 2. Flip backing repo to ProbeSource="failed" (simulating PG already failed while detailCache stayed stale).
	failedAsset := pendingAsset
	failedAsset.ProbeSource = "failed"
	repo.details[88] = &catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{ID: 88, LibraryID: 1, Kind: catalog.KindMovie, Title: "Failed Asset"},
		Versions:    []catalog.MediaVersion{{ID: 1, ItemID: 88, IsDefault: true, Assets: []catalog.MediaAsset{failedAsset}}},
	}

	probeCalls := 0
	fac := NewSessionFacade(FacadeConfig{
		Catalog: catSvc,
		Tickets: &stubTicketMinter{},
		OnDemandProber: func(context.Context, *catalog.ItemDetail) bool {
			probeCalls++
			// Simulates MarkAssetProbeFailed returning 0 rows updated because PG is already 'failed'.
			return false
		},
	})
	req := SingleSessionRequest{
		Protocol:  "native",
		Principal: identity.Principal{SessionID: 1, User: identity.User{ID: 7, AllowTranscode: true}},
		Access:    access,
		ItemID:    88,
		Client:    ClientCapability{Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
	}

	// First PlanSingle triggers on-demand prober once and MUST invalidate+reload 'failed' into detailCache.
	if res, err := fac.PlanSingle(ctx, req); err != nil || res.Asset.ProbeSource != "failed" {
		t.Fatalf("first PlanSingle = (%+v, %v), want reloaded ProbeSource=failed", res, err)
	}
	if probeCalls != 1 {
		t.Fatalf("probeCalls after first PlanSingle = %d, want 1", probeCalls)
	}

	// Second PlanSingle MUST observe cached 'failed' and NEVER invoke OnDemandProber again.
	if _, err := fac.PlanSingle(ctx, req); err != nil {
		t.Fatalf("second PlanSingle: %v", err)
	}
	if probeCalls != 1 {
		t.Fatalf("stale pending re-probe loop detected: probeCalls = %d, want 1", probeCalls)
	}
}

type countingTicketMinter struct {
	calls int
}

func (m *countingTicketMinter) MintAssetTicket(claims ticket.Claims, _ time.Duration) (string, string, error) {
	m.calls++
	return "tok", claims.AllowedPrefix, nil
}

func TestV13PlanAllSourcesProbeOnlySkipsTicketsAndDiagnostics(t *testing.T) {
	ctx := context.Background()
	audio := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true}}
	asset := mkTestAsset(901, 1, "mp4", "h264", 1920, 1080, 8, 120_000, audio, nil)
	repo := &stubCatalogRepo{
		details: map[int64]*catalog.ItemDetail{
			99: {
				ItemSummary: catalog.ItemSummary{ID: 99, LibraryID: 1, Kind: catalog.KindMovie, Title: "Probe Movie"},
				Versions:    []catalog.MediaVersion{{ID: 1, ItemID: 99, IsDefault: true, Assets: []catalog.MediaAsset{asset}}},
			},
		},
	}
	minter := &countingTicketMinter{}
	diag := NewDecisionLog(16)
	fac := NewSessionFacade(FacadeConfig{
		Catalog:     catalog.NewService(repo),
		Tickets:     minter,
		Diagnostics: diag,
	})
	req := AllSourcesRequest{
		Protocol:             "emby",
		Principal:            identity.Principal{SessionID: 1, User: identity.User{ID: 7, AllowTranscode: true}},
		Access:               catalog.UserAccess{UserID: 7, AllLibraries: true},
		ItemID:               99,
		Client:               ClientCapability{Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
		SkipConcurrencyCheck: true,
		ProbeOnly:            true,
	}

	res, err := fac.PlanAllSources(ctx, req)
	if err != nil {
		t.Fatalf("PlanAllSources(ProbeOnly): %v", err)
	}
	if len(res.Sources) != 1 || res.Sources[0].Ticket != "" || res.Sources[0].Plan.Tier != TierDirectPlay {
		t.Fatalf("unexpected ProbeOnly sources: %+v", res.Sources)
	}
	if minter.calls != 0 {
		t.Fatalf("ProbeOnly called MintAssetTicket %d times, want 0", minter.calls)
	}
	if got := len(diag.Recent(16)); got != 0 {
		t.Fatalf("ProbeOnly recorded %d diagnostics entries, want 0", got)
	}
}

func TestPlanAllSourcesProbeOnlySkipsOnDemandProbe(t *testing.T) {
	ctx := context.Background()
	pendingAsset := catalog.MediaAsset{
		ID:            902,
		VersionID:     1,
		LibraryID:     1,
		RelPath:       "pending.mp4",
		Container:     "mp4",
		DurationMS:    120_000,
		MediaRevision: 1,
		Status:        "active",
		ProbeSource:   "pending",
	}
	repo := &stubCatalogRepo{
		details: map[int64]*catalog.ItemDetail{
			100: {
				ItemSummary: catalog.ItemSummary{ID: 100, LibraryID: 1, Kind: catalog.KindMovie, Title: "Pending Movie"},
				Versions:    []catalog.MediaVersion{{ID: 1, ItemID: 100, IsDefault: true, Assets: []catalog.MediaAsset{pendingAsset}}},
			},
		},
	}
	probeCalls := 0
	fac := NewSessionFacade(FacadeConfig{
		Catalog: catalog.NewService(repo),
		Tickets: &countingTicketMinter{},
		OnDemandProber: func(context.Context, *catalog.ItemDetail) bool {
			probeCalls++
			return true
		},
	})
	baseReq := AllSourcesRequest{
		Protocol:             "emby",
		Principal:            identity.Principal{SessionID: 1, User: identity.User{ID: 7, AllowTranscode: true}},
		Access:               catalog.UserAccess{UserID: 7, AllLibraries: true},
		ItemID:               100,
		Client:               ClientCapability{Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
		SkipConcurrencyCheck: true,
		ProbeOnly:            true,
	}

	if _, err := fac.PlanAllSources(ctx, baseReq); err != nil {
		t.Fatalf("PlanAllSources(ProbeOnly=true): %v", err)
	}
	if probeCalls != 0 {
		t.Fatalf("ProbeOnly=true invoked OnDemandProber %d times, want 0", probeCalls)
	}

	// Real playback negotiation (ProbeOnly=false) still triggers on-demand probe for pending assets.
	baseReq.ProbeOnly = false
	if _, err := fac.PlanAllSources(ctx, baseReq); err != nil {
		t.Fatalf("PlanAllSources(ProbeOnly=false): %v", err)
	}
	if probeCalls != 1 {
		t.Fatalf("ProbeOnly=false invoked OnDemandProber %d times, want 1", probeCalls)
	}
}

func TestFacadeProbePendingForPlaybackScopesToTargetVersionAndAsset(t *testing.T) {
	ctx := context.Background()
	audio := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true}}
	a4k := mkTestAsset(701, 11, "mp4", "hevc", 3840, 2160, 10, 120_000, audio, nil)
	a4k.ProbeSource = "pending"
	a1080 := mkTestAsset(702, 12, "mp4", "h264", 1920, 1080, 8, 120_000, audio, nil)
	a1080.ProbeSource = "pending"

	makeDetail := func() *catalog.ItemDetail {
		return &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: 150, LibraryID: 1, Kind: catalog.KindMovie, Title: "Scoped Probe"},
			Versions: []catalog.MediaVersion{
				{ID: 11, ItemID: 150, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{a4k}},
				{ID: 12, ItemID: 150, Label: "1080p", IsDefault: false, Assets: []catalog.MediaAsset{a1080}},
			},
		}
	}

	t.Run("pinned_asset_only_passes_target_asset_to_prober", func(t *testing.T) {
		var seenAssetIDs []int64
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{150: makeDetail()}, nil, &stubTicketMinter{})
		fac.SetOnDemandProber(func(_ context.Context, d *catalog.ItemDetail) bool {
			for _, v := range d.Versions {
				for _, a := range v.Assets {
					seenAssetIDs = append(seenAssetIDs, a.ID)
				}
			}
			return true
		})
		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{
			Protocol:  "native",
			Principal: identity.Principal{SessionID: 1, User: identity.User{ID: 7, AllowTranscode: true}},
			Access:    catalog.UserAccess{UserID: 7, AllLibraries: true},
			ItemID:    150,
			AssetID:   702,
			Client:    ClientCapability{Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
		}); err != nil {
			t.Fatalf("PlanSingle(AssetID=702): %v", err)
		}
		if len(seenAssetIDs) != 1 || seenAssetIDs[0] != 702 {
			t.Fatalf("OnDemandProber saw assets %v, want [702]", seenAssetIDs)
		}
	})

	t.Run("pinned_version_only_passes_target_version_to_prober", func(t *testing.T) {
		var seenVersionIDs []int64
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{150: makeDetail()}, nil, &stubTicketMinter{})
		fac.SetOnDemandProber(func(_ context.Context, d *catalog.ItemDetail) bool {
			for _, v := range d.Versions {
				seenVersionIDs = append(seenVersionIDs, v.ID)
			}
			return true
		})
		if _, err := fac.PlanSingle(ctx, SingleSessionRequest{
			Protocol:  "native",
			Principal: identity.Principal{SessionID: 1, User: identity.User{ID: 7, AllowTranscode: true}},
			Access:    catalog.UserAccess{UserID: 7, AllLibraries: true},
			ItemID:    150,
			VersionID: 12,
			Client:    ClientCapability{Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
		}); err != nil {
			t.Fatalf("PlanSingle(VersionID=12): %v", err)
		}
		if len(seenVersionIDs) != 1 || seenVersionIDs[0] != 12 {
			t.Fatalf("OnDemandProber saw versions %v, want [12]", seenVersionIDs)
		}
	})
}

type probeCacheCheckRepo struct {
	stubCatalogRepo
	homeCalls    int
	genreQueries map[int64]int
	detailCalls  map[int64]int
}

func (r *probeCacheCheckRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return []catalog.LibraryView{
		{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie},
		{ID: 2, Name: "TV", Kind: catalog.LibraryKindTV},
	}, nil
}

func (r *probeCacheCheckRepo) GetItemDetail(ctx context.Context, itemID int64) (*catalog.ItemDetail, error) {
	if r.detailCalls == nil {
		r.detailCalls = make(map[int64]int)
	}
	r.detailCalls[itemID]++
	return r.stubCatalogRepo.GetItemDetail(ctx, itemID)
}

func (r *probeCacheCheckRepo) QueryHome(context.Context, catalog.UserAccess, []int64, int) ([]catalog.ItemSummary, []catalog.ItemSummary, []catalog.ItemSummary, error) {
	r.homeCalls++
	return nil, nil, nil, nil
}

func (r *probeCacheCheckRepo) QueryLibraryGenres(_ context.Context, libraryID int64) ([]string, error) {
	if r.genreQueries == nil {
		r.genreQueries = make(map[int64]int)
	}
	r.genreQueries[libraryID]++
	return []string{"sci-fi"}, nil
}

func (r *probeCacheCheckRepo) QueryCatalogSuggestionsWithGenres(_ context.Context, _ catalog.UserAccess, _ string, genres []string, _ bool) ([]catalog.CatalogSuggestion, error) {
	out := make([]catalog.CatalogSuggestion, 0, len(genres))
	for _, g := range genres {
		out = append(out, catalog.CatalogSuggestion{Kind: "genre", Name: g})
	}
	return out, nil
}

func TestOnDemandProbeDoesNotWipeGlobalOrLibraryHomeAndGenreCaches(t *testing.T) {
	ctx := context.Background()
	audio := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true}}
	pendingAsset := mkTestAsset(801, 1, "mp4", "h264", 1920, 1080, 8, 120_000, audio, nil)
	pendingAsset.ProbeSource = "pending"
	probedAsset := pendingAsset
	probedAsset.ProbeSource = "rust"

	repo := &probeCacheCheckRepo{
		stubCatalogRepo: stubCatalogRepo{
			details: map[int64]*catalog.ItemDetail{
				88: {
					ItemSummary: catalog.ItemSummary{ID: 88, LibraryID: 1, Kind: catalog.KindMovie, Title: "Pending Film"},
					Versions:    []catalog.MediaVersion{{ID: 1, ItemID: 88, IsDefault: true, Assets: []catalog.MediaAsset{pendingAsset}}},
				},
				99: {
					ItemSummary: catalog.ItemSummary{ID: 99, LibraryID: 2, Kind: catalog.KindMovie, Title: "Other Library Film"},
				},
			},
		},
	}
	catSvc := catalog.NewService(repo)
	lib1Access := catalog.UserAccess{UserID: 1, AllowedLibraries: map[int64]struct{}{1: {}}}
	lib2Access := catalog.UserAccess{UserID: 2, AllowedLibraries: map[int64]struct{}{2: {}}}
	allAccess := catalog.UserAccess{UserID: 3, AllLibraries: true}

	// Warm HomeCache for all 3 users, genre caches for both libraries, and item 99 detailCache.
	for _, acc := range []catalog.UserAccess{lib1Access, lib2Access, allAccess} {
		if _, err := catSvc.Home(ctx, acc, 10); err != nil {
			t.Fatalf("warm Home: %v", err)
		}
	}
	if _, err := catSvc.SearchCatalogSuggestions(ctx, allAccess, "sci"); err != nil {
		t.Fatalf("warm SearchCatalogSuggestions: %v", err)
	}
	if _, err := catSvc.GetDetailStatic(ctx, allAccess, 99); err != nil {
		t.Fatalf("warm GetDetailStatic(99): %v", err)
	}

	fac := NewSessionFacade(FacadeConfig{
		Catalog: catSvc,
		Tickets: &stubTicketMinter{},
		OnDemandProber: func(_ context.Context, _ *catalog.ItemDetail) bool {
			// Simulate EnsureAssetProbedEx already updating PG and evicting item 88
			// before facade.probePendingForPlayback runs its post-probe refresh.
			repo.details[88] = &catalog.ItemDetail{
				ItemSummary: catalog.ItemSummary{ID: 88, LibraryID: 1, Kind: catalog.KindMovie, Title: "Pending Film"},
				Versions:    []catalog.MediaVersion{{ID: 1, ItemID: 88, IsDefault: true, Assets: []catalog.MediaAsset{probedAsset}}},
			}
			catSvc.RefreshAssetItems(1, []int64{88})
			return true
		},
	})

	res, err := fac.PlanSingle(ctx, SingleSessionRequest{
		Protocol:  "native",
		Principal: identity.Principal{SessionID: 1, User: identity.User{ID: 3, AllowTranscode: true}},
		Access:    allAccess,
		ItemID:    88,
		Client:    ClientCapability{Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
	})
	if err != nil || res.Asset.ProbeSource != "rust" {
		t.Fatalf("PlanSingle after on-demand probe = (%+v, %v), want ProbeSource=rust", res, err)
	}

	// Verify zero HomeCache, genre cache, or unrelated DetailCache wipes.
	for _, acc := range []catalog.UserAccess{lib1Access, lib2Access, allAccess} {
		if _, err := catSvc.Home(ctx, acc, 10); err != nil {
			t.Fatalf("post-probe Home: %v", err)
		}
	}
	if _, err := catSvc.SearchCatalogSuggestions(ctx, allAccess, "sci"); err != nil {
		t.Fatalf("post-probe SearchCatalogSuggestions: %v", err)
	}
	if _, err := catSvc.GetDetailStatic(ctx, allAccess, 99); err != nil {
		t.Fatalf("post-probe GetDetailStatic(99): %v", err)
	}
	if repo.homeCalls != 3 {
		t.Fatalf("on-demand probe wiped HomeCache: homeCalls=%d, want 3", repo.homeCalls)
	}
	if repo.genreQueries[1] != 1 || repo.genreQueries[2] != 1 {
		t.Fatalf("on-demand probe wiped libGenres: genreQueries=%v, want {1:1 2:1}", repo.genreQueries)
	}
	if repo.detailCalls[99] != 1 {
		t.Fatalf("on-demand probe evicted unrelated item 99: detailCalls[99]=%d, want 1", repo.detailCalls[99])
	}
}
