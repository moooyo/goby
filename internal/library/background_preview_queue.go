package library

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
)

func backgroundPreviewJobRecord(job BackgroundPreviewJob) sidecarJobRecord {
	return sidecarJobRecord{
		itemID: job.ItemID, libraryID: job.LibraryID, name: job.Name,
		runID: job.RunID, childID: job.ChildID, operationID: job.OperationID,
		actorUserID: job.ActorUserID, actorSessionID: job.ActorSessionID,
		revision: job.Revision, force: job.Force,
		sourceRevision: job.SourceRevision, mediaSourceID: job.MediaSourceID,
	}
}

// QueueBackgroundPreviews persists selection before task admission. A committed
// event recovers an admission failure, and receipts prevent duplicate Force work.
func (s *Store) QueueBackgroundPreviews(ctx context.Context, actor identity.Principal, selection AnalysisSelection, requestID string) (BackgroundPreviewQueueResult, error) {
	queued, replayed, err := s.queueSidecars(ctx, actor, backgroundPreviewQueueSpec, selection, requestID)
	return BackgroundPreviewQueueResult{Queued: queued, Replayed: replayed}, err
}

// PrepareAutomaticBackgroundPreviews only inserts absent records. Neither
// scans nor configuration/source changes reset a completed or failed artifact.
func (s *Store) PrepareAutomaticBackgroundPreviews(ctx context.Context, fence AnalysisFence, libraryID string) error {
	return s.prepareAutomaticSidecarQueue(ctx, fence, backgroundPreviewQueueSpec, libraryID)
}

// RequestBackgroundPreviewContinuation schedules a fresh child snapshot when
// pending work remains after a bounded batch yields the shared execution slot.
func (s *Store) RequestBackgroundPreviewContinuation(ctx context.Context, fence AnalysisFence, libraryID string) error {
	return s.requestSidecarContinuation(ctx, fence, backgroundPreviewQueueSpec, libraryID)
}

// BackgroundPreviewBatchCanYield reports whether the automatic continuation
// trigger is active so a manually admitted child knows whether it may yield.
func (s *Store) BackgroundPreviewBatchCanYield(ctx context.Context, fence AnalysisFence) (bool, error) {
	return s.sidecarBatchCanYield(ctx, fence, backgroundPreviewQueueSpec)
}

func (s *Store) ClaimBackgroundPreview(ctx context.Context, fence AnalysisFence, libraryID, runID, childID string) (*BackgroundPreviewJob, error) {
	if !metadataIdentifier(libraryID) || !analysisOpaque(runID, 128) || !analysisOpaque(childID, 128) {
		return nil, ErrInvalidInput
	}
	var job *BackgroundPreviewJob
	err := s.withAnalysisFence(ctx, fence, func(tx OwnedTx) error {
		value := BackgroundPreviewJob{LibraryID: libraryID, RunID: runID, ChildID: childID}
		err := tx.QueryRow(`SELECT q.item_id,q.requested_revision,q.operation_id,q.force,i.name,settings.manual_start_ticks,q.actor_user_id,q.actor_session_id
   FROM background_preview_queue q JOIN items i ON i.id=q.item_id JOIN libraries l ON l.id=i.library_id
   LEFT JOIN item_background_preview_settings settings ON settings.item_id=i.id
   WHERE i.library_id=$1 AND q.requested_revision>q.completed_revision
    AND (q.manual OR l.options->'EnableBackgroundPreviewGeneration'='true'::jsonb) AND `+s.backgroundPreviewDolbyVisionCondition()+`
    AND (q.state<>'running' OR NOT EXISTS(SELECT 1 FROM task_run_children c JOIN task_runs r ON r.id=c.run_id
      WHERE c.id=q.child_id AND c.state='running' AND r.state IN ('pending','running','stopping')))
   ORDER BY q.requested_at,q.item_id LIMIT 1 FOR UPDATE OF q`, libraryID).Scan(&value.ItemID, &value.Revision, &value.OperationID, &value.Force, &value.Name, &value.ManualStartTicks, &value.ActorUserID, &value.ActorSessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := checkSidecarQueueActor(ctx, tx, value.ActorUserID, value.ActorSessionID, false, true); err != nil {
			if !errors.Is(err, ErrForbidden) {
				return err
			}
			if _, err := tx.Exec(`UPDATE background_preview_queue SET completed_revision=requested_revision,state='cancelled',error_code='request_authority_revoked',
    run_id=$2,child_id=$3,finished_at=clock_timestamp() WHERE item_id=$1`, value.ItemID, runID, childID); err != nil {
				return err
			}
			job = &value
			return nil
		}
		source, err := readAnalysisSource(tx, value.ItemID, true)
		if err != nil {
			if _, updateErr := tx.Exec(`UPDATE background_preview_queue SET completed_revision=requested_revision,state='failed',error_code='source_unavailable',
    run_id=$2,child_id=$3,finished_at=clock_timestamp() WHERE item_id=$1`, value.ItemID, runID, childID); updateErr != nil {
				return updateErr
			}
			value.SourceRevision = ""
			job = &value
			return nil
		}
		value.SourceRevision, value.MediaSourceID = source.SourceRevision, source.MediaSourceID
		config, err := readBackgroundPreviewConfiguration(tx.QueryRow(`SELECT ` + backgroundConfigurationColumns + ` FROM background_preview_settings WHERE id=1`))
		if err != nil {
			return err
		}
		value.Profile = config.Profile
		var encodedMedia, encodedIntro, encodedCredits []byte
		if err := tx.QueryRow(`SELECT i.media,`+itemIntroColumn+`,`+itemCreditsColumn+` FROM items i WHERE i.id=$1`, value.ItemID).Scan(&encodedMedia, &encodedIntro, &encodedCredits); err != nil {
			return err
		}
		var info media.Info
		if err := json.Unmarshal(encodedMedia, &info); err != nil {
			return err
		}
		item := Item{ID: value.ItemID, Type: source.ItemType, Media: &info}
		if err := projectItemIntro(&item, encodedIntro); err != nil {
			return err
		}
		if err := projectItemCredits(&item, encodedCredits); err != nil {
			return err
		}
		value.StartTicks, value.DurationTicks, err = selectBackgroundPreviewInterval(source.DurationTicks, value.ManualStartTicks, item.Intro, item.Credits, int64(config.Profile.DurationSeconds)*backgroundTicksPerSecond)
		if err != nil {
			value.StartTicks, value.DurationTicks = 0, 0
		}
		if _, err := tx.Exec(`UPDATE background_preview_queue SET state='running',claimed_revision=$2,run_id=$3,child_id=$4,
   source_revision=$5,reused=false,error_code='',started_at=clock_timestamp(),finished_at=NULL WHERE item_id=$1`, value.ItemID, value.Revision, runID, childID, value.SourceRevision); err != nil {
			return err
		}
		job = &value
		return nil
	})
	return job, err
}

func (s *Store) ValidateBackgroundPreviewJob(ctx context.Context, fence AnalysisFence, job BackgroundPreviewJob) (AnalysisSource, error) {
	var result AnalysisSource
	err := s.withAnalysisFence(ctx, fence, func(tx OwnedTx) error {
		var err error
		result, err = validateSidecarJobRecord(tx, backgroundPreviewQueueSpec, backgroundPreviewJobRecord(job))
		return err
	})
	return result, err
}

// WithBackgroundPreviewPublication holds task and item claim locks for one
// prepared atomic manifest replacement. Encoding and file synchronization must
// finish before calling this method; the callback may only rename the manifest.
func (s *Store) WithBackgroundPreviewPublication(ctx context.Context, fence AnalysisFence, job BackgroundPreviewJob, publish func() error) error {
	return s.withSidecarPublication(ctx, fence, backgroundPreviewQueueSpec, backgroundPreviewJobRecord(job), publish)
}

func (s *Store) CompleteBackgroundPreview(ctx context.Context, fence AnalysisFence, job BackgroundPreviewJob, result BackgroundPreviewResult) error {
	return s.completeSidecarJob(ctx, fence, backgroundPreviewQueueSpec, backgroundPreviewJobRecord(job), result.Reused, result.ErrorCode)
}
