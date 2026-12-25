package apiv1_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
)

type sseReader struct {
	events chan apiv1.RealtimeEvent
	done   chan struct{}
	cancel context.CancelFunc
}

func dialSSE(t *testing.T, url, bearer string) *sseReader {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		t.Fatalf("new SSE request: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("dial SSE: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
	}
	r := &sseReader{
		events: make(chan apiv1.RealtimeEvent, 32),
		done:   make(chan struct{}),
		cancel: cancel,
	}
	go func() {
		defer close(r.done)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ev apiv1.RealtimeEvent
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err == nil {
				r.events <- ev
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-r.done
	})
	return r
}

func (r *sseReader) next(t *testing.T, timeout time.Duration) apiv1.RealtimeEvent {
	t.Helper()
	select {
	case ev := <-r.events:
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for SSE event after %v", timeout)
		return apiv1.RealtimeEvent{}
	}
}

func (r *sseReader) expectNone(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case ev := <-r.events:
		t.Fatalf("unexpected SSE event: %+v", ev)
	case <-time.After(wait):
	}
}

func (r *sseReader) expectClosed(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(timeout):
		t.Fatalf("expected SSE stream to close within %v", timeout)
	}
}

func TestEventsSSEAuth(t *testing.T) {
	env := setupTestEnv(t)
	srv := httptest.NewServer(env.mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/api/v1/events")
	if err != nil {
		t.Fatalf("unauthenticated GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", resp.StatusCode)
	}

	resp, err = http.Get(srv.URL + "/api/v1/events?access_token=bogus")
	if err != nil {
		t.Fatalf("bogus token GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bogus token status = %d, want 401", resp.StatusCode)
	}

	tok, _, err := env.idSvc.Authenticate(context.Background(), "alice", "secret123", "web", "d1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}
	r := dialSSE(t, srv.URL+"/api/v1/events?access_token="+tok, "")
	ev := r.next(t, 2*time.Second)
	if ev.Type != apiv1.EventTypeConnected {
		t.Fatalf("first SSE event = %q, want connected", ev.Type)
	}
}

func TestEventsSSERBACPlaystateAndRevocation(t *testing.T) {
	env := setupTestEnv(t)
	srv := httptest.NewServer(env.mux)
	t.Cleanup(srv.Close)
	ctx := context.Background()

	aliceTok1, aliceP1, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web", "d1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice1: %v", err)
	}
	aliceTok2, _, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web", "d2", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice2: %v", err)
	}
	_, err = env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "bob",
		Password:         "bobpass",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{2},
	})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	bobTok, _, err := env.idSvc.Authenticate(ctx, "bob", "bobpass", "web", "b1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth bob: %v", err)
	}

	aliceR1 := dialSSE(t, srv.URL+"/api/v1/events", aliceTok1)
	aliceR2 := dialSSE(t, srv.URL+"/api/v1/events?access_token="+aliceTok2, "")
	bobR := dialSSE(t, srv.URL+"/api/v1/events?access_token="+bobTok, "")

	_ = aliceR1.next(t, 2*time.Second)
	_ = aliceR2.next(t, 2*time.Second)
	_ = bobR.next(t, 2*time.Second)

	// 1. Catalog projection for library 1 reaches alice (allowed) and NOT bob (restricted to lib 2).
	env.handler.NotifyCatalogProjected(catalog.CatalogProjectionBatch{
		Reason: "scan",
		Libraries: []catalog.LibraryProjectionDelta{
			{LibraryID: 1, UpsertedItemIDs: []int64{101}},
		},
	})
	ev1 := aliceR1.next(t, 2*time.Second)
	ev2 := aliceR2.next(t, 2*time.Second)
	if ev1.Type != apiv1.EventTypeCatalogChanged || ev1.LibraryID != 1 || ev2.Type != apiv1.EventTypeCatalogChanged {
		t.Fatalf("unexpected catalog events: %+v / %+v", ev1, ev2)
	}
	bobR.expectNone(t, 120*time.Millisecond)

	// 2. Playstate change for alice reaches both alice tabs and NOT bob.
	_, err = env.psSvc.SetWatched(ctx, aliceP1.User.ID, 101, true, env.now)
	if err != nil {
		t.Fatalf("SetWatched: %v", err)
	}
	psEv := aliceR1.next(t, 2*time.Second)
	if psEv.Type != apiv1.EventTypePlaystateChanged || psEv.ItemID != 101 || psEv.Watched == nil || !*psEv.Watched {
		t.Fatalf("unexpected playstate event: %+v", psEv)
	}
	_ = aliceR2.next(t, 2*time.Second)
	bobR.expectNone(t, 120*time.Millisecond)

	// 3. Revoking alice session 1 closes aliceR1 with session_revoked while keeping aliceR2 open.
	if err := env.idSvc.RevokeSession(ctx, aliceP1.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	revEv := aliceR1.next(t, 2*time.Second)
	if revEv.Type != apiv1.EventTypeSessionRevoked || revEv.SessionID != aliceP1.SessionID {
		t.Fatalf("unexpected revocation event: %+v", revEv)
	}
	aliceR1.expectClosed(t, 2*time.Second)
	aliceR2.expectNone(t, 120*time.Millisecond)
	_ = playstate.ItemState{}
}

func TestEventsSSEPerUserConnectionLimit(t *testing.T) {
	ctx := context.Background()
	nowFn := func() time.Time { return time.Now().UTC() }

	repo := newMemAuthRepo()
	idSvc := identity.NewService(repo, identity.WithClock(nowFn))
	defer idSvc.Close()

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "secret123",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	aliceTok, _, err := idSvc.Authenticate(ctx, "alice", "secret123", "web", "d1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	h := apiv1.NewHandler(apiv1.Config{
		Identity: idSvc,
		Now:      nowFn,
	})
	t.Cleanup(func() { _ = h.Close() })
	srv := httptest.NewServer(h.Routes())
	t.Cleanup(srv.Close)

	// Open 16 concurrent SSE connections for Alice (the per-user cap).
	conns := make([]*sseReader, 0, 16)
	for i := 0; i < 16; i++ {
		r := dialSSE(t, srv.URL+"/api/v1/events", aliceTok)
		ev := r.next(t, 2*time.Second)
		if ev.Type != apiv1.EventTypeConnected {
			t.Fatalf("conn %d first event = %q, want connected", i, ev.Type)
		}
		conns = append(conns, r)
	}

	// 17th concurrent SSE connection for Alice must be rejected with 429.
	req17, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/events", nil)
	req17.Header.Set("Authorization", "Bearer "+aliceTok)
	resp17, err := http.DefaultClient.Do(req17)
	if err != nil {
		t.Fatalf("17th SSE dial: %v", err)
	}
	_ = resp17.Body.Close()
	if resp17.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("17th SSE status = %d, want 429", resp17.StatusCode)
	}

	// Closing one connection frees a slot so a new connection succeeds.
	conns[0].cancel()
	conns[0].expectClosed(t, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for {
		reqRetry, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/events", nil)
		reqRetry.Header.Set("Authorization", "Bearer "+aliceTok)
		ctxRetry, cancelRetry := context.WithCancel(context.Background())
		reqRetry = reqRetry.WithContext(ctxRetry)
		respRetry, err := http.DefaultClient.Do(reqRetry)
		if err == nil && respRetry.StatusCode == http.StatusOK {
			cancelRetry()
			_ = respRetry.Body.Close()
			break
		}
		cancelRetry()
		if respRetry != nil {
			_ = respRetry.Body.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected freed SSE slot to accept new connection")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEventsSSEAdminSignalsAndUserRevocationSecondaryIndexes(t *testing.T) {
	env := setupTestEnv(t)
	srv := httptest.NewServer(env.mux)
	t.Cleanup(srv.Close)
	ctx := context.Background()

	_, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin-sse",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	adminTok, _, err := env.idSvc.Authenticate(ctx, "admin-sse", "admin-password", "web", "a1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	aliceTok1, aliceP, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web", "d1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice1: %v", err)
	}
	aliceTok2, _, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web", "d2", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice2: %v", err)
	}

	adminR := dialSSE(t, srv.URL+"/api/v1/events", adminTok)
	aliceR1 := dialSSE(t, srv.URL+"/api/v1/events", aliceTok1)
	aliceR2 := dialSSE(t, srv.URL+"/api/v1/events", aliceTok2)
	_ = adminR.next(t, 2*time.Second)
	_ = aliceR1.next(t, 2*time.Second)
	_ = aliceR2.next(t, 2*time.Second)

	// Admin-only signals hit the admins secondary index and skip regular users.
	env.handler.NotifyLiveSessionsChanged()
	if ev := adminR.next(t, 2*time.Second); ev.Type != apiv1.EventTypeLiveSessionsChanged {
		t.Fatalf("admin event = %+v, want live_sessions_changed", ev)
	}
	env.handler.NotifyJobsChangedWithReason("failed")
	if ev := adminR.next(t, 2*time.Second); ev.Type != apiv1.EventTypeJobsChanged || ev.Reason != "failed" {
		t.Fatalf("admin jobs event = %+v, want jobs_changed(failed)", ev)
	}
	aliceR1.expectNone(t, 80*time.Millisecond)
	aliceR2.expectNone(t, 80*time.Millisecond)

	// Disabling Alice revokes ALL of Alice's SSE connections via byUser index while keeping admin open.
	if err := env.idSvc.DisableUser(ctx, aliceP.User.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	for i, r := range []*sseReader{aliceR1, aliceR2} {
		ev := r.next(t, 2*time.Second)
		if ev.Type != apiv1.EventTypeSessionRevoked || ev.Reason != "user_disabled" {
			t.Fatalf("aliceR%d event = %+v, want session_revoked(user_disabled)", i+1, ev)
		}
		r.expectClosed(t, 2*time.Second)
	}
	adminR.expectNone(t, 80*time.Millisecond)
}

func TestV13SSERevocationAfterPasswordChangeAndWriteDeadline(t *testing.T) {
	ctx := context.Background()
	nowFn := func() time.Time { return time.Now().UTC() }

	repo := newMemAuthRepo()
	idSvc := identity.NewService(repo, identity.WithBcryptCost(4), identity.WithClock(nowFn))
	defer idSvc.Close()

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "secret123",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	h := apiv1.NewHandler(apiv1.Config{
		Identity: idSvc,
		Now:      nowFn,
	})
	t.Cleanup(func() { _ = h.Close() })
	idSvc.OnRevocation(h.NotifyRevocation)

	routes := h.Routes()
	srv := httptest.NewServer(routes)
	t.Cleanup(srv.Close)

	aliceTok1, _, err := idSvc.Authenticate(ctx, "alice", "secret123", "web", "d1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice1: %v", err)
	}
	aliceR1 := dialSSE(t, srv.URL+"/api/v1/events", aliceTok1)
	if ev := aliceR1.next(t, 2*time.Second); ev.Type != apiv1.EventTypeConnected {
		t.Fatalf("expected connected, got %+v", ev)
	}

	// OPT-5 + OPT-1: POST /api/v1/auth/me/password atomically issues replacement session and revokes old SSE connection.
	pwRec := doJSON(t, routes, http.MethodPost, "/api/v1/auth/me/password", aliceTok1, map[string]string{
		"current_password": "secret123",
		"new_password":     "new-secret-789",
	})
	if pwRec.Code != http.StatusOK {
		t.Fatalf("change password status=%d body=%s", pwRec.Code, pwRec.Body.String())
	}
	revEv := aliceR1.next(t, 2*time.Second)
	if revEv.Type != apiv1.EventTypeSessionRevoked {
		t.Fatalf("expected session_revoked on password change, got %+v", revEv)
	}
	aliceR1.expectClosed(t, 2*time.Second)

	// New replacement token opens SSE cleanly and has bumped AuthGen=2.
	var loginResp apiv1.LoginResponse
	if err := json.Unmarshal(pwRec.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("unmarshal loginResp: %v", err)
	}
	if loginResp.User.AuthGen != 2 {
		t.Fatalf("replacement user AuthGen = %d, want 2", loginResp.User.AuthGen)
	}
	aliceR2 := dialSSE(t, srv.URL+"/api/v1/events", loginResp.AccessToken)
	if ev := aliceR2.next(t, 2*time.Second); ev.Type != apiv1.EventTypeConnected || ev.SessionID != loginResp.SessionID {
		t.Fatalf("replacement SSE connected = %+v, want SessionID=%d", ev, loginResp.SessionID)
	}
	aliceR2.cancel()
	aliceR2.expectClosed(t, 2*time.Second)
}
