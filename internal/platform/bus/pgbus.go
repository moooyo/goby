package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	pgNotifyChannel             = "goby_bus"
	maxPGPayload                = 7500
	notifyBatchSize             = 256
	catchUpBatchSize            = 500
	defaultNotifyDebounce       = 5 * time.Millisecond
	defaultSafetyPollInterval   = 5 * time.Second
	outboxCleanupInterval       = 5 * time.Minute
	outboxCleanupBatchSize      = 5000
	outboxRetention             = 1 * time.Hour
	outboxCleanupDeadlineMargin = 1 * time.Second
	outboxCleanupLockKey        = int64(0x676f6279_6576636c) // "gobyevcl"
	pgCodeUndefinedTable        = "42P01"
)

var maxTimestampForSizeCheck = time.Date(2026, 12, 31, 23, 59, 59, 999999999, time.UTC)

// pgNotifyRef is the tiny (<160 byte) pointer envelope sent over pg_notify for
// durable state topics so arbitrary-sized payloads live exclusively in cluster_events.
type pgNotifyRef struct {
	Seq    int64  `json:"seq"`
	Topic  Topic  `json:"topic"`
	NodeID string `json:"node_id,omitempty"`
	Ref    bool   `json:"ref"`
}

// pgNotifyEnvelope decodes both durable seq-only pointer notifications (Ref=true)
// and inline ephemeral signaling notifications (Ref=false).
type pgNotifyEnvelope struct {
	Seq       int64           `json:"seq,omitempty"`
	Topic     Topic           `json:"topic"`
	NodeID    string          `json:"node_id,omitempty"`
	Timestamp time.Time       `json:"ts"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Ref       bool            `json:"ref,omitempty"`
}

// mvccCursor tracks a strictly monotonic composite (TxID, Seq) consumption
// watermark for cluster_events drained strictly behind pg_snapshot_xmin().
// Because PostgreSQL guarantees no transaction with txid < xmin can ever commit
// in the future, ordered draining eliminates timeout-based gap tracking entirely.
type mvccCursor struct {
	mu  sync.Mutex
	cur Watermark
	now func() time.Time
}

func (c *mvccCursor) nowTime() time.Time {
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

// Seed monotonically advances the cursor to wm (used on startup or epoch reset).
func (c *mvccCursor) Seed(wm Watermark) {
	c.mu.Lock()
	if wm.After(c.cur) {
		c.cur = wm
	}
	c.mu.Unlock()
}

// Current returns the highest committed Watermark accepted so far.
func (c *mvccCursor) Current() Watermark {
	c.mu.Lock()
	v := c.cur
	c.mu.Unlock()
	return v
}

// Accept records wm and returns true iff wm strictly follows the current cursor
// (or is zero for ephemeral events), enforcing at-most-once ordered delivery.
func (c *mvccCursor) Accept(wm Watermark) bool {
	if wm.IsZero() {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !wm.After(c.cur) {
		return false
	}
	c.cur = wm
	return true
}

// PGBus bridges Bus across homogeneous goby nodes via dual-channel PostgreSQL
// LISTEN/NOTIFY backed by an MVCC-fenced (txid, seq) cluster_events log:
//   - Durable state topics (TopicRevocation, TopicPlaystate, TopicKeyRotation,
//     TopicPlaybackBuffering)
//     persist arbitrary-sized JSON payloads in cluster_events, wake peers with
//     a tiny (<160 byte) pg_notify ref, and drain strictly behind
//     pg_snapshot_xmin(pg_current_snapshot()) in ascending (txid, seq) order.
//   - Ephemeral signaling topics (TopicCatalogWakeup, TopicJobsWakeup,
//     TopicLiveSession, TopicWorkerState, TopicSeekPreempt) use pure pg_notify
//     with zero cluster_events writes.
type PGBus struct {
	pool   *pgxpool.Pool
	nodeID string
	local  *MemoryBus

	cursor  mvccCursor
	drainMu sync.Mutex // serializes ordered MVCC drains across LISTEN reconnect and notify loops
	seeded  atomic.Bool

	notifyCh           chan struct{}
	notifyDebounce     time.Duration
	safetyPollInterval time.Duration
	notifyLoopActive   atomic.Bool
	cleanupBatchSize   int

	// Test hooks for deterministic in-process verification without a live PG socket.
	fetchCatchUpFn      func(ctx context.Context, after Watermark) ([]Event, error)
	fetchPrunedFloorFn  func(ctx context.Context) (Watermark, error)
	execNotifyFn        func(ctx context.Context, channel, payload string) error
	insertOutboxFn      func(ctx context.Context, topic Topic, nodeID, payloadJSON string) (int64, time.Time, error)
	deleteOutboxBatchFn func(ctx context.Context, cutoff time.Time, limit int) (int64, error)

	startMu sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	once    sync.Once
}

var _ StateStream = (*PGBus)(nil)

// NewPGBusDeferred constructs a PGBus without launching background LISTEN/drain
// loops so callers can capture CurrentWatermark, load initial snapshots
// (WarmRevocations / RefreshAll), and then invoke StartFrom(ctx, W0) with zero
// events lost between snapshot load and LISTEN start. Publish works immediately.
func NewPGBusDeferred(pool *pgxpool.Pool, nodeID string) (*PGBus, error) {
	if pool == nil {
		return nil, errors.New("bus: nil pgxpool")
	}
	return &PGBus{
		pool:               pool,
		nodeID:             nodeID,
		local:              NewMemoryBus(nodeID),
		notifyCh:           make(chan struct{}, 1),
		notifyDebounce:     defaultNotifyDebounce,
		safetyPollInterval: defaultSafetyPollInterval,
	}, nil
}

// NewPGBus starts background LISTEN, MVCC drain, and cleanup loops on pool
// and returns a distributed Bus. The listener lifecycle is owned by the PGBus
// and terminated by Close(), rather than being tied to a short-lived startup context.
func NewPGBus(_ context.Context, pool *pgxpool.Pool, nodeID string) (*PGBus, error) {
	b, err := NewPGBusDeferred(pool, nodeID)
	if err != nil {
		return nil, err
	}
	b.startLoops()
	return b, nil
}

// CurrentWatermark returns the highest committed (txid, seq) watermark in
// cluster_events strictly behind pg_snapshot_xmin(pg_current_snapshot()).
// Callers capture W0 := CurrentWatermark(ctx) before warming in-memory caches
// and then call StartFrom(ctx, W0) so no event committed during warmup can ever
// be skipped even under concurrent out-of-order PostgreSQL commits.
func (b *PGBus) CurrentWatermark(ctx context.Context) (Watermark, error) {
	if b == nil || b.pool == nil {
		return Watermark{}, nil
	}
	var (
		txidText string
		seq      int64
	)
	err := b.pool.QueryRow(ctx, `
		SELECT COALESCE(txid::text, '0'), COALESCE(seq, 0)
		FROM cluster_events
		WHERE txid < pg_snapshot_xmin(pg_current_snapshot())
		ORDER BY txid DESC, seq DESC
		LIMIT 1`,
	).Scan(&txidText, &seq)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || isUndefinedTableErr(err) {
			return Watermark{}, nil
		}
		return Watermark{}, err
	}
	txid, err := strconv.ParseUint(txidText, 10, 64)
	if err != nil {
		return Watermark{}, fmt.Errorf("bus: parse cluster_events watermark txid %q: %w", txidText, err)
	}
	return Watermark{TxID: txid, Seq: seq}, nil
}

// StartFrom locks the initial consumption cursor at watermark and launches the
// background LISTEN, MVCC drain, and cleanup loops. Every durable event strictly
// after watermark is guaranteed to be replayed in (txid, seq) order.
func (b *PGBus) StartFrom(ctx context.Context, watermark Watermark) error {
	b.startMu.Lock()
	if b.closed {
		b.startMu.Unlock()
		return ErrClosed
	}
	if b.started {
		b.startMu.Unlock()
		return nil
	}
	if !watermark.IsZero() {
		b.cursor.Seed(watermark)
	}
	b.seeded.Store(true)
	if b.pool == nil {
		b.started = true
		b.startMu.Unlock()
		return b.drainCommitted(ctx)
	}
	b.startLoopsLocked()
	b.startMu.Unlock()
	return nil
}

func (b *PGBus) startLoops() {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	if b.started || b.closed {
		return
	}
	b.startLoopsLocked()
}

func (b *PGBus) startLoopsLocked() {
	if b.notifyCh == nil {
		b.notifyCh = make(chan struct{}, 1)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.started = true
	b.notifyLoopActive.Store(true)
	b.wg.Add(3)
	go b.listenLoop(runCtx)
	go b.notifyFetchLoop(runCtx)
	go b.cleanupLoop(runCtx)
}

// validatePGEventSize checks that an inline ephemeral pg_notify event will fit
// within maxPGPayload even after worst-case sequence and nanosecond timestamp fields.
func validatePGEventSize(ev Event) error {
	probe := ev
	probe.Seq = math.MaxInt64
	probe.Timestamp = maxTimestampForSizeCheck
	encoded, err := json.Marshal(probe)
	if err != nil {
		return err
	}
	if len(encoded) > maxPGPayload {
		return fmt.Errorf("bus: payload %d bytes exceeds pg_notify limit %d", len(encoded), maxPGPayload)
	}
	return nil
}

func marshalPayload(payload any) (json.RawMessage, error) {
	if payload == nil {
		return nil, nil
	}
	if rm, ok := payload.(json.RawMessage); ok {
		return rm, nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// PublishTx publishes an event inside an existing PostgreSQL transaction.
//   - For durable state topics (IsDurableTopic == true), it inserts the full
//     arbitrary-sized JSON payload into cluster_events (recording pg_current_xact_id())
//     and emits a tiny (<160 byte) seq pointer envelope via pg_notify in the same
//     transaction, returning the assigned BIGSERIAL seq.
//   - For ephemeral signaling topics, it emits an inline pg_notify directly in
//     tx with zero cluster_events writes and returns seq 0.
func (b *PGBus) PublishTx(ctx context.Context, tx pgx.Tx, topic Topic, payload any) (int64, error) {
	if b == nil {
		return 0, errors.New("bus: nil PGBus")
	}
	if tx == nil {
		return 0, errors.New("bus: nil pgx.Tx")
	}
	raw, err := marshalPayload(payload)
	if err != nil {
		return 0, err
	}

	if !IsDurableTopic(topic) {
		ev := Event{
			Topic:     topic,
			NodeID:    b.nodeID,
			Timestamp: time.Now().UTC(),
			Payload:   raw,
		}
		if err := validatePGEventSize(ev); err != nil {
			return 0, err
		}
		encoded, err := json.Marshal(ev)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", pgNotifyChannel, string(encoded)); err != nil {
			return 0, err
		}
		return 0, nil
	}

	payloadJSON := "{}"
	if len(raw) > 0 {
		payloadJSON = string(raw)
	}
	var seq int64
	if err := tx.QueryRow(
		ctx,
		"INSERT INTO cluster_events (topic, node_id, payload) VALUES ($1, $2, $3::jsonb) RETURNING seq",
		string(topic), b.nodeID, payloadJSON,
	).Scan(&seq); err != nil {
		return 0, err
	}

	refJSON, err := json.Marshal(pgNotifyRef{
		Seq:    seq,
		Topic:  topic,
		NodeID: b.nodeID,
		Ref:    true,
	})
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", pgNotifyChannel, string(refJSON)); err != nil {
		return 0, err
	}
	return seq, nil
}

// Publish emits an event over the dual-channel PostgreSQL bus:
//   - Durable topics (TopicRevocation, TopicPlaystate, TopicKeyRotation,
//     TopicPlaybackBuffering) write
//     full JSON payloads of any size into cluster_events and send a tiny seq
//     pointer envelope over pg_notify in the same transaction.
//   - Ephemeral topics (TopicCatalogWakeup, TopicJobsWakeup, TopicLiveSession,
//     TopicWorkerState, TopicSeekPreempt) send compact JSON directly over
//     pg_notify with zero writes to cluster_events.
func (b *PGBus) Publish(ctx context.Context, topic Topic, payload any) error {
	raw, err := marshalPayload(payload)
	if err != nil {
		return err
	}

	if !IsDurableTopic(topic) {
		ev := Event{
			Topic:     topic,
			NodeID:    b.nodeID,
			Timestamp: time.Now().UTC(),
			Payload:   raw,
		}
		if err := validatePGEventSize(ev); err != nil {
			return err
		}
		encoded, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if b.execNotifyFn != nil {
			return b.execNotifyFn(ctx, pgNotifyChannel, string(encoded))
		}
		_, err = b.pool.Exec(ctx, "SELECT pg_notify($1, $2)", pgNotifyChannel, string(encoded))
		return err
	}

	payloadJSON := "{}"
	if len(raw) > 0 {
		payloadJSON = string(raw)
	}
	if b.insertOutboxFn != nil {
		seq, _, err := b.insertOutboxFn(ctx, topic, b.nodeID, payloadJSON)
		if err != nil {
			return err
		}
		refJSON, err := json.Marshal(pgNotifyRef{
			Seq:    seq,
			Topic:  topic,
			NodeID: b.nodeID,
			Ref:    true,
		})
		if err != nil {
			return err
		}
		if b.execNotifyFn != nil {
			return b.execNotifyFn(ctx, pgNotifyChannel, string(refJSON))
		}
		return nil
	}

	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := b.PublishTx(ctx, tx, topic, raw); err != nil {
		if isUndefinedTableErr(err) {
			_ = tx.Rollback(ctx)
			ev := Event{
				Topic:     topic,
				NodeID:    b.nodeID,
				Timestamp: time.Now().UTC(),
				Payload:   raw,
			}
			if vErr := validatePGEventSize(ev); vErr != nil {
				return vErr
			}
			encoded, mErr := json.Marshal(ev)
			if mErr != nil {
				return mErr
			}
			_, nErr := b.pool.Exec(ctx, "SELECT pg_notify($1, $2)", pgNotifyChannel, string(encoded))
			return nErr
		}
		return err
	}
	return tx.Commit(ctx)
}

// Subscribe registers a handler for topic.
func (b *PGBus) Subscribe(topic Topic, handler Handler) func() {
	return b.local.Subscribe(topic, handler)
}

// Close stops the LISTEN, MVCC drain, and cleanup loops and closes local dispatch.
func (b *PGBus) Close() error {
	b.once.Do(func() {
		b.startMu.Lock()
		b.closed = true
		cancel := b.cancel
		b.startMu.Unlock()
		if cancel != nil {
			cancel()
		}
		b.wg.Wait()
		_ = b.local.Close()
	})
	return nil
}

func (b *PGBus) signalNotifyFetch() {
	if b.notifyCh == nil {
		return
	}
	select {
	case b.notifyCh <- struct{}{}:
	default:
	}
}

func (b *PGBus) emitEpochReset(ctx context.Context, reason string, fromSeq, toSeq int64) {
	raw, err := json.Marshal(EpochResetPayload{
		Reason:  reason,
		FromSeq: fromSeq,
		ToSeq:   toSeq,
	})
	if err != nil {
		return
	}
	_ = b.local.Dispatch(ctx, Event{
		Topic:     TopicEpochReset,
		NodeID:    b.nodeID,
		Timestamp: b.cursor.nowTime(),
		Payload:   raw,
	})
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
		if err := b.seedWatermark(ctx); err != nil {
			return err
		}
	} else {
		if err := b.drainCommitted(ctx); err != nil {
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
		_ = b.handleNotificationPayload(ctx, notif.Payload)
	}
}

func (b *PGBus) handleNotificationPayload(ctx context.Context, rawPayload string) error {
	var env pgNotifyEnvelope
	if err := json.Unmarshal([]byte(rawPayload), &env); err != nil {
		return nil
	}
	if env.Ref && env.Seq > 0 {
		if b.notifyLoopActive.Load() {
			b.signalNotifyFetch()
			return nil
		}
		return b.drainCommitted(ctx)
	}
	return b.dispatchOrdered(ctx, Event{
		Seq:       env.Seq,
		Topic:     env.Topic,
		NodeID:    env.NodeID,
		Timestamp: env.Timestamp,
		Payload:   env.Payload,
	})
}

func (b *PGBus) notifyFetchLoop(ctx context.Context) {
	defer b.wg.Done()
	debounce := b.notifyDebounce
	if debounce < 0 {
		debounce = 0
	}
	pollInterval := b.safetyPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultSafetyPollInterval
	}
	safetyTicker := time.NewTicker(pollInterval)
	defer safetyTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-safetyTicker.C:
		case <-b.notifyCh:
			if debounce > 0 {
				timer := time.NewTimer(debounce)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			// Coalesce any additional wakeups that arrived during the debounce window.
			select {
			case <-b.notifyCh:
			default:
			}
		}

		fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_ = b.drainCommitted(fetchCtx)
		cancel()
	}
}

func (b *PGBus) seedWatermark(ctx context.Context) error {
	wm, err := b.CurrentWatermark(ctx)
	if err != nil {
		return err
	}
	b.cursor.Seed(wm)
	b.seeded.Store(true)
	return nil
}

// drainCommitted replays all committed cluster_events rows strictly after the
// current MVCC (txid, seq) cursor and strictly behind pg_snapshot_xmin().
// If retention pruning has advanced past the local cursor, it advances to the
// pruned floor and emits TopicEpochReset so subscribers reload full snapshots.
func (b *PGBus) drainCommitted(ctx context.Context) error {
	b.drainMu.Lock()
	defer b.drainMu.Unlock()

	cursor := b.cursor.Current()

	floor, err := b.fetchPrunedFloor(ctx)
	if err != nil {
		if isUndefinedTableErr(err) {
			return nil
		}
		return err
	}
	if !floor.IsZero() && cursor.Behind(floor) {
		prevSeq := cursor.Seq
		b.cursor.Seed(floor)
		b.emitEpochReset(ctx, "outbox_purged", prevSeq, floor.Seq)
		cursor = floor
	}

	for {
		batch, err := b.fetchBatchAfter(ctx, cursor, catchUpBatchSize)
		if err != nil {
			if isUndefinedTableErr(err) {
				return nil
			}
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, ev := range batch {
			_ = b.dispatchOrdered(ctx, ev)
		}
		lastWM := batch[len(batch)-1].Watermark()
		if !lastWM.After(cursor) || len(batch) < catchUpBatchSize {
			break
		}
		cursor = lastWM
	}
	return nil
}

func (b *PGBus) fetchPrunedFloor(ctx context.Context) (Watermark, error) {
	if b.fetchPrunedFloorFn != nil {
		return b.fetchPrunedFloorFn(ctx)
	}
	if b.pool == nil {
		return Watermark{}, nil
	}
	var (
		txidText string
		seq      int64
	)
	err := b.pool.QueryRow(ctx, `
		SELECT COALESCE(pruned_txid::text, '0'), COALESCE(pruned_seq, 0)
		FROM cluster_events_state
		WHERE id = 1`,
	).Scan(&txidText, &seq)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || isUndefinedTableErr(err) {
			return Watermark{}, nil
		}
		return Watermark{}, err
	}
	txid, err := strconv.ParseUint(txidText, 10, 64)
	if err != nil {
		return Watermark{}, fmt.Errorf("bus: parse cluster_events_state pruned_txid %q: %w", txidText, err)
	}
	return Watermark{TxID: txid, Seq: seq}, nil
}

func (b *PGBus) fetchBatchAfter(ctx context.Context, after Watermark, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = notifyBatchSize
	}
	if b.fetchCatchUpFn != nil {
		return b.fetchCatchUpFn(ctx, after)
	}
	if b.pool == nil {
		return nil, nil
	}
	rows, err := b.pool.Query(ctx, `
		SELECT seq, txid::text, topic, node_id, payload, created_at
		FROM cluster_events
		WHERE (txid, seq) > ($1::text::xid8, $2::bigint)
		  AND txid < pg_snapshot_xmin(pg_current_snapshot())
		ORDER BY txid ASC, seq ASC
		LIMIT $3`,
		strconv.FormatUint(after.TxID, 10), after.Seq, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEventRows(rows)
}

func scanEventRows(rows pgx.Rows) ([]Event, error) {
	var batch []Event
	for rows.Next() {
		var (
			ev           Event
			txidText     string
			topicStr     string
			payloadBytes []byte
			createdAt    time.Time
		)
		if err := rows.Scan(&ev.Seq, &txidText, &topicStr, &ev.NodeID, &payloadBytes, &createdAt); err != nil {
			return nil, err
		}
		txid, err := strconv.ParseUint(txidText, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("bus: parse cluster_events txid %q: %w", txidText, err)
		}
		ev.TxID = txid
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

// dispatchOrdered enforces monotonic at-most-once delivery for durable events
// and forwards directly to local subscribers for ephemeral (zero-watermark) events.
func (b *PGBus) dispatchOrdered(ctx context.Context, ev Event) error {
	if !ev.Watermark().IsZero() {
		if !b.cursor.Accept(ev.Watermark()) {
			return nil
		}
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
			_ = b.cleanupOutboxOnce(cleanCtx)
			cancel()
		}
	}
}

// cleanupOutboxOnce acquires a non-blocking PostgreSQL session advisory lock on
// a single connection before deleting expired cluster_events rows strictly
// behind pg_snapshot_xmin() in bounded batches and monotonically advancing
// cluster_events_state (pruned_txid, pruned_seq).
func (b *PGBus) cleanupOutboxOnce(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if b.deleteOutboxBatchFn != nil {
		_, err := b.cleanupOutboxBatches(ctx, b.deleteOutboxBatchFn)
		return err
	}
	if b.pool == nil {
		return nil
	}
	conn, err := b.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", outboxCleanupLockKey).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return nil
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, unlockErr := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", outboxCleanupLockKey); unlockErr != nil {
			_ = conn.Conn().Close(unlockCtx)
		}
	}()

	_, err = b.cleanupOutboxBatches(ctx, func(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
		var deleted int64
		err := conn.QueryRow(ctx, `
			WITH doomed AS (
				SELECT seq, txid
				FROM cluster_events
				WHERE created_at < $1
				  AND txid < pg_snapshot_xmin(pg_current_snapshot())
				ORDER BY txid ASC, seq ASC
				LIMIT $2
			),
			del AS (
				DELETE FROM cluster_events ce
				USING doomed d
				WHERE ce.seq = d.seq
				RETURNING d.txid, d.seq
			),
			top AS (
				SELECT txid, seq
				FROM del
				ORDER BY txid DESC, seq DESC
				LIMIT 1
			),
			adv AS (
				INSERT INTO cluster_events_state (id, pruned_txid, pruned_seq, updated_at)
				SELECT 1, txid, seq, now() FROM top
				ON CONFLICT (id) DO UPDATE SET
					pruned_txid = CASE
						WHEN (EXCLUDED.pruned_txid, EXCLUDED.pruned_seq) > (cluster_events_state.pruned_txid, cluster_events_state.pruned_seq)
						THEN EXCLUDED.pruned_txid
						ELSE cluster_events_state.pruned_txid
					END,
					pruned_seq = CASE
						WHEN (EXCLUDED.pruned_txid, EXCLUDED.pruned_seq) > (cluster_events_state.pruned_txid, cluster_events_state.pruned_seq)
						THEN EXCLUDED.pruned_seq
						ELSE cluster_events_state.pruned_seq
					END,
					updated_at = now()
				RETURNING 1
			)
			SELECT (SELECT COUNT(*)::bigint FROM del) + (SELECT COUNT(*)::bigint FROM adv) * 0`,
			cutoff, limit,
		).Scan(&deleted)
		if err != nil {
			return 0, err
		}
		return deleted, nil
	})
	return err
}

func (b *PGBus) cleanupOutboxBatches(
	ctx context.Context,
	deleteBatch func(ctx context.Context, cutoff time.Time, limit int) (int64, error),
) (int64, error) {
	batchSize := b.cleanupBatchSize
	if batchSize <= 0 {
		batchSize = outboxCleanupBatchSize
	}
	cutoff := b.cursor.nowTime().Add(-outboxRetention)

	var totalDeleted int64
	for {
		if err := ctx.Err(); err != nil {
			return totalDeleted, err
		}
		if totalDeleted > 0 {
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= outboxCleanupDeadlineMargin {
				return totalDeleted, nil
			}
		}
		deleted, err := deleteBatch(ctx, cutoff, batchSize)
		if err != nil {
			if isUndefinedTableErr(err) {
				return totalDeleted, nil
			}
			return totalDeleted, err
		}
		totalDeleted += deleted
		if deleted < int64(batchSize) {
			break
		}
	}
	return totalDeleted, nil
}

func isUndefinedTableErr(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgCodeUndefinedTable
}
