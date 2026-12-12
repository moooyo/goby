-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Retire In-DB Search Engine & Add
-- Monotonic search_seq for Embedded Tantivy Sync (v20)
-- ============================================================================
-- Search and arbitrary multi-facet catalog browsing are now served by the
-- node-local resident Rust Tantivy engine (cmd/goby-search). This migration:
--   1. Drops all 14 hand-rolled search/posting/grid_version triggers and their
--      PL/pgSQL helper functions (eliminating regex + posting write amplification
--      and library_grid_versions row-lock serialization during ingest).
--   2. Drops all 5 hand-rolled search/version tables:
--      catalog_item_cjk_bigrams, catalog_item_search_tokens,
--      catalog_item_genres, library_genre_counts, library_grid_versions.
--   3. Drops all 9 search/trigram/BM25/year GIN & prefix indexes and the
--      cjk_bigrams column on catalog_items.
--   4. Adds a lock-free O(1) monotonic catalog_items.search_seq column +
--      B-tree index + lightweight nextval() bump triggers on catalog_items and
--      catalog_metadata so each node resumes exact incremental Tantivy sync
--      from its persisted last_seq without periodic full rebuilds.
-- ============================================================================

-- 1. Drop hand-rolled search, posting, genre-count, and grid-version triggers.
DROP TRIGGER IF EXISTS catalog_items_search_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_search_ins_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_search_upd_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_cjk_bigrams_ins_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_cjk_bigrams_upd_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_search_tokens_ins_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_search_tokens_upd_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_grid_ver_ins_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_grid_ver_del_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_grid_ver_upd_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_genres_upd_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_items_genres_del_trg ON catalog_items;
DROP TRIGGER IF EXISTS catalog_metadata_genres_ins_trg ON catalog_metadata;
DROP TRIGGER IF EXISTS catalog_metadata_genres_del_trg ON catalog_metadata;
DROP TRIGGER IF EXISTS catalog_metadata_genres_upd_trg ON catalog_metadata;

DROP FUNCTION IF EXISTS goby_catalog_items_search_trigger();
DROP FUNCTION IF EXISTS goby_extract_cjk_bigrams(text);
DROP FUNCTION IF EXISTS goby_cjk_bigrams_table_ins();
DROP FUNCTION IF EXISTS goby_cjk_bigrams_table_upd();
DROP FUNCTION IF EXISTS goby_extract_search_tokens(text);
DROP FUNCTION IF EXISTS goby_search_tokens_table_ins();
DROP FUNCTION IF EXISTS goby_search_tokens_table_upd();
DROP FUNCTION IF EXISTS goby_library_grid_versions_ins();
DROP FUNCTION IF EXISTS goby_library_grid_versions_del();
DROP FUNCTION IF EXISTS goby_library_grid_versions_upd();
DROP FUNCTION IF EXISTS goby_catalog_metadata_genres_ins();
DROP FUNCTION IF EXISTS goby_catalog_metadata_genres_del();
DROP FUNCTION IF EXISTS goby_catalog_metadata_genres_upd();
DROP FUNCTION IF EXISTS goby_catalog_items_genres_upd();
DROP FUNCTION IF EXISTS goby_catalog_items_genres_del_row();

-- 2. Drop hand-rolled inverted posting and grid-version tables.
DROP TABLE IF EXISTS catalog_item_cjk_bigrams;
DROP TABLE IF EXISTS catalog_item_search_tokens;
DROP TABLE IF EXISTS catalog_item_genres;
DROP TABLE IF EXISTS library_genre_counts;
DROP TABLE IF EXISTS library_grid_versions;

-- 3. Drop heavy GIN trigram / CJK / BM25 / prefix / year search indexes and cjk_bigrams column.
DROP INDEX IF EXISTS catalog_items_title_trgm_idx;
DROP INDEX IF EXISTS catalog_items_original_title_trgm_idx;
DROP INDEX IF EXISTS catalog_items_search_text_trgm_idx;
DROP INDEX IF EXISTS catalog_items_cjk_bigrams_gin_idx;
DROP INDEX IF EXISTS catalog_items_bm25_idx;
DROP INDEX IF EXISTS catalog_items_title_lower_c_idx;
DROP INDEX IF EXISTS catalog_items_orig_title_lower_c_idx;
DROP INDEX IF EXISTS catalog_items_lib_year_sort_active_idx;
DROP INDEX IF EXISTS catalog_items_release_year_idx;

ALTER TABLE catalog_items
    DROP COLUMN IF EXISTS cjk_bigrams;

-- 4. Monotonic O(1) search_seq for exact cursor-based Tantivy incremental sync.
CREATE SEQUENCE IF NOT EXISTS catalog_items_search_seq_seq;

ALTER TABLE catalog_items
    ADD COLUMN IF NOT EXISTS search_seq BIGINT NOT NULL DEFAULT nextval('catalog_items_search_seq_seq');

CREATE INDEX IF NOT EXISTS catalog_items_search_seq_idx
    ON catalog_items (search_seq);

CREATE OR REPLACE FUNCTION goby_catalog_items_bump_search_seq() RETURNS trigger AS $$
BEGIN
    NEW.search_seq := nextval('catalog_items_search_seq_seq');
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_items_bump_search_seq_trg ON catalog_items;
CREATE TRIGGER catalog_items_bump_search_seq_trg
    BEFORE UPDATE OF library_id, kind, title, sort_title, original_title,
                     release_year, premiere_date, community_rating,
                     parental_rating, deleted_at, updated_at
    ON catalog_items
    FOR EACH ROW EXECUTE FUNCTION goby_catalog_items_bump_search_seq();

CREATE OR REPLACE FUNCTION goby_catalog_metadata_bump_search_seq() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        UPDATE catalog_items
           SET search_seq = nextval('catalog_items_search_seq_seq')
         WHERE id = OLD.item_id;
        RETURN OLD;
    END IF;
    UPDATE catalog_items
       SET search_seq = nextval('catalog_items_search_seq_seq')
     WHERE id = NEW.item_id;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_metadata_bump_search_seq_trg ON catalog_metadata;
CREATE TRIGGER catalog_metadata_bump_search_seq_trg
    AFTER INSERT OR UPDATE OR DELETE ON catalog_metadata
    FOR EACH ROW EXECUTE FUNCTION goby_catalog_metadata_bump_search_seq();
