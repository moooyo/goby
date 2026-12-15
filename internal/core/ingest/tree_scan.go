package ingest

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	sidecarKindSubtitle uint8 = 1
	sidecarKindMetadata uint8 = 2
	sidecarKindArtwork  uint8 = 3

	missingMarkBatchSize   = 2048
	maxParentSidecarsCache = 4096
	maxActiveDirShared     = 256
)

var (
	parentSharedFilenames = []string{"tvshow.nfo"}
	seriesMetaFilenames   = []string{"tvshow.nfo"}
	seriesArtStems        = []string{"poster", "folder", "backdrop", "fanart"}
	artworkExts           = []string{".jpg", ".jpeg", ".png", ".webp"}
)

// dirLister is a legacy single-directory listing interface retained for test
// doubles alongside storage.DirReader.
type dirLister interface {
	ListDir(ctx context.Context, dir string) ([]storage.FileEntry, error)
}

type lruNode[K comparable, V any] struct {
	key        K
	val        V
	prev, next *lruNode[K, V]
}

// boundedLRU is a single-goroutine O(1) fixed-capacity LRU cache that evicts
// cold entries incrementally instead of cliff-clearing the entire map.
type boundedLRU[K comparable, V any] struct {
	cap   int
	items map[K]*lruNode[K, V]
	head  *lruNode[K, V] // MRU
	tail  *lruNode[K, V] // LRU
}

func newBoundedLRU[K comparable, V any](capacity int) *boundedLRU[K, V] {
	if capacity < 1 {
		capacity = 1
	}
	return &boundedLRU[K, V]{cap: capacity}
}

func (c *boundedLRU[K, V]) Len() int {
	if c == nil {
		return 0
	}
	return len(c.items)
}

func (c *boundedLRU[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil || c.items == nil {
		return zero, false
	}
	n, ok := c.items[key]
	if !ok {
		return zero, false
	}
	c.moveToFront(n)
	return n.val, true
}

func (c *boundedLRU[K, V]) Put(key K, val V) {
	if c == nil || c.cap <= 0 {
		return
	}
	if c.items == nil {
		c.items = make(map[K]*lruNode[K, V], min(c.cap, 64))
	}
	if n, ok := c.items[key]; ok {
		n.val = val
		c.moveToFront(n)
		return
	}
	if len(c.items) >= c.cap && c.tail != nil {
		evict := c.tail
		c.remove(evict)
		delete(c.items, evict.key)
		evict.key = key
		evict.val = val
		c.pushFront(evict)
		c.items[key] = evict
		return
	}
	n := &lruNode[K, V]{key: key, val: val}
	c.pushFront(n)
	c.items[key] = n
}

func (c *boundedLRU[K, V]) pushFront(n *lruNode[K, V]) {
	n.prev = nil
	n.next = c.head
	if c.head != nil {
		c.head.prev = n
	} else {
		c.tail = n
	}
	c.head = n
}

func (c *boundedLRU[K, V]) remove(n *lruNode[K, V]) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		c.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		c.tail = n.prev
	}
	n.prev = nil
	n.next = nil
}

func (c *boundedLRU[K, V]) moveToFront(n *lruNode[K, V]) {
	if c.head == n {
		return
	}
	c.remove(n)
	c.pushFront(n)
}

type bufferedSidecar struct {
	kind    uint8
	relPath string
	size    int64
	mtimeNS int64
}

type dirGroup struct {
	dir      string
	media    []storage.FileEntry
	sidecars []bufferedSidecar
	complete bool
}

func joinDirChild(dir, name string) string {
	if dir == "" || dir == "." {
		return name
	}
	return dir + "/" + name
}

func lowerStemOfRelPath(relPath string) string {
	base := cleanBase(relPath)
	ext := cleanExt(base)
	return strings.ToLower(base[:len(base)-len(ext)])
}

func isIndexedArtworkRelPath(relPath string) bool {
	stem := lowerStemOfRelPath(relPath)
	switch {
	case stem == "poster", stem == "folder", stem == "backdrop", stem == "fanart":
		return true
	case strings.HasSuffix(stem, "-poster"), strings.HasSuffix(stem, "-backdrop"), strings.HasSuffix(stem, "-fanart"):
		return true
	default:
		return false
	}
}

func isSharedContainerArtworkStem(stem string) bool {
	switch stem {
	case "poster", "folder", "backdrop", "fanart":
		return true
	}
	return strings.HasPrefix(stem, "season") && strings.HasSuffix(stem, "-poster")
}

func isParentInheritableSidecar(sc bufferedSidecar) bool {
	switch sc.kind {
	case sidecarKindMetadata:
		return equalFoldASCII(cleanBase(sc.relPath), "tvshow.nfo")
	case sidecarKindArtwork:
		return isSharedContainerArtworkStem(lowerStemOfRelPath(sc.relPath))
	default:
		return false
	}
}

func isDirSharedSidecar(sc bufferedSidecar) bool {
	switch sc.kind {
	case sidecarKindMetadata:
		return containsFoldASCII(cleanBase(sc.relPath), dirMetadataFilenames)
	case sidecarKindArtwork:
		return isSharedContainerArtworkStem(lowerStemOfRelPath(sc.relPath))
	default:
		return false
	}
}

func filterParentInheritableSidecars(sidecars []bufferedSidecar) []bufferedSidecar {
	var out []bufferedSidecar
	for _, sc := range sidecars {
		if isParentInheritableSidecar(sc) {
			out = append(out, sc)
		}
	}
	return out
}

func mergeBufferedSidecars(existing, added []bufferedSidecar) []bufferedSidecar {
	if len(added) == 0 {
		return existing
	}
	if len(existing) == 0 {
		return added
	}
	seen := make(map[string]struct{}, len(existing)+len(added))
	out := make([]bufferedSidecar, 0, len(existing)+len(added))
	for _, sc := range existing {
		seen[sc.relPath] = struct{}{}
		out = append(out, sc)
	}
	for _, sc := range added {
		if _, dup := seen[sc.relPath]; dup {
			continue
		}
		seen[sc.relPath] = struct{}{}
		out = append(out, sc)
	}
	return out
}

func isDescendantDir(dir, ancestor string) bool {
	if ancestor == "" || dir == ancestor {
		return false
	}
	if ancestor == "." {
		return dir != "."
	}
	return len(dir) > len(ancestor) && strings.HasPrefix(dir, ancestor) && dir[len(ancestor)] == '/'
}

func sidecarMatchesMediaStem(cls scanFileClass, relPath, mediaLowerStem string) bool {
	if mediaLowerStem == "" {
		return false
	}
	stem := lowerStemOfRelPath(relPath)
	switch cls {
	case scanFileSubtitle:
		return stem == mediaLowerStem ||
			(len(stem) > len(mediaLowerStem) && stem[len(mediaLowerStem)] == '.' && strings.HasPrefix(stem, mediaLowerStem))
	case scanFileMetadata:
		return stem == mediaLowerStem
	case scanFileArtwork:
		switch {
		case strings.HasSuffix(stem, "-poster"):
			return stem[:len(stem)-len("-poster")] == mediaLowerStem
		case strings.HasSuffix(stem, "-backdrop"):
			return stem[:len(stem)-len("-backdrop")] == mediaLowerStem
		case strings.HasSuffix(stem, "-fanart"):
			return stem[:len(stem)-len("-fanart")] == mediaLowerStem
		default:
			return false
		}
	default:
		return false
	}
}

func addBufferedSidecar(idx *sidecarIndex, seen map[string]struct{}, sc bufferedSidecar) {
	if seen != nil {
		if _, dup := seen[sc.relPath]; dup {
			return
		}
		seen[sc.relPath] = struct{}{}
	}
	switch sc.kind {
	case sidecarKindSubtitle:
		idx.addSubtitle(sc.relPath, sc.size, sc.mtimeNS)
	case sidecarKindMetadata:
		idx.addMetadata(sc.relPath, sc.size, sc.mtimeNS)
	case sidecarKindArtwork:
		idx.addArtwork(sc.relPath, sc.size, sc.mtimeNS)
	}
}

type stemBufferedSidecar struct {
	lowerStem string
	sc        bufferedSidecar
}

// preindexedDirSidecars partitions a large flat directory's sidecars once so
// chunking the directory into PartitionSize batches stays O(M log S + S log S)
// instead of passing all S sidecars into every chunk (O(M/P * S)).
type preindexedDirSidecars struct {
	shared      []bufferedSidecar
	exactByStem map[string][]bufferedSidecar
	sortedSubs  []stemBufferedSidecar
}

func newPreindexedDirSidecars(sidecars []bufferedSidecar) preindexedDirSidecars {
	var idx preindexedDirSidecars
	for _, sc := range sidecars {
		if sc.kind == sidecarKindSubtitle {
			idx.sortedSubs = append(idx.sortedSubs, stemBufferedSidecar{
				lowerStem: lowerStemOfRelPath(sc.relPath),
				sc:        sc,
			})
			continue
		}
		if isDirSharedSidecar(sc) {
			idx.shared = append(idx.shared, sc)
			continue
		}
		stem := lowerStemOfRelPath(sc.relPath)
		targetStem := stem
		if sc.kind == sidecarKindArtwork {
			switch {
			case strings.HasSuffix(stem, "-poster"):
				targetStem = stem[:len(stem)-len("-poster")]
			case strings.HasSuffix(stem, "-backdrop"):
				targetStem = stem[:len(stem)-len("-backdrop")]
			case strings.HasSuffix(stem, "-fanart"):
				targetStem = stem[:len(stem)-len("-fanart")]
			default:
				continue
			}
		}
		if idx.exactByStem == nil {
			idx.exactByStem = make(map[string][]bufferedSidecar, 16)
		}
		idx.exactByStem[targetStem] = append(idx.exactByStem[targetStem], sc)
	}
	if len(idx.sortedSubs) > 1 {
		slices.SortFunc(idx.sortedSubs, func(a, b stemBufferedSidecar) int {
			return strings.Compare(a.lowerStem, b.lowerStem)
		})
	}
	return idx
}

func (idx *preindexedDirSidecars) forMediaChunk(mediaChunk []storage.FileEntry) []bufferedSidecar {
	out := make([]bufferedSidecar, len(idx.shared), len(idx.shared)+len(mediaChunk))
	copy(out, idx.shared)
	if len(idx.exactByStem) == 0 && len(idx.sortedSubs) == 0 {
		return out
	}
	seenStems := make(map[string]struct{}, len(mediaChunk))
	for _, m := range mediaChunk {
		stem := lowerStemOfRelPath(m.RelPath)
		if _, dup := seenStems[stem]; dup {
			continue
		}
		seenStems[stem] = struct{}{}
		if matched := idx.exactByStem[stem]; len(matched) > 0 {
			out = append(out, matched...)
		}
		if len(idx.sortedSubs) > 0 {
			subs := idx.sortedSubs
			i, _ := slices.BinarySearchFunc(subs, stem, func(e stemBufferedSidecar, target string) int {
				return strings.Compare(e.lowerStem, target)
			})
			for i < len(subs) && subs[i].lowerStem == stem {
				out = append(out, subs[i].sc)
				i++
			}
			dotPrefix := stem + "."
			if i < len(subs) && subs[i].lowerStem < dotPrefix {
				j, _ := slices.BinarySearchFunc(subs[i:], dotPrefix, func(e stemBufferedSidecar, target string) int {
					return strings.Compare(e.lowerStem, target)
				})
				i += j
			}
			for i < len(subs) && strings.HasPrefix(subs[i].lowerStem, dotPrefix) {
				out = append(out, subs[i].sc)
				i++
			}
		}
	}
	return out
}

// treeScanState coordinates directory-grouped storage traversal, bounded batch
// reconciliation against PostgreSQL, and compact seen-ID bitmap tracking for
// order-independent absence detection at clean full-scan EOF.
type treeScanState struct {
	scanner           *Scanner
	target            LibraryTarget
	cleanPrefix       string
	libraryWasEmpty   bool
	libraryTrulyEmpty bool
	canMarkMissing    bool
	tracksJobs      bool
	relocRepo       RelocationRepository
	scopedRepo      ScopedAssetRepository
	stats           *ScanStats
	touchedItemIDs  *touchedItemSet
	seenIDs         *seenIDSet
	relocatedOld    map[string]struct{}
	enqueuedParents map[string]struct{}

	pendingByDir    map[string]*dirGroup
	pendingOrder    []*dirGroup
	pendingMedia    int
	prevDir         string
	prevDirMaxRel   string
	lastMediaDir    string
	lastMediaStem   string
	activeDirShared []bufferedSidecar

	parentSidecarCacheCap int
	completeDirSidecars   *boundedLRU[string, []bufferedSidecar]
	parentSharedCache     *boundedLRU[string, []bufferedSidecar]
	seriesSharedCache     *boundedLRU[string, []bufferedSidecar]
	seasonPosterCache     *boundedLRU[string, map[int][]bufferedSidecar]
}

func (st *treeScanState) sidecarCacheCap() int {
	if st.parentSidecarCacheCap > 0 {
		return st.parentSidecarCacheCap
	}
	return maxParentSidecarsCache
}

func (st *treeScanState) recordCompleteDirSidecars(dir string, inheritable []bufferedSidecar) {
	if dir == "" {
		return
	}
	if st.completeDirSidecars == nil {
		st.completeDirSidecars = newBoundedLRU[string, []bufferedSidecar](st.sidecarCacheCap())
	}
	if prev, ok := st.completeDirSidecars.Get(dir); ok && len(prev) > 0 {
		inheritable = mergeBufferedSidecars(prev, inheritable)
	}
	st.completeDirSidecars.Put(dir, inheritable)
}

func (st *treeScanState) statSidecarIfPresent(ctx context.Context, relPath string, kind uint8) (bufferedSidecar, bool, error) {
	entry, err := st.target.Backend.Stat(ctx, relPath)
	if err != nil {
		if isStorageNotFound(err) {
			return bufferedSidecar{}, false, nil
		}
		return bufferedSidecar{}, false, err
	}
	if entry.IsDir {
		return bufferedSidecar{}, false, nil
	}
	return bufferedSidecar{
		kind:    kind,
		relPath: normalizeRelPath(relPath),
		size:    entry.Size,
		mtimeNS: entry.MtimeNS,
	}, true, nil
}

func (st *treeScanState) tryListParentDir(ctx context.Context, parentDir string) ([]bufferedSidecar, bool, error) {
	listPath := parentDir
	if listPath == "." {
		listPath = ""
	}
	var (
		entries []storage.FileEntry
		err     error
	)
	switch b := st.target.Backend.(type) {
	case storage.DirReader:
		entries, err = b.ReadDir(ctx, listPath)
	case dirLister:
		entries, err = b.ListDir(ctx, listPath)
	default:
		return nil, false, nil
	}
	if err != nil {
		if isContextError(err) {
			return nil, false, err
		}
		if isStorageNotFound(err) {
			st.recordCompleteDirSidecars(parentDir, nil)
			return nil, true, nil
		}
		// Fall back to targeted Stat probes if directory listing fails.
		return nil, false, nil
	}

	var sidecars []bufferedSidecar
	for _, entry := range entries {
		if entry.IsDir {
			continue
		}
		rel := normalizeRelPath(entry.RelPath)
		if rel == "" {
			continue
		}
		if cleanDir(rel) == "." && parentDir != "." {
			rel = joinDirChild(parentDir, rel)
		}
		if cleanDir(rel) != parentDir {
			continue
		}
		var kind uint8
		switch classifyCleanPath(rel) {
		case scanFileMetadata:
			kind = sidecarKindMetadata
		case scanFileArtwork:
			kind = sidecarKindArtwork
		default:
			continue
		}
		sc := bufferedSidecar{
			kind:    kind,
			relPath: rel,
			size:    entry.Size,
			mtimeNS: entry.MtimeNS,
		}
		if isParentInheritableSidecar(sc) {
			sidecars = append(sidecars, sc)
		}
	}
	st.recordCompleteDirSidecars(parentDir, sidecars)
	return sidecars, true, nil
}

func (st *treeScanState) prefetchParentShared(ctx context.Context, parentDir string) ([]bufferedSidecar, error) {
	if cached, ok := st.parentSharedCache.Get(parentDir); ok {
		return cached, nil
	}
	var found []bufferedSidecar
	for _, name := range parentSharedFilenames {
		sc, ok, err := st.statSidecarIfPresent(ctx, joinDirChild(parentDir, name), sidecarKindMetadata)
		if err != nil {
			return nil, err
		}
		if ok {
			found = append(found, sc)
		}
	}
	if st.parentSharedCache == nil {
		st.parentSharedCache = newBoundedLRU[string, []bufferedSidecar](st.sidecarCacheCap())
	}
	st.parentSharedCache.Put(parentDir, found)
	return found, nil
}

func (st *treeScanState) prefetchSeriesShared(ctx context.Context, seriesDir string) ([]bufferedSidecar, error) {
	if cached, ok := st.seriesSharedCache.Get(seriesDir); ok {
		return cached, nil
	}
	var found []bufferedSidecar
	if cachedParent, ok := st.parentSharedCache.Get(seriesDir); ok {
		found = append(found, cachedParent...)
	} else {
		var metaFound []bufferedSidecar
		for _, name := range seriesMetaFilenames {
			sc, ok, err := st.statSidecarIfPresent(ctx, joinDirChild(seriesDir, name), sidecarKindMetadata)
			if err != nil {
				return nil, err
			}
			if ok {
				metaFound = append(metaFound, sc)
			}
		}
		if st.parentSharedCache == nil {
			st.parentSharedCache = newBoundedLRU[string, []bufferedSidecar](st.sidecarCacheCap())
		}
		st.parentSharedCache.Put(seriesDir, metaFound)
		found = append(found, metaFound...)
	}
	for _, stem := range seriesArtStems {
		for _, ext := range artworkExts {
			sc, ok, err := st.statSidecarIfPresent(ctx, joinDirChild(seriesDir, stem+ext), sidecarKindArtwork)
			if err != nil {
				return nil, err
			}
			if ok {
				found = append(found, sc)
			}
		}
	}
	if st.seriesSharedCache == nil {
		st.seriesSharedCache = newBoundedLRU[string, []bufferedSidecar](st.sidecarCacheCap())
	}
	st.seriesSharedCache.Put(seriesDir, found)
	return found, nil
}

func (st *treeScanState) prefetchSeasonPosters(ctx context.Context, seriesDir string, seasonNum int) ([]bufferedSidecar, error) {
	if bySeason, ok := st.seasonPosterCache.Get(seriesDir); ok && bySeason != nil {
		if cached, hasSeason := bySeason[seasonNum]; hasSeason {
			return cached, nil
		}
	}
	target := formatSeasonPosterTarget(seasonNum) + "-poster"
	var found []bufferedSidecar
	for _, ext := range artworkExts {
		sc, ok, err := st.statSidecarIfPresent(ctx, joinDirChild(seriesDir, target+ext), sidecarKindArtwork)
		if err != nil {
			return nil, err
		}
		if ok {
			found = append(found, sc)
		}
	}
	if st.seasonPosterCache == nil {
		st.seasonPosterCache = newBoundedLRU[string, map[int][]bufferedSidecar](st.sidecarCacheCap())
	}
	bySeason, _ := st.seasonPosterCache.Get(seriesDir)
	if bySeason == nil {
		bySeason = make(map[int][]bufferedSidecar, 4)
	}
	bySeason[seasonNum] = found
	st.seasonPosterCache.Put(seriesDir, bySeason)
	return found, nil
}

func (st *treeScanState) buildBatchSidecars(
	ctx context.Context,
	dirs []*dirGroup,
	dirHasChanged []bool,
	totalMedia int,
) (*sidecarIndex, error) {
	partSidecars := newSidecarIndex()
	var seenInBatch map[string]struct{}
	for _, d := range dirs {
		for _, sc := range d.sidecars {
			addBufferedSidecar(partSidecars, nil, sc)
			if !d.complete {
				if seenInBatch == nil {
					seenInBatch = make(map[string]struct{}, 8)
				}
				seenInBatch[sc.relPath] = struct{}{}
			}
		}
	}
	if totalMedia == 0 {
		return partSidecars, nil
	}

	readyComplete := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		if d.complete {
			readyComplete[d.dir] = true
		}
	}

	// Ensure shared sidecars from a parent directory not already complete in this
	// batch (e.g. show root tvshow.nfo/poster.jpg/seasonXX-poster.jpg for a Season XX
	// child directory) are visible regardless of directory walk order.
	var seenParentSidecars map[string]struct{}
	addParentSC := func(sc bufferedSidecar) {
		if seenInBatch != nil {
			if _, already := seenInBatch[sc.relPath]; already {
				return
			}
		}
		if seenParentSidecars == nil {
			seenParentSidecars = make(map[string]struct{}, 8)
		}
		addBufferedSidecar(partSidecars, seenParentSidecars, sc)
	}

	for i, d := range dirs {
		if len(d.media) == 0 || d.dir == "." {
			continue
		}
		// Single-file prefix scans intentionally skip sibling/parent sidecar discovery.
		if st.cleanPrefix != "" && len(d.media) == 1 && d.media[0].RelPath == st.cleanPrefix {
			continue
		}
		parentDir := cleanDir(d.dir)
		if readyComplete[parentDir] {
			continue
		}
		if cachedParent, hasCompleteParent := st.completeDirSidecars.Get(parentDir); hasCompleteParent {
			for _, sc := range cachedParent {
				addParentSC(sc)
			}
			continue
		}

		// When the backend supports single-directory listing (ReadDir / ListDir),
		// populate completeDirSidecars[parentDir] in 1 I/O instead of up to 21 Stat calls.
		if listedParent, listed, err := st.tryListParentDir(ctx, parentDir); err != nil {
			return nil, err
		} else if listed {
			for _, sc := range listedParent {
				addParentSC(sc)
			}
			continue
		}

		seasonNum, isSeason := seasonFromDirName(cleanBase(d.dir))
		// Series and season artwork in the parent directory are only read when
		// enqueueing Series/Season MetadataImport jobs for changed episodes.
		needSeriesArt := st.scanner.queue != nil && i < len(dirHasChanged) && dirHasChanged[i]
		if isSeason && parentDir != "." && needSeriesArt {
			seriesSCs, err := st.prefetchSeriesShared(ctx, parentDir)
			if err != nil {
				return nil, err
			}
			for _, sc := range seriesSCs {
				addParentSC(sc)
			}
			seasonSCs, err := st.prefetchSeasonPosters(ctx, parentDir, seasonNum)
			if err != nil {
				return nil, err
			}
			for _, sc := range seasonSCs {
				addParentSC(sc)
			}
		} else {
			parentSCs, err := st.prefetchParentShared(ctx, parentDir)
			if err != nil {
				return nil, err
			}
			for _, sc := range parentSCs {
				addParentSC(sc)
			}
		}
	}

	partSidecars.finalize()
	return partSidecars, nil
}

func (st *treeScanState) flushPending(ctx context.Context) error {
	if len(st.pendingOrder) == 0 {
		return nil
	}

	dirs := st.pendingOrder
	totalMedia := st.pendingMedia
	st.pendingOrder = nil
	st.pendingByDir = nil
	st.pendingMedia = 0

	if totalMedia == 0 {
		return nil
	}

	if len(st.enqueuedParents) > maxEnqueuedParentsCache {
		clear(st.enqueuedParents)
	}

	var existingByPath map[string]ExistingAsset
	if !st.libraryWasEmpty {
		var err error
		existingByPath, err = st.scanner.loadExistingForDirs(ctx, st.target.LibraryID, st.cleanPrefix, dirs, totalMedia)
		if err != nil {
			return fmt.Errorf("ingest: load existing assets for library %d: %w", st.target.LibraryID, err)
		}
	}

	var (
		changedTasks []probeTask
		unchanged    []ExistingAsset
	)
	dirHasChanged := make([]bool, len(dirs))
	for di, d := range dirs {
		for _, entry := range d.media {
			rel := entry.RelPath
			prev, found := existingByPath[rel]
			if found && isUnchangedMedia(prev, entry, st.scanner.cfg.MtimeTolerance) {
				st.seenIDs.Add(prev.AssetID)
				needsJobRecovery := st.scanner.queue != nil && st.tracksJobs && prev.JobsRevision < prev.MediaRevision
				if !needsJobRecovery {
					st.stats.UnchangedSkipped++
					if st.scanner.queue != nil {
						unchanged = append(unchanged, prev)
					}
					continue
				}
				nextRev := max(prev.MediaRevision+1, int32(1))
				changedTasks = append(changedTasks, probeTask{
					entry:        entry,
					relPath:      rel,
					nextRevision: nextRev,
					fingerprint:  prev.Fingerprint,
					existsAtPath: true,
					existing:     prev,
				})
				dirHasChanged[di] = true
				continue
			}

			nextRev := int32(1)
			if found && prev.MediaRevision >= 1 {
				nextRev = prev.MediaRevision + 1
			}
			changedTasks = append(changedTasks, probeTask{
				entry:        entry,
				relPath:      rel,
				nextRevision: nextRev,
				existsAtPath: found,
				existing:     prev,
			})
			dirHasChanged[di] = true
		}
	}

	if len(changedTasks) == 0 && len(unchanged) == 0 {
		st.stats.Partitions++
		return nil
	}

	partSidecars, err := st.buildBatchSidecars(ctx, dirs, dirHasChanged, totalMedia)
	if err != nil {
		return err
	}

	if err := st.scanner.reconcileBatch(ctx, reconcilePlan{
		target:            st.target,
		cleanPrefix:       st.cleanPrefix,
		libraryWasEmpty:   st.libraryWasEmpty,
		libraryTrulyEmpty: st.libraryTrulyEmpty,
		relocRepo:         st.relocRepo,
		scopedRepo:      st.scopedRepo,
		changedTasks:    changedTasks,
		unchanged:       unchanged,
		sidecars:        partSidecars,
		enqueuedParents: st.enqueuedParents,
		relocatedOld:    st.relocatedOld,
		seenIDs:         st.seenIDs,
		stats:           st.stats,
		touchedItemIDs:  st.touchedItemIDs,
	}); err != nil {
		return err
	}

	st.stats.Partitions++
	return nil
}

func (st *treeScanState) addDirEntries(ctx context.Context, rawDir string, entries []storage.FileEntry) error {
	normDir := normalizeRelPath(rawDir)
	if normDir == "" {
		normDir = "."
	}

	var (
		dirSidecars []bufferedSidecar
		mediaCount  int
	)
	for _, entry := range entries {
		if entry.IsDir {
			continue
		}
		st.stats.FilesVisited++
		rel := normalizeRelPath(entry.RelPath)
		if rel == "" {
			continue
		}
		switch classifyCleanPath(rel) {
		case scanFileMedia:
			mediaCount++
		case scanFileSubtitle:
			dirSidecars = append(dirSidecars, bufferedSidecar{
				kind: sidecarKindSubtitle, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
			})
		case scanFileMetadata:
			dirSidecars = append(dirSidecars, bufferedSidecar{
				kind: sidecarKindMetadata, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
			})
		case scanFileArtwork:
			if isIndexedArtworkRelPath(rel) {
				dirSidecars = append(dirSidecars, bufferedSidecar{
					kind: sidecarKindArtwork, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
				})
			}
		}
	}

	// Always record complete directory sidecars (even empty) so child directories
	// never issue redundant parent Stat probes for directories already traversed.
	st.recordCompleteDirSidecars(normDir, filterParentInheritableSidecars(dirSidecars))

	if mediaCount == 0 {
		return nil
	}

	partSize := st.scanner.cfg.PartitionSize
	if st.pendingMedia > 0 && st.pendingMedia+mediaCount > partSize {
		if err := st.flushPending(ctx); err != nil {
			return err
		}
	}

	var (
		preindexed     preindexedDirSidecars
		usePreindexed  = mediaCount > partSize && len(dirSidecars) > 0
	)
	if usePreindexed {
		preindexed = newPreindexedDirSidecars(dirSidecars)
	}

	enqueueChunk := func(mediaChunk []storage.FileEntry) error {
		if len(mediaChunk) == 0 {
			return nil
		}
		chunkSidecars := dirSidecars
		if usePreindexed {
			chunkSidecars = preindexed.forMediaChunk(mediaChunk)
		}
		if st.pendingByDir == nil {
			st.pendingByDir = make(map[string]*dirGroup, 16)
		}
		if existing := st.pendingByDir[normDir]; existing != nil {
			existing.media = append(existing.media, mediaChunk...)
			existing.sidecars = mergeBufferedSidecars(existing.sidecars, chunkSidecars)
			existing.complete = true
		} else {
			dg := &dirGroup{
				dir:      normDir,
				media:    mediaChunk,
				sidecars: chunkSidecars,
				complete: true,
			}
			st.pendingByDir[normDir] = dg
			st.pendingOrder = append(st.pendingOrder, dg)
		}
		st.pendingMedia += len(mediaChunk)
		if st.pendingMedia >= partSize || len(st.pendingOrder) >= partSize {
			return st.flushPending(ctx)
		}
		return nil
	}

	remaining := mediaCount
	chunk := make([]storage.FileEntry, 0, min(remaining, partSize))
	for _, entry := range entries {
		if entry.IsDir {
			continue
		}
		rel := normalizeRelPath(entry.RelPath)
		if rel == "" || classifyCleanPath(rel) != scanFileMedia {
			continue
		}
		entry.RelPath = rel
		chunk = append(chunk, entry)
		remaining--
		if len(chunk) >= partSize {
			if err := enqueueChunk(chunk); err != nil {
				return err
			}
			if remaining > 0 {
				chunk = make([]storage.FileEntry, 0, min(remaining, partSize))
			} else {
				chunk = nil
			}
		}
	}
	if len(chunk) > 0 {
		return enqueueChunk(chunk)
	}
	return nil
}

func (st *treeScanState) completeStreamDir(dir string) {
	if dir == "" {
		return
	}
	var inheritable []bufferedSidecar
	if dg := st.pendingByDir[dir]; dg != nil {
		dg.complete = true
		inheritable = filterParentInheritableSidecars(dg.sidecars)
	}
	if len(st.activeDirShared) > 0 && dir == st.prevDir {
		inheritable = mergeBufferedSidecars(inheritable, filterParentInheritableSidecars(st.activeDirShared))
	}
	st.recordCompleteDirSidecars(dir, inheritable)
}

func (st *treeScanState) finishStreamDirs() {
	for _, dg := range st.pendingOrder {
		dg.complete = true
	}
	if st.prevDir != "" {
		st.completeStreamDir(st.prevDir)
		st.prevDir = ""
		st.prevDirMaxRel = ""
	}
	st.activeDirShared = nil
	st.lastMediaDir = ""
	st.lastMediaStem = ""
}

func (st *treeScanState) addStreamEntry(ctx context.Context, entry storage.FileEntry) error {
	if entry.IsDir {
		return nil
	}
	st.stats.FilesVisited++
	rel := normalizeRelPath(entry.RelPath)
	if rel == "" {
		return nil
	}
	entry.RelPath = rel

	dir := cleanDir(rel)
	partSize := st.scanner.cfg.PartitionSize
	if st.prevDir != "" && dir != st.prevDir {
		// In an ascending UTF-8 lexical stream, entering a descendant directory
		// (e.g. "Show" -> "Show/Season 01") can occur before trailing direct files
		// of the parent (like "Show/poster.jpg" or "Show/tvshow.nfo"). Only mark
		// prevDir complete when leaving its subtree or when the stream is not ascending.
		if !isDescendantDir(dir, st.prevDir) || st.prevDirMaxRel > rel {
			st.completeStreamDir(st.prevDir)
		}
		st.activeDirShared = nil
		st.lastMediaDir = ""
		st.lastMediaStem = ""
		st.prevDirMaxRel = ""
		if st.pendingMedia >= partSize || len(st.pendingOrder) >= partSize {
			if err := st.flushPending(ctx); err != nil {
				return err
			}
		}
	}
	st.prevDir = dir
	if rel > st.prevDirMaxRel {
		st.prevDirMaxRel = rel
	}

	cls := classifyCleanPath(rel)
	if cls == scanFileNone {
		return nil
	}
	if cls == scanFileArtwork && !isIndexedArtworkRelPath(rel) {
		return nil
	}

	// Bound memory on huge flat directories by flushing mid-directory once
	// pendingMedia reaches PartitionSize. Any consecutive media or sidecar entries
	// sharing lastMediaStem (e.g. Film.mkv + Film.mp4 + Film.nfo + Film.srt) are
	// absorbed into the current batch before flushing so sibling formats and
	// trailing sidecars are never split apart.
	if st.pendingMedia >= partSize {
		sameStem := st.lastMediaDir == dir && st.lastMediaStem != "" &&
			((cls == scanFileMedia && lowerStemOfRelPath(rel) == st.lastMediaStem) ||
				(cls != scanFileMedia && sidecarMatchesMediaStem(cls, rel, st.lastMediaStem)))
		if !sameStem {
			if err := st.flushPending(ctx); err != nil {
				return err
			}
			st.lastMediaDir = ""
			st.lastMediaStem = ""
		}
	}

	if st.pendingByDir == nil {
		st.pendingByDir = make(map[string]*dirGroup, 16)
	}
	dg := st.pendingByDir[dir]
	if dg == nil {
		dg = &dirGroup{dir: dir}
		if len(st.activeDirShared) > 0 {
			dg.sidecars = append(dg.sidecars, st.activeDirShared...)
		}
		st.pendingByDir[dir] = dg
		st.pendingOrder = append(st.pendingOrder, dg)
	}

	switch cls {
	case scanFileMedia:
		dg.media = append(dg.media, entry)
		st.pendingMedia++
		st.lastMediaDir = dir
		st.lastMediaStem = lowerStemOfRelPath(rel)
	case scanFileSubtitle:
		dg.sidecars = append(dg.sidecars, bufferedSidecar{
			kind: sidecarKindSubtitle, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
		})
	case scanFileMetadata:
		sc := bufferedSidecar{
			kind: sidecarKindMetadata, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
		}
		dg.sidecars = append(dg.sidecars, sc)
		if isDirSharedSidecar(sc) && len(st.activeDirShared) < maxActiveDirShared {
			st.activeDirShared = append(st.activeDirShared, sc)
		}
	case scanFileArtwork:
		sc := bufferedSidecar{
			kind: sidecarKindArtwork, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
		}
		dg.sidecars = append(dg.sidecars, sc)
		if isDirSharedSidecar(sc) && len(st.activeDirShared) < maxActiveDirShared {
			st.activeDirShared = append(st.activeDirShared, sc)
		}
	}
	return nil
}

func (s *Scanner) walkStorage(ctx context.Context, target LibraryTarget, st *treeScanState) error {
	if dsw, ok := target.Backend.(storage.DirStreamWalker); ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		walkOpts := storage.WalkOptions{
			NameFilter: isRelevantScanFilename,
			Workers:    s.cfg.WalkWorkers,
		}
		if err := dsw.WalkDirs(ctx, target.Prefix, walkOpts, func(dir string, entries []storage.FileEntry) error {
			return st.addDirEntries(ctx, dir, entries)
		}); err != nil {
			if isContextError(err) {
				return err
			}
			return fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
		}
		return nil
	}

	visitEntry := func(entry storage.FileEntry) error {
		return st.addStreamEntry(ctx, entry)
	}

	if fsw, ok := target.Backend.(storage.FilteredStreamWalker); ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		walkOpts := storage.WalkOptions{
			NameFilter: isRelevantScanFilename,
			Workers:    s.cfg.WalkWorkers,
		}
		if err := fsw.WalkStreamFiltered(ctx, target.Prefix, walkOpts, visitEntry); err != nil {
			if isContextError(err) {
				return err
			}
			return fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
		}
		return nil
	}

	if sw, ok := target.Backend.(storage.StreamWalker); ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sw.WalkStream(ctx, target.Prefix, visitEntry); err != nil {
			if isContextError(err) {
				return err
			}
			return fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
		}
		return nil
	}

	walkCursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := target.Backend.Walk(ctx, target.Prefix, walkCursor, s.cfg.WalkPageSize)
		if err != nil {
			return fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
		}
		for _, entry := range page.Entries {
			if err := visitEntry(entry); err != nil {
				return err
			}
		}
		if page.Done || page.NextCursor == "" {
			return nil
		}
		if page.NextCursor <= walkCursor {
			return fmt.Errorf("ingest: non-advancing walk cursor %q after %q", page.NextCursor, walkCursor)
		}
		walkCursor = page.NextCursor
	}
}

func (s *Scanner) loadExistingForDirs(
	ctx context.Context,
	libraryID int64,
	cleanPrefix string,
	dirs []*dirGroup,
	totalMedia int,
) (map[string]ExistingAsset, error) {
	if totalMedia == 0 {
		return nil, nil
	}

	// Single-file prefix fast path uses a single keyset probe on LoadExistingAssetsPage.
	if cleanPrefix != "" && totalMedia == 1 && len(dirs) == 1 && len(dirs[0].media) == 1 && dirs[0].media[0].RelPath == cleanPrefix {
		prev, ok, err := s.loadSingleExistingAsset(ctx, libraryID, cleanPrefix)
		if err != nil || !ok {
			return nil, err
		}
		return map[string]ExistingAsset{prev.RelPath: prev}, nil
	}

	if batchRepo, ok := s.repo.(BatchPathAssetRepository); ok {
		paths := make([]string, 0, totalMedia)
		for _, d := range dirs {
			for _, m := range d.media {
				paths = append(paths, m.RelPath)
			}
		}
		return batchRepo.LoadExistingAssetsByPaths(ctx, libraryID, paths)
	}

	// Fallback for repositories implementing only PagedAssetRepository.
	out := make(map[string]ExistingAsset, totalMedia)
	for _, d := range dirs {
		if len(d.media) == 0 {
			continue
		}
		if d.dir == "." {
			for _, m := range d.media {
				prev, ok, err := s.loadSingleExistingAsset(ctx, libraryID, m.RelPath)
				if err != nil {
					return nil, err
				}
				if ok {
					out[prev.RelPath] = prev
				}
			}
			continue
		}
		want := make(map[string]struct{}, len(d.media))
		for _, m := range d.media {
			want[m.RelPath] = struct{}{}
		}
		after := ""
		for {
			page, err := s.repo.LoadExistingAssetsPage(ctx, libraryID, d.dir, after, s.cfg.DBPageSize)
			if err != nil {
				return nil, err
			}
			for _, row := range page.Assets {
				if _, ok := want[row.RelPath]; ok {
					out[row.RelPath] = row
				}
			}
			if page.Done || len(page.Assets) == 0 {
				break
			}
			next := page.NextCursor
			if next == "" {
				next = page.Assets[len(page.Assets)-1].RelPath
			}
			if next <= after {
				return nil, fmt.Errorf("ingest: non-advancing asset page cursor %q after %q", next, after)
			}
			after = next
		}
	}
	return out, nil
}

func (s *Scanner) sweepMissingAssets(
	ctx context.Context,
	libraryID int64,
	seenIDs *seenIDSet,
	stats *ScanStats,
) error {
	batch := make([]string, 0, min(missingMarkBatchSize, 256))
	flushMissing := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		marked, err := s.repo.MarkMissing(ctx, libraryID, batch)
		if err != nil {
			return err
		}
		stats.MarkedMissing += marked
		clear(batch)
		batch = batch[:0]
		return nil
	}

	if activeRepo, ok := s.repo.(ActiveAssetPageRepository); ok {
		after := ""
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			page, err := activeRepo.LoadActiveAssetsPage(ctx, libraryID, after, s.cfg.DBPageSize)
			if err != nil {
				return err
			}
			for _, ref := range page.Assets {
				if !seenIDs.Has(ref.AssetID) {
					batch = append(batch, ref.RelPath)
					if len(batch) >= missingMarkBatchSize {
						if err := flushMissing(); err != nil {
							return err
						}
					}
				}
			}
			if page.Done || len(page.Assets) == 0 {
				break
			}
			next := page.NextCursor
			if next == "" {
				next = page.Assets[len(page.Assets)-1].RelPath
			}
			if next <= after {
				return fmt.Errorf("ingest: non-advancing active asset cursor %q after %q", next, after)
			}
			after = next
		}
		return flushMissing()
	}

	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.repo.LoadExistingAssetsPage(ctx, libraryID, "", after, s.cfg.DBPageSize)
		if err != nil {
			return err
		}
		for _, row := range page.Assets {
			if isAssetActive(row.Status) && !seenIDs.Has(row.AssetID) {
				batch = append(batch, row.RelPath)
				if len(batch) >= missingMarkBatchSize {
					if err := flushMissing(); err != nil {
						return err
					}
				}
			}
		}
		if page.Done || len(page.Assets) == 0 {
			break
		}
		next := page.NextCursor
		if next == "" {
			next = page.Assets[len(page.Assets)-1].RelPath
		}
		if next <= after {
			return fmt.Errorf("ingest: non-advancing asset page cursor %q after %q", next, after)
		}
		after = next
	}
	return flushMissing()
}

func (s *Scanner) scanLibraryTree(
	ctx context.Context,
	target LibraryTarget,
	cleanPrefix string,
	stats *ScanStats,
	sharedRelocatedOld map[string]struct{},
	publishEvents bool,
) error {
	relocRepo, _ := s.repo.(RelocationRepository)
	scopedRepo, _ := s.repo.(ScopedAssetRepository)
	_, tracksJobs := s.repo.(JobSyncRepository)

	libraryWasEmpty := false
	libraryTrulyEmpty := false
	if cleanPrefix == "" {
		if presenceRepo, ok := s.repo.(LibraryPresenceRepository); ok {
			hasAny, err := presenceRepo.HasAnyAssets(ctx, target.LibraryID)
			if err != nil {
				return fmt.Errorf("ingest: check existing assets for library %d: %w", target.LibraryID, err)
			}
			libraryWasEmpty = !hasAny
			libraryTrulyEmpty = !hasAny
		} else {
			page, err := s.repo.LoadExistingAssetsPage(ctx, target.LibraryID, "", "", 1)
			if err != nil {
				return fmt.Errorf("ingest: load existing assets for library %d: %w", target.LibraryID, err)
			}
			libraryWasEmpty = page.Done && len(page.Assets) == 0
		}
	}

	relocatedOld := sharedRelocatedOld
	if relocatedOld == nil {
		relocatedOld = make(map[string]struct{})
	}
	var (
		touchedItemIDs touchedItemSet
		seenIDs        seenIDSet
	)

	state := &treeScanState{
		scanner:           s,
		target:            target,
		cleanPrefix:       cleanPrefix,
		libraryWasEmpty:   libraryWasEmpty,
		libraryTrulyEmpty: libraryTrulyEmpty,
		canMarkMissing:    cleanPrefix == "",
		tracksJobs:      tracksJobs,
		relocRepo:       relocRepo,
		scopedRepo:      scopedRepo,
		stats:           stats,
		touchedItemIDs:  &touchedItemIDs,
		seenIDs:         &seenIDs,
		relocatedOld:    relocatedOld,
		enqueuedParents: make(map[string]struct{}),
	}

	// Stage 1: Order-independent directory-grouped walk + bounded batch reconciliation.
	if err := s.walkStorage(ctx, target, state); err != nil {
		return err
	}
	state.finishStreamDirs()
	if err := state.flushPending(ctx); err != nil {
		return err
	}

	// Stage 2: Non-destructive absence sweep via seen-ID bitmap diff ONLY after
	// a complete, error-free full library walk (Prefix == "" && stats.Errors == 0).
	if state.canMarkMissing && stats.Errors == 0 {
		if !libraryWasEmpty {
			if err := s.sweepMissingAssets(ctx, target.LibraryID, &seenIDs, stats); err != nil {
				return fmt.Errorf("ingest: mark missing for library %d: %w", target.LibraryID, err)
			}
		}
		stats.CompleteEnumeration = true
	}

	if publishEvents {
		s.finalizeScanStatsAndNotify(ctx, target.LibraryID, stats, &touchedItemIDs)
	} else if !touchedItemIDs.overflow && len(touchedItemIDs.ids) > 0 {
		for id := range touchedItemIDs.ids {
			stats.ItemIDs = append(stats.ItemIDs, id)
		}
	}
	return nil
}
