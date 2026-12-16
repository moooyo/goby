package playstate

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultTelemetryQueueSize     = 4096
	defaultTelemetryFlushInterval = 500 * time.Millisecond
	defaultTelemetryBatchSize     = 256
	defaultRollupQueueSize        = 2048
	pgProgressFlushChunkSize      = 1024
	pgDeadlockMaxRetries          = 2
)

const (
	pgUpsertBatchSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, watched, position_ms, play_count, favorite,
			last_played_at, position_updated_at, watched_updated_at, favorite_updated_at, updated_at
		)
		SELECT u.user_id, u.item_id, u.watched, u.pos, u.play_count, u.favorite, u.lp, u.lp, u.lp, u.lp, now()
		FROM unnest($1::bigint[], $2::bigint[], $3::boolean[], $4::bigint[], $5::integer[], $6::boolean[], $7::timestamptz[])
		     AS u(user_id, item_id, watched, pos, play_count, favorite, lp)
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			watched = CASE
				WHEN COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at) IS NULL
				  OR EXCLUDED.watched_updated_at IS NULL
				  OR COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at) <= EXCLUDED.watched_updated_at
				THEN EXCLUDED.watched
				ELSE user_item_state.watched
			END,
			play_count = CASE
				WHEN COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at) IS NULL
				  OR EXCLUDED.watched_updated_at IS NULL
				  OR COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at) <= EXCLUDED.watched_updated_at
				THEN EXCLUDED.play_count
				ELSE user_item_state.play_count
			END,
			watched_updated_at = CASE
				WHEN EXCLUDED.watched_updated_at IS NULL THEN user_item_state.watched_updated_at
				ELSE GREATEST(COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at)
			END,
			position_ms = CASE
				WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR EXCLUDED.position_updated_at IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN EXCLUDED.position_ms
				ELSE user_item_state.position_ms
			END,
			last_played_at = CASE
				WHEN EXCLUDED.last_played_at IS NULL THEN user_item_state.last_played_at
				ELSE GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at)
			END,
			position_updated_at = CASE
				WHEN EXCLUDED.position_updated_at IS NULL THEN user_item_state.position_updated_at
				ELSE GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at)
			END,
			favorite = CASE
				WHEN COALESCE(user_item_state.favorite_updated_at, user_item_state.last_played_at) IS NULL
				  OR EXCLUDED.favorite_updated_at IS NULL
				  OR COALESCE(user_item_state.favorite_updated_at, user_item_state.last_played_at) <= EXCLUDED.favorite_updated_at
				THEN EXCLUDED.favorite
				ELSE user_item_state.favorite
			END,
			favorite_updated_at = CASE
				WHEN EXCLUDED.favorite_updated_at IS NULL THEN user_item_state.favorite_updated_at
				ELSE GREATEST(COALESCE(user_item_state.favorite_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.favorite_updated_at)
			END,
			updated_at = now()`

	pgProgressFenceNotTerminatedSQL = `NOT (EXCLUDED.active_playback_id > 0 AND user_item_state.last_playback_id = EXCLUDED.active_playback_id)`
	pgProgressCanSwitchActiveSQL    = `(user_item_state.active_playback_id = 0 OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz) <= COALESCE(EXCLUDED.position_updated_at, now()))`
	pgProgressCanClaimActiveSQL     = `(user_item_state.active_playback_id = EXCLUDED.active_playback_id OR ` + pgProgressCanSwitchActiveSQL + `)`
	pgProgressUnfencedNewerSQL      = `(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL OR EXCLUDED.position_updated_at IS NULL OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) < EXCLUDED.position_updated_at)`
	pgProgressCanUpdatePosSQL       = `((EXCLUDED.active_playback_id > 0 AND ` + pgProgressCanClaimActiveSQL + `) OR (EXCLUDED.active_playback_id = 0 AND ` + pgProgressUnfencedNewerSQL + `))`

	// pgUpsertProgressBatchSQL persists coalesced heartbeat progress deltas in
	// canonical (user_id, item_id) order, fenced by active_playback_id / last_playback_id
	// so delayed flushes from an already-stopped playback never overwrite newer state.
	pgUpsertProgressBatchSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, position_ms, last_played_at, position_updated_at,
			active_playback_id, updated_at
		)
		SELECT
			u.user_id, u.item_id, u.pos, u.lp, u.lp,
			u.playback_id, now()
		FROM unnest($1::bigint[], $2::bigint[], $3::bigint[], $4::timestamptz[], $5::bigint[])
		     AS u(user_id, item_id, pos, lp, playback_id)
		JOIN catalog_items ci ON ci.id = u.item_id AND ci.deleted_at IS NULL
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			position_ms = CASE
				WHEN ` + pgProgressCanUpdatePosSQL + `
				THEN EXCLUDED.position_ms
				ELSE user_item_state.position_ms
			END,
			active_playback_id = CASE
				WHEN EXCLUDED.active_playback_id > 0 AND ` + pgProgressCanClaimActiveSQL + `
				THEN EXCLUDED.active_playback_id
				ELSE user_item_state.active_playback_id
			END,
			last_played_at = CASE
				WHEN EXCLUDED.last_played_at IS NULL THEN user_item_state.last_played_at
				WHEN user_item_state.last_played_at IS NULL
				  OR (NOT user_item_state.in_progress AND EXCLUDED.position_ms > 0 AND NOT user_item_state.watched AND ` + pgProgressCanUpdatePosSQL + `)
				  OR (EXCLUDED.active_playback_id > 0 AND user_item_state.active_playback_id IS DISTINCT FROM EXCLUDED.active_playback_id AND ` + pgProgressCanSwitchActiveSQL + `)
				  OR EXCLUDED.last_played_at - user_item_state.last_played_at >= interval '5 minutes'
				THEN GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at)
				ELSE user_item_state.last_played_at
			END,
			position_updated_at = CASE
				WHEN EXCLUDED.position_updated_at IS NULL THEN user_item_state.position_updated_at
				ELSE GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at)
			END,
			updated_at = now()
		WHERE ` + pgProgressFenceNotTerminatedSQL + `
		  AND (
			(user_item_state.position_ms IS DISTINCT FROM EXCLUDED.position_ms AND ` + pgProgressCanUpdatePosSQL + `)
			OR (EXCLUDED.active_playback_id > 0 AND user_item_state.active_playback_id IS DISTINCT FROM EXCLUDED.active_playback_id AND ` + pgProgressCanSwitchActiveSQL + `)
			OR (EXCLUDED.last_played_at IS NOT NULL AND (user_item_state.last_played_at IS NULL OR EXCLUDED.last_played_at - user_item_state.last_played_at >= interval '5 minutes'))
			OR (EXCLUDED.position_updated_at IS NOT NULL AND (user_item_state.position_updated_at IS NULL OR EXCLUDED.position_updated_at > user_item_state.position_updated_at))
		  )`

	pgSetFavoriteStateSQL = `
		INSERT INTO user_item_state (user_id, item_id, favorite, favorite_updated_at, updated_at)
		VALUES ($1, $2, $3, COALESCE($4::timestamptz, now()), now())
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			favorite = CASE
				WHEN user_item_state.favorite_updated_at IS NULL
				  OR user_item_state.favorite_updated_at <= EXCLUDED.favorite_updated_at
				THEN EXCLUDED.favorite
				ELSE user_item_state.favorite
			END,
			favorite_updated_at = GREATEST(COALESCE(user_item_state.favorite_updated_at, '-infinity'::timestamptz), EXCLUDED.favorite_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, active_playback_id, last_playback_id, last_stop_reason`

	// pgLockUserItemStateSQL serializes watched-state mutations for a single
	// (user_id, item_id) pair inside an explicit transaction before reading
	// prev_watched under READ COMMITTED. Taking the advisory lock in a separate
	// statement ensures the subsequent upsert acquires a fresh MVCC snapshot
	// after any concurrent writer commits, preventing duplicate +1/-1
	// watched_count deltas on both existing rows and first-time inserts.
	pgLockUserItemStateSQL = `
		SELECT pg_advisory_xact_lock(
			hashtextextended('goby_uis:' || $1::bigint::text || ':' || $2::bigint::text, 0)
		)`

	pgSetWatchedTrueSQL = `
		WITH prior AS (
			SELECT watched AS prev_watched
			FROM user_item_state
			WHERE user_id = $1::bigint AND item_id = $2::bigint
		),
		up AS (
			INSERT INTO user_item_state (
				user_id, item_id, watched, position_ms, play_count,
				last_played_at, position_updated_at, watched_updated_at, active_playback_id, updated_at
			)
			VALUES ($1, $2, TRUE, 0, 1, COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), 0, clock_timestamp())
			ON CONFLICT (user_id, item_id) DO UPDATE SET
				watched = CASE
					WHEN user_item_state.watched_updated_at IS NULL
					  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
					THEN TRUE
					ELSE user_item_state.watched
				END,
				play_count = CASE
					WHEN user_item_state.watched_updated_at IS NULL
					  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
					THEN GREATEST(user_item_state.play_count, 1)
					ELSE user_item_state.play_count
				END,
				watched_updated_at = GREATEST(COALESCE(user_item_state.watched_updated_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at),
				position_ms = CASE
					WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
					  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
					THEN 0
					ELSE user_item_state.position_ms
				END,
				active_playback_id = CASE
					WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
					  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
					THEN 0
					ELSE user_item_state.active_playback_id
				END,
				last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
				position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
				updated_at = clock_timestamp()
			RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, active_playback_id, last_playback_id, last_stop_reason
		)
		SELECT
			up.user_id, up.item_id, up.watched, up.position_ms, up.play_count, up.favorite,
			up.last_played_at, up.active_playback_id, up.last_playback_id, up.last_stop_reason,
			COALESCE((SELECT prev_watched FROM prior), FALSE) AS prev_watched
		FROM up`

	pgSetWatchedFalseSQL = `
		WITH prior AS (
			SELECT watched AS prev_watched
			FROM user_item_state
			WHERE user_id = $1::bigint AND item_id = $2::bigint
		),
		up AS (
			INSERT INTO user_item_state (user_id, item_id, watched, watched_updated_at, updated_at)
			VALUES ($1, $2, FALSE, COALESCE($3::timestamptz, now()), clock_timestamp())
			ON CONFLICT (user_id, item_id) DO UPDATE SET
				watched = CASE
					WHEN user_item_state.watched_updated_at IS NULL
					  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
					THEN FALSE
					ELSE user_item_state.watched
				END,
				watched_updated_at = GREATEST(COALESCE(user_item_state.watched_updated_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at),
				updated_at = clock_timestamp()
			RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, active_playback_id, last_playback_id, last_stop_reason
		)
		SELECT
			up.user_id, up.item_id, up.watched, up.position_ms, up.play_count, up.favorite,
			up.last_played_at, up.active_playback_id, up.last_playback_id, up.last_stop_reason,
			COALESCE((SELECT prev_watched FROM prior), FALSE) AS prev_watched
		FROM up`

	pgRecordStoppedCompletedSQL = `
		WITH prior AS (
			SELECT watched AS prev_watched
			FROM user_item_state
			WHERE user_id = $1::bigint AND item_id = $2::bigint
		),
		up AS (
			INSERT INTO user_item_state (
				user_id, item_id, watched, position_ms, play_count,
				last_played_at, position_updated_at, watched_updated_at,
				active_playback_id, last_playback_id, last_stop_reason, last_stopped_at, updated_at
			)
			VALUES ($1::bigint, $2::bigint, TRUE, 0, 1, COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), 0, $4::bigint, $5::text, COALESCE($3::timestamptz, now()), clock_timestamp())
			ON CONFLICT (user_id, item_id) DO UPDATE SET
				watched = CASE
					WHEN user_item_state.watched_updated_at IS NULL
					  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
					THEN TRUE
					ELSE user_item_state.watched
				END,
				play_count = CASE
					WHEN user_item_state.watched_updated_at IS NULL
					  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
					THEN user_item_state.play_count + 1
					ELSE user_item_state.play_count
				END,
				watched_updated_at = GREATEST(COALESCE(user_item_state.watched_updated_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at),
				position_ms = CASE
					WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
					  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
					THEN 0
					ELSE user_item_state.position_ms
				END,
				active_playback_id = CASE
					WHEN $4::bigint > 0 AND user_item_state.active_playback_id = $4::bigint THEN 0
					WHEN $4::bigint = 0 THEN 0
					ELSE user_item_state.active_playback_id
				END,
				last_playback_id = CASE
					WHEN $4::bigint > 0 THEN $4::bigint
					ELSE user_item_state.last_playback_id
				END,
				last_stop_reason = CASE
					WHEN $5::text <> '' THEN $5::text
					ELSE user_item_state.last_stop_reason
				END,
				last_stopped_at = COALESCE($3::timestamptz, now()),
				last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
				position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
				updated_at = clock_timestamp()
			WHERE NOT ($4::bigint > 0 AND user_item_state.last_playback_id = $4::bigint)
			RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, active_playback_id, last_playback_id, last_stop_reason
		)
		SELECT
			user_id, item_id, watched, position_ms, play_count, favorite, last_played_at,
			active_playback_id, last_playback_id, last_stop_reason,
			FALSE AS duplicate,
			COALESCE((SELECT prev_watched FROM prior), FALSE) AS prev_watched
		FROM up
		UNION ALL
		SELECT
			u.user_id, u.item_id, u.watched, u.position_ms, u.play_count, u.favorite, u.last_played_at,
			u.active_playback_id, u.last_playback_id, u.last_stop_reason,
			TRUE AS duplicate,
			u.watched AS prev_watched
		FROM user_item_state u
		WHERE u.user_id = $1::bigint AND u.item_id = $2::bigint
		  AND NOT EXISTS (SELECT 1 FROM up)`

	pgRecordStoppedProgressSQL = `
		WITH up AS (
			INSERT INTO user_item_state (
				user_id, item_id, position_ms, last_played_at, position_updated_at,
				active_playback_id, last_playback_id, last_stop_reason, last_stopped_at, updated_at
			)
			VALUES ($1::bigint, $2::bigint, $3::bigint, COALESCE($4::timestamptz, now()), COALESCE($4::timestamptz, now()), 0, $5::bigint, $6::text, COALESCE($4::timestamptz, now()), now())
			ON CONFLICT (user_id, item_id) DO UPDATE SET
				position_ms = CASE
					WHEN $5::bigint > 0 AND user_item_state.active_playback_id > 0 AND user_item_state.active_playback_id <> $5::bigint
					THEN user_item_state.position_ms
					WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
					  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
					THEN EXCLUDED.position_ms
					ELSE user_item_state.position_ms
				END,
				active_playback_id = CASE
					WHEN $5::bigint > 0 AND user_item_state.active_playback_id = $5::bigint THEN 0
					WHEN $5::bigint = 0 THEN 0
					ELSE user_item_state.active_playback_id
				END,
				last_playback_id = CASE
					WHEN $5::bigint > 0 AND (user_item_state.active_playback_id = 0 OR user_item_state.active_playback_id = $5::bigint)
					THEN $5::bigint
					ELSE user_item_state.last_playback_id
				END,
				last_stop_reason = CASE
					WHEN $6::text <> '' AND ($5::bigint = 0 OR user_item_state.active_playback_id = 0 OR user_item_state.active_playback_id = $5::bigint)
					THEN $6::text
					ELSE user_item_state.last_stop_reason
				END,
				last_stopped_at = CASE
					WHEN $5::bigint = 0 OR user_item_state.active_playback_id = 0 OR user_item_state.active_playback_id = $5::bigint
					THEN COALESCE($4::timestamptz, now())
					ELSE user_item_state.last_stopped_at
				END,
				last_played_at = CASE
					WHEN $5::bigint > 0 AND user_item_state.active_playback_id > 0 AND user_item_state.active_playback_id <> $5::bigint
					THEN user_item_state.last_played_at
					ELSE GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at)
				END,
				position_updated_at = CASE
					WHEN $5::bigint > 0 AND user_item_state.active_playback_id > 0 AND user_item_state.active_playback_id <> $5::bigint
					THEN user_item_state.position_updated_at
					ELSE GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at)
				END,
				updated_at = now()
			WHERE NOT ($5::bigint > 0 AND user_item_state.last_playback_id = $5::bigint)
			RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, active_playback_id, last_playback_id, last_stop_reason
		)
		SELECT user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, active_playback_id, last_playback_id, last_stop_reason, FALSE AS duplicate
		FROM up
		UNION ALL
		SELECT u.user_id, u.item_id, u.watched, u.position_ms, u.play_count, u.favorite, u.last_played_at, u.active_playback_id, u.last_playback_id, u.last_stop_reason, TRUE AS duplicate
		FROM user_item_state u
		WHERE u.user_id = $1::bigint AND u.item_id = $2::bigint
		  AND NOT EXISTS (SELECT 1 FROM up)`

	pgLockContainerRollupsSQL = `
		WITH ordered AS MATERIALIZED (
			SELECT DISTINCT container_id
			FROM (
				SELECT co.parent_id AS container_id
				FROM catalog_orderings co
				WHERE co.item_id = ANY($2::bigint[])
				  AND co.parent_id IS NOT NULL
				UNION
				SELECT co.series_id AS container_id
				FROM catalog_orderings co
				WHERE co.item_id = ANY($2::bigint[])
				  AND co.series_id IS NOT NULL
			) raw_c
			ORDER BY container_id ASC
		)
		SELECT pg_advisory_xact_lock(
			hashtextextended('goby_ucs:' || $1::bigint::text || ':' || container_id::text, 0)
		)
		FROM ordered`

	pgContainerRollupBodySQL = `,
		container_children AS (
			SELECT
				ac.container_id,
				ac.scheme,
				child_co.item_id,
				child_co.group_num,
				child_co.item_num,
				COALESCE(uis.watched, FALSE) AS watched,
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
			  ON uis.user_id = $1::bigint
			 AND uis.item_id = child_co.item_id
			WHERE ac.container_kind IS NOT NULL
			  AND (uis.watched OR uis.last_played_at IS NOT NULL)
		),
		agg AS (
			SELECT
				cc.container_id,
				cc.scheme,
				COUNT(*) FILTER (WHERE cc.watched)::integer AS watched_count,
				MAX(cc.last_played_at) AS last_played_at
			FROM container_children cc
			GROUP BY cc.container_id, cc.scheme
		),
		top_watched AS (
			SELECT DISTINCT ON (cc.container_id, cc.scheme)
				cc.container_id,
				cc.scheme,
				cc.item_id AS last_watched_item_id,
				cc.group_num AS last_watched_group_num,
				cc.item_num AS last_watched_item_num,
				cc.last_played_at AS last_watched_at
			FROM container_children cc
			WHERE cc.watched
			ORDER BY
				cc.container_id ASC,
				cc.scheme ASC,
				cc.last_played_at DESC NULLS LAST,
				cc.group_num DESC,
				cc.item_num DESC,
				cc.item_id DESC
		),
		rollup AS (
			SELECT
				$1::bigint AS user_id,
				ac.container_id,
				ac.scheme,
				ac.container_kind,
				COALESCE(a.watched_count, 0)::integer AS watched_count,
				a.last_played_at,
				tw.last_watched_item_id,
				tw.last_watched_group_num,
				tw.last_watched_item_num,
				tw.last_watched_at
			FROM affected_containers ac
			LEFT JOIN agg a
			  ON a.container_id = ac.container_id
			 AND a.scheme = ac.scheme
			LEFT JOIN top_watched tw
			  ON tw.container_id = ac.container_id
			 AND tw.scheme = ac.scheme
		),
		prune_empty AS (
			DELETE FROM user_container_state ucs
			USING rollup r
			WHERE ucs.user_id = r.user_id
			  AND ucs.container_id = r.container_id
			  AND ucs.scheme = r.scheme
			  AND (
				  r.container_kind IS NULL
				  OR (r.watched_count = 0 AND r.last_played_at IS NULL)
			  )
		)
		INSERT INTO user_container_state (
			user_id, container_id, scheme, container_kind,
			watched_count, last_played_at,
			last_watched_item_id, last_watched_group_num, last_watched_item_num, last_watched_at,
			updated_at
		)
		SELECT
			user_id, container_id, scheme, container_kind,
			watched_count, last_played_at,
			last_watched_item_id, last_watched_group_num, last_watched_item_num, last_watched_at,
			clock_timestamp()
		FROM rollup
		WHERE container_kind IS NOT NULL
		  AND (watched_count > 0 OR last_played_at IS NOT NULL)
		ORDER BY user_id ASC, container_id ASC, scheme ASC
		ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
			container_kind         = EXCLUDED.container_kind,
			watched_count          = EXCLUDED.watched_count,
			last_played_at         = EXCLUDED.last_played_at,
			last_watched_item_id   = EXCLUDED.last_watched_item_id,
			last_watched_group_num = EXCLUDED.last_watched_group_num,
			last_watched_item_num  = EXCLUDED.last_watched_item_num,
			last_watched_at        = EXCLUDED.last_watched_at,
			updated_at             = clock_timestamp()
		WHERE user_container_state.container_kind         IS DISTINCT FROM EXCLUDED.container_kind
		   OR user_container_state.watched_count          IS DISTINCT FROM EXCLUDED.watched_count
		   OR user_container_state.last_played_at         IS DISTINCT FROM EXCLUDED.last_played_at
		   OR user_container_state.last_watched_item_id   IS DISTINCT FROM EXCLUDED.last_watched_item_id
		   OR user_container_state.last_watched_group_num IS DISTINCT FROM EXCLUDED.last_watched_group_num
		   OR user_container_state.last_watched_item_num  IS DISTINCT FROM EXCLUDED.last_watched_item_num
		   OR user_container_state.last_watched_at        IS DISTINCT FROM EXCLUDED.last_watched_at`

	pgRefreshContainerRollupsSQL = `
		WITH affected_containers AS (
			SELECT DISTINCT
				ancestors.container_id,
				ci.kind AS container_kind,
				ancestors.scheme
			FROM (
				SELECT co.parent_id AS container_id, co.scheme
				FROM catalog_orderings co
				WHERE co.item_id = ANY($2::bigint[])
				  AND co.parent_id IS NOT NULL
				UNION
				SELECT co.series_id AS container_id, co.scheme
				FROM catalog_orderings co
				WHERE co.item_id = ANY($2::bigint[])
				  AND co.series_id IS NOT NULL
			) ancestors
			JOIN catalog_items ci
			  ON ci.id = ancestors.container_id
			 AND ci.deleted_at IS NULL
		)` + pgContainerRollupBodySQL

	pgLockContainerRollupsByIDsSQL = `
		WITH ordered AS MATERIALIZED (
			SELECT DISTINCT container_id
			FROM unnest($2::bigint[]) AS container_id
			WHERE container_id > 0
			ORDER BY container_id ASC
		)
		SELECT pg_advisory_xact_lock(
			hashtextextended('goby_ucs:' || $1::bigint::text || ':' || container_id::text, 0)
		)
		FROM ordered`

	pgRefreshContainerRollupsByIDsSQL = `
		WITH target_ids AS (
			SELECT DISTINCT cid AS container_id
			FROM unnest($2::bigint[]) AS cid
			WHERE cid > 0
		),
		affected_containers AS (
			SELECT DISTINCT
				schemes.container_id,
				ci.kind AS container_kind,
				schemes.scheme
			FROM (
				SELECT ucs.container_id, ucs.scheme
				FROM user_container_state ucs
				JOIN target_ids t ON t.container_id = ucs.container_id
				WHERE ucs.user_id = $1::bigint
				UNION
				SELECT co.parent_id AS container_id, co.scheme
				FROM catalog_orderings co
				JOIN target_ids t ON t.container_id = co.parent_id
				WHERE co.parent_id IS NOT NULL
				UNION
				SELECT co.series_id AS container_id, co.scheme
				FROM catalog_orderings co
				JOIN target_ids t ON t.container_id = co.series_id
				WHERE co.series_id IS NOT NULL
			) schemes
			LEFT JOIN catalog_items ci
			  ON ci.id = schemes.container_id
			 AND ci.deleted_at IS NULL
		)` + pgContainerRollupBodySQL

	// pgApplyWatchedCountDeltaSQL performs an O(1) incremental watched_count update
	// on warm user_container_state ancestor rows for a single-item watched flip
	// ($3 = +1 for false->true, -1 for true->false) without scanning sibling episodes.
	// Any ancestor that lacks a warm row, drops to watched_count=0, has its series
	// NextUp anchor (last_watched_*) affected, or raced with a newer rollup refresh
	// is returned in fallback_container_ids for exact full recomputation.
	pgApplyWatchedCountDeltaSQL = `
		WITH item_meta AS (
			SELECT
				ci.id,
				ci.kind,
				COALESCE(uis.watched, FALSE) AS uis_watched,
				uis.updated_at AS uis_updated_at
			FROM catalog_items ci
			LEFT JOIN user_item_state uis
			  ON uis.user_id = $1::bigint
			 AND uis.item_id = ci.id
			WHERE ci.id = $2::bigint
			  AND ci.deleted_at IS NULL
			  AND ci.kind IN ('movie', 'episode', 'track', 'other')
		),
		ancestors AS (
			SELECT DISTINCT
				anc.container_id,
				anc.scheme,
				ci.kind AS container_kind,
				anc.group_num,
				anc.item_num,
				im.uis_watched,
				im.uis_updated_at
			FROM item_meta im
			JOIN (
				SELECT co.parent_id AS container_id, co.scheme, co.group_num, co.item_num
				FROM catalog_orderings co
				WHERE co.item_id = $2::bigint
				  AND co.parent_id IS NOT NULL
				UNION
				SELECT co.series_id AS container_id, co.scheme, co.group_num, co.item_num
				FROM catalog_orderings co
				WHERE co.item_id = $2::bigint
				  AND co.series_id IS NOT NULL
			) anc ON TRUE
			JOIN catalog_items ci
			  ON ci.id = anc.container_id
			 AND ci.deleted_at IS NULL
		),
		candidate_state AS (
			SELECT
				a.container_id,
				a.scheme,
				a.container_kind,
				a.group_num,
				a.item_num,
				COALESCE(ccc.leaf_count, 0) AS leaf_count,
				(
					ucs.container_id IS NOT NULL
					AND COALESCE(ccc.leaf_count, 0) > 0
					AND a.uis_updated_at IS NOT NULL
					AND ucs.updated_at < a.uis_updated_at
					AND (
						($3::integer > 0 AND a.uis_watched)
						OR ($3::integer < 0 AND NOT a.uis_watched)
					)
					AND (
						(
							$3::integer < 0
							AND ucs.watched_count + $3::integer > 0
							AND ucs.last_watched_item_id IS DISTINCT FROM $2::bigint
						)
						OR (
							$3::integer > 0
							AND (
								a.container_kind <> 'series'
								OR (
									ucs.last_watched_item_id IS NOT NULL
									AND ucs.last_watched_item_id <> $2::bigint
									AND (
										($4::timestamptz IS NULL AND ucs.last_watched_at IS NOT NULL)
										OR (ucs.last_watched_at IS NOT NULL AND $4::timestamptz IS NOT NULL AND ucs.last_watched_at > $4::timestamptz)
										OR (
											ucs.last_watched_at IS NOT DISTINCT FROM $4::timestamptz
											AND (ucs.last_watched_group_num, ucs.last_watched_item_num, ucs.last_watched_item_id)
												> (a.group_num, a.item_num, $2::bigint)
										)
									)
								)
							)
						)
					)
				) AS delta_safe,
				(
					$3::integer > 0
					AND a.container_kind <> 'series'
					AND (
						ucs.last_watched_item_id IS NULL
						OR ($4::timestamptz IS NOT NULL AND (ucs.last_watched_at IS NULL OR $4::timestamptz > ucs.last_watched_at))
						OR (
							ucs.last_watched_at IS NOT DISTINCT FROM $4::timestamptz
							AND (a.group_num, a.item_num, $2::bigint)
								> (ucs.last_watched_group_num, ucs.last_watched_item_num, ucs.last_watched_item_id)
						)
					)
				) AS replaces_last_watched
			FROM ancestors a
			LEFT JOIN user_container_state ucs
			  ON ucs.user_id = $1::bigint
			 AND ucs.container_id = a.container_id
			 AND ucs.scheme = a.scheme
			LEFT JOIN catalog_container_counts ccc
			  ON ccc.container_id = a.container_id
			 AND ccc.scheme = a.scheme
		),
		updated AS (
			UPDATE user_container_state ucs
			SET
				watched_count = LEAST(cs.leaf_count, GREATEST(0, ucs.watched_count + $3::integer)),
				last_played_at = CASE
					WHEN $4::timestamptz IS NULL THEN ucs.last_played_at
					ELSE GREATEST(COALESCE(ucs.last_played_at, '-infinity'::timestamptz), $4::timestamptz)
				END,
				last_watched_item_id = CASE
					WHEN cs.replaces_last_watched THEN $2::bigint
					ELSE ucs.last_watched_item_id
				END,
				last_watched_group_num = CASE
					WHEN cs.replaces_last_watched THEN cs.group_num
					ELSE ucs.last_watched_group_num
				END,
				last_watched_item_num = CASE
					WHEN cs.replaces_last_watched THEN cs.item_num
					ELSE ucs.last_watched_item_num
				END,
				last_watched_at = CASE
					WHEN cs.replaces_last_watched THEN $4::timestamptz
					ELSE ucs.last_watched_at
				END,
				updated_at = clock_timestamp()
			FROM candidate_state cs
			WHERE cs.delta_safe
			  AND ucs.user_id = $1::bigint
			  AND ucs.container_id = cs.container_id
			  AND ucs.scheme = cs.scheme
			RETURNING ucs.container_id, ucs.scheme
		)
		SELECT
			(SELECT COUNT(*)::integer FROM ancestors) AS total_ancestors,
			(SELECT COUNT(*)::integer FROM updated) AS updated_ancestors,
			COALESCE(
				ARRAY(
					SELECT DISTINCT cs.container_id
					FROM candidate_state cs
					WHERE NOT cs.delta_safe
					ORDER BY cs.container_id ASC
				),
				'{}'::bigint[]
			) AS fallback_container_ids`

	pgInsertPlaybackEventSQL = `
		INSERT INTO playback_events (
			user_id, item_id, asset_id, session_id, event_kind,
			position_ms, duration_ms, client_name, device_id, delivery_tier,
			playback_id, stop_reason
		)
		VALUES (
			$1, $2, NULLIF($3::bigint, 0), NULLIF($4::bigint, 0), $5,
			$6, $7, $8, $9, $10,
			NULLIF($11::bigint, 0), $12
		)`

	pgInsertPlaybackEventBatchSQL = `
		INSERT INTO playback_events (
			user_id, item_id, asset_id, session_id, event_kind,
			position_ms, duration_ms, client_name, device_id, delivery_tier,
			playback_id, stop_reason
		)
		SELECT
			u.user_id, u.item_id, NULLIF(u.asset_id, 0), NULLIF(u.session_id, 0), u.event_kind,
			u.position_ms, u.duration_ms, u.client_name, u.device_id, u.delivery_tier,
			NULLIF(u.playback_id, 0), u.stop_reason
		FROM unnest(
			$1::bigint[], $2::bigint[], $3::bigint[], $4::bigint[], $5::text[],
			$6::bigint[], $7::bigint[], $8::text[], $9::text[], $10::text[],
			$11::bigint[], $12::text[]
		) AS u(
			user_id, item_id, asset_id, session_id, event_kind,
			position_ms, duration_ms, client_name, device_id, delivery_tier,
			playback_id, stop_reason
		)`
)

type rollupTask struct {
	userID       int64
	itemID       int64
	watchedDelta int32 // +1 (false->true), -1 (true->false), 0 (full recompute)
	lastPlayedAt time.Time
}

// PGStore persists playstate batches using bulk UNNEST into user_item_state.
type PGStore struct {
	pool        *pgxpool.Pool
	maintenance *pgxpool.Pool

	telemetryMu            sync.RWMutex
	telemetryCh            chan PlaybackEvent
	telemetryStopCh        chan context.Context
	telemetryDoneCh        chan struct{}
	telemetryStopErr       error
	telemetryRunning       atomic.Bool
	telemetryFlushInterval time.Duration
	telemetryBatchSize     int
	telemetryQueueSize     int
	telemetryFlushFn       func(ctx context.Context, batch []PlaybackEvent) error

	rollupMu      sync.RWMutex
	rollupCh      chan rollupTask
	rollupStopCh  chan context.Context
	rollupDoneCh  chan struct{}
	rollupRunning atomic.Bool
}

// NewPGStore returns a PostgreSQL 17 playstate store.
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return NewPGStoreWithMaintenance(pool, pool)
}

// NewPGStoreWithMaintenance keeps coalesced heartbeat progress flushes,
// telemetry, async rollups, and retention off the foreground stop/toggle pool.
// Both pools must address the same DB.
func NewPGStoreWithMaintenance(pool, maintenance *pgxpool.Pool) *PGStore {
	if maintenance == nil {
		maintenance = pool
	}
	return &PGStore{pool: pool, maintenance: maintenance}
}

// SetBackgroundPool overrides the background pool used for coalesced heartbeat
// progress flushes, telemetry, async rollups, and retention maintenance.
func (p *PGStore) SetBackgroundPool(bg *pgxpool.Pool) {
	if p != nil && bg != nil {
		p.maintenance = bg
	}
}

func eventUnixMS(t time.Time) int64 {
	if t.IsZero() {
		return time.Now().UTC().UnixMilli()
	}
	return t.UTC().UnixMilli()
}

func scanItemState(row pgx.Row) (ItemState, error) {
	var st ItemState
	var lp *time.Time
	if err := row.Scan(
		&st.UserID, &st.ItemID, &st.Watched, &st.PositionMS,
		&st.PlayCount, &st.Favorite, &lp,
		&st.ActivePlaybackID, &st.LastPlaybackID, &st.LastStopReason,
	); err != nil {
		return ItemState{}, err
	}
	if lp != nil {
		st.LastPlayedUnix = lp.UTC().UnixMilli()
	}
	return st, nil
}

func scanWatchedItemState(row pgx.Row) (ItemState, bool, time.Time, error) {
	var st ItemState
	var lp *time.Time
	var prevWatched bool
	if err := row.Scan(
		&st.UserID, &st.ItemID, &st.Watched, &st.PositionMS,
		&st.PlayCount, &st.Favorite, &lp,
		&st.ActivePlaybackID, &st.LastPlaybackID, &st.LastStopReason,
		&prevWatched,
	); err != nil {
		return ItemState{}, false, time.Time{}, err
	}
	var lpExact time.Time
	if lp != nil {
		lpExact = lp.UTC()
		st.LastPlayedUnix = lpExact.UnixMilli()
	}
	return st, prevWatched, lpExact, nil
}

func scanStopCompletedItemState(row pgx.Row) (ItemState, bool, bool, time.Time, error) {
	var st ItemState
	var lp *time.Time
	var duplicate bool
	var prevWatched bool
	if err := row.Scan(
		&st.UserID, &st.ItemID, &st.Watched, &st.PositionMS,
		&st.PlayCount, &st.Favorite, &lp,
		&st.ActivePlaybackID, &st.LastPlaybackID, &st.LastStopReason,
		&duplicate, &prevWatched,
	); err != nil {
		return ItemState{}, false, false, time.Time{}, err
	}
	var lpExact time.Time
	if lp != nil {
		lpExact = lp.UTC()
		st.LastPlayedUnix = lpExact.UnixMilli()
	}
	return st, duplicate, prevWatched, lpExact, nil
}

func scanStopItemState(row pgx.Row) (ItemState, bool, error) {
	var st ItemState
	var lp *time.Time
	var duplicate bool
	if err := row.Scan(
		&st.UserID, &st.ItemID, &st.Watched, &st.PositionMS,
		&st.PlayCount, &st.Favorite, &lp,
		&st.ActivePlaybackID, &st.LastPlaybackID, &st.LastStopReason,
		&duplicate,
	); err != nil {
		return ItemState{}, false, err
	}
	if lp != nil {
		st.LastPlayedUnix = lp.UTC().UnixMilli()
	}
	return st, duplicate, nil
}

func nullableUTC(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func (p *PGStore) UpsertBatch(ctx context.Context, states []ItemState) error {
	if p == nil || p.pool == nil || len(states) == 0 {
		return nil
	}
	n := len(states)
	userIDs := make([]int64, n)
	itemIDs := make([]int64, n)
	watched := make([]bool, n)
	posMS := make([]int64, n)
	playCounts := make([]int32, n)
	favorites := make([]bool, n)
	lastPlayed := make([]*time.Time, n)
	userItems := make(map[int64][]int64)
	for i, s := range states {
		userIDs[i] = s.UserID
		itemIDs[i] = s.ItemID
		watched[i] = s.Watched
		posMS[i] = max(s.PositionMS, 0)
		playCounts[i] = max(s.PlayCount, 0)
		favorites[i] = s.Favorite
		if s.LastPlayedUnix > 0 {
			t := time.UnixMilli(s.LastPlayedUnix).UTC()
			lastPlayed[i] = &t
		}
		if s.UserID > 0 && s.ItemID > 0 {
			userItems[s.UserID] = append(userItems[s.UserID], s.ItemID)
		}
	}

	if _, err := p.pool.Exec(ctx, pgUpsertBatchSQL,
		userIDs, itemIDs, watched, posMS, playCounts, favorites, lastPlayed,
	); err != nil {
		return err
	}

	uidOrder := make([]int64, 0, len(userItems))
	for uid := range userItems {
		uidOrder = append(uidOrder, uid)
	}
	slices.Sort(uidOrder)
	for _, uid := range uidOrder {
		p.scheduleContainerRollup(ctx, uid, userItems[uid])
	}
	return nil
}

func timestamptzFromUnixMilli(ms int64) pgtype.Timestamptz {
	if ms <= 0 {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{
		Time:  time.UnixMilli(ms).UTC(),
		Valid: true,
	}
}

func isPGDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

func compareProgressByUserItem(a, b ProgressDelta) int {
	if a.UserID != b.UserID {
		if a.UserID < b.UserID {
			return -1
		}
		return 1
	}
	if a.ItemID != b.ItemID {
		if a.ItemID < b.ItemID {
			return -1
		}
		return 1
	}
	if a.LastPlayedUnix != b.LastPlayedUnix {
		if a.LastPlayedUnix < b.LastPlayedUnix {
			return -1
		}
		return 1
	}
	if a.EventSeq != b.EventSeq {
		if a.EventSeq < b.EventSeq {
			return -1
		}
		return 1
	}
	return 0
}

func isOrderedProgressByUserItem(items []ProgressDelta) bool {
	for i := 1; i < len(items); i++ {
		if compareProgressByUserItem(items[i-1], items[i]) > 0 {
			return false
		}
	}
	return true
}

// UpsertProgressBatch persists coalesced playback position deltas in canonical
// (user_id ASC, item_id ASC) lock order across bounded UNNEST chunks on the
// background pool. Unknown or soft-deleted item_ids are silently skipped via
// INNER JOIN catalog_items.
func (p *PGStore) UpsertProgressBatch(ctx context.Context, deltas []ProgressDelta) error {
	if p == nil || len(deltas) == 0 {
		return nil
	}
	bgPool := p.maintenance
	if bgPool == nil {
		bgPool = p.pool
	}
	if bgPool == nil {
		return nil
	}
	ordered := deltas
	if !isOrderedProgressByUserItem(ordered) {
		ordered = slices.Clone(deltas)
		slices.SortFunc(ordered, compareProgressByUserItem)
	}

	for start := 0; start < len(ordered); {
		limit := min(start+pgProgressFlushChunkSize, len(ordered))
		end := start + 1
		for end < limit {
			if ordered[end].UserID == ordered[end-1].UserID && ordered[end].ItemID == ordered[end-1].ItemID {
				break
			}
			end++
		}
		chunk := ordered[start:end]
		n := len(chunk)
		userIDs := make([]int64, n)
		itemIDs := make([]int64, n)
		posMS := make([]int64, n)
		lastPlayed := make(pgtype.FlatArray[pgtype.Timestamptz], n)
		playbackIDs := make([]int64, n)
		for i, d := range chunk {
			userIDs[i] = d.UserID
			itemIDs[i] = d.ItemID
			posMS[i] = max(d.PositionMS, 0)
			lastPlayed[i] = timestamptzFromUnixMilli(d.LastPlayedUnix)
			playbackIDs[i] = max(d.PlaybackID, 0)
		}
		var err error
		for attempt := 0; attempt <= pgDeadlockMaxRetries; attempt++ {
			_, err = bgPool.Exec(ctx, pgUpsertProgressBatchSQL,
				userIDs, itemIDs, posMS, lastPlayed, playbackIDs,
			)
			if err == nil || !isPGDeadlock(err) || attempt == pgDeadlockMaxRetries || ctx.Err() != nil {
				break
			}
		}
		if err != nil {
			return err
		}
		start = end
	}
	return nil
}

func (p *PGStore) SetFavoriteState(ctx context.Context, userID, itemID int64, favorite bool, updatedAt time.Time) (ItemState, error) {
	st, err := scanItemState(p.pool.QueryRow(ctx, pgSetFavoriteStateSQL, userID, itemID, favorite, nullableUTC(updatedAt)))
	if err != nil {
		return ItemState{}, err
	}
	st.EventUnixMS = eventUnixMS(updatedAt)
	return st, nil
}

type pgExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func refreshContainerRollupsExec(ctx context.Context, exec pgExecer, userID int64, itemIDs []int64) error {
	if userID <= 0 || len(itemIDs) == 0 {
		return nil
	}
	if _, err := exec.Exec(ctx, pgLockContainerRollupsSQL, userID, itemIDs); err != nil {
		return err
	}
	_, err := exec.Exec(ctx, pgRefreshContainerRollupsSQL, userID, itemIDs)
	return err
}

// RefreshUserContainerStateTx recomputes and upserts all ancestor container rollups
// for (userID, itemIDs) inside an existing PostgreSQL transaction.
func RefreshUserContainerStateTx(ctx context.Context, tx pgx.Tx, userID int64, itemIDs []int64) error {
	if tx == nil || userID <= 0 || len(itemIDs) == 0 {
		return nil
	}
	return refreshContainerRollupsExec(ctx, tx, userID, itemIDs)
}

// RefreshUserContainerStateByContainerIDsTx recomputes and prunes user_container_state
// rollups directly for the specified containerIDs across every ordering scheme.
func RefreshUserContainerStateByContainerIDsTx(ctx context.Context, tx pgx.Tx, userID int64, containerIDs []int64) error {
	if tx == nil || userID <= 0 || len(containerIDs) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(containerIDs))
	ids := make([]int64, 0, len(containerIDs))
	for _, id := range containerIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	if _, err := tx.Exec(ctx, pgLockContainerRollupsByIDsSQL, userID, ids); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, pgRefreshContainerRollupsByIDsSQL, userID, ids)
	return err
}

// watchedFlipDelta returns +1 for false->true, -1 for true->false, or 0 when unchanged.
func watchedFlipDelta(prevWatched, newWatched bool) int32 {
	if !prevWatched && newWatched {
		return 1
	}
	if prevWatched && !newWatched {
		return -1
	}
	return 0
}

// clampWatchedCountDelta computes LEAST(leafCount, GREATEST(0, current + delta))
// matching pgApplyWatchedCountDeltaSQL's bounds clamping.
func clampWatchedCountDelta(current, leafCount, delta int32) int32 {
	next := current + delta
	if next < 0 {
		next = 0
	}
	if leafCount >= 0 && next > leafCount {
		next = leafCount
	}
	return next
}

type containerDeltaState struct {
	HasRow              bool
	ContainerKind       string
	WatchedCount        int32
	LeafCount           int32
	LastWatchedItemID   int64
	LastWatchedGroupNum int32
	LastWatchedItemNum  int32
	LastWatchedAt       time.Time
	HasLastWatchedAt    bool
	ContainerUpdatedAt  time.Time
}

type itemDeltaEvent struct {
	ItemID          int64
	Delta           int32
	ItemWatchedNow  bool
	GroupNum        int32
	ItemNum         int32
	LastPlayedAt    time.Time
	HasLastPlayedAt bool
	ItemUpdatedAt   time.Time
}

func orderingTupleGreater(g1, i1 int32, id1 int64, g2, i2 int32, id2 int64) bool {
	if g1 != g2 {
		return g1 > g2
	}
	if i1 != i2 {
		return i1 > i2
	}
	return id1 > id2
}

// isContainerDeltaSafe mirrors pgApplyWatchedCountDeltaSQL's delta_safe predicate
// so callers and unit tests can verify exact O(1) eligibility vs NextUp fallback.
func isContainerDeltaSafe(cs containerDeltaState, ev itemDeltaEvent) bool {
	if ev.Delta != 1 && ev.Delta != -1 {
		return false
	}
	if !cs.HasRow || cs.LeafCount <= 0 {
		return false
	}
	if ev.ItemUpdatedAt.IsZero() {
		return false
	}
	if !cs.ContainerUpdatedAt.IsZero() && !cs.ContainerUpdatedAt.Before(ev.ItemUpdatedAt) {
		return false
	}
	if (ev.Delta > 0 && !ev.ItemWatchedNow) || (ev.Delta < 0 && ev.ItemWatchedNow) {
		return false
	}
	if ev.Delta < 0 {
		return cs.WatchedCount+ev.Delta > 0 && cs.LastWatchedItemID != ev.ItemID
	}
	// ev.Delta > 0: non-series containers (season/album) do not drive HomeNextUp.
	if cs.ContainerKind != "series" {
		return true
	}
	// Series container is delta-safe only when its existing last_watched_* NextUp
	// anchor strictly outranks the newly watched episode (marking an older/already-passed
	// episode watched without invalidating HomeNextUp).
	if cs.LastWatchedItemID <= 0 || cs.LastWatchedItemID == ev.ItemID {
		return false
	}
	if !ev.HasLastPlayedAt && cs.HasLastWatchedAt {
		return true
	}
	if cs.HasLastWatchedAt && ev.HasLastPlayedAt && cs.LastWatchedAt.After(ev.LastPlayedAt) {
		return true
	}
	sameTimestamp := (!cs.HasLastWatchedAt && !ev.HasLastPlayedAt) ||
		(cs.HasLastWatchedAt && ev.HasLastPlayedAt && cs.LastWatchedAt.Equal(ev.LastPlayedAt))
	if sameTimestamp {
		return orderingTupleGreater(
			cs.LastWatchedGroupNum, cs.LastWatchedItemNum, cs.LastWatchedItemID,
			ev.GroupNum, ev.ItemNum, ev.ItemID,
		)
	}
	return false
}

func (p *PGStore) applyWatchedCountDeltaTx(
	ctx context.Context,
	tx pgx.Tx,
	userID, itemID int64,
	delta int32,
	lastPlayedAt time.Time,
) (applied bool, fallbackContainerIDs []int64, err error) {
	if tx == nil || userID <= 0 || itemID <= 0 || (delta != 1 && delta != -1) {
		return false, nil, nil
	}
	if _, err := tx.Exec(ctx, pgLockContainerRollupsSQL, userID, []int64{itemID}); err != nil {
		return false, nil, err
	}
	var (
		totalAncestors   int32
		updatedAncestors int32
	)
	if err := tx.QueryRow(
		ctx,
		pgApplyWatchedCountDeltaSQL,
		userID,
		itemID,
		delta,
		nullableUTC(lastPlayedAt),
	).Scan(&totalAncestors, &updatedAncestors, &fallbackContainerIDs); err != nil {
		return false, nil, err
	}
	return len(fallbackContainerIDs) == 0, fallbackContainerIDs, nil
}

// ApplyWatchedCountDelta attempts an O(1) incremental watched_count update on
// warm user_container_state ancestor rows for a single-item watched flip
// (delta = +1 for false->true, -1 for true->false) on the maintenance pool.
// When applied is false, fallbackContainerIDs lists any ancestor containers that
// require exact RefreshContainerRollups / RefreshUserContainerStateByContainerIDsTx
// recomputation (cold row, watched_count reaching 0, series NextUp anchor change,
// or concurrent rollup race).
func (p *PGStore) ApplyWatchedCountDelta(
	ctx context.Context,
	userID, itemID int64,
	delta int32,
	lastPlayedAt time.Time,
) (applied bool, fallbackContainerIDs []int64, err error) {
	if p == nil || p.maintenance == nil || userID <= 0 || itemID <= 0 || (delta != 1 && delta != -1) {
		return false, nil, nil
	}
	tx, err := p.maintenance.Begin(ctx)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	applied, fallbackContainerIDs, err = p.applyWatchedCountDeltaTx(ctx, tx, userID, itemID, delta, lastPlayedAt)
	if err != nil {
		return false, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, nil, err
	}
	return applied, fallbackContainerIDs, nil
}

func (p *PGStore) applyWatchedCountDeltaOrRefresh(
	ctx context.Context,
	userID, itemID int64,
	delta int32,
	lastPlayedAt time.Time,
) error {
	if p == nil || p.maintenance == nil || userID <= 0 || itemID <= 0 {
		return nil
	}
	if delta != 1 && delta != -1 {
		return p.RefreshContainerRollups(ctx, userID, []int64{itemID})
	}
	tx, err := p.maintenance.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	applied, fallbackIDs, err := p.applyWatchedCountDeltaTx(ctx, tx, userID, itemID, delta, lastPlayedAt)
	if err != nil {
		return err
	}
	if !applied && len(fallbackIDs) > 0 {
		// All ancestor container locks for itemID are already held in canonical order
		// within this transaction; recompute only the non-delta-safe containers.
		if _, err := tx.Exec(ctx, pgRefreshContainerRollupsByIDsSQL, userID, fallbackIDs); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// RefreshContainerRollups recomputes and upserts all ancestor container rollups
// for (userID, itemIDs) on the maintenance pool.
func (p *PGStore) RefreshContainerRollups(ctx context.Context, userID int64, itemIDs []int64) error {
	if p == nil || p.maintenance == nil || userID <= 0 || len(itemIDs) == 0 {
		return nil
	}
	tx, err := p.maintenance.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := refreshContainerRollupsExec(ctx, tx, userID, itemIDs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// StartAsyncRollups starts the background coalescing worker that refreshes
// user_container_state asynchronously outside hot playstate write transactions.
func (p *PGStore) StartAsyncRollups(ctx context.Context) {
	if p == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.rollupMu.Lock()
	if p.rollupRunning.Load() {
		p.rollupMu.Unlock()
		return
	}
	ch := make(chan rollupTask, defaultRollupQueueSize)
	stopCh := make(chan context.Context, 1)
	doneCh := make(chan struct{})
	p.rollupCh = ch
	p.rollupStopCh = stopCh
	p.rollupDoneCh = doneCh
	p.rollupRunning.Store(true)
	p.rollupMu.Unlock()

	go p.runAsyncRollupsLoop(ctx, ch, stopCh, doneCh)
}

// StopAsyncRollups drains all queued container rollup refreshes before returning.
func (p *PGStore) StopAsyncRollups(ctx context.Context) {
	if p == nil {
		return
	}
	p.rollupMu.Lock()
	doneCh := p.rollupDoneCh
	stopCh := p.rollupStopCh
	wasRunning := p.rollupRunning.Swap(false)
	p.rollupMu.Unlock()

	if doneCh == nil {
		return
	}
	if wasRunning && stopCh != nil {
		flushCtx := ctx
		if flushCtx == nil {
			flushCtx = context.Background()
		}
		select {
		case stopCh <- flushCtx:
		default:
		}
	}
	<-doneCh
}

func (p *PGStore) runAsyncRollupsLoop(ctx context.Context, ch chan rollupTask, stopCh chan context.Context, doneCh chan struct{}) {
	defer close(doneCh)

	flush := func(flushCtx context.Context, pending map[int64][]rollupTask) {
		if len(pending) == 0 {
			return
		}
		uids := make([]int64, 0, len(pending))
		for uid := range pending {
			uids = append(uids, uid)
		}
		slices.Sort(uids)
		for _, uid := range uids {
			tasks := pending[uid]
			if len(tasks) == 1 && (tasks[0].watchedDelta == 1 || tasks[0].watchedDelta == -1) {
				_ = p.applyWatchedCountDeltaOrRefresh(flushCtx, uid, tasks[0].itemID, tasks[0].watchedDelta, tasks[0].lastPlayedAt)
				continue
			}
			ids := make([]int64, len(tasks))
			for i, t := range tasks {
				ids[i] = t.itemID
			}
			_ = p.RefreshContainerRollups(flushCtx, uid, ids)
		}
	}

	collectBurst := func(first rollupTask) map[int64][]rollupTask {
		pending := map[int64][]rollupTask{first.userID: {first}}
		for range 128 {
			select {
			case k := <-ch:
				pending[k.userID] = append(pending[k.userID], k)
			default:
				return pending
			}
		}
		return pending
	}

	drainAll := func(flushCtx context.Context) {
		pending := make(map[int64][]rollupTask)
		for {
			select {
			case k := <-ch:
				pending[k.userID] = append(pending[k.userID], k)
			default:
				flush(flushCtx, pending)
				return
			}
		}
	}

	for {
		select {
		case k := <-ch:
			burst := collectBurst(k)
			jobCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			flush(jobCtx, burst)
			cancel()
		case flushCtx := <-stopCh:
			drainAll(flushCtx)
			return
		case <-ctx.Done():
			p.rollupMu.Lock()
			if p.rollupCh == ch {
				p.rollupRunning.Store(false)
			}
			p.rollupMu.Unlock()
			select {
			case flushCtx := <-stopCh:
				drainAll(flushCtx)
			default:
				flushCtx, cancel := context.WithTimeout(context.Background(), shutdownFlushTimeout)
				drainAll(flushCtx)
				cancel()
			}
			return
		}
	}
}

func (p *PGStore) scheduleContainerRollup(ctx context.Context, userID int64, itemIDs []int64) {
	if p == nil || userID <= 0 || len(itemIDs) == 0 {
		return
	}
	p.rollupMu.RLock()
	if p.rollupRunning.Load() && p.rollupCh != nil {
		enqueuedAll := true
		for _, id := range itemIDs {
			if id <= 0 {
				continue
			}
			select {
			case p.rollupCh <- rollupTask{userID: userID, itemID: id}:
			default:
				enqueuedAll = false
			}
		}
		p.rollupMu.RUnlock()
		if enqueuedAll {
			return
		}
	} else {
		p.rollupMu.RUnlock()
	}
	_ = p.RefreshContainerRollups(ctx, userID, itemIDs)
}

func (p *PGStore) scheduleContainerRollupDelta(ctx context.Context, userID, itemID int64, delta int32, lastPlayedAt time.Time) {
	if p == nil || userID <= 0 || itemID <= 0 {
		return
	}
	task := rollupTask{
		userID:       userID,
		itemID:       itemID,
		watchedDelta: delta,
		lastPlayedAt: lastPlayedAt,
	}
	p.rollupMu.RLock()
	if p.rollupRunning.Load() && p.rollupCh != nil {
		select {
		case p.rollupCh <- task:
			p.rollupMu.RUnlock()
			return
		default:
		}
	}
	p.rollupMu.RUnlock()
	_ = p.applyWatchedCountDeltaOrRefresh(ctx, userID, itemID, delta, lastPlayedAt)
}

// StartTelemetry launches the background micro-batcher for playback_events.
func (p *PGStore) StartTelemetry(ctx context.Context) {
	if p == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.telemetryMu.Lock()
	if p.telemetryRunning.Load() {
		p.telemetryMu.Unlock()
		return
	}
	qSize := p.telemetryQueueSize
	if qSize <= 0 {
		qSize = defaultTelemetryQueueSize
	}
	flushInt := p.telemetryFlushInterval
	if flushInt <= 0 {
		flushInt = defaultTelemetryFlushInterval
	}
	batchSz := p.telemetryBatchSize
	if batchSz <= 0 {
		batchSz = defaultTelemetryBatchSize
	}
	ch := make(chan PlaybackEvent, qSize)
	stopCh := make(chan context.Context, 1)
	doneCh := make(chan struct{})
	p.telemetryCh = ch
	p.telemetryStopCh = stopCh
	p.telemetryDoneCh = doneCh
	p.telemetryStopErr = nil
	p.telemetryRunning.Store(true)
	p.telemetryMu.Unlock()

	go p.runTelemetryLoop(ctx, ch, stopCh, doneCh, flushInt, batchSz)
}

// StopTelemetry stops the background telemetry micro-batcher and flushes all
// buffered playback_events before returning.
func (p *PGStore) StopTelemetry(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.telemetryMu.Lock()
	doneCh := p.telemetryDoneCh
	stopCh := p.telemetryStopCh
	wasRunning := p.telemetryRunning.Swap(false)
	p.telemetryMu.Unlock()

	if doneCh == nil {
		return nil
	}
	if wasRunning && stopCh != nil {
		flushCtx := ctx
		if flushCtx == nil {
			flushCtx = context.Background()
		}
		select {
		case stopCh <- flushCtx:
		default:
		}
	}
	<-doneCh

	p.telemetryMu.Lock()
	err := p.telemetryStopErr
	p.telemetryMu.Unlock()
	return err
}

func (p *PGStore) runTelemetryLoop(
	ctx context.Context,
	ch chan PlaybackEvent,
	stopCh chan context.Context,
	doneCh chan struct{},
	flushInterval time.Duration,
	batchSize int,
) {
	defer close(doneCh)

	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	batch := make([]PlaybackEvent, 0, batchSize)
	flush := func(flushCtx context.Context) error {
		if len(batch) == 0 {
			return nil
		}
		err := p.flushPlaybackEvents(flushCtx, batch)
		batch = batch[:0]
		return err
	}

	drainAndFlush := func(flushCtx context.Context) {
		var firstErr error
		if err := flush(flushCtx); err != nil && firstErr == nil {
			firstErr = err
		}
		for {
			select {
			case ev := <-ch:
				batch = append(batch, ev)
				if len(batch) >= batchSize {
					if err := flush(flushCtx); err != nil && firstErr == nil {
						firstErr = err
					}
				}
			default:
				if err := flush(flushCtx); err != nil && firstErr == nil {
					firstErr = err
				}
				p.telemetryMu.Lock()
				p.telemetryStopErr = firstErr
				p.telemetryMu.Unlock()
				return
			}
		}
	}

	for {
		select {
		case ev := <-ch:
			batch = append(batch, ev)
			if len(batch) >= batchSize {
				flushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_ = flush(flushCtx)
				cancel()
			}
		case <-ticker.C:
			if len(batch) > 0 {
				flushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_ = flush(flushCtx)
				cancel()
			}
		case flushCtx := <-stopCh:
			drainAndFlush(flushCtx)
			return
		case <-ctx.Done():
			p.telemetryMu.Lock()
			if p.telemetryCh == ch {
				p.telemetryRunning.Store(false)
			}
			p.telemetryMu.Unlock()

			select {
			case flushCtx := <-stopCh:
				drainAndFlush(flushCtx)
			default:
				flushCtx, cancel := context.WithTimeout(context.Background(), shutdownFlushTimeout)
				drainAndFlush(flushCtx)
				cancel()
			}
			return
		}
	}
}

func (p *PGStore) flushPlaybackEvents(ctx context.Context, batch []PlaybackEvent) error {
	if len(batch) == 0 {
		return nil
	}
	if p.telemetryFlushFn != nil {
		cp := make([]PlaybackEvent, len(batch))
		copy(cp, batch)
		return p.telemetryFlushFn(ctx, cp)
	}
	if p.maintenance == nil {
		return nil
	}
	n := len(batch)
	userIDs := make([]int64, n)
	itemIDs := make([]int64, n)
	assetIDs := make([]int64, n)
	sessionIDs := make([]int64, n)
	eventKinds := make([]string, n)
	posMS := make([]int64, n)
	durMS := make([]int64, n)
	clientNames := make([]string, n)
	deviceIDs := make([]string, n)
	deliveryTiers := make([]string, n)
	playbackIDs := make([]int64, n)
	stopReasons := make([]string, n)
	for i, ev := range batch {
		userIDs[i] = ev.UserID
		itemIDs[i] = ev.ItemID
		assetIDs[i] = ev.AssetID
		sessionIDs[i] = ev.SessionID
		eventKinds[i] = ev.EventKind
		posMS[i] = max(ev.PositionMS, 0)
		durMS[i] = max(ev.DurationMS, 0)
		clientNames[i] = ev.ClientName
		deviceIDs[i] = ev.DeviceID
		deliveryTiers[i] = ev.DeliveryTier
		playbackIDs[i] = max(ev.PlaybackID, 0)
		stopReasons[i] = ev.StopReason
	}
	_, err := p.maintenance.Exec(ctx, pgInsertPlaybackEventBatchSQL,
		userIDs, itemIDs, assetIDs, sessionIDs, eventKinds,
		posMS, durMS, clientNames, deviceIDs, deliveryTiers,
		playbackIDs, stopReasons,
	)
	return err
}

// RecordPlaybackEvent appends a playback lifecycle or watch-state event into
// playback_events.
func (p *PGStore) RecordPlaybackEvent(ctx context.Context, ev PlaybackEvent) error {
	if p == nil || ev.UserID <= 0 || ev.ItemID <= 0 || ev.EventKind == "" {
		return nil
	}
	if p.maintenance == nil && p.telemetryFlushFn == nil {
		return nil
	}

	p.telemetryMu.RLock()
	if p.telemetryRunning.Load() && p.telemetryCh != nil {
		select {
		case p.telemetryCh <- ev:
		default:
		}
		p.telemetryMu.RUnlock()
		return nil
	}
	p.telemetryMu.RUnlock()

	if p.telemetryFlushFn != nil {
		return p.telemetryFlushFn(ctx, []PlaybackEvent{ev})
	}
	_, err := p.maintenance.Exec(ctx, pgInsertPlaybackEventSQL,
		ev.UserID,
		ev.ItemID,
		ev.AssetID,
		ev.SessionID,
		ev.EventKind,
		max(ev.PositionMS, 0),
		max(ev.DurationMS, 0),
		ev.ClientName,
		ev.DeviceID,
		ev.DeliveryTier,
		max(ev.PlaybackID, 0),
		ev.StopReason,
	)
	return err
}

type pgWatchedTx interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

func execSetWatchedStateTx(
	ctx context.Context,
	tx pgWatchedTx,
	userID, itemID int64,
	watched bool,
	updatedAt time.Time,
) (ItemState, bool, time.Time, error) {
	sqlStmt := pgSetWatchedFalseSQL
	if watched {
		sqlStmt = pgSetWatchedTrueSQL
	}
	if _, err := tx.Exec(ctx, pgLockUserItemStateSQL, userID, itemID); err != nil {
		return ItemState{}, false, time.Time{}, err
	}
	st, prevWatched, lpExact, err := scanWatchedItemState(tx.QueryRow(ctx, sqlStmt, userID, itemID, nullableUTC(updatedAt)))
	if err != nil {
		return ItemState{}, false, time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemState{}, false, time.Time{}, err
	}
	return st, prevWatched, lpExact, nil
}

func execRecordStoppedCompletedTx(
	ctx context.Context,
	tx pgWatchedTx,
	userID, itemID int64,
	tsArg *time.Time,
	playbackID int64,
	reason string,
) (ItemState, bool, bool, time.Time, error) {
	if _, err := tx.Exec(ctx, pgLockUserItemStateSQL, userID, itemID); err != nil {
		return ItemState{}, false, false, time.Time{}, err
	}
	st, duplicate, prevWatched, lpExact, err := scanStopCompletedItemState(
		tx.QueryRow(ctx, pgRecordStoppedCompletedSQL, userID, itemID, tsArg, playbackID, reason),
	)
	if err != nil {
		return ItemState{}, false, false, time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemState{}, false, false, time.Time{}, err
	}
	return st, duplicate, prevWatched, lpExact, nil
}

func (p *PGStore) SetWatchedState(ctx context.Context, userID, itemID int64, watched bool, updatedAt time.Time) (ItemState, error) {
	eventKind := "unwatched"
	if watched {
		eventKind = "watched"
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return ItemState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	st, prevWatched, lpExact, err := execSetWatchedStateTx(ctx, tx, userID, itemID, watched, updatedAt)
	if err != nil {
		return ItemState{}, err
	}
	st.EventUnixMS = eventUnixMS(updatedAt)
	delta := watchedFlipDelta(prevWatched, st.Watched)
	if delta != 0 || st.Watched {
		p.scheduleContainerRollupDelta(ctx, userID, itemID, delta, lpExact)
	}

	_ = p.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:     userID,
		ItemID:     itemID,
		EventKind:  eventKind,
		PositionMS: st.PositionMS,
	})
	return st, nil
}

// CommitPlaybackStop persists a terminal playback transition directly on
// user_item_state, using last_playback_id for cross-restart idempotency and
// active_playback_id to prevent superseded instances from overwriting progress.
func (p *PGStore) CommitPlaybackStop(ctx context.Context, req StopPlaybackRequest, wasPresented, completed bool) (ItemState, bool, error) {
	if p == nil || p.pool == nil {
		return ItemState{}, false, ErrAdmissionUnavailable
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	pos := max(req.PositionMS, 0)
	dur := max(req.LogicalDurationMS, 0)

	if !wasPresented {
		// Unpresented planned instances never mutate watch history or resume.
		existing, found, err := p.Get(ctx, req.UserID, req.ItemID)
		if err != nil {
			return ItemState{}, false, err
		}
		if found {
			existing.EventUnixMS = eventUnixMS(now)
			existing.TerminalPlaybackID = req.PlaybackID
			dup := req.PlaybackID > 0 && existing.LastPlaybackID == req.PlaybackID
			return existing, dup, nil
		}
		return ItemState{
			UserID:             req.UserID,
			ItemID:             req.ItemID,
			EventUnixMS:        eventUnixMS(now),
			TerminalPlaybackID: req.PlaybackID,
		}, false, nil
	}

	tsArg := nullableUTC(now)
	var (
		st          ItemState
		duplicate   bool
		prevWatched bool
		lpExact     time.Time
		err         error
	)
	if completed {
		var tx pgx.Tx
		tx, err = p.pool.Begin(ctx)
		if err == nil {
			st, duplicate, prevWatched, lpExact, err = execRecordStoppedCompletedTx(
				ctx, tx, req.UserID, req.ItemID, tsArg, req.PlaybackID, string(req.Reason),
			)
			if err != nil {
				_ = tx.Rollback(ctx)
			}
		}
	} else {
		st, duplicate, err = scanStopItemState(p.pool.QueryRow(ctx, pgRecordStoppedProgressSQL, req.UserID, req.ItemID, pos, tsArg, req.PlaybackID, string(req.Reason)))
	}
	if err != nil {
		return ItemState{}, false, err
	}
	st.EventUnixMS = eventUnixMS(now)
	st.TerminalPlaybackID = req.PlaybackID
	if duplicate {
		return st, true, nil
	}
	if completed {
		delta := watchedFlipDelta(prevWatched, st.Watched)
		p.scheduleContainerRollupDelta(ctx, req.UserID, req.ItemID, delta, lpExact)
	}

	_ = p.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:       req.UserID,
		ItemID:       req.ItemID,
		AssetID:      req.AssetID,
		SessionID:    req.AuthSessionID,
		PlaybackID:   req.PlaybackID,
		EventKind:    "stop",
		StopReason:   string(req.Reason),
		PositionMS:   pos,
		DurationMS:   dur,
		ClientName:   req.ClientName,
		DeviceID:     req.DeviceID,
		DeliveryTier: req.DeliveryTier,
	})
	return st, false, nil
}

func (p *PGStore) Get(ctx context.Context, userID, itemID int64) (ItemState, bool, error) {
	st, err := scanItemState(p.pool.QueryRow(ctx, `
		SELECT user_id, item_id, watched, position_ms, play_count, favorite, last_played_at,
		       active_playback_id, last_playback_id, last_stop_reason
		FROM user_item_state
		WHERE user_id = $1 AND item_id = $2`,
		userID, itemID,
	))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ItemState{}, false, nil
		}
		return ItemState{}, false, err
	}
	return st, true, nil
}
