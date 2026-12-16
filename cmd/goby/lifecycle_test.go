package main

import (
	"context"
	"errors"
	"reflect"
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

func TestEventBusAndPressureRegistry(t *testing.T) {
	bus := newEventBus()
	var got []int
	subscribe(bus, func(v int) { got = append(got, v) })
	subscribe(bus, func(v int) { got = append(got, v*10) })
	publish(bus, 3)
	if !reflect.DeepEqual(got, []int{3, 30}) {
		t.Fatalf("bus subscribers got %v, want [3 30]", got)
	}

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
