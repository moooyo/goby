-- Per-library auto-poster and hover preview clip toggles plus revision-fenced
-- background sweep state on media_assets (avoiding per-asset rows in jobs).
ALTER TABLE libraries
    ADD COLUMN IF NOT EXISTS auto_poster_enabled  BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS auto_preview_enabled BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE media_assets
    ADD COLUMN IF NOT EXISTS auto_poster_revision       INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS auto_poster_attempts       INTEGER NOT NULL DEFAULT 0 CHECK (auto_poster_attempts >= 0),
    ADD COLUMN IF NOT EXISTS auto_poster_next_retry_at  TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS auto_preview_revision      INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS auto_preview_attempts      INTEGER NOT NULL DEFAULT 0 CHECK (auto_preview_attempts >= 0),
    ADD COLUMN IF NOT EXISTS auto_preview_next_retry_at TIMESTAMPTZ;

-- Sparse partial indexes with literal `< 5` matching maxAutoMediaAttempts in Go
-- so PostgreSQL generic plans always use index scans.
CREATE INDEX IF NOT EXISTS media_assets_auto_poster_pending_idx
    ON media_assets (library_id, id ASC)
    WHERE status = 'active'
      AND probe_source = 'rust'
      AND auto_poster_revision < media_revision
      AND auto_poster_attempts < 5;

CREATE INDEX IF NOT EXISTS media_assets_auto_preview_pending_idx
    ON media_assets (library_id, id ASC)
    WHERE status = 'active'
      AND probe_source = 'rust'
      AND auto_preview_revision < media_revision
      AND auto_preview_attempts < 5;
