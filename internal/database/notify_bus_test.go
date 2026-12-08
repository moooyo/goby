package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/moooyo/goby/internal/cachebus"
)

type fakeNotifyExecer struct {
	mu          sync.Mutex
	calls       []fakeNotifyExecCall
	err         error
	hasDeadline bool
}

type fakeNotifyExecCall struct {
	sql     string
	channel string
	payload string
}

func (f *fakeNotifyExecer) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, f.hasDeadline = ctx.Deadline()
	call := fakeNotifyExecCall{sql: sql}
	if len(arguments) >= 2 {
		call.channel, _ = arguments[0].(string)
		call.payload, _ = arguments[1].(string)
	}
	f.calls = append(f.calls, call)
	return pgconn.CommandTag{}, f.err
}

type fakeNotifyEvent struct {
	payload string
	err     error
}

type fakeNotifyConn struct {
	events    chan fakeNotifyEvent
	listenErr error
	listened  []string
	closed    atomic.Bool
	mu        sync.Mutex
}

func newFakeNotifyConn(buf int) *fakeNotifyConn {
	return &fakeNotifyConn{events: make(chan fakeNotifyEvent, buf)}
}

func (c *fakeNotifyConn) Listen(_ context.Context, channel string) error {
	c.mu.Lock()
	c.listened = append(c.listened, channel)
	c.mu.Unlock()
	return c.listenErr
}

func (c *fakeNotifyConn) WaitForNotification(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case ev, ok := <-c.events:
		if !ok {
			return "", errors.New("connection closed")
		}
		if ev.err != nil {
			return "", ev.err
		}
		return ev.payload, nil
	}
}

func (c *fakeNotifyConn) Close(_ context.Context) error {
	c.closed.Store(true)
	return nil
}

func TestInvalidationMessageMarshalBoundedAndUnmarshal(t *testing.T) {
	allKinds := []InvalidationKind{
		InvalidationKindCatalogEpoch,
		InvalidationKindUserData,
		InvalidationKindSettings,
		InvalidationKindPolicyChange,
		InvalidationKindItemDeleted,
		InvalidationKindFullResync,
	}

	for _, kind := range allKinds {
		t.Run("roundtrip_"+string(kind), func(t *testing.T) {
			in := InvalidationMessage{
				Origin:        "node-control-1",
				Kind:          kind,
				Epoch:         42,
				UserID:        "user-1",
				ItemIDs:       []string{"item-1", "item-2"},
				EmittedUnixMs: 1700000000123,
			}
			payload, err := in.MarshalBounded()
			if err != nil {
				t.Fatalf("MarshalBounded(%s): %v", kind, err)
			}
			if len(payload) > MaxNotifyPayloadBytes {
				t.Fatalf("payload len %d exceeds MaxNotifyPayloadBytes %d", len(payload), MaxNotifyPayloadBytes)
			}
			got, err := UnmarshalInvalidationMessage(payload)
			if err != nil {
				t.Fatalf("UnmarshalInvalidationMessage(%s): %v", kind, err)
			}
			if got.Version != NotifyProtocolVersion || got.Origin != in.Origin || got.Kind != in.Kind ||
				got.Epoch != in.Epoch || got.UserID != in.UserID || got.EmittedUnixMs != in.EmittedUnixMs ||
				len(got.ItemIDs) != 2 || got.ItemIDs[0] != "item-1" || got.ItemIDs[1] != "item-2" {
				t.Fatalf("round-trip mismatch: got %+v, want %+v", got, in)
			}
		})
	}

	t.Run("oversized_item_ids_collapses_to_full_resync", func(t *testing.T) {
		ids := make([]string, 400)
		for i := range ids {
			ids[i] = fmt.Sprintf("item-%04d-abcdef0123456789", i)
		}
		in := InvalidationMessage{
			Origin:        "control-1",
			Kind:          InvalidationKindItemDeleted,
			Epoch:         99,
			UserID:        "user-7",
			ItemIDs:       ids,
			EmittedUnixMs: 1700000000999,
		}
		payload, err := in.MarshalBounded()
		if err != nil {
			t.Fatalf("MarshalBounded(oversized items): %v", err)
		}
		if len(payload) > MaxNotifyPayloadBytes {
			t.Fatalf("collapsed payload len = %d, want <= %d", len(payload), MaxNotifyPayloadBytes)
		}
		got, err := UnmarshalInvalidationMessage(payload)
		if err != nil {
			t.Fatalf("UnmarshalInvalidationMessage(collapsed): %v", err)
		}
		if got.Kind != InvalidationKindFullResync {
			t.Fatalf("collapsed Kind = %q, want %q", got.Kind, InvalidationKindFullResync)
		}
		if len(got.ItemIDs) != 0 {
			t.Fatalf("collapsed ItemIDs = %v, want empty", got.ItemIDs)
		}
		if got.Origin != "control-1" || got.Epoch != 99 || got.UserID != "user-7" || got.EmittedUnixMs != 1700000000999 {
			t.Fatalf("collapsed metadata lost: %+v", got)
		}
	})

	t.Run("uncollapsible_oversized_rejected", func(t *testing.T) {
		in := InvalidationMessage{
			Origin: strings.Repeat("x", MaxNotifyPayloadBytes),
			Kind:   InvalidationKindCatalogEpoch,
		}
		if _, err := in.MarshalBounded(); !errors.Is(err, ErrNotifyPayloadTooLarge) {
			t.Fatalf("MarshalBounded(huge origin) err = %v, want ErrNotifyPayloadTooLarge", err)
		}
	})

	t.Run("invalid_messages_rejected", func(t *testing.T) {
		for _, bad := range []InvalidationMessage{
			{Version: 2, Kind: InvalidationKindCatalogEpoch},
			{Version: 1, Kind: InvalidationKind("bogus")},
			{Version: 1, Kind: ""},
			{Version: 1, Kind: InvalidationKindUserData, Origin: "bad\x00origin"},
			{Version: 1, Kind: InvalidationKindItemDeleted, ItemIDs: []string{"ok", "bad\x00id"}},
		} {
			if _, err := bad.MarshalBounded(); !errors.Is(err, ErrInvalidNotifyMessage) {
				t.Fatalf("MarshalBounded(%+v) err = %v, want ErrInvalidNotifyMessage", bad, err)
			}
		}

		for _, raw := range []string{
			"",
			"{",
			`{"version":1,"kind":"catalog_epoch"}{"extra":1}`,
			`{"version":2,"kind":"catalog_epoch"}`,
			`{"version":1,"kind":"not_a_kind"}`,
			"{\"version\":1,\"kind\":\"catalog_epoch\",\"origin\":\"a\x00b\"}",
		} {
			if _, err := UnmarshalInvalidationMessage(raw); !errors.Is(err, ErrInvalidNotifyMessage) {
				t.Fatalf("UnmarshalInvalidationMessage(%q) err = %v, want ErrInvalidNotifyMessage", raw, err)
			}
		}

		oversized := `{"version":1,"kind":"catalog_epoch","origin":"` + strings.Repeat("a", MaxNotifyPayloadBytes) + `"}`
		if _, err := UnmarshalInvalidationMessage(oversized); !errors.Is(err, ErrNotifyPayloadTooLarge) {
			t.Fatalf("UnmarshalInvalidationMessage(oversized) err = %v, want ErrNotifyPayloadTooLarge", err)
		}
	})
}

func TestNotifyPublisherPublish(t *testing.T) {
	if err := (*NotifyPublisher)(nil).Publish(context.Background(), InvalidationMessage{Kind: InvalidationKindCatalogEpoch}); !errors.Is(err, ErrNotifyUnavailable) {
		t.Fatalf("nil publisher err = %v, want ErrNotifyUnavailable", err)
	}
	if err := NewNotifyPublisher(nil, "origin-1").Publish(context.Background(), InvalidationMessage{Kind: InvalidationKindCatalogEpoch}); !errors.Is(err, ErrNotifyUnavailable) {
		t.Fatalf("nil pool publisher err = %v, want ErrNotifyUnavailable", err)
	}

	exec := &fakeNotifyExecer{}
	fixedNow := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	pub := newNotifyPublisherWithExecer(exec, NotifyChannel, "control-node-a", 2*time.Second)
	pub.now = func() time.Time { return fixedNow }

	err := pub.Publish(context.Background(), InvalidationMessage{
		Kind:  InvalidationKindCatalogEpoch,
		Epoch: 7,
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}

	if !exec.hasDeadline {
		t.Fatal("Publish did not apply a bounded timeout context")
	}
	if len(exec.calls) != 1 {
		t.Fatalf("exec calls = %d, want 1", len(exec.calls))
	}
	call := exec.calls[0]
	if call.sql != "SELECT pg_notify($1, $2)" {
		t.Fatalf("sql = %q, want SELECT pg_notify($1, $2)", call.sql)
	}
	if call.channel != NotifyChannel {
		t.Fatalf("channel = %q, want %q", call.channel, NotifyChannel)
	}
	got, err := UnmarshalInvalidationMessage(call.payload)
	if err != nil {
		t.Fatalf("Unmarshal published payload: %v", err)
	}
	if got.Version != NotifyProtocolVersion || got.Origin != "control-node-a" ||
		got.Kind != InvalidationKindCatalogEpoch || got.Epoch != 7 ||
		got.EmittedUnixMs != fixedNow.UnixMilli() {
		t.Fatalf("published message mismatch: %+v", got)
	}
}

func TestNotifySubscriberSelfEchoSuppressionAndMalformedResilience(t *testing.T) {
	conn := newFakeNotifyConn(16)
	dialed := make(chan struct{}, 1)

	var (
		mu       sync.Mutex
		received []InvalidationMessage
		errCount atomic.Int64
	)
	deliveredCh := make(chan InvalidationMessage, 8)

	sub, err := newNotifySubscriberWithDialer(
		func(_ context.Context) (notifyListenConn, error) {
			select {
			case dialed <- struct{}{}:
			default:
			}
			return conn, nil
		},
		"replica-self",
		func(msg InvalidationMessage) {
			mu.Lock()
			received = append(received, msg)
			mu.Unlock()
			deliveredCh <- msg
		},
		WithNotifyBackoff(5*time.Millisecond, 20*time.Millisecond),
		WithNotifyErrorHandler(func(_ error) { errCount.Add(1) }),
	)
	if err != nil {
		t.Fatalf("newNotifySubscriberWithDialer: %v", err)
	}

	sub.Start(context.Background())
	defer func() { _ = sub.Close() }()

	select {
	case <-dialed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial dial")
	}

	selfPayload, _ := (InvalidationMessage{
		Origin: "replica-self",
		Kind:   InvalidationKindCatalogEpoch,
		Epoch:  1,
	}).MarshalBounded()
	remotePayload, _ := (InvalidationMessage{
		Origin:  "control-primary",
		Kind:    InvalidationKindItemDeleted,
		ItemIDs: []string{"item-42"},
	}).MarshalBounded()

	conn.events <- fakeNotifyEvent{payload: selfPayload}
	conn.events <- fakeNotifyEvent{payload: "{malformed-json"}
	conn.events <- fakeNotifyEvent{payload: `{"version":99,"kind":"catalog_epoch"}`}
	conn.events <- fakeNotifyEvent{payload: remotePayload}

	select {
	case got := <-deliveredCh:
		if got.Origin != "control-primary" || got.Kind != InvalidationKindItemDeleted || len(got.ItemIDs) != 1 || got.ItemIDs[0] != "item-42" {
			t.Fatalf("unexpected delivered message: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for remote notification")
	}

	if err := sub.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !conn.closed.Load() {
		t.Fatal("active listen connection was not closed on subscriber shutdown")
	}

	stats := sub.Stats()
	if stats.Delivered != 1 {
		t.Fatalf("Delivered = %d, want 1", stats.Delivered)
	}
	if stats.SuppressedSelfEcho != 1 {
		t.Fatalf("SuppressedSelfEcho = %d, want 1", stats.SuppressedSelfEcho)
	}
	if stats.MalformedPayloads != 2 {
		t.Fatalf("MalformedPayloads = %d, want 2", stats.MalformedPayloads)
	}
	if stats.Reconnects != 0 || stats.ResyncsTriggered != 0 {
		t.Fatalf("unexpected reconnects/resyncs: %+v", stats)
	}
	if errCount.Load() != 2 {
		t.Fatalf("onError count = %d, want 2", errCount.Load())
	}
}

func TestNotifySubscriberReconnectTriggersSyntheticFullResync(t *testing.T) {
	conn1 := newFakeNotifyConn(8)
	conn2 := newFakeNotifyConn(8)
	connFailListen := newFakeNotifyConn(1)
	connFailListen.listenErr = errors.New("listen syntax denied")

	var dialAttempt atomic.Int32
	deliveredCh := make(chan InvalidationMessage, 16)

	sub, err := newNotifySubscriberWithDialer(
		func(_ context.Context) (notifyListenConn, error) {
			attempt := dialAttempt.Add(1)
			switch attempt {
			case 1:
				return conn1, nil
			case 2:
				return nil, errors.New("transient dial failure")
			case 3:
				return connFailListen, nil
			default:
				return conn2, nil
			}
		},
		"replica-1",
		func(msg InvalidationMessage) {
			deliveredCh <- msg
		},
		WithNotifyBackoff(5*time.Millisecond, 15*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("newNotifySubscriberWithDialer: %v", err)
	}

	sub.Start(context.Background())
	defer func() { _ = sub.Close() }()

	beforePayload, _ := (InvalidationMessage{
		Origin: "control-1",
		Kind:   InvalidationKindSettings,
		Epoch:  10,
	}).MarshalBounded()
	afterPayload, _ := (InvalidationMessage{
		Origin: "control-1",
		Kind:   InvalidationKindUserData,
		UserID: "u-9",
	}).MarshalBounded()

	conn1.events <- fakeNotifyEvent{payload: beforePayload}
	conn1.events <- fakeNotifyEvent{err: errors.New("tcp reset by peer")}
	conn2.events <- fakeNotifyEvent{payload: afterPayload}

	var sequence []InvalidationMessage
	deadline := time.After(3 * time.Second)
	for len(sequence) < 3 {
		select {
		case msg := <-deliveredCh:
			sequence = append(sequence, msg)
		case <-deadline:
			t.Fatalf("timed out waiting for 3 events; got %d: %+v", len(sequence), sequence)
		}
	}

	if sequence[0].Kind != InvalidationKindSettings {
		t.Fatalf("event[0] = %+v, want settings", sequence[0])
	}
	if sequence[1].Kind != InvalidationKindFullResync {
		t.Fatalf("event[1] = %+v, want synthetic full_resync immediately on reconnect", sequence[1])
	}
	if sequence[2].Kind != InvalidationKindUserData || sequence[2].UserID != "u-9" {
		t.Fatalf("event[2] = %+v, want post-reconnect user_data for u-9", sequence[2])
	}

	if err := sub.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if !conn1.closed.Load() {
		t.Fatal("conn1 was not closed after disconnect")
	}
	if !connFailListen.closed.Load() {
		t.Fatal("connFailListen was not closed after LISTEN failure")
	}
	if !conn2.closed.Load() {
		t.Fatal("conn2 was not closed on Close()")
	}

	stats := sub.Stats()
	if stats.Reconnects != 1 {
		t.Fatalf("Reconnects = %d, want 1", stats.Reconnects)
	}
	if stats.ResyncsTriggered != 1 {
		t.Fatalf("ResyncsTriggered = %d, want 1", stats.ResyncsTriggered)
	}
	if stats.DialErrors != 2 {
		t.Fatalf("DialErrors = %d, want 2 (dial failure + listen failure)", stats.DialErrors)
	}
}

func TestNotifySubscriberInitialDialFailureResyncsOnFirstConnect(t *testing.T) {
	conn := newFakeNotifyConn(4)
	var attempts atomic.Int32
	deliveredCh := make(chan InvalidationMessage, 4)

	sub, err := newNotifySubscriberWithDialer(
		func(_ context.Context) (notifyListenConn, error) {
			if attempts.Add(1) == 1 {
				return nil, errors.New("db warming up")
			}
			return conn, nil
		},
		"replica-2",
		func(msg InvalidationMessage) {
			deliveredCh <- msg
		},
		WithNotifyBackoff(5*time.Millisecond, 10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("newNotifySubscriberWithDialer: %v", err)
	}

	sub.Start(context.Background())
	defer func() { _ = sub.Close() }()

	select {
	case msg := <-deliveredCh:
		if msg.Kind != InvalidationKindFullResync {
			t.Fatalf("got %+v, want synthetic full_resync after initial dial failure", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for synthetic full_resync after initial dial failure")
	}
}

func TestNotifySubscriberLifecycleSafetyAndRaceFreeClose(t *testing.T) {
	t.Run("constructor_validation", func(t *testing.T) {
		if _, err := NewNotifySubscriber(nil, "o", func(InvalidationMessage) {}); !errors.Is(err, ErrNotifyUnavailable) {
			t.Fatalf("nil pool err = %v, want ErrNotifyUnavailable", err)
		}
		if _, err := newNotifySubscriberWithDialer(func(context.Context) (notifyListenConn, error) {
			return newFakeNotifyConn(1), nil
		}, "o", nil); !errors.Is(err, ErrNotifyHandlerRequired) {
			t.Fatalf("nil handler err = %v, want ErrNotifyHandlerRequired", err)
		}
		if _, err := newNotifySubscriberWithDialer(func(context.Context) (notifyListenConn, error) {
			return newFakeNotifyConn(1), nil
		}, "o", func(InvalidationMessage) {}, WithNotifyChannel("bad;DROP TABLE")); !errors.Is(err, ErrInvalidNotifyChannel) {
			t.Fatalf("bad channel err = %v, want ErrInvalidNotifyChannel", err)
		}
	})

	t.Run("close_before_start", func(t *testing.T) {
		var dials atomic.Int32
		sub, err := newNotifySubscriberWithDialer(
			func(context.Context) (notifyListenConn, error) {
				dials.Add(1)
				return newFakeNotifyConn(1), nil
			},
			"o",
			func(InvalidationMessage) {},
		)
		if err != nil {
			t.Fatalf("newNotifySubscriberWithDialer: %v", err)
		}
		if err := sub.Close(); err != nil {
			t.Fatalf("Close before Start: %v", err)
		}
		sub.Start(context.Background())
		<-sub.Done()
		if dials.Load() != 0 {
			t.Fatalf("dials = %d, want 0 after Close before Start", dials.Load())
		}
	})

	t.Run("concurrent_close_and_context_cancel", func(t *testing.T) {
		conn := newFakeNotifyConn(1)
		sub, err := newNotifySubscriberWithDialer(
			func(context.Context) (notifyListenConn, error) {
				return conn, nil
			},
			"o",
			func(InvalidationMessage) {},
		)
		if err != nil {
			t.Fatalf("newNotifySubscriberWithDialer: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		sub.Start(ctx)
		sub.Start(ctx) // Idempotent duplicate Start.

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = sub.Close()
			}()
		}
		cancel()
		wg.Wait()
		<-sub.Done()
	})
}

func TestDispatchToVersionBusAndFencePreservation(t *testing.T) {
	// Nil bus must be a safe no-op.
	DispatchToVersionBus(InvalidationMessage{Kind: InvalidationKindFullResync}, nil)

	bus := cachebus.NewVersionBus()

	// 1. item_deleted with specific ItemIDs advances only those stripes.
	vItem1Before, _ := bus.ItemVersion("item-1")
	vItem2Before, _ := bus.ItemVersion("item-2")
	DispatchToVersionBus(InvalidationMessage{
		Kind:    InvalidationKindItemDeleted,
		ItemIDs: []string{"item-1"},
	}, bus)
	vItem1After, stable1 := bus.ItemVersion("item-1")
	vItem2After, stable2 := bus.ItemVersion("item-2")
	if vItem1After <= vItem1Before || !stable1 {
		t.Fatalf("item-1 version did not advance cleanly: before=%d after=%d stable=%v", vItem1Before, vItem1After, stable1)
	}
	if vItem2After != vItem2Before || !stable2 {
		t.Fatalf("unrelated item-2 should not change on targeted item_deleted: before=%d after=%d", vItem2Before, vItem2After)
	}

	// 2. Concurrent local write fence is never released prematurely by remote invalidation.
	bus.BeginItemWrite("item-fence")
	DispatchToVersionBus(InvalidationMessage{
		Kind:    InvalidationKindItemDeleted,
		ItemIDs: []string{"item-fence"},
	}, bus)
	if _, stable := bus.ItemVersion("item-fence"); stable {
		t.Fatal("DispatchToVersionBus prematurely cleared an active local write fence")
	}
	bus.AbortItemWrite("item-fence")
	if _, stable := bus.ItemVersion("item-fence"); !stable {
		t.Fatal("item-fence should become stable once local writer releases fence")
	}

	// 3. user_data with UserID advances only that user stripe.
	vUser1Before, _ := bus.UserVersion("user-1")
	vUser2Before, _ := bus.UserVersion("user-2")
	DispatchToVersionBus(InvalidationMessage{
		Kind:   InvalidationKindUserData,
		UserID: "user-1",
	}, bus)
	vUser1After, _ := bus.UserVersion("user-1")
	vUser2After, _ := bus.UserVersion("user-2")
	if vUser1After <= vUser1Before {
		t.Fatalf("user-1 version did not advance: before=%d after=%d", vUser1Before, vUser1After)
	}
	if vUser2After != vUser2Before {
		t.Fatalf("unrelated user-2 version changed: before=%d after=%d", vUser2Before, vUser2After)
	}

	// 4. policy_change advances user AND session versions via GlobalAuth.
	vSessBefore, _ := bus.SessionVersion("sess-1")
	vAuthBefore, _ := bus.GlobalAuthVersion()
	DispatchToVersionBus(InvalidationMessage{
		Kind:   InvalidationKindPolicyChange,
		UserID: "user-1",
	}, bus)
	if vSessAfter, _ := bus.SessionVersion("sess-1"); vSessAfter <= vSessBefore {
		t.Fatalf("session version did not advance on policy_change: before=%d after=%d", vSessBefore, vSessAfter)
	}
	if vAuthAfter, _ := bus.GlobalAuthVersion(); vAuthAfter <= vAuthBefore {
		t.Fatalf("global auth version did not advance on policy_change: before=%d after=%d", vAuthBefore, vAuthAfter)
	}

	// 5. catalog_epoch advances GlobalCatalog, Library, and Item versions.
	vLibBefore, _ := bus.LibraryVersion("lib-1")
	vCatBefore, _ := bus.GlobalCatalogVersion()
	DispatchToVersionBus(InvalidationMessage{Kind: InvalidationKindCatalogEpoch, Epoch: 5}, bus)
	if vLibAfter, _ := bus.LibraryVersion("lib-1"); vLibAfter <= vLibBefore {
		t.Fatalf("library version did not advance on catalog_epoch")
	}
	if vCatAfter, _ := bus.GlobalCatalogVersion(); vCatAfter <= vCatBefore {
		t.Fatalf("global catalog version did not advance on catalog_epoch")
	}

	// 6. settings advances both GlobalCatalog and GlobalAuth.
	vCatBefore, _ = bus.GlobalCatalogVersion()
	vAuthBefore, _ = bus.GlobalAuthVersion()
	DispatchToVersionBus(InvalidationMessage{Kind: InvalidationKindSettings}, bus)
	if vCatAfter, _ := bus.GlobalCatalogVersion(); vCatAfter <= vCatBefore {
		t.Fatalf("global catalog version did not advance on settings")
	}
	if vAuthAfter, _ := bus.GlobalAuthVersion(); vAuthAfter <= vAuthBefore {
		t.Fatalf("global auth version did not advance on settings")
	}

	// 7. full_resync resets all global and striped versions.
	vCatBefore, _ = bus.GlobalCatalogVersion()
	vAuthBefore, _ = bus.GlobalAuthVersion()
	vItemBefore, _ := bus.ItemVersion("any-item")
	vSessBefore, _ = bus.SessionVersion("any-sess")
	DispatchToVersionBus(InvalidationMessage{Kind: InvalidationKindFullResync}, bus)
	if v, _ := bus.GlobalCatalogVersion(); v <= vCatBefore {
		t.Fatalf("GlobalCatalogVersion did not advance on full_resync")
	}
	if v, _ := bus.GlobalAuthVersion(); v <= vAuthBefore {
		t.Fatalf("GlobalAuthVersion did not advance on full_resync")
	}
	if v, _ := bus.ItemVersion("any-item"); v <= vItemBefore {
		t.Fatalf("ItemVersion did not advance on full_resync")
	}
	if v, _ := bus.SessionVersion("any-sess"); v <= vSessBefore {
		t.Fatalf("SessionVersion did not advance on full_resync")
	}
}
