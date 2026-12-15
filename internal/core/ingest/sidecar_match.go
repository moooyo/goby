package ingest

import "github.com/moooyo/goby/internal/kernel/sidecar"

// SubtitleSidecarInfo describes a sidecar subtitle matched to a media asset.
type SubtitleSidecarInfo = sidecar.SubtitleInfo

// ParseSubtitleSidecar checks whether sidecarRelPath belongs to mediaRelPath
// (same directory and matching filename stem) and extracts language/flag hints.
func ParseSubtitleSidecar(mediaRelPath, sidecarRelPath string) (SubtitleSidecarInfo, bool) {
	return sidecar.ParseSubtitle(mediaRelPath, sidecarRelPath)
}

func parseSubtitleSidecarClean(mediaPath, sidecarPath string) (SubtitleSidecarInfo, bool) {
	return sidecar.ParseSubtitleClean(mediaPath, sidecarPath)
}

func matchesMetadataSidecar(mediaRelPath, metaRelPath string) bool {
	return sidecar.MatchesMetadata(mediaRelPath, metaRelPath)
}
