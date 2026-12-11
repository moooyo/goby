-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Step 2b Search & Grid Indexes (v13)
-- ============================================================================
-- 1. Partial active sort indexes on catalog_items so Library Grid, Latest, and
--    SortBy queries hit exact ordered index scans with LIMIT even before ANALYZE.
-- 2. Exact MVCC library_item_counts(library_id, kind, item_count) maintained
--    via statement-level transition-table triggers (1 execution per statement,
--    canonical lock order) so unfiltered library grid total_count is O(1).
-- 3. Guaranteed search_text maintenance + CJK bigram GIN index (cjk_bigrams)
--    so 2-char CJK searches (where pg_trgm extracts 0 trigrams) hit GIN directly.
-- 4. Eliminate OR EXISTS SubPlan full-table media_assets hash scans in
--    v_version_playable_summary.
-- ============================================================================

-- 1. Partial active sort indexes (drop superseded non-partial indexes).
CREATE INDEX IF NOT EXISTS catalog_items_lib_sort_active_idx
    ON catalog_items (library_id, lower(sort_title) COLLATE "C", id)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS catalog_items_lib_kind_sort_active_idx
    ON catalog_items (library_id, kind, lower(sort_title) COLLATE "C", id)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS catalog_items_lib_added_active_idx
    ON catalog_items (library_id, added_at DESC, id DESC)
    WHERE deleted_at IS NULL AND kind <> 'season';

CREATE INDEX IF NOT EXISTS catalog_items_lib_added_all_active_idx
    ON catalog_items (library_id, added_at DESC, id DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS catalog_items_lib_rating_active_idx
    ON catalog_items (library_id, community_rating DESC NULLS LAST, id DESC)
    WHERE deleted_at IS NULL;

DROP INDEX IF EXISTS catalog_items_lib_kind_sort_idx;
DROP INDEX IF EXISTS catalog_items_lib_added_idx;
DROP INDEX IF EXISTS catalog_items_lib_rating_idx;

-- 2. Exact MVCC library item counts maintained per SQL statement.
CREATE TABLE IF NOT EXISTS library_item_counts (
    library_id BIGINT  NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    kind       TEXT    NOT NULL,
    item_count INTEGER NOT NULL DEFAULT 0 CHECK (item_count >= 0),
    PRIMARY KEY (library_id, kind)
);

INSERT INTO library_item_counts (library_id, kind, item_count)
SELECT library_id, kind, COUNT(*)::integer
FROM catalog_items
WHERE deleted_at IS NULL
GROUP BY library_id, kind
ON CONFLICT (library_id, kind) DO UPDATE SET
    item_count = EXCLUDED.item_count;

CREATE OR REPLACE FUNCTION goby_library_item_counts_ins() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT d.library_id, d.kind, d.delta
        FROM (
            SELECT library_id, kind, COUNT(*)::integer AS delta
            FROM new_rows
            WHERE deleted_at IS NULL
            GROUP BY library_id, kind
        ) d
        JOIN libraries l ON l.id = d.library_id
        ORDER BY d.library_id ASC, d.kind ASC
    LOOP
        INSERT INTO library_item_counts (library_id, kind, item_count)
        VALUES (rec.library_id, rec.kind, rec.delta)
        ON CONFLICT (library_id, kind) DO UPDATE SET
            item_count = library_item_counts.item_count + EXCLUDED.item_count;
    END LOOP;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_library_item_counts_del() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT d.library_id, d.kind, d.delta
        FROM (
            SELECT library_id, kind, COUNT(*)::integer AS delta
            FROM old_rows
            WHERE deleted_at IS NULL
            GROUP BY library_id, kind
        ) d
        JOIN libraries l ON l.id = d.library_id
        ORDER BY d.library_id ASC, d.kind ASC
    LOOP
        UPDATE library_item_counts
        SET item_count = GREATEST(0, item_count - rec.delta)
        WHERE library_id = rec.library_id AND kind = rec.kind;
    END LOOP;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_library_item_counts_upd() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT d.library_id, d.kind, d.delta
        FROM (
            SELECT library_id, kind, SUM(delta)::integer AS delta
            FROM (
                SELECT library_id, kind, -1 AS delta FROM old_rows WHERE deleted_at IS NULL
                UNION ALL
                SELECT library_id, kind, 1 AS delta FROM new_rows WHERE deleted_at IS NULL
            ) raw_d
            GROUP BY library_id, kind
            HAVING SUM(delta) <> 0
        ) d
        JOIN libraries l ON l.id = d.library_id
        ORDER BY d.library_id ASC, d.kind ASC
    LOOP
        IF rec.delta > 0 THEN
            INSERT INTO library_item_counts (library_id, kind, item_count)
            VALUES (rec.library_id, rec.kind, rec.delta)
            ON CONFLICT (library_id, kind) DO UPDATE SET
                item_count = library_item_counts.item_count + EXCLUDED.item_count;
        ELSE
            UPDATE library_item_counts
            SET item_count = GREATEST(0, item_count + rec.delta)
            WHERE library_id = rec.library_id AND kind = rec.kind;
        END IF;
    END LOOP;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_items_lib_counts_ins_trg ON catalog_items;
CREATE TRIGGER catalog_items_lib_counts_ins_trg
    AFTER INSERT ON catalog_items
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_library_item_counts_ins();

DROP TRIGGER IF EXISTS catalog_items_lib_counts_del_trg ON catalog_items;
CREATE TRIGGER catalog_items_lib_counts_del_trg
    AFTER DELETE ON catalog_items
    REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_library_item_counts_del();

DROP TRIGGER IF EXISTS catalog_items_lib_counts_upd_trg ON catalog_items;
CREATE TRIGGER catalog_items_lib_counts_upd_trg
    AFTER UPDATE ON catalog_items
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_library_item_counts_upd();

-- 3. Always-populated search_text + CJK bigram GIN index for 2-char CJK search.
ALTER TABLE catalog_items
    ADD COLUMN IF NOT EXISTS cjk_bigrams TEXT[] NOT NULL DEFAULT '{}'::text[];

CREATE OR REPLACE FUNCTION goby_extract_cjk_bigrams(raw text) RETURNS text[] AS $$
DECLARE
    s text;
BEGIN
    IF raw IS NULL OR raw = '' OR raw !~ '[^\x00-\x7F]' THEN
        RETURN '{}'::text[];
    END IF;
    s := lower(raw);
    RETURN COALESCE(
        (
            SELECT ARRAY(
                SELECT DISTINCT substring(run FROM i FOR 2)
                FROM regexp_matches(s, '[^\x00-\x7F]{2,}', 'g') AS m(arr),
                     LATERAL unnest(m.arr) AS run,
                     LATERAL generate_series(1, char_length(run) - 1) AS i
            )
        ),
        '{}'::text[]
    );
END;
$$ LANGUAGE plpgsql IMMUTABLE;

CREATE OR REPLACE FUNCTION goby_catalog_items_search_trigger() RETURNS trigger AS $$
BEGIN
    IF NEW.search_text IS NULL OR NEW.search_text = '' THEN
        NEW.search_text := lower(btrim(concat_ws(' ', NEW.title, NULLIF(NEW.original_title, ''))));
    ELSIF TG_OP = 'UPDATE'
      AND (NEW.title IS DISTINCT FROM OLD.title OR NEW.original_title IS DISTINCT FROM OLD.original_title)
      AND NEW.search_text IS NOT DISTINCT FROM OLD.search_text THEN
        NEW.search_text := lower(btrim(concat_ws(' ', NEW.title, NULLIF(NEW.original_title, ''))));
    END IF;
    NEW.cjk_bigrams := goby_extract_cjk_bigrams(NEW.search_text);
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_items_search_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_search_ins_trg ON catalog_items;
CREATE TRIGGER catalog_items_search_ins_trg
    BEFORE INSERT ON catalog_items
    FOR EACH ROW
    WHEN (NEW.search_text = '' OR NEW.search_text ~ '[^\x00-\x7F]')
    EXECUTE FUNCTION goby_catalog_items_search_trigger();

DROP TRIGGER IF EXISTS catalog_items_search_upd_trg ON catalog_items;
CREATE TRIGGER catalog_items_search_upd_trg
    BEFORE UPDATE OF title, original_title, search_text ON catalog_items
    FOR EACH ROW EXECUTE FUNCTION goby_catalog_items_search_trigger();

UPDATE catalog_items
SET search_text = CASE
        WHEN search_text = '' THEN lower(btrim(concat_ws(' ', title, NULLIF(original_title, ''))))
        ELSE search_text
    END,
    cjk_bigrams = goby_extract_cjk_bigrams(
        CASE
            WHEN search_text = '' THEN lower(btrim(concat_ws(' ', title, NULLIF(original_title, ''))))
            ELSE search_text
        END
    )
WHERE search_text = '' OR (search_text ~ '[^\x00-\x7F]' AND cardinality(cjk_bigrams) = 0);

CREATE INDEX IF NOT EXISTS catalog_items_cjk_bigrams_gin_idx
    ON catalog_items USING gin (cjk_bigrams);

-- 4. Covering partial index on media_assets(version_id, part_index, id) INCLUDE (duration_ms)
--    plus short-circuit COALESCE in v_version_playable_summary so PG17 never scans
--    media_assets_pkey or builds global media_assets hash subplans on page_durations.
CREATE INDEX IF NOT EXISTS media_assets_version_active_idx
    ON media_assets (version_id, part_index, id)
    INCLUDE (duration_ms)
    WHERE status = 'active' AND version_id IS NOT NULL;

CREATE OR REPLACE VIEW v_version_playable_summary AS
SELECT
    v.version_id,
    v.item_id,
    v.is_default,
    v.duration_ms,
    v.primary_asset_id
FROM (
    SELECT
        mv.id AS version_id,
        mv.item_id,
        mv.is_default,
        COALESCE(
            (
                SELECT SUM(CASE WHEN ps.end_ms > ps.start_ms THEN ps.end_ms - ps.start_ms ELSE ma.duration_ms END)::bigint
                FROM playable_segments ps
                CROSS JOIN LATERAL (
                    SELECT ma.duration_ms
                    FROM media_assets ma
                    WHERE ma.id = ps.asset_id
                      AND ma.status = 'active'
                    LIMIT 1
                ) ma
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
                CROSS JOIN LATERAL (
                    SELECT ma.id
                    FROM media_assets ma
                    WHERE ma.id = ps.asset_id
                      AND ma.status = 'active'
                    LIMIT 1
                ) ma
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
) v
WHERE v.primary_asset_id IS NOT NULL;
