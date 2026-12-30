package metadata

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/netguard"
)

const (
	defaultBreakerFailureThreshold = 5
	defaultBreakerCooldown         = 30 * time.Second

	defaultTransientMaxRetries     = 2
	defaultTransientRetryBaseDelay = 100 * time.Millisecond
	maxTransientRetryDelay         = 2 * time.Second
)

// ErrProviderCircuitOpen is returned when a metadata provider's circuit breaker
// is open and short-circuiting outbound requests until its cooldown elapses.
var ErrProviderCircuitOpen = errors.New("metadata: provider circuit breaker open")

type circuitState uint8

const (
	circuitClosed circuitState = iota
	circuitOpen
	circuitHalfOpen
)

func (s circuitState) String() string {
	switch s {
	case circuitClosed:
		return "closed"
	case circuitOpen:
		return "open"
	case circuitHalfOpen:
		return "half-open"
	default:
		return "unknown"
	}
}

// circuitBreaker tracks consecutive transient failures for a single metadata
// provider and short-circuits outbound requests once failureThreshold is
// reached until cooldown elapses, then permits a single half-open probe.
type circuitBreaker struct {
	mu                  sync.Mutex
	state               circuitState
	consecutiveFailures int
	openedAt            time.Time
	probeInFlight       bool

	failureThreshold int
	cooldown         time.Duration
	now              func() time.Time
}

func newCircuitBreaker(failureThreshold int, cooldown time.Duration, now func() time.Time) *circuitBreaker {
	if failureThreshold <= 0 {
		failureThreshold = defaultBreakerFailureThreshold
	}
	if cooldown <= 0 {
		cooldown = defaultBreakerCooldown
	}
	if now == nil {
		now = time.Now
	}
	return &circuitBreaker{
		state:            circuitClosed,
		failureThreshold: failureThreshold,
		cooldown:         cooldown,
		now:              now,
	}
}

// Allow checks whether an outbound request may proceed. While open before
// cooldown elapses (or while a half-open probe is already in flight), it
// returns ErrProviderCircuitOpen immediately.
func (b *circuitBreaker) Allow() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case circuitClosed:
		return nil
	case circuitOpen:
		if b.now().Sub(b.openedAt) < b.cooldown {
			return ErrProviderCircuitOpen
		}
		b.state = circuitHalfOpen
		b.probeInFlight = true
		return nil
	case circuitHalfOpen:
		if b.probeInFlight {
			return ErrProviderCircuitOpen
		}
		b.probeInFlight = true
		return nil
	default:
		return nil
	}
}

// RecordSuccess resets the consecutive failure counter and closes the circuit.
func (b *circuitBreaker) RecordSuccess() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.consecutiveFailures = 0
	b.state = circuitClosed
	b.probeInFlight = false
	b.mu.Unlock()
}

// RecordFailure records one exhausted transient failure, opening the circuit at
// failureThreshold or immediately re-opening from half-open.
func (b *circuitBreaker) RecordFailure() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case circuitHalfOpen:
		b.state = circuitOpen
		b.openedAt = b.now()
		b.probeInFlight = false
		b.consecutiveFailures = b.failureThreshold
	case circuitClosed:
		b.consecutiveFailures++
		if b.consecutiveFailures >= b.failureThreshold {
			b.state = circuitOpen
			b.openedAt = b.now()
			b.probeInFlight = false
		}
	case circuitOpen:
		// Already opened by a concurrent request; do not extend openedAt.
	}
}

// ReleaseProbe clears an in-flight half-open probe slot without tripping or
// closing the circuit (for example, when the caller cancels its context).
func (b *circuitBreaker) ReleaseProbe() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.state == circuitHalfOpen {
		b.probeInFlight = false
	}
	b.mu.Unlock()
}

// State returns the current breaker state.
func (b *circuitBreaker) State() circuitState {
	if b == nil {
		return circuitClosed
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func isTransientHTTPStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || (statusCode >= 500 && statusCode <= 599)
}

func isAuthHTTPStatus(statusCode int) bool {
	return statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden
}

func isDeterministicClientHTTPStatus(statusCode int) bool {
	return statusCode >= 400 && statusCode < 500 &&
		statusCode != http.StatusTooManyRequests &&
		!isAuthHTTPStatus(statusCode)
}

// isTransientTransportError reports whether an HTTP client or body-read error
// represents a transient provider/network failure (timeouts, dial errors, EOF,
// resets) rather than caller cancellation or deterministic SSRF/URL rejection.
func isTransientTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, netguard.ErrBlockedAddress) || errors.Is(err, netguard.ErrInvalidURL) {
		return false
	}
	return true
}

func jitteredBackoff(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = defaultTransientRetryBaseDelay
	}
	delay := base << min(attempt, 6)
	if delay > maxTransientRetryDelay {
		delay = maxTransientRetryDelay
	}
	half := int64(delay / 2)
	if half <= 0 {
		return delay
	}
	return delay - delay/4 + time.Duration(rand.Int64N(half))
}

func parseRetryAfter(header string, now time.Time, maxDelay time.Duration) (time.Duration, bool) {
	raw := strings.TrimSpace(header)
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs < 0 {
			secs = 0
		}
		d := time.Duration(secs) * time.Second
		if maxDelay > 0 && d > maxDelay {
			d = maxDelay
		}
		return d, true
	}
	if t, err := http.ParseTime(raw); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		if maxDelay > 0 && d > maxDelay {
			d = maxDelay
		}
		return d, true
	}
	return 0, false
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
