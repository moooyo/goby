package httpedge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/httputil"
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

func TestSessionCookieHelpersAndPrecedence(t *testing.T) {
	// 1. Token resolution precedence: Bearer > goby_session cookie > query param.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events?access_token=q-tok", nil)
	if tok, fromCookie := resolveSessionToken(req, "access_token"); tok != "q-tok" || fromCookie {
		t.Fatalf("query fallback = (%q, %v), want (q-tok, false)", tok, fromCookie)
	}
	if tok, fromCookie := resolveSessionToken(req, ""); tok != "" || fromCookie {
		t.Fatalf("no query param allowed = (%q, %v), want (\"\", false)", tok, fromCookie)
	}

	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "  cookie-tok  "})
	if tok, fromCookie := resolveSessionToken(req, "access_token"); tok != "cookie-tok" || !fromCookie {
		t.Fatalf("cookie over query = (%q, %v), want (cookie-tok, true)", tok, fromCookie)
	}
	if tok, fromCookie := resolveSessionToken(req, ""); tok != "cookie-tok" || !fromCookie {
		t.Fatalf("cookie without query = (%q, %v), want (cookie-tok, true)", tok, fromCookie)
	}

	req.Header.Set("Authorization", "Bearer bearer-tok")
	if tok, fromCookie := resolveSessionToken(req, "access_token"); tok != "bearer-tok" || fromCookie {
		t.Fatalf("bearer over cookie = (%q, %v), want (bearer-tok, false)", tok, fromCookie)
	}

	// Blank cookie value is ignored.
	reqBlank := httptest.NewRequest(http.MethodGet, "/", nil)
	reqBlank.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "   "})
	if tok, ok := ExtractSessionCookie(reqBlank); ok || tok != "" {
		t.Fatalf("blank cookie = (%q, %v), want (\"\", false)", tok, ok)
	}

	// 2. SetSessionCookie & ClearSessionCookie attributes and Secure detection.
	recHTTP := httptest.NewRecorder()
	httpReq := httptest.NewRequest(http.MethodPost, "http://goby.local/api/v1/auth/login", nil)
	SetSessionCookie(recHTTP, httpReq, "sess-123", 12*time.Hour)
	cookies := recHTTP.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies len = %d, want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != SessionCookieName || c.Value != "sess-123" || c.Path != "/" || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure || c.MaxAge != 43200 {
		t.Fatalf("unexpected HTTP session cookie: %+v", c)
	}

	// Untrusted peer spoofing X-Forwarded-Proto: https must NOT produce Secure=true.
	recUntrusted := httptest.NewRecorder()
	untrustedReq := httptest.NewRequest(http.MethodPost, "http://goby.local/api/v1/auth/login", nil)
	untrustedReq.Header.Set("X-Forwarded-Proto", "https")
	SetSessionCookie(recUntrusted, untrustedReq, "sess-456", time.Hour)
	if recUntrusted.Result().Cookies()[0].Secure {
		t.Fatal("expected Secure=false when X-Forwarded-Proto comes from untrusted peer")
	}

	// Trusted proxy honors rightmost X-Forwarded-Proto value only.
	trusted := NewTrustedProxyMatcher([]string{"192.0.2.1/32"})
	recSpoofedLeft := httptest.NewRecorder()
	spoofedLeftReq := httptest.NewRequest(http.MethodPost, "http://goby.local/api/v1/auth/login", nil)
	spoofedLeftReq.Header.Set("X-Forwarded-Proto", "https, http")
	trusted.SetSessionCookie(recSpoofedLeft, spoofedLeftReq, "sess-456", time.Hour)
	if recSpoofedLeft.Result().Cookies()[0].Secure {
		t.Fatal("expected Secure=false when rightmost X-Forwarded-Proto is http")
	}

	recHTTPS := httptest.NewRecorder()
	httpsReq := httptest.NewRequest(http.MethodPost, "http://goby.local/api/v1/auth/login", nil)
	httpsReq.Header.Set("X-Forwarded-Proto", "http, https")
	trusted.SetSessionCookie(recHTTPS, httpsReq, "sess-456", time.Hour)
	if !recHTTPS.Result().Cookies()[0].Secure {
		t.Fatal("expected Secure=true when trusted proxy rightmost X-Forwarded-Proto=https")
	}

	tlsReq := httptest.NewRequest(http.MethodPost, "https://goby.local/api/v1/auth/login", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	if !IsSecureRequest(tlsReq) {
		t.Fatal("expected IsSecureRequest=true for TLS request")
	}

	recClear := httptest.NewRecorder()
	trusted.ClearSessionCookie(recClear, httpsReq)
	cleared := recClear.Result().Cookies()
	if len(cleared) != 1 || cleared[0].Name != SessionCookieName || cleared[0].MaxAge >= 0 || !cleared[0].HttpOnly || cleared[0].SameSite != http.SameSiteLaxMode || !cleared[0].Secure {
		t.Fatalf("unexpected cleared cookie: %+v", cleared)
	}
}

type stubIdentityRepo struct {
	identity.Repository
	tokenHash [32]byte
	session   identity.Session
	user      identity.User
}

func (s *stubIdentityRepo) GetSessionByTokenHash(_ context.Context, tokenHash []byte) (identity.Session, identity.User, error) {
	if bytes.Equal(tokenHash, s.tokenHash[:]) {
		return s.session, s.user, nil
	}
	return identity.Session{}, identity.User{}, identity.ErrUnauthorized
}

func (s *stubIdentityRepo) TouchSession(_ context.Context, _ int64, _ time.Time) error {
	return nil
}

func newTestAuthenticator(t *testing.T, rawToken string) Authenticator {
	t.Helper()
	now := time.Now().UTC()
	repo := &stubIdentityRepo{
		tokenHash: sha256.Sum256([]byte(rawToken)),
		session: identity.Session{
			ID:         1,
			UserID:     1,
			Protocol:   identity.DefaultProtocol,
			CreatedAt:  now,
			LastSeenAt: now,
			ExpiresAt:  now.Add(time.Hour),
		},
		user: identity.User{
			ID:       1,
			Username: "admin",
			Role:     identity.RoleAdmin,
		},
	}
	return Authenticator{
		Identity:       identity.NewService(repo),
		MetricsToken:   "static-metrics",
		WebhookToken:   "static-webhook",
		TrustedProxies: []string{"192.0.2.1/32"},
	}
}

func TestCookieCSRFProtectionAndJSONContentType(t *testing.T) {
	const rawTok = "test-session-token-123"
	auth := newTestAuthenticator(t, rawTok)

	reg := NewRegistry(APIInfo{Title: "CSRF Test", Version: "1.0.0"})
	reg.SetAuthenticator(auth)

	type mutReq struct {
		Name string `json:"name"`
	}
	type mutResp struct {
		OK bool `json:"ok"`
	}

	HandleAuthed(reg, OpMeta{
		OperationID: "getStatus",
		Method:      http.MethodGet,
		Path:        "/api/v1/status",
		Auth:        AuthBearer,
	}, func(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, _ NoBody) (mutResp, error) {
		return mutResp{OK: true}, nil
	})

	HandleAuthed(reg, OpMeta{
		OperationID: "createUser",
		Method:      http.MethodPost,
		Path:        "/admin/v1/users",
		Auth:        AuthAdmin,
	}, func(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, _ mutReq) (mutResp, error) {
		return mutResp{OK: true}, nil
	})

	HandleAuthed(reg, OpMeta{
		OperationID: "triggerHook",
		Method:      http.MethodPost,
		Path:        "/admin/v1/hooks",
		Auth:        AuthAdminOrWebhookToken,
	}, func(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, _ mutReq) (mutResp, error) {
		return mutResp{OK: true}, nil
	})

	tests := []struct {
		name       string
		method     string
		target     string
		host       string
		body       string
		useCookie  bool
		useBearer  bool
		headers    map[string]string
		wantStatus int
		wantCode   string
	}{
		{
			name:      "cookie_post_same_site_sibling_subdomain_rejected",
			method:    http.MethodPost,
			target:    "https://goby.example.com/admin/v1/users",
			body:      `{"name":"mallory"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type":   "application/json",
				"Sec-Fetch-Site": "same-site",
				"Origin":         "https://other.example.com",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "csrf_rejected",
		},
		{
			name:      "cookie_post_different_port_same_ip_rejected",
			method:    http.MethodPost,
			target:    "http://10.0.0.5:8096/admin/v1/users",
			host:      "10.0.0.5:8096",
			body:      `{"name":"mallory"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type": "application/json",
				"Origin":       "http://10.0.0.5:9000",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "csrf_rejected",
		},
		{
			name:      "cookie_post_cross_site_rejected",
			method:    http.MethodPost,
			target:    "https://goby.example.com/admin/v1/users",
			body:      `{"name":"mallory"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type":   "application/json",
				"Sec-Fetch-Site": "cross-site",
				"Origin":         "https://evil.example.net",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "csrf_rejected",
		},
		{
			name:      "cookie_post_sec_fetch_site_none_rejected",
			method:    http.MethodPost,
			target:    "https://goby.example.com/admin/v1/users",
			body:      `{"name":"mallory"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type":   "application/json",
				"Sec-Fetch-Site": "none",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "csrf_rejected",
		},
		{
			name:      "cookie_post_missing_all_csrf_headers_rejected",
			method:    http.MethodPost,
			target:    "https://goby.example.com/admin/v1/users",
			body:      `{"name":"mallory"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type": "application/json",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "csrf_rejected",
		},
		{
			name:      "cookie_post_admin_or_static_token_cross_origin_rejected",
			method:    http.MethodPost,
			target:    "https://goby.example.com/admin/v1/hooks",
			body:      `{"name":"mallory"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type":   "application/json",
				"Sec-Fetch-Site": "same-site",
				"Origin":         "https://other.example.com",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "csrf_rejected",
		},
		{
			name:      "cookie_post_same_origin_and_matching_origin_allowed",
			method:    http.MethodPost,
			target:    "https://goby.example.com/admin/v1/users",
			body:      `{"name":"alice"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type":   "application/json",
				"Sec-Fetch-Site": "same-origin",
				"Origin":         "https://goby.example.com",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:      "cookie_post_default_https_port_normalized_allowed",
			method:    http.MethodPost,
			target:    "http://goby.example.com:443/admin/v1/users",
			host:      "goby.example.com:443",
			body:      `{"name":"alice"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type":      "application/json",
				"X-Forwarded-Proto": "https",
				"Origin":            "https://goby.example.com",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:      "cookie_post_scheme_mismatch_rejected",
			method:    http.MethodPost,
			target:    "http://goby.example.com/admin/v1/users",
			body:      `{"name":"alice"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type":      "application/json",
				"X-Forwarded-Proto": "https",
				"Origin":            "http://goby.example.com",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "csrf_rejected",
		},
		{
			name:      "cookie_post_matching_referer_without_origin_allowed",
			method:    http.MethodPost,
			target:    "http://10.0.0.5:8096/admin/v1/users",
			host:      "10.0.0.5:8096",
			body:      `{"name":"alice"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type": "application/json",
				"Referer":      "http://10.0.0.5:8096/admin/users?page=1",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:      "cookie_post_cross_origin_referer_rejected",
			method:    http.MethodPost,
			target:    "http://10.0.0.5:8096/admin/v1/users",
			host:      "10.0.0.5:8096",
			body:      `{"name":"alice"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type": "application/json",
				"Referer":      "http://10.0.0.5:9000/evil",
				CSRFHeaderName: "1",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "csrf_rejected",
		},
		{
			name:      "cookie_post_custom_csrf_header_fallback_allowed",
			method:    http.MethodPost,
			target:    "https://goby.example.com/admin/v1/users",
			body:      `{"name":"alice"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type": "application/json",
				CSRFHeaderName: "1",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:      "cookie_post_missing_content_type_rejected_415",
			method:    http.MethodPost,
			target:    "https://goby.example.com/admin/v1/users",
			body:      `{"name":"alice"}`,
			useCookie: true,
			headers: map[string]string{
				"Sec-Fetch-Site": "same-origin",
				"Origin":         "https://goby.example.com",
			},
			wantStatus: http.StatusUnsupportedMediaType,
			wantCode:   "unsupported_media_type",
		},
		{
			name:      "cookie_get_same_site_safe_method_allowed",
			method:    http.MethodGet,
			target:    "https://goby.example.com/api/v1/status",
			useCookie: true,
			headers: map[string]string{
				"Sec-Fetch-Site": "same-site",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "bearer_post_without_origin_or_sec_fetch_site_allowed",
			method:     http.MethodPost,
			target:     "https://goby.example.com/admin/v1/users",
			body:       `{"name":"cli"}`,
			useBearer:  true,
			headers:    map[string]string{"Content-Type": "application/json"},
			wantStatus: http.StatusOK,
		},
		{
			name:       "bearer_post_text_plain_rejected_415",
			method:     http.MethodPost,
			target:     "https://goby.example.com/admin/v1/users",
			body:       `{"name":"cli"}`,
			useBearer:  true,
			headers:    map[string]string{"Content-Type": "text/plain"},
			wantStatus: http.StatusUnsupportedMediaType,
			wantCode:   "unsupported_media_type",
		},
		{
			name:      "cookie_post_same_origin_text_plain_rejected_415",
			method:    http.MethodPost,
			target:    "https://goby.example.com/admin/v1/users",
			body:      `{"name":"alice"}`,
			useCookie: true,
			headers: map[string]string{
				"Content-Type":   "text/plain; charset=utf-8",
				"Sec-Fetch-Site": "same-origin",
				"Origin":         "https://goby.example.com",
			},
			wantStatus: http.StatusUnsupportedMediaType,
			wantCode:   "unsupported_media_type",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var bodyReader io.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
			}
			req := httptest.NewRequest(tc.method, tc.target, bodyReader)
			if tc.host != "" {
				req.Host = tc.host
			}
			if tc.useCookie {
				req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: rawTok})
			}
			if tc.useBearer {
				req.Header.Set("Authorization", "Bearer "+rawTok)
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			reg.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantCode != "" {
				var env ErrorEnvelope
				if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
					t.Fatalf("unmarshal error envelope: %v (body=%s)", err, rec.Body.String())
				}
				if env.Error.Code != tc.wantCode {
					t.Fatalf("error.code = %q, want %q", env.Error.Code, tc.wantCode)
				}
			}
		})
	}

	// Direct DecodeJSONBody wrapper propagates httputil.ErrUnsupportedMediaType.
	var dst mutReq
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"x"}`))
	req.Header.Set("Content-Type", "text/plain")
	if err := DecodeJSONBody(rec, req, &dst, false); !errors.Is(err, httputil.ErrUnsupportedMediaType) {
		t.Fatalf("DecodeJSONBody(text/plain) err=%v, want ErrUnsupportedMediaType", err)
	}
}

func TestWriteMappedErrorSanitizesUnmappedInternalError(t *testing.T) {
	rec := httptest.NewRecorder()
	status := writeMappedError(rec, nil, errors.New("pq: relation \"secret_table\" does not exist at 10.0.0.5"))
	if status != http.StatusInternalServerError || rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = (%d, %d), want 500", status, rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret_table") || strings.Contains(rec.Body.String(), "10.0.0.5") {
		t.Fatalf("unmapped 500 leaked raw internal error: %s", rec.Body.String())
	}
	var env ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Error.Code != "internal_error" || env.Error.Message != "internal server error" {
		t.Fatalf("unexpected error envelope: %+v", env)
	}
}

func TestUntrustedProxyCannotSpoofForwardedProtoForCSRF(t *testing.T) {
	const rawTok = "test-session-token-untrusted"
	auth := newTestAuthenticator(t, rawTok)
	auth.TrustedProxies = nil // No trusted proxies configured.

	reg := NewRegistry(APIInfo{Title: "CSRF Untrusted Proxy", Version: "1.0.0"})
	reg.SetAuthenticator(auth)

	type mutReq struct {
		Name string `json:"name"`
	}
	type mutResp struct {
		OK bool `json:"ok"`
	}
	HandleAuthed(reg, OpMeta{
		OperationID: "createItem",
		Method:      http.MethodPost,
		Path:        "/api/v1/items",
		Auth:        AuthBearer,
	}, func(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, _ mutReq) (mutResp, error) {
		return mutResp{OK: true}, nil
	})

	// Plain HTTP request with spoofed X-Forwarded-Proto: https and Origin: https://... must be rejected!
	req := httptest.NewRequest(http.MethodPost, "http://goby.example.com/api/v1/items", strings.NewReader(`{"name":"x"}`))
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: rawTok})
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Origin", "https://goby.example.com")
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("untrusted X-Forwarded-Proto status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestHandleTypedFromCookiePropagation(t *testing.T) {
	const rawTok = "test-session-token-fromcookie"
	const webhookTok = "static-webhook-secret"
	auth := newTestAuthenticator(t, rawTok)
	auth.WebhookToken = webhookTok

	reg := NewRegistry(APIInfo{Title: "FromCookie Propagation", Version: "1.0.0"})
	reg.SetAuthenticator(auth)

	type payload struct {
		Name string `json:"name"`
	}
	type resp struct {
		OK bool `json:"ok"`
	}

	HandleAuthed(reg, OpMeta{
		OperationID: "webhookOrAdmin",
		Method:      http.MethodPost,
		Path:        "/admin/v1/webhooks/test",
		Auth:        AuthAdminOrWebhookToken,
	}, func(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, _ payload) (resp, error) {
		return resp{OK: true}, nil
	})
	HandleAuthed(reg, OpMeta{
		OperationID:         "optionalCookieBody",
		Method:              http.MethodPost,
		Path:                "/api/v1/optional",
		Auth:                AuthBearer,
		RequestBodyOptional: true,
	}, func(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, _ payload) (resp, error) {
		return resp{OK: true}, nil
	})
	HandleJSON(reg, OpMeta{
		OperationID: "publicEndpoint",
		Method:      http.MethodPost,
		Path:        "/api/v1/public-test",
		Auth:        AuthPublic,
	}, func(_ http.ResponseWriter, _ *http.Request, _ payload) (resp, error) {
		return resp{OK: true}, nil
	})

	// 1. Static webhook token with no Content-Type -> fromCookie=false -> 200 OK.
	reqStatic := httptest.NewRequest(http.MethodPost, "/admin/v1/webhooks/test", strings.NewReader(`{"name":"hook"}`))
	reqStatic.Header.Set("X-Webhook-Token", webhookTok)
	recStatic := httptest.NewRecorder()
	reg.Handler().ServeHTTP(recStatic, reqStatic)
	if recStatic.Code != http.StatusOK {
		t.Fatalf("static webhook without Content-Type status=%d, want 200 (body=%s)", recStatic.Code, recStatic.Body.String())
	}

	// 2. Cookie-authenticated fallback on AuthAdminOrWebhookToken without Content-Type -> 415.
	reqCookie := httptest.NewRequest(http.MethodPost, "http://goby.example.com/admin/v1/webhooks/test", strings.NewReader(`{"name":"admin"}`))
	reqCookie.AddCookie(&http.Cookie{Name: SessionCookieName, Value: rawTok})
	reqCookie.Header.Set("Sec-Fetch-Site", "same-origin")
	reqCookie.Header.Set("Origin", "http://goby.example.com")
	recCookie := httptest.NewRecorder()
	reg.Handler().ServeHTTP(recCookie, reqCookie)
	if recCookie.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("cookie fallback without Content-Type status=%d, want 415 (body=%s)", recCookie.Code, recCookie.Body.String())
	}

	// 3. Optional request body via cookie without Content-Type -> 200 OK.
	reqOpt := httptest.NewRequest(http.MethodPost, "http://goby.example.com/api/v1/optional", nil)
	reqOpt.AddCookie(&http.Cookie{Name: SessionCookieName, Value: rawTok})
	reqOpt.Header.Set("Sec-Fetch-Site", "same-origin")
	reqOpt.Header.Set("Origin", "http://goby.example.com")
	recOpt := httptest.NewRecorder()
	reg.Handler().ServeHTTP(recOpt, reqOpt)
	if recOpt.Code != http.StatusOK {
		t.Fatalf("optional body cookie without Content-Type status=%d, want 200 (body=%s)", recOpt.Code, recOpt.Body.String())
	}

	// 4. Public endpoint with stale cookie and no Content-Type -> 200 OK (not cookie-authenticated).
	reqPub := httptest.NewRequest(http.MethodPost, "http://goby.example.com/api/v1/public-test", strings.NewReader(`{"name":"pub"}`))
	reqPub.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "stale-cookie"})
	recPub := httptest.NewRecorder()
	reg.Handler().ServeHTTP(recPub, reqPub)
	if recPub.Code != http.StatusOK {
		t.Fatalf("public endpoint with stale cookie status=%d, want 200 (body=%s)", recPub.Code, recPub.Body.String())
	}
}

func TestNormalizeHostPort(t *testing.T) {
	valid := []struct {
		scheme, in, wantHost, wantPort string
	}{
		{"https", "Emby.Example.COM:443", "emby.example.com", "443"},
		{"http", "emby.example.com:80", "emby.example.com", "80"},
		{"https", "emby.example.com:8443", "emby.example.com", "8443"},
		{"https", "[2001:db8::1]:443", "2001:db8::1", "443"},
		{"https", "[2001:db8::0:1]:443", "2001:db8::1", "443"},
		{"https", "[2001:db8::1]:8443", "2001:db8::1", "8443"},
		{"http", "[::ffff:127.0.0.1]:8096", "::ffff:127.0.0.1", "8096"},
		{"http", "[::ffff:7f00:1]:8096", "::ffff:127.0.0.1", "8096"},
		{"http", "[::1]", "::1", "80"},
	}
	for _, tc := range valid {
		gotHost, gotPort, ok := NormalizeHostPort(tc.scheme, tc.in)
		if !ok || gotHost != tc.wantHost || gotPort != tc.wantPort {
			t.Errorf("NormalizeHostPort(%q, %q) = (%q, %q, %v), want (%q, %q, true)", tc.scheme, tc.in, gotHost, gotPort, ok, tc.wantHost, tc.wantPort)
		}
	}
	invalid := []string{
		"",
		":443",
		"emby.example.com:",
		"[::1]:",
		"[a][b]",
		"[not-an-ip]",
		"[127.0.0.1]",
		"[2001:db8::1]extra",
		"emby.example.com:abc",
		"emby.example.com:+443",
		"emby.example.com:-1",
		"emby.example.com:0",
		"emby.example.com:0443",
		"[::1]:080",
		"emby.example.com : 443",
		"emby.example.com\t:443",
		"[::1]:\t443",
		"emby.example.com:70000",
		"emby.example.com/path",
		"user@emby.example.com",
		"emby%2eexample.com",
		"emby.example.com?x=1",
		"emby.example.com#frag",
		"emby.example.com\\bad",
		"emby.example.com\x00",
		"emby.example.com\r\n",
		"\temby.example.com",
		" emby.example.com ",
		"\u00a0emby.example.com",
	}
	for _, in := range invalid {
		if h, p, ok := NormalizeHostPort("https", in); ok {
			t.Errorf("NormalizeHostPort(https, %q) = (%q, %q, true), want invalid", in, h, p)
		}
	}

	matcher := NewTrustedProxyMatcher([]string{"::1/128"})
	reqBracketed := httptest.NewRequest(http.MethodPost, "http://emby.example.com/api/v1/auth/passkeys/login/begin", nil)
	reqBracketed.RemoteAddr = "[::1]"
	reqBracketed.Header.Set("X-Forwarded-Proto", "https")
	if !matcher.ContainsRequest(reqBracketed) || !matcher.IsSecureRequest(reqBracketed) {
		t.Fatal("expected TrustedProxyMatcher to accept portless bracketed IPv6 RemoteAddr [::1]")
	}

	// ClearMatchingSessionCookie preserves a newer cookie when a delayed logout revokes an older Bearer token.
	recMismatch := httptest.NewRecorder()
	reqMismatch := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/logout", nil)
	reqMismatch.TLS = &tls.ConnectionState{}
	reqMismatch.Header.Set("Authorization", "Bearer old-token")
	reqMismatch.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "newer-token"})
	matcher.ClearMatchingSessionCookie(recMismatch, reqMismatch)
	if len(recMismatch.Result().Cookies()) != 0 {
		t.Fatalf("ClearMatchingSessionCookie unexpectedly cleared newer cookie: %+v", recMismatch.Result().Cookies())
	}
	recMatch := httptest.NewRecorder()
	reqMatch := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/logout", nil)
	reqMatch.TLS = &tls.ConnectionState{}
	reqMatch.Header.Set("Authorization", "Bearer same-token")
	reqMatch.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "same-token"})
	matcher.ClearMatchingSessionCookie(recMatch, reqMatch)
	if len(recMatch.Result().Cookies()) != 1 || recMatch.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatalf("ClearMatchingSessionCookie failed to clear matching cookie: %+v", recMatch.Result().Cookies())
	}
	recCookieOnly := httptest.NewRecorder()
	reqCookieOnly := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/logout", nil)
	reqCookieOnly.TLS = &tls.ConnectionState{}
	reqCookieOnly.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "cookie-only-token"})
	matcher.ClearMatchingSessionCookie(recCookieOnly, reqCookieOnly)
	if len(recCookieOnly.Result().Cookies()) != 1 || recCookieOnly.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatalf("ClearMatchingSessionCookie failed to clear cookie-only session: %+v", recCookieOnly.Result().Cookies())
	}

	req := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/me/passkeys", nil)
	req.TLS = &tls.ConnectionState{}
	for _, badOrigin := range []string{"https://emby.example.com?", "https://emby.example.com#", "https://emby%2eexample.com"} {
		if matchesRequestOrigin(badOrigin, req, true, TrustedProxyMatcher{}) {
			t.Errorf("matchesRequestOrigin(%q, strictOrigin=true) = true, want false", badOrigin)
		}
	}
	reqBadHost := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/me/passkeys", nil)
	reqBadHost.TLS = &tls.ConnectionState{}
	reqBadHost.Host = "\u00a0emby.example.com"
	reqBadHost.Header.Set("Origin", "https://emby.example.com")
	if validateCookieSameOrigin(reqBadHost, TrustedProxyMatcher{}) {
		t.Error("validateCookieSameOrigin accepted non-ASCII whitespace in Host")
	}
	reqDupRef := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/me/passkeys", nil)
	reqDupRef.TLS = &tls.ConnectionState{}
	reqDupRef.Header.Add("Referer", "https://emby.example.com/")
	reqDupRef.Header.Add("Referer", "https://evil.example/")
	if validateCookieSameOrigin(reqDupRef, TrustedProxyMatcher{}) {
		t.Error("validateCookieSameOrigin accepted duplicate Referer headers")
	}
	reqUTF8Ref := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/me/passkeys", nil)
	reqUTF8Ref.TLS = &tls.ConnectionState{}
	reqUTF8Ref.Header.Set("Referer", " https://emby.example.com/item/电影?q=a b\t")
	if !validateCookieSameOrigin(reqUTF8Ref, TrustedProxyMatcher{}) {
		t.Error("validateCookieSameOrigin rejected valid same-origin Referer with UTF-8/space path")
	}
	reqBlankRefCSRF := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/me/passkeys", nil)
	reqBlankRefCSRF.TLS = &tls.ConnectionState{}
	reqBlankRefCSRF.Header.Set("Referer", "  \t ")
	reqBlankRefCSRF.Header.Set(CSRFHeaderName, "1")
	if !validateCookieSameOrigin(reqBlankRefCSRF, TrustedProxyMatcher{}) {
		t.Error("validateCookieSameOrigin rejected blanked Referer when X-Goby-CSRF: 1 is present")
	}
	reqBlankRefNoCSRF := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/me/passkeys", nil)
	reqBlankRefNoCSRF.TLS = &tls.ConnectionState{}
	reqBlankRefNoCSRF.Header.Set("Referer", "")
	if validateCookieSameOrigin(reqBlankRefNoCSRF, TrustedProxyMatcher{}) {
		t.Error("validateCookieSameOrigin accepted blanked Referer without X-Goby-CSRF: 1")
	}

	// ClearMatchingSessionCookie only clears cookies matching the Bearer token (or cookie-auth requests).
	t.Run("ClearMatchingSessionCookie", func(t *testing.T) {
		cookieMatcher := TrustedProxyMatcher{}
		recMismatch := httptest.NewRecorder()
		reqMismatch := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/logout", nil)
		reqMismatch.TLS = &tls.ConnectionState{}
		reqMismatch.Header.Set("Authorization", "Bearer tok-alice-1")
		reqMismatch.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "tok-bob"})
		cookieMatcher.ClearMatchingSessionCookie(recMismatch, reqMismatch)
		if len(recMismatch.Result().Cookies()) != 0 {
			t.Fatalf("ClearMatchingSessionCookie cleared mismatched cookie: %+v", recMismatch.Result().Cookies())
		}

		recMatch := httptest.NewRecorder()
		reqMatch := httptest.NewRequest(http.MethodPost, "https://emby.example.com/api/v1/auth/logout", nil)
		reqMatch.TLS = &tls.ConnectionState{}
		reqMatch.Header.Set("Authorization", "Bearer tok-alice-1")
		reqMatch.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "tok-alice-1"})
		cookieMatcher.ClearMatchingSessionCookie(recMatch, reqMatch)
		if cookies := recMatch.Result().Cookies(); len(cookies) != 1 || cookies[0].MaxAge != -1 {
			t.Fatalf("ClearMatchingSessionCookie with matching cookie = %+v, want MaxAge=-1", cookies)
		}
	})
}

