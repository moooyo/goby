package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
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

// ClientSessionTouch identifies one Emby session whose advisory presence
// timestamp is due for refresh.
type ClientSessionTouch struct {
	Principal Principal
	PeerIP    string
}

const touchEmbySessionsBatchSQL = `WITH reqs AS MATERIALIZED (
	SELECT *
	FROM unnest(
		$1::text[],
		$2::text[],
		$3::jsonb[],
		$4::text[],
		$5::boolean[],
		$6::text[]
	) AS r(user_id, session_id, policy, device_id, local_peer, peer_ip)
), lock_user AS MATERIALIZED (
	SELECT u.id
	FROM (SELECT DISTINCT user_id, policy FROM reqs ORDER BY user_id) r
	JOIN LATERAL (
		SELECT u.id
		FROM users u
		WHERE u.id = r.user_id
			AND NOT u.is_disabled
			AND u.policy = r.policy
		FOR SHARE
	) u ON true
), lock_sess AS MATERIALIZED (
	SELECT s.id, s.user_id, s.device_registry_id, s.device_name, s.client_name, s.client_version, s.last_seen_at, r.peer_ip
	FROM (
		SELECT r.session_id, r.user_id, r.device_id, r.local_peer, r.peer_ip
		FROM reqs r
		JOIN lock_user lu ON lu.id = r.user_id
		ORDER BY r.session_id
	) r
	JOIN LATERAL (
		SELECT s.id, s.user_id, s.device_registry_id, s.device_name, s.client_name, s.client_version, s.last_seen_at
		FROM sessions s
		WHERE s.id = r.session_id
			AND s.user_id = r.user_id
			AND s.kind = 'emby'
			AND s.device_id = r.device_id
			AND s.revoked_at IS NULL
			AND s.expires_at > clock_timestamp() + interval '60 seconds'
			AND (r.local_peer OR NOT s.local_auth)
		FOR UPDATE
	) s ON true
), upd_sess AS MATERIALIZED (
	UPDATE sessions s
	SET last_seen_at = GREATEST(s.last_seen_at, clock_timestamp())
	FROM lock_sess ls
	WHERE s.id = ls.id
		AND s.last_seen_at <= clock_timestamp() - ($7::bigint * interval '1 second')
	RETURNING s.id, s.user_id, s.last_seen_at
), upd_dev AS MATERIALIZED (
	UPDATE devices d
	SET reported_name = ls.device_name,
		app_name = ls.client_name,
		app_version = ls.client_version,
		last_user_id = ls.user_id,
		ip_address = CASE WHEN ls.peer_ip <> '' THEN ls.peer_ip ELSE d.ip_address END,
		last_seen_at = GREATEST(d.last_seen_at, clock_timestamp())
	FROM (
		SELECT DISTINCT ON (device_registry_id)
			device_registry_id, device_name, client_name, client_version, user_id, peer_ip
		FROM lock_sess
		WHERE device_registry_id IS NOT NULL AND device_registry_id > 1
		ORDER BY device_registry_id, id
	) ls
	WHERE d.id = ls.device_registry_id
		AND d.deleted_at IS NULL
		AND (d.reported_name IS DISTINCT FROM ls.device_name
			OR d.app_name IS DISTINCT FROM ls.client_name
			OR d.app_version IS DISTINCT FROM ls.client_version
			OR d.last_user_id IS DISTINCT FROM ls.user_id
			OR (ls.peer_ip <> '' AND d.ip_address IS DISTINCT FROM ls.peer_ip)
			OR d.last_seen_at <= clock_timestamp() - ($7::bigint * interval '1 second'))
	RETURNING d.id
), upd_act AS MATERIALIZED (
	INSERT INTO user_activity(user_id, last_activity_at)
	SELECT user_id, MAX(activity_at)
	FROM (
		SELECT ls.user_id, COALESCE(us.last_seen_at, ls.last_seen_at) AS activity_at
		FROM lock_sess ls
		LEFT JOIN upd_sess us ON us.id = ls.id
	) a
	GROUP BY user_id
	ORDER BY user_id
	ON CONFLICT(user_id) DO UPDATE SET
		last_activity_at = GREATEST(user_activity.last_activity_at, EXCLUDED.last_activity_at)
	WHERE user_activity.last_activity_at IS NULL
		OR user_activity.last_activity_at < EXCLUDED.last_activity_at
	RETURNING user_id
), async_commit AS MATERIALIZED (
	SELECT set_config('synchronous_commit', 'off', true) AS mode
	WHERE EXISTS (SELECT 1 FROM lock_sess)
)
SELECT count(*), COALESCE((SELECT mode FROM async_commit), 'on')
FROM lock_sess`

// TouchClientSessionsBatch refreshes advisory presence timestamps for multiple
// Emby sessions in one deterministic-lock-order UNNEST statement using
// transaction-local synchronous_commit=off. Non-fast-path principals fall back
// transparently to TouchClientSessionFromAddress.
func (s *Store) TouchClientSessionsBatch(ctx context.Context, items []ClientSessionTouch) error {
	if s == nil || s.pool == nil || len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		return s.TouchClientSessionFromAddress(ctx, items[0].Principal, items[0].PeerIP)
	}
	n := len(items)
	userIDs := make([]string, 0, n)
	sessionIDs := make([]string, 0, n)
	policies := make([][]byte, 0, n)
	deviceIDs := make([]string, 0, n)
	localPeers := make([]bool, 0, n)
	peerIPs := make([]string, 0, n)
	var fallback []ClientSessionTouch

	seen := make(map[string]struct{}, n)
	for _, item := range items {
		p := item.Principal
		if p.SessionID == "" {
			continue
		}
		if _, dup := seen[p.SessionID]; dup {
			continue
		}
		seen[p.SessionID] = struct{}{}
		if validateDevicePeer(item.PeerIP) != nil || p.IsApplicationKey() || p.Kind != "emby" || p.ApplicationKeyID != 0 ||
			p.ClientSessionID != "" || p.User.ID == "" || p.Client.DeviceID == "" || len(p.User.Policy) == 0 {
			fallback = append(fallback, item)
			continue
		}
		effectivePeer := p.PeerIP
		if item.PeerIP != "" {
			effectivePeer = item.PeerIP
		}
		localPeer := IsLocalPeer(effectivePeer)
		policy, lockedOut, err := parseRuntimePolicyCached(p.User.Policy)
		if err != nil || lockedOut || len(policy.AccessSchedules) != 0 ||
			!policy.AllowsDevice(p.Client.DeviceID) || (!policy.EnableRemoteAccess && !localPeer) {
			fallback = append(fallback, item)
			continue
		}
		userIDs = append(userIDs, p.User.ID)
		sessionIDs = append(sessionIDs, p.SessionID)
		policies = append(policies, []byte(p.User.Policy))
		deviceIDs = append(deviceIDs, p.Client.DeviceID)
		localPeers = append(localPeers, localPeer)
		peerIPs = append(peerIPs, item.PeerIP)
	}

	var firstErr error
	if len(sessionIDs) == 1 {
		// Single eligible session: use the existing single-row fast path.
		for _, item := range items {
			if item.Principal.SessionID == sessionIDs[0] {
				if err := s.TouchClientSessionFromAddress(ctx, item.Principal, item.PeerIP); err != nil {
					firstErr = err
				}
				break
			}
		}
	} else if len(sessionIDs) > 1 {
		intervalSec := int64(ClientSessionTouchInterval / time.Second)
		args := make([]any, 0, 8)
		if useIdentityCachedStatement(s.pool) {
			args = append(args, pgx.QueryExecModeCacheStatement)
		}
		args = append(args, userIDs, sessionIDs, policies, deviceIDs, localPeers, peerIPs, intervalSec)
		var count int64
		var mode string
		if err := s.pool.QueryRow(ctx, touchEmbySessionsBatchSQL, args...).Scan(&count, &mode); err != nil {
			firstErr = fmt.Errorf("record client session activity batch: %w", err)
		} else {
			now := time.Now()
			for _, sid := range sessionIDs {
				s.embyCache.markSessionTouched(sid, now)
			}
		}
	}
	for _, item := range fallback {
		if ctx.Err() != nil {
			break
		}
		_ = s.TouchClientSessionFromAddress(ctx, item.Principal, item.PeerIP)
	}
	return firstErr
}

// buildUpdateEmbyCapabilitiesFastPathSQL collapses standard Emby capability
// updates into one atomic CTE preserving the canonical lock order
// (users FOR SHARE -> sessions FOR UPDATE -> devices UPDATE -> user_activity UPSERT)
// while skipping redundant writes when capabilities and presence are unchanged.
func buildUpdateEmbyCapabilitiesFastPathSQL(localPeer bool) string {
	localAuthClause := "AND NOT s.local_auth"
	if localPeer {
		localAuthClause = ""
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
	SET client_capabilities = $6::jsonb,
		last_seen_at = CASE WHEN s.last_seen_at <= clock_timestamp() - ($3::bigint * interval '1 second')
			THEN GREATEST(s.last_seen_at, clock_timestamp()) ELSE s.last_seen_at END
	FROM lock_sess ls
	WHERE s.id = ls.id
		AND (s.client_capabilities IS DISTINCT FROM $6::jsonb
			OR s.last_seen_at <= clock_timestamp() - ($3::bigint * interval '1 second'))
	RETURNING s.id, s.user_id, s.last_seen_at
), upd_dev AS MATERIALIZED (
	UPDATE devices d
	SET reported_name = ls.device_name,
		app_name = ls.client_name,
		app_version = ls.client_version,
		last_user_id = ls.user_id,
		last_seen_at = GREATEST(d.last_seen_at, clock_timestamp())
	FROM lock_sess ls
	WHERE ls.device_registry_id = d.id
		AND d.id > 1
		AND d.deleted_at IS NULL
		AND (d.reported_name IS DISTINCT FROM ls.device_name
			OR d.app_name IS DISTINCT FROM ls.client_name
			OR d.app_version IS DISTINCT FROM ls.client_version
			OR d.last_user_id IS DISTINCT FROM ls.user_id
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
)
SELECT ls.id,
	(SELECT count(*) FROM upd_sess),
	(SELECT count(*) FROM upd_dev),
	(SELECT count(*) FROM upd_act)
FROM lock_sess ls`
}

var (
	updateEmbyCapsLocalSQL  = buildUpdateEmbyCapabilitiesFastPathSQL(true)
	updateEmbyCapsRemoteSQL = buildUpdateEmbyCapabilitiesFastPathSQL(false)
)

func (s *Store) tryUpdateEmbyCapabilitiesFastPath(ctx context.Context, principal Principal, targetSessionID string, encoded []byte) (bool, error) {
	if s == nil || s.pool == nil || principal.IsApplicationKey() || principal.Kind != "emby" ||
		principal.ApplicationKeyID != 0 || principal.ClientSessionID != "" ||
		principal.SessionID == "" || principal.User.ID == "" || principal.Client.DeviceID == "" ||
		len(principal.User.Policy) == 0 {
		return false, nil
	}
	if targetSessionID != "" && targetSessionID != principal.SessionID {
		return false, nil
	}
	localPeer := IsLocalPeer(principal.PeerIP)
	policy, lockedOut, err := parseRuntimePolicyCached(principal.User.Policy)
	if err != nil || lockedOut || len(policy.AccessSchedules) != 0 ||
		!policy.AllowsDevice(principal.Client.DeviceID) || (!policy.EnableRemoteAccess && !localPeer) {
		return false, nil
	}
	statement := updateEmbyCapsRemoteSQL
	if localPeer {
		statement = updateEmbyCapsLocalSQL
	}
	intervalSec := int64(ClientSessionTouchInterval / time.Second)
	args := make([]any, 0, 7)
	if useIdentityCachedStatement(s.pool) {
		args = append(args, pgx.QueryExecModeCacheStatement)
	}
	args = append(args, principal.User.ID, principal.SessionID, intervalSec, []byte(principal.User.Policy), principal.Client.DeviceID, encoded)
	var id string
	var sessCount, devCount, actCount int64
	err = s.pool.QueryRow(ctx, statement, args...).Scan(&id, &sessCount, &devCount, &actCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("update client capabilities: %w", err)
	}
	return true, nil
}

const (
	storedClientCapsCacheMaxEntries = 1024
	storedClientCapsCacheMaxBytes   = 8192
)

var (
	storedClientCapsCacheMu sync.RWMutex
	storedClientCapsCache   = make(map[string]ClientCapabilities)
)

func cloneClientCapabilities(src ClientCapabilities) ClientCapabilities {
	return ClientCapabilities{
		PlayableMediaTypes:   slices.Clone(src.PlayableMediaTypes),
		SupportedCommands:    slices.Clone(src.SupportedCommands),
		SupportsMediaControl: src.SupportsMediaControl,
		SupportsSync:         src.SupportsSync,
		DeviceProfile:        slices.Clone(src.DeviceProfile),
		IconURL:              src.IconURL,
		AppID:                src.AppID,
	}
}

func parseStoredClientCapabilitiesCached(encoded []byte) (ClientCapabilities, error) {
	if len(encoded) > 0 && len(encoded) <= storedClientCapsCacheMaxBytes {
		storedClientCapsCacheMu.RLock()
		cached, hit := storedClientCapsCache[string(encoded)]
		storedClientCapsCacheMu.RUnlock()
		if hit {
			return cloneClientCapabilities(cached), nil
		}
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, encoded); err != nil {
		return ClientCapabilities{}, err
	}
	parsed, err := ParseClientCapabilities(compact.Bytes())
	if err != nil {
		return ClientCapabilities{}, err
	}
	if len(encoded) > 0 && len(encoded) <= storedClientCapsCacheMaxBytes {
		stored := cloneClientCapabilities(parsed)
		key := string(encoded)
		storedClientCapsCacheMu.Lock()
		if len(storedClientCapsCache) >= storedClientCapsCacheMaxEntries {
			clear(storedClientCapsCache)
		}
		storedClientCapsCache[key] = stored
		storedClientCapsCacheMu.Unlock()
	}
	return parsed, nil
}
