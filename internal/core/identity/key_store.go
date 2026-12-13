package identity

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PersistedKeyRing stores the active and optional previous verification epoch
// for a cluster-synchronized key ring ("ticket" or "worker").
type PersistedKeyRing struct {
	Kind          string
	ActiveEpoch   uint32
	ActiveKey     []byte
	PreviousEpoch uint32
	PreviousKey   []byte
	UpdatedAt     time.Time
}

// ErrStaleKeyEpoch is returned by SecurityKeyStore.SaveKeyRing when the caller
// attempts to persist a key ring whose active_epoch is strictly older than the
// cluster's currently persisted active_epoch, preventing HA split-brain.
var ErrStaleKeyEpoch = errors.New("security key rotation rejected: stale epoch behind persisted cluster epoch")

// SecurityKeyStore persists cluster-wide rotated key epochs in authoritative
// shared storage (PostgreSQL goby_security_key_rings) so all homogeneous nodes
// converge on live rotations and survive cold restarts.
type SecurityKeyStore interface {
	EnsureSchema(ctx context.Context) error
	LoadKeyRing(ctx context.Context, kind string) (PersistedKeyRing, bool, error)
	SaveKeyRing(ctx context.Context, ring PersistedKeyRing) error
}

// PGSecurityKeyStore persists rotated security key rings in PostgreSQL.
type PGSecurityKeyStore struct {
	pool *pgxpool.Pool
}

var _ SecurityKeyStore = (*PGSecurityKeyStore)(nil)

// NewPGSecurityKeyStore constructs a PostgreSQL-backed SecurityKeyStore.
// Returns nil when pool is nil.
func NewPGSecurityKeyStore(pool *pgxpool.Pool) *PGSecurityKeyStore {
	if pool == nil {
		return nil
	}
	return &PGSecurityKeyStore{pool: pool}
}

// EnsureSchema is a no-op because goby_security_key_rings is created by the
// PostgreSQL baseline migration (0001_baseline.sql), avoiding runtime DDL under
// least-privilege database roles.
func (s *PGSecurityKeyStore) EnsureSchema(_ context.Context) error {
	return nil
}

// LoadKeyRing fetches the persisted key ring for kind from PostgreSQL.
func (s *PGSecurityKeyStore) LoadKeyRing(ctx context.Context, kind string) (PersistedKeyRing, bool, error) {
	if s == nil || s.pool == nil {
		return PersistedKeyRing{}, false, nil
	}
	var (
		activeEpoch int32
		activeKey   []byte
		prevEpoch   *int32
		prevKey     []byte
		updatedAt   time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT active_epoch, active_key, previous_epoch, previous_key, updated_at
		FROM goby_security_key_rings
		WHERE kind = $1
	`, kind).Scan(&activeEpoch, &activeKey, &prevEpoch, &prevKey, &updatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PersistedKeyRing{}, false, nil
		}
		return PersistedKeyRing{}, false, err
	}
	if activeEpoch <= 0 || len(activeKey) == 0 {
		return PersistedKeyRing{}, false, nil
	}
	out := PersistedKeyRing{
		Kind:        kind,
		ActiveEpoch: uint32(activeEpoch),
		ActiveKey:   append([]byte(nil), activeKey...),
		UpdatedAt:   updatedAt,
	}
	if prevEpoch != nil && *prevEpoch > 0 && len(prevKey) > 0 {
		out.PreviousEpoch = uint32(*prevEpoch)
		out.PreviousKey = append([]byte(nil), prevKey...)
	}
	return out, true, nil
}

// SaveKeyRing atomically upserts ring into PostgreSQL, rejecting strictly older
// epochs and conflicting same-epoch key material with ErrStaleKeyEpoch.
func (s *PGSecurityKeyStore) SaveKeyRing(ctx context.Context, ring PersistedKeyRing) error {
	if s == nil || s.pool == nil {
		return nil
	}
	var prevEpoch any
	var prevKey any
	if ring.PreviousEpoch > 0 && len(ring.PreviousKey) > 0 {
		prevEpoch = int32(ring.PreviousEpoch)
		prevKey = ring.PreviousKey
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO goby_security_key_rings (kind, active_epoch, active_key, previous_epoch, previous_key, updated_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (kind) DO UPDATE
		SET active_epoch   = EXCLUDED.active_epoch,
		    active_key     = EXCLUDED.active_key,
		    previous_epoch = EXCLUDED.previous_epoch,
		    previous_key   = EXCLUDED.previous_key,
		    updated_at     = now()
		WHERE EXCLUDED.active_epoch > goby_security_key_rings.active_epoch
		   OR (EXCLUDED.active_epoch = goby_security_key_rings.active_epoch
		       AND EXCLUDED.active_key = goby_security_key_rings.active_key)
	`, ring.Kind, int32(ring.ActiveEpoch), ring.ActiveKey, prevEpoch, prevKey)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrStaleKeyEpoch
	}
	return nil
}
