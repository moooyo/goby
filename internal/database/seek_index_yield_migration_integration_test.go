package database_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestSeekIndexYieldMigrationPreservesEvidenceAndFailureRetry(t *testing.T) {
	ctx, pool := migrationTestPool(t)
	themeOwnersMigrateTo(t, ctx, pool, 81)
	if _, err := pool.Exec(ctx, `INSERT INTO libraries(id,name,collection_type) VALUES('seek-library','Seek','movies');
		INSERT INTO items(id,library_id,name,sort_name,type) VALUES
		('seek-ready','seek-library','Ready','ready','Movie'),('seek-failed','seek-library','Failed','failed','Movie'),
		('seek-pending','seek-library','Pending','pending','Movie');
		INSERT INTO scan_jobs(id,library_id,status,created_at,finished_at) VALUES
		('seek-complete','seek-library','Completed','2026-01-01T00:00:00Z','2026-01-01T00:00:03Z'),
		('seek-incomplete','seek-library','Running','2026-01-02T00:00:00Z',NULL);
		INSERT INTO video_seek_ingest(item_id,scan_job_id,source_revision,index_version,retry_at,indexes) VALUES
		('seek-ready','seek-complete','ready-revision',1,'infinity','[{"evidence":"unchanged"}]'),
		('seek-failed','seek-complete','failed-revision',1,'2026-01-03T00:00:00Z',NULL),
		('seek-pending','seek-incomplete','pending-revision',1,'-infinity',NULL);
		INSERT INTO task_definitions(id,key,name) VALUES(repeat('a',32),'seek-fixture','Index Seek Points');
		INSERT INTO task_runs(id,task_id,task_key,task_name,state,source,total_children)
		VALUES(repeat('b',32),repeat('a',32),'seek-fixture','Index Seek Points','pending','manual',1);
		INSERT INTO task_run_children(id,run_id,library_id,library_name,ordinal,scanned)
		VALUES(repeat('c',32),repeat('b',32),'seek-library','Seek',0,7);`); err != nil {
		t.Fatalf("seed pre-pilot seek work: %v", err)
	}
	themeOwnersMigrateTo(t, ctx, pool, 82)
	var preserved bool
	if err := pool.QueryRow(ctx, `SELECT count(*)=3 AND bool_and(q.queued_at=j.created_at
		AND q.first_completed_at IS NOT DISTINCT FROM CASE WHEN j.status='Completed' THEN j.finished_at END
		AND q.index_version=1 AND CASE q.item_id
			WHEN 'seek-ready' THEN q.source_revision='ready-revision' AND q.retry_at='infinity' AND q.indexes='[{"evidence":"unchanged"}]'::jsonb
			WHEN 'seek-failed' THEN q.source_revision='failed-revision' AND q.retry_at='2026-01-03T00:00:00Z' AND q.indexes IS NULL
			WHEN 'seek-pending' THEN q.source_revision='pending-revision' AND q.retry_at='-infinity' AND q.indexes IS NULL END)
		AND EXISTS (SELECT 1 FROM task_run_children WHERE id=repeat('c',32) AND state='waiting' AND scanned=7
			AND seek_not_before IS NULL AND seek_publish_retries=0)
		FROM video_seek_ingest q JOIN scan_jobs j ON j.id=q.scan_job_id`).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("migration changed index evidence, retry, or existing child: preserved=%t error=%v", preserved, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_run_children SET seek_not_before=clock_timestamp() WHERE id=repeat('c',32)`); err != nil {
		t.Fatal(err)
	}
	_, err := pool.Exec(ctx, `UPDATE task_run_children SET state='completed',finished_at=clock_timestamp() WHERE id=repeat('c',32)`)
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.ConstraintName != "task_children_seek_waiting" {
		t.Fatalf("migration allowed a terminal child to retain a retry deadline: %v", err)
	}
}
