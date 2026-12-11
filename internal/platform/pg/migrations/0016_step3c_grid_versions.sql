-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Step 3c Library Grid Versions (v16)
-- ============================================================================
-- Maintains an exact, transactionally consistent per-library monotonic
-- grid_version via statement-level triggers on catalog_items.
-- Deep library grid pagination (e.g. OFFSET 25,000) can seek directly from
-- stride checkpoints in O(1) while guarding the keyset seek inside the same
-- PG17 MVCC snapshot against library_grid_versions.grid_version, falling back
-- atomically to full OFFSET if any concurrent write changed the library.
-- ============================================================================

CREATE TABLE IF NOT EXISTS library_grid_versions (
    library_id   BIGINT PRIMARY KEY REFERENCES libraries(id) ON DELETE CASCADE,
    grid_version BIGINT NOT NULL DEFAULT 1
);

INSERT INTO library_grid_versions (library_id, grid_version)
SELECT id, 1
FROM libraries
ON CONFLICT (library_id) DO NOTHING;

CREATE OR REPLACE FUNCTION goby_library_grid_versions_ins() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT DISTINCT n.library_id
        FROM new_rows n
        JOIN libraries l ON l.id = n.library_id
        WHERE n.deleted_at IS NULL
        ORDER BY n.library_id ASC
    LOOP
        INSERT INTO library_grid_versions (library_id, grid_version)
        VALUES (rec.library_id, 2)
        ON CONFLICT (library_id) DO UPDATE SET
            grid_version = library_grid_versions.grid_version + 1;
    END LOOP;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_library_grid_versions_del() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT DISTINCT o.library_id
        FROM old_rows o
        JOIN libraries l ON l.id = o.library_id
        WHERE o.deleted_at IS NULL
        ORDER BY o.library_id ASC
    LOOP
        INSERT INTO library_grid_versions (library_id, grid_version)
        VALUES (rec.library_id, 2)
        ON CONFLICT (library_id) DO UPDATE SET
            grid_version = library_grid_versions.grid_version + 1;
    END LOOP;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_library_grid_versions_upd() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT DISTINCT d.library_id
        FROM (
            SELECT o.library_id
            FROM old_rows o
            JOIN new_rows n ON n.id = o.id
            WHERE o.library_id IS DISTINCT FROM n.library_id
               OR o.kind IS DISTINCT FROM n.kind
               OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
               OR o.sort_title IS DISTINCT FROM n.sort_title
               OR o.added_at IS DISTINCT FROM n.added_at
               OR o.premiere_date IS DISTINCT FROM n.premiere_date
               OR o.release_year IS DISTINCT FROM n.release_year
               OR o.community_rating IS DISTINCT FROM n.community_rating
            UNION
            SELECT n.library_id
            FROM old_rows o
            JOIN new_rows n ON n.id = o.id
            WHERE o.library_id IS DISTINCT FROM n.library_id
               OR o.kind IS DISTINCT FROM n.kind
               OR (o.deleted_at IS NULL) IS DISTINCT FROM (n.deleted_at IS NULL)
               OR o.sort_title IS DISTINCT FROM n.sort_title
               OR o.added_at IS DISTINCT FROM n.added_at
               OR o.premiere_date IS DISTINCT FROM n.premiere_date
               OR o.release_year IS DISTINCT FROM n.release_year
               OR o.community_rating IS DISTINCT FROM n.community_rating
        ) d
        JOIN libraries l ON l.id = d.library_id
        ORDER BY d.library_id ASC
    LOOP
        INSERT INTO library_grid_versions (library_id, grid_version)
        VALUES (rec.library_id, 2)
        ON CONFLICT (library_id) DO UPDATE SET
            grid_version = library_grid_versions.grid_version + 1;
    END LOOP;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_items_grid_ver_ins_trg ON catalog_items;
CREATE TRIGGER catalog_items_grid_ver_ins_trg
    AFTER INSERT ON catalog_items
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_library_grid_versions_ins();

DROP TRIGGER IF EXISTS catalog_items_grid_ver_del_trg ON catalog_items;
CREATE TRIGGER catalog_items_grid_ver_del_trg
    AFTER DELETE ON catalog_items
    REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_library_grid_versions_del();

DROP TRIGGER IF EXISTS catalog_items_grid_ver_upd_trg ON catalog_items;
CREATE TRIGGER catalog_items_grid_ver_upd_trg
    AFTER UPDATE ON catalog_items
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_library_grid_versions_upd();
