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
		{Seq: 3, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: ts.Add(3 * time.Second), Payload: json.RawMessage(`{"n":3}`)}, // out-of-order late commit
		{Seq: 3, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: ts.Add(3 * time.Second), Payload: json.RawMessage(`{"n":3}`)}, // duplicate
		{Seq: 5, Topic: TopicPlaystate, NodeID: "node-other", Timestamp: ts.Add(2 * time.Second), Payload: json.RawMessage(`{"n":5}`)},  // duplicate
		{Seq: 0, Topic: TopicPlaystate, NodeID: "node-fallback", Timestamp: ts.Add(4 * time.Second), Payload: json.RawMessage(`{"n":0}`)},
		{Seq: 6, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: ts.Add(5 * time.Second), Payload: json.RawMessage(`{"n":6}`)},
	}
	for _, ev := range inputs {
		if err := b.dispatchDedup(ctx, ev); err != nil {
			t.Fatalf("dispatchDedup(seq=%d): %v", ev.Seq, err)
		}
	}

	wantSeqs := []int64{1, 2, 5, 3, 0, 6}
	if len(received) != len(wantSeqs) {
		t.Fatalf("received %d events, want %d: %+v", len(received), len(wantSeqs), received)
	}
	for i, wantSeq := range wantSeqs {
		if received[i].Seq != wantSeq {
			t.Fatalf("received[%d].Seq = %d, want %d", i, received[i].Seq, wantSeq)
		}
	}
	if received[0].NodeID != "node-remote" || received[2].NodeID != "node-other" || received[4].NodeID != "node-fallback" {
		t.Fatalf("originating NodeID not preserved: %+v", received)
	}
	if !received[0].Timestamp.Equal(ts) {
		t.Fatalf("Timestamp = %v, want %v", received[0].Timestamp, ts)
	}
	if gotHigh := b.tracker.HighSeq(); gotHigh != 6 {
		t.Fatalf("highSeq = %d, want 6", gotHigh)
	}
	if gotContig := b.tracker.ContiguousSeq(); gotContig != 3 {
		t.Fatalf("contiguousSeq = %d, want 3 (gap at 4 still open)", gotContig)
	}

	// Concurrent overlapping sequences must deliver every sequence exactly once.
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
		go func(worker int) {
			defer wg.Done()
			if worker%2 == 0 {
				for seq := int64(7); seq <= 50; seq++ {
					_ = b.dispatchDedup(ctx, Event{
						Seq:       seq,
						Topic:     TopicCatalogDelta,
						NodeID:    "node-remote",
						Timestamp: ts,
					})
				}
			} else {
				// Reverse order to force concurrent out-of-order arrivals under -race.
				for seq := int64(50); seq >= 7; seq-- {
					_ = b.dispatchDedup(ctx, Event{
						Seq:       seq,
						Topic:     TopicCatalogDelta,
						NodeID:    "node-remote",
						Timestamp: ts,
					})
				}
			}
		}(g)
	}
	wg.Wait()

	for seq := int64(7); seq <= 50; seq++ {
		if count := seen[seq]; count != 1 {
			t.Fatalf("seq %d delivered %d times, want 1", seq, count)
		}
	}
	if gotHigh := b.tracker.HighSeq(); gotHigh != 50 {
		t.Fatalf("highSeq after concurrent dispatch = %d, want 50", gotHigh)
	}
}

func TestPGBusOutOfOrderDeliveryAndDedup(t *testing.T) {
	b := &PGBus{
		nodeID: "node-local",
		local:  NewMemoryBus("node-local"),
	}
	defer b.local.Close()
	b.tracker.Seed(99)

	var got []int64
	b.Subscribe(TopicPlaystate, func(_ context.Context, ev Event) {
		got = append(got, ev.Seq)
	})

	ctx := context.Background()
	ts := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// Tx B (seq=101) commits before Tx A (seq=100), then duplicates arrive.
	for _, seq := range []int64{101, 100, 101, 100} {
		if err := b.dispatchDedup(ctx, Event{
			Seq:       seq,
			Topic:     TopicPlaystate,
			NodeID:    "node-remote",
			Timestamp: ts,
		}); err != nil {
			t.Fatalf("dispatchDedup(%d): %v", seq, err)
		}
	}

	if len(got) != 2 || got[0] != 101 || got[1] != 100 {
		t.Fatalf("delivered seqs = %v, want [101 100]", got)
	}
	contig, high, seenLen, gapLen := b.tracker.Stats()
	if contig != 101 || high != 101 || seenLen != 0 || gapLen != 0 {
		t.Fatalf("tracker stats = (contig=%d high=%d seen=%d gaps=%d), want (101, 101, 0, 0)", contig, high, seenLen, gapLen)
	}
}

func TestPGBusGapFillLateCommitAndRollbackRetirement(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advanceNow := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	var fetchCalls atomic.Int32
	b := &PGBus{
		nodeID:          "node-local",
		local:           NewMemoryBus("node-local"),
		gapCh:           make(chan struct{}, 1),
		gapRetryDelay:   10 * time.Millisecond,
		gapPollInterval: 15 * time.Millisecond,
		tracker: seqTracker{
			gapGrace: 30 * time.Second,
			now:      getNow,
		},
		fetchRangeFn: func(_ context.Context, afterSeq, maxSeq int64) ([]Event, error) {
			call := fetchCalls.Add(1)
			// 1st poll: seq 100 still uncommitted, seq 101 rolled back.
			if call == 1 {
				return nil, nil
			}
			// 2nd+ poll: seq 100 committed and is now visible in cluster_events; seq 101 never exists.
			if afterSeq < 100 && maxSeq >= 100 {
				return []Event{{
					Seq:       100,
					Topic:     TopicRevocation,
					NodeID:    "node-remote",
					Timestamp: getNow(),
					Payload:   json.RawMessage(`{"revoked":100}`),
				}}, nil
			}
			return nil, nil
		},
	}
	b.tracker.Seed(99)

	var (
		mu       sync.Mutex
		received []int64
	)
	b.Subscribe(TopicRevocation, func(_ context.Context, ev Event) {
		mu.Lock()
		received = append(received, ev.Seq)
		mu.Unlock()
	})

	runCtx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.wg.Add(1)
	go b.gapFillLoop(runCtx)
	defer func() { _ = b.Close() }()

	// Seq 102 arrives while 100 (slow commit) and 101 (rolled back) are missing.
	if err := b.dispatchDedup(runCtx, Event{
		Seq:       102,
		Topic:     TopicRevocation,
		NodeID:    "node-remote",
		Timestamp: getNow(),
	}); err != nil {
		t.Fatalf("dispatchDedup(102): %v", err)
	}

	// Wait for gapFillLoop to recover late-committed seq 100.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		gotLen := len(received)
		mu.Unlock()
		if gotLen == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	gotSnapshot := append([]int64(nil), received...)
	mu.Unlock()
	if len(gotSnapshot) != 2 || gotSnapshot[0] != 102 || gotSnapshot[1] != 100 {
		t.Fatalf("received after late commit gap-fill = %v, want [102 100]", gotSnapshot)
	}
	contig, high, seenLen, gapLen := b.tracker.Stats()
	if contig != 100 || high != 102 || seenLen != 1 || gapLen != 1 {
		t.Fatalf("stats before rollback retirement = (contig=%d high=%d seen=%d gaps=%d), want (100, 102, 1, 1)", contig, high, seenLen, gapLen)
	}

	// Advance clock past gapGrace (30s) so rolled-back seq 101 retires and memory is reclaimed.
	advanceNow(31 * time.Second)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c, h, s, g := b.tracker.Stats()
		if c == 102 && h == 102 && s == 0 && g == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	contig, high, seenLen, gapLen = b.tracker.Stats()
	t.Fatalf("timed out waiting for rollback retirement; stats = (contig=%d high=%d seen=%d gaps=%d)", contig, high, seenLen, gapLen)
}

func TestSeqTrackerMaxWindowBoundsMemory(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tr := seqTracker{
		gapGrace:  30 * time.Second,
		maxWindow: 64,
		now:       func() time.Time { return now },
	}
	tr.Seed(1)

	deliver, gapOpened, overflowed, overflowFrom, overflowTo := tr.Accept(100_000)
	if !deliver || !gapOpened || !overflowed || overflowFrom != 1 || overflowTo != 100_000 {
		t.Fatalf("Accept(100_000) = (deliver=%v, gapOpened=%v, overflowed=%v, from=%d, to=%d), want (true, true, true, 1, 100000)",
			deliver, gapOpened, overflowed, overflowFrom, overflowTo)
	}
	contig, high, seenLen, gapLen := tr.Stats()
	if high != 100_000 || contig != 100_000-64 {
		t.Fatalf("unexpected watermarks: contig=%d high=%d", contig, high)
	}
	if seenLen > 64 || gapLen > 64 {
		t.Fatalf("memory not bounded by maxWindow=64: seenLen=%d gapLen=%d", seenLen, gapLen)
	}

	// An event within the window (99_999) is still delivered; one below floor (100) is rejected.
	if ok, _, _, _, _ := tr.Accept(99_999); !ok {
		t.Fatal("expected seq 99_999 inside window to be delivered")
	}
	if ok, _, _, _, _ := tr.Accept(100); ok {
		t.Fatal("expected seq 100 below evicted floor to be rejected")
	}

	// After grace window expires, all gaps retire and maps drain completely.
	tr.RetireGaps(now.Add(31 * time.Second))
	contig, high, seenLen, gapLen = tr.Stats()
	if contig != 100_000 || high != 100_000 || seenLen != 0 || gapLen != 0 {
		t.Fatalf("after retirement stats = (contig=%d high=%d seen=%d gaps=%d), want (100000, 100000, 0, 0)", contig, high, seenLen, gapLen)
	}
}

func TestValidatePGEventSizeAccountsForSeqAndTimestamp(t *testing.T) {
	// Construct an event that fits without Seq, but exceeds maxPGPayload once a max int64 Seq is added.
	baseEv := Event{
		Topic:     TopicCatalogDelta,
		NodeID:    "node-1",
		Timestamp: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
	}
	emptyLen, err := json.Marshal(baseEv)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	// Make payload bring pre-seq event to 7490 bytes (under 7500 without seq, over 7500 with seq).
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

	// A comfortably smaller payload passes.
	smallEv := Event{
		Topic:     TopicCatalogDelta,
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
	durable := []Topic{TopicRevocation, TopicCatalogDelta, TopicPlaystate}
	for _, topic := range durable {
		if !IsDurableTopic(topic) {
			t.Errorf("IsDurableTopic(%q) = false, want true", topic)
		}
	}
	ephemeral := []Topic{TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt, TopicEpochReset, Topic("custom_signal")}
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
		fetchCatchUpFn: func(_ context.Context, afterSeq int64) ([]Event, error) {
			var out []Event
			for seq, ev := range outbox {
				if seq > afterSeq {
					out = append(out, ev)
				}
			}
			slices.SortFunc(out, func(a, b Event) int {
				if a.Seq < b.Seq {
					return -1
				}
				if a.Seq > b.Seq {
					return 1
				}
				return 0
			})
			return out, nil
		},
	}
	defer b.local.Close()

	// 1. Durable topic with >10 KB payload succeeds with zero 7,500-byte error and emits tiny ref:true pointer.
	largeIDs := make([]int64, 2500)
	for i := range largeIDs {
		largeIDs[i] = int64(100_000 + i)
	}
	largePayload := map[string]any{"library_id": 7, "item_ids": largeIDs}
	rawCheck, _ := json.Marshal(largePayload)
	if len(rawCheck) <= 10_240 {
		t.Fatalf("test setup error: payload only %d bytes, want >10KB", len(rawCheck))
	}

	if err := b.Publish(ctx, TopicCatalogDelta, largePayload); err != nil {
		t.Fatalf("Publish(>10KB durable topic) failed: %v", err)
	}
	if outboxInserts.Load() != 1 {
		t.Fatalf("outboxInserts = %d, want 1", outboxInserts.Load())
	}
	if len(notifiedPayloads) != 1 {
		t.Fatalf("notifiedPayloads len = %d, want 1", len(notifiedPayloads))
	}
	if len(notifiedPayloads[0]) >= 160 {
		t.Fatalf("durable pg_notify pointer too large (%d bytes): %s", len(notifiedPayloads[0]), notifiedPayloads[0])
	}
	var ref pgNotifyRef
	if err := json.Unmarshal([]byte(notifiedPayloads[0]), &ref); err != nil {
		t.Fatalf("unmarshal ref pointer: %v", err)
	}
	if !ref.Ref || ref.Seq != 1 || ref.Topic != TopicCatalogDelta || ref.NodeID != "node-a" {
		t.Fatalf("unexpected ref pointer: %+v", ref)
	}

	// Receiver resolves ref:true pointer from cluster_events and dispatches full >10KB payload.
	var gotCatalog Event
	var gotCatalogCount atomic.Int32
	b.Subscribe(TopicCatalogDelta, func(_ context.Context, ev Event) {
		gotCatalogCount.Add(1)
		gotCatalog = ev
	})
	if err := b.handleNotificationPayload(ctx, notifiedPayloads[0]); err != nil {
		t.Fatalf("handleNotificationPayload(ref): %v", err)
	}
	if gotCatalogCount.Load() != 1 || gotCatalog.Seq != 1 || len(gotCatalog.Payload) != len(rawCheck) {
		t.Fatalf("dispatched durable event mismatch: count=%d seq=%d payloadLen=%d want=%d",
			gotCatalogCount.Load(), gotCatalog.Seq, len(gotCatalog.Payload), len(rawCheck))
	}

	// 2. Ephemeral signaling topics NEVER insert into cluster_events and deliver inline via pg_notify.
	var gotWakeup Event
	var gotWakeupCount atomic.Int32
	b.Subscribe(TopicJobsWakeup, func(_ context.Context, ev Event) {
		gotWakeupCount.Add(1)
		gotWakeup = ev
	})
	for _, topic := range []Topic{TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt} {
		if err := b.Publish(ctx, topic, map[string]any{"kind": string(topic)}); err != nil {
			t.Fatalf("Publish(ephemeral %s): %v", topic, err)
		}
	}
	if outboxInserts.Load() != 1 {
		t.Fatalf("ephemeral topics unexpectedly wrote to cluster_events: inserts=%d, want 1", outboxInserts.Load())
	}
	if len(notifiedPayloads) != 5 {
		t.Fatalf("notifiedPayloads len = %d, want 5", len(notifiedPayloads))
	}
	// Deliver the inline TopicJobsWakeup notification (index 1).
	if err := b.handleNotificationPayload(ctx, notifiedPayloads[1]); err != nil {
		t.Fatalf("handleNotificationPayload(ephemeral): %v", err)
	}
	if gotWakeupCount.Load() != 1 || gotWakeup.Topic != TopicJobsWakeup || gotWakeup.Seq != 0 {
		t.Fatalf("ephemeral dispatch mismatch: count=%d ev=%+v", gotWakeupCount.Load(), gotWakeup)
	}
}

func TestPGBusEpochResetOnWindowOverflowAndPurgedGap(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)

	// Part A: seqTracker window overflow emits TopicEpochReset instead of silently dropping.
	bOverflow := &PGBus{
		nodeID: "node-a",
		local:  NewMemoryBus("node-a"),
		tracker: seqTracker{
			maxWindow: 32,
			now:       func() time.Time { return now },
		},
	}
	defer bOverflow.local.Close()
	bOverflow.tracker.Seed(10)

	var resets []EpochResetPayload
	bOverflow.Subscribe(TopicEpochReset, func(_ context.Context, ev Event) {
		var p EpochResetPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Errorf("unmarshal EpochResetPayload: %v", err)
		}
		resets = append(resets, p)
	})
	var delivered []int64
	bOverflow.Subscribe(TopicRevocation, func(_ context.Context, ev Event) {
		delivered = append(delivered, ev.Seq)
	})

	if err := bOverflow.dispatchDedup(ctx, Event{Seq: 500, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now}); err != nil {
		t.Fatalf("dispatchDedup(500): %v", err)
	}
	if len(resets) != 1 || resets[0].Reason != "seq_window_overflow" || resets[0].FromSeq != 10 || resets[0].ToSeq != 500 {
		t.Fatalf("unexpected overflow EpochReset: %+v", resets)
	}
	if len(delivered) != 1 || delivered[0] != 500 {
		t.Fatalf("expected seq 500 to still be delivered, got %v", delivered)
	}

	// Part B: catchUp detects purged gap (MIN(seq) > lastSeq+1) and emits TopicEpochReset,
	// then cleanly replays surviving rows >= MIN(seq) with zero spurious gaps.
	bPurged := &PGBus{
		nodeID: "node-a",
		local:  NewMemoryBus("node-a"),
		tracker: seqTracker{
			now: func() time.Time { return now },
		},
		fetchMinSeqFn: func(_ context.Context) (int64, error) {
			return 1001, nil // rows 1..1000 purged after >1h partition
		},
		fetchCatchUpFn: func(_ context.Context, afterSeq int64) ([]Event, error) {
			if afterSeq < 1001 {
				return []Event{
					{Seq: 1001, Topic: TopicCatalogDelta, NodeID: "node-b", Timestamp: now, Payload: json.RawMessage(`{"library_id":1}`)},
					{Seq: 1002, Topic: TopicCatalogDelta, NodeID: "node-b", Timestamp: now, Payload: json.RawMessage(`{"library_id":2}`)},
				}, nil
			}
			return nil, nil
		},
	}
	defer bPurged.local.Close()
	bPurged.tracker.Seed(250)

	var purgeResets []EpochResetPayload
	bPurged.Subscribe(TopicEpochReset, func(_ context.Context, ev Event) {
		var p EpochResetPayload
		_ = json.Unmarshal(ev.Payload, &p)
		purgeResets = append(purgeResets, p)
	})
	var replayed []int64
	bPurged.Subscribe(TopicCatalogDelta, func(_ context.Context, ev Event) {
		replayed = append(replayed, ev.Seq)
	})

	if err := bPurged.catchUp(ctx); err != nil {
		t.Fatalf("catchUp: %v", err)
	}
	if len(purgeResets) != 1 || purgeResets[0].Reason != "outbox_purged" || purgeResets[0].FromSeq != 250 || purgeResets[0].ToSeq != 1001 {
		t.Fatalf("unexpected purged-gap EpochReset: %+v", purgeResets)
	}
	if len(replayed) != 2 || replayed[0] != 1001 || replayed[1] != 1002 {
		t.Fatalf("replayed seqs = %v, want [1001 1002]", replayed)
	}
	if bPurged.tracker.HasGaps() || bPurged.tracker.ContiguousSeq() != 1002 {
		t.Fatalf("expected contiguousSeq=1002 with zero gaps, got contig=%d hasGaps=%v",
			bPurged.tracker.ContiguousSeq(), bPurged.tracker.HasGaps())
	}
}

func TestPGBusStartFromWatermarkReplaysStrictlyAfterW0(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	allRows := []Event{
		{Seq: 48, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now},
		{Seq: 49, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now},
		{Seq: 50, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now}, // W0
		{Seq: 51, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now}, // committed during WarmRevocations
		{Seq: 52, Topic: TopicRevocation, NodeID: "node-b", Timestamp: now}, // committed during RefreshAll
	}

	b := &PGBus{
		nodeID: "node-a",
		local:  NewMemoryBus("node-a"),
		fetchMinSeqFn: func(_ context.Context) (int64, error) {
			return 48, nil
		},
		fetchCatchUpFn: func(_ context.Context, afterSeq int64) ([]Event, error) {
			var out []Event
			for _, ev := range allRows {
				if ev.Seq > afterSeq {
					out = append(out, ev)
				}
			}
			return out, nil
		},
	}
	defer func() { _ = b.Close() }()

	var got []int64
	var resets int
	b.Subscribe(TopicRevocation, func(_ context.Context, ev Event) {
		got = append(got, ev.Seq)
	})
	b.Subscribe(TopicEpochReset, func(_ context.Context, _ Event) {
		resets++
	})

	const w0 int64 = 50
	if err := b.StartFrom(ctx, w0); err != nil {
		t.Fatalf("StartFrom(%d): %v", w0, err)
	}
	if resets != 0 {
		t.Fatalf("unexpected EpochReset during normal StartFrom replay: %d", resets)
	}
	if len(got) != 2 || got[0] != 51 || got[1] != 52 {
		t.Fatalf("StartFrom(50) replayed %v, want [51 52]", got)
	}
	if b.tracker.ContiguousSeq() != 52 {
		t.Fatalf("ContiguousSeq = %d, want 52", b.tracker.ContiguousSeq())
	}

	// Duplicate delivery of seq 51 via LISTEN after StartFrom must be deduplicated.
	if err := b.dispatchDedup(ctx, allRows[3]); err != nil {
		t.Fatalf("dispatchDedup duplicate 51: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("duplicate seq 51 was delivered twice: %v", got)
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
		{"pg_wal", BackendPGWAL},
		{"  Pg_Wal  ", BackendPGWAL},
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

	// Backend-specific BusConfig validation checks.
	if err := (BusConfig{Backend: BackendPGOutbox, NodeID: "n1"}).Validate(); err == nil {
		t.Fatal("expected pg_outbox without PGPool to fail validation")
	}
	// pg_wal is frozen by default and must be rejected unless AllowExperimentalWAL is set.
	frozenCfg := BusConfig{
		Backend:           BackendPGWAL,
		NodeID:            "n1",
		DirectDatabaseURL: "postgres://goby:pass@127.0.0.1:5432/goby",
	}
	if err := frozenCfg.Validate(); !errors.Is(err, ErrWALBackendFrozen) {
		t.Fatalf("expected ErrWALBackendFrozen without AllowExperimentalWAL, got %v", err)
	}
	if _, err := NewDeferred(context.Background(), frozenCfg); !errors.Is(err, ErrWALBackendFrozen) {
		t.Fatalf("expected NewDeferred to reject frozen pg_wal with ErrWALBackendFrozen, got %v", err)
	}
	if err := (BusConfig{Backend: BackendPGWAL, NodeID: "n1", AllowExperimentalWAL: true}).Validate(); err == nil {
		t.Fatal("expected pg_wal without DirectDatabaseURL to fail validation")
	}
	if err := (BusConfig{
		Backend:              BackendPGWAL,
		NodeID:               "n1",
		DirectDatabaseURL:    "postgres://goby:pass@127.0.0.1:5432/goby",
		WALPublication:       "bad;drop table",
		AllowExperimentalWAL: true,
	}).Validate(); err == nil {
		t.Fatal("expected pg_wal with unsafe publication name to fail validation")
	}
	allowedWALCfg := BusConfig{
		Backend:              BackendPGWAL,
		NodeID:               "n1",
		DirectDatabaseURL:    "postgres://goby:pass@127.0.0.1:5432/goby",
		AllowExperimentalWAL: true,
	}
	if err := allowedWALCfg.Validate(); err != nil {
		t.Fatalf("valid opted-in pg_wal BusConfig failed validation: %v", err)
	}
	walStream, err := NewDeferred(context.Background(), allowedWALCfg)
	if err != nil {
		t.Fatalf("NewDeferred with AllowExperimentalWAL failed: %v", err)
	}
	_ = walStream.Close()
	if err := (BusConfig{Backend: BackendNATS, NodeID: "n1"}).Validate(); err == nil {
		t.Fatal("expected nats without NATSURL to fail validation")
	}
	if err := (BusConfig{Backend: BackendNATS, NodeID: "n1", NATSURL: "nats://127.0.0.1:4222"}).Validate(); err != nil {
		t.Fatalf("valid nats BusConfig failed validation: %v", err)
	}
}

// busParityHarness adapts each Bus implementation (MemoryBus, PGBus outbox v2,
// WALBus pgoutput+pg_notify, NATSBus JetStream+Core) to one shared contract suite.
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
	durableTopics := []Topic{TopicRevocation, TopicCatalogDelta, TopicPlaystate}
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
	if err := h.emitDurable(ctx, TopicCatalogDelta, map[string]any{"library_id": 3, "item_id": 101}); err != nil {
		t.Fatalf("[%s] emitDurable(TopicCatalogDelta): %v", h.name, err)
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
	ephemeralTopics := []Topic{TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt}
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

	// 4. TopicEpochReset delivery on unrecoverable lag/gap/invalidation.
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

	t.Run("PGBus_OutboxV2", func(t *testing.T) {
		var (
			mu         sync.Mutex
			outbox     = make(map[int64]Event)
			nextSeq    int64
			outboxCnt  atomic.Int32
			pgBus      *PGBus
		)
		pgBus = &PGBus{
			nodeID: "parity-pg",
			local:  NewMemoryBus("parity-pg"),
			insertOutboxFn: func(_ context.Context, topic Topic, nodeID, payloadJSON string) (int64, time.Time, error) {
				mu.Lock()
				nextSeq++
				seq := nextSeq
				now := time.Now().UTC()
				outbox[seq] = Event{Seq: seq, Topic: topic, NodeID: nodeID, Timestamp: now, Payload: json.RawMessage(payloadJSON)}
				mu.Unlock()
				outboxCnt.Add(1)
				return seq, now, nil
			},
			execNotifyFn: func(ctx context.Context, _ string, payload string) error {
				return pgBus.handleNotificationPayload(ctx, payload)
			},
			fetchCatchUpFn: func(_ context.Context, afterSeq int64) ([]Event, error) {
				mu.Lock()
				var out []Event
				for seq, ev := range outbox {
					if seq > afterSeq {
						out = append(out, ev)
					}
				}
				mu.Unlock()
				slices.SortFunc(out, func(a, b Event) int {
					if a.Seq < b.Seq {
						return -1
					}
					if a.Seq > b.Seq {
						return 1
					}
					return 0
				})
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

	t.Run("WALBus_PGOutput", func(t *testing.T) {
		wb, err := NewWALBusDeferred(WALConfig{NodeID: "parity-wal"})
		if err != nil {
			t.Fatalf("NewWALBusDeferred: %v", err)
		}
		var outboxWrites atomic.Int32
		wb.execNotifyFn = func(ctx context.Context, _ string, payload string) error {
			wb.handleSignalPayload(ctx, payload)
			return nil
		}

		// Register relation metadata for durable table WAL translation.
		ts := time.Now().UTC()
		_ = wb.ProcessXLogData(context.Background(), XLogData{
			WALStart: 0x10, ServerWALEnd: 0x20, ServerTime: ts,
			WALData: encodeRelation(1, "public", "revocations", 'f', []RelationColumn{
				{Flags: 1, Name: "id"}, {Name: "scope"}, {Name: "target_id"}, {Name: "min_epoch"}, {Name: "expires_at"},
			}),
		})
		_ = wb.ProcessXLogData(context.Background(), XLogData{
			WALStart: 0x20, ServerWALEnd: 0x30, ServerTime: ts,
			WALData: encodeRelation(2, "public", "catalog_items", 'd', []RelationColumn{
				{Flags: 1, Name: "id"}, {Name: "library_id"},
			}),
		})
		_ = wb.ProcessXLogData(context.Background(), XLogData{
			WALStart: 0x30, ServerWALEnd: 0x40, ServerTime: ts,
			WALData: encodeRelation(3, "public", "user_item_state", 'd', []RelationColumn{
				{Flags: 1, Name: "user_id"}, {Flags: 1, Name: "item_id"}, {Name: "watched"},
				{Name: "position_ms"}, {Name: "play_count"}, {Name: "favorite"}, {Name: "last_played_at"},
			}),
		})

		var nextLSN LSN = 0x100
		runBusContractSuite(t, busParityHarness{
			name: "WALBus",
			bus:  wb,
			emitDurable: func(ctx context.Context, topic Topic, _ any) error {
				nextLSN += 0x100
				var walData []byte
				switch topic {
				case TopicRevocation:
					walData = encodeInsert(1, []TupleColumn{textCol("1"), textCol("session"), textCol("77"), textCol("0"), textCol("2026-12-12 00:00:00+00")})
				case TopicCatalogDelta:
					walData = encodeInsert(2, []TupleColumn{textCol("101"), textCol("3")})
				case TopicPlaystate:
					walData = encodeInsert(3, []TupleColumn{textCol("5"), textCol("101"), textCol("t"), textCol("0"), textCol("1"), textCol("f"), textCol("2026-12-11 19:00:00+00")})
				}
				if err := wb.ProcessXLogData(ctx, XLogData{WALStart: nextLSN, ServerWALEnd: nextLSN + 0x10, ServerTime: ts, WALData: encodeBegin(nextLSN+0x20, ts, 1)}); err != nil {
					return err
				}
				if err := wb.ProcessXLogData(ctx, XLogData{WALStart: nextLSN + 0x10, ServerWALEnd: nextLSN + 0x20, ServerTime: ts, WALData: walData}); err != nil {
					return err
				}
				return wb.ProcessXLogData(ctx, XLogData{WALStart: nextLSN + 0x20, ServerWALEnd: nextLSN + 0x30, ServerTime: ts, WALData: encodeCommit(0, nextLSN+0x20, nextLSN+0x30, ts)})
			},
			triggerReset: func(ctx context.Context) {
				wb.HandleReplicationError(ctx, &pgconn.PgError{Code: pgCodeObjectNotInState, Message: "replication slot invalidated"})
			},
			durableWriteCnt:  func() int { return int(outboxWrites.Load()) },
			supportsCloseErr: true,
		})
	})

	t.Run("NATSBus_JetStreamAndCore", func(t *testing.T) {
		srv := startMockNATSServer(t, "", nil)
		nb, err := NewNATSBus(context.Background(), NATSConfig{
			NodeID:        "parity-nats",
			URL:           srv.URL(),
			ReconnectWait: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewNATSBus: %v", err)
		}
		runBusContractSuite(t, busParityHarness{
			name: "NATSBus",
			bus:  nb,
			emitDurable: func(ctx context.Context, topic Topic, payload any) error {
				return nb.Publish(ctx, topic, payload)
			},
			triggerReset: func(_ context.Context) {
				srv.PurgeBefore(DefaultNATSStream, 999)
				srv.DropAllClients()
			},
			durableWriteCnt:  srv.JSStoredCount,
			supportsCloseErr: true,
		})
	})
}

func TestPGBusCoalescedBatchedNotifyFetch(t *testing.T) {
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)

	var (
		mu         sync.Mutex
		outbox     = make(map[int64]Event)
		fetchCalls atomic.Int32
		gapCalls   atomic.Int32
	)
	// Populate 50 contiguous events (seq 1..50), leaving seq 25 uncommitted initially.
	for seq := int64(1); seq <= 50; seq++ {
		if seq == 25 {
			continue
		}
		outbox[seq] = Event{
			Seq:       seq,
			Topic:     TopicCatalogDelta,
			NodeID:    "node-writer",
			Timestamp: now,
			Payload:   json.RawMessage(fmt.Sprintf(`{"seq":%d}`, seq)),
		}
	}

	b := &PGBus{
		nodeID:         "node-reader",
		local:          NewMemoryBus("node-reader"),
		notifyCh:       make(chan struct{}, 1),
		notifyDebounce: 15 * time.Millisecond,
		gapCh:          make(chan struct{}, 1),
		fetchCatchUpFn: func(_ context.Context, afterSeq int64) ([]Event, error) {
			fetchCalls.Add(1)
			mu.Lock()
			var out []Event
			for seq, ev := range outbox {
				if seq > afterSeq {
					out = append(out, ev)
				}
			}
			mu.Unlock()
			slices.SortFunc(out, func(a, b Event) int {
				if a.Seq < b.Seq {
					return -1
				}
				if a.Seq > b.Seq {
					return 1
				}
				return 0
			})
			if len(out) > notifyBatchSize {
				out = out[:notifyBatchSize]
			}
			return out, nil
		},
		fetchBySeqsFn: func(_ context.Context, seqs []int64) ([]Event, error) {
			gapCalls.Add(1)
			mu.Lock()
			var out []Event
			for _, seq := range seqs {
				if ev, ok := outbox[seq]; ok {
					out = append(out, ev)
				}
			}
			mu.Unlock()
			return out, nil
		},
	}

	var (
		recvMu   sync.Mutex
		received = make(map[int64]int)
	)
	b.Subscribe(TopicCatalogDelta, func(_ context.Context, ev Event) {
		recvMu.Lock()
		received[ev.Seq]++
		recvMu.Unlock()
	})

	runCtx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.notifyLoopActive.Store(true)
	b.wg.Add(1)
	go b.notifyFetchLoop(runCtx)
	defer func() { _ = b.Close() }()

	// Fire a burst of 49 durable ref notifications (1..50 excluding 25).
	for seq := int64(1); seq <= 50; seq++ {
		if seq == 25 {
			continue
		}
		raw, err := json.Marshal(pgNotifyRef{
			Seq:    seq,
			Topic:  TopicCatalogDelta,
			NodeID: "node-writer",
			Ref:    true,
		})
		if err != nil {
			t.Fatalf("marshal ref: %v", err)
		}
		if err := b.handleNotificationPayload(runCtx, string(raw)); err != nil {
			t.Fatalf("handleNotificationPayload(%d): %v", seq, err)
		}
	}

	// Wait until all 49 committed events are delivered.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		recvMu.Lock()
		n := len(received)
		recvMu.Unlock()
		if n == 49 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	recvMu.Lock()
	gotInitial := len(received)
	recvMu.Unlock()
	if gotInitial != 49 {
		t.Fatalf("delivered %d events, want 49", gotInitial)
	}
	// Coalescing must collapse 49 notifications into far fewer than 49 queries (typically 1-2).
	if calls := fetchCalls.Load(); calls > 3 {
		t.Fatalf("expected coalesced batched fetch (<=3 queries for 49 notifications), got %d", calls)
	}

	// Now late-committing seq 25 commits and sends its pg_notify ref.
	mu.Lock()
	outbox[25] = Event{
		Seq:       25,
		Topic:     TopicCatalogDelta,
		NodeID:    "node-writer",
		Timestamp: now,
		Payload:   json.RawMessage(`{"seq":25}`),
	}
	mu.Unlock()
	raw25, _ := json.Marshal(pgNotifyRef{Seq: 25, Topic: TopicCatalogDelta, NodeID: "node-writer", Ref: true})
	if err := b.handleNotificationPayload(runCtx, string(raw25)); err != nil {
		t.Fatalf("handleNotificationPayload(25): %v", err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		recvMu.Lock()
		n := len(received)
		recvMu.Unlock()
		if n == 50 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	recvMu.Lock()
	defer recvMu.Unlock()
	if len(received) != 50 {
		t.Fatalf("delivered %d events after late commit, want 50", len(received))
	}
	for seq := int64(1); seq <= 50; seq++ {
		if received[seq] != 1 {
			t.Fatalf("seq %d delivered %d times, want 1", seq, received[seq])
		}
	}
	if gapCalls.Load() == 0 {
		t.Fatal("expected late-commit gap to be fetched via fetchBySeqsFn (WHERE seq = ANY($1))")
	}
	if contig := b.tracker.ContiguousSeq(); contig != 50 {
		t.Fatalf("ContiguousSeq = %d, want 50", contig)
	}
}

func TestPGBusGapFillBatchedAnySeqs(t *testing.T) {
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)

	var queriedBatches [][]int64
	b := &PGBus{
		nodeID: "node-local",
		local:  NewMemoryBus("node-local"),
		tracker: seqTracker{
			gapGrace: 30 * time.Second,
			now:      func() time.Time { return now },
		},
		fetchBySeqsFn: func(_ context.Context, seqs []int64) ([]Event, error) {
			cp := append([]int64(nil), seqs...)
			queriedBatches = append(queriedBatches, cp)
			var out []Event
			for _, s := range seqs {
				if s == 101 || s == 104 {
					out = append(out, Event{
						Seq:       s,
						Topic:     TopicPlaystate,
						NodeID:    "node-remote",
						Timestamp: now,
					})
				}
			}
			return out, nil
		},
	}
	defer b.local.Close()
	b.tracker.Seed(100)

	var got []int64
	b.Subscribe(TopicPlaystate, func(_ context.Context, ev Event) {
		got = append(got, ev.Seq)
	})

	ctx := context.Background()
	// Deliver 102 and 105, leaving gaps at [101, 103, 104].
	_ = b.dispatchDedup(ctx, Event{Seq: 102, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: now})
	_ = b.dispatchDedup(ctx, Event{Seq: 105, Topic: TopicPlaystate, NodeID: "node-remote", Timestamp: now})

	if err := b.fillGapsOnce(ctx); err != nil {
		t.Fatalf("fillGapsOnce: %v", err)
	}
	if len(queriedBatches) != 1 {
		t.Fatalf("queriedBatches = %v, want 1 batch", queriedBatches)
	}
	wantQuery := []int64{101, 103, 104}
	if !slices.Equal(queriedBatches[0], wantQuery) {
		t.Fatalf("queried seqs = %v, want %v (must only query missing gaps, not already-seen 102)", queriedBatches[0], wantQuery)
	}
	wantDelivered := []int64{102, 105, 101, 104}
	if !slices.Equal(got, wantDelivered) {
		t.Fatalf("delivered = %v, want %v", got, wantDelivered)
	}
	// Only seq 103 remains open as a gap.
	if rem := b.tracker.GapSeqs(); !slices.Equal(rem, []int64{103}) {
		t.Fatalf("remaining gaps = %v, want [103]", rem)
	}
}

func TestPGBusCleanupOutboxBatchedAndDeadline(t *testing.T) {
	now := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)
	wantCutoff := now.Add(-outboxRetention)

	// Part A: loops bounded batches until a partial batch (< limit) terminates cleanup.
	remaining := int64(12_345)
	var batchCalls int
	b := &PGBus{
		nodeID: "node-clean",
		local:  NewMemoryBus("node-clean"),
		tracker: seqTracker{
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

	// Part B: yields cleanly without error when context deadline is approaching.
	var deadlineCalls int
	bDeadline := &PGBus{
		nodeID:           "node-clean-deadline",
		local:            NewMemoryBus("node-clean-deadline"),
		cleanupBatchSize: 100,
		tracker: seqTracker{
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

	// Part C: respects already-cancelled context.
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := bDeadline.cleanupOutboxOnce(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
