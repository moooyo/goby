package main

import (
	"context"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

// Saturate a real scheduler with a blocked producer. Its pressure signal must
// reach the node's durable-job admission path, not just the prefetch queue.
func TestNodePlaybackPressureGatesBackgroundClaims(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	producer := &blockingRunner{block: make(chan struct{})}
	q := jobs.NewPGQueue(pgtest.Open(t))
	n, err := NewNode(Config{NodeID: "pressure", TicketSecret: testTicketSecret, SegCacheMaxMB: 16}, Dependencies{
		TranscodeRunner: producer, JobQueue: q, JobsConfig: jobs.RunnerConfig{Concurrency: 3},
		SchedulerConfig: compute.SchedulerConfig{MaxPoolSlots: 1, IdleTimeout: -1, SeekDebounce: -1},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close(context.Background())
	defer close(producer.block)
	playCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := n.Scheduler().FetchSegment(playCtx, compute.SegmentRequest{SessionID: 11, AssetID: 1, MediaRevision: 1, ProfileHash: "test", Mode: compute.ModeWindowCMAF, Track: "video", SegmentIndex: 1})
		done <- err
	}()
	for !n.Scheduler().PlaybackPressure() {
		select {
		case err := <-done:
			t.Fatalf("foreground exited prematurely: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	entered := make(chan string, 3)
	for _, kind := range []string{jobs.KindLibraryScan, jobs.KindBuildMediaIndex, jobs.KindSubtitleExtract} {
		n.Jobs().Register(kind, func(ctx context.Context, j jobs.Job) error { entered <- j.Kind; <-ctx.Done(); return ctx.Err() })
		if _, ok, err := n.Jobs().Enqueue(ctx, jobs.EnqueueRequest{Kind: kind, ResourceKey: kind}); err != nil || !ok {
			t.Fatalf("enqueue: %v", err)
		}
	}
	n.Jobs().Start(ctx)
	defer n.Jobs().Stop()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case k := <-entered:
		t.Fatalf("claimed %s under foreground pressure", k)
	case <-time.After(50 * time.Millisecond):
	}
	if pending, running, _, err := q.CountByState(ctx); err != nil || pending != 2 || running != 1 {
		t.Fatalf("queued=%d running=%d err=%v", pending, running, err)
	}
	stop()
	n.Scheduler().ReleaseSession(11)
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatalf("jobs did not resume: %+v", n.Scheduler().Stats())
		}
	}
}
