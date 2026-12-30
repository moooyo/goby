package ingest

import (
	"context"
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cache"
	"github.com/moooyo/goby/internal/kernel/sidecar"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	sidecarKindSubtitle = sidecar.KindSubtitle
	sidecarKindMetadata = sidecar.KindMetadata
	sidecarKindArtwork  = sidecar.KindArtwork

	missingMarkBatchSize     = 2048
	maxParentSidecarsCache   = 65536
	maxActiveDirShared       = 256
	maxDeferredParentEntries = 2048
)

func libraryKindUsesParentSidecars(libraryKind string) bool {
	switch strings.ToLower(strings.TrimSpace(libraryKind)) {
	case LibraryKindMovie, LibraryKindMusic:
		return false
	default:
		// TV, Mixed, and unspecified libraries can contain episodes that inherit
		// tvshow.nfo and series/season artwork from a parent show directory.
		return true
	}
}

func isPathUnderDir(relPath, dir string) bool {
	if dir == "" || dir == "." {
		return true
	}
	return len(relPath) > len(dir) && strings.HasPrefix(relPath, dir) && relPath[len(dir)] == '/'
}

func dirHasEpisodeMedia(libraryKind string, media []storage.FileEntry) bool {
	for _, entry := range media {
		if parsePathClean(libraryKind, entry.RelPath).Kind == ItemKindEpisode {
			return true
		}
	}
	return false
}

// dirLister is a legacy single-directory listing interface retained for test
// doubles alongside storage.DirReader.
type dirLister interface {
	ListDir(ctx context.Context, dir string) ([]storage.FileEntry, error)
}

type bufferedSidecar struct {
	kind    sidecar.Kind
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
	return sidecar.LowerStem(relPath)
}

func isParentInheritableSidecar(sc bufferedSidecar) bool {
	return sidecar.IsParentInheritable(sc.kind, sc.relPath)
}

func isDirSharedSidecar(sc bufferedSidecar) bool {
	return sidecar.IsDirShared(sc.kind, sc.relPath)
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
	var kind sidecar.Kind
	switch cls {
	case scanFileSubtitle:
		kind = sidecar.KindSubtitle
	case scanFileMetadata:
		kind = sidecar.KindMetadata
	case scanFileArtwork:
		kind = sidecar.KindArtwork
	default:
		return false
	}
	return sidecar.MatchesMediaStem(kind, relPath, mediaLowerStem)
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
	stats             *ScanStats
	touchedItemIDs    *touchedItemSet
	seenIDs           *seenIDSet
	relocatedOld      map[string]struct{}
	enqueuedParents   map[string]struct{}

	pendingByDir    map[string]*dirGroup
	pendingOrder    []*dirGroup
	pendingMedia    int
	prevDir         string
	prevDirMaxRel   string
	lastMediaDir    string
	lastMediaStem   string
	activeDirShared []bufferedSidecar

	isStreamWalk           bool
	streamAscending        bool
	lastStreamRel          string
	openParentSidecars     map[string][]bufferedSidecar
	deferredParents        []string
	deferredByParent       map[string][]*dirGroup
	deferredDirGroup       map[string]*dirGroup
	deferredMedia          int
	maxDeferredParentMedia int

	parentSidecarCacheCap int
	completeDirSidecars   *cache.ShardedSIEVE[string, []bufferedSidecar]
	parentSharedCache     *cache.ShardedSIEVE[string, []bufferedSidecar]
	seriesSharedCache     *cache.ShardedSIEVE[string, []bufferedSidecar]
	seasonPosterCache     *cache.ShardedSIEVE[string, map[int][]bufferedSidecar]
}

func (st *treeScanState) sidecarCacheCap() int {
	if st.parentSidecarCacheCap > 0 {
		return st.parentSidecarCacheCap
	}
	return maxParentSidecarsCache
}

func (st *treeScanState) deferredParentCap() int {
	if st.maxDeferredParentMedia > 0 {
		return st.maxDeferredParentMedia
	}
	return maxDeferredParentEntries
}

func (st *treeScanState) isFullAscendingStream() bool {
	return st.isStreamWalk && st.cleanPrefix == "" && st.streamAscending
}

func (st *treeScanState) hasCompleteDirSidecars(dir string) bool {
	if st.completeDirSidecars == nil || dir == "" {
		return false
	}
	_, ok := st.completeDirSidecars.Get(dir, 0)
	return ok
}

func (st *treeScanState) shouldDeferDir(dir string) (string, bool) {
	if !st.isFullAscendingStream() || !libraryKindUsesParentSidecars(st.target.Kind) || dir == "." || dir == "" {
		return "", false
	}
	parentDir := cleanDir(dir)
	if parentDir == "." || st.hasCompleteDirSidecars(parentDir) {
		return "", false
	}
	if _, isSeason := seasonFromDirName(cleanBase(dir)); !isSeason {
		return "", false
	}
	return parentDir, true
}

func (st *treeScanState) recordOpenParentSidecar(dir string, sc bufferedSidecar) {
	if !st.isFullAscendingStream() || !libraryKindUsesParentSidecars(st.target.Kind) || !isParentInheritableSidecar(sc) {
		return
	}
	if st.openParentSidecars == nil {
		st.openParentSidecars = make(map[string][]bufferedSidecar, 4)
	}
	st.openParentSidecars[dir] = mergeBufferedSidecars(st.openParentSidecars[dir], []bufferedSidecar{sc})
}

func (st *treeScanState) recordCompleteDirSidecars(dir string, inheritable []bufferedSidecar) {
	if dir == "" {
		return
	}
	if st.completeDirSidecars == nil {
		st.completeDirSidecars = cache.NewShardedSIEVE[string, []bufferedSidecar](1, st.sidecarCacheCap(), nil)
	}
	if prev, ok := st.completeDirSidecars.Get(dir, 0); ok && len(prev) > 0 {
		inheritable = mergeBufferedSidecars(prev, inheritable)
	}
	st.completeDirSidecars.Put(dir, inheritable, 0)
}

func (st *treeScanState) statSidecarIfPresent(ctx context.Context, relPath string, kind sidecar.Kind) (bufferedSidecar, bool, error) {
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
		var kind sidecar.Kind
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
	if cached, ok := st.parentSharedCache.Get(parentDir, 0); ok {
		return cached, nil
	}
	var found []bufferedSidecar
	for _, name := range sidecar.ParentSharedMetadataFilenames() {
		sc, ok, err := st.statSidecarIfPresent(ctx, joinDirChild(parentDir, name), sidecarKindMetadata)
		if err != nil {
			return nil, err
		}
		if ok {
			found = append(found, sc)
		}
	}
	if st.parentSharedCache == nil {
		st.parentSharedCache = cache.NewShardedSIEVE[string, []bufferedSidecar](1, st.sidecarCacheCap(), nil)
	}
	st.parentSharedCache.Put(parentDir, found, 0)
	return found, nil
}

func (st *treeScanState) prefetchSeriesShared(ctx context.Context, seriesDir string) ([]bufferedSidecar, error) {
	if cached, ok := st.seriesSharedCache.Get(seriesDir, 0); ok {
		return cached, nil
	}
	var found []bufferedSidecar
	if cachedParent, ok := st.parentSharedCache.Get(seriesDir, 0); ok {
		found = append(found, cachedParent...)
	} else {
		var metaFound []bufferedSidecar
		for _, name := range sidecar.ParentSharedMetadataFilenames() {
			sc, ok, err := st.statSidecarIfPresent(ctx, joinDirChild(seriesDir, name), sidecarKindMetadata)
			if err != nil {
				return nil, err
			}
			if ok {
				metaFound = append(metaFound, sc)
			}
		}
		if st.parentSharedCache == nil {
			st.parentSharedCache = cache.NewShardedSIEVE[string, []bufferedSidecar](1, st.sidecarCacheCap(), nil)
		}
		st.parentSharedCache.Put(seriesDir, metaFound, 0)
		found = append(found, metaFound...)
	}
	for _, stem := range sidecar.SharedArtworkStems() {
		for _, ext := range sidecar.ArtworkExtensions() {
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
		st.seriesSharedCache = cache.NewShardedSIEVE[string, []bufferedSidecar](1, st.sidecarCacheCap(), nil)
	}
	st.seriesSharedCache.Put(seriesDir, found, 0)
	return found, nil
}

func (st *treeScanState) prefetchSeasonPosters(ctx context.Context, seriesDir string, seasonNum int) ([]bufferedSidecar, error) {
	if bySeason, ok := st.seasonPosterCache.Get(seriesDir, 0); ok && bySeason != nil {
		if cached, hasSeason := bySeason[seasonNum]; hasSeason {
			return cached, nil
		}
	}
	target := formatSeasonPosterTarget(seasonNum) + "-poster"
	var found []bufferedSidecar
	for _, ext := range sidecar.ArtworkExtensions() {
		sc, ok, err := st.statSidecarIfPresent(ctx, joinDirChild(seriesDir, target+ext), sidecarKindArtwork)
		if err != nil {
			return nil, err
		}
		if ok {
			found = append(found, sc)
		}
	}
	if st.seasonPosterCache == nil {
		st.seasonPosterCache = cache.NewShardedSIEVE[string, map[int][]bufferedSidecar](1, st.sidecarCacheCap(), nil)
	}
	bySeason, _ := st.seasonPosterCache.Get(seriesDir, 0)
	if bySeason == nil {
		bySeason = make(map[int][]bufferedSidecar, 4)
	}
	bySeason[seasonNum] = found
	st.seasonPosterCache.Put(seriesDir, bySeason, 0)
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
	if totalMedia == 0 || !libraryKindUsesParentSidecars(st.target.Kind) {
		partSidecars.finalize()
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
		seasonNum, isSeason := seasonFromDirName(cleanBase(d.dir))
		if parentDir == "." && !isSeason {
			continue
		}
		if !isSeason && (st.target.Kind == LibraryKindMixed || st.target.Kind == "") && !dirHasEpisodeMedia(st.target.Kind, d.media) {
			continue
		}
		if readyComplete[parentDir] {
			continue
		}
		if cachedParent, hasCompleteParent := st.completeDirSidecars.Get(parentDir, 0); hasCompleteParent {
			for _, sc := range cachedParent {
				addParentSC(sc)
			}
			continue
		}

		if !isSeason {
			// Non-season subdirectories can only inherit parent tvshow.nfo (never
			// series/season artwork). Probe that single filename via cached Stat
			// rather than issuing ReadDir on a large top-level category directory.
			parentSCs, err := st.prefetchParentShared(ctx, parentDir)
			if err != nil {
				return nil, err
			}
			for _, sc := range parentSCs {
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

		// Series and season artwork in the parent directory are only read when
		// enqueueing Series/Season MetadataImport jobs for changed episodes.
		needSeriesArt := st.scanner.queue != nil && i < len(dirHasChanged) && dirHasChanged[i]
		if parentDir != "." && needSeriesArt {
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
				st.stats.UnchangedSkipped++
				if st.scanner.queue != nil {
					unchanged = append(unchanged, prev)
				}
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
		changedTasks:      changedTasks,
		unchanged:         unchanged,
		sidecars:          partSidecars,
		enqueuedParents:   st.enqueuedParents,
		relocatedOld:      st.relocatedOld,
		seenIDs:           st.seenIDs,
		stats:             st.stats,
		touchedItemIDs:    st.touchedItemIDs,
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
		st.recordStagePreviewIfMatched(rel, entry)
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
			dirSidecars = append(dirSidecars, bufferedSidecar{
				kind: sidecarKindArtwork, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
			})
		}
	}

	// Record complete directory sidecars for libraries that can inherit parent
	// sidecars, skipping sidecarless leaf Season XX directories to avoid evicting
	// parent show directories from the bounded cache.
	if libraryKindUsesParentSidecars(st.target.Kind) {
		inheritable := filterParentInheritableSidecars(dirSidecars)
		if len(inheritable) > 0 || mediaCount == 0 {
			st.recordCompleteDirSidecars(normDir, inheritable)
		} else if _, isSeason := seasonFromDirName(cleanBase(normDir)); !isSeason {
			st.recordCompleteDirSidecars(normDir, nil)
		}
	}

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
		preindexed    *sidecarIndex
		usePreindexed = mediaCount > partSize && len(dirSidecars) > 0
	)
	if usePreindexed {
		preindexed = newDirSidecarIndex(dirSidecars)
	}

	enqueueChunk := func(mediaChunk []storage.FileEntry) error {
		if len(mediaChunk) == 0 {
			return nil
		}
		chunkSidecars := dirSidecars
		if usePreindexed {
			chunkSidecars = preindexed.collectBufferedForDirChunk(normDir, mediaChunk)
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

func (st *treeScanState) recordStagePreviewIfMatched(rel string, entry storage.FileEntry) {
	if !strings.HasPrefix(rel, storage.StagePreviewDir+"/") {
		return
	}
	itemID, slug, maxBytes, ok := ParseStagePreviewPath(rel)
	if !ok || entry.Size <= 0 || entry.Size > maxBytes {
		return
	}
	st.stats.StagePreviews = append(st.stats.StagePreviews, DiscoveredStagePreview{
		ItemID:   itemID,
		Slug:     slug,
		RelPath:  rel,
		Size:     entry.Size,
		MtimeNS:  entry.MtimeNS,
		ETag:     entry.ETag,
		MaxBytes: maxBytes,
	})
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
	if dg := st.deferredDirGroup[dir]; dg != nil {
		dg.complete = true
		inheritable = mergeBufferedSidecars(inheritable, filterParentInheritableSidecars(dg.sidecars))
	}
	if len(st.activeDirShared) > 0 && dir == st.prevDir {
		inheritable = mergeBufferedSidecars(inheritable, filterParentInheritableSidecars(st.activeDirShared))
	}
	if !libraryKindUsesParentSidecars(st.target.Kind) {
		return
	}
	if len(inheritable) == 0 {
		if _, isSeason := seasonFromDirName(cleanBase(dir)); isSeason {
			return
		}
	}
	st.recordCompleteDirSidecars(dir, inheritable)
}

func (st *treeScanState) flushDirGroupsChunked(ctx context.Context, groups []*dirGroup) error {
	partSize := st.scanner.cfg.PartitionSize
	for _, dg := range groups {
		if len(dg.media) == 0 {
			continue
		}
		if st.pendingMedia > 0 && st.pendingMedia+len(dg.media) > partSize {
			if err := st.flushPending(ctx); err != nil {
				return err
			}
		}
		if len(dg.media) <= partSize {
			if st.pendingByDir == nil {
				st.pendingByDir = make(map[string]*dirGroup, 16)
			}
			if existing := st.pendingByDir[dg.dir]; existing != nil {
				existing.media = append(existing.media, dg.media...)
				existing.sidecars = mergeBufferedSidecars(existing.sidecars, dg.sidecars)
				existing.complete = existing.complete || dg.complete
			} else {
				st.pendingByDir[dg.dir] = dg
				st.pendingOrder = append(st.pendingOrder, dg)
			}
			st.pendingMedia += len(dg.media)
			if st.pendingMedia >= partSize || len(st.pendingOrder) >= partSize {
				if err := st.flushPending(ctx); err != nil {
					return err
				}
			}
			continue
		}

		var preindexed *sidecarIndex
		if len(dg.sidecars) > 0 {
			preindexed = newDirSidecarIndex(dg.sidecars)
		}
		for start := 0; start < len(dg.media); start += partSize {
			end := min(start+partSize, len(dg.media))
			mediaChunk := dg.media[start:end]
			chunkSidecars := dg.sidecars
			if preindexed != nil {
				chunkSidecars = preindexed.collectBufferedForDirChunk(dg.dir, mediaChunk)
			}
			if st.pendingMedia > 0 && st.pendingMedia+len(mediaChunk) > partSize {
				if err := st.flushPending(ctx); err != nil {
					return err
				}
			}
			if st.pendingByDir == nil {
				st.pendingByDir = make(map[string]*dirGroup, 16)
			}
			chunkGroup := &dirGroup{
				dir:      dg.dir,
				media:    mediaChunk,
				sidecars: chunkSidecars,
				complete: dg.complete,
			}
			if existing := st.pendingByDir[dg.dir]; existing != nil {
				existing.media = append(existing.media, mediaChunk...)
				existing.sidecars = mergeBufferedSidecars(existing.sidecars, chunkSidecars)
				existing.complete = existing.complete || dg.complete
			} else {
				st.pendingByDir[dg.dir] = chunkGroup
				st.pendingOrder = append(st.pendingOrder, chunkGroup)
			}
			st.pendingMedia += len(mediaChunk)
			if st.pendingMedia >= partSize || len(st.pendingOrder) >= partSize {
				if err := st.flushPending(ctx); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (st *treeScanState) closeCompletedDeferredParents(ctx context.Context, currentRel string) error {
	if len(st.deferredParents) > 0 {
		kept := st.deferredParents[:0]
		var readyParents []string
		for _, p := range st.deferredParents {
			if !isPathUnderDir(currentRel, p) {
				readyParents = append(readyParents, p)
			} else {
				kept = append(kept, p)
			}
		}
		st.deferredParents = kept
		for _, p := range readyParents {
			inheritable := st.openParentSidecars[p]
			delete(st.openParentSidecars, p)
			st.recordCompleteDirSidecars(p, inheritable)
			groups := st.deferredByParent[p]
			delete(st.deferredByParent, p)
			for _, dg := range groups {
				dg.complete = true
				delete(st.deferredDirGroup, dg.dir)
				st.deferredMedia -= len(dg.media)
			}
			if err := st.flushDirGroupsChunked(ctx, groups); err != nil {
				return err
			}
		}
	}
	for p, inheritable := range st.openParentSidecars {
		if !isPathUnderDir(currentRel, p) {
			st.recordCompleteDirSidecars(p, inheritable)
			delete(st.openParentSidecars, p)
		}
	}
	return nil
}

func (st *treeScanState) flushAllDeferred(ctx context.Context, markParentsComplete bool) error {
	if markParentsComplete {
		for p, inheritable := range st.openParentSidecars {
			st.recordCompleteDirSidecars(p, inheritable)
			delete(st.openParentSidecars, p)
		}
	}
	if len(st.deferredParents) == 0 {
		return nil
	}
	parents := st.deferredParents
	st.deferredParents = nil
	for _, p := range parents {
		if markParentsComplete && !st.hasCompleteDirSidecars(p) {
			st.recordCompleteDirSidecars(p, nil)
		}
		groups := st.deferredByParent[p]
		delete(st.deferredByParent, p)
		for _, dg := range groups {
			if markParentsComplete {
				dg.complete = true
			}
			delete(st.deferredDirGroup, dg.dir)
			st.deferredMedia -= len(dg.media)
		}
		if err := st.flushDirGroupsChunked(ctx, groups); err != nil {
			return err
		}
	}
	st.deferredByParent = nil
	st.deferredDirGroup = nil
	st.deferredMedia = 0
	if !markParentsComplete && st.pendingMedia > 0 {
		return st.flushPending(ctx)
	}
	return nil
}

func (st *treeScanState) finishStreamDirs(ctx context.Context) error {
	if st.isFullAscendingStream() {
		if err := st.flushAllDeferred(ctx, true); err != nil {
			return err
		}
	} else {
		if err := st.flushAllDeferred(ctx, false); err != nil {
			return err
		}
		st.openParentSidecars = nil
	}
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
	return nil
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

	if st.isStreamWalk {
		if st.streamAscending && st.lastStreamRel != "" && rel < st.lastStreamRel {
			st.streamAscending = false
			if err := st.flushAllDeferred(ctx, false); err != nil {
				return err
			}
			st.openParentSidecars = nil
		}
		st.lastStreamRel = rel
		if st.isFullAscendingStream() && (len(st.deferredParents) > 0 || len(st.openParentSidecars) > 0) {
			if err := st.closeCompletedDeferredParents(ctx, rel); err != nil {
				return err
			}
		}
	}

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
		st.recordStagePreviewIfMatched(rel, entry)
		return nil
	}

	parentDir, deferDir := st.shouldDeferDir(dir)
	if deferDir {
		// Cap deferred parent buffering so huge shows stay strictly bounded in memory.
		if st.deferredMedia >= st.deferredParentCap() {
			sameStem := st.lastMediaDir == dir && st.lastMediaStem != "" &&
				((cls == scanFileMedia && lowerStemOfRelPath(rel) == st.lastMediaStem) ||
					(cls != scanFileMedia && sidecarMatchesMediaStem(cls, rel, st.lastMediaStem)))
			if !sameStem {
				if err := st.flushAllDeferred(ctx, false); err != nil {
					return err
				}
				st.lastMediaDir = ""
				st.lastMediaStem = ""
				// Re-check: flushAllDeferred may have populated completeDirSidecars[parentDir]
				// via ReadDir, in which case subsequent entries can stream without deferring.
				parentDir, deferDir = st.shouldDeferDir(dir)
			}
		}
	}

	// Bound memory on huge flat directories by flushing mid-directory once
	// pendingMedia reaches PartitionSize. Any consecutive media or sidecar entries
	// sharing lastMediaStem (e.g. Film.mkv + Film.mp4 + Film.nfo + Film.srt) are
	// absorbed into the current batch before flushing so sibling formats and
	// trailing sidecars are never split apart.
	if !deferDir && st.pendingMedia >= partSize {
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

	var dg *dirGroup
	if deferDir {
		if st.deferredDirGroup == nil {
			st.deferredDirGroup = make(map[string]*dirGroup, 8)
		}
		dg = st.deferredDirGroup[dir]
		if dg == nil {
			dg = &dirGroup{dir: dir}
			if len(st.activeDirShared) > 0 {
				dg.sidecars = append(dg.sidecars, st.activeDirShared...)
			}
			st.deferredDirGroup[dir] = dg
			if st.deferredByParent == nil {
				st.deferredByParent = make(map[string][]*dirGroup, 4)
			}
			if len(st.deferredByParent[parentDir]) == 0 {
				st.deferredParents = append(st.deferredParents, parentDir)
			}
			st.deferredByParent[parentDir] = append(st.deferredByParent[parentDir], dg)
		}
	} else {
		if st.pendingByDir == nil {
			st.pendingByDir = make(map[string]*dirGroup, 16)
		}
		dg = st.pendingByDir[dir]
		if dg == nil {
			dg = &dirGroup{dir: dir}
			if len(st.activeDirShared) > 0 {
				dg.sidecars = append(dg.sidecars, st.activeDirShared...)
			}
			st.pendingByDir[dir] = dg
			st.pendingOrder = append(st.pendingOrder, dg)
		}
	}

	switch cls {
	case scanFileMedia:
		dg.media = append(dg.media, entry)
		if deferDir {
			st.deferredMedia++
		} else {
			st.pendingMedia++
		}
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
		st.recordOpenParentSidecar(dir, sc)
		if isDirSharedSidecar(sc) && len(st.activeDirShared) < maxActiveDirShared {
			st.activeDirShared = append(st.activeDirShared, sc)
		}
	case scanFileArtwork:
		sc := bufferedSidecar{
			kind: sidecarKindArtwork, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
		}
		dg.sidecars = append(dg.sidecars, sc)
		st.recordOpenParentSidecar(dir, sc)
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
		st.isStreamWalk = false
		walkOpts := storage.WalkOptions{
			NameFilter: isRelevantScanFilename,
			DirFilter:  isRelevantScanDirName,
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

	st.isStreamWalk = true
	st.streamAscending = true
	visitEntry := func(entry storage.FileEntry) error {
		return st.addStreamEntry(ctx, entry)
	}

	if fsw, ok := target.Backend.(storage.FilteredStreamWalker); ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		walkOpts := storage.WalkOptions{
			NameFilter: isRelevantScanFilename,
			DirFilter:  isRelevantScanDirName,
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

	paths := make([]string, 0, totalMedia)
	for _, d := range dirs {
		for _, m := range d.media {
			paths = append(paths, m.RelPath)
		}
	}
	return s.repo.LoadExistingAssetsByPaths(ctx, libraryID, paths)
}

func (s *Scanner) sweepMissingAssets(
	ctx context.Context,
	libraryID int64,
	seenIDs *seenIDSet,
	stats *ScanStats,
) error {
	if counter, ok := s.repo.(ActiveAssetCounter); ok {
		activeCount, err := counter.CountActiveAssets(ctx, libraryID)
		if err != nil {
			return err
		}
		if activeCount == int64(seenIDs.Len()) {
			return nil
		}
	}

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

	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.repo.LoadActiveAssetsPage(ctx, libraryID, after, s.cfg.DBPageSize)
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

func (s *Scanner) scanLibraryTree(
	ctx context.Context,
	target LibraryTarget,
	cleanPrefix string,
	stats *ScanStats,
	sharedRelocatedOld map[string]struct{},
	publishEvents bool,
) error {
	libraryWasEmpty := false
	libraryTrulyEmpty := false
	if cleanPrefix == "" {
		hasAny, err := s.repo.HasAnyAssets(ctx, target.LibraryID)
		if err != nil {
			return fmt.Errorf("ingest: check existing assets for library %d: %w", target.LibraryID, err)
		}
		libraryWasEmpty = !hasAny
		libraryTrulyEmpty = !hasAny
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
		stats:             stats,
		touchedItemIDs:    &touchedItemIDs,
		seenIDs:           &seenIDs,
		relocatedOld:      relocatedOld,
		enqueuedParents:   make(map[string]struct{}),
	}

	// Stage 1: Order-independent directory-grouped walk + bounded batch reconciliation.
	if err := s.walkStorage(ctx, target, state); err != nil {
		return err
	}
	if err := state.finishStreamDirs(ctx); err != nil {
		return err
	}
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
