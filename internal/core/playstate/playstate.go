package playstate

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"time"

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
	_ TelemetryBatcher = (*PGStore)(nil)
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
	EventUnixMS     int64 `json:"event_unix_ms,omitempty"`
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

// TelemetryBatcher is an optional extension of Store supporting asynchronous
// micro-batched persistence of append-only playback_events telemetry.
type TelemetryBatcher interface {
	StartTelemetry(ctx context.Context)
	StopTelemetry(ctx context.Context) error
}

type txPublisherSetter interface {
	SetTxPublisher(pub TxEventPublisher)
}

type txPlaystatePublisher interface {
	PublishesPlaystateInTx() bool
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
	lastCritical       map[userItemKey]int64 // highest critical event timestamp (ms) committed or observed per (user, item)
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
	if pub, ok := eventBus.(TxEventPublisher); ok {
		if setter, ok := store.(txPublisherSetter); ok {
			setter.SetTxPublisher(pub)
		}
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

	if tb, ok := s.store.(TelemetryBatcher); ok {
		tb.StartTelemetry(runCtx)
	}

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

// Stop flushes pending heartbeats, drains buffered telemetry, and stops background goroutines.
func (s *Service) Stop() {
	s.running.Store(false)
	if r := s.cancel; r != nil {
		r()
	}
	s.wg.Wait()
	if tb, ok := s.store.(TelemetryBatcher); ok {
		flushCtx, flushCancel := context.WithTimeout(context.Background(), shutdownFlushTimeout)
		_ = tb.StopTelemetry(flushCtx)
		flushCancel()
	}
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

	eventNow := now
	if !explicitNow {
		eventNow = time.Now().UTC()
	}

	if fs, ok := s.store.(FieldUpdateStore); ok {
		st, err := fs.RecordStoppedState(ctx, userID, itemID, max(positionMS, 0), durationMS, now)
		if err != nil {
			return ItemState{}, err
		}
		if st.EventUnixMS <= 0 {
			st.EventUnixMS = eventNow.UnixMilli()
		}
		critTS := max(st.LastPlayedUnix, st.EventUnixMS)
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
		s.publishPlaystate(ctx, st)
		return st, nil
	}

	now = eventNow
	st, err := s.loadCurrent(ctx, userID, itemID)
	if err != nil {
		return ItemState{}, err
	}
	nowMS := now.UnixMilli()
	st.EventUnixMS = nowMS
	if nowMS > st.LastPlayedUnix {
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
	eventNow := now
	if !explicitNow {
		eventNow = time.Now().UTC()
	}
	if fs, ok := s.store.(FieldUpdateStore); ok {
		st, err := fs.SetWatchedState(ctx, userID, itemID, watched, now)
		if err != nil {
			return ItemState{}, err
		}
		if st.EventUnixMS <= 0 {
			st.EventUnixMS = eventNow.UnixMilli()
		}
		key := userItemKey{userID: userID, itemID: itemID}
		s.pendingMu.Lock()
		if watched {
			critTS := max(st.LastPlayedUnix, st.EventUnixMS)
			s.recordCriticalLocked(key, critTS)
			if cur, hasPending := s.pendingProgress[key]; hasPending {
				if cur.LastPlayedUnix <= critTS {
					delete(s.pendingProgress, key)
				} else if cur.LastPlayedUnix > st.LastPlayedUnix {
					st.PositionMS = cur.PositionMS
					st.LastPlayedUnix = cur.LastPlayedUnix
				}
			}
		} else {
			s.recordCriticalLocked(key, st.EventUnixMS)
			if cur, hasPending := s.pendingProgress[key]; hasPending && (st.LastPlayedUnix == 0 || cur.LastPlayedUnix > st.LastPlayedUnix) {
				st.PositionMS = cur.PositionMS
				st.LastPlayedUnix = cur.LastPlayedUnix
			}
		}
		s.pendingMu.Unlock()

		s.emitLocalHooks(st)
		s.publishPlaystate(ctx, st)
		return st, nil
	}

	now = eventNow
	st, err := s.loadCurrent(ctx, userID, itemID)
	if err != nil {
		return ItemState{}, err
	}
	nowMS := now.UnixMilli()
	st.EventUnixMS = nowMS
	st.Watched = watched
	if watched {
		st.PositionMS = 0
		if st.PlayCount == 0 {
			st.PlayCount = 1
		}
		if nowMS > st.LastPlayedUnix {
			st.LastPlayedUnix = nowMS
		}
	}
	return s.commitCritical(ctx, st)
}

// SetFavorite toggles favorite state immediately with synchronous write-through.
func (s *Service) SetFavorite(ctx context.Context, userID, itemID int64, favorite bool) (ItemState, error) {
	eventNow := time.Now().UTC()
	if fs, ok := s.store.(FieldUpdateStore); ok {
		st, err := fs.SetFavoriteState(ctx, userID, itemID, favorite, time.Time{})
		if err != nil {
			return ItemState{}, err
		}
		if st.EventUnixMS <= 0 {
			st.EventUnixMS = eventNow.UnixMilli()
		}
		key := userItemKey{userID: userID, itemID: itemID}
		s.pendingMu.Lock()
		s.recordCriticalLocked(key, st.EventUnixMS)
		if cur, hasPending := s.pendingProgress[key]; hasPending && (st.LastPlayedUnix == 0 || cur.LastPlayedUnix > st.LastPlayedUnix) {
			st.PositionMS = cur.PositionMS
			st.LastPlayedUnix = cur.LastPlayedUnix
		}
		s.pendingMu.Unlock()

		s.emitLocalHooks(st)
		s.publishPlaystate(ctx, st)
		return st, nil
	}

	st, err := s.loadCurrent(ctx, userID, itemID)
	if err != nil {
		return ItemState{}, err
	}
	st.EventUnixMS = eventNow.UnixMilli()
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

func (s *Service) publishPlaystate(ctx context.Context, st ItemState) {
	if s.eventBus == nil {
		return
	}
	if txPub, ok := s.store.(txPlaystatePublisher); ok && txPub.PublishesPlaystateInTx() {
		return
	}
	_ = s.eventBus.Publish(ctx, bus.TopicPlaystate, st)
}

func (s *Service) commitCritical(ctx context.Context, st ItemState) (ItemState, error) {
	if err := s.store.UpsertBatch(ctx, []ItemState{st}); err != nil {
		return ItemState{}, err
	}

	critTS := st.EventUnixMS
	if critTS <= 0 {
		critTS = st.LastPlayedUnix
	} else if st.LastPlayedUnix > critTS {
		critTS = st.LastPlayedUnix
	}
	key := userItemKey{userID: st.UserID, itemID: st.ItemID}
	s.pendingMu.Lock()
	s.recordCriticalLocked(key, critTS)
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
	ts := st.EventUnixMS
	if ts <= 0 {
		ts = st.LastPlayedUnix
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	if critTS, ok := s.lastCritical[key]; ok && ts > 0 && ts < critTS {
		return false
	}
	s.recordCriticalLocked(key, ts)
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
