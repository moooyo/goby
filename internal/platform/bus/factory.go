package bus

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// BackendKind selects the underlying cross-node event bus implementation.
type BackendKind string

const (
	// BackendPGOutbox uses PostgreSQL cluster_events outbox v2 + pg_notify
	// pointer envelopes for durable topics and pure pg_notify for ephemeral signals.
	BackendPGOutbox BackendKind = "pg_outbox"

	// BackendPGWAL streams PostgreSQL 17 logical replication (pgoutput v1)
	// directly from core state tables and uses zero-table pg_notify for ephemeral signals.
	// Frozen by default due to known data-correctness issues; requires explicit
	// AllowExperimentalWAL opt-in on BusConfig.
	BackendPGWAL BackendKind = "pg_wal"

	// BackendNATS uses NATS 2.x JetStream for durable state topics and NATS Core
	// for zero-persistence ephemeral signaling topics.
	BackendNATS BackendKind = "nats"
)

const (
	DefaultWALPublication = "goby_state_pub"
	DefaultWALSlotPrefix  = "goby_wal"
	DefaultNATSStream     = "GOBY_STATE"
)

// ErrWALBackendFrozen is returned when BackendPGWAL is requested without
// explicit experimental opt-in. WALBus is frozen due to known logical
// replication correctness bugs (endLSN calculation from decoded pgoutput payload
// length, pre-commit LSN ACK, and missing REPLICA IDENTITY FULL).
var ErrWALBackendFrozen = errors.New("bus: pg_wal backend is frozen and disabled by default due to known data-correctness issues; use pg_outbox or nats (or set AllowExperimentalWAL for testing)")

var (
	_ StateStream = (*PGBus)(nil)
	_ StateStream = (*WALBus)(nil)
	_ StateStream = (*NATSBus)(nil)
)

// Valid reports whether k is a supported Bus backend kind.
func (k BackendKind) Valid() bool {
	switch k {
	case BackendPGOutbox, BackendPGWAL, BackendNATS:
		return true
	default:
		return false
	}
}

// ParseBackendKind parses a backend name (empty defaults to BackendPGOutbox).
func ParseBackendKind(raw string) (BackendKind, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		return BackendPGOutbox, nil
	}
	kind := BackendKind(norm)
	if !kind.Valid() {
		return "", fmt.Errorf("bus: unsupported backend %q (must be pg_outbox|pg_wal|nats)", raw)
	}
	return kind, nil
}

// BusConfig configures pluggable StateStream backend construction.
type BusConfig struct {
	Backend BackendKind
	NodeID  string

	// PostgreSQL direct session-mode pool and DSN (used by pg_outbox and pg_wal).
	PGPool            *pgxpool.Pool
	DirectDatabaseURL string

	// PostgreSQL 17 logical replication settings (used by pg_wal).
	WALPublication string
	WALSlotPrefix  string
	WALSlotName    string
	WALTemporary   *bool

	// AllowExperimentalWAL explicitly opts into the frozen pg_wal backend.
	// Production deployments must use pg_outbox or nats.
	AllowExperimentalWAL bool

	// NATS 2.x Core + JetStream settings (used by nats).
	NATSURL    string
	NATSToken  string
	NATSStream string
}

// Validate checks backend-specific BusConfig invariants.
func (c BusConfig) Validate() error {
	kind := c.Backend
	if kind == "" {
		kind = BackendPGOutbox
	}
	if !kind.Valid() {
		return fmt.Errorf("bus: unsupported backend %q (must be pg_outbox|pg_wal|nats)", c.Backend)
	}
	if strings.TrimSpace(c.NodeID) == "" {
		return errors.New("bus: empty node ID")
	}
	switch kind {
	case BackendPGOutbox:
		if c.PGPool == nil {
			return errors.New("bus: pg_outbox requires non-nil PGPool")
		}
	case BackendPGWAL:
		if !c.AllowExperimentalWAL {
			return ErrWALBackendFrozen
		}
		if strings.TrimSpace(c.DirectDatabaseURL) == "" {
			return errors.New("bus: pg_wal requires DirectDatabaseURL")
		}
		pub := strings.TrimSpace(c.WALPublication)
		if pub == "" {
			pub = DefaultWALPublication
		}
		if !isSafePGIdent(pub) {
			return fmt.Errorf("bus: invalid WAL publication identifier %q", pub)
		}
		prefix := strings.TrimSpace(c.WALSlotPrefix)
		if prefix == "" {
			prefix = DefaultWALSlotPrefix
		}
		if !isSafePGIdent(prefix) {
			return fmt.Errorf("bus: invalid WAL slot prefix %q", prefix)
		}
	case BackendNATS:
		if strings.TrimSpace(c.NATSURL) == "" {
			return errors.New("bus: nats requires NATSURL")
		}
	}
	return nil
}

// NewDeferred constructs the configured StateStream backend without starting
// background consumption so callers can capture CurrentWatermark, load initial
// snapshots, and then call StartFrom(ctx, W0) with zero missed events.
func NewDeferred(ctx context.Context, cfg BusConfig) (StateStream, error) {
	if cfg.Backend == "" {
		cfg.Backend = BackendPGOutbox
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	switch cfg.Backend {
	case BackendPGOutbox:
		return NewPGBusDeferred(cfg.PGPool, cfg.NodeID)
	case BackendPGWAL:
		return NewWALBusDeferred(WALConfig{
			NodeID:            cfg.NodeID,
			DirectDatabaseURL: cfg.DirectDatabaseURL,
			Pool:              cfg.PGPool,
			Publication:       cfg.WALPublication,
			SlotPrefix:        cfg.WALSlotPrefix,
			SlotName:          cfg.WALSlotName,
			TemporarySlot:     cfg.WALTemporary,
		})
	case BackendNATS:
		return NewNATSBusDeferred(ctx, NATSConfig{
			NodeID: cfg.NodeID,
			URL:    cfg.NATSURL,
			Token:  cfg.NATSToken,
			Stream: cfg.NATSStream,
		})
	default:
		return nil, fmt.Errorf("bus: unsupported backend %q", cfg.Backend)
	}
}

// New constructs and immediately starts the configured StateStream backend.
func New(ctx context.Context, cfg BusConfig) (StateStream, error) {
	stream, err := NewDeferred(ctx, cfg)
	if err != nil {
		return nil, err
	}
	w0, err := stream.CurrentWatermark(ctx)
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if err := stream.StartFrom(ctx, w0); err != nil {
		_ = stream.Close()
		return nil, err
	}
	return stream, nil
}
