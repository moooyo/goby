package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/library/ingestparse"
)

const tvRootSeriesPath = ingestparse.TVRootSeriesPath

func tvVirtualSeriesPath(name string) string {
	return ingestparse.TVVirtualSeriesPath(name)
}

func tvSeasonNumber(name string) (int, bool) {
	return ingestparse.TVSeasonNumber(name)
}

func tvVideoEntry(entry os.DirEntry) bool {
	return ingestparse.IsTVVideoEntry(ingestparse.DirEntrySummary{
		Name:      entry.Name(),
		IsDir:     entry.IsDir(),
		IsRegular: entry.Type().IsRegular(),
	})
}

type tvSeasonReadBudget struct {
	entries, bytes int
}

func summarizeDirEntries(entries []os.DirEntry) []ingestparse.DirEntrySummary {
	out := make([]ingestparse.DirEntrySummary, len(entries))
	for i, entry := range entries {
		out[i] = ingestparse.DirEntrySummary{
			Name:      entry.Name(),
			IsDir:     entry.IsDir(),
			IsRegular: entry.Type().IsRegular(),
		}
	}
	return out
}

// Directory classification needs only the marker's name and type. Disabling
// NFO import must not change the hierarchy or clear already imported values.
func tvShowMetadataPresent(entries []os.DirEntry) bool {
	return ingestparse.TVShowMetadataPresent(summarizeDirEntries(entries))
}

// A grouping directory cannot inherit series evidence from arbitrary
// descendants. Inspect its own entries and its immediate season directories,
// including one disc level. Loose, unnumbered videos still work in leaf folders.
func (state *scanState) tvSeriesDirectory(relative string, info os.FileInfo, entries []os.DirEntry, remainingDepth int) (bool, error) {
	switch ingestparse.ClassifyTVDirectory(summarizeDirEntries(entries), remainingDepth) {
	case ingestparse.TVDirectoryIsSeries:
		return true, nil
	case ingestparse.TVDirectoryNeedsSeasonLookahead:
		return state.tvChildDirectoryHasVideo(relative, info, entries, remainingDepth, func(name string) bool {
			_, ok := tvSeasonNumber(name)
			return ok
		})
	default:
		return false, nil
	}
}

// A registered root may itself be a show. In that case, keep its immediate
// season directory even if the episodes are all in a single disc level.
func (state *scanState) tvRootSeasonHasVideo(relative string, info os.FileInfo, entries []os.DirEntry, remainingDepth int) (bool, error) {
	switch ingestparse.ClassifyTVRootSeason(summarizeDirEntries(entries)) {
	case ingestparse.TVRootSeasonBlockedByShowNFO:
		return false, nil
	case ingestparse.TVRootSeasonHasDirectVideo:
		return true, nil
	default:
		return state.tvChildDirectoryHasVideo(relative, info, entries, remainingDepth, ingestparse.IsTVDiscDirectory)
	}
}

func (state *scanState) tvChildDirectoryHasVideo(relative string, info os.FileInfo, entries []os.DirEntry, remainingDepth int,
	matches func(string) bool) (bool, error) {
	if remainingDepth < 1 {
		return false, nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && !ignoredName(entry.Name()) && matches(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		return false, nil
	}
	var found bool
	budget := tvSeasonReadBudget{entries: maxScanDirectoryEntries, bytes: maxScanDirectoryBytes}
	err := state.runPrimaryScanMetadata(state.task.ctx, func(ctx context.Context) (resultErr error) {
		// Use the original walk's witness so an intervening replacement cannot
		// supply evidence for the directory being classified.
		parent, err := openRegisteredRoot(state.opened, relative)
		if err != nil {
			return scanReadFailure(err)
		}
		defer func() { resultErr = errors.Join(resultErr, scanReadFailure(closeDirectoryPrimaryRoot(ctx, parent))) }()
		before, err := parent.Stat(".")
		if err != nil || !themeSnapshotEqual(info, before) {
			return errors.Join(ErrRootBindingConflict, err)
		}
		for _, name := range names {
			found, err = state.tvLookaheadHasVideo(ctx, parent, relative, name, remainingDepth-1, &budget)
			if err != nil {
				return err
			}
			if found {
				break
			}
		}
		current, err := state.opened.Lstat(relative)
		if err != nil || !themeSnapshotEqual(info, current) {
			return errors.Join(ErrRootBindingConflict, err)
		}
		return ctx.Err()
	})
	if auxiliaryInputWarning(err) {
		return false, err
	}
	return found, scanReadFailure(err)
}

const maxTVLookaheadCacheEntries = 512

func (state *scanState) tvLookaheadHasVideo(ctx context.Context, parent *os.Root, relative, name string, remainingDepth int, budget *tvSeasonReadBudget) (_ bool, resultErr error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	root, err := openRegisteredRoot(parent, name)
	if err != nil {
		return false, auxiliarySourceFailure(err)
	}
	defer func() { resultErr = errors.Join(resultErr, scanReadFailure(closeDirectoryPrimaryRoot(ctx, root))) }()
	directory, err := openScanFile(root, ".")
	if err != nil {
		return false, auxiliarySourceFailure(err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, scanReadFailure(closeDirectoryPrimaryResource(ctx, directory.Close)))
	}()
	before, err := directory.Stat()
	if err != nil {
		return false, auxiliarySourceFailure(err)
	}
	if !before.IsDir() {
		return false, ErrRootBindingConflict
	}
	parentKey := filepath.Clean(relative)
	relative = filepath.Join(relative, name)
	var found bool
	var childErr error
	var collected []os.DirEntry
	cacheable := true
	stoppedEarly := false
	if err := visitScanDirectoryEntries(ctx, directory, maxScanDirectoryEntries, maxScanDirectoryBytes, func(entry os.DirEntry) bool {
		entryName := entry.Name()
		budget.entries--
		budget.bytes -= scanDirectoryEntryCharge(entryName)
		if budget.entries < 0 || budget.bytes < 0 {
			childErr = auxiliarySourceFailure(errScanReconciliationEvidenceBudget)
			return true
		}
		if cacheable {
			if len(collected) < maxTVLookaheadCacheEntries {
				collected = append(collected, entry)
			} else {
				cacheable = false
				collected = nil
			}
		}
		if !found {
			path := filepath.ToSlash(filepath.Join(relative, entryName))
			if !database.CatalogPathExcluded(path, entry.IsDir()) && !state.themePathReserved(path) && !state.extraPathReserved(path) {
				switch {
				case tvVideoEntry(entry):
					found = true
				case remainingDepth > 0 && entry.IsDir() && ingestparse.IsTVDiscDirectory(entryName):
					// Check one disc level, not an arbitrary subtree under the season.
					found, childErr = state.tvLookaheadHasVideo(ctx, root, relative, entryName, 0, budget)
				}
			}
		}
		if childErr != nil {
			stoppedEarly = true
			return true
		}
		// Keep reading to EOF when the season directory fits within the bounded
		// cache so walkWithParent can reuse the complete directory listing without
		// a second ReadDir roundtrip.
		if found && !cacheable {
			stoppedEarly = true
			return true
		}
		return false
	}); err != nil {
		return false, auxiliarySourceFailure(err)
	}
	if childErr != nil {
		return false, childErr
	}
	after, err := parent.Lstat(name)
	if err != nil || !themeSnapshotEqual(before, after) {
		return false, errors.Join(ErrRootBindingConflict, err)
	}
	if cacheable && !stoppedEarly && sameSubtitleDirectoryInfo(before, after) && state.activeDirs != nil {
		if parentLease := state.activeDirs[parentKey]; parentLease != nil {
			if parentLease.childLookahead == nil {
				parentLease.childLookahead = make(map[string]cachedDirLookahead)
			}
			parentLease.childLookahead[filepath.Clean(relative)] = cachedDirLookahead{info: before, entries: collected}
		}
	}
	return found, ctx.Err()
}
