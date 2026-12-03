-- Track per-library dirty scopes for system-event driven tasks while keeping
-- task_system_events as durable monotonic wakeup counters and preserving
-- full-library fallback for global/unscoped events and scheduled intervals.
CREATE TABLE task_event_scope_cursors (
    event_name text PRIMARY KEY REFERENCES task_system_events(name) ON DELETE CASCADE,
    global_sequence bigint NOT NULL DEFAULT 0 CHECK (global_sequence >= 0),
    scoped_sequence bigint NOT NULL DEFAULT 0 CHECK (scoped_sequence >= 0),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

INSERT INTO task_event_scope_cursors (event_name, global_sequence, scoped_sequence, updated_at)
SELECT name, sequence, 0, occurred_at FROM task_system_events;

CREATE TABLE task_event_library_scopes (
    event_name text NOT NULL REFERENCES task_system_events(name) ON DELETE CASCADE,
    library_id text NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    event_sequence bigint NOT NULL CHECK (event_sequence > 0),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (event_name, library_id)
);

CREATE INDEX task_event_library_scopes_event_seq_idx
    ON task_event_library_scopes (event_name, event_sequence, library_id);
