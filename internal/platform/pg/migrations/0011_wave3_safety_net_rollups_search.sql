-- Wave 3 (PR-3A): Schema safety net (soft delete, append-only playback_events
-- and audit_logs, multi-root storage_backends + library_roots, orphan media_assets
-- GC partial index), transactional user_container_rollup, and normalized
-- search_text with conditional pg_trgm / ParadeDB pg_search BM25 indexing.

-- 1. Soft delete columns and active-row partial indexes.
ALTER TABLE libraries
    ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;

ALTER TABLE catalog_items
    ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;

ALTER TABLE collections
    ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS libraries_active_idx
    ON libraries (id)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS catalog_items_library_active_idx
    ON catalog_items (library_id, kind, id)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS collections_active_idx
    ON collections (kind, id)
    WHERE deleted_at IS NULL;

-- 2. Append-only playback_events log.
CREATE TABLE IF NOT EXISTS playback_events (
    id            BIGSERIAL PRIMARY KEY,
    user_id       BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    item_id       BIGINT NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
    asset_id      BIGINT,
    session_id    BIGINT,
    event_kind    TEXT NOT NULL CHECK (event_kind IN ('start', 'stop', 'watched', 'unwatched')),
    position_ms   BIGINT NOT NULL DEFAULT 0,
    duration_ms   BIGINT NOT NULL DEFAULT 0,
    client_name   TEXT NOT NULL DEFAULT '',
    device_id     TEXT NOT NULL DEFAULT '',
    delivery_tier TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS playback_events_user_created_idx
    ON playback_events (user_id, created_at DESC);

CREATE INDEX IF NOT EXISTS playback_events_item_created_idx
    ON playback_events (item_id, created_at DESC);

-- 3. Append-only audit_logs table.
CREATE TABLE IF NOT EXISTS audit_logs (
    id            BIGSERIAL PRIMARY KEY,
    actor_user_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
    action        TEXT NOT NULL,
    target_kind   TEXT NOT NULL DEFAULT '',
    target_id     BIGINT,
    request_id    TEXT NOT NULL DEFAULT '',
    detail        JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS audit_logs_created_idx
    ON audit_logs (created_at DESC);

CREATE INDEX IF NOT EXISTS audit_logs_actor_created_idx
    ON audit_logs (actor_user_id, created_at DESC);

-- 4. Multi-root storage abstraction (storage_backends + library_roots) with
--    idempotent backfill from existing libraries.
CREATE TABLE IF NOT EXISTS storage_backends (
    id         BIGSERIAL PRIMARY KEY,
    name       TEXT NOT NULL UNIQUE,
    kind       TEXT NOT NULL CHECK (kind IN ('posix', 's3')),
    uri        TEXT NOT NULL,
    config     JSONB NOT NULL DEFAULT '{}'::jsonb,
    status     TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'degraded', 'disabled')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS library_roots (
    library_id BIGINT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    backend_id BIGINT NOT NULL REFERENCES storage_backends(id) ON DELETE RESTRICT,
    subpath    TEXT NOT NULL DEFAULT '',
    priority   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (library_id, backend_id, subpath)
);

INSERT INTO storage_backends (name, kind, uri)
SELECT
    'lib-' || l.id,
    CASE WHEN lower(l.storage_uri) LIKE 's3://%' THEN 's3' ELSE 'posix' END,
    l.storage_uri
FROM libraries l
ON CONFLICT (name) DO NOTHING;

INSERT INTO library_roots (library_id, backend_id, subpath, priority)
SELECT
    l.id,
    sb.id,
    '',
    0
FROM libraries l
JOIN storage_backends sb ON sb.name = 'lib-' || l.id
ON CONFLICT (library_id, backend_id, subpath) DO NOTHING;

-- 5. Partial index for orphaned media_assets garbage collection.
CREATE INDEX IF NOT EXISTS media_assets_orphan_gc_idx
    ON media_assets (id)
    WHERE version_id IS NULL;

-- 6. Transactional per-user container rollup table and covering lookup index.
CREATE TABLE IF NOT EXISTS user_container_rollup (
    user_id        BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    container_id   BIGINT NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
    scheme         TEXT NOT NULL DEFAULT 'aired',
    total_count    INTEGER NOT NULL DEFAULT 0,
    watched_count  INTEGER NOT NULL DEFAULT 0,
    unplayed_count INTEGER NOT NULL DEFAULT 0,
    last_played_at TIMESTAMPTZ,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, container_id, scheme)
);

CREATE INDEX IF NOT EXISTS user_container_rollup_lookup_idx
    ON user_container_rollup (user_id, scheme, container_id)
    INCLUDE (total_count, watched_count, unplayed_count, last_played_at);

-- 7. Normalized search_text column, idempotent backfill, conditional pg_trgm
--    GIN index, and conditional ParadeDB pg_search BM25 index.
ALTER TABLE catalog_items
    ADD COLUMN IF NOT EXISTS search_text TEXT NOT NULL DEFAULT '';

UPDATE catalog_items ci
SET search_text = btrim(lower(concat_ws(
    ' ',
    NULLIF(ci.title, ''),
    NULLIF(ci.original_title, ''),
    CASE WHEN ci.release_year > 0 THEN ci.release_year::text ELSE NULL END,
    NULLIF(array_to_string(COALESCE(cm.tags, '{}'::text[]), ' '), ''),
    NULLIF(array_to_string(COALESCE(cm.genres, '{}'::text[]), ' '), '')
)))
FROM (
    SELECT
        ci2.id,
        cm2.tags,
        cm2.genres
    FROM catalog_items ci2
    LEFT JOIN catalog_metadata cm2 ON cm2.item_id = ci2.id
    WHERE ci2.search_text = ''
) cm
WHERE ci.id = cm.id
  AND ci.search_text = '';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm') THEN
        CREATE INDEX IF NOT EXISTS catalog_items_search_text_trgm_idx
            ON catalog_items USING GIN (search_text gin_trgm_ops);
    END IF;
EXCEPTION
    WHEN insufficient_privilege OR undefined_object THEN
        NULL;
END $$;

DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS pg_search;
EXCEPTION
    WHEN insufficient_privilege OR undefined_file OR feature_not_supported THEN
        NULL;
END $$;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_search') THEN
        CREATE INDEX IF NOT EXISTS catalog_items_bm25_idx
            ON catalog_items
            USING bm25 (id, library_id, kind, parental_rating, title, original_title, search_text)
            WITH (key_field = 'id');
    END IF;
EXCEPTION
    WHEN insufficient_privilege OR undefined_object OR undefined_function OR feature_not_supported THEN
        NULL;
END $$;

-- 8. Guarantee lowercase tag invariant on write so native GIN && overlap queries
--    remain 100% case-insensitive even for direct SQL writes.
CREATE OR REPLACE FUNCTION goby_normalize_catalog_tags_trigger() RETURNS trigger AS $$
BEGIN
    IF NEW.tags IS NOT NULL AND array_length(NEW.tags, 1) > 0 THEN
        NEW.tags := ARRAY(SELECT lower(btrim(t)) FROM unnest(NEW.tags) AS t WHERE btrim(t) <> '');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_normalize_user_blocked_tags_trigger() RETURNS trigger AS $$
BEGIN
    IF NEW.blocked_tags IS NOT NULL AND array_length(NEW.blocked_tags, 1) > 0 THEN
        NEW.blocked_tags := ARRAY(SELECT lower(btrim(t)) FROM unnest(NEW.blocked_tags) AS t WHERE btrim(t) <> '');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS catalog_metadata_normalize_tags_trg ON catalog_metadata;
CREATE TRIGGER catalog_metadata_normalize_tags_trg
    BEFORE INSERT OR UPDATE OF tags ON catalog_metadata
    FOR EACH ROW EXECUTE FUNCTION goby_normalize_catalog_tags_trigger();

DROP TRIGGER IF EXISTS users_normalize_blocked_tags_trg ON users;
CREATE TRIGGER users_normalize_blocked_tags_trg
    BEFORE INSERT OR UPDATE OF blocked_tags ON users
    FOR EACH ROW EXECUTE FUNCTION goby_normalize_user_blocked_tags_trigger();
