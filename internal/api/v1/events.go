package apiv1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

const (
	defaultEventsPingInterval = 30 * time.Second
	sseWriteTimeout           = 10 * time.Second
	eventsOutboundQueueCap    = 64
	maxSSEClientsPerUser      = 16
	maxSSEClientsGlobal       = 4096
)

var (
	errEventHubClosed        = errors.New("event hub closed")
	errEventHubLimitExceeded = errors.New("event hub connection limit exceeded")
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

	mu        sync.RWMutex
	closed    bool
	clients   map[*sseClient]struct{}
	byUser    map[int64]map[*sseClient]struct{}
	bySession map[int64]map[*sseClient]struct{}
	admins    map[*sseClient]struct{}
}

func newEventHub(nowFn func() time.Time, pingInterval time.Duration) *eventHub {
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
		byUser:       make(map[int64]map[*sseClient]struct{}),
		bySession:    make(map[int64]map[*sseClient]struct{}),
		admins:       make(map[*sseClient]struct{}),
	}
}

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
	case len(entry.RevokedSessionIDs) > 0 && entry.TargetID > 0:
		h.events.revokeUser(entry.TargetID, "session_revoked")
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
	h.events.pushAdminSignal(EventTypeLiveSessionsChanged, "")
}

// NotifyJobsChanged pushes a jobs_changed signal to admin SSE clients with the
// default terminal reason "completed" so admin dashboards invalidate jobs,
// libraries, and diagnostics caches cleanly.
func (h *Handler) NotifyJobsChanged() {
	h.NotifyJobsChangedWithReason("completed")
}

// NotifyJobsChangedWithReason pushes a jobs_changed signal to admin SSE clients
// carrying an explicit reason (e.g. "completed", "failed", "canceled", "updated").
func (h *Handler) NotifyJobsChangedWithReason(reason string) {
	if h == nil || h.events == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "updated"
	}
	h.events.pushAdminSignal(EventTypeJobsChanged, reason)
}

func (hub *eventHub) register(c *sseClient) error {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed {
		return errEventHubClosed
	}
	if len(hub.clients) >= maxSSEClientsGlobal || len(hub.byUser[c.userID]) >= maxSSEClientsPerUser {
		return errEventHubLimitExceeded
	}
	hub.clients[c] = struct{}{}
	uSet := hub.byUser[c.userID]
	if uSet == nil {
		uSet = make(map[*sseClient]struct{}, 2)
		hub.byUser[c.userID] = uSet
	}
	uSet[c] = struct{}{}
	if c.sessionID > 0 {
		sSet := hub.bySession[c.sessionID]
		if sSet == nil {
			sSet = make(map[*sseClient]struct{}, 1)
			hub.bySession[c.sessionID] = sSet
		}
		sSet[c] = struct{}{}
	}
	if c.isAdmin {
		hub.admins[c] = struct{}{}
	}
	return nil
}

func (hub *eventHub) removeClientLocked(c *sseClient) {
	if _, existed := hub.clients[c]; !existed {
		return
	}
	delete(hub.clients, c)
	if uSet := hub.byUser[c.userID]; uSet != nil {
		delete(uSet, c)
		if len(uSet) == 0 {
			delete(hub.byUser, c.userID)
		}
	}
	if c.sessionID > 0 {
		if sSet := hub.bySession[c.sessionID]; sSet != nil {
			delete(sSet, c)
			if len(sSet) == 0 {
				delete(hub.bySession, c.sessionID)
			}
		}
	}
	if c.isAdmin {
		delete(hub.admins, c)
	}
}

func (hub *eventHub) unregister(c *sseClient) {
	hub.mu.Lock()
	hub.removeClientLocked(c)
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

func (hub *eventHub) clientsForUser(userID int64) []*sseClient {
	hub.mu.RLock()
	defer hub.mu.RUnlock()
	uSet := hub.byUser[userID]
	if len(uSet) == 0 {
		return nil
	}
	out := make([]*sseClient, 0, len(uSet))
	for c := range uSet {
		out = append(out, c)
	}
	return out
}

func (hub *eventHub) adminClients() []*sseClient {
	hub.mu.RLock()
	defer hub.mu.RUnlock()
	if len(hub.admins) == 0 {
		return nil
	}
	out := make([]*sseClient, 0, len(hub.admins))
	for c := range hub.admins {
		out = append(out, c)
	}
	return out
}

func (hub *eventHub) removeBySession(sessionID int64) []*sseClient {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	sSet := hub.bySession[sessionID]
	if len(sSet) == 0 {
		return nil
	}
	out := make([]*sseClient, 0, len(sSet))
	for c := range sSet {
		out = append(out, c)
	}
	for _, c := range out {
		hub.removeClientLocked(c)
	}
	return out
}

func (hub *eventHub) removeByUser(userID int64) []*sseClient {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	uSet := hub.byUser[userID]
	if len(uSet) == 0 {
		return nil
	}
	out := make([]*sseClient, 0, len(uSet))
	for c := range uSet {
		out = append(out, c)
	}
	for _, c := range out {
		hub.removeClientLocked(c)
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
		hub.removeClientLocked(c)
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
	targets := hub.clientsForUser(st.UserID)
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
	targets := hub.removeBySession(sessionID)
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
	targets := hub.removeByUser(userID)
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

func (hub *eventHub) pushAdminSignal(eventType RealtimeEventType, reason string) {
	targets := hub.adminClients()
	if len(targets) == 0 {
		return
	}
	raw, err := json.Marshal(RealtimeEvent{
		Type:        eventType,
		TimestampMS: hub.now().UnixMilli(),
		Reason:      strings.TrimSpace(reason),
	})
	if err != nil {
		return
	}
	for _, c := range targets {
		c.trySend(raw)
	}
}

// handleEvents serves GET /api/v1/events as a standard HTTP Server-Sent Events
// (text/event-stream) feed delivering RBAC-filtered refresh hints.
func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		httpedge.WriteError(w, http.StatusInternalServerError, "streaming_unsupported", "response writer does not support streaming")
		return
	}

	ctx := r.Context()
	if !principal.ExpiresAt.IsZero() {
		remaining := principal.ExpiresAt.Sub(h.now().UTC())
		if remaining <= 0 {
			httpedge.WriteError(w, http.StatusUnauthorized, "unauthorized", "session expired")
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, remaining)
		defer cancel()
	}

	client := &sseClient{
		sessionID: principal.SessionID,
		userID:    principal.User.ID,
		isAdmin:   principal.User.IsAdmin(),
		access:    userAccessFromPrincipal(principal),
		ch:        make(chan []byte, eventsOutboundQueueCap),
		done:      make(chan struct{}),
	}
	if err := h.events.register(client); err != nil {
		if errors.Is(err, errEventHubLimitExceeded) {
			httpedge.WriteError(w, http.StatusTooManyRequests, "too_many_connections", "too many concurrent event stream connections")
			return
		}
		httpedge.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "server shutting down")
		return
	}
	defer h.events.unregister(client)

	// Re-check lock-free revocation state AFTER registering with the hub so any
	// revocation that raced between token resolution and register() cannot slip
	// past NotifyRevocation.
	if h.identity != nil && h.identity.RevocationCache() != nil {
		if err := h.identity.RevocationCache().CheckTicket(ticket.Claims{
			UserID:        principal.User.ID,
			SessionID:     principal.SessionID,
			AuthGen:       principal.User.AuthGen,
			PolicyVersion: principal.User.PolicyVersion,
		}, h.now().UTC()); err != nil {
			httpedge.WriteError(w, http.StatusUnauthorized, "unauthorized", "session revoked")
			return
		}
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	connectedRaw, _ := json.Marshal(RealtimeEvent{
		Type:        EventTypeConnected,
		TimestampMS: h.now().UnixMilli(),
		SessionID:   principal.SessionID,
	})
	if err := writeSSEFrame(rc, w, flusher, "data: %s\n\n", connectedRaw); err != nil {
		return
	}

	pingTicker := time.NewTicker(h.events.pingInterval)
	defer pingTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case raw := <-client.ch:
			if err := writeSSEFrame(rc, w, flusher, "data: %s\n\n", raw); err != nil {
				return
			}
		case <-client.done:
			// Drain any final session_revoked message queued immediately before close.
			for {
				select {
				case raw := <-client.ch:
					if err := writeSSEFrame(rc, w, flusher, "data: %s\n\n", raw); err != nil {
						return
					}
				default:
					return
				}
			}
		case <-pingTicker.C:
			if err := writeSSEFrame(rc, w, flusher, ": ping\n\n"); err != nil {
				return
			}
		}
	}
}

func writeSSEFrame(rc *http.ResponseController, w http.ResponseWriter, flusher http.Flusher, format string, args ...any) error {
	deadlineSet := false
	if err := rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)); err == nil {
		deadlineSet = true
	} else if !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	var err error
	if len(args) == 0 {
		_, err = io.WriteString(w, format)
	} else {
		_, err = fmt.Fprintf(w, format, args...)
	}
	if err != nil {
		return err
	}
	if err := rc.Flush(); err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			flusher.Flush()
		} else {
			return err
		}
	}
	if deadlineSet {
		_ = rc.SetWriteDeadline(time.Time{})
	}
	return nil
}
