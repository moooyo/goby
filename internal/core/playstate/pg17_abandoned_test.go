package playstate_test

import (
	"context"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/testutil"
)

func TestPG17PlaystateRetentionAndRestartResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	url := testutil.RequirePG17TestURL(t)
	db := testutil.ResetCleanRoomDB(t, ctx, url)
	defer db.Close()

	store := playstate.NewPGStore(db)
	if _, err := db.Exec(ctx, `INSERT INTO users(id,username,password_hash,role) VALUES (1,'one','unused','user');
		INSERT INTO libraries(id,name,kind,storage_uri) VALUES (1,'Temp','movie','file:///tmp/temp');
		INSERT INTO catalog_items(id,library_id,kind,title,sort_title) VALUES(1,1,'movie','One','one');
		INSERT INTO playback_events(user_id,item_id,event_kind,created_at)
			SELECT 1,1,'start',now()-interval '120 days' FROM generate_series(1,5);
		INSERT INTO playback_events(user_id,item_id,event_kind,created_at) VALUES (1,1,'start',now()-interval '5 days');
		INSERT INTO audit_logs(actor_user_id,action,created_at)
			SELECT 1,'test',now()-interval '120 days' FROM generate_series(1,3);
		INSERT INTO audit_logs(actor_user_id,action,created_at) VALUES (1,'test',now()-interval '5 days')`); err != nil {
		t.Fatal(err)
	}

	// 1. Daily 90-day retention removes only aged rows from playback_events & audit_logs.
	removed, err := store.PruneRetention(ctx, time.Now().UTC().Add(-90*24*time.Hour))
	if err != nil || removed != 8 {
		t.Fatalf("PruneRetention = (%d, %v), want (8, nil)", removed, err)
	}
	var evRemain, auditRemain int
	if err := db.QueryRow(ctx, `SELECT (SELECT count(*) FROM playback_events), (SELECT count(*) FROM audit_logs)`).Scan(&evRemain, &auditRemain); err != nil || evRemain != 1 || auditRemain != 1 {
		t.Fatalf("post-retention counts: events=%d audit=%d err=%v", evRemain, auditRemain, err)
	}

	// 2. Graceful shutdown flushes dirty progress; fresh service after restart resumes & deduplicates stop.
	now := time.Now().UTC()
	svc1 := playstate.NewService(store, playstate.Config{NodeID: "single-1", FlushInterval: time.Hour})
	svc1.Start(ctx)
	admitted, err := svc1.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
		UserID: 1, AuthSessionID: 11, ItemID: 1, LogicalDurationMS: 30_000, MaxActiveSessions: 1, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := svc1.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{
		PlaybackID: admitted.PlaybackID, AuthSessionID: 11, UserID: 1, ItemID: 1,
		EventSeq: 1, IntentRevision: 1, PlanRevision: 1, PositionMS: 12_000, Presented: true, Now: now.Add(time.Second),
	}); !res.Accepted {
		t.Fatal(res)
	}
	svc1.Stop()

	st, ok, err := store.Get(ctx, 1, 1)
	if err != nil || !ok || st.PositionMS != 12_000 || st.ActivePlaybackID != admitted.PlaybackID {
		t.Fatalf("post-shutdown flush state: %+v ok=%v err=%v", st, ok, err)
	}

	svc2 := playstate.NewService(store, playstate.Config{NodeID: "single-1", FlushInterval: time.Hour})
	if res := svc2.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{
		PlaybackID: admitted.PlaybackID, AuthSessionID: 11, UserID: 1, ItemID: 1,
		EventSeq: 2, IntentRevision: 1, PlanRevision: 1, PositionMS: 28_000, Presented: true, Now: now.Add(2 * time.Second),
	}); !res.Accepted {
		t.Fatalf("post-restart heartbeat rejected: %+v", res)
	}
	stopReq := playstate.StopPlaybackRequest{
		PlaybackID: admitted.PlaybackID, AuthSessionID: 11, UserID: 1, ItemID: 1,
		EventSeq: 3, IntentRevision: 1, PlanRevision: 1, PositionMS: 28_500, LogicalDurationMS: 30_000,
		Reason: playstate.StopReasonNormal, TerminalOpID: "stop-1", Now: now.Add(3 * time.Second),
	}
	r1, err := svc2.StopPlayback(ctx, stopReq)
	if err != nil || r1.Deduplicated || !r1.State.Watched || r1.State.PlayCount != 1 {
		t.Fatalf("first stop: %+v %v", r1, err)
	}

	svc3 := playstate.NewService(store, playstate.Config{NodeID: "single-1", FlushInterval: time.Hour})
	r2, err := svc3.StopPlayback(ctx, stopReq)
	if err != nil || !r2.Deduplicated || r2.State.PlayCount != 1 {
		t.Fatalf("cross-restart idempotent stop: %+v %v", r2, err)
	}
}
