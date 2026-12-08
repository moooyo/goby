package library

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

const (
	updateExistingBulkItemsSQL = `UPDATE items i
		SET root_id = $2,
			parent_id = u.parent_id,
			name = u.name,
			sort_name = u.sort_name,
			type = u.item_type,
			path = u.full_path,
			is_folder = false,
			relative_path = u.relative_path,
			index_number = u.index_number,
			parent_index_number = u.parent_index_number,
			media = u.media::jsonb,
			overview = u.overview,
			local_metadata = NULL::jsonb,
			local_metadata_hash = u.local_metadata_hash,
			local_metadata_path = u.local_metadata_path,
			file_identity = u.file_identity,
			file_size = u.file_size,
			modified_at = u.modified_at,
			updated_at = now()
		FROM unnest(
			$3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[],
			$10::integer[], $11::integer[], $12::text[], $13::text[], $14::bigint[], $15::timestamptz[],
			$16::text[], $17::text[], $18::text[]
		) AS u(id, parent_id, name, sort_name, item_type, full_path, relative_path,
		       index_number, parent_index_number, media, file_identity, file_size, modified_at,
		       overview, local_metadata_hash, local_metadata_path)
		WHERE i.id = u.id AND i.library_id = $1
		  AND ROW(i.root_id, i.parent_id, i.name, i.sort_name, i.type, i.path,
		          i.is_folder, i.relative_path, i.index_number, i.parent_index_number, i.media,
		          i.overview, i.local_metadata, i.local_metadata_hash, i.local_metadata_path,
		          i.file_identity, i.file_size, i.modified_at)
		      IS DISTINCT FROM ROW($2, u.parent_id, u.name, u.sort_name, u.item_type, u.full_path,
		          false, u.relative_path, u.index_number, u.parent_index_number, u.media::jsonb,
		          u.overview, NULL::jsonb, u.local_metadata_hash, u.local_metadata_path,
		          u.file_identity, u.file_size, u.modified_at)`

	syncExistingBulkMetadataSQL = `WITH words AS MATERIALIZED (
			SELECT sort_remove_words FROM managed_settings WHERE id = 1
		), composed AS MATERIALIZED (
			SELECT i.id,
				jsonb_set(
					catalog_metadata_automatic_values(i.name, i.sort_name, i.overview, i.type, i.index_number, i.parent_index_number, '{}'::jsonb),
					'{SortName}',
					to_jsonb(goby_generated_sort_name(i.name, words.sort_remove_words, false))
				) AS automatic,
				catalog_metadata_source_key(i) AS source_key,
				goby_generated_sort_name(i.name, words.sort_remove_words, false) AS generated_sort_name
			FROM items i
			CROSS JOIN words
			WHERE i.id = ANY($1::text[])
		), updated_meta AS (
			UPDATE item_metadata_state ms
			SET automatic = c.automatic,
				source_key = c.source_key,
				effective = CASE WHEN ms.effective IS NULL THEN NULL ELSE c.automatic END,
				revision = ms.revision + CASE WHEN (ms.automatic IS DISTINCT FROM c.automatic OR ms.source_key IS DISTINCT FROM c.source_key) THEN 1 ELSE 0 END,
				updated_at = CASE WHEN (ms.automatic IS DISTINCT FROM c.automatic OR ms.source_key IS DISTINCT FROM c.source_key) THEN clock_timestamp() ELSE ms.updated_at END
			FROM composed c
			WHERE ms.item_id = c.id
			  AND (ms.automatic IS DISTINCT FROM c.automatic
			       OR ms.source_key IS DISTINCT FROM c.source_key
			       OR (ms.effective IS NOT NULL AND ms.effective IS DISTINCT FROM c.automatic))
		)
		UPDATE items i
		SET sort_name = c.generated_sort_name,
			updated_at = clock_timestamp()
		FROM composed c
		WHERE i.id = c.id AND i.sort_name IS DISTINCT FROM c.generated_sort_name`
)

// prepareExistingBatchMediaItem prepares an existing ordinary video item
// (e.g. during ForceProbe=true or non-warm-prefetched rescans) for batched
// transactional publication. Returns ok=false for any item requiring NFO,
// rename, audio/music, Dolby Vision, or complex per-item handling so it falls
// back cleanly to the single-item publisher.
func (state *scanState) prepareExistingBatchMediaItem(entry readyProbeWork) (*preparedBatchMedia, bool, error) {
	work := entry.work
	input := work.input
	stored := input.stored
	if stored.id == "" || input.unchanged || stored.pendingNFO || stored.hasLocalImages ||
		stored.local.value != nil || stored.local.hash != "" || stored.local.path != "" ||
		work.kind == "audio" {
		return nil, false, nil
	}
	probeCopy := entry.result.info
	input.probe = &probeCopy
	accepted, err := state.acceptScannedMedia(input, work.kind, nil)
	if err != nil {
		return nil, false, err
	}
	if !accepted {
		return nil, false, nil
	}
	path, current := work.path, work.hierarchy
	info, probe := input.info, input.probe
	relative := filepath.ToSlash(path)
	if stored.rootID != state.root.id || stored.relativePath != relative {
		return nil, false, nil
	}
	name := cleanName(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	itemType, parentID, indexNumber, parentIndex := "Movie", current.parentID, 0, 0
	parentNumberDefined := false
	matches := episodePattern.FindStringSubmatch(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	if state.library.CollectionType == "tvshows" || (state.library.CollectionType == "mixed" && len(matches) != 0) {
		itemType = "Episode"
		if len(matches) != 0 {
			parentNumberDefined = true
			parentIndex, _ = strconv.Atoi(matches[2])
			indexNumber, _ = strconv.Atoi(matches[3])
			if current.seriesID == "" || current.seasonID == "" || current.seasonNumber != parentIndex {
				return nil, false, nil
			}
			parentID = current.seasonID
		} else if current.seasonID != "" {
			parentID, parentIndex = current.seasonID, current.seasonNumber
			parentNumberDefined = true
		}
	}
	if itemType == "Episode" {
		if _, namedPair := episodeFilePair(path); namedPair {
			return nil, false, nil
		}
	}
	if stored.itemType != itemType || stored.parentID != parentID {
		return nil, false, nil
	}
	candidates, nfoKind := fileNFOCandidates(path, itemType)
	deferred := state.metadataImport(path, itemType, false)
	deferred.index, deferred.parentIndex, deferred.parentDefined = indexNumber, parentIndex, parentNumberDefined
	if deferred.nfoReuse != nil || deferred.nfoRecovery != nil || deferred.recheckOnly {
		return nil, false, nil
	}
	writableRecovery := scanIngestVideoLibrary(state.library) && state.store.nfoRecoveryWritable(state.root)
	if writableRecovery && EffectiveLibraryOptions(state.library).EnableLocalMetadata && !deferred.nfo {
		return nil, false, nil
	}
	directoryPath := filepath.Clean(filepath.Dir(path))
	var walkAbsentLease *scannedDirectoryLease
	var nfoProof *scannedNFOProof
	if deferred.nfo && validImageScanPath(path) {
		if lease, absent := state.walkNFOAbsent(directoryPath, candidates); absent {
			walkAbsentLease = lease
			if deferred.directoryIdentity != "" {
				nfoProof = &scannedNFOProof{directory: directoryPath, identity: deferred.directoryIdentity}
			}
		}
	}
	var dirLease *scannedDirectoryLease
	if state.activeDirs != nil {
		dirLease = state.activeDirs[directoryPath]
	}
	pubIO, err := input.primary.preparePublicationIO()
	if err != nil {
		return nil, false, nil
	}
	input.primary.publicationIO = pubIO
	cleanupPubIO := func() {
		_ = closeScanPublicationIO(pubIO)
		input.primary.publicationIO = nil
	}
	var nfoObservation localNFOObservation
	var currentInfo os.FileInfo
	var pathErr error
	var provedAbsentNFO, knownNoDiskSubtitles, knownNoDiskImages bool
	if err := input.primary.runPublicationMetadata(pubIO, func(ctx context.Context) error {
		var err error
		switch {
		case deferred.nfo || !EffectiveLibraryOptions(state.library).EnableLocalMetadata:
			nfoObservation.disabled = true
		default:
			nfoObservation, err = state.observeLocalNFO(ctx, candidates, nfoKind)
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
					provedAbsentNFO = true
				}
				if state.cacheWalkSubtitlesAbsent(directoryPath, dirStat, path) {
					knownNoDiskSubtitles = true
				}
				if EffectiveLibraryOptions(state.library).EnableLocalImages && state.cacheWalkImagesAbsent(directoryPath, dirStat, itemType, path, false) {
					knownNoDiskImages = true
				}
			}
		}
		currentInfo, pathErr = state.opened.Lstat(path)
		return ctx.Err()
	}); err != nil {
		cleanupPubIO()
		return nil, false, nil
	}
	if pathErr != nil || !currentInfo.Mode().IsRegular() || !sameMediaSourceFile(info, currentInfo) {
		cleanupPubIO()
		return nil, false, nil
	}
	if provedAbsentNFO {
		deferred.nfo = false
	}
	local, rejected := state.applyScannedNFO(nfoObservation, nfoKind, localMetadata{}, nil)
	if rejected || local.value != nil {
		cleanupPubIO()
		return nil, false, nil
	}
	if nfoProof != nil && nfoKind != "" && deferred.nfo {
		deferred.nfoCheck = scanNFOPending
	}
	if nfoProof != nil && !provedAbsentNFO && nfoObservation.disabled {
		nfoProof.nfo = nfoIngestProof{}
	}
	if deferred.nfoCheck != scanNFOUnchanged && deferred.nfoCheck != scanNFOPending {
		cleanupPubIO()
		return nil, false, nil
	}
	seek := state.defersVideoSeek(itemType, probe)
	dolbyVision := state.pendingDolbyVision(itemType, probe)
	if len(dolbyVision) != 0 {
		cleanupPubIO()
		return nil, false, nil
	}
	name, sortName, overview := describeFromLocal(name, local)
	mediaJSON, err := json.Marshal(probe)
	if err != nil {
		cleanupPubIO()
		return nil, false, err
	}
	if knownNoDiskImages {
		deferred.images = false
	}
	return &preparedBatchMedia{
		ready:                entry,
		pubIO:                pubIO,
		id:                   stored.id,
		path:                 path,
		relative:             relative,
		fullPath:             filepath.Join(state.root.path, path),
		itemType:             itemType,
		parentID:             parentID,
		name:                 name,
		sortName:             sortName,
		overview:             overview,
		indexNumber:          indexNumber,
		parentIndex:          parentIndex,
		mediaJSON:            mediaJSON,
		local:                local,
		deferred:             deferred,
		nfoProof:             nfoProof,
		seek:                 seek,
		knownNoDiskSubtitles: knownNoDiskSubtitles,
		knownNoDiskImages:    knownNoDiskImages,
	}, true, nil
}

func (state *scanState) validateExistingBatchAuthorityAndState(tx pgx.Tx, items []*preparedBatchMedia) (*taskScanRelation, error) {
	relation, err := lockScanPublicationProgress(scanProbeAuthorityTx{ctx: state.task.ctx, tx: tx}, state.task)
	if err != nil {
		return nil, err
	}
	var publicationProgress *taskScanRelation
	if state.task.job.TaskChildID != "" {
		publicationProgress = &relation
	}
	granted, err := state.readPrimaryScanAuthority(state.task.ctx)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		authority := item.ready.work.input.authority
		if authority == nil || authority.root != state.root || authority.libraryID != state.library.ID ||
			authority.jobID != state.task.job.ID || authority.childID != state.task.job.TaskChildID {
			return nil, ErrTaskScanInactive
		}
		capture := authority.capture
		if capture == nil || capture.closed || capture.status != RootBindingVerified || capture.capture == nil ||
			!capture.row.same(granted) || granted.root != authority.root {
			return nil, ErrRootBindingConflict
		}
	}
	if relation.missing || relation.job.ID != state.task.job.ID || relation.job.LibraryID != state.library.ID ||
		relation.job.Status != "Running" || relation.job.TaskChildID != state.task.job.TaskChildID ||
		relation.job.ForceProbe != state.task.job.ForceProbe {
		return nil, ErrTaskScanInactive
	}
	if relation.job.CancelRequested || relation.child != nil && (!activeTaskRun(relation.child.runState) || relation.child.state != "running") {
		return nil, context.Canceled
	}
	if err := state.store.checkScanOperationRootTx(state.task.ctx, tx, state.task, granted); err != nil {
		return nil, err
	}

	ancestorSet := make(map[string]struct{}, len(items)*2)
	relatives := make([]string, 0, len(items))
	ids := make([]string, 0, len(items))
	byID := make(map[string]*preparedBatchMedia, len(items))
	byRel := make(map[string]string, len(items))
	for _, item := range items {
		ids = append(ids, item.id)
		relatives = append(relatives, item.relative)
		byID[item.id] = item
		byRel[item.relative] = item.id
		ancestorSet[item.relative] = struct{}{}
		for parent := item.relative; strings.LastIndexByte(parent, '/') >= 0; {
			parent = parent[:strings.LastIndexByte(parent, '/')]
			ancestorSet[parent] = struct{}{}
		}
	}
	ancestors := make([]string, 0, len(ancestorSet))
	for a := range ancestorSet {
		ancestors = append(ancestors, a)
	}
	var reserved bool
	if err := tx.QueryRow(state.task.ctx, `SELECT EXISTS (
		SELECT 1 FROM theme_reserved_paths WHERE root_id=$1
		  AND ((is_directory AND relative_path=ANY($2::text[])) OR relative_path=ANY($3::text[]))
		UNION ALL
		SELECT 1 FROM extra_reserved_paths WHERE root_id=$1
		  AND ((is_directory AND relative_path=ANY($2::text[])) OR relative_path=ANY($3::text[])))`,
		state.root.id, ancestors, relatives).Scan(&reserved); err != nil {
		return nil, err
	}
	if reserved {
		return nil, errScanBatchFallback
	}

	// Lock all target items and verify stored-source continuity in one query,
	// materializing settings/table-emptiness flags once per batch.
	rows, err := tx.Query(state.task.ctx, `WITH pf AS MATERIALIZED (
		SELECT
			(SELECT sort_remove_words FROM managed_settings WHERE id = 1) AS sort_remove_words,
			(SELECT cardinality(sort_remove_words) > 0 FROM managed_settings WHERE id = 1) AS has_sort_remove_words,
			EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) AS has_themes,
			EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) AS has_extras,
			EXISTS(SELECT 1 FROM item_images LIMIT 1) AS has_images,
			EXISTS(SELECT 1 FROM local_metadata_ingest WHERE import_nfo LIMIT 1) AS has_nfo_ingest
	)
	SELECT i.id, i.root_id, i.relative_path, i.file_identity, i.file_size, i.modified_at, i.media,
		COALESCE(i.parent_id, ''), i.path, i.name, i.type,
		i.sort_name, i.overview, i.index_number, i.parent_index_number,
		i.local_metadata, i.local_metadata_hash, i.local_metadata_path,
		(SELECT jsonb_build_object(
			'Name', ms.automatic->'Name',
			'SortName', ms.automatic->'SortName',
			'Overview', ms.automatic->'Overview',
			'IndexNumber', ms.automatic->'IndexNumber',
			'ParentIndexNumber', ms.automatic->'ParentIndexNumber',
			'ScanSortName', CASE WHEN ms.automatic_sort_name_explicit THEN COALESCE(ms.automatic->>'SortName', '')
				ELSE CASE WHEN pf.has_sort_remove_words THEN goby_generated_sort_name(ms.automatic->>'Name', pf.sort_remove_words) END END)
		 FROM item_metadata_state ms WHERE ms.item_id = i.id),
		(pf.has_images AND EXISTS(SELECT 1 FROM item_images im WHERE im.item_id = i.id)),
		(pf.has_nfo_ingest AND i.type IN ('Episode','Movie') AND EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_nfo)),
		(NOT (pf.has_themes AND EXISTS(SELECT 1 FROM item_theme_resources role WHERE role.resource_item_id = i.id))
		 AND NOT (pf.has_extras AND EXISTS(SELECT 1 FROM item_extra_resources role WHERE role.resource_item_id = i.id)))
	FROM items i
	CROSS JOIN pf
	WHERE i.id = ANY($1::text[]) AND i.library_id = $2
	FOR UPDATE OF i`,
		ids, state.library.ID)
	if err != nil {
		return nil, err
	}
	matched := 0
	for rows.Next() {
		current, scanErr := readStoredFile(scannedRoleRow{row: rows})
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		item, ok := byID[current.id]
		if !ok || !sameScanProbeSource(current, item.ready.work.input.stored) || current.local.value != nil {
			rows.Close()
			return nil, errScanBatchFallback
		}
		matched++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if matched != len(items) {
		return nil, errScanBatchFallback
	}

	// Verify path occupancy in one query.
	occRows, err := tx.Query(state.task.ctx,
		`SELECT id, relative_path FROM items WHERE root_id = $1 AND relative_path = ANY($2::text[]) FOR UPDATE`,
		state.root.id, relatives)
	if err != nil {
		return nil, err
	}
	occCount := 0
	for occRows.Next() {
		var occID, occRel string
		if scanErr := occRows.Scan(&occID, &occRel); scanErr != nil {
			occRows.Close()
			return nil, scanErr
		}
		if byRel[occRel] != occID {
			occRows.Close()
			return nil, errScanBatchFallback
		}
		occCount++
	}
	if err := occRows.Err(); err != nil {
		occRows.Close()
		return nil, err
	}
	occRows.Close()
	if occCount != len(items) {
		return nil, errScanBatchFallback
	}

	// Lock item_metadata_state rows and verify all items are plain automatic
	// ordinary items with no overrides/locks/online/music/auxiliary/entity/subtitle state.
	var metaCount int
	var hasComplex bool
	if err := tx.QueryRow(state.task.ctx, `WITH locked_meta AS (
			SELECT item_id, music_source, online_source, overrides, locked_values, automatic_sort_name_explicit
			FROM item_metadata_state
			WHERE item_id = ANY($1::text[])
			FOR UPDATE
		)
		SELECT
			(SELECT count(*) FROM locked_meta),
			(
				EXISTS(SELECT 1 FROM locked_meta WHERE music_source <> '{}'::jsonb OR online_source <> '{}'::jsonb
				       OR overrides <> '{}'::jsonb OR locked_values <> '{}'::jsonb OR automatic_sort_name_explicit)
				OR EXISTS(SELECT 1 FROM item_theme_resources WHERE owner_item_id = ANY($1::text[]) OR resource_item_id = ANY($1::text[]))
				OR EXISTS(SELECT 1 FROM item_extra_resources WHERE owner_item_id = ANY($1::text[]) OR resource_item_id = ANY($1::text[]))
				OR EXISTS(SELECT 1 FROM item_entities WHERE item_id = ANY($1::text[]))
				OR EXISTS(SELECT 1 FROM item_subtitles WHERE item_id = ANY($1::text[]) AND active)
				OR EXISTS(SELECT 1 FROM item_bitmap_subtitles WHERE item_id = ANY($1::text[]) AND active)
			)`, ids).Scan(&metaCount, &hasComplex); err != nil {
		return nil, err
	}
	if metaCount != len(items) || hasComplex {
		return nil, errScanBatchFallback
	}

	return publicationProgress, nil
}

func (state *scanState) publishExistingMediaBatch(items []*preparedBatchMedia) (committed bool, fallback bool, resultErr error) {
	if len(items) < 2 {
		return false, true, errScanBatchFallback
	}
	tx, err := state.store.beginOwnedTx(state.task.ctx)
	if err != nil {
		return false, false, err
	}
	defer func() {
		if !committed {
			rbErr := rollbackSidecarTransaction(tx, resultErr)
			fallback = rbErr == nil && errors.Is(resultErr, errScanBatchFallback)
			resultErr = errors.Join(resultErr, rbErr)
		}
	}()
	publicationProgress, err := state.validateExistingBatchAuthorityAndState(tx, items)
	if err != nil {
		return false, false, err
	}
	owned, _ := tx.(*ownedTx)
	if owned != nil {
		owned.deferNotificationJournal = true
		defer func() { owned.deferNotificationJournal = false }()
	}

	n := len(items)
	itemIDs := make([]string, n)
	parentIDs := make([]string, n)
	names := make([]string, n)
	sortNames := make([]string, n)
	itemTypes := make([]string, n)
	fullPaths := make([]string, n)
	relPaths := make([]string, n)
	indexNums := make([]int32, n)
	parentIndexNums := make([]int32, n)
	mediaJSONs := make([]string, n)
	fileIDs := make([]string, n)
	fileSizes := make([]int64, n)
	modTimes := make([]time.Time, n)
	overviews := make([]string, n)
	localHashes := make([]string, n)
	localPaths := make([]string, n)

	var (
		metaItemIDs       []string
		metaDirIDs        []string
		metaIndexes       []int32
		metaParentIndexes []int32
		metaParentDefs    []bool
		metaNFOFlags      []bool
		metaImageFlags    []bool
		metaOnlineFlags   []bool
		metaPreserveFlags []bool
		seekItemIDs       []string
		pendingNFOTargets []metadataIngestTarget
		changes           []CatalogChange
	)
	for idx, item := range items {
		info := item.ready.work.input.info
		itemIDs[idx] = item.id
		parentIDs[idx] = item.parentID
		names[idx] = item.name
		sortNames[idx] = item.sortName
		itemTypes[idx] = item.itemType
		fullPaths[idx] = item.fullPath
		relPaths[idx] = item.relative
		indexNums[idx] = int32(item.indexNumber)
		parentIndexNums[idx] = int32(item.parentIndex)
		mediaJSONs[idx] = string(item.mediaJSON)
		fileIDs[idx] = fileIdentity(info)
		fileSizes[idx] = info.Size()
		modTimes[idx] = catalogModifiedTime(info)
		overviews[idx] = item.overview
		localHashes[idx] = item.local.hash
		localPaths[idx] = item.local.path

		nfoFlag := item.deferred.nfo
		preserveNFO := item.deferred.preserveNFO
		if item.deferred.nfoCheck == scanNFOPending {
			nfoFlag = true
			preserveNFO = false
		}
		if nfoFlag || item.deferred.images || item.deferred.online {
			metaItemIDs = append(metaItemIDs, item.id)
			metaDirIDs = append(metaDirIDs, item.deferred.directoryIdentity)
			metaIndexes = append(metaIndexes, int32(item.deferred.index))
			metaParentIndexes = append(metaParentIndexes, int32(item.deferred.parentIndex))
			metaParentDefs = append(metaParentDefs, item.deferred.parentDefined)
			metaNFOFlags = append(metaNFOFlags, nfoFlag)
			metaImageFlags = append(metaImageFlags, item.deferred.images)
			metaOnlineFlags = append(metaOnlineFlags, item.deferred.online)
			metaPreserveFlags = append(metaPreserveFlags, preserveNFO)
			if nfoFlag {
				pendingNFOTargets = append(pendingNFOTargets, metadataIngestTarget{id: item.id, parentID: item.parentID})
			}
		}
		if item.seek {
			seekItemIDs = append(seekItemIDs, item.id)
		}
		if state.task.job.ForceProbe {
			changes = append(changes, CatalogChange{
				Kind:      CatalogUpdated,
				ItemID:    item.id,
				LibraryID: state.library.ID,
				ParentID:  item.parentID,
				IsFolder:  false,
			})
		}
	}

	batch := &pgx.Batch{}
	if state.task.job.ForceProbe {
		batch.Queue(updateExistingBulkItemsSQL,
			state.library.ID, state.root.id,
			itemIDs, parentIDs, names, sortNames, itemTypes, fullPaths, relPaths,
			indexNums, parentIndexNums, mediaJSONs, fileIDs, fileSizes, modTimes,
			overviews, localHashes, localPaths)
	} else {
		batch.Queue(updateExistingBulkItemsSQL+" RETURNING i.id, i.parent_id",
			state.library.ID, state.root.id,
			itemIDs, parentIDs, names, sortNames, itemTypes, fullPaths, relPaths,
			indexNums, parentIndexNums, mediaJSONs, fileIDs, fileSizes, modTimes,
			overviews, localHashes, localPaths)
	}
	batch.Queue(syncExistingBulkMetadataSQL, itemIDs)
	execSteps := 1
	if len(metaItemIDs) > 0 {
		batch.Queue(insertFreshBulkLocalMetadataSQL,
			state.task.job.ID, metaItemIDs, metaDirIDs, metaIndexes, metaParentIndexes,
			metaParentDefs, metaNFOFlags, metaImageFlags, metaOnlineFlags, metaPreserveFlags)
		execSteps++
	}
	if len(seekItemIDs) > 0 {
		batch.Queue(insertFreshBulkVideoSeekSQL, seekItemIDs, state.task.job.ID, media.VideoSeekIndexVersion)
		execSteps++
	}

	results := tx.SendBatch(state.task.ctx, batch)
	if state.task.job.ForceProbe {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return false, false, errScanBatchFallback
		}
	} else {
		updRows, err := results.Query()
		if err != nil {
			_ = results.Close()
			return false, false, errScanBatchFallback
		}
		for updRows.Next() {
			var chID, chParent string
			if scanErr := updRows.Scan(&chID, &chParent); scanErr != nil {
				updRows.Close()
				_ = results.Close()
				return false, false, scanErr
			}
			changes = append(changes, CatalogChange{
				Kind:      CatalogUpdated,
				ItemID:    chID,
				LibraryID: state.library.ID,
				ParentID:  chParent,
				IsFolder:  false,
			})
		}
		if err := updRows.Err(); err != nil {
			updRows.Close()
			_ = results.Close()
			return false, false, err
		}
		updRows.Close()
	}
	for step := 0; step < execSteps; step++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return false, false, err
		}
	}
	if err := results.Close(); err != nil {
		return false, false, err
	}
	if len(pendingNFOTargets) > 0 {
		if err := recordMetadataIngestVisibilityBatch(state.task.ctx, tx, pendingNFOTargets, state.library.ID); err != nil {
			return false, false, err
		}
	}
	if len(changes) > 0 {
		if err := recordCatalogChanges(tx, changes...); err != nil {
			return false, false, err
		}
	}
	if owned != nil {
		owned.deferNotificationJournal = false
		if err := owned.recordNotificationJournal(); err != nil {
			return false, false, err
		}
	}
	candidateProgress := state.task.job
	candidateProgress.Updated += len(items)
	progressInItemTx, committedProgress, err := state.writeScannedMediaProgress(tx, publicationProgress, candidateProgress)
	if err != nil {
		return false, false, err
	}
	if err := state.task.ctx.Err(); err != nil {
		return false, false, err
	}
	if state.store.closing.Load() {
		return false, false, ErrUnavailable
	}
	if err := state.revalidateBatchProbeStorageWithNFO(tx, items); err != nil {
		if state.task.ctx.Err() != nil {
			return false, false, state.task.ctx.Err()
		}
		if state.store.closing.Load() {
			return false, false, ErrUnavailable
		}
		return false, false, errScanBatchFallback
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
	savedProgress := candidateProgress
	if publicationProgress != nil {
		state.task.job.Scanned, state.task.job.Added, state.task.job.Updated =
			committedProgress.Scanned, committedProgress.Added, committedProgress.Updated
		savedProgress = committedProgress
	} else {
		state.task.job.Updated = candidateProgress.Updated
	}
	state.task.recordSavedProgress(savedProgress, time.Now())
	if progressInItemTx {
		state.store.notifyScanUpdate()
	}
	return true, false, nil
}
