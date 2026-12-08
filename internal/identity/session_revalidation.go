package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// RevalidateSession refreshes a principal that Resolve previously authenticated
// as an Emby login or application key. Callers must pass that trusted context,
// never identifiers supplied by an unauthenticated client. This operation is
// not an alternative login mechanism and does not require retaining the token.
//
// The session-owner pair is fixed; account state, role, policy, configuration,
// client metadata, and timestamps come entirely from the database. Demotion
// removes elevated permissions while retaining an otherwise valid Emby login.
// Revalidation does not record activity or extend expiration; callers may use
// TouchClientSession separately when the authenticated connection demonstrates activity.
func (s *Store) RevalidateSession(ctx context.Context, previouslyAuthenticated Principal) (Principal, error) {
	return revalidateSession(ctx, s.pool, previouslyAuthenticated)
}

// RevalidateSessionAuthority applies the same current authentication checks as
// RevalidateSession but omits account display fields, password-presence flags,
// and Configuration. It retains user identity, role, policy, client metadata,
// peer, expiration, and activity facts for consumers that need only authority.
// The previous principal must come from a trusted authentication operation.
func (s *Store) RevalidateSessionAuthority(ctx context.Context, previouslyAuthenticated Principal) (Principal, error) {
	return revalidateSessionProjection(ctx, s.pool, previouslyAuthenticated, false)
}

// ResolveSessionByID resolves an active Emby login session (when userID is
// non-empty) or active application-key session (when userID is empty) from a
// trusted server-signed session identifier. Revoked, expired, disabled, or
// policy-denied sessions are rejected with ErrUnauthorized.
func (s *Store) ResolveSessionByID(ctx context.Context, sessionID, userID, peerIP string) (Principal, error) {
	if s == nil || s.pool == nil || !validRevalidationID(sessionID) {
		return Principal{}, ErrUnauthorized
	}
	if userID != "" {
		return s.RevalidateSession(ctx, Principal{
			Kind:      "emby",
			SessionID: sessionID,
			User:      User{ID: userID},
			PeerIP:    peerIP,
		})
	}
	principal, err := scanApplicationKeyPrincipal(s.pool.QueryRow(ctx, `SELECT k.id, a.id, c.id,
		c.client_name, c.device_id, c.device_name, c.client_version, c.last_seen_at
		FROM sessions a JOIN application_keys k ON k.credential_id = a.id
		JOIN application_key_clients c ON c.credential_id = a.id
			AND c.client_name = a.client_name AND c.device_id = a.device_id
		WHERE a.id = $1 AND a.kind = 'application_key'
		AND a.user_id IS NULL AND a.expires_at IS NULL AND a.revoked_at IS NULL`,
		sessionID))
	if err != nil {
		return Principal{}, err
	}
	principal.PeerIP = peerIP
	return principal, nil
}

type sessionRevalidationQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func revalidateSession(ctx context.Context, query sessionRevalidationQuerier, previouslyAuthenticated Principal) (Principal, error) {
	return revalidateSessionProjection(ctx, query, previouslyAuthenticated, true)
}

func revalidateSessionProjection(ctx context.Context, query sessionRevalidationQuerier, previouslyAuthenticated Principal, fullUser bool) (Principal, error) {
	principal, _, err := revalidateSessionObservation(ctx, query, previouslyAuthenticated, fullUser)
	return principal, err
}

func revalidateSessionObservation(ctx context.Context, query sessionRevalidationQuerier, previouslyAuthenticated Principal, fullUser bool) (Principal, SessionObservation, error) {
	if previouslyAuthenticated.IsApplicationKey() {
		if !validRevalidationID(previouslyAuthenticated.SessionID) || !validRevalidationID(previouslyAuthenticated.ClientSessionID) {
			return Principal{}, SessionObservation{}, ErrUnauthorized
		}
		principal, err := scanApplicationKeyPrincipal(query.QueryRow(ctx, `SELECT k.id, a.id, c.id,
			c.client_name, c.device_id, c.device_name, c.client_version, c.last_seen_at
			FROM sessions a JOIN application_keys k ON k.credential_id = a.id
			JOIN application_key_clients c ON c.credential_id = a.id AND c.id = $3
			WHERE a.id = $1 AND k.id = $2 AND a.kind = 'application_key'
			AND a.user_id IS NULL AND a.expires_at IS NULL AND a.revoked_at IS NULL`,
			previouslyAuthenticated.SessionID, previouslyAuthenticated.ApplicationKeyID, previouslyAuthenticated.ClientSessionID))
		if err != nil {
			return Principal{}, SessionObservation{}, err
		}
		principal.PeerIP = previouslyAuthenticated.PeerIP
		return principal, SessionObservation{valid: true, applicationKey: true}, nil
	}
	if previouslyAuthenticated.Kind != "emby" || previouslyAuthenticated.ApplicationKeyID != 0 || previouslyAuthenticated.ClientSessionID != "" ||
		!validRevalidationID(previouslyAuthenticated.SessionID) ||
		!validRevalidationID(previouslyAuthenticated.User.ID) {
		return Principal{}, SessionObservation{}, ErrUnauthorized
	}
	var principal Principal
	var observedAt time.Time
	columns := `u.id, u.is_administrator, u.is_disabled, u.policy, authentication.id,
		authentication.client_name, authentication.device_id, COALESCE(d.custom_name, authentication.device_name),
		authentication.client_version, authentication.kind, authentication.expires_at,
		authentication.last_seen_at, clock_timestamp()`
	destinations := []any{&principal.User.ID, &principal.User.IsAdministrator, &principal.User.IsDisabled,
		&principal.User.Policy, &principal.SessionID, &principal.Client.Name, &principal.Client.DeviceID,
		&principal.Client.Device, &principal.Client.Version, &principal.Kind, &principal.ExpiresAt,
		&principal.LastSeenAt, &observedAt}
	if fullUser {
		columns += `, u.name, u.has_password, u.created_at, u.configuration,
			u.local_password_hash IS NOT NULL, u.profile_pin_ciphertext IS NOT NULL`
		destinations = append(destinations, &principal.User.Name, &principal.User.HasPassword,
			&principal.User.CreatedAt, &principal.User.Configuration, &principal.User.HasLocalPassword, &principal.User.HasProfilePin)
	}
	err := query.QueryRow(ctx, `SELECT `+columns+`
		FROM sessions authentication JOIN users u ON u.id = authentication.user_id
		LEFT JOIN devices d ON authentication.device_registry_id IS NOT NULL AND d.id = authentication.device_registry_id AND d.deleted_at IS NULL
		WHERE authentication.id = $1 AND authentication.user_id = $2
		AND authentication.kind = 'emby' AND authentication.revoked_at IS NULL
		AND authentication.expires_at > clock_timestamp() AND NOT u.is_disabled
		AND (NOT authentication.local_auth OR $3)`,
		pgx.QueryExecModeCacheStatement,
		previouslyAuthenticated.SessionID, previouslyAuthenticated.User.ID, IsLocalPeer(previouslyAuthenticated.PeerIP)).
		Scan(destinations...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, SessionObservation{}, ErrUnauthorized
	}
	if err != nil {
		return Principal{}, SessionObservation{}, fmt.Errorf("revalidate authenticated Emby session: %w", err)
	}
	principal.PeerIP = previouslyAuthenticated.PeerIP
	observation, err := observeRevalidatedSessionAt(principal, observedAt)
	if err != nil {
		return Principal{}, SessionObservation{}, err
	}
	return principal, observation, nil
}

func validRevalidationID(value string) bool {
	return value != "" && len(value) <= maxClientFieldBytes && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && strings.IndexFunc(value, unicode.IsControl) < 0
}
