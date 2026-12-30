package ingest

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"slices"
	"strings"

	"github.com/moooyo/goby/internal/kernel/sidecar"
	"github.com/moooyo/goby/internal/platform/storage"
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
	files   []subSidecarEntry
	indexed bool
}

type metaSidecarEntry struct {
	file       sidecarFile
	lowerBase  string
	lowerStem  string
	isGobyJSON bool
	sharedRank int // > 0 for directory-shared metadata files (movie.nfo, tvshow.nfo, etc.)
	parentRank int // 55 for tvshow.nfo, 0 otherwise
}

type metaDirBucket struct {
	shared       []metaSidecarEntry
	parentShared []metaSidecarEntry
	exact        []metaSidecarEntry
	indexed      bool
}

type artSidecarEntry struct {
	file            sidecarFile
	lowerStem       string
	targetMediaStem string
	slot            sidecar.ArtworkSlot
	extRank         int
	rank            int
	containerRank   int
	isShared        bool
}

type artDirBucket struct {
	shared   []artSidecarEntry
	byTarget []artSidecarEntry
	indexed  bool
}

func sortSliceIfNeeded[T any](items []T, cmpFn func(T, T) int) {
	if !slices.IsSortedFunc(items, cmpFn) {
		slices.SortFunc(items, cmpFn)
	}
}

func (b *subDirBucket) ensureIndexed() {
	if b.indexed || len(b.files) <= sidecarIndexMapThreshold {
		return
	}
	sortSliceIfNeeded(b.files, func(a, b subSidecarEntry) int {
		return cmp.Or(strings.Compare(a.lowerStem, b.lowerStem), strings.Compare(a.file.relPath, b.file.relPath))
	})
	b.indexed = true
}

func (b *metaDirBucket) ensureIndexed() {
	if b.indexed || len(b.exact) <= sidecarIndexMapThreshold {
		return
	}
	sortSliceIfNeeded(b.exact, func(a, b metaSidecarEntry) int {
		return cmp.Or(strings.Compare(a.lowerStem, b.lowerStem), strings.Compare(a.file.relPath, b.file.relPath))
	})
	b.indexed = true
}

func (b *artDirBucket) ensureIndexed() {
	if b.indexed || len(b.byTarget) <= sidecarIndexMapThreshold {
		return
	}
	sortSliceIfNeeded(b.byTarget, func(a, b artSidecarEntry) int {
		return cmp.Or(strings.Compare(a.targetMediaStem, b.targetMediaStem), strings.Compare(a.file.relPath, b.file.relPath))
	})
	b.indexed = true
}

func compareStringBytesDot(s string, b []byte) int {
	mlen := len(b)
	if len(s) < mlen {
		if s < string(b[:len(s)]) {
			return -1
		}
		if s > string(b[:len(s)]) {
			return 1
		}
		return -1
	}
	prefix := s[:mlen]
	if prefix != string(b) {
		if prefix < string(b) {
			return -1
		}
		return 1
	}
	if len(s) == mlen {
		return -1
	}
	if c := cmp.Compare(s[mlen], byte('.')); c != 0 {
		return c
	}
	if len(s) == mlen+1 {
		return 0
	}
	return 1
}

func hasPrefixDotBytes(s string, b []byte) bool {
	mlen := len(b)
	return len(s) > mlen && s[mlen] == '.' && s[:mlen] == string(b)
}

func lowerBound[T any](entries []T, less func(T) bool) int {
	lo, hi := 0, len(entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if less(entries[mid]) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// sidecarIndex indexes discovered local subtitle, metadata, and artwork sidecars
// by normalized directory and (for large directories) sorted stem slices so
// matching scales as O((M + S) log S) with zero index map/slice allocations.
type sidecarIndex struct {
	dirSubtitles map[string]*subDirBucket
	dirMetadata  map[string]*metaDirBucket
	dirArtwork   map[string]*artDirBucket
	totalCount   int
}

func newSidecarIndex() *sidecarIndex { return &sidecarIndex{} }

func (idx *sidecarIndex) isEmpty() bool { return idx == nil || idx.totalCount == 0 }

// finalize sorts large directory buckets so subsequent queries use binary search
// and remain strictly read-only across concurrent worker goroutines.
func (idx *sidecarIndex) finalize() {
	if idx == nil || idx.totalCount == 0 {
		return
	}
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
	dir := cleanDir(relPath)
	base := cleanBase(relPath)
	ext := cleanExt(base)
	lowerStem := strings.ToLower(base[:len(base)-len(ext)])

	if idx.dirSubtitles == nil {
		idx.dirSubtitles = make(map[string]*subDirBucket)
	}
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
	dir := cleanDir(relPath)
	lowerBase := strings.ToLower(cleanBase(relPath))
	ext := cleanExt(lowerBase)
	sharedRank, parentRank := sidecar.ClassifyMetadataBase(lowerBase)

	entry := metaSidecarEntry{
		file:       sidecarFile{relPath: relPath, size: size, mtimeNS: mtimeNS},
		lowerBase:  lowerBase,
		lowerStem:  lowerBase[:len(lowerBase)-len(ext)],
		sharedRank: sharedRank,
		parentRank: parentRank,
	}

	if idx.dirMetadata == nil {
		idx.dirMetadata = make(map[string]*metaDirBucket)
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
	dir := cleanDir(relPath)
	base := cleanBase(relPath)
	ext := cleanExt(base)
	extRank := sidecar.ArtworkExtRank(ext)
	lowerStem := strings.ToLower(base[:len(base)-len(ext)])

	match, ok := sidecar.ClassifyArtworkStem(lowerStem, extRank)
	if !ok {
		return
	}
	entry := artSidecarEntry{
		file:            sidecarFile{relPath: relPath, size: size, mtimeNS: mtimeNS},
		lowerStem:       lowerStem,
		targetMediaStem: match.TargetStem,
		slot:            match.Slot,
		extRank:         extRank,
		rank:            match.Rank,
		containerRank:   match.ContainerRank,
		isShared:        match.IsShared,
	}

	if idx.dirArtwork == nil {
		idx.dirArtwork = make(map[string]*artDirBucket)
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
	return sidecar.LowerStemInto(relPath, dst)
}

// sidecarScratch holds reusable per-goroutine buffers and a SHA-256 hasher to
// avoid heap allocations during high-volume sidecar digest checks and matching.
type sidecarScratch struct {
	hasher      hash.Hash
	stemBuf     []byte
	hashBuf     []byte
	files       []sidecarFile
	rankedMeta  []rankedSidecar
	rankedPost  []rankedSidecar
	rankedBack  []rankedSidecar
	sumBuf      [sha256.Size]byte
	metaHex     [32]byte
	subHex      [32]byte
	combinedBuf [2 + 32 + 3 + 32]byte
}

func newSidecarScratch() *sidecarScratch {
	return &sidecarScratch{
		hasher:  sha256.New(),
		stemBuf: make([]byte, 0, 128),
		hashBuf: make([]byte, 0, 256),
		files:   make([]sidecarFile, 0, 16),
	}
}

func sidecarHashParts(baseDir, relPath string) (prefix, rest string) {
	scDir := cleanDir(relPath)
	if scDir == baseDir {
		return "", cleanBase(relPath)
	}
	if baseDir != "." && baseDir != "" && scDir == cleanDir(baseDir) {
		return "../", cleanBase(relPath)
	}
	return "", relPath
}

func compareTwoPartString(p1, s1, p2, s2 string) int {
	if p1 == p2 {
		return strings.Compare(s1, s2)
	}
	n1, n2 := len(p1)+len(s1), len(p2)+len(s2)
	n := min(n1, n2)
	for i := 0; i < n; i++ {
		var c1, c2 byte
		if i < len(p1) {
			c1 = p1[i]
		} else {
			c1 = s1[i-len(p1)]
		}
		if i < len(p2) {
			c2 = p2[i]
		} else {
			c2 = s2[i-len(p2)]
		}
		if c1 != c2 {
			if c1 < c2 {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(n1, n2)
}

func compareSidecarFileRel(baseDir string, a, b sidecarFile) int {
	ap, ar := sidecarHashParts(baseDir, a.relPath)
	bp, br := sidecarHashParts(baseDir, b.relPath)
	return cmp.Or(compareTwoPartString(ap, ar, bp, br), cmp.Compare(a.size, b.size), cmp.Compare(a.mtimeNS, b.mtimeNS))
}

func (sc *sidecarScratch) hashFilesToHex(baseDir string, files []sidecarFile, dst *[32]byte) bool {
	if len(files) == 0 {
		return false
	}
	if len(files) > 1 {
		sortSliceIfNeeded(files, func(a, b sidecarFile) int {
			return compareSidecarFileRel(baseDir, a, b)
		})
	}
	sc.hasher.Reset()
	for _, f := range files {
		prefix, rest := sidecarHashParts(baseDir, f.relPath)
		sc.hashBuf = sc.hashBuf[:0]
		if prefix != "" {
			sc.hashBuf = append(sc.hashBuf, prefix...)
		}
		sc.hashBuf = append(sc.hashBuf, rest...)
		sc.hashBuf = append(sc.hashBuf, 0)
		sc.hashBuf = binary.BigEndian.AppendUint64(sc.hashBuf, uint64(f.size))
		sc.hashBuf = binary.BigEndian.AppendUint64(sc.hashBuf, uint64(f.mtimeNS))
		sc.hashBuf = append(sc.hashBuf, 0)
		_, _ = sc.hasher.Write(sc.hashBuf)
	}
	sc.hasher.Sum(sc.sumBuf[:0])
	hex.Encode(dst[:], sc.sumBuf[:16])
	return true
}

func (sc *sidecarScratch) formatCombinedBytes(hasMeta, hasSub bool) []byte {
	if !hasMeta && !hasSub {
		return nil
	}
	n := copy(sc.combinedBuf[:], "m:")
	if hasMeta {
		n += copy(sc.combinedBuf[n:], sc.metaHex[:])
	}
	n += copy(sc.combinedBuf[n:], "|s:")
	if hasSub {
		n += copy(sc.combinedBuf[n:], sc.subHex[:])
	}
	return sc.combinedBuf[:n]
}

func newDirSidecarIndex(sidecars []bufferedSidecar) *sidecarIndex {
	idx := newSidecarIndex()
	for _, sc := range sidecars {
		addBufferedSidecar(idx, nil, sc)
	}
	idx.finalize()
	return idx
}

// collectBufferedForDirChunk returns all directory-shared sidecars plus the
// exact-stem metadata/artwork and prefix-matched subtitles relevant to mediaChunk,
// reusing sidecarIndex's sorted stem buckets without duplicating indexing logic.
func (idx *sidecarIndex) collectBufferedForDirChunk(dir string, mediaChunk []storage.FileEntry) []bufferedSidecar {
	if idx.isEmpty() {
		return nil
	}
	mb := idx.dirMetadata[dir]
	ab := idx.dirArtwork[dir]
	sb := idx.dirSubtitles[dir]

	sharedCap := 0
	if mb != nil {
		sharedCap += len(mb.shared)
	}
	if ab != nil {
		sharedCap += len(ab.shared)
	}
	out := make([]bufferedSidecar, 0, sharedCap+len(mediaChunk))
	if mb != nil {
		for _, m := range mb.shared {
			out = append(out, bufferedSidecar{kind: sidecarKindMetadata, relPath: m.file.relPath, size: m.file.size, mtimeNS: m.file.mtimeNS})
		}
	}
	if ab != nil {
		for _, a := range ab.shared {
			out = append(out, bufferedSidecar{kind: sidecarKindArtwork, relPath: a.file.relPath, size: a.file.size, mtimeNS: a.file.mtimeNS})
		}
	}
	hasStemSidecars := (mb != nil && len(mb.exact) > 0) || (ab != nil && len(ab.byTarget) > 0) || (sb != nil && len(sb.files) > 0)
	if !hasStemSidecars {
		return out
	}

	seenStems := make(map[string]struct{}, len(mediaChunk))
	var (
		stemBuf []byte
		subBuf  []sidecarFile
	)
	for _, m := range mediaChunk {
		stemBuf = lowerStemInto(m.RelPath, stemBuf)
		stem := string(stemBuf)
		if _, dup := seenStems[stem]; dup {
			continue
		}
		seenStems[stem] = struct{}{}
		if mb != nil && len(mb.exact) > 0 {
			if mb.indexed {
				exact := mb.exact
				for i := lowerBound(exact, func(e metaSidecarEntry) bool { return e.lowerStem < stem }); i < len(exact) && exact[i].lowerStem == stem; i++ {
					f := exact[i].file
					out = append(out, bufferedSidecar{kind: sidecarKindMetadata, relPath: f.relPath, size: f.size, mtimeNS: f.mtimeNS})
				}
			} else {
				for _, e := range mb.exact {
					if e.lowerStem == stem {
						out = append(out, bufferedSidecar{kind: sidecarKindMetadata, relPath: e.file.relPath, size: e.file.size, mtimeNS: e.file.mtimeNS})
					}
				}
			}
		}
		if ab != nil && len(ab.byTarget) > 0 {
			if ab.indexed {
				byTarget := ab.byTarget
				for i := lowerBound(byTarget, func(e artSidecarEntry) bool { return e.targetMediaStem < stem }); i < len(byTarget) && byTarget[i].targetMediaStem == stem; i++ {
					f := byTarget[i].file
					out = append(out, bufferedSidecar{kind: sidecarKindArtwork, relPath: f.relPath, size: f.size, mtimeNS: f.mtimeNS})
				}
			} else {
				for _, e := range ab.byTarget {
					if e.targetMediaStem == stem {
						out = append(out, bufferedSidecar{kind: sidecarKindArtwork, relPath: e.file.relPath, size: e.file.size, mtimeNS: e.file.mtimeNS})
					}
				}
			}
		}
		if sb != nil && len(sb.files) > 0 {
			subBuf = idx.collectMatchedSubtitles(dir, stemBuf, subBuf[:0])
			for _, f := range subBuf {
				out = append(out, bufferedSidecar{kind: sidecarKindSubtitle, relPath: f.relPath, size: f.size, mtimeNS: f.mtimeNS})
			}
		}
	}
	return out
}

func (idx *sidecarIndex) collectMatchedSubtitles(dir string, lowerMediaBytes []byte, dst []sidecarFile) []sidecarFile {
	b := idx.dirSubtitles[dir]
	if b == nil || len(b.files) == 0 {
		return dst
	}
	if b.indexed {
		files := b.files
		i := lowerBound(files, func(e subSidecarEntry) bool { return e.lowerStem < string(lowerMediaBytes) })
		for i < len(files) && files[i].lowerStem == string(lowerMediaBytes) {
			dst = append(dst, files[i].file)
			i++
		}
		if i < len(files) && compareStringBytesDot(files[i].lowerStem, lowerMediaBytes) < 0 {
			i += lowerBound(files[i:], func(e subSidecarEntry) bool { return compareStringBytesDot(e.lowerStem, lowerMediaBytes) < 0 })
		}
		for i < len(files) && hasPrefixDotBytes(files[i].lowerStem, lowerMediaBytes) {
			dst = append(dst, files[i].file)
			i++
		}
		return dst
	}
	for _, sub := range b.files {
		if sub.lowerStem == string(lowerMediaBytes) || hasPrefixDotBytes(sub.lowerStem, lowerMediaBytes) {
			dst = append(dst, sub.file)
		}
	}
	return dst
}

func betterRanked(cand, cur rankedSidecar, hasCur bool) bool {
	if !hasCur {
		return true
	}
	if cand.rank != cur.rank {
		return cand.rank < cur.rank
	}
	return cand.relPath < cur.relPath
}

// collectWinningMediaFiles finds only the highest-ranked metadata, poster, and
// backdrop candidate (matching the exact rank + relPath tie-break used by
// matchMediaSidecarsForDirStem) with zero heap allocations.
func (idx *sidecarIndex) collectWinningMediaFiles(dir string, lowerMediaBytes []byte, dst []sidecarFile) []sidecarFile {
	var (
		bestMeta, bestPost, bestBack rankedSidecar
		hasMeta, hasPost, hasBack    bool
	)
	considerMeta := func(f sidecarFile, rank int) {
		cand := rankedSidecar{relPath: f.relPath, rank: rank, size: f.size, mtimeNS: f.mtimeNS}
		if betterRanked(cand, bestMeta, hasMeta) {
			bestMeta = cand
			hasMeta = true
		}
	}
	considerArt := func(a artSidecarEntry) {
		cand := rankedSidecar{relPath: a.file.relPath, rank: a.rank, size: a.file.size, mtimeNS: a.file.mtimeNS}
		switch a.slot {
		case sidecar.SlotPoster:
			if betterRanked(cand, bestPost, hasPost) {
				bestPost = cand
				hasPost = true
			}
		case sidecar.SlotBackdrop:
			if betterRanked(cand, bestBack, hasBack) {
				bestBack = cand
				hasBack = true
			}
		}
	}

	if mb := idx.dirMetadata[dir]; mb != nil {
		for _, m := range mb.shared {
			rank := m.sharedRank
			if m.lowerStem == string(lowerMediaBytes) {
				rank = exactMetaRank(m.isGobyJSON)
			}
			considerMeta(m.file, rank)
		}
		if mb.indexed {
			exact := mb.exact
			for i := lowerBound(exact, func(e metaSidecarEntry) bool { return e.lowerStem < string(lowerMediaBytes) }); i < len(exact) && exact[i].lowerStem == string(lowerMediaBytes); i++ {
				considerMeta(exact[i].file, exactMetaRank(exact[i].isGobyJSON))
			}
		} else {
			for _, m := range mb.exact {
				if m.lowerStem == string(lowerMediaBytes) {
					considerMeta(m.file, exactMetaRank(m.isGobyJSON))
				}
			}
		}
	}
	if dir != "." && dir != "" {
		if pb := idx.dirMetadata[cleanDir(dir)]; pb != nil {
			for _, m := range pb.parentShared {
				considerMeta(m.file, m.parentRank)
			}
		}
	}
	if ab := idx.dirArtwork[dir]; ab != nil {
		for _, a := range ab.shared {
			considerArt(a)
		}
		if ab.indexed {
			byTarget := ab.byTarget
			for i := lowerBound(byTarget, func(e artSidecarEntry) bool { return e.targetMediaStem < string(lowerMediaBytes) }); i < len(byTarget) && byTarget[i].targetMediaStem == string(lowerMediaBytes); i++ {
				considerArt(byTarget[i])
			}
		} else {
			for _, a := range ab.byTarget {
				if a.targetMediaStem == string(lowerMediaBytes) {
					considerArt(a)
				}
			}
		}
	}

	if hasMeta {
		dst = append(dst, sidecarFile{relPath: bestMeta.relPath, size: bestMeta.size, mtimeNS: bestMeta.mtimeNS})
	}
	if hasPost {
		dst = append(dst, sidecarFile{relPath: bestPost.relPath, size: bestPost.size, mtimeNS: bestPost.mtimeNS})
	}
	if hasBack {
		dst = append(dst, sidecarFile{relPath: bestBack.relPath, size: bestBack.size, mtimeNS: bestBack.mtimeNS})
	}
	return dst
}

// combinedDigestMatches reports whether mediaRelPath's current deterministic
// sidecar digest equals expectedDigest without allocating result slices.
func (idx *sidecarIndex) combinedDigestMatches(mediaRelPath, expectedDigest string, sc *sidecarScratch) bool {
	if idx.isEmpty() {
		return expectedDigest == ""
	}
	dir := cleanDir(mediaRelPath)
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)

	sc.files = idx.collectWinningMediaFiles(dir, sc.stemBuf, sc.files[:0])
	hasMeta := sc.hashFilesToHex(dir, sc.files, &sc.metaHex)

	sc.files = idx.collectMatchedSubtitles(dir, sc.stemBuf, sc.files[:0])
	hasSub := sc.hashFilesToHex(dir, sc.files, &sc.subHex)

	combined := sc.formatCombinedBytes(hasMeta, hasSub)
	if len(combined) == 0 {
		return expectedDigest == ""
	}
	return expectedDigest == string(combined)
}

func (idx *sidecarIndex) matchSubtitlesForDirStem(
	dir string,
	lowerMediaBytes []byte,
	sc *sidecarScratch,
	stamps map[string]SidecarFileStamp,
) (paths []string, outStamps map[string]SidecarFileStamp, maxMtime int64, hasSub bool) {
	b := idx.dirSubtitles[dir]
	if b == nil || len(b.files) == 0 {
		return nil, stamps, 0, false
	}
	sc.files = idx.collectMatchedSubtitles(dir, lowerMediaBytes, sc.files[:0])
	if len(sc.files) == 0 {
		return nil, stamps, 0, false
	}
	paths = make([]string, len(sc.files))
	if stamps == nil {
		stamps = make(map[string]SidecarFileStamp, len(sc.files))
	}
	for i, f := range sc.files {
		paths[i] = f.relPath
		stamps[f.relPath] = SidecarFileStamp{Size: f.size, MtimeNS: f.mtimeNS}
		if f.mtimeNS > maxMtime {
			maxMtime = f.mtimeNS
		}
	}
	return paths, stamps, maxMtime, sc.hashFilesToHex(dir, sc.files, &sc.subHex)
}

func (idx *sidecarIndex) matchSubtitlesWithStamps(
	mediaRelPath string,
	sc *sidecarScratch,
) (paths []string, stamps map[string]SidecarFileStamp, maxMtime int64, digest string) {
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)
	var hasSub bool
	paths, stamps, maxMtime, hasSub = idx.matchSubtitlesForDirStem(cleanDir(mediaRelPath), sc.stemBuf, sc, nil)
	if hasSub {
		digest = string(sc.subHex[:])
	}
	return paths, stamps, maxMtime, digest
}

func (idx *sidecarIndex) matchSubtitles(mediaRelPath string) ([]string, int64, string) {
	paths, _, maxMtime, digest := idx.matchSubtitlesWithStamps(mediaRelPath, newSidecarScratch())
	return paths, maxMtime, digest
}

type rankedSidecar struct {
	relPath string
	rank    int
	size    int64
	mtimeNS int64
}

func sortRankedPaths(items []rankedSidecar, stamps map[string]SidecarFileStamp) ([]string, map[string]SidecarFileStamp, int64) {
	if len(items) == 0 {
		return nil, stamps, 0
	}
	if len(items) > 1 {
		slices.SortFunc(items, func(a, b rankedSidecar) int {
			return cmp.Or(cmp.Compare(a.rank, b.rank), strings.Compare(a.relPath, b.relPath))
		})
	}
	out := make([]string, len(items))
	if stamps == nil {
		stamps = make(map[string]SidecarFileStamp, len(items))
	}
	var maxMtime int64
	for i, it := range items {
		out[i] = it.relPath
		stamps[it.relPath] = SidecarFileStamp{Size: it.size, MtimeNS: it.mtimeNS}
		if it.mtimeNS > maxMtime {
			maxMtime = it.mtimeNS
		}
	}
	return out, stamps, maxMtime
}

func (sc *sidecarScratch) appendArt(a artSidecarEntry) {
	rs := rankedSidecar{relPath: a.file.relPath, rank: a.rank, size: a.file.size, mtimeNS: a.file.mtimeNS}
	if a.slot == sidecar.SlotPoster {
		sc.rankedPost = append(sc.rankedPost, rs)
	} else if a.slot == sidecar.SlotBackdrop {
		sc.rankedBack = append(sc.rankedBack, rs)
	}
}

func exactMetaRank(isGobyJSON bool) int {
	if isGobyJSON {
		return 1
	}
	return 10
}

func (idx *sidecarIndex) matchMediaSidecarsForDirStem(
	dir string,
	lowerMediaBytes []byte,
	sc *sidecarScratch,
	stamps map[string]SidecarFileStamp,
) (meta, posters, backdrops []string, outStamps map[string]SidecarFileStamp, maxMtime int64, hasMeta bool) {
	sc.rankedMeta = sc.rankedMeta[:0]
	if mb := idx.dirMetadata[dir]; mb != nil {
		for _, m := range mb.shared {
			rank := m.sharedRank
			if m.lowerStem == string(lowerMediaBytes) {
				rank = exactMetaRank(m.isGobyJSON)
			}
			sc.rankedMeta = append(sc.rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: rank, size: m.file.size, mtimeNS: m.file.mtimeNS})
		}
		if mb.indexed {
			exact := mb.exact
			for i := lowerBound(exact, func(e metaSidecarEntry) bool { return e.lowerStem < string(lowerMediaBytes) }); i < len(exact) && exact[i].lowerStem == string(lowerMediaBytes); i++ {
				m := exact[i]
				sc.rankedMeta = append(sc.rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: exactMetaRank(m.isGobyJSON), size: m.file.size, mtimeNS: m.file.mtimeNS})
			}
		} else {
			for _, m := range mb.exact {
				if m.lowerStem == string(lowerMediaBytes) {
					sc.rankedMeta = append(sc.rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: exactMetaRank(m.isGobyJSON), size: m.file.size, mtimeNS: m.file.mtimeNS})
				}
			}
		}
	}
	if dir != "." && dir != "" {
		if pb := idx.dirMetadata[cleanDir(dir)]; pb != nil {
			for _, m := range pb.parentShared {
				sc.rankedMeta = append(sc.rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: m.parentRank, size: m.file.size, mtimeNS: m.file.mtimeNS})
			}
		}
	}

	sc.rankedPost = sc.rankedPost[:0]
	sc.rankedBack = sc.rankedBack[:0]
	if ab := idx.dirArtwork[dir]; ab != nil {
		for _, a := range ab.shared {
			sc.appendArt(a)
		}
		if ab.indexed {
			byTarget := ab.byTarget
			for i := lowerBound(byTarget, func(e artSidecarEntry) bool { return e.targetMediaStem < string(lowerMediaBytes) }); i < len(byTarget) && byTarget[i].targetMediaStem == string(lowerMediaBytes); i++ {
				sc.appendArt(byTarget[i])
			}
		} else {
			for _, a := range ab.byTarget {
				if a.targetMediaStem == string(lowerMediaBytes) {
					sc.appendArt(a)
				}
			}
		}
	}

	if len(sc.rankedMeta) == 0 && len(sc.rankedPost) == 0 && len(sc.rankedBack) == 0 {
		return nil, nil, nil, stamps, 0, false
	}

	meta, stamps, _ = sortRankedPaths(sc.rankedMeta, stamps)
	posters, stamps, _ = sortRankedPaths(sc.rankedPost, stamps)
	backdrops, stamps, _ = sortRankedPaths(sc.rankedBack, stamps)

	// Hash only the winning candidate per slot (metadata[0], poster[0], backdrop[0])
	// so editing lower-priority fallbacks (e.g. parent tvshow.nfo when S01E01.nfo exists)
	// does not invalidate this item's sidecar_digest.
	sc.files = sc.files[:0]
	if len(sc.rankedMeta) > 0 {
		r := sc.rankedMeta[0]
		sc.files = append(sc.files, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
		maxMtime = max(maxMtime, r.mtimeNS)
	}
	if len(sc.rankedPost) > 0 {
		r := sc.rankedPost[0]
		sc.files = append(sc.files, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
		maxMtime = max(maxMtime, r.mtimeNS)
	}
	if len(sc.rankedBack) > 0 {
		r := sc.rankedBack[0]
		sc.files = append(sc.files, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
		maxMtime = max(maxMtime, r.mtimeNS)
	}
	return meta, posters, backdrops, stamps, maxMtime, sc.hashFilesToHex(dir, sc.files, &sc.metaHex)
}

func (idx *sidecarIndex) matchMediaSidecarsWithStamps(
	mediaRelPath string,
	sc *sidecarScratch,
) (meta, posters, backdrops []string, stamps map[string]SidecarFileStamp, maxMtime int64, digest string) {
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)
	var hasMeta bool
	meta, posters, backdrops, stamps, maxMtime, hasMeta = idx.matchMediaSidecarsForDirStem(cleanDir(mediaRelPath), sc.stemBuf, sc, nil)
	if hasMeta {
		digest = string(sc.metaHex[:])
	}
	return meta, posters, backdrops, stamps, maxMtime, digest
}

func (idx *sidecarIndex) matchMediaSidecars(mediaRelPath string) ([]string, []string, []string, int64, string) {
	meta, posters, backdrops, _, maxMtime, digest := idx.matchMediaSidecarsWithStamps(mediaRelPath, newSidecarScratch())
	return meta, posters, backdrops, maxMtime, digest
}

// matchAllForChanged resolves subtitles, metadata, artwork, scanner-observed file
// stamps, and the combined sidecar digest in one directory/stem pass.
func (idx *sidecarIndex) matchAllForChanged(
	mediaRelPath string,
	sc *sidecarScratch,
) (subs, meta, posters, backdrops []string, stamps map[string]SidecarFileStamp, combinedDigest string) {
	dir := cleanDir(mediaRelPath)
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)
	var hasSub, hasMeta bool
	subs, stamps, _, hasSub = idx.matchSubtitlesForDirStem(dir, sc.stemBuf, sc, nil)
	meta, posters, backdrops, stamps, _, hasMeta = idx.matchMediaSidecarsForDirStem(dir, sc.stemBuf, sc, stamps)
	if combined := sc.formatCombinedBytes(hasMeta, hasSub); len(combined) > 0 {
		combinedDigest = string(combined)
	}
	return subs, meta, posters, backdrops, stamps, combinedDigest
}

func pickSidecarStamps(all map[string]SidecarFileStamp, pathLists ...[]string) map[string]SidecarFileStamp {
	if len(all) == 0 {
		return nil
	}
	total := 0
	for _, list := range pathLists {
		total += len(list)
	}
	if total == 0 {
		return nil
	}
	var out map[string]SidecarFileStamp
	for _, list := range pathLists {
		for _, p := range list {
			if st, ok := all[p]; ok {
				if out == nil {
					out = make(map[string]SidecarFileStamp, total)
				}
				out[p] = st
			}
		}
	}
	return out
}

func formatCombinedSidecarDigest(metaDigest, subDigest string) string {
	if metaDigest == "" && subDigest == "" {
		return ""
	}
	return "m:" + metaDigest + "|s:" + subDigest
}

// SubtitleSidecarDigest returns just the subtitle component of a scan digest.
func SubtitleSidecarDigest(combined string) string {
	_, digest, _ := parseCombinedSidecarDigest(combined)
	return digest
}

func parseCombinedSidecarDigest(combined string) (metaDigest, subDigest string, hasDigest bool) {
	if combined == "" {
		return "", "", false
	}
	if !strings.HasPrefix(combined, "m:") {
		return combined, combined, true
	}
	mPart, sPart, ok := strings.Cut(strings.TrimPrefix(combined, "m:"), "|s:")
	if !ok {
		return combined, combined, true
	}
	return mPart, sPart, true
}

func episodeParentDirs(episodeRelPath string) (seriesDir string, seasonDir string, hasSeasonDir bool) {
	dir := cleanDir(normalizeRelPath(episodeRelPath))
	if dir == "." || dir == "" {
		return ".", "", false
	}
	if _, ok := seasonFromDirName(cleanBase(dir)); ok {
		return cleanDir(dir), dir, true
	}
	return dir, "", false
}

func appendSharedContainerArtwork(ab *artDirBucket, rankedPosters, rankedBackdrops *[]rankedSidecar) {
	if ab == nil {
		return
	}
	for _, a := range ab.shared {
		rs := rankedSidecar{relPath: a.file.relPath, rank: a.containerRank, size: a.file.size, mtimeNS: a.file.mtimeNS}
		switch a.slot {
		case sidecar.SlotPoster:
			*rankedPosters = append(*rankedPosters, rs)
		case sidecar.SlotBackdrop:
			*rankedBackdrops = append(*rankedBackdrops, rs)
		}
	}
}

func (idx *sidecarIndex) hasParentContainerSidecars(relPath string) bool {
	if idx.isEmpty() {
		return false
	}
	seriesDir, seasonDir, hasSeasonDir := episodeParentDirs(relPath)
	if idx.dirMetadata[seriesDir] != nil || idx.dirArtwork[seriesDir] != nil {
		return true
	}
	return hasSeasonDir && (idx.dirMetadata[seasonDir] != nil || idx.dirArtwork[seasonDir] != nil)
}

type containerSidecarMatch struct {
	meta      []string
	posters   []string
	backdrops []string
	stamps    map[string]SidecarFileStamp
	digest    string
}

func buildContainerSidecarMatch(baseDir string, rankedMeta, rankedPosters, rankedBackdrops []rankedSidecar) containerSidecarMatch {
	if len(rankedMeta) == 0 && len(rankedPosters) == 0 && len(rankedBackdrops) == 0 {
		return containerSidecarMatch{}
	}
	var out containerSidecarMatch
	out.meta, out.stamps, _ = sortRankedPaths(rankedMeta, nil)
	out.posters, out.stamps, _ = sortRankedPaths(rankedPosters, out.stamps)
	out.backdrops, out.stamps, _ = sortRankedPaths(rankedBackdrops, out.stamps)

	sc := newSidecarScratch()
	sc.files = sc.files[:0]
	if len(rankedMeta) > 0 {
		r := rankedMeta[0]
		sc.files = append(sc.files, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	if len(rankedPosters) > 0 {
		r := rankedPosters[0]
		sc.files = append(sc.files, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	if len(rankedBackdrops) > 0 {
		r := rankedBackdrops[0]
		sc.files = append(sc.files, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	if sc.hashFilesToHex(baseDir, sc.files, &sc.metaHex) {
		out.digest = string(sc.metaHex[:])
	}
	return out
}

func (idx *sidecarIndex) matchSeriesSidecarsWithDigest(episodeRelPath string) containerSidecarMatch {
	if idx.isEmpty() {
		return containerSidecarMatch{}
	}
	seriesDir, _, _ := episodeParentDirs(episodeRelPath)
	var rankedMeta, rankedPosters, rankedBackdrops []rankedSidecar
	if mb := idx.dirMetadata[seriesDir]; mb != nil {
		for _, m := range mb.shared {
			if m.lowerBase == "tvshow.nfo" {
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 10, size: m.file.size, mtimeNS: m.file.mtimeNS})
			}
		}
	}
	appendSharedContainerArtwork(idx.dirArtwork[seriesDir], &rankedPosters, &rankedBackdrops)
	return buildContainerSidecarMatch(seriesDir, rankedMeta, rankedPosters, rankedBackdrops)
}

func (idx *sidecarIndex) matchSeriesSidecars(episodeRelPath string) (meta, posters, backdrops []string) {
	m := idx.matchSeriesSidecarsWithDigest(episodeRelPath)
	return m.meta, m.posters, m.backdrops
}

func formatSeasonPosterTarget(seasonNum int) string {
	return sidecar.FormatSeasonPosterTarget(seasonNum)
}

func (idx *sidecarIndex) matchSeasonSidecarsWithDigest(episodeRelPath string, seasonNum int) containerSidecarMatch {
	if idx.isEmpty() {
		return containerSidecarMatch{}
	}
	seriesDir, seasonDir, hasSeasonDir := episodeParentDirs(episodeRelPath)
	var rankedMeta, rankedPosters, rankedBackdrops []rankedSidecar
	if hasSeasonDir {
		if mb := idx.dirMetadata[seasonDir]; mb != nil {
			for _, m := range mb.shared {
				if m.lowerBase == "season.nfo" {
					rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 10, size: m.file.size, mtimeNS: m.file.mtimeNS})
				}
			}
		}
		appendSharedContainerArtwork(idx.dirArtwork[seasonDir], &rankedPosters, &rankedBackdrops)
	}

	// Also match season-specific posters in the series root (e.g. season01-poster.jpg).
	wantTarget := formatSeasonPosterTarget(seasonNum)
	if ab := idx.dirArtwork[seriesDir]; ab != nil {
		addPoster := func(a artSidecarEntry) {
			if a.slot == sidecar.SlotPoster {
				rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.file.relPath, rank: 5 + a.extRank, size: a.file.size, mtimeNS: a.file.mtimeNS})
			}
		}
		if ab.indexed {
			byTarget := ab.byTarget
			for i := lowerBound(byTarget, func(e artSidecarEntry) bool { return e.targetMediaStem < wantTarget }); i < len(byTarget) && byTarget[i].targetMediaStem == wantTarget; i++ {
				addPoster(byTarget[i])
			}
		} else {
			for _, a := range ab.byTarget {
				if a.targetMediaStem == wantTarget {
					addPoster(a)
				}
			}
		}
	}

	baseDir := seriesDir
	if hasSeasonDir {
		baseDir = seasonDir
	}
	return buildContainerSidecarMatch(baseDir, rankedMeta, rankedPosters, rankedBackdrops)
}

func (idx *sidecarIndex) matchSeasonSidecars(episodeRelPath string, seasonNum int) (meta, posters, backdrops []string) {
	m := idx.matchSeasonSidecarsWithDigest(episodeRelPath, seasonNum)
	return m.meta, m.posters, m.backdrops
}
