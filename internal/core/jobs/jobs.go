package jobs

import (
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// ErrLeaseLost is returned by Queue.ExtendLease, Queue.Complete, and Queue.Fail
// when the calling worker no longer owns the active lease on the job.
var ErrLeaseLost = errors.New("jobs: lease lost")

// ErrPermanent marks a deterministic, non-retryable job failure so Runner
// immediately transitions the job to StateFailed instead of scheduling future
// wake-up retries against sleeping media storage.
var ErrPermanent = errors.New("jobs: permanent failure")

// NoRetry is passed to Queue.Fail to mark a job permanently failed regardless
// of remaining attempts.
const NoRetry = time.Duration(-1)

// PermanentError wraps err with ErrPermanent so Runner marks the job failed
// immediately without scheduling retries.
func PermanentError(err error) error {
	if err == nil || errors.Is(err, ErrPermanent) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrPermanent, err)
}

// JobState represents the persisted lifecycle state of a distributed background job.
type JobState string

const (
	StateQueued  JobState = "queued"
	StateRunning JobState = "running"
	StateDone    JobState = "done"
	StateFailed  JobState = "failed"
)

// Common job kinds across homogeneous goby nodes.
const (
	KindLibraryScan      = "library_scan"
	KindAssetLocalIngest = "asset_local_ingest"
	KindSidecarImport    = "sidecar_import"
	KindMetadataScrape   = "metadata_scrape"
	KindSubtitleExtract  = "subtitle_extract"
	KindProbeMedia       = "probe_media"
	KindMediaAnalysis    = "media_analysis"
)

// Job represents one unit of work claimed via PostgreSQL FOR UPDATE SKIP LOCKED.
type Job struct {
	ID          int64
	Kind        string
	ResourceKey string
	Priority    int16
	State       JobState
	Payload     json.RawMessage
	Attempts    int
	MaxAttempts int
	RunAfter    time.Time
	LeaseOwner  string
	LeaseUntil  time.Time
	LastError   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// EnqueueRequest describes a deduplicated job submission.
type EnqueueRequest struct {
	Kind        string
	ResourceKey string
	Priority    int16
	Payload     any
	MaxAttempts int
	RunAfter    time.Time
}

// Queue persists and claims distributed jobs across homogeneous goby nodes.
type Queue interface {
	Enqueue(ctx context.Context, req EnqueueRequest) (int64, bool, error)
	ClaimNext(ctx context.Context, workerID string, kinds []string, lease time.Duration) (*Job, error)
	ExtendLease(ctx context.Context, jobID int64, workerID string, lease time.Duration) error
	Complete(ctx context.Context, jobID int64, workerID string) error
	CompleteWithResult(ctx context.Context, jobID int64, workerID string, result json.RawMessage) error
	Release(ctx context.Context, jobID int64, workerID string) error
	Fail(ctx context.Context, jobID int64, workerID string, errMsg string, retryAfter time.Duration) error
	ReclaimExpired(ctx context.Context) (int64, error)
	ListRecent(ctx context.Context, limit int, state JobState, kind string) ([]Job, error)
	CountByState(ctx context.Context) (queued, running, failed int64, err error)
}

// PrunableQueue is an optional extension implemented by queues that support
// deleting old finished (done/failed) job rows to keep storage bounded.
type PrunableQueue interface {
	PruneFinished(ctx context.Context, olderThan time.Duration) (int64, error)
}

// BootRecoverableQueue is an optional extension implemented by single-node
// persistent queues that immediately reset orphaned running jobs back to queued
// on process startup instead of waiting for lease expiry.
type BootRecoverableQueue interface {
	ResetRunningJobs(ctx context.Context) (int64, error)
}

const defaultFinishedRetention = time.Hour

// shutdownReleaseTimeout bounds final Complete/Release calls during Runner.Stop.
var shutdownReleaseTimeout = 5 * time.Second

// Handler executes a single claimed job.
type Handler func(ctx context.Context, job Job) error

// ResultHandler returns a replacement payload for atomic publication on success.
// Nil preserves the original input. Failed attempts never publish a result.
type ResultHandler func(ctx context.Context, job Job) (json.RawMessage, error)

// RunnerConfig controls the event-driven homogeneous background job runner.
type RunnerConfig struct {
	// AcceptKind restricts claims, never enqueues; other roles share the durable queue.
	AcceptKind func(string) bool
	// ClaimLimit is sampled before taking a lease. Returning <= 0 pauses new claims.
	ClaimLimit  func(int) int
	NodeID      string
	Concurrency int
	// PlaybackPressure is sampled before claiming work, never while holding
	// a queue lease. Under contention let one job make forward progress.
	PlaybackPressure    func() bool
	LeaseDuration       time.Duration
	FallbackInterval    time.Duration // Long safety fallback only; primary wake is Runner.Wake().
	MaintenanceInterval time.Duration // Interval for the single maintenance loop; defaults to FallbackInterval.
	RetryBaseDelay      time.Duration
	FinishedRetention   time.Duration // Retention for done/failed jobs; defaults to 1h when 0, disabled when < 0.
	Logger              *slog.Logger
}

// Runner executes jobs claimed from Queue, waking immediately via Wake()
// instead of high-frequency empty polling.
type Runner struct {
	queue Queue
	cfg   RunnerConfig

	mu       sync.RWMutex
	handlers map[string]ResultHandler

	hooksMu   sync.RWMutex
	onChanged []func()

	claiming atomic.Int32 // workers in ClaimNext or executing a job
	wakeup   chan struct{}
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// NewRunner constructs a background job runner for a single-instance goby node.
func NewRunner(queue Queue, cfg RunnerConfig) *Runner {
	if cfg.NodeID == "" {
		cfg.NodeID = "goby-node"
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 2
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 2 * time.Minute
	}
	if cfg.FallbackInterval <= 0 {
		cfg.FallbackInterval = 30 * time.Second
	}
	if cfg.MaintenanceInterval <= 0 {
		cfg.MaintenanceInterval = cfg.FallbackInterval
	}
	if cfg.RetryBaseDelay <= 0 {
		cfg.RetryBaseDelay = 5 * time.Second
	}
	if cfg.FinishedRetention == 0 {
		cfg.FinishedRetention = defaultFinishedRetention
	}
	return &Runner{
		queue:    queue,
		cfg:      cfg,
		handlers: make(map[string]ResultHandler),
		wakeup:   make(chan struct{}, cfg.Concurrency),
	}
}

// OnChanged registers a callback invoked whenever jobs are enqueued, reclaimed,
// released, or Wake is called.
func (r *Runner) OnChanged(fn func()) {
	if r == nil || fn == nil {
		return
	}
	r.hooksMu.Lock()
	r.onChanged = append(r.onChanged, fn)
	r.hooksMu.Unlock()
}

// Wake non-blockingly signals idle workers and invokes registered onChanged callbacks.
func (r *Runner) Wake() {
	if r == nil {
		return
	}
	r.signalAll()
	r.emitChanged()
}

func (r *Runner) emitChanged() {
	r.hooksMu.RLock()
	hooks := slices.Clone(r.onChanged)
	r.hooksMu.RUnlock()
	for _, fn := range hooks {
		fn()
	}
}

// Register binds a handler to a job kind.
func (r *Runner) Register(kind string, h Handler) {
	r.RegisterResult(kind, func(ctx context.Context, job Job) (json.RawMessage, error) {
		return nil, h(ctx, job)
	})
}

func (r *Runner) RegisterResult(kind string, h ResultHandler) {
	r.mu.Lock()
	r.handlers[kind] = h
	r.mu.Unlock()
}

// ListRecent returns recent jobs from the underlying queue, optionally filtered
// by state and/or kind, ordered most-recently-updated first.
func (r *Runner) ListRecent(ctx context.Context, limit int, state JobState, kind string) ([]Job, error) {
	if r == nil || r.queue == nil {
		return nil, errors.New("jobs: nil queue")
	}
	return r.queue.ListRecent(ctx, limit, state, kind)
}

// Enqueue persists a job and publishes a wakeup notification so an idle node
// claims it immediately without polling.
func (r *Runner) Enqueue(ctx context.Context, req EnqueueRequest) (int64, bool, error) {
	if r == nil || r.queue == nil {
		return 0, false, errors.New("jobs: nil queue")
	}
	id, inserted, err := r.queue.Enqueue(ctx, req)
	if err != nil {
		return 0, false, err
	}
	if inserted {
		r.signalLocalN(1)
		r.emitChanged()
	}
	return id, inserted, nil
}

// EnqueueBatch persists a slice of deduplicated jobs and wakes up to inserted
// idle workers in parallel.
func (r *Runner) EnqueueBatch(ctx context.Context, reqs []EnqueueRequest) (int, error) {
	if len(reqs) == 0 {
		return 0, nil
	}
	if r == nil || r.queue == nil {
		return 0, errors.New("jobs: nil queue")
	}
	var (
		inserted int
		err      error
	)
	if be, ok := r.queue.(BatchEnqueuer); ok {
		inserted, err = be.EnqueueBatch(ctx, reqs)
	} else {
		for _, req := range reqs {
			_, ok, e := r.queue.Enqueue(ctx, req)
			if e != nil {
				err = e
				break
			}
			if ok {
				inserted++
			}
		}
	}
	if err != nil {
		return inserted, err
	}
	if inserted > 0 {
		r.signalLocalN(inserted)
		r.emitChanged()
	}
	return inserted, nil
}

// Start begins claiming and executing jobs until Stop is called or ctx cancels.
func (r *Runner) Start(ctx context.Context) {
	if r == nil || r.queue == nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel

	// Single-node boot recovery: immediately requeue any orphaned running jobs
	// left behind by a prior ungraceful process termination.
	if rq, ok := r.queue.(BootRecoverableQueue); ok {
		reset, err := rq.ResetRunningJobs(runCtx)
		if err != nil && runCtx.Err() == nil {
			r.logWarn("jobs: boot reset running jobs failed", "node_id", r.cfg.NodeID, "err", err)
		} else if reset > 0 {
			r.emitChanged()
		}
	}

	r.signalAll()
	for i := 0; i < r.cfg.Concurrency; i++ {
		// A restarted process can overlap an expired worker with the same
		// configured node and slot. Give each worker lifetime a unique owner.
		workerID := fmt.Sprintf("%s-w%d-%s", r.cfg.NodeID, i, crand.Text())
		r.wg.Add(1)
		go r.workerLoop(runCtx, workerID)
	}

	r.wg.Add(1)
	go r.maintenanceLoop(runCtx)
}

// Stop gracefully stops claiming new jobs, halts maintenance, and waits for
// in-flight handlers to finish.
func (r *Runner) Stop() {
	if r.cancel != nil {
		r.cancel()
	}
	r.wg.Wait()
}

func (r *Runner) signalLocalN(n int) {
	if n <= 0 {
		return
	}
	if n > r.cfg.Concurrency {
		n = r.cfg.Concurrency
	}
	for i := 0; i < n; i++ {
		select {
		case r.wakeup <- struct{}{}:
		default:
			return
		}
	}
}

func (r *Runner) signalAll() {
	r.signalLocalN(r.cfg.Concurrency)
}

func (r *Runner) logWarn(msg string, args ...any) {
	if r.cfg.Logger != nil {
		r.cfg.Logger.Warn(msg, args...)
	}
}

func (r *Runner) registeredKinds() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	kinds := make([]string, 0, len(r.handlers))
	for k := range r.handlers {
		if r.cfg.AcceptKind != nil && !r.cfg.AcceptKind(k) {
			continue
		}
		kinds = append(kinds, k)
	}
	return kinds
}

func (r *Runner) lookupHandler(kind string) (ResultHandler, bool) {
	r.mu.RLock()
	h, ok := r.handlers[kind]
	r.mu.RUnlock()
	return h, ok
}

func (r *Runner) jitteredInterval(base time.Duration) time.Duration {
	if base <= 0 {
		return time.Second
	}
	// Apply +-12.5% jitter so peer nodes do not synchronize maintenance sweeps.
	spread := base / 4
	if spread <= 0 {
		return base
	}
	offset := time.Duration(rand.Int64N(int64(spread))) - spread/2
	d := base + offset
	if d < time.Millisecond {
		return time.Millisecond
	}
	return d
}

// maintenanceLoop runs a single periodic ReclaimExpired + PruneFinished loop per Runner
// rather than multiplying maintenance sweeps across every worker goroutine.
func (r *Runner) maintenanceLoop(ctx context.Context) {
	defer r.wg.Done()
	timer := time.NewTimer(r.jitteredInterval(r.cfg.MaintenanceInterval))
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			reclaimed, err := r.queue.ReclaimExpired(ctx)
			if err != nil && ctx.Err() == nil {
				r.logWarn("jobs: reclaim expired leases failed", "node_id", r.cfg.NodeID, "err", err)
			} else if reclaimed > 0 {
				r.signalLocalN(int(reclaimed))
				r.emitChanged()
			}

			if r.cfg.FinishedRetention > 0 {
				if pq, ok := r.queue.(PrunableQueue); ok {
					const maxPruneBatchesPerTick = 4
					for range maxPruneBatchesPerTick {
						pruned, err := pq.PruneFinished(ctx, r.cfg.FinishedRetention)
						if err != nil {
							if ctx.Err() == nil {
								r.logWarn("jobs: prune finished jobs failed", "node_id", r.cfg.NodeID, "err", err)
							}
							break
						}
						if pruned < maintenanceBatchLimit {
							break
						}
					}
				}
			}

			timer.Reset(r.jitteredInterval(r.cfg.MaintenanceInterval))
		}
	}
}

func (r *Runner) reserveClaim() bool {
	limit := r.cfg.Concurrency
	if r.cfg.ClaimLimit != nil {
		limit = min(limit, r.cfg.ClaimLimit(limit))
	}
	if r.cfg.PlaybackPressure != nil && r.cfg.PlaybackPressure() {
		limit = min(limit, 1)
	}
	if limit <= 0 {
		return false
	}
	for {
		active := r.claiming.Load()
		if int(active) >= limit {
			return false
		}
		if r.claiming.CompareAndSwap(active, active+1) {
			return true
		}
	}
}

func (r *Runner) workerLoop(ctx context.Context, workerID string) {
	defer r.wg.Done()
	timer := time.NewTimer(r.cfg.FallbackInterval)
	defer timer.Stop()

	for {
		if ctx.Err() != nil {
			return
		}
		// Count the claim itself so simultaneous wakeups cannot all see an
		// idle runner. Never cancel an existing job or hold a lease to wait.
		if !r.reserveClaim() {
			// Ignore further wakeups while yielding. The active worker drains
			// the queue; retry even if no new enqueue arrives after recovery.
			timer.Reset(250 * time.Millisecond)
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				continue
			}
		}
		kinds := r.registeredKinds()
		if len(kinds) > 0 {
			job, err := r.queue.ClaimNext(ctx, workerID, kinds, r.cfg.LeaseDuration)
			if err != nil {
				if ctx.Err() == nil {
					r.logWarn("jobs: claim next job failed", "node_id", r.cfg.NodeID, "worker_id", workerID, "err", err)
				}
			} else if job != nil {
				// Cascade-wake another idle worker in case more jobs are queued.
				r.signalLocalN(1)
				r.executeOne(ctx, workerID, *job)
				r.claiming.Add(-1)
				continue
			}
		}
		r.claiming.Add(-1)

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(r.cfg.FallbackInterval)

		select {
		case <-ctx.Done():
			return
		case <-r.wakeup:
		case <-timer.C:
		}
	}
}

func (r *Runner) executeOne(ctx context.Context, workerID string, job Job) {
	h, ok := r.lookupHandler(job.Kind)
	if !ok {
		if fErr := r.queue.Fail(ctx, job.ID, workerID, "unregistered job kind", r.cfg.RetryBaseDelay); fErr != nil && !errors.Is(fErr, ErrLeaseLost) {
			r.logWarn("jobs: fail unregistered job error", "job_id", job.ID, "worker_id", workerID, "err", fErr)
		}
		return
	}

	// Derive a cancellable jobCtx so lease loss immediately aborts the handler
	// instead of permitting split-brain duplicate execution.
	jobCtx, cancelJob := context.WithCancel(ctx)
	defer cancelJob()

	leaseCtx, stopLease := context.WithCancel(ctx)
	renewInterval := r.cfg.LeaseDuration / 3
	if renewInterval < 10*time.Millisecond {
		renewInterval = 10 * time.Millisecond
	}

	// Arm a lazy lease-renewal timer instead of eagerly spawning a goroutine for
	// every job: short jobs completing within renewInterval allocate zero
	// renewal goroutines and issue zero ExtendLease round-trips.
	var (
		renewMu   sync.Mutex
		stopped   bool
		timer     *time.Timer
		leaseLost atomic.Bool
	)
	var renew func()
	renew = func() {
		renewMu.Lock()
		defer renewMu.Unlock()
		if stopped || leaseCtx.Err() != nil {
			return
		}
		if err := r.queue.ExtendLease(leaseCtx, job.ID, workerID, r.cfg.LeaseDuration); err != nil {
			if leaseCtx.Err() != nil {
				return
			}
			leaseLost.Store(true)
			r.logWarn("jobs: lease renewal failed; canceling in-flight job",
				"job_id", job.ID, "kind", job.Kind, "worker_id", workerID, "err", err)
			cancelJob()
			return
		}
		if !stopped && leaseCtx.Err() == nil {
			timer.Reset(renewInterval)
		}
	}
	renewMu.Lock()
	timer = time.AfterFunc(renewInterval, renew)
	renewMu.Unlock()

	result, err := h(jobCtx, job)
	stopLease()
	if !timer.Stop() {
		renewMu.Lock()
		stopped = true
		timer.Stop()
		renewMu.Unlock()
	}

	if leaseLost.Load() {
		return
	}
	if err == nil {
		compCtx := ctx
		var compCancel context.CancelFunc
		if ctx.Err() != nil {
			compCtx, compCancel = context.WithTimeout(context.Background(), shutdownReleaseTimeout)
		}
		var cErr error
		if result == nil {
			cErr = r.queue.Complete(compCtx, job.ID, workerID)
		} else {
			cErr = r.queue.CompleteWithResult(compCtx, job.ID, workerID, result)
		}
		if cErr != nil {
			r.logWarn("jobs: complete job failed", "job_id", job.ID, "kind", job.Kind, "worker_id", workerID, "err", cErr)
		}
		if compCancel != nil {
			compCancel()
		}
		return
	}
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, ctx.Err())) {
		relCtx, relCancel := context.WithTimeout(context.Background(), shutdownReleaseTimeout)
		if rErr := r.queue.Release(relCtx, job.ID, workerID); rErr != nil {
			if !errors.Is(rErr, ErrLeaseLost) {
				r.logWarn("jobs: release job on shutdown failed", "job_id", job.ID, "kind", job.Kind, "worker_id", workerID, "err", rErr)
			}
		} else {
			r.Wake()
		}
		relCancel()
		return
	}
	backoff := r.cfg.RetryBaseDelay * time.Duration(1<<min(job.Attempts, 5))
	if errors.Is(err, ErrPermanent) {
		backoff = NoRetry
	}
	if fErr := r.queue.Fail(ctx, job.ID, workerID, err.Error(), backoff); fErr != nil && !errors.Is(fErr, ErrLeaseLost) {
		r.logWarn("jobs: fail job error", "job_id", job.ID, "kind", job.Kind, "worker_id", workerID, "err", fErr)
	}
}
