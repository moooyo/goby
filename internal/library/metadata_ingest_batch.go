package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/primaryio"
)

const (
	localMetadataIngestBatchSize  = 16
	localArtworkBatchMaxOpenFiles = 64
)

type preparedNFOBatchItem struct {
	target        metadataIngestTarget
	path          string
	directoryPath string
	candidates    []string
	kind          string
	directoryInfo os.FileInfo
	observation   localNFOObservation
	proof         nfoIngestProof
	local         localMetadata
	source        nfoRecoveryBinding
	trusted       bool
	index         int
	parentIndex   int
	name          string
	sortName      string
	overview      string
	pairSource    episodePairSource
	binding       *episodePairBinding
}

// importLocalMetadataNFOBatch observes, parses, publishes, and proves a bounded
// chunk of clean NFO targets sharing one library root in a single owned
// transaction. Any invalid source, parse error, recovery handoff, or uncertain
// storage change rolls back and returns ok=false so the caller falls back to
// per-item execution with full retry and warning fidelity.
func (s *Store) importLocalMetadataNFOBatch(ctx context.Context, grant *internalTaskSourceGrant,
	library Library, targets []metadataIngestTarget) (processed int, updated int, ok bool, resultErr error) {
	if len(targets) <= 1 || !EffectiveLibraryOptions(library).EnableLocalMetadata {
		return 0, 0, false, nil
	}
	rootID := targets[0].rootID
	row, exists := grant.roots[rootID]
	if !exists {
		return 0, 0, false, nil
	}
	items := make([]preparedNFOBatchItem, 0, len(targets))
	releases := make([]func(), 0, len(targets))
	var retired <-chan struct{}
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releaseAfterSourceOperationRetires(retired, releases[i])
		}
	}()
	skipped := 0
	for _, target := range targets {
		if target.rootID != rootID {
			return 0, 0, false, nil
		}
		path, valid := target.sourcePath(row.root)
		if !valid {
			return 0, 0, false, nil
		}
		candidates, kind := target.nfoCandidates(path)
		if kind == "" {
			return 0, 0, false, nil
		}
		dirPath := target.directoryPath()
		release, admitted := s.backdropExecution.beginWork(localBackdropWorkScope{
			itemID: target.id, directory: filepath.Join(row.root.path, dirPath), inode: target.request.directoryIdentity,
		})
		if !admitted {
			skipped++
			continue
		}
		releases = append(releases, release)
		items = append(items, preparedNFOBatchItem{
			target:        target,
			path:          path,
			directoryPath: dirPath,
			candidates:    candidates,
			kind:          kind,
		})
	}
	if len(items) <= 1 {
		return 0, 0, false, nil
	}
	operation, err := s.preparePrimaryRootIO(ctx, []mediaSourceRootHint{{root: row.root, bindingRevision: row.revision}})
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}
	retired = operation.handle.state.done
	var lease *libraryRootLease
	var opened *os.Root
	defer func() {
		cleanup := operation.Context(ctx)
		if opened != nil {
			resultErr = errors.Join(resultErr, closeDirectoryPrimaryRoot(cleanup, opened))
		}
		if lease != nil {
			resultErr = errors.Join(resultErr, closeDirectoryPrimaryResource(cleanup, lease.Close))
		}
		resultErr = errors.Join(resultErr, operation.Close())
	}()

	// Group observation order by directory so sibling episodes share one openRegisteredRoot.
	dirOrder := make([]int, len(items))
	for i := range dirOrder {
		dirOrder[i] = i
	}
	sort.SliceStable(dirOrder, func(i, j int) bool {
		return items[dirOrder[i]].directoryPath < items[dirOrder[j]].directoryPath
	})

	var rootIdentity string
	useRecovery := scanIngestVideoLibrary(library) && s.nfoRecoveryWritable(row.root)
	if err := operation.Run(ctx, row.root.id, primaryio.Background, func(work context.Context) (readErr error) {
		var err error
		lease, err = s.leaseLibraryRootContext(work, row.root)
		if err != nil {
			return err
		}
		opened, err = lease.Open()
		if err != nil {
			return err
		}
		info, err := opened.Stat(".")
		if err != nil {
			return errors.Join(errMetadataIngestChanged, err)
		}
		rootIdentity = fileIdentity(info)
		var currentDirPath string
		var currentDir *os.Root
		closeCurrentDir := func() error {
			if currentDir == nil {
				return nil
			}
			d := currentDir
			currentDir = nil
			return closeDirectoryPrimaryRoot(work, d)
		}
		defer func() { readErr = errors.Join(readErr, closeCurrentDir()) }()
		for _, idx := range dirOrder {
			if err := work.Err(); err != nil {
				return err
			}
			item := &items[idx]
			if currentDir == nil || item.directoryPath != currentDirPath {
				if err := closeCurrentDir(); err != nil {
					return err
				}
				d, err := openRegisteredRoot(opened, item.directoryPath)
				if err != nil {
					return errors.Join(errMetadataIngestChanged, err)
				}
				currentDir = d
				currentDirPath = item.directoryPath
			}
			dirInfo, err := currentDir.Stat(".")
			if err != nil || dirInfo == nil || !samePersistedFileIdentity(dirInfo, item.target.request.directoryIdentity) {
				return errors.Join(errMetadataIngestChanged, err)
			}
			if !item.target.folder {
				file, err := currentDir.Lstat(filepath.Base(item.path))
				if err != nil || !item.target.matchesFile(file) {
					return errors.Join(errMetadataIngestChanged, err)
				}
			}
			var obs localNFOObservation
			var proof nfoIngestProof
			if useRecovery {
				obs, proof, err = observeNFORecoveryCandidate(work, currentDir, item.directoryPath, item.candidates, item.path, item.target.kind, item.target.folder)
			} else {
				obs, proof, err = observeMetadataIngestNFO(work, currentDir, item.directoryPath, item.candidates)
			}
			if err != nil {
				return err
			}
			item.directoryInfo = dirInfo
			item.observation = obs
			item.proof = proof
		}
		return work.Err()
	}); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}

	state := &scanState{store: s, library: library, root: row.root, opened: opened,
		scanAuxiliaryContext: scanAuxiliaryContext{imageInspection: &s.imageInspection}}
	type seasonBindingKey struct {
		seasonID string
		dir      string
		season   int
	}
	seasonBindings := make(map[seasonBindingKey]*episodePairBinding)
	for i := range items {
		item := &items[i]
		if item.target.kind == "Episode" {
			file := episodePairFile{Identity: item.target.fileIdentity, Size: item.target.fileSize,
				ModifiedNS: item.target.modified.UnixNano(), ChangeNS: item.target.changeNS}
			item.pairSource = newEpisodePairSource(row, item.path, item.target.parentID, rootIdentity, item.target.request, file)
			key := seasonBindingKey{
				seasonID: item.pairSource.binding.SeasonID,
				dir:      filepath.Dir(item.pairSource.path),
				season:   item.pairSource.binding.Numbers.Season,
			}
			if cached, found := seasonBindings[key]; found {
				if cached != nil {
					copied := *cached
					copied.Numbers = item.pairSource.binding.Numbers
					copied.File = item.pairSource.binding.File
					item.binding = &copied
				}
			} else {
				binding, err := item.pairSource.readBinding(ctx, s.pool, false)
				if err != nil {
					if ctx.Err() != nil {
						return 0, 0, false, ctx.Err()
					}
					return 0, 0, false, nil
				}
				seasonBindings[key] = binding
				item.binding = binding
			}
		}
		local, parseErr := parseObservedNFO(item.observation, item.kind, item.binding)
		if parseErr != nil {
			// Fall back to single-item path so NFO recovery/handoff runs with exact isolation.
			return 0, 0, false, nil
		}
		item.local = local
		item.source = nfoRecoveryBinding{item.target.request.directoryIdentity, rootIdentity, item.observation.path, item.target.changeNS}
		item.trusted = item.source.valid() && (item.target.folder || item.source.changeNS > 0) && item.proof.recoveryDirectory != nil &&
			trustedNFORecoveryDocument(item.path, item.target.folder, item.target.kind, item.target.request, local, item.observation.data)
		if !item.trusted {
			item.proof.recoveryDirectory = nil
		}
		idx, parentIdx := item.target.request.index, item.target.request.parentIndex
		if item.target.kind == "Episode" {
			item.local, idx, parentIdx = state.episodeNumbering(item.local, idx, parentIdx, item.target.request.parentDefined)
		} else {
			item.local = state.seasonNumbering(item.local, item.target.kind, idx)
		}
		item.index, item.parentIndex = idx, parentIdx
		base := filepath.Base(filepath.FromSlash(item.target.relative))
		if item.target.relative == tvRootSeriesPath {
			base = filepath.Base(row.root.path)
		} else if !item.target.folder {
			base = strings.TrimSuffix(base, filepath.Ext(base))
		}
		item.name, item.sortName, item.overview = describeFromLocal(cleanName(base), item.local)
	}

	// Lock items in deterministic item_id ascending order.
	lockOrder := make([]int, len(items))
	for i := range lockOrder {
		lockOrder[i] = i
	}
	sort.Slice(lockOrder, func(i, j int) bool {
		return items[lockOrder[i]].target.id < items[lockOrder[j]].target.id
	})

	var proofWorkers sync.WaitGroup
	defer proofWorkers.Wait()
	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}
	committed := false
	defer func() {
		if !committed {
			resultErr = errors.Join(resultErr, rollbackSidecarTransaction(tx, resultErr))
		}
	}()
	if err := s.checkMetadataIngestScope(ctx, tx, grant, library, row); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}

	// Lock and verify all targets + read existing local_metadata and recovery row presence in one pgx.Batch.
	lockQuery := metadataIngestTargetLock
	lockBatch := &pgx.Batch{}
	for _, idx := range lockOrder {
		t := items[idx].target
		lockBatch.Queue(lockQuery, library.ID, t.id, t.jobID)
		lockBatch.Queue(`SELECT local_metadata,local_metadata_hash,local_metadata_path,parent_index_number,
			(EXISTS(SELECT 1 FROM local_nfo_recovery_work WHERE item_id=$1)
			 OR EXISTS(SELECT 1 FROM local_nfo_recovery_sources WHERE item_id=$1))
			FROM items WHERE id=$1`, t.id)
	}
	type existingLocal struct {
		raw              []byte
		hash, path       string
		currentParentIdx int
		hasRecoveryRows  bool
	}
	existing := make([]existingLocal, len(items))
	lockResults := tx.SendBatch(ctx, lockBatch)
	var lockErr error
	for _, idx := range lockOrder {
		current, err := readMetadataIngestTarget(lockResults.QueryRow())
		if err != nil && lockErr == nil {
			lockErr = err
		} else if err == nil && lockErr == nil && !matchMetadataIngestTarget(items[idx].target, current, localIngestNFO) {
			lockErr = errMetadataIngestChanged
		}
		var ex existingLocal
		if err := lockResults.QueryRow().Scan(&ex.raw, &ex.hash, &ex.path, &ex.currentParentIdx, &ex.hasRecoveryRows); err != nil && lockErr == nil {
			lockErr = err
		}
		existing[idx] = ex
	}
	if closeErr := lockResults.Close(); closeErr != nil && lockErr == nil {
		lockErr = closeErr
	}
	if lockErr != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}

	// Defer notification journal upsert across the 16-item loop so
	// goby_record_notification_source executes once per batch instead of 32x.
	owned, _ := tx.(*ownedTx)
	if owned != nil {
		owned.deferNotificationJournal = true
		defer func() { owned.deferNotificationJournal = false }()
	}

	checkedSeasons := make(map[seasonBindingKey]bool)
	batchUpdated := 0
	for _, idx := range lockOrder {
		item := &items[idx]
		if item.binding != nil {
			key := seasonBindingKey{
				seasonID: item.pairSource.binding.SeasonID,
				dir:      filepath.Dir(item.pairSource.path),
				season:   item.pairSource.binding.Numbers.Season,
			}
			if !checkedSeasons[key] {
				if err := item.pairSource.checkBinding(ctx, tx, item.binding, errMetadataIngestChanged); err != nil {
					if ctx.Err() != nil {
						return 0, 0, false, ctx.Err()
					}
					return 0, 0, false, nil
				}
				checkedSeasons[key] = true
			}
		}
		ex := existing[idx]
		previous := localMetadata{hash: ex.hash, path: ex.path}
		if err := decodeLocalMetadata(ex.raw, &previous); err != nil {
			return 0, 0, false, nil
		}
		if previous.pair == nil || previous.pair.same(item.binding) {
			item.local.raw = previous.raw
		}
		changed := item.local.hash != previous.hash || item.local.path != previous.path || !item.local.pair.same(previous.pair) ||
			!reflect.DeepEqual(item.local.value, previous.value) || item.target.kind == "Episode" && item.parentIndex != ex.currentParentIdx
		if changed {
			base := &scannedMetadataBase{Name: item.name, SortName: item.sortName, Overview: item.overview}
			var parentNumber *int
			if item.target.kind == "Episode" {
				base.IndexNumber = &item.index
				parentNumber = &item.parentIndex
			}
			if err := publishLocalNFOProjection(ctx, tx, library.ID, item.target.id, item.local, base, parentNumber); err != nil {
				if ctx.Err() != nil {
					return 0, 0, false, ctx.Err()
				}
				return 0, 0, false, nil
			}
			batchUpdated++
		}
		var data []byte
		if item.trusted {
			data = item.observation.data
		}
		if ex.hasRecoveryRows || (item.source.valid() && len(data) > 0 && item.local.hash != "") {
			if err := finishNFORecoveryObservation(ctx, tx, row, item.target.id, item.target.jobID, item.source, data, item.local.hash); err != nil {
				if ctx.Err() != nil {
					return 0, 0, false, ctx.Err()
				}
				return 0, 0, false, nil
			}
		}
		if err := s.retireLocalMetadataImport(ctx, tx, library, item.target, localIngestNFO); err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
	}
	if owned != nil {
		owned.deferNotificationJournal = false
		if err := owned.recordNotificationJournal(); err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
	}
	if err := checkTaskIngestFence(ctx, tx, grant); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}

	// Prove every observed sidecar in one single lease.Open() + per-directory pass.
	deadline, _ := tx.(*ownedTx).ctx.Deadline()
	bounded, cancel := context.WithDeadline(ctx, deadline.Add(-scanReconciliationRollbackSpace))
	defer cancel()
	if err := operation.RunImmediate(bounded, rootID, primaryio.Background, func(work context.Context) error {
		return runIngestSourceProof(work, &proofWorkers, func(work context.Context) (proofErr error) {
			if err := work.Err(); err != nil {
				return err
			}
			root, err := lease.Open()
			if err != nil {
				return err
			}
			defer func() { proofErr = errors.Join(proofErr, closeDirectoryPrimaryRoot(work, root)) }()
			if !sameMediaSourceDirectory(opened, root) {
				return errMetadataIngestChanged
			}
			var currentDirPath string
			var currentDir *os.Root
			closeCurrentDir := func() error {
				if currentDir == nil {
					return nil
				}
				d := currentDir
				currentDir = nil
				return closeDirectoryPrimaryRoot(work, d)
			}
			defer func() { proofErr = errors.Join(proofErr, closeCurrentDir()) }()
			for _, idx := range dirOrder {
				item := &items[idx]
				if currentDir == nil || item.directoryPath != currentDirPath {
					if err := closeCurrentDir(); err != nil {
						return err
					}
					d, err := openRegisteredRoot(root, item.directoryPath)
					if err != nil {
						return errors.Join(errMetadataIngestChanged, err)
					}
					currentDir = d
					currentDirPath = item.directoryPath
				}
				if err := verifyMetadataIngestNFOProofAt(work, root, currentDir, item.target, item.directoryPath, item.path, item.directoryInfo, item.proof); err != nil {
					return err
				}
			}
			return work.Err()
		})
	}); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}
	committed = true
	return len(items) + skipped, batchUpdated, true, nil
}

type preparedArtworkDir struct {
	directoryPath string
	directoryRoot *os.Root
	directory     *os.File
	info          os.FileInfo
	index         *imageDirectoryIndex
	inspected     map[string]*scannedImage
}

type preparedArtworkBatchItem struct {
	target        metadataIngestTarget
	path          string
	directoryPath string
	dir           *preparedArtworkDir
	replaceTypes  []string
	replaceCounts []int
	replacement   imageScanReplacement
}

// importLocalMetadataArtworkBatch inspects, publishes, and proves a bounded
// chunk of local artwork targets sharing one library root in a single owned
// transaction. Sibling items in the same directory share one ReadDir index and
// reuse inspected artwork descriptors. Any warning, audio embedded-artwork item,
// or uncertain storage change falls back cleanly to per-item execution.
func (s *Store) importLocalMetadataArtworkBatch(ctx context.Context, grant *internalTaskSourceGrant,
	library Library, targets []metadataIngestTarget, listing *metadataIngestImageListing) (processed int, updated int, ok bool, resultErr error) {
	options := EffectiveLibraryOptions(library)
	if len(targets) <= 1 || !options.EnableLocalImages {
		return 0, 0, false, nil
	}
	rootID := targets[0].rootID
	row, exists := grant.roots[rootID]
	if !exists {
		return 0, 0, false, nil
	}
	items := make([]preparedArtworkBatchItem, 0, len(targets))
	releases := make([]func(), 0, len(targets))
	var retired <-chan struct{}
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releaseAfterSourceOperationRetires(retired, releases[i])
		}
	}()
	skipped := 0
	for _, target := range targets {
		if target.rootID != rootID {
			return 0, 0, false, nil
		}
		if target.kind == "Audio" && !target.folder && options.EnableEmbeddedArtwork {
			return 0, 0, false, nil
		}
		path, valid := target.sourcePath(row.root)
		if !valid || !validImageScanPath(path) || strings.HasPrefix(path, "//") {
			return 0, 0, false, nil
		}
		dirPath := target.directoryPath()
		release, admitted := s.backdropExecution.beginWork(localBackdropWorkScope{
			itemID: target.id, directory: filepath.Join(row.root.path, dirPath), inode: target.request.directoryIdentity,
		})
		if !admitted {
			skipped++
			continue
		}
		releases = append(releases, release)
		items = append(items, preparedArtworkBatchItem{
			target:        target,
			path:          path,
			directoryPath: dirPath,
		})
	}
	if len(items) <= 1 {
		return 0, 0, false, nil
	}

	operation, err := s.preparePrimaryRootIO(ctx, []mediaSourceRootHint{{root: row.root, bindingRevision: row.revision}})
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}
	retired = operation.handle.state.done
	var lease *libraryRootLease
	var opened *os.Root
	dirsByPath := make(map[string]*preparedArtworkDir)
	dirList := make([]*preparedArtworkDir, 0, len(items))
	var proofWorkers sync.WaitGroup
	defer func() {
		proofWorkers.Wait()
		cleanup := operation.Context(ctx)
		for _, d := range dirList {
			for _, img := range d.inspected {
				resultErr = errors.Join(resultErr, closePrimarySidecarResource(cleanup, img.file))
			}
			if d.directory != nil {
				resultErr = errors.Join(resultErr, closePrimarySidecarResource(cleanup, d.directory))
			}
			if d.directoryRoot != nil {
				resultErr = errors.Join(resultErr, closePrimarySidecarResource(cleanup, d.directoryRoot))
			}
		}
		if opened != nil {
			resultErr = errors.Join(resultErr, closeDirectoryPrimaryRoot(cleanup, opened))
		}
		if lease != nil {
			resultErr = errors.Join(resultErr, closeDirectoryPrimaryResource(cleanup, lease.Close))
		}
		resultErr = errors.Join(resultErr, operation.Close())
	}()

	state := &scanState{store: s, library: library, root: row.root,
		scanAuxiliaryContext: scanAuxiliaryContext{imageInspection: &s.imageInspection}}
	totalInspectedFiles := 0
	if err := operation.Run(ctx, row.root.id, primaryio.Background, func(work context.Context) error {
		var err error
		lease, err = s.leaseLibraryRootContext(work, row.root)
		if err != nil {
			return err
		}
		opened, err = lease.Open()
		if err != nil {
			return err
		}
		state.opened = opened
		for i := range items {
			if err := work.Err(); err != nil {
				return err
			}
			item := &items[i]
			d := dirsByPath[item.directoryPath]
			if d == nil {
				dirRoot, err := openRegisteredRoot(opened, item.directoryPath)
				if err != nil {
					return errors.Join(errMetadataIngestChanged, err)
				}
				d = &preparedArtworkDir{
					directoryPath: item.directoryPath,
					directoryRoot: dirRoot,
					inspected:     make(map[string]*scannedImage),
				}
				dirsByPath[item.directoryPath] = d
				dirList = append(dirList, d)
				dirFile, err := openScanFile(dirRoot, ".")
				if err != nil {
					return errors.Join(errMetadataIngestChanged, err)
				}
				d.directory = dirFile
				info, err := dirFile.Stat()
				if err != nil || !info.IsDir() || !samePersistedFileIdentity(info, item.target.request.directoryIdentity) {
					return errors.Join(errMetadataIngestChanged, err)
				}
				d.info = info
				if listing.rootID == rootID && listing.directory == item.directoryPath && listing.index != nil &&
					sameSubtitleDirectoryInfo(info, listing.index.info) {
					d.index = listing.index
				} else {
					idx, err := readImageDirectoryIndex(work, dirFile, info)
					if err != nil {
						return errors.Join(errMetadataIngestChanged, err)
					}
					d.index = idx
				}
			} else if !samePersistedFileIdentity(d.info, item.target.request.directoryIdentity) {
				return errMetadataIngestChanged
			}
			item.dir = d
			if !item.target.folder {
				file, err := d.directoryRoot.Lstat(filepath.Base(item.path))
				if err != nil || !item.target.matchesFile(file) {
					return errors.Join(errMetadataIngestChanged, err)
				}
			}
			candidates := d.index.selectedNames(item.target.kind, item.path, item.target.folder)
			selected := make(map[string][]*scannedImage, len(scannedImageTypes))
			for _, imageType := range scannedImageTypes {
				for _, filename := range candidates[imageType] {
					img := d.inspected[filename]
					if img == nil {
						if totalInspectedFiles >= localArtworkBatchMaxOpenFiles {
							return errMetadataIngestChanged
						}
						img, err = state.inspectLocalImageContext(work, d.directoryRoot, item.directoryPath, filename)
						if err != nil {
							return err
						}
						d.inspected[filename] = img
						totalInspectedFiles++
					}
					selected[imageType] = append(selected[imageType], img)
				}
			}
			replaceTypes := make([]string, len(scannedImageTypes))
			copy(replaceTypes, scannedImageTypes)
			replaceCounts := make([]int, len(replaceTypes))
			rowCount := 0
			for idx, imageType := range replaceTypes {
				replaceCounts[idx] = len(selected[imageType])
				rowCount += replaceCounts[idx]
			}
			replacement := newImageScanReplacement(rowCount)
			pos := 0
			for _, imageType := range replaceTypes {
				for idx, src := range selected[imageType] {
					replacement.set(pos, imageType, idx, item.directoryPath, src)
					pos++
				}
			}
			item.replaceTypes = replaceTypes
			item.replaceCounts = replaceCounts
			item.replacement = replacement
		}
		// Verify directory & inspected image stability before acquiring catalog ownership.
		for _, d := range dirList {
			currentDir, err := opened.Lstat(d.directoryPath)
			afterDir, afterErr := d.directory.Stat()
			if err != nil || afterErr != nil || !currentDir.IsDir() || currentDir.Mode()&os.ModeSymlink != 0 ||
				!os.SameFile(d.info, currentDir) || !os.SameFile(d.info, afterDir) ||
				!afterDir.ModTime().Equal(d.info.ModTime()) || !currentDir.ModTime().Equal(d.info.ModTime()) {
				return errMetadataIngestChanged
			}
			for _, img := range d.inspected {
				if err := verifyScannedImage(d.directoryRoot, img); err != nil {
					return errors.Join(errMetadataIngestChanged, err)
				}
			}
		}
		return work.Err()
	}); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}

	// Lock targets in deterministic item_id ascending order.
	lockOrder := make([]int, len(items))
	for i := range lockOrder {
		lockOrder[i] = i
	}
	sort.Slice(lockOrder, func(i, j int) bool {
		return items[lockOrder[i]].target.id < items[lockOrder[j]].target.id
	})

	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}
	committed := false
	defer func() {
		if !committed {
			resultErr = errors.Join(resultErr, rollbackSidecarTransaction(tx, resultErr))
		}
	}()
	if err := s.checkMetadataIngestScope(ctx, tx, grant, library, row); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}
	lockBatch := &pgx.Batch{}
	for _, idx := range lockOrder {
		t := items[idx].target
		lockBatch.Queue(metadataIngestTargetLock, library.ID, t.id, t.jobID)
	}
	lockResults := tx.SendBatch(ctx, lockBatch)
	var lockErr error
	for _, idx := range lockOrder {
		current, err := readMetadataIngestTarget(lockResults.QueryRow())
		if err != nil && lockErr == nil {
			lockErr = err
		} else if err == nil && lockErr == nil && !matchMetadataIngestTarget(items[idx].target, current, localIngestArtwork) {
			lockErr = errMetadataIngestChanged
		}
	}
	if closeErr := lockResults.Close(); closeErr != nil && lockErr == nil {
		lockErr = closeErr
	}
	if lockErr != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}

	owned, _ := tx.(*ownedTx)
	if owned != nil {
		owned.deferNotificationJournal = true
		defer func() { owned.deferNotificationJournal = false }()
	}
	for _, idx := range lockOrder {
		item := &items[idx]
		if _, err := publishImageCatalogReplacement(ctx, tx, item.target.id, library.ID, row.root.id,
			item.replaceTypes, item.replaceCounts, item.replacement); err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
		if err := s.retireLocalMetadataImport(ctx, tx, library, item.target, localIngestArtwork); err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
	}
	if owned != nil {
		owned.deferNotificationJournal = false
		if err := owned.recordNotificationJournal(); err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
	}
	if err := checkTaskIngestFence(ctx, tx, grant); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}

	// Prove root, every unique directory, every non-folder target file, and every
	// inspected image descriptor in one single lease.Open() pass.
	deadline, _ := tx.(*ownedTx).ctx.Deadline()
	bounded, cancel := context.WithDeadline(ctx, deadline.Add(-scanReconciliationRollbackSpace))
	defer cancel()
	if err := operation.RunImmediate(bounded, rootID, primaryio.Background, func(work context.Context) error {
		return runIngestSourceProof(work, &proofWorkers, func(work context.Context) (proofErr error) {
			if err := work.Err(); err != nil {
				return err
			}
			root, err := lease.Open()
			if err != nil {
				return err
			}
			defer func() { proofErr = errors.Join(proofErr, closeDirectoryPrimaryRoot(work, root)) }()
			if !sameMediaSourceDirectory(opened, root) {
				return errMetadataIngestChanged
			}
			for _, d := range dirList {
				sub, err := openRegisteredRoot(root, d.directoryPath)
				if err != nil {
					return errors.Join(errMetadataIngestChanged, err)
				}
				subStat, statErr := sub.Stat(".")
				closeErr := closeDirectoryPrimaryRoot(work, sub)
				if statErr != nil || closeErr != nil || !sameSubtitleDirectoryInfo(d.info, subStat) {
					return errors.Join(errMetadataIngestChanged, statErr, closeErr)
				}
				current, err := opened.Lstat(d.directoryPath)
				after, afterErr := d.directory.Stat()
				if err != nil || afterErr != nil || !sameSubtitleDirectoryInfo(d.info, current) ||
					!sameSubtitleDirectoryInfo(d.info, after) {
					return ErrSourceChanged
				}
				for _, img := range d.inspected {
					if err := verifyScannedImage(d.directoryRoot, img); err != nil {
						return errors.Join(ErrSourceChanged, err)
					}
				}
			}
			for i := range items {
				item := &items[i]
				if !item.target.folder {
					file, err := item.dir.directoryRoot.Lstat(filepath.Base(item.path))
					if err != nil || !item.target.matchesFile(file) {
						return errors.Join(errMetadataIngestChanged, err)
					}
				}
			}
			return work.Err()
		})
	}); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		if ctx.Err() != nil {
			return 0, 0, false, ctx.Err()
		}
		return 0, 0, false, nil
	}
	committed = true
	if last := dirList[len(dirList)-1]; last != nil {
		*listing = metadataIngestImageListing{rootID: rootID, directory: last.directoryPath, index: last.index}
	}
	return len(items) + skipped, len(items), true, nil
}
