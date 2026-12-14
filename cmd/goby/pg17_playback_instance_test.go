package main

import (
	"errors"
	"testing"
	"time"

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
