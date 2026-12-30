package ingest

import (
	"strings"

	"github.com/moooyo/goby/internal/kernel/sidecar"
	"github.com/moooyo/goby/internal/platform/storage"
)

type extMapping struct {
	ext   string
	value string
}

var (
	videoExtTable = []extMapping{
		{".mkv", "mkv"},
		{".mp4", "mp4"},
		{".m4v", "mp4"},
		{".mov", "mov"},
		{".avi", "avi"},
		{".ts", "mpegts"},
		{".webm", "webm"},
		{".m2ts", "mpegts"},
	}

	audioExtTable = []extMapping{
		{".mp3", "mp3"},
		{".ogg", "ogg"},
		{".m4a", "mp4"},
		{".flac", "flac"},
		{".opus", "opus"},
	}

	discFragmentDirs = []string{"bdmv", "video_ts", "audio_ts", "certificate"}

	// Auxiliary media-server and NAS system directories whose contents must not
	// be ingested as library media or sidecars (e.g. Emby/legacy-Goby video
	// backdrops, trailers, Synology @eaDir indexes, and recycle bins).
	ignoredSubtreeDirs = []string{
		"backdrops",
		"extrafanart",
		"extrathumbs",
		"theme-music",
		"trailers",
		"@eadir",
		"#recycle",
		"@recycle",
	}
)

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

func hasByteFoldASCII(s string, lower byte) bool {
	upper := lower - ('a' - 'A')
	return strings.IndexByte(s, lower) >= 0 || strings.IndexByte(s, upper) >= 0
}

func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func isRE2Space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}

func isASCIIWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func lookupFoldASCII(s string, table []extMapping) (string, bool) {
	for _, entry := range table {
		if equalFoldASCII(s, entry.ext) {
			return entry.value, true
		}
	}
	return "", false
}

func containsFoldASCII(s string, candidates []string) bool {
	for _, cand := range candidates {
		if equalFoldASCII(s, cand) {
			return true
		}
	}
	return false
}

func hasAnySuffixFoldASCII(s string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if hasSuffixFoldASCII(s, suffix) {
			return true
		}
	}
	return false
}

// cleanDir returns the parent directory of an already-normalized relative path
// without invoking path.Clean.
func cleanDir(relPath string) string { return sidecar.CleanDir(relPath) }

// cleanBase returns the final path element of an already-normalized relative path.
func cleanBase(relPath string) string { return sidecar.CleanBase(relPath) }

// cleanExt returns the filename extension (including the leading '.') of relPath.
func cleanExt(relPath string) string { return sidecar.CleanExt(relPath) }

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

func normalizeRelPath(p string) string { return sidecar.NormalizeRelPath(p) }

type scanFileClass uint8

const (
	scanFileNone scanFileClass = iota
	scanFileMedia
	scanFileSubtitle
	scanFileMetadata
	scanFileArtwork
)

func videoContainerForExt(ext string) (string, bool) {
	if len(ext) < 3 || len(ext) > 5 {
		return "", false
	}
	return lookupFoldASCII(ext, videoExtTable)
}

func audioContainerForExt(ext string) (string, bool) {
	if len(ext) < 4 || len(ext) > 5 {
		return "", false
	}
	return lookupFoldASCII(ext, audioExtTable)
}

func isAudioExt(ext string) bool {
	_, ok := audioContainerForExt(ext)
	return ok
}

func hasDirSegmentClean(clean string, candidates []string) bool {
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
		if containsFoldASCII(seg, candidates) {
			return true
		}
		if dir == "" {
			break
		}
	}
	return false
}

func isDiscFragmentClean(clean string) bool {
	return hasDirSegmentClean(clean, discFragmentDirs)
}

func isIgnoredSubtreeClean(clean string) bool {
	return hasDirSegmentClean(clean, ignoredSubtreeDirs)
}

// isRelevantScanDirName reports whether a subdirectory base name should be
// traversed during library walks. Auxiliary ignored subtrees (e.g. @eaDir,
// #recycle, backdrops, trailers) and raw optical disc fragment trees (BDMV,
// VIDEO_TS, AUDIO_TS, CERTIFICATE) are pruned before descent so storage
// backends avoid opening, listing, or statting any descendant.
// storage.StagePreviewDir (.goby-previews) is intentionally traversed so full
// library scans discover curated preview clips into ScanStats.StagePreviews.
func isRelevantScanDirName(name string) bool {
	return !containsFoldASCII(name, ignoredSubtreeDirs) && !containsFoldASCII(name, discFragmentDirs)
}

// classifyCleanPath classifies an already-normalized relative path in a single
// extension scan, avoiding redundant path.Ext and normalizeRelPath calls.
func classifyCleanPath(clean string) scanFileClass {
	if strings.HasPrefix(clean, storage.StagePreviewDir+"/") || isIgnoredSubtreeClean(clean) {
		return scanFileNone
	}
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
	switch sidecar.ClassifyClean(clean) {
	case sidecar.KindSubtitle:
		return scanFileSubtitle
	case sidecar.KindMetadata:
		return scanFileMetadata
	case sidecar.KindArtwork:
		return scanFileArtwork
	default:
		return scanFileNone
	}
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

// IsDiscFragment reports whether relPath resides inside a raw optical disc
// folder structure (Blu-ray BDMV/CERTIFICATE or DVD VIDEO_TS/AUDIO_TS) that
// should not be ingested as individual media files.
func IsDiscFragment(relPath string) bool {
	return isDiscFragmentClean(normalizeRelPath(relPath))
}

// IsMediaFile reports whether relPath has a supported video or audio media extension
// and is not a raw Blu-ray/DVD disc fragment or auxiliary ignored subtree file.
func IsMediaFile(relPath string) bool {
	ext := cleanExt(relPath)
	if _, ok := videoContainerForExt(ext); !ok {
		if _, ok := audioContainerForExt(ext); !ok {
			return false
		}
	}
	clean := normalizeRelPath(relPath)
	return !isDiscFragmentClean(clean) && !isIgnoredSubtreeClean(clean)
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
func IsSubtitleSidecar(relPath string) bool { return sidecar.IsSubtitle(relPath) }

// IsMetadataSidecar reports whether relPath is a recognized local .nfo metadata sidecar.
func IsMetadataSidecar(relPath string) bool { return sidecar.IsMetadata(relPath) }

// IsArtworkSidecar reports whether relPath is a recognized local artwork sidecar
// (poster, folder, backdrop, or fanart image).
func IsArtworkSidecar(relPath string) bool { return sidecar.IsArtwork(relPath) }

// IsSidecarFile reports whether relPath is a subtitle, metadata, or artwork sidecar.
func IsSidecarFile(relPath string) bool { return sidecar.IsSidecar(relPath) }
