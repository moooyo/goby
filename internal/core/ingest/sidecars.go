package ingest

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"path"
	"slices"
	"sort"
	"strings"
)

const sidecarIndexMapThreshold = 8

type sidecarFile struct {
	relPath string
	size    int64
	mtimeNS int64
}

type subSidecarEntry struct {
	file      sidecarFile
	lowerStem string
}

type subDirBucket struct {
	files    []subSidecarEntry
	byPrefix map[string][]int
	indexed  bool
}

func (b *subDirBucket) ensureIndexed() {
	if b.indexed || len(b.files) <= sidecarIndexMapThreshold {
		return
	}
	b.byPrefix = make(map[string][]int, len(b.files)*2)
	for i, e := range b.files {
		ls := e.lowerStem
		b.byPrefix[ls] = append(b.byPrefix[ls], i)
		for pos := 0; pos < len(ls); pos++ {
			if ls[pos] == '.' {
				prefix := ls[:pos]
				b.byPrefix[prefix] = append(b.byPrefix[prefix], i)
			}
		}
	}
	b.indexed = true
}

type metaSidecarEntry struct {
	file       sidecarFile
	lowerBase  string
	lowerStem  string
	isGobyJSON bool
	sharedRank int // > 0 for directory-shared metadata files (movie.nfo, tvshow.nfo, etc.)
	parentRank int // 50 for series.goby.json, 55 for tvshow.nfo, 0 otherwise
}

type metaDirBucket struct {
	shared       []metaSidecarEntry
	parentShared []metaSidecarEntry
	exact        []metaSidecarEntry
	byStem       map[string][]int
	indexed      bool
}

func (b *metaDirBucket) ensureIndexed() {
	if b.indexed || len(b.exact) <= sidecarIndexMapThreshold {
		return
	}
	b.byStem = make(map[string][]int, len(b.exact))
	for i, e := range b.exact {
		b.byStem[e.lowerStem] = append(b.byStem[e.lowerStem], i)
	}
	b.indexed = true
}

const (
	artworkSlotPoster   uint8 = 1
	artworkSlotBackdrop uint8 = 2
)

type artSidecarEntry struct {
	file            sidecarFile
	lowerStem       string
	targetMediaStem string
	slot            uint8
	extRank         int
	rank            int
	isShared        bool
}

type artDirBucket struct {
	shared   []artSidecarEntry
	byTarget []artSidecarEntry
	byStem   map[string][]int
	indexed  bool
}

func (b *artDirBucket) ensureIndexed() {
	if b.indexed || len(b.byTarget) <= sidecarIndexMapThreshold {
		return
	}
	b.byStem = make(map[string][]int, len(b.byTarget))
	for i, e := range b.byTarget {
		b.byStem[e.targetMediaStem] = append(b.byStem[e.targetMediaStem], i)
	}
	b.indexed = true
}

// sidecarIndex indexes discovered local subtitle, metadata, and artwork sidecars
// by normalized directory and (for large directories) by lowercased media stem so
// matching scales as O(M + S) instead of O(M * S).
type sidecarIndex struct {
	dirSubtitles map[string]*subDirBucket
	dirMetadata  map[string]*metaDirBucket
	dirArtwork   map[string]*artDirBucket
	totalCount   int
}

func newSidecarIndex() *sidecarIndex {
	return &sidecarIndex{
		dirSubtitles: make(map[string]*subDirBucket),
		dirMetadata:  make(map[string]*metaDirBucket),
		dirArtwork:   make(map[string]*artDirBucket),
	}
}

func (idx *sidecarIndex) isEmpty() bool {
	return idx == nil || idx.totalCount == 0
}

// finalize builds stem lookup maps for large directory buckets so subsequent
// queries are read-only and safe for concurrent access across worker goroutines.
func (idx *sidecarIndex) finalize() {
	for _, b := range idx.dirSubtitles {
		b.ensureIndexed()
	}
	for _, b := range idx.dirMetadata {
		b.ensureIndexed()
	}
	for _, b := range idx.dirArtwork {
		b.ensureIndexed()
	}
}

func (idx *sidecarIndex) addSubtitle(relPath string, size, mtimeNS int64) {
	dir := path.Dir(relPath)
	base := path.Base(relPath)
	ext := path.Ext(base)
	lowerStem := strings.ToLower(base[:len(base)-len(ext)])

	b := idx.dirSubtitles[dir]
	if b == nil {
		b = &subDirBucket{}
		idx.dirSubtitles[dir] = b
	}
	b.files = append(b.files, subSidecarEntry{
		file:      sidecarFile{relPath: relPath, size: size, mtimeNS: mtimeNS},
		lowerStem: lowerStem,
	})
	idx.totalCount++
}

func (idx *sidecarIndex) addMetadata(relPath string, size, mtimeNS int64) {
	dir := path.Dir(relPath)
	lowerBase := strings.ToLower(path.Base(relPath))

	entry := metaSidecarEntry{
		file:      sidecarFile{relPath: relPath, size: size, mtimeNS: mtimeNS},
		lowerBase: lowerBase,
	}
	if strings.HasSuffix(lowerBase, ".goby.json") {
		entry.isGobyJSON = true
		entry.lowerStem = strings.TrimSuffix(lowerBase, ".goby.json")
		switch lowerBase {
		case "metadata.goby.json":
			entry.sharedRank = 2
		case "series.goby.json":
			entry.sharedRank = 3
			entry.parentRank = 50
		case "movie.goby.json", "season.goby.json", "album.goby.json":
			entry.sharedRank = 3
		}
	} else {
		entry.lowerStem = strings.TrimSuffix(lowerBase, path.Ext(lowerBase))
		switch lowerBase {
		case "movie.nfo":
			entry.sharedRank = 20
		case "season.nfo":
			entry.sharedRank = 25
		case "tvshow.nfo":
			entry.sharedRank = 30
			entry.parentRank = 55
		case "album.nfo", "artist.nfo":
			entry.sharedRank = 35
		}
	}

	b := idx.dirMetadata[dir]
	if b == nil {
		b = &metaDirBucket{}
		idx.dirMetadata[dir] = b
	}
	if entry.sharedRank > 0 {
		b.shared = append(b.shared, entry)
		if entry.parentRank > 0 {
			b.parentShared = append(b.parentShared, entry)
		}
	} else {
		b.exact = append(b.exact, entry)
	}
	idx.totalCount++
}

func (idx *sidecarIndex) addArtwork(relPath string, size, mtimeNS int64) {
	dir := path.Dir(relPath)
	base := path.Base(relPath)
	ext := path.Ext(base)
	extRank := artworkExtRank(relPath)
	lowerStem := strings.ToLower(base[:len(base)-len(ext)])

	entry := artSidecarEntry{
		file:      sidecarFile{relPath: relPath, size: size, mtimeNS: mtimeNS},
		lowerStem: lowerStem,
		extRank:   extRank,
	}
	switch {
	case lowerStem == "poster":
		entry.slot = artworkSlotPoster
		entry.rank = 20 + extRank
		entry.isShared = true
	case lowerStem == "folder":
		entry.slot = artworkSlotPoster
		entry.rank = 30 + extRank
		entry.isShared = true
	case lowerStem == "backdrop":
		entry.slot = artworkSlotBackdrop
		entry.rank = 20 + extRank
		entry.isShared = true
	case lowerStem == "fanart":
		entry.slot = artworkSlotBackdrop
		entry.rank = 30 + extRank
		entry.isShared = true
	case strings.HasSuffix(lowerStem, "-poster"):
		entry.slot = artworkSlotPoster
		entry.targetMediaStem = lowerStem[:len(lowerStem)-len("-poster")]
		entry.rank = 10 + extRank
	case strings.HasSuffix(lowerStem, "-backdrop"):
		entry.slot = artworkSlotBackdrop
		entry.targetMediaStem = lowerStem[:len(lowerStem)-len("-backdrop")]
		entry.rank = 10 + extRank
	case strings.HasSuffix(lowerStem, "-fanart"):
		entry.slot = artworkSlotBackdrop
		entry.targetMediaStem = lowerStem[:len(lowerStem)-len("-fanart")]
		entry.rank = 15 + extRank
	default:
		return
	}

	b := idx.dirArtwork[dir]
	if b == nil {
		b = &artDirBucket{}
		idx.dirArtwork[dir] = b
	}
	if entry.isShared {
		b.shared = append(b.shared, entry)
	} else {
		b.byTarget = append(b.byTarget, entry)
	}
	idx.totalCount++
}

// lowerStemInto lowers the filename stem of a normalized relPath into dst without
// heap allocation for ASCII filenames.
func lowerStemInto(relPath string, dst []byte) []byte {
	base := path.Base(relPath)
	ext := path.Ext(base)
	stem := base[:len(base)-len(ext)]
	dst = dst[:0]
	for i := 0; i < len(stem); i++ {
		c := stem[i]
		if c >= 0x80 {
			return append(dst[:0], strings.ToLower(stem)...)
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}

// sidecarScratch holds reusable per-goroutine buffers and a SHA-256 hasher to
// avoid heap allocations during high-volume sidecar digest checks and matching.
type sidecarScratch struct {
	hasher      hash.Hash
	stemBuf     []byte
	files       []sidecarFile
	rankedMeta  []rankedSidecar
	rankedPost  []rankedSidecar
	rankedBack  []rankedSidecar
	numBuf      [17]byte
	sumBuf      [sha256.Size]byte
	metaHex     [32]byte
	subHex      [32]byte
	combinedBuf [2 + 32 + 3 + 32]byte
}

func newSidecarScratch() *sidecarScratch {
	return &sidecarScratch{
		hasher:  sha256.New(),
		stemBuf: make([]byte, 0, 128),
		files:   make([]sidecarFile, 0, 16),
	}
}

func (sc *sidecarScratch) hashFilesToHex(files []sidecarFile, dst *[32]byte) bool {
	if len(files) == 0 {
		return false
	}
	if len(files) > 1 {
		slices.SortFunc(files, compareSidecarFile)
	}
	sc.hasher.Reset()
	for _, f := range files {
		_, _ = sc.hasher.Write([]byte(f.relPath))
		sc.numBuf[0] = 0
		binary.BigEndian.PutUint64(sc.numBuf[1:9], uint64(f.size))
		binary.BigEndian.PutUint64(sc.numBuf[9:17], uint64(f.mtimeNS))
		_, _ = sc.hasher.Write(sc.numBuf[:])
		_, _ = sc.hasher.Write(sc.numBuf[:1])
	}
	sc.hasher.Sum(sc.sumBuf[:0])
	hex.Encode(dst[:], sc.sumBuf[:16])
	return true
}

func compareSidecarFile(a, b sidecarFile) int {
	if a.relPath != b.relPath {
		return strings.Compare(a.relPath, b.relPath)
	}
	if a.size != b.size {
		if a.size < b.size {
			return -1
		}
		return 1
	}
	if a.mtimeNS < b.mtimeNS {
		return -1
	}
	if a.mtimeNS > b.mtimeNS {
		return 1
	}
	return 0
}

func (idx *sidecarIndex) collectMatchedSubtitles(dir string, lowerMediaBytes []byte, dst []sidecarFile) []sidecarFile {
	b := idx.dirSubtitles[dir]
	if b == nil || len(b.files) == 0 {
		return dst
	}
	if b.indexed {
		indices := b.byPrefix[string(lowerMediaBytes)]
		for _, pos := range indices {
			dst = append(dst, b.files[pos].file)
		}
		return dst
	}
	mlen := len(lowerMediaBytes)
	for _, sub := range b.files {
		ls := sub.lowerStem
		if len(ls) == mlen {
			if ls == string(lowerMediaBytes) {
				dst = append(dst, sub.file)
			}
		} else if len(ls) > mlen && ls[mlen] == '.' && ls[:mlen] == string(lowerMediaBytes) {
			dst = append(dst, sub.file)
		}
	}
	return dst
}

func (idx *sidecarIndex) collectMatchedMediaFiles(dir string, lowerMediaBytes []byte, dst []sidecarFile) []sidecarFile {
	if mb := idx.dirMetadata[dir]; mb != nil {
		for _, m := range mb.shared {
			dst = append(dst, m.file)
		}
		if mb.indexed {
			for _, pos := range mb.byStem[string(lowerMediaBytes)] {
				dst = append(dst, mb.exact[pos].file)
			}
		} else {
			for _, m := range mb.exact {
				if m.lowerStem == string(lowerMediaBytes) {
					dst = append(dst, m.file)
				}
			}
		}
	}
	if dir != "." && dir != "" {
		parentDir := path.Dir(dir)
		if pb := idx.dirMetadata[parentDir]; pb != nil {
			for _, m := range pb.parentShared {
				dst = append(dst, m.file)
			}
		}
	}
	if ab := idx.dirArtwork[dir]; ab != nil {
		for _, a := range ab.shared {
			dst = append(dst, a.file)
		}
		if ab.indexed {
			for _, pos := range ab.byStem[string(lowerMediaBytes)] {
				dst = append(dst, ab.byTarget[pos].file)
			}
		} else {
			for _, a := range ab.byTarget {
				if a.targetMediaStem == string(lowerMediaBytes) {
					dst = append(dst, a.file)
				}
			}
		}
	}
	return dst
}

// combinedDigestMatches reports whether mediaRelPath's current deterministic
// sidecar digest equals expectedDigest without allocating result slices.
func (idx *sidecarIndex) combinedDigestMatches(mediaRelPath, expectedDigest string, sc *sidecarScratch) bool {
	if idx.isEmpty() {
		return expectedDigest == ""
	}
	dir := path.Dir(mediaRelPath)
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)

	sc.files = idx.collectMatchedMediaFiles(dir, sc.stemBuf, sc.files[:0])
	hasMeta := sc.hashFilesToHex(sc.files, &sc.metaHex)

	sc.files = idx.collectMatchedSubtitles(dir, sc.stemBuf, sc.files[:0])
	hasSub := sc.hashFilesToHex(sc.files, &sc.subHex)

	if !hasMeta && !hasSub {
		return expectedDigest == ""
	}
	n := 0
	sc.combinedBuf[n] = 'm'
	sc.combinedBuf[n+1] = ':'
	n += 2
	if hasMeta {
		n += copy(sc.combinedBuf[n:], sc.metaHex[:])
	}
	sc.combinedBuf[n] = '|'
	sc.combinedBuf[n+1] = 's'
	sc.combinedBuf[n+2] = ':'
	n += 3
	if hasSub {
		n += copy(sc.combinedBuf[n:], sc.subHex[:])
	}
	return string(sc.combinedBuf[:n]) == expectedDigest
}

func (idx *sidecarIndex) matchSubtitlesWithScratch(mediaRelPath string, sc *sidecarScratch) (paths []string, maxMtime int64, digest string) {
	dir := path.Dir(mediaRelPath)
	b := idx.dirSubtitles[dir]
	if b == nil || len(b.files) == 0 {
		return nil, 0, ""
	}
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)
	sc.files = idx.collectMatchedSubtitles(dir, sc.stemBuf, sc.files[:0])
	if len(sc.files) == 0 {
		return nil, 0, ""
	}
	paths = make([]string, len(sc.files))
	for i, f := range sc.files {
		paths[i] = f.relPath
		if f.mtimeNS > maxMtime {
			maxMtime = f.mtimeNS
		}
	}
	if sc.hashFilesToHex(sc.files, &sc.subHex) {
		digest = string(sc.subHex[:])
	}
	return paths, maxMtime, digest
}

func (idx *sidecarIndex) matchSubtitles(mediaRelPath string) (paths []string, maxMtime int64, digest string) {
	return idx.matchSubtitlesWithScratch(mediaRelPath, newSidecarScratch())
}

type rankedSidecar struct {
	relPath string
	rank    int
	size    int64
	mtimeNS int64
}

func artworkExtRank(relPath string) int {
	ext := path.Ext(relPath)
	switch len(ext) {
	case 4:
		if equalFoldASCII(ext, ".jpg") {
			return 0
		}
		if equalFoldASCII(ext, ".png") {
			return 2
		}
	case 5:
		if equalFoldASCII(ext, ".jpeg") {
			return 1
		}
		if equalFoldASCII(ext, ".webp") {
			return 3
		}
	}
	return 4
}

func sortRankedPaths(items []rankedSidecar) ([]string, int64) {
	if len(items) == 0 {
		return nil, 0
	}
	if len(items) > 1 {
		sort.Slice(items, func(i, j int) bool {
			if items[i].rank != items[j].rank {
				return items[i].rank < items[j].rank
			}
			return items[i].relPath < items[j].relPath
		})
	}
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

func (idx *sidecarIndex) matchMediaSidecarsWithScratch(mediaRelPath string, sc *sidecarScratch) (meta, posters, backdrops []string, maxMtime int64, digest string) {
	dir := path.Dir(mediaRelPath)
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)

	sc.rankedMeta = sc.rankedMeta[:0]
	if mb := idx.dirMetadata[dir]; mb != nil {
		for _, m := range mb.shared {
			rank := m.sharedRank
			if m.lowerStem == string(sc.stemBuf) {
				if m.isGobyJSON {
					rank = 1
				} else {
					rank = 10
				}
			}
			sc.rankedMeta = append(sc.rankedMeta, rankedSidecar{
				relPath: m.file.relPath,
				rank:    rank,
				size:    m.file.size,
				mtimeNS: m.file.mtimeNS,
			})
		}
		if mb.indexed {
			for _, pos := range mb.byStem[string(sc.stemBuf)] {
				m := mb.exact[pos]
				rank := 10
				if m.isGobyJSON {
					rank = 1
				}
				sc.rankedMeta = append(sc.rankedMeta, rankedSidecar{
					relPath: m.file.relPath,
					rank:    rank,
					size:    m.file.size,
					mtimeNS: m.file.mtimeNS,
				})
			}
		} else {
			for _, m := range mb.exact {
				if m.lowerStem == string(sc.stemBuf) {
					rank := 10
					if m.isGobyJSON {
						rank = 1
					}
					sc.rankedMeta = append(sc.rankedMeta, rankedSidecar{
						relPath: m.file.relPath,
						rank:    rank,
						size:    m.file.size,
						mtimeNS: m.file.mtimeNS,
					})
				}
			}
		}
	}
	// Check immediate parent directory for tvshow.nfo / series.goby.json.
	if dir != "." && dir != "" {
		parentDir := path.Dir(dir)
		if pb := idx.dirMetadata[parentDir]; pb != nil {
			for _, m := range pb.parentShared {
				sc.rankedMeta = append(sc.rankedMeta, rankedSidecar{
					relPath: m.file.relPath,
					rank:    m.parentRank,
					size:    m.file.size,
					mtimeNS: m.file.mtimeNS,
				})
			}
		}
	}

	sc.rankedPost = sc.rankedPost[:0]
	sc.rankedBack = sc.rankedBack[:0]
	if ab := idx.dirArtwork[dir]; ab != nil {
		for _, a := range ab.shared {
			rs := rankedSidecar{relPath: a.file.relPath, rank: a.rank, size: a.file.size, mtimeNS: a.file.mtimeNS}
			if a.slot == artworkSlotPoster {
				sc.rankedPost = append(sc.rankedPost, rs)
			} else if a.slot == artworkSlotBackdrop {
				sc.rankedBack = append(sc.rankedBack, rs)
			}
		}
		if ab.indexed {
			for _, pos := range ab.byStem[string(sc.stemBuf)] {
				a := ab.byTarget[pos]
				rs := rankedSidecar{relPath: a.file.relPath, rank: a.rank, size: a.file.size, mtimeNS: a.file.mtimeNS}
				if a.slot == artworkSlotPoster {
					sc.rankedPost = append(sc.rankedPost, rs)
				} else if a.slot == artworkSlotBackdrop {
					sc.rankedBack = append(sc.rankedBack, rs)
				}
			}
		} else {
			for _, a := range ab.byTarget {
				if a.targetMediaStem != string(sc.stemBuf) {
					continue
				}
				rs := rankedSidecar{relPath: a.file.relPath, rank: a.rank, size: a.file.size, mtimeNS: a.file.mtimeNS}
				if a.slot == artworkSlotPoster {
					sc.rankedPost = append(sc.rankedPost, rs)
				} else if a.slot == artworkSlotBackdrop {
					sc.rankedBack = append(sc.rankedBack, rs)
				}
			}
		}
	}

	if len(sc.rankedMeta) == 0 && len(sc.rankedPost) == 0 && len(sc.rankedBack) == 0 {
		return nil, nil, nil, 0, ""
	}

	var mMtime, pMtime, bMtime int64
	meta, mMtime = sortRankedPaths(sc.rankedMeta)
	posters, pMtime = sortRankedPaths(sc.rankedPost)
	backdrops, bMtime = sortRankedPaths(sc.rankedBack)
	maxMtime = max(mMtime, max(pMtime, bMtime))

	sc.files = sc.files[:0]
	for _, r := range sc.rankedMeta {
		sc.files = append(sc.files, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	for _, r := range sc.rankedPost {
		sc.files = append(sc.files, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	for _, r := range sc.rankedBack {
		sc.files = append(sc.files, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	if sc.hashFilesToHex(sc.files, &sc.metaHex) {
		digest = string(sc.metaHex[:])
	}
	return meta, posters, backdrops, maxMtime, digest
}

func (idx *sidecarIndex) matchMediaSidecars(mediaRelPath string) (meta, posters, backdrops []string, maxMtime int64, digest string) {
	return idx.matchMediaSidecarsWithScratch(mediaRelPath, newSidecarScratch())
}

func hashSidecarFiles(files []sidecarFile) string {
	if len(files) == 0 {
		return ""
	}
	sorted := make([]sidecarFile, len(files))
	copy(sorted, files)
	sc := newSidecarScratch()
	if !sc.hashFilesToHex(sorted, &sc.metaHex) {
		return ""
	}
	return string(sc.metaHex[:])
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
	lastSeg := path.Base(dir)
	if _, ok := seasonFromDirs([]string{lastSeg}); ok {
		parent := path.Dir(dir)
		return parent, dir, true
	}
	return dir, "", false
}

func (idx *sidecarIndex) matchSeriesSidecars(episodeRelPath string) (meta, posters, backdrops []string) {
	seriesDir, _, _ := episodeParentDirs(episodeRelPath)

	var rankedMeta []rankedSidecar
	if mb := idx.dirMetadata[seriesDir]; mb != nil {
		for _, m := range mb.shared {
			switch m.lowerBase {
			case "series.goby.json":
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 1, mtimeNS: m.file.mtimeNS})
			case "metadata.goby.json":
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 2, mtimeNS: m.file.mtimeNS})
			case "tvshow.nfo":
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 10, mtimeNS: m.file.mtimeNS})
			}
		}
	}

	var rankedPosters, rankedBackdrops []rankedSidecar
	if ab := idx.dirArtwork[seriesDir]; ab != nil {
		for _, a := range ab.shared {
			switch a.lowerStem {
			case "poster":
				rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.file.relPath, rank: 10 + a.extRank, mtimeNS: a.file.mtimeNS})
			case "folder":
				rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.file.relPath, rank: 20 + a.extRank, mtimeNS: a.file.mtimeNS})
			case "backdrop":
				rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.file.relPath, rank: 10 + a.extRank, mtimeNS: a.file.mtimeNS})
			case "fanart":
				rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.file.relPath, rank: 20 + a.extRank, mtimeNS: a.file.mtimeNS})
			}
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
		if mb := idx.dirMetadata[seasonDir]; mb != nil {
			for _, m := range mb.shared {
				switch m.lowerBase {
				case "season.goby.json":
					rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 1, mtimeNS: m.file.mtimeNS})
				case "metadata.goby.json":
					rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 2, mtimeNS: m.file.mtimeNS})
				case "season.nfo":
					rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 10, mtimeNS: m.file.mtimeNS})
				}
			}
		}
		if ab := idx.dirArtwork[seasonDir]; ab != nil {
			for _, a := range ab.shared {
				switch a.lowerStem {
				case "poster":
					rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.file.relPath, rank: 10 + a.extRank, mtimeNS: a.file.mtimeNS})
				case "folder":
					rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.file.relPath, rank: 20 + a.extRank, mtimeNS: a.file.mtimeNS})
				case "backdrop":
					rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.file.relPath, rank: 10 + a.extRank, mtimeNS: a.file.mtimeNS})
				case "fanart":
					rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.file.relPath, rank: 20 + a.extRank, mtimeNS: a.file.mtimeNS})
				}
			}
		}
	}

	// Also match season-specific posters in the series root (e.g. season01-poster.jpg).
	wantTarget := fmt.Sprintf("season%02d", seasonNum)
	if seasonNum == 0 {
		wantTarget = "season-specials"
	}
	if ab := idx.dirArtwork[seriesDir]; ab != nil {
		if ab.indexed {
			for _, pos := range ab.byStem[wantTarget] {
				a := ab.byTarget[pos]
				if a.slot == artworkSlotPoster {
					rankedPosters = append(rankedPosters, rankedSidecar{
						relPath: a.file.relPath,
						rank:    5 + a.extRank,
						mtimeNS: a.file.mtimeNS,
					})
				}
			}
		} else {
			for _, a := range ab.byTarget {
				if a.slot == artworkSlotPoster && a.targetMediaStem == wantTarget {
					rankedPosters = append(rankedPosters, rankedSidecar{
						relPath: a.file.relPath,
						rank:    5 + a.extRank,
						mtimeNS: a.file.mtimeNS,
					})
				}
			}
		}
	}

	meta, _ = sortRankedPaths(rankedMeta)
	posters, _ = sortRankedPaths(rankedPosters)
	backdrops, _ = sortRankedPaths(rankedBackdrops)
	return meta, posters, backdrops
}
