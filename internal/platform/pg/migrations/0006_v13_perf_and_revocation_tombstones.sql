-- v13 Architecture Review Hardening & Optimization:
-- 1. Narrow user_item_state_last_played_idx to active streams only so historical
--    watched/completed rows preserve PostgreSQL HOT updates and QueryRecentViewing
--    uses a bounded sparse index scan.
-- 2. Persist TTL-pruned user deletion tombstones so hard-deleted users' stateless
--    signed media tickets cannot resurrect across server restarts.

DROP INDEX IF EXISTS user_item_state_last_played_idx;
CREATE INDEX IF NOT EXISTS user_item_state_last_played_idx
    ON user_item_state (user_id, last_played_at DESC NULLS LAST)
    WHERE active_playback_id > 0 AND last_played_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS deleted_user_tombstones (
    user_id    BIGINT      PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS deleted_user_tombstones_expires_idx
    ON deleted_user_tombstones (expires_at);
