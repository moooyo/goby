package cluster

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRingConsistentHashBalanceAndOwners(t *testing.T) {
	peers := []string{
		"http://node-1:8096/",
		"http://node-2:8096",
		"http://node-3:8096/",
		"http://node-2:8096/", // duplicate
		"   ",                 // empty
	}
	r := NewRing(RingConfig{
		SelfURL:  " http://node-1:8096/ ",
		PeerURLs: peers,
	})

	if got := r.SelfURL(); got != "http://node-1:8096" {
		t.Fatalf("SelfURL = %q, want http://node-1:8096", got)
	}
	gotPeers := r.Peers()
	wantPeers := []string{"http://node-1:8096", "http://node-2:8096", "http://node-3:8096"}
	if len(gotPeers) != len(wantPeers) {
		t.Fatalf("Peers = %v, want %v", gotPeers, wantPeers)
	}
	for i := range wantPeers {
		if gotPeers[i] != wantPeers[i] {
			t.Fatalf("Peers[%d] = %q, want %q", i, gotPeers[i], wantPeers[i])
		}
	}

	// Verify deterministic balance across 3000 stream keys.
	counts := make(map[string]int, 3)
	for i := 0; i < 3000; i++ {
		key := fmt.Sprintf("stream:%d:1:1080p-h264:muxed", i)
		owner := r.OwnerForKey(key)
		if owner == "" {
			t.Fatalf("OwnerForKey(%q) returned empty", key)
		}
		counts[owner]++

		// OwnersForKey must start with OwnerForKey and return distinct clockwise owners.
		owners := r.OwnersForKey(key, 2)
		if len(owners) != 2 || owners[0] != owner || owners[0] == owners[1] {
			t.Fatalf("OwnersForKey(%q, 2) = %v, primary=%q", key, owners, owner)
		}
		allOwners := r.OwnersForKey(key, 10)
		if len(allOwners) != 3 || allOwners[0] != owners[0] || allOwners[1] != owners[1] || allOwners[2] == allOwners[0] || allOwners[2] == allOwners[1] {
			t.Fatalf("OwnersForKey(%q, 10) = %v", key, allOwners)
		}
	}
	for _, p := range wantPeers {
		if counts[p] < 700 || counts[p] > 1300 {
			t.Fatalf("unbalanced distribution for %s: %d / 3000 (%v)", p, counts[p], counts)
		}
	}
}

func TestRingCircuitBreakerTransitionsAndSingleProbe(t *testing.T) {
	var clockMu sync.Mutex
	cur := time.Unix(1_730_000_000, 0).UTC()
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		cur = cur.Add(d)
		clockMu.Unlock()
	}

	self := "http://node-a:8096"
	peerB := "http://node-b:8096"
	peerC := "http://node-c:8096"

	r := NewRing(RingConfig{
		SelfURL:          self,
		PeerURLs:         []string{peerB, peerC},
		BreakerThreshold: 2,
		BreakerCooldown:  15 * time.Second,
		Now:              nowFn,
	})

	// Find a key whose primary owner is peerB.
	var keyForB string
	for i := 0; i < 1000; i++ {
		k := fmt.Sprintf("stream:%d:1:1080p:muxed", i)
		if r.OwnerForKey(k) == peerB {
			keyForB = k
			break
		}
	}
	if keyForB == "" {
		t.Fatal("failed to locate key owned by peerB")
	}

	// Initially Closed -> Allowed, non-probe.
	if ok, probe := r.Allow(peerB); !ok || probe {
		t.Fatalf("initial Allow(peerB) = (%v, %v), want (true, false)", ok, probe)
	}

	// 1st failure stays Closed.
	r.RecordFailure(peerB)
	if ok, probe := r.Allow(peerB); !ok || probe {
		t.Fatalf("after 1 failure Allow(peerB) = (%v, %v), want (true, false)", ok, probe)
	}

	// 2nd consecutive failure opens circuit.
	r.RecordFailure(peerB)
	if ok, probe := r.Allow(peerB); ok || probe {
		t.Fatalf("while open Allow(peerB) = (%v, %v), want (false, false)", ok, probe)
	}

	// HealthyOwnersForKey must skip open peerB without mutating state.
	healthy := r.HealthyOwnersForKey(keyForB, 2)
	for _, u := range healthy {
		if u == peerB {
			t.Fatalf("HealthyOwnersForKey included open peerB: %v", healthy)
		}
	}
	if len(healthy) != 2 {
		t.Fatalf("HealthyOwnersForKey len = %d, want 2 (%v)", len(healthy), healthy)
	}

	// Advance past cooldown -> HealthyOwnersForKey includes peerB again (non-mutating),
	// and exactly 1 concurrent caller wins the Half-Open probe.
	advance(16 * time.Second)
	healthyAfterCooldown := r.HealthyOwnersForKey(keyForB, 2)
	if len(healthyAfterCooldown) == 0 || healthyAfterCooldown[0] != peerB {
		t.Fatalf("expected peerB eligible for half-open probe, got %v", healthyAfterCooldown)
	}

	var (
		wg         sync.WaitGroup
		probeWins  atomic.Int32
		allowCount atomic.Int32
	)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, isProbe := r.Allow(peerB)
			if ok {
				allowCount.Add(1)
			}
			if isProbe {
				probeWins.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowCount.Load() != 1 || probeWins.Load() != 1 {
		t.Fatalf("concurrent half-open race: allow=%d probe=%d, want 1, 1", allowCount.Load(), probeWins.Load())
	}

	// While probe is in flight, HealthyOwnersForKey skips peerB.
	for _, u := range r.HealthyOwnersForKey(keyForB, 3) {
		if u == peerB {
			t.Fatalf("HealthyOwnersForKey included peerB while half-open probe in flight")
		}
	}

	// ReleaseProbe returns peer to immediately probeable open state.
	r.ReleaseProbe(peerB)
	if ok, isProbe := r.Allow(peerB); !ok || !isProbe {
		t.Fatalf("after ReleaseProbe Allow(peerB) = (%v, %v), want (true, true)", ok, isProbe)
	}

	// Failing the half-open probe reopens circuit for full cooldown.
	r.RecordFailure(peerB)
	if ok, _ := r.Allow(peerB); ok {
		t.Fatal("expected circuit reopened after failed half-open probe")
	}

	// Advance past cooldown, win probe, RecordSuccess -> circuit closes.
	advance(16 * time.Second)
	if ok, isProbe := r.Allow(peerB); !ok || !isProbe {
		t.Fatalf("second probe Allow(peerB) = (%v, %v), want (true, true)", ok, isProbe)
	}
	r.RecordSuccess(peerB)
	if ok, isProbe := r.Allow(peerB); !ok || isProbe {
		t.Fatalf("closed circuit Allow(peerB) = (%v, %v), want (true, false)", ok, isProbe)
	}
}

func TestRingUpdatePeersPreservesHealthAndDropsRemoved(t *testing.T) {
	now := time.Unix(1_730_000_000, 0).UTC()
	r := NewRing(RingConfig{
		SelfURL:          "http://node-a:8096",
		PeerURLs:         []string{"http://node-b:8096", "http://node-c:8096"},
		BreakerThreshold: 1,
		BreakerCooldown:  30 * time.Second,
		Now:              func() time.Time { return now },
	})

	// Open both peerB and peerC.
	r.RecordFailure("http://node-b:8096")
	r.RecordFailure("http://node-c:8096")
	if ok, _ := r.Allow("http://node-b:8096"); ok {
		t.Fatal("expected node-b open")
	}

	// UpdatePeers keeping node-b, removing node-c, adding node-d.
	r.UpdatePeers([]string{"http://node-b:8096", "http://node-d:8096"})

	// node-b must retain its open breaker state.
	if ok, _ := r.Allow("http://node-b:8096"); ok {
		t.Fatal("UpdatePeers reset circuit health for unchanged peer node-b")
	}
	// node-d is fresh and allowed.
	if ok, probe := r.Allow("http://node-d:8096"); !ok || probe {
		t.Fatalf("Allow(node-d) = (%v, %v), want (true, false)", ok, probe)
	}

	// Re-adding node-c starts with clean health because stale health was pruned on removal.
	r.UpdatePeers([]string{"http://node-b:8096", "http://node-c:8096", "http://node-d:8096"})
	if ok, probe := r.Allow("http://node-c:8096"); !ok || probe {
		t.Fatalf("re-added node-c Allow = (%v, %v), want (true, false)", ok, probe)
	}
}

func TestRingHalfOpenTimeoutRecoversStuckProbe(t *testing.T) {
	var clockMu sync.Mutex
	cur := time.Unix(1_730_000_000, 0).UTC()
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		cur = cur.Add(d)
		clockMu.Unlock()
	}

	self := "http://node-a:8096"
	peerB := "http://node-b:8096"
	peerC := "http://node-c:8096"

	r := NewRing(RingConfig{
		SelfURL:          self,
		PeerURLs:         []string{peerB, peerC},
		BreakerThreshold: 1,
		BreakerCooldown:  10 * time.Second,
		HalfOpenTimeout:  15 * time.Second,
		Now:              nowFn,
	})

	var keyForB string
	for i := 0; i < 1000; i++ {
		k := fmt.Sprintf("stream:%d:1:1080p:video", i)
		if r.OwnerForKey(k) == peerB {
			keyForB = k
			break
		}
	}
	if keyForB == "" {
		t.Fatal("failed to locate key owned by peerB")
	}

	// Open peerB, advance past cooldown, and acquire half-open probe that never settles
	// (simulating a leaked/stalled probe without RecordSuccess/RecordFailure/ReleaseProbe).
	r.RecordFailure(peerB)
	advance(11 * time.Second)
	if ok, isProbe := r.Allow(peerB); !ok || !isProbe {
		t.Fatalf("first probe Allow(peerB) = (%v, %v), want (true, true)", ok, isProbe)
	}

	// Before HalfOpenTimeout elapses, peerB stays blocked for concurrent callers.
	advance(10 * time.Second)
	if ok, isProbe := r.Allow(peerB); ok || isProbe {
		t.Fatalf("before HalfOpenTimeout Allow(peerB) = (%v, %v), want (false, false)", ok, isProbe)
	}
	for _, u := range r.HealthyOwnersForKey(keyForB, 3) {
		if u == peerB {
			t.Fatalf("HealthyOwnersForKey included peerB before HalfOpenTimeout elapsed")
		}
	}

	// Advance past HalfOpenTimeout (15s total): peerB must become probeable again
	// and allow exactly one fresh probe concurrently.
	advance(6 * time.Second)
	healthy := r.HealthyOwnersForKey(keyForB, 2)
	if len(healthy) == 0 || healthy[0] != peerB {
		t.Fatalf("HealthyOwnersForKey after HalfOpenTimeout = %v, want peerB first", healthy)
	}

	var (
		wg         sync.WaitGroup
		probeWins  atomic.Int32
		allowCount atomic.Int32
	)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, isProbe := r.Allow(peerB)
			if ok {
				allowCount.Add(1)
			}
			if isProbe {
				probeWins.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowCount.Load() != 1 || probeWins.Load() != 1 {
		t.Fatalf("concurrent HalfOpenTimeout recovery: allow=%d probe=%d, want 1, 1", allowCount.Load(), probeWins.Load())
	}

	// Settling the fresh probe closes the circuit cleanly.
	r.RecordSuccess(peerB)
	if ok, isProbe := r.Allow(peerB); !ok || isProbe {
		t.Fatalf("after RecordSuccess Allow(peerB) = (%v, %v), want (true, false)", ok, isProbe)
	}
}

func TestRingDefaultVirtualNodesAndUpdatePeersNoOp(t *testing.T) {
	if DefaultVirtualNodes != 256 {
		t.Fatalf("DefaultVirtualNodes = %d, want 256", DefaultVirtualNodes)
	}

	r := NewRing(RingConfig{
		SelfURL: "http://node-1:8096",
		PeerURLs: []string{
			"http://node-2:8096",
			"http://node-3:8096",
		},
	})

	r.mu.RLock()
	if len(r.points) != 3*DefaultVirtualNodes {
		r.mu.RUnlock()
		t.Fatalf("len(points) = %d, want %d", len(r.points), 3*DefaultVirtualNodes)
	}
	firstPointPtr := &r.points[0]
	r.mu.RUnlock()

	// Updating with an equivalent set (reordered, duplicated, trailing slashes, whitespace)
	// must skip rebuilding points.
	r.UpdatePeers([]string{
		" http://node-3:8096/ ",
		"http://node-1:8096///",
		"http://node-2:8096",
		"http://node-2:8096/",
		"   ",
	})

	r.mu.RLock()
	afterNoOpPtr := &r.points[0]
	r.mu.RUnlock()
	if afterNoOpPtr != firstPointPtr {
		t.Fatal("UpdatePeers rebuilt vnode points when peer membership was unchanged")
	}

	// Adding a new peer must rebuild points.
	r.UpdatePeers([]string{
		"http://node-2:8096",
		"http://node-3:8096",
		"http://node-4:8096",
	})
	r.mu.RLock()
	afterChangeLen := len(r.points)
	afterChangePtr := &r.points[0]
	r.mu.RUnlock()
	if afterChangeLen != 4*DefaultVirtualNodes {
		t.Fatalf("len(points) after add = %d, want %d", afterChangeLen, 4*DefaultVirtualNodes)
	}
	if afterChangePtr == firstPointPtr {
		t.Fatal("UpdatePeers did not rebuild vnode points after membership changed")
	}
}


