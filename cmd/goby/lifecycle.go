package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const lifecycleRollbackTimeout = 10 * time.Second

type lifecycleHook struct {
	name  string
	start func(context.Context) error
	close func(context.Context) error
}

// lifecycleGroup coordinates component startup (FIFO with automatic LIFO rollback
// on partial failure) and shutdown (strict LIFO across all registered components).
type lifecycleGroup struct {
	mu      sync.Mutex
	hooks   []lifecycleHook
	started bool
	closed  bool
}

func (g *lifecycleGroup) Add(name string, start, closeFn func(context.Context) error) {
	g.mu.Lock()
	g.hooks = append(g.hooks, lifecycleHook{name: name, start: start, close: closeFn})
	g.mu.Unlock()
}

func (g *lifecycleGroup) AddCloser(name string, closeFn func(context.Context) error) {
	if closeFn == nil {
		return
	}
	g.Add(name, nil, closeFn)
}

// PrependCloser inserts a closer at the front of the group so it runs LAST
// during LIFO shutdown (e.g. owned storage registries and PostgreSQL pools).
func (g *lifecycleGroup) PrependCloser(name string, closeFn func(context.Context) error) {
	if closeFn == nil {
		return
	}
	g.mu.Lock()
	g.hooks = append([]lifecycleHook{{name: name, close: closeFn}}, g.hooks...)
	g.mu.Unlock()
}

// Start runs all registered start hooks in FIFO order. If any hook returns an
// error, all previously started hooks are rolled back in strict LIFO order and
// the group remains unstarted.
func (g *lifecycleGroup) Start(ctx context.Context) error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return errors.New("goby: node already closed")
	}
	if g.started {
		g.mu.Unlock()
		return nil
	}
	hooks := append([]lifecycleHook(nil), g.hooks...)
	g.mu.Unlock()

	startedIdx := make([]int, 0, len(hooks))
	for i, h := range hooks {
		if h.start == nil {
			continue
		}
		if err := h.start(ctx); err != nil {
			rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), lifecycleRollbackTimeout)
			for j := len(startedIdx) - 1; j >= 0; j-- {
				rh := hooks[startedIdx[j]]
				if rh.close != nil {
					_ = rh.close(rollbackCtx)
				}
			}
			cancelRollback()
			return fmt.Errorf("goby: start %s: %w", h.name, err)
		}
		startedIdx = append(startedIdx, i)
	}

	g.mu.Lock()
	if !g.closed {
		g.started = true
	}
	g.mu.Unlock()
	return nil
}

// Close runs every registered close hook in strict LIFO order, joining all errors.
// Close is idempotent.
func (g *lifecycleGroup) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	hooks := append([]lifecycleHook(nil), g.hooks...)
	g.mu.Unlock()

	var errs []error
	for i := len(hooks) - 1; i >= 0; i-- {
		if hooks[i].close != nil {
			if err := hooks[i].close(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (g *lifecycleGroup) isStarted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.started
}
