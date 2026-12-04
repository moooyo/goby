-- Replace the unused items_sort_idx (built with the database default collation
-- while catalog queries order with COLLATE "C") with C-collated catalog sort
-- indexes, add timeline indexes for items browsing and Items/Latest, and add
-- partial/library indexes on task_run_children for execution busy checks and
-- per-library stop-history lookups.
DROP INDEX items_sort_idx;

CREATE INDEX items_library_sort_idx
    ON items (library_id, lower(sort_name) COLLATE "C", id COLLATE "C")
    WHERE type <> 'CollectionFolder';

CREATE INDEX items_type_sort_idx
    ON items (type, lower(sort_name) COLLATE "C", id COLLATE "C");

CREATE INDEX items_type_created_idx
    ON items (type, created_at DESC, id);

CREATE INDEX items_library_type_created_idx
    ON items (library_id, type, created_at DESC, id);

CREATE INDEX task_run_children_active_exec_idx
    ON task_run_children (run_id)
    WHERE state IN ('queued', 'running') AND executor_token IS NOT NULL;

CREATE INDEX task_run_children_library_run_idx
    ON task_run_children (library_id, run_id)
    WHERE library_id <> '';
