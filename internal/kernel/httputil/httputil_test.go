package httputil

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDecodeJSONBodyContentType(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}

	validTypes := []string{
		"",
		"application/json",
		"application/json; charset=utf-8",
		"application/json;\tcharset=utf-8",
		"\tapplication/json\t",
		"Application/JSON; Charset=UTF-8",
		"application/problem+json",
		"application/merge-patch+json; charset=utf-8",
	}
	for _, ct := range validTypes {
		t.Run("accept_"+ct, func(t *testing.T) {
			var dst payload
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"goby"}`))
			if ct != "" {
				req.Header.Set("Content-Type", ct)
			}
			if err := DecodeJSONBody(rec, req, &dst, MaxJSONBodyBytes, false); err != nil {
				t.Fatalf("Content-Type %q returned err: %v", ct, err)
			}
			if dst.Name != "goby" {
				t.Fatalf("got %q, want goby", dst.Name)
			}
		})
	}

	invalidTypes := []string{
		"\t",
		"   ",
		"text/plain",
		"text/plain; charset=utf-8",
		"multipart/form-data; boundary=abc",
		"application/x-www-form-urlencoded",
		"text/html",
		"application/octet-stream",
		"not a valid / content type;;;",
	}
	for _, ct := range invalidTypes {
		t.Run("reject_"+ct, func(t *testing.T) {
			var dst payload
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"goby"}`))
			req.Header.Set("Content-Type", ct)
			err := DecodeJSONBody(rec, req, &dst, MaxJSONBodyBytes, false)
			if !errors.Is(err, ErrUnsupportedMediaType) {
				t.Fatalf("Content-Type %q returned err=%v, want ErrUnsupportedMediaType", ct, err)
			}
		})
	}

	t.Run("empty_body_still_rejects_non_json_content_type", func(t *testing.T) {
		var dst payload
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
		req.Header.Set("Content-Type", "text/plain")
		err := DecodeJSONBody(rec, req, &dst, MaxJSONBodyBytes, true)
		if !errors.Is(err, ErrUnsupportedMediaType) {
			t.Fatalf("empty body with text/plain returned err=%v, want ErrUnsupportedMediaType", err)
		}
	})

	t.Run("empty_body_with_json_content_type_respects_allowEmpty", func(t *testing.T) {
		var dst payload
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("  "))
		req.Header.Set("Content-Type", "application/json")
		if err := DecodeJSONBody(rec, req, &dst, MaxJSONBodyBytes, true); err != nil {
			t.Fatalf("allowEmpty=true returned err: %v", err)
		}
		req2 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("  "))
		req2.Header.Set("Content-Type", "application/json")
		if err := DecodeJSONBody(rec, req2, &dst, MaxJSONBodyBytes, false); !errors.Is(err, io.EOF) {
			t.Fatalf("allowEmpty=false returned err=%v, want io.EOF", err)
		}
	})
}

func TestWriteJSONDefaultCacheControl(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusOK, map[string]bool{"ok": true})
	if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("default Cache-Control = %q, want %q", got, "private, no-store")
	}

	// Explicit caller-supplied Cache-Control is preserved.
	recCustom := httptest.NewRecorder()
	recCustom.Header().Set("Cache-Control", "public, max-age=60")
	WriteJSON(recCustom, http.StatusOK, map[string]bool{"ok": true})
	if got := recCustom.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Fatalf("custom Cache-Control = %q, want %q", got, "public, max-age=60")
	}
}

func TestDecodeJSONBodyLargePayloadAndWhitespace(t *testing.T) {
	type subPayload struct {
		Content string `json:"content"`
	}
	// Verify whitespace-only UTF-8 body is recognized without string copy.
	var dst subPayload
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(" \t\r\n  "))
	req.Header.Set("Content-Type", "application/json")
	if err := DecodeJSONBody(rec, req, &dst, MaxJSONBodyBytes, true); err != nil {
		t.Fatalf("whitespace allowEmpty=true err=%v", err)
	}

	// Verify multi-MiB body decodes cleanly under custom maxBytes.
	large := strings.Repeat("subtitle line\n", 16000)
	body := []byte(`{"content":"` + strings.ReplaceAll(large, "\n", `\n`) + `"}`)
	reqLarge := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	reqLarge.Header.Set("Content-Type", "application/json")
	recLarge := httptest.NewRecorder()
	if err := DecodeJSONBody(recLarge, reqLarge, &dst, 16<<20, false); err != nil {
		t.Fatalf("large DecodeJSONBody err=%v", err)
	}
	if dst.Content != large {
		t.Fatalf("decoded length=%d, want %d", len(dst.Content), len(large))
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	d.deadlines = append(d.deadlines, t)
	return nil
}

func TestDecodeJSONBodySetsAndClearsReadDeadline(t *testing.T) {
	var dst struct {
		Name string `json:"name"`
	}
	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"goby"}`))
	req.Header.Set("Content-Type", "application/json")
	before := time.Now()
	if err := DecodeJSONBody(rec, req, &dst, MaxJSONBodyBytes, false); err != nil {
		t.Fatalf("DecodeJSONBody err=%v", err)
	}
	if len(rec.deadlines) != 2 {
		t.Fatalf("expected 2 SetReadDeadline calls (set + clear), got %d: %v", len(rec.deadlines), rec.deadlines)
	}
	if rec.deadlines[0].Before(before.Add(DefaultJSONReadTimeout - time.Second)) {
		t.Fatalf("read deadline %v too early (before=%v)", rec.deadlines[0], before)
	}
	if !rec.deadlines[1].IsZero() {
		t.Fatalf("expected second SetReadDeadline to clear deadline to zero, got %v", rec.deadlines[1])
	}
}

func BenchmarkDecodeJSONBodyLarge(b *testing.B) {
	type subPayload struct {
		Content string `json:"content"`
	}
	body := []byte(`{"content":"` + strings.Repeat("a", 256<<10) + `"}`)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var dst subPayload
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if err := DecodeJSONBody(httptest.NewRecorder(), req, &dst, 1<<20, false); err != nil {
			b.Fatalf("DecodeJSONBody: %v", err)
		}
	}
}
