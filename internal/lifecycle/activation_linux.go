//go:build linux

package lifecycle

import (
	"context"

	"github.com/moooyo/goby/internal/pinnedfs"
)

func (s *Store) Plan(ctx context.Context, expected State, candidate Candidate) (Plan, error) {
	if !validHex(candidate.GenerationID, 32) || candidate.DatabaseSlot != DatabasePrimary && candidate.DatabaseSlot != DatabaseRecovery || candidate.Master != MasterDefault && candidate.Master != MasterGeneration {
		return Plan{}, ErrInvalid
	}
	if err := s.enter(ctx); err != nil {
		return Plan{}, err
	}
	defer s.leave()
	verified, err := s.verifyLifecycle(ctx)
	if err != nil {
		return Plan{}, err
	}
	if s.journal != nil || expected != verified.current || expected.Revision == ^uint64(0) {
		return Plan{}, ErrConflict
	}
	entry, ok := s.findGeneration(candidate.GenerationID)
	if !ok {
		return Plan{}, ErrNotFound
	}
	if !entry.Complete {
		return Plan{}, ErrIncomplete
	}
	manifest := activeManifest{Version: 1, DeploymentID: s.marker.DeploymentID, Revision: expected.Revision + 1, GenerationID: entry.ID, DatabaseSlot: candidate.DatabaseSlot, Master: candidate.Master, Config: entry.Config.FileDescriptor}
	if candidate.Master == MasterGeneration {
		if entry.Master == nil {
			return Plan{}, ErrInvalid
		}
		descriptor := entry.Master.FileDescriptor
		manifest.MasterKey = &descriptor
	}
	id, err := pinnedfs.RandomHex16(ErrUnavailable)
	if err != nil {
		return Plan{}, err
	}
	afterState := s.stateOf(&manifest)
	journal := activationJournal{Version: 1, DeploymentID: s.marker.DeploymentID, ID: id, Before: s.active, BeforeDigest: expected.Digest, After: manifest, AfterDigest: afterState.Digest}
	data, _ := encode(journal)
	file, err := s.base.Replace(ctx, journalName, data, s.journalFile)
	if err != nil {
		return Plan{}, err
	}
	s.journal = &journal
	s.journalFile = file
	return Plan{ID: id, Before: verified.current, After: afterState, Status: PlanPrepared}, nil
}

func (s *Store) Pending(ctx context.Context) (*Plan, error) {
	if err := s.enter(ctx); err != nil {
		return nil, err
	}
	defer s.leave()
	verified, err := s.verifyLifecycle(ctx)
	if err != nil {
		return nil, err
	}
	return verified.plan, nil
}

// Activate publishes a prepared manifest with an exact current-state CAS.
// Retrying an already activated plan is idempotent. ErrRecoveryRequired means
// the outcome may already be visible; close, reopen and inspect Pending.
func (s *Store) Activate(ctx context.Context, planID string) (State, error) {
	if !validHex(planID, 32) {
		return State{}, ErrInvalid
	}
	if err := s.enter(ctx); err != nil {
		return State{}, err
	}
	defer s.leave()
	verified, err := s.verifyLifecycle(ctx)
	if err != nil {
		return State{}, err
	}
	if verified.plan == nil || verified.plan.ID != planID {
		return State{}, ErrConflict
	}
	if verified.plan.Status == PlanActivated {
		return verified.plan.After, nil
	}
	if verified.current != verified.plan.Before {
		return State{}, ErrConflict
	}
	data, _ := encode(s.journal.After)
	file, err := s.base.Replace(ctx, activeName, data, s.activeFile)
	if err != nil {
		return State{}, err
	}
	manifest := s.journal.After
	s.active = &manifest
	s.activeFile = file
	return verified.plan.After, nil
}

// Finish acknowledges only filesystem publication. It says nothing about
// database health and must not be used as a business rollback authorization.
func (s *Store) Finish(ctx context.Context, planID string) error {
	return s.completeJournal(ctx, planID, PlanActivated, true)
}

// Abort discards an intention only while the exact before-manifest remains
// current. It retains all staged generations and never restores old files.
func (s *Store) Abort(ctx context.Context, planID string) error {
	return s.completeJournal(ctx, planID, PlanPrepared, false)
}

func (s *Store) completeJournal(ctx context.Context, planID string, expectedStatus PlanStatus, updateRegistry bool) error {
	if !validHex(planID, 32) {
		return ErrInvalid
	}
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.leave()
	verified, err := s.verifyLifecycle(ctx)
	if err != nil {
		return err
	}
	if verified.plan == nil || verified.plan.ID != planID || verified.plan.Status != expectedStatus {
		return ErrConflict
	}
	if updateRegistry {
		s.registry.BaselineDigest = verified.current.Digest
		if s.journal.Before != nil {
			s.registry.PreviousGenerationID = s.journal.Before.GenerationID
		}
		if err := s.persistRegistry(ctx); err != nil {
			return err
		}
	}
	if err := s.base.RemoveTracked(ctx, journalName, s.journalFile, ErrConflict); err != nil {
		return err
	}
	s.journal = nil
	s.journalFile = pinnedfs.TrackedFile{}
	return nil
}
