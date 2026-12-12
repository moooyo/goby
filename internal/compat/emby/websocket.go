package emby

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

const (
	wsMaxFrameSize        = 64 << 10 // 64 KiB max incoming WebSocket message size
	wsWriteTimeout        = 5 * time.Second
	wsOutboundQueueCap    = 64
	defaultWSPingInterval = 30 * time.Second
	defaultWSReadTimeout  = 75 * time.Second
)

type wsConn struct {
	conn      *websocket.Conn
	cancel    context.CancelFunc
	sendCh    chan []byte
	sessionID int64
	userID    int64
	access    catalog.UserAccess

	closeOnce sync.Once
}

func (c *wsConn) canAccessLibrary(libraryID int64) bool {
	if libraryID <= 0 {
		return true
	}
	return c.access.AllowsLibrary(libraryID)
}

func (c *wsConn) close(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		if c.conn != nil {
			_ = c.conn.Close(code, reason)
		}
		if c.cancel != nil {
			c.cancel()
		}
	})
}

func (c *wsConn) closeNow() {
	c.closeOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		if c.conn != nil {
			_ = c.conn.CloseNow()
		}
	})
}

func (c *wsConn) enqueue(payload []byte) bool {
	if c.sendCh == nil {
		c.closeNow()
		return false
	}
	select {
	case c.sendCh <- payload:
		return true
	default:
		// Slow or stalled consumer: disconnect instead of blocking event-bus fan-out.
		c.closeNow()
		return false
	}
}

func (c *wsConn) enqueueJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if !c.enqueue(raw) {
		return context.Canceled
	}
	return nil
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

	if !validateWebSocketOrigin(r) {
		writeEmbyError(w, http.StatusForbidden, "cross-origin websocket request rejected")
		return
	}

	if !headerContainsToken(r.Header, "Connection", "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		writeEmbyError(w, http.StatusBadRequest, "websocket upgrade required")
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin already validated by validateWebSocketOrigin.
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(wsMaxFrameSize)

	connCtx, cancel := context.WithCancel(r.Context())
	wc := &wsConn{
		conn:      conn,
		cancel:    cancel,
		sendCh:    make(chan []byte, wsOutboundQueueCap),
		sessionID: principal.SessionID,
		userID:    principal.User.ID,
		access:    userAccessFromUser(principal.User),
	}

	if !a.registerWS(wc) {
		wc.close(websocket.StatusGoingAway, "server shutting down")
		return
	}
	defer func() {
		a.unregisterWS(wc)
		wc.close(websocket.StatusNormalClosure, "")
	}()

	a.serveWSLoop(connCtx, r, principal, wc)
}

func (a *Adapter) serveWSLoop(connCtx context.Context, r *http.Request, principal identity.Principal, wc *wsConn) {
	readTimeout := a.wsReadTimeout
	if readTimeout <= 0 {
		readTimeout = defaultWSReadTimeout
	}
	pingInterval := a.wsPingInterval
	if pingInterval <= 0 {
		pingInterval = defaultWSPingInterval
	}

	// Dedicated per-connection outbound writer goroutine so event-bus pushes never
	// block on slow or unresponsive WebSocket clients.
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-connCtx.Done():
				return
			case payload := <-wc.sendCh:
				if len(payload) == 0 {
					continue
				}
				wCtx, wCancel := context.WithTimeout(connCtx, wsWriteTimeout)
				err := wc.conn.Write(wCtx, websocket.MessageText, payload)
				wCancel()
				if err != nil {
					wc.closeNow()
					return
				}
			}
		}
	}()

	// Send periodic WebSocket Ping frames and bound Pong wait with readTimeout so
	// dead or idle connections always terminate and reclaim their goroutines.
	stopPing := make(chan struct{})
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-connCtx.Done():
				return
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(connCtx, readTimeout)
				err := wc.conn.Ping(pingCtx)
				pingCancel()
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
		return wc.enqueueJSON(embyWSOutbound{
			MessageType: "KeepAlive",
			MessageID:   msg.MessageID,
		})
	case "sessionsstart":
		sessions := a.collectAuthorizedSessions(r.Context(), principal)
		return wc.enqueueJSON(embyWSOutbound{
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
	a.wsMu.Lock()
	defer a.wsMu.Unlock()
	if a.wsClosed {
		return false
	}
	if a.wsConns == nil {
		a.wsConns = make(map[int64]map[*wsConn]struct{})
	}
	set := a.wsConns[wc.sessionID]
	if set == nil {
		set = make(map[*wsConn]struct{})
		a.wsConns[wc.sessionID] = set
	}
	set[wc] = struct{}{}
	return true
}

func (a *Adapter) unregisterWS(wc *wsConn) {
	a.wsMu.Lock()
	defer a.wsMu.Unlock()
	if set, ok := a.wsConns[wc.sessionID]; ok {
		delete(set, wc)
		if len(set) == 0 {
			delete(a.wsConns, wc.sessionID)
		}
	}
}

func (a *Adapter) closeSessionWS(sessionID int64) {
	a.wsMu.Lock()
	set := a.wsConns[sessionID]
	delete(a.wsConns, sessionID)
	a.wsMu.Unlock()

	for wc := range set {
		wc.close(websocket.StatusNormalClosure, "session closed")
	}
}

func (a *Adapter) closeUserWS(userID int64) {
	if userID <= 0 {
		return
	}
	a.wsMu.Lock()
	var targets []*wsConn
	for sid, set := range a.wsConns {
		for wc := range set {
			if wc.userID == userID {
				targets = append(targets, wc)
				delete(set, wc)
			}
		}
		if len(set) == 0 {
			delete(a.wsConns, sid)
		}
	}
	a.wsMu.Unlock()

	for _, wc := range targets {
		wc.close(websocket.StatusNormalClosure, "user session revoked")
	}
}

func (a *Adapter) closeAllWS() {
	a.wsMu.Lock()
	a.wsClosed = true
	conns := make([]*wsConn, 0)
	for _, set := range a.wsConns {
		for wc := range set {
			conns = append(conns, wc)
		}
	}
	a.wsConns = nil
	a.wsMu.Unlock()

	for _, wc := range conns {
		wc.close(websocket.StatusGoingAway, "server shutting down")
	}
}

func (a *Adapter) pushPlaystateCommand(sessionID int64, command string, seekPositionTicks *int64, controllingUserID int64) {
	if sessionID <= 0 || strings.TrimSpace(command) == "" {
		return
	}
	a.wsMu.RLock()
	set := a.wsConns[sessionID]
	targets := make([]*wsConn, 0, len(set))
	for wc := range set {
		targets = append(targets, wc)
	}
	a.wsMu.RUnlock()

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
		wc.enqueue(raw)
	}
}

func (a *Adapter) pushUserDataChanged(st playstate.ItemState) {
	if st.UserID <= 0 || st.ItemID <= 0 {
		return
	}
	a.wsMu.RLock()
	var targets []*wsConn
	for _, set := range a.wsConns {
		for wc := range set {
			if wc.userID == st.UserID {
				targets = append(targets, wc)
			}
		}
	}
	a.wsMu.RUnlock()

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
		wc.enqueue(raw)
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

	a.wsMu.RLock()
	var targets []*wsConn
	for _, set := range a.wsConns {
		for wc := range set {
			if delta.LibraryID <= 0 || wc.canAccessLibrary(delta.LibraryID) {
				targets = append(targets, wc)
			}
		}
	}
	a.wsMu.RUnlock()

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
		wc.enqueue(raw)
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

func validateWebSocketOrigin(r *http.Request) bool {
	rawOrigin := strings.TrimSpace(r.Header.Get("Origin"))
	if rawOrigin == "" {
		// Native / non-browser Emby clients omit the Origin header.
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

func defaultPortForScheme(scheme string) string {
	if strings.EqualFold(scheme, "https") {
		return "443"
	}
	return "80"
}

func sameOriginHost(originHost, originScheme, reqHost, reqScheme string) bool {
	if !strings.EqualFold(originScheme, reqScheme) {
		return false
	}
	oHost, oPort, ok := splitHostOptionalPort(originHost)
	if !ok {
		return false
	}
	rHost, rPort, ok := splitHostOptionalPort(reqHost)
	if !ok {
		return false
	}
	if !strings.EqualFold(oHost, rHost) {
		return false
	}
	if oPort == "" {
		oPort = defaultPortForScheme(originScheme)
	}
	if rPort == "" {
		rPort = defaultPortForScheme(reqScheme)
	}
	return oPort == rPort
}

func splitHostOptionalPort(hostport string) (string, string, bool) {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return "", "", false
	}
	if strings.HasPrefix(hostport, "[") {
		if strings.HasSuffix(hostport, "]") {
			inner := hostport[1 : len(hostport)-1]
			return inner, "", inner != ""
		}
		h, p, err := net.SplitHostPort(hostport)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	if strings.Contains(hostport, ":") {
		h, p, err := net.SplitHostPort(hostport)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	return hostport, "", true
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
