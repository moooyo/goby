package tasks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/catalogowner"
	"github.com/moooyo/goby/internal/library"
)

var errAnalysisGroupBusy = errors.New("analysis concurrency group is occupied")

// The three short retries are scoped to one automatic seek child. Playback
// yields spend none of this budget; later runs can still recover pending rows.
const maxSeekPublicationRetries = 3
const seekPublicationRetryBase = 500 * time.Millisecond

// Definition keys are unique and each definition has at most one active run.
// Rotate through the fixed task keys, so new runs cannot postpone the wrap to
// an older key that still has waiting work. A restart begins at the first key.
func (s *Store) nextAnalysisRun(ctx context.Context, previousKey string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT r.id FROM task_runs r
		JOIN unnest($1::text[]) WITH ORDINALITY AS task_keys(key,ordinal) ON task_keys.key=r.task_key
		WHERE r.state IN ('pending','running')
		AND EXISTS(SELECT 1 FROM task_run_children c WHERE c.run_id=r.id AND c.state='waiting'
			AND (c.seek_not_before IS NULL OR c.seek_not_before<=statement_timestamp()))
		ORDER BY (task_keys.ordinal<=COALESCE(array_position($1::text[],$2::text),0)),task_keys.ordinal LIMIT 1`,
		mediaAnalysisExecutionKeys(), previousKey).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *Store) snapshotChildren(tx catalogowner.OwnedTx, runID, key string, scope *systemEventScope) (int64, error) {
	var scopedLibraryIDs []string
	if scope != nil && scope.scoped {
		var err error
		scopedLibraryIDs, err = loadScopedLibraryIDs(tx, scope)
		if err != nil {
			return 0, err
		}
	}
	if key == library.TaskLocalMetadataIngestKey || key == library.TaskLocalArtworkIngestKey {
		return library.SnapshotLocalMetadataIngestChildrenForLibraries(tx, runID, key, scopedLibraryIDs)
	}
	if key == library.TaskOnlineMetadataIngestKey {
		return library.SnapshotOnlineMetadataIngestChildrenForLibraries(tx, runID, scopedLibraryIDs)
	}
	if key == library.TaskVideoSeekIngestKey {
		return library.SnapshotVideoSeekIngestChildrenForLibraries(tx, runID, scopedLibraryIDs)
	}
	if key == library.TaskDolbyVisionVerificationKey {
		return library.SnapshotDolbyVisionVerificationChildren(tx, runID)
	}
	if key == library.TaskNFORecoveryKey {
		return library.SnapshotNFORecoveryChildrenForLibraries(tx, runID, scopedLibraryIDs)
	}
	if key == library.TaskOnlineImagesKey {
		return library.SnapshotOnlineImageTaskChildrenForLibraries(tx, runID, scopedLibraryIDs)
	}
	if key == library.TaskSubtitleTimelineGenerationKey {
		if scopedLibraryIDs != nil && len(scopedLibraryIDs) == 0 {
			return 0, nil
		}
		query := `INSERT INTO task_run_children(id,run_id,library_id,library_name,ordinal)
			SELECT md5($1||':'||l.id),$1,l.id,l.name,(row_number() OVER (ORDER BY l.id)-1)::integer FROM libraries l
			WHERE l.collection_type IN ('movies','tvshows','mixed')`
		args := []any{runID}
		if len(scopedLibraryIDs) > 0 {
			query += ` AND l.id=ANY($2::text[])`
			args = append(args, scopedLibraryIDs)
		}
		query += ` AND (l.options->'EnableSubtitleTimelineGeneration'='true'::jsonb OR EXISTS(
			 SELECT 1 FROM subtitle_timeline_queue q JOIN items i ON i.id=q.item_id
			 WHERE i.library_id=l.id AND q.requested_revision>q.completed_revision AND q.manual))`
		tag, err := tx.Exec(query, args...)
		return tag.RowsAffected(), err
	}
	if key == library.TaskAudioWaveformGenerationKey {
		if scopedLibraryIDs != nil && len(scopedLibraryIDs) == 0 {
			return 0, nil
		}
		query := `INSERT INTO task_run_children(id,run_id,library_id,library_name,ordinal)
			SELECT md5($1||':'||l.id),$1,l.id,l.name,(row_number() OVER (ORDER BY l.id)-1)::integer FROM libraries l
			WHERE l.collection_type IN ('movies','tvshows','mixed')`
		args := []any{runID}
		if len(scopedLibraryIDs) > 0 {
			query += ` AND l.id=ANY($2::text[])`
			args = append(args, scopedLibraryIDs)
		}
		query += ` AND (l.options->'EnableAudioWaveformGeneration'='true'::jsonb OR EXISTS(
			 SELECT 1 FROM audio_waveform_queue q JOIN items i ON i.id=q.item_id
			 WHERE i.library_id=l.id AND q.requested_revision>q.completed_revision AND q.manual))`
		tag, err := tx.Exec(query, args...)
		return tag.RowsAffected(), err
	}
	if key == library.TaskBackgroundPreviewGenerationKey {
		if scopedLibraryIDs != nil && len(scopedLibraryIDs) == 0 {
			return 0, nil
		}
		query := `INSERT INTO task_run_children(id,run_id,library_id,library_name,ordinal)
			SELECT md5($1||':'||l.id),$1,l.id,l.name,(row_number() OVER (ORDER BY l.id)-1)::integer FROM libraries l
			WHERE l.collection_type IN ('movies','tvshows','mixed')`
		args := []any{runID}
		if len(scopedLibraryIDs) > 0 {
			query += ` AND l.id=ANY($2::text[])`
			args = append(args, scopedLibraryIDs)
		}
		query += ` AND (l.options->'EnableBackgroundPreviewGeneration'='true'::jsonb OR EXISTS(
			 SELECT 1 FROM background_preview_queue q JOIN items i ON i.id=q.item_id
			 WHERE i.library_id=l.id AND q.requested_revision>q.completed_revision AND q.manual))`
		tag, err := tx.Exec(query, args...)
		return tag.RowsAffected(), err
	}
	entry, generic := s.executors.lookup(key)
	if generic && entry.Global {
		_, err := tx.Exec(`INSERT INTO task_run_children (id,run_id,library_id,library_name,ordinal)
            VALUES (md5($1 || ':global'),$1,'','Server',0)`, runID)
		return 1, err
	}
	children, err := tx.Exec(`INSERT INTO task_run_children (id,run_id,library_id,library_name,ordinal)
        SELECT md5($1 || ':' || id), $1, id, name,
            (row_number() OVER (ORDER BY id) - 1)::integer FROM libraries
        WHERE id <> $2`, runID, library.CollectionsLibraryID)
	if err != nil {
		return 0, fmt.Errorf("snapshot task libraries: %w", err)
	}
	// A due occurrence with no libraries must still record provider failure
	// when that executor is unavailable. The explicit unavailable child is
	// terminal already; it cannot later invoke a library executor with no ID.
	if children.RowsAffected() == 0 && generic && !entry.Executor.Available() {
		_, err := tx.Exec(`INSERT INTO task_run_children
            (id,run_id,library_id,library_name,ordinal,state,error_code,error_message,finished_at)
            VALUES (md5($1 || ':unavailable'),$1,'','Executor availability',0,'unavailable',
                'executor_unavailable','The configured executor is currently unavailable.',clock_timestamp())`, runID)
		return 1, err
	}
	return children.RowsAffected(), nil
}

func (s *Store) claimExecution(ctx context.Context, runID, childID, token string) (Child, error) {
	var child Child
	err := s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		run, err := readRun(tx, runID, true)
		if err != nil {
			return err
		}
		if run.State != RunRunning {
			return context.Canceled
		}
		if _, supported := library.TaskScanOptions(run.TaskKey); supported {
			return ErrInconsistent
		}
		if _, exists := s.executors.lookup(run.TaskKey); !exists {
			return ErrUnavailable
		}
		if isMediaAnalysisExecution(run.TaskKey) {
			var busy bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM task_runs r JOIN task_run_children c ON c.run_id=r.id
				WHERE r.state IN ('pending','running','stopping') AND r.task_key=ANY($1::text[])
				AND c.state IN ('queued','running') AND c.executor_token IS NOT NULL)`,
				mediaAnalysisExecutionKeys()).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return errAnalysisGroupBusy
			}
		}
		if err := decodeRow(tx.QueryRow(`SELECT to_jsonb(c) FROM task_run_children c
            WHERE id=$1 AND run_id=$2 FOR UPDATE`, childID, runID), &child); err != nil {
			return err
		}
		if child.State != ChildWaiting || child.ScanJobID != nil {
			return ErrInconsistent
		}
		updated, err := tx.Exec(`UPDATE task_run_children SET state='running', executor_token=$2,
			started_at=clock_timestamp(), seek_not_before=NULL WHERE id=$1 AND state='waiting'
			AND (seek_not_before IS NULL OR seek_not_before<=clock_timestamp())`, childID, token)
		if err != nil {
			return err
		}
		if updated.RowsAffected() != 1 {
			return context.Canceled
		}
		return nil
	})
	return child, err
}

func (s *Store) updateExecutionProgress(ctx context.Context, runID, childID, token string, value Progress) error {
	if !validProgress(value) {
		return ErrInvalidInput
	}
	return s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		run, err := readRun(tx, runID, true)
		if err != nil {
			return err
		}
		if run.State != RunRunning {
			return context.Canceled
		}
		changed, err := tx.Exec(`UPDATE task_run_children SET scanned=$4,added=$5,updated=$6
            WHERE id=$1 AND run_id=$2 AND executor_token=$3 AND scan_job_id IS NULL
              AND state='running' AND scanned <= $4 AND added <= $5 AND updated <= $6`,
			childID, runID, token, value.Processed, value.Added, value.Updated)
		if err != nil {
			return err
		}
		if changed.RowsAffected() != 1 {
			return ErrInconsistent
		}
		_, err = refreshLockedRun(tx, run)
		return err
	})
}

func (s *Store) finishExecution(ctx context.Context, runID, childID, token string, cause error, shutdown bool) error {
	return s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		run, err := readRun(tx, runID, true)
		if err != nil {
			return err
		}
		var stateBefore ChildState
		var claimedToken, scanJobID *string
		if err := tx.QueryRow(`SELECT state,executor_token,scan_job_id FROM task_run_children
            WHERE id=$1 AND run_id=$2 FOR UPDATE`, childID, runID).Scan(&stateBefore, &claimedToken, &scanJobID); err != nil {
			return err
		}
		if claimedToken == nil || *claimedToken != token || scanJobID != nil {
			return ErrInconsistent
		}
		if !stateBefore.Active() {
			return nil
		}
		if stateBefore != ChildRunning || !run.State.Active() {
			return ErrInconsistent
		}
		state, code, message := ChildCompleted, "", ""
		var seekBudgetExhausted bool
		if until, busy, retry := library.SeekIndexRetryOutcome(cause); retry && !shutdown && run.State == RunRunning &&
			run.StopRequestedAt == nil && run.TaskKey == library.TaskVideoSeekIngestKey && automaticExecutionSource(run.Source) {
			var attempts int
			if busy {
				if err := tx.QueryRow(`SELECT seek_publish_retries FROM task_run_children WHERE id=$1`, childID).Scan(&attempts); err != nil {
					return err
				}
			}
			seekBudgetExhausted = busy && attempts >= maxSeekPublicationRetries
			if !seekBudgetExhausted {
				return postponeSeekExecution(tx, run, childID, token, until, busy, attempts)
			}
		}
		switch {
		case shutdown || run.StopReason == "shutdown":
			state, code, message = ChildInterrupted, "server_interrupted", "The server stopped before this work finished."
		case run.State == RunStopping || errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded):
			state, code, message = ChildCancelled, "cancelled", "The work was cancelled."
			if run.StopReason == "max_runtime" {
				code, message = "max_runtime", "The work reached its maximum runtime."
			}
		case errors.Is(cause, ErrUnavailable):
			state, code, message = ChildUnavailable, "executor_unavailable", "The configured executor is currently unavailable."
		case run.TaskKey == library.TaskNFORecoveryKey && errors.Is(cause, library.ErrNFORecoveryNoSource):
			state, code, message = ChildFailed, "nfo_recovery_no_source", "Some damaged NFOs have no trusted original to regenerate."
		case run.TaskKey == library.TaskNFORecoveryKey && errors.Is(cause, library.ErrNFORecoveryWriteDisabled):
			state, code, message = ChildFailed, "nfo_recovery_write_disabled", "Some damaged NFOs are outside authorized sidecar writes."
		case run.TaskKey == library.TaskNFORecoveryKey && errors.Is(cause, library.ErrNFORecoveryIncomplete):
			state, code, message = ChildFailed, "nfo_recovery_incomplete", "Some damaged NFOs remain pending after an unverified recovery."
		case seekBudgetExhausted:
			state, code, message = ChildFailed, "seek_publish_busy", "Seek index publication could not obtain read capacity after short retries. Pending sources can be retried by a later run."
		case cause != nil:
			state, code, message = ChildFailed, "executor_failed", "The executor could not finish this work."
		}
		changed, err := tx.Exec(`UPDATE task_run_children SET state=$4,error_code=$5,error_message=$6,
            finished_at=clock_timestamp() WHERE id=$1 AND run_id=$2 AND executor_token=$3
            AND scan_job_id IS NULL AND state='running'`, childID, runID, token, state, code, message)
		if err != nil {
			return err
		}
		if changed.RowsAffected() != 1 {
			return ErrInconsistent
		}
		_, err = refreshLockedRun(tx, run)
		return err
	})
}

func postponeSeekExecution(tx catalogowner.OwnedTx, run Run, childID, token string, until time.Time, busy bool, attempts int) error {
	// Use the authoritative database clock. If this batch also yielded to
	// playback, do not claim before the publication backoff expires.
	var delay time.Duration
	var spent int
	if busy {
		delay, spent = seekPublicationRetryBase<<attempts, 1
	}
	var playDeadline *time.Time
	if !until.IsZero() {
		playDeadline = &until
	}
	// Actual worker cleanup has finished. Revoke this claim while retaining
	// the child, its committed progress, and the original scan snapshot.
	changed, err := tx.Exec(`UPDATE task_run_children SET state='waiting', executor_token=NULL, started_at=NULL,
		seek_not_before=CASE WHEN $6::smallint=0 THEN $4::timestamptz ELSE
			GREATEST($4::timestamptz,clock_timestamp()+($5::integer * interval '1 millisecond')) END,
		seek_publish_retries=seek_publish_retries+$6 WHERE id=$1 AND run_id=$2 AND executor_token=$3
		AND scan_job_id IS NULL AND state='running'`, childID, run.ID, token, playDeadline, delay.Milliseconds(), spent)
	if err != nil {
		return err
	}
	if changed.RowsAffected() != 1 {
		return ErrInconsistent
	}
	_, err = refreshLockedRun(tx, run)
	return err
}
