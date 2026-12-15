package sidecar

import (
	"slices"
	"testing"
)

func TestClassifyAndPredicates(t *testing.T) {
	cases := []struct {
		path string
		want Kind
	}{
		{"Movies/Dune (2021)/Dune.en.srt", KindSubtitle},
		{"Movies/Dune (2021)/Dune.ASS", KindSubtitle},
		{"Movies/Dune (2021)/Dune.ssa", KindSubtitle},
		{"Movies/Dune (2021)/Dune.vtt", KindSubtitle},
		{"Movies/Dune (2021)/Dune.sup", KindSubtitle},
		{"Movies/Dune (2021)/Dune.nfo", KindMetadata},
		{"TV/Show/TVSHOW.NFO", KindMetadata},
		{"Movies/Dune (2021)/poster.jpg", KindArtwork},
		{"Movies/Dune (2021)/folder.PNG", KindArtwork},
		{"Movies/Dune (2021)/backdrop.webp", KindArtwork},
		{"Movies/Dune (2021)/fanart.jpeg", KindArtwork},
		{"Movies/Dune (2021)/Dune-poster.jpg", KindArtwork},
		{"Movies/Dune (2021)/Dune-backdrop.png", KindArtwork},
		{"Movies/Dune (2021)/Dune-fanart.webp", KindArtwork},
		{"TV/Show/season01-poster.jpg", KindArtwork},
		{"Movies/Dune (2021)/random.jpg", KindNone},
		{"Movies/Dune (2021)/Dune.mkv", KindNone},
		{"Movies/Dune (2021)/notes.txt", KindNone},
	}

	for _, tc := range cases {
		if got := Classify(tc.path); got != tc.want {
			t.Errorf("Classify(%q) = %v, want %v", tc.path, got, tc.want)
		}
		if got := IsSidecar(tc.path); got != (tc.want != KindNone) {
			t.Errorf("IsSidecar(%q) = %v, want %v", tc.path, got, tc.want != KindNone)
		}
		if got := IsSubtitle(tc.path); got != (tc.want == KindSubtitle) {
			t.Errorf("IsSubtitle(%q) = %v", tc.path, got)
		}
		if got := IsMetadata(tc.path); got != (tc.want == KindMetadata) {
			t.Errorf("IsMetadata(%q) = %v", tc.path, got)
		}
		if got := IsArtwork(tc.path); got != (tc.want == KindArtwork) {
			t.Errorf("IsArtwork(%q) = %v", tc.path, got)
		}
	}
}

func TestClassifyMetadataBaseAndArtworkStem(t *testing.T) {
	if sr, pr := ClassifyMetadataBase("movie.nfo"); sr != 20 || pr != 0 {
		t.Fatalf("movie.nfo = (%d, %d), want (20, 0)", sr, pr)
	}
	if sr, pr := ClassifyMetadataBase("season.nfo"); sr != 25 || pr != 0 {
		t.Fatalf("season.nfo = (%d, %d), want (25, 0)", sr, pr)
	}
	if sr, pr := ClassifyMetadataBase("tvshow.nfo"); sr != 30 || pr != 55 {
		t.Fatalf("tvshow.nfo = (%d, %d), want (30, 55)", sr, pr)
	}
	if sr, pr := ClassifyMetadataBase("album.nfo"); sr != 35 || pr != 0 {
		t.Fatalf("album.nfo = (%d, %d), want (35, 0)", sr, pr)
	}
	if sr, pr := ClassifyMetadataBase("inception.nfo"); sr != 0 || pr != 0 {
		t.Fatalf("inception.nfo = (%d, %d), want (0, 0)", sr, pr)
	}

	if r := ArtworkExtRank(".JPG"); r != 0 {
		t.Fatalf("ArtworkExtRank(.JPG) = %d, want 0", r)
	}
	if r := ArtworkExtRank(".jpeg"); r != 1 {
		t.Fatalf("ArtworkExtRank(.jpeg) = %d, want 1", r)
	}
	if r := ArtworkExtRank(".png"); r != 2 {
		t.Fatalf("ArtworkExtRank(.png) = %d, want 2", r)
	}
	if r := ArtworkExtRank(".webp"); r != 3 {
		t.Fatalf("ArtworkExtRank(.webp) = %d, want 3", r)
	}
	if r := ArtworkExtRank(".gif"); r != 4 {
		t.Fatalf("ArtworkExtRank(.gif) = %d, want 4", r)
	}

	m, ok := ClassifyArtworkStem("dune-poster", ArtworkExtRank(".png"))
	if !ok || m.Slot != SlotPoster || m.Slot.Name() != "poster" || m.IsShared || m.TargetStem != "dune" || m.Rank != 12 {
		t.Fatalf("ClassifyArtworkStem(dune-poster) = (%+v, %v)", m, ok)
	}
	m, ok = ClassifyArtworkStem("fanart", ArtworkExtRank(".jpg"))
	if !ok || m.Slot != SlotBackdrop || m.Slot.Name() != "backdrop" || !m.IsShared || m.Rank != 30 || m.ContainerRank != 20 {
		t.Fatalf("ClassifyArtworkStem(fanart) = (%+v, %v)", m, ok)
	}
	if _, ok := ClassifyArtworkStem("still", 0); ok {
		t.Fatal("expected still not to match artwork stem")
	}
}

func TestParentInheritableAndDirShared(t *testing.T) {
	if !IsParentInheritable(KindMetadata, "Show/TVSHOW.NFO") {
		t.Fatal("tvshow.nfo must be parent-inheritable")
	}
	if IsParentInheritable(KindMetadata, "Show/movie.nfo") {
		t.Fatal("movie.nfo must not be parent-inheritable")
	}
	if !IsParentInheritable(KindArtwork, "Show/season01-poster.jpg") {
		t.Fatal("season01-poster.jpg must be parent-inheritable")
	}
	if !IsParentInheritable(KindArtwork, "Show/poster.jpg") {
		t.Fatal("poster.jpg must be parent-inheritable")
	}
	if IsParentInheritable(KindArtwork, "Show/Episode-poster.jpg") {
		t.Fatal("Episode-poster.jpg must not be parent-inheritable")
	}
	if !IsDirShared(KindMetadata, "Movies/Dune/movie.nfo") {
		t.Fatal("movie.nfo must be dir-shared")
	}
	if IsDirShared(KindMetadata, "Movies/Dune/Dune.nfo") {
		t.Fatal("Dune.nfo must not be dir-shared")
	}
	if !IsDirShared(KindArtwork, "TV/Show/season-specials-poster.png") {
		t.Fatal("season-specials-poster.png must be dir-shared")
	}
}

func TestMatchesMediaStemAndMetadata(t *testing.T) {
	if !MatchesMediaStem(KindSubtitle, "Dir/Film.en.forced.srt", "film") {
		t.Fatal("expected dot-prefixed subtitle to match")
	}
	if MatchesMediaStem(KindSubtitle, "Dir/Film2.en.srt", "film") {
		t.Fatal("unexpected prefix match without dot boundary")
	}
	if !MatchesMediaStem(KindMetadata, "Dir/Film.nfo", "film") {
		t.Fatal("expected exact nfo stem match")
	}
	if !MatchesMediaStem(KindArtwork, "Dir/Film-fanart.jpg", "film") {
		t.Fatal("expected fanart suffix stem match")
	}
	if MatchesMediaStem(KindArtwork, "Dir/poster.jpg", "poster") {
		t.Fatal("shared poster.jpg must not match as non-shared media target")
	}

	if !MatchesMetadata("TV/Show/Season 01/S01E01.mkv", "TV/Show/tvshow.nfo") {
		t.Fatal("parent tvshow.nfo must match episode in season subdir")
	}
	if MatchesMetadata("TV/Show/Season 01/S01E01.mkv", "TV/Show/movie.nfo") {
		t.Fatal("parent movie.nfo must not match child subdir")
	}
	if !MatchesMetadata("Movies/Dune/Dune.mkv", "Movies/Dune/movie.nfo") {
		t.Fatal("same-dir movie.nfo must match")
	}
	if !MatchesMetadata("Movies/Dune/Dune.mkv", "Movies/Dune/dune.NFO") {
		t.Fatal("same-dir exact stem .nfo must match")
	}
}

func TestParseSubtitle(t *testing.T) {
	info, ok := ParseSubtitle("Movies/Dune (2021)/Dune.mkv", "Movies/Dune (2021)/Dune.zh-hans.forced.default.sdh.ASS")
	if !ok {
		t.Fatal("expected ParseSubtitle match")
	}
	if info.Codec != "ass" || info.Language != "zh-hans" || !info.IsForced || !info.IsDefault {
		t.Fatalf("unexpected SubtitleInfo: %+v", info)
	}
	if _, ok := ParseSubtitle("Movies/A/Film.mkv", "Movies/B/Film.en.srt"); ok {
		t.Fatal("cross-directory subtitle must not match")
	}
	if _, ok := ParseSubtitle("Movies/A/Film.mkv", "Movies/A/Film2.en.srt"); ok {
		t.Fatal("different stem subtitle must not match")
	}
}

func TestSeasonPosterTargetAndCandidates(t *testing.T) {
	if got := FormatSeasonPosterTarget(0); got != "season-specials" {
		t.Fatalf("season 0 = %q", got)
	}
	if got := FormatSeasonPosterTarget(1); got != "season01" {
		t.Fatalf("season 1 = %q", got)
	}
	if got := FormatSeasonPosterTarget(12); got != "season12" {
		t.Fatalf("season 12 = %q", got)
	}

	meta := MetadataCandidates("Movies/Arrival (2016)/Arrival.mkv")
	wantMeta := []string{
		"Movies/Arrival (2016)/Arrival.nfo",
		"Movies/Arrival (2016)/movie.nfo",
		"Movies/Arrival (2016)/tvshow.nfo",
		"Movies/Arrival (2016)/season.nfo",
	}
	if !slices.Equal(meta, wantMeta) {
		t.Fatalf("MetadataCandidates = %v, want %v", meta, wantMeta)
	}

	posters := PosterCandidates("Arrival.mkv")
	if posters[0] != "Arrival-poster.jpg" || posters[4] != "poster.jpg" || posters[8] != "folder.jpg" || len(posters) != 12 {
		t.Fatalf("PosterCandidates = %v", posters)
	}

	backdrops := BackdropCandidates("Movies/Arrival.mkv")
	if backdrops[0] != "Movies/Arrival-backdrop.jpg" || backdrops[4] != "Movies/Arrival-fanart.jpg" || backdrops[8] != "Movies/backdrop.jpg" || backdrops[12] != "Movies/fanart.jpg" || len(backdrops) != 16 {
		t.Fatalf("BackdropCandidates = %v", backdrops)
	}
}
