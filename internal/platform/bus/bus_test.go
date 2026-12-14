package bus

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestMemoryBusPubSubAndUnsubscribe(t *testing.T) {
	b := NewMemoryBus("node-1")
	defer b.Close()

	var count atomic.Int32
	var gotID int64
	unsub := b.Subscribe(TopicRevocation, func(_ context.Context, ev Event) {
		count.Add(1)
		var msg struct {
			TargetID int64 `json:"target_id"`
		}
		if err := json.Unmarshal(ev.Payload, &msg); err != nil {
			t.Errorf("unmarshal: %v", err)
		}
		gotID = msg.TargetID
	})

	if err := b.Publish(context.Background(), TopicRevocation, map[string]int64{"target_id": 42}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if count.Load() != 1 || gotID != 42 {
		t.Fatalf("got count=%d id=%d, want 1/42", count.Load(), gotID)
	}

	unsub()
	if err := b.Publish(context.Background(), TopicRevocation, map[string]int64{"target_id": 99}); err != nil {
		t.Fatalf("Publish after unsub: %v", err)
	}
	if count.Load() != 1 {
		t.Fatalf("handler fired after unsubscribe")
	}

	_ = b.Close()
	if err := b.Publish(context.Background(), TopicRevocation, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed, got %v", err)
	}
}

func TestMemoryBusDispatchPreservesMetadata(t *testing.T) {
	b := NewMemoryBus("node-local")
	defer b.Close()

	origTS := time.Date(2026, 12, 9, 10, 30, 0, 0, time.UTC)
	want := Event{
		Topic:     TopicPlaystate,
		NodeID:    "node-local",
		Timestamp: origTS,
		Payload:   json.RawMessage(`{"item_id":123}`),
	}

	var got Event
	var called atomic.Int32
	b.Subscribe(TopicPlaystate, func(_ context.Context, ev Event) {
		called.Add(1)
		got = ev
	})

	if err := b.Dispatch(context.Background(), want); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if called.Load() != 1 {
		t.Fatalf("called = %d, want 1", called.Load())
	}
	if got.NodeID != want.NodeID || !got.Timestamp.Equal(want.Timestamp) || string(got.Payload) != string(want.Payload) {
		t.Fatalf("Dispatched event mismatch: got %+v, want %+v", got, want)
	}

	_ = b.Close()
	if err := b.Dispatch(context.Background(), want); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed on closed bus, got %v", err)
	}
}
