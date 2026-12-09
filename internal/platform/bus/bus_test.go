package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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
		Seq:       77,
		Topic:     TopicPlaystate,
		NodeID:    "node-remote",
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
	if got.NodeID != want.NodeID {
		t.Fatalf("NodeID = %q, want %q (must not overwrite with local nodeID)", got.NodeID, want.NodeID)
	}
	if !got.Timestamp.Equal(want.Timestamp) {
		t.Fatalf("Timestamp = %v, want %v", got.Timestamp, want.Timestamp)
	}
	if got.Seq != want.Seq {
		t.Fatalf("Seq = %d, want %d", got.Seq, want.Seq)
	}
	if string(got.Payload) != string(want.Payload) {
		t.Fatalf("Payload = %s, want %s", got.Payload, want.Payload)
	}

	_ = b.Close()
	if err := b.Dispatch(context.Background(), want); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed on closed bus, got %v", err)
	}
}

func TestPGBusDispatchDedup(t *testing.T) {
	b := &PGBus{
		nodeID: "node-local",
		local:  NewMemoryBus("node-local"),
	}
	defer b.local.Close()

	var mu sync.Mutex
	var received []Event
	b.Subscribe(TopicPlaystate, func(_ context.Context, ev Event) {
		mu.Lock()
		received = append(received, ev)
		mu.Unlock()
	})

	ctx := context.Background()
	ts := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	inputs := []Event{
		{Seq: 1, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: ts, Payload: json.RawMessage(`{"n":1}`)},
		{Seq: 2, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: ts.Add(time.Second), Payload: json.RawMessage(`{"n":2}`)},
		{Seq: 2, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: ts.Add(time.Second), Payload: json.RawMessage(`{"n":2}`)}, // duplicate
		{Seq: 5, Topic: TopicPlaystate, NodeID: "node-other", Timestamp: ts.Add(2 * time.Second), Payload: json.RawMessage(`{"n":5}`)},
		{Seq: 3, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: ts.Add(3 * time.Second), Payload: json.RawMessage(`{"n":3}`)}, // out-of-order
		{Seq: 5, Topic: TopicPlaystate, NodeID: "node-other", Timestamp: ts.Add(2 * time.Second), Payload: json.RawMessage(`{"n":5}`)},  // duplicate
		{Seq: 0, Topic: TopicPlaystate, NodeID: "node-fallback", Timestamp: ts.Add(4 * time.Second), Payload: json.RawMessage(`{"n":0}`)},
		{Seq: 6, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: ts.Add(5 * time.Second), Payload: json.RawMessage(`{"n":6}`)},
	}
	for _, ev := range inputs {
		if err := b.dispatchDedup(ctx, ev); err != nil {
			t.Fatalf("dispatchDedup(seq=%d): %v", ev.Seq, err)
		}
	}

	wantSeqs := []int64{1, 2, 5, 0, 6}
	if len(received) != len(wantSeqs) {
		t.Fatalf("received %d events, want %d: %+v", len(received), len(wantSeqs), received)
	}
	for i, wantSeq := range wantSeqs {
		if received[i].Seq != wantSeq {
			t.Fatalf("received[%d].Seq = %d, want %d", i, received[i].Seq, wantSeq)
		}
	}
	if received[0].NodeID != "node-remote" || received[2].NodeID != "node-other" || received[3].NodeID != "node-fallback" {
		t.Fatalf("originating NodeID not preserved: %+v", received)
	}
	if !received[0].Timestamp.Equal(ts) {
		t.Fatalf("Timestamp = %v, want %v", received[0].Timestamp, ts)
	}
	if gotLast := b.lastSeq.Load(); gotLast != 6 {
		t.Fatalf("lastSeq = %d, want 6", gotLast)
	}

	// Concurrent overlapping sequences must never double-deliver any sequence.
	var concMu sync.Mutex
	seen := make(map[int64]int)
	b.Subscribe(TopicCatalogDelta, func(_ context.Context, ev Event) {
		concMu.Lock()
		seen[ev.Seq]++
		concMu.Unlock()
	})

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for seq := int64(7); seq <= 50; seq++ {
				_ = b.dispatchDedup(ctx, Event{
					Seq:       seq,
					Topic:     TopicCatalogDelta,
					NodeID:    "node-remote",
					Timestamp: ts,
				})
			}
		}()
	}
	wg.Wait()

	for seq, count := range seen {
		if count != 1 {
			t.Fatalf("seq %d delivered %d times, want at most 1", seq, count)
		}
	}
	if gotLast := b.lastSeq.Load(); gotLast != 50 {
		t.Fatalf("lastSeq after concurrent dispatch = %d, want 50", gotLast)
	}
}

func TestIsUndefinedTableErr(t *testing.T) {
	undef := &pgconn.PgError{Code: pgCodeUndefinedTable}
	if !isUndefinedTableErr(undef) {
		t.Fatalf("expected true for 42P01")
	}
	if !isUndefinedTableErr(fmt.Errorf("wrapped: %w", undef)) {
		t.Fatalf("expected true for wrapped 42P01")
	}
	if isUndefinedTableErr(&pgconn.PgError{Code: "23505"}) {
		t.Fatalf("expected false for unique violation")
	}
	if isUndefinedTableErr(errors.New("other error")) {
		t.Fatalf("expected false for generic error")
	}
}
