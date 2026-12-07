-- Maintain an exact, contention-free 64-shard MVCC row counter for
-- activity_entries so unfiltered admin activity queries compute exact totals
-- without scanning the full activity_entries table or index, and add targeted
-- indexes for active playback sessions and session listing order.

CREATE TABLE activity_entry_counts (
    shard smallint PRIMARY KEY CHECK (shard >= 0 AND shard < 64),
    row_count bigint NOT NULL DEFAULT 0
);

INSERT INTO activity_entry_counts (shard, row_count)
SELECT s.shard::smallint, COALESCE(c.cnt, 0)
FROM generate_series(0, 63) AS s(shard)
LEFT JOIN (
    SELECT (id & 63)::smallint AS shard, count(*) AS cnt
    FROM activity_entries
    GROUP BY 1
) AS c ON c.shard = s.shard;

CREATE FUNCTION goby_activity_entry_counts_insert() RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    delta bigint;
BEGIN
    SELECT count(*) INTO delta FROM new_rows;
    IF delta > 0 THEN
        EXECUTE format(
            'UPDATE %I.activity_entry_counts SET row_count = row_count + $1 WHERE shard = $2',
            TG_TABLE_SCHEMA
        ) USING delta, (pg_backend_pid() & 63)::smallint;
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION goby_activity_entry_counts_delete() RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    delta bigint;
BEGIN
    SELECT count(*) INTO delta FROM old_rows;
    IF delta > 0 THEN
        EXECUTE format(
            'UPDATE %I.activity_entry_counts SET row_count = row_count - $1 WHERE shard = $2',
            TG_TABLE_SCHEMA
        ) USING delta, (pg_backend_pid() & 63)::smallint;
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION goby_activity_entry_counts_truncate() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    EXECUTE format('UPDATE %I.activity_entry_counts SET row_count = 0', TG_TABLE_SCHEMA);
    RETURN NULL;
END;
$$;

CREATE TRIGGER activity_entries_count_insert
AFTER INSERT ON activity_entries
REFERENCING NEW TABLE AS new_rows
FOR EACH STATEMENT EXECUTE FUNCTION goby_activity_entry_counts_insert();

CREATE TRIGGER activity_entries_count_delete
AFTER DELETE ON activity_entries
REFERENCING OLD TABLE AS old_rows
FOR EACH STATEMENT EXECUTE FUNCTION goby_activity_entry_counts_delete();

CREATE TRIGGER activity_entries_count_truncate
AFTER TRUNCATE ON activity_entries
FOR EACH STATEMENT EXECUTE FUNCTION goby_activity_entry_counts_truncate();

CREATE INDEX play_sessions_active_state_idx
    ON play_sessions (auth_session_id, application_client_id, updated_at DESC, id DESC)
    WHERE state IN ('Prepared', 'Playing', 'Paused');

CREATE INDEX sessions_created_id_idx
    ON sessions (created_at DESC, id DESC);
