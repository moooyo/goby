package identity_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
)

type p10QueryCounter struct {
	enabled atomic.Bool
	mu      sync.Mutex
	queries []string
}

func (c *p10QueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if c.enabled.Load() {
		c.mu.Lock()
		c.queries = append(c.queries, data.SQL)
		c.mu.Unlock()
	}
	return ctx
}

func (c *p10QueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *p10QueryCounter) reset() {
	c.mu.Lock()
	c.queries = c.queries[:0]
	c.mu.Unlock()
}

func (c *p10QueryCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queries)
}

func TestP10TouchClientSessionFastPathSingleQueryAndSyncCommitReversion(t *testing.T) {
	ctx, pool, _ := identityTestStore(t)
	tracer := &p10QueryCounter{}
	cfg := pool.Config()
	cfg.MaxConns = 1
	cfg.MinConns = 1
	cfg.ConnConfig.Tracer = tracer
	singlePool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create single-conn pool: %v", err)
	}
	t.Cleanup(singlePool.Close)
	if _, err := singlePool.Exec(ctx, `SET synchronous_commit = 'on'`); err != nil {
		t.Fatalf("set baseline synchronous_commit: %v", err)
	}

	store := identity.New(singlePool)
	admin := bootstrapTestAdmin(t, ctx, store)
	client := identity.Client{Name: "Web", Device: "Browser", DeviceID: "p10-touch-dev", Version: "1.0"}
	creds, err := store.Authenticate(ctx, admin.Name, "administrator-password", client, "emby")
	if err != nil {
		t.Fatalf("authenticate emby: %v", err)
	}
	resolved, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1")
	if err != nil {
		t.Fatalf("resolve emby: %v", err)
	}

	// Backdate last_seen_at so TouchClientSessionFromAddress must actually update
	// sessions, devices, and user_activity.
	past := time.Now().Add(-30 * time.Second).UTC()
	if _, err := singlePool.Exec(ctx, `UPDATE sessions SET last_seen_at = $1 WHERE id = $2`, past, resolved.SessionID); err != nil {
		t.Fatalf("backdate session last_seen_at: %v", err)
	}
	if _, err := singlePool.Exec(ctx, `UPDATE devices SET last_seen_at = $1`, past); err != nil {
		t.Fatalf("backdate device last_seen_at: %v", err)
	}
	if _, err := singlePool.Exec(ctx, `UPDATE user_activity SET last_login_at = $1, last_activity_at = $1 WHERE user_id = $2`, past, resolved.User.ID); err != nil {
		t.Fatalf("backdate user_activity: %v", err)
	}

	tracer.reset()
	tracer.enabled.Store(true)
	if err := store.TouchClientSessionFromAddress(ctx, resolved, "127.0.0.1"); err != nil {
		t.Fatalf("TouchClientSessionFromAddress fast path failed: %v", err)
	}
	tracer.enabled.Store(false)
	if got := tracer.count(); got != 1 {
		t.Fatalf("expected 1 SQL statement on TouchClientSessionFromAddress fast path, got %d", got)
	}

	// Verify sessions, devices, and user_activity were all updated AND synchronous_commit reverted to "on".
	var sessSeen, devSeen, actSeen time.Time
	var devIP, syncMode string
	if err := singlePool.QueryRow(ctx, `SELECT last_seen_at FROM sessions WHERE id = $1`, resolved.SessionID).Scan(&sessSeen); err != nil {
		t.Fatalf("read session last_seen_at: %v", err)
	}
	if err := singlePool.QueryRow(ctx, `SELECT d.last_seen_at, d.ip_address FROM devices d JOIN sessions s ON s.device_registry_id = d.id WHERE s.id = $1`, resolved.SessionID).Scan(&devSeen, &devIP); err != nil {
		t.Fatalf("read device last_seen_at: %v", err)
	}
	if err := singlePool.QueryRow(ctx, `SELECT last_activity_at FROM user_activity WHERE user_id = $1`, resolved.User.ID).Scan(&actSeen); err != nil {
		t.Fatalf("read user_activity: %v", err)
	}
	if err := singlePool.QueryRow(ctx, `SHOW synchronous_commit`).Scan(&syncMode); err != nil {
		t.Fatalf("read synchronous_commit: %v", err)
	}
	if !sessSeen.After(past) || !devSeen.After(past) || !actSeen.After(past) || devIP != "127.0.0.1" {
		t.Fatalf("expected all presence rows updated: sess=%v dev=%v act=%v ip=%q (past=%v)", sessSeen, devSeen, actSeen, devIP, past)
	}
	if syncMode != "on" {
		t.Fatalf("synchronous_commit leaked onto session: got %q, want on", syncMode)
	}

	// Revoking the session must fall back and return ErrUnauthorized.
	if _, err := singlePool.Exec(ctx, `UPDATE sessions SET revoked_at = clock_timestamp() WHERE id = $1`, resolved.SessionID); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	if err := store.TouchClientSessionFromAddress(ctx, resolved, "127.0.0.1"); err != identity.ErrUnauthorized {
		t.Fatalf("expected ErrUnauthorized after revocation, got %v", err)
	}
}

func TestP10TouchClientSessionsBatchSingleQuery(t *testing.T) {
	ctx, pool, _ := identityTestStore(t)
	tracer := &p10QueryCounter{}
	cfg := pool.Config()
	cfg.MaxConns = 1
	cfg.MinConns = 1
	cfg.ConnConfig.Tracer = tracer
	singlePool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create single-conn pool: %v", err)
	}
	t.Cleanup(singlePool.Close)
	if _, err := singlePool.Exec(ctx, `SET synchronous_commit = 'on'`); err != nil {
		t.Fatalf("set baseline synchronous_commit: %v", err)
	}

	store := identity.New(singlePool)
	admin := bootstrapTestAdmin(t, ctx, store)
	var batch []identity.ClientSessionTouch
	for _, devID := range []string{"p10-batch-dev-1", "p10-batch-dev-2", "p10-batch-dev-3"} {
		client := identity.Client{Name: "Web", Device: "Browser", DeviceID: devID, Version: "1.0"}
		creds, err := store.Authenticate(ctx, admin.Name, "administrator-password", client, "emby")
		if err != nil {
			t.Fatalf("authenticate emby %s: %v", devID, err)
		}
		resolved, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1")
		if err != nil {
			t.Fatalf("resolve emby %s: %v", devID, err)
		}
		batch = append(batch, identity.ClientSessionTouch{Principal: resolved, PeerIP: "127.0.0.1"})
	}

	past := time.Now().Add(-30 * time.Second).UTC()
	if _, err := singlePool.Exec(ctx, `UPDATE sessions SET last_seen_at = $1`, past); err != nil {
		t.Fatalf("backdate sessions: %v", err)
	}
	if _, err := singlePool.Exec(ctx, `UPDATE devices SET last_seen_at = $1`, past); err != nil {
		t.Fatalf("backdate devices: %v", err)
	}
	if _, err := singlePool.Exec(ctx, `UPDATE user_activity SET last_login_at = $1, last_activity_at = $1 WHERE user_id = $2`, past, admin.ID); err != nil {
		t.Fatalf("backdate user_activity: %v", err)
	}

	tracer.reset()
	tracer.enabled.Store(true)
	if err := store.TouchClientSessionsBatch(ctx, batch); err != nil {
		t.Fatalf("TouchClientSessionsBatch failed: %v", err)
	}
	tracer.enabled.Store(false)
	if got := tracer.count(); got != 1 {
		t.Fatalf("expected 1 bulk SQL statement for 3 sessions, got %d", got)
	}

	for _, item := range batch {
		var seen time.Time
		if err := singlePool.QueryRow(ctx, `SELECT last_seen_at FROM sessions WHERE id = $1`, item.Principal.SessionID).Scan(&seen); err != nil {
			t.Fatalf("read session %s: %v", item.Principal.SessionID, err)
		}
		if !seen.After(past) {
			t.Fatalf("session %s last_seen_at was not updated: %v <= %v", item.Principal.SessionID, seen, past)
		}
	}
	var syncMode string
	if err := singlePool.QueryRow(ctx, `SHOW synchronous_commit`).Scan(&syncMode); err != nil {
		t.Fatalf("read synchronous_commit: %v", err)
	}
	if syncMode != "on" {
		t.Fatalf("synchronous_commit leaked onto session: got %q, want on", syncMode)
	}
}
