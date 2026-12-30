-- Ingest and scrape storage/DB I/O optimizations:
-- 1. Track deterministic sidecar_digest on container catalog_items (series, season)
--    so adding episodes to existing shows skips redundant KindSidecarImport jobs.
-- 2. Partial index for ListLibraryStagePreviews to avoid scanning catalog_items
--    rows with empty stage_previews arrays.
-- 3. Covering partial index for active-asset keyset sweeps and COUNT(*).
ALTER TABLE catalog_items
    ADD COLUMN IF NOT EXISTS sidecar_digest TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS catalog_items_lib_stage_previews_idx
    ON catalog_items (library_id, id)
    WHERE deleted_at IS NULL AND stage_previews <> '[]'::jsonb;

CREATE INDEX IF NOT EXISTS media_assets_lib_active_rel_path_c_idx
    ON media_assets (library_id, rel_path COLLATE "C") INCLUDE (id)
    WHERE status = 'active';
