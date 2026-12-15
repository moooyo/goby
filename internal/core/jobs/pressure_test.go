package jobs

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestPlaybackPressureLimitsClaimsBeforeLeaseAndRecovers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	q := NewPGQueue(pgtest.Open(t))
	var pressure atomic.Bool
	pressure.Store(true)
	yielded := make(chan struct{}, 4)
	r := NewRunner(q, RunnerConfig{Concurrency: 4, FallbackInterval: time.Hour, PlaybackPressure: func() bool {
		if !pressure.Load() {
			return false
		}
		select {
		case yielded <- struct{}{}:
		default:
		}
		return true
	}})
	entered := make(chan string, 4)
	finish := make(chan struct{})
	for _, kind := range []string{KindLibraryScan, KindSubtitleExtract, KindMediaAnalysis, KindBuildMediaIndex} {
		r.Register(kind, func(ctx context.Context, j Job) error {
			entered <- j.Kind
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-finish:
				return nil
			}
		})
		if _, ok, err := r.Enqueue(ctx, EnqueueRequest{Kind: kind, ResourceKey: kind}); !ok || err != nil {
			t.Fatalf("enqueue %s: %v", kind, err)
		}
	}
	r.Start(ctx)
	defer r.Stop()
	await := func() {
		t.Helper()
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	await()
	for range 3 {
		select {
		case <-yielded:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if queued, running, failed, err := q.CountByState(ctx); queued != 3 || running != 1 || failed != 0 || err != nil {
		t.Fatalf("under pressure queued=%d running=%d failed=%d err=%v", queued, running, failed, err)
	}
	// No new enqueue or bus wakeup; all waiting workers should resume
	// without waiting for the active job or the hour-long fallback timer.
	pressure.Store(false)
	for range 3 {
		await()
	}
	if queued, running, _, err := q.CountByState(ctx); queued != 0 || running != 4 || err != nil {
		t.Fatalf("after recovery queued=%d running=%d err=%v", queued, running, err)
	}
	close(finish)
}
