package identity

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	// KeyRingKindTicket identifies the media capability ticket signing key ring.
	KeyRingKindTicket = "ticket"
	// KeyRingKindWorker identifies the mutual-HMAC worker/peer auth key ring.
	KeyRingKindWorker = "worker"

	defaultKeyRingSyncInterval = 60 * time.Second
	minSecretBytes             = 32
	maxKeyRingFileBytes        = 64 << 10
)

// ErrKeyRingNotConfigured indicates the requested signing or auth key ring is
// not active on this node.
var ErrKeyRingNotConfigured = errors.New("adminapi: key ring not configured")

// KeyRotationEvent is broadcast over bus.TopicKeyRotation when a node persists
// a rotated ticket or worker key ring epoch.
type KeyRotationEvent struct {
	Kind        string `json:"kind"`
	ActiveEpoch uint32 `json:"active_epoch"`
}

// KeyRingManagerConfig configures cluster-wide security key ring rotation,
// file reload, and periodic store reconciliation.
type KeyRingManagerConfig struct {
	NodeID         string
	TicketSigner   *ticket.Signer
	WorkerAuth     *workerwire.Authenticator
	KeyStore       SecurityKeyStore
	EventBus       bus.Bus
	TicketKeysFile string
	WorkerKeysFile string
	SyncInterval   time.Duration
	Logger         *slog.Logger
}

// KeyRingManager manages live ticket and worker key ring rotation, persistence,
// SIGHUP file reloads, and multi-node convergence via bus.TopicKeyRotation.
type KeyRingManager struct {
	nodeID         string
	ticketSigner   *ticket.Signer
	workerAuth     *workerwire.Authenticator
	keyStore       SecurityKeyStore
	eventBus       bus.Bus
	ticketKeysFile string
	workerKeysFile string
	syncInterval   time.Duration
	logger         *slog.Logger
}

// NewKeyRingManager constructs a KeyRingManager from cfg.
func NewKeyRingManager(cfg KeyRingManagerConfig) *KeyRingManager {
	syncInterval := cfg.SyncInterval
	if syncInterval <= 0 {
		syncInterval = defaultKeyRingSyncInterval
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	return &KeyRingManager{
		nodeID:         cfg.NodeID,
		ticketSigner:   cfg.TicketSigner,
		workerAuth:     cfg.WorkerAuth,
		keyStore:       cfg.KeyStore,
		eventBus:       cfg.EventBus,
		ticketKeysFile: cfg.TicketKeysFile,
		workerKeysFile: cfg.WorkerKeysFile,
		syncInterval:   syncInterval,
		logger:         logger,
	}
}

// HasKeyStore reports whether a persistent cluster SecurityKeyStore is attached.
func (m *KeyRingManager) HasKeyStore() bool {
	return m != nil && m.keyStore != nil
}

// RotateTicketKeys atomically persists (when KeyStore is configured),
// swaps the media capability ticket signing and verification key ring,
// and broadcasts bus.TopicKeyRotation so peer replicas converge immediately.
func (m *KeyRingManager) RotateTicketKeys(ring ticket.KeyRing) error {
	return m.RotateTicketKeysContext(context.Background(), ring)
}

// RotateTicketKeysContext is the context-aware variant of RotateTicketKeys.
func (m *KeyRingManager) RotateTicketKeysContext(ctx context.Context, ring ticket.KeyRing) error {
	if m == nil || m.ticketSigner == nil {
		return ErrKeyRingNotConfigured
	}
	persisted, err := PersistedFromTicketRing(ring)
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
	if m.keyStore != nil {
		if err := m.keyStore.EnsureSchema(opCtx); err != nil {
			return fmt.Errorf("goby-next: ensure key ring schema: %w", err)
		}
		if err := m.keyStore.SaveKeyRing(opCtx, persisted); err != nil {
			return fmt.Errorf("goby-next: persist ticket key ring: %w", err)
		}
	}
	if err := m.ticketSigner.Rotate(ring); err != nil {
		return err
	}
	if m.eventBus != nil {
		if err := m.eventBus.Publish(opCtx, bus.TopicKeyRotation, KeyRotationEvent{
			Kind:        KeyRingKindTicket,
			ActiveEpoch: ring.ActiveEpoch,
		}); err != nil {
			m.logger.Warn("failed to publish ticket key rotation notification",
				"node_id", m.nodeID,
				"active_epoch", ring.ActiveEpoch,
				"err", err,
			)
		}
	}
	return nil
}

// RotateWorkerKeys atomically persists (when KeyStore is configured),
// swaps the mutual HMAC worker/peer authentication key ring, and
// broadcasts bus.TopicKeyRotation so peer replicas converge immediately.
func (m *KeyRingManager) RotateWorkerKeys(ring workerwire.KeyRing) error {
	return m.RotateWorkerKeysContext(context.Background(), ring)
}

// RotateWorkerKeysContext is the context-aware variant of RotateWorkerKeys.
func (m *KeyRingManager) RotateWorkerKeysContext(ctx context.Context, ring workerwire.KeyRing) error {
	if m == nil || m.workerAuth == nil {
		return ErrKeyRingNotConfigured
	}
	persisted, err := PersistedFromWorkerRing(ring)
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
	if m.keyStore != nil {
		if err := m.keyStore.EnsureSchema(opCtx); err != nil {
			return fmt.Errorf("goby-next: ensure key ring schema: %w", err)
		}
		if err := m.keyStore.SaveKeyRing(opCtx, persisted); err != nil {
			return fmt.Errorf("goby-next: persist worker key ring: %w", err)
		}
	}
	if err := m.workerAuth.Rotate(ring); err != nil {
		return err
	}
	if m.eventBus != nil {
		if err := m.eventBus.Publish(opCtx, bus.TopicKeyRotation, KeyRotationEvent{
			Kind:        KeyRingKindWorker,
			ActiveEpoch: ring.ActiveEpoch,
		}); err != nil {
			m.logger.Warn("failed to publish worker key rotation notification",
				"node_id", m.nodeID,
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
func (m *KeyRingManager) ReloadKeysFromFiles() error {
	if m == nil {
		return nil
	}
	var errs []error
	ticketFile := strings.TrimSpace(m.ticketKeysFile)
	workerFile := strings.TrimSpace(m.workerKeysFile)
	if ticketFile == "" && workerFile == "" {
		m.logger.Info("key_rotation_audit",
			slog.String("event", "key_rotation_audit"),
			slog.String("trigger", "sighup"),
			slog.String("node_id", m.nodeID),
			slog.String("status", "skipped_no_files"),
		)
		return nil
	}

	if ticketFile != "" {
		raw, err := ReadKeyRingFile(ticketFile)
		if err != nil {
			m.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", m.nodeID),
				slog.String("status", "read_error"),
				slog.Any("err", err),
			)
			errs = append(errs, fmt.Errorf("ticket keys file read: %w", err))
		} else if ring, parseErr := ticket.ParseKeyRing(raw, ""); parseErr != nil {
			m.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", m.nodeID),
				slog.String("status", "parse_error"),
			)
			errs = append(errs, errors.New("ticket keys file invalid key ring"))
		} else if rotErr := m.RotateTicketKeys(ring); rotErr != nil {
			m.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", m.nodeID),
				slog.String("status", "rotate_error"),
				slog.Any("err", rotErr),
			)
			errs = append(errs, rotErr)
		} else {
			m.logger.Info("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", m.nodeID),
				slog.String("status", "ok"),
				slog.Uint64("active_epoch", uint64(ring.ActiveEpoch)),
				slog.Int("key_count", len(ring.Keys)),
			)
		}
	}

	if workerFile != "" {
		raw, err := ReadKeyRingFile(workerFile)
		if err != nil {
			m.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", m.nodeID),
				slog.String("status", "read_error"),
				slog.Any("err", err),
			)
			errs = append(errs, fmt.Errorf("worker keys file read: %w", err))
		} else if ring, parseErr := workerwire.ParseKeyRing(raw, ""); parseErr != nil {
			m.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", m.nodeID),
				slog.String("status", "parse_error"),
			)
			errs = append(errs, errors.New("worker keys file invalid key ring"))
		} else if rotErr := m.RotateWorkerKeys(ring); rotErr != nil {
			m.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", m.nodeID),
				slog.String("status", "rotate_error"),
				slog.Any("err", rotErr),
			)
			errs = append(errs, rotErr)
		} else {
			m.logger.Info("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", m.nodeID),
				slog.String("status", "ok"),
				slog.Uint64("active_epoch", uint64(ring.ActiveEpoch)),
				slog.Int("key_count", len(ring.Keys)),
			)
		}
	}

	return errors.Join(errs...)
}

// SyncFromStore reconciles both ticket and worker key rings from KeyStore.
func (m *KeyRingManager) SyncFromStore(ctx context.Context, allowEqual bool) error {
	if m == nil || m.keyStore == nil {
		return nil
	}
	if err := m.keyStore.EnsureSchema(ctx); err != nil {
		return err
	}
	return errors.Join(
		m.ReloadKeyRingKind(ctx, KeyRingKindTicket, allowEqual),
		m.ReloadKeyRingKind(ctx, KeyRingKindWorker, allowEqual),
	)
}

// ReloadKeyRingKind reloads one persisted key ring kind ("ticket", "worker", or
// both when kind is empty) if its active epoch is newer (or equal when allowEqual).
func (m *KeyRingManager) ReloadKeyRingKind(ctx context.Context, kind string, allowEqual bool) error {
	if m == nil || m.keyStore == nil {
		return nil
	}
	if kind == "" {
		return m.SyncFromStore(ctx, allowEqual)
	}
	switch kind {
	case KeyRingKindTicket:
		if m.ticketSigner == nil {
			return nil
		}
		persisted, ok, err := m.keyStore.LoadKeyRing(ctx, KeyRingKindTicket)
		if err != nil || !ok {
			return err
		}
		curEpoch, _ := m.ticketSigner.KeyRingStats()
		if persisted.ActiveEpoch < curEpoch || (!allowEqual && persisted.ActiveEpoch == curEpoch) {
			return nil
		}
		ring, err := TicketRingFromPersisted(persisted)
		if err != nil {
			return err
		}
		return m.ticketSigner.Rotate(ring)
	case KeyRingKindWorker:
		if m.workerAuth == nil {
			return nil
		}
		persisted, ok, err := m.keyStore.LoadKeyRing(ctx, KeyRingKindWorker)
		if err != nil || !ok {
			return err
		}
		curEpoch, _ := m.workerAuth.KeyRingStats()
		if persisted.ActiveEpoch < curEpoch || (!allowEqual && persisted.ActiveEpoch == curEpoch) {
			return nil
		}
		ring, err := WorkerRingFromPersisted(persisted)
		if err != nil {
			return err
		}
		return m.workerAuth.Rotate(ring)
	default:
		return nil
	}
}

// RunSyncLoop periodically reconciles key rings from KeyStore until ctx cancels.
func (m *KeyRingManager) RunSyncLoop(ctx context.Context) {
	if m == nil || m.keyStore == nil {
		return
	}
	tk := time.NewTicker(m.syncInterval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
			err := m.SyncFromStore(syncCtx, false)
			syncCancel()
			if err != nil && !errors.Is(err, context.Canceled) {
				m.logger.Warn("periodic key ring reconciliation failed", "node_id", m.nodeID, "err", err)
			}
		}
	}
}

// SubscribeKeyRotation subscribes to bus.TopicKeyRotation so peer rotations
// converge immediately on this node. Returns an unsubscribe function.
func (m *KeyRingManager) SubscribeKeyRotation() func() {
	if m == nil || m.eventBus == nil {
		return func() {}
	}
	return m.eventBus.Subscribe(bus.TopicKeyRotation, func(evCtx context.Context, ev bus.Event) {
		if ev.NodeID != "" && ev.NodeID == m.nodeID {
			return
		}
		var payload KeyRotationEvent
		if len(ev.Payload) > 0 {
			_ = json.Unmarshal(ev.Payload, &payload)
		}
		reloadCtx := evCtx
		if reloadCtx == nil {
			reloadCtx = context.Background()
		}
		reloadCtx, cancel := context.WithTimeout(reloadCtx, 5*time.Second)
		defer cancel()
		if err := m.ReloadKeyRingKind(reloadCtx, payload.Kind, true); err != nil {
			m.logger.Warn("cluster key rotation reload failed",
				"node_id", m.nodeID,
				"kind", payload.Kind,
				"active_epoch", payload.ActiveEpoch,
				"err", err,
			)
		}
	})
}

// PersistedFromTicketRing validates and converts a ticket.KeyRing for persistence.
func PersistedFromTicketRing(ring ticket.KeyRing) (PersistedKeyRing, error) {
	if ring.ActiveEpoch == 0 || len(ring.Keys) == 0 {
		return PersistedKeyRing{}, ticket.ErrWeakSecret
	}
	activeKey, ok := ring.Keys[ring.ActiveEpoch]
	if !ok || len(activeKey) < minSecretBytes {
		return PersistedKeyRing{}, ticket.ErrWeakSecret
	}
	var prevEpoch uint32
	var prevKey []byte
	for ep, k := range ring.Keys {
		if len(k) < minSecretBytes {
			return PersistedKeyRing{}, ticket.ErrWeakSecret
		}
		if ep < ring.ActiveEpoch && ep > prevEpoch {
			prevEpoch = ep
			prevKey = k
		}
	}
	out := PersistedKeyRing{
		Kind:        KeyRingKindTicket,
		ActiveEpoch: ring.ActiveEpoch,
		ActiveKey:   append([]byte(nil), activeKey...),
	}
	if prevEpoch > 0 && len(prevKey) >= minSecretBytes {
		out.PreviousEpoch = prevEpoch
		out.PreviousKey = append([]byte(nil), prevKey...)
	}
	return out, nil
}

// TicketRingFromPersisted converts a PersistedKeyRing back into a ticket.KeyRing.
func TicketRingFromPersisted(p PersistedKeyRing) (ticket.KeyRing, error) {
	if p.ActiveEpoch == 0 || len(p.ActiveKey) < minSecretBytes {
		return ticket.KeyRing{}, ticket.ErrWeakSecret
	}
	keys := map[uint32][]byte{
		p.ActiveEpoch: append([]byte(nil), p.ActiveKey...),
	}
	if p.PreviousEpoch > 0 && p.PreviousEpoch != p.ActiveEpoch && len(p.PreviousKey) >= minSecretBytes {
		keys[p.PreviousEpoch] = append([]byte(nil), p.PreviousKey...)
	}
	return ticket.KeyRing{ActiveEpoch: p.ActiveEpoch, Keys: keys}, nil
}

// PersistedFromWorkerRing validates and converts a workerwire.KeyRing for persistence.
func PersistedFromWorkerRing(ring workerwire.KeyRing) (PersistedKeyRing, error) {
	if ring.ActiveEpoch == 0 || len(ring.Keys) == 0 {
		return PersistedKeyRing{}, workerwire.ErrWeakSecret
	}
	activeKey, ok := ring.Keys[ring.ActiveEpoch]
	if !ok || len(activeKey) < minSecretBytes {
		return PersistedKeyRing{}, workerwire.ErrWeakSecret
	}
	var prevEpoch uint32
	var prevKey []byte
	for ep, k := range ring.Keys {
		if len(k) < minSecretBytes {
			return PersistedKeyRing{}, workerwire.ErrWeakSecret
		}
		if ep < ring.ActiveEpoch && ep > prevEpoch {
			prevEpoch = ep
			prevKey = k
		}
	}
	out := PersistedKeyRing{
		Kind:        KeyRingKindWorker,
		ActiveEpoch: ring.ActiveEpoch,
		ActiveKey:   append([]byte(nil), activeKey...),
	}
	if prevEpoch > 0 && len(prevKey) >= minSecretBytes {
		out.PreviousEpoch = prevEpoch
		out.PreviousKey = append([]byte(nil), prevKey...)
	}
	return out, nil
}

// WorkerRingFromPersisted converts a PersistedKeyRing back into a workerwire.KeyRing.
func WorkerRingFromPersisted(p PersistedKeyRing) (workerwire.KeyRing, error) {
	if p.ActiveEpoch == 0 || len(p.ActiveKey) < minSecretBytes {
		return workerwire.KeyRing{}, workerwire.ErrWeakSecret
	}
	keys := map[uint32][]byte{
		p.ActiveEpoch: append([]byte(nil), p.ActiveKey...),
	}
	if p.PreviousEpoch > 0 && p.PreviousEpoch != p.ActiveEpoch && len(p.PreviousKey) >= minSecretBytes {
		keys[p.PreviousEpoch] = append([]byte(nil), p.PreviousKey...)
	}
	return workerwire.KeyRing{ActiveEpoch: p.ActiveEpoch, Keys: keys}, nil
}

// ReadKeyRingFile reads a bounded key ring file (<= 64 KiB) and trims surrounding whitespace.
func ReadKeyRingFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxKeyRingFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxKeyRingFileBytes {
		return "", fmt.Errorf("key ring file exceeds %d bytes", maxKeyRingFileBytes)
	}
	return strings.TrimSpace(string(raw)), nil
}

type autoSecretsFile struct {
	TicketSecret       string `json:"ticket_secret"`
	WorkerSharedSecret string `json:"worker_shared_secret"`
}

// AutoSecretsInput holds the current secret configuration passed to EnsureAutoSecrets.
type AutoSecretsInput struct {
	SecretsFile        string
	BlobDir            string
	TicketSecret       string
	TicketKeys         string
	TicketKeysFile     string
	WorkerSharedSecret string
	WorkerSharedKeys   string
	WorkerKeysFile     string
}

// AutoSecretsResult holds resolved secret values returned by EnsureAutoSecrets.
type AutoSecretsResult struct {
	SecretsFile        string
	TicketSecret       string
	WorkerSharedSecret string
}

// EnsureAutoSecrets loads or generates persistent first-boot secrets when
// either ticket or worker secrets are unset.
func EnsureAutoSecrets(in AutoSecretsInput) (AutoSecretsResult, error) {
	res := AutoSecretsResult{
		SecretsFile:        in.SecretsFile,
		TicketSecret:       in.TicketSecret,
		WorkerSharedSecret: in.WorkerSharedSecret,
	}

	needTicket := strings.TrimSpace(in.TicketSecret) == "" &&
		strings.TrimSpace(in.TicketKeys) == "" &&
		strings.TrimSpace(in.TicketKeysFile) == ""
	needWorker := strings.TrimSpace(in.WorkerSharedSecret) == "" &&
		strings.TrimSpace(in.WorkerSharedKeys) == "" &&
		strings.TrimSpace(in.WorkerKeysFile) == ""
	if !needTicket && !needWorker {
		return res, nil
	}

	secretsPath := strings.TrimSpace(in.SecretsFile)
	if secretsPath == "" {
		if blobDir := strings.TrimSpace(in.BlobDir); blobDir != "" {
			secretsPath = filepath.Join(blobDir, ".goby-secrets.json")
			res.SecretsFile = secretsPath
		}
	}
	if secretsPath == "" {
		return AutoSecretsResult{}, errors.New("config: GOBY_AUTO_SECRETS requires GOBY_SECRETS_FILE or GOBY_BLOB_DIR")
	}
	if strings.ContainsAny(secretsPath, "\x00\r\n") {
		return AutoSecretsResult{}, errors.New("config: GOBY_SECRETS_FILE contains control characters")
	}

	var stored autoSecretsFile
	if f, err := os.Open(secretsPath); err == nil {
		raw, readErr := io.ReadAll(io.LimitReader(f, maxKeyRingFileBytes+1))
		_ = f.Close()
		if readErr != nil {
			return AutoSecretsResult{}, fmt.Errorf("config: read auto-secrets file %q: %w", secretsPath, readErr)
		}
		if len(raw) > maxKeyRingFileBytes {
			return AutoSecretsResult{}, fmt.Errorf("config: auto-secrets file %q exceeds %d bytes", secretsPath, maxKeyRingFileBytes)
		}
		if err := json.Unmarshal(raw, &stored); err != nil {
			return AutoSecretsResult{}, fmt.Errorf("config: parse auto-secrets file %q: %w", secretsPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return AutoSecretsResult{}, fmt.Errorf("config: open auto-secrets file %q: %w", secretsPath, err)
	}

	dirty := false
	if len(stored.TicketSecret) < minSecretBytes {
		sec, err := generateRandomSecret()
		if err != nil {
			return AutoSecretsResult{}, fmt.Errorf("config: generate ticket secret: %w", err)
		}
		stored.TicketSecret = sec
		dirty = true
	}
	if len(stored.WorkerSharedSecret) < minSecretBytes {
		sec, err := generateRandomSecret()
		if err != nil {
			return AutoSecretsResult{}, fmt.Errorf("config: generate worker shared secret: %w", err)
		}
		stored.WorkerSharedSecret = sec
		dirty = true
	}

	if dirty {
		if err := writeAutoSecretsAtomic(secretsPath, stored); err != nil {
			return AutoSecretsResult{}, err
		}
	}

	if needTicket {
		res.TicketSecret = stored.TicketSecret
	}
	if needWorker {
		res.WorkerSharedSecret = stored.WorkerSharedSecret
	}
	return res, nil
}

func generateRandomSecret() (string, error) {
	buf := make([]byte, minSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func writeAutoSecretsAtomic(path string, payload autoSecretsFile) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: create auto-secrets directory %q: %w", dir, err)
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("config: marshal auto-secrets: %w", err)
	}
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(dir, ".goby-secrets-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp auto-secrets file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: chmod temp auto-secrets file: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: write temp auto-secrets file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: sync temp auto-secrets file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: close temp auto-secrets file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("config: rename auto-secrets file: %w", err)
	}
	cleanup = false
	return nil
}
