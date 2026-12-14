package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// queuedTestBus records published events without delivering them until a test
// explicitly flushes them in any desired out-of-order permutation.
type queuedTestBus struct {
	mu     sync.Mutex
	closed bool
	nextID uint64
	subs   map[bus.Topic]map[uint64]bus.Handler
	queued []bus.Event
}

func newQueuedTestBus() *queuedTestBus {
	return &queuedTestBus{
		subs: make(map[bus.Topic]map[uint64]bus.Handler),
	}
}

func (b *queuedTestBus) Publish(_ context.Context, topic bus.Topic, payload any) error {
	var raw json.RawMessage
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		raw = data
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return bus.ErrClosed
	}
	b.queued = append(b.queued, bus.Event{
		Topic:     topic,
		Timestamp: time.Now().UTC(),
		Payload:   raw,
	})
	b.mu.Unlock()
	return nil
}

func (b *queuedTestBus) Subscribe(topic bus.Topic, handler bus.Handler) func() {
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	if b.subs[topic] == nil {
		b.subs[topic] = make(map[uint64]bus.Handler)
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

func (b *queuedTestBus) Close() error {
	b.mu.Lock()
	b.closed = true
	clear(b.subs)
	b.queued = nil
	b.mu.Unlock()
	return nil
}

func (b *queuedTestBus) waitCount(t *testing.T, want int, timeout time.Duration) {
	t.Helper()
	waitForCondition(t, timeout, fmt.Sprintf("queued bus count >= %d", want), func() bool {
		b.mu.Lock()
		n := len(b.queued)
		b.mu.Unlock()
		return n >= want
	})
}

func (b *queuedTestBus) takeAll() []bus.Event {
	b.mu.Lock()
	out := append([]bus.Event(nil), b.queued...)
	b.queued = nil
	b.mu.Unlock()
	return out
}

func (b *queuedTestBus) deliver(ctx context.Context, ev bus.Event) {
	b.mu.Lock()
	var handlers []bus.Handler
	for _, h := range b.subs[ev.Topic] {
		handlers = append(handlers, h)
	}
	b.mu.Unlock()
	for _, h := range handlers {
		h(ctx, ev)
	}
}

func decodeSeekPreempt(t *testing.T, ev bus.Event) bus.SeekPreemptPayload {
	t.Helper()
	var pe bus.SeekPreemptPayload
	if err := json.Unmarshal(ev.Payload, &pe); err != nil {
		t.Fatalf("unmarshal SeekPreemptPayload: %v", err)
	}
	return pe
}

func TestG4_CrossSenderOutOfOrderSeekAndDetachDoNotDisruptNewerIntent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	qBus := newQueuedTestBus()
	defer qBus.Close()
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	makeNode := func(nodeID string) *Scheduler {
		s, serr := NewScheduler(newSyntheticStreamRunner(200, 1*time.Millisecond), cache, SchedulerConfig{
			MaxPoolSlots:      2,
			SeekDebounce:      -1,
			LookaheadSegments: 4,
			IdleTimeout:       30 * time.Second,
			EventBus:          qBus,
			NodeID:            nodeID,
		})
		if serr != nil {
			t.Fatalf("NewScheduler(%s): %v", nodeID, serr)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}

	nodeA := makeNode("node-a")
	nodeB := makeNode("node-b")
	nodeC := makeNode("node-c")

	baseReq := SegmentRequest{
		SessionID:      501,
		AssetID:        9100,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	// Intent 1 starts on node-a (seg 0); hold its Seek event in qBus (delayed).
	req1 := baseReq
	req1.IntentRevision = 1
	req1.SegmentIndex = 0
	if _, err := nodeA.FetchSegment(ctx, req1); err != nil {
		t.Fatalf("node-a FetchSegment(rev=1, seg=0): %v", err)
	}
	qBus.waitCount(t, 1, 2*time.Second)
	evFromA := qBus.takeAll()[0]
	if pe := decodeSeekPreempt(t, evFromA); pe.NodeID != "node-a" || pe.IntentRevision != 1 || pe.Op != bus.SeekPreemptOpSeek {
		t.Fatalf("unexpected evFromA: %+v", pe)
	}

	// Intent 2 seeks to seg 40 on node-b; hold its Seek event in qBus too.
	req2 := baseReq
	req2.IntentRevision = 2
	req2.SegmentIndex = 40
	if _, err := nodeB.FetchSegment(ctx, req2); err != nil {
		t.Fatalf("node-b FetchSegment(rev=2, seg=40): %v", err)
	}
	qBus.waitCount(t, 1, 2*time.Second)
	evFromB := qBus.takeAll()[0]
	if pe := decodeSeekPreempt(t, evFromB); pe.NodeID != "node-b" || pe.IntentRevision != 2 {
		t.Fatalf("unexpected evFromB: %+v", pe)
	}

	// Intent 3 seeks to seg 80 on node-c; hold its Seek event.
	req3 := baseReq
	req3.IntentRevision = 3
	req3.SegmentIndex = 80
	if _, err := nodeC.FetchSegment(ctx, req3); err != nil {
		t.Fatalf("node-c FetchSegment(rev=3, seg=80): %v", err)
	}
	qBus.waitCount(t, 1, 2*time.Second)
	evFromC := qBus.takeAll()[0]
	if pe := decodeSeekPreempt(t, evFromC); pe.NodeID != "node-c" || pe.IntentRevision != 3 {
		t.Fatalf("unexpected evFromC: %+v", pe)
	}

	// Deliver delayed rev=1 (from node-a) and rev=2 (from node-b) FIRST!
	// Neither may preempt node-c (rev=3), and rev=1 may NOT preempt node-b (rev=2).
	qBus.deliver(ctx, evFromA)
	qBus.deliver(ctx, evFromB)

	if stC := nodeC.Stats(); stC.ActiveStreams != 1 || stC.UsedSlots != 1 || stC.Preemptions != 0 {
		t.Fatalf("delayed older peer seeks mutated node-c rev=3 stream: %+v", stC)
	}
	if stB := nodeB.Stats(); stB.ActiveStreams != 1 || stB.UsedSlots != 1 || stB.Preemptions != 0 {
		t.Fatalf("delayed rev=1 from node-a mutated node-b rev=2 stream: %+v", stB)
	}
	// Meanwhile node-a (rev=1) MUST have been retired by evFromB (rev=2 > 1).
	waitForCondition(t, 2*time.Second, "node-a retires rev=1 on rev=2 from node-b", func() bool {
		stA := nodeA.Stats()
		return stA.ActiveStreams == 0 && stA.UsedSlots == 0 && stA.Preemptions == 1
	})

	// Also deliver a delayed lane detach and delayed StopAll at rev=2 from node-a
	// and node-b: node-c (rev=3) MUST remain completely untouched.
	staleDetach, _ := json.Marshal(bus.SeekPreemptPayload{
		NodeID: "node-a", SessionID: 501, IntentRevision: 2, Op: bus.SeekPreemptOpDetach, Lane: "video", Seq: 99,
	})
	staleStop, _ := json.Marshal(bus.SeekPreemptPayload{
		NodeID: "node-b", SessionID: 501, IntentRevision: 2, Op: bus.SeekPreemptOpStopAll, Seq: 99,
	})
	qBus.deliver(ctx, bus.Event{Topic: bus.TopicSeekPreempt, Payload: staleDetach})
	qBus.deliver(ctx, bus.Event{Topic: bus.TopicSeekPreempt, Payload: staleStop})

	if stC := nodeC.Stats(); stC.ActiveStreams != 1 || stC.UsedSlots != 1 || stC.Preemptions != 0 {
		t.Fatalf("stale rev=2 detach/stop mutated node-c rev=3 stream: %+v", stC)
	}

	// Now deliver evFromC (rev=3): node-b (rev=2) MUST retire immediately, while
	// node-c keeps its rev=3 stream.
	qBus.deliver(ctx, evFromC)
	waitForCondition(t, 2*time.Second, "node-b retires rev=2 on rev=3 from node-c", func() bool {
		stB := nodeB.Stats()
		return stB.ActiveStreams == 0 && stB.UsedSlots == 0 && stB.Preemptions == 1
	})
	if stC := nodeC.Stats(); stC.ActiveStreams != 1 || stC.UsedSlots != 1 || stC.Preemptions != 0 {
		t.Fatalf("node-c self-preempted on its own rev=3 event: %+v", stC)
	}

	// A delayed local HTTP request at rev=2 arriving at node-a or node-c MUST be
	// rejected with ErrPreempted without starting a stream or disturbing rev=3.
	lateReq := baseReq
	lateReq.IntentRevision = 2
	lateReq.SegmentIndex = 120
	if _, err := nodeC.FetchSegment(ctx, lateReq); !errors.Is(err, ErrPreempted) {
		t.Fatalf("node-c stale FetchSegment(rev=2) err = %v, want ErrPreempted", err)
	}
	if _, err := nodeA.FetchSegment(ctx, lateReq); !errors.Is(err, ErrPreempted) {
		t.Fatalf("node-a stale FetchSegment(rev=2) after peer rev=3 err = %v, want ErrPreempted", err)
	}
	if stA := nodeA.Stats(); stA.ActiveStreams != 0 || stA.UsedSlots != 0 {
		t.Fatalf("stale request spawned stream on node-a: %+v", stA)
	}
	if stC := nodeC.Stats(); stC.ActiveStreams != 1 || stC.UsedSlots != 1 || stC.Preemptions != 0 {
		t.Fatalf("stale local request disturbed node-c rev=3 stream: %+v", stC)
	}
}

func TestG4_VersionedStopAllStopsCurrentIntentAndPreventsResurrection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	qBus := newQueuedTestBus()
	defer qBus.Close()
	cache, _ := segcache.NewRingStore(16<<20, "")

	nodeA, err := NewScheduler(newSyntheticStreamRunner(200, 1*time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, IdleTimeout: 30 * time.Second, EventBus: qBus, NodeID: "node-a",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer func() { _ = nodeA.Close() }()

	nodeB, err := NewScheduler(newSyntheticStreamRunner(200, 1*time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, IdleTimeout: 30 * time.Second, EventBus: qBus, NodeID: "node-b",
	})
	if err != nil {
		t.Fatalf("NewScheduler B: %v", err)
	}
	defer func() { _ = nodeB.Close() }()

	req := SegmentRequest{
		SessionID: 601, IntentRevision: 4, AssetID: 9101, MediaRevision: 1,
		ProfileHash: "1080p", Track: "video", SegmentIndex: 10, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	if _, err := nodeA.FetchSegment(ctx, req); err != nil {
		t.Fatalf("node-a FetchSegment(rev=4): %v", err)
	}
	qBus.waitCount(t, 1, 2*time.Second)
	delayedSeekFromA := qBus.takeAll()[0]

	// Stale local ReleaseSessionIntent(rev=3) on node-a must be a complete no-op
	// (even though audio lane was never started) and must not publish anything to peers.
	nodeA.ReleaseSessionIntent(601, 3)
	if stA := nodeA.Stats(); stA.ActiveStreams != 1 || stA.UsedSlots != 1 {
		t.Fatalf("stale local ReleaseSessionIntent(rev=3) stopped rev=4 stream: %+v", stA)
	}
	if evs := qBus.takeAll(); len(evs) != 0 {
		t.Fatalf("stale ReleaseSessionIntent(rev=3) published %d events, want 0", len(evs))
	}

	// Stale peer StopAll(rev=3) from node-c must also be rejected for the whole
	// instance without poisoning the untouched audio lane.
	stalePeerStop, _ := json.Marshal(bus.SeekPreemptPayload{
		NodeID: "node-c", SessionID: 601, IntentRevision: 3, Op: bus.SeekPreemptOpStopAll, Seq: 1,
	})
	qBus.deliver(ctx, bus.Event{Topic: bus.TopicSeekPreempt, Payload: stalePeerStop})
	nodeA.mu.RLock()
	audioState := nodeA.intentStates[sessionLaneKey{sessionID: 601, lane: "audio"}]
	nodeA.mu.RUnlock()
	if audioState.stoppedRev != 0 {
		t.Fatalf("stale peer StopAll(rev=3) poisoned untouched audio lane: %+v", audioState)
	}

	// Valid StopAll at rev=4 arrives from node-b.
	nodeB.ReleaseSessionIntent(601, 4)
	qBus.waitCount(t, 1, 2*time.Second)
	stopEv := qBus.takeAll()[0]
	if pe := decodeSeekPreempt(t, stopEv); pe.Op != bus.SeekPreemptOpStopAll || pe.IntentRevision != 4 {
		t.Fatalf("unexpected stopEv: %+v", pe)
	}

	// Deliver StopAll(rev=4) to node-a -> must stop rev=4 stream immediately.
	qBus.deliver(ctx, stopEv)
	waitForCondition(t, 2*time.Second, "node-a drains on StopAll(rev=4)", func() bool {
		st := nodeA.Stats()
		return st.ActiveStreams == 0 && st.UsedSlots == 0
	})

	// Delayed seek at rev=4 from node-a arriving at node-b AFTER StopAll(rev=4)
	// must be ignored, and delayed local HTTP requests at rev=4 must fail with ErrPreempted.
	qBus.deliver(ctx, delayedSeekFromA)
	reqAfterStop := req
	reqAfterStop.SegmentIndex = 25
	if _, err := nodeA.FetchSegment(ctx, reqAfterStop); !errors.Is(err, ErrPreempted) {
		t.Fatalf("node-a FetchSegment(rev=4) after StopAll(rev=4) = %v, want ErrPreempted", err)
	}
	if _, err := nodeB.FetchSegment(ctx, reqAfterStop); !errors.Is(err, ErrPreempted) {
		t.Fatalf("node-b FetchSegment(rev=4) after StopAll(rev=4) = %v, want ErrPreempted", err)
	}
}

func TestG4_AmbiguousEqualIntentRevisionAcrossSendersPreservesValidConsumer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	qBus := newQueuedTestBus()
	defer qBus.Close()
	cache, _ := segcache.NewRingStore(16<<20, "")

	chunk0 := []byte("ambig-part0-")
	chunk1 := []byte("ambig-part1")
	gate := make(chan struct{})
	runnerA := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
			if err := emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart}, chunk0, false); err != nil {
				return err
			}
			select {
			case <-gate:
			case <-runCtx.Done():
				return runCtx.Err()
			}
			return emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, chunk1, true)
		},
	}

	// Short bounded idle lease (80ms) proves abandoned demand still expires cleanly.
	nodeA, err := NewScheduler(runnerA, cache, SchedulerConfig{
		MaxPoolSlots:      2,
		SeekDebounce:      -1,
		LookaheadSegments: 1,
		IdleTimeout:       80 * time.Millisecond,
		EventBus:          qBus,
		NodeID:            "node-a",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer func() { _ = nodeA.Close() }()

	reqA := SegmentRequest{
		SessionID: 701, IntentRevision: 2, AssetID: 9102, MediaRevision: 1,
		ProfileHash: "1080p", Track: "video", SegmentIndex: 20, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}

	got0 := make(chan struct{}, 1)
	doneA := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		var buf bytes.Buffer
		_, _, serr := nodeA.StreamSegment(ctx, reqA, func(c []byte) error {
			buf.Write(c)
			select {
			case got0 <- struct{}{}:
			default:
			}
			return nil
		})
		doneA <- struct {
			data []byte
			err  error
		}{buf.Bytes(), serr}
	}()
	<-got0

	// Another node (node-b) sends a Seek and a Detach at the EXACT SAME
	// IntentRevision=2, plus an unversioned (IntentRevision=0) Seek.
	// Causal order across unrelated senders at equal revision is ambiguous:
	// node-a MUST preserve its current valid consumer!
	for _, pe := range []bus.SeekPreemptPayload{
		{NodeID: "node-b", SessionID: 701, IntentRevision: 2, Op: bus.SeekPreemptOpSeek, Lane: "video", StreamKey: streamIdentityFor(reqA).String(), TargetSegment: 5, Seq: 1},
		{NodeID: "node-b", SessionID: 701, IntentRevision: 2, Op: bus.SeekPreemptOpDetach, Lane: "video", Seq: 2},
		{NodeID: "node-c", SessionID: 701, IntentRevision: 0, Op: bus.SeekPreemptOpSeek, Lane: "video", StreamKey: streamIdentityFor(reqA).String(), TargetSegment: 99, Seq: 1},
	} {
		raw, _ := json.Marshal(pe)
		qBus.deliver(ctx, bus.Event{Topic: bus.TopicSeekPreempt, Payload: raw})
	}

	if stA := nodeA.Stats(); stA.Preemptions != 0 || stA.ActiveStreams != 1 {
		t.Fatalf("ambiguous peer events disrupted valid rev=2 consumer on node-a: %+v", stA)
	}

	close(gate)
	res := <-doneA
	want := append(append([]byte(nil), chunk0...), chunk1...)
	if res.err != nil || !bytes.Equal(res.data, want) {
		t.Fatalf("consumer on node-a after ambiguous peer hints = (%q, %v), want %q", res.data, res.err, want)
	}

	// Same-sender advancing Seq within equal IntentRevision=2 IS ordered and accepted
	// once node-b owns intentRev=2 (verified on a fresh node-d).
	nodeD, err := NewScheduler(newSyntheticStreamRunner(100, 1*time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, IdleTimeout: 30 * time.Second, EventBus: qBus, NodeID: "node-d",
	})
	if err != nil {
		t.Fatalf("NewScheduler D: %v", err)
	}
	defer func() { _ = nodeD.Close() }()

	// node-d starts at rev=1, then receives rev=2 seq=1 from node-b (advances lastNodeID="node-b"),
	// then receives rev=2 seq=2 from node-b (same sender, higher Seq -> accepted).
	reqD := reqA
	reqD.SessionID = 702
	reqD.IntentRevision = 1
	if _, err := nodeD.FetchSegment(ctx, reqD); err != nil {
		t.Fatalf("node-d FetchSegment(rev=1): %v", err)
	}
	evB1, _ := json.Marshal(bus.SeekPreemptPayload{
		NodeID: "node-b", SessionID: 702, IntentRevision: 2, Op: bus.SeekPreemptOpSeek, Lane: "video",
		StreamKey: streamIdentityFor(reqD).String(), TargetSegment: 30, Seq: 1,
	})
	qBus.deliver(ctx, bus.Event{Topic: bus.TopicSeekPreempt, Payload: evB1})
	waitForCondition(t, 2*time.Second, "node-d retires rev=1 on rev=2 from node-b", func() bool {
		return nodeD.Stats().ActiveStreams == 0
	})
	// Duplicate Seq=1 from node-b is rejected; Seq=2 from node-b is accepted.
	nodeD.mu.Lock()
	acceptedDup := nodeD.acceptPeerIntentLocked(bus.SeekPreemptPayload{
		NodeID: "node-b", SessionID: 702, IntentRevision: 2, Op: bus.SeekPreemptOpSeek, Lane: "video", Seq: 1,
	}, bus.SeekPreemptOpSeek, "video", nil)
	acceptedNext := nodeD.acceptPeerIntentLocked(bus.SeekPreemptPayload{
		NodeID: "node-b", SessionID: 702, IntentRevision: 2, Op: bus.SeekPreemptOpSeek, Lane: "video", Seq: 2,
	}, bus.SeekPreemptOpSeek, "video", nil)
	nodeD.mu.Unlock()
	if acceptedDup {
		t.Fatal("duplicate same-sender Seq=1 at rev=2 was accepted")
	}
	if !acceptedNext {
		t.Fatal("advancing same-sender Seq=2 at rev=2 was rejected")
	}

	// Verify node-a's bounded lease expires idle stream cleanly without leaks.
	waitForCondition(t, 2*time.Second, "node-a bounded lease expiry", func() bool {
		st := nodeA.Stats()
		return st.ActiveStreams == 0 && st.UsedSlots == 0 && st.ActiveSessions == 0
	})
}

func TestG4_UnversionedPeerHintPreservesActiveForegroundConsumerAndAdminStopOverrides(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	qBus := newQueuedTestBus()
	defer qBus.Close()
	cache, _ := segcache.NewRingStore(16<<20, "")

	chunk0 := []byte("live-fg-p0-")
	chunk1 := []byte("live-fg-p1")
	gate := make(chan struct{})
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
			if err := emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart}, chunk0, false); err != nil {
				return err
			}
			select {
			case <-gate:
			case <-runCtx.Done():
				return runCtx.Err()
			}
			return emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, chunk1, true)
		},
	}

	nodeA, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, IdleTimeout: 30 * time.Second, EventBus: qBus, NodeID: "node-a",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer func() { _ = nodeA.Close() }()

	req := SegmentRequest{
		SessionID: 750, IntentRevision: 0, AssetID: 9103, MediaRevision: 1,
		ProfileHash: "1080p", Track: "video", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	got0 := make(chan struct{}, 1)
	done := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		var buf bytes.Buffer
		_, _, serr := nodeA.StreamSegment(ctx, req, func(c []byte) error {
			buf.Write(c)
			select {
			case got0 <- struct{}{}:
			default:
			}
			return nil
		})
		done <- struct {
			data []byte
			err  error
		}{buf.Bytes(), serr}
	}()
	<-got0

	// Unversioned seek from another node while foreground reader is live MUST NOT
	// kill the live reader.
	rawSeek, _ := json.Marshal(bus.SeekPreemptPayload{
		NodeID: "node-b", SessionID: 750, IntentRevision: 0, Op: bus.SeekPreemptOpSeek,
		Lane: "video", StreamKey: streamIdentityFor(req).String(), TargetSegment: 50, Seq: 1,
	})
	qBus.deliver(ctx, bus.Event{Topic: bus.TopicSeekPreempt, Payload: rawSeek})

	close(gate)
	res := <-done
	want := append(append([]byte(nil), chunk0...), chunk1...)
	if res.err != nil || !bytes.Equal(res.data, want) {
		t.Fatalf("live unversioned foreground consumer disrupted: (%q, %v), want %q", res.data, res.err, want)
	}

	// Unconditional admin ReleaseSession (StopAll, IntentRevision=0) from another
	// node MUST still stop a versioned stream immediately.
	reqV := req
	reqV.SessionID = 751
	reqV.IntentRevision = 5
	nodeB, err := NewScheduler(newSyntheticStreamRunner(100, 1*time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, IdleTimeout: 30 * time.Second, EventBus: qBus, NodeID: "node-b",
	})
	if err != nil {
		t.Fatalf("NewScheduler B: %v", err)
	}
	defer func() { _ = nodeB.Close() }()

	if _, err := nodeB.FetchSegment(ctx, reqV); err != nil {
		t.Fatalf("node-b FetchSegment(rev=5): %v", err)
	}
	_ = qBus.takeAll()

	nodeA.ReleaseSession(751)
	qBus.waitCount(t, 1, 2*time.Second)
	for _, ev := range qBus.takeAll() {
		qBus.deliver(ctx, ev)
	}
	waitForCondition(t, 2*time.Second, "admin unconditional ReleaseSession stops versioned stream", func() bool {
		st := nodeB.Stats()
		return st.ActiveStreams == 0 && st.UsedSlots == 0
	})
}

func TestG4_IntentOrderingSurvivesSessionStateRemovalAndGenRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	qBus := newQueuedTestBus()
	defer qBus.Close()
	cache, _ := segcache.NewRingStore(16<<20, "")

	// Short-batch mode finishes immediately and deletes s.sessions[lKey],
	// resetting node-local sess.gen to 0.
	nodeA, err := NewScheduler(newSyntheticStreamRunner(40, 1*time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 2,
		SeekDebounce:  -1,
		IdleTimeout:   -1,
		EventBus:      qBus,
		NodeID:        "node-a",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer func() { _ = nodeA.Close() }()

	req := SegmentRequest{
		SessionID: 801, IntentRevision: 3, AssetID: 9104, MediaRevision: 1,
		ProfileHash: "720p", Track: "video", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	if _, err := nodeA.FetchSegment(ctx, req); err != nil {
		t.Fatalf("FetchSegment(rev=3): %v", err)
	}
	// Wait for batch completion and sessionState removal (gen restart condition).
	waitForCondition(t, 2*time.Second, "sessionState removed after short batch", func() bool {
		st := nodeA.Stats()
		return st.ActiveSessions == 0 && st.ActiveStreams == 0 && st.UsedSlots == 0
	})

	// Even with s.sessions empty, stale rev=2 peer event and stale rev=2 local
	// FetchSegment MUST be rejected before mutating state.
	stalePeer, _ := json.Marshal(bus.SeekPreemptPayload{
		NodeID: "node-b", SessionID: 801, IntentRevision: 2, Op: bus.SeekPreemptOpSeek,
		Lane: "video", StreamKey: streamIdentityFor(req).String(), TargetSegment: 20, Seq: 100,
	})
	qBus.deliver(ctx, bus.Event{Topic: bus.TopicSeekPreempt, Payload: stalePeer})

	staleLocal := req
	staleLocal.IntentRevision = 2
	staleLocal.SegmentIndex = 20
	if _, err := nodeA.FetchSegment(ctx, staleLocal); !errors.Is(err, ErrPreempted) {
		t.Fatalf("stale local FetchSegment(rev=2) after sessionState removal = %v, want ErrPreempted", err)
	}
	if st := nodeA.Stats(); st.ActiveStreams != 0 || st.UsedSlots != 0 {
		t.Fatalf("stale request spawned stream after sessionState removal: %+v", st)
	}

	// Valid request at rev=3 MUST still succeed after sessionState recreation.
	validNext := req
	validNext.SegmentIndex = 10
	if _, err := nodeA.FetchSegment(ctx, validNext); err != nil {
		t.Fatalf("valid FetchSegment(rev=3, seg=10) after sessionState removal: %v", err)
	}
}

func TestG4_LaneScopedDetachAndSharedProducerProtectionAcrossNodes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sharedBus := bus.NewMemoryBus("cluster")
	defer sharedBus.Close()
	cache, _ := segcache.NewRingStore(16<<20, "")

	chunk0 := []byte("shared-audio-p0-")
	chunk1 := []byte("shared-audio-p1")
	audioGate := make(chan struct{})
	audioExited := make(chan struct{})
	var audioExtraEmits atomic.Int32

	runnerA := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
			if sessionLaneForTrack(req.Track) == "audio" {
				defer close(audioExited)
				if err := emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart}, chunk0, false); err != nil {
					return err
				}
				select {
				case <-audioGate:
				case <-runCtx.Done():
					return runCtx.Err()
				}
				if err := emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, chunk1, true); err != nil {
					return err
				}
				for seg := req.SegmentIndex + 1; seg <= req.SegmentIndex+3; seg++ {
					audioExtraEmits.Add(1)
					if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("extra"), true); err != nil {
						return err
					}
				}
				return nil
			}
			// Video lane parks at lookahead watermark until canceled.
			for seg := req.SegmentIndex; seg < req.SegmentIndex+20; seg++ {
				if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("v-%d", seg)), true); err != nil {
					return err
				}
			}
			return nil
		},
	}

	nodeA, err := NewScheduler(runnerA, cache, SchedulerConfig{
		MaxPoolSlots: 4, SeekDebounce: -1, LookaheadSegments: 2, IdleTimeout: 30 * time.Second, EventBus: sharedBus, NodeID: "node-a",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer func() { _ = nodeA.Close() }()

	nodeB, err := NewScheduler(newSyntheticStreamRunner(100, 1*time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots: 4, SeekDebounce: -1, LookaheadSegments: 2, IdleTimeout: 30 * time.Second, EventBus: sharedBus, NodeID: "node-b",
	})
	if err != nil {
		t.Fatalf("NewScheduler B: %v", err)
	}
	defer func() { _ = nodeB.Close() }()

	// Viewer A (session 901, rev=1) starts BOTH video and audio streams on node-a.
	videoA := SegmentRequest{
		SessionID: 901, IntentRevision: 1, AssetID: 9105, MediaRevision: 1,
		ProfileHash: "1080p", Track: "video", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	if _, err := nodeA.FetchSegment(ctx, videoA); err != nil {
		t.Fatalf("videoA FetchSegment: %v", err)
	}

	audioA := SegmentRequest{
		SessionID: 901, IntentRevision: 1, AssetID: 9105, MediaRevision: 1,
		ProfileHash: "audio-aac", Track: "audio-1", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeAudioCMAF,
	}
	audioB := audioA
	audioB.SessionID = 902

	aGot0 := make(chan struct{}, 1)
	aDone := make(chan error, 1)
	go func() {
		_, _, serr := nodeA.StreamSegment(ctx, audioA, func([]byte) error {
			select {
			case aGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		aDone <- serr
	}()
	<-aGot0

	// Viewer B (session 902) coalesces onto Viewer A's in-flight audio producer.
	bGot0 := make(chan struct{}, 1)
	bDone := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		var buf bytes.Buffer
		_, _, serr := nodeA.StreamSegment(ctx, audioB, func(c []byte) error {
			buf.Write(c)
			select {
			case bGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		bDone <- struct {
			data []byte
			err  error
		}{buf.Bytes(), serr}
	}()
	<-bGot0

	// Viewer A detaches ONLY the audio lane at rev=2 on node-b (e.g. audio track switch).
	nodeB.DetachSessionLane(901, "audio-1", 2)

	// Viewer A's audio reader on node-a must exit promptly with ErrPreempted,
	// while Viewer B's shared audio producer finishes seg 0 and trims lookahead,
	// AND Viewer A's video lane remains completely untouched!
	select {
	case errA := <-aDone:
		if !errors.Is(errA, ErrPreempted) {
			t.Fatalf("viewer A audio err = %v, want ErrPreempted", errA)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for viewer A audio detach on node-a")
	}

	close(audioGate)
	resB := <-bDone
	want := append(append([]byte(nil), chunk0...), chunk1...)
	if resB.err != nil || !bytes.Equal(resB.data, want) {
		t.Fatalf("viewer B shared audio after peer lane detach = (%q, %v), want %q", resB.data, resB.err, want)
	}
	<-audioExited
	if extra := audioExtraEmits.Load(); extra != 0 {
		t.Fatalf("detached shared audio producer emitted %d unneeded lookahead segments", extra)
	}

	// Video lane for session 901 MUST still be alive on node-a (1 active stream, 1 slot).
	waitForCondition(t, 2*time.Second, "only audio lane drained, video lane preserved", func() bool {
		st := nodeA.Stats()
		return st.ActiveStreams == 1 && st.UsedSlots == 1
	})

	// Now ReleaseSessionIntent(901, 2) stops the remaining video lane cleanly.
	nodeB.ReleaseSessionIntent(901, 2)
	waitForCondition(t, 2*time.Second, "video lane drained on ReleaseSessionIntent(rev=2)", func() bool {
		st := nodeA.Stats()
		return st.ActiveStreams == 0 && st.UsedSlots == 0 && st.ActiveSessions == 0
	})
}

func TestG4_CachedJumpIntentAdvancementRetiresPeerAndRejectsStaleCachedObservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sharedBus := bus.NewMemoryBus("cluster")
	defer sharedBus.Close()
	cache, _ := segcache.NewRingStore(16<<20, "")

	nodeA, err := NewScheduler(newSyntheticStreamRunner(100, 1*time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, LookaheadSegments: 3, IdleTimeout: 30 * time.Second, EventBus: sharedBus, NodeID: "node-a",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer func() { _ = nodeA.Close() }()

	nodeB, err := NewScheduler(newSyntheticStreamRunner(100, 1*time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, LookaheadSegments: 3, IdleTimeout: 30 * time.Second, EventBus: sharedBus, NodeID: "node-b",
	})
	if err != nil {
		t.Fatalf("NewScheduler B: %v", err)
	}
	defer func() { _ = nodeB.Close() }()

	// Session 950 starts at seg 0 (rev=1) on node-a.
	reqA := SegmentRequest{
		SessionID: 950, IntentRevision: 1, AssetID: 9106, MediaRevision: 1,
		ProfileHash: "1080p", Track: "video", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	if _, err := nodeA.FetchSegment(ctx, reqA); err != nil {
		t.Fatalf("node-a FetchSegment(rev=1, seg=0): %v", err)
	}
	if st := nodeA.Stats(); st.ActiveStreams != 1 || st.UsedSlots != 1 {
		t.Fatalf("expected 1 active stream on node-a, got %+v", st)
	}

	// Session 950 jumps to already-cached seg 50 (rev=2) on node-b via ObserveCachedSegment.
	// Even though node-b has no local stream to retire, the IntentRevision bump MUST
	// broadcast Detach(rev=2) so node-a retires its obsolete rev=1 stream immediately.
	jumpReq := reqA
	jumpReq.IntentRevision = 2
	jumpReq.SegmentIndex = 50
	nodeB.ObserveCachedSegment(jumpReq)

	waitForCondition(t, 2*time.Second, "node-a retires rev=1 stream after peer cached jump rev=2", func() bool {
		st := nodeA.Stats()
		return st.ActiveStreams == 0 && st.UsedSlots == 0 && st.Preemptions == 1
	})

	// Now start a rev=2 stream on node-b at seg 60.
	reqB := reqA
	reqB.IntentRevision = 2
	reqB.SegmentIndex = 60
	if _, err := nodeB.FetchSegment(ctx, reqB); err != nil {
		t.Fatalf("node-b FetchSegment(rev=2, seg=60): %v", err)
	}

	// A stale ObserveCachedSegment(rev=1, seg=0) on node-b MUST be rejected
	// before mutating state and MUST NOT retire node-b's rev=2 stream.
	nodeB.ObserveCachedSegment(reqA)
	if st := nodeB.Stats(); st.ActiveStreams != 1 || st.UsedSlots != 1 || st.Preemptions != 0 {
		t.Fatalf("stale ObserveCachedSegment(rev=1) disturbed node-b rev=2 stream: %+v", st)
	}
}

func TestG4_IntentStateMapRemainsBoundedAndPreservesActiveSessions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, _ := segcache.NewRingStore(16<<20, "")
	sched, err := NewScheduler(newSyntheticStreamRunner(20, 1*time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, IdleTimeout: 30 * time.Second, NodeID: "node-bound",
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	// Keep session 1 actively streaming at rev=5.
	activeReq := SegmentRequest{
		SessionID: 1, IntentRevision: 5, AssetID: 9107, MediaRevision: 1,
		ProfileHash: "720p", Track: "video", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	if _, err := sched.FetchSegment(ctx, activeReq); err != nil {
		t.Fatalf("FetchSegment(active): %v", err)
	}

	// Fill intentStates beyond maxIntentStateEntries with inactive historical sessions.
	sched.mu.Lock()
	for i := int64(2); i <= int64(maxIntentStateEntries+64); i++ {
		sched.setIntentStateLocked(sessionLaneKey{sessionID: i, lane: "video"}, laneIntentState{
			intentRev:  1,
			lastNodeID: "node-other",
		})
	}
	gotLen := len(sched.intentStates)
	activeState, activeKept := sched.intentStates[sessionLaneKey{sessionID: 1, lane: "video"}]
	sched.mu.Unlock()

	if gotLen > maxIntentStateEntries {
		t.Fatalf("intentStates len = %d, exceeds bound %d", gotLen, maxIntentStateEntries)
	}
	if !activeKept || activeState.intentRev != 5 {
		t.Fatalf("active session intent state was evicted: kept=%v state=%+v", activeKept, activeState)
	}
}
