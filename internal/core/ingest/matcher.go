package ingest

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Canonical item kinds aligned with RFC v1.2 catalog_items.kind.
const (
	ItemKindMovie   = "movie"
	ItemKindSeries  = "series"
	ItemKindSeason  = "season"
	ItemKindEpisode = "episode"
	ItemKindAlbum   = "album"
	ItemKindTrack   = "track"
	ItemKindOther   = "other"
)

// Library kinds aligned with RFC v1.2 libraries.kind.
const (
	LibraryKindMovie = "movie"
	LibraryKindTV    = "tv"
	LibraryKindMusic = "music"
	LibraryKindMixed = "mixed"
)

// DefaultVersionLabel is assigned when a media filename does not specify an edition or quality tag.
const DefaultVersionLabel = "default"

// DefaultOrderingScheme matches RFC v1.2 catalog_orderings.scheme default.
const DefaultOrderingScheme = "aired"

var (
	videoExtensions = map[string]string{
		".mp4":  "mp4",
		".m4v":  "mp4",
		".mkv":  "mkv",
		".webm": "webm",
		".mov":  "mov",
		".avi":  "avi",
		".ts":   "mpegts",
		".m2ts": "mpegts",
	}

	audioExtensions = map[string]string{
		".flac": "flac",
		".mp3":  "mp3",
		".ogg":  "ogg",
		".opus": "opus",
		".m4a":  "mp4",
	}

	subtitleSidecarExtensions = map[string]string{
		".srt": "subrip",
		".ass": "ass",
		".ssa": "ssa",
		".vtt": "webvtt",
		".sup": "pgs",
	}

	artworkSidecarExtensions = map[string]struct{}{
		".jpg":  {},
		".jpeg": {},
		".png":  {},
		".webp": {},
	}
)

var (
	reSeasonEpisode       = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])s(\d{1,3})[\s._\-]*e(\d{1,4})((?:[\s._\-]*e\d{1,4})+|-e?\d{1,3})?(?:$|[\s._\-\)\]])`)
	reAltSeasonEpisode    = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])(\d{1,2})x(\d{1,3})((?:-\d{1,2}x\d{1,3})+|-?\d{1,3})?(?:$|[\s._\-\)\]])`)
	reVerboseEpisode      = regexp.MustCompile(`(?i)season[\s._\-]*(\d{1,3})[\s._\-]+(?:episode|ep\.?)[\s._\-]*(\d{1,4})`)
	reDateEpisode         = regexp.MustCompile(`(?:^|[\s._\-\(\[])((?:19|20)\d{2})[\._\-](0[1-9]|1[0-2])[\._\-](0[1-9]|[12]\d|3[01])(?:$|[\s._\-\)\]])`)
	reEpisodeOnly         = regexp.MustCompile(`(?i)(?:^|[\s._\-])(?:e|ep\.?|episode[\s._\-]*)(\d{1,4})(?:$|[\s._\-])`)
	reLeadingBracketGroup = regexp.MustCompile(`^\s*\[([^\[\]]+)\]\s*`)
	reAnimeAbsEpisode     = regexp.MustCompile(`(?i)\s+-\s+(\d{1,4})(?:v\d+)?(\s*[\[\(]|\s+-\s+|\s+|$)`)
	reEndEpNum            = regexp.MustCompile(`(\d{1,4})`)
	reProviderIDTag       = regexp.MustCompile(`(?i)[\{\[\(]\s*(tmdb|imdb|tvdb|anidb)(?:id)?\s*[-:=]\s*(tt\d+|\d+)\s*[\}\]\)]`)
	reSeasonDir           = regexp.MustCompile(`(?i)^(?:season[\s._\-]*|s)(\d{1,3})$`)
	reParenYear           = regexp.MustCompile(`[\(\[]((?:19|20)\d{2})[\)\]]`)
	reFourDigitYear       = regexp.MustCompile(`((?:19|20)\d{2})`)
	reTrailingPart        = regexp.MustCompile(`(?i)[\s._\-]+(?:cd|disc|disk|dvd|part|pt)[\s._\-]*(\d{1,2})$`)
	reBracketedTag        = regexp.MustCompile(`\[([^\[\]]+)\]`)
	reParenTag            = regexp.MustCompile(`\(([^\(\)]+)\)`)
	reTrackPrefix         = regexp.MustCompile(`^(?:(\d{1,2})[\-])?(\d{1,3})(?:[\s._\-]+)(.+)$`)
	reVersionToken        = regexp.MustCompile(`(?i)\b(?:2160p|1080p|720p|576p|480p|4k|8k|uhd|fhd|hd|sd|remux|bluray|blu-ray|bdrip|brrip|web-dl|webdl|webrip|hdtv|dvdrip|hdr|hdr10|hdr10\+|dv|dovi|sdr|hevc|h\.?265|x265|h\.?264|x264|av1|vp9|atmos|truehd|dts|dts-hd|ac3|eac3|aac|flac|imax|3d|extended|unrated|theatrical|remastered|open[\s._\-]*matte|director'?s?[\s._\-]*cut|final[\s._\-]*cut|special[\s._\-]*edition)\b`)
)

// ParsedMedia holds protocol-neutral identity and hierarchy attributes extracted
// purely from a media file's library kind and storage-relative path.
type ParsedMedia struct {
	RelPath            string
	Kind               string // movie, episode, track, other
	Title              string
	SortTitle          string
	ReleaseYear        int16
	VersionLabel       string
	PartIndex          int
	CanonicalKey       string
	OrderingScheme     string
	SeriesTitle        string
	SeriesSortTitle    string
	SeriesCanonicalKey string
	SeasonNumber       int
	HasSeason          bool
	SeasonTitle        string
	SeasonCanonicalKey string
	EpisodeNumber      int
	EndEpisodeNumber   int
	AirDate            string
	ExternalIDs        map[string]string
	ArtistName         string
	AlbumTitle         string
	AlbumSortTitle     string
	AlbumCanonicalKey  string
	DiscNumber         int
	TrackNumber        int
}

// SubtitleSidecarInfo describes a sidecar subtitle matched to a media asset.
type SubtitleSidecarInfo struct {
	RelPath   string
	Codec     string
	Language  string
	Title     string
	IsDefault bool
	IsForced  bool
}

// IsVideoFile reports whether relPath has a supported video container extension.
func IsVideoFile(relPath string) bool {
	ext := strings.ToLower(path.Ext(relPath))
	_, ok := videoExtensions[ext]
	return ok
}

// IsAudioFile reports whether relPath has a supported audio container extension.
func IsAudioFile(relPath string) bool {
	ext := strings.ToLower(path.Ext(relPath))
	_, ok := audioExtensions[ext]
	return ok
}

// IsDiscFragment reports whether relPath resides inside a raw optical disc
// folder structure (Blu-ray BDMV/CERTIFICATE or DVD VIDEO_TS/AUDIO_TS) that
// should not be ingested as individual media files.
func IsDiscFragment(relPath string) bool {
	clean := normalizeRelPath(relPath)
	if clean == "" {
		return false
	}
	dir := path.Dir(clean)
	if dir == "." || dir == "" {
		return false
	}
	for seg := range strings.SplitSeq(dir, "/") {
		switch strings.ToUpper(seg) {
		case "BDMV", "CERTIFICATE", "VIDEO_TS", "AUDIO_TS":
			return true
		}
	}
	return false
}

// IsMediaFile reports whether relPath has a supported video or audio media extension
// and is not a raw Blu-ray/DVD disc fragment.
func IsMediaFile(relPath string) bool {
	if IsDiscFragment(relPath) {
		return false
	}
	return IsVideoFile(relPath) || IsAudioFile(relPath)
}

// ContainerHint returns a normalized container name inferred from relPath's extension.
func ContainerHint(relPath string) string {
	ext := strings.ToLower(path.Ext(relPath))
	if c, ok := videoExtensions[ext]; ok {
		return c
	}
	if c, ok := audioExtensions[ext]; ok {
		return c
	}
	return strings.TrimPrefix(ext, ".")
}

// IsSubtitleSidecar reports whether relPath is a recognized subtitle sidecar file.
func IsSubtitleSidecar(relPath string) bool {
	ext := strings.ToLower(path.Ext(relPath))
	_, ok := subtitleSidecarExtensions[ext]
	return ok
}

// IsMetadataSidecar reports whether relPath is a recognized local metadata sidecar
// (.nfo or .goby.json).
func IsMetadataSidecar(relPath string) bool {
	lower := strings.ToLower(relPath)
	return strings.HasSuffix(lower, ".nfo") || strings.HasSuffix(lower, ".goby.json")
}

// IsArtworkSidecar reports whether relPath is a recognized local artwork sidecar
// (poster, folder, backdrop, or fanart image).
func IsArtworkSidecar(relPath string) bool {
	ext := strings.ToLower(path.Ext(relPath))
	if _, ok := artworkSidecarExtensions[ext]; !ok {
		return false
	}
	base := strings.ToLower(path.Base(relPath))
	stem := strings.TrimSuffix(base, ext)
	switch stem {
	case "poster", "folder", "backdrop", "fanart":
		return true
	}
	return strings.HasSuffix(stem, "-poster") ||
		strings.HasSuffix(stem, "-backdrop") ||
		strings.HasSuffix(stem, "-fanart")
}

// IsSidecarFile reports whether relPath is a subtitle, metadata, or artwork sidecar.
func IsSidecarFile(relPath string) bool {
	return IsSubtitleSidecar(relPath) || IsMetadataSidecar(relPath) || IsArtworkSidecar(relPath)
}

// ParseSubtitleSidecar checks whether sidecarRelPath belongs to mediaRelPath
// (same directory and matching filename stem) and extracts language/flag hints.
func ParseSubtitleSidecar(mediaRelPath, sidecarRelPath string) (SubtitleSidecarInfo, bool) {
	ext := strings.ToLower(path.Ext(sidecarRelPath))
	codec, ok := subtitleSidecarExtensions[ext]
	if !ok {
		return SubtitleSidecarInfo{}, false
	}

	mediaPath := normalizeRelPath(mediaRelPath)
	sidecarPath := normalizeRelPath(sidecarRelPath)
	if path.Dir(mediaPath) != path.Dir(sidecarPath) {
		return SubtitleSidecarInfo{}, false
	}

	mediaBase := path.Base(mediaPath)
	mediaStem := strings.TrimSuffix(mediaBase, path.Ext(mediaBase))
	sidecarBase := path.Base(sidecarPath)
	sidecarStem := strings.TrimSuffix(sidecarBase, path.Ext(sidecarBase))

	lowerMedia := strings.ToLower(mediaStem)
	lowerSidecar := strings.ToLower(sidecarStem)

	var remainder string
	switch {
	case lowerSidecar == lowerMedia:
		remainder = ""
	case strings.HasPrefix(lowerSidecar, lowerMedia+"."):
		remainder = sidecarStem[len(mediaStem)+1:]
	default:
		return SubtitleSidecarInfo{}, false
	}

	info := SubtitleSidecarInfo{
		RelPath: sidecarPath,
		Codec:   codec,
		Title:   sidecarBase,
	}

	if remainder != "" {
		tokens := strings.Split(remainder, ".")
		for _, rawTok := range tokens {
			tok := strings.TrimSpace(rawTok)
			lower := strings.ToLower(tok)
			switch lower {
			case "":
				continue
			case "forced":
				info.IsForced = true
			case "default":
				info.IsDefault = true
			case "sdh", "cc", "hi":
				continue
			default:
				if info.Language == "" && looksLikeLangTag(lower) {
					info.Language = lower
				}
			}
		}
	}

	return info, true
}

// matchesMetadataSidecar reports whether metaRelPath applies to mediaRelPath.
// In addition to same-directory sidecars, tvshow.nfo and series.goby.json in an
// immediate parent series directory match episodes inside a season subdirectory
// (e.g. "Show/tvshow.nfo" matches "Show/Season 1/S01E01.mkv").
func matchesMetadataSidecar(mediaRelPath, metaRelPath string) bool {
	if !IsMetadataSidecar(metaRelPath) {
		return false
	}
	mediaPath := normalizeRelPath(mediaRelPath)
	metaPath := normalizeRelPath(metaRelPath)
	mediaDir := path.Dir(mediaPath)
	metaDir := path.Dir(metaPath)
	metaBase := strings.ToLower(path.Base(metaPath))

	if mediaDir != metaDir {
		// Allow parent-directory tvshow.nfo / series.goby.json for episodes/seasons
		// stored beneath a season subdirectory.
		if mediaDir != "." && path.Dir(mediaDir) == metaDir {
			return metaBase == "tvshow.nfo" || metaBase == "series.goby.json"
		}
		return false
	}

	mediaBase := path.Base(mediaPath)
	mediaStem := strings.ToLower(strings.TrimSuffix(mediaBase, path.Ext(mediaBase)))

	var metaStem string
	if strings.HasSuffix(metaBase, ".goby.json") {
		metaStem = strings.TrimSuffix(metaBase, ".goby.json")
	} else {
		metaStem = strings.TrimSuffix(metaBase, path.Ext(metaBase))
	}

	if metaStem == mediaStem {
		return true
	}
	switch metaBase {
	case "movie.nfo", "tvshow.nfo", "season.nfo", "album.nfo", "artist.nfo",
		"metadata.goby.json", "movie.goby.json", "series.goby.json", "season.goby.json", "album.goby.json":
		return true
	}
	return false
}

// ParsePath parses a storage-relative media path into a canonical ParsedMedia identity.
// Multiple editions/resolutions of the same underlying work (for example,
// "Movie (2024) - 4K.mkv" and "Movie (2024) - 1080p.mkv") deterministically produce
// the same CanonicalKey with distinct VersionLabels.
func ParsePath(libraryKind, relPath string) ParsedMedia {
	cleanPath := normalizeRelPath(relPath)
	libKind := strings.ToLower(strings.TrimSpace(libraryKind))
	base := path.Base(cleanPath)
	rawStem := strings.TrimSuffix(base, path.Ext(base))

	dir := path.Dir(cleanPath)
	var dirs []string
	var externalIDs map[string]string
	if dir != "." && dir != "" {
		rawDirs := strings.Split(dir, "/")
		dirs = make([]string, len(rawDirs))
		for i, d := range rawDirs {
			dirs[i], externalIDs = extractAndStripProviderIDs(d, externalIDs)
		}
	}
	stem, externalIDs := extractAndStripProviderIDs(rawStem, externalIDs)

	var parsed ParsedMedia
	switch {
	case libKind == LibraryKindMusic || IsAudioFile(cleanPath):
		parsed = parseTrack(cleanPath, stem, dirs)
	case libKind == LibraryKindTV:
		parsed = parseEpisode(cleanPath, stem, dirs, true)
	case libKind == "" || libKind == LibraryKindMixed:
		if ep, ok := tryParseEpisode(cleanPath, stem, dirs); ok {
			parsed = ep
		} else {
			parsed = parseMovie(cleanPath, stem, dirs)
		}
	default:
		parsed = parseMovie(cleanPath, stem, dirs)
	}
	if len(externalIDs) > 0 {
		parsed.ExternalIDs = externalIDs
		applyExternalCanonicalKeys(&parsed)
	}
	return parsed
}

// externalIDPriority defines the canonical provider precedence order when
// deriving deterministic Stage-1 canonical keys from filename/directory tags.
var externalIDPriority = []string{"tmdb", "imdb", "tvdb", "anidb"}

// ExternalCanonicalKey returns a deterministic canonical identity key derived
// from the highest-priority provider ID in externalIDs (priority: tmdb, imdb,
// tvdb, anidb), such as "movie:ext:tmdb:129" or "series:ext:tvdb:81189".
// Returns ("", false) when kind is empty or no supported external ID is present.
func ExternalCanonicalKey(kind string, externalIDs map[string]string) (string, bool) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" || len(externalIDs) == 0 {
		return "", false
	}
	for _, provider := range externalIDPriority {
		id := strings.TrimSpace(externalIDs[provider])
		if id == "" {
			continue
		}
		if provider == "imdb" {
			id = strings.ToLower(id)
		}
		return fmt.Sprintf("%s:ext:%s:%s", k, provider, id), true
	}
	return "", false
}

func applyExternalCanonicalKeys(parsed *ParsedMedia) {
	if parsed == nil || len(parsed.ExternalIDs) == 0 {
		return
	}
	switch parsed.Kind {
	case ItemKindMovie:
		if extKey, ok := ExternalCanonicalKey(ItemKindMovie, parsed.ExternalIDs); ok {
			parsed.CanonicalKey = extKey
		}
	case ItemKindEpisode:
		if extKey, ok := ExternalCanonicalKey(ItemKindSeries, parsed.ExternalIDs); ok {
			seriesIdentity := strings.TrimPrefix(extKey, "series:")
			parsed.SeriesCanonicalKey = extKey
			if parsed.SeasonCanonicalKey != "" {
				parsed.SeasonCanonicalKey = fmt.Sprintf("season:%s:s%02d", seriesIdentity, parsed.SeasonNumber)
			}
			switch {
			case parsed.AirDate != "":
				parsed.CanonicalKey = fmt.Sprintf("episode:%s:%s", seriesIdentity, parsed.AirDate)
			case parsed.EpisodeNumber > 0:
				parsed.CanonicalKey = fmt.Sprintf("episode:%s:s%02de%02d", seriesIdentity, parsed.SeasonNumber, parsed.EpisodeNumber)
			default:
				parsed.CanonicalKey = fmt.Sprintf("episode:%s:s%02d:%s", seriesIdentity, parsed.SeasonNumber, slugify(parsed.Title))
			}
		}
	}
}

func extractAndStripProviderIDs(s string, dst map[string]string) (string, map[string]string) {
	matches := reProviderIDTag.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return s, dst
	}
	if dst == nil {
		dst = make(map[string]string, len(matches))
	}
	for _, m := range matches {
		provider := strings.ToLower(strings.TrimSpace(m[1]))
		id := strings.TrimSpace(m[2])
		if provider == "imdb" {
			id = strings.ToLower(id)
		}
		if provider != "" && id != "" {
			dst[provider] = id
		}
	}
	cleaned := reProviderIDTag.ReplaceAllString(s, " ")
	return collapseSpaces(cleaned), dst
}

func parseMovie(cleanPath, stem string, dirs []string) ParsedMedia {
	working := strings.TrimSpace(stem)
	partIdx := 0

	// Extract trailing bracket tags and trailing multi-part suffix in either order:
	// e.g. "Movie (2024) - CD1 [1080p]" or "Movie (2024) [1080p] - Part 2".
	working, partIdx = stripTrailingPart(working)

	var bracketTags []string
	var titlePart string
	var versionPart string
	var year int16

	if loc := reParenYear.FindStringSubmatchIndex(working); loc != nil {
		// Use the last parenthesized/bracketed year so titles like "2001 (1968)" resolve cleanly.
		all := reParenYear.FindAllStringSubmatchIndex(working, -1)
		best := all[len(all)-1]
		titlePart = working[:best[0]]
		y, _ := strconv.Atoi(working[best[2]:best[3]])
		year = int16(y)
		after := working[best[1]:]
		after, p2 := stripTrailingPart(after)
		if partIdx == 0 && p2 > 0 {
			partIdx = p2
		}
		versionPart = cleanVersionLabel(after)
	} else if loc := findBareYear(working); loc != nil {
		titlePart = working[:loc[0]]
		y, _ := strconv.Atoi(working[loc[2]:loc[3]])
		year = int16(y)
		after := working[loc[1]:]
		after, p2 := stripTrailingPart(after)
		if partIdx == 0 && p2 > 0 {
			partIdx = p2
		}
		versionPart = cleanVersionLabel(after)
	} else {
		// Extract bracketed tags such as "[4K REMUX]" before splitting on " - ".
		stripped := reBracketedTag.ReplaceAllStringFunc(working, func(match string) string {
			inner := strings.TrimSpace(match[1 : len(match)-1])
			if inner != "" {
				bracketTags = append(bracketTags, inner)
			}
			return " "
		})
		stripped, p2 := stripTrailingPart(strings.TrimSpace(stripped))
		if partIdx == 0 && p2 > 0 {
			partIdx = p2
		}

		// If the filename uses "Title - Version" format, split when the suffix looks
		// like a version/edition label or matches the parent folder name.
		titlePart = stripped
		if dashIdx := strings.Index(stripped, " - "); dashIdx > 0 {
			left := strings.TrimSpace(stripped[:dashIdx])
			right := strings.TrimSpace(stripped[dashIdx+3:])
			if right != "" && (looksLikeVersion(right) || parentMatchesTitle(dirs, left)) {
				titlePart = left
				versionPart = cleanVersionLabel(right)
			}
		}
		if len(bracketTags) > 0 {
			joined := cleanVersionLabel(strings.Join(bracketTags, " "))
			if versionPart == "" {
				versionPart = joined
			} else if joined != "" {
				versionPart = versionPart + " " + joined
			}
		}
	}

	// Inherit release year from immediate parent directory if absent from filename.
	if year == 0 && len(dirs) > 0 {
		if py := extractYearFromDir(dirs[len(dirs)-1]); py > 0 {
			year = py
		}
	}

	title := cleanDisplayTitle(titlePart)
	if title == "" && len(dirs) > 0 {
		dirTitle, dirYear := splitTitleAndYear(dirs[len(dirs)-1])
		title = cleanDisplayTitle(dirTitle)
		if year == 0 && dirYear > 0 {
			year = dirYear
		}
	}
	if title == "" {
		title = cleanDisplayTitle(stem)
	}

	if versionPart == "" {
		versionPart = DefaultVersionLabel
	}

	slug := slugify(title)
	if slug == "" {
		slug = slugify(cleanPath)
	}
	canonicalKey := "movie:" + slug
	if year > 0 {
		canonicalKey = fmt.Sprintf("movie:%s:%d", slug, year)
	}

	return ParsedMedia{
		RelPath:        cleanPath,
		Kind:           ItemKindMovie,
		Title:          title,
		SortTitle:      makeSortTitle(title),
		ReleaseYear:    year,
		VersionLabel:   versionPart,
		PartIndex:      partIdx,
		CanonicalKey:   canonicalKey,
		OrderingScheme: DefaultOrderingScheme,
	}
}

func stripLeadingSubGroup(s string) (string, bool) {
	loc := reLeadingBracketGroup.FindStringSubmatchIndex(s)
	if loc == nil {
		return s, false
	}
	inner := strings.TrimSpace(s[loc[2]:loc[3]])
	rest := strings.TrimSpace(s[loc[1]:])
	if inner == "" || rest == "" {
		return s, false
	}
	// Do not strip if the bracketed tag itself is an episode marker (e.g. "[S01E01]").
	if reSeasonEpisode.MatchString(inner) || reAltSeasonEpisode.MatchString(inner) || reDateEpisode.MatchString(inner) {
		return s, false
	}
	return rest, true
}

func matchAnimeAbsEpisode(s string) (epNum int, beforeMatch, afterMatch string, ok bool) {
	loc := reAnimeAbsEpisode.FindStringSubmatchIndex(s)
	if loc == nil {
		return 0, "", "", false
	}
	n, err := strconv.Atoi(s[loc[2]:loc[3]])
	if err != nil || n <= 0 || (n >= 1900 && n <= 2099) {
		return 0, "", "", false
	}
	before := strings.TrimSpace(s[:loc[0]])
	if before == "" {
		return 0, "", "", false
	}
	return n, before, s[loc[4]:], true
}

func parseMultiEpRange(extra string, startEp int) (endEp int, ok bool) {
	if extra == "" {
		return 0, false
	}
	nums := reEndEpNum.FindAllString(extra, -1)
	if len(nums) == 0 {
		return 0, false
	}
	candEnd, err := strconv.Atoi(nums[len(nums)-1])
	if err != nil || candEnd <= startEp {
		return 0, false
	}
	hasMarker := strings.ContainsAny(extra, "eExX")
	if !hasMarker && candEnd-startEp > 20 {
		return 0, false
	}
	return candEnd, true
}

func tryParseEpisode(cleanPath, stem string, dirs []string) (ParsedMedia, bool) {
	if reSeasonEpisode.MatchString(stem) || reAltSeasonEpisode.MatchString(stem) ||
		reVerboseEpisode.MatchString(stem) || reDateEpisode.MatchString(stem) {
		return parseEpisode(cleanPath, stem, dirs, false), true
	}
	stripped, hasSubGroup := stripLeadingSubGroup(stem)
	if hasSubGroup {
		if _, _, _, ok := matchAnimeAbsEpisode(stripped); ok {
			return parseEpisode(cleanPath, stem, dirs, false), true
		}
	}
	if _, ok := seasonFromDirs(dirs); ok {
		if reEpisodeOnly.MatchString(stem) {
			return parseEpisode(cleanPath, stem, dirs, false), true
		}
		if _, _, _, ok := matchAnimeAbsEpisode(stripped); ok {
			return parseEpisode(cleanPath, stem, dirs, false), true
		}
	}
	return ParsedMedia{}, false
}

func parseEpisode(cleanPath, stem string, dirs []string, forceEpisode bool) ParsedMedia {
	working, partIdx := stripTrailingPart(strings.TrimSpace(stem))
	working, _ = stripLeadingSubGroup(working)

	var seasonNum int
	var hasSeason bool
	var epNum int
	var endEpNum int
	var airDate string
	var beforeMatch, afterMatch string
	matched := false

	if loc := reSeasonEpisode.FindStringSubmatchIndex(working); loc != nil {
		seasonNum, _ = strconv.Atoi(working[loc[2]:loc[3]])
		epNum, _ = strconv.Atoi(working[loc[4]:loc[5]])
		hasSeason = true
		beforeMatch = working[:loc[0]]
		afterMatch = working[loc[1]:]
		if loc[6] >= 0 && loc[7] > loc[6] {
			extra := working[loc[6]:loc[7]]
			if parsedEnd, ok := parseMultiEpRange(extra, epNum); ok {
				endEpNum = parsedEnd
			} else {
				afterMatch = extra + afterMatch
			}
		}
		matched = true
	} else if loc := reAltSeasonEpisode.FindStringSubmatchIndex(working); loc != nil {
		seasonNum, _ = strconv.Atoi(working[loc[2]:loc[3]])
		epNum, _ = strconv.Atoi(working[loc[4]:loc[5]])
		hasSeason = true
		beforeMatch = working[:loc[0]]
		afterMatch = working[loc[1]:]
		if loc[6] >= 0 && loc[7] > loc[6] {
			extra := working[loc[6]:loc[7]]
			if parsedEnd, ok := parseMultiEpRange(extra, epNum); ok {
				endEpNum = parsedEnd
			} else {
				afterMatch = extra + afterMatch
			}
		}
		matched = true
	} else if loc := reVerboseEpisode.FindStringSubmatchIndex(working); loc != nil {
		seasonNum, _ = strconv.Atoi(working[loc[2]:loc[3]])
		epNum, _ = strconv.Atoi(working[loc[4]:loc[5]])
		hasSeason = true
		beforeMatch = working[:loc[0]]
		afterMatch = working[loc[1]:]
		matched = true
	} else if loc := reDateEpisode.FindStringSubmatchIndex(working); loc != nil {
		y, _ := strconv.Atoi(working[loc[2]:loc[3]])
		m, _ := strconv.Atoi(working[loc[4]:loc[5]])
		d, _ := strconv.Atoi(working[loc[6]:loc[7]])
		airDate = fmt.Sprintf("%04d-%02d-%02d", y, m, d)
		seasonNum = y
		hasSeason = true
		epNum = m*100 + d
		beforeMatch = working[:loc[0]]
		afterMatch = working[loc[1]:]
		matched = true
	} else if loc := reEpisodeOnly.FindStringSubmatchIndex(working); loc != nil {
		epNum, _ = strconv.Atoi(working[loc[2]:loc[3]])
		beforeMatch = working[:loc[0]]
		afterMatch = working[loc[1]:]
		matched = true
	} else if n, before, after, ok := matchAnimeAbsEpisode(working); ok {
		epNum = n
		beforeMatch = before
		afterMatch = after
		matched = true
	}

	// Determine series directory and season directory from path hierarchy.
	dirSeason, hasDirSeason := seasonFromDirs(dirs)
	if hasDirSeason && (!hasSeason || airDate != "") {
		seasonNum = dirSeason
		hasSeason = true
	}

	var seriesDirRaw string
	if hasDirSeason && len(dirs) >= 2 {
		seriesDirRaw = dirs[len(dirs)-2]
	} else if !hasDirSeason && len(dirs) >= 1 {
		seriesDirRaw = dirs[len(dirs)-1]
	}

	var seriesTitle string
	var releaseYear int16
	if seriesDirRaw != "" {
		dt, dy := splitTitleAndYear(seriesDirRaw)
		seriesTitle = cleanDisplayTitle(dt)
		releaseYear = dy
	}

	prefixTitle, prefixYear := splitTitleAndYear(beforeMatch)
	prefixClean := cleanDisplayTitle(prefixTitle)
	if seriesTitle == "" {
		seriesTitle = prefixClean
	}
	if releaseYear == 0 && prefixYear > 0 {
		releaseYear = prefixYear
	}
	if seriesTitle == "" {
		seriesTitle = cleanDisplayTitle(working)
	}

	// Extract bracket tags and version suffixes from afterMatch to isolate episode title.
	epTitle, versionLabel := splitEpisodeTitleAndVersion(afterMatch)
	if !matched && forceEpisode {
		if epTitle == "" {
			epTitle = cleanDisplayTitle(working)
		}
		if !hasSeason {
			seasonNum = 1
			hasSeason = true
		}
	}
	if epTitle == "" {
		if airDate != "" {
			epTitle = airDate
		} else if epNum > 0 {
			epTitle = fmt.Sprintf("Episode %d", epNum)
		} else {
			epTitle = cleanDisplayTitle(working)
		}
	}
	if versionLabel == "" {
		versionLabel = DefaultVersionLabel
	}
	if !hasSeason {
		seasonNum = 1
		hasSeason = true
	}

	seriesSlug := slugify(seriesTitle)
	if seriesSlug == "" {
		seriesSlug = slugify(cleanPath)
	}
	seriesIdentity := seriesSlug
	if releaseYear > 0 {
		seriesIdentity = fmt.Sprintf("%s:%d", seriesSlug, releaseYear)
	}

	seriesKey := "series:" + seriesIdentity
	seasonTitle := fmt.Sprintf("Season %d", seasonNum)
	if seasonNum == 0 {
		seasonTitle = "Specials"
	}
	seasonKey := fmt.Sprintf("season:%s:s%02d", seriesIdentity, seasonNum)

	var epKey string
	switch {
	case airDate != "":
		epKey = fmt.Sprintf("episode:%s:%s", seriesIdentity, airDate)
	case epNum > 0:
		epKey = fmt.Sprintf("episode:%s:s%02de%02d", seriesIdentity, seasonNum, epNum)
	default:
		epKey = fmt.Sprintf("episode:%s:s%02d:%s", seriesIdentity, seasonNum, slugify(epTitle))
	}

	return ParsedMedia{
		RelPath:            cleanPath,
		Kind:               ItemKindEpisode,
		Title:              epTitle,
		SortTitle:          makeSortTitle(epTitle),
		ReleaseYear:        releaseYear,
		VersionLabel:       versionLabel,
		PartIndex:          partIdx,
		CanonicalKey:       epKey,
		OrderingScheme:     DefaultOrderingScheme,
		SeriesTitle:        seriesTitle,
		SeriesSortTitle:    makeSortTitle(seriesTitle),
		SeriesCanonicalKey: seriesKey,
		SeasonNumber:       seasonNum,
		HasSeason:          hasSeason,
		SeasonTitle:        seasonTitle,
		SeasonCanonicalKey: seasonKey,
		EpisodeNumber:      epNum,
		EndEpisodeNumber:   endEpNum,
		AirDate:            airDate,
	}
}

func parseTrack(cleanPath, stem string, dirs []string) ParsedMedia {
	working := strings.TrimSpace(stem)
	var discNum, trackNum int
	titleRaw := working

	if m := reTrackPrefix.FindStringSubmatch(working); m != nil {
		if m[1] != "" {
			discNum, _ = strconv.Atoi(m[1])
		}
		trackNum, _ = strconv.Atoi(m[2])
		titleRaw = m[3]
	}

	var artistName, albumTitle string
	var year int16
	if len(dirs) >= 1 {
		alRaw, y := splitTitleAndYear(dirs[len(dirs)-1])
		albumTitle = cleanDisplayTitle(alRaw)
		year = y
	}
	if len(dirs) >= 2 {
		artistName = cleanDisplayTitle(dirs[len(dirs)-2])
	}

	title := cleanDisplayTitle(titleRaw)
	if title == "" {
		title = cleanDisplayTitle(stem)
	}

	var albumKey string
	if albumTitle != "" {
		aSlug := slugify(albumTitle)
		if artistName != "" {
			albumKey = fmt.Sprintf("album:%s:%s", slugify(artistName), aSlug)
		} else {
			albumKey = "album:" + aSlug
		}
		if year > 0 {
			albumKey = fmt.Sprintf("%s:%d", albumKey, year)
		}
	}

	trackSlug := slugify(title)
	if trackSlug == "" {
		trackSlug = slugify(cleanPath)
	}
	var canonicalKey string
	switch {
	case albumKey != "" && trackNum > 0:
		canonicalKey = fmt.Sprintf("track:%s:d%02dt%02d:%s", strings.TrimPrefix(albumKey, "album:"), discNum, trackNum, trackSlug)
	case albumKey != "":
		canonicalKey = fmt.Sprintf("track:%s:%s", strings.TrimPrefix(albumKey, "album:"), trackSlug)
	default:
		canonicalKey = "track:" + trackSlug
	}

	return ParsedMedia{
		RelPath:           cleanPath,
		Kind:              ItemKindTrack,
		Title:             title,
		SortTitle:         makeSortTitle(title),
		ReleaseYear:       year,
		VersionLabel:      DefaultVersionLabel,
		CanonicalKey:      canonicalKey,
		OrderingScheme:    DefaultOrderingScheme,
		ArtistName:        artistName,
		AlbumTitle:        albumTitle,
		AlbumSortTitle:    makeSortTitle(albumTitle),
		AlbumCanonicalKey: albumKey,
		DiscNumber:        discNum,
		TrackNumber:       trackNum,
	}
}

func splitEpisodeTitleAndVersion(after string) (title string, version string) {
	s := strings.TrimSpace(after)
	if s == "" {
		return "", DefaultVersionLabel
	}

	var versionParts []string

	// Extract bracketed tags such as [4K REMUX] or [1080p].
	s = reBracketedTag.ReplaceAllStringFunc(s, func(match string) string {
		inner := strings.TrimSpace(match[1 : len(match)-1])
		if inner != "" {
			versionParts = append(versionParts, inner)
		}
		return " "
	})
	// Extract parenthesized version tags such as (1080p) or (BD HEVC).
	s = reParenTag.ReplaceAllStringFunc(s, func(match string) string {
		inner := strings.TrimSpace(match[1 : len(match)-1])
		if inner != "" && looksLikeVersion(inner) {
			versionParts = append(versionParts, inner)
			return " "
		}
		return match
	})
	s = trimSeparators(s)

	// Handle " - " separated segments (e.g. "Episode Name - 1080p" or "4K").
	if s != "" {
		if strings.Contains(s, " - ") {
			segs := strings.Split(s, " - ")
			var kept []string
			for _, seg := range segs {
				seg = strings.TrimSpace(seg)
				if seg == "" {
					continue
				}
				if looksLikeVersion(seg) {
					versionParts = append(versionParts, seg)
				} else {
					kept = append(kept, seg)
				}
			}
			s = strings.Join(kept, " - ")
		} else if loc := reVersionToken.FindStringIndex(s); loc != nil {
			if loc[0] == 0 {
				versionParts = append(versionParts, s)
				s = ""
			} else {
				// Scene-style suffix: "Pilot.1080p.WEB-DL" -> title "Pilot", version "1080p WEB-DL".
				before := trimSeparators(s[:loc[0]])
				rest := trimSeparators(s[loc[0]:])
				if rest != "" {
					versionParts = append(versionParts, rest)
					s = before
				}
			}
		}
	}

	title = cleanDisplayTitle(s)
	version = cleanVersionLabel(strings.Join(versionParts, " "))
	if version == "" {
		version = DefaultVersionLabel
	}
	return title, version
}

func stripTrailingPart(s string) (string, int) {
	trimmed := strings.TrimSpace(s)
	if m := reTrailingPart.FindStringSubmatchIndex(trimmed); m != nil {
		idx, err := strconv.Atoi(trimmed[m[2]:m[3]])
		if err == nil && idx > 0 {
			return strings.TrimSpace(trimmed[:m[0]]), idx
		}
	}
	return trimmed, 0
}

func isBareYearSep(b byte) bool {
	return b == ' ' || b == '\t' || b == '.' || b == '_' || b == '-'
}

func findBareYear(s string) []int {
	raw := reFourDigitYear.FindAllStringSubmatchIndex(s, -1)
	if len(raw) == 0 {
		return nil
	}
	var all [][]int
	for _, loc := range raw {
		start, end := loc[0], loc[1]
		// Must have a separator immediately before and either end-of-string or separator after.
		if start == 0 || !isBareYearSep(s[start-1]) {
			continue
		}
		if end < len(s) && !isBareYearSep(s[end]) {
			continue
		}
		// Return [matchStart(sep), matchEnd(year), yearStart, yearEnd] without consuming trailing sep.
		all = append(all, []int{start - 1, end, start, end})
	}
	if len(all) == 0 {
		return nil
	}
	maxYear := time.Now().Year() + 2
	for i := len(all) - 1; i >= 0; i-- {
		loc := all[i]
		// Do not consume a year at the very beginning of the title (e.g. "2001 A Space Odyssey").
		if strings.TrimSpace(s[:loc[0]]) == "" {
			continue
		}
		y, err := strconv.Atoi(s[loc[2]:loc[3]])
		if err != nil || y < 1900 || y > maxYear {
			continue
		}
		after := trimSeparators(s[loc[1]:])
		// Accept a bare year when followed by quality/edition tokens (e.g. "Dune.2021.2160p.WEB-DL")
		// or when it is a trailing release year following an embedded title year
		// (e.g. "Wonder.Woman.1984.2020" or "Blade.Runner.2049.2017").
		// Title-only names ending in a bare year (e.g. "Wonder.Woman.1984.mkv") keep the year in the title.
		if after != "" && looksLikeVersion(after) {
			return loc
		}
		if after == "" && len(all) >= 2 && i == len(all)-1 {
			return loc
		}
	}
	return nil
}

func extractYearFromDir(dirName string) int16 {
	_, y := splitTitleAndYear(dirName)
	return y
}

func splitTitleAndYear(s string) (string, int16) {
	trimmed := strings.TrimSpace(s)
	if all := reParenYear.FindAllStringSubmatchIndex(trimmed, -1); len(all) > 0 {
		best := all[len(all)-1]
		y, _ := strconv.Atoi(trimmed[best[2]:best[3]])
		return strings.TrimSpace(trimmed[:best[0]]), int16(y)
	}
	return trimmed, 0
}

func seasonFromDirs(dirs []string) (int, bool) {
	if len(dirs) == 0 {
		return 0, false
	}
	last := strings.TrimSpace(dirs[len(dirs)-1])
	if strings.EqualFold(last, "specials") {
		return 0, true
	}
	if m := reSeasonDir.FindStringSubmatch(last); m != nil {
		n, err := strconv.Atoi(m[1])
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

func parentMatchesTitle(dirs []string, candidate string) bool {
	if len(dirs) == 0 || candidate == "" {
		return false
	}
	dirTitle, _ := splitTitleAndYear(dirs[len(dirs)-1])
	return slugify(dirTitle) != "" && slugify(dirTitle) == slugify(candidate)
}

func looksLikeVersion(s string) bool {
	return reVersionToken.MatchString(s)
}

func looksLikeLangTag(s string) bool {
	if len(s) < 2 || len(s) > 12 {
		return false
	}
	for i, r := range s {
		if r == '-' || r == '_' {
			if i == 0 || i == len(s)-1 {
				return false
			}
			continue
		}
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}

func cleanDisplayTitle(s string) string {
	s = trimSeparators(s)
	if s == "" {
		return ""
	}
	// Replace underscores universally; replace dots when the string has no spaces
	// (typical scene-style filenames such as "Dune.Part.Two").
	s = strings.ReplaceAll(s, "_", " ")
	if !strings.ContainsRune(s, ' ') && strings.ContainsRune(s, '.') {
		s = strings.ReplaceAll(s, ".", " ")
	}
	return collapseSpaces(trimSeparators(s))
}

func cleanVersionLabel(s string) string {
	s = trimSeparators(s)
	if s == "" {
		return ""
	}
	// Remove wrapping brackets or parentheses while keeping inner content.
	s = strings.NewReplacer("[", " ", "]", " ", "(", " ", ")", " ", "_", " ").Replace(s)
	if !strings.ContainsRune(s, ' ') && strings.ContainsRune(s, '.') {
		s = strings.ReplaceAll(s, ".", " ")
	}
	return collapseSpaces(trimSeparators(s))
}

func trimSeparators(s string) string {
	return strings.Trim(s, " \t\r\n._-–—")
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func makeSortTitle(title string) string {
	t := strings.TrimSpace(title)
	lower := strings.ToLower(t)
	for _, prefix := range []string{"the ", "an ", "a "} {
		if strings.HasPrefix(lower, prefix) && len(t) > len(prefix) {
			return strings.TrimSpace(t[len(prefix):])
		}
	}
	return t
}

func slugify(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func normalizeRelPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "/")
	cleaned := path.Clean(p)
	if cleaned == "." {
		return ""
	}
	return cleaned
}
