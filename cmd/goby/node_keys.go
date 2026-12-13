package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/identity"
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

// PersistedKeyRing aliases identity.PersistedKeyRing for cluster key ring persistence.
type PersistedKeyRing = identity.PersistedKeyRing

// ErrStaleKeyEpoch aliases identity.ErrStaleKeyEpoch.
var ErrStaleKeyEpoch = identity.ErrStaleKeyEpoch

// SecurityKeyStore aliases identity.SecurityKeyStore.
type SecurityKeyStore = identity.SecurityKeyStore

func newPGSecurityKeyStore(pool *pgxpool.Pool) *identity.PGSecurityKeyStore {
	return identity.NewPGSecurityKeyStore(pool)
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

const defaultKeyRingSyncInterval = 60 * time.Second

func (n *Node) runKeyRingSyncLoop(ctx context.Context) {
	tk := time.NewTicker(defaultKeyRingSyncInterval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
			err := n.syncKeyRingsFromStore(syncCtx, false)
			syncCancel()
			if err != nil && !errors.Is(err, context.Canceled) {
				n.logger.Warn("periodic key ring reconciliation failed", "node_id", n.cfg.NodeID, "err", err)
			}
		}
	}
}
