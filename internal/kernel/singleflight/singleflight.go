// Package singleflight provides a generic, panic-safe, stdlib-only call
// deduplication group with reference-counted waiter cancellation and optional
// bounded execution timeouts.
package singleflight

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

type flight[V any] struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	dups    int
	val     V
	err     error
}

// Group coalesces concurrent executions for identical keys onto a single
// in-flight call. A zero-value Group is ready for use with no timeout.
// Configure Timeout before calling Do or DoShared concurrently.
type Group[K comparable, V any] struct {
	// Timeout optionally bounds each in-flight call's duration when > 0.
	// When <= 0, flights run until completion or until all waiters cancel.
	Timeout time.Duration

	mu        sync.Mutex
	flights   map[K]*flight[V]
	coalesced atomic.Int64
}

// New creates a Group with an optional per-flight execution timeout.
func New[K comparable, V any](timeout time.Duration) *Group[K, V] {
	return &Group[K, V]{
		Timeout: timeout,
		flights: make(map[K]*flight[V]),
	}
}

// Coalesced returns the total number of callers that joined an already
// in-flight execution.
func (g *Group[K, V]) Coalesced() int64 {
	return g.coalesced.Load()
}

// Do executes and returns the result of fn, deduplicating concurrent calls for
// the same key. If fn panics, the panic is recovered and returned as an error to
// all waiters without leaking the flight.
func (g *Group[K, V]) Do(ctx context.Context, key K, fn func(context.Context) (V, error)) (V, error) {
	val, err, _ := g.DoShared(ctx, key, fn)
	return val, err
}

// DoShared behaves like Do and additionally reports whether the result was
// shared with at least one other concurrent caller.
func (g *Group[K, V]) DoShared(ctx context.Context, key K, fn func(context.Context) (V, error)) (V, error, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, err, false
	}

	g.mu.Lock()
	if g.flights == nil {
		g.flights = make(map[K]*flight[V])
	}
	f, joined := g.flights[key]
	if !joined {
		baseCtx := context.WithoutCancel(ctx)
		var (
			flightCtx    context.Context
			flightCancel context.CancelFunc
		)
		if g.Timeout > 0 {
			flightCtx, flightCancel = context.WithTimeout(baseCtx, g.Timeout)
		} else {
			flightCtx, flightCancel = context.WithCancel(baseCtx)
		}
		f = &flight[V]{
			done:    make(chan struct{}),
			cancel:  flightCancel,
			waiters: 1,
		}
		g.flights[key] = f
		g.mu.Unlock()

		go func() {
			defer func() {
				if r := recover(); r != nil {
					var zero V
					f.val = zero
					f.err = fmt.Errorf("singleflight panic: %v", r)
				}
				g.mu.Lock()
				if g.flights[key] == f {
					delete(g.flights, key)
				}
				g.mu.Unlock()
				close(f.done)
				f.cancel()
			}()

			f.val, f.err = fn(flightCtx)
		}()
	} else {
		f.waiters++
		f.dups++
		g.coalesced.Add(1)
		g.mu.Unlock()
	}

	select {
	case <-f.done:
		return f.val, f.err, f.dups > 0
	case <-ctx.Done():
		g.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			if g.flights[key] == f {
				delete(g.flights, key)
			}
			f.cancel()
		}
		g.mu.Unlock()
		var zero V
		return zero, ctx.Err(), false
	}
}
