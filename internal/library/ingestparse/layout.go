package ingestparse

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
)

// ErrInvalidInput indicates a malformed relative path or unsupported non-regular
// filesystem entry mode passed to a pure ingest classifier.
var ErrInvalidInput = errors.New("invalid ingest input")

// DirEntrySummary carries the pure name and entry-type facts needed to classify
// a directory without touching the filesystem.
type DirEntrySummary struct {
	Name      string
	IsDir     bool
	IsRegular bool
}

// IsTVVideoEntry reports whether entry is a non-ignored regular video file.
func IsTVVideoEntry(entry DirEntrySummary) bool {
	return entry.IsRegular && !IgnoredName(entry.Name) && ExtensionKind(entry.Name) == KindVideo
}

// TVShowMetadataPresent reports whether entries contain a regular tvshow.nfo
// marker file. Directory classification relies only on name and type.
func TVShowMetadataPresent(entries []DirEntrySummary) bool {
	for _, entry := range entries {
		if entry.Name == "tvshow.nfo" && entry.IsRegular {
			return true
		}
	}
	return false
}

// TVDirectoryDecision is the pure result of inspecting one directory's
// immediate entries for TV series classification.
type TVDirectoryDecision uint8

const (
	// TVDirectoryNotSeries means the directory is a grouping folder, not a series.
	TVDirectoryNotSeries TVDirectoryDecision = iota
	// TVDirectoryIsSeries means immediate evidence confirms the directory is a series.
	TVDirectoryIsSeries
	// TVDirectoryNeedsSeasonLookahead means immediate entries include season
	// subdirectories that must be checked for video files (up to one disc level).
	TVDirectoryNeedsSeasonLookahead
)

// ClassifyTVDirectory evaluates immediate directory entries for TV series
// evidence. A grouping directory cannot inherit series evidence from arbitrary
// descendants; mixed-title flat episode folders remain grouping folders unless
// a tvshow.nfo marker is present.
func ClassifyTVDirectory(entries []DirEntrySummary, remainingDepth int) TVDirectoryDecision {
	if TVShowMetadataPresent(entries) {
		return TVDirectoryIsSeries
	}
	var hasVideo, hasDirectories, hasSeason, numbered, mixedTitles bool
	var title string
	for _, entry := range entries {
		name := entry.Name
		if IgnoredName(name) {
			continue
		}
		if entry.IsDir {
			hasDirectories = true
			if _, ok := TVSeasonNumber(name); ok {
				hasSeason = true
			}
			continue
		}
		if !IsTVVideoEntry(entry) {
			continue
		}
		hasVideo = true
		match, ok := ParseEpisodeFilename(name)
		if !ok {
			continue
		}
		numbered = true
		// A flat folder of episodes from several named shows is a grouping
		// folder unless a stronger local marker says otherwise.
		if match.ShowName == "" {
			continue
		}
		if title == "" {
			title = match.ShowName
		} else if !strings.EqualFold(title, match.ShowName) {
			mixedTitles = true
		}
	}
	if !mixedTitles && (numbered || hasVideo && !hasDirectories) {
		return TVDirectoryIsSeries
	}
	if !hasSeason || remainingDepth < 1 {
		return TVDirectoryNotSeries
	}
	return TVDirectoryNeedsSeasonLookahead
}

// TVRootSeasonDecision classifies a registered root's immediate season directory.
type TVRootSeasonDecision uint8

const (
	// TVRootSeasonBlockedByShowNFO indicates a tvshow.nfo marker suppresses
	// root-level season treatment because the directory is itself a show.
	TVRootSeasonBlockedByShowNFO TVRootSeasonDecision = iota
	// TVRootSeasonHasDirectVideo indicates at least one regular video exists directly.
	TVRootSeasonHasDirectVideo
	// TVRootSeasonNeedsDiscLookahead indicates callers should inspect immediate
	// disc subdirectories for video files.
	TVRootSeasonNeedsDiscLookahead
)

// ClassifyTVRootSeason evaluates immediate entries of a candidate root-level
// TV season directory.
func ClassifyTVRootSeason(entries []DirEntrySummary) TVRootSeasonDecision {
	if TVShowMetadataPresent(entries) {
		return TVRootSeasonBlockedByShowNFO
	}
	for _, entry := range entries {
		if IsTVVideoEntry(entry) {
			return TVRootSeasonHasDirectVideo
		}
	}
	return TVRootSeasonNeedsDiscLookahead
}

// MediaHierarchy holds the ancestor context established by the directory walk
// prior to classifying a single media file.
type MediaHierarchy struct {
	ParentID     string
	SeriesID     string
	SeasonID     string
	AlbumID      string
	SeasonNumber int
}

// EmbeddedMusicMeta carries the normalized embedded tag overrides from a probe
// or warm-prefetch cache entry for an audio file.
type EmbeddedMusicMeta struct {
	Title             string
	TrackNumber       int
	DiscNumber        int
	ApplyTrackNumbers bool
}

// ScannedMediaClassification is the pure item type, display name, parent,
// numbering, and virtual-folder requirement derived for one media file.
type ScannedMediaClassification struct {
	ItemType            string
	Name                string
	ParentID            string
	IndexNumber         int
	ParentIndex         int
	ParentNumberDefined bool
	NeedVirtualSeries   bool
	NeedVirtualSeason   bool
	VirtualSeriesID     string
	VirtualSeriesName   string
}

// ClassifyScannedMedia derives the canonical catalog item type, display name,
// numbering, and virtual series/season requirements for a scanned media file.
func ClassifyScannedMedia(collectionType, rootBaseName, filePath, kind string, current MediaHierarchy, music EmbeddedMusicMeta) ScannedMediaClassification {
	cls := ScannedMediaClassification{
		Name:     CleanName(strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))),
		ItemType: "Movie",
		ParentID: current.ParentID,
	}
	if kind == KindAudio {
		cls.ItemType = "Audio"
		if current.AlbumID != "" {
			cls.ParentID = current.AlbumID
		}
		if track, ok := ParseTrackFilename(cls.Name); ok {
			cls.IndexNumber = track.Number
			cls.Name = track.Title
		}
		if music.Title != "" {
			cls.Name = music.Title
		}
		if music.ApplyTrackNumbers {
			if music.TrackNumber > 0 {
				cls.IndexNumber = music.TrackNumber
			}
			if music.DiscNumber > 0 {
				cls.ParentIndex = music.DiscNumber
			}
		}
		return cls
	}
	ep, hasEpisode := ParseEpisodeFilename(filePath)
	if collectionType == "tvshows" || (collectionType == "mixed" && hasEpisode) {
		cls.ItemType = "Episode"
		if hasEpisode {
			cls.ParentNumberDefined = true
			cls.ParentIndex = ep.Season
			cls.IndexNumber = ep.Episode
			cls.VirtualSeriesID = current.SeriesID
			cls.NeedVirtualSeries = cls.VirtualSeriesID == ""
			if cls.NeedVirtualSeries {
				cls.VirtualSeriesName = ep.ShowName
				if cls.VirtualSeriesName == "" {
					cls.VirtualSeriesName = rootBaseName
				}
			}
			cls.ParentID = current.SeasonID
			cls.NeedVirtualSeason = cls.ParentID == "" || current.SeasonNumber != cls.ParentIndex
		} else if current.SeasonID != "" {
			cls.ParentID = current.SeasonID
			cls.ParentIndex = current.SeasonNumber
			cls.ParentNumberDefined = true
		}
	}
	return cls
}

// ThemePathKind distinguishes reserved non-candidate paths from audio or video
// theme asset candidates.
type ThemePathKind string

const (
	ThemePathKindNone  ThemePathKind = "none"
	ThemePathKindSong  ThemePathKind = "song"
	ThemePathKindVideo ThemePathKind = "video"
)

// ThemePathLayout identifies the outer theme reservation boundary.
type ThemePathLayout string

const (
	ThemePathLayoutNone      ThemePathLayout = "none"
	ThemePathLayoutFile      ThemePathLayout = "theme-file"
	ThemePathLayoutMusic     ThemePathLayout = "theme-music"
	ThemePathLayoutBackdrops ThemePathLayout = "backdrops"
)

// ThemePathClassification separates exclusion from resource candidacy. A
// reserved path with Kind=ThemePathKindNone still stays out of the ordinary
// media walk and album audio detection.
type ThemePathClassification struct {
	Reserved       bool
	Kind           ThemePathKind
	OwnerDirectory string
	Layout         ThemePathLayout
}

// ThemePathNameEqual compares a single path component against an expected fixed
// ASCII layout name without matching non-ASCII case-fold aliases.
func ThemePathNameEqual(name, expected string) bool {
	return len(name) == len(expected) && strings.EqualFold(name, expected)
}

// ThemePathDirectoryLayout classifies a single directory component as a
// reserved theme container layout, or ThemePathLayoutNone.
func ThemePathDirectoryLayout(name string) ThemePathLayout {
	if ThemePathNameEqual(name, "theme-music") {
		return ThemePathLayoutMusic
	}
	if ThemePathNameEqual(name, "backdrops") {
		return ThemePathLayoutBackdrops
	}
	return ThemePathLayoutNone
}

// ClassifyThemePath recognizes preserved theme layouts without touching the
// filesystem. Relative paths must use canonical slash separators below a
// registered root, and mode must be a regular file or directory without symlinks.
func ClassifyThemePath(relative string, mode fs.FileMode) (ThemePathClassification, error) {
	ordinary := ThemePathClassification{Kind: ThemePathKindNone, Layout: ThemePathLayoutNone}
	if relative == "." || !validMediaSourceRelative(relative) || path.Clean(relative) != relative ||
		strings.TrimSpace(relative) == "" {
		return ordinary, fmt.Errorf("%w: theme paths must be canonical local relative entry paths", ErrInvalidInput)
	}
	if mode.Type() != 0 && mode.Type() != fs.ModeDir {
		return ordinary, fmt.Errorf("%w: theme classification requires a regular file or directory without symlinks", ErrInvalidInput)
	}

	components := strings.Split(relative, "/")
	last := len(components) - 1
	isDirectory := mode.Type() == fs.ModeDir
	for index, component := range components {
		if index == last && !isDirectory {
			break
		}
		layout := ThemePathDirectoryLayout(component)
		if layout == ThemePathLayoutNone {
			continue
		}
		owner := "."
		if index != 0 {
			owner = strings.Join(components[:index], "/")
		}
		reserved := ThemePathClassification{Reserved: true, Kind: ThemePathKindNone, OwnerDirectory: owner, Layout: layout}
		// The first reserved directory protects all descendants. Only a regular
		// immediate child with the corresponding media extension is a candidate.
		if isDirectory || index != last-1 || IgnoredName(components[last]) {
			return reserved, nil
		}
		switch ExtensionKind(components[last]) {
		case KindAudio:
			if layout == ThemePathLayoutMusic {
				reserved.Kind = ThemePathKindSong
			}
		case KindVideo:
			if layout == ThemePathLayoutBackdrops {
				reserved.Kind = ThemePathKindVideo
			}
		}
		return reserved, nil
	}

	name := components[last]
	if !isDirectory && ExtensionKind(name) == KindAudio && ThemePathNameEqual(strings.TrimSuffix(name, path.Ext(name)), "theme") {
		return ThemePathClassification{
			Reserved:       true,
			Kind:           ThemePathKindSong,
			OwnerDirectory: path.Dir(relative),
			Layout:         ThemePathLayoutFile,
		}, nil
	}
	return ordinary, nil
}

const (
	// ExtraKindClip identifies featurettes attached to a Movie owner.
	ExtraKindClip = "clip"
	// ExtraKindDeletedScene identifies deleted scenes attached to a Movie owner.
	ExtraKindDeletedScene = "deleted_scene"
	// ExtraKindTrailer identifies local trailers attached to a Movie owner.
	ExtraKindTrailer = "trailer"
)

// ExtraPathClassification describes whether a path belongs to a reserved Movie
// extra directory boundary and whether the leaf is a candidate video extra.
type ExtraPathClassification struct {
	Reserved       bool
	Kind           string
	OwnerDirectory string
	Boundary       string
}

// ExtraDirectoryKind maps a recognized Movie extra directory component to its
// canonical extra kind, or "" when unrecognized.
func ExtraDirectoryKind(name string) string {
	switch {
	case ThemePathNameEqual(name, "featurettes"):
		return ExtraKindClip
	case ThemePathNameEqual(name, "deleted scenes"):
		return ExtraKindDeletedScene
	case ThemePathNameEqual(name, "trailers"):
		return ExtraKindTrailer
	default:
		return ""
	}
}

// ClassifyExtraPath recognizes witnessed Movie extra directory layouts. The
// first auxiliary directory owns its entire subtree: a nested theme or extra
// directory cannot promote resources through that outer reservation.
func ClassifyExtraPath(relative string, mode fs.FileMode) (ExtraPathClassification, error) {
	ordinary := ExtraPathClassification{}
	if relative == "." || !validMediaSourceRelative(relative) || path.Clean(relative) != relative ||
		strings.TrimSpace(relative) == "" {
		return ordinary, fmt.Errorf("%w: extra paths must be canonical local relative entry paths", ErrInvalidInput)
	}
	if mode.Type() != 0 && mode.Type() != fs.ModeDir {
		return ordinary, fmt.Errorf("%w: extra classification requires a regular file or directory without symlinks", ErrInvalidInput)
	}
	parts := strings.Split(relative, "/")
	last := len(parts) - 1
	for index, component := range parts {
		if index == last && !mode.IsDir() {
			break
		}
		if ThemePathDirectoryLayout(component) != ThemePathLayoutNone {
			return ordinary, nil
		}
		kind := ExtraDirectoryKind(component)
		if kind == "" {
			continue
		}
		owner := "."
		if index != 0 {
			owner = strings.Join(parts[:index], "/")
		}
		result := ExtraPathClassification{
			Reserved:       true,
			OwnerDirectory: owner,
			Boundary:       strings.Join(parts[:index+1], "/"),
		}
		if !mode.IsDir() && index == last-1 && !IgnoredName(parts[last]) && ExtensionKind(parts[last]) == KindVideo {
			result.Kind = kind
		}
		return result, nil
	}
	return ordinary, nil
}

// ClassifyScannedThemePath applies the Movie-only outer extra boundary before
// delegating to ClassifyThemePath so nested theme folders inside Movie extras
// cannot escape their outer extra reservation.
func ClassifyScannedThemePath(collectionType, relative string, mode fs.FileMode) (ThemePathClassification, error) {
	if collectionType == "movies" {
		extra, err := ClassifyExtraPath(relative, mode)
		if err != nil {
			return ThemePathClassification{}, err
		}
		if extra.Reserved {
			return ThemePathClassification{Kind: ThemePathKindNone, Layout: ThemePathLayoutNone}, nil
		}
	}
	return ClassifyThemePath(relative, mode)
}
