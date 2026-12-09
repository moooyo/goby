package ingestparse

import (
	"path/filepath"
	"strings"
)

// ProbeTier identifies which prober capability tier a scan should use for a
// given file.
type ProbeTier uint8

const (
	// ProbeTierFull selects the full prober (e.g. ForceProbe, theme/extra roles,
	// or when no specialized fast scan prober is configured).
	ProbeTierFull ProbeTier = iota
	// ProbeTierBasicVideo selects the basic video scan prober without optional
	// seek-index analysis for ordinary video imports.
	ProbeTierBasicVideo
	// ProbeTierBasicAudio selects the basic audio scan prober without exhaustive
	// packet/frame timing analysis for ordinary music imports.
	ProbeTierBasicAudio
)

// MaxScanRouteDomains caps the number of governing configured anchor domains
// associated with a single scan root route.
const MaxScanRouteDomains = 16

// IsVideoIngestCollection reports whether collectionType accepts video ingest
// optimizations (movies, tvshows, or mixed).
func IsVideoIngestCollection(collectionType string) bool {
	return collectionType == "movies" || collectionType == "tvshows" || collectionType == "mixed"
}

// IsMusicOrMixedCollection reports whether collectionType accepts music ingest
// optimizations (music or mixed).
func IsMusicOrMixedCollection(collectionType string) bool {
	return collectionType == "music" || collectionType == "mixed"
}

// SelectScanProbeTier determines which prober tier applies to a scanned file
// based on collection type, media kind, ordinary-vs-auxiliary role, ForceProbe,
// and configured fast-probe availability.
func SelectScanProbeTier(collectionType, kind string, isOrdinaryRole, forceProbe, hasBasicVideo, hasBasicAudio bool) ProbeTier {
	if isOrdinaryRole && !forceProbe {
		if kind == KindVideo && IsVideoIngestCollection(collectionType) && hasBasicVideo {
			return ProbeTierBasicVideo
		}
		if kind == KindAudio && IsMusicOrMixedCollection(collectionType) && hasBasicAudio {
			return ProbeTierBasicAudio
		}
	}
	return ProbeTierFull
}

// ResolveRootRouteDomains computes the governing primary domain (shortest
// configured ancestor containing rootAllowedPath) and the ordered deduplicated
// list of all configured domains covering rootAllowedPath. It returns ok=false
// if rootAllowedPath is not matched exactly in configured, is not absolute, or
// exceeds MaxScanRouteDomains.
func ResolveRootRouteDomains(rootAllowedPath string, configured []string) (string, []string, bool) {
	exact := false
	domain := rootAllowedPath
	for _, approved := range configured {
		if approved == rootAllowedPath {
			exact = true
		}
		if pathWithin(approved, rootAllowedPath) && len(approved) < len(domain) {
			domain = approved
		}
	}
	if !exact || domain == "" || !filepath.IsAbs(domain) {
		return "", nil, false
	}
	cleanDomain := filepath.Clean(domain)
	seen := make(map[string]bool, len(configured)+1)
	domains := make([]string, 0, 4)
	addDomain := func(p string) {
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			domains = append(domains, p)
		}
	}
	addDomain(cleanDomain)
	for _, approved := range configured {
		if pathWithin(approved, rootAllowedPath) {
			addDomain(approved)
		}
	}
	if len(domains) > MaxScanRouteDomains {
		return "", nil, false
	}
	return cleanDomain, domains, true
}

func pathWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
