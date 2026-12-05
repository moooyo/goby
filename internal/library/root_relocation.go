package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/activity"
	"github.com/moooyo/goby/internal/identity"
)

// LibraryRootRelocationPreview reports the validated target mapping and
// catalog records that will be preserved in place if the relocation is applied.
type LibraryRootRelocationPreview struct {
	RootID                  string   `json:"RootId"`
	LibraryID               string   `json:"LibraryId"`
	Revision                string   `json:"Revision"`
	LibraryRevision         string   `json:"LibraryRevision"`
	CurrentPath             string   `json:"CurrentPath"`
	NewPath                 string   `json:"NewPath"`
	NewAllowedPath          string   `json:"NewAllowedPath"`
	NewRelativePath         string   `json:"NewRelativePath"`
	ItemCount               int64    `json:"ItemCount"`
	ImageCount              int64    `json:"ImageCount"`
	SubtitleCount           int64    `json:"SubtitleCount"`
	DetachedSubtitleCount   int64    `json:"DetachedSubtitleCount"`
	DetachedMetadataEnabled bool     `json:"DetachedMetadataEnabled"`
	OverlappingLibraries    []string `json:"OverlappingLibraries"`
	Busy                    bool     `json:"Busy"`
}

// LibraryRootRelocationInput declares an already-completed mount or directory
// path change for a single registered library root.
type LibraryRootRelocationInput struct {
	Revision string
	NewPath  string
}

// LibraryRootRelocationResult reports the committed root registration and
// preserved catalog summary after an atomic in-place relocation.
type LibraryRootRelocationResult struct {
	Root                    RegisteredRootInfo
	LibraryRevision         string
	PreviousPath            string
	RemappedItems           int64
	PreservedItems          int64
	DetachedMetadataEnabled bool
}

// PreviewLibraryRootRelocation validates a candidate replacement path for a
// registered library root without mutating catalog or storage state.
func (s *Store) PreviewLibraryRootRelocation(ctx context.Context, actor identity.Principal, libraryID, rootID, newPath string) (LibraryRootRelocationPreview, error) {
	if ctx == nil || !validCatalogLibraryIdentifier(libraryID) || !validCatalogLibraryIdentifier(rootID) {
		return LibraryRootRelocationPreview{}, ErrInvalidInput
	}
	if libraryID == collectionLibraryID {
		return LibraryRootRelocationPreview{}, ErrNotFound
	}
	if s == nil || s.pool == nil {
		return LibraryRootRelocationPreview{}, ErrUnavailable
	}
	cleanedPath, err := libraryEditPath(newPath)
	if err != nil {
		return LibraryRootRelocationPreview{}, err
	}
	administrator := &catalogAdministrator{actor: actor, audience: identity.AdministratorNative}
	previous, err := s.readRootBinding(ctx, administrator, libraryID, rootID)
	if err != nil {
		return LibraryRootRelocationPreview{}, err
	}
	if err := previous.validateMapping(); err != nil {
		return LibraryRootRelocationPreview{}, ErrUnavailable
	}

	// Authorize and canonicalize the candidate target outside any DB transaction.
	registration, err := s.authorizePathContext(ctx, cleanedPath)
	if err != nil {
		return LibraryRootRelocationPreview{}, err
	}
	candidate := registration.root
	_ = registration.Close()

	if candidate.path == previous.root.path {
		return LibraryRootRelocationPreview{}, fmt.Errorf("%w: new path matches the current root path", ErrInvalidInput)
	}

	tx, err := s.beginRootBindingRead(ctx, administrator)
	if err != nil {
		return LibraryRootRelocationPreview{}, err
	}
	defer rollback(tx)

	current, err := readRootBindingRow(ctx, tx, libraryID, rootID, false)
	if err != nil {
		return LibraryRootRelocationPreview{}, err
	}
	if !previous.same(current) {
		return LibraryRootRelocationPreview{}, ErrRootBindingConflict
	}

	sameLibraryOverlap, overlappingLibraries, err := findOverlappingRootRegistrations(ctx, tx, libraryID, rootID, candidate.path)
	if err != nil {
		return LibraryRootRelocationPreview{}, err
	}
	if sameLibraryOverlap {
		return LibraryRootRelocationPreview{}, fmt.Errorf("%w: library directories must not overlap", ErrInvalidInput)
	}

	var libraryRevision int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM libraries WHERE id=$1`, libraryID).Scan(&libraryRevision); errors.Is(err, pgx.ErrNoRows) {
		return LibraryRootRelocationPreview{}, ErrNotFound
	} else if err != nil {
		return LibraryRootRelocationPreview{}, fmt.Errorf("read library revision: %w", err)
	}

	preview := LibraryRootRelocationPreview{
		RootID:                  rootID,
		LibraryID:               libraryID,
		Revision:                strconv.FormatInt(current.revision, 10),
		LibraryRevision:         strconv.FormatInt(libraryRevision, 10),
		CurrentPath:             current.root.path,
		NewPath:                 candidate.path,
		NewAllowedPath:          candidate.allowedPath,
		NewRelativePath:         candidate.relativePath,
		DetachedMetadataEnabled: s.DetachedMetadataEnabled(),
		OverlappingLibraries:    overlappingLibraries,
	}
	if preview.OverlappingLibraries == nil {
		preview.OverlappingLibraries = []string{}
	}
	if err := tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM items WHERE root_id=$1 AND library_id=$2),
		(SELECT count(*) FROM item_images WHERE root_id=$1),
		(SELECT count(*) FROM item_subtitles WHERE root_id=$1 AND active),
		(SELECT count(*) FROM item_subtitles WHERE root_id=$1 AND active AND detached)`,
		rootID, libraryID).Scan(&preview.ItemCount, &preview.ImageCount, &preview.SubtitleCount, &preview.DetachedSubtitleCount); err != nil {
		return LibraryRootRelocationPreview{}, fmt.Errorf("read root relocation counts: %w", err)
	}

	busy, err := s.isLibraryRootMutationBusy(ctx, tx, libraryID)
	if err != nil {
		return LibraryRootRelocationPreview{}, err
	}
	preview.Busy = busy

	if err := administrator.check(ctx, tx, false); err != nil {
		return LibraryRootRelocationPreview{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return LibraryRootRelocationPreview{}, fmt.Errorf("complete root relocation preview: %w", err)
	}
	return preview, nil
}

// RelocateLibraryRoot atomically updates a registered library root's mount path
// and storage binding in place while preserving all item IDs, watch history,
// collections, manual metadata overrides, and detached metadata artifacts.
func (s *Store) RelocateLibraryRoot(ctx context.Context, actor identity.Principal, libraryID, rootID string, input LibraryRootRelocationInput) (LibraryRootRelocationResult, error) {
	for {
		result, err := s.relocateLibraryRootAttempt(ctx, actor, libraryID, rootID, input)
		retry, waitErr := waitDirectoryPrimaryError(ctx, err)
		if !retry || waitErr != nil {
			return result, waitErr
		}
	}
}

func (s *Store) relocateLibraryRootAttempt(ctx context.Context, actor identity.Principal, libraryID, rootID string, input LibraryRootRelocationInput) (LibraryRootRelocationResult, error) {
	if ctx == nil || !validCatalogLibraryIdentifier(libraryID) || !validCatalogLibraryIdentifier(rootID) {
		return LibraryRootRelocationResult{}, ErrInvalidInput
	}
	if libraryID == collectionLibraryID {
		return LibraryRootRelocationResult{}, ErrNotFound
	}
	if s == nil || s.pool == nil {
		return LibraryRootRelocationResult{}, ErrUnavailable
	}
	revision, err := libraryEditRevision(input.Revision)
	if err != nil {
		return LibraryRootRelocationResult{}, err
	}
	cleanedPath, err := libraryEditPath(input.NewPath)
	if err != nil {
		return LibraryRootRelocationResult{}, err
	}

	administrator := &catalogAdministrator{actor: actor, audience: identity.AdministratorNative}
	previous, err := s.readRootBinding(ctx, administrator, libraryID, rootID)
	if err != nil {
		return LibraryRootRelocationResult{}, err
	}
	if err := previous.validateMapping(); err != nil {
		return LibraryRootRelocationResult{}, ErrUnavailable
	}
	if previous.revision != revision || revision == math.MaxInt64 {
		return LibraryRootRelocationResult{}, ErrRootBindingConflict
	}

	boundBy, err := rootBindingRegistrationActorID(administrator)
	if err != nil {
		return LibraryRootRelocationResult{}, err
	}

	registration, err := s.authorizePathContext(ctx, cleanedPath)
	if err != nil {
		return LibraryRootRelocationResult{}, err
	}
	defer func() {
		_ = registration.Close()
	}()
	if registration.root.path == previous.root.path {
		return LibraryRootRelocationResult{}, fmt.Errorf("%w: new path matches the current root path", ErrInvalidInput)
	}
	registration.root.libraryID = libraryID
	registration.root.id = rootID
	if err := registration.prepare(ctx, captureRootBindingRegistrationTopology); err != nil {
		return LibraryRootRelocationResult{}, err
	}
	if err := registration.RevalidateQueued(ctx); err != nil {
		return LibraryRootRelocationResult{}, err
	}

	tx, err := s.beginOwnedAdmission(ctx, false)
	if err != nil {
		return LibraryRootRelocationResult{}, fmt.Errorf("begin root relocation: %w", err)
	}
	defer s.mu.Unlock()
	defer rollback(tx)

	if !s.rootBindingPathConfiguredLocked(registration.root.allowedPath) {
		return LibraryRootRelocationResult{}, ErrUnavailable
	}
	protected := tx.(*ownedTx).ctx
	if err := administrator.check(protected, tx, true); err != nil {
		return LibraryRootRelocationResult{}, err
	}

	var libraryRevision int64
	if err := tx.QueryRow(protected, `SELECT revision FROM libraries WHERE id=$1 FOR UPDATE`, libraryID).Scan(&libraryRevision); errors.Is(err, pgx.ErrNoRows) {
		return LibraryRootRelocationResult{}, ErrNotFound
	} else if err != nil {
		return LibraryRootRelocationResult{}, fmt.Errorf("lock library for root relocation: %w", err)
	}
	if libraryRevision == math.MaxInt64 {
		return LibraryRootRelocationResult{}, ErrRootBindingConflict
	}

	current, err := readRootBindingForUpdate(protected, tx, libraryID, rootID)
	if err != nil {
		return LibraryRootRelocationResult{}, err
	}
	if !previous.same(current) {
		return LibraryRootRelocationResult{}, ErrRootBindingConflict
	}

	sameLibraryOverlap, overlappingLibraries, err := findOverlappingRootRegistrations(protected, tx, libraryID, rootID, registration.root.path)
	if err != nil {
		return LibraryRootRelocationResult{}, err
	}
	if sameLibraryOverlap || len(overlappingLibraries) > 0 {
		return LibraryRootRelocationResult{}, fmt.Errorf("%w: target path overlaps an existing registered library root", ErrInvalidInput)
	}

	busy, err := s.isLibraryRootMutationBusy(protected, tx, libraryID)
	if err != nil {
		return LibraryRootRelocationResult{}, err
	}
	if busy {
		return LibraryRootRelocationResult{}, ErrBusy
	}

	var document, boundActor any
	if registration.document != nil {
		document, boundActor = string(registration.document), boundBy
	}
	var updatedBindingRevision int64
	if err := tx.QueryRow(protected, `UPDATE library_roots SET path=$3, allowed_path=$4, relative_path=$5,
		binding_revision=binding_revision+1, storage_binding=$6::jsonb,
		bound_at=CASE WHEN $6::jsonb IS NOT NULL THEN clock_timestamp() END, bound_by=$7
		WHERE id=$1 AND library_id=$2 AND binding_revision=$8
		RETURNING binding_revision`,
		rootID, libraryID, registration.root.path, registration.root.allowedPath, registration.root.relativePath,
		document, boundActor, current.revision).Scan(&updatedBindingRevision); errors.Is(err, pgx.ErrNoRows) {
		return LibraryRootRelocationResult{}, ErrRootBindingConflict
	} else if err != nil {
		return LibraryRootRelocationResult{}, fmt.Errorf("update relocated library root: %w", err)
	}

	remappedItems, err := remapLibraryRootData(protected, tx, current.root.path, registration.root)
	if err != nil {
		return LibraryRootRelocationResult{}, err
	}

	tx.(*ownedTx).rememberNotificationScope(libraryID, libraryID)
	tx.(*ownedTx).catalogChanges.requireResync()

	var updatedLibraryRevision, preservedItems int64
	if err := tx.QueryRow(protected, `SELECT l.revision, (SELECT count(*) FROM items i WHERE i.root_id=$2 AND i.library_id=$1)
		FROM libraries l WHERE l.id=$1`, libraryID, rootID).Scan(&updatedLibraryRevision, &preservedItems); err != nil {
		return LibraryRootRelocationResult{}, fmt.Errorf("read relocated root summary: %w", err)
	}

	event := administrator.event(activity.ActionLibraryUpdated, activity.Resource{Kind: activity.ResourceLibrary, ID: libraryID})
	event.Revision = updatedLibraryRevision
	event.Count = 1
	if err := activity.RecordOwned(catalogActivityTx{tx: tx}, event); err != nil {
		return LibraryRootRelocationResult{}, err
	}

	finalCtx, cancel := context.WithTimeout(protected, storageObservationTimeout)
	defer cancel()
	if err := registration.RevalidateBounded(finalCtx); err != nil {
		return LibraryRootRelocationResult{}, err
	}
	if err := administrator.check(protected, tx, false); err != nil {
		return LibraryRootRelocationResult{}, err
	}
	if err := tx.Commit(protected); err != nil {
		return LibraryRootRelocationResult{}, fmt.Errorf("commit root relocation: %w", err)
	}

	s.notifyWatcherRefresh()
	s.installRootBindingAnchorLocked(registration.root, registration.anchor)
	registration.anchor = nil
	s.rootHints.deleteRoot(rootID)
	s.backgroundPreviewCache.invalidateRootPath(current.root.path)

	return LibraryRootRelocationResult{
		Root: RegisteredRootInfo{
			RootID:       rootID,
			LibraryID:    libraryID,
			Path:         registration.root.path,
			AllowedPath:  registration.root.allowedPath,
			RelativePath: registration.root.relativePath,
			Revision:     strconv.FormatInt(updatedBindingRevision, 10),
		},
		LibraryRevision:         strconv.FormatInt(updatedLibraryRevision, 10),
		PreviousPath:            current.root.path,
		RemappedItems:           remappedItems,
		PreservedItems:          preservedItems,
		DetachedMetadataEnabled: s.DetachedMetadataEnabled(),
	}, nil
}

func findOverlappingRootRegistrations(ctx context.Context, tx pgx.Tx, libraryID, excludeRootID, candidatePath string) (bool, []string, error) {
	rows, err := tx.Query(ctx, `SELECT r.library_id, l.name, r.path
		FROM library_roots r JOIN libraries l ON l.id = r.library_id
		WHERE r.id <> $1 ORDER BY l.name, r.path`, excludeRootID)
	if err != nil {
		return false, nil, fmt.Errorf("check overlapping library roots: %w", err)
	}
	defer rows.Close()
	sameLibrary := false
	seenOther := make(map[string]struct{})
	var otherLibraries []string
	for rows.Next() {
		var otherLibID, otherLibName, otherPath string
		if err := rows.Scan(&otherLibID, &otherLibName, &otherPath); err != nil {
			return false, nil, fmt.Errorf("scan library root overlap check: %w", err)
		}
		if pathWithin(otherPath, candidatePath) || pathWithin(candidatePath, otherPath) {
			if otherLibID == libraryID {
				sameLibrary = true
			} else if _, exists := seenOther[otherLibName]; !exists {
				seenOther[otherLibName] = struct{}{}
				otherLibraries = append(otherLibraries, otherLibName)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return false, nil, fmt.Errorf("finish library root overlap check: %w", err)
	}
	sort.Strings(otherLibraries)
	return sameLibrary, otherLibraries, nil
}

func (s *Store) isLibraryRootMutationBusy(ctx context.Context, tx pgx.Tx, libraryID string) (bool, error) {
	var publishing bool
	if err := tx.QueryRow(ctx, mediaPublicationLibraryActiveSQL, libraryID).Scan(&publishing); err != nil {
		return false, err
	}
	if publishing {
		return true, nil
	}
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM scan_jobs WHERE library_id=$1 AND status IN ('Queued','Running'))
		OR EXISTS(SELECT 1 FROM media_deletion_operations WHERE library_id=$1)
		OR EXISTS(SELECT 1 FROM media_operations WHERE source_library_id=$1 AND state IN ('queued','running','applying'))`,
		libraryID).Scan(&busy); err != nil {
		return false, err
	}
	if busy {
		return true, nil
	}
	if lock := s.backdropExecution.current(); lock != nil {
		if lock.LibraryID == libraryID {
			return true, nil
		}
		var overlaps bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM library_roots r WHERE r.library_id=$1 AND `+
			localBackdropScanOverlapsDirectorySQL+`)`, libraryID, lock.directories()).Scan(&overlaps); err != nil {
			return false, err
		}
		if overlaps {
			return true, nil
		}
	}
	return false, nil
}

func remapLibraryRootData(ctx context.Context, tx pgx.Tx, oldPath string, root libraryRoot) (int64, error) {
	// Relative paths are the stable catalog key, including virtual folders with
	// an empty physical path. Only physical paths change; source controls survive.
	separator := string(filepath.Separator)
	base := strings.TrimSuffix(root.path, separator)
	tag, err := tx.Exec(ctx, `UPDATE items SET path=CASE WHEN relative_path IN ('','.') THEN $3
		ELSE $4 || $5 || replace(relative_path,'/',$5) END, updated_at=now()
		WHERE root_id=$1 AND library_id=$2 AND path<>''`, root.id, root.libraryID, root.path, base, separator)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE item_metadata_state ms SET source_key=jsonb_set(ms.source_key,'{Path}',to_jsonb(i.path)),
		revision=ms.revision+1, updated_at=now() FROM items i
		WHERE i.id=ms.item_id AND i.root_id=$1 AND i.library_id=$2
		AND ms.source_key->>'Path' IS DISTINCT FROM i.path`, root.id, root.libraryID); err != nil {
		return 0, err
	}
	// Keep queued local metadata/artwork ingest entries synchronized with the
	// remapped item path and updated root binding revision.
	if _, err := tx.Exec(ctx, `UPDATE local_metadata_ingest q
		SET source_key=`+metadataIngestSourceKeySQL+`
		FROM items i JOIN library_roots r ON r.id=i.root_id AND r.library_id=i.library_id
		WHERE q.item_id=i.id AND i.root_id=$1 AND i.library_id=$2`, root.id, root.libraryID); err != nil {
		return 0, err
	}
	if oldPath != "" && oldPath != root.path {
		if err := remapPendingScanTargetsForRoot(ctx, tx, root.libraryID, oldPath, root.path); err != nil {
			return 0, err
		}
	}
	return tag.RowsAffected(), nil
}

func remapPendingScanTargetsForRoot(ctx context.Context, tx pgx.Tx, libraryID, oldPath, newPath string) error {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT target_paths FROM scan_pending_targets WHERE library_id=$1 FOR UPDATE`, libraryID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var existing []string
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &existing); err != nil {
			return err
		}
	}
	seen := make(map[string]struct{}, len(existing))
	updated := make([]string, 0, len(existing))
	changed := false
	for _, target := range existing {
		clean := filepath.Clean(target)
		next := clean
		if pathWithin(oldPath, clean) {
			changed = true
			if newPath == "" {
				continue
			}
			rel, relErr := filepath.Rel(oldPath, clean)
			if relErr != nil {
				continue
			}
			if rel == "." {
				next = newPath
			} else {
				next = filepath.Join(newPath, rel)
			}
		}
		if _, dup := seen[next]; dup {
			changed = true
			continue
		}
		seen[next] = struct{}{}
		updated = append(updated, next)
	}
	if !changed {
		return nil
	}
	if len(updated) == 0 {
		_, err := tx.Exec(ctx, `DELETE FROM scan_pending_targets WHERE library_id=$1`, libraryID)
		return err
	}
	sort.Strings(updated)
	encoded, err := encodeScanTargetPaths(updated)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE scan_pending_targets SET target_paths=$2::jsonb, updated_at=clock_timestamp() WHERE library_id=$1`, libraryID, encoded)
	return err
}
