package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestRunnerEventDrivenWakeupAndDedup(t *testing.T) {
	q := NewPGQueue(pgtest.Open(t))

	// Very long fallback proves wakeup comes from Runner.Wake(), not polling.
	r := NewRunner(q, RunnerConfig{
		NodeID:           "node-a",
		Concurrency:      2,
		LeaseDuration:    time.Second,
		FallbackInterval: time.Hour,
		RetryBaseDelay:   10 * time.Millisecond,
	})

	doneCh := make(chan int64, 4)
	var attempts atomic.Int32
	r.Register(KindLibraryScan, func(_ context.Context, j Job) error {
		if attempts.Add(1) == 1 {
			return errors.New("transient error")
		}
		doneCh <- j.ID
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Enqueue and verify queued dedup before starting workers so id1 stays queued
	// for the duplicate check (running jobs deliberately allow 1 queued follow-up).
	id1, ok1, err := r.Enqueue(ctx, EnqueueRequest{
		Kind:        KindLibraryScan,
		ResourceKey: "lib:1",
		MaxAttempts: 3,
	})
	if err != nil || !ok1 || id1 <= 0 {
		t.Fatalf("Enqueue 1: id=%d ok=%v err=%v", id1, ok1, err)
	}
	// Duplicate queued job for same (kind, resource_key) must deduplicate.
	_, ok2, err := r.Enqueue(ctx, EnqueueRequest{
		Kind:        KindLibraryScan,
		ResourceKey: "lib:1",
	})
	if err != nil || ok2 {
		t.Fatalf("expected dedup ok2=false, got ok2=%v err=%v", ok2, err)
	}

	r.Start(ctx)
	defer r.Stop()

	// Wait deterministically for the first failed attempt to be persisted back
	// to queued state in PG, then wake after the 10ms retry delay.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		recent, err := q.ListRecent(ctx, 5, StateQueued, KindLibraryScan)
		if err == nil && len(recent) == 1 && recent[0].ID == id1 && recent[0].Attempts >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(25 * time.Millisecond)
	r.Wake()

	select {
	case got := <-doneCh:
		if got != id1 {
			t.Fatalf("got job %d, want %d", got, id1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job completion")
	}
}

func TestPGQueuePruneFinished(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	q := NewPGQueue(pool)

	// Create 5 jobs: old done, old failed, recent done, old queued, old running.
	idOldDone, _, _ := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "old-done"})
	idOldFailed, _, _ := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "old-failed", MaxAttempts: 1})
	idRecentDone, _, _ := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "recent-done"})
	idOldQueued, _, _ := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "old-queued"})
	idOldRunning, _, _ := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "old-running"})

	// Drive transitions for done, failed, and running.
	for i := 0; i < 4; i++ {
		j, err := q.ClaimNext(ctx, "w1", []string{KindLibraryScan}, time.Minute)
		if err != nil || j == nil {
			t.Fatalf("ClaimNext %d: j=%v err=%v", i, j, err)
		}
		switch j.ID {
		case idOldDone, idRecentDone:
			_ = q.Complete(ctx, j.ID, "w1")
		case idOldFailed:
			_ = q.Fail(ctx, j.ID, "w1", "fatal", time.Second)
		case idOldQueued:
			// Requeue by failing with MaxAttempts=5 and RunAfter=0.
			_ = q.Fail(ctx, j.ID, "w1", "retry", 0)
		}
	}
	// Claim the remaining job (idOldRunning) and keep it running.
	jRun, err := q.ClaimNext(ctx, "w1", []string{KindLibraryScan}, time.Minute)
	if err != nil || jRun == nil {
		t.Fatalf("ClaimNext running: j=%v err=%v", jRun, err)
	}
	if jRun.ID != idOldRunning {
		// If idOldQueued was claimed first because RunAfter<=now, claim one more.
		_ = q.Fail(ctx, jRun.ID, "w1", "retry", time.Hour)
		jRun, err = q.ClaimNext(ctx, "w1", []string{KindLibraryScan}, time.Minute)
		if err != nil || jRun == nil || jRun.ID != idOldRunning {
			t.Fatalf("expected to claim idOldRunning=%d, got %+v err=%v", idOldRunning, jRun, err)
		}
	}

	// Age selected jobs beyond retention cutoff.
	if _, err := pool.Exec(ctx,
		`UPDATE jobs SET updated_at = now() - interval '48 hours' WHERE id = ANY($1::bigint[])`,
		[]int64{idOldDone, idOldFailed, idOldQueued, idOldRunning},
	); err != nil {
		t.Fatalf("age jobs: %v", err)
	}

	pruned, err := q.PruneFinished(ctx, 24*time.Hour)
	if err != nil {
		t.Fatalf("PruneFinished: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("PruneFinished = %d, want 2", pruned)
	}

	rows, err := pool.Query(ctx, `SELECT id FROM jobs`)
	if err != nil {
		t.Fatalf("query jobs: %v", err)
	}
	defer rows.Close()
	remaining := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan job id: %v", err)
		}
		remaining[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows jobs: %v", err)
	}
	if remaining[idOldDone] {
		t.Error("old done job was not pruned")
	}
	if remaining[idOldFailed] {
		t.Error("old failed job was not pruned")
	}
	if !remaining[idRecentDone] {
		t.Error("recent done job was unexpectedly pruned")
	}
	if !remaining[idOldQueued] {
		t.Error("old queued job was unexpectedly pruned")
	}
	if !remaining[idOldRunning] {
		t.Error("old running job was unexpectedly pruned")
	}
}

func TestRunnerPeriodicPruneFinished(t *testing.T) {
	pool := pgtest.Open(t)
	q := NewPGQueue(pool)

	// Default retention should be 24h when omitted.
	defaultRunner := NewRunner(q, RunnerConfig{NodeID: "node-default"})
	if defaultRunner.cfg.FinishedRetention != time.Hour {
		t.Fatalf("default FinishedRetention = %v, want 1h", defaultRunner.cfg.FinishedRetention)
	}

	r := NewRunner(q, RunnerConfig{
		NodeID:            "node-prune",
		Concurrency:       1,
		LeaseDuration:     time.Second,
		FallbackInterval:  15 * time.Millisecond,
		RetryBaseDelay:    10 * time.Millisecond,
		FinishedRetention: 10 * time.Millisecond,
	})

	doneCh := make(chan int64, 1)
	r.Register(KindLibraryScan, func(_ context.Context, j Job) error {
		doneCh <- j.ID
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Start(ctx)
	defer r.Stop()

	id, ok, err := r.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:prune"})
	if err != nil || !ok {
		t.Fatalf("Enqueue: ok=%v err=%v", ok, err)
	}
	select {
	case <-doneCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for job completion")
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE id = $1)`, id).Scan(&exists); err != nil {
			t.Fatalf("check job exists: %v", err)
		}
		if !exists {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("finished job %d was not pruned by runner periodic ticker", id)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunnerLeaseLossCancelsJobContext(t *testing.T) {
	pool := pgtest.Open(t)
	q := NewPGQueue(pool)

	r := NewRunner(q, RunnerConfig{
		NodeID:           "node-lease",
		Concurrency:      1,
		LeaseDuration:    45 * time.Millisecond, // renew every 15ms
		FallbackInterval: time.Hour,
		RetryBaseDelay:   10 * time.Millisecond,
	})

	startedCh := make(chan int64, 1)
	canceledCh := make(chan struct{}, 1)
	r.Register(KindMediaAnalysis, func(jobCtx context.Context, j Job) error {
		startedCh <- j.ID
		<-jobCtx.Done()
		canceledCh <- struct{}{}
		return jobCtx.Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Start(ctx)
	defer r.Stop()

	id, ok, err := r.Enqueue(ctx, EnqueueRequest{
		Kind:        KindMediaAnalysis,
		ResourceKey: "asset:42",
	})
	if err != nil || !ok {
		t.Fatalf("Enqueue: ok=%v err=%v", ok, err)
	}

	select {
	case gotID := <-startedCh:
		if gotID != id {
			t.Fatalf("started job %d, want %d", gotID, id)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for job start")
	}

	// Simulate lease loss: another node took ownership of the running job.
	var owner string
	if err := pool.QueryRow(ctx, `SELECT lease_owner FROM jobs WHERE id = $1`, id).Scan(&owner); err != nil {
		t.Fatalf("read lease_owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE jobs SET lease_owner = 'other-node-w0', lease_until = now() + interval '1 minute' WHERE id = $1`, id); err != nil {
		t.Fatalf("take over lease: %v", err)
	}

	// Next lease renewal tick must observe ErrLeaseLost and cancel jobCtx immediately.
	select {
	case <-canceledCh:
	case <-time.After(time.Second):
		t.Fatal("jobCtx was not canceled after lease loss")
	}

	// Verify PGQueue returns ErrLeaseLost to the displaced worker and preserves new owner's state.
	if err := q.ExtendLease(ctx, id, owner, time.Second); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("ExtendLease(displaced worker) = %v, want ErrLeaseLost", err)
	}
	if err := q.Complete(ctx, id, owner); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Complete(displaced worker) = %v, want ErrLeaseLost", err)
	}
	if err := q.Fail(ctx, id, owner, "err", time.Second); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Fail(displaced worker) = %v, want ErrLeaseLost", err)
	}

	var gotState JobState
	var gotOwner string
	if err := pool.QueryRow(ctx, `SELECT state, lease_owner FROM jobs WHERE id = $1`, id).Scan(&gotState, &gotOwner); err != nil {
		t.Fatalf("read final job state: %v", err)
	}
	if gotState != StateRunning || gotOwner != "other-node-w0" {
		t.Fatalf("job state/owner mutated after lease loss: state=%q owner=%q", gotState, gotOwner)
	}
}

type countingQueue struct {
	*PGQueue
	reclaimCalls atomic.Int64
	pruneCalls   atomic.Int64
}

func (c *countingQueue) ReclaimExpired(ctx context.Context) (int64, error) {
	c.reclaimCalls.Add(1)
	return c.PGQueue.ReclaimExpired(ctx)
}

func (c *countingQueue) PruneFinished(ctx context.Context, olderThan time.Duration) (int64, error) {
	c.pruneCalls.Add(1)
	return c.PGQueue.PruneFinished(ctx, olderThan)
}

func TestRunnerSingleMaintenanceLoop(t *testing.T) {
	cq := &countingQueue{PGQueue: NewPGQueue(pgtest.Open(t))}

	// High worker concurrency (8) with short maintenance interval (25ms):
	// previously 8 workers would each call Reclaim/Prune every 25ms (~32 calls in 110ms).
	// With a single dedicated maintenance loop, we expect ~4 calls, far below 8x.
	r := NewRunner(cq, RunnerConfig{
		NodeID:              "node-maint",
		Concurrency:         8,
		LeaseDuration:       time.Second,
		FallbackInterval:    25 * time.Millisecond,
		MaintenanceInterval: 25 * time.Millisecond,
		FinishedRetention:   time.Hour,
	})
	r.Register(KindLibraryScan, func(_ context.Context, _ Job) error { return nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Start(ctx)

	time.Sleep(120 * time.Millisecond)
	r.Stop()

	reclaims := cq.reclaimCalls.Load()
	prunes := cq.pruneCalls.Load()
	if reclaims < 2 {
		t.Fatalf("expected >= 2 ReclaimExpired calls from maintenance loop, got %d", reclaims)
	}
	if prunes < 2 {
		t.Fatalf("expected >= 2 PruneFinished calls from maintenance loop, got %d", prunes)
	}
	// 120ms / 25ms ~= 4-5 ticks with +-12.5% jitter; 8 workers would have produced ~32-40 calls.
	if reclaims > 10 || prunes > 10 {
		t.Fatalf("too many maintenance sweeps (reclaims=%d prunes=%d); expected single maintenance loop, not per-worker sweeps", reclaims, prunes)
	}

	// Ensure Stop halted the maintenance loop completely.
	time.Sleep(60 * time.Millisecond)
	if cq.reclaimCalls.Load() != reclaims || cq.pruneCalls.Load() != prunes {
		t.Fatalf("maintenance loop continued running after Stop()")
	}
}

func TestRunnerParallelWorkerWakeupOnBatchEnqueue(t *testing.T) {
	const workers = 4

	runCase := func(t *testing.T, useDirectWake bool) {
		q := NewPGQueue(pgtest.Open(t))

		// Huge FallbackInterval guarantees workers only wake via parallel wakeup signals.
		r := NewRunner(q, RunnerConfig{
			NodeID:           "node-parallel",
			Concurrency:      workers,
			LeaseDuration:    2 * time.Second,
			FallbackInterval: time.Hour,
		})

		var inFlight atomic.Int32
		allRunning := make(chan struct{})
		release := make(chan struct{})
		var completed atomic.Int32

		r.Register(KindMetadataScrape, func(ctx context.Context, _ Job) error {
			if inFlight.Add(1) == workers {
				close(allRunning)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			completed.Add(1)
			return nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.Start(ctx)
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
			r.Stop()
		}()

		// Give workers a moment to settle into idle sleep on <-r.wakeup.
		time.Sleep(25 * time.Millisecond)

		reqs := make([]EnqueueRequest, workers)
		for i := 0; i < workers; i++ {
			reqs[i] = EnqueueRequest{
				Kind:        KindMetadataScrape,
				ResourceKey: fmt.Sprintf("item:%d", i+1),
			}
		}

		if useDirectWake {
			// Simulate Scanner inserting a batch into PGQueue and invoking Runner.Wake().
			inserted, err := q.EnqueueBatch(ctx, reqs)
			if err != nil || inserted != workers {
				t.Fatalf("q.EnqueueBatch: inserted=%d err=%v", inserted, err)
			}
			r.Wake()
		} else {
			inserted, err := r.EnqueueBatch(ctx, reqs)
			if err != nil || inserted != workers {
				t.Fatalf("r.EnqueueBatch: inserted=%d err=%v", inserted, err)
			}
		}

		select {
		case <-allRunning:
		case <-time.After(time.Second):
			t.Fatalf("only %d/%d workers woke up in parallel on batch enqueue", inFlight.Load(), workers)
		}

		close(release)
		deadline := time.Now().Add(time.Second)
		for completed.Load() < workers && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if completed.Load() != workers {
			t.Fatalf("completed = %d, want %d", completed.Load(), workers)
		}
	}

	t.Run("runner_enqueue_batch", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("direct_wake", func(t *testing.T) {
		runCase(t, true)
	})
}

func TestPGQueueListRecentFiltersAndOrdering(t *testing.T) {
	ctx := context.Background()
	q := NewPGQueue(pgtest.Open(t))
	r := NewRunner(q, RunnerConfig{NodeID: "node-list"})

	id1, _, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "library:1", Payload: map[string]any{"library_id": 1}})
	if err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	id2, _, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindMetadataScrape, ResourceKey: "item:10", MaxAttempts: 1})
	if err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	id3, _, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "library:2"})
	if err != nil {
		t.Fatalf("Enqueue 3: %v", err)
	}

	// Claim and complete job 1, claim and fail job 2, leave job 3 queued.
	j1, err := q.ClaimNext(ctx, "w1", []string{KindLibraryScan}, time.Minute)
	if err != nil || j1 == nil || j1.ID != id1 {
		t.Fatalf("ClaimNext 1: j=%v err=%v", j1, err)
	}
	if err := q.Complete(ctx, j1.ID, "w1"); err != nil {
		t.Fatalf("Complete 1: %v", err)
	}
	j2, err := q.ClaimNext(ctx, "w1", []string{KindMetadataScrape}, time.Minute)
	if err != nil || j2 == nil || j2.ID != id2 {
		t.Fatalf("ClaimNext 2: j=%v err=%v", j2, err)
	}
	if err := q.Fail(ctx, j2.ID, "w1", "tmdb timeout", time.Second); err != nil {
		t.Fatalf("Fail 2: %v", err)
	}

	all, err := r.ListRecent(ctx, 10, "", "")
	if err != nil || len(all) != 3 {
		t.Fatalf("ListRecent all = (%d, %v), want 3", len(all), err)
	}
	failed, err := q.ListRecent(ctx, 10, StateFailed, "")
	if err != nil || len(failed) != 1 || failed[0].ID != id2 || failed[0].LastError != "tmdb timeout" {
		t.Fatalf("ListRecent failed = %+v err=%v", failed, err)
	}
	scans, err := q.ListRecent(ctx, 10, "", KindLibraryScan)
	if err != nil || len(scans) != 2 {
		t.Fatalf("ListRecent library_scan = %+v err=%v", scans, err)
	}
	queuedScans, err := q.ListRecent(ctx, 10, StateQueued, KindLibraryScan)
	if err != nil || len(queuedScans) != 1 || queuedScans[0].ID != id3 {
		t.Fatalf("ListRecent queued library_scan = %+v err=%v", queuedScans, err)
	}
	limited, err := q.ListRecent(ctx, 1, "", "")
	if err != nil || len(limited) != 1 {
		t.Fatalf("ListRecent limit=1 = (%d, %v), want 1", len(limited), err)
	}
}

func TestEnqueueWhileRunningQueuesOneFollowUp(t *testing.T) {
	ctx := context.Background()
	q := NewPGQueue(pgtest.Open(t))

	id1, ok1, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:42"})
	if err != nil || !ok1 {
		t.Fatalf("Enqueue 1: ok=%v err=%v", ok1, err)
	}
	claimed, err := q.ClaimNext(ctx, "w1", []string{KindLibraryScan}, time.Minute)
	if err != nil || claimed == nil || claimed.ID != id1 {
		t.Fatalf("ClaimNext: j=%+v err=%v", claimed, err)
	}

	// While job 1 is running, a rescan/webhook MUST queue 1 pending follow-up job.
	id2, ok2, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:42"})
	if err != nil || !ok2 || id2 == id1 {
		t.Fatalf("Enqueue while running: id2=%d ok2=%v err=%v (want inserted=true, new id)", id2, ok2, err)
	}

	// A 3rd enqueue while job 2 is already queued MUST deduplicate cleanly.
	_, ok3, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:42"})
	if err != nil || ok3 {
		t.Fatalf("Enqueue 3rd duplicate while follow-up queued: ok3=%v err=%v (want ok3=false)", ok3, err)
	}

	// Failing job 1 while follow-up job 2 is queued must not violate queued-only uniqueness.
	if err := q.Fail(ctx, id1, "w1", "transient error", time.Second); err != nil {
		t.Fatalf("Fail job 1 with queued follow-up: %v", err)
	}
	queued, err := q.ListRecent(ctx, 10, StateQueued, KindLibraryScan)
	if err != nil || len(queued) != 1 || queued[0].ID != id2 {
		t.Fatalf("expected exactly 1 queued follow-up job %d, got %+v err=%v", id2, queued, err)
	}
}

func TestRunnerGracefulStopRequeuesCanceledJobImmediately(t *testing.T) {
	pool := pgtest.Open(t)
	q := NewPGQueue(pool)

	var wakeupCount atomic.Int64
	r := NewRunner(q, RunnerConfig{
		NodeID:           "node-stop",
		Concurrency:      1,
		LeaseDuration:    2 * time.Minute, // long lease proves requeue is immediate, not expiry
		FallbackInterval: time.Hour,
	})
	r.OnChanged(func() {
		wakeupCount.Add(1)
	})

	started := make(chan int64, 1)
	r.Register(KindLibraryScan, func(jobCtx context.Context, j Job) error {
		started <- j.ID
		<-jobCtx.Done()
		return jobCtx.Err()
	})

	ctx := context.Background()
	r.Start(ctx)

	id, ok, err := r.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:graceful"})
	if err != nil || !ok {
		t.Fatalf("Enqueue: ok=%v err=%v", ok, err)
	}
	select {
	case got := <-started:
		if got != id {
			t.Fatalf("started job %d, want %d", got, id)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for job to start")
	}

	// Stop runner while job is in-flight: must release job back to queued immediately
	// without burning an attempt.
	r.Stop()

	var (
		gotState    JobState
		gotOwner    string
		gotLease    *time.Time
		gotAttempts int
	)
	if err := pool.QueryRow(ctx, `SELECT state, lease_owner, lease_until, attempts FROM jobs WHERE id = $1`, id).Scan(
		&gotState, &gotOwner, &gotLease, &gotAttempts,
	); err != nil {
		t.Fatalf("read job after Stop: %v", err)
	}

	if gotState != StateQueued {
		t.Fatalf("job state after Stop() = %q, want %q", gotState, StateQueued)
	}
	if gotOwner != "" || gotLease != nil {
		t.Fatalf("lease not cleared after Stop(): owner=%q until=%v", gotOwner, gotLease)
	}
	if gotAttempts != 0 {
		t.Fatalf("attempts = %d after graceful Stop(), want 0 (must not burn attempt)", gotAttempts)
	}

	// Another node can immediately claim the released job without waiting 2 minutes.
	reclaimed, err := q.ClaimNext(ctx, "peer-node-w0", []string{KindLibraryScan}, time.Minute)
	if err != nil || reclaimed == nil || reclaimed.ID != id {
		t.Fatalf("peer ClaimNext after Stop() = (%+v, %v), want job %d", reclaimed, err, id)
	}
	if wakeupCount.Load() < 2 {
		t.Fatalf("expected wakeup publish on Enqueue and Release (count >= 2), got %d", wakeupCount.Load())
	}
}

func TestMaintenanceReclaimNotifiesOnChanged(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	q := NewPGQueue(pool)

	// Seed a running job whose lease is already expired.
	id, _, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindMediaAnalysis, ResourceKey: "asset:expired"})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := q.ClaimNext(ctx, "dead-node-w0", []string{KindMediaAnalysis}, time.Second); err != nil {
		t.Fatalf("ClaimNext: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE jobs SET lease_until = now() - interval '1 minute' WHERE id = $1`, id); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	wakeupCh := make(chan struct{}, 4)
	r := NewRunner(q, RunnerConfig{
		NodeID:              "node-reclaim",
		Concurrency:         1,
		FallbackInterval:    time.Hour,
		MaintenanceInterval: 20 * time.Millisecond,
	})
	r.OnChanged(func() {
		select {
		case wakeupCh <- struct{}{}:
		default:
		}
	})
	// Do not register KindMediaAnalysis on this node so it only runs maintenance
	// and notifies OnChanged after ReclaimExpired.
	r.Start(ctx)
	defer r.Stop()

	select {
	case <-wakeupCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnChanged after ReclaimExpired")
	}
}

func TestRunnerPermanentErrorSkipsRetries(t *testing.T) {
	ctx := context.Background()
	q := NewPGQueue(pgtest.Open(t))

	var attempts atomic.Int32
	doneCh := make(chan struct{}, 1)

	r := NewRunner(q, RunnerConfig{
		NodeID:           "node-perm",
		Concurrency:      1,
		FallbackInterval: 10 * time.Millisecond,
		RetryBaseDelay:   10 * time.Millisecond,
	})
	r.Register(KindProbeMedia, func(_ context.Context, _ Job) error {
		attempts.Add(1)
		select {
		case doneCh <- struct{}{}:
		default:
		}
		return PermanentError(errors.New("corrupt container header"))
	})
	r.Start(ctx)
	defer r.Stop()

	id, ok, err := r.Enqueue(ctx, EnqueueRequest{
		Kind:        KindProbeMedia,
		ResourceKey: "asset:corrupt",
		MaxAttempts: 5,
	})
	if err != nil || !ok {
		t.Fatalf("Enqueue: ok=%v err=%v", ok, err)
	}

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for permanent-failure job execution")
	}

	// Wait past several retry intervals to prove the runner never re-runs it.
	time.Sleep(120 * time.Millisecond)

	if got := attempts.Load(); got != 1 {
		t.Fatalf("permanent-error job ran %d times, want exactly 1", got)
	}
	failed, err := q.ListRecent(ctx, 10, StateFailed, KindProbeMedia)
	if err != nil || len(failed) != 1 || failed[0].ID != id {
		t.Fatalf("expected job %d in StateFailed, got %+v err=%v", id, failed, err)
	}
}

type failingClaimQueue struct {
	claimErr error
}

func (f *failingClaimQueue) Enqueue(context.Context, EnqueueRequest) (int64, bool, error) {
	return 0, false, nil
}
func (f *failingClaimQueue) ClaimNext(context.Context, string, []string, time.Duration) (*Job, error) {
	return nil, f.claimErr
}
func (f *failingClaimQueue) ExtendLease(context.Context, int64, string, time.Duration) error { return nil }
func (f *failingClaimQueue) Complete(context.Context, int64, string) error                   { return nil }
func (f *failingClaimQueue) CompleteWithResult(context.Context, int64, string, json.RawMessage) error {
	return nil
}
func (f *failingClaimQueue) Release(context.Context, int64, string) error                       { return nil }
func (f *failingClaimQueue) Fail(context.Context, int64, string, string, time.Duration) error   { return nil }
func (f *failingClaimQueue) ReclaimExpired(context.Context) (int64, error)                      { return 0, nil }
func (f *failingClaimQueue) ListRecent(context.Context, int, JobState, string) ([]Job, error)   { return nil, nil }
func (f *failingClaimQueue) CountByState(context.Context) (int64, int64, int64, error)          { return 0, 0, 0, nil }

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestWorkerLogsClaimNextError(t *testing.T) {
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	fq := &failingClaimQueue{
		claimErr: errors.New("pg connection reset"),
	}
	r := NewRunner(fq, RunnerConfig{
		NodeID:              "node-log",
		Concurrency:         1,
		FallbackInterval:    20 * time.Millisecond,
		MaintenanceInterval: time.Hour,
		Logger:              logger,
	})
	r.Register(KindLibraryScan, func(_ context.Context, _ Job) error { return nil })

	r.Start(context.Background())
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(logBuf.String(), "pg connection reset") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.Stop()

	if !strings.Contains(logBuf.String(), "claim next job failed") || !strings.Contains(logBuf.String(), "pg connection reset") {
		t.Fatalf("expected ClaimNext error to be logged, got logs: %q", logBuf.String())
	}
}

func TestPGQueueSQLUsesServerSideNowAndQueuedDedup(t *testing.T) {
	for name, sql := range map[string]string{
		"Enqueue":        pgEnqueueSQL,
		"EnqueueBatch":   pgEnqueueBatchSQL,
		"ClaimNext":      pgClaimNextSQL,
		"ExtendLease":    pgExtendLeaseSQL,
		"Fail":           pgFailSQL,
		"PruneFinished":  pgPruneFinishedSQL,
		"ReclaimExpired": pgReclaimExpiredSQL,
		"Release":        pgReleaseSQL,
	} {
		if !strings.Contains(sql, "now()") {
			t.Errorf("%s SQL must use PostgreSQL server-side now()", name)
		}
	}
	for name, sql := range map[string]string{
		"ClaimNext":     pgClaimNextSQL,
		"ExtendLease":   pgExtendLeaseSQL,
		"Fail":          pgFailSQL,
		"PruneFinished": pgPruneFinishedSQL,
	} {
		if !strings.Contains(sql, "interval '1 second'") {
			t.Errorf("%s SQL must use PostgreSQL interval arithmetic", name)
		}
	}
	for name, sql := range map[string]string{
		"Enqueue":      pgEnqueueSQL,
		"EnqueueBatch": pgEnqueueBatchSQL,
	} {
		if !strings.Contains(sql, "WHERE state = 'queued'") {
			t.Errorf("%s SQL must deduplicate on WHERE state = 'queued'", name)
		}
		if strings.Contains(sql, "WHERE state IN ('queued', 'running')") {
			t.Errorf("%s SQL must not deduplicate running jobs", name)
		}
	}

	// F-P1-8: ClaimNext must not claim a queued follow-up while the same (kind, resource_key) is running.
	if !strings.Contains(pgClaimNextSQL, "AND NOT EXISTS (") ||
		!strings.Contains(pgClaimNextSQL, "r.state = 'running'") ||
		!strings.Contains(pgClaimNextSQL, "r.kind = jobs.kind") ||
		!strings.Contains(pgClaimNextSQL, "r.resource_key = jobs.resource_key") {
		t.Errorf("pgClaimNextSQL missing running (kind, resource_key) exclusion:\n%s", pgClaimNextSQL)
	}
	// OPT-2: ClaimNext must probe jobs_claim_kind_idx via per-kind LATERAL Top-1
	// with FOR UPDATE SKIP LOCKED instead of scanning and sorting across all kinds.
	for _, want := range []string{
		"CROSS JOIN LATERAL (",
		"AND jobs.kind = k.kind",
		"ORDER BY jobs.priority ASC, jobs.run_after ASC, jobs.id ASC",
		"FOR UPDATE OF jobs SKIP LOCKED",
		"ORDER BY c.priority ASC, c.run_after ASC, c.id ASC",
	} {
		if !strings.Contains(pgClaimNextSQL, want) {
			t.Errorf("pgClaimNextSQL missing per-kind LATERAL clause %q:\n%s", want, pgClaimNextSQL)
		}
	}
	if strings.Contains(pgClaimNextSQL, "kind = ANY($1") {
		t.Errorf("pgClaimNextSQL must not use multi-kind scan-and-sort predicate kind = ANY($1):\n%s", pgClaimNextSQL)
	}
	// F-P1-9: ResetRunningJobs must transition exhausted poison jobs to failed instead of requeueing forever.
	if !strings.Contains(pgResetRunningJobsSQL, "WHEN r.attempts >= r.max_attempts THEN 'failed'") {
		t.Errorf("pgResetRunningJobsSQL missing max_attempts terminal failure guard:\n%s", pgResetRunningJobsSQL)
	}
}

func TestPGQueueClaimExcludesRunningSameKeyAndResetFailsExhausted(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	q := NewPGQueue(pool)

	// F-P1-8: While job 1 for (KindLibraryScan, lib:99) is running, follow-up job 2 must NOT be claimed concurrently.
	id1, ok, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:99", MaxAttempts: 3})
	if err != nil || !ok {
		t.Fatalf("Enqueue 1: ok=%v err=%v", ok, err)
	}
	j1, err := q.ClaimNext(ctx, "w1", []string{KindLibraryScan}, time.Minute)
	if err != nil || j1 == nil || j1.ID != id1 {
		t.Fatalf("ClaimNext 1: j=%+v err=%v", j1, err)
	}
	id2, ok, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:99", MaxAttempts: 3})
	if err != nil || !ok || id2 == id1 {
		t.Fatalf("Enqueue follow-up 2: id=%d ok=%v err=%v", id2, ok, err)
	}
	// Second worker must NOT claim id2 while id1 is running.
	concurrent, err := q.ClaimNext(ctx, "w2", []string{KindLibraryScan}, time.Minute)
	if err != nil {
		t.Fatalf("ClaimNext concurrent: %v", err)
	}
	if concurrent != nil {
		t.Fatalf("worker 2 concurrently claimed follow-up job %+v while %d was running", concurrent, id1)
	}
	// A different resource_key is still claimable concurrently.
	idOther, ok, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:100", MaxAttempts: 3})
	if err != nil || !ok {
		t.Fatalf("Enqueue other: ok=%v err=%v", ok, err)
	}
	jOther, err := q.ClaimNext(ctx, "w2", []string{KindLibraryScan}, time.Minute)
	if err != nil || jOther == nil || jOther.ID != idOther {
		t.Fatalf("ClaimNext other resource: j=%+v err=%v", jOther, err)
	}
	_ = q.Complete(ctx, idOther, "w2")
	// Once id1 completes, id2 becomes immediately claimable.
	if err := q.Complete(ctx, id1, "w1"); err != nil {
		t.Fatalf("Complete id1: %v", err)
	}
	j2, err := q.ClaimNext(ctx, "w2", []string{KindLibraryScan}, time.Minute)
	if err != nil || j2 == nil || j2.ID != id2 {
		t.Fatalf("ClaimNext after complete: j=%+v err=%v", j2, err)
	}
	_ = q.Complete(ctx, id2, "w2")

	// F-P1-9: Poison job that crashed at attempts == max_attempts must transition to failed on ResetRunningJobs.
	poisonID, ok, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindProbeMedia, ResourceKey: "asset:poison", MaxAttempts: 1})
	if err != nil || !ok {
		t.Fatalf("Enqueue poison: ok=%v err=%v", ok, err)
	}
	jPoison, err := q.ClaimNext(ctx, "crashed-w0", []string{KindProbeMedia}, time.Minute)
	if err != nil || jPoison == nil || jPoison.ID != poisonID || jPoison.Attempts != 1 {
		t.Fatalf("ClaimNext poison: j=%+v err=%v", jPoison, err)
	}
	resetCount, err := q.ResetRunningJobs(ctx)
	if err != nil || resetCount != 1 {
		t.Fatalf("ResetRunningJobs = (%d, %v), want (1, nil)", resetCount, err)
	}
	var poisonState JobState
	if err := pool.QueryRow(ctx, `SELECT state FROM jobs WHERE id = $1`, poisonID).Scan(&poisonState); err != nil {
		t.Fatalf("read poison job state: %v", err)
	}
	if poisonState != StateFailed {
		t.Fatalf("poison job state after ResetRunningJobs = %q, want %q", poisonState, StateFailed)
	}
}

func TestPGQueueCountByState(t *testing.T) {
	ctx := context.Background()
	q := NewPGQueue(pgtest.Open(t))
	if _, _, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:1", MaxAttempts: 1}); err != nil {
		t.Fatalf("enqueue 1: %v", err)
	}
	if _, _, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:2", MaxAttempts: 1}); err != nil {
		t.Fatalf("enqueue 2: %v", err)
	}
	if _, _, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:3", MaxAttempts: 1}); err != nil {
		t.Fatalf("enqueue 3: %v", err)
	}
	j1, err := q.ClaimNext(ctx, "w1", []string{KindLibraryScan}, time.Minute)
	if err != nil || j1 == nil {
		t.Fatalf("claim 1: %v %v", j1, err)
	}
	j2, err := q.ClaimNext(ctx, "w1", []string{KindLibraryScan}, time.Minute)
	if err != nil || j2 == nil {
		t.Fatalf("claim 2: %v %v", j2, err)
	}
	if err := q.Fail(ctx, j2.ID, "w1", "boom", time.Second); err != nil {
		t.Fatalf("fail 2: %v", err)
	}

	queued, running, failed, err := q.CountByState(ctx)
	if err != nil {
		t.Fatalf("CountByState: %v", err)
	}
	if queued != 1 || running != 1 || failed != 1 {
		t.Fatalf("CountByState = (%d, %d, %d), want (1, 1, 1)", queued, running, failed)
	}
}

type stubPGExecer struct {
	calls      int
	chunkSizes []int
	failOnCall int
	failErr    error
}

func (s *stubPGExecer) Exec(_ context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	s.calls++
	if sql != pgEnqueueBatchSQL {
		return pgconn.CommandTag{}, fmt.Errorf("unexpected SQL: %s", sql)
	}
	kinds, _ := arguments[0].([]string)
	s.chunkSizes = append(s.chunkSizes, len(kinds))
	if s.failOnCall > 0 && s.calls == s.failOnCall {
		return pgconn.CommandTag{}, s.failErr
	}
	return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", len(kinds))), nil
}

func TestEnqueueBatchExecDedupDefaultsChunkingAndErrors(t *testing.T) {
	ctx := context.Background()

	// Empty batch is a no-op even with nil execer.
	if n, err := enqueueBatchExec(ctx, nil, nil); err != nil || n != 0 {
		t.Fatalf("empty enqueueBatchExec = (%d, %v), want (0, nil)", n, err)
	}

	// Non-empty batch with nil execer fails fast.
	if _, err := enqueueBatchExec(ctx, nil, []EnqueueRequest{{Kind: KindProbeMedia, ResourceKey: "asset:1:rev:1"}}); err == nil {
		t.Fatal("expected error for nil execer")
	}

	// Missing kind/resource_key fails validation.
	if _, err := prepareEnqueueBatchColumns([]EnqueueRequest{{Kind: "", ResourceKey: "k"}}); err == nil {
		t.Fatal("expected error for missing kind")
	}
	if _, err := prepareEnqueueBatchColumns([]EnqueueRequest{{Kind: KindProbeMedia, ResourceKey: ""}}); err == nil {
		t.Fatal("expected error for missing resource_key")
	}

	// Deduplicates duplicate (kind, resource_key) within the same batch and normalizes defaults.
	ts := time.Date(2026, 12, 14, 12, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	cols, err := prepareEnqueueBatchColumns([]EnqueueRequest{
		{Kind: KindProbeMedia, ResourceKey: "asset:1:rev:1", Payload: map[string]int{"v": 1}, RunAfter: ts},
		{Kind: KindProbeMedia, ResourceKey: "asset:1:rev:1", Priority: 10, Payload: map[string]int{"v": 2}},
		{Kind: KindSubtitleExtract, ResourceKey: "asset:1:rev:1", Priority: 120, MaxAttempts: 3},
	})
	if err != nil {
		t.Fatalf("prepareEnqueueBatchColumns: %v", err)
	}
	if len(cols.kinds) != 2 {
		t.Fatalf("deduplicated len = %d, want 2", len(cols.kinds))
	}
	if cols.prios[0] != 100 || cols.maxAtts[0] != 5 || cols.payloads[0] != `{"v":1}` || cols.runAfters[0] == nil || !cols.runAfters[0].Equal(ts.UTC()) {
		t.Fatalf("unexpected row 0: prio=%d maxAtt=%d payload=%s runAfter=%v", cols.prios[0], cols.maxAtts[0], cols.payloads[0], cols.runAfters[0])
	}
	if cols.prios[1] != 120 || cols.maxAtts[1] != 3 || cols.payloads[1] != `{}` || cols.runAfters[1] != nil {
		t.Fatalf("unexpected row 1: prio=%d maxAtt=%d payload=%s runAfter=%v", cols.prios[1], cols.maxAtts[1], cols.payloads[1], cols.runAfters[1])
	}

	// Chunking splits batches larger than maxEnqueueBatchRows cleanly.
	totalReqs := maxEnqueueBatchRows + 7
	big := make([]EnqueueRequest, totalReqs)
	for i := range big {
		big[i] = EnqueueRequest{Kind: KindProbeMedia, ResourceKey: fmt.Sprintf("asset:%d:rev:1", i+1)}
	}
	execer := &stubPGExecer{}
	inserted, err := enqueueBatchExec(ctx, execer, big)
	if err != nil {
		t.Fatalf("chunked enqueueBatchExec: %v", err)
	}
	if inserted != totalReqs || execer.calls != 2 || len(execer.chunkSizes) != 2 || execer.chunkSizes[0] != maxEnqueueBatchRows || execer.chunkSizes[1] != 7 {
		t.Fatalf("chunked execer: inserted=%d calls=%d chunks=%v", inserted, execer.calls, execer.chunkSizes)
	}

	// Error on second chunk propagates cleanly.
	boom := errors.New("injected tx error")
	failExecer := &stubPGExecer{failOnCall: 2, failErr: boom}
	if _, err := enqueueBatchExec(ctx, failExecer, big); !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}
}

func TestPGQueueResetRunningJobsAndRunnerBootRecovery(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	q := NewPGQueue(pool)

	// 1. Seed an orphaned running job with a long 10-minute lease (simulating SIGKILL).
	orphanID, ok, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:orphan"})
	if err != nil || !ok {
		t.Fatalf("Enqueue orphan: ok=%v err=%v", ok, err)
	}
	if _, err := q.ClaimNext(ctx, "crashed-node-w0", []string{KindLibraryScan}, 10*time.Minute); err != nil {
		t.Fatalf("ClaimNext orphan: %v", err)
	}

	// 2. Seed a running job that also has a queued follow-up for the same (kind, resource_key)
	// so boot recovery must supersede the stale running row without violating queued uniqueness.
	staleID, ok, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:followup"})
	if err != nil || !ok {
		t.Fatalf("Enqueue stale: ok=%v err=%v", ok, err)
	}
	if _, err := q.ClaimNext(ctx, "crashed-node-w1", []string{KindLibraryScan}, 10*time.Minute); err != nil {
		t.Fatalf("ClaimNext stale: %v", err)
	}
	followUpID, ok, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:followup"})
	if err != nil || !ok || followUpID == staleID {
		t.Fatalf("Enqueue followUp: id=%d ok=%v err=%v", followUpID, ok, err)
	}

	doneCh := make(chan int64, 4)
	r := NewRunner(q, RunnerConfig{
		NodeID:              "boot-node",
		Concurrency:         2,
		LeaseDuration:       2 * time.Minute,
		FallbackInterval:    time.Hour,
		MaintenanceInterval: time.Hour,
	})
	r.Register(KindLibraryScan, func(_ context.Context, j Job) error {
		doneCh <- j.ID
		return nil
	})

	// Starting the single-node runner must reset orphaned running jobs immediately.
	r.Start(ctx)
	defer r.Stop()

	completed := make(map[int64]bool, 2)
	deadline := time.After(2 * time.Second)
	for len(completed) < 2 {
		select {
		case id := <-doneCh:
			completed[id] = true
		case <-deadline:
			t.Fatalf("timed out waiting for boot-recovered jobs; completed=%v", completed)
		}
	}
	if !completed[orphanID] || !completed[followUpID] {
		t.Fatalf("unexpected completed set %v, want orphan=%d and followUp=%d", completed, orphanID, followUpID)
	}
	var staleState JobState
	if err := pool.QueryRow(ctx, `SELECT state FROM jobs WHERE id = $1`, staleID).Scan(&staleState); err != nil {
		t.Fatalf("read superseded job state: %v", err)
	}
	if staleState != StateDone {
		t.Fatalf("superseded running job %d state = %q, want %q", staleID, staleState, StateDone)
	}
}

type extendCountingQueue struct {
	*PGQueue
	extendCalls atomic.Int64
}

func (e *extendCountingQueue) ExtendLease(ctx context.Context, jobID int64, workerID string, lease time.Duration) error {
	e.extendCalls.Add(1)
	return e.PGQueue.ExtendLease(ctx, jobID, workerID, lease)
}

func TestRunnerShortJobSkipsLeaseRenewal(t *testing.T) {
	ctx := context.Background()
	eq := &extendCountingQueue{PGQueue: NewPGQueue(pgtest.Open(t))}

	doneCh := make(chan int64, 1)
	r := NewRunner(eq, RunnerConfig{
		NodeID:              "short-job-node",
		Concurrency:         1,
		LeaseDuration:       2 * time.Second,
		FallbackInterval:    time.Hour,
		MaintenanceInterval: time.Hour,
	})
	r.Register(KindLibraryScan, func(_ context.Context, j Job) error {
		doneCh <- j.ID
		return nil
	})
	r.Start(ctx)
	defer r.Stop()

	id, ok, err := r.Enqueue(ctx, EnqueueRequest{Kind: KindLibraryScan, ResourceKey: "lib:fast"})
	if err != nil || !ok {
		t.Fatalf("Enqueue: ok=%v err=%v", ok, err)
	}
	select {
	case got := <-doneCh:
		if got != id {
			t.Fatalf("got job %d, want %d", got, id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fast job")
	}

	// Wait briefly to ensure no stray renewal timer fires after job completion.
	time.Sleep(50 * time.Millisecond)
	if calls := eq.extendCalls.Load(); calls != 0 {
		t.Fatalf("ExtendLease calls for short job = %d, want 0", calls)
	}
}
