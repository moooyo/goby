-- v12 Architecture Review Hardening & Optimization:
-- 1. Single-track AssetLocalIngestSweeper hints column on media_assets.
-- 2. Missing FK indexes eliminating cascading delete full-table scans.
-- 3. Watch-history & collection-share lookup indexes.
-- 4. Covering INCLUDE retry timestamps on sparse sweeper partial indexes.
-- 5. Kind-leading job claim index & running-key anti-join index.

ALTER TABLE media_assets
    ADD COLUMN IF NOT EXISTS local_ingest_hints JSONB;

-- Missing FK indexes for fast ON DELETE CASCADE / SET NULL.
CREATE INDEX IF NOT EXISTS user_container_state_last_watched_item_idx
    ON user_container_state (last_watched_item_id)
    WHERE last_watched_item_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS media_versions_primary_asset_idx
    ON media_versions (primary_asset_id)
    WHERE primary_asset_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS user_library_grants_library_idx
    ON user_library_grants (library_id);

-- Deep watch history & collection share indexes.
CREATE INDEX IF NOT EXISTS user_item_state_last_stopped_idx
    ON user_item_state (user_id, last_stopped_at DESC NULLS LAST)
    WHERE last_stopped_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS user_item_state_last_played_idx
    ON user_item_state (user_id, last_played_at DESC NULLS LAST)
    WHERE last_played_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS collection_shares_user_idx
    ON collection_shares (user_id, collection_id);

-- Sweeper retry covering indexes (recreate cleanly on upgraded databases).
DROP INDEX IF EXISTS catalog_items_metadata_scrape_pending_idx;
CREATE INDEX IF NOT EXISTS catalog_items_metadata_scrape_pending_idx
    ON catalog_items (id ASC)
    INCLUDE (metadata_scrape_next_retry_at)
    WHERE deleted_at IS NULL AND metadata_scrape_pending AND metadata_scrape_attempts < 5;

DROP INDEX IF EXISTS media_assets_local_ingest_pending_idx;
CREATE INDEX IF NOT EXISTS media_assets_local_ingest_pending_idx
    ON media_assets (id ASC)
    INCLUDE (local_ingest_next_retry_at)
    WHERE status = 'active' AND local_ingest_revision < media_revision AND local_ingest_attempts < 5;

-- Kind-leading ready-claim index and running (kind, resource_key) anti-join index.
DROP INDEX IF EXISTS jobs_claim_kind_idx;
CREATE INDEX IF NOT EXISTS jobs_claim_kind_idx
    ON jobs (kind, priority ASC, run_after ASC, id ASC)
    WHERE state = 'queued';

CREATE INDEX IF NOT EXISTS jobs_running_key_idx
    ON jobs (kind, resource_key)
    WHERE state = 'running';
