-- Lock-free invalidation epoch sequences for linearizable in-process hot caches.
-- Column-scoped statement triggers skip routine sessions.last_seen_at touches
-- and steady-state play_sessions.position_ticks heartbeats while advancing the
-- corresponding sequence immediately and lock-free on any authorization,
-- revocation, play-state, or catalog mutation.

CREATE TABLE runtime_invalidation_epochs (
    id smallint PRIMARY KEY CHECK (id = 1),
    auth_epoch bigserial NOT NULL,
    catalog_epoch bigserial NOT NULL
);

INSERT INTO runtime_invalidation_epochs (id) VALUES (1);

CREATE FUNCTION goby_bump_auth_epoch() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_catalog.nextval(pg_catalog.quote_ident(TG_TABLE_SCHEMA) || '.runtime_invalidation_epochs_auth_epoch_seq');
    RETURN NULL;
END
$$;

CREATE FUNCTION goby_bump_auth_epoch_on_play_expiry_shrink() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.expires_at IS DISTINCT FROM OLD.expires_at AND (NEW.expires_at IS NULL OR OLD.expires_at IS NULL OR NEW.expires_at < OLD.expires_at) THEN
        PERFORM pg_catalog.nextval(pg_catalog.quote_ident(TG_TABLE_SCHEMA) || '.runtime_invalidation_epochs_auth_epoch_seq');
    END IF;
    RETURN NULL;
END
$$;

CREATE FUNCTION goby_bump_catalog_epoch() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_catalog.nextval(pg_catalog.quote_ident(TG_TABLE_SCHEMA) || '.runtime_invalidation_epochs_catalog_epoch_seq');
    RETURN NULL;
END
$$;

-- Auth & playback authorization tables.
CREATE TRIGGER users_bump_auth_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON users
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();

CREATE TRIGGER devices_change_bump_auth_epoch
AFTER INSERT OR DELETE OR TRUNCATE ON devices
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();

CREATE TRIGGER devices_update_bump_auth_epoch
AFTER UPDATE OF custom_name, deleted_at ON devices
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();

CREATE TRIGGER sessions_change_bump_auth_epoch
AFTER INSERT OR DELETE OR TRUNCATE ON sessions
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();

CREATE TRIGGER sessions_update_bump_auth_epoch
AFTER UPDATE OF revoked_at, expires_at, user_id, device_id, device_name, device_registry_id, kind, local_auth, token_hash ON sessions
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();

CREATE TRIGGER play_sessions_delete_bump_auth_epoch
AFTER DELETE OR TRUNCATE ON play_sessions
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();

CREATE TRIGGER play_sessions_update_bump_auth_epoch
AFTER UPDATE OF state, item_id, media_source_id, user_id, auth_session_id, device_id, application_client_id, is_dynamic ON play_sessions
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();

CREATE TRIGGER play_sessions_expiry_shrink_bump_auth_epoch
AFTER UPDATE OF expires_at ON play_sessions
FOR EACH ROW EXECUTE FUNCTION goby_bump_auth_epoch_on_play_expiry_shrink();

CREATE TRIGGER client_playback_references_bump_auth_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON client_playback_references
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_auth_epoch();

-- Catalog & media publication tables.
CREATE TRIGGER items_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON items
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER library_roots_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON library_roots
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER media_operations_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON media_operations
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER item_extra_resources_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_extra_resources
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER item_theme_resources_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_theme_resources
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER extra_reserved_paths_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON extra_reserved_paths
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER theme_reserved_paths_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON theme_reserved_paths
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();
