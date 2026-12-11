package emby

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

const (
	wsGUID                = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsMaxFrameSize        = 64 << 10 // 64 KiB max incoming WebSocket message/frame size
	wsWriteTimeout        = 5 * time.Second
	defaultWSPingInterval = 30 * time.Second
	defaultWSReadTimeout  = 75 * time.Second
	wsOpContinuation      = 0x0
	wsOpText              = 0x1
	wsOpBinary            = 0x2
	wsOpClose             = 0x8
	wsOpPing              = 0x9
	wsOpPong              = 0xA
)

var (
	errWSFrameTooLarge = errors.New("emby ws: frame exceeds max size")
	errWSProtocol      = errors.New("emby ws: protocol violation")
)

type wsConn struct {
	conn      net.Conn
	br        *bufio.Reader
	bw        *bufio.Writer
	sessionID int64
	userID    int64

	writeMu   sync.Mutex
	closeOnce sync.Once
}

func (c *wsConn) close() {
	c.closeOnce.Do(func() {
		_ = c.conn.Close()
	})
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))

	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	n := len(payload)
	var hdrLen int
	switch {
	case n <= 125:
		hdr[1] = byte(n)
		hdrLen = 2
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	if _, err := c.bw.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.bw.Write(payload); err != nil {
			return err
		}
	}
	return c.bw.Flush()
}

func (c *wsConn) writeJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(wsOpText, raw)
}

func (c *wsConn) writeClose(code uint16) {
	var payload [2]byte
	binary.BigEndian.PutUint16(payload[:], code)
	_ = c.writeFrame(wsOpClose, payload[:])
}

func (c *wsConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = (hdr[0] & 0x80) != 0
	opcode = hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)

	// RFC 6455 section 5.1: client-to-server frames MUST be masked.
	if !masked {
		return false, 0, nil, errWSProtocol
	}

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}

	// Control frames MUST NOT be fragmented and MUST have payload <= 125 bytes.
	if opcode >= 0x8 && (!fin || length > 125) {
		return false, 0, nil, errWSProtocol
	}
	if length > wsMaxFrameSize {
		return false, 0, nil, errWSFrameTooLarge
	}

	var maskKey [4]byte
	if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
		return false, 0, nil, err
	}

	payload = make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		for i := range payload {
			payload[i] ^= maskKey[i&3]
		}
	}
	return fin, opcode, payload, nil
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

// GET /embywebsocket & GET /socket (RFC 6455 stdlib WebSocket endpoint)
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
	wsKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if wsKey == "" {
		writeEmbyError(w, http.StatusBadRequest, "missing Sec-WebSocket-Key")
		return
	}
	if ver := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")); ver != "" && ver != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		writeEmbyError(w, http.StatusUpgradeRequired, "unsupported Sec-WebSocket-Version")
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		writeEmbyError(w, http.StatusInternalServerError, "websocket hijacking unsupported")
		return
	}

	rawConn, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}

	sum := sha1.Sum([]byte(wsKey + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = rawConn.Close()
		return
	}
	if err := rw.Flush(); err != nil {
		_ = rawConn.Close()
		return
	}

	wc := &wsConn{
		conn:      rawConn,
		br:        rw.Reader,
		bw:        rw.Writer,
		sessionID: principal.SessionID,
		userID:    principal.User.ID,
	}

	if !a.registerWS(wc) {
		wc.writeClose(1001)
		wc.close()
		return
	}
	defer func() {
		a.unregisterWS(wc)
		wc.close()
	}()

	a.serveWSLoop(r, principal, wc)
}

func (a *Adapter) serveWSLoop(r *http.Request, principal identity.Principal, wc *wsConn) {
	readTimeout := a.wsReadTimeout
	if readTimeout <= 0 {
		readTimeout = defaultWSReadTimeout
	}
	pingInterval := a.wsPingInterval
	if pingInterval <= 0 {
		pingInterval = defaultWSPingInterval
	}

	// Send periodic WebSocket Ping frames and rely on the read deadline so dead
	// or idle hijacked connections always terminate and reclaim their goroutines.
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
			case <-ticker.C:
				if err := wc.writeFrame(wsOpPing, nil); err != nil {
					wc.close()
					return
				}
			}
		}
	}()
	defer func() {
		close(stopPing)
		wc.close()
		<-pingDone
	}()

	var fragBuf []byte
	var fragOpcode byte

	for {
		_ = wc.conn.SetReadDeadline(time.Now().Add(readTimeout))
		fin, op, payload, err := wc.readFrame()
		if err != nil {
			switch {
			case errors.Is(err, errWSFrameTooLarge):
				wc.writeClose(1009)
			case errors.Is(err, errWSProtocol):
				wc.writeClose(1002)
			}
			return
		}

		switch op {
		case wsOpPing:
			if err := wc.writeFrame(wsOpPong, payload); err != nil {
				return
			}
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			wc.writeClose(1000)
			return
		case wsOpText, wsOpBinary:
			if fragOpcode != 0 {
				wc.writeClose(1002)
				return
			}
			if !fin {
				fragOpcode = op
				fragBuf = append(fragBuf[:0], payload...)
				continue
			}
			if op == wsOpText {
				if err := a.handleWSTextMessage(r, principal, wc, payload); err != nil {
					return
				}
			}
		case wsOpContinuation:
			if fragOpcode == 0 {
				wc.writeClose(1002)
				return
			}
			if len(fragBuf)+len(payload) > wsMaxFrameSize {
				wc.writeClose(1009)
				return
			}
			fragBuf = append(fragBuf, payload...)
			if fin {
				full := append([]byte(nil), fragBuf...)
				fullOp := fragOpcode
				fragBuf = fragBuf[:0]
				fragOpcode = 0
				if fullOp == wsOpText {
					if err := a.handleWSTextMessage(r, principal, wc, full); err != nil {
						return
					}
				}
			}
		default:
			wc.writeClose(1002)
			return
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
		return wc.writeJSON(embyWSOutbound{
			MessageType: "KeepAlive",
			MessageID:   msg.MessageID,
		})
	case "sessionsstart":
		sessions := a.collectAuthorizedSessions(r.Context(), principal)
		return wc.writeJSON(embyWSOutbound{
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
		wc.writeClose(1000)
		wc.close()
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
		wc.writeClose(1000)
		wc.close()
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
		wc.writeClose(1001)
		wc.close()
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
	for _, wc := range targets {
		if err := wc.writeJSON(out); err != nil {
			wc.close()
		}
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
	if oPort == "" && rPort == "" {
		return true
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
