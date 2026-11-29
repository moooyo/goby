package transcode

import (
	"context"
	"fmt"
	"time"

	"github.com/moooyo/goby/internal/diagnostics"
)

const cacheAccountingWaitBudget = time.Second

// ErrCacheAccountingWaitTimeout is returned directly only when known pending
// accounting outlasted the wait, no job was accepted, and input cleanup succeeded.
// A joined error is not proof of clean retirement.
var ErrCacheAccountingWaitTimeout = fmt.Errorf("%w: pending cache accounting did not settle", ErrOutputUnavailable)

type cacheAccountingWaitKey struct{}

// WithCacheAccountingWait opts a file-video HLS admission into a short wait for
// a known incomplete cache census. Unknown accounting still fails closed.
func WithCacheAccountingWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, cacheAccountingWaitKey{}, true)
}

// CacheAccountingWaitEnabled also checks the fixed plan scope. A context
// opt-in cannot extend the wait to other kinds of transcodes.
func CacheAccountingWaitEnabled(ctx context.Context, plan Plan) bool {
	if ctx == nil || plan.SourceMode != "" || plan.OutputMode != "" || plan.Container != "ts" || plan.VideoStreamIndex < 0 || plan.DurationTicks <= 0 {
		return false
	}
	enabled, _ := ctx.Value(cacheAccountingWaitKey{}).(bool)
	return enabled
}

// A waiter snapshots the channel with mu held while observing pending state.
// It is separate from the scheduler's single-consumer wake channel.
func (m *Manager) accountingChangeLocked() <-chan struct{} {
	if m.accountingChanged == nil {
		m.accountingChanged = make(chan struct{})
	}
	return m.accountingChanged
}

func (m *Manager) notifyAccountingChangedLocked() {
	if m.accountingChanged != nil {
		close(m.accountingChanged)
		m.accountingChanged = nil
	}
}

func (m *Manager) markCacheFailedLocked() {
	m.cacheFailed = true
	m.notifyAccountingChangedLocked()
}

// A nonnil channel is an invitation to wait, not permission to admit. Take it
// under mu and release all manager/filesystem locks before waiting on it.
func (m *Manager) accountingAdmissionLocked(ctx context.Context, wait bool) (<-chan struct{}, error) {
	switch {
	case m.unaccountedJobs != 0:
		captureCacheAccountingFailure(ctx, true)
		return nil, ErrOutputUnavailable
	case m.pendingAccountingJobs == 0:
		return nil, nil
	case !wait:
		captureCacheAccountingFailure(ctx, false)
		return nil, ErrOutputUnavailable
	default:
		return m.accountingChangeLocked(), nil
	}
}

func (m *Manager) accountingWaitState(ctx context.Context, deadline time.Time, spec Spec) (<-chan struct{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.closing {
		return nil, ErrManagerClosed
	}
	if m.cacheFailed {
		diagnostics.CapturePlaybackFailure(ctx, diagnostics.PlaybackFailure{Stage: "hls_cache_health", ErrorClass: "cache_unavailable"})
		return nil, ErrOutputUnavailable
	}
	if m.playbackStoppedLocked(spec) {
		return nil, ErrJobCancelled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if existing := m.bySpec[spec]; existing != nil && existing.stopCode == "" {
		return nil, nil
	}
	if m.unaccountedJobs == 0 && (m.accountingSettledAt.After(deadline) ||
		m.pendingAccountingJobs != 0 && !time.Now().Before(deadline)) {
		// Clearing pending after the deadline must not admit a fresh job,
		// even if the waiter was delayed reacquiring the mutex.
		captureCacheAccountingFailure(ctx, false)
		return nil, ErrCacheAccountingWaitTimeout
	}
	return m.accountingAdmissionLocked(ctx, true)
}

func (m *Manager) waitForCacheAccounting(ctx, budget context.Context, spec Spec, change <-chan struct{}) error {
	deadline, _ := budget.Deadline()
	for change != nil {
		select {
		case <-change:
		case <-budget.Done():
		}
		var err error
		change, err = m.accountingWaitState(ctx, deadline, spec)
		if err != nil {
			return err
		}
	}
	return nil
}
