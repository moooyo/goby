package library

import (
	"context"

	"github.com/moooyo/goby/internal/identity"
)

func audioWaveformJobRecord(job AudioWaveformJob) sidecarJobRecord {
	return sidecarJobRecord{
		itemID: job.ItemID, libraryID: job.LibraryID, name: job.Name,
		runID: job.RunID, childID: job.ChildID, operationID: job.OperationID,
		actorUserID: job.ActorUserID, actorSessionID: job.ActorSessionID,
		revision: job.Revision, force: job.Force,
		sourceRevision: job.SourceRevision, mediaSourceID: job.MediaSourceID,
	}
}

// QueueAudioWaveforms persists selection before task admission. A committed
// event recovers an admission failure, and receipts prevent duplicate Force work.
func (s *Store) QueueAudioWaveforms(ctx context.Context, actor identity.Principal, selection AnalysisSelection, requestID string) (AudioWaveformQueueResult, error) {
	queued, replayed, err := s.queueSidecars(ctx, actor, audioWaveformQueueSpec, selection, requestID)
	return AudioWaveformQueueResult{Queued: queued, Replayed: replayed}, err
}

// PrepareAutomaticAudioWaveforms only inserts absent records. Neither
// scans nor configuration/source changes reset a completed or failed artifact.
func (s *Store) PrepareAutomaticAudioWaveforms(ctx context.Context, fence AnalysisFence, libraryID string) error {
	return s.prepareAutomaticSidecarQueue(ctx, fence, audioWaveformQueueSpec, libraryID)
}

// RequestAudioWaveformContinuation schedules a fresh child snapshot when
// pending work remains after a bounded batch yields the shared execution slot.
func (s *Store) RequestAudioWaveformContinuation(ctx context.Context, fence AnalysisFence, libraryID string) error {
	return s.requestSidecarContinuation(ctx, fence, audioWaveformQueueSpec, libraryID)
}

// AudioWaveformBatchCanYield reports whether the automatic continuation
// trigger is active so a manually admitted child knows whether it may yield.
func (s *Store) AudioWaveformBatchCanYield(ctx context.Context, fence AnalysisFence) (bool, error) {
	return s.sidecarBatchCanYield(ctx, fence, audioWaveformQueueSpec)
}

func (s *Store) ClaimAudioWaveform(ctx context.Context, fence AnalysisFence, libraryID, runID, childID string) (*AudioWaveformJob, error) {
	rec, err := s.claimSidecarJob(ctx, fence, audioWaveformQueueSpec, libraryID, runID, childID)
	if err != nil || rec == nil {
		return nil, err
	}
	return &AudioWaveformJob{
		ItemID: rec.itemID, LibraryID: rec.libraryID, Name: rec.name,
		RunID: rec.runID, ChildID: rec.childID, OperationID: rec.operationID,
		ActorUserID: rec.actorUserID, ActorSessionID: rec.actorSessionID,
		Revision: rec.revision, Force: rec.force,
		SourceRevision: rec.sourceRevision, MediaSourceID: rec.mediaSourceID,
	}, nil
}

func (s *Store) ValidateAudioWaveformJob(ctx context.Context, fence AnalysisFence, job AudioWaveformJob) (AnalysisSource, error) {
	var result AnalysisSource
	err := s.withAnalysisFence(ctx, fence, func(tx OwnedTx) error {
		var err error
		result, err = validateSidecarJobRecord(tx, audioWaveformQueueSpec, audioWaveformJobRecord(job))
		return err
	})
	return result, err
}

// WithAudioWaveformPublication holds task and item claim locks for one
// prepared atomic manifest replacement. Encoding and file synchronization must
// finish before calling this method; the callback may only rename the manifest.
func (s *Store) WithAudioWaveformPublication(ctx context.Context, fence AnalysisFence, job AudioWaveformJob, publish func() error) error {
	return s.withSidecarPublication(ctx, fence, audioWaveformQueueSpec, audioWaveformJobRecord(job), publish)
}

func (s *Store) CompleteAudioWaveform(ctx context.Context, fence AnalysisFence, job AudioWaveformJob, result AudioWaveformResult) error {
	return s.completeSidecarJob(ctx, fence, audioWaveformQueueSpec, audioWaveformJobRecord(job), result.Reused, result.ErrorCode)
}
