-- P3-2: Playable segments (multi-episode / multi-part mapping) and normalized external-ID lookup index.

CREATE TABLE IF NOT EXISTS playable_segments (
    version_id   BIGINT  NOT NULL REFERENCES media_versions(id) ON DELETE CASCADE,
    part_index   INTEGER NOT NULL DEFAULT 0 CHECK (part_index >= 0),
    asset_id     BIGINT  NOT NULL REFERENCES media_assets(id) ON DELETE CASCADE,
    start_ms     BIGINT  NOT NULL DEFAULT 0 CHECK (start_ms >= 0),
    end_ms       BIGINT  NOT NULL DEFAULT 0 CHECK (end_ms = 0 OR end_ms > start_ms),
    playlist_ref TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (version_id, part_index)
);

CREATE INDEX IF NOT EXISTS playable_segments_asset_idx
    ON playable_segments (asset_id, version_id);

INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms)
SELECT version_id, part_index, id, 0, duration_ms
FROM media_assets
ON CONFLICT (version_id, part_index) DO NOTHING;

CREATE TABLE IF NOT EXISTS catalog_item_external_ids (
    item_id  BIGINT NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
    provider TEXT   NOT NULL,
    ext_id   TEXT   NOT NULL,
    PRIMARY KEY (item_id, provider)
);

CREATE INDEX IF NOT EXISTS catalog_item_external_ids_lookup_idx
    ON catalog_item_external_ids (provider, ext_id, item_id);
