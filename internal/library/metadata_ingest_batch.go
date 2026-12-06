package library

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/primaryio"
	"github.com/moooyo/goby/internal/systemevents"
)

const (
	localMetadataIngestBatchSize  = 32
	localArtworkBatchMaxOpenFiles = 128

	retireLocalMetadataImportBatchSQL = `WITH deleted AS (
	DELETE FROM local_metadata_ingest
	WHERE item_id=$1 AND scan_job_id=$2
		AND NOT enrich_online
		AND (($3 AND import_nfo AND NOT import_images) OR (NOT $3 AND import_images AND NOT import_nfo))
	RETURNING false AS import_nfo, false AS import_images, enrich_online
), updated AS (
	UPDATE local_metadata_ingest
	SET import_nfo = CASE WHEN $3 THEN false ELSE import_nfo END,
		import_images = CASE WHEN NOT $3 THEN false ELSE import_images END
	WHERE item_id=$1 AND scan_job_id=$2
		AND (($3 AND import_nfo AND (import_images OR enrich_online))
			OR (NOT $3 AND import_images AND (import_nfo OR enrich_online)))
	RETURNING import_nfo, import_images, enrich_online
)
SELECT import_nfo, import_images, enrich_online FROM deleted
UNION ALL
SELECT import_nfo, import_images, enrich_online FROM updated`

	mergedLocalNFOUpdateSQL = `WITH updated_item AS (
	UPDATE items SET
		local_metadata = $2, local_metadata_hash = $3, local_metadata_path = $4,
		parent_index_number = COALESCE($5::integer, parent_index_number),
		name = $6, sort_name = $7, overview = $8,
		index_number = CASE WHEN type IN ('Episode', 'Audio') THEN COALESCE($9::integer, 0) ELSE index_number END,
		updated_at = CASE WHEN ROW(name, sort_name, overview, index_number) IS DISTINCT FROM
			ROW($6::text, $7::text, $8::text, CASE WHEN type IN ('Episode', 'Audio') THEN COALESCE($9::integer, 0) ELSE index_number END)
			THEN clock_timestamp() ELSE updated_at END
	WHERE id = $1
	RETURNING *
), next_key AS (
	SELECT catalog_metadata_source_key(ui) AS source_key FROM updated_item ui
)
UPDATE item_metadata_state ms
SET automatic = $10, source_key = nk.source_key, effective = $11,
	revision = ms.revision + CASE WHEN (ms.automatic IS DISTINCT FROM $10::jsonb OR ms.source_key IS DISTINCT FROM nk.source_key) THEN 1 ELSE 0 END,
	updated_at = CASE WHEN (ms.automatic IS DISTINCT FROM $10::jsonb OR ms.source_key IS DISTINCT FROM nk.source_key) THEN clock_timestamp() ELSE ms.updated_at END
FROM next_key nk
WHERE ms.item_id = $1
  AND (ms.automatic IS DISTINCT FROM $10::jsonb OR ms.source_key IS DISTINCT FROM nk.source_key OR ms.effective IS DISTINCT FROM $11::jsonb)`
)

func projectionHasCatalogEntities(projection []byte) bool {
	if len(projection) == 0 {
		return false
	}
	var fields struct {
		Genres       []json.RawMessage `json:"Genres"`
		Tags         []json.RawMessage `json:"Tags"`
		Studios      []json.RawMessage `json:"Studios"`
		People       []json.RawMessage `json:"People"`
		Artists      []json.RawMessage `json:"Artists"`
		AlbumArtists []json.RawMessage `json:"AlbumArtists"`
	}
	if err := json.Unmarshal(projection, &fields); err != nil {
		return true
	}
	return len(fields.Genres) > 0 || len(fields.Tags) > 0 || len(fields.Studios) > 0 ||
		len(fields.People) > 0 || len(fields.Artists) > 0 || len(fields.AlbumArtists) > 0
}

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

	// Lock and verify all targets, read managed sort settings once, and fetch
	// existing local metadata, metadata controls, auxiliary/entity presence, and
	// before-catalog snapshots in one pgx.Batch round-trip.
	lockQuery := metadataIngestTargetLock
	lockBatch := &pgx.Batch{}
	lockBatch.Queue(`SELECT sort_remove_words FROM managed_settings WHERE id = 1`)
	itemLockReadSQL := `SELECT i.local_metadata, i.local_metadata_hash, i.local_metadata_path,
		i.parent_index_number, i.index_number, i.type,
		ms.music_source, CASE WHEN ms.online_type=i.type THEN ms.online_source ELSE '{}'::jsonb END,
		ms.overrides, ms.locked_values, ms.automatic_sort_name_explicit,
		(EXISTS(SELECT 1 FROM local_nfo_recovery_work WHERE item_id=i.id)
		 OR EXISTS(SELECT 1 FROM local_nfo_recovery_sources WHERE item_id=i.id)),
		(EXISTS(SELECT 1 FROM item_theme_resources WHERE active AND owner_item_id=i.id)
		 OR EXISTS(SELECT 1 FROM item_extra_resources WHERE active AND owner_item_id=i.id)),
		(EXISTS(SELECT 1 FROM item_theme_resources WHERE resource_item_id=i.id)
		 OR EXISTS(SELECT 1 FROM item_extra_resources WHERE resource_item_id=i.id)),
		EXISTS(SELECT 1 FROM item_entities WHERE item_id=i.id),
		` + scanCatalogSnapshotColumns + `
		FROM items i JOIN item_metadata_state ms ON ms.item_id = i.id
		WHERE i.id = $1 FOR UPDATE OF i, ms`
	for _, idx := range lockOrder {
		t := items[idx].target
		lockBatch.Queue(lockQuery, library.ID, t.id, t.jobID)
		lockBatch.Queue(itemLockReadSQL, t.id)
	}
	type existingLocal struct {
		raw                 []byte
		hash, path          string
		currentParentIdx    int
		currentIdx          int
		itemType            string
		musicSource         []byte
		onlineSource        []byte
		rawOverrides        []byte
		rawLocks            []byte
		sortNameExplicit    bool
		hasRecoveryRows     bool
		hasAuxChildren      bool
		isAuxRole           bool
		hasExistingEntities bool
		before              scanCatalogSnapshot
	}
	existing := make([]existingLocal, len(items))
	var sortRemoveWords []string
	lockResults := tx.SendBatch(ctx, lockBatch)
	var lockErr error
	if err := lockResults.QueryRow().Scan(&sortRemoveWords); err != nil {
		lockErr = err
	}
	for _, idx := range lockOrder {
		current, err := readMetadataIngestTarget(lockResults.QueryRow())
		if err != nil && lockErr == nil {
			lockErr = err
		} else if err == nil && lockErr == nil && !matchMetadataIngestTarget(items[idx].target, current, localIngestNFO) {
			lockErr = errMetadataIngestChanged
		}
		var ex existingLocal
		var snap scanCatalogSnapshot
		if err := lockResults.QueryRow().Scan(
			&ex.raw, &ex.hash, &ex.path, &ex.currentParentIdx, &ex.currentIdx, &ex.itemType,
			&ex.musicSource, &ex.onlineSource, &ex.rawOverrides, &ex.rawLocks, &ex.sortNameExplicit,
			&ex.hasRecoveryRows, &ex.hasAuxChildren, &ex.isAuxRole, &ex.hasExistingEntities,
			&snap.change.ItemID, &snap.change.LibraryID, &snap.change.ParentID,
			&snap.change.IsFolder, &snap.change.IsCollectionFolder, &snap.properties,
		); err != nil && lockErr == nil {
			lockErr = err
		} else if err == nil {
			snap.present = true
			ex.before = snap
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

	// Defer notification journal upsert across the batch so
	// goby_record_notification_source executes once per batch instead of 2x per item.
	owned, _ := tx.(*ownedTx)
	if owned != nil {
		owned.deferNotificationJournal = true
		defer func() { owned.deferNotificationJournal = false }()
	}

	checkedSeasons := make(map[seasonBindingKey]bool)
	type nfoFastWork struct {
		idx                int
		changed            bool
		fastEligible       bool
		localJSON          []byte
		parentNumber       *int
		effectiveIndex     int
		effectiveParent    int
		needsGeneratedSort bool
		automatic          []byte
		effective          MetadataValues
		projection         []byte
		syncEntities       bool
		needsRecovery      bool
		recoveryData       []byte
	}
	works := make([]nfoFastWork, 0, len(lockOrder))
	autoBatch := &pgx.Batch{}
	autoCount := 0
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
		var data []byte
		if item.trusted {
			data = item.observation.data
		}
		needsRecovery := ex.hasRecoveryRows || (item.source.valid() && len(data) > 0 && item.local.hash != "")
		fastEligible := item.target.kind != "Audio" && !ex.hasAuxChildren && !ex.isAuxRole &&
			string(ex.musicSource) == "{}" && string(ex.onlineSource) == "{}" &&
			string(ex.rawOverrides) == "{}" && string(ex.rawLocks) == "{}" &&
			ex.before.present && ex.before.change.LibraryID == library.ID
		w := nfoFastWork{
			idx:           idx,
			changed:       changed,
			fastEligible:  fastEligible,
			needsRecovery: needsRecovery,
			recoveryData:  data,
		}
		if fastEligible && changed {
			localJSON, err := encodeLocalMetadata(item.local)
			if err != nil {
				return 0, 0, false, nil
			}
			w.localJSON = localJSON
			w.effectiveIndex = ex.currentIdx
			w.effectiveParent = ex.currentParentIdx
			if item.target.kind == "Episode" {
				w.effectiveIndex = item.index
				w.effectiveParent = item.parentIndex
				pn := item.parentIndex
				w.parentNumber = &pn
			}
			var sortTitle string
			if len(localJSON) > 0 {
				fields, fieldErr := metadataSourceObject(localJSON)
				if fieldErr != nil {
					return 0, 0, false, nil
				}
				if raw, present := fields["SortName"]; present {
					if json.Unmarshal(raw, &sortTitle) != nil {
						return 0, 0, false, nil
					}
				}
			}
			if !ex.sortNameExplicit && sortTitle == "" {
				w.needsGeneratedSort = true
				autoBatch.Queue(`WITH base AS (
					SELECT catalog_metadata_automatic_values($1, $2, $3, $4, $5, $6, $7::jsonb) AS val
				)
				SELECT jsonb_set(base.val, '{SortName}', to_jsonb(goby_generated_sort_name(base.val->>'Name', $8::text[], false)))
				FROM base`,
					item.name, item.sortName, item.overview, ex.itemType, w.effectiveIndex, w.effectiveParent, localJSON, sortRemoveWords)
			} else {
				autoBatch.Queue(`SELECT catalog_metadata_automatic_values($1, $2, $3, $4, $5, $6, $7::jsonb)`,
					item.name, item.sortName, item.overview, ex.itemType, w.effectiveIndex, w.effectiveParent, localJSON)
			}
			autoCount++
		}
		works = append(works, w)
	}

	if autoCount > 0 {
		autoResults := tx.SendBatch(ctx, autoBatch)
		var autoErr error
		for i := range works {
			if !works[i].fastEligible || !works[i].changed {
				continue
			}
			if err := autoResults.QueryRow().Scan(&works[i].automatic); err != nil && autoErr == nil {
				autoErr = err
			}
		}
		if closeErr := autoResults.Close(); closeErr != nil && autoErr == nil {
			autoErr = closeErr
		}
		if autoErr != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
		for i := range works {
			w := &works[i]
			if !w.fastEligible || !w.changed {
				continue
			}
			if !w.needsGeneratedSort {
				// Fallback to single-item path when explicit/custom SortName requires applyAutomaticSorting.
				w.fastEligible = false
				continue
			}
			effective, _, err := composeMetadataValues(w.automatic, nil, nil)
			if err != nil {
				return 0, 0, false, nil
			}
			projection, err := buildMetadataProjection(w.localJSON, nil, nil, effective)
			if err != nil {
				return 0, 0, false, nil
			}
			w.effective = effective
			w.projection = projection
			w.syncEntities = existing[w.idx].hasExistingEntities || projectionHasCatalogEntities(projection)
		}
	}

	// Pipeline all fast-eligible writes (merged item+metadata update, optional
	// entity sync, after-snapshot read, optional recovery rows, and ingest row
	// retirement) in one single pgx.Batch round-trip.
	writeBatch := &pgx.Batch{}
	afterReadSQL := "SELECT " + scanCatalogSnapshotColumns + `
		FROM items i LEFT JOIN item_metadata_state ms ON ms.item_id = i.id WHERE i.id = $1`
	hasFastWrite := false
	for i := range works {
		w := &works[i]
		if !w.fastEligible {
			continue
		}
		hasFastWrite = true
		item := &items[w.idx]
		if w.changed {
			writeBatch.Queue(mergedLocalNFOUpdateSQL,
				item.target.id, w.localJSON, item.local.hash, item.local.path, w.parentNumber,
				w.effective.Name, w.effective.SortName, w.effective.Overview, w.effective.IndexNumber,
				w.automatic, w.projection)
			if w.syncEntities {
				writeBatch.Queue("SELECT sync_catalog_item_entities($1, $2::jsonb)", item.target.id, w.projection)
			}
			writeBatch.Queue(afterReadSQL, item.target.id)
		}
		if w.needsRecovery {
			queueNFORecoveryObservation(writeBatch, row, item.target.id, item.target.jobID, item.source, w.recoveryData, item.local.hash)
		}
		writeBatch.Queue(retireLocalMetadataImportBatchSQL, item.target.id, item.target.jobID, true)
	}

	batchUpdated := 0
	needOnlineMetaEvent := false
	needOnlineImagesEvent := false
	enableOnlineImages := EffectiveLibraryOptions(library).EnableOnlineImages
	fastTargets := make([]metadataIngestTarget, 0, len(works))

	if hasFastWrite {
		writeResults := tx.SendBatch(ctx, writeBatch)
		var writeErr error
		afterSnaps := make([]scanCatalogSnapshot, len(works))
		for i := range works {
			w := &works[i]
			if !w.fastEligible {
				continue
			}
			item := &items[w.idx]
			if w.changed {
				if _, err := writeResults.Exec(); err != nil && writeErr == nil {
					writeErr = err
				}
				if w.syncEntities {
					if _, err := writeResults.Exec(); err != nil && writeErr == nil {
						writeErr = err
					}
				}
				snap, err := scanCatalogSnapshotRow(writeResults.QueryRow())
				if err != nil && writeErr == nil {
					writeErr = err
				} else if err == nil {
					afterSnaps[i] = snap
				}
			}
			if w.needsRecovery {
				if _, err := writeResults.Exec(); err != nil && writeErr == nil {
					writeErr = err
				}
				if _, err := writeResults.Exec(); err != nil && writeErr == nil {
					writeErr = err
				}
			}
			var pending scanMetadataImport
			if err := writeResults.QueryRow().Scan(&pending.nfo, &pending.images, &pending.online); err != nil && writeErr == nil {
				if errors.Is(err, pgx.ErrNoRows) {
					writeErr = errMetadataIngestChanged
				} else {
					writeErr = err
				}
			} else if err == nil {
				if !pending.nfo && pending.online && s.enrichOnlineMetadata {
					needOnlineMetaEvent = true
				}
				if !pending.nfo && !pending.images && enableOnlineImages {
					needOnlineImagesEvent = true
				}
				fastTargets = append(fastTargets, item.target)
			}
		}
		if closeErr := writeResults.Close(); closeErr != nil && writeErr == nil {
			writeErr = closeErr
		}
		if writeErr != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
		for i := range works {
			w := &works[i]
			if !w.fastEligible || !w.changed {
				continue
			}
			if err := recordScanCatalogChange(tx, library.ID, existing[w.idx].before, afterSnaps[i], false); err != nil {
				if ctx.Err() != nil {
					return 0, 0, false, ctx.Err()
				}
				return 0, 0, false, nil
			}
			batchUpdated++
		}
	}

	// Deduplicate visibility parent lookups across all fast-path items in one query.
	if len(fastTargets) > 0 {
		parentSeen := make(map[string]struct{}, len(fastTargets))
		parentIDs := make([]string, 0, len(fastTargets))
		for _, t := range fastTargets {
			if t.parentID != "" {
				if _, ok := parentSeen[t.parentID]; !ok {
					parentSeen[t.parentID] = struct{}{}
					parentIDs = append(parentIDs, t.parentID)
				}
			}
		}
		parentInfo := make(map[string]CatalogChange, len(parentIDs))
		if len(parentIDs) > 0 {
			rows, err := tx.Query(ctx, `SELECT id, COALESCE(parent_id,''), type='CollectionFolder'
				FROM items WHERE id = ANY($1::text[]) AND library_id = $2 AND is_folder`, parentIDs, library.ID)
			if err != nil {
				if ctx.Err() != nil {
					return 0, 0, false, ctx.Err()
				}
				return 0, 0, false, nil
			}
			for rows.Next() {
				var pid, grandParent string
				var isCollection bool
				if err := rows.Scan(&pid, &grandParent, &isCollection); err != nil {
					rows.Close()
					return 0, 0, false, nil
				}
				parentInfo[pid] = CatalogChange{
					Kind: CatalogUpdated, ItemID: pid, LibraryID: library.ID,
					ParentID: grandParent, IsFolder: true, IsCollectionFolder: isCollection, ChildrenRemoved: true,
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return 0, 0, false, nil
			}
			rows.Close()
		}
		visChanges := make([]CatalogChange, 0, len(fastTargets)+len(parentInfo))
		for _, t := range fastTargets {
			visChanges = append(visChanges, CatalogChange{
				Kind: CatalogUpdated, ItemID: t.id, LibraryID: library.ID,
				ParentID: t.parentID, IsFolder: t.folder, ChildrenAdded: t.folder,
			})
		}
		for _, pid := range parentIDs {
			if parent, ok := parentInfo[pid]; ok {
				visChanges = append(visChanges, parent)
			}
		}
		if err := mergeAuxiliaryCatalogChanges(tx, visChanges, false); err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
	}

	// Execute any non-fast items (overrides/locks/online/music/custom sort/aux) via the full path.
	for i := range works {
		w := &works[i]
		if w.fastEligible {
			continue
		}
		item := &items[w.idx]
		if w.changed {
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
		if w.needsRecovery {
			if err := finishNFORecoveryObservation(ctx, tx, row, item.target.id, item.target.jobID, item.source, w.recoveryData, item.local.hash); err != nil {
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

	if needOnlineMetaEvent {
		if err := systemevents.RecordForLibrary(taskSourcePublicationTx{ctx: ctx, tx: tx}.Exec, systemevents.OnlineMetadataIngestRequested, library.ID); err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
	}
	if needOnlineImagesEvent {
		if err := systemevents.RecordForLibrary(taskSourcePublicationTx{ctx: ctx, tx: tx}.Exec, systemevents.OnlineImagesRequested, library.ID); err != nil {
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
	// Pipeline target lock + image comparison + existing-row check for all items in one pgx.Batch.
	lockBatch := &pgx.Batch{}
	compareSQL := imageCatalogReplacementComparisonSQL + `
		SELECT i.id, i.library_id, COALESCE(i.parent_id, ''), i.is_folder,
			i.type = 'CollectionFolder', comparison.changed,
			CASE WHEN comparison.changed THEN ` + imageCatalogSnapshotProjection + ` ELSE '' END,
			EXISTS(SELECT 1 FROM item_images im WHERE im.item_id = i.id)
		FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		CROSS JOIN comparison
		WHERE i.id = $1 AND i.library_id = $2 AND i.root_id = $3 FOR UPDATE OF i`
	for _, idx := range lockOrder {
		item := &items[idx]
		t := item.target
		lockBatch.Queue(metadataIngestTargetLock, library.ID, t.id, t.jobID)
		lockBatch.Queue(compareSQL, t.id, library.ID, row.root.id, item.replaceTypes,
			item.replacement.types, item.replacement.indexes, item.replacement.paths,
			item.replacement.identities, item.replacement.hashes, item.replacement.sizes,
			item.replacement.modified, item.replacement.widths, item.replacement.heights, item.replacement.mimes)
	}
	type artworkLockState struct {
		before      imageCatalogSnapshot
		changed     bool
		hasExisting bool
	}
	artStates := make([]artworkLockState, len(lockOrder))
	lockResults := tx.SendBatch(ctx, lockBatch)
	var lockErr error
	for pos, idx := range lockOrder {
		current, err := readMetadataIngestTarget(lockResults.QueryRow())
		if err != nil && lockErr == nil {
			lockErr = err
		} else if err == nil && lockErr == nil && !matchMetadataIngestTarget(items[idx].target, current, localIngestArtwork) {
			lockErr = errMetadataIngestChanged
		}
		st := artworkLockState{before: imageCatalogSnapshot{owner: CatalogChange{Kind: CatalogUpdated}}}
		if err := lockResults.QueryRow().Scan(
			&st.before.owner.ItemID, &st.before.owner.LibraryID, &st.before.owner.ParentID,
			&st.before.owner.IsFolder, &st.before.owner.IsCollectionFolder,
			&st.changed, &st.before.properties, &st.hasExisting,
		); err != nil && lockErr == nil {
			lockErr = err
		}
		artStates[pos] = st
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

	// Pipeline all item_images updates, after-snapshot reads, and ingest row
	// retirements across the entire batch in one pgx.Batch round-trip.
	const deleteItemImagesSQL = `DELETE FROM item_images im
		USING unnest($2::text[], $3::integer[]) AS replacement(image_type, image_count)
		WHERE im.item_id = $1 AND im.image_type = replacement.image_type
		AND im.image_index >= replacement.image_count`
	const upsertItemImagesSQL = `INSERT INTO item_images
		(item_id, root_id, image_type, image_index, relative_path, file_identity, source_hash,
		 file_size, modified_at, width, height, mime_type)
		SELECT $1,$2,replacement.image_type,replacement.image_index,replacement.relative_path,
		 replacement.file_identity,replacement.source_hash,replacement.file_size,replacement.modified_at,
		 replacement.width,replacement.height,replacement.mime_type
		FROM unnest($3::text[],$4::integer[],$5::text[],$6::text[],$7::text[],$8::bigint[],
		 $9::timestamptz[],$10::integer[],$11::integer[],$12::text[])
		AS replacement(image_type,image_index,relative_path,file_identity,source_hash,file_size,
		 modified_at,width,height,mime_type)
		WHERE true
		ON CONFLICT (item_id, image_type, image_index) DO UPDATE SET
		 root_id = EXCLUDED.root_id, relative_path = EXCLUDED.relative_path,
		 file_identity = EXCLUDED.file_identity, source_hash = EXCLUDED.source_hash,
		 file_size = EXCLUDED.file_size, modified_at = EXCLUDED.modified_at,
		 width = EXCLUDED.width, height = EXCLUDED.height, mime_type = EXCLUDED.mime_type
		WHERE (item_images.root_id, item_images.relative_path, item_images.file_identity,
		 item_images.source_hash, item_images.file_size, item_images.modified_at,
		 item_images.width, item_images.height, item_images.mime_type)
		IS DISTINCT FROM (EXCLUDED.root_id, EXCLUDED.relative_path, EXCLUDED.file_identity,
		 EXCLUDED.source_hash, EXCLUDED.file_size, EXCLUDED.modified_at,
		 EXCLUDED.width, EXCLUDED.height, EXCLUDED.mime_type)`
	afterImageSQL := `SELECT i.id, i.library_id, COALESCE(i.parent_id, ''), i.is_folder,
		i.type = 'CollectionFolder', ` + imageCatalogSnapshotProjection + `
		FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE i.id = $1 AND i.library_id = $2 AND i.root_id = $3`

	writeBatch := &pgx.Batch{}
	for pos, idx := range lockOrder {
		item := &items[idx]
		st := artStates[pos]
		if st.changed {
			if st.hasExisting {
				writeBatch.Queue(deleteItemImagesSQL, item.target.id, item.replaceTypes, item.replaceCounts)
			}
			if len(item.replacement.types) != 0 {
				writeBatch.Queue(upsertItemImagesSQL,
					item.target.id, row.root.id,
					item.replacement.types, item.replacement.indexes, item.replacement.paths,
					item.replacement.identities, item.replacement.hashes, item.replacement.sizes,
					item.replacement.modified, item.replacement.widths, item.replacement.heights, item.replacement.mimes)
			}
			writeBatch.Queue(afterImageSQL, item.target.id, library.ID, row.root.id)
		}
		writeBatch.Queue(retireLocalMetadataImportBatchSQL, item.target.id, item.target.jobID, false)
	}

	writeResults := tx.SendBatch(ctx, writeBatch)
	var writeErr error
	catalogChanges := make([]CatalogChange, 0, len(lockOrder))
	needOnlineImagesEvent := false
	enableOnlineImages := EffectiveLibraryOptions(library).EnableOnlineImages
	for pos, idx := range lockOrder {
		item := &items[idx]
		st := artStates[pos]
		if st.changed {
			var changedRows int64
			if st.hasExisting {
				tag, err := writeResults.Exec()
				if err != nil && writeErr == nil {
					writeErr = err
				}
				changedRows += tag.RowsAffected()
			}
			if len(item.replacement.types) != 0 {
				tag, err := writeResults.Exec()
				if err != nil && writeErr == nil {
					writeErr = err
				}
				changedRows += tag.RowsAffected()
			}
			after := imageCatalogSnapshot{owner: CatalogChange{Kind: CatalogUpdated}}
			if err := writeResults.QueryRow().Scan(
				&after.owner.ItemID, &after.owner.LibraryID, &after.owner.ParentID,
				&after.owner.IsFolder, &after.owner.IsCollectionFolder, &after.properties,
			); err != nil && writeErr == nil {
				writeErr = err
			} else if err == nil && changedRows > 0 && st.before.properties != after.properties {
				catalogChanges = append(catalogChanges, after.owner)
			}
		}
		var pending scanMetadataImport
		if err := writeResults.QueryRow().Scan(&pending.nfo, &pending.images, &pending.online); err != nil && writeErr == nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeErr = errMetadataIngestChanged
			} else {
				writeErr = err
			}
		} else if err == nil && !pending.nfo && !pending.images && enableOnlineImages {
			needOnlineImagesEvent = true
		}
	}
	if closeErr := writeResults.Close(); closeErr != nil && writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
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
	if len(catalogChanges) > 0 {
		if err := recordCatalogChanges(tx, catalogChanges...); err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
	}
	if needOnlineImagesEvent {
		if err := systemevents.RecordForLibrary(taskSourcePublicationTx{ctx: ctx, tx: tx}.Exec, systemevents.OnlineImagesRequested, library.ID); err != nil {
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
