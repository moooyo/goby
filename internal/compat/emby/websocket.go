package emby

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/coder/websocket"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/platform/wshub"
)

const (
	wsMaxFrameSize        = 64 << 10 // 64 KiB max incoming WebSocket message size
	wsWriteTimeout        = wshub.DefaultWriteTimeout
	wsOutboundQueueCap    = wshub.DefaultQueueCap
	defaultWSPingInterval = wshub.DefaultPingInterval
	defaultWSReadTimeout  = wshub.DefaultReadTimeout
)

type wsConn struct {
	conn      *wshub.Conn
	sessionID int64
	userID    int64
	access    catalog.UserAccess
}

func (c *wsConn) canAccessLibrary(libraryID int64) bool {
	if libraryID <= 0 {
		return true
	}
	return c.access.AllowsLibrary(libraryID)
}

type embyWSInbound struct {
	MessageType string          `json:"MessageType"`
	MessageID   string          `json:"MessageId,omitempty"`
	Data        json.RawMessage `json:"Data,omitempty"`
}

type embyWSOutbound struct {
	MessageType string `json:"MessageType"`
	MessageID   string `json:"MessageId,omitempty"`
	Data        any    `json:"Data,omitempty"`
}

type embyPlaystateCommandData struct {
	Command           string `json:"Command"`
	SeekPositionTicks *int64 `json:"SeekPositionTicks,omitempty"`
	ControllingUserID string `json:"ControllingUserId,omitempty"`
}

type embyUserDataChangeItem struct {
	ItemID string `json:"ItemId"`
	userItemDataDto
}

type embyUserDataChangedData struct {
	UserID       string                   `json:"UserId"`
	UserDataList []embyUserDataChangeItem `json:"UserDataList"`
}

type embyLibraryChangedData struct {
	FoldersAddedTo     []string `json:"FoldersAddedTo"`
	FoldersRemovedFrom []string `json:"FoldersRemovedFrom"`
	ItemsAdded         []string `json:"ItemsAdded"`
	ItemsRemoved       []string `json:"ItemsRemoved"`
	ItemsUpdated       []string `json:"ItemsUpdated"`
	CollectionFolders  []string `json:"CollectionFolders"`
}

type catalogDeltaBusMsg struct {
	LibraryID int64   `json:"library_id"`
	ItemID    int64   `json:"item_id"`
	ItemIDs   []int64 `json:"item_ids"`
	Upserted  int     `json:"upserted"`
}

// GET /embywebsocket & GET /socket (RFC 6455 WebSocket endpoint via coder/websocket)
func (a *Adapter) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalFromContext(r.Context())
	if !ok || principal.SessionID <= 0 {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	if err := a.trustedProxies.ValidateOrigin(r); err != nil {
		writeEmbyError(w, http.StatusForbidden, "cross-origin websocket request rejected")
		return
	}

	if !headerContainsToken(r.Header, "Connection", "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		writeEmbyError(w, http.StatusBadRequest, "websocket upgrade required")
		return
	}

	rawConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin already validated by wshub.TrustedProxySet.ValidateOrigin.
	})
	if err != nil {
		return
	}
	rawConn.SetReadLimit(wsMaxFrameSize)

	wc := &wsConn{
		conn:      wshub.NewConn(rawConn, wsOutboundQueueCap, wsWriteTimeout),
		sessionID: principal.SessionID,
		userID:    principal.User.ID,
		access:    userAccessFromUser(principal.User),
	}

	if !a.registerWS(wc) {
		wc.conn.Close(websocket.StatusGoingAway, "server shutting down")
		return
	}
	defer func() {
		a.unregisterWS(wc)
		wc.conn.Close(websocket.StatusNormalClosure, "")
	}()

	// The client can log out on another node as soon as Accept writes 101.
	// Recheck after registration: an earlier logout is visible to identity,
	// and a later one can already remove this connection from the hub.
	current, err := a.identity.ResolveToken(r.Context(), extractEmbyToken(r))
	if err != nil || current.SessionID != principal.SessionID || current.User.ID != principal.User.ID {
		return
	}
	a.serveWSLoop(r.Context(), r, principal, wc)
}

func (a *Adapter) serveWSLoop(parentCtx context.Context, r *http.Request, principal identity.Principal, wc *wsConn) {
	readTimeout := a.wsReadTimeout
	if readTimeout <= 0 {
		readTimeout = defaultWSReadTimeout
	}
	pingInterval := a.wsPingInterval
	if pingInterval <= 0 {
		pingInterval = defaultWSPingInterval
	}

	connCtx, cancel := context.WithCancel(parentCtx)

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		wc.conn.RunWriteLoop(connCtx)
	}()

	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		wc.conn.RunPingLoop(connCtx, pingInterval, readTimeout)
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
		if msgType == websocket.MessageText {
			if err := a.handleWSTextMessage(r, principal, wc, payload); err != nil {
				return
			}
		}
	}
}

func (a *Adapter) handleWSTextMessage(r *http.Request, principal identity.Principal, wc *wsConn, payload []byte) error {
	var msg embyWSInbound
	if err := json.Unmarshal(payload, &msg); err != nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(msg.MessageType)) {
	case "keepalive":
		return wc.conn.TrySendJSON(embyWSOutbound{
			MessageType: "KeepAlive",
			MessageID:   msg.MessageID,
		})
	case "sessionsstart":
		sessions := a.collectAuthorizedSessions(r.Context(), principal)
		return wc.conn.TrySendJSON(embyWSOutbound{
			MessageType: "Sessions",
			MessageID:   msg.MessageID,
			Data:        sessions,
		})
	case "sessionsstop":
		return nil
	default:
		return nil
	}
}

func (a *Adapter) registerWS(wc *wsConn) bool {
	return a.wsHub.Register(wc.sessionID, wc)
}

func (a *Adapter) unregisterWS(wc *wsConn) {
	a.wsHub.Unregister(wc.sessionID, wc)
}

func (a *Adapter) closeSessionWS(sessionID int64) {
	for _, wc := range a.wsHub.RemoveSession(sessionID) {
		wc.conn.Close(websocket.StatusNormalClosure, "session closed")
	}
}

func (a *Adapter) closeUserWS(userID int64) {
	if userID <= 0 {
		return
	}
	for _, wc := range a.wsHub.RemoveMatching(func(wc *wsConn) bool {
		return wc.userID == userID
	}) {
		wc.conn.Close(websocket.StatusNormalClosure, "user session revoked")
	}
}

func (a *Adapter) closeAllWS() {
	for _, wc := range a.wsHub.CloseAll() {
		wc.conn.Close(websocket.StatusGoingAway, "server shutting down")
	}
}

func (a *Adapter) pushPlaystateCommand(sessionID int64, command string, seekPositionTicks *int64, controllingUserID int64) {
	if sessionID <= 0 || strings.TrimSpace(command) == "" {
		return
	}
	targets := a.wsHub.Session(sessionID)
	if len(targets) == 0 {
		return
	}

	ctrlHex := ""
	if controllingUserID > 0 {
		ctrlHex = idcodec.EncodeHex32(controllingUserID)
	}
	out := embyWSOutbound{
		MessageType: "Playstate",
		Data: embyPlaystateCommandData{
			Command:           canonicalEmbyPlaystateCommand(command),
			SeekPositionTicks: seekPositionTicks,
			ControllingUserID: ctrlHex,
		},
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return
	}
	for _, wc := range targets {
		wc.conn.TrySend(raw)
	}
}

func (a *Adapter) pushUserDataChanged(st playstate.ItemState) {
	if st.UserID <= 0 || st.ItemID <= 0 {
		return
	}
	targets := a.wsHub.Match(func(wc *wsConn) bool {
		return wc.userID == st.UserID
	})
	if len(targets) == 0 {
		return
	}

	out := embyWSOutbound{
		MessageType: "UserDataChanged",
		Data: embyUserDataChangedData{
			UserID: idcodec.EncodeHex32(st.UserID),
			UserDataList: []embyUserDataChangeItem{
				{
					ItemID:          idcodec.EncodeHex32(st.ItemID),
					userItemDataDto: playstateToUserItemDataDto(st),
				},
			},
		},
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return
	}
	for _, wc := range targets {
		wc.conn.TrySend(raw)
	}
}

func (a *Adapter) pushLibraryChanged(delta catalogDeltaBusMsg) {
	seen := make(map[int64]struct{})
	itemHexIDs := make([]string, 0, len(delta.ItemIDs)+1)
	addItem := func(id int64) {
		if id <= 0 {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		itemHexIDs = append(itemHexIDs, idcodec.EncodeHex32(id))
	}
	addItem(delta.ItemID)
	for _, id := range delta.ItemIDs {
		addItem(id)
	}

	collectionFolders := make([]string, 0, 1)
	if delta.LibraryID > 0 {
		collectionFolders = append(collectionFolders, idcodec.EncodeHex32(delta.LibraryID))
	}
	if len(itemHexIDs) == 0 && len(collectionFolders) == 0 {
		return
	}

	targets := a.wsHub.Match(func(wc *wsConn) bool {
		return delta.LibraryID <= 0 || wc.canAccessLibrary(delta.LibraryID)
	})
	if len(targets) == 0 {
		return
	}

	itemsAdded := []string{}
	if delta.Upserted > 0 {
		itemsAdded = itemHexIDs
	}
	out := embyWSOutbound{
		MessageType: "LibraryChanged",
		Data: embyLibraryChangedData{
			FoldersAddedTo:     []string{},
			FoldersRemovedFrom: []string{},
			ItemsAdded:         itemsAdded,
			ItemsRemoved:       []string{},
			ItemsUpdated:       itemHexIDs,
			CollectionFolders:  collectionFolders,
		},
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return
	}
	for _, wc := range targets {
		wc.conn.TrySend(raw)
	}
}

func canonicalEmbyPlaystateCommand(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stop":
		return "Stop"
	case "pause":
		return "Pause"
	case "unpause":
		return "Unpause"
	case "playpause":
		return "PlayPause"
	case "nexttrack":
		return "NextTrack"
	case "previoustrack":
		return "PreviousTrack"
	case "seek":
		return "Seek"
	case "rewind":
		return "Rewind"
	case "fastforward":
		return "FastForward"
	default:
		return strings.TrimSpace(raw)
	}
}

func headerContainsToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}
