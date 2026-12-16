package httpedge

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/core/identity"
)

func TestExtractBearerToken(t *testing.T) {
	tests := []struct {
		header string
		want   string
		ok     bool
	}{
		{"Bearer abc123", "abc123", true},
		{"  bearer   tok-xyz  ", "tok-xyz", true},
		{"Bearer ", "", false},
		{"Basic abc", "", false},
		{"", "", false},
	}
	for _, tc := range tests {
		got, ok := ExtractBearerToken(tc.header)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ExtractBearerToken(%q) = (%q, %v), want (%q, %v)", tc.header, got, ok, tc.want, tc.ok)
		}
	}
}

func TestWriteErrorAndWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, http.StatusBadRequest, "bad_request", "invalid input")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type = %q", ct)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Error.Code != "bad_request" || env.Error.Message != "invalid input" {
		t.Fatalf("unexpected envelope: %+v", env)
	}
}

func TestDecodeJSONBody(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}

	t.Run("valid", func(t *testing.T) {
		var dst payload
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"goby"}`))
		if err := DecodeJSONBody(rec, req, &dst, false); err != nil {
			t.Fatalf("DecodeJSONBody: %v", err)
		}
		if dst.Name != "goby" {
			t.Fatalf("got %q, want goby", dst.Name)
		}
	})

	t.Run("empty_allowed_vs_disallowed", func(t *testing.T) {
		var dst payload
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("   "))
		if err := DecodeJSONBody(rec, req, &dst, true); err != nil {
			t.Fatalf("allowEmpty=true returned err: %v", err)
		}
		req2 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("   "))
		if err := DecodeJSONBody(rec, req2, &dst, false); !errors.Is(err, io.EOF) {
			t.Fatalf("allowEmpty=false returned %v, want io.EOF", err)
		}
	})
}

func TestParsePositiveID(t *testing.T) {
	if id, ok := ParsePositiveID(" 42 "); !ok || id != 42 {
		t.Fatalf("ParsePositiveID(42) = (%d, %v)", id, ok)
	}
	for _, bad := range []string{"", "0", "-5", "abc"} {
		if id, ok := ParsePositiveID(bad); ok || id != 0 {
			t.Fatalf("ParsePositiveID(%q) = (%d, %v), want (0, false)", bad, id, ok)
		}
	}
}

func TestDeclarativeAuditedAndErrorMapper(t *testing.T) {
	reg := NewRegistry(APIInfo{Title: "Test", Version: "1.0.0"})
	reg.SetAuthenticator(Authenticator{MetricsToken: "static-metrics-tok", WebhookToken: "static-hook-tok"})

	sentinelErr := errors.New("sentinel domain conflict")
	reg.SetErrorMapper(func(w http.ResponseWriter, err error) (int, bool) {
		if errors.Is(err, sentinelErr) {
			WriteError(w, http.StatusConflict, "domain_conflict", "conflict mapped")
			return http.StatusConflict, true
		}
		return 0, false
	})

	type auditRec struct {
		action, target string
		status         int
	}
	var audits []auditRec
	reg.SetAuditor(func(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, action, target string, status int) {
		audits = append(audits, auditRec{action: action, target: target, status: status})
	})

	type mutReq struct {
		Name string `json:"name"`
	}
	type mutResp struct {
		OK bool `json:"ok"`
	}

	HandleAudited(reg, OpMeta{
		OperationID:        "mutateWebhook",
		Method:             http.MethodPost,
		Path:               "/hooks/test",
		Auth:               AuthAdminOrWebhookToken,
		AuditAction:        "hook.mutate",
		DecodeErrorMessage: "bad hook body",
		SuccessStatus:      http.StatusAccepted,
	}, func(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, req mutReq, audit *AuditScope) (mutResp, error) {
		audit.SetTarget("name:" + req.Name)
		if req.Name == "conflict" {
			return mutResp{}, sentinelErr
		}
		if req.Name == "rate" {
			return mutResp{}, NewError(http.StatusTooManyRequests, "rate_limited", "slow down").WithHeader("Retry-After", "7")
		}
		return mutResp{OK: true}, nil
	})

	// 1. Missing token fails auth middleware (no Identity service -> 503).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/hooks/test", strings.NewReader(`{"name":"ok"}`))
	reg.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing webhook token status=%d, want 503", rec.Code)
	}

	// 2. Invalid JSON body returns 400 with custom message and emits audit.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/hooks/test", strings.NewReader(`{broken`))
	req.Header.Set("X-Webhook-Token", "static-hook-tok")
	reg.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "bad hook body") {
		t.Fatalf("bad JSON status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Domain error mapped via ErrorMapper and audited with target.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/hooks/test", strings.NewReader(`{"name":"conflict"}`))
	req.Header.Set("X-Webhook-Token", "static-hook-tok")
	reg.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "domain_conflict") {
		t.Fatalf("mapped conflict status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. APIError with custom header.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/hooks/test", strings.NewReader(`{"name":"rate"}`))
	req.Header.Set("X-Webhook-Token", "static-hook-tok")
	reg.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "7" {
		t.Fatalf("APIError status=%d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}

	// 5. Success emits 202 and audits target.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/hooks/test", strings.NewReader(`{"name":"good"}`))
	req.Header.Set("X-Webhook-Token", "static-hook-tok")
	reg.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("success status=%d body=%s", rec.Code, rec.Body.String())
	}

	wantAudits := []auditRec{
		{action: "hook.mutate", target: "", status: http.StatusBadRequest},
		{action: "hook.mutate", target: "name:conflict", status: http.StatusConflict},
		{action: "hook.mutate", target: "name:rate", status: http.StatusTooManyRequests},
		{action: "hook.mutate", target: "name:good", status: http.StatusAccepted},
	}
	if len(audits) != len(wantAudits) {
		t.Fatalf("audits = %+v, want %+v", audits, wantAudits)
	}
	for i := range wantAudits {
		if audits[i] != wantAudits[i] {
			t.Errorf("audit[%d] = %+v, want %+v", i, audits[i], wantAudits[i])
		}
	}
}
