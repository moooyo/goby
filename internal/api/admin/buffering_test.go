package adminapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/bus"
)

type bufferingTestEnv struct {
	routes     http.Handler
	adminToken string
	userToken  string
	auditBuf   *bytes.Buffer
	policy     *playstate.BufferingPolicy
	peerPolicy *playstate.BufferingPolicy
}

func setupBufferingEnv(t *testing.T, withPolicy bool) *bufferingTestEnv {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	evBus := bus.NewMemoryBus("admin-buffering-node")
	t.Cleanup(func() { _ = evBus.Close() })

	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus,
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "viewer",
		Password: "viewer-password",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("create viewer: %v", err)
	}

	adminTok, _, err := idSvc.Authenticate(ctx, "admin", "admin-password", "AdminUI", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	userTok, _, err := idSvc.Authenticate(ctx, "viewer", "viewer-password", "Player", "dev-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth viewer: %v", err)
	}

	var (
		policy     *playstate.BufferingPolicy
		peerPolicy *playstate.BufferingPolicy
	)
	if withPolicy {
		policy, err = playstate.NewBufferingPolicy(ctx, nil, evBus)
		if err != nil {
			t.Fatalf("NewBufferingPolicy(primary): %v", err)
		}
		t.Cleanup(policy.Close)

		peerPolicy, err = playstate.NewBufferingPolicy(ctx, nil, evBus)
		if err != nil {
			t.Fatalf("NewBufferingPolicy(peer): %v", err)
		}
		t.Cleanup(peerPolicy.Close)
	}

	var auditBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&auditBuf, nil))

	h := adminapi.NewHandler(adminapi.Config{
		NodeID:          "admin-buffering-node",
		Logger:          logger,
		Identity:        idSvc,
		BufferingPolicy: policy,
		Now:             nowFn,
	})

	return &bufferingTestEnv{
		routes:     h.Routes(),
		adminToken: adminTok,
		userToken:  userTok,
		auditBuf:   &auditBuf,
		policy:     policy,
		peerPolicy: peerPolicy,
	}
}

func doBufferingReq(t *testing.T, routes http.Handler, method, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "/admin/v1/playback/buffering", reader)
	req.Header.Set("X-Request-Id", "req-buffering-test")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	return rec
}

func parseAuditEntries(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("unmarshal audit log line %q: %v", line, err)
		}
		if m["event"] == "admin_audit" {
			entries = append(entries, m)
		}
	}
	return entries
}

func TestPlaybackBufferingAuthRequired(t *testing.T) {
	env := setupBufferingEnv(t, true)

	cases := []struct {
		name   string
		method string
		token  string
		body   string
		want   int
	}{
		{name: "get_unauthenticated", method: http.MethodGet, token: "", want: http.StatusUnauthorized},
		{name: "put_unauthenticated", method: http.MethodPut, token: "", body: `{"enabled":false,"max_parallel_downloads":3}`, want: http.StatusUnauthorized},
		{name: "get_non_admin", method: http.MethodGet, token: env.userToken, want: http.StatusForbidden},
		{name: "put_non_admin", method: http.MethodPut, token: env.userToken, body: `{"enabled":false,"max_parallel_downloads":3}`, want: http.StatusForbidden},
		{name: "get_invalid_token", method: http.MethodGet, token: "bogus-token", want: http.StatusUnauthorized},
		{name: "put_invalid_token", method: http.MethodPut, token: "bogus-token", body: `{"enabled":false,"max_parallel_downloads":3}`, want: http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doBufferingReq(t, env.routes, tc.method, tc.token, tc.body)
			if rec.Code != tc.want {
				t.Fatalf("%s status = %d, want %d (body=%s)", tc.name, rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	if env.policy.Limit() != playstate.BufferingLimitParallel {
		t.Fatalf("unauthorized requests mutated policy Limit() = %d, want 4", env.policy.Limit())
	}
}

func TestPlaybackBufferingUnavailableWhenUnconfigured(t *testing.T) {
	env := setupBufferingEnv(t, false)

	getRec := doBufferingReq(t, env.routes, http.MethodGet, env.adminToken, "")
	if getRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET unconfigured status = %d, want 503", getRec.Code)
	}

	putRec := doBufferingReq(t, env.routes, http.MethodPut, env.adminToken, `{"enabled":false,"max_parallel_downloads":3}`)
	if putRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT unconfigured status = %d, want 503", putRec.Code)
	}

	entries := parseAuditEntries(t, env.auditBuf)
	if len(entries) != 1 || entries[0]["action"] != "playback.buffering_update" || entries[0]["status"] != float64(http.StatusServiceUnavailable) {
		t.Fatalf("expected audited 503 for PUT unconfigured, got %+v", entries)
	}
}

func TestPlaybackBufferingGetPutAuditAndClusterSync(t *testing.T) {
	env := setupBufferingEnv(t, true)

	// 1. Default GET allows up to four downloads.
	rec := doBufferingReq(t, env.routes, http.MethodGet, env.adminToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("initial GET status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if strings.TrimSpace(rec.Body.String()) != `{"enabled":true,"max_parallel_downloads":4}` {
		t.Fatalf("initial GET body = %s, want enabled with maximum 4", rec.Body.String())
	}

	// 2. Disabling with a maximum of three updates primary and peer policy and emits audit log.
	rec = doBufferingReq(t, env.routes, http.MethodPut, env.adminToken, `{"enabled":false,"max_parallel_downloads":3}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT false status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if strings.TrimSpace(rec.Body.String()) != `{"enabled":false,"max_parallel_downloads":3}` {
		t.Fatalf("PUT false body = %s, want disabled with maximum 3", rec.Body.String())
	}
	if env.policy.Limit() != playstate.BufferingLimitSerial || env.peerPolicy.Limit() != playstate.BufferingLimitSerial {
		t.Fatalf("after PUT false limits: primary=%d peer=%d, want 1/1", env.policy.Limit(), env.peerPolicy.Limit())
	}

	// 3. Subsequent GET retains the configured ceiling.
	rec = doBufferingReq(t, env.routes, http.MethodGet, env.adminToken, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"enabled":false,"max_parallel_downloads":3}` {
		t.Fatalf("GET after disable = (%d, %s), want disabled with maximum 3", rec.Code, rec.Body.String())
	}

	// 4. Re-enable at three downloads across cluster.
	rec = doBufferingReq(t, env.routes, http.MethodPut, env.adminToken, `{"enabled":true,"max_parallel_downloads":3}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"enabled":true,"max_parallel_downloads":3}` {
		t.Fatalf("PUT true = (%d, %s), want enabled with maximum 3", rec.Code, rec.Body.String())
	}
	if env.policy.Limit() != 3 || env.peerPolicy.Limit() != 3 {
		t.Fatalf("after PUT true limits: primary=%d peer=%d, want 3/3", env.policy.Limit(), env.peerPolicy.Limit())
	}

	// 5. Verify structured audit entries for both PUT mutations.
	entries := parseAuditEntries(t, env.auditBuf)
	if len(entries) != 2 {
		t.Fatalf("expected 2 audit entries for 2 PUT mutations, got %d (%+v)", len(entries), entries)
	}
	if entries[0]["action"] != "playback.buffering_update" ||
		entries[0]["actor_username"] != "admin" ||
		entries[0]["target"] != "playback:buffering:enabled=false:max=3" ||
		entries[0]["status"] != float64(http.StatusOK) ||
		entries[0]["request_id"] != "req-buffering-test" {
		t.Fatalf("unexpected first audit entry: %+v", entries[0])
	}
	if entries[1]["action"] != "playback.buffering_update" ||
		entries[1]["target"] != "playback:buffering:enabled=true:max=3" ||
		entries[1]["status"] != float64(http.StatusOK) {
		t.Fatalf("unexpected second audit entry: %+v", entries[1])
	}
}

func TestPlaybackBufferingPutValidationAndErrorAudit(t *testing.T) {
	env := setupBufferingEnv(t, true)

	invalidPayloads := []struct {
		name string
		body string
	}{
		{name: "empty_body", body: ""},
		{name: "missing_enabled", body: `{"max_parallel_downloads":2}`},
		{name: "missing_max", body: `{"enabled":true}`},
		{name: "null_max", body: `{"enabled":true,"max_parallel_downloads":null}`},
		{name: "too_low", body: `{"enabled":true,"max_parallel_downloads":1}`},
		{name: "too_high", body: `{"enabled":true,"max_parallel_downloads":5}`},
		{name: "invalid_disabled_max", body: `{"enabled":false,"max_parallel_downloads":0}`},
		{name: "fractional", body: `{"enabled":true,"max_parallel_downloads":2.5}`},
		{name: "string_max", body: `{"enabled":true,"max_parallel_downloads":"3"}`},
		{name: "null_enabled", body: `{"enabled":null}`},
		{name: "string_enabled", body: `{"enabled":"true"}`},
		{name: "number_enabled", body: `{"enabled":1}`},
		{name: "malformed_json", body: `{"enabled":`},
		{name: "array_json", body: `[true]`},
	}

	for _, tc := range invalidPayloads {
		t.Run(tc.name, func(t *testing.T) {
			env.auditBuf.Reset()
			rec := doBufferingReq(t, env.routes, http.MethodPut, env.adminToken, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s status = %d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
			}
			entries := parseAuditEntries(t, env.auditBuf)
			if len(entries) != 1 || entries[0]["action"] != "playback.buffering_update" || entries[0]["status"] != float64(http.StatusBadRequest) {
				t.Fatalf("%s expected audited 400 entry, got %+v", tc.name, entries)
			}
		})
	}

	if env.policy.Limit() != playstate.BufferingLimitParallel {
		t.Fatalf("invalid PUT requests mutated policy Limit() = %d, want 4", env.policy.Limit())
	}

	// Closed policy surfaces 500 Internal Server Error and audits the failure.
	env.policy.Close()
	env.auditBuf.Reset()
	rec := doBufferingReq(t, env.routes, http.MethodPut, env.adminToken, `{"enabled":false,"max_parallel_downloads":3}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("PUT on closed policy status = %d, want 500 (body=%s)", rec.Code, rec.Body.String())
	}
	entries := parseAuditEntries(t, env.auditBuf)
	if len(entries) != 1 || entries[0]["action"] != "playback.buffering_update" || entries[0]["status"] != float64(http.StatusInternalServerError) {
		t.Fatalf("expected audited 500 entry, got %+v", entries)
	}
}
