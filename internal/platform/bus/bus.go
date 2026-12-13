package bus

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// Topic identifies a cluster-wide event channel.
type Topic string

const (
	TopicRevocation    Topic = "goby_revocation"
	TopicCatalogWakeup Topic = "goby_catalog_wakeup"
	TopicPlaystate     Topic = "goby_playstate"
	TopicJobsWakeup    Topic = "goby_jobs_wakeup"
	TopicLiveSession   Topic = "goby_live_session"
	TopicWorkerState   Topic = "goby_worker_state"
	TopicSeekPreempt   Topic = "seek.preempt"
	TopicKeyRotation   Topic = "security.key_rotation"
	TopicEpochReset    Topic = "goby_epoch_reset"
)

// IsDurableTopic reports whether t carries durable cluster state that must be
// persisted in cluster_events for reconnect catch-up and gap recovery.
// Catalog mutations are persisted transactionally in search_outbox instead and
// signal peers via the ephemeral TopicCatalogWakeup channel.
// Ephemeral signaling topics (catalog wakeups, job wakeups, live sessions,
// worker heartbeats, seek preemption) use pure pg_notify / NATS Core with zero
// cluster_events writes.
func IsDurableTopic(t Topic) bool {
	switch t {
	case TopicRevocation, TopicPlaystate, TopicKeyRotation:
		return true
	default:
		return false
	}
}

// PublishCatalogWakeup emits an ephemeral TopicCatalogWakeup signal on non-PG
// buses (NATSBus / MemoryBus) after a catalog or asset mutation. On PGBus it is
// a no-op because PostgreSQL transactional outbox writers already emit
// pg_notify('goby_bus', '{"topic":"goby_catalog_wakeup"}') atomically inside
// the mutating transaction.
func PublishCatalogWakeup(ctx context.Context, b Bus, hint any) error {
	if b == nil {
		return nil
	}
	if _, isPG := b.(*PGBus); isPG {
		return nil
	}
	return b.Publish(ctx, TopicCatalogWakeup, hint)
}

// EpochResetPayload is emitted locally on TopicEpochReset whenever a node
// detects that durable cluster_events between FromSeq and ToSeq could not be
// replayed (for example due to outbox retention purge after a long partition
// or a sequence jump exceeding the bounded tracking window). Subscribers must
// reload their authoritative snapshot from PostgreSQL.
type EpochResetPayload struct {
	Reason  string `json:"reason"`
	FromSeq int64  `json:"from_seq"`
	ToSeq   int64  `json:"to_seq"`
}

// Watermark identifies a monotonic position in a durable state stream.
// PGBus uses composite PostgreSQL MVCC (TxID, Seq) strictly behind
// pg_snapshot_xmin(pg_current_snapshot()); NATSBus uses Seq (with TxID == 0).
type Watermark struct {
	TxID uint64 `json:"txid,omitempty"`
	Seq  int64  `json:"seq,omitempty"`
}

// IsZero reports whether the watermark is at the initial empty position.
func (w Watermark) IsZero() bool {
	return w.TxID == 0 && w.Seq == 0
}

// After reports whether w strictly follows other in composite (TxID, Seq) order.
func (w Watermark) After(other Watermark) bool {
	return w.TxID > other.TxID || (w.TxID == other.TxID && w.Seq > other.Seq)
}

// Behind reports whether w strictly precedes other in composite (TxID, Seq) order.
func (w Watermark) Behind(other Watermark) bool {
	return w.TxID < other.TxID || (w.TxID == other.TxID && w.Seq < other.Seq)
}

// Event is a compact cross-node notification envelope.
type Event struct {
	TxID      uint64          `json:"txid,omitempty"`
	Seq       int64           `json:"seq,omitempty"`
	Topic     Topic           `json:"topic"`
	NodeID    string          `json:"node_id,omitempty"`
	Timestamp time.Time       `json:"ts"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// Watermark returns the event's composite (TxID, Seq) position.
func (e Event) Watermark() Watermark {
	return Watermark{TxID: e.TxID, Seq: e.Seq}
}

// Handler consumes events from a subscribed topic.
type Handler func(ctx context.Context, ev Event)

// Bus abstracts cross-node pub/sub so homogeneous goby nodes can run over
// PostgreSQL LISTEN/NOTIFY outbox by default or NATS Core + JetStream on
// very large clusters.
type Bus interface {
	Publish(ctx context.Context, topic Topic, payload any) error
	Subscribe(topic Topic, handler Handler) (unsubscribe func())
	Close() error
}

// StateStream is an optional extension of Bus implemented by durable streaming
// backends (PGBus, NATSBus) that support capturing a startup watermark W0
// before loading initial state snapshots and then starting ordered delivery
// strictly after W0 with zero missed events.
type StateStream interface {
	Bus
	CurrentWatermark(ctx context.Context) (Watermark, error)
	StartFrom(ctx context.Context, watermark Watermark) error
}

// ErrClosed is returned when publishing to a closed bus.
var ErrClosed = errors.New("bus: closed")

// MemoryBus is a lock-free-friendly in-process Bus implementation used in unit
// tests and single-node mode when external brokers are not configured.
type MemoryBus struct {
	nodeID string

	mu     sync.RWMutex
	closed bool
	nextID uint64
	subs   map[Topic]map[uint64]Handler
}

// NewMemoryBus creates an in-process event bus.
func NewMemoryBus(nodeID string) *MemoryBus {
	return &MemoryBus{
		nodeID: nodeID,
		subs:   make(map[Topic]map[uint64]Handler),
	}
}

// Publish serializes payload as JSON and delivers it to all current subscribers.
func (b *MemoryBus) Publish(ctx context.Context, topic Topic, payload any) error {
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

	return b.Dispatch(ctx, Event{
		Topic:     topic,
		NodeID:    b.nodeID,
		Timestamp: time.Now().UTC(),
		Payload:   raw,
	})
}

// Dispatch delivers a pre-built Event to all current subscribers of ev.Topic
// while preserving its originating NodeID, Timestamp, and Seq.
func (b *MemoryBus) Dispatch(ctx context.Context, ev Event) error {
	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return ErrClosed
	}
	topicSubs := b.subs[ev.Topic]
	handlers := make([]Handler, 0, len(topicSubs))
	for _, h := range topicSubs {
		handlers = append(handlers, h)
	}
	b.mu.RUnlock()

	for _, h := range handlers {
		h(ctx, ev)
	}
	return nil
}

// Subscribe registers a callback for topic and returns an idempotent unsubscribe function.
func (b *MemoryBus) Subscribe(topic Topic, handler Handler) func() {
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	if b.subs[topic] == nil {
		b.subs[topic] = make(map[uint64]Handler)
	}
	b.subs[topic][id] = handler
	b.mu.Unlock()

	return func() {
		b.mu.Lock()
		if m := b.subs[topic]; m != nil {
			delete(m, id)
		}
		b.mu.Unlock()
	}
}

// Close marks the bus closed and clears subscribers.
func (b *MemoryBus) Close() error {
	b.mu.Lock()
	b.closed = true
	clear(b.subs)
	b.mu.Unlock()
	return nil
}
