package library

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/notificationjournal"
)

const (
	timeUpdateMaxBatchSize     = 64
	timeUpdateEarlyFlushCount  = 24
	timeUpdateCoalescedLinger  = 4 * time.Millisecond
	timeUpdateFlushedLinger    = 5 * time.Millisecond
	timeUpdateBusyWindow       = 40 * time.Millisecond
	timeUpdateExpiryFloorGuard = 25 * time.Minute
)

func playbackResumeBucketGo(pos, duration int64) int {
	if duration < 1_200_000_000 || pos <= 0 {
		return 0
	}
	hi := (duration/100)*90 + ((duration%100)*90+99)/100
	if pos >= hi {
		return 2
	}
	lo := (duration/100)*2 + ((duration%100)*2+99)/100
	if pos >= lo {
		return 1
	}
	return 0
}

// predictTimeUpdateFlush estimates whether a TimeUpdate will flush user_item_data.
// PostgreSQL remains authoritative for should_flush and synchronous_commit; this
// hint only separates async coalesced heartbeats from fsync-bound flushes.
func predictTimeUpdateFlush(lastFlushedPos, duration int64, rawPos *int64) bool {
	if rawPos == nil || lastFlushedPos < 0 || duration < 0 {
		return true
	}
	nextPos := *rawPos
	if nextPos > duration {
		nextPos = duration
	}
	delta := nextPos - lastFlushedPos
	if delta < 0 {
		delta = -delta
	}
	if delta >= 150_000_000 {
		return true
	}
	return playbackResumeBucketGo(lastFlushedPos, duration) != playbackResumeBucketGo(nextPos, duration)
}

func buildTokenTimeUpdateEpochHitNoExpirySQL() string {
	return `WITH candidate AS (
	SELECT
		p.id AS play_id,
		p.item_id AS item_id,
		$7::text AS auth_user_id,
		$8::text AS auth_session_id,
		$9::text AS auth_device_id,
		$10::bigint AS duration,
		COALESCE($4::bigint, p.position_ticks) AS raw_pos,
		ud.item_id AS ud_item_id,
		ud.playback_position_ticks AS ud_playback_position_ticks,
		ud.play_count AS ud_play_count,
		ud.is_favorite AS ud_is_favorite,
		ud.played AS ud_played,
		ud.last_played_at AS ud_last_played_at,
		ud.rating AS ud_rating,
		ud.likes AS ud_likes,
		ud.hide_from_resume AS ud_hide_from_resume,
		ud.remembered_audio_stream_index AS ud_rem_audio,
		ud.remembered_subtitle_stream_index AS ud_rem_sub,
		ud.remembered_media_source_id AS ud_rem_source,
		ud.remembered_media_stamp AS ud_rem_stamp
	FROM play_sessions p
	JOIN LATERAL (
		SELECT ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
			ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume,
			ud.remembered_audio_stream_index, ud.remembered_subtitle_stream_index,
			ud.remembered_media_source_id, ud.remembered_media_stamp
		FROM user_item_data ud
		WHERE ud.user_id = $7::text
			AND ud.item_id = $2
			AND ud.playback_position_ticks >= 0
		LIMIT 1
	) ud ON true
	WHERE ` + runtimeAuthEpochExprSQL + ` = $6::bigint
		AND ` + runtimeCatalogEpochExprSQL + ` = $11::bigint
		AND p.id = $1
		AND p.user_id = $7::text
		AND p.auth_session_id = $8::text
		AND p.device_id = $9::text
		AND p.application_client_id IS NULL
		AND p.state = 'Playing'
		AND p.counted
		AND NOT p.is_dynamic
		AND p.position_ticks >= 0
		AND p.expires_at >= clock_timestamp() + interval '25 minutes'
		AND p.item_id = $2
		AND p.media_source_id = $3
		AND ($12::jsonb IS NULL OR p.player_state @> $12::jsonb)
), eligible AS (
	SELECT
		play_id,
		item_id,
		auth_user_id,
		auth_session_id,
		auth_device_id,
		duration,
		LEAST(raw_pos, duration) AS next_pos,
		NOT (
			abs(LEAST(raw_pos, duration) - ud_playback_position_ticks) < 150000000
			AND ` + playbackResumeBucketSQL("ud_playback_position_ticks", "duration") + ` = ` + playbackResumeBucketSQL("LEAST(raw_pos, duration)", "duration") + `
		) AS should_flush,
		ud_item_id,
		ud_playback_position_ticks,
		ud_play_count,
		ud_is_favorite,
		ud_played,
		ud_last_played_at,
		ud_rating,
		ud_likes,
		ud_hide_from_resume
	FROM candidate
	WHERE duration >= 0
		AND raw_pos >= 0
		AND (
			(abs(LEAST(raw_pos, duration) - ud_playback_position_ticks) < 150000000
				AND ` + playbackResumeBucketSQL("ud_playback_position_ticks", "duration") + ` = ` + playbackResumeBucketSQL("LEAST(raw_pos, duration)", "duration") + `)
			OR (
				($13::integer IS NULL OR (ud_rem_audio = $13::integer AND ud_rem_source = $3 AND $15::text <> '' AND ud_rem_stamp = $15::text))
				AND ($14::integer IS NULL OR (ud_rem_sub = $14::integer AND ud_rem_source = $3 AND $15::text <> '' AND ud_rem_stamp = $15::text))
			)
		)
), lock_ud AS MATERIALIZED (
	SELECT ud.item_id
	FROM eligible e
	JOIN LATERAL (
		SELECT ud.item_id
		FROM user_item_data ud
		WHERE e.should_flush
			AND ud.user_id = $7::text
			AND ud.item_id = $2
			AND ($13::integer IS NULL OR (ud.remembered_audio_stream_index = $13::integer AND ud.remembered_media_source_id = $3 AND $15::text <> '' AND ud.remembered_media_stamp = $15::text))
			AND ($14::integer IS NULL OR (ud.remembered_subtitle_stream_index = $14::integer AND ud.remembered_media_source_id = $3 AND $15::text <> '' AND ud.remembered_media_stamp = $15::text))
		FOR UPDATE
	) ud ON true
), upd_play AS MATERIALIZED (
	UPDATE play_sessions p
	SET position_ticks = e.next_pos,
		duration_ticks = e.duration,
		playback_revision = p.playback_revision + 1,
		updated_at = clock_timestamp()
	FROM eligible e
	LEFT JOIN lock_ud lu ON true
	WHERE p.id = $1
		AND (NOT e.should_flush OR lu.item_id IS NOT NULL)
		AND p.user_id = $7::text
		AND p.auth_session_id = $8::text
		AND p.device_id = $9::text
		AND p.application_client_id IS NULL
		AND p.state = 'Playing'
		AND p.counted
		AND NOT p.is_dynamic
		AND p.expires_at >= clock_timestamp() + interval '25 minutes'
		AND ($12::jsonb IS NULL OR p.player_state @> $12::jsonb)
	RETURNING
		p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at, p.started_at, p.stopped_at,
		p.player_state, p.counted, p.expires_at > clock_timestamp() AS live, p.application_client_id, p.client_correlated,
		p.is_dynamic, p.playback_revision,
		e.should_flush, e.next_pos,
		e.ud_item_id, e.ud_playback_position_ticks, e.ud_play_count, e.ud_is_favorite, e.ud_played,
		e.ud_last_played_at, e.ud_rating, e.ud_likes, e.ud_hide_from_resume
), upd_ud AS MATERIALIZED (
	UPDATE user_item_data ud
	SET playback_position_ticks = up.next_pos,
		updated_at = clock_timestamp()
	FROM upd_play up
	WHERE up.should_flush
		AND ud.user_id = $7::text
		AND ud.item_id = $2
	RETURNING ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
		ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume
), rec_notif AS MATERIALIZED (
	SELECT true AS recorded
	FROM upd_ud u
	JOIN upd_play up ON true
	CROSS JOIN LATERAL goby_record_notification_source(
		$5::text,
		'UserDataInvalidated',
		up.user_id,
		jsonb_build_array(jsonb_build_object('Kind', 'Item', 'ID', u.item_id)),
		false,
		false
	) AS _notif
	WHERE EXISTS (SELECT 1 FROM notification_transport nt WHERE nt.id = 1 AND nt.enabled)
), async_commit AS MATERIALIZED (
	SELECT set_config('synchronous_commit', 'off', true) AS mode
	FROM upd_play up
	WHERE NOT up.should_flush
)
SELECT
	up.id, up.user_id, up.auth_session_id, up.device_id, up.item_id, up.media_source_id, up.state,
	up.position_ticks, up.duration_ticks, up.created_at, up.updated_at, up.expires_at, up.started_at, up.stopped_at,
	up.player_state, up.counted, up.live, up.application_client_id, up.client_correlated,
	up.is_dynamic, up.playback_revision,
	NOT up.should_flush AS coalesced,
	COALESCE(u.item_id, up.ud_item_id),
	COALESCE(u.playback_position_ticks, up.ud_playback_position_ticks),
	COALESCE(u.play_count, up.ud_play_count),
	COALESCE(u.is_favorite, up.ud_is_favorite),
	COALESCE(u.played, up.ud_played),
	COALESCE(u.last_played_at, up.ud_last_played_at),
	COALESCE(u.rating, up.ud_rating),
	COALESCE(u.likes, up.ud_likes),
	COALESCE(u.hide_from_resume, up.ud_hide_from_resume),
	COALESCE(n.recorded, true),
	COALESCE(ac.mode, 'on')
FROM upd_play up
LEFT JOIN upd_ud u ON true
LEFT JOIN rec_notif n ON true
LEFT JOIN async_commit ac ON true`
}

func buildTokenTimeUpdateEpochHitBatchSQL(omitExpiry bool) string {
	expiryFilter := "p.expires_at > clock_timestamp()"
	expiryAssign := `expires_at = CASE WHEN p.expires_at < clock_timestamp() + interval '25 minutes'
			THEN clock_timestamp() + interval '30 minutes' ELSE p.expires_at END,
		`
	if omitExpiry {
		expiryFilter = "p.expires_at >= clock_timestamp() + interval '25 minutes'"
		expiryAssign = ""
	}
	return `WITH ep AS MATERIALIZED (
	SELECT
		` + runtimeAuthEpochExprSQL + ` AS cur_auth,
		` + runtimeCatalogEpochExprSQL + ` AS cur_cat
), reqs AS MATERIALIZED (
	SELECT *
	FROM unnest(
		$1::integer[],
		$2::text[],
		$3::text[],
		$4::text[],
		$5::bigint[],
		$6::text[],
		$7::bigint[],
		$8::text[],
		$9::text[],
		$10::text[],
		$11::bigint[],
		$12::bigint[],
		$13::jsonb[],
		$14::integer[],
		$15::integer[],
		$16::text[]
	) AS r(req_idx, play_id, item_id, source_id, pos_ticks, notif_id, auth_epoch, user_id, auth_session_id, device_id, duration, catalog_epoch, patch, audio_idx, sub_idx, media_stamp)
), candidate AS (
	SELECT
		r.req_idx,
		p.id AS play_id,
		p.item_id AS item_id,
		r.source_id AS source_id,
		r.user_id AS auth_user_id,
		r.auth_session_id AS auth_session_id,
		r.device_id AS auth_device_id,
		r.duration AS duration,
		r.notif_id AS notif_id,
		r.patch AS patch,
		r.audio_idx AS audio_idx,
		r.sub_idx AS sub_idx,
		r.media_stamp AS media_stamp,
		COALESCE(r.pos_ticks, p.position_ticks) AS raw_pos,
		ud.item_id AS ud_item_id,
		ud.playback_position_ticks AS ud_playback_position_ticks,
		ud.play_count AS ud_play_count,
		ud.is_favorite AS ud_is_favorite,
		ud.played AS ud_played,
		ud.last_played_at AS ud_last_played_at,
		ud.rating AS ud_rating,
		ud.likes AS ud_likes,
		ud.hide_from_resume AS ud_hide_from_resume,
		ud.remembered_audio_stream_index AS ud_rem_audio,
		ud.remembered_subtitle_stream_index AS ud_rem_sub,
		ud.remembered_media_source_id AS ud_rem_source,
		ud.remembered_media_stamp AS ud_rem_stamp
	FROM reqs r
	CROSS JOIN ep
	JOIN play_sessions p ON p.id = r.play_id
	JOIN LATERAL (
		SELECT ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
			ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume,
			ud.remembered_audio_stream_index, ud.remembered_subtitle_stream_index,
			ud.remembered_media_source_id, ud.remembered_media_stamp
		FROM user_item_data ud
		WHERE ud.user_id = r.user_id
			AND ud.item_id = r.item_id
			AND ud.playback_position_ticks >= 0
		LIMIT 1
	) ud ON true
	WHERE ep.cur_auth = r.auth_epoch
		AND ep.cur_cat = r.catalog_epoch
		AND p.user_id = r.user_id
		AND p.auth_session_id = r.auth_session_id
		AND p.device_id = r.device_id
		AND p.application_client_id IS NULL
		AND p.state = 'Playing'
		AND p.counted
		AND NOT p.is_dynamic
		AND p.position_ticks >= 0
		AND ` + expiryFilter + `
		AND p.item_id = r.item_id
		AND p.media_source_id = r.source_id
		AND (r.patch IS NULL OR p.player_state @> r.patch)
), eligible AS MATERIALIZED (
	SELECT
		req_idx,
		play_id,
		item_id,
		source_id,
		auth_user_id,
		auth_session_id,
		auth_device_id,
		duration,
		notif_id,
		patch,
		audio_idx,
		sub_idx,
		media_stamp,
		LEAST(raw_pos, duration) AS next_pos,
		NOT (
			abs(LEAST(raw_pos, duration) - ud_playback_position_ticks) < 150000000
			AND ` + playbackResumeBucketSQL("ud_playback_position_ticks", "duration") + ` = ` + playbackResumeBucketSQL("LEAST(raw_pos, duration)", "duration") + `
		) AS should_flush,
		ud_item_id,
		ud_playback_position_ticks,
		ud_play_count,
		ud_is_favorite,
		ud_played,
		ud_last_played_at,
		ud_rating,
		ud_likes,
		ud_hide_from_resume
	FROM candidate
	WHERE duration >= 0
		AND raw_pos >= 0
		AND (
			(abs(LEAST(raw_pos, duration) - ud_playback_position_ticks) < 150000000
				AND ` + playbackResumeBucketSQL("ud_playback_position_ticks", "duration") + ` = ` + playbackResumeBucketSQL("LEAST(raw_pos, duration)", "duration") + `)
			OR (
				(audio_idx IS NULL OR (ud_rem_audio = audio_idx AND ud_rem_source = source_id AND media_stamp <> '' AND ud_rem_stamp = media_stamp))
				AND (sub_idx IS NULL OR (ud_rem_sub = sub_idx AND ud_rem_source = source_id AND media_stamp <> '' AND ud_rem_stamp = media_stamp))
			)
		)
), lock_ud AS MATERIALIZED (
	SELECT ud.user_id, ud.item_id
	FROM (
		SELECT auth_user_id, item_id, source_id, audio_idx, sub_idx, media_stamp
		FROM eligible
		WHERE should_flush
		ORDER BY auth_user_id, item_id
	) e
	JOIN LATERAL (
		SELECT ud.user_id, ud.item_id
		FROM user_item_data ud
		WHERE ud.user_id = e.auth_user_id
			AND ud.item_id = e.item_id
			AND (e.audio_idx IS NULL OR (ud.remembered_audio_stream_index = e.audio_idx AND ud.remembered_media_source_id = e.source_id AND e.media_stamp <> '' AND ud.remembered_media_stamp = e.media_stamp))
			AND (e.sub_idx IS NULL OR (ud.remembered_subtitle_stream_index = e.sub_idx AND ud.remembered_media_source_id = e.source_id AND e.media_stamp <> '' AND ud.remembered_media_stamp = e.media_stamp))
		FOR UPDATE
	) ud ON true
), upd_play AS MATERIALIZED (
	UPDATE play_sessions p
	SET position_ticks = e.next_pos,
		duration_ticks = e.duration,
		playback_revision = p.playback_revision + 1,
		` + expiryAssign + `updated_at = clock_timestamp()
	FROM (
		SELECT e.*
		FROM eligible e
		LEFT JOIN lock_ud lu ON lu.user_id = e.auth_user_id AND lu.item_id = e.item_id
		WHERE NOT e.should_flush OR lu.item_id IS NOT NULL
		ORDER BY e.play_id
	) e
	WHERE p.id = e.play_id
		AND p.user_id = e.auth_user_id
		AND p.auth_session_id = e.auth_session_id
		AND p.device_id = e.auth_device_id
		AND p.application_client_id IS NULL
		AND p.state = 'Playing'
		AND p.counted
		AND NOT p.is_dynamic
		AND ` + expiryFilter + `
		AND (e.patch IS NULL OR p.player_state @> e.patch)
	RETURNING
		e.req_idx,
		e.notif_id,
		p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at, p.started_at, p.stopped_at,
		p.player_state, p.counted, p.expires_at > clock_timestamp() AS live, p.application_client_id, p.client_correlated,
		p.is_dynamic, p.playback_revision,
		e.should_flush, e.next_pos,
		e.ud_item_id, e.ud_playback_position_ticks, e.ud_play_count, e.ud_is_favorite, e.ud_played,
		e.ud_last_played_at, e.ud_rating, e.ud_likes, e.ud_hide_from_resume
), upd_ud AS MATERIALIZED (
	UPDATE user_item_data ud
	SET playback_position_ticks = up.next_pos,
		updated_at = clock_timestamp()
	FROM upd_play up
	WHERE up.should_flush
		AND ud.user_id = up.user_id
		AND ud.item_id = up.item_id
	RETURNING ud.user_id, ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
		ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume
), rec_notif AS MATERIALIZED (
	SELECT up.req_idx, true AS recorded
	FROM upd_ud u
	JOIN upd_play up ON up.user_id = u.user_id AND up.item_id = u.item_id
	CROSS JOIN LATERAL goby_record_notification_source(
		up.notif_id,
		'UserDataInvalidated',
		up.user_id,
		jsonb_build_array(jsonb_build_object('Kind', 'Item', 'ID', u.item_id)),
		false,
		false
	) AS _notif
	WHERE EXISTS (SELECT 1 FROM notification_transport nt WHERE nt.id = 1 AND nt.enabled)
), async_commit AS MATERIALIZED (
	SELECT set_config('synchronous_commit', 'off', true) AS mode
	WHERE EXISTS (SELECT 1 FROM upd_play)
		AND NOT EXISTS (SELECT 1 FROM upd_play WHERE should_flush)
)
SELECT
	up.req_idx,
	up.id, up.user_id, up.auth_session_id, up.device_id, up.item_id, up.media_source_id, up.state,
	up.position_ticks, up.duration_ticks, up.created_at, up.updated_at, up.expires_at, up.started_at, up.stopped_at,
	up.player_state, up.counted, up.live, up.application_client_id, up.client_correlated,
	up.is_dynamic, up.playback_revision,
	NOT up.should_flush AS coalesced,
	COALESCE(u.item_id, up.ud_item_id),
	COALESCE(u.playback_position_ticks, up.ud_playback_position_ticks),
	COALESCE(u.play_count, up.ud_play_count),
	COALESCE(u.is_favorite, up.ud_is_favorite),
	COALESCE(u.played, up.ud_played),
	COALESCE(u.last_played_at, up.ud_last_played_at),
	COALESCE(u.rating, up.ud_rating),
	COALESCE(u.likes, up.ud_likes),
	COALESCE(u.hide_from_resume, up.ud_hide_from_resume),
	COALESCE(n.recorded, true),
	COALESCE((SELECT mode FROM async_commit LIMIT 1), 'on')
FROM upd_play up
LEFT JOIN upd_ud u ON u.user_id = up.user_id AND u.item_id = up.item_id
LEFT JOIN rec_notif n ON n.req_idx = up.req_idx`
}

var (
	tokenTimeUpdateEpochHitNoExpiryNoPatchSQL = buildTokenTimeUpdateEpochHitNoExpirySQL()
	tokenTimeUpdateEpochHitBatchNoExpirySQL   = buildTokenTimeUpdateEpochHitBatchSQL(true)
	tokenTimeUpdateEpochHitBatchSQL           = buildTokenTimeUpdateEpochHitBatchSQL(false)
)

type timeUpdateBatchItem struct {
	ctx           context.Context
	playSessionID string
	itemID        string
	sourceID      string
	positionTicks *int64
	notifID       string
	entry         *timeUpdateHotEntry
	omitExpiry    bool
	patch         *string
	audioIdx      *int
	subIdx        *int
	resultCh      chan timeUpdateBatchResult
}

type timeUpdateBatchResult struct {
	session PlaySession
	data    UserData
	err     error
}

// timeUpdateBatcher group-commits concurrent epoch-verified TimeUpdate
// heartbeats into one bulk UNNEST PostgreSQL statement so WAL fsyncs and
// round-trips amortize across concurrent scrubbing users without relaxing
// linearizability or durability. Idle / single-user calls run with 0 ms linger.
type timeUpdateBatcher struct {
	mu             sync.Mutex
	inFlight       bool
	lastSubmitNano int64
	pending        []*timeUpdateBatchItem
	earlyWake      chan struct{}
}

func (b *timeUpdateBatcher) submit(ctx context.Context, pool *pgxpool.Pool, item *timeUpdateBatchItem, linger time.Duration) (PlaySession, UserData, error) {
	item.resultCh = make(chan timeUpdateBatchResult, 1)
	nowNano := time.Now().UnixNano()

	b.mu.Lock()
	if b.inFlight {
		b.pending = append(b.pending, item)
		if len(b.pending) >= timeUpdateEarlyFlushCount && b.earlyWake != nil {
			select {
			case b.earlyWake <- struct{}{}:
			default:
			}
		}
		b.mu.Unlock()
		select {
		case res := <-item.resultCh:
			return res.session, res.data, res.err
		case <-ctx.Done():
			return PlaySession{}, UserData{}, ctx.Err()
		}
	}

	busy := linger > 0 && b.lastSubmitNano != 0 && nowNano-b.lastSubmitNano < int64(timeUpdateBusyWindow)
	b.lastSubmitNano = nowNano
	b.inFlight = true
	b.pending = append(b.pending, item)
	var wakeCh chan struct{}
	if busy {
		wakeCh = make(chan struct{}, 1)
		b.earlyWake = wakeCh
	}
	b.mu.Unlock()

	if busy {
		timer := time.NewTimer(linger)
		select {
		case <-wakeCh:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
	}

	batch, omitExpiry := b.popBatchLocked(true)
	if len(batch) > 0 {
		b.execBatch(pool, batch, omitExpiry)
	}

	b.mu.Lock()
	if len(b.pending) > 0 {
		go b.drainPending(pool, linger)
	} else {
		b.inFlight = false
		b.earlyWake = nil
	}
	b.mu.Unlock()

	select {
	case res := <-item.resultCh:
		return res.session, res.data, res.err
	case <-ctx.Done():
		return PlaySession{}, UserData{}, ctx.Err()
	}
}

func (b *timeUpdateBatcher) drainPending(pool *pgxpool.Pool, linger time.Duration) {
	for {
		b.mu.Lock()
		if len(b.pending) == 0 {
			b.inFlight = false
			b.earlyWake = nil
			b.mu.Unlock()
			return
		}
		// Only linger when the queue has a single waiting item; once >=2 items
		// have already accumulated while the previous batch ran, dispatch immediately.
		needLinger := linger > 0 && len(b.pending) == 1
		var wakeCh chan struct{}
		if needLinger {
			wakeCh = make(chan struct{}, 1)
			b.earlyWake = wakeCh
		} else {
			b.earlyWake = nil
		}
		b.mu.Unlock()

		if needLinger {
			timer := time.NewTimer(linger)
			select {
			case <-wakeCh:
				timer.Stop()
			case <-timer.C:
			}
		}

		batch, omitExpiry := b.popBatchLocked(true)
		if len(batch) == 0 {
			b.mu.Lock()
			if len(b.pending) == 0 {
				b.inFlight = false
				b.earlyWake = nil
				b.mu.Unlock()
				return
			}
			b.mu.Unlock()
			continue
		}
		b.execBatch(pool, batch, omitExpiry)
	}
}

// popBatchLocked extracts up to timeUpdateMaxBatchSize live, non-conflicting
// requests (distinct playSessionID and distinct userID+itemID) from b.pending.
// Conflicting requests stay in b.pending for the next sequential batch so
// per-session playback_revision ordering and user_item_data locking stay exact.
func (b *timeUpdateBatcher) popBatchLocked(acquireLock bool) ([]*timeUpdateBatchItem, bool) {
	if acquireLock {
		b.mu.Lock()
		defer b.mu.Unlock()
	}
	b.earlyWake = nil
	b.lastSubmitNano = time.Now().UnixNano()
	if len(b.pending) == 0 {
		return nil, false
	}

	batch := make([]*timeUpdateBatchItem, 0, min(len(b.pending), timeUpdateMaxBatchSize))
	remaining := b.pending[:0]
	type userItemKey struct{ userID, itemID string }
	var seenPlay map[string]struct{}
	var seenUserItem map[userItemKey]struct{}
	if len(b.pending) > 1 {
		seenPlay = make(map[string]struct{}, min(len(b.pending), timeUpdateMaxBatchSize))
		seenUserItem = make(map[userItemKey]struct{}, min(len(b.pending), timeUpdateMaxBatchSize))
	}
	allOmitExpiry := true
	for _, req := range b.pending {
		if req.ctx.Err() != nil {
			req.resultCh <- timeUpdateBatchResult{err: req.ctx.Err()}
			continue
		}
		if len(batch) >= timeUpdateMaxBatchSize {
			remaining = append(remaining, req)
			continue
		}
		if seenPlay != nil {
			ui := userItemKey{userID: req.entry.userID, itemID: req.itemID}
			if _, dupPlay := seenPlay[req.playSessionID]; dupPlay {
				remaining = append(remaining, req)
				continue
			}
			if _, dupUI := seenUserItem[ui]; dupUI {
				remaining = append(remaining, req)
				continue
			}
			seenPlay[req.playSessionID] = struct{}{}
			seenUserItem[ui] = struct{}{}
		}
		if !req.omitExpiry {
			allOmitExpiry = false
		}
		batch = append(batch, req)
	}
	// Clear trailing references for GC.
	for i := len(remaining); i < len(b.pending); i++ {
		b.pending[i] = nil
	}
	b.pending = remaining
	return batch, allOmitExpiry
}

func (b *timeUpdateBatcher) execBatch(pool *pgxpool.Pool, batch []*timeUpdateBatchItem, omitExpiry bool) {
	if len(batch) == 1 {
		req := batch[0]
		session, data, err := execSingleTimeUpdateEpochHit(req.ctx, pool, req, omitExpiry)
		req.resultCh <- timeUpdateBatchResult{session: session, data: data, err: err}
		return
	}

	n := len(batch)
	reqIdx := make([]int32, n)
	playIDs := make([]string, n)
	itemIDs := make([]string, n)
	sourceIDs := make([]string, n)
	posTicks := make([]*int64, n)
	notifIDs := make([]string, n)
	authEpochs := make([]int64, n)
	userIDs := make([]string, n)
	authSessIDs := make([]string, n)
	deviceIDs := make([]string, n)
	durations := make([]int64, n)
	catEpochs := make([]int64, n)
	patches := make([]*string, n)
	audioIdxs := make([]*int, n)
	subIdxs := make([]*int, n)
	mediaStamps := make([]string, n)
	for i, req := range batch {
		reqIdx[i] = int32(i)
		playIDs[i] = req.playSessionID
		itemIDs[i] = req.itemID
		sourceIDs[i] = req.sourceID
		posTicks[i] = req.positionTicks
		notifIDs[i] = req.notifID
		authEpochs[i] = req.entry.authEpoch
		userIDs[i] = req.entry.userID
		authSessIDs[i] = req.entry.authSessionID
		deviceIDs[i] = req.entry.deviceID
		durations[i] = req.entry.durationTicks
		catEpochs[i] = req.entry.catalogEpoch
		patches[i] = req.patch
		audioIdxs[i] = req.audioIdx
		subIdxs[i] = req.subIdx
		mediaStamps[i] = req.entry.mediaStamp
	}

	querySQL := tokenTimeUpdateEpochHitBatchSQL
	if omitExpiry {
		querySQL = tokenTimeUpdateEpochHitBatchNoExpirySQL
	}

	execCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var rows pgx.Rows
	var err error
	if usePoolCachedStatement(pool) {
		rows, err = pool.Query(execCtx, querySQL, pgx.QueryExecModeCacheStatement,
			reqIdx, playIDs, itemIDs, sourceIDs, posTicks, notifIDs,
			authEpochs, userIDs, authSessIDs, deviceIDs, durations, catEpochs,
			patches, audioIdxs, subIdxs, mediaStamps)
	} else {
		rows, err = pool.Query(execCtx, querySQL,
			reqIdx, playIDs, itemIDs, sourceIDs, posTicks, notifIDs,
			authEpochs, userIDs, authSessIDs, deviceIDs, durations, catEpochs,
			patches, audioIdxs, subIdxs, mediaStamps)
	}
	if err != nil {
		// On any batch-level PG error (e.g. notification capacity on one item),
		// fall back per item so each caller receives its exact individual outcome.
		for _, req := range batch {
			session, data, singleErr := execSingleTimeUpdateEpochHit(req.ctx, pool, req, req.omitExpiry)
			req.resultCh <- timeUpdateBatchResult{session: session, data: data, err: singleErr}
		}
		return
	}

	delivered := make([]bool, n)
	var scanErr error
	for rows.Next() {
		var idx int32
		var session PlaySession
		var rawPlayerState []byte
		var userID, applicationClientID *string
		var coalesced, notifRecorded bool
		var commitMode string
		var data UserData
		if err := rows.Scan(
			&idx,
			&session.ID, &userID, &session.AuthSessionID, &session.DeviceID,
			&session.ItemID, &session.MediaSourceID, &session.State,
			&session.PositionTicks, &session.DurationTicks, &session.CreatedAt,
			&session.UpdatedAt, &session.ExpiresAt, &session.StartedAt, &session.StoppedAt,
			&rawPlayerState, &session.counted, &session.live, &applicationClientID,
			&session.clientCorrelated, &session.IsDynamic, &session.PlaybackRevision,
			&coalesced,
			&data.ItemID, &data.PlaybackPositionTicks, &data.PlayCount, &data.IsFavorite,
			&data.Played, &data.LastPlayedDate, &data.Rating, &data.Likes, &data.HideFromResume,
			&notifRecorded, &commitMode,
		); err != nil {
			scanErr = err
			break
		}
		if int(idx) < 0 || int(idx) >= n {
			continue
		}
		session, data, parseErr := finalizeTimeUpdateEpochHitRow(session, data, rawPlayerState, userID, applicationClientID, coalesced)
		delivered[idx] = true
		batch[idx].resultCh <- timeUpdateBatchResult{session: session, data: data, err: parseErr}
	}
	if err := rows.Err(); err != nil && scanErr == nil {
		scanErr = err
	}
	rows.Close()

	if scanErr != nil {
		for i, req := range batch {
			if delivered[i] {
				continue
			}
			session, data, singleErr := execSingleTimeUpdateEpochHit(req.ctx, pool, req, req.omitExpiry)
			req.resultCh <- timeUpdateBatchResult{session: session, data: data, err: singleErr}
		}
		return
	}

	for i, req := range batch {
		if !delivered[i] {
			req.resultCh <- timeUpdateBatchResult{err: pgx.ErrNoRows}
		}
	}
}

func execSingleTimeUpdateEpochHit(ctx context.Context, pool *pgxpool.Pool, req *timeUpdateBatchItem, omitExpiry bool) (PlaySession, UserData, error) {
	hitSQL := tokenTimeUpdateEpochHitNoPatchSQL
	if omitExpiry {
		hitSQL = tokenTimeUpdateEpochHitNoExpiryNoPatchSQL
	}
	var session PlaySession
	var rawPlayerState []byte
	var userID, applicationClientID *string
	var coalesced, notifRecorded bool
	var commitMode string
	var data UserData
	err := poolQueryRowCached(ctx, pool, hitSQL,
		req.playSessionID, req.itemID, req.sourceID, req.positionTicks, req.notifID,
		req.entry.authEpoch, req.entry.userID, req.entry.authSessionID, req.entry.deviceID,
		req.entry.durationTicks, req.entry.catalogEpoch,
		req.patch, req.audioIdx, req.subIdx, req.entry.mediaStamp,
	).Scan(
		&session.ID, &userID, &session.AuthSessionID, &session.DeviceID,
		&session.ItemID, &session.MediaSourceID, &session.State,
		&session.PositionTicks, &session.DurationTicks, &session.CreatedAt,
		&session.UpdatedAt, &session.ExpiresAt, &session.StartedAt, &session.StoppedAt,
		&rawPlayerState, &session.counted, &session.live, &applicationClientID,
		&session.clientCorrelated, &session.IsDynamic, &session.PlaybackRevision,
		&coalesced,
		&data.ItemID, &data.PlaybackPositionTicks, &data.PlayCount, &data.IsFavorite,
		&data.Played, &data.LastPlayedDate, &data.Rating, &data.Likes, &data.HideFromResume,
		&notifRecorded, &commitMode,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "P0001" &&
			(pgErr.Message == "notification_source_capacity" || pgErr.Message == "notification_source_scope_required") {
			return PlaySession{}, UserData{}, notificationjournal.ErrCapacity
		}
		return PlaySession{}, UserData{}, err
	}
	return finalizeTimeUpdateEpochHitRow(session, data, rawPlayerState, userID, applicationClientID, coalesced)
}

func finalizeTimeUpdateEpochHitRow(session PlaySession, data UserData, rawPlayerState []byte, userID, applicationClientID *string, coalesced bool) (PlaySession, UserData, error) {
	if session.PlaybackRevision < 0 {
		return PlaySession{}, UserData{}, fmt.Errorf("%w: playback revision is invalid", ErrUnavailable)
	}
	session.ApplicationKey = userID == nil
	if userID != nil {
		session.UserID = *userID
	}
	if session.ApplicationKey != (applicationClientID != nil) {
		return PlaySession{}, UserData{}, fmt.Errorf("%w: playback credential and client scopes are inconsistent", ErrUnavailable)
	}
	if applicationClientID != nil {
		session.ApplicationClientID = *applicationClientID
	}
	var err error
	session.PlayerState, err = decodePlayerState(rawPlayerState)
	if err != nil {
		return PlaySession{}, UserData{}, err
	}
	if data.LastPlayedDate != nil {
		utc := data.LastPlayedDate.UTC()
		data.LastPlayedDate = &utc
	}
	session.CoalescedUserData = coalesced
	return session, data, nil
}
