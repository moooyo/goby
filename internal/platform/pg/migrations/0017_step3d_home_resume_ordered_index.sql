-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Step 3d Ordered Home Resume Index (v17)
-- ============================================================================
-- Replaces user_item_state_resume_idx (which defaulted to DESC NULLS FIRST on
-- last_played_at and lacked item_id tie-breaking) with an exact-order partial
-- index matching Home Resume's `ORDER BY last_played_at DESC NULLS LAST,
-- item_id DESC LIMIT N` so PG17 streams the top N in-progress items directly
-- without top-N sorting all in-progress rows for a user.
-- ============================================================================

CREATE INDEX IF NOT EXISTS user_item_state_resume_ordered_idx
    ON user_item_state (user_id, last_played_at DESC NULLS LAST, item_id DESC)
    WHERE position_ms > 0 AND NOT watched;

DROP INDEX IF EXISTS user_item_state_resume_idx;
