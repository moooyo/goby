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
	reSeasonDir          = regexp.MustCompile(`(?i)^(?:season[\s._\-]*|s)(\d{1,3})$`)
	reSeasonEpisode      = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])s(\d{1,3})[\s._\-]*e(\d{1,4})((?:[\s._\-]*e\d{1,4})+|-e?\d{1,3})?(?:$|[\s._\-\)\]])`)
	reAltSeasonEpisode   = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])(\d{1,2})x(\d{1,3})((?:-\d{1,2}x\d{1,3})+|-?\d{1,3})?(?:$|[\s._\-\)\]])`)
	reVerboseEpisode     = regexp.MustCompile(`(?i)season[\s._\-]*(\d{1,3})[\s._\-]+(?:episode|ep\.?)[\s._\-]*(\d{1,4})`)
	reDateEpisode        = regexp.MustCompile(`(?:^|[\s._\-\(\[])((?:19|20)\d{2})[\._\-](0[1-9]|1[0-2])[\._\-](0[1-9]|[12]\d|3[01])(?:$|[\s._\-\)\]])`)
	reEpisodeOnly        = regexp.MustCompile(`(?i)(?:^|[\s._\-])(?:e|ep\.?|episode[\s._\-]*)(\d{1,4})(?:$|[\s._\-])`)
	reAnimeAbsEpisode    = regexp.MustCompile(`(?i)\s+-\s+(\d{1,4})(?:v\d+)?(\s*[\[\(]|\s+-\s+|\s+|$)`)
	reEndEpNum           = regexp.MustCompile(`(\d{1,4})`)
	reTrailingPart       = regexp.MustCompile(`(?i)[\s._\-]+(?:cd|disc|disk|dvd|part|pt)[\s._\-]*(\d{1,2})$`)
	reBracketedTag       = regexp.MustCompile(`\[([^\[\]]+)\]`)
	reParenTag           = regexp.MustCompile(`\(([^\(\)]+)\)`)
	reTrackPrefix        = regexp.MustCompile(`^(?:(\d{1,2})[\-])?(\d{1,3})(?:[\s._\-]+)(.+)$`)
	versionLabelReplacer = strings.NewReplacer("[", " ", "]", " ", "(", " ", ")", " ", "_", " ")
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

func equalFoldASCII(s, lowerTarget string) bool {
	if len(s) != len(lowerTarget) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerTarget[i] {
			return false
		}
	}
	return true
}

func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

// cleanDir returns the parent directory of an already-normalized relative path
// without invoking path.Clean.
func cleanDir(relPath string) string {
	if i := strings.LastIndexByte(relPath, '/'); i > 0 {
		return relPath[:i]
	}
	return "."
}

// cleanBase returns the final path element of an already-normalized relative path.
func cleanBase(relPath string) string {
	if i := strings.LastIndexByte(relPath, '/'); i >= 0 {
		return relPath[i+1:]
	}
	return relPath
}

// cleanExt returns the filename extension (including the leading '.') of relPath.
func cleanExt(relPath string) string {
	for i := len(relPath) - 1; i >= 0 && relPath[i] != '/'; i-- {
		if relPath[i] == '.' {
			return relPath[i:]
		}
	}
	return ""
}

type scanFileClass uint8

const (
	scanFileNone scanFileClass = iota
	scanFileMedia
	scanFileSubtitle
	scanFileMetadata
	scanFileArtwork
)

// classifyCleanPath classifies an already-normalized relative path in a single
// extension scan, avoiding redundant path.Ext and normalizeRelPath calls.
func classifyCleanPath(clean string) scanFileClass {
	ext := cleanExt(clean)
	if len(ext) < 3 || len(ext) > 5 {
		return scanFileNone
	}
	if _, ok := videoContainerForExt(ext); ok {
		if isDiscFragmentClean(clean) {
			return scanFileNone
		}
		return scanFileMedia
	}
	if _, ok := audioContainerForExt(ext); ok {
		if isDiscFragmentClean(clean) {
			return scanFileNone
		}
		return scanFileMedia
	}
	if _, ok := subtitleCodecForExt(ext); ok {
		return scanFileSubtitle
	}
	if len(ext) == 4 && equalFoldASCII(ext, ".nfo") {
		return scanFileMetadata
	}
	if isArtworkExt(ext) && isArtworkStemClean(clean, len(ext)) {
		return scanFileArtwork
	}
	return scanFileNone
}

func isArtworkStemClean(relPath string, extLen int) bool {
	base := cleanBase(relPath)
	stem := base[:len(base)-extLen]
	switch len(stem) {
	case 6:
		if equalFoldASCII(stem, "poster") || equalFoldASCII(stem, "folder") || equalFoldASCII(stem, "fanart") {
			return true
		}
	case 8:
		if equalFoldASCII(stem, "backdrop") {
			return true
		}
	}
	return hasSuffixFoldASCII(stem, "-poster") ||
		hasSuffixFoldASCII(stem, "-backdrop") ||
		hasSuffixFoldASCII(stem, "-fanart")
}

func hasPrefixFoldASCII(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	return equalFoldASCII(s[:len(lowerPrefix)], lowerPrefix)
}

func hasSuffixFoldASCII(s, lowerSuffix string) bool {
	if len(s) < len(lowerSuffix) {
		return false
	}
	return equalFoldASCII(s[len(s)-len(lowerSuffix):], lowerSuffix)
}

func videoContainerForExt(ext string) (string, bool) {
	switch len(ext) {
	case 3:
		if equalFoldASCII(ext, ".ts") {
			return "mpegts", true
		}
	case 4:
		switch {
		case equalFoldASCII(ext, ".mkv"):
			return "mkv", true
		case equalFoldASCII(ext, ".mp4"):
			return "mp4", true
		case equalFoldASCII(ext, ".m4v"):
			return "mp4", true
		case equalFoldASCII(ext, ".mov"):
			return "mov", true
		case equalFoldASCII(ext, ".avi"):
			return "avi", true
		}
	case 5:
		switch {
		case equalFoldASCII(ext, ".webm"):
			return "webm", true
		case equalFoldASCII(ext, ".m2ts"):
			return "mpegts", true
		}
	}
	return "", false
}

func audioContainerForExt(ext string) (string, bool) {
	switch len(ext) {
	case 4:
		switch {
		case equalFoldASCII(ext, ".mp3"):
			return "mp3", true
		case equalFoldASCII(ext, ".ogg"):
			return "ogg", true
		case equalFoldASCII(ext, ".m4a"):
			return "mp4", true
		}
	case 5:
		switch {
		case equalFoldASCII(ext, ".flac"):
			return "flac", true
		case equalFoldASCII(ext, ".opus"):
			return "opus", true
		}
	}
	return "", false
}

func subtitleCodecForExt(ext string) (string, bool) {
	if len(ext) != 4 {
		return "", false
	}
	switch {
	case equalFoldASCII(ext, ".srt"):
		return "subrip", true
	case equalFoldASCII(ext, ".ass"):
		return "ass", true
	case equalFoldASCII(ext, ".ssa"):
		return "ssa", true
	case equalFoldASCII(ext, ".vtt"):
		return "webvtt", true
	case equalFoldASCII(ext, ".sup"):
		return "pgs", true
	}
	return "", false
}

func isArtworkExt(ext string) bool {
	switch len(ext) {
	case 4:
		return equalFoldASCII(ext, ".jpg") || equalFoldASCII(ext, ".png")
	case 5:
		return equalFoldASCII(ext, ".jpeg") || equalFoldASCII(ext, ".webp")
	}
	return false
}

// IsVideoFile reports whether relPath has a supported video container extension.
func IsVideoFile(relPath string) bool {
	_, ok := videoContainerForExt(cleanExt(relPath))
	return ok
}

// IsAudioFile reports whether relPath has a supported audio container extension.
func IsAudioFile(relPath string) bool {
	_, ok := audioContainerForExt(cleanExt(relPath))
	return ok
}

func isDiscFragmentClean(clean string) bool {
	if clean == "" {
		return false
	}
	lastSlash := strings.LastIndexByte(clean, '/')
	if lastSlash <= 0 {
		return false
	}
	dir := clean[:lastSlash]
	for {
		var seg string
		if idx := strings.IndexByte(dir, '/'); idx >= 0 {
			seg = dir[:idx]
			dir = dir[idx+1:]
		} else {
			seg = dir
			dir = ""
		}
		switch len(seg) {
		case 4:
			if equalFoldASCII(seg, "bdmv") {
				return true
			}
		case 8:
			if equalFoldASCII(seg, "video_ts") || equalFoldASCII(seg, "audio_ts") {
				return true
			}
		case 11:
			if equalFoldASCII(seg, "certificate") {
				return true
			}
		}
		if dir == "" {
			break
		}
	}
	return false
}

// IsDiscFragment reports whether relPath resides inside a raw optical disc
// folder structure (Blu-ray BDMV/CERTIFICATE or DVD VIDEO_TS/AUDIO_TS) that
// should not be ingested as individual media files.
func IsDiscFragment(relPath string) bool {
	return isDiscFragmentClean(normalizeRelPath(relPath))
}

// IsMediaFile reports whether relPath has a supported video or audio media extension
// and is not a raw Blu-ray/DVD disc fragment.
func IsMediaFile(relPath string) bool {
	ext := cleanExt(relPath)
	if _, ok := videoContainerForExt(ext); !ok {
		if _, ok := audioContainerForExt(ext); !ok {
			return false
		}
	}
	return !IsDiscFragment(relPath)
}

// ContainerHint returns a normalized container name inferred from relPath's extension.
func ContainerHint(relPath string) string {
	ext := cleanExt(relPath)
	if c, ok := videoContainerForExt(ext); ok {
		return c
	}
	if c, ok := audioContainerForExt(ext); ok {
		return c
	}
	return strings.TrimPrefix(strings.ToLower(ext), ".")
}

// IsSubtitleSidecar reports whether relPath is a recognized subtitle sidecar file.
func IsSubtitleSidecar(relPath string) bool {
	_, ok := subtitleCodecForExt(cleanExt(relPath))
	return ok
}

// IsMetadataSidecar reports whether relPath is a recognized local .nfo metadata sidecar.
func IsMetadataSidecar(relPath string) bool {
	return hasSuffixFoldASCII(relPath, ".nfo")
}

// IsArtworkSidecar reports whether relPath is a recognized local artwork sidecar
// (poster, folder, backdrop, or fanart image).
func IsArtworkSidecar(relPath string) bool {
	ext := cleanExt(relPath)
	if !isArtworkExt(ext) {
		return false
	}
	return isArtworkStemClean(relPath, len(ext))
}

// IsSidecarFile reports whether relPath is a subtitle, metadata, or artwork sidecar.
func IsSidecarFile(relPath string) bool {
	return IsSubtitleSidecar(relPath) || IsMetadataSidecar(relPath) || IsArtworkSidecar(relPath)
}

// ParseSubtitleSidecar checks whether sidecarRelPath belongs to mediaRelPath
// (same directory and matching filename stem) and extracts language/flag hints.
func ParseSubtitleSidecar(mediaRelPath, sidecarRelPath string) (SubtitleSidecarInfo, bool) {
	return parseSubtitleSidecarClean(normalizeRelPath(mediaRelPath), normalizeRelPath(sidecarRelPath))
}

func parseSubtitleSidecarClean(mediaPath, sidecarPath string) (SubtitleSidecarInfo, bool) {
	ext := cleanExt(sidecarPath)
	codec, ok := subtitleCodecForExt(ext)
	if !ok {
		return SubtitleSidecarInfo{}, false
	}

	if cleanDir(mediaPath) != cleanDir(sidecarPath) {
		return SubtitleSidecarInfo{}, false
	}

	mediaBase := cleanBase(mediaPath)
	mediaExt := cleanExt(mediaBase)
	mediaStem := mediaBase[:len(mediaBase)-len(mediaExt)]
	sidecarBase := cleanBase(sidecarPath)
	sidecarStem := sidecarBase[:len(sidecarBase)-len(ext)]

	var remainder string
	switch {
	case len(sidecarStem) == len(mediaStem) && strings.EqualFold(sidecarStem, mediaStem):
		remainder = ""
	case len(sidecarStem) > len(mediaStem) && sidecarStem[len(mediaStem)] == '.' && strings.EqualFold(sidecarStem[:len(mediaStem)], mediaStem):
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
		for remainder != "" {
			var rawTok string
			if dot := strings.IndexByte(remainder, '.'); dot >= 0 {
				rawTok = remainder[:dot]
				remainder = remainder[dot+1:]
			} else {
				rawTok = remainder
				remainder = ""
			}
			tok := strings.TrimSpace(rawTok)
			if tok == "" {
				continue
			}
			switch {
			case equalFoldASCII(tok, "forced"):
				info.IsForced = true
			case equalFoldASCII(tok, "default"):
				info.IsDefault = true
			case equalFoldASCII(tok, "sdh") || equalFoldASCII(tok, "cc") || equalFoldASCII(tok, "hi"):
				continue
			default:
				if info.Language == "" {
					lower := strings.ToLower(tok)
					if looksLikeLangTag(lower) {
						info.Language = lower
					}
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
		// Allow parent-directory tvshow.nfo for episodes/seasons
		// stored beneath a season subdirectory.
		if mediaDir != "." && path.Dir(mediaDir) == metaDir {
			return metaBase == "tvshow.nfo"
		}
		return false
	}

	mediaBase := path.Base(mediaPath)
	mediaStem := strings.ToLower(strings.TrimSuffix(mediaBase, path.Ext(mediaBase)))
	metaStem := strings.TrimSuffix(metaBase, path.Ext(metaBase))

	if metaStem == mediaStem {
		return true
	}
	switch metaBase {
	case "movie.nfo", "tvshow.nfo", "season.nfo", "album.nfo", "artist.nfo":
		return true
	}
	return false
}

func splitDirInto(dir string, dst []string) []string {
	for {
		idx := strings.IndexByte(dir, '/')
		if idx < 0 {
			return append(dst, dir)
		}
		dst = append(dst, dir[:idx])
		dir = dir[idx+1:]
	}
}

func appendTwoDigits(dst []byte, n int) []byte {
	if n >= 0 && n < 10 {
		return append(dst, '0', byte('0'+n))
	}
	return strconv.AppendInt(dst, int64(n), 10)
}

func formatSeasonTitle(seasonNum int) string {
	if seasonNum == 0 {
		return "Specials"
	}
	var buf [24]byte
	b := append(buf[:0], "Season "...)
	b = strconv.AppendInt(b, int64(seasonNum), 10)
	return string(b)
}

func formatSeasonSortTitle(seasonNum int) string {
	var buf [24]byte
	b := append(buf[:0], "Season "...)
	if seasonNum >= 0 && seasonNum < 10000 {
		b = append(b,
			byte('0'+(seasonNum/1000)%10),
			byte('0'+(seasonNum/100)%10),
			byte('0'+(seasonNum/10)%10),
			byte('0'+seasonNum%10),
		)
	} else {
		b = strconv.AppendInt(b, int64(seasonNum), 10)
	}
	return string(b)
}

func formatEpisodeTitle(epNum int) string {
	var buf [24]byte
	b := append(buf[:0], "Episode "...)
	b = strconv.AppendInt(b, int64(epNum), 10)
	return string(b)
}

func formatSeasonCanonicalKey(seriesIdentity string, seasonNum int) string {
	var buf [128]byte
	b := append(buf[:0], "season:"...)
	b = append(b, seriesIdentity...)
	b = append(b, ":s"...)
	b = appendTwoDigits(b, seasonNum)
	return string(b)
}

func formatEpisodeCanonicalKey(seriesIdentity, airDate string, seasonNum, epNum int, epTitle string) string {
	var buf [160]byte
	b := append(buf[:0], "episode:"...)
	b = append(b, seriesIdentity...)
	switch {
	case airDate != "":
		b = append(b, ':')
		b = append(b, airDate...)
	case epNum > 0:
		b = append(b, ":s"...)
		b = appendTwoDigits(b, seasonNum)
		b = append(b, 'e')
		b = appendTwoDigits(b, epNum)
	default:
		b = append(b, ":s"...)
		b = appendTwoDigits(b, seasonNum)
		b = append(b, ':')
		b = append(b, slugify(epTitle)...)
	}
	return string(b)
}

func formatExtIdentity(externalIDs map[string]string) (string, bool) {
	if len(externalIDs) == 0 {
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
		var buf [64]byte
		b := append(buf[:0], "ext:"...)
		b = append(b, provider...)
		b = append(b, ':')
		b = append(b, id...)
		return string(b), true
	}
	return "", false
}

// ParsePath parses a storage-relative media path into a canonical ParsedMedia identity.
// Multiple editions/resolutions of the same underlying work (for example,
// "Movie (2024) - 4K.mkv" and "Movie (2024) - 1080p.mkv") deterministically produce
// the same CanonicalKey with distinct VersionLabels.
func ParsePath(libraryKind, relPath string) ParsedMedia {
	return parsePathClean(libraryKind, normalizeRelPath(relPath))
}

func parsePathClean(libraryKind, cleanPath string) ParsedMedia {
	libKind := libraryKind
	if libKind != LibraryKindMovie && libKind != LibraryKindTV && libKind != LibraryKindMusic && libKind != LibraryKindMixed && libKind != "" {
		libKind = strings.ToLower(strings.TrimSpace(libraryKind))
	}
	base := cleanBase(cleanPath)
	ext := cleanExt(base)
	rawStem := base[:len(base)-len(ext)]

	dir := cleanDir(cleanPath)
	var dirsBuf [8]string
	var dirs []string
	var externalIDs map[string]string
	if dir != "." && dir != "" {
		dirs = splitDirInto(dir, dirsBuf[:0])
		for i, d := range dirs {
			dirs[i], externalIDs = extractAndStripProviderIDs(d, externalIDs)
		}
	}
	stem, externalIDs := extractAndStripProviderIDs(rawStem, externalIDs)

	var extIdentity string
	if len(externalIDs) > 0 {
		extIdentity, _ = formatExtIdentity(externalIDs)
	}

	var parsed ParsedMedia
	switch {
	case libKind == LibraryKindMusic || isAudioExt(ext):
		parsed = parseTrack(cleanPath, stem, dirs)
	case libKind == LibraryKindTV:
		parsed = parseEpisode(cleanPath, stem, dirs, true, extIdentity)
	case libKind == "" || libKind == LibraryKindMixed:
		if ep, ok := tryParseEpisode(cleanPath, stem, dirs, extIdentity); ok {
			parsed = ep
		} else {
			parsed = parseMovie(cleanPath, stem, dirs, extIdentity)
		}
	default:
		parsed = parseMovie(cleanPath, stem, dirs, extIdentity)
	}
	if len(externalIDs) > 0 {
		parsed.ExternalIDs = externalIDs
	}
	return parsed
}

func isAudioExt(ext string) bool {
	_, ok := audioContainerForExt(ext)
	return ok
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
	extIdent, ok := formatExtIdentity(externalIDs)
	if !ok {
		return "", false
	}
	return k + ":" + extIdent, true
}

func isRE2Space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}

func matchProviderIDTagAt(s string, start int) (provider, id string, end int, ok bool) {
	n := len(s)
	p := start + 1
	for p < n && isRE2Space(s[p]) {
		p++
	}
	if p+5 > n {
		return "", "", 0, false
	}
	switch {
	case hasPrefixFoldASCII(s[p:], "tmdb"):
		provider = "tmdb"
		p += 4
	case hasPrefixFoldASCII(s[p:], "imdb"):
		provider = "imdb"
		p += 4
	case hasPrefixFoldASCII(s[p:], "tvdb"):
		provider = "tvdb"
		p += 4
	case hasPrefixFoldASCII(s[p:], "anidb"):
		provider = "anidb"
		p += 5
	default:
		return "", "", 0, false
	}
	if p+2 <= n && hasPrefixFoldASCII(s[p:], "id") {
		p += 2
	}
	for p < n && isRE2Space(s[p]) {
		p++
	}
	if p >= n || (s[p] != '-' && s[p] != ':' && s[p] != '=') {
		return "", "", 0, false
	}
	p++
	for p < n && isRE2Space(s[p]) {
		p++
	}
	valStart := p
	if p+2 <= n && (s[p] == 't' || s[p] == 'T') && (s[p+1] == 't' || s[p+1] == 'T') {
		p += 2
	}
	digitStart := p
	for p < n && s[p] >= '0' && s[p] <= '9' {
		p++
	}
	if p == digitStart {
		return "", "", 0, false
	}
	valEnd := p
	for p < n && isRE2Space(s[p]) {
		p++
	}
	if p >= n || (s[p] != '}' && s[p] != ']' && s[p] != ')') {
		return "", "", 0, false
	}
	id = s[valStart:valEnd]
	if provider == "imdb" && (id[0] == 'T' || (len(id) > 1 && id[1] == 'T')) {
		id = strings.ToLower(id)
	}
	return provider, id, p + 1, true
}

func extractAndStripProviderIDs(s string, dst map[string]string) (string, map[string]string) {
	// All supported provider tags (tmdb, imdb, tvdb, anidb) are wrapped in
	// brackets/parens/braces and contain the letter 'b'/'B'.
	if !strings.ContainsAny(s, "{[(") || (strings.IndexByte(s, 'b') < 0 && strings.IndexByte(s, 'B') < 0) {
		return s, dst
	}
	var stackBuf [256]byte
	var buf []byte
	lastCopied := 0
	matchedAny := false

	for i := 0; i < len(s); {
		c := s[i]
		if c == '{' || c == '[' || c == '(' {
			if provider, id, end, ok := matchProviderIDTagAt(s, i); ok {
				if dst == nil {
					dst = make(map[string]string, 2)
				}
				dst[provider] = id
				if !matchedAny {
					buf = stackBuf[:0]
					matchedAny = true
				}
				buf = append(buf, s[lastCopied:i]...)
				buf = append(buf, ' ')
				lastCopied = end
				i = end
				continue
			}
		}
		i++
	}
	if !matchedAny {
		return s, dst
	}
	buf = append(buf, s[lastCopied:]...)
	return collapseSpacesBytes(buf), dst
}

// findLastParenYear finds the last parenthesized/bracketed 4-digit year in s
// matching [\(\[]((?:19|20)\d{2})[\)\]] without invoking regexp.
func findLastParenYear(s string) (start, end int, year int16, ok bool) {
	if len(s) < 6 {
		return 0, 0, 0, false
	}
	for i := len(s) - 6; i >= 0; i-- {
		open := s[i]
		if open != '(' && open != '[' {
			continue
		}
		closeCh := s[i+5]
		if closeCh != ')' && closeCh != ']' {
			continue
		}
		d0, d1, d2, d3 := s[i+1], s[i+2], s[i+3], s[i+4]
		if !((d0 == '1' && d1 == '9') || (d0 == '2' && d1 == '0')) {
			continue
		}
		if d2 < '0' || d2 > '9' || d3 < '0' || d3 > '9' {
			continue
		}
		y := int16(d0-'0')*1000 + int16(d1-'0')*100 + int16(d2-'0')*10 + int16(d3-'0')
		return i, i + 6, y, true
	}
	return 0, 0, 0, false
}

func parseMovie(cleanPath, stem string, dirs []string, extIdentity string) ParsedMedia {
	working := strings.TrimSpace(stem)
	partIdx := 0

	// Extract trailing bracket tags and trailing multi-part suffix in either order:
	// e.g. "Movie (2024) - CD1 [1080p]" or "Movie (2024) [1080p] - Part 2".
	working, partIdx = stripTrailingPart(working)

	var bracketTags []string
	var titlePart string
	var versionPart string
	var year int16

	if yStart, yEnd, yVal, ok := findLastParenYear(working); ok {
		// Use the last parenthesized/bracketed year so titles like "2001 (1968)" resolve cleanly.
		titlePart = working[:yStart]
		year = yVal
		after := working[yEnd:]
		after, p2 := stripTrailingPart(after)
		if partIdx == 0 && p2 > 0 {
			partIdx = p2
		}
		versionPart = cleanVersionLabel(after)
	} else if bStart, bEnd, bYear, ok := findBareYearFast(working); ok {
		titlePart = working[:bStart]
		year = bYear
		after := working[bEnd:]
		after, p2 := stripTrailingPart(after)
		if partIdx == 0 && p2 > 0 {
			partIdx = p2
		}
		versionPart = cleanVersionLabel(after)
	} else {
		// Extract bracketed tags such as "[4K REMUX]" before splitting on " - ".
		stripped := working
		if strings.IndexByte(working, '[') >= 0 {
			stripped = reBracketedTag.ReplaceAllStringFunc(working, func(match string) string {
				inner := strings.TrimSpace(match[1 : len(match)-1])
				if inner != "" {
					bracketTags = append(bracketTags, inner)
				}
				return " "
			})
		}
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

	var canonicalKey string
	if extIdentity != "" {
		canonicalKey = "movie:" + extIdentity
	} else {
		slug := slugify(title)
		if slug == "" {
			slug = slugify(cleanPath)
		}
		if year > 0 {
			var buf [128]byte
			b := append(buf[:0], "movie:"...)
			b = append(b, slug...)
			b = append(b, ':')
			b = strconv.AppendInt(b, int64(year), 10)
			canonicalKey = string(b)
		} else {
			canonicalKey = "movie:" + slug
		}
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

func hasByteFoldASCII(s string, lower byte) bool {
	upper := lower - ('a' - 'A')
	return strings.IndexByte(s, lower) >= 0 || strings.IndexByte(s, upper) >= 0
}

func isEpMidSep(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r' || b == '.' || b == '_' || b == '-'
}

func isEpOpenDelim(b byte) bool {
	return isEpMidSep(b) || b == '(' || b == '['
}

func isEpCloseDelim(b byte) bool {
	return isEpMidSep(b) || b == ')' || b == ']'
}

func parseSmallASCIIInt(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}

// findSeasonEpisode matches reSeasonEpisode without regexp backtracking on ASCII strings,
// falling back to reSeasonEpisode when non-ASCII Unicode folding may apply (e.g. U+017F 'ſ').
func findSeasonEpisode(s string) (matchStart, matchEnd, seasonNum, epNum int, extra string, ok bool) {
	if !hasByteFoldASCII(s, 'e') {
		return 0, 0, 0, 0, "", false
	}
	if hasNonASCII(s) {
		loc := reSeasonEpisode.FindStringSubmatchIndex(s)
		if loc == nil {
			return 0, 0, 0, 0, "", false
		}
		sn, _ := strconv.Atoi(s[loc[2]:loc[3]])
		en, _ := strconv.Atoi(s[loc[4]:loc[5]])
		var ex string
		if loc[6] >= 0 && loc[7] > loc[6] {
			ex = s[loc[6]:loc[7]]
		}
		return loc[0], loc[1], sn, en, ex, true
	}

	n := len(s)
	for i := 0; i+3 < n; i++ {
		c := s[i]
		if c != 's' && c != 'S' {
			continue
		}
		if i > 0 && !isEpOpenDelim(s[i-1]) {
			continue
		}
		p := i + 1
		sStart := p
		for p < n && p-sStart < 3 && s[p] >= '0' && s[p] <= '9' {
			p++
		}
		if p == sStart {
			continue
		}
		sEnd := p
		for p < n && isEpMidSep(s[p]) {
			p++
		}
		if p >= n || (s[p] != 'e' && s[p] != 'E') {
			continue
		}
		p++
		eStart := p
		for p < n && p-eStart < 4 && s[p] >= '0' && s[p] <= '9' {
			p++
		}
		if p == eStart {
			continue
		}
		eEnd := p

		// Evaluate optional group 3: ((?:[\s._\-]*e\d{1,4})+|-e?\d{1,3})? followed by ($|[\s._\-\)\]]).
		extraEnd := -1
		// Branch 1: (?:[\s._\-]*e\d{1,4})+ (greedy, longest valid ending at close boundary).
		q := eEnd
		for {
			r := q
			for r < n && isEpMidSep(s[r]) {
				r++
			}
			if r >= n || (s[r] != 'e' && s[r] != 'E') {
				break
			}
			r++
			dStart := r
			for r < n && r-dStart < 4 && s[r] >= '0' && s[r] <= '9' {
				r++
			}
			if r == dStart {
				break
			}
			q = r
			if q == n || isEpCloseDelim(s[q]) {
				extraEnd = q
			}
		}

		// Branch 2: -e?\d{1,3}
		if extraEnd < 0 && eEnd < n && s[eEnd] == '-' {
			r := eEnd + 1
			if r < n && (s[r] == 'e' || s[r] == 'E') {
				r++
			}
			dStart := r
			for r < n && r-dStart < 3 && s[r] >= '0' && s[r] <= '9' {
				r++
			}
			if r > dStart && (r == n || isEpCloseDelim(s[r])) {
				extraEnd = r
			}
		}

		var endPos int
		if extraEnd > eEnd {
			endPos = extraEnd
			extra = s[eEnd:extraEnd]
		} else if eEnd == n || isEpCloseDelim(s[eEnd]) {
			endPos = eEnd
		} else {
			continue
		}

		mStart := i
		if i > 0 {
			mStart = i - 1
		}
		mEnd := endPos
		if endPos < n {
			mEnd = endPos + 1
		}
		return mStart, mEnd, parseSmallASCIIInt(s[sStart:sEnd]), parseSmallASCIIInt(s[eStart:eEnd]), extra, true
	}
	return 0, 0, 0, 0, "", false
}

func matchSeasonEpisode(s string) bool {
	_, _, _, _, _, ok := findSeasonEpisode(s)
	return ok
}

func matchAltSeasonEpisode(s string) bool {
	return hasByteFoldASCII(s, 'x') && reAltSeasonEpisode.MatchString(s)
}

func matchVerboseEpisode(s string) bool {
	return hasByteFoldASCII(s, 'e') && reVerboseEpisode.MatchString(s)
}

func matchDateEpisode(s string) bool {
	return (strings.IndexByte(s, '1') >= 0 || strings.IndexByte(s, '2') >= 0) && reDateEpisode.MatchString(s)
}

func stripLeadingSubGroup(s string) (string, bool) {
	trimmed := strings.TrimLeft(s, " \t\n\f\r")
	if len(trimmed) < 3 || trimmed[0] != '[' {
		return s, false
	}
	closeIdx := strings.IndexByte(trimmed[1:], ']')
	if closeIdx <= 0 {
		return s, false
	}
	innerRaw := trimmed[1 : 1+closeIdx]
	if strings.IndexByte(innerRaw, '[') >= 0 {
		return s, false
	}
	inner := strings.TrimSpace(innerRaw)
	rest := strings.TrimSpace(trimmed[2+closeIdx:])
	if inner == "" || rest == "" {
		return s, false
	}
	// Do not strip if the bracketed tag itself is an episode marker (e.g. "[S01E01]").
	if matchSeasonEpisode(inner) || matchAltSeasonEpisode(inner) || matchDateEpisode(inner) {
		return s, false
	}
	return rest, true
}

func matchAnimeAbsEpisode(s string) (epNum int, beforeMatch, afterMatch string, ok bool) {
	if strings.IndexByte(s, '-') < 0 {
		return 0, "", "", false
	}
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

func tryParseEpisode(cleanPath, stem string, dirs []string, extIdentity string) (ParsedMedia, bool) {
	if matchSeasonEpisode(stem) || matchAltSeasonEpisode(stem) ||
		matchVerboseEpisode(stem) || matchDateEpisode(stem) {
		return parseEpisode(cleanPath, stem, dirs, false, extIdentity), true
	}
	stripped, hasSubGroup := stripLeadingSubGroup(stem)
	if hasSubGroup {
		if _, _, _, ok := matchAnimeAbsEpisode(stripped); ok {
			return parseEpisode(cleanPath, stem, dirs, false, extIdentity), true
		}
	}
	if _, ok := seasonFromDirs(dirs); ok {
		if hasByteFoldASCII(stem, 'e') && reEpisodeOnly.MatchString(stem) {
			return parseEpisode(cleanPath, stem, dirs, false, extIdentity), true
		}
		if _, _, _, ok := matchAnimeAbsEpisode(stripped); ok {
			return parseEpisode(cleanPath, stem, dirs, false, extIdentity), true
		}
	}
	return ParsedMedia{}, false
}

func parseEpisode(cleanPath, stem string, dirs []string, forceEpisode bool, extIdentity string) ParsedMedia {
	working, partIdx := stripTrailingPart(strings.TrimSpace(stem))
	working, _ = stripLeadingSubGroup(working)

	var seasonNum int
	var hasSeason bool
	var epNum int
	var endEpNum int
	var airDate string
	var beforeMatch, afterMatch string
	matched := false

	hasE := hasByteFoldASCII(working, 'e')
	if mStart, mEnd, sn, en, extra, ok := findSeasonEpisode(working); ok {
		seasonNum = sn
		epNum = en
		hasSeason = true
		beforeMatch = working[:mStart]
		afterMatch = working[mEnd:]
		if extra != "" {
			if parsedEnd, ok := parseMultiEpRange(extra, epNum); ok {
				endEpNum = parsedEnd
			} else {
				afterMatch = extra + afterMatch
			}
		}
		matched = true
	} else if loc := func() []int {
		if hasByteFoldASCII(working, 'x') {
			return reAltSeasonEpisode.FindStringSubmatchIndex(working)
		}
		return nil
	}(); loc != nil {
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
	} else if loc := func() []int {
		if hasE {
			return reVerboseEpisode.FindStringSubmatchIndex(working)
		}
		return nil
	}(); loc != nil {
		seasonNum, _ = strconv.Atoi(working[loc[2]:loc[3]])
		epNum, _ = strconv.Atoi(working[loc[4]:loc[5]])
		hasSeason = true
		beforeMatch = working[:loc[0]]
		afterMatch = working[loc[1]:]
		matched = true
	} else if loc := func() []int {
		if strings.IndexByte(working, '1') >= 0 || strings.IndexByte(working, '2') >= 0 {
			return reDateEpisode.FindStringSubmatchIndex(working)
		}
		return nil
	}(); loc != nil {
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
	} else if loc := func() []int {
		if hasE {
			return reEpisodeOnly.FindStringSubmatchIndex(working)
		}
		return nil
	}(); loc != nil {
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
	if seriesTitle == "" {
		seriesTitle = cleanDisplayTitle(prefixTitle)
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
			epTitle = formatEpisodeTitle(epNum)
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

	seriesIdentity := extIdentity
	if seriesIdentity == "" {
		seriesSlug := slugify(seriesTitle)
		if seriesSlug == "" {
			seriesSlug = slugify(cleanPath)
		}
		if releaseYear > 0 {
			var buf [128]byte
			b := append(buf[:0], seriesSlug...)
			b = append(b, ':')
			b = strconv.AppendInt(b, int64(releaseYear), 10)
			seriesIdentity = string(b)
		} else {
			seriesIdentity = seriesSlug
		}
	}

	seriesKey := "series:" + seriesIdentity
	seasonTitle := formatSeasonTitle(seasonNum)
	seasonKey := formatSeasonCanonicalKey(seriesIdentity, seasonNum)
	epKey := formatEpisodeCanonicalKey(seriesIdentity, airDate, seasonNum, epNum, epTitle)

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
	if strings.IndexByte(s, '[') >= 0 {
		s = reBracketedTag.ReplaceAllStringFunc(s, func(match string) string {
			inner := strings.TrimSpace(match[1 : len(match)-1])
			if inner != "" {
				versionParts = append(versionParts, inner)
			}
			return " "
		})
	}
	// Extract parenthesized version tags such as (1080p) or (BD HEVC).
	if strings.IndexByte(s, '(') >= 0 {
		s = reParenTag.ReplaceAllStringFunc(s, func(match string) string {
			inner := strings.TrimSpace(match[1 : len(match)-1])
			if inner != "" && looksLikeVersion(inner) {
				versionParts = append(versionParts, inner)
				return " "
			}
			return match
		})
	}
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
		} else if idx := findVersionTokenIndex(s); idx >= 0 {
			if idx == 0 {
				versionParts = append(versionParts, s)
				s = ""
			} else {
				// Scene-style suffix: "Pilot.1080p.WEB-DL" -> title "Pilot", version "1080p WEB-DL".
				before := trimSeparators(s[:idx])
				rest := trimSeparators(s[idx:])
				if rest != "" {
					versionParts = append(versionParts, rest)
					s = before
				}
			}
		}
	}

	title = cleanDisplayTitle(s)
	if len(versionParts) == 1 {
		version = cleanVersionLabel(versionParts[0])
	} else if len(versionParts) > 1 {
		version = cleanVersionLabel(strings.Join(versionParts, " "))
	}
	if version == "" {
		version = DefaultVersionLabel
	}
	return title, version
}

func stripTrailingPart(s string) (string, int) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 4 {
		return trimmed, 0
	}
	last := trimmed[len(trimmed)-1]
	if last < '0' || last > '9' {
		return trimmed, 0
	}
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

var processStartMaxBareYear = time.Now().Year() + 2

func isAcceptableBareYear(y int) bool {
	if y < 1900 {
		return false
	}
	if y <= processStartMaxBareYear {
		return true
	}
	return y <= time.Now().Year()+2
}

func findBareYearFast(s string) (matchStart, matchEnd int, year int16, ok bool) {
	if len(s) < 5 {
		return 0, 0, 0, false
	}
	type bareYearCand struct {
		start int
		end   int
		year  int16
	}
	var stackCands [8]bareYearCand
	cands := stackCands[:0]

	for i := 1; i+4 <= len(s); i++ {
		if !isBareYearSep(s[i-1]) {
			continue
		}
		d0, d1, d2, d3 := s[i], s[i+1], s[i+2], s[i+3]
		if !((d0 == '1' && d1 == '9') || (d0 == '2' && d1 == '0')) {
			continue
		}
		if d2 < '0' || d2 > '9' || d3 < '0' || d3 > '9' {
			continue
		}
		end := i + 4
		if end < len(s) && !isBareYearSep(s[end]) {
			continue
		}
		y := int16(d0-'0')*1000 + int16(d1-'0')*100 + int16(d2-'0')*10 + int16(d3-'0')
		cands = append(cands, bareYearCand{start: i - 1, end: end, year: y})
		i = end // skip past this 4-digit year (next loop i++ moves past trailing sep)
	}
	if len(cands) == 0 {
		return 0, 0, 0, false
	}
	for i := len(cands) - 1; i >= 0; i-- {
		c := cands[i]
		// Do not consume a year at the very beginning of the title (e.g. "2001 A Space Odyssey").
		if strings.TrimSpace(s[:c.start]) == "" {
			continue
		}
		if !isAcceptableBareYear(int(c.year)) {
			continue
		}
		after := trimSeparators(s[c.end:])
		// Accept a bare year when followed by quality/edition tokens (e.g. "Dune.2021.2160p.WEB-DL")
		// or when it is a trailing release year following an embedded title year
		// (e.g. "Wonder.Woman.1984.2020" or "Blade.Runner.2049.2017").
		// Title-only names ending in a bare year (e.g. "Wonder.Woman.1984.mkv") keep the year in the title.
		if after != "" && looksLikeVersion(after) {
			return c.start, c.end, c.year, true
		}
		if after == "" && len(cands) >= 2 && i == len(cands)-1 {
			return c.start, c.end, c.year, true
		}
	}
	return 0, 0, 0, false
}

func extractYearFromDir(dirName string) int16 {
	_, y := splitTitleAndYear(dirName)
	return y
}

func splitTitleAndYear(s string) (string, int16) {
	trimmed := strings.TrimSpace(s)
	if start, _, y, ok := findLastParenYear(trimmed); ok {
		return strings.TrimSpace(trimmed[:start]), y
	}
	return trimmed, 0
}

func seasonFromDirName(dirName string) (int, bool) {
	last := strings.TrimSpace(dirName)
	if last == "" {
		return 0, false
	}
	if hasNonASCII(last) {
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
	if equalFoldASCII(last, "specials") {
		return 0, true
	}
	if last[0] != 's' && last[0] != 'S' {
		return 0, false
	}
	p := 1
	if len(last) > 6 && hasPrefixFoldASCII(last, "season") {
		p = 6
		for p < len(last) && isEpMidSep(last[p]) {
			p++
		}
	}
	digits := len(last) - p
	if digits < 1 || digits > 3 {
		return 0, false
	}
	n := 0
	for i := p; i < len(last); i++ {
		c := last[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

func seasonFromDirs(dirs []string) (int, bool) {
	if len(dirs) == 0 {
		return 0, false
	}
	return seasonFromDirName(dirs[len(dirs)-1])
}

func parentMatchesTitle(dirs []string, candidate string) bool {
	if len(dirs) == 0 || candidate == "" {
		return false
	}
	dirTitle, _ := splitTitleAndYear(dirs[len(dirs)-1])
	slug := slugify(dirTitle)
	return slug != "" && slug == slugify(candidate)
}

func isASCIIWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func matchWordTokenAt(s string, pos int, lowerTok string) bool {
	end := pos + len(lowerTok)
	return end <= len(s) && (end == len(s) || !isASCIIWordChar(s[end])) && equalFoldASCII(s[pos:end], lowerTok)
}

func matchMultiWordTail(s string, pos int, second string) bool {
	for pos < len(s) && isEpMidSep(s[pos]) {
		pos++
	}
	return matchWordTokenAt(s, pos, second)
}

var singleWordVersionTokens = map[string]struct{}{
	"2160p": {}, "1080p": {}, "720p": {}, "576p": {}, "480p": {},
	"4k": {}, "8k": {}, "3d": {}, "uhd": {}, "fhd": {}, "hd": {}, "sd": {},
	"remux": {}, "bluray": {}, "bdrip": {}, "brrip": {}, "webdl": {}, "webrip": {},
	"hdtv": {}, "dvdrip": {}, "hdr": {}, "hdr10": {}, "dv": {}, "dovi": {}, "sdr": {},
	"hevc": {}, "h265": {}, "x265": {}, "h264": {}, "x264": {}, "av1": {}, "vp9": {},
	"atmos": {}, "truehd": {}, "dts": {}, "ac3": {}, "eac3": {}, "aac": {}, "flac": {},
	"imax": {}, "extended": {}, "unrated": {}, "theatrical": {}, "remastered": {},
	"openmatte": {}, "open_matte": {}, "finalcut": {}, "final_cut": {},
	"specialedition": {}, "special_edition": {},
	"directorcut": {}, "directorscut": {}, "director_cut": {}, "directors_cut": {},
}

// findVersionTokenIndex returns the byte offset of the first version/quality/edition
// token matching word boundaries, or -1 if none is present.
func findVersionTokenIndex(s string) int {
	n := len(s)
	var wordBuf [16]byte
	for i := 0; i < n; {
		if !isASCIIWordChar(s[i]) {
			i++
			continue
		}
		start := i
		wlen := 0
		for i < n && isASCIIWordChar(s[i]) {
			if wlen < len(wordBuf) {
				c := s[i]
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				wordBuf[wlen] = c
			}
			wlen++
			i++
		}
		if wlen > len(wordBuf) {
			continue
		}
		w := wordBuf[:wlen]
		if _, ok := singleWordVersionTokens[string(w)]; ok {
			return start
		}
		switch string(w) {
		case "blu":
			if i < n && s[i] == '-' && matchWordTokenAt(s, i+1, "ray") {
				return start
			}
		case "web":
			if i < n && s[i] == '-' && matchWordTokenAt(s, i+1, "dl") {
				return start
			}
		case "h":
			if i < n && s[i] == '.' && (matchWordTokenAt(s, i+1, "265") || matchWordTokenAt(s, i+1, "264")) {
				return start
			}
		case "open":
			if matchMultiWordTail(s, i, "matte") {
				return start
			}
		case "final":
			if matchMultiWordTail(s, i, "cut") {
				return start
			}
		case "special":
			if matchMultiWordTail(s, i, "edition") {
				return start
			}
		case "director", "directors":
			p := i
			if wlen == len("director") && p < n && s[p] == '\'' {
				p++
				if p < n && (s[p] == 's' || s[p] == 'S') {
					p++
				}
			}
			if matchMultiWordTail(s, p, "cut") {
				return start
			}
		}
	}
	return -1
}

func looksLikeVersion(s string) bool {
	return findVersionTokenIndex(s) >= 0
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
	if strings.IndexByte(s, '_') >= 0 {
		s = strings.ReplaceAll(s, "_", " ")
	}
	if strings.IndexByte(s, ' ') < 0 && strings.IndexByte(s, '.') >= 0 {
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
	if strings.ContainsAny(s, "[]()_") {
		s = versionLabelReplacer.Replace(s)
	}
	if strings.IndexByte(s, ' ') < 0 && strings.IndexByte(s, '.') >= 0 {
		s = strings.ReplaceAll(s, ".", " ")
	}
	return collapseSpaces(trimSeparators(s))
}

func trimSeparators(s string) string {
	return strings.Trim(s, " \t\r\n._-–—")
}

func collapseSpaces(s string) string {
	if s == "" {
		return ""
	}
	// Fast path: already normalized single-ASCII-space string with no leading/trailing
	// whitespace, tabs, newlines, or consecutive spaces.
	needsCollapse := false
	prevSpace := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			needsCollapse = true
			break
		}
		if c == ' ' {
			if prevSpace {
				needsCollapse = true
				break
			}
			prevSpace = true
		} else if c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			needsCollapse = true
			break
		} else {
			prevSpace = false
		}
	}
	if !needsCollapse && !prevSpace {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

func collapseSpacesBytes(src []byte) string {
	if len(src) == 0 {
		return ""
	}
	// Fast ASCII collapse in-place into src without intermediate string allocations.
	out := src[:0]
	prevSpace := true
	for i := 0; i < len(src); i++ {
		c := src[i]
		if c >= 0x80 {
			var b strings.Builder
			b.Grow(len(out) + len(src) - i)
			b.Write(out)
			b.Write(src[i:])
			return strings.Join(strings.Fields(b.String()), " ")
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			if !prevSpace {
				out = append(out, ' ')
				prevSpace = true
			}
		} else {
			out = append(out, c)
			prevSpace = false
		}
	}
	if len(out) > 0 && out[len(out)-1] == ' ' {
		out = out[:len(out)-1]
	}
	return string(out)
}

func makeSortTitle(title string) string {
	t := strings.TrimSpace(title)
	switch {
	case len(t) > 4 && hasPrefixFoldASCII(t, "the "):
		return strings.TrimSpace(t[4:])
	case len(t) > 3 && hasPrefixFoldASCII(t, "an "):
		return strings.TrimSpace(t[3:])
	case len(t) > 2 && hasPrefixFoldASCII(t, "a "):
		return strings.TrimSpace(t[2:])
	default:
		return t
	}
}

func slugify(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var stackBuf [128]byte
	var buf []byte
	if len(s) <= len(stackBuf) {
		buf = stackBuf[:0]
	} else {
		buf = make([]byte, 0, len(s))
	}
	lastDash := true
	for i := 0; i < len(s); {
		c := s[i]
		if c < 0x80 {
			switch {
			case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
				buf = append(buf, c)
				lastDash = false
			case c >= 'A' && c <= 'Z':
				buf = append(buf, c+('a'-'A'))
				lastDash = false
			default:
				if !lastDash {
					buf = append(buf, '-')
					lastDash = true
				}
			}
			i++
			continue
		}
		// Non-ASCII rune fallback.
		var b strings.Builder
		b.Grow(len(s))
		b.Write(buf)
		for _, r := range s[i:] {
			lr := unicode.ToLower(r)
			if unicode.IsLetter(lr) || unicode.IsDigit(lr) {
				b.WriteRune(lr)
				lastDash = false
			} else if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
		out := b.String()
		if len(out) > 0 && out[len(out)-1] == '-' {
			out = out[:len(out)-1]
		}
		return out
	}
	if len(buf) > 0 && buf[len(buf)-1] == '-' {
		buf = buf[:len(buf)-1]
	}
	return string(buf)
}

func isCleanRelPath(p string) bool {
	n := len(p)
	if n == 0 || p[0] == '/' || p[n-1] == '/' {
		return false
	}
	if p == "." || p == ".." {
		return false
	}
	segStart := 0
	for i := 0; i < n; i++ {
		c := p[i]
		if c == '\\' {
			return false
		}
		if c == '/' {
			segLen := i - segStart
			if segLen == 0 {
				return false
			}
			if (segLen == 1 && p[segStart] == '.') || (segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.') {
				return false
			}
			segStart = i + 1
		}
	}
	segLen := n - segStart
	if (segLen == 1 && p[segStart] == '.') || (segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.') {
		return false
	}
	return true
}

func normalizeRelPath(p string) string {
	if isCleanRelPath(p) {
		return p
	}
	if strings.IndexByte(p, '\\') >= 0 {
		p = strings.ReplaceAll(p, "\\", "/")
	}
	p = strings.TrimPrefix(p, "/")
	cleaned := path.Clean(p)
	if cleaned == "." {
		return ""
	}
	return cleaned
}
