package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/bus"
)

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
	KindMetadataImport   = "metadata_import"
	KindMetadataExport   = "metadata_export"
	KindSubtitleExtract  = "subtitle_extract"
	KindMediaAnalysis    = "media_analysis"
	KindBlobGC           = "blob_gc"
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
	Fail(ctx context.Context, jobID int64, workerID string, errMsg string, retryAfter time.Duration) error
	ReclaimExpired(ctx context.Context) (int64, error)
}

// PrunableQueue is an optional extension implemented by queues that support
// deleting old finished (done/failed) job rows to keep storage bounded.
type PrunableQueue interface {
	PruneFinished(ctx context.Context, olderThan time.Duration) (int64, error)
}

const defaultFinishedRetention = 24 * time.Hour

// Handler executes a single claimed job.
type Handler func(ctx context.Context, job Job) error

// RunnerConfig controls the event-driven homogeneous background job runner.
type RunnerConfig struct {
	NodeID            string
	Concurrency       int
	LeaseDuration     time.Duration
	FallbackInterval  time.Duration // Long safety fallback only; primary wake is bus.TopicJobsWakeup.
	RetryBaseDelay    time.Duration
	FinishedRetention time.Duration // Retention for done/failed jobs; defaults to 24h when 0, disabled when < 0.
}

// Runner executes jobs claimed from Queue, waking immediately via bus.TopicJobsWakeup
// instead of high-frequency empty polling.
type Runner struct {
	queue    Queue
	eventBus bus.Bus
	cfg      RunnerConfig

	mu       sync.RWMutex
	handlers map[string]Handler

	wakeup chan struct{}
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewRunner constructs a distributed job runner for a homogeneous goby node.
func NewRunner(queue Queue, eventBus bus.Bus, cfg RunnerConfig) *Runner {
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
	if cfg.RetryBaseDelay <= 0 {
		cfg.RetryBaseDelay = 5 * time.Second
	}
	if cfg.FinishedRetention == 0 {
		cfg.FinishedRetention = defaultFinishedRetention
	}
	return &Runner{
		queue:    queue,
		eventBus: eventBus,
		cfg:      cfg,
		handlers: make(map[string]Handler),
		wakeup:   make(chan struct{}, 1),
	}
}

// Register binds a handler to a job kind.
func (r *Runner) Register(kind string, h Handler) {
	r.mu.Lock()
	r.handlers[kind] = h
	r.mu.Unlock()
}

// Enqueue persists a job and publishes a wakeup notification so an idle node
// claims it immediately without polling.
func (r *Runner) Enqueue(ctx context.Context, req EnqueueRequest) (int64, bool, error) {
	id, inserted, err := r.queue.Enqueue(ctx, req)
	if err != nil {
		return 0, false, err
	}
	if inserted {
		r.signalLocal()
		if r.eventBus != nil {
			_ = r.eventBus.Publish(ctx, bus.TopicJobsWakeup, map[string]any{"kind": req.Kind, "job_id": id})
		}
	}
	return id, inserted, nil
}

// Start begins claiming and executing jobs until Stop is called or ctx cancels.
func (r *Runner) Start(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel

	var unsub func()
	if r.eventBus != nil {
		unsub = r.eventBus.Subscribe(bus.TopicJobsWakeup, func(_ context.Context, _ bus.Event) {
			r.signalLocal()
		})
	}

	r.signalLocal()
	for i := 0; i < r.cfg.Concurrency; i++ {
		workerID := fmt.Sprintf("%s-w%d", r.cfg.NodeID, i)
		r.wg.Add(1)
		go r.workerLoop(runCtx, workerID)
	}

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		<-runCtx.Done()
		if unsub != nil {
			unsub()
		}
	}()
}

// Stop gracefully stops claiming new jobs and waits for in-flight handlers to finish.
func (r *Runner) Stop() {
	if r.cancel != nil {
		r.cancel()
	}
	r.wg.Wait()
}

func (r *Runner) signalLocal() {
	select {
	case r.wakeup <- struct{}{}:
	default:
	}
}

func (r *Runner) registeredKinds() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	kinds := make([]string, 0, len(r.handlers))
	for k := range r.handlers {
		kinds = append(kinds, k)
	}
	return kinds
}

func (r *Runner) lookupHandler(kind string) (Handler, bool) {
	r.mu.RLock()
	h, ok := r.handlers[kind]
	r.mu.RUnlock()
	return h, ok
}

func (r *Runner) workerLoop(ctx context.Context, workerID string) {
	defer r.wg.Done()
	timer := time.NewTimer(r.cfg.FallbackInterval)
	defer timer.Stop()

	for {
		if ctx.Err() != nil {
			return
		}
		kinds := r.registeredKinds()
		if len(kinds) > 0 {
			job, err := r.queue.ClaimNext(ctx, workerID, kinds, r.cfg.LeaseDuration)
			if err == nil && job != nil {
				r.executeOne(ctx, workerID, *job)
				continue
			}
		}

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
			_, _ = r.queue.ReclaimExpired(ctx)
			if r.cfg.FinishedRetention > 0 {
				if pq, ok := r.queue.(PrunableQueue); ok {
					_, _ = pq.PruneFinished(ctx, r.cfg.FinishedRetention)
				}
			}
		}
	}
}

func (r *Runner) executeOne(ctx context.Context, workerID string, job Job) {
	h, ok := r.lookupHandler(job.Kind)
	if !ok {
		_ = r.queue.Fail(ctx, job.ID, workerID, "unregistered job kind", r.cfg.RetryBaseDelay)
		return
	}

	// Keep lease alive in background while handler runs.
	leaseCtx, stopLease := context.WithCancel(ctx)
	renewInterval := r.cfg.LeaseDuration / 3
	if renewInterval < 50*time.Millisecond {
		renewInterval = 50 * time.Millisecond
	}
	var renewWG sync.WaitGroup
	renewWG.Add(1)
	go func() {
		defer renewWG.Done()
		tk := time.NewTicker(renewInterval)
		defer tk.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return
			case <-tk.C:
				_ = r.queue.ExtendLease(ctx, job.ID, workerID, r.cfg.LeaseDuration)
			}
		}
	}()

	err := h(ctx, job)
	stopLease()
	renewWG.Wait()

	if err == nil {
		_ = r.queue.Complete(ctx, job.ID, workerID)
		return
	}
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return
	}
	backoff := r.cfg.RetryBaseDelay * time.Duration(1<<min(job.Attempts, 5))
	_ = r.queue.Fail(ctx, job.ID, workerID, err.Error(), backoff)
}
