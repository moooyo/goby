package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	pgNotifyChannel        = "goby_bus"
	maxPGPayload           = 7500
	catchUpBatchSize       = 500
	outboxCleanupInterval  = 5 * time.Minute
	pgCodeUndefinedTable   = "42P01"
	defaultGapGraceWindow  = 30 * time.Second
	defaultGapRetryDelay   = 150 * time.Millisecond
	defaultGapPollInterval = 1 * time.Second
	defaultMaxSeenWindow   = 8192
)

var maxTimestampForSizeCheck = time.Date(2026, 12, 31, 23, 59, 59, 999999999, time.UTC)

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

// Seed initializes the high-water and contiguous watermarks on startup.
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

// Accept records seq and reports whether the event should be delivered and
// whether a new sequence gap was detected.
func (t *seqTracker) Accept(seq int64) (deliver bool, gapOpened bool) {
	if seq <= 0 {
		return true, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if seq <= t.contiguousSeq {
		return false, false
	}
	if _, already := t.seen[seq]; already {
		return false, false
	}

	now := t.nowTime()
	if seq == t.contiguousSeq+1 {
		delete(t.gaps, seq)
		t.contiguousSeq = seq
		if seq > t.highSeq {
			t.highSeq = seq
		}
		t.advanceContiguousLocked()
		return true, false
	}

	if t.seen == nil {
		t.seen = make(map[int64]struct{})
	}
	t.seen[seq] = struct{}{}
	delete(t.gaps, seq)

	if seq > t.highSeq {
		w := int64(t.maxWindowSize())
		if seq-t.contiguousSeq > w {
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
	return true, gapOpened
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

// PGBus bridges Bus across homogeneous goby nodes via PostgreSQL LISTEN/NOTIFY
// backed by a durable cluster_events outbox for reconnect catch-up and out-of-order
// commit-safe gap recovery.
type PGBus struct {
	pool   *pgxpool.Pool
	nodeID string
	local  *MemoryBus

	tracker seqTracker
	seeded  atomic.Bool

	gapCh           chan struct{}
	gapRetryDelay   time.Duration
	gapPollInterval time.Duration
	fetchRangeFn    func(ctx context.Context, afterSeq, maxSeq int64) ([]Event, error)

	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

// NewPGBus starts background LISTEN, gap-fill, and outbox cleanup loops on pool
// and returns a distributed Bus. The listener lifecycle is owned by the PGBus
// and terminated by Close(), rather than being tied to a short-lived startup context.
func NewPGBus(_ context.Context, pool *pgxpool.Pool, nodeID string) (*PGBus, error) {
	if pool == nil {
		return nil, errors.New("bus: nil pgxpool")
	}
	runCtx, cancel := context.WithCancel(context.Background())
	b := &PGBus{
		pool:            pool,
		nodeID:          nodeID,
		local:           NewMemoryBus(nodeID),
		gapCh:           make(chan struct{}, 1),
		gapRetryDelay:   defaultGapRetryDelay,
		gapPollInterval: defaultGapPollInterval,
		cancel:          cancel,
	}
	b.wg.Add(3)
	go b.listenLoop(runCtx)
	go b.gapFillLoop(runCtx)
	go b.cleanupLoop(runCtx)
	return b, nil
}

// validatePGEventSize checks that ev will fit within maxPGPayload even after a
// worst-case int64 sequence number and nanosecond timestamp are populated.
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

// Publish atomically persists the event into cluster_events (when the table exists)
// and emits pg_notify within the same PostgreSQL transaction so notifications are
// never orphaned and are only delivered upon commit.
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
	if err := validatePGEventSize(ev); err != nil {
		return err
	}

	payloadJSON := "{}"
	if len(raw) > 0 {
		payloadJSON = string(raw)
	}

	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		seq       int64
		createdAt time.Time
	)
	if err := tx.QueryRow(
		ctx,
		"INSERT INTO cluster_events (topic, node_id, payload) VALUES ($1, $2, $3::jsonb) RETURNING seq, created_at",
		string(topic), b.nodeID, payloadJSON,
	).Scan(&seq, &createdAt); err != nil {
		if isUndefinedTableErr(err) {
			_ = tx.Rollback(ctx)
			encoded, mErr := json.Marshal(ev)
			if mErr != nil {
				return mErr
			}
			if len(encoded) > maxPGPayload {
				return fmt.Errorf("bus: payload %d bytes exceeds pg_notify limit %d", len(encoded), maxPGPayload)
			}
			_, nErr := b.pool.Exec(ctx, "SELECT pg_notify($1, $2)", pgNotifyChannel, string(encoded))
			return nErr
		}
		return err
	}

	ev.Seq = seq
	if !createdAt.IsZero() {
		ev.Timestamp = createdAt.UTC()
	}
	encoded, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if len(encoded) > maxPGPayload {
		return fmt.Errorf("bus: payload %d bytes exceeds pg_notify limit %d", len(encoded), maxPGPayload)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", pgNotifyChannel, string(encoded)); err != nil {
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
		if b.cancel != nil {
			b.cancel()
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
	b.tracker.Seed(maxSeq)
	b.seeded.Store(true)
	return nil
}

func (b *PGBus) catchUp(ctx context.Context) error {
	cursor := b.tracker.ContiguousSeq()
	for {
		batch, err := b.fetchCatchUpBatch(ctx, cursor)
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
	return scanEventRows(rows)
}

func (b *PGBus) fetchRange(ctx context.Context, afterSeq, maxSeq int64) ([]Event, error) {
	if b.fetchRangeFn != nil {
		return b.fetchRangeFn(ctx, afterSeq, maxSeq)
	}
	if b.pool == nil {
		return nil, nil
	}
	rows, err := b.pool.Query(
		ctx,
		"SELECT seq, topic, node_id, payload, created_at FROM cluster_events WHERE seq > $1 AND seq <= $2 ORDER BY seq ASC LIMIT 500",
		afterSeq, maxSeq,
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
	minGap, maxGap, ok := b.tracker.GapRange()
	if !ok {
		return nil
	}

	cursor := minGap - 1
	for cursor < maxGap {
		batch, err := b.fetchRange(ctx, cursor, maxGap)
		if err != nil {
			if isUndefinedTableErr(err) {
				break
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

	b.tracker.RetireGaps(b.tracker.nowTime())
	return nil
}

// dispatchDedup enforces at-most-once out-of-order-safe delivery for outbox-backed
// events so LISTEN notifications, reconnect catch-up, and gap-fill never drop
// late-committing transactions or double-deliver, then forwards the event via
// local.Dispatch preserving its originating metadata.
func (b *PGBus) dispatchDedup(ctx context.Context, ev Event) error {
	if ev.Seq > 0 {
		deliver, gapOpened := b.tracker.Accept(ev.Seq)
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
			_, _ = b.pool.Exec(cleanCtx, "DELETE FROM cluster_events WHERE created_at < now() - interval '1 hour'")
			cancel()
		}
	}
}

func isUndefinedTableErr(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgCodeUndefinedTable
}
