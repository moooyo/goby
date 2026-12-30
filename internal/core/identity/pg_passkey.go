package identity

import (
	"context"
	"errors"
	"time"
)

func (r *PGRepository) CreatePasskey(ctx context.Context, pk Passkey) (Passkey, error) {
	if r == nil || r.pool == nil {
		return Passkey{}, errors.New("identity: nil pg pool")
	}
	out := pk.Clone()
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

	err := r.pool.QueryRow(ctx, `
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
		if signCount > 0 {
			pk.SignCount = uint32(signCount)
		}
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
	if signCount > 0 {
		pk.SignCount = uint32(signCount)
	}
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

func (r *PGRepository) UpdatePasskeyAfterLogin(
	ctx context.Context,
	passkeyID int64,
	expectedSignCount, nextSignCount uint32,
	cloneWarning, userPresent, userVerified, backupEligible, backupState bool,
	usedAt time.Time,
) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	if cloneWarning {
		tag, err := r.pool.Exec(ctx, `
			UPDATE user_passkeys
			SET clone_warning = TRUE
			WHERE id = $1`,
			passkeyID,
		)
		if err != nil {
			return mapPGError(err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	}

	// Atomically enforce monotonic sign_count progression so concurrent logins
	// cannot regress sign_count or bypass clone detection. Synced passkeys that
	// keep sign_count == 0 on both stored and incoming records remain allowed.
	tag, err := r.pool.Exec(ctx, `
		UPDATE user_passkeys
		SET sign_count = $3,
		    user_present = $4,
		    user_verified = user_verified OR $5,
		    backup_eligible = $6,
		    backup_state = $7,
		    last_used_at = $8
		WHERE id = $1
		  AND NOT clone_warning
		  AND (
		      (sign_count = 0 AND $3 = 0)
		      OR (sign_count = $2 AND $3 > sign_count)
		  )`,
		passkeyID,
		int64(expectedSignCount),
		int64(nextSignCount),
		userPresent,
		userVerified,
		backupEligible,
		backupState,
		usedAt.UTC(),
	)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}

	// Inspect why the atomic CAS rejected the update: missing row, previously
	// flagged clone, or concurrent counter regression/reuse.
	var (
		currentCount int64
		isCloned     bool
	)
	if err := r.pool.QueryRow(ctx, `
		SELECT sign_count, clone_warning
		FROM user_passkeys
		WHERE id = $1`,
		passkeyID,
	).Scan(&currentCount, &isCloned); err != nil {
		return mapPGError(err)
	}
	if !isCloned && (int64(nextSignCount) <= currentCount && (currentCount > 0 || nextSignCount > 0)) {
		_, _ = r.pool.Exec(ctx, `UPDATE user_passkeys SET clone_warning = TRUE WHERE id = $1`, passkeyID)
	}
	return ErrPasskeyCloned
}

func (r *PGRepository) DeleteUserPasskey(ctx context.Context, userID, passkeyID int64) error {
	if r == nil || r.pool == nil {
		return errors.New("identity: nil pg pool")
	}
	tag, err := r.pool.Exec(ctx, `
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
	return nil
}

func (r *PGRepository) DeleteAllUserPasskeys(ctx context.Context, userID int64) (int64, error) {
	if r == nil || r.pool == nil {
		return 0, errors.New("identity: nil pg pool")
	}
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM user_passkeys
		WHERE user_id = $1`,
		userID,
	)
	if err != nil {
		return 0, mapPGError(err)
	}
	return tag.RowsAffected(), nil
}
