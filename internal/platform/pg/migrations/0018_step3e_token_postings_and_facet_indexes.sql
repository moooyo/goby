-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Step 3e Token & Facet Indexes (v18)
-- ============================================================================
-- 1. Pre-sorted per-library ASCII alphanumeric token posting table
--    (catalog_item_search_tokens) with
--      PRIMARY KEY (token, library_id, sort_title_lower, item_id) INCLUDE (kind)
--    so non-prefix English/ASCII mid-title word searches (e.g. "Odyssey")
--    execute an O(LIMIT) Index-Only Scan instead of heap-fetching and sorting
--    thousands of pg_trgm GIN candidates.
-- 2. Pre-sorted per-library genre posting table (catalog_item_genres) plus
--    O(1) trigger-maintained library_genre_counts so hot genre grids (e.g.
--    Genres=Sci-Fi) resolve total_count in O(1) and page rows in O(LIMIT).
-- 3. Partial active covering index on (library_id, release_year,
--    lower(sort_title) COLLATE "C", id) INCLUDE (kind) for O(LIMIT) release-year
--    grids without materializing a matched CTE.
-- ============================================================================

-- 1. ASCII alphanumeric token extraction & pre-sorted posting table.
CREATE OR REPLACE FUNCTION goby_extract_search_tokens(raw TEXT) RETURNS TEXT[] AS $$
    SELECT COALESCE(
        ARRAY(
            SELECT DISTINCT tok
            FROM unnest(string_to_array(btrim(COALESCE(raw, '')), ' ')) AS tok
            WHERE char_length(tok) BETWEEN 2 AND 48
              AND tok ~ '^[a-z0-9]+$'
            ORDER BY tok
        ),
        '{}'::text[]
    );
$$ LANGUAGE sql IMMUTABLE STRICT;

CREATE TABLE IF NOT EXISTS catalog_item_search_tokens (
    token            TEXT   COLLATE "C" NOT NULL,
    library_id       BIGINT NOT NULL,
    sort_title_lower TEXT   COLLATE "C" NOT NULL,
    item_id          BIGINT NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
    kind             TEXT   NOT NULL,
    PRIMARY KEY (token, library_id, sort_title_lower, item_id) INCLUDE (kind)
);

CREATE INDEX IF NOT EXISTS catalog_item_search_tokens_item_idx
    ON catalog_item_search_tokens (item_id);

INSERT INTO catalog_item_search_tokens (token, library_id, sort_title_lower, item_id, kind)
SELECT
    tok COLLATE "C",
    ci.library_id,
    lower(ci.sort_title) COLLATE "C",
    ci.id,
    ci.kind
FROM catalog_items ci,
     LATERAL unnest(goby_extract_search_tokens(ci.search_text)) AS tok
WHERE ci.deleted_at IS NULL
  AND ci.search_text <> ''
ON CONFLICT (token, library_id, sort_title_lower, item_id) DO UPDATE SET
    kind = EXCLUDED.kind;

CREATE OR REPLACE FUNCTION goby_search_tokens_table_ins() RETURNS trigger AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM new_rows WHERE deleted_at IS NULL AND search_text <> '') THEN
        RETURN NULL;
    END IF;
    INSERT INTO catalog_item_search_tokens (token, library_id, sort_title_lower, item_id, kind)
    SELECT
        tok COLLATE "C",
        n.library_id,
        lower(n.sort_title) COLLATE "C",
        n.id,
        n.kind
    FROM new_rows n,
         LATERAL unnest(goby_extract_search_tokens(n.search_text)) AS tok
    WHERE n.deleted_at IS NULL
      AND n.search_text <> ''
    ORDER BY tok COLLATE "C" ASC, n.library_id ASC, lower(n.sort_title) COLLATE "C" ASC, n.id ASC
    ON CONFLICT (token, library_id, sort_title_lower, item_id) DO UPDATE SET
        kind = EXCLUDED.kind;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_search_tokens_table_upd() RETURNS trigger AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM old_rows o
        JOIN new_rows n ON n.id = o.id
        WHERE o.search_text IS DISTINCT FROM n.search_text
           OR o.sort_title IS DISTINCT FROM n.sort_title
           OR o.library_id IS DISTINCT FROM n.library_id
           OR o.kind IS DISTINCT FROM n.kind
           OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
    ) THEN
        RETURN NULL;
    END IF;

    DELETE FROM catalog_item_search_tokens
    WHERE item_id IN (
        SELECT n.id
        FROM old_rows o
        JOIN new_rows n ON n.id = o.id
        WHERE o.search_text IS DISTINCT FROM n.search_text
           OR o.sort_title IS DISTINCT FROM n.sort_title
           OR o.library_id IS DISTINCT FROM n.library_id
           OR o.kind IS DISTINCT FROM n.kind
           OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
    );

    INSERT INTO catalog_item_search_tokens (token, library_id, sort_title_lower, item_id, kind)
    SELECT
        tok COLLATE "C",
        n.library_id,
        lower(n.sort_title) COLLATE "C",
        n.id,
        n.kind
    FROM old_rows o
    JOIN new_rows n ON n.id = o.id,
         LATERAL unnest(goby_extract_search_tokens(n.search_text)) AS tok
    WHERE n.deleted_at IS NULL
      AND n.search_text <> ''
      AND (
          o.search_text IS DISTINCT FROM n.search_text
          OR o.sort_title IS DISTINCT FROM n.sort_title
          OR o.library_id IS DISTINCT FROM n.library_id
          OR o.kind IS DISTINCT FROM n.kind
          OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
      )
    ORDER BY tok COLLATE "C" ASC, n.library_id ASC, lower(n.sort_title) COLLATE "C" ASC, n.id ASC
    ON CONFLICT (token, library_id, sort_title_lower, item_id) DO UPDATE SET
        kind = EXCLUDED.kind;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_items_search_tokens_ins_trg ON catalog_items;
CREATE TRIGGER catalog_items_search_tokens_ins_trg
    AFTER INSERT ON catalog_items
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_search_tokens_table_ins();

DROP TRIGGER IF EXISTS catalog_items_search_tokens_upd_trg ON catalog_items;
CREATE TRIGGER catalog_items_search_tokens_upd_trg
    AFTER UPDATE ON catalog_items
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_search_tokens_table_upd();

-- 2. Pre-sorted genre posting table and exact MVCC library_genre_counts.
CREATE TABLE IF NOT EXISTS catalog_item_genres (
    genre            TEXT   COLLATE "C" NOT NULL,
    library_id       BIGINT NOT NULL,
    sort_title_lower TEXT   COLLATE "C" NOT NULL,
    item_id          BIGINT NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
    kind             TEXT   NOT NULL,
    PRIMARY KEY (genre, library_id, sort_title_lower, item_id) INCLUDE (kind)
);

CREATE INDEX IF NOT EXISTS catalog_item_genres_item_idx
    ON catalog_item_genres (item_id);

CREATE TABLE IF NOT EXISTS library_genre_counts (
    library_id BIGINT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    kind       TEXT   NOT NULL,
    genre      TEXT   COLLATE "C" NOT NULL,
    item_count INTEGER NOT NULL DEFAULT 0 CHECK (item_count >= 0),
    PRIMARY KEY (library_id, kind, genre)
);

INSERT INTO catalog_item_genres (genre, library_id, sort_title_lower, item_id, kind)
SELECT DISTINCT
    lower(btrim(g)) COLLATE "C",
    ci.library_id,
    lower(ci.sort_title) COLLATE "C",
    ci.id,
    ci.kind
FROM catalog_metadata cm
JOIN catalog_items ci ON ci.id = cm.item_id
CROSS JOIN LATERAL unnest(cm.genres) AS g
WHERE ci.deleted_at IS NULL
  AND btrim(g) <> ''
ON CONFLICT (genre, library_id, sort_title_lower, item_id) DO UPDATE SET
    kind = EXCLUDED.kind;

INSERT INTO library_genre_counts (library_id, kind, genre, item_count)
SELECT library_id, kind, genre, COUNT(*)::integer
FROM catalog_item_genres
GROUP BY library_id, kind, genre
ON CONFLICT (library_id, kind, genre) DO UPDATE SET
    item_count = EXCLUDED.item_count;

CREATE OR REPLACE FUNCTION goby_catalog_metadata_genres_ins() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM new_rows WHERE cardinality(genres) > 0) THEN
        RETURN NULL;
    END IF;

    INSERT INTO catalog_item_genres (genre, library_id, sort_title_lower, item_id, kind)
    SELECT DISTINCT
        lower(btrim(g)) COLLATE "C",
        ci.library_id,
        lower(ci.sort_title) COLLATE "C",
        ci.id,
        ci.kind
    FROM new_rows n
    JOIN catalog_items ci ON ci.id = n.item_id AND ci.deleted_at IS NULL
    CROSS JOIN LATERAL unnest(n.genres) AS g
    WHERE btrim(g) <> ''
    ORDER BY 1 ASC, 2 ASC, 3 ASC, 4 ASC
    ON CONFLICT (genre, library_id, sort_title_lower, item_id) DO UPDATE SET
        kind = EXCLUDED.kind;

    FOR rec IN
        SELECT d.library_id, d.kind, d.genre, COUNT(*)::integer AS delta
        FROM (
            SELECT DISTINCT ci.library_id, ci.kind, lower(btrim(g)) COLLATE "C" AS genre, ci.id
            FROM new_rows n
            JOIN catalog_items ci ON ci.id = n.item_id AND ci.deleted_at IS NULL
            CROSS JOIN LATERAL unnest(n.genres) AS g
            WHERE btrim(g) <> ''
        ) d
        GROUP BY d.library_id, d.kind, d.genre
        ORDER BY d.library_id ASC, d.kind ASC, d.genre ASC
    LOOP
        INSERT INTO library_genre_counts (library_id, kind, genre, item_count)
        VALUES (rec.library_id, rec.kind, rec.genre, rec.delta)
        ON CONFLICT (library_id, kind, genre) DO UPDATE SET
            item_count = library_genre_counts.item_count + EXCLUDED.item_count;
    END LOOP;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_catalog_metadata_genres_del() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM old_rows WHERE cardinality(genres) > 0) THEN
        RETURN NULL;
    END IF;

    FOR rec IN
        SELECT g.library_id, g.kind, g.genre, COUNT(*)::integer AS delta
        FROM catalog_item_genres g
        WHERE g.item_id IN (SELECT item_id FROM old_rows WHERE cardinality(genres) > 0)
        GROUP BY g.library_id, g.kind, g.genre
        ORDER BY g.library_id ASC, g.kind ASC, g.genre ASC
    LOOP
        UPDATE library_genre_counts
        SET item_count = GREATEST(0, item_count - rec.delta)
        WHERE library_id = rec.library_id AND kind = rec.kind AND genre = rec.genre;
    END LOOP;

    DELETE FROM catalog_item_genres
    WHERE item_id IN (SELECT item_id FROM old_rows WHERE cardinality(genres) > 0);
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_catalog_metadata_genres_upd() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM old_rows o
        JOIN new_rows n ON n.item_id = o.item_id
        WHERE o.genres IS DISTINCT FROM n.genres
    ) THEN
        RETURN NULL;
    END IF;

    FOR rec IN
        SELECT d.library_id, d.kind, d.genre, SUM(d.delta)::integer AS delta
        FROM (
            SELECT g.library_id, g.kind, g.genre, -1 AS delta
            FROM catalog_item_genres g
            WHERE g.item_id IN (
                SELECT n.item_id
                FROM old_rows o
                JOIN new_rows n ON n.item_id = o.item_id
                WHERE o.genres IS DISTINCT FROM n.genres
            )
            UNION ALL
            SELECT DISTINCT ci.library_id, ci.kind, lower(btrim(gen)) COLLATE "C" AS genre, 1 AS delta
            FROM old_rows o
            JOIN new_rows n ON n.item_id = o.item_id
            JOIN catalog_items ci ON ci.id = n.item_id AND ci.deleted_at IS NULL
            CROSS JOIN LATERAL unnest(n.genres) AS gen
            WHERE o.genres IS DISTINCT FROM n.genres
              AND btrim(gen) <> ''
        ) d
        GROUP BY d.library_id, d.kind, d.genre
        HAVING SUM(d.delta) <> 0
        ORDER BY d.library_id ASC, d.kind ASC, d.genre ASC
    LOOP
        IF rec.delta > 0 THEN
            INSERT INTO library_genre_counts (library_id, kind, genre, item_count)
            VALUES (rec.library_id, rec.kind, rec.genre, rec.delta)
            ON CONFLICT (library_id, kind, genre) DO UPDATE SET
                item_count = library_genre_counts.item_count + EXCLUDED.item_count;
        ELSE
            UPDATE library_genre_counts
            SET item_count = GREATEST(0, item_count + rec.delta)
            WHERE library_id = rec.library_id AND kind = rec.kind AND genre = rec.genre;
        END IF;
    END LOOP;

    DELETE FROM catalog_item_genres
    WHERE item_id IN (
        SELECT n.item_id
        FROM old_rows o
        JOIN new_rows n ON n.item_id = o.item_id
        WHERE o.genres IS DISTINCT FROM n.genres
    );

    INSERT INTO catalog_item_genres (genre, library_id, sort_title_lower, item_id, kind)
    SELECT DISTINCT
        lower(btrim(gen)) COLLATE "C",
        ci.library_id,
        lower(ci.sort_title) COLLATE "C",
        ci.id,
        ci.kind
    FROM old_rows o
    JOIN new_rows n ON n.item_id = o.item_id
    JOIN catalog_items ci ON ci.id = n.item_id AND ci.deleted_at IS NULL
    CROSS JOIN LATERAL unnest(n.genres) AS gen
    WHERE o.genres IS DISTINCT FROM n.genres
      AND btrim(gen) <> ''
    ORDER BY 1 ASC, 2 ASC, 3 ASC, 4 ASC
    ON CONFLICT (genre, library_id, sort_title_lower, item_id) DO UPDATE SET
        kind = EXCLUDED.kind;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_catalog_items_genres_upd() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM old_rows o
        JOIN new_rows n ON n.id = o.id
        JOIN catalog_metadata cm ON cm.item_id = n.id AND cardinality(cm.genres) > 0
        WHERE o.library_id IS DISTINCT FROM n.library_id
           OR o.kind IS DISTINCT FROM n.kind
           OR o.sort_title IS DISTINCT FROM n.sort_title
           OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
    ) THEN
        RETURN NULL;
    END IF;

    FOR rec IN
        SELECT d.library_id, d.kind, d.genre, SUM(d.delta)::integer AS delta
        FROM (
            SELECT g.library_id, g.kind, g.genre, -1 AS delta
            FROM catalog_item_genres g
            WHERE g.item_id IN (
                SELECT n.id
                FROM old_rows o
                JOIN new_rows n ON n.id = o.id
                WHERE o.library_id IS DISTINCT FROM n.library_id
                   OR o.kind IS DISTINCT FROM n.kind
                   OR o.sort_title IS DISTINCT FROM n.sort_title
                   OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
            )
            UNION ALL
            SELECT DISTINCT n.library_id, n.kind, lower(btrim(gen)) COLLATE "C" AS genre, 1 AS delta
            FROM old_rows o
            JOIN new_rows n ON n.id = o.id
            JOIN catalog_metadata cm ON cm.item_id = n.id
            CROSS JOIN LATERAL unnest(cm.genres) AS gen
            WHERE n.deleted_at IS NULL
              AND btrim(gen) <> ''
              AND (
                  o.library_id IS DISTINCT FROM n.library_id
                  OR o.kind IS DISTINCT FROM n.kind
                  OR o.sort_title IS DISTINCT FROM n.sort_title
                  OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
              )
        ) d
        GROUP BY d.library_id, d.kind, d.genre
        HAVING SUM(d.delta) <> 0
        ORDER BY d.library_id ASC, d.kind ASC, d.genre ASC
    LOOP
        IF rec.delta > 0 THEN
            INSERT INTO library_genre_counts (library_id, kind, genre, item_count)
            VALUES (rec.library_id, rec.kind, rec.genre, rec.delta)
            ON CONFLICT (library_id, kind, genre) DO UPDATE SET
                item_count = library_genre_counts.item_count + EXCLUDED.item_count;
        ELSE
            UPDATE library_genre_counts
            SET item_count = GREATEST(0, item_count + rec.delta)
            WHERE library_id = rec.library_id AND kind = rec.kind AND genre = rec.genre;
        END IF;
    END LOOP;

    DELETE FROM catalog_item_genres
    WHERE item_id IN (
        SELECT n.id
        FROM old_rows o
        JOIN new_rows n ON n.id = o.id
        WHERE o.library_id IS DISTINCT FROM n.library_id
           OR o.kind IS DISTINCT FROM n.kind
           OR o.sort_title IS DISTINCT FROM n.sort_title
           OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
    );

    INSERT INTO catalog_item_genres (genre, library_id, sort_title_lower, item_id, kind)
    SELECT DISTINCT
        lower(btrim(gen)) COLLATE "C",
        n.library_id,
        lower(n.sort_title) COLLATE "C",
        n.id,
        n.kind
    FROM old_rows o
    JOIN new_rows n ON n.id = o.id
    JOIN catalog_metadata cm ON cm.item_id = n.id
    CROSS JOIN LATERAL unnest(cm.genres) AS gen
    WHERE n.deleted_at IS NULL
      AND btrim(gen) <> ''
      AND (
          o.library_id IS DISTINCT FROM n.library_id
          OR o.kind IS DISTINCT FROM n.kind
          OR o.sort_title IS DISTINCT FROM n.sort_title
          OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
      )
    ORDER BY 1 ASC, 2 ASC, 3 ASC, 4 ASC
    ON CONFLICT (genre, library_id, sort_title_lower, item_id) DO UPDATE SET
        kind = EXCLUDED.kind;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_catalog_items_genres_del_row() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    IF OLD.deleted_at IS NOT NULL THEN
        RETURN OLD;
    END IF;
    FOR rec IN
        SELECT genre
        FROM catalog_item_genres
        WHERE item_id = OLD.id
        ORDER BY genre ASC
    LOOP
        UPDATE library_genre_counts
        SET item_count = GREATEST(0, item_count - 1)
        WHERE library_id = OLD.library_id AND kind = OLD.kind AND genre = rec.genre;
    END LOOP;
    DELETE FROM catalog_item_genres WHERE item_id = OLD.id;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_metadata_genres_ins_trg ON catalog_metadata;
CREATE TRIGGER catalog_metadata_genres_ins_trg
    AFTER INSERT ON catalog_metadata
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_catalog_metadata_genres_ins();

DROP TRIGGER IF EXISTS catalog_metadata_genres_del_trg ON catalog_metadata;
CREATE TRIGGER catalog_metadata_genres_del_trg
    AFTER DELETE ON catalog_metadata
    REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_catalog_metadata_genres_del();

DROP TRIGGER IF EXISTS catalog_metadata_genres_upd_trg ON catalog_metadata;
CREATE TRIGGER catalog_metadata_genres_upd_trg
    AFTER UPDATE ON catalog_metadata
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_catalog_metadata_genres_upd();

DROP TRIGGER IF EXISTS catalog_items_genres_upd_trg ON catalog_items;
CREATE TRIGGER catalog_items_genres_upd_trg
    AFTER UPDATE ON catalog_items
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_catalog_items_genres_upd();

DROP TRIGGER IF EXISTS catalog_items_genres_del_trg ON catalog_items;
CREATE TRIGGER catalog_items_genres_del_trg
    BEFORE DELETE ON catalog_items
    FOR EACH ROW EXECUTE FUNCTION goby_catalog_items_genres_del_row();

-- 3. Partial active covering index for O(LIMIT) release-year grids.
CREATE INDEX IF NOT EXISTS catalog_items_lib_year_sort_active_idx
    ON catalog_items (library_id, release_year, lower(sort_title) COLLATE "C", id)
    INCLUDE (kind)
    WHERE deleted_at IS NULL AND release_year IS NOT NULL;
