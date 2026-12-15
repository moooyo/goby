package ingest

import (
	"context"
	"fmt"

	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	sidecarKindSubtitle uint8 = 1
	sidecarKindMetadata uint8 = 2
	sidecarKindArtwork  uint8 = 3

	missingMarkBatchSize   = 2048
	maxParentSidecarsCache = 4096
)

var (
	parentSharedFilenames = []string{"tvshow.nfo"}
	seriesMetaFilenames   = []string{"tvshow.nfo"}
	seriesArtStems        = []string{"poster", "folder", "backdrop", "fanart"}
	artworkExts           = []string{".jpg", ".jpeg", ".png", ".webp"}
)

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
	scanner         *Scanner
	target          LibraryTarget
	cleanPrefix     string
	libraryWasEmpty bool
	canMarkMissing  bool
	tracksJobs      bool
	relocRepo       RelocationRepository
	scopedRepo      ScopedAssetRepository
	stats           *ScanStats
	touchedItemIDs  *touchedItemSet
	seenIDs         *seenIDSet
	relocatedOld    map[string]struct{}
	enqueuedParents map[string]struct{}

	pendingByDir map[string]*dirGroup
	pendingOrder []*dirGroup
	pendingMedia int
	prevDir      string

	completeDirSidecars map[string][]bufferedSidecar
	parentSharedCache   map[string][]bufferedSidecar
	seriesSharedCache   map[string][]bufferedSidecar
	seasonPosterCache   map[string]map[int][]bufferedSidecar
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

func (st *treeScanState) prefetchParentShared(ctx context.Context, parentDir string) ([]bufferedSidecar, error) {
	if st.parentSharedCache != nil {
		if cached, ok := st.parentSharedCache[parentDir]; ok {
			return cached, nil
		}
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
		st.parentSharedCache = make(map[string][]bufferedSidecar)
	} else if len(st.parentSharedCache) >= maxParentSidecarsCache {
		clear(st.parentSharedCache)
	}
	st.parentSharedCache[parentDir] = found
	return found, nil
}

func (st *treeScanState) prefetchSeriesShared(ctx context.Context, seriesDir string) ([]bufferedSidecar, error) {
	if st.seriesSharedCache != nil {
		if cached, ok := st.seriesSharedCache[seriesDir]; ok {
			return cached, nil
		}
	}
	var found []bufferedSidecar
	for _, name := range seriesMetaFilenames {
		sc, ok, err := st.statSidecarIfPresent(ctx, joinDirChild(seriesDir, name), sidecarKindMetadata)
		if err != nil {
			return nil, err
		}
		if ok {
			found = append(found, sc)
		}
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
		st.seriesSharedCache = make(map[string][]bufferedSidecar)
	} else if len(st.seriesSharedCache) >= maxParentSidecarsCache {
		clear(st.seriesSharedCache)
	}
	st.seriesSharedCache[seriesDir] = found
	return found, nil
}

func (st *treeScanState) prefetchSeasonPosters(ctx context.Context, seriesDir string, seasonNum int) ([]bufferedSidecar, error) {
	if st.seasonPosterCache != nil {
		if bySeason := st.seasonPosterCache[seriesDir]; bySeason != nil {
			if cached, ok := bySeason[seasonNum]; ok {
				return cached, nil
			}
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
		st.seasonPosterCache = make(map[string]map[int][]bufferedSidecar)
	} else if len(st.seasonPosterCache) >= maxParentSidecarsCache {
		clear(st.seasonPosterCache)
	}
	bySeason := st.seasonPosterCache[seriesDir]
	if bySeason == nil {
		bySeason = make(map[int][]bufferedSidecar, 4)
		st.seasonPosterCache[seriesDir] = bySeason
	}
	bySeason[seasonNum] = found
	return found, nil
}

func (st *treeScanState) buildBatchSidecars(ctx context.Context, dirs []*dirGroup, totalMedia int) (*sidecarIndex, error) {
	partSidecars := newSidecarIndex()
	for _, d := range dirs {
		for _, sc := range d.sidecars {
			addBufferedSidecar(partSidecars, nil, sc)
		}
	}
	if totalMedia == 0 {
		return partSidecars, nil
	}

	readySet := make(map[string]struct{}, len(dirs))
	for _, d := range dirs {
		readySet[d.dir] = struct{}{}
	}

	// Ensure shared sidecars from a parent directory not present in this batch
	// (e.g. show root tvshow.nfo/poster.jpg/seasonXX-poster.jpg for a Season XX
	// child directory) are visible regardless of directory walk order.
	var seenParentSidecars map[string]struct{}
	addParentSC := func(sc bufferedSidecar) {
		if seenParentSidecars == nil {
			seenParentSidecars = make(map[string]struct{}, 8)
		}
		addBufferedSidecar(partSidecars, seenParentSidecars, sc)
	}

	for _, d := range dirs {
		if len(d.media) == 0 || d.dir == "." {
			continue
		}
		// Single-file prefix scans intentionally skip sibling/parent sidecar discovery.
		if st.cleanPrefix != "" && len(d.media) == 1 && d.media[0].RelPath == st.cleanPrefix {
			continue
		}
		parentDir := cleanDir(d.dir)
		if _, inReady := readySet[parentDir]; inReady {
			continue
		}
		if cachedParent, hasCompleteParent := st.completeDirSidecars[parentDir]; hasCompleteParent {
			for _, sc := range cachedParent {
				addParentSC(sc)
			}
			continue
		}

		seasonNum, isSeason := seasonFromDirName(cleanBase(d.dir))
		if isSeason && parentDir != "." {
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
	for _, d := range dirs {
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
				})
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
			})
		}
	}

	partSidecars, err := st.buildBatchSidecars(ctx, dirs, totalMedia)
	if err != nil {
		return err
	}

	if err := st.scanner.reconcileBatch(ctx, reconcilePlan{
		target:          st.target,
		cleanPrefix:     st.cleanPrefix,
		libraryWasEmpty: st.libraryWasEmpty,
		relocRepo:       st.relocRepo,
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

	dg := &dirGroup{dir: normDir, complete: true}
	for _, entry := range entries {
		if entry.IsDir {
			continue
		}
		st.stats.FilesVisited++
		rel := normalizeRelPath(entry.RelPath)
		if rel == "" {
			continue
		}
		entry.RelPath = rel
		switch classifyCleanPath(rel) {
		case scanFileMedia:
			dg.media = append(dg.media, entry)
		case scanFileSubtitle:
			dg.sidecars = append(dg.sidecars, bufferedSidecar{
				kind: sidecarKindSubtitle, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
			})
		case scanFileMetadata:
			dg.sidecars = append(dg.sidecars, bufferedSidecar{
				kind: sidecarKindMetadata, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
			})
		case scanFileArtwork:
			dg.sidecars = append(dg.sidecars, bufferedSidecar{
				kind: sidecarKindArtwork, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
			})
		}
	}

	if len(dg.sidecars) > 0 {
		if st.completeDirSidecars == nil {
			st.completeDirSidecars = make(map[string][]bufferedSidecar)
		} else if len(st.completeDirSidecars) >= maxParentSidecarsCache {
			clear(st.completeDirSidecars)
		}
		st.completeDirSidecars[normDir] = dg.sidecars
	}
	if len(dg.media) == 0 && len(dg.sidecars) == 0 {
		return nil
	}

	if st.pendingByDir == nil {
		st.pendingByDir = make(map[string]*dirGroup, 16)
	}
	if existing := st.pendingByDir[normDir]; existing != nil {
		existing.media = append(existing.media, dg.media...)
		existing.sidecars = append(existing.sidecars, dg.sidecars...)
		existing.complete = true
	} else {
		st.pendingByDir[normDir] = dg
		st.pendingOrder = append(st.pendingOrder, dg)
	}
	st.pendingMedia += len(dg.media)

	if st.pendingMedia >= st.scanner.cfg.PartitionSize || len(st.pendingOrder) >= st.scanner.cfg.PartitionSize {
		return st.flushPending(ctx)
	}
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

	dir := cleanDir(rel)
	if st.prevDir != "" && dir != st.prevDir {
		if st.pendingMedia >= st.scanner.cfg.PartitionSize || len(st.pendingOrder) >= st.scanner.cfg.PartitionSize {
			if err := st.flushPending(ctx); err != nil {
				return err
			}
		}
	}
	st.prevDir = dir

	cls := classifyCleanPath(rel)
	if cls == scanFileNone {
		return nil
	}

	if st.pendingByDir == nil {
		st.pendingByDir = make(map[string]*dirGroup, 16)
	}
	dg := st.pendingByDir[dir]
	if dg == nil {
		dg = &dirGroup{dir: dir}
		st.pendingByDir[dir] = dg
		st.pendingOrder = append(st.pendingOrder, dg)
	}

	switch cls {
	case scanFileMedia:
		dg.media = append(dg.media, entry)
		st.pendingMedia++
	case scanFileSubtitle:
		dg.sidecars = append(dg.sidecars, bufferedSidecar{
			kind: sidecarKindSubtitle, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
		})
	case scanFileMetadata:
		dg.sidecars = append(dg.sidecars, bufferedSidecar{
			kind: sidecarKindMetadata, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
		})
	case scanFileArtwork:
		dg.sidecars = append(dg.sidecars, bufferedSidecar{
			kind: sidecarKindArtwork, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
		})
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
	if cleanPrefix == "" {
		page, err := s.repo.LoadExistingAssetsPage(ctx, target.LibraryID, "", "", 1)
		if err != nil {
			return fmt.Errorf("ingest: load existing assets for library %d: %w", target.LibraryID, err)
		}
		libraryWasEmpty = page.Done && len(page.Assets) == 0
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
		scanner:         s,
		target:          target,
		cleanPrefix:     cleanPrefix,
		libraryWasEmpty: libraryWasEmpty,
		canMarkMissing:  cleanPrefix == "",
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
