-- Materialize scan-discovered .goby-previews/<itemId> sidecars onto catalog_items
-- so Home and Detail stage-preview discovery serves strictly from the Hot Plane
-- (PostgreSQL + DerivedBlobs) with zero browse-time media storage access.
ALTER TABLE catalog_items
    ADD COLUMN IF NOT EXISTS stage_previews JSONB NOT NULL DEFAULT '[]'::jsonb;
