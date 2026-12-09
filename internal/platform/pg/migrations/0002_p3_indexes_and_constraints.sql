-- P3 PostgreSQL 17 performance & integrity indexes:
--   - GIN indexes on catalog_metadata array columns (genres, tags)
--   - Supporting indexes for premiere/year sorting and video codec/height long-tail filters
--   - Jobs queue per-kind claim & finished-row maintenance indexes
--   - Auth session expiry pruning index
--   - Multi-version (item_id, label) uniqueness constraint

-- 1. GIN indexes on catalog_metadata array columns
CREATE INDEX IF NOT EXISTS catalog_metadata_genres_gin_idx
    ON catalog_metadata USING GIN (genres);

CREATE INDEX IF NOT EXISTS catalog_metadata_tags_gin_idx
    ON catalog_metadata USING GIN (tags);

-- 2. Supporting indexes for long-tail & sort queries
CREATE INDEX IF NOT EXISTS catalog_items_lib_premiere_year_idx
    ON catalog_items (library_id, premiere_date DESC NULLS LAST, release_year DESC NULLS LAST, id DESC);

CREATE INDEX IF NOT EXISTS catalog_items_release_year_idx
    ON catalog_items (release_year)
    WHERE release_year > 0;

CREATE INDEX IF NOT EXISTS media_streams_video_codec_height_idx
    ON media_streams (lower(codec), height, asset_id)
    WHERE kind = 'video';

-- 3. Jobs queue & maintenance indexes
CREATE INDEX IF NOT EXISTS jobs_claim_kind_idx
    ON jobs (kind, priority ASC, run_after ASC, id ASC)
    WHERE state = 'queued';

CREATE INDEX IF NOT EXISTS jobs_finished_updated_idx
    ON jobs (updated_at)
    WHERE state IN ('done', 'failed');

-- 4. Auth session expiry cleanup index
CREATE INDEX IF NOT EXISTS auth_sessions_expires_idx
    ON auth_sessions (expires_at);

-- 5. Multi-version uniqueness safety
CREATE UNIQUE INDEX IF NOT EXISTS media_versions_item_label_uidx
    ON media_versions (item_id, label);
