package playstate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestSingleInstanceAdmissionDedupAndConcurrencyCap(t *testing.T) {
	ctx := context.Background()
	svc := NewService(nil, Config{NodeID: "single-1", FlushInterval: time.Hour, ActiveTTL: 30 * time.Second})
	now := time.Unix(1_700_000_000, 0).UTC()

	a, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, AuthSessionID: 100, ItemID: 42, AssetID: 500,
		LogicalDurationMS: 100_000, CreateOpID: "op-a", MaxActiveSessions: 2, Now: now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback A: %v", err)
	}

	// Retrying CreateOpID must deduplicate and not consume a second slot.
	aRetry, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, AuthSessionID: 100, ItemID: 42, AssetID: 500,
		LogicalDurationMS: 100_000, CreateOpID: "op-a", MaxActiveSessions: 2, Now: now,
	})
	if err != nil || !aRetry.Deduplicated || aRetry.PlaybackID != a.PlaybackID {
		t.Fatalf("CreateOpID retry = (%+v, %v), want deduplicated %d", aRetry, err, a.PlaybackID)
	}

	// Second tab consumes slot 2.
	b, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, AuthSessionID: 100, ItemID: 43, AssetID: 501,
		LogicalDurationMS: 100_000, CreateOpID: "op-b", MaxActiveSessions: 2, Now: now,
	})
	if err != nil || b.PlaybackID == a.PlaybackID {
		t.Fatalf("AdmitPlayback B = (%+v, %v)", b, err)
	}

	// Third tab hits MaxActiveSessions=2.
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, AuthSessionID: 100, ItemID: 44, AssetID: 502,
		LogicalDurationMS: 100_000, CreateOpID: "op-c", MaxActiveSessions: 2, Now: now,
	}); !errors.Is(err, ErrConcurrencyLimit) {
		t.Fatalf("AdmitPlayback C err = %v, want ErrConcurrencyLimit", err)
	}

	// Renegotiation renews existing slot without hitting cap.
	reneg, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID: a.PlaybackID, Renegotiate: true, UserID: 7, AuthSessionID: 100, ItemID: 42,
		IntentRevision: 2, MaxActiveSessions: 2, Now: now.Add(5 * time.Second),
	})
	if err != nil || !reneg.Renegotiated || reneg.PlanRevision != 2 || reneg.IntentRevision != 2 {
		t.Fatalf("Renegotiate A = (%+v, %v)", reneg, err)
	}
}

func TestSupersededPresenterCannotOverwriteNewerProgressOrStop(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "")
	store := NewPGStore(pool)
	svc := NewService(store, Config{NodeID: "single-1", FlushInterval: time.Hour})
	now := time.Unix(1_700_000_000, 0).UTC()

	tabA, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, AuthSessionID: 10, ItemID: 42, LogicalDurationMS: 100_000, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	tabB, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, AuthSessionID: 11, ItemID: 42, LogicalDurationMS: 100_000, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Tab A presents at 20s, then Tab B takes over at 55s.
	if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: tabA.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		EventSeq: 1, IntentRevision: 1, PlanRevision: 1, PositionMS: 20_000, Presented: true, Now: now.Add(time.Second),
	}); !res.Accepted {
		t.Fatalf("tabA progress: %+v", res)
	}
	if _, err := svc.ConfirmPlaybackPresented(ctx, ConfirmPresentedRequest{
		PlaybackID: tabB.PlaybackID, AuthSessionID: 11, UserID: 7, ItemID: 42,
		IntentRevision: 1, PlanRevision: 1, PositionMS: 55_000, Now: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("tabB ConfirmPlaybackPresented: %v", err)
	}
	if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: tabB.PlaybackID, AuthSessionID: 11, UserID: 7, ItemID: 42,
		EventSeq: 1, IntentRevision: 1, PlanRevision: 1, PositionMS: 55_000, Presented: true, Now: now.Add(3 * time.Second),
	}); !res.Accepted {
		t.Fatalf("tabB progress: %+v", res)
	}
	if err := svc.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// Late stop from superseded Tab A must NOT overwrite Tab B's 55s resume position.
	if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: tabA.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		EventSeq: 2, IntentRevision: 1, PlanRevision: 1, PositionMS: 22_000,
		Reason: StopReasonNormal, TerminalOpID: "stop-a", Now: now.Add(4 * time.Second),
	}); err != nil {
		t.Fatalf("tabA StopPlayback: %v", err)
	}
	st, ok, err := store.Get(ctx, 7, 42)
	if err != nil || !ok || st.PositionMS != 55_000 || st.ActivePlaybackID != tabB.PlaybackID {
		t.Fatalf("superseded tabA overwrote tabB state: st=%+v ok=%v err=%v", st, ok, err)
	}
}

func TestShutdownFlushAndPostRestartResumeAndIdempotentStop(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 9, "", "")
	pgtest.SeedItem(t, pool, 99, 1, "movie", "")
	store := NewPGStore(pool)
	now := time.Unix(1_700_000_000, 0).UTC()

	// Process 1: admit, present, heartbeat, then gracefully Stop() (must flush dirty progress).
	svc1 := NewService(store, Config{NodeID: "single-1", FlushInterval: time.Hour})
	svc1.Start(ctx)
	admitted, err := svc1.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 9, AuthSessionID: 20, ItemID: 99, LogicalDurationMS: 100_000, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := svc1.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admitted.PlaybackID, AuthSessionID: 20, UserID: 9, ItemID: 99,
		EventSeq: 1, IntentRevision: 1, PlanRevision: 1, PositionMS: 33_000, Presented: true, Now: now.Add(time.Second),
	}); !res.Accepted {
		t.Fatalf("svc1 progress: %+v", res)
	}
	svc1.Stop()

	st, ok, err := store.Get(ctx, 9, 99)
	if err != nil || !ok || st.PositionMS != 33_000 || st.ActivePlaybackID != admitted.PlaybackID {
		t.Fatalf("shutdown flush missed dirty progress: st=%+v ok=%v err=%v", st, ok, err)
	}

	// Process 2 (fresh empty memory after restart): client heartbeat resumes seamlessly!
	svc2 := NewService(store, Config{NodeID: "single-1", FlushInterval: time.Hour})
	res := svc2.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admitted.PlaybackID, AuthSessionID: 20, UserID: 9, ItemID: 99,
		EventSeq: 2, IntentRevision: 1, PlanRevision: 1, PositionMS: 44_000, Presented: true, Now: now.Add(10 * time.Second),
	})
	if !res.Accepted {
		t.Fatalf("post-restart heartbeat rejected: %+v", res)
	}

	// Stop completes (>= 90%), increments play_count to 1, records last_playback_id.
	stopReq := StopPlaybackRequest{
		PlaybackID: admitted.PlaybackID, AuthSessionID: 20, UserID: 9, ItemID: 99,
		EventSeq: 3, IntentRevision: 1, PlanRevision: 1, PositionMS: 95_000, LogicalDurationMS: 100_000,
		Reason: StopReasonNormal, TerminalOpID: "stop-99", Now: now.Add(20 * time.Second),
	}
	r1, err := svc2.StopPlayback(ctx, stopReq)
	if err != nil || r1.Deduplicated || !r1.State.Watched || r1.State.PlayCount != 1 {
		t.Fatalf("first stop = (%+v, %v)", r1, err)
	}

	// Process 3 (another restart): replayed stop for same PlaybackID is idempotent via user_item_state.last_playback_id!
	svc3 := NewService(store, Config{NodeID: "single-1", FlushInterval: time.Hour})
	r2, err := svc3.StopPlayback(ctx, stopReq)
	if err != nil || !r2.Deduplicated || r2.State.PlayCount != 1 {
		t.Fatalf("cross-restart replay stop = (%+v, %v), want deduplicated PlayCount=1", r2, err)
	}

	// Post-terminal progress after restart is rejected with RejectPostTerminal.
	postTerm := svc3.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admitted.PlaybackID, AuthSessionID: 20, UserID: 9, ItemID: 99,
		EventSeq: 4, IntentRevision: 1, PlanRevision: 1, PositionMS: 12_000, Presented: true, Now: now.Add(25 * time.Second),
	})
	if postTerm.Accepted || postTerm.RejectReason != RejectPostTerminal {
		t.Fatalf("post-restart terminal progress = %+v, want RejectPostTerminal", postTerm)
	}
}

func TestPGStoreSQLUsesUserItemStateWithoutLeaseOrReceiptTables(t *testing.T) {
	for name, q := range map[string]string{
		"pgUpsertProgressBatchSQL":    pgUpsertProgressBatchSQL,
		"pgRecordStoppedCompletedSQL": pgRecordStoppedCompletedSQL,
		"pgRecordStoppedProgressSQL":  pgRecordStoppedProgressSQL,
		"pgSetWatchedTrueSQL":         pgSetWatchedTrueSQL,
		"pgSetWatchedFalseSQL":        pgSetWatchedFalseSQL,
		"pgSetFavoriteStateSQL":       pgSetFavoriteStateSQL,
	} {
		if strings.Contains(q, "playback_active_leases") || strings.Contains(q, "playback_terminal_receipts") {
			t.Errorf("%s still references removed lease/receipt table:\n%s", name, q)
		}
	}
	if !strings.Contains(pgUpsertProgressBatchSQL, "active_playback_id") ||
		!strings.Contains(pgUpsertProgressBatchSQL, "last_playback_id") ||
		!strings.Contains(pgUpsertProgressBatchSQL, "WHERE NOT (EXCLUDED.active_playback_id > 0 AND user_item_state.last_playback_id = EXCLUDED.active_playback_id)") {
		t.Fatalf("pgUpsertProgressBatchSQL missing active_playback_id/last_playback_id fencing or no-op WHERE guard:\n%s", pgUpsertProgressBatchSQL)
	}
}

func TestTerminalRingBoundedNoLeakAndFIFO(t *testing.T) {
	ring := newRingBuf[int64](4, 64)
	for i := int64(1); i <= 4; i++ {
		if evicted, ok := ring.push(i); ok || evicted != 0 {
			t.Fatalf("push(%d) unexpectedly evicted %d", i, evicted)
		}
	}
	for i := int64(5); i <= 20; i++ {
		evicted, ok := ring.push(i)
		if !ok || evicted != i-4 {
			t.Fatalf("push(%d) evicted=(%d,%v), want (%d,true)", i, evicted, ok, i-4)
		}
		if cap(ring.buf) > 4 {
			t.Fatalf("ring backing array grew beyond cap 4: cap=%d", cap(ring.buf))
		}
	}

	svc := NewService(nil, Config{NodeID: "ring-svc"})
	for i := range svc.activeShards {
		if svc.activeShards[i].active != nil || svc.pidShards[i].terminalSet != nil {
			t.Fatalf("shard %d maps must be lazily initialized on first write", i)
		}
	}
	// Configure shard 0 ring cap=3 and pick 5 playback IDs that all hash to shard 0.
	svc.pidShards[0].terminalRing = newRingBuf[int64](3, 64)
	var ids []int64
	for cand := int64(1); len(ids) < 5; cand++ {
		if overlayShardIndex(cand) == 0 {
			ids = append(ids, cand)
		}
	}
	for i, pid := range ids {
		svc.recordTerminalReceipt(TerminalReceipt{
			PlaybackID:   pid,
			UserID:       10,
			ItemID:       20,
			TerminalOpID: fmt.Sprintf("op-%d", i+1),
		})
	}
	if svc.IsPlaybackTerminal(ids[0]) || svc.IsPlaybackTerminal(ids[1]) {
		t.Fatal("expected oldest terminal receipts 1 and 2 to be evicted")
	}
	for _, id := range ids[2:] {
		if !svc.IsPlaybackTerminal(id) {
			t.Fatalf("expected receipt %d to remain tracked", id)
		}
	}
	opsLen := svc.terminalOpsCount()
	if opsLen != 3 {
		t.Fatalf("terminalOps len = %d, want 3", opsLen)
	}
}

func TestShardedActiveSessionsConcurrencyMismatchAndLazyExpiry(t *testing.T) {
	ctx := context.Background()
	svc := NewService(nil, Config{NodeID: "sharded", FlushInterval: time.Hour, ActiveTTL: 30 * time.Second})
	now := time.Unix(1_700_000_000, 0).UTC()

	// Concurrent admissions, confirmations, heartbeats, and stops across 128 users (all 64 shards).
	const users = 128
	var wg sync.WaitGroup
	errCh := make(chan error, users)
	for u := int64(1); u <= users; u++ {
		wg.Add(1)
		go func(uid int64) {
			defer wg.Done()
			adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
				UserID: uid, AuthSessionID: uid * 10, ItemID: uid + 1000,
				MaxActiveSessions: 2, Now: now,
			})
			if err != nil {
				errCh <- fmt.Errorf("admit u=%d: %w", uid, err)
				return
			}
			if _, err := svc.ConfirmPlaybackPresented(ctx, ConfirmPresentedRequest{
				PlaybackID: adm.PlaybackID, AuthSessionID: uid * 10, UserID: uid, ItemID: uid + 1000,
				IntentRevision: 1, PlanRevision: 1, Now: now.Add(time.Second),
			}); err != nil {
				errCh <- fmt.Errorf("confirm u=%d: %w", uid, err)
				return
			}
			prog := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
				PlaybackID: adm.PlaybackID, AuthSessionID: uid * 10, UserID: uid, ItemID: uid + 1000,
				EventSeq: 1, IntentRevision: 1, PlanRevision: 1, PositionMS: 5_000, Presented: true,
				Now: now.Add(2 * time.Second),
			})
			if !prog.Accepted {
				errCh <- fmt.Errorf("progress u=%d rejected: %+v", uid, prog)
				return
			}
			if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
				PlaybackID: adm.PlaybackID, AuthSessionID: uid * 10, UserID: uid, ItemID: uid + 1000,
				EventSeq: 2, IntentRevision: 1, PlanRevision: 1, PositionMS: 6_000, Reason: StopReasonNormal,
				Now: now.Add(3 * time.Second),
			}); err != nil {
				errCh <- fmt.Errorf("stop u=%d: %w", uid, err)
				return
			}
		}(u)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Cross-user PlaybackID mismatch across different shards.
	adm1, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 1, AuthSessionID: 10, ItemID: 50, MaxActiveSessions: 1, Now: now,
	})
	if err != nil {
		t.Fatalf("admit user 1: %v", err)
	}
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID: adm1.PlaybackID, Renegotiate: true, UserID: 2, AuthSessionID: 20, ItemID: 50, Now: now,
	}); !errors.Is(err, ErrPlaybackMismatch) {
		t.Fatalf("cross-shard renegotiate err = %v, want ErrPlaybackMismatch", err)
	}
	if _, err := svc.ConfirmPlaybackPresented(ctx, ConfirmPresentedRequest{
		PlaybackID: adm1.PlaybackID, UserID: 2, AuthSessionID: 20, ItemID: 50, Now: now,
	}); !errors.Is(err, ErrPlaybackMismatch) {
		t.Fatalf("cross-shard confirm err = %v, want ErrPlaybackMismatch", err)
	}
	if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: adm1.PlaybackID, UserID: 2, AuthSessionID: 20, ItemID: 50, EventSeq: 1, Now: now,
	}); res.Accepted || res.RejectReason != RejectPrincipalMismatch {
		t.Fatalf("cross-shard progress = %+v, want RejectPrincipalMismatch", res)
	}
	if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: adm1.PlaybackID, UserID: 2, AuthSessionID: 20, ItemID: 50, Now: now,
	}); !errors.Is(err, ErrPlaybackMismatch) {
		t.Fatalf("cross-shard stop err = %v, want ErrPlaybackMismatch", err)
	}

	// Lazy per-user expiry frees user 1's slot on AdmitPlayback without scanning other shards.
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 1, AuthSessionID: 10, ItemID: 51, MaxActiveSessions: 1, Now: now.Add(31 * time.Second),
	}); err != nil {
		t.Fatalf("expected expired user 1 stream to be lazily pruned, got %v", err)
	}
}

func TestPGUpsertProgressBatchSkipsNoOpUpdates(t *testing.T) {
	pool := pgtest.Open(t)
	ctx := context.Background()

	var userID, libID, itemID int64
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ('noop-user', 'hash', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies', 'movie', 'file:///tmp/noop') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title) VALUES ($1, 'movie', 'movie:noop', 'Noop', 'noop') RETURNING id`, libID).Scan(&itemID); err != nil {
		t.Fatalf("seed item: %v", err)
	}

	store := NewPGStore(pool)
	t1 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	pid := MinPlaybackID + 777
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID: userID, ItemID: itemID, PlaybackID: pid, PositionMS: 30_000, LastPlayedUnix: t1.UnixMilli(),
	}}); err != nil {
		t.Fatalf("initial UpsertProgressBatch: %v", err)
	}

	var firstUpdatedAt time.Time
	var firstXmin uint32
	if err := pool.QueryRow(ctx, `SELECT updated_at, xmin::text::bigint FROM user_item_state WHERE user_id = $1 AND item_id = $2`, userID, itemID).Scan(&firstUpdatedAt, &firstXmin); err != nil {
		t.Fatalf("query initial row: %v", err)
	}

	// Duplicate flush with identical position, playback_id, and timestamp must be skipped (same xmin & updated_at).
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID: userID, ItemID: itemID, PlaybackID: pid, PositionMS: 30_000, LastPlayedUnix: t1.UnixMilli(),
	}}); err != nil {
		t.Fatalf("duplicate UpsertProgressBatch: %v", err)
	}
	// Stale un-fenced flush with older timestamp must also be skipped.
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID: userID, ItemID: itemID, PlaybackID: 0, PositionMS: 10_000, LastPlayedUnix: t1.Add(-5 * time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatalf("stale UpsertProgressBatch: %v", err)
	}

	var afterUpdatedAt time.Time
	var afterXmin uint32
	if err := pool.QueryRow(ctx, `SELECT updated_at, xmin::text::bigint FROM user_item_state WHERE user_id = $1 AND item_id = $2`, userID, itemID).Scan(&afterUpdatedAt, &afterXmin); err != nil {
		t.Fatalf("query after no-op flushes: %v", err)
	}
	if afterXmin != firstXmin || !afterUpdatedAt.Equal(firstUpdatedAt) {
		t.Fatalf("no-op progress flush rewrote row: xmin %d->%d, updated_at %v->%v", firstXmin, afterXmin, firstUpdatedAt, afterUpdatedAt)
	}
}
