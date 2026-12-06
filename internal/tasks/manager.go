package tasks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/library"
)

const (
	defaultReconcileInterval = 500 * time.Millisecond
	managerCycleTimeout      = 5 * time.Second
	managerScheduleBatch     = 32
	minimumScheduleRetry     = 100 * time.Millisecond
	analysisBudgetRetryDelay = time.Minute
)

type analysisBudgetRetry struct {
	deferral AnalysisDeferral
	until    time.Time
}

func (m *Manager) analysisAdmissionBackoff() analysisAdmissionBackoff {
	// Keep the starting exclusion set stable across one pass; new failures
	// extend it immediately, but expiry never re-admits work mid-pass.
	now := time.Now()
	return analysisAdmissionBackoff{
		excluded: func() []string {
			var ids []string
			for id, retry := range m.analysisBudgetRetries {
				if now.Before(retry.until) {
					ids = append(ids, id)
				} else {
					delete(m.analysisBudgetRetries, id)
				}
			}
			slices.Sort(ids)
			return ids
		},
		onBudget: func(deferral AnalysisDeferral) {
			if m.analysisBudgetRetries == nil {
				m.analysisBudgetRetries = make(map[string]analysisBudgetRetry, len(analysisSelectionTaskKeys))
			}
			m.analysisBudgetRetries[deferral.TaskID] = analysisBudgetRetry{deferral, time.Now().Add(analysisBudgetRetryDelay)}
			m.options.Logger.Warn("Analysis admission exceeded its SQL budget; retry deferred", "task_id", deferral.TaskID, "trigger_id", deferral.TriggerID)
		},
	}
}

// ScanExecutor exposes only task-owned scan operations. The manager never
// cancels a job by library ID or adopts an independent scan returned as busy.
type ScanExecutor interface {
	AdmitTaskScan(context.Context, string) (library.ScanAdmission, error)
	CancelTaskScan(context.Context, string) error
	ScanUpdates() <-chan struct{}
	Available() bool
	CheckOwnership(context.Context) error
}

type ManagerOptions struct {
	ReconcileInterval time.Duration
	BatchSize         int
	Logger            *slog.Logger
	// MaxConcurrent is read before dispatch; existing workers retain their slots.
	MaxConcurrent func() int
}

// Manager initializes persisted schedules, admits due occurrences, and
// coordinates their runs. Construct it only after registry reconciliation,
// scanner recovery, and Store.RecoverRuns have completed. Previous executions
// remain interrupted; a startup event has a new, fixed lifecycle identity.
type Manager struct {
	store    *Store
	scans    ScanExecutor
	options  ManagerOptions
	ctx      context.Context
	cancel   context.CancelFunc
	wake     chan struct{}
	loopDone chan struct{}
	done     chan struct{}

	mu                sync.Mutex
	closing           bool
	scheduleReady     bool
	analysisDeferrals []AnalysisDeferral
	closeErr          error
	closeOnce         sync.Once
	operations        sync.WaitGroup

	// Only the coordinator loop, then its shutdown successor, uses cursors.
	runOffset               int
	childOffsets            map[string]int
	lastErrorLog            time.Time
	startupAt               time.Time
	schedulesInitialized    bool
	nextScheduleAttempt     time.Time
	scheduleThrottled       bool
	nextDue                 *time.Time
	lastScheduleErrorLog    time.Time
	runtimeDeadlines        map[string]time.Time
	executions              map[string]*workerExecution
	lastAnalysisTaskKey     string
	pendingAnalysisStartups []AnalysisDeferral
	analysisBudgetRetries   map[string]analysisBudgetRetry
	idlePasses              int
}

func NewManager(store *Store, scans ScanExecutor, options ManagerOptions) (*Manager, error) {
	if store == nil || scans == nil {
		return nil, fmt.Errorf("%w: task repository and scan executor are required", ErrInvalidInput)
	}
	if options.ReconcileInterval == 0 {
		options.ReconcileInterval = defaultReconcileInterval
	}
	if options.ReconcileInterval < 250*time.Millisecond || options.ReconcileInterval > time.Second {
		return nil, fmt.Errorf("%w: reconciliation interval must be between 250 milliseconds and one second", ErrInvalidInput)
	}
	if options.BatchSize == 0 {
		options.BatchSize = MaxPageLimit
	}
	if options.BatchSize < 1 || options.BatchSize > MaxPageLimit {
		return nil, fmt.Errorf("%w: reconciliation batch must contain between 1 and 200 entries", ErrInvalidInput)
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	if !scans.Available() {
		return nil, ErrUnavailable
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{store: store, scans: scans, options: options, ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, 1), loopDone: make(chan struct{}), done: make(chan struct{}), childOffsets: make(map[string]int), runtimeDeadlines: make(map[string]time.Time), executions: make(map[string]*workerExecution)}
	go m.loop()
	return m, nil
}

// Available also remains false until schedule initialization and dispatch have
// succeeded. A scheduler failure does not prevent reconciliation of admitted
// manual work, but it must not make server readiness claim a healthy scheduler.
func (m *Manager) Available() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	ready := !m.closing && m.scheduleReady
	m.mu.Unlock()
	return ready && m.scans.Available()
}

func (m *Manager) enter() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return false
	}
	m.operations.Add(1)
	return true
}

func (m *Manager) Start(ctx context.Context, actor Actor, request StartRequest) (Admission, error) {
	if !m.enter() {
		return Admission{}, ErrUnavailable
	}
	defer m.operations.Done()
	defer m.Wake()
	if err := m.checkOwnership(ctx); err != nil {
		m.observeFailure(err)
		return Admission{}, err
	}
	result, err := m.store.Start(ctx, actor, request)
	m.observeFailure(err)
	return result, err
}

func (m *Manager) Stop(ctx context.Context, actor Actor, runID string) (Run, error) {
	if !m.enter() {
		return Run{}, ErrUnavailable
	}
	defer m.operations.Done()
	defer m.Wake()
	if err := m.checkOwnership(ctx); err != nil {
		m.observeFailure(err)
		return Run{}, err
	}
	result, err := m.store.Stop(ctx, actor, runID)
	m.observeFailure(err)
	return result, err
}

func (m *Manager) StopByDefinition(ctx context.Context, actor Actor, taskID string) (Run, error) {
	if !m.enter() {
		return Run{}, ErrUnavailable
	}
	defer m.operations.Done()
	defer m.Wake()
	if err := m.checkOwnership(ctx); err != nil {
		m.observeFailure(err)
		return Run{}, err
	}
	result, err := m.store.StopByDefinition(ctx, actor, taskID)
	m.observeFailure(err)
	return result, err
}

// Wake coalesces notifications. Durable state and periodic reconciliation cover
// a full notification buffer, dropped scanner notifications, and uncertain HTTP
// results after an admission transaction has committed.
func (m *Manager) Wake() {
	if m == nil {
		return
	}
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// BeginClose synchronously fences new admissions and starts cleanup once. It
// deliberately does not wait, so other server transports can stop concurrently.
func (m *Manager) BeginClose() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closing = true
	m.mu.Unlock()
	m.closeOnce.Do(func() {
		m.cancel()
		go m.shutdown()
	})
}

// Close never releases catalog ownership or closes the scanner. The caller must
// close the library only after this cleanup finishes. A caller deadline stops
// waiting, while background cleanup continues with its own bounded operations.
func (m *Manager) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.BeginClose()
	select {
	case <-m.done:
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) checkOwnership(ctx context.Context) error {
	if !m.scans.Available() {
		return library.ErrUnavailable
	}
	return m.scans.CheckOwnership(ctx)
}

func (m *Manager) observeFailure(err error) {
	if err == nil || !errors.Is(err, library.ErrUnavailable) {
		return
	}
	m.mu.Lock()
	if m.closeErr == nil {
		m.closeErr = fmt.Errorf("%w: task execution owner became unavailable: %w", ErrUnavailable, err)
	}
	m.mu.Unlock()
	m.BeginClose()
}

func (m *Manager) loop() {
	defer close(m.loopDone)
	timer := time.NewTimer(m.options.ReconcileInterval)
	defer timer.Stop()
	updates := m.scans.ScanUpdates()
	for {
		fastIdle := false
		if m.canUseFastIdlePoll() {
			idleCtx, stopIdle := context.WithTimeout(m.ctx, managerCycleTimeout)
			handled, idleErr := m.tryFastIdlePass(idleCtx)
			stopIdle()
			m.observeFailure(idleErr)
			if idleErr != nil && m.ctx.Err() == nil {
				m.logRetry(idleErr)
			}
			if handled {
				fastIdle = true
				m.idlePasses++
			}
		}
		if !fastIdle {
			scheduleCtx, stopSchedule := context.WithTimeout(m.ctx, managerCycleTimeout)
			ownerProbed, scheduleErr := m.schedulePass(scheduleCtx)
			stopSchedule()
			m.observeFailure(scheduleErr)
			// Initialization can fail or consume its own database budget. Admitted
			// manual runs still receive a separate reconciliation opportunity.
			ctx, cancel := context.WithTimeout(m.ctx, managerCycleTimeout)
			reconcileIdle, completedRun, err := m.reconcilePassWithProgress(ctx, false, ownerProbed)
			cancel()
			m.observeFailure(err)
			if err != nil && m.ctx.Err() == nil {
				m.logRetry(err)
			}
			if completedRun && scheduleErr == nil {
				// A task run (such as library.scan) just reached a terminal state.
				// Immediately re-run scheduling so system-event follow-up tasks
				// dispatch without waiting for ReconcileInterval.
				m.nextScheduleAttempt = time.Time{}
				m.scheduleThrottled = false
				m.idlePasses = 0
				m.Wake()
			} else if scheduleErr == nil && err == nil && reconcileIdle && m.schedulesInitialized &&
				len(m.pendingAnalysisStartups) == 0 && len(m.executions) == 0 && !m.scheduleThrottled {
				m.idlePasses++
			} else {
				m.idlePasses = 0
			}
		}
		updates = consumeScanHint(updates)
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(m.nextDelay())
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
			m.idlePasses = 0
		case _, open := <-updates:
			m.idlePasses = 0
			if !open {
				updates = nil
			}
		case <-timer.C:
		}
	}
}

func (m *Manager) canUseFastIdlePoll() bool {
	return m.schedulesInitialized && len(m.pendingAnalysisStartups) == 0 &&
		len(m.executions) == 0 && !m.scheduleThrottled &&
		time.Now().After(m.nextScheduleAttempt)
}

func (m *Manager) tryFastIdlePass(ctx context.Context) (bool, error) {
	if err := m.checkOwnership(ctx); err != nil {
		return true, err
	}
	backoff := m.analysisAdmissionBackoff()
	snap, err := m.store.idlePollSnapshot(ctx, backoff.exclusions())
	if err != nil {
		return true, err
	}
	if snap.hasDue || snap.hasEvent || snap.hasActive {
		return false, nil
	}
	m.nextDue = snap.nextDue
	m.nextScheduleAttempt = time.Now().Add(minimumScheduleRetry)
	m.runOffset = 0
	clear(m.childOffsets)
	clear(m.runtimeDeadlines)
	return true, nil
}

func (m *Manager) shutdown() {
	defer close(m.done)
	<-m.loopDone
	// Start or Stop admitted before the fence can finish its protected owned
	// transaction. Include every committed result in the shutdown sweep.
	m.operations.Wait()
	m.runOffset = 0
	m.childOffsets = make(map[string]int)
	clear(m.runtimeDeadlines)
	tick := time.NewTicker(m.options.ReconcileInterval)
	defer tick.Stop()
	updates := m.scans.ScanUpdates()
	for {
		m.mu.Lock()
		fenced := m.closeErr != nil
		m.mu.Unlock()
		if fenced {
			m.drainExecutions()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), managerCycleTimeout)
		idle, err := m.reconcile(ctx, true)
		cancel()
		m.observeFailure(err)
		if err == nil && idle {
			return
		}
		if err != nil {
			m.logRetry(err)
		}
		updates = consumeScanHint(updates)
		select {
		case _, open := <-updates:
			if !open {
				updates = nil
			}
		case <-tick.C:
		}
	}
}

func (m *Manager) schedule(ctx context.Context) error {
	_, err := m.schedulePass(ctx)
	return err
}

// A successful backoff return is not an ownership observation. Only a completed
// explicit probe may cover the later idle reconciliation in this loop pass.
func (m *Manager) schedulePass(ctx context.Context) (ownerProbed bool, err error) {
	if time.Now().Before(m.nextScheduleAttempt) {
		m.scheduleThrottled = true
		return false, nil
	}
	m.scheduleThrottled = false
	deferred := []AnalysisDeferral{}
	backoff := m.analysisAdmissionBackoff()
	for _, id := range backoff.exclusions() {
		deferred = append(deferred, m.analysisBudgetRetries[id].deferral)
	}
	defer func() {
		m.nextScheduleAttempt = time.Now().Add(minimumScheduleRetry)
		if err != nil {
			m.nextScheduleAttempt = time.Now().Add(m.options.ReconcileInterval)
		}
		m.mu.Lock()
		m.scheduleReady = err == nil && m.schedulesInitialized
		if err == nil {
			m.analysisDeferrals = append([]AnalysisDeferral{}, deferred...)
		}
		m.mu.Unlock()
		if err != nil && m.ctx.Err() == nil && time.Since(m.lastScheduleErrorLog) >= 5*time.Second {
			m.lastScheduleErrorLog = time.Now()
			m.options.Logger.Warn("Task scheduling will retry; scheduler readiness is unavailable", "error", err)
		}
	}()
	if err = m.checkOwnership(ctx); err != nil {
		return false, err
	}
	ownerProbed = true
	if m.startupAt.IsZero() {
		m.startupAt, err = m.store.ScheduleClock(ctx)
		if err != nil {
			return ownerProbed, err
		}
	}
	collectDeferrals := func(values []AnalysisDeferral) error {
		for _, value := range values {
			var addErr error
			deferred, addErr = addAnalysisDeferral(deferred, value)
			if addErr != nil {
				return addErr
			}
		}
		return nil
	}
	initializedThisPass := !m.schedulesInitialized
	if initializedThisPass {
		if !m.enter() {
			return ownerProbed, context.Canceled
		}
		var complete bool
		if err = m.store.InitializeSystemEvents(ctx, m.startupAt); err == nil {
			complete, err = m.store.initializeSchedules(ctx, m.startupAt, backoff)
		}
		m.operations.Done()
		pending, err := splitAnalysisDeferrals(err)
		if err != nil {
			return ownerProbed, err
		}
		if !complete {
			return ownerProbed, collectDeferrals(pending)
		}
		m.pendingAnalysisStartups = pending
		m.schedulesInitialized = true
	}
	// Initialization itself can admit startup runs. A second admission fence
	// prevents a concurrent BeginClose from allowing subsequent due dispatch.
	for _, dispatch := range []func(context.Context, int, analysisAdmissionBackoff) (bool, error){m.store.dispatchDue, m.store.dispatchSystemEvents} {
		if !m.enter() {
			return ownerProbed, context.Canceled
		}
		_, cause := dispatch(ctx, managerScheduleBatch, backoff)
		m.operations.Done()
		entries, err := splitAnalysisDeferrals(cause)
		if err != nil {
			return ownerProbed, err
		}
		if err = collectDeferrals(entries); err != nil {
			return ownerProbed, err
		}
		if yieldAfterAnalysisBudget(ctx, entries) {
			return ownerProbed, collectDeferrals(m.pendingAnalysisStartups)
		}
	}
	// Retry startup backlog only after ordinary timed and event providers.
	if !initializedThisPass && len(m.pendingAnalysisStartups) > 0 {
		if !m.enter() {
			return ownerProbed, context.Canceled
		}
		cause := m.store.retryAnalysisStartups(ctx, m.startupAt, m.pendingAnalysisStartups, backoff)
		m.operations.Done()
		pending, err := splitAnalysisDeferrals(cause)
		if err != nil {
			return ownerProbed, err
		}
		m.pendingAnalysisStartups = pending
	}
	if err = collectDeferrals(m.pendingAnalysisStartups); err != nil || yieldAfterAnalysisBudget(ctx, deferred) {
		return ownerProbed, err
	}
	m.nextDue, err = m.store.nextEligibleDue(ctx, backoff.exclusions())
	return ownerProbed, err
}

// Absolute due timestamps are wake-up hints only: DispatchDue compares the
// authoritative database clock again. An overdue batch cannot create a zero
// delay loop, while the normal bounded poll still covers cancellation and lost
// scanner notifications, regardless of wall-clock offset or a stale hint.
func (m *Manager) nextDelay() time.Duration {
	delay := m.options.ReconcileInterval
	if m.schedulesInitialized && !m.scheduleThrottled && m.idlePasses >= 2 {
		// Step back idle polling progressively (up to min(4s, 8*ReconcileInterval))
		// while retaining immediate Wake() / scan-update responsiveness and exact
		// nextDue clamping below.
		maxIdle := 8 * m.options.ReconcileInterval
		if maxIdle > 4*time.Second {
			maxIdle = 4 * time.Second
		}
		shift := min(m.idlePasses-1, 3)
		backed := m.options.ReconcileInterval << shift
		if backed > maxIdle {
			backed = maxIdle
		}
		if backed > delay {
			delay = backed
		}
	}
	if m.scheduleThrottled {
		cooldown := time.Until(m.nextScheduleAttempt)
		if cooldown < 10*time.Millisecond {
			cooldown = 10 * time.Millisecond
		}
		if cooldown < delay {
			delay = cooldown
		}
	}
	if m.nextDue != nil && m.schedulesInitialized {
		dueIn := time.Until(*m.nextDue)
		if dueIn < minimumScheduleRetry {
			dueIn = minimumScheduleRetry
		}
		if cooldown := time.Until(m.nextScheduleAttempt); dueIn < cooldown {
			dueIn = cooldown
		}
		if dueIn < delay {
			delay = dueIn
		}
	}
	return delay
}

func (m *Manager) rememberRuntime(run Run) error {
	if run.State != RunRunning {
		return nil
	}
	if _, exists := m.runtimeDeadlines[run.ID]; exists {
		return nil
	}
	limit, err := ScheduleRuntimeLimit(ScheduleRule{MaxRuntimeTicks: run.MaxRuntimeTicks})
	if err != nil {
		return fmt.Errorf("%w: invalid admitted runtime snapshot: %w", ErrInconsistent, err)
	}
	if limit > 0 {
		// time.Now retains its monotonic reading; UTC/database timestamps do
		// not. This origin is established once, before waiting for scan slots.
		m.runtimeDeadlines[run.ID] = time.Now().Add(limit)
	}
	return nil
}

func (m *Manager) enforceRuntime(ctx context.Context, run Run) (Run, error) {
	if !run.State.Active() || run.State == RunStopping {
		delete(m.runtimeDeadlines, run.ID)
		return run, nil
	}
	deadline, limited := m.runtimeDeadlines[run.ID]
	if !limited {
		if run.MaxRuntimeTicks != nil && *run.MaxRuntimeTicks != 0 {
			return Run{}, fmt.Errorf("%w: active limited run has no process runtime origin", ErrInconsistent)
		}
		return run, nil
	}
	if time.Now().Before(deadline) {
		return run, nil
	}
	stopped, err := m.store.SystemStopRun(ctx, run.ID, "max_runtime")
	if err == nil {
		delete(m.runtimeDeadlines, run.ID)
	}
	return stopped, err
}

// Admission and cancellation publish on the same coalesced channel as worker
// completion. Consume one hint after a pass so repeated cancellation cannot
// wake its own loop indefinitely. The bounded timer covers a concurrent worker
// notification coalesced with that hint, including a terminal-state race.
func consumeScanHint(updates <-chan struct{}) <-chan struct{} {
	select {
	case _, open := <-updates:
		if !open {
			return nil
		}
	default:
	}
	return updates
}

func (m *Manager) logRetry(err error) {
	if time.Since(m.lastErrorLog) < 5*time.Second {
		return
	}
	m.lastErrorLog = time.Now()
	m.options.Logger.Warn("Task coordination will retry", "error", err)
}

// Each pass examines at most BatchSize children or childless runs. Advancing
// through active children, including queued/running entries, prevents a large
// terminal prefix or a full first page of running scans from hiding later work.
// Active sets can shrink between pages; wrapping provides eventual coverage.
func (m *Manager) reconcile(ctx context.Context, shutdown bool) (bool, error) {
	return m.reconcilePass(ctx, shutdown, false)
}

func (m *Manager) reconcilePass(ctx context.Context, shutdown, ownerProbed bool) (bool, error) {
	idle, _, err := m.reconcilePassWithProgress(ctx, shutdown, ownerProbed)
	return idle, err
}

func (m *Manager) reconcilePassWithProgress(ctx context.Context, shutdown, ownerProbed bool) (bool, bool, error) {
	// Active workers and shutdown retain a fresh check before any result is
	// reaped. Only an idle pass may reuse scheduling's explicit observation;
	// an unobserved disconnect between phases is detected by the next probe.
	checked := !ownerProbed || shutdown || len(m.executions) != 0
	if checked {
		if err := m.checkOwnership(ctx); err != nil {
			return false, false, err
		}
	} else if !m.scans.Available() {
		return false, false, library.ErrUnavailable
	}
	if err := m.reapExecutions(ctx, shutdown); err != nil {
		return false, false, err
	}
	page, err := m.store.ListActiveRuns(ctx, Page{StartIndex: m.runOffset, Limit: m.options.BatchSize})
	if err != nil {
		return false, false, err
	}
	if page.TotalRecordCount == 0 {
		m.runOffset = 0
		clear(m.childOffsets)
		clear(m.runtimeDeadlines)
		return true, false, nil
	}
	if !checked {
		// A schedule or manual caller may have admitted durable work since
		// the earlier probe. Check again before coordinating those runs.
		if err := m.checkOwnership(ctx); err != nil {
			return false, false, err
		}
	}
	if len(page.Items) == 0 {
		m.runOffset = 0
		return false, false, nil
	}
	completedRun := false
	budget := m.options.BatchSize
	for index, listed := range page.Items {
		if budget == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return false, completedRun, err
		}
		m.runOffset = page.StartIndex + index + 1
		var run Run
		if shutdown {
			run, err = m.store.SystemStopRun(ctx, listed.ID, "shutdown")
		} else if listed.State == RunPending {
			run, err = m.store.BeginRun(ctx, listed.ID)
			if err == nil {
				err = m.rememberRuntime(run)
			}
		} else {
			run = listed
		}
		if err != nil {
			return false, completedRun, err
		}
		_, scanTask := library.TaskScanOptions(run.TaskKey)
		// Non-scan execution tasks atomically call refreshLockedRun on every child
		// progress, completion, yield, or stop transition, so rescanning all
		// children on every coordinator tick is unnecessary.
		if scanTask {
			run, err = m.store.RefreshRun(ctx, run.ID)
			if err != nil {
				return false, completedRun, err
			}
		}
		if !shutdown {
			run, err = m.enforceRuntime(ctx, run)
			if err != nil {
				return false, completedRun, err
			}
		}
		if !run.State.Active() {
			completedRun = true
			delete(m.childOffsets, run.ID)
			delete(m.runtimeDeadlines, run.ID)
			budget--
			continue
		}
		children, err := m.store.listDispatchableChildren(ctx, run.ID, Page{StartIndex: m.childOffsets[run.ID], Limit: budget})
		if err != nil {
			return false, completedRun, err
		}
		if len(children.Items) == 0 {
			m.childOffsets[run.ID] = 0
			budget--
		}
		queueFull, deferRun := false, false
		for childIndex, child := range children.Items {
			if err := ctx.Err(); err != nil {
				return false, completedRun, err
			}
			// Only waiting dispatch is deferred. A mixed page must still expose
			// queued/running children without an owned worker. Skipped waiting
			// children consume neither the pass budget nor a cursor advance.
			if deferRun && child.State == ChildWaiting {
				continue
			}
			budget--
			m.childOffsets[run.ID] = children.StartIndex + childIndex + 1
			err = nil
			if !shutdown {
				run, err = m.enforceRuntime(ctx, run)
				if err != nil {
					return false, completedRun, err
				}
				if !run.State.Active() {
					completedRun = true
					break
				}
			}
			if !scanTask {
				var disposition executionDisposition
				disposition, err = m.reconcileExecution(ctx, run, child, shutdown)
				queueFull = disposition == executionQueueFull
				deferRun = deferRun || disposition == executionDeferRun
			} else if shutdown || run.State == RunStopping {
				err = m.scans.CancelTaskScan(ctx, child.ID)
			} else if child.State == ChildWaiting {
				if !m.enter() {
					return false, completedRun, context.Canceled
				}
				var admission library.ScanAdmission
				admission, err = m.scans.AdmitTaskScan(ctx, child.ID)
				m.operations.Done()
				if err == nil {
					switch admission.Kind {
					case library.ScanAdmitted, library.ScanAlreadyOwned, library.ScanDuplicate, library.ScanSourceHeld:
						// A protected source leaves just this child waiting; do not
						// stop admitting unrelated libraries in the same run.
					case library.ScanQueueFull:
						queueFull = true
					default:
						return false, completedRun, fmt.Errorf("%w: scanner returned an unknown task admission outcome", ErrInconsistent)
					}
				}
			}
			if err != nil && !errors.Is(err, library.ErrTaskScanInactive) && !errors.Is(err, library.ErrNotFound) {
				return false, completedRun, err
			}
			if queueFull {
				break
			}
		}
		if int64(m.childOffsets[run.ID]) >= children.TotalRecordCount {
			m.childOffsets[run.ID] = 0
		}
		var refreshed Run
		if scanTask {
			refreshed, err = m.store.RefreshRun(ctx, run.ID)
		} else {
			refreshed, err = m.store.GetRun(ctx, run.ID)
		}
		if err != nil {
			return false, completedRun, err
		}
		if !refreshed.State.Active() {
			completedRun = true
			delete(m.childOffsets, run.ID)
			delete(m.runtimeDeadlines, run.ID)
		}
		if queueFull {
			break
		}
	}
	if int64(m.runOffset) >= page.TotalRecordCount {
		m.runOffset = 0
	}
	return false, completedRun, nil
}
