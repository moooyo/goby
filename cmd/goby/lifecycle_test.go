package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestLifecycleGroupPartialStartRollbackAndLIFOClose(t *testing.T) {
	var events []string
	var g lifecycleGroup

	g.PrependCloser("pools", func(context.Context) error {
		events = append(events, "close:pools")
		return nil
	})
	g.Add("a",
		func(context.Context) error { events = append(events, "start:a"); return nil },
		func(context.Context) error { events = append(events, "close:a"); return nil },
	)
	g.Add("b",
		func(context.Context) error { events = append(events, "start:b"); return nil },
		func(context.Context) error { events = append(events, "close:b"); return nil },
	)
	g.Add("c",
		func(context.Context) error { events = append(events, "start:c"); return errors.New("boom") },
		func(context.Context) error { events = append(events, "close:c"); return nil },
	)

	if err := g.Start(context.Background()); err == nil {
		t.Fatal("expected Start error from hook c")
	}
	wantRollback := []string{"start:a", "start:b", "start:c", "close:b", "close:a"}
	if !reflect.DeepEqual(events, wantRollback) {
		t.Fatalf("partial-start events = %v, want %v", events, wantRollback)
	}
	if g.isStarted() {
		t.Fatal("group must remain unstarted after partial Start rollback")
	}

	// Full Close runs every closer in strict LIFO order (including PrependCloser last) and is idempotent.
	events = nil
	if err := g.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wantClose := []string{"close:c", "close:b", "close:a", "close:pools"}
	if !reflect.DeepEqual(events, wantClose) {
		t.Fatalf("Close events = %v, want %v", events, wantClose)
	}
	events = nil
	if err := g.Close(context.Background()); err != nil || len(events) != 0 {
		t.Fatalf("second Close should be no-op: err=%v events=%v", err, events)
	}
}

func TestPressureRegistry(t *testing.T) {
	var pr pressureRegistry
	if pr.active() {
		t.Fatal("empty pressureRegistry must be inactive")
	}
	busy := false
	pr.add(func() bool { return busy })
	if pr.active() {
		t.Fatal("expected inactive when predicate returns false")
	}
	busy = true
	if !pr.active() {
		t.Fatal("expected active when predicate returns true")
	}
}

func TestNodeClosesEdgeStreamsBeforeHTTPListener(t *testing.T) {
	node, err := NewNode(Config{
		NodeID:       "lifecycle-order-test",
		ListenAddr:   "127.0.0.1:0",
		TicketSecret: strings.Repeat("s", 32),
	}, Dependencies{})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	httpIdx, streamsIdx := -1, -1
	node.lifecycle.mu.Lock()
	for i, h := range node.lifecycle.hooks {
		switch h.name {
		case "http_listener":
			httpIdx = i
		case "edge_streams":
			streamsIdx = i
		}
	}
	node.lifecycle.mu.Unlock()

	if httpIdx < 0 || streamsIdx < 0 {
		t.Fatalf("missing hooks: http_listener=%d edge_streams=%d", httpIdx, streamsIdx)
	}
	// LIFO Close runs higher indices first: edge_streams must close SSE/WS before
	// http_listener calls http.Server.Shutdown.
	if streamsIdx <= httpIdx {
		t.Fatalf("edge_streams (idx=%d) must be registered after http_listener (idx=%d) for LIFO shutdown", streamsIdx, httpIdx)
	}
}

func TestNodeBuilderWorkerHookStopsOnPartialStartRollback(t *testing.T) {
	b := &nodeBuilder{lc: &lifecycleGroup{}}
	stopped := 0
	b.addWorkerHook("bg_worker", func(context.Context) {}, func() { stopped++ })
	b.lc.Add("failing_listener", func(context.Context) error { return errors.New("addr in use") }, nil)

	if err := b.lc.Start(context.Background()); err == nil {
		t.Fatal("expected Start failure")
	}
	if stopped != 1 {
		t.Fatalf("expected started worker to stop during partial-start rollback, stopped=%d", stopped)
	}
	if err := b.lc.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if stopped != 1 {
		t.Fatalf("expected idempotent worker stop across Close, stopped=%d", stopped)
	}
}
