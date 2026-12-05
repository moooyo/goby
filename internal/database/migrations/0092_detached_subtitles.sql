ALTER TABLE item_subtitles
    ADD COLUMN detached boolean NOT NULL DEFAULT false;

CREATE INDEX item_subtitles_detached_active_idx
    ON item_subtitles(item_id) WHERE active AND detached;
