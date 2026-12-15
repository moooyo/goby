package apiv1

import (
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
	now          func() time.Time
	pingInterval time.Duration

	mu      sync.RWMutex
	closed  bool
	clients map[*sseClient]struct{}
}

func newEventHub(nowFn func() time.Time, pingInterval, _ time.Duration) *eventHub {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if pingInterval <= 0 {
		pingInterval = defaultEventsPingInterval
	}
	return &eventHub{
		now:          nowFn,
		pingInterval: pingInterval,
		clients:      make(map[*sseClient]struct{}),
	}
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
		var singleItemID int64
		if len(itemIDs) == 1 {
			singleItemID = itemIDs[0]
		}
		upserted := lib.Upserted
		if upserted == 0 {
			upserted = len(lib.UpsertedItemIDs)
		}
		h.events.pushCatalogChanged(lib.LibraryID, lib.Deleted, singleItemID, itemIDs, upserted, lib.MarkedMissing, batch.Reason)
	}
}

// NotifyPlaystateChanged pushes a playstate_changed event to the affected user's SSE clients.
func (h *Handler) NotifyPlaystateChanged(st playstate.ItemState) {
	if h == nil || h.events == nil || st.PartialProgress {
		return
	}
	h.events.pushPlaystateChanged(st)
}

// NotifyRevocation closes and notifies SSE clients impacted by a session, user,
// or policy revocation.
func (h *Handler) NotifyRevocation(entry identity.RevocationEntry) {
	if h == nil || h.events == nil || entry.Clear || entry.RefreshTokenOnly {
		return
	}
	switch {
	case entry.Scope == identity.RevocationSession && entry.TargetID > 0:
		h.events.revokeSession(entry.TargetID, "session_revoked")
	case entry.AuthState != nil && entry.AuthState.Disabled && entry.AuthState.UserID > 0:
		h.events.revokeUser(entry.AuthState.UserID, "user_disabled")
	case entry.Scope == identity.RevocationPolicy && entry.TargetID > 0:
		h.events.revokeUser(entry.TargetID, "policy_updated")
	case entry.Scope == identity.RevocationUser && entry.AuthState == nil && entry.TargetID > 0:
		h.events.revokeUser(entry.TargetID, "user_revoked")
	}
}

// NotifyLiveSessionsChanged pushes a live_sessions_changed signal to admin SSE clients.
func (h *Handler) NotifyLiveSessionsChanged() {
	if h == nil || h.events == nil {
		return
	}
	h.events.pushAdminSignal(EventTypeLiveSessionsChanged)
}

// NotifyJobsChanged pushes a jobs_changed signal to admin SSE clients.
func (h *Handler) NotifyJobsChanged() {
	if h == nil || h.events == nil {
		return
	}
	h.events.pushAdminSignal(EventTypeJobsChanged)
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

func (hub *eventHub) Close() error {
	if hub == nil {
		return nil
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

func (hub *eventHub) pushCatalogChanged(libraryID int64, libraryDeleted bool, singleItemID int64, rawItemIDs []int64, upserted, markedMissing int, reason string) {
	seen := make(map[int64]struct{}, len(rawItemIDs)+1)
	itemIDs := make([]int64, 0, len(rawItemIDs)+1)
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
	addItem(singleItemID)
	for _, id := range rawItemIDs {
		addItem(id)
	}
	if libraryID <= 0 && len(itemIDs) == 0 && !libraryDeleted {
		return
	}

	targets := hub.match(func(c *sseClient) bool {
		return libraryID <= 0 || c.access.AllowsLibrary(libraryID)
	})
	if len(targets) == 0 {
		return
	}

	raw, err := json.Marshal(RealtimeEvent{
		Type:           EventTypeCatalogChanged,
		TimestampMS:    hub.now().UnixMilli(),
		LibraryID:      libraryID,
		LibraryDeleted: libraryDeleted,
		ItemID:         singleItemID,
		ItemIDs:        itemIDs,
		Upserted:       upserted,
		MarkedMissing:  markedMissing,
		Reason:         strings.TrimSpace(reason),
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
