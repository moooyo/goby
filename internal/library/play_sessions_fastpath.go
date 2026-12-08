package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/activity"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/notificationjournal"
)

const timeUpdateHotCacheLimit = 4096

type timeUpdateHotKey struct {
	tokenDigest   [32]byte
	localPeer     bool
	playSessionID string
	itemID        string
	sourceID      string
}

type timeUpdateHotEntry struct {
	authEpoch         int64
	catalogEpoch      int64
	userID            string
	authSessionID     string
	deviceID          string
	userPolicy        []byte
	durationTicks     int64
	mediaStamp        string
	sessionExpiresAt  time.Time
	playExpiresAtNano atomic.Int64
	lastFlushedPos    atomic.Int64
	lastTouchedNano   atomic.Int64
	lastPlayerState   atomic.Pointer[string]
}

type timeUpdateHotCache struct {
	cache boundedCache[timeUpdateHotKey, *timeUpdateHotEntry]
}

func (c *timeUpdateHotCache) get(key timeUpdateHotKey) (*timeUpdateHotEntry, bool) {
	return c.cache.get(key)
}

func (c *timeUpdateHotCache) put(key timeUpdateHotKey, entry *timeUpdateHotEntry) {
	c.cache.put(timeUpdateHotCacheLimit, key, entry)
}

func (c *timeUpdateHotCache) delete(key timeUpdateHotKey) {
	c.cache.delete(key)
}

func (c *timeUpdateHotCache) clear() {
	c.cache.clear()
}

var defaultManagedPolicyJSONBLiteral = func() string {
	raw, err := json.Marshal(identity.DefaultManagedPolicy())
	if err != nil {
		panic(err)
	}
	return policySQLString(string(raw)) + "::jsonb"
}()

func playbackResumeBucketSQL(posExpr, durationExpr string) string {
	return fmt.Sprintf(`CASE
		WHEN %s < 1200000000 OR %s <= 0 THEN 0
		WHEN %s >= (%s / 100) * 90 + ((%s %% 100) * 90 + 99) / 100 THEN 2
		WHEN %s >= (%s / 100) * 2 + ((%s %% 100) * 2 + 99) / 100 THEN 1
		ELSE 0
	END`, durationExpr, posExpr, posExpr, durationExpr, durationExpr, posExpr, durationExpr, durationExpr)
}

func streamIndexMatchesSQL(column, key, param string) string {
	return fmt.Sprintf(`(%s::integer IS NULL OR (CASE
		WHEN %s ? '%s' AND jsonb_typeof(%s->'%s') = 'number'
			AND (%s->>'%s') ~ '^-?[0-9]+$' AND length(%s->>'%s') <= 10
		THEN (%s->>'%s')::integer
		ELSE NULL
	END) = %s::integer)`, param, column, key, column, key, column, key, column, key, column, key, param)
}

var coalescedTimeUpdateFastPathSQL = `WITH ` + catalogAuxFlagsCTESQL + `, candidate AS (
	SELECT
		p.id AS play_id,
		i.id AS item_id,
		CASE
			WHEN NOT (i.media ? 'DurationTicks') THEN 0::bigint
			WHEN jsonb_typeof(i.media->'DurationTicks') = 'number'
				AND (i.media->>'DurationTicks') ~ '^[0-9]+$'
				AND length(i.media->>'DurationTicks') <= 18
			THEN (i.media->>'DurationTicks')::bigint
			ELSE -1::bigint
		END AS duration,
		COALESCE($7::bigint, p.position_ticks) AS raw_pos,
		ud.item_id AS ud_item_id,
		ud.playback_position_ticks AS ud_playback_position_ticks,
		ud.play_count AS ud_play_count,
		ud.is_favorite AS ud_is_favorite,
		ud.played AS ud_played,
		ud.last_played_at AS ud_last_played_at,
		ud.rating AS ud_rating,
		ud.likes AS ud_likes,
		ud.hide_from_resume AS ud_hide_from_resume
	FROM play_sessions p
	CROSS JOIN cat_flags cf
	JOIN users u ON u.id = $1
	JOIN sessions auth ON auth.id = $2
	JOIN items i ON i.id = p.item_id
	JOIN user_item_data ud ON ud.user_id = $1 AND ud.item_id = i.id
	WHERE p.id = $4
		AND p.user_id = $1
		AND p.auth_session_id = $2
		AND p.device_id = $3
		AND p.application_client_id IS NULL
		AND p.state = 'Playing'
		AND p.counted
		AND NOT p.is_dynamic
		AND p.position_ticks >= 0
		AND p.expires_at > clock_timestamp()
		AND ($5 = '' OR p.item_id = $5)
		AND p.media_source_id = 'mediasource_' || i.id
		AND ($6 = '' OR p.media_source_id = $6 OR (p.client_correlated AND i.type = 'Audio' AND $6 = i.id))
		AND NOT u.is_disabled
		AND auth.user_id = $1
		AND auth.device_id = $3
		AND auth.kind IN ('emby', 'admin')
		AND auth.revoked_at IS NULL
		AND auth.expires_at > clock_timestamp()
		AND (auth.kind <> 'admin' OR u.is_administrator)
		AND ` + defaultUnrestrictedPlaybackPolicySQL("$8") + `
		AND NOT i.is_folder
		AND i.media IS NOT NULL
		AND jsonb_typeof(i.media) = 'object'
		AND i.type IN ('Movie', 'Series', 'Season', 'Episode', 'Video', 'Audio', 'MusicVideo', 'MusicAlbum', 'MusicArtist', 'Playlist', 'BoxSet')
		AND i.library_id <> ` + policySQLString(collectionLibraryID) + `
		AND ` + ordinaryItemWithFlagsSQL("i", "cf") + `
		AND ud.playback_position_ticks >= 0
		AND ` + streamIndexMatchesSQL("p.player_state", "AudioStreamIndex", "$9") + `
		AND ` + streamIndexMatchesSQL("p.player_state", "SubtitleStreamIndex", "$10") + `
), eligible AS (
	SELECT
		play_id,
		item_id,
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
			OR ($9::integer IS NULL AND $10::integer IS NULL)
		)
), lock_ud AS MATERIALIZED (
	SELECT ud.item_id
	FROM eligible e
	JOIN user_item_data ud ON ud.user_id = $1 AND ud.item_id = e.item_id
	WHERE e.should_flush
	FOR UPDATE OF ud
), upd_play AS MATERIALIZED (
	UPDATE play_sessions p
	SET position_ticks = e.next_pos,
		duration_ticks = e.duration,
		playback_revision = p.playback_revision + 1,
		expires_at = CASE WHEN p.expires_at < clock_timestamp() + interval '25 minutes'
			THEN clock_timestamp() + interval '30 minutes' ELSE p.expires_at END,
		player_state = CASE WHEN $11::boolean THEN p.player_state || $12::jsonb ELSE p.player_state END,
		updated_at = clock_timestamp()
	FROM eligible e
	LEFT JOIN lock_ud lu ON true
	WHERE p.id = e.play_id
		AND (NOT e.should_flush OR lu.item_id IS NOT NULL)
		AND p.user_id = $1
		AND p.auth_session_id = $2
		AND p.device_id = $3
		AND p.application_client_id IS NULL
		AND p.state = 'Playing'
		AND p.counted
		AND NOT p.is_dynamic
		AND p.expires_at > clock_timestamp()
		AND ` + streamIndexMatchesSQL("p.player_state", "AudioStreamIndex", "$9") + `
		AND ` + streamIndexMatchesSQL("p.player_state", "SubtitleStreamIndex", "$10") + `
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
		AND ud.user_id = $1
		AND ud.item_id = up.item_id
	RETURNING ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
		ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume
), rec_notif AS MATERIALIZED (
	SELECT true AS recorded
	FROM upd_ud u
	CROSS JOIN LATERAL goby_record_notification_source(
		$13::text,
		'UserDataInvalidated',
		$1::text,
		jsonb_build_array(jsonb_build_object('Kind', 'Item', 'ID', u.item_id)),
		false,
		false
	) AS _notif
	WHERE EXISTS (SELECT 1 FROM notification_transport nt WHERE nt.id = 1 AND nt.enabled)
), async_commit AS MATERIALIZED (
	SELECT set_config('synchronous_commit', 'off', true) AS mode
	FROM upd_play up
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

// buildTokenTimeUpdateEpochHitSQL updates play_sessions (and conditionally
// user_item_data) in a single tiny 2-table statement guarded atomically by the
// lock-free auth/catalog invalidation sequences. Zero scans of sessions, users,
// items, or reserved-path tables occur on cache hit; any epoch bump returns 0
// rows so the caller immediately evicts the stale entry and runs the full query.
func buildTokenTimeUpdateEpochHitSQL(hasPatch bool) string {
	patchAssign := ""
	patchCheck := ""
	udRemCols := ""
	udRemSelect := ""
	remEligibility := ""
	lockUDRemCheck := ""
	if hasPatch {
		patchAssign = "player_state = p.player_state || $12::jsonb,\n\t\t"
	} else {
		patchCheck = "\n\t\tAND ($12::jsonb IS NULL OR p.player_state @> $12::jsonb)"
		udRemCols = `, ud.remembered_audio_stream_index, ud.remembered_subtitle_stream_index,
				ud.remembered_media_source_id, ud.remembered_media_stamp`
		udRemSelect = `,
		ud.remembered_audio_stream_index AS ud_rem_audio,
		ud.remembered_subtitle_stream_index AS ud_rem_sub,
		ud.remembered_media_source_id AS ud_rem_source,
		ud.remembered_media_stamp AS ud_rem_stamp`
		remEligibility = `
		AND (
			(abs(LEAST(raw_pos, duration) - ud_playback_position_ticks) < 150000000
				AND ` + playbackResumeBucketSQL("ud_playback_position_ticks", "duration") + ` = ` + playbackResumeBucketSQL("LEAST(raw_pos, duration)", "duration") + `)
			OR (
				($13::integer IS NULL OR (ud_rem_audio = $13::integer AND ud_rem_source = $3 AND $15::text <> '' AND ud_rem_stamp = $15::text))
				AND ($14::integer IS NULL OR (ud_rem_sub = $14::integer AND ud_rem_source = $3 AND $15::text <> '' AND ud_rem_stamp = $15::text))
			)
		)`
		lockUDRemCheck = `
			AND ($13::integer IS NULL OR (ud.remembered_audio_stream_index = $13::integer AND ud.remembered_media_source_id = $3 AND $15::text <> '' AND ud.remembered_media_stamp = $15::text))
			AND ($14::integer IS NULL OR (ud.remembered_subtitle_stream_index = $14::integer AND ud.remembered_media_source_id = $3 AND $15::text <> '' AND ud.remembered_media_stamp = $15::text))`
	}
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
		ud.hide_from_resume AS ud_hide_from_resume` + udRemSelect + `
	FROM play_sessions p
	JOIN LATERAL (
		SELECT ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
			ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume` + udRemCols + `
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
		AND p.expires_at > clock_timestamp()
		AND p.item_id = $2
		AND p.media_source_id = $3` + patchCheck + `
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
		AND raw_pos >= 0` + remEligibility + `
), lock_ud AS MATERIALIZED (
	SELECT ud.item_id
	FROM eligible e
	JOIN LATERAL (
		SELECT ud.item_id
		FROM user_item_data ud
		WHERE e.should_flush
			AND ud.user_id = $7::text
			AND ud.item_id = $2` + lockUDRemCheck + `
		FOR UPDATE
	) ud ON true
), upd_play AS MATERIALIZED (
	UPDATE play_sessions p
	SET position_ticks = e.next_pos,
		duration_ticks = e.duration,
		playback_revision = p.playback_revision + 1,
		expires_at = CASE WHEN p.expires_at < clock_timestamp() + interval '25 minutes'
			THEN clock_timestamp() + interval '30 minutes' ELSE p.expires_at END,
		` + patchAssign + `updated_at = clock_timestamp()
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
		AND p.expires_at > clock_timestamp()` + patchCheck + `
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

var (
	tokenTimeUpdateEpochHitNoPatchSQL = buildTokenTimeUpdateEpochHitSQL(false)
	tokenTimeUpdateEpochHitPatchSQL   = buildTokenTimeUpdateEpochHitSQL(true)
)

func buildTokenTimeUpdateFastPathSQL(localPeer, hasPatch bool) string {
	localAuthCheck := "AND NOT auth.local_auth"
	localPolicy := "false"
	if localPeer {
		localAuthCheck = ""
		localPolicy = "true"
	}
	patchAssign := ""
	authTrackCheck := ""
	udRemCols := ""
	candMediaStamp := "''::text AS current_media_stamp"
	udRemSelect := ""
	eligRemCheck := ""
	lockUDRemCheck := ""
	updTrackCheck := ""
	if hasPatch {
		patchAssign = "player_state = p.player_state || $7::jsonb,\n\t\t"
		authTrackCheck = `
		AND ($8::integer IS NULL OR p.player_state @> jsonb_build_object('AudioStreamIndex', $8::integer))
		AND ($9::integer IS NULL OR p.player_state @> jsonb_build_object('SubtitleStreamIndex', $9::integer))`
		udRemCols = `, ud.remembered_audio_stream_index, ud.remembered_subtitle_stream_index,
			ud.remembered_media_source_id, ud.remembered_media_stamp`
		candMediaStamp = `CASE WHEN $8::integer IS NULL AND $9::integer IS NULL THEN ''
			WHEN ud.remembered_media_source_id = $4 AND ud.remembered_media_stamp <> '' THEN ` + playbackSelectionStampSQL + `
			ELSE '' END AS current_media_stamp`
		udRemSelect = `,
		ud.remembered_audio_stream_index AS ud_rem_audio,
		ud.remembered_subtitle_stream_index AS ud_rem_sub,
		ud.remembered_media_source_id AS ud_rem_source,
		ud.remembered_media_stamp AS ud_rem_stamp`
		eligRemCheck = `
		AND (
			(abs(LEAST(raw_pos, duration) - ud_playback_position_ticks) < 150000000
				AND ` + playbackResumeBucketSQL("ud_playback_position_ticks", "duration") + ` = ` + playbackResumeBucketSQL("LEAST(raw_pos, duration)", "duration") + `)
			OR (
				($8::integer IS NULL OR (ud_rem_audio = $8::integer AND ud_rem_source = $4 AND current_media_stamp <> '' AND ud_rem_stamp = current_media_stamp))
				AND ($9::integer IS NULL OR (ud_rem_sub = $9::integer AND ud_rem_source = $4 AND current_media_stamp <> '' AND ud_rem_stamp = current_media_stamp))
			)
		)`
		lockUDRemCheck = `
		AND ($8::integer IS NULL OR (ud.remembered_audio_stream_index = $8::integer AND ud.remembered_media_source_id = $4 AND e.current_media_stamp <> '' AND ud.remembered_media_stamp = e.current_media_stamp))
		AND ($9::integer IS NULL OR (ud.remembered_subtitle_stream_index = $9::integer AND ud.remembered_media_source_id = $4 AND e.current_media_stamp <> '' AND ud.remembered_media_stamp = e.current_media_stamp))`
		updTrackCheck = `
		AND ($8::integer IS NULL OR p.player_state @> jsonb_build_object('AudioStreamIndex', $8::integer))
		AND ($9::integer IS NULL OR p.player_state @> jsonb_build_object('SubtitleStreamIndex', $9::integer))`
	}
	return `WITH ` + catalogAuxFlagsCTESQL + `, pre_ep AS MATERIALIZED (
	SELECT
		` + runtimeAuthEpochExprSQL + ` AS pre_auth,
		` + runtimeCatalogEpochExprSQL + ` AS pre_cat,
		(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot())) AS clean_snap
), auth_play AS MATERIALIZED (
	SELECT
		auth.id AS auth_session_id,
		auth.user_id AS auth_user_id,
		auth.device_id AS auth_device_id,
		auth.kind AS kind,
		auth.expires_at AS auth_expires_at,
		auth.last_seen_at AS auth_last_seen_at,
		(auth.last_seen_at IS NULL OR auth.last_seen_at <= clock_timestamp() - interval '15 seconds') AS touch_due,
		p.id AS play_id,
		p.item_id AS item_id,
		p.position_ticks AS play_position_ticks
	FROM sessions auth
	JOIN play_sessions p ON p.id = $2
		AND p.user_id = auth.user_id
		AND p.auth_session_id = auth.id
		AND p.device_id = auth.device_id
	WHERE auth.token_hash = $1
		AND auth.kind = 'emby'
		AND auth.revoked_at IS NULL
		AND auth.expires_at > clock_timestamp()
		` + localAuthCheck + `
		AND p.application_client_id IS NULL
		AND p.state = 'Playing'
		AND p.counted
		AND NOT p.is_dynamic
		AND p.position_ticks >= 0
		AND p.expires_at > clock_timestamp()
		AND p.item_id = $3
		AND p.media_source_id = $4` + authTrackCheck + `
	LIMIT 1
), candidate AS (
	SELECT
		auth.play_id,
		i.id AS item_id,
		auth.auth_user_id,
		auth.auth_session_id,
		auth.auth_device_id,
		auth.touch_due,
		u.policy AS user_policy,
		auth.auth_expires_at,
		auth.auth_last_seen_at,
		CASE
			WHEN NOT (i.media ? 'DurationTicks') THEN 0::bigint
			WHEN jsonb_typeof(i.media->'DurationTicks') = 'number'
				AND (i.media->>'DurationTicks') ~ '^[0-9]+$'
				AND length(i.media->>'DurationTicks') <= 18
			THEN (i.media->>'DurationTicks')::bigint
			ELSE -1::bigint
		END AS duration,
		COALESCE($5::bigint, auth.play_position_ticks) AS raw_pos,
		` + candMediaStamp + `,
		ud.item_id AS ud_item_id,
		ud.playback_position_ticks AS ud_playback_position_ticks,
		ud.play_count AS ud_play_count,
		ud.is_favorite AS ud_is_favorite,
		ud.played AS ud_played,
		ud.last_played_at AS ud_last_played_at,
		ud.rating AS ud_rating,
		ud.likes AS ud_likes,
		ud.hide_from_resume AS ud_hide_from_resume` + udRemSelect + `
	FROM auth_play auth
	CROSS JOIN cat_flags cf
	JOIN LATERAL (
		SELECT u.id, u.is_administrator, u.is_disabled, u.policy
		FROM users u
		WHERE u.id = auth.auth_user_id AND NOT u.is_disabled
		LIMIT 1
	) u ON true
	JOIN LATERAL (
		SELECT i.*
		FROM items i
		WHERE i.id = auth.item_id
			AND NOT i.is_folder
			AND i.media IS NOT NULL
			AND jsonb_typeof(i.media) = 'object'
			AND i.type IN ('Movie', 'Series', 'Season', 'Episode', 'Video', 'Audio', 'MusicVideo', 'MusicAlbum', 'MusicArtist', 'Playlist', 'BoxSet')
			AND i.library_id <> ` + policySQLString(collectionLibraryID) + `
			AND ` + ordinaryItemWithFlagsSQL("i", "cf") + `
		LIMIT 1
	) i ON true
	JOIN LATERAL (
		SELECT ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
			ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume` + udRemCols + `
		FROM user_item_data ud
		WHERE ud.user_id = auth.auth_user_id
			AND ud.item_id = i.id
			AND ud.playback_position_ticks >= 0
		LIMIT 1
	) ud ON true
	WHERE ` + defaultUnrestrictedPlaybackPolicySQL(localPolicy) + `
		AND $4 = 'mediasource_' || i.id
), eligible AS (
	SELECT
		play_id,
		item_id,
		auth_user_id,
		auth_session_id,
		auth_device_id,
		touch_due,
		user_policy,
		auth_expires_at,
		auth_last_seen_at,
		duration,
		current_media_stamp,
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
		AND raw_pos >= 0` + eligRemCheck + `
), lock_ud AS MATERIALIZED (
	SELECT ud.item_id
	FROM eligible e
	JOIN user_item_data ud ON ud.user_id = e.auth_user_id AND ud.item_id = e.item_id
	WHERE e.should_flush` + lockUDRemCheck + `
	FOR UPDATE OF ud
), upd_play AS MATERIALIZED (
	UPDATE play_sessions p
	SET position_ticks = e.next_pos,
		duration_ticks = e.duration,
		playback_revision = p.playback_revision + 1,
		expires_at = CASE WHEN p.expires_at < clock_timestamp() + interval '25 minutes'
			THEN clock_timestamp() + interval '30 minutes' ELSE p.expires_at END,
		` + patchAssign + `updated_at = clock_timestamp()
	FROM eligible e
	LEFT JOIN lock_ud lu ON true
	WHERE p.id = e.play_id
		AND (NOT e.should_flush OR lu.item_id IS NOT NULL)
		AND p.user_id = e.auth_user_id
		AND p.auth_session_id = e.auth_session_id
		AND p.device_id = e.auth_device_id
		AND p.application_client_id IS NULL
		AND p.state = 'Playing'
		AND p.counted
		AND NOT p.is_dynamic
		AND p.expires_at > clock_timestamp()` + updTrackCheck + `
	RETURNING
		p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at, p.started_at, p.stopped_at,
		p.player_state, p.counted, p.expires_at > clock_timestamp() AS live, p.application_client_id, p.client_correlated,
		p.is_dynamic, p.playback_revision,
		e.user_policy, e.should_flush, e.touch_due, e.auth_expires_at, e.auth_last_seen_at, e.next_pos, e.current_media_stamp,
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
	RETURNING ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
		ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume
), rec_notif AS MATERIALIZED (
	SELECT true AS recorded
	FROM upd_ud u
	JOIN upd_play up ON true
	CROSS JOIN LATERAL goby_record_notification_source(
		$6::text,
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
)
SELECT
	up.id, up.user_id, up.auth_session_id, up.device_id, up.item_id, up.media_source_id, up.state,
	up.position_ticks, up.duration_ticks, up.created_at, up.updated_at, up.expires_at, up.started_at, up.stopped_at,
	up.player_state, up.counted, up.live, up.application_client_id, up.client_correlated,
	up.is_dynamic, up.playback_revision,
	up.user_policy,
	NOT up.should_flush AS coalesced,
	up.touch_due,
	up.auth_expires_at,
	up.auth_last_seen_at,
	pre_ep.pre_auth,
	pre_ep.pre_cat,
	` + runtimeAuthEpochExprSQL + `,
	` + runtimeCatalogEpochExprSQL + `,
	pre_ep.clean_snap,
	up.current_media_stamp,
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
CROSS JOIN pre_ep
LEFT JOIN upd_ud u ON true
LEFT JOIN rec_notif n ON true
LEFT JOIN async_commit ac ON true`
}

var (
	tokenTimeUpdateLocalNoPatchSQL  = buildTokenTimeUpdateFastPathSQL(true, false)
	tokenTimeUpdateLocalPatchSQL    = buildTokenTimeUpdateFastPathSQL(true, true)
	tokenTimeUpdateRemoteNoPatchSQL = buildTokenTimeUpdateFastPathSQL(false, false)
	tokenTimeUpdateRemotePatchSQL   = buildTokenTimeUpdateFastPathSQL(false, true)
)

func defaultUnrestrictedPlaybackPolicySQL(localPeerParam string) string {
	return `(
			u.policy = '{}'::jsonb
			OR u.policy = ` + defaultManagedPolicyJSONBLiteral + `
			OR (
				jsonb_typeof(u.policy) = 'object'
				AND octet_length(u.policy::text) <= 131072
				AND NOT EXISTS (
					SELECT 1 FROM jsonb_each(u.policy) AS kv(k, v)
					WHERE CASE
						WHEN kv.k = 'EnableMediaPlayback' THEN kv.v <> 'true'::jsonb
						WHEN kv.k = 'EnableAllFolders' THEN NOT (kv.v = 'true'::jsonb OR (u.is_administrator AND jsonb_typeof(kv.v) = 'boolean'))
						WHEN kv.k = 'EnableAllDevices' THEN kv.v <> 'true'::jsonb
						WHEN kv.k = 'EnableRemoteAccess' THEN NOT (kv.v = 'true'::jsonb OR (jsonb_typeof(kv.v) = 'boolean' AND (auth.kind = 'admin' OR ` + localPeerParam + `::boolean)))
						WHEN kv.k IN ('IsAdministrator', 'IsDisabled',
							'IsHidden', 'IsHiddenRemotely', 'IsHiddenFromUnusedDevices',
							'AllowTagOrRating', 'IsTagBlockingModeInclusive',
							'EnableUserPreferenceAccess', 'EnableRemoteControlOfOtherUsers',
							'EnableSharedDeviceControl', 'EnableAudioPlaybackTranscoding',
							'EnableVideoPlaybackTranscoding', 'EnablePlaybackRemuxing',
							'EnableContentDeletion', 'EnableContentDownloading',
							'EnableSubtitleDownloading', 'EnableSubtitleManagement')
							THEN jsonb_typeof(kv.v) <> 'boolean'
						WHEN kv.k IN ('AutoRemoteQuality', 'RemoteClientBitrateLimit', 'SimultaneousStreamLimit', 'InvalidLoginAttemptCount')
							THEN NOT (jsonb_typeof(kv.v) = 'number' AND kv.v::text ~ '^[0-9]+$' AND length(kv.v::text) <= 9)
						WHEN kv.k = 'LockedOutDate'
							THEN NOT (kv.v = 'null'::jsonb OR (jsonb_typeof(kv.v) = 'number' AND kv.v::text = '0')
								OR (auth.kind = 'admin' AND jsonb_typeof(kv.v) = 'number' AND kv.v::text ~ '^[0-9]+$' AND length(kv.v::text) <= 18))
						WHEN kv.k = 'MaxParentalRating'
							THEN kv.v <> 'null'::jsonb
						WHEN kv.k IN ('AccessSchedules', 'BlockedTags', 'IncludeTags', 'BlockUnratedItems',
							'RestrictedFeatures', 'ExcludedSubFolders', 'EnabledDevices',
							'EnableContentDeletionFromFolders', 'EnabledFolders')
							THEN kv.v <> '[]'::jsonb
						ELSE true
					END
				)
			)
		)`
}

// refreshPreparedPlaybackFastPathSQL checks play_sessions_current_source_idx
// FIRST so fresh PlaybackInfo misses exit immediately without scanning all
// closed play_sessions for the user, while repeat PlaybackInfo hits refresh
// in one atomic auto-commit cached SQL statement.
var refreshPreparedPlaybackFastPathSQL = `WITH ` + catalogAuxFlagsCTESQL + `, existing AS MATERIALIZED (
	SELECT
		p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at,
		p.started_at, p.stopped_at, p.player_state, p.counted,
		p.application_client_id, p.client_correlated, p.is_dynamic, p.playback_revision
	FROM play_sessions p
	WHERE p.user_id = $1
		AND p.auth_session_id = $2
		AND p.application_client_id IS NULL
		AND p.device_id = $3
		AND p.item_id = $4
		AND p.media_source_id = $5
		AND NOT p.client_correlated
		AND p.state IN ('Prepared', 'Playing', 'Paused')
		AND NOT p.is_dynamic
		AND p.expires_at > clock_timestamp()
	ORDER BY p.created_at DESC, p.id DESC
	LIMIT 1
), user_play_stats AS MATERIALIZED (
	SELECT
		COALESCE(bool_or(px.state IN ('Prepared','Playing','Paused') AND (
			px.expires_at <= clock_timestamp()
			OR px.auth_session_id <> $2
			OR px.device_id <> $3
			OR px.application_client_id IS NOT NULL
			OR NOT EXISTS(SELECT 1 FROM items ix WHERE ix.id = px.item_id AND ` + directItemWithFlagsSQL("ix", "cf") + `)
		)), false) AS has_dirty_live,
		COALESCE(bool_or(px.state IN ('Stopped','Expired') AND px.expires_at < clock_timestamp() - interval '7 days'), false) AS has_expired_old,
		count(*) FILTER (WHERE px.state IN ('Stopped','Expired')) AS closed_count
	FROM play_sessions px
	CROSS JOIN cat_flags cf
	WHERE px.user_id = $1
		AND EXISTS (SELECT 1 FROM existing)
), candidate AS MATERIALIZED (
	SELECT
		p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at,
		p.started_at, p.stopped_at, p.player_state, p.counted,
		p.application_client_id, p.client_correlated, p.is_dynamic, p.playback_revision,
		dur.duration,
		(p.expires_at < clock_timestamp() + interval '25 minutes'
			OR (p.state = 'Prepared' AND (p.duration_ticks IS DISTINCT FROM dur.duration OR p.position_ticks > dur.duration))) AS needs_update
	FROM existing p
	CROSS JOIN cat_flags cf
	JOIN user_play_stats stats ON NOT stats.has_dirty_live AND NOT stats.has_expired_old AND stats.closed_count <= 256
	JOIN users u ON u.id = $1
	JOIN sessions auth ON auth.id = $2
	JOIN items i ON i.id = $4
	CROSS JOIN LATERAL (
		SELECT CASE
			WHEN NOT (i.media ? 'DurationTicks') THEN 0::bigint
			WHEN jsonb_typeof(i.media->'DurationTicks') = 'number'
				AND (i.media->>'DurationTicks') ~ '^[0-9]+$'
				AND length(i.media->>'DurationTicks') <= 18
			THEN (i.media->>'DurationTicks')::bigint
			ELSE -1::bigint
		END AS duration
	) dur
	WHERE NOT u.is_disabled
		AND auth.user_id = $1
		AND auth.device_id = $3
		AND auth.kind IN ('emby', 'admin')
		AND auth.revoked_at IS NULL
		AND auth.expires_at > clock_timestamp()
		AND (auth.kind <> 'admin' OR u.is_administrator)
		AND ` + defaultUnrestrictedPlaybackPolicySQL("$6") + `
		AND NOT i.is_folder
		AND i.media IS NOT NULL
		AND jsonb_typeof(i.media) = 'object'
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND i.library_id <> ` + policySQLString(collectionLibraryID) + `
		AND ` + directItemWithFlagsSQL("i", "cf") + `
		AND (cf.no_extras OR NOT EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id = i.id AND pe.active))
		AND (cf.no_themes OR NOT EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id = i.id AND pt.active))
		AND NOT EXISTS (SELECT 1 FROM client_playback_references r
			WHERE r.user_id = $1 AND r.auth_session_id <> $2)
), upd AS (
	UPDATE play_sessions p
	SET updated_at = clock_timestamp(),
		expires_at = clock_timestamp() + interval '30 minutes',
		position_ticks = CASE WHEN p.state = 'Prepared' THEN LEAST(p.position_ticks, c.duration) ELSE p.position_ticks END,
		duration_ticks = CASE WHEN p.state = 'Prepared' THEN c.duration ELSE p.duration_ticks END
	FROM candidate c
	WHERE c.needs_update
		AND p.id = c.id
		AND c.duration >= 0
		AND p.state IN ('Prepared', 'Playing', 'Paused')
		AND NOT p.is_dynamic
		AND p.expires_at > clock_timestamp()
	RETURNING p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at,
		p.started_at, p.stopped_at, p.player_state, p.counted,
		p.application_client_id, p.client_correlated, p.is_dynamic, p.playback_revision
), async_commit AS MATERIALIZED (
	SELECT set_config('synchronous_commit', 'off', true) AS mode
	FROM upd
)
SELECT ` + playSessionColumns + `
FROM upd
LEFT JOIN async_commit ON true
UNION ALL
SELECT ` + playSessionColumns + `
FROM candidate
WHERE NOT needs_update AND duration >= 0`

func (s *Store) tryRefreshPreparedPlaybackFastPath(ctx context.Context, owner PlaybackOwner, itemID, mediaSourceID string) (PlaySession, bool, error) {
	if s == nil || s.pool == nil || owner.ApplicationKey || !validPlaybackOwner(owner) {
		return PlaySession{}, false, nil
	}
	sourceID, err := sourceForItem(itemID, mediaSourceID)
	if err != nil {
		return PlaySession{}, false, nil
	}
	if s.closing.Load() {
		return PlaySession{}, false, ErrUnavailable
	}
	session, err := scanPlaySession(poolQueryRowCached(ctx, s.pool, refreshPreparedPlaybackFastPathSQL,
		owner.UserID, owner.SessionID, owner.DeviceID, itemID, sourceID, identity.IsLocalPeer(owner.PeerIP)))
	if errors.Is(err, pgx.ErrNoRows) {
		return PlaySession{}, false, nil
	}
	if err != nil {
		return PlaySession{}, false, err
	}
	return session, true, nil
}

var preparePlaybackFastPathLockSQL = `WITH ` + catalogAuxFlagsCTESQL + `, locked AS MATERIALIZED (
	SELECT
		u.id AS user_id,
		CASE
			WHEN NOT (i.media ? 'DurationTicks') THEN 0::bigint
			WHEN jsonb_typeof(i.media->'DurationTicks') = 'number'
				AND (i.media->>'DurationTicks') ~ '^[0-9]+$'
				AND length(i.media->>'DurationTicks') <= 18
			THEN (i.media->>'DurationTicks')::bigint
			ELSE -1::bigint
		END AS duration
	FROM users u
	CROSS JOIN cat_flags cf
	JOIN sessions auth ON auth.id = $2
	JOIN items i ON i.id = $4
	WHERE u.id = $1
		AND NOT u.is_disabled
		AND auth.user_id = $1
		AND auth.device_id = $3
		AND auth.kind IN ('emby', 'admin')
		AND auth.revoked_at IS NULL
		AND auth.expires_at > clock_timestamp()
		AND (auth.kind <> 'admin' OR u.is_administrator)
		AND ` + defaultUnrestrictedPlaybackPolicySQL("$5") + `
		AND NOT i.is_folder
		AND i.media IS NOT NULL
		AND jsonb_typeof(i.media) = 'object'
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND i.library_id <> ` + policySQLString(collectionLibraryID) + `
		AND ` + directItemWithFlagsSQL("i", "cf") + `
		AND (cf.no_extras OR NOT EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id = i.id AND pe.active))
		AND (cf.no_themes OR NOT EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id = i.id AND pt.active))
		AND NOT EXISTS (SELECT 1 FROM client_playback_references r WHERE r.user_id = $1 AND r.auth_session_id <> $2)
	FOR SHARE OF u, auth, i
)
SELECT locked.duration
FROM locked
CROSS JOIN LATERAL pg_advisory_xact_lock(hashtextextended(
	current_schema() || chr(31) || 'goby.playback.capacity' || chr(31) || 'user:' || locked.user_id, 0))
WHERE locked.duration >= 0`

var preparePlaybackFastPathApplySQL = `WITH ` + catalogAuxFlagsCTESQL + `, recheck AS MATERIALIZED (
	SELECT 1 AS ok
	FROM users u
	CROSS JOIN cat_flags cf
	JOIN sessions auth ON auth.id = $2
	JOIN items i ON i.id = $4
	WHERE u.id = $1
		AND NOT u.is_disabled
		AND auth.user_id = $1
		AND auth.device_id = $3
		AND auth.kind IN ('emby', 'admin')
		AND auth.revoked_at IS NULL
		AND auth.expires_at > clock_timestamp()
		AND (auth.kind <> 'admin' OR u.is_administrator)
		AND ` + defaultUnrestrictedPlaybackPolicySQL("$8") + `
		AND NOT i.is_folder
		AND i.media IS NOT NULL
		AND jsonb_typeof(i.media) = 'object'
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND i.library_id <> ` + policySQLString(collectionLibraryID) + `
		AND ` + directItemWithFlagsSQL("i", "cf") + `
		AND (cf.no_extras OR NOT EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id = i.id AND pe.active))
		AND (cf.no_themes OR NOT EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id = i.id AND pt.active))
		AND NOT EXISTS (SELECT 1 FROM client_playback_references r WHERE r.user_id = $1 AND r.auth_session_id <> $2)
), user_play_stats AS MATERIALIZED (
	SELECT
		COALESCE(bool_or(px.state IN ('Prepared','Playing','Paused') AND (
			px.expires_at <= clock_timestamp()
			OR px.auth_session_id <> $2
			OR px.device_id <> $3
			OR px.application_client_id IS NOT NULL
			OR NOT EXISTS(SELECT 1 FROM items ix WHERE ix.id = px.item_id AND ` + directItemWithFlagsSQL("ix", "cf") + `)
		)), false) AS has_dirty_live,
		COALESCE(bool_or(px.state IN ('Stopped','Expired') AND px.expires_at < clock_timestamp() - interval '7 days'), false) AS has_expired_old,
		count(*) FILTER (WHERE px.state IN ('Stopped','Expired')) AS closed_count,
		count(*) FILTER (WHERE px.state IN ('Prepared','Playing','Paused') AND px.expires_at > clock_timestamp() AND px.auth_session_id = $2) AS auth_count,
		count(*) FILTER (WHERE px.state IN ('Prepared','Playing','Paused') AND px.expires_at > clock_timestamp()) AS user_count
	FROM recheck r
	CROSS JOIN cat_flags cf
	LEFT JOIN play_sessions px ON px.user_id = $1
), existing AS MATERIALIZED (
	SELECT
		p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at,
		p.started_at, p.stopped_at, p.player_state, p.counted,
		p.application_client_id, p.client_correlated, p.is_dynamic, p.playback_revision,
		(p.expires_at < clock_timestamp() + interval '25 minutes'
			OR (p.state = 'Prepared' AND (p.duration_ticks IS DISTINCT FROM $6::bigint OR p.position_ticks > $6::bigint))) AS needs_update
	FROM recheck r
	JOIN user_play_stats stats ON NOT stats.has_dirty_live AND NOT stats.has_expired_old AND stats.closed_count <= 256
	JOIN play_sessions p ON p.user_id = $1
		AND p.auth_session_id = $2
		AND p.application_client_id IS NULL
		AND p.device_id = $3
		AND p.item_id = $4
		AND p.media_source_id = $5
		AND NOT p.client_correlated
		AND p.state IN ('Prepared', 'Playing', 'Paused')
	ORDER BY p.created_at DESC, p.id DESC
	LIMIT 1
), ensure_ud AS MATERIALIZED (
	INSERT INTO user_item_data (user_id, item_id)
	SELECT $1, $4
	FROM recheck r
	JOIN user_play_stats stats ON NOT stats.has_dirty_live AND NOT stats.has_expired_old AND stats.closed_count <= 256
		AND stats.auth_count < 32 AND stats.user_count < 128
	WHERE NOT EXISTS (SELECT 1 FROM existing)
		AND NOT EXISTS (SELECT 1 FROM user_item_data ud WHERE ud.user_id = $1 AND ud.item_id = $4)
	ON CONFLICT (user_id, item_id) DO NOTHING
	RETURNING item_id
), ud_pos AS MATERIALIZED (
	SELECT ud.item_id, ud.playback_position_ticks
	FROM recheck r
	JOIN user_play_stats stats ON NOT stats.has_dirty_live AND NOT stats.has_expired_old AND stats.closed_count <= 256
		AND stats.auth_count < 32 AND stats.user_count < 128
	JOIN user_item_data ud ON ud.user_id = $1 AND ud.item_id = $4
	WHERE NOT EXISTS (SELECT 1 FROM existing)
	FOR SHARE OF ud
), ins AS MATERIALIZED (
	INSERT INTO play_sessions
		(id, user_id, auth_session_id, device_id, item_id, media_source_id, state,
		 position_ticks, duration_ticks, expires_at, client_correlated, application_client_id)
	SELECT
		$7, $1, $2, $3, $4, $5, 'Prepared',
		LEAST(COALESCE(ud.playback_position_ticks, 0), $6::bigint),
		$6::bigint, clock_timestamp() + interval '30 minutes', false, NULL
	FROM recheck r
	JOIN user_play_stats stats ON NOT stats.has_dirty_live AND NOT stats.has_expired_old AND stats.closed_count <= 256
		AND stats.auth_count < 32 AND stats.user_count < 128
	LEFT JOIN ud_pos ud ON true
	WHERE NOT EXISTS (SELECT 1 FROM existing)
		AND (EXISTS (SELECT 1 FROM ensure_ud) OR ud.item_id IS NOT NULL)
	RETURNING id, user_id, auth_session_id, device_id, item_id, media_source_id, state,
		position_ticks, duration_ticks, created_at, updated_at, expires_at,
		started_at, stopped_at, player_state, counted,
		application_client_id, client_correlated, is_dynamic, playback_revision
), upd AS MATERIALIZED (
	UPDATE play_sessions p
	SET updated_at = clock_timestamp(),
		expires_at = clock_timestamp() + interval '30 minutes',
		position_ticks = CASE WHEN p.state = 'Prepared' THEN LEAST(p.position_ticks, $6::bigint) ELSE p.position_ticks END,
		duration_ticks = CASE WHEN p.state = 'Prepared' THEN $6::bigint ELSE p.duration_ticks END
	FROM existing e
	WHERE e.needs_update
		AND NOT e.is_dynamic
		AND p.id = e.id
		AND p.state IN ('Prepared', 'Playing', 'Paused')
		AND NOT p.is_dynamic
		AND p.expires_at > clock_timestamp()
	RETURNING p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at,
		p.started_at, p.stopped_at, p.player_state, p.counted,
		p.application_client_id, p.client_correlated, p.is_dynamic, p.playback_revision
)
SELECT ` + playSessionColumns + `
FROM ins
UNION ALL
SELECT ` + playSessionColumns + `
FROM upd
UNION ALL
SELECT ` + playSessionColumns + `
FROM existing
WHERE NOT needs_update AND NOT is_dynamic AND expires_at > clock_timestamp()`

// tryCreatePreparedPlaybackFastPath creates (or refreshes on concurrent race) a
// non-dynamic play session for a default-policy standard user in a 2-statement
// linearizable transaction when no cleanup is pending. Statement 1 acquires the
// canonical authority locks (users -> sessions -> items -> capacity advisory lock),
// and Statement 2 runs in a fresh post-lock MVCC snapshot to recheck visibility,
// inspect per-user play stats once, and insert a fresh Prepared row without a
// redundant follow-up UPDATE.
func (s *Store) tryCreatePreparedPlaybackFastPath(ctx context.Context, owner PlaybackOwner, itemID, mediaSourceID string) (PlaySession, bool, error) {
	if s == nil || s.pool == nil || owner.ApplicationKey || !validPlaybackOwner(owner) {
		return PlaySession{}, false, nil
	}
	sourceID, err := sourceForItem(itemID, mediaSourceID)
	if err != nil {
		return PlaySession{}, false, nil
	}
	if s.closing.Load() {
		return PlaySession{}, false, ErrUnavailable
	}
	newID, err := randomID()
	if err != nil {
		return PlaySession{}, false, err
	}
	newID = "play_" + newID
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlaySession{}, false, fmt.Errorf("begin prepared playback fast path: %w", err)
	}
	defer rollback(tx)
	cacheStmt := usePoolCachedStatement(s.pool)
	localPeer := identity.IsLocalPeer(owner.PeerIP)
	var duration int64
	if err := txQueryRowCached(ctx, tx, cacheStmt, preparePlaybackFastPathLockSQL,
		owner.UserID, owner.SessionID, owner.DeviceID, itemID, localPeer).Scan(&duration); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PlaySession{}, false, nil
		}
		return PlaySession{}, false, err
	}
	session, err := scanPlaySession(txQueryRowCached(ctx, tx, cacheStmt, preparePlaybackFastPathApplySQL,
		owner.UserID, owner.SessionID, owner.DeviceID, itemID, sourceID, duration, newID, localPeer))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PlaySession{}, false, nil
		}
		return PlaySession{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PlaySession{}, false, fmt.Errorf("commit prepared playback fast path: %w", err)
	}
	return session, true, nil
}

var startedFastPathSQL = `WITH ` + catalogAuxFlagsCTESQL + `, lock_auth AS MATERIALIZED (
	SELECT
		auth.kind AS auth_kind,
		p.id AS play_id,
		i.id AS item_id,
		CASE
			WHEN NOT (i.media ? 'DurationTicks') THEN 0::bigint
			WHEN jsonb_typeof(i.media->'DurationTicks') = 'number'
				AND (i.media->>'DurationTicks') ~ '^[0-9]+$'
				AND length(i.media->>'DurationTicks') <= 18
			THEN (i.media->>'DurationTicks')::bigint
			ELSE -1::bigint
		END AS duration
	FROM users u
	CROSS JOIN cat_flags cf
	JOIN sessions auth ON auth.id = $2
	JOIN play_sessions p ON p.id = $4
	JOIN items i ON i.id = p.item_id
	WHERE u.id = $1
		AND NOT u.is_disabled
		AND auth.user_id = $1
		AND auth.device_id = $3
		AND auth.kind IN ('emby', 'admin')
		AND auth.revoked_at IS NULL
		AND auth.expires_at > clock_timestamp()
		AND (auth.kind <> 'admin' OR u.is_administrator)
		AND ` + defaultUnrestrictedPlaybackPolicySQL("$8") + `
		AND p.user_id = $1
		AND p.auth_session_id = $2
		AND p.device_id = $3
		AND p.application_client_id IS NULL
		AND NOT p.is_dynamic
		AND p.state = 'Prepared'
		AND p.started_at IS NULL
		AND NOT p.counted
		AND p.expires_at > clock_timestamp()
		AND ($5 = '' OR p.item_id = $5)
		AND p.media_source_id = 'mediasource_' || i.id
		AND ($6 = '' OR p.media_source_id = $6 OR (p.client_correlated AND i.type = 'Audio' AND $6 = i.id))
		AND NOT i.is_folder
		AND i.media IS NOT NULL
		AND jsonb_typeof(i.media) = 'object'
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND i.library_id <> ` + policySQLString(collectionLibraryID) + `
		AND ` + directItemWithFlagsSQL("i", "cf") + `
		AND (cf.no_extras OR NOT EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id = i.id AND pe.active))
		AND (cf.no_themes OR NOT EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id = i.id AND pt.active))
	FOR SHARE OF u, auth, i
), lock_ud AS MATERIALIZED (
	SELECT ud.item_id
	FROM lock_auth a
	JOIN user_item_data ud ON ud.user_id = $1 AND ud.item_id = a.item_id
	WHERE a.duration >= 0
	FOR UPDATE OF ud
), upd_play AS MATERIALIZED (
	UPDATE play_sessions p
	SET state = $9,
		position_ticks = LEAST(COALESCE($7::bigint, p.position_ticks), a.duration),
		duration_ticks = a.duration,
		counted = true,
		playback_revision = p.playback_revision + 1,
		started_at = clock_timestamp(),
		expires_at = clock_timestamp() + interval '30 minutes',
		player_state = CASE WHEN $10::boolean THEN p.player_state || $11::jsonb ELSE p.player_state END,
		updated_at = clock_timestamp()
	FROM lock_auth a
	JOIN lock_ud lu ON lu.item_id = a.item_id
	WHERE p.id = a.play_id
		AND p.user_id = $1
		AND p.auth_session_id = $2
		AND p.device_id = $3
		AND p.application_client_id IS NULL
		AND NOT p.is_dynamic
		AND p.state = 'Prepared'
		AND p.started_at IS NULL
		AND NOT p.counted
		AND p.expires_at > clock_timestamp()
	RETURNING
		p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at, p.started_at, p.stopped_at,
		p.player_state, p.counted, p.expires_at > clock_timestamp() AS live, p.application_client_id, p.client_correlated,
		p.is_dynamic, p.playback_revision, a.auth_kind
), upd_ud AS MATERIALIZED (
	UPDATE user_item_data ud
	SET playback_position_ticks = up.position_ticks,
		play_count = LEAST(ud.play_count::bigint + 1, 2147483647)::integer,
		last_played_at = clock_timestamp(),
		updated_at = clock_timestamp()
	FROM upd_play up
	WHERE ud.user_id = $1 AND ud.item_id = up.item_id
	RETURNING ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
		ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume
), rec_act AS MATERIALIZED (
	INSERT INTO activity_entries
		(action, severity, source, actor_kind, actor_id, actor_credential_id,
		 resource_kind, resource_id, request_id, revision, previous_revision, observation_fingerprint, affected_count, state, changed_fields)
	SELECT 'playback.started', 'Info', CASE WHEN up.auth_kind = 'admin' THEN 'native' ELSE 'emby' END,
		'user', $1, $2, 'item', up.item_id, '', 0, 0, $12, 0, '', '{}'::text[]
	FROM upd_play up
	RETURNING id
), rec_notif AS MATERIALIZED (
	SELECT true AS recorded
	FROM upd_ud u
	CROSS JOIN LATERAL goby_record_notification_source(
		$13::text,
		'UserDataInvalidated',
		$1::text,
		jsonb_build_array(jsonb_build_object('Kind', 'Item', 'Id', u.item_id)),
		false,
		false
	) AS _notif
	WHERE EXISTS (SELECT 1 FROM notification_transport nt WHERE nt.id = 1 AND nt.enabled)
)
SELECT
	up.id, up.user_id, up.auth_session_id, up.device_id, up.item_id, up.media_source_id, up.state,
	up.position_ticks, up.duration_ticks, up.created_at, up.updated_at, up.expires_at, up.started_at, up.stopped_at,
	up.player_state, up.counted, up.live, up.application_client_id, up.client_correlated,
	up.is_dynamic, up.playback_revision,
	u.item_id, u.playback_position_ticks, u.play_count, u.is_favorite, u.played,
	u.last_played_at, u.rating, u.likes, u.hide_from_resume,
	a.id, COALESCE(n.recorded, true)
FROM upd_play up
JOIN upd_ud u ON true
JOIN rec_act a ON true
LEFT JOIN rec_notif n ON true`

const postActivityCredentialCheckSQL = `SELECT 1
	FROM sessions s
	JOIN users u ON u.id = s.user_id
	WHERE s.id = $1
		AND s.user_id = $2
		AND s.device_id = $3
		AND s.kind IN ('emby', 'admin')
		AND s.revoked_at IS NULL
		AND s.expires_at > clock_timestamp()
		AND NOT u.is_disabled
		AND (s.kind <> 'admin' OR u.is_administrator)`

func (s *Store) tryStartedFastPath(ctx context.Context, owner PlaybackOwner, report PlaybackReport, playerStatePatch []byte) (PlaySession, UserData, bool, error) {
	if s == nil || s.pool == nil || owner.ApplicationKey || !strings.HasPrefix(report.PlaySessionID, "play_") {
		return PlaySession{}, UserData{}, false, nil
	}
	if s.closing.Load() {
		return PlaySession{}, UserData{}, false, ErrUnavailable
	}
	fingerprint, err := activity.PlaybackFingerprint(activity.ActionPlaybackStarted, report.PlaySessionID)
	if err != nil {
		return PlaySession{}, UserData{}, false, nil
	}
	nextState := "Playing"
	if report.IsPaused {
		nextState = "Paused"
	}
	hasPatch := report.PlayerState != nil && len(playerStatePatch) > 2
	return runPlaybackReportFastPathTx(ctx, s.pool, owner, startedFastPathSQL,
		owner.UserID, owner.SessionID, owner.DeviceID, report.PlaySessionID,
		report.ItemID, report.MediaSourceID, report.PositionTicks, identity.IsLocalPeer(owner.PeerIP),
		nextState, hasPatch, playerStatePatch, fingerprint, notificationjournal.NewID())
}

var stoppedFastPathSQL = `WITH ` + catalogAuxFlagsCTESQL + `, lock_auth AS MATERIALIZED (
	SELECT
		auth.kind AS auth_kind,
		p.id AS play_id,
		p.counted AS was_counted,
		i.id AS item_id,
		CASE
			WHEN NOT (i.media ? 'DurationTicks') THEN 0::bigint
			WHEN jsonb_typeof(i.media->'DurationTicks') = 'number'
				AND (i.media->>'DurationTicks') ~ '^[0-9]+$'
				AND length(i.media->>'DurationTicks') <= 18
			THEN (i.media->>'DurationTicks')::bigint
			ELSE -1::bigint
		END AS duration
	FROM users u
	CROSS JOIN cat_flags cf
	JOIN sessions auth ON auth.id = $2
	JOIN play_sessions p ON p.id = $4
	JOIN items i ON i.id = p.item_id
	WHERE u.id = $1
		AND NOT u.is_disabled
		AND auth.user_id = $1
		AND auth.device_id = $3
		AND auth.kind IN ('emby', 'admin')
		AND auth.revoked_at IS NULL
		AND auth.expires_at > clock_timestamp()
		AND (auth.kind <> 'admin' OR u.is_administrator)
		AND ` + defaultUnrestrictedPlaybackPolicySQL("$8") + `
		AND p.user_id = $1
		AND p.auth_session_id = $2
		AND p.device_id = $3
		AND p.application_client_id IS NULL
		AND NOT p.is_dynamic
		AND p.state IN ('Prepared', 'Playing', 'Paused')
		AND p.expires_at > clock_timestamp()
		AND ($5 = '' OR p.item_id = $5)
		AND p.media_source_id = 'mediasource_' || i.id
		AND ($6 = '' OR p.media_source_id = $6 OR (p.client_correlated AND i.type = 'Audio' AND $6 = i.id))
		AND NOT i.is_folder
		AND i.media IS NOT NULL
		AND jsonb_typeof(i.media) = 'object'
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND i.library_id <> ` + policySQLString(collectionLibraryID) + `
		AND ` + directItemWithFlagsSQL("i", "cf") + `
		AND (cf.no_extras OR NOT EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id = i.id AND pe.active))
		AND (cf.no_themes OR NOT EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id = i.id AND pt.active))
	FOR SHARE OF u, auth, i
), lock_ud AS MATERIALIZED (
	SELECT ud.item_id
	FROM lock_auth a
	JOIN user_item_data ud ON ud.user_id = $1 AND ud.item_id = a.item_id
	WHERE a.duration >= 0
	FOR UPDATE OF ud
), upd_play AS MATERIALIZED (
	UPDATE play_sessions p
	SET state = 'Stopped',
		position_ticks = LEAST(COALESCE($7::bigint, p.position_ticks), a.duration),
		duration_ticks = a.duration,
		counted = p.counted OR LEAST(COALESCE($7::bigint, p.position_ticks), a.duration) > 0,
		playback_revision = p.playback_revision + 1,
		started_at = CASE WHEN NOT p.counted AND LEAST(COALESCE($7::bigint, p.position_ticks), a.duration) > 0
			THEN COALESCE(p.started_at, clock_timestamp()) ELSE p.started_at END,
		stopped_at = clock_timestamp(),
		expires_at = clock_timestamp(),
		player_state = CASE WHEN $9::boolean THEN p.player_state || $10::jsonb ELSE p.player_state END,
		updated_at = clock_timestamp()
	FROM lock_auth a
	JOIN lock_ud lu ON lu.item_id = a.item_id
	WHERE p.id = a.play_id
		AND p.user_id = $1
		AND p.auth_session_id = $2
		AND p.device_id = $3
		AND p.application_client_id IS NULL
		AND NOT p.is_dynamic
		AND p.counted = a.was_counted
		AND p.state IN ('Prepared', 'Playing', 'Paused')
		AND p.expires_at > clock_timestamp()
	RETURNING
		p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at, p.started_at, p.stopped_at,
		p.player_state, p.counted, p.expires_at > clock_timestamp() AS live, p.application_client_id, p.client_correlated,
		p.is_dynamic, p.playback_revision, a.auth_kind,
		(NOT a.was_counted AND p.counted) AS count_now
), upd_ud AS MATERIALIZED (
	UPDATE user_item_data ud
	SET playback_position_ticks = CASE
			WHEN up.duration_ticks <= 0 OR up.position_ticks <= 0 THEN 0::bigint
			WHEN up.position_ticks >= (up.duration_ticks / 100) * 90 + ((up.duration_ticks % 100) * 90 + 99) / 100 THEN 0::bigint
			WHEN up.duration_ticks < 1200000000 OR up.position_ticks < (up.duration_ticks / 100) * 2 + ((up.duration_ticks % 100) * 2 + 99) / 100 THEN 0::bigint
			ELSE up.position_ticks
		END,
		play_count = CASE WHEN up.count_now THEN LEAST(ud.play_count::bigint + 1, 2147483647)::integer ELSE ud.play_count END,
		played = ud.played OR (up.duration_ticks > 0 AND up.position_ticks > 0 AND up.position_ticks >= (up.duration_ticks / 100) * 90 + ((up.duration_ticks % 100) * 90 + 99) / 100),
		last_played_at = CASE WHEN up.count_now THEN clock_timestamp() ELSE ud.last_played_at END,
		updated_at = clock_timestamp()
	FROM upd_play up
	WHERE ud.user_id = $1 AND ud.item_id = up.item_id
	RETURNING ud.item_id, ud.playback_position_ticks, ud.play_count, ud.is_favorite,
		ud.played, ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume
), rec_act AS MATERIALIZED (
	INSERT INTO activity_entries
		(action, severity, source, actor_kind, actor_id, actor_credential_id,
		 resource_kind, resource_id, request_id, revision, previous_revision, observation_fingerprint, affected_count, state, changed_fields)
	SELECT 'playback.stopped', 'Info', CASE WHEN up.auth_kind = 'admin' THEN 'native' ELSE 'emby' END,
		'user', $1, $2, 'item', up.item_id, '', 0, 0, $11, 0, '', '{}'::text[]
	FROM upd_play up
	RETURNING id
), rec_notif AS MATERIALIZED (
	SELECT true AS recorded
	FROM upd_ud u
	CROSS JOIN LATERAL goby_record_notification_source(
		$12::text,
		'UserDataInvalidated',
		$1::text,
		jsonb_build_array(jsonb_build_object('Kind', 'Item', 'Id', u.item_id)),
		false,
		false
	) AS _notif
	WHERE EXISTS (SELECT 1 FROM notification_transport nt WHERE nt.id = 1 AND nt.enabled)
)
SELECT
	up.id, up.user_id, up.auth_session_id, up.device_id, up.item_id, up.media_source_id, up.state,
	up.position_ticks, up.duration_ticks, up.created_at, up.updated_at, up.expires_at, up.started_at, up.stopped_at,
	up.player_state, up.counted, up.live, up.application_client_id, up.client_correlated,
	up.is_dynamic, up.playback_revision,
	u.item_id, u.playback_position_ticks, u.play_count, u.is_favorite, u.played,
	u.last_played_at, u.rating, u.likes, u.hide_from_resume,
	a.id, COALESCE(n.recorded, true)
FROM upd_play up
JOIN upd_ud u ON true
JOIN rec_act a ON true
LEFT JOIN rec_notif n ON true`

func (s *Store) tryStoppedFastPath(ctx context.Context, pool *pgxpool.Pool, owner PlaybackOwner, report PlaybackReport, playerStatePatch []byte) (PlaySession, UserData, bool, error) {
	if s == nil || pool == nil || owner.ApplicationKey || !strings.HasPrefix(report.PlaySessionID, "play_") {
		return PlaySession{}, UserData{}, false, nil
	}
	if s.closing.Load() {
		return PlaySession{}, UserData{}, false, ErrUnavailable
	}
	fingerprint, err := activity.PlaybackFingerprint(activity.ActionPlaybackStopped, report.PlaySessionID)
	if err != nil {
		return PlaySession{}, UserData{}, false, nil
	}
	hasPatch := report.PlayerState != nil && len(playerStatePatch) > 2
	return runPlaybackReportFastPathTx(ctx, pool, owner, stoppedFastPathSQL,
		owner.UserID, owner.SessionID, owner.DeviceID, report.PlaySessionID,
		report.ItemID, report.MediaSourceID, report.PositionTicks, identity.IsLocalPeer(owner.PeerIP),
		hasPatch, playerStatePatch, fingerprint, notificationjournal.NewID())
}

// runPlaybackReportFastPathTx executes the single-statement Started/Stopped
// fast path and pipelines a post-activity final authorization recheck in the
// same batch before COMMIT so credential expiry or revocation occurring during
// the activity insert rolls back playback, user data, and activity atomically.
func runPlaybackReportFastPathTx(ctx context.Context, pool *pgxpool.Pool, owner PlaybackOwner, sql string, args ...any) (PlaySession, UserData, bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return PlaySession{}, UserData{}, false, fmt.Errorf("begin playback report fast path: %w", err)
	}
	defer rollback(tx)
	batch := &pgx.Batch{}
	batch.Queue(sql, args...)
	batch.Queue(postActivityCredentialCheckSQL, owner.SessionID, owner.UserID, owner.DeviceID)
	results := tx.SendBatch(ctx, batch)
	session, data, handled, err := scanPlaybackReportFastPathRow(results.QueryRow())
	if err != nil || !handled {
		_ = results.Close()
		return PlaySession{}, UserData{}, false, err
	}
	var stillAuthorized int
	checkErr := results.QueryRow().Scan(&stillAuthorized)
	closeErr := results.Close()
	if errors.Is(checkErr, pgx.ErrNoRows) {
		return PlaySession{}, UserData{}, true, ErrForbidden
	}
	if checkErr != nil {
		return PlaySession{}, UserData{}, true, checkErr
	}
	if closeErr != nil {
		return PlaySession{}, UserData{}, true, closeErr
	}
	if err := tx.Commit(ctx); err != nil {
		return PlaySession{}, UserData{}, true, fmt.Errorf("commit playback report fast path: %w", err)
	}
	return session, data, true, nil
}

func scanPlaybackReportFastPathRow(row pgx.Row) (PlaySession, UserData, bool, error) {
	var session PlaySession
	var rawPlayerState []byte
	var userID, applicationClientID *string
	var data UserData
	var activityID int64
	var notifRecorded bool
	err := row.Scan(
		&session.ID, &userID, &session.AuthSessionID, &session.DeviceID,
		&session.ItemID, &session.MediaSourceID, &session.State, &session.PositionTicks,
		&session.DurationTicks, &session.CreatedAt, &session.UpdatedAt, &session.ExpiresAt,
		&session.StartedAt, &session.StoppedAt, &rawPlayerState, &session.counted, &session.live,
		&applicationClientID, &session.clientCorrelated, &session.IsDynamic, &session.PlaybackRevision,
		&data.ItemID, &data.PlaybackPositionTicks, &data.PlayCount, &data.IsFavorite, &data.Played,
		&data.LastPlayedDate, &data.Rating, &data.Likes, &data.HideFromResume,
		&activityID, &notifRecorded,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlaySession{}, UserData{}, false, nil
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "P0001" &&
			(pgErr.Message == "notification_source_capacity" || pgErr.Message == "notification_source_scope_required") {
			return PlaySession{}, UserData{}, false, notificationjournal.ErrCapacity
		}
		return PlaySession{}, UserData{}, false, err
	}
	if session.PlaybackRevision < 0 {
		return PlaySession{}, UserData{}, false, fmt.Errorf("%w: playback revision is invalid", ErrUnavailable)
	}
	session.ApplicationKey = userID == nil
	if userID != nil {
		session.UserID = *userID
	}
	if session.ApplicationKey != (applicationClientID != nil) {
		return PlaySession{}, UserData{}, false, fmt.Errorf("%w: playback credential and client scopes are inconsistent", ErrUnavailable)
	}
	if applicationClientID != nil {
		session.ApplicationClientID = *applicationClientID
	}
	if len(rawPlayerState) > 0 && string(rawPlayerState) != "{}" {
		var state PlayerState
		if err := json.Unmarshal(rawPlayerState, &state); err != nil {
			return PlaySession{}, UserData{}, false, fmt.Errorf("decode playback player state: %w", err)
		}
		session.PlayerState = state
	}
	if data.LastPlayedDate != nil {
		utc := data.LastPlayedDate.UTC()
		data.LastPlayedDate = &utc
	}
	return session, data, true, nil
}

// getPlaybackSessionSingleQuerySQL validates a live canonical PlaySession for an
// ordinary (non-application-key) user in one atomic auto-commit cached SELECT.
// Acquiring FOR SHARE inside a MATERIALIZED CTE forces PostgreSQL to wait on any
// concurrent FOR UPDATE barrier (on users, sessions, items, or play_sessions)
// before evaluating clock_timestamp() in the outer SELECT, preserving both
// shared-lock semantics and post-lock deadline refresh without a 12-statement
// transaction or fetching i.media JSONB.
var getPlaybackSessionSingleQuerySQL = `WITH ` + catalogAuxFlagsCTESQL + `, locked AS MATERIALIZED (
	SELECT
		p.id, p.user_id, p.auth_session_id, p.device_id, p.item_id, p.media_source_id, p.state,
		p.position_ticks, p.duration_ticks, p.created_at, p.updated_at, p.expires_at,
		p.started_at, p.stopped_at, p.player_state, p.counted, p.application_client_id,
		p.client_correlated, p.is_dynamic, p.playback_revision,
		u.is_administrator, u.is_disabled, u.policy,
		auth.kind AS auth_kind, auth.revoked_at AS auth_revoked_at, auth.expires_at AS auth_expires_at, auth.local_auth AS auth_local_auth,
		i.library_id AS item_library_id,
		((NOT cf.no_extras AND EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id = i.id AND pe.active))
		 OR (NOT cf.no_themes AND EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id = i.id AND pt.active))) AS has_extra_or_theme
	FROM play_sessions p
	CROSS JOIN cat_flags cf
	JOIN users u ON u.id = p.user_id
	JOIN sessions auth ON auth.id = p.auth_session_id
	JOIN items i ON i.id = p.item_id
	WHERE p.id = $4
		AND p.user_id = $1
		AND p.auth_session_id = $2
		AND p.device_id = $3
		AND p.application_client_id IS NULL
		AND auth.user_id = $1
		AND auth.device_id = $3
		AND auth.kind IN ('emby', 'admin')
		AND NOT i.is_folder
		AND i.media IS NOT NULL
		AND ` + directItemWithFlagsSQL("i", "cf") + `
	FOR SHARE OF u, auth, i, p
)
SELECT
	id, user_id, auth_session_id, device_id, item_id, media_source_id, state,
	position_ticks, duration_ticks, created_at, updated_at, expires_at,
	started_at, stopped_at, player_state, counted, application_client_id,
	client_correlated, is_dynamic, playback_revision,
	is_administrator, is_disabled, policy,
	auth_kind, auth_revoked_at, auth_expires_at, auth_local_auth,
	item_library_id, has_extra_or_theme,
	clock_timestamp() AS observed_at
FROM locked`

func (s *Store) tryGetPlaybackSessionSingleQuery(ctx context.Context, owner PlaybackOwner, id string) (PlaySession, bool, error) {
	if !validClientPlaybackReference(id) {
		return PlaySession{}, false, nil
	}
	pool, err := s.playbackReadPool(ctx)
	if err != nil {
		return PlaySession{}, true, err
	}
	var (
		session             PlaySession
		userID              *string
		applicationClientID *string
		rawPlayerState      []byte
		isAdmin, isDisabled bool
		policyRaw           []byte
		authKind            string
		authRevokedAt       *time.Time
		authExpiresAt       time.Time
		authLocalAuth       bool
		itemLibraryID       string
		hasExtraOrTheme     bool
		observedAt          time.Time
	)
	err = poolQueryRowCached(ctx, pool, getPlaybackSessionSingleQuerySQL,
		owner.UserID, owner.SessionID, owner.DeviceID, id).Scan(
		&session.ID, &userID, &session.AuthSessionID, &session.DeviceID,
		&session.ItemID, &session.MediaSourceID, &session.State,
		&session.PositionTicks, &session.DurationTicks, &session.CreatedAt,
		&session.UpdatedAt, &session.ExpiresAt, &session.StartedAt, &session.StoppedAt,
		&rawPlayerState, &session.counted, &applicationClientID,
		&session.clientCorrelated, &session.IsDynamic, &session.PlaybackRevision,
		&isAdmin, &isDisabled, &policyRaw,
		&authKind, &authRevokedAt, &authExpiresAt, &authLocalAuth,
		&itemLibraryID, &hasExtraOrTheme, &observedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		// Fall back for client aliases, missing/revoked ownership differentiation, or dynamic items.
		return PlaySession{}, false, nil
	}
	if err != nil {
		return PlaySession{}, false, nil
	}
	if session.PlaybackRevision < 0 || userID == nil || applicationClientID != nil {
		return PlaySession{}, false, nil
	}
	if session.IsDynamic || itemLibraryID == collectionLibraryID || hasExtraOrTheme {
		return PlaySession{}, false, nil
	}
	localPeer := identity.IsLocalPeer(owner.PeerIP)
	if isDisabled || authRevokedAt != nil || !authExpiresAt.After(observedAt) ||
		(authKind == "admin" && !isAdmin) || (authLocalAuth && !localPeer) {
		return PlaySession{}, true, ErrForbidden
	}
	runtimePolicy, err := identity.ParseRuntimePolicy(policyRaw)
	if err != nil {
		return PlaySession{}, false, nil
	}
	if !runtimePolicy.EnableMediaPlayback ||
		!runtimePolicy.AllowsDevice(owner.DeviceID) || !runtimePolicy.AllowsAccessAt(observedAt) ||
		(!runtimePolicy.EnableRemoteAccess && authKind != "admin" && !localPeer) {
		return PlaySession{}, true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return PlaySession{}, false, nil
	}
	access.userID, access.administrator = owner.UserID, isAdmin
	if isAdmin {
		access.all = true
	}
	if !access.canPlay {
		return PlaySession{}, true, ErrForbidden
	}
	if !access.hasUnrestrictedContentPolicy() {
		return PlaySession{}, false, nil
	}
	if !access.all && !slices.Contains(access.folders, itemLibraryID) {
		return PlaySession{}, true, ErrNotFound
	}
	if _, err := sourceForItem(session.ItemID, session.MediaSourceID); err != nil {
		return PlaySession{}, true, err
	}
	session.live = session.ExpiresAt.After(observedAt)
	if session.State == "Stopped" || session.State == "Expired" || !session.live {
		return PlaySession{}, true, ErrNotFound
	}
	session.UserID = *userID
	session.PlayerState, err = decodePlayerState(rawPlayerState)
	if err != nil {
		return PlaySession{}, true, err
	}
	return session, true, nil
}

// tryCoalescedTimeUpdateFastPath executes steady-state Progress (TimeUpdate)
// heartbeats—both coalesced (<15s delta, same resume bucket) and steady-state
// user_item_data flushes (>=15s or resume-bucket crossing with no track
// selection update)—in one atomic cached SQL statement. Canonical lock order
// (user_item_data -> play_sessions) is preserved via lock_ud -> upd_play ->
// upd_ud, and expires_at is refreshed only below a 25-minute floor so
// play_sessions updates stay HOT. Any non-standard policy, revoked/expired
// credential, non-Playing state, or track selection change returns
// (handled=false, err=nil) so the caller falls back transparently to the full
// transactional reportPlaybackAttempt path.
func (s *Store) tryCoalescedTimeUpdateFastPath(ctx context.Context, owner PlaybackOwner, report PlaybackReport, playerStatePatch []byte) (PlaySession, UserData, bool, error) {
	if s.closing.Load() {
		return PlaySession{}, UserData{}, false, ErrUnavailable
	}
	var audioIdx, subIdx *int
	if report.PlayerState != nil {
		audioIdx = report.PlayerState.AudioStreamIndex
		subIdx = report.PlayerState.SubtitleStreamIndex
	}
	notifID := notificationjournal.NewID()
	var session PlaySession
	var rawPlayerState []byte
	var userID, applicationClientID *string
	var coalesced, notifRecorded bool
	var commitMode string
	var data UserData
	var row pgx.Row
	if usePoolCachedStatement(s.pool) {
		row = s.pool.QueryRow(ctx, coalescedTimeUpdateFastPathSQL, pgx.QueryExecModeCacheStatement,
			owner.UserID, owner.SessionID, owner.DeviceID,
			report.PlaySessionID, report.ItemID, report.MediaSourceID,
			report.PositionTicks, identity.IsLocalPeer(owner.PeerIP),
			audioIdx, subIdx, report.PlayerState != nil, playerStatePatch, notifID,
		)
	} else {
		row = s.pool.QueryRow(ctx, coalescedTimeUpdateFastPathSQL,
			owner.UserID, owner.SessionID, owner.DeviceID,
			report.PlaySessionID, report.ItemID, report.MediaSourceID,
			report.PositionTicks, identity.IsLocalPeer(owner.PeerIP),
			audioIdx, subIdx, report.PlayerState != nil, playerStatePatch, notifID,
		)
	}
	err := row.Scan(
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
	if errors.Is(err, pgx.ErrNoRows) {
		return PlaySession{}, UserData{}, false, nil
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "P0001" &&
			(pgErr.Message == "notification_source_capacity" || pgErr.Message == "notification_source_scope_required") {
			return PlaySession{}, UserData{}, true, notificationjournal.ErrCapacity
		}
		return PlaySession{}, UserData{}, false, fmt.Errorf("persist playback report: %w", err)
	}
	if session.PlaybackRevision < 0 {
		return PlaySession{}, UserData{}, false, fmt.Errorf("%w: playback revision is invalid", ErrUnavailable)
	}
	session.ApplicationKey = userID == nil
	if userID != nil {
		session.UserID = *userID
	}
	if session.ApplicationKey != (applicationClientID != nil) {
		return PlaySession{}, UserData{}, false, fmt.Errorf("%w: playback credential and client scopes are inconsistent", ErrUnavailable)
	}
	if applicationClientID != nil {
		session.ApplicationClientID = *applicationClientID
	}
	session.PlayerState, err = decodePlayerState(rawPlayerState)
	if err != nil {
		return PlaySession{}, UserData{}, false, err
	}
	if data.LastPlayedDate != nil {
		utc := data.LastPlayedDate.UTC()
		data.LastPlayedDate = &utc
	}
	session.CoalescedUserData = coalesced
	return session, data, true, nil
}

// ReportTokenTimeUpdateFastPath authenticates an ordinary Emby token and
// persists a steady-state Progress (TimeUpdate) heartbeat in one atomic cached
// SQL round-trip. Pure coalesced (<15s) updates commit asynchronously via
// transaction-local synchronous_commit=off while >=15s user_item_data flushes
// retain full synchronous WAL durability. Any non-standard policy, expired or
// due-for-touch credential, application key, track selection change, or error
// condition returns (handled=false, err=nil) so the caller falls back cleanly
// to standard requireEmby + ReportPlayback.
func (s *Store) ReportTokenTimeUpdateFastPath(ctx context.Context, tokenDigest [32]byte, peerIP, sessionID string, report PlaybackReport) (PlaySession, UserData, []byte, bool, error) {
	if s == nil || s.pool == nil || sessionID != "" || report.PlaySessionID == "" || report.ItemID == "" ||
		!validClientPlaybackReference(report.PlaySessionID) {
		return PlaySession{}, UserData{}, nil, false, nil
	}
	if report.PositionTicks != nil && *report.PositionTicks < 0 {
		return PlaySession{}, UserData{}, nil, false, nil
	}
	if playbackReportPaused("Progress", report.EventName, report.IsPaused) {
		return PlaySession{}, UserData{}, nil, false, nil
	}
	var audioIdx, subIdx *int
	if report.PlayerState != nil {
		audioIdx = report.PlayerState.AudioStreamIndex
		subIdx = report.PlayerState.SubtitleStreamIndex
	}
	hasTrack := audioIdx != nil || subIdx != nil
	playerStatePatch, err := encodePlayerStateUpdate(report.PlayerState)
	if err != nil {
		return PlaySession{}, UserData{}, nil, false, nil
	}
	if s.closing.Load() {
		return PlaySession{}, UserData{}, nil, false, ErrUnavailable
	}
	sourceID := report.MediaSourceID
	if sourceID == "" {
		sourceID = "mediasource_" + report.ItemID
	}
	hasPatch := report.PlayerState != nil && len(playerStatePatch) > 2
	patchStr := ""
	var patchPtr *string
	if hasPatch {
		patchStr = string(playerStatePatch)
		patchPtr = &patchStr
	}
	localPeer := identity.IsLocalPeer(peerIP)
	var querySQL string
	switch {
	case localPeer && !hasPatch:
		querySQL = tokenTimeUpdateLocalNoPatchSQL
	case localPeer && hasPatch:
		querySQL = tokenTimeUpdateLocalPatchSQL
	case !localPeer && !hasPatch:
		querySQL = tokenTimeUpdateRemoteNoPatchSQL
	default:
		querySQL = tokenTimeUpdateRemotePatchSQL
	}
	hotKey := timeUpdateHotKey{
		tokenDigest:   tokenDigest,
		localPeer:     localPeer,
		playSessionID: report.PlaySessionID,
		itemID:        report.ItemID,
		sourceID:      sourceID,
	}
	notifID := notificationjournal.NewID()
	if entry, ok := s.timeUpdateHot.get(hotKey); ok {
		if entry.sessionExpiresAt.IsZero() || time.Now().Add(time.Second).Before(entry.sessionExpiresAt) {
			samePatch := !hasPatch
			if hasPatch {
				if prev := entry.lastPlayerState.Load(); prev != nil && *prev == patchStr {
					samePatch = true
				}
			}
			// Route into the two-lane group-commit batcher whenever no player_state
			// mutation is expected (no patch, repeated identical patch, or track
			// selection heartbeats verified authoritatively via p.player_state @> patch).
			if samePatch || hasTrack {
				nowNano := time.Now().UnixNano()
				playExpNano := entry.playExpiresAtNano.Load()
				omitExpiry := playExpNano > 0 && time.Duration(playExpNano-nowNano) > timeUpdateExpiryFloorGuard+time.Minute
				reqItem := &timeUpdateBatchItem{
					ctx:           ctx,
					playSessionID: report.PlaySessionID,
					itemID:        report.ItemID,
					sourceID:      sourceID,
					positionTicks: report.PositionTicks,
					notifID:       notifID,
					entry:         entry,
					omitExpiry:    omitExpiry,
					patch:         patchPtr,
					audioIdx:      audioIdx,
					subIdx:        subIdx,
				}
				var session PlaySession
				var data UserData
				var hitErr error
				if predictTimeUpdateFlush(entry.lastFlushedPos.Load(), entry.durationTicks, report.PositionTicks) {
					session, data, hitErr = s.timeUpdateFlushed.submit(ctx, s.pool, reqItem, timeUpdateFlushedLinger)
				} else {
					session, data, hitErr = s.timeUpdateCoalesced.submit(ctx, s.pool, reqItem, timeUpdateCoalescedLinger)
				}
				if hitErr == nil {
					if !session.ExpiresAt.IsZero() {
						entry.playExpiresAtNano.Store(session.ExpiresAt.UnixNano())
					}
					entry.lastFlushedPos.Store(data.PlaybackPositionTicks)
					if hasPatch && !samePatch {
						pCopy := patchStr
						entry.lastPlayerState.Store(&pCopy)
					}
					touchDue := false
					prev := entry.lastTouchedNano.Load()
					if prev == 0 || nowNano-prev >= int64(15*time.Second) {
						if entry.lastTouchedNano.CompareAndSwap(prev, nowNano) {
							touchDue = true
						}
					}
					session.SessionTouchDue = touchDue
					return session, data, entry.userPolicy, true, nil
				}
				if errors.Is(hitErr, notificationjournal.ErrCapacity) {
					return PlaySession{}, UserData{}, nil, true, notificationjournal.ErrCapacity
				}
				if !errors.Is(hitErr, pgx.ErrNoRows) {
					if ctx.Err() != nil {
						return PlaySession{}, UserData{}, nil, false, ctx.Err()
					}
					return PlaySession{}, UserData{}, nil, false, fmt.Errorf("persist playback report: %w", hitErr)
				}
				s.timeUpdateHot.delete(hotKey)
			} else {
				hitSQL := tokenTimeUpdateEpochHitPatchSQL
				hitArgs := []any{
					report.PlaySessionID, report.ItemID, sourceID, report.PositionTicks, notifID,
					entry.authEpoch, entry.userID, entry.authSessionID, entry.deviceID, entry.durationTicks, entry.catalogEpoch,
					playerStatePatch,
				}
				var session PlaySession
				var rawPlayerState []byte
				var userID, applicationClientID *string
				var coalesced, notifRecorded bool
				var commitMode string
				var data UserData
				hitErr := poolQueryRowCached(ctx, s.pool, hitSQL, hitArgs...).Scan(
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
				if hitErr == nil {
					session, data, err = finalizeTimeUpdateEpochHitRow(session, data, rawPlayerState, userID, applicationClientID, coalesced)
					if err != nil {
						return PlaySession{}, UserData{}, nil, false, err
					}
					if !session.ExpiresAt.IsZero() {
						entry.playExpiresAtNano.Store(session.ExpiresAt.UnixNano())
					}
					entry.lastFlushedPos.Store(data.PlaybackPositionTicks)
					pCopy := patchStr
					entry.lastPlayerState.Store(&pCopy)
					touchDue := false
					nowNano := time.Now().UnixNano()
					prev := entry.lastTouchedNano.Load()
					if prev == 0 || nowNano-prev >= int64(15*time.Second) {
						if entry.lastTouchedNano.CompareAndSwap(prev, nowNano) {
							touchDue = true
						}
					}
					session.SessionTouchDue = touchDue
					return session, data, entry.userPolicy, true, nil
				}
				if !errors.Is(hitErr, pgx.ErrNoRows) {
					var pgErr *pgconn.PgError
					if errors.As(hitErr, &pgErr) && pgErr.Code == "P0001" &&
						(pgErr.Message == "notification_source_capacity" || pgErr.Message == "notification_source_scope_required") {
						return PlaySession{}, UserData{}, nil, true, notificationjournal.ErrCapacity
					}
					return PlaySession{}, UserData{}, nil, false, fmt.Errorf("persist playback report: %w", hitErr)
				}
				// Epoch changed or session state no longer matches; evict and run full query.
				s.timeUpdateHot.delete(hotKey)
			}
		} else {
			s.timeUpdateHot.delete(hotKey)
		}
	}

	args := make([]any, 0, 9)
	args = append(args, tokenDigest[:], report.PlaySessionID, report.ItemID, sourceID, report.PositionTicks, notifID)
	if hasPatch {
		args = append(args, playerStatePatch, audioIdx, subIdx)
	}
	var session PlaySession
	var rawPlayerState, userPolicy []byte
	var userID, applicationClientID *string
	var coalesced, touchDue, cleanSnapshot, notifRecorded bool
	var authExpiresAt, authLastSeenAt *time.Time
	var preAuth, preCat, postAuth, postCat int64
	var currentMediaStamp string
	var commitMode string
	var data UserData
	row := poolQueryRowCached(ctx, s.pool, querySQL, args...)
	err = row.Scan(
		&session.ID, &userID, &session.AuthSessionID, &session.DeviceID,
		&session.ItemID, &session.MediaSourceID, &session.State,
		&session.PositionTicks, &session.DurationTicks, &session.CreatedAt,
		&session.UpdatedAt, &session.ExpiresAt, &session.StartedAt, &session.StoppedAt,
		&rawPlayerState, &session.counted, &session.live, &applicationClientID,
		&session.clientCorrelated, &session.IsDynamic, &session.PlaybackRevision,
		&userPolicy,
		&coalesced,
		&touchDue,
		&authExpiresAt,
		&authLastSeenAt,
		&preAuth, &preCat, &postAuth, &postCat, &cleanSnapshot,
		&currentMediaStamp,
		&data.ItemID, &data.PlaybackPositionTicks, &data.PlayCount, &data.IsFavorite,
		&data.Played, &data.LastPlayedDate, &data.Rating, &data.Likes, &data.HideFromResume,
		&notifRecorded, &commitMode,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlaySession{}, UserData{}, nil, false, nil
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "P0001" &&
			(pgErr.Message == "notification_source_capacity" || pgErr.Message == "notification_source_scope_required") {
			return PlaySession{}, UserData{}, nil, true, notificationjournal.ErrCapacity
		}
		return PlaySession{}, UserData{}, nil, false, fmt.Errorf("persist playback report: %w", err)
	}
	if session.PlaybackRevision < 0 {
		return PlaySession{}, UserData{}, nil, false, fmt.Errorf("%w: playback revision is invalid", ErrUnavailable)
	}
	session.ApplicationKey = userID == nil
	if userID != nil {
		session.UserID = *userID
	}
	if session.ApplicationKey != (applicationClientID != nil) {
		return PlaySession{}, UserData{}, nil, false, fmt.Errorf("%w: playback credential and client scopes are inconsistent", ErrUnavailable)
	}
	if applicationClientID != nil {
		session.ApplicationClientID = *applicationClientID
	}
	session.PlayerState, err = decodePlayerState(rawPlayerState)
	if err != nil {
		return PlaySession{}, UserData{}, nil, false, err
	}
	if data.LastPlayedDate != nil {
		utc := data.LastPlayedDate.UTC()
		data.LastPlayedDate = &utc
	}
	if cleanSnapshot && preAuth == postAuth && preCat == postCat && userID != nil {
		entry := &timeUpdateHotEntry{
			authEpoch:     postAuth,
			catalogEpoch:  postCat,
			userID:        *userID,
			authSessionID: session.AuthSessionID,
			deviceID:      session.DeviceID,
			userPolicy:    slices.Clone(userPolicy),
			durationTicks: session.DurationTicks,
			mediaStamp:    currentMediaStamp,
		}
		if hasPatch {
			pCopy := patchStr
			entry.lastPlayerState.Store(&pCopy)
		}
		if authExpiresAt != nil {
			entry.sessionExpiresAt = *authExpiresAt
		}
		if !session.ExpiresAt.IsZero() {
			entry.playExpiresAtNano.Store(session.ExpiresAt.UnixNano())
		}
		entry.lastFlushedPos.Store(data.PlaybackPositionTicks)
		if touchDue {
			entry.lastTouchedNano.Store(time.Now().UnixNano())
		} else if authLastSeenAt != nil {
			entry.lastTouchedNano.Store(authLastSeenAt.UnixNano())
		}
		s.timeUpdateHot.put(hotKey, entry)
	}
	session.CoalescedUserData = coalesced
	session.SessionTouchDue = touchDue
	return session, data, userPolicy, true, nil
}
