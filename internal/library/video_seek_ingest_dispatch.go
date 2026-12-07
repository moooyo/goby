package library

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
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

var (
	videoSeekIngestPageByItemSQL = `WITH run_ctx AS MATERIALIZED (
		SELECT id, task_id, source, created_at FROM task_runs WHERE id=$1
	), catalog_flags AS MATERIALIZED (
		SELECT
			NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)) AS no_themes,
			NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)) AS no_extras
	), eligible_jobs AS MATERIALIZED (
		SELECT j.id, j.finished_at, (run.source IN ('manual','compatibility')) AS force_due
		FROM scan_jobs j, run_ctx run
		WHERE j.library_id=$3 AND j.status='Completed' AND j.finished_at<=run.created_at
		AND ` + scanIngestAutomaticGenerationSQL + `
	), paged AS (
		SELECT p.item_id, p.scan_job_id, p.source_revision, p.queued_at, p.first_completed_at
		FROM eligible_jobs ej
		CROSS JOIN catalog_flags cf
		CROSS JOIN LATERAL (
			SELECT q.item_id, q.scan_job_id, q.source_revision, q.queued_at,
				COALESCE(q.first_completed_at, ej.finished_at) AS first_completed_at
			FROM video_seek_ingest q
			JOIN items i ON i.id=q.item_id
			WHERE q.scan_job_id=ej.id AND q.item_id>$4
				AND q.indexes IS NULL AND q.index_version=$2
				AND (q.retry_at<=clock_timestamp() OR ej.force_due)
				AND i.library_id=$3
				AND q.source_revision=` + MediaOperationSourceRevisionSQL + `
				AND i.type IN ('Movie','Episode') AND NOT i.is_folder AND i.media IS NOT NULL
				AND COALESCE(i.media->'VideoSeekIndexes','null'::jsonb) IN ('null'::jsonb,'[]'::jsonb)
				AND ((cf.no_themes AND cf.no_extras AND ` + database.CatalogPathVisibleSQL("i") + `) OR ` + ordinaryItemSQL("i") + `)
			ORDER BY q.scan_job_id, q.item_id
			LIMIT $5
		) p
		ORDER BY p.item_id
		LIMIT $5
	)
	SELECT item_id, scan_job_id, source_revision, queued_at, first_completed_at FROM paged`

	videoSeekIngestPageByQueuedSQL = `WITH run_ctx AS MATERIALIZED (
		SELECT id, task_id, source, created_at FROM task_runs WHERE id=$1
	), catalog_flags AS MATERIALIZED (
		SELECT
			NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)) AS no_themes,
			NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)) AS no_extras
	), eligible_jobs AS MATERIALIZED (
		SELECT j.id, j.finished_at, (run.source IN ('manual','compatibility')) AS force_due
		FROM scan_jobs j, run_ctx run
		WHERE j.library_id=$3 AND j.status='Completed' AND j.finished_at<=run.created_at
		AND ` + scanIngestAutomaticGenerationSQL + `
	), ordered_candidates AS (
		SELECT q.item_id, q.scan_job_id, q.source_revision, q.queued_at,
			COALESCE(q.first_completed_at, ej.finished_at) AS first_completed_at
		FROM eligible_jobs ej
		JOIN video_seek_ingest q ON q.scan_job_id=ej.id
		WHERE q.indexes IS NULL AND q.index_version=$2
			AND (q.retry_at<=clock_timestamp() OR ej.force_due)
			AND ($6::timestamptz IS NULL OR (q.queued_at, q.item_id)>($6, $4))
		ORDER BY q.queued_at, q.item_id
	)
	SELECT c.item_id, c.scan_job_id, c.source_revision, c.queued_at, c.first_completed_at
	FROM ordered_candidates c
	CROSS JOIN catalog_flags cf
	JOIN items i ON i.id=c.item_id
	WHERE i.library_id=$3
		AND c.source_revision=` + MediaOperationSourceRevisionSQL + `
		AND i.type IN ('Movie','Episode') AND NOT i.is_folder AND i.media IS NOT NULL
		AND COALESCE(i.media->'VideoSeekIndexes','null'::jsonb) IN ('null'::jsonb,'[]'::jsonb)
		AND ((cf.no_themes AND cf.no_extras AND ` + database.CatalogPathVisibleSQL("i") + `) OR ` + ordinaryItemSQL("i") + `)
	LIMIT $5`
)

func (d *seekIndexDispatch) queryPage(ctx context.Context, s *Store, runID, libraryID, after string, limit int) (pgx.Rows, error) {
	cache := usePoolCachedStatement(s.pool)
	if d == nil {
		if cache {
			return s.pool.Query(ctx, videoSeekIngestPageByItemSQL, pgx.QueryExecModeCacheStatement, runID, media.VideoSeekIndexVersion, libraryID, after, limit)
		}
		return s.pool.Query(ctx, videoSeekIngestPageByItemSQL, runID, media.VideoSeekIndexVersion, libraryID, after, limit)
	}
	if cache {
		return s.pool.Query(ctx, videoSeekIngestPageByQueuedSQL, pgx.QueryExecModeCacheStatement, runID, media.VideoSeekIndexVersion, libraryID, after, limit, d.after)
	}
	return s.pool.Query(ctx, videoSeekIngestPageByQueuedSQL, runID, media.VideoSeekIndexVersion, libraryID, after, limit, d.after)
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
