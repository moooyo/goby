package apiv1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/bus"
)

type wsEventReader struct {
	events   chan apiv1.RealtimeEvent
	closed   chan error
	cancelFn context.CancelFunc
}

func startEventReader(t *testing.T, conn *websocket.Conn) *wsEventReader {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &wsEventReader{
		events:   make(chan apiv1.RealtimeEvent, 32),
		closed:   make(chan error, 1),
		cancelFn: cancel,
	}
	go func() {
		for {
			msgType, raw, err := conn.Read(ctx)
			if err != nil {
				r.closed <- err
				return
			}
			if msgType != websocket.MessageText {
				continue
			}
			var ev apiv1.RealtimeEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				r.closed <- err
				return
			}
			r.events <- ev
		}
	}()
	t.Cleanup(cancel)
	return r
}

func (r *wsEventReader) next(t *testing.T, timeout time.Duration) apiv1.RealtimeEvent {
	t.Helper()
	select {
	case ev := <-r.events:
		return ev
	default:
	}
	select {
	case ev := <-r.events:
		return ev
	case err := <-r.closed:
		select {
		case ev := <-r.events:
			r.closed <- err
			return ev
		default:
		}
		t.Fatalf("ws closed unexpectedly while waiting for event: %v", err)
		return apiv1.RealtimeEvent{}
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for event", timeout)
		return apiv1.RealtimeEvent{}
	}
}

func (r *wsEventReader) expectNone(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case ev := <-r.events:
		t.Fatalf("expected no event within %v, got: %+v", wait, ev)
	case err := <-r.closed:
		t.Fatalf("ws closed unexpectedly while asserting silence: %v", err)
	case <-time.After(wait):
	}
}

func (r *wsEventReader) expectCloseStatus(t *testing.T, want websocket.StatusCode, timeout time.Duration) {
	t.Helper()
	select {
	case err := <-r.closed:
		if got := websocket.CloseStatus(err); got != want {
			t.Fatalf("ws close status = %v (err=%v), want %v", got, err, want)
		}
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for close status %v", timeout, want)
	}
}

func TestEventsWebSocketAuthAndOrigin(t *testing.T) {
	env := setupTestEnv(t)
	srv := httptest.NewServer(env.mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/events"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Missing token -> 401 before upgrade.
	_, resp, err := websocket.Dial(ctx, wsURL, nil)
	if err == nil {
		t.Fatalf("expected dial without token to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without token = %v, want 401", resp)
	}

	// 2. Invalid token -> 401 before upgrade.
	_, resp, err = websocket.Dial(ctx, wsURL+"?access_token=bogus", nil)
	if err == nil {
		t.Fatalf("expected dial with bogus token to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status with bogus token = %v, want 401", resp)
	}

	aliceToken, alicePrincipal, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web", "dev-1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("authenticate alice: %v", err)
	}

	// 3. Cross-origin browser header -> 403 before upgrade.
	_, resp, err = websocket.Dial(ctx, wsURL+"?access_token="+aliceToken, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example"}},
	})
	if err == nil {
		t.Fatalf("expected cross-origin dial to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status = %v, want 403", resp)
	}

	// 4. Same-origin with query ?access_token= -> 101 + connected handshake + ping/pong.
	conn, _, err := websocket.Dial(ctx, wsURL+"?access_token="+aliceToken, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{srv.URL}},
	})
	if err != nil {
		t.Fatalf("same-origin dial failed: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	reader := startEventReader(t, conn)

	hello := reader.next(t, 2*time.Second)
	if hello.Type != apiv1.EventTypeConnected || hello.SessionID != alicePrincipal.SessionID {
		t.Fatalf("unexpected hello event: %+v", hello)
	}

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	pong := reader.next(t, 2*time.Second)
	if pong.Type != apiv1.EventTypePong {
		t.Fatalf("pong event = %+v, want type=pong", pong)
	}

	// 5. Trusted proxy X-Forwarded-Proto enforcement:
	//    - Untrusted peer cannot spoof X-Forwarded-Proto: https to satisfy https Origin on plain HTTP.
	//    - Trusted proxy honoring X-Forwarded-Proto: https rejects http Origin and accepts https Origin.
	env.handler.SetTrustedProxies([]string{"127.0.0.1/32"})
	reqUntrusted := httptest.NewRequest(http.MethodGet, "/api/v1/events?access_token="+aliceToken, nil)
	reqUntrusted.RemoteAddr = "203.0.113.44:9999"
	reqUntrusted.Host = "media.example.com"
	reqUntrusted.Header.Set("X-Forwarded-Proto", "https")
	reqUntrusted.Header.Set("Origin", "https://media.example.com")
	recUntrusted := httptest.NewRecorder()
	env.mux.ServeHTTP(recUntrusted, reqUntrusted)
	if recUntrusted.Code != http.StatusForbidden {
		t.Fatalf("untrusted X-Forwarded-Proto status = %d, want 403", recUntrusted.Code)
	}

	reqTrustedCrossScheme := httptest.NewRequest(http.MethodGet, "/api/v1/events?access_token="+aliceToken, nil)
	reqTrustedCrossScheme.RemoteAddr = "127.0.0.1:54321"
	reqTrustedCrossScheme.Host = "media.example.com"
	reqTrustedCrossScheme.Header.Set("X-Forwarded-Proto", "https")
	reqTrustedCrossScheme.Header.Set("Origin", "http://media.example.com")
	recTrustedCrossScheme := httptest.NewRecorder()
	env.mux.ServeHTTP(recTrustedCrossScheme, reqTrustedCrossScheme)
	if recTrustedCrossScheme.Code != http.StatusForbidden {
		t.Fatalf("trusted proxy cross-scheme status = %d, want 403", recTrustedCrossScheme.Code)
	}

	// Trusted proxy dial over loopback with X-Forwarded-Proto: https + matching https Origin succeeds.
	httpsOrigin := "https" + strings.TrimPrefix(srv.URL, "http")
	connProxy, _, err := websocket.Dial(ctx, wsURL+"?access_token="+aliceToken, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Origin":            []string{httpsOrigin},
			"X-Forwarded-Proto": []string{"https"},
		},
	})
	if err != nil {
		t.Fatalf("trusted proxy https origin dial failed: %v", err)
	}
	_ = connProxy.Close(websocket.StatusNormalClosure, "")
}

func TestEventsWebSocketRBACPlaystateAndRevocation(t *testing.T) {
	env := setupTestEnv(t)
	srv := httptest.NewServer(env.mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/events"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Alice has libraries [1, 2]; directonly (Bob) has library [1] only.
	aliceTok1, aliceP1, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web-1", "a1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice 1: %v", err)
	}
	aliceTok2, _, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web-2", "a2", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice 2: %v", err)
	}
	bobTok, _, err := env.idSvc.Authenticate(ctx, "directonly", "secret123", "web-bob", "b1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth directonly: %v", err)
	}

	aliceConn1, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + aliceTok1}},
	})
	if err != nil {
		t.Fatalf("dial alice 1: %v", err)
	}
	defer func() { _ = aliceConn1.Close(websocket.StatusNormalClosure, "") }()
	alice1 := startEventReader(t, aliceConn1)

	aliceConn2, _, err := websocket.Dial(ctx, wsURL+"?access_token="+aliceTok2, nil)
	if err != nil {
		t.Fatalf("dial alice 2: %v", err)
	}
	defer func() { _ = aliceConn2.Close(websocket.StatusNormalClosure, "") }()
	alice2 := startEventReader(t, aliceConn2)

	bobConn, _, err := websocket.Dial(ctx, wsURL+"?access_token="+bobTok, nil)
	if err != nil {
		t.Fatalf("dial bob: %v", err)
	}
	defer func() { _ = bobConn.Close(websocket.StatusNormalClosure, "") }()
	bob := startEventReader(t, bobConn)

	// Drain connected handshakes.
	if ev := alice1.next(t, 2*time.Second); ev.Type != apiv1.EventTypeConnected {
		t.Fatalf("alice1 hello = %+v", ev)
	}
	if ev := alice2.next(t, 2*time.Second); ev.Type != apiv1.EventTypeConnected {
		t.Fatalf("alice2 hello = %+v", ev)
	}
	if ev := bob.next(t, 2*time.Second); ev.Type != apiv1.EventTypeConnected {
		t.Fatalf("bob hello = %+v", ev)
	}

	// 1. Playstate change for Alice -> BOTH of Alice's sessions receive it; Bob MUST NOT.
	if err := env.bus.Publish(ctx, bus.TopicPlaystate, playstate.ItemState{
		UserID:         aliceP1.User.ID,
		ItemID:         101,
		PositionMS:     123_456,
		Watched:        true,
		Favorite:       true,
		PlayCount:      3,
		LastPlayedUnix: 1700000123000,
	}); err != nil {
		t.Fatalf("publish TopicPlaystate: %v", err)
	}

	for name, r := range map[string]*wsEventReader{"alice1": alice1, "alice2": alice2} {
		ev := r.next(t, 2*time.Second)
		if ev.Type != apiv1.EventTypePlaystateChanged || ev.ItemID != 101 ||
			ev.PositionMS == nil || *ev.PositionMS != 123_456 ||
			ev.Watched == nil || !*ev.Watched ||
			ev.Favorite == nil || !*ev.Favorite ||
			ev.PlayCount == nil || *ev.PlayCount != 3 {
			t.Fatalf("%s unexpected playstate event: %+v", name, ev)
		}
	}
	bob.expectNone(t, 150*time.Millisecond)

	// 2. Post-projection catalog batch for Library 1 -> both Alice and Bob receive deduplicated item_ids.
	env.handler.NotifyCatalogProjected(catalog.CatalogProjectionBatch{
		Libraries: []catalog.LibraryProjectionDelta{
			{
				LibraryID:       1,
				UpsertedItemIDs: []int64{101, 102},
			},
		},
	})
	for name, r := range map[string]*wsEventReader{"alice1": alice1, "alice2": alice2, "bob": bob} {
		ev := r.next(t, 2*time.Second)
		if ev.Type != apiv1.EventTypeCatalogChanged || ev.LibraryID != 1 || ev.Upserted != 2 || !slices.Equal(ev.ItemIDs, []int64{101, 102}) {
			t.Fatalf("%s unexpected lib1 catalog event: %+v", name, ev)
		}
	}

	// 3. Post-projection catalog batch for Library 2 -> Alice receives it; Bob MUST NOT (RBAC).
	env.handler.NotifyCatalogProjected(catalog.CatalogProjectionBatch{
		Reason: "metadata_refresh",
		Libraries: []catalog.LibraryProjectionDelta{
			{
				LibraryID:       2,
				UpsertedItemIDs: []int64{202},
			},
		},
	})
	evA := alice1.next(t, 2*time.Second)
	if evA.Type != apiv1.EventTypeCatalogChanged || evA.LibraryID != 2 || evA.ItemID != 202 || evA.Reason != "metadata_refresh" {
		t.Fatalf("alice1 unexpected lib2 event: %+v", evA)
	}
	_ = alice2.next(t, 2*time.Second)
	bob.expectNone(t, 150*time.Millisecond)

	// 4. Internal asset_only=true batch with zero item_ids AND InitialCatchUp batches must NOT spam WebSocket clients.
	env.handler.NotifyCatalogProjected(catalog.CatalogProjectionBatch{
		Reason: "build_media_index",
		Libraries: []catalog.LibraryProjectionDelta{
			{
				LibraryID: 1,
				AssetIDs:  []int64{501},
				AssetOnly: true,
			},
		},
	})
	env.handler.NotifyCatalogProjected(catalog.CatalogProjectionBatch{
		InitialCatchUp: true,
		Libraries: []catalog.LibraryProjectionDelta{
			{
				LibraryID:       1,
				UpsertedItemIDs: []int64{999},
			},
		},
	})
	alice1.expectNone(t, 120*time.Millisecond)
	bob.expectNone(t, 120*time.Millisecond)

	// 5. Deleted library batch is preserved as library_deleted=true.
	env.handler.NotifyCatalogProjected(catalog.CatalogProjectionBatch{
		Libraries: []catalog.LibraryProjectionDelta{
			{
				LibraryID: 1,
				Deleted:   true,
			},
		},
	})
	evDel := bob.next(t, 2*time.Second)
	if evDel.Type != apiv1.EventTypeCatalogChanged || evDel.LibraryID != 1 || !evDel.LibraryDeleted {
		t.Fatalf("bob unexpected library_deleted event: %+v", evDel)
	}
	_ = alice1.next(t, 2*time.Second)
	_ = alice2.next(t, 2*time.Second)

	// 6. Revoking Alice's session 1 pushes session_revoked + closes ONLY session 1 with 1008;
	// Alice's session 2 stays alive!
	if err := env.idSvc.RevokeSession(ctx, aliceP1.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	evRev := alice1.next(t, 2*time.Second)
	if evRev.Type != apiv1.EventTypeSessionRevoked || evRev.SessionID != aliceP1.SessionID {
		t.Fatalf("alice1 unexpected revocation event: %+v", evRev)
	}
	alice1.expectCloseStatus(t, websocket.StatusPolicyViolation, 2*time.Second)

	// Verify aliceConn2 still responds to ping/pong after session 1 was revoked.
	if err := aliceConn2.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatalf("alice2 write ping: %v", err)
	}
	if ev := alice2.next(t, 2*time.Second); ev.Type != apiv1.EventTypePong {
		t.Fatalf("alice2 expected pong, got %+v", ev)
	}

	// 7. Disabling Alice revokes remaining session 2 immediately.
	if err := env.idSvc.DisableUser(ctx, aliceP1.User.ID); err != nil {
		t.Fatalf("disable alice: %v", err)
	}
	evDis := alice2.next(t, 2*time.Second)
	if evDis.Type != apiv1.EventTypeSessionRevoked || evDis.Reason != "user_disabled" {
		t.Fatalf("alice2 unexpected user_disabled event: %+v", evDis)
	}
	alice2.expectCloseStatus(t, websocket.StatusPolicyViolation, 2*time.Second)

	// 8. Handler.Close() gracefully shuts down Bob's remaining connection with StatusGoingAway.
	if err := env.handler.Close(); err != nil {
		t.Fatalf("handler.Close: %v", err)
	}
	bob.expectCloseStatus(t, websocket.StatusGoingAway, 2*time.Second)
}

func TestEventsWebSocketPolicyRevocationAndPreferencesRefresh(t *testing.T) {
	env := setupTestEnv(t)
	srv := httptest.NewServer(env.mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/events"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	aliceTok1, aliceP1, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web-1", "a1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice 1: %v", err)
	}
	aliceTok2, _, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web-2", "a2", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice 2: %v", err)
	}
	bobTok, bobP, err := env.idSvc.Authenticate(ctx, "directonly", "secret123", "web-bob", "b1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth directonly: %v", err)
	}

	aliceConn1, _, err := websocket.Dial(ctx, wsURL+"?access_token="+aliceTok1, nil)
	if err != nil {
		t.Fatalf("dial alice 1: %v", err)
	}
	defer func() { _ = aliceConn1.Close(websocket.StatusNormalClosure, "") }()
	alice1 := startEventReader(t, aliceConn1)

	aliceConn2, _, err := websocket.Dial(ctx, wsURL+"?access_token="+aliceTok2, nil)
	if err != nil {
		t.Fatalf("dial alice 2: %v", err)
	}
	defer func() { _ = aliceConn2.Close(websocket.StatusNormalClosure, "") }()
	alice2 := startEventReader(t, aliceConn2)

	bobConn, _, err := websocket.Dial(ctx, wsURL+"?access_token="+bobTok, nil)
	if err != nil {
		t.Fatalf("dial bob: %v", err)
	}
	defer func() { _ = bobConn.Close(websocket.StatusNormalClosure, "") }()
	bob := startEventReader(t, bobConn)

	for name, r := range map[string]*wsEventReader{"alice1": alice1, "alice2": alice2, "bob": bob} {
		if ev := r.next(t, 2*time.Second); ev.Type != apiv1.EventTypeConnected {
			t.Fatalf("%s hello = %+v", name, ev)
		}
	}

	// 1. UpdateOwnPreferences broadcasts RefreshTokenOnly=true -> MUST NOT close open WebSockets.
	if _, err := env.idSvc.UpdateOwnPreferences(ctx, aliceP1.User.ID, map[string]any{
		"preferred_audio_lang": "jpn",
		"auto_skip_intro":      true,
	}); err != nil {
		t.Fatalf("UpdateOwnPreferences: %v", err)
	}
	alice1.expectNone(t, 120*time.Millisecond)
	alice2.expectNone(t, 120*time.Millisecond)
	bob.expectNone(t, 120*time.Millisecond)

	// Confirm Alice's connections remain live and responsive via ping/pong.
	for name, pair := range map[string]struct {
		c *websocket.Conn
		r *wsEventReader
	}{
		"alice1": {aliceConn1, alice1},
		"alice2": {aliceConn2, alice2},
	} {
		if err := pair.c.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
			t.Fatalf("%s write ping after prefs update: %v", name, err)
		}
		if ev := pair.r.next(t, 2*time.Second); ev.Type != apiv1.EventTypePong {
			t.Fatalf("%s expected pong after prefs update, got %+v", name, ev)
		}
	}

	// 2. SetLibraryGrants broadcasts RevocationPolicy -> closes ALL of Alice's open WebSockets
	//    with reason="policy_updated" and StatusPolicyViolation, leaving Bob untouched.
	if _, err := env.idSvc.SetLibraryGrants(ctx, aliceP1.User.ID, []int64{1}); err != nil {
		t.Fatalf("SetLibraryGrants: %v", err)
	}
	for name, r := range map[string]*wsEventReader{"alice1": alice1, "alice2": alice2} {
		ev := r.next(t, 2*time.Second)
		if ev.Type != apiv1.EventTypeSessionRevoked || ev.Reason != "policy_updated" {
			t.Fatalf("%s unexpected policy revocation event: %+v", name, ev)
		}
		r.expectCloseStatus(t, websocket.StatusPolicyViolation, 2*time.Second)
	}

	// Bob remains connected and responsive.
	if err := bobConn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatalf("bob write ping: %v", err)
	}
	if ev := bob.next(t, 2*time.Second); ev.Type != apiv1.EventTypePong {
		t.Fatalf("bob expected pong, got %+v", ev)
	}

	// 3. UpdateUserPolicy (e.g., role/download change) broadcasts RevocationPolicy -> closes Bob's WS.
	allowDL := true
	if _, err := env.idSvc.UpdateUserPolicy(ctx, bobP.User.ID, identity.PolicyUpdate{AllowDownload: &allowDL}); err != nil {
		t.Fatalf("UpdateUserPolicy bob: %v", err)
	}
	evBob := bob.next(t, 2*time.Second)
	if evBob.Type != apiv1.EventTypeSessionRevoked || evBob.Reason != "policy_updated" {
		t.Fatalf("bob unexpected policy revocation event: %+v", evBob)
	}
	bob.expectCloseStatus(t, websocket.StatusPolicyViolation, 2*time.Second)
}
