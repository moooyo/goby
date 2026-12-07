-- Extend lock-free catalog_epoch invalidation triggers to entity and artwork
-- tables so linearizable in-process catalog caches (such as genre collage
-- manifests) stay strictly consistent with every metadata, entity, and artwork
-- mutation, and index Primary sidecar roots to avoid item_images Seq Scans.

CREATE TRIGGER item_images_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_images
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER item_entities_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_entities
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER catalog_entities_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON catalog_entities
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER artwork_state_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON artwork_state
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER artwork_images_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON artwork_images
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER item_provider_images_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_provider_images
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER item_embedded_artwork_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_embedded_artwork
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE INDEX item_images_primary_root_idx
    ON item_images (root_id)
    WHERE image_type = 'Primary' AND image_index = 0;
