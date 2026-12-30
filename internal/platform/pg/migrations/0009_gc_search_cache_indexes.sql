-- Eliminate startup sequential scan of auth_sessions when warming recent revocations
-- and allow PruneExpiredSessions to delete expired revoked rows without waiting for 30d expires_at.
CREATE INDEX IF NOT EXISTS auth_sessions_revoked_at_idx
    ON auth_sessions (revoked_at)
    WHERE revoked_at IS NOT NULL;

-- Isolate state = 'failed' so PGQueue.CountByState (/admin/v1/metrics) uses three
-- tiny partial-index scans instead of scanning retained 'done' rows.
CREATE INDEX IF NOT EXISTS jobs_failed_state_idx
    ON jobs (id)
    WHERE state = 'failed';
