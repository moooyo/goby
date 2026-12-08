package cachebus

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClockCacheEvictionSecondChanceAndStats(t *testing.T) {
	var c ClockCache[string, int]
	const limit = 8

	// Limit <= 0 is a no-op.
	c.Put(0, "ignored", 1)
	if got := c.Len(); got != 0 {
		t.Fatalf("len after Put(0) = %d, want 0", got)
	}

	for i := range limit {
		c.Put(limit, fmt.Sprintf("k%d", i), i)
	}
	if got := c.Len(); got != limit {
		t.Fatalf("len after fill = %d, want %d", got, limit)
	}

	// Touch k0 and k1 so they get a Clock second chance.
	if v, ok := c.Get("k0"); !ok || v != 0 {
		t.Fatalf("Get(k0) = (%d, %v), want (0, true)", v, ok)
	}
	if v, ok := c.Get("k1"); !ok || v != 1 {
		t.Fatalf("Get(k1) = (%d, %v), want (1, true)", v, ok)
	}
	if _, ok := c.Get("missing"); ok {
		t.Fatal("Get(missing) unexpectedly hit")
	}

	// Insert 2 new keys; k2 and k3 (unvisited) must be evicted while k0 and k1 survive.
	c.Put(limit, "k8", 8)
	c.Put(limit, "k9", 9)

	if got := c.Len(); got != limit {
		t.Fatalf("len after eviction = %d, want exact cap %d", got, limit)
	}
	if _, ok := c.Get("k0"); !ok {
		t.Fatal("hot key k0 should survive Clock eviction")
	}
	if _, ok := c.Get("k1"); !ok {
		t.Fatal("hot key k1 should survive Clock eviction")
	}
	if _, ok := c.Get("k2"); ok {
		t.Fatal("cold key k2 should have been evicted")
	}
	if _, ok := c.Get("k3"); ok {
		t.Fatal("cold key k3 should have been evicted")
	}

	st := c.Stats()
	if st.Entries != limit || st.Hits != 4 || st.Misses != 3 || st.Invalidations != 0 {
		t.Fatalf("Stats() = %+v, want {Entries:%d Hits:4 Misses:3 Invalidations:0}", st, limit)
	}
}

func TestClockCacheDeleteReuseDeleteFuncAndClear(t *testing.T) {
	var c ClockCache[string, int]
	const limit = 4

	c.Put(limit, "a", 1)
	c.Put(limit, "b", 2)
	c.Delete("a")
	c.Delete("nonexistent") // must not increment invalidations
	if _, ok := c.Get("a"); ok {
		t.Fatal("deleted key a still present")
	}

	// Reinsert a into freed slot and fill to capacity.
	c.Put(limit, "a", 10)
	c.Put(limit, "c", 3)
	c.Put(limit, "d", 4)
	if got := c.Len(); got != limit {
		t.Fatalf("len = %d, want %d", got, limit)
	}

	// In-place update preserves capacity and updates value.
	c.Put(limit, "a", 100)
	if v, ok := c.Get("a"); !ok || v != 100 {
		t.Fatalf("updated Get(a) = (%d, %v), want (100, true)", v, ok)
	}
	if got := c.Len(); got != limit {
		t.Fatalf("len after update = %d, want %d", got, limit)
	}

	// DeleteFunc removes even values (a=100, b=2, d=4 -> 3 removals).
	c.DeleteFunc(func(_ string, v int) bool { return v%2 == 0 })
	if _, ok := c.Get("a"); ok {
		t.Fatal("DeleteFunc did not remove a")
	}
	if _, ok := c.Get("b"); ok {
		t.Fatal("DeleteFunc did not remove b")
	}
	if _, ok := c.Get("d"); ok {
		t.Fatal("DeleteFunc did not remove d")
	}
	if v, ok := c.Get("c"); !ok || v != 3 {
		t.Fatalf("DeleteFunc removed odd key c: (%d, %v)", v, ok)
	}

	// Clear non-empty cache increments invalidations by 1; second clear is a no-op.
	c.Clear()
	c.Clear()
	if got := c.Len(); got != 0 {
		t.Fatalf("len after Clear = %d, want 0", got)
	}
	st := c.Stats()
	// 1 from Delete("a") + 3 from DeleteFunc + 1 from non-empty Clear = 5.
	if st.Entries != 0 || st.Invalidations != 5 {
		t.Fatalf("Stats() = %+v, want Entries=0 Invalidations=5", st)
	}
}

func TestClockCacheConcurrentSafety(t *testing.T) {
	var c ClockCache[int, int]
	const limit = 64

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 500 {
				k := (id*131 + i) % 128
				c.Put(limit, k, i)
				_, _ = c.Get(k)
				if i%17 == 0 {
					c.Delete(k)
				}
				if i%199 == 0 {
					_ = c.Stats()
				}
			}
		}(g)
	}
	wg.Wait()
	if got := c.Len(); got > limit {
		t.Fatalf("concurrent cache len = %d > limit %d", got, limit)
	}
}

func TestEpochCoalescerLinearizabilityBarrierAndCoalescing(t *testing.T) {
	var coalescer EpochCoalescer[int64]
	var committedEpoch atomic.Int64
	committedEpoch.Store(1)

	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})
	var queryCount atomic.Int32

	query := func(ctx context.Context) int64 {
		n := queryCount.Add(1)
		if n == 1 {
			snap := committedEpoch.Load()
			close(leaderStarted)
			<-releaseLeader
			return snap
		}
		return committedEpoch.Load()
	}

	// Start leader while committedEpoch == 1.
	leaderDone := make(chan int64, 1)
	go func() {
		v, err := coalescer.Do(context.Background(), context.Background(), time.Second, query)
		if err != nil {
			t.Errorf("leader Do error: %v", err)
		}
		leaderDone <- v
	}()
	<-leaderStarted

	// Commit epoch 2 while leader check is in flight.
	committedEpoch.Store(2)

	// Launch followers strictly after epoch 2 committed; all must coalesce into the NEXT batch.
	const numFollowers = 6
	results := make([]int64, numFollowers)
	var wg sync.WaitGroup
	for i := range numFollowers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			v, err := coalescer.Do(context.Background(), context.Background(), time.Second, query)
			if err != nil {
				t.Errorf("follower %d Do error: %v", idx, err)
				return
			}
			results[idx] = v
		}(i)
	}

	// Wait until all followers have registered on the coalescer before releasing leader.
	deadline := time.Now().Add(2 * time.Second)
	for coalescer.Coalesced() < numFollowers {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for followers to coalesce: got %d, want %d", coalescer.Coalesced(), numFollowers)
		}
		time.Sleep(time.Millisecond)
	}

	close(releaseLeader)

	if got := <-leaderDone; got != 1 {
		t.Fatalf("leader observed epoch %d, want 1", got)
	}
	wg.Wait()

	for i, got := range results {
		if got != 2 {
			t.Fatalf("follower %d observed stale epoch %d, want 2 (linearizability violated)", i, got)
		}
	}
	if got := coalescer.Checks(); got != 2 {
		t.Fatalf("Checks() = %d, want 2 (1 leader + 1 coalesced batch)", got)
	}
	if got := coalescer.Coalesced(); got != numFollowers {
		t.Fatalf("Coalesced() = %d, want %d", got, numFollowers)
	}
}

func TestEpochCoalescerFollowerContextCancelAndDrainBound(t *testing.T) {
	var coalescer EpochCoalescer[int64]
	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})
	drainSawDeadline := make(chan bool, 1)

	var calls atomic.Int32
	query := func(ctx context.Context) int64 {
		if calls.Add(1) == 1 {
			close(leaderStarted)
			<-releaseLeader
			return 10
		}
		_, hasDeadline := ctx.Deadline()
		drainSawDeadline <- hasDeadline
		return 20
	}

	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		v, err := coalescer.Do(context.Background(), context.Background(), 200*time.Millisecond, query)
		if err != nil || v != 10 {
			t.Errorf("leader = (%d, %v), want (10, nil)", v, err)
		}
	}()
	<-leaderStarted

	// Follower 1 cancels before leader finishes.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelDone := make(chan error, 1)
	go func() {
		_, err := coalescer.Do(cancelCtx, context.Background(), 200*time.Millisecond, query)
		cancelDone <- err
	}()

	// Follower 2 stays alive and must still receive the drained batch result.
	aliveDone := make(chan int64, 1)
	go func() {
		v, err := coalescer.Do(context.Background(), context.Background(), 200*time.Millisecond, query)
		if err != nil {
			t.Errorf("alive follower error: %v", err)
		}
		aliveDone <- v
	}()

	deadline := time.Now().Add(2 * time.Second)
	for coalescer.Coalesced() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for followers: coalesced=%d", coalescer.Coalesced())
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	if err := <-cancelDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled follower err = %v, want context.Canceled", err)
	}

	close(releaseLeader)
	<-leaderDone

	if got := <-aliveDone; got != 20 {
		t.Fatalf("alive follower got %d, want 20", got)
	}
	if hasDeadline := <-drainSawDeadline; !hasDeadline {
		t.Fatal("background drain query context missing bounded deadline")
	}
}

func TestEpochCoalescerConcurrentLinearizabilityStress(t *testing.T) {
	var coalescer EpochCoalescer[int64]
	var committed atomic.Int64

	query := func(ctx context.Context) int64 {
		return committed.Load()
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				minExpected := committed.Add(1)
				got, err := coalescer.Do(context.Background(), context.Background(), time.Second, query)
				if err != nil {
					t.Errorf("Do error: %v", err)
					return
				}
				if got < minExpected {
					t.Errorf("linearizability violation: observed %d < committed %d", got, minExpected)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestVersionBusTwoPhaseWriteFenceAndRollbackSafety(t *testing.T) {
	bus := NewVersionBus()

	type domainCase struct {
		name      string
		begin     func()
		commit    func()
		abort     func()
		version   func() (uint64, bool)
		getMetric func(VersionBusMetrics) uint64
	}

	cases := []domainCase{
		{
			name:      "library",
			begin:     func() { bus.BeginLibraryWrite("lib-1") },
			commit:    func() { bus.CommitLibraryWrite("lib-1") },
			abort:     func() { bus.AbortLibraryWrite("lib-1") },
			version:   func() (uint64, bool) { return bus.LibraryVersion("lib-1") },
			getMetric: func(m VersionBusMetrics) uint64 { return m.LibraryCommits },
		},
		{
			name:      "item",
			begin:     func() { bus.BeginItemWrite("item-1") },
			commit:    func() { bus.CommitItemWrite("item-1") },
			abort:     func() { bus.AbortItemWrite("item-1") },
			version:   func() (uint64, bool) { return bus.ItemVersion("item-1") },
			getMetric: func(m VersionBusMetrics) uint64 { return m.ItemCommits },
		},
		{
			name:      "user",
			begin:     func() { bus.BeginUserWrite("user-1") },
			commit:    func() { bus.CommitUserWrite("user-1") },
			abort:     func() { bus.AbortUserWrite("user-1") },
			version:   func() (uint64, bool) { return bus.UserVersion("user-1") },
			getMetric: func(m VersionBusMetrics) uint64 { return m.UserCommits },
		},
		{
			name:      "session",
			begin:     func() { bus.BeginSessionWrite("sess-1") },
			commit:    func() { bus.CommitSessionWrite("sess-1") },
			abort:     func() { bus.AbortSessionWrite("sess-1") },
			version:   func() (uint64, bool) { return bus.SessionVersion("sess-1") },
			getMetric: func(m VersionBusMetrics) uint64 { return m.SessionCommits },
		},
		{
			name:      "global_catalog",
			begin:     bus.BeginGlobalCatalogWrite,
			commit:    bus.CommitGlobalCatalogWrite,
			abort:     bus.AbortGlobalCatalogWrite,
			version:   bus.GlobalCatalogVersion,
			getMetric: func(m VersionBusMetrics) uint64 { return m.GlobalCatalogCommits },
		},
		{
			name:      "global_auth",
			begin:     bus.BeginGlobalAuthWrite,
			commit:    bus.CommitGlobalAuthWrite,
			abort:     bus.AbortGlobalAuthWrite,
			version:   bus.GlobalAuthVersion,
			getMetric: func(m VersionBusMetrics) uint64 { return m.GlobalAuthCommits },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v0, stable := tc.version()
			if !stable {
				t.Fatalf("initial version not stable: (%d, %v)", v0, stable)
			}

			// Rollback path: Begin -> unstable -> Abort -> stable with unchanged version & metrics.
			tc.begin()
			if _, st := tc.version(); st {
				t.Fatal("expected stable == false while write is in flight")
			}
			tc.abort()
			vAbort, stable := tc.version()
			if !stable || vAbort != v0 {
				t.Fatalf("after Abort: got (%d, %v), want (%d, true)", vAbort, stable, v0)
			}
			if got := tc.getMetric(bus.Metrics()); got != 0 {
				t.Fatalf("commit metric incremented on abort: got %d, want 0", got)
			}

			// Overlapping writers: must stay unstable until BOTH finish.
			tc.begin()
			tc.begin()
			tc.commit()
			if _, st := tc.version(); st {
				t.Fatal("expected stable == false while second overlapping writer is still in flight")
			}
			tc.abort()
			v1, stable := tc.version()
			if !stable || v1 <= v0 {
				t.Fatalf("after Commit+Abort: got (%d, %v), want (>%d, true)", v1, stable, v0)
			}
			if got := tc.getMetric(bus.Metrics()); got != 1 {
				t.Fatalf("commit metric = %d, want 1", got)
			}

			// Extra abort must not underflow inFlight counter.
			tc.abort()
			if _, st := tc.version(); !st {
				t.Fatal("extra Abort corrupted inFlight stability")
			}
		})
	}
}

func TestVersionBusStripeIsolationGlobalCouplingAndResetAll(t *testing.T) {
	bus := NewVersionBus()

	// Find two distinct IDs on different library stripes.
	libA := "lib-alpha"
	idxA := stripeIndex(libA, libraryStripeCount-1)
	var libB string
	for i := range 64 {
		cand := fmt.Sprintf("lib-beta-%d", i)
		if stripeIndex(cand, libraryStripeCount-1) != idxA {
			libB = cand
			break
		}
	}
	if libB == "" {
		t.Fatal("failed to find distinct library stripe")
	}

	vB0, stB0 := bus.LibraryVersion(libB)
	if !stB0 {
		t.Fatal("libB initially unstable")
	}

	// Mutating libA must not fence or advance libB.
	bus.BeginLibraryWrite(libA)
	if _, st := bus.LibraryVersion(libA); st {
		t.Fatal("libA should be unstable while write in flight")
	}
	if vB, st := bus.LibraryVersion(libB); !st || vB != vB0 {
		t.Fatalf("libB affected by libA write: (%d, %v), want (%d, true)", vB, st, vB0)
	}
	bus.CommitLibraryWrite(libA)
	if vB, st := bus.LibraryVersion(libB); !st || vB != vB0 {
		t.Fatalf("libB version changed after libA commit: (%d, %v), want (%d, true)", vB, st, vB0)
	}

	// GlobalCatalog fences Library and Item, but not User or Session.
	vLibBefore, _ := bus.LibraryVersion(libB)
	vItemBefore, _ := bus.ItemVersion("item-x")
	vUserBefore, _ := bus.UserVersion("user-x")
	vSessBefore, _ := bus.SessionVersion("sess-x")

	bus.BeginGlobalCatalogWrite()
	if _, st := bus.LibraryVersion(libB); st {
		t.Fatal("GlobalCatalog write must fence LibraryVersion")
	}
	if _, st := bus.ItemVersion("item-x"); st {
		t.Fatal("GlobalCatalog write must fence ItemVersion")
	}
	if _, st := bus.UserVersion("user-x"); !st {
		t.Fatal("GlobalCatalog write must not fence UserVersion")
	}
	if _, st := bus.SessionVersion("sess-x"); !st {
		t.Fatal("GlobalCatalog write must not fence SessionVersion")
	}
	bus.CommitGlobalCatalogWrite()

	vLibAfter, stLibAfter := bus.LibraryVersion(libB)
	vItemAfter, stItemAfter := bus.ItemVersion("item-x")
	if !stLibAfter || vLibAfter <= vLibBefore {
		t.Fatalf("LibraryVersion after GlobalCatalog commit = (%d, %v), want (>%d, true)", vLibAfter, stLibAfter, vLibBefore)
	}
	if !stItemAfter || vItemAfter <= vItemBefore {
		t.Fatalf("ItemVersion after GlobalCatalog commit = (%d, %v), want (>%d, true)", vItemAfter, stItemAfter, vItemBefore)
	}
	if vUser, st := bus.UserVersion("user-x"); !st || vUser != vUserBefore {
		t.Fatalf("UserVersion affected by GlobalCatalog commit: (%d, %v)", vUser, st)
	}
	if vSess, st := bus.SessionVersion("sess-x"); !st || vSess != vSessBefore {
		t.Fatalf("SessionVersion affected by GlobalCatalog commit: (%d, %v)", vSess, st)
	}

	// GlobalAuth fences User and Session, but not Library or Item.
	bus.BeginGlobalAuthWrite()
	if _, st := bus.UserVersion("user-x"); st {
		t.Fatal("GlobalAuth write must fence UserVersion")
	}
	if _, st := bus.SessionVersion("sess-x"); st {
		t.Fatal("GlobalAuth write must fence SessionVersion")
	}
	if _, st := bus.LibraryVersion(libB); !st {
		t.Fatal("GlobalAuth write must not fence LibraryVersion")
	}
	bus.CommitGlobalAuthWrite()
	if vUser, st := bus.UserVersion("user-x"); !st || vUser <= vUserBefore {
		t.Fatalf("UserVersion after GlobalAuth commit = (%d, %v), want (>%d, true)", vUser, st, vUserBefore)
	}
	if vSess, st := bus.SessionVersion("sess-x"); !st || vSess <= vSessBefore {
		t.Fatalf("SessionVersion after GlobalAuth commit = (%d, %v), want (>%d, true)", vSess, st, vSessBefore)
	}

	// ResetAll monotonically advances all domain versions while keeping active fences intact.
	gCat0, _ := bus.GlobalCatalogVersion()
	gAuth0, _ := bus.GlobalAuthVersion()
	lib0, _ := bus.LibraryVersion(libB)
	item0, _ := bus.ItemVersion("item-x")
	user0, _ := bus.UserVersion("user-x")
	sess0, _ := bus.SessionVersion("sess-x")

	bus.BeginItemWrite("fenced-item")
	bus.ResetAll()

	if _, st := bus.ItemVersion("fenced-item"); st {
		t.Fatal("ResetAll must preserve active in-flight write fences")
	}
	bus.AbortItemWrite("fenced-item")

	if v, st := bus.GlobalCatalogVersion(); !st || v <= gCat0 {
		t.Fatalf("GlobalCatalogVersion after ResetAll = (%d, %v), want (>%d, true)", v, st, gCat0)
	}
	if v, st := bus.GlobalAuthVersion(); !st || v <= gAuth0 {
		t.Fatalf("GlobalAuthVersion after ResetAll = (%d, %v), want (>%d, true)", v, st, gAuth0)
	}
	if v, st := bus.LibraryVersion(libB); !st || v <= lib0 {
		t.Fatalf("LibraryVersion after ResetAll = (%d, %v), want (>%d, true)", v, st, lib0)
	}
	if v, st := bus.ItemVersion("item-x"); !st || v <= item0 {
		t.Fatalf("ItemVersion after ResetAll = (%d, %v), want (>%d, true)", v, st, item0)
	}
	if v, st := bus.UserVersion("user-x"); !st || v <= user0 {
		t.Fatalf("UserVersion after ResetAll = (%d, %v), want (>%d, true)", v, st, user0)
	}
	if v, st := bus.SessionVersion("sess-x"); !st || v <= sess0 {
		t.Fatalf("SessionVersion after ResetAll = (%d, %v), want (>%d, true)", v, st, sess0)
	}
}

func TestVersionBusConcurrentRaceSafetyAndZeroAllocs(t *testing.T) {
	bus := NewVersionBus()

	allocs := testing.AllocsPerRun(100, func() {
		bus.BeginItemWrite("item-alloc-check")
		_, _ = bus.ItemVersion("item-alloc-check")
		bus.CommitItemWrite("item-alloc-check")
		_, _ = bus.ItemVersion("item-alloc-check")
	})
	if allocs != 0 {
		t.Fatalf("VersionBus hot path allocated %.2f times per run, want 0", allocs)
	}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("item-%d", id%2)
			for i := range 300 {
				bus.BeginItemWrite(key)
				if i%3 == 0 {
					bus.AbortItemWrite(key)
				} else {
					bus.CommitItemWrite(key)
				}
			}
		}(g)
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var prev uint64
			for range 600 {
				v, stable := bus.ItemVersion("item-0")
				if stable {
					if v < prev {
						t.Errorf("non-monotonic stable version: %d < %d", v, prev)
						return
					}
					prev = v
				}
			}
		}()
	}
	wg.Wait()

	if _, stable := bus.ItemVersion("item-0"); !stable {
		t.Fatal("item-0 remained unstable after all writers finished")
	}
	if _, stable := bus.ItemVersion("item-1"); !stable {
		t.Fatal("item-1 remained unstable after all writers finished")
	}
}
