package cluster

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// DefaultLeaseHeartbeatInterval is the periodic interval at which LeaseManager
	// renews the local node's lease and refreshes active peers on Ring.
	DefaultLeaseHeartbeatInterval = 5 * time.Second
	// DefaultLeaseTTL is the lease expiration horizon stored in cluster_nodes.
	DefaultLeaseTTL = 20 * time.Second

	defaultLeaseOpTimeout = 5 * time.Second
)

// PeerLease represents an active cluster node registration row in cluster_nodes.
type PeerLease struct {
	NodeID          string
	InternalURL     string
	LastHeartbeatAt time.Time
	LeaseUntil      time.Time
}

// LeaseStore persists and queries dynamic cluster peer leases.
type LeaseStore interface {
	UpsertLease(ctx context.Context, nodeID, internalURL string, ttl time.Duration) error
	ListActivePeers(ctx context.Context) ([]PeerLease, error)
	DeleteLease(ctx context.Context, nodeID string) error
}

// PGLeaseStore implements LeaseStore backed by PostgreSQL 17 cluster_nodes,
// relying strictly on PostgreSQL server now() to eliminate clock-skew drift
// across homogeneous replicas.
type PGLeaseStore struct {
	pool *pgxpool.Pool
}

var _ LeaseStore = (*PGLeaseStore)(nil)

// NewPGLeaseStore constructs a PostgreSQL-backed LeaseStore.
func NewPGLeaseStore(pool *pgxpool.Pool) *PGLeaseStore {
	return &PGLeaseStore{pool: pool}
}

// UpsertLease inserts or renews the lease for (nodeID, internalURL) using
// PostgreSQL server now() + ttl.
func (s *PGLeaseStore) UpsertLease(ctx context.Context, nodeID, internalURL string, ttl time.Duration) error {
	if s == nil || s.pool == nil {
		return errors.New("cluster: postgres pool is required")
	}
	nodeID = strings.TrimSpace(nodeID)
	internalURL = NormalizePeerURL(internalURL)
	if nodeID == "" || internalURL == "" {
		return errors.New("cluster: node_id and internal_url are required")
	}
	ttlMS := ttl.Milliseconds()
	if ttlMS <= 0 {
		ttlMS = DefaultLeaseTTL.Milliseconds()
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO cluster_nodes (node_id, internal_url, last_heartbeat_at, lease_until)
		VALUES ($1, $2, now(), now() + ($3 * interval '1 millisecond'))
		ON CONFLICT (node_id) DO UPDATE
		SET internal_url      = EXCLUDED.internal_url,
		    last_heartbeat_at = now(),
		    lease_until       = now() + ($3 * interval '1 millisecond')
	`, nodeID, internalURL, ttlMS)
	return err
}

// ListActivePeers returns all cluster_nodes rows whose lease_until > now().
func (s *PGLeaseStore) ListActivePeers(ctx context.Context) ([]PeerLease, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("cluster: postgres pool is required")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT node_id, internal_url, last_heartbeat_at, lease_until
		FROM cluster_nodes
		WHERE lease_until > now()
		ORDER BY node_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var peers []PeerLease
	for rows.Next() {
		var p PeerLease
		if err := rows.Scan(&p.NodeID, &p.InternalURL, &p.LastHeartbeatAt, &p.LeaseUntil); err != nil {
			return nil, err
		}
		p.InternalURL = NormalizePeerURL(p.InternalURL)
		if p.InternalURL != "" {
			peers = append(peers, p)
		}
	}
	return peers, rows.Err()
}

// DeleteLease cleanly removes nodeID's lease row on graceful node shutdown.
func (s *PGLeaseStore) DeleteLease(ctx context.Context, nodeID string) error {
	if s == nil || s.pool == nil {
		return errors.New("cluster: postgres pool is required")
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM cluster_nodes WHERE node_id = $1`, nodeID)
	return err
}

// LeaseConfig configures dynamic peer discovery and heartbeat intervals for LeaseManager.
type LeaseConfig struct {
	NodeID            string
	InternalURL       string
	StaticPeerURLs    []string
	HeartbeatInterval time.Duration // defaults to 5s
	LeaseTTL          time.Duration // defaults to 20s
	Logger            *slog.Logger
}

// LeaseManager periodically heartbeats the local node into LeaseStore, discovers
// all active peers, merges optional static PeerURLs, and updates Ring atomically.
type LeaseManager struct {
	store             LeaseStore
	ring              *Ring
	nodeID            string
	internalURL       string
	staticPeerURLs    []string
	heartbeatInterval time.Duration
	leaseTTL          time.Duration
	logger            *slog.Logger

	mu      sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewLeaseManager constructs a LeaseManager bound to store and ring.
func NewLeaseManager(store LeaseStore, ring *Ring, cfg LeaseConfig) (*LeaseManager, error) {
	if store == nil {
		return nil, errors.New("cluster: lease store is required")
	}
	if ring == nil {
		return nil, errors.New("cluster: ring is required")
	}
	nodeID := strings.TrimSpace(cfg.NodeID)
	internalURL := NormalizePeerURL(cfg.InternalURL)
	if nodeID == "" {
		return nil, errors.New("cluster: node_id is required")
	}
	if internalURL == "" {
		return nil, errors.New("cluster: internal_url is required")
	}
	interval := cfg.HeartbeatInterval
	if interval <= 0 {
		interval = DefaultLeaseHeartbeatInterval
	}
	ttl := cfg.LeaseTTL
	if ttl <= 0 {
		ttl = DefaultLeaseTTL
	}
	if ttl <= interval {
		ttl = interval * 4
	}
	staticPeers := make([]string, 0, len(cfg.StaticPeerURLs))
	for _, raw := range cfg.StaticPeerURLs {
		if u := NormalizePeerURL(raw); u != "" {
			staticPeers = append(staticPeers, u)
		}
	}
	return &LeaseManager{
		store:             store,
		ring:              ring,
		nodeID:            nodeID,
		internalURL:       internalURL,
		staticPeerURLs:    staticPeers,
		heartbeatInterval: interval,
		leaseTTL:          ttl,
		logger:            cfg.Logger,
	}, nil
}

// SyncOnce executes one immediate heartbeat + active-peer discovery cycle and
// updates the consistent-hash ring with live dynamic peers plus static peers.
func (m *LeaseManager) SyncOnce(ctx context.Context) error {
	if m == nil {
		return nil
	}
	opCtx := ctx
	if opCtx == nil {
		opCtx = context.Background()
	}
	if _, hasDeadline := opCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		opCtx, cancel = context.WithTimeout(opCtx, defaultLeaseOpTimeout)
		defer cancel()
	}

	if err := m.store.UpsertLease(opCtx, m.nodeID, m.internalURL, m.leaseTTL); err != nil {
		return err
	}
	active, err := m.store.ListActivePeers(opCtx)
	if err != nil {
		return err
	}

	merged := make([]string, 0, len(active)+len(m.staticPeerURLs)+1)
	merged = append(merged, m.internalURL)
	merged = append(merged, m.staticPeerURLs...)
	for _, p := range active {
		if u := NormalizePeerURL(p.InternalURL); u != "" {
			merged = append(merged, u)
		}
	}
	m.ring.UpdatePeers(merged)
	return nil
}

// Start performs an initial best-effort synchronous lease sync and launches the
// periodic heartbeat/discovery loop.
func (m *LeaseManager) Start(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("cluster: lease manager closed")
	}
	if m.started {
		m.mu.Unlock()
		return nil
	}
	parent := ctx
	if parent == nil {
		parent = context.Background()
	}
	bgCtx, cancel := context.WithCancel(parent)
	m.started = true
	m.cancel = cancel
	m.mu.Unlock()

	if err := m.SyncOnce(bgCtx); err != nil && !errors.Is(err, context.Canceled) {
		if m.logger != nil {
			m.logger.Warn("cluster lease initial sync failed; periodic retry active",
				"node_id", m.nodeID,
				"err", err,
			)
		}
	}

	m.wg.Add(1)
	go m.loop(bgCtx)
	return nil
}

func (m *LeaseManager) loop(ctx context.Context) {
	defer m.wg.Done()
	tk := time.NewTicker(m.heartbeatInterval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			if err := m.SyncOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				if m.logger != nil {
					m.logger.Warn("cluster lease sync failed",
						"node_id", m.nodeID,
						"err", err,
					)
				}
			}
		}
	}
}

// Close stops the periodic heartbeat loop and removes this node's lease row
// cleanly from LeaseStore.
func (m *LeaseManager) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.wg.Wait()
		return nil
	}
	m.closed = true
	cancel := m.cancel
	m.cancel = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()

	delCtx := ctx
	if delCtx == nil {
		delCtx = context.Background()
	}
	if _, hasDeadline := delCtx.Deadline(); !hasDeadline {
		var delCancel context.CancelFunc
		delCtx, delCancel = context.WithTimeout(delCtx, defaultLeaseOpTimeout)
		defer delCancel()
	}
	return m.store.DeleteLease(delCtx, m.nodeID)
}
