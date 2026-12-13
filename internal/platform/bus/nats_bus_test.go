package bus

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateNATSConfig(t *testing.T) {
	// Missing NodeID.
	if _, err := validateNATSConfig(NATSConfig{URL: "nats://127.0.0.1:4222"}); err == nil {
		t.Fatal("expected error for empty NodeID")
	}

	// Missing URL.
	if _, err := validateNATSConfig(NATSConfig{NodeID: "n1"}); err == nil {
		t.Fatal("expected error for empty URL")
	}

	// Unsupported scheme.
	if _, err := validateNATSConfig(NATSConfig{NodeID: "n1", URL: "http://127.0.0.1:4222"}); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}

	// Missing host.
	if _, err := validateNATSConfig(NATSConfig{NodeID: "n1", URL: "nats://"}); err == nil {
		t.Fatal("expected error for missing host")
	}

	// Invalid stream name.
	for _, bad := range []string{"bad.stream", "bad*stream", "bad>stream", "bad/stream", "bad stream"} {
		if _, err := validateNATSConfig(NATSConfig{
			NodeID: "n1",
			URL:    "nats://127.0.0.1:4222",
			Stream: bad,
		}); err == nil {
			t.Fatalf("expected error for invalid stream name %q", bad)
		}
	}

	// Valid multi-endpoint URL with bare host + tls:// + defaults applied.
	got, err := validateNATSConfig(NATSConfig{
		NodeID: "  node-1  ",
		URL:    "127.0.0.1:4222, tls://nats-2.internal:4222",
		Token:  "secret",
	})
	if err != nil {
		t.Fatalf("validateNATSConfig valid: %v", err)
	}
	if got.NodeID != "node-1" {
		t.Fatalf("NodeID = %q, want node-1", got.NodeID)
	}
	if got.URL != "nats://127.0.0.1:4222,tls://nats-2.internal:4222" {
		t.Fatalf("URL = %q", got.URL)
	}
	if got.Stream != DefaultNATSStream {
		t.Fatalf("Stream = %q, want %q", got.Stream, DefaultNATSStream)
	}
	if got.ConnectTimeout != defaultNATSConnectTimeout ||
		got.RequestTimeout != defaultNATSRequestTimeout ||
		got.PingInterval != defaultNATSPingInterval ||
		got.ReconnectWait != defaultNATSReconnectWait {
		t.Fatalf("unexpected default durations: %+v", got)
	}
}

func TestNATSSubjectTopicMapping(t *testing.T) {
	durable := []Topic{TopicRevocation, TopicPlaystate, TopicKeyRotation}
	for _, topic := range durable {
		subj := natsSubjectForTopic(topic)
		want := natsStatePrefix + string(topic)
		if subj != want {
			t.Fatalf("natsSubjectForTopic(%q) = %q, want %q", topic, subj, want)
		}
		roundTrip, ok := natsTopicFromSubject(subj)
		if !ok || roundTrip != topic {
			t.Fatalf("natsTopicFromSubject(%q) = (%q, %v), want (%q, true)", subj, roundTrip, ok, topic)
		}
	}

	ephemeral := []Topic{TopicCatalogWakeup, TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt}
	for _, topic := range ephemeral {
		subj := natsSubjectForTopic(topic)
		want := natsSignalPrefix + string(topic)
		if subj != want {
			t.Fatalf("natsSubjectForTopic(%q) = %q, want %q", topic, subj, want)
		}
		roundTrip, ok := natsTopicFromSubject(subj)
		if !ok || roundTrip != topic {
			t.Fatalf("natsTopicFromSubject(%q) = (%q, %v), want (%q, true)", subj, roundTrip, ok, topic)
		}
	}

	if _, ok := natsTopicFromSubject("other.prefix.foo"); ok {
		t.Fatal("expected false for unrelated NATS subject")
	}
	if _, ok := natsTopicFromSubject(natsStatePrefix); ok {
		t.Fatal("expected false for empty topic suffix")
	}
}

func TestNATSEnvelopeEncodeDecode(t *testing.T) {
	fixedTS := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	largeBlob := strings.Repeat("Z", 20*1024)

	encoded, err := encodeNATSEvent("node-pub", fixedTS, TopicPlaystate, map[string]any{
		"library_id": 7,
		"blob":       largeBlob,
	})
	if err != nil {
		t.Fatalf("encodeNATSEvent: %v", err)
	}

	ev, err := decodeNATSEvent(natsStatePrefix+string(TopicPlaystate), encoded, 42)
	if err != nil {
		t.Fatalf("decodeNATSEvent: %v", err)
	}
	if ev.Seq != 42 || ev.Topic != TopicPlaystate || ev.NodeID != "node-pub" || !ev.Timestamp.Equal(fixedTS) {
		t.Fatalf("decoded metadata mismatch: %+v", ev)
	}
	var body map[string]any
	if err := json.Unmarshal(ev.Payload, &body); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if s, _ := body["blob"].(string); len(s) != 20*1024 {
		t.Fatalf("decoded blob len = %d, want %d", len(s), 20*1024)
	}

	// Fallback to subject-derived topic when JSON envelope omits topic.
	evFallback, err := decodeNATSEvent(natsSignalPrefix+string(TopicJobsWakeup), []byte(`{"node_id":"n2"}`), 0)
	if err != nil {
		t.Fatalf("decodeNATSEvent fallback: %v", err)
	}
	if evFallback.Topic != TopicJobsWakeup || evFallback.Seq != 0 {
		t.Fatalf("fallback decode = %+v", evFallback)
	}

	// Invalid JSON fails cleanly.
	if _, err := decodeNATSEvent(natsSignalPrefix+"x", []byte("{bad"), 0); err == nil {
		t.Fatal("expected error for malformed JSON envelope")
	}
}

func TestNATSBusEphemeralVsDurableRoutingAndSequenceGap(t *testing.T) {
	var (
		mu             sync.Mutex
		durableSeq     uint64
		durableSubjs   []string
		ephemeralSubjs []string
	)

	var nb *NATSBus
	nb = &NATSBus{
		cfg:   NATSConfig{NodeID: "node-1", Stream: DefaultNATSStream},
		local: NewMemoryBus("node-1"),
		publishDurableFn: func(_ context.Context, subject string, payload []byte) (uint64, error) {
			mu.Lock()
			durableSeq++
			seq := durableSeq
			durableSubjs = append(durableSubjs, subject)
			mu.Unlock()
			nb.deliverDurablePayload(subject, payload, seq)
			return seq, nil
		},
		publishCoreFn: func(subject string, payload []byte) error {
			mu.Lock()
			ephemeralSubjs = append(ephemeralSubjs, subject)
			mu.Unlock()
			nb.deliverCorePayload(subject, payload)
			return nil
		},
	}
	defer func() { _ = nb.Close() }()

	var gotDurable []Event
	var gotEphemeral []Event
	var gotResets []EpochResetPayload

	nb.Subscribe(TopicRevocation, func(_ context.Context, ev Event) {
		gotDurable = append(gotDurable, ev)
	})
	nb.Subscribe(TopicJobsWakeup, func(_ context.Context, ev Event) {
		gotEphemeral = append(gotEphemeral, ev)
	})
	nb.Subscribe(TopicEpochReset, func(_ context.Context, ev Event) {
		var p EpochResetPayload
		if err := json.Unmarshal(ev.Payload, &p); err == nil {
			gotResets = append(gotResets, p)
		}
	})

	ctx := context.Background()
	if err := nb.Publish(ctx, TopicRevocation, map[string]int{"id": 1}); err != nil {
		t.Fatalf("Publish durable: %v", err)
	}
	if err := nb.Publish(ctx, TopicJobsWakeup, map[string]bool{"wake": true}); err != nil {
		t.Fatalf("Publish ephemeral: %v", err)
	}

	if len(durableSubjs) != 1 || durableSubjs[0] != "goby.state.goby_revocation" {
		t.Fatalf("durableSubjs = %v", durableSubjs)
	}
	if len(ephemeralSubjs) != 1 || ephemeralSubjs[0] != "goby.signal.goby_jobs_wakeup" {
		t.Fatalf("ephemeralSubjs = %v", ephemeralSubjs)
	}
	if len(gotDurable) != 1 || gotDurable[0].Seq != 1 {
		t.Fatalf("gotDurable = %+v", gotDurable)
	}
	if len(gotEphemeral) != 1 || gotEphemeral[0].Seq != 0 {
		t.Fatalf("gotEphemeral = %+v", gotEphemeral)
	}

	// Duplicate seq 1 must be deduplicated.
	dupPayload, _ := encodeNATSEvent("node-1", time.Now().UTC(), TopicRevocation, map[string]int{"id": 1})
	nb.deliverDurablePayload("goby.state.goby_revocation", dupPayload, 1)
	if len(gotDurable) != 1 {
		t.Fatalf("duplicate seq 1 was not deduplicated: len=%d", len(gotDurable))
	}

	// Sequence jump (1 -> 4) must emit TopicEpochReset with jetstream_sequence_gap.
	gapPayload, _ := encodeNATSEvent("node-1", time.Now().UTC(), TopicRevocation, map[string]int{"id": 4})
	nb.deliverDurablePayload("goby.state.goby_revocation", gapPayload, 4)
	if len(gotResets) != 1 || gotResets[0].Reason != "jetstream_sequence_gap" || gotResets[0].FromSeq != 1 || gotResets[0].ToSeq != 4 {
		t.Fatalf("unexpected gap reset: %+v", gotResets)
	}
	if len(gotDurable) != 2 || gotDurable[1].Seq != 4 {
		t.Fatalf("expected seq 4 delivered after gap reset, got %+v", gotDurable)
	}
}

func TestComputeJSStartSeq(t *testing.T) {
	// Fresh empty stream.
	start, reason, _, _ := computeJSStartSeq(0, 0, 0)
	if start != 1 || reason != "" {
		t.Fatalf("empty stream: start=%d reason=%q", start, reason)
	}

	// Normal resume after watermark 3 when stream has [1..5].
	start, reason, _, _ = computeJSStartSeq(3, 1, 5)
	if start != 4 || reason != "" {
		t.Fatalf("normal resume: start=%d reason=%q", start, reason)
	}

	// Retention purge: watermark 3, stream firstSeq jumped to 50.
	start, reason, from, to := computeJSStartSeq(3, 50, 60)
	if start != 50 || reason != "jetstream_purged" || from != 3 || to != 50 {
		t.Fatalf("purged: start=%d reason=%q from=%d to=%d", start, reason, from, to)
	}

	// Stream reset/recreated: watermark 40, stream lastSeq is 5.
	start, reason, from, to = computeJSStartSeq(40, 1, 5)
	if start != 1 || reason != "jetstream_stream_reset" || from != 40 || to != 5 {
		t.Fatalf("reset: start=%d reason=%q from=%d to=%d", start, reason, from, to)
	}
}

func TestNATSBusClosedBehavior(t *testing.T) {
	nb := &NATSBus{
		cfg:   NATSConfig{NodeID: "closed-node", Stream: DefaultNATSStream},
		local: NewMemoryBus("closed-node"),
	}

	var calls atomic.Int32
	nb.Subscribe(TopicJobsWakeup, func(_ context.Context, _ Event) {
		calls.Add(1)
	})

	if err := nb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close is idempotent.
	if err := nb.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	ctx := context.Background()
	if err := nb.Publish(ctx, TopicJobsWakeup, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Publish(ephemeral) after Close = %v, want ErrClosed", err)
	}
	if err := nb.Publish(ctx, TopicRevocation, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Publish(durable) after Close = %v, want ErrClosed", err)
	}
	if _, err := nb.CurrentWatermark(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("CurrentWatermark after Close = %v, want ErrClosed", err)
	}
	if err := nb.StartFrom(ctx, Watermark{Seq: 10}); !errors.Is(err, ErrClosed) {
		t.Fatalf("StartFrom after Close = %v, want ErrClosed", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("unexpected handler invocation after Close: %d", calls.Load())
	}
}

func TestNATSBusDurableOverflowEmitsEpochReset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nb := &NATSBus{
		cfg:        NATSConfig{NodeID: "overflow-node", Stream: DefaultNATSStream},
		local:      NewMemoryBus("overflow-node"),
		dispatchCh: make(chan Event, 1),
	}
	defer func() { _ = nb.local.Close() }()

	resets := make(chan EpochResetPayload, 2)
	nb.Subscribe(TopicEpochReset, func(_ context.Context, ev Event) {
		var p EpochResetPayload
		if json.Unmarshal(ev.Payload, &p) == nil {
			resets <- p
		}
	})

	// Fill the 1-slot dispatch queue, then deliver a second durable revocation event.
	p1, _ := encodeNATSEvent("peer-1", time.Now().UTC(), TopicRevocation, map[string]int{"id": 1})
	p2, _ := encodeNATSEvent("peer-1", time.Now().UTC(), TopicRevocation, map[string]int{"id": 2})
	nb.deliverDurablePayload("goby.state.goby_revocation", p1, 1)
	nb.deliverDurablePayload("goby.state.goby_revocation", p2, 2)

	nb.wg.Add(1)
	go nb.dispatchLoop(ctx)

	select {
	case got := <-resets:
		if got.Reason != "nats_dispatch_overflow" || got.FromSeq != 2 || got.ToSeq != 2 {
			t.Fatalf("unexpected overflow reset payload: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for nats_dispatch_overflow TopicEpochReset")
	}

	cancel()
	nb.wg.Wait()
}
