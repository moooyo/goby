-- Bound automatic retries for pending local NFO and artwork ingest rows so
-- permanently unreadable or malformed sidecars stop re-reading media storage
-- every hour until a later scan observes a changed source or directory.
ALTER TABLE local_metadata_ingest
    ADD COLUMN nfo_attempts integer NOT NULL DEFAULT 0 CHECK (nfo_attempts >= 0),
    ADD COLUMN nfo_retry_at timestamptz NOT NULL DEFAULT '-infinity',
    ADD COLUMN images_attempts integer NOT NULL DEFAULT 0 CHECK (images_attempts >= 0),
    ADD COLUMN images_retry_at timestamptz NOT NULL DEFAULT '-infinity';
