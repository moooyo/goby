package library

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/primaryio"
	"github.com/moooyo/goby/internal/systemevents"
)

// WithDeferredAudioTiming defers exhaustive full-file audio packet/frame timing
// analysis to the background seek/timing indexing task after scan completion.
func WithDeferredAudioTiming() Option {
	return func(settings *storeOptions) error {
		settings.deferAudioTiming = true
		return nil
	}
}

func (state *scanState) defersAudioTiming(itemType string, info *media.Info) bool {
	return state.store.deferAudioTiming && !state.task.job.ForceProbe && scanIngestMusicOrMixedLibrary(state.library) &&
		itemType == "Audio" && info != nil && media.NeedsAudioTimingIngest(*info)
}

const sameAudioTimingRevisionSQL = `(audio_timing_ingest.source_revision,audio_timing_ingest.probe_version)=(EXCLUDED.source_revision,EXCLUDED.probe_version)`

func (state *scanState) queueAudioTimingIngest(tx pgx.Tx, itemID string, probeVersion int) error {
	_, err := tx.Exec(state.task.ctx, `INSERT INTO audio_timing_ingest(item_id,scan_job_id,source_revision,probe_version)
		SELECT i.id,$2,`+MediaOperationSourceRevisionSQL+`,$3 FROM items i WHERE i.id=$1
		ON CONFLICT(item_id) DO UPDATE SET scan_job_id=EXCLUDED.scan_job_id,source_revision=EXCLUDED.source_revision,
		probe_version=EXCLUDED.probe_version,completed_at=NULL,
		attempts=CASE WHEN `+sameAudioTimingRevisionSQL+`
			THEN audio_timing_ingest.attempts ELSE 0 END,
		retry_at=CASE WHEN `+sameAudioTimingRevisionSQL+`
			THEN audio_timing_ingest.retry_at ELSE '-infinity' END,
		queued_at=CASE WHEN `+sameAudioTimingRevisionSQL+`
			THEN audio_timing_ingest.queued_at ELSE EXCLUDED.queued_at END
		WHERE audio_timing_ingest.completed_at IS NULL OR (audio_timing_ingest.source_revision,audio_timing_ingest.probe_version)
			IS DISTINCT FROM (EXCLUDED.source_revision,EXCLUDED.probe_version)`,
		itemID, state.task.job.ID, probeVersion)
	return err
}

func audioTimingIngestEligibleSQL(probeVersionParam string) string {
	return `q.completed_at IS NULL AND q.probe_version=` + probeVersionParam + ` AND j.status='Completed'
	AND j.finished_at<=run.created_at AND (q.retry_at<=clock_timestamp() OR run.source IN ('manual','compatibility'))
	AND q.source_revision=` + MediaOperationSourceRevisionSQL + `
	AND i.type='Audio' AND NOT i.is_folder AND i.media IS NOT NULL
	AND COALESCE((i.media->>'AudioDurationExact')::boolean,false)=false
	AND COALESCE(i.media->>'AudioDurationReason','')='deferred'`
}

type audioTimingIngestTarget struct {
	itemID, jobID, revision string
}

type audioTimingIngestAnalyzer func(context.Context, *os.File, media.Info) (media.Info, error)

// BuildIngestedAudioTiming completes deferred packet/frame audio timing scans
// for completed music and mixed library scans under an independent task grant.
func (s *Store) BuildIngestedAudioTiming(ctx context.Context, childID, libraryID, executable string, fence AnalysisFence, report func(ProviderProgress) error) error {
	if executable == "" {
		return ErrInvalidInput
	}
	return s.buildIngestedAudioTiming(ctx, childID, libraryID, fence, report, func(work context.Context, file *os.File, info media.Info) (media.Info, error) {
		return media.AnalyzeAudioTiming(work, executable, file, info)
	})
}

func (s *Store) buildIngestedAudioTiming(ctx context.Context, childID, libraryID string, fence AnalysisFence,
	report func(ProviderProgress) error, analyze audioTimingIngestAnalyzer) (resultErr error) {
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
	const pageSize = 32
	for after := ""; ; {
		rows, err := s.pool.Query(ctx, `SELECT q.item_id,q.scan_job_id,q.source_revision
			FROM audio_timing_ingest q JOIN scan_jobs j ON j.id=q.scan_job_id JOIN items i ON i.id=q.item_id
			JOIN task_runs run ON run.id=$1
			WHERE i.library_id=$3 AND j.library_id=$3 AND q.item_id>$4 AND `+audioTimingIngestEligibleSQL("$2")+`
			AND `+ordinaryItemSQL("i")+` AND `+scanIngestAutomaticGenerationSQL+`
			ORDER BY q.item_id LIMIT $5`, runID, media.CurrentProbeVersion, libraryID, after, pageSize)
		if err != nil {
			return err
		}
		page, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (target audioTimingIngestTarget, err error) {
			err = row.Scan(&target.itemID, &target.jobID, &target.revision)
			return
		})
		if err != nil {
			return err
		}
		for _, target := range page {
			after = target.itemID
			written, err := s.indexIngestedAudioTiming(ctx, grant, target, analyze)
			if err != nil {
				if audioTimingIngestRetryable(ctx, err) {
					_ = s.recordAudioTimingRetry(ctx, grant, target)
					continue
				}
				return err
			}
			if written {
				progress.Updated++
			}
			progress.Processed++
			if err := report(progress); err != nil {
				return err
			}
		}
		if len(page) < pageSize {
			break
		}
	}
	return ctx.Err()
}

func (s *Store) readAudioTimingIngestSource(ctx context.Context, grant *internalTaskSourceGrant, target audioTimingIngestTarget) (indexedMediaSource, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return indexedMediaSource{}, err
	}
	defer rollback(tx)
	snapshot, err := readIndexedMediaSource(ctx, tx, unrestrictedLibraryAccess(), target.itemID, "")
	if err != nil {
		return indexedMediaSource{}, err
	}
	row := grant.roots[snapshot.root.id]
	if row.root != snapshot.root || row.revision != snapshot.rootBindingRevision || row.root.libraryID != grant.libraryID {
		return indexedMediaSource{}, ErrSourceChanged
	}
	if err := checkAudioTimingIngestTarget(ctx, tx, grant, target, snapshot, false); err != nil {
		return indexedMediaSource{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return indexedMediaSource{}, err
	}
	return snapshot, nil
}

func checkAudioTimingIngestTarget(ctx context.Context, tx pgx.Tx, grant *internalTaskSourceGrant,
	target audioTimingIngestTarget, snapshot indexedMediaSource, lock bool) error {
	if lock {
		if err := checkTaskIngestFence(ctx, tx, grant); err != nil {
			return err
		}
		var kind string
		if err := tx.QueryRow(ctx, `SELECT collection_type FROM libraries WHERE id=$1 FOR SHARE`, grant.libraryID).Scan(&kind); err != nil {
			return err
		}
		if kind != "music" && kind != "mixed" {
			return ErrSourceChanged
		}
		if err := checkScanOperationRootMappingTx(ctx, tx, snapshot.root); err != nil {
			return err
		}
	}
	statement := `SELECT q.source_revision FROM audio_timing_ingest q JOIN items i ON i.id=q.item_id
		JOIN scan_jobs j ON j.id=q.scan_job_id JOIN library_roots r ON r.id=i.root_id AND r.library_id=i.library_id
		WHERE q.item_id=$1 AND q.scan_job_id=$2 AND q.source_revision=$3 AND q.probe_version=$4
		AND q.completed_at IS NULL AND j.status='Completed' AND j.library_id=$5 AND i.library_id=$5 AND i.root_id=$6
		AND r.binding_revision=$7 AND q.source_revision=` + MediaOperationSourceRevisionSQL + `
		AND ` + ordinaryItemSQL("i") + ` AND NOT i.is_folder AND i.type='Audio'
		AND COALESCE((i.media->>'AudioDurationExact')::boolean,false)=false
		AND COALESCE(i.media->>'AudioDurationReason','')='deferred'
		AND NOT EXISTS(SELECT 1 FROM scan_jobs active WHERE active.library_id=$5 AND active.status IN ('Queued','Running'))
		AND NOT EXISTS(SELECT 1 FROM media_operations p WHERE p.source_item_id=i.id AND p.publication_phase IN ('prepared','catalog_committed'))`
	if lock {
		statement += ` FOR UPDATE OF i,q`
	}
	var revision string
	err := tx.QueryRow(ctx, statement, target.itemID, target.jobID, target.revision, media.CurrentProbeVersion,
		grant.libraryID, snapshot.root.id, snapshot.rootBindingRevision).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceChanged
	}
	return err
}

func (s *Store) indexIngestedAudioTiming(ctx context.Context, grant *internalTaskSourceGrant, target audioTimingIngestTarget,
	analyze audioTimingIngestAnalyzer) (_ bool, resultErr error) {
	snapshot, err := s.readAudioTimingIngestSource(ctx, grant, target)
	if err != nil {
		return false, err
	}
	hint := mediaSourceRootHint{root: snapshot.root, bindingRevision: snapshot.rootBindingRevision}
	operation, err := s.preparePrimaryRootIO(ctx, []mediaSourceRootHint{hint})
	if err != nil {
		return false, err
	}
	var lease *libraryRootLease
	var file *os.File
	defer func() {
		cleanup := operation.Context(ctx)
		if file != nil {
			resultErr = errors.Join(resultErr, closePrimarySidecarResource(cleanup, file))
		}
		if lease != nil {
			resultErr = errors.Join(resultErr, closeDirectoryPrimaryResource(cleanup, lease.Close))
		}
		resultErr = errors.Join(resultErr, operation.Close())
	}()
	path := filepath.FromSlash(snapshot.relativePath)
	var before os.FileInfo
	verify := func(work context.Context) error {
		return verifyVideoSeekIngestSource(work, snapshot, lease, path, file, before)
	}
	var updated media.Info
	if err := operation.Run(ctx, snapshot.root.id, primaryio.Background, func(work context.Context) (readErr error) {
		var err error
		lease, err = s.leaseLibraryRootContext(work, snapshot.root)
		if err != nil {
			return err
		}
		root, err := lease.Open()
		if err != nil {
			return err
		}
		defer func() { readErr = errors.Join(readErr, closeDirectoryPrimaryRoot(work, root)) }()
		parent, err := openRegisteredRoot(root, filepath.Dir(path))
		if err != nil {
			return errors.Join(ErrSourceChanged, err)
		}
		defer func() { readErr = errors.Join(readErr, closeDirectoryPrimaryRoot(work, parent)) }()
		name := filepath.Base(path)
		before, err = parent.Lstat(name)
		if err != nil || !snapshot.matches(before) {
			return errors.Join(ErrSourceChanged, err)
		}
		file, err = openScanFile(parent, name)
		if err != nil {
			return errors.Join(ErrSourceChanged, err)
		}
		if err := verify(work); err != nil {
			return err
		}
		updated, err = analyze(work, file, *snapshot.mediaFile.Item.Media)
		if errors.Is(err, media.ErrProcessRetirementUnknown) {
			retained := media.SourceReadRetirementError(err, file)
			file = nil
			return operation.MarkUnknown(retained)
		}
		if err != nil {
			return errors.Join(err, verify(work))
		}
		return verify(work)
	}); err != nil {
		return false, err
	}
	mediaJSON, err := json.Marshal(updated)
	if err != nil {
		return false, err
	}
	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			resultErr = errors.Join(resultErr, rollbackSidecarTransaction(tx, resultErr))
		}
	}()
	if err := checkAudioTimingIngestTarget(ctx, tx, grant, target, snapshot, true); err != nil {
		return false, err
	}
	// Capture the pre-enrichment sidecar revision stamps on the locked item so
	// enriching items.media with AudioTiming preserves existing valid embedded
	// artwork and pending local artwork rows for this identical physical file.
	var oldEmbeddedRevision, oldMetadataSourceKey string
	if err := tx.QueryRow(ctx, `SELECT `+embeddedArtworkSourceRevisionSQL+`, `+metadataIngestSourceKeySQL+`
		FROM items i JOIN library_roots r ON r.id=i.root_id AND r.library_id=i.library_id
		WHERE i.id=$1`, target.itemID).Scan(&oldEmbeddedRevision, &oldMetadataSourceKey); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE items SET media=$2::jsonb, updated_at=clock_timestamp() WHERE id=$1`,
		target.itemID, mediaJSON); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE item_embedded_artwork e
		SET source_revision=`+embeddedArtworkSourceRevisionSQL+`
		FROM items i WHERE e.item_id=i.id AND i.id=$1 AND e.source_revision=$2`,
		target.itemID, oldEmbeddedRevision); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE local_metadata_ingest q
		SET source_key=`+metadataIngestSourceKeySQL+`
		FROM items i JOIN library_roots r ON r.id=i.root_id AND r.library_id=i.library_id
		WHERE q.item_id=i.id AND i.id=$1 AND q.source_key=$2`,
		target.itemID, oldMetadataSourceKey); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE audio_timing_ingest q
		SET completed_at=clock_timestamp(), source_revision=`+MediaOperationSourceRevisionSQL+`
		FROM items i WHERE q.item_id=i.id AND i.id=$1`, target.itemID); err != nil {
		return false, err
	}
	owned, ok := tx.(*ownedTx)
	if !ok || owned.ctx == nil {
		return false, ErrUnavailable
	}
	deadline, ok := owned.ctx.Deadline()
	if !ok {
		return false, ErrUnavailable
	}
	proofCtx, cancel := context.WithDeadline(ctx, deadline.Add(-scanReconciliationRollbackSpace))
	defer cancel()
	if err := operation.RunImmediate(proofCtx, snapshot.root.id, primaryio.Background, func(work context.Context) error {
		return verify(work)
	}); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	committed = true
	return true, nil
}

const audioTimingMaxAttempts = 3

func audioTimingIngestRetryable(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrUnavailable) || errors.Is(err, ErrForbidden) ||
		errors.Is(err, errSidecarRetirementUnknown) || errors.Is(err, errSidecarRollbackUnknown) ||
		errors.Is(err, media.ErrProcessRetirementUnknown) {
		return false
	}
	var retirement *storageObservationRetirementFailure
	if errors.As(err, &retirement) {
		return false
	}
	return true
}

func (s *Store) recordAudioTimingRetry(ctx context.Context, grant *internalTaskSourceGrant, target audioTimingIngestTarget) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.WithOwnedTx(ctx, func(tx OwnedTx) error {
		if err := grant.fence(tx); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE audio_timing_ingest
			SET attempts=LEAST(attempts+1,$4),
				retry_at=CASE WHEN attempts+1>=$4 THEN 'infinity' ELSE clock_timestamp()+((attempts+1)*interval '15 minutes') END,
				completed_at=CASE WHEN attempts+1>=$4 THEN clock_timestamp() ELSE completed_at END
			WHERE item_id=$1 AND scan_job_id=$2 AND source_revision=$3 AND completed_at IS NULL`,
			target.itemID, target.jobID, target.revision, audioTimingMaxAttempts)
		if err != nil {
			return err
		}
		return grant.fence(tx)
	})
}
