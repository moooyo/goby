-- Playback yields never replace an index result or its failure retry deadline.
-- Keep age and first successful scan for the same accepted source revision.
ALTER TABLE video_seek_ingest ADD COLUMN queued_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    ADD COLUMN first_completed_at timestamptz;
UPDATE video_seek_ingest q SET queued_at=j.created_at,
    first_completed_at=CASE WHEN j.status='Completed' THEN j.finished_at END
FROM scan_jobs j WHERE j.id=q.scan_job_id;

-- A postponed seek child owns neither an executor token nor a running slot.
-- Publication contention consumes a separate retry budget within that child.
ALTER TABLE task_run_children ADD COLUMN seek_not_before timestamptz,
    ADD COLUMN seek_publish_retries smallint NOT NULL DEFAULT 0 CHECK (seek_publish_retries BETWEEN 0 AND 3),
    ADD CONSTRAINT task_children_seek_waiting CHECK (seek_not_before IS NULL OR state='waiting');
