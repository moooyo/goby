package playstate

import (
	"context"
	"errors"
	"strings"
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
	if !strings.Contains(pgUpsertProgressBatchSQL, "active_playback_id") || !strings.Contains(pgUpsertProgressBatchSQL, "last_playback_id") {
		t.Fatalf("pgUpsertProgressBatchSQL missing active_playback_id/last_playback_id fencing:\n%s", pgUpsertProgressBatchSQL)
	}
}
