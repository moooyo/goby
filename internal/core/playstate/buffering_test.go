package playstate

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
)

func TestBufferingPolicyNilFailSafe(t *testing.T) {
	var p *BufferingPolicy
	if got := p.Limit(); got != BufferingLimitSerial {
		t.Fatalf("nil Limit() = %d, want %d", got, BufferingLimitSerial)
	}
	if p.Settings().Enabled {
		t.Fatal("nil Enabled() = true, want false")
	}
	if err := p.Update(context.Background(), BufferingSettings{Enabled: true, MaxParallelDownloads: 4}); !errors.Is(err, ErrBufferingPolicyUnavailable) {
		t.Fatalf("nil Update() = %v, want ErrBufferingPolicyUnavailable", err)
	}
	// Close must be a safe no-op.
	p.Close()
}

func TestBufferingPolicyMemoryModeAndBusSync(t *testing.T) {
	ctx := context.Background()
	mb := bus.NewMemoryBus("test-cluster")
	defer func() { _ = mb.Close() }()

	nodeA, err := NewBufferingPolicy(ctx, nil, mb)
	if err != nil {
		t.Fatalf("NewBufferingPolicy(nodeA): %v", err)
	}
	defer nodeA.Close()

	nodeB, err := NewBufferingPolicy(ctx, nil, mb)
	if err != nil {
		t.Fatalf("NewBufferingPolicy(nodeB): %v", err)
	}
	defer nodeB.Close()

	if nodeA.Limit() != BufferingLimitParallel || !nodeA.Settings().Enabled {
		t.Fatalf("default nodeA state: Limit=%d Enabled=%v, want 4/true", nodeA.Limit(), nodeA.Settings().Enabled)
	}
	if nodeB.Limit() != BufferingLimitParallel || !nodeB.Settings().Enabled {
		t.Fatalf("default nodeB state: Limit=%d Enabled=%v, want 4/true", nodeB.Limit(), nodeB.Settings().Enabled)
	}

	if err := nodeA.Update(ctx, BufferingSettings{Enabled: false, MaxParallelDownloads: 4}); err != nil {
		t.Fatalf("nodeA.Update(false): %v", err)
	}
	if nodeA.Limit() != BufferingLimitSerial || nodeB.Limit() != BufferingLimitSerial {
		t.Fatalf("after disable: nodeA=%d nodeB=%d, want 1/1", nodeA.Limit(), nodeB.Limit())
	}

	// Out-of-order stale revision must not regress newer state.
	if err := mb.Publish(ctx, bus.TopicPlaybackBuffering, map[string]any{
		"enabled": true, "max_parallel_downloads": 2,
		"revision": 1,
	}); err != nil {
		t.Fatalf("Publish stale event: %v", err)
	}
	if nodeA.Limit() != BufferingLimitSerial || nodeB.Limit() != BufferingLimitSerial {
		t.Fatalf("stale revision regressed policy: nodeA=%d nodeB=%d, want 1/1", nodeA.Limit(), nodeB.Limit())
	}

	// Node B re-enables; Node A converges immediately.
	if err := nodeB.Update(ctx, BufferingSettings{Enabled: true, MaxParallelDownloads: 4}); err != nil {
		t.Fatalf("nodeB.Update(true): %v", err)
	}
	if nodeA.Limit() != BufferingLimitParallel || nodeB.Limit() != BufferingLimitParallel {
		t.Fatalf("after enable: nodeA=%d nodeB=%d, want 4/4", nodeA.Limit(), nodeB.Limit())
	}

	// Corrupt payload in memory mode fails safe to serial (1).
	if err := mb.Publish(ctx, bus.TopicPlaybackBuffering, map[string]any{"revision": 99}); err != nil {
		t.Fatalf("Publish corrupt payload: %v", err)
	}
	if nodeA.Limit() != BufferingLimitSerial || nodeB.Limit() != BufferingLimitSerial {
		t.Fatalf("corrupt payload did not fail safe: nodeA=%d nodeB=%d, want 1/1", nodeA.Limit(), nodeB.Limit())
	}

	// Close detaches subscription and rejects subsequent Update calls.
	nodeB.Close()
	nodeB.Close() // idempotent
	if err := nodeB.Update(ctx, BufferingSettings{Enabled: true, MaxParallelDownloads: 4}); !errors.Is(err, ErrBufferingPolicyClosed) {
		t.Fatalf("closed Update() = %v, want ErrBufferingPolicyClosed", err)
	}
	if err := nodeA.Update(ctx, BufferingSettings{Enabled: true, MaxParallelDownloads: 4}); err != nil {
		t.Fatalf("nodeA.Update(true): %v", err)
	}
	if nodeA.Limit() != BufferingLimitParallel {
		t.Fatalf("nodeA.Limit() = %d, want 4", nodeA.Limit())
	}
	if nodeB.Limit() != BufferingLimitSerial {
		t.Fatalf("closed nodeB received update unexpectedly: Limit=%d, want 1", nodeB.Limit())
	}
}

func TestBufferingPolicyStoreNoPerSegmentSQLAndEpochRefresh(t *testing.T) {
	ctx := context.Background()
	mb := bus.NewMemoryBus("node-1")
	defer func() { _ = mb.Close() }()

	var (
		mu          sync.Mutex
		dbFound     = false
		dbSettings  = defaultBufferingSettings()
		dbRev       int64
		loadErr     error
		saveErr     error
		loadCounter atomic.Int64
	)

	loadFn := func(_ context.Context) (BufferingSettings, int64, error) {
		loadCounter.Add(1)
		mu.Lock()
		defer mu.Unlock()
		if loadErr != nil {
			return BufferingSettings{}, 0, loadErr
		}
		if !dbFound {
			return defaultBufferingSettings(), 0, nil
		}
		return dbSettings, dbRev, nil
	}
	saveFn := func(_ context.Context, settings BufferingSettings) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		if saveErr != nil {
			return 0, saveErr
		}
		dbFound = true
		dbSettings = settings
		dbRev++
		return dbRev, nil
	}

	p, err := newBufferingPolicy(ctx, mb, loadFn, saveFn)
	if err != nil {
		t.Fatalf("newBufferingPolicy: %v", err)
	}
	defer p.Close()

	// Unconfigured store defaults to enabled (4).
	if p.Limit() != BufferingLimitParallel {
		t.Fatalf("unconfigured Limit() = %d, want 4", p.Limit())
	}
	loadsAfterInit := loadCounter.Load()
	if loadsAfterInit != 1 {
		t.Fatalf("initial load count = %d, want 1", loadsAfterInit)
	}

	// Repeated hot-path Limit() reads must perform zero store queries.
	for range 1000 {
		if p.Limit() != BufferingLimitParallel {
			t.Fatalf("hot-path Limit() = %d, want 4", p.Limit())
		}
	}
	if got := loadCounter.Load(); got != loadsAfterInit {
		t.Fatalf("Limit() triggered %d store queries, want 0", got-loadsAfterInit)
	}

	// Failed save leaves local state intact.
	mu.Lock()
	saveErr = errors.New("db write failed")
	mu.Unlock()
	if err := p.Update(ctx, BufferingSettings{Enabled: false, MaxParallelDownloads: 4}); err == nil {
		t.Fatal("Update expected error on save failure, got nil")
	}
	if p.Limit() != BufferingLimitParallel {
		t.Fatalf("failed Update mutated Limit() = %d, want 4", p.Limit())
	}

	// Successful save persists and updates local state.
	mu.Lock()
	saveErr = nil
	mu.Unlock()
	if err := p.Update(ctx, BufferingSettings{Enabled: false, MaxParallelDownloads: 4}); err != nil {
		t.Fatalf("Update(false): %v", err)
	}
	if p.Limit() != BufferingLimitSerial {
		t.Fatalf("Limit() after disable = %d, want 1", p.Limit())
	}

	// Direct DB change without bus event is picked up on TopicEpochReset
	// (including a lower revision such as after a backup restore).
	mu.Lock()
	dbFound = true
	dbSettings = defaultBufferingSettings()
	dbRev = 1
	mu.Unlock()
	if err := mb.Publish(ctx, bus.TopicEpochReset, bus.EpochResetPayload{
		Reason: "outbox_purged", FromSeq: 1, ToSeq: 100,
	}); err != nil {
		t.Fatalf("Publish(TopicEpochReset): %v", err)
	}
	if p.Limit() != BufferingLimitParallel {
		t.Fatalf("Limit() after TopicEpochReset = %d, want 4", p.Limit())
	}

	// TopicEpochReset load error fails safe to 1, then background retry recovers to 4.
	mu.Lock()
	loadErr = errors.New("pg temporarily unreachable")
	mu.Unlock()
	if err := mb.Publish(ctx, bus.TopicEpochReset, bus.EpochResetPayload{
		Reason: "outbox_purged", FromSeq: 100, ToSeq: 200,
	}); err != nil {
		t.Fatalf("Publish(TopicEpochReset fail): %v", err)
	}
	if p.Limit() != BufferingLimitSerial {
		t.Fatalf("Limit() on failed TopicEpochReset = %d, want 1 (fail-safe)", p.Limit())
	}

	mu.Lock()
	loadErr = nil
	dbSettings = defaultBufferingSettings()
	dbRev = 5
	mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.Limit() == BufferingLimitParallel {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p.Limit() != BufferingLimitParallel {
		t.Fatalf("policy failed to recover after PG returned: Limit() = %d, want 4", p.Limit())
	}

	// Row deletion followed by TopicEpochReset restores default enabled (4).
	if err := p.Update(ctx, BufferingSettings{Enabled: false, MaxParallelDownloads: 4}); err != nil {
		t.Fatalf("Update(false): %v", err)
	}
	if p.Limit() != BufferingLimitSerial {
		t.Fatalf("Limit() = %d, want 1", p.Limit())
	}
	mu.Lock()
	dbFound = false
	dbRev = 0
	mu.Unlock()
	if err := mb.Publish(ctx, bus.TopicEpochReset, bus.EpochResetPayload{
		Reason: "restore", FromSeq: 200, ToSeq: 201,
	}); err != nil {
		t.Fatalf("Publish(TopicEpochReset restore): %v", err)
	}
	if p.Limit() != BufferingLimitParallel {
		t.Fatalf("Limit() after missing-row epoch reset = %d, want 4", p.Limit())
	}
}

func TestBufferingPolicyInitLoadErrorCleansUpSubscription(t *testing.T) {
	ctx := context.Background()
	mb := bus.NewMemoryBus("node-err")
	defer func() { _ = mb.Close() }()

	var calls atomic.Int32
	_, err := newBufferingPolicy(ctx, mb,
		func(_ context.Context) (BufferingSettings, int64, error) {
			calls.Add(1)
			return BufferingSettings{}, 0, errors.New("connection refused")
		},
		nil,
	)
	if err == nil {
		t.Fatal("expected initialization error when initial store load fails")
	}
	before := calls.Load()
	_ = mb.Publish(ctx, bus.TopicEpochReset, bus.EpochResetPayload{Reason: "after_failed_init"})
	if calls.Load() != before {
		t.Fatalf("failed init leaked bus subscription: load called %d extra times", calls.Load()-before)
	}
}

func TestBufferingPolicyConcurrentAccessRace(t *testing.T) {
	ctx := context.Background()
	mb := bus.NewMemoryBus("race-node")
	defer func() { _ = mb.Close() }()

	var (
		mu       sync.Mutex
		settings = defaultBufferingSettings()
		rev      int64
	)
	p, err := newBufferingPolicy(ctx, mb,
		func(_ context.Context) (BufferingSettings, int64, error) {
			mu.Lock()
			defer mu.Unlock()
			return settings, rev, nil
		},
		func(_ context.Context, next BufferingSettings) (int64, error) {
			mu.Lock()
			defer mu.Unlock()
			settings = next
			rev++
			return rev, nil
		},
	)
	if err != nil {
		t.Fatalf("newBufferingPolicy: %v", err)
	}
	defer p.Close()

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 50 {
				lim := p.Limit()
				if lim != BufferingLimitSerial && lim != 2 && lim != BufferingLimitParallel {
					t.Errorf("invalid Limit() = %d", lim)
				}
				if id == 0 {
					_ = p.Update(ctx, BufferingSettings{Enabled: j%2 == 0, MaxParallelDownloads: 2 + j%2})
				} else if id == 1 && j%5 == 0 {
					_ = mb.Publish(ctx, bus.TopicEpochReset, bus.EpochResetPayload{Reason: "race"})
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestPG17BufferingPolicyDurableClusterSyncAndEpochReset(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("GOBY_PG17_TEST_URL"))
	if dbURL == "" {
		t.Skip("set GOBY_PG17_TEST_URL to run real PostgreSQL 17 buffering policy tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()

	if err := pg.Migrate(ctx, pool); err != nil {
		t.Fatalf("pg.Migrate: %v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE TABLE playback_buffering_policy, cluster_events RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE cluster_events_state SET pruned_txid = '0'::xid8, pruned_seq = 0, updated_at = now() WHERE id = 1`); err != nil {
		t.Fatalf("reset cluster_events_state: %v", err)
	}

	busA, err := bus.NewPGBusDeferred(pool, "node-a")
	if err != nil {
		t.Fatalf("NewPGBusDeferred(node-a): %v", err)
	}
	defer func() { _ = busA.Close() }()

	busB, err := bus.NewPGBusDeferred(pool, "node-b")
	if err != nil {
		t.Fatalf("NewPGBusDeferred(node-b): %v", err)
	}
	defer func() { _ = busB.Close() }()

	wmA, err := busA.CurrentWatermark(ctx)
	if err != nil {
		t.Fatalf("busA.CurrentWatermark: %v", err)
	}
	wmB, err := busB.CurrentWatermark(ctx)
	if err != nil {
		t.Fatalf("busB.CurrentWatermark: %v", err)
	}

	policyA, err := NewBufferingPolicy(ctx, pool, busA)
	if err != nil {
		t.Fatalf("NewBufferingPolicy(node-a): %v", err)
	}
	defer policyA.Close()

	policyB, err := NewBufferingPolicy(ctx, pool, busB)
	if err != nil {
		t.Fatalf("NewBufferingPolicy(node-b): %v", err)
	}
	defer policyB.Close()

	if err := busA.StartFrom(ctx, wmA); err != nil {
		t.Fatalf("busA.StartFrom: %v", err)
	}
	if err := busB.StartFrom(ctx, wmB); err != nil {
		t.Fatalf("busB.StartFrom: %v", err)
	}

	// Fresh DB defaults to enabled (4) and does not pre-insert a row.
	if policyA.Limit() != BufferingLimitParallel || policyB.Limit() != BufferingLimitParallel {
		t.Fatalf("fresh DB limits: A=%d B=%d, want 4/4", policyA.Limit(), policyB.Limit())
	}
	var rowCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM playback_buffering_policy`).Scan(&rowCount); err != nil {
		t.Fatalf("count playback_buffering_policy: %v", err)
	}
	if rowCount != 0 {
		t.Fatalf("fresh DB rowCount = %d, want 0", rowCount)
	}

	// Mutating on node A persists to PG17 and propagates to node B over PGBus.
	if err := policyA.Update(ctx, BufferingSettings{Enabled: false, MaxParallelDownloads: 3}); err != nil {
		t.Fatalf("policyA.Update(false): %v", err)
	}
	if policyA.Limit() != BufferingLimitSerial {
		t.Fatalf("policyA.Limit() = %d, want 1", policyA.Limit())
	}

	waitForLimit := func(p *BufferingPolicy, want int, label string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if p.Limit() == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s did not converge to Limit()=%d (got %d)", label, want, p.Limit())
	}
	waitForLimit(policyB, BufferingLimitSerial, "node-b after disable")

	// Cold restart reads persisted disabled setting from PG17.
	coldRestart, err := NewBufferingPolicy(ctx, pool, nil)
	if err != nil {
		t.Fatalf("NewBufferingPolicy(coldRestart): %v", err)
	}
	defer coldRestart.Close()
	if coldRestart.Settings().MaxParallelDownloads != 3 || coldRestart.Limit() != BufferingLimitSerial {
		t.Fatalf("coldRestart.Limit() = %d, want 1", coldRestart.Limit())
	}

	// Direct DB update + TopicEpochReset forces authoritative reload from PG17.
	if _, err := pool.Exec(ctx, `
		UPDATE playback_buffering_policy
		SET parallel_downloads_enabled = TRUE, revision = revision + 1, updated_at = now()
		WHERE id = 1
	`); err != nil {
		t.Fatalf("direct SQL update: %v", err)
	}
	if err := busB.Publish(ctx, bus.TopicEpochReset, bus.EpochResetPayload{
		Reason: "pg17_test_reset", FromSeq: 1, ToSeq: 2,
	}); err != nil {
		t.Fatalf("Publish(TopicEpochReset): %v", err)
	}
	waitForLimit(policyB, 3, "node-b after TopicEpochReset")
	if err := policyB.Update(ctx, BufferingSettings{Enabled: true, MaxParallelDownloads: 2}); err != nil {
		t.Fatal(err)
	}
	waitForLimit(policyA, 2, "node-a after lowering maximum")
	if err := coldRestart.Reload(ctx); err != nil || coldRestart.Limit() != 2 {
		t.Fatalf("persisted maximum: %v, err=%v", coldRestart.Settings(), err)
	}
}
