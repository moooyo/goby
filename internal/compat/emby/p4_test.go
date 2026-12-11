package emby

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/mpegts"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	wsGUID    = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpText  = 0x1
	wsOpClose = 0x8
	wsOpPing  = 0x9
	wsOpPong  = 0xA
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x * 255) / max(w, 1)),
				G: uint8((y * 255) / max(h, 1)),
				B: 128,
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

type p4EmbyEnv struct {
	adapter     *Adapter
	handler     http.Handler
	identitySvc *identity.Service
	catalogSvc  *catalog.Service
	playstate   *playstate.Service
	mediaPlane  *mediaplane.Service
	blobStore   blob.Store
	eventBus    bus.Bus

	aliceToken     string
	alicePrincipal identity.Principal
	bobToken       string
	bobPrincipal   identity.Principal
	adminToken     string
	adminPrincipal identity.Principal

	releasedMu       sync.Mutex
	releasedSessions []int64

	posterKey string
	assSubKey string
	srtSubKey string
}

func newP4EmbyEnv(t *testing.T) *p4EmbyEnv {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	evBus := bus.NewMemoryBus("node-p4")
	t.Cleanup(func() { _ = evBus.Close() })

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, evBus, identity.WithBcryptCost(4), identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1, 2},
	}); err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "bob",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:       "admin",
		Password:       "pass123",
		Role:           identity.RoleAdmin,
		AllowTranscode: &allowTC,
	}); err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}

	aliceTok, aliceP, err := idSvc.Authenticate(ctx, "alice", "pass123", "Infuse", "dev-alice-1", "emby", 0)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}
	bobTok, bobP, err := idSvc.Authenticate(ctx, "bob", "pass123", "Web", "dev-bob-1", "emby", 0)
	if err != nil {
		t.Fatalf("auth bob: %v", err)
	}
	adminTok, adminP, err := idSvc.Authenticate(ctx, "admin", "pass123", "AdminClient", "dev-admin-1", "emby", 0)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}

	blobStore := blob.NewMemoryStore(blob.WithClock(clock))
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader(makeTestPNG(t, 800, 600)))
	if err != nil {
		t.Fatalf("put poster: %v", err)
	}
	assContent := "[Script Info]\nScriptType: v4.00+\n\n[Events]\n" +
		"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,0:00:02.00,0:00:05.00,Default,,0,0,0,,{\\an8}Intro line\n" +
		"Dialogue: 0,0:00:08.00,0:00:13.50,Default,,0,0,0,,Straddling line\n" +
		"Dialogue: 0,0:00:15.00,0:00:18.00,Default,,0,0,0,,{\\i1}Later\\Nline{\\i0}\n"
	assKey, _, err := blobStore.Put(ctx, strings.NewReader(assContent))
	if err != nil {
		t.Fatalf("put ass: %v", err)
	}
	srtContent := "1\n00:00:01,000 --> 00:00:04,000\nEarly\n\n" +
		"2\n00:00:04,000 --> 00:00:08,500\nClamped\n\n" +
		"3\n00:00:12,000 --> 00:00:15,000\nLate\n"
	srtKey, _, err := blobStore.Put(ctx, strings.NewReader(srtContent))
	if err != nil {
		t.Fatalf("put srt: %v", err)
	}

	// Catalog items across Movies (lib 1), TV (lib 2), and Restricted Movies (lib 3).
	movie1 := catalog.ItemSummary{
		ID: 101, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Interstellar", SortTitle: "Interstellar", ReleaseYear: 2014,
		AddedAtUnix: 1700000100000, DurationMS: 10140000, PosterBlobKey: posterKey,
	}
	movie2 := catalog.ItemSummary{
		ID: 102, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "2001: A Space Odyssey", SortTitle: "2001: A Space Odyssey", ReleaseYear: 1968,
		AddedAtUnix: 1700000200000, DurationMS: 8940000, PosterBlobKey: posterKey,
	}
	movie3 := catalog.ItemSummary{
		ID: 103, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Dune", SortTitle: "Dune", ReleaseYear: 2021,
		AddedAtUnix: 1700000300000, DurationMS: 9300000, PosterBlobKey: posterKey,
	}
	series := catalog.ItemSummary{
		ID: 201, LibraryID: 2, Kind: catalog.KindSeries,
		Title: "Andor", SortTitle: "Andor", ReleaseYear: 2022, AddedAtUnix: 1700000400000,
	}
	season := catalog.ItemSummary{
		ID: 202, LibraryID: 2, Kind: catalog.KindSeason,
		Title: "Season 1", SortTitle: "Season 1", ParentID: 201, SeriesID: 201, GroupNum: 1,
	}
	episode := catalog.ItemSummary{
		ID: 203, LibraryID: 2, Kind: catalog.KindEpisode,
		Title: "Kassa", SortTitle: "Kassa", ParentID: 202, SeriesID: 201, GroupNum: 1, ItemNum: 1,
		DurationMS: 2400000, AddedAtUnix: 1700000500000,
	}
	restrictedMovie := catalog.ItemSummary{
		ID: 301, LibraryID: 3, Kind: catalog.KindMovie,
		Title: "Secret Film", SortTitle: "Secret Film", ReleaseYear: 2021,
		AddedAtUnix: 1700000600000, DurationMS: 5400000,
	}

	catRepo := &testCatalogRepo{
		shards: map[int64]catalog.LibraryShardData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 3},
				Items:   []catalog.ItemSummary{movie1, movie2, movie3},
			},
			2: {
				Library: catalog.LibraryView{ID: 2, Name: "TV Shows", Kind: catalog.LibraryKindTV, ItemCount: 3},
				Items:   []catalog.ItemSummary{series, season, episode},
			},
			3: {
				Library: catalog.LibraryView{ID: 3, Name: "Restricted", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{restrictedMovie},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			101: {
				ItemSummary: movie1,
				Genres:      []string{"Sci-Fi", "Drama"},
				Versions: []catalog.MediaVersion{{
					ID: 1001, ItemID: 101, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 5001, VersionID: 1001, LibraryID: 1, Container: "mkv", DurationMS: 10140000,
						Streams: []catalog.MediaStream{
							{AssetID: 5001, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{AssetID: 5001, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
							{AssetID: 5001, StreamIndex: 2, Kind: "subtitle", Codec: "ass", Language: "en", IsExternal: true, BlobKey: assKey},
							{AssetID: 5001, StreamIndex: 3, Kind: "subtitle", Codec: "srt", Language: "en", IsExternal: true, BlobKey: srtKey},
						},
					}},
				}},
			},
			102: {
				ItemSummary: movie2,
				Genres:      []string{"Sci-Fi"},
			},
			103: {
				ItemSummary: movie3,
				Genres:      []string{"Action", "Sci-Fi"},
			},
			203: {
				ItemSummary: episode,
				Markers: []catalog.MediaMarker{
					{AssetID: 5002, Kind: "recap", StartMS: 0, EndMS: 30_000, Title: "Recap"},
					{AssetID: 5002, Kind: "intro", StartMS: 35_000, EndMS: 115_000, Title: "Opening"},
					{AssetID: 5002, Kind: "chapter", StartMS: 115_000, EndMS: 2_280_000, Title: "Main"},
					{AssetID: 5002, Kind: "credits", StartMS: 2_280_000, EndMS: 2_400_000, Title: "Credits"},
				},
			},
			301: {
				ItemSummary: restrictedMovie,
				Genres:      []string{"Sci-Fi"},
				Markers:     []catalog.MediaMarker{{AssetID: 5003, Kind: "intro", StartMS: 10_000, EndMS: 60_000}},
			},
		},
	}

	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	// Set Alice playstate: movie1 played & favorite, movie2 unplayed, movie3 played.
	catSvc.ApplyPlaystate(aliceP.User.ID, 101, catalog.UserItemSummary{Watched: true, Favorite: true, PlayCount: 1})
	catSvc.ApplyPlaystate(aliceP.User.ID, 103, catalog.UserItemSummary{Watched: true, PlayCount: 1})

	psSvc := playstate.NewService(playstate.NewMemoryStore(), evBus, playstate.Config{
		NodeID:        "node-p4",
		FlushInterval: time.Hour,
		ActiveTTL:     5 * time.Minute,
	})

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys: map[uint32][]byte{
			1: []byte("0123456789abcdef0123456789abcdef"),
		},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movie.mkv": []byte("dummy")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = memBackend.Close() })
	resolver := &testAssetResolver{
		assets: map[int64]mediaplane.AssetMeta{
			5001: {AssetID: 5001, ItemID: 101, LibraryID: 1, RelPath: "movie.mkv", Container: "mkv"},
		},
		backend: memBackend,
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer, Assets: resolver, Blobs: blobStore, Now: clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	env := &p4EmbyEnv{
		identitySvc:    idSvc,
		catalogSvc:     catSvc,
		playstate:      psSvc,
		mediaPlane:     mpSvc,
		blobStore:      blobStore,
		eventBus:       evBus,
		aliceToken:     aliceTok,
		alicePrincipal: aliceP,
		bobToken:       bobTok,
		bobPrincipal:   bobP,
		adminToken:     adminTok,
		adminPrincipal: adminP,
		posterKey:      posterKey,
		assSubKey:      assKey,
		srtSubKey:      srtKey,
	}

	adapter := NewAdapter(Config{
		ServerID:   idcodec.EncodeHex32(42),
		ServerName: "Goby-P4",
		Identity:   idSvc,
		Catalog:    catSvc,
		Playstate:  psSvc,
		MediaPlane: mpSvc,
		Blobs:      blobStore,
		Bus:        evBus,
		ReleaseSession: func(sessionID int64) {
			env.releasedMu.Lock()
			env.releasedSessions = append(env.releasedSessions, sessionID)
			env.releasedMu.Unlock()
		},
		Now: clock,
	})
	if err := adapter.Start(ctx); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	env.adapter = adapter
	env.handler = adapter.Handler()
	return env
}

func TestEmbyActiveEncodingsCancellationAndRBAC(t *testing.T) {
	env := newP4EmbyEnv(t)

	// 1. Default cancels caller's own session.
	req := httptest.NewRequest(http.MethodDelete, "/emby/Videos/ActiveEncodings", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Non-admin cannot cancel another user's PlaySessionId.
	req = httptest.NewRequest(http.MethodDelete, "/emby/Videos/ActiveEncodings?PlaySessionId="+idcodec.EncodeHex32(env.bobPrincipal.SessionID), nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-user PlaySessionId, got %d", rec.Code)
	}

	// 3. Admin can cancel another user's PlaySessionId.
	req = httptest.NewRequest(http.MethodDelete, "/emby/Videos/ActiveEncodings?PlaySessionId="+idcodec.EncodeHex32(env.bobPrincipal.SessionID), nil)
	req.Header.Set("X-Emby-Token", env.adminToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for admin cross-user cancel, got %d", rec.Code)
	}

	env.releasedMu.Lock()
	got := append([]int64(nil), env.releasedSessions...)
	env.releasedMu.Unlock()
	if len(got) != 2 || got[0] != env.alicePrincipal.SessionID || got[1] != env.bobPrincipal.SessionID {
		t.Fatalf("unexpected released sessions: %v (want [%d, %d])", got, env.alicePrincipal.SessionID, env.bobPrincipal.SessionID)
	}
}

// --- Minimal RFC 6455 client helper for WebSocket integration tests ---

func dialTestWS(t *testing.T, addr, path string, headers map[string]string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	var req strings.Builder
	req.WriteString("GET " + path + " HTTP/1.1\r\n")
	req.WriteString("Host: " + addr + "\r\n")
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	req.WriteString("Sec-WebSocket-Key: " + key + "\r\n")
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, v := range headers {
		req.WriteString(k + ": " + v + "\r\n")
	}
	req.WriteString("\r\n")
	if _, err := conn.Write([]byte(req.String())); err != nil {
		t.Fatalf("write handshake: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 Switching Protocols, got %q", statusLine)
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	wantAccept := base64.StdEncoding.EncodeToString(sum[:])
	gotAccept := ""
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read header: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Sec-WebSocket-Accept") {
			gotAccept = strings.TrimSpace(v)
		}
	}
	if gotAccept != wantAccept {
		t.Fatalf("Sec-WebSocket-Accept = %q, want %q", gotAccept, wantAccept)
	}
	return conn, br
}

func writeMaskedClientFrame(t *testing.T, conn net.Conn, opcode byte, payload []byte) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteByte(0x80 | (opcode & 0x0F))
	n := len(payload)
	switch {
	case n <= 125:
		buf.WriteByte(0x80 | byte(n))
	case n <= 65535:
		buf.WriteByte(0x80 | 126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		buf.Write(ext[:])
	default:
		buf.WriteByte(0x80 | 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		buf.Write(ext[:])
	}
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	buf.Write(mask[:])
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i&3]
	}
	buf.Write(masked)
	if _, err := conn.Write(buf.Bytes()); err != nil {
		t.Fatalf("write client ws frame: %v", err)
	}
}

func readServerWSFrame(t *testing.T, conn net.Conn, br *bufio.Reader) (byte, []byte) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read server frame hdr: %v", err)
	}
	op := hdr[0] & 0x0F
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read ext16: %v", err)
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read ext64: %v", err)
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	payload := make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(br, payload); err != nil {
			t.Fatalf("read payload: %v", err)
		}
	}
	return op, payload
}

func TestEmbyWebSocketKeepAliveSessionsAndRemoteControlPush(t *testing.T) {
	env := newP4EmbyEnv(t)

	srv := httptest.NewServer(env.handler)
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	// Unauthenticated request fails with 401.
	resp, err := http.Get(srv.URL + "/embywebsocket")
	if err != nil {
		t.Fatalf("GET /embywebsocket: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// Non-upgrade authenticated request fails with 400.
	resp, err = http.Get(srv.URL + "/socket?api_key=" + env.aliceToken)
	if err != nil {
		t.Fatalf("GET /socket: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 without upgrade headers, got %d", resp.StatusCode)
	}

	// Connect via /embywebsocket?api_key=...
	conn, br := dialTestWS(t, addr, "/embywebsocket?api_key="+env.aliceToken, nil)

	// Ping -> Pong.
	writeMaskedClientFrame(t, conn, wsOpPing, []byte("hi"))
	op, payload := readServerWSFrame(t, conn, br)
	if op != wsOpPong || string(payload) != "hi" {
		t.Fatalf("expected Pong 'hi', got op=%d payload=%q", op, string(payload))
	}

	// KeepAlive echo.
	writeMaskedClientFrame(t, conn, wsOpText, []byte(`{"MessageType":"KeepAlive","MessageId":"k-1"}`))
	op, payload = readServerWSFrame(t, conn, br)
	if op != wsOpText {
		t.Fatalf("expected text frame, got op=%d", op)
	}
	var ka embyWSOutbound
	if err := json.Unmarshal(payload, &ka); err != nil {
		t.Fatalf("unmarshal KeepAlive: %v", err)
	}
	if ka.MessageType != "KeepAlive" || ka.MessageID != "k-1" {
		t.Fatalf("unexpected KeepAlive response: %+v", ka)
	}

	// SessionsStart returns Sessions message.
	writeMaskedClientFrame(t, conn, wsOpText, []byte(`{"MessageType":"SessionsStart"}`))
	op, payload = readServerWSFrame(t, conn, br)
	if op != wsOpText {
		t.Fatalf("expected text frame for SessionsStart, got op=%d", op)
	}
	var sessMsg embyWSOutbound
	if err := json.Unmarshal(payload, &sessMsg); err != nil {
		t.Fatalf("unmarshal Sessions: %v", err)
	}
	if sessMsg.MessageType != "Sessions" {
		t.Fatalf("expected MessageType=Sessions, got %q", sessMsg.MessageType)
	}

	// Trigger remote Playstate command via HTTP -> bus -> Start() subscriber -> WS push!
	cmdReq, _ := http.NewRequest(
		http.MethodPost,
		srv.URL+"/emby/Sessions/"+idcodec.EncodeHex32(env.alicePrincipal.SessionID)+"/Playing/Seek?SeekPositionTicks=123400000",
		nil,
	)
	cmdReq.Header.Set("X-Emby-Token", env.aliceToken)
	cmdResp, err := http.DefaultClient.Do(cmdReq)
	if err != nil {
		t.Fatalf("POST remote command: %v", err)
	}
	_ = cmdResp.Body.Close()
	if cmdResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 from remote play command, got %d", cmdResp.StatusCode)
	}

	op, payload = readServerWSFrame(t, conn, br)
	if op != wsOpText {
		t.Fatalf("expected text frame for pushed Playstate, got op=%d", op)
	}
	var push struct {
		MessageType string                   `json:"MessageType"`
		Data        embyPlaystateCommandData `json:"Data"`
	}
	if err := json.Unmarshal(payload, &push); err != nil {
		t.Fatalf("unmarshal pushed Playstate: %v", err)
	}
	if push.MessageType != "Playstate" || push.Data.Command != "Seek" || push.Data.SeekPositionTicks == nil || *push.Data.SeekPositionTicks != 123400000 {
		t.Fatalf("unexpected pushed Playstate payload: %+v", push)
	}

	// Also verify /socket with X-Emby-Token header and clean Close().
	conn2, br2 := dialTestWS(t, addr, "/socket", map[string]string{"X-Emby-Token": env.aliceToken})
	if err := env.adapter.Close(); err != nil {
		t.Fatalf("adapter.Close: %v", err)
	}
	op2, _ := readServerWSFrame(t, conn2, br2)
	if op2 != wsOpClose {
		t.Fatalf("expected Close frame on adapter.Close, got op=%d", op2)
	}
}

func TestEmbyConsumerEndpointsAndItemFilters(t *testing.T) {
	env := newP4EmbyEnv(t)

	// 1. GET /emby/Branding/Configuration (public).
	req := httptest.NewRequest(http.MethodGet, "/emby/Branding/Configuration", nil)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Branding/Configuration: expected 200, got %d", rec.Code)
	}

	// 2. GET /emby/MediaSegments/{itemId}
	epHex := idcodec.EncodeHex32(203)
	req = httptest.NewRequest(http.MethodGet, "/emby/MediaSegments/"+epHex, nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MediaSegments: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var segs mediaSegmentsResultDto
	if err := json.Unmarshal(rec.Body.Bytes(), &segs); err != nil {
		t.Fatalf("unmarshal MediaSegments: %v", err)
	}
	if segs.TotalRecordCount != 3 { // recap + intro + outro (chapter excluded)
		t.Fatalf("expected 3 media segments (recap/intro/outro), got %d: %+v", segs.TotalRecordCount, segs.Items)
	}
	if segs.Items[1].Type != "Intro" || segs.Items[1].StartTicks != 350_000_000 || segs.Items[1].EndTicks != 1_150_000_000 {
		t.Fatalf("unexpected intro segment: %+v", segs.Items[1])
	}

	// Restricted item MediaSegments -> 403.
	req = httptest.NewRequest(http.MethodGet, "/emby/MediaSegments/"+idcodec.EncodeHex32(301), nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted MediaSegments, got %d", rec.Code)
	}

	// 3. GET /emby/Episode/{itemId}/IntroTimestamps
	req = httptest.NewRequest(http.MethodGet, "/emby/Episode/"+epHex+"/IntroTimestamps", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("IntroTimestamps: expected 200, got %d", rec.Code)
	}
	var intro introTimestampsDto
	if err := json.Unmarshal(rec.Body.Bytes(), &intro); err != nil {
		t.Fatalf("unmarshal IntroTimestamps: %v", err)
	}
	if !intro.Valid || intro.IntroStart != 35 || intro.IntroEnd != 115 || intro.CreditsStart != 2280 {
		t.Fatalf("unexpected IntroTimestamps: %+v", intro)
	}

	// 4. GET /emby/Users/{userId}/Items/Counts
	aliceHex := idcodec.EncodeHex32(env.alicePrincipal.User.ID)
	req = httptest.NewRequest(http.MethodGet, "/emby/Users/"+aliceHex+"/Items/Counts", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Items/Counts: expected 200, got %d", rec.Code)
	}
	var counts itemCountsDto
	if err := json.Unmarshal(rec.Body.Bytes(), &counts); err != nil {
		t.Fatalf("unmarshal counts: %v", err)
	}
	// Alice has access to lib 1 (3 movies) and lib 2 (1 series, 1 episode); lib 3 restricted movie excluded!
	if counts.MovieCount != 3 || counts.SeriesCount != 1 || counts.EpisodeCount != 1 {
		t.Fatalf("unexpected counts for alice: %+v", counts)
	}

	// 5. GET /emby/Items/{itemId}/Ancestors
	req = httptest.NewRequest(http.MethodGet, "/emby/Items/"+epHex+"/Ancestors", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Ancestors: expected 200, got %d", rec.Code)
	}
	var ancestors []baseItemDto
	if err := json.Unmarshal(rec.Body.Bytes(), &ancestors); err != nil {
		t.Fatalf("unmarshal ancestors: %v", err)
	}
	if len(ancestors) != 3 || ancestors[0].Type != "Season" || ancestors[1].Type != "Series" || ancestors[2].Type != "CollectionFolder" {
		t.Fatalf("expected [Season, Series, CollectionFolder] ancestors, got %+v", ancestors)
	}

	// 6. /Items filters: IsUnplayed, IsPlayed, IsFavorite, Genres, Years, NameStartsWith, Ids.
	lib1Hex := idcodec.EncodeHex32(1)
	checkFilter := func(query string, wantNames ...string) {
		t.Helper()
		u := "/emby/Users/" + aliceHex + "/Items?" + query
		rq := httptest.NewRequest(http.MethodGet, u, nil)
		rq.Header.Set("X-Emby-Token", env.aliceToken)
		rc := httptest.NewRecorder()
		env.handler.ServeHTTP(rc, rq)
		if rc.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", query, rc.Code, rc.Body.String())
		}
		var res itemsResultDto
		if err := json.Unmarshal(rc.Body.Bytes(), &res); err != nil {
			t.Fatalf("%s: unmarshal: %v", query, err)
		}
		if res.TotalRecordCount != len(wantNames) || len(res.Items) != len(wantNames) {
			t.Fatalf("%s: got %d items (%+v), want %v", query, len(res.Items), res.Items, wantNames)
		}
		for i, want := range wantNames {
			if res.Items[i].Name != want {
				t.Fatalf("%s: item[%d]=%q, want %q", query, i, res.Items[i].Name, want)
			}
		}
	}

	checkFilter("ParentId="+lib1Hex+"&Filters=IsUnplayed", "2001: A Space Odyssey")
	checkFilter("ParentId="+lib1Hex+"&Filters=IsPlayed", "Dune", "Interstellar")
	checkFilter("ParentId="+lib1Hex+"&Filters=IsFavorite", "Interstellar")
	checkFilter("ParentId="+lib1Hex+"&Genres=Action", "Dune")
	checkFilter("ParentId="+lib1Hex+"&Years=2014,2021", "Dune", "Interstellar")
	checkFilter("ParentId="+lib1Hex+"&NameStartsWith=i", "Interstellar")
	checkFilter("ParentId="+lib1Hex+"&NameStartsWith=%23", "2001: A Space Odyssey")
	checkFilter("Ids="+idcodec.EncodeHex32(101)+","+idcodec.EncodeHex32(301), "Interstellar")

	// 7. POST /emby/Sessions/Logout revokes session immediately.
	req = httptest.NewRequest(http.MethodPost, "/emby/Sessions/Logout", nil)
	req.Header.Set("X-Emby-Token", env.bobToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("Sessions/Logout: expected 204, got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/emby/System/Info", nil)
	req.Header.Set("X-Emby-Token", env.bobToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", rec.Code)
	}
}

func TestEmbyDeviceProfileFidelityConditions(t *testing.T) {
	dp := &embyDeviceProfile{
		Name: "Strict TV",
		DirectPlayProfiles: []embyDirectPlayProfile{
			{Type: "Video", Container: "mkv,mp4", VideoCodec: "h264,hevc", AudioCodec: "aac,eac3"},
		},
		ContainerProfiles: []embyContainerProfile{
			{
				Type:      "Video",
				Container: "mp4",
				Conditions: []embyProfileCondition{
					{Condition: "NotEquals", Property: "VideoCodec", Value: "hevc"},
				},
			},
		},
		CodecProfiles: []embyCodecProfile{
			{
				Type:  "Video",
				Codec: "h264",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "VideoLevel", Value: "41"},
					{Condition: "EqualsAny", Property: "VideoProfile", Value: "high|main|baseline"},
					{Condition: "LessThanEqual", Property: "VideoBitrate", Value: "12000000"},
					{Condition: "Equals", Property: "IsInterlaced", Value: "false"},
				},
			},
			{
				Type:  "Video",
				Codec: "hevc",
				Conditions: []embyProfileCondition{
					{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR|HDR10|DOVI"},
					{Condition: "NotEquals", Property: "VideoRangeType", Value: "DOVI"},
					{Condition: "EqualsAny", Property: "VideoProfile", Value: "main|main 10"},
				},
			},
			{
				Type:  "VideoAudio",
				Codec: "aac",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "AudioBitrate", Value: "192000"},
				},
			},
		},
		SubtitleProfiles: []embySubtitleProfile{
			{Format: "ass", Method: "External", Language: "ja", Container: "mkv"},
		},
	}

	cap := translateDeviceProfile(dp, playbackInfoRequest{})

	// H.264 level 41 -> 1920x1080, 8-bit profile -> MaxBitDepth 8, VideoBitrate -> 12 Mbps.
	h264c := cap.VideoConstraints["h264"]
	if h264c.MaxWidth != 1920 || h264c.MaxHeight != 1080 || h264c.MaxBitDepth != 8 {
		t.Fatalf("unexpected h264 constraint: %+v", h264c)
	}
	if cap.MaxBitrateBPS != 12_000_000 {
		t.Fatalf("expected MaxBitrateBPS=12000000, got %d", cap.MaxBitrateBPS)
	}

	// HEVC NotEquals DOVI -> SupportsHDR=true, SupportsDV=false, MaxBitDepth=10.
	hevcc := cap.VideoConstraints["hevc"]
	if !hevcc.SupportsHDR || hevcc.SupportsDV || hevcc.MaxBitDepth != 10 {
		t.Fatalf("unexpected hevc constraint (NotEquals DOVI must exclude DV while keeping HDR): %+v", hevcc)
	}

	// AAC AudioBitrate 192kbps -> MaxAudioChannels=2 without crushing video MaxBitrateBPS.
	aacc := cap.AudioConstraints["aac"]
	if aacc.MaxAudioChannels != 2 {
		t.Fatalf("expected aac MaxAudioChannels=2 from 192kbps AudioBitrate, got %+v", aacc)
	}

	// SubtitleProfile Language/Container scoping.
	if got := chooseExternalSubtitleFormat("ass", "ja", "mkv", dp.SubtitleProfiles); got != "ass" {
		t.Fatalf("expected ass for ja/mkv, got %q", got)
	}
	if got := chooseExternalSubtitleFormat("ass", "en", "mkv", dp.SubtitleProfiles); got != "vtt" {
		t.Fatalf("expected vtt fallback for en/mkv, got %q", got)
	}
	if got := chooseExternalSubtitleFormat("ass", "ja", "mp4", dp.SubtitleProfiles); got != "vtt" {
		t.Fatalf("expected vtt fallback for ja/mp4, got %q", got)
	}
}

func TestEmbyImageResizeAndLRU(t *testing.T) {
	env := newP4EmbyEnv(t)
	itemHex := idcodec.EncodeHex32(101)

	// 1. Downscale 800x600 PNG with maxWidth=200 (quantized upward to canonical bucket 240 -> 240x180 JPEG).
	req := httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/Images/Primary?maxWidth=200&quality=75", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resized image status = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("expected image/jpeg, got %q", ct)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("jpeg.Decode resized: %v", err)
	}
	if decoded.Bounds().Dx() != 240 || decoded.Bounds().Dy() != 180 {
		t.Fatalf("expected 240x180 (quantized bucket), got %dx%d", decoded.Bounds().Dx(), decoded.Bounds().Dy())
	}

	// 2. Concurrent cached hits under -race.
	var wg sync.WaitGroup
	var bad atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r2 := httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/Images/Primary?maxWidth=200&quality=75", nil)
			r2.Header.Set("X-Emby-Token", env.aliceToken)
			w2 := httptest.NewRecorder()
			env.handler.ServeHTTP(w2, r2)
			if w2.Code != http.StatusOK || !bytes.Equal(w2.Body.Bytes(), rec.Body.Bytes()) {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("concurrent resized image cache check failed (%d mismatches)", bad.Load())
	}

	// 3. Never upscale: maxWidth=1200 on 800x600 PNG returns original PNG bytes.
	req = httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/Images/Primary?maxWidth=1200", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("non-upscale image status = %d", rec.Code)
	}
	if _, fmtName, err := image.Decode(bytes.NewReader(rec.Body.Bytes())); err != nil || fmtName != "png" {
		t.Fatalf("expected original PNG passthrough without upscaling, got fmt=%q err=%v", fmtName, err)
	}
}

func TestEmbyLegacyTVZeroTranscodeTSHLS(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	evBus := bus.NewMemoryBus("node-ts")
	t.Cleanup(func() { _ = evBus.Close() })

	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus, identity.WithBcryptCost(4), identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	allowTC := false // Prove zero-transcode works even when transcoding is disallowed!
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "tizen",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	userTok, _, err := idSvc.Authenticate(ctx, "tizen", "pass123", "Emby for Samsung", "tv-tizen-1", "emby", 0)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	mp4Bytes := buildSyntheticTestMP4()
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/interstellar.mkv": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = memBackend.Close() })

	movie1 := catalog.ItemSummary{
		ID: 101, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Interstellar", SortTitle: "Interstellar", ReleaseYear: 2014,
		AddedAtUnix: 1700000100000, DurationMS: 8000,
	}
	restricted := catalog.ItemSummary{
		ID: 301, LibraryID: 3, Kind: catalog.KindMovie,
		Title: "Restricted", SortTitle: "Restricted", ReleaseYear: 2021,
		AddedAtUnix: 1700000200000, DurationMS: 8000,
	}
	catRepo := &testCatalogRepo{
		shards: map[int64]catalog.LibraryShardData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{movie1},
			},
			3: {
				Library: catalog.LibraryView{ID: 3, Name: "Secret", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{restricted},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			101: {
				ItemSummary: movie1,
				Versions: []catalog.MediaVersion{{
					ID: 1001, ItemID: 101, Label: "720p MKV", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 5001, VersionID: 1001, LibraryID: 1, RelPath: "movies/interstellar.mkv",
						Container: "mkv", DurationMS: 8000, FileSize: int64(len(mp4Bytes)), MediaRevision: 1,
						Streams: []catalog.MediaStream{
							{AssetID: 5001, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1280, Height: 720, BitDepth: 8},
							{AssetID: 5001, StreamIndex: 1, Kind: "audio", Codec: "aac", Language: "eng", Channels: 2, IsDefault: true},
						},
					}},
				}},
			},
			301: {ItemSummary: restricted},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	// MediaPlane has NO Transcoder (proves zero FFmpeg execution).
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Assets: &testAssetResolver{
			backend: memBackend,
			assets: map[int64]mediaplane.AssetMeta{
				5001: {
					AssetID:       5001,
					ItemID:        101,
					LibraryID:     1,
					RelPath:       "movies/interstellar.mkv",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mkv",
					DurationMS:    8000,
					MediaRevision: 1,
					Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
					AudioTracks:   []mediaplane.TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
				},
			},
		},
		Now: clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	adapter := NewAdapter(Config{
		ServerID:   idcodec.EncodeHex32(42),
		ServerName: "Goby-TS-Test",
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        clock,
	})
	handler := adapter.Handler()
	itemHex := idcodec.EncodeHex32(101)

	// 1. Simulate Samsung Tizen legacy TV PlaybackInfo for an MKV (cannot Direct Play MP4-only profile).
	tizenBody := `{
		"DeviceProfile": {
			"Name": "Samsung Smart TV (Tizen)",
			"MaxStreamingBitrate": 40000000,
			"DirectPlayProfiles": [
				{"Type": "Video", "Container": "mp4", "VideoCodec": "h264,hevc", "AudioCodec": "aac,ac3"}
			],
			"TranscodingProfiles": [
				{"Type": "Video", "Protocol": "hls", "Container": "ts", "VideoCodec": "h264,hevc", "AudioCodec": "aac,ac3"}
			]
		}
	}`
	req := httptest.NewRequest(http.MethodPost, "/emby/Items/"+itemHex+"/PlaybackInfo", strings.NewReader(tizenBody))
	req.Header.Set("X-Emby-Token", userTok)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status=%d body=%s", rec.Code, rec.Body.String())
	}

	var pi playbackInfoResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pi); err != nil {
		t.Fatalf("unmarshal PlaybackInfo: %v", err)
	}
	if len(pi.MediaSources) != 1 {
		t.Fatalf("expected 1 MediaSource, got %d", len(pi.MediaSources))
	}
	ms := pi.MediaSources[0]
	if ms.SupportsDirectPlay || !ms.SupportsDirectStream || ms.TranscodingContainer != "ts" || ms.TranscodingSubProtocol != "hls" {
		t.Fatalf("expected Tier 1 TS HLS remux MediaSource, got %+v", ms)
	}
	if !strings.HasPrefix(ms.TranscodingURL, "/emby/Videos/"+itemHex+"/remux-ts/master.m3u8?") {
		t.Fatalf("unexpected TranscodingUrl: %q", ms.TranscodingURL)
	}

	// 2. Fetch Emby master.m3u8 using ONLY the signed URL (no X-Emby-Token, zero 302 redirects).
	masterRec := httptest.NewRecorder()
	handler.ServeHTTP(masterRec, httptest.NewRequest(http.MethodGet, ms.TranscodingURL, nil))
	if masterRec.Code != http.StatusOK {
		t.Fatalf("master.m3u8 status=%d body=%q", masterRec.Code, masterRec.Body.String())
	}
	masterStr := masterRec.Body.String()
	if !strings.Contains(masterStr, "#EXT-X-VERSION:3\n") {
		t.Fatalf("master.m3u8 missing HLS v3 header:\n%s", masterStr)
	}
	var variantRel string
	for _, line := range strings.Split(masterStr, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			variantRel = line
			break
		}
	}
	if variantRel == "" || !strings.Contains(variantRel, "audio-1/main.m3u8") {
		t.Fatalf("unexpected variant URI in master.m3u8: %q\n%s", variantRel, masterStr)
	}

	// 3. Resolve relative variant URI -> fetch Emby main.m3u8 (HTTP 200, zero 302).
	masterURL, err := url.Parse(ms.TranscodingURL)
	if err != nil {
		t.Fatalf("parse master URL: %v", err)
	}
	playlistURL, err := masterURL.Parse(variantRel)
	if err != nil {
		t.Fatalf("resolve playlist URL: %v", err)
	}
	plRec := httptest.NewRecorder()
	handler.ServeHTTP(plRec, httptest.NewRequest(http.MethodGet, playlistURL.String(), nil))
	if plRec.Code != http.StatusOK {
		t.Fatalf("main.m3u8 status=%d body=%q", plRec.Code, plRec.Body.String())
	}
	plStr := plRec.Body.String()
	if !strings.Contains(plStr, "#EXT-X-VERSION:3\n") || strings.Contains(plStr, "#EXT-X-MAP") {
		t.Fatalf("unexpected TS main.m3u8:\n%s", plStr)
	}
	var seg0Rel string
	for _, line := range strings.Split(plStr, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			seg0Rel = line
			break
		}
	}
	if seg0Rel == "" || !strings.Contains(seg0Rel, "seg/0.ts") {
		t.Fatalf("unexpected seg/0.ts URI in main.m3u8: %q\n%s", seg0Rel, plStr)
	}

	// 4. Resolve relative seg/0.ts URI -> fetch valid video/mp2t MPEG-TS bytes (HTTP 200, zero 302).
	seg0URL, err := playlistURL.Parse(seg0Rel)
	if err != nil {
		t.Fatalf("resolve seg/0.ts URL: %v", err)
	}
	segRec := httptest.NewRecorder()
	handler.ServeHTTP(segRec, httptest.NewRequest(http.MethodGet, seg0URL.String(), nil))
	if segRec.Code != http.StatusOK {
		t.Fatalf("seg/0.ts status=%d body=%q", segRec.Code, segRec.Body.String())
	}
	if ct := segRec.Header().Get("Content-Type"); ct != "video/mp2t" {
		t.Fatalf("seg/0.ts Content-Type = %q, want video/mp2t", ct)
	}
	tsData := segRec.Body.Bytes()
	if len(tsData) == 0 || len(tsData)%mpegts.PacketSize != 0 {
		t.Fatalf("invalid TS segment length: %d", len(tsData))
	}
	var sawVideo, sawAudio bool
	for off := 0; off < len(tsData); off += mpegts.PacketSize {
		if tsData[off] != mpegts.SyncByte {
			t.Fatalf("packet %d missing 0x47 sync byte", off/mpegts.PacketSize)
		}
		pid := uint16(tsData[off+1]&0x1F)<<8 | uint16(tsData[off+2])
		if pid == mpegts.PIDVideo {
			sawVideo = true
		}
		if pid == mpegts.PIDAudio {
			sawAudio = true
		}
	}
	if !sawVideo || !sawAudio {
		t.Fatalf("expected video and audio PIDs in Emby TS segment: sawVideo=%v sawAudio=%v", sawVideo, sawAudio)
	}

	// 5. Security/RBAC checks: missing credentials -> 401; replaying item 101's ticket on item 301 -> 403.
	unauthRec := httptest.NewRecorder()
	handler.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/remux-ts/master.m3u8", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated TS master status=%d, want 401", unauthRec.Code)
	}
	otherItemHex := idcodec.EncodeHex32(301)
	replayURL := strings.Replace(ms.TranscodingURL, itemHex, otherItemHex, 1)
	replayRec := httptest.NewRecorder()
	handler.ServeHTTP(replayRec, httptest.NewRequest(http.MethodGet, replayURL, nil))
	if replayRec.Code != http.StatusForbidden {
		t.Fatalf("cross-item ticket replay status=%d, want 403", replayRec.Code)
	}
}

func TestEmbySubtitleConversionAndStartPosTicksShift(t *testing.T) {
	env := newP4EmbyEnv(t)
	itemHex := idcodec.EncodeHex32(101)
	assetHex := idcodec.EncodeHex32(5001)

	// 1. Stored ASS (index 2) requested as Stream.srt must convert to real SRT (never raw ASS!).
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/"+assetHex+"/Subtitles/2/Stream.srt", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ASS->SRT status = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "[Script Info]") || strings.Contains(body, "Dialogue:") {
		t.Fatalf("raw ASS leaked when SRT was requested: %q", body)
	}
	if !strings.Contains(body, "00:00:02,000 --> 00:00:05,000\nIntro line") || !strings.Contains(body, "Later\nline") {
		t.Fatalf("unexpected ASS->SRT body: %q", body)
	}

	// 2. Stored ASS (index 2) requested as Stream.vtt with startPosTicks=100000000 (10s):
	//    cue 2-5s dropped, cue 8-13.5s clamped to 0-3.5s, cue 15-18s shifted to 5-8s.
	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/"+assetHex+"/Subtitles/2/100000000/Stream.vtt", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ASS->VTT shifted status = %d: %s", rec.Code, rec.Body.String())
	}
	vttBody := rec.Body.String()
	if strings.Contains(vttBody, "Intro line") {
		t.Fatalf("cue ending before startPosTicks must be dropped: %q", vttBody)
	}
	if !strings.Contains(vttBody, "00:00:00.000 --> 00:00:03.500\nStraddling line") {
		t.Fatalf("expected clamped cue in shifted VTT, got: %q", vttBody)
	}
	if !strings.Contains(vttBody, "00:00:05.000 --> 00:00:08.000\nLater\nline") {
		t.Fatalf("expected shifted later cue in VTT, got: %q", vttBody)
	}

	// 3. Stored SRT (index 3) requested as Stream.srt with startPosTicks=50000000 (5s).
	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/"+assetHex+"/Subtitles/3/50000000/Stream.srt", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("SRT shifted status = %d", rec.Code)
	}
	srtBody := rec.Body.String()
	if strings.Contains(srtBody, "Early") || !strings.Contains(srtBody, "1\n00:00:00,000 --> 00:00:03,500\nClamped") {
		t.Fatalf("unexpected shifted SRT: %q", srtBody)
	}
}

func TestEmbyParentIDLibraryCollisionWithSeriesItem1(t *testing.T) {
	ctx := context.Background()
	evBus := bus.NewMemoryBus("node-parent-collision")
	defer evBus.Close()

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, evBus, identity.WithBcryptCost(4))
	defer idSvc.Close()

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "viewer-pass-1",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, principal, err := idSvc.Authenticate(ctx, "viewer", "viewer-pass-1", "Infuse", "dev-1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	// Simulate fresh PostgreSQL sequence collision:
	// libraries.id = 1 AND catalog_items.id = 1 (a Series!).
	idx := catalog.NewIndex(catalog.DefaultIndexConfig())
	idx.ReplaceLibrary(catalog.LibraryShardData{
		Library: catalog.LibraryView{ID: 1, Name: "Mixed Media", Kind: catalog.LibraryKindMixed, ItemCount: 6},
		Items: []catalog.ItemSummary{
			{ID: 1, LibraryID: 1, Kind: catalog.KindSeries, Title: "Andor", SortTitle: "andor"},
			{ID: 2, LibraryID: 1, Kind: catalog.KindSeason, ParentID: 1, SeriesID: 1, GroupNum: 1, Title: "Season 1", SortTitle: "season 01"},
			{ID: 3, LibraryID: 1, Kind: catalog.KindEpisode, ParentID: 2, SeriesID: 1, GroupNum: 1, ItemNum: 1, Title: "Kassa", SortTitle: "kassa"},
			{ID: 4, LibraryID: 1, Kind: catalog.KindMovie, Title: "Rogue One", SortTitle: "rogue one", ReleaseYear: 2016},
			{ID: 100, LibraryID: 1, Kind: catalog.KindSeries, Title: "Severance", SortTitle: "severance"},
			{ID: 101, LibraryID: 1, Kind: catalog.KindSeason, ParentID: 100, SeriesID: 100, GroupNum: 1, Title: "Season 1", SortTitle: "season 01"},
		},
	})
	catSvc := catalog.NewService(idx, nil)

	adapter := NewAdapter(Config{
		ServerName: "Goby",
		Identity:   idSvc,
		Catalog:    catSvc,
	})
	defer adapter.Close()
	handler := adapter.Handler()

	userHex := idcodec.EncodeHex32(principal.User.ID)
	lib1Hex := idcodec.EncodeHex32(1)
	season2Hex := idcodec.EncodeHex32(2)
	series100Hex := idcodec.EncodeHex32(100)

	fetchItems := func(query string) []baseItemDto {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/emby/Users/"+userHex+"/Items?"+query, nil)
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET Items?%s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		var out itemsResultDto
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode Items?%s: %v", query, err)
		}
		return out.Items
	}

	// 1. ParentId=1 with IncludeItemTypes=Movie must resolve Library #1 (returning Rogue One), NOT Series #1.
	movies := fetchItems("ParentId=" + lib1Hex + "&IncludeItemTypes=Movie")
	if len(movies) != 1 || movies[0].Name != "Rogue One" {
		t.Fatalf("ParentId=1&IncludeItemTypes=Movie = %+v, want [Rogue One]", movies)
	}

	// 2. ParentId=1 with IncludeItemTypes=Series must resolve Library #1 (returning Andor & Severance).
	series := fetchItems("ParentId=" + lib1Hex + "&IncludeItemTypes=Series")
	if len(series) != 2 || series[0].Name != "Andor" || series[1].Name != "Severance" {
		t.Fatalf("ParentId=1&IncludeItemTypes=Series = %+v, want [Andor, Severance]", series)
	}

	// 3. ParentId=1 with NO IncludeItemTypes must resolve Library #1 root grid (includes Rogue One), NOT Series #1's seasons.
	allLib1 := fetchItems("ParentId=" + lib1Hex)
	foundMovie := false
	for _, it := range allLib1 {
		if it.Name == "Rogue One" {
			foundMovie = true
		}
	}
	if !foundMovie || len(allLib1) < 2 {
		t.Fatalf("ParentId=1 (bare) resolved Series #1 instead of Library #1: %+v", allLib1)
	}

	// 4. Explicit non-recursive child drill-down ParentId=1&IncludeItemTypes=Season still drills into Series #1.
	seasonsOf1 := fetchItems("ParentId=" + lib1Hex + "&IncludeItemTypes=Season")
	if len(seasonsOf1) != 1 || seasonsOf1[0].ID != season2Hex {
		t.Fatalf("ParentId=1&IncludeItemTypes=Season = %+v, want [Season 1 (#2)]", seasonsOf1)
	}

	// 5. Non-colliding Series #100 and Season #2 drill-downs work even without IncludeItemTypes.
	seasonsOf100 := fetchItems("ParentId=" + series100Hex)
	if len(seasonsOf100) != 1 || seasonsOf100[0].ID != idcodec.EncodeHex32(101) {
		t.Fatalf("ParentId=100 = %+v, want [Season 1 (#101)]", seasonsOf100)
	}
	episodesOf2 := fetchItems("ParentId=" + season2Hex)
	if len(episodesOf2) != 1 || episodesOf2[0].Name != "Kassa" {
		t.Fatalf("ParentId=2 = %+v, want [Kassa]", episodesOf2)
	}
}

func TestEmbyWebSocketOriginValidationAndIdleDeadline(t *testing.T) {
	env := newP4EmbyEnv(t)
	env.adapter.wsPingInterval = 30 * time.Millisecond
	env.adapter.wsReadTimeout = 110 * time.Millisecond

	srv := httptest.NewServer(env.handler)
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	sendUpgrade := func(origin string) string {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial %s: %v", addr, err)
		}
		defer conn.Close()
		key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
		var req strings.Builder
		req.WriteString("GET /embywebsocket?api_key=" + env.aliceToken + " HTTP/1.1\r\n")
		req.WriteString("Host: " + addr + "\r\n")
		req.WriteString("Upgrade: websocket\r\n")
		req.WriteString("Connection: Upgrade\r\n")
		req.WriteString("Sec-WebSocket-Key: " + key + "\r\n")
		req.WriteString("Sec-WebSocket-Version: 13\r\n")
		if origin != "" {
			req.WriteString("Origin: " + origin + "\r\n")
		}
		req.WriteString("\r\n")
		if _, err := conn.Write([]byte(req.String())); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		br := bufio.NewReader(conn)
		statusLine, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read status line: %v", err)
		}
		return statusLine
	}

	// 1. Cross-origin, null-origin, and wrong-port browser requests MUST be rejected with 403.
	for _, badOrigin := range []string{
		"https://evil.example.com",
		"http://" + addr + ".evil.com",
		"null",
		"http://127.0.0.1:65432",
	} {
		status := sendUpgrade(badOrigin)
		if !strings.Contains(status, "403") {
			t.Fatalf("Origin=%q status=%q, want 403 Forbidden", badOrigin, status)
		}
	}

	// 2. Matching Origin is accepted (101 Switching Protocols).
	sameOriginConn, sameOriginBR := dialTestWS(t, addr, "/embywebsocket?api_key="+env.aliceToken, map[string]string{
		"Origin": "http://" + addr,
	})

	// 3. Idle connection receives server Ping frames and is closed + unregistered after wsReadTimeout.
	op, _ := readServerWSFrame(t, sameOriginConn, sameOriginBR)
	if op != wsOpPing {
		t.Fatalf("expected periodic server Ping frame (0x9), got opcode=0x%x", op)
	}

	// Do not send Pong; wait for server read deadline to close and unregister the connection.
	deadline := time.Now().Add(2 * time.Second)
	for {
		env.adapter.wsMu.RLock()
		active := len(env.adapter.wsConns[env.alicePrincipal.SessionID])
		env.adapter.wsMu.RUnlock()
		if active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle WebSocket connection was not closed/unregistered after read timeout (active=%d)", active)
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = sameOriginConn.Close()

	// 4. Healthy native client (empty Origin) responding with Pong stays alive past 2x wsReadTimeout.
	aliveConn, aliveBR := dialTestWS(t, addr, "/socket", map[string]string{"X-Emby-Token": env.aliceToken})
	defer aliveConn.Close()

	keepAliveUntil := time.Now().Add(240 * time.Millisecond)
	pongsSent := 0
	for time.Now().Before(keepAliveUntil) {
		op, payload := readServerWSFrame(t, aliveConn, aliveBR)
		if op == wsOpPing {
			writeMaskedClientFrame(t, aliveConn, wsOpPong, payload)
			pongsSent++
		}
	}
	if pongsSent < 2 {
		t.Fatalf("expected >=2 ping/pong cycles to keep connection alive, got %d", pongsSent)
	}
	writeMaskedClientFrame(t, aliveConn, wsOpText, []byte(`{"MessageType":"KeepAlive","MessageId":"alive-1"}`))
	for {
		op, payload := readServerWSFrame(t, aliveConn, aliveBR)
		if op == wsOpPing {
			writeMaskedClientFrame(t, aliveConn, wsOpPong, payload)
			continue
		}
		if op != wsOpText || !strings.Contains(string(payload), `"KeepAlive"`) {
			t.Fatalf("expected KeepAlive response after Pong keepalive, got op=0x%x payload=%q", op, string(payload))
		}
		break
	}
}

func TestEmbyRemoteCapsTTLExpiryAndCapEviction(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	a := NewAdapter(Config{Now: nowFn})
	if a.effectiveRemoteCapsMax() != 16384 {
		t.Fatalf("default remoteCaps max = %d, want 16384", a.effectiveRemoteCapsMax())
	}
	if a.effectiveRemoteCapsTTL() != 24*time.Hour {
		t.Fatalf("default remoteCaps TTL = %v, want 24h", a.effectiveRemoteCapsTTL())
	}

	// 1. Cap eviction: bound to 4 entries, insert 6 entries with increasing timestamps -> oldest 2 evicted!
	a.remoteCapsMax = 4
	for sid := int64(1); sid <= 6; sid++ {
		advance(time.Second)
		a.putRemoteCaps(sessionCapabilities{
			SessionID:            sid,
			UserID:               100,
			Client:               "EmbyWeb",
			SupportsMediaControl: true,
		})
	}
	a.remoteMu.RLock()
	if len(a.remoteCaps) != 4 {
		a.remoteMu.RUnlock()
		t.Fatalf("len(remoteCaps) = %d, want 4", len(a.remoteCaps))
	}
	for _, evicted := range []int64{1, 2} {
		if _, exists := a.remoteCaps[evicted]; exists {
			a.remoteMu.RUnlock()
			t.Fatalf("expected oldest session %d to be evicted", evicted)
		}
	}
	for _, kept := range []int64{3, 4, 5, 6} {
		if rc, exists := a.remoteCaps[kept]; !exists || rc.updatedAt.IsZero() {
			a.remoteMu.RUnlock()
			t.Fatalf("expected session %d kept with non-zero updatedAt, got exists=%v rc=%+v", kept, exists, rc)
		}
	}
	a.remoteMu.RUnlock()

	// 2. 24h TTL expiry: advance 25h -> collectAuthorizedSessions ignores expired entries,
	//    and inserting a fresh entry prunes all expired entries from remoteCaps!
	advance(25 * time.Hour)
	alice := identity.Principal{User: identity.User{ID: 100, Role: identity.RoleUser}, SessionID: 99}
	if sessions := a.collectAuthorizedSessions(context.Background(), alice); len(sessions) != 0 {
		t.Fatalf("expected 0 sessions after 24h TTL expiry, got %+v", sessions)
	}
	a.putRemoteCaps(sessionCapabilities{
		SessionID:            7,
		UserID:               100,
		Client:               "FreshClient",
		SupportsMediaControl: true,
	})
	a.remoteMu.RLock()
	if len(a.remoteCaps) != 1 {
		a.remoteMu.RUnlock()
		t.Fatalf("expected expired entries pruned on insert (len=1), got len=%d", len(a.remoteCaps))
	}
	if _, ok := a.remoteCaps[7]; !ok {
		a.remoteMu.RUnlock()
		t.Fatal("expected fresh session 7 to remain after TTL prune")
	}
	a.remoteMu.RUnlock()
}

func TestEmbyCrossNodeLogoutCleansRemoteCapsAndClosesPeerWebSocket(t *testing.T) {
	ctx := context.Background()
	sharedBus := bus.NewMemoryBus("cluster-emby-logout")
	defer func() { _ = sharedBus.Close() }()

	idRepo := identity.NewMemoryRepository()
	idSvcA := identity.NewService(idRepo, sharedBus)
	idSvcB := identity.NewService(idRepo, sharedBus)
	defer func() { _ = idSvcA.Close(); _ = idSvcB.Close() }()

	if _, err := idSvcA.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "alice-password",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, principal, err := idSvcA.Authenticate(ctx, "alice", "alice-password", "EmbyTV", "tv-1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	adapterA := NewAdapter(Config{ServerName: "NodeA", Identity: idSvcA, Bus: sharedBus})
	adapterB := NewAdapter(Config{ServerName: "NodeB", Identity: idSvcB, Bus: sharedBus})
	if err := adapterA.Start(ctx); err != nil {
		t.Fatalf("adapterA.Start: %v", err)
	}
	if err := adapterB.Start(ctx); err != nil {
		t.Fatalf("adapterB.Start: %v", err)
	}
	defer func() { _ = adapterA.Close(); _ = adapterB.Close() }()

	srvB := httptest.NewServer(adapterB.Handler())
	defer srvB.Close()
	addrB := strings.TrimPrefix(srvB.URL, "http://")

	// 1. Client posts capabilities and opens WebSocket on Node B.
	capReq, _ := http.NewRequest(http.MethodPost, srvB.URL+"/emby/Sessions/Capabilities/Full",
		strings.NewReader(`{"SupportsMediaControl":true,"PlayableMediaTypes":["Video"],"SupportedCommands":["Pause"]}`))
	capReq.Header.Set("X-Emby-Token", tok)
	capReq.Header.Set("Content-Type", "application/json")
	capResp, err := srvB.Client().Do(capReq)
	if err != nil || capResp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST capabilities on Node B: resp=%v err=%v", capResp, err)
	}
	_ = capResp.Body.Close()

	wsConnB, wsBRB := dialTestWS(t, addrB, "/embywebsocket", map[string]string{"X-Emby-Token": tok})
	defer func() { _ = wsConnB.Close() }()

	// Confirm remoteCaps and active WS exist on Node B (and remoteCaps replicated to Node A).
	adapterB.remoteMu.RLock()
	_, hasCapB := adapterB.remoteCaps[principal.SessionID]
	adapterB.remoteMu.RUnlock()
	if !hasCapB {
		t.Fatal("expected remoteCaps populated on Node B before logout")
	}

	// 2. Client logs out on Node A!
	logoutReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Logout", nil)
	logoutReq.Header.Set("X-Emby-Token", tok)
	logoutRec := httptest.NewRecorder()
	adapterA.Handler().ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusNoContent {
		t.Fatalf("POST /emby/Sessions/Logout on Node A status=%d, want 204", logoutRec.Code)
	}

	// 3. Node B MUST have removed remoteCaps[SessionID] AND closed the local WebSocket!
	adapterB.remoteMu.RLock()
	_, stillHasCapB := adapterB.remoteCaps[principal.SessionID]
	adapterB.remoteMu.RUnlock()
	if stillHasCapB {
		t.Fatal("Node B retained remoteCaps after cross-node logout on Node A")
	}

	// Read from WS on Node B: must receive Close frame (0x8) or EOF quickly.
	_ = wsConnB.SetReadDeadline(time.Now().Add(2 * time.Second))
	var hdr [2]byte
	if _, err := io.ReadFull(wsBRB, hdr[:]); err == nil {
		if op := hdr[0] & 0x0F; op != wsOpClose {
			t.Fatalf("expected WebSocket Close frame (0x8) on Node B after logout on Node A, got op=0x%x", op)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		adapterB.wsMu.RLock()
		active := len(adapterB.wsConns[principal.SessionID])
		adapterB.wsMu.RUnlock()
		if active == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	adapterB.wsMu.RLock()
	activeAfter := len(adapterB.wsConns[principal.SessionID])
	adapterB.wsMu.RUnlock()
	if activeAfter != 0 {
		t.Fatalf("Node B still tracks %d WebSocket(s) for logged-out session", activeAfter)
	}

	// 4. Also verify admin/native session revocation (only bus.TopicRevocation, no Emby logout call)
	//    cleans up remoteCaps and closes WebSocket on Node B!
	tok2, principal2, err := idSvcA.Authenticate(ctx, "alice", "alice-password", "EmbyPhone", "phone-1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate 2: %v", err)
	}
	adapterB.putRemoteCaps(sessionCapabilities{SessionID: principal2.SessionID, UserID: principal2.User.ID, SupportsMediaControl: true})
	wsConnB2, wsBRB2 := dialTestWS(t, addrB, "/socket", map[string]string{"X-Emby-Token": tok2})
	defer func() { _ = wsConnB2.Close() }()

	if err := idSvcA.RevokeSession(ctx, principal2.SessionID); err != nil {
		t.Fatalf("idSvcA.RevokeSession: %v", err)
	}
	adapterB.remoteMu.RLock()
	_, stillHasCap2 := adapterB.remoteCaps[principal2.SessionID]
	adapterB.remoteMu.RUnlock()
	if stillHasCap2 {
		t.Fatal("Node B retained remoteCaps after cross-node RevokeSession on bus.TopicRevocation")
	}
	_ = wsConnB2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(wsBRB2, hdr[:]); err == nil {
		if op := hdr[0] & 0x0F; op != wsOpClose {
			t.Fatalf("expected WS Close frame after TopicRevocation, got op=0x%x", op)
		}
	}
}
