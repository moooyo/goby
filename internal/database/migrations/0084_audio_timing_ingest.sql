-- Durable queue for deferred full-file audio packet/frame timing analysis
-- skipped during fast library ingest.
CREATE TABLE audio_timing_ingest (
    item_id text PRIMARY KEY REFERENCES items(id) ON DELETE CASCADE,
    scan_job_id text NOT NULL REFERENCES scan_jobs(id) ON DELETE CASCADE,
    source_revision text NOT NULL,
    probe_version integer NOT NULL,
    completed_at timestamptz,
    retry_at timestamptz NOT NULL DEFAULT '-infinity',
    attempts integer NOT NULL DEFAULT 0,
    queued_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX audio_timing_ingest_pending_idx
    ON audio_timing_ingest (scan_job_id, item_id)
    WHERE completed_at IS NULL;
