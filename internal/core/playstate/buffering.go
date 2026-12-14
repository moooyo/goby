package playstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	BufferingLimitSerial   = 1
	BufferingLimitParallel = 4
)

var (
	ErrBufferingPolicyUnavailable = errors.New("playstate: buffering policy unavailable")
	ErrBufferingPolicyClosed      = errors.New("playstate: buffering policy closed")
)

type bufferingPolicyEvent struct {
	Enabled  *bool `json:"enabled"`
	Revision int64 `json:"revision"`
}

type loadBuffering func(context.Context) (enabled bool, revision int64, found bool, err error)
type saveBuffering func(context.Context, bool) (enabled bool, revision int64, err error)

// BufferingPolicy serializes rare administrative writes and reloads, never media
// reads. An unconfigured server allows opt-in; failed reloads enforce one lane.
type BufferingPolicy struct {
	enabled  atomic.Bool
	mu       sync.Mutex
	revision int64
	closed   bool
	load     loadBuffering
	save     saveBuffering
	publish  bus.Bus // nil when the database transaction publishes the event
	unsub    func()
	retry    chan struct{}
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func NewBufferingPolicy(ctx context.Context, pool *pgxpool.Pool, b bus.Bus) (*BufferingPolicy, error) {
	if pool == nil {
		return newBufferingPolicy(ctx, b, nil, nil)
	}
	load := func(ctx context.Context) (bool, int64, bool, error) {
		var enabled bool
		var revision int64
		err := pool.QueryRow(ctx, `SELECT parallel_downloads_enabled, revision FROM playback_buffering_policy WHERE id = 1`).Scan(&enabled, &revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return true, 0, false, nil
		}
		return enabled, revision, true, err
	}
	pgBus, _ := b.(*bus.PGBus)
	save := func(ctx context.Context, enabled bool) (bool, int64, error) {
		var revision int64
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `
				INSERT INTO playback_buffering_policy (id, parallel_downloads_enabled) VALUES (1, $1)
				ON CONFLICT (id) DO UPDATE SET parallel_downloads_enabled = EXCLUDED.parallel_downloads_enabled,
					revision = playback_buffering_policy.revision + 1, updated_at = now()
				RETURNING revision`, enabled).Scan(&revision)
			if err == nil && pgBus != nil {
				_, err = pgBus.PublishTx(ctx, tx, bus.TopicPlaybackBuffering, bufferingPolicyEvent{&enabled, revision})
			}
			return err
		})
		return enabled, revision, err
	}
	return newBufferingPolicy(ctx, b, load, save)
}

func newBufferingPolicy(ctx context.Context, b bus.Bus, load loadBuffering, save saveBuffering) (*BufferingPolicy, error) {
	p := &BufferingPolicy{load: load, save: save, publish: b}
	if _, ok := b.(*bus.PGBus); ok && save != nil {
		p.publish = nil
	}
	p.enabled.Store(true)
	if load != nil {
		p.retry = make(chan struct{}, 1)
	}
	if b != nil {
		updates := b.Subscribe(bus.TopicPlaybackBuffering, p.onUpdate)
		reset := b.Subscribe(bus.TopicEpochReset, func(ctx context.Context, _ bus.Event) { _ = p.Reload(ctx) })
		p.unsub = func() { updates(); reset() }
	}
	if load != nil {
		if err := p.Reload(ctx); err != nil {
			p.Close()
			return nil, fmt.Errorf("load buffering policy: %w", err)
		}
		runCtx, cancel := context.WithCancel(context.Background())
		p.cancel = cancel
		p.wg.Add(1)
		go p.retryLoop(runCtx)
	}
	return p, nil
}

func (p *BufferingPolicy) Enabled() bool { return p != nil && p.enabled.Load() }

func (p *BufferingPolicy) Limit() int {
	if p.Enabled() {
		return BufferingLimitParallel
	}
	return BufferingLimitSerial
}

func (p *BufferingPolicy) SetEnabled(ctx context.Context, enabled bool) error {
	if p == nil {
		return ErrBufferingPolicyUnavailable
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ErrBufferingPolicyClosed
	}
	rev := p.revision + 1
	if p.save != nil {
		var err error
		enabled, rev, err = p.save(ctx, enabled)
		if err != nil {
			p.mu.Unlock()
			return err
		}
	}
	p.revision = rev
	p.enabled.Store(enabled)
	p.mu.Unlock()
	// MemoryBus invokes subscribers synchronously, including this node.
	if p.publish != nil {
		return p.publish.Publish(ctx, bus.TopicPlaybackBuffering, bufferingPolicyEvent{&enabled, rev})
	}
	return nil
}

func (p *BufferingPolicy) onUpdate(ctx context.Context, ev bus.Event) {
	if p.load != nil {
		// Treat notifications as invalidations: even an old event replayed after
		// dataset restore must never override a newer administrative decision.
		_ = p.Reload(ctx)
		return
	}
	var event bufferingPolicyEvent
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	if json.Unmarshal(ev.Payload, &event) != nil || event.Enabled == nil || event.Revision < 1 {
		p.enabled.Store(false)
	} else if event.Revision > p.revision {
		p.enabled.Store(*event.Enabled)
		p.revision = event.Revision
	}
}

// Reload also runs after capturing the startup bus watermark, before replay.
func (p *BufferingPolicy) Reload(ctx context.Context) error {
	if p == nil || p.load == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrBufferingPolicyClosed
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	enabled, rev, found, err := p.load(ctx)
	if err != nil {
		p.enabled.Store(false)
		select {
		case p.retry <- struct{}{}:
		default:
		}
		return err
	}
	p.revision = rev
	p.enabled.Store(!found || enabled)
	return nil
}

// Only failed reads schedule a retry. Normal playback does no polling.
func (p *BufferingPolicy) retryLoop(ctx context.Context) {
	defer p.wg.Done()
	delay := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.retry:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if p.Reload(ctx) == nil {
			delay = time.Second
		} else {
			delay = min(2*delay, 5*time.Second)
		}
	}
}

func (p *BufferingPolicy) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	if p.unsub != nil {
		p.unsub()
	}
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}
