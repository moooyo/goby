package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type memoryLeaseStore struct {
	mu     sync.Mutex
	now    func() time.Time
	leases map[string]PeerLease
}

func newMemoryLeaseStore(now func() time.Time) *memoryLeaseStore {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &memoryLeaseStore{
		now:    now,
		leases: make(map[string]PeerLease),
	}
}

func (s *memoryLeaseStore) UpsertLease(_ context.Context, nodeID, internalURL string, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.leases[nodeID] = PeerLease{
		NodeID:          nodeID,
		InternalURL:     NormalizePeerURL(internalURL),
		LastHeartbeatAt: now,
		LeaseUntil:      now.Add(ttl),
	}
	return nil
}

func (s *memoryLeaseStore) ListActivePeers(_ context.Context) ([]PeerLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []PeerLease
	for _, l := range s.leases {
		if l.LeaseUntil.After(now) {
			out = append(out, l)
		}
	}
	return out, nil
}

func (s *memoryLeaseStore) DeleteLease(_ context.Context, nodeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.leases, nodeID)
	return nil
}

func (s *memoryLeaseStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.leases)
}

func TestLeaseManagerDynamicDiscoveryMergeAndCleanClose(t *testing.T) {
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

	store := newMemoryLeaseStore(nowFn)
	ringA := NewRing(RingConfig{SelfURL: "http://node-a:8096", Now: nowFn})
	ringB := NewRing(RingConfig{SelfURL: "http://node-b:8096", Now: nowFn})

	mgrA, err := NewLeaseManager(store, ringA, LeaseConfig{
		NodeID:            "node-a",
		InternalURL:       "http://node-a:8096/",
		StaticPeerURLs:    []string{"http://static-peer:8096/"},
		HeartbeatInterval: 20 * time.Millisecond,
		LeaseTTL:          200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewLeaseManager A: %v", err)
	}
	mgrB, err := NewLeaseManager(store, ringB, LeaseConfig{
		NodeID:            "node-b",
		InternalURL:       "http://node-b:8096",
		HeartbeatInterval: 20 * time.Millisecond,
		LeaseTTL:          200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewLeaseManager B: %v", err)
	}

	ctx := context.Background()
	if err := mgrA.Start(ctx); err != nil {
		t.Fatalf("mgrA.Start: %v", err)
	}
	defer func() { _ = mgrA.Close(ctx) }()

	// Initially ringA sees self + static peer.
	wantInitA := []string{"http://node-a:8096", "http://static-peer:8096"}
	if got := ringA.Peers(); !slices.Equal(got, wantInitA) {
		t.Fatalf("initial ringA.Peers() = %v, want %v", got, wantInitA)
	}

	// Start node-b: both rings must dynamically discover each other without static PeerURLs.
	if err := mgrB.Start(ctx); err != nil {
		t.Fatalf("mgrB.Start: %v", err)
	}

	wantB := []string{"http://node-a:8096", "http://node-b:8096"}
	if got := ringB.Peers(); !slices.Equal(got, wantB) {
		t.Fatalf("ringB.Peers() = %v, want %v", got, wantB)
	}

	deadline := time.Now().Add(2 * time.Second)
	wantAllA := []string{"http://node-a:8096", "http://node-b:8096", "http://static-peer:8096"}
	for !slices.Equal(ringA.Peers(), wantAllA) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := ringA.Peers(); !slices.Equal(got, wantAllA) {
		t.Fatalf("ringA.Peers() after node-b join = %v, want %v", got, wantAllA)
	}

	// Inject a stale/expired node-c lease directly and confirm SyncOnce ignores it.
	if err := store.UpsertLease(ctx, "node-c", "http://node-c:8096", 10*time.Millisecond); err != nil {
		t.Fatalf("UpsertLease node-c: %v", err)
	}
	advance(50 * time.Millisecond)
	if err := mgrA.SyncOnce(ctx); err != nil {
		t.Fatalf("mgrA.SyncOnce: %v", err)
	}
	if slices.Contains(ringA.Peers(), "http://node-c:8096") {
		t.Fatalf("expired node-c must not appear in ringA.Peers(): %v", ringA.Peers())
	}

	// Close node-b cleanly: its lease row must be deleted immediately and node-a must drop it.
	if err := mgrB.Close(ctx); err != nil {
		t.Fatalf("mgrB.Close: %v", err)
	}
	if err := mgrA.SyncOnce(ctx); err != nil {
		t.Fatalf("mgrA.SyncOnce after node-b close: %v", err)
	}
	if got := ringA.Peers(); !slices.Equal(got, wantInitA) {
		t.Fatalf("ringA.Peers() after node-b Close = %v, want %v", got, wantInitA)
	}

	// Close node-a cleanly and verify its row is deleted too.
	if err := mgrA.Close(ctx); err != nil {
		t.Fatalf("mgrA.Close: %v", err)
	}
	// Only the expired node-c row remains; neither node-a nor node-b is present.
	active, err := store.ListActivePeers(ctx)
	if err != nil {
		t.Fatalf("ListActivePeers: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("expected 0 active leases after closing both managers, got %+v", active)
	}
	if store.count() != 1 { // only synthetic expired node-c
		t.Fatalf("expected only expired node-c row left, count=%d", store.count())
	}
}

func TestLeaseManagerSyncOnceNoOpWhenMembershipUnchanged(t *testing.T) {
	now := time.Unix(1_730_000_000, 0).UTC()
	nowFn := func() time.Time { return now }
	store := newMemoryLeaseStore(nowFn)
	ring := NewRing(RingConfig{SelfURL: "http://node-a:8096", Now: nowFn})

	mgr, err := NewLeaseManager(store, ring, LeaseConfig{
		NodeID:         "node-a",
		InternalURL:    "http://node-a:8096",
		StaticPeerURLs: []string{"http://node-b:8096"},
	})
	if err != nil {
		t.Fatalf("NewLeaseManager: %v", err)
	}

	ctx := context.Background()
	if err := mgr.SyncOnce(ctx); err != nil {
		t.Fatalf("first SyncOnce: %v", err)
	}
	ring.mu.RLock()
	ptrBefore := &ring.points[0]
	ring.mu.RUnlock()

	for i := 0; i < 5; i++ {
		if err := mgr.SyncOnce(ctx); err != nil {
			t.Fatalf("repeat SyncOnce %d: %v", i, err)
		}
	}
	ring.mu.RLock()
	ptrAfter := &ring.points[0]
	ring.mu.RUnlock()

	if ptrAfter != ptrBefore {
		t.Fatal("SyncOnce rebuilt ring points when membership did not change")
	}
}

func TestPGLeaseStorePeriodicExpiredPruning(t *testing.T) {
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

	var (
		mu             sync.Mutex
		upsertCalls    int
		pruneCalls     int
		pruneRetention []int64
		failNextPrune  bool
	)

	store := NewPGLeaseStore(nil).
		WithExpiredLeaseRetention(2 * time.Hour).
		WithPruneInterval(5 * time.Minute)
	store.now = nowFn
	store.execFn = func(_ context.Context, sql string, args ...any) error {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(sql, "INSERT INTO cluster_nodes") {
			upsertCalls++
			return nil
		}
		if strings.Contains(sql, "DELETE FROM cluster_nodes") && strings.Contains(sql, "lease_until < now()") {
			pruneCalls++
			if len(args) == 1 {
				if ms, ok := args[0].(int64); ok {
					pruneRetention = append(pruneRetention, ms)
				}
			}
			if failNextPrune {
				failNextPrune = false
				return errors.New("transient prune error")
			}
			return nil
		}
		return errors.New("unexpected sql: " + sql)
	}

	ctx := context.Background()

	// 1st heartbeat triggers initial prune pass.
	if err := store.UpsertLease(ctx, "node-a", "http://node-a:8096", 20*time.Second); err != nil {
		t.Fatalf("UpsertLease 1: %v", err)
	}
	// Subsequent heartbeat within pruneInterval must not prune again.
	advance(2 * time.Minute)
	if err := store.UpsertLease(ctx, "node-a", "http://node-a:8096", 20*time.Second); err != nil {
		t.Fatalf("UpsertLease 2: %v", err)
	}
	mu.Lock()
	if upsertCalls != 2 || pruneCalls != 1 {
		t.Fatalf("after 2m: upserts=%d prunes=%d, want 2, 1", upsertCalls, pruneCalls)
	}
	mu.Unlock()

	// Advance past pruneInterval with a failing prune: UpsertLease must still succeed,
	// and the next heartbeat must retry pruning immediately.
	advance(4 * time.Minute)
	mu.Lock()
	failNextPrune = true
	mu.Unlock()
	if err := store.UpsertLease(ctx, "node-a", "http://node-a:8096", 20*time.Second); err != nil {
		t.Fatalf("UpsertLease 3 (failed prune): %v", err)
	}
	advance(5 * time.Second)
	if err := store.UpsertLease(ctx, "node-a", "http://node-a:8096", 20*time.Second); err != nil {
		t.Fatalf("UpsertLease 4 (retry prune): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if upsertCalls != 4 || pruneCalls != 3 {
		t.Fatalf("after retry: upserts=%d prunes=%d, want 4, 3", upsertCalls, pruneCalls)
	}
	wantMS := (2 * time.Hour).Milliseconds()
	for i, ms := range pruneRetention {
		if ms != wantMS {
			t.Fatalf("pruneRetention[%d] = %d, want %d", i, ms, wantMS)
		}
	}
}

func TestValidatePeerURLAndDuplicateInternalURLFailFast(t *testing.T) {
	// 1. URL validation accepts clean http/https URLs and rejects invalid ones.
	for _, good := range []string{"http://goby-1:8096", "https://10.0.0.2:8443/"} {
		if _, err := ValidatePeerURL(good); err != nil {
			t.Fatalf("ValidatePeerURL(%q) unexpected error: %v", good, err)
		}
	}
	for _, bad := range []string{"", "goby-1:8096", "ftp://goby-1:8096", "http://", "http://user:pass@goby-1:8096", "http://goby-1:8096\r\n"} {
		if _, err := ValidatePeerURL(bad); !errors.Is(err, ErrInvalidInternalURL) {
			t.Fatalf("ValidatePeerURL(%q) = %v, want ErrInvalidInternalURL", bad, err)
		}
	}

	// 2. PGLeaseStore.UpsertLease fails fast with ErrDuplicateInternalURL when
	// another active node already holds the same internal_url.
	pgStore := NewPGLeaseStore(nil)
	pgStore.conflictCheckFn = func(_ context.Context, nodeID, internalURL string) (string, error) {
		if nodeID == "node-b" && internalURL == "http://goby:8096" {
			return "node-a", nil
		}
		return "", nil
	}
	pgStore.execFn = func(_ context.Context, _ string, _ ...any) error {
		return nil
	}
	if err := pgStore.UpsertLease(context.Background(), "node-b", "http://goby:8096/", DefaultLeaseTTL); !errors.Is(err, ErrDuplicateInternalURL) {
		t.Fatalf("PGLeaseStore.UpsertLease duplicate err = %v, want ErrDuplicateInternalURL", err)
	}
	if err := pgStore.UpsertLease(context.Background(), "node-a", "http://goby:8096", DefaultLeaseTTL); err != nil {
		t.Fatalf("PGLeaseStore.UpsertLease self-renewal unexpected err: %v", err)
	}

	// 3. LeaseManager.Start fails fast with ErrDuplicateInternalURL when another
	// active node holds the same internal_url, while an expired lease does not conflict.
	var clockMu sync.Mutex
	cur := time.Unix(1_730_000_000, 0).UTC()
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	store := newMemoryLeaseStore(nowFn)
	ringA := NewRing(RingConfig{SelfURL: "http://goby-shared:8096", Now: nowFn})
	ringB := NewRing(RingConfig{SelfURL: "http://goby-shared:8096", Now: nowFn})

	mgrA, err := NewLeaseManager(store, ringA, LeaseConfig{
		NodeID:            "node-a",
		InternalURL:       "http://goby-shared:8096",
		HeartbeatInterval: 50 * time.Millisecond,
		LeaseTTL:          200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewLeaseManager A: %v", err)
	}
	mgrB, err := NewLeaseManager(store, ringB, LeaseConfig{
		NodeID:            "node-b",
		InternalURL:       "http://goby-shared:8096/",
		HeartbeatInterval: 50 * time.Millisecond,
		LeaseTTL:          200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewLeaseManager B: %v", err)
	}

	ctx := context.Background()
	if err := mgrA.Start(ctx); err != nil {
		t.Fatalf("mgrA.Start: %v", err)
	}
	if err := mgrB.Start(ctx); !errors.Is(err, ErrDuplicateInternalURL) {
		t.Fatalf("mgrB.Start duplicate internal_url err = %v, want ErrDuplicateInternalURL", err)
	}

	// Once node-a's lease closes, node-b can claim the URL cleanly.
	_ = mgrA.Close(ctx)
	if err := mgrB.Start(ctx); err != nil {
		t.Fatalf("mgrB.Start after node-a close: %v", err)
	}
	_ = mgrB.Close(ctx)
}

