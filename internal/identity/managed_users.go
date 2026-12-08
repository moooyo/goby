package identity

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
	"github.com/moooyo/goby/internal/activity"
	"github.com/moooyo/goby/internal/notificationjournal"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrRevisionConflict  = errors.New("user revision conflict")
	ErrLastAdministrator = errors.New("the last enabled administrator cannot be disabled, demoted, or deleted")
)

const (
	// Every managed mutation takes this lock before locking any account. It also
	// serializes the enabled-administrator count with competing role changes and
	// prevents crossed-lock deadlocks across reciprocal admin/session/vault writes.
	// Read-only paths (GetManagedUser, application-key metadata reads, ordinary
	// device renames, non-PIN preference updates) bypass this lock.
	managedUsersLockID int64 = 4919415424202458192
	maxManagedFolders        = 256
)

// ManagementLockMetrics captures managedUsersLockID advisory-lock contention
// across serialized identity management transactions.
type ManagementLockMetrics struct {
	Acquisitions    uint64
	WaitNanoseconds uint64
	Waiting         int64
}

type managementLockStats struct {
	acquisitions atomic.Uint64
	waitNanos    atomic.Uint64
	waiting      atomic.Int64
}

// acquireManagementLock takes the global managedUsersLockID advisory lock for
// the current transaction while recording lock-wait contention metrics.
func (s *Store) acquireManagementLock(ctx context.Context, tx pgx.Tx) error {
	if s != nil {
		s.managementLock.waiting.Add(1)
	}
	waitStart := time.Now()
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", managedUsersLockID)
	waited := time.Since(waitStart)
	if s != nil {
		s.managementLock.waiting.Add(-1)
		if err == nil {
			s.managementLock.acquisitions.Add(1)
		}
		if waited > 0 {
			s.managementLock.waitNanos.Add(uint64(waited.Nanoseconds()))
		}
	}
	return err
}

// ManagementLockMetrics returns a zero-I/O point-in-time snapshot of
// managedUsersLockID acquisition volume and wait contention.
func (s *Store) ManagementLockMetrics() ManagementLockMetrics {
	if s == nil {
		return ManagementLockMetrics{}
	}
	return ManagementLockMetrics{
		Acquisitions:    s.managementLock.acquisitions.Load(),
		WaitNanoseconds: s.managementLock.waitNanos.Load(),
		Waiting:         s.managementLock.waiting.Load(),
	}
}

// ManagedUser adds an optimistic revision and an editable policy projection.
// User.Policy remains internal and must not be exposed by native API adapters.
type ManagedUser struct {
	User     User
	Revision int64
	Policy   ManagedPolicy
}

// ManagedUserUpdate is a complete replacement of the supported account fields.
type ManagedUserUpdate struct {
	Revision        int64
	Name            string
	IsAdministrator bool
	IsDisabled      bool
	Policy          ManagedPolicy
}

// ManagedUserMutation reports whether this mutation revoked its own caller.
type ManagedUserMutation struct {
	User                  ManagedUser
	CurrentSessionRevoked bool
	RevokedSessionIDs     []string `json:"-"`
}

// ManagedUserDeletion contains only committed deletion facts. Session IDs are
// internal cleanup handles, never a native response or credential value.
type ManagedUserDeletion struct {
	CurrentSessionRevoked bool
	RevokedSessionIDs     []string
	CollectionsChanged    bool `json:"-"`
}

type managedUserMutationLocks struct {
	target           ManagedUser
	targetSessionIDs []string
}

// ManagedUserValidationError carries safe field messages for native forms.
type ManagedUserValidationError struct {
	Fields map[string]string
}

func (e *ManagedUserValidationError) Error() string {
	return "invalid managed user input"
}

func (e *ManagedUserValidationError) Unwrap() error {
	return ErrInvalidInput
}

// GetManagedUser reads editable configuration without applying effective-role
// overrides. Missing supported flags retain the existing permissive defaults;
// malformed stored values are projected conservatively.
func (s *Store) GetManagedUser(ctx context.Context, id string) (ManagedUser, error) {
	user, err := scanManagedUser(s.pool.QueryRow(ctx, "SELECT "+userColumns+", management_revision FROM users WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedUser{}, ErrNotFound
	}
	if err != nil {
		return ManagedUser{}, fmt.Errorf("get managed user: %w", err)
	}
	return user, nil
}

// CreateManagedUser creates an account only while its trusted administrator
// session remains authorized inside the same transaction as the insertion.
func (s *Store) CreateManagedUser(ctx context.Context, actor Principal, name, password string, isAdministrator bool) (User, error) {
	name, normalized, err := normalizeName(name)
	if err != nil {
		return User{}, managedUserFieldError("Name", managedInputMessage(err))
	}
	if err := validatePassword(password, isAdministrator); err != nil {
		return User{}, managedUserFieldError("Password", managedInputMessage(err))
	}
	if !validManagedActor(actor) {
		return User{}, ErrUnauthorized
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), passwordCost)
	if err != nil {
		return User{}, fmt.Errorf("hash managed user password: %w", err)
	}
	id, err := randomID()
	if err != nil {
		return User{}, err
	}
	tx, err := s.beginManagedUserCreation(ctx, actor)
	if err != nil {
		return User{}, err
	}
	defer rollback(tx)
	user, err := scanUser(tx.QueryRow(ctx, `INSERT INTO users
		(id, name, normalized_name, password_hash, has_password, is_administrator)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+userColumns,
		id, name, normalized, string(hash), password != "", isAdministrator))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "users_normalized_name_key" {
		return User{}, managedUserFieldError("Name", "username is already in use")
	}
	if err != nil {
		return User{}, fmt.Errorf("create managed user: %w", err)
	}
	auditActor, err := identityActivityActor(actor)
	if err != nil {
		return User{}, err
	}
	if err := activity.Record(ctx, tx, activity.Event{
		Action: activity.ActionUserCreated, Source: identityActivitySource(actor.Kind), Actor: auditActor,
		Resource: activity.Resource{Kind: activity.ResourceUser, ID: user.ID}, Revision: 1, Count: 1,
		ChangedFields: []activity.Field{activity.FieldName, activity.FieldIsAdministrator},
	}); err != nil {
		return User{}, err
	}
	if err := recheckManagedMutation(ctx, tx, actor, false, nil); err != nil {
		return User{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, fmt.Errorf("commit managed user creation: %w", err)
	}
	return user, nil
}

// UpdateManagedUser accepts only a Principal previously authenticated by
// Resolve as a native or Emby administrator login. It rechecks that session and current
// database role inside the mutation transaction; caller-supplied role snapshots
// never authorize an update.
func (s *Store) UpdateManagedUser(ctx context.Context, actor Principal, id string, input ManagedUserUpdate) (ManagedUserMutation, error) {
	name, normalized, policy, err := validateManagedUserUpdate(input)
	if err != nil {
		return ManagedUserMutation{}, err
	}
	tx, locked, err := s.beginManagedUserMutation(ctx, actor, id, false)
	if err != nil {
		return ManagedUserMutation{}, err
	}
	defer rollback(tx)
	current := locked.target
	if current.Revision != input.Revision {
		return ManagedUserMutation{}, ErrRevisionConflict
	}
	if input.IsAdministrator && !current.User.HasPassword {
		return ManagedUserMutation{}, managedUserFieldError("IsAdministrator", "administrator password is required before promotion")
	}
	if current.User.IsAdministrator && !current.User.IsDisabled && (!input.IsAdministrator || input.IsDisabled) {
		var administrators int64
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM users WHERE is_administrator AND NOT is_disabled").Scan(&administrators); err != nil {
			return ManagedUserMutation{}, fmt.Errorf("count enabled administrators: %w", err)
		}
		if administrators <= 1 {
			return ManagedUserMutation{}, ErrLastAdministrator
		}
	}
	if err := validateManagedLibraries(ctx, tx, policy.EnabledFolders); err != nil {
		return ManagedUserMutation{}, err
	}
	if err := validateManagedDeletionFolders(ctx, tx, policy.EnableContentDeletionFromFolders, current.Policy.EnableContentDeletionFromFolders); err != nil {
		return ManagedUserMutation{}, err
	}
	if err := validateSelectedUnratedCategories(policy.BlockUnratedItems, current.Policy.BlockUnratedItems); err != nil {
		return ManagedUserMutation{}, err
	}
	encodedPolicy, err := json.Marshal(policy)
	if err != nil {
		return ManagedUserMutation{}, fmt.Errorf("encode managed user policy: %w", err)
	}
	updated, err := scanManagedUser(tx.QueryRow(ctx, `UPDATE users SET name = $2,
		normalized_name = $3, is_administrator = $4, is_disabled = $5,
		policy = (CASE WHEN jsonb_typeof(policy) = 'object' THEN policy ELSE '{}'::jsonb END)
			|| $6::jsonb || jsonb_build_object('IsAdministrator', $4::boolean, 'IsDisabled', $5::boolean),
		management_revision = management_revision + 1, updated_at = clock_timestamp()
		WHERE id = $1 RETURNING `+userColumns+", management_revision",
		id, name, normalized, input.IsAdministrator, input.IsDisabled, encodedPolicy))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "users_normalized_name_key" {
		return ManagedUserMutation{}, managedUserFieldError("Name", "username is already in use")
	}
	if err != nil {
		return ManagedUserMutation{}, fmt.Errorf("update managed user: %w", err)
	}
	result := ManagedUserMutation{User: updated}
	if input.IsDisabled || (current.User.IsAdministrator && !input.IsAdministrator) {
		result.CurrentSessionRevoked, result.RevokedSessionIDs, err = revokeManagedUserSessions(ctx, tx, actor, id, input.IsDisabled)
		if err != nil {
			return ManagedUserMutation{}, err
		}
	}
	auditActor, err := identityActivityActor(actor)
	if err != nil {
		return ManagedUserMutation{}, err
	}
	if err := activity.Record(ctx, tx, activity.Event{
		Action: activity.ActionUserUpdated, Source: identityActivitySource(actor.Kind), Actor: auditActor,
		Resource: activity.Resource{Kind: activity.ResourceUser, ID: id}, Revision: updated.Revision, Count: 1,
		ChangedFields: managedUserActivityFields(current, updated),
	}); err != nil {
		return ManagedUserMutation{}, err
	}
	if err := recheckManagedMutation(ctx, tx, actor, id == actor.User.ID, current.User.Policy); err != nil {
		return ManagedUserMutation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ManagedUserMutation{}, fmt.Errorf("commit managed user update: %w", err)
	}
	return result, nil
}

// ResetManagedUserPassword replaces the password and revokes every old target
// session in the same transaction. Password validation follows CreateUser:
// administrators require a password, while ordinary accounts may use an empty
// one. API adapters may impose a stricter nonempty-password requirement.
func (s *Store) ResetManagedUserPassword(ctx context.Context, actor Principal, id string, revision int64, password string) (ManagedUserMutation, error) {
	if revision < 1 {
		return ManagedUserMutation{}, managedUserFieldError("Revision", "revision must be a positive integer")
	}
	if err := validatePassword(password, false); err != nil {
		return ManagedUserMutation{}, managedUserFieldError("Password", managedInputMessage(err))
	}
	if !validManagedActor(actor) {
		return ManagedUserMutation{}, ErrUnauthorized
	}
	// Expensive hashing never holds account, session, or advisory locks.
	hash, err := bcrypt.GenerateFromPassword([]byte(password), passwordCost)
	if err != nil {
		return ManagedUserMutation{}, fmt.Errorf("hash managed user password: %w", err)
	}
	tx, locked, err := s.beginManagedUserMutation(ctx, actor, id, false)
	if err != nil {
		return ManagedUserMutation{}, err
	}
	defer rollback(tx)
	current := locked.target
	if current.Revision != revision {
		return ManagedUserMutation{}, ErrRevisionConflict
	}
	if err := validatePassword(password, current.User.IsAdministrator); err != nil {
		return ManagedUserMutation{}, managedUserFieldError("Password", managedInputMessage(err))
	}
	updated, err := scanManagedUser(tx.QueryRow(ctx, `UPDATE users SET password_hash = $2,
		has_password = $3, management_revision = management_revision + 1,
		local_credentials_revision=local_credentials_revision+1,
		configuration_revision=configuration_revision+CASE WHEN local_password_hash IS NOT NULL OR profile_pin_ciphertext IS NOT NULL
			OR configuration @> '{"EnableLocalPassword":true}'::jsonb THEN 1 ELSE 0 END,
		configuration=CASE WHEN local_password_hash IS NOT NULL OR profile_pin_ciphertext IS NOT NULL
			OR configuration @> '{"EnableLocalPassword":true}'::jsonb
			THEN (configuration-'ProfilePin') || '{"EnableLocalPassword":false}'::jsonb ELSE configuration END,
		local_password_hash=NULL,profile_pin_ciphertext=NULL,local_password_failures=0,local_password_blocked_until=NULL,
		policy = CASE WHEN jsonb_typeof(policy) = 'object' THEN policy
			|| jsonb_build_object('IsAdministrator', is_administrator, 'IsDisabled', is_disabled) ELSE policy END,
		updated_at = clock_timestamp() WHERE id = $1 RETURNING `+userColumns+", management_revision",
		id, string(hash), password != ""))
	if err != nil {
		return ManagedUserMutation{}, fmt.Errorf("reset managed user password: %w", err)
	}
	revoked, revokedSessionIDs, err := revokeManagedUserSessions(ctx, tx, actor, id, true)
	if err != nil {
		return ManagedUserMutation{}, err
	}
	auditActor, err := identityActivityActor(actor)
	if err != nil {
		return ManagedUserMutation{}, err
	}
	if err := activity.Record(ctx, tx, activity.Event{
		Action: activity.ActionUserPasswordReset, Source: identityActivitySource(actor.Kind), Actor: auditActor,
		Resource: activity.Resource{Kind: activity.ResourceUser, ID: id}, Revision: updated.Revision, Count: 1,
	}); err != nil {
		return ManagedUserMutation{}, err
	}
	if err := recheckManagedMutation(ctx, tx, actor, id == actor.User.ID, current.User.Policy); err != nil {
		return ManagedUserMutation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ManagedUserMutation{}, fmt.Errorf("commit managed user password reset: %w", err)
	}
	return ManagedUserMutation{User: updated, CurrentSessionRevoked: revoked, RevokedSessionIDs: revokedSessionIDs}, nil
}

// DeleteManagedUser removes an account and its FK-owned state atomically with
// an audit event. Account management serialization prevents competing requests
// from deleting or demoting the last enabled administrator.
func (s *Store) DeleteManagedUser(ctx context.Context, actor Principal, id string, revision int64) (ManagedUserDeletion, error) {
	if revision < 1 {
		return ManagedUserDeletion{}, managedUserFieldError("Revision", "revision must be a positive integer")
	}
	tx, locked, err := s.beginManagedUserMutation(ctx, actor, id, true)
	if err != nil {
		return ManagedUserDeletion{}, err
	}
	defer rollback(tx)
	current := locked.target
	if err := CheckAdministrator(ctx, tx, actor, managedAdministratorAudience(actor), false); err != nil {
		return ManagedUserDeletion{}, err
	}
	if current.Revision != revision {
		return ManagedUserDeletion{}, ErrRevisionConflict
	}
	if current.User.IsAdministrator && !current.User.IsDisabled {
		var administrators int64
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM users WHERE is_administrator AND NOT is_disabled").Scan(&administrators); err != nil {
			return ManagedUserDeletion{}, fmt.Errorf("count administrators before user deletion: %w", err)
		}
		if administrators <= 1 {
			return ManagedUserDeletion{}, ErrLastAdministrator
		}
	}
	var actorExpiresAt time.Time
	var actorDeviceID string
	if id == actor.User.ID {
		// Read before the self-deletion cascade removes the locked credential.
		// A Principal expiry snapshot cannot authorize the final clock check.
		if err := tx.QueryRow(ctx, "SELECT expires_at, device_id FROM sessions WHERE id = $1 AND user_id = $2", actor.SessionID, actor.User.ID).Scan(&actorExpiresAt, &actorDeviceID); err != nil {
			return ManagedUserDeletion{}, fmt.Errorf("read locked deletion authority expiry: %w", err)
		}
	}
	result := ManagedUserDeletion{
		CurrentSessionRevoked: id == actor.User.ID,
		RevokedSessionIDs:     locked.targetSessionIDs,
	}
	// Account locks also fence new collection ownership/share references. Keep
	// this pre-cascade fact in the committed result: ordinary account deletion
	// must not force unrelated catalog subscribers to disconnect and resync.
	if err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM media_collections WHERE owner_id = $1)
		OR EXISTS (SELECT 1 FROM media_collection_shares WHERE user_id = $1)`, id).Scan(&result.CollectionsChanged); err != nil {
		return ManagedUserDeletion{}, fmt.Errorf("read deleted user collection effects: %w", err)
	}
	var notificationReferences []notificationjournal.Reference
	if result.CollectionsChanged {
		notificationReferences, err = deletedUserCollectionNotificationReferences(ctx, tx, id)
		if err != nil {
			return ManagedUserDeletion{}, err
		}
	}
	deleted, err := tx.Exec(ctx, "DELETE FROM users WHERE id = $1 AND management_revision = $2", id, revision)
	if err != nil {
		return ManagedUserDeletion{}, fmt.Errorf("delete managed user: %w", err)
	}
	if deleted.RowsAffected() != 1 {
		return ManagedUserDeletion{}, ErrRevisionConflict
	}
	auditActor, err := identityActivityActor(actor)
	if err != nil {
		return ManagedUserDeletion{}, err
	}
	if err := activity.Record(ctx, tx, activity.Event{
		Action: activity.ActionUserDeleted, Source: identityActivitySource(actor.Kind), Actor: auditActor,
		Resource: activity.Resource{Kind: activity.ResourceUser, ID: id}, Revision: revision, Count: 1,
	}); err != nil {
		return ManagedUserDeletion{}, err
	}
	if len(notificationReferences) != 0 {
		if err := notificationjournal.RecordCatalog(ctx, tx, notificationjournal.NewID(), notificationReferences, false); err != nil {
			return ManagedUserDeletion{}, err
		}
	}
	if result.CurrentSessionRevoked {
		// The locked account and session were removed by this exact DELETE. Their
		// role/revocation cannot change concurrently, but the database clock can.
		var unexpired bool
		var observedAt time.Time
		if err := tx.QueryRow(ctx, "SELECT $1::timestamptz > clock_timestamp(), clock_timestamp()", actorExpiresAt).Scan(&unexpired, &observedAt); err != nil {
			return ManagedUserDeletion{}, fmt.Errorf("recheck self-deletion authority expiry: %w", err)
		}
		if !unexpired || (actor.Kind == "emby" && !loginPolicyAllows(current.User.Policy, actorDeviceID, observedAt)) {
			return ManagedUserDeletion{}, ErrUnauthorized
		}
	} else if err := CheckAdministrator(ctx, tx, actor, managedAdministratorAudience(actor), false); err != nil {
		return ManagedUserDeletion{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ManagedUserDeletion{}, fmt.Errorf("commit managed user deletion: %w", err)
	}
	return result, nil
}

func (s *Store) beginManagedUserCreation(ctx context.Context, actor Principal) (pgx.Tx, error) {
	if !validManagedActor(actor) {
		return nil, ErrUnauthorized
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("begin managed user creation: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			rollback(tx)
		}
	}()
	if err := s.acquireManagementLock(ctx, tx); err != nil {
		return nil, fmt.Errorf("lock managed user mutations: %w", err)
	}
	// Creation retains management serialization without modifying its actor.
	// Shared account and credential locks admit other authorization readers.
	var administrator bool
	err = tx.QueryRow(ctx, "SELECT is_administrator AND NOT is_disabled FROM users WHERE id = $1 FOR SHARE", actor.User.ID).Scan(&administrator)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, fmt.Errorf("lock managed user creation actor: %w", err)
	}
	// Managed mutations classify a demoted Emby actor as unauthorized, before
	// the common administrator check can classify it as a forbidden client.
	if !administrator {
		return nil, ErrUnauthorized
	}
	var sessionID string
	err = tx.QueryRow(ctx, "SELECT id FROM sessions WHERE id = $1 AND user_id = $2 FOR SHARE", actor.SessionID, actor.User.ID).Scan(&sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, fmt.Errorf("lock managed user creation session: %w", err)
	}
	if err := CheckAdministrator(ctx, tx, actor, managedAdministratorAudience(actor), false); err != nil {
		return nil, err
	}
	ok = true
	return tx, nil
}

func (s *Store) beginManagedUserMutation(ctx context.Context, actor Principal, id string, lockTargetSessions bool) (pgx.Tx, managedUserMutationLocks, error) {
	if !validManagedActor(actor) {
		return nil, managedUserMutationLocks{}, ErrUnauthorized
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, managedUserMutationLocks{}, fmt.Errorf("begin managed user mutation: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			rollback(tx)
		}
	}()
	if err := s.acquireManagementLock(ctx, tx); err != nil {
		return nil, managedUserMutationLocks{}, fmt.Errorf("lock managed user mutations: %w", err)
	}
	// FOR UPDATE conflicts with Authenticate's FOR SHARE while preserving a
	// deterministic account order for actor/target pairs in either direction.
	rows, err := tx.Query(ctx, "SELECT "+userColumns+", management_revision FROM users WHERE id = ANY($1::text[]) ORDER BY id FOR UPDATE", []string{actor.User.ID, id})
	if err != nil {
		return nil, managedUserMutationLocks{}, fmt.Errorf("lock managed user accounts: %w", err)
	}
	users := make(map[string]ManagedUser, 2)
	for rows.Next() {
		user, err := scanManagedUser(rows)
		if err != nil {
			rows.Close()
			return nil, managedUserMutationLocks{}, fmt.Errorf("read locked managed user: %w", err)
		}
		users[user.User.ID] = user
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, managedUserMutationLocks{}, fmt.Errorf("read managed user accounts: %w", err)
	}
	account, found := users[actor.User.ID]
	if !found || account.User.IsDisabled || !account.User.IsAdministrator {
		return nil, managedUserMutationLocks{}, ErrUnauthorized
	}
	var sessionID string
	var targetSessionIDs []string
	if lockTargetSessions {
		// Deletion locks all affected credentials in one deterministic order.
		// Account locks prevent new target logins while this set is consumed.
		targetSessionIDs = make([]string, 0)
		sessions, err := tx.Query(ctx, `SELECT id, (user_id = $3) FROM sessions
			WHERE (id = $1 AND user_id = $2) OR user_id = $3 ORDER BY id FOR UPDATE`, actor.SessionID, actor.User.ID, id)
		if err != nil {
			return nil, managedUserMutationLocks{}, fmt.Errorf("lock deleted user sessions: %w", err)
		}
		for sessions.Next() {
			var lockedID string
			var targetSession bool
			if err := sessions.Scan(&lockedID, &targetSession); err != nil {
				sessions.Close()
				return nil, managedUserMutationLocks{}, fmt.Errorf("read locked deletion session: %w", err)
			}
			if targetSession {
				targetSessionIDs = append(targetSessionIDs, lockedID)
			}
			if lockedID == actor.SessionID {
				sessionID = lockedID
			}
		}
		sessions.Close()
		if err := sessions.Err(); err != nil {
			return nil, managedUserMutationLocks{}, fmt.Errorf("read locked deletion sessions: %w", err)
		}
		if sessionID == "" {
			return nil, managedUserMutationLocks{}, ErrUnauthorized
		}
	} else {
		err = tx.QueryRow(ctx, `SELECT id FROM sessions WHERE id = $1 AND user_id = $2 FOR UPDATE`, actor.SessionID, actor.User.ID).Scan(&sessionID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, managedUserMutationLocks{}, ErrUnauthorized
	}
	if err != nil {
		return nil, managedUserMutationLocks{}, fmt.Errorf("lock managed user actor session: %w", err)
	}
	// Check the clock after acquiring all authentication locks: a queued session
	// may expire or be revoked while waiting for its account/session row.
	var authorized bool
	var deviceID string
	var observedAt time.Time
	if actor.Kind == "emby" {
		err = tx.QueryRow(ctx, `SELECT revoked_at IS NULL AND expires_at > clock_timestamp(),
			device_id, clock_timestamp() FROM sessions WHERE id = $1 AND user_id = $2 AND kind = $3`,
			sessionID, actor.User.ID, actor.Kind).Scan(&authorized, &deviceID, &observedAt)
	} else {
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sessions
			WHERE id = $1 AND user_id = $2 AND kind = $3 AND revoked_at IS NULL
			AND expires_at > clock_timestamp())`, sessionID, actor.User.ID, actor.Kind).Scan(&authorized)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, managedUserMutationLocks{}, ErrUnauthorized
	}
	if err != nil {
		return nil, managedUserMutationLocks{}, fmt.Errorf("revalidate managed user actor: %w", err)
	}
	if !authorized {
		return nil, managedUserMutationLocks{}, ErrUnauthorized
	}
	if actor.Kind == "emby" {
		policy, err := ParseRuntimePolicy(account.User.Policy)
		if err != nil || !parsedLoginPolicyAllows(policy, account.User.Policy, deviceID, observedAt) ||
			(!policy.EnableRemoteAccess && !IsLocalPeer(actor.PeerIP)) {
			return nil, managedUserMutationLocks{}, ErrUnauthorized
		}
	}
	target, found := users[id]
	if !found {
		return nil, managedUserMutationLocks{}, ErrNotFound
	}
	ok = true
	return tx, managedUserMutationLocks{target: target, targetSessionIDs: targetSessionIDs}, nil
}

func validManagedActor(actor Principal) bool {
	return (actor.Kind == "admin" || actor.Kind == "emby") && actor.ApplicationKeyID == 0 && actor.ClientSessionID == "" &&
		validRevalidationID(actor.User.ID) && validRevalidationID(actor.SessionID)
}

func managedAdministratorAudience(actor Principal) AdministratorAudience {
	if actor.Kind == "emby" {
		return AdministratorEmby
	}
	return AdministratorNative
}

func recheckManagedMutation(ctx context.Context, tx pgx.Tx, actor Principal, selfMutation bool, policyBefore json.RawMessage) error {
	if !selfMutation {
		return CheckAdministrator(ctx, tx, actor, managedAdministratorAudience(actor), false)
	}
	// This transaction already locked and authorized the actor, and it alone
	// can have changed its own role, policy or revocation while those locks are
	// held. Expiration still advances and is checked after audit persistence.
	var unexpired bool
	var deviceID string
	var observedAt time.Time
	if err := tx.QueryRow(ctx, `SELECT expires_at > clock_timestamp(), device_id, clock_timestamp() FROM sessions
		WHERE id = $1 AND user_id = $2 AND kind = $3`, actor.SessionID, actor.User.ID, actor.Kind).Scan(&unexpired, &deviceID, &observedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnauthorized
		}
		return fmt.Errorf("recheck managed user actor expiry: %w", err)
	}
	if !unexpired || (actor.Kind == "emby" && !loginPolicyAllows(policyBefore, deviceID, observedAt)) {
		return ErrUnauthorized
	}
	return nil
}

func revokeManagedUserSessions(ctx context.Context, tx pgx.Tx, actor Principal, id string, allKinds bool) (bool, []string, error) {
	rows, err := tx.Query(ctx, `UPDATE sessions SET revoked_at = clock_timestamp()
		WHERE user_id = $1 AND revoked_at IS NULL AND ($2 OR kind = 'admin')
		RETURNING id`, id, allKinds)
	if err != nil {
		return false, nil, fmt.Errorf("revoke managed user sessions: %w", err)
	}
	defer rows.Close()
	currentRevoked := false
	revokedSessionIDs := make([]string, 0)
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			return false, nil, fmt.Errorf("read revoked managed user session: %w", err)
		}
		currentRevoked = currentRevoked || (id == actor.User.ID && sessionID == actor.SessionID)
		revokedSessionIDs = append(revokedSessionIDs, sessionID)
	}
	if err := rows.Err(); err != nil {
		return false, nil, fmt.Errorf("read managed user session revocations: %w", err)
	}
	slices.Sort(revokedSessionIDs)
	return currentRevoked, revokedSessionIDs, nil
}

func validateManagedLibraries(ctx context.Context, tx pgx.Tx, folders []string) error {
	if len(folders) == 0 {
		return nil
	}
	// Keep selected libraries alive until the user policy commits.
	rows, err := tx.Query(ctx, "SELECT id FROM libraries WHERE id = ANY($1::text[]) ORDER BY id FOR KEY SHARE", folders)
	if err != nil {
		return fmt.Errorf("read managed user libraries: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("read managed user library: %w", err)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read managed user library list: %w", err)
	}
	if count != len(folders) {
		return managedUserFieldError("Policy.EnabledFolders", "every enabled folder must identify an existing library")
	}
	return nil
}

func validateManagedUserUpdate(input ManagedUserUpdate) (string, string, ManagedPolicy, error) {
	fields := make(map[string]string)
	if input.Revision < 1 {
		fields["Revision"] = "revision must be a positive integer"
	}
	name, normalized, err := normalizeName(input.Name)
	if err != nil {
		fields["Name"] = managedInputMessage(err)
	}
	policy := canonicalManagedPolicy(input.Policy, fields)
	if len(fields) != 0 {
		return "", "", ManagedPolicy{}, &ManagedUserValidationError{Fields: fields}
	}
	return name, normalized, policy, nil
}

func canonicalManagedFolders(input []string) ([]string, error) {
	if len(input) > maxManagedFolders {
		return nil, fmt.Errorf("%w: enabled folders must contain at most 256 library identifiers", ErrInvalidInput)
	}
	folders := make([]string, 0, len(input))
	for _, id := range input {
		if !validRevalidationID(id) {
			return nil, fmt.Errorf("%w: library identifiers must contain 1 to 256 UTF-8 bytes without surrounding whitespace or control characters", ErrInvalidInput)
		}
		folders = append(folders, id)
	}
	slices.Sort(folders)
	return slices.Compact(folders), nil
}

func scanManagedUser(row rowScanner) (ManagedUser, error) {
	var revision int64
	user, err := scanUser(row, &revision)
	if err != nil {
		return ManagedUser{}, err
	}
	return ManagedUser{User: user, Revision: revision, Policy: projectManagedPolicy(user.Policy)}, nil
}

func managedUserFieldError(field, message string) error {
	return &ManagedUserValidationError{Fields: map[string]string{field: message}}
}

func managedInputMessage(err error) string {
	return strings.TrimPrefix(err.Error(), ErrInvalidInput.Error()+": ")
}
