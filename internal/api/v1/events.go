package apiv1

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	defaultEventsPingInterval = 30 * time.Second
	defaultEventsReadTimeout  = 75 * time.Second
	defaultEventsWriteTimeout = 5 * time.Second
	eventsMaxInboundBytes     = 64 * 1024
	eventsOutboundQueueCap    = 64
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

type wsOutboundFrame struct {
	payload     []byte
	closeStatus websocket.StatusCode
	closeReason string
}

type eventWSConn struct {
	conn      *websocket.Conn
	cancel    context.CancelFunc
	sendCh    chan wsOutboundFrame
	sessionID int64
	userID    int64
	isAdmin   bool
	access    catalog.UserAccess
	closeOnce sync.Once
}

func (c *eventWSConn) close(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		_ = c.conn.Close(code, reason)
		c.cancel()
	})
}

func (c *eventWSConn) closeNow() {
	c.closeOnce.Do(func() {
		_ = c.conn.CloseNow()
		c.cancel()
	})
}

func (c *eventWSConn) enqueue(frame wsOutboundFrame) bool {
	select {
	case c.sendCh <- frame:
		return true
	default:
		// Slow or stalled consumer: disconnect cleanly instead of blocking bus fan-out.
		c.closeNow()
		return false
	}
}

type eventHub struct {
	eventBus     bus.Bus
	now          func() time.Time
	pingInterval time.Duration
	readTimeout  time.Duration

	mu     sync.RWMutex
	closed bool
	conns  map[int64]map[*eventWSConn]struct{} // sessionID -> connections

	unsubMu          sync.Mutex
	unsubCatalog     func()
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
		conns:        make(map[int64]map[*eventWSConn]struct{}),
	}
	if eventBus != nil {
		hub.subscribeBus()
	}
	return hub
}

func (hub *eventHub) subscribeBus() {
	hub.unsubMu.Lock()
	defer hub.unsubMu.Unlock()

	hub.unsubCatalog = hub.eventBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
		if len(ev.Payload) == 0 {
			return
		}
		var delta catalogDeltaBusPayload
		if err := json.Unmarshal(ev.Payload, &delta); err != nil {
			return
		}
		hub.pushCatalogChanged(delta)
	})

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
		if err := json.Unmarshal(ev.Payload, &entry); err != nil || entry.Clear {
			return
		}
		switch {
		case entry.Scope == identity.RevocationSession && entry.TargetID > 0:
			hub.revokeSession(entry.TargetID, "session_revoked")
		case entry.AuthState != nil && entry.AuthState.Disabled && entry.AuthState.UserID > 0:
			hub.revokeUser(entry.AuthState.UserID, "user_disabled")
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
	unsubCat := hub.unsubCatalog
	unsubPS := hub.unsubPlaystate
	unsubRev := hub.unsubRevocation
	unsubLive := hub.unsubLiveSession
	unsubWorker := hub.unsubWorkerState
	unsubJobs := hub.unsubJobsWakeup
	hub.unsubCatalog = nil
	hub.unsubPlaystate = nil
	hub.unsubRevocation = nil
	hub.unsubLiveSession = nil
	hub.unsubWorkerState = nil
	hub.unsubJobsWakeup = nil
	hub.unsubMu.Unlock()

	if unsubCat != nil {
		unsubCat()
	}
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

	hub.mu.Lock()
	hub.closed = true
	targets := make([]*eventWSConn, 0)
	for _, set := range hub.conns {
		for wc := range set {
			targets = append(targets, wc)
		}
	}
	hub.conns = nil
	hub.mu.Unlock()

	for _, wc := range targets {
		wc.close(websocket.StatusGoingAway, "server shutting down")
	}
	return nil
}

func (hub *eventHub) register(wc *eventWSConn) bool {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed {
		return false
	}
	if hub.conns == nil {
		hub.conns = make(map[int64]map[*eventWSConn]struct{})
	}
	set := hub.conns[wc.sessionID]
	if set == nil {
		set = make(map[*eventWSConn]struct{})
		hub.conns[wc.sessionID] = set
	}
	set[wc] = struct{}{}
	return true
}

func (hub *eventHub) unregister(wc *eventWSConn) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if set, ok := hub.conns[wc.sessionID]; ok {
		delete(set, wc)
		if len(set) == 0 {
			delete(hub.conns, wc.sessionID)
		}
	}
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

	hub.mu.RLock()
	var targets []*eventWSConn
	for _, set := range hub.conns {
		for wc := range set {
			if delta.LibraryID <= 0 || wc.access.AllowsLibrary(delta.LibraryID) {
				targets = append(targets, wc)
			}
		}
	}
	hub.mu.RUnlock()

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
	frame := wsOutboundFrame{payload: raw}
	for _, wc := range targets {
		wc.enqueue(frame)
	}
}

func (hub *eventHub) pushPlaystateChanged(st playstate.ItemState) {
	if st.UserID <= 0 || st.ItemID <= 0 {
		return
	}

	hub.mu.RLock()
	var targets []*eventWSConn
	for _, set := range hub.conns {
		for wc := range set {
			if wc.userID == st.UserID {
				targets = append(targets, wc)
			}
		}
	}
	hub.mu.RUnlock()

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
	frame := wsOutboundFrame{payload: raw}
	for _, wc := range targets {
		wc.enqueue(frame)
	}
}

func (hub *eventHub) revokeSession(sessionID int64, reason string) {
	if hub == nil || sessionID <= 0 {
		return
	}
	hub.mu.Lock()
	set := hub.conns[sessionID]
	delete(hub.conns, sessionID)
	hub.mu.Unlock()

	if len(set) == 0 {
		return
	}
	raw, _ := json.Marshal(RealtimeEvent{
		Type:        EventTypeSessionRevoked,
		TimestampMS: hub.now().UnixMilli(),
		SessionID:   sessionID,
		Reason:      reason,
	})
	frame := wsOutboundFrame{
		payload:     raw,
		closeStatus: websocket.StatusPolicyViolation,
		closeReason: reason,
	}
	for wc := range set {
		wc.enqueue(frame)
	}
}

func (hub *eventHub) revokeUser(userID int64, reason string) {
	if hub == nil || userID <= 0 {
		return
	}
	hub.mu.Lock()
	var targets []*eventWSConn
	for sid, set := range hub.conns {
		for wc := range set {
			if wc.userID == userID {
				targets = append(targets, wc)
				delete(set, wc)
			}
		}
		if len(set) == 0 {
			delete(hub.conns, sid)
		}
	}
	hub.mu.Unlock()

	if len(targets) == 0 {
		return
	}
	raw, _ := json.Marshal(RealtimeEvent{
		Type:        EventTypeSessionRevoked,
		TimestampMS: hub.now().UnixMilli(),
		Reason:      reason,
	})
	frame := wsOutboundFrame{
		payload:     raw,
		closeStatus: websocket.StatusPolicyViolation,
		closeReason: reason,
	}
	for _, wc := range targets {
		wc.enqueue(frame)
	}
}

// pushAdminSignal fans out lightweight cluster telemetry wakeups strictly to
// authenticated administrator connections (never to standard playback users).
func (hub *eventHub) pushAdminSignal(eventType RealtimeEventType) {
	hub.mu.RLock()
	var targets []*eventWSConn
	for _, set := range hub.conns {
		for wc := range set {
			if wc.isAdmin {
				targets = append(targets, wc)
			}
		}
	}
	hub.mu.RUnlock()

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
	frame := wsOutboundFrame{payload: raw}
	for _, wc := range targets {
		wc.enqueue(frame)
	}
}

// handleEvents upgrades GET /api/v1/events to an RFC 6455 WebSocket stream
// delivering RBAC-filtered catalog, playstate, and session revocation events.
func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if h.identity == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
		return
	}
	if !validateWebSocketOrigin(r) {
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

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin already validated by validateWebSocketOrigin.
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(eventsMaxInboundBytes)

	connCtx, cancel := context.WithCancel(r.Context())
	wc := &eventWSConn{
		conn:      conn,
		cancel:    cancel,
		sendCh:    make(chan wsOutboundFrame, eventsOutboundQueueCap),
		sessionID: principal.SessionID,
		userID:    principal.User.ID,
		isAdmin:   principal.User.IsAdmin(),
		access:    userAccessFromPrincipal(principal),
	}

	if !h.events.register(wc) {
		wc.close(websocket.StatusGoingAway, "server shutting down")
		return
	}
	defer func() {
		h.events.unregister(wc)
		wc.close(websocket.StatusNormalClosure, "")
	}()

	// Enqueue initial connected handshake event.
	if hello, err := json.Marshal(RealtimeEvent{
		Type:        EventTypeConnected,
		TimestampMS: h.now().UnixMilli(),
		SessionID:   principal.SessionID,
	}); err == nil {
		wc.enqueue(wsOutboundFrame{payload: hello})
	}

	h.serveEventsLoop(connCtx, wc)
}

func (h *Handler) serveEventsLoop(connCtx context.Context, wc *eventWSConn) {
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-connCtx.Done():
				return
			case frame := <-wc.sendCh:
				if len(frame.payload) > 0 {
					wCtx, wCancel := context.WithTimeout(connCtx, defaultEventsWriteTimeout)
					err := wc.conn.Write(wCtx, websocket.MessageText, frame.payload)
					wCancel()
					if err != nil {
						wc.closeNow()
						return
					}
				}
				if frame.closeStatus != 0 {
					wc.close(frame.closeStatus, frame.closeReason)
					return
				}
			}
		}
	}()

	stopPing := make(chan struct{})
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(h.events.pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-connCtx.Done():
				return
			case <-ticker.C:
				pCtx, pCancel := context.WithTimeout(connCtx, h.events.readTimeout)
				err := wc.conn.Ping(pCtx)
				pCancel()
				if err != nil {
					wc.closeNow()
					return
				}
			}
		}
	}()

	defer func() {
		close(stopPing)
		wc.close(websocket.StatusNormalClosure, "")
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
				wc.enqueue(wsOutboundFrame{payload: pong})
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

func validateWebSocketOrigin(r *http.Request) bool {
	rawOrigin := strings.TrimSpace(r.Header.Get("Origin"))
	if rawOrigin == "" {
		// Non-browser native clients omit Origin.
		return true
	}
	u, err := url.Parse(rawOrigin)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return false
	}
	reqHost := strings.TrimSpace(r.Host)
	if reqHost == "" {
		return false
	}
	return sameOriginHost(u.Host, scheme, reqHost, requestScheme(r))
}

func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); strings.EqualFold(proto, "https") {
		return "https"
	}
	return "http"
}

func sameOriginHost(originHost, originScheme, reqHost, reqScheme string) bool {
	if !strings.EqualFold(originScheme, reqScheme) {
		return false
	}
	oHost, oPort := splitHostDefaultPort(originHost, originScheme)
	rHost, rPort := splitHostDefaultPort(reqHost, reqScheme)
	return strings.EqualFold(oHost, rHost) && oPort == rPort
}

func splitHostDefaultPort(hostport, scheme string) (string, string) {
	defaultPort := "80"
	if strings.EqualFold(scheme, "https") {
		defaultPort = "443"
	}
	h, p, err := net.SplitHostPort(hostport)
	if err == nil {
		if p == "" {
			p = defaultPort
		}
		return strings.Trim(h, "[]"), p
	}
	// Bare host (IPv4, hostname, or bracketed IPv6 without port).
	if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		return strings.Trim(hostport, "[]"), defaultPort
	}
	if _, convErr := strconv.Atoi(hostport); convErr == nil {
		return hostport, defaultPort
	}
	return hostport, defaultPort
}
