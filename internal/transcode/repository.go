package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/database"
)

var (
	ErrInvalidRecord      = errors.New("invalid encoding record")
	ErrRecordNotFound     = errors.New("encoding record not found")
	ErrRecordConflict     = errors.New("encoding record conflicts with persisted state")
	ErrRecordUnauthorized = errors.New("encoding scope is no longer authorized")
)

// MaxPlanBytes bounds the persisted JSON representation of an encoding plan.
// Individual fields, including VOD cut points, have narrower semantic limits.
const MaxPlanBytes = 128 * 1024

// Repository persists bounded status projections, never a media file or token.
// Recover must run only after the server acquires exclusive catalog ownership.
type Repository interface {
	Recover(context.Context) error
	Create(context.Context, Record) error
	Update(context.Context, Record) error
}

type PGRepository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool}
}

var _ Repository = (*PGRepository)(nil)

// Recover terminates abandoned work without reviving jobs or changing playback
// state. It must not run concurrently with a live conversion manager.
func (r *PGRepository) Recover(ctx context.Context) error {
	if r == nil || r.pool == nil {
		return ErrInvalidRecord
	}
	_, err := r.pool.Exec(ctx, `UPDATE encoding_jobs SET state = 'interrupted',
		error_code = 'server_restart', updated_at = GREATEST(updated_at, clock_timestamp())
		WHERE state IN ('queued', 'running')`)
	if err != nil {
		return fmt.Errorf("recover interrupted encodings: %w", err)
	}
	return nil
}

const createEmbyEncodingJobSQL = `WITH lock_user AS MATERIALIZED (
	SELECT id FROM users WHERE id = $2 AND NOT is_disabled
		AND jsonb_typeof(policy) = 'object'
		AND (NOT (policy ? 'EnableMediaPlayback') OR policy -> 'EnableMediaPlayback' = 'true'::jsonb)
	FOR SHARE
),
lock_sess AS MATERIALIZED (
	SELECT id, expires_at FROM sessions WHERE id = $3 AND user_id = $2
		AND revoked_at IS NULL AND kind = 'emby' AND device_id = $4 AND expires_at > clock_timestamp()
		AND EXISTS (SELECT 1 FROM lock_user)
	FOR SHARE
),
lock_item AS MATERIALIZED (
	SELECT id FROM items WHERE id = $6
		AND EXISTS (SELECT 1 FROM lock_sess)
	FOR KEY SHARE
),
lock_play AS MATERIALIZED (
	SELECT id, expires_at FROM play_sessions WHERE id = $5 AND user_id = $2
		AND auth_session_id = $3 AND device_id = $4 AND item_id = $6 AND media_source_id = $7
		AND application_client_id IS NULL
		AND state IN ('Prepared','Playing','Paused') AND expires_at > clock_timestamp()
		AND EXISTS (SELECT 1 FROM lock_item)
	FOR SHARE
)
INSERT INTO encoding_jobs (id, user_id, auth_session_id, device_id,
	play_session_id, item_id, media_source_id, source_stamp, plan, state, output_bytes,
	error_code, created_at, updated_at, last_access_at, application_client_id)
SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11, $12, $13, $14, $15, NULL
FROM lock_sess s
JOIN lock_play p ON TRUE
WHERE LEAST(s.expires_at, p.expires_at) > clock_timestamp()`

// Create starts only a queued job. The caller already verified current library
// access and opened the indexed source; this repository independently locks and
// rechecks the optional account, typed credential, and active playback owner.
// These locks serialize insertion with logout, disablement, and playback stop.
func (r *PGRepository) Create(ctx context.Context, record Record) error {
	plan, err := validateEncodingRecord(record)
	if err != nil || r == nil || r.pool == nil {
		captureEncodingCreateFailure(ctx, "hls_job_validate", ErrInvalidRecord)
		return ErrInvalidRecord
	}
	if record.State != "queued" || record.OutputBytes != 0 || record.ErrorCode != "" {
		captureEncodingCreateFailure(ctx, "hls_job_validate", ErrInvalidRecord)
		return ErrInvalidRecord
	}
	scope := record.Spec.Scope
	if !scope.ApplicationKey {
		args := []any{
			record.ID, scope.UserID, scope.AuthSessionID, scope.DeviceID, scope.PlaySessionID,
			scope.ItemID, scope.SourceID, record.Spec.SourceStamp, plan, record.State, record.OutputBytes,
			record.ErrorCode, record.CreatedAt.UTC(), record.UpdatedAt.UTC(), record.LastAccessAt.UTC(),
		}
		if usePoolCachedStatement(r.pool) {
			args = append([]any{pgx.QueryExecModeCacheStatement}, args...)
		}
		result, err := r.pool.Exec(ctx, createEmbyEncodingJobSQL, args...)
		if err != nil {
			var constraint *pgconn.PgError
			if errors.As(err, &constraint) && constraint.Code == "23505" {
				captureEncodingCreateFailure(ctx, "hls_job_insert", ErrRecordConflict)
				return ErrRecordConflict
			}
			captureEncodingCreateFailure(ctx, "hls_job_insert", err)
			return fmt.Errorf("insert encoding record: %w", err)
		}
		if result.RowsAffected() != 1 {
			captureEncodingCreateFailure(ctx, "hls_job_authorize", ErrRecordUnauthorized)
			return ErrRecordUnauthorized
		}
		return nil
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		captureEncodingCreateFailure(ctx, "hls_job_begin", err)
		return fmt.Errorf("begin encoding creation: %w", err)
	}
	defer database.Rollback(tx)
	var id string
	if !scope.ApplicationKey {
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id = $1 AND NOT is_disabled
		AND jsonb_typeof(policy) = 'object'
		AND (NOT (policy ? 'EnableMediaPlayback') OR policy -> 'EnableMediaPlayback' = 'true'::jsonb)
		FOR SHARE`, scope.UserID).Scan(&id); err != nil {
			return encodingAuthorizationError(ctx, "authorize encoding account", err)
		}
	}
	cache := useTxCachedStatement(tx)
	if err := txQueryRowCached(ctx, tx, cache, `SELECT id FROM sessions WHERE id = $1 AND user_id IS NOT DISTINCT FROM NULLIF($2, '')
		AND revoked_at IS NULL
		AND ((NOT $4::boolean AND kind = 'emby' AND device_id = $3 AND expires_at > clock_timestamp())
			OR ($4::boolean AND kind = 'application_key' AND user_id IS NULL
				AND EXISTS (SELECT 1 FROM application_keys application WHERE application.credential_id = sessions.id)))
		FOR SHARE`, scope.AuthSessionID, scope.UserID, scope.DeviceID, scope.ApplicationKey).
		Scan(&id); err != nil {
		return encodingAuthorizationError(ctx, "authorize encoding authentication session", err)
	}
	if scope.ApplicationKey {
		if err := txQueryRowCached(ctx, tx, cache, `SELECT credential_id FROM application_keys WHERE credential_id = $1 FOR SHARE`,
			scope.AuthSessionID).Scan(&id); err != nil {
			return encodingAuthorizationError(ctx, "authorize encoding application key", err)
		}
		if err := txQueryRowCached(ctx, tx, cache, `SELECT id FROM application_key_clients
			WHERE id = $1 AND credential_id = $2 AND device_id = $3 FOR SHARE`,
			scope.ApplicationClientID, scope.AuthSessionID, scope.DeviceID).Scan(&id); err != nil {
			return encodingAuthorizationError(ctx, "authorize encoding application client", err)
		}
	}
	// Catalog deletion locks the item before cascading to playback rows. Take
	// this key lock first as well, so the later item foreign-key check cannot
	// wait behind deletion while we hold a playback lock that deletion needs.
	if err := txQueryRowCached(ctx, tx, cache, `SELECT id FROM items WHERE id = $1 FOR KEY SHARE`, scope.ItemID).Scan(&id); err != nil {
		return encodingAuthorizationError(ctx, "authorize encoding item existence", err)
	}
	if err := txQueryRowCached(ctx, tx, cache, `SELECT id FROM play_sessions WHERE id = $1 AND user_id IS NOT DISTINCT FROM NULLIF($2, '')
		AND auth_session_id = $3 AND device_id = $4 AND item_id = $5 AND media_source_id = $6
		AND application_client_id IS NOT DISTINCT FROM NULLIF($7, '')
		AND state IN ('Prepared','Playing','Paused') AND expires_at > clock_timestamp() FOR SHARE`,
		scope.PlaySessionID, scope.UserID, scope.AuthSessionID, scope.DeviceID, scope.ItemID, scope.SourceID, scope.ApplicationClientID).
		Scan(&id); err != nil {
		return encodingAuthorizationError(ctx, "authorize encoding playback session", err)
	}
	result, err := txExecCached(ctx, tx, cache, `INSERT INTO encoding_jobs (id, user_id, auth_session_id, device_id,
		play_session_id, item_id, media_source_id, source_stamp, plan, state, output_bytes,
		error_code, created_at, updated_at, last_access_at, application_client_id)
		SELECT $1,NULLIF($2,''),$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$11,$12,$13,$14,$15,NULLIF($16,'')
		FROM sessions authentication JOIN play_sessions play ON play.id = $5
		WHERE authentication.id = $3 AND (authentication.kind = 'application_key' OR authentication.expires_at > clock_timestamp())
		AND play.expires_at > clock_timestamp()`,
		record.ID, scope.UserID, scope.AuthSessionID, scope.DeviceID, scope.PlaySessionID,
		scope.ItemID, scope.SourceID, record.Spec.SourceStamp, plan, record.State, record.OutputBytes,
		record.ErrorCode, record.CreatedAt.UTC(), record.UpdatedAt.UTC(), record.LastAccessAt.UTC(), scope.ApplicationClientID)
	if err != nil {
		var constraint *pgconn.PgError
		if errors.As(err, &constraint) && constraint.Code == "23505" {
			captureEncodingCreateFailure(ctx, "hls_job_insert", ErrRecordConflict)
			return ErrRecordConflict
		}
		captureEncodingCreateFailure(ctx, "hls_job_insert", err)
		return fmt.Errorf("insert encoding record: %w", err)
	}
	if result.RowsAffected() != 1 {
		// Time can pass while acquiring later locks even though the locked
		// account and session claims cannot change before this transaction ends.
		captureEncodingCreateFailure(ctx, "hls_job_insert", ErrRecordUnauthorized)
		return ErrRecordUnauthorized
	}
	if err := tx.Commit(ctx); err != nil {
		captureEncodingCreateFailure(ctx, "hls_job_commit", err)
		return fmt.Errorf("commit encoding creation: %w", err)
	}
	return nil
}

const updateEncodingJobSQL = `WITH target AS (
	SELECT id, state,
		(source_stamp = $8 AND plan = $9::jsonb AND created_at = $10) AS unchanged,
		(state NOT IN ('queued', 'running')) AS terminal
	FROM encoding_jobs
	WHERE id = $1 AND user_id IS NOT DISTINCT FROM NULLIF($2, '') AND auth_session_id = $3
		AND device_id = $4 AND play_session_id = $5 AND item_id = $6 AND media_source_id = $7
		AND application_client_id IS NOT DISTINCT FROM NULLIF($12, '')
		AND EXISTS (SELECT 1 FROM sessions authentication WHERE authentication.id = auth_session_id
			AND authentication.user_id IS NOT DISTINCT FROM encoding_jobs.user_id
			AND (($11::boolean AND authentication.kind = 'application_key' AND EXISTS (
				SELECT 1 FROM application_key_clients client WHERE client.id = encoding_jobs.application_client_id
				AND client.credential_id = authentication.id AND client.device_id = encoding_jobs.device_id))
				OR (NOT $11::boolean AND authentication.kind = 'emby')))
	FOR UPDATE
),
updated AS (
	UPDATE encoding_jobs e
	SET state = $13,
		output_bytes = CASE WHEN t.terminal THEN e.output_bytes ELSE GREATEST(e.output_bytes, $14) END,
		error_code = CASE WHEN t.terminal THEN e.error_code ELSE $15 END,
		updated_at = GREATEST(e.updated_at, $16),
		last_access_at = GREATEST(e.last_access_at, $17)
	FROM target t
	WHERE e.id = t.id
		AND t.unchanged
		AND (
			t.state = $13
			OR (t.state = 'queued' AND $13 IN ('running', 'failed', 'cancelled', 'interrupted'))
			OR (t.state = 'running' AND $13 IN ('completed', 'failed', 'cancelled', 'interrupted'))
		)
	RETURNING 1
)
SELECT t.unchanged, EXISTS(SELECT 1 FROM updated)
FROM target t`

// Update fixes every ownership and plan dimension at insertion. Progress and
// access timestamps never regress. Repeating a terminal state can touch access
// time but cannot rewrite its result; a different terminal or active state is a
// conflict. No live-auth check is made here, allowing logout-triggered cleanup.
func (r *PGRepository) Update(ctx context.Context, record Record) error {
	plan, err := validateEncodingRecord(record)
	if err != nil || r == nil || r.pool == nil {
		return ErrInvalidRecord
	}
	scope := record.Spec.Scope
	args := []any{
		record.ID, scope.UserID, scope.AuthSessionID, scope.DeviceID,
		scope.PlaySessionID, scope.ItemID, scope.SourceID, record.Spec.SourceStamp,
		plan, record.CreatedAt.UTC(), scope.ApplicationKey, scope.ApplicationClientID,
		record.State, record.OutputBytes, record.ErrorCode,
		record.UpdatedAt.UTC(), record.LastAccessAt.UTC(),
	}
	if usePoolCachedStatement(r.pool) {
		args = append([]any{pgx.QueryExecModeCacheStatement}, args...)
	}
	var unchanged, applied bool
	err = r.pool.QueryRow(ctx, updateEncodingJobSQL, args...).Scan(&unchanged, &applied)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRecordNotFound
	}
	if err != nil {
		return fmt.Errorf("update encoding status: %w", err)
	}
	if !unchanged || !applied {
		return ErrRecordConflict
	}
	return nil
}

func usePoolCachedStatement(pool *pgxpool.Pool) bool {
	if pool == nil || pool.Config() == nil || pool.Config().ConnConfig == nil {
		return false
	}
	cfg := pool.Config().ConnConfig
	return cfg.StatementCacheCapacity > 0 && cfg.DefaultQueryExecMode == pgx.QueryExecModeCacheDescribe
}

func useTxCachedStatement(tx pgx.Tx) bool {
	if tx == nil || tx.Conn() == nil || tx.Conn().Config() == nil {
		return false
	}
	cfg := tx.Conn().Config()
	return cfg.StatementCacheCapacity > 0 && cfg.DefaultQueryExecMode == pgx.QueryExecModeCacheDescribe
}

func txQueryRowCached(ctx context.Context, tx pgx.Tx, cache bool, sql string, args ...any) pgx.Row {
	if cache {
		cached := make([]any, 0, len(args)+1)
		cached = append(cached, pgx.QueryExecModeCacheStatement)
		cached = append(cached, args...)
		return tx.QueryRow(ctx, sql, cached...)
	}
	return tx.QueryRow(ctx, sql, args...)
}

func txExecCached(ctx context.Context, tx pgx.Tx, cache bool, sql string, args ...any) (pgconn.CommandTag, error) {
	if cache {
		cached := make([]any, 0, len(args)+1)
		cached = append(cached, pgx.QueryExecModeCacheStatement)
		cached = append(cached, args...)
		return tx.Exec(ctx, sql, cached...)
	}
	return tx.Exec(ctx, sql, args...)
}

func encodingAuthorizationError(ctx context.Context, operation string, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		captureEncodingCreateFailure(ctx, "hls_job_authorize", ErrRecordUnauthorized)
		return ErrRecordUnauthorized
	}
	captureEncodingCreateFailure(ctx, "hls_job_authorize", err)
	return fmt.Errorf("%s: %w", operation, err)
}

func validateEncodingRecord(record Record) ([]byte, error) {
	if !encodingHexID(record.ID) || record.OutputBytes < 0 || !encodingErrorCode(record.ErrorCode) {
		return nil, ErrInvalidRecord
	}
	switch record.State {
	case "queued", "running", "completed", "failed", "cancelled", "interrupted":
	default:
		return nil, ErrInvalidRecord
	}
	scope := record.Spec.Scope
	if !validScope(scope) {
		return nil, ErrInvalidRecord
	}
	for _, value := range []string{scope.AuthSessionID, scope.PlaySessionID, scope.ItemID, scope.SourceID, record.Spec.SourceStamp} {
		if !encodingIdentifier(value, false) {
			return nil, ErrInvalidRecord
		}
	}
	if !encodingIdentifier(scope.DeviceID, true) || record.CreatedAt.IsZero() ||
		!encodingTimestamp(record.CreatedAt) || !encodingTimestamp(record.UpdatedAt) || !encodingTimestamp(record.LastAccessAt) ||
		record.UpdatedAt.Before(record.CreatedAt) || record.LastAccessAt.Before(record.CreatedAt) {
		return nil, ErrInvalidRecord
	}
	if err := ValidatePlan(record.Spec.Plan); err != nil {
		return nil, ErrInvalidRecord
	}
	plan, err := json.Marshal(record.Spec.Plan)
	if err != nil || len(plan) > MaxPlanBytes {
		return nil, ErrInvalidRecord
	}
	return plan, nil
}

func encodingIdentifier(value string, empty bool) bool {
	return (empty || value != "") && len(value) <= 256 && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && strings.IndexFunc(value, unicode.IsControl) < 0
}

func encodingTimestamp(value time.Time) bool {
	return value.Year() >= 1 && value.Year() <= 9999 && value.UTC().Year() >= 1 && value.UTC().Year() <= 9999
}

func encodingHexID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func encodingErrorCode(value string) bool {
	if value == "" {
		return true
	}
	if len(value) > 64 || value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '_' {
			return false
		}
	}
	return true
}
