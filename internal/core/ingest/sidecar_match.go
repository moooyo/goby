package ingest

import "strings"

// SubtitleSidecarInfo describes a sidecar subtitle matched to a media asset.
type SubtitleSidecarInfo struct {
	RelPath   string
	Codec     string
	Language  string
	Title     string
	IsDefault bool
	IsForced  bool
}

var (
	subtitleSkipFlagTokens = []string{"sdh", "cc", "hi"}
	dirMetadataFilenames   = []string{"movie.nfo", "tvshow.nfo", "season.nfo", "album.nfo", "artist.nfo"}
)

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
		case containsFoldASCII(tok, subtitleSkipFlagTokens):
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

	return info, true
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

// matchesMetadataSidecar reports whether metaRelPath applies to mediaRelPath.
// In addition to same-directory sidecars, tvshow.nfo in an immediate parent
// series directory matches episodes inside a season subdirectory
// (e.g. "Show/tvshow.nfo" matches "Show/Season 1/S01E01.mkv").
func matchesMetadataSidecar(mediaRelPath, metaRelPath string) bool {
	if !IsMetadataSidecar(metaRelPath) {
		return false
	}
	mediaPath := normalizeRelPath(mediaRelPath)
	metaPath := normalizeRelPath(metaRelPath)
	mediaDir := cleanDir(mediaPath)
	metaDir := cleanDir(metaPath)
	metaBase := cleanBase(metaPath)

	if mediaDir != metaDir {
		// Allow parent-directory tvshow.nfo for episodes/seasons
		// stored beneath a season subdirectory.
		if mediaDir != "." && cleanDir(mediaDir) == metaDir {
			return equalFoldASCII(metaBase, "tvshow.nfo")
		}
		return false
	}

	mediaBase := cleanBase(mediaPath)
	mediaStem := mediaBase[:len(mediaBase)-len(cleanExt(mediaBase))]
	metaStem := metaBase[:len(metaBase)-len(cleanExt(metaBase))]
	if strings.EqualFold(metaStem, mediaStem) {
		return true
	}
	return containsFoldASCII(metaBase, dirMetadataFilenames)
}
