package library

import (
	"sync"
	"time"
)

const (
	seekIndexScanGrace   = 1500 * time.Millisecond
	seekIndexMaxYield    = 30 * time.Second
	seekIndexRecheck     = 500 * time.Millisecond
	maxSeekIndexStartups = 128

	// SeekIndexStartupWindow bounds a scheduling hint from playback preparation.
	SeekIndexStartupWindow = 3 * time.Second
)

// WithSeekIndexYieldPilot defers new automatic seek analysis, not playback or
// catalog publication. Without deferred video seek work this option is inert.
func WithSeekIndexYieldPilot() Option {
	return func(settings *storeOptions) error {
		settings.seekIndexYieldPilot = true
		return nil
	}
}

// The policy owns scheduling hints only, never a worker, source file, playback
// slot, or authority. Its lock does not cover I/O or callbacks.
type seekIndexYieldPolicy struct {
	mu     sync.Mutex
	active map[*SeekIndexStartup]struct{}
}

// SeekIndexStartupSource is an opaque route derived from a verified media
// snapshot. It is not a playback grant. Only the server's eligible start path
// uses it, after validating and registering a playable response.
type SeekIndexStartupSource struct {
	policy *seekIndexYieldPolicy
	domain string
}

func (s *Store) SeekIndexStartupSource(source MediaFile) SeekIndexStartupSource {
	if s == nil || s.seekIndexYield == nil || source.primaryReadProof == nil ||
		source.primaryReadProof.store != s || source.ReadVersion() == (MediaSourceReadVersion{}) {
		return SeekIndexStartupSource{}
	}
	_, domain, err := s.mediaSourceRootLane(source.primaryReadProof.hint)
	if err != nil {
		return SeekIndexStartupSource{}
	}
	return SeekIndexStartupSource{policy: s.seekIndexYield, domain: domain}
}

// SeekIndexStartup is a nonrenewable, process-local scheduling hint. Releasing
// a hint never substitutes for retiring any foreground resource.
type SeekIndexStartup struct {
	policy *seekIndexYieldPolicy
	domain string
	until  time.Time
}

func (source SeekIndexStartupSource) Begin(until time.Time) *SeekIndexStartup {
	if source.policy == nil {
		return nil
	}
	return source.policy.begin(source.domain, time.Now(), until)
}

func (policy *seekIndexYieldPolicy) begin(domain string, now, until time.Time) *SeekIndexStartup {
	remaining := min(until.Sub(now), SeekIndexStartupWindow)
	if remaining <= 0 {
		return nil
	}
	// Rebase the database-derived deadline onto the local monotonic clock.
	until = now.Add(remaining)
	policy.mu.Lock()
	defer policy.mu.Unlock()
	if policy.active == nil {
		policy.active = make(map[*SeekIndexStartup]struct{})
	}
	for hint := range policy.active {
		if !now.Before(hint.until) {
			delete(policy.active, hint)
		}
	}
	if len(policy.active) >= maxSeekIndexStartups {
		return nil
	}
	hint := &SeekIndexStartup{policy: policy, domain: domain, until: until}
	policy.active[hint] = struct{}{}
	return hint
}

func (hint *SeekIndexStartup) Release() {
	if hint == nil || hint.policy == nil {
		return
	}
	hint.policy.mu.Lock()
	delete(hint.policy.active, hint)
	hint.policy.mu.Unlock()
}

// retryAt is evaluated before the next actual item read, not during a running
// analyzer. A foreground start ordered after this check does not preempt it.
func (policy *seekIndexYieldPolicy) retryAt(domain string, now, grace, limit time.Time) time.Time {
	if !now.Before(limit) {
		return time.Time{}
	}
	if now.Before(grace) {
		if limit.Before(grace) {
			return limit
		}
		return grace
	}
	var until time.Time
	policy.mu.Lock()
	for hint := range policy.active {
		if hint.domain == domain && hint.until.After(until) {
			until = hint.until
		}
	}
	policy.mu.Unlock()
	if !now.Before(until) {
		return time.Time{}
	}
	// Use the existing task cadence to observe an early header or Stop, rather
	// than sleeping in a worker or promising to wait through an expired hint.
	if cap := now.Add(seekIndexRecheck); cap.Before(until) {
		until = cap
	}
	if limit.Before(until) {
		until = limit
	}
	return until
}
