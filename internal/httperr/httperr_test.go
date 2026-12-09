package httperr_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/httperr"
)

type timeoutReader struct {
	prefix []byte
	sent   bool
}

func (r *timeoutReader) Read(p []byte) (int, error) {
	if !r.sent && len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		if len(r.prefix) == 0 {
			r.sent = true
		}
		return n, nil
	}
	return 0, context.DeadlineExceeded
}

func (r *timeoutReader) Close() error { return nil }

func TestEmbyTextErrorPreservesExactWireFormat(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/emby/System/Info", nil)
	httperr.EmbyTextError(rec, req, http.StatusUnauthorized, "Access token is invalid or expired.")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain" {
		t.Fatalf("Content-Type = %q, want text/plain", ct)
	}
	if cl := rec.Header().Get("Content-Length"); cl != "35" {
		t.Fatalf("Content-Length = %q, want 35", cl)
	}
	if body := rec.Body.String(); body != "Access token is invalid or expired." {
		t.Fatalf("body = %q, want exact message without trailing newline", body)
	}

	headRec := httptest.NewRecorder()
	headReq := httptest.NewRequest(http.MethodHead, "/emby/System/Info", nil)
	httperr.EmbyTextError(headRec, headReq, http.StatusForbidden, "Forbidden")
	if headRec.Code != http.StatusForbidden || headRec.Header().Get("Content-Length") != "9" || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD EmbyTextError: code=%d cl=%q body=%q", headRec.Code, headRec.Header().Get("Content-Length"), headRec.Body.String())
	}
}

func TestWriteAPIErrorAndFieldErrorEnvelopes(t *testing.T) {
	t.Run("native envelope", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/v1/users", nil)
		httperr.WriteAPIError(rec, req, http.StatusConflict, "revision_conflict", "Reload first.", "req-123")
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Fatalf("Content-Type = %q", ct)
		}
		var body struct {
			Error struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error"`
			RequestID string `json:"RequestId"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body.Error.Code != "revision_conflict" || body.Error.Message != "Reload first." || body.RequestID != "req-123" {
			t.Fatalf("unexpected native envelope: %+v", body)
		}
	})

	t.Run("emby envelope", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/emby/Items/1", nil)
		httperr.WriteAPIError(rec, req, http.StatusNotFound, "not_found", "Missing item.", "req-ignored")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		var body struct {
			ResponseStatus struct {
				ErrorCode string `json:"ErrorCode"`
				Message   string `json:"Message"`
			} `json:"ResponseStatus"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body.ResponseStatus.ErrorCode != "not_found" || body.ResponseStatus.Message != "Missing item." {
			t.Fatalf("unexpected emby envelope: %+v", body)
		}
	})

	t.Run("field error", func(t *testing.T) {
		rec := httptest.NewRecorder()
		httperr.WriteFieldError(rec, "Validation failed.", map[string]string{"Name": "required"}, "req-456")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		var body struct {
			Error struct {
				Code    string            `json:"Code"`
				Message string            `json:"Message"`
				Fields  map[string]string `json:"Fields"`
			} `json:"Error"`
			RequestID string `json:"RequestId"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body.Error.Code != "invalid_input" || body.Error.Fields["Name"] != "required" || body.RequestID != "req-456" {
			t.Fatalf("unexpected field error: %+v", body)
		}
	})
}

func TestMapperPrecedenceRuleFuncRetryAndFallback(t *testing.T) {
	errA := errors.New("sentinel A")
	errB := errors.New("sentinel B")
	errC := errors.New("sentinel C")

	mapper := httperr.NewMapper(
		func(r *http.Request) string { return r.Header.Get("X-Request-Id") },
		httperr.NewRetryRule("2", http.StatusTooManyRequests, "rate_limited", "Slow down.", errA),
		httperr.NewEmbyTextRule(http.StatusNotFound, "Task not found", errB),
		httperr.RuleFunc(func(err error) bool { return strings.Contains(err.Error(), "custom") }, http.StatusUnprocessableEntity, "custom_err", "Custom match."),
		httperr.NewRule(http.StatusConflict, "conflict", "Conflict.", errC),
	)

	// Nil error never matches.
	if _, ok := mapper.Match(nil); ok {
		t.Fatal("nil error matched a rule")
	}
	if httperr.MatchesAny(nil, nil, errA) {
		t.Fatal("MatchesAny matched nil error")
	}

	// Precedence: errors.Join(errC, errA) should hit errA first because rule 0 precedes rule 3.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/v1/test", nil)
	req.Header.Set("X-Request-Id", "rid-1")
	if !mapper.Respond(rec, req, errors.Join(errC, fmt.Errorf("wrap: %w", errA))) {
		t.Fatal("expected match")
	}
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("got status=%d Retry-After=%q", rec.Code, rec.Header().Get("Retry-After"))
	}

	// Emby plain-text rule when Code is empty.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/emby/ScheduledTasks/1", nil)
	if !mapper.Respond(rec, req, errB) {
		t.Fatal("expected emby text rule match")
	}
	if rec.Code != http.StatusNotFound || rec.Header().Get("Content-Type") != "text/plain" || rec.Body.String() != "Task not found" {
		t.Fatalf("unexpected emby text response: code=%d ct=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}

	// RuleFunc predicate matching.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/v1/test", nil)
	if !mapper.Respond(rec, req, errors.New("something custom happened")) {
		t.Fatal("expected RuleFunc match")
	}
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}

	// Unmatched falls back via RespondWithFallback.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/v1/test", nil)
	req.Header.Set("X-Request-Id", "rid-fallback")
	mapper.RespondWithFallback(rec, req, errors.New("unmatched"), http.StatusServiceUnavailable, "unavailable", "Try later.")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"rid-fallback"`) {
		t.Fatalf("unexpected fallback: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestIsRequestCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/test", nil).WithContext(ctx)
	if httperr.IsRequestCanceled(req, context.Canceled) {
		t.Fatal("live request context must not report request canceled")
	}
	cancel()
	if !httperr.IsRequestCanceled(req, fmt.Errorf("op: %w", context.Canceled)) {
		t.Fatal("canceled request context with context.Canceled must report true")
	}
	if httperr.IsRequestCanceled(req, errors.New("other")) {
		t.Fatal("unrelated error must not report request canceled")
	}
	if httperr.IsRequestCanceled(nil, context.Canceled) {
		t.Fatal("nil request must report false")
	}
}

func TestLimitBodyAndMaxBytesError(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/test", strings.NewReader("0123456789"))
	limited := httperr.LimitBody(rec, req, 5)
	_, err := io.ReadAll(limited)
	if !httperr.IsMaxBytesError(err) {
		t.Fatalf("expected MaxBytesError, got %v", err)
	}
	maxErr, ok := httperr.AsMaxBytesError(err)
	if !ok || maxErr.Limit != 5 {
		t.Fatalf("AsMaxBytesError = (%v, %t), want limit 5", maxErr, ok)
	}
	if httperr.IsMaxBytesError(errors.New("plain")) {
		t.Fatal("plain error must not match IsMaxBytesError")
	}
}

func TestDecodeJSONBody(t *testing.T) {
	t.Run("valid json", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/v1/items", strings.NewReader(`{"name":"goby"}`))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		var dst struct {
			Name string `json:"name"`
		}
		if !httperr.DecodeJSONBody(rec, req, &dst, 1024, false, "rid") {
			t.Fatalf("unexpected decode failure: %d %s", rec.Code, rec.Body.String())
		}
		if dst.Name != "goby" {
			t.Fatalf("dst.Name = %q, want goby", dst.Name)
		}
	})

	t.Run("plain text allowed only when enabled and single header", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/emby/Items", strings.NewReader(`{"ok":true}`))
		req.Header.Set("Content-Type", "text/plain")
		var dst map[string]bool
		if httperr.DecodeJSONBody(rec, req, &dst, 1024, false, "") {
			t.Fatal("expected 415 when allowPlainText is false")
		}
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("status = %d, want 415", rec.Code)
		}

		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/emby/Items", strings.NewReader(`{"ok":true}`))
		req.Header.Set("Content-Type", "text/plain")
		if !httperr.DecodeJSONBody(rec, req, &dst, 1024, true, "") || !dst["ok"] {
			t.Fatalf("expected text/plain JSON decode to succeed: %d %s", rec.Code, rec.Body.String())
		}

		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/emby/Items", strings.NewReader(`{"ok":true}`))
		req.Header.Add("Content-Type", "text/plain")
		req.Header.Add("Content-Type", "application/json")
		if httperr.DecodeJSONBody(rec, req, &dst, 1024, true, "") {
			t.Fatal("expected duplicate Content-Type headers to be rejected")
		}
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("status = %d, want 415", rec.Code)
		}
	})

	t.Run("trailing object rejected", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/v1/items", strings.NewReader(`{"a":1}{"b":2}`))
		req.Header.Set("Content-Type", "application/json")
		var dst map[string]int
		if httperr.DecodeJSONBody(rec, req, &dst, 1024, false, "rid") {
			t.Fatal("expected trailing JSON object rejection")
		}
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("timeout on decode and trailing read", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			prefix []byte
		}{
			{name: "initial", prefix: nil},
			{name: "trailing", prefix: []byte(`{"a":1}`)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/admin/v1/items", &timeoutReader{prefix: tc.prefix})
				req.Header.Set("Content-Type", "application/json")
				var dst map[string]int
				if httperr.DecodeJSONBody(rec, req, &dst, 1024, false, "rid") {
					t.Fatal("expected timeout failure")
				}
				if rec.Code != http.StatusRequestTimeout {
					t.Fatalf("status = %d, want 408 (body=%s)", rec.Code, rec.Body.String())
				}
			})
		}
	})
}

func TestClassifyBodyRoute(t *testing.T) {
	cases := []struct {
		method string
		target string
		want   httperr.BodyRouteClass
	}{
		{http.MethodPost, "/admin/v1/detached-metadata/backup/import", httperr.BodyRouteLongUpload},
		{http.MethodPut, "/admin/v1/detached-metadata/backup/import", httperr.BodyRouteStandard},
		{http.MethodPost, "/admin/v1/detached-metadata/backup/unknown", httperr.BodyRouteStandard},
		{http.MethodPost, "/admin/v1/detached-metadata//backup/import", httperr.BodyRouteStandard},
		{http.MethodPost, "/admin/v1/detached-metadata/backup/", httperr.BodyRouteStandard},
		{http.MethodPost, "/admin%2Fv1/detached-metadata/backup/import", httperr.BodyRouteStandard},
		{http.MethodPost, "/admin/v1/detached-metadata/./backup/import", httperr.BodyRouteStandard},
		{http.MethodPost, "/admin/v1/backups/import", httperr.BodyRouteStandard},
		{http.MethodPost, "/emby/Items/1/PlaybackInfo", httperr.BodyRouteStandard},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		got := httperr.ClassifyBodyRoute(req)
		if got != tc.want {
			t.Errorf("ClassifyBodyRoute(%s %s) = %v, want %v", tc.method, tc.target, got, tc.want)
		}
		if httperr.IsExemptLongUpload(req) != (tc.want == httperr.BodyRouteLongUpload) {
			t.Errorf("IsExemptLongUpload(%s %s) mismatch", tc.method, tc.target)
		}
	}
	if httperr.IsExemptLongUpload(nil) {
		t.Fatal("nil request must not be exempt")
	}
}
