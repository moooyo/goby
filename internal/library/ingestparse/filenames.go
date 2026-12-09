// Package ingestparse holds pure, deterministic media filename, directory-layout,
// auxiliary-path, and scan probe-policy helpers with zero OS, database, or HTTP
// dependencies.
package ingestparse

import (
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	// KindVideo identifies recognized video media extensions.
	KindVideo = "video"
	// KindAudio identifies recognized audio media extensions.
	KindAudio = "audio"

	// TVRootSeriesPath is the virtual relative path key for a registered root
	// that directly represents a single TV series.
	TVRootSeriesPath = "//series/root"
	// TVFlatRootSeriesPath reserves a distinct virtual key when a filename-derived
	// flat show happens to be named "root".
	TVFlatRootSeriesPath = "//series/flat/root"

	// MaxAdditionalParts bounds contiguous multi-part (part/cd) media stacks.
	MaxAdditionalParts = 16
)

var (
	episodePattern         = regexp.MustCompile(`(?i)^(.*?)[ ._-]*s([0-9]{1,3})e([0-9]{1,4})(?:[^0-9].*)?$`)
	seasonPattern          = regexp.MustCompile(`(?i)^season[ ._-]*([0-9]{1,3})$`)
	trackPattern           = regexp.MustCompile(`^([0-9]{1,3})[ ._-]+(.+)$`)
	tvDiscDirectoryPattern = regexp.MustCompile(`(?i)^(disc|disk|cd)[ ._-]*[0-9]{1,3}$`)
	episodeFilePairPattern = regexp.MustCompile(`(?i)^(?:.*?[ ._-]+)?s([0-9]{1,3})e([0-9]{1,4})-?e([0-9]{1,4})(?: - 第 ([0-9]{1,4})-([0-9]{1,4}) 集)?$`)
	additionalPartPattern  = regexp.MustCompile(`(?i)^(.+?)[ ._-]+(part|cd)[ ._-]*([1-9][0-9]?)$`)
)

// EpisodeMatch holds the parsed show title, season number, and episode number
// extracted from a media filename stem.
type EpisodeMatch struct {
	ShowName string
	Season   int
	Episode  int
}

// EpisodePair holds the parsed season and adjacent episode range from a
// two-episode media filename (e.g., S01E03E04 or S01E03-E04).
type EpisodePair struct {
	Season int
	First  int
	Last   int
}

// TrackMatch holds the parsed leading track number and title from a cleaned
// audio filename stem.
type TrackMatch struct {
	Number int
	Title  string
}

// AdditionalPartIdentity identifies a single contiguous multi-part video file
// within a root-relative directory.
type AdditionalPartIdentity struct {
	Directory string
	Stem      string
	Kind      string
	Index     int
}

// IgnoredName reports whether a directory entry basename should be skipped by
// the scanner (hidden files, editor backups, or partial/temporary downloads).
func IgnoredName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(name, ".") ||
		strings.HasPrefix(name, "~") ||
		strings.HasSuffix(lower, ".tmp") ||
		strings.HasSuffix(lower, ".part") ||
		strings.HasSuffix(lower, ".partial") ||
		strings.HasSuffix(lower, ".download") ||
		strings.HasSuffix(name, "~")
}

// CleanName normalizes dots, underscores, and repeated whitespace in a media
// stem into single-space-separated display text.
func CleanName(name string) string {
	return strings.Join(strings.Fields(strings.NewReplacer(".", " ", "_", " ").Replace(name)), " ")
}

// ExtensionKind classifies a filename by its lowercase extension into
// KindVideo, KindAudio, or "" for non-media extensions.
func ExtensionKind(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".m4v", ".webm", ".mpg", ".mpeg", ".ts", ".m2ts", ".mts", ".vob", ".ogv", ".3gp":
		return KindVideo
	case ".mp3", ".flac", ".m4a", ".aac", ".ogg", ".opus", ".wav", ".wma", ".aiff", ".aif", ".alac", ".ape", ".mka":
		return KindAudio
	default:
		return ""
	}
}

// IsTVDiscDirectory reports whether name is a recognized single-level disc
// folder beneath a TV season directory (e.g., "Disc 1", "CD02").
func IsTVDiscDirectory(name string) bool {
	return tvDiscDirectoryPattern.MatchString(name)
}

// TVVirtualSeriesPath computes the virtual relative path key for a flat
// filename-derived TV show while preserving TVRootSeriesPath for physical roots.
func TVVirtualSeriesPath(name string) string {
	key := "//series/" + strings.ToLower(name)
	if key == TVRootSeriesPath {
		// A filename-derived name is one path component. Keep the physical
		// root's existing key and reserve a separate key for the flat show.
		return TVFlatRootSeriesPath
	}
	return key
}

// TVSeasonNumber parses a directory name representing a TV season ("Specials"
// maps to season 0; "Season N" maps to N).
func TVSeasonNumber(name string) (int, bool) {
	if strings.EqualFold(name, "Specials") {
		return 0, true
	}
	match := seasonPattern.FindStringSubmatch(name)
	if match == nil {
		return 0, false
	}
	number, _ := strconv.Atoi(match[1])
	return number, true
}

// ParseEpisodeFilename parses SxxExx numbering and cleaned show title from a
// media filename or path.
func ParseEpisodeFilename(filePath string) (EpisodeMatch, bool) {
	base := filepath.Base(filePath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	match := episodePattern.FindStringSubmatch(stem)
	if len(match) == 0 {
		return EpisodeMatch{}, false
	}
	season, _ := strconv.Atoi(match[2])
	episode, _ := strconv.Atoi(match[3])
	return EpisodeMatch{
		ShowName: CleanName(match[1]),
		Season:   season,
		Episode:  episode,
	}, true
}

// ParseEpisodeFilePair accepts two adjacent episode numbers in a video
// filename, optionally followed by an exact CJK range label that repeats them.
// The S/E tag must match the primary S/E tag used by the ordinary scanner.
func ParseEpisodeFilePair(filePath string) (EpisodePair, bool) {
	name := filepath.Base(filePath)
	if ExtensionKind(name) != KindVideo {
		return EpisodePair{}, false
	}
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	matched := episodeFilePairPattern.FindStringSubmatchIndex(stem)
	if matched == nil {
		return EpisodePair{}, false
	}
	primary := episodePattern.FindStringSubmatchIndex(stem)
	if primary == nil || primary[4] != matched[2] || primary[6] != matched[4] {
		return EpisodePair{}, false
	}
	season, _ := strconv.Atoi(stem[matched[2]:matched[3]])
	first, _ := strconv.Atoi(stem[matched[4]:matched[5]])
	last, _ := strconv.Atoi(stem[matched[6]:matched[7]])
	if last != first+1 {
		return EpisodePair{}, false
	}
	if matched[8] >= 0 {
		labelFirst, _ := strconv.Atoi(stem[matched[8]:matched[9]])
		labelLast, _ := strconv.Atoi(stem[matched[10]:matched[11]])
		if labelFirst != first || labelLast != last {
			return EpisodePair{}, false
		}
	}
	return EpisodePair{Season: season, First: first, Last: last}, true
}

// ParseTrackFilename extracts a leading track number and remaining title from
// a cleaned audio stem.
func ParseTrackFilename(cleanStem string) (TrackMatch, bool) {
	matches := trackPattern.FindStringSubmatch(cleanStem)
	if len(matches) == 0 {
		return TrackMatch{}, false
	}
	number, _ := strconv.Atoi(matches[1])
	return TrackMatch{Number: number, Title: matches[2]}, true
}

// ParseAdditionalPart parses an explicit contiguous part/cd suffix from a
// canonical local relative media path.
func ParseAdditionalPart(relative string) (AdditionalPartIdentity, bool) {
	if !validMediaSourceRelative(relative) || path.Clean(relative) != relative {
		return AdditionalPartIdentity{}, false
	}
	name := path.Base(relative)
	name = strings.TrimSuffix(name, path.Ext(name))
	match := additionalPartPattern.FindStringSubmatch(name)
	if len(match) != 4 {
		return AdditionalPartIdentity{}, false
	}
	index, err := strconv.Atoi(match[3])
	stem := strings.TrimRight(match[1], " ._-")
	if err != nil || index < 1 || index > MaxAdditionalParts || strings.TrimSpace(stem) == "" {
		return AdditionalPartIdentity{}, false
	}
	return AdditionalPartIdentity{
		Directory: path.Dir(relative),
		Stem:      stem,
		Kind:      strings.ToLower(match[2]),
		Index:     index,
	}, true
}

// FileNFOCandidates returns the ordered local NFO candidate relative paths and
// expected NFO kind for a scanned Movie or Episode file.
func FileNFOCandidates(filePath, itemType string) ([]string, string) {
	base := strings.TrimSuffix(filePath, filepath.Ext(filePath)) + ".nfo"
	switch itemType {
	case "Movie":
		fallback := filepath.Join(filepath.Dir(filePath), "movie.nfo")
		if base == fallback {
			return []string{base}, "movie"
		}
		return []string{base, fallback}, "movie"
	case "Episode":
		return []string{base}, "episodedetails"
	default:
		return nil, ""
	}
}

// FolderNFOCandidate returns the local NFO candidate relative path and expected
// NFO kind for a scanned Series, Season, or MusicAlbum directory.
func FolderNFOCandidate(relative, itemType string) ([]string, string) {
	name, kind := "", ""
	switch itemType {
	case "Series":
		name, kind = "tvshow.nfo", "tvshow"
	case "Season":
		name, kind = "season.nfo", "season"
	case "MusicAlbum":
		name, kind = "album.nfo", "album"
	default:
		return nil, ""
	}
	return []string{filepath.Join(relative, name)}, kind
}

func hasPathTraversal(p string) bool {
	for _, component := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if component == ".." {
			return true
		}
	}
	return false
}

func validMediaSourceRelative(p string) bool {
	return p != "" && filepath.IsLocal(p) && !hasPathTraversal(p) && !strings.ContainsAny(p, "\\\x00")
}
