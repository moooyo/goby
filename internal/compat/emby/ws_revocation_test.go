package emby

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/platform/bus"
)

func TestEmbyWebSocketPolicyRevocationAndPreferencesRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	evBus := bus.NewMemoryBus("emby-ws-revocation")
	defer evBus.Close()

	repo := identity.NewMemoryRepository()
	idSvc := identity.NewService(repo, evBus, identity.WithBcryptCost(bcrypt.MinCost))
	defer idSvc.Close()

	alice, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice-ws",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1, 2},
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "bob-ws",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	adapter := NewAdapter(Config{
		ServerName: "Goby-Test",
		Identity:   idSvc,
		Bus:        evBus,
	})
	if err := adapter.Start(ctx); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}
	defer adapter.Close()

	srv := httptest.NewServer(adapter.Handler())
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/emby/embywebsocket"

	aliceTok1, aliceP1, err := idSvc.Authenticate(ctx, "alice-ws", "secret123", "EmbyWeb", "dev-a1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("auth alice 1: %v", err)
	}
	aliceTok2, aliceP2, err := idSvc.Authenticate(ctx, "alice-ws", "secret123", "EmbyTV", "dev-a2", "emby", time.Hour)
	if err != nil {
		t.Fatalf("auth alice 2: %v", err)
	}
	bobTok, bobP, err := idSvc.Authenticate(ctx, "bob-ws", "secret123", "EmbyPhone", "dev-b1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("auth bob: %v", err)
	}

	adapter.putRemoteCaps(sessionCapabilities{
		SessionID:            aliceP1.SessionID,
		UserID:               alice.ID,
		SupportsMediaControl: true,
	})
	adapter.putRemoteCaps(sessionCapabilities{
		SessionID:            bobP.SessionID,
		UserID:               bob.ID,
		SupportsMediaControl: true,
	})

	dialEmbyWS := func(tok string) (*websocket.Conn, chan error) {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"X-Emby-Token": []string{tok}},
		})
		if err != nil {
			t.Fatalf("dial emby ws: %v", err)
		}
		closedCh := make(chan error, 1)
		go func() {
			for {
				if _, _, err := conn.Read(ctx); err != nil {
					closedCh <- err
					return
				}
			}
		}()
		t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
		return conn, closedCh
	}

	aliceConn1, aliceClosed1 := dialEmbyWS(aliceTok1)
	aliceConn2, aliceClosed2 := dialEmbyWS(aliceTok2)
	bobConn, bobClosed := dialEmbyWS(bobTok)

	// Wait until all three sessions are registered in adapter.wsHub.
	waitRegistered := func(sessionID int64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if len(adapter.wsHub.Session(sessionID)) > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for session %d to register in wsHub", sessionID)
	}
	waitRegistered(aliceP1.SessionID)
	waitRegistered(aliceP2.SessionID)
	waitRegistered(bobP.SessionID)

	// 1. UpdateOwnPreferences emits RefreshTokenOnly=true -> MUST NOT close Emby WS or clear remoteCaps.
	if _, err := idSvc.UpdateOwnPreferences(ctx, alice.ID, map[string]any{
		"preferred_sub_lang": "eng",
	}); err != nil {
		t.Fatalf("UpdateOwnPreferences: %v", err)
	}
	select {
	case err := <-aliceClosed1:
		t.Fatalf("alice1 WS unexpectedly closed on UpdateOwnPreferences: %v", err)
	case err := <-aliceClosed2:
		t.Fatalf("alice2 WS unexpectedly closed on UpdateOwnPreferences: %v", err)
	case err := <-bobClosed:
		t.Fatalf("bob WS unexpectedly closed on UpdateOwnPreferences: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := aliceConn1.Write(ctx, websocket.MessageText, []byte(`{"MessageType":"KeepAlive"}`)); err != nil {
		t.Fatalf("alice1 KeepAlive after prefs update failed: %v", err)
	}
	if err := aliceConn2.Write(ctx, websocket.MessageText, []byte(`{"MessageType":"KeepAlive"}`)); err != nil {
		t.Fatalf("alice2 KeepAlive after prefs update failed: %v", err)
	}
	adapter.remoteMu.RLock()
	_, aliceHasCap := adapter.remoteCaps[aliceP1.SessionID]
	adapter.remoteMu.RUnlock()
	if !aliceHasCap {
		t.Fatal("alice remoteCaps unexpectedly removed on UpdateOwnPreferences")
	}

	// 2. SetLibraryGrants broadcasts RevocationPolicy -> closes BOTH of Alice's Emby WS sessions
	//    and cleans up Alice's remoteCaps, while leaving Bob untouched.
	if _, err := idSvc.SetLibraryGrants(ctx, alice.ID, []int64{1}); err != nil {
		t.Fatalf("SetLibraryGrants: %v", err)
	}
	for name, ch := range map[string]chan error{"alice1": aliceClosed1, "alice2": aliceClosed2} {
		select {
		case err := <-ch:
			if got := websocket.CloseStatus(err); got != websocket.StatusNormalClosure {
				t.Fatalf("%s close status = %v (err=%v), want StatusNormalClosure", name, got, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s WS close on RevocationPolicy", name)
		}
	}
	adapter.remoteMu.RLock()
	_, aliceStillHasCap := adapter.remoteCaps[aliceP1.SessionID]
	_, bobStillHasCap := adapter.remoteCaps[bobP.SessionID]
	adapter.remoteMu.RUnlock()
	if aliceStillHasCap {
		t.Fatal("alice remoteCaps not cleaned up on RevocationPolicy")
	}
	if !bobStillHasCap {
		t.Fatal("bob remoteCaps unexpectedly cleaned up when Alice's policy changed")
	}

	// Bob remains connected.
	select {
	case err := <-bobClosed:
		t.Fatalf("bob WS unexpectedly closed when Alice's policy changed: %v", err)
	case <-time.After(120 * time.Millisecond):
	}
	if err := bobConn.Write(ctx, websocket.MessageText, []byte(`{"MessageType":"KeepAlive"}`)); err != nil {
		t.Fatalf("bob KeepAlive failed: %v", err)
	}

	// 3. UpdateUserPolicy on Bob broadcasts RevocationPolicy -> closes Bob's Emby WS immediately.
	allowDL := true
	if _, err := idSvc.UpdateUserPolicy(ctx, bob.ID, identity.PolicyUpdate{AllowDownload: &allowDL}); err != nil {
		t.Fatalf("UpdateUserPolicy bob: %v", err)
	}
	select {
	case err := <-bobClosed:
		if got := websocket.CloseStatus(err); got != websocket.StatusNormalClosure {
			t.Fatalf("bob close status = %v (err=%v), want StatusNormalClosure", got, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for bob WS close on RevocationPolicy")
	}
}
