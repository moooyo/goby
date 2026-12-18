-- The catalog rail follows display titles, including Chinese pinyin and
-- numeric collation. Keep these indexes separate from protocol-neutral sort_title.
CREATE COLLATION public.goby_pinyin (provider = icu, locale = 'zh-Hans-u-co-pinyin-kn');

CREATE FUNCTION public.goby_catalog_title(title text, sort_title text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE STRICT
RETURN COALESCE(NULLIF(btrim(title, E' \t\n\r\f\013'), ''), btrim(sort_title, E' \t\n\r\f\013'));

CREATE FUNCTION public.goby_catalog_pinyin_letter(title text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE STRICT
AS $$ SELECT CASE
    WHEN left(title, 1) COLLATE "C" BETWEEN 'A' AND 'Z'
      OR left(title, 1) COLLATE "C" BETWEEN 'a' AND 'z'
        THEN upper(left(title, 1) COLLATE "C")
    -- ICU Chinese collation reserves U+FDD0 followed by the Latin initial
    -- as an index boundary. Do not use ordinary Han characters as anchors:
    -- that drops characters that sort before the chosen first example.
    WHEN left(title, 1) COLLATE "C" ~ '^[㐀-䶿一-鿿豈-﫿𠀀-𳑹]$'
        THEN COALESCE((SELECT chr(i)
            FROM generate_series(90, 65, -1) AS i
            WHERE left(title, 1) COLLATE public.goby_pinyin >= (U&'\FDD0' || chr(i)) COLLATE public.goby_pinyin
            LIMIT 1), '#')
    ELSE '#'
END $$;

CREATE INDEX catalog_items_lib_pinyin_active_idx ON catalog_items (
    library_id, (public.goby_catalog_pinyin_letter(public.goby_catalog_title(title, sort_title))) COLLATE "C",
    (public.goby_catalog_title(title, sort_title)) COLLATE public.goby_pinyin, id
) WHERE deleted_at IS NULL;

CREATE INDEX catalog_items_lib_kind_pinyin_active_idx ON catalog_items (
    library_id, kind, (public.goby_catalog_pinyin_letter(public.goby_catalog_title(title, sort_title))) COLLATE "C",
    (public.goby_catalog_title(title, sort_title)) COLLATE public.goby_pinyin, id
) WHERE deleted_at IS NULL;
