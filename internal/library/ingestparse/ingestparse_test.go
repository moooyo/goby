package ingestparse

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"testing"
)

func TestIgnoredNameAndCleanNameAndExtensionKind(t *testing.T) {
	for _, name := range []string{".hidden", "~temp", "movie.tmp", "movie.TMP", "clip.part", "clip.partial", "clip.download", "file~"} {
		if !IgnoredName(name) {
			t.Errorf("IgnoredName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"movie.mp4", "part1.mkv", "download_clip.mp4", "normal"} {
		if IgnoredName(name) {
			t.Errorf("IgnoredName(%q) = true, want false", name)
		}
	}
	if got := CleanName("  The.Big_Show...2025  "); got != "The Big Show 2025" {
		t.Errorf("CleanName = %q, want %q", got, "The Big Show 2025")
	}
	for _, v := range []string{"a.mp4", "a.MKV", "a.m2ts", "a.3gp", "a.webm"} {
		if got := ExtensionKind(v); got != KindVideo {
			t.Errorf("ExtensionKind(%q) = %q, want %q", v, got, KindVideo)
		}
	}
	for _, a := range []string{"a.mp3", "a.FLAC", "a.opus", "a.mka", "a.alac"} {
		if got := ExtensionKind(a); got != KindAudio {
			t.Errorf("ExtensionKind(%q) = %q, want %q", a, got, KindAudio)
		}
	}
	for _, other := range []string{"a.nfo", "a.srt", "a.jpg", "noext"} {
		if got := ExtensionKind(other); got != "" {
			t.Errorf("ExtensionKind(%q) = %q, want empty", other, got)
		}
	}
}

func TestTVNamingHelpers(t *testing.T) {
	if got := TVVirtualSeriesPath("Root"); got != TVFlatRootSeriesPath {
		t.Fatalf("TVVirtualSeriesPath(Root) = %q, want %q", got, TVFlatRootSeriesPath)
	}
	if got := TVVirtualSeriesPath("Planet Earth"); got != "//series/planet earth" {
		t.Fatalf("TVVirtualSeriesPath(Planet Earth) = %q", got)
	}
	for _, tc := range []struct {
		name string
		want int
		ok   bool
	}{
		{"Specials", 0, true},
		{"SPECIALS", 0, true},
		{"Season 1", 1, true},
		{"season_02", 2, true},
		{"Season.003", 3, true},
		{"Season-0", 0, true},
		{"Season 1000", 0, false},
		{"Extras", 0, false},
	} {
		got, ok := TVSeasonNumber(tc.name)
		if got != tc.want || ok != tc.ok {
			t.Errorf("TVSeasonNumber(%q) = (%d, %v), want (%d, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
	for _, disc := range []string{"Disc 1", "disk_02", "CD1", "cd.100"} {
		if !IsTVDiscDirectory(disc) {
			t.Errorf("IsTVDiscDirectory(%q) = false, want true", disc)
		}
	}
	for _, nonDisc := range []string{"Disc", "Disc 1000", "Season 1", "DVD 1"} {
		if IsTVDiscDirectory(nonDisc) {
			t.Errorf("IsTVDiscDirectory(%q) = true, want false", nonDisc)
		}
	}
}

func TestParseEpisodeFilenameAndPairAndTrack(t *testing.T) {
	ep, ok := ParseEpisodeFilename("Season 01/My.Show.S02E14.1080p.mkv")
	if !ok || ep.ShowName != "My Show" || ep.Season != 2 || ep.Episode != 14 {
		t.Fatalf("ParseEpisodeFilename = (%+v, %v)", ep, ok)
	}
	if _, ok := ParseEpisodeFilename("JustAMovie.2024.mkv"); ok {
		t.Fatal("unexpected episode match for movie filename")
	}

	pair, ok := ParseEpisodeFilePair("Show - S09E23E24 - 第 23-24 集.mkv")
	if !ok || pair != (EpisodePair{Season: 9, First: 23, Last: 24}) {
		t.Fatalf("ParseEpisodeFilePair = (%+v, %v)", pair, ok)
	}
	for _, bad := range []string{
		"Show.S01E03E05.mkv",
		"Show.S01E03E04 - 第 2-4 集.mkv",
		"Show.S01E03E04.1080p.mkv",
		"Show.S01E03E04.nfo",
		"Show.S01E01.cut.S01E03E04.mkv",
	} {
		if _, ok := ParseEpisodeFilePair(bad); ok {
			t.Errorf("ParseEpisodeFilePair(%q) unexpectedly matched", bad)
		}
	}

	track, ok := ParseTrackFilename("03 Opening Theme")
	if !ok || track.Number != 3 || track.Title != "Opening Theme" {
		t.Fatalf("ParseTrackFilename = (%+v, %v)", track, ok)
	}
	if _, ok := ParseTrackFilename("NoLeadingNumber"); ok {
		t.Fatal("unexpected track match")
	}
}

func TestParseAdditionalPart(t *testing.T) {
	part, ok := ParseAdditionalPart("Folder/Movie - Part2.mkv")
	if !ok || part != (AdditionalPartIdentity{Directory: "Folder", Stem: "Movie", Kind: "part", Index: 2}) {
		t.Fatalf("ParseAdditionalPart = (%+v, %v)", part, ok)
	}
	for _, bad := range []string{
		"Movie 2.mkv", "Movie.part0.mkv", "Movie.part17.mkv",
		"../Movie.part1.mkv", "Movie - CD01.mkv", "part1.mkv", `Movie\Name - part1.mkv`,
	} {
		if _, ok := ParseAdditionalPart(bad); ok {
			t.Errorf("ParseAdditionalPart(%q) unexpectedly matched", bad)
		}
	}
}

func TestNFOCandidates(t *testing.T) {
	cands, kind := FileNFOCandidates(filepath.FromSlash("Movies/Alpha/Alpha.mkv"), "Movie")
	want := []string{filepath.FromSlash("Movies/Alpha/Alpha.nfo"), filepath.FromSlash("Movies/Alpha/movie.nfo")}
	if kind != "movie" || !reflect.DeepEqual(cands, want) {
		t.Fatalf("FileNFOCandidates(Movie) = (%v, %q), want (%v, movie)", cands, kind, want)
	}
	// Deduplicate when movie filename is literally movie.mkv.
	cands, kind = FileNFOCandidates(filepath.FromSlash("Movies/Alpha/movie.mkv"), "Movie")
	wantDedup := []string{filepath.FromSlash("Movies/Alpha/movie.nfo")}
	if kind != "movie" || !reflect.DeepEqual(cands, wantDedup) {
		t.Fatalf("FileNFOCandidates(movie.mkv) = (%v, %q), want (%v, movie)", cands, kind, wantDedup)
	}
	cands, kind = FileNFOCandidates(filepath.FromSlash("Show/S01E01.mkv"), "Episode")
	if kind != "episodedetails" || len(cands) != 1 || cands[0] != filepath.FromSlash("Show/S01E01.nfo") {
		t.Fatalf("FileNFOCandidates(Episode) = (%v, %q)", cands, kind)
	}
	if cands, kind := FileNFOCandidates("a.mp3", "Audio"); cands != nil || kind != "" {
		t.Fatalf("FileNFOCandidates(Audio) = (%v, %q)", cands, kind)
	}

	for _, tc := range []struct {
		itemType, file, kind string
	}{
		{"Series", "tvshow.nfo", "tvshow"},
		{"Season", "season.nfo", "season"},
		{"MusicAlbum", "album.nfo", "album"},
	} {
		cands, kind := FolderNFOCandidate("dir", tc.itemType)
		if kind != tc.kind || len(cands) != 1 || cands[0] != filepath.Join("dir", tc.file) {
			t.Errorf("FolderNFOCandidate(%s) = (%v, %q)", tc.itemType, cands, kind)
		}
	}
	if cands, kind := FolderNFOCandidate("dir", "Folder"); cands != nil || kind != "" {
		t.Errorf("FolderNFOCandidate(Folder) = (%v, %q)", cands, kind)
	}
}

func TestClassifyTVDirectoryAndRootSeason(t *testing.T) {
	// tvshow.nfo wins unconditionally.
	if got := ClassifyTVDirectory([]DirEntrySummary{{Name: "tvshow.nfo", IsRegular: true}}, 0); got != TVDirectoryIsSeries {
		t.Fatalf("tvshow.nfo decision = %v, want IsSeries", got)
	}
	// Single-show numbered episodes -> IsSeries.
	if got := ClassifyTVDirectory([]DirEntrySummary{
		{Name: "Show.S01E01.mkv", IsRegular: true},
		{Name: "Show.S01E02.mkv", IsRegular: true},
	}, 0); got != TVDirectoryIsSeries {
		t.Fatalf("single-show decision = %v, want IsSeries", got)
	}
	// Mixed-show flat folder -> NotSeries (unless season lookahead).
	if got := ClassifyTVDirectory([]DirEntrySummary{
		{Name: "Alpha.S01E01.mkv", IsRegular: true},
		{Name: "Beta.S01E01.mkv", IsRegular: true},
	}, 1); got != TVDirectoryNotSeries {
		t.Fatalf("mixed-show decision = %v, want NotSeries", got)
	}
	// Leaf loose video without subdirectories -> IsSeries.
	if got := ClassifyTVDirectory([]DirEntrySummary{
		{Name: "Pilot.mkv", IsRegular: true},
	}, 0); got != TVDirectoryIsSeries {
		t.Fatalf("leaf video decision = %v, want IsSeries", got)
	}
	// Season subdirectory with remainingDepth >= 1 -> NeedsSeasonLookahead; with depth 0 -> NotSeries.
	seasonEntries := []DirEntrySummary{{Name: "Season 01", IsDir: true}}
	if got := ClassifyTVDirectory(seasonEntries, 1); got != TVDirectoryNeedsSeasonLookahead {
		t.Fatalf("season lookahead decision = %v, want NeedsSeasonLookahead", got)
	}
	if got := ClassifyTVDirectory(seasonEntries, 0); got != TVDirectoryNotSeries {
		t.Fatalf("season depth=0 decision = %v, want NotSeries", got)
	}

	// Root season classification.
	if got := ClassifyTVRootSeason([]DirEntrySummary{{Name: "tvshow.nfo", IsRegular: true}, {Name: "ep.mkv", IsRegular: true}}); got != TVRootSeasonBlockedByShowNFO {
		t.Fatalf("root season tvshow.nfo = %v", got)
	}
	if got := ClassifyTVRootSeason([]DirEntrySummary{{Name: "ep.mkv", IsRegular: true}}); got != TVRootSeasonHasDirectVideo {
		t.Fatalf("root season direct video = %v", got)
	}
	if got := ClassifyTVRootSeason([]DirEntrySummary{{Name: "Disc 1", IsDir: true}}); got != TVRootSeasonNeedsDiscLookahead {
		t.Fatalf("root season disc = %v", got)
	}
}

func TestClassifyScannedMedia(t *testing.T) {
	// Movie in movies library.
	cls := ClassifyScannedMedia("movies", "Movies", "SciFi/Alien.1979.mkv", KindVideo, MediaHierarchy{ParentID: "folder-1"}, EmbeddedMusicMeta{})
	if cls.ItemType != "Movie" || cls.Name != "Alien 1979" || cls.ParentID != "folder-1" {
		t.Fatalf("movie cls = %+v", cls)
	}

	// Episode with virtual series fallback to rootBaseName when show prefix is empty.
	cls = ClassifyScannedMedia("tvshows", "MyRootShow", "S02E05.mkv", KindVideo, MediaHierarchy{ParentID: "lib-1"}, EmbeddedMusicMeta{})
	if cls.ItemType != "Episode" || cls.ParentIndex != 2 || cls.IndexNumber != 5 || !cls.ParentNumberDefined ||
		!cls.NeedVirtualSeries || cls.VirtualSeriesName != "MyRootShow" || !cls.NeedVirtualSeason {
		t.Fatalf("virtual episode cls = %+v", cls)
	}

	// Episode inside matching physical series & season needs neither virtual series nor season.
	cls = ClassifyScannedMedia("mixed", "Mixed", "Show/Season 02/Show.S02E05.mkv", KindVideo, MediaHierarchy{
		ParentID: "season-2", SeriesID: "series-1", SeasonID: "season-2", SeasonNumber: 2,
	}, EmbeddedMusicMeta{})
	if cls.ItemType != "Episode" || cls.NeedVirtualSeries || cls.NeedVirtualSeason || cls.ParentID != "season-2" {
		t.Fatalf("physical episode cls = %+v", cls)
	}

	// Unnumbered video inside physical TV season inherits season numbering.
	cls = ClassifyScannedMedia("tvshows", "TV", "Show/Season 03/Bonus.mkv", KindVideo, MediaHierarchy{
		ParentID: "season-3", SeriesID: "series-1", SeasonID: "season-3", SeasonNumber: 3,
	}, EmbeddedMusicMeta{})
	if cls.ItemType != "Episode" || cls.ParentID != "season-3" || cls.ParentIndex != 3 || !cls.ParentNumberDefined {
		t.Fatalf("unnumbered episode cls = %+v", cls)
	}

	// Audio with track prefix and embedded tag override.
	cls = ClassifyScannedMedia("music", "Music", "Album/02 - Track Name.flac", KindAudio, MediaHierarchy{
		ParentID: "folder-1", AlbumID: "album-1",
	}, EmbeddedMusicMeta{Title: "Embedded Title", TrackNumber: 7, DiscNumber: 2, ApplyTrackNumbers: true})
	if cls.ItemType != "Audio" || cls.ParentID != "album-1" || cls.Name != "Embedded Title" || cls.IndexNumber != 7 || cls.ParentIndex != 2 {
		t.Fatalf("audio cls = %+v", cls)
	}
}

func TestClassifyThemeAndExtraPaths(t *testing.T) {
	theme, err := ClassifyThemePath("Movies/Seed/theme.mp3", 0)
	if err != nil || !theme.Reserved || theme.Kind != ThemePathKindSong || theme.OwnerDirectory != "Movies/Seed" || theme.Layout != ThemePathLayoutFile {
		t.Fatalf("theme file = (%+v, %v)", theme, err)
	}
	if _, err := ClassifyThemePath("../theme.mp3", 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for traversal, got %v", err)
	}
	if _, err := ClassifyThemePath("theme.mp3", fs.ModeSymlink); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for symlink, got %v", err)
	}

	extra, err := ClassifyExtraPath("Film/featurettes/Alpha.mp4", 0)
	if err != nil || !extra.Reserved || extra.Kind != ExtraKindClip || extra.OwnerDirectory != "Film" || extra.Boundary != "Film/featurettes" {
		t.Fatalf("extra clip = (%+v, %v)", extra, err)
	}
	if _, err := ClassifyExtraPath("Film/featurettes/Alpha.mp4", fs.ModeNamedPipe); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for fifo, got %v", err)
	}

	// Movies suppresses nested theme inside extra; tvshows does not.
	movieNested, err := ClassifyScannedThemePath("movies", "Film/featurettes/backdrops/hidden.mp4", 0)
	if err != nil || movieNested.Reserved || movieNested.Kind != ThemePathKindNone {
		t.Fatalf("movies nested theme = (%+v, %v)", movieNested, err)
	}
	tvNested, err := ClassifyScannedThemePath("tvshows", "Film/featurettes/backdrops/hidden.mp4", 0)
	if err != nil || !tvNested.Reserved || tvNested.Kind != ThemePathKindVideo {
		t.Fatalf("tvshows nested theme = (%+v, %v)", tvNested, err)
	}
}

func TestProbePolicyAndRootRouteDomains(t *testing.T) {
	if got := SelectScanProbeTier("movies", KindVideo, true, false, true, true); got != ProbeTierBasicVideo {
		t.Fatalf("movies ordinary video = %v, want BasicVideo", got)
	}
	if got := SelectScanProbeTier("movies", KindVideo, true, true, true, true); got != ProbeTierFull {
		t.Fatalf("ForceProbe video = %v, want Full", got)
	}
	if got := SelectScanProbeTier("movies", KindVideo, false, false, true, true); got != ProbeTierFull {
		t.Fatalf("theme/extra role video = %v, want Full", got)
	}
	if got := SelectScanProbeTier("music", KindAudio, true, false, true, true); got != ProbeTierBasicAudio {
		t.Fatalf("music ordinary audio = %v, want BasicAudio", got)
	}
	if got := SelectScanProbeTier("movies", KindAudio, true, false, true, true); got != ProbeTierFull {
		t.Fatalf("movies audio = %v, want Full", got)
	}
	if got := SelectScanProbeTier("mixed", KindAudio, true, false, true, false); got != ProbeTierFull {
		t.Fatalf("mixed audio without basic prober = %v, want Full", got)
	}

	domain, domains, ok := ResolveRootRouteDomains("/media/movies/4k", []string{"/media", "/media/movies", "/media/movies/4k", "/other"})
	if !ok || domain != "/media" || !reflect.DeepEqual(domains, []string{"/media", "/media/movies", "/media/movies/4k"}) {
		t.Fatalf("ResolveRootRouteDomains = (%q, %v, %v)", domain, domains, ok)
	}
	if _, _, ok := ResolveRootRouteDomains("/media/unconfigured", []string{"/media"}); ok {
		t.Fatal("unconfigured exact root must be rejected")
	}
	// Exceeding MaxScanRouteDomains fails closed.
	many := make([]string, 0, MaxScanRouteDomains+2)
	cur := ""
	for i := 0; i <= MaxScanRouteDomains+1; i++ {
		cur += fmt.Sprintf("/d%d", i)
		many = append(many, cur)
	}
	if _, _, ok := ResolveRootRouteDomains(cur, many); ok {
		t.Fatal("route exceeding MaxScanRouteDomains must be rejected")
	}
}
