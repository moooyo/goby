package main

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/playstate"
)

// Exercise the renewal guard and competing stop transactions on both pgx
// protocols. The lock holder's receipt must be visible to every waiter.
func TestPG17PlaybackTransitions(t *testing.T) {
	ctx := t.Context()
	dsn := requirePG17TestURL(t)
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		t.Run(mode.String(), func(t *testing.T) {
			db := resetCleanRoomDB(t, ctx, dsn)
			defer db.Close()
			if _, err := db.Exec(ctx, `
				INSERT INTO users(id,username,password_hash,role) VALUES (1,'viewer','unused','user');
				INSERT INTO libraries(id,name,kind,storage_uri) VALUES (1,'Demo','movie','file:///tmp/demo');
				INSERT INTO catalog_items(id,library_id,kind,title,sort_title) VALUES (1,1,'movie','Demo','demo')`); err != nil {
				t.Fatal(err)
			}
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
			store := playstate.NewPGStore(clients)
			now := time.Now().UTC().Truncate(time.Second)
			req := playstate.AdmitPlaybackRequest{UserID: 1, ItemID: 1, AuthSessionID: 11, PlaybackID: playstate.MinPlaybackID + 1,
				IntentRevision: 1, LogicalDurationMS: 10000, Now: now}
			if _, err := store.AdmitPlaybackLease(ctx, req, now.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			owner, err := store.ConfirmPlaybackPresented(ctx, req.PlaybackID, 11, 1, 1, now)
			if err != nil {
				t.Fatal(err)
			}
			// Exercise new and existing progress rows, including a newer position
			// in the same second that needs no lease update. Both protocols must
			// preserve the independent favorite flag.
			service := playstate.NewService(store, nil, playstate.Config{NodeID: "writer"})
			for i := range 3 {
				at := now.Add(time.Duration(i+1) * time.Millisecond)
				if i == 1 {
					if _, err := db.Exec(ctx, `UPDATE user_item_state SET favorite=true WHERE user_id=1 AND item_id=1`); err != nil {
						t.Fatal(err)
					}
				}
				report := playstate.PlaybackProgressReport{PlaybackID: req.PlaybackID, AuthSessionID: 11, UserID: 1, ItemID: 1,
					EventSeq: int64(i + 1), IntentRevision: 1, PlanRevision: 1, PositionMS: int64(1000 + i), Presented: true, State: playstate.PlaybackStatePresenting, Now: at}
				if r := service.ReportPlaybackProgress(ctx, report); !r.Accepted || r.OwnerVersion != owner {
					t.Fatal(r)
				}
				if i == 2 {
					if err := store.RenewPlaybackLeases(ctx, []playstate.LeaseHeartbeatUpdate{{PlaybackID: req.PlaybackID,
						State: report.State, EventSeq: report.EventSeq, IntentRevision: 1, PlanRevision: 1, ExpiresAt: now.Add(90 * time.Second)}}); err != nil {
						t.Fatal(err)
					}
				}
				if err := service.Flush(ctx); err != nil {
					t.Fatal(err)
				}
				st, ok, err := store.Get(ctx, 1, 1)
				if err != nil || !ok || st.PositionMS != report.PositionMS || st.ResumeOwnerVersion != owner || st.Favorite != (i > 0) || st.PlayCount != 0 {
					t.Fatalf("progress %d: %+v %v", i, st, err)
				}
			}
			renew := func(u playstate.LeaseHeartbeatUpdate) {
				t.Helper()
				if err := store.RenewPlaybackLeases(ctx, []playstate.LeaseHeartbeatUpdate{u}); err != nil {
					t.Fatal(err)
				}
			}
			version := func(want playstate.LeaseHeartbeatUpdate) string {
				t.Helper()
				var xmin string
				if err := db.QueryRow(ctx, `SELECT xmin::text FROM playback_active_leases WHERE playback_id=$1
					AND state=$2 AND last_event_seq=$3 AND intent_revision=$4 AND plan_revision=$5 AND expires_at=$6`,
					want.PlaybackID, string(want.State), want.EventSeq, want.IntentRevision, want.PlanRevision, want.ExpiresAt).Scan(&xmin); err != nil {
					t.Fatalf("expected lease %+v: %v", want, err)
				}
				return xmin
			}
			current := playstate.LeaseHeartbeatUpdate{PlaybackID: req.PlaybackID, State: playstate.PlaybackStatePaused,
				EventSeq: 7, IntentRevision: 3, PlanRevision: 2, ExpiresAt: now.Add(2 * time.Minute)}
			renew(current)
			xmin := version(current)
			renew(current)
			planned := current
			planned.State, planned.ExpiresAt = playstate.PlaybackStatePlanned, time.Time{}
			renew(planned)
			for i := range 3 {
				stale := current
				stale.State = playstate.PlaybackStateSeeking
				switch i {
				case 0:
					stale.EventSeq--
				case 1:
					stale.IntentRevision--
				case 2:
					stale.PlanRevision--
				}
				renew(stale)
				if version(current) != xmin {
					t.Fatal("no-op renewal wrote another tuple")
				}
				stale.ExpiresAt = current.ExpiresAt.Add(time.Second)
				renew(stale)
				current.ExpiresAt = stale.ExpiresAt
				xmin = version(current)
			}
			current.State = playstate.PlaybackStateSeeking
			renew(current)
			version(current)
			stop := playstate.StopPlaybackRequest{PlaybackID: req.PlaybackID, UserID: 1, ItemID: 1, AuthSessionID: 11,
				TerminalOpID: "finish", EventSeq: 8, IntentRevision: 3, PlanRevision: 2, Reason: playstate.StopReasonCompleted,
				PositionMS: 9900, Now: now.Add(time.Second)}
			stale := stop
			stale.EventSeq--
			if _, err := store.CommitPlaybackStop(ctx, stale, true, 0); !errors.Is(err, playstate.ErrStaleStop) {
				t.Fatalf("stale stop: %v", err)
			}
			const workers = 12
			start := make(chan struct{})
			type outcome struct {
				result playstate.StopPlaybackResult
				err    error
			}
			results := make(chan outcome, workers)
			for range workers {
				go func() {
					<-start
					r, err := store.CommitPlaybackStop(ctx, stop, true, 0)
					results <- outcome{r, err}
				}()
			}
			close(start)
			commits := 0
			for range workers {
				got := <-results
				if got.err != nil || !got.result.Receipt.Completed || got.result.State.PlayCount != 1 {
					t.Errorf("concurrent stop: %+v %v", got.result, got.err)
				}
				if !got.result.Deduplicated {
					commits++
				}
			}
			if commits != 1 {
				t.Fatalf("commits: %d", commits)
			}
			svc := playstate.NewService(store, nil, playstate.Config{NodeID: "retry"})
			for range 2 { // Cold transaction, then the known-terminal read path.
				if r, err := svc.StopPlayback(ctx, stop); err != nil || !r.Deduplicated || r.State.PlayCount != 1 {
					t.Fatalf("replay: %+v %v", r, err)
				}
			}
			for _, mutate := range []func(*playstate.StopPlaybackRequest){
				func(r *playstate.StopPlaybackRequest) { r.UserID++ },
				func(r *playstate.StopPlaybackRequest) { r.ItemID++ },
				func(r *playstate.StopPlaybackRequest) { r.AuthSessionID++ },
			} {
				wrong := stop
				mutate(&wrong)
				if _, err := svc.StopPlayback(ctx, wrong); !errors.Is(err, playstate.ErrPlaybackMismatch) {
					t.Fatalf("wrong replay principal: %v", err)
				}
			}
			sibling := req
			sibling.PlaybackID++
			if _, err := store.AdmitPlaybackLease(ctx, sibling, now.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			conflict := stop
			conflict.PlaybackID = sibling.PlaybackID
			if _, err := svc.StopPlayback(ctx, conflict); !errors.Is(err, playstate.ErrTerminalOpConflict) {
				t.Fatalf("operation conflict: %v", err)
			}
			if _, ok, err := store.LookupActivePlaybackLease(ctx, sibling.PlaybackID, now); err != nil || !ok {
				t.Fatalf("conflict released sibling: %v", err)
			}
			if n, err := store.PruneTerminalReceipts(ctx, now.Add(playstate.TerminalReceiptRetention+time.Minute)); err != nil || n != 1 {
				t.Fatalf("pruned %d: %v", n, err)
			}
			renew(current)
			if _, err := svc.StopPlayback(ctx, stop); !errors.Is(err, playstate.ErrPlaybackNotFound) {
				t.Fatalf("expired receipt replay: %v", err)
			}
		})
	}
}
