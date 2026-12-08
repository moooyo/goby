package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/identity"
)

func newNativePlaybackTestServer(t *testing.T, now time.Time) *Server {
	t.Helper()
	signer, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner: %v", err)
	}
	signer.now = func() time.Time { return now }
	return &Server{
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		observability: newObservabilityRuntime(),
		mediaTickets:  signer,
	}
}

func TestNativePlaybackAPIUnauthorizedRejection(t *testing.T) {
	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	handler := srv.Handler()

	// GET /api/v1/playback/capabilities without credentials -> 401
	recCap := httptest.NewRecorder()
	reqCap := httptest.NewRequest(http.MethodGet, "/api/v1/playback/capabilities", nil)
	handler.ServeHTTP(recCap, reqCap)
	if recCap.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/v1/playback/capabilities status = %d, want 401 (body=%q)", recCap.Code, recCap.Body.String())
	}

	// POST /api/v1/playback/tickets without credentials -> 401
	recTkt := httptest.NewRecorder()
	body := `{"ItemId":"item-1","PathPrefix":"/emby/Videos/item-1/"}`
	reqTkt := httptest.NewRequest(http.MethodPost, "/api/v1/playback/tickets", bytes.NewBufferString(body))
	reqTkt.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(recTkt, reqTkt)
	if recTkt.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/v1/playback/tickets status = %d, want 401 (body=%q)", recTkt.Code, recTkt.Body.String())
	}
}

func TestNativePlaybackCapabilitiesJSON(t *testing.T) {
	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)

	principal := identity.Principal{
		SessionID: "sess-cap-1",
		User:      identity.User{ID: "user-1", Name: "alice"},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/playback/capabilities", nil)
	req = req.WithContext(context.WithValue(req.Context(), principalKey, principal))
	rec := httptest.NewRecorder()

	srv.nativePlaybackCapabilities(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var got map[string]bool
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	for _, field := range []string{
		"NativePlaybackV1",
		"DemuxedMultiAudioHLS",
		"NativeFMP4Remux",
		"SignedMediaTickets",
		"ClientPGSExternal",
		"ClientASSExternal",
	} {
		if !got[field] {
			t.Errorf("capability %q = %v, want true", field, got[field])
		}
	}
}

func TestNativePlaybackTicketsIssueVerifyAndRejectInvalidPrefix(t *testing.T) {
	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	principal := identity.Principal{
		SessionID: "sess-tkt-1",
		User:      identity.User{ID: "user-42", Name: "bob"},
	}

	callIssue := func(payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/playback/tickets", bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), principalKey, principal))
		rec := httptest.NewRecorder()
		srv.issueNativePlaybackTicket(rec, req)
		return rec
	}

	// Valid video PathPrefix with explicit TTL
	rec := callIssue(`{"ItemId":"movie-99","PathPrefix":"/emby/Videos/movie-99/hls2/abc/","TtlSeconds":120}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid video ticket status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var resp nativePlaybackTicketResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal ticket response: %v", err)
	}
	if resp.Ticket == "" || resp.ItemID != "movie-99" || resp.PathPrefix != "/emby/Videos/movie-99/hls2/abc/" || resp.TTLSeconds != 120 {
		t.Fatalf("unexpected ticket response: %+v", resp)
	}
	claims, err := srv.mediaTickets.VerifyPath(resp.Ticket, "/emby/Videos/movie-99/hls2/abc/audio-0/seg0.m4s", baseTime)
	if err != nil {
		t.Fatalf("VerifyPath valid video ticket: %v", err)
	}
	if claims.SessionID != "sess-tkt-1" || claims.UserID != "user-42" || claims.ItemID != "movie-99" || claims.ExpiresUnix != resp.ExpiresUnix {
		t.Fatalf("verified claims mismatch: %+v", claims)
	}
	if _, err := srv.mediaTickets.VerifyPath(resp.Ticket, "/emby/Videos/movie-100/master.m3u8", baseTime); err == nil {
		t.Fatal("expected VerifyPath to reject mismatched item path")
	}

	// Valid image PathPrefix with default TTL
	imgRec := callIssue(`{"ItemId":"movie-99","PathPrefix":"/emby/Items/movie-99/Images/"}`)
	if imgRec.Code != http.StatusOK {
		t.Fatalf("valid image ticket status = %d, want 200 (body=%q)", imgRec.Code, imgRec.Body.String())
	}
	var imgResp nativePlaybackTicketResponse
	if err := json.Unmarshal(imgRec.Body.Bytes(), &imgResp); err != nil {
		t.Fatalf("unmarshal image ticket response: %v", err)
	}
	if _, err := srv.mediaTickets.VerifyPath(imgResp.Ticket, "/emby/Items/movie-99/Images/Primary", baseTime); err != nil {
		t.Fatalf("VerifyPath valid image ticket: %v", err)
	}

	// Invalid path prefixes & bad inputs -> 400
	badPayloads := []struct {
		name    string
		payload string
	}{
		{"wrong item in Videos prefix", `{"ItemId":"movie-99","PathPrefix":"/emby/Videos/movie-100/"}`},
		{"missing trailing slash on Videos prefix", `{"ItemId":"movie-99","PathPrefix":"/emby/Videos/movie-99"}`},
		{"non-image Items prefix", `{"ItemId":"movie-99","PathPrefix":"/emby/Items/movie-99/File"}`},
		{"admin API prefix", `{"ItemId":"movie-99","PathPrefix":"/admin/v1/users"}`},
		{"path traversal in prefix", `{"ItemId":"movie-99","PathPrefix":"/emby/Videos/movie-99/../movie-100/"}`},
		{"encoded traversal in prefix", `{"ItemId":"movie-99","PathPrefix":"/emby/Videos/movie-99/%2e%2e/movie-100/"}`},
		{"query string in prefix", `{"ItemId":"movie-99","PathPrefix":"/emby/Videos/movie-99/?api_key=x"}`},
		{"empty item id", `{"ItemId":"","PathPrefix":"/emby/Videos/movie-99/"}`},
		{"item id with slash", `{"ItemId":"movie/99","PathPrefix":"/emby/Videos/movie/99/"}`},
		{"TTL too large", `{"ItemId":"movie-99","PathPrefix":"/emby/Videos/movie-99/","TtlSeconds":3600}`},
		{"TTL negative", `{"ItemId":"movie-99","PathPrefix":"/emby/Videos/movie-99/","TtlSeconds":-5}`},
	}
	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			badRec := callIssue(tc.payload)
			if badRec.Code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400 (body=%q)", tc.name, badRec.Code, badRec.Body.String())
			}
		})
	}
}
