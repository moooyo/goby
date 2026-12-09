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
