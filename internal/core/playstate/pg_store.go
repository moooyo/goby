package playstate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	defaultTelemetryQueueSize     = 4096
	defaultTelemetryFlushInterval = 500 * time.Millisecond
	defaultTelemetryBatchSize     = 256
	pgProgressFlushChunkSize      = 1024
	pgDeadlockMaxRetries          = 2
)

// TxEventPublisher is an optional interface implemented by *bus.PGBus for
// publishing durable cluster events atomically inside an existing PostgreSQL
// transaction.
type TxEventPublisher interface {
	PublishTx(ctx context.Context, tx pgx.Tx, topic bus.Topic, payload any) (int64, error)
}

var _ TxEventPublisher = (*bus.PGBus)(nil)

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
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, resume_owner_playback_id, resume_owner_version`

	pgSetWatchedTrueSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, watched, position_ms, play_count,
			last_played_at, position_updated_at, watched_updated_at, updated_at
		)
		VALUES ($1, $2, TRUE, 0, 1, COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), now())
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
			resume_owner_playback_id = CASE
				WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN NULL
				ELSE user_item_state.resume_owner_playback_id
			END,
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, resume_owner_playback_id, resume_owner_version`

	pgSetWatchedFalseSQL = `
		INSERT INTO user_item_state (user_id, item_id, watched, watched_updated_at, updated_at)
		VALUES ($1, $2, FALSE, COALESCE($3::timestamptz, now()), now())
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			watched = CASE
				WHEN user_item_state.watched_updated_at IS NULL
				  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
				THEN FALSE
				ELSE user_item_state.watched
			END,
			watched_updated_at = GREATEST(COALESCE(user_item_state.watched_updated_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, resume_owner_playback_id, resume_owner_version`

	pgRecordStoppedCompletedSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, watched, position_ms, play_count,
			last_played_at, position_updated_at, watched_updated_at, updated_at
		)
		VALUES ($1, $2, TRUE, 0, 1, COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), now())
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
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, resume_owner_playback_id, resume_owner_version`

	pgRecordStoppedProgressSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, position_ms, last_played_at, position_updated_at, updated_at
		)
		VALUES ($1, $2, $3, COALESCE($4::timestamptz, now()), COALESCE($4::timestamptz, now()), now())
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			position_ms = CASE
				WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN EXCLUDED.position_ms
				ELSE user_item_state.position_ms
			END,
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, resume_owner_playback_id, resume_owner_version`

	// pgLockContainerRollupsSQL serializes concurrent READ COMMITTED rollup
	// transactions for the same (user_id, container_id) in strict ascending
	// container_id order before running pgRefreshContainerRollupsSQL so each
	// waiter acquires a fresh statement snapshot after the prior tx commits.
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
		),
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
			WHERE uis.watched OR uis.last_played_at IS NOT NULL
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
			  AND r.watched_count = 0
			  AND r.last_played_at IS NULL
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
			now()
		FROM rollup
		WHERE watched_count > 0 OR last_played_at IS NOT NULL
		ORDER BY user_id ASC, container_id ASC, scheme ASC
		ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
			container_kind         = EXCLUDED.container_kind,
			watched_count          = EXCLUDED.watched_count,
			last_played_at         = EXCLUDED.last_played_at,
			last_watched_item_id   = EXCLUDED.last_watched_item_id,
			last_watched_group_num = EXCLUDED.last_watched_group_num,
			last_watched_item_num  = EXCLUDED.last_watched_item_num,
			last_watched_at        = EXCLUDED.last_watched_at,
			updated_at             = now()`

	// pgLockContainerRollupsByIDsSQL acquires the same deterministic
	// per-(user_id, container_id) advisory locks as pgLockContainerRollupsSQL
	// directly from an explicit container_id list (used after cross-container
	// item merges or deletes when source catalog_orderings no longer exist).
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

	// pgRefreshContainerRollupsByIDsSQL recomputes and prunes user_container_state
	// for explicit container_ids across all schemes (unioning existing rows in
	// user_container_state with active schemes in catalog_orderings so containers
	// that now have zero remaining children are still pruned cleanly).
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
		),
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
			now()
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
			updated_at             = now()`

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

	// Per-user atomic admission lock (prevents concurrent cross-node cap races).
	pgLockUserAdmissionSQL = `
		SELECT pg_advisory_xact_lock(
			hashtextextended('goby_padmit:' || $1::bigint::text, 0)
		)`

	pgPruneExpiredUserLeasesSQL = `
		DELETE FROM playback_active_leases
		WHERE user_id = $1 AND expires_at <= $2`

	pgCheckTerminalReceiptExistsSQL = `
		SELECT 1
		FROM playback_terminal_receipts
		WHERE playback_id = $1`

	pgGetLeaseByPlaybackIDSQL = `
		SELECT
			playback_id, user_id, auth_session_id, item_id, asset_id,
			logical_duration_ms, owner_version, intent_revision, plan_revision, last_event_seq,
			state, node_id, expires_at
		FROM playback_active_leases
		WHERE playback_id = $1`

	pgGetLeaseByCreateOpSQL = `
		SELECT
			playback_id, user_id, auth_session_id, item_id, asset_id,
			logical_duration_ms, owner_version, intent_revision, plan_revision, last_event_seq,
			state, node_id, expires_at
		FROM playback_active_leases
		WHERE user_id = $1 AND create_op_id = $2 AND expires_at > $3`

	pgCountUserActiveLeasesSQL = `
		SELECT COUNT(*)::integer
		FROM playback_active_leases
		WHERE user_id = $1 AND expires_at > $2`

	pgNextOwnerVersionSQL = `
		SELECT GREATEST(
			COALESCE((SELECT resume_owner_version FROM user_item_state WHERE user_id = $1 AND item_id = $2), 0),
			COALESCE((SELECT MAX(owner_version) FROM playback_active_leases WHERE user_id = $1 AND item_id = $2), 0)
		) + 1`

	pgInsertActiveLeaseSQL = `
		INSERT INTO playback_active_leases (
			playback_id, user_id, auth_session_id, item_id, asset_id,
			logical_duration_ms, create_op_id, owner_version,
			intent_revision, plan_revision, last_event_seq,
			state, node_id, expires_at, created_at, updated_at
		)
		VALUES ($3, $1, $4, $2, $5, $6, $7, (` + pgNextOwnerVersionSQL + `), $8, $9, 0, $10, $11, $12, now(), now())
		RETURNING owner_version`

	pgUpdateActiveLeaseSQL = `
		UPDATE playback_active_leases
		SET auth_session_id     = CASE WHEN auth_session_id = 0 AND $2 > 0 THEN $2 ELSE auth_session_id END,
			asset_id            = CASE WHEN $3 > 0 THEN $3 ELSE asset_id END,
			logical_duration_ms = CASE WHEN $4 > 0 THEN $4 ELSE logical_duration_ms END,
			intent_revision     = GREATEST(intent_revision, $5),
			plan_revision       = CASE WHEN $6 > 0 THEN GREATEST(plan_revision, $6) WHEN $7::boolean THEN GREATEST(plan_revision, 1) + 1 ELSE plan_revision END,
			node_id             = CASE WHEN $8 <> '' THEN $8 ELSE node_id END,
			expires_at          = GREATEST(expires_at, $9),
			updated_at          = now()
		WHERE playback_id = $1
		RETURNING auth_session_id, asset_id, logical_duration_ms, owner_version, intent_revision, plan_revision, state, expires_at`

	pgConfirmLeasePresentedSQL = `
		UPDATE playback_active_leases
		SET state = 'presenting',
			owner_version = (` + pgNextOwnerVersionSQL + `),
			updated_at = now()
		WHERE user_id = $1 AND item_id = $2 AND playback_id = $3
		RETURNING owner_version`

	// The state predicate must be identical for both the no-op guard and
	// the assignment. An older node can extend expiry but cannot roll back
	// sequence, intent or plan, or revert a presented lease to planned.
	pgLeaseStateAdvancesSQL = `(u.state <> pal.state
		AND u.last_event_seq >= pal.last_event_seq AND u.intent_revision >= pal.intent_revision
		AND u.plan_revision >= pal.plan_revision
		AND u.state IN ('planned', 'presenting', 'paused', 'seeking', 'recovering')
		AND (pal.state = 'planned' OR u.state <> 'planned'))`

	pgRenewActiveLeasesSQL = `
		UPDATE playback_active_leases pal
		SET expires_at      = GREATEST(pal.expires_at, COALESCE(u.expires_at, pal.expires_at)),
			state           = CASE WHEN ` + pgLeaseStateAdvancesSQL + ` THEN u.state ELSE pal.state END,
			last_event_seq  = GREATEST(pal.last_event_seq, u.last_event_seq),
			intent_revision = GREATEST(pal.intent_revision, u.intent_revision),
			plan_revision   = GREATEST(pal.plan_revision, u.plan_revision),
			updated_at      = now()
		FROM unnest($1::bigint[], $2::text[], $3::bigint[], $4::bigint[], $5::bigint[], $6::timestamptz[])
		     AS u(playback_id, state, last_event_seq, intent_revision, plan_revision, expires_at)
		WHERE pal.playback_id = u.playback_id
		  AND (u.expires_at > pal.expires_at
			OR u.last_event_seq > pal.last_event_seq
			OR u.intent_revision > pal.intent_revision
			OR u.plan_revision > pal.plan_revision
			OR ` + pgLeaseStateAdvancesSQL + `)`

	pgReleaseActiveLeaseSQL = `
		DELETE FROM playback_active_leases
		WHERE playback_id = $1`

	// Per-(user_id, item_id) stop lock (strictly precedes goby_ucs rollup locks).
	pgLockPlaybackStopSQL = `
		SELECT pg_advisory_xact_lock(
			hashtextextended('goby_pstop:' || $1::bigint::text || ':' || $2::bigint::text, 0)
		)`

	pgFindTerminalReceiptByOpSQL = `
		SELECT playback_id
		FROM playback_terminal_receipts
		WHERE user_id = $1 AND terminal_op_id = $2`

	pgGetTerminalReceiptByIDSQL = `
		SELECT
			playback_id, user_id, item_id, COALESCE(auth_session_id, 0), COALESCE(asset_id, 0),
			terminal_op_id, event_seq, intent_revision, plan_revision,
			stop_reason, reported_position_ms, logical_duration_ms,
			completed, state_mutated,
			result_watched, result_position_ms, result_play_count, result_favorite, result_last_played_at,
			committed_at
		FROM playback_terminal_receipts
		WHERE playback_id = $1`

	pgGetLeaseForStopSQL = `
		SELECT
			user_id, item_id, auth_session_id, asset_id, logical_duration_ms,
			owner_version, intent_revision, plan_revision, last_event_seq, state
		FROM playback_active_leases
		WHERE playback_id = $1
		FOR UPDATE`

	pgSelectUserItemStateForUpdateSQL = `
		SELECT
			user_id, item_id, watched, position_ms, play_count, favorite, last_played_at,
			resume_owner_playback_id, resume_owner_version
		FROM user_item_state
		WHERE user_id = $1 AND item_id = $2
		FOR UPDATE`

	pgRecordPlaybackStoppedCompletedSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, watched, position_ms, play_count,
			last_played_at, position_updated_at, watched_updated_at,
			resume_owner_playback_id, resume_owner_version, updated_at
		)
		VALUES (
			$1, $2, TRUE, 0, 1,
			COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()),
			NULLIF($4::bigint, 0), $5, now()
		)
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			watched = CASE
				WHEN $6::boolean
				  OR user_item_state.watched_updated_at IS NULL
				  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
				THEN TRUE
				ELSE user_item_state.watched
			END,
			play_count = CASE
				WHEN $6::boolean
				  OR user_item_state.watched_updated_at IS NULL
				  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
				THEN user_item_state.play_count + 1
				ELSE user_item_state.play_count
			END,
			watched_updated_at = GREATEST(COALESCE(user_item_state.watched_updated_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at),
			position_ms = CASE
				WHEN $6::boolean
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN 0
				ELSE user_item_state.position_ms
			END,
			resume_owner_playback_id = CASE
				WHEN $6::boolean
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN COALESCE(EXCLUDED.resume_owner_playback_id, user_item_state.resume_owner_playback_id)
				ELSE user_item_state.resume_owner_playback_id
			END,
			resume_owner_version = GREATEST(user_item_state.resume_owner_version, EXCLUDED.resume_owner_version),
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, resume_owner_playback_id, resume_owner_version`

	pgRecordPlaybackStoppedProgressSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, position_ms, last_played_at, position_updated_at,
			resume_owner_playback_id, resume_owner_version, updated_at
		)
		VALUES (
			$1, $2, $3, COALESCE($4::timestamptz, now()), COALESCE($4::timestamptz, now()),
			NULLIF($5::bigint, 0), $6, now()
		)
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			position_ms = CASE
				WHEN $7::boolean
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN EXCLUDED.position_ms
				ELSE user_item_state.position_ms
			END,
			resume_owner_playback_id = CASE
				WHEN $7::boolean
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN COALESCE(EXCLUDED.resume_owner_playback_id, user_item_state.resume_owner_playback_id)
				ELSE user_item_state.resume_owner_playback_id
			END,
			resume_owner_version = GREATEST(user_item_state.resume_owner_version, EXCLUDED.resume_owner_version),
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, resume_owner_playback_id, resume_owner_version`

	pgInsertTerminalReceiptSQL = `
		INSERT INTO playback_terminal_receipts (
			playback_id, user_id, item_id, auth_session_id, asset_id,
			terminal_op_id, event_seq, intent_revision, plan_revision,
			stop_reason, reported_position_ms, logical_duration_ms,
			completed, state_mutated,
			result_watched, result_position_ms, result_play_count, result_favorite, result_last_played_at,
			committed_at
		)
		VALUES (
			$1, $2, $3, NULLIF($4::bigint, 0), NULLIF($5::bigint, 0),
			$6, $7, $8, $9,
			$10, $11, $12,
			$13, $14,
			$15, $16, $17, $18, $19,
			COALESCE($20::timestamptz, now())
		)
		RETURNING committed_at`
)

// Both progress writes must enforce the same owner and manual-update fence.
// Only the static SQL aliases differ; no runtime values are interpolated.
const pgProgressGuardSQL = `(
	(
		EXCLUDED.resume_owner_version > 0
		AND EXCLUDED.resume_owner_version = user_item_state.resume_owner_version
		AND (user_item_state.resume_owner_playback_id IS NULL
			OR user_item_state.resume_owner_playback_id = EXCLUDED.resume_owner_playback_id)
		AND (COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
			OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) < EXCLUDED.position_updated_at)
	)
	OR (
		EXCLUDED.resume_owner_version > 0
		AND EXCLUDED.resume_owner_version > user_item_state.resume_owner_version
		AND (user_item_state.resume_owner_playback_id IS NOT NULL
			OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
			OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) < EXCLUDED.position_updated_at)
	)
	OR (
		EXCLUDED.resume_owner_version = 0
		AND (COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
			OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) < EXCLUDED.position_updated_at)
	)
)`

var (
	pgUpsertProgressBatchSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, position_ms, last_played_at, position_updated_at,
			resume_owner_playback_id, resume_owner_version, updated_at
		)
		SELECT
			u.user_id, u.item_id, u.pos, u.lp, u.lp,
			NULLIF(u.playback_id, 0), u.owner_version, now()
		FROM unnest(
			$1::bigint[], $2::bigint[], $3::bigint[], $4::timestamptz[],
			$5::bigint[], $6::bigint[]
		) AS u(user_id, item_id, pos, lp, playback_id, owner_version)
		JOIN catalog_items ci ON ci.id = u.item_id
		WHERE (
			u.playback_id = 0
			-- Lock in the same order as stop: lease first, then user_item_state.
			-- A receipt-only check could see a snapshot taken before a concurrent stop.
			OR (EXISTS (
				SELECT 1 FROM playback_active_leases pal
				WHERE pal.playback_id = u.playback_id AND pal.user_id = u.user_id AND pal.item_id = u.item_id
				AND pal.owner_version = u.owner_version FOR KEY SHARE
			) AND NOT EXISTS (
				SELECT 1
				FROM playback_terminal_receipts ptr
				WHERE ptr.playback_id = u.playback_id
			))
		)
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			position_ms = EXCLUDED.position_ms,
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			resume_owner_playback_id = COALESCE(EXCLUDED.resume_owner_playback_id, user_item_state.resume_owner_playback_id),
			resume_owner_version = GREATEST(user_item_state.resume_owner_version, EXCLUDED.resume_owner_version),
			updated_at = now()
		WHERE ` + pgProgressGuardSQL

	// pgFlushCombinedHeartbeatsSQL renews dirty leases and updates existing
	// user_item_state rows in one statement, preserving lease-before-item lock
	// order while avoiding separate FOR KEY SHARE and ON CONFLICT lock WAL.
	// Any playback_id whose progress row was not updated (e.g. first insert,
	// no-op lease renewal, or concurrent stop) is returned for fallback handling
	// via pgUpsertProgressBatchSQL so no valid progress update is ever dropped.
	pgFlushCombinedHeartbeatsSQL = `
		WITH renewed AS (
			UPDATE playback_active_leases pal
			SET expires_at      = GREATEST(pal.expires_at, COALESCE(u.expires_at, pal.expires_at)),
				state           = CASE WHEN ` + pgLeaseStateAdvancesSQL + ` THEN u.state ELSE pal.state END,
				last_event_seq  = GREATEST(pal.last_event_seq, u.last_event_seq),
				intent_revision = GREATEST(pal.intent_revision, u.intent_revision),
				plan_revision   = GREATEST(pal.plan_revision, u.plan_revision),
				updated_at      = now()
			FROM unnest(
				$1::bigint[], $2::bigint[], $3::bigint[], $4::bigint[], $5::bigint[], $6::timestamptz[],
				$7::text[], $8::bigint[], $9::bigint[], $10::bigint[], $11::timestamptz[]
			) AS u(
				playback_id, user_id, item_id, owner_version, pos, lp,
				state, last_event_seq, intent_revision, plan_revision, expires_at
			)
			WHERE pal.playback_id = u.playback_id
			  AND (u.expires_at > pal.expires_at
				OR u.last_event_seq > pal.last_event_seq
				OR u.intent_revision > pal.intent_revision
				OR u.plan_revision > pal.plan_revision
				OR ` + pgLeaseStateAdvancesSQL + `)
			RETURNING
				pal.playback_id,
				pal.user_id,
				pal.item_id,
				pal.owner_version,
				u.pos,
				u.lp,
				(pal.user_id = u.user_id AND pal.item_id = u.item_id AND pal.owner_version = u.owner_version) AS owner_ok
		),
		updated AS (
			UPDATE user_item_state uis
			SET position_ms              = r.pos,
				last_played_at           = GREATEST(COALESCE(uis.last_played_at, '-infinity'::timestamptz), r.lp),
				position_updated_at      = GREATEST(COALESCE(uis.position_updated_at, uis.last_played_at, '-infinity'::timestamptz), r.lp),
				resume_owner_playback_id = r.playback_id,
				resume_owner_version     = GREATEST(uis.resume_owner_version, r.owner_version),
				updated_at               = now()
			FROM renewed r
			WHERE r.owner_ok
			  AND NOT EXISTS (
				SELECT 1
				FROM playback_terminal_receipts ptr
				WHERE ptr.playback_id = r.playback_id
			  )
			  AND uis.user_id = r.user_id
			  AND uis.item_id = r.item_id
			  AND ` + strings.NewReplacer(
		"user_item_state.", "uis.",
		"EXCLUDED.resume_owner_playback_id", "r.playback_id",
		"EXCLUDED.resume_owner_version", "r.owner_version",
		"EXCLUDED.position_updated_at", "r.lp",
	).Replace(pgProgressGuardSQL) + `
			RETURNING r.playback_id
		)
		SELECT u.playback_id
		FROM unnest($1::bigint[]) AS u(playback_id)
		WHERE (SELECT count(*) FROM updated) < $12::bigint
		  AND NOT EXISTS (
			SELECT 1
			FROM updated upd
			WHERE upd.playback_id = u.playback_id
		  )`
)

// PGStore persists playstate batches using bulk UNNEST into user_item_state.
type PGStore struct {
	pool        *pgxpool.Pool
	maintenance *pgxpool.Pool

	txPubMu sync.RWMutex
	txPub   TxEventPublisher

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
}

// NewPGStore returns a PostgreSQL 17 playstate store.
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return NewPGStoreWithMaintenance(pool, pool)
}

// NewPGStoreWithMaintenance keeps telemetry and retention off the admission,
// progress and durable stop pool. Both pools must address the same database.
func NewPGStoreWithMaintenance(pool, maintenance *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool, maintenance: maintenance}
}

// SetTxPublisher configures an optional transactional bus publisher (e.g. *bus.PGBus)
// so critical playstate mutations emit TopicPlaystate atomically inside the same PG tx.
func (p *PGStore) SetTxPublisher(pub TxEventPublisher) {
	if p == nil {
		return
	}
	p.txPubMu.Lock()
	p.txPub = pub
	p.txPubMu.Unlock()
}

func (p *PGStore) getTxPublisher() TxEventPublisher {
	if p == nil {
		return nil
	}
	p.txPubMu.RLock()
	pub := p.txPub
	p.txPubMu.RUnlock()
	return pub
}

// PublishesPlaystateInTx reports whether critical store mutations already emit
// TopicPlaystate inside their PostgreSQL transaction so Service can skip
// issuing a redundant second Publish after commit.
func (p *PGStore) PublishesPlaystateInTx() bool {
	return p.getTxPublisher() != nil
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
	var ownerPID *int64
	if err := row.Scan(
		&st.UserID, &st.ItemID, &st.Watched, &st.PositionMS, &st.PlayCount, &st.Favorite, &lp,
		&ownerPID, &st.ResumeOwnerVersion,
	); err != nil {
		return ItemState{}, err
	}
	if lp != nil {
		st.LastPlayedUnix = lp.UTC().UnixMilli()
	}
	if ownerPID != nil {
		st.ResumeOwnerPlaybackID = *ownerPID
	}
	return st, nil
}

func scanTerminalReceipt(row pgx.Row) (TerminalReceipt, error) {
	var r TerminalReceipt
	var reason string
	var resultLP *time.Time
	var committedAt time.Time
	if err := row.Scan(
		&r.PlaybackID, &r.UserID, &r.ItemID, &r.AuthSessionID, &r.AssetID,
		&r.TerminalOpID, &r.EventSeq, &r.IntentRevision, &r.PlanRevision,
		&reason, &r.ReportedPositionMS, &r.LogicalDurationMS,
		&r.Completed, &r.StateMutated,
		&r.ResultState.Watched, &r.ResultState.PositionMS, &r.ResultState.PlayCount, &r.ResultState.Favorite, &resultLP,
		&committedAt,
	); err != nil {
		return TerminalReceipt{}, err
	}
	r.Reason = StopReason(reason)
	r.ResultState.UserID = r.UserID
	r.ResultState.ItemID = r.ItemID
	r.ResultState.TerminalPlaybackID = r.PlaybackID
	if resultLP != nil {
		r.ResultState.LastPlayedUnix = resultLP.UTC().UnixMilli()
	}
	r.CommittedAtUnixMS = committedAt.UTC().UnixMilli()
	r.ResultState.EventUnixMS = r.CommittedAtUnixMS
	return r, nil
}

func nullableUTC(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func (p *PGStore) UpsertBatch(ctx context.Context, states []ItemState) error {
	if len(states) == 0 {
		return nil
	}
	// Sort deterministically by (user_id ASC, item_id ASC) to prevent 40P01 deadlocks.
	ordered := slices.Clone(states)
	slices.SortFunc(ordered, func(a, b ItemState) int {
		if a.UserID != b.UserID {
			if a.UserID < b.UserID {
				return -1
			}
			return 1
		}
		if a.ItemID < b.ItemID {
			return -1
		}
		if a.ItemID > b.ItemID {
			return 1
		}
		return 0
	})

	userIDs := make([]int64, len(ordered))
	itemIDs := make([]int64, len(ordered))
	watched := make([]bool, len(ordered))
	posMS := make([]int64, len(ordered))
	playCounts := make([]int32, len(ordered))
	favorites := make([]bool, len(ordered))
	lastPlayed := make([]*time.Time, len(ordered))
	itemsByUser := make(map[int64][]int64)
	for i, st := range ordered {
		userIDs[i] = st.UserID
		itemIDs[i] = st.ItemID
		watched[i] = st.Watched
		posMS[i] = st.PositionMS
		playCounts[i] = st.PlayCount
		favorites[i] = st.Favorite
		if st.LastPlayedUnix > 0 {
			ts := time.UnixMilli(st.LastPlayedUnix).UTC()
			lastPlayed[i] = &ts
		}
		if st.UserID > 0 && st.ItemID > 0 {
			itemsByUser[st.UserID] = append(itemsByUser[st.UserID], st.ItemID)
		}
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, pgUpsertBatchSQL,
		userIDs, itemIDs, watched, posMS, playCounts, favorites, lastPlayed,
	); err != nil {
		return err
	}

	// Maintain user_container_state in canonical user_id ASC lock order inside the same tx.
	orderedUsers := make([]int64, 0, len(itemsByUser))
	for uid := range itemsByUser {
		orderedUsers = append(orderedUsers, uid)
	}
	slices.Sort(orderedUsers)
	for _, uid := range orderedUsers {
		if err := refreshContainerRollupsExec(ctx, tx, uid, itemsByUser[uid]); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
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

func timestamptzFromTime(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{
		Time:  t.UTC(),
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
	if a.PlaybackID < b.PlaybackID {
		return -1
	}
	if a.PlaybackID > b.PlaybackID {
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

// FlushHeartbeats persists coalesced progress deltas and dirty playback lease
// renewals together. Matched v6 heartbeats run in one combined statement per
// chunk without intermediate sorting or struct cloning; any progress row not
// updated by the fast path (first insert, no-op lease renewal, or unmatched row)
// falls back to UpsertProgressBatch so progress and leases are never dropped.
func (p *PGStore) FlushHeartbeats(ctx context.Context, deltas []ProgressDelta, leases []LeaseHeartbeatUpdate) (progressErr, leaseErr error) {
	if p == nil || p.pool == nil || (len(deltas) == 0 && len(leases) == 0) {
		return nil, nil
	}
	if len(deltas) == 0 {
		return nil, p.RenewPlaybackLeases(ctx, leases)
	}
	if len(leases) == 0 {
		return p.UpsertProgressBatch(ctx, deltas), nil
	}

	leaseIdx := make(map[int64]int, len(leases))
	for i, l := range leases {
		if _, dup := leaseIdx[l.PlaybackID]; dup {
			leaseIdx[l.PlaybackID] = -1
			continue
		}
		leaseIdx[l.PlaybackID] = i
	}
	usedLease := make([]bool, len(leases))
	matchedLeases := 0

	chunkCap := min(len(deltas), len(leases), pgProgressFlushChunkSize)
	playbackIDs := make([]int64, 0, chunkCap)
	userIDs := make([]int64, 0, chunkCap)
	itemIDs := make([]int64, 0, chunkCap)
	ownerVersions := make([]int64, 0, chunkCap)
	posMS := make([]int64, 0, chunkCap)
	lastPlayed := make(pgtype.FlatArray[pgtype.Timestamptz], 0, chunkCap)
	states := make([]string, 0, chunkCap)
	seqs := make([]int64, 0, chunkCap)
	intents := make([]int64, 0, chunkCap)
	plans := make([]int64, 0, chunkCap)
	exps := make(pgtype.FlatArray[pgtype.Timestamptz], 0, chunkCap)
	chunkDeltaIdx := make([]int, 0, chunkCap)

	var fallbackProgress []ProgressDelta
	var missedIDs []int64

	flushChunk := func() error {
		n := len(playbackIDs)
		if n == 0 {
			return nil
		}
		var err error
		for attempt := 0; attempt <= pgDeadlockMaxRetries; attempt++ {
			missedIDs = missedIDs[:0]
			var rows pgx.Rows
			rows, err = p.pool.Query(ctx, pgFlushCombinedHeartbeatsSQL,
				playbackIDs, userIDs, itemIDs, ownerVersions, posMS, lastPlayed,
				states, seqs, intents, plans, exps, int64(n),
			)
			if err == nil {
				for rows.Next() {
					var pid int64
					if scanErr := rows.Scan(&pid); scanErr != nil {
						err = scanErr
						break
					}
					missedIDs = append(missedIDs, pid)
				}
				if err == nil {
					err = rows.Err()
				}
				rows.Close()
			}
			if err == nil || !isPGDeadlock(err) || attempt == pgDeadlockMaxRetries || ctx.Err() != nil {
				break
			}
		}
		if err != nil {
			return err
		}
		if len(missedIDs) > 0 {
			if len(missedIDs) == n {
				for _, di := range chunkDeltaIdx {
					fallbackProgress = append(fallbackProgress, deltas[di])
				}
			} else {
				byPID := make(map[int64]int, n)
				for k, pid := range playbackIDs {
					byPID[pid] = chunkDeltaIdx[k]
				}
				for _, pid := range missedIDs {
					if di, ok := byPID[pid]; ok {
						fallbackProgress = append(fallbackProgress, deltas[di])
					}
				}
			}
		}
		playbackIDs = playbackIDs[:0]
		userIDs = userIDs[:0]
		itemIDs = itemIDs[:0]
		ownerVersions = ownerVersions[:0]
		posMS = posMS[:0]
		lastPlayed = lastPlayed[:0]
		states = states[:0]
		seqs = seqs[:0]
		intents = intents[:0]
		plans = plans[:0]
		exps = exps[:0]
		chunkDeltaIdx = chunkDeltaIdx[:0]
		return nil
	}

	for di, d := range deltas {
		if d.PlaybackID > 0 {
			if li, ok := leaseIdx[d.PlaybackID]; ok && li >= 0 && !usedLease[li] {
				usedLease[li] = true
				matchedLeases++
				l := leases[li]
				playbackIDs = append(playbackIDs, l.PlaybackID)
				userIDs = append(userIDs, d.UserID)
				itemIDs = append(itemIDs, d.ItemID)
				ownerVersions = append(ownerVersions, max(d.OwnerVersion, 0))
				posMS = append(posMS, max(d.PositionMS, 0))
				lastPlayed = append(lastPlayed, timestamptzFromUnixMilli(d.LastPlayedUnix))
				states = append(states, string(l.State))
				seqs = append(seqs, max(l.EventSeq, 0))
				intents = append(intents, max(l.IntentRevision, 0))
				plans = append(plans, max(l.PlanRevision, 0))
				exps = append(exps, timestamptzFromTime(l.ExpiresAt))
				chunkDeltaIdx = append(chunkDeltaIdx, di)
				if len(playbackIDs) == pgProgressFlushChunkSize {
					if err := flushChunk(); err != nil {
						return err, err
					}
				}
				continue
			}
		}
		fallbackProgress = append(fallbackProgress, d)
	}
	if err := flushChunk(); err != nil {
		return err, err
	}

	if matchedLeases < len(leases) {
		leaseOnly := make([]LeaseHeartbeatUpdate, 0, len(leases)-matchedLeases)
		for i, l := range leases {
			if !usedLease[i] {
				leaseOnly = append(leaseOnly, l)
			}
		}
		leaseErr = p.RenewPlaybackLeases(ctx, leaseOnly)
	}
	if len(fallbackProgress) > 0 {
		progressErr = p.UpsertProgressBatch(ctx, fallbackProgress)
	}
	return progressErr, leaseErr
}

// UpsertProgressBatch persists coalesced playback position deltas in canonical
// (user_id ASC, item_id ASC) lock order across bounded UNNEST chunks to prevent
// PostgreSQL 40P01 deadlocks and oversized statements. Unknown item_ids are
// silently skipped via INNER JOIN catalog_items.
func (p *PGStore) UpsertProgressBatch(ctx context.Context, deltas []ProgressDelta) error {
	if p == nil || p.pool == nil || len(deltas) == 0 {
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
		ownerVersions := make([]int64, n)
		for i, d := range chunk {
			userIDs[i] = d.UserID
			itemIDs[i] = d.ItemID
			posMS[i] = max(d.PositionMS, 0)
			lastPlayed[i] = timestamptzFromUnixMilli(d.LastPlayedUnix)
			playbackIDs[i] = max(d.PlaybackID, 0)
			ownerVersions[i] = max(d.OwnerVersion, 0)
		}
		var err error
		for attempt := 0; attempt <= pgDeadlockMaxRetries; attempt++ {
			_, err = p.pool.Exec(ctx, pgUpsertProgressBatchSQL,
				userIDs, itemIDs, posMS, lastPlayed, playbackIDs, ownerVersions,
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
	eventMS := eventUnixMS(updatedAt)
	txPub := p.getTxPublisher()
	if txPub == nil {
		st, err := scanItemState(p.pool.QueryRow(ctx, pgSetFavoriteStateSQL, userID, itemID, favorite, nullableUTC(updatedAt)))
		if err != nil {
			return ItemState{}, err
		}
		st.EventUnixMS = eventMS
		return st, nil
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return ItemState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	st, err := scanItemState(tx.QueryRow(ctx, pgSetFavoriteStateSQL, userID, itemID, favorite, nullableUTC(updatedAt)))
	if err != nil {
		return ItemState{}, err
	}
	st.EventUnixMS = eventMS
	if _, err := txPub.PublishTx(ctx, tx, bus.TopicPlaystate, st); err != nil {
		return ItemState{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemState{}, err
	}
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
// (parent_id and series_id across every ordering scheme) for (userID, itemIDs)
// inside an existing PostgreSQL transaction, acquiring deterministic
// per-(user_id, container_id) advisory transaction locks first.
func RefreshUserContainerStateTx(ctx context.Context, tx pgx.Tx, userID int64, itemIDs []int64) error {
	if tx == nil || userID <= 0 || len(itemIDs) == 0 {
		return nil
	}
	return refreshContainerRollupsExec(ctx, tx, userID, itemIDs)
}

// RefreshUserContainerStateByContainerIDsTx recomputes and prunes user_container_state
// rollups directly for the specified containerIDs across every ordering scheme
// (including containers that now have zero remaining catalog_orderings children)
// inside an existing PostgreSQL transaction, acquiring deterministic sorted
// per-(user_id, container_id) advisory transaction locks first.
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

// RefreshContainerRollups recomputes and upserts all ancestor container rollups
// (parent_id and series_id across every ordering scheme) for (userID, itemIDs)
// inside a transaction protected by deterministic advisory locks.
func (p *PGStore) RefreshContainerRollups(ctx context.Context, userID int64, itemIDs []int64) error {
	if p == nil || p.pool == nil || userID <= 0 || len(itemIDs) == 0 {
		return nil
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := refreshContainerRollupsExec(ctx, tx, userID, itemIDs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// StartTelemetry launches the background micro-batcher for playback_events.
// Calling StartTelemetry when already running is a no-op.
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
			// StopTelemetry already acquired telemetryMu.Lock and cleared telemetryRunning.
			drainAndFlush(flushCtx)
			return
		case <-ctx.Done():
			p.telemetryMu.Lock()
			if p.telemetryCh == ch {
				p.telemetryRunning.Store(false)
			}
			p.telemetryMu.Unlock()

			// Prefer a StopTelemetry context if one was already sent; otherwise use a bounded shutdown flush context.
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
// playback_events. When the background telemetry batcher is running, events are
// enqueued non-blockingly (dropping cleanly if full so telemetry never stalls
// stop storms); otherwise it falls back to a direct single-row insert.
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

func (p *PGStore) SetWatchedState(ctx context.Context, userID, itemID int64, watched bool, updatedAt time.Time) (ItemState, error) {
	sqlStmt := pgSetWatchedFalseSQL
	eventKind := "unwatched"
	if watched {
		sqlStmt = pgSetWatchedTrueSQL
		eventKind = "watched"
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return ItemState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	st, err := scanItemState(tx.QueryRow(ctx, sqlStmt, userID, itemID, nullableUTC(updatedAt)))
	if err != nil {
		return ItemState{}, err
	}
	if err := refreshContainerRollupsExec(ctx, tx, userID, []int64{itemID}); err != nil {
		return ItemState{}, err
	}
	st.EventUnixMS = eventUnixMS(updatedAt)
	if txPub := p.getTxPublisher(); txPub != nil {
		if _, err := txPub.PublishTx(ctx, tx, bus.TopicPlaystate, st); err != nil {
			return ItemState{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemState{}, err
	}

	// Best-effort append-only event telemetry; never fail the committed state transition.
	_ = p.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:     userID,
		ItemID:     itemID,
		EventKind:  eventKind,
		PositionMS: st.PositionMS,
	})
	return st, nil
}

func (p *PGStore) RecordStoppedState(ctx context.Context, userID, itemID, positionMS, durationMS int64, updatedAt time.Time) (ItemState, error) {
	pos := max(positionMS, 0)
	completed := durationMS > 0 && pos*100 >= durationMS*90

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return ItemState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tsArg := nullableUTC(updatedAt)
	var st ItemState
	if completed {
		st, err = scanItemState(tx.QueryRow(ctx, pgRecordStoppedCompletedSQL, userID, itemID, tsArg))
	} else {
		st, err = scanItemState(tx.QueryRow(ctx, pgRecordStoppedProgressSQL, userID, itemID, pos, tsArg))
	}
	if err != nil {
		return ItemState{}, err
	}
	// Flip-only container rollups: ordinary mid-episode stop/pause (<90%) does not
	// change watched_count or NextUp last_watched_*, so skip advisory locks and
	// cross-scheme container recomputation on the hot stop path.
	if completed {
		if err := refreshContainerRollupsExec(ctx, tx, userID, []int64{itemID}); err != nil {
			return ItemState{}, err
		}
	}
	st.EventUnixMS = eventUnixMS(updatedAt)
	if txPub := p.getTxPublisher(); txPub != nil {
		if _, err := txPub.PublishTx(ctx, tx, bus.TopicPlaystate, st); err != nil {
			return ItemState{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemState{}, err
	}

	// Best-effort append-only event telemetry; never fail the committed stop transition.
	_ = p.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:     userID,
		ItemID:     itemID,
		EventKind:  "stop",
		PositionMS: pos,
		DurationMS: max(durationMS, 0),
	})
	return st, nil
}

func (p *PGStore) Get(ctx context.Context, userID, itemID int64) (ItemState, bool, error) {
	st, err := scanItemState(p.pool.QueryRow(ctx, `
		SELECT user_id, item_id, watched, position_ms, play_count, favorite, last_played_at,
		       resume_owner_playback_id, resume_owner_version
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

func checkAdmissionReceipt(row pgx.Row) error {
	var marker int
	err := row.Scan(&marker)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return ErrPlaybackTerminal
}

// AdmitPlaybackLease atomically reserves or renegotiates a per-user active
// playback lease in PostgreSQL, enforcing MaxActiveSessions across all cluster
// nodes, deduplicating CreateOpID/pre-minted ID retries, persisting
// LogicalDurationMS for window-accurate completion, and issuing a strictly
// monotonic per-(user_id, item_id) owner_version.
func (p *PGStore) AdmitPlaybackLease(ctx context.Context, req AdmitPlaybackRequest, expiresAt time.Time) (AdmitPlaybackResult, error) {
	if p == nil || p.pool == nil {
		return AdmitPlaybackResult{}, ErrAdmissionUnavailable
	}
	if req.UserID <= 0 || req.ItemID <= 0 {
		return AdmitPlaybackResult{}, ErrInvalidPlaybackID
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()
	expUTC := expiresAt.UTC()
	createOpID := strings.TrimSpace(req.CreateOpID)
	logicalDur := max(req.LogicalDurationMS, 0)

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return AdmitPlaybackResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	type pgLeaseRow struct {
		playbackID        int64
		userID            int64
		authSessionID     int64
		itemID            int64
		assetID           int64
		logicalDurationMS int64
		ownerVersion      int64
		intentRevision    int64
		planRevision      int64
		lastEventSeq      int64
		state             PlaybackState
		nodeID            string
		expiresAt         time.Time
	}

	scanLease := func(row pgx.Row) (pgLeaseRow, bool, error) {
		var l pgLeaseRow
		var st string
		err := row.Scan(
			&l.playbackID, &l.userID, &l.authSessionID, &l.itemID, &l.assetID,
			&l.logicalDurationMS, &l.ownerVersion, &l.intentRevision, &l.planRevision, &l.lastEventSeq,
			&st, &l.nodeID, &l.expiresAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return pgLeaseRow{}, false, nil
		}
		if err != nil {
			return pgLeaseRow{}, false, err
		}
		l.state = PlaybackState(st)
		return l, true, nil
	}

	updateExistingLease := func(existing pgLeaseRow, renegotiated, deduplicated bool) (AdmitPlaybackResult, error) {
		if existing.userID != req.UserID || existing.itemID != req.ItemID || !authSessionMatches(existing.authSessionID, req.AuthSessionID) {
			return AdmitPlaybackResult{}, ErrPlaybackMismatch
		}
		if deduplicated && req.AssetID > 0 && existing.assetID > 0 && req.AssetID != existing.assetID {
			return AdmitPlaybackResult{}, ErrPlaybackMismatch
		}
		if renegotiated && req.IntentRevision > 0 && existing.intentRevision > 0 && req.IntentRevision < existing.intentRevision {
			return AdmitPlaybackResult{}, ErrStaleIntentRevision
		}
		var authID, assetID, durMS, ownerVer, intentRev, planRev int64
		var stateStr string
		var newExp time.Time
		if err := tx.QueryRow(ctx, pgUpdateActiveLeaseSQL,
			existing.playbackID, req.AuthSessionID, req.AssetID, logicalDur,
			max(req.IntentRevision, 0), max(req.PlanRevision, 0), renegotiated,
			req.NodeID, expUTC,
		).Scan(&authID, &assetID, &durMS, &ownerVer, &intentRev, &planRev, &stateStr, &newExp); err != nil {
			return AdmitPlaybackResult{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return AdmitPlaybackResult{}, err
		}
		return AdmitPlaybackResult{
			PlaybackID:        existing.playbackID,
			AuthSessionID:     authID,
			UserID:            req.UserID,
			ItemID:            req.ItemID,
			AssetID:           assetID,
			LogicalDurationMS: durMS,
			State:             PlaybackState(stateStr),
			IntentRevision:    intentRev,
			PlanRevision:      planRev,
			OwnerVersion:      ownerVer,
			Deduplicated:      deduplicated,
			Renegotiated:      renegotiated,
			ExpiresAtUnix:     newExp.UTC().Unix(),
		}, nil
	}

	if req.Renegotiate && req.PlaybackID <= 0 {
		return AdmitPlaybackResult{}, ErrInvalidPlaybackID
	}

	// Pipeline independent statements, not the transaction boundary. Under
	// READ COMMITTED each statement after the advisory lock gets a fresh
	// snapshot, including a competing admission that committed while waiting.
	var batch pgx.Batch
	batch.Queue(pgLockUserAdmissionSQL, req.UserID)
	batch.Queue(pgPruneExpiredUserLeasesSQL, req.UserID, nowUTC)
	var byID, byOp pgLeaseRow
	var activeCount int
	if req.PlaybackID > 0 {
		batch.Queue(pgCheckTerminalReceiptExistsSQL, req.PlaybackID).QueryRow(checkAdmissionReceipt)
		batch.Queue(pgGetLeaseByPlaybackIDSQL, req.PlaybackID).QueryRow(func(row pgx.Row) error {
			var err error
			byID, _, err = scanLease(row)
			return err
		})
	}
	if !req.Renegotiate && createOpID != "" {
		batch.Queue(pgGetLeaseByCreateOpSQL, req.UserID, createOpID, nowUTC).QueryRow(func(row pgx.Row) error {
			var err error
			byOp, _, err = scanLease(row)
			return err
		})
	}
	if !req.Renegotiate && req.MaxActiveSessions > 0 {
		batch.Queue(pgCountUserActiveLeasesSQL, req.UserID, nowUTC).QueryRow(func(row pgx.Row) error {
			return row.Scan(&activeCount)
		})
	}
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return AdmitPlaybackResult{}, err
	}
	if byID.playbackID != 0 {
		return updateExistingLease(byID, req.Renegotiate, !req.Renegotiate)
	}
	if req.Renegotiate {
		return AdmitPlaybackResult{}, ErrPlaybackNotFound
	}
	if byOp.playbackID != 0 {
		return updateExistingLease(byOp, false, true)
	}
	if req.MaxActiveSessions > 0 && activeCount >= req.MaxActiveSessions {
		return AdmitPlaybackResult{}, ErrConcurrencyLimit
	}

	pid := req.PlaybackID
	if pid <= 0 {
		for range 4 {
			candidate, gErr := NewPlaybackID()
			if gErr != nil {
				return AdmitPlaybackResult{}, gErr
			}
			if err := checkAdmissionReceipt(tx.QueryRow(ctx, pgCheckTerminalReceiptExistsSQL, candidate)); err != nil {
				if errors.Is(err, ErrPlaybackTerminal) {
					continue
				}
				return AdmitPlaybackResult{}, err
			}
			_, exists, eErr := scanLease(tx.QueryRow(ctx, pgGetLeaseByPlaybackIDSQL, candidate))
			if eErr != nil {
				return AdmitPlaybackResult{}, eErr
			}
			if !exists {
				pid = candidate
				break
			}
		}
	}
	if pid <= 0 {
		return AdmitPlaybackResult{}, ErrInvalidPlaybackID
	}

	var ownerVer int64
	intentRev := max(req.IntentRevision, 0)
	planRev := max(req.PlanRevision, 1)
	if err := tx.QueryRow(ctx, pgInsertActiveLeaseSQL,
		req.UserID, req.ItemID, pid, req.AuthSessionID, req.AssetID,
		logicalDur, createOpID, intentRev, planRev,
		string(PlaybackStatePlanned), req.NodeID, expUTC,
	).Scan(&ownerVer); err != nil {
		return AdmitPlaybackResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AdmitPlaybackResult{}, err
	}

	return AdmitPlaybackResult{
		PlaybackID:        pid,
		AuthSessionID:     req.AuthSessionID,
		UserID:            req.UserID,
		ItemID:            req.ItemID,
		AssetID:           req.AssetID,
		LogicalDurationMS: logicalDur,
		State:             PlaybackStatePlanned,
		IntentRevision:    intentRev,
		PlanRevision:      planRev,
		OwnerVersion:      ownerVer,
		ExpiresAtUnix:     expUTC.Unix(),
	}, nil
}

// LookupActivePlaybackLease checks whether playbackID is a live non-expired
// lease in PostgreSQL (returning ErrPlaybackTerminal if already committed to
// playback_terminal_receipts, or (_, false, nil) if unknown/expired).
func (p *PGStore) LookupActivePlaybackLease(ctx context.Context, playbackID int64, now time.Time) (ActiveStream, bool, error) {
	if p == nil || p.pool == nil || playbackID <= 0 {
		return ActiveStream{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var marker int
	if err := p.pool.QueryRow(ctx, pgCheckTerminalReceiptExistsSQL, playbackID).Scan(&marker); err == nil {
		return ActiveStream{}, false, ErrPlaybackTerminal
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return ActiveStream{}, false, err
	}

	var (
		gotPID, gotUID, gotAuth, gotItem, gotAsset, gotDur, ownerVer, intentRev, planRev, lastSeq int64
		stateStr, nodeID                                                                          string
		expAt                                                                                     time.Time
	)
	if err := p.pool.QueryRow(ctx, pgGetLeaseByPlaybackIDSQL, playbackID).Scan(
		&gotPID, &gotUID, &gotAuth, &gotItem, &gotAsset,
		&gotDur, &ownerVer, &intentRev, &planRev, &lastSeq,
		&stateStr, &nodeID, &expAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ActiveStream{}, false, nil
		}
		return ActiveStream{}, false, err
	}
	if !expAt.After(now.UTC()) {
		return ActiveStream{}, false, nil
	}
	st := PlaybackState(stateStr)
	return ActiveStream{
		PlaybackID:        gotPID,
		SessionID:         gotAuth,
		UserID:            gotUID,
		ItemID:            gotItem,
		AssetID:           gotAsset,
		LogicalDurationMS: gotDur,
		State:             st,
		EventSeq:          lastSeq,
		IntentRevision:    intentRev,
		PlanRevision:      planRev,
		OwnerVersion:      ownerVer,
		Presented:         st != PlaybackStatePlanned,
		NodeID:            nodeID,
		UpdatedAt:         now.UTC().Unix(),
	}, true, nil
}

// ConfirmPlaybackPresented transitions a planned playback lease to presenting
// and advances its server-assigned resume owner_version monotonically.
func (p *PGStore) ConfirmPlaybackPresented(ctx context.Context, playbackID, authSessionID, userID, itemID int64, _ time.Time) (int64, error) {
	if p == nil || p.pool == nil {
		return 0, ErrAdmissionUnavailable
	}
	if playbackID <= 0 || userID <= 0 || itemID <= 0 {
		return 0, ErrInvalidPlaybackID
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The resume owner is not established until presentation. Keep the lock
	// and checks in separate statements so a waiter sees the previous owner.
	var batch pgx.Batch
	batch.Queue(pgLockUserAdmissionSQL, userID)
	batch.Queue(pgCheckTerminalReceiptExistsSQL, playbackID).QueryRow(checkAdmissionReceipt)
	var ownerVer int64
	var state string
	batch.Queue(`SELECT user_id, item_id, auth_session_id, owner_version, state
		FROM playback_active_leases WHERE playback_id=$1 FOR UPDATE`, playbackID).QueryRow(func(row pgx.Row) error {
		var uid, item, auth int64
		err := row.Scan(&uid, &item, &auth, &ownerVer, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPlaybackNotFound
		}
		if err != nil {
			return err
		}
		if uid != userID || item != itemID || !authSessionMatches(auth, authSessionID) {
			return ErrPlaybackMismatch
		}
		return nil
	})
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return 0, err
	}
	if PlaybackState(state) == PlaybackStatePlanned {
		if err := tx.QueryRow(ctx, pgConfirmLeasePresentedSQL, userID, itemID, playbackID).Scan(&ownerVer); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return ownerVer, nil
}

// RenewPlaybackLeases extends expires_at and syncs monotonic lease state/revisions
// for active playback instances in bulk UNNEST UPDATE chunks (invoked during Flush).
func (p *PGStore) RenewPlaybackLeases(ctx context.Context, updates []LeaseHeartbeatUpdate) error {
	if p == nil || p.pool == nil || len(updates) == 0 {
		return nil
	}
	for start := 0; start < len(updates); start += pgProgressFlushChunkSize {
		end := min(start+pgProgressFlushChunkSize, len(updates))
		chunk := updates[start:end]
		n := len(chunk)
		ids := make([]int64, n)
		states := make([]string, n)
		seqs := make([]int64, n)
		intents := make([]int64, n)
		plans := make([]int64, n)
		exps := make(pgtype.FlatArray[pgtype.Timestamptz], n)
		for i, u := range chunk {
			ids[i] = u.PlaybackID
			states[i] = string(u.State)
			seqs[i] = max(u.EventSeq, 0)
			intents[i] = max(u.IntentRevision, 0)
			plans[i] = max(u.PlanRevision, 0)
			exps[i] = timestamptzFromTime(u.ExpiresAt)
		}
		var err error
		for attempt := 0; attempt <= pgDeadlockMaxRetries; attempt++ {
			_, err = p.pool.Exec(ctx, pgRenewActiveLeasesSQL, ids, states, seqs, intents, plans, exps)
			if err == nil || !isPGDeadlock(err) || attempt == pgDeadlockMaxRetries || ctx.Err() != nil {
				break
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// ReleasePlaybackLease idempotently deletes an active playback lease without
// writing a terminal receipt or modifying user_item_state.
func (p *PGStore) ReleasePlaybackLease(ctx context.Context, playbackID int64) error {
	if p == nil || p.pool == nil || playbackID <= 0 {
		return nil
	}
	_, err := p.pool.Exec(ctx, pgReleaseActiveLeaseSQL, playbackID)
	return err
}

// CommitPlaybackStop atomically deduplicates terminal replays across PG nodes,
// prevents terminal_op_id collisions across different instances, validates the
// active lease and auth_session_id, rejects unknown IDs and stale stops,
// enforces the server-persisted logical duration, fences superseded owners,
// commits user_item_state (+ container rollups on completion), records
// playback_terminal_receipts, and emits TopicPlaystate inside the same PG tx.
func (p *PGStore) CommitPlaybackStop(ctx context.Context, req StopPlaybackRequest, wasPresented bool, ownerVersion int64) (StopPlaybackResult, error) {
	if p == nil || p.pool == nil {
		return StopPlaybackResult{}, ErrAdmissionUnavailable
	}
	if req.PlaybackID <= 0 || req.UserID <= 0 || req.ItemID <= 0 {
		return StopPlaybackResult{}, ErrInvalidPlaybackID
	}
	reason, err := NormalizeStopReason(string(req.Reason))
	if err != nil {
		return StopPlaybackResult{}, err
	}

	pos := max(req.PositionMS, 0)
	dur := max(req.LogicalDurationMS, 0)
	opID := strings.TrimSpace(req.TerminalOpID)
	tsArg := nullableUTC(req.Now)

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return StopPlaybackResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Pipeline separate READ COMMITTED statements, never a shared CTE
	// snapshot: a waiter must see the receipt committed by the lock holder.
	var checks pgx.Batch
	checks.Queue(pgLockPlaybackStopSQL, req.UserID, req.ItemID)
	var existing TerminalReceipt
	var replay bool
	checks.Queue(pgGetTerminalReceiptByIDSQL, req.PlaybackID).QueryRow(func(row pgx.Row) error {
		receipt, err := scanTerminalReceipt(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		existing, replay = receipt, true
		return nil
	})
	if opID != "" {
		checks.Queue(pgFindTerminalReceiptByOpSQL, req.UserID, opID).QueryRow(func(row pgx.Row) error {
			var id int64
			err := row.Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if !replay && id != req.PlaybackID {
				return ErrTerminalOpConflict
			}
			return nil
		})
	}
	if err := tx.SendBatch(ctx, &checks).Close(); err != nil {
		return StopPlaybackResult{}, err
	}
	if replay {
		if existing.UserID != req.UserID || existing.ItemID != req.ItemID || !authSessionMatches(existing.AuthSessionID, req.AuthSessionID) {
			return StopPlaybackResult{}, ErrPlaybackMismatch
		}
		if _, dErr := tx.Exec(ctx, pgReleaseActiveLeaseSQL, req.PlaybackID); dErr != nil {
			return StopPlaybackResult{}, dErr
		}
		if err := tx.Commit(ctx); err != nil {
			return StopPlaybackResult{}, err
		}
		return StopPlaybackResult{
			State:        existing.ResultState,
			Receipt:      existing,
			Deduplicated: true,
		}, nil
	}

	// Validate active lease exists (unknown IDs must never create a receipt or state),
	//    matches (UserID, ItemID, AuthSessionID), and reject stale revisions/event_seq.
	var (
		leaseUID, leaseItemID, leaseAuthID, leaseAssetID, leaseDur int64
		leaseOwnerVer, leaseIntentRev, leasePlanRev, leaseLastSeq  int64
		leaseState                                                 string
	)
	if leaseErr := tx.QueryRow(ctx, pgGetLeaseForStopSQL, req.PlaybackID).Scan(
		&leaseUID, &leaseItemID, &leaseAuthID, &leaseAssetID, &leaseDur,
		&leaseOwnerVer, &leaseIntentRev, &leasePlanRev, &leaseLastSeq, &leaseState,
	); leaseErr != nil {
		if errors.Is(leaseErr, pgx.ErrNoRows) {
			return StopPlaybackResult{}, ErrPlaybackNotFound
		}
		return StopPlaybackResult{}, leaseErr
	}
	if leaseUID != req.UserID || leaseItemID != req.ItemID || !authSessionMatches(leaseAuthID, req.AuthSessionID) {
		return StopPlaybackResult{}, ErrPlaybackMismatch
	}
	if (req.IntentRevision > 0 && leaseIntentRev > 0 && req.IntentRevision < leaseIntentRev) ||
		(req.PlanRevision > 0 && leasePlanRev > 0 && req.PlanRevision < leasePlanRev) ||
		(req.EventSeq > 0 && leaseLastSeq > 0 && req.EventSeq <= leaseLastSeq) {
		return StopPlaybackResult{}, ErrStaleStop
	}

	ownerVersion = leaseOwnerVer
	if leaseDur > 0 {
		dur = leaseDur
	}
	if req.Presented == nil && PlaybackState(leaseState) == PlaybackStatePlanned && pos == 0 {
		wasPresented = false
	}
	if req.AuthSessionID == 0 {
		req.AuthSessionID = leaseAuthID
	}
	if req.AssetID == 0 {
		req.AssetID = leaseAssetID
	}

	// Delete only the validated lease. Acquire the item row after the
	// lease, in the same order as a fenced progress flush.
	var transition pgx.Batch
	transition.Queue(pgReleaseActiveLeaseSQL, req.PlaybackID)
	var curState ItemState
	var curExists bool
	transition.Queue(pgSelectUserItemStateForUpdateSQL, req.UserID, req.ItemID).QueryRow(func(row pgx.Row) error {
		st, err := scanItemState(row)
		if errors.Is(err, pgx.ErrNoRows) {
			curState = ItemState{UserID: req.UserID, ItemID: req.ItemID}
			return nil
		}
		if err != nil {
			return err
		}
		curState, curExists = st, true
		return nil
	})
	if err := tx.SendBatch(ctx, &transition).Close(); err != nil {
		return StopPlaybackResult{}, err
	}

	superseded := ownerVersion > 0 && curExists && curState.ResumeOwnerVersion > ownerVersion
	completed := wasPresented && !superseded && ShouldAutoComplete(reason, pos, dur)
	stateMutated := false

	resultState := curState
	if wasPresented && !superseded {
		stateMutated = true
		effectiveOwner := max(ownerVersion, curState.ResumeOwnerVersion)
		newerOwnerTakeover := ownerVersion > 0 && curState.ResumeOwnerPlaybackID != 0 && ownerVersion > curState.ResumeOwnerVersion

		if completed {
			resultState, err = scanItemState(tx.QueryRow(ctx, pgRecordPlaybackStoppedCompletedSQL,
				req.UserID, req.ItemID, tsArg, req.PlaybackID, effectiveOwner, newerOwnerTakeover,
			))
		} else {
			resultState, err = scanItemState(tx.QueryRow(ctx, pgRecordPlaybackStoppedProgressSQL,
				req.UserID, req.ItemID, pos, tsArg, req.PlaybackID, effectiveOwner, newerOwnerTakeover,
			))
		}
		if err != nil {
			return StopPlaybackResult{}, err
		}
		if completed {
			if err := refreshContainerRollupsExec(ctx, tx, req.UserID, []int64{req.ItemID}); err != nil {
				return StopPlaybackResult{}, err
			}
		}
	}

	var resultLP *time.Time
	if resultState.LastPlayedUnix > 0 {
		t := time.UnixMilli(resultState.LastPlayedUnix).UTC()
		resultLP = &t
	}

	var committedAt time.Time
	if err := tx.QueryRow(ctx, pgInsertTerminalReceiptSQL,
		req.PlaybackID, req.UserID, req.ItemID, req.AuthSessionID, req.AssetID,
		opID, max(req.EventSeq, 0), max(req.IntentRevision, 0), max(req.PlanRevision, 0),
		string(reason), pos, dur,
		completed, stateMutated,
		resultState.Watched, resultState.PositionMS, resultState.PlayCount, resultState.Favorite, resultLP,
		tsArg,
	).Scan(&committedAt); err != nil {
		return StopPlaybackResult{}, err
	}

	committedMS := committedAt.UTC().UnixMilli()
	resultState.EventUnixMS = committedMS
	resultState.TerminalPlaybackID = req.PlaybackID

	if stateMutated {
		if txPub := p.getTxPublisher(); txPub != nil {
			if _, err := txPub.PublishTx(ctx, tx, bus.TopicPlaystate, resultState); err != nil {
				return StopPlaybackResult{}, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return StopPlaybackResult{}, err
	}

	if stateMutated {
		_ = p.RecordPlaybackEvent(ctx, PlaybackEvent{
			UserID:       req.UserID,
			ItemID:       req.ItemID,
			AssetID:      req.AssetID,
			SessionID:    req.AuthSessionID,
			PlaybackID:   req.PlaybackID,
			EventKind:    "stop",
			StopReason:   string(reason),
			PositionMS:   pos,
			DurationMS:   dur,
			ClientName:   req.ClientName,
			DeviceID:     req.DeviceID,
			DeliveryTier: req.DeliveryTier,
		})
	}

	receipt := TerminalReceipt{
		PlaybackID:         req.PlaybackID,
		UserID:             req.UserID,
		ItemID:             req.ItemID,
		AuthSessionID:      req.AuthSessionID,
		AssetID:            req.AssetID,
		TerminalOpID:       opID,
		EventSeq:           max(req.EventSeq, 0),
		IntentRevision:     max(req.IntentRevision, 0),
		PlanRevision:       max(req.PlanRevision, 0),
		Reason:             reason,
		ReportedPositionMS: pos,
		LogicalDurationMS:  dur,
		Completed:          completed,
		StateMutated:       stateMutated,
		ResultState:        resultState,
		CommittedAtUnixMS:  committedMS,
	}
	return StopPlaybackResult{
		State:        resultState,
		Receipt:      receipt,
		Deduplicated: false,
	}, nil
}

// GetTerminalReceipt fetches the persisted terminal receipt for playbackID, if any.
func (p *PGStore) GetTerminalReceipt(ctx context.Context, playbackID int64) (TerminalReceipt, bool, error) {
	if p == nil || p.pool == nil || playbackID <= 0 {
		return TerminalReceipt{}, false, nil
	}
	r, err := scanTerminalReceipt(p.pool.QueryRow(ctx, pgGetTerminalReceiptByIDSQL, playbackID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return TerminalReceipt{}, false, nil
		}
		return TerminalReceipt{}, false, err
	}
	return r, true, nil
}
