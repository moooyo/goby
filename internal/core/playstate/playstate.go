package playstate

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultFlushInterval = 15 * time.Second
	defaultActiveTTL     = 90 * time.Second
	maxTrackedTerminal   = 65536
	activeShardCount     = 64
	progressMissCacheTTL = 30 * time.Second
	maxMissPerShard      = 256
)

// shutdownFlushTimeout bounds the final dirty-progress flush during Service.Stop
// so an unreachable database cannot hang graceful node shutdown indefinitely.
var shutdownFlushTimeout = 5 * time.Second

var (
	_ Store            = (*PGStore)(nil)
	_ ProgressStore    = (*PGStore)(nil)
	_ FieldUpdateStore = (*PGStore)(nil)
	_ StopStore        = (*PGStore)(nil)
	_ TelemetryBatcher = (*PGStore)(nil)
)

type userItemKey struct {
	userID int64
	itemID int64
}

// ItemState is the protocol-neutral persisted playstate for one (user, item).
type ItemState struct {
	UserID             int64
	ItemID             int64
	Watched            bool
	PositionMS         int64
	PlayCount          int32
	Favorite           bool
	LastPlayedUnix     int64  // Unix timestamp in milliseconds
	EventUnixMS        int64  `json:"event_unix_ms,omitempty"`
	ActivePlaybackID   int64  `json:"active_playback_id,string,omitempty"`
	LastPlaybackID     int64  `json:"last_playback_id,string,omitempty"`
	LastStopReason     string `json:"last_stop_reason,omitempty"`
	TerminalPlaybackID int64  `json:"terminal_playback_id,string,omitempty"`
	PartialProgress    bool   `json:"-"`
}

// ProgressDelta represents an incremental playback position update emitted by
// heartbeats without modifying watched, favorite, or play_count state.
type ProgressDelta struct {
	UserID         int64
	ItemID         int64
	PlaybackID     int64 // server-issued playback instance ID
	EventSeq       int64
	PositionMS     int64
	LastPlayedUnix int64 // Unix timestamp in milliseconds
	// Transition is true on the first progress heartbeat for an item in the live
	// overlay, on newly presented playbacks, or when position transitions across 0.
	// Steady-state in-place heartbeats leave Transition false so Home caches stay warm.
	Transition bool
}

// PlaybackEvent represents an append-only playback or watch-state event
// recorded in playback_events.
type PlaybackEvent struct {
	UserID       int64
	ItemID       int64
	AssetID      int64
	SessionID    int64
	PlaybackID   int64
	EventKind    string // "start" | "stop" | "watched" | "unwatched"
	StopReason   string // optional: normal | completed | error | superseded | aborted | expired
	PositionMS   int64
	DurationMS   int64
	ClientName   string
	DeviceID     string
	DeliveryTier string
}

// ActiveStream is a compact, read-only observation entry for an in-flight stream
// (used for concurrency enforcement and Admin observability).
type ActiveStream struct {
	PlaybackID        int64         `json:"playback_id,string,omitempty"`
	SessionID         int64         `json:"session_id"`
	UserID            int64         `json:"user_id"`
	ItemID            int64         `json:"item_id"`
	AssetID           int64         `json:"asset_id"`
	LogicalDurationMS int64         `json:"logical_duration_ms,omitempty"`
	Tier              string        `json:"tier"` // direct_play | cmaf_remux | demuxed_hybrid | transcode
	PositionMS        int64         `json:"position_ms"`
	Paused            bool          `json:"paused"`
	State             PlaybackState `json:"state,omitempty"`
	EventSeq          int64         `json:"event_seq,omitempty"`
	IntentRevision    int64         `json:"intent_revision,omitempty"`
	PlanRevision      int64         `json:"plan_revision,omitempty"`
	OwnerVersion      int64         `json:"owner_version,omitempty"`
	Presented         bool          `json:"presented,omitempty"`
	NodeID            string        `json:"node_id"`
	UpdatedAt         int64         `json:"updated_at"`
}

// DeltaHook is invoked synchronously on write-through full/critical updates so
// the local catalog index reflects Read-Your-Writes immediately.
type DeltaHook func(state ItemState)

// ProgressDeltaHook is invoked synchronously on incremental heartbeat progress
// updates without touching watched/favorite/play_count fields.
type ProgressDeltaHook func(delta ProgressDelta)

// ProgressFlushedHook is invoked after Flush commits coalesced progress deltas
// to PostgreSQL with the deduplicated list of affected user IDs.
type ProgressFlushedHook func(userIDs []int64)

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
}

// TelemetryBatcher is an optional extension of Store supporting asynchronous
// micro-batched persistence of append-only playback_events telemetry.
type TelemetryBatcher interface {
	StartTelemetry(ctx context.Context)
	StopTelemetry(ctx context.Context) error
}

type asyncRollupStore interface {
	StartAsyncRollups(ctx context.Context)
	StopAsyncRollups(ctx context.Context)
}

// Config controls coalesced heartbeat flush cadence, active stream TTL,
// bounded in-memory live overlay sizing, and daily retention pruning for
// playback_events and audit_logs.
type Config struct {
	NodeID         string
	FlushInterval  time.Duration
	ActiveTTL      time.Duration
	RetentionDays  int
	MaxCachedUsers int
	OverlayTTL     time.Duration
	Now            func() time.Time
}

type userOpKey struct {
	userID int64
	opID   string
}

// ringBuf is a fixed-capacity FIFO ring buffer. Unlike slice reslicing
// (buf = buf[1:]), it never leaks backing-array capacity across steady-state evictions.
type ringBuf[T any] struct {
	buf     []T
	cap     int
	initCap int
	head    int
}

func newRingBuf[T any](capacity, initCap int) ringBuf[T] {
	if capacity < 1 {
		capacity = 1
	}
	if initCap < 1 {
		initCap = 16
	}
	return ringBuf[T]{cap: capacity, initCap: initCap}
}

func (r *ringBuf[T]) push(v T) (evicted T, didEvict bool) {
	if len(r.buf) < r.cap {
		if len(r.buf) == cap(r.buf) {
			nextCap := min(max(cap(r.buf)*2, r.initCap), r.cap)
			grown := make([]T, len(r.buf), nextCap)
			copy(grown, r.buf)
			r.buf = grown
		}
		r.buf = append(r.buf, v)
		var zero T
		return zero, false
	}
	evicted = r.buf[r.head]
	r.buf[r.head] = v
	r.head++
	if r.head == r.cap {
		r.head = 0
	}
	return evicted, true
}

const (
	maxTerminalPerShard     = max(1, (maxTrackedTerminal+activeShardCount-1)/activeShardCount)
	maxLastCriticalPerShard = 1024 // 65,536 bounded entries across 64 shards
)

type userPlaybackKey struct {
	userID     int64
	playbackID int64
}

type activeShard struct {
	mu               sync.RWMutex
	active           map[int64]ActiveStream
	stopping         map[int64]int // playbackID -> in-flight StopPlayback fence count
	userActive       map[int64]map[int64]struct{}
	createOps        map[userOpKey]int64   // (userID, createOpID) -> playbackID
	activeOwners     map[userItemKey]int64 // (userID, itemID) -> latest presenting playbackID
	pendingProgress  map[userItemKey]ProgressDelta
	flushingProgress map[userItemKey]ProgressDelta
	lastCritical     map[userItemKey]int64
	criticalRing     ringBuf[userItemKey]
	terminalOps      map[userOpKey]int64       // (userID, terminalOpID) -> playbackID
	missCache        map[userPlaybackKey]int64 // bounded negative cache for PG restore misses -> expiry unix sec
	missRing         ringBuf[userPlaybackKey]
}

func (sh *activeShard) isMissedLocked(key userPlaybackKey, nowUnix int64) bool {
	exp, ok := sh.missCache[key]
	if !ok {
		return false
	}
	if exp > nowUnix {
		return true
	}
	delete(sh.missCache, key)
	return false
}

func (sh *activeShard) recordMissLocked(key userPlaybackKey, expiresUnix int64) {
	if sh.missCache == nil {
		sh.missCache = make(map[userPlaybackKey]int64)
	}
	if _, exists := sh.missCache[key]; !exists {
		if oldKey, evicted := sh.missRing.push(key); evicted {
			delete(sh.missCache, oldKey)
		}
	}
	sh.missCache[key] = expiresUnix
}

func (sh *activeShard) markStoppingLocked(playbackID int64) {
	if sh.stopping == nil {
		sh.stopping = make(map[int64]int)
	}
	sh.stopping[playbackID]++
}

func (sh *activeShard) unmarkStoppingLocked(playbackID int64) {
	if sh.stopping == nil {
		return
	}
	if n := sh.stopping[playbackID]; n <= 1 {
		delete(sh.stopping, playbackID)
	} else {
		sh.stopping[playbackID] = n - 1
	}
}

func (sh *activeShard) setActiveOwnerLocked(key userItemKey, playbackID int64) {
	if sh.activeOwners == nil {
		sh.activeOwners = make(map[userItemKey]int64)
	}
	sh.activeOwners[key] = playbackID
}

func (sh *activeShard) recordCriticalLocked(key userItemKey, ts int64) {
	if sh.lastCritical == nil {
		sh.lastCritical = make(map[userItemKey]int64)
	}
	if cur, exists := sh.lastCritical[key]; exists {
		if ts > cur {
			sh.lastCritical[key] = ts
		}
		return
	}
	if oldKey, evicted := sh.criticalRing.push(key); evicted {
		delete(sh.lastCritical, oldKey)
	}
	sh.lastCritical[key] = ts
}

type pidShard struct {
	mu           sync.RWMutex
	users        map[int64]int64           // playbackID -> userID
	terminalRing ringBuf[int64]            // bounded FIFO ring of terminal playbackIDs
	terminalSet  map[int64]TerminalReceipt // playbackID -> terminal receipt
}

// Service coordinates single-instance in-memory active playback streams,
// coalesced bulk PostgreSQL progress flushes, and synchronous terminal stops.
type Service struct {
	store   Store
	cfg     Config
	overlay *liveOverlay

	// Lock ordering: flushMu -> activeShards[i].mu -> pidShards[j].mu (never reverse;
	// never hold two activeShard locks simultaneously).
	flushMu      sync.Mutex
	activeShards [activeShardCount]activeShard
	pidShards    [activeShardCount]pidShard
	ownerSeq     atomic.Int64

	hooksMu          sync.Mutex
	hooks            atomic.Pointer[[]DeltaHook]
	progressHooks    atomic.Pointer[[]ProgressDeltaHook]
	flushedHooks     atomic.Pointer[[]ProgressFlushedHook]
	liveSessionHooks atomic.Pointer[[]func()]

	lifecycleMu sync.Mutex
	started     bool
	cancel      context.CancelFunc
	wg          sync.WaitGroup
}

func NewService(store Store, cfg Config) *Service {
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultFlushInterval
	}
	if cfg.ActiveTTL <= 0 {
		cfg.ActiveTTL = defaultActiveTTL
	}
	if cfg.RetentionDays <= 0 {
		cfg.RetentionDays = DefaultRetentionDays
	}
	if cfg.MaxCachedUsers <= 0 {
		cfg.MaxCachedUsers = DefaultMaxCachedUsers
	}
	if cfg.OverlayTTL <= 0 {
		cfg.OverlayTTL = DefaultOverlayTTL
	}
	s := &Service{
		store:   store,
		cfg:     cfg,
		overlay: newLiveOverlay(cfg.MaxCachedUsers, cfg.OverlayTTL, cfg.Now),
	}
	for i := range s.activeShards {
		s.activeShards[i].criticalRing = newRingBuf[userItemKey](maxLastCriticalPerShard, 16)
		s.activeShards[i].missRing = newRingBuf[userPlaybackKey](maxMissPerShard, 16)
		s.pidShards[i].terminalRing = newRingBuf[int64](maxTerminalPerShard, 64)
	}
	return s
}

func (s *Service) activeShardForUser(userID int64) *activeShard {
	return &s.activeShards[overlayShardIndex(userID)]
}

func (s *Service) pidShardForPlayback(playbackID int64) *pidShard {
	return &s.pidShards[overlayShardIndex(playbackID)]
}

func (s *Service) lookupPlaybackUser(playbackID int64) (int64, bool) {
	if playbackID <= 0 {
		return 0, false
	}
	psh := s.pidShardForPlayback(playbackID)
	psh.mu.RLock()
	uid, ok := psh.users[playbackID]
	psh.mu.RUnlock()
	return uid, ok
}

func (s *Service) hasTrackedPlaybackForOtherUser(playbackID, userID int64) bool {
	ownerUID, ok := s.lookupPlaybackUser(playbackID)
	if !ok || ownerUID == userID {
		return false
	}
	otherSh := s.activeShardForUser(ownerUID)
	otherSh.mu.RLock()
	_, exists := otherSh.active[playbackID]
	otherSh.mu.RUnlock()
	return exists
}

func (s *Service) OnDelta(hook DeltaHook) {
	if s == nil || hook == nil {
		return
	}
	s.hooksMu.Lock()
	var cur []DeltaHook
	if p := s.hooks.Load(); p != nil {
		cur = *p
	}
	next := make([]DeltaHook, len(cur)+1)
	copy(next, cur)
	next[len(cur)] = hook
	s.hooks.Store(&next)
	s.hooksMu.Unlock()
}

func (s *Service) OnProgressDelta(hook ProgressDeltaHook) {
	if s == nil || hook == nil {
		return
	}
	s.hooksMu.Lock()
	var cur []ProgressDeltaHook
	if p := s.progressHooks.Load(); p != nil {
		cur = *p
	}
	next := make([]ProgressDeltaHook, len(cur)+1)
	copy(next, cur)
	next[len(cur)] = hook
	s.progressHooks.Store(&next)
	s.hooksMu.Unlock()
}

// OnProgressFlushed registers a callback invoked after Flush persists dirty
// progress rows to storage, enabling downstream caches (such as HomeCache) to
// refresh abandoned playback positions promptly.
func (s *Service) OnProgressFlushed(hook ProgressFlushedHook) {
	if s == nil || hook == nil {
		return
	}
	s.hooksMu.Lock()
	var cur []ProgressFlushedHook
	if p := s.flushedHooks.Load(); p != nil {
		cur = *p
	}
	next := make([]ProgressFlushedHook, len(cur)+1)
	copy(next, cur)
	next[len(cur)] = hook
	s.flushedHooks.Store(&next)
	s.hooksMu.Unlock()
}

// OnLiveSessionChanged registers a callback invoked whenever the set or
// presentation state of active playback streams changes.
func (s *Service) OnLiveSessionChanged(fn func()) {
	if s == nil || fn == nil {
		return
	}
	s.hooksMu.Lock()
	var cur []func()
	if p := s.liveSessionHooks.Load(); p != nil {
		cur = *p
	}
	next := make([]func(), len(cur)+1)
	copy(next, cur)
	next[len(cur)] = fn
	s.liveSessionHooks.Store(&next)
	s.hooksMu.Unlock()
}

// Start launches the coalesced progress flusher, async container rollups,
// playback_events telemetry batcher, and daily retention pruning loop.
func (s *Service) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.lifecycleMu.Lock()
	if s.started {
		s.lifecycleMu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.started = true

	if tb, ok := s.store.(TelemetryBatcher); ok {
		tb.StartTelemetry(runCtx)
	}
	if ar, ok := s.store.(asyncRollupStore); ok {
		ar.StartAsyncRollups(runCtx)
	}

	s.wg.Add(2)
	s.lifecycleMu.Unlock()

	go func() {
		defer s.wg.Done()
		flushTicker := time.NewTicker(s.cfg.FlushInterval)
		defer flushTicker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case now := <-flushTicker.C:
				s.pruneActive(now)
				_ = s.Flush(runCtx)
			}
		}
	}()

	go s.runRetentionLoop(runCtx)
}

// Stop stops background loops and synchronously flushes all dirty in-memory
// playstate rows, async container rollups, and telemetry events to PostgreSQL.
func (s *Service) Stop() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.started = false
	s.wg.Wait()

	flushCtx, cancel := context.WithTimeout(context.Background(), shutdownFlushTimeout)
	defer cancel()
	_ = s.Flush(flushCtx)
	if ar, ok := s.store.(asyncRollupStore); ok {
		ar.StopAsyncRollups(flushCtx)
	}
	if tb, ok := s.store.(TelemetryBatcher); ok {
		_ = tb.StopTelemetry(flushCtx)
	}
}

// AdmitPlayback reserves or renegotiates one server-ordered playback instance
// purely in memory (zero PostgreSQL round-trip).
func (s *Service) AdmitPlayback(_ context.Context, req AdmitPlaybackRequest) (AdmitPlaybackResult, error) {
	if req.UserID <= 0 || req.ItemID <= 0 {
		return AdmitPlaybackResult{}, ErrInvalidPlaybackID
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if req.NodeID == "" {
		req.NodeID = s.cfg.NodeID
	}
	expiresAt := now.Add(s.cfg.ActiveTTL)

	if req.PlaybackID > 0 && s.IsPlaybackTerminal(req.PlaybackID) {
		return AdmitPlaybackResult{}, ErrPlaybackTerminal
	}

	var liveChanged bool
	defer func() {
		if liveChanged {
			s.emitLiveSessionChanged()
		}
	}()

	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	sh := s.activeShardForUser(req.UserID)
	sh.mu.Lock()

	if s.pruneUserActiveLocked(sh, req.UserID, now) {
		liveChanged = true
	}

	// 1. Explicit renegotiation of an existing active playback instance.
	if req.Renegotiate {
		if req.PlaybackID <= 0 {
			sh.mu.Unlock()
			return AdmitPlaybackResult{}, ErrInvalidPlaybackID
		}
		cur, exists := sh.active[req.PlaybackID]
		if exists && cur.UpdatedAt < cutoff {
			s.evictActiveEntryLocked(sh, req.PlaybackID)
			liveChanged = true
			exists = false
		}
		if !exists {
			sh.mu.Unlock()
			if s.hasTrackedPlaybackForOtherUser(req.PlaybackID, req.UserID) {
				if _, live := s.GetPlaybackInstance(req.PlaybackID, now); live {
					return AdmitPlaybackResult{}, ErrPlaybackMismatch
				}
			}
			return AdmitPlaybackResult{}, ErrPlaybackNotFound
		}
		if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
			sh.mu.Unlock()
			return AdmitPlaybackResult{}, ErrPlaybackMismatch
		}
		if req.IntentRevision > 0 && req.IntentRevision < cur.IntentRevision {
			sh.mu.Unlock()
			return AdmitPlaybackResult{}, ErrStaleIntentRevision
		}
		if req.IntentRevision > cur.IntentRevision {
			cur.IntentRevision = req.IntentRevision
		}
		if req.PlanRevision > cur.PlanRevision {
			cur.PlanRevision = req.PlanRevision
		} else {
			cur.PlanRevision++
		}
		if req.AssetID > 0 {
			cur.AssetID = req.AssetID
		}
		if req.LogicalDurationMS > 0 {
			cur.LogicalDurationMS = req.LogicalDurationMS
		}
		if req.Tier != "" {
			cur.Tier = req.Tier
		}
		if req.PositionMS > 0 {
			cur.PositionMS = req.PositionMS
		}
		cur.UpdatedAt = now.UTC().Unix()
		sh.active[req.PlaybackID] = cur
		sh.mu.Unlock()
		liveChanged = true
		return AdmitPlaybackResult{
			PlaybackID:        cur.PlaybackID,
			AuthSessionID:     cur.SessionID,
			UserID:            cur.UserID,
			ItemID:            cur.ItemID,
			AssetID:           cur.AssetID,
			LogicalDurationMS: cur.LogicalDurationMS,
			State:             cur.State,
			IntentRevision:    cur.IntentRevision,
			PlanRevision:      cur.PlanRevision,
			OwnerVersion:      cur.OwnerVersion,
			Renegotiated:      true,
			ExpiresAtUnix:     expiresAt.UTC().Unix(),
		}, nil
	}

	for {
		// 2. CreateOpID deduplication so client retries do not consume an extra slot.
		if req.CreateOpID != "" {
			if existingID, ok := sh.createOps[userOpKey{userID: req.UserID, opID: req.CreateOpID}]; ok {
				if cur, live := sh.active[existingID]; live && cur.UpdatedAt >= cutoff && cur.UserID == req.UserID && cur.ItemID == req.ItemID {
					sh.mu.Unlock()
					return AdmitPlaybackResult{
						PlaybackID:        cur.PlaybackID,
						AuthSessionID:     cur.SessionID,
						UserID:            cur.UserID,
						ItemID:            cur.ItemID,
						AssetID:           cur.AssetID,
						LogicalDurationMS: cur.LogicalDurationMS,
						State:             cur.State,
						IntentRevision:    cur.IntentRevision,
						PlanRevision:      cur.PlanRevision,
						OwnerVersion:      cur.OwnerVersion,
						Deduplicated:      true,
						ExpiresAtUnix:     expiresAt.UTC().Unix(),
					}, nil
				}
			}
		}

		// 3. Pre-minted PlaybackID deduplication (and cross-user collision check).
		if req.PlaybackID > 0 {
			if cur, exists := sh.active[req.PlaybackID]; exists {
				if cur.UpdatedAt < cutoff {
					// Evict expired same-shard entry identically to cross-shard expired entries.
					s.evictActiveEntryLocked(sh, req.PlaybackID)
					liveChanged = true
				} else {
					if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
						sh.mu.Unlock()
						return AdmitPlaybackResult{}, ErrPlaybackMismatch
					}
					sh.mu.Unlock()
					return AdmitPlaybackResult{
						PlaybackID:        cur.PlaybackID,
						AuthSessionID:     cur.SessionID,
						UserID:            cur.UserID,
						ItemID:            cur.ItemID,
						AssetID:           cur.AssetID,
						LogicalDurationMS: cur.LogicalDurationMS,
						State:             cur.State,
						IntentRevision:    cur.IntentRevision,
						PlanRevision:      cur.PlanRevision,
						OwnerVersion:      cur.OwnerVersion,
						Deduplicated:      true,
						ExpiresAtUnix:     expiresAt.UTC().Unix(),
					}, nil
				}
			}
			if ownerUID, ok := s.lookupPlaybackUser(req.PlaybackID); ok && ownerUID != req.UserID {
				sh.mu.Unlock()
				if _, live := s.GetPlaybackInstance(req.PlaybackID, now); live {
					return AdmitPlaybackResult{}, ErrPlaybackMismatch
				}
				s.evictExpiredPlayback(req.PlaybackID, ownerUID, now)
				sh.mu.Lock()
				if s.pruneUserActiveLocked(sh, req.UserID, now) {
					liveChanged = true
				}
				continue
			}
		}

		// 4. Enforce per-user MaxActiveSessions cap in memory.
		if req.MaxActiveSessions > 0 && len(sh.userActive[req.UserID]) >= req.MaxActiveSessions {
			sh.mu.Unlock()
			return AdmitPlaybackResult{}, ErrConcurrencyLimit
		}

		playbackID := req.PlaybackID
		if playbackID <= 0 {
			var err error
			playbackID, err = NewPlaybackID()
			if err != nil {
				sh.mu.Unlock()
				return AdmitPlaybackResult{}, err
			}
		}

		// Atomically claim ownership in pidShard before inserting into sh.active so
		// two concurrent users on different activeShards cannot both admit the same
		// pre-minted PlaybackID and clobber pidShard.
		if ownerUID, claimed := s.claimPlaybackIDLocked(playbackID, req.UserID); !claimed {
			sh.mu.Unlock()
			if req.PlaybackID <= 0 {
				sh.mu.Lock()
				if s.pruneUserActiveLocked(sh, req.UserID, now) {
					liveChanged = true
				}
				continue
			}
			if _, live := s.GetPlaybackInstance(playbackID, now); live {
				return AdmitPlaybackResult{}, ErrPlaybackMismatch
			}
			s.evictExpiredPlayback(playbackID, ownerUID, now)
			sh.mu.Lock()
			if s.pruneUserActiveLocked(sh, req.UserID, now) {
				liveChanged = true
			}
			continue
		}

		intentRev := max(req.IntentRevision, 1)
		planRev := max(req.PlanRevision, 1)
		ownerVer := s.nextOwnerVersionLocked(sh, userItemKey{userID: req.UserID, itemID: req.ItemID})

		stream := ActiveStream{
			PlaybackID:        playbackID,
			SessionID:         req.AuthSessionID,
			UserID:            req.UserID,
			ItemID:            req.ItemID,
			AssetID:           req.AssetID,
			LogicalDurationMS: max(req.LogicalDurationMS, 0),
			Tier:              req.Tier,
			PositionMS:        max(req.PositionMS, 0),
			State:             PlaybackStatePlanned,
			IntentRevision:    intentRev,
			PlanRevision:      planRev,
			OwnerVersion:      ownerVer,
			NodeID:            req.NodeID,
			UpdatedAt:         now.UTC().Unix(),
		}
		s.putActiveEntryLocked(sh, playbackID, stream)
		liveChanged = true
		if req.CreateOpID != "" {
			if sh.createOps == nil {
				sh.createOps = make(map[userOpKey]int64)
			}
			sh.createOps[userOpKey{userID: req.UserID, opID: req.CreateOpID}] = playbackID
		}
		sh.mu.Unlock()
		return AdmitPlaybackResult{
			PlaybackID:        stream.PlaybackID,
			AuthSessionID:     stream.SessionID,
			UserID:            stream.UserID,
			ItemID:            stream.ItemID,
			AssetID:           stream.AssetID,
			LogicalDurationMS: stream.LogicalDurationMS,
			State:             stream.State,
			IntentRevision:    stream.IntentRevision,
			PlanRevision:      stream.PlanRevision,
			OwnerVersion:      stream.OwnerVersion,
			ExpiresAtUnix:     expiresAt.UTC().Unix(),
		}, nil
	}
}

// ConfirmPlaybackPresented transitions a planned playback instance to presenting
// and claims active presentation ownership for (UserID, ItemID).
func (s *Service) ConfirmPlaybackPresented(_ context.Context, req ConfirmPresentedRequest) (ConfirmPresentedResult, error) {
	if req.PlaybackID <= 0 || req.UserID <= 0 || req.ItemID <= 0 {
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectInvalidInput}, ErrInvalidPlaybackID
	}
	if s.IsPlaybackTerminal(req.PlaybackID) {
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, State: PlaybackStateTerminal, RejectReason: RejectPostTerminal}, ErrPlaybackTerminal
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var liveChanged bool
	defer func() {
		if liveChanged {
			s.emitLiveSessionChanged()
		}
	}()

	sh := s.activeShardForUser(req.UserID)
	sh.mu.Lock()

	if sh.stopping[req.PlaybackID] > 0 {
		sh.mu.Unlock()
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, State: PlaybackStateTerminal, RejectReason: RejectPostTerminal}, ErrPlaybackTerminal
	}
	cur, exists := sh.active[req.PlaybackID]
	if !exists {
		sh.mu.Unlock()
		if s.hasTrackedPlaybackForOtherUser(req.PlaybackID, req.UserID) {
			return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectPrincipalMismatch}, ErrPlaybackMismatch
		}
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectUnknownPlayback}, ErrPlaybackNotFound
	}
	if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
		sh.mu.Unlock()
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectPrincipalMismatch}, ErrPlaybackMismatch
	}
	if req.IntentRevision > 0 && req.IntentRevision < cur.IntentRevision {
		sh.mu.Unlock()
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectStaleIntent}, nil
	}
	if req.PlanRevision > 0 && req.PlanRevision < cur.PlanRevision {
		sh.mu.Unlock()
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectStalePlan}, nil
	}

	uiKey := userItemKey{userID: req.UserID, itemID: req.ItemID}
	if !cur.Presented || sh.activeOwners[uiKey] != req.PlaybackID {
		cur.OwnerVersion = s.nextOwnerVersionLocked(sh, uiKey)
		sh.setActiveOwnerLocked(uiKey, req.PlaybackID)
		liveChanged = true
	}
	cur.Presented = true
	cur.State = PlaybackStatePresenting
	if req.PositionMS > 0 {
		cur.PositionMS = req.PositionMS
	}
	if req.IntentRevision > cur.IntentRevision {
		cur.IntentRevision = req.IntentRevision
	}
	if req.PlanRevision > cur.PlanRevision {
		cur.PlanRevision = req.PlanRevision
	}
	cur.UpdatedAt = now.UTC().Unix()
	sh.active[req.PlaybackID] = cur
	sh.mu.Unlock()
	return ConfirmPresentedResult{
		PlaybackID:   cur.PlaybackID,
		State:        cur.State,
		OwnerVersion: cur.OwnerVersion,
		Accepted:     true,
	}, nil
}

// ReportPlaybackProgress records an ordered playback progress observation purely
// in memory and queues a coalesced delta for the periodic bulk PostgreSQL flush.
// If a client heartbeats after a server restart with a PlaybackID that matches
// user_item_state.active_playback_id in PG, it seamlessly re-registers in memory.
func (s *Service) ReportPlaybackProgress(ctx context.Context, req PlaybackProgressReport) ProgressResult {
	if req.PlaybackID <= 0 || req.UserID <= 0 || req.ItemID <= 0 {
		return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectInvalidInput}
	}
	if s.IsPlaybackTerminal(req.PlaybackID) {
		return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectPostTerminal}
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	sh := s.activeShardForUser(req.UserID)
	sh.mu.Lock()
	if sh.stopping[req.PlaybackID] > 0 {
		sh.mu.Unlock()
		return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectPostTerminal}
	}
	cur, exists := sh.active[req.PlaybackID]
	if !exists {
		missKey := userPlaybackKey{userID: req.UserID, playbackID: req.PlaybackID}
		if sh.isMissedLocked(missKey, now.UTC().Unix()) {
			sh.mu.Unlock()
			return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectUnknownPlayback}
		}
		sh.mu.Unlock()
		if s.hasTrackedPlaybackForOtherUser(req.PlaybackID, req.UserID) {
			return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectPrincipalMismatch}
		}
		if s.store != nil {
			// Check PG only on memory miss (e.g. post-restart heartbeat resume or replay).
			st, found, err := s.store.Get(ctx, req.UserID, req.ItemID)
			if err == nil {
				if found && st.LastPlaybackID == req.PlaybackID {
					return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectPostTerminal}
				}
				if found && st.ActivePlaybackID == req.PlaybackID {
					restored := ActiveStream{
						PlaybackID:     req.PlaybackID,
						SessionID:      req.AuthSessionID,
						UserID:         req.UserID,
						ItemID:         req.ItemID,
						AssetID:        req.AssetID,
						Tier:           req.Tier,
						PositionMS:     st.PositionMS,
						State:          PlaybackStatePresenting,
						IntentRevision: max(req.IntentRevision, 1),
						PlanRevision:   max(req.PlanRevision, 1),
						Presented:      true,
						NodeID:         s.cfg.NodeID,
						UpdatedAt:      now.UTC().Unix(),
					}
					sh.mu.Lock()
					if sh.stopping[req.PlaybackID] > 0 || s.IsPlaybackTerminal(req.PlaybackID) {
						sh.mu.Unlock()
						return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectPostTerminal}
					}
					if existing, ok := sh.active[req.PlaybackID]; ok {
						cur = existing
						exists = true
					} else {
						pruned := s.pruneUserActiveLocked(sh, req.UserID, now)
						if req.MaxActiveSessions > 0 && len(sh.userActive[req.UserID]) >= req.MaxActiveSessions {
							sh.mu.Unlock()
							if pruned {
								s.emitLiveSessionChanged()
							}
							return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectConcurrencyLimit}
						}
						uiKey := userItemKey{userID: req.UserID, itemID: req.ItemID}
						restored.OwnerVersion = s.nextOwnerVersionLocked(sh, uiKey)
						sh.setActiveOwnerLocked(uiKey, req.PlaybackID)
						s.setActiveLocked(sh, req.PlaybackID, restored)
						cur = restored
						exists = true
						sh.mu.Unlock()
						s.emitLiveSessionChanged()
						sh.mu.Lock()
						if sh.stopping[req.PlaybackID] > 0 || s.IsPlaybackTerminal(req.PlaybackID) {
							sh.mu.Unlock()
							return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectPostTerminal}
						}
						cur, exists = sh.active[req.PlaybackID]
						if !exists {
							sh.mu.Unlock()
							return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectUnknownPlayback}
						}
					}
				} else {
					sh.mu.Lock()
					if _, live := sh.active[req.PlaybackID]; !live {
						sh.recordMissLocked(missKey, now.Add(progressMissCacheTTL).UTC().Unix())
					}
					sh.mu.Unlock()
				}
			}
		}
		if !exists {
			return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectUnknownPlayback}
		}
	}

	if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
		sh.mu.Unlock()
		return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectPrincipalMismatch}
	}
	if req.IntentRevision > 0 && req.IntentRevision < cur.IntentRevision {
		sh.mu.Unlock()
		return ProgressResult{PlaybackID: req.PlaybackID, EventSeq: cur.EventSeq, IntentRevision: cur.IntentRevision, RejectReason: RejectStaleIntent}
	}
	if req.PlanRevision > 0 && req.PlanRevision < cur.PlanRevision {
		sh.mu.Unlock()
		return ProgressResult{PlaybackID: req.PlaybackID, EventSeq: cur.EventSeq, IntentRevision: cur.IntentRevision, RejectReason: RejectStalePlan}
	}
	if req.EventSeq > 0 && req.EventSeq <= cur.EventSeq {
		sh.mu.Unlock()
		return ProgressResult{PlaybackID: req.PlaybackID, EventSeq: cur.EventSeq, IntentRevision: cur.IntentRevision, OwnerVersion: cur.OwnerVersion, RejectReason: RejectDuplicateSeq}
	}

	if req.EventSeq > cur.EventSeq {
		cur.EventSeq = req.EventSeq
	}
	if req.IntentRevision > cur.IntentRevision {
		cur.IntentRevision = req.IntentRevision
	}
	if req.PlanRevision > cur.PlanRevision {
		cur.PlanRevision = req.PlanRevision
	}
	if req.AssetID > 0 {
		cur.AssetID = req.AssetID
	}
	if req.Tier != "" {
		cur.Tier = req.Tier
	}
	prev := cur
	cur.Paused = req.Paused || req.State == PlaybackStatePaused
	cur.State = NormalizePlaybackState(req.State, cur.Paused)
	cur.PositionMS = max(req.PositionMS, 0)
	cur.UpdatedAt = now.UTC().Unix()

	uiKey := userItemKey{userID: req.UserID, itemID: req.ItemID}
	newlyPresented := req.Presented && !cur.Presented
	if newlyPresented {
		cur.Presented = true
		cur.OwnerVersion = s.nextOwnerVersionLocked(sh, uiKey)
		sh.setActiveOwnerLocked(uiKey, req.PlaybackID)
	} else if cur.Presented && sh.activeOwners[uiKey] == 0 {
		sh.setActiveOwnerLocked(uiKey, req.PlaybackID)
	}
	activeOwner := sh.activeOwners[uiKey]
	superseded := cur.Presented && activeOwner > 0 && activeOwner != req.PlaybackID
	// PlaybackID -> UserID is already mapped in pidShard upon admission or
	// post-restart restore; update the active entry in place and coalesce the
	// progress delta under the same activeShard lock.
	sh.active[req.PlaybackID] = cur

	unchangedPaused := prev.Presented && prev.Paused && cur.Paused && cur.PositionMS == prev.PositionMS && activeOwner == req.PlaybackID
	var (
		delta             ProgressDelta
		enqueued          bool
		overlayTransition bool
	)
	// Only a presented, non-superseded playback instance mutates resume progress.
	// Skip re-enqueuing unchanged paused heartbeats so paused clients keep their
	// active lease alive without amplifying PostgreSQL progress writes.
	// Apply to the in-memory overlay under sh.mu so a concurrent StopPlayback can
	// never be overwritten by a preempted heartbeat after releasing sh.mu.
	if cur.Presented && !superseded && !unchangedPaused {
		delta = ProgressDelta{
			UserID:         req.UserID,
			ItemID:         req.ItemID,
			PlaybackID:     req.PlaybackID,
			EventSeq:       cur.EventSeq,
			PositionMS:     cur.PositionMS,
			LastPlayedUnix: now.UTC().UnixMilli(),
		}
		enqueued = s.enqueueProgressDeltaLocked(sh, uiKey, delta)
		if enqueued {
			overlayTransition = s.overlay.applyProgress(delta.UserID, delta.ItemID, delta.PositionMS, delta.LastPlayedUnix)
		}
	}
	sh.mu.Unlock()

	if enqueued {
		delta.Transition = newlyPresented || overlayTransition
		s.emitProgressHooks(delta)
	}

	return ProgressResult{
		Accepted:       true,
		PlaybackID:     cur.PlaybackID,
		EventSeq:       cur.EventSeq,
		IntentRevision: cur.IntentRevision,
		OwnerVersion:   cur.OwnerVersion,
	}
}

// StopPlayback commits a terminal transition for one playback instance,
// deduplicating repeated stops via in-memory LRU and user_item_state.last_playback_id.
func (s *Service) StopPlayback(ctx context.Context, req StopPlaybackRequest) (StopPlaybackResult, error) {
	if req.PlaybackID <= 0 || req.UserID <= 0 || req.ItemID <= 0 {
		return StopPlaybackResult{}, ErrInvalidPlaybackID
	}
	reason, err := NormalizeStopReason(string(req.Reason))
	if err != nil {
		return StopPlaybackResult{}, err
	}
	req.Reason = reason
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	req.Now = now

	// 1. Check in-memory idempotent terminal cache first (sharded by playbackID).
	psh := s.pidShardForPlayback(req.PlaybackID)
	psh.mu.RLock()
	rec, alreadyTerminal := psh.terminalSet[req.PlaybackID]
	psh.mu.RUnlock()
	if alreadyTerminal {
		if rec.UserID != req.UserID || rec.ItemID != req.ItemID || !authSessionMatches(rec.AuthSessionID, req.AuthSessionID) {
			return StopPlaybackResult{}, ErrPlaybackMismatch
		}
		return StopPlaybackResult{State: rec.ResultState, Receipt: rec, Deduplicated: true}, nil
	}

	// 2. Check terminalOp conflict & validate active playback instance under one user shard lock.
	sh := s.activeShardForUser(req.UserID)
	sh.mu.Lock()
	if req.TerminalOpID != "" {
		if existingPID, ok := sh.terminalOps[userOpKey{userID: req.UserID, opID: req.TerminalOpID}]; ok {
			if existingPID != req.PlaybackID {
				sh.mu.Unlock()
				return StopPlaybackResult{}, ErrTerminalOpConflict
			}
		}
	}
	tracked, hadTracked := sh.active[req.PlaybackID]
	if hadTracked {
		if tracked.UserID != req.UserID || tracked.ItemID != req.ItemID || !authSessionMatches(tracked.SessionID, req.AuthSessionID) {
			sh.mu.Unlock()
			return StopPlaybackResult{}, ErrPlaybackMismatch
		}
		if req.IntentRevision > 0 && req.IntentRevision < tracked.IntentRevision {
			sh.mu.Unlock()
			return StopPlaybackResult{}, ErrStaleStop
		}
		if req.PlanRevision > 0 && req.PlanRevision < tracked.PlanRevision {
			sh.mu.Unlock()
			return StopPlaybackResult{}, ErrStaleStop
		}
		if req.EventSeq > 0 && req.EventSeq < tracked.EventSeq {
			sh.mu.Unlock()
			return StopPlaybackResult{}, ErrStaleStop
		}
	}
	uiKey := userItemKey{userID: req.UserID, itemID: req.ItemID}
	activeOwner := sh.activeOwners[uiKey]
	fenced := false
	if hadTracked {
		// Fence delayed ReportPlaybackProgress heartbeats BEFORE releasing sh.mu
		// for the PG round-trip so concurrent heartbeats cannot mutate pendingProgress
		// or the live overlay while StopPlayback is committing.
		sh.markStoppingLocked(req.PlaybackID)
		fenced = true
	}
	sh.mu.Unlock()

	if !hadTracked && s.hasTrackedPlaybackForOtherUser(req.PlaybackID, req.UserID) {
		return StopPlaybackResult{}, ErrPlaybackMismatch
	}

	if !hadTracked {
		// Check PG for cross-restart idempotent stop or post-restart active playback.
		if s.store != nil {
			if st, found, gErr := s.store.Get(ctx, req.UserID, req.ItemID); gErr == nil && found {
				if st.LastPlaybackID == req.PlaybackID {
					rec := TerminalReceipt{
						PlaybackID:        req.PlaybackID,
						UserID:            req.UserID,
						ItemID:            req.ItemID,
						AuthSessionID:     req.AuthSessionID,
						TerminalOpID:      req.TerminalOpID,
						Reason:            StopReason(firstNonEmpty(st.LastStopReason, string(req.Reason))),
						ResultState:       st,
						CommittedAtUnixMS: now.UTC().UnixMilli(),
					}
					s.recordTerminalReceipt(rec)
					return StopPlaybackResult{State: st, Receipt: rec, Deduplicated: true}, nil
				}
				if st.ActivePlaybackID == req.PlaybackID {
					hadTracked = true
					tracked = ActiveStream{
						PlaybackID: req.PlaybackID,
						SessionID:  req.AuthSessionID,
						UserID:     req.UserID,
						ItemID:     req.ItemID,
						PositionMS: st.PositionMS,
						Presented:  true,
					}
					activeOwner = req.PlaybackID
					sh.mu.Lock()
					sh.markStoppingLocked(req.PlaybackID)
					fenced = true
					sh.mu.Unlock()
				}
			}
		}
		if !hadTracked {
			return StopPlaybackResult{}, ErrPlaybackNotFound
		}
	}

	rollbackStopFence := func() {
		if !fenced {
			return
		}
		sh.mu.Lock()
		sh.unmarkStoppingLocked(req.PlaybackID)
		sh.mu.Unlock()
	}

	// Authoritative server duration from admitted stream wins over client duration.
	logicalDur := tracked.LogicalDurationMS
	if logicalDur <= 0 {
		logicalDur = max(req.LogicalDurationMS, 0)
	}
	req.LogicalDurationMS = logicalDur
	if req.AssetID <= 0 {
		req.AssetID = tracked.AssetID
	}

	wasPresented := tracked.Presented
	if req.Presented != nil {
		wasPresented = *req.Presented || tracked.Presented
	}

	superseded := activeOwner > 0 && activeOwner != req.PlaybackID
	effectivePresented := wasPresented && !superseded
	completed := effectivePresented && ShouldAutoComplete(req.Reason, max(req.PositionMS, 0), logicalDur)

	var (
		st           ItemState
		deduplicated bool
	)
	if ss, ok := s.store.(StopStore); ok {
		st, deduplicated, err = ss.CommitPlaybackStop(ctx, req, effectivePresented, completed)
		if err != nil {
			rollbackStopFence()
			return StopPlaybackResult{}, err
		}
	} else {
		st, err = s.commitStopFallback(ctx, req, effectivePresented, completed)
		if err != nil {
			rollbackStopFence()
			return StopPlaybackResult{}, err
		}
	}

	receipt := TerminalReceipt{
		PlaybackID:         req.PlaybackID,
		UserID:             req.UserID,
		ItemID:             req.ItemID,
		AuthSessionID:      req.AuthSessionID,
		AssetID:            req.AssetID,
		TerminalOpID:       req.TerminalOpID,
		EventSeq:           max(req.EventSeq, tracked.EventSeq),
		IntentRevision:     max(req.IntentRevision, tracked.IntentRevision),
		PlanRevision:       max(req.PlanRevision, tracked.PlanRevision),
		Reason:             req.Reason,
		ReportedPositionMS: max(req.PositionMS, 0),
		LogicalDurationMS:  logicalDur,
		Completed:          completed,
		StateMutated:       effectivePresented && !deduplicated,
		ResultState:        st,
		CommittedAtUnixMS:  now.UTC().UnixMilli(),
	}
	// Record terminal receipt while sh.stopping still fences this PlaybackID so
	// IsPlaybackTerminal becomes true with zero gap before the fence clears.
	if deduplicated {
		if existingRec, ok, _ := s.GetTerminalReceipt(ctx, req.PlaybackID); ok {
			receipt = existingRec
		} else {
			s.recordTerminalReceipt(receipt)
		}
	} else {
		s.recordTerminalReceipt(receipt)
	}

	// Remove active stream, purge queued progress deltas, clear the stop fence,
	// and apply final overlay state atomically under one user shard lock.
	stopTS := now.UTC().UnixMilli()
	sh.mu.Lock()
	if fenced {
		sh.unmarkStoppingLocked(req.PlaybackID)
	}
	_, removedActive := s.deleteActiveLocked(sh, req.PlaybackID)
	if sh.activeOwners[uiKey] == req.PlaybackID {
		delete(sh.activeOwners, uiKey)
	}
	supersededDuringStop := sh.activeOwners[uiKey] > 0 && sh.activeOwners[uiKey] != req.PlaybackID
	if cur, ok := sh.pendingProgress[uiKey]; ok && (cur.PlaybackID == req.PlaybackID || (effectivePresented && !supersededDuringStop && cur.LastPlayedUnix <= stopTS)) {
		delete(sh.pendingProgress, uiKey)
	}
	if cur, ok := sh.flushingProgress[uiKey]; ok && (cur.PlaybackID == req.PlaybackID || (effectivePresented && !supersededDuringStop && cur.LastPlayedUnix <= stopTS)) {
		delete(sh.flushingProgress, uiKey)
	}
	if effectivePresented && !supersededDuringStop {
		sh.recordCriticalLocked(uiKey, stopTS)
	}
	if effectivePresented && !deduplicated && !supersededDuringStop {
		s.overlay.applyState(st.UserID, st.ItemID, overlayStateFromItemState(st))
	}
	sh.mu.Unlock()
	if removedActive {
		s.emitLiveSessionChanged()
	}

	if effectivePresented && !deduplicated && !supersededDuringStop {
		s.emitLocalHooks(st)
	}

	return StopPlaybackResult{
		State:        st,
		Receipt:      receipt,
		Deduplicated: deduplicated,
	}, nil
}

func (s *Service) commitStopFallback(ctx context.Context, req StopPlaybackRequest, effectivePresented, completed bool) (ItemState, error) {
	cur, err := s.loadCurrent(ctx, req.UserID, req.ItemID)
	if err != nil {
		return ItemState{}, err
	}
	if !effectivePresented {
		cur.EventUnixMS = req.Now.UTC().UnixMilli()
		cur.TerminalPlaybackID = req.PlaybackID
		return cur, nil
	}
	if completed {
		cur.Watched = true
		cur.PositionMS = 0
		cur.PlayCount++
	} else {
		cur.PositionMS = max(req.PositionMS, 0)
	}
	cur.LastPlayedUnix = req.Now.UTC().UnixMilli()
	cur.EventUnixMS = cur.LastPlayedUnix
	cur.ActivePlaybackID = 0
	cur.LastPlaybackID = req.PlaybackID
	cur.LastStopReason = string(req.Reason)
	cur.TerminalPlaybackID = req.PlaybackID
	if s.store != nil {
		if err := s.store.UpsertBatch(ctx, []ItemState{cur}); err != nil {
			return ItemState{}, err
		}
	}
	return cur, nil
}

// ReleasePlayback drops an unpresented or cancelled playback reservation.
func (s *Service) ReleasePlayback(_ context.Context, playbackID int64) bool {
	if playbackID <= 0 {
		return false
	}
	userID, ok := s.lookupPlaybackUser(playbackID)
	if !ok {
		return false
	}
	sh := s.activeShardForUser(userID)
	sh.mu.Lock()
	stream, existed := s.deleteActiveLocked(sh, playbackID)
	if existed {
		uiKey := userItemKey{userID: stream.UserID, itemID: stream.ItemID}
		if sh.activeOwners[uiKey] == playbackID {
			delete(sh.activeOwners, uiKey)
		}
	}
	sh.mu.Unlock()
	if existed {
		s.emitLiveSessionChanged()
	}
	return existed
}

func (s *Service) ClearPlaybackInstance(ctx context.Context, playbackID int64) bool {
	return s.ReleasePlayback(ctx, playbackID)
}

// ClearActiveStreamsForUserSession removes all active streams bound to
// (userID, authSessionID) inside a single user shard lock, falling back to a
// full-shard scan only when userID <= 0.
func (s *Service) ClearActiveStreamsForUserSession(ctx context.Context, userID, authSessionID int64) int {
	if authSessionID <= 0 {
		return 0
	}
	if userID <= 0 {
		return s.ClearActiveStreamsByAuthSession(ctx, authSessionID)
	}
	sh := s.activeShardForUser(userID)
	sh.mu.Lock()
	var ids []int64
	for id := range sh.userActive[userID] {
		if st, ok := sh.active[id]; ok && st.SessionID == authSessionID {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		st, ok := s.deleteActiveLocked(sh, id)
		if ok && st.PlaybackID > 0 {
			uiKey := userItemKey{userID: st.UserID, itemID: st.ItemID}
			if sh.activeOwners[uiKey] == st.PlaybackID {
				delete(sh.activeOwners, uiKey)
			}
		}
	}
	sh.mu.Unlock()
	if len(ids) > 0 {
		s.emitLiveSessionChanged()
	}
	return len(ids)
}

func (s *Service) ClearActiveStreamsByAuthSession(_ context.Context, authSessionID int64) int {
	if authSessionID <= 0 {
		return 0
	}
	totalRemoved := 0
	for i := range s.activeShards {
		sh := &s.activeShards[i]
		sh.mu.Lock()
		var ids []int64
		for id, st := range sh.active {
			if st.SessionID == authSessionID {
				ids = append(ids, id)
			}
		}
		for _, id := range ids {
			st, ok := s.deleteActiveLocked(sh, id)
			if ok && st.PlaybackID > 0 {
				uiKey := userItemKey{userID: st.UserID, itemID: st.ItemID}
				if sh.activeOwners[uiKey] == st.PlaybackID {
					delete(sh.activeOwners, uiKey)
				}
			}
		}
		sh.mu.Unlock()
		totalRemoved += len(ids)
	}
	if totalRemoved > 0 {
		s.emitLiveSessionChanged()
	}
	return totalRemoved
}

func (s *Service) GetPlaybackInstance(playbackID int64, now time.Time) (ActiveStream, bool) {
	if playbackID <= 0 {
		return ActiveStream{}, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	userID, ok := s.lookupPlaybackUser(playbackID)
	if !ok {
		return ActiveStream{}, false
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	sh := s.activeShardForUser(userID)
	sh.mu.RLock()
	st, ok := sh.active[playbackID]
	sh.mu.RUnlock()
	if !ok || st.UpdatedAt < cutoff {
		return ActiveStream{}, false
	}
	return st, true
}

func (s *Service) HasActivePlayback(playbackID int64, now time.Time) bool {
	_, ok := s.GetPlaybackInstance(playbackID, now)
	return ok
}

func (s *Service) IsPlaybackTerminal(playbackID int64) bool {
	if playbackID <= 0 {
		return false
	}
	psh := s.pidShardForPlayback(playbackID)
	psh.mu.RLock()
	_, ok := psh.terminalSet[playbackID]
	psh.mu.RUnlock()
	return ok
}

func (s *Service) GetTerminalReceipt(_ context.Context, playbackID int64) (TerminalReceipt, bool, error) {
	if playbackID <= 0 {
		return TerminalReceipt{}, false, nil
	}
	psh := s.pidShardForPlayback(playbackID)
	psh.mu.RLock()
	rec, ok := psh.terminalSet[playbackID]
	psh.mu.RUnlock()
	return rec, ok, nil
}

func (s *Service) ActiveStreamsForUser(userID int64, now time.Time) []ActiveStream {
	if userID <= 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	sh := s.activeShardForUser(userID)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	keys := sh.userActive[userID]
	if len(keys) == 0 {
		return nil
	}
	out := make([]ActiveStream, 0, len(keys))
	for k := range keys {
		if st, ok := sh.active[k]; ok && st.UpdatedAt >= cutoff {
			out = append(out, st)
		}
	}
	return out
}

// SetWatched synchronously persists a manual watched/unwatched toggle.
func (s *Service) SetWatched(ctx context.Context, userID, itemID int64, watched bool, now time.Time) (ItemState, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var (
		st  ItemState
		err error
	)
	if fs, ok := s.store.(FieldUpdateStore); ok {
		st, err = fs.SetWatchedState(ctx, userID, itemID, watched, now)
		if err != nil {
			return ItemState{}, err
		}
	} else {
		cur, loadErr := s.loadCurrent(ctx, userID, itemID)
		if loadErr != nil {
			return ItemState{}, loadErr
		}
		cur.Watched = watched
		if watched {
			cur.PositionMS = 0
			if cur.PlayCount < 1 {
				cur.PlayCount = 1
			}
			cur.LastPlayedUnix = now.UTC().UnixMilli()
		}
		cur.EventUnixMS = now.UTC().UnixMilli()
		if s.store != nil {
			if err := s.store.UpsertBatch(ctx, []ItemState{cur}); err != nil {
				return ItemState{}, err
			}
		}
		st = cur
	}

	uiKey := userItemKey{userID: userID, itemID: itemID}
	sh := s.activeShardForUser(userID)
	sh.mu.Lock()
	if watched {
		delete(sh.pendingProgress, uiKey)
		delete(sh.flushingProgress, uiKey)
		sh.recordCriticalLocked(uiKey, now.UTC().UnixMilli())
	}
	s.overlay.applyState(st.UserID, st.ItemID, overlayStateFromItemState(st))
	sh.mu.Unlock()
	s.emitLocalHooks(st)
	return st, nil
}

// SetFavorite synchronously persists a favorite toggle.
func (s *Service) SetFavorite(ctx context.Context, userID, itemID int64, favorite bool) (ItemState, error) {
	now := time.Now().UTC()
	var (
		st  ItemState
		err error
	)
	if fs, ok := s.store.(FieldUpdateStore); ok {
		st, err = fs.SetFavoriteState(ctx, userID, itemID, favorite, now)
		if err != nil {
			return ItemState{}, err
		}
	} else {
		cur, loadErr := s.loadCurrent(ctx, userID, itemID)
		if loadErr != nil {
			return ItemState{}, loadErr
		}
		cur.Favorite = favorite
		cur.EventUnixMS = now.UnixMilli()
		if s.store != nil {
			if err := s.store.UpsertBatch(ctx, []ItemState{cur}); err != nil {
				return ItemState{}, err
			}
		}
		st = cur
	}

	uiKey := userItemKey{userID: userID, itemID: itemID}
	sh := s.activeShardForUser(userID)
	sh.mu.RLock()
	critTS := sh.lastCritical[uiKey]
	var liveDelta ProgressDelta
	var hasLiveDelta bool
	if pending, ok := sh.pendingProgress[uiKey]; ok && pending.LastPlayedUnix > critTS {
		liveDelta = pending
		hasLiveDelta = true
	}
	if flushing, ok := sh.flushingProgress[uiKey]; ok && flushing.LastPlayedUnix > critTS &&
		(!hasLiveDelta || flushing.LastPlayedUnix > liveDelta.LastPlayedUnix) {
		liveDelta = flushing
		hasLiveDelta = true
	}
	sh.mu.RUnlock()

	if hasLiveDelta && liveDelta.LastPlayedUnix >= st.LastPlayedUnix {
		st.PositionMS = liveDelta.PositionMS
		st.LastPlayedUnix = liveDelta.LastPlayedUnix
	} else if ov, ok := s.overlay.lookup(userID, itemID); ok && ov.State.LastPlayedUnix > st.LastPlayedUnix && ov.State.LastPlayedUnix > critTS {
		if !(ov.ProgressOnly && st.Watched) {
			st.PositionMS = ov.State.PositionMS
			st.LastPlayedUnix = ov.State.LastPlayedUnix
		}
	}

	s.overlay.applyState(st.UserID, st.ItemID, overlayStateFromItemState(st))
	s.emitLocalHooks(st)
	return st, nil
}

func (s *Service) ActiveStreams(now time.Time) []ActiveStream {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	var out []ActiveStream
	for i := range s.activeShards {
		sh := &s.activeShards[i]
		sh.mu.RLock()
		for _, st := range sh.active {
			if st.UpdatedAt >= cutoff {
				out = append(out, st)
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

// CountActiveStreamsByTier counts non-expired active streams grouped by
// delivery tier without allocating or copying ActiveStream slices.
func (s *Service) CountActiveStreamsByTier(now time.Time) (total int, byTier map[string]int) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	byTier = make(map[string]int, 4)
	for i := range s.activeShards {
		sh := &s.activeShards[i]
		sh.mu.RLock()
		for _, st := range sh.active {
			if st.UpdatedAt < cutoff {
				continue
			}
			total++
			tier := strings.TrimSpace(st.Tier)
			if tier == "" {
				tier = "unknown"
			}
			byTier[tier]++
		}
		sh.mu.RUnlock()
	}
	return total, byTier
}

func (s *Service) ActiveCountForUser(userID int64, now time.Time) int {
	if userID <= 0 {
		return 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	sh := s.activeShardForUser(userID)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	count := 0
	for k := range sh.userActive[userID] {
		if st, ok := sh.active[k]; ok && st.UpdatedAt >= cutoff {
			count++
		}
	}
	return count
}

func (s *Service) ClearActiveStream(ctx context.Context, playbackID int64) bool {
	return s.ReleasePlayback(ctx, playbackID)
}

// Flush persists all coalesced in-memory progress deltas to PostgreSQL in a
// single bulk UNNEST batch. On error, unpersisted deltas are re-queued unless
// superseded by a newer observation.
func (s *Service) Flush(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	s.flushMu.Lock()
	deltas := s.detachPendingProgress()
	if len(deltas) == 0 {
		s.flushMu.Unlock()
		return nil
	}

	var err error
	if ps, ok := s.store.(ProgressStore); ok {
		err = ps.UpsertProgressBatch(ctx, deltas)
	} else {
		states := make([]ItemState, 0, len(deltas))
		for _, d := range deltas {
			cur, loadErr := s.loadCurrent(ctx, d.UserID, d.ItemID)
			if loadErr != nil {
				err = loadErr
				break
			}
			cur.PositionMS = d.PositionMS
			cur.LastPlayedUnix = d.LastPlayedUnix
			cur.ActivePlaybackID = d.PlaybackID
			states = append(states, cur)
		}
		if err == nil {
			err = s.store.UpsertBatch(ctx, states)
		}
	}
	if err != nil {
		s.requeueProgress(deltas)
		s.clearFlushingProgress(deltas)
		s.flushMu.Unlock()
		return err
	}
	s.clearFlushingProgress(deltas)
	s.flushMu.Unlock()

	// Keep flushed progress entries in the bounded TTL/LRU overlay so concurrent
	// catalog reads whose PG MVCC snapshot predated this flush still observe
	// Read-Your-Writes without a snapshot-vs-eviction race, and notify listeners
	// so Home caches refresh abandoned playback positions.
	s.emitProgressFlushed(uniqueDeltaUserIDs(deltas))
	return nil
}

func (s *Service) enqueueProgressDeltaLocked(sh *activeShard, uiKey userItemKey, delta ProgressDelta) bool {
	if ts, ok := sh.lastCritical[uiKey]; ok && delta.LastPlayedUnix <= ts {
		return false
	}
	if prev, ok := sh.pendingProgress[uiKey]; ok && delta.PlaybackID == prev.PlaybackID && delta.EventSeq > 0 && delta.EventSeq < prev.EventSeq {
		return false
	}
	if sh.pendingProgress == nil {
		sh.pendingProgress = make(map[userItemKey]ProgressDelta)
	}
	sh.pendingProgress[uiKey] = delta
	return true
}

func (s *Service) detachPendingProgress() []ProgressDelta {
	var out []ProgressDelta
	for i := range s.activeShards {
		sh := &s.activeShards[i]
		sh.mu.Lock()
		if len(sh.pendingProgress) > 0 {
			if sh.flushingProgress == nil {
				sh.flushingProgress = make(map[userItemKey]ProgressDelta, len(sh.pendingProgress))
			}
			for k, d := range sh.pendingProgress {
				out = append(out, d)
				sh.flushingProgress[k] = d
			}
			clear(sh.pendingProgress)
		}
		sh.mu.Unlock()
	}
	return out
}

func (s *Service) clearFlushingProgress(deltas []ProgressDelta) {
	for _, d := range deltas {
		k := userItemKey{userID: d.UserID, itemID: d.ItemID}
		sh := s.activeShardForUser(d.UserID)
		sh.mu.Lock()
		if cur, ok := sh.flushingProgress[k]; ok && cur.PlaybackID == d.PlaybackID && cur.LastPlayedUnix == d.LastPlayedUnix && cur.EventSeq == d.EventSeq {
			delete(sh.flushingProgress, k)
		}
		sh.mu.Unlock()
	}
}

func (s *Service) requeueProgress(deltas []ProgressDelta) {
	for _, d := range deltas {
		if d.PlaybackID > 0 && s.IsPlaybackTerminal(d.PlaybackID) {
			continue
		}
		k := userItemKey{userID: d.UserID, itemID: d.ItemID}
		sh := s.activeShardForUser(d.UserID)
		sh.mu.Lock()
		if d.PlaybackID > 0 && sh.stopping[d.PlaybackID] > 0 {
			sh.mu.Unlock()
			continue
		}
		if ts, ok := sh.lastCritical[k]; ok && d.LastPlayedUnix <= ts {
			sh.mu.Unlock()
			continue
		}
		if cur, exists := sh.pendingProgress[k]; exists {
			if cur.LastPlayedUnix > d.LastPlayedUnix || (cur.PlaybackID == d.PlaybackID && cur.EventSeq > d.EventSeq) {
				sh.mu.Unlock()
				continue
			}
		}
		if sh.pendingProgress == nil {
			sh.pendingProgress = make(map[userItemKey]ProgressDelta)
		}
		sh.pendingProgress[k] = d
		sh.mu.Unlock()
	}
}

func (s *Service) recordTerminalReceipt(rec TerminalReceipt) {
	var evictedOp userOpKey
	var evictedPID int64

	psh := s.pidShardForPlayback(rec.PlaybackID)
	psh.mu.Lock()
	if psh.terminalSet == nil {
		psh.terminalSet = make(map[int64]TerminalReceipt)
	}
	if _, exists := psh.terminalSet[rec.PlaybackID]; !exists {
		if oldest, evicted := psh.terminalRing.push(rec.PlaybackID); evicted {
			if oldRec, ok := psh.terminalSet[oldest]; ok {
				delete(psh.terminalSet, oldest)
				if oldRec.TerminalOpID != "" {
					evictedOp = userOpKey{userID: oldRec.UserID, opID: oldRec.TerminalOpID}
					evictedPID = oldest
				}
			}
		}
	}
	psh.terminalSet[rec.PlaybackID] = rec
	psh.mu.Unlock()

	if rec.TerminalOpID != "" {
		sh := s.activeShardForUser(rec.UserID)
		sh.mu.Lock()
		if sh.terminalOps == nil {
			sh.terminalOps = make(map[userOpKey]int64)
		}
		sh.terminalOps[userOpKey{userID: rec.UserID, opID: rec.TerminalOpID}] = rec.PlaybackID
		sh.mu.Unlock()
	}
	if evictedOp.opID != "" {
		sh := s.activeShardForUser(evictedOp.userID)
		sh.mu.Lock()
		if curPID, ok := sh.terminalOps[evictedOp]; ok && curPID == evictedPID {
			delete(sh.terminalOps, evictedOp)
		}
		sh.mu.Unlock()
	}
}

func (s *Service) pendingProgressCount() int {
	total := 0
	for i := range s.activeShards {
		sh := &s.activeShards[i]
		sh.mu.RLock()
		total += len(sh.pendingProgress)
		sh.mu.RUnlock()
	}
	return total
}

func (s *Service) terminalOpsCount() int {
	total := 0
	for i := range s.activeShards {
		sh := &s.activeShards[i]
		sh.mu.RLock()
		total += len(sh.terminalOps)
		sh.mu.RUnlock()
	}
	return total
}

func (s *Service) nextOwnerVersionLocked(_ *activeShard, _ userItemKey) int64 {
	return s.ownerSeq.Add(1)
}

func (s *Service) claimPlaybackIDLocked(playbackID, userID int64) (int64, bool) {
	if playbackID <= 0 || userID <= 0 {
		return 0, true
	}
	psh := s.pidShardForPlayback(playbackID)
	psh.mu.Lock()
	if existingUID, exists := psh.users[playbackID]; exists && existingUID != userID {
		psh.mu.Unlock()
		return existingUID, false
	}
	if psh.users == nil {
		psh.users = make(map[int64]int64)
	}
	psh.users[playbackID] = userID
	psh.mu.Unlock()
	return 0, true
}

func (s *Service) putActiveEntryLocked(sh *activeShard, playbackID int64, stream ActiveStream) {
	if prev, ok := sh.active[playbackID]; ok && prev.UserID != stream.UserID {
		if set := sh.userActive[prev.UserID]; set != nil {
			delete(set, playbackID)
			if len(set) == 0 {
				delete(sh.userActive, prev.UserID)
			}
		}
	}
	if sh.active == nil {
		sh.active = make(map[int64]ActiveStream)
	}
	sh.active[playbackID] = stream
	if stream.UserID > 0 {
		if sh.missCache != nil {
			delete(sh.missCache, userPlaybackKey{userID: stream.UserID, playbackID: playbackID})
		}
		if sh.userActive == nil {
			sh.userActive = make(map[int64]map[int64]struct{})
		}
		set := sh.userActive[stream.UserID]
		if set == nil {
			set = make(map[int64]struct{})
			sh.userActive[stream.UserID] = set
		}
		set[playbackID] = struct{}{}
	}
}

func (s *Service) setActiveLocked(sh *activeShard, playbackID int64, stream ActiveStream) {
	s.putActiveEntryLocked(sh, playbackID, stream)
	if stream.UserID > 0 {
		psh := s.pidShardForPlayback(playbackID)
		psh.mu.Lock()
		if psh.users == nil {
			psh.users = make(map[int64]int64)
		}
		psh.users[playbackID] = stream.UserID
		psh.mu.Unlock()
	}
}

func (s *Service) evictActiveEntryLocked(sh *activeShard, playbackID int64) bool {
	st, ok := s.deleteActiveLocked(sh, playbackID)
	if !ok {
		return false
	}
	if st.PlaybackID > 0 {
		uiKey := userItemKey{userID: st.UserID, itemID: st.ItemID}
		if sh.activeOwners[uiKey] == st.PlaybackID {
			delete(sh.activeOwners, uiKey)
		}
	}
	return true
}

func (s *Service) evictExpiredPlayback(playbackID, ownerUID int64, now time.Time) bool {
	if playbackID <= 0 || ownerUID <= 0 {
		return false
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	otherSh := s.activeShardForUser(ownerUID)
	otherSh.mu.Lock()
	st, ok := otherSh.active[playbackID]
	if ok {
		if st.UserID != ownerUID || st.UpdatedAt >= cutoff {
			otherSh.mu.Unlock()
			return false
		}
		s.evictActiveEntryLocked(otherSh, playbackID)
		otherSh.mu.Unlock()
		s.emitLiveSessionChanged()
		return true
	}
	psh := s.pidShardForPlayback(playbackID)
	psh.mu.Lock()
	if psh.users[playbackID] == ownerUID {
		delete(psh.users, playbackID)
	}
	psh.mu.Unlock()
	otherSh.mu.Unlock()
	return false
}

func (s *Service) deleteActiveLocked(sh *activeShard, playbackID int64) (ActiveStream, bool) {
	st, ok := sh.active[playbackID]
	if !ok {
		return ActiveStream{}, false
	}
	delete(sh.active, playbackID)
	if set := sh.userActive[st.UserID]; set != nil {
		delete(set, playbackID)
		if len(set) == 0 {
			delete(sh.userActive, st.UserID)
		}
	}
	psh := s.pidShardForPlayback(playbackID)
	psh.mu.Lock()
	if psh.users[playbackID] == st.UserID {
		delete(psh.users, playbackID)
	}
	psh.mu.Unlock()
	return st, true
}

func (s *Service) pruneUserActiveLocked(sh *activeShard, userID int64, now time.Time) bool {
	keys := sh.userActive[userID]
	if len(keys) == 0 {
		return false
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	var expired []int64
	for id := range keys {
		if st, ok := sh.active[id]; !ok || st.UpdatedAt < cutoff {
			expired = append(expired, id)
		}
	}
	for _, id := range expired {
		st, ok := s.deleteActiveLocked(sh, id)
		if ok && st.PlaybackID > 0 {
			uiKey := userItemKey{userID: st.UserID, itemID: st.ItemID}
			if sh.activeOwners[uiKey] == st.PlaybackID {
				delete(sh.activeOwners, uiKey)
			}
		}
	}
	return len(expired) > 0
}

func (s *Service) pruneActive(now time.Time) {
	pruned := false
	for i := range s.activeShards {
		sh := &s.activeShards[i]
		sh.mu.Lock()
		if s.pruneShardLocked(sh, now) {
			pruned = true
		}
		sh.mu.Unlock()
	}
	if pruned {
		s.emitLiveSessionChanged()
	}
}

func (s *Service) pruneShardLocked(sh *activeShard, now time.Time) bool {
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	var expired []int64
	for id, st := range sh.active {
		if st.UpdatedAt < cutoff {
			expired = append(expired, id)
		}
	}
	for _, id := range expired {
		st, ok := s.deleteActiveLocked(sh, id)
		if ok && st.PlaybackID > 0 {
			uiKey := userItemKey{userID: st.UserID, itemID: st.ItemID}
			if sh.activeOwners[uiKey] == st.PlaybackID {
				delete(sh.activeOwners, uiKey)
			}
		}
	}
	perShardMaxOps := max(1, maxTrackedTerminal/activeShardCount)
	if len(sh.createOps) > perShardMaxOps {
		for opKey, pid := range sh.createOps {
			if _, live := sh.active[pid]; !live {
				delete(sh.createOps, opKey)
			}
		}
	}
	return len(expired) > 0
}

func (s *Service) loadCurrent(ctx context.Context, userID, itemID int64) (ItemState, error) {
	if s.store != nil {
		st, ok, err := s.store.Get(ctx, userID, itemID)
		if err != nil {
			return ItemState{}, err
		}
		if ok {
			return st, nil
		}
	}
	return ItemState{UserID: userID, ItemID: itemID}, nil
}

func (s *Service) emitLiveSessionChanged() {
	p := s.liveSessionHooks.Load()
	if p == nil {
		return
	}
	for _, fn := range *p {
		fn()
	}
}

func (s *Service) emitLocalHooks(st ItemState) {
	p := s.hooks.Load()
	if p == nil {
		return
	}
	for _, fn := range *p {
		fn(st)
	}
}

func (s *Service) emitProgressHooks(delta ProgressDelta) {
	if p := s.progressHooks.Load(); p != nil && len(*p) > 0 {
		for _, fn := range *p {
			fn(delta)
		}
		return
	}
	if p := s.hooks.Load(); p != nil && len(*p) > 0 {
		partial := ItemState{
			UserID:          delta.UserID,
			ItemID:          delta.ItemID,
			PositionMS:      delta.PositionMS,
			LastPlayedUnix:  delta.LastPlayedUnix,
			PartialProgress: true,
		}
		for _, fn := range *p {
			fn(partial)
		}
	}
}

func (s *Service) emitProgressFlushed(userIDs []int64) {
	if len(userIDs) == 0 {
		return
	}
	p := s.flushedHooks.Load()
	if p == nil || len(*p) == 0 {
		return
	}
	for _, fn := range *p {
		fn(userIDs)
	}
}

func uniqueDeltaUserIDs(deltas []ProgressDelta) []int64 {
	if len(deltas) == 0 {
		return nil
	}
	if len(deltas) == 1 {
		if deltas[0].UserID > 0 {
			return []int64{deltas[0].UserID}
		}
		return nil
	}
	seen := make(map[int64]struct{}, len(deltas))
	out := make([]int64, 0, len(deltas))
	for _, d := range deltas {
		if d.UserID <= 0 {
			continue
		}
		if _, dup := seen[d.UserID]; dup {
			continue
		}
		seen[d.UserID] = struct{}{}
		out = append(out, d.UserID)
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
