package ingest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/platform/storage"
)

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
		dirPrefixes         []string
		rootMediaEntries    []storage.FileEntry
		refreshRootSidecars bool
	)
	for _, p := range changedPaths {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		entry, statErr := target.Backend.Stat(ctx, p)
		if statErr != nil {
			if isStorageNotFound(statErr) {
				deletedSet[p] = struct{}{}
				continue
			}
			return stats, fmt.Errorf("ingest: stat changed path %q: %w", p, statErr)
		}
		if entry.IsDir {
			dirPrefixes = append(dirPrefixes, p)
			continue
		}
		dir := cleanDir(p)
		if dir != "." {
			dirPrefixes = append(dirPrefixes, dir)
			continue
		}
		switch classifyCleanPath(p) {
		case scanFileMedia:
			entry.RelPath = p
			rootMediaEntries = append(rootMediaEntries, entry)
		case scanFileSubtitle, scanFileMetadata, scanFileArtwork:
			refreshRootSidecars = true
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
		if err := s.scanLibraryTree(ctx, lt, prefix, &subStats, relocatedOld, false); err != nil {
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

	for p := range deletedSet {
		if cleanDir(p) == "." && IsSidecarFile(p) {
			refreshRootSidecars = true
			break
		}
	}
	// Use the current sibling files for a root sidecar notice, including
	// deletions. The listing, not the notification, determines the snapshot.
	if refreshRootSidecars {
		if err := s.reconcileRootDeltaDirectory(ctx, target, relocatedOld, &stats, &touchedItemIDs); err != nil {
			return stats, err
		}
	} else if len(rootMediaEntries) > 0 {
		if err := s.reconcileRootDeltaMedia(ctx, target, rootMediaEntries, relocatedOld, &stats, &touchedItemIDs); err != nil {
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
		slices.Sort(sortedDeleted)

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
			if !isStorageNotFound(statErr) {
				return stats, fmt.Errorf("ingest: confirm deletion of %q: %w", d, statErr)
			}

			switch {
			case IsSidecarFile(d):
				if dir := cleanDir(d); dir != "." && !prefixCoveredBy(dir, dirPrefixes) {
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

		// Walk the prefix directly: object stores need no directory entry.
		for _, dir := range collapseNestedPrefixes(refreshSidecarDs) {
			if err := runPrefixScan(dir); err != nil {
				return stats, err
			}
		}

		if len(confirmedMissing) > 0 {
			slices.Sort(confirmedMissing)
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

func (s *Scanner) reconcileRootDeltaDirectory(ctx context.Context, target DeltaTarget, relocatedOld map[string]struct{}, stats *ScanStats, touched *touchedItemSet) error {
	reader, ok := target.Backend.(storage.DirReader)
	if !ok {
		return errors.New("ingest: storage cannot list root directory for sidecar reconciliation")
	}
	entries, err := reader.ReadDir(ctx, "")
	if err != nil {
		return fmt.Errorf("ingest: list root sidecars for library %d: %w", target.LibraryID, err)
	}
	state := treeScanState{
		scanner:         s,
		target:          LibraryTarget{LibraryID: target.LibraryID, Kind: target.Kind, Backend: target.Backend},
		stats:           stats,
		touchedItemIDs:  touched,
		relocatedOld:    relocatedOld,
		enqueuedParents: make(map[string]struct{}),
	}
	if err := state.addDirEntries(ctx, "", entries); err != nil {
		return err
	}
	return state.flushPending(ctx)
}

func (s *Scanner) reconcileRootDeltaMedia(
	ctx context.Context,
	target DeltaTarget,
	rootMediaEntries []storage.FileEntry,
	relocatedOld map[string]struct{},
	stats *ScanStats,
	touchedItemIDs *touchedItemSet,
) error {
	var changedTasks []probeTask
	for _, entry := range rootMediaEntries {
		rel := entry.RelPath
		stats.FilesVisited++
		prev, hasPrev, err := s.loadSingleExistingAsset(ctx, target.LibraryID, rel)
		if err != nil {
			return fmt.Errorf("ingest: load existing asset %q for library %d: %w", rel, target.LibraryID, err)
		}
		if hasPrev && isUnchangedMedia(prev, entry, s.cfg.MtimeTolerance) {
			stats.UnchangedSkipped++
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
			existing:     prev,
		})
	}

	lt := LibraryTarget{
		LibraryID: target.LibraryID,
		Kind:      target.Kind,
		Backend:   target.Backend,
	}
	if err := s.reconcileBatch(ctx, reconcilePlan{
		target:          lt,
		changedTasks:    changedTasks,
		enqueuedParents: make(map[string]struct{}),
		relocatedOld:    relocatedOld,
		stats:           stats,
		touchedItemIDs:  touchedItemIDs,
	}); err != nil {
		return err
	}
	if len(changedTasks) > 0 {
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
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.repo.LoadExistingAssetsPage(ctx, libraryID, prefix, after, s.cfg.DBPageSize)
		if err != nil {
			return err
		}
		for _, row := range page.Assets {
			if isAssetActive(row.Status) {
				if err := fn(row.RelPath); err != nil {
					return err
				}
			}
		}
		if page.Done || len(page.Assets) == 0 {
			return nil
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
	slices.Sort(out)
	return out, nil
}

func collapseNestedPrefixes(prefixes []string) []string {
	if len(prefixes) <= 1 {
		return prefixes
	}
	slices.Sort(prefixes)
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
