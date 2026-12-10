-- Wave 3 (PR-C3): 100% Memory/SQL semantic parity, lowercase tag normalization,
-- conditional pg_trgm search indexes, and shared playable_segments summary view.

-- 1. Normalize existing tags to lowercase so RAM and SQL comparisons are identical.
UPDATE users
SET blocked_tags = ARRAY(SELECT lower(btrim(t)) FROM unnest(blocked_tags) AS t WHERE btrim(t) <> '')
WHERE array_length(blocked_tags, 1) > 0;

UPDATE catalog_metadata
SET tags = ARRAY(SELECT lower(btrim(t)) FROM unnest(tags) AS t WHERE btrim(t) <> '')
WHERE array_length(tags, 1) > 0;

-- 2. Safely enable pg_trgm when server privileges and extension files permit,
--    and create trigram GIN indexes on catalog_items titles for fallback search.
DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS pg_trgm;
EXCEPTION
    WHEN insufficient_privilege OR undefined_file THEN
        NULL;
END $$;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm') THEN
        CREATE INDEX IF NOT EXISTS catalog_items_title_trgm_idx
            ON catalog_items USING GIN (title gin_trgm_ops);
        CREATE INDEX IF NOT EXISTS catalog_items_original_title_trgm_idx
            ON catalog_items USING GIN (original_title gin_trgm_ops);
    END IF;
EXCEPTION
    WHEN insufficient_privilege OR undefined_object THEN
        NULL;
END $$;

-- 3. Covering index on playable_segments (version_id, part_index) and shared view
--    summarizing per-version playable duration and primary asset_id across
--    playable_segments + active media_assets (with fallback for direct assets).
CREATE INDEX IF NOT EXISTS playable_segments_version_part_idx
    ON playable_segments (version_id, part_index)
    INCLUDE (asset_id, start_ms, end_ms);

CREATE OR REPLACE VIEW v_version_playable_summary AS
SELECT
    mv.id AS version_id,
    mv.item_id,
    mv.is_default,
    COALESCE(seg.duration_ms, fallback.duration_ms, 0::bigint) AS duration_ms,
    COALESCE(seg.primary_asset_id, fallback.primary_asset_id) AS primary_asset_id
FROM media_versions mv
LEFT JOIN LATERAL (
    SELECT
        SUM(CASE WHEN ps.end_ms > ps.start_ms THEN ps.end_ms - ps.start_ms ELSE ma.duration_ms END)::bigint AS duration_ms,
        (ARRAY_AGG(ps.asset_id ORDER BY ps.part_index ASC, ps.asset_id ASC))[1] AS primary_asset_id
    FROM playable_segments ps
    JOIN media_assets ma
        ON ma.id = ps.asset_id
       AND ma.status = 'active'
    WHERE ps.version_id = mv.id
) seg ON TRUE
LEFT JOIN LATERAL (
    SELECT
        SUM(ma.duration_ms)::bigint AS duration_ms,
        (ARRAY_AGG(ma.id ORDER BY ma.part_index ASC, ma.id ASC))[1] AS primary_asset_id
    FROM media_assets ma
    WHERE ma.version_id = mv.id
      AND ma.status = 'active'
      AND seg.primary_asset_id IS NULL
) fallback ON TRUE
WHERE seg.primary_asset_id IS NOT NULL OR fallback.primary_asset_id IS NOT NULL;
