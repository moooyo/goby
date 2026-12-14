package bus

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// Topic identifies an in-process event channel on the single-instance server.
type Topic string

const (
	TopicRevocation    Topic = "goby_revocation"
	TopicCatalogWakeup Topic = "goby_catalog_wakeup"
	TopicPlaystate     Topic = "goby_playstate"
	TopicJobsWakeup    Topic = "goby_jobs_wakeup"
	TopicLiveSession   Topic = "goby_live_session"
	TopicSeekPreempt   Topic = "seek.preempt"
)

// PublishCatalogWakeup emits an in-process TopicCatalogWakeup signal after a
// catalog or asset mutation.
func PublishCatalogWakeup(ctx context.Context, b Bus, hint any) error {
	if b == nil {
		return nil
	}
	return b.Publish(ctx, TopicCatalogWakeup, hint)
}

// SeekPreemptOp identifies the explicit operation scope of a TopicSeekPreempt
// control message.
type SeekPreemptOp string

const (
	SeekPreemptOpSeek    SeekPreemptOp = "seek"
	SeekPreemptOpDetach  SeekPreemptOp = "detach"
	SeekPreemptOpStopAll SeekPreemptOp = "stop_all"
)

// SeekPreemptPayload orders playback demand transitions by playback instance,
// intent revision, lane, and operation scope.
type SeekPreemptPayload struct {
	NodeID         string        `json:"node_id"`
	SessionID      int64         `json:"session_id"`
	IntentRevision int64         `json:"intent_revision,omitempty"`
	Op             SeekPreemptOp `json:"op"`
	Lane           string        `json:"lane,omitempty"`
	StreamKey      string        `json:"stream_key,omitempty"`
	TargetSegment  int           `json:"target_segment,omitempty"`
	Seq            uint64        `json:"seq,omitempty"`
}

// Event is an in-process notification envelope.
type Event struct {
	Topic     Topic           `json:"topic"`
	NodeID    string          `json:"node_id,omitempty"`
	Timestamp time.Time       `json:"ts"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// Handler consumes events from a subscribed topic.
type Handler func(ctx context.Context, ev Event)

// Bus provides lightweight synchronous in-process pub/sub between packages.
type Bus interface {
	Publish(ctx context.Context, topic Topic, payload any) error
	Subscribe(topic Topic, handler Handler) (unsubscribe func())
	Close() error
}

// ErrClosed is returned when publishing to a closed bus.
var ErrClosed = errors.New("bus: closed")

// MemoryBus is the single-instance in-process Bus implementation.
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

// Dispatch delivers a pre-built Event to all current subscribers of ev.Topic.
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
