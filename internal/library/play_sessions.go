package library

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/notificationjournal"
)

type PlaybackOwner struct {
	UserID, SessionID, DeviceID string
	// PeerIP is the transport address retained from the authenticated principal.
	PeerIP              string
	ApplicationClientID string
	ApplicationKey      bool
}

type PlaySession struct {
	ID, UserID, AuthSessionID, DeviceID, ItemID, MediaSourceID, State string
	PositionTicks, DurationTicks                                      int64
	PlaybackRevision                                                  int64
	CreatedAt, UpdatedAt, ExpiresAt                                   time.Time
	StartedAt, StoppedAt                                              *time.Time
	PlayerState                                                       PlayerState
	ApplicationKey                                                    bool
	ApplicationClientID                                               string
	IsDynamic                                                         bool
	CoalescedUserData                                                 bool `json:"-"`
	SessionTouchDue                                                   bool `json:"-"`
	counted                                                           bool
	live                                                              bool
	clientCorrelated                                                  bool
}

const progressUserDataCoalesceTicks = 15 * media.TicksPerSecond

func playbackResumeBucket(position, duration int64) int {
	if duration < 120*media.TicksPerSecond || position <= 0 {
		return 0
	}
	minimum := duration/100*2 + (duration%100*2+99)/100
	completion := duration/100*90 + (duration%100*90+99)/100
	if position >= completion {
		return 2
	}
	if position >= minimum {
		return 1
	}
	return 0
}

func sameOptionalStreamIndex(reported, previous *int) bool {
	if reported == nil {
		return true
	}
	return previous != nil && *reported == *previous
}

func shouldCoalesceProgressUserData(event string, report PlaybackReport, previousSession PlaySession, nextState string, countNow bool, nextPosition, duration int64, data UserData) bool {
	if event != "Progress" || !strings.EqualFold(report.EventName, "TimeUpdate") {
		return false
	}
	if countNow || nextState != "Playing" || previousSession.State != "Playing" {
		return false
	}
	if report.PlayerState != nil && (!sameOptionalStreamIndex(report.PlayerState.AudioStreamIndex, previousSession.PlayerState.AudioStreamIndex) ||
		!sameOptionalStreamIndex(report.PlayerState.SubtitleStreamIndex, previousSession.PlayerState.SubtitleStreamIndex)) {
		return false
	}
	// Never coalesce across the 2% Resume entry or 90% completion thresholds so
	// an abrupt client disconnect still preserves accurate Resume visibility.
	if playbackResumeBucket(data.PlaybackPositionTicks, duration) != playbackResumeBucket(nextPosition, duration) {
		return false
	}
	delta := nextPosition - data.PlaybackPositionTicks
	if delta < 0 {
		delta = -delta
	}
	return delta < progressUserDataCoalesceTicks
}

// Event reports use database-lock processing order. Position may move backward for seeks;
// stopped sessions ignore all later events and cannot be revived by progress.
// Authentication identities and client-reported durations are not report fields.
type PlaybackReport struct {
	PlaySessionID, ItemID, MediaSourceID, Event string
	EventName                                   string
	PositionTicks                               *int64
	IsPaused                                    bool
	PlayerState                                 *PlayerStateUpdate
}

const playSessionColumns = `id, user_id, auth_session_id, device_id, item_id, media_source_id, state,
	position_ticks, duration_ticks, created_at, updated_at, expires_at, started_at, stopped_at, player_state, counted, expires_at > clock_timestamp(), application_client_id, client_correlated, is_dynamic, playback_revision`

func scanPlaySession(row rowScanner) (PlaySession, error) {
	var session PlaySession
	var rawPlayerState []byte
	var userID *string
	var applicationClientID *string
	err := row.Scan(&session.ID, &userID, &session.AuthSessionID, &session.DeviceID,
		&session.ItemID, &session.MediaSourceID, &session.State, &session.PositionTicks,
		&session.DurationTicks, &session.CreatedAt, &session.UpdatedAt, &session.ExpiresAt,
		&session.StartedAt, &session.StoppedAt, &rawPlayerState, &session.counted, &session.live, &applicationClientID, &session.clientCorrelated, &session.IsDynamic, &session.PlaybackRevision)
	if err != nil {
		return session, err
	}
	if session.PlaybackRevision < 0 {
		return PlaySession{}, fmt.Errorf("%w: playback revision is invalid", ErrUnavailable)
	}
	// Callers establish the credential kind before reading a playback owner.
	session.ApplicationKey = userID == nil
	if userID != nil {
		session.UserID = *userID
	}
	if session.ApplicationKey != (applicationClientID != nil) {
		return PlaySession{}, fmt.Errorf("%w: playback credential and client scopes are inconsistent", ErrUnavailable)
	}
	if applicationClientID != nil {
		session.ApplicationClientID = *applicationClientID
	}
	session.PlayerState, err = decodePlayerState(rawPlayerState)
	if err != nil {
		return PlaySession{}, err
	}
	return session, nil
}

func validPlaybackOwner(owner PlaybackOwner) bool {
	if owner.ApplicationKey && owner.UserID != "" || !owner.ApplicationKey && strings.TrimSpace(owner.UserID) == "" {
		return false
	}
	if !owner.ApplicationKey && owner.ApplicationClientID != "" {
		return false
	}
	identifiers := []string{owner.SessionID}
	if owner.ApplicationKey {
		identifiers = append(identifiers, owner.ApplicationClientID)
	}
	for _, value := range identifiers {
		if strings.TrimSpace(value) == "" || len(value) > 256 || strings.ContainsRune(value, '\x00') || !utf8.ValidString(value) {
			return false
		}
	}
	return len(owner.UserID) <= 256 && !strings.ContainsRune(owner.UserID, '\x00') && utf8.ValidString(owner.UserID) &&
		len(owner.DeviceID) <= 256 && !strings.ContainsRune(owner.DeviceID, '\x00') && utf8.ValidString(owner.DeviceID)
}

func (s *Store) beginPlaybackWrite(ctx context.Context, owner PlaybackOwner) (pgx.Tx, libraryAccess, error) {
	if s == nil {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	return s.beginPlaybackWriteOnPool(ctx, owner, s.pool)
}

func (s *Store) beginPlaybackWriteOnPool(ctx context.Context, owner PlaybackOwner, pool *pgxpool.Pool) (pgx.Tx, libraryAccess, error) {
	if !validPlaybackOwner(owner) {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	if owner.ApplicationKey {
		subject := Subject{UserID: owner.UserID, ApplicationCredentialID: owner.SessionID}
		tx, access, err := s.beginStateWriteOnPool(ctx, subject, true, pool)
		if err != nil {
			return nil, libraryAccess{}, err
		}
		if err := checkPlaybackStateWrite(ctx, tx, owner, true); err != nil {
			rollback(tx)
			return nil, libraryAccess{}, err
		}
		return tx, access, nil
	}
	if s == nil || pool == nil {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	s.mu.Lock()
	closed := s.closed || s.closing.Load()
	s.mu.Unlock()
	if closed {
		return nil, libraryAccess{}, ErrUnavailable
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, libraryAccess{}, fmt.Errorf("begin user state update: %w", err)
	}
	// Preserve canonical lock order (users -> sessions) in one round-trip, then
	// validate both account policy and live session once against the post-lock snapshot.
	batch := &pgx.Batch{}
	batch.Queue("SELECT id FROM users WHERE id = $1 FOR SHARE", owner.UserID)
	batch.Queue("SELECT kind FROM sessions WHERE id = $1 AND user_id = $2 AND device_id = $3 AND kind IN ('emby', 'admin') FOR SHARE",
		owner.SessionID, owner.UserID, owner.DeviceID)
	results := tx.SendBatch(ctx, batch)
	var lockedUserID, kind string
	userErr := results.QueryRow().Scan(&lockedUserID)
	sessionErr := results.QueryRow().Scan(&kind)
	closeErr := results.Close()
	if userErr != nil && !errors.Is(userErr, pgx.ErrNoRows) {
		rollback(tx)
		return nil, libraryAccess{}, fmt.Errorf("lock user state accounts: %w", userErr)
	}
	if errors.Is(userErr, pgx.ErrNoRows) || errors.Is(sessionErr, pgx.ErrNoRows) {
		rollback(tx)
		return nil, libraryAccess{}, ErrForbidden
	}
	if sessionErr != nil {
		rollback(tx)
		return nil, libraryAccess{}, fmt.Errorf("authorize playback authentication session: %w", sessionErr)
	}
	if closeErr != nil {
		rollback(tx)
		return nil, libraryAccess{}, fmt.Errorf("complete playback authorization locks: %w", closeErr)
	}
	subject := Subject{
		UserID: owner.UserID,
		Actor: &identity.Principal{
			User:      identity.User{ID: owner.UserID},
			SessionID: owner.SessionID,
			Kind:      kind,
			PeerIP:    owner.PeerIP,
		},
	}
	access, err := checkSubjectStateWrite(ctx, tx, subject, true, false)
	if err != nil {
		rollback(tx)
		return nil, libraryAccess{}, err
	}
	return tx, access, nil
}

// Cleanup has its own short transaction and never locks user_item_data. This
// avoids reversing the report lock order (user data before a playback row).
// At most 256 terminal rows are deleted per call; active sessions are capped.
func (s *Store) cleanupPlayback(ctx context.Context, owner PlaybackOwner) error {
	tx, access, err := s.beginPlaybackWrite(ctx, owner)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if _, err := tx.Exec(ctx, `WITH expired AS (
		SELECT play.id FROM play_sessions play WHERE play.user_id IS NOT DISTINCT FROM NULLIF($1, '')
		AND (NOT $4::boolean OR (play.auth_session_id = $5 AND play.application_client_id = $6))
		AND play.state IN ('Prepared','Playing','Paused') AND (play.expires_at <= clock_timestamp() OR NOT EXISTS (
			SELECT 1 FROM sessions authentication LEFT JOIN users account ON account.id = authentication.user_id
			WHERE authentication.id = play.auth_session_id AND authentication.user_id IS NOT DISTINCT FROM play.user_id
			AND authentication.revoked_at IS NULL
			AND ((authentication.kind = 'application_key' AND play.user_id IS NULL
				AND EXISTS (SELECT 1 FROM application_keys application WHERE application.credential_id = authentication.id)
				AND EXISTS (SELECT 1 FROM application_key_clients client WHERE client.id = play.application_client_id
					AND client.credential_id = authentication.id AND client.device_id = play.device_id))
				OR (authentication.kind IN ('emby', 'admin') AND play.user_id IS NOT NULL AND play.application_client_id IS NULL
					AND authentication.device_id = play.device_id
					AND authentication.expires_at > clock_timestamp() AND NOT account.is_disabled
					AND (authentication.kind <> 'admin' OR account.is_administrator)))
		) OR NOT EXISTS (SELECT 1 FROM items i WHERE i.id = play.item_id
			AND ($2::boolean OR i.library_id = ANY($3::text[])) AND `+access.directSQL("i")+`))
		ORDER BY play.expires_at, play.id LIMIT 256 FOR UPDATE OF play SKIP LOCKED
	) UPDATE play_sessions SET state = 'Expired', stopped_at = COALESCE(stopped_at, clock_timestamp()), updated_at = clock_timestamp()
	WHERE id IN (SELECT id FROM expired)`, owner.UserID, access.all, access.folders, owner.ApplicationKey, owner.SessionID, owner.ApplicationClientID); err != nil {
		return fmt.Errorf("expire abandoned playback sessions: %w", err)
	}
	if _, err := tx.Exec(ctx, `WITH excess AS (
		SELECT id FROM play_sessions WHERE user_id IS NOT DISTINCT FROM NULLIF($1, '')
		AND (NOT $2::boolean OR (auth_session_id = $3 AND application_client_id = $4)) AND state IN ('Stopped','Expired')
		ORDER BY created_at DESC, id DESC OFFSET 256
	), removable AS (
		SELECT id FROM play_sessions WHERE user_id IS NOT DISTINCT FROM NULLIF($1, '')
		AND (NOT $2::boolean OR (auth_session_id = $3 AND application_client_id = $4)) AND state IN ('Stopped','Expired')
		AND (expires_at < clock_timestamp() - interval '7 days' OR id IN (SELECT id FROM excess))
		ORDER BY created_at, id LIMIT 256 FOR UPDATE SKIP LOCKED
	) DELETE FROM play_sessions WHERE id IN (SELECT id FROM removable)`, owner.UserID, owner.ApplicationKey, owner.SessionID, owner.ApplicationClientID); err != nil {
		return fmt.Errorf("prune old playback sessions: %w", err)
	}
	if err := pruneInactiveClientPlaybackReferences(ctx, tx, owner); err != nil {
		return err
	}
	return commitPlaybackWrite(ctx, tx, owner)
}

func sourceForItem(itemID, requested string) (string, error) {
	expected := media.SourceID(itemID)
	if requested != "" && requested != expected {
		return "", ErrNotFound
	}
	return expected, nil
}

func clampPosition(position, duration int64) int64 {
	if position > duration {
		return duration
	}
	return position
}

func readOwnedCanonicalPlaySession(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, id string, lock bool) (PlaySession, error) {
	lockClause := ""
	if lock {
		lockClause = " FOR UPDATE"
	}
	return readOwnedCanonicalPlaySessionWithLock(ctx, tx, owner, id, lockClause)
}

func readOwnedCanonicalPlaySessionWithLock(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, id, lockClause string) (PlaySession, error) {
	statement := "SELECT " + playSessionColumns + ` FROM play_sessions
		WHERE id = $1 AND user_id IS NOT DISTINCT FROM NULLIF($2, '') AND auth_session_id = $3 AND device_id = $4
		AND application_client_id IS NOT DISTINCT FROM NULLIF($5, '')`
	statement += lockClause
	session, err := scanPlaySession(tx.QueryRow(ctx, statement, id, owner.UserID, owner.SessionID, owner.DeviceID, owner.ApplicationClientID))
	if errors.Is(err, pgx.ErrNoRows) {
		return PlaySession{}, ErrNotFound
	}
	if err != nil {
		return PlaySession{}, fmt.Errorf("read owned playback session: %w", err)
	}
	return session, nil
}

func currentPlaySession(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, itemID, sourceID string, includeStopped bool) (PlaySession, error) {
	return currentPlaySessionWithLock(ctx, tx, owner, itemID, sourceID, includeStopped, true)
}

func currentPlaySessionWithLock(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, itemID, sourceID string, includeStopped, lock bool) (PlaySession, error) {
	filter := "AND state IN ('Prepared','Playing','Paused')"
	if includeStopped {
		filter = ""
	}
	order := "created_at DESC, id DESC"
	if includeStopped {
		order = "CASE WHEN state IN ('Prepared','Playing','Paused') THEN 0 ELSE 1 END, " + order
	}
	lockClause := ""
	if lock {
		lockClause = " FOR UPDATE"
	}
	var row pgx.Row
	if !owner.ApplicationKey && owner.UserID != "" && owner.ApplicationClientID == "" {
		// Ordinary user queries match play_sessions_current_source_idx directly
		// instead of falling back to BitmapAnd due to IS NOT DISTINCT FROM.
		row = tx.QueryRow(ctx, "SELECT "+playSessionColumns+` FROM play_sessions
			WHERE user_id = $1 AND auth_session_id = $2 AND device_id = $3 AND item_id = $4 AND media_source_id = $5
			AND application_client_id IS NULL
			AND NOT client_correlated `+
			filter+" ORDER BY "+order+" LIMIT 1"+lockClause, owner.UserID, owner.SessionID, owner.DeviceID, itemID, sourceID)
	} else {
		row = tx.QueryRow(ctx, "SELECT "+playSessionColumns+` FROM play_sessions
			WHERE user_id IS NOT DISTINCT FROM NULLIF($1, '') AND auth_session_id = $2 AND device_id = $3 AND item_id = $4 AND media_source_id = $5
			AND application_client_id IS NOT DISTINCT FROM NULLIF($6, '')
			AND NOT client_correlated `+
			filter+" ORDER BY "+order+" LIMIT 1"+lockClause, owner.UserID, owner.SessionID, owner.DeviceID, itemID, sourceID, owner.ApplicationClientID)
	}
	session, err := scanPlaySession(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlaySession{}, ErrNotFound
	}
	return session, err
}

func createPlaySession(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, item stateItem, sourceID string, data UserData) (PlaySession, error) {
	return createPlaybackSession(ctx, tx, owner, item, sourceID, data, false)
}

func createPlaybackSession(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, item stateItem, sourceID string, data UserData, correlated bool) (PlaySession, error) {
	var authCount, userCount int
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE auth_session_id = $2),
		count(*) FILTER (WHERE user_id = NULLIF($1, ''))
		FROM play_sessions WHERE (user_id = NULLIF($1, '') OR auth_session_id = $2)
		AND state IN ('Prepared','Playing','Paused') AND expires_at > clock_timestamp()`,
		owner.UserID, owner.SessionID).Scan(&authCount, &userCount); err != nil {
		return PlaySession{}, fmt.Errorf("check playback session capacity: %w", err)
	}
	if authCount >= 32 || userCount >= 128 {
		return PlaySession{}, ErrBusy
	}
	id, err := randomID()
	if err != nil {
		return PlaySession{}, err
	}
	// A purpose prefix makes it impossible to confuse this with an auth session.
	id = "play_" + id
	session, err := scanPlaySession(tx.QueryRow(ctx, `INSERT INTO play_sessions
		(id, user_id, auth_session_id, device_id, item_id, media_source_id, state, position_ticks, duration_ticks, expires_at, client_correlated, application_client_id)
		VALUES ($1,NULLIF($2,''),$3,$4,$5,$6,'Prepared',$7,$8,clock_timestamp() + interval '30 minutes',$9,NULLIF($10,'')) RETURNING `+playSessionColumns,
		id, owner.UserID, owner.SessionID, owner.DeviceID, item.id, sourceID, clampPosition(data.PlaybackPositionTicks, item.duration), item.duration, correlated, owner.ApplicationClientID))
	if err != nil {
		return PlaySession{}, fmt.Errorf("create playback session: %w", err)
	}
	return session, nil
}

func lockPlaybackCapacity(ctx context.Context, tx pgx.Tx, owner PlaybackOwner) error {
	// User quotas cover all of their credentials. Userless credentials have
	// independent buckets and never contend on an empty user identifier.
	capacityID := "user:" + owner.UserID
	if owner.ApplicationKey {
		capacityID = "credential:" + owner.SessionID
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(
		current_schema() || chr(31) || 'goby.playback.capacity' || chr(31) || $1, 0))`, capacityID)
	return err
}

func lockPlaybackUserData(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, itemID string) (UserData, error) {
	if owner.ApplicationKey {
		return UserData{}, nil
	}
	return lockUserData(ctx, tx, owner.UserID, itemID)
}

func playbackUserDataSnapshot(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, itemID string) (UserData, error) {
	if owner.ApplicationKey {
		return UserData{}, nil
	}
	data, err := scanUserData(tx.QueryRow(ctx, "SELECT "+userDataColumns+" FROM user_item_data WHERE user_id = $1 AND item_id = $2", owner.UserID, itemID))
	if errors.Is(err, pgx.ErrNoRows) {
		return UserData{ItemID: itemID}, nil
	}
	if err != nil {
		return UserData{}, fmt.Errorf("read playback user data snapshot: %w", err)
	}
	return data, nil
}

func activeOrNewPlayback(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, item stateItem, sourceID string, data UserData) (PlaySession, error) {
	session, _, err := activeOrNewPlaybackMode(ctx, tx, owner, item, sourceID, data, false)
	return session, err
}

func activeOrNewPlaybackMode(ctx context.Context, tx pgx.Tx, owner PlaybackOwner, item stateItem, sourceID string, data UserData, dynamic bool) (PlaySession, bool, error) {
	// Select by active state without an expiry predicate, then decide while the
	// row is locked. A deadline crossing between SQL statements cannot hide an
	// active-state row that still occupies the unique source key.
	session, err := currentPlaySession(ctx, tx, owner, item.id, sourceID, false)
	if err == nil && session.live {
		if session.IsDynamic != dynamic {
			return PlaySession{}, false, ErrSourceChanged
		}
		return session, false, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return PlaySession{}, false, err
	}
	if err == nil {
		if _, err := tx.Exec(ctx, `UPDATE play_sessions SET state = 'Expired',
			stopped_at = COALESCE(stopped_at, clock_timestamp()), updated_at = clock_timestamp() WHERE id = $1`, session.ID); err != nil {
			return PlaySession{}, false, err
		}
	}
	session, err = createPlaySession(ctx, tx, owner, item, sourceID, data)
	if err != nil || !dynamic {
		return session, err == nil, err
	}
	session, err = scanPlaySession(tx.QueryRow(ctx, `UPDATE play_sessions SET is_dynamic=true,
		position_ticks=0, duration_ticks=0 WHERE id=$1 RETURNING `+playSessionColumns, session.ID))
	return session, err == nil, err
}

func (s *Store) PreparePlayback(ctx context.Context, owner PlaybackOwner, itemID, mediaSourceID, currentPlaySessionID string) (PlaySession, error) {
	return s.preparePlayback(ctx, owner, itemID, mediaSourceID, currentPlaySessionID, false)
}

// PrepareDynamicPlayback is a server-owned source choice, never a request flag.
// It persists a separate stream clock and prevents reports from overwriting the
// catalog item's local-file watched state and resume position.
func (s *Store) PrepareDynamicPlayback(ctx context.Context, owner PlaybackOwner, itemID, mediaSourceID, currentPlaySessionID string) (PlaySession, error) {
	return s.preparePlaybackMode(ctx, owner, itemID, mediaSourceID, currentPlaySessionID, false, true)
}

func (s *Store) preparePlayback(ctx context.Context, owner PlaybackOwner, itemID, mediaSourceID, currentPlaySessionID string, createReference bool) (PlaySession, error) {
	return s.preparePlaybackMode(ctx, owner, itemID, mediaSourceID, currentPlaySessionID, createReference, false)
}

var playbackCleanupNeededSQL = `SELECT
	u.is_administrator, u.is_disabled, u.policy,
	(EXISTS(SELECT 1 FROM play_sessions p
		WHERE p.user_id = $1 AND p.state IN ('Prepared','Playing','Paused')
		AND (p.expires_at <= clock_timestamp()
			OR p.auth_session_id <> $2
			OR p.device_id <> $3
			OR p.application_client_id IS NOT NULL
			OR NOT EXISTS(SELECT 1 FROM items i WHERE i.id = p.item_id AND ` + directItemSQL("i") + `)))
	OR EXISTS(SELECT 1 FROM play_sessions p
		WHERE p.user_id = $1 AND p.state IN ('Stopped','Expired')
		AND p.expires_at < clock_timestamp() - interval '7 days')
	OR (SELECT count(*) FROM (SELECT 1 FROM play_sessions p
		WHERE p.user_id = $1 AND p.state IN ('Stopped','Expired') LIMIT 257) excess) > 256
	OR EXISTS(SELECT 1 FROM client_playback_references r
		WHERE r.user_id = $1 AND r.auth_session_id <> $2))
	FROM users u WHERE u.id = $1`

// cleanupPlaybackIfNeeded avoids opening a separate write transaction with
// FOR UPDATE SKIP LOCKED CTEs when a single read-only probe proves the owner
// has no expired/foreign/orphaned playback sessions, excess history, or stale
// client references to clean up.
func (s *Store) cleanupPlaybackIfNeeded(ctx context.Context, owner PlaybackOwner) error {
	if s != nil && s.pool != nil && !owner.ApplicationKey && validPlaybackOwner(owner) {
		var administrator, disabled, needed bool
		var policyRaw []byte
		var row pgx.Row
		if usePoolCachedStatement(s.pool) {
			row = s.pool.QueryRow(ctx, playbackCleanupNeededSQL, pgx.QueryExecModeCacheStatement, owner.UserID, owner.SessionID, owner.DeviceID)
		} else {
			row = s.pool.QueryRow(ctx, playbackCleanupNeededSQL, owner.UserID, owner.SessionID, owner.DeviceID)
		}
		if err := row.Scan(&administrator, &disabled, &policyRaw, &needed); err == nil && !disabled && !needed {
			if access, parseErr := parseLibraryPolicy(policyRaw); parseErr == nil {
				if administrator {
					access.all = true
				}
				p := access.policy
				if access.all && len(p.ExcludedSubFolders) == 0 && p.MaxParentalRating == nil &&
					len(p.BlockUnratedItems) == 0 && len(p.BlockedTags) == 0 && len(p.IncludeTags) == 0 {
					return nil
				}
			}
		}
	}
	return s.cleanupPlayback(ctx, owner)
}

const (
	lockPlaybackCapacitySQL = `SELECT pg_advisory_xact_lock(hashtextextended(
		current_schema() || chr(31) || 'goby.playback.capacity' || chr(31) || $1, 0))`
	refreshPreparedPlaySessionSQL = `UPDATE play_sessions SET updated_at = clock_timestamp(),
		expires_at = clock_timestamp() + interval '30 minutes',
		position_ticks = CASE WHEN state = 'Prepared' THEN LEAST(position_ticks, $2) ELSE position_ticks END,
		duration_ticks = CASE WHEN state = 'Prepared' THEN $2 ELSE duration_ticks END, is_dynamic = $3
		WHERE id = $1 RETURNING ` + playSessionColumns
)

func (s *Store) preparePlaybackMode(ctx context.Context, owner PlaybackOwner, itemID, mediaSourceID, currentPlaySessionID string, createReference, dynamic bool) (PlaySession, error) {
	if (currentPlaySessionID != "" || createReference) && !validClientPlaybackReference(currentPlaySessionID) {
		return PlaySession{}, ErrInvalidInput
	}
	if !owner.ApplicationKey && !createReference && !dynamic && currentPlaySessionID == "" && validPlaybackOwner(owner) {
		if session, handled, err := s.tryRefreshPreparedPlaybackFastPath(ctx, owner, itemID, mediaSourceID); err != nil {
			return PlaySession{}, err
		} else if handled {
			return session, nil
		}
		if session, handled, err := s.tryCreatePreparedPlaybackFastPath(ctx, owner, itemID, mediaSourceID); err != nil {
			return PlaySession{}, err
		} else if handled {
			return session, nil
		}
	}
	if err := s.cleanupPlaybackIfNeeded(ctx, owner); err != nil {
		return PlaySession{}, err
	}
	tx, access, err := s.beginPlaybackWrite(ctx, owner)
	if err != nil {
		return PlaySession{}, err
	}
	defer rollback(tx)
	cacheStmt := usePoolCachedStatement(s.pool)
	if createReference {
		if err := requireCorrelatedPlaybackAuthentication(ctx, tx, owner); err != nil {
			return PlaySession{}, err
		}
	}
	item, err := lockStateItem(ctx, tx, access, itemID, true)
	if err != nil {
		return PlaySession{}, err
	}
	sourceID, err := sourceForItem(itemID, mediaSourceID)
	if err != nil {
		return PlaySession{}, err
	}
	if err := lockPlaybackCapacityCached(ctx, tx, cacheStmt, owner); err != nil {
		return PlaySession{}, fmt.Errorf("lock playback session capacity: %w", err)
	}
	data := UserData{ItemID: itemID}
	if !dynamic {
		data, err = lockPlaybackUserData(ctx, tx, owner, itemID)
		if err != nil {
			return PlaySession{}, err
		}
	}
	var session PlaySession
	var freshlyCreated bool
	if currentPlaySessionID != "" {
		session, err = readOwnedPlaySession(ctx, tx, owner, currentPlaySessionID, true)
		if errors.Is(err, ErrNotFound) && createReference && !strings.HasPrefix(currentPlaySessionID, "play_") {
			// A missing alias and a retained tombstone are different states. Only
			// the missing alias may reserve a new, independently counted play.
			_, exists, lookupErr := lookupClientPlaybackReference(ctx, tx, owner, currentPlaySessionID)
			if lookupErr != nil {
				return PlaySession{}, lookupErr
			}
			if !exists {
				session, err = createCorrelatedPlayback(ctx, tx, owner, item, sourceID, data, currentPlaySessionID)
				freshlyCreated = err == nil && !dynamic
			}
		}
		if err != nil || session.ItemID != itemID || session.MediaSourceID != sourceID || session.State == "Stopped" || session.State == "Expired" || !session.live {
			if err != nil {
				return PlaySession{}, err
			}
			return PlaySession{}, ErrNotFound
		}
	} else {
		session, freshlyCreated, err = activeOrNewPlaybackMode(ctx, tx, owner, item, sourceID, data, dynamic)
		if err != nil {
			return PlaySession{}, err
		}
	}
	if session.IsDynamic != dynamic {
		return PlaySession{}, ErrSourceChanged
	}
	duration := item.duration
	if dynamic {
		duration = 0
	}
	if !freshlyCreated {
		session, err = scanPlaySession(txQueryRowCached(ctx, tx, cacheStmt, refreshPreparedPlaySessionSQL, session.ID, duration, dynamic))
		if err != nil {
			return PlaySession{}, fmt.Errorf("refresh prepared playback session: %w", err)
		}
	}
	if err := commitPlaybackWrite(ctx, tx, owner); err != nil {
		return PlaySession{}, fmt.Errorf("commit prepared playback session: %w", err)
	}
	return session, nil
}

func lockPlaybackCapacityCached(ctx context.Context, tx pgx.Tx, cacheStmt bool, owner PlaybackOwner) error {
	capacityID := "user:" + owner.UserID
	if owner.ApplicationKey {
		capacityID = "credential:" + owner.SessionID
	}
	_, err := txExecCached(ctx, tx, cacheStmt, lockPlaybackCapacitySQL, capacityID)
	return err
}

// GetPlaybackSession authorizes operations that require a live prepared or
// active session, such as future conversion jobs. Original-file reads use
// current token, account, library, and source authorization independently of
// playback state. Terminal sessions still accept idempotent event reports.
func (s *Store) GetPlaybackSession(ctx context.Context, owner PlaybackOwner, id string) (PlaySession, error) {
	return s.getPlaybackSessionAdmitted(ctx, owner, id, nil)
}

// GetPlaybackSessionAdmitted retains the existing fresh session authorization
// and also mints a memory-only cancellation lifetime before final commit. A
// failed final check/commit calls cleanup and returns no usable snapshot.
func (s *Store) GetPlaybackSessionAdmitted(ctx context.Context, owner PlaybackOwner, id string, admission PlaybackSessionAdmission) (PlaySession, error) {
	return s.getPlaybackSessionAdmitted(ctx, owner, id, admission)
}

func (s *Store) getPlaybackSessionAdmitted(ctx context.Context, owner PlaybackOwner, id string, admission PlaybackSessionAdmission) (PlaySession, error) {
	if s == nil || !validPlaybackOwner(owner) {
		return PlaySession{}, ErrInvalidInput
	}
	if admission == nil && !owner.ApplicationKey {
		if session, handled, err := s.tryGetPlaybackSessionSingleQuery(ctx, owner, id); handled {
			return session, err
		}
	}
	pool, err := s.playbackReadPool(ctx)
	if err != nil {
		return PlaySession{}, err
	}
	tx, access, err := s.beginPlaybackWriteOnPool(ctx, owner, pool)
	if err != nil {
		return PlaySession{}, err
	}
	defer rollback(tx)
	session, err := readOwnedPlaySession(ctx, tx, owner, id, false)
	if err != nil {
		return PlaySession{}, err
	}
	if _, err := lockStateItem(ctx, tx, access, session.ItemID, true); err != nil {
		return PlaySession{}, err
	}
	// Validation never changes a playback row. Compatible SHARE locks let
	// segment requests overlap while reports retain exclusive ownership. The
	// canonical ID has already been resolved under the credential/client locks.
	if _, err := readOwnedCanonicalPlaySessionWithLock(ctx, tx, owner, session.ID, " FOR SHARE"); err != nil {
		return PlaySession{}, err
	}
	// The deadline expression in a locking SELECT can be evaluated before it
	// waits. A fresh statement after acquiring the lock observes database time
	// and any stop committed by the previous row owner without upgrading locks.
	session, err = readOwnedCanonicalPlaySession(ctx, tx, owner, session.ID, false)
	if err != nil {
		return PlaySession{}, err
	}
	if _, err := sourceForItem(session.ItemID, session.MediaSourceID); err != nil {
		return PlaySession{}, err
	}
	if session.State == "Stopped" || session.State == "Expired" || !session.live {
		return PlaySession{}, ErrNotFound
	}
	var admissionCleanup func()
	admissionAccepted := false
	defer func() {
		if !admissionAccepted && admissionCleanup != nil {
			admissionCleanup()
		}
	}()
	if admission != nil {
		// The callback holds identity lifetime only. Fresh credentials/time
		// are checked both before its mint and again by the final commit.
		if err := checkPlaybackStateWrite(ctx, tx, owner, false); err != nil {
			return PlaySession{}, err
		}
		admissionCleanup, err = admission(session)
		if err != nil {
			return PlaySession{}, err
		}
	}
	if err := commitPlaybackWrite(ctx, tx, owner); err != nil {
		return PlaySession{}, fmt.Errorf("complete playback session validation: %w", err)
	}
	admissionAccepted = true
	return session, nil
}

// ListPlaybackSessions returns a bounded active-session view. The HTTP layer
// decides whether to request administrator scope; the database rechecks it.
func (s *Store) ListPlaybackSessions(ctx context.Context, ownerUserID string, administrator bool) ([]PlaySession, error) {
	return s.listPlaybackSessions(ctx, Subject{UserID: ownerUserID}, administrator, nil, false)
}

// ListNowPlayingSessionsForAuth returns the latest Playing/Paused session per
// selected authentication session. Prepared sessions cannot hide active media;
// empty input selects no sessions, not every session.
func (s *Store) ListNowPlayingSessionsForAuth(ctx context.Context, ownerUserID string, administrator bool, authSessionIDs []string) ([]PlaySession, error) {
	return s.ListNowPlayingSessionsForSubject(ctx, Subject{UserID: ownerUserID}, administrator, authSessionIDs)
}

// ListNowPlayingSessionsForSubject accepts normal authentication IDs and real
// application client IDs, preserving each client's independent now playing.
func (s *Store) ListNowPlayingSessionsForSubject(ctx context.Context, subject Subject, administrator bool, clientSessionIDs []string) ([]PlaySession, error) {
	if len(clientSessionIDs) > 256 {
		return nil, ErrInvalidInput
	}
	ids := make([]string, 0, len(clientSessionIDs))
	for _, id := range clientSessionIDs {
		if strings.TrimSpace(id) == "" || len(id) > 256 || strings.ContainsRune(id, '\x00') || !utf8.ValidString(id) {
			return nil, ErrInvalidInput
		}
		ids = append(ids, id)
	}
	return s.listPlaybackSessions(ctx, subject, administrator, ids, true)
}

func (s *Store) listPlaybackSessions(ctx context.Context, subject Subject, administrator bool, authSessionIDs []string, nowPlayingOnly bool) ([]PlaySession, error) {
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	if subject.ApplicationCredentialID != "" {
		administrator = true
	} else if administrator {
		var allowed bool
		if err := tx.QueryRow(ctx, "SELECT is_administrator FROM users WHERE id = $1", subject.UserID).Scan(&allowed); err != nil {
			return nil, err
		}
		if !allowed {
			return nil, ErrForbidden
		}
	}
	columns := strings.Split(playSessionColumns, ",")
	for index, column := range columns {
		columns[index] = "play." + strings.TrimSpace(column)
	}
	filter := ""
	var arguments []any
	scopeClause := ""
	if administrator && access.all {
		if authSessionIDs != nil {
			filter = " AND ((play.application_client_id IS NULL AND play.auth_session_id = ANY($1::text[])) OR play.application_client_id = ANY($1::text[]))"
			arguments = []any{authSessionIDs}
		}
	} else {
		scopeClause = " AND ($1::boolean OR play.user_id = $2) AND ($3::boolean OR i.library_id = ANY($4::text[]))"
		arguments = []any{administrator, subject.UserID, access.all, access.folders}
		if authSessionIDs != nil {
			filter = " AND ((play.application_client_id IS NULL AND play.auth_session_id = ANY($5::text[])) OR play.application_client_id = ANY($5::text[]))"
			arguments = append(arguments, authSessionIDs)
		}
	}
	selection := "SELECT "
	states := "('Prepared','Playing','Paused')"
	if nowPlayingOnly {
		selection = "SELECT DISTINCT ON (play.auth_session_id, play.application_client_id) "
		states = "('Playing','Paused')"
	}
	statement := selection + strings.Join(columns, ",") + ` FROM play_sessions play
		JOIN sessions authentication ON authentication.id = play.auth_session_id AND authentication.user_id IS NOT DISTINCT FROM play.user_id
		LEFT JOIN application_key_clients client ON client.id = play.application_client_id
			AND client.credential_id = authentication.id AND client.device_id = play.device_id
		LEFT JOIN users account ON account.id = play.user_id JOIN items i ON i.id = play.item_id
		WHERE play.state IN ` + states + ` AND play.expires_at > clock_timestamp()
		AND authentication.revoked_at IS NULL
		AND ((authentication.kind = 'application_key' AND play.user_id IS NULL AND client.id IS NOT NULL
			AND EXISTS (SELECT 1 FROM application_keys application WHERE application.credential_id = authentication.id))
		OR (authentication.kind IN ('admin','emby') AND play.user_id IS NOT NULL AND play.application_client_id IS NULL
		AND authentication.device_id = play.device_id
		AND authentication.expires_at > clock_timestamp() AND NOT account.is_disabled
		AND (authentication.kind <> 'admin' OR account.is_administrator)
		AND (account.policy IN ('{}'::jsonb, '{"EnableAllFolders": true}'::jsonb)
			OR (jsonb_typeof(account.policy) = 'object'
			AND (NOT (account.policy ? 'EnableMediaPlayback') OR account.policy -> 'EnableMediaPlayback' = 'true'::jsonb)
			AND (account.is_administrator OR NOT (account.policy ? 'EnableAllFolders')
				OR account.policy -> 'EnableAllFolders' = 'true'::jsonb OR (
					account.policy -> 'EnableAllFolders' = 'false'::jsonb
					AND jsonb_typeof(account.policy -> 'EnabledFolders') = 'array'
					AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(CASE
						WHEN jsonb_typeof(account.policy -> 'EnabledFolders') = 'array' THEN account.policy -> 'EnabledFolders'
						ELSE '[]'::jsonb END) AS folder(value) WHERE jsonb_typeof(folder.value) <> 'string')
					AND (account.policy -> 'EnabledFolders') ? i.library_id
				))))))` + scopeClause + ` AND ` + access.directSQL("i") + filter
	if nowPlayingOnly {
		statement += " ORDER BY play.auth_session_id, play.application_client_id, play.updated_at DESC, play.id DESC"
		statement = "SELECT * FROM (" + statement + ") AS current_playback ORDER BY updated_at DESC, id DESC LIMIT 256"
	} else {
		statement += " ORDER BY play.updated_at DESC, play.id LIMIT 256"
	}
	rows, err := txQueryCached(ctx, tx, usePoolCachedStatement(s.pool), statement, arguments...)
	if err != nil {
		return nil, fmt.Errorf("list active playback sessions: %w", err)
	}
	defer rows.Close()
	result := make([]PlaySession, 0)
	for rows.Next() {
		session, err := scanPlaySession(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, session)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

func canonicalPlaybackEvent(event string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "started":
		return "Started", nil
	case "progress":
		return "Progress", nil
	case "ping":
		return "Ping", nil
	case "stopped":
		return "Stopped", nil
	default:
		return "", ErrInvalidInput
	}
}

// stopPosition is Goby's explicit initial completion policy, using the observed
// reference defaults of 2% minimum, 90% maximum and 120 seconds minimum length.
// Progress reports keep their raw bounded position; normalization occurs on stop.
func stopPosition(position, duration int64) (int64, bool) {
	if duration <= 0 || position <= 0 {
		return 0, false
	}
	minimum := duration/100*2 + (duration%100*2+99)/100
	completion := duration/100*90 + (duration%100*90+99)/100
	if position >= completion {
		return 0, true
	}
	if duration < 120*media.TicksPerSecond || position < minimum {
		return 0, false
	}
	return position, false
}

func (s *Store) ReportPlayback(ctx context.Context, owner PlaybackOwner, report PlaybackReport) (PlaySession, UserData, error) {
	return s.reportPlaybackValidatedStop(ctx, owner, report, nil)
}

// ReportPlaybackWithValidatedStop accepts an optional correlated Stopped intent
// after complete current validation and before user-data locking. Unnamed
// legacy reports retain their existing target/transaction processing order.
func (s *Store) ReportPlaybackWithValidatedStop(ctx context.Context, owner PlaybackOwner, report PlaybackReport, factory PlaybackValidatedStopFactory) (PlaySession, UserData, error) {
	if event, err := canonicalPlaybackEvent(report.Event); err != nil || event != "Stopped" {
		return PlaySession{}, UserData{}, ErrInvalidInput
	}
	return s.reportPlaybackValidatedStop(ctx, owner, report, factory)
}

func (s *Store) reportPlaybackValidatedStop(ctx context.Context, owner PlaybackOwner, report PlaybackReport, factory PlaybackValidatedStopFactory) (PlaySession, UserData, error) {
	explicitStopReference := report.PlaySessionID != ""
	event, err := canonicalPlaybackEvent(report.Event)
	if err != nil || (report.PositionTicks != nil && *report.PositionTicks < 0) ||
		(report.PlaySessionID != "" && !validClientPlaybackReference(report.PlaySessionID)) {
		return PlaySession{}, UserData{}, ErrInvalidInput
	}
	report.IsPaused = playbackReportPaused(event, report.EventName, report.IsPaused)
	playerStatePatch, err := encodePlayerStateUpdate(report.PlayerState)
	if err != nil {
		return PlaySession{}, UserData{}, err
	}
	if s == nil {
		return PlaySession{}, UserData{}, ErrInvalidInput
	}
	pool := s.pool
	if database.IsPlaybackControl(ctx) {
		if event != "Ping" && event != "Stopped" {
			return PlaySession{}, UserData{}, ErrInvalidInput
		}
		pool = s.playbackControlPool
		if pool == nil {
			return PlaySession{}, UserData{}, ErrUnavailable
		}
	}
	if event == "Started" && report.PlaySessionID == "" {
		if err := s.cleanupPlaybackIfNeeded(ctx, owner); err != nil {
			return PlaySession{}, UserData{}, err
		}
	}
	if event == "Progress" && strings.EqualFold(report.EventName, "TimeUpdate") && !report.IsPaused &&
		!owner.ApplicationKey && report.PlaySessionID != "" && pool == s.pool && validPlaybackOwner(owner) {
		if session, data, handled, err := s.tryCoalescedTimeUpdateFastPath(ctx, owner, report, playerStatePatch); err != nil {
			return PlaySession{}, UserData{}, err
		} else if handled {
			return session, data, nil
		}
	}
	if event == "Started" && !owner.ApplicationKey && strings.HasPrefix(report.PlaySessionID, "play_") &&
		pool == s.pool && validPlaybackOwner(owner) &&
		(report.PlayerState == nil || (report.PlayerState.AudioStreamIndex == nil && report.PlayerState.SubtitleStreamIndex == nil)) {
		if session, data, handled, err := s.tryStartedFastPath(ctx, owner, report, playerStatePatch); err != nil {
			return PlaySession{}, UserData{}, err
		} else if handled {
			return session, data, nil
		}
	}
	if event == "Stopped" && factory == nil && !owner.ApplicationKey && strings.HasPrefix(report.PlaySessionID, "play_") &&
		validPlaybackOwner(owner) &&
		(report.PlayerState == nil || (report.PlayerState.AudioStreamIndex == nil && report.PlayerState.SubtitleStreamIndex == nil)) {
		if session, data, handled, err := s.tryStoppedFastPath(ctx, pool, owner, report, playerStatePatch); err != nil {
			return PlaySession{}, UserData{}, err
		} else if handled {
			return session, data, nil
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		session, data, retry, err := s.reportPlaybackAttempt(ctx, owner, event, report, playerStatePatch, explicitStopReference, factory, pool, attempt == 0)
		if err != nil {
			return PlaySession{}, UserData{}, err
		}
		if retry {
			continue
		}
		return session, data, nil
	}
	return PlaySession{}, UserData{}, ErrUnavailable
}

func (s *Store) reportPlaybackAttempt(ctx context.Context, owner PlaybackOwner, event string, report PlaybackReport,
	playerStatePatch []byte, explicitStopReference bool, factory PlaybackValidatedStopFactory, pool *pgxpool.Pool, allowRetry bool) (PlaySession, UserData, bool, error) {
	originallyUnnamed := report.PlaySessionID == ""
	tx, access, err := s.beginPlaybackWriteOnPool(ctx, owner, pool)
	if err != nil {
		return PlaySession{}, UserData{}, false, err
	}
	defer rollback(tx)
	var stopAction PlaybackValidatedStopAction
	terminalCommitted := false
	defer func() {
		if stopAction.Finish != nil {
			stopAction.Finish(terminalCommitted)
		}
	}()
	var identified PlaySession
	if report.PlaySessionID != "" {
		identified, err = readOwnedPlaySession(ctx, tx, owner, report.PlaySessionID, false)
		if err != nil {
			return PlaySession{}, UserData{}, false, err
		}
		if report.ItemID != "" && report.ItemID != identified.ItemID {
			return PlaySession{}, UserData{}, false, ErrNotFound
		}
		report.PlaySessionID, report.ItemID = identified.ID, identified.ItemID
	}
	item, err := lockStateItem(ctx, tx, access, report.ItemID, true)
	if err != nil {
		return PlaySession{}, UserData{}, false, err
	}
	if report.PlaySessionID != "" {
		// Universal audio clients can report the item ID as their source ID.
		// Accept that alias only for an already owned correlated play and its
		// currently authorized Audio item; keep the stored source authoritative.
		if report.MediaSourceID != "" && report.MediaSourceID != identified.MediaSourceID &&
			!(identified.clientCorrelated && item.itemType == "Audio" && report.MediaSourceID == item.id) {
			return PlaySession{}, UserData{}, false, ErrNotFound
		}
		report.MediaSourceID = identified.MediaSourceID
	}
	sourceID, err := sourceForItem(report.ItemID, report.MediaSourceID)
	if err != nil {
		return PlaySession{}, UserData{}, false, err
	}
	if report.PlaySessionID == "" {
		// Probe for an active dynamic session without locking play_sessions so
		// canonical lock order (capacity -> user_item_data -> play_sessions) is
		// never inverted. If mode races before locking, roll back and retry once.
		current, lookupErr := currentPlaySessionWithLock(ctx, tx, owner, report.ItemID, sourceID, false, false)
		if lookupErr == nil && current.IsDynamic {
			identified, report.PlaySessionID = current, current.ID
		} else if lookupErr != nil && !errors.Is(lookupErr, ErrNotFound) {
			return PlaySession{}, UserData{}, false, lookupErr
		}
	}
	if event == "Started" && report.PlaySessionID == "" {
		if err := lockPlaybackCapacity(ctx, tx, owner); err != nil {
			return PlaySession{}, UserData{}, false, err
		}
	}
	if event == "Stopped" && explicitStopReference && factory != nil {
		// Read the exact canonical identity again after the catalog lock.
		// Do not acquire a playback lock ahead of the user-data row or carry
		// an early position/revision snapshot into the eventual write.
		current, err := readOwnedCanonicalPlaySession(ctx, tx, owner, report.PlaySessionID, false)
		if err != nil {
			return PlaySession{}, UserData{}, false, err
		}
		if current.ItemID != report.ItemID || current.MediaSourceID != sourceID || current.IsDynamic != identified.IsDynamic {
			return PlaySession{}, UserData{}, false, ErrNotFound
		}
		if err := checkPlaybackStateWrite(ctx, tx, owner, false); err != nil {
			return PlaySession{}, UserData{}, false, err
		}
		validated, err := validatedPlaybackStopIdentity(owner, current)
		if err != nil {
			return PlaySession{}, UserData{}, false, err
		}
		stopAction, err = factory(validated)
		if err != nil {
			return PlaySession{}, UserData{}, false, err
		}
		if stopAction.Cancel != nil {
			if stopAction.Finish == nil {
				return PlaySession{}, UserData{}, false, ErrInvalidInput
			}
			// Accepted intent remains owned even if the requesting client
			// disconnects. The action must perform bounded real retirement;
			// it cannot authorize new work from this validation snapshot.
			if err := stopAction.Cancel(ctx); err != nil {
				return PlaySession{}, UserData{}, false, err
			}
		}
	}
	// User data writes retain the data-before-playback-row lock order. Ping
	// returns a committed snapshot without initializing or locking user data.
	data := UserData{ItemID: report.ItemID}
	if !identified.IsDynamic {
		if event == "Ping" {
			data, err = playbackUserDataSnapshot(ctx, tx, owner, report.ItemID)
		} else {
			data, err = lockPlaybackUserData(ctx, tx, owner, report.ItemID)
		}
		if err != nil {
			return PlaySession{}, UserData{}, false, err
		}
	}
	var session PlaySession
	if report.PlaySessionID != "" {
		session, err = readOwnedPlaySession(ctx, tx, owner, report.PlaySessionID, true)
	} else if event == "Started" {
		session, err = activeOrNewPlayback(ctx, tx, owner, item, sourceID, data)
	} else {
		session, err = currentPlaySession(ctx, tx, owner, report.ItemID, sourceID, true)
	}
	if err != nil {
		return PlaySession{}, UserData{}, false, err
	}
	if originallyUnnamed && allowRetry {
		if (identified.IsDynamic && event == "Started" && (session.State == "Stopped" || session.State == "Expired" || !session.live)) ||
			(!identified.IsDynamic && session.IsDynamic) {
			return PlaySession{}, UserData{}, true, nil
		}
	}
	if session.State == "Stopped" || session.State == "Expired" {
		if err := commitPlaybackWrite(ctx, tx, owner); err != nil {
			return PlaySession{}, UserData{}, false, err
		}
		terminalCommitted = true
		return session, data, false, nil
	}
	if !session.live {
		session, err = scanPlaySession(tx.QueryRow(ctx, `UPDATE play_sessions SET state = 'Expired',
			stopped_at = COALESCE(stopped_at, clock_timestamp()), updated_at = clock_timestamp() WHERE id = $1 RETURNING `+playSessionColumns, session.ID))
		if err != nil {
			return PlaySession{}, UserData{}, false, err
		}
		if err := commitPlaybackWrite(ctx, tx, owner); err != nil {
			return PlaySession{}, UserData{}, false, err
		}
		terminalCommitted = true
		return session, data, false, nil
	}
	if event == "Started" && session.StartedAt != nil {
		if err := commitPlaybackWrite(ctx, tx, owner); err != nil {
			return PlaySession{}, UserData{}, false, err
		}
		return session, data, false, nil
	}
	previousSession := session
	duration := item.duration
	position := clampPosition(session.PositionTicks, duration)
	if session.IsDynamic {
		duration, position = 0, session.PositionTicks
	}
	if report.PositionTicks != nil && event != "Ping" {
		position = clampPosition(*report.PositionTicks, duration)
		if session.IsDynamic {
			position = *report.PositionTicks
		}
	}
	countNow := !session.counted && (event == "Started" || event == "Progress" || (event == "Stopped" && position > 0))
	counted := session.counted || countNow
	state := session.State
	if event == "Started" || event == "Progress" {
		state = "Playing"
		if report.IsPaused {
			state = "Paused"
		}
	} else if event == "Stopped" {
		state = "Stopped"
	}
	session, err = scanPlaySession(tx.QueryRow(ctx, `UPDATE play_sessions SET state = $2,
		position_ticks = $3, duration_ticks = $4, counted = $5,
		playback_revision = playback_revision + CASE WHEN $9::boolean THEN 1 ELSE 0 END,
		started_at = CASE WHEN $6 THEN COALESCE(started_at, clock_timestamp()) ELSE started_at END,
		stopped_at = CASE WHEN $2 = 'Stopped' THEN clock_timestamp() ELSE stopped_at END,
		expires_at = CASE WHEN $2 = 'Stopped' THEN clock_timestamp() ELSE clock_timestamp() + interval '30 minutes' END,
		player_state = CASE WHEN $7::boolean THEN player_state || $8::jsonb ELSE player_state END,
		updated_at = clock_timestamp() WHERE id = $1 RETURNING `+playSessionColumns,
		session.ID, state, position, duration, counted, countNow, report.PlayerState != nil && event != "Ping", playerStatePatch, event != "Ping"))
	if err != nil {
		return PlaySession{}, UserData{}, false, fmt.Errorf("persist playback report: %w", err)
	}
	if event != "Ping" && !owner.ApplicationKey && !session.IsDynamic {
		if shouldCoalesceProgressUserData(event, report, previousSession, state, countNow, position, duration, data) {
			session.CoalescedUserData = true
		} else {
			if countNow && data.PlayCount < math.MaxInt32 {
				data.PlayCount++
			}
			data.PlaybackPositionTicks = position
			if event == "Stopped" {
				var completed bool
				data.PlaybackPositionTicks, completed = stopPosition(position, item.duration)
				data.Played = data.Played || completed
			}
			data, err = scanUserData(tx.QueryRow(ctx, `UPDATE user_item_data SET playback_position_ticks = $3,
				play_count = $4, played = $5, last_played_at = CASE WHEN $6 THEN clock_timestamp() ELSE last_played_at END,
				updated_at = clock_timestamp() WHERE user_id = $1 AND item_id = $2 RETURNING `+userDataColumns,
				owner.UserID, item.id, data.PlaybackPositionTicks, data.PlayCount, data.Played, countNow))
			if err != nil {
				return PlaySession{}, UserData{}, false, fmt.Errorf("persist playback user data: %w", err)
			}
			if err := rememberPlaybackSelections(ctx, tx, owner, item.id, session.MediaSourceID, report.PlayerState); err != nil {
				return PlaySession{}, UserData{}, false, err
			}
			if err := notificationjournal.RecordUserData(ctx, tx, owner.UserID, notificationjournal.Reference{Kind: "Item", ID: item.id}, false); err != nil {
				return PlaySession{}, UserData{}, false, err
			}
		}
	}
	if err := recordPlaybackObservations(ctx, tx, owner, previousSession, session); err != nil {
		return PlaySession{}, UserData{}, false, err
	}
	if err := commitPlaybackWrite(ctx, tx, owner); err != nil {
		return PlaySession{}, UserData{}, false, fmt.Errorf("commit playback report: %w", err)
	}
	terminalCommitted = session.State == "Stopped" || session.State == "Expired"
	return session, data, false, nil
}
