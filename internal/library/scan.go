package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/primaryio"
)

var episodePattern = regexp.MustCompile(`(?i)^(.*?)[ ._-]*s([0-9]{1,3})e([0-9]{1,4})(?:[^0-9].*)?$`)
var seasonPattern = regexp.MustCompile(`(?i)^season[ ._-]*([0-9]{1,3})$`)
var trackPattern = regexp.MustCompile(`^([0-9]{1,3})[ ._-]+(.+)$`)

type hierarchy struct {
	parentID, seriesID, seasonID, albumID string
	seasonNumber                          int
	folderType                            string
	folderIndex                           int
}

type storedFile struct {
	id, rootID, relativePath, identity, parentID, path, name, itemType, sortName, overview string
	indexNumber, parentIndexNumber                                                         int
	size                                                                                   int64
	modified                                                                               *time.Time
	media                                                                                  *media.Info
	local                                                                                  localMetadata
	automatic                                                                              *MetadataValues
	scanSortName                                                                           *string
	hasLocalImages, pendingNFO                                                             bool
}

func (s *Store) scanLibrary(task *scanTask) (message string, resultErr error) {
	library, err := s.GetLibrary(task.ctx, task.job.LibraryID)
	if err != nil {
		return "Library is unavailable", err
	}
	rows, err := s.pool.Query(task.ctx, `SELECT id, library_id, path, allowed_path, relative_path
		FROM library_roots WHERE library_id = $1 ORDER BY path LIMIT $2`, library.ID, maxRegisteredRootBindingList+1)
	if err != nil {
		return "Library directories could not be read", err
	}
	roots := make([]libraryRoot, 0)
	for rows.Next() {
		var root libraryRoot
		if err := rows.Scan(&root.id, &root.libraryID, &root.path, &root.allowedPath, &root.relativePath); err != nil {
			rows.Close()
			return "Library directories could not be read", err
		}
		roots = append(roots, root)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "Library directories could not be read", err
	}
	if len(roots) > maxRegisteredRootBindingList {
		return "Library directory count exceeds the complete scan limit; existing catalog records were retained", ErrUnavailable
	}
	targeted := len(task.job.TargetPaths) > 0
	scanRoots := roots
	var targetsByRoot map[string][]string
	missingTargets := 0
	if targeted {
		scanRoots, targetsByRoot, missingTargets = resolveScanTargetsByRoot(task.job.TargetPaths, roots)
	}
	if err := s.prepareScanOperationAuthority(task.ctx, task, roots); err != nil {
		return "Library storage approval or scan ownership changed; existing catalog records were retained", err
	}
	reconciliation, err := s.prepareScanReconciliation(task, scanRoots)
	if err != nil {
		return "Library storage approval or scan ownership changed; existing catalog records were retained", err
	}
	defer func() {
		if err := reconciliation.Close(); err != nil {
			resultErr = errors.Join(resultErr, err)
			if message == "" {
				message = "Scan evidence cleanup could not be completed"
			}
		}
	}()
	recheckLocalMetadata, err := s.recheckLocalMetadataOnScan(task.ctx, library, task.job)
	if err != nil {
		return "Pending local metadata could not be checked", err
	}
	var emptyAtStart bool
	if err := s.pool.QueryRow(task.ctx, `SELECT NOT EXISTS(SELECT 1 FROM items WHERE library_id = $1 AND id <> $1)`, library.ID).Scan(&emptyAtStart); err != nil {
		return "Existing library catalog state could not be checked", err
	}
	warnings, failedRoots, numberingConflicts := 0, 0, 0
	themeOwners := &themeLibraryScan{roots: make(map[string]*scanState), expected: scanRoots,
		claimed: make(map[string]string), issues: make(map[string]int)}
	defer func() { resultErr = errors.Join(resultErr, themeOwners.Close()) }()
	musicParents := make(map[string]bool)
	completeRoots := make(map[string]bool)
	var targetedScopes []targetedReconciliationScope
	var targetedSeen map[string]bool
	if targeted {
		targetedSeen = make(map[string]bool)
	}
	// Reuse validated content metadata across this Store's scans. Each inspection
	// still fully reads and hashes its current source before the shared lookup.
	imageInspection := &s.imageInspection
	for _, root := range scanRoots {
		if err := task.ctx.Err(); err != nil {
			return "Scan cancelled", err
		}
		opened, sourceRoot, err := reconciliation.openSourceRoot(s, root)
		if err != nil {
			var preparationFailure *scanReconciliationPreparationFailure
			if errors.As(err, &preparationFailure) {
				return "Library storage approval or scan ownership changed; existing catalog records were retained", err
			}
			failedRoots++
			continue
		}
		state := &scanState{
			store:      s,
			task:       task,
			library:    library,
			root:       root,
			opened:     opened,
			sourceRoot: sourceRoot,
			scanPublicationContext: scanPublicationContext{
				reconciliation:       reconciliation.collector(),
				reconciliationPass:   reconciliation,
				seenIDs:              targetedSeen,
				emptyAtStart:         emptyAtStart,
				recheckLocalMetadata: recheckLocalMetadata,
			},
			scanAuxiliaryContext: scanAuxiliaryContext{
				themeLibrary:    themeOwners,
				imageInspection: imageInspection,
			},
		}
		err = state.startThemeScan()
		if err == nil {
			err = state.startExtraScan()
		}
		fullRootWalk := !targeted
		var rootScopes []targetedReconciliationScope
		if err == nil {
			if targeted {
				rootScopes, fullRootWalk, err = state.scanTargets(targetsByRoot[root.id])
			} else {
				err = state.walk(".", hierarchy{parentID: library.ID}, 0)
			}
		}
		if err == nil && fullRootWalk && state.themes != nil {
			state.themes.walkComplete = true
		}
		if err == nil && fullRootWalk && state.warnings == 0 {
			err = state.finishExtraScan()
		}
		if err == nil && fullRootWalk && state.warnings == 0 {
			err = state.finishThemeScan()
		}
		closeErr := errors.Join(opened.Close(), sourceRoot.Close())
		err = errors.Join(err, state.primaryScanReadError(), closeErr)
		state.opened = nil
		state.sourceRoot = nil
		for parentID := range state.musicParents {
			musicParents[parentID] = true
		}
		completeRoots[root.id] = err == nil && state.warnings == 0
		if targeted && err == nil && state.warnings == 0 {
			targetedScopes = append(targetedScopes, rootScopes...)
		}
		warnings += state.warnings
		numberingConflicts += state.numberingConflicts
		if err != nil {
			if task.ctx.Err() != nil {
				return "Scan cancelled", task.ctx.Err()
			}
			var recordingFailure *scanSeenRecordingError
			if errors.As(err, &recordingFailure) {
				return "Accepted scan identities could not be retained safely", err
			}
			var readFailure *primaryScanReadFailure
			if errors.As(err, &readFailure) || closeErr != nil {
				return "Scan input ownership or cleanup could not be completed", err
			}
			failedRoots++
		}
	}
	if !targeted {
		themeWarnings, err := s.finishCollectionThemes(task, library, themeOwners, completeRoots)
		if err != nil {
			return "Theme owner resources could not be published", err
		}
		warnings += themeWarnings
	}
	for _, state := range themeOwners.roots {
		if err := state.primaryScanReadError(); err != nil {
			return "Scan input cleanup could not be completed", err
		}
		for parentID := range state.musicParents {
			musicParents[parentID] = true
		}
	}
	var reconciliationMessage string
	if targeted {
		// Targeted scans must never trigger full-library missing-item cleanup.
		// Run bounded local reconciliation strictly within completely walked scopes.
		if failedRoots == 0 && warnings == 0 && missingTargets == 0 && len(targetedScopes) > 0 {
			reconciledParents, err := s.reconcileTargetedMissingItems(task, library, reconciliation.captures, targetedScopes, targetedSeen)
			if err != nil {
				return "Missing catalog records could not be reconciled safely", err
			}
			for _, parentID := range reconciledParents {
				musicParents[parentID] = true
			}
		}
	} else {
		// Pending descriptions and artwork are not evidence about media pathname
		// membership. Reconciliation still requires complete rooted observations
		// and revalidates physical absence before retiring any catalog item.
		reconciliationMessage, err = reconciliation.finish(s, task, library, failedRoots == 0 && warnings == 0, musicParents)
		if err != nil {
			return "Missing catalog records could not be reconciled safely", err
		}
	}
	if _, musicEnabled := s.prober.(interface{ MusicMetadataVersion() int }); musicEnabled {
		musicWarnings, err := s.refreshScannedMusicAlbums(task.ctx, library.ID, musicParents, completeRoots)
		if err != nil {
			return "Accepted music album metadata could not be refreshed", err
		}
		warnings += musicWarnings
	}
	numberingMessage := ""
	if numberingConflicts > 0 {
		numberingMessage = fmt.Sprintf("; %d local metadata numbering conflicts were ignored to preserve the existing hierarchy", numberingConflicts)
	}
	numberingMessage += themeWarningMessage(themeOwners)
	numberingMessage += reconciliationMessage
	if failedRoots > 0 {
		return fmt.Sprintf("%d media directories could not be scanned; existing catalog records were retained", failedRoots) + numberingMessage, ErrUnavailable
	}
	if warnings > 0 {
		return fmt.Sprintf("%d media or local metadata entries could not be inspected; previous valid metadata was retained", warnings) + numberingMessage, nil
	}
	return strings.TrimPrefix(reconciliationMessage, "; "), nil
}

func (state *scanState) walk(relative string, current hierarchy, depth int) error {
	return state.walkWithParent(relative, current, depth, nil)
}

func (state *scanState) enterDirectory(key, relative string, parent *scannedDirectoryLease, directory *os.File, info os.FileInfo,
	nfoNames map[string]struct{}, walkSubtitles *subtitleDirectoryIndex, walkImages *imageDirectoryIndex) *scannedDirectoryLease {
	if state.directoryIdentities == nil {
		state.directoryIdentities = make(map[string]os.FileInfo)
	}
	if state.activeDirs == nil {
		state.activeDirs = make(map[string]*scannedDirectoryLease)
	}
	state.directoryIdentities[key] = info
	lease := &scannedDirectoryLease{key: key, relative: relative, parent: parent, file: directory, info: info,
		nfoNames: nfoNames, walkSubtitles: walkSubtitles, walkImages: walkImages}
	if parent != nil {
		parent.pendingChildren++
	}
	state.activeDirs[key] = lease
	return lease
}

// walkNFOAbsent reports whether the walker's raw directory listing already
// observed that none of the candidate NFO basenames existed in this directory.
func (state *scanState) walkNFOAbsent(directory string, candidates []string) (*scannedDirectoryLease, bool) {
	if len(candidates) == 0 || state.activeDirs == nil {
		return nil, false
	}
	lease := state.activeDirs[filepath.Clean(directory)]
	if lease == nil || lease.info == nil || media.FileChangeTime(lease.info) <= 0 {
		return nil, false
	}
	for _, candidate := range candidates {
		if _, exists := lease.nfoNames[filepath.Base(candidate)]; exists {
			return nil, false
		}
	}
	return lease, true
}

func (state *scanState) releaseDirectoryResources(lease *scannedDirectoryLease) error {
	if lease == nil || lease.resourcesReleased {
		return nil
	}
	lease.resourcesReleased = true
	lease.nfoNames = nil
	lease.walkSubtitles = nil
	lease.walkImages = nil
	lease.prefetchedFolders = nil
	lease.prefetchedFiles = nil
	lease.verifiedImageInfo = nil
	lease.childLookahead = nil
	var closeErr error
	if lease.file != nil {
		closeErr = lease.file.Close()
		lease.file = nil
	}
	delete(state.directoryIdentities, lease.key)
	delete(state.imageDirectories, lease.key)
	delete(state.subtitleDirectories, lease.key)
	return closeErr
}

func (state *scanState) completeReconciliationDirectory(relative string) error {
	if state.reconciliation == nil || state.warnings != 0 {
		return nil
	}
	return state.walkIO.Run(state.task.ctx, state.root.id, primaryio.Background, func(ctx context.Context) error {
		fresh, err := state.readPrimaryScanAuthority(ctx)
		if err != nil || !state.walkRow.same(fresh) {
			return errors.Join(err, ErrRootBindingConflict)
		}
		_ = state.reconciliation.CompleteDirectoryFor(ctx, state.root.id, relative)
		return nil
	})
}

func (state *scanState) tryFinalizeDirectory(lease *scannedDirectoryLease) error {
	for current := lease; current != nil; current = current.parent {
		if !current.walkFinished || current.pendingFiles != 0 {
			return nil
		}
		if !current.resourcesReleased {
			// Retain the root directory identity while descendant probes are still
			// in flight; child NFO and episode-pair proofs inspect ".".
			if current.key == "." && current.pendingChildren != 0 {
				return nil
			}
			if err := state.publishThemeDirectory(current.relative); err != nil {
				return err
			}
			if err := state.releaseDirectoryResources(current); err != nil {
				return err
			}
		}
		if current.pendingChildren != 0 || current.completed {
			return nil
		}
		if err := state.completeReconciliationDirectory(current.relative); err != nil {
			return err
		}
		current.completed = true
		delete(state.activeDirs, current.key)
		if current.parent != nil {
			current.parent.pendingChildren--
		}
	}
	return nil
}

func (state *scanState) closeRootProbePool(pool *scanProbeWindow) error {
	var err error
	if pool != nil {
		err = errors.Join(err, pool.close())
	}
	state.probePool = nil
	for key, lease := range state.activeDirs {
		err = errors.Join(err, state.releaseDirectoryResources(lease))
		delete(state.activeDirs, key)
	}
	return err
}

func (state *scanState) walkWithParent(relative string, current hierarchy, depth int, parentLease *scannedDirectoryLease) (resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, state.primaryScanReadError()) }()
	if err := state.task.ctx.Err(); err != nil {
		return err
	}
	if depth > MaxThemeAncestorDepth {
		state.warnings++
		return nil
	}
	if state.walkIO == nil {
		row, err := state.readPrimaryScanAuthority(state.task.ctx)
		if err != nil {
			return err
		}
		if state.reconciliationPass != nil {
			if capture := state.reconciliationPass.byRoot[state.root.id]; capture != nil && !capture.row.same(row) {
				return ErrRootBindingConflict
			}
		}
		operation, err := state.store.prepareScanOperationRootIO(state.task.ctx, state.task,
			[]mediaSourceRootHint{{root: row.root, bindingRevision: row.revision}})
		if err != nil {
			return err
		}
		state.walkIO, state.walkRow = operation, row
		defer func() {
			resultErr = errors.Join(resultErr, operation.Close())
			state.walkIO = nil
		}()
	}
	var rootProbes *scanProbeWindow
	if relative == "." && !state.emptyAtStart && !state.rootPrefetchAttempted {
		state.prefetchRootCatalog()
	}
	if state.probePool == nil && relative == "." {
		rootProbes = state.newScanProbeWindow()
		state.probePool = rootProbes
		if rootProbes != nil {
			// A failed prepare or publication must cancel and join every probe
			// worker before any directory, walkIO, or root descriptor retires.
			defer func() { resultErr = errors.Join(resultErr, state.closeRootProbePool(rootProbes)) }()
		}
	}
	var directory *os.File
	var info os.FileInfo
	var entries []os.DirEntry
	// Hold the observed directory while its NFO and children are processed so
	// its identity cannot be recycled after a concurrent rename or removal.
	defer func() {
		if directory != nil {
			resultErr = errors.Join(resultErr, directory.Close())
		}
	}()
	err := state.walkIO.Run(state.task.ctx, state.root.id, primaryio.Background, func(ctx context.Context) error {
		fresh, err := state.readPrimaryScanAuthority(ctx)
		if err != nil || !state.walkRow.same(fresh) {
			return errors.Join(err, ErrRootBindingConflict)
		}
		directory, err = openScanFile(state.opened, relative)
		if err != nil {
			return err
		}
		info, err = directory.Stat()
		if err != nil || !info.IsDir() {
			return fmt.Errorf("media directory is unavailable")
		}
		if state.reconciliation != nil {
			_ = state.reconciliation.BeginDirectoryObservationFor(ctx, state.root.id, relative, directory, info)
		}
		reusedLookahead := false
		if parentLease != nil && parentLease.childLookahead != nil {
			key := filepath.Clean(relative)
			if cached, ok := parentLease.childLookahead[key]; ok {
				delete(parentLease.childLookahead, key)
				if sameSubtitleDirectoryInfo(cached.info, info) {
					entries = cached.entries
					reusedLookahead = true
				}
			}
		}
		if !reusedLookahead {
			entries, err = readScanDirectoryEntries(ctx, directory)
		}
		if err == nil && state.reconciliation != nil {
			_ = state.reconciliation.RecordDirectoryFor(ctx, state.root.id, relative, info, entries)
		}
		return err
	})
	if err != nil {
		return err
	}
	// Capture NFO presence and a subtitle index from the raw directory listing
	// before classification removes auxiliary entries. Any later directory
	// modification invalidates these snapshots via mtime/ctime rechecks.
	var nfoNames map[string]struct{}
	hasMedia := false
	hasSubdirs := false
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(strings.ToLower(name), ".nfo") {
			if nfoNames == nil {
				nfoNames = make(map[string]struct{})
			}
			nfoNames[name] = struct{}{}
		}
		if !hasSubdirs && entry.IsDir() && !ignoredName(name) && entry.Type()&os.ModeSymlink == 0 && !database.CatalogPathExcluded(name, true) {
			hasSubdirs = true
		}
		if !hasMedia && entry.Type().IsRegular() && !ignoredName(name) && scannedMediaKind(name, state.library.CollectionType) != "" {
			hasMedia = true
		}
	}
	var walkSubtitles *subtitleDirectoryIndex
	if hasMedia {
		walkSubtitles = newSubtitleDirectoryIndex(entries, state.library.CollectionType, info)
	}
	var walkImages *imageDirectoryIndex
	if EffectiveLibraryOptions(state.library).EnableLocalImages || !state.emptyAtStart {
		walkImages = newImageDirectoryIndexFromEntries(entries, info)
	}
	// Keep the raw listing in reconciliation evidence. Exclusion is a scan
	// policy, not evidence that a system directory is absent from storage.
	entries = slices.DeleteFunc(entries, func(entry os.DirEntry) bool {
		return entry.IsDir() && database.CatalogPathExcluded(entry.Name(), true)
	})
	entries, err = state.classifyExtraDirectory(relative, entries, info)
	if err == nil {
		entries, err = state.classifyThemeDirectory(relative, entries, info)
	}
	if err != nil {
		return err
	}
	directoryKey := filepath.Clean(relative)
	lease := state.enterDirectory(directoryKey, relative, parentLease, directory, info, nfoNames, walkSubtitles, walkImages)
	directory = nil
	if state.probePool == nil {
		defer func() {
			resultErr = errors.Join(resultErr, state.releaseDirectoryResources(lease))
			delete(state.activeDirs, lease.key)
			if lease.parent != nil && !lease.completed {
				lease.parent.pendingChildren--
			}
		}()
	}
	folderType := current.folderType
	folderWarnings := state.warnings
	if relative != "." && state.library.CollectionType == "tvshows" && current.seriesID == "" {
		number, namedSeason := tvSeasonNumber(filepath.Base(relative))
		var rootSeason bool
		if depth == 1 && namedSeason {
			rootSeason, err = state.tvRootSeasonHasVideo(relative, info, entries, MaxThemeAncestorDepth-depth)
			if err != nil {
				return err
			}
		}
		if rootSeason {
			id, err := state.folder(tvRootSeriesPath, "", cleanName(filepath.Base(state.root.path)), "Series", state.library.ID, 0, ".")
			if err != nil {
				return err
			}
			current.seriesID, current.parentID = id, id
			folderType, current.folderIndex = "Season", number
		} else {
			series, err := state.tvSeriesDirectory(relative, info, entries, MaxThemeAncestorDepth-depth)
			if err != nil {
				return err
			}
			if series {
				folderType = "Series"
			}
		}
	}
	// A directory containing audio files is the album boundary. Local metadata
	// may describe this existing hierarchy but cannot choose a different kind.
	albumDirectory := (state.library.CollectionType == "music" || state.library.CollectionType == "mixed") && containsAudio(entries)
	if relative == "." {
		if albumDirectory {
			id, err := state.folder("//album/root", "", cleanName(filepath.Base(state.root.path)), "MusicAlbum", current.parentID, 0, ".")
			if err != nil {
				return err
			}
			current.albumID = id
		}
	} else {
		if albumDirectory {
			folderType = "MusicAlbum"
		}
		id, err := state.folder(filepath.ToSlash(relative), filepath.Join(state.root.path, relative), cleanName(filepath.Base(relative)), folderType, current.parentID, current.folderIndex)
		if err != nil {
			return err
		}
		current.parentID = id
		if folderType == "Series" {
			current.seriesID, current.seasonID = id, ""
		} else if folderType == "Season" {
			current.seasonID, current.seasonNumber = id, current.folderIndex
		} else if folderType == "MusicAlbum" {
			current.albumID = id
		}
	}
	if state.warnings != folderWarnings {
		state.failThemeDirectory(relative)
	}
	if err := state.recordThemeDirectoryOwner(relative, current, folderType); err != nil {
		return err
	}
	wantPrefetchFiles := hasMedia && !state.task.job.ForceProbe
	if !state.emptyAtStart && (hasSubdirs || wantPrefetchFiles) {
		fileParentID := current.parentID
		if current.albumID != "" && (state.library.CollectionType == "music" || state.library.CollectionType == "mixed") {
			fileParentID = current.albumID
		}
		if fileParentID == current.parentID {
			lease.prefetchedFolders, lease.prefetchedFiles = state.prefetchDirectoryCatalog(current.parentID, hasSubdirs, wantPrefetchFiles)
		} else {
			lease.prefetchedFolders, _ = state.prefetchDirectoryCatalog(current.parentID, hasSubdirs, false)
			if wantPrefetchFiles {
				_, lease.prefetchedFiles = state.prefetchDirectoryCatalog(fileParentID, false, true)
			}
		}
	}
	probes := state.probePool
	for _, entry := range entries {
		if err := state.task.ctx.Err(); err != nil {
			return err
		}
		if ignoredName(entry.Name()) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(relative, entry.Name())
		if entry.IsDir() {
			if probes != nil {
				if err := probes.collectAndFlushIfFull(); err != nil {
					return err
				}
			}
			next := current
			next.folderType, next.folderIndex = "Folder", 0
			if current.seriesID != "" && (state.library.CollectionType == "tvshows" || state.library.CollectionType == "mixed") {
				if number, ok := tvSeasonNumber(entry.Name()); ok {
					next.folderType, next.folderIndex, next.parentID = "Season", number, next.seriesID
				}
			}
			if err := state.walkWithParent(path, next, depth+1, lease); err != nil {
				return err
			}
			continue
		}
		kind := scannedMediaKind(entry.Name(), state.library.CollectionType)
		if kind == "" {
			continue
		}
		if probes != nil {
			if err := probes.submit(path, kind, current); err != nil {
				return err
			}
		} else {
			fileWarnings := state.warnings
			if err := state.scanFile(path, kind, current); err != nil {
				return err
			}
			if state.warnings != fileWarnings {
				state.failThemeDirectory(relative)
			}
		}
	}
	lease.walkFinished = true
	if probes == nil {
		if err := state.publishThemeDirectory(relative); err != nil {
			return err
		}
		if err := state.completeReconciliationDirectory(relative); err != nil {
			return err
		}
		lease.completed = true
		if lease.parent != nil {
			lease.parent.pendingChildren--
		}
		return nil
	}
	if err := probes.collectAndFlushIfFull(); err != nil {
		return err
	}
	if err := state.tryFinalizeDirectory(lease); err != nil {
		return err
	}
	if rootProbes != nil {
		if err := rootProbes.flush(); err != nil {
			return err
		}
		if err := state.flushPendingFreshFolders(); err != nil {
			return err
		}
		if err := state.tryFinalizeDirectory(lease); err != nil {
			return err
		}
	} else if depth == 0 {
		if err := state.flushPendingFreshFolders(); err != nil {
			return err
		}
	}
	return nil
}

func (state *scanState) scanFile(path, kind string, current hierarchy) (resultErr error) {
	if err := state.flushPendingFreshFolders(); err != nil {
		return err
	}
	input, err := state.inspectScannedMediaWithHierarchy(path, kind, scannedRoleOrdinary, &current)
	if err != nil || input == nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, input.close()) }()
	return state.publishScannedMedia(path, kind, current, input)
}

// publishScannedMedia runs only on the scan worker. Probe workers never mutate
// counters, claims, hierarchy, sidecars, evidence, or the catalog.
func (state *scanState) publishScannedMedia(path, kind string, current hierarchy, input *scannedMediaInput) (resultErr error) {
	if input == nil || input.primary == nil {
		return scanReadFailure(ErrUnavailable)
	}
	if input.warmPrefetched != nil {
		handled, err := state.publishWarmPrefetchedFile(path, kind, current, input)
		if err != nil || handled {
			return err
		}
		// Fallback from warm prefetch: load the complete stored record so full
		// publishScannedMediaAttempt has complete media/local/automatic snapshots.
		input.warmImageHint = input.warmPrefetched
		input.warmPrefetched = nil
		stored, err := state.findStoredFileForRole(filepath.ToSlash(path), input.info, scannedRoleOrdinary)
		if errors.Is(err, errScannedMediaRoleConflict) {
			state.warnings++
			return state.store.persistProgress(state.task)
		}
		if err != nil {
			return err
		}
		if stored.media == nil {
			probed, probeErr := input.primary.probeContext(state.task.ctx, state.scanProber(kind, scannedRoleOrdinary), input.file)
			if probeErr != nil {
				accepted, accErr := state.acceptScannedMedia(input, kind, probeErr)
				if accErr != nil || !accepted {
					return accErr
				}
			}
			input.stored = stored
			input.probe = &probed
			input.unchanged = false
		} else {
			input.stored = stored
			input.probe = stored.media
		}
	}
	var rejectNFO, skipNFORecovery bool
	for {
		warnings, numberingConflicts := state.warnings, state.numberingConflicts
		committed := false
		err := func() (resultErr error) {
			operation, err := input.primary.preparePublicationIO()
			if err != nil {
				return scanReadFailure(err)
			}
			input.primary.publicationIO = operation
			defer func() {
				resultErr = errors.Join(resultErr, closeScanPublicationIO(operation))
				input.primary.publicationIO = nil
			}()
			return state.publishScannedMediaAttempt(path, kind, current, input, &committed, rejectNFO, skipNFORecovery)
		}()
		if !committed && !skipNFORecovery && scanPublicationErrorOnly(err, errNFORecoveryDirectoryChanged) {
			// The backup lost its directory generation, not necessarily its read
			// eligibility. Retry the ordinary observation without retaining bytes.
			state.warnings, state.numberingConflicts = warnings, numberingConflicts
			skipNFORecovery = true
			continue
		}
		if !committed && !rejectNFO && scanPublicationErrorOnly(err, errScannedNFOChanged) {
			// No positive metadata or visibility change survived the stale proof.
			// Retry once without accepting this sidecar, leaving the NFO gate set.
			state.warnings, state.numberingConflicts = warnings, numberingConflicts
			rejectNFO = true
			continue
		}
		if !committed && scanProbeSourceChangedOnly(err) {
			state.warnings++
			return state.store.persistProgress(state.task)
		}
		if committed || !sidecarAdmissionRetryable(err) {
			return err
		}
		// The attempt has rolled back and closed its publication handle. The
		// original bounded input remains owned until actual scan retirement.
		state.warnings, state.numberingConflicts = warnings, numberingConflicts
		if err := state.waitSidecarScanAdmission(); err != nil {
			return scanReadFailure(err)
		}
	}
}

type scannedMediaClassification struct {
	name                string
	itemType            string
	parentID            string
	indexNumber         int
	parentIndex         int
	parentNumberDefined bool
	virtualSeriesID     string
	virtualSeriesName   string
	needVirtualSeries   bool
	needVirtualSeason   bool
}

type scannedMediaSidecarObs struct {
	nfoObservation       localNFOObservation
	sidecarObservation   cachedSidecarObservation
	currentInfo          os.FileInfo
	pathErr              error
	provedAbsentNFO      bool
	knownNoDiskSubtitles bool
	knownNoDiskImages    bool
	verifiedStoredImages bool
	writableRecovery     bool
}

type scannedMediaResolved struct {
	parentID    string
	name        string
	sortName    string
	overview    string
	indexNumber int
	parentIndex int
	local       localMetadata
	changed     bool
	nfoProof    *scannedNFOProof
}

type scannedMediaCommitResult struct {
	id                  string
	beforeCatalog       scanCatalogSnapshot
	inlineAbsentEmbed   bool
	publicationProgress *taskScanRelation
}

func (state *scanState) classifyScannedMedia(path, kind string, current hierarchy, probe *media.Info) scannedMediaClassification {
	cls := scannedMediaClassification{
		name:     cleanName(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))),
		itemType: "Movie",
		parentID: current.parentID,
	}
	if kind == "audio" {
		cls.itemType = "Audio"
		if current.albumID != "" {
			cls.parentID = current.albumID
		}
		if matches := trackPattern.FindStringSubmatch(cls.name); len(matches) != 0 {
			cls.indexNumber, _ = strconv.Atoi(matches[1])
			cls.name = matches[2]
		}
		if probe.EmbeddedMusic != nil && probe.EmbeddedMusic.Version == media.CurrentMusicMetadataVersion {
			if probe.EmbeddedMusic.Title != "" {
				cls.name = probe.EmbeddedMusic.Title
			}
			if validTrackMusic(*probe.EmbeddedMusic) {
				if probe.EmbeddedMusic.TrackNumber > 0 {
					cls.indexNumber = probe.EmbeddedMusic.TrackNumber
				}
				if probe.EmbeddedMusic.DiscNumber > 0 {
					cls.parentIndex = probe.EmbeddedMusic.DiscNumber
				}
			}
		}
		return cls
	}
	matches := episodePattern.FindStringSubmatch(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	if state.library.CollectionType == "tvshows" || (state.library.CollectionType == "mixed" && len(matches) != 0) {
		cls.itemType = "Episode"
		if len(matches) != 0 {
			cls.parentNumberDefined = true
			cls.parentIndex, _ = strconv.Atoi(matches[2])
			cls.indexNumber, _ = strconv.Atoi(matches[3])
			cls.virtualSeriesID = current.seriesID
			cls.needVirtualSeries = cls.virtualSeriesID == ""
			if cls.needVirtualSeries {
				cls.virtualSeriesName = cleanName(matches[1])
				if cls.virtualSeriesName == "" {
					cls.virtualSeriesName = filepath.Base(state.root.path)
				}
			}
			cls.parentID = current.seasonID
			cls.needVirtualSeason = cls.parentID == "" || current.seasonNumber != cls.parentIndex
		} else if current.seasonID != "" {
			cls.parentID, cls.parentIndex = current.seasonID, current.seasonNumber
			cls.parentNumberDefined = true
		}
	}
	return cls
}

func (state *scanState) shouldDeferEmbeddedArtwork(path, itemType string, probe *media.Info) bool {
	if itemType != "Audio" || probe == nil || !probeHasAttachedPicture(*probe) || state.task.job.ForceProbe ||
		!state.store.defersLocalMetadata(state.library, state.task.job) || !validImageScanPath(path) {
		return false
	}
	options := EffectiveLibraryOptions(state.library)
	if !options.EnableLocalImages || !options.EnableEmbeddedArtwork {
		return false
	}
	_, enabled := state.store.prober.(embeddedArtworkExtractor)
	return enabled
}

func (state *scanState) observeScannedMediaSidecars(path, directoryPath, itemType, nfoKind string, candidates []string,
	input *scannedMediaInput, deferred scanMetadataImport, nfoProof *scannedNFOProof,
	checkDeferredNFO, rejectNFO, skipNFORecovery bool,
	walkAbsentLease, dirLease *scannedDirectoryLease, warmHint *prefetchedFile) (scannedMediaSidecarObs, error) {
	obs := scannedMediaSidecarObs{
		writableRecovery: scanIngestVideoLibrary(state.library) && state.store.nfoRecoveryWritable(state.root),
	}
	info, stored, probe := input.info, input.stored, input.probe
	err := input.primary.runPublicationMetadata(input.primary.publicationIO, func(ctx context.Context) error {
		var err error
		switch {
		case checkDeferredNFO && nfoProof != nil:
			obs.nfoObservation, err = nfoProof.observe(ctx, state.opened, candidates, path, itemType, obs.writableRecovery && !skipNFORecovery)
		case deferred.nfo || !EffectiveLibraryOptions(state.library).EnableLocalMetadata:
			// Pending or disabled is not evidence of absence.
			obs.nfoObservation.disabled = true
		case rejectNFO:
			obs.nfoObservation.invalid = true
		case nfoProof != nil:
			obs.nfoObservation, err = nfoProof.observe(ctx, state.opened, candidates, path, itemType, obs.writableRecovery && !skipNFORecovery)
		default:
			obs.nfoObservation, err = state.observeLocalNFO(ctx, candidates, nfoKind)
		}
		if err != nil {
			return err
		}
		if walkAbsentLease != nil || (dirLease != nil && (dirLease.walkSubtitles != nil || dirLease.walkImages != nil)) {
			if dirStat, statErr := state.opened.Lstat(directoryPath); statErr == nil {
				if walkAbsentLease != nil && nfoProof != nil && sameSubtitleDirectoryInfo(walkAbsentLease.info, dirStat) {
					entries := make([]nfoIngestEntry, 0, len(candidates))
					for _, candidate := range candidates {
						entries = append(entries, nfoIngestEntry{name: filepath.Base(candidate)})
					}
					nfoProof.nfo = nfoIngestProof{directory: dirStat, entries: entries}
					obs.provedAbsentNFO = true
				}
				if state.cacheWalkSubtitlesAbsent(directoryPath, dirStat, path) {
					obs.knownNoDiskSubtitles = true
				}
				if EffectiveLibraryOptions(state.library).EnableLocalImages {
					if state.cacheWalkImagesAbsent(directoryPath, dirStat, itemType, path, false) {
						obs.knownNoDiskImages = true
					} else if warmHint != nil && !warmHint.pendingImages && stored.hasLocalImages && warmHint.imagesPrefetched {
						obs.verifiedStoredImages = state.verifyWarmLocalImagesUnchanged(directoryPath, dirStat, itemType, path, false, warmHint.storedImages)
					}
				}
			}
		}
		obs.currentInfo, obs.pathErr = state.opened.Lstat(path)
		if input.unchanged && stored.id != "" && (deferred.images || !stored.hasLocalImages) && obs.pathErr == nil && sameMediaSourceFile(info, obs.currentInfo) {
			obs.sidecarObservation, err = state.observeCachedSidecarAbsence(ctx, path, itemType, probe, obs.currentInfo, deferred.images)
			if err != nil {
				return err
			}
			// Sidecar observation may have overlapped a media replacement; re-stat
			// only when that observation actually ran.
			obs.currentInfo, obs.pathErr = state.opened.Lstat(path)
		}
		return ctx.Err()
	})
	if err != nil {
		if scanProbeSourceChangedOnly(err) || scanPublicationErrorOnly(err, errScannedNFOChanged) {
			return obs, err
		}
		return obs, scanReadFailure(err)
	}
	return obs, nil
}

func (state *scanState) resolveScannedMediaMetadata(path, relative, fullPath, nfoKind string, cls scannedMediaClassification,
	input *scannedMediaInput, binding *episodePairBinding, deferred *scanMetadataImport, nfoProof *scannedNFOProof,
	obs scannedMediaSidecarObs, checkDeferredNFO, skipNFORecovery bool) (scannedMediaResolved, error) {
	stored, info := input.stored, input.info
	parentID := cls.parentID
	virtualSeriesID := cls.virtualSeriesID
	var err error
	// Hierarchy selection is computed above, but source rejection must precede
	// every virtual-folder write for cached and newly probed media alike.
	if cls.needVirtualSeries {
		virtualSeriesID, err = state.folder(tvVirtualSeriesPath(cls.virtualSeriesName), "", cls.virtualSeriesName, "Series", state.library.ID, 0)
		if err != nil {
			return scannedMediaResolved{}, err
		}
	}
	if cls.needVirtualSeason {
		parentID, err = state.folder(fmt.Sprintf("//season/%s/%d", virtualSeriesID, cls.parentIndex), "", fmt.Sprintf("Season %d", cls.parentIndex), "Season", virtualSeriesID, cls.parentIndex)
		if err != nil {
			return scannedMediaResolved{}, err
		}
	}
	nfoObservation := obs.nfoObservation
	if checkDeferredNFO && nfoProof != nil {
		// A flat episode's virtual parent is known only after hierarchy publication.
		accepted, reuse := reusableScannedNFO(stored.local, nfoObservation, nfoProof.nfo, nfoKind, cls.itemType, binding, *deferred)
		if stored.parentID == parentID && reuse {
			deferred.nfoReuse = &scannedNFOReuse{id: stored.id, relative: relative, path: stored.path,
				itemType: cls.itemType, parentID: parentID, local: stored.local}
			deferred.reuseAcceptedNFO()
			if obs.writableRecovery && !skipNFORecovery {
				state.captureScannedNFORecovery(deferred, input.primary.row, path, cls.itemType, false, nfoObservation, &nfoProof.nfo, accepted, media.FileChangeTime(info))
			}
		}
		// The fast visit either keeps the accepted layer or queues its import;
		// it does not apply the re-read NFO as new metadata.
		nfoObservation = localNFOObservation{disabled: true}
	}
	local, rejected := state.applyScannedNFO(nfoObservation, nfoKind, stored.local, binding)
	if rejected && nfoKind != "" && scanIngestVideoLibrary(state.library) && nfoProof == nil && validImageScanPath(path) {
		// A synchronous scan can detect a reject on its first ordinary visit.
		// The completed scan authorizes the importer to independently confirm
		// damage. This transaction asserts the directory, not the rejected bytes.
		directory := filepath.Dir(path)
		if dirInfo := state.directoryIdentities[directory]; dirInfo != nil && dirInfo.IsDir() {
			deferred.directoryIdentity = fileIdentity(dirInfo)
			if deferred.directoryIdentity != "" {
				nfoProof = &scannedNFOProof{directory: directory, identity: deferred.directoryIdentity}
			}
		}
	}
	if deferred.nfo && stored.id != "" && !stored.pendingNFO {
		deferred.nfoCheck = scanNFOPending
	}
	if nfoProof != nil && nfoKind != "" {
		switch {
		case deferred.nfo:
			deferred.nfoCheck = scanNFOPending
		case rejected || nfoObservation.disabled && (stored.pendingNFO || stored.local.pair != nil && local.pair == nil):
			deferred.nfoCheck = scanNFOPending
		case !nfoObservation.disabled && (stored.pendingNFO || local.pair != nil || stored.local.pair != nil):
			deferred.nfoCheck = scanNFOVerified
		}
		if !nfoObservation.disabled && !rejected && scanIngestVideoLibrary(state.library) && (stored.pendingNFO || obs.writableRecovery) {
			state.captureScannedNFORecovery(deferred, input.primary.row, path, cls.itemType, false, nfoObservation, &nfoProof.nfo, local, media.FileChangeTime(info))
		}
	}
	if nfoProof != nil && deferred.nfoReuse == nil && !obs.provedAbsentNFO && (nfoObservation.disabled || rejected) {
		// No candidate identity is asserted on a pending scan. The directory
		// still has to be the one captured by the walker and queued for retry.
		nfoProof.nfo = nfoIngestProof{}
	}
	indexNumber, parentIndex := cls.indexNumber, cls.parentIndex
	if cls.itemType == "Episode" {
		local, indexNumber, parentIndex = state.episodeNumbering(local, indexNumber, parentIndex, cls.parentNumberDefined)
	}
	name, sortName, overview := describeFromLocal(cls.name, local)
	changed := scannedMediaHasChanged(stored, input.unchanged, fullPath, parentID, cls.itemType, name, sortName, overview, indexNumber, parentIndex, local)
	return scannedMediaResolved{
		parentID: parentID, name: name, sortName: sortName, overview: overview,
		indexNumber: indexNumber, parentIndex: parentIndex, local: local, changed: changed, nfoProof: nfoProof,
	}, nil
}

func scannedMediaHasChanged(stored storedFile, unchanged bool, fullPath, parentID, itemType, name, sortName, overview string,
	indexNumber, parentIndex int, local localMetadata) bool {
	previousName, previousSort, previousOverview := stored.name, stored.sortName, stored.overview
	previousIndex, previousParentIndex := stored.indexNumber, stored.parentIndexNumber
	if stored.automatic != nil {
		previousName, previousSort, previousOverview = stored.automatic.Name, stored.automatic.SortName, stored.automatic.Overview
		if stored.itemType == "Episode" || stored.itemType == "Audio" {
			previousIndex, previousParentIndex = 0, 0
			if stored.automatic.IndexNumber != nil {
				previousIndex = *stored.automatic.IndexNumber
			}
			if stored.automatic.ParentIndexNumber != nil {
				previousParentIndex = *stored.automatic.ParentIndexNumber
			}
		}
	}
	// Compare accepted automatic facts, not the overlaid display fields. A
	// manual title or episode number must not make every cached scan a write.
	// The existing stored-file query captures the generated or retained explicit
	// key with the same snapshot as automatic metadata and settings. Compare it
	// only when the source Name is unchanged and has no explicit NFO sort title.
	// Publication still derives from the complete incoming name under the current
	// owner transaction.
	comparisonSortName := sortName
	if previousName == name && (local.value == nil || local.value.SortName == "") && stored.scanSortName != nil {
		comparisonSortName = *stored.scanSortName
	}
	return !unchanged || stored.path != fullPath || stored.parentID != parentID || previousName != name || stored.itemType != itemType ||
		previousSort != comparisonSortName || previousOverview != overview || previousIndex != indexNumber || previousParentIndex != parentIndex ||
		stored.local.hash != local.hash || stored.local.path != local.path || !stored.local.pair.same(local.pair) || !reflect.DeepEqual(stored.local.value, local.value)
}

func (state *scanState) finishUnchangedScannedMedia(path, itemType string, input *scannedMediaInput, deferred scanMetadataImport,
	obs scannedMediaSidecarObs, warmHint *prefetchedFile, seek, audioTiming bool, dolbyVision []int, deferEmbeddedArtwork bool,
	nfoProof *scannedNFOProof, checkPair func(pgx.Tx) error, completionRequired, completionChecked *bool) error {
	stored, probe := input.stored, input.probe
	*completionRequired = state.task.job.TaskChildID != ""
	var imagesProvenUnchanged bool
	if warmHint != nil && !warmHint.pendingImages {
		_, extractorEnabled := state.store.prober.(embeddedArtworkExtractor)
		needsDeferredEmbeddedArt := itemType == "Audio" && warmHint.hasAttachedPicture && !warmHint.hasCachedEmbeddedArt &&
			extractorEnabled && EffectiveLibraryOptions(state.library).EnableLocalImages && EffectiveLibraryOptions(state.library).EnableEmbeddedArtwork
		imagesProvenUnchanged = !needsDeferredEmbeddedArt &&
			((!stored.hasLocalImages && obs.knownNoDiskImages) || (deferred.images && stored.hasLocalImages && obs.verifiedStoredImages))
		if deferred.images && imagesProvenUnchanged {
			deferred.images = false
		}
	}
	if err := state.queueCachedIngestWork(stored, path, input.primary, deferred, seek, audioTiming, dolbyVision, nfoProof, checkPair); err != nil {
		return err
	}
	sidecarsUnchanged := false
	var err error
	if obs.sidecarObservation.absent {
		state.retainCachedSidecarObservation(obs.sidecarObservation)
		// The observation has released its phase and every new descriptor.
		// Any active subtitle row needs the ordinary deletion transaction.
		sidecarsUnchanged, err = state.cachedSubtitleScanEmpty(stored.id, path, obs.sidecarObservation.primary)
		if err != nil {
			return err
		}
	}
	if !sidecarsUnchanged {
		if err := state.scanSubtitles(stored.id, path, probe); err != nil {
			return err
		}
	}
	combineCompletion := !deferred.images && !imagesProvenUnchanged && state.task.job.TaskChildID != "" && !stored.hasLocalImages &&
		EffectiveLibraryOptions(state.library).EnableLocalImages
	if !deferred.images && !combineCompletion && !imagesProvenUnchanged {
		if sidecarsUnchanged {
			if EffectiveLibraryOptions(state.library).EnableLocalImages {
				if err := state.store.CheckOwnership(state.task.ctx); err != nil {
					return err
				}
			}
		} else {
			if err := state.scanImagesWithKnownAbsence(stored.id, itemType, path, false, !stored.hasLocalImages); err != nil {
				return err
			}
		}
	}
	if probe != nil && !(deferEmbeddedArtwork && deferred.images) {
		if err := state.scanEmbeddedArtwork(stored.id, itemType, path, input.file, *probe); err != nil {
			return err
		}
	}
	state.recordThemePrimary(path, stored.id, itemType)
	if err := state.recordScanSeen(stored.id); err != nil {
		return err
	}
	checked := false
	if combineCompletion {
		// Only a task-owned visit with no stored local images moves images
		// last. Apply the checkpoint policy after complete stable absence;
		// no sidecar or staging write follows this completion boundary.
		completionCheck := func() error {
			*completionChecked = true
			err := state.store.maybePersistProgress(state.task)
			checked = err == nil
			return err
		}
		if sidecarsUnchanged {
			if err := completionCheck(); err != nil {
				return err
			}
		} else {
			if err := state.scanImagesWithKnownAbsence(stored.id, itemType, path, false, true, completionCheck); err != nil {
				return err
			}
		}
	}
	// Long sidecar observations can make the checkpoint due after entry.
	// Cached visits otherwise retain their counters in memory.
	if checked {
		return state.task.ctx.Err()
	}
	*completionChecked = true
	return state.store.maybePersistProgress(state.task)
}

func (state *scanState) writeScannedMediaPrimaryRow(tx pgx.Tx, id, itemType, fullPath, relative string,
	resolved scannedMediaResolved, info os.FileInfo, mediaJSON, localJSON []byte, freshInsert bool) error {
	if freshInsert {
		// Plain INSERT proves via the primary key that id was absent before this
		// write, guaranteeing empty prior catalog, auxiliary, entity, and sidecar state.
		_, err := tx.Exec(state.task.ctx, `INSERT INTO items
			(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path,
			 index_number, parent_index_number, media, file_identity, file_size, modified_at,
			 overview, local_metadata, local_metadata_hash, local_metadata_path)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
			id, state.library.ID, state.root.id,
			resolved.parentID, resolved.name, resolved.sortName, itemType, fullPath, relative,
			resolved.indexNumber, resolved.parentIndex,
			mediaJSON, fileIdentity(info), info.Size(), catalogModifiedTime(info),
			resolved.overview, localJSON, resolved.local.hash, resolved.local.path)
		return err
	}
	// Repeating the same facts need not change the item version. A successful
	// forced probe still repairs associations and publishes accepted progress below.
	_, err := tx.Exec(state.task.ctx, `INSERT INTO items
		(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path,
		 index_number, parent_index_number, media, file_identity, file_size, modified_at,
		 overview, local_metadata, local_metadata_hash, local_metadata_path)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
		ON CONFLICT (id) DO UPDATE SET root_id = EXCLUDED.root_id, parent_id = EXCLUDED.parent_id,
		 name = EXCLUDED.name, sort_name = EXCLUDED.sort_name, type = EXCLUDED.type, path = EXCLUDED.path,
		 is_folder = false,
		 relative_path = EXCLUDED.relative_path, index_number = EXCLUDED.index_number,
		 parent_index_number = EXCLUDED.parent_index_number, media = EXCLUDED.media,
		 overview = EXCLUDED.overview, local_metadata = EXCLUDED.local_metadata,
		 local_metadata_hash = EXCLUDED.local_metadata_hash, local_metadata_path = EXCLUDED.local_metadata_path,
		 file_identity = EXCLUDED.file_identity, file_size = EXCLUDED.file_size,
		 modified_at = EXCLUDED.modified_at, updated_at = now()
		WHERE ROW(items.root_id, items.parent_id, items.name, items.sort_name, items.type, items.path,
			items.is_folder, items.relative_path, items.index_number, items.parent_index_number, items.media,
			items.overview, items.local_metadata, items.local_metadata_hash, items.local_metadata_path,
			items.file_identity, items.file_size, items.modified_at)
		IS DISTINCT FROM ROW(EXCLUDED.root_id, EXCLUDED.parent_id, EXCLUDED.name, EXCLUDED.sort_name,
			EXCLUDED.type, EXCLUDED.path, false, EXCLUDED.relative_path, EXCLUDED.index_number,
			EXCLUDED.parent_index_number, EXCLUDED.media, EXCLUDED.overview, EXCLUDED.local_metadata,
			EXCLUDED.local_metadata_hash, EXCLUDED.local_metadata_path, EXCLUDED.file_identity,
			EXCLUDED.file_size, EXCLUDED.modified_at)`, id, state.library.ID, state.root.id,
		resolved.parentID, resolved.name, resolved.sortName, itemType, fullPath, relative,
		resolved.indexNumber, resolved.parentIndex,
		mediaJSON, fileIdentity(info), info.Size(), catalogModifiedTime(info),
		resolved.overview, localJSON, resolved.local.hash, resolved.local.path)
	return err
}

func (state *scanState) writeScannedMediaPostRowMetadata(tx pgx.Tx, id, path, itemType, nfoKind string,
	stored storedFile, probe *media.Info, resolved scannedMediaResolved, localJSON []byte,
	deferred *scanMetadataImport, freshInsert, knownNoDiskImages, deferEmbeddedArtwork, seek, audioTiming bool, dolbyVision []int,
	beforeCatalog scanCatalogSnapshot, beforeAuxiliary auxiliaryCatalogSnapshot) (bool, error) {
	_, hasMusicSource := musicSourceFromProbe(probe)
	if !freshInsert || (itemType == "Audio" && hasMusicSource) {
		if err := writeScannedMusicSource(state.task.ctx, tx, id, itemType, probe); err != nil {
			return false, err
		}
	}
	// A successful explicit refresh also repairs derived entity associations
	// from the accepted projection, retaining the current overrides and locks.
	if freshInsert && (!hasMusicSource || itemType != "Audio") && len(localJSON) == 0 {
		if err := syncFreshOrdinaryNoNFOMetadata(state.task.ctx, tx, id, resolved.name); err != nil {
			return false, err
		}
	} else if err := syncScannedMetadata(state.task.ctx, tx, id, scannedMetadataOptions{ForceEntities: stored.id == "" || state.task.job.ForceProbe}); err != nil {
		return false, err
	}
	// A freshly inserted Audio item whose verified probe contains no attached
	// picture stream can record its explicit 'none' embedded-artwork cache state
	// inside the primary transaction instead of taking a second sidecar read and
	// owned write transaction after commit.
	inlineAbsentEmbedded := false
	if freshInsert && itemType == "Audio" && probe != nil && probe.ProbeVersion >= media.CurrentProbeVersion &&
		!probeHasAttachedPicture(*probe) && state.store.defersLocalMetadata(state.library, state.task.job) && validImageScanPath(path) {
		options := EffectiveLibraryOptions(state.library)
		if options.EnableLocalImages && options.EnableEmbeddedArtwork {
			if _, enabled := state.store.prober.(embeddedArtworkExtractor); enabled {
				if _, err := tx.Exec(state.task.ctx, `INSERT INTO item_embedded_artwork
					(item_id, source_revision, probe_version, extraction_version, status, failure_code)
					SELECT i.id, `+embeddedArtworkSourceRevisionSQL+`, $2, $3, 'none', ''
					FROM items i WHERE i.id = $1`, id, probe.ProbeVersion, media.EmbeddedArtworkVersion); err != nil {
					return false, err
				}
				inlineAbsentEmbedded = true
			}
		}
	}
	if freshInsert && knownNoDiskImages && !deferEmbeddedArtwork {
		deferred.images = false
	}
	if freshInsert {
		if err := recordCatalogChanges(tx, CatalogChange{
			Kind:               CatalogAdded,
			ItemID:             id,
			LibraryID:          state.library.ID,
			ParentID:           resolved.parentID,
			IsFolder:           false,
			IsCollectionFolder: itemType == "CollectionFolder",
		}); err != nil {
			return false, err
		}
	} else {
		if err := deactivateInvalidThemeChildren(state.task.ctx, tx, []string{id}); err != nil {
			return false, err
		}
		afterCatalog, err := readScanCatalogItem(state.task.ctx, tx, id)
		if err != nil {
			return false, err
		}
		if err := recordScanCatalogChange(tx, state.library.ID, beforeCatalog, afterCatalog, state.task.job.ForceProbe); err != nil {
			return false, err
		}
		if err := beforeAuxiliary.record(state.task.ctx, tx, nil); err != nil {
			return false, err
		}
	}
	if stored.pendingNFO && nfoKind == "" {
		if _, err := tx.Exec(state.task.ctx, `DELETE FROM local_metadata_ingest WHERE item_id=$1`, id); err != nil {
			return false, err
		}
	} else if err := state.queueScannedNFOImport(tx, id, resolved.parentID, false, *deferred); err != nil {
		return false, err
	}
	if seek {
		if err := state.queueVideoSeekIngest(tx, id); err != nil {
			return false, err
		}
	}
	if audioTiming && probe != nil {
		if err := state.queueAudioTimingIngest(tx, id, probe.ProbeVersion); err != nil {
			return false, err
		}
	}
	if err := state.queueDolbyVisionVerification(tx, id, dolbyVision); err != nil {
		return false, err
	}
	return inlineAbsentEmbedded, nil
}

func (state *scanState) commitScannedMediaPrimaryTx(path, relative, fullPath, itemType, nfoKind string,
	input *scannedMediaInput, resolved scannedMediaResolved, deferred *scanMetadataImport,
	knownNoDiskImages, deferEmbeddedArtwork, seek, audioTiming bool, dolbyVision []int,
	checkPair func(pgx.Tx) error, committed *bool) (res scannedMediaCommitResult, resultErr error) {
	stored, info, probe := input.stored, input.info, input.probe
	mediaJSON, err := json.Marshal(probe)
	if err != nil {
		return res, err
	}
	localJSON, err := encodeLocalMetadata(resolved.local)
	if err != nil {
		return res, err
	}
	id := stored.id
	if id == "" {
		id, err = randomID()
		if err != nil {
			return res, err
		}
	}
	res.id = id
	tx, err := state.store.beginOwnedTx(state.task.ctx)
	if err != nil {
		return res, err
	}
	defer func() {
		if !*committed {
			resultErr = errors.Join(resultErr, rollbackSidecarTransaction(tx, resultErr))
		}
	}()
	// Every primary write fences the immutable operation identity before root
	// or item locks, including independent scans using the synchronous path.
	relation, err := lockScanPublicationProgress(scanProbeAuthorityTx{ctx: state.task.ctx, tx: tx}, state.task)
	if err != nil {
		return res, err
	}
	if state.task.job.TaskChildID != "" {
		res.publicationProgress = &relation
	}
	freshInsert := stored.id == "" && input.authority != nil && deferred.nfoReuse == nil
	if input.authority != nil {
		// Skip the early storage proof because this transaction unconditionally
		// executes revalidateScannedMediaBeforeCommit (which revalidates root
		// topology and source files with NFO proof) before tx.Commit and rolls
		// back cleanly on any failure.
		if err := state.checkScanProbeAuthorityWithRelation(tx, path, input, &relation, true); err != nil {
			return res, err
		}
	} else if err := state.store.checkScanOperationRootTx(state.task.ctx, tx, state.task, input.primary.row); err != nil {
		return res, err
	}
	var beforeAuxiliary auxiliaryCatalogSnapshot
	if !freshInsert {
		res.beforeCatalog, err = readScanCatalogItem(state.task.ctx, tx, id)
		if err != nil {
			return res, err
		}
		if res.beforeCatalog.present && res.beforeCatalog.change.LibraryID != state.library.ID {
			return res, fmt.Errorf("%w: scanned item belongs to another library", ErrUnavailable)
		}
		if deferred.nfoReuse != nil {
			if err := deferred.nfoReuse.check(state.task.ctx, tx, input.primary.row); err != nil {
				return res, err
			}
		}
	}
	if err := checkPair(tx); err != nil {
		return res, err
	}
	if !freshInsert {
		beforeAuxiliary, err = readAuxiliaryChildCatalogSnapshot(state.task.ctx, tx, id)
		if err != nil {
			return res, err
		}
	}
	if err := state.writeScannedMediaPrimaryRow(tx, id, itemType, fullPath, relative, resolved, info, mediaJSON, localJSON, freshInsert); err != nil {
		return res, err
	}
	res.inlineAbsentEmbed, err = state.writeScannedMediaPostRowMetadata(tx, id, path, itemType, nfoKind, stored, probe, resolved, localJSON,
		deferred, freshInsert, knownNoDiskImages, deferEmbeddedArtwork, seek, audioTiming, dolbyVision, res.beforeCatalog, beforeAuxiliary)
	if err != nil {
		return res, err
	}
	candidateProgress := state.task.job
	if stored.id == "" {
		candidateProgress.Added++
	} else {
		candidateProgress.Updated++
	}
	progressInItemTx, committedProgress, err := state.writeScannedMediaProgress(tx, res.publicationProgress, candidateProgress)
	if err != nil {
		return res, err
	}
	if err := state.revalidateScannedMediaBeforeCommit(tx, path, input, resolved.nfoProof); err != nil {
		return res, err
	}
	if err := tx.Commit(state.task.ctx); err != nil {
		return res, err
	}
	*committed = true
	savedProgress := candidateProgress
	if res.publicationProgress != nil {
		// Probe workers may still read the immutable operation identity. Refresh
		// accepted progress without rewriting those shared identity fields.
		state.task.job.Scanned, state.task.job.Added, state.task.job.Updated =
			committedProgress.Scanned, committedProgress.Added, committedProgress.Updated
		savedProgress = committedProgress
	} else {
		state.task.job.Added, state.task.job.Updated = candidateProgress.Added, candidateProgress.Updated
	}
	state.task.recordSavedProgress(savedProgress, time.Now())
	if progressInItemTx {
		state.store.notifyScanUpdate()
	}
	return res, nil
}

func (state *scanState) writeScannedMediaProgress(tx pgx.Tx, publicationProgress *taskScanRelation, candidateProgress Job) (bool, Job, error) {
	if publicationProgress != nil {
		// The task rows were locked before catalog rows. Publish their accepted
		// counters atomically with this primary item, without changing memory
		// until its transaction has actually committed.
		committedProgress, err := writeScanPublicationProgress(scanProbeAuthorityTx{ctx: state.task.ctx, tx: tx}, *publicationProgress, candidateProgress)
		if err != nil {
			return false, Job{}, err
		}
		return true, committedProgress, nil
	}
	// Independent scans retain their existing primary-item checkpoint.
	progressInItemTx := false
	err := tx.QueryRow(state.task.ctx, `UPDATE scan_jobs SET scanned = $2, added = $3, updated = $4
		WHERE id = $1 AND task_child_id IS NULL AND status = 'Running' AND NOT cancel_requested
		RETURNING true`, state.task.job.ID, candidateProgress.Scanned, candidateProgress.Added, candidateProgress.Updated).Scan(&progressInItemTx)
	if errors.Is(err, pgx.ErrNoRows) {
		// Do not commit a primary item after its scan job stopped accepting
		// progress; finalization will resolve the terminal job state.
		return false, Job{}, ErrUnavailable
	}
	return progressInItemTx, Job{}, err
}

func (state *scanState) revalidateScannedMediaBeforeCommit(tx pgx.Tx, path string, input *scannedMediaInput, nfoProof *scannedNFOProof) error {
	if input.authority != nil {
		if err := state.task.ctx.Err(); err != nil {
			return err
		}
		if state.store.closing.Load() {
			return ErrUnavailable
		}
		if err := state.revalidateScanProbeStorageWithNFO(tx, path, input, nfoProof); err != nil {
			return err
		}
		if err := state.task.ctx.Err(); err != nil {
			return err
		}
		if state.store.closing.Load() {
			return ErrUnavailable
		}
	} else if err := input.primary.revalidatePublicationNFO(tx, nfoProof); err != nil {
		return err
	}
	if err := state.task.ctx.Err(); err != nil {
		return err
	}
	if state.store.closing.Load() {
		return ErrUnavailable
	}
	return nil
}

func (state *scanState) finishCommittedScannedMediaSidecars(path, itemType string, input *scannedMediaInput,
	commitRes scannedMediaCommitResult, deferred scanMetadataImport, obs scannedMediaSidecarObs,
	deferEmbeddedArtwork bool, completionChecked *bool) error {
	stored, probe := input.stored, input.probe
	// A newly allocated ID absent before the successful primary write has no
	// older subtitle or image rows because both sidecar tables reference items(id).
	// When the directory listing also verified no subtitle candidates, skip the
	// redundant empty-subtitle scan, ownership lock, and bitmap existence query.
	knownNoExistingSubtitles := stored.id == "" && !commitRes.beforeCatalog.present
	if !(obs.knownNoDiskSubtitles && knownNoExistingSubtitles) {
		if err := state.scanSubtitles(commitRes.id, path, probe); err != nil {
			return err
		}
	}
	// A newly allocated ID absent before the successful primary write had no
	// older image rows: item_images requires an existing item through its FK.
	// Renames reuse stored.id and must retain that item's captured image state.
	knownNoLocalImages := stored.id != "" && !stored.hasLocalImages || stored.id == "" && !commitRes.beforeCatalog.present
	if !deferred.images && !(obs.knownNoDiskImages && stored.id == "" && !commitRes.beforeCatalog.present) {
		if err := state.scanImagesWithKnownAbsence(commitRes.id, itemType, path, false, knownNoLocalImages); err != nil {
			return err
		}
	}
	if probe != nil && !commitRes.inlineAbsentEmbed && !deferEmbeddedArtwork {
		if err := state.scanEmbeddedArtwork(commitRes.id, itemType, path, input.file, *probe); err != nil {
			return err
		}
	}
	state.recordThemePrimary(path, commitRes.id, itemType)
	if err := state.recordScanSeen(commitRes.id); err != nil {
		return err
	}
	*completionChecked = true
	if commitRes.publicationProgress != nil {
		// A committed primary followed by sidecars has a distinct final task
		// fence. Keep accepted counters atomic and repair a later cancellation.
		return state.store.checkCachedTaskScanProgress(state.task)
	}
	return state.store.maybePersistProgress(state.task)
}

func (state *scanState) publishScannedMediaAttempt(path, kind string, current hierarchy, input *scannedMediaInput, committed *bool,
	rejectNFO, skipNFORecovery bool) (resultErr error) {
	completionRequired, completionChecked := false, false
	defer func() {
		if completionRequired && !completionChecked {
			if resultErr != nil {
				// Failed sidecar work still forces canonical cancellation/accepted
				// prefix repair without replacing the original failure.
				resultErr = errors.Join(resultErr, state.store.checkCachedTaskScanProgress(state.task))
			} else {
				resultErr = state.store.maybePersistProgress(state.task)
			}
		}
	}()
	info, stored, probe := input.info, input.stored, input.probe
	relative := filepath.ToSlash(path)
	cls := state.classifyScannedMedia(path, kind, current, probe)
	candidates, nfoKind := fileNFOCandidates(path, cls.itemType)
	deferred := state.metadataImport(path, cls.itemType, false)
	deferred.index, deferred.parentIndex, deferred.parentDefined = cls.indexNumber, cls.parentIndex, cls.parentNumberDefined
	pairParent := cls.parentID
	if cls.needVirtualSeason {
		pairParent = ""
	}
	fullPath := filepath.Join(state.root.path, path)
	checkDeferredNFO := deferred.nfo && !rejectNFO && input.unchanged && stored.id != "" && !stored.pendingNFO &&
		stored.rootID == state.root.id && stored.relativePath == relative && stored.path == fullPath &&
		stored.itemType == cls.itemType && (cls.needVirtualSeason || stored.parentID == cls.parentID) &&
		stored.identity != "" && samePersistedFileIdentity(info, stored.identity) &&
		probe.FileChangeTimeNs > 0 && probe.FileChangeTimeNs == media.FileChangeTime(info)
	pairSource, nfoProof, err := state.prepareScannedNFO(input, path, cls.itemType, pairParent, &deferred, checkDeferredNFO)
	if err != nil {
		return err
	}
	// When a deferred fast scan already observed that none of this item's
	// candidate NFO files existed and no prior or pending local NFO layer needs
	// reconciliation, prove NFO absence inline so the item does not enter the
	// import_nfo policy gate.
	directoryPath := filepath.Clean(filepath.Dir(path))
	var walkAbsentLease *scannedDirectoryLease
	if deferred.nfo && !rejectNFO && !checkDeferredNFO && !stored.pendingNFO &&
		stored.local.value == nil && stored.local.hash == "" && stored.local.path == "" &&
		validImageScanPath(path) {
		if lease, absent := state.walkNFOAbsent(directoryPath, candidates); absent {
			walkAbsentLease = lease
			if nfoProof == nil && deferred.directoryIdentity != "" {
				nfoProof = &scannedNFOProof{directory: directoryPath, identity: deferred.directoryIdentity}
			}
		}
	}
	var dirLease *scannedDirectoryLease
	if state.activeDirs != nil {
		dirLease = state.activeDirs[directoryPath]
	}
	binding, err := pairSource.readBinding(state.task.ctx, state.store.pool, false)
	if err != nil {
		return err
	}
	seek := state.defersVideoSeek(cls.itemType, probe)
	audioTiming := state.defersAudioTiming(cls.itemType, probe)
	dolbyVision := state.pendingDolbyVision(cls.itemType, probe)
	deferEmbeddedArtwork := state.shouldDeferEmbeddedArtwork(path, cls.itemType, probe)
	warmHint := input.warmImageHint
	if warmHint != nil && warmHint.id != stored.id {
		warmHint = nil
	}
	// Sidecar absence is authoritative only while this media pathname still
	// names the opened file. A concurrent directory move is not NFO deletion.
	obs, err := state.observeScannedMediaSidecars(path, directoryPath, cls.itemType, nfoKind, candidates,
		input, deferred, nfoProof, checkDeferredNFO, rejectNFO, skipNFORecovery, walkAbsentLease, dirLease, warmHint)
	if err != nil {
		return err
	}
	if obs.sidecarObservation.sourceChanged || obs.pathErr != nil || !obs.currentInfo.Mode().IsRegular() || !sameMediaSourceFile(info, obs.currentInfo) {
		state.warnings++
		return state.store.persistProgress(state.task)
	}
	if obs.provedAbsentNFO {
		deferred.nfo = false
	}
	resolved, err := state.resolveScannedMediaMetadata(path, relative, fullPath, nfoKind, cls,
		input, binding, &deferred, nfoProof, obs, checkDeferredNFO, skipNFORecovery)
	if err != nil {
		return err
	}
	checkPair := func(tx pgx.Tx) error {
		return pairSource.checkBinding(state.task.ctx, tx, resolved.local.pair, errScannedNFOChanged)
	}
	if stored.id != "" && !resolved.changed {
		return state.finishUnchangedScannedMedia(path, cls.itemType, input, deferred, obs, warmHint,
			seek, audioTiming, dolbyVision, deferEmbeddedArtwork, resolved.nfoProof, checkPair, &completionRequired, &completionChecked)
	}
	if cls.itemType == "Audio" || stored.itemType == "Audio" {
		state.queueMusicParent(stored.parentID)
		state.queueMusicParent(resolved.parentID)
	}
	commitRes, err := state.commitScannedMediaPrimaryTx(path, relative, fullPath, cls.itemType, nfoKind,
		input, resolved, &deferred, obs.knownNoDiskImages, deferEmbeddedArtwork, seek, audioTiming, dolbyVision, checkPair, committed)
	if err != nil {
		return err
	}
	if commitRes.publicationProgress != nil {
		completionRequired = true
	}
	return state.finishCommittedScannedMediaSidecars(path, cls.itemType, input, commitRes, deferred, obs, deferEmbeddedArtwork, &completionChecked)
}

func (state *scanState) folder(relative, path, name, itemType, parentID string, indexNumber int, nfoRelative ...string) (string, error) {
	var rejectNFO, skipNFORecovery bool
	for {
		warnings, conflicts := state.warnings, state.numberingConflicts
		committed := false
		id, err := state.folderAttempt(relative, path, name, itemType, parentID, indexNumber, &committed, rejectNFO, skipNFORecovery, nfoRelative...)
		if !committed && !skipNFORecovery && scanPublicationErrorOnly(err, errNFORecoveryDirectoryChanged) {
			state.warnings, state.numberingConflicts = warnings, conflicts
			skipNFORecovery = true
			continue
		}
		if !committed && !rejectNFO && scanPublicationErrorOnly(err, errScannedNFOChanged) {
			state.warnings, state.numberingConflicts = warnings, conflicts
			rejectNFO = true
			continue
		}
		if committed || !sidecarAdmissionRetryable(err) {
			return id, err
		}
		// The failed attempt has rolled back and retired its source witnesses.
		// Capacity waiting never retains catalog ownership or a transaction.
		state.warnings, state.numberingConflicts = warnings, conflicts
		if err := state.waitSidecarScanAdmission(); err != nil {
			return "", scanReadFailure(err)
		}
	}
}

func (state *scanState) folderAttempt(relative, path, name, itemType, parentID string, indexNumber int, committed *bool,
	rejectNFO, skipNFORecovery bool, nfoRelative ...string) (_ string, resultErr error) {
	if !strings.HasPrefix(relative, "//") && (state.themePathReserved(filepath.ToSlash(relative)) || state.extraPathReserved(filepath.ToSlash(relative))) {
		return "", fmt.Errorf("%w: a permanently reserved auxiliary path cannot become an ordinary folder", ErrUnavailable)
	}
	metadataPath := relative
	if strings.HasPrefix(relative, "//") {
		metadataPath = ""
	}
	if len(nfoRelative) != 0 {
		metadataPath = nfoRelative[0]
	}
	virtual := scannedVirtualFolder{path: path, name: name, itemType: itemType, parentID: parentID, indexNumber: indexNumber}
	if metadataPath == "" && strings.HasPrefix(relative, "//") {
		if cached, exists := state.virtualFolders[relative]; exists && cached.sameInput(virtual) {
			if _, err := state.readPrimaryScanAuthority(state.task.ctx); err != nil {
				return "", err
			}
			if err := state.recordScanSeen(cached.id); err != nil {
				return "", err
			}
			return cached.id, nil
		}
	}
	// A source-backed visit or different input supersedes an earlier virtual
	// publication at this path, even if the old input appears again later.
	delete(state.virtualFolders, relative)
	if fastID, handled, err := state.tryUnchangedFolderFastPath(relative, metadataPath, path, name, itemType, parentID, indexNumber, rejectNFO); err != nil {
		return "", err
	} else if handled {
		return fastID, nil
	}
	var source *scanFolderSource
	if metadataPath != "" {
		var err error
		source, err = state.prepareFolderSource(metadataPath)
		if err != nil {
			return "", scanReadFailure(err)
		}
		defer func() { resultErr = errors.Join(resultErr, source.Close()) }()
	}
	deferred := state.metadataImport(metadataPath, itemType, true)
	if metadataPath == "" {
		deferred = state.virtualMetadataImport(relative, itemType)
	} else if itemType == "MusicAlbum" && strings.HasPrefix(relative, "//") {
		// Virtual root album ("//album/root") maps to "." only during scan; keep
		// its local artwork import synchronous.
		deferred.images = false
	}
	deferred.index = indexNumber
	var local localMetadata
	var err error
	if deferred.nfo {
		local, err = state.deferredFolderNFO(relative, path, itemType, parentID, source, &deferred, rejectNFO, skipNFORecovery)
	} else {
		if rejectNFO {
			deferred.nfoCheck = scanNFOPending
		}
		local, err = state.folderLocalMetadataWithSource(relative, metadataPath, itemType, indexNumber, source, &deferred, skipNFORecovery)
	}
	if err != nil {
		return "", err
	}
	var knownNoDiskFolderImages bool
	if EffectiveLibraryOptions(state.library).EnableLocalImages && source != nil && source.observedInfo != nil &&
		metadataPath != "" && !strings.HasPrefix(relative, "//") {
		knownNoDiskFolderImages = state.cacheWalkImagesAbsent(filepath.Clean(metadataPath), source.observedInfo, itemType, metadataPath, true)
	}
	name, sortName, overview := describeFromLocal(name, local)
	localJSON, err := encodeLocalMetadata(local)
	if err != nil {
		return "", err
	}
	id, err := randomID()
	if err != nil {
		return "", err
	}
	if state.emptyAtStart && !state.task.job.ForceProbe && !rejectNFO && !skipNFORecovery &&
		metadataPath != "" && !strings.HasPrefix(relative, "//") && itemType != "MusicAlbum" &&
		len(localJSON) == 0 && deferred.nfoReuse == nil && deferred.nfoRecovery == nil &&
		deferred.nfoCheck == scanNFOUnchanged && !deferred.recheckOnly &&
		(deferred.images || knownNoDiskFolderImages) && source != nil && source.expected != nil &&
		!state.flushingFreshFolders {
		entry := pendingFreshFolder{
			id: id, relative: relative, metadataPath: metadataPath, path: path,
			name: name, sortName: sortName, overview: overview, itemType: itemType,
			parentID: parentID, indexNumber: indexNumber,
			localHash: local.hash, localPath: local.path, deferred: deferred,
			expected: source.expected, nfoProof: source.nfoProof,
			knownNoDiskFolderImgs: knownNoDiskFolderImages, nfoRelative: nfoRelative,
		}
		if err := state.enqueueFreshFolder(entry); err != nil {
			return "", err
		}
		*committed = true
		return id, nil
	}
	if !state.flushingFreshFolders {
		if err := state.flushPendingFreshFolders(); err != nil {
			return "", err
		}
	}
	insertID := id
	granted, err := state.readPrimaryScanAuthority(state.task.ctx)
	if err != nil {
		return "", err
	}
	tx, err := state.store.beginOwnedTx(state.task.ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		if !*committed {
			resultErr = errors.Join(resultErr, rollbackSidecarTransaction(tx, resultErr))
		}
	}()
	if _, err := lockScanPublicationProgress(scanProbeAuthorityTx{ctx: state.task.ctx, tx: tx}, state.task); err != nil {
		return "", err
	}
	if err := state.store.checkScanOperationRootTx(state.task.ctx, tx, state.task, granted); err != nil {
		return "", err
	}
	var beforeCatalog scanCatalogSnapshot
	var beforeAuxiliary auxiliaryCatalogSnapshot
	freshFolder := false
	// When the library started completely empty and this physical directory has
	// no NFO reuse check, attempt a conflict-safe fresh INSERT directly to prove
	// absence without first querying items or auxiliary child snapshots.
	if state.emptyAtStart && !strings.HasPrefix(relative, "//") && deferred.nfoReuse == nil {
		var insertedID string
		insertErr := tx.QueryRow(state.task.ctx, `INSERT INTO items
			(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path, is_folder, index_number,
			 overview, local_metadata, local_metadata_hash, local_metadata_path)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,true,$10,$11,$12,$13,$14)
			ON CONFLICT (root_id, relative_path) DO NOTHING
			RETURNING id`, id, state.library.ID, state.root.id, parentID, name, sortName, itemType, path, relative, indexNumber,
			overview, localJSON, local.hash, local.path).Scan(&insertedID)
		if insertErr == nil && insertedID == insertID {
			freshFolder = true
		} else if insertErr != nil && !errors.Is(insertErr, pgx.ErrNoRows) {
			return "", insertErr
		}
	}
	if !freshFolder {
		beforeCatalog, err = readScanCatalogFolder(state.task.ctx, tx, state.root.id, relative)
		if err != nil {
			return "", err
		}
		if beforeCatalog.present && beforeCatalog.change.LibraryID != state.library.ID {
			return "", fmt.Errorf("%w: scanned folder belongs to another library", ErrUnavailable)
		}
		if deferred.nfoReuse != nil {
			if err := deferred.nfoReuse.check(state.task.ctx, tx, source.row); err != nil {
				return "", err
			}
		}
		if !beforeCatalog.present && deferred.nfoReuse == nil {
			// Plain INSERT proves via the primary key and (root_id, relative_path)
			// uniqueness that this folder did not exist before this write.
			_, err = tx.Exec(state.task.ctx, `INSERT INTO items
				(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path, is_folder, index_number,
				 overview, local_metadata, local_metadata_hash, local_metadata_path)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,true,$10,$11,$12,$13,$14)`,
				id, state.library.ID, state.root.id, parentID, name, sortName, itemType, path, relative, indexNumber,
				overview, localJSON, local.hash, local.path)
			if err != nil {
				return "", err
			}
			freshFolder = true
		} else {
			auxiliaryID := id
			if beforeCatalog.present {
				auxiliaryID = beforeCatalog.change.ItemID
			}
			beforeAuxiliary, err = readAuxiliaryChildCatalogSnapshot(state.task.ctx, tx, auxiliaryID)
			if err != nil {
				return "", err
			}
			err = tx.QueryRow(state.task.ctx, `INSERT INTO items
				(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path, is_folder, index_number,
				 overview, local_metadata, local_metadata_hash, local_metadata_path)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,true,$10,$11,$12,$13,$14)
				ON CONFLICT (root_id, relative_path) DO UPDATE SET parent_id = EXCLUDED.parent_id,
				type = EXCLUDED.type,
				is_folder = true, media = NULL, file_identity = '', file_size = 0, modified_at = NULL,
				parent_index_number = 0,
				local_metadata = EXCLUDED.local_metadata,
				local_metadata_hash = EXCLUDED.local_metadata_hash, local_metadata_path = EXCLUDED.local_metadata_path,
				path = EXCLUDED.path, index_number = EXCLUDED.index_number, updated_at = now()
				WHERE ROW(items.parent_id, items.type, items.is_folder, items.media, items.file_identity,
					items.file_size, items.modified_at, items.parent_index_number, items.local_metadata,
					items.local_metadata_hash, items.local_metadata_path, items.path, items.index_number)
				IS DISTINCT FROM ROW(EXCLUDED.parent_id, EXCLUDED.type, true, NULL::jsonb, ''::text,
					0::bigint, NULL::timestamptz, 0, EXCLUDED.local_metadata,
					EXCLUDED.local_metadata_hash, EXCLUDED.local_metadata_path, EXCLUDED.path, EXCLUDED.index_number)
				RETURNING id`, id, state.library.ID, state.root.id, parentID, name, sortName, itemType, path, relative, indexNumber,
				overview, localJSON, local.hash, local.path).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) && beforeCatalog.present {
				// The conflicting row was locked before the upsert. A distinctness guard
				// retains its identity even when PostgreSQL returns no updated row.
				id, err = beforeCatalog.change.ItemID, nil
			}
			if err != nil {
				return "", err
			}
		}
	}
	if !freshFolder && itemType != "MusicAlbum" {
		if err := writeScannedMusicSource(state.task.ctx, tx, id, itemType, nil); err != nil {
			return "", err
		}
	}
	// Existing display fields may contain administrator or online overlays.
	// Supply the incoming automatic base directly instead of transiently
	// replacing those display fields on every physical-directory visit.
	if freshFolder && len(localJSON) == 0 {
		if err := syncFreshOrdinaryNoNFOMetadata(state.task.ctx, tx, id, name); err != nil {
			return "", err
		}
	} else if err := syncScannedMetadata(state.task.ctx, tx, id, scannedMetadataOptions{
		Base: &scannedMetadataBase{Name: name, SortName: sortName, Overview: overview}, ForceEntities: id == insertID,
	}); err != nil {
		return "", err
	}
	var afterCatalog scanCatalogSnapshot
	if freshFolder {
		if err := recordCatalogChanges(tx, CatalogChange{
			Kind:               CatalogAdded,
			ItemID:             id,
			LibraryID:          state.library.ID,
			ParentID:           parentID,
			IsFolder:           true,
			IsCollectionFolder: itemType == "CollectionFolder",
		}); err != nil {
			return "", err
		}
	} else {
		if err := deactivateInvalidThemeChildren(state.task.ctx, tx, []string{id}); err != nil {
			return "", err
		}
		afterCatalog, err = readScanCatalogItem(state.task.ctx, tx, id)
		if err != nil {
			return "", err
		}
		// ForceProbe refreshes media files. A directory has no successful probe to
		// invalidate, so its notifications still require changed effective facts.
		if err := recordScanCatalogChange(tx, state.library.ID, beforeCatalog, afterCatalog, false); err != nil {
			return "", err
		}
		if err := recordMusicAlbumReferenceChanges(state.task.ctx, tx, state.library.ID, id, beforeCatalog, afterCatalog); err != nil {
			return "", err
		}
		if err := beforeAuxiliary.record(state.task.ctx, tx, nil); err != nil {
			return "", err
		}
	}
	if !beforeCatalog.present && id == insertID && knownNoDiskFolderImages {
		deferred.images = false
	}
	if deferred.nfoCheck != scanNFOUnchanged || deferred.nfoRecovery != nil {
		if err := state.queueScannedNFOImport(tx, id, parentID, true, deferred); err != nil {
			return "", err
		}
	} else if err := state.queueFolderMetadataImport(tx, id, beforeCatalog.folderItemType, itemType, deferred); err != nil {
		return "", err
	}
	if source != nil {
		if err := source.final(state.task.ctx, tx); err != nil {
			if scanPublicationErrorOnly(err, errScannedNFOChanged) || scanPublicationErrorOnly(err, errNFORecoveryDirectoryChanged) {
				return "", err
			}
			return "", scanReadFailure(err)
		}
	}
	if err := state.task.ctx.Err(); err != nil {
		return "", err
	}
	if state.store.closing.Load() {
		return "", ErrUnavailable
	}
	queueAlbumRefresh := false
	if itemType == "MusicAlbum" {
		queueAlbumRefresh = freshFolder || !beforeCatalog.present || beforeCatalog.change.ItemID != id || state.task.job.ForceProbe ||
			beforeCatalog.folderItemType != itemType || beforeCatalog.properties != afterCatalog.properties
		if !queueAlbumRefresh {
			var hasMusicSource bool
			if err := tx.QueryRow(state.task.ctx, `SELECT COALESCE(music_source IS NOT NULL AND music_source <> '{}'::jsonb, false)
				FROM item_metadata_state WHERE item_id = $1`, id).Scan(&hasMusicSource); err != nil {
				return "", err
			}
			queueAlbumRefresh = !hasMusicSource
		}
	}
	if err := tx.Commit(state.task.ctx); err != nil {
		return "", err
	}
	*committed = true
	if queueAlbumRefresh {
		state.queueMusicParent(id)
	}
	if metadataPath != "" && !deferred.images && !(knownNoDiskFolderImages && !beforeCatalog.present && id == insertID) {
		// Use this committed folder's exact identity. Raw image rows include
		// obsolete roots that the public image projection may no longer expose.
		knownNoLocalImages := !beforeCatalog.present && id == insertID ||
			beforeCatalog.present && beforeCatalog.change.ItemID == id && !beforeCatalog.hasLocalImages
		if err := state.scanImagesWithKnownAbsence(id, itemType, metadataPath, true, knownNoLocalImages); err != nil {
			return "", err
		}
	}
	if err := state.recordScanSeen(id); err != nil {
		return "", err
	}
	if metadataPath == "" && strings.HasPrefix(relative, "//") {
		state.cacheVirtualFolder(relative, virtual, id)
	}
	return id, nil
}

const storedFileColumns = `id, root_id, relative_path, file_identity, file_size, modified_at, media, COALESCE(parent_id, ''), path, name, type,
	sort_name, overview, index_number, parent_index_number, local_metadata, local_metadata_hash, local_metadata_path,
	(SELECT jsonb_build_object('Name', ms.automatic->'Name', 'SortName', ms.automatic->'SortName',
		'Overview', ms.automatic->'Overview', 'IndexNumber', ms.automatic->'IndexNumber',
		'ParentIndexNumber', ms.automatic->'ParentIndexNumber',
		'ScanSortName',CASE WHEN ms.automatic_sort_name_explicit THEN COALESCE(ms.automatic->>'SortName','')
		ELSE (SELECT CASE WHEN cardinality(sort_remove_words)>0
			THEN goby_generated_sort_name(ms.automatic->>'Name',sort_remove_words) END FROM managed_settings WHERE id=1) END)
		FROM item_metadata_state ms WHERE ms.item_id = items.id),
	EXISTS (SELECT 1 FROM item_images im WHERE im.item_id = items.id),
	CASE WHEN type IN ('Episode','Movie') THEN EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id=items.id AND q.import_nfo) ELSE false END`

func readStoredFile(row rowScanner) (storedFile, error) {
	return readStoredFileAccepted(row, nil)
}

func readStoredFileAccepted(row rowScanner, acceptID func(string) bool) (storedFile, error) {
	var item storedFile
	var raw, localRaw, automaticRaw []byte
	err := row.Scan(&item.id, &item.rootID, &item.relativePath, &item.identity, &item.size, &item.modified, &raw, &item.parentID, &item.path, &item.name, &item.itemType,
		&item.sortName, &item.overview, &item.indexNumber, &item.parentIndexNumber, &localRaw, &item.local.hash, &item.local.path, &automaticRaw, &item.hasLocalImages, &item.pendingNFO)
	if err != nil {
		return storedFile{}, err
	}
	// A claim-excluded row was previously filtered by PostgreSQL. Reject it
	// before decoding metadata so it cannot introduce a new parse failure.
	if acceptID != nil && !acceptID(item.id) {
		return storedFile{}, pgx.ErrNoRows
	}
	if len(raw) > 0 && string(raw) != "null" {
		item.media = &media.Info{}
		if err := json.Unmarshal(raw, item.media); err != nil {
			return storedFile{}, err
		}
	}
	if err := decodeLocalMetadata(localRaw, &item.local); err != nil {
		return storedFile{}, err
	}
	if len(automaticRaw) != 0 && string(automaticRaw) != "null" {
		automatic, err := decodeMetadataValues(automaticRaw)
		if err != nil {
			return storedFile{}, err
		}
		item.automatic = &automatic
		var sorting struct{ ScanSortName *string }
		if err := json.Unmarshal(automaticRaw, &sorting); err != nil {
			return storedFile{}, err
		}
		item.scanSortName = sorting.ScanSortName
	}
	return item, nil
}

func (state *scanState) findStoredFileForRole(relative string, info os.FileInfo, role scannedMediaRole) (storedFile, error) {
	// The exact lookup already has a scanner-approved path. Keep attachment
	// role compatibility here; only the inode fallback needs a path filter.
	visibility := database.OrdinaryItemRoleSQL("items")
	switch role {
	case scannedRoleTheme:
		visibility = "NOT EXISTS(SELECT 1 FROM item_extra_resources role WHERE role.resource_item_id=items.id)"
	case scannedRoleExtra:
		visibility = "NOT EXISTS(SELECT 1 FROM item_theme_resources role WHERE role.resource_item_id=items.id)"
	case scannedRoleOrdinary:
	default:
		return storedFile{}, fmt.Errorf("%w: unknown scanned media role", ErrInvalidInput)
	}
	// Read role compatibility and metadata in one snapshot of the unique path.
	if state.emptyAtStart && role == scannedRoleOrdinary {
		// An initially empty library has no pre-existing ordinary items at this
		// path or inode; skip both guaranteed-miss pooled lookups on cold scans.
		return storedFile{}, nil
	}
	if role == scannedRoleOrdinary && state.rootForceProbeFilesPrefetched {
		if cached, ok := state.prefetchedForceProbeFiles[relative]; ok {
			delete(state.prefetchedForceProbeFiles, relative)
			if state.scannedIDAvailable(cached.id, relative, role) {
				return cached, nil
			}
		}
	}
	// Reject a permanent opposite role before claims or JSON decoding, including
	// inactive resources whose pathname must never acquire a fresh identity.
	var mode pgx.QueryExecMode
	if role == scannedRoleOrdinary {
		mode = state.store.scanPooledReadMode
	}
	args := []any{mode, state.root.id, relative}
	if mode == 0 {
		args = args[1:]
	}
	row := scannedRoleRow{row: state.store.pool.QueryRow(state.task.ctx,
		"SELECT "+storedFileColumns+", ("+visibility+") FROM items WHERE root_id = $1 AND relative_path = $2",
		args...)}
	stored, err := readStoredFileAccepted(row, func(id string) bool { return state.scannedIDAvailable(id, relative, role) })
	if err == nil {
		return stored, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return storedFile{}, err
	}
	if state.emptyAtStart {
		// An initially empty library has no pre-existing media rows to match as
		// rename candidates; skip the secondary file_identity lookup entirely.
		return storedFile{}, nil
	}
	identity := fileIdentity(info)
	if identity == "" {
		return storedFile{}, nil
	}
	// An inode match is only a rename candidate when the old path disappeared.
	// Size and modification time reduce accidental reuse after inode recycling.
	// Filter already-claimed identities in memory while streaming ordered rows
	// so large libraries avoid sending all visited IDs in a SQL array parameter
	// while still preserving the 8-unclaimed-candidate window.
	const maxRenameCandidates = 8
	rows, err := state.store.pool.Query(state.task.ctx, "SELECT "+storedFileColumns+` FROM items
		WHERE library_id = $1 AND file_identity = $2 AND file_identity <> '' AND NOT is_folder AND file_size = $3
		AND modified_at = $4 AND `+database.CatalogPathVisibleSQL("items")+` AND `+visibility+` ORDER BY created_at, id`,
		state.library.ID, identity, info.Size(), catalogModifiedTime(info))
	if err != nil {
		return storedFile{}, err
	}
	candidates := make([]storedFile, 0, maxRenameCandidates)
	for rows.Next() {
		candidate, err := readStoredFileAccepted(rows, func(id string) bool { return state.scannedIDAvailable(id, relative, role) })
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			rows.Close()
			return storedFile{}, err
		}
		candidates = append(candidates, candidate)
		if len(candidates) == maxRenameCandidates {
			break
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return storedFile{}, err
	}
	for _, candidate := range candidates {
		absent, err := state.scannedRenameCandidateAbsent(candidate)
		if err != nil {
			return storedFile{}, err
		}
		if absent {
			return candidate, nil
		}
	}
	return storedFile{}, nil
}

// Catalog lookup has completed before this source observation acquires I/O.
// An inaccessible old path is not absence and cannot transfer its item ID.
func (state *scanState) scannedRenameCandidateAbsent(candidate storedFile) (_ bool, resultErr error) {
	granted, err := state.store.readScanOperationRoot(state.task.ctx, state.task, candidate.rootID)
	if errors.Is(err, ErrRootBindingConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	operation := state.walkIO
	if candidate.rootID != state.root.id || operation == nil {
		operation, err = state.store.prepareScanOperationRootIO(state.task.ctx, state.task,
			[]mediaSourceRootHint{{root: granted.root, bindingRevision: granted.revision}})
		if err != nil {
			return false, err
		}
		defer func() { resultErr = errors.Join(resultErr, scanReadFailure(operation.Close())) }()
	} else if !state.walkRow.same(granted) {
		return false, ErrRootBindingConflict
	}
	absent := false
	err = operation.Run(state.task.ctx, candidate.rootID, primaryio.Background, func(work context.Context) (resultErr error) {
		current, err := state.store.readScanOperationAuthority(work, state.task, granted.root)
		if err != nil {
			return err
		}
		if !granted.same(current) {
			return ErrRootBindingConflict
		}
		oldRoot := state.opened
		if candidate.rootID != state.root.id {
			oldRoot, err = state.store.openScanOperationRoot(work, state.task, granted.root)
			if err != nil {
				if !state.store.Available() || errors.Is(err, ErrTaskScanInactive) {
					return err
				}
				if work.Err() != nil || errors.Is(err, errSidecarRetirementUnknown) {
					return errors.Join(err, work.Err())
				}
				return nil
			}
			defer func() { resultErr = errors.Join(resultErr, closeDirectoryPrimaryRoot(work, oldRoot)) }()
		}
		_, err = oldRoot.Lstat(filepath.FromSlash(candidate.relativePath))
		absent = errors.Is(err, os.ErrNotExist)
		return work.Err()
	})
	return absent, err
}

func ignoredName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "~") || strings.HasSuffix(lower, ".tmp") || strings.HasSuffix(lower, ".part") || strings.HasSuffix(lower, ".partial") || strings.HasSuffix(lower, ".download") || strings.HasSuffix(name, "~")
}

func cleanName(name string) string {
	return strings.Join(strings.Fields(strings.NewReplacer(".", " ", "_", " ").Replace(name)), " ")
}

func containsAudio(entries []os.DirEntry) bool {
	// The walker already filtered these entries using their root-relative
	// theme classification. Reclassifying a basename changes that context and
	// can reject ordinary Linux names such as C:Track.mp3.
	for _, entry := range entries {
		if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 && !ignoredName(entry.Name()) && extensionKind(entry.Name()) == "audio" {
			return true
		}
	}
	return false
}

func extensionKind(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".m4v", ".webm", ".mpg", ".mpeg", ".ts", ".m2ts", ".mts", ".vob", ".ogv", ".3gp":
		return "video"
	case ".mp3", ".flac", ".m4a", ".aac", ".ogg", ".opus", ".wav", ".wma", ".aiff", ".aif", ".alac", ".ape", ".mka":
		return "audio"
	default:
		return ""
	}
}

// PostgreSQL timestamps have microsecond precision, while file timestamps may
// contain nanoseconds. Normalize before both persistence and cache comparisons.
func catalogModifiedTime(info os.FileInfo) time.Time {
	return info.ModTime().UTC().Truncate(time.Microsecond)
}
