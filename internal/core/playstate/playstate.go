package playstate

import (
	"context"
	"encoding/json"
	"errors"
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
	_ Store                 = (*PGStore)(nil)
	_ ProgressStore         = (*PGStore)(nil)
	_ FieldUpdateStore      = (*PGStore)(nil)
	_ TelemetryBatcher      = (*PGStore)(nil)
	_ PlaybackInstanceStore = (*PGStore)(nil)
	_ HeartbeatFlushStore   = (*PGStore)(nil)
	_ Store                 = (*MemoryStore)(nil)
	_ ProgressStore         = (*MemoryStore)(nil)
	_ FieldUpdateStore      = (*MemoryStore)(nil)
	_ PlaybackInstanceStore = (*MemoryStore)(nil)
)

// ItemState is the protocol-neutral persisted playstate for one (user, item).
type ItemState struct {
	UserID                int64
	ItemID                int64
	Watched               bool
	PositionMS            int64
	PlayCount             int32
	Favorite              bool
	LastPlayedUnix        int64 // Unix timestamp in milliseconds
	EventUnixMS           int64 `json:"event_unix_ms,omitempty"`
	ResumeOwnerPlaybackID int64 `json:"resume_owner_playback_id,string,omitempty"`
	ResumeOwnerVersion    int64 `json:"resume_owner_version,omitempty"`
	TerminalPlaybackID    int64 `json:"terminal_playback_id,string,omitempty"`
	PartialProgress       bool  `json:"-"`
}

// ProgressDelta represents an incremental playback position update emitted by
// heartbeats without modifying watched, favorite, or play_count state.
type ProgressDelta struct {
	UserID         int64
	ItemID         int64
	PlaybackID     int64 // >0 for v6 ordered playback instances; 0 for legacy callers
	OwnerVersion   int64 // >0 enforces server-assigned resume ownership fencing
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
// (used for concurrency enforcement and Admin observability; protocol-specific
// bidirectional remote control stays inside compat adapters).
//
// In RFC v6.0, PlaybackID identifies one viewing instance independently of the
// login SessionID (auth_sessions.id) so concurrent tabs sharing one login never
// overwrite or cancel each other.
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

// HeartbeatFlushStore is an optional extension of Store that persists coalesced
// progress deltas and dirty playback lease renewals together, avoiding double
// lease locks/lookups and extra commits on steady-state heartbeats.
type HeartbeatFlushStore interface {
	FlushHeartbeats(ctx context.Context, deltas []ProgressDelta, leases []LeaseHeartbeatUpdate) (progressErr, leaseErr error)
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

type streamKey struct {
	playback bool // true = keyed by PlaybackID; false = legacy keyed by auth SessionID
	id       int64
}

func streamKeyFor(stream ActiveStream) (streamKey, bool) {
	if stream.PlaybackID > 0 {
		return streamKey{playback: true, id: stream.PlaybackID}, true
	}
	if stream.SessionID > 0 {
		return streamKey{playback: false, id: stream.SessionID}, true
	}
	return streamKey{}, false
}

type liveBroadcastState struct {
	at     time.Time
	paused bool
	itemID int64
	state  PlaybackState
}

type liveSessionMessage struct {
	Remove   bool         `json:"remove,omitempty"`
	Terminal bool         `json:"terminal,omitempty"`
	Stream   ActiveStream `json:"stream"`
}

type ownerRecord struct {
	version   int64
	updatedMS int64
}

// Service implements Write-Through Read-Your-Writes playstate with RFC v6.0
// ordered playback instances, per-user active admission, and terminal fencing:
//   - Regular progress heartbeats update local state synchronously with zero DB
//     reads, enforce playback instance ordering/terminal fencing, and coalesce
//     per (user_id, item_id) into batched UNNEST flushes.
//   - Critical transitions (StopPlayback, ReportStopped, SetWatched, SetFavorite)
//     commit immediately to PostgreSQL, record durable terminal receipts for
//     cross-node replay dedupe and progress fencing, update local memory
//     synchronously, and broadcast deltas over Bus.
//   - Active playback observations maintain an O(user-active) per-user index
//     separate from authentication sessions.
type Service struct {
	store    Store
	eventBus bus.Bus
	cfg      Config

	hookMu        sync.RWMutex
	hooks         []DeltaHook
	progressHooks []ProgressDeltaHook

	// Lock ordering: activeMu -> fenceMu, pendingMu -> fenceMu.
	// activeMu and pendingMu are never acquired while holding the other.
	fenceMu            sync.RWMutex
	terminalFence      map[int64]int64 // playback_id -> terminal commit unix ms
	maxTerminalEntries int             // defaults to maxTrackedCritical; overridable in tests

	pendingMu          sync.Mutex
	pendingProgress    map[userItemKey]ProgressDelta
	lastCritical       map[userItemKey]int64       // highest critical event timestamp (ms) committed or observed per (user, item)
	ownerByItem        map[userItemKey]ownerRecord // highest known server-assigned resume owner_version per (user, item)
	localReceipts      map[int64]TerminalReceipt   // fallback receipt cache only for custom stores without PlaybackInstanceStore
	maxCriticalEntries int                         // defaults to maxTrackedCritical; overridable in tests

	activeMu      sync.RWMutex
	active        map[streamKey]ActiveStream
	activeByUser  map[int64]map[streamKey]struct{} // O(user-active) index (RFC v6.0 E11)
	dirtyLeases   map[int64]struct{}               // local playback IDs changed since the last flush
	oldestActive  int64                            // conservative lower bound on active UpdatedAt
	flushGate     chan struct{}                    // serializes snapshots and retries, not heartbeat ingestion
	lastBroadcast map[streamKey]liveBroadcastState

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
		terminalFence:   make(map[int64]int64),
		pendingProgress: make(map[userItemKey]ProgressDelta),
		lastCritical:    make(map[userItemKey]int64),
		ownerByItem:     make(map[userItemKey]ownerRecord),
		localReceipts:   make(map[int64]TerminalReceipt),
		active:          make(map[streamKey]ActiveStream),
		activeByUser:    make(map[int64]map[streamKey]struct{}),
		dirtyLeases:     make(map[int64]struct{}),
		flushGate:       make(chan struct{}, 1),
		lastBroadcast:   make(map[streamKey]liveBroadcastState),
		livePubCh:       make(chan liveSessionMessage, livePublishQueueSize),
	}
}

func (s *Service) effectiveLeaseTTL() time.Duration {
	return max(s.cfg.ActiveTTL, 2*s.cfg.FlushInterval)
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

// StartObserver consumes committed overlays without replicating the full live
// session set, flushing progress or running maintenance on a search-only node.
func (s *Service) StartObserver(ctx context.Context) {
	if s.eventBus == nil {
		return
	}
	work, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	unsub := s.eventBus.Subscribe(bus.TopicPlaystate, s.observePeerState)
	s.wg.Go(func() { <-work.Done(); unsub() })
}

// StartRetention runs only the durable cleanup loop on a maintenance node.
func (s *Service) StartRetention(ctx context.Context) {
	work, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	go s.runReceiptRetention(work)
}

func (s *Service) observePeerState(_ context.Context, ev bus.Event) {
	if ev.NodeID == s.cfg.NodeID {
		return
	}
	var st ItemState
	if err := json.Unmarshal(ev.Payload, &st); err == nil && st.UserID > 0 && st.ItemID > 0 {
		if st.TerminalPlaybackID > 0 {
			ts := st.EventUnixMS
			if ts <= 0 {
				ts = time.Now().UTC().UnixMilli()
			}
			s.markTerminal(st.TerminalPlaybackID, ts)
			s.activeMu.Lock()
			s.deleteActiveLocked(streamKey{playback: true, id: st.TerminalPlaybackID})
			s.activeMu.Unlock()
		}
		if !s.recordPeerCritical(st) {
			return
		}
		s.emitLocalHooks(st)
	}
}

// Start launches background batch flushing and cross-node bus listeners.
func (s *Service) Start(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.running.Store(true)
	s.wg.Add(1)
	go s.runReceiptRetention(runCtx)

	if tb, ok := s.store.(TelemetryBatcher); ok {
		tb.StartTelemetry(runCtx)
	}

	var unsubPS, unsubLive func()
	if s.eventBus != nil {
		unsubPS = s.eventBus.Subscribe(bus.TopicPlaystate, s.observePeerState)
		unsubLive = s.eventBus.Subscribe(bus.TopicLiveSession, func(_ context.Context, ev bus.Event) {
			var msg liveSessionMessage
			if err := json.Unmarshal(ev.Payload, &msg); err != nil {
				return
			}
			key, ok := streamKeyFor(msg.Stream)
			if !ok {
				return
			}
			if msg.Stream.NodeID == s.cfg.NodeID {
				return
			}
			if msg.Terminal && msg.Stream.PlaybackID > 0 {
				ts := msg.Stream.UpdatedAt * 1000
				if ts <= 0 {
					ts = time.Now().UTC().UnixMilli()
				}
				s.markTerminal(msg.Stream.PlaybackID, ts)
				s.purgePendingForPlayback(msg.Stream)
			}
			s.activeMu.Lock()
			if msg.Remove || msg.Terminal {
				s.deleteActiveLocked(key)
			} else if msg.Stream.PlaybackID > 0 && s.isTerminal(msg.Stream.PlaybackID) {
				// Ignore delayed peer live-session updates for already-terminal instances.
			} else if cur, exists := s.active[key]; !exists ||
				(msg.Stream.UpdatedAt >= cur.UpdatedAt && (msg.Stream.EventSeq == 0 || msg.Stream.EventSeq >= cur.EventSeq)) {
				s.setActiveLocked(key, msg.Stream)
			}
			s.activeMu.Unlock()

			if !msg.Remove && !msg.Terminal && msg.Stream.OwnerVersion > 0 && msg.Stream.Presented && msg.Stream.UserID > 0 && msg.Stream.ItemID > 0 {
				s.pendingMu.Lock()
				s.recordOwnerLocked(userItemKey{userID: msg.Stream.UserID, itemID: msg.Stream.ItemID}, msg.Stream.OwnerVersion, max(msg.Stream.UpdatedAt*1000, time.Now().UTC().UnixMilli()))
				s.pendingMu.Unlock()
			}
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

// AdmitPlayback reserves or explicitly renegotiates a server-ordered playback
// instance bound to (UserID, ItemID), separated from AuthSessionID.
//
// Fresh pre-minted IDs (`Renegotiate == false, PlaybackID > 0`) are admitted
// directly (and retried idempotently), whereas explicit renewals
// (`Renegotiate == true`) require an existing non-terminal active instance and
// return ErrPlaybackNotFound if unknown/expired.
//
// An admission reservation starts in PlaybackStatePlanned and does not write
// history or progress to user_item_state until presentation is confirmed.
func (s *Service) AdmitPlayback(ctx context.Context, req AdmitPlaybackRequest) (AdmitPlaybackResult, error) {
	if req.UserID <= 0 || req.ItemID <= 0 {
		return AdmitPlaybackResult{}, ErrInvalidPlaybackID
	}
	if req.Renegotiate && req.PlaybackID <= 0 {
		return AdmitPlaybackResult{}, ErrInvalidPlaybackID
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	req.Now = now
	if req.NodeID == "" {
		req.NodeID = s.cfg.NodeID
	}
	req.LogicalDurationMS = max(req.LogicalDurationMS, 0)
	expiresAt := now.Add(s.effectiveLeaseTTL())

	var prev ActiveStream
	var hadPrev bool
	if req.PlaybackID > 0 {
		if s.isTerminal(req.PlaybackID) {
			return AdmitPlaybackResult{}, ErrPlaybackTerminal
		}
		s.activeMu.RLock()
		prev, hadPrev = s.active[streamKey{playback: true, id: req.PlaybackID}]
		s.activeMu.RUnlock()
		if hadPrev {
			if prev.UserID != req.UserID || prev.ItemID != req.ItemID || !authSessionMatches(prev.SessionID, req.AuthSessionID) {
				return AdmitPlaybackResult{}, ErrPlaybackMismatch
			}
			if req.Renegotiate && req.IntentRevision > 0 && prev.IntentRevision > 0 && req.IntentRevision < prev.IntentRevision {
				return AdmitPlaybackResult{}, ErrStaleIntentRevision
			}
		}
	}

	var res AdmitPlaybackResult
	if pis, ok := s.store.(PlaybackInstanceStore); ok {
		var err error
		res, err = pis.AdmitPlaybackLease(ctx, req, expiresAt)
		if err != nil {
			if errors.Is(err, ErrPlaybackTerminal) && req.PlaybackID > 0 {
				s.markTerminal(req.PlaybackID, now.UnixMilli())
			}
			if errors.Is(err, ErrConcurrencyLimit) ||
				errors.Is(err, ErrPlaybackTerminal) ||
				errors.Is(err, ErrPlaybackMismatch) ||
				errors.Is(err, ErrPlaybackNotFound) ||
				errors.Is(err, ErrInvalidPlaybackID) ||
				errors.Is(err, ErrStaleIntentRevision) ||
				errors.Is(err, ErrAdmissionUnavailable) {
				return AdmitPlaybackResult{}, err
			}
			if req.StrictAdmission || req.MaxActiveSessions > 0 {
				return AdmitPlaybackResult{}, errors.Join(ErrAdmissionUnavailable, err)
			}
			return AdmitPlaybackResult{}, err
		}
	} else {
		if req.StrictAdmission {
			return AdmitPlaybackResult{}, ErrAdmissionUnavailable
		}
		var err error
		res, err = s.admitPlaybackLocal(req, now, expiresAt)
		if err != nil {
			return AdmitPlaybackResult{}, err
		}
	}

	// Resolve monotonic revisions and preserve active presentation state on renegotiation.
	planRev := max(res.PlanRevision, req.PlanRevision)
	intentRev := max(res.IntentRevision, max(req.IntentRevision, 0))
	state := res.State
	if !state.IsActive() {
		state = PlaybackStatePlanned
	}
	presented := state != PlaybackStatePlanned
	var eventSeq int64
	posMS := max(req.PositionMS, 0)
	logicalDur := res.LogicalDurationMS
	if logicalDur <= 0 {
		logicalDur = req.LogicalDurationMS
	}

	s.activeMu.Lock()
	key := streamKey{playback: true, id: res.PlaybackID}
	if cur, exists := s.active[key]; exists {
		if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
			s.activeMu.Unlock()
			return AdmitPlaybackResult{}, ErrPlaybackMismatch
		}
		eventSeq = cur.EventSeq
		if cur.Presented {
			presented = true
			if cur.State.IsActive() && cur.State != PlaybackStatePlanned {
				state = cur.State
			}
		}
		if cur.IntentRevision > intentRev {
			intentRev = cur.IntentRevision
		}
		if res.Renegotiated {
			if planRev <= cur.PlanRevision && req.PlanRevision <= 0 {
				planRev = cur.PlanRevision + 1
			} else if planRev < cur.PlanRevision {
				planRev = cur.PlanRevision
			}
		} else if planRev <= 0 {
			planRev = max(cur.PlanRevision, 1)
		}
		if posMS == 0 && cur.PositionMS > 0 {
			posMS = cur.PositionMS
		}
		if logicalDur <= 0 && cur.LogicalDurationMS > 0 {
			logicalDur = cur.LogicalDurationMS
		}
	} else if planRev <= 0 {
		planRev = 1
	}

	stream := ActiveStream{
		PlaybackID:        res.PlaybackID,
		SessionID:         res.AuthSessionID,
		UserID:            res.UserID,
		ItemID:            res.ItemID,
		AssetID:           res.AssetID,
		LogicalDurationMS: logicalDur,
		Tier:              req.Tier,
		PositionMS:        posMS,
		State:             state,
		EventSeq:          eventSeq,
		IntentRevision:    intentRev,
		PlanRevision:      planRev,
		OwnerVersion:      res.OwnerVersion,
		Presented:         presented,
		NodeID:            s.cfg.NodeID,
		UpdatedAt:         now.Unix(),
	}
	s.setActiveLocked(key, stream)
	s.lastBroadcast[key] = liveBroadcastState{
		at:     now,
		paused: stream.Paused,
		itemID: stream.ItemID,
		state:  stream.State,
	}
	s.activeMu.Unlock()

	s.publishLiveSession(ctx, liveSessionMessage{Stream: stream})

	res.State = state
	res.PlanRevision = planRev
	res.IntentRevision = intentRev
	res.LogicalDurationMS = logicalDur
	return res, nil
}

func (s *Service) admitPlaybackLocal(req AdmitPlaybackRequest, now, expiresAt time.Time) (AdmitPlaybackResult, error) {
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	s.activeMu.Lock()
	defer s.activeMu.Unlock()

	if req.Renegotiate {
		if s.isTerminal(req.PlaybackID) {
			return AdmitPlaybackResult{}, ErrPlaybackTerminal
		}
		cur, exists := s.active[streamKey{playback: true, id: req.PlaybackID}]
		if !exists || cur.UpdatedAt < cutoff {
			return AdmitPlaybackResult{}, ErrPlaybackNotFound
		}
		if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
			return AdmitPlaybackResult{}, ErrPlaybackMismatch
		}
		if req.IntentRevision > 0 && cur.IntentRevision > 0 && req.IntentRevision < cur.IntentRevision {
			return AdmitPlaybackResult{}, ErrStaleIntentRevision
		}
		return AdmitPlaybackResult{
			PlaybackID:        cur.PlaybackID,
			AuthSessionID:     firstPositive(cur.SessionID, req.AuthSessionID),
			UserID:            cur.UserID,
			ItemID:            cur.ItemID,
			AssetID:           firstPositive(req.AssetID, cur.AssetID),
			LogicalDurationMS: firstPositive(req.LogicalDurationMS, cur.LogicalDurationMS),
			State:             cur.State,
			IntentRevision:    max(req.IntentRevision, cur.IntentRevision),
			PlanRevision:      req.PlanRevision,
			OwnerVersion:      cur.OwnerVersion,
			Renegotiated:      true,
			ExpiresAtUnix:     expiresAt.Unix(),
		}, nil
	}

	if req.PlaybackID > 0 {
		if s.isTerminal(req.PlaybackID) {
			return AdmitPlaybackResult{}, ErrPlaybackTerminal
		}
		if cur, exists := s.active[streamKey{playback: true, id: req.PlaybackID}]; exists && cur.UpdatedAt >= cutoff {
			if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
				return AdmitPlaybackResult{}, ErrPlaybackMismatch
			}
			return AdmitPlaybackResult{
				PlaybackID:        cur.PlaybackID,
				AuthSessionID:     firstPositive(cur.SessionID, req.AuthSessionID),
				UserID:            cur.UserID,
				ItemID:            cur.ItemID,
				AssetID:           firstPositive(req.AssetID, cur.AssetID),
				LogicalDurationMS: firstPositive(req.LogicalDurationMS, cur.LogicalDurationMS),
				State:             cur.State,
				IntentRevision:    max(req.IntentRevision, cur.IntentRevision),
				PlanRevision:      max(req.PlanRevision, cur.PlanRevision),
				OwnerVersion:      cur.OwnerVersion,
				Deduplicated:      true,
				ExpiresAtUnix:     expiresAt.Unix(),
			}, nil
		}
	}

	if req.MaxActiveSessions > 0 {
		activeCount := 0
		for k := range s.activeByUser[req.UserID] {
			if st, ok := s.active[k]; ok && st.UpdatedAt >= cutoff {
				activeCount++
			}
		}
		if activeCount >= req.MaxActiveSessions {
			return AdmitPlaybackResult{}, ErrConcurrencyLimit
		}
	}

	pid := req.PlaybackID
	if pid <= 0 {
		var err error
		pid, err = NewPlaybackID()
		if err != nil {
			return AdmitPlaybackResult{}, err
		}
	}
	return AdmitPlaybackResult{
		PlaybackID:        pid,
		AuthSessionID:     req.AuthSessionID,
		UserID:            req.UserID,
		ItemID:            req.ItemID,
		AssetID:           req.AssetID,
		LogicalDurationMS: req.LogicalDurationMS,
		State:             PlaybackStatePlanned,
		IntentRevision:    req.IntentRevision,
		PlanRevision:      req.PlanRevision,
		OwnerVersion:      1,
		ExpiresAtUnix:     expiresAt.Unix(),
	}, nil
}

// ConfirmPlaybackPresented transitions a planned playback instance to presenting
// and claims the latest server-assigned resume ownership version for (UserID, ItemID).
func (s *Service) ConfirmPlaybackPresented(ctx context.Context, req ConfirmPresentedRequest) (ConfirmPresentedResult, error) {
	if req.PlaybackID <= 0 || req.UserID <= 0 || req.ItemID <= 0 {
		return ConfirmPresentedResult{
			PlaybackID:   req.PlaybackID,
			Accepted:     false,
			RejectReason: RejectInvalidInput,
		}, ErrInvalidPlaybackID
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if s.isTerminal(req.PlaybackID) {
		return ConfirmPresentedResult{
			PlaybackID:   req.PlaybackID,
			State:        PlaybackStateTerminal,
			Accepted:     false,
			RejectReason: RejectPostTerminal,
		}, nil
	}

	key := streamKey{playback: true, id: req.PlaybackID}
	s.activeMu.RLock()
	cur, existed := s.active[key]
	s.activeMu.RUnlock()
	if existed {
		if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
			return ConfirmPresentedResult{
				PlaybackID:   req.PlaybackID,
				Accepted:     false,
				RejectReason: RejectPrincipalMismatch,
			}, nil
		}
		if req.IntentRevision > 0 && cur.IntentRevision > 0 && req.IntentRevision < cur.IntentRevision {
			return ConfirmPresentedResult{
				PlaybackID:   req.PlaybackID,
				Accepted:     false,
				RejectReason: RejectStaleIntent,
			}, nil
		}
		if req.PlanRevision > 0 && cur.PlanRevision > 0 && req.PlanRevision < cur.PlanRevision {
			return ConfirmPresentedResult{
				PlaybackID:   req.PlaybackID,
				Accepted:     false,
				RejectReason: RejectStalePlan,
			}, nil
		}
	}

	ownerVer := cur.OwnerVersion
	if pis, ok := s.store.(PlaybackInstanceStore); ok {
		v, err := pis.ConfirmPlaybackPresented(ctx, req.PlaybackID, req.AuthSessionID, req.UserID, req.ItemID, now)
		if err != nil {
			switch {
			case errors.Is(err, ErrPlaybackTerminal):
				s.markTerminal(req.PlaybackID, now.UnixMilli())
				return ConfirmPresentedResult{
					PlaybackID:   req.PlaybackID,
					State:        PlaybackStateTerminal,
					Accepted:     false,
					RejectReason: RejectPostTerminal,
				}, nil
			case errors.Is(err, ErrPlaybackMismatch):
				return ConfirmPresentedResult{
					PlaybackID:   req.PlaybackID,
					Accepted:     false,
					RejectReason: RejectPrincipalMismatch,
				}, nil
			default:
				return ConfirmPresentedResult{}, err
			}
		}
		ownerVer = v
	} else if !existed {
		return ConfirmPresentedResult{
			PlaybackID:   req.PlaybackID,
			Accepted:     false,
			RejectReason: RejectUnknownPlayback,
		}, ErrPlaybackNotFound
	}

	var updated ActiveStream
	s.activeMu.Lock()
	if s.isTerminal(req.PlaybackID) {
		s.activeMu.Unlock()
		return ConfirmPresentedResult{
			PlaybackID:   req.PlaybackID,
			State:        PlaybackStateTerminal,
			Accepted:     false,
			RejectReason: RejectPostTerminal,
		}, nil
	}
	st, ok := s.active[key]
	if !ok {
		st = ActiveStream{
			PlaybackID: req.PlaybackID,
			UserID:     req.UserID,
			ItemID:     req.ItemID,
		}
	}
	st.State = PlaybackStatePresenting
	st.Presented = true
	st.Paused = false
	if ownerVer > 0 {
		st.OwnerVersion = ownerVer
	}
	if req.IntentRevision > st.IntentRevision {
		st.IntentRevision = req.IntentRevision
	}
	if req.PlanRevision > st.PlanRevision {
		st.PlanRevision = req.PlanRevision
	}
	if req.PositionMS > 0 {
		st.PositionMS = req.PositionMS
	}
	st.NodeID = s.cfg.NodeID
	st.UpdatedAt = now.Unix()
	s.setActiveLocked(key, st)
	updated = st
	s.activeMu.Unlock()

	if ownerVer > 0 {
		s.pendingMu.Lock()
		s.recordOwnerLocked(userItemKey{userID: req.UserID, itemID: req.ItemID}, ownerVer, now.UnixMilli())
		s.pendingMu.Unlock()
	}

	s.publishLiveSession(ctx, liveSessionMessage{Stream: updated})

	return ConfirmPresentedResult{
		PlaybackID:   req.PlaybackID,
		State:        PlaybackStatePresenting,
		OwnerVersion: ownerVer,
		Accepted:     true,
	}, nil
}

// ReportPlaybackProgress processes an ordered RFC v6.0 playback progress
// observation with zero database reads on the hot path. Stale intent/plan
// revisions, duplicate/out-of-order event_seq, principal mismatches, and
// post-terminal progress are rejected before mutating active streams or
// playstate overlays.
func (s *Service) ReportPlaybackProgress(ctx context.Context, req PlaybackProgressReport) ProgressResult {
	if req.PlaybackID <= 0 || req.UserID <= 0 || req.ItemID <= 0 {
		return ProgressResult{
			Accepted:     false,
			RejectReason: RejectInvalidInput,
			PlaybackID:   req.PlaybackID,
		}
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if s.isTerminal(req.PlaybackID) {
		return ProgressResult{
			Accepted:     false,
			RejectReason: RejectPostTerminal,
			PlaybackID:   req.PlaybackID,
			EventSeq:     req.EventSeq,
		}
	}

	key := streamKey{playback: true, id: req.PlaybackID}
	state := NormalizePlaybackState(req.State, req.Paused)
	if state == PlaybackStateTerminal {
		return ProgressResult{
			Accepted:     false,
			RejectReason: RejectInvalidInput,
			PlaybackID:   req.PlaybackID,
		}
	}

	// Fast path: check local active table (0 DB reads on steady-state heartbeats).
	// Cold path (cross-node handoff or unknown/forged ID): validate against active
	// lease in PlaybackInstanceStore before mutating any in-memory or overlay state.
	var (
		hydrated    ActiveStream
		hasHydrated bool
	)
	s.activeMu.RLock()
	_, locallyKnown := s.active[key]
	s.activeMu.RUnlock()
	if !locallyKnown {
		pis, ok := s.store.(PlaybackInstanceStore)
		if !ok {
			return ProgressResult{
				Accepted:     false,
				RejectReason: RejectUnknownPlayback,
				PlaybackID:   req.PlaybackID,
				EventSeq:     req.EventSeq,
			}
		}
		leased, found, err := pis.LookupActivePlaybackLease(ctx, req.PlaybackID, now)
		if errors.Is(err, ErrPlaybackTerminal) {
			s.markTerminal(req.PlaybackID, now.UnixMilli())
			return ProgressResult{
				Accepted:     false,
				RejectReason: RejectPostTerminal,
				PlaybackID:   req.PlaybackID,
				EventSeq:     req.EventSeq,
			}
		}
		if err != nil || !found {
			return ProgressResult{
				Accepted:     false,
				RejectReason: RejectUnknownPlayback,
				PlaybackID:   req.PlaybackID,
				EventSeq:     req.EventSeq,
			}
		}
		if leased.UserID != req.UserID || leased.ItemID != req.ItemID || !authSessionMatches(leased.SessionID, req.AuthSessionID) {
			return ProgressResult{
				Accepted:     false,
				RejectReason: RejectPrincipalMismatch,
				PlaybackID:   req.PlaybackID,
				EventSeq:     req.EventSeq,
			}
		}
		hydrated = leased
		hasHydrated = true
	}

	var (
		stream          ActiveStream
		shouldBroadcast bool
		presented       bool
		ownerVer        int64
	)

	var confirmedOwner int64
validate:
	s.activeMu.Lock()
	if s.isTerminal(req.PlaybackID) {
		s.activeMu.Unlock()
		return ProgressResult{
			Accepted:     false,
			RejectReason: RejectPostTerminal,
			PlaybackID:   req.PlaybackID,
			EventSeq:     req.EventSeq,
		}
	}
	cur, existed := s.active[key]
	if !existed {
		if !hasHydrated {
			s.activeMu.Unlock()
			return ProgressResult{
				Accepted:     false,
				RejectReason: RejectUnknownPlayback,
				PlaybackID:   req.PlaybackID,
				EventSeq:     req.EventSeq,
			}
		}
		cur = hydrated
		existed = true
	}
	if cur.UserID != req.UserID || cur.ItemID != req.ItemID || !authSessionMatches(cur.SessionID, req.AuthSessionID) {
		s.activeMu.Unlock()
		return ProgressResult{
			Accepted:     false,
			RejectReason: RejectPrincipalMismatch,
			PlaybackID:   req.PlaybackID,
			EventSeq:     req.EventSeq,
		}
	}
	if req.IntentRevision > 0 && cur.IntentRevision > 0 && req.IntentRevision < cur.IntentRevision {
		s.activeMu.Unlock()
		return ProgressResult{
			Accepted:       false,
			RejectReason:   RejectStaleIntent,
			PlaybackID:     req.PlaybackID,
			EventSeq:       cur.EventSeq,
			IntentRevision: cur.IntentRevision,
			OwnerVersion:   cur.OwnerVersion,
		}
	}
	if req.PlanRevision > 0 && cur.PlanRevision > 0 && req.PlanRevision < cur.PlanRevision {
		s.activeMu.Unlock()
		return ProgressResult{
			Accepted:       false,
			RejectReason:   RejectStalePlan,
			PlaybackID:     req.PlaybackID,
			EventSeq:       cur.EventSeq,
			IntentRevision: cur.IntentRevision,
			OwnerVersion:   cur.OwnerVersion,
		}
	}
	if req.EventSeq > 0 && cur.EventSeq > 0 && req.EventSeq <= cur.EventSeq {
		s.activeMu.Unlock()
		return ProgressResult{
			Accepted:       false,
			RejectReason:   RejectDuplicateSeq,
			PlaybackID:     req.PlaybackID,
			EventSeq:       cur.EventSeq,
			IntentRevision: cur.IntentRevision,
			OwnerVersion:   cur.OwnerVersion,
		}
	}

	presented = req.Presented || cur.Presented || (state != PlaybackStatePlanned)
	// Claim resume ownership on actual presentation, not on plan creation.
	// Validation is repeated after I/O since a stop or newer event may have won.
	if req.Presented && !cur.Presented && confirmedOwner == 0 {
		if store, ok := s.store.(PlaybackInstanceStore); ok {
			s.activeMu.Unlock()
			version, err := store.ConfirmPlaybackPresented(ctx, req.PlaybackID, req.AuthSessionID, req.UserID, req.ItemID, now)
			if err != nil || version <= 0 {
				reason := RejectUnknownPlayback
				if errors.Is(err, ErrPlaybackTerminal) {
					reason = RejectPostTerminal
				}
				return ProgressResult{PlaybackID: req.PlaybackID, EventSeq: req.EventSeq, RejectReason: reason}
			}
			confirmedOwner = version
			goto validate
		}
	}
	ownerVer = max(cur.OwnerVersion, confirmedOwner)
	stream = ActiveStream{
		PlaybackID:        req.PlaybackID,
		SessionID:         firstPositive(cur.SessionID, req.AuthSessionID),
		UserID:            req.UserID,
		ItemID:            req.ItemID,
		AssetID:           firstPositive(req.AssetID, cur.AssetID),
		LogicalDurationMS: cur.LogicalDurationMS,
		Tier:              firstNonEmpty(req.Tier, cur.Tier),
		PositionMS:        max(req.PositionMS, 0),
		Paused:            req.Paused || state == PlaybackStatePaused,
		State:             state,
		EventSeq:          max(req.EventSeq, cur.EventSeq),
		IntentRevision:    max(req.IntentRevision, cur.IntentRevision),
		PlanRevision:      max(req.PlanRevision, cur.PlanRevision),
		OwnerVersion:      ownerVer,
		Presented:         presented,
		NodeID:            s.cfg.NodeID,
		UpdatedAt:         now.Unix(),
	}
	s.setActiveLocked(key, stream)
	if s.eventBus != nil {
		prevB, ok := s.lastBroadcast[key]
		if !ok || prevB.paused != stream.Paused || prevB.itemID != stream.ItemID || prevB.state != stream.State || now.Sub(prevB.at) >= s.cfg.LiveBroadcastInterval {
			s.lastBroadcast[key] = liveBroadcastState{
				at:     now,
				paused: stream.Paused,
				itemID: stream.ItemID,
				state:  stream.State,
			}
			shouldBroadcast = true
		}
	}
	s.activeMu.Unlock()

	if shouldBroadcast {
		s.publishLiveSession(ctx, liveSessionMessage{Stream: stream})
	}

	// Planned-state keepalives never create progress or watch history.
	if !presented {
		return ProgressResult{
			Accepted:       true,
			PlaybackID:     stream.PlaybackID,
			EventSeq:       stream.EventSeq,
			IntentRevision: stream.IntentRevision,
			OwnerVersion:   ownerVer,
		}
	}

	delta := ProgressDelta{
		UserID:         stream.UserID,
		ItemID:         stream.ItemID,
		PlaybackID:     stream.PlaybackID,
		OwnerVersion:   ownerVer,
		EventSeq:       stream.EventSeq,
		PositionMS:     stream.PositionMS,
		LastPlayedUnix: now.UnixMilli(),
	}
	uiKey := userItemKey{userID: delta.UserID, itemID: delta.ItemID}

	s.pendingMu.Lock()
	if s.isTerminal(req.PlaybackID) {
		s.pendingMu.Unlock()
		s.activeMu.Lock()
		s.deleteActiveLocked(key)
		s.activeMu.Unlock()
		return ProgressResult{
			Accepted:     false,
			RejectReason: RejectPostTerminal,
			PlaybackID:   req.PlaybackID,
			EventSeq:     stream.EventSeq,
		}
	}

	if ownerVer > 0 {
		if curOwner, hasOwner := s.ownerByItem[uiKey]; hasOwner && curOwner.version > ownerVer {
			s.pendingMu.Unlock()
			return ProgressResult{
				Accepted:       false,
				RejectReason:   RejectSupersededOwner,
				PlaybackID:     stream.PlaybackID,
				EventSeq:       stream.EventSeq,
				IntentRevision: stream.IntentRevision,
				OwnerVersion:   ownerVer,
			}
		}
		s.recordOwnerLocked(uiKey, ownerVer, delta.LastPlayedUnix)
	}

	accepted := false
	curPending, hasPending := s.pendingProgress[uiKey]
	critTS, hasCrit := s.lastCritical[uiKey]
	switch {
	case ownerVer > 0 && hasPending && curPending.OwnerVersion > 0 && ownerVer > curPending.OwnerVersion:
		// Newer confirmed playback owner supersedes prior owner's buffered delta.
		s.pendingProgress[uiKey] = delta
		accepted = true
	case !hasCrit || delta.LastPlayedUnix > critTS:
		if !hasPending || !progressPrecedes(delta, curPending) {
			s.pendingProgress[uiKey] = delta
			accepted = true
		}
	}
	s.pendingMu.Unlock()

	if accepted {
		s.emitProgressHooks(delta)
	}
	return ProgressResult{
		Accepted:       true,
		PlaybackID:     stream.PlaybackID,
		EventSeq:       stream.EventSeq,
		IntentRevision: stream.IntentRevision,
		OwnerVersion:   ownerVer,
	}
}

// Compare sequences only within one playback. Unsequenced updates and ties
// use the observation clock. On an exact tie prefer the newly queued report.
func progressPrecedes(a, b ProgressDelta) bool {
	if a.PlaybackID > 0 && a.PlaybackID == b.PlaybackID && a.EventSeq > 0 && b.EventSeq > 0 && a.EventSeq != b.EventSeq {
		return a.EventSeq < b.EventSeq
	}
	return a.LastPlayedUnix < b.LastPlayedUnix
}

// StopPlayback commits a durable terminal playback transition atomically with
// playback_terminal_receipts, releasing only this playback instance's lease
// without disturbing sibling tabs under the same authentication session.
// Retrying the same PlaybackID or TerminalOpID on any node returns the recorded
// outcome idempotently without incrementing play_count a second time.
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
	req.PositionMS = max(req.PositionMS, 0)
	req.LogicalDurationMS = max(req.LogicalDurationMS, 0)

	key := streamKey{playback: true, id: req.PlaybackID}
	s.activeMu.RLock()
	tracked, hadTracked := s.active[key]
	s.activeMu.RUnlock()
	if hadTracked {
		if tracked.UserID != req.UserID || tracked.ItemID != req.ItemID || !authSessionMatches(tracked.SessionID, req.AuthSessionID) {
			return StopPlaybackResult{}, ErrPlaybackMismatch
		}
		// Reject stale stop (older intent/plan revision or event_seq <= last accepted).
		// Clients without sequencing (e.g. Emby) send EventSeq == 0 and bypass seq gating.
		if (req.IntentRevision > 0 && tracked.IntentRevision > 0 && req.IntentRevision < tracked.IntentRevision) ||
			(req.PlanRevision > 0 && tracked.PlanRevision > 0 && req.PlanRevision < tracked.PlanRevision) ||
			(req.EventSeq > 0 && tracked.EventSeq > 0 && req.EventSeq <= tracked.EventSeq) {
			return StopPlaybackResult{}, ErrStaleStop
		}
		if req.AuthSessionID == 0 {
			req.AuthSessionID = tracked.SessionID
		}
		if req.AssetID == 0 {
			req.AssetID = tracked.AssetID
		}
		if req.DeliveryTier == "" {
			req.DeliveryTier = tracked.Tier
		}
		if tracked.LogicalDurationMS > 0 {
			// Enforce server-persisted logical window duration from admission.
			req.LogicalDurationMS = tracked.LogicalDurationMS
		}
		if req.IntentRevision == 0 {
			req.IntentRevision = tracked.IntentRevision
		}
		if req.PlanRevision == 0 {
			req.PlanRevision = tracked.PlanRevision
		}
	}

	var wasPresented bool
	switch {
	case req.Presented != nil:
		wasPresented = *req.Presented
	case hadTracked:
		wasPresented = tracked.Presented || tracked.State != PlaybackStatePlanned || req.PositionMS > 0
	default:
		wasPresented = true
	}

	var res StopPlaybackResult
	if pis, ok := s.store.(PlaybackInstanceStore); ok {
		// A local or peer fence is a hint, not proof: receipts expire. Only
		// a matching durable outcome can skip the locking stop transaction.
		// Keep the common reconciliation and peer notification below.
		if !hadTracked && s.isTerminal(req.PlaybackID) {
			receipt, found, readErr := pis.GetTerminalReceipt(ctx, req.PlaybackID)
			if readErr != nil {
				return StopPlaybackResult{}, readErr
			}
			if found {
				if receipt.UserID != req.UserID || receipt.ItemID != req.ItemID || !authSessionMatches(receipt.AuthSessionID, req.AuthSessionID) {
					return StopPlaybackResult{}, ErrPlaybackMismatch
				}
				res = StopPlaybackResult{State: receipt.ResultState, Receipt: receipt, Deduplicated: true}
			}
		}
		if !res.Deduplicated {
			res, err = pis.CommitPlaybackStop(ctx, req, wasPresented, tracked.OwnerVersion)
		}
		if err != nil {
			return StopPlaybackResult{}, err
		}
	} else {
		res, err = s.commitPlaybackStopFallback(ctx, req, hadTracked, wasPresented, tracked.OwnerVersion)
		if err != nil {
			return StopPlaybackResult{}, err
		}
	}

	commitTS := res.Receipt.CommittedAtUnixMS
	if commitTS <= 0 {
		commitTS = now.UnixMilli()
	}

	// 1. Activate terminal fence BEFORE removing active stream so no concurrent
	// ReportPlaybackProgress can resurrect this PlaybackID.
	s.markTerminal(req.PlaybackID, commitTS)

	// 2. Remove ONLY this playback instance (preserve sibling tabs sharing AuthSessionID).
	s.activeMu.Lock()
	s.deleteActiveLocked(key)
	s.activeMu.Unlock()

	// 3. Reconcile local pending progress and ownership version.
	uiKey := userItemKey{userID: req.UserID, itemID: req.ItemID}
	s.pendingMu.Lock()
	if res.State.ResumeOwnerVersion > 0 {
		s.recordOwnerLocked(uiKey, res.State.ResumeOwnerVersion, commitTS)
	}
	if res.Receipt.StateMutated {
		critTS := max(res.State.LastPlayedUnix, commitTS)
		s.recordCriticalLocked(uiKey, critTS)
		if cur, hasPending := s.pendingProgress[uiKey]; hasPending {
			if cur.PlaybackID == req.PlaybackID ||
				(cur.OwnerVersion > 0 && res.State.ResumeOwnerVersion > 0 && cur.OwnerVersion <= res.State.ResumeOwnerVersion) ||
				cur.LastPlayedUnix <= critTS {
				delete(s.pendingProgress, uiKey)
			}
		}
	} else {
		if cur, hasPending := s.pendingProgress[uiKey]; hasPending && cur.PlaybackID == req.PlaybackID {
			delete(s.pendingProgress, uiKey)
		}
	}
	s.pendingMu.Unlock()

	// 4. Always propagate terminal fence + active removal to peer nodes.
	if s.eventBus != nil {
		s.publishLiveSession(ctx, liveSessionMessage{
			Remove:   true,
			Terminal: true,
			Stream: ActiveStream{
				PlaybackID: req.PlaybackID,
				SessionID:  req.AuthSessionID,
				UserID:     req.UserID,
				ItemID:     req.ItemID,
				NodeID:     s.cfg.NodeID,
				UpdatedAt:  now.Unix(),
			},
		})
	}

	// 5. Emit local hooks and TopicPlaystate only on first non-deduplicated state mutation.
	if !res.Deduplicated && res.Receipt.StateMutated {
		s.emitLocalHooks(res.State)
		s.publishPlaystate(ctx, res.State)
	}

	return res, nil
}

func (s *Service) commitPlaybackStopFallback(ctx context.Context, req StopPlaybackRequest, hadTracked, wasPresented bool, ownerVersion int64) (StopPlaybackResult, error) {
	s.pendingMu.Lock()
	if existing, ok := s.localReceipts[req.PlaybackID]; ok {
		s.pendingMu.Unlock()
		if existing.UserID != req.UserID || existing.ItemID != req.ItemID || !authSessionMatches(existing.AuthSessionID, req.AuthSessionID) {
			return StopPlaybackResult{}, ErrPlaybackMismatch
		}
		return StopPlaybackResult{
			State:        existing.ResultState,
			Receipt:      existing,
			Deduplicated: true,
		}, nil
	}
	if req.TerminalOpID != "" {
		for pid, r := range s.localReceipts {
			if r.UserID == req.UserID && r.TerminalOpID == req.TerminalOpID && pid != req.PlaybackID {
				s.pendingMu.Unlock()
				return StopPlaybackResult{}, ErrTerminalOpConflict
			}
		}
	}
	s.pendingMu.Unlock()

	if !hadTracked {
		return StopPlaybackResult{}, ErrPlaybackNotFound
	}

	ts := req.Now.UnixMilli()
	completed := wasPresented && ShouldAutoComplete(req.Reason, req.PositionMS, req.LogicalDurationMS)
	var st ItemState
	var err error
	stateMutated := false

	if wasPresented {
		stateMutated = true
		if fs, ok := s.store.(FieldUpdateStore); ok {
			durForStore := int64(0)
			if completed {
				durForStore = max(req.LogicalDurationMS, req.PositionMS)
			}
			st, err = fs.RecordStoppedState(ctx, req.UserID, req.ItemID, req.PositionMS, durForStore, req.Now)
			if err != nil {
				return StopPlaybackResult{}, err
			}
		} else {
			st, err = s.loadCurrent(ctx, req.UserID, req.ItemID)
			if err != nil {
				return StopPlaybackResult{}, err
			}
			if ts > st.LastPlayedUnix {
				st.LastPlayedUnix = ts
			}
			if completed {
				st.Watched = true
				st.PositionMS = 0
				st.PlayCount++
			} else {
				st.PositionMS = req.PositionMS
			}
			if err := s.store.UpsertBatch(ctx, []ItemState{st}); err != nil {
				return StopPlaybackResult{}, err
			}
		}
	} else {
		cur, ok, gErr := s.store.Get(ctx, req.UserID, req.ItemID)
		if gErr != nil {
			return StopPlaybackResult{}, gErr
		}
		if ok {
			st = cur
		} else {
			st = ItemState{UserID: req.UserID, ItemID: req.ItemID}
		}
	}

	st.EventUnixMS = ts
	st.TerminalPlaybackID = req.PlaybackID
	if ownerVersion > st.ResumeOwnerVersion {
		st.ResumeOwnerVersion = ownerVersion
	}
	receipt := TerminalReceipt{
		PlaybackID:         req.PlaybackID,
		UserID:             req.UserID,
		ItemID:             req.ItemID,
		AuthSessionID:      req.AuthSessionID,
		AssetID:            req.AssetID,
		TerminalOpID:       req.TerminalOpID,
		EventSeq:           max(req.EventSeq, 0),
		IntentRevision:     max(req.IntentRevision, 0),
		PlanRevision:       max(req.PlanRevision, 0),
		Reason:             req.Reason,
		ReportedPositionMS: req.PositionMS,
		LogicalDurationMS:  req.LogicalDurationMS,
		Completed:          completed,
		StateMutated:       stateMutated,
		ResultState:        st,
		CommittedAtUnixMS:  ts,
	}
	s.pendingMu.Lock()
	s.localReceipts[req.PlaybackID] = receipt
	s.pendingMu.Unlock()

	return StopPlaybackResult{
		State:        st,
		Receipt:      receipt,
		Deduplicated: false,
	}, nil
}

// ReleasePlayback idempotently releases an active playback instance lease
// without recording a terminal receipt or modifying user_item_state (e.g.
// cleanup when planning/minting fails after admission).
func (s *Service) ReleasePlayback(ctx context.Context, playbackID int64) bool {
	if playbackID <= 0 {
		return false
	}
	key := streamKey{playback: true, id: playbackID}
	s.activeMu.Lock()
	old, existed := s.deleteActiveLocked(key)
	s.activeMu.Unlock()

	if pis, ok := s.store.(PlaybackInstanceStore); ok {
		_ = pis.ReleasePlaybackLease(ctx, playbackID)
	}
	if s.eventBus != nil {
		s.publishLiveSession(ctx, liveSessionMessage{
			Remove: true,
			Stream: ActiveStream{
				PlaybackID: playbackID,
				SessionID:  old.SessionID,
				UserID:     old.UserID,
				ItemID:     old.ItemID,
				NodeID:     s.cfg.NodeID,
			},
		})
	}
	return existed
}

// ClearPlaybackInstance removes playbackID from active tracking and releases
// its admission lease without altering persisted playstate.
func (s *Service) ClearPlaybackInstance(ctx context.Context, playbackID int64) bool {
	return s.ReleasePlayback(ctx, playbackID)
}

// ClearActiveStreamsByAuthSession removes all active streams (both legacy
// SessionID-keyed and v6 PlaybackID-keyed) bound to authSessionID, e.g. on
// explicit logout or auth session revocation.
func (s *Service) ClearActiveStreamsByAuthSession(ctx context.Context, authSessionID int64) int {
	if authSessionID <= 0 {
		return 0
	}
	var removed []ActiveStream
	s.activeMu.Lock()
	for k, st := range s.active {
		if st.SessionID == authSessionID {
			removed = append(removed, st)
			s.deleteActiveLocked(k)
		}
	}
	s.activeMu.Unlock()

	pis, hasPIS := s.store.(PlaybackInstanceStore)
	for _, st := range removed {
		if hasPIS && st.PlaybackID > 0 {
			_ = pis.ReleasePlaybackLease(ctx, st.PlaybackID)
		}
		if s.eventBus != nil {
			s.publishLiveSession(ctx, liveSessionMessage{
				Remove: true,
				Stream: ActiveStream{
					PlaybackID: st.PlaybackID,
					SessionID:  st.SessionID,
					UserID:     st.UserID,
					ItemID:     st.ItemID,
					NodeID:     s.cfg.NodeID,
				},
			})
		}
	}
	return len(removed)
}

// GetPlaybackInstance returns the live ActiveStream for playbackID if active within ActiveTTL.
func (s *Service) GetPlaybackInstance(playbackID int64, now time.Time) (ActiveStream, bool) {
	if playbackID <= 0 {
		return ActiveStream{}, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	s.activeMu.RLock()
	st, ok := s.active[streamKey{playback: true, id: playbackID}]
	s.activeMu.RUnlock()
	if !ok || st.UpdatedAt < cutoff {
		return ActiveStream{}, false
	}
	return st, true
}

// HasActivePlayback reports whether playbackID is currently active within ActiveTTL.
func (s *Service) HasActivePlayback(playbackID int64, now time.Time) bool {
	_, ok := s.GetPlaybackInstance(playbackID, now)
	return ok
}

// IsPlaybackTerminal reports whether playbackID is fenced as terminal on this node.
func (s *Service) IsPlaybackTerminal(playbackID int64) bool {
	return s.isTerminal(playbackID)
}

// GetTerminalReceipt fetches the durable terminal receipt for playbackID from the store.
func (s *Service) GetTerminalReceipt(ctx context.Context, playbackID int64) (TerminalReceipt, bool, error) {
	if playbackID <= 0 {
		return TerminalReceipt{}, false, nil
	}
	if pis, ok := s.store.(PlaybackInstanceStore); ok {
		return pis.GetTerminalReceipt(ctx, playbackID)
	}
	s.pendingMu.Lock()
	r, ok := s.localReceipts[playbackID]
	s.pendingMu.Unlock()
	return r, ok, nil
}

// ActiveStreamsForUser returns a read-only snapshot of live playback streams
// for userID in O(user active streams) time without scanning other users.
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
	keys := s.activeByUser[userID]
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

// ReportHeartbeat processes a regular playback progress heartbeat:
// lock-free-friendly synchronous write-through into memory (zero DB reads) +
// coalesced async DB batch flush + throttled cross-node live-session broadcast.
//
// When stream.PlaybackID > 0, it routes through ordered ReportPlaybackProgress
// semantics (preserving playback-vs-auth separation, ordering, and terminal fencing).
func (s *Service) ReportHeartbeat(ctx context.Context, stream ActiveStream, now time.Time) {
	if stream.PlaybackID > 0 {
		_ = s.ReportPlaybackProgress(ctx, PlaybackProgressReport{
			PlaybackID:     stream.PlaybackID,
			AuthSessionID:  stream.SessionID,
			UserID:         stream.UserID,
			ItemID:         stream.ItemID,
			AssetID:        stream.AssetID,
			Tier:           stream.Tier,
			PositionMS:     stream.PositionMS,
			Paused:         stream.Paused,
			State:          stream.State,
			EventSeq:       stream.EventSeq,
			IntentRevision: stream.IntentRevision,
			PlanRevision:   stream.PlanRevision,
			Presented:      stream.Presented || stream.State != PlaybackStatePlanned,
			Now:            now,
		})
		return
	}

	if now.IsZero() {
		now = time.Now().UTC()
	}
	stream.NodeID = s.cfg.NodeID
	stream.UpdatedAt = now.Unix()

	key := streamKey{playback: false, id: stream.SessionID}
	var shouldBroadcast bool
	s.activeMu.Lock()
	s.setActiveLocked(key, stream)
	if s.eventBus != nil && stream.SessionID > 0 {
		prev, ok := s.lastBroadcast[key]
		if !ok || prev.paused != stream.Paused || prev.itemID != stream.ItemID || now.Sub(prev.at) >= s.cfg.LiveBroadcastInterval {
			s.lastBroadcast[key] = liveBroadcastState{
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
		uiKey := userItemKey{userID: delta.UserID, itemID: delta.ItemID}
		accepted := false
		s.pendingMu.Lock()
		if critTS, hasCrit := s.lastCritical[uiKey]; !hasCrit || delta.LastPlayedUnix > critTS {
			if cur, exists := s.pendingProgress[uiKey]; !exists || delta.LastPlayedUnix >= cur.LastPlayedUnix {
				s.pendingProgress[uiKey] = delta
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
// updates in-memory state immediately, removes the legacy active stream, and
// broadcasts the delta to peer nodes.
func (s *Service) ReportStopped(ctx context.Context, sessionID, userID, itemID, positionMS, durationMS int64, now time.Time) (ItemState, error) {
	explicitNow := !now.IsZero()
	key := streamKey{playback: false, id: sessionID}
	s.activeMu.Lock()
	s.deleteActiveLocked(key)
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
		uiKey := userItemKey{userID: userID, itemID: itemID}
		s.pendingMu.Lock()
		s.recordCriticalLocked(uiKey, critTS)
		if cur, hasPending := s.pendingProgress[uiKey]; hasPending {
			if cur.LastPlayedUnix <= critTS {
				delete(s.pendingProgress, uiKey)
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
		uiKey := userItemKey{userID: userID, itemID: itemID}
		s.pendingMu.Lock()
		if watched {
			critTS := max(st.LastPlayedUnix, st.EventUnixMS)
			s.recordCriticalLocked(uiKey, critTS)
			if cur, hasPending := s.pendingProgress[uiKey]; hasPending {
				if cur.LastPlayedUnix <= critTS {
					delete(s.pendingProgress, uiKey)
				} else if cur.LastPlayedUnix > st.LastPlayedUnix {
					st.PositionMS = cur.PositionMS
					st.LastPlayedUnix = cur.LastPlayedUnix
				}
			}
		} else {
			s.recordCriticalLocked(uiKey, st.EventUnixMS)
			if cur, hasPending := s.pendingProgress[uiKey]; hasPending && (st.LastPlayedUnix == 0 || cur.LastPlayedUnix > st.LastPlayedUnix) {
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
		uiKey := userItemKey{userID: userID, itemID: itemID}
		s.pendingMu.Lock()
		s.recordCriticalLocked(uiKey, st.EventUnixMS)
		if cur, hasPending := s.pendingProgress[uiKey]; hasPending && (st.LastPlayedUnix == 0 || cur.LastPlayedUnix > st.LastPlayedUnix) {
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

// ActiveCountForUser counts live streams for userID in O(user active streams)
// time with zero heap allocations (RFC v6.0 E11).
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
	keys := s.activeByUser[userID]
	n := 0
	for k := range keys {
		if st, ok := s.active[k]; ok && st.UpdatedAt >= cutoff {
			n++
		}
	}
	return n
}

// ClearActiveStream removes the legacy sessionID entry from the in-memory
// active stream table and broadcasts removal to peer nodes without altering
// persisted playstate. Returns true if an active stream entry existed.
func (s *Service) ClearActiveStream(ctx context.Context, sessionID int64) bool {
	if sessionID <= 0 {
		return false
	}
	key := streamKey{playback: false, id: sessionID}
	s.activeMu.Lock()
	_, existed := s.deleteActiveLocked(key)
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
// (falling back to read-merge + UpsertBatch only for custom stores without
// ProgressStore) and extends active local playback leases in PG. When the store
// implements HeartbeatFlushStore, progress deltas and dirty lease renewals are
// flushed together in a single coordinated path.
func (s *Service) Flush(ctx context.Context) error {
	// A concurrent drain must not commit a newer snapshot and then have
	// its predecessor overwrite an unsequenced pause or retry an older one.
	select {
	case s.flushGate <- struct{}{}:
		defer func() { <-s.flushGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	deltas := s.detachPendingProgress()

	if hfs, ok := s.store.(HeartbeatFlushStore); ok {
		updates := s.detachDirtyLeases()
		if len(deltas) == 0 && len(updates) == 0 {
			return nil
		}
		progressErr, leaseErr := hfs.FlushHeartbeats(ctx, deltas, updates)
		if progressErr != nil && len(deltas) > 0 {
			s.requeueProgress(deltas)
		}
		if leaseErr != nil && len(updates) > 0 {
			s.requeueDirtyLeases(updates)
		}
		return errors.Join(progressErr, leaseErr)
	}

	var flushErr error
	if len(deltas) > 0 {
		if ps, ok := s.store.(ProgressStore); ok {
			flushErr = ps.UpsertProgressBatch(ctx, deltas)
		} else {
			states := make([]ItemState, 0, len(deltas))
			for _, d := range deltas {
				cur, ok, gErr := s.store.Get(ctx, d.UserID, d.ItemID)
				if gErr != nil {
					flushErr = gErr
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
			if flushErr == nil {
				flushErr = s.store.UpsertBatch(ctx, states)
			}
		}
		if flushErr != nil {
			s.requeueProgress(deltas)
		}
	}

	if pis, ok := s.store.(PlaybackInstanceStore); ok {
		if err := s.flushLeases(ctx, pis); err != nil {
			flushErr = errors.Join(flushErr, err)
		}
	}
	return flushErr
}

func (s *Service) detachPendingProgress() []ProgressDelta {
	s.pendingMu.Lock()
	var deltas []ProgressDelta
	if len(s.pendingProgress) > 0 {
		deltas = make([]ProgressDelta, 0, len(s.pendingProgress))
		for _, v := range s.pendingProgress {
			if v.PlaybackID > 0 && s.isTerminal(v.PlaybackID) {
				continue
			}
			deltas = append(deltas, v)
		}
		clear(s.pendingProgress)
	}
	s.pendingMu.Unlock()
	return deltas
}

func (s *Service) requeueProgress(deltas []ProgressDelta) {
	// Re-queue on transient failure without losing newer updates or reviving closed/superseded progress.
	s.pendingMu.Lock()
	for _, d := range deltas {
		if d.PlaybackID > 0 && s.isTerminal(d.PlaybackID) {
			continue
		}
		k := userItemKey{userID: d.UserID, itemID: d.ItemID}
		if d.OwnerVersion > 0 {
			if curOwner, hasOwner := s.ownerByItem[k]; hasOwner && curOwner.version > d.OwnerVersion {
				continue
			}
		}
		if critTS, hasCrit := s.lastCritical[k]; hasCrit && d.LastPlayedUnix <= critTS {
			continue
		}
		if cur, queued := s.pendingProgress[k]; !queued || progressPrecedes(cur, d) {
			s.pendingProgress[k] = d
		}
	}
	s.pendingMu.Unlock()
}

// Detach dirty IDs before I/O. A newer heartbeat can enqueue the same ID
// while this snapshot is in flight. Never acknowledge that newer report.
func (s *Service) detachDirtyLeases() []LeaseHeartbeatUpdate {
	ttl := s.effectiveLeaseTTL()
	s.activeMu.Lock()
	if len(s.dirtyLeases) == 0 {
		s.activeMu.Unlock()
		return nil
	}
	updates := make([]LeaseHeartbeatUpdate, 0, len(s.dirtyLeases))
	for id := range s.dirtyLeases {
		st := s.active[streamKey{playback: true, id: id}]
		updates = append(updates, LeaseHeartbeatUpdate{
			PlaybackID:     id,
			State:          st.State,
			EventSeq:       st.EventSeq,
			IntentRevision: st.IntentRevision,
			PlanRevision:   st.PlanRevision,
			ExpiresAt:      time.Unix(st.UpdatedAt, 0).UTC().Add(ttl),
		})
	}
	clear(s.dirtyLeases)
	s.activeMu.Unlock()
	return updates
}

func (s *Service) requeueDirtyLeases(updates []LeaseHeartbeatUpdate) {
	// Retry the current local observation, not a stale snapshot. Stop,
	// expiry and peer takeover all remove the obligation to renew here.
	s.activeMu.Lock()
	for _, u := range updates {
		if st, ok := s.active[streamKey{playback: true, id: u.PlaybackID}]; ok && st.NodeID == s.cfg.NodeID && st.UpdatedAt > 0 {
			s.dirtyLeases[u.PlaybackID] = struct{}{}
		}
	}
	s.activeMu.Unlock()
}

func (s *Service) flushLeases(ctx context.Context, store PlaybackInstanceStore) error {
	updates := s.detachDirtyLeases()
	if len(updates) == 0 {
		return nil
	}
	if err := store.RenewPlaybackLeases(ctx, updates); err != nil {
		s.requeueDirtyLeases(updates)
		return err
	}
	return nil
}

// Caller must hold s.activeMu.
func (s *Service) setActiveLocked(key streamKey, stream ActiveStream) {
	prev, existed := s.active[key]
	if len(s.active) == 0 || stream.UpdatedAt < s.oldestActive {
		s.oldestActive = stream.UpdatedAt
	}
	if key.playback {
		if stream.NodeID != s.cfg.NodeID || stream.UpdatedAt <= 0 {
			delete(s.dirtyLeases, key.id)
		} else if !existed || stream.NodeID != prev.NodeID || stream.UpdatedAt != prev.UpdatedAt ||
			stream.State != prev.State || stream.EventSeq != prev.EventSeq ||
			stream.IntentRevision != prev.IntentRevision || stream.PlanRevision != prev.PlanRevision {
			s.dirtyLeases[key.id] = struct{}{}
		}
	}
	if existed && prev.UserID > 0 && prev.UserID != stream.UserID {
		if set := s.activeByUser[prev.UserID]; set != nil {
			delete(set, key)
			if len(set) == 0 {
				delete(s.activeByUser, prev.UserID)
			}
		}
	}
	s.active[key] = stream
	if stream.UserID > 0 && (!existed || prev.UserID != stream.UserID) {
		set := s.activeByUser[stream.UserID]
		if set == nil {
			set = make(map[streamKey]struct{})
			s.activeByUser[stream.UserID] = set
		}
		set[key] = struct{}{}
	}
}

// Caller must hold s.activeMu.
func (s *Service) deleteActiveLocked(key streamKey) (ActiveStream, bool) {
	prev, existed := s.active[key]
	delete(s.active, key)
	if key.playback {
		delete(s.dirtyLeases, key.id)
	}
	delete(s.lastBroadcast, key)
	if existed && prev.UserID > 0 {
		if set := s.activeByUser[prev.UserID]; set != nil {
			delete(set, key)
			if len(set) == 0 {
				delete(s.activeByUser, prev.UserID)
			}
		}
	}
	return prev, existed
}

func (s *Service) isTerminal(playbackID int64) bool {
	if playbackID <= 0 {
		return false
	}
	s.fenceMu.RLock()
	_, ok := s.terminalFence[playbackID]
	s.fenceMu.RUnlock()
	return ok
}

func (s *Service) markTerminal(playbackID, ts int64) {
	if playbackID <= 0 {
		return
	}
	if ts <= 0 {
		ts = time.Now().UTC().UnixMilli()
	}
	s.fenceMu.Lock()
	defer s.fenceMu.Unlock()
	if cur, ok := s.terminalFence[playbackID]; ok {
		if ts > cur {
			s.terminalFence[playbackID] = ts
		}
		return
	}
	limit := s.maxTerminalEntries
	if limit <= 0 {
		limit = maxTrackedCritical
	}
	if len(s.terminalFence) >= limit {
		pruneOldestInt64Map(s.terminalFence, limit)
	}
	s.terminalFence[playbackID] = ts
}

func (s *Service) purgePendingForPlayback(stream ActiveStream) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	// Terminal announcements include the user/item key. A different tab
	// may already own the same item, so match the exact playback as well.
	k := userItemKey{userID: stream.UserID, itemID: stream.ItemID}
	if d, ok := s.pendingProgress[k]; ok && d.PlaybackID == stream.PlaybackID {
		delete(s.pendingProgress, k)
	}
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
		pruneOldestInt64Map(s.lastCritical, limit)
	}
	s.lastCritical[key] = ts
}

// Caller must hold s.pendingMu.
func (s *Service) recordOwnerLocked(key userItemKey, version, updatedMS int64) {
	if version <= 0 {
		return
	}
	if updatedMS <= 0 {
		updatedMS = time.Now().UTC().UnixMilli()
	}
	if cur, ok := s.ownerByItem[key]; ok {
		if version > cur.version {
			s.ownerByItem[key] = ownerRecord{version: version, updatedMS: updatedMS}
		} else if updatedMS > cur.updatedMS {
			cur.updatedMS = updatedMS
			s.ownerByItem[key] = cur
		}
		return
	}
	limit := s.maxCriticalEntries
	if limit <= 0 {
		limit = maxTrackedCritical
	}
	if len(s.ownerByItem) >= limit {
		s.pruneOldestOwnersLocked(limit)
	}
	s.ownerByItem[key] = ownerRecord{version: version, updatedMS: updatedMS}
}

func (s *Service) pruneOldestOwnersLocked(limit int) {
	n := len(s.ownerByItem)
	if n == 0 {
		return
	}
	evictCount := max(limit/4, 1)
	keep := max(limit-evictCount, 0)
	if n <= keep {
		return
	}
	vals := make([]int64, 0, n)
	for _, v := range s.ownerByItem {
		vals = append(vals, v.updatedMS)
	}
	slices.Sort(vals)
	cutoff := vals[n-keep-1]
	for k, v := range s.ownerByItem {
		if v.updatedMS < cutoff {
			delete(s.ownerByItem, k)
		}
	}
	if len(s.ownerByItem) > keep {
		for k, v := range s.ownerByItem {
			if v.updatedMS == cutoff {
				delete(s.ownerByItem, k)
				if len(s.ownerByItem) <= keep {
					break
				}
			}
		}
	}
}

func pruneOldestInt64Map[K comparable](m map[K]int64, limit int) {
	n := len(m)
	if n == 0 {
		return
	}
	evictCount := max(limit/4, 1)
	keep := max(limit-evictCount, 0)
	if n <= keep {
		return
	}
	vals := make([]int64, 0, n)
	for _, v := range m {
		vals = append(vals, v)
	}
	slices.Sort(vals)
	cutoff := vals[n-keep-1]

	for k, v := range m {
		if v < cutoff {
			delete(m, k)
		}
	}
	if len(m) > keep {
		for k, v := range m {
			if v == cutoff {
				delete(m, k)
				if len(m) <= keep {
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

	if st.ResumeOwnerVersion > 0 {
		s.recordOwnerLocked(key, st.ResumeOwnerVersion, ts)
	}
	if st.TerminalPlaybackID > 0 {
		if cur, ok := s.pendingProgress[key]; ok && cur.PlaybackID == st.TerminalPlaybackID {
			delete(s.pendingProgress, key)
		}
	}

	if critTS, ok := s.lastCritical[key]; ok && ts > 0 && ts < critTS {
		return false
	}
	s.recordCriticalLocked(key, ts)
	if cur, ok := s.pendingProgress[key]; ok &&
		((st.LastPlayedUnix > 0 && cur.LastPlayedUnix <= st.LastPlayedUnix) ||
			(st.ResumeOwnerVersion > 0 && cur.OwnerVersion > 0 && cur.OwnerVersion <= st.ResumeOwnerVersion)) {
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
			if !msg.Remove && !msg.Terminal {
				return
			}
		}
	}
	_ = s.eventBus.Publish(ctx, bus.TopicLiveSession, msg)
}

func (s *Service) pruneActive(now time.Time) {
	cutoff := now.Add(-s.cfg.ActiveTTL).Unix()
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if len(s.active) == 0 || s.oldestActive >= cutoff {
		return
	}
	var oldest int64
	found := false
	for k, st := range s.active {
		if st.UpdatedAt < cutoff {
			s.deleteActiveLocked(k)
		} else if !found || st.UpdatedAt < oldest {
			oldest, found = st.UpdatedAt, true
		}
	}
	s.oldestActive = oldest
}

func firstPositive(a, b int64) int64 {
	if a > 0 {
		return a
	}
	return b
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
