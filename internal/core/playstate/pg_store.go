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
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	defaultTelemetryQueueSize     = 4096
	defaultTelemetryFlushInterval = 500 * time.Millisecond
	defaultTelemetryBatchSize     = 256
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

	pgUpsertProgressBatchSQL = `
		INSERT INTO user_item_state (user_id, item_id, position_ms, last_played_at, position_updated_at, updated_at)
		SELECT u.user_id, u.item_id, u.pos, u.lp, u.lp, now()
		FROM unnest($1::bigint[], $2::bigint[], $3::bigint[], $4::timestamptz[])
		     AS u(user_id, item_id, pos, lp)
		JOIN catalog_items ci ON ci.id = u.item_id
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			position_ms = EXCLUDED.position_ms,
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		WHERE COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
		   OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) < EXCLUDED.position_updated_at`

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
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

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
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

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
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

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
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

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
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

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
			position_ms, duration_ms, client_name, device_id, delivery_tier
		)
		VALUES ($1, $2, NULLIF($3::bigint, 0), NULLIF($4::bigint, 0), $5, $6, $7, $8, $9, $10)`

	pgInsertPlaybackEventBatchSQL = `
		INSERT INTO playback_events (
			user_id, item_id, asset_id, session_id, event_kind,
			position_ms, duration_ms, client_name, device_id, delivery_tier
		)
		SELECT
			u.user_id, u.item_id, NULLIF(u.asset_id, 0), NULLIF(u.session_id, 0), u.event_kind,
			u.position_ms, u.duration_ms, u.client_name, u.device_id, u.delivery_tier
		FROM unnest(
			$1::bigint[], $2::bigint[], $3::bigint[], $4::bigint[], $5::text[],
			$6::bigint[], $7::bigint[], $8::text[], $9::text[], $10::text[]
		) AS u(
			user_id, item_id, asset_id, session_id, event_kind,
			position_ms, duration_ms, client_name, device_id, delivery_tier
		)`
)

// PGStore persists playstate batches using bulk UNNEST into user_item_state.
type PGStore struct {
	pool *pgxpool.Pool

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
	return &PGStore{pool: pool}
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
	if err := row.Scan(&st.UserID, &st.ItemID, &st.Watched, &st.PositionMS, &st.PlayCount, &st.Favorite, &lp); err != nil {
		return ItemState{}, err
	}
	if lp != nil {
		st.LastPlayedUnix = lp.UTC().UnixMilli()
	}
	return st, nil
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

// UpsertProgressBatch persists coalesced playback position heartbeats via bulk UNNEST
// without ever modifying watched, favorite, or play_count columns. Deleted or merged
// UpsertProgressBatch persists coalesced playback position deltas in canonical
// (user_id ASC, item_id ASC) lock order across 500-row UNNEST chunks to prevent
// PostgreSQL 40P01 deadlocks and oversized statements. Unknown item_ids are
// silently skipped via INNER JOIN catalog_items.
func (p *PGStore) UpsertProgressBatch(ctx context.Context, deltas []ProgressDelta) error {
	if len(deltas) == 0 {
		return nil
	}
	ordered := slices.Clone(deltas)
	slices.SortFunc(ordered, func(a, b ProgressDelta) int {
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

	const chunkSize = 500
	for start := 0; start < len(ordered); start += chunkSize {
		end := min(start+chunkSize, len(ordered))
		chunk := ordered[start:end]
		userIDs := make([]int64, len(chunk))
		itemIDs := make([]int64, len(chunk))
		posMS := make([]int64, len(chunk))
		lastPlayed := make([]*time.Time, len(chunk))
		for i, d := range chunk {
			userIDs[i] = d.UserID
			itemIDs[i] = d.ItemID
			posMS[i] = max(d.PositionMS, 0)
			if d.LastPlayedUnix > 0 {
				ts := time.UnixMilli(d.LastPlayedUnix).UTC()
				lastPlayed[i] = &ts
			}
		}
		if _, err := p.pool.Exec(ctx, pgUpsertProgressBatchSQL,
			userIDs, itemIDs, posMS, lastPlayed,
		); err != nil {
			return err
		}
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
	if p.pool == nil {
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
	}
	_, err := p.pool.Exec(ctx, pgInsertPlaybackEventBatchSQL,
		userIDs, itemIDs, assetIDs, sessionIDs, eventKinds,
		posMS, durMS, clientNames, deviceIDs, deliveryTiers,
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
	if p.pool == nil && p.telemetryFlushFn == nil {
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
	_, err := p.pool.Exec(ctx, pgInsertPlaybackEventSQL,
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
		SELECT user_id, item_id, watched, position_ms, play_count, favorite, last_played_at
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
