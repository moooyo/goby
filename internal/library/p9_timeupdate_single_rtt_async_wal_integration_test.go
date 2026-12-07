package library

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
)

func TestP9TokenTimeUpdateSingleRTTAsyncWALAndReversion(t *testing.T) {
	ctx, fixturePool, store, owner, ids := playSessionFixture(t, 1)
	const rawToken = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" // 43-char base64url (32 zero bytes)
	digest, ok := identity.EmbyTokenDigest(rawToken)
	if !ok {
		t.Fatalf("expected valid 32-byte base64url token")
	}
	if _, err := fixturePool.Exec(ctx, `UPDATE sessions SET token_hash = $1, last_seen_at = clock_timestamp() WHERE id = $2`, digest[:], owner.SessionID); err != nil {
		t.Fatalf("assign session token digest: %v", err)
	}

	// Use a 1-connection traced pool so we can verify both exact query count
	// AND that synchronous_commit reverts to "on" on the same physical backend.
	tracer := &sqlRecordTracer{}
	cfg := fixturePool.Config()
	cfg.MaxConns = 1
	cfg.MinConns = 1
	cfg.ConnConfig.Tracer = tracer
	singlePool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create single-conn traced pool: %v", err)
	}
	libraryIntegrationPoolCleanup(t, singlePool)
	store.pool = singlePool
	t.Cleanup(func() { store.pool = fixturePool })

	// Explicitly ensure session default synchronous_commit is 'on' on this connection.
	if _, err := singlePool.Exec(ctx, `SET synchronous_commit = 'on'`); err != nil {
		t.Fatalf("set baseline synchronous_commit: %v", err)
	}

	prepared := playSessionPrepare(t, ctx, store, owner, ids[0], "")
	started, _, err := store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        ids[0],
		MediaSourceID: media.SourceID(ids[0]),
		Event:         "Started",
		PositionTicks: playSessionPosition(30 * media.TicksPerSecond),
	})
	if err != nil {
		t.Fatalf("start playback: %v", err)
	}

	// 1. Coalesced (<15s) token fast path: 1 SQL query total, CoalescedUserData=true.
	tracer.reset()
	tracer.enabled.Store(true)
	play, data, policy, handled, err := store.ReportTokenTimeUpdateFastPath(ctx, digest, "127.0.0.1", "", PlaybackReport{
		PlaySessionID: started.ID,
		ItemID:        ids[0],
		MediaSourceID: media.SourceID(ids[0]),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(35 * media.TicksPerSecond),
	})
	tracer.enabled.Store(false)
	if err != nil || !handled {
		t.Fatalf("coalesced token fast path failed: handled=%v err=%v", handled, err)
	}
	if !play.CoalescedUserData || play.PositionTicks != 35*media.TicksPerSecond || data.PlaybackPositionTicks != 30*media.TicksPerSecond || len(policy) == 0 {
		t.Fatalf("unexpected coalesced token result: play=%+v data=%+v policyLen=%d", play, data, len(policy))
	}
	if got := len(tracer.snapshot()); got != 1 {
		t.Fatalf("expected 1 SQL statement for auth+write coalesced TimeUpdate, got %d", got)
	}

	// Verify transaction-local synchronous_commit=off did NOT leak onto the connection!
	var syncMode string
	if err := singlePool.QueryRow(ctx, `SHOW synchronous_commit`).Scan(&syncMode); err != nil {
		t.Fatalf("check synchronous_commit after coalesced update: %v", err)
	}
	if syncMode != "on" {
		t.Fatalf("synchronous_commit leaked onto session: got %q, want %q", syncMode, "on")
	}

	// 2. Steady-state >=15s flush on token fast path: still 1 SQL statement, persists user_item_data.
	tracer.reset()
	tracer.enabled.Store(true)
	flushed, flushData, _, handled, err := store.ReportTokenTimeUpdateFastPath(ctx, digest, "127.0.0.1", "", PlaybackReport{
		PlaySessionID: started.ID,
		ItemID:        ids[0],
		MediaSourceID: media.SourceID(ids[0]),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(55 * media.TicksPerSecond),
	})
	tracer.enabled.Store(false)
	if err != nil || !handled {
		t.Fatalf("flush token fast path failed: handled=%v err=%v", handled, err)
	}
	if flushed.CoalescedUserData || flushData.PlaybackPositionTicks != 55*media.TicksPerSecond {
		t.Fatalf("expected flush to persist 55s with CoalescedUserData=false, got coalesced=%v pos=%d", flushed.CoalescedUserData, flushData.PlaybackPositionTicks)
	}
	if got := len(tracer.snapshot()); got != 1 {
		t.Fatalf("expected 1 SQL statement for auth+write flush TimeUpdate, got %d", got)
	}
	if err := singlePool.QueryRow(ctx, `SHOW synchronous_commit`).Scan(&syncMode); err != nil {
		t.Fatalf("check synchronous_commit after flush update: %v", err)
	}
	if syncMode != "on" {
		t.Fatalf("synchronous_commit leaked onto session after flush: got %q, want %q", syncMode, "on")
	}

	// 2b. Users updated via UpdateManagedUser carry IsAdministrator and IsDisabled
	//     mirror keys inside users.policy; raw-SQL policy update immediately
	//     invalidates the epoch cache (revalidating in <=2 statements), and the
	//     following steady-state heartbeat hits the 1-statement epoch fast path.
	if _, err := singlePool.Exec(ctx, `UPDATE users SET policy = COALESCE(policy, '{}'::jsonb) || '{"IsAdministrator":false,"IsDisabled":false,"EnablePlaybackRemuxing":false}'::jsonb WHERE id = $1`, owner.UserID); err != nil {
		t.Fatalf("inject managed policy mirror keys: %v", err)
	}
	tracer.reset()
	tracer.enabled.Store(true)
	_, _, _, handled, err = store.ReportTokenTimeUpdateFastPath(ctx, digest, "127.0.0.1", "", PlaybackReport{
		PlaySessionID: started.ID,
		ItemID:        ids[0],
		MediaSourceID: media.SourceID(ids[0]),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(56 * media.TicksPerSecond),
	})
	tracer.enabled.Store(false)
	if err != nil || !handled {
		t.Fatalf("managed-policy user with IsAdministrator/IsDisabled keys missed fast path: handled=%v err=%v", handled, err)
	}
	if got := len(tracer.snapshot()); got < 1 || got > 2 {
		t.Fatalf("expected 1-2 SQL statements on post-mutation revalidation for managed-policy user, got %d", got)
	}
	tracer.reset()
	tracer.enabled.Store(true)
	_, _, _, handled, err = store.ReportTokenTimeUpdateFastPath(ctx, digest, "127.0.0.1", "", PlaybackReport{
		PlaySessionID: started.ID,
		ItemID:        ids[0],
		MediaSourceID: media.SourceID(ids[0]),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(57 * media.TicksPerSecond),
	})
	tracer.enabled.Store(false)
	if err != nil || !handled {
		t.Fatalf("steady-state managed-policy user missed fast path: handled=%v err=%v", handled, err)
	}
	if got := len(tracer.snapshot()); got != 1 {
		t.Fatalf("expected 1 SQL statement for steady-state managed-policy user, got %d", got)
	}

	// 3. Mismatched SessionID and revoked session must fall back; stale last_seen_at
	//    stays on the 1-statement fast path and flags SessionTouchDue for async touch.
	_, _, _, handled, err = store.ReportTokenTimeUpdateFastPath(ctx, digest, "127.0.0.1", "wrong-session", PlaybackReport{
		PlaySessionID: started.ID, ItemID: ids[0], Event: "Progress", EventName: "TimeUpdate", PositionTicks: playSessionPosition(56 * media.TicksPerSecond),
	})
	if err != nil || handled {
		t.Fatalf("mismatched SessionID must fall back: handled=%v err=%v", handled, err)
	}
	if _, err := singlePool.Exec(ctx, `UPDATE sessions SET last_seen_at = clock_timestamp() - interval '20 seconds' WHERE id = $1`, owner.SessionID); err != nil {
		t.Fatalf("age last_seen_at: %v", err)
	}
	store.timeUpdateHot.mu.Lock()
	clear(store.timeUpdateHot.entries)
	store.timeUpdateHot.mu.Unlock()
	stalePlay, _, _, handled, err := store.ReportTokenTimeUpdateFastPath(ctx, digest, "127.0.0.1", "", PlaybackReport{
		PlaySessionID: started.ID, ItemID: ids[0], Event: "Progress", EventName: "TimeUpdate", PositionTicks: playSessionPosition(57 * media.TicksPerSecond),
	})
	if err != nil || !handled || !stalePlay.SessionTouchDue {
		t.Fatalf("stale last_seen_at must stay on fast path with SessionTouchDue=true: handled=%v touchDue=%v err=%v", handled, stalePlay.SessionTouchDue, err)
	}
	if _, err := singlePool.Exec(ctx, `UPDATE sessions SET revoked_at = clock_timestamp() WHERE id = $1`, owner.SessionID); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	_, _, _, handled, err = store.ReportTokenTimeUpdateFastPath(ctx, digest, "127.0.0.1", "", PlaybackReport{
		PlaySessionID: started.ID, ItemID: ids[0], Event: "Progress", EventName: "TimeUpdate", PositionTicks: playSessionPosition(58 * media.TicksPerSecond),
	})
	if err != nil || handled {
		t.Fatalf("revoked session must fall back: handled=%v err=%v", handled, err)
	}
}
