package library

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

// A retry reopens the original completed-scan snapshot. Already committed
// results are excluded by the existing predicate; the cursor is local to this
// execution and never conveys authority to a later worker.
type seekIndexDispatch struct {
	policy *seekIndexYieldPolicy
	after  *time.Time
	dbNow  time.Time
	local  time.Time
}

func (d *seekIndexDispatch) queryPage(ctx context.Context, s *Store, runID, libraryID, after string, limit int) (pgx.Rows, error) {
	query := `SELECT q.item_id,q.scan_job_id,q.source_revision,q.queued_at,
		COALESCE(q.first_completed_at,j.finished_at)
		FROM task_runs run CROSS JOIN scan_jobs j JOIN video_seek_ingest q ON q.scan_job_id=j.id JOIN items i ON i.id=q.item_id
		WHERE run.id=$1 AND j.library_id=$3 AND i.library_id=$3 AND ` + videoSeekIngestEligibleSQL + `
		AND ` + ordinaryItemSQL("i") + ` AND ` + scanIngestAutomaticGenerationSQL
	if d == nil {
		return s.pool.Query(ctx, query+` AND q.item_id>$4 ORDER BY q.item_id LIMIT $5`, runID, media.VideoSeekIndexVersion, libraryID, after, limit)
	}
	return s.pool.Query(ctx, query+` AND ($6::timestamptz IS NULL OR (q.queued_at,q.item_id)>($6,$4))
		ORDER BY q.queued_at,q.item_id LIMIT $5`, runID, media.VideoSeekIndexVersion, libraryID, after, limit, d.after)
}

func (d *seekIndexDispatch) check(domain string, target videoSeekIngestTarget) error {
	if d == nil {
		return nil
	}
	// Use a single database time origin for persistent age, advanced by a
	// monotonic local clock. Process-local startup hints use that local clock.
	now := time.Now()
	grace := d.local.Add(target.firstCompleted.Sub(d.dbNow)).Add(seekIndexScanGrace)
	limit := d.local.Add(target.queued.Sub(d.dbNow)).Add(seekIndexMaxYield)
	if until := d.policy.retryAt(domain, now, grace, limit); !until.IsZero() {
		return seekIndexRetry{until: d.dbNow.Add(until.Sub(d.local))}
	}
	return nil
}
