package playstate

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	defaultLiveBroadcastInterval = 15 * time.Second
	livePublishQueueSize         = 256
	maxTrackedCritical           = 65536
)

// shutdownFlushTimeout bounds the final heartbeat flush during Service.Stop so
// an unreachable database cannot hang graceful node shutdown indefinitely.
var shutdownFlushTimeout = 5 * time.Second

var (
	_ Store            = (*PGStore)(nil)
	_ ProgressStore    = (*PGStore)(nil)
	_ FieldUpdateStore = (*PGStore)(nil)
	_ Store            = (*MemoryStore)(nil)
	_ ProgressStore    = (*MemoryStore)(nil)
	_ FieldUpdateStore = (*MemoryStore)(nil)
)

// ItemState is the protocol-neutral persisted playstate for one (user, item).
type ItemState struct {
	UserID          int64
	ItemID          int64
	Watched         bool
	PositionMS      int64
	PlayCount       int32
	Favorite        bool
	LastPlayedUnix  int64 // Unix timestamp in milliseconds
	PartialProgress bool  `json:"-"`
}

// ProgressDelta represents an incremental playback position update emitted by
// heartbeats without modifying watched, favorite, or play_count state.
type ProgressDelta struct {
	UserID         int64
	ItemID         int64
	PositionMS     int64
	LastPlayedUnix int64 // Unix timestamp in milliseconds
}

// PlaybackEvent represents an append-only playback or watch-state event
// recorded in playback_events.
type PlaybackEvent struct {
	UserID       int64
	ItemID       int64
	AssetID      int64
	SessionID    int64
	EventKind    string // "start" | "stop" | "watched" | "unwatched"
	PositionMS   int64
	DurationMS   int64
	ClientName   string
	DeviceID     string
	DeliveryTier string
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

// DeltaHook is invoked synchronously on write-through full/critical updates so
// the local CQRS catalog index reflects Read-Your-Writes immediately.
type DeltaHook func(state ItemState)

// ProgressDeltaHook is invoked synchronously on incremental heartbeat progress
// updates without touching watched/favorite/play_count fields.
type ProgressDeltaHook func(delta ProgressDelta)

// Store persists user playstate in batches or synchronously on critical transitions.
type Store interface {
	UpsertBatch(ctx context.Context, states []ItemState) error
	Get(ctx context.Context, userID, itemID int64) (ItemState, bool, error)
}

// ProgressStore is an optional extension of Store supporting incremental progress
// batch upserts that never read or overwrite watched, favorite, or play_count.
type ProgressStore interface {
	UpsertProgressBatch(ctx context.Context, deltas []ProgressDelta) error
}

// FieldUpdateStore is an optional extension of Store supporting decoupled
// column-level updates so favorite and explicit watched transitions are never
// suppressed by a concurrent playback heartbeat's newer last_played_at.
type FieldUpdateStore interface {
	SetFavoriteState(ctx context.Context, userID, itemID int64, favorite bool, updatedAt time.Time) (ItemState, error)
	SetWatchedState(ctx context.Context, userID, itemID int64, watched bool, updatedAt time.Time) (ItemState, error)
	RecordStoppedState(ctx context.Context, userID, itemID, positionMS, durationMS int64, updatedAt time.Time) (ItemState, error)
}

// Config controls coalesced heartbeat flush cadence, active stream TTL, and
// cross-node live-session broadcast throttling.
type Config struct {
	NodeID                string
	FlushInterval         time.Duration
	ActiveTTL             time.Duration
	LiveBroadcastInterval time.Duration
}

type liveBroadcastState struct {
	at     time.Time
	paused bool
	itemID int64
}

type liveSessionMessage struct {
	Remove bool         `json:"remove,omitempty"`
	Stream ActiveStream `json:"stream"`
}

// Service implements RFC v1.2 Write-Through Read-Your-Writes playstate:
//   - Regular TimeUpdate heartbeats update local state synchronously with zero DB
//     reads and coalesce per (user_id, item_id) into 5-10s batched UNNEST flushes.
//   - Critical transitions (Stopped, MarkPlayed, MarkFavorite) commit immediately
//     to PostgreSQL, update local memory synchronously, and broadcast over Bus.
//   - Read-only active playback observations stay purely in memory + throttled Bus.
type Service struct {
	store    Store
	eventBus bus.Bus
	cfg      Config

	hookMu        sync.RWMutex
	hooks         []DeltaHook
	progressHooks []ProgressDeltaHook

	pendingMu          sync.Mutex
	pendingProgress    map[userItemKey]ProgressDelta
	lastCritical       map[userItemKey]int64 // highest critical LastPlayedUnix (ms) committed or observed per (user, item)
	maxCriticalEntries int                   // defaults to maxTrackedCritical; overridable in tests

	activeMu      sync.RWMutex
	active        map[int64]ActiveStream // keyed by session_id
	lastBroadcast map[int64]liveBroadcastState

	livePubCh chan liveSessionMessage
	running   atomic.Bool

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
	if cfg.LiveBroadcastInterval <= 0 {
		cfg.LiveBroadcastInterval = defaultLiveBroadcastInterval
	}
	return &Service{
		store:           store,
		eventBus:        eventBus,
		cfg:             cfg,
		pendingProgress: make(map[userItemKey]ProgressDelta),
		lastCritical:    make(map[userItemKey]int64),
		active:          make(map[int64]ActiveStream),
		lastBroadcast:   make(map[int64]liveBroadcastState),
		livePubCh:       make(chan liveSessionMessage, livePublishQueueSize),
	}
}

// OnDelta registers a synchronous write-through listener for full/critical transitions
// (e.g. core/catalog CQRS index).
func (s *Service) OnDelta(hook DeltaHook) {
	s.hookMu.Lock()
	s.hooks = append(s.hooks, hook)
	s.hookMu.Unlock()
}

// OnProgressDelta registers a synchronous write-through listener for incremental
// heartbeat progress updates.
func (s *Service) OnProgressDelta(hook ProgressDeltaHook) {
	s.hookMu.Lock()
	s.progressHooks = append(s.progressHooks, hook)
	s.hookMu.Unlock()
}

// Start launches background batch flushing and cross-node bus listeners.
func (s *Service) Start(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.running.Store(true)

	var unsubPS, unsubLive func()
	if s.eventBus != nil {
		unsubPS = s.eventBus.Subscribe(bus.TopicPlaystate, func(_ context.Context, ev bus.Event) {
			if ev.NodeID == s.cfg.NodeID {
				return
			}
			var st ItemState
			if err := json.Unmarshal(ev.Payload, &st); err == nil && st.UserID > 0 && st.ItemID > 0 {
				if !s.recordPeerCritical(st) {
					return
				}
				s.emitLocalHooks(st)
			}
		})
		unsubLive = s.eventBus.Subscribe(bus.TopicLiveSession, func(_ context.Context, ev bus.Event) {
			var msg liveSessionMessage
			if err := json.Unmarshal(ev.Payload, &msg); err != nil || msg.Stream.SessionID <= 0 {
				return
			}
			if msg.Stream.NodeID == s.cfg.NodeID {
				return
			}
			s.activeMu.Lock()
			if msg.Remove {
				delete(s.active, msg.Stream.SessionID)
			} else if cur, ok := s.active[msg.Stream.SessionID]; !ok || msg.Stream.UpdatedAt >= cur.UpdatedAt {
				s.active[msg.Stream.SessionID] = msg.Stream
			}
			s.activeMu.Unlock()
		})

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for {
				select {
				case <-runCtx.Done():
					return
				case msg := <-s.livePubCh:
					pubCtx, pubCancel := context.WithTimeout(runCtx, 2*time.Second)
					_ = s.eventBus.Publish(pubCtx, bus.TopicLiveSession, msg)
					pubCancel()
				}
			}
		}()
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
				flushCtx, flushCancel := context.WithTimeout(context.Background(), shutdownFlushTimeout)
				_ = s.Flush(flushCtx)
				flushCancel()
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
	s.running.Store(false)
	if r := s.cancel; r != nil {
		r()
	}
	s.wg.Wait()
}

// ReportHeartbeat processes a regular playback progress heartbeat:
// lock-free-friendly synchronous write-through into memory (zero DB reads) +
// coalesced async DB batch flush + throttled cross-node live-session broadcast.
func (s *Service) ReportHeartbeat(ctx context.Context, stream ActiveStream, now time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stream.NodeID = s.cfg.NodeID
	stream.UpdatedAt = now.Unix()

	var shouldBroadcast bool
	s.activeMu.Lock()
	s.active[stream.SessionID] = stream
	if s.eventBus != nil && stream.SessionID > 0 {
		prev, ok := s.lastBroadcast[stream.SessionID]
		if !ok || prev.paused != stream.Paused || prev.itemID != stream.ItemID || now.Sub(prev.at) >= s.cfg.LiveBroadcastInterval {
			s.lastBroadcast[stream.SessionID] = liveBroadcastState{
				at:     now,
				paused: stream.Paused,
				itemID: stream.ItemID,
			}
			shouldBroadcast = true
		}
	}
	s.activeMu.Unlock()

	if shouldBroadcast {
		s.publishLiveSession(ctx, liveSessionMessage{Stream: stream})
	}

	if stream.UserID > 0 && stream.ItemID > 0 {
		delta := ProgressDelta{
			UserID:         stream.UserID,
			ItemID:         stream.ItemID,
			PositionMS:     max(stream.PositionMS, 0),
			LastPlayedUnix: now.UnixMilli(),
		}
		key := userItemKey{userID: delta.UserID, itemID: delta.ItemID}
		accepted := false
		s.pendingMu.Lock()
		if critTS, hasCrit := s.lastCritical[key]; !hasCrit || delta.LastPlayedUnix > critTS {
			if cur, exists := s.pendingProgress[key]; !exists || delta.LastPlayedUnix >= cur.LastPlayedUnix {
				s.pendingProgress[key] = delta
				accepted = true
			}
		}
		s.pendingMu.Unlock()

		if accepted {
			s.emitProgressHooks(delta)
		}
	}
}

// ReportStopped commits playback completion/stop synchronously to PostgreSQL,
// updates in-memory state immediately, removes the active stream, and broadcasts
// the delta to peer nodes.
func (s *Service) ReportStopped(ctx context.Context, sessionID, userID, itemID, positionMS, durationMS int64, now time.Time) (ItemState, error) {
	explicitNow := !now.IsZero()
	s.activeMu.Lock()
	delete(s.active, sessionID)
	delete(s.lastBroadcast, sessionID)
	s.activeMu.Unlock()
	if s.eventBus != nil && sessionID > 0 {
		s.publishLiveSession(ctx, liveSessionMessage{
			Remove: true,
			Stream: ActiveStream{SessionID: sessionID, NodeID: s.cfg.NodeID},
		})
	}

	if fs, ok := s.store.(FieldUpdateStore); ok {
		st, err := fs.RecordStoppedState(ctx, userID, itemID, max(positionMS, 0), durationMS, now)
		if err != nil {
			return ItemState{}, err
		}
		critTS := st.LastPlayedUnix
		if explicitNow {
			critTS = max(critTS, now.UnixMilli())
		} else if critTS == 0 {
			critTS = time.Now().UTC().UnixMilli()
		}
		key := userItemKey{userID: userID, itemID: itemID}
		s.pendingMu.Lock()
		s.recordCriticalLocked(key, critTS)
		if cur, hasPending := s.pendingProgress[key]; hasPending {
			if cur.LastPlayedUnix <= critTS {
				delete(s.pendingProgress, key)
			} else if cur.LastPlayedUnix > st.LastPlayedUnix {
				st.PositionMS = cur.PositionMS
				st.LastPlayedUnix = cur.LastPlayedUnix
			}
		}
		s.pendingMu.Unlock()

		s.emitLocalHooks(st)
		if s.eventBus != nil {
			_ = s.eventBus.Publish(ctx, bus.TopicPlaystate, st)
		}
		return st, nil
	}

	if !explicitNow {
		now = time.Now().UTC()
	}
	st, err := s.loadCurrent(ctx, userID, itemID)
	if err != nil {
		return ItemState{}, err
	}
	if nowMS := now.UnixMilli(); nowMS > st.LastPlayedUnix {
		st.LastPlayedUnix = nowMS
	}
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
	explicitNow := !now.IsZero()
	if fs, ok := s.store.(FieldUpdateStore); ok {
		st, err := fs.SetWatchedState(ctx, userID, itemID, watched, now)
		if err != nil {
			return ItemState{}, err
		}
		key := userItemKey{userID: userID, itemID: itemID}
		s.pendingMu.Lock()
		if watched {
			critTS := st.LastPlayedUnix
			if explicitNow {
				critTS = max(critTS, now.UnixMilli())
			} else if critTS == 0 {
				critTS = time.Now().UTC().UnixMilli()
			}
			s.recordCriticalLocked(key, critTS)
			if cur, hasPending := s.pendingProgress[key]; hasPending {
				if cur.LastPlayedUnix <= critTS {
					delete(s.pendingProgress, key)
				} else if cur.LastPlayedUnix > st.LastPlayedUnix {
					st.PositionMS = cur.PositionMS
					st.LastPlayedUnix = cur.LastPlayedUnix
				}
			}
		} else if cur, hasPending := s.pendingProgress[key]; hasPending && (st.LastPlayedUnix == 0 || cur.LastPlayedUnix > st.LastPlayedUnix) {
			st.PositionMS = cur.PositionMS
			st.LastPlayedUnix = cur.LastPlayedUnix
		}
		s.pendingMu.Unlock()

		s.emitLocalHooks(st)
		if s.eventBus != nil {
			_ = s.eventBus.Publish(ctx, bus.TopicPlaystate, st)
		}
		return st, nil
	}

	if !explicitNow {
		now = time.Now().UTC()
	}
	st, err := s.loadCurrent(ctx, userID, itemID)
	if err != nil {
		return ItemState{}, err
	}
	st.Watched = watched
	if watched {
		st.PositionMS = 0
		if st.PlayCount == 0 {
			st.PlayCount = 1
		}
		if nowMS := now.UnixMilli(); nowMS > st.LastPlayedUnix {
			st.LastPlayedUnix = nowMS
		}
	}
	return s.commitCritical(ctx, st)
}

// SetFavorite toggles favorite state immediately with synchronous write-through.
func (s *Service) SetFavorite(ctx context.Context, userID, itemID int64, favorite bool) (ItemState, error) {
	if fs, ok := s.store.(FieldUpdateStore); ok {
		st, err := fs.SetFavoriteState(ctx, userID, itemID, favorite, time.Time{})
		if err != nil {
			return ItemState{}, err
		}
		key := userItemKey{userID: userID, itemID: itemID}
		s.pendingMu.Lock()
		if cur, hasPending := s.pendingProgress[key]; hasPending && (st.LastPlayedUnix == 0 || cur.LastPlayedUnix > st.LastPlayedUnix) {
			st.PositionMS = cur.PositionMS
			st.LastPlayedUnix = cur.LastPlayedUnix
		}
		s.pendingMu.Unlock()

		s.emitLocalHooks(st)
		if s.eventBus != nil {
			_ = s.eventBus.Publish(ctx, bus.TopicPlaystate, st)
		}
		return st, nil
	}

	st, err := s.loadCurrent(ctx, userID, itemID)
	if err != nil {
		return ItemState{}, err
	}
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

// ClearActiveStream removes sessionID from the in-memory active stream table
// and broadcasts removal to peer nodes without altering persisted playstate.
// Returns true if an active stream entry existed for sessionID.
func (s *Service) ClearActiveStream(ctx context.Context, sessionID int64) bool {
	if sessionID <= 0 {
		return false
	}
	s.activeMu.Lock()
	_, existed := s.active[sessionID]
	delete(s.active, sessionID)
	delete(s.lastBroadcast, sessionID)
	s.activeMu.Unlock()
	if s.eventBus != nil {
		s.publishLiveSession(ctx, liveSessionMessage{
			Remove: true,
			Stream: ActiveStream{SessionID: sessionID, NodeID: s.cfg.NodeID},
		})
	}
	return existed
}

// Flush writes all coalesced heartbeats in one batched UpsertProgressBatch call
// (falling back to read-merge + UpsertBatch only for custom stores without ProgressStore).
func (s *Service) Flush(ctx context.Context) error {
	s.pendingMu.Lock()
	if len(s.pendingProgress) == 0 {
		s.pendingMu.Unlock()
		return nil
	}
	deltas := make([]ProgressDelta, 0, len(s.pendingProgress))
	for k, v := range s.pendingProgress {
		deltas = append(deltas, v)
		delete(s.pendingProgress, k)
	}
	s.pendingMu.Unlock()

	var err error
	if ps, ok := s.store.(ProgressStore); ok {
		err = ps.UpsertProgressBatch(ctx, deltas)
	} else {
		states := make([]ItemState, 0, len(deltas))
		for _, d := range deltas {
			cur, ok, gErr := s.store.Get(ctx, d.UserID, d.ItemID)
			if gErr != nil {
				err = gErr
				break
			}
			var st ItemState
			if ok {
				st = cur
			} else {
				st = ItemState{UserID: d.UserID, ItemID: d.ItemID}
			}
			if st.LastPlayedUnix == 0 || d.LastPlayedUnix > st.LastPlayedUnix {
				st.PositionMS = d.PositionMS
				st.LastPlayedUnix = d.LastPlayedUnix
			}
			states = append(states, st)
		}
		if err == nil {
			err = s.store.UpsertBatch(ctx, states)
		}
	}
	if err != nil {
		// Re-queue on transient failure without losing newer updates or reviving superseded progress.
		s.pendingMu.Lock()
		for _, d := range deltas {
			k := userItemKey{userID: d.UserID, itemID: d.ItemID}
			if critTS, hasCrit := s.lastCritical[k]; hasCrit && d.LastPlayedUnix <= critTS {
				continue
			}
			if cur, newer := s.pendingProgress[k]; !newer || d.LastPlayedUnix > cur.LastPlayedUnix {
				s.pendingProgress[k] = d
			}
		}
		s.pendingMu.Unlock()
		return err
	}
	return nil
}

func (s *Service) loadCurrent(ctx context.Context, userID, itemID int64) (ItemState, error) {
	key := userItemKey{userID: userID, itemID: itemID}
	s.pendingMu.Lock()
	delta, hasDelta := s.pendingProgress[key]
	s.pendingMu.Unlock()

	st, ok, err := s.store.Get(ctx, userID, itemID)
	if err != nil {
		return ItemState{}, err
	}
	if !ok {
		st = ItemState{UserID: userID, ItemID: itemID}
	}
	if hasDelta && (st.LastPlayedUnix == 0 || delta.LastPlayedUnix > st.LastPlayedUnix) {
		st.PositionMS = delta.PositionMS
		st.LastPlayedUnix = delta.LastPlayedUnix
	}
	return st, nil
}

func (s *Service) commitCritical(ctx context.Context, st ItemState) (ItemState, error) {
	if err := s.store.UpsertBatch(ctx, []ItemState{st}); err != nil {
		return ItemState{}, err
	}

	key := userItemKey{userID: st.UserID, itemID: st.ItemID}
	s.pendingMu.Lock()
	s.recordCriticalLocked(key, st.LastPlayedUnix)
	if cur, ok := s.pendingProgress[key]; ok && (st.LastPlayedUnix == 0 || cur.LastPlayedUnix <= st.LastPlayedUnix) {
		delete(s.pendingProgress, key)
	}
	s.pendingMu.Unlock()

	s.emitLocalHooks(st)
	if s.eventBus != nil {
		_ = s.eventBus.Publish(ctx, bus.TopicPlaystate, st)
	}
	return st, nil
}

// recordCriticalLocked inserts or advances key's critical timestamp while
// bounding map growth by pruning the oldest 25% of entries instead of a
// wholesale clear that would open a regression window for recent stops.
// Caller must hold s.pendingMu.
func (s *Service) recordCriticalLocked(key userItemKey, ts int64) {
	if ts <= 0 {
		return
	}
	if cur, ok := s.lastCritical[key]; ok {
		if ts > cur {
			s.lastCritical[key] = ts
		}
		return
	}
	limit := s.maxCriticalEntries
	if limit <= 0 {
		limit = maxTrackedCritical
	}
	if len(s.lastCritical) >= limit {
		s.pruneOldestCriticalLocked(limit)
	}
	s.lastCritical[key] = ts
}

func (s *Service) pruneOldestCriticalLocked(limit int) {
	n := len(s.lastCritical)
	if n == 0 {
		return
	}
	evictCount := max(limit/4, 1)
	keep := limit - evictCount
	if keep < 0 {
		keep = 0
	}
	if n <= keep {
		return
	}
	vals := make([]int64, 0, n)
	for _, v := range s.lastCritical {
		vals = append(vals, v)
	}
	slices.Sort(vals)
	cutoff := vals[n-keep-1]

	for k, v := range s.lastCritical {
		if v < cutoff {
			delete(s.lastCritical, k)
		}
	}
	if len(s.lastCritical) > keep {
		for k, v := range s.lastCritical {
			if v == cutoff {
				delete(s.lastCritical, k)
				if len(s.lastCritical) <= keep {
					break
				}
			}
		}
	}
}

// recordPeerCritical rejects stale cross-node critical deltas (older than an
// already-applied critical update for the same user/item) and clears superseded
// local pending progress before emitting hooks.
func (s *Service) recordPeerCritical(st ItemState) bool {
	key := userItemKey{userID: st.UserID, itemID: st.ItemID}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	if critTS, ok := s.lastCritical[key]; ok && st.LastPlayedUnix > 0 && st.LastPlayedUnix < critTS {
		return false
	}
	s.recordCriticalLocked(key, st.LastPlayedUnix)
	if cur, ok := s.pendingProgress[key]; ok && st.LastPlayedUnix > 0 && cur.LastPlayedUnix <= st.LastPlayedUnix {
		delete(s.pendingProgress, key)
	}
	return true
}

func (s *Service) emitLocalHooks(st ItemState) {
	s.hookMu.RLock()
	hooks := append([]DeltaHook(nil), s.hooks...)
	s.hookMu.RUnlock()
	for _, h := range hooks {
		h(st)
	}
}

func (s *Service) emitProgressHooks(delta ProgressDelta) {
	s.hookMu.RLock()
	pHooks := append([]ProgressDeltaHook(nil), s.progressHooks...)
	var dHooks []DeltaHook
	if len(pHooks) == 0 && len(s.hooks) > 0 {
		dHooks = append([]DeltaHook(nil), s.hooks...)
	}
	s.hookMu.RUnlock()

	if len(pHooks) > 0 {
		for _, h := range pHooks {
			h(delta)
		}
		return
	}
	if len(dHooks) > 0 {
		st := ItemState{
			UserID:          delta.UserID,
			ItemID:          delta.ItemID,
			PositionMS:      delta.PositionMS,
			LastPlayedUnix:  delta.LastPlayedUnix,
			PartialProgress: true,
		}
		for _, h := range dHooks {
			h(st)
		}
	}
}

func (s *Service) publishLiveSession(ctx context.Context, msg liveSessionMessage) {
	if s.eventBus == nil {
		return
	}
	if s.running.Load() {
		select {
		case s.livePubCh <- msg:
			return
		default:
			if !msg.Remove {
				return
			}
		}
	}
	_ = s.eventBus.Publish(ctx, bus.TopicLiveSession, msg)
}

func (s *Service) pruneActive(now time.Time) {
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	s.activeMu.Lock()
	for id, st := range s.active {
		if st.UpdatedAt < cutoff {
			delete(s.active, id)
			delete(s.lastBroadcast, id)
		}
	}
	s.activeMu.Unlock()
}

const (
	pgUpsertBatchSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, watched, position_ms, play_count, favorite,
			last_played_at, position_updated_at, watched_updated_at, favorite_updated_at, updated_at
		)
		SELECT u.user_id, u.item_id, u.watched, u.pos, u.play_count, u.favorite, u.lp, u.lp, u.lp, u.lp, now()
		FROM unnest($1::bigint[], $2::bigint[], $3::boolean[], $4::bigint[], $5::integer[], $6::boolean[], $7::timestamptz[])
		     AS u(user_id, item_id, watched, pos, play_count, favorite, lp)
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			watched = CASE
				WHEN COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at) IS NULL
				  OR EXCLUDED.watched_updated_at IS NULL
				  OR COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at) <= EXCLUDED.watched_updated_at
				THEN EXCLUDED.watched
				ELSE user_item_state.watched
			END,
			play_count = CASE
				WHEN COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at) IS NULL
				  OR EXCLUDED.watched_updated_at IS NULL
				  OR COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at) <= EXCLUDED.watched_updated_at
				THEN EXCLUDED.play_count
				ELSE user_item_state.play_count
			END,
			watched_updated_at = CASE
				WHEN EXCLUDED.watched_updated_at IS NULL THEN user_item_state.watched_updated_at
				ELSE GREATEST(COALESCE(user_item_state.watched_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at)
			END,
			position_ms = CASE
				WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR EXCLUDED.position_updated_at IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN EXCLUDED.position_ms
				ELSE user_item_state.position_ms
			END,
			last_played_at = CASE
				WHEN EXCLUDED.last_played_at IS NULL THEN user_item_state.last_played_at
				ELSE GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at)
			END,
			position_updated_at = CASE
				WHEN EXCLUDED.position_updated_at IS NULL THEN user_item_state.position_updated_at
				ELSE GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at)
			END,
			favorite = CASE
				WHEN COALESCE(user_item_state.favorite_updated_at, user_item_state.last_played_at) IS NULL
				  OR EXCLUDED.favorite_updated_at IS NULL
				  OR COALESCE(user_item_state.favorite_updated_at, user_item_state.last_played_at) <= EXCLUDED.favorite_updated_at
				THEN EXCLUDED.favorite
				ELSE user_item_state.favorite
			END,
			favorite_updated_at = CASE
				WHEN EXCLUDED.favorite_updated_at IS NULL THEN user_item_state.favorite_updated_at
				ELSE GREATEST(COALESCE(user_item_state.favorite_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.favorite_updated_at)
			END,
			updated_at = now()`

	pgUpsertProgressBatchSQL = `
		INSERT INTO user_item_state (user_id, item_id, position_ms, last_played_at, position_updated_at, updated_at)
		SELECT u.user_id, u.item_id, u.pos, u.lp, u.lp, now()
		FROM unnest($1::bigint[], $2::bigint[], $3::bigint[], $4::timestamptz[])
		     AS u(user_id, item_id, pos, lp)
		JOIN catalog_items ci ON ci.id = u.item_id
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			position_ms = EXCLUDED.position_ms,
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		WHERE COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
		   OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) < EXCLUDED.position_updated_at`

	pgSetFavoriteStateSQL = `
		INSERT INTO user_item_state (user_id, item_id, favorite, favorite_updated_at, updated_at)
		VALUES ($1, $2, $3, COALESCE($4::timestamptz, now()), now())
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			favorite = CASE
				WHEN user_item_state.favorite_updated_at IS NULL
				  OR user_item_state.favorite_updated_at <= EXCLUDED.favorite_updated_at
				THEN EXCLUDED.favorite
				ELSE user_item_state.favorite
			END,
			favorite_updated_at = GREATEST(COALESCE(user_item_state.favorite_updated_at, '-infinity'::timestamptz), EXCLUDED.favorite_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

	pgSetWatchedTrueSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, watched, position_ms, play_count,
			last_played_at, position_updated_at, watched_updated_at, updated_at
		)
		VALUES ($1, $2, TRUE, 0, 1, COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), now())
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			watched = CASE
				WHEN user_item_state.watched_updated_at IS NULL
				  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
				THEN TRUE
				ELSE user_item_state.watched
			END,
			play_count = CASE
				WHEN user_item_state.watched_updated_at IS NULL
				  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
				THEN GREATEST(user_item_state.play_count, 1)
				ELSE user_item_state.play_count
			END,
			watched_updated_at = GREATEST(COALESCE(user_item_state.watched_updated_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at),
			position_ms = CASE
				WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN 0
				ELSE user_item_state.position_ms
			END,
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

	pgSetWatchedFalseSQL = `
		INSERT INTO user_item_state (user_id, item_id, watched, watched_updated_at, updated_at)
		VALUES ($1, $2, FALSE, COALESCE($3::timestamptz, now()), now())
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			watched = CASE
				WHEN user_item_state.watched_updated_at IS NULL
				  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
				THEN FALSE
				ELSE user_item_state.watched
			END,
			watched_updated_at = GREATEST(COALESCE(user_item_state.watched_updated_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

	pgRecordStoppedCompletedSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, watched, position_ms, play_count,
			last_played_at, position_updated_at, watched_updated_at, updated_at
		)
		VALUES ($1, $2, TRUE, 0, 1, COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), COALESCE($3::timestamptz, now()), now())
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			watched = CASE
				WHEN user_item_state.watched_updated_at IS NULL
				  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
				THEN TRUE
				ELSE user_item_state.watched
			END,
			play_count = CASE
				WHEN user_item_state.watched_updated_at IS NULL
				  OR user_item_state.watched_updated_at <= EXCLUDED.watched_updated_at
				THEN user_item_state.play_count + 1
				ELSE user_item_state.play_count
			END,
			watched_updated_at = GREATEST(COALESCE(user_item_state.watched_updated_at, '-infinity'::timestamptz), EXCLUDED.watched_updated_at),
			position_ms = CASE
				WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN 0
				ELSE user_item_state.position_ms
			END,
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

	pgRecordStoppedProgressSQL = `
		INSERT INTO user_item_state (
			user_id, item_id, position_ms, last_played_at, position_updated_at, updated_at
		)
		VALUES ($1, $2, $3, COALESCE($4::timestamptz, now()), COALESCE($4::timestamptz, now()), now())
		ON CONFLICT (user_id, item_id) DO UPDATE SET
			position_ms = CASE
				WHEN COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) IS NULL
				  OR COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at) <= EXCLUDED.position_updated_at
				THEN EXCLUDED.position_ms
				ELSE user_item_state.position_ms
			END,
			last_played_at = GREATEST(COALESCE(user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.last_played_at),
			position_updated_at = GREATEST(COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz), EXCLUDED.position_updated_at),
			updated_at = now()
		RETURNING user_id, item_id, watched, position_ms, play_count, favorite, last_played_at`

	// pgLockContainerRollupsSQL serializes concurrent READ COMMITTED rollup
	// transactions for the same (user_id, container_id) in strict ascending
	// container_id order before running pgRefreshContainerRollupsSQL so each
	// waiter acquires a fresh statement snapshot after the prior tx commits.
	pgLockContainerRollupsSQL = `
		WITH ordered AS MATERIALIZED (
			SELECT DISTINCT container_id
			FROM (
				SELECT co.parent_id AS container_id
				FROM catalog_orderings co
				WHERE co.item_id = ANY($2::bigint[])
				  AND co.parent_id IS NOT NULL
				UNION
				SELECT co.series_id AS container_id
				FROM catalog_orderings co
				WHERE co.item_id = ANY($2::bigint[])
				  AND co.series_id IS NOT NULL
			) raw_c
			ORDER BY container_id ASC
		)
		SELECT pg_advisory_xact_lock(
			hashtextextended('goby_ucs:' || $1::bigint::text || ':' || container_id::text, 0)
		)
		FROM ordered`

	pgRefreshContainerRollupsSQL = `
		WITH affected_containers AS (
			SELECT DISTINCT
				ancestors.container_id,
				ci.kind AS container_kind,
				ancestors.scheme
			FROM (
				SELECT co.parent_id AS container_id, co.scheme
				FROM catalog_orderings co
				WHERE co.item_id = ANY($2::bigint[])
				  AND co.parent_id IS NOT NULL
				UNION
				SELECT co.series_id AS container_id, co.scheme
				FROM catalog_orderings co
				WHERE co.item_id = ANY($2::bigint[])
				  AND co.series_id IS NOT NULL
			) ancestors
			JOIN catalog_items ci
			  ON ci.id = ancestors.container_id
			 AND ci.deleted_at IS NULL
		),
		container_children AS (
			SELECT
				ac.container_id,
				ac.scheme,
				child_co.item_id,
				child_co.group_num,
				child_co.item_num,
				COALESCE(uis.watched, FALSE) AS watched,
				uis.last_played_at
			FROM affected_containers ac
			CROSS JOIN LATERAL (
				SELECT child_co.item_id, child_co.group_num, child_co.item_num
				FROM catalog_orderings child_co
				WHERE child_co.scheme = ac.scheme
				  AND child_co.parent_id = ac.container_id
				UNION ALL
				SELECT child_co.item_id, child_co.group_num, child_co.item_num
				FROM catalog_orderings child_co
				WHERE child_co.scheme = ac.scheme
				  AND child_co.series_id = ac.container_id
				  AND (child_co.parent_id IS NULL OR child_co.parent_id <> ac.container_id)
			) child_co
			JOIN catalog_items child_ci
			  ON child_ci.id = child_co.item_id
			 AND child_ci.deleted_at IS NULL
			 AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
			JOIN user_item_state uis
			  ON uis.user_id = $1::bigint
			 AND uis.item_id = child_co.item_id
			WHERE uis.watched OR uis.last_played_at IS NOT NULL
		),
		agg AS (
			SELECT
				cc.container_id,
				cc.scheme,
				COUNT(*) FILTER (WHERE cc.watched)::integer AS watched_count,
				MAX(cc.last_played_at) AS last_played_at
			FROM container_children cc
			GROUP BY cc.container_id, cc.scheme
		),
		top_watched AS (
			SELECT DISTINCT ON (cc.container_id, cc.scheme)
				cc.container_id,
				cc.scheme,
				cc.item_id AS last_watched_item_id,
				cc.group_num AS last_watched_group_num,
				cc.item_num AS last_watched_item_num,
				cc.last_played_at AS last_watched_at
			FROM container_children cc
			WHERE cc.watched
			ORDER BY
				cc.container_id ASC,
				cc.scheme ASC,
				cc.last_played_at DESC NULLS LAST,
				cc.group_num DESC,
				cc.item_num DESC,
				cc.item_id DESC
		),
		rollup AS (
			SELECT
				$1::bigint AS user_id,
				ac.container_id,
				ac.scheme,
				ac.container_kind,
				COALESCE(a.watched_count, 0)::integer AS watched_count,
				a.last_played_at,
				tw.last_watched_item_id,
				tw.last_watched_group_num,
				tw.last_watched_item_num,
				tw.last_watched_at
			FROM affected_containers ac
			LEFT JOIN agg a
			  ON a.container_id = ac.container_id
			 AND a.scheme = ac.scheme
			LEFT JOIN top_watched tw
			  ON tw.container_id = ac.container_id
			 AND tw.scheme = ac.scheme
		),
		prune_empty AS (
			DELETE FROM user_container_state ucs
			USING rollup r
			WHERE ucs.user_id = r.user_id
			  AND ucs.container_id = r.container_id
			  AND ucs.scheme = r.scheme
			  AND r.watched_count = 0
			  AND r.last_played_at IS NULL
		)
		INSERT INTO user_container_state (
			user_id, container_id, scheme, container_kind,
			watched_count, last_played_at,
			last_watched_item_id, last_watched_group_num, last_watched_item_num, last_watched_at,
			updated_at
		)
		SELECT
			user_id, container_id, scheme, container_kind,
			watched_count, last_played_at,
			last_watched_item_id, last_watched_group_num, last_watched_item_num, last_watched_at,
			now()
		FROM rollup
		WHERE watched_count > 0 OR last_played_at IS NOT NULL
		ORDER BY user_id ASC, container_id ASC, scheme ASC
		ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
			container_kind         = EXCLUDED.container_kind,
			watched_count          = EXCLUDED.watched_count,
			last_played_at         = EXCLUDED.last_played_at,
			last_watched_item_id   = EXCLUDED.last_watched_item_id,
			last_watched_group_num = EXCLUDED.last_watched_group_num,
			last_watched_item_num  = EXCLUDED.last_watched_item_num,
			last_watched_at        = EXCLUDED.last_watched_at,
			updated_at             = now()`

	// pgLockContainerRollupsByIDsSQL acquires the same deterministic
	// per-(user_id, container_id) advisory locks as pgLockContainerRollupsSQL
	// directly from an explicit container_id list (used after cross-container
	// item merges or deletes when source catalog_orderings no longer exist).
	pgLockContainerRollupsByIDsSQL = `
		WITH ordered AS MATERIALIZED (
			SELECT DISTINCT container_id
			FROM unnest($2::bigint[]) AS container_id
			WHERE container_id > 0
			ORDER BY container_id ASC
		)
		SELECT pg_advisory_xact_lock(
			hashtextextended('goby_ucs:' || $1::bigint::text || ':' || container_id::text, 0)
		)
		FROM ordered`

	// pgRefreshContainerRollupsByIDsSQL recomputes and prunes user_container_state
	// for explicit container_ids across all schemes (unioning existing rows in
	// user_container_state with active schemes in catalog_orderings so containers
	// that now have zero remaining children are still pruned cleanly).
	pgRefreshContainerRollupsByIDsSQL = `
		WITH target_ids AS (
			SELECT DISTINCT cid AS container_id
			FROM unnest($2::bigint[]) AS cid
			WHERE cid > 0
		),
		affected_containers AS (
			SELECT DISTINCT
				schemes.container_id,
				ci.kind AS container_kind,
				schemes.scheme
			FROM (
				SELECT ucs.container_id, ucs.scheme
				FROM user_container_state ucs
				JOIN target_ids t ON t.container_id = ucs.container_id
				WHERE ucs.user_id = $1::bigint
				UNION
				SELECT co.parent_id AS container_id, co.scheme
				FROM catalog_orderings co
				JOIN target_ids t ON t.container_id = co.parent_id
				WHERE co.parent_id IS NOT NULL
				UNION
				SELECT co.series_id AS container_id, co.scheme
				FROM catalog_orderings co
				JOIN target_ids t ON t.container_id = co.series_id
				WHERE co.series_id IS NOT NULL
			) schemes
			LEFT JOIN catalog_items ci
			  ON ci.id = schemes.container_id
			 AND ci.deleted_at IS NULL
		),
		container_children AS (
			SELECT
				ac.container_id,
				ac.scheme,
				child_co.item_id,
				child_co.group_num,
				child_co.item_num,
				COALESCE(uis.watched, FALSE) AS watched,
				uis.last_played_at
			FROM affected_containers ac
			CROSS JOIN LATERAL (
				SELECT child_co.item_id, child_co.group_num, child_co.item_num
				FROM catalog_orderings child_co
				WHERE child_co.scheme = ac.scheme
				  AND child_co.parent_id = ac.container_id
				UNION ALL
				SELECT child_co.item_id, child_co.group_num, child_co.item_num
				FROM catalog_orderings child_co
				WHERE child_co.scheme = ac.scheme
				  AND child_co.series_id = ac.container_id
				  AND (child_co.parent_id IS NULL OR child_co.parent_id <> ac.container_id)
			) child_co
			JOIN catalog_items child_ci
			  ON child_ci.id = child_co.item_id
			 AND child_ci.deleted_at IS NULL
			 AND child_ci.kind IN ('movie', 'episode', 'track', 'other')
			JOIN user_item_state uis
			  ON uis.user_id = $1::bigint
			 AND uis.item_id = child_co.item_id
			WHERE ac.container_kind IS NOT NULL
			  AND (uis.watched OR uis.last_played_at IS NOT NULL)
		),
		agg AS (
			SELECT
				cc.container_id,
				cc.scheme,
				COUNT(*) FILTER (WHERE cc.watched)::integer AS watched_count,
				MAX(cc.last_played_at) AS last_played_at
			FROM container_children cc
			GROUP BY cc.container_id, cc.scheme
		),
		top_watched AS (
			SELECT DISTINCT ON (cc.container_id, cc.scheme)
				cc.container_id,
				cc.scheme,
				cc.item_id AS last_watched_item_id,
				cc.group_num AS last_watched_group_num,
				cc.item_num AS last_watched_item_num,
				cc.last_played_at AS last_watched_at
			FROM container_children cc
			WHERE cc.watched
			ORDER BY
				cc.container_id ASC,
				cc.scheme ASC,
				cc.last_played_at DESC NULLS LAST,
				cc.group_num DESC,
				cc.item_num DESC,
				cc.item_id DESC
		),
		rollup AS (
			SELECT
				$1::bigint AS user_id,
				ac.container_id,
				ac.scheme,
				ac.container_kind,
				COALESCE(a.watched_count, 0)::integer AS watched_count,
				a.last_played_at,
				tw.last_watched_item_id,
				tw.last_watched_group_num,
				tw.last_watched_item_num,
				tw.last_watched_at
			FROM affected_containers ac
			LEFT JOIN agg a
			  ON a.container_id = ac.container_id
			 AND a.scheme = ac.scheme
			LEFT JOIN top_watched tw
			  ON tw.container_id = ac.container_id
			 AND tw.scheme = ac.scheme
		),
		prune_empty AS (
			DELETE FROM user_container_state ucs
			USING rollup r
			WHERE ucs.user_id = r.user_id
			  AND ucs.container_id = r.container_id
			  AND ucs.scheme = r.scheme
			  AND (
				  r.container_kind IS NULL
				  OR (r.watched_count = 0 AND r.last_played_at IS NULL)
			  )
		)
		INSERT INTO user_container_state (
			user_id, container_id, scheme, container_kind,
			watched_count, last_played_at,
			last_watched_item_id, last_watched_group_num, last_watched_item_num, last_watched_at,
			updated_at
		)
		SELECT
			user_id, container_id, scheme, container_kind,
			watched_count, last_played_at,
			last_watched_item_id, last_watched_group_num, last_watched_item_num, last_watched_at,
			now()
		FROM rollup
		WHERE container_kind IS NOT NULL
		  AND (watched_count > 0 OR last_played_at IS NOT NULL)
		ORDER BY user_id ASC, container_id ASC, scheme ASC
		ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET
			container_kind         = EXCLUDED.container_kind,
			watched_count          = EXCLUDED.watched_count,
			last_played_at         = EXCLUDED.last_played_at,
			last_watched_item_id   = EXCLUDED.last_watched_item_id,
			last_watched_group_num = EXCLUDED.last_watched_group_num,
			last_watched_item_num  = EXCLUDED.last_watched_item_num,
			last_watched_at        = EXCLUDED.last_watched_at,
			updated_at             = now()`

	pgInsertPlaybackEventSQL = `
		INSERT INTO playback_events (
			user_id, item_id, asset_id, session_id, event_kind,
			position_ms, duration_ms, client_name, device_id, delivery_tier
		)
		VALUES ($1, $2, NULLIF($3::bigint, 0), NULLIF($4::bigint, 0), $5, $6, $7, $8, $9, $10)`
)

// PGStore persists playstate batches using bulk UNNEST into user_item_state.
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPGStore returns a PostgreSQL 17 playstate store.
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool}
}

func scanItemState(row pgx.Row) (ItemState, error) {
	var st ItemState
	var lp *time.Time
	if err := row.Scan(&st.UserID, &st.ItemID, &st.Watched, &st.PositionMS, &st.PlayCount, &st.Favorite, &lp); err != nil {
		return ItemState{}, err
	}
	if lp != nil {
		st.LastPlayedUnix = lp.UTC().UnixMilli()
	}
	return st, nil
}

func nullableUTC(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func (p *PGStore) UpsertBatch(ctx context.Context, states []ItemState) error {
	if len(states) == 0 {
		return nil
	}
	// Sort deterministically by (user_id ASC, item_id ASC) to prevent 40P01 deadlocks.
	ordered := slices.Clone(states)
	slices.SortFunc(ordered, func(a, b ItemState) int {
		if a.UserID != b.UserID {
			if a.UserID < b.UserID {
				return -1
			}
			return 1
		}
		if a.ItemID < b.ItemID {
			return -1
		}
		if a.ItemID > b.ItemID {
			return 1
		}
		return 0
	})

	userIDs := make([]int64, len(ordered))
	itemIDs := make([]int64, len(ordered))
	watched := make([]bool, len(ordered))
	posMS := make([]int64, len(ordered))
	playCounts := make([]int32, len(ordered))
	favorites := make([]bool, len(ordered))
	lastPlayed := make([]*time.Time, len(ordered))
	itemsByUser := make(map[int64][]int64)
	for i, st := range ordered {
		userIDs[i] = st.UserID
		itemIDs[i] = st.ItemID
		watched[i] = st.Watched
		posMS[i] = st.PositionMS
		playCounts[i] = st.PlayCount
		favorites[i] = st.Favorite
		if st.LastPlayedUnix > 0 {
			ts := time.UnixMilli(st.LastPlayedUnix).UTC()
			lastPlayed[i] = &ts
		}
		if st.UserID > 0 && st.ItemID > 0 {
			itemsByUser[st.UserID] = append(itemsByUser[st.UserID], st.ItemID)
		}
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, pgUpsertBatchSQL,
		userIDs, itemIDs, watched, posMS, playCounts, favorites, lastPlayed,
	); err != nil {
		return err
	}

	// Maintain user_container_state in canonical user_id ASC lock order inside the same tx.
	orderedUsers := make([]int64, 0, len(itemsByUser))
	for uid := range itemsByUser {
		orderedUsers = append(orderedUsers, uid)
	}
	slices.Sort(orderedUsers)
	for _, uid := range orderedUsers {
		if err := refreshContainerRollupsExec(ctx, tx, uid, itemsByUser[uid]); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// UpsertProgressBatch persists coalesced playback position heartbeats via bulk UNNEST
// without ever modifying watched, favorite, or play_count columns. Deleted or merged
// UpsertProgressBatch persists coalesced playback position deltas in canonical
// (user_id ASC, item_id ASC) lock order across 500-row UNNEST chunks to prevent
// PostgreSQL 40P01 deadlocks and oversized statements. Unknown item_ids are
// silently skipped via INNER JOIN catalog_items.
func (p *PGStore) UpsertProgressBatch(ctx context.Context, deltas []ProgressDelta) error {
	if len(deltas) == 0 {
		return nil
	}
	ordered := slices.Clone(deltas)
	slices.SortFunc(ordered, func(a, b ProgressDelta) int {
		if a.UserID != b.UserID {
			if a.UserID < b.UserID {
				return -1
			}
			return 1
		}
		if a.ItemID < b.ItemID {
			return -1
		}
		if a.ItemID > b.ItemID {
			return 1
		}
		return 0
	})

	const chunkSize = 500
	for start := 0; start < len(ordered); start += chunkSize {
		end := min(start+chunkSize, len(ordered))
		chunk := ordered[start:end]
		userIDs := make([]int64, len(chunk))
		itemIDs := make([]int64, len(chunk))
		posMS := make([]int64, len(chunk))
		lastPlayed := make([]*time.Time, len(chunk))
		for i, d := range chunk {
			userIDs[i] = d.UserID
			itemIDs[i] = d.ItemID
			posMS[i] = max(d.PositionMS, 0)
			if d.LastPlayedUnix > 0 {
				ts := time.UnixMilli(d.LastPlayedUnix).UTC()
				lastPlayed[i] = &ts
			}
		}
		if _, err := p.pool.Exec(ctx, pgUpsertProgressBatchSQL,
			userIDs, itemIDs, posMS, lastPlayed,
		); err != nil {
			return err
		}
	}
	return nil
}

func (p *PGStore) SetFavoriteState(ctx context.Context, userID, itemID int64, favorite bool, updatedAt time.Time) (ItemState, error) {
	return scanItemState(p.pool.QueryRow(ctx, pgSetFavoriteStateSQL, userID, itemID, favorite, nullableUTC(updatedAt)))
}

type pgExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func refreshContainerRollupsExec(ctx context.Context, exec pgExecer, userID int64, itemIDs []int64) error {
	if userID <= 0 || len(itemIDs) == 0 {
		return nil
	}
	if _, err := exec.Exec(ctx, pgLockContainerRollupsSQL, userID, itemIDs); err != nil {
		return err
	}
	_, err := exec.Exec(ctx, pgRefreshContainerRollupsSQL, userID, itemIDs)
	return err
}

// RefreshUserContainerStateTx recomputes and upserts all ancestor container rollups
// (parent_id and series_id across every ordering scheme) for (userID, itemIDs)
// inside an existing PostgreSQL transaction, acquiring deterministic
// per-(user_id, container_id) advisory transaction locks first.
func RefreshUserContainerStateTx(ctx context.Context, tx pgx.Tx, userID int64, itemIDs []int64) error {
	if tx == nil || userID <= 0 || len(itemIDs) == 0 {
		return nil
	}
	return refreshContainerRollupsExec(ctx, tx, userID, itemIDs)
}

// RefreshUserContainerStateByContainerIDsTx recomputes and prunes user_container_state
// rollups directly for the specified containerIDs across every ordering scheme
// (including containers that now have zero remaining catalog_orderings children)
// inside an existing PostgreSQL transaction, acquiring deterministic sorted
// per-(user_id, container_id) advisory transaction locks first.
func RefreshUserContainerStateByContainerIDsTx(ctx context.Context, tx pgx.Tx, userID int64, containerIDs []int64) error {
	if tx == nil || userID <= 0 || len(containerIDs) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(containerIDs))
	ids := make([]int64, 0, len(containerIDs))
	for _, id := range containerIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	if _, err := tx.Exec(ctx, pgLockContainerRollupsByIDsSQL, userID, ids); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, pgRefreshContainerRollupsByIDsSQL, userID, ids)
	return err
}

// RefreshContainerRollups recomputes and upserts all ancestor container rollups
// (parent_id and series_id across every ordering scheme) for (userID, itemIDs)
// inside a transaction protected by deterministic advisory locks.
func (p *PGStore) RefreshContainerRollups(ctx context.Context, userID int64, itemIDs []int64) error {
	if p == nil || p.pool == nil || userID <= 0 || len(itemIDs) == 0 {
		return nil
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := refreshContainerRollupsExec(ctx, tx, userID, itemIDs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RecordPlaybackEvent appends a playback lifecycle or watch-state event into
// playback_events.
func (p *PGStore) RecordPlaybackEvent(ctx context.Context, ev PlaybackEvent) error {
	if p == nil || p.pool == nil || ev.UserID <= 0 || ev.ItemID <= 0 || ev.EventKind == "" {
		return nil
	}
	_, err := p.pool.Exec(ctx, pgInsertPlaybackEventSQL,
		ev.UserID,
		ev.ItemID,
		ev.AssetID,
		ev.SessionID,
		ev.EventKind,
		max(ev.PositionMS, 0),
		max(ev.DurationMS, 0),
		ev.ClientName,
		ev.DeviceID,
		ev.DeliveryTier,
	)
	return err
}

func (p *PGStore) SetWatchedState(ctx context.Context, userID, itemID int64, watched bool, updatedAt time.Time) (ItemState, error) {
	sqlStmt := pgSetWatchedFalseSQL
	eventKind := "unwatched"
	if watched {
		sqlStmt = pgSetWatchedTrueSQL
		eventKind = "watched"
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return ItemState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	st, err := scanItemState(tx.QueryRow(ctx, sqlStmt, userID, itemID, nullableUTC(updatedAt)))
	if err != nil {
		return ItemState{}, err
	}
	if err := refreshContainerRollupsExec(ctx, tx, userID, []int64{itemID}); err != nil {
		return ItemState{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemState{}, err
	}

	// Best-effort append-only event telemetry; never fail the committed state transition.
	_ = p.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:     userID,
		ItemID:     itemID,
		EventKind:  eventKind,
		PositionMS: st.PositionMS,
	})
	return st, nil
}

func (p *PGStore) RecordStoppedState(ctx context.Context, userID, itemID, positionMS, durationMS int64, updatedAt time.Time) (ItemState, error) {
	pos := max(positionMS, 0)
	completed := durationMS > 0 && pos*100 >= durationMS*90

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return ItemState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tsArg := nullableUTC(updatedAt)
	var st ItemState
	if completed {
		st, err = scanItemState(tx.QueryRow(ctx, pgRecordStoppedCompletedSQL, userID, itemID, tsArg))
	} else {
		st, err = scanItemState(tx.QueryRow(ctx, pgRecordStoppedProgressSQL, userID, itemID, pos, tsArg))
	}
	if err != nil {
		return ItemState{}, err
	}
	if err := refreshContainerRollupsExec(ctx, tx, userID, []int64{itemID}); err != nil {
		return ItemState{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemState{}, err
	}

	// Best-effort append-only event telemetry; never fail the committed stop transition.
	_ = p.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:     userID,
		ItemID:     itemID,
		EventKind:  "stop",
		PositionMS: pos,
		DurationMS: max(durationMS, 0),
	})
	return st, nil
}

func (p *PGStore) Get(ctx context.Context, userID, itemID int64) (ItemState, bool, error) {
	st, err := scanItemState(p.pool.QueryRow(ctx, `
		SELECT user_id, item_id, watched, position_ms, play_count, favorite, last_played_at
		FROM user_item_state
		WHERE user_id = $1 AND item_id = $2`,
		userID, itemID,
	))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ItemState{}, false, nil
		}
		return ItemState{}, false, err
	}
	return st, true, nil
}

type memoryRecord struct {
	state             ItemState
	positionUpdatedMS int64
	watchedUpdatedMS  int64
	favoriteUpdatedMS int64
}

func (r memoryRecord) effectivePositionTS() int64 {
	if r.positionUpdatedMS > 0 {
		return r.positionUpdatedMS
	}
	return r.state.LastPlayedUnix
}

func (r memoryRecord) effectiveWatchedTS() int64 {
	if r.watchedUpdatedMS > 0 {
		return r.watchedUpdatedMS
	}
	return r.state.LastPlayedUnix
}

func (r memoryRecord) effectiveFavoriteTS() int64 {
	if r.favoriteUpdatedMS > 0 {
		return r.favoriteUpdatedMS
	}
	return r.state.LastPlayedUnix
}

// MemoryStore is an in-memory Store + ProgressStore + FieldUpdateStore for unit tests.
type MemoryStore struct {
	mu           sync.RWMutex
	batches      int
	gets         atomic.Int64
	data         map[userItemKey]memoryRecord
	deletedItems map[int64]bool
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		data:         make(map[userItemKey]memoryRecord),
		deletedItems: make(map[int64]bool),
	}
}

// MarkItemDeleted simulates a deleted/merged catalog_items row so unit tests can
// verify UpsertProgressBatch silently skips missing items without failing surviving items.
func (m *MemoryStore) MarkItemDeleted(itemID int64) {
	m.mu.Lock()
	m.deletedItems[itemID] = true
	for k := range m.data {
		if k.itemID == itemID {
			delete(m.data, k)
		}
	}
	m.mu.Unlock()
}

func (m *MemoryStore) UpsertBatch(_ context.Context, states []ItemState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	for _, st := range states {
		key := userItemKey{userID: st.UserID, itemID: st.ItemID}
		cur, ok := m.data[key]
		if !ok {
			m.data[key] = memoryRecord{
				state:             st,
				positionUpdatedMS: st.LastPlayedUnix,
				watchedUpdatedMS:  st.LastPlayedUnix,
				favoriteUpdatedMS: st.LastPlayedUnix,
			}
			continue
		}
		if posTS := cur.effectivePositionTS(); posTS == 0 || st.LastPlayedUnix == 0 || posTS <= st.LastPlayedUnix {
			cur.state.PositionMS = st.PositionMS
			if st.LastPlayedUnix > cur.state.LastPlayedUnix {
				cur.state.LastPlayedUnix = st.LastPlayedUnix
			}
			if st.LastPlayedUnix > cur.positionUpdatedMS {
				cur.positionUpdatedMS = st.LastPlayedUnix
			}
		}
		if watTS := cur.effectiveWatchedTS(); watTS == 0 || st.LastPlayedUnix == 0 || watTS <= st.LastPlayedUnix {
			cur.state.Watched = st.Watched
			cur.state.PlayCount = st.PlayCount
			if st.LastPlayedUnix > cur.watchedUpdatedMS {
				cur.watchedUpdatedMS = st.LastPlayedUnix
			}
		}
		if favTS := cur.effectiveFavoriteTS(); favTS == 0 || st.LastPlayedUnix == 0 || favTS <= st.LastPlayedUnix {
			cur.state.Favorite = st.Favorite
			if st.LastPlayedUnix > cur.favoriteUpdatedMS {
				cur.favoriteUpdatedMS = st.LastPlayedUnix
			}
		}
		m.data[key] = cur
	}
	return nil
}

func (m *MemoryStore) UpsertProgressBatch(_ context.Context, deltas []ProgressDelta) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	for _, d := range deltas {
		if m.deletedItems[d.ItemID] {
			continue
		}
		key := userItemKey{userID: d.UserID, itemID: d.ItemID}
		rec, ok := m.data[key]
		if !ok {
			rec = memoryRecord{state: ItemState{UserID: d.UserID, ItemID: d.ItemID}}
		}
		posTS := rec.effectivePositionTS()
		if posTS == 0 || d.LastPlayedUnix > posTS {
			rec.state.PositionMS = max(d.PositionMS, 0)
			if d.LastPlayedUnix > rec.state.LastPlayedUnix {
				rec.state.LastPlayedUnix = d.LastPlayedUnix
			}
			rec.positionUpdatedMS = max(rec.positionUpdatedMS, d.LastPlayedUnix)
		}
		m.data[key] = rec
	}
	return nil
}

func (m *MemoryStore) SetFavoriteState(_ context.Context, userID, itemID int64, favorite bool, updatedAt time.Time) (ItemState, error) {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	ts := updatedAt.UTC().UnixMilli()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	key := userItemKey{userID: userID, itemID: itemID}
	rec, ok := m.data[key]
	if !ok {
		rec = memoryRecord{
			state:             ItemState{UserID: userID, ItemID: itemID, Favorite: favorite},
			favoriteUpdatedMS: ts,
		}
		m.data[key] = rec
		return rec.state, nil
	}
	if rec.favoriteUpdatedMS == 0 || rec.favoriteUpdatedMS <= ts {
		rec.state.Favorite = favorite
	}
	if ts > rec.favoriteUpdatedMS {
		rec.favoriteUpdatedMS = ts
	}
	m.data[key] = rec
	return rec.state, nil
}

func (m *MemoryStore) SetWatchedState(_ context.Context, userID, itemID int64, watched bool, updatedAt time.Time) (ItemState, error) {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	ts := updatedAt.UTC().UnixMilli()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	key := userItemKey{userID: userID, itemID: itemID}
	rec, ok := m.data[key]
	if !ok {
		st := ItemState{UserID: userID, ItemID: itemID, Watched: watched}
		rec = memoryRecord{state: st, watchedUpdatedMS: ts}
		if watched {
			rec.state.PlayCount = 1
			rec.state.LastPlayedUnix = ts
			rec.positionUpdatedMS = ts
		}
		m.data[key] = rec
		return rec.state, nil
	}
	if rec.watchedUpdatedMS == 0 || rec.watchedUpdatedMS <= ts {
		rec.state.Watched = watched
		if watched && rec.state.PlayCount == 0 {
			rec.state.PlayCount = 1
		}
	}
	if ts > rec.watchedUpdatedMS {
		rec.watchedUpdatedMS = ts
	}
	if watched {
		posTS := rec.effectivePositionTS()
		if posTS == 0 || posTS <= ts {
			rec.state.PositionMS = 0
		}
		if ts > rec.state.LastPlayedUnix {
			rec.state.LastPlayedUnix = ts
		}
		if ts > rec.positionUpdatedMS {
			rec.positionUpdatedMS = ts
		}
	}
	m.data[key] = rec
	return rec.state, nil
}

func (m *MemoryStore) RecordStoppedState(_ context.Context, userID, itemID, positionMS, durationMS int64, updatedAt time.Time) (ItemState, error) {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	ts := updatedAt.UTC().UnixMilli()
	pos := max(positionMS, 0)
	completed := durationMS > 0 && pos*100 >= durationMS*90

	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	key := userItemKey{userID: userID, itemID: itemID}
	rec, ok := m.data[key]
	if !ok {
		st := ItemState{UserID: userID, ItemID: itemID, PositionMS: pos, LastPlayedUnix: ts}
		rec = memoryRecord{state: st, positionUpdatedMS: ts}
		if completed {
			rec.state.Watched = true
			rec.state.PositionMS = 0
			rec.state.PlayCount = 1
			rec.watchedUpdatedMS = ts
		}
		m.data[key] = rec
		return rec.state, nil
	}
	if completed {
		if rec.watchedUpdatedMS == 0 || rec.watchedUpdatedMS <= ts {
			rec.state.Watched = true
			rec.state.PlayCount++
		}
		if ts > rec.watchedUpdatedMS {
			rec.watchedUpdatedMS = ts
		}
		posTS := rec.effectivePositionTS()
		if posTS == 0 || posTS <= ts {
			rec.state.PositionMS = 0
		}
	} else {
		posTS := rec.effectivePositionTS()
		if posTS == 0 || posTS <= ts {
			rec.state.PositionMS = pos
		}
	}
	if ts > rec.state.LastPlayedUnix {
		rec.state.LastPlayedUnix = ts
	}
	if ts > rec.positionUpdatedMS {
		rec.positionUpdatedMS = ts
	}
	m.data[key] = rec
	return rec.state, nil
}

func (m *MemoryStore) Get(_ context.Context, userID, itemID int64) (ItemState, bool, error) {
	m.gets.Add(1)
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.data[userItemKey{userID: userID, itemID: itemID}]
	return rec.state, ok, nil
}

func (m *MemoryStore) BatchCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.batches
}

func (m *MemoryStore) GetCount() int64 {
	return m.gets.Load()
}
