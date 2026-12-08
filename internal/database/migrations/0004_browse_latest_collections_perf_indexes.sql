-- Performance indexes for TV/Movie library browsing, DateCreated sorting,
-- pure-TV QueryLatest, large-user-count Favorites/Played lookups, and
-- large-user-count Playlist/BoxSet authorization.

CREATE INDEX items_library_type_created_desc_idx
    ON items (library_id, type, created_at DESC, id DESC);

CREATE INDEX items_type_created_desc_idx
    ON items (type, created_at DESC, id DESC);

CREATE INDEX items_library_type_sort_idx
    ON items (library_id, type, lower(sort_name) COLLATE "C", id COLLATE "C")
    WHERE (type <> 'CollectionFolder');

CREATE INDEX user_item_data_played_idx
    ON user_item_data (user_id, item_id)
    WHERE played;

CREATE INDEX user_item_data_favorite_idx
    ON user_item_data (user_id, item_id)
    WHERE is_favorite;

CREATE INDEX user_item_data_favorite_or_likes_idx
    ON user_item_data (user_id, item_id)
    WHERE (is_favorite OR likes IS TRUE);

CREATE INDEX user_item_data_likes_idx
    ON user_item_data (user_id, likes, item_id)
    WHERE (likes IS NOT NULL);

CREATE INDEX entity_user_data_favorite_idx
    ON entity_user_data (user_id, entity_id)
    WHERE (is_favorite OR likes IS TRUE);

CREATE INDEX media_collections_public_kind_idx
    ON media_collections (kind, item_id)
    WHERE is_public;

CREATE INDEX media_collections_owner_kind_idx
    ON media_collections (owner_id, kind, item_id);
