package httpedge

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
