-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Step 3b O(K) CJK Bigram Search (v15)
-- ============================================================================
-- 1. Adds a pre-sorted per-library CJK bigram posting table
--    (catalog_item_cjk_bigrams) with
--      PRIMARY KEY (bigram, library_id, sort_title_lower, item_id) INCLUDE (kind)
--    so high-frequency 2-char CJK substring searches execute a pure O(LIMIT)
--    Index-Only Scan per accessible library instead of heap-fetching and
--    sorting thousands of GIN rows. Pure-ASCII items store 0 rows.
-- 2. Adds (library_id, lower(title) COLLATE "C", id) and original_title partial
--    prefix B-Tree indexes so exact/prefix rank tiers (0 and 1) resolve in
--    O(LIMIT) per accessible library before substring tier 2.
-- ============================================================================

-- 1. Exact/prefix active B-Tree indexes for rank 0/1 search matches.
CREATE INDEX IF NOT EXISTS catalog_items_title_lower_c_idx
    ON catalog_items (library_id, lower(title) COLLATE "C", id)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS catalog_items_orig_title_lower_c_idx
    ON catalog_items (library_id, lower(original_title) COLLATE "C", id)
    WHERE deleted_at IS NULL AND original_title <> '';

-- 2. Pre-sorted per-library CJK bigram posting table (empty for pure-ASCII items).
CREATE TABLE IF NOT EXISTS catalog_item_cjk_bigrams (
    bigram           TEXT   COLLATE "C" NOT NULL,
    library_id       BIGINT NOT NULL,
    sort_title_lower TEXT   COLLATE "C" NOT NULL,
    item_id          BIGINT NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
    kind             TEXT   NOT NULL,
    PRIMARY KEY (bigram, library_id, sort_title_lower, item_id) INCLUDE (kind)
);

CREATE INDEX IF NOT EXISTS catalog_item_cjk_bigrams_item_idx
    ON catalog_item_cjk_bigrams (item_id);

-- Backfill existing active CJK items.
INSERT INTO catalog_item_cjk_bigrams (bigram, library_id, sort_title_lower, item_id, kind)
SELECT
    bg COLLATE "C",
    ci.library_id,
    lower(ci.sort_title) COLLATE "C",
    ci.id,
    ci.kind
FROM catalog_items ci,
     LATERAL unnest(ci.cjk_bigrams) AS bg
WHERE ci.deleted_at IS NULL
  AND cardinality(ci.cjk_bigrams) > 0
ON CONFLICT (bigram, library_id, sort_title_lower, item_id) DO UPDATE SET
    kind = EXCLUDED.kind;

-- Statement-level triggers keep catalog_item_cjk_bigrams 100% MVCC exact with
-- zero work on pure-ASCII bulk ingest.
CREATE OR REPLACE FUNCTION goby_cjk_bigrams_table_ins() RETURNS trigger AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM new_rows WHERE deleted_at IS NULL AND cardinality(cjk_bigrams) > 0) THEN
        RETURN NULL;
    END IF;
    INSERT INTO catalog_item_cjk_bigrams (bigram, library_id, sort_title_lower, item_id, kind)
    SELECT
        bg COLLATE "C",
        n.library_id,
        lower(n.sort_title) COLLATE "C",
        n.id,
        n.kind
    FROM new_rows n,
         LATERAL unnest(n.cjk_bigrams) AS bg
    WHERE n.deleted_at IS NULL
      AND cardinality(n.cjk_bigrams) > 0
    ORDER BY bg COLLATE "C" ASC, n.library_id ASC, lower(n.sort_title) COLLATE "C" ASC, n.id ASC
    ON CONFLICT (bigram, library_id, sort_title_lower, item_id) DO UPDATE SET
        kind = EXCLUDED.kind;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_cjk_bigrams_table_upd() RETURNS trigger AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM old_rows o
        JOIN new_rows n ON n.id = o.id
        WHERE (cardinality(o.cjk_bigrams) > 0 OR cardinality(n.cjk_bigrams) > 0)
          AND (
              o.cjk_bigrams IS DISTINCT FROM n.cjk_bigrams
              OR o.sort_title IS DISTINCT FROM n.sort_title
              OR o.library_id IS DISTINCT FROM n.library_id
              OR o.kind IS DISTINCT FROM n.kind
              OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
          )
    ) THEN
        RETURN NULL;
    END IF;

    DELETE FROM catalog_item_cjk_bigrams
    WHERE item_id IN (
        SELECT n.id
        FROM old_rows o
        JOIN new_rows n ON n.id = o.id
        WHERE (cardinality(o.cjk_bigrams) > 0 OR cardinality(n.cjk_bigrams) > 0)
          AND (
              o.cjk_bigrams IS DISTINCT FROM n.cjk_bigrams
              OR o.sort_title IS DISTINCT FROM n.sort_title
              OR o.library_id IS DISTINCT FROM n.library_id
              OR o.kind IS DISTINCT FROM n.kind
              OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
          )
    );

    INSERT INTO catalog_item_cjk_bigrams (bigram, library_id, sort_title_lower, item_id, kind)
    SELECT
        bg COLLATE "C",
        n.library_id,
        lower(n.sort_title) COLLATE "C",
        n.id,
        n.kind
    FROM old_rows o
    JOIN new_rows n ON n.id = o.id,
         LATERAL unnest(n.cjk_bigrams) AS bg
    WHERE n.deleted_at IS NULL
      AND cardinality(n.cjk_bigrams) > 0
      AND (
          o.cjk_bigrams IS DISTINCT FROM n.cjk_bigrams
          OR o.sort_title IS DISTINCT FROM n.sort_title
          OR o.library_id IS DISTINCT FROM n.library_id
          OR o.kind IS DISTINCT FROM n.kind
          OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
      )
    ORDER BY bg COLLATE "C" ASC, n.library_id ASC, lower(n.sort_title) COLLATE "C" ASC, n.id ASC
    ON CONFLICT (bigram, library_id, sort_title_lower, item_id) DO UPDATE SET
        kind = EXCLUDED.kind;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_items_cjk_bigrams_ins_trg ON catalog_items;
CREATE TRIGGER catalog_items_cjk_bigrams_ins_trg
    AFTER INSERT ON catalog_items
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_cjk_bigrams_table_ins();

DROP TRIGGER IF EXISTS catalog_items_cjk_bigrams_upd_trg ON catalog_items;
CREATE TRIGGER catalog_items_cjk_bigrams_upd_trg
    AFTER UPDATE ON catalog_items
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_cjk_bigrams_table_upd();
