package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// buildTouchEmbySessionFastPathSQL builds a monomorphic single-statement CTE
// that preserves the exact canonical lock order of TouchClientSessionFromAddress
// (users FOR SHARE -> sessions FOR UPDATE -> devices UPDATE -> user_activity UPSERT)
// while avoiding 10 extra serial round-trips and using transaction-local
// synchronous_commit=off for advisory 15-second presence timestamps.
func buildTouchEmbySessionFastPathSQL(localPeer, hasPeerIP bool) string {
	localAuthClause := "AND NOT s.local_auth"
	if localPeer {
		localAuthClause = ""
	}
	ipAssign := ""
	ipDiffClause := ""
	if hasPeerIP {
		ipAssign = "\n\t\tip_address = $6,"
		ipDiffClause = "\n\t\tOR d.ip_address IS DISTINCT FROM $6"
	}
	return `WITH lock_user AS MATERIALIZED (
	SELECT u.id
	FROM users u
	WHERE u.id = $1
		AND NOT u.is_disabled
		AND u.policy = $4::jsonb
	FOR SHARE
), lock_sess AS MATERIALIZED (
	SELECT s.id, s.user_id, s.device_registry_id, s.device_name, s.client_name, s.client_version, s.last_seen_at
	FROM lock_user lu
	JOIN sessions s ON s.id = $2 AND s.user_id = lu.id
	WHERE s.kind = 'emby'
		AND s.device_id = $5
		AND s.revoked_at IS NULL
		AND s.expires_at > clock_timestamp() + interval '60 seconds'
		` + localAuthClause + `
	FOR UPDATE OF s
), upd_sess AS MATERIALIZED (
	UPDATE sessions s
	SET last_seen_at = GREATEST(s.last_seen_at, clock_timestamp())
	FROM lock_sess ls
	WHERE s.id = ls.id
		AND s.last_seen_at <= clock_timestamp() - ($3::bigint * interval '1 second')
	RETURNING s.id, s.user_id, s.last_seen_at
), upd_dev AS MATERIALIZED (
	UPDATE devices d
	SET reported_name = ls.device_name,
		app_name = ls.client_name,
		app_version = ls.client_version,
		last_user_id = ls.user_id,` + ipAssign + `
		last_seen_at = GREATEST(d.last_seen_at, clock_timestamp())
	FROM lock_sess ls
	WHERE ls.device_registry_id = d.id
		AND d.id > 1
		AND d.deleted_at IS NULL
		AND (d.reported_name IS DISTINCT FROM ls.device_name
			OR d.app_name IS DISTINCT FROM ls.client_name
			OR d.app_version IS DISTINCT FROM ls.client_version
			OR d.last_user_id IS DISTINCT FROM ls.user_id` + ipDiffClause + `
			OR d.last_seen_at <= clock_timestamp() - ($3::bigint * interval '1 second'))
	RETURNING d.id
), upd_act AS MATERIALIZED (
	INSERT INTO user_activity(user_id, last_activity_at)
	SELECT ls.user_id, COALESCE(us.last_seen_at, ls.last_seen_at)
	FROM lock_sess ls
	LEFT JOIN upd_sess us ON true
	ON CONFLICT(user_id) DO UPDATE SET
		last_activity_at = GREATEST(user_activity.last_activity_at, EXCLUDED.last_activity_at)
	WHERE user_activity.last_activity_at IS NULL
		OR user_activity.last_activity_at < EXCLUDED.last_activity_at
	RETURNING user_id
), async_commit AS MATERIALIZED (
	SELECT set_config('synchronous_commit', 'off', true) AS mode
	FROM lock_sess
)
SELECT ls.id,
	(SELECT count(*) FROM upd_sess),
	(SELECT count(*) FROM upd_dev),
	(SELECT count(*) FROM upd_act),
	COALESCE((SELECT mode FROM async_commit), 'on')
FROM lock_sess ls`
}

var (
	touchEmbyLocalNoPeerSQL  = buildTouchEmbySessionFastPathSQL(true, false)
	touchEmbyLocalPeerSQL    = buildTouchEmbySessionFastPathSQL(true, true)
	touchEmbyRemoteNoPeerSQL = buildTouchEmbySessionFastPathSQL(false, false)
	touchEmbyRemotePeerSQL   = buildTouchEmbySessionFastPathSQL(false, true)
)

func (s *Store) tryTouchEmbySessionFastPath(ctx context.Context, principal Principal, peerIP string) (bool, error) {
	if s == nil || s.pool == nil || principal.IsApplicationKey() || principal.Kind != "emby" ||
		principal.ApplicationKeyID != 0 || principal.ClientSessionID != "" ||
		principal.SessionID == "" || principal.User.ID == "" || principal.Client.DeviceID == "" ||
		len(principal.User.Policy) == 0 {
		return false, nil
	}
	localPeer := IsLocalPeer(principal.PeerIP)
	policy, lockedOut, err := parseRuntimePolicyCached(principal.User.Policy)
	if err != nil || lockedOut || len(policy.AccessSchedules) != 0 ||
		!policy.AllowsDevice(principal.Client.DeviceID) || (!policy.EnableRemoteAccess && !localPeer) {
		return false, nil
	}
	hasPeerIP := peerIP != ""
	var statement string
	switch {
	case localPeer && !hasPeerIP:
		statement = touchEmbyLocalNoPeerSQL
	case localPeer && hasPeerIP:
		statement = touchEmbyLocalPeerSQL
	case !localPeer && !hasPeerIP:
		statement = touchEmbyRemoteNoPeerSQL
	default:
		statement = touchEmbyRemotePeerSQL
	}
	intervalSec := int64(ClientSessionTouchInterval / time.Second)
	args := make([]any, 0, 7)
	if useIdentityCachedStatement(s.pool) {
		args = append(args, pgx.QueryExecModeCacheStatement)
	}
	args = append(args, principal.User.ID, principal.SessionID, intervalSec, []byte(principal.User.Policy), principal.Client.DeviceID)
	if hasPeerIP {
		args = append(args, peerIP)
	}
	var id, mode string
	var sessCount, devCount, actCount int64
	err = s.pool.QueryRow(ctx, statement, args...).Scan(&id, &sessCount, &devCount, &actCount, &mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("record client session activity: %w", err)
	}
	return true, nil
}
