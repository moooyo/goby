package identity

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

func parsePasskeySignCount(signCount int64) (uint32, error) {
	if signCount < 0 || signCount > math.MaxUint32 {
		return 0, fmt.Errorf("identity: invalid persisted passkey sign_count %d", signCount)
	}
	return uint32(signCount), nil
}

func rollbackTx(tx pgx.Tx, committed *bool) {
	if *committed {
		return
	}
	rbCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = tx.Rollback(rbCtx)
	cancel()
}

func verifyCallerAuthInTx(ctx context.Context, tx pgx.Tx, userID int64, caller PasskeyCallerAuth, nowUTC time.Time) error {
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	} else {
		nowUTC = nowUTC.UTC()
	}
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
		if errors.Is(err, pgx.ErrNoRows) && (caller.ExpectedAuthGen > 0 || caller.SessionID > 0) {
			return ErrSessionRevoked
		}
		return mapPGError(err)
	}
	if disabled {
		return ErrDisabled
	}
	if caller.SessionID > 0 {
		// Lock the caller's auth_sessions row FOR SHARE (canonical users -> auth_sessions
		// lock order) so concurrent RevokeSession, logout, ResetPassword, or
		// ClearUserPasskeysAtomic are observed atomically without falsely rejecting
		// live sessions when an admin updates policy/library grants (which bump
		// users.auth_gen without revoking auth_sessions).
		var (
			revokedAt *time.Time
			expiresAt time.Time
		)
		if err := tx.QueryRow(ctx, `
			SELECT revoked_at, expires_at
			FROM auth_sessions
			WHERE id = $1 AND user_id = $2
			FOR SHARE`,
			caller.SessionID, userID,
		).Scan(&revokedAt, &expiresAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrSessionRevoked
			}
			return mapPGError(err)
		}
		if revokedAt != nil || !expiresAt.After(nowUTC) {
			return ErrSessionRevoked
		}
		return nil
	}
	if caller.ExpectedAuthGen > 0 && authGen != caller.ExpectedAuthGen {
		return ErrSessionRevoked
	}
	return nil
}

func (r *PGRepository) CreatePasskey(ctx context.Context, pk Passkey, caller PasskeyCallerAuth, now time.Time) (Passkey, error) {
	if r == nil || r.pool == nil {
		return Passkey{}, errors.New("identity: nil pg pool")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	out := pk.Clone()
	if out.CreatedAt.IsZero() {
		out.CreatedAt = now
	} else {
		out.CreatedAt = out.CreatedAt.UTC()
	}
	if out.Transports == nil {
		out.Transports = []string{}
	}
	if out.AAGUID == nil {
		out.AAGUID = []byte{}
	}
	if out.AttestationType == "" {
		out.AttestationType = "none"
	}
	if out.AttestationFormat == "" {
		out.AttestationFormat = "none"
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Passkey{}, mapPGError(err)
	}
	committed := false
	defer rollbackTx(tx, &committed)

	// Lock the owning user row and verify account status + caller auth_gen/session
	// against current server time so expired/revoked sessions cannot slip in a
	// Passkey after admin recovery or password reset, and concurrent registrations
	// cannot exceed MaxPasskeysPerUser.
	if err := verifyCallerAuthInTx(ctx, tx, out.UserID, caller, now); err != nil {
		return Passkey{}, err
	}

	var count int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM user_passkeys
		WHERE user_id = $1`,
		out.UserID,
	).Scan(&count); err != nil {
		return Passkey{}, mapPGError(err)
	}
	if count >= MaxPasskeysPerUser {
		return Passkey{}, ErrPasskeyLimitReached
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO user_passkeys (
			user_id, name, credential_id, public_key,
			attestation_type, attestation_format, aaguid,
			sign_count, clone_warning, user_present, user_verified,
			backup_eligible, backup_state, transports, created_at
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7,
			$8, $9, $10, $11,
			$12, $13, $14, $15
		)
		RETURNING id, created_at`,
		out.UserID,
		out.Name,
		out.CredentialID,
		out.PublicKey,
		out.AttestationType,
		out.AttestationFormat,
		out.AAGUID,
		int64(out.SignCount),
		out.CloneWarning,
		out.UserPresent,
		out.UserVerified,
		out.BackupEligible,
		out.BackupState,
		out.Transports,
		out.CreatedAt.UTC(),
	).Scan(&out.ID, &out.CreatedAt)
	if err != nil {
		return Passkey{}, mapPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Passkey{}, mapPGError(err)
	}
	committed = true
	return out, nil
}

func (r *PGRepository) ListUserPasskeys(ctx context.Context, userID int64) ([]Passkey, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("identity: nil pg pool")
	}
	rows, err := r.pool.Query(ctx, `
		SELECT
			id, user_id, name, credential_id, public_key,
			attestation_type, attestation_format, aaguid,
			sign_count, clone_warning, user_present, user_verified,
			backup_eligible, backup_state, transports, created_at, last_used_at
		FROM user_passkeys
		WHERE user_id = $1
		ORDER BY created_at DESC, id DESC`,
		userID,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	defer rows.Close()

	passkeys := make([]Passkey, 0)
	for rows.Next() {
		var pk Passkey
		var signCount int64
		if err := rows.Scan(
			&pk.ID, &pk.UserID, &pk.Name, &pk.CredentialID, &pk.PublicKey,
			&pk.AttestationType, &pk.AttestationFormat, &pk.AAGUID,
			&signCount, &pk.CloneWarning, &pk.UserPresent, &pk.UserVerified,
			&pk.BackupEligible, &pk.BackupState, &pk.Transports, &pk.CreatedAt, &pk.LastUsedAt,
		); err != nil {
			return nil, err
		}
		sc, err := parsePasskeySignCount(signCount)
		if err != nil {
			return nil, err
		}
		pk.SignCount = sc
		if pk.Transports == nil {
			pk.Transports = []string{}
		}
		passkeys = append(passkeys, pk)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return passkeys, nil
}

func (r *PGRepository) GetPasskeyByCredentialID(ctx context.Context, credentialID []byte) (Passkey, User, error) {
	if r == nil || r.pool == nil {
		return Passkey{}, User{}, errors.New("identity: nil pg pool")
	}
	var (
		pk          Passkey
		signCount   int64
		user        User
		roleStr     string
		uiPrefsJSON []byte
	)
	err := r.pool.QueryRow(ctx, `
		SELECT
			p.id, p.user_id, p.name, p.credential_id, p.public_key,
			p.attestation_type, p.attestation_format, p.aaguid,
			p.sign_count, p.clone_warning, p.user_present, p.user_verified,
			p.backup_eligible, p.backup_state, p.transports, p.created_at, p.last_used_at,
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
		FROM user_passkeys p
		JOIN users u ON u.id = p.user_id
		WHERE p.credential_id = $1`,
		credentialID,
	).Scan(
		&pk.ID, &pk.UserID, &pk.Name, &pk.CredentialID, &pk.PublicKey,
		&pk.AttestationType, &pk.AttestationFormat, &pk.AAGUID,
		&signCount, &pk.CloneWarning, &pk.UserPresent, &pk.UserVerified,
		&pk.BackupEligible, &pk.BackupState, &pk.Transports, &pk.CreatedAt, &pk.LastUsedAt,
		&user.ID, &user.Username, &user.PasswordHash, &roleStr, &user.Disabled,
		&user.MaxParentalRating, &user.BlockedTags, &user.MaxBitrateBPS,
		&user.MaxActiveSessions, &user.AllowTranscode, &user.AllowDownload,
		&uiPrefsJSON, &user.PolicyVersion, &user.AuthGen, &user.CreatedAt, &user.UpdatedAt,
		&user.AllowedLibraries,
	)
	if err != nil {
		return Passkey{}, User{}, mapPGError(err)
	}
	sc, err := parsePasskeySignCount(signCount)
	if err != nil {
		return Passkey{}, User{}, err
	}
	pk.SignCount = sc
	if pk.Transports == nil {
		pk.Transports = []string{}
	}
	user.Role = Role(roleStr)
	user.UIPrefs, err = unmarshalUIPrefs(uiPrefsJSON)
	if err != nil {
		return Passkey{}, User{}, err
	}
	if user.BlockedTags == nil {
		user.BlockedTags = []string{}
	}
	if user.AllowedLibraries == nil {
		user.AllowedLibraries = []int64{}
	}
	return pk, user, nil
}

func (r *PGRepository) HasUserPasskeys(ctx context.Context, userID int64) (bool, error) {
	if r == nil || r.pool == nil {
		return false, errors.New("identity: nil pg pool")
	}
	var exists bool
	if err := r.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM user_passkeys WHERE user_id = $1)`,
		userID,
	).Scan(&exists); err != nil {
		return false, mapPGError(err)
	}
	return exists, nil
}

func (r *PGRepository) CompletePasskeyLogin(
	ctx context.Context,
	userID, passkeyID int64,
	nextSignCount uint32,
	userPresent, userVerified, backupEligible, backupState bool,
	session Session,
	tokenHash []byte,
) (PasskeyLoginResult, error) {
	if r == nil || r.pool == nil {
		return PasskeyLoginResult{}, errors.New("identity: nil pg pool")
	}
	// Run clone detection and quarantine under a bounded non-cancelable context
	// so an attacker cannot drop TCP mid-flight to evade quarantine or session
	// revocation; legitimate login writes still abort if caller ctx was canceled.
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), passkeyQuarantineTimeout)
	defer cancel()

	tx, err := r.pool.Begin(opCtx)
	if err != nil {
		return PasskeyLoginResult{}, mapPGError(err)
	}
	committed := false
	defer rollbackTx(tx, &committed)

	// Acquire locks starting with the exclusive users row lock (serializing all
	// same-user mutations) followed by user_passkeys and auth_sessions (matching
	// ClearUserPasskeysAtomic; CreatePasskey/DeleteUserPasskey also take users
	// FOR UPDATE first before checking auth_sessions/user_passkeys).
	user, err := scanUserWithLibraries(tx.QueryRow(opCtx, `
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
		WHERE u.id = $1
		FOR UPDATE OF u`,
		userID,
	))
	if err != nil {
		return PasskeyLoginResult{}, err
	}

	var (
		currentCount int64
		isCloned     bool
	)
	if err := tx.QueryRow(opCtx, `
		SELECT sign_count, clone_warning
		FROM user_passkeys
		WHERE id = $1 AND user_id = $2
		FOR UPDATE`,
		passkeyID, userID,
	).Scan(&currentCount, &isCloned); err != nil {
		return PasskeyLoginResult{}, mapPGError(err)
	}

	// Already-quarantined credentials stay rejected without re-bumping auth_gen
	// or repeatedly terminating clean sessions minted by other Passkeys.
	if isCloned {
		return PasskeyLoginResult{User: user}, ErrPasskeyCloned
	}

	nowUTC := session.CreatedAt.UTC()
	if session.CreatedAt.IsZero() {
		nowUTC = time.Now().UTC()
	}

	// W3C WebAuthn §7.2: if either stored or reported sign_count is non-zero,
	// nextSignCount must strictly exceed currentCount; otherwise quarantine the
	// credential and revoke active sessions.
	zeroSynced := currentCount == 0 && nextSignCount == 0
	monotonic := int64(nextSignCount) > currentCount
	if !zeroSynced && !monotonic {
		if _, err := tx.Exec(opCtx, `
			UPDATE user_passkeys
			SET clone_warning = TRUE
			WHERE id = $1`,
			passkeyID,
		); err != nil {
			return PasskeyLoginResult{}, mapPGError(err)
		}
		st, revokedIDs, err := revokeUserSessionsInTx(opCtx, tx, userID, nowUTC)
		if err != nil {
			return PasskeyLoginResult{}, err
		}
		if err := tx.Commit(opCtx); err != nil {
			return PasskeyLoginResult{}, mapPGError(err)
		}
		committed = true
		return PasskeyLoginResult{
			User:              user,
			NewlyQuarantined:  true,
			AuthState:         st,
			RevokedSessionIDs: revokedIDs,
		}, ErrPasskeyCloned
	}

	if user.Disabled {
		return PasskeyLoginResult{}, ErrDisabled
	}
	if session.RequireAdmin && !user.IsAdmin() {
		return PasskeyLoginResult{}, ErrAdminRequired
	}

	// Abort legitimate login before advancing sign_count or persisting a session
	// if the HTTP client already disconnected.
	if err := ctx.Err(); err != nil {
		return PasskeyLoginResult{}, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE user_passkeys
		SET sign_count = $2,
		    user_present = $3,
		    user_verified = user_verified OR $4,
		    backup_eligible = $5,
		    backup_state = $6,
		    last_used_at = $7
		WHERE id = $1`,
		passkeyID,
		int64(nextSignCount),
		userPresent,
		userVerified,
		backupEligible,
		backupState,
		nowUTC,
	); err != nil {
		return PasskeyLoginResult{}, mapPGError(err)
	}

	outSess := session.Clone()
	outSess.UserID = userID
	outSess.CreatedAt = nowUTC
	if outSess.LastSeenAt.IsZero() {
		outSess.LastSeenAt = nowUTC
	}
	if err := tx.QueryRow(ctx, `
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
	).Scan(&outSess.ID, &outSess.CreatedAt); err != nil {
		return PasskeyLoginResult{}, mapPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return PasskeyLoginResult{}, mapPGError(err)
	}
	committed = true
	return PasskeyLoginResult{
		User:    user,
		Session: outSess,
	}, nil
}

func (r *PGRepository) DeleteUserPasskey(ctx context.Context, userID, passkeyID int64, caller PasskeyCallerAuth, now time.Time) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return mapPGError(err)
	}
	committed := false
	defer rollbackTx(tx, &committed)

	if err := verifyCallerAuthInTx(ctx, tx, userID, caller, now); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM user_passkeys
		WHERE id = $1 AND user_id = $2`,
		passkeyID, userID,
	)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return mapPGError(err)
	}
	committed = true
	return nil
}

// ClearUserPasskeysAtomic atomically locks/updates the user row (incrementing
// auth_gen), deletes all bound Passkeys for userID, and revokes all active
// auth_sessions inside a single transaction so a compromised session cannot
// sneak in a new Passkey during administrative recovery.
func (r *PGRepository) ClearUserPasskeysAtomic(ctx context.Context, userID int64, now time.Time) (int64, UserAuthState, []int64, error) {
	if r == nil || r.pool == nil {
		return 0, UserAuthState{}, nil, errors.New("identity: nil pg pool")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, UserAuthState{}, nil, mapPGError(err)
	}
	committed := false
	defer rollbackTx(tx, &committed)

	nowUTC := now
	var st UserAuthState
	if err := tx.QueryRow(ctx, `
		UPDATE users
		SET auth_gen = auth_gen + 1, updated_at = $2
		WHERE id = $1
		RETURNING id, auth_gen, disabled, policy_version`,
		userID, nowUTC,
	).Scan(&st.UserID, &st.AuthGen, &st.Disabled, &st.PolicyVersion); err != nil {
		return 0, UserAuthState{}, nil, mapPGError(err)
	}

	// Lock order matches CompletePasskeyLogin: users -> user_passkeys -> auth_sessions (ASC).
	tag, err := tx.Exec(ctx, `
		DELETE FROM user_passkeys
		WHERE user_id = $1`,
		userID,
	)
	if err != nil {
		return 0, UserAuthState{}, nil, mapPGError(err)
	}

	revokedIDs, err := revokeActiveSessionsAscInTx(ctx, tx, userID, nowUTC)
	if err != nil {
		return 0, UserAuthState{}, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, UserAuthState{}, nil, mapPGError(err)
	}
	committed = true
	return tag.RowsAffected(), st, revokedIDs, nil
}

func revokeUserSessionsInTx(ctx context.Context, tx pgx.Tx, userID int64, nowUTC time.Time) (UserAuthState, []int64, error) {
	var st UserAuthState
	err := tx.QueryRow(ctx, `
		UPDATE users
		SET auth_gen = auth_gen + 1, updated_at = $2
		WHERE id = $1
		RETURNING id, auth_gen, disabled, policy_version`,
		userID, nowUTC,
	).Scan(&st.UserID, &st.AuthGen, &st.Disabled, &st.PolicyVersion)
	if err != nil {
		return UserAuthState{}, nil, mapPGError(err)
	}
	revokedIDs, err := revokeActiveSessionsAscInTx(ctx, tx, userID, nowUTC)
	if err != nil {
		return UserAuthState{}, nil, err
	}
	return st, revokedIDs, nil
}

func revokeActiveSessionsAscInTx(ctx context.Context, tx pgx.Tx, userID int64, nowUTC time.Time) ([]int64, error) {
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
		return nil, mapPGError(err)
	}
	var revokedIDs []int64
	for rows.Next() {
		var sid int64
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return nil, err
		}
		revokedIDs = append(revokedIDs, sid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	return revokedIDs, nil
}
