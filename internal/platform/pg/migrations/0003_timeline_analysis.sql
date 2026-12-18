ALTER TABLE media_assets
    ADD COLUMN timeline_analysis_revision INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN timeline_analysis_blob_key TEXT NOT NULL DEFAULT '';
