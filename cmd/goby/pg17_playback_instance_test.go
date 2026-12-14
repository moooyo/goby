package main

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/playstate"
)

// No event bus: node B must resolve the durable lease and receipt even if every
// live-session announcement is delayed. A's coalesced progress flush runs last.
func TestPG17PlaybackInstanceReceipts(t *testing.T) {
	ctx := t.Context()
	pool := resetCleanRoomDB(t, ctx, requirePG17TestURL(t))
	defer pool.Close()
	var user, item int64
	if err := pool.QueryRow(ctx, `INSERT INTO users (username,password_hash,role) VALUES ('viewer','test','user') RETURNING id`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `WITH lib AS (INSERT INTO libraries (name,kind,storage_uri) VALUES ('Demo','movie','file:///tmp/demo') RETURNING id)
 INSERT INTO catalog_items (library_id,kind,canonical_key,title,sort_title) SELECT id,'movie','movie:demo','Demo','demo' FROM lib RETURNING id`).Scan(&item); err != nil {
		t.Fatal(err)
	}
	store := playstate.NewPGStore(pool)
	a := playstate.NewService(store, nil, playstate.Config{NodeID: "first"})
	b := playstate.NewService(playstate.NewPGStore(pool), nil, playstate.Config{NodeID: "second"})
	now := time.Now().UTC()
	req := playstate.AdmitPlaybackRequest{UserID: user, ItemID: item, AuthSessionID: 11, CreateOpID: "create", LogicalDurationMS: 8000, StrictAdmission: true, MaxActiveSessions: 1, IntentRevision: 1, Now: now}
	lease, err := a.AdmitPlayback(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := b.AdmitPlayback(ctx, req)
	if err != nil || retry.PlaybackID != lease.PlaybackID {
		t.Fatalf("create retry: %+v %v", retry, err)
	}
	req.CreateOpID = "second-tab"
	if _, err := b.AdmitPlayback(ctx, req); !errors.Is(err, playstate.ErrConcurrencyLimit) {
		t.Fatalf("admission: %v", err)
	}
	if got := a.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{PlaybackID: lease.PlaybackID, AuthSessionID: 11, UserID: user, ItemID: item, EventSeq: 1, IntentRevision: 1, PlanRevision: 1, Presented: true, PositionMS: 2000, Now: now}); !got.Accepted {
		t.Fatalf("progress: %+v", got)
	}
	if err := a.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	live, ok, err := store.LookupActivePlaybackLease(ctx, lease.PlaybackID, now)
	if err != nil || !ok || !live.Presented || live.EventSeq != 1 || live.OwnerVersion <= lease.OwnerVersion {
		t.Fatalf("first frame did not claim lease: %+v %v", live, err)
	}
	if got := a.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{PlaybackID: lease.PlaybackID, AuthSessionID: 11, UserID: user, ItemID: item, EventSeq: 2, IntentRevision: 1, PlanRevision: 1, Presented: true, PositionMS: 3000, Now: now.Add(5 * time.Second)}); !got.Accepted {
		t.Fatalf("late batch: %+v", got)
	}
	presented := true
	stop := playstate.StopPlaybackRequest{PlaybackID: lease.PlaybackID, AuthSessionID: 11, UserID: user, ItemID: item, TerminalOpID: "stop", Reason: playstate.StopReasonCompleted, EventSeq: 3, IntentRevision: 1, PlanRevision: 1, PositionMS: 7900, Presented: &presented, Now: now.Add(time.Second)}
	result, err := b.StopPlayback(ctx, stop)
	if err != nil || result.Deduplicated || result.State.PlayCount != 1 || !result.Receipt.Completed {
		t.Fatalf("commit: %+v %v", result, err)
	}
	if err := a.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	duplicate, err := a.StopPlayback(ctx, stop)
	if err != nil || !duplicate.Deduplicated || duplicate.State.PlayCount != 1 {
		t.Fatalf("stop replay: %+v %v", duplicate, err)
	}
	state, ok, err := store.Get(ctx, user, item)
	if err != nil || !ok || !state.Watched || state.PlayCount != 1 || state.PositionMS != 0 {
		t.Fatalf("late progress changed terminal state: %+v %v", state, err)
	}

	closed := req
	closed.PlaybackID = lease.PlaybackID
	closed.Renegotiate = true
	closed.CreateOpID = ""
	if _, err := store.AdmitPlaybackLease(ctx, closed, now.Add(time.Minute)); !errors.Is(err, playstate.ErrPlaybackTerminal) {
		t.Fatalf("renewed terminal lease: %v", err)
	}
	if _, err := store.ConfirmPlaybackPresented(ctx, lease.PlaybackID, req.AuthSessionID, user, item, now); !errors.Is(err, playstate.ErrPlaybackTerminal) {
		t.Fatalf("presented terminal lease: %v", err)
	}

	if n, err := store.PruneTerminalReceipts(ctx, now.Add(playstate.TerminalReceiptRetention)); err != nil || n != 0 {
		t.Fatalf("premature prune: %d %v", n, err)
	}
	if n, err := store.PruneTerminalReceipts(ctx, now.Add(playstate.TerminalReceiptRetention+time.Minute)); err != nil || n != 1 {
		t.Fatalf("expired receipt: %d %v", n, err)
	}
	if _, err := store.CommitPlaybackStop(ctx, stop, true, live.OwnerVersion); !errors.Is(err, playstate.ErrPlaybackNotFound) {
		t.Fatalf("expired replay: %v", err)
	}
	if err := store.UpsertProgressBatch(ctx, []playstate.ProgressDelta{{UserID: user, ItemID: item, PlaybackID: lease.PlaybackID, OwnerVersion: live.OwnerVersion, PositionMS: 7000, LastPlayedUnix: now.Add(8 * 24 * time.Hour).UnixMilli()}}); err != nil {
		t.Fatal(err)
	}
	state, ok, err = store.Get(ctx, user, item)
	if err != nil || !ok || !state.Watched || state.PlayCount != 1 || state.PositionMS != 0 {
		t.Fatalf("receipt expiration resurrected progress: %+v %v", state, err)
	}
}

func TestPG17ReviewedEdition(t *testing.T) {
	ctx := t.Context()
	pool := resetCleanRoomDB(t, ctx, requirePG17TestURL(t))
	defer pool.Close()
	var item, version int64
	if err := pool.QueryRow(ctx, `WITH lib AS (INSERT INTO libraries(name,kind,storage_uri) VALUES ('Demo','movie','file:///tmp/demo') RETURNING id),
	film AS (INSERT INTO catalog_items(library_id,kind,canonical_key,title,sort_title) SELECT id,'movie','movie:demo','Demo','demo' FROM lib RETURNING id)
	INSERT INTO media_versions(item_id) SELECT id FROM film RETURNING item_id,id`).Scan(&item, &version); err != nil {
		t.Fatal(err)
	}
	repo := catalog.NewPGRepository(pool)
	svc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), repo)
	first, err := svc.UpdateEdition(ctx, item, version, 0, "Theatrical", false)
	if err != nil || !first.CanUndo || first.Revision != 1 {
		t.Fatalf("edit: %+v %v", first, err)
	}
	if _, err := svc.UpdateEdition(ctx, item, version, 0, "Extended", false); !errors.Is(err, catalog.ErrEditionConflict) {
		t.Fatalf("stale edit: %v", err)
	}
	detail, err := repo.GetItemDetail(ctx, item)
	if err != nil || len(detail.Versions) != 1 || detail.Versions[0].EditionState != first {
		t.Fatalf("hydration failed: %v", err)
	}
	state, err := svc.UpdateEdition(ctx, item, version, 1, "", true)
	if err != nil || state.Key != "" || state.CanUndo || state.Revision != 2 {
		t.Fatalf("undo: %+v %v", state, err)
	}
	if _, err := svc.UpdateEdition(ctx, item, version, 2, "", true); !errors.Is(err, catalog.ErrEditionConflict) {
		t.Fatalf("repeated undo: %v", err)
	}
}

// Real competing transactions must take their admission snapshots after the
// lock. Run both protocols because their batch execution differs in pgx.
func TestPG17ConcurrentAdmissionBatch(t *testing.T) {
	ctx := t.Context()
	dsn := requirePG17TestURL(t)
	pool := resetCleanRoomDB(t, ctx, dsn)
	defer pool.Close()
	var item int64
	if err := pool.QueryRow(ctx, `WITH lib AS (INSERT INTO libraries(name,kind,storage_uri) VALUES ('Demo','movie','file:///tmp/demo') RETURNING id)
		INSERT INTO catalog_items(library_id,kind,canonical_key,title,sort_title) SELECT id,'movie','demo','Demo','demo' FROM lib RETURNING id`).Scan(&item); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		t.Run(mode.String(), func(t *testing.T) {
			cfg, err := pgxpool.ParseConfig(dsn)
			if err != nil {
				t.Fatal(err)
			}
			cfg.ConnConfig.DefaultQueryExecMode = mode
			cfg.MaxConns = 8
			clients, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer clients.Close()
			var uid int64
			if err := pool.QueryRow(ctx, `INSERT INTO users(username,password_hash,role) VALUES ($1,'test','user') RETURNING id`, fmt.Sprintf("viewer%d", mode)).Scan(&uid); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO user_item_state(user_id,item_id,position_ms,play_count,favorite,last_played_at,resume_owner_version) VALUES ($1,$2,3100,2,true,to_timestamp(1000),45)`, uid, item); err != nil {
				t.Fatal(err)
			}
			cat := catalog.NewService(nil, catalog.NewPGRepository(clients))
			detail, err := cat.GetDetail(ctx, catalog.UserAccess{UserID: uid, AllLibraries: true}, item)
			if err != nil {
				t.Fatal(err)
			}
			if want := (catalog.UserItemSummary{PositionMS: 3100, PlayCount: 2, Favorite: true, LastPlayedUnix: 1000000}); detail.UserState != want {
				t.Fatalf("state=%+v want=%+v", detail.UserState, want)
			}
			store := playstate.NewPGStore(clients)
			now := time.Now().UTC()
			req := playstate.AdmitPlaybackRequest{UserID: uid, ItemID: item, AuthSessionID: 1, AssetID: 2, MaxActiveSessions: 2, IntentRevision: 1, Now: now}
			type outcome struct {
				res playstate.AdmitPlaybackResult
				err error
			}
			const workers = 16
			results := make(chan outcome, workers)
			start := make(chan struct{})
			for i := range workers {
				r := req
				r.PlaybackID = 100*uid + int64(i) + 1
				r.CreateOpID = fmt.Sprintf("op-%d", i)
				go func() {
					<-start
					res, err := store.AdmitPlaybackLease(ctx, r, now.Add(time.Minute))
					results <- outcome{res, err}
				}()
			}
			close(start)
			var winner int64
			versions := map[int64]int{}
			for range workers {
				got := <-results
				if errors.Is(got.err, playstate.ErrConcurrencyLimit) {
					continue
				}
				if got.err != nil {
					t.Fatal(got.err)
				}
				versions[got.res.OwnerVersion]++
				winner = got.res.PlaybackID
			}
			if len(versions) != 2 || versions[46] != 1 || versions[47] != 1 {
				t.Fatalf("cap or owner sequence lost: %v", versions)
			}
			req.PlaybackID = 100*uid + 88
			req.CreateOpID = fmt.Sprintf("op-%d", winner-100*uid-1)
			retry, err := store.AdmitPlaybackLease(ctx, req, now.Add(time.Minute))
			if err != nil || !retry.Deduplicated || retry.PlaybackID != winner {
				t.Fatalf("retry at cap: %+v %v", retry, err)
			}
			req.PlaybackID, req.CreateOpID, req.Renegotiate, req.IntentRevision = winner, "", true, 3
			if r, err := store.AdmitPlaybackLease(ctx, req, now.Add(time.Minute)); err != nil || r.PlanRevision != 2 || r.IntentRevision != 3 {
				t.Fatalf("replan: %+v %v", r, err)
			}
			req.IntentRevision = 2
			if _, err := store.AdmitPlaybackLease(ctx, req, now.Add(time.Minute)); !errors.Is(err, playstate.ErrStaleIntentRevision) {
				t.Fatalf("stale intent: %v", err)
			}
			if _, err := store.ConfirmPlaybackPresented(ctx, winner, 99, uid, item, now); !errors.Is(err, playstate.ErrPlaybackMismatch) {
				t.Fatalf("wrong login claimed resume: %v", err)
			}
			for range 2 {
				if owner, err := store.ConfirmPlaybackPresented(ctx, winner, 1, uid, item, now); err != nil || owner != 48 {
					t.Fatalf("first presentation owner=%d err=%v", owner, err)
				}
			}
			req.Now = now.Add(2 * time.Minute)
			req.Renegotiate = false
			req.PlaybackID = 100*uid + 99
			if r, err := store.AdmitPlaybackLease(ctx, req, req.Now.Add(time.Minute)); err != nil || r.OwnerVersion != 46 {
				t.Fatalf("expiration: %+v %v", r, err)
			}
		})
	}
}
