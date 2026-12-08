package cachebus

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const defaultEpochDrainTimeout = 5 * time.Second

type epochBatch[T any] struct {
	done chan struct{}
	res  T
}

// EpochCoalescer coalesces concurrent epoch checks while preserving strict
// linearizability: any caller that arrives while a check is already in flight
// waits for the NEXT batch, which starts strictly after the caller arrived and
// therefore observes every commit preceding that arrival.
type EpochCoalescer[T any] struct {
	mu        sync.Mutex
	inFlight  bool
	next      *epochBatch[T]
	checks    atomic.Uint64
	coalesced atomic.Uint64
}

// Do executes query with linearizable coalescing. If no check is in flight,
// query runs synchronously with ctx. If a check is already in flight, the
// caller waits on the next batch (which starts strictly after this call joins
// the queue) until that batch completes or ctx is canceled.
//
// Background drain batches derive their context from drainBaseCtx (defaulting
// to context.Background() when nil) bounded by drainTimeout (defaulting to 5s
// when <= 0).
func (c *EpochCoalescer[T]) Do(
	ctx context.Context,
	drainBaseCtx context.Context,
	drainTimeout time.Duration,
	query func(context.Context) T,
) (T, error) {
	if c == nil {
		return query(ctx), nil
	}
	if drainBaseCtx == nil {
		drainBaseCtx = context.Background()
	}
	if drainTimeout <= 0 {
		drainTimeout = defaultEpochDrainTimeout
	}

	c.mu.Lock()
	if !c.inFlight {
		c.inFlight = true
		c.mu.Unlock()

		var res T
		completed := false
		defer func() {
			if completed {
				return
			}
			c.finishLeader(drainBaseCtx, drainTimeout, query)
		}()

		c.checks.Add(1)
		res = query(ctx)
		completed = true
		c.finishLeader(drainBaseCtx, drainTimeout, query)
		return res, nil
	}
	batch := c.next
	if batch == nil {
		batch = &epochBatch[T]{done: make(chan struct{})}
		c.next = batch
	}
	c.mu.Unlock()

	c.coalesced.Add(1)
	select {
	case <-batch.done:
		return batch.res, nil
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func (c *EpochCoalescer[T]) finishLeader(
	baseCtx context.Context,
	timeout time.Duration,
	query func(context.Context) T,
) {
	c.mu.Lock()
	pending := c.next
	c.next = nil
	if pending == nil {
		c.inFlight = false
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	go c.drain(pending, baseCtx, timeout, query)
}

func (c *EpochCoalescer[T]) drain(
	current *epochBatch[T],
	baseCtx context.Context,
	timeout time.Duration,
	query func(context.Context) T,
) {
	for current != nil {
		queryCtx, cancel := context.WithTimeout(baseCtx, timeout)
		c.checks.Add(1)
		res := query(queryCtx)
		cancel()

		current.res = res
		close(current.done)

		c.mu.Lock()
		current = c.next
		c.next = nil
		if current == nil {
			c.inFlight = false
		}
		c.mu.Unlock()
	}
}

// Checks returns the cumulative number of underlying epoch queries executed.
func (c *EpochCoalescer[T]) Checks() uint64 {
	if c == nil {
		return 0
	}
	return c.checks.Load()
}

// Coalesced returns the cumulative number of callers coalesced into a waiting batch.
func (c *EpochCoalescer[T]) Coalesced() uint64 {
	if c == nil {
		return 0
	}
	return c.coalesced.Load()
}
