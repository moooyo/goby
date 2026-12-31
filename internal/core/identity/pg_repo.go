package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/kernel/ticket"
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
			allow_download, ui_prefs, policy_version, auth_gen, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9,
			$10, $11, $12, $13, $14, $15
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

// loadStartupAuthStates loads all exceptional user auth states (disabled or
// rotated auth_gen/policy_version) once at single-instance startup.
func (r *PGRepository) loadStartupAuthStates(ctx context.Context, visit func([]UserAuthState)) error {
	return r.visitAuthStates(ctx, visit, `SELECT id, auth_gen, disabled, policy_version FROM users WHERE disabled OR auth_gen <> 1 OR policy_version <> 1`)
}

// loadStartupRevokedSessions loads recently revoked auth_sessions within the
// revocation TTL window so signed tickets cannot resurrect across restarts.
func (r *PGRepository) loadStartupRevokedSessions(ctx context.Context, since time.Time, ttl time.Duration, visit func([]RevocationEntry)) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, revoked_at
		FROM auth_sessions
		WHERE revoked_at IS NOT NULL AND revoked_at >= $1`,
		since.UTC(),
	)
	if err != nil {
		return mapPGError(err)
	}
	defer rows.Close()

	var batch []RevocationEntry
	for rows.Next() {
		var (
			sid       int64
			revokedAt time.Time
		)
		if err := rows.Scan(&sid, &revokedAt); err != nil {
			return err
		}
		if batch == nil {
			batch = make([]RevocationEntry, 0, 1024)
		}
		batch = append(batch, RevocationEntry{
			Scope:     RevocationSession,
			TargetID:  sid,
			ExpiresAt: revokedAt.UTC().Add(ttl),
		})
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

// loadStartupDeletedUsers loads unexpired hard-deleted user tombstones so
// stateless signed media tickets for deleted users cannot resurrect across restarts.
func (r *PGRepository) loadStartupDeletedUsers(ctx context.Context, now time.Time, visit func([]RevocationEntry)) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	rows, err := r.pool.Query(ctx, `
		SELECT user_id, expires_at
		FROM deleted_user_tombstones
		WHERE expires_at > $1`,
		now.UTC(),
	)
	if err != nil {
		return mapPGError(err)
	}
	defer rows.Close()

	var batch []RevocationEntry
	for rows.Next() {
		var (
			uid       int64
			expiresAt time.Time
		)
		if err := rows.Scan(&uid, &expiresAt); err != nil {
			return err
		}
		if batch == nil {
			batch = make([]RevocationEntry, 0, 1024)
		}
		batch = append(batch, RevocationEntry{
			Scope:     RevocationUser,
			TargetID:  uid,
			UserID:    uid,
			ExpiresAt: expiresAt.UTC(),
		})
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
		WHERE u.id = $1 AND NOT u.disabled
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
	updated, err := scanUserWithLibraries(row)
	if errors.Is(err, ErrNotFound) {
		var disabled bool
		if qErr := r.pool.QueryRow(ctx, `SELECT disabled FROM users WHERE id = $1`, userID).Scan(&disabled); qErr == nil && disabled {
			return User{}, ErrDisabled
		}
	}
	return updated, err
}

// UpdateOwnUIPrefs atomically verifies user existence, NOT disabled, and
// callerSessionID liveness (when > 0) before merging and persisting ui_prefs.
func (r *PGRepository) UpdateOwnUIPrefs(
	ctx context.Context,
	userID int64,
	callerSessionID int64,
	patch map[string]any,
	now time.Time,
) (User, error) {
	if r == nil || r.pool == nil {
		return User{}, errors.New("identity: nil pg pool")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return User{}, err
	}
	committed := false
	defer rollbackTx(tx, &committed)

	nowUTC := now.UTC()
	if err := verifyCallerAuthInTx(ctx, tx, userID, PasskeyCallerAuth{SessionID: callerSessionID}, nowUTC); err != nil {
		return User{}, err
	}

	var existingRaw []byte
	if err := tx.QueryRow(ctx, `SELECT ui_prefs FROM users WHERE id = $1`, userID).Scan(&existingRaw); err != nil {
		return User{}, mapPGError(err)
	}
	existing, err := unmarshalUIPrefs(existingRaw)
	if err != nil {
		return User{}, err
	}
	merged, err := mergeAndValidateUIPrefs(existing, patch)
	if err != nil {
		return User{}, err
	}
	uiPrefsJSON, err := marshalUIPrefs(merged)
	if err != nil {
		return User{}, err
	}

	updated, err := scanUserWithLibraries(tx.QueryRow(ctx, `
		UPDATE users u
		SET ui_prefs = $2, updated_at = $3
		WHERE u.id = $1 AND NOT u.disabled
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
		nowUTC,
	))
	if err != nil {
		return User{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, mapPGError(err)
	}
	committed = true
	return updated, nil
}

func (r *PGRepository) SetLibraryGrants(ctx context.Context, userID int64, libraryIDs []int64, now time.Time) (User, error) {
	libs := normalizeLibraryIDs(libraryIDs)
	return r.UpdateUserPolicy(ctx, userID, PolicyUpdate{AllowedLibraries: &libs}, now)
}

func (r *PGRepository) UpdatePasswordHash(ctx context.Context, userID int64, passwordHash string, now time.Time) (UserAuthState, []int64, error) {
	if r == nil || r.pool == nil {
		return UserAuthState{}, nil, errors.New("identity: nil pg pool")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return UserAuthState{}, nil, err
	}
	committed := false
	defer rollbackTx(tx, &committed)

	nowUTC := now.UTC()
	var st UserAuthState
	err = tx.QueryRow(ctx, `
		UPDATE users
		SET password_hash = $2, auth_gen = auth_gen + 1, updated_at = $3
		WHERE id = $1
		RETURNING id, auth_gen, disabled, policy_version`,
		userID, passwordHash, nowUTC,
	).Scan(&st.UserID, &st.AuthGen, &st.Disabled, &st.PolicyVersion)
	if err != nil {
		return UserAuthState{}, nil, mapPGError(err)
	}

	// Lock active auth_sessions rows in deterministic ascending id order matching
	// TouchSessionsBatch so concurrent session touches cannot deadlock (40P01).
	rows, err := tx.Query(ctx, `
		WITH locked AS (
			SELECT id
			FROM auth_sessions
			WHERE user_id = $1 AND revoked_at IS NULL
			ORDER BY id ASC
			FOR UPDATE
		)
		UPDATE auth_sessions s
		SET revoked_at = $2
		FROM locked
		WHERE s.id = locked.id
		RETURNING s.id`,
		userID, nowUTC,
	)
	if err != nil {
		return UserAuthState{}, nil, mapPGError(err)
	}
	var revokedIDs []int64
	for rows.Next() {
		var sid int64
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return UserAuthState{}, nil, err
		}
		revokedIDs = append(revokedIDs, sid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return UserAuthState{}, nil, err
	}
	rows.Close()

	if err := tx.Commit(ctx); err != nil {
		return UserAuthState{}, nil, mapPGError(err)
	}
	committed = true
	return st, revokedIDs, nil
}

// UpdatePasswordAndCreateSession atomically verifies caller session/auth state,
// updates password_hash (bumping auth_gen), revokes all prior active sessions
// for userID, and inserts the replacement session in a single PostgreSQL
// transaction using canonical lock order (users -> auth_sessions ORDER BY id ASC).
func (r *PGRepository) UpdatePasswordAndCreateSession(
	ctx context.Context,
	userID int64,
	callerSessionID int64,
	expectedAuthGen int64,
	passwordHash string,
	session Session,
	tokenHash []byte,
	now time.Time,
) (User, Session, []int64, error) {
	if r == nil || r.pool == nil {
		return User{}, Session{}, nil, errors.New("identity: nil pg pool")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return User{}, Session{}, nil, err
	}
	committed := false
	defer rollbackTx(tx, &committed)

	nowUTC := now.UTC()
	var (
		disabled bool
		authGen  int64
	)
	if err := tx.QueryRow(ctx, `
		SELECT disabled, auth_gen
		FROM users
		WHERE id = $1
		FOR UPDATE`,
		userID,
	).Scan(&disabled, &authGen); err != nil {
		if errors.Is(err, pgx.ErrNoRows) && (callerSessionID > 0 || expectedAuthGen > 0) {
			return User{}, Session{}, nil, ErrSessionRevoked
		}
		return User{}, Session{}, nil, mapPGError(err)
	}
	if disabled {
		return User{}, Session{}, nil, ErrDisabled
	}
	if callerSessionID <= 0 && expectedAuthGen > 0 && authGen != expectedAuthGen {
		return User{}, Session{}, nil, ErrSessionRevoked
	}

	// Lock all non-revoked auth_sessions rows in deterministic ascending id order
	// (matching TouchSessionsBatch) to verify callerSessionID liveness and revoke
	// every active session without risking 40P01 deadlocks.
	rows, err := tx.Query(ctx, `
		SELECT id, expires_at
		FROM auth_sessions
		WHERE user_id = $1 AND revoked_at IS NULL
		ORDER BY id ASC
		FOR UPDATE`,
		userID,
	)
	if err != nil {
		return User{}, Session{}, nil, mapPGError(err)
	}
	var (
		revokedIDs  []int64
		callerAlive bool
	)
	for rows.Next() {
		var (
			sid       int64
			expiresAt time.Time
		)
		if err := rows.Scan(&sid, &expiresAt); err != nil {
			rows.Close()
			return User{}, Session{}, nil, err
		}
		revokedIDs = append(revokedIDs, sid)
		if callerSessionID > 0 && sid == callerSessionID && expiresAt.After(nowUTC) {
			callerAlive = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return User{}, Session{}, nil, err
	}
	rows.Close()

	if callerSessionID > 0 && !callerAlive {
		return User{}, Session{}, nil, ErrSessionRevoked
	}

	updated, err := scanUserWithLibraries(tx.QueryRow(ctx, `
		UPDATE users u
		SET password_hash = $2, auth_gen = u.auth_gen + 1, updated_at = $3
		WHERE u.id = $1 AND NOT u.disabled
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
		userID, passwordHash, nowUTC,
	))
	if err != nil {
		return User{}, Session{}, nil, err
	}

	if len(revokedIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE auth_sessions
			SET revoked_at = $2
			WHERE id = ANY($1::bigint[])`,
			revokedIDs, nowUTC,
		); err != nil {
			return User{}, Session{}, nil, mapPGError(err)
		}
	}

	outSess := session.Clone()
	outSess.UserID = userID
	err = tx.QueryRow(ctx, `
		INSERT INTO auth_sessions (
			user_id, client_name, device_id, token_hash,
			protocol, expires_at, last_seen_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, created_at`,
		outSess.UserID,
		outSess.ClientName,
		outSess.DeviceID,
		tokenHash,
		outSess.Protocol,
		outSess.ExpiresAt.UTC(),
		outSess.LastSeenAt.UTC(),
		outSess.CreatedAt.UTC(),
	).Scan(&outSess.ID, &outSess.CreatedAt)
	if err != nil {
		return User{}, Session{}, nil, mapPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return User{}, Session{}, nil, mapPGError(err)
	}
	committed = true
	return updated, outSess, revokedIDs, nil
}

func (r *PGRepository) SetUserDisabled(ctx context.Context, userID int64, disabled bool, now time.Time) (UserAuthState, error) {
	if r == nil || r.pool == nil {
		return UserAuthState{}, errors.New("identity: nil pg pool")
	}
	var st UserAuthState
	err := r.pool.QueryRow(ctx, `
		UPDATE users
		SET disabled = $2, auth_gen = auth_gen + 1, updated_at = $3
		WHERE id = $1
		RETURNING id, auth_gen, disabled, policy_version`,
		userID, disabled, now.UTC(),
	).Scan(&st.UserID, &st.AuthGen, &st.Disabled, &st.PolicyVersion)
	if err != nil {
		return UserAuthState{}, mapPGError(err)
	}
	return st, nil
}

func (r *PGRepository) DeleteUser(ctx context.Context, userID int64, now time.Time) (UserAuthState, error) {
	if r == nil || r.pool == nil {
		return UserAuthState{}, errors.New("identity: nil pg pool")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return UserAuthState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		id        int64
		authGen   int64
		policyVer int32
	)
	err = tx.QueryRow(ctx, `
		DELETE FROM users
		WHERE id = $1
		RETURNING id, auth_gen, policy_version`,
		userID,
	).Scan(&id, &authGen, &policyVer)
	if err != nil {
		return UserAuthState{}, mapPGError(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO deleted_user_tombstones (user_id, expires_at)
		VALUES ($1, $2)
		ON CONFLICT (user_id) DO UPDATE SET expires_at = EXCLUDED.expires_at`,
		id, now.UTC().Add(ticket.MaxTTL),
	); err != nil {
		return UserAuthState{}, mapPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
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
	if out.RequireNoPasskeys || out.RequireAdmin {
		// Serialize native password / admin-scoped session creation against
		// CreatePasskey and role demotions via users FOR SHARE inside an explicit
		// transaction so READ COMMITTED observes concurrent Passkey or role changes
		// before minting a session.
		tx, err := r.pool.Begin(ctx)
		if err != nil {
			return Session{}, mapPGError(err)
		}
		committed := false
		defer rollbackTx(tx, &committed)

		var (
			disabled bool
			authGen  int64
			role     string
		)
		if err := tx.QueryRow(ctx, `
			SELECT disabled, auth_gen, role
			FROM users
			WHERE id = $1
			FOR SHARE`,
			out.UserID,
		).Scan(&disabled, &authGen, &role); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return Session{}, ErrUnauthorized
			}
			return Session{}, mapPGError(err)
		}
		if disabled {
			return Session{}, ErrDisabled
		}
		if out.RequireAdmin && Role(role) != RoleAdmin {
			return Session{}, ErrAdminRequired
		}
		if out.ExpectedAuthGen > 0 && authGen != out.ExpectedAuthGen {
			return Session{}, ErrUnauthorized
		}

		if out.RequireNoPasskeys {
			var hasPasskeys bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM user_passkeys WHERE user_id = $1
				)`,
				out.UserID,
			).Scan(&hasPasskeys); err != nil {
				return Session{}, mapPGError(err)
			}
			if hasPasskeys {
				return Session{}, ErrPasskeyRequired
			}
		}

		if err := tx.QueryRow(ctx, `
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
		).Scan(&out.ID, &out.CreatedAt); err != nil {
			return Session{}, mapPGError(err)
		}
		if err := tx.Commit(ctx); err != nil {
			return Session{}, mapPGError(err)
		}
		committed = true
		return out, nil
	}

	var err error
	if out.ExpectedAuthGen > 0 {
		err = r.pool.QueryRow(ctx, `
			INSERT INTO auth_sessions (
				user_id, client_name, device_id, token_hash,
				protocol, expires_at, last_seen_at, created_at
			)
			SELECT $1, $2, $3, $4, $5, $6, $7, $8
			FROM users
			WHERE id = $1 AND NOT disabled AND auth_gen = $9
			FOR SHARE
			RETURNING id, created_at`,
			out.UserID,
			out.ClientName,
			out.DeviceID,
			tokenHash,
			out.Protocol,
			out.ExpiresAt.UTC(),
			out.LastSeenAt.UTC(),
			out.CreatedAt.UTC(),
			out.ExpectedAuthGen,
		).Scan(&out.ID, &out.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			var disabled bool
			if qErr := r.pool.QueryRow(ctx, `SELECT disabled FROM users WHERE id = $1`, out.UserID).Scan(&disabled); qErr == nil && disabled {
				return Session{}, ErrDisabled
			}
			return Session{}, ErrUnauthorized
		}
	} else {
		err = r.pool.QueryRow(ctx, `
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
	}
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
	if r == nil {
		return errors.New("identity: nil pg pool")
	}
	pool := r.maintenance
	if pool == nil {
		pool = r.pool
	}
	if pool == nil {
		return errors.New("identity: nil pg pool")
	}
	tag, err := pool.Exec(ctx, `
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
	if r == nil {
		return errors.New("identity: nil pg pool")
	}
	pool := r.maintenance
	if pool == nil {
		pool = r.pool
	}
	if pool == nil {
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
		_, err := pool.Exec(ctx, `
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

func (r *PGRepository) RevokeSession(ctx context.Context, sessionID int64, revokedAt time.Time) (int64, error) {
	if r == nil || r.pool == nil {
		return 0, errors.New("identity: nil pg pool")
	}
	var userID int64
	err := r.pool.QueryRow(ctx, `
		UPDATE auth_sessions
		SET revoked_at = COALESCE(revoked_at, $2)
		WHERE id = $1
		RETURNING user_id`,
		sessionID, revokedAt.UTC(),
	).Scan(&userID)
	if err != nil {
		return 0, mapPGError(err)
	}
	return userID, nil
}

// revokedSessionPruneGrace retains revoked auth_sessions well beyond
// ticket.MaxTTL (12h) so restart revocation warming never misses an in-flight
// signed ticket while reclaiming revoked rows long before 30-day expires_at.
const revokedSessionPruneGrace = 24 * time.Hour

func (r *PGRepository) PruneExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	sessionsPruned, err := r.pruneExpired(ctx, `WITH expired AS (
		SELECT id FROM auth_sessions WHERE expires_at < $1
		ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED
	) DELETE FROM auth_sessions s USING expired e WHERE s.id=e.id`, now)
	if err != nil {
		return 0, err
	}
	revokedPruned, err := r.pruneExpired(ctx, `WITH expired AS (
		SELECT id FROM auth_sessions WHERE revoked_at IS NOT NULL AND revoked_at < $1
		ORDER BY revoked_at LIMIT $2 FOR UPDATE SKIP LOCKED
	) DELETE FROM auth_sessions s USING expired e WHERE s.id=e.id`, now.Add(-revokedSessionPruneGrace))
	if err != nil {
		return sessionsPruned, err
	}
	tombstonesPruned, err := r.pruneExpired(ctx, `WITH expired AS (
		SELECT user_id FROM deleted_user_tombstones WHERE expires_at < $1
		ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED
	) DELETE FROM deleted_user_tombstones t USING expired e WHERE t.user_id=e.user_id`, now)
	if err != nil {
		return sessionsPruned + revokedPruned, err
	}
	return sessionsPruned + revokedPruned + tombstonesPruned, nil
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

// RevokeOwnSession atomically verifies that userID exists, is not disabled,
// callerSessionID (when > 0) is active, and targetSessionID belongs to userID
// before marking targetSessionID revoked.
func (r *PGRepository) RevokeOwnSession(
	ctx context.Context,
	userID int64,
	callerSessionID int64,
	targetSessionID int64,
	now time.Time,
) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	committed := false
	defer rollbackTx(tx, &committed)

	nowUTC := now.UTC()
	var disabled bool
	if err := tx.QueryRow(ctx, `
		SELECT disabled
		FROM users
		WHERE id = $1
		FOR UPDATE`,
		userID,
	).Scan(&disabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSessionRevoked
		}
		return mapPGError(err)
	}
	if disabled {
		return ErrDisabled
	}

	// Lock involved auth_sessions rows in ascending id order matching TouchSessionsBatch.
	ids := []int64{targetSessionID}
	if callerSessionID > 0 && callerSessionID != targetSessionID {
		ids = append(ids, callerSessionID)
	}
	rows, err := tx.Query(ctx, `
		SELECT id, revoked_at, expires_at
		FROM auth_sessions
		WHERE user_id = $1 AND id = ANY($2::bigint[])
		ORDER BY id ASC
		FOR UPDATE`,
		userID, ids,
	)
	if err != nil {
		return mapPGError(err)
	}
	var (
		callerAlive = callerSessionID <= 0
		targetFound bool
	)
	for rows.Next() {
		var (
			sid       int64
			revokedAt *time.Time
			expiresAt time.Time
		)
		if err := rows.Scan(&sid, &revokedAt, &expiresAt); err != nil {
			rows.Close()
			return err
		}
		if callerSessionID > 0 && sid == callerSessionID && revokedAt == nil && expiresAt.After(nowUTC) {
			callerAlive = true
		}
		if sid == targetSessionID && revokedAt == nil && expiresAt.After(nowUTC) {
			targetFound = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if !callerAlive {
		return ErrSessionRevoked
	}
	if !targetFound {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx, `
		UPDATE auth_sessions
		SET revoked_at = $2
		WHERE id = $1 AND user_id = $3 AND revoked_at IS NULL`,
		targetSessionID, nowUTC, userID,
	); err != nil {
		return mapPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return mapPGError(err)
	}
	committed = true
	return nil
}

// IsSessionActive reports whether sessionID exists for userID and is neither
// revoked nor expired at now.
func (r *PGRepository) IsSessionActive(ctx context.Context, userID, sessionID int64, now time.Time) (bool, error) {
	if r == nil || r.pool == nil {
		return false, errors.New("identity: nil pg pool")
	}
	var alive bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM auth_sessions
			WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL AND expires_at > $3
		)`,
		sessionID, userID, now.UTC(),
	).Scan(&alive)
	if err != nil {
		return false, mapPGError(err)
	}
	return alive, nil
}

var (
	_ Repository               = (*PGRepository)(nil)
	_ SessionPruner            = (*PGRepository)(nil)
	_ startupDeletedUserLoader = (*PGRepository)(nil)
	_ passwordSessionRotator   = (*PGRepository)(nil)
	_ ownSessionRevoker        = (*PGRepository)(nil)
	_ ownPrefsUpdater          = (*PGRepository)(nil)
	_ sessionLivenessChecker   = (*PGRepository)(nil)
)
