package emby

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const (
	wsMaxFrameSize   = 64 << 10
	wsWriteTimeout   = 5 * time.Second
	wsKeepAliveEvery = 30 * time.Second
)

type embyWSMessage struct {
	MessageType string `json:"MessageType"`
	MessageID   string `json:"MessageId,omitempty"`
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

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	conn.SetReadLimit(wsMaxFrameSize)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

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
