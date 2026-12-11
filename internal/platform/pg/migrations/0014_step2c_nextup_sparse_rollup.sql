-- ============================================================================
-- Goby Clean-Room PostgreSQL 17 Schema — Step 2c NextUp Sparse Rollups (v14)
-- ============================================================================
-- 1. Extends user_container_state with container_kind and last_watched_* fields
--    so Home NextUp drives directly from an Index-Only Scan on
--    user_container_state_nextup_idx instead of scanning all watched items in
--    user_item_state.
-- 2. Backfills container_kind and last_watched_* from existing user_item_state
--    + catalog_orderings using the exact NextUp ordering:
--    (last_played_at DESC NULLS LAST, group_num DESC, item_num DESC, item_id DESC).
-- 3. Installs statement-level transition-table triggers on user_item_state
--    (AFTER INSERT / AFTER UPDATE / AFTER DELETE) with canonical
--    (user_id ASC, container_id ASC, scheme ASC) lock ordering so
--    user_container_state stays 100% MVCC exact across both application writes
--    and raw SQL mutations without 40P01 deadlocks or heartbeat regressions.
-- ============================================================================

-- 1. Extend user_container_state with container_kind and last_watched_* metadata.
ALTER TABLE user_container_state
    ADD COLUMN IF NOT EXISTS container_kind         TEXT        NOT NULL DEFAULT 'series',
    ADD COLUMN IF NOT EXISTS last_watched_item_id   BIGINT      REFERENCES catalog_items(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS last_watched_group_num INTEGER,
    ADD COLUMN IF NOT EXISTS last_watched_item_num  INTEGER,
    ADD COLUMN IF NOT EXISTS last_watched_at        TIMESTAMPTZ;

-- 2. Backfill container_kind for existing rows and recompute sparse rollups.
UPDATE user_container_state ucs
SET container_kind = c.kind
FROM catalog_items c
WHERE c.id = ucs.container_id
  AND ucs.container_kind IS DISTINCT FROM c.kind;

WITH edges AS (
    SELECT
        anc.container_id,
        c.kind AS container_kind,
        co.scheme,
        co.item_id,
        co.group_num,
        co.item_num
    FROM catalog_orderings co
    JOIN catalog_items ci
      ON ci.id = co.item_id
     AND ci.deleted_at IS NULL
     AND ci.kind IN ('movie', 'episode', 'track', 'other')
    CROSS JOIN LATERAL (
        SELECT co.parent_id AS container_id
        WHERE co.parent_id IS NOT NULL
        UNION ALL
        SELECT co.series_id AS container_id
        WHERE co.series_id IS NOT NULL
          AND (co.parent_id IS NULL OR co.series_id <> co.parent_id)
    ) anc
    JOIN catalog_items c
      ON c.id = anc.container_id
     AND c.deleted_at IS NULL
),
joined AS (
    SELECT
        uis.user_id,
        e.container_id,
        e.container_kind,
        e.scheme,
        e.item_id,
        e.group_num,
        e.item_num,
        uis.watched,
        uis.last_played_at
    FROM user_item_state uis
    JOIN edges e ON e.item_id = uis.item_id
    WHERE uis.watched OR uis.last_played_at IS NOT NULL
),
agg AS (
    SELECT
        j.user_id,
        j.container_id,
        j.container_kind,
        j.scheme,
        COUNT(*) FILTER (WHERE j.watched)::integer AS watched_count,
        MAX(j.last_played_at) AS last_played_at
    FROM joined j
    GROUP BY j.user_id, j.container_id, j.container_kind, j.scheme
),
top_watched AS (
    SELECT DISTINCT ON (j.user_id, j.container_id, j.scheme)
        j.user_id,
        j.container_id,
        j.scheme,
        j.item_id AS last_watched_item_id,
        j.group_num AS last_watched_group_num,
        j.item_num AS last_watched_item_num,
        j.last_played_at AS last_watched_at
    FROM joined j
    WHERE j.watched
    ORDER BY
        j.user_id ASC,
        j.container_id ASC,
        j.scheme ASC,
        j.last_played_at DESC NULLS LAST,
        j.group_num DESC,
        j.item_num DESC,
        j.item_id DESC
)
INSERT INTO user_container_state (
    user_id,
    container_id,
    scheme,
    container_kind,
    watched_count,
    last_played_at,
    last_watched_item_id,
    last_watched_group_num,
    last_watched_item_num,
    last_watched_at,
    updated_at
)
SELECT
    a.user_id,
    a.container_id,
    a.scheme,
    a.container_kind,
    a.watched_count,
    a.last_played_at,
    tw.last_watched_item_id,
    tw.last_watched_group_num,
    tw.last_watched_item_num,
    tw.last_watched_at,
    now()
FROM agg a
JOIN users u ON u.id = a.user_id
LEFT JOIN top_watched tw
  ON tw.user_id = a.user_id
 AND tw.container_id = a.container_id
 AND tw.scheme = a.scheme
ORDER BY a.user_id ASC, a.container_id ASC, a.scheme ASC
ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
    container_kind         = EXCLUDED.container_kind,
    watched_count          = EXCLUDED.watched_count,
    last_played_at         = EXCLUDED.last_played_at,
    last_watched_item_id   = EXCLUDED.last_watched_item_id,
    last_watched_group_num = EXCLUDED.last_watched_group_num,
    last_watched_item_num  = EXCLUDED.last_watched_item_num,
    last_watched_at        = EXCLUDED.last_watched_at,
    updated_at             = now();

-- 3. Covering partial index for sub-millisecond Home NextUp Index-Only Scans.
CREATE INDEX IF NOT EXISTS user_container_state_nextup_idx
    ON user_container_state (user_id, last_watched_at DESC NULLS LAST, container_id ASC)
    INCLUDE (scheme, watched_count, last_watched_group_num, last_watched_item_num, last_watched_item_id)
    WHERE container_kind = 'series' AND watched_count > 0 AND last_watched_item_id IS NOT NULL;

-- 4. Statement-level transition-table triggers keeping user_container_state MVCC exact.
CREATE OR REPLACE FUNCTION goby_user_container_state_ins() RETURNS trigger AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM new_rows
        WHERE watched OR last_played_at IS NOT NULL
    ) THEN
        RETURN NULL;
    END IF;

    WITH relevant AS (
        SELECT
            n.user_id,
            anc.container_id,
            c.kind AS container_kind,
            co.scheme,
            n.item_id,
            n.watched,
            n.last_played_at,
            co.group_num,
            co.item_num
        FROM new_rows n
        JOIN catalog_items item_ci
          ON item_ci.id = n.item_id
         AND item_ci.deleted_at IS NULL
         AND item_ci.kind IN ('movie', 'episode', 'track', 'other')
        JOIN catalog_orderings co
          ON co.item_id = n.item_id
        CROSS JOIN LATERAL (
            SELECT co.parent_id AS container_id
            WHERE co.parent_id IS NOT NULL
            UNION ALL
            SELECT co.series_id AS container_id
            WHERE co.series_id IS NOT NULL
              AND (co.parent_id IS NULL OR co.series_id <> co.parent_id)
        ) anc
        JOIN catalog_items c
          ON c.id = anc.container_id
         AND c.deleted_at IS NULL
        WHERE n.watched OR n.last_played_at IS NOT NULL
    ),
    agg AS (
        SELECT
            r.user_id,
            r.container_id,
            r.container_kind,
            r.scheme,
            COUNT(*) FILTER (WHERE r.watched)::integer AS watched_delta,
            MAX(r.last_played_at) AS max_last_played_at
        FROM relevant r
        GROUP BY r.user_id, r.container_id, r.container_kind, r.scheme
    ),
    top_watched AS (
        SELECT DISTINCT ON (r.user_id, r.container_id, r.scheme)
            r.user_id,
            r.container_id,
            r.scheme,
            r.item_id AS last_watched_item_id,
            r.group_num AS last_watched_group_num,
            r.item_num AS last_watched_item_num,
            r.last_played_at AS last_watched_at
        FROM relevant r
        WHERE r.watched
        ORDER BY
            r.user_id ASC,
            r.container_id ASC,
            r.scheme ASC,
            r.last_played_at DESC NULLS LAST,
            r.group_num DESC,
            r.item_num DESC,
            r.item_id DESC
    )
    INSERT INTO user_container_state (
        user_id,
        container_id,
        scheme,
        container_kind,
        watched_count,
        last_played_at,
        last_watched_item_id,
        last_watched_group_num,
        last_watched_item_num,
        last_watched_at,
        updated_at
    )
    SELECT
        a.user_id,
        a.container_id,
        a.scheme,
        a.container_kind,
        a.watched_delta,
        a.max_last_played_at,
        tw.last_watched_item_id,
        tw.last_watched_group_num,
        tw.last_watched_item_num,
        tw.last_watched_at,
        now()
    FROM agg a
    JOIN users u ON u.id = a.user_id
    LEFT JOIN top_watched tw
      ON tw.user_id = a.user_id
     AND tw.container_id = a.container_id
     AND tw.scheme = a.scheme
    ORDER BY a.user_id ASC, a.container_id ASC, a.scheme ASC
    ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
        container_kind = EXCLUDED.container_kind,
        watched_count  = user_container_state.watched_count + EXCLUDED.watched_count,
        last_played_at = CASE
            WHEN user_container_state.last_played_at IS NULL THEN EXCLUDED.last_played_at
            WHEN EXCLUDED.last_played_at IS NULL THEN user_container_state.last_played_at
            ELSE GREATEST(user_container_state.last_played_at, EXCLUDED.last_played_at)
        END,
        last_watched_item_id = CASE
            WHEN EXCLUDED.last_watched_item_id IS NULL THEN user_container_state.last_watched_item_id
            WHEN user_container_state.last_watched_item_id IS NULL
              OR (
                  COALESCE(EXCLUDED.last_watched_at, '-infinity'::timestamptz),
                  COALESCE(EXCLUDED.last_watched_group_num, 0),
                  COALESCE(EXCLUDED.last_watched_item_num, 0),
                  EXCLUDED.last_watched_item_id
              ) >= (
                  COALESCE(user_container_state.last_watched_at, '-infinity'::timestamptz),
                  COALESCE(user_container_state.last_watched_group_num, 0),
                  COALESCE(user_container_state.last_watched_item_num, 0),
                  user_container_state.last_watched_item_id
              )
            THEN EXCLUDED.last_watched_item_id
            ELSE user_container_state.last_watched_item_id
        END,
        last_watched_group_num = CASE
            WHEN EXCLUDED.last_watched_item_id IS NULL THEN user_container_state.last_watched_group_num
            WHEN user_container_state.last_watched_item_id IS NULL
              OR (
                  COALESCE(EXCLUDED.last_watched_at, '-infinity'::timestamptz),
                  COALESCE(EXCLUDED.last_watched_group_num, 0),
                  COALESCE(EXCLUDED.last_watched_item_num, 0),
                  EXCLUDED.last_watched_item_id
              ) >= (
                  COALESCE(user_container_state.last_watched_at, '-infinity'::timestamptz),
                  COALESCE(user_container_state.last_watched_group_num, 0),
                  COALESCE(user_container_state.last_watched_item_num, 0),
                  user_container_state.last_watched_item_id
              )
            THEN EXCLUDED.last_watched_group_num
            ELSE user_container_state.last_watched_group_num
        END,
        last_watched_item_num = CASE
            WHEN EXCLUDED.last_watched_item_id IS NULL THEN user_container_state.last_watched_item_num
            WHEN user_container_state.last_watched_item_id IS NULL
              OR (
                  COALESCE(EXCLUDED.last_watched_at, '-infinity'::timestamptz),
                  COALESCE(EXCLUDED.last_watched_group_num, 0),
                  COALESCE(EXCLUDED.last_watched_item_num, 0),
                  EXCLUDED.last_watched_item_id
              ) >= (
                  COALESCE(user_container_state.last_watched_at, '-infinity'::timestamptz),
                  COALESCE(user_container_state.last_watched_group_num, 0),
                  COALESCE(user_container_state.last_watched_item_num, 0),
                  user_container_state.last_watched_item_id
              )
            THEN EXCLUDED.last_watched_item_num
            ELSE user_container_state.last_watched_item_num
        END,
        last_watched_at = CASE
            WHEN EXCLUDED.last_watched_item_id IS NULL THEN user_container_state.last_watched_at
            WHEN user_container_state.last_watched_item_id IS NULL
              OR (
                  COALESCE(EXCLUDED.last_watched_at, '-infinity'::timestamptz),
                  COALESCE(EXCLUDED.last_watched_group_num, 0),
                  COALESCE(EXCLUDED.last_watched_item_num, 0),
                  EXCLUDED.last_watched_item_id
              ) >= (
                  COALESCE(user_container_state.last_watched_at, '-infinity'::timestamptz),
                  COALESCE(user_container_state.last_watched_group_num, 0),
                  COALESCE(user_container_state.last_watched_item_num, 0),
                  user_container_state.last_watched_item_id
              )
            THEN EXCLUDED.last_watched_at
            ELSE user_container_state.last_watched_at
        END,
        updated_at = now();

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_user_container_state_del() RETURNS trigger AS $$
DECLARE
    rec RECORD;
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM old_rows
        WHERE watched OR last_played_at IS NOT NULL
    ) THEN
        RETURN NULL;
    END IF;

    -- Lock affected user_container_state rows in canonical order before taking a
    -- fresh READ COMMITTED snapshot of user_item_state so concurrent updates can
    -- never deadlock or overwrite newer committed state with a stale recompute.
    PERFORM 1
    FROM user_container_state ucs
    WHERE (ucs.user_id, ucs.container_id, ucs.scheme) IN (
        SELECT DISTINCT o.user_id, anc.container_id, co.scheme
        FROM old_rows o
        JOIN catalog_orderings co
          ON co.item_id = o.item_id
        CROSS JOIN LATERAL (
            SELECT co.parent_id AS container_id
            WHERE co.parent_id IS NOT NULL
            UNION ALL
            SELECT co.series_id AS container_id
            WHERE co.series_id IS NOT NULL
              AND (co.parent_id IS NULL OR co.series_id <> co.parent_id)
        ) anc
        JOIN catalog_items c
          ON c.id = anc.container_id
         AND c.deleted_at IS NULL
        JOIN users u
          ON u.id = o.user_id
        WHERE o.watched OR o.last_played_at IS NOT NULL
    )
    ORDER BY ucs.user_id ASC, ucs.container_id ASC, ucs.scheme ASC
    FOR UPDATE;

    FOR rec IN
        WITH affected_containers AS MATERIALIZED (
            SELECT DISTINCT
                o.user_id,
                anc.container_id,
                c.kind AS container_kind,
                co.scheme
            FROM old_rows o
            JOIN catalog_orderings co
              ON co.item_id = o.item_id
            CROSS JOIN LATERAL (
                SELECT co.parent_id AS container_id
                WHERE co.parent_id IS NOT NULL
                UNION ALL
                SELECT co.series_id AS container_id
                WHERE co.series_id IS NOT NULL
                  AND (co.parent_id IS NULL OR co.series_id <> co.parent_id)
            ) anc
            JOIN catalog_items c
              ON c.id = anc.container_id
             AND c.deleted_at IS NULL
            JOIN users u
              ON u.id = o.user_id
            WHERE o.watched OR o.last_played_at IS NOT NULL
        ),
        child_states AS MATERIALIZED (
            SELECT
                ac.user_id,
                ac.container_id,
                ac.scheme,
                child_co.item_id,
                child_co.group_num,
                child_co.item_num,
                uis.watched,
                uis.last_played_at
            FROM affected_containers ac
            CROSS JOIN LATERAL (
                SELECT child_co.item_id, child_co.group_num, child_co.item_num
                FROM catalog_orderings child_co
                WHERE child_co.scheme = ac.scheme
                  AND child_co.parent_id = ac.container_id
                UNION ALL
                SELECT child_co.item_id, child_co.group_num, child_co.item_num
                FROM catalog_orderings child_co
                WHERE child_co.scheme = ac.scheme
                  AND child_co.series_id = ac.container_id
                  AND (child_co.parent_id IS NULL OR child_co.parent_id <> ac.container_id)
            ) child_co
            JOIN catalog_items child_ci
              ON child_ci.id = child_co.item_id
             AND child_ci.deleted_at IS NULL
             AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
            JOIN user_item_state uis
              ON uis.user_id = ac.user_id
             AND uis.item_id = child_co.item_id
            WHERE uis.watched OR uis.last_played_at IS NOT NULL
        ),
        agg AS (
            SELECT
                cs.user_id,
                cs.container_id,
                cs.scheme,
                COUNT(*) FILTER (WHERE cs.watched)::integer AS watched_count,
                MAX(cs.last_played_at) AS last_played_at
            FROM child_states cs
            GROUP BY cs.user_id, cs.container_id, cs.scheme
        ),
        top_watched AS (
            SELECT DISTINCT ON (cs.user_id, cs.container_id, cs.scheme)
                cs.user_id,
                cs.container_id,
                cs.scheme,
                cs.item_id AS last_watched_item_id,
                cs.group_num AS last_watched_group_num,
                cs.item_num AS last_watched_item_num,
                cs.last_played_at AS last_watched_at
            FROM child_states cs
            WHERE cs.watched
            ORDER BY
                cs.user_id ASC,
                cs.container_id ASC,
                cs.scheme ASC,
                cs.last_played_at DESC NULLS LAST,
                cs.group_num DESC,
                cs.item_num DESC,
                cs.item_id DESC
        )
        SELECT
            ac.user_id,
            ac.container_id,
            ac.container_kind,
            ac.scheme,
            COALESCE(a.watched_count, 0)::integer AS watched_count,
            a.last_played_at,
            tw.last_watched_item_id,
            tw.last_watched_group_num,
            tw.last_watched_item_num,
            tw.last_watched_at
        FROM affected_containers ac
        LEFT JOIN agg a
          ON a.user_id = ac.user_id
         AND a.container_id = ac.container_id
         AND a.scheme = ac.scheme
        LEFT JOIN top_watched tw
          ON tw.user_id = ac.user_id
         AND tw.container_id = ac.container_id
         AND tw.scheme = ac.scheme
        ORDER BY ac.user_id ASC, ac.container_id ASC, ac.scheme ASC
    LOOP
        IF rec.watched_count = 0 AND rec.last_played_at IS NULL THEN
            DELETE FROM user_container_state
            WHERE user_id = rec.user_id
              AND container_id = rec.container_id
              AND scheme = rec.scheme;
        ELSE
            INSERT INTO user_container_state (
                user_id,
                container_id,
                scheme,
                container_kind,
                watched_count,
                last_played_at,
                last_watched_item_id,
                last_watched_group_num,
                last_watched_item_num,
                last_watched_at,
                updated_at
            )
            VALUES (
                rec.user_id,
                rec.container_id,
                rec.scheme,
                rec.container_kind,
                rec.watched_count,
                rec.last_played_at,
                rec.last_watched_item_id,
                rec.last_watched_group_num,
                rec.last_watched_item_num,
                rec.last_watched_at,
                now()
            )
            ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
                container_kind         = EXCLUDED.container_kind,
                watched_count          = EXCLUDED.watched_count,
                last_played_at         = EXCLUDED.last_played_at,
                last_watched_item_id   = EXCLUDED.last_watched_item_id,
                last_watched_group_num = EXCLUDED.last_watched_group_num,
                last_watched_item_num  = EXCLUDED.last_watched_item_num,
                last_watched_at        = EXCLUDED.last_watched_at,
                updated_at             = now();
        END IF;
    END LOOP;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION goby_user_container_state_upd() RETURNS trigger AS $$
DECLARE
    has_change      boolean;
    needs_recompute boolean;
    rec             RECORD;
BEGIN
    -- Heartbeat & favorite fast-path: skip all container work unless watched
    -- changed, a watched row's last_played_at changed, an unwatched row gained
    -- its first non-null last_played_at, or the row key changed.
    SELECT
        COALESCE(bool_or(
            o.user_id IS NULL
            OR n.user_id IS NULL
            OR o.watched IS DISTINCT FROM n.watched
            OR (n.watched AND o.last_played_at IS DISTINCT FROM n.last_played_at)
            OR (o.last_played_at IS NULL AND n.last_played_at IS NOT NULL)
        ), FALSE),
        COALESCE(bool_or(
            o.user_id IS NULL
            OR n.user_id IS NULL
            OR (o.watched AND NOT n.watched)
            OR (
                o.watched AND n.watched
                AND COALESCE(n.last_played_at, '-infinity'::timestamptz) < COALESCE(o.last_played_at, '-infinity'::timestamptz)
            )
        ), FALSE)
    INTO has_change, needs_recompute
    FROM old_rows o
    FULL OUTER JOIN new_rows n
      ON n.user_id = o.user_id AND n.item_id = o.item_id;

    IF NOT has_change THEN
        RETURN NULL;
    END IF;

    -- O(1) monotonic path for FALSE->TRUE watched transitions, watched re-plays
    -- advancing last_played_at, and first-time non-null last_played_at updates.
    IF NOT needs_recompute THEN
        WITH changed AS (
            SELECT
                n.user_id,
                n.item_id,
                o.watched AS old_watched,
                n.watched AS new_watched,
                n.last_played_at AS new_last_played_at
            FROM old_rows o
            JOIN new_rows n
              ON n.user_id = o.user_id AND n.item_id = o.item_id
            WHERE o.watched IS DISTINCT FROM n.watched
               OR (n.watched AND o.last_played_at IS DISTINCT FROM n.last_played_at)
               OR (o.last_played_at IS NULL AND n.last_played_at IS NOT NULL)
        ),
        relevant AS (
            SELECT
                ch.user_id,
                anc.container_id,
                c.kind AS container_kind,
                co.scheme,
                ch.item_id,
                ch.old_watched,
                ch.new_watched,
                ch.new_last_played_at,
                co.group_num,
                co.item_num
            FROM changed ch
            JOIN catalog_items item_ci
              ON item_ci.id = ch.item_id
             AND item_ci.deleted_at IS NULL
             AND item_ci.kind IN ('movie', 'episode', 'track', 'other')
            JOIN catalog_orderings co
              ON co.item_id = ch.item_id
            CROSS JOIN LATERAL (
                SELECT co.parent_id AS container_id
                WHERE co.parent_id IS NOT NULL
                UNION ALL
                SELECT co.series_id AS container_id
                WHERE co.series_id IS NOT NULL
                  AND (co.parent_id IS NULL OR co.series_id <> co.parent_id)
            ) anc
            JOIN catalog_items c
              ON c.id = anc.container_id
             AND c.deleted_at IS NULL
        ),
        agg AS (
            SELECT
                r.user_id,
                r.container_id,
                r.container_kind,
                r.scheme,
                COUNT(*) FILTER (WHERE NOT r.old_watched AND r.new_watched)::integer AS watched_delta,
                MAX(r.new_last_played_at) AS max_last_played_at
            FROM relevant r
            GROUP BY r.user_id, r.container_id, r.container_kind, r.scheme
        ),
        top_watched AS (
            SELECT DISTINCT ON (r.user_id, r.container_id, r.scheme)
                r.user_id,
                r.container_id,
                r.scheme,
                r.item_id AS last_watched_item_id,
                r.group_num AS last_watched_group_num,
                r.item_num AS last_watched_item_num,
                r.new_last_played_at AS last_watched_at
            FROM relevant r
            WHERE r.new_watched
            ORDER BY
                r.user_id ASC,
                r.container_id ASC,
                r.scheme ASC,
                r.new_last_played_at DESC NULLS LAST,
                r.group_num DESC,
                r.item_num DESC,
                r.item_id DESC
        )
        INSERT INTO user_container_state (
            user_id,
            container_id,
            scheme,
            container_kind,
            watched_count,
            last_played_at,
            last_watched_item_id,
            last_watched_group_num,
            last_watched_item_num,
            last_watched_at,
            updated_at
        )
        SELECT
            a.user_id,
            a.container_id,
            a.scheme,
            a.container_kind,
            a.watched_delta,
            a.max_last_played_at,
            tw.last_watched_item_id,
            tw.last_watched_group_num,
            tw.last_watched_item_num,
            tw.last_watched_at,
            now()
        FROM agg a
        JOIN users u ON u.id = a.user_id
        LEFT JOIN top_watched tw
          ON tw.user_id = a.user_id
         AND tw.container_id = a.container_id
         AND tw.scheme = a.scheme
        ORDER BY a.user_id ASC, a.container_id ASC, a.scheme ASC
        ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
            container_kind = EXCLUDED.container_kind,
            watched_count  = user_container_state.watched_count + EXCLUDED.watched_count,
            last_played_at = CASE
                WHEN user_container_state.last_played_at IS NULL THEN EXCLUDED.last_played_at
                WHEN EXCLUDED.last_played_at IS NULL THEN user_container_state.last_played_at
                ELSE GREATEST(user_container_state.last_played_at, EXCLUDED.last_played_at)
            END,
            last_watched_item_id = CASE
                WHEN EXCLUDED.last_watched_item_id IS NULL THEN user_container_state.last_watched_item_id
                WHEN user_container_state.last_watched_item_id IS NULL
                  OR (
                      COALESCE(EXCLUDED.last_watched_at, '-infinity'::timestamptz),
                      COALESCE(EXCLUDED.last_watched_group_num, 0),
                      COALESCE(EXCLUDED.last_watched_item_num, 0),
                      EXCLUDED.last_watched_item_id
                  ) >= (
                      COALESCE(user_container_state.last_watched_at, '-infinity'::timestamptz),
                      COALESCE(user_container_state.last_watched_group_num, 0),
                      COALESCE(user_container_state.last_watched_item_num, 0),
                      user_container_state.last_watched_item_id
                  )
                THEN EXCLUDED.last_watched_item_id
                ELSE user_container_state.last_watched_item_id
            END,
            last_watched_group_num = CASE
                WHEN EXCLUDED.last_watched_item_id IS NULL THEN user_container_state.last_watched_group_num
                WHEN user_container_state.last_watched_item_id IS NULL
                  OR (
                      COALESCE(EXCLUDED.last_watched_at, '-infinity'::timestamptz),
                      COALESCE(EXCLUDED.last_watched_group_num, 0),
                      COALESCE(EXCLUDED.last_watched_item_num, 0),
                      EXCLUDED.last_watched_item_id
                  ) >= (
                      COALESCE(user_container_state.last_watched_at, '-infinity'::timestamptz),
                      COALESCE(user_container_state.last_watched_group_num, 0),
                      COALESCE(user_container_state.last_watched_item_num, 0),
                      user_container_state.last_watched_item_id
                  )
                THEN EXCLUDED.last_watched_group_num
                ELSE user_container_state.last_watched_group_num
            END,
            last_watched_item_num = CASE
                WHEN EXCLUDED.last_watched_item_id IS NULL THEN user_container_state.last_watched_item_num
                WHEN user_container_state.last_watched_item_id IS NULL
                  OR (
                      COALESCE(EXCLUDED.last_watched_at, '-infinity'::timestamptz),
                      COALESCE(EXCLUDED.last_watched_group_num, 0),
                      COALESCE(EXCLUDED.last_watched_item_num, 0),
                      EXCLUDED.last_watched_item_id
                  ) >= (
                      COALESCE(user_container_state.last_watched_at, '-infinity'::timestamptz),
                      COALESCE(user_container_state.last_watched_group_num, 0),
                      COALESCE(user_container_state.last_watched_item_num, 0),
                      user_container_state.last_watched_item_id
                  )
                THEN EXCLUDED.last_watched_item_num
                ELSE user_container_state.last_watched_item_num
            END,
            last_watched_at = CASE
                WHEN EXCLUDED.last_watched_item_id IS NULL THEN user_container_state.last_watched_at
                WHEN user_container_state.last_watched_item_id IS NULL
                  OR (
                      COALESCE(EXCLUDED.last_watched_at, '-infinity'::timestamptz),
                      COALESCE(EXCLUDED.last_watched_group_num, 0),
                      COALESCE(EXCLUDED.last_watched_item_num, 0),
                      EXCLUDED.last_watched_item_id
                  ) >= (
                      COALESCE(user_container_state.last_watched_at, '-infinity'::timestamptz),
                      COALESCE(user_container_state.last_watched_group_num, 0),
                      COALESCE(user_container_state.last_watched_item_num, 0),
                      user_container_state.last_watched_item_id
                  )
                THEN EXCLUDED.last_watched_at
                ELSE user_container_state.last_watched_at
            END,
            updated_at = now();

        RETURN NULL;
    END IF;

    -- Exact recompute path for TRUE->FALSE unwatch transitions or decreasing
    -- watched timestamps. Lock existing rollup rows in canonical order first.
    PERFORM 1
    FROM user_container_state ucs
    WHERE (ucs.user_id, ucs.container_id, ucs.scheme) IN (
        SELECT DISTINCT src.user_id, anc.container_id, co.scheme
        FROM (
            SELECT o.user_id, o.item_id FROM old_rows o WHERE o.watched OR o.last_played_at IS NOT NULL
            UNION
            SELECT n.user_id, n.item_id FROM new_rows n WHERE n.watched OR n.last_played_at IS NOT NULL
        ) src
        JOIN catalog_orderings co
          ON co.item_id = src.item_id
        CROSS JOIN LATERAL (
            SELECT co.parent_id AS container_id
            WHERE co.parent_id IS NOT NULL
            UNION ALL
            SELECT co.series_id AS container_id
            WHERE co.series_id IS NOT NULL
              AND (co.parent_id IS NULL OR co.series_id <> co.parent_id)
        ) anc
        JOIN catalog_items c
          ON c.id = anc.container_id
         AND c.deleted_at IS NULL
        JOIN users u
          ON u.id = src.user_id
    )
    ORDER BY ucs.user_id ASC, ucs.container_id ASC, ucs.scheme ASC
    FOR UPDATE;

    FOR rec IN
        WITH affected_containers AS MATERIALIZED (
            SELECT DISTINCT
                src.user_id,
                anc.container_id,
                c.kind AS container_kind,
                co.scheme
            FROM (
                SELECT o.user_id, o.item_id FROM old_rows o WHERE o.watched OR o.last_played_at IS NOT NULL
                UNION
                SELECT n.user_id, n.item_id FROM new_rows n WHERE n.watched OR n.last_played_at IS NOT NULL
            ) src
            JOIN catalog_orderings co
              ON co.item_id = src.item_id
            CROSS JOIN LATERAL (
                SELECT co.parent_id AS container_id
                WHERE co.parent_id IS NOT NULL
                UNION ALL
                SELECT co.series_id AS container_id
                WHERE co.series_id IS NOT NULL
                  AND (co.parent_id IS NULL OR co.series_id <> co.parent_id)
            ) anc
            JOIN catalog_items c
              ON c.id = anc.container_id
             AND c.deleted_at IS NULL
            JOIN users u
              ON u.id = src.user_id
        ),
        child_states AS MATERIALIZED (
            SELECT
                ac.user_id,
                ac.container_id,
                ac.scheme,
                child_co.item_id,
                child_co.group_num,
                child_co.item_num,
                uis.watched,
                uis.last_played_at
            FROM affected_containers ac
            CROSS JOIN LATERAL (
                SELECT child_co.item_id, child_co.group_num, child_co.item_num
                FROM catalog_orderings child_co
                WHERE child_co.scheme = ac.scheme
                  AND child_co.parent_id = ac.container_id
                UNION ALL
                SELECT child_co.item_id, child_co.group_num, child_co.item_num
                FROM catalog_orderings child_co
                WHERE child_co.scheme = ac.scheme
                  AND child_co.series_id = ac.container_id
                  AND (child_co.parent_id IS NULL OR child_co.parent_id <> ac.container_id)
            ) child_co
            JOIN catalog_items child_ci
              ON child_ci.id = child_co.item_id
             AND child_ci.deleted_at IS NULL
             AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
            JOIN user_item_state uis
              ON uis.user_id = ac.user_id
             AND uis.item_id = child_co.item_id
            WHERE uis.watched OR uis.last_played_at IS NOT NULL
        ),
        agg AS (
            SELECT
                cs.user_id,
                cs.container_id,
                cs.scheme,
                COUNT(*) FILTER (WHERE cs.watched)::integer AS watched_count,
                MAX(cs.last_played_at) AS last_played_at
            FROM child_states cs
            GROUP BY cs.user_id, cs.container_id, cs.scheme
        ),
        top_watched AS (
            SELECT DISTINCT ON (cs.user_id, cs.container_id, cs.scheme)
                cs.user_id,
                cs.container_id,
                cs.scheme,
                cs.item_id AS last_watched_item_id,
                cs.group_num AS last_watched_group_num,
                cs.item_num AS last_watched_item_num,
                cs.last_played_at AS last_watched_at
            FROM child_states cs
            WHERE cs.watched
            ORDER BY
                cs.user_id ASC,
                cs.container_id ASC,
                cs.scheme ASC,
                cs.last_played_at DESC NULLS LAST,
                cs.group_num DESC,
                cs.item_num DESC,
                cs.item_id DESC
        )
        SELECT
            ac.user_id,
            ac.container_id,
            ac.container_kind,
            ac.scheme,
            COALESCE(a.watched_count, 0)::integer AS watched_count,
            a.last_played_at,
            tw.last_watched_item_id,
            tw.last_watched_group_num,
            tw.last_watched_item_num,
            tw.last_watched_at
        FROM affected_containers ac
        LEFT JOIN agg a
          ON a.user_id = ac.user_id
         AND a.container_id = ac.container_id
         AND a.scheme = ac.scheme
        LEFT JOIN top_watched tw
          ON tw.user_id = ac.user_id
         AND tw.container_id = ac.container_id
         AND tw.scheme = ac.scheme
        ORDER BY ac.user_id ASC, ac.container_id ASC, ac.scheme ASC
    LOOP
        IF rec.watched_count = 0 AND rec.last_played_at IS NULL THEN
            DELETE FROM user_container_state
            WHERE user_id = rec.user_id
              AND container_id = rec.container_id
              AND scheme = rec.scheme;
        ELSE
            INSERT INTO user_container_state (
                user_id,
                container_id,
                scheme,
                container_kind,
                watched_count,
                last_played_at,
                last_watched_item_id,
                last_watched_group_num,
                last_watched_item_num,
                last_watched_at,
                updated_at
            )
            VALUES (
                rec.user_id,
                rec.container_id,
                rec.scheme,
                rec.container_kind,
                rec.watched_count,
                rec.last_played_at,
                rec.last_watched_item_id,
                rec.last_watched_group_num,
                rec.last_watched_item_num,
                rec.last_watched_at,
                now()
            )
            ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
                container_kind         = EXCLUDED.container_kind,
                watched_count          = EXCLUDED.watched_count,
                last_played_at         = EXCLUDED.last_played_at,
                last_watched_item_id   = EXCLUDED.last_watched_item_id,
                last_watched_group_num = EXCLUDED.last_watched_group_num,
                last_watched_item_num  = EXCLUDED.last_watched_item_num,
                last_watched_at        = EXCLUDED.last_watched_at,
                updated_at             = now();
        END IF;
    END LOOP;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS user_item_state_container_ins_trg ON user_item_state;
CREATE TRIGGER user_item_state_container_ins_trg
    AFTER INSERT ON user_item_state
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_user_container_state_ins();

DROP TRIGGER IF EXISTS user_item_state_container_del_trg ON user_item_state;
CREATE TRIGGER user_item_state_container_del_trg
    AFTER DELETE ON user_item_state
    REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_user_container_state_del();

DROP TRIGGER IF EXISTS user_item_state_container_upd_trg ON user_item_state;
CREATE TRIGGER user_item_state_container_upd_trg
    AFTER UPDATE ON user_item_state
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION goby_user_container_state_upd();
