package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

func TestLifecycleGroupConcurrentDoubleStart(t *testing.T) {
	var g lifecycleGroup
	var aStarts, bStarts, cStarts atomic.Int32
	var aCloses, bCloses, cCloses atomic.Int32

	bEntered := make(chan struct{})
	releaseB := make(chan struct{})

	g.Add("a",
		func(context.Context) error { aStarts.Add(1); return nil },
		func(context.Context) error { aCloses.Add(1); return nil },
	)
	g.Add("b",
		func(context.Context) error {
			if bStarts.Add(1) == 1 {
				close(bEntered)
			}
			<-releaseB
			return nil
		},
		func(context.Context) error { bCloses.Add(1); return nil },
	)
	g.Add("c",
		func(context.Context) error { cStarts.Add(1); return nil },
		func(context.Context) error { cCloses.Add(1); return nil },
	)

	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- g.Start(context.Background())
	}()

	<-bEntered
	for range workers - 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- g.Start(context.Background())
		}()
	}
	time.Sleep(15 * time.Millisecond)
	close(releaseB)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Start returned error: %v", err)
		}
	}
	if aStarts.Load() != 1 || bStarts.Load() != 1 || cStarts.Load() != 1 {
		t.Fatalf("start counts = (%d,%d,%d), want (1,1,1)", aStarts.Load(), bStarts.Load(), cStarts.Load())
	}
	if !g.isStarted() {
		t.Fatal("expected group to be started")
	}

	if err := g.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if aCloses.Load() != 1 || bCloses.Load() != 1 || cCloses.Load() != 1 {
		t.Fatalf("close counts = (%d,%d,%d), want (1,1,1)", aCloses.Load(), bCloses.Load(), cCloses.Load())
	}
}

func TestLifecycleGroupCloseRacesInProgressStart(t *testing.T) {
	t.Run("non_cancelable_slow_hook_serializes_and_rolls_back", func(t *testing.T) {
		var g lifecycleGroup
		var mu sync.Mutex
		var events []string
		record := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}

		var poolsClosed atomic.Bool
		poolsClosedCh := make(chan struct{})
		bEntered := make(chan struct{})
		releaseB := make(chan struct{})
		var bSawPoolsClosed atomic.Bool
		var cStarts atomic.Int32

		g.PrependCloser("pools", func(context.Context) error {
			record("close:pools")
			poolsClosed.Store(true)
			close(poolsClosedCh)
			return nil
		})
		g.Add("a",
			func(context.Context) error { record("start:a"); return nil },
			func(context.Context) error { record("close:a"); return nil },
		)
		g.Add("b",
			func(context.Context) error {
				record("start:b")
				close(bEntered)
				<-releaseB
				bSawPoolsClosed.Store(poolsClosed.Load())
				return nil
			},
			func(context.Context) error { record("close:b"); return nil },
		)
		g.Add("c",
			func(context.Context) error {
				cStarts.Add(1)
				record("start:c")
				return nil
			},
			func(context.Context) error { record("close:c"); return nil },
		)

		startErrCh := make(chan error, 1)
		go func() { startErrCh <- g.Start(context.Background()) }()
		<-bEntered

		closeErrCh := make(chan error, 1)
		go func() { closeErrCh <- g.Close(context.Background()) }()

		// Close must NOT tear down pools while Start is still inside hook b.
		select {
		case <-poolsClosedCh:
			t.Fatal("pools closed while Start hook b was still running")
		case <-time.After(25 * time.Millisecond):
		}

		close(releaseB)
		if err := <-startErrCh; !errors.Is(err, errNodeClosed) {
			t.Fatalf("Start err = %v, want errNodeClosed", err)
		}
		if err := <-closeErrCh; err != nil {
			t.Fatalf("Close err = %v", err)
		}
		if bSawPoolsClosed.Load() {
			t.Fatal("hook b observed pools closed while still executing")
		}
		if cStarts.Load() != 0 {
			t.Fatalf("hook c must never start after Close requested, got %d starts", cStarts.Load())
		}
		if g.isStarted() {
			t.Fatal("group must not report started after aborted Start")
		}

		mu.Lock()
		got := append([]string(nil), events...)
		mu.Unlock()
		want := []string{
			"start:a", "start:b",
			"close:b", "close:a", // rollback inside Start before Close acquires opMu
			"close:c", "close:b", "close:a", "close:pools", // strict LIFO Close
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("events = %v, want %v", got, want)
		}
	})

	t.Run("context_aware_slow_hook_interrupted_promptly", func(t *testing.T) {
		var g lifecycleGroup
		bEntered := make(chan struct{})
		var aClosed, cStarted atomic.Int32

		g.Add("a",
			func(context.Context) error { return nil },
			func(context.Context) error { aClosed.Add(1); return nil },
		)
		g.Add("b",
			func(ctx context.Context) error {
				close(bEntered)
				<-ctx.Done()
				return ctx.Err()
			},
			nil,
		)
		g.Add("c",
			func(context.Context) error { cStarted.Add(1); return nil },
			nil,
		)

		startErrCh := make(chan error, 1)
		go func() { startErrCh <- g.Start(context.Background()) }()
		<-bEntered

		closeDone := make(chan error, 1)
		go func() { closeDone <- g.Close(context.Background()) }()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close err = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close blocked waiting on context-aware Start hook")
		}
		if err := <-startErrCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("Start err = %v, want context.Canceled", err)
		}
		if cStarted.Load() != 0 {
			t.Fatalf("hook c started %d times, want 0", cStarted.Load())
		}
		if aClosed.Load() < 1 {
			t.Fatal("expected hook a to be closed during rollback/Close")
		}
		if g.isStarted() {
			t.Fatal("group must not be started after Close")
		}
	})

	t.Run("close_during_final_hook_still_rolls_back", func(t *testing.T) {
		var g lifecycleGroup
		aEntered := make(chan struct{})
		releaseA := make(chan struct{})
		var aClosed atomic.Int32

		g.Add("a",
			func(context.Context) error {
				close(aEntered)
				<-releaseA
				return nil
			},
			func(context.Context) error { aClosed.Add(1); return nil },
		)

		startErrCh := make(chan error, 1)
		go func() { startErrCh <- g.Start(context.Background()) }()
		<-aEntered

		closeErrCh := make(chan error, 1)
		go func() { closeErrCh <- g.Close(context.Background()) }()
		time.Sleep(15 * time.Millisecond)
		close(releaseA)

		if err := <-startErrCh; !errors.Is(err, errNodeClosed) {
			t.Fatalf("Start err = %v, want errNodeClosed", err)
		}
		if err := <-closeErrCh; err != nil {
			t.Fatalf("Close err = %v", err)
		}
		if g.isStarted() {
			t.Fatal("group must not report started when Close arrived during final hook")
		}
		if aClosed.Load() < 1 {
			t.Fatal("expected final hook closer to run")
		}
	})

	t.Run("concurrent_double_close_waits_for_teardown", func(t *testing.T) {
		var g lifecycleGroup
		entered := make(chan struct{})
		release := make(chan struct{})
		var closeCount atomic.Int32

		g.AddCloser("slow", func(context.Context) error {
			if closeCount.Add(1) == 1 {
				close(entered)
			}
			<-release
			return nil
		})

		firstDone := make(chan error, 1)
		go func() { firstDone <- g.Close(context.Background()) }()
		<-entered

		secondDone := make(chan error, 1)
		go func() { secondDone <- g.Close(context.Background()) }()

		select {
		case <-secondDone:
			t.Fatal("second Close returned before first Close finished teardown")
		case <-time.After(20 * time.Millisecond):
		}

		close(release)
		if err := <-firstDone; err != nil {
			t.Fatalf("first Close: %v", err)
		}
		if err := <-secondDone; err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if closeCount.Load() != 1 {
			t.Fatalf("closer count = %d, want 1", closeCount.Load())
		}
	})
}
