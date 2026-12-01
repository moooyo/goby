-- Persist optional bounded target paths on scan jobs and coalesce follow-up
-- targeted requests arriving while another scan is active on the same library.
ALTER TABLE scan_jobs
    ADD COLUMN target_paths jsonb NOT NULL DEFAULT '[]'::jsonb
    CHECK (jsonb_typeof(target_paths) = 'array' AND jsonb_array_length(target_paths) <= 32);

CREATE TABLE scan_pending_targets (
    library_id text PRIMARY KEY REFERENCES libraries(id) ON DELETE CASCADE,
    target_paths jsonb NOT NULL DEFAULT '[]'::jsonb
        CHECK (jsonb_typeof(target_paths) = 'array' AND jsonb_array_length(target_paths) <= 32),
    force_probe boolean NOT NULL DEFAULT false,
    updated_at timestamptz NOT NULL DEFAULT now()
);
