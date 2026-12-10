-- Wave 0 PR-0B: Playstate decoupled column timestamps & job queue queued-only deduplication.

ALTER TABLE user_item_state
    ADD COLUMN IF NOT EXISTS position_updated_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS watched_updated_at  TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS favorite_updated_at TIMESTAMPTZ;

DROP INDEX IF EXISTS jobs_active_dedup_idx;

CREATE UNIQUE INDEX IF NOT EXISTS jobs_queued_dedup_idx
    ON jobs (kind, resource_key)
    WHERE state = 'queued';
