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
	for _, kind := range []string{KindLibraryScan, KindSubtitleExtract, KindMediaAnalysis, KindProbeMedia} {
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

func TestRunnerClaimLimitZeroBlocksClaims(t *testing.T) {
	var limit atomic.Int32
	limit.Store(0)
	var pressure atomic.Bool
	pressure.Store(true)

	r := NewRunner(nil, RunnerConfig{
		Concurrency:      4,
		PlaybackPressure: pressure.Load,
		ClaimLimit:       func(int) int { return int(limit.Load()) },
	})

	// When ClaimLimit returns 0 (even with 0 active claims and PlaybackPressure true),
	// reserveClaim must return false and never blindly increment claiming to 1.
	for i := range 8 {
		if r.reserveClaim() {
			t.Fatalf("iteration %d: reserveClaim() = true when ClaimLimit=0, want false", i)
		}
	}
	if got := r.claiming.Load(); got != 0 {
		t.Fatalf("claiming = %d, want 0 when ClaimLimit=0", got)
	}

	// Negative ClaimLimit also blocks all claims.
	limit.Store(-1)
	if r.reserveClaim() {
		t.Fatal("reserveClaim() = true when ClaimLimit=-1, want false")
	}

	// Once ClaimLimit recovers > 0 while PlaybackPressure is still true, cap at 1.
	limit.Store(4)
	if !r.reserveClaim() {
		t.Fatal("reserveClaim() = false when ClaimLimit=4 and pressure=true, want true for 1st worker")
	}
	if r.reserveClaim() {
		t.Fatal("reserveClaim() = true for 2nd worker under PlaybackPressure=true, want false")
	}

	// Once PlaybackPressure clears, remaining slots up to ClaimLimit can claim.
	pressure.Store(false)
	for range 3 {
		if !r.reserveClaim() {
			t.Fatal("reserveClaim() = false after pressure cleared, want true")
		}
	}
	if r.reserveClaim() {
		t.Fatal("reserveClaim() exceeded concurrency limit 4")
	}
	if got := r.claiming.Load(); got != 4 {
		t.Fatalf("claiming = %d, want 4", got)
	}
}
