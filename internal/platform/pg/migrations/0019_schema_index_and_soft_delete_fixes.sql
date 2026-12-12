-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Index & Soft-Delete Hygiene (v19)
-- ============================================================================
-- 1. Drop the duplicate partial index user_item_state_resume_v2_idx left behind
--    by migration 0012 after migration 0017 introduced the identical
--    user_item_state_resume_ordered_idx on
--    (user_id, last_played_at DESC NULLS LAST, item_id DESC)
--    WHERE position_ms > 0 AND NOT watched.
-- 2. Replace the unconditional table-level UNIQUE (library_id, canonical_key)
--    constraint on catalog_items with a partial unique index scoped to active
--    (non-soft-deleted) rows so re-ingesting an item after soft delete no
--    longer collides with the archived row.
-- ============================================================================

-- 1. Remove duplicate Home Resume partial index to eliminate double write cost
--    on every in-progress playback heartbeat flush.
DROP INDEX IF EXISTS user_item_state_resume_v2_idx;

-- 2. Convert catalog_items (library_id, canonical_key) uniqueness to active-only.
DO $$
DECLARE
    con_name text;
BEGIN
    SELECT c.conname
      INTO con_name
      FROM pg_constraint c
      JOIN pg_class t ON t.oid = c.conrelid
      JOIN pg_namespace n ON n.oid = t.relnamespace
     WHERE n.nspname = current_schema()
       AND t.relname = 'catalog_items'
       AND c.contype = 'u'
       AND (
           SELECT array_agg(a.attname::text ORDER BY u.ord)
             FROM unnest(c.conkey) WITH ORDINALITY AS u(attnum, ord)
             JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = u.attnum
       ) = ARRAY['library_id', 'canonical_key'];

    IF con_name IS NOT NULL THEN
        EXECUTE format('ALTER TABLE catalog_items DROP CONSTRAINT %I', con_name);
    END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS catalog_items_lib_canonical_active_uidx
    ON catalog_items (library_id, canonical_key)
    WHERE deleted_at IS NULL;
