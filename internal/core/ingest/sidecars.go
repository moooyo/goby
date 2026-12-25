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

func compareSidecarFile(a, b sidecarFile) int {
	return cmp.Or(strings.Compare(a.relPath, b.relPath), cmp.Compare(a.size, b.size), cmp.Compare(a.mtimeNS, b.mtimeNS))
}

func (sc *sidecarScratch) hashFilesToHex(files []sidecarFile, dst *[32]byte) bool {
	if len(files) == 0 {
		return false
	}
	if len(files) > 1 {
		sortSliceIfNeeded(files, compareSidecarFile)
	}
	sc.hasher.Reset()
	for _, f := range files {
		sc.hashBuf = append(sc.hashBuf[:0], f.relPath...)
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

func (idx *sidecarIndex) collectMatchedMediaFiles(dir string, lowerMediaBytes []byte, dst []sidecarFile) []sidecarFile {
	if mb := idx.dirMetadata[dir]; mb != nil {
		for _, m := range mb.shared {
			dst = append(dst, m.file)
		}
		if mb.indexed {
			exact := mb.exact
			for i := lowerBound(exact, func(e metaSidecarEntry) bool { return e.lowerStem < string(lowerMediaBytes) }); i < len(exact) && exact[i].lowerStem == string(lowerMediaBytes); i++ {
				dst = append(dst, exact[i].file)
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
		if pb := idx.dirMetadata[cleanDir(dir)]; pb != nil {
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
			byTarget := ab.byTarget
			for i := lowerBound(byTarget, func(e artSidecarEntry) bool { return e.targetMediaStem < string(lowerMediaBytes) }); i < len(byTarget) && byTarget[i].targetMediaStem == string(lowerMediaBytes); i++ {
				dst = append(dst, byTarget[i].file)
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
	dir := cleanDir(mediaRelPath)
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)

	sc.files = idx.collectMatchedMediaFiles(dir, sc.stemBuf, sc.files[:0])
	hasMeta := sc.hashFilesToHex(sc.files, &sc.metaHex)

	sc.files = idx.collectMatchedSubtitles(dir, sc.stemBuf, sc.files[:0])
	hasSub := sc.hashFilesToHex(sc.files, &sc.subHex)

	combined := sc.formatCombinedBytes(hasMeta, hasSub)
	if len(combined) == 0 {
		return expectedDigest == ""
	}
	return expectedDigest == string(combined)
}

func (idx *sidecarIndex) matchSubtitlesForDirStem(dir string, lowerMediaBytes []byte, sc *sidecarScratch) (paths []string, maxMtime int64, hasSub bool) {
	b := idx.dirSubtitles[dir]
	if b == nil || len(b.files) == 0 {
		return nil, 0, false
	}
	sc.files = idx.collectMatchedSubtitles(dir, lowerMediaBytes, sc.files[:0])
	if len(sc.files) == 0 {
		return nil, 0, false
	}
	paths = make([]string, len(sc.files))
	for i, f := range sc.files {
		paths[i] = f.relPath
		if f.mtimeNS > maxMtime {
			maxMtime = f.mtimeNS
		}
	}
	return paths, maxMtime, sc.hashFilesToHex(sc.files, &sc.subHex)
}

func (idx *sidecarIndex) matchSubtitlesWithScratch(mediaRelPath string, sc *sidecarScratch) (paths []string, maxMtime int64, digest string) {
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)
	var hasSub bool
	paths, maxMtime, hasSub = idx.matchSubtitlesForDirStem(cleanDir(mediaRelPath), sc.stemBuf, sc)
	if hasSub {
		digest = string(sc.subHex[:])
	}
	return paths, maxMtime, digest
}

func (idx *sidecarIndex) matchSubtitles(mediaRelPath string) ([]string, int64, string) {
	return idx.matchSubtitlesWithScratch(mediaRelPath, newSidecarScratch())
}

type rankedSidecar struct {
	relPath string
	rank    int
	size    int64
	mtimeNS int64
}

func sortRankedPaths(items []rankedSidecar) ([]string, int64) {
	if len(items) == 0 {
		return nil, 0
	}
	if len(items) > 1 {
		slices.SortFunc(items, func(a, b rankedSidecar) int {
			return cmp.Or(cmp.Compare(a.rank, b.rank), strings.Compare(a.relPath, b.relPath))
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

func (idx *sidecarIndex) matchMediaSidecarsForDirStem(dir string, lowerMediaBytes []byte, sc *sidecarScratch) (meta, posters, backdrops []string, maxMtime int64, hasMeta bool) {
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
		return nil, nil, nil, 0, false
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
	return meta, posters, backdrops, maxMtime, sc.hashFilesToHex(sc.files, &sc.metaHex)
}

func (idx *sidecarIndex) matchMediaSidecarsWithScratch(mediaRelPath string, sc *sidecarScratch) (meta, posters, backdrops []string, maxMtime int64, digest string) {
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)
	var hasMeta bool
	meta, posters, backdrops, maxMtime, hasMeta = idx.matchMediaSidecarsForDirStem(cleanDir(mediaRelPath), sc.stemBuf, sc)
	if hasMeta {
		digest = string(sc.metaHex[:])
	}
	return meta, posters, backdrops, maxMtime, digest
}

func (idx *sidecarIndex) matchMediaSidecars(mediaRelPath string) ([]string, []string, []string, int64, string) {
	return idx.matchMediaSidecarsWithScratch(mediaRelPath, newSidecarScratch())
}

// matchAllForChanged resolves subtitles, metadata, artwork, and the combined
// sidecar digest in one directory/stem pass without intermediate digest strings.
func (idx *sidecarIndex) matchAllForChanged(mediaRelPath string, sc *sidecarScratch) (subs, meta, posters, backdrops []string, combinedDigest string) {
	dir := cleanDir(mediaRelPath)
	sc.stemBuf = lowerStemInto(mediaRelPath, sc.stemBuf)
	var hasSub, hasMeta bool
	subs, _, hasSub = idx.matchSubtitlesForDirStem(dir, sc.stemBuf, sc)
	meta, posters, backdrops, _, hasMeta = idx.matchMediaSidecarsForDirStem(dir, sc.stemBuf, sc)
	if combined := sc.formatCombinedBytes(hasMeta, hasSub); len(combined) > 0 {
		combinedDigest = string(combined)
	}
	return subs, meta, posters, backdrops, combinedDigest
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
		rs := rankedSidecar{relPath: a.file.relPath, rank: a.containerRank, mtimeNS: a.file.mtimeNS}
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

func (idx *sidecarIndex) matchSeriesSidecars(episodeRelPath string) (meta, posters, backdrops []string) {
	if idx.isEmpty() {
		return nil, nil, nil
	}
	seriesDir, _, _ := episodeParentDirs(episodeRelPath)
	var rankedMeta, rankedPosters, rankedBackdrops []rankedSidecar
	if mb := idx.dirMetadata[seriesDir]; mb != nil {
		for _, m := range mb.shared {
			if m.lowerBase == "tvshow.nfo" {
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 10, mtimeNS: m.file.mtimeNS})
			}
		}
	}
	appendSharedContainerArtwork(idx.dirArtwork[seriesDir], &rankedPosters, &rankedBackdrops)
	meta, _ = sortRankedPaths(rankedMeta)
	posters, _ = sortRankedPaths(rankedPosters)
	backdrops, _ = sortRankedPaths(rankedBackdrops)
	return meta, posters, backdrops
}

func formatSeasonPosterTarget(seasonNum int) string {
	return sidecar.FormatSeasonPosterTarget(seasonNum)
}

func (idx *sidecarIndex) matchSeasonSidecars(episodeRelPath string, seasonNum int) (meta, posters, backdrops []string) {
	if idx.isEmpty() {
		return nil, nil, nil
	}
	seriesDir, seasonDir, hasSeasonDir := episodeParentDirs(episodeRelPath)
	var rankedMeta, rankedPosters, rankedBackdrops []rankedSidecar
	if hasSeasonDir {
		if mb := idx.dirMetadata[seasonDir]; mb != nil {
			for _, m := range mb.shared {
				if m.lowerBase == "season.nfo" {
					rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.file.relPath, rank: 10, mtimeNS: m.file.mtimeNS})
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
				rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.file.relPath, rank: 5 + a.extRank, mtimeNS: a.file.mtimeNS})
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

	meta, _ = sortRankedPaths(rankedMeta)
	posters, _ = sortRankedPaths(rankedPosters)
	backdrops, _ = sortRankedPaths(rankedBackdrops)
	return meta, posters, backdrops
}
