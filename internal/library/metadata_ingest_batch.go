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
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/primaryio"
	"github.com/moooyo/goby/internal/systemevents"
)

const (
	localMetadataIngestBatchSize  = 32
	localArtworkBatchMaxOpenFiles = 128

	retireLocalMetadataImportBulkSQL = `WITH targets AS (
	SELECT u.item_id, u.scan_job_id
	FROM unnest($1::text[], $2::text[]) AS u(item_id, scan_job_id)
), deleted AS (
	DELETE FROM local_metadata_ingest q
	USING targets t
	WHERE q.item_id = t.item_id AND q.scan_job_id = t.scan_job_id
		AND NOT q.enrich_online
		AND (($3 AND q.import_nfo AND NOT q.import_images) OR (NOT $3 AND q.import_images AND NOT q.import_nfo))
	RETURNING q.item_id, false AS import_nfo, false AS import_images, q.enrich_online
), updated AS (
	UPDATE local_metadata_ingest q
	SET import_nfo = CASE WHEN $3 THEN false ELSE q.import_nfo END,
		import_images = CASE WHEN NOT $3 THEN false ELSE q.import_images END
	FROM targets t
	WHERE q.item_id = t.item_id AND q.scan_job_id = t.scan_job_id
		AND (($3 AND q.import_nfo AND (q.import_images OR q.enrich_online))
			OR (NOT $3 AND q.import_images AND (q.import_nfo OR q.enrich_online)))
	RETURNING q.item_id, q.import_nfo, q.import_images, q.enrich_online
)
SELECT item_id, import_nfo, import_images, enrich_online FROM deleted
UNION ALL
SELECT item_id, import_nfo, import_images, enrich_online FROM updated`

	mergedLocalNFOUpdateBulkSQL = `WITH inputs AS (
	SELECT u.item_id, u.local_metadata, u.local_metadata_hash, u.local_metadata_path,
		u.parent_index_number, u.name, u.sort_name, u.overview, u.index_number,
		u.automatic, u.effective
	FROM unnest($1::text[], $2::jsonb[], $3::text[], $4::text[], $5::integer[],
		$6::text[], $7::text[], $8::text[], $9::integer[], $10::jsonb[], $11::jsonb[])
		AS u(item_id, local_metadata, local_metadata_hash, local_metadata_path,
			parent_index_number, name, sort_name, overview, index_number, automatic, effective)
), updated_item AS (
	UPDATE items i SET
		local_metadata = inp.local_metadata,
		local_metadata_hash = inp.local_metadata_hash,
		local_metadata_path = inp.local_metadata_path,
		parent_index_number = COALESCE(inp.parent_index_number, i.parent_index_number),
		name = inp.name,
		sort_name = inp.sort_name,
		overview = inp.overview,
		index_number = CASE WHEN i.type IN ('Episode', 'Audio') THEN COALESCE(inp.index_number, 0) ELSE i.index_number END,
		updated_at = CASE WHEN ROW(i.name, i.sort_name, i.overview, i.index_number) IS DISTINCT FROM
			ROW(inp.name, inp.sort_name, inp.overview, CASE WHEN i.type IN ('Episode', 'Audio') THEN COALESCE(inp.index_number, 0) ELSE i.index_number END)
			THEN clock_timestamp() ELSE i.updated_at END
	FROM inputs inp
	WHERE i.id = inp.item_id
	RETURNING i.*
), next_keys AS (
	SELECT ui.id AS item_id, catalog_metadata_source_key(ui) AS source_key, inp.automatic, inp.effective
	FROM updated_item ui
	JOIN inputs inp ON inp.item_id = ui.id
)
UPDATE item_metadata_state ms
SET automatic = nk.automatic,
	source_key = nk.source_key,
	effective = nk.effective,
	revision = ms.revision + CASE WHEN (ms.automatic IS DISTINCT FROM nk.automatic OR ms.source_key IS DISTINCT FROM nk.source_key) THEN 1 ELSE 0 END,
	updated_at = CASE WHEN (ms.automatic IS DISTINCT FROM nk.automatic OR ms.source_key IS DISTINCT FROM nk.source_key) THEN clock_timestamp() ELSE ms.updated_at END
FROM next_keys nk
WHERE ms.item_id = nk.item_id
  AND (ms.automatic IS DISTINCT FROM nk.automatic OR ms.source_key IS DISTINCT FROM nk.source_key OR ms.effective IS DISTINCT FROM nk.effective)`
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
	// before-catalog snapshots in one pgx.Batch round-trip using bulk queries.
	lockItemIDs := make([]string, len(lockOrder))
	lockJobIDs := make([]string, len(lockOrder))
	idxByItemID := make(map[string]int, len(lockOrder))
	for pos, idx := range lockOrder {
		t := items[idx].target
		lockItemIDs[pos] = t.id
		lockJobIDs[pos] = t.jobID
		idxByItemID[t.id] = idx
	}
	lockBatch := &pgx.Batch{}
	lockBatch.Queue(`SELECT sort_remove_words FROM managed_settings WHERE id = 1`)
	lockBatch.Queue(metadataIngestTargetBulkLock, library.ID, lockItemIDs, lockJobIDs)
	itemLockReadBulkSQL := `SELECT i.id, i.local_metadata, i.local_metadata_hash, i.local_metadata_path,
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
		FROM unnest($1::text[]) AS u(id)
		JOIN items i ON i.id = u.id
		JOIN item_metadata_state ms ON ms.item_id = i.id
		ORDER BY i.id ASC FOR UPDATE OF i, ms`
	lockBatch.Queue(itemLockReadBulkSQL, lockItemIDs)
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
	if rows, err := lockResults.Query(); err != nil {
		if lockErr == nil {
			lockErr = err
		}
	} else {
		matched := 0
		for rows.Next() {
			current, err := readMetadataIngestTarget(rows)
			if err != nil {
				if lockErr == nil {
					lockErr = err
				}
				break
			}
			idx, found := idxByItemID[current.id]
			if !found || !matchMetadataIngestTarget(items[idx].target, current, localIngestNFO) {
				if lockErr == nil {
					lockErr = errMetadataIngestChanged
				}
				break
			}
			matched++
		}
		if err := rows.Err(); err != nil && lockErr == nil {
			lockErr = err
		}
		rows.Close()
		if lockErr == nil && matched != len(lockOrder) {
			lockErr = errMetadataIngestChanged
		}
	}
	if rows, err := lockResults.Query(); err != nil {
		if lockErr == nil {
			lockErr = err
		}
	} else {
		locked := 0
		for rows.Next() {
			var itemID string
			var ex existingLocal
			var snap scanCatalogSnapshot
			if err := rows.Scan(
				&itemID, &ex.raw, &ex.hash, &ex.path, &ex.currentParentIdx, &ex.currentIdx, &ex.itemType,
				&ex.musicSource, &ex.onlineSource, &ex.rawOverrides, &ex.rawLocks, &ex.sortNameExplicit,
				&ex.hasRecoveryRows, &ex.hasAuxChildren, &ex.isAuxRole, &ex.hasExistingEntities,
				&snap.change.ItemID, &snap.change.LibraryID, &snap.change.ParentID,
				&snap.change.IsFolder, &snap.change.IsCollectionFolder, &snap.properties,
			); err != nil {
				if lockErr == nil {
					lockErr = err
				}
				break
			}
			idx, found := idxByItemID[itemID]
			if !found {
				if lockErr == nil {
					lockErr = errMetadataIngestChanged
				}
				break
			}
			snap.present = true
			ex.before = snap
			existing[idx] = ex
			locked++
		}
		if err := rows.Err(); err != nil && lockErr == nil {
			lockErr = err
		}
		rows.Close()
		if lockErr == nil && locked != len(lockOrder) {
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
	autoOrds := make([]int, 0, len(lockOrder))
	autoNames := make([]string, 0, len(lockOrder))
	autoSortNames := make([]string, 0, len(lockOrder))
	autoOverviews := make([]string, 0, len(lockOrder))
	autoTypes := make([]string, 0, len(lockOrder))
	autoIndices := make([]int, 0, len(lockOrder))
	autoParents := make([]int, 0, len(lockOrder))
	autoLocals := make([]*string, 0, len(lockOrder))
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
				autoOrds = append(autoOrds, len(works))
				autoNames = append(autoNames, item.name)
				autoSortNames = append(autoSortNames, item.sortName)
				autoOverviews = append(autoOverviews, item.overview)
				autoTypes = append(autoTypes, ex.itemType)
				autoIndices = append(autoIndices, w.effectiveIndex)
				autoParents = append(autoParents, w.effectiveParent)
				if len(localJSON) > 0 {
					s := string(localJSON)
					autoLocals = append(autoLocals, &s)
				} else {
					autoLocals = append(autoLocals, nil)
				}
			} else {
				// Fallback to single-item path when explicit/custom SortName requires applyAutomaticSorting.
				w.fastEligible = false
			}
		}
		works = append(works, w)
	}

	if len(autoOrds) > 0 {
		const autoBulkSQL = `WITH base AS (
			SELECT u.ord,
				catalog_metadata_automatic_values(u.name, u.sort_name, u.overview, u.item_type, u.eff_index, u.eff_parent, u.local_json) AS val
			FROM unnest($1::integer[], $2::text[], $3::text[], $4::text[], $5::text[], $6::integer[], $7::integer[], $8::jsonb[])
				AS u(ord, name, sort_name, overview, item_type, eff_index, eff_parent, local_json)
		)
		SELECT ord, jsonb_set(val, '{SortName}', to_jsonb(goby_generated_sort_name(val->>'Name', $9::text[], false)))
		FROM base
		ORDER BY ord`
		rows, err := tx.Query(ctx, autoBulkSQL, autoOrds, autoNames, autoSortNames, autoOverviews, autoTypes, autoIndices, autoParents, autoLocals, sortRemoveWords)
		if err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
		got := 0
		for rows.Next() {
			var ord int
			var autoVal []byte
			if err := rows.Scan(&ord, &autoVal); err != nil {
				rows.Close()
				return 0, 0, false, nil
			}
			works[ord].automatic = autoVal
			got++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
		rows.Close()
		if got != len(autoOrds) {
			return 0, 0, false, nil
		}
		for _, ord := range autoOrds {
			w := &works[ord]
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

	// Pipeline all fast-eligible writes (bulk item+metadata update, bulk entity
	// sync, bulk after-snapshot read, optional recovery rows, and bulk ingest row
	// retirement) in one single pgx.Batch round-trip.
	updIDs := make([]string, 0, len(works))
	updLocals := make([]*string, 0, len(works))
	updHashes := make([]string, 0, len(works))
	updPaths := make([]string, 0, len(works))
	updParents := make([]*int, 0, len(works))
	updNames := make([]string, 0, len(works))
	updSortNames := make([]string, 0, len(works))
	updOverviews := make([]string, 0, len(works))
	updIndices := make([]*int, 0, len(works))
	updAutos := make([]string, 0, len(works))
	updEffective := make([]string, 0, len(works))
	syncIDs := make([]string, 0, len(works))
	syncProjections := make([]string, 0, len(works))
	retireIDs := make([]string, 0, len(works))
	retireJobIDs := make([]string, 0, len(works))
	recoveryCount := 0
	workPosByItemID := make(map[string]int, len(works))

	for i := range works {
		w := &works[i]
		if !w.fastEligible {
			continue
		}
		item := &items[w.idx]
		workPosByItemID[item.target.id] = i
		if w.changed {
			updIDs = append(updIDs, item.target.id)
			if len(w.localJSON) > 0 {
				s := string(w.localJSON)
				updLocals = append(updLocals, &s)
			} else {
				updLocals = append(updLocals, nil)
			}
			updHashes = append(updHashes, item.local.hash)
			updPaths = append(updPaths, item.local.path)
			updParents = append(updParents, w.parentNumber)
			updNames = append(updNames, w.effective.Name)
			updSortNames = append(updSortNames, w.effective.SortName)
			updOverviews = append(updOverviews, w.effective.Overview)
			updIndices = append(updIndices, w.effective.IndexNumber)
			updAutos = append(updAutos, string(w.automatic))
			updEffective = append(updEffective, string(w.projection))
			if w.syncEntities {
				syncIDs = append(syncIDs, item.target.id)
				syncProjections = append(syncProjections, string(w.projection))
			}
		}
		if w.needsRecovery {
			recoveryCount++
		}
		retireIDs = append(retireIDs, item.target.id)
		retireJobIDs = append(retireJobIDs, item.target.jobID)
	}

	batchUpdated := 0
	needOnlineMetaEvent := false
	needOnlineImagesEvent := false
	enableOnlineImages := EffectiveLibraryOptions(library).EnableOnlineImages
	fastTargets := make([]metadataIngestTarget, 0, len(retireIDs))

	if len(retireIDs) > 0 {
		writeBatch := &pgx.Batch{}
		if len(updIDs) > 0 {
			writeBatch.Queue(mergedLocalNFOUpdateBulkSQL,
				updIDs, updLocals, updHashes, updPaths, updParents,
				updNames, updSortNames, updOverviews, updIndices, updAutos, updEffective)
		}
		if len(syncIDs) > 0 {
			writeBatch.Queue(`SELECT sync_catalog_item_entities(u.item_id, u.projection)
				FROM unnest($1::text[], $2::jsonb[]) AS u(item_id, projection)`,
				syncIDs, syncProjections)
		}
		if len(updIDs) > 0 {
			afterReadBulkSQL := "SELECT " + scanCatalogSnapshotColumns + `
				FROM items i LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
				WHERE i.id = ANY($1::text[])`
			writeBatch.Queue(afterReadBulkSQL, updIDs)
		}
		if recoveryCount > 0 {
			for i := range works {
				w := &works[i]
				if !w.fastEligible || !w.needsRecovery {
					continue
				}
				item := &items[w.idx]
				queueNFORecoveryObservation(writeBatch, row, item.target.id, item.target.jobID, item.source, w.recoveryData, item.local.hash)
			}
		}
		writeBatch.Queue(retireLocalMetadataImportBulkSQL, retireIDs, retireJobIDs, true)

		writeResults := tx.SendBatch(ctx, writeBatch)
		var writeErr error
		afterSnaps := make([]scanCatalogSnapshot, len(works))
		if len(updIDs) > 0 {
			if _, err := writeResults.Exec(); err != nil && writeErr == nil {
				writeErr = err
			}
		}
		if len(syncIDs) > 0 {
			if rows, err := writeResults.Query(); err != nil {
				if writeErr == nil {
					writeErr = err
				}
			} else {
				for rows.Next() {
				}
				if err := rows.Err(); err != nil && writeErr == nil {
					writeErr = err
				}
				rows.Close()
			}
		}
		if len(updIDs) > 0 {
			if rows, err := writeResults.Query(); err != nil {
				if writeErr == nil {
					writeErr = err
				}
			} else {
				gotSnaps := 0
				for rows.Next() {
					snap, err := scanCatalogSnapshotRow(rows)
					if err != nil {
						if writeErr == nil {
							writeErr = err
						}
						break
					}
					if pos, found := workPosByItemID[snap.change.ItemID]; found {
						afterSnaps[pos] = snap
						gotSnaps++
					}
				}
				if err := rows.Err(); err != nil && writeErr == nil {
					writeErr = err
				}
				rows.Close()
				if writeErr == nil && gotSnaps != len(updIDs) {
					writeErr = errMetadataIngestChanged
				}
			}
		}
		for r := 0; r < recoveryCount; r++ {
			if _, err := writeResults.Exec(); err != nil && writeErr == nil {
				writeErr = err
			}
			if _, err := writeResults.Exec(); err != nil && writeErr == nil {
				writeErr = err
			}
		}
		if rows, err := writeResults.Query(); err != nil {
			if writeErr == nil {
				writeErr = err
			}
		} else {
			retired := 0
			for rows.Next() {
				var itemID string
				var pending scanMetadataImport
				if err := rows.Scan(&itemID, &pending.nfo, &pending.images, &pending.online); err != nil {
					if writeErr == nil {
						writeErr = err
					}
					break
				}
				if !pending.nfo && pending.online && s.enrichOnlineMetadata {
					needOnlineMetaEvent = true
				}
				if !pending.nfo && !pending.images && enableOnlineImages {
					needOnlineImagesEvent = true
				}
				if pos, found := workPosByItemID[itemID]; found {
					fastTargets = append(fastTargets, items[works[pos].idx].target)
				}
				retired++
			}
			if err := rows.Err(); err != nil && writeErr == nil {
				writeErr = err
			}
			rows.Close()
			if writeErr == nil && retired != len(retireIDs) {
				writeErr = errMetadataIngestChanged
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
	// Pipeline bulk target lock + bulk item lock/before-snapshot + bulk existing
	// item_images fetch for all items in one pgx.Batch round-trip.
	lockItemIDs := make([]string, len(lockOrder))
	lockJobIDs := make([]string, len(lockOrder))
	posByItemID := make(map[string]int, len(lockOrder))
	for pos, idx := range lockOrder {
		t := items[idx].target
		lockItemIDs[pos] = t.id
		lockJobIDs[pos] = t.jobID
		posByItemID[t.id] = pos
	}
	lockBatch := &pgx.Batch{}
	lockBatch.Queue(metadataIngestTargetBulkLock, library.ID, lockItemIDs, lockJobIDs)
	lockItemsSQL := `SELECT i.id, i.library_id, COALESCE(i.parent_id, ''), i.is_folder,
		i.type = 'CollectionFolder', ` + directItemSQL("i") + `
		FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE i.id = ANY($1::text[]) AND i.library_id = $2 AND i.root_id = $3
		ORDER BY i.id ASC FOR UPDATE OF i`
	lockBatch.Queue(lockItemsSQL, lockItemIDs, library.ID, row.root.id)
	lockBatch.Queue(`SELECT im.item_id, im.root_id, im.image_type, im.image_index, im.relative_path, im.file_identity,
		im.source_hash, im.file_size, im.modified_at, im.width, im.height, im.mime_type
		FROM unnest($1::text[]) AS u(id)
		CROSS JOIN LATERAL (
			SELECT item_id, root_id, image_type, image_index, relative_path, file_identity,
				source_hash, file_size, modified_at, width, height, mime_type
			FROM item_images WHERE item_id = u.id
		) im`, lockItemIDs)

	type storedImageRow struct {
		rootID       string
		imageType    string
		imageIndex   int
		relativePath string
		fileIdentity string
		sourceHash   string
		fileSize     int64
		modifiedAt   time.Time
		width        int
		height       int
		mimeType     string
	}
	type artworkLockState struct {
		before      imageCatalogSnapshot
		isDirect    bool
		changed     bool
		hasExisting bool
		hasNew      bool
	}
	artStates := make([]artworkLockState, len(lockOrder))
	existingByPos := make([][]storedImageRow, len(lockOrder))
	lockResults := tx.SendBatch(ctx, lockBatch)
	var lockErr error
	if rows, err := lockResults.Query(); err != nil {
		lockErr = err
	} else {
		matched := 0
		for rows.Next() {
			current, err := readMetadataIngestTarget(rows)
			if err != nil {
				if lockErr == nil {
					lockErr = err
				}
				break
			}
			pos, found := posByItemID[current.id]
			if !found || !matchMetadataIngestTarget(items[lockOrder[pos]].target, current, localIngestArtwork) {
				if lockErr == nil {
					lockErr = errMetadataIngestChanged
				}
				break
			}
			matched++
		}
		if err := rows.Err(); err != nil && lockErr == nil {
			lockErr = err
		}
		rows.Close()
		if lockErr == nil && matched != len(lockOrder) {
			lockErr = errMetadataIngestChanged
		}
	}
	if rows, err := lockResults.Query(); err != nil {
		if lockErr == nil {
			lockErr = err
		}
	} else {
		locked := 0
		for rows.Next() {
			st := artworkLockState{before: imageCatalogSnapshot{owner: CatalogChange{Kind: CatalogUpdated}}}
			if err := rows.Scan(
				&st.before.owner.ItemID, &st.before.owner.LibraryID, &st.before.owner.ParentID,
				&st.before.owner.IsFolder, &st.before.owner.IsCollectionFolder, &st.isDirect,
			); err != nil {
				if lockErr == nil {
					lockErr = err
				}
				break
			}
			pos, found := posByItemID[st.before.owner.ItemID]
			if !found {
				if lockErr == nil {
					lockErr = errMetadataIngestChanged
				}
				break
			}
			artStates[pos] = st
			locked++
		}
		if err := rows.Err(); err != nil && lockErr == nil {
			lockErr = err
		}
		rows.Close()
		if lockErr == nil && locked != len(lockOrder) {
			lockErr = errMetadataIngestChanged
		}
	}
	if rows, err := lockResults.Query(); err != nil {
		if lockErr == nil {
			lockErr = err
		}
	} else {
		for rows.Next() {
			var itemID string
			var r storedImageRow
			if err := rows.Scan(
				&itemID, &r.rootID, &r.imageType, &r.imageIndex, &r.relativePath, &r.fileIdentity,
				&r.sourceHash, &r.fileSize, &r.modifiedAt, &r.width, &r.height, &r.mimeType,
			); err != nil {
				if lockErr == nil {
					lockErr = err
				}
				break
			}
			if pos, found := posByItemID[itemID]; found {
				existingByPos[pos] = append(existingByPos[pos], r)
			}
		}
		if err := rows.Err(); err != nil && lockErr == nil {
			lockErr = err
		}
		rows.Close()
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

	// Compare stored item_images against each item's candidate replacement in memory.
	type imageKey struct {
		imageType  string
		imageIndex int
	}
	delItemIDs := make([]string, 0)
	delTypes := make([]string, 0)
	delCounts := make([]int, 0)
	insItemIDs := make([]string, 0, len(lockOrder))
	insTypes := make([]string, 0, len(lockOrder))
	insIndexes := make([]int, 0, len(lockOrder))
	insPaths := make([]string, 0, len(lockOrder))
	insIdentities := make([]string, 0, len(lockOrder))
	insHashes := make([]string, 0, len(lockOrder))
	insSizes := make([]int64, 0, len(lockOrder))
	insModified := make([]time.Time, 0, len(lockOrder))
	insWidths := make([]int, 0, len(lockOrder))
	insHeights := make([]int, 0, len(lockOrder))
	insMimes := make([]string, 0, len(lockOrder))
	changedIDs := make([]string, 0, len(lockOrder))
	existingChangedIDs := make([]string, 0)

	for pos, idx := range lockOrder {
		item := &items[idx]
		stored := existingByPos[pos]
		st := &artStates[pos]
		st.hasExisting = len(stored) > 0
		rep := item.replacement
		st.hasNew = len(rep.types) > 0
		changed := len(stored) != len(rep.types)
		if !changed && len(stored) > 0 {
			byKey := make(map[imageKey]storedImageRow, len(stored))
			for _, r := range stored {
				byKey[imageKey{r.imageType, r.imageIndex}] = r
			}
			for j := range rep.types {
				r, ok := byKey[imageKey{rep.types[j], rep.indexes[j]}]
				if !ok || r.rootID != row.root.id || r.relativePath != rep.paths[j] ||
					r.fileIdentity != rep.identities[j] || r.sourceHash != rep.hashes[j] ||
					r.fileSize != rep.sizes[j] ||
					!r.modifiedAt.UTC().Truncate(time.Microsecond).Equal(rep.modified[j].UTC().Truncate(time.Microsecond)) ||
					r.width != rep.widths[j] || r.height != rep.heights[j] || r.mimeType != rep.mimes[j] {
					changed = true
					break
				}
			}
		}
		st.changed = changed
		if changed {
			changedIDs = append(changedIDs, item.target.id)
			if st.hasExisting {
				existingChangedIDs = append(existingChangedIDs, item.target.id)
				for tIdx, imgType := range item.replaceTypes {
					delItemIDs = append(delItemIDs, item.target.id)
					delTypes = append(delTypes, imgType)
					delCounts = append(delCounts, item.replaceCounts[tIdx])
				}
			}
			for j := range rep.types {
				insItemIDs = append(insItemIDs, item.target.id)
				insTypes = append(insTypes, rep.types[j])
				insIndexes = append(insIndexes, rep.indexes[j])
				insPaths = append(insPaths, rep.paths[j])
				insIdentities = append(insIdentities, rep.identities[j])
				insHashes = append(insHashes, rep.hashes[j])
				insSizes = append(insSizes, rep.sizes[j])
				insModified = append(insModified, rep.modified[j])
				insWidths = append(insWidths, rep.widths[j])
				insHeights = append(insHeights, rep.heights[j])
				insMimes = append(insMimes, rep.mimes[j])
			}
		}
	}

	// Only items that already had stored images need SQL before/after property
	// snapshot comparison; cold-scan items with 0 prior rows are guaranteed to
	// transition from "[]" to non-empty when visible and updated.
	snapshotBulkSQL := `SELECT i.id, i.library_id, COALESCE(i.parent_id, ''), i.is_folder,
		i.type = 'CollectionFolder', ` + imageCatalogSnapshotProjection + `
		FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE i.id = ANY($1::text[]) AND i.library_id = $2 AND i.root_id = $3`
	if len(existingChangedIDs) > 0 {
		beforeRows, err := tx.Query(ctx, snapshotBulkSQL, existingChangedIDs, library.ID, row.root.id)
		if err != nil {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
		gotBefore := 0
		for beforeRows.Next() {
			var snap imageCatalogSnapshot
			if err := beforeRows.Scan(
				&snap.owner.ItemID, &snap.owner.LibraryID, &snap.owner.ParentID,
				&snap.owner.IsFolder, &snap.owner.IsCollectionFolder, &snap.properties,
			); err != nil {
				beforeRows.Close()
				return 0, 0, false, nil
			}
			if pos, found := posByItemID[snap.owner.ItemID]; found {
				artStates[pos].before.properties = snap.properties
				gotBefore++
			}
		}
		rowsErr := beforeRows.Err()
		beforeRows.Close()
		if rowsErr != nil || gotBefore != len(existingChangedIDs) {
			if ctx.Err() != nil {
				return 0, 0, false, ctx.Err()
			}
			return 0, 0, false, nil
		}
	}

	// Pipeline bulk item_images deletes, bulk upserts, bulk after-snapshots, and
	// bulk ingest row retirements in one single pgx.Batch round-trip.
	const deleteItemImagesBulkSQL = `DELETE FROM item_images im
		USING unnest($1::text[], $2::text[], $3::integer[]) AS r(item_id, image_type, image_count)
		WHERE im.item_id = r.item_id AND im.image_type = r.image_type
		AND im.image_index >= r.image_count
		RETURNING im.item_id`
	const upsertItemImagesBulkSQL = `INSERT INTO item_images
		(item_id, root_id, image_type, image_index, relative_path, file_identity, source_hash,
		 file_size, modified_at, width, height, mime_type)
		SELECT r.item_id, $1, r.image_type, r.image_index, r.relative_path,
		 r.file_identity, r.source_hash, r.file_size, r.modified_at,
		 r.width, r.height, r.mime_type
		FROM unnest($2::text[], $3::text[], $4::integer[], $5::text[], $6::text[], $7::text[],
		 $8::bigint[], $9::timestamptz[], $10::integer[], $11::integer[], $12::text[])
		AS r(item_id, image_type, image_index, relative_path, file_identity, source_hash,
		 file_size, modified_at, width, height, mime_type)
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
		 EXCLUDED.width, EXCLUDED.height, EXCLUDED.mime_type)
		RETURNING item_id`
	writeBatch := &pgx.Batch{}
	if len(delItemIDs) > 0 {
		writeBatch.Queue(deleteItemImagesBulkSQL, delItemIDs, delTypes, delCounts)
	}
	if len(insItemIDs) > 0 {
		writeBatch.Queue(upsertItemImagesBulkSQL, row.root.id,
			insItemIDs, insTypes, insIndexes, insPaths, insIdentities, insHashes,
			insSizes, insModified, insWidths, insHeights, insMimes)
	}
	if len(existingChangedIDs) > 0 {
		writeBatch.Queue(snapshotBulkSQL, existingChangedIDs, library.ID, row.root.id)
	}
	writeBatch.Queue(retireLocalMetadataImportBulkSQL, lockItemIDs, lockJobIDs, false)

	writeResults := tx.SendBatch(ctx, writeBatch)
	var writeErr error
	changedRowItems := make(map[string]bool, len(changedIDs))
	catalogChanges := make([]CatalogChange, 0, len(changedIDs))
	needOnlineImagesEvent := false
	enableOnlineImages := EffectiveLibraryOptions(library).EnableOnlineImages

	if len(delItemIDs) > 0 {
		if rows, err := writeResults.Query(); err != nil {
			writeErr = err
		} else {
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					if writeErr == nil {
						writeErr = err
					}
					break
				}
				changedRowItems[id] = true
			}
			if err := rows.Err(); err != nil && writeErr == nil {
				writeErr = err
			}
			rows.Close()
		}
	}
	if len(insItemIDs) > 0 {
		if rows, err := writeResults.Query(); err != nil {
			if writeErr == nil {
				writeErr = err
			}
		} else {
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					if writeErr == nil {
						writeErr = err
					}
					break
				}
				changedRowItems[id] = true
			}
			if err := rows.Err(); err != nil && writeErr == nil {
				writeErr = err
			}
			rows.Close()
		}
	}
	for pos := range artStates {
		st := &artStates[pos]
		if st.changed && !st.hasExisting && st.isDirect && st.hasNew && changedRowItems[st.before.owner.ItemID] {
			catalogChanges = append(catalogChanges, st.before.owner)
		}
	}
	if len(existingChangedIDs) > 0 {
		if rows, err := writeResults.Query(); err != nil {
			if writeErr == nil {
				writeErr = err
			}
		} else {
			gotAfter := 0
			for rows.Next() {
				after := imageCatalogSnapshot{owner: CatalogChange{Kind: CatalogUpdated}}
				if err := rows.Scan(
					&after.owner.ItemID, &after.owner.LibraryID, &after.owner.ParentID,
					&after.owner.IsFolder, &after.owner.IsCollectionFolder, &after.properties,
				); err != nil {
					if writeErr == nil {
						writeErr = err
					}
					break
				}
				if pos, found := posByItemID[after.owner.ItemID]; found {
					gotAfter++
					if changedRowItems[after.owner.ItemID] && artStates[pos].before.properties != after.properties {
						catalogChanges = append(catalogChanges, after.owner)
					}
				}
			}
			if err := rows.Err(); err != nil && writeErr == nil {
				writeErr = err
			}
			rows.Close()
			if writeErr == nil && gotAfter != len(existingChangedIDs) {
				writeErr = errMetadataIngestChanged
			}
		}
	}
	if rows, err := writeResults.Query(); err != nil {
		if writeErr == nil {
			writeErr = err
		}
	} else {
		retired := 0
		for rows.Next() {
			var itemID string
			var pending scanMetadataImport
			if err := rows.Scan(&itemID, &pending.nfo, &pending.images, &pending.online); err != nil {
				if writeErr == nil {
					writeErr = err
				}
				break
			}
			if !pending.nfo && !pending.images && enableOnlineImages {
				needOnlineImagesEvent = true
			}
			retired++
		}
		if err := rows.Err(); err != nil && writeErr == nil {
			writeErr = err
		}
		rows.Close()
		if writeErr == nil && retired != len(lockOrder) {
			writeErr = errMetadataIngestChanged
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
