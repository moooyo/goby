package identity_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
)

func TestEmbyResolveCacheHitsEpochAndInvalidatesLinearizably(t *testing.T) {
	ctx, pool, _ := identityTestStore(t)
	tracer := &p10QueryCounter{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create traced pool: %v", err)
	}
	t.Cleanup(tracedPool.Close)

	store := identity.New(tracedPool)
	admin := bootstrapTestAdmin(t, ctx, store)
	client := identity.Client{Name: "Web", Device: "Browser", DeviceID: "emby-cache-dev", Version: "1.0"}
	creds, err := store.Authenticate(ctx, admin.Name, "administrator-password", client, "emby")
	if err != nil {
		t.Fatalf("authenticate emby: %v", err)
	}

	// First two resolves establish the linearizable two-observation auth_epoch
	// watermark and populate the cache.
	first, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1")
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if _, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1"); err != nil {
		t.Fatalf("second resolve (promote): %v", err)
	}

	// Third resolve must hit the epoch-only sequence check (no CTE/table join).
	tracer.reset()
	tracer.enabled.Store(true)
	second, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1")
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if second.SessionID != first.SessionID || second.User.ID != first.User.ID || second.Client != first.Client || !second.ExpiresAt.Equal(first.ExpiresAt) {
		t.Fatalf("cached principal mismatch: got %+v want %+v", second, first)
	}
	if tracer.count() != 1 {
		t.Fatalf("expected 1 epoch query on cache hit, got %d", tracer.count())
	}
	tracer.mu.Lock()
	hitSQL := tracer.queries[0]
	tracer.mu.Unlock()
	if !strings.Contains(hitSQL, "runtime_invalidation_epochs_auth_epoch_seq") || strings.Contains(hitSQL, "FROM sessions") {
		t.Fatalf("expected sequence-only auth_epoch check on hit, got SQL: %s", hitSQL)
	}

	// Mutating returned policy slice must not corrupt cached principal.
	if len(second.User.Policy) > 0 {
		second.User.Policy[0] = 'X'
	}
	third, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1")
	if err != nil {
		t.Fatalf("third resolve: %v", err)
	}
	if string(third.User.Policy) != string(first.User.Policy) {
		t.Fatalf("caller mutation leaked into cached principal policy: got %q want %q", third.User.Policy, first.User.Policy)
	}

	// Concurrent resolves must coalesce auth_epoch sequence reads.
	tracer.reset()
	tracer.enabled.Store(true)
	const workers = 24
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 4 {
				p, resolveErr := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1")
				if resolveErr != nil {
					errs <- resolveErr
					return
				}
				if p.SessionID != first.SessionID {
					errs <- errors.New("session id mismatch")
					return
				}
			}
		}()
	}
	wg.Wait()
	tracer.enabled.Store(false)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent resolve failed: %v", err)
	}
	if got := tracer.count(); got >= workers*4 {
		t.Fatalf("expected coalesced auth_epoch queries (< %d), got %d", workers*4, got)
	}

	// TouchClientSessionFromAddress must advance cached LastSeenAt.
	past := time.Now().Add(-30 * time.Second).UTC()
	if _, err := pool.Exec(ctx, `UPDATE sessions SET last_seen_at = $1 WHERE id = $2`, past, first.SessionID); err != nil {
		t.Fatalf("backdate session last_seen_at: %v", err)
	}
	if err := store.TouchClientSessionFromAddress(ctx, first, "127.0.0.1"); err != nil {
		t.Fatalf("touch session: %v", err)
	}
	afterTouch, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1")
	if err != nil {
		t.Fatalf("resolve after touch: %v", err)
	}
	if !afterTouch.LastSeenAt.After(past) {
		t.Fatalf("cached LastSeenAt was not advanced after touch: %v <= %v", afterTouch.LastSeenAt, past)
	}

	// Device rename bumps auth_epoch and must immediately appear on next resolve.
	if _, err := pool.Exec(ctx, `UPDATE devices SET custom_name = 'Renamed Living Room' WHERE id = (SELECT device_registry_id FROM sessions WHERE id = $1)`, first.SessionID); err != nil {
		t.Fatalf("rename device: %v", err)
	}
	renamed, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1")
	if err != nil {
		t.Fatalf("resolve after rename: %v", err)
	}
	if renamed.Client.Device != "Renamed Living Room" {
		t.Fatalf("expected renamed device immediately after commit, got %q", renamed.Client.Device)
	}

	// Policy lockout bumps auth_epoch and must immediately reject.
	if _, err := pool.Exec(ctx, `UPDATE users SET policy = '{"LockedOutDate":1}'::jsonb WHERE id = $1`, admin.ID); err != nil {
		t.Fatalf("lock out user: %v", err)
	}
	if _, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1"); !errors.Is(err, identity.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after lockout, got %v", err)
	}

	// Restoring policy allows login again; revoking session must immediately reject.
	if _, err := pool.Exec(ctx, `UPDATE users SET policy = '{}'::jsonb WHERE id = $1`, admin.ID); err != nil {
		t.Fatalf("restore user policy: %v", err)
	}
	if _, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1"); err != nil {
		t.Fatalf("resolve after restore: %v", err)
	}
	if err := store.Revoke(ctx, creds.Token); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	if _, err := store.ResolveEmbyForClientWithPeer(ctx, creds.Token, client, "127.0.0.1"); !errors.Is(err, identity.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after revoke, got %v", err)
	}
}
