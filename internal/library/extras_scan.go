package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
)

type extraCandidate struct {
	relative string
	kind     string
}

type extraDirectoryScan struct {
	relative   string
	candidates []extraCandidate
	failed     bool
	overflow   bool
}

type extraScan struct {
	markers map[string]bool
	groups  map[string]*extraDirectoryScan
}

func (state *scanState) startExtraScan() error {
	state.extras = &extraScan{markers: make(map[string]bool), groups: make(map[string]*extraDirectoryScan)}
	rows, err := state.store.pool.Query(state.task.ctx, `SELECT relative_path,is_directory FROM extra_reserved_paths WHERE root_id=$1
		UNION ALL SELECT i.relative_path,i.is_folder FROM items i JOIN item_extra_resources r ON r.resource_item_id=i.id WHERE i.root_id=$1`, state.root.id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var relative string
		var directory bool
		if err := rows.Scan(&relative, &directory); err != nil {
			return err
		}
		if _, err := classifyExtraPath(relative, 0); err != nil {
			return fmt.Errorf("%w: a retained extra path is invalid", ErrUnavailable)
		}
		state.extras.markers[relative] = state.extras.markers[relative] || directory
	}
	return rows.Err()
}

func (state *scanState) extraPathReserved(relative string) bool {
	if state.extras == nil {
		return false
	}
	if _, exists := state.extras.markers[relative]; exists {
		return true
	}
	for index := strings.LastIndexByte(relative, '/'); index >= 0; index = strings.LastIndexByte(relative, '/') {
		relative = relative[:index]
		if state.extras.markers[relative] {
			return true
		}
	}
	return false
}

func (state *scanState) extraGroup(relative string) *extraDirectoryScan {
	relative = filepath.ToSlash(filepath.Clean(relative))
	group := state.extras.groups[relative]
	if group == nil {
		group = &extraDirectoryScan{relative: relative}
		state.extras.groups[relative] = group
	}
	return group
}

// Filter extras before the theme classifier and ordinary folder/movie walk.
// A directory marker protects nested and nonvideo contents without indexing
// them. Retained markers remain effective after collection-type changes.
func (state *scanState) classifyExtraDirectory(relative string, entries []os.DirEntry, info os.FileInfo) ([]os.DirEntry, error) {
	if state.extras == nil {
		return entries, nil
	}
	if state.library.CollectionType != "movies" && len(state.extras.markers) == 0 {
		return entries, nil
	}
	// Pre-screen in memory so ordinary directories with no extra or retained
	// paths avoid acquiring primaryio.Background and re-statting the directory.
	needsInspection := false
	for _, entry := range entries {
		name := filepath.ToSlash(filepath.Join(relative, entry.Name()))
		if state.extraPathReserved(name) {
			needsInspection = true
			break
		}
		if state.library.CollectionType == "movies" {
			classification, err := classifyExtraPath(name, entry.Type())
			if err != nil {
				shape, _ := classifyExtraPath(name, os.ModeDir)
				if shape.Reserved {
					needsInspection = true
					break
				}
				continue
			}
			if classification.Reserved {
				needsInspection = true
				break
			}
		}
	}
	if !needsInspection {
		return entries, nil
	}
	ordinary := make([]os.DirEntry, 0, len(entries))
	markers := make(map[string]bool)
	directories := []string{}
	err := state.runPrimaryScanMetadata(state.task.ctx, func(context.Context) error {
		for _, entry := range entries {
			name := filepath.ToSlash(filepath.Join(relative, entry.Name()))
			classification := extraPathClassification{}
			var err error
			if state.library.CollectionType == "movies" {
				classification, err = classifyExtraPath(name, entry.Type())
			}
			retained := state.extraPathReserved(name)
			if err != nil {
				shape, _ := classifyExtraPath(name, os.ModeDir)
				if retained || shape.Reserved {
					state.warnings++
					state.extraGroup(relative).failed = true
					continue
				}
				ordinary = append(ordinary, entry)
				continue
			}
			if !retained && !classification.Reserved {
				ordinary = append(ordinary, entry)
				continue
			}
			observed, observeErr := state.opened.Lstat(filepath.FromSlash(name))
			if observeErr != nil || (!observed.Mode().IsRegular() && !observed.IsDir()) || observed.IsDir() != entry.IsDir() {
				state.warnings++
				state.extraGroup(relative).failed = true
				continue
			}
			// Existing theme reservations retain their role. Reserving the outer
			// extra boundary may hide an old owner, but does not convert its items.
			markers[name] = entry.IsDir()
			if entry.IsDir() && classification.Reserved && classification.OwnerDirectory == filepath.ToSlash(relative) {
				directories = append(directories, name)
			}
		}
		after, err := state.opened.Lstat(relative)
		if err != nil || !themeSnapshotEqual(info, after) {
			return fmt.Errorf("%w: extra classification directory changed during enumeration", ErrUnavailable)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := state.persistAuxiliaryMarkers(markers, true); err != nil {
		return nil, err
	}
	for _, directory := range directories {
		group := state.extraGroup(relative)
		if err := state.enumerateExtraDirectory(group, directory); err != nil {
			if !auxiliaryInputWarning(err) {
				return nil, err
			}
			state.warnings++
			group.failed = true
		}
	}
	return ordinary, nil
}

func (state *scanState) enumerateExtraDirectory(group *extraDirectoryScan, relative string) error {
	return state.store.observeScanAuxiliaryRoot(state.task, state.root, func(ctx context.Context, root *os.Root) error {
		return state.enumerateExtraDirectoryObserved(ctx, root, group, relative)
	})
}

func (state *scanState) enumerateExtraDirectoryObserved(ctx context.Context, root *os.Root, group *extraDirectoryScan, relative string) (resultErr error) {
	parent, err := openRegisteredRoot(root, filepath.Dir(relative))
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, closeAuxiliaryRoot(parent)) }()
	directory, err := openScanFile(parent, filepath.Base(relative))
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, scanReadFailure(directory.Close())) }()
	before, err := directory.Stat()
	if err != nil || !before.IsDir() {
		return fmt.Errorf("extra directory is unavailable")
	}
	entries, err := readScanDirectoryEntries(ctx, directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := filepath.ToSlash(filepath.Join(relative, entry.Name()))
		classification, err := classifyExtraPath(name, entry.Type())
		if err != nil {
			return err
		}
		if classification.Kind == "" {
			continue
		}
		if len(group.candidates) >= MaxExtraResourcesPerOwner {
			group.overflow = true
			continue
		}
		group.candidates = append(group.candidates, extraCandidate{relative: name, kind: classification.Kind})
	}
	after, err := directory.Stat()
	current, currentErr := parent.Lstat(filepath.Base(relative))
	if err != nil || currentErr != nil || !themeSnapshotEqual(before, after) || !themeSnapshotEqual(before, current) {
		return fmt.Errorf("extra directory changed during enumeration")
	}
	state.themes.recordDirectory(relative, before)
	return nil
}

// Invalid children of precisely the changed owners become inactive in the
// same transaction. No inactive history, identity, metadata, or UserData moves.
func deactivateInvalidExtraChildren(ctx context.Context, tx pgx.Tx, ownerIDs []string) error {
	if len(ownerIDs) == 0 {
		return nil
	}
	var locked []string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(id),'{}'::text[]) FROM (
		SELECT resource.id FROM items resource JOIN item_extra_resources relationship ON relationship.resource_item_id=resource.id
		WHERE relationship.active AND relationship.owner_item_id=ANY($1::text[])
		ORDER BY resource.id FOR UPDATE OF resource) locked`, ownerIDs).Scan(&locked); err != nil {
		return err
	}
	if len(locked) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE item_extra_resources relationship SET active=false
		WHERE relationship.active AND relationship.owner_item_id=ANY($1::text[])
		AND NOT EXISTS(SELECT 1 FROM items resource WHERE resource.id=relationship.resource_item_id AND `+
		database.ExtraResourceItemSQL("resource", true)+`)`, ownerIDs)
	return err
}

func readExtraActiveResources(ctx context.Context, source themeRowQuerier, ownerID string) ([]themeActiveResource, error) {
	var raw []byte
	if err := source.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(jsonb_build_object('id',id,'root',root_id,
		'path',relative_path,'kind',kind) ORDER BY id),'[]'::jsonb) FROM (
		SELECT i.id,i.root_id,i.relative_path,r.kind FROM item_extra_resources r JOIN items i ON i.id=r.resource_item_id
		WHERE r.owner_item_id=$1 AND r.active AND `+database.CatalogPathVisibleSQL("i")+`
		ORDER BY i.id LIMIT $2) active`, ownerID, MaxExtraResourcesPerOwner+1).Scan(&raw); err != nil {
		return nil, err
	}
	var resources []themeActiveResource
	if err := json.Unmarshal(raw, &resources); err != nil {
		return nil, err
	}
	if len(resources) > MaxExtraResourcesPerOwner {
		return nil, fmt.Errorf("%w: existing extra owner population exceeds its bound", ErrInvalidInput)
	}
	return resources, nil
}

type extraPublicationTransactionFailure struct{ err error }

func (failure *extraPublicationTransactionFailure) Error() string { return failure.err.Error() }
func (failure *extraPublicationTransactionFailure) Unwrap() error { return failure.err }

func extraTransactionFailure(err error) error {
	return &extraPublicationTransactionFailure{err: err}
}

func (state *scanState) publishExtraOwner(ownerID string, files []*preparedThemeFile, kinds map[string]string) error {
	for {
		committed := false
		err := state.publishExtraOwnerAttempt(ownerID, files, kinds, &committed)
		if committed && err != nil {
			return extraTransactionFailure(err)
		}
		if committed || !sidecarAdmissionRetryable(err) {
			return err
		}
		if err := waitAuxiliaryPublicationAdmission(map[string]*scanState{state.root.id: state}, err); err != nil {
			return err
		}
	}
}

func (state *scanState) publishExtraOwnerAttempt(ownerID string, files []*preparedThemeFile, kinds map[string]string, committed *bool) (resultErr error) {
	ownerDir := ""
	if len(files) > 0 {
		if classification, err := classifyExtraPath(files[0].candidate.relative, 0); err == nil && classification.Kind != "" {
			ownerDir = classification.OwnerDirectory
		}
	}
	if ownerDir != "" {
		if err := state.verifyThemeDirectories(ownerDir, false); err != nil {
			return fmt.Errorf("%w: extra source directories changed before publication: %w", ErrUnavailable, err)
		}
	} else {
		if err := state.verifyThemeDirectories(".", true); err != nil {
			return fmt.Errorf("%w: extra source directories changed before publication: %w", ErrUnavailable, err)
		}
	}
	if err := verifyPreparedThemeFiles(files); err != nil {
		return fmt.Errorf("%w: extra sources changed before publication: %w", ErrUnavailable, err)
	}
	active, err := readExtraActiveResources(state.task.ctx, state.store.pool, ownerID)
	if err != nil {
		return err
	}
	expected := make([]string, 0, len(files))
	incoming := make(map[string]bool)
	for _, file := range files {
		if file.owner.id != ownerID || file.state != state || file.role != scannedRoleExtra || kinds[file.id] == "" || incoming[file.id] {
			return fmt.Errorf("%w: extra publication mixes identities, roles, or owners", ErrInvalidInput)
		}
		expected = append(expected, file.id)
		incoming[file.id] = true
	}
	if len(expected) > MaxExtraResourcesPerOwner {
		return fmt.Errorf("%w: extra owner candidate count exceeds its bound", ErrInvalidInput)
	}
	retire := []string{}
	for _, resource := range active {
		if incoming[resource.ID] {
			continue
		}
		classification, err := classifyExtraPath(resource.Relative, 0)
		if err != nil || classification.Kind == "" || classification.Kind != resource.Kind || resource.RootID != state.root.id {
			return fmt.Errorf("%w: an unobserved extra is outside the accepted root or layouts", ErrUnavailable)
		}
		absent, err := state.store.scanAuxiliaryPathAbsent(state.task, state.root, resource.Relative)
		if err != nil && !auxiliaryInputWarning(err) {
			return err
		}
		if err != nil || !absent {
			return fmt.Errorf("%w: an unobserved extra is present or its absence is uncertain", ErrUnavailable)
		}
		retire = append(retire, resource.ID)
	}
	// When no unobserved extras are retiring, validate only the movie's own
	// directory and extra subdirectories instead of re-statting the entire root.
	var completedRoots map[string]bool
	if len(retire) > 0 || ownerDir == "" {
		completedRoots = map[string]bool{state.root.id: true}
	}
	// The witness owns independent descriptors so a bounded final observation
	// can outlive a timed-out transaction without using the caller's scan files.
	witness, err := state.store.prepareAuxiliaryPublicationWitness(state.task, state.library, files,
		completedRoots, map[string]*scanState{state.root.id: state},
		themePublicationPlan{active: active, retire: retire})
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, witness.Close()) }()
	tx, err := state.store.beginOwnedTx(state.task.ctx)
	if err != nil {
		return extraTransactionFailure(err)
	}
	defer func() {
		if !*committed {
			resultErr = errors.Join(resultErr, rollbackSidecarTransaction(tx, resultErr))
		}
	}()
	relation, err := lockScanPublicationProgress(scanProbeAuthorityTx{ctx: state.task.ctx, tx: tx}, state.task)
	if err != nil {
		return extraTransactionFailure(err)
	}
	if relation.job.LibraryID != state.library.ID {
		return taskScanAssociationError()
	}
	if err := witness.checkOperationRoots(state.task.ctx, tx); err != nil {
		return extraTransactionFailure(err)
	}
	var locked []string
	if err := tx.QueryRow(state.task.ctx, `SELECT COALESCE(array_agg(id),'{}'::text[]) FROM (
		SELECT i.id FROM items i WHERE i.id=$1 OR i.id=ANY($2::text[]) OR i.id IN
		(SELECT resource_item_id FROM item_extra_resources WHERE owner_item_id=$1 AND active)
		ORDER BY i.id FOR UPDATE OF i) locked`, ownerID, expected).Scan(&locked); err != nil {
		return extraTransactionFailure(err)
	}
	var validOwner bool
	if err := tx.QueryRow(state.task.ctx, `SELECT EXISTS(SELECT 1 FROM items owner WHERE owner.id=$1 AND owner.library_id=$2
		AND owner.root_id=$3 AND owner.type='Movie' AND NOT owner.is_folder AND `+ordinaryItemSQL("owner")+`)`,
		ownerID, state.library.ID, state.root.id).Scan(&validOwner); err != nil {
		return extraTransactionFailure(err)
	}
	if !validOwner {
		return fmt.Errorf("%w: the extra Movie owner changed before publication", ErrUnavailable)
	}
	activeNow, err := readExtraActiveResources(state.task.ctx, tx, ownerID)
	if err != nil {
		return extraTransactionFailure(err)
	}
	if !reflect.DeepEqual(active, activeNow) {
		return fmt.Errorf("%w: the extra population changed after source verification", ErrUnavailable)
	}
	var invalidBefore int
	if err := tx.QueryRow(state.task.ctx, `SELECT count(*) FROM item_extra_resources r JOIN items i ON i.id=r.resource_item_id
		WHERE r.owner_item_id=$1 AND r.active AND `+database.CatalogPathVisibleSQL("i")+` AND NOT `+database.ExtraResourceItemSQL("i", true), ownerID).Scan(&invalidBefore); err != nil {
		return extraTransactionFailure(err)
	}
	if invalidBefore != 0 {
		return fmt.Errorf("%w: the existing active extra population has an invalid shape", ErrUnavailable)
	}
	beforeAuxiliary, err := readAuxiliaryCatalogSnapshot(state.task.ctx, tx, append([]string{ownerID}, expected...))
	if err != nil {
		return extraTransactionFailure(err)
	}
	if len(retire) != 0 {
		tag, err := tx.Exec(state.task.ctx, `UPDATE item_extra_resources SET active=false
			WHERE owner_item_id=$1 AND active AND resource_item_id=ANY($2::text[])`, ownerID, retire)
		if err != nil {
			return extraTransactionFailure(err)
		}
		if tag.RowsAffected() != int64(len(retire)) {
			return fmt.Errorf("%w: the proved missing extra population changed", ErrUnavailable)
		}
	}
	roleChanged := make(map[string]bool)
	for _, file := range files {
		if err := persistThemeFile(state.task.ctx, tx, file); err != nil {
			return extraTransactionFailure(err)
		}
		tag, err := tx.Exec(state.task.ctx, `INSERT INTO item_extra_resources(resource_item_id,owner_item_id,kind,active)
			VALUES($1,$2,$3,true) ON CONFLICT(resource_item_id) DO UPDATE
			SET owner_item_id=EXCLUDED.owner_item_id,kind=EXCLUDED.kind,active=true
			WHERE item_extra_resources.owner_item_id<>EXCLUDED.owner_item_id OR item_extra_resources.kind<>EXCLUDED.kind OR NOT item_extra_resources.active`,
			file.id, ownerID, kinds[file.id])
		if err != nil {
			return extraTransactionFailure(err)
		}
		roleChanged[file.id] = tag.RowsAffected() != 0
	}
	if err := deactivateInvalidThemeChildren(state.task.ctx, tx, expected); err != nil {
		return extraTransactionFailure(err)
	}
	var count, invalid int
	if err := tx.QueryRow(state.task.ctx, `SELECT count(*),count(*) FILTER(WHERE NOT `+database.ExtraResourceItemSQL("i", true)+`)
		FROM item_extra_resources r JOIN items i ON i.id=r.resource_item_id
		WHERE r.owner_item_id=$1 AND r.active AND `+database.CatalogPathVisibleSQL("i"), ownerID).Scan(&count, &invalid); err != nil {
		return extraTransactionFailure(err)
	}
	if count != len(expected) || invalid != 0 {
		return fmt.Errorf("%w: atomic extra publication did not preserve its complete valid shape", ErrUnavailable)
	}
	var forcedIDs []string
	if state.task.job.ForceProbe {
		for _, file := range files {
			forcedIDs = append(forcedIDs, file.id)
		}
	}
	if err := beforeAuxiliary.record(state.task.ctx, tx, forcedIDs); err != nil {
		return extraTransactionFailure(err)
	}
	candidate := state.task.job
	for _, file := range files {
		if file.input.stored.id == "" {
			candidate.Added++
		} else if file.changed || roleChanged[file.id] {
			candidate.Updated++
		}
	}
	published, err := writeScanPublicationProgress(scanProbeAuthorityTx{ctx: state.task.ctx, tx: tx}, relation, candidate)
	if err != nil {
		return extraTransactionFailure(err)
	}
	if err := runStorageObservation(state.task.ctx, []*storageObservationLifetime{&witness.observation}, witness.validate); err != nil {
		if state.task.ctx.Err() != nil {
			return state.task.ctx.Err()
		}
		return fmt.Errorf("%w: extra publication could not verify its final sources: %w", ErrUnavailable, err)
	}
	if err := state.task.ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(state.task.ctx); err != nil {
		return extraTransactionFailure(err)
	}
	*committed = true
	state.task.job.Scanned, state.task.job.Added, state.task.job.Updated = published.Scanned, published.Added, published.Updated
	state.task.recordSavedProgress(published, time.Now())
	for _, file := range files {
		if file.input.stored.itemType == "Audio" {
			state.queueMusicParent(file.input.stored.parentID)
		}
	}
	if state.task.job.TaskChildID != "" {
		return state.store.checkCachedTaskScanProgress(state.task)
	}
	return state.store.maybePersistProgress(state.task)
}

// Each Movie belongs to exactly one registered root, so its complete extra
// population can be decided after that root walk. No cross-root partial owner
// set is published. A failed primary/probe, ambiguous owner, overflow, changed
// directory, or unknown present historical source retains its accepted set.
func (state *scanState) finishExtraScan() error {
	if state.extras == nil || state.library.CollectionType != "movies" || state.warnings != 0 || state.themes == nil || !state.themes.walkComplete {
		return nil
	}
	if err := state.verifyThemeDirectories(".", true); err != nil {
		if !auxiliaryInputWarning(err) {
			return err
		}
		state.warnings++
		return nil
	}
	groups := make(map[string]*extraDirectoryScan)
	for _, group := range state.extras.groups {
		if group.failed || group.overflow || state.themeGroup(group.relative).failed {
			state.warnings++
			return nil
		}
		if len(group.candidates) == 0 {
			continue
		}
		movies := state.themes.movies[group.relative]
		if len(movies) != 1 {
			state.warnings++
			return nil
		}
		for ownerID := range movies {
			if groups[ownerID] != nil {
				state.warnings++
				return nil
			}
			groups[ownerID] = group
		}
	}
	rows, err := state.store.pool.Query(state.task.ctx, `SELECT DISTINCT r.owner_item_id FROM item_extra_resources r
		JOIN items i ON i.id=r.resource_item_id JOIN items owner ON owner.id=r.owner_item_id
		WHERE i.root_id=$1 AND r.active AND `+database.CatalogPathVisibleSQL("i")+` AND `+database.CatalogPathVisibleSQL("owner"), state.root.id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if groups[id] == nil {
			groups[id] = &extraDirectoryScan{}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	owners := make([]string, 0, len(groups))
	for ownerID := range groups {
		owners = append(owners, ownerID)
	}
	sort.Strings(owners)
	for _, ownerID := range owners {
		group := groups[ownerID]
		preparedGroup := &themeDirectoryScan{relative: group.relative, owner: themeDirectoryOwner{id: ownerID, itemType: "Movie"}}
		pathKinds := make(map[string]string)
		for _, candidate := range group.candidates {
			preparedGroup.candidates = append(preparedGroup.candidates, themeCandidate{relative: candidate.relative, kind: themePathKindVideo})
			pathKinds[candidate.relative] = candidate.kind
		}
		files, err := state.prepareAuxiliaryFiles(preparedGroup, scannedRoleExtra)
		if err != nil {
			return err
		}
		if files == nil {
			return nil
		}
		kinds := make(map[string]string)
		for _, file := range files {
			kinds[file.id] = pathKinds[file.candidate.relative]
		}
		err = errors.Join(state.publishExtraOwner(ownerID, files, kinds), closeThemeFiles(files))
		var transactionFailure *extraPublicationTransactionFailure
		var readFailure *primaryScanReadFailure
		if errors.As(err, &transactionFailure) || errors.As(err, &readFailure) ||
			errors.Is(err, errSidecarRollbackUnknown) || errors.Is(err, errSidecarRetirementUnknown) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalidInput) {
			state.warnings++
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}
