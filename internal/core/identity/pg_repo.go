package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/pg"
)

// PGRepository persists identity, library grants, sessions, and revocations
// against the RFC v1.2 PostgreSQL 17 schema.
type PGRepository struct {
	pool        *pgxpool.Pool
	maintenance *pgxpool.Pool
}

// NewPGRepository creates a PostgreSQL-backed Repository using pool.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return NewPGRepositoryWithMaintenance(pool, pool)
}

// NewPGRepositoryWithMaintenance isolates expiry sweeps from foreground
// operations, including freshness reconciliation. Use the same database.
func NewPGRepositoryWithMaintenance(pool, maintenance *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool, maintenance: maintenance}
}

func (r *PGRepository) CreateUser(ctx context.Context, user User) (User, error) {
	if r == nil || r.pool == nil {
		return User{}, errors.New("identity: nil pg pool")
	}

	uiPrefsJSON, err := marshalUIPrefs(user.UIPrefs)
	if err != nil {
		return User{}, err
	}
	blockedTags := pg.NormalizeLowerTags(user.BlockedTags)
	libs := normalizeLibraryIDs(user.AllowedLibraries)

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return User{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	out := user.Clone()
	out.BlockedTags = blockedTags
	out.AllowedLibraries = libs
	if out.UIPrefs == nil {
		out.UIPrefs = map[string]any{}
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO users (
			username, password_hash, role, disabled, max_parental_rating,
			blocked_tags, max_bitrate_bps, max_active_sessions, allow_transcode,
			allow_download, ui_prefs, policy_version, auth_gen, auth_state_txid, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9,
			$10, $11, $12, $13, pg_current_xact_id(), $14, $15
		)
		RETURNING id, policy_version, auth_gen, created_at, updated_at`,
		out.Username,
		out.PasswordHash,
		string(out.Role),
		out.Disabled,
		out.MaxParentalRating,
		out.BlockedTags,
		out.MaxBitrateBPS,
		out.MaxActiveSessions,
		out.AllowTranscode,
		out.AllowDownload,
		uiPrefsJSON,
		maxInt32(out.PolicyVersion, 1),
		maxInt64(out.AuthGen, 1),
		out.CreatedAt.UTC(),
		out.UpdatedAt.UTC(),
	).Scan(&out.ID, &out.PolicyVersion, &out.AuthGen, &out.CreatedAt, &out.UpdatedAt)
	if err != nil {
		return User{}, mapPGError(err)
	}

	if len(libs) > 0 {
		for _, libID := range libs {
			if _, err := tx.Exec(ctx, `
				INSERT INTO user_library_grants (user_id, library_id)
				VALUES ($1, $2)
				ON CONFLICT (user_id, library_id) DO NOTHING`,
				out.ID, libID,
			); err != nil {
				return User{}, mapPGError(err)
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return User{}, mapPGError(err)
	}
	return out, nil
}

func (r *PGRepository) GetUser(ctx context.Context, userID int64) (User, error) {
	if r == nil || r.pool == nil {
		return User{}, errors.New("identity: nil pg pool")
	}
	row := r.pool.QueryRow(ctx, `
		SELECT
			u.id, u.username, u.password_hash, u.role, u.disabled,
			u.max_parental_rating, u.blocked_tags, u.max_bitrate_bps,
			u.max_active_sessions, u.allow_transcode, u.allow_download,
			u.ui_prefs, u.policy_version, u.auth_gen, u.created_at, u.updated_at,
			ARRAY(
				SELECT g.library_id
				FROM user_library_grants g
				WHERE g.user_id = u.id
				ORDER BY g.library_id
			)
		FROM users u
		WHERE u.id = $1`, userID)
	return scanUserWithLibraries(row)
}

func (r *PGRepository) GetUserByUsername(ctx context.Context, username string) (User, error) {
	if r == nil || r.pool == nil {
		return User{}, errors.New("identity: nil pg pool")
	}
	row := r.pool.QueryRow(ctx, `
		SELECT
			u.id, u.username, u.password_hash, u.role, u.disabled,
			u.max_parental_rating, u.blocked_tags, u.max_bitrate_bps,
			u.max_active_sessions, u.allow_transcode, u.allow_download,
			u.ui_prefs, u.policy_version, u.auth_gen, u.created_at, u.updated_at,
			ARRAY(
				SELECT g.library_id
				FROM user_library_grants g
				WHERE g.user_id = u.id
				ORDER BY g.library_id
			)
		FROM users u
		WHERE u.username = $1`, username)
	return scanUserWithLibraries(row)
}

func (r *PGRepository) ListUsers(ctx context.Context) ([]User, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("identity: nil pg pool")
	}

	rows, err := r.pool.Query(ctx, `
		SELECT
			id, username, password_hash, role, disabled,
			max_parental_rating, blocked_tags, max_bitrate_bps,
			max_active_sessions, allow_transcode, allow_download,
			ui_prefs, policy_version, auth_gen, created_at, updated_at
		FROM users
		ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	users := make([]User, 0)
	indexByID := make(map[int64]int)
	for rows.Next() {
		u, err := scanUserRow(rows)
		if err != nil {
			return nil, err
		}
		u.AllowedLibraries = []int64{}
		indexByID[u.ID] = len(users)
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return users, nil
	}

	grantRows, err := r.pool.Query(ctx, `
		SELECT user_id, library_id
		FROM user_library_grants
		ORDER BY user_id ASC, library_id ASC`)
	if err != nil {
		return nil, err
	}
	defer grantRows.Close()

	for grantRows.Next() {
		var uid, libID int64
		if err := grantRows.Scan(&uid, &libID); err != nil {
			return nil, err
		}
		if idx, ok := indexByID[uid]; ok {
			users[idx].AllowedLibraries = append(users[idx].AllowedLibraries, libID)
		}
	}
	if err := grantRows.Err(); err != nil {
		return nil, err
	}
	return users, nil
}

func (r *PGRepository) ListUserAuthStates(ctx context.Context) ([]UserAuthState, error) {
	out := make([]UserAuthState, 0)
	err := r.visitAuthStates(ctx, func(batch []UserAuthState) { out = append(out, batch...) }, `SELECT id, auth_gen, disabled, policy_version FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// The initial enabled state cannot reject any positive generation or policy
// version. After an initial full pass captures the MVCC snapshot xmin
// watermark, subsequent passes scan only rows whose auth_state_txid is at or
// above the prior xmin (guaranteeing zero missed concurrent uncommitted writes)
// plus any local explicit user revocations that may need clearing. If xmin ever
// regresses (e.g. after a cluster restore), it falls back to a full pass
// immediately. Keep the full-list API independent.
func (r *PGRepository) reconcileStates(ctx context.Context, cache *RevocationCache, full bool) (uint64, bool, error) {
	recheck := cache.explicitUserIDs()
	prevWatermark, hasPrev := cache.reconcileCursor()
	if !full && hasPrev && prevWatermark > 0 {
		xmin, gotXmin, err := r.visitReconcileStates(ctx, cache.LoadUserAuthStates, true, prevWatermark, recheck)
		if err != nil {
			return 0, false, err
		}
		if gotXmin && xmin >= prevWatermark {
			return xmin, true, nil
		}
		// XID regression (or missing snapshot xmin): reset and run a full pass.
		cache.resetReconcileCursor()
	}
	xmin, gotXmin, err := r.visitReconcileStates(ctx, cache.LoadUserAuthStates, false, 0, recheck)
	if err != nil {
		return 0, false, err
	}
	return xmin, gotXmin && xmin > 0, nil
}

func (r *PGRepository) visitReconcileStates(
	ctx context.Context,
	visit func([]UserAuthState),
	incremental bool,
	prevWatermark uint64,
	recheck []int64,
) (uint64, bool, error) {
	if r == nil || r.pool == nil {
		return 0, false, errors.New("identity: nil pg pool")
	}

	const snapPrefix = `WITH snap AS (
		SELECT pg_snapshot_xmin(pg_current_snapshot())::text AS xmin
	)
	SELECT snap.xmin, 0::bigint AS id, 0::bigint AS auth_gen, false AS disabled, 0::int AS policy_version
	FROM snap
	UNION ALL `

	var (
		query string
		args  []any
	)
	if incremental {
		args = append(args, strconv.FormatUint(prevWatermark, 10))
		query = snapPrefix + `SELECT ''::text, u.id, u.auth_gen, u.disabled, u.policy_version
			FROM users u
			WHERE u.auth_state_txid >= $1::text::xid8
			  AND (u.disabled OR u.auth_gen <> 1 OR u.policy_version <> 1)`
		if len(recheck) > 0 {
			args = append(args, recheck)
			query += ` UNION ALL
			SELECT ''::text, u.id, u.auth_gen, u.disabled, u.policy_version
			FROM users u
			WHERE u.id = ANY($2::bigint[])`
		}
	} else {
		query = snapPrefix + `SELECT ''::text, u.id, u.auth_gen, u.disabled, u.policy_version
			FROM users u
			WHERE u.disabled OR u.auth_gen <> 1 OR u.policy_version <> 1`
		if len(recheck) > 0 {
			args = append(args, recheck)
			query += ` UNION ALL
			SELECT ''::text, u.id, u.auth_gen, u.disabled, u.policy_version
			FROM users u
			WHERE u.id = ANY($1::bigint[])
			  AND NOT u.disabled AND u.auth_gen = 1 AND u.policy_version = 1`
		}
	}

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return 0, false, mapPGError(err)
	}
	defer rows.Close()

	var (
		xminText string
		st       UserAuthState
		xmin     uint64
		gotXmin  bool
		batch    []UserAuthState
	)
	dest := []any{&xminText, &st.UserID, &st.AuthGen, &st.Disabled, &st.PolicyVersion}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return 0, false, err
		}
		if st.UserID == 0 && xminText != "" {
			parsed, err := strconv.ParseUint(xminText, 10, 64)
			if err != nil {
				return 0, false, fmt.Errorf("identity: parse reconcile snapshot xmin %q: %w", xminText, err)
			}
			xmin = parsed
			gotXmin = true
			continue
		}
		if batch == nil {
			batch = make([]UserAuthState, 0, 1024)
		}
		batch = append(batch, st)
		if len(batch) == cap(batch) {
			visit(batch)
			batch = batch[:0]
		}
	}
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	if len(batch) > 0 {
		visit(batch)
	}
	return xmin, gotXmin, nil
}

// Even a dense population needs only one bounded scratch slice. Each batch
// merges monotonically; only the service marks a complete pass as fresh.
func (r *PGRepository) visitAuthStates(ctx context.Context, visit func([]UserAuthState), query string, args ...any) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return mapPGError(err)
	}
	defer rows.Close()
	var st UserAuthState
	dest := []any{&st.UserID, &st.AuthGen, &st.Disabled, &st.PolicyVersion}
	var batch []UserAuthState
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if batch == nil {
			batch = make([]UserAuthState, 0, 1024)
		}
		batch = append(batch, st)
		if len(batch) == cap(batch) {
			visit(batch)
			batch = batch[:0]
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(batch) > 0 {
		visit(batch)
	}
	return nil
}

func (r *PGRepository) UpdateUserPolicy(ctx context.Context, userID int64, update PolicyUpdate, now time.Time) (User, error) {
	if r == nil || r.pool == nil {
		return User{}, errors.New("identity: nil pg pool")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return User{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	u, err := scanUserRow(tx.QueryRow(ctx, `
		SELECT
			id, username, password_hash, role, disabled,
			max_parental_rating, blocked_tags, max_bitrate_bps,
			max_active_sessions, allow_transcode, allow_download,
			ui_prefs, policy_version, auth_gen, created_at, updated_at
		FROM users
		WHERE id = $1
		FOR UPDATE`, userID))
	if err != nil {
		return User{}, err
	}

	applyPolicyUpdate(&u, update)
	uiPrefsJSON, err := marshalUIPrefs(u.UIPrefs)
	if err != nil {
		return User{}, err
	}
	u.BlockedTags = pg.NormalizeLowerTags(u.BlockedTags)

	err = tx.QueryRow(ctx, `
		UPDATE users
		SET
			role = $2,
			max_parental_rating = $3,
			blocked_tags = $4,
			max_bitrate_bps = $5,
			max_active_sessions = $6,
			allow_transcode = $7,
			allow_download = $8,
			ui_prefs = $9,
			policy_version = policy_version + 1,
			auth_gen = auth_gen + 1,
			auth_state_txid = pg_current_xact_id(),
			updated_at = $10
		WHERE id = $1
		RETURNING policy_version, auth_gen, updated_at`,
		userID,
		string(u.Role),
		u.MaxParentalRating,
		u.BlockedTags,
		u.MaxBitrateBPS,
		u.MaxActiveSessions,
		u.AllowTranscode,
		u.AllowDownload,
		uiPrefsJSON,
		now.UTC(),
	).Scan(&u.PolicyVersion, &u.AuthGen, &u.UpdatedAt)
	if err != nil {
		return User{}, mapPGError(err)
	}

	if update.AllowedLibraries != nil {
		if _, err := tx.Exec(ctx, `DELETE FROM user_library_grants WHERE user_id = $1`, userID); err != nil {
			return User{}, mapPGError(err)
		}
		for _, libID := range u.AllowedLibraries {
			if _, err := tx.Exec(ctx, `
				INSERT INTO user_library_grants (user_id, library_id)
				VALUES ($1, $2)
				ON CONFLICT (user_id, library_id) DO NOTHING`,
				userID, libID,
			); err != nil {
				return User{}, mapPGError(err)
			}
		}
	} else {
		libs, err := loadUserLibraryGrants(ctx, tx, userID)
		if err != nil {
			return User{}, err
		}
		u.AllowedLibraries = libs
	}

	if err := tx.Commit(ctx); err != nil {
		return User{}, mapPGError(err)
	}
	return u, nil
}

func (r *PGRepository) UpdateUserUIPrefs(ctx context.Context, userID int64, uiPrefs map[string]any, now time.Time) (User, error) {
	if r == nil || r.pool == nil {
		return User{}, errors.New("identity: nil pg pool")
	}

	uiPrefsJSON, err := marshalUIPrefs(uiPrefs)
	if err != nil {
		return User{}, err
	}

	row := r.pool.QueryRow(ctx, `
		UPDATE users u
		SET ui_prefs = $2, updated_at = $3
		WHERE u.id = $1
		RETURNING
			u.id, u.username, u.password_hash, u.role, u.disabled,
			u.max_parental_rating, u.blocked_tags, u.max_bitrate_bps,
			u.max_active_sessions, u.allow_transcode, u.allow_download,
			u.ui_prefs, u.policy_version, u.auth_gen, u.created_at, u.updated_at,
			ARRAY(
				SELECT g.library_id
				FROM user_library_grants g
				WHERE g.user_id = u.id
				ORDER BY g.library_id
			)`,
		userID,
		uiPrefsJSON,
		now.UTC(),
	)
	return scanUserWithLibraries(row)
}

func (r *PGRepository) SetLibraryGrants(ctx context.Context, userID int64, libraryIDs []int64, now time.Time) (User, error) {
	libs := normalizeLibraryIDs(libraryIDs)
	return r.UpdateUserPolicy(ctx, userID, PolicyUpdate{AllowedLibraries: &libs}, now)
}

func (r *PGRepository) UpdatePasswordHash(ctx context.Context, userID int64, passwordHash string, now time.Time) (UserAuthState, error) {
	if r == nil || r.pool == nil {
		return UserAuthState{}, errors.New("identity: nil pg pool")
	}
	var st UserAuthState
	err := r.pool.QueryRow(ctx, `
		UPDATE users
		SET password_hash = $2, auth_gen = auth_gen + 1, auth_state_txid = pg_current_xact_id(), updated_at = $3
		WHERE id = $1
		RETURNING id, auth_gen, disabled, policy_version`,
		userID, passwordHash, now.UTC(),
	).Scan(&st.UserID, &st.AuthGen, &st.Disabled, &st.PolicyVersion)
	if err != nil {
		return UserAuthState{}, mapPGError(err)
	}
	return st, nil
}

func (r *PGRepository) SetUserDisabled(ctx context.Context, userID int64, disabled bool, now time.Time) (UserAuthState, error) {
	if r == nil || r.pool == nil {
		return UserAuthState{}, errors.New("identity: nil pg pool")
	}
	var st UserAuthState
	err := r.pool.QueryRow(ctx, `
		UPDATE users
		SET disabled = $2, auth_gen = auth_gen + 1, auth_state_txid = pg_current_xact_id(), updated_at = $3
		WHERE id = $1
		RETURNING id, auth_gen, disabled, policy_version`,
		userID, disabled, now.UTC(),
	).Scan(&st.UserID, &st.AuthGen, &st.Disabled, &st.PolicyVersion)
	if err != nil {
		return UserAuthState{}, mapPGError(err)
	}
	return st, nil
}

func (r *PGRepository) DeleteUser(ctx context.Context, userID int64, _ time.Time) (UserAuthState, error) {
	if r == nil || r.pool == nil {
		return UserAuthState{}, errors.New("identity: nil pg pool")
	}
	var (
		id        int64
		authGen   int64
		policyVer int32
	)
	err := r.pool.QueryRow(ctx, `
		DELETE FROM users
		WHERE id = $1
		RETURNING id, auth_gen, policy_version`,
		userID,
	).Scan(&id, &authGen, &policyVer)
	if err != nil {
		return UserAuthState{}, mapPGError(err)
	}
	return UserAuthState{
		UserID:        id,
		AuthGen:       authGen + 1,
		Disabled:      true,
		PolicyVersion: policyVer,
	}, nil
}

func (r *PGRepository) CreateSession(ctx context.Context, session Session, tokenHash []byte) (Session, error) {
	if r == nil || r.pool == nil {
		return Session{}, errors.New("identity: nil pg pool")
	}
	out := session.Clone()
	err := r.pool.QueryRow(ctx, `
		INSERT INTO auth_sessions (
			user_id, client_name, device_id, token_hash,
			protocol, expires_at, last_seen_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, created_at`,
		out.UserID,
		out.ClientName,
		out.DeviceID,
		tokenHash,
		out.Protocol,
		out.ExpiresAt.UTC(),
		out.LastSeenAt.UTC(),
		out.CreatedAt.UTC(),
	).Scan(&out.ID, &out.CreatedAt)
	if err != nil {
		return Session{}, mapPGError(err)
	}
	return out, nil
}

func (r *PGRepository) GetSessionByTokenHash(ctx context.Context, tokenHash []byte) (Session, User, error) {
	if r == nil || r.pool == nil {
		return Session{}, User{}, errors.New("identity: nil pg pool")
	}
	var (
		sess        Session
		user        User
		roleStr     string
		uiPrefsJSON []byte
	)
	err := r.pool.QueryRow(ctx, `
		SELECT
			s.id, s.user_id, s.client_name, s.device_id, s.protocol,
			s.expires_at, s.revoked_at, s.last_seen_at, s.created_at,
			u.id, u.username, u.password_hash, u.role, u.disabled,
			u.max_parental_rating, u.blocked_tags, u.max_bitrate_bps,
			u.max_active_sessions, u.allow_transcode, u.allow_download,
			u.ui_prefs, u.policy_version, u.auth_gen, u.created_at, u.updated_at,
			ARRAY(
				SELECT g.library_id
				FROM user_library_grants g
				WHERE g.user_id = u.id
				ORDER BY g.library_id
			)
		FROM auth_sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1`, tokenHash,
	).Scan(
		&sess.ID, &sess.UserID, &sess.ClientName, &sess.DeviceID, &sess.Protocol,
		&sess.ExpiresAt, &sess.RevokedAt, &sess.LastSeenAt, &sess.CreatedAt,
		&user.ID, &user.Username, &user.PasswordHash, &roleStr, &user.Disabled,
		&user.MaxParentalRating, &user.BlockedTags, &user.MaxBitrateBPS,
		&user.MaxActiveSessions, &user.AllowTranscode, &user.AllowDownload,
		&uiPrefsJSON, &user.PolicyVersion, &user.AuthGen, &user.CreatedAt, &user.UpdatedAt,
		&user.AllowedLibraries,
	)
	if err != nil {
		return Session{}, User{}, mapPGError(err)
	}
	user.Role = Role(roleStr)
	user.UIPrefs, err = unmarshalUIPrefs(uiPrefsJSON)
	if err != nil {
		return Session{}, User{}, err
	}
	if user.BlockedTags == nil {
		user.BlockedTags = []string{}
	}
	if user.AllowedLibraries == nil {
		user.AllowedLibraries = []int64{}
	}
	return sess, user, nil
}

func (r *PGRepository) ListUserSessions(ctx context.Context, userID int64, now time.Time) ([]Session, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("identity: nil pg pool")
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, user_id, client_name, device_id, protocol, expires_at, last_seen_at, created_at
		FROM auth_sessions
		WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > $2
		ORDER BY last_seen_at DESC, id DESC`,
		userID, now.UTC(),
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	defer rows.Close()

	sessions := make([]Session, 0)
	for rows.Next() {
		var s Session
		if err := rows.Scan(
			&s.ID, &s.UserID, &s.ClientName, &s.DeviceID, &s.Protocol,
			&s.ExpiresAt, &s.LastSeenAt, &s.CreatedAt,
		); err != nil {
			return nil, err
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sessions, nil
}

func (r *PGRepository) CountActiveSessions(ctx context.Context, userID int64, now time.Time) (int, error) {
	if r == nil || r.pool == nil {
		return 0, errors.New("identity: nil pg pool")
	}
	var count int
	err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM auth_sessions
		WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > $2`,
		userID, now.UTC(),
	).Scan(&count)
	if err != nil {
		return 0, mapPGError(err)
	}
	return count, nil
}

func (r *PGRepository) TouchSession(ctx context.Context, sessionID int64, seenAt time.Time) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE auth_sessions
		SET last_seen_at = GREATEST(last_seen_at, $2)
		WHERE id = $1`,
		sessionID, seenAt.UTC(),
	)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// TouchSessionsBatch persists a coalesced batch of session last_seen_at updates
// in deterministic ascending session_id lock order across 500-row UNNEST chunks
// to prevent PostgreSQL 40P01 deadlocks and oversized single statements.
func (r *PGRepository) TouchSessionsBatch(ctx context.Context, touches map[int64]time.Time) error {
	if len(touches) == 0 {
		return nil
	}
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	ids := make([]int64, 0, len(touches))
	for sid := range touches {
		ids = append(ids, sid)
	}
	slices.Sort(ids)

	const chunkSize = 500
	times := make([]time.Time, 0, min(len(ids), chunkSize))
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		chunkIDs := ids[start:end]
		times = times[:0]
		for _, sid := range chunkIDs {
			times = append(times, touches[sid].UTC())
		}
		_, err := r.pool.Exec(ctx, `
			UPDATE auth_sessions AS a
			SET last_seen_at = GREATEST(a.last_seen_at, v.seen_at)
			FROM UNNEST($1::bigint[], $2::timestamptz[]) AS v(id, seen_at)
			WHERE a.id = v.id`,
			chunkIDs, times,
		)
		if err != nil {
			return mapPGError(err)
		}
	}
	return nil
}

func (r *PGRepository) RevokeSession(ctx context.Context, sessionID int64, revokedAt time.Time) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE auth_sessions
		SET revoked_at = COALESCE(revoked_at, $2)
		WHERE id = $1`,
		sessionID, revokedAt.UTC(),
	)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PGRepository) RecordRevocation(ctx context.Context, entry RevocationEntry) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO revocations (scope, target_id, min_epoch, expires_at)
		VALUES ($1, $2, $3, $4)`,
		string(entry.Scope),
		entry.TargetID,
		entry.MinEpoch,
		entry.ExpiresAt.UTC(),
	)
	return mapPGError(err)
}

func (r *PGRepository) DeleteUserRevocations(ctx context.Context, userID int64) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	_, err := r.pool.Exec(ctx, `
		DELETE FROM revocations
		WHERE scope = $1 AND target_id = $2`,
		string(RevocationUser),
		userID,
	)
	return mapPGError(err)
}

func (r *PGRepository) ListActiveRevocations(ctx context.Context, now time.Time) ([]RevocationEntry, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("identity: nil pg pool")
	}
	rows, err := r.pool.Query(ctx, `
		SELECT scope, target_id, min_epoch, expires_at
		FROM revocations
		WHERE expires_at > $1
		ORDER BY id ASC`,
		now.UTC(),
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	defer rows.Close()

	entries := make([]RevocationEntry, 0)
	for rows.Next() {
		var (
			scopeStr string
			e        RevocationEntry
		)
		if err := rows.Scan(&scopeStr, &e.TargetID, &e.MinEpoch, &e.ExpiresAt); err != nil {
			return nil, err
		}
		e.Scope = RevocationScope(scopeStr)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

// Each sweep takes at most one batch per table. Multiple nodes can work on a
// backlog without waiting on another sweeper or a row in use by a live write.
func (r *PGRepository) PruneRevocations(ctx context.Context, now time.Time) (int64, error) {
	return r.pruneExpired(ctx, `WITH expired AS (
		SELECT id FROM revocations WHERE expires_at <= $1
		ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED
	) DELETE FROM revocations r USING expired e WHERE r.id=e.id`, now)
}

func (r *PGRepository) PruneExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	return r.pruneExpired(ctx, `WITH expired AS (
		SELECT id FROM auth_sessions WHERE expires_at < $1
		ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED
	) DELETE FROM auth_sessions s USING expired e WHERE s.id=e.id`, now)
}

func (r *PGRepository) pruneExpired(ctx context.Context, query string, now time.Time) (int64, error) {
	if r == nil || r.maintenance == nil {
		return 0, errors.New("identity: nil pg pool")
	}
	tag, err := r.maintenance.Exec(ctx, query, now.UTC(), sessionPruneBatchLimit)
	if err != nil {
		return 0, mapPGError(err)
	}
	return tag.RowsAffected(), nil
}

func scanUserRow(row pgx.Row) (User, error) {
	var (
		u           User
		roleStr     string
		uiPrefsJSON []byte
	)
	err := row.Scan(
		&u.ID, &u.Username, &u.PasswordHash, &roleStr, &u.Disabled,
		&u.MaxParentalRating, &u.BlockedTags, &u.MaxBitrateBPS,
		&u.MaxActiveSessions, &u.AllowTranscode, &u.AllowDownload,
		&uiPrefsJSON, &u.PolicyVersion, &u.AuthGen, &u.CreatedAt, &u.UpdatedAt,
	)
	if err != nil {
		return User{}, mapPGError(err)
	}
	u.Role = Role(roleStr)
	u.UIPrefs, err = unmarshalUIPrefs(uiPrefsJSON)
	if err != nil {
		return User{}, err
	}
	if u.BlockedTags == nil {
		u.BlockedTags = []string{}
	}
	return u, nil
}

func scanUserWithLibraries(row pgx.Row) (User, error) {
	var (
		u           User
		roleStr     string
		uiPrefsJSON []byte
	)
	err := row.Scan(
		&u.ID, &u.Username, &u.PasswordHash, &roleStr, &u.Disabled,
		&u.MaxParentalRating, &u.BlockedTags, &u.MaxBitrateBPS,
		&u.MaxActiveSessions, &u.AllowTranscode, &u.AllowDownload,
		&uiPrefsJSON, &u.PolicyVersion, &u.AuthGen, &u.CreatedAt, &u.UpdatedAt,
		&u.AllowedLibraries,
	)
	if err != nil {
		return User{}, mapPGError(err)
	}
	u.Role = Role(roleStr)
	u.UIPrefs, err = unmarshalUIPrefs(uiPrefsJSON)
	if err != nil {
		return User{}, err
	}
	if u.BlockedTags == nil {
		u.BlockedTags = []string{}
	}
	if u.AllowedLibraries == nil {
		u.AllowedLibraries = []int64{}
	}
	return u, nil
}

func loadUserLibraryGrants(ctx context.Context, tx pgx.Tx, userID int64) ([]int64, error) {
	rows, err := tx.Query(ctx, `
		SELECT library_id
		FROM user_library_grants
		WHERE user_id = $1
		ORDER BY library_id ASC`, userID)
	if err != nil {
		return nil, mapPGError(err)
	}
	defer rows.Close()

	libs := make([]int64, 0)
	for rows.Next() {
		var libID int64
		if err := rows.Scan(&libID); err != nil {
			return nil, err
		}
		libs = append(libs, libID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return libs, nil
}

func marshalUIPrefs(prefs map[string]any) (string, error) {
	if len(prefs) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(prefs)
	if err != nil {
		return "", fmt.Errorf("identity: marshal ui_prefs: %w", err)
	}
	return string(raw), nil
}

func unmarshalUIPrefs(raw []byte) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	out := make(map[string]any)
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("identity: unmarshal ui_prefs: %w", err)
	}
	return out, nil
}

type sqlStater interface {
	SQLState() string
}

func mapPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var st sqlStater
	if errors.As(err, &st) {
		switch st.SQLState() {
		case "23505": // unique_violation
			return ErrConflict
		case "23503": // foreign_key_violation
			return ErrNotFound
		}
	}
	return err
}

func maxInt32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

var (
	_ Repository    = (*PGRepository)(nil)
	_ SessionPruner = (*PGRepository)(nil)
)
