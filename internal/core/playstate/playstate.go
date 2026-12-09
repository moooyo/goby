package playstate

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/platform/bus"
)

// ItemState is the protocol-neutral persisted playstate for one (user, item).
type ItemState struct {
	UserID         int64
	ItemID         int64
	Watched        bool
	PositionMS     int64
	PlayCount      int32
	Favorite       bool
	LastPlayedUnix int64
}

// ActiveStream is a compact, read-only observation entry for an in-flight stream
// (used for concurrency enforcement and Admin observability; protocol-specific
// bidirectional remote control stays inside compat adapters).
type ActiveStream struct {
	SessionID  int64  `json:"session_id"`
	UserID     int64  `json:"user_id"`
	ItemID     int64  `json:"item_id"`
	AssetID    int64  `json:"asset_id"`
	Tier       string `json:"tier"` // direct_play | cmaf_remux | demuxed_hybrid | transcode
	PositionMS int64  `json:"position_ms"`
	Paused     bool   `json:"paused"`
	NodeID     string `json:"node_id"`
	UpdatedAt  int64  `json:"updated_at"`
}

// DeltaHook is invoked synchronously on write-through updates so the local CQRS
// catalog index reflects Read-Your-Writes immediately before async DB flush.
type DeltaHook func(state ItemState)

// Store persists user playstate in batches or synchronously on critical transitions.
type Store interface {
	UpsertBatch(ctx context.Context, states []ItemState) error
	Get(ctx context.Context, userID, itemID int64) (ItemState, bool, error)
}

// Config controls coalesced heartbeat flush cadence and active stream TTL.
type Config struct {
	NodeID        string
	FlushInterval time.Duration
	ActiveTTL     time.Duration
}

// Service implements RFC v1.2 Write-Through Read-Your-Writes playstate:
//   - Regular TimeUpdate heartbeats update local state synchronously and coalesce
//     per (user_id, item_id) into 5-10s batched UNNEST flushes to PostgreSQL.
//   - Critical transitions (Stopped, MarkPlayed, MarkFavorite) commit immediately
//     to PostgreSQL, update local memory synchronously, and broadcast over Bus.
//   - Read-only active playback observations stay purely in memory + Bus.
type Service struct {
	store    Store
	eventBus bus.Bus
	cfg      Config

	hookMu sync.RWMutex
	hooks  []DeltaHook

	pendingMu sync.Mutex
	pending   map[userItemKey]ItemState

	activeMu sync.RWMutex
	active   map[int64]ActiveStream // keyed by session_id

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type userItemKey struct {
	userID int64
	itemID int64
}

// NewService creates a playstate service.
func NewService(store Store, eventBus bus.Bus, cfg Config) *Service {
	if cfg.NodeID == "" {
		cfg.NodeID = "goby-node"
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 5 * time.Second
	}
	if cfg.ActiveTTL <= 0 {
		cfg.ActiveTTL = 90 * time.Second
	}
	return &Service{
		store:    store,
		eventBus: eventBus,
		cfg:      cfg,
		pending:  make(map[userItemKey]ItemState),
		active:   make(map[int64]ActiveStream),
	}
}

// OnDelta registers a synchronous write-through listener (e.g. core/catalog CQRS index).
func (s *Service) OnDelta(hook DeltaHook) {
	s.hookMu.Lock()
	s.hooks = append(s.hooks, hook)
	s.hookMu.Unlock()
}

// Start launches background batch flushing and cross-node bus listeners.
func (s *Service) Start(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel

	var unsubPS, unsubLive func()
	if s.eventBus != nil {
		unsubPS = s.eventBus.Subscribe(bus.TopicPlaystate, func(_ context.Context, ev bus.Event) {
			if ev.NodeID == s.cfg.NodeID {
				return
			}
			var st ItemState
			if err := json.Unmarshal(ev.Payload, &st); err == nil && st.UserID > 0 && st.ItemID > 0 {
				s.emitLocalHooks(st)
			}
		})
		unsubLive = s.eventBus.Subscribe(bus.TopicLiveSession, func(_ context.Context, ev bus.Event) {
			var msg struct {
				Remove bool         `json:"remove,omitempty"`
				Stream ActiveStream `json:"stream"`
			}
			if err := json.Unmarshal(ev.Payload, &msg); err != nil || msg.Stream.SessionID <= 0 {
				return
			}
			s.activeMu.Lock()
			if msg.Remove {
				delete(s.active, msg.Stream.SessionID)
			} else {
				s.active[msg.Stream.SessionID] = msg.Stream
			}
			s.activeMu.Unlock()
		})
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		tk := time.NewTicker(s.cfg.FlushInterval)
		defer tk.Stop()
		defer func() {
			if unsubPS != nil {
				unsubPS()
			}
			if unsubLive != nil {
				unsubLive()
			}
		}()
		for {
			select {
			case <-runCtx.Done():
				_ = s.Flush(context.Background())
				return
			case <-tk.C:
				_ = s.Flush(runCtx)
				s.pruneActive(time.Now().UTC())
			}
		}
	}()
}

// Stop flushes pending heartbeats and stops background goroutines.
func (s *Service) Stop() {
	if r := s.cancel; r != nil {
		r()
	}
	s.wg.Wait()
}

// ReportHeartbeat processes a regular playback progress heartbeat:
// synchronous write-through into memory + coalesced async DB batch flush.
func (s *Service) ReportHeartbeat(ctx context.Context, stream ActiveStream, now time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stream.NodeID = s.cfg.NodeID
	stream.UpdatedAt = now.Unix()

	s.activeMu.Lock()
	s.active[stream.SessionID] = stream
	s.activeMu.Unlock()

	if stream.UserID > 0 && stream.ItemID > 0 {
		key := userItemKey{userID: stream.UserID, itemID: stream.ItemID}
		s.pendingMu.Lock()
		st, exists := s.pending[key]
		if !exists {
			if cur, ok, err := s.store.Get(ctx, stream.UserID, stream.ItemID); err == nil && ok {
				st = cur
			} else {
				st = ItemState{UserID: stream.UserID, ItemID: stream.ItemID}
			}
		}
		st.PositionMS = max(stream.PositionMS, 0)
		st.LastPlayedUnix = now.Unix()
		s.pending[key] = st
		s.pendingMu.Unlock()

		s.emitLocalHooks(st)
	}
}

// ReportStopped commits playback completion/stop synchronously to PostgreSQL,
// updates in-memory state immediately, removes the active stream, and broadcasts
// the delta to peer nodes.
func (s *Service) ReportStopped(ctx context.Context, sessionID, userID, itemID, positionMS, durationMS int64, now time.Time) (ItemState, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.activeMu.Lock()
	delete(s.active, sessionID)
	s.activeMu.Unlock()
	if s.eventBus != nil && sessionID > 0 {
		_ = s.eventBus.Publish(ctx, bus.TopicLiveSession, map[string]any{
			"remove": true,
			"stream": ActiveStream{SessionID: sessionID},
		})
	}

	st := s.loadCurrent(ctx, userID, itemID)
	st.LastPlayedUnix = now.Unix()
	if durationMS > 0 && positionMS*100 >= durationMS*90 {
		st.Watched = true
		st.PositionMS = 0
		st.PlayCount++
	} else {
		st.PositionMS = max(positionMS, 0)
	}
	return s.commitCritical(ctx, st)
}

// SetWatched marks an item watched/unwatched immediately with synchronous write-through.
func (s *Service) SetWatched(ctx context.Context, userID, itemID int64, watched bool, now time.Time) (ItemState, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	st := s.loadCurrent(ctx, userID, itemID)
	st.Watched = watched
	if watched {
		st.PositionMS = 0
		if st.PlayCount == 0 {
			st.PlayCount = 1
		}
		st.LastPlayedUnix = now.Unix()
	}
	return s.commitCritical(ctx, st)
}

// SetFavorite toggles favorite state immediately with synchronous write-through.
func (s *Service) SetFavorite(ctx context.Context, userID, itemID int64, favorite bool) (ItemState, error) {
	st := s.loadCurrent(ctx, userID, itemID)
	st.Favorite = favorite
	return s.commitCritical(ctx, st)
}

// ActiveStreams returns a read-only snapshot of live playback streams across the cluster.
func (s *Service) ActiveStreams(now time.Time) []ActiveStream {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	s.activeMu.RLock()
	defer s.activeMu.RUnlock()
	out := make([]ActiveStream, 0, len(s.active))
	for _, st := range s.active {
		if st.UpdatedAt >= cutoff {
			out = append(out, st)
		}
	}
	return out
}

// ActiveCountForUser counts live streams for userID (used for max_active_sessions checks).
func (s *Service) ActiveCountForUser(userID int64, now time.Time) int {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	s.activeMu.RLock()
	defer s.activeMu.RUnlock()
	n := 0
	for _, st := range s.active {
		if st.UserID == userID && st.UpdatedAt >= cutoff {
			n++
		}
	}
	return n
}

// Flush writes all coalesced heartbeats in one batched UpsertBatch call.
func (s *Service) Flush(ctx context.Context) error {
	s.pendingMu.Lock()
	if len(s.pending) == 0 {
		s.pendingMu.Unlock()
		return nil
	}
	batch := make([]ItemState, 0, len(s.pending))
	for k, v := range s.pending {
		batch = append(batch, v)
		delete(s.pending, k)
	}
	s.pendingMu.Unlock()

	if err := s.store.UpsertBatch(ctx, batch); err != nil {
		// Re-queue on transient failure without losing newer updates.
		s.pendingMu.Lock()
		for _, st := range batch {
			k := userItemKey{userID: st.UserID, itemID: st.ItemID}
			if _, newer := s.pending[k]; !newer {
				s.pending[k] = st
			}
		}
		s.pendingMu.Unlock()
		return err
	}
	return nil
}

func (s *Service) loadCurrent(ctx context.Context, userID, itemID int64) ItemState {
	key := userItemKey{userID: userID, itemID: itemID}
	s.pendingMu.Lock()
	if st, ok := s.pending[key]; ok {
		s.pendingMu.Unlock()
		return st
	}
	s.pendingMu.Unlock()
	if st, ok, err := s.store.Get(ctx, userID, itemID); err == nil && ok {
		return st
	}
	return ItemState{UserID: userID, ItemID: itemID}
}

func (s *Service) commitCritical(ctx context.Context, st ItemState) (ItemState, error) {
	key := userItemKey{userID: st.UserID, itemID: st.ItemID}
	s.pendingMu.Lock()
	delete(s.pending, key)
	s.pendingMu.Unlock()

	if err := s.store.UpsertBatch(ctx, []ItemState{st}); err != nil {
		return ItemState{}, err
	}
	s.emitLocalHooks(st)
	if s.eventBus != nil {
		_ = s.eventBus.Publish(ctx, bus.TopicPlaystate, st)
	}
	return st, nil
}

func (s *Service) emitLocalHooks(st ItemState) {
	s.hookMu.RLock()
	hooks := append([]DeltaHook(nil), s.hooks...)
	s.hookMu.RUnlock()
	for _, h := range hooks {
		h(st)
	}
}

func (s *Service) pruneActive(now time.Time) {
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	s.activeMu.Lock()
	for id, st := range s.active {
		if st.UpdatedAt < cutoff {
			delete(s.active, id)
		}
	}
	s.activeMu.Unlock()
}

// PGStore persists playstate batches using bulk UNNEST into user_item_state.
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPGStore returns a PostgreSQL 17 playstate store.
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool}
}

func (p *PGStore) UpsertBatch(ctx context.Context, states []ItemState) error {
	if len(states) == 0 {
		return nil
	}
	userIDs := make([]int64, len(states))
	itemIDs := make([]int64, len(states))
	watched := make([]bool, len(states))
	posMS := make([]int64, len(states))
	playCounts := make([]int32, len(states))
	favorites := make([]bool, len(states))
	lastPlayed := make([]*time.Time, len(states))
	for i, st := range states {
		userIDs[i] = st.UserID
		itemIDs[i] = st.ItemID
		watched[i] = st.Watched
		posMS[i] = st.PositionMS
		playCounts[i] = st.PlayCount
		favorites[i] = st.Favorite
		if st.LastPlayedUnix > 0 {
			ts := time.Unix(st.LastPlayedUnix, 0).UTC()
			lastPlayed[i] = &ts
		}
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO user_item_state (user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, updated_at)
		SELECT u, i, w, pos, pc, fav, lp, now()
		FROM unnest($1::bigint[], $2::bigint[], $3::boolean[], $4::bigint[], $5::integer[], $6::boolean[], $7::timestamptz[])
		     AS t(u, i, w, pos, pc, fav, lp)
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			watched = EXCLUDED.watched,
			position_ms = EXCLUDED.position_ms,
			play_count = EXCLUDED.play_count,
			favorite = EXCLUDED.favorite,
			last_played_at = COALESCE(EXCLUDED.last_played_at, user_item_state.last_played_at),
			updated_at = now()`,
		userIDs, itemIDs, watched, posMS, playCounts, favorites, lastPlayed,
	)
	return err
}

func (p *PGStore) Get(ctx context.Context, userID, itemID int64) (ItemState, bool, error) {
	var st ItemState
	var lp *time.Time
	err := p.pool.QueryRow(ctx, `
		SELECT user_id, item_id, watched, position_ms, play_count, favorite, last_played_at
		FROM user_item_state
		WHERE user_id = $1 AND item_id = $2`,
		userID, itemID,
	).Scan(&st.UserID, &st.ItemID, &st.Watched, &st.PositionMS, &st.PlayCount, &st.Favorite, &lp)
	if err != nil {
		return ItemState{}, false, nil
	}
	if lp != nil {
		st.LastPlayedUnix = lp.Unix()
	}
	return st, true, nil
}

// MemoryStore is an in-memory Store for unit tests.
type MemoryStore struct {
	mu      sync.RWMutex
	batches int
	data    map[userItemKey]ItemState
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{data: make(map[userItemKey]ItemState)}
}

func (m *MemoryStore) UpsertBatch(_ context.Context, states []ItemState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	for _, st := range states {
		m.data[userItemKey{userID: st.UserID, itemID: st.ItemID}] = st
	}
	return nil
}

func (m *MemoryStore) Get(_ context.Context, userID, itemID int64) (ItemState, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st, ok := m.data[userItemKey{userID: userID, itemID: itemID}]
	return st, ok, nil
}

func (m *MemoryStore) BatchCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.batches
}
