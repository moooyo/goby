package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrDuplicateInternalURL is returned when another live cluster node already
// holds a lease for the exact same internal_url (misconfigured HA deployment).
var ErrDuplicateInternalURL = errors.New("cluster: duplicate internal_url already claimed by another active node")

// URLConflictChecker is an optional extension of LeaseStore that verifies no
// other active node currently claims the same internal_url.
type URLConflictChecker interface {
	CheckURLConflict(ctx context.Context, nodeID, internalURL string) error
}

const (
	// DefaultLeaseHeartbeatInterval is the periodic interval at which LeaseManager
	// renews the local node's lease and refreshes active peers on Ring.
	DefaultLeaseHeartbeatInterval = 5 * time.Second
	// DefaultLeaseTTL is the lease expiration horizon stored in cluster_nodes.
	DefaultLeaseTTL = 20 * time.Second
	// DefaultExpiredLeaseRetention is how long expired cluster_nodes rows are retained
	// past lease_until before periodic pruning removes them.
	DefaultExpiredLeaseRetention = time.Hour
	// DefaultExpiredLeasePruneInterval is the minimum interval between periodic
	// expired-row prune passes executed by PGLeaseStore during heartbeat/sync.
	DefaultExpiredLeasePruneInterval = 5 * time.Minute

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
	pool             *pgxpool.Pool
	expiredRetention time.Duration
	pruneInterval    time.Duration
	now              func() time.Time
	execFn           func(ctx context.Context, sql string, args ...any) error
	conflictCheckFn  func(ctx context.Context, nodeID, internalURL string) (string, error)

	pruneMu     sync.Mutex
	lastPruneAt time.Time
}

var (
	_ LeaseStore         = (*PGLeaseStore)(nil)
	_ URLConflictChecker = (*PGLeaseStore)(nil)
)

// NewPGLeaseStore constructs a PostgreSQL-backed LeaseStore with periodic
// expired-row pruning enabled (1h retention, 5m prune interval).
func NewPGLeaseStore(pool *pgxpool.Pool) *PGLeaseStore {
	return &PGLeaseStore{
		pool:             pool,
		expiredRetention: DefaultExpiredLeaseRetention,
		pruneInterval:    DefaultExpiredLeasePruneInterval,
		now:              time.Now,
	}
}

// WithExpiredLeaseRetention overrides how long expired cluster_nodes rows are
// retained past lease_until before periodic pruning deletes them.
func (s *PGLeaseStore) WithExpiredLeaseRetention(d time.Duration) *PGLeaseStore {
	if s == nil || d <= 0 {
		return s
	}
	s.pruneMu.Lock()
	s.expiredRetention = d
	s.pruneMu.Unlock()
	return s
}

// WithPruneInterval overrides the minimum interval between periodic prune runs.
func (s *PGLeaseStore) WithPruneInterval(d time.Duration) *PGLeaseStore {
	if s == nil || d <= 0 {
		return s
	}
	s.pruneMu.Lock()
	s.pruneInterval = d
	s.pruneMu.Unlock()
	return s
}

func (s *PGLeaseStore) exec(ctx context.Context, sql string, args ...any) error {
	if s == nil {
		return errors.New("cluster: postgres pool is required")
	}
	if s.execFn != nil {
		return s.execFn(ctx, sql, args...)
	}
	if s.pool == nil {
		return errors.New("cluster: postgres pool is required")
	}
	_, err := s.pool.Exec(ctx, sql, args...)
	return err
}

// CheckURLConflict returns ErrDuplicateInternalURL if another live cluster_nodes
// row (node_id <> self AND lease_until > now()) already holds internalURL.
func (s *PGLeaseStore) CheckURLConflict(ctx context.Context, nodeID, internalURL string) error {
	if s == nil {
		return errors.New("cluster: postgres pool is required")
	}
	nodeID = strings.TrimSpace(nodeID)
	validatedURL, err := ValidatePeerURL(internalURL)
	if err != nil {
		return err
	}
	if nodeID == "" {
		return errors.New("cluster: node_id is required")
	}

	if s.conflictCheckFn != nil {
		otherID, err := s.conflictCheckFn(ctx, nodeID, validatedURL)
		if err != nil {
			return err
		}
		if strings.TrimSpace(otherID) != "" {
			return fmt.Errorf("%w: %q is held by active node %q", ErrDuplicateInternalURL, validatedURL, otherID)
		}
		return nil
	}
	if s.pool == nil {
		return nil
	}

	var otherID string
	err = s.pool.QueryRow(ctx, `
		SELECT node_id
		FROM cluster_nodes
		WHERE internal_url = $1
		  AND node_id <> $2
		  AND lease_until > now()
		LIMIT 1
	`, validatedURL, nodeID).Scan(&otherID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	return fmt.Errorf("%w: %q is held by active node %q", ErrDuplicateInternalURL, validatedURL, otherID)
}

// UpsertLease inserts or renews the lease for (nodeID, internalURL) using
// PostgreSQL server now() + ttl, failing fast with ErrDuplicateInternalURL if
// another active node already holds internalURL, and periodically prunes
// long-expired rows so crashed ephemeral pods do not accumulate unboundedly.
func (s *PGLeaseStore) UpsertLease(ctx context.Context, nodeID, internalURL string, ttl time.Duration) error {
	if s == nil || (s.pool == nil && s.execFn == nil) {
		return errors.New("cluster: postgres pool is required")
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return errors.New("cluster: node_id and internal_url are required")
	}
	validatedURL, err := ValidatePeerURL(internalURL)
	if err != nil {
		return err
	}
	ttlMS := ttl.Milliseconds()
	if ttlMS <= 0 {
		ttlMS = DefaultLeaseTTL.Milliseconds()
	}

	// Production PG path: serialize duplicate-URL detection and lease upsert in
	// a single transaction guarded by a per-URL advisory lock so simultaneous
	// boots with identical GOBY_INTERNAL_URL cannot race past the check.
	if s.pool != nil && s.execFn == nil && s.conflictCheckFn == nil {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()

		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('goby_cluster_url:' || $1, 0))`, validatedURL); err != nil {
			return err
		}
		var otherID string
		err = tx.QueryRow(ctx, `
			SELECT node_id
			FROM cluster_nodes
			WHERE internal_url = $1
			  AND node_id <> $2
			  AND lease_until > now()
			LIMIT 1
		`, validatedURL, nodeID).Scan(&otherID)
		if err == nil {
			return fmt.Errorf("%w: %q is held by active node %q", ErrDuplicateInternalURL, validatedURL, otherID)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO cluster_nodes (node_id, internal_url, last_heartbeat_at, lease_until)
			VALUES ($1, $2, now(), now() + ($3 * interval '1 millisecond'))
			ON CONFLICT (node_id) DO UPDATE
			SET internal_url      = EXCLUDED.internal_url,
			    last_heartbeat_at = now(),
			    lease_until       = now() + ($3 * interval '1 millisecond')
		`, nodeID, validatedURL, ttlMS); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		s.maybePruneExpired(ctx)
		return nil
	}

	if s.conflictCheckFn != nil || s.pool != nil {
		if err := s.CheckURLConflict(ctx, nodeID, validatedURL); err != nil {
			return err
		}
	}
	if err := s.exec(ctx, `
		INSERT INTO cluster_nodes (node_id, internal_url, last_heartbeat_at, lease_until)
		VALUES ($1, $2, now(), now() + ($3 * interval '1 millisecond'))
		ON CONFLICT (node_id) DO UPDATE
		SET internal_url      = EXCLUDED.internal_url,
		    last_heartbeat_at = now(),
		    lease_until       = now() + ($3 * interval '1 millisecond')
	`, nodeID, validatedURL, ttlMS); err != nil {
		return err
	}
	s.maybePruneExpired(ctx)
	return nil
}

// PruneExpiredLeases deletes cluster_nodes rows whose lease_until is older than
// PostgreSQL now() minus the configured expired-lease retention window.
func (s *PGLeaseStore) PruneExpiredLeases(ctx context.Context) error {
	if s == nil || (s.pool == nil && s.execFn == nil) {
		return errors.New("cluster: postgres pool is required")
	}
	s.pruneMu.Lock()
	retention := s.expiredRetention
	s.pruneMu.Unlock()
	if retention <= 0 {
		retention = DefaultExpiredLeaseRetention
	}
	return s.exec(ctx, `
		DELETE FROM cluster_nodes
		WHERE lease_until < now() - ($1 * interval '1 millisecond')
	`, retention.Milliseconds())
}

func (s *PGLeaseStore) maybePruneExpired(ctx context.Context) {
	if s == nil {
		return
	}
	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	s.pruneMu.Lock()
	interval := s.pruneInterval
	if interval <= 0 {
		interval = DefaultExpiredLeasePruneInterval
	}
	if !s.lastPruneAt.IsZero() && now.Sub(s.lastPruneAt) < interval {
		s.pruneMu.Unlock()
		return
	}
	prev := s.lastPruneAt
	s.lastPruneAt = now
	s.pruneMu.Unlock()

	if err := s.PruneExpiredLeases(ctx); err != nil {
		s.pruneMu.Lock()
		if s.lastPruneAt.Equal(now) {
			s.lastPruneAt = prev
		}
		s.pruneMu.Unlock()
	}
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
	if nodeID == "" {
		return nil, errors.New("cluster: node_id is required")
	}
	internalURL, err := ValidatePeerURL(cfg.InternalURL)
	if err != nil {
		return nil, err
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

	if _, isChecker := m.store.(URLConflictChecker); !isChecker {
		existing, listErr := m.store.ListActivePeers(opCtx)
		if listErr != nil {
			return listErr
		}
		for _, p := range existing {
			if p.NodeID != m.nodeID && NormalizePeerURL(p.InternalURL) == m.internalURL {
				return fmt.Errorf("%w: %q is held by active node %q", ErrDuplicateInternalURL, m.internalURL, p.NodeID)
			}
		}
	}

	if err := m.store.UpsertLease(opCtx, m.nodeID, m.internalURL, m.leaseTTL); err != nil {
		return err
	}
	active, err := m.store.ListActivePeers(opCtx)
	if err != nil {
		return err
	}

	seen := make(map[string]struct{}, len(active)+len(m.staticPeerURLs)+1)
	seen[m.internalURL] = struct{}{}
	for _, u := range m.staticPeerURLs {
		seen[u] = struct{}{}
	}
	for _, p := range active {
		if u := NormalizePeerURL(p.InternalURL); u != "" {
			seen[u] = struct{}{}
		}
	}
	merged := make([]string, 0, len(seen))
	for u := range seen {
		merged = append(merged, u)
	}
	sort.Strings(merged)

	if !m.ring.peersEqual(merged) {
		m.ring.UpdatePeers(merged)
	}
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
		if errors.Is(err, ErrDuplicateInternalURL) {
			cancel()
			m.mu.Lock()
			m.started = false
			m.cancel = nil
			m.mu.Unlock()
			return err
		}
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
