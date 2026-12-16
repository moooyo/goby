package playback

import (
	"errors"
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestOrderedVersionPlanning(t *testing.T) {
	track := []catalog.MediaStream{{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true}}
	first := mkTestAsset(11, 5, "mp4", "h264", 1280, 720, 8, 8000, track, nil)
	last := mkTestAsset(12, 5, "mp4", "h264", 1280, 720, 8, 6000, track, nil)
	v := catalog.MediaVersion{ID: 5, ItemID: 101, IsDefault: true, Assets: []catalog.MediaAsset{last, first}, Segments: []catalog.PlayableSegment{
		{PartIndex: 2, AssetID: 12, VersionID: 5, StartMS: 1000, EndMS: 5000},
		{PartIndex: 1, AssetID: 11, VersionID: 5, EndMS: 8000},
	}}
	detail := &catalog.ItemDetail{ItemSummary: catalog.ItemSummary{ID: 101, LibraryID: 1, Kind: catalog.KindMovie}, Versions: []catalog.MediaVersion{v}}
	req := SingleSessionRequest{Protocol: "native", ItemID: 101, PlaybackID: 1001, IntentRevision: 7, Principal: identity.Principal{SessionID: 22, User: identity.User{ID: 7}}, Access: catalog.UserAccess{UserID: 7, AllLibraries: true}, Client: ClientCapability{Containers: []string{"mp4", "cmaf"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}}
	for _, tc := range []struct{ pos, asset, offset, length, start, end int64 }{{0, 11, 0, 8000, 0, 0}, {7999, 11, 0, 8000, 0, 0}, {8000, 12, 8000, 4000, 1000, 5000}, {11999, 12, 8000, 4000, 1000, 5000}} {
		minter := &stubTicketMinter{}
		fac := newTestFacade(t, map[int64]*catalog.ItemDetail{101: detail}, nil, minter)
		req.StartPositionMS = &tc.pos
		src, err := fac.PlanSingle(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if src.Asset.ID != tc.asset || src.Part == nil || src.Part.TotalMS != 12000 || src.Part.OffsetMS != tc.offset || src.Part.DurationMS != tc.length || len(minter.minted) != 1 || src.Claims.SegmentStartMS != tc.start || src.Claims.SegmentEndMS != tc.end || src.Claims.IntentRevision != 7 {
			t.Fatalf("wrong part at %d: %+v asset=%d", tc.pos, src.Part, src.Asset.ID)
		}
		req.VersionID = 5
	}
	if v.Segments[0].PartIndex != 2 {
		t.Fatal("mutated shared catalog order")
	}
	v.Assets = v.Assets[1:]
	if _, _, err := resolvePresentationPart(v, 0); !errors.Is(err, ErrIncompletePresentation) {
		t.Fatal("missing second part was skipped")
	}
	v.Assets = append(v.Assets, last)
	v.Segments[0].PartIndex = 3
	if _, _, err := resolvePresentationPart(v, 0); !errors.Is(err, ErrIncompletePresentation) {
		t.Fatal("part gap was skipped")
	}
}

func TestExplicitEditionGroupStillChecksDurationAndNeverMixesUngrouped(t *testing.T) {
	primary := sourceCandidate{version: catalog.MediaVersion{Label: "disc A"}, asset: catalog.MediaAsset{DurationMS: 600000}}
	other := primary
	primary.version.Key = "reviewed"
	if _, _, reason, ok := resolveEquivalentCandidate(primary, other, ClientCapability{}, nil, nil, "", "", false); ok || reason != "edition_mismatch" {
		t.Fatal("substituted unreviewed cut")
	}
	other.version.Label = "disc B"
	other.version.Key = primary.version.Key
	if _, _, reason, ok := resolveEquivalentCandidate(primary, other, ClientCapability{}, nil, nil, "", "", false); !ok {
		t.Fatalf("reviewed equivalent rejected: %s", reason)
	}
	other.asset.DurationMS += 60000
	if _, _, reason, ok := resolveEquivalentCandidate(primary, other, ClientCapability{}, nil, nil, "", "", false); ok || reason != "duration_mismatch" {
		t.Fatal("manual grouping bypassed duration check")
	}
}

func TestPartTrackChoiceUsesLanguageRatherThanOldIndex(t *testing.T) {
	first := catalog.MediaAsset{ID: 1, Streams: []catalog.MediaStream{{Kind: "audio", StreamIndex: 1, Codec: "aac", Language: "eng"}}}
	second := catalog.MediaAsset{ID: 2, Streams: []catalog.MediaStream{{Kind: "audio", StreamIndex: 1, Codec: "aac", Language: "jpn"}, {Kind: "audio", StreamIndex: 3, Codec: "aac", Language: "eng"}}}
	idx := 1
	req := SingleSessionRequest{TrackSourceAssetID: 1, PreferredAudioIdx: &idx}
	if err := remapPartTracks(&req, catalog.MediaVersion{Assets: []catalog.MediaAsset{first, second}}, second); err != nil || *req.PreferredAudioIdx != 3 || idx != 1 {
		t.Fatalf("track mapping: %+v %v", req, err)
	}
}
