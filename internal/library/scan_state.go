package library

import (
	"os"
	"path/filepath"
	"sync"

	"github.com/moooyo/goby/internal/artwork"
)

// scannedDirectoryLease tracks one directory's open handle, observed listing
// proofs, warm prefetch maps, and outstanding probe/child refcounts until all
// items under that directory finish publication.
type scannedDirectoryLease struct {
	key               string
	relative          string
	parent            *scannedDirectoryLease
	file              *os.File
	info              os.FileInfo
	nfoNames          map[string]struct{}
	walkSubtitles     *subtitleDirectoryIndex
	walkImages        *imageDirectoryIndex
	prefetchedFolders map[string]prefetchedFolder
	prefetchedFiles   map[string]prefetchedFile
	verifiedImageInfo map[string]os.FileInfo
	childLookahead    map[string]cachedDirLookahead
	walkFinished      bool
	pendingFiles      int
	pendingChildren   int
	resourcesReleased bool
	completed         bool
}

// scanWalkContext owns directory-traversal state, active directory leases,
// per-directory sidecar indexes, virtual folder caches, and walk I/O authority.
type scanWalkContext struct {
	directoryIdentities       map[string]os.FileInfo
	imageDirectories          map[string]*imageDirectoryIndex
	subtitleDirectories       map[string]*subtitleDirectoryIndex
	activeDirs                map[string]*scannedDirectoryLease
	virtualFolders            map[string]scannedVirtualFolder
	prefetchedFoldersByParent     map[string]map[string]prefetchedFolder
	prefetchedFilesByParent       map[string]map[string]prefetchedFile
	prefetchedForceProbeFiles     map[string]storedFile
	rootPrefetchAttempted         bool
	rootFoldersPrefetched         bool
	rootFilesPrefetched           bool
	rootForceProbeFilesPrefetched bool
	walkIO                    *PrimaryRootIO
	walkRow                   rootBindingRow
}

// cacheWalkSubtitlesAbsent reuses the active directory lease's subtitle index
// when its observed directory stamp matches dirStat, returning true only when
// both text and bitmap subtitle candidates are proven absent with no overflow.
func (w *scanWalkContext) cacheWalkSubtitlesAbsent(dirKey string, dirStat os.FileInfo, mediaPath string) bool {
	if w == nil || dirStat == nil || w.activeDirs == nil {
		return false
	}
	lease := w.activeDirs[filepath.Clean(dirKey)]
	if lease == nil || lease.walkSubtitles == nil || !sameSubtitleDirectoryInfo(lease.walkSubtitles.info, dirStat) {
		return false
	}
	if w.subtitleDirectories == nil {
		w.subtitleDirectories = make(map[string]*subtitleDirectoryIndex)
	}
	if w.subtitleDirectories[dirKey] == nil {
		w.subtitleDirectories[dirKey] = lease.walkSubtitles
	}
	subCandidates, subOverflow := lease.walkSubtitles.candidates(mediaPath)
	bitmapSelection := lease.walkSubtitles.bitmap.selection(mediaPath)
	return !subOverflow && len(subCandidates) == 0 && !bitmapSelection.overflow && len(bitmapSelection.present) == 0
}

// cacheWalkImagesAbsent reuses the active directory lease's image index when
// its observed directory stamp matches dirStat, returning true when no local
// artwork candidates match itemType/mediaPath.
func (w *scanWalkContext) cacheWalkImagesAbsent(dirKey string, dirStat os.FileInfo, itemType, mediaPath string, isFolder bool) bool {
	if w == nil || dirStat == nil || w.activeDirs == nil {
		return false
	}
	cleanKey := filepath.Clean(dirKey)
	lease := w.activeDirs[cleanKey]
	if lease == nil || lease.walkImages == nil || !sameSubtitleDirectoryInfo(lease.walkImages.info, dirStat) {
		return false
	}
	if w.imageDirectories == nil {
		w.imageDirectories = make(map[string]*imageDirectoryIndex)
	}
	if w.imageDirectories[dirKey] == nil {
		w.imageDirectories[dirKey] = lease.walkImages
	}
	return !lease.walkImages.hasSelectedImages(itemType, mediaPath, isFolder)
}

// scanPublicationContext owns probe scheduling, cold/warm mode flags, warning
// counters, targeted seen-ID tracking, and full-scan reconciliation handles.
type scanPublicationContext struct {
	warnings             int
	numberingConflicts   int
	recheckLocalMetadata bool
	probePool            *scanProbeWindow
	reconciliation       *scanReconciliationEvidence
	reconciliationPass   *scanReconciliationPass
	seenIDs              map[string]bool
	emptyAtStart         bool
	pendingFreshFolders  []pendingFreshFolder
	flushingFreshFolders bool
}

// scanAuxiliaryContext owns post-walk auxiliary resource state (themes, extras),
// dirty music album tracking, and the shared decoded artwork inspection cache.
type scanAuxiliaryContext struct {
	imageInspection *artwork.InspectionCache
	musicParents    map[string]bool
	themes          *themeScan
	themeLibrary    *themeLibraryScan
	extras          *extraScan
}

// scanState coordinates one registered root's walk, publication, and auxiliary
// post-processing within a library scan job.
type scanState struct {
	store      *Store
	task       *scanTask
	library    Library
	root       libraryRoot
	opened     *os.Root
	sourceRoot *scanSourceRootWitness

	scanWalkContext
	scanPublicationContext
	scanAuxiliaryContext

	primaryReadMu     sync.Mutex
	primaryReadErr    error
	primaryReadParent *scanState
}
