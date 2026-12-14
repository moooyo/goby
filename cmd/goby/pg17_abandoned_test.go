package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
)

func TestPG17AbandonedPlayback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	url := requirePG17TestURL(t)
	db := resetCleanRoomDB(t, ctx, url)
	defer db.Close()
	pool := func() *pgxpool.Pool {
		t.Helper()
		cfg := db.Config()
		cfg.MaxConns = 1
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	fg, bg := pool(), pool()
	defer fg.Close()
	defer bg.Close()
	store := playstate.NewPGStoreWithMaintenance(fg, bg)
	if _, err := db.Exec(ctx, `INSERT INTO users(id,username,password_hash,role) VALUES (1,'one','unused','user'),(2,'two','unused','user');
 INSERT INTO libraries(id,name,kind,storage_uri) VALUES (1,'Temp','movie','file:///tmp/temp');
 INSERT INTO catalog_items(id,library_id,kind,title,sort_title) VALUES(1,1,'movie','One','one');
 INSERT INTO playback_active_leases(playback_id,user_id,item_id,node_id,expires_at)
 SELECT i,2,1,'departed',now()-interval '1 hour' FROM generate_series(1,2050) i;
 INSERT INTO playback_active_leases(playback_id,user_id,item_id,node_id,expires_at) VALUES(2051,2,1,'delayed',now()-interval '1 minute')`); err != nil {
		t.Fatal(err)
	}
	// Exhaust background capacity. Stream admission must still be able to commit.
	busy, err := bg.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Release()
	now := time.Now().UTC()
	req := playstate.AdmitPlaybackRequest{UserID: 1, AuthSessionID: 11, ItemID: 1, PlaybackID: playstate.MinPlaybackID + 1, LogicalDurationMS: 30000, IntentRevision: 1, MaxActiveSessions: 1, NodeID: "live", Now: now}
	if _, err := store.AdmitPlaybackLease(ctx, req, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ids := identity.NewPGRepositoryWithMaintenance(fg, bg)
	if ok, err := ids.HasAnyUser(ctx); err != nil || !ok {
		t.Fatalf("foreground lookup: %v %v", ok, err)
	}
	busy.Release()
	// Hold one abandoned row for a concurrent recovery, and the only foreground
	// connection. Two janitors must skip the locked row and use their own pools.
	tx, err := fg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE playback_active_leases SET expires_at=now()+interval '1 hour' WHERE playback_id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO revocations(scope,target_id,expires_at) SELECT 'user',i,now()-interval '1 hour' FROM generate_series(1,1002) i;
	INSERT INTO revocations(scope,target_id,expires_at) VALUES('user',1003,now()+interval '1 hour')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM revocations WHERE target_id=1 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{1000, 1, 0} {
		if n, err := ids.PruneRevocations(ctx, now); err != nil || n != want {
			t.Fatalf("bounded expiry: %d want %d %v", n, want, err)
		}
	}
	if _, err := ids.PruneExpiredSessions(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordPlaybackEvent(ctx, playstate.PlaybackEvent{UserID: 1, ItemID: 1, PlaybackID: req.PlaybackID, EventKind: "start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PruneTerminalReceipts(ctx, now); err != nil {
		t.Fatal(err)
	}
	peer := playstate.NewPGStore(db)
	var wg sync.WaitGroup
	for _, s := range []*playstate.PGStore{store, peer} {
		wg.Go(func() {
			n, err := s.PruneAbandonedLeases(ctx)
			if err != nil || n != 1024 {
				t.Errorf("bounded prune: %d %v", n, err)
			}
		})
	}
	wg.Wait()
	if n, err := store.PruneAbandonedLeases(ctx); err != nil || n != 1 {
		t.Fatalf("tail: %d %v", n, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := ids.PruneRevocations(ctx, now); err != nil || n != 1 {
		t.Fatalf("skipped row: %d %v", n, err)
	}
	if n, err := store.PruneAbandonedLeases(ctx); err != nil || n != 0 {
		t.Fatalf("lost recovered lease: %d %v", n, err)
	}
	if _, err := peer.CommitPlaybackStop(ctx, playstate.StopPlaybackRequest{UserID: 2, ItemID: 1, PlaybackID: 2, Reason: playstate.StopReasonNormal, Now: now}, true, 1); !errors.Is(err, playstate.ErrPlaybackNotFound) {
		t.Fatalf("late stop: %v", err)
	}
	var ok bool
	if err := db.QueryRow(ctx, `SELECT (SELECT array_agg(playback_id ORDER BY playback_id) FROM playback_active_leases)=ARRAY[1,2051,$1::bigint]::bigint[] AND NOT EXISTS(SELECT FROM user_item_state) AND NOT EXISTS(SELECT FROM playback_terminal_receipts) AND (SELECT count(*) FROM playback_events)=1 AND (SELECT count(*) FROM revocations WHERE target_id=1003)=1`, req.PlaybackID).Scan(&ok); err != nil || !ok {
		t.Fatalf("post-cleanup state: %v %v", ok, err)
	}

	// Lose access to the writer pool mid-flush. A lower position with a newer
	// sequence must survive retry, and a peer must resume from durable state.
	owner, err := store.ConfirmPlaybackPresented(ctx, req.PlaybackID, 11, 1, 1, now)
	if err != nil {
		t.Fatal(err)
	}
	writer := playstate.NewService(store, nil, playstate.Config{NodeID: "live"})
	report := playstate.PlaybackProgressReport{PlaybackID: req.PlaybackID, AuthSessionID: 11, UserID: 1, ItemID: 1, EventSeq: 1, IntentRevision: 1, PlanRevision: 1, PositionMS: 19000, Presented: true, State: playstate.PlaybackStatePresenting, Now: now.Add(time.Second)}
	if res := writer.ReportPlaybackProgress(ctx, report); !res.Accepted || res.OwnerVersion != owner {
		t.Fatal(res)
	}
	blocked, err := fg.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stall, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	err = writer.Flush(stall)
	stop()
	blocked.Release()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wanted timed out flush, got %v", err)
	}
	report.PositionMS = 3000
	report.EventSeq++
	report.Now = now.Add(2 * time.Second)
	if res := writer.ReportPlaybackProgress(ctx, report); !res.Accepted {
		t.Fatal(res)
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if st, ok, err := peer.Get(ctx, 1, 1); err != nil || !ok || st.PositionMS != 3000 || st.ResumeOwnerVersion != owner {
		t.Fatalf("peer history: %+v %v", st, err)
	}
	if live, ok, err := peer.LookupActivePlaybackLease(ctx, req.PlaybackID, report.Now); err != nil || !ok || live.EventSeq != 2 {
		t.Fatalf("peer lease: %+v %v", live, err)
	}
}
