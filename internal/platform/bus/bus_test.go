package bus

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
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
