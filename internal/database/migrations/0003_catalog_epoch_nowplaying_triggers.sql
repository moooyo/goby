-- Extend lock-free catalog_epoch invalidation triggers to subtitle, marker,
-- and collection tables read by GetNowPlayingItemsByIDFor so linearizable
-- (auth_epoch, catalog_epoch)-validated NowPlaying item caches stay strictly
-- consistent with every catalog mutation.

CREATE TRIGGER item_subtitles_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_subtitles
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER item_owned_subtitles_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_owned_subtitles
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER item_bitmap_subtitles_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_bitmap_subtitles
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER item_intro_state_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_intro_state
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER item_credits_state_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON item_credits_state
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER media_collections_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON media_collections
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();

CREATE TRIGGER media_collection_entries_bump_catalog_epoch
AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON media_collection_entries
FOR EACH STATEMENT EXECUTE FUNCTION goby_bump_catalog_epoch();
