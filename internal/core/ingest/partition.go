package ingest

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/platform/storage"
)

// ErrUnorderedWalk is returned when a storage backend violates the Backend
// contract by emitting entries out of UTF-8 lexical order during a partitioned
// merge-diff scan. When returned, no assets are marked missing.
var ErrUnorderedWalk = errors.New("ingest: storage backend emitted out-of-order path")

const (
	sidecarKindSubtitle uint8 = 1
	sidecarKindMetadata uint8 = 2
	sidecarKindArtwork  uint8 = 3
)

type bufferedSidecar struct {
	kind    uint8
	relPath string
	size    int64
	mtimeNS int64
}

type dirBuffer struct {
	dir                  string
	mediaCount           int
	changed              []probeTask
	unchanged            []ExistingAsset
	sidecars             []bufferedSidecar
	localMissing         []ExistingAsset
	closedSeasonChildren []*dirBuffer
	maxRelPath           string
}

func (d *dirBuffer) observePath(rel string) {
	if rel > d.maxRelPath {
		d.maxRelPath = rel
	}
}

func (d *dirBuffer) isEmpty() bool {
	return d.mediaCount == 0 && len(d.sidecars) == 0 && len(d.localMissing) == 0 && len(d.closedSeasonChildren) == 0
}

// pagedExistingCursor streams ExistingAsset rows in strict UTF-8 lexical order
// (rel_path COLLATE "C") from a PagedAssetRepository in bounded keyset pages.
type pagedExistingCursor struct {
	repo         PagedAssetRepository
	libraryID    int64
	prefix       string
	pageSize     int
	afterRelPath string
	buf          []ExistingAsset
	idx          int
	done         bool
	loadedOnce   bool
	totalFetched int
}

func newPagedExistingCursor(
	repo PagedAssetRepository,
	libraryID int64,
	prefix string,
	resumeCursor string,
	pageSize int,
) *pagedExistingCursor {
	if pageSize <= 0 {
		pageSize = defaultScanDBPageSize
	}
	return &pagedExistingCursor{
		repo:         repo,
		libraryID:    libraryID,
		prefix:       prefix,
		pageSize:     pageSize,
		afterRelPath: resumeCursor,
	}
}

func (c *pagedExistingCursor) ensureLoaded(ctx context.Context) error {
	if c.idx < len(c.buf) || c.done {
		return nil
	}
	page, err := c.repo.LoadExistingAssetsPage(ctx, c.libraryID, c.prefix, c.afterRelPath, c.pageSize)
	if err != nil {
		return err
	}
	c.loadedOnce = true
	c.buf = page.Assets
	c.idx = 0
	c.totalFetched += len(page.Assets)
	if page.Done || len(page.Assets) == 0 {
		c.done = true
	} else {
		next := page.NextCursor
		if next == "" {
			next = page.Assets[len(page.Assets)-1].RelPath
		}
		if next <= c.afterRelPath {
			return fmt.Errorf("ingest: non-advancing asset page cursor %q after %q", next, c.afterRelPath)
		}
		c.afterRelPath = next
	}
	return nil
}

func (c *pagedExistingCursor) peek(ctx context.Context) (ExistingAsset, bool, error) {
	if err := c.ensureLoaded(ctx); err != nil {
		return ExistingAsset{}, false, err
	}
	if c.idx >= len(c.buf) {
		return ExistingAsset{}, false, nil
	}
	return c.buf[c.idx], true, nil
}

func (c *pagedExistingCursor) advance() {
	c.idx++
	if c.idx >= len(c.buf) {
		c.buf = nil
		c.idx = 0
	}
}

func (c *pagedExistingCursor) isEmptyLibrary(ctx context.Context) (bool, error) {
	if c.prefix != "" || c.afterRelPath != "" {
		return false, nil
	}
	if !c.loadedOnce {
		if err := c.ensureLoaded(ctx); err != nil {
			return false, err
		}
	}
	return c.done && c.totalFetched == 0, nil
}

func (c *pagedExistingCursor) advanceBefore(ctx context.Context, limitRelPath string, onSkipped func(ExistingAsset)) error {
	for {
		row, ok, err := c.peek(ctx)
		if err != nil {
			return err
		}
		if !ok || row.RelPath >= limitRelPath {
			return nil
		}
		c.advance()
		if onSkipped != nil {
			onSkipped(row)
		}
	}
}

func (c *pagedExistingCursor) seekExact(ctx context.Context, relPath string, onSkipped func(ExistingAsset)) (ExistingAsset, bool, error) {
	for {
		row, ok, err := c.peek(ctx)
		if err != nil {
			return ExistingAsset{}, false, err
		}
		if !ok || row.RelPath > relPath {
			return ExistingAsset{}, false, nil
		}
		c.advance()
		if row.RelPath == relPath {
			return row, true, nil
		}
		if onSkipped != nil {
			onSkipped(row)
		}
	}
}

func (c *pagedExistingCursor) drainAll(ctx context.Context, onSkipped func(ExistingAsset)) error {
	for {
		row, ok, err := c.peek(ctx)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		c.advance()
		if onSkipped != nil {
			onSkipped(row)
		}
	}
}

func isUnderDir(relPath, dir string) bool {
	if dir == "." || dir == "" {
		return true
	}
	return len(relPath) > len(dir) && strings.HasPrefix(relPath, dir) && relPath[len(dir)] == '/'
}

func dirAncestorsInto(dir string, dst []string) []string {
	dst = append(dst[:0], ".")
	if dir == "" || dir == "." {
		return dst
	}
	for i := 0; i < len(dir); i++ {
		if dir[i] == '/' {
			dst = append(dst, dir[:i])
		}
	}
	return append(dst, dir)
}

func joinDirChild(dir, name string) string {
	if dir == "" || dir == "." {
		return name
	}
	return dir + "/" + name
}

var (
	parentSharedFilenames = []string{"tvshow.nfo"}
	seriesMetaFilenames   = []string{"tvshow.nfo"}
	seriesArtStems        = []string{"poster", "folder", "backdrop", "fanart"}
	artworkExts           = []string{".jpg", ".jpeg", ".png", ".webp"}
)

// partitionRunState drives Stage 1: streaming ordered storage entries against
// pagedExistingCursor, classifying files into directory-aligned buffers, and
// emitting bounded partitions into Stage 2 reconciliation.
type partitionRunState struct {
	scanner         *Scanner
	target          LibraryTarget
	cleanPrefix     string
	cursor          *pagedExistingCursor
	libraryWasEmpty bool
	canMarkMissing  bool
	tracksJobs      bool
	relocRepo       RelocationRepository
	scopedRepo      ScopedAssetRepository
	stats           *ScanStats
	touchedItemIDs  *touchedItemSet
	relocatedOld    map[string]struct{}
	enqueuedParents map[string]struct{}
	missingCands    missingPaths
	openStack       []*dirBuffer
	readyDirs       []*dirBuffer
	readyMediaCount int
	totalBuffered   int
	lastWalkedPath  string

	ancBuf            [16]string
	parentSharedCache map[string][]bufferedSidecar
	seriesSharedCache map[string][]bufferedSidecar
	seasonPosterCache map[string]map[int][]bufferedSidecar
}

func (p *partitionRunState) recordSkippedRow(ex ExistingAsset, closingDir *dirBuffer) {
	if _, relocated := p.relocatedOld[ex.RelPath]; relocated {
		return
	}
	if p.canMarkMissing && isAssetActive(ex.Status) {
		p.missingCands.add(ex.RelPath)
	}
	// A paged relocation lookup can recover older candidates by fingerprint.
	if ex.Fingerprint == "" || p.scopedRepo != nil {
		return
	}
	exDir := cleanDir(ex.RelPath)
	if closingDir != nil && closingDir.dir == exDir {
		closingDir.localMissing = append(closingDir.localMissing, ex)
		return
	}
	for i := len(p.openStack) - 1; i >= 0; i-- {
		if p.openStack[i].dir == exDir {
			p.openStack[i].localMissing = append(p.openStack[i].localMissing, ex)
			return
		}
	}
}

func (p *partitionRunState) ensureDirStack(dir string) *dirBuffer {
	if n := len(p.openStack); n > 0 && p.openStack[n-1].dir == dir {
		return p.openStack[n-1]
	}
	anc := dirAncestorsInto(dir, p.ancBuf[:0])
	common := 0
	for common < len(p.openStack) && common < len(anc) && p.openStack[common].dir == anc[common] {
		common++
	}
	for i := common; i < len(anc); i++ {
		p.openStack = append(p.openStack, &dirBuffer{dir: anc[i]})
	}
	return p.openStack[len(p.openStack)-1]
}

func (p *partitionRunState) popClosedDirs(ctx context.Context, nextRel string) error {
	isEOF := nextRel == ""
	for len(p.openStack) > 0 {
		top := p.openStack[len(p.openStack)-1]
		if !isEOF && isUnderDir(nextRel, top.dir) {
			break
		}
		p.openStack = p.openStack[:len(p.openStack)-1]

		if top.dir != "." {
			upper := top.dir + "0" // ASCII '/' + 1 == '0'
			if err := p.cursor.advanceBefore(ctx, upper, func(ex ExistingAsset) {
				p.recordSkippedRow(ex, top)
			}); err != nil {
				return fmt.Errorf("ingest: load existing asset page for library %d: %w", p.target.LibraryID, err)
			}
		} else {
			if err := p.cursor.drainAll(ctx, func(ex ExistingAsset) {
				p.recordSkippedRow(ex, top)
			}); err != nil {
				return fmt.Errorf("ingest: drain existing assets for library %d: %w", p.target.LibraryID, err)
			}
		}

		// Clean up open-ancestor sidecar prefetch caches once this directory closes.
		delete(p.parentSharedCache, top.dir)
		delete(p.seriesSharedCache, top.dir)
		delete(p.seasonPosterCache, top.dir)

		// Keep a season directory attached to its parent series directory while
		// within the partition budget so series-level sidecars (tvshow.nfo,
		// poster.jpg, seasonXX-poster.jpg) arrive naturally with zero extra Stat calls.
		_, isSeason := seasonFromDirName(cleanBase(top.dir))
		if !isEOF && isSeason && len(p.openStack) > 0 {
			parent := p.openStack[len(p.openStack)-1]
			if parent.dir != "." {
				if p.totalBuffered < p.scanner.cfg.PartitionSize {
					parent.closedSeasonChildren = append(parent.closedSeasonChildren, top)
					parent.observePath(top.maxRelPath)
					continue
				}
				// Mega-series exceeded partition budget: flush earlier closed seasons
				// first so readyDirs remains in lexical order and frees memory promptly.
				if len(parent.closedSeasonChildren) > 0 {
					for _, child := range parent.closedSeasonChildren {
						p.readyDirs = append(p.readyDirs, child)
						p.readyMediaCount += child.mediaCount
					}
					parent.closedSeasonChildren = nil
				}
			}
		}

		if len(top.closedSeasonChildren) > 0 {
			for _, child := range top.closedSeasonChildren {
				p.readyDirs = append(p.readyDirs, child)
				p.readyMediaCount += child.mediaCount
			}
			top.closedSeasonChildren = nil
		}
		if !top.isEmpty() || top.maxRelPath != "" {
			p.readyDirs = append(p.readyDirs, top)
			p.readyMediaCount += top.mediaCount
		}

		if !isEOF && (p.readyMediaCount >= p.scanner.cfg.PartitionSize || len(p.readyDirs) >= p.scanner.cfg.PartitionSize) {
			if err := p.flushReady(ctx); err != nil {
				return err
			}
		}
	}

	if isEOF && len(p.readyDirs) > 0 {
		return p.flushReady(ctx)
	}
	return nil
}

func (p *partitionRunState) statSidecarIfPresent(ctx context.Context, relPath string, kind uint8) (bufferedSidecar, bool, error) {
	entry, err := p.target.Backend.Stat(ctx, relPath)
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

func (p *partitionRunState) prefetchParentShared(ctx context.Context, parentDir string) ([]bufferedSidecar, error) {
	if p.parentSharedCache != nil {
		if cached, ok := p.parentSharedCache[parentDir]; ok {
			return cached, nil
		}
	}
	var found []bufferedSidecar
	for _, name := range parentSharedFilenames {
		sc, ok, err := p.statSidecarIfPresent(ctx, joinDirChild(parentDir, name), sidecarKindMetadata)
		if err != nil {
			return nil, err
		}
		if ok {
			found = append(found, sc)
		}
	}
	if p.parentSharedCache == nil {
		p.parentSharedCache = make(map[string][]bufferedSidecar)
	}
	p.parentSharedCache[parentDir] = found
	return found, nil
}

func (p *partitionRunState) prefetchSeriesShared(ctx context.Context, seriesDir string) ([]bufferedSidecar, error) {
	if p.seriesSharedCache != nil {
		if cached, ok := p.seriesSharedCache[seriesDir]; ok {
			return cached, nil
		}
	}
	var found []bufferedSidecar
	for _, name := range seriesMetaFilenames {
		sc, ok, err := p.statSidecarIfPresent(ctx, joinDirChild(seriesDir, name), sidecarKindMetadata)
		if err != nil {
			return nil, err
		}
		if ok {
			found = append(found, sc)
		}
	}
	for _, stem := range seriesArtStems {
		for _, ext := range artworkExts {
			sc, ok, err := p.statSidecarIfPresent(ctx, joinDirChild(seriesDir, stem+ext), sidecarKindArtwork)
			if err != nil {
				return nil, err
			}
			if ok {
				found = append(found, sc)
			}
		}
	}
	if p.seriesSharedCache == nil {
		p.seriesSharedCache = make(map[string][]bufferedSidecar)
	}
	p.seriesSharedCache[seriesDir] = found
	return found, nil
}

func (p *partitionRunState) prefetchSeasonPosters(ctx context.Context, seriesDir string, seasonNum int) ([]bufferedSidecar, error) {
	if p.seasonPosterCache != nil {
		if bySeason := p.seasonPosterCache[seriesDir]; bySeason != nil {
			if cached, ok := bySeason[seasonNum]; ok {
				return cached, nil
			}
		}
	}
	target := formatSeasonPosterTarget(seasonNum) + "-poster"
	var found []bufferedSidecar
	for _, ext := range artworkExts {
		sc, ok, err := p.statSidecarIfPresent(ctx, joinDirChild(seriesDir, target+ext), sidecarKindArtwork)
		if err != nil {
			return nil, err
		}
		if ok {
			found = append(found, sc)
		}
	}
	if p.seasonPosterCache == nil {
		p.seasonPosterCache = make(map[string]map[int][]bufferedSidecar)
	}
	bySeason := p.seasonPosterCache[seriesDir]
	if bySeason == nil {
		bySeason = make(map[int][]bufferedSidecar, 4)
		p.seasonPosterCache[seriesDir] = bySeason
	}
	bySeason[seasonNum] = found
	return found, nil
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

func (p *partitionRunState) buildPartitionSidecars(ctx context.Context, totalMedia int) (*sidecarIndex, error) {
	partSidecars := newSidecarIndex()
	for _, d := range p.readyDirs {
		for _, sc := range d.sidecars {
			addBufferedSidecar(partSidecars, nil, sc)
		}
	}
	if totalMedia == 0 {
		return partSidecars, nil
	}

	readySet := make(map[string]struct{}, len(p.readyDirs))
	for _, d := range p.readyDirs {
		readySet[d.dir] = struct{}{}
	}
	var openByDir map[string]*dirBuffer
	if len(p.openStack) > 0 {
		openByDir = make(map[string]*dirBuffer, len(p.openStack))
		for _, d := range p.openStack {
			openByDir[d.dir] = d
		}
	}

	// Ensure sidecars in a still-open (or out-of-prefix) parent directory are
	// visible to closed child directories being flushed now.
	var seenParentSidecars map[string]struct{}
	addParentSC := func(sc bufferedSidecar) {
		if seenParentSidecars == nil {
			seenParentSidecars = make(map[string]struct{}, 8)
		}
		addBufferedSidecar(partSidecars, seenParentSidecars, sc)
	}
	for _, d := range p.readyDirs {
		if d.mediaCount == 0 || d.dir == "." {
			continue
		}
		// Single-file prefix scans intentionally skip sibling/parent sidecar discovery.
		if p.cleanPrefix != "" && d.mediaCount == 1 {
			if (len(d.changed) == 1 && d.changed[0].relPath == p.cleanPrefix) ||
				(len(d.unchanged) == 1 && d.unchanged[0].RelPath == p.cleanPrefix) {
				continue
			}
		}
		parentDir := cleanDir(d.dir)
		if _, inReady := readySet[parentDir]; inReady {
			continue
		}
		if openParent := openByDir[parentDir]; openParent != nil {
			for _, sc := range openParent.sidecars {
				addParentSC(sc)
			}
		}
		seasonNum, isSeason := seasonFromDirName(cleanBase(d.dir))
		if isSeason && parentDir != "." {
			seriesSCs, err := p.prefetchSeriesShared(ctx, parentDir)
			if err != nil {
				return nil, err
			}
			for _, sc := range seriesSCs {
				addParentSC(sc)
			}
			seasonSCs, err := p.prefetchSeasonPosters(ctx, parentDir, seasonNum)
			if err != nil {
				return nil, err
			}
			for _, sc := range seasonSCs {
				addParentSC(sc)
			}
		} else {
			parentSCs, err := p.prefetchParentShared(ctx, parentDir)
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

func (p *partitionRunState) flushReady(ctx context.Context) error {
	if len(p.readyDirs) == 0 {
		return nil
	}

	var (
		totalMedia        int
		totalChanged      int
		totalLocalMissing int
	)
	for _, d := range p.readyDirs {
		totalMedia += d.mediaCount
		totalChanged += len(d.changed)
		totalLocalMissing += len(d.localMissing)
	}

	if len(p.enqueuedParents) > maxEnqueuedParentsCache {
		clear(p.enqueuedParents)
	}

	if totalMedia > 0 {
		partSidecars, err := p.buildPartitionSidecars(ctx, totalMedia)
		if err != nil {
			return err
		}
		var changedTasks []probeTask
		if totalChanged > 0 {
			changedTasks = make([]probeTask, 0, totalChanged)
			for _, d := range p.readyDirs {
				if len(d.changed) > 0 {
					changedTasks = append(changedTasks, d.changed...)
				}
			}
		}
		var localMissing []ExistingAsset
		if totalLocalMissing > 0 {
			localMissing = make([]ExistingAsset, 0, totalLocalMissing)
			for _, d := range p.readyDirs {
				if len(d.localMissing) > 0 {
					localMissing = append(localMissing, d.localMissing...)
				}
			}
		}

		if err := p.scanner.reconcilePartition(ctx, partitionPlan{
			target:          p.target,
			cleanPrefix:     p.cleanPrefix,
			libraryWasEmpty: p.libraryWasEmpty,
			relocRepo:       p.relocRepo,
			scopedRepo:      p.scopedRepo,
			changedTasks:    changedTasks,
			readyDirs:       p.readyDirs,
			localMissing:    localMissing,
			sidecars:        partSidecars,
			enqueuedParents: p.enqueuedParents,
			relocatedOld:    p.relocatedOld,
			stats:           p.stats,
			touchedItemIDs:  p.touchedItemIDs,
		}); err != nil {
			return err
		}
		p.stats.Partitions++
	}

	// Release partition buffers.
	p.totalBuffered -= totalMedia
	if p.totalBuffered < 0 {
		p.totalBuffered = 0
	}
	clear(p.readyDirs)
	p.readyDirs = p.readyDirs[:0]
	p.readyMediaCount = 0
	return nil
}

func (p *partitionRunState) classifyAndBufferMedia(ctx context.Context, dbuf *dirBuffer, entry storage.FileEntry, rel string) error {
	prev, found, err := p.cursor.seekExact(ctx, rel, func(ex ExistingAsset) {
		p.recordSkippedRow(ex, nil)
	})
	if err != nil {
		return fmt.Errorf("ingest: load existing asset page for library %d: %w", p.target.LibraryID, err)
	}
	dbuf.mediaCount++
	dbuf.observePath(rel)
	p.totalBuffered++

	if found && isUnchangedMedia(prev, entry, p.scanner.cfg.MtimeTolerance) {
		needsJobRecovery := p.scanner.queue != nil && p.tracksJobs && prev.JobsRevision < prev.MediaRevision
		if !needsJobRecovery {
			p.stats.UnchangedSkipped++
			if p.scanner.queue != nil {
				dbuf.unchanged = append(dbuf.unchanged, prev)
			}
			return nil
		}
		nextRev := max(prev.MediaRevision+1, int32(1))
		dbuf.changed = append(dbuf.changed, probeTask{
			entry:        entry,
			relPath:      rel,
			nextRevision: nextRev,
			fingerprint:  prev.Fingerprint,
			existsAtPath: true,
		})
		return nil
	}

	nextRev := int32(1)
	if found && prev.MediaRevision >= 1 {
		nextRev = prev.MediaRevision + 1
	}
	dbuf.changed = append(dbuf.changed, probeTask{
		entry:        entry,
		relPath:      rel,
		nextRevision: nextRev,
		existsAtPath: found,
	})
	return nil
}

func (s *Scanner) walkStorageOrdered(ctx context.Context, target LibraryTarget, visitEntry func(storage.FileEntry) error) error {
	if fsw, ok := target.Backend.(storage.FilteredStreamWalker); ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		walkOpts := storage.WalkOptions{
			NameFilter: isRelevantScanFilename,
			Workers:    s.cfg.WalkWorkers,
		}
		if err := fsw.WalkStreamFiltered(ctx, target.Prefix, walkOpts, visitEntry); err != nil {
			if errors.Is(err, ErrUnorderedWalk) || isContextError(err) {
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
			if errors.Is(err, ErrUnorderedWalk) || isContextError(err) {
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

func (s *Scanner) scanLibraryPartitioned(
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

	cursor := newPagedExistingCursor(s.repo, target.LibraryID, cleanPrefix, "", s.cfg.DBPageSize)
	libraryWasEmpty, err := cursor.isEmptyLibrary(ctx)
	if err != nil {
		return fmt.Errorf("ingest: load existing assets for library %d: %w", target.LibraryID, err)
	}

	relocatedOld := sharedRelocatedOld
	if relocatedOld == nil {
		relocatedOld = make(map[string]struct{})
	}
	var touchedItemIDs touchedItemSet

	state := &partitionRunState{
		scanner:         s,
		target:          target,
		cleanPrefix:     cleanPrefix,
		cursor:          cursor,
		libraryWasEmpty: libraryWasEmpty,
		canMarkMissing:  cleanPrefix == "",
		tracksJobs:      tracksJobs,
		relocRepo:       relocRepo,
		scopedRepo:      scopedRepo,
		stats:           stats,
		touchedItemIDs:  &touchedItemIDs,
		relocatedOld:    relocatedOld,
		enqueuedParents: make(map[string]struct{}),
	}
	defer state.missingCands.close()

	visitEntry := func(entry storage.FileEntry) error {
		if state.missingCands.err != nil {
			return state.missingCands.err
		}
		if entry.IsDir {
			return nil
		}
		stats.FilesVisited++
		rel := normalizeRelPath(entry.RelPath)
		if rel == "" {
			return nil
		}
		if state.lastWalkedPath != "" && rel < state.lastWalkedPath {
			return fmt.Errorf("%w: %q after %q", ErrUnorderedWalk, rel, state.lastWalkedPath)
		}
		state.lastWalkedPath = rel

		dir := cleanDir(rel)
		var dbuf *dirBuffer
		if n := len(state.openStack); n > 0 && state.openStack[n-1].dir == dir {
			dbuf = state.openStack[n-1]
		} else {
			if err := state.popClosedDirs(ctx, rel); err != nil {
				return err
			}
		}

		cls := classifyCleanPath(rel)
		if cls == scanFileNone {
			return nil
		}
		if dbuf == nil {
			dbuf = state.ensureDirStack(dir)
		}

		switch cls {
		case scanFileMedia:
			return state.classifyAndBufferMedia(ctx, dbuf, entry, rel)
		case scanFileSubtitle:
			dbuf.sidecars = append(dbuf.sidecars, bufferedSidecar{
				kind: sidecarKindSubtitle, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
			})
			dbuf.observePath(rel)
		case scanFileMetadata:
			dbuf.sidecars = append(dbuf.sidecars, bufferedSidecar{
				kind: sidecarKindMetadata, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
			})
			dbuf.observePath(rel)
		case scanFileArtwork:
			dbuf.sidecars = append(dbuf.sidecars, bufferedSidecar{
				kind: sidecarKindArtwork, relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS,
			})
			dbuf.observePath(rel)
		}
		return nil
	}

	// Stage 1: Ordered storage walk + merge-diff classification.
	if err := s.walkStorageOrdered(ctx, target, visitEntry); err != nil {
		return err
	}

	// EOF: close and flush all remaining open directories and drain remaining DB rows.
	if err := state.popClosedDirs(ctx, ""); err != nil {
		return err
	}
	if err := state.cursor.drainAll(ctx, func(ex ExistingAsset) {
		state.recordSkippedRow(ex, nil)
	}); err != nil {
		return fmt.Errorf("ingest: drain remaining existing assets for library %d: %w", target.LibraryID, err)
	}

	// Stage 3 tail: Non-destructive missing detection ONLY after a complete, uninterrupted
	// full library walk (Prefix == "" && stats.Errors == 0).
	if state.canMarkMissing && stats.Errors == 0 {
		err := state.missingCands.apply(ctx, relocatedOld, func(paths []string) error {
			marked, err := s.repo.MarkMissing(ctx, target.LibraryID, paths)
			stats.MarkedMissing += marked
			return err
		})
		if err != nil {
			return fmt.Errorf("ingest: mark missing for library %d: %w", target.LibraryID, err)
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
