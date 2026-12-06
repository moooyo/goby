-- Add pure-SQL immutable bigram GIN indexes on items.name and
-- catalog_entities.name to accelerate Search/Hints substring queries across
-- both ASCII and CJK titles without requiring non-plpgsql PostgreSQL extensions.
CREATE FUNCTION goby_search_grams(input text) RETURNS text[]
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT COALESCE(
        ARRAY(
            SELECT DISTINCT substr(lower(input), pos, 2)
            FROM generate_series(1, GREATEST(char_length(lower(input)) - 1, 0)) AS pos
        ),
        ARRAY[]::text[]
    )
$$;

CREATE INDEX items_name_grams_gin_idx
    ON items USING gin (goby_search_grams(name))
    WHERE type <> 'CollectionFolder';

CREATE INDEX catalog_entities_name_grams_gin_idx
    ON catalog_entities USING gin (goby_search_grams(name));
