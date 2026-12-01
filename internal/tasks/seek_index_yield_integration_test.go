package tasks

import (
	"context"
	"testing"

	"github.com/moooyo/goby/internal/library"
)

const seekIndexYieldRetryToken = "00000000000000000000000000000002"

type seekIndexYieldFixture struct {
	ctx      context.Context
	store    *Store
	actor    Actor
	runID    string
	childID  string
	progress Progress
}

func newSeekIndexYieldFixture(t *testing.T) seekIndexYieldFixture {
	t.Helper()
	ctx, pool, owner, _, actor, _ := taskRepository(t, 1)
	registry, err := NewExecutorRegistry(
		ExecutorRegistration{Key: library.TaskVideoSeekIngestKey, Name: "Index seek points", Executor: libraryBatchTestExecutor{}},
		ExecutorRegistration{Key: library.TaskBackgroundPreviewGenerationKey, Name: "Generate background previews", Executor: libraryBatchTestExecutor{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	store, err := New(pool, owner, registry)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	runID, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	// Seed the automatic task snapshot without opening media or running an executor.
	if tag, err := pool.Exec(ctx, `INSERT INTO task_runs(id,task_id,task_key,task_emby_key,task_name,state,source,actor_kind,
		trigger_id,trigger_revision,scheduled_for,total_children)
	SELECT $1,d.id,d.key,d.emby_key,d.name,'pending','startup','system',t.id,t.schedule_revision,clock_timestamp(),1
	FROM task_definitions d JOIN task_triggers t ON t.task_id=d.id
	WHERE d.key=$2 AND t.kind='startup' AND t.retired_at IS NULL`, runID, library.TaskVideoSeekIngestKey); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("seed automatic seek run: inserted=%d error=%v", tag.RowsAffected(), err)
	}
	var childID string
	if err := pool.QueryRow(ctx, `INSERT INTO task_run_children(id,run_id,library_id,library_name,ordinal)
	SELECT md5($1::text||':'||id),$1,id,name,0 FROM libraries WHERE id='library-1' RETURNING id`, runID).Scan(&childID); err != nil {
		t.Fatalf("seed seek child: %v", err)
	}
	if _, err := store.BeginRun(ctx, runID); err != nil {
		t.Fatal(err)
	}
	const firstToken = "00000000000000000000000000000001"
	if _, err := store.claimExecution(ctx, runID, childID, firstToken); err != nil {
		t.Fatalf("claim seek child without a retry deadline: %v", err)
	}
	progress := Progress{Processed: 5, Added: 1, Updated: 2}
	if err := store.updateExecutionProgress(ctx, runID, childID, firstToken, progress); err != nil {
		t.Fatal(err)
	}
	// Start from the durable result of a clean yield. Its cause is library-private.
	if tag, err := pool.Exec(ctx, `UPDATE task_run_children SET state='waiting',executor_token=NULL,started_at=NULL,
		seek_not_before=clock_timestamp()+interval '1 hour' WHERE id=$1 AND state='running'`, childID); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("seed postponed seek child: updated=%d error=%v", tag.RowsAffected(), err)
	}
	return seekIndexYieldFixture{ctx: ctx, store: store, actor: actor, runID: runID, childID: childID, progress: progress}
}

func (f seekIndexYieldFixture) assertChild(t *testing.T, state ChildState, deferred bool, errorCode string) {
	t.Helper()
	page, err := f.store.ListChildren(f.ctx, f.runID, Page{})
	if err != nil || page.TotalRecordCount != 1 || len(page.Items) != 1 {
		t.Fatalf("read durable seek child: page=%+v error=%v", page, err)
	}
	var hasNotBefore bool
	if err := f.store.pool.QueryRow(f.ctx, `SELECT seek_not_before IS NOT NULL FROM task_run_children WHERE id=$1`, f.childID).Scan(&hasNotBefore); err != nil {
		t.Fatal(err)
	}
	child := page.Items[0]
	if child.ID != f.childID || child.State != state || hasNotBefore != deferred || child.ErrorCode != errorCode ||
		child.Scanned != f.progress.Processed || child.Added != f.progress.Added || child.Updated != f.progress.Updated {
		t.Fatalf("seek child = %+v (deferred=%t), want state=%s deferred=%t code=%q progress=%+v", child, hasNotBefore, state, deferred, errorCode, f.progress)
	}
}

func (f seekIndexYieldFixture) assertRun(t *testing.T, want Run) {
	t.Helper()
	run, err := f.store.GetRun(f.ctx, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.State != want.State || run.ErrorCode != want.ErrorCode || run.StopReason != want.StopReason ||
		run.TotalChildren != 1 || run.TerminalChildren != want.TerminalChildren || run.CompletedChildren != want.CompletedChildren ||
		run.CancelledChildren != want.CancelledChildren || run.InterruptedChildren != want.InterruptedChildren ||
		run.FailedChildren != 0 || run.UnavailableChildren != 0 ||
		run.Scanned != f.progress.Processed || run.Added != f.progress.Added || run.Updated != f.progress.Updated {
		t.Fatalf("seek run = %+v, want state=%s code=%q stop=%q terminal/completed/cancelled/interrupted=%d/%d/%d/%d progress=%+v",
			run, want.State, want.ErrorCode, want.StopReason, want.TerminalChildren, want.CompletedChildren, want.CancelledChildren, want.InterruptedChildren, f.progress)
	}
}

func TestSeekIndexYieldRetryRejoinsAnalysisDispatch(t *testing.T) {
	f := newSeekIndexYieldFixture(t)
	f.assertChild(t, ChildWaiting, true, "")
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE libraries SET options=options||'{"EnableBackgroundPreviewGeneration":true}'::jsonb WHERE id='library-1'`); err != nil {
		t.Fatal(err)
	}
	definition, err := f.store.GetByKey(f.ctx, library.TaskBackgroundPreviewGenerationKey)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.store.Start(f.ctx, f.actor, StartRequest{TaskID: definition.ID})
	if err != nil {
		t.Fatal(err)
	}
	if page, err := f.store.listDispatchableChildren(f.ctx, other.Run.ID, Page{}); err != nil || page.TotalRecordCount != 1 ||
		len(page.Items) != 1 || page.Items[0].State != ChildWaiting {
		t.Fatalf("ordinary waiting child was not dispatchable: page=%+v error=%v", page, err)
	}
	if page, err := f.store.listDispatchableChildren(f.ctx, f.runID, Page{}); err != nil || page.TotalRecordCount != 0 || len(page.Items) != 0 {
		t.Fatalf("postponed seek child entered dispatch page: page=%+v error=%v", page, err)
	}
	// With the cursor at the other key, the seek run would win if it were eligible.
	if id, err := f.store.nextAnalysisRun(f.ctx, other.Run.TaskKey); err != nil || id != other.Run.ID {
		t.Fatalf("postponed seek run blocked ordinary analysis: next=%q error=%v", id, err)
	}
	if _, err := f.store.claimExecution(f.ctx, f.runID, f.childID, seekIndexYieldRetryToken); err == nil {
		t.Fatal("claimed seek child before its retry time")
	}
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_run_children SET seek_not_before=clock_timestamp()-interval '1 second' WHERE id=$1`, f.childID); err != nil {
		t.Fatal(err)
	}
	if page, err := f.store.listDispatchableChildren(f.ctx, f.runID, Page{}); err != nil || page.TotalRecordCount != 1 ||
		len(page.Items) != 1 || page.Items[0].ID != f.childID || page.Items[0].State != ChildWaiting {
		t.Fatalf("due seek child did not reenter dispatch page: page=%+v error=%v", page, err)
	}
	if id, err := f.store.nextAnalysisRun(f.ctx, other.Run.TaskKey); err != nil || id != f.runID {
		t.Fatalf("due seek run did not reenter analysis rotation: next=%q error=%v", id, err)
	}
	if _, err := f.store.claimExecution(f.ctx, f.runID, f.childID, seekIndexYieldRetryToken); err != nil {
		t.Fatalf("claim due seek child: %v", err)
	}
	f.assertChild(t, ChildRunning, false, "")
	f.assertRun(t, Run{State: RunRunning})
	if err := f.store.finishExecution(f.ctx, f.runID, f.childID, seekIndexYieldRetryToken, nil, false); err != nil {
		t.Fatal(err)
	}
	f.assertRun(t, Run{State: RunCompleted, TerminalChildren: 1, CompletedChildren: 1})
}

func TestSeekIndexYieldWaitingChildCloseout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		run   Run
		child ChildState
	}{
		{"administrator stop", Run{State: RunCancelled, ErrorCode: "cancelled", StopReason: "administrator", TerminalChildren: 1, CancelledChildren: 1}, ChildCancelled},
		{"restart", Run{State: RunInterrupted, ErrorCode: "server_interrupted", TerminalChildren: 1, InterruptedChildren: 1}, ChildInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeekIndexYieldFixture(t)
			if tc.child == ChildCancelled {
				if _, err := f.store.Stop(f.ctx, f.actor, f.runID); err != nil {
					t.Fatal(err)
				}
			} else if err := f.store.RecoverRuns(f.ctx); err != nil {
				t.Fatal(err)
			}
			f.assertChild(t, tc.child, false, tc.run.ErrorCode)
			f.assertRun(t, tc.run)
		})
	}
}
