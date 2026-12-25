package emby

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

const (
	wsMaxFrameSize          = 64 << 10
	wsWriteTimeout          = 5 * time.Second
	wsKeepAliveEvery        = 30 * time.Second
	maxEmbyWSClientsPerUser = 16
	maxEmbyWSClientsGlobal  = 4096
)

type embyWSMessage struct {
	MessageType string `json:"MessageType"`
	MessageID   string `json:"MessageId,omitempty"`
}

type embyWSClient struct {
	sessionID int64
	userID    int64
	cancel    context.CancelFunc
}

type wsRegisterStatus int

const (
	wsRegOK wsRegisterStatus = iota
	wsRegClosed
	wsRegLimitExceeded
)

type embyWSHub struct {
	mu        sync.Mutex
	closed    bool
	clients   map[*embyWSClient]struct{}
	byUser    map[int64]map[*embyWSClient]struct{}
	bySession map[int64]map[*embyWSClient]struct{}
	wg        sync.WaitGroup
}

func newEmbyWSHub() *embyWSHub {
	return &embyWSHub{
		clients:   make(map[*embyWSClient]struct{}),
		byUser:    make(map[int64]map[*embyWSClient]struct{}),
		bySession: make(map[int64]map[*embyWSClient]struct{}),
	}
}

func (h *embyWSHub) register(c *embyWSClient) wsRegisterStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return wsRegClosed
	}
	if len(h.clients) >= maxEmbyWSClientsGlobal || len(h.byUser[c.userID]) >= maxEmbyWSClientsPerUser {
		return wsRegLimitExceeded
	}
	h.clients[c] = struct{}{}
	uSet := h.byUser[c.userID]
	if uSet == nil {
		uSet = make(map[*embyWSClient]struct{}, 2)
		h.byUser[c.userID] = uSet
	}
	uSet[c] = struct{}{}
	if c.sessionID > 0 {
		sSet := h.bySession[c.sessionID]
		if sSet == nil {
			sSet = make(map[*embyWSClient]struct{}, 1)
			h.bySession[c.sessionID] = sSet
		}
		sSet[c] = struct{}{}
	}
	h.wg.Add(1)
	return wsRegOK
}

func (h *embyWSHub) removeLocked(c *embyWSClient) {
	if _, existed := h.clients[c]; !existed {
		return
	}
	delete(h.clients, c)
	if uSet := h.byUser[c.userID]; uSet != nil {
		delete(uSet, c)
		if len(uSet) == 0 {
			delete(h.byUser, c.userID)
		}
	}
	if c.sessionID > 0 {
		if sSet := h.bySession[c.sessionID]; sSet != nil {
			delete(sSet, c)
			if len(sSet) == 0 {
				delete(h.bySession, c.sessionID)
			}
		}
	}
}

func (h *embyWSHub) finish(c *embyWSClient) {
	h.mu.Lock()
	h.removeLocked(c)
	h.mu.Unlock()
	h.wg.Done()
}

func (h *embyWSHub) revokeSession(sessionID int64) {
	h.mu.Lock()
	sSet := h.bySession[sessionID]
	if len(sSet) == 0 {
		h.mu.Unlock()
		return
	}
	targets := make([]*embyWSClient, 0, len(sSet))
	for c := range sSet {
		targets = append(targets, c)
	}
	for _, c := range targets {
		h.removeLocked(c)
	}
	h.mu.Unlock()
	for _, c := range targets {
		if c.cancel != nil {
			c.cancel()
		}
	}
}

func (h *embyWSHub) revokeUser(userID int64) {
	h.mu.Lock()
	uSet := h.byUser[userID]
	if len(uSet) == 0 {
		h.mu.Unlock()
		return
	}
	targets := make([]*embyWSClient, 0, len(uSet))
	for c := range uSet {
		targets = append(targets, c)
	}
	for _, c := range targets {
		h.removeLocked(c)
	}
	h.mu.Unlock()
	for _, c := range targets {
		if c.cancel != nil {
			c.cancel()
		}
	}
}

func (h *embyWSHub) closeAll() {
	h.mu.Lock()
	h.closed = true
	targets := make([]*embyWSClient, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	for _, c := range targets {
		h.removeLocked(c)
	}
	h.mu.Unlock()
	for _, c := range targets {
		if c.cancel != nil {
			c.cancel()
		}
	}
	h.wg.Wait()
}

// NotifyRevocation tears down active Emby WebSocket connections impacted by a
// session, user, or policy revocation.
func (a *Adapter) NotifyRevocation(entry identity.RevocationEntry) {
	if a == nil || a.wsHub == nil || entry.Clear || entry.RefreshTokenOnly {
		return
	}
	switch {
	case entry.Scope == identity.RevocationSession && entry.TargetID > 0:
		a.wsHub.revokeSession(entry.TargetID)
	case entry.AuthState != nil && entry.AuthState.Disabled && entry.AuthState.UserID > 0:
		uid := entry.AuthState.UserID
		a.accessCache.Delete(uid)
		a.wsHub.revokeUser(uid)
	case len(entry.RevokedSessionIDs) > 0 && entry.TargetID > 0:
		a.accessCache.Delete(entry.TargetID)
		a.wsHub.revokeUser(entry.TargetID)
	case entry.Scope == identity.RevocationPolicy && entry.TargetID > 0:
		a.accessCache.Delete(entry.TargetID)
		a.wsHub.revokeUser(entry.TargetID)
	case entry.Scope == identity.RevocationUser && entry.AuthState == nil && entry.TargetID > 0:
		a.accessCache.Delete(entry.TargetID)
		a.wsHub.revokeUser(entry.TargetID)
	}
}

// GET /embywebsocket & GET /socket
// Minimal KeepAlive-only WebSocket stub so third-party Emby clients maintain
// clean connection state without a global WebSocket hub or remote-control bus.
func (a *Adapter) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalFromContext(r.Context())
	if !ok || principal.SessionID <= 0 {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		writeEmbyError(w, http.StatusBadRequest, "websocket upgrade required")
		return
	}

	baseCtx := r.Context()
	if !principal.ExpiresAt.IsZero() {
		remaining := principal.ExpiresAt.Sub(a.now().UTC())
		if remaining <= 0 {
			writeEmbyError(w, http.StatusUnauthorized, "session expired")
			return
		}
		var expCancel context.CancelFunc
		baseCtx, expCancel = context.WithTimeout(baseCtx, remaining)
		defer expCancel()
	}

	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	client := &embyWSClient{
		sessionID: principal.SessionID,
		userID:    principal.User.ID,
		cancel:    cancel,
	}
	if a.wsHub != nil {
		switch a.wsHub.register(client) {
		case wsRegClosed:
			writeEmbyError(w, http.StatusServiceUnavailable, "server shutting down")
			return
		case wsRegLimitExceeded:
			writeEmbyError(w, http.StatusTooManyRequests, "too many concurrent websocket connections")
			return
		}
		defer a.wsHub.finish(client)
	}

	// Re-check lock-free revocation state AFTER registering with wsHub so any
	// revocation racing between auth middleware and register() cannot slip past
	// NotifyRevocation.
	if a.identity != nil && a.identity.RevocationCache() != nil {
		if err := a.identity.RevocationCache().CheckTicket(ticket.Claims{
			UserID:        principal.User.ID,
			SessionID:     principal.SessionID,
			AuthGen:       principal.User.AuthGen,
			PolicyVersion: principal.User.PolicyVersion,
		}, a.now().UTC()); err != nil {
			writeEmbyError(w, http.StatusUnauthorized, "session revoked")
			return
		}
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	var pingWG sync.WaitGroup
	defer func() {
		cancel()
		pingWG.Wait()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()
	conn.SetReadLimit(wsMaxFrameSize)

	// Periodic ping keeps NAT/proxy connections healthy.
	pingWG.Add(1)
	go func() {
		defer pingWG.Done()
		ticker := time.NewTicker(wsKeepAliveEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pCtx, pCancel := context.WithTimeout(ctx, wsWriteTimeout)
				err := conn.Ping(pCtx)
				pCancel()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	for {
		msgType, payload, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			continue
		}
		var msg embyWSMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(msg.MessageType), "keepalive") {
			reply, _ := json.Marshal(embyWSMessage{
				MessageType: "KeepAlive",
				MessageID:   msg.MessageID,
			})
			wCtx, wCancel := context.WithTimeout(ctx, wsWriteTimeout)
			err := conn.Write(wCtx, websocket.MessageText, reply)
			wCancel()
			if err != nil {
				return
			}
		}
	}
}
