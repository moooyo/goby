package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/bus"
)

// RotateTicketKeys atomically persists (when KeyRingStore is configured),
// swaps the node's media capability ticket signing and verification key ring,
// and broadcasts bus.TopicKeyRotation so peer replicas converge immediately.
func (n *Node) RotateTicketKeys(ring ticket.KeyRing) error {
	return n.RotateTicketKeysContext(context.Background(), ring)
}

// RotateTicketKeysContext is the context-aware variant of RotateTicketKeys.
func (n *Node) RotateTicketKeysContext(ctx context.Context, ring ticket.KeyRing) error {
	if n.ticketSigner == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	persisted, err := persistedFromTicketRing(ring)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opCtx := ctx
	if _, hasDeadline := opCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		opCtx, cancel = context.WithTimeout(opCtx, 5*time.Second)
		defer cancel()
	}
	if n.keyStore != nil {
		if err := n.keyStore.EnsureSchema(opCtx); err != nil {
			return fmt.Errorf("goby-next: ensure key ring schema: %w", err)
		}
		if err := n.keyStore.SaveKeyRing(opCtx, persisted); err != nil {
			return fmt.Errorf("goby-next: persist ticket key ring: %w", err)
		}
	}
	if err := n.ticketSigner.Rotate(ring); err != nil {
		return err
	}
	if n.eventBus != nil {
		if err := n.eventBus.Publish(opCtx, bus.TopicKeyRotation, keyRotationEvent{
			Kind:        keyRingKindTicket,
			ActiveEpoch: ring.ActiveEpoch,
		}); err != nil {
			n.logger.Warn("failed to publish ticket key rotation notification",
				"node_id", n.cfg.NodeID,
				"active_epoch", ring.ActiveEpoch,
				"err", err,
			)
		}
	}
	return nil
}

// RotateWorkerKeys atomically persists (when KeyRingStore is configured),
// swaps the node's mutual HMAC worker/peer authentication key ring, and
// broadcasts bus.TopicKeyRotation so peer replicas converge immediately.
func (n *Node) RotateWorkerKeys(ring workerwire.KeyRing) error {
	return n.RotateWorkerKeysContext(context.Background(), ring)
}

// RotateWorkerKeysContext is the context-aware variant of RotateWorkerKeys.
func (n *Node) RotateWorkerKeysContext(ctx context.Context, ring workerwire.KeyRing) error {
	if n.workerAuth == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	persisted, err := persistedFromWorkerRing(ring)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opCtx := ctx
	if _, hasDeadline := opCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		opCtx, cancel = context.WithTimeout(opCtx, 5*time.Second)
		defer cancel()
	}
	if n.keyStore != nil {
		if err := n.keyStore.EnsureSchema(opCtx); err != nil {
			return fmt.Errorf("goby-next: ensure key ring schema: %w", err)
		}
		if err := n.keyStore.SaveKeyRing(opCtx, persisted); err != nil {
			return fmt.Errorf("goby-next: persist worker key ring: %w", err)
		}
	}
	if err := n.workerAuth.Rotate(ring); err != nil {
		return err
	}
	if n.eventBus != nil {
		if err := n.eventBus.Publish(opCtx, bus.TopicKeyRotation, keyRotationEvent{
			Kind:        keyRingKindWorker,
			ActiveEpoch: ring.ActiveEpoch,
		}); err != nil {
			n.logger.Warn("failed to publish worker key rotation notification",
				"node_id", n.cfg.NodeID,
				"active_epoch", ring.ActiveEpoch,
				"err", err,
			)
		}
	}
	return nil
}

// ReloadKeysFromFiles re-reads configured GOBY_TICKET_KEYS_FILE and/or
// GOBY_WORKER_KEYS_FILE and atomically rotates the live key rings with
// structured audit logging (never logging secret material).
func (n *Node) ReloadKeysFromFiles() error {
	var errs []error
	ticketFile := strings.TrimSpace(n.cfg.TicketKeysFile)
	workerFile := strings.TrimSpace(n.cfg.WorkerKeysFile)
	if ticketFile == "" && workerFile == "" {
		n.logger.Info("key_rotation_audit",
			slog.String("event", "key_rotation_audit"),
			slog.String("trigger", "sighup"),
			slog.String("node_id", n.cfg.NodeID),
			slog.String("status", "skipped_no_files"),
		)
		return nil
	}

	if ticketFile != "" {
		raw, err := readKeyRingFile(ticketFile)
		if err != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "read_error"),
				slog.Any("err", err),
			)
			errs = append(errs, fmt.Errorf("ticket keys file read: %w", err))
		} else if ring, parseErr := ticket.ParseKeyRing(raw, ""); parseErr != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "parse_error"),
			)
			errs = append(errs, errors.New("ticket keys file invalid key ring"))
		} else if rotErr := n.RotateTicketKeys(ring); rotErr != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "rotate_error"),
				slog.Any("err", rotErr),
			)
			errs = append(errs, rotErr)
		} else {
			n.logger.Info("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "ok"),
				slog.Uint64("active_epoch", uint64(ring.ActiveEpoch)),
				slog.Int("key_count", len(ring.Keys)),
			)
		}
	}

	if workerFile != "" {
		raw, err := readKeyRingFile(workerFile)
		if err != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "read_error"),
				slog.Any("err", err),
			)
			errs = append(errs, fmt.Errorf("worker keys file read: %w", err))
		} else if ring, parseErr := workerwire.ParseKeyRing(raw, ""); parseErr != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "parse_error"),
			)
			errs = append(errs, errors.New("worker keys file invalid key ring"))
		} else if rotErr := n.RotateWorkerKeys(ring); rotErr != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "rotate_error"),
				slog.Any("err", rotErr),
			)
			errs = append(errs, rotErr)
		} else {
			n.logger.Info("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "ok"),
				slog.Uint64("active_epoch", uint64(ring.ActiveEpoch)),
				slog.Int("key_count", len(ring.Keys)),
			)
		}
	}

	return errors.Join(errs...)
}

type keyRotatorAdapter struct {
	node       *Node
	signer     *ticket.Signer
	workerAuth *workerwire.Authenticator
}

func (a *keyRotatorAdapter) RotateTicketKeys(ring ticket.KeyRing) error {
	if a.node != nil {
		return a.node.RotateTicketKeys(ring)
	}
	if a.signer == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	return a.signer.Rotate(ring)
}

func (a *keyRotatorAdapter) RotateTicketKeysContext(ctx context.Context, ring ticket.KeyRing) error {
	if a.node != nil {
		return a.node.RotateTicketKeysContext(ctx, ring)
	}
	return a.RotateTicketKeys(ring)
}

func (a *keyRotatorAdapter) RotateWorkerKeys(ring workerwire.KeyRing) error {
	if a.node != nil {
		return a.node.RotateWorkerKeys(ring)
	}
	if a.workerAuth == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	return a.workerAuth.Rotate(ring)
}

func (a *keyRotatorAdapter) RotateWorkerKeysContext(ctx context.Context, ring workerwire.KeyRing) error {
	if a.node != nil {
		return a.node.RotateWorkerKeysContext(ctx, ring)
	}
	return a.RotateWorkerKeys(ring)
}

func (a *keyRotatorAdapter) KeyRingStatus() adminapi.KeyRingStatus {
	var st adminapi.KeyRingStatus
	if a.signer != nil {
		st.TicketActiveEpoch, st.TicketKeyCount = a.signer.KeyRingStats()
	}
	if a.workerAuth != nil {
		st.WorkerActiveEpoch, st.WorkerKeyCount = a.workerAuth.KeyRingStats()
	}
	return st
}

const (
	keyRingKindTicket = "ticket"
	keyRingKindWorker = "worker"
)

type keyRotationEvent struct {
	Kind        string `json:"kind"`
	ActiveEpoch uint32 `json:"active_epoch"`
}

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

type pgSecurityKeyStore struct {
	pool       *pgxpool.Pool
	schemaMu   sync.Mutex
	schemaDone bool
}

func newPGSecurityKeyStore(pool *pgxpool.Pool) *pgSecurityKeyStore {
	if pool == nil {
		return nil
	}
	return &pgSecurityKeyStore{pool: pool}
}

func (s *pgSecurityKeyStore) EnsureSchema(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return nil
	}
	s.schemaMu.Lock()
	if s.schemaDone {
		s.schemaMu.Unlock()
		return nil
	}
	s.schemaMu.Unlock()

	if _, err := s.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS goby_security_key_rings (
			kind           TEXT PRIMARY KEY,
			active_epoch   INTEGER NOT NULL,
			active_key     BYTEA NOT NULL,
			previous_epoch INTEGER,
			previous_key   BYTEA,
			updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		return err
	}

	s.schemaMu.Lock()
	s.schemaDone = true
	s.schemaMu.Unlock()
	return nil
}

func (s *pgSecurityKeyStore) LoadKeyRing(ctx context.Context, kind string) (PersistedKeyRing, bool, error) {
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

func (s *pgSecurityKeyStore) SaveKeyRing(ctx context.Context, ring PersistedKeyRing) error {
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
		WHERE EXCLUDED.active_epoch >= goby_security_key_rings.active_epoch
	`, ring.Kind, int32(ring.ActiveEpoch), ring.ActiveKey, prevEpoch, prevKey)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrStaleKeyEpoch
	}
	return nil
}

func persistedFromTicketRing(ring ticket.KeyRing) (PersistedKeyRing, error) {
	if ring.ActiveEpoch == 0 || len(ring.Keys) == 0 {
		return PersistedKeyRing{}, ticket.ErrWeakSecret
	}
	activeKey, ok := ring.Keys[ring.ActiveEpoch]
	if !ok || len(activeKey) < 32 {
		return PersistedKeyRing{}, ticket.ErrWeakSecret
	}
	var prevEpoch uint32
	var prevKey []byte
	for ep, k := range ring.Keys {
		if len(k) < 32 {
			return PersistedKeyRing{}, ticket.ErrWeakSecret
		}
		if ep < ring.ActiveEpoch && ep > prevEpoch {
			prevEpoch = ep
			prevKey = k
		}
	}
	out := PersistedKeyRing{
		Kind:        keyRingKindTicket,
		ActiveEpoch: ring.ActiveEpoch,
		ActiveKey:   append([]byte(nil), activeKey...),
	}
	if prevEpoch > 0 && len(prevKey) >= 32 {
		out.PreviousEpoch = prevEpoch
		out.PreviousKey = append([]byte(nil), prevKey...)
	}
	return out, nil
}

func ticketRingFromPersisted(p PersistedKeyRing) (ticket.KeyRing, error) {
	if p.ActiveEpoch == 0 || len(p.ActiveKey) < 32 {
		return ticket.KeyRing{}, ticket.ErrWeakSecret
	}
	keys := map[uint32][]byte{
		p.ActiveEpoch: append([]byte(nil), p.ActiveKey...),
	}
	if p.PreviousEpoch > 0 && p.PreviousEpoch != p.ActiveEpoch && len(p.PreviousKey) >= 32 {
		keys[p.PreviousEpoch] = append([]byte(nil), p.PreviousKey...)
	}
	return ticket.KeyRing{ActiveEpoch: p.ActiveEpoch, Keys: keys}, nil
}

func persistedFromWorkerRing(ring workerwire.KeyRing) (PersistedKeyRing, error) {
	if ring.ActiveEpoch == 0 || len(ring.Keys) == 0 {
		return PersistedKeyRing{}, workerwire.ErrWeakSecret
	}
	activeKey, ok := ring.Keys[ring.ActiveEpoch]
	if !ok || len(activeKey) < 32 {
		return PersistedKeyRing{}, workerwire.ErrWeakSecret
	}
	var prevEpoch uint32
	var prevKey []byte
	for ep, k := range ring.Keys {
		if len(k) < 32 {
			return PersistedKeyRing{}, workerwire.ErrWeakSecret
		}
		if ep < ring.ActiveEpoch && ep > prevEpoch {
			prevEpoch = ep
			prevKey = k
		}
	}
	out := PersistedKeyRing{
		Kind:        keyRingKindWorker,
		ActiveEpoch: ring.ActiveEpoch,
		ActiveKey:   append([]byte(nil), activeKey...),
	}
	if prevEpoch > 0 && len(prevKey) >= 32 {
		out.PreviousEpoch = prevEpoch
		out.PreviousKey = append([]byte(nil), prevKey...)
	}
	return out, nil
}

func workerRingFromPersisted(p PersistedKeyRing) (workerwire.KeyRing, error) {
	if p.ActiveEpoch == 0 || len(p.ActiveKey) < 32 {
		return workerwire.KeyRing{}, workerwire.ErrWeakSecret
	}
	keys := map[uint32][]byte{
		p.ActiveEpoch: append([]byte(nil), p.ActiveKey...),
	}
	if p.PreviousEpoch > 0 && p.PreviousEpoch != p.ActiveEpoch && len(p.PreviousKey) >= 32 {
		keys[p.PreviousEpoch] = append([]byte(nil), p.PreviousKey...)
	}
	return workerwire.KeyRing{ActiveEpoch: p.ActiveEpoch, Keys: keys}, nil
}

func (n *Node) syncKeyRingsFromStore(ctx context.Context, allowEqual bool) error {
	if n == nil || n.keyStore == nil {
		return nil
	}
	if err := n.keyStore.EnsureSchema(ctx); err != nil {
		return err
	}
	return errors.Join(
		n.reloadKeyRingKind(ctx, keyRingKindTicket, allowEqual),
		n.reloadKeyRingKind(ctx, keyRingKindWorker, allowEqual),
	)
}

func (n *Node) reloadKeyRingKind(ctx context.Context, kind string, allowEqual bool) error {
	if n == nil || n.keyStore == nil {
		return nil
	}
	if kind == "" {
		return n.syncKeyRingsFromStore(ctx, allowEqual)
	}
	switch kind {
	case keyRingKindTicket:
		if n.ticketSigner == nil {
			return nil
		}
		persisted, ok, err := n.keyStore.LoadKeyRing(ctx, keyRingKindTicket)
		if err != nil || !ok {
			return err
		}
		curEpoch, _ := n.ticketSigner.KeyRingStats()
		if persisted.ActiveEpoch < curEpoch || (!allowEqual && persisted.ActiveEpoch == curEpoch) {
			return nil
		}
		ring, err := ticketRingFromPersisted(persisted)
		if err != nil {
			return err
		}
		return n.ticketSigner.Rotate(ring)
	case keyRingKindWorker:
		if n.workerAuth == nil {
			return nil
		}
		persisted, ok, err := n.keyStore.LoadKeyRing(ctx, keyRingKindWorker)
		if err != nil || !ok {
			return err
		}
		curEpoch, _ := n.workerAuth.KeyRingStats()
		if persisted.ActiveEpoch < curEpoch || (!allowEqual && persisted.ActiveEpoch == curEpoch) {
			return nil
		}
		ring, err := workerRingFromPersisted(persisted)
		if err != nil {
			return err
		}
		return n.workerAuth.Rotate(ring)
	default:
		return nil
	}
}
