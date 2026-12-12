package singleflight

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGroupDeduplicationAndShared(t *testing.T) {
	var g Group[string, int]

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	const n = 8
	type result struct {
		val    int
		err    error
		shared bool
	}
	results := make([]result, n)
	var wg sync.WaitGroup

	// Launch leader first so we deterministically coalesce all followers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		v, err, shared := g.DoShared(context.Background(), "k1", func(context.Context) (int, error) {
			calls.Add(1)
			close(started)
			<-release
			return 42, nil
		})
		results[0] = result{val: v, err: err, shared: shared}
	}()

	<-started

	for i := 1; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			v, err, shared := g.DoShared(context.Background(), "k1", func(context.Context) (int, error) {
				calls.Add(1)
				return 99, nil
			})
			results[idx] = result{val: v, err: err, shared: shared}
		}(i)
	}

	deadline := time.Now().Add(2 * time.Second)
	for g.Coalesced() < n-1 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d coalesced callers, got %d", n-1, g.Coalesced())
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("fn invoked %d times, want 1", got)
	}
	for i, r := range results {
		if r.err != nil || r.val != 42 || !r.shared {
			t.Fatalf("caller %d got (%d, %v, shared=%v), want (42, nil, true)", i, r.val, r.err, r.shared)
		}
	}

	// Single unshared call must report shared=false.
	v, err, shared := g.DoShared(context.Background(), "k1", func(context.Context) (int, error) {
		return 7, nil
	})
	if err != nil || v != 7 || shared {
		t.Fatalf("single call got (%d, %v, shared=%v), want (7, nil, false)", v, err, shared)
	}
}

func TestGroupPanicRecoveryNoHangNoLeak(t *testing.T) {
	g := New[string, string](5 * time.Second)

	started := make(chan struct{})
	release := make(chan struct{})

	type result struct {
		val string
		err error
	}
	res1Ch := make(chan result, 1)
	res2Ch := make(chan result, 1)

	go func() {
		v, err := g.Do(context.Background(), "boom", func(context.Context) (string, error) {
			close(started)
			<-release
			panic("explosive failure")
		})
		res1Ch <- result{val: v, err: err}
	}()
	<-started

	go func() {
		v, err := g.Do(context.Background(), "boom", func(context.Context) (string, error) {
			return "unreachable", nil
		})
		res2Ch <- result{val: v, err: err}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for g.Coalesced() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for second waiter to coalesce")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)

	for name, ch := range map[string]chan result{"leader": res1Ch, "follower": res2Ch} {
		select {
		case r := <-ch:
			if r.val != "" {
				t.Fatalf("%s got non-zero value %q after panic", name, r.val)
			}
			if r.err == nil || !strings.Contains(r.err.Error(), "singleflight panic: explosive failure") {
				t.Fatalf("%s got err=%v, want singleflight panic error", name, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s hung after fn panicked", name)
		}
	}

	// Flight map must be cleaned up so a subsequent call for the same key succeeds.
	v, err := g.Do(context.Background(), "boom", func(context.Context) (string, error) {
		return "recovered-ok", nil
	})
	if err != nil || v != "recovered-ok" {
		t.Fatalf("subsequent call got (%q, %v), want (\"recovered-ok\", nil)", v, err)
	}
}

func TestGroupWaiterRefCountedCancellation(t *testing.T) {
	t.Run("canceling_one_waiter_lets_other_succeed", func(t *testing.T) {
		g := New[string, string](5 * time.Second)

		started := make(chan struct{})
		release := make(chan struct{})
		var flightCanceled atomic.Bool

		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()

		err1Ch := make(chan error, 1)
		go func() {
			_, err := g.Do(ctx1, "k", func(fctx context.Context) (string, error) {
				close(started)
				select {
				case <-fctx.Done():
					flightCanceled.Store(true)
					return "", fctx.Err()
				case <-release:
					return "ok", nil
				}
			})
			err1Ch <- err
		}()
		<-started

		type res struct {
			val string
			err error
		}
		res2Ch := make(chan res, 1)
		go func() {
			v, err := g.Do(context.Background(), "k", func(context.Context) (string, error) {
				t.Error("coalesced waiter must not execute fn")
				return "", errors.New("unexpected")
			})
			res2Ch <- res{val: v, err: err}
		}()

		deadline := time.Now().Add(2 * time.Second)
		for g.Coalesced() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for waiter 2")
			}
			time.Sleep(time.Millisecond)
		}

		cancel1()
		select {
		case err := <-err1Ch:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("waiter 1 err = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("waiter 1 did not exit promptly after cancel")
		}

		time.Sleep(15 * time.Millisecond)
		if flightCanceled.Load() {
			t.Fatal("flight context was canceled while waiter 2 was still active")
		}
		close(release)

		select {
		case r := <-res2Ch:
			if r.err != nil || r.val != "ok" {
				t.Fatalf("waiter 2 got (%q, %v), want (\"ok\", nil)", r.val, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for waiter 2")
		}
	})

	t.Run("canceling_all_waiters_cancels_flight_and_cleans_map", func(t *testing.T) {
		g := New[string, string](5 * time.Second)

		started := make(chan struct{})
		flightAborted := make(chan error, 1)

		ctx1, cancel1 := context.WithCancel(context.Background())
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel1()
		defer cancel2()

		err1Ch := make(chan error, 1)
		go func() {
			_, err := g.Do(ctx1, "k", func(fctx context.Context) (string, error) {
				close(started)
				<-fctx.Done()
				flightAborted <- fctx.Err()
				return "", fctx.Err()
			})
			err1Ch <- err
		}()
		<-started

		err2Ch := make(chan error, 1)
		go func() {
			_, err := g.Do(ctx2, "k", func(context.Context) (string, error) {
				return "", errors.New("unexpected")
			})
			err2Ch <- err
		}()

		deadline := time.Now().Add(2 * time.Second)
		for g.Coalesced() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for waiter 2")
			}
			time.Sleep(time.Millisecond)
		}

		cancel1()
		if err := <-err1Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter 1 err = %v, want context.Canceled", err)
		}
		select {
		case err := <-flightAborted:
			t.Fatalf("flight aborted early while waiter 2 still active: %v", err)
		case <-time.After(20 * time.Millisecond):
		}

		cancel2()
		if err := <-err2Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter 2 err = %v, want context.Canceled", err)
		}
		select {
		case err := <-flightAborted:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("flight err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("flight context was not canceled after all waiters canceled")
		}

		// Subsequent caller must start a fresh flight immediately.
		v, err := g.Do(context.Background(), "k", func(context.Context) (string, error) {
			return "fresh", nil
		})
		if err != nil || v != "fresh" {
			t.Fatalf("fresh flight got (%q, %v), want (\"fresh\", nil)", v, err)
		}
	})
}

func TestGroupTimeoutBoundsRunawayFn(t *testing.T) {
	g := New[string, string](40 * time.Millisecond)

	start := time.Now()
	val, err := g.Do(context.Background(), "slow", func(fctx context.Context) (string, error) {
		<-fctx.Done()
		return "", fctx.Err()
	})
	elapsed := time.Since(start)

	if val != "" {
		t.Fatalf("got val=%q, want empty", val)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got err=%v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}

	// Nil context is accepted as context.Background().
	//nolint:staticcheck // deliberately testing nil context tolerance
	v, err := g.Do(nil, "nil-ctx", func(context.Context) (string, error) {
		return "ok", nil
	})
	if err != nil || v != "ok" {
		t.Fatalf("nil ctx call got (%q, %v), want (\"ok\", nil)", v, err)
	}
}
