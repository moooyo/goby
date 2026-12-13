package ingest

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"path"
	"sort"
	"strings"
)

type sidecarFile struct {
	relPath string
	size    int64
	mtimeNS int64
}

type unchangedMediaFile struct {
	relPath  string
	existing ExistingAsset
}

type sidecarIndex struct {
	dirSubtitles map[string][]sidecarFile
	dirMetadata  map[string][]sidecarFile
	dirArtwork   map[string][]sidecarFile
}

func newSidecarIndex() *sidecarIndex {
	return &sidecarIndex{
		dirSubtitles: make(map[string][]sidecarFile),
		dirMetadata:  make(map[string][]sidecarFile),
		dirArtwork:   make(map[string][]sidecarFile),
	}
}

func (idx *sidecarIndex) matchSubtitles(mediaRelPath string) (paths []string, maxMtime int64, digest string) {
	dir := path.Dir(mediaRelPath)
	subs := idx.dirSubtitles[dir]
	if len(subs) == 0 {
		return nil, 0, ""
	}
	var matched []sidecarFile
	for _, sub := range subs {
		if _, ok := ParseSubtitleSidecar(mediaRelPath, sub.relPath); ok {
			paths = append(paths, sub.relPath)
			matched = append(matched, sub)
			if sub.mtimeNS > maxMtime {
				maxMtime = sub.mtimeNS
			}
		}
	}
	return paths, maxMtime, hashSidecarFiles(matched)
}

type rankedSidecar struct {
	relPath string
	rank    int
	size    int64
	mtimeNS int64
}

func metadataSidecarRank(mediaRelPath, metaRelPath string) (int, bool) {
	if !matchesMetadataSidecar(mediaRelPath, metaRelPath) {
		return 0, false
	}
	mediaPath := normalizeRelPath(mediaRelPath)
	metaPath := normalizeRelPath(metaRelPath)
	mediaDir := path.Dir(mediaPath)
	metaDir := path.Dir(metaPath)
	metaBase := strings.ToLower(path.Base(metaPath))

	if mediaDir != metaDir {
		if metaBase == "series.goby.json" {
			return 50, true
		}
		return 55, true // parent tvshow.nfo
	}

	mediaBase := path.Base(mediaPath)
	mediaStem := strings.ToLower(strings.TrimSuffix(mediaBase, path.Ext(mediaBase)))

	if strings.HasSuffix(metaBase, ".goby.json") {
		metaStem := strings.TrimSuffix(metaBase, ".goby.json")
		if metaStem == mediaStem {
			return 1, true
		}
		if metaBase == "metadata.goby.json" {
			return 2, true
		}
		return 3, true
	}

	metaStem := strings.TrimSuffix(metaBase, path.Ext(metaBase))
	if metaStem == mediaStem {
		return 10, true
	}
	switch metaBase {
	case "movie.nfo":
		return 20, true
	case "season.nfo":
		return 25, true
	case "tvshow.nfo":
		return 30, true
	default:
		return 35, true
	}
}

func artworkExtRank(relPath string) int {
	switch strings.ToLower(path.Ext(relPath)) {
	case ".jpg":
		return 0
	case ".jpeg":
		return 1
	case ".png":
		return 2
	case ".webp":
		return 3
	default:
		return 4
	}
}

func classifyItemArtwork(mediaRelPath, artRelPath string) (slot string, rank int, ok bool) {
	mediaPath := normalizeRelPath(mediaRelPath)
	artPath := normalizeRelPath(artRelPath)
	if path.Dir(mediaPath) != path.Dir(artPath) {
		return "", 0, false
	}
	mediaBase := path.Base(mediaPath)
	mediaStem := strings.ToLower(strings.TrimSuffix(mediaBase, path.Ext(mediaBase)))

	artBase := strings.ToLower(path.Base(artPath))
	artStem := strings.TrimSuffix(artBase, path.Ext(artBase))
	extRank := artworkExtRank(artPath)

	switch {
	case artStem == mediaStem+"-poster":
		return "poster", 10 + extRank, true
	case artStem == "poster":
		return "poster", 20 + extRank, true
	case artStem == "folder":
		return "poster", 30 + extRank, true
	case artStem == mediaStem+"-backdrop":
		return "backdrop", 10 + extRank, true
	case artStem == mediaStem+"-fanart":
		return "backdrop", 15 + extRank, true
	case artStem == "backdrop":
		return "backdrop", 20 + extRank, true
	case artStem == "fanart":
		return "backdrop", 30 + extRank, true
	default:
		return "", 0, false
	}
}

func sortRankedPaths(items []rankedSidecar) ([]string, int64) {
	if len(items) == 0 {
		return nil, 0
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].rank != items[j].rank {
			return items[i].rank < items[j].rank
		}
		return items[i].relPath < items[j].relPath
	})
	out := make([]string, len(items))
	var maxMtime int64
	for i, it := range items {
		out[i] = it.relPath
		if it.mtimeNS > maxMtime {
			maxMtime = it.mtimeNS
		}
	}
	return out, maxMtime
}

func (idx *sidecarIndex) matchMediaSidecars(mediaRelPath string) (meta, posters, backdrops []string, maxMtime int64, digest string) {
	dir := path.Dir(mediaRelPath)

	var rankedMeta []rankedSidecar
	for _, m := range idx.dirMetadata[dir] {
		if rank, ok := metadataSidecarRank(mediaRelPath, m.relPath); ok {
			rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: rank, size: m.size, mtimeNS: m.mtimeNS})
		}
	}
	// Check immediate parent directory for tvshow.nfo / series.goby.json.
	if dir != "." && dir != "" {
		parentDir := path.Dir(dir)
		for _, m := range idx.dirMetadata[parentDir] {
			if rank, ok := metadataSidecarRank(mediaRelPath, m.relPath); ok {
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: rank, size: m.size, mtimeNS: m.mtimeNS})
			}
		}
	}

	var rankedPosters, rankedBackdrops []rankedSidecar
	for _, a := range idx.dirArtwork[dir] {
		slot, rank, ok := classifyItemArtwork(mediaRelPath, a.relPath)
		if !ok {
			continue
		}
		if slot == "poster" {
			rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: rank, size: a.size, mtimeNS: a.mtimeNS})
		} else if slot == "backdrop" {
			rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: rank, size: a.size, mtimeNS: a.mtimeNS})
		}
	}

	var mMtime, pMtime, bMtime int64
	meta, mMtime = sortRankedPaths(rankedMeta)
	posters, pMtime = sortRankedPaths(rankedPosters)
	backdrops, bMtime = sortRankedPaths(rankedBackdrops)
	maxMtime = max(mMtime, max(pMtime, bMtime))

	all := make([]sidecarFile, 0, len(rankedMeta)+len(rankedPosters)+len(rankedBackdrops))
	for _, r := range rankedMeta {
		all = append(all, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	for _, r := range rankedPosters {
		all = append(all, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	for _, r := range rankedBackdrops {
		all = append(all, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	return meta, posters, backdrops, maxMtime, hashSidecarFiles(all)
}

func hashSidecarFiles(files []sidecarFile) string {
	if len(files) == 0 {
		return ""
	}
	sorted := make([]sidecarFile, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].relPath != sorted[j].relPath {
			return sorted[i].relPath < sorted[j].relPath
		}
		if sorted[i].size != sorted[j].size {
			return sorted[i].size < sorted[j].size
		}
		return sorted[i].mtimeNS < sorted[j].mtimeNS
	})
	h := sha256.New()
	var numBuf [16]byte
	for _, f := range sorted {
		_, _ = h.Write([]byte(f.relPath))
		_, _ = h.Write([]byte{0})
		binary.BigEndian.PutUint64(numBuf[0:8], uint64(f.size))
		binary.BigEndian.PutUint64(numBuf[8:16], uint64(f.mtimeNS))
		_, _ = h.Write(numBuf[:])
		_, _ = h.Write([]byte{0})
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func formatCombinedSidecarDigest(metaDigest, subDigest string) string {
	if metaDigest == "" && subDigest == "" {
		return ""
	}
	return "m:" + metaDigest + "|s:" + subDigest
}

func parseCombinedSidecarDigest(combined string) (metaDigest, subDigest string, hasDigest bool) {
	if combined == "" {
		return "", "", false
	}
	if !strings.HasPrefix(combined, "m:") {
		return combined, combined, true
	}
	rest := strings.TrimPrefix(combined, "m:")
	mPart, sPart, ok := strings.Cut(rest, "|s:")
	if !ok {
		return combined, combined, true
	}
	return mPart, sPart, true
}

func episodeParentDirs(episodeRelPath string) (seriesDir string, seasonDir string, hasSeasonDir bool) {
	clean := normalizeRelPath(episodeRelPath)
	dir := path.Dir(clean)
	if dir == "." || dir == "" {
		return ".", "", false
	}
	dirs := strings.Split(dir, "/")
	if _, ok := seasonFromDirs(dirs); ok {
		parent := path.Dir(dir)
		return parent, dir, true
	}
	return dir, "", false
}

func (idx *sidecarIndex) matchSeriesSidecars(episodeRelPath string) (meta, posters, backdrops []string) {
	seriesDir, _, _ := episodeParentDirs(episodeRelPath)

	var rankedMeta []rankedSidecar
	for _, m := range idx.dirMetadata[seriesDir] {
		base := strings.ToLower(path.Base(m.relPath))
		switch base {
		case "series.goby.json":
			rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 1, mtimeNS: m.mtimeNS})
		case "metadata.goby.json":
			rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 2, mtimeNS: m.mtimeNS})
		case "tvshow.nfo":
			rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 10, mtimeNS: m.mtimeNS})
		}
	}

	var rankedPosters, rankedBackdrops []rankedSidecar
	for _, a := range idx.dirArtwork[seriesDir] {
		base := strings.ToLower(path.Base(a.relPath))
		stem := strings.TrimSuffix(base, path.Ext(base))
		extRank := artworkExtRank(a.relPath)
		switch stem {
		case "poster":
			rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: 10 + extRank, mtimeNS: a.mtimeNS})
		case "folder":
			rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: 20 + extRank, mtimeNS: a.mtimeNS})
		case "backdrop":
			rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: 10 + extRank, mtimeNS: a.mtimeNS})
		case "fanart":
			rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: 20 + extRank, mtimeNS: a.mtimeNS})
		}
	}

	meta, _ = sortRankedPaths(rankedMeta)
	posters, _ = sortRankedPaths(rankedPosters)
	backdrops, _ = sortRankedPaths(rankedBackdrops)
	return meta, posters, backdrops
}

func (idx *sidecarIndex) matchSeasonSidecars(episodeRelPath string, seasonNum int) (meta, posters, backdrops []string) {
	seriesDir, seasonDir, hasSeasonDir := episodeParentDirs(episodeRelPath)

	var rankedMeta, rankedPosters, rankedBackdrops []rankedSidecar
	if hasSeasonDir {
		for _, m := range idx.dirMetadata[seasonDir] {
			base := strings.ToLower(path.Base(m.relPath))
			switch base {
			case "season.goby.json":
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 1, mtimeNS: m.mtimeNS})
			case "metadata.goby.json":
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 2, mtimeNS: m.mtimeNS})
			case "season.nfo":
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 10, mtimeNS: m.mtimeNS})
			}
		}
		for _, a := range idx.dirArtwork[seasonDir] {
			base := strings.ToLower(path.Base(a.relPath))
			stem := strings.TrimSuffix(base, path.Ext(base))
			extRank := artworkExtRank(a.relPath)
			switch stem {
			case "poster":
				rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: 10 + extRank, mtimeNS: a.mtimeNS})
			case "folder":
				rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: 20 + extRank, mtimeNS: a.mtimeNS})
			case "backdrop":
				rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: 10 + extRank, mtimeNS: a.mtimeNS})
			case "fanart":
				rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: 20 + extRank, mtimeNS: a.mtimeNS})
			}
		}
	}

	// Also match season-specific posters in the series root (e.g. season01-poster.jpg).
	wantPrefix := fmt.Sprintf("season%02d-poster", seasonNum)
	if seasonNum == 0 {
		wantPrefix = "season-specials-poster"
	}
	for _, a := range idx.dirArtwork[seriesDir] {
		base := strings.ToLower(path.Base(a.relPath))
		stem := strings.TrimSuffix(base, path.Ext(base))
		if stem == wantPrefix {
			rankedPosters = append(rankedPosters, rankedSidecar{
				relPath: a.relPath,
				rank:    5 + artworkExtRank(a.relPath),
				mtimeNS: a.mtimeNS,
			})
		}
	}

	meta, _ = sortRankedPaths(rankedMeta)
	posters, _ = sortRankedPaths(rankedPosters)
	backdrops, _ = sortRankedPaths(rankedBackdrops)
	return meta, posters, backdrops
}
