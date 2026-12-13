package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
		TxID:      500,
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
	if got.NodeID != want.NodeID || !got.Timestamp.Equal(want.Timestamp) || got.Seq != want.Seq || got.TxID != want.TxID || string(got.Payload) != string(want.Payload) {
		t.Fatalf("Dispatched event mismatch: got %+v, want %+v", got, want)
	}

	_ = b.Close()
	if err := b.Dispatch(context.Background(), want); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed on closed bus, got %v", err)
	}
}

func TestPGBusMVCCCursorOrderingAndDedup(t *testing.T) {
	b := &PGBus{
		nodeID: "node-local",
		local:  NewMemoryBus("node-local"),
	}
	defer b.local.Close()

	var delivered []Watermark
	b.Subscribe(TopicRevocation, func(_ context.Context, ev Event) {
		delivered = append(delivered, ev.Watermark())
	})

	ctx := context.Background()
	ts := time.Now().UTC()

	// Ordered composite (TxID, Seq) events advance strictly monotonically;
	// duplicates and older watermarks are dropped, while a higher TxID with a
	// smaller Seq (concurrent PG BIGSERIAL allocation) is validly accepted!
	events := []Event{
		{TxID: 100, Seq: 5, Topic: TopicRevocation, NodeID: "node-a", Timestamp: ts},
		{TxID: 100, Seq: 5, Topic: TopicRevocation, NodeID: "node-a", Timestamp: ts},
		{TxID: 100, Seq: 6, Topic: TopicRevocation, NodeID: "node-a", Timestamp: ts},
		{TxID: 101, Seq: 4, Topic: TopicRevocation, NodeID: "node-b", Timestamp: ts},
		{TxID: 100, Seq: 7, Topic: TopicRevocation, NodeID: "node-a", Timestamp: ts},
	}
	for _, ev := range events {
		if err := b.dispatchOrdered(ctx, ev); err != nil {
			t.Fatalf("dispatchOrdered(%+v): %v", ev.Watermark(), err)
		}
	}
	want := []Watermark{
		{TxID: 100, Seq: 5},
		{TxID: 100, Seq: 6},
		{TxID: 101, Seq: 4},
	}
	if !slices.Equal(delivered, want) {
		t.Fatalf("delivered = %+v, want %+v", delivered, want)
	}
	if got := b.cursor.Current(); got != (Watermark{TxID: 101, Seq: 4}) {
		t.Fatalf("cursor.Current() = %+v, want {TxID:101 Seq:4}", got)
	}

	// Ephemeral events (zero watermark) always pass through without mutating cursor.
	var ephCount int
	b.Subscribe(TopicCatalogWakeup, func(_ context.Context, _ Event) { ephCount++ })
	if err := b.dispatchOrdered(ctx, Event{Topic: TopicCatalogWakeup, Timestamp: ts}); err != nil {
		t.Fatalf("dispatchOrdered(ephemeral): %v", err)
	}
	if ephCount != 1 || b.cursor.Current() != (Watermark{TxID: 101, Seq: 4}) {
		t.Fatalf("ephemeral dispatch mutated cursor or dropped event: count=%d cur=%+v", ephCount, b.cursor.Current())
	}
}

func TestValidatePGEventSizeAccountsForSeqAndTimestamp(t *testing.T) {
	baseEv := Event{
		Topic:     TopicPlaystate,
		NodeID:    "node-1",
		Timestamp: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
	}
	emptyLen, err := json.Marshal(baseEv)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	padLen := maxPGPayload - 10 - len(emptyLen) - len(`,"payload":""`)
	payloadBytes := make([]byte, padLen)
	for i := range payloadBytes {
		payloadBytes[i] = 'a'
	}
	raw, _ := json.Marshal(string(payloadBytes))
	baseEv.Payload = raw

	withoutSeq, _ := json.Marshal(baseEv)
	if len(withoutSeq) > maxPGPayload {
		t.Fatalf("test setup error: withoutSeq len=%d > %d", len(withoutSeq), maxPGPayload)
	}
	if err := validatePGEventSize(baseEv); err == nil {
		t.Fatalf("expected validatePGEventSize to reject borderline %d-byte pre-seq event", len(withoutSeq))
	}

	smallEv := Event{
		Topic:     TopicPlaystate,
		NodeID:    "node-1",
		Timestamp: baseEv.Timestamp,
		Payload:   json.RawMessage(`{"library_id":1}`),
	}
	if err := validatePGEventSize(smallEv); err != nil {
		t.Fatalf("expected small event to pass validatePGEventSize, got %v", err)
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

func TestIsDurableTopicClassification(t *testing.T) {
	durable := []Topic{TopicRevocation, TopicPlaystate, TopicKeyRotation}
	for _, topic := range durable {
		if !IsDurableTopic(topic) {
			t.Errorf("IsDurableTopic(%q) = false, want true", topic)
		}
	}
	ephemeral := []Topic{TopicCatalogWakeup, TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt, TopicEpochReset, Topic("custom_signal")}
	for _, topic := range ephemeral {
		if IsDurableTopic(topic) {
			t.Errorf("IsDurableTopic(%q) = true, want false", topic)
		}
	}
}

func TestPGBusDualChannelLargeDurableAndEphemeralPublish(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	outbox := make(map[int64]Event)
	var nextSeq int64
	var outboxInserts atomic.Int32
	var notifiedPayloads []string

	b := &PGBus{
		nodeID: "node-a",
		local:  NewMemoryBus("node-a"),
		insertOutboxFn: func(_ context.Context, topic Topic, nodeID, payloadJSON string) (int64, time.Time, error) {
			outboxInserts.Add(1)
			nextSeq++
			outbox[nextSeq] = Event{
				TxID:      uint64(100 + nextSeq),
				Seq:       nextSeq,
				Topic:     topic,
				NodeID:    nodeID,
				Timestamp: now,
				Payload:   json.RawMessage(payloadJSON),
			}
			return nextSeq, now, nil
		},
		execNotifyFn: func(_ context.Context, channel, payload string) error {
			if channel != pgNotifyChannel {
				t.Errorf("unexpected notify channel %q", channel)
			}
			notifiedPayloads = append(notifiedPayloads, payload)
			return nil
		},
		fetchCatchUpFn: func(_ context.Context, after Watermark) ([]Event, error) {
			var out []Event
			for _, ev := range outbox {
				if ev.Watermark().After(after) {
					out = append(out, ev)
				}
			}
			slices.SortFunc(out, func(a, b Event) int {
				if a.Watermark().Behind(b.Watermark()) {
					return -1
				}
				if a.Watermark().After(b.Watermark()) {
					return 1
				}
				return 0
			})
			return out, nil
		},
	}
	defer b.local.Close()

	// 1. Durable topic with >10KB payload writes to cluster_events and sends tiny ref over pg_notify.
	largePayload := map[string]any{"blob": string(make([]byte, 12*1024))}
	rawCheck, _ := json.Marshal(largePayload)
	if err := b.Publish(ctx, TopicPlaystate, largePayload); err != nil {
		t.Fatalf("Publish(>10KB durable topic) failed: %v", err)
	}
	if outboxInserts.Load() != 1 || len(notifiedPayloads) != 1 || len(notifiedPayloads[0]) >= 160 {
		t.Fatalf("unexpected durable publish state: inserts=%d notifies=%d len=%d", outboxInserts.Load(), len(notifiedPayloads), len(notifiedPayloads[0]))
	}
	var ref pgNotifyRef
	if err := json.Unmarshal([]byte(notifiedPayloads[0]), &ref); err != nil {
		t.Fatalf("unmarshal ref: %v", err)
	}
	if !ref.Ref || ref.Seq != 1 || ref.Topic != TopicPlaystate || ref.NodeID != "node-a" {
		t.Fatalf("unexpected ref pointer: %+v", ref)
	}

	var gotDurable Event
	var gotDurableCount atomic.Int32
	b.Subscribe(TopicPlaystate, func(_ context.Context, ev Event) {
		gotDurableCount.Add(1)
		gotDurable = ev
	})
	if err := b.handleNotificationPayload(ctx, notifiedPayloads[0]); err != nil {
		t.Fatalf("handleNotificationPayload(ref): %v", err)
	}
	if gotDurableCount.Load() != 1 || gotDurable.Seq != 1 || len(gotDurable.Payload) != len(rawCheck) {
		t.Fatalf("dispatched durable event mismatch: count=%d seq=%d payloadLen=%d want=%d",
			gotDurableCount.Load(), gotDurable.Seq, len(gotDurable.Payload), len(rawCheck))
	}

	// 2. Ephemeral signaling topics NEVER insert into cluster_events and deliver inline via pg_notify.
	var gotWakeup Event
	var gotWakeupCount atomic.Int32
	b.Subscribe(TopicJobsWakeup, func(_ context.Context, ev Event) {
		gotWakeupCount.Add(1)
		gotWakeup = ev
	})
	for _, topic := range []Topic{TopicCatalogWakeup, TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt} {
		if err := b.Publish(ctx, topic, map[string]any{"kind": string(topic)}); err != nil {
			t.Fatalf("Publish(ephemeral %s): %v", topic, err)
		}
	}
	if outboxInserts.Load() != 1 {
		t.Fatalf("ephemeral topics wrote to cluster_events: inserts=%d, want 1", outboxInserts.Load())
	}
	if err := b.handleNotificationPayload(ctx, notifiedPayloads[2]); err != nil {
		t.Fatalf("handleNotificationPayload(ephemeral): %v", err)
	}
	if gotWakeupCount.Load() != 1 || gotWakeup.Topic != TopicJobsWakeup || gotWakeup.Seq != 0 {
		t.Fatalf("ephemeral dispatch mismatch: count=%d ev=%+v", gotWakeupCount.Load(), gotWakeup)
	}
}

func TestPGBusEpochResetOnPrunedMVCCFloor(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)

	b := &PGBus{
		nodeID: "node-a",
		local:  NewMemoryBus("node-a"),
		cursor: mvccCursor{
			cur: Watermark{TxID: 250, Seq: 250},
			now: func() time.Time { return now },
		},
		fetchPrunedFloorFn: func(_ context.Context) (Watermark, error) {
			return Watermark{TxID: 1000, Seq: 1000}, nil // rows <= (1000, 1000) purged
		},
		fetchCatchUpFn: func(_ context.Context, after Watermark) ([]Event, error) {
			rows := []Event{
				{TxID: 1001, Seq: 1001, Topic: TopicPlaystate, NodeID: "node-b", Timestamp: now},
				{TxID: 1002, Seq: 1002, Topic: TopicPlaystate, NodeID: "node-b", Timestamp: now},
			}
			var out []Event
			for _, ev := range rows {
				if ev.Watermark().After(after) {
					out = append(out, ev)
				}
			}
			return out, nil
		},
	}
	defer b.local.Close()

	var resets []EpochResetPayload
	b.Subscribe(TopicEpochReset, func(_ context.Context, ev Event) {
		var p EpochResetPayload
		_ = json.Unmarshal(ev.Payload, &p)
		resets = append(resets, p)
	})
	var replayed []Watermark
	b.Subscribe(TopicPlaystate, func(_ context.Context, ev Event) {
		replayed = append(replayed, ev.Watermark())
	})

	if err := b.drainCommitted(ctx); err != nil {
		t.Fatalf("drainCommitted: %v", err)
	}
	if len(resets) != 1 || resets[0].Reason != "outbox_purged" || resets[0].FromSeq != 250 || resets[0].ToSeq != 1000 {
		t.Fatalf("unexpected purged-floor EpochReset: %+v", resets)
	}
	want := []Watermark{{TxID: 1001, Seq: 1001}, {TxID: 1002, Seq: 1002}}
	if !slices.Equal(replayed, want) {
		t.Fatalf("replayed = %+v, want %+v", replayed, want)
	}
	if got := b.cursor.Current(); got != (Watermark{TxID: 1002, Seq: 1002}) {
		t.Fatalf("cursor after drain = %+v, want {TxID:1002 Seq:1002}", got)
	}
}

func TestPGBusStartFromWatermarkReplaysStrictlyAfterW0(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	allRows := []Event{
		{TxID: 48, Seq: 48, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now},
		{TxID: 49, Seq: 49, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now},
		{TxID: 50, Seq: 50, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now}, // W0
		{TxID: 51, Seq: 52, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now},
		{TxID: 52, Seq: 51, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now}, // higher TxID, lower Seq!
	}

	b := &PGBus{
		nodeID: "node-a",
		local:  NewMemoryBus("node-a"),
		fetchPrunedFloorFn: func(_ context.Context) (Watermark, error) {
			return Watermark{TxID: 40, Seq: 40}, nil
		},
		fetchCatchUpFn: func(_ context.Context, after Watermark) ([]Event, error) {
			var out []Event
			for _, ev := range allRows {
				if ev.Watermark().After(after) {
					out = append(out, ev)
				}
			}
			return out, nil
		},
	}
	defer func() { _ = b.Close() }()

	var got []Watermark
	var resets int
	b.Subscribe(TopicRevocation, func(_ context.Context, ev Event) {
		got = append(got, ev.Watermark())
	})
	b.Subscribe(TopicEpochReset, func(_ context.Context, _ Event) {
		resets++
	})

	w0 := Watermark{TxID: 50, Seq: 50}
	if err := b.StartFrom(ctx, w0); err != nil {
		t.Fatalf("StartFrom(%+v): %v", w0, err)
	}
	if resets != 0 {
		t.Fatalf("unexpected EpochReset during normal StartFrom replay: %d", resets)
	}
	want := []Watermark{{TxID: 51, Seq: 52}, {TxID: 52, Seq: 51}}
	if !slices.Equal(got, want) {
		t.Fatalf("StartFrom(%+v) replayed %+v, want %+v", w0, got, want)
	}

	// Duplicate delivery via LISTEN after StartFrom must be deduplicated.
	if err := b.dispatchOrdered(ctx, allRows[3]); err != nil {
		t.Fatalf("dispatchOrdered duplicate: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("duplicate event was delivered twice: %+v", got)
	}
}

func TestParseBackendKindAndBusConfigValidation(t *testing.T) {
	cases := []struct {
		raw  string
		want BackendKind
	}{
		{"", BackendPGOutbox},
		{"pg_outbox", BackendPGOutbox},
		{"PG_OUTBOX", BackendPGOutbox},
		{"nats", BackendNATS},
		{"NATS", BackendNATS},
	}
	for _, tc := range cases {
		got, err := ParseBackendKind(tc.raw)
		if err != nil {
			t.Fatalf("ParseBackendKind(%q): %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseBackendKind(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	if _, err := ParseBackendKind("redis"); err == nil {
		t.Fatal("expected error for unsupported backend redis")
	}
	if _, err := ParseBackendKind("pg_wal"); err == nil {
		t.Fatal("expected error for removed backend pg_wal")
	}

	if err := (BusConfig{Backend: BackendPGOutbox, NodeID: "n1"}).Validate(); err == nil {
		t.Fatal("expected pg_outbox without PGPool to fail validation")
	}
	if err := (BusConfig{Backend: BackendNATS, NodeID: "n1"}).Validate(); err == nil {
		t.Fatal("expected nats without NATSURL to fail validation")
	}
	if err := (BusConfig{Backend: BackendNATS, NodeID: "n1", NATSURL: "nats://127.0.0.1:4222"}).Validate(); err != nil {
		t.Fatalf("valid nats BusConfig failed validation: %v", err)
	}
}

type busParityHarness struct {
	name             string
	bus              Bus
	emitDurable      func(ctx context.Context, topic Topic, payload any) error
	triggerReset     func(ctx context.Context)
	durableWriteCnt  func() int
	supportsCloseErr bool
}

func runBusContractSuite(t *testing.T, h busParityHarness) {
	t.Helper()
	ctx := context.Background()

	// 1. Durable state topics deliver faithfully.
	durableTopics := []Topic{TopicRevocation, TopicPlaystate, TopicKeyRotation}
	durableCh := make(chan Event, len(durableTopics)*2)
	var unsubs []func()
	for _, topic := range durableTopics {
		unsubs = append(unsubs, h.bus.Subscribe(topic, func(_ context.Context, ev Event) {
			durableCh <- ev
		}))
	}

	if err := h.emitDurable(ctx, TopicRevocation, map[string]any{"scope": "session", "target_id": 77}); err != nil {
		t.Fatalf("[%s] emitDurable(TopicRevocation): %v", h.name, err)
	}
	if err := h.emitDurable(ctx, TopicKeyRotation, map[string]any{"active_epoch": 2}); err != nil {
		t.Fatalf("[%s] emitDurable(TopicKeyRotation): %v", h.name, err)
	}
	if err := h.emitDurable(ctx, TopicPlaystate, map[string]any{"UserID": 5, "ItemID": 101, "Watched": true}); err != nil {
		t.Fatalf("[%s] emitDurable(TopicPlaystate): %v", h.name, err)
	}

	gotDurable := make(map[Topic]Event)
	for len(gotDurable) < len(durableTopics) {
		select {
		case ev := <-durableCh:
			gotDurable[ev.Topic] = ev
		case <-time.After(3 * time.Second):
			t.Fatalf("[%s] timed out waiting for durable topics; got %v", h.name, gotDurable)
		}
	}
	durableWritesBeforeEphemeral := 0
	if h.durableWriteCnt != nil {
		durableWritesBeforeEphemeral = h.durableWriteCnt()
	}

	// 2. Ephemeral signaling topics deliver with Seq==0 and zero durable persistence writes.
	ephemeralTopics := []Topic{TopicCatalogWakeup, TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt}
	ephCh := make(chan Event, len(ephemeralTopics)*2)
	for _, topic := range ephemeralTopics {
		unsubs = append(unsubs, h.bus.Subscribe(topic, func(_ context.Context, ev Event) {
			ephCh <- ev
		}))
	}
	for _, topic := range ephemeralTopics {
		if err := h.bus.Publish(ctx, topic, map[string]string{"signal": string(topic)}); err != nil {
			t.Fatalf("[%s] Publish(ephemeral %s): %v", h.name, topic, err)
		}
	}

	gotEph := make(map[Topic]Event)
	for len(gotEph) < len(ephemeralTopics) {
		select {
		case ev := <-ephCh:
			if ev.Seq != 0 {
				t.Fatalf("[%s] ephemeral topic %s had non-zero Seq %d", h.name, ev.Topic, ev.Seq)
			}
			gotEph[ev.Topic] = ev
		case <-time.After(3 * time.Second):
			t.Fatalf("[%s] timed out waiting for ephemeral topics; got %v", h.name, gotEph)
		}
	}
	if h.durableWriteCnt != nil && h.durableWriteCnt() != durableWritesBeforeEphemeral {
		t.Fatalf("[%s] ephemeral signaling topics wrote to durable store: before=%d after=%d",
			h.name, durableWritesBeforeEphemeral, h.durableWriteCnt())
	}

	// 3. Unsubscribe stops further delivery and is idempotent.
	for _, u := range unsubs {
		u()
		u()
	}
	if err := h.bus.Publish(ctx, TopicJobsWakeup, map[string]string{"after": "unsub"}); err != nil {
		t.Fatalf("[%s] Publish after unsubscribe: %v", h.name, err)
	}
	select {
	case ev := <-ephCh:
		t.Fatalf("[%s] received event after unsubscribe: %+v", h.name, ev)
	case <-time.After(50 * time.Millisecond):
	}

	// 4. TopicEpochReset delivery on unrecoverable lag/purge.
	resetCh := make(chan EpochResetPayload, 2)
	h.bus.Subscribe(TopicEpochReset, func(_ context.Context, ev Event) {
		var p EpochResetPayload
		if err := json.Unmarshal(ev.Payload, &p); err == nil {
			resetCh <- p
		}
	})
	h.triggerReset(ctx)
	select {
	case rst := <-resetCh:
		if rst.Reason == "" {
			t.Fatalf("[%s] TopicEpochReset missing Reason", h.name)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("[%s] timed out waiting for TopicEpochReset", h.name)
	}

	// 5. Graceful Close() cleanly shuts down the bus.
	if err := h.bus.Close(); err != nil {
		t.Fatalf("[%s] Close: %v", h.name, err)
	}
	if h.supportsCloseErr {
		if err := h.bus.Publish(ctx, TopicJobsWakeup, nil); !errors.Is(err, ErrClosed) {
			t.Fatalf("[%s] Publish after Close = %v, want ErrClosed", h.name, err)
		}
	}
}

func TestBusBackendContractParity(t *testing.T) {
	t.Run("MemoryBus", func(t *testing.T) {
		mb := NewMemoryBus("parity-mem")
		runBusContractSuite(t, busParityHarness{
			name: "MemoryBus",
			bus:  mb,
			emitDurable: func(ctx context.Context, topic Topic, payload any) error {
				return mb.Publish(ctx, topic, payload)
			},
			triggerReset: func(ctx context.Context) {
				_ = mb.Publish(ctx, TopicEpochReset, EpochResetPayload{Reason: "mem_reset", FromSeq: 1, ToSeq: 10})
			},
			supportsCloseErr: true,
		})
	})

	t.Run("PGBus_MVCCOutbox", func(t *testing.T) {
		var (
			mu        sync.Mutex
			outbox    []Event
			nextSeq   int64
			outboxCnt atomic.Int32
			pgBus     *PGBus
		)
		pgBus = &PGBus{
			nodeID: "parity-pg",
			local:  NewMemoryBus("parity-pg"),
			insertOutboxFn: func(_ context.Context, topic Topic, nodeID, payloadJSON string) (int64, time.Time, error) {
				mu.Lock()
				nextSeq++
				seq := nextSeq
				now := time.Now().UTC()
				outbox = append(outbox, Event{TxID: uint64(10 + seq), Seq: seq, Topic: topic, NodeID: nodeID, Timestamp: now, Payload: json.RawMessage(payloadJSON)})
				mu.Unlock()
				outboxCnt.Add(1)
				return seq, now, nil
			},
			execNotifyFn: func(ctx context.Context, _ string, payload string) error {
				return pgBus.handleNotificationPayload(ctx, payload)
			},
			fetchCatchUpFn: func(_ context.Context, after Watermark) ([]Event, error) {
				mu.Lock()
				var out []Event
				for _, ev := range outbox {
					if ev.Watermark().After(after) {
						out = append(out, ev)
					}
				}
				mu.Unlock()
				return out, nil
			},
		}
		runBusContractSuite(t, busParityHarness{
			name: "PGBus",
			bus:  pgBus,
			emitDurable: func(ctx context.Context, topic Topic, payload any) error {
				return pgBus.Publish(ctx, topic, payload)
			},
			triggerReset: func(ctx context.Context) {
				pgBus.emitEpochReset(ctx, "outbox_purged", 1, 100)
			},
			durableWriteCnt: func() int { return int(outboxCnt.Load()) },
		})
	})

	t.Run("NATSBus_JetStreamAndCore", func(t *testing.T) {
		var (
			jsMu    sync.Mutex
			jsSeq   uint64
			jsCount atomic.Int32
			nb      *NATSBus
		)
		nb = &NATSBus{
			cfg:   NATSConfig{NodeID: "parity-nats", Stream: DefaultNATSStream},
			local: NewMemoryBus("parity-nats"),
			publishDurableFn: func(_ context.Context, subject string, payload []byte) (uint64, error) {
				jsMu.Lock()
				jsSeq++
				seq := jsSeq
				jsMu.Unlock()
				jsCount.Add(1)
				nb.deliverDurablePayload(subject, payload, seq)
				return seq, nil
			},
			publishCoreFn: func(subject string, payload []byte) error {
				nb.deliverCorePayload(subject, payload)
				return nil
			},
		}
		runBusContractSuite(t, busParityHarness{
			name: "NATSBus",
			bus:  nb,
			emitDurable: func(ctx context.Context, topic Topic, payload any) error {
				return nb.Publish(ctx, topic, payload)
			},
			triggerReset: func(_ context.Context) {
				nb.enqueueEpochReset("jetstream_purged", 3, 999)
			},
			durableWriteCnt:  func() int { return int(jsCount.Load()) },
			supportsCloseErr: true,
		})
	})
}

func TestPGBusCoalescedMVCCNotifyAndSafetyPoll(t *testing.T) {
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)

	var (
		mu         sync.Mutex
		xmin       uint64 = 25 // simulate older txid=25 holding back pg_snapshot_xmin initially
		outbox     []Event
		fetchCalls atomic.Int32
	)
	for i := int64(1); i <= 50; i++ {
		outbox = append(outbox, Event{
			TxID:      uint64(i),
			Seq:       i,
			Topic:     TopicPlaystate,
			NodeID:    "node-writer",
			Timestamp: now,
			Payload:   json.RawMessage(fmt.Sprintf(`{"seq":%d}`, i)),
		})
	}

	b := &PGBus{
		nodeID:             "node-reader",
		local:              NewMemoryBus("node-reader"),
		notifyCh:           make(chan struct{}, 1),
		notifyDebounce:     15 * time.Millisecond,
		safetyPollInterval: 30 * time.Millisecond,
		fetchCatchUpFn: func(_ context.Context, after Watermark) ([]Event, error) {
			fetchCalls.Add(1)
			mu.Lock()
			curXmin := xmin
			var out []Event
			for _, ev := range outbox {
				if ev.TxID < curXmin && ev.Watermark().After(after) {
					out = append(out, ev)
				}
			}
			mu.Unlock()
			return out, nil
		},
	}

	var (
		recvMu   sync.Mutex
		received []Watermark
	)
	b.Subscribe(TopicPlaystate, func(_ context.Context, ev Event) {
		recvMu.Lock()
		received = append(received, ev.Watermark())
		recvMu.Unlock()
	})

	runCtx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.notifyLoopActive.Store(true)
	b.wg.Add(1)
	go b.notifyFetchLoop(runCtx)
	defer func() { _ = b.Close() }()

	// Fire a burst of 50 pg_notify refs; only txid < 25 (24 rows) are visible behind xmin.
	for seq := int64(1); seq <= 50; seq++ {
		raw, _ := json.Marshal(pgNotifyRef{Seq: seq, Topic: TopicPlaystate, NodeID: "node-writer", Ref: true})
		if err := b.handleNotificationPayload(runCtx, string(raw)); err != nil {
			t.Fatalf("handleNotificationPayload(%d): %v", seq, err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		recvMu.Lock()
		n := len(received)
		recvMu.Unlock()
		if n == 24 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	recvMu.Lock()
	gotBefore := len(received)
	recvMu.Unlock()
	if gotBefore != 24 {
		t.Fatalf("delivered behind xmin=25 = %d, want 24", gotBefore)
	}

	// Older txid=25 commits -> xmin advances to 100 -> safety poll drains remaining 26 rows strictly in order with ZERO gaps!
	mu.Lock()
	xmin = 100
	mu.Unlock()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		recvMu.Lock()
		n := len(received)
		recvMu.Unlock()
		if n == 50 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	recvMu.Lock()
	defer recvMu.Unlock()
	if len(received) != 50 {
		t.Fatalf("delivered after xmin advance = %d, want 50", len(received))
	}
	for i := 1; i < len(received); i++ {
		if !received[i].After(received[i-1]) {
			t.Fatalf("out-of-order delivery at %d: %+v <= %+v", i, received[i], received[i-1])
		}
	}
}

func TestPGBusCleanupOutboxBatchedAndDeadline(t *testing.T) {
	now := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)
	wantCutoff := now.Add(-outboxRetention)

	remaining := int64(12_345)
	var batchCalls int
	b := &PGBus{
		nodeID: "node-clean",
		local:  NewMemoryBus("node-clean"),
		cursor: mvccCursor{
			now: func() time.Time { return now },
		},
		deleteOutboxBatchFn: func(_ context.Context, cutoff time.Time, limit int) (int64, error) {
			batchCalls++
			if !cutoff.Equal(wantCutoff) {
				t.Errorf("cutoff = %v, want %v", cutoff, wantCutoff)
			}
			if limit != outboxCleanupBatchSize {
				t.Errorf("limit = %d, want %d", limit, outboxCleanupBatchSize)
			}
			n := int64(limit)
			if remaining < n {
				n = remaining
			}
			remaining -= n
			return n, nil
		},
	}
	defer b.local.Close()

	if err := b.cleanupOutboxOnce(context.Background()); err != nil {
		t.Fatalf("cleanupOutboxOnce: %v", err)
	}
	if batchCalls != 3 || remaining != 0 {
		t.Fatalf("batchCalls=%d remaining=%d, want 3 calls and 0 remaining", batchCalls, remaining)
	}

	var deadlineCalls int
	bDeadline := &PGBus{
		nodeID:           "node-clean-deadline",
		local:            NewMemoryBus("node-clean-deadline"),
		cleanupBatchSize: 100,
		cursor: mvccCursor{
			now: func() time.Time { return now },
		},
		deleteOutboxBatchFn: func(_ context.Context, _ time.Time, limit int) (int64, error) {
			deadlineCalls++
			return int64(limit), nil
		},
	}
	defer bDeadline.local.Close()

	shortCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := bDeadline.cleanupOutboxOnce(shortCtx); err != nil {
		t.Fatalf("cleanupOutboxOnce(short deadline) returned error: %v", err)
	}
	if deadlineCalls != 1 {
		t.Fatalf("expected cleanup to stop after 1 batch when approaching deadline, got %d batches", deadlineCalls)
	}

	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := bDeadline.cleanupOutboxOnce(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
