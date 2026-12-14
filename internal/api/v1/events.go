package apiv1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	defaultEventsPingInterval = 30 * time.Second
	eventsOutboundQueueCap    = 64
)

// RealtimeEventType enumerates native /api/v1/events SSE event discriminators.
type RealtimeEventType string

const (
	EventTypeConnected           RealtimeEventType = "connected"
	EventTypeCatalogChanged      RealtimeEventType = "catalog_changed"
	EventTypePlaystateChanged    RealtimeEventType = "playstate_changed"
	EventTypeSessionRevoked      RealtimeEventType = "session_revoked"
	EventTypeLiveSessionsChanged RealtimeEventType = "live_sessions_changed"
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

type sseClient struct {
	sessionID int64
	userID    int64
	isAdmin   bool
	access    catalog.UserAccess
	ch        chan []byte
	done      chan struct{}
	closeOnce sync.Once
}

func (c *sseClient) trySend(raw []byte) {
	select {
	case <-c.done:
	case c.ch <- raw:
	default:
	}
}

func (c *sseClient) close() {
	c.closeOnce.Do(func() { close(c.done) })
}

type eventHub struct {
	eventBus     bus.Bus
	now          func() time.Time
	pingInterval time.Duration

	mu      sync.RWMutex
	closed  bool
	clients map[*sseClient]struct{}

	unsubMu          sync.Mutex
	unsubPlaystate   func()
	unsubRevocation  func()
	unsubLiveSession func()
	unsubJobsWakeup  func()
}

func newEventHub(eventBus bus.Bus, nowFn func() time.Time, pingInterval, _ time.Duration) *eventHub {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if pingInterval <= 0 {
		pingInterval = defaultEventsPingInterval
	}
	hub := &eventHub{
		eventBus:     eventBus,
		now:          nowFn,
		pingInterval: pingInterval,
		clients:      make(map[*sseClient]struct{}),
	}
	if eventBus != nil {
		hub.subscribeBus()
	}
	return hub
}

// SetTrustedProxies is a no-op retained for Handler wiring compatibility.
func (h *Handler) SetTrustedProxies(_ []string) {}

// NotifyCatalogProjected pushes post-projection catalog_changed events to
// authorized connected SSE clients.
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

func (hub *eventHub) register(c *sseClient) bool {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed {
		return false
	}
	hub.clients[c] = struct{}{}
	return true
}

func (hub *eventHub) unregister(c *sseClient) {
	hub.mu.Lock()
	delete(hub.clients, c)
	hub.mu.Unlock()
}

func (hub *eventHub) match(pred func(*sseClient) bool) []*sseClient {
	hub.mu.RLock()
	defer hub.mu.RUnlock()
	var out []*sseClient
	for c := range hub.clients {
		if pred(c) {
			out = append(out, c)
		}
	}
	return out
}

func (hub *eventHub) removeMatching(pred func(*sseClient) bool) []*sseClient {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	var out []*sseClient
	for c := range hub.clients {
		if pred(c) {
			delete(hub.clients, c)
			out = append(out, c)
		}
	}
	return out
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
	hub.unsubJobsWakeup = hub.eventBus.Subscribe(bus.TopicJobsWakeup, func(_ context.Context, _ bus.Event) {
		hub.pushAdminSignal(EventTypeJobsChanged)
	})
}

func (hub *eventHub) Close() error {
	if hub == nil {
		return nil
	}
	hub.unsubMu.Lock()
	unsubs := []func(){hub.unsubPlaystate, hub.unsubRevocation, hub.unsubLiveSession, hub.unsubJobsWakeup}
	hub.unsubPlaystate = nil
	hub.unsubRevocation = nil
	hub.unsubLiveSession = nil
	hub.unsubJobsWakeup = nil
	hub.unsubMu.Unlock()
	for _, fn := range unsubs {
		if fn != nil {
			fn()
		}
	}

	hub.mu.Lock()
	hub.closed = true
	clients := make([]*sseClient, 0, len(hub.clients))
	for c := range hub.clients {
		clients = append(clients, c)
		delete(hub.clients, c)
	}
	hub.mu.Unlock()
	for _, c := range clients {
		c.close()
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

	targets := hub.match(func(c *sseClient) bool {
		return delta.LibraryID <= 0 || c.access.AllowsLibrary(delta.LibraryID)
	})
	if len(targets) == 0 {
		return
	}

	raw, err := json.Marshal(RealtimeEvent{
		Type:           EventTypeCatalogChanged,
		TimestampMS:    hub.now().UnixMilli(),
		LibraryID:      delta.LibraryID,
		LibraryDeleted: libraryDeleted,
		ItemID:         delta.ItemID,
		ItemIDs:        itemIDs,
		Upserted:       delta.Upserted,
		MarkedMissing:  delta.MarkedMissing,
		Reason:         strings.TrimSpace(delta.Reason),
	})
	if err != nil {
		return
	}
	for _, c := range targets {
		c.trySend(raw)
	}
}

func (hub *eventHub) pushPlaystateChanged(st playstate.ItemState) {
	if st.UserID <= 0 || st.ItemID <= 0 {
		return
	}
	targets := hub.match(func(c *sseClient) bool { return c.userID == st.UserID })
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
	raw, err := json.Marshal(RealtimeEvent{
		Type:           EventTypePlaystateChanged,
		TimestampMS:    hub.now().UnixMilli(),
		ItemID:         st.ItemID,
		PositionMS:     &posMS,
		Watched:        &watched,
		Favorite:       &favorite,
		PlayCount:      &playCount,
		LastPlayedUnix: lastPlayed,
	})
	if err != nil {
		return
	}
	for _, c := range targets {
		c.trySend(raw)
	}
}

func (hub *eventHub) revokeSession(sessionID int64, reason string) {
	if hub == nil || sessionID <= 0 {
		return
	}
	targets := hub.removeMatching(func(c *sseClient) bool { return c.sessionID == sessionID })
	if len(targets) == 0 {
		return
	}
	raw, _ := json.Marshal(RealtimeEvent{
		Type:        EventTypeSessionRevoked,
		TimestampMS: hub.now().UnixMilli(),
		SessionID:   sessionID,
		Reason:      reason,
	})
	for _, c := range targets {
		c.trySend(raw)
		c.close()
	}
}

func (hub *eventHub) revokeUser(userID int64, reason string) {
	if hub == nil || userID <= 0 {
		return
	}
	targets := hub.removeMatching(func(c *sseClient) bool { return c.userID == userID })
	if len(targets) == 0 {
		return
	}
	raw, _ := json.Marshal(RealtimeEvent{
		Type:        EventTypeSessionRevoked,
		TimestampMS: hub.now().UnixMilli(),
		Reason:      reason,
	})
	for _, c := range targets {
		c.trySend(raw)
		c.close()
	}
}

func (hub *eventHub) pushAdminSignal(eventType RealtimeEventType) {
	targets := hub.match(func(c *sseClient) bool { return c.isAdmin })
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
	for _, c := range targets {
		c.trySend(raw)
	}
}

func extractEventsToken(r *http.Request) (string, bool) {
	if tok, ok := extractBearerToken(r.Header.Get("Authorization")); ok {
		return tok, true
	}
	if q := strings.TrimSpace(r.URL.Query().Get("access_token")); q != "" {
		return q, true
	}
	return "", false
}

// handleEvents serves GET /api/v1/events as a standard HTTP Server-Sent Events
// (text/event-stream) feed delivering RBAC-filtered refresh hints.
func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if h.identity == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
		return
	}
	tok, ok := extractEventsToken(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
		return
	}
	principal, err := h.identity.ResolveToken(r.Context(), tok)
	if err != nil {
		if errors.Is(err, identity.ErrDisabled) {
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
			return
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session token")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming_unsupported", "response writer does not support streaming")
		return
	}

	client := &sseClient{
		sessionID: principal.SessionID,
		userID:    principal.User.ID,
		isAdmin:   principal.User.IsAdmin(),
		access:    userAccessFromPrincipal(principal),
		ch:        make(chan []byte, eventsOutboundQueueCap),
		done:      make(chan struct{}),
	}
	if !h.events.register(client) {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "server shutting down")
		return
	}
	defer h.events.unregister(client)

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	connectedRaw, _ := json.Marshal(RealtimeEvent{
		Type:        EventTypeConnected,
		TimestampMS: h.now().UnixMilli(),
		SessionID:   principal.SessionID,
	})
	if _, err := fmt.Fprintf(w, "data: %s\n\n", connectedRaw); err != nil {
		return
	}
	flusher.Flush()

	pingTicker := time.NewTicker(h.events.pingInterval)
	defer pingTicker.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case raw := <-client.ch:
			if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
				return
			}
			flusher.Flush()
		case <-client.done:
			// Drain any final session_revoked message queued immediately before close.
			for {
				select {
				case raw := <-client.ch:
					_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
					flusher.Flush()
				default:
					return
				}
			}
		case <-pingTicker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
