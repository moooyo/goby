package apiv1

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/wshub"
)

const (
	defaultEventsPingInterval = wshub.DefaultPingInterval
	defaultEventsReadTimeout  = wshub.DefaultReadTimeout
	defaultEventsWriteTimeout = wshub.DefaultWriteTimeout
	eventsMaxInboundBytes     = 64 * 1024
	eventsOutboundQueueCap    = wshub.DefaultQueueCap
)

// RealtimeEventType enumerates native /api/v1/events WebSocket event discriminators.
type RealtimeEventType string

const (
	EventTypeConnected           RealtimeEventType = "connected"
	EventTypePong                RealtimeEventType = "pong"
	EventTypeCatalogChanged      RealtimeEventType = "catalog_changed"
	EventTypePlaystateChanged    RealtimeEventType = "playstate_changed"
	EventTypeSessionRevoked      RealtimeEventType = "session_revoked"
	EventTypeLiveSessionsChanged RealtimeEventType = "live_sessions_changed"
	EventTypeWorkersChanged      RealtimeEventType = "workers_changed"
	EventTypeJobsChanged         RealtimeEventType = "jobs_changed"
)

// RealtimeEvent is the protocol-neutral JSON envelope pushed over GET /api/v1/events.
// All timestamps and durations use milliseconds and entity IDs use int64.
type RealtimeEvent struct {
	Type           RealtimeEventType `json:"type"`
	TimestampMS    int64             `json:"timestamp_ms"`
	SessionID      int64             `json:"session_id,omitempty"`
	LibraryID      int64             `json:"library_id,omitempty"`
	LibraryDeleted bool              `json:"library_deleted,omitempty"`
	ItemID         int64             `json:"item_id,omitempty"`
	ItemIDs        []int64           `json:"item_ids,omitempty"`
	Upserted       int               `json:"upserted,omitempty"`
	MarkedMissing  int               `json:"marked_missing,omitempty"`
	PositionMS     *int64            `json:"position_ms,omitempty"`
	Watched        *bool             `json:"watched,omitempty"`
	Favorite       *bool             `json:"favorite,omitempty"`
	PlayCount      *int32            `json:"play_count,omitempty"`
	LastPlayedUnix *int64            `json:"last_played_unix,omitempty"`
	Reason         string            `json:"reason,omitempty"`
}

type eventsInboundMsg struct {
	Type string `json:"type"`
}

type catalogDeltaBusPayload struct {
	LibraryID     int64           `json:"library_id"`
	ItemID        int64           `json:"item_id"`
	ItemIDs       []int64         `json:"item_ids"`
	Upserted      int             `json:"upserted"`
	MarkedMissing int             `json:"marked_missing"`
	Deleted       json.RawMessage `json:"deleted"`
	AssetOnly     bool            `json:"asset_only"`
	Reason        string          `json:"reason"`
}

type eventWSConn struct {
	conn      *wshub.Conn
	sessionID int64
	userID    int64
	isAdmin   bool
	access    catalog.UserAccess
}

type eventHub struct {
	eventBus       bus.Bus
	now            func() time.Time
	pingInterval   time.Duration
	readTimeout    time.Duration
	trustedProxies atomic.Pointer[wshub.TrustedProxySet]
	hub            *wshub.Hub[*eventWSConn]

	unsubMu          sync.Mutex
	unsubPlaystate   func()
	unsubRevocation  func()
	unsubLiveSession func()
	unsubWorkerState func()
	unsubJobsWakeup  func()
}

func newEventHub(eventBus bus.Bus, nowFn func() time.Time, pingInterval, readTimeout time.Duration) *eventHub {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if pingInterval <= 0 {
		pingInterval = defaultEventsPingInterval
	}
	if readTimeout <= 0 {
		readTimeout = defaultEventsReadTimeout
	}
	hub := &eventHub{
		eventBus:     eventBus,
		now:          nowFn,
		pingInterval: pingInterval,
		readTimeout:  readTimeout,
		hub:          wshub.NewHub[*eventWSConn](),
	}
	hub.trustedProxies.Store(wshub.NewTrustedProxySet(nil))
	if eventBus != nil {
		hub.subscribeBus()
	}
	return hub
}

func (hub *eventHub) setTrustedProxies(entries []string) {
	hub.trustedProxies.Store(wshub.NewTrustedProxySet(entries))
}

func (hub *eventHub) validateOrigin(r *http.Request) error {
	return hub.trustedProxies.Load().ValidateOrigin(r)
}

// SetTrustedProxies configures the trusted reverse-proxy IPs/CIDRs authorized
// to supply X-Forwarded-Proto when validating WebSocket upgrade origins.
func (h *Handler) SetTrustedProxies(entries []string) {
	if h == nil || h.events == nil {
		return
	}
	h.events.setTrustedProxies(entries)
}

// NotifyCatalogProjected pushes post-projection catalog.changed events to
// authorized local WebSocket clients strictly after the outbox projector has
// committed Tantivy and invalidated local caches. Initial cold-start / full-reset
// batches are suppressed so startup never floods connected clients.
func (h *Handler) NotifyCatalogProjected(batch catalog.CatalogProjectionBatch) {
	if h == nil || h.events == nil || batch.InitialCatchUp || batch.FullReset {
		return
	}
	for _, lib := range batch.Libraries {
		itemIDs := make([]int64, 0, len(lib.UpsertedItemIDs)+len(lib.DeletedItemIDs)+len(lib.InvalidatedItems))
		itemIDs = append(itemIDs, lib.UpsertedItemIDs...)
		itemIDs = append(itemIDs, lib.DeletedItemIDs...)
		itemIDs = append(itemIDs, lib.InvalidatedItems...)
		if lib.AssetOnly && len(itemIDs) == 0 {
			continue
		}
		var deletedRaw json.RawMessage
		if lib.Deleted {
			deletedRaw = json.RawMessage("true")
		}
		var singleItemID int64
		if len(itemIDs) == 1 {
			singleItemID = itemIDs[0]
		}
		h.events.pushCatalogChanged(catalogDeltaBusPayload{
			LibraryID: lib.LibraryID,
			Deleted:   deletedRaw,
			ItemID:    singleItemID,
			ItemIDs:   itemIDs,
			Upserted:  len(lib.UpsertedItemIDs),
			Reason:    batch.Reason,
		})
	}
}

func (hub *eventHub) subscribeBus() {
	hub.unsubMu.Lock()
	defer hub.unsubMu.Unlock()

	hub.unsubPlaystate = hub.eventBus.Subscribe(bus.TopicPlaystate, func(_ context.Context, ev bus.Event) {
		if len(ev.Payload) == 0 {
			return
		}
		var st playstate.ItemState
		if err := json.Unmarshal(ev.Payload, &st); err != nil {
			return
		}
		hub.pushPlaystateChanged(st)
	})

	hub.unsubRevocation = hub.eventBus.Subscribe(bus.TopicRevocation, func(_ context.Context, ev bus.Event) {
		if len(ev.Payload) == 0 {
			return
		}
		var entry identity.RevocationEntry
		if err := json.Unmarshal(ev.Payload, &entry); err != nil || entry.Clear || entry.RefreshTokenOnly {
			return
		}
		switch {
		case entry.Scope == identity.RevocationSession && entry.TargetID > 0:
			hub.revokeSession(entry.TargetID, "session_revoked")
		case entry.AuthState != nil && entry.AuthState.Disabled && entry.AuthState.UserID > 0:
			hub.revokeUser(entry.AuthState.UserID, "user_disabled")
		case entry.Scope == identity.RevocationPolicy && entry.TargetID > 0:
			hub.revokeUser(entry.TargetID, "policy_updated")
		case entry.Scope == identity.RevocationUser && entry.AuthState == nil && entry.TargetID > 0:
			hub.revokeUser(entry.TargetID, "user_revoked")
		}
	})

	hub.unsubLiveSession = hub.eventBus.Subscribe(bus.TopicLiveSession, func(_ context.Context, _ bus.Event) {
		hub.pushAdminSignal(EventTypeLiveSessionsChanged)
	})
	hub.unsubWorkerState = hub.eventBus.Subscribe(bus.TopicWorkerState, func(_ context.Context, _ bus.Event) {
		hub.pushAdminSignal(EventTypeWorkersChanged)
	})
	hub.unsubJobsWakeup = hub.eventBus.Subscribe(bus.TopicJobsWakeup, func(_ context.Context, _ bus.Event) {
		hub.pushAdminSignal(EventTypeJobsChanged)
	})
}

func (hub *eventHub) Close() error {
	if hub == nil {
		return nil
	}
	hub.unsubMu.Lock()
	unsubPS := hub.unsubPlaystate
	unsubRev := hub.unsubRevocation
	unsubLive := hub.unsubLiveSession
	unsubWorker := hub.unsubWorkerState
	unsubJobs := hub.unsubJobsWakeup
	hub.unsubPlaystate = nil
	hub.unsubRevocation = nil
	hub.unsubLiveSession = nil
	hub.unsubWorkerState = nil
	hub.unsubJobsWakeup = nil
	hub.unsubMu.Unlock()

	if unsubPS != nil {
		unsubPS()
	}
	if unsubRev != nil {
		unsubRev()
	}
	if unsubLive != nil {
		unsubLive()
	}
	if unsubWorker != nil {
		unsubWorker()
	}
	if unsubJobs != nil {
		unsubJobs()
	}

	for _, wc := range hub.hub.CloseAll() {
		wc.conn.Close(websocket.StatusGoingAway, "server shutting down")
	}
	return nil
}

func (hub *eventHub) pushCatalogChanged(delta catalogDeltaBusPayload) {
	if delta.AssetOnly {
		return
	}

	libraryDeleted := false
	if len(delta.Deleted) > 0 {
		var b bool
		if err := json.Unmarshal(delta.Deleted, &b); err == nil && b {
			libraryDeleted = true
		}
	}

	seen := make(map[int64]struct{}, len(delta.ItemIDs)+1)
	itemIDs := make([]int64, 0, len(delta.ItemIDs)+1)
	addItem := func(id int64) {
		if id <= 0 {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		itemIDs = append(itemIDs, id)
	}
	addItem(delta.ItemID)
	for _, id := range delta.ItemIDs {
		addItem(id)
	}

	if delta.LibraryID <= 0 && len(itemIDs) == 0 && !libraryDeleted {
		return
	}

	targets := hub.hub.Match(func(wc *eventWSConn) bool {
		return delta.LibraryID <= 0 || wc.access.AllowsLibrary(delta.LibraryID)
	})
	if len(targets) == 0 {
		return
	}

	ev := RealtimeEvent{
		Type:           EventTypeCatalogChanged,
		TimestampMS:    hub.now().UnixMilli(),
		LibraryID:      delta.LibraryID,
		LibraryDeleted: libraryDeleted,
		ItemID:         delta.ItemID,
		ItemIDs:        itemIDs,
		Upserted:       delta.Upserted,
		MarkedMissing:  delta.MarkedMissing,
		Reason:         strings.TrimSpace(delta.Reason),
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	for _, wc := range targets {
		wc.conn.TrySend(raw)
	}
}

func (hub *eventHub) pushPlaystateChanged(st playstate.ItemState) {
	if st.UserID <= 0 || st.ItemID <= 0 {
		return
	}

	targets := hub.hub.Match(func(wc *eventWSConn) bool {
		return wc.userID == st.UserID
	})
	if len(targets) == 0 {
		return
	}

	posMS := st.PositionMS
	watched := st.Watched
	favorite := st.Favorite
	playCount := st.PlayCount
	var lastPlayed *int64
	if st.LastPlayedUnix > 0 {
		v := st.LastPlayedUnix
		lastPlayed = &v
	}

	ev := RealtimeEvent{
		Type:           EventTypePlaystateChanged,
		TimestampMS:    hub.now().UnixMilli(),
		ItemID:         st.ItemID,
		PositionMS:     &posMS,
		Watched:        &watched,
		Favorite:       &favorite,
		PlayCount:      &playCount,
		LastPlayedUnix: lastPlayed,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	for _, wc := range targets {
		wc.conn.TrySend(raw)
	}
}

func (hub *eventHub) revokeSession(sessionID int64, reason string) {
	if hub == nil || sessionID <= 0 {
		return
	}
	targets := hub.hub.RemoveSession(sessionID)
	if len(targets) == 0 {
		return
	}
	raw, _ := json.Marshal(RealtimeEvent{
		Type:        EventTypeSessionRevoked,
		TimestampMS: hub.now().UnixMilli(),
		SessionID:   sessionID,
		Reason:      reason,
	})
	for _, wc := range targets {
		wc.conn.TrySendAndClose(raw, websocket.StatusPolicyViolation, reason)
	}
}

func (hub *eventHub) revokeUser(userID int64, reason string) {
	if hub == nil || userID <= 0 {
		return
	}
	targets := hub.hub.RemoveMatching(func(wc *eventWSConn) bool {
		return wc.userID == userID
	})
	if len(targets) == 0 {
		return
	}
	raw, _ := json.Marshal(RealtimeEvent{
		Type:        EventTypeSessionRevoked,
		TimestampMS: hub.now().UnixMilli(),
		Reason:      reason,
	})
	for _, wc := range targets {
		wc.conn.TrySendAndClose(raw, websocket.StatusPolicyViolation, reason)
	}
}

// pushAdminSignal fans out lightweight cluster telemetry wakeups strictly to
// authenticated administrator connections (never to standard playback users).
func (hub *eventHub) pushAdminSignal(eventType RealtimeEventType) {
	targets := hub.hub.Match(func(wc *eventWSConn) bool {
		return wc.isAdmin
	})
	if len(targets) == 0 {
		return
	}
	raw, err := json.Marshal(RealtimeEvent{
		Type:        eventType,
		TimestampMS: hub.now().UnixMilli(),
	})
	if err != nil {
		return
	}
	for _, wc := range targets {
		wc.conn.TrySend(raw)
	}
}

// handleEvents upgrades GET /api/v1/events to an RFC 6455 WebSocket stream
// delivering RBAC-filtered catalog, playstate, and session revocation events.
func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if h.identity == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
		return
	}
	if err := h.events.validateOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, "forbidden_origin", "cross-origin WebSocket connection rejected")
		return
	}
	tok, ok := extractEventsToken(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
		return
	}
	principal, err := h.identity.ResolveToken(r.Context(), tok)
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrDisabled):
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, identity.ErrUnauthorized):
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session token")
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
		}
		return
	}

	rawConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin already validated by wshub.TrustedProxySet.ValidateOrigin.
	})
	if err != nil {
		return
	}
	rawConn.SetReadLimit(eventsMaxInboundBytes)

	wc := &eventWSConn{
		conn:      wshub.NewConn(rawConn, eventsOutboundQueueCap, defaultEventsWriteTimeout),
		sessionID: principal.SessionID,
		userID:    principal.User.ID,
		isAdmin:   principal.User.IsAdmin(),
		access:    userAccessFromPrincipal(principal),
	}

	if !h.events.hub.Register(wc.sessionID, wc) {
		wc.conn.Close(websocket.StatusGoingAway, "server shutting down")
		return
	}
	defer func() {
		h.events.hub.Unregister(wc.sessionID, wc)
		wc.conn.Close(websocket.StatusNormalClosure, "")
	}()

	// Enqueue initial connected handshake event.
	if hello, err := json.Marshal(RealtimeEvent{
		Type:        EventTypeConnected,
		TimestampMS: h.now().UnixMilli(),
		SessionID:   principal.SessionID,
	}); err == nil {
		wc.conn.TrySend(hello)
	}

	h.serveEventsLoop(r.Context(), wc)
}

func (h *Handler) serveEventsLoop(parentCtx context.Context, wc *eventWSConn) {
	connCtx, cancel := context.WithCancel(parentCtx)

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		wc.conn.RunWriteLoop(connCtx)
	}()

	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		wc.conn.RunPingLoop(connCtx, h.events.pingInterval, h.events.readTimeout)
	}()

	defer func() {
		cancel()
		wc.conn.Close(websocket.StatusNormalClosure, "")
		<-pingDone
		<-writerDone
	}()

	for {
		msgType, payload, err := wc.conn.Read(connCtx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText || len(payload) == 0 {
			continue
		}
		var msg eventsInboundMsg
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(msg.Type), "ping") {
			if pong, err := json.Marshal(RealtimeEvent{
				Type:        EventTypePong,
				TimestampMS: h.now().UnixMilli(),
			}); err == nil {
				wc.conn.TrySend(pong)
			}
		}
	}
}

// extractEventsToken reads the bearer token from the Authorization header first,
// falling back to the ?access_token= query parameter for browser WebSocket upgrades.
func extractEventsToken(r *http.Request) (string, bool) {
	if tok, ok := extractBearerToken(r.Header.Get("Authorization")); ok {
		return tok, true
	}
	if tok := strings.TrimSpace(r.URL.Query().Get("access_token")); tok != "" {
		return tok, true
	}
	return "", false
}
