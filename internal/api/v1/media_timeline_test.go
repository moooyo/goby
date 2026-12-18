package apiv1

import (
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
)

func TestMediaTimelineAlignsSourceAndPresentationClocks(t *testing.T) {
	detail := &catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{UserState: catalog.UserItemSummary{PositionMS: 95_000}},
		Versions: []catalog.MediaVersion{{ID: 1, Assets: []catalog.MediaAsset{
			{ID: 21, LibraryID: 1, DurationMS: 120_000},
			{ID: 22, LibraryID: 2, DurationMS: 60_000},
		}, Segments: []catalog.PlayableSegment{
			{VersionID: 1, AssetID: 21, PartIndex: 1, StartMS: 80_000, EndMS: 120_000},
			{VersionID: 1, AssetID: 21, PartIndex: 0, StartMS: 10_000, EndMS: 70_000},
		}}},
		Markers: []catalog.MediaMarker{
			{AssetID: 21, Kind: "chapter", StartMS: 78_000, Title: "Earlier chapter"},
			{AssetID: 21, Kind: "chapter", StartMS: 90_000, Title: "Source chapter"},
			{AssetID: 21, Kind: "intro", StartMS: 74_000, EndMS: 83_000},
			{AssetID: 21, Kind: "credits", StartMS: 118_000, EndMS: 122_000},
			{AssetID: 0, Kind: "chapter", StartMS: 61_000, Title: "Presentation chapter"},
			{AssetID: 22, Kind: "chapter", StartMS: 85_000, Title: "Different asset"},
		},
	}
	access := catalog.UserAccess{AllowedLibraries: map[int64]struct{}{1: {}}}
	part, ok := selectTimelinePart(detail, access, 1, 21, 1)
	if !ok || part.duration != 40_000 || part.sourceStart != 80_000 || part.presentation != 60_000 || part.total != 100_000 {
		t.Fatalf("part = %+v, %v", part, ok)
	}
	actual := buildMediaTimeline(detail, part)
	if actual.ResumeMS == nil || *actual.ResumeMS != 35_000 || len(actual.Markers) != 4 {
		t.Fatalf("timeline = %+v", actual)
	}
	want := []MediaTimelineMarker{
		{Kind: "intro", StartMS: 0, EndMS: 3_000},
		{Kind: "chapter", StartMS: 1_000, Title: "Presentation chapter"},
		{Kind: "chapter", StartMS: 10_000, Title: "Source chapter"},
		{Kind: "credits", StartMS: 38_000, EndMS: 40_000},
	}
	for i, m := range want {
		if got := actual.Markers[i]; got != m {
			t.Errorf("marker %d = %+v, want %+v", i, got, m)
		}
	}
	if _, ok := selectTimelinePart(detail, access, 1, 22, -1); ok {
		t.Error("an asset outside the current version and library must not be signed")
	}
	if _, ok := selectTimelinePart(detail, access, 9, 21, 1); ok {
		t.Error("an asset may not be requested through a different version")
	}
	first, ok := selectTimelinePart(detail, access, 1, 21, 0)
	if !ok || buildMediaTimeline(detail, first).ResumeMS != nil {
		t.Error("resume outside the part must not be shown locally")
	}
}
