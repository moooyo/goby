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
	mu      sync.Mutex
	closed  bool
	clients map[*embyWSClient]struct{}
	perUser map[int64]int
}

func newEmbyWSHub() *embyWSHub {
	return &embyWSHub{
		clients: make(map[*embyWSClient]struct{}),
		perUser: make(map[int64]int),
	}
}

func (h *embyWSHub) register(c *embyWSClient) wsRegisterStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return wsRegClosed
	}
	if len(h.clients) >= maxEmbyWSClientsGlobal || h.perUser[c.userID] >= maxEmbyWSClientsPerUser {
		return wsRegLimitExceeded
	}
	h.clients[c] = struct{}{}
	h.perUser[c.userID]++
	return wsRegOK
}

func (h *embyWSHub) removeLocked(c *embyWSClient) {
	if _, existed := h.clients[c]; !existed {
		return
	}
	delete(h.clients, c)
	if n := h.perUser[c.userID] - 1; n <= 0 {
		delete(h.perUser, c.userID)
	} else {
		h.perUser[c.userID] = n
	}
}

func (h *embyWSHub) unregister(c *embyWSClient) {
	h.mu.Lock()
	h.removeLocked(c)
	h.mu.Unlock()
}

func (h *embyWSHub) revokeMatching(pred func(*embyWSClient) bool) {
	h.mu.Lock()
	var targets []*embyWSClient
	for c := range h.clients {
		if pred(c) {
			h.removeLocked(c)
			targets = append(targets, c)
		}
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
		h.removeLocked(c)
		targets = append(targets, c)
	}
	h.mu.Unlock()
	for _, c := range targets {
		if c.cancel != nil {
			c.cancel()
		}
	}
}

// NotifyRevocation tears down active Emby WebSocket connections impacted by a
// session, user, or policy revocation.
func (a *Adapter) NotifyRevocation(entry identity.RevocationEntry) {
	if a == nil || a.wsHub == nil || entry.Clear || entry.RefreshTokenOnly {
		return
	}
	switch {
	case entry.Scope == identity.RevocationSession && entry.TargetID > 0:
		a.wsHub.revokeMatching(func(c *embyWSClient) bool { return c.sessionID == entry.TargetID })
	case entry.AuthState != nil && entry.AuthState.Disabled && entry.AuthState.UserID > 0:
		uid := entry.AuthState.UserID
		a.accessCache.delete(uid)
		a.wsHub.revokeMatching(func(c *embyWSClient) bool { return c.userID == uid })
	case entry.Scope == identity.RevocationPolicy && entry.TargetID > 0:
		a.accessCache.delete(entry.TargetID)
		a.wsHub.revokeMatching(func(c *embyWSClient) bool { return c.userID == entry.TargetID })
	case entry.Scope == identity.RevocationUser && entry.AuthState == nil && entry.TargetID > 0:
		a.accessCache.delete(entry.TargetID)
		a.wsHub.revokeMatching(func(c *embyWSClient) bool { return c.userID == entry.TargetID })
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
		defer a.wsHub.unregister(client)
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	conn.SetReadLimit(wsMaxFrameSize)

	// Periodic ping keeps NAT/proxy connections healthy.
	go func() {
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
