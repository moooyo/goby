-- Wave 0 (PR-0C): Persist deterministic sidecar state digest on media_assets
-- so unchanged sidecars newer than the media file do not trigger infinite
-- metadata_import / subtitle_extract rescan storms.

ALTER TABLE media_assets
    ADD COLUMN IF NOT EXISTS sidecar_digest TEXT NOT NULL DEFAULT '';
