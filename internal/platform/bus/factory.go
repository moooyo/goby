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

	// BackendNATS uses NATS 2.x JetStream for durable state topics and NATS Core
	// for zero-persistence ephemeral signaling topics.
	BackendNATS BackendKind = "nats"
)

const (
	DefaultNATSStream = "GOBY_STATE"
)

var (
	_ StateStream = (*PGBus)(nil)
	_ StateStream = (*NATSBus)(nil)
)

// Valid reports whether k is a supported Bus backend kind.
func (k BackendKind) Valid() bool {
	switch k {
	case BackendPGOutbox, BackendNATS:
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
		return "", fmt.Errorf("bus: unsupported backend %q (must be pg_outbox|nats)", raw)
	}
	return kind, nil
}

// BusConfig configures pluggable StateStream backend construction.
type BusConfig struct {
	Backend BackendKind
	NodeID  string

	// PostgreSQL direct session-mode pool (used by pg_outbox).
	PGPool            *pgxpool.Pool
	DirectDatabaseURL string

	// NATS 2.x Core + JetStream settings (used by nats).
	NATSURL      string
	NATSToken    string
	NATSStream   string
	NATSReplicas int
}

// Validate checks backend-specific BusConfig invariants.
func (c BusConfig) Validate() error {
	kind := c.Backend
	if kind == "" {
		kind = BackendPGOutbox
	}
	if !kind.Valid() {
		return fmt.Errorf("bus: unsupported backend %q (must be pg_outbox|nats)", c.Backend)
	}
	if strings.TrimSpace(c.NodeID) == "" {
		return errors.New("bus: empty node ID")
	}
	switch kind {
	case BackendPGOutbox:
		if c.PGPool == nil {
			return errors.New("bus: pg_outbox requires non-nil PGPool")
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
	case BackendNATS:
		return NewNATSBusDeferred(ctx, NATSConfig{
			NodeID:   cfg.NodeID,
			URL:      cfg.NATSURL,
			Token:    cfg.NATSToken,
			Stream:   cfg.NATSStream,
			Replicas: cfg.NATSReplicas,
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
