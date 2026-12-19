ALTER TABLE catalog_items
    ADD COLUMN IF NOT EXISTS has_hlg BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS has_dolby_vision BOOLEAN NOT NULL DEFAULT FALSE;

WITH video_streams AS (
    SELECT
        mv.item_id,
        (
            COALESCE((ms_t.ms->>'dv_profile')::smallint, 0) > 0
            OR lower(COALESCE(ms_t.ms->>'color_transfer', '')) IN ('smpte2084', 'arib-std-b67', 'pq', 'hlg', 'hdr10', 'hdr10+')
            OR lower(COALESCE(ms_t.ms->>'color_space', '')) LIKE '%2020%'
        ) AS is_hdr,
        (
            lower(COALESCE(ms_t.ms->>'color_transfer', '')) IN ('arib-std-b67', 'hlg')
        ) AS is_hlg,
        (
            COALESCE((ms_t.ms->>'dv_profile')::smallint, 0) > 0
        ) AS is_dv
    FROM media_versions mv
    JOIN playable_segments ps ON ps.version_id = mv.id
    JOIN media_assets ma ON ma.id = ps.asset_id AND ma.status = 'active'
    CROSS JOIN LATERAL jsonb_array_elements(ma.streams) AS ms_t(ms)
    WHERE ms_t.ms->>'kind' = 'video'
),
agg AS (
    SELECT
        item_id,
        COALESCE(BOOL_OR(is_hdr), FALSE) AS has_hdr,
        COALESCE(BOOL_OR(is_hlg), FALSE) AS has_hlg,
        COALESCE(BOOL_OR(is_dv), FALSE) AS has_dolby_vision
    FROM video_streams
    GROUP BY item_id
)
UPDATE catalog_items ci
SET has_hdr          = agg.has_hdr,
    has_hlg          = agg.has_hlg,
    has_dolby_vision = agg.has_dolby_vision
FROM agg
WHERE ci.id = agg.item_id
  AND (
    ci.has_hdr IS DISTINCT FROM agg.has_hdr
    OR ci.has_hlg IS DISTINCT FROM agg.has_hlg
    OR ci.has_dolby_vision IS DISTINCT FROM agg.has_dolby_vision
  );
