package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	pgNotifyChannel       = "goby_bus"
	maxPGPayload          = 7500
	catchUpBatchSize      = 500
	outboxCleanupInterval = 5 * time.Minute
	pgCodeUndefinedTable  = "42P01"
)

// PGBus bridges Bus across homogeneous goby nodes via PostgreSQL LISTEN/NOTIFY
// backed by a durable cluster_events outbox for reconnect catch-up.
type PGBus struct {
	pool   *pgxpool.Pool
	nodeID string
	local  *MemoryBus

	seqMu   sync.Mutex
	lastSeq atomic.Int64
	seeded  atomic.Bool

	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

// NewPGBus starts a background LISTEN loop and outbox cleanup loop on pool and
// returns a distributed Bus. The listener lifecycle is owned by the PGBus and
// terminated by Close(), rather than being tied to a short-lived startup context.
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
	b.wg.Add(2)
	go b.listenLoop(runCtx)
	go b.cleanupLoop(runCtx)
	return b, nil
}

// Publish persists the event into cluster_events (when the table exists) to
// assign a monotonic sequence number, then emits it over PostgreSQL pg_notify.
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
	if preEncoded, err := json.Marshal(ev); err != nil {
		return err
	} else if len(preEncoded) > maxPGPayload {
		return fmt.Errorf("bus: payload %d bytes exceeds pg_notify limit %d", len(preEncoded), maxPGPayload)
	}

	payloadJSON := "{}"
	if len(raw) > 0 {
		payloadJSON = string(raw)
	}
	var seq int64
	if err := b.pool.QueryRow(
		ctx,
		"INSERT INTO cluster_events (topic, node_id, payload) VALUES ($1, $2, $3::jsonb) RETURNING seq",
		string(topic), b.nodeID, payloadJSON,
	).Scan(&seq); err != nil {
		if !isUndefinedTableErr(err) {
			return err
		}
	} else {
		ev.Seq = seq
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

// Close stops the LISTEN and cleanup loops and closes local dispatch.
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

	if !b.seeded.Load() {
		if err := b.seedLastSeq(ctx); err != nil {
			return err
		}
	} else {
		if err := b.catchUp(ctx); err != nil {
			return err
		}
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
		_ = b.dispatchDedup(ctx, ev)
	}
}

func (b *PGBus) seedLastSeq(ctx context.Context) error {
	var maxSeq int64
	err := b.pool.QueryRow(ctx, "SELECT COALESCE(MAX(seq), 0) FROM cluster_events").Scan(&maxSeq)
	if err != nil {
		if isUndefinedTableErr(err) {
			b.seeded.Store(true)
			return nil
		}
		return err
	}
	b.seqMu.Lock()
	if maxSeq > b.lastSeq.Load() {
		b.lastSeq.Store(maxSeq)
	}
	b.seeded.Store(true)
	b.seqMu.Unlock()
	return nil
}

func (b *PGBus) catchUp(ctx context.Context) error {
	cursor := b.lastSeq.Load()
	for {
		batch, err := b.fetchCatchUpBatch(ctx, cursor)
		if err != nil {
			if isUndefinedTableErr(err) {
				return nil
			}
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, ev := range batch {
			_ = b.dispatchDedup(ctx, ev)
		}
		lastInBatch := batch[len(batch)-1].Seq
		if lastInBatch <= cursor || len(batch) < catchUpBatchSize {
			return nil
		}
		cursor = lastInBatch
	}
}

func (b *PGBus) fetchCatchUpBatch(ctx context.Context, afterSeq int64) ([]Event, error) {
	rows, err := b.pool.Query(
		ctx,
		"SELECT seq, topic, node_id, payload, created_at FROM cluster_events WHERE seq > $1 ORDER BY seq ASC LIMIT 500",
		afterSeq,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var batch []Event
	for rows.Next() {
		var (
			ev           Event
			topicStr     string
			payloadBytes []byte
			createdAt    time.Time
		)
		if err := rows.Scan(&ev.Seq, &topicStr, &ev.NodeID, &payloadBytes, &createdAt); err != nil {
			return nil, err
		}
		ev.Topic = Topic(topicStr)
		ev.Payload = payloadBytes
		ev.Timestamp = createdAt.UTC()
		batch = append(batch, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return batch, nil
}

// dispatchDedup enforces monotonic sequence delivery for outbox-backed events
// so LISTEN notifications and reconnect catch-up never double-deliver, then
// forwards the event via local.Dispatch preserving its originating metadata.
func (b *PGBus) dispatchDedup(ctx context.Context, ev Event) error {
	if ev.Seq > 0 {
		b.seqMu.Lock()
		if ev.Seq <= b.lastSeq.Load() {
			b.seqMu.Unlock()
			return nil
		}
		b.lastSeq.Store(ev.Seq)
		b.seqMu.Unlock()
	}
	return b.local.Dispatch(ctx, ev)
}

func (b *PGBus) cleanupLoop(ctx context.Context) {
	defer b.wg.Done()
	ticker := time.NewTicker(outboxCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, _ = b.pool.Exec(cleanCtx, "DELETE FROM cluster_events WHERE created_at < now() - interval '1 hour'")
			cancel()
		}
	}
}

func isUndefinedTableErr(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgCodeUndefinedTable
}
