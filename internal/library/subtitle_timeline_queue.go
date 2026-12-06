package library

import (
	"context"

	"github.com/moooyo/goby/internal/identity"
)

func subtitleTimelineJobRecord(job SubtitleTimelineJob) sidecarJobRecord {
	return sidecarJobRecord{
		itemID: job.ItemID, libraryID: job.LibraryID, name: job.Name,
		runID: job.RunID, childID: job.ChildID, operationID: job.OperationID,
		actorUserID: job.ActorUserID, actorSessionID: job.ActorSessionID,
		revision: job.Revision, force: job.Force,
		sourceRevision: job.SourceRevision, mediaSourceID: job.MediaSourceID,
		extraRevision: job.BitmapRevision,
	}
}

// QueueSubtitleTimelines persists selection before task admission. A committed
// event recovers an admission failure, and receipts prevent duplicate Force work.
func (s *Store) QueueSubtitleTimelines(ctx context.Context, actor identity.Principal, selection AnalysisSelection, requestID string) (SubtitleTimelineQueueResult, error) {
	queued, replayed, err := s.queueSidecars(ctx, actor, subtitleTimelineQueueSpec, selection, requestID)
	return SubtitleTimelineQueueResult{Queued: queued, Replayed: replayed}, err
}

// PrepareAutomaticSubtitleTimelines only inserts absent records. Neither
// scans nor configuration/source changes reset a completed or failed artifact.
func (s *Store) PrepareAutomaticSubtitleTimelines(ctx context.Context, fence AnalysisFence, libraryID string) error {
	return s.prepareAutomaticSidecarQueue(ctx, fence, subtitleTimelineQueueSpec, libraryID)
}

// RequestSubtitleTimelineContinuation schedules a fresh child snapshot when
// pending work remains after a bounded batch yields the shared execution slot.
func (s *Store) RequestSubtitleTimelineContinuation(ctx context.Context, fence AnalysisFence, libraryID string) error {
	return s.requestSidecarContinuation(ctx, fence, subtitleTimelineQueueSpec, libraryID)
}

// SubtitleTimelineBatchCanYield reports whether the automatic continuation
// trigger is active so a manually admitted child knows whether it may yield.
func (s *Store) SubtitleTimelineBatchCanYield(ctx context.Context, fence AnalysisFence) (bool, error) {
	return s.sidecarBatchCanYield(ctx, fence, subtitleTimelineQueueSpec)
}

func (s *Store) ClaimSubtitleTimeline(ctx context.Context, fence AnalysisFence, libraryID, runID, childID string) (*SubtitleTimelineJob, error) {
	rec, err := s.claimSidecarJob(ctx, fence, subtitleTimelineQueueSpec, libraryID, runID, childID)
	if err != nil || rec == nil {
		return nil, err
	}
	return &SubtitleTimelineJob{
		ItemID: rec.itemID, LibraryID: rec.libraryID, Name: rec.name,
		RunID: rec.runID, ChildID: rec.childID, OperationID: rec.operationID,
		ActorUserID: rec.actorUserID, ActorSessionID: rec.actorSessionID,
		Revision: rec.revision, Force: rec.force,
		SourceRevision: rec.sourceRevision, MediaSourceID: rec.mediaSourceID,
		BitmapRevision: rec.extraRevision,
	}, nil
}

func (s *Store) ValidateSubtitleTimelineJob(ctx context.Context, fence AnalysisFence, job SubtitleTimelineJob) (AnalysisSource, error) {
	var result AnalysisSource
	err := s.withAnalysisFence(ctx, fence, func(tx OwnedTx) error {
		var err error
		result, err = validateSidecarJobRecord(tx, subtitleTimelineQueueSpec, subtitleTimelineJobRecord(job))
		return err
	})
	return result, err
}

// WithSubtitleTimelinePublication holds task and item claim locks for one
// prepared atomic manifest replacement. Encoding and file synchronization must
// finish before calling this method; the callback may only rename the manifest.
func (s *Store) WithSubtitleTimelinePublication(ctx context.Context, fence AnalysisFence, job SubtitleTimelineJob, publish func() error) error {
	return s.withSidecarPublication(ctx, fence, subtitleTimelineQueueSpec, subtitleTimelineJobRecord(job), publish)
}

func (s *Store) CompleteSubtitleTimeline(ctx context.Context, fence AnalysisFence, job SubtitleTimelineJob, result SubtitleTimelineResult) error {
	return s.completeSidecarJob(ctx, fence, subtitleTimelineQueueSpec, subtitleTimelineJobRecord(job), result.Reused, result.ErrorCode)
}
