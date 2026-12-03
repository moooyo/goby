package tasks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/systemevents"
)

type workerExecution struct {
	runID  string
	token  string
	cancel context.CancelFunc
	done   chan struct{}
	err    error
	group  string
}

type executionDisposition uint8

const (
	executionContinue executionDisposition = iota
	executionQueueFull
	executionDeferRun
)

const localArtworkExecutionGroup = "metadata.local_artwork"

func (m *Manager) artworkMustYield(ctx context.Context, limit int) (bool, error) {
	// Never let artwork occupy all generic slots. With a one-worker setting,
	// honor the limit and give accepted NFO work the next available slot.
	if limit > 1 {
		for _, worker := range m.executions {
			if worker.group == localArtworkExecutionGroup {
				return true, nil
			}
		}
		return false, nil
	}
	if _, present := m.store.executors.lookup(library.TaskLocalMetadataIngestKey); !present {
		return false, nil
	}
	var nfoWaiting bool
	err := m.store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_runs run
		JOIN task_run_children child ON child.run_id=run.id
		WHERE run.task_key=$1 AND run.state IN ('pending','running') AND child.state='waiting')`, library.TaskLocalMetadataIngestKey).Scan(&nfoWaiting)
	return nfoWaiting, err
}

// Fencing forbids further database writes, but does not transfer ownership of
// an executing provider's resources. Keep Close pending until every worker has
// acknowledged cancellation before the caller can close its dependencies.
func (m *Manager) drainExecutions() {
	for _, execution := range m.executions {
		execution.cancel()
	}
	for childID, execution := range m.executions {
		<-execution.done
		delete(m.executions, childID)
	}
}

// Reap completed work independently of library pagination. A large waiting
// tail must not keep completed workers occupying every concurrency slot.
func (m *Manager) reapExecutions(ctx context.Context, shutdown bool) error {
	for childID, execution := range m.executions {
		select {
		case <-execution.done:
			var run Run
			var err error
			if shutdown {
				run, err = m.store.SystemStopRun(ctx, execution.runID, "shutdown")
			} else {
				run, err = m.store.GetRun(ctx, execution.runID)
				if err == nil {
					_, err = m.enforceRuntime(ctx, run)
				}
			}
			if err != nil {
				return err
			}
			if err := m.store.finishExecution(ctx, execution.runID, childID, execution.token, execution.err, shutdown); err != nil {
				return err
			}
			execution.cancel()
			delete(m.executions, childID)
		default:
		}
	}
	return nil
}

// The coordinator alone owns the execution map. The closed done channel
// publishes the result. Failed finalization keeps that result for retry and
// never executes an external side effect twice within the same server life.
func (m *Manager) reconcileExecution(ctx context.Context, run Run, child Child, shutdown bool) (executionDisposition, error) {
	if execution, exists := m.executions[child.ID]; exists {
		if shutdown || run.State == RunStopping {
			execution.cancel()
		}
		select {
		case <-execution.done:
			if err := m.store.finishExecution(ctx, run.ID, child.ID, execution.token, execution.err, shutdown); err != nil {
				return executionContinue, err
			}
			execution.cancel()
			delete(m.executions, child.ID)
		default:
		}
		return executionContinue, nil
	}
	if child.State != ChildWaiting {
		return executionContinue, fmt.Errorf("%w: a running generic child has no owned worker", ErrInconsistent)
	}
	if shutdown || run.State == RunStopping {
		return executionContinue, nil
	}
	group := ""
	if isMediaAnalysisExecution(run.TaskKey) {
		group = analysisConcurrencyGroup
		for _, execution := range m.executions {
			if execution.group == group {
				return executionContinue, nil
			}
		}
		next, err := m.store.nextAnalysisRun(ctx, m.lastAnalysisTaskKey)
		if err != nil {
			return executionContinue, err
		}
		if next != run.ID {
			return executionDeferRun, nil
		}
	}
	limit := 2
	if m.options.MaxConcurrent != nil {
		limit = m.options.MaxConcurrent()
	}
	if limit < 1 || limit > 16 {
		return executionContinue, fmt.Errorf("%w: executor concurrency is outside 1..16", ErrInvalidInput)
	}
	if len(m.executions) >= limit {
		return executionQueueFull, nil
	}
	if run.TaskKey == library.TaskLocalArtworkIngestKey {
		blocked, err := m.artworkMustYield(ctx, limit)
		if err != nil {
			return executionContinue, err
		}
		if blocked {
			return executionDeferRun, nil
		}
		group = localArtworkExecutionGroup
	}
	if !m.enter() {
		return executionContinue, context.Canceled
	}
	defer m.operations.Done()
	token, err := randomID()
	if err != nil {
		return executionContinue, err
	}
	if _, err := m.store.claimExecution(ctx, run.ID, child.ID, token); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, errAnalysisGroupBusy) {
			return executionContinue, nil
		}
		return executionContinue, err
	}
	workCtx, cancel := context.WithCancel(systemevents.WithDerived(m.ctx))
	execution := &workerExecution{runID: run.ID, token: token, cancel: cancel, done: make(chan struct{}), group: group}
	m.executions[child.ID] = execution
	if group == analysisConcurrencyGroup {
		m.lastAnalysisTaskKey = run.TaskKey
	}
	entry, registered := m.store.executors.lookup(run.TaskKey)
	go func() {
		defer func() {
			if recover() != nil {
				execution.err = fmt.Errorf("executor panicked")
			}
			close(execution.done)
			m.Wake()
		}()
		if !registered || !entry.Executor.Available() {
			execution.err = ErrUnavailable
			return
		}
		work, err := m.store.executionWork(workCtx, run, child, token)
		if err != nil {
			execution.err = err
			return
		}
		const (
			progressBatchItems    int64 = 16
			progressBatchInterval       = 500 * time.Millisecond
		)
		var lastFlushed Progress
		var pendingProgress Progress
		var hasPending bool
		var lastFlushAt time.Time
		flushProgress := func(value Progress) error {
			if err := m.store.updateExecutionProgress(workCtx, run.ID, child.ID, token, value); err != nil {
				return err
			}
			lastFlushed = value
			hasPending = false
			lastFlushAt = time.Now()
			return nil
		}
		execution.err = entry.Executor.Execute(workCtx, work, func(progress Progress) error {
			if err := workCtx.Err(); err != nil {
				return err
			}
			if !validProgress(progress) {
				return ErrInvalidInput
			}
			if hasPending {
				if progress.Processed < pendingProgress.Processed || progress.Added < pendingProgress.Added || progress.Updated < pendingProgress.Updated {
					return ErrInconsistent
				}
			} else if progress.Processed < lastFlushed.Processed || progress.Added < lastFlushed.Added || progress.Updated < lastFlushed.Updated {
				return ErrInconsistent
			}
			pendingProgress = progress
			hasPending = true
			delta := (progress.Processed - lastFlushed.Processed) + (progress.Added - lastFlushed.Added) + (progress.Updated - lastFlushed.Updated)
			if lastFlushAt.IsZero() || delta >= progressBatchItems || time.Since(lastFlushAt) >= progressBatchInterval {
				return flushProgress(progress)
			}
			return nil
		})
		if hasPending && workCtx.Err() == nil {
			if flushErr := flushProgress(pendingProgress); flushErr != nil && execution.err == nil {
				execution.err = flushErr
			}
		}
	}()
	return executionContinue, nil
}
