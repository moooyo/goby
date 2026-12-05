package tasks

import (
	"testing"

	"github.com/moooyo/goby/internal/library"
)

func TestIdleScanIngestScheduleSkipsEmptyRunsAndAdvancesNextFireAt(t *testing.T) {
	ctx, pool, owner, _, _, _ := taskRepository(t, 1)
	registry, err := NewExecutorRegistry(
		ExecutorRegistration{Key: library.TaskDolbyVisionVerificationKey, Name: "Verify Dolby Vision", Executor: libraryBatchTestExecutor{}},
		ExecutorRegistration{Key: library.TaskLocalMetadataIngestKey, Name: "Import local metadata", Executor: libraryBatchTestExecutor{}},
		ExecutorRegistration{Key: library.TaskVideoSeekIngestKey, Name: "Index video seek points", Executor: libraryBatchTestExecutor{}},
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

	if _, err := pool.Exec(ctx, `UPDATE task_triggers SET anchor_at = anchor_at - interval '2 hours', next_fire_at = next_fire_at - interval '2 hours' WHERE kind='interval'`); err != nil {
		t.Fatal(err)
	}

	var runsBefore, occBefore, actBefore int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM task_runs),
		(SELECT count(*) FROM task_occurrences),
		(SELECT count(*) FROM activity_entries)`).Scan(&runsBefore, &occBefore, &actBefore); err != nil {
		t.Fatal(err)
	}

	if changed, err := store.DispatchDue(ctx, 10); err != nil || !changed {
		t.Fatalf("DispatchDue on due empty ingest intervals: changed=%t err=%v", changed, err)
	}

	var runsAfter, occAfter, actAfter, stillDue int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM task_runs),
		(SELECT count(*) FROM task_occurrences),
		(SELECT count(*) FROM activity_entries),
		(SELECT count(*) FROM task_triggers WHERE kind='interval' AND next_fire_at <= clock_timestamp())`).
		Scan(&runsAfter, &occAfter, &actAfter, &stillDue); err != nil {
		t.Fatal(err)
	}
	if runsAfter != runsBefore || occAfter != occBefore || actAfter != actBefore || stillDue != 0 {
		t.Fatalf("empty ingest schedule wrote unnecessary rows or failed to advance: runs=%d/%d occ=%d/%d act=%d/%d stillDue=%d",
			runsBefore, runsAfter, occBefore, occAfter, actBefore, actAfter, stillDue)
	}
}
