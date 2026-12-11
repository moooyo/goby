-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Step 2 Sparse Rollups & Indexes (v12)
-- ============================================================================
-- 1. Decouples container structural totals (container_item_counts) from sparse
--    per-user watched progress (user_container_state) so untouched series show
--    exact unplayed_count without backfilling O(users * containers) rows and
--    ingesting new episodes never writes per-user rows.
-- 2. Adds covering / reverse FK indexes for NextUp, Merge/Split, Delete, and
--    unfiltered Jobs listing; drops redundant premiere index.
-- 3. Normalizes catalog_metadata.genres to lowercase via trigger so native GIN
--    array overlap (&&) queries hit catalog_metadata_genres_gin_idx.
-- ============================================================================

-- 1. User-independent container item counts (maintained on ingest / merge / split / delete).
CREATE TABLE IF NOT EXISTS container_item_counts (
    container_id        BIGINT      NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
    scheme              TEXT        NOT NULL CHECK (scheme IN ('aired', 'dvd', 'absolute', 'custom')),
    total_count         INTEGER     NOT NULL DEFAULT 0 CHECK (total_count >= 0),
    max_parental_rating SMALLINT    NOT NULL DEFAULT 0,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (container_id, scheme)
);

-- 2. Sparse per-user container state (rows exist only for touched containers).
CREATE TABLE IF NOT EXISTS user_container_state (
    user_id        BIGINT      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    container_id   BIGINT      NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
    scheme         TEXT        NOT NULL CHECK (scheme IN ('aired', 'dvd', 'absolute', 'custom')),
    watched_count  INTEGER     NOT NULL DEFAULT 0 CHECK (watched_count >= 0),
    last_played_at TIMESTAMPTZ,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, container_id, scheme)
);

CREATE INDEX IF NOT EXISTS user_container_state_lookup_idx
    ON user_container_state (user_id, scheme, container_id)
    INCLUDE (watched_count, last_played_at);

-- Backfill container_item_counts from existing catalog_orderings.
WITH edges AS (
    SELECT co.parent_id AS container_id, co.scheme, co.item_id
    FROM catalog_orderings co
    JOIN catalog_items ci ON ci.id = co.item_id
    WHERE co.parent_id IS NOT NULL
      AND ci.deleted_at IS NULL
      AND ci.kind IN ('movie', 'episode', 'track', 'other')
    UNION
    SELECT co.series_id AS container_id, co.scheme, co.item_id
    FROM catalog_orderings co
    JOIN catalog_items ci ON ci.id = co.item_id
    WHERE co.series_id IS NOT NULL
      AND ci.deleted_at IS NULL
      AND ci.kind IN ('movie', 'episode', 'track', 'other')
)
INSERT INTO container_item_counts (container_id, scheme, total_count, max_parental_rating, updated_at)
SELECT
    e.container_id,
    e.scheme,
    COUNT(e.item_id)::integer AS total_count,
    COALESCE(MAX(COALESCE(ci.parental_rating, 0)), 0)::smallint AS max_parental_rating,
    now()
FROM edges e
JOIN catalog_items c ON c.id = e.container_id AND c.deleted_at IS NULL
JOIN catalog_items ci ON ci.id = e.item_id
GROUP BY e.container_id, e.scheme
ON CONFLICT (container_id, scheme) DO UPDATE SET
    total_count         = EXCLUDED.total_count,
    max_parental_rating = EXCLUDED.max_parental_rating,
    updated_at          = now();

-- Backfill sparse user_container_state from existing user_item_state.
WITH edges AS (
    SELECT co.parent_id AS container_id, co.scheme, co.item_id
    FROM catalog_orderings co
    JOIN catalog_items ci ON ci.id = co.item_id
    WHERE co.parent_id IS NOT NULL
      AND ci.deleted_at IS NULL
      AND ci.kind IN ('movie', 'episode', 'track', 'other')
    UNION
    SELECT co.series_id AS container_id, co.scheme, co.item_id
    FROM catalog_orderings co
    JOIN catalog_items ci ON ci.id = co.item_id
    WHERE co.series_id IS NOT NULL
      AND ci.deleted_at IS NULL
      AND ci.kind IN ('movie', 'episode', 'track', 'other')
)
INSERT INTO user_container_state (user_id, container_id, scheme, watched_count, last_played_at, updated_at)
SELECT
    uis.user_id,
    e.container_id,
    e.scheme,
    COUNT(e.item_id) FILTER (WHERE uis.watched)::integer AS watched_count,
    MAX(uis.last_played_at) AS last_played_at,
    now()
FROM user_item_state uis
JOIN edges e ON e.item_id = uis.item_id
JOIN catalog_items c ON c.id = e.container_id AND c.deleted_at IS NULL
WHERE uis.watched OR uis.last_played_at IS NOT NULL
GROUP BY uis.user_id, e.container_id, e.scheme
HAVING COUNT(e.item_id) FILTER (WHERE uis.watched) > 0 OR MAX(uis.last_played_at) IS NOT NULL
ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
    watched_count  = EXCLUDED.watched_count,
    last_played_at = EXCLUDED.last_played_at,
    updated_at     = now();

-- Retire legacy monolithic user_container_rollup (clean-room, zero legacy compat).
DROP TABLE IF EXISTS user_container_rollup;

-- 3. High-impact query and reverse FK indexes.
CREATE INDEX IF NOT EXISTS user_item_state_resume_v2_idx
    ON user_item_state (user_id, last_played_at DESC NULLS LAST, item_id DESC)
    WHERE position_ms > 0 AND NOT watched;

CREATE INDEX IF NOT EXISTS user_item_state_watched_recent_idx
    ON user_item_state (user_id, last_played_at DESC NULLS LAST, item_id)
    WHERE watched;

CREATE INDEX IF NOT EXISTS user_item_state_item_idx
    ON user_item_state (item_id);

CREATE INDEX IF NOT EXISTS catalog_orderings_parent_rev_idx
    ON catalog_orderings (parent_id)
    WHERE parent_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS catalog_orderings_series_rev_idx
    ON catalog_orderings (series_id)
    WHERE series_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS collection_entries_item_idx
    ON collection_entries (item_id);

CREATE INDEX IF NOT EXISTS jobs_updated_idx
    ON jobs (updated_at DESC, id DESC);

DROP INDEX IF EXISTS catalog_items_lib_premiere_idx;

-- 4. Lowercase catalog_metadata.genres invariant so native GIN && queries use
--    catalog_metadata_genres_gin_idx without unnest()/lower() fallback.
UPDATE catalog_metadata
SET genres = ARRAY(SELECT lower(btrim(g)) FROM unnest(genres) AS g WHERE btrim(g) <> '')
WHERE array_length(genres, 1) > 0;

CREATE OR REPLACE FUNCTION goby_normalize_catalog_tags_trigger() RETURNS trigger AS $$
BEGIN
    IF NEW.tags IS NOT NULL AND array_length(NEW.tags, 1) > 0 THEN
        NEW.tags := ARRAY(SELECT lower(btrim(t)) FROM unnest(NEW.tags) AS t WHERE btrim(t) <> '');
    END IF;
    IF NEW.genres IS NOT NULL AND array_length(NEW.genres, 1) > 0 THEN
        NEW.genres := ARRAY(SELECT lower(btrim(g)) FROM unnest(NEW.genres) AS g WHERE btrim(g) <> '');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_metadata_normalize_tags_trg ON catalog_metadata;
CREATE TRIGGER catalog_metadata_normalize_tags_trg
    BEFORE INSERT OR UPDATE OF tags, genres ON catalog_metadata
    FOR EACH ROW EXECUTE FUNCTION goby_normalize_catalog_tags_trigger();

-- 5. Rewrite v_version_playable_summary without LATERAL/ARRAY_AGG so PostgreSQL
--    17 pushes item_id predicates straight onto media_versions_item_idx when
--    joined from small paginated CTEs (page_durations).
CREATE OR REPLACE VIEW v_version_playable_summary AS
SELECT
    mv.id AS version_id,
    mv.item_id,
    mv.is_default,
    COALESCE(
        (
            SELECT SUM(CASE WHEN ps.end_ms > ps.start_ms THEN ps.end_ms - ps.start_ms ELSE ma.duration_ms END)::bigint
            FROM playable_segments ps
            JOIN media_assets ma
              ON ma.id = ps.asset_id
             AND ma.status = 'active'
            WHERE ps.version_id = mv.id
        ),
        (
            SELECT SUM(ma.duration_ms)::bigint
            FROM media_assets ma
            WHERE ma.version_id = mv.id
              AND ma.status = 'active'
        ),
        0::bigint
    ) AS duration_ms,
    COALESCE(
        (
            SELECT ps.asset_id
            FROM playable_segments ps
            JOIN media_assets ma
              ON ma.id = ps.asset_id
             AND ma.status = 'active'
            WHERE ps.version_id = mv.id
            ORDER BY ps.part_index ASC, ps.asset_id ASC
            LIMIT 1
        ),
        (
            SELECT ma.id
            FROM media_assets ma
            WHERE ma.version_id = mv.id
              AND ma.status = 'active'
            ORDER BY ma.part_index ASC, ma.id ASC
            LIMIT 1
        )
    ) AS primary_asset_id
FROM media_versions mv
WHERE EXISTS (
    SELECT 1
    FROM playable_segments ps
    JOIN media_assets ma
      ON ma.id = ps.asset_id
     AND ma.status = 'active'
    WHERE ps.version_id = mv.id
) OR EXISTS (
    SELECT 1
    FROM media_assets ma
    WHERE ma.version_id = mv.id
      AND ma.status = 'active'
);
