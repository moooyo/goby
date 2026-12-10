-- P0-1 persistent precomputed container index (goby.idx.v1) blob references.
ALTER TABLE media_assets
    ADD COLUMN IF NOT EXISTS index_blob_key TEXT NOT NULL DEFAULT '';

ALTER TABLE media_assets
    ADD COLUMN IF NOT EXISTS index_version SMALLINT NOT NULL DEFAULT 0;
