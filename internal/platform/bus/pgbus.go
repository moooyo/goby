package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	pgNotifyChannel = "goby_bus"
	maxPGPayload    = 7500
)

// PGBus bridges Bus across homogeneous goby nodes via PostgreSQL LISTEN/NOTIFY.
type PGBus struct {
	pool   *pgxpool.Pool
	nodeID string
	local  *MemoryBus

	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

// NewPGBus starts a background LISTEN loop on pool and returns a distributed Bus.
// The listener lifecycle is owned by the PGBus and terminated by Close(), rather
// than being tied to a short-lived startup context.
func NewPGBus(_ context.Context, pool *pgxpool.Pool, nodeID string) (*PGBus, error) {
	if pool == nil {
		return nil, errors.New("bus: nil pgxpool")
	}
	runCtx, cancel := context.WithCancel(context.Background())
	b := &PGBus{
		pool:   pool,
		nodeID: nodeID,
		local:  NewMemoryBus(nodeID),
		cancel: cancel,
	}
	b.wg.Add(1)
	go b.listenLoop(runCtx)
	return b, nil
}

// Publish emits an event over PostgreSQL pg_notify and also dispatches locally.
func (b *PGBus) Publish(ctx context.Context, topic Topic, payload any) error {
	var raw json.RawMessage
	if payload != nil {
		if rm, ok := payload.(json.RawMessage); ok {
			raw = rm
		} else {
			data, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			raw = data
		}
	}
	ev := Event{
		Topic:     topic,
		NodeID:    b.nodeID,
		Timestamp: time.Now().UTC(),
		Payload:   raw,
	}
	encoded, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if len(encoded) > maxPGPayload {
		return fmt.Errorf("bus: payload %d bytes exceeds pg_notify limit %d", len(encoded), maxPGPayload)
	}
	if _, err := b.pool.Exec(ctx, "SELECT pg_notify($1, $2)", pgNotifyChannel, string(encoded)); err != nil {
		return err
	}
	return nil
}

// Subscribe registers a handler for topic.
func (b *PGBus) Subscribe(topic Topic, handler Handler) func() {
	return b.local.Subscribe(topic, handler)
}

// Close stops the LISTEN loop and closes local dispatch.
func (b *PGBus) Close() error {
	b.once.Do(func() {
		b.cancel()
		b.wg.Wait()
		_ = b.local.Close()
	})
	return nil
}

func (b *PGBus) listenLoop(ctx context.Context) {
	defer b.wg.Done()
	backoff := 100 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		err := b.listenOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 3*time.Second {
				backoff *= 2
			}
		} else {
			backoff = 100 * time.Millisecond
		}
	}
}

func (b *PGBus) listenOnce(ctx context.Context) error {
	conn, err := b.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "LISTEN "+pgNotifyChannel); err != nil {
		return err
	}
	pgConn := conn.Conn()
	for {
		notif, err := pgConn.WaitForNotification(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, pgx.ErrTxClosed) {
				return nil
			}
			return err
		}
		var ev Event
		if err := json.Unmarshal([]byte(notif.Payload), &ev); err != nil {
			continue
		}
		_ = b.local.Publish(ctx, ev.Topic, ev.Payload)
	}
}
