package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const lifecycleRollbackTimeout = 10 * time.Second

var errNodeClosed = errors.New("goby: node already closed")

type lifecycleHook struct {
	name  string
	start func(context.Context) error
	close func(context.Context) error
}

// lifecycleGroup coordinates FIFO startup (with automatic LIFO rollback on
// partial failure or concurrent Close) and strict LIFO shutdown. Start/Close
// transitions are serialized by opMu; lock order is strictly opMu -> mu.
type lifecycleGroup struct {
	opMu           sync.Mutex
	closeRequested atomic.Bool

	mu          sync.Mutex
	hooks       []lifecycleHook
	starting    bool
	startCancel context.CancelFunc
	started     bool
	closed      bool
}

func (g *lifecycleGroup) Add(name string, start, closeFn func(context.Context) error) {
	g.mu.Lock()
	g.hooks = append(g.hooks, lifecycleHook{name: name, start: start, close: closeFn})
	g.mu.Unlock()
}

func (g *lifecycleGroup) AddCloser(name string, closeFn func(context.Context) error) {
	if closeFn != nil {
		g.Add(name, nil, closeFn)
	}
}

// PrependCloser inserts a closer at the front so it runs LAST during LIFO shutdown.
func (g *lifecycleGroup) PrependCloser(name string, closeFn func(context.Context) error) {
	if closeFn == nil {
		return
	}
	g.mu.Lock()
	g.hooks = append([]lifecycleHook{{name: name, close: closeFn}}, g.hooks...)
	g.mu.Unlock()
}

// Start runs registered start hooks in FIFO order, serialized against concurrent
// Start and Close calls. On hook failure or concurrent Close, already-started
// hooks roll back in strict LIFO order and the group stays unstarted.
func (g *lifecycleGroup) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	g.opMu.Lock()
	defer g.opMu.Unlock()

	g.mu.Lock()
	if g.closed || g.closeRequested.Load() {
		g.mu.Unlock()
		return errNodeClosed
	}
	if g.started {
		g.mu.Unlock()
		return nil
	}
	runCtx, startCancel := context.WithCancel(ctx)
	g.starting, g.startCancel = true, startCancel
	hooks := append([]lifecycleHook(nil), g.hooks...)
	g.mu.Unlock()

	startedIdx := make([]int, 0, len(hooks))
	succeeded := false
	defer func() {
		if !succeeded {
			g.mu.Lock()
			g.starting, g.startCancel = false, nil
			g.mu.Unlock()
		}
	}()

	for i, h := range hooks {
		if g.closeRequested.Load() {
			g.rollback(hooks, startedIdx, startCancel)
			return errNodeClosed
		}
		if h.start == nil {
			continue
		}
		if err := h.start(runCtx); err != nil {
			g.rollback(hooks, startedIdx, startCancel)
			return fmt.Errorf("goby: start %s: %w", h.name, err)
		}
		startedIdx = append(startedIdx, i)
	}

	g.mu.Lock()
	if g.closed || g.closeRequested.Load() {
		g.mu.Unlock()
		g.rollback(hooks, startedIdx, startCancel)
		return errNodeClosed
	}
	g.starting, g.started, succeeded = false, true, true
	g.mu.Unlock()
	return nil
}

func (g *lifecycleGroup) rollback(hooks []lifecycleHook, startedIdx []int, startCancel context.CancelFunc) {
	if len(startedIdx) > 0 {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), lifecycleRollbackTimeout)
		for j := len(startedIdx) - 1; j >= 0; j-- {
			if rh := hooks[startedIdx[j]]; rh.close != nil {
				_ = rh.close(rollbackCtx)
			}
		}
		cancel()
	}
	if startCancel != nil {
		startCancel()
	}
}

// Close aborts any in-progress Start, waits for opMu, and runs all registered
// close hooks in strict LIFO order. Close is idempotent.
func (g *lifecycleGroup) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	g.closeRequested.Store(true)
	g.mu.Lock()
	var interruptCancel context.CancelFunc
	if g.starting {
		interruptCancel = g.startCancel
	}
	g.mu.Unlock()
	if interruptCancel != nil {
		interruptCancel()
	}

	g.opMu.Lock()
	defer g.opMu.Unlock()

	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed, g.started = true, false
	finalCancel := g.startCancel
	g.startCancel = nil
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
	if finalCancel != nil {
		finalCancel()
	}
	return errors.Join(errs...)
}

func (g *lifecycleGroup) isStarted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.started
}
