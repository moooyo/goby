package identity

import (
	"context"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type trackingTouchRepo struct {
	*MemoryRepository
	blockCh    chan struct{}
	touchCalls atomic.Int64
	mu         sync.Mutex
	touchedAt  map[int64]time.Time
}

func newTrackingTouchRepo(block bool) *trackingTouchRepo {
	r := &trackingTouchRepo{
		MemoryRepository: NewMemoryRepository(),
		touchedAt:        make(map[int64]time.Time),
	}
	if block {
		r.blockCh = make(chan struct{})
	}
	return r
}

func (r *trackingTouchRepo) TouchSession(ctx context.Context, sessionID int64, seenAt time.Time) error {
	if r.blockCh != nil {
		select {
		case <-r.blockCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.touchCalls.Add(1)
	r.mu.Lock()
	r.touchedAt[sessionID] = seenAt
	r.mu.Unlock()
	return r.MemoryRepository.TouchSession(ctx, sessionID, seenAt)
}

func TestResolveTokenAsyncCoalescedTouchNeverBlocksAndFlushesOnClose(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	// blockCh stays closed/open: while open, any synchronous TouchSession call would hang.
	repo := newTrackingTouchRepo(true)
	svc := NewService(repo, nil, WithBcryptCost(bcrypt.MinCost), WithClock(clock))

	if _, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "touchuser",
		Password: "password123",
		Role:     RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, principal, err := svc.Authenticate(ctx, "touchuser", "password123", "Web", "dev-1", "native", DefaultSessionTTL)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	// Warm cache.
	if _, err := svc.ResolveToken(ctx, tok); err != nil {
		t.Fatalf("ResolveToken #1: %v", err)
	}

	// Advance past touchSessionInterval multiple times; ResolveToken must NEVER block or call TouchSession synchronously.
	advance(2 * time.Minute)
	if _, err := svc.ResolveToken(ctx, tok); err != nil {
		t.Fatalf("ResolveToken #2: %v", err)
	}
	advance(2 * time.Minute)
	latestExpected := clock()
	if _, err := svc.ResolveToken(ctx, tok); err != nil {
		t.Fatalf("ResolveToken #3: %v", err)
	}

	if calls := repo.touchCalls.Load(); calls != 0 {
		t.Fatalf("expected 0 synchronous TouchSession calls during ResolveToken, got %d", calls)
	}

	// Unblock repository and verify Close() flushes the coalesced touch in a single call.
	close(repo.blockCh)
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if calls := repo.touchCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 coalesced TouchSession call on Close, got %d", calls)
	}
	repo.mu.Lock()
	gotSeen := repo.touchedAt[principal.SessionID]
	repo.mu.Unlock()
	if !gotSeen.Equal(latestExpected) {
		t.Fatalf("flushed last_seen_at = %v, want %v", gotSeen, latestExpected)
	}
}

func TestStartPruneLoopPeriodicallyFlushesTouches(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	now := time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	repo := newTrackingTouchRepo(false)
	svc := NewService(repo, nil,
		WithBcryptCost(bcrypt.MinCost),
		WithClock(clock),
		WithTouchFlushInterval(15*time.Millisecond),
	)
	defer svc.Close()

	if _, err := svc.CreateUser(ctx, CreateUserInput{Username: "bguser", Password: "pw", Role: RoleUser}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := svc.Authenticate(ctx, "bguser", "pw", "Web", "d1", "native", DefaultSessionTTL)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if _, err := svc.ResolveToken(ctx, tok); err != nil {
		t.Fatalf("ResolveToken initial: %v", err)
	}

	svc.StartPruneLoop(ctx, time.Hour)

	clockMu.Lock()
	now = now.Add(2 * time.Minute)
	clockMu.Unlock()
	if _, err := svc.ResolveToken(ctx, tok); err != nil {
		t.Fatalf("ResolveToken after 2m: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if repo.touchCalls.Load() >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected background touch flush loop to persist TouchSession, got 0 calls")
}

func TestLoginRateLimiterPairIPLimitsResetAndConcurrency(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	lim := NewLoginRateLimiter(LoginRateLimiterConfig{
		MaxFailuresPerPair: 3,
		FailureWindow:      2 * time.Minute,
		MaxFailuresPerIP:   5,
		IPFailureWindow:    2 * time.Minute,
		MaxEntriesPerShard: 16,
		Now:                clock,
	})

	// First 3 failures for (10.0.0.1, alice) are allowed before blocking on 4th attempt.
	for i := 0; i < 3; i++ {
		if ok, _ := lim.Allow("10.0.0.1:54321", "Alice"); !ok {
			t.Fatalf("attempt %d unexpectedly rate-limited", i+1)
		}
		lim.RecordFailure("10.0.0.1:54321", "alice")
	}
	if ok, retry := lim.Allow("10.0.0.1:9999", "ALICE"); ok || retry <= 0 {
		t.Fatalf("expected rate-limit after 3 failures, got ok=%v retry=%v", ok, retry)
	}

	// Different username from same IP still allowed until per-IP limit (5) hits.
	for i := 0; i < 2; i++ {
		if ok, _ := lim.Allow("10.0.0.1", "bob"); !ok {
			t.Fatalf("bob attempt %d unexpectedly rate-limited", i+1)
		}
		lim.RecordFailure("10.0.0.1", "bob")
	}
	// Now 5 total failures from 10.0.0.1 -> even brand-new username charlie is blocked.
	if ok, retry := lim.Allow("10.0.0.1", "charlie"); ok || retry <= 0 {
		t.Fatalf("expected per-IP rate-limit after 5 failures, got ok=%v retry=%v", ok, retry)
	}

	// Different IP is completely unaffected.
	if ok, _ := lim.Allow("10.0.0.2", "alice"); !ok {
		t.Fatalf("different IP should not be rate-limited")
	}

	// RecordSuccess resets per-(IP, username) failures.
	lim.RecordFailure("10.0.0.2", "alice")
	lim.RecordFailure("10.0.0.2", "alice")
	lim.RecordSuccess("10.0.0.2", "alice")
	lim.RecordFailure("10.0.0.2", "alice")
	lim.RecordFailure("10.0.0.2", "alice")
	if ok, _ := lim.Allow("10.0.0.2", "alice"); !ok {
		t.Fatalf("RecordSuccess should have cleared prior failures")
	}

	// Advancing past window expires all limits.
	advance(3 * time.Minute)
	if ok, _ := lim.Allow("10.0.0.1", "alice"); !ok {
		t.Fatalf("expected rate-limit window to expire after 3m")
	}

	// ClientIP ignores X-Forwarded-For and strips port.
	req := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
	req.RemoteAddr = "203.0.113.5:44321"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := ClientIP(req); got != "203.0.113.5" {
		t.Fatalf("ClientIP = %q, want 203.0.113.5", got)
	}

	// Concurrent -race safety and bounded eviction.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				ip := "198.51.100." + string(rune('1'+(id+i)%9))
				user := "u" + string(rune('a'+(i%26)))
				_, _ = lim.Allow(ip, user)
				lim.RecordFailure(ip, user)
				if i%7 == 0 {
					lim.RecordSuccess(ip, user)
				}
			}
		}(g)
	}
	wg.Wait()
	for i := range lim.shards {
		lim.shards[i].mu.Lock()
		n := len(lim.shards[i].entries)
		lim.shards[i].mu.Unlock()
		if n > lim.maxEntriesPerShard {
			t.Fatalf("shard %d exceeded cap: %d > %d", i, n, lim.maxEntriesPerShard)
		}
	}
}

func TestLoginRateLimiterTrustedProxiesAndRingSlotSafety(t *testing.T) {
	// 1. Trusted proxy CIDR honors rightmost untrusted X-Forwarded-For hop,
	// while untrusted peers cannot spoof X-Forwarded-For.
	proxies, err := ParseTrustedProxies("127.0.0.1/32,172.16.0.0/12")
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	lim := NewLoginRateLimiter(LoginRateLimiterConfig{
		MaxFailuresPerPair: 2,
		MaxFailuresPerIP:   10,
		MaxEntriesPerShard: 2, // tiny ring to test wrap-around safety
		TrustedProxies:     proxies,
	})

	reqProxy := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
	reqProxy.RemoteAddr = "172.18.0.5:51234"
	reqProxy.Header.Set("X-Forwarded-For", "198.51.100.10, 203.0.113.9, 127.0.0.1")
	if got := lim.ClientIP(reqProxy); got != "203.0.113.9" {
		t.Fatalf("trusted proxy ClientIP = %q, want 203.0.113.9", got)
	}

	reqSpoof := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
	reqSpoof.RemoteAddr = "198.51.100.77:51234"
	reqSpoof.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := lim.ClientIP(reqSpoof); got != "198.51.100.77" {
		t.Fatalf("untrusted peer ClientIP = %q, want 198.51.100.77", got)
	}

	// 2. Stale ring slot left by RecordSuccess must NEVER evict a re-inserted active entry.
	lim.RecordFailure("203.0.113.1", "bob")
	lim.RecordSuccess("203.0.113.1", "bob")
	// Re-insert bob (new ring slot), then fill remaining slots to wrap ring back over bob's old slot.
	lim.RecordFailure("203.0.113.1", "bob")
	lim.RecordFailure("203.0.113.1", "bob")
	if ok, _ := lim.Allow("203.0.113.1", "bob"); ok {
		t.Fatalf("bob should be rate-limited after 2 failures")
	}
	// Trigger a single wrap on bob's shard without exceeding cap of active entries.
	lim.RecordFailure("203.0.113.2", "other")
	if ok, _ := lim.Allow("203.0.113.1", "bob"); ok {
		t.Fatalf("stale ring slot prematurely evicted active rate-limit entry for bob")
	}
}
