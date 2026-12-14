package ingest

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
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

func dirAncestors(dir string) []string {
	if dir == "" || dir == "." {
		return []string{"."}
	}
	count := 2 + strings.Count(dir, "/")
	out := make([]string, 0, count)
	out = append(out, ".")
	for i := 0; i < len(dir); i++ {
		if dir[i] == '/' {
			out = append(out, dir[:i])
		}
	}
	out = append(out, dir)
	return out
}

func joinDirChild(dir, name string) string {
	if dir == "" || dir == "." {
		return name
	}
	return dir + "/" + name
}

var (
	parentSharedFilenames = []string{"tvshow.nfo", "series.goby.json"}
	seriesMetaFilenames   = []string{"tvshow.nfo", "series.goby.json", "metadata.goby.json"}
	seriesArtStems        = []string{"poster", "folder", "backdrop", "fanart"}
	artworkExts           = []string{".jpg", ".jpeg", ".png", ".webp"}
)

type partitionRunState struct {
	scanner          *Scanner
	target           LibraryTarget
	cleanPrefix      string
	cursor           *pagedExistingCursor
	libraryWasEmpty  bool
	resumed          bool
	canMarkMissing   bool
	tracksJobs       bool
	relocRepo        RelocationRepository
	scopedRepo       ScopedAssetRepository
	checkpointRepo   ScanCheckpointRepository
	stats            *ScanStats
	touchedItemIDs   *touchedItemSet
	relocatedOld     map[string]struct{}
	enqueuedParents  map[string]struct{}
	missingCands     missingPaths
	openStack        []*dirBuffer
	readyDirs        []*dirBuffer
	readyMediaCount  int
	totalBuffered    int
	lastWalkedPath   string
	lastSavedCursor  string
	unchangedSinceCP int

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
	exDir := path.Dir(ex.RelPath)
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
	anc := dirAncestors(dir)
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
		_, isSeason := seasonFromDirs([]string{path.Base(top.dir)})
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
			if err := p.flushReady(ctx, false); err != nil {
				return err
			}
		}
	}

	if isEOF && len(p.readyDirs) > 0 {
		return p.flushReady(ctx, true)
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
	if cached, ok := p.parentSharedCache[parentDir]; ok {
		return cached, nil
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
	p.parentSharedCache[parentDir] = found
	return found, nil
}

func (p *partitionRunState) prefetchSeriesShared(ctx context.Context, seriesDir string) ([]bufferedSidecar, error) {
	if cached, ok := p.seriesSharedCache[seriesDir]; ok {
		return cached, nil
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
	p.seriesSharedCache[seriesDir] = found
	return found, nil
}

func (p *partitionRunState) prefetchSeasonPosters(ctx context.Context, seriesDir string, seasonNum int) ([]bufferedSidecar, error) {
	bySeason := p.seasonPosterCache[seriesDir]
	if bySeason != nil {
		if cached, ok := bySeason[seasonNum]; ok {
			return cached, nil
		}
	}
	target := fmt.Sprintf("season%02d-poster", seasonNum)
	if seasonNum == 0 {
		target = "season-specials-poster"
	}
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

func (p *partitionRunState) canAdvanceCheckpoint() bool {
	for _, d := range p.openStack {
		if d.mediaCount > 0 || len(d.sidecars) > 0 || len(d.closedSeasonChildren) > 0 {
			return false
		}
	}
	return true
}

func (p *partitionRunState) flushReady(ctx context.Context, isEOF bool) error {
	if len(p.readyDirs) == 0 {
		return nil
	}

	readySet := make(map[string]struct{}, len(p.readyDirs))
	openByDir := make(map[string]*dirBuffer, len(p.openStack))
	for _, d := range p.openStack {
		openByDir[d.dir] = d
	}

	var (
		totalMedia        int
		totalChanged      int
		totalLocalMissing int
		maxFlushedPath    string
	)
	for _, d := range p.readyDirs {
		readySet[d.dir] = struct{}{}
		totalMedia += d.mediaCount
		totalChanged += len(d.changed)
		totalLocalMissing += len(d.localMissing)
		if d.maxRelPath > maxFlushedPath {
			maxFlushedPath = d.maxRelPath
		}
	}

	partSidecars := newSidecarIndex()
	for _, d := range p.readyDirs {
		for _, sc := range d.sidecars {
			addBufferedSidecar(partSidecars, nil, sc)
		}
	}

	// Ensure sidecars in a still-open (or out-of-prefix) parent directory are
	// visible to closed child directories being flushed now.
	if totalMedia > 0 {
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
			parentDir := path.Dir(d.dir)
			if _, inReady := readySet[parentDir]; inReady {
				continue
			}
			if openParent := openByDir[parentDir]; openParent != nil {
				for _, sc := range openParent.sidecars {
					addParentSC(sc)
				}
			}
			seasonNum, isSeason := seasonFromDirs([]string{path.Base(d.dir)})
			if isSeason && parentDir != "." {
				seriesSCs, err := p.prefetchSeriesShared(ctx, parentDir)
				if err != nil {
					return err
				}
				for _, sc := range seriesSCs {
					addParentSC(sc)
				}
				seasonSCs, err := p.prefetchSeasonPosters(ctx, parentDir, seasonNum)
				if err != nil {
					return err
				}
				for _, sc := range seasonSCs {
					addParentSC(sc)
				}
			} else {
				parentSCs, err := p.prefetchParentShared(ctx, parentDir)
				if err != nil {
					return err
				}
				for _, sc := range parentSCs {
					addParentSC(sc)
				}
			}
		}
	}
	partSidecars.finalize()

	if len(p.enqueuedParents) > maxEnqueuedParentsCache {
		clear(p.enqueuedParents)
	}

	var partMutated bool
	if totalMedia > 0 {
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

		mutated, err := p.scanner.reconcilePartitionDirs(
			ctx,
			p.target,
			p.cleanPrefix,
			p.libraryWasEmpty,
			p.relocRepo,
			p.scopedRepo,
			changedTasks,
			p.readyDirs,
			nil,
			localMissing,
			partSidecars,
			p.enqueuedParents,
			p.relocatedOld,
			p.stats,
			p.touchedItemIDs,
		)
		if err != nil {
			return err
		}
		partMutated = mutated
		p.stats.Partitions++
	}

	// Release partition buffers before saving the checkpoint cursor.
	p.totalBuffered -= totalMedia
	if p.totalBuffered < 0 {
		p.totalBuffered = 0
	}
	clear(p.readyDirs)
	p.readyDirs = p.readyDirs[:0]
	p.readyMediaCount = 0

	// Persist safe checkpoint cursor between committed partitions on full scans.
	if !isEOF && p.stats.Errors == 0 && p.cleanPrefix == "" && p.checkpointRepo != nil && maxFlushedPath != "" && maxFlushedPath > p.lastSavedCursor {
		if p.canAdvanceCheckpoint() && (partMutated || p.resumed || p.unchangedSinceCP >= unchangedCheckpointStride) {
			if err := p.checkpointRepo.SaveScanCursor(ctx, p.target.LibraryID, maxFlushedPath); err != nil {
				return fmt.Errorf("ingest: save scan cursor for library %d: %w", p.target.LibraryID, err)
			}
			p.lastSavedCursor = maxFlushedPath
			p.stats.ResumeCursor = maxFlushedPath
			p.unchangedSinceCP = 0
		}
	}

	return nil
}

func (s *Scanner) reconcilePartitionDirs(
	ctx context.Context,
	target LibraryTarget,
	cleanPrefix string,
	libraryWasEmpty bool,
	relocRepo RelocationRepository,
	scopedRepo ScopedAssetRepository,
	changedTasks []probeTask,
	readyDirs []*dirBuffer,
	unchanged []ExistingAsset,
	localMissing []ExistingAsset,
	sidecars *sidecarIndex,
	enqueuedParents map[string]struct{},
	relocatedOldPaths map[string]struct{},
	stats *ScanStats,
	touchedItemIDs *touchedItemSet,
) (bool, error) {
	mutated := false
	sortProbeTasksIfNeeded(changedTasks)

	// Phase 1.5: Bounded fingerprint-based move/rename relocation.
	if relocRepo != nil && !libraryWasEmpty && len(changedTasks) > 0 {
		localMissingPaths := make(map[string]struct{}, len(localMissing))
		missingBySize := make(map[int64]int, len(localMissing))
		missingByFPSize := make(map[fpSizeKey][]ExistingAsset, len(localMissing))
		for _, ex := range localMissing {
			if ex.Fingerprint == "" {
				continue
			}
			if _, already := relocatedOldPaths[ex.RelPath]; already {
				continue
			}
			localMissingPaths[ex.RelPath] = struct{}{}
			key := fpSizeKey{fingerprint: ex.Fingerprint, fileSize: ex.FileSize}
			missingByFPSize[key] = append(missingByFPSize[key], ex)
			missingBySize[ex.FileSize]++
		}

		needsCrossDirLookup := scopedRepo != nil
		candTaskIndices := make([]int, 0)
		for i, task := range changedTasks {
			if task.existsAtPath {
				continue
			}
			if needsCrossDirLookup || missingBySize[task.entry.Size] > 0 {
				candTaskIndices = append(candTaskIndices, i)
			}
		}

		if len(candTaskIndices) > 0 {
			type fpOutcome struct {
				fp   string
				size int64
				err  error
			}
			outcomes := make([]fpOutcome, len(candTaskIndices))
			workerCount := min(s.cfg.Workers, len(candTaskIndices))
			if workerCount < 1 {
				workerCount = 1
			}
			jobCh := make(chan int, len(candTaskIndices))
			for pos := range candTaskIndices {
				jobCh <- pos
			}
			close(jobCh)

			var fpWG sync.WaitGroup
			for w := 0; w < workerCount; w++ {
				fpWG.Add(1)
				go func() {
					defer fpWG.Done()
					for pos := range jobCh {
						if err := ctx.Err(); err != nil {
							outcomes[pos] = fpOutcome{err: err}
							continue
						}
						task := changedTasks[candTaskIndices[pos]]
						ra, size, openErr := target.Backend.OpenReaderAt(ctx, task.relPath)
						if openErr != nil {
							outcomes[pos] = fpOutcome{err: fmt.Errorf("ingest: open %s: %w", task.relPath, openErr)}
							continue
						}
						fp, fpErr := ComputeFingerprint(ra, size)
						_ = ra.Close()
						if fpErr != nil {
							outcomes[pos] = fpOutcome{err: fmt.Errorf("ingest: fingerprint %s: %w", task.relPath, fpErr)}
							continue
						}
						outcomes[pos] = fpOutcome{fp: fp, size: size}
					}
				}()
			}
			fpWG.Wait()

			if err := ctx.Err(); err != nil {
				return mutated, err
			}

			if needsCrossDirLookup {
				seenKeys := make(map[fpSizeKey]struct{}, len(candTaskIndices))
				lookupKeys := make([]FingerprintSizeKey, 0, len(candTaskIndices))
				for pos, taskIdx := range candTaskIndices {
					out := outcomes[pos]
					if out.err != nil || out.fp == "" || out.size != changedTasks[taskIdx].entry.Size {
						continue
					}
					k := fpSizeKey{fingerprint: out.fp, fileSize: out.size}
					if _, dup := seenKeys[k]; dup {
						continue
					}
					seenKeys[k] = struct{}{}
					lookupKeys = append(lookupKeys, FingerprintSizeKey{
						Fingerprint: out.fp,
						FileSize:    out.size,
					})
				}
				if len(lookupKeys) > 0 {
					extraCands, err := scopedRepo.LoadRelocationCandidates(ctx, target.LibraryID, lookupKeys)
					if err != nil {
						return mutated, fmt.Errorf("ingest: load relocation candidates for library %d: %w", target.LibraryID, err)
					}
					for _, cand := range extraCands {
						if cand.Fingerprint == "" {
							continue
						}
						if _, already := relocatedOldPaths[cand.RelPath]; already {
							continue
						}
						if _, inLocal := localMissingPaths[cand.RelPath]; inLocal {
							continue
						}
						k := fpSizeKey{fingerprint: cand.Fingerprint, fileSize: cand.FileSize}
						missingByFPSize[k] = append(missingByFPSize[k], cand)
						missingBySize[cand.FileSize]++
					}
				}
			}

			for key, cands := range missingByFPSize {
				if len(cands) > 1 {
					sort.Slice(cands, func(i, j int) bool {
						iMissing := cands[i].Status == "missing"
						jMissing := cands[j].Status == "missing"
						if iMissing != jMissing {
							return iMissing
						}
						if cands[i].AssetID != cands[j].AssetID {
							return cands[i].AssetID < cands[j].AssetID
						}
						return cands[i].RelPath < cands[j].RelPath
					})
					missingByFPSize[key] = cands
				}
			}

			candPosByTask := make(map[int]int, len(candTaskIndices))
			for pos, taskIdx := range candTaskIndices {
				candPosByTask[taskIdx] = pos
			}

			var relocations []RelocateRequest
			remainingTasks := changedTasks[:0]
			for idx, task := range changedTasks {
				if pos, isCand := candPosByTask[idx]; isCand {
					out := outcomes[pos]
					if out.err != nil {
						if isContextError(out.err) {
							return mutated, out.err
						}
						stats.Errors++
						continue
					}
					if out.size == task.entry.Size {
						key := fpSizeKey{fingerprint: out.fp, fileSize: out.size}
						cands := missingByFPSize[key]
						matchedIdx := -1
						for ci, cand := range cands {
							if cand.RelPath == task.relPath {
								continue
							}
							if !canRelocateAsset(target.Kind, cand.RelPath, task.relPath) {
								continue
							}
							_, confirmedLocalMissing := localMissingPaths[cand.RelPath]
							if cand.Status != "missing" && !confirmedLocalMissing {
								_, statErr := target.Backend.Stat(ctx, cand.RelPath)
								if statErr == nil {
									// Source path still exists on storage; treat as copy, not move.
									continue
								}
								if isContextError(statErr) {
									return mutated, statErr
								}
								if !isStorageNotFound(statErr) {
									// Cannot prove source disappeared (e.g. transient storage error).
									continue
								}
							}
							matchedIdx = ci
							break
						}
						if matchedIdx >= 0 {
							cand := cands[matchedIdx]
							missingByFPSize[key] = append(cands[:matchedIdx], cands[matchedIdx+1:]...)
							missingBySize[out.size]--
							relocatedOldPaths[cand.RelPath] = struct{}{}
							taskParsed := ParsePath(target.Kind, task.relPath)
							relocations = append(relocations, RelocateRequest{
								AssetID:    cand.AssetID,
								NewRelPath: task.relPath,
								MtimeNS:    task.entry.MtimeNS,
								ETag:       task.entry.ETag,
								SourceKey:  taskParsed.CanonicalKey,
							})
							continue
						}
					}
					task.fingerprint = out.fp
				}
				remainingTasks = append(remainingTasks, task)
			}
			clear(changedTasks[len(remainingTasks):])
			changedTasks = remainingTasks

			if len(relocations) > 0 {
				relocRecords, err := relocRepo.RelocateAssets(ctx, target.LibraryID, relocations)
				if err != nil {
					return mutated, fmt.Errorf("ingest: relocate assets for library %d: %w", target.LibraryID, err)
				}
				stats.Relocated += len(relocRecords)
				mutated = true
				for _, rec := range relocRecords {
					touchedItemIDs.add(rec.ItemID)
				}
			}
		}
	}

	// Attach matching local sidecars and compute workHasSidecar for this partition.
	workHasSidecar := make(map[string]bool)
	if !sidecars.isEmpty() && len(changedTasks) > 0 {
		attachRange := func(start, end int, localHasSidecar map[string]bool) {
			sc := newSidecarScratch()
			for i := start; i < end; i++ {
				if ctx.Err() != nil {
					return
				}
				var subDigest, metaDigest string
				changedTasks[i].sidecarSubtitles, _, subDigest = sidecars.matchSubtitlesWithScratch(changedTasks[i].relPath, sc)
				changedTasks[i].sidecarMetadata, changedTasks[i].sidecarPosters, changedTasks[i].sidecarBackdrops, _, metaDigest = sidecars.matchMediaSidecarsWithScratch(changedTasks[i].relPath, sc)
				changedTasks[i].sidecarDigest = formatCombinedSidecarDigest(metaDigest, subDigest)
				if len(changedTasks[i].sidecarMetadata) > 0 || len(changedTasks[i].sidecarPosters) > 0 || len(changedTasks[i].sidecarBackdrops) > 0 {
					parsed := ParsePath(target.Kind, changedTasks[i].relPath)
					changedTasks[i].parsed = &parsed
					localHasSidecar[parsed.CanonicalKey] = true
				}
			}
		}
		if len(changedTasks) >= 256 && s.cfg.Workers > 1 {
			workerCount := min(s.cfg.Workers, (len(changedTasks)+127)/128)
			localMaps := make([]map[string]bool, workerCount)
			chunkSize := (len(changedTasks) + workerCount - 1) / workerCount
			var attWG sync.WaitGroup
			for w := 0; w < workerCount; w++ {
				start := w * chunkSize
				if start >= len(changedTasks) {
					break
				}
				end := min(start+chunkSize, len(changedTasks))
				localMaps[w] = make(map[string]bool)
				attWG.Add(1)
				go func(st, en int, m map[string]bool) {
					defer attWG.Done()
					attachRange(st, en, m)
				}(start, end, localMaps[w])
			}
			attWG.Wait()
			for _, m := range localMaps {
				for k := range m {
					workHasSidecar[k] = true
				}
			}
		} else {
			attachRange(0, len(changedTasks), workHasSidecar)
		}
	}

	// Phase 2: Bounded worker pool probing and batched MVCC upserts.
	if len(changedTasks) > 0 {
		beforeUpserted := stats.Upserted
		if err := s.probeAndUpsert(ctx, target, changedTasks, sidecars, enqueuedParents, workHasSidecar, stats, touchedItemIDs); err != nil {
			return mutated, err
		}
		if stats.Upserted > beforeUpserted {
			mutated = true
		}
	}

	// Phase 2.5: Sidecar change detection for unchanged media files in this partition.
	hasUnchanged := len(unchanged) > 0
	if !hasUnchanged {
		for _, d := range readyDirs {
			if len(d.unchanged) > 0 {
				hasUnchanged = true
				break
			}
		}
	}
	if s.queue != nil && hasUnchanged {
		var sidecarJobs []jobs.EnqueueRequest
		var digestUpdates []SidecarDigestUpdate
		var sc *sidecarScratch
		if !sidecars.isEmpty() {
			sc = newSidecarScratch()
		}
		checkUnchanged := func(prev ExistingAsset) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			rel := prev.RelPath
			if prev.ItemID <= 0 {
				return nil
			}
			if cleanPrefix != "" && cleanPrefix == rel {
				return nil
			}
			if sidecars.isEmpty() {
				if prev.SidecarDigest == "" {
					return nil
				}
				if prev.AssetID > 0 {
					digestUpdates = append(digestUpdates, SidecarDigestUpdate{
						AssetID:       prev.AssetID,
						SidecarDigest: "",
					})
				}
				return nil
			}
			if sidecars.combinedDigestMatches(rel, prev.SidecarDigest, sc) {
				return nil
			}
			metaPaths, posterPaths, backdropPaths, maxMetaMtime, metaDigest := sidecars.matchMediaSidecarsWithScratch(rel, sc)
			subPaths, maxSubMtime, subDigest := sidecars.matchSubtitlesWithScratch(rel, sc)
			currentDigest := formatCombinedSidecarDigest(metaDigest, subDigest)
			if currentDigest == prev.SidecarDigest {
				return nil
			}

			prevMetaDigest, prevSubDigest, hasPrevDigest := parseCombinedSidecarDigest(prev.SidecarDigest)
			metaChanged := (hasPrevDigest && metaDigest != prevMetaDigest) || (!hasPrevDigest && maxMetaMtime > prev.MtimeNS)
			if metaChanged && (len(metaPaths) > 0 || len(posterPaths) > 0 || len(backdropPaths) > 0) {
				parsed := ParsePath(target.Kind, rel)
				metaKey := fmt.Sprintf("lib:%d:item:%d:sidecar:%s", target.LibraryID, prev.ItemID, metaDigest)
				sidecarJobs = append(sidecarJobs, jobs.EnqueueRequest{
					Kind:        jobs.KindSidecarImport,
					ResourceKey: metaKey,
					Priority:    priorityMetadataImport,
					Payload: MetadataImportPayload{
						LibraryID:         target.LibraryID,
						ItemID:            prev.ItemID,
						CanonicalKey:      parsed.CanonicalKey,
						Kind:              parsed.Kind,
						RelPath:           rel,
						SidecarMetadata:   metaPaths,
						SidecarPosters:    posterPaths,
						SidecarBackdrops:  backdropPaths,
						SidecarHintsKnown: true,
						ExternalIDs:       parsed.ExternalIDs,
						SeriesTitle:       parsed.SeriesTitle,
						ReleaseYear:       int(parsed.ReleaseYear),
						SeasonNumber:      parsed.SeasonNumber,
						EpisodeNumber:     parsed.EpisodeNumber,
					},
				})
			}

			subChanged := (hasPrevDigest && subDigest != prevSubDigest) || (!hasPrevDigest && maxSubMtime > prev.MtimeNS)
			if subChanged && len(subPaths) > 0 {
				rev := prev.MediaRevision
				if rev < 1 {
					rev = 1
				}
				subKey := fmt.Sprintf("lib:%d:asset:%s:sub:%s", target.LibraryID, rel, subDigest)
				sidecarJobs = append(sidecarJobs, jobs.EnqueueRequest{
					Kind:        jobs.KindSubtitleExtract,
					ResourceKey: subKey,
					Priority:    prioritySubtitleExtract,
					Payload: SubtitleExtractPayload{
						LibraryID:        target.LibraryID,
						ItemID:           prev.ItemID,
						AssetID:          prev.AssetID,
						RelPath:          rel,
						MediaRevision:    rev,
						SidecarSubtitles: subPaths,
					},
				})
			}

			if prev.AssetID > 0 {
				digestUpdates = append(digestUpdates, SidecarDigestUpdate{
					AssetID:       prev.AssetID,
					SidecarDigest: currentDigest,
				})
			}
			return nil
		}
		for _, prev := range unchanged {
			if err := checkUnchanged(prev); err != nil {
				return mutated, err
			}
		}
		for _, d := range readyDirs {
			for _, prev := range d.unchanged {
				if err := checkUnchanged(prev); err != nil {
					return mutated, err
				}
			}
		}

		if len(sidecarJobs) > 0 || len(digestUpdates) > 0 {
			mutated = true
			atomicDigestRepo, isAtomicDigest := s.repo.(AtomicSidecarDigestRepository)
			_, isTxQueue := s.queue.(jobs.TxBatchEnqueuer)
			if isAtomicDigest && isTxQueue {
				inserted, err := atomicDigestRepo.UpdateSidecarDigestsWithQueue(ctx, target.LibraryID, digestUpdates, s.queue, sidecarJobs)
				if err != nil {
					return mutated, fmt.Errorf("ingest: update sidecar digests and enqueue jobs for library %d: %w", target.LibraryID, err)
				}
				stats.JobsEnqueued += inserted
			} else {
				if len(sidecarJobs) > 0 {
					if err := s.enqueueJobs(ctx, target.LibraryID, sidecarJobs, stats); err != nil {
						return mutated, err
					}
				}
				if len(digestUpdates) > 0 {
					if digestRepo, ok := s.repo.(SidecarDigestRepository); ok {
						if err := digestRepo.UpdateSidecarDigests(ctx, target.LibraryID, digestUpdates); err != nil {
							return mutated, fmt.Errorf("ingest: update sidecar digests for library %d: %w", target.LibraryID, err)
						}
					}
				}
			}
		}
	}

	return mutated, nil
}

func (s *Scanner) scanLibraryPartitioned(
	ctx context.Context,
	target LibraryTarget,
	cleanPrefix string,
	stats *ScanStats,
	sharedRelocatedOld map[string]struct{},
	publishEvents bool,
) error {
	cpRepo, hasCheckpoint := s.repo.(ScanCheckpointRepository)
	relocRepo, _ := s.repo.(RelocationRepository)
	scopedRepo, _ := s.repo.(ScopedAssetRepository)
	_, tracksJobs := s.repo.(JobSyncRepository)

	resumeCursor := ""
	if cleanPrefix == "" && hasCheckpoint {
		if target.ResetCursor {
			if err := cpRepo.SaveScanCursor(ctx, target.LibraryID, ""); err != nil {
				return fmt.Errorf("ingest: reset scan cursor for library %d: %w", target.LibraryID, err)
			}
		} else {
			saved, err := cpRepo.LoadScanCursor(ctx, target.LibraryID)
			if err != nil {
				return fmt.Errorf("ingest: load scan cursor for library %d: %w", target.LibraryID, err)
			}
			resumeCursor = normalizeRelPath(saved)
		}
	}

	resumed := resumeCursor != ""
	stats.Resumed = resumed
	stats.ResumeCursor = resumeCursor

	cursor := newPagedExistingCursor(s.repo, target.LibraryID, cleanPrefix, resumeCursor, s.cfg.DBPageSize)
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
		scanner:           s,
		target:            target,
		cleanPrefix:       cleanPrefix,
		cursor:            cursor,
		libraryWasEmpty:   libraryWasEmpty,
		resumed:           resumed,
		canMarkMissing:    cleanPrefix == "" && !resumed,
		tracksJobs:        tracksJobs,
		relocRepo:         relocRepo,
		scopedRepo:        scopedRepo,
		checkpointRepo:    cpRepo,
		stats:             stats,
		touchedItemIDs:    &touchedItemIDs,
		relocatedOld:      relocatedOld,
		enqueuedParents:   make(map[string]struct{}),
		lastSavedCursor:   resumeCursor,
		parentSharedCache: make(map[string][]bufferedSidecar),
		seriesSharedCache: make(map[string][]bufferedSidecar),
		seasonPosterCache: make(map[string]map[int][]bufferedSidecar),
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

		if err := state.popClosedDirs(ctx, rel); err != nil {
			return err
		}

		dir := path.Dir(rel)
		switch {
		case IsMediaFile(rel):
			prev, found, err := state.cursor.seekExact(ctx, rel, func(ex ExistingAsset) {
				state.recordSkippedRow(ex, nil)
			})
			if err != nil {
				return fmt.Errorf("ingest: load existing asset page for library %d: %w", target.LibraryID, err)
			}
			dbuf := state.ensureDirStack(dir)
			dbuf.mediaCount++
			dbuf.observePath(rel)
			state.totalBuffered++
			if found && isUnchangedMedia(prev, entry, s.cfg.MtimeTolerance) {
				needsJobRecovery := s.queue != nil && tracksJobs && prev.JobsRevision < prev.MediaRevision
				if !needsJobRecovery {
					stats.UnchangedSkipped++
					state.unchangedSinceCP++
					if s.queue != nil {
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

		case IsSubtitleSidecar(rel):
			dbuf := state.ensureDirStack(dir)
			dbuf.sidecars = append(dbuf.sidecars, bufferedSidecar{
				kind:    sidecarKindSubtitle,
				relPath: rel,
				size:    entry.Size,
				mtimeNS: entry.MtimeNS,
			})
			dbuf.observePath(rel)

		case IsMetadataSidecar(rel):
			dbuf := state.ensureDirStack(dir)
			dbuf.sidecars = append(dbuf.sidecars, bufferedSidecar{
				kind:    sidecarKindMetadata,
				relPath: rel,
				size:    entry.Size,
				mtimeNS: entry.MtimeNS,
			})
			dbuf.observePath(rel)

		case IsArtworkSidecar(rel):
			dbuf := state.ensureDirStack(dir)
			dbuf.sidecars = append(dbuf.sidecars, bufferedSidecar{
				kind:    sidecarKindArtwork,
				relPath: rel,
				size:    entry.Size,
				mtimeNS: entry.MtimeNS,
			})
			dbuf.observePath(rel)
		}
		return nil
	}

	// Phase 1: Walk storage. When resuming from a persisted checkpoint cursor,
	// use Backend.Walk(ctx, "", resumeCursor, ...) so POSIX/S3/Memory backends
	// prune/skip already-committed partitions before the cursor.
	if resumed {
		walkCursor := resumeCursor
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			page, err := target.Backend.Walk(ctx, "", walkCursor, s.cfg.WalkPageSize)
			if err != nil {
				return fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
			}
			for _, entry := range page.Entries {
				if err := visitEntry(entry); err != nil {
					return err
				}
			}
			if page.Done || page.NextCursor == "" {
				break
			}
			if page.NextCursor <= walkCursor {
				return fmt.Errorf("ingest: non-advancing walk cursor %q after %q", page.NextCursor, walkCursor)
			}
			walkCursor = page.NextCursor
		}
	} else if fsw, ok := target.Backend.(storage.FilteredStreamWalker); ok {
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
	} else if sw, ok := target.Backend.(storage.StreamWalker); ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sw.WalkStream(ctx, target.Prefix, visitEntry); err != nil {
			if errors.Is(err, ErrUnorderedWalk) || isContextError(err) {
				return err
			}
			return fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
		}
	} else {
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
				break
			}
			if page.NextCursor <= walkCursor {
				return fmt.Errorf("ingest: non-advancing walk cursor %q after %q", page.NextCursor, walkCursor)
			}
			walkCursor = page.NextCursor
		}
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

	// Phase 3: Non-destructive missing detection ONLY after a complete, uninterrupted
	// full library walk (Prefix == "" && !resumed).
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

	// Clear persisted checkpoint once the pass reaches EOF cleanly.
	if cleanPrefix == "" && hasCheckpoint && (resumed || state.lastSavedCursor != "") {
		if err := cpRepo.SaveScanCursor(ctx, target.LibraryID, ""); err != nil {
			return fmt.Errorf("ingest: clear scan cursor for library %d: %w", target.LibraryID, err)
		}
	}
	stats.ResumeCursor = ""

	if publishEvents {
		s.finalizeScanStatsAndNotify(ctx, target.LibraryID, stats, &touchedItemIDs)
	} else if !touchedItemIDs.overflow && len(touchedItemIDs.ids) > 0 {
		for id := range touchedItemIDs.ids {
			stats.ItemIDs = append(stats.ItemIDs, id)
		}
	}
	return nil
}

// ScanDelta applies an optional trusted incremental set of changed and deleted
// paths without walking or loading the full library.
//
// Changed paths are reconciled first so cross-directory moves (reported as both
// a changed destination path and deleted source path) preserve media_assets.id
// via fingerprint relocation. Every deleted path is verified absent against
// target.Backend.Stat before any active asset is marked missing.
func (s *Scanner) ScanDelta(ctx context.Context, target DeltaTarget) (stats ScanStats, err error) {
	start := time.Now()
	stats = ScanStats{LibraryID: target.LibraryID}
	defer func() {
		stats.Duration = time.Since(start)
	}()

	if s == nil || s.repo == nil {
		return stats, errors.New("ingest: scanner repository is nil")
	}
	if target.Backend == nil {
		return stats, errors.New("ingest: library storage backend is nil")
	}
	if len(target.ChangedPaths) == 0 && len(target.DeletedPaths) == 0 {
		return stats, nil
	}

	if s.libSem != nil {
		select {
		case s.libSem <- struct{}{}:
			defer func() { <-s.libSem }()
		case <-ctx.Done():
			return stats, ctx.Err()
		}
	}

	changedPaths, err := cleanDeltaPaths(target.ChangedPaths)
	if err != nil {
		return stats, fmt.Errorf("ingest: invalid changed path: %w", err)
	}
	deletedPaths, err := cleanDeltaPaths(target.DeletedPaths)
	if err != nil {
		return stats, fmt.Errorf("ingest: invalid deleted path: %w", err)
	}
	if len(changedPaths) == 0 && len(deletedPaths) == 0 {
		return stats, nil
	}

	deletedSet := make(map[string]struct{}, len(deletedPaths))
	for _, p := range deletedPaths {
		deletedSet[p] = struct{}{}
	}

	var (
		dirPrefixes    []string
		rootMediaPaths []string
		rootSidecars   []bufferedSidecar
	)
	for _, p := range changedPaths {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		entry, statErr := target.Backend.Stat(ctx, p)
		if statErr != nil {
			if isContextError(statErr) {
				return stats, statErr
			}
			if isStorageNotFound(statErr) {
				deletedSet[p] = struct{}{}
				if IsSidecarFile(p) {
					if dir := path.Dir(p); dir != "." && dir != "" {
						dirPrefixes = append(dirPrefixes, dir)
					}
				}
				continue
			}
			stats.Errors++
			continue
		}
		if entry.IsDir {
			dirPrefixes = append(dirPrefixes, p)
			continue
		}
		dir := path.Dir(p)
		if dir != "." && dir != "" {
			dirPrefixes = append(dirPrefixes, dir)
			continue
		}
		switch {
		case IsMediaFile(p):
			rootMediaPaths = append(rootMediaPaths, p)
		case IsSubtitleSidecar(p):
			rootSidecars = append(rootSidecars, bufferedSidecar{kind: sidecarKindSubtitle, relPath: p, size: entry.Size, mtimeNS: entry.MtimeNS})
		case IsMetadataSidecar(p):
			rootSidecars = append(rootSidecars, bufferedSidecar{kind: sidecarKindMetadata, relPath: p, size: entry.Size, mtimeNS: entry.MtimeNS})
		case IsArtworkSidecar(p):
			rootSidecars = append(rootSidecars, bufferedSidecar{kind: sidecarKindArtwork, relPath: p, size: entry.Size, mtimeNS: entry.MtimeNS})
		}
	}

	dirPrefixes = collapseNestedPrefixes(dirPrefixes)
	relocatedOld := make(map[string]struct{})
	var touchedItemIDs touchedItemSet

	runPrefixScan := func(prefix string) error {
		subStats := ScanStats{LibraryID: target.LibraryID}
		lt := LibraryTarget{
			LibraryID: target.LibraryID,
			Kind:      target.Kind,
			Prefix:    prefix,
			Backend:   target.Backend,
		}
		if err := s.scanLibraryPartitioned(ctx, lt, prefix, &subStats, relocatedOld, false); err != nil {
			return err
		}
		mergeSubScanStats(&stats, &touchedItemIDs, subStats)
		return nil
	}

	// Phase A+B: Reconcile changed directories first so cross-directory moves
	// relocate existing asset IDs before deletions are processed.
	for _, prefix := range dirPrefixes {
		if err := runPrefixScan(prefix); err != nil {
			return stats, err
		}
	}

	// Reconcile any media files located directly at the library root without
	// walking the entire root tree.
	if len(rootMediaPaths) > 0 {
		if err := s.reconcileRootDeltaMedia(ctx, target, rootMediaPaths, rootSidecars, relocatedOld, &stats, &touchedItemIDs); err != nil {
			return stats, err
		}
	}

	// Phase C: Verify every deleted path is genuinely absent on storage before
	// marking any active asset missing.
	if len(deletedSet) > 0 {
		sortedDeleted := make([]string, 0, len(deletedSet))
		for p := range deletedSet {
			sortedDeleted = append(sortedDeleted, p)
		}
		sort.Strings(sortedDeleted)

		var (
			confirmedMissing []string
			refreshSidecarDs []string
		)
		seenMissing := make(map[string]struct{})
		addMissing := func(rel string) {
			if _, reloc := relocatedOld[rel]; reloc {
				return
			}
			if _, dup := seenMissing[rel]; dup {
				return
			}
			seenMissing[rel] = struct{}{}
			confirmedMissing = append(confirmedMissing, rel)
		}

		for _, d := range sortedDeleted {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			if _, reloc := relocatedOld[d]; reloc {
				continue
			}
			_, statErr := target.Backend.Stat(ctx, d)
			if statErr == nil {
				// Path still exists on storage; ignore stale delete notification.
				continue
			}
			if isContextError(statErr) {
				return stats, statErr
			}
			if !isStorageNotFound(statErr) {
				// Transient storage error; cannot prove deletion.
				stats.Errors++
				continue
			}

			switch {
			case IsSidecarFile(d):
				if dir := path.Dir(d); dir != "." && dir != "" && !prefixCoveredBy(dir, dirPrefixes) {
					refreshSidecarDs = append(refreshSidecarDs, dir)
				}
			case IsMediaFile(d):
				addMissing(d)
			default:
				// Deleted directory (or non-media prefix): enumerate persisted active
				// assets under this prefix in bounded pages.
				if err := s.collectActiveAssetsUnderPrefix(ctx, target.LibraryID, d, func(rel string) error {
					// Object stores need not have directory objects. A missing
					// prefix marker says nothing about the actual children.
					_, err := target.Backend.Stat(ctx, rel)
					if isStorageNotFound(err) {
						addMissing(rel)
						return nil
					}
					return err
				}); err != nil {
					return stats, fmt.Errorf("ingest: load deleted prefix %q for library %d: %w", d, target.LibraryID, err)
				}
			}
		}

		// Reconcile directories where a sidecar was deleted so sidecar_digest updates.
		for _, dir := range collapseNestedPrefixes(refreshSidecarDs) {
			entry, statErr := target.Backend.Stat(ctx, dir)
			if statErr != nil || !entry.IsDir {
				continue
			}
			if err := runPrefixScan(dir); err != nil {
				return stats, err
			}
		}

		if len(confirmedMissing) > 0 {
			sort.Strings(confirmedMissing)
			marked, err := s.repo.MarkMissing(ctx, target.LibraryID, confirmedMissing)
			if err != nil {
				return stats, fmt.Errorf("ingest: mark missing for library %d: %w", target.LibraryID, err)
			}
			stats.MarkedMissing += marked
		}
	}

	s.finalizeScanStatsAndNotify(ctx, target.LibraryID, &stats, &touchedItemIDs)
	return stats, nil
}

func (s *Scanner) reconcileRootDeltaMedia(
	ctx context.Context,
	target DeltaTarget,
	rootMediaPaths []string,
	rootSidecars []bufferedSidecar,
	relocatedOld map[string]struct{},
	stats *ScanStats,
	touchedItemIDs *touchedItemSet,
) error {
	sort.Strings(rootMediaPaths)
	relocRepo, _ := s.repo.(RelocationRepository)
	scopedRepo, _ := s.repo.(ScopedAssetRepository)
	_, tracksJobs := s.repo.(JobSyncRepository)

	partSidecars := newSidecarIndex()
	for _, sc := range rootSidecars {
		addBufferedSidecar(partSidecars, nil, sc)
	}
	partSidecars.finalize()

	var (
		changedTasks []probeTask
		unchanged    []ExistingAsset
	)
	for _, rel := range rootMediaPaths {
		entry, err := target.Backend.Stat(ctx, rel)
		if err != nil {
			if isContextError(err) {
				return err
			}
			if !isStorageNotFound(err) {
				stats.Errors++
			}
			continue
		}
		stats.FilesVisited++
		prev, hasPrev, err := s.loadSingleExistingAsset(ctx, target.LibraryID, rel)
		if err != nil {
			return fmt.Errorf("ingest: load existing asset %q for library %d: %w", rel, target.LibraryID, err)
		}
		if hasPrev && isUnchangedMedia(prev, entry, s.cfg.MtimeTolerance) {
			needsJobRecovery := s.queue != nil && tracksJobs && prev.JobsRevision < prev.MediaRevision
			if !needsJobRecovery {
				stats.UnchangedSkipped++
				if s.queue != nil && !partSidecars.isEmpty() {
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
		if hasPrev && prev.MediaRevision >= 1 {
			nextRev = prev.MediaRevision + 1
		}
		changedTasks = append(changedTasks, probeTask{
			entry:        entry,
			relPath:      rel,
			nextRevision: nextRev,
			existsAtPath: hasPrev,
		})
	}

	lt := LibraryTarget{
		LibraryID: target.LibraryID,
		Kind:      target.Kind,
		Backend:   target.Backend,
	}
	enqueuedParents := make(map[string]struct{})
	if _, err := s.reconcilePartitionDirs(
		ctx,
		lt,
		"",
		false,
		relocRepo,
		scopedRepo,
		changedTasks,
		nil,
		unchanged,
		nil,
		partSidecars,
		enqueuedParents,
		relocatedOld,
		stats,
		touchedItemIDs,
	); err != nil {
		return err
	}
	if len(changedTasks) > 0 || len(unchanged) > 0 {
		stats.Partitions++
	}
	return nil
}

func (s *Scanner) loadSingleExistingAsset(ctx context.Context, libraryID int64, relPath string) (ExistingAsset, bool, error) {
	page, err := s.repo.LoadExistingAssetsPage(ctx, libraryID, relPath, "", 1)
	if err != nil || len(page.Assets) == 0 || page.Assets[0].RelPath != relPath {
		return ExistingAsset{}, false, err
	}
	return page.Assets[0], true, nil
}

func (s *Scanner) collectActiveAssetsUnderPrefix(ctx context.Context, libraryID int64, prefix string, fn func(string) error) error {
	cursor := newPagedExistingCursor(s.repo, libraryID, prefix, "", s.cfg.DBPageSize)
	for {
		row, ok, err := cursor.peek(ctx)
		if err != nil || !ok {
			return err
		}
		if isAssetActive(row.Status) {
			if err := fn(row.RelPath); err != nil {
				return err
			}
		}
		cursor.advance()
	}
}

func cleanDeltaPaths(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" {
			continue
		}
		clean, err := storage.CleanRelPath(trimmed)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	sort.Strings(out)
	return out, nil
}

func collapseNestedPrefixes(prefixes []string) []string {
	if len(prefixes) <= 1 {
		return prefixes
	}
	sort.Strings(prefixes)
	kept := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		if len(kept) > 0 && matchesRelPathPrefix(p, kept[len(kept)-1]) {
			continue
		}
		kept = append(kept, p)
	}
	return kept
}

func prefixCoveredBy(dir string, prefixes []string) bool {
	for _, p := range prefixes {
		if matchesRelPathPrefix(dir, p) {
			return true
		}
	}
	return false
}

func mergeSubScanStats(dst *ScanStats, touched *touchedItemSet, sub ScanStats) {
	dst.FilesVisited += sub.FilesVisited
	dst.UnchangedSkipped += sub.UnchangedSkipped
	dst.Probed += sub.Probed
	dst.PendingProbe += sub.PendingProbe
	dst.Upserted += sub.Upserted
	dst.Relocated += sub.Relocated
	dst.MarkedMissing += sub.MarkedMissing
	dst.Errors += sub.Errors
	dst.JobsEnqueued += sub.JobsEnqueued
	dst.Partitions += sub.Partitions
	if len(sub.ItemIDs) == 0 && (sub.Upserted > 0 || sub.Relocated > 0) {
		touched.overflow = true
		touched.ids = nil
		return
	}
	for _, id := range sub.ItemIDs {
		touched.add(id)
	}
}
