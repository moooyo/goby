package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/primaryio"
)

const scanFreshFolderBatchLimit = 64

var errScanFolderBatchFallback = errors.New("fresh folder batch fell back to individual publication")

type pendingFreshFolder struct {
	id                    string
	relative              string
	metadataPath          string
	path                  string
	name                  string
	sortName              string
	overview              string
	itemType              string
	parentID              string
	indexNumber           int
	localHash             string
	localPath             string
	deferred              scanMetadataImport
	expected              os.FileInfo
	nfoProof              nfoIngestProof
	knownNoDiskFolderImgs bool
	rejectNFO             bool
	skipNFORecovery       bool
	nfoRelative           []string
}

func (state *scanState) enqueueFreshFolder(entry pendingFreshFolder) error {
	state.pendingFreshFolders = append(state.pendingFreshFolders, entry)
	if len(state.pendingFreshFolders) >= scanFreshFolderBatchLimit {
		return state.flushPendingFreshFolders()
	}
	return nil
}

// flushPendingFreshFolders commits all buffered fresh folders from an empty-at-start
// cold scan in a single bulk UNNEST transaction, preserving exact directory identity
// proofs, sort-name synchronization, and deferred metadata ingest registration.
// Any conflict or validation mismatch rolls back cleanly and falls back to individual
// folder publication.
func (state *scanState) flushPendingFreshFolders() error {
	if len(state.pendingFreshFolders) == 0 {
		return nil
	}
	folders := state.pendingFreshFolders
	state.pendingFreshFolders = nil
	committed, fallback, err := state.publishFreshFolderBatch(folders)
	if committed {
		for _, folder := range folders {
			if seenErr := state.recordScanSeen(folder.id); seenErr != nil {
				return seenErr
			}
		}
		return nil
	}
	if !fallback {
		return err
	}
	// Fall back individually; restore expected directory identity temporarily if
	// walkWithParent already exited a leaf directory before the batch flushed.
	state.flushingFreshFolders = true
	defer func() { state.flushingFreshFolders = false }()
	for _, folder := range folders {
		cleanKey := filepath.Clean(folder.metadataPath)
		restored := false
		if state.directoryIdentities == nil {
			state.directoryIdentities = make(map[string]os.FileInfo)
		}
		if _, exists := state.directoryIdentities[cleanKey]; !exists && folder.expected != nil {
			state.directoryIdentities[cleanKey] = folder.expected
			restored = true
		}
		_, singleErr := state.folder(folder.relative, folder.path, folder.name, folder.itemType, folder.parentID, folder.indexNumber, folder.nfoRelative...)
		if restored {
			delete(state.directoryIdentities, cleanKey)
		}
		if singleErr != nil {
			return singleErr
		}
	}
	return nil
}

func (state *scanState) publishFreshFolderBatch(folders []pendingFreshFolder) (committed bool, fallback bool, resultErr error) {
	if len(folders) == 0 {
		return true, false, nil
	}
	granted, err := state.readPrimaryScanAuthority(state.task.ctx)
	if err != nil {
		return false, false, err
	}
	sourceRoot, err := state.prepareScanSourceRoot(state.task.ctx, granted)
	if err != nil {
		return false, false, scanReadFailure(err)
	}
	defer func() { resultErr = errors.Join(resultErr, sourceRoot.Close()) }()

	var operation *PrimaryRootIO
	if state.walkIO != nil {
		if !state.walkRow.same(granted) {
			return false, false, scanReadFailure(ErrRootBindingConflict)
		}
		operation, err = state.walkIO.Fork(state.task.ctx)
	} else {
		operation, err = state.store.prepareScanOperationRootIO(state.task.ctx, state.task,
			[]mediaSourceRootHint{{root: granted.root, bindingRevision: granted.revision}})
	}
	if err != nil {
		return false, false, scanReadFailure(err)
	}
	defer func() { resultErr = errors.Join(resultErr, operation.Close()) }()

	tx, err := state.store.beginOwnedTx(state.task.ctx)
	if err != nil {
		return false, false, err
	}
	defer func() {
		if !committed {
			rbErr := rollbackSidecarTransaction(tx, resultErr)
			fallback = rbErr == nil && errors.Is(resultErr, errScanFolderBatchFallback)
			resultErr = errors.Join(resultErr, rbErr)
		}
	}()

	if _, err := lockScanPublicationProgress(scanProbeAuthorityTx{ctx: state.task.ctx, tx: tx}, state.task); err != nil {
		return false, false, err
	}
	if err := state.store.checkScanOperationRootTx(state.task.ctx, tx, state.task, granted); err != nil {
		return false, false, err
	}

	n := len(folders)
	relatives := make([]string, n)
	for i, f := range folders {
		relatives[i] = f.relative
	}
	var occupant string
	err = tx.QueryRow(state.task.ctx, `SELECT id FROM items WHERE root_id=$1 AND relative_path=ANY($2::text[]) LIMIT 1 FOR UPDATE`,
		state.root.id, relatives).Scan(&occupant)
	if err == nil {
		return false, false, errScanFolderBatchFallback
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, false, err
	}

	var emptySortRemoveWords bool
	if err := tx.QueryRow(state.task.ctx, `SELECT cardinality(sort_remove_words) = 0 FROM managed_settings WHERE id = 1`).Scan(&emptySortRemoveWords); err != nil {
		return false, false, err
	}

	ids := make([]string, n)
	parentIDs := make([]string, n)
	names := make([]string, n)
	sortNames := make([]string, n)
	itemTypes := make([]string, n)
	fullPaths := make([]string, n)
	indexNums := make([]int32, n)
	overviews := make([]string, n)
	localHashes := make([]string, n)
	localPaths := make([]string, n)

	var syncSortIDs, syncSortNames []string
	var metaItemIDs, metaDirIDs []string
	var metaIndexes, metaParentIndexes []int32
	var metaParentDefs, metaNFOFlags, metaImageFlags, metaOnlineFlags, metaPreserveFlags []bool
	changes := make([]CatalogChange, n)

	for i, f := range folders {
		ids[i] = f.id
		parentIDs[i] = f.parentID
		names[i] = f.name
		sortNames[i] = f.sortName
		itemTypes[i] = f.itemType
		fullPaths[i] = f.path
		indexNums[i] = int32(f.indexNumber)
		overviews[i] = f.overview
		localHashes[i] = f.localHash
		localPaths[i] = f.localPath

		if !(emptySortRemoveWords && f.sortName == strings.ToLower(f.name)) {
			syncSortIDs = append(syncSortIDs, f.id)
			syncSortNames = append(syncSortNames, f.name)
		}
		deferred := f.deferred
		if f.knownNoDiskFolderImgs {
			deferred.images = false
		}
		if deferred.pending() {
			metaItemIDs = append(metaItemIDs, f.id)
			metaDirIDs = append(metaDirIDs, deferred.directoryIdentity)
			metaIndexes = append(metaIndexes, int32(deferred.index))
			metaParentIndexes = append(metaParentIndexes, int32(deferred.parentIndex))
			metaParentDefs = append(metaParentDefs, deferred.parentDefined)
			metaNFOFlags = append(metaNFOFlags, deferred.nfo)
			metaImageFlags = append(metaImageFlags, deferred.images)
			metaOnlineFlags = append(metaOnlineFlags, deferred.online)
			metaPreserveFlags = append(metaPreserveFlags, deferred.preserveNFO)
		}
		changes[i] = CatalogChange{
			Kind:               CatalogAdded,
			ItemID:             f.id,
			LibraryID:          state.library.ID,
			ParentID:           f.parentID,
			IsFolder:           true,
			IsCollectionFolder: f.itemType == "CollectionFolder",
		}
	}

	const insertBulkFoldersSQL = `INSERT INTO items
		(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path, is_folder,
		 index_number, overview, local_metadata, local_metadata_hash, local_metadata_path)
		SELECT u.id, $1, $2, u.parent_id, u.name, u.sort_name, u.item_type, u.full_path, u.relative_path, true,
		       u.index_number, u.overview, NULL::jsonb, u.local_metadata_hash, u.local_metadata_path
		FROM unnest(
			$3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[],
			$10::integer[], $11::text[], $12::text[], $13::text[]
		) AS u(id, parent_id, name, sort_name, item_type, full_path, relative_path,
		       index_number, overview, local_metadata_hash, local_metadata_path)`

	const insertBulkFolderMetadataSQL = `INSERT INTO local_metadata_ingest
		(item_id, scan_job_id, directory_identity, source_key, index_number, parent_index_number,
		 parent_number_defined, import_nfo, import_images, enrich_online)
		SELECT i.id, $1, u.directory_identity, ` + metadataIngestSourceKeySQL + `,
		       u.index_number, u.parent_index_number, u.parent_number_defined,
		       u.import_nfo, u.import_images, u.enrich_online
		FROM unnest(
			$2::text[], $3::text[], $4::integer[], $5::integer[], $6::boolean[],
			$7::boolean[], $8::boolean[], $9::boolean[], $10::boolean[]
		) AS u(item_id, directory_identity, index_number, parent_index_number, parent_number_defined,
		       import_nfo, import_images, enrich_online, preserve_nfo)
		JOIN items i ON i.id = u.item_id
		JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		ON CONFLICT(item_id) DO UPDATE SET
			scan_job_id = EXCLUDED.scan_job_id,
			directory_identity = EXCLUDED.directory_identity,
			source_key = EXCLUDED.source_key,
			index_number = EXCLUDED.index_number,
			parent_index_number = EXCLUDED.parent_index_number,
			parent_number_defined = EXCLUDED.parent_number_defined,
			import_nfo = EXCLUDED.import_nfo OR local_metadata_ingest.import_nfo,
			import_images = EXCLUDED.import_images,
			enrich_online = EXCLUDED.enrich_online,
			nfo_attempts = CASE WHEN ` + sameMetadataIngestSourceSQL + ` THEN local_metadata_ingest.nfo_attempts ELSE 0 END,
			nfo_retry_at = CASE WHEN ` + sameMetadataIngestSourceSQL + ` THEN local_metadata_ingest.nfo_retry_at ELSE '-infinity' END,
			images_attempts = CASE WHEN ` + sameMetadataIngestSourceSQL + ` THEN local_metadata_ingest.images_attempts ELSE 0 END,
			images_retry_at = CASE WHEN ` + sameMetadataIngestSourceSQL + ` THEN local_metadata_ingest.images_retry_at ELSE '-infinity' END`

	batch := &pgx.Batch{}
	batch.Queue(insertBulkFoldersSQL,
		state.library.ID, state.root.id,
		ids, parentIDs, names, sortNames, itemTypes, fullPaths, relatives,
		indexNums, overviews, localHashes, localPaths)
	if len(syncSortIDs) > 0 {
		batch.Queue(`WITH words AS MATERIALIZED (
			SELECT sort_remove_words FROM managed_settings WHERE id = 1
		), generated AS MATERIALIZED (
			SELECT u.id, goby_generated_sort_name(u.name, words.sort_remove_words, false) AS sort_name
			FROM unnest($1::text[], $2::text[]) AS u(id, name)
			CROSS JOIN words
		), updated_meta AS (
			UPDATE item_metadata_state ms
			SET automatic = jsonb_set(ms.automatic, '{SortName}', to_jsonb(generated.sort_name)),
				automatic_sort_name_explicit = false,
				revision = ms.revision + CASE WHEN ms.automatic->>'SortName' IS DISTINCT FROM generated.sort_name THEN 1 ELSE 0 END,
				updated_at = CASE WHEN ms.automatic->>'SortName' IS DISTINCT FROM generated.sort_name THEN clock_timestamp() ELSE ms.updated_at END
			FROM generated
			WHERE ms.item_id = generated.id
			  AND (ms.automatic->>'SortName' IS DISTINCT FROM generated.sort_name OR ms.automatic_sort_name_explicit)
		)
		UPDATE items i
		SET sort_name = generated.sort_name,
			updated_at = clock_timestamp()
		FROM generated
		WHERE i.id = generated.id AND i.sort_name IS DISTINCT FROM generated.sort_name`, syncSortIDs, syncSortNames)
	}
	if len(metaItemIDs) > 0 {
		batch.Queue(insertBulkFolderMetadataSQL,
			state.task.job.ID, metaItemIDs, metaDirIDs, metaIndexes, metaParentIndexes,
			metaParentDefs, metaNFOFlags, metaImageFlags, metaOnlineFlags, metaPreserveFlags)
	}

	results := tx.SendBatch(state.task.ctx, batch)
	if _, err := results.Exec(); err != nil {
		_ = results.Close()
		return false, false, errScanFolderBatchFallback
	}
	if len(syncSortIDs) > 0 {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return false, false, err
		}
	}
	if len(metaItemIDs) > 0 {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return false, false, err
		}
	}
	if err := results.Close(); err != nil {
		return false, false, err
	}

	if err := recordCatalogChanges(tx, changes...); err != nil {
		return false, false, err
	}

	// Final storage proof: re-verify anchor name and each folder's directory identity
	// (plus any absent-NFO directory proof) before committing the transaction.
	owned, ok := tx.(*ownedTx)
	if !ok || owned.ctx == nil {
		return false, false, ErrUnavailable
	}
	deadline, ok := owned.ctx.Deadline()
	if !ok {
		return false, false, ErrUnavailable
	}
	proofCtx, cancel := context.WithDeadline(state.task.ctx, deadline.Add(-scanReconciliationRollbackSpace))
	defer cancel()
	var obs storageObservationLifetime
	proofErr := operation.RunImmediate(proofCtx, granted.root.id, primaryio.Background, func(work context.Context) error {
		return runStorageObservation(work, []*storageObservationLifetime{&obs}, func(check context.Context) (checkErr error) {
			if err := check.Err(); err != nil {
				return err
			}
			root, err := sourceRoot.Open(check)
			if err != nil {
				return errors.Join(ErrRootBindingConflict, err)
			}
			defer func() { checkErr = errors.Join(checkErr, closeDirectoryPrimaryRoot(check, root)) }()
			if err := checkTaskSourceAnchorName(granted.root.allowedPath, sourceRoot.anchor); err != nil {
				return err
			}
			for _, f := range folders {
				if err := check.Err(); err != nil {
					return err
				}
				dir, err := openRegisteredRoot(root, f.metadataPath)
				if err != nil {
					return errScanFolderBatchFallback
				}
				cur, statErr := dir.Stat(".")
				closeErr := closeDirectoryPrimaryRoot(check, dir)
				if statErr != nil || closeErr != nil || !cur.IsDir() || !os.SameFile(f.expected, cur) {
					return errScanFolderBatchFallback
				}
				if err := f.nfoProof.verifyRecoveryDirectory(cur); err != nil {
					return errScanFolderBatchFallback
				}
				if len(f.nfoProof.entries) > 0 {
					if err := f.nfoProof.verify(check, func() (*os.Root, error) {
						return sourceRoot.Open(check)
					}, f.metadataPath); err != nil {
						return errScanFolderBatchFallback
					}
				}
			}
			return check.Err()
		})
	})
	if proofErr != nil {
		if errors.Is(proofErr, errScanFolderBatchFallback) {
			return false, false, errScanFolderBatchFallback
		}
		return false, false, scanReadFailure(proofErr)
	}

	if err := state.task.ctx.Err(); err != nil {
		return false, false, err
	}
	if state.store.closing.Load() {
		return false, false, ErrUnavailable
	}
	if err := tx.Commit(state.task.ctx); err != nil {
		return false, false, err
	}
	committed = true
	return true, false, nil
}
