package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/primaryio"
	"github.com/moooyo/goby/internal/systemevents"
)

const TaskVideoSeekIngestKey = "media.index_video_seek"

// WithDeferredVideoSeek enables the private, background seek evidence cache.
func WithDeferredVideoSeek() Option {
	return func(settings *storeOptions) error {
		settings.deferVideoSeek = true
		return nil
	}
}

func (state *scanState) defersVideoSeek(itemType string, info *media.Info) bool {
	return state.store.deferVideoSeek && !state.task.job.ForceProbe && scanIngestVideoLibrary(state.library) &&
		(itemType == "Movie" || itemType == "Episode") && info != nil && len(info.VideoSeekIndexes) == 0 &&
		media.ProgressiveSeekIngestStream(*info) != nil
}

const sameVideoSeekRevisionSQL = `(video_seek_ingest.source_revision,video_seek_ingest.index_version)=(EXCLUDED.source_revision,EXCLUDED.index_version)`

func (state *scanState) queueVideoSeekIngest(tx pgx.Tx, itemID string) error {
	// Never discard ready evidence or a retry deadline when a scan reaccepts
	// exactly the same media. An incomplete scan cannot claim a pending row.
	_, err := tx.Exec(state.task.ctx, `INSERT INTO video_seek_ingest(item_id,scan_job_id,source_revision,index_version)
		SELECT i.id,$2,`+MediaOperationSourceRevisionSQL+`,$3 FROM items i WHERE i.id=$1
		ON CONFLICT(item_id) DO UPDATE SET scan_job_id=EXCLUDED.scan_job_id,source_revision=EXCLUDED.source_revision,
		index_version=EXCLUDED.index_version,indexes=NULL,
		retry_at=CASE WHEN `+sameVideoSeekRevisionSQL+`
			THEN video_seek_ingest.retry_at ELSE '-infinity' END,
		queued_at=CASE WHEN `+sameVideoSeekRevisionSQL+`
			THEN video_seek_ingest.queued_at ELSE EXCLUDED.queued_at END,
		first_completed_at=CASE WHEN `+sameVideoSeekRevisionSQL+`
			THEN COALESCE(video_seek_ingest.first_completed_at,
				(SELECT finished_at FROM scan_jobs WHERE id=video_seek_ingest.scan_job_id AND status='Completed')) END
		WHERE video_seek_ingest.indexes IS NULL OR (video_seek_ingest.source_revision,video_seek_ingest.index_version)
			IS DISTINCT FROM (EXCLUDED.source_revision,EXCLUDED.index_version)`,
		itemID, state.task.job.ID, media.VideoSeekIndexVersion)
	return err
}

const videoSeekIngestEligibleSQL = `q.indexes IS NULL AND q.index_version=$2 AND j.status='Completed'
	AND j.finished_at<=run.created_at AND (q.retry_at<=clock_timestamp() OR run.source IN ('manual','compatibility'))
	AND q.source_revision=` + MediaOperationSourceRevisionSQL + `
	AND i.type IN ('Movie','Episode') AND NOT i.is_folder AND i.media IS NOT NULL
	AND COALESCE(i.media->'VideoSeekIndexes','null'::jsonb) IN ('null'::jsonb,'[]'::jsonb)`

// SnapshotVideoSeekIngestChildrenForLibraries restricts video-seek / audio-timing
// child snapshotting to libraryIDs when non-nil.
func SnapshotVideoSeekIngestChildrenForLibraries(tx OwnedTx, runID string, libraryIDs []string) (int64, error) {
	if tx == nil || !validTaskChildID(runID) {
		return 0, ErrInvalidInput
	}
	if libraryIDs != nil && len(libraryIDs) == 0 {
		return 0, nil
	}
	query := `INSERT INTO task_run_children(id,run_id,library_id,library_name,ordinal)
		SELECT md5($1||':'||l.id),$1,l.id,l.name,(row_number() OVER (ORDER BY l.id)-1)::integer
		FROM task_runs run CROSS JOIN libraries l WHERE run.id=$1`
	args := []any{runID, media.VideoSeekIndexVersion, media.CurrentProbeVersion}
	if len(libraryIDs) > 0 {
		query += ` AND l.id=ANY($4::text[])`
		args = append(args, libraryIDs)
	}
	query += ` AND (
			(l.collection_type IN ('movies','tvshows','mixed') AND EXISTS(
				SELECT 1 FROM scan_jobs j JOIN video_seek_ingest q ON q.scan_job_id=j.id JOIN items i ON i.id=q.item_id
				WHERE i.library_id=l.id AND j.library_id=l.id AND ` + videoSeekIngestEligibleSQL + ` AND ` + ordinaryItemSQL("i") + `
				AND ` + scanIngestAutomaticGenerationSQL + `))
			OR
			(l.collection_type IN ('music','mixed') AND EXISTS(
				SELECT 1 FROM scan_jobs j JOIN audio_timing_ingest q ON q.scan_job_id=j.id JOIN items i ON i.id=q.item_id
				WHERE i.library_id=l.id AND j.library_id=l.id AND ` + audioTimingIngestEligibleSQL("$3") + ` AND ` + ordinaryItemSQL("i") + `
				AND ` + scanIngestAutomaticGenerationSQL + `))
		)`
	tag, err := tx.Exec(query, args...)
	return tag.RowsAffected(), err
}

type videoSeekIngestTarget struct {
	itemID, jobID, revision string
	queued, firstCompleted  time.Time
}

type videoSeekIngestAnalyzer func(context.Context, *os.File, media.Info) ([]media.VideoSeekIndex, error)

// BuildIngestedVideoSeekIndexes reads and indexes the already accepted media
// under a new task grant. It never writes media files or changes items.media.
func (s *Store) BuildIngestedVideoSeekIndexes(ctx context.Context, childID, libraryID, executable string, fence AnalysisFence, report func(ProviderProgress) error) error {
	if executable == "" {
		return ErrInvalidInput
	}
	var toolMu sync.Mutex
	var tool *media.VideoSeekTool
	return s.buildIngestedVideoSeekIndexes(ctx, childID, libraryID, fence, report, func(work context.Context, file *os.File, info media.Info) ([]media.VideoSeekIndex, error) {
		toolMu.Lock()
		current := tool
		if current == nil || current.VerifyUnchanged() != nil {
			resolved, err := media.ResolveVideoSeekTool(media.WithBackgroundProcess(work), executable)
			if err != nil {
				toolMu.Unlock()
				return nil, err
			}
			tool = resolved
			current = resolved
		}
		toolMu.Unlock()
		return media.AnalyzeProgressiveSeekIngestWithTool(work, current, file, info)
	})
}

const (
	videoSeekIngestWindowLimit       = 4
	videoSeekIngestPublishBatchLimit = 8
)

type preparedVideoSeekIngest struct {
	target       videoSeekIngestTarget
	snapshot     indexedMediaSource
	operation    *PrimaryRootIO
	lease        *libraryRootLease
	file         *os.File
	before       os.FileInfo
	path         string
	encoded      any
	proofWorkers sync.WaitGroup
}

func (p *preparedVideoSeekIngest) close(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.proofWorkers.Wait()
	var resultErr error
	if p.operation != nil {
		cleanup := p.operation.Context(ctx)
		if p.file != nil {
			resultErr = errors.Join(resultErr, closePrimarySidecarResource(cleanup, p.file))
			p.file = nil
		}
		if p.lease != nil {
			resultErr = errors.Join(resultErr, closeDirectoryPrimaryResource(cleanup, p.lease.Close))
			p.lease = nil
		}
		resultErr = errors.Join(resultErr, p.operation.Close())
		p.operation = nil
	}
	return resultErr
}

type preparedVideoSeekResult struct {
	prepared *preparedVideoSeekIngest
	err      error
}

func (s *Store) buildIngestedVideoSeekIndexes(ctx context.Context, childID, libraryID string, fence AnalysisFence,
	report func(ProviderProgress) error, analyze videoSeekIngestAnalyzer) (resultErr error) {
	if ctx == nil || fence == nil || report == nil || analyze == nil || !metadataIdentifier(libraryID) {
		return ErrInvalidInput
	}
	var runID, source string
	progress := ProviderProgress{}
	check := func(tx OwnedTx) error {
		if err := fence(tx); err != nil {
			return err
		}
		if runID != "" {
			return nil
		}
		return tx.QueryRow(`SELECT run.id,run.source,child.scanned,child.updated FROM task_run_children child JOIN task_runs run ON run.id=child.run_id
			WHERE child.id=$1 AND child.library_id=$2 AND run.task_key=$3`, childID, libraryID, TaskVideoSeekIngestKey).
			Scan(&runID, &source, &progress.Processed, &progress.Updated)
	}
	ctx, release, err := s.BeginTaskSourceOperation(media.WithBackgroundProcess(systemevents.WithDerived(ctx)), childID, check)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	grant := taskSourceGrant(ctx)
	if grant.libraryID != libraryID {
		return ErrInvalidInput
	}
	automatic := source == "schedule" || source == "startup" || source == "system_event"
	var dispatch *seekIndexDispatch
	if automatic && s.seekIndexYield != nil {
		dispatch = &seekIndexDispatch{policy: s.seekIndexYield}
	}
	var retry seekIndexRetry
	const pageSize = 256
	for after := ""; ; {
		rows, err := dispatch.queryPage(ctx, s, runID, libraryID, after, pageSize)
		if err != nil {
			return err
		}
		page, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (target videoSeekIngestTarget, err error) {
			err = row.Scan(&target.itemID, &target.jobID, &target.revision, &target.queued, &target.firstCompleted)
			return
		})
		if err != nil {
			return err
		}
		if dispatch != nil && len(page) > 0 {
			dispatch.local = time.Now()
			if err := s.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dispatch.dbNow); err != nil {
				return err
			}
		}
		if err := s.processVideoSeekIngestPage(ctx, grant, page, analyze, dispatch, automatic, &after, &retry, &progress, report); err != nil {
			return err
		}
		if len(page) < pageSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !retry.until.IsZero() || retry.publicationBusy {
				return retry
			}
			return nil
		}
	}
}

func (s *Store) processVideoSeekIngestPage(ctx context.Context, grant *internalTaskSourceGrant,
	page []videoSeekIngestTarget, analyze videoSeekIngestAnalyzer, dispatch *seekIndexDispatch, automatic bool,
	after *string, retry *seekIndexRetry, progress *ProviderProgress, report func(ProviderProgress) error) error {
	handleOutcome := func(written bool, err error) error {
		if until, _, cleanYield := SeekIndexRetryOutcome(err); cleanYield {
			if retry.until.IsZero() || until.Before(retry.until) {
				retry.until = until
			}
			return nil
		}
		if errors.Is(err, errSeekIndexPublicationBusy) {
			if singleSeekIndexCause(err) != errSeekIndexPublicationBusy {
				return err
			}
			// The publication was rolled back and all actual readers joined.
			// Leave the row due and let other files in this child progress.
			retry.publicationBusy = true
			return nil
		}
		if err != nil {
			if !videoSeekIngestDeferred(err) {
				return err
			}
			// Automatic retries revisit pending rows; count only settled work.
			if automatic {
				return nil
			}
		}
		if written {
			progress.Updated++
		}
		progress.Processed++
		return report(*progress)
	}

	if len(page) <= 1 {
		for _, target := range page {
			*after = target.itemID
			if dispatch != nil {
				queued := target.queued
				dispatch.after = &queued
			}
			written, err := s.indexIngestedVideoSeek(ctx, grant, target, analyze, dispatch, automatic)
			if err := handleOutcome(written, err); err != nil {
				return err
			}
		}
		return nil
	}

	window := min(len(page), videoSeekIngestWindowLimit)
	pageCtx, cancelPage := context.WithCancel(ctx)
	slots := make([]chan preparedVideoSeekResult, len(page))
	for i := range slots {
		slots[i] = make(chan preparedVideoSeekResult, 1)
	}
	jobs := make(chan int, window)
	var wg sync.WaitGroup
	for range window {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				prepared, err := s.prepareVideoSeekIngest(pageCtx, grant, page[idx], analyze, dispatch)
				slots[idx] <- preparedVideoSeekResult{prepared: prepared, err: err}
			}
		}()
	}

	nextEnqueue := 0
	for nextEnqueue < window {
		jobs <- nextEnqueue
		nextEnqueue++
	}

	var fatalErr error
	var cleanupErr error
	readyBatch := make([]*preparedVideoSeekIngest, 0, videoSeekIngestPublishBatchLimit)
	flushReadyBatch := func() error {
		if len(readyBatch) == 0 {
			return nil
		}
		batch := readyBatch
		readyBatch = readyBatch[:0]
		if len(batch) == 1 {
			written, err := s.publishVideoSeekIngest(ctx, grant, batch[0], automatic)
			return handleOutcome(written, err)
		}
		writtenCount, fallback, err := s.publishVideoSeekIngestBatch(ctx, grant, batch, automatic)
		if err == nil && !fallback {
			var closeErr error
			for _, item := range batch {
				closeErr = errors.Join(closeErr, item.close(ctx))
			}
			if closeErr != nil {
				return closeErr
			}
			progress.Updated += int64(writtenCount)
			progress.Processed += int64(len(batch))
			return report(*progress)
		}
		if fallback {
			for idx, item := range batch {
				written, itemErr := s.publishVideoSeekIngest(ctx, grant, item, automatic)
				if outcomeErr := handleOutcome(written, itemErr); outcomeErr != nil {
					for j := idx + 1; j < len(batch); j++ {
						outcomeErr = errors.Join(outcomeErr, batch[j].close(ctx))
					}
					return outcomeErr
				}
			}
			return nil
		}
		for _, item := range batch {
			err = errors.Join(err, item.close(ctx))
		}
		return err
	}
	abortPage := func(startIdx int, cause error) error {
		fatalErr = cause
		cancelPage()
		close(jobs)
		for _, item := range readyBatch {
			cleanupErr = errors.Join(cleanupErr, item.close(ctx))
		}
		readyBatch = nil
		for j := startIdx; j < nextEnqueue; j++ {
			rem := <-slots[j]
			cleanupErr = errors.Join(cleanupErr, rem.prepared.close(ctx))
		}
		wg.Wait()
		return errors.Join(fatalErr, cleanupErr)
	}
	for i, target := range page {
		res := <-slots[i]
		if nextEnqueue < len(page) {
			jobs <- nextEnqueue
			nextEnqueue++
		}
		*after = target.itemID
		if dispatch != nil {
			queued := target.queued
			dispatch.after = &queued
		}
		if res.err != nil {
			if err := flushReadyBatch(); err != nil {
				return abortPage(i+1, err)
			}
			if outcomeErr := handleOutcome(false, res.err); outcomeErr != nil {
				return abortPage(i+1, outcomeErr)
			}
			continue
		}
		if len(readyBatch) > 0 && readyBatch[0].snapshot.root.id != res.prepared.snapshot.root.id {
			if err := flushReadyBatch(); err != nil {
				cleanupErr = errors.Join(cleanupErr, res.prepared.close(ctx))
				return abortPage(i+1, err)
			}
		}
		readyBatch = append(readyBatch, res.prepared)
		if len(readyBatch) >= videoSeekIngestPublishBatchLimit {
			if err := flushReadyBatch(); err != nil {
				return abortPage(i+1, err)
			}
		}
	}
	if err := flushReadyBatch(); err != nil {
		cancelPage()
		close(jobs)
		wg.Wait()
		return err
	}
	close(jobs)
	wg.Wait()
	cancelPage()
	return nil
}

func videoSeekIngestDeferred(err error) bool {
	if errors.Is(err, errSidecarRetirementUnknown) || errors.Is(err, errSidecarRollbackUnknown) ||
		errors.Is(err, media.ErrProcessRetirementUnknown) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, ErrNotFound) || errors.Is(err, ErrSourceChanged) || errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, ErrRootBindingConflict) || sidecarAdmissionRetryable(err)
}

var readVideoSeekIngestSourceSQL = `SELECT
	i.id, i.library_id, i.type, i.path, i.relative_path, i.file_identity, i.file_size, i.modified_at, i.media,
	r.id, r.library_id, r.path, r.allowed_path, r.relative_path, r.binding_revision
FROM video_seek_ingest q
JOIN items i ON i.id = q.item_id
JOIN scan_jobs j ON j.id = q.scan_job_id
JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
WHERE q.item_id = $1 AND q.scan_job_id = $2 AND q.source_revision = $3 AND q.index_version = $4
	AND q.indexes IS NULL AND j.status = 'Completed' AND j.library_id = $5 AND i.library_id = $5
	AND q.source_revision = ` + MediaOperationSourceRevisionSQL + `
	AND ` + ordinaryItemSQL("i") + ` AND NOT i.is_folder AND i.media IS NOT NULL AND i.type IN ('Movie','Episode')
	AND COALESCE(i.media->'VideoSeekIndexes','null'::jsonb) IN ('null'::jsonb,'[]'::jsonb)
	AND NOT EXISTS(SELECT 1 FROM scan_jobs active WHERE active.library_id = $5 AND active.status IN ('Queued','Running'))
	AND NOT EXISTS(SELECT 1 FROM media_operations p WHERE p.source_item_id = i.id AND p.publication_phase IN ('prepared','catalog_committed'))`

func (s *Store) readVideoSeekIngestSource(ctx context.Context, grant *internalTaskSourceGrant, target videoSeekIngestTarget) (indexedMediaSource, error) {
	var (
		snapshot indexedMediaSource
		modified *time.Time
		mediaRaw []byte
	)
	err := s.pool.QueryRow(ctx, readVideoSeekIngestSourceSQL, pgx.QueryExecModeCacheStatement,
		target.itemID, target.jobID, target.revision, media.VideoSeekIndexVersion, grant.libraryID).Scan(
		&snapshot.mediaFile.Item.ID, &snapshot.mediaFile.Item.LibraryID, &snapshot.mediaFile.Item.Type,
		&snapshot.mediaFile.Item.Path, &snapshot.relativePath, &snapshot.identity, &snapshot.mediaFile.Size,
		&modified, &mediaRaw,
		&snapshot.root.id, &snapshot.root.libraryID, &snapshot.root.path, &snapshot.root.allowedPath,
		&snapshot.root.relativePath, &snapshot.rootBindingRevision,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, ErrSourceChanged
	}
	if err != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: read video seek ingest source: %w", ErrUnavailable, err)
	}
	if modified != nil {
		snapshot.mediaFile.ModifiedAt = modified.UTC()
	}
	var info media.Info
	if err := json.Unmarshal(mediaRaw, &info); err != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: decode video seek ingest media: %w", ErrUnavailable, err)
	}
	snapshot.mediaFile.Item.Media = &info
	row := grant.roots[snapshot.root.id]
	if row.root != snapshot.root || row.revision != snapshot.rootBindingRevision || row.root.libraryID != grant.libraryID {
		return indexedMediaSource{}, ErrSourceChanged
	}
	return snapshot, nil
}

func checkVideoSeekIngestTarget(ctx context.Context, tx pgx.Tx, grant *internalTaskSourceGrant,
	target videoSeekIngestTarget, snapshot indexedMediaSource, lock bool) error {
	if lock {
		if err := checkTaskIngestFence(ctx, tx, grant); err != nil {
			return err
		}
		var kind string
		if err := tx.QueryRow(ctx, `SELECT collection_type FROM libraries WHERE id=$1 FOR SHARE`, grant.libraryID).Scan(&kind); err != nil {
			return err
		}
		if kind != "movies" && kind != "tvshows" && kind != "mixed" {
			return ErrSourceChanged
		}
		if err := checkScanOperationRootMappingTx(ctx, tx, snapshot.root); err != nil {
			return err
		}
	}
	statement := `SELECT q.source_revision FROM video_seek_ingest q JOIN items i ON i.id=q.item_id
		JOIN scan_jobs j ON j.id=q.scan_job_id JOIN library_roots r ON r.id=i.root_id AND r.library_id=i.library_id
		WHERE q.item_id=$1 AND q.scan_job_id=$2 AND q.source_revision=$3 AND q.index_version=$4
		AND q.indexes IS NULL AND j.status='Completed' AND j.library_id=$5 AND i.library_id=$5 AND i.root_id=$6
		AND r.binding_revision=$7 AND q.source_revision=` + MediaOperationSourceRevisionSQL + `
		AND ` + ordinaryItemSQL("i") + ` AND NOT i.is_folder AND i.type IN ('Movie','Episode')
		AND COALESCE(i.media->'VideoSeekIndexes','null'::jsonb) IN ('null'::jsonb,'[]'::jsonb)
		AND NOT EXISTS(SELECT 1 FROM scan_jobs active WHERE active.library_id=$5 AND active.status IN ('Queued','Running'))
		AND NOT EXISTS(SELECT 1 FROM media_operations p WHERE p.source_item_id=i.id AND p.publication_phase IN ('prepared','catalog_committed'))`
	if lock {
		statement += ` FOR UPDATE OF i,q`
	}
	var revision string
	err := tx.QueryRow(ctx, statement, target.itemID, target.jobID, target.revision, media.VideoSeekIndexVersion,
		grant.libraryID, snapshot.root.id, snapshot.rootBindingRevision).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceChanged
	}
	return err
}

func (s *Store) indexIngestedVideoSeek(ctx context.Context, grant *internalTaskSourceGrant, target videoSeekIngestTarget,
	analyze videoSeekIngestAnalyzer, dispatch *seekIndexDispatch, automatic bool) (bool, error) {
	prepared, err := s.prepareVideoSeekIngest(ctx, grant, target, analyze, dispatch)
	if err != nil {
		return false, err
	}
	return s.publishVideoSeekIngest(ctx, grant, prepared, automatic)
}

func (s *Store) prepareVideoSeekIngest(ctx context.Context, grant *internalTaskSourceGrant, target videoSeekIngestTarget,
	analyze videoSeekIngestAnalyzer, dispatch *seekIndexDispatch) (preparedResult *preparedVideoSeekIngest, resultErr error) {
	snapshot, err := s.readVideoSeekIngestSource(ctx, grant, target)
	if err != nil {
		return nil, err
	}
	hint := mediaSourceRootHint{root: snapshot.root, bindingRevision: snapshot.rootBindingRevision}
	var domain string
	if dispatch != nil {
		route, granted, err := s.taskSourceRoute(ctx, hint)
		if err != nil {
			return nil, err
		}
		if !granted {
			return nil, ErrUnavailable
		}
		domain = route.domain
		if err := dispatch.check(domain, target); err != nil {
			return nil, err
		}
	}
	operation, err := s.preparePrimaryRootIO(ctx, []mediaSourceRootHint{hint})
	if err != nil {
		return nil, err
	}
	prepared := &preparedVideoSeekIngest{
		target:    target,
		snapshot:  snapshot,
		operation: operation,
		path:      filepath.FromSlash(snapshot.relativePath),
	}
	handedOff := false
	defer func() {
		if !handedOff {
			resultErr = errors.Join(resultErr, prepared.close(ctx))
		}
	}()
	verify := func(work context.Context) error {
		return verifyVideoSeekIngestSource(work, prepared.snapshot, prepared.lease, prepared.path, prepared.file, prepared.before)
	}
	var indexes []media.VideoSeekIndex
	if err := operation.Run(ctx, snapshot.root.id, primaryio.Background, func(work context.Context) (readErr error) {
		// Waiting for an existing I/O charge could have crossed a new startup.
		if err := dispatch.check(domain, target); err != nil {
			return err
		}
		var err error
		prepared.lease, err = s.leaseLibraryRootContext(work, snapshot.root)
		if err != nil {
			return err
		}
		root, err := prepared.lease.Open()
		if err != nil {
			return err
		}
		defer func() { readErr = errors.Join(readErr, closeDirectoryPrimaryRoot(work, root)) }()
		parent, err := openRegisteredRoot(root, filepath.Dir(prepared.path))
		if err != nil {
			return errors.Join(ErrSourceChanged, err)
		}
		defer func() { readErr = errors.Join(readErr, closeDirectoryPrimaryRoot(work, parent)) }()
		name := filepath.Base(prepared.path)
		prepared.before, err = parent.Lstat(name)
		if err != nil || !snapshot.matches(prepared.before) {
			return errors.Join(ErrSourceChanged, err)
		}
		prepared.file, err = openScanFile(parent, name)
		if err != nil {
			current, statErr := parent.Lstat(name)
			if statErr != nil || !sameMediaSourceFile(prepared.before, current) {
				return errors.Join(ErrSourceChanged, err, statErr)
			}
			return err
		}
		if err := verify(work); err != nil {
			return err
		}
		indexes, err = analyze(work, prepared.file, *snapshot.mediaFile.Item.Media)
		if errors.Is(err, media.ErrProcessRetirementUnknown) {
			// The actual child and its inherited descriptor may still be alive.
			retained := media.SourceReadRetirementError(err, prepared.file)
			prepared.file = nil
			return operation.MarkUnknown(retained)
		}
		if err != nil {
			return errors.Join(err, verify(work))
		}
		return verify(work)
	}); err != nil {
		return nil, err
	}
	if len(indexes) != 0 {
		identity, err := media.VideoSeekSourceIdentity(prepared.before)
		if err != nil || len(indexes) != 1 || indexes[0].SourceIdentity != identity || media.ValidateVideoSeekIndex(indexes[0]) != nil {
			return nil, ErrSourceChanged
		}
		data, err := json.Marshal(indexes)
		// PostgreSQL's canonical JSON includes spaces. Leave room for them without
		// accepting a larger payload than the planner's existing byte budget.
		if err == nil && len(data) <= media.MaxVideoSeekIndexBytes*3/4 {
			prepared.encoded = data
		}
	}
	handedOff = true
	return prepared, nil
}

func (s *Store) publishVideoSeekIngest(ctx context.Context, grant *internalTaskSourceGrant,
	prepared *preparedVideoSeekIngest, automatic bool) (_ bool, resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, prepared.close(ctx)) }()
	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, rollbackSidecarTransaction(tx, resultErr)) }()
	if err := checkVideoSeekIngestTarget(ctx, tx, grant, prepared.target, prepared.snapshot, true); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE video_seek_ingest
		SET indexes=CASE
				WHEN $2::jsonb IS NOT NULL THEN $2::jsonb
				WHEN isfinite(retry_at) THEN '[]'::jsonb
				ELSE NULL
			END,
			retry_at=CASE
				WHEN $2::jsonb IS NOT NULL OR isfinite(retry_at) THEN 'infinity'
				ELSE clock_timestamp()+interval '24 hours'
			END
		WHERE item_id=$1`, prepared.target.itemID, prepared.encoded); err != nil {
		return false, err
	}
	deadline, _ := tx.(*ownedTx).ctx.Deadline()
	bounded, cancel := context.WithDeadline(ctx, deadline.Add(-scanReconciliationRollbackSpace))
	defer cancel()
	verify := func(work context.Context) error {
		return verifyVideoSeekIngestSource(work, prepared.snapshot, prepared.lease, prepared.path, prepared.file, prepared.before)
	}
	proofEntered := false
	if err := prepared.operation.RunImmediate(bounded, prepared.snapshot.root.id, primaryio.Background, func(work context.Context) error {
		proofEntered = true
		return runIngestSourceProof(work, &prepared.proofWorkers, verify)
	}); err != nil {
		// Only a refusal by the governor before the final proof starts is a
		// publication retry. Deferred rollback and reader cleanup must still
		// succeed before the caller can hand this result back to the scheduler.
		if automatic && !proofEntered && errors.Is(err, primaryio.ErrBusy) && sidecarAdmissionRetryable(err) {
			return false, errSeekIndexPublicationBusy
		}
		return false, err
	}
	if err := checkTaskIngestFence(ctx, tx, grant); err != nil {
		return false, err
	}
	return prepared.encoded != nil, tx.Commit(ctx)
}

var errVideoSeekBatchFallback = errors.New("video seek batch fell back to individual publication")

func (s *Store) publishVideoSeekIngestBatch(ctx context.Context, grant *internalTaskSourceGrant,
	batch []*preparedVideoSeekIngest, automatic bool) (writtenCount int, fallback bool, resultErr error) {
	if len(batch) < 2 {
		return 0, true, nil
	}
	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		return 0, false, err
	}
	committed := false
	defer func() {
		if !committed {
			rbErr := rollbackSidecarTransaction(tx, resultErr)
			fallback = rbErr == nil && errors.Is(resultErr, errVideoSeekBatchFallback)
			if fallback {
				resultErr = nil
			} else {
				resultErr = errors.Join(resultErr, rbErr)
			}
		}
	}()
	if err := checkTaskIngestFence(ctx, tx, grant); err != nil {
		return 0, false, err
	}
	var kind string
	if err := tx.QueryRow(ctx, `SELECT collection_type FROM libraries WHERE id=$1 FOR SHARE`, grant.libraryID).Scan(&kind); err != nil {
		return 0, false, err
	}
	if kind != "movies" && kind != "tvshows" && kind != "mixed" {
		return 0, false, errVideoSeekBatchFallback
	}
	if err := checkScanOperationRootMappingTx(ctx, tx, batch[0].snapshot.root); err != nil {
		return 0, false, errVideoSeekBatchFallback
	}
	n := len(batch)
	itemIDs := make([]string, n)
	jobIDs := make([]string, n)
	revisions := make([]string, n)
	rootIDs := make([]string, n)
	bindingRevs := make([]int64, n)
	encoded := make([]*string, n)
	written := 0
	for i, item := range batch {
		itemIDs[i] = item.target.itemID
		jobIDs[i] = item.target.jobID
		revisions[i] = item.target.revision
		rootIDs[i] = item.snapshot.root.id
		bindingRevs[i] = item.snapshot.rootBindingRevision
		if raw, ok := item.encoded.([]byte); ok && len(raw) > 0 {
			s := string(raw)
			encoded[i] = &s
			written++
		}
	}
	rows, err := tx.Query(ctx, `SELECT q.item_id
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::bigint[])
			AS u(item_id, scan_job_id, source_revision, root_id, binding_revision)
		JOIN video_seek_ingest q ON q.item_id = u.item_id
		JOIN items i ON i.id = q.item_id
		JOIN scan_jobs j ON j.id = q.scan_job_id
		JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE q.scan_job_id = u.scan_job_id AND q.source_revision = u.source_revision
			AND q.index_version = $6 AND q.indexes IS NULL
			AND j.status = 'Completed' AND j.library_id = $7 AND i.library_id = $7
			AND i.root_id = u.root_id AND r.binding_revision = u.binding_revision
			AND q.source_revision = `+MediaOperationSourceRevisionSQL+`
			AND `+ordinaryItemSQL("i")+` AND NOT i.is_folder AND i.type IN ('Movie', 'Episode')
			AND COALESCE(i.media->'VideoSeekIndexes', 'null'::jsonb) IN ('null'::jsonb, '[]'::jsonb)
			AND NOT EXISTS(SELECT 1 FROM scan_jobs active WHERE active.library_id = $7 AND active.status IN ('Queued', 'Running'))
			AND NOT EXISTS(SELECT 1 FROM media_operations p WHERE p.source_item_id = i.id AND p.publication_phase IN ('prepared', 'catalog_committed'))
		ORDER BY q.item_id
		FOR UPDATE OF i, q`,
		itemIDs, jobIDs, revisions, rootIDs, bindingRevs, media.VideoSeekIndexVersion, grant.libraryID)
	if err != nil {
		return 0, false, err
	}
	matched := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, false, err
		}
		matched++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, false, err
	}
	rows.Close()
	if matched != n {
		return 0, false, errVideoSeekBatchFallback
	}
	if _, err := tx.Exec(ctx, `UPDATE video_seek_ingest q
		SET indexes = CASE
				WHEN u.encoded IS NOT NULL THEN u.encoded::jsonb
				WHEN isfinite(q.retry_at) THEN '[]'::jsonb
				ELSE NULL
			END,
			retry_at = CASE
				WHEN u.encoded IS NOT NULL OR isfinite(q.retry_at) THEN 'infinity'
				ELSE clock_timestamp() + interval '24 hours'
			END
		FROM unnest($1::text[], $2::text[]) AS u(item_id, encoded)
		WHERE q.item_id = u.item_id`, itemIDs, encoded); err != nil {
		return 0, false, err
	}
	deadline, _ := tx.(*ownedTx).ctx.Deadline()
	bounded, cancel := context.WithDeadline(ctx, deadline.Add(-scanReconciliationRollbackSpace))
	defer cancel()
	verifyBatch := func(work context.Context) error {
		for _, item := range batch {
			if err := verifyVideoSeekIngestSource(work, item.snapshot, item.lease, item.path, item.file, item.before); err != nil {
				return err
			}
		}
		return nil
	}
	if err := batch[0].operation.RunImmediate(bounded, batch[0].snapshot.root.id, primaryio.Background, func(work context.Context) error {
		return runIngestSourceProof(work, &batch[0].proofWorkers, verifyBatch)
	}); err != nil {
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		return 0, false, errVideoSeekBatchFallback
	}
	if err := checkTaskIngestFence(ctx, tx, grant); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, err
	}
	committed = true
	return written, false, nil
}

func verifyVideoSeekIngestSource(ctx context.Context, snapshot indexedMediaSource, lease *libraryRootLease,
	path string, file *os.File, expected os.FileInfo) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := lease.Open()
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, closeDirectoryPrimaryRoot(ctx, root)) }()
	parent, err := openRegisteredRoot(root, filepath.Dir(path))
	if err != nil {
		return errors.Join(ErrSourceChanged, err)
	}
	defer func() { resultErr = errors.Join(resultErr, closeDirectoryPrimaryRoot(ctx, parent)) }()
	named, namedErr := parent.Lstat(filepath.Base(path))
	held, heldErr := file.Stat()
	if namedErr != nil || heldErr != nil || !snapshot.matches(named) || !snapshot.matches(held) ||
		!sameMediaSourceFile(expected, named) || !sameMediaSourceFile(expected, held) {
		return errors.Join(ErrSourceChanged, namedErr, heldErr)
	}
	return ctx.Err()
}

// IngestedVideoSeekIndexes reads only precomputed private evidence for an
// already-authorized source. A cache miss or error leaves normal playback
// planning intact, without opening a different source or running a tool.
func (s *Store) IngestedVideoSeekIndexes(ctx context.Context, source MediaFile) []media.VideoSeekIndex {
	proof := source.primaryReadProof
	if s == nil || !s.deferVideoSeek || proof == nil || proof.store != s || proof.itemID != source.Item.ID ||
		proof.libraryID != source.Item.LibraryID || proof.sourceID != source.SourceID || proof.etag != source.ETag || proof.publicationRevision == "" ||
		(source.Item.Type != "Movie" && source.Item.Type != "Episode") {
		return nil
	}
	bounded, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	var raw []byte
	if err := s.pool.QueryRow(bounded, `SELECT q.indexes FROM video_seek_ingest q JOIN items i ON i.id=q.item_id
		WHERE q.item_id=$1 AND q.source_revision=$2 AND q.index_version=$3 AND q.indexes IS NOT NULL
		AND q.source_revision=`+MediaOperationSourceRevisionSQL+` AND `+ordinaryItemSQL("i"), proof.itemID, proof.publicationRevision,
		media.VideoSeekIndexVersion).Scan(&raw); err != nil || len(raw) > media.MaxVideoSeekIndexBytes {
		return nil
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || len(entries) != 1 {
		return nil
	}
	index, err := media.ParseVideoSeekIndex(entries[0])
	if err != nil {
		return nil
	}
	return []media.VideoSeekIndex{index}
}
