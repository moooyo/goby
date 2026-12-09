package jobs

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/bus"
)

func TestRunnerEventDrivenWakeupAndDedup(t *testing.T) {
	q := NewMemoryQueue()
	b := bus.NewMemoryBus("node-a")
	defer b.Close()

	// Very long fallback proves wakeup comes from bus.TopicJobsWakeup, not polling.
	r := NewRunner(q, b, RunnerConfig{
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
	r.Start(ctx)
	defer r.Stop()

	id1, ok1, err := r.Enqueue(ctx, EnqueueRequest{
		Kind:        KindLibraryScan,
		ResourceKey: "lib:1",
		MaxAttempts: 3,
	})
	if err != nil || !ok1 || id1 <= 0 {
		t.Fatalf("Enqueue 1: id=%d ok=%v err=%v", id1, ok1, err)
	}
	// Duplicate active job for same (kind, resource_key) must deduplicate.
	_, ok2, err := r.Enqueue(ctx, EnqueueRequest{
		Kind:        KindLibraryScan,
		ResourceKey: "lib:1",
	})
	if err != nil || ok2 {
		t.Fatalf("expected dedup ok2=false, got ok2=%v err=%v", ok2, err)
	}

	// Trigger wakeup after retry delay for the second attempt.
	time.Sleep(40 * time.Millisecond)
	_ = b.Publish(ctx, bus.TopicJobsWakeup, nil)

	select {
	case got := <-doneCh:
		if got != id1 {
			t.Fatalf("got job %d, want %d", got, id1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job completion")
	}
}

func TestMemoryQueuePruneFinished(t *testing.T) {
	ctx := context.Background()
	q := NewMemoryQueue()

	// Create 4 jobs: old done, old failed, recent done, old queued, old running.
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
	oldTS := time.Now().UTC().Add(-48 * time.Hour)
	q.mu.Lock()
	q.jobs[idOldDone].UpdatedAt = oldTS
	q.jobs[idOldFailed].UpdatedAt = oldTS
	q.jobs[idOldQueued].UpdatedAt = oldTS
	q.jobs[idOldRunning].UpdatedAt = oldTS
	q.mu.Unlock()

	pruned, err := q.PruneFinished(ctx, 24*time.Hour)
	if err != nil {
		t.Fatalf("PruneFinished: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("PruneFinished = %d, want 2", pruned)
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.jobs[idOldDone]; ok {
		t.Error("old done job was not pruned")
	}
	if _, ok := q.jobs[idOldFailed]; ok {
		t.Error("old failed job was not pruned")
	}
	if _, ok := q.jobs[idRecentDone]; !ok {
		t.Error("recent done job was unexpectedly pruned")
	}
	if _, ok := q.jobs[idOldQueued]; !ok {
		t.Error("old queued job was unexpectedly pruned")
	}
	if _, ok := q.jobs[idOldRunning]; !ok {
		t.Error("old running job was unexpectedly pruned")
	}
}

func TestRunnerPeriodicPruneFinished(t *testing.T) {
	q := NewMemoryQueue()
	b := bus.NewMemoryBus("node-prune")
	defer b.Close()

	// Default retention should be 24h when omitted.
	defaultRunner := NewRunner(q, b, RunnerConfig{NodeID: "node-default"})
	if defaultRunner.cfg.FinishedRetention != 24*time.Hour {
		t.Fatalf("default FinishedRetention = %v, want 24h", defaultRunner.cfg.FinishedRetention)
	}

	r := NewRunner(q, b, RunnerConfig{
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
		q.mu.Lock()
		_, exists := q.jobs[id]
		q.mu.Unlock()
		if !exists {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("finished job %d was not pruned by runner periodic ticker", id)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
