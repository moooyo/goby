package playstate

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultFlushInterval = 15 * time.Second
	defaultActiveTTL     = 90 * time.Second
	maxTrackedTerminal   = 65536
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
	_ Store            = (*MemoryStore)(nil)
	_ ProgressStore    = (*MemoryStore)(nil)
	_ FieldUpdateStore = (*MemoryStore)(nil)
	_ StopStore        = (*MemoryStore)(nil)
)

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

// Service coordinates single-instance in-memory active playback streams,
// coalesced bulk PostgreSQL progress flushes, and synchronous terminal stops.
type Service struct {
	store   Store
	cfg     Config
	overlay *liveOverlay

	activeMu       sync.RWMutex
	active         map[int64]ActiveStream
	userActive     map[int64]map[int64]struct{}
	createOps      map[userOpKey]int64     // (userID, createOpID) -> playbackID
	activeOwners   map[userItemKey]int64   // (userID, itemID) -> latest presenting playbackID
	ownerVersions  map[userItemKey]int64   // (userID, itemID) -> monotonic local version
	ownerSeq       atomic.Int64

	pendingMu       sync.Mutex
	pendingProgress map[userItemKey]ProgressDelta
	lastCritical    map[userItemKey]int64
	terminalOrder   []int64
	terminalSet     map[int64]TerminalReceipt
	terminalOps     map[userOpKey]int64 // (userID, terminalOpID) -> playbackID

	hooksMu          sync.RWMutex
	hooks            []DeltaHook
	progressHooks    []ProgressDeltaHook
	liveSessionHooks []func()

	cancel context.CancelFunc
	wg     sync.WaitGroup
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
	return &Service{
		store:           store,
		cfg:             cfg,
		overlay:         newLiveOverlay(cfg.MaxCachedUsers, cfg.OverlayTTL, cfg.Now),
		active:          make(map[int64]ActiveStream),
		userActive:      make(map[int64]map[int64]struct{}),
		createOps:       make(map[userOpKey]int64),
		activeOwners:    make(map[userItemKey]int64),
		ownerVersions:   make(map[userItemKey]int64),
		pendingProgress: make(map[userItemKey]ProgressDelta),
		lastCritical:    make(map[userItemKey]int64),
		terminalSet:     make(map[int64]TerminalReceipt),
		terminalOps:     make(map[userOpKey]int64),
	}
}

func (s *Service) OnDelta(hook DeltaHook) {
	if s == nil || hook == nil {
		return
	}
	s.hooksMu.Lock()
	s.hooks = append(s.hooks, hook)
	s.hooksMu.Unlock()
}

func (s *Service) OnProgressDelta(hook ProgressDeltaHook) {
	if s == nil || hook == nil {
		return
	}
	s.hooksMu.Lock()
	s.progressHooks = append(s.progressHooks, hook)
	s.hooksMu.Unlock()
}

// OnLiveSessionChanged registers a callback invoked whenever the set or
// presentation state of active playback streams changes.
func (s *Service) OnLiveSessionChanged(fn func()) {
	if s == nil || fn == nil {
		return
	}
	s.hooksMu.Lock()
	s.liveSessionHooks = append(s.liveSessionHooks, fn)
	s.hooksMu.Unlock()
}

// Start launches the coalesced progress flusher, async container rollups,
// playback_events telemetry batcher, and daily retention pruning loop.
func (s *Service) Start(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel

	if tb, ok := s.store.(TelemetryBatcher); ok {
		tb.StartTelemetry(runCtx)
	}
	if ar, ok := s.store.(asyncRollupStore); ok {
		ar.StartAsyncRollups(runCtx)
	}

	s.wg.Add(1)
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

	s.wg.Add(1)
	go s.runRetentionLoop(runCtx)
}

// Stop stops background loops and synchronously flushes all dirty in-memory
// playstate rows, async container rollups, and telemetry events to PostgreSQL.
func (s *Service) Stop() {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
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

	s.activeMu.Lock()
	defer s.activeMu.Unlock()

	if s.pruneActiveLocked(now) {
		liveChanged = true
	}

	// 1. Explicit renegotiation of an existing active playback instance.
	if req.Renegotiate {
		if req.PlaybackID <= 0 {
			return AdmitPlaybackResult{}, ErrInvalidPlaybackID
		}
		cur, exists := s.active[req.PlaybackID]
		if !exists {
			return AdmitPlaybackResult{}, ErrPlaybackNotFound
		}
		if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
			return AdmitPlaybackResult{}, ErrPlaybackMismatch
		}
		if req.IntentRevision > 0 && req.IntentRevision < cur.IntentRevision {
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
		s.setActiveLocked(req.PlaybackID, cur)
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

	// 2. CreateOpID deduplication so client retries do not consume an extra slot.
	if req.CreateOpID != "" {
		if existingID, ok := s.createOps[userOpKey{userID: req.UserID, opID: req.CreateOpID}]; ok {
			if cur, live := s.active[existingID]; live && cur.UserID == req.UserID && cur.ItemID == req.ItemID {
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

	// 3. Pre-minted PlaybackID deduplication.
	if req.PlaybackID > 0 {
		if cur, live := s.active[req.PlaybackID]; live {
			if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
				return AdmitPlaybackResult{}, ErrPlaybackMismatch
			}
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

	// 4. Enforce per-user MaxActiveSessions cap in memory.
	if req.MaxActiveSessions > 0 && len(s.userActive[req.UserID]) >= req.MaxActiveSessions {
		return AdmitPlaybackResult{}, ErrConcurrencyLimit
	}

	playbackID := req.PlaybackID
	if playbackID <= 0 {
		var err error
		playbackID, err = NewPlaybackID()
		if err != nil {
			return AdmitPlaybackResult{}, err
		}
	}
	intentRev := max(req.IntentRevision, 1)
	planRev := max(req.PlanRevision, 1)
	ownerVer := s.nextOwnerVersionLocked(userItemKey{userID: req.UserID, itemID: req.ItemID})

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
	s.setActiveLocked(playbackID, stream)
	liveChanged = true
	if req.CreateOpID != "" {
		s.createOps[userOpKey{userID: req.UserID, opID: req.CreateOpID}] = playbackID
	}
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

	s.activeMu.Lock()
	defer s.activeMu.Unlock()

	cur, exists := s.active[req.PlaybackID]
	if !exists {
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectUnknownPlayback}, ErrPlaybackNotFound
	}
	if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectPrincipalMismatch}, ErrPlaybackMismatch
	}
	if req.IntentRevision > 0 && req.IntentRevision < cur.IntentRevision {
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectStaleIntent}, nil
	}
	if req.PlanRevision > 0 && req.PlanRevision < cur.PlanRevision {
		return ConfirmPresentedResult{PlaybackID: req.PlaybackID, RejectReason: RejectStalePlan}, nil
	}

	uiKey := userItemKey{userID: req.UserID, itemID: req.ItemID}
	if !cur.Presented || s.activeOwners[uiKey] != req.PlaybackID {
		cur.OwnerVersion = s.nextOwnerVersionLocked(uiKey)
		s.activeOwners[uiKey] = req.PlaybackID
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
	s.setActiveLocked(req.PlaybackID, cur)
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

	s.activeMu.RLock()
	cur, exists := s.active[req.PlaybackID]
	s.activeMu.RUnlock()

	if !exists && s.store != nil {
		// Check PG only on memory miss (e.g. post-restart heartbeat resume or replay).
		if st, found, err := s.store.Get(ctx, req.UserID, req.ItemID); err == nil && found {
			if st.LastPlaybackID == req.PlaybackID {
				return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectPostTerminal}
			}
			if st.ActivePlaybackID == req.PlaybackID {
				cur = ActiveStream{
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
				s.activeMu.Lock()
				cur.OwnerVersion = s.nextOwnerVersionLocked(userItemKey{userID: req.UserID, itemID: req.ItemID})
				s.activeOwners[userItemKey{userID: req.UserID, itemID: req.ItemID}] = req.PlaybackID
				s.setActiveLocked(req.PlaybackID, cur)
				s.activeMu.Unlock()
				s.emitLiveSessionChanged()
				exists = true
			}
		}
	}
	if !exists {
		return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectUnknownPlayback}
	}

	s.activeMu.Lock()
	cur, exists = s.active[req.PlaybackID]
	if !exists {
		s.activeMu.Unlock()
		return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectUnknownPlayback}
	}
	if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
		s.activeMu.Unlock()
		return ProgressResult{PlaybackID: req.PlaybackID, RejectReason: RejectPrincipalMismatch}
	}
	if req.IntentRevision > 0 && req.IntentRevision < cur.IntentRevision {
		s.activeMu.Unlock()
		return ProgressResult{PlaybackID: req.PlaybackID, EventSeq: cur.EventSeq, IntentRevision: cur.IntentRevision, RejectReason: RejectStaleIntent}
	}
	if req.PlanRevision > 0 && req.PlanRevision < cur.PlanRevision {
		s.activeMu.Unlock()
		return ProgressResult{PlaybackID: req.PlaybackID, EventSeq: cur.EventSeq, IntentRevision: cur.IntentRevision, RejectReason: RejectStalePlan}
	}
	if req.EventSeq > 0 && req.EventSeq <= cur.EventSeq {
		s.activeMu.Unlock()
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
	cur.Paused = req.Paused || req.State == PlaybackStatePaused
	cur.State = NormalizePlaybackState(req.State, cur.Paused)
	cur.PositionMS = max(req.PositionMS, 0)
	cur.UpdatedAt = now.UTC().Unix()

	uiKey := userItemKey{userID: req.UserID, itemID: req.ItemID}
	newlyPresented := req.Presented && !cur.Presented
	if newlyPresented {
		cur.Presented = true
		cur.OwnerVersion = s.nextOwnerVersionLocked(uiKey)
		s.activeOwners[uiKey] = req.PlaybackID
	} else if cur.Presented && s.activeOwners[uiKey] == 0 {
		s.activeOwners[uiKey] = req.PlaybackID
	}
	activeOwner := s.activeOwners[uiKey]
	superseded := cur.Presented && activeOwner > 0 && activeOwner != req.PlaybackID
	s.setActiveLocked(req.PlaybackID, cur)
	s.activeMu.Unlock()

	// Only a presented, non-superseded playback instance mutates resume progress.
	if cur.Presented && !superseded {
		delta := ProgressDelta{
			UserID:         req.UserID,
			ItemID:         req.ItemID,
			PlaybackID:     req.PlaybackID,
			EventSeq:       cur.EventSeq,
			PositionMS:     cur.PositionMS,
			LastPlayedUnix: now.UTC().UnixMilli(),
		}
		if s.enqueueProgressDelta(delta) {
			s.overlay.applyProgress(delta.UserID, delta.ItemID, delta.PositionMS, delta.LastPlayedUnix)
			s.emitProgressHooks(delta)
		}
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

	// 1. Check in-memory idempotent terminal cache first.
	s.pendingMu.Lock()
	if rec, ok := s.terminalSet[req.PlaybackID]; ok {
		s.pendingMu.Unlock()
		if rec.UserID != req.UserID || rec.ItemID != req.ItemID || !authSessionMatches(rec.AuthSessionID, req.AuthSessionID) {
			return StopPlaybackResult{}, ErrPlaybackMismatch
		}
		return StopPlaybackResult{State: rec.ResultState, Receipt: rec, Deduplicated: true}, nil
	}
	if req.TerminalOpID != "" {
		if existingPID, ok := s.terminalOps[userOpKey{userID: req.UserID, opID: req.TerminalOpID}]; ok {
			if existingPID != req.PlaybackID {
				s.pendingMu.Unlock()
				return StopPlaybackResult{}, ErrTerminalOpConflict
			}
		}
	}
	s.pendingMu.Unlock()

	// 2. Lookup & validate active playback instance in memory.
	s.activeMu.Lock()
	tracked, hadTracked := s.active[req.PlaybackID]
	if hadTracked {
		if tracked.UserID != req.UserID || tracked.ItemID != req.ItemID || !authSessionMatches(tracked.SessionID, req.AuthSessionID) {
			s.activeMu.Unlock()
			return StopPlaybackResult{}, ErrPlaybackMismatch
		}
		if req.IntentRevision > 0 && req.IntentRevision < tracked.IntentRevision {
			s.activeMu.Unlock()
			return StopPlaybackResult{}, ErrStaleStop
		}
		if req.PlanRevision > 0 && req.PlanRevision < tracked.PlanRevision {
			s.activeMu.Unlock()
			return StopPlaybackResult{}, ErrStaleStop
		}
		if req.EventSeq > 0 && req.EventSeq < tracked.EventSeq {
			s.activeMu.Unlock()
			return StopPlaybackResult{}, ErrStaleStop
		}
	}
	uiKey := userItemKey{userID: req.UserID, itemID: req.ItemID}
	activeOwner := s.activeOwners[uiKey]
	s.activeMu.Unlock()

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
				}
			}
		}
		if !hadTracked {
			return StopPlaybackResult{}, ErrPlaybackNotFound
		}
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
			return StopPlaybackResult{}, err
		}
	} else {
		st, err = s.commitStopFallback(ctx, req, effectivePresented, completed)
		if err != nil {
			return StopPlaybackResult{}, err
		}
	}

	// Remove active stream and purge any queued progress delta for this playback.
	s.activeMu.Lock()
	_, removedActive := s.deleteActiveLocked(req.PlaybackID)
	if s.activeOwners[uiKey] == req.PlaybackID {
		delete(s.activeOwners, uiKey)
	}
	s.activeMu.Unlock()
	if removedActive {
		s.emitLiveSessionChanged()
	}

	s.pendingMu.Lock()
	if cur, ok := s.pendingProgress[uiKey]; ok && (cur.PlaybackID == req.PlaybackID || effectivePresented) {
		delete(s.pendingProgress, uiKey)
	}
	if effectivePresented {
		s.lastCritical[uiKey] = now.UTC().UnixMilli()
	}
	s.pendingMu.Unlock()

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
	s.recordTerminalReceipt(receipt)

	if effectivePresented && !deduplicated {
		s.overlay.applyState(st.UserID, st.ItemID, overlayStateFromItemState(st))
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
	s.activeMu.Lock()
	stream, existed := s.deleteActiveLocked(playbackID)
	if existed {
		uiKey := userItemKey{userID: stream.UserID, itemID: stream.ItemID}
		if s.activeOwners[uiKey] == playbackID {
			delete(s.activeOwners, uiKey)
		}
	}
	s.activeMu.Unlock()
	if existed {
		s.emitLiveSessionChanged()
	}
	return existed
}

func (s *Service) ClearPlaybackInstance(ctx context.Context, playbackID int64) bool {
	return s.ReleasePlayback(ctx, playbackID)
}

func (s *Service) ClearActiveStreamsByAuthSession(_ context.Context, authSessionID int64) int {
	if authSessionID <= 0 {
		return 0
	}
	s.activeMu.Lock()
	var ids []int64
	for id, st := range s.active {
		if st.SessionID == authSessionID {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		st, ok := s.deleteActiveLocked(id)
		if ok && st.PlaybackID > 0 {
			uiKey := userItemKey{userID: st.UserID, itemID: st.ItemID}
			if s.activeOwners[uiKey] == st.PlaybackID {
				delete(s.activeOwners, uiKey)
			}
		}
	}
	s.activeMu.Unlock()
	if len(ids) > 0 {
		s.emitLiveSessionChanged()
	}
	return len(ids)
}

func (s *Service) GetPlaybackInstance(playbackID int64, now time.Time) (ActiveStream, bool) {
	if playbackID <= 0 {
		return ActiveStream{}, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	s.activeMu.RLock()
	st, ok := s.active[playbackID]
	s.activeMu.RUnlock()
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
	s.pendingMu.Lock()
	_, ok := s.terminalSet[playbackID]
	s.pendingMu.Unlock()
	return ok
}

func (s *Service) GetTerminalReceipt(_ context.Context, playbackID int64) (TerminalReceipt, bool, error) {
	if playbackID <= 0 {
		return TerminalReceipt{}, false, nil
	}
	s.pendingMu.Lock()
	rec, ok := s.terminalSet[playbackID]
	s.pendingMu.Unlock()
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
	s.activeMu.RLock()
	defer s.activeMu.RUnlock()
	keys := s.userActive[userID]
	if len(keys) == 0 {
		return nil
	}
	out := make([]ActiveStream, 0, len(keys))
	for k := range keys {
		if st, ok := s.active[k]; ok && st.UpdatedAt >= cutoff {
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

	if watched {
		uiKey := userItemKey{userID: userID, itemID: itemID}
		s.pendingMu.Lock()
		delete(s.pendingProgress, uiKey)
		s.lastCritical[uiKey] = now.UTC().UnixMilli()
		s.pendingMu.Unlock()
	}

	s.overlay.applyState(st.UserID, st.ItemID, overlayStateFromItemState(st))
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
	s.pendingMu.Lock()
	if pending, ok := s.pendingProgress[uiKey]; ok && pending.LastPlayedUnix >= st.LastPlayedUnix {
		st.PositionMS = pending.PositionMS
		st.LastPlayedUnix = pending.LastPlayedUnix
	}
	s.pendingMu.Unlock()

	s.overlay.applyState(st.UserID, st.ItemID, overlayStateFromItemState(st))
	s.emitLocalHooks(st)
	return st, nil
}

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

func (s *Service) ActiveCountForUser(userID int64, now time.Time) int {
	if userID <= 0 {
		return 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	s.activeMu.RLock()
	defer s.activeMu.RUnlock()
	count := 0
	for k := range s.userActive[userID] {
		if st, ok := s.active[k]; ok && st.UpdatedAt >= cutoff {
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
	deltas := s.detachPendingProgress()
	if len(deltas) == 0 {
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
		return err
	}
	// Keep flushed progress entries in the bounded TTL/LRU overlay so concurrent
	// catalog reads whose PG MVCC snapshot predated this flush still observe
	// Read-Your-Writes without a snapshot-vs-eviction race.
	return nil
}

func (s *Service) enqueueProgressDelta(delta ProgressDelta) bool {
	uiKey := userItemKey{userID: delta.UserID, itemID: delta.ItemID}
	s.pendingMu.Lock()
	if ts, ok := s.lastCritical[uiKey]; ok && delta.LastPlayedUnix <= ts {
		s.pendingMu.Unlock()
		return false
	}
	if prev, ok := s.pendingProgress[uiKey]; ok && delta.PlaybackID == prev.PlaybackID && delta.EventSeq > 0 && delta.EventSeq < prev.EventSeq {
		s.pendingMu.Unlock()
		return false
	}
	s.pendingProgress[uiKey] = delta
	s.pendingMu.Unlock()
	return true
}

func (s *Service) detachPendingProgress() []ProgressDelta {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if len(s.pendingProgress) == 0 {
		return nil
	}
	out := make([]ProgressDelta, 0, len(s.pendingProgress))
	for _, d := range s.pendingProgress {
		out = append(out, d)
	}
	clear(s.pendingProgress)
	return out
}

func (s *Service) requeueProgress(deltas []ProgressDelta) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	for _, d := range deltas {
		k := userItemKey{userID: d.UserID, itemID: d.ItemID}
		if ts, ok := s.lastCritical[k]; ok && d.LastPlayedUnix <= ts {
			continue
		}
		if d.PlaybackID > 0 {
			if _, term := s.terminalSet[d.PlaybackID]; term {
				continue
			}
		}
		if cur, exists := s.pendingProgress[k]; exists {
			if cur.LastPlayedUnix > d.LastPlayedUnix || (cur.PlaybackID == d.PlaybackID && cur.EventSeq > d.EventSeq) {
				continue
			}
		}
		s.pendingProgress[k] = d
	}
}

func (s *Service) recordTerminalReceipt(rec TerminalReceipt) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if _, exists := s.terminalSet[rec.PlaybackID]; !exists {
		s.terminalOrder = append(s.terminalOrder, rec.PlaybackID)
	}
	s.terminalSet[rec.PlaybackID] = rec
	if rec.TerminalOpID != "" {
		s.terminalOps[userOpKey{userID: rec.UserID, opID: rec.TerminalOpID}] = rec.PlaybackID
	}
	for len(s.terminalOrder) > maxTrackedTerminal {
		oldest := s.terminalOrder[0]
		s.terminalOrder = s.terminalOrder[1:]
		if oldRec, ok := s.terminalSet[oldest]; ok {
			delete(s.terminalSet, oldest)
			if oldRec.TerminalOpID != "" {
				delete(s.terminalOps, userOpKey{userID: oldRec.UserID, opID: oldRec.TerminalOpID})
			}
		}
	}
}

func (s *Service) nextOwnerVersionLocked(key userItemKey) int64 {
	v := max(s.ownerVersions[key]+1, s.ownerSeq.Add(1))
	s.ownerVersions[key] = v
	return v
}

func (s *Service) setActiveLocked(playbackID int64, stream ActiveStream) {
	if prev, ok := s.active[playbackID]; ok && prev.UserID != stream.UserID {
		if set := s.userActive[prev.UserID]; set != nil {
			delete(set, playbackID)
			if len(set) == 0 {
				delete(s.userActive, prev.UserID)
			}
		}
	}
	s.active[playbackID] = stream
	if stream.UserID > 0 {
		set := s.userActive[stream.UserID]
		if set == nil {
			set = make(map[int64]struct{})
			s.userActive[stream.UserID] = set
		}
		set[playbackID] = struct{}{}
	}
}

func (s *Service) deleteActiveLocked(playbackID int64) (ActiveStream, bool) {
	st, ok := s.active[playbackID]
	if !ok {
		return ActiveStream{}, false
	}
	delete(s.active, playbackID)
	if set := s.userActive[st.UserID]; set != nil {
		delete(set, playbackID)
		if len(set) == 0 {
			delete(s.userActive, st.UserID)
		}
	}
	return st, true
}

func (s *Service) pruneActive(now time.Time) {
	s.activeMu.Lock()
	pruned := s.pruneActiveLocked(now)
	s.activeMu.Unlock()
	if pruned {
		s.emitLiveSessionChanged()
	}
}

func (s *Service) pruneActiveLocked(now time.Time) bool {
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	var expired []int64
	for id, st := range s.active {
		if st.UpdatedAt < cutoff {
			expired = append(expired, id)
		}
	}
	for _, id := range expired {
		st, ok := s.deleteActiveLocked(id)
		if ok && st.PlaybackID > 0 {
			uiKey := userItemKey{userID: st.UserID, itemID: st.ItemID}
			if s.activeOwners[uiKey] == st.PlaybackID {
				delete(s.activeOwners, uiKey)
			}
		}
	}
	if len(s.createOps) > maxTrackedTerminal {
		for opKey, pid := range s.createOps {
			if _, live := s.active[pid]; !live {
				delete(s.createOps, opKey)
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
	s.hooksMu.RLock()
	hooks := slices.Clone(s.liveSessionHooks)
	s.hooksMu.RUnlock()
	for _, fn := range hooks {
		fn()
	}
}

func (s *Service) emitLocalHooks(st ItemState) {
	s.hooksMu.RLock()
	hooks := slices.Clone(s.hooks)
	s.hooksMu.RUnlock()
	for _, fn := range hooks {
		fn(st)
	}
}

func (s *Service) emitProgressHooks(delta ProgressDelta) {
	s.hooksMu.RLock()
	pHooks := slices.Clone(s.progressHooks)
	dHooks := slices.Clone(s.hooks)
	s.hooksMu.RUnlock()
	if len(pHooks) > 0 {
		for _, fn := range pHooks {
			fn(delta)
		}
		return
	}
	if len(dHooks) > 0 {
		partial := ItemState{
			UserID:          delta.UserID,
			ItemID:          delta.ItemID,
			PositionMS:      delta.PositionMS,
			LastPlayedUnix:  delta.LastPlayedUnix,
			PartialProgress: true,
		}
		for _, fn := range dHooks {
			fn(partial)
		}
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
