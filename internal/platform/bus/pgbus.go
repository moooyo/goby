package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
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
	outboxCleanupInterval       = 5 * time.Minute
	outboxCleanupBatchSize      = 5000
	outboxRetention             = 1 * time.Hour
	outboxCleanupDeadlineMargin = 1 * time.Second
	outboxCleanupLockKey        = int64(0x676f6279_6576636c) // "gobyevcl"
	pgCodeUndefinedTable        = "42P01"
	defaultGapGraceWindow       = 30 * time.Second
	defaultGapRetryDelay        = 150 * time.Millisecond
	defaultGapPollInterval      = 1 * time.Second
	defaultMaxSeenWindow        = 8192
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

// seqTracker enforces at-most-once delivery while tolerating out-of-order PostgreSQL
// BIGSERIAL commits. Missing sequence numbers between contiguousSeq and highSeq are
// tracked as gaps so late-committing transactions are delivered instead of dropped,
// while rolled-back transactions expire after gapGrace so the watermark never stalls.
type seqTracker struct {
	mu            sync.Mutex
	contiguousSeq int64
	highSeq       int64
	seen          map[int64]struct{}
	gaps          map[int64]time.Time
	gapGrace      time.Duration
	maxWindow     int
	now           func() time.Time
}

func (t *seqTracker) gapGraceDuration() time.Duration {
	if t.gapGrace > 0 {
		return t.gapGrace
	}
	return defaultGapGraceWindow
}

func (t *seqTracker) maxWindowSize() int {
	if t.maxWindow > 0 {
		return t.maxWindow
	}
	return defaultMaxSeenWindow
}

func (t *seqTracker) nowTime() time.Time {
	if t.now != nil {
		return t.now().UTC()
	}
	return time.Now().UTC()
}

// Seed initializes the high-water and contiguous watermarks on startup or epoch reset.
func (t *seqTracker) Seed(maxSeq int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if maxSeq <= t.highSeq {
		return
	}
	t.contiguousSeq = maxSeq
	t.highSeq = maxSeq
	clear(t.seen)
	clear(t.gaps)
}

// IsDuplicate reports whether seq has already been accepted without mutating state.
func (t *seqTracker) IsDuplicate(seq int64) bool {
	if seq <= 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if seq <= t.contiguousSeq {
		return true
	}
	_, already := t.seen[seq]
	return already
}

// Accept records seq and reports whether the event should be delivered, whether
// a new sequence gap was opened, and whether the bounded tracking window overflowed
// (requiring subscribers to resynchronize via TopicEpochReset).
func (t *seqTracker) Accept(seq int64) (deliver bool, gapOpened bool, overflowed bool, overflowFrom int64, overflowTo int64) {
	if seq <= 0 {
		return true, false, false, 0, 0
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if seq <= t.contiguousSeq {
		return false, false, false, 0, 0
	}
	if _, already := t.seen[seq]; already {
		return false, false, false, 0, 0
	}

	now := t.nowTime()
	if seq == t.contiguousSeq+1 {
		delete(t.gaps, seq)
		t.contiguousSeq = seq
		if seq > t.highSeq {
			t.highSeq = seq
		}
		t.advanceContiguousLocked()
		return true, false, false, 0, 0
	}

	if t.seen == nil {
		t.seen = make(map[int64]struct{})
	}
	t.seen[seq] = struct{}{}
	delete(t.gaps, seq)

	if seq > t.highSeq {
		w := int64(t.maxWindowSize())
		if seq-t.contiguousSeq > w {
			overflowed = true
			overflowFrom = t.contiguousSeq
			overflowTo = seq
			floor := seq - w
			for s := range t.gaps {
				if s <= floor {
					delete(t.gaps, s)
				}
			}
			for s := range t.seen {
				if s <= floor {
					delete(t.seen, s)
				}
			}
			t.contiguousSeq = floor
		}
		gapStart := t.highSeq + 1
		if gapStart <= t.contiguousSeq {
			gapStart = t.contiguousSeq + 1
		}
		if gapStart < seq {
			if t.gaps == nil {
				t.gaps = make(map[int64]time.Time)
			}
			for g := gapStart; g < seq; g++ {
				if _, already := t.seen[g]; !already {
					t.gaps[g] = now
					gapOpened = true
				}
			}
		}
		t.highSeq = seq
	}

	t.advanceContiguousLocked()
	return true, gapOpened, overflowed, overflowFrom, overflowTo
}

// RetireGaps expires missing sequence numbers older than gapGrace (e.g. rolled-back
// PostgreSQL transactions) and advances contiguousSeq past retired gaps and seen seqs.
func (t *seqTracker) RetireGaps(now time.Time) int {
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.gaps) == 0 {
		return 0
	}
	grace := t.gapGraceDuration()
	retired := 0
	for seq, firstSeen := range t.gaps {
		if now.Sub(firstSeen) >= grace {
			delete(t.gaps, seq)
			if t.seen == nil {
				t.seen = make(map[int64]struct{})
			}
			t.seen[seq] = struct{}{}
			retired++
		}
	}
	if retired > 0 {
		t.advanceContiguousLocked()
	}
	return retired
}

func (t *seqTracker) advanceContiguousLocked() {
	for {
		next := t.contiguousSeq + 1
		if _, ok := t.seen[next]; !ok {
			break
		}
		delete(t.seen, next)
		t.contiguousSeq = next
	}
}

// GapRange returns the inclusive [minGap, maxGap] bounds of currently open gaps.
func (t *seqTracker) GapRange() (minGap, maxGap int64, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.gaps) == 0 {
		return 0, 0, false
	}
	first := true
	for seq := range t.gaps {
		if first {
			minGap, maxGap = seq, seq
			first = false
			continue
		}
		if seq < minGap {
			minGap = seq
		}
		if seq > maxGap {
			maxGap = seq
		}
	}
	return minGap, maxGap, true
}

// GapSeqs returns a sorted snapshot of all currently open gap sequence numbers.
func (t *seqTracker) GapSeqs() []int64 {
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.gaps) == 0 {
		return nil
	}
	seqs := make([]int64, 0, len(t.gaps))
	for seq := range t.gaps {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	return seqs
}

func (t *seqTracker) HasGaps() bool {
	t.mu.Lock()
	has := len(t.gaps) > 0
	t.mu.Unlock()
	return has
}

func (t *seqTracker) ContiguousSeq() int64 {
	t.mu.Lock()
	v := t.contiguousSeq
	t.mu.Unlock()
	return v
}

func (t *seqTracker) HighSeq() int64 {
	t.mu.Lock()
	v := t.highSeq
	t.mu.Unlock()
	return v
}

func (t *seqTracker) Stats() (contiguous, high int64, seenLen, gapLen int) {
	t.mu.Lock()
	contiguous = t.contiguousSeq
	high = t.highSeq
	seenLen = len(t.seen)
	gapLen = len(t.gaps)
	t.mu.Unlock()
	return contiguous, high, seenLen, gapLen
}

// PGBus bridges Bus across homogeneous goby nodes via dual-channel PostgreSQL
// LISTEN/NOTIFY:
//   - Durable state topics persist arbitrary-size JSON payloads in cluster_events
//     and send only a tiny (<160 byte) seq pointer envelope via pg_notify.
//   - Ephemeral signaling topics use pure pg_notify with zero cluster_events writes.
type PGBus struct {
	pool   *pgxpool.Pool
	nodeID string
	local  *MemoryBus

	tracker seqTracker
	seeded  atomic.Bool

	notifyCh         chan struct{}
	notifyDebounce   time.Duration
	notifyLoopActive atomic.Bool
	pendingNotifySeq atomic.Int64
	pendingGapHint   atomic.Bool

	gapCh            chan struct{}
	gapRetryDelay    time.Duration
	gapPollInterval  time.Duration
	cleanupBatchSize int

	// Test hooks for deterministic in-process verification without a live PG socket.
	fetchRangeFn        func(ctx context.Context, afterSeq, maxSeq int64) ([]Event, error)
	fetchBySeqsFn       func(ctx context.Context, seqs []int64) ([]Event, error)
	fetchCatchUpFn      func(ctx context.Context, afterSeq int64) ([]Event, error)
	fetchMinSeqFn       func(ctx context.Context) (int64, error)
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

// NewPGBusDeferred constructs a PGBus without launching background LISTEN/catch-up
// loops so callers can capture CurrentWatermark, load initial snapshots
// (WarmRevocations / RefreshAll), and then invoke StartFrom(ctx, W0) with zero
// events lost between snapshot load and LISTEN start. Publish works immediately.
func NewPGBusDeferred(pool *pgxpool.Pool, nodeID string) (*PGBus, error) {
	if pool == nil {
		return nil, errors.New("bus: nil pgxpool")
	}
	return &PGBus{
		pool:            pool,
		nodeID:          nodeID,
		local:           NewMemoryBus(nodeID),
		notifyCh:        make(chan struct{}, 1),
		notifyDebounce:  defaultNotifyDebounce,
		gapCh:           make(chan struct{}, 1),
		gapRetryDelay:   defaultGapRetryDelay,
		gapPollInterval: defaultGapPollInterval,
	}, nil
}

// NewPGBus starts background LISTEN, gap-fill, and outbox cleanup loops on pool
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

// NewPGBusWithStartSeq constructs a PGBus and immediately starts consuming
// durable events strictly after startSeq.
func NewPGBusWithStartSeq(ctx context.Context, pool *pgxpool.Pool, nodeID string, startSeq int64) (*PGBus, error) {
	b, err := NewPGBusDeferred(pool, nodeID)
	if err != nil {
		return nil, err
	}
	if err := b.StartFrom(ctx, startSeq); err != nil {
		_ = b.Close()
		return nil, err
	}
	return b, nil
}

// CurrentWatermark returns the current maximum committed sequence number in
// cluster_events (0 if the table is empty or does not exist yet). Callers capture
// W0 := CurrentWatermark(ctx) before warming in-memory caches and then call
// StartFrom(ctx, W0) so no event committed during warmup can ever be missed.
func (b *PGBus) CurrentWatermark(ctx context.Context) (int64, error) {
	if b == nil || b.pool == nil {
		return 0, nil
	}
	var maxSeq int64
	err := b.pool.QueryRow(ctx, "SELECT COALESCE(MAX(seq), 0) FROM cluster_events").Scan(&maxSeq)
	if err != nil {
		if isUndefinedTableErr(err) {
			return 0, nil
		}
		return 0, err
	}
	return maxSeq, nil
}

// StartFrom locks the initial consumption cursor at watermark and launches the
// background LISTEN, catch-up, gap-fill, and cleanup loops. Every durable event
// with seq > watermark is guaranteed to be replayed upon LISTEN start.
func (b *PGBus) StartFrom(ctx context.Context, watermark int64) error {
	b.startMu.Lock()
	if b.closed {
		b.startMu.Unlock()
		return ErrClosed
	}
	if b.started {
		b.startMu.Unlock()
		return nil
	}
	if watermark > 0 {
		b.tracker.Seed(watermark)
	}
	b.seeded.Store(true)
	if b.pool == nil {
		b.started = true
		b.startMu.Unlock()
		return b.catchUp(ctx)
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
	if b.gapCh == nil {
		b.gapCh = make(chan struct{}, 1)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.started = true
	b.notifyLoopActive.Store(true)
	b.wg.Add(4)
	go b.listenLoop(runCtx)
	go b.notifyFetchLoop(runCtx)
	go b.gapFillLoop(runCtx)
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
//     arbitrary-sized JSON payload into cluster_events and emits only a tiny
//     (<160 byte) seq pointer envelope via pg_notify in the same transaction,
//     returning the assigned BIGSERIAL seq.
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
//   - Durable topics (TopicRevocation, TopicPlaystate, TopicKeyRotation) write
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

// Close stops the LISTEN, gap-fill, and cleanup loops and closes local dispatch.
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

func (b *PGBus) signalGapFill() {
	if b.gapCh == nil {
		return
	}
	select {
	case b.gapCh <- struct{}{}:
	default:
	}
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

func (b *PGBus) recordPendingNotifySeq(seq int64) {
	for {
		cur := b.pendingNotifySeq.Load()
		if seq <= cur {
			return
		}
		if b.pendingNotifySeq.CompareAndSwap(cur, seq) {
			return
		}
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
		Timestamp: b.tracker.nowTime(),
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
		_ = b.handleNotificationPayload(ctx, notif.Payload)
	}
}

func (b *PGBus) handleNotificationPayload(ctx context.Context, rawPayload string) error {
	var env pgNotifyEnvelope
	if err := json.Unmarshal([]byte(rawPayload), &env); err != nil {
		return nil
	}
	if env.Ref && env.Seq > 0 {
		if b.tracker.IsDuplicate(env.Seq) {
			return nil
		}
		b.recordPendingNotifySeq(env.Seq)
		if env.Seq < b.tracker.HighSeq() {
			b.pendingGapHint.Store(true)
		}
		if b.notifyLoopActive.Load() {
			b.signalNotifyFetch()
			return nil
		}
		return b.drainPendingNotifications(ctx)
	}
	return b.dispatchDedup(ctx, Event{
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

	for {
		select {
		case <-ctx.Done():
			return
		case <-b.notifyCh:
		}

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

		fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := b.drainPendingNotifications(fetchCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			b.signalGapFill()
		}
	}
}

func (b *PGBus) drainPendingNotifications(ctx context.Context) error {
	target := b.pendingNotifySeq.Load()
	gapHint := b.pendingGapHint.Swap(false)

	cursor := b.tracker.HighSeq()
	if target == 0 || target > cursor {
		for {
			batch, err := b.fetchBatchAfter(ctx, cursor, notifyBatchSize)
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
				_ = b.dispatchDedup(ctx, ev)
			}
			lastInBatch := batch[len(batch)-1].Seq
			if lastInBatch <= cursor || len(batch) < notifyBatchSize {
				break
			}
			cursor = lastInBatch
		}
	}

	if gapHint && b.tracker.HasGaps() {
		if err := b.fillGapsOnce(ctx); err != nil {
			return err
		}
	}

	if target > 0 && b.tracker.HighSeq() < target {
		// pg_notify only fires after commit; a missing row after draining means
		// retention cleanup already purged it. Run catchUp to emit TopicEpochReset cleanly.
		prev := b.tracker.ContiguousSeq()
		_ = b.catchUp(ctx)
		if b.tracker.HighSeq() < target {
			b.tracker.Seed(target)
			b.emitEpochReset(ctx, "outbox_purged", prev, target)
		}
	}

	if b.tracker.HasGaps() {
		b.signalGapFill()
	}
	return nil
}

func (b *PGBus) seedLastSeq(ctx context.Context) error {
	maxSeq, err := b.CurrentWatermark(ctx)
	if err != nil {
		return err
	}
	b.tracker.Seed(maxSeq)
	b.seeded.Store(true)
	return nil
}

func (b *PGBus) catchUp(ctx context.Context) error {
	cursor := b.tracker.ContiguousSeq()

	minSeq, err := b.fetchMinSeq(ctx)
	if err != nil {
		if isUndefinedTableErr(err) {
			return nil
		}
		return err
	}
	if minSeq > cursor+1 {
		// Outbox rows in [cursor+1, minSeq-1] were already purged (for example
		// after a >1h partition). Advance past the purged range and notify all
		// subscribers via TopicEpochReset so they reload full snapshots.
		b.tracker.Seed(minSeq - 1)
		b.emitEpochReset(ctx, "outbox_purged", cursor, minSeq)
		cursor = minSeq - 1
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
			_ = b.dispatchDedup(ctx, ev)
		}
		lastInBatch := batch[len(batch)-1].Seq
		if lastInBatch <= cursor || len(batch) < catchUpBatchSize {
			break
		}
		cursor = lastInBatch
	}
	if b.tracker.HasGaps() {
		b.signalGapFill()
	}
	return nil
}

func (b *PGBus) fetchMinSeq(ctx context.Context) (int64, error) {
	if b.fetchMinSeqFn != nil {
		return b.fetchMinSeqFn(ctx)
	}
	if b.pool == nil {
		return 0, nil
	}
	var minSeq int64
	err := b.pool.QueryRow(ctx, "SELECT COALESCE(MIN(seq), 0) FROM cluster_events").Scan(&minSeq)
	return minSeq, err
}

func (b *PGBus) fetchBatchAfter(ctx context.Context, afterSeq int64, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = notifyBatchSize
	}
	if b.fetchCatchUpFn != nil {
		return b.fetchCatchUpFn(ctx, afterSeq)
	}
	if b.pool == nil {
		return nil, nil
	}
	rows, err := b.pool.Query(
		ctx,
		"SELECT seq, topic, node_id, payload, created_at FROM cluster_events WHERE seq > $1 ORDER BY seq ASC LIMIT $2",
		afterSeq, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEventRows(rows)
}

func (b *PGBus) fetchBySeqs(ctx context.Context, seqs []int64) ([]Event, error) {
	if len(seqs) == 0 {
		return nil, nil
	}
	if b.fetchBySeqsFn != nil {
		return b.fetchBySeqsFn(ctx, seqs)
	}
	if b.fetchRangeFn != nil {
		return b.fetchRangeFn(ctx, seqs[0]-1, seqs[len(seqs)-1])
	}
	if b.pool == nil {
		return nil, nil
	}
	rows, err := b.pool.Query(
		ctx,
		"SELECT seq, topic, node_id, payload, created_at FROM cluster_events WHERE seq = ANY($1) ORDER BY seq ASC",
		seqs,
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

func (b *PGBus) gapFillLoop(ctx context.Context) {
	defer b.wg.Done()
	retryDelay := b.gapRetryDelay
	if retryDelay <= 0 {
		retryDelay = defaultGapRetryDelay
	}
	pollInterval := b.gapPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultGapPollInterval
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-b.gapCh:
		}

		// Brief delay lets normal fast out-of-order NOTIFYs close the gap with zero DB queries.
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryDelay):
		}

		for b.tracker.HasGaps() {
			if ctx.Err() != nil {
				return
			}
			fillCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = b.fillGapsOnce(fillCtx)
			cancel()

			if !b.tracker.HasGaps() {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pollInterval):
			}
		}
	}
}

func (b *PGBus) fillGapsOnce(ctx context.Context) error {
	gaps := b.tracker.GapSeqs()
	if len(gaps) == 0 {
		return nil
	}

	for i := 0; i < len(gaps); i += notifyBatchSize {
		end := i + notifyBatchSize
		if end > len(gaps) {
			end = len(gaps)
		}
		batch, err := b.fetchBySeqs(ctx, gaps[i:end])
		if err != nil {
			if isUndefinedTableErr(err) {
				break
			}
			return err
		}
		for _, ev := range batch {
			_ = b.dispatchDedup(ctx, ev)
		}
	}

	b.tracker.RetireGaps(b.tracker.nowTime())
	return nil
}

// dispatchDedup enforces at-most-once out-of-order-safe delivery for outbox-backed
// events so LISTEN notifications, reconnect catch-up, and gap-fill never drop
// late-committing transactions or double-deliver, emitting TopicEpochReset if
// the bounded tracking window overflows, then forwards the event via local.Dispatch.
func (b *PGBus) dispatchDedup(ctx context.Context, ev Event) error {
	if ev.Seq > 0 {
		deliver, gapOpened, overflowed, overflowFrom, overflowTo := b.tracker.Accept(ev.Seq)
		if overflowed {
			b.emitEpochReset(ctx, "seq_window_overflow", overflowFrom, overflowTo)
		}
		if gapOpened {
			b.signalGapFill()
		}
		if !deliver {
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
// a single connection before deleting expired cluster_events rows in bounded
// batches so N homogeneous replicas never execute concurrent duplicate outbox
// purges and bulk scan bursts cannot cause unbounded DELETE timeouts.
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
		tag, execErr := conn.Exec(
			ctx,
			"DELETE FROM cluster_events WHERE seq IN (SELECT seq FROM cluster_events WHERE created_at < $1 ORDER BY seq ASC LIMIT $2)",
			cutoff, limit,
		)
		if execErr != nil {
			return 0, execErr
		}
		return tag.RowsAffected(), nil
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
	cutoff := b.tracker.nowTime().Add(-outboxRetention)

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
