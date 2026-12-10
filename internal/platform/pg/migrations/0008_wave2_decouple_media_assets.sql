-- Wave 2 (PR-M2): Decouple physical media_assets from media_versions cascade deletion.
-- Multi-episode single files (for example S01E01-E02.mkv) share one physical media_assets
-- row across multiple media_versions via playable_segments. Deleting one episode's version
-- must set media_assets.version_id to NULL rather than cascade-deleting the shared physical
-- asset and destroying sibling episodes' playable_segments.

ALTER TABLE media_assets
    ALTER COLUMN version_id DROP NOT NULL;

ALTER TABLE media_assets
    DROP CONSTRAINT IF EXISTS media_assets_version_id_fkey;

ALTER TABLE media_assets
    ADD CONSTRAINT media_assets_version_id_fkey
    FOREIGN KEY (version_id) REFERENCES media_versions(id) ON DELETE SET NULL;
