package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/primaryio"
)

const MaxScanTargetPaths = 32

type targetedReconciliationScope struct {
	rootID   string
	relative string
	isDir    bool
	absent   bool
}

type materializedTargetDir struct {
	hier    hierarchy
	depth   int
	entries []os.DirEntry
	lease   *scannedDirectoryLease
}

func pathInsideRoot(cleanPath, rootPath string) (string, bool) {
	rootClean := filepath.Clean(rootPath)
	if cleanPath == rootClean {
		return ".", true
	}
	rel, err := filepath.Rel(rootClean, cleanPath)
	if err != nil || rel == "" || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func pathCovers(ancestor, candidate string) bool {
	if ancestor == candidate {
		return true
	}
	_, inside := pathInsideRoot(candidate, ancestor)
	return inside
}

func matchTargetToRoot(cleanPath string, roots []libraryRoot) (libraryRoot, string, bool) {
	var best libraryRoot
	var bestRel string
	found := false
	for _, root := range roots {
		rel, ok := pathInsideRoot(cleanPath, root.path)
		if !ok {
			continue
		}
		if !found || len(root.path) > len(best.path) {
			best = root
			bestRel = rel
			found = true
		}
	}
	return best, bestRel, found
}

func collapseScanTargetPaths(paths []string) []string {
	if len(paths) <= 1 {
		return paths
	}
	ordered := append([]string(nil), paths...)
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) < len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	kept := make([]string, 0, len(ordered))
	for _, candidate := range ordered {
		covered := false
		for _, existing := range kept {
			if pathCovers(existing, candidate) {
				covered = true
				break
			}
		}
		if !covered {
			kept = append(kept, candidate)
		}
	}
	sort.Strings(kept)
	return kept
}

func validateScanTargetPathString(raw string) (string, error) {
	if len(raw) == 0 || len(raw) > 4096 || !utf8.ValidString(raw) ||
		strings.ContainsRune(raw, 0) || strings.IndexFunc(raw, unicode.IsControl) >= 0 ||
		!filepath.IsAbs(raw) || hasTraversal(raw) {
		return "", ErrInvalidInput
	}
	return filepath.Clean(raw), nil
}

// normalizeScanTargetPaths validates, canonicalizes, deduplicates, and collapses
// requested target paths against the library's registered roots.
func normalizeScanTargetPaths(paths []string, roots []libraryRoot) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) > MaxScanTargetPaths {
		return nil, fmt.Errorf("%w: at most %d target paths may be supplied", ErrInvalidInput, MaxScanTargetPaths)
	}
	cleaned := make([]string, 0, len(paths))
	for _, raw := range paths {
		clean, err := validateScanTargetPathString(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: target path must be a canonical absolute path", ErrInvalidInput)
		}
		if _, _, ok := matchTargetToRoot(clean, roots); !ok {
			return nil, fmt.Errorf("%w: target path must reside inside a registered library directory", ErrInvalidInput)
		}
		cleaned = append(cleaned, clean)
	}
	return collapseScanTargetPaths(cleaned), nil
}

// mergeScanTargetPaths unions existing and incoming canonical paths while keeping
// the merged set bounded by MaxScanTargetPaths. If the combined distinct paths
// exceed the limit, entries under the busiest root collapse up to that root path
// (guaranteed to terminate <= MaxScanTargetPaths because a library has <= 32 roots).
func mergeScanTargetPaths(existing, incoming []string, roots []libraryRoot) ([]string, error) {
	combined := make([]string, 0, len(existing)+len(incoming))
	for _, p := range existing {
		if clean, err := validateScanTargetPathString(p); err == nil {
			if _, _, ok := matchTargetToRoot(clean, roots); ok {
				combined = append(combined, clean)
			}
		}
	}
	for _, p := range incoming {
		clean, err := validateScanTargetPathString(p)
		if err != nil {
			return nil, err
		}
		if _, _, ok := matchTargetToRoot(clean, roots); !ok {
			return nil, fmt.Errorf("%w: target path must reside inside a registered library directory", ErrInvalidInput)
		}
		combined = append(combined, clean)
	}
	merged := collapseScanTargetPaths(combined)
	for len(merged) > MaxScanTargetPaths {
		counts := make(map[string]int)
		rootByID := make(map[string]libraryRoot)
		for _, p := range merged {
			root, _, ok := matchTargetToRoot(p, roots)
			if !ok {
				continue
			}
			counts[root.id]++
			rootByID[root.id] = root
		}
		var busiestID string
		busiestCount := 1
		for id, count := range counts {
			if count > busiestCount || (count == busiestCount && busiestID != "" && rootByID[id].path < rootByID[busiestID].path) {
				busiestID = id
				busiestCount = count
			}
		}
		if busiestID == "" {
			return nil, fmt.Errorf("%w: merged target paths exceed the %d-path limit", ErrInvalidInput, MaxScanTargetPaths)
		}
		busiestRoot := rootByID[busiestID]
		next := make([]string, 0, len(merged)-busiestCount+1)
		for _, p := range merged {
			root, _, ok := matchTargetToRoot(p, roots)
			if ok && root.id == busiestID {
				continue
			}
			next = append(next, p)
		}
		next = append(next, filepath.Clean(busiestRoot.path))
		merged = collapseScanTargetPaths(next)
	}
	return merged, nil
}

func encodeScanTargetPaths(paths []string) ([]byte, error) {
	if len(paths) == 0 {
		return []byte("[]"), nil
	}
	return json.Marshal(paths)
}

func readLibraryRootsTx(tx OwnedTx, libraryID string) ([]libraryRoot, error) {
	rows, err := tx.Query(`SELECT id, library_id, path, allowed_path, relative_path
		FROM library_roots WHERE library_id = $1 ORDER BY path LIMIT $2`, libraryID, maxRegisteredRootBindingList+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roots := make([]libraryRoot, 0)
	for rows.Next() {
		var root libraryRoot
		if err := rows.Scan(&root.id, &root.libraryID, &root.path, &root.allowedPath, &root.relativePath); err != nil {
			return nil, err
		}
		roots = append(roots, root)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return roots, nil
}

func resolveScanTargetsByRoot(targetPaths []string, roots []libraryRoot) ([]libraryRoot, map[string][]string, int) {
	byRoot := make(map[string][]string)
	missing := 0
	for _, target := range targetPaths {
		clean, err := validateScanTargetPathString(target)
		if err != nil {
			missing++
			continue
		}
		root, rel, ok := matchTargetToRoot(clean, roots)
		if !ok {
			missing++
			continue
		}
		byRoot[root.id] = append(byRoot[root.id], rel)
	}
	hitRoots := make([]libraryRoot, 0, len(byRoot))
	for _, root := range roots {
		rels, exists := byRoot[root.id]
		if !exists {
			continue
		}
		collapsed := collapseRelativeTargets(rels)
		byRoot[root.id] = collapsed
		hitRoots = append(hitRoots, root)
	}
	return hitRoots, byRoot, missing
}

func collapseRelativeTargets(rels []string) []string {
	for _, rel := range rels {
		if rel == "." {
			return []string{"."}
		}
	}
	ordered := append([]string(nil), rels...)
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) < len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	kept := make([]string, 0, len(ordered))
	for _, candidate := range ordered {
		covered := false
		for _, existing := range kept {
			if candidate == existing || strings.HasPrefix(candidate, existing+"/") {
				covered = true
				break
			}
		}
		if !covered {
			kept = append(kept, candidate)
		}
	}
	sort.Strings(kept)
	return kept
}

func targetedPathExcluded(relative string) bool {
	if relative == "." || relative == "" {
		return false
	}
	parts := strings.Split(filepath.ToSlash(relative), "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." || ignoredName(part) {
			return true
		}
		if i < len(parts)-1 && database.CatalogPathExcluded(part, true) {
			return true
		}
	}
	return false
}

func (state *scanState) scanTargets(targets []string) (scopes []targetedReconciliationScope, fullRoot bool, resultErr error) {
	if len(targets) == 1 && targets[0] == "." {
		err := state.walk(".", hierarchy{parentID: state.library.ID}, 0)
		return []targetedReconciliationScope{{rootID: state.root.id, relative: ".", isDir: true}}, true, err
	}
	defer func() { resultErr = errors.Join(resultErr, state.primaryScanReadError()) }()
	if err := state.task.ctx.Err(); err != nil {
		return nil, false, err
	}
	if state.walkIO == nil {
		row, err := state.readPrimaryScanAuthority(state.task.ctx)
		if err != nil {
			return nil, false, err
		}
		if state.reconciliationPass != nil {
			if capture := state.reconciliationPass.byRoot[state.root.id]; capture != nil && !capture.row.same(row) {
				return nil, false, ErrRootBindingConflict
			}
		}
		operation, err := state.store.prepareScanOperationRootIO(state.task.ctx, state.task,
			[]mediaSourceRootHint{{root: row.root, bindingRevision: row.revision}})
		if err != nil {
			return nil, false, err
		}
		state.walkIO, state.walkRow = operation, row
		defer func() {
			resultErr = errors.Join(resultErr, operation.Close())
			state.walkIO = nil
		}()
	}
	rootProbes := state.newScanProbeWindow()
	state.probePool = rootProbes
	if rootProbes != nil {
		defer func() { resultErr = errors.Join(resultErr, state.closeRootProbePool(rootProbes)) }()
	}
	materialized := make(map[string]*materializedTargetDir)
	defer func() {
		// Release materialized directory leases only after probe workers have
		// retired (rootProbes deferred cleanup runs after this defer if registered
		// earlier; keep explicit release after flush and inside closeRootProbePool).
		for key, dir := range materialized {
			if dir.lease != nil {
				resultErr = errors.Join(resultErr, state.releaseDirectoryResources(dir.lease))
				delete(state.activeDirs, key)
			}
		}
	}()
	// Open and retain "." so root identity and NFO/subtitle helpers remain valid.
	if _, err := state.materializeTargetDirectory(".", materialized); err != nil {
		return nil, false, err
	}
	for _, targetRel := range targets {
		if err := state.task.ctx.Err(); err != nil {
			return nil, false, err
		}
		if targetedPathExcluded(targetRel) {
			continue
		}
		fsRel := filepath.FromSlash(targetRel)
		var targetInfo os.FileInfo
		var statErr error
		if err := state.walkIO.Run(state.task.ctx, state.root.id, primaryio.Background, func(ctx context.Context) error {
			fresh, err := state.readPrimaryScanAuthority(ctx)
			if err != nil || !state.walkRow.same(fresh) {
				return errors.Join(err, ErrRootBindingConflict)
			}
			targetInfo, statErr = state.opened.Lstat(fsRel)
			return nil
		}); err != nil {
			return nil, false, err
		}
		if errors.Is(statErr, os.ErrNotExist) {
			scopes = append(scopes, targetedReconciliationScope{
				rootID: state.root.id, relative: targetRel, isDir: true, absent: true,
			})
			continue
		}
		if statErr != nil {
			state.warnings++
			continue
		}
		if targetInfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if targetInfo.IsDir() {
			if database.CatalogPathExcluded(filepath.Base(fsRel), true) {
				continue
			}
			parentRel := filepath.ToSlash(filepath.Dir(fsRel))
			parentDir, err := state.materializeTargetDirectory(parentRel, materialized)
			if err != nil {
				return nil, false, err
			}
			next := state.childDirectoryHierarchy(parentDir.hier, filepath.Base(fsRel))
			beforeWarnings := state.warnings
			if err := state.walkWithParent(fsRel, next, parentDir.depth+1, nil); err != nil {
				return nil, false, err
			}
			if state.warnings == beforeWarnings {
				scopes = append(scopes, targetedReconciliationScope{
					rootID: state.root.id, relative: targetRel, isDir: true,
				})
			}
			continue
		}
		if !targetInfo.Mode().IsRegular() {
			continue
		}
		parentRel := filepath.ToSlash(filepath.Dir(fsRel))
		parentDir, err := state.materializeTargetDirectory(parentRel, materialized)
		if err != nil {
			return nil, false, err
		}
		base := filepath.Base(fsRel)
		ordinary := false
		for _, entry := range parentDir.entries {
			if entry.Name() == base && !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
				ordinary = true
				break
			}
		}
		beforeWarnings := state.warnings
		if ordinary {
			kind := scannedMediaKind(base, state.library.CollectionType)
			if kind != "" {
				if rootProbes != nil {
					if err := rootProbes.submit(fsRel, kind, parentDir.hier); err != nil {
						return nil, false, err
					}
				} else if err := state.scanFile(fsRel, kind, parentDir.hier); err != nil {
					return nil, false, err
				}
			}
		}
		if state.warnings == beforeWarnings {
			scopes = append(scopes, targetedReconciliationScope{
				rootID: state.root.id, relative: targetRel, isDir: false,
			})
		}
	}
	if rootProbes != nil {
		if err := rootProbes.flush(); err != nil {
			return nil, false, err
		}
	}
	return scopes, false, nil
}

func (state *scanState) childDirectoryHierarchy(current hierarchy, childName string) hierarchy {
	next := current
	next.folderType, next.folderIndex = "Folder", 0
	if current.seriesID != "" && (state.library.CollectionType == "tvshows" || state.library.CollectionType == "mixed") {
		if number, ok := tvSeasonNumber(childName); ok {
			next.folderType, next.folderIndex, next.parentID = "Season", number, next.seriesID
		}
	}
	return next
}

// materializeTargetDirectory ensures "." and every ancestor directory down to
// dirRel are opened, classified, and persisted in catalog hierarchy order.
func (state *scanState) materializeTargetDirectory(dirRel string, cache map[string]*materializedTargetDir) (*materializedTargetDir, error) {
	dirRel = filepath.ToSlash(filepath.Clean(dirRel))
	if existing, ok := cache[dirRel]; ok {
		return existing, nil
	}
	var current hierarchy
	depth := 0
	if dirRel == "." {
		current = hierarchy{parentID: state.library.ID}
	} else {
		parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(dirRel)))
		parent, err := state.materializeTargetDirectory(parentRel, cache)
		if err != nil {
			return nil, err
		}
		depth = parent.depth + 1
		if depth > MaxThemeAncestorDepth {
			return nil, fmt.Errorf("%w: target directory exceeds maximum scan depth", ErrInvalidInput)
		}
		current = state.childDirectoryHierarchy(parent.hier, filepath.Base(filepath.FromSlash(dirRel)))
	}
	fsRel := filepath.FromSlash(dirRel)
	var directory *os.File
	var info os.FileInfo
	var entries []os.DirEntry
	if err := state.walkIO.Run(state.task.ctx, state.root.id, primaryio.Background, func(ctx context.Context) error {
		fresh, err := state.readPrimaryScanAuthority(ctx)
		if err != nil || !state.walkRow.same(fresh) {
			return errors.Join(err, ErrRootBindingConflict)
		}
		directory, err = openScanFile(state.opened, fsRel)
		if err != nil {
			return err
		}
		info, err = directory.Stat()
		if err != nil || !info.IsDir() {
			_ = directory.Close()
			directory = nil
			return fmt.Errorf("media directory is unavailable")
		}
		entries, err = readScanDirectoryEntries(ctx, directory)
		if err != nil {
			_ = directory.Close()
			directory = nil
		}
		return err
	}); err != nil {
		return nil, err
	}
	var nfoNames map[string]struct{}
	hasMedia := false
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(strings.ToLower(name), ".nfo") {
			if nfoNames == nil {
				nfoNames = make(map[string]struct{})
			}
			nfoNames[name] = struct{}{}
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
	if scanIngestMusicOrMixedLibrary(state.library) {
		walkImages = newImageDirectoryIndexFromEntries(entries, info)
	}
	filtered := make([]os.DirEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && database.CatalogPathExcluded(entry.Name(), true) {
			continue
		}
		filtered = append(filtered, entry)
	}
	var err error
	filtered, err = state.classifyExtraDirectory(fsRel, filtered, info)
	if err == nil {
		filtered, err = state.classifyThemeDirectory(fsRel, filtered, info)
	}
	if err != nil {
		_ = directory.Close()
		return nil, err
	}
	directoryKey := filepath.Clean(fsRel)
	lease := state.enterDirectory(directoryKey, fsRel, nil, directory, info, nfoNames, walkSubtitles, walkImages)
	folderType := current.folderType
	if dirRel != "." && state.library.CollectionType == "tvshows" && current.seriesID == "" {
		number, namedSeason := tvSeasonNumber(filepath.Base(fsRel))
		var rootSeason bool
		if depth == 1 && namedSeason {
			rootSeason, err = state.tvRootSeasonHasVideo(fsRel, info, filtered, MaxThemeAncestorDepth-depth)
			if err != nil {
				return nil, err
			}
		}
		if rootSeason {
			id, err := state.folder(tvRootSeriesPath, "", cleanName(filepath.Base(state.root.path)), "Series", state.library.ID, 0, ".")
			if err != nil {
				return nil, err
			}
			current.seriesID, current.parentID = id, id
			folderType, current.folderIndex = "Season", number
		} else {
			series, err := state.tvSeriesDirectory(fsRel, info, filtered, MaxThemeAncestorDepth-depth)
			if err != nil {
				return nil, err
			}
			if series {
				folderType = "Series"
			}
		}
	}
	albumDirectory := (state.library.CollectionType == "music" || state.library.CollectionType == "mixed") && containsAudio(filtered)
	if dirRel == "." {
		if albumDirectory {
			id, err := state.folder("//album/root", "", cleanName(filepath.Base(state.root.path)), "MusicAlbum", current.parentID, 0, ".")
			if err != nil {
				return nil, err
			}
			current.albumID = id
		}
	} else {
		if albumDirectory {
			folderType = "MusicAlbum"
		}
		id, err := state.folder(filepath.ToSlash(fsRel), filepath.Join(state.root.path, fsRel), cleanName(filepath.Base(fsRel)), folderType, current.parentID, current.folderIndex)
		if err != nil {
			return nil, err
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
	result := &materializedTargetDir{hier: current, depth: depth, entries: filtered, lease: lease}
	cache[dirRel] = result
	return result, nil
}

func escapeLikePattern(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(value)
}

type targetedMissingCandidate struct {
	id, rootID, relativePath, itemType, parentID string
	isFolder                                     bool
}

func (s *Store) reconcileTargetedMissingItems(task *scanTask, library Library, captures []*rootBindingScanCapture,
	scopes []targetedReconciliationScope, seenIDs map[string]bool) (result []string, resultErr error) {
	if len(scopes) == 0 || len(captures) == 0 {
		return nil, nil
	}
	byRoot := make(map[string]*rootBindingScanCapture, len(captures))
	for _, capture := range captures {
		if capture != nil && !capture.closed && capture.status == RootBindingVerified && capture.capture != nil && capture.opened != nil {
			byRoot[capture.row.root.id] = capture
		}
	}
	if len(byRoot) == 0 {
		return nil, nil
	}
	candidates := make(map[string]targetedMissingCandidate)
	const pageSize = 4096
	for _, scope := range scopes {
		if byRoot[scope.rootID] == nil {
			continue
		}
		for after := ""; ; {
			var rows pgx.Rows
			var err error
			switch {
			case scope.relative == ".":
				rows, err = s.pool.Query(task.ctx, `SELECT id, root_id, relative_path, type, COALESCE(parent_id, ''), is_folder
					FROM items WHERE library_id = $1 AND root_id = $2 AND relative_path NOT LIKE '//%' AND id > $3
					ORDER BY id LIMIT $4`, library.ID, scope.rootID, after, pageSize)
			case scope.isDir || scope.absent:
				prefix := escapeLikePattern(scope.relative) + "/%"
				rows, err = s.pool.Query(task.ctx, `SELECT id, root_id, relative_path, type, COALESCE(parent_id, ''), is_folder
					FROM items WHERE library_id = $1 AND root_id = $2
					AND (relative_path = $3 OR relative_path LIKE $4 ESCAPE '\') AND id > $5
					ORDER BY id LIMIT $6`, library.ID, scope.rootID, scope.relative, prefix, after, pageSize)
			default:
				rows, err = s.pool.Query(task.ctx, `SELECT id, root_id, relative_path, type, COALESCE(parent_id, ''), is_folder
					FROM items WHERE library_id = $1 AND root_id = $2 AND relative_path = $3 AND id > $4
					ORDER BY id LIMIT $5`, library.ID, scope.rootID, scope.relative, after, pageSize)
			}
			if err != nil {
				return nil, err
			}
			fetched := 0
			for rows.Next() {
				var c targetedMissingCandidate
				if err := rows.Scan(&c.id, &c.rootID, &c.relativePath, &c.itemType, &c.parentID, &c.isFolder); err != nil {
					rows.Close()
					return nil, err
				}
				fetched++
				after = c.id
				if seenIDs[c.id] {
					continue
				}
				candidates[c.id] = c
				if len(candidates) > scanReconciliationMaxItems {
					rows.Close()
					return nil, nil
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
			if fetched < pageSize {
				break
			}
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	affectedRoots := make(map[string]*rootBindingScanCapture)
	hints := make([]mediaSourceRootHint, 0, len(byRoot))
	for _, c := range candidates {
		if affectedRoots[c.rootID] == nil {
			capture := byRoot[c.rootID]
			affectedRoots[c.rootID] = capture
			hints = append(hints, mediaSourceRootHint{root: capture.row.root, bindingRevision: capture.row.revision})
		}
	}
	operation, err := s.prepareScanOperationRootIO(task.ctx, task, hints)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, operation.Close()) }()

	// Prove physical absence on disk before taking catalog ownership.
	confirmed := make([]targetedMissingCandidate, 0, len(candidates))
	if err := proveTargetedAbsence(operation.Context(task.ctx), affectedRoots, candidates, &confirmed); err != nil {
		if task.ctx.Err() != nil {
			return nil, task.ctx.Err()
		}
		return nil, nil
	}
	if len(confirmed) == 0 {
		return nil, nil
	}
	sort.Slice(confirmed, func(i, j int) bool { return confirmed[i].id < confirmed[j].id })
	candidateIDs := make([]string, len(confirmed))
	for i, c := range confirmed {
		candidateIDs[i] = c.id
	}
	raw, err := s.beginOwnedAdmission(task.ctx, false)
	if err != nil {
		return nil, err
	}
	err = s.admitScanReconciliationLocked(task, affectedRoots)
	s.mu.Unlock()
	if err != nil {
		return nil, s.withOwnedTxCallback(raw, func(OwnedTx) error { return err })
	}
	var affectedAlbums []string
	abortedObservation := false
	deletedAny := false
	err = s.withOwnedTxCallback(raw, func(tx OwnedTx) error {
		proofCtx, cancelProof, err := scanReconciliationProofContext(task.ctx, tx)
		if err != nil {
			return err
		}
		defer cancelProof()
		proofCtx = operation.Context(immediateDirectoryPrimaryContext(proofCtx))
		if err := lockScanReconciliationTask(tx, task, library.ID); err != nil {
			return err
		}
		if err := validateTargetedReconciliationRoots(tx, library, affectedRoots); err != nil {
			return err
		}
		// Lock candidate rows and verify they still match the scoped paths.
		rows, err := tx.Query(`SELECT id, root_id, relative_path, type, COALESCE(parent_id, ''), is_folder,
			`+ordinaryItemSQL("items")+`
			FROM items WHERE id = ANY($1::text[]) AND library_id = $2 ORDER BY id FOR UPDATE`, candidateIDs, library.ID)
		if err != nil {
			return err
		}
		locked := make(map[string]targetedMissingCandidate, len(confirmed))
		facts := make([]CatalogChange, 0, len(confirmed))
		deleteIDs := make([]string, 0, len(confirmed))
		musicParentSet := make(map[string]bool)
		for rows.Next() {
			var c targetedMissingCandidate
			var ordinary bool
			if err := rows.Scan(&c.id, &c.rootID, &c.relativePath, &c.itemType, &c.parentID, &c.isFolder, &ordinary); err != nil {
				rows.Close()
				return err
			}
			expected, ok := candidates[c.id]
			if !ok || expected.rootID != c.rootID || expected.relativePath != c.relativePath {
				continue
			}
			locked[c.id] = c
			deleteIDs = append(deleteIDs, c.id)
			if ordinary {
				facts = append(facts, CatalogChange{
					Kind: CatalogRemoved, ItemID: c.id, LibraryID: library.ID,
					ParentID: c.parentID, IsFolder: c.isFolder,
				})
			}
			if c.itemType == "Audio" && c.parentID != "" {
				musicParentSet[c.parentID] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(deleteIDs) == 0 {
			return nil
		}
		// Final pre-delete physical absence proof inside the owned transaction.
		var verified []targetedMissingCandidate
		if err := proveTargetedAbsence(proofCtx, affectedRoots, locked, &verified); err != nil || len(verified) != len(locked) {
			abortedObservation = true
			return errTargetedReconciliationRetain
		}
		rootIDs := make([]string, 0, len(affectedRoots))
		for id := range affectedRoots {
			rootIDs = append(rootIDs, id)
		}
		// Ensure ON DELETE CASCADE cannot silently remove an unverified, live,
		// or cross-root descendant outside the locked targeted deletion set.
		var hasUnverifiedDescendant bool
		if err := tx.QueryRow(`WITH RECURSIVE closure AS (
			SELECT id, library_id, root_id FROM items WHERE id = ANY($1::text[]) AND library_id = $2
			UNION ALL
			SELECT child.id, child.library_id, child.root_id FROM items child JOIN closure c ON child.parent_id = c.id
		)
		SELECT EXISTS (
			SELECT 1 FROM closure
			WHERE library_id <> $2 OR NOT (root_id = ANY($3::text[])) OR NOT (id = ANY($1::text[]))
		)`, deleteIDs, library.ID, rootIDs).Scan(&hasUnverifiedDescendant); err != nil {
			return err
		}
		if hasUnverifiedDescendant {
			abortedObservation = true
			return errTargetedReconciliationRetain
		}
		before, err := readAuxiliaryCatalogSnapshot(task.ctx, raw, deleteIDs)
		if err != nil {
			return err
		}
		if err := recordCatalogChanges(raw, facts...); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM items WHERE id = ANY($1::text[]) AND library_id = $2 AND root_id = ANY($3::text[])`,
			deleteIDs, library.ID, rootIDs); err != nil {
			return err
		}
		deletedAny = true
		if err := before.record(task.ctx, raw, nil); err != nil {
			return err
		}
		// Post-delete revalidation before commit.
		if err := lockScanReconciliationTask(tx, task, library.ID); err != nil {
			return err
		}
		if err := validateTargetedReconciliationRoots(tx, library, affectedRoots); err != nil {
			return err
		}
		for _, capture := range affectedRoots {
			if err := capture.Revalidate(proofCtx); err != nil {
				abortedObservation = true
				return errTargetedReconciliationRetain
			}
		}
		for parentID := range musicParentSet {
			if _, deleted := locked[parentID]; !deleted {
				affectedAlbums = append(affectedAlbums, parentID)
			}
		}
		return nil
	})
	if errors.Is(err, errTargetedReconciliationRetain) || abortedObservation {
		return nil, nil
	}
	if err == nil && deletedAny {
		task.catalogDeleted = true
	}
	if err != nil {
		return nil, err
	}
	return affectedAlbums, nil
}

var errTargetedReconciliationRetain = errors.New("targeted reconciliation retained candidates after storage change")

func proveTargetedAbsence(ctx context.Context, roots map[string]*rootBindingScanCapture,
	candidates map[string]targetedMissingCandidate, out *[]targetedMissingCandidate) error {
	for _, capture := range roots {
		if err := capture.Revalidate(ctx); err != nil {
			return err
		}
	}
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		capture := roots[c.rootID]
		if capture == nil || capture.opened == nil {
			continue
		}
		_, err := capture.opened.Lstat(filepath.FromSlash(c.relativePath))
		if errors.Is(err, os.ErrNotExist) {
			*out = append(*out, c)
		}
	}
	return nil
}

func validateTargetedReconciliationRoots(tx OwnedTx, library Library, roots map[string]*rootBindingScanCapture) error {
	var collectionType string
	if err := tx.QueryRow(`SELECT collection_type FROM libraries WHERE id = $1 FOR UPDATE`, library.ID).Scan(&collectionType); err != nil {
		return err
	}
	if collectionType != library.CollectionType {
		return ErrRootBindingConflict
	}
	ids := make([]string, 0, len(roots))
	for id := range roots {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rows, err := tx.Query(`SELECT id, library_id, path, allowed_path, relative_path, binding_revision
		FROM library_roots WHERE library_id = $1 AND id = ANY($2::text[]) ORDER BY id FOR UPDATE`, library.ID, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	matched := 0
	for rows.Next() {
		var root libraryRoot
		var revision int64
		if err := rows.Scan(&root.id, &root.libraryID, &root.path, &root.allowedPath, &root.relativePath, &revision); err != nil {
			return err
		}
		capture := roots[root.id]
		if capture == nil || capture.row.root != root || capture.row.revision != revision {
			return ErrRootBindingConflict
		}
		matched++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if matched != len(roots) {
		return ErrRootBindingConflict
	}
	return nil
}

// dispatchPendingTargetedScan pops any coalesced targeted scan paths queued
// while a prior scan was running on libraryID and enqueues one follow-up job.
func (s *Store) dispatchPendingTargetedScan(libraryID string) {
	if s == nil || s.closing.Load() || s.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	raw, err := s.beginOwnedAdmission(ctx, false)
	if err != nil {
		return
	}
	defer s.mu.Unlock()
	defer rollback(raw)
	var job Job
	err = s.withOwnedTxCallback(raw, func(tx OwnedTx) error {
		var exists string
		if err := tx.QueryRow(`SELECT id FROM libraries WHERE id = $1 FOR UPDATE`, libraryID).Scan(&exists); err != nil {
			return err
		}
		var rawTargets []byte
		var forceProbe bool
		if err := tx.QueryRow(`SELECT target_paths, force_probe FROM scan_pending_targets WHERE library_id = $1 FOR UPDATE`,
			libraryID).Scan(&rawTargets, &forceProbe); err != nil {
			return err
		}
		blocked, err := s.localBackdropBlocksScan(tx, libraryID)
		if err != nil || blocked {
			return ErrLocalBackdropLocked
		}
		var activeID string
		if err := tx.QueryRow(`SELECT id FROM scan_jobs WHERE library_id = $1 AND status IN ('Queued', 'Running')`,
			libraryID).Scan(&activeID); err == nil {
			return ErrScanAlreadyActive
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var publicationActive bool
		if err := tx.QueryRow(mediaPublicationLibraryActiveSQL, libraryID).Scan(&publicationActive); err != nil {
			return err
		}
		if publicationActive {
			return ErrBusy
		}
		if len(s.queue) == cap(s.queue) {
			return ErrScanQueueFull
		}
		var pendingPaths []string
		if err := json.Unmarshal(rawTargets, &pendingPaths); err != nil {
			return err
		}
		roots, err := readLibraryRootsTx(tx, libraryID)
		if err != nil {
			return err
		}
		validPaths, err := mergeScanTargetPaths(pendingPaths, nil, roots)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM scan_pending_targets WHERE library_id = $1`, libraryID); err != nil {
			return err
		}
		if len(validPaths) == 0 {
			return pgx.ErrNoRows
		}
		encoded, err := encodeScanTargetPaths(validPaths)
		if err != nil {
			return err
		}
		id, err := randomID()
		if err != nil {
			return err
		}
		job, err = scanJob(tx.QueryRow(`INSERT INTO scan_jobs (id, library_id, status, force_probe, target_paths)
			VALUES ($1, $2, 'Queued', $3, $4::jsonb) RETURNING `+jobColumns, id, libraryID, forceProbe, encoded))
		return err
	})
	if err == nil && job.ID != "" {
		s.enqueueScan(job)
	}
}

// dispatchPendingTargetedScans drains coalesced targeted paths for the just-completed
// library first, then retries other libraries whose pending targets were previously
// deferred due to queue capacity or transient publication barriers.
func (s *Store) dispatchPendingTargetedScans(completedLibraryID string) {
	s.dispatchPendingTargetedScan(completedLibraryID)
	if s == nil || s.closing.Load() || s.ctx.Err() != nil || s.pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT library_id FROM scan_pending_targets WHERE library_id <> $1 ORDER BY updated_at ASC LIMIT 8`, completedLibraryID)
	if err != nil {
		return
	}
	var others []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr == nil && id != "" {
			others = append(others, id)
		}
	}
	rows.Close()
	for _, id := range others {
		if s.closing.Load() || s.ctx.Err() != nil {
			return
		}
		s.dispatchPendingTargetedScan(id)
	}
}
