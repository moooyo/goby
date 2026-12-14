package jobs

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestRunnerClaimLimitDrainsAndRecovers(t *testing.T) {
	var pressure atomic.Bool
	var limit atomic.Int32
	limit.Store(3)
	r := NewRunner(NewMemoryQueue(), nil, RunnerConfig{
		Concurrency: 8, PlaybackPressure: pressure.Load,
		ClaimLimit: func(int) int { return int(limit.Load()) },
	})
	fill := func(want int32) {
		t.Helper()
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() { r.reserveClaim() })
		}
		wg.Wait()
		if got := r.claiming.Load(); got != want {
			t.Fatalf("reserved %d claims, want %d", got, want)
		}
	}
	fill(3)
	pressure.Store(true)
	r.claiming.Add(-1)
	fill(2)
	r.claiming.Add(-2)
	fill(1)
	pressure.Store(false)
	limit.Store(100)
	fill(8)
}
