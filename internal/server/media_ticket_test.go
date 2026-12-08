package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/transcode"
)

func TestMediaTicketRoundTripAndTTLBounds(t *testing.T) {
	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	signer, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner: %v", err)
	}
	signer.now = func() time.Time { return baseTime }

	want := MediaTicketClaims{
		SessionID:  "sess-123",
		UserID:     "user-456",
		ItemID:     "item-789",
		PathPrefix: "/emby/Videos/item-789/",
	}

	// Minimum TTL (1s) and maximum TTL (30m) must succeed.
	for _, ttl := range []time.Duration{time.Second, 5 * time.Minute, 30 * time.Minute} {
		token, err := signer.Issue(want, ttl)
		if err != nil {
			t.Fatalf("Issue(ttl=%v): %v", ttl, err)
		}
		got, err := signer.Verify(token, baseTime)
		if err != nil {
			t.Fatalf("Verify(ttl=%v): %v", ttl, err)
		}
		if got.SessionID != want.SessionID || got.UserID != want.UserID ||
			got.ItemID != want.ItemID || got.PathPrefix != want.PathPrefix ||
			got.ExpiresUnix != baseTime.Add(ttl).Unix() {
			t.Fatalf("round-trip claims mismatch: got %+v, want %+v", got, want)
		}
	}

	// Out-of-bounds TTLs must be rejected.
	for _, badTTL := range []time.Duration{-time.Second, 0, 999 * time.Millisecond, 30*time.Minute + time.Second, time.Hour} {
		if _, err := signer.Issue(want, badTTL); !errors.Is(err, ErrMediaTicketInvalidTTL) {
			t.Fatalf("Issue(badTTL=%v): err = %v, want ErrMediaTicketInvalidTTL", badTTL, err)
		}
	}
}

func TestMediaTicketTamperAndKeyRotationRejection(t *testing.T) {
	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	signerA, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner A: %v", err)
	}
	signerA.now = func() time.Time { return baseTime }

	signerB, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner B: %v", err)
	}
	if bytes.Equal(signerA.key[:], signerB.key[:]) {
		t.Fatal("two CSPRNG signers generated identical keys")
	}

	token, err := signerA.Issue(MediaTicketClaims{
		SessionID:  "sess-1",
		UserID:     "user-1",
		ItemID:     "item-1",
		PathPrefix: "/emby/Videos/item-1/",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	// Process restart / new ephemeral key must reject old tickets immediately.
	if _, err := signerB.Verify(token, baseTime); !errors.Is(err, ErrMediaTicketInvalid) {
		t.Fatalf("Verify with rotated key: err = %v, want ErrMediaTicketInvalid", err)
	}

	payloadB64, sigB64, _ := strings.Cut(token, ".")

	// Flip a byte inside the payload (keeping valid base64url) while keeping the original MAC.
	rawPayload, _ := base64.RawURLEncoding.DecodeString(payloadB64)
	tamperedPayload := strings.Replace(string(rawPayload), "item-1", "item-2", 1)
	tamperedToken := base64.RawURLEncoding.EncodeToString([]byte(tamperedPayload)) + "." + sigB64
	if _, err := signerA.Verify(tamperedToken, baseTime); !errors.Is(err, ErrMediaTicketInvalid) {
		t.Fatalf("Verify tampered payload: err = %v, want ErrMediaTicketInvalid", err)
	}

	// Flip a single bit in the HMAC signature.
	rawSig, _ := base64.RawURLEncoding.DecodeString(sigB64)
	rawSig[len(rawSig)-1] ^= 0x01
	tamperedSigToken := payloadB64 + "." + base64.RawURLEncoding.EncodeToString(rawSig)
	if _, err := signerA.Verify(tamperedSigToken, baseTime); !errors.Is(err, ErrMediaTicketInvalid) {
		t.Fatalf("Verify tampered signature: err = %v, want ErrMediaTicketInvalid", err)
	}

	// Malformed tokens: missing dot, extra dot, truncated MAC, padded base64, empty.
	for _, malformed := range []string{
		"",
		payloadB64,
		"." + sigB64,
		payloadB64 + ".",
		token + ".extra",
		payloadB64 + "." + sigB64 + "=",
		payloadB64 + "." + base64.RawURLEncoding.EncodeToString(rawSig[:16]),
	} {
		if _, err := signerA.Verify(malformed, baseTime); !errors.Is(err, ErrMediaTicketInvalid) {
			t.Fatalf("Verify(%q): err = %v, want ErrMediaTicketInvalid", malformed, err)
		}
	}
}

func TestMediaTicketExpiryRejection(t *testing.T) {
	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	signer, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner: %v", err)
	}
	signer.now = func() time.Time { return baseTime }

	token, err := signer.Issue(MediaTicketClaims{
		SessionID:  "sess-1",
		UserID:     "user-1",
		ItemID:     "item-1",
		PathPrefix: "/emby/Videos/item-1/",
	}, 60*time.Second)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	// 1 second before expiry -> valid.
	if _, err := signer.Verify(token, baseTime.Add(59*time.Second)); err != nil {
		t.Fatalf("Verify at t+59s: unexpected err %v", err)
	}
	// Exactly at expiry -> expired.
	if _, err := signer.Verify(token, baseTime.Add(60*time.Second)); !errors.Is(err, ErrMediaTicketExpired) {
		t.Fatalf("Verify at t+60s: err = %v, want ErrMediaTicketExpired", err)
	}
	// After expiry -> expired.
	if _, err := signer.Verify(token, baseTime.Add(5*time.Minute)); !errors.Is(err, ErrMediaTicketExpired) {
		t.Fatalf("Verify at t+5m: err = %v, want ErrMediaTicketExpired", err)
	}
}

func TestMediaTicketExactPathPrefixMatching(t *testing.T) {
	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	signer, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner: %v", err)
	}
	signer.now = func() time.Time { return baseTime }

	videoToken, err := signer.Issue(MediaTicketClaims{
		SessionID:  "sess-1",
		UserID:     "user-1",
		ItemID:     "item-1",
		PathPrefix: "/emby/Videos/item-1/",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue video ticket: %v", err)
	}

	allowed := []string{
		"/emby/Videos/item-1/master.m3u8",
		"/emby/Videos/item-1/hls2/abc/video/seg0.m4s",
		"/emby/Videos/item-1/hls2/abc/audio-1/init.mp4",
	}
	for _, p := range allowed {
		if _, err := signer.VerifyPath(videoToken, p, baseTime); err != nil {
			t.Fatalf("VerifyPath(%q): unexpected error %v", p, err)
		}
	}

	denied := []string{
		"/emby/Videos/item-2/master.m3u8",
		"/emby/Videos/item-10/master.m3u8",
		"/emby/Videos/item-1/../item-2/master.m3u8",
		"/emby/Videos/item-1/%2e%2e/item-2/master.m3u8",
		"/emby/Videos/item-1//master.m3u8",
		"/emby/Items/item-1/Images/Primary",
		"/admin/v1/users",
		"",
	}
	for _, p := range denied {
		if _, err := signer.VerifyPath(videoToken, p, baseTime); !errors.Is(err, ErrMediaTicketPathDenied) {
			t.Fatalf("VerifyPath(%q): err = %v, want ErrMediaTicketPathDenied", p, err)
		}
	}

	// Non-trailing-slash PathPrefix must still enforce segment boundaries.
	exactToken, err := signer.Issue(MediaTicketClaims{
		SessionID:  "sess-1",
		UserID:     "user-1",
		ItemID:     "item-1",
		PathPrefix: "/emby/Items/item-1/Images/Primary",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue image ticket: %v", err)
	}
	if _, err := signer.VerifyPath(exactToken, "/emby/Items/item-1/Images/Primary", baseTime); err != nil {
		t.Fatalf("exact path match failed: %v", err)
	}
	if _, err := signer.VerifyPath(exactToken, "/emby/Items/item-1/Images/Primary/0", baseTime); err != nil {
		t.Fatalf("child path match failed: %v", err)
	}
	if _, err := signer.VerifyPath(exactToken, "/emby/Items/item-1/Images/PrimaryEvil", baseTime); !errors.Is(err, ErrMediaTicketPathDenied) {
		t.Fatalf("prefix confusion should be denied, got %v", err)
	}
}

func TestMediaTicketAuthAcrossMediaRoutes(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := baseTime
	signer, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner: %v", err)
	}
	signer.now = func() time.Time { return now }

	expectedPrincipal := identity.Principal{
		User:      identity.User{ID: "user-1", Policy: []byte(`{}`)},
		SessionID: "sess-1",
		Kind:      "emby",
		PeerIP:    "127.0.0.1",
		Client:    identity.Client{DeviceID: "dev-1"},
	}

	var sessionActive atomic.Bool
	sessionActive.Store(true)
	signer.resolveSession = func(_ context.Context, sessionID, userID, _ string) (identity.Principal, error) {
		if sessionActive.Load() && sessionID == expectedPrincipal.SessionID && userID == expectedPrincipal.User.ID {
			return expectedPrincipal, nil
		}
		return identity.Principal{}, identity.ErrUnauthorized
	}

	srv := &Server{
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		observability: newObservabilityRuntime(),
		mediaTickets:  signer,
	}

	mux := http.NewServeMux()
	okHandler := srv.requireEmbyOrMediaTicket(func(w http.ResponseWriter, r *http.Request) {
		p, ok := r.Context().Value(principalKey).(identity.Principal)
		if !ok || p.SessionID != expectedPrincipal.SessionID || p.User.ID != expectedPrincipal.User.ID {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if ta, ok := mediaTicketAuthFromContext(r.Context()); !ok || ta.token == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /emby/Videos/{Id}/master.m3u8", okHandler)
	mux.HandleFunc("GET /emby/Videos/{Id}/stream", okHandler)
	mux.HandleFunc("GET /emby/Videos/{Id}/{StreamFileName}", okHandler)
	mux.HandleFunc("GET /emby/Videos/{Id}/{MediaSourceId}/Subtitles/{Index}/{StartPositionTicks}/{SubtitleFileName}", okHandler)

	videoTicket, err := signer.Issue(MediaTicketClaims{
		SessionID:  expectedPrincipal.SessionID,
		UserID:     expectedPrincipal.User.ID,
		ItemID:     "item-1",
		PathPrefix: "/emby/Videos/item-1/",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue video ticket: %v", err)
	}

	routes := []string{
		"/emby/Videos/item-1/master.m3u8",
		"/emby/Videos/item-1/stream",
		"/emby/Videos/item-1/stream.mp4",
		"/emby/Videos/item-1/src-1/Subtitles/2/0/stream.vtt",
	}

	// 1. Valid ticket succeeds across Videos/HLS/DirectPlay/Subtitles routes.
	for _, path := range routes {
		req := httptest.NewRequest(http.MethodGet, path+"?"+MediaTicketQueryParam+"="+url.QueryEscape(videoTicket), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s with valid ticket status = %d, want 200", path, rec.Code)
		}
	}

	// 2. Wrong ItemID in ticket claims returns 401 even when PathPrefix matches.
	wrongItemTicket, err := signer.Issue(MediaTicketClaims{
		SessionID:  expectedPrincipal.SessionID,
		UserID:     expectedPrincipal.User.ID,
		ItemID:     "item-other",
		PathPrefix: "/emby/Videos/item-1/",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue wrong-item ticket: %v", err)
	}
	for _, path := range routes {
		req := httptest.NewRequest(http.MethodGet, path+"?"+MediaTicketQueryParam+"="+url.QueryEscape(wrongItemTicket), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s with wrong item ID status = %d, want 401", path, rec.Code)
		}
	}

	// 3. Wrong PathPrefix returns 401.
	narrowTicket, err := signer.Issue(MediaTicketClaims{
		SessionID:  expectedPrincipal.SessionID,
		UserID:     expectedPrincipal.User.ID,
		ItemID:     "item-1",
		PathPrefix: "/emby/Videos/item-1/hls2/",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue narrow ticket: %v", err)
	}
	for _, path := range routes {
		req := httptest.NewRequest(http.MethodGet, path+"?"+MediaTicketQueryParam+"="+url.QueryEscape(narrowTicket), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s with mismatched PathPrefix status = %d, want 401", path, rec.Code)
		}
	}

	// 4. Tampered signature returns 401 and never downgrades even when api_key is present.
	payloadB64, sigB64, _ := strings.Cut(videoTicket, ".")
	rawSig, _ := base64.RawURLEncoding.DecodeString(sigB64)
	rawSig[len(rawSig)-1] ^= 0x01
	tampered := payloadB64 + "." + base64.RawURLEncoding.EncodeToString(rawSig)
	for _, path := range routes {
		req := httptest.NewRequest(http.MethodGet, path+"?"+MediaTicketQueryParam+"="+url.QueryEscape(tampered)+"&api_key=some-token", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s with tampered ticket status = %d, want 401", path, rec.Code)
		}
	}

	// 5. Revoked/disabled session returns 401 across all general routes.
	sessionActive.Store(false)
	for _, path := range routes {
		req := httptest.NewRequest(http.MethodGet, path+"?"+MediaTicketQueryParam+"="+url.QueryEscape(videoTicket), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s with revoked session status = %d, want 401", path, rec.Code)
		}
	}

	// 6. Expired ticket returns 401 even after session becomes active again.
	sessionActive.Store(true)
	now = baseTime.Add(6 * time.Minute)
	for _, path := range routes {
		req := httptest.NewRequest(http.MethodGet, path+"?"+MediaTicketQueryParam+"="+url.QueryEscape(videoTicket), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s with expired ticket status = %d, want 401", path, rec.Code)
		}
	}

	// 7. Verify actual Server.Handler() route wiring for streams, subtitles, and HLS.
	now = baseTime
	realMux := srv.Handler()
	realRoutes := []string{
		"/emby/Videos/item-1/master.m3u8",
		"/emby/Videos/item-1/main.m3u8",
		"/emby/Videos/item-1/stream",
		"/emby/Videos/item-1/stream.mp4",
		"/emby/Videos/item-1/src-1/Subtitles/2/stream.vtt",
		"/emby/Videos/item-1/src-1/Subtitles/2/0/stream.vtt",
	}
	sessionActive.Store(false)
	for _, path := range realRoutes {
		for label, rawQuery := range map[string]string{
			"revoked":      MediaTicketQueryParam + "=" + url.QueryEscape(videoTicket),
			"wrong_item":   MediaTicketQueryParam + "=" + url.QueryEscape(wrongItemTicket),
			"wrong_prefix": MediaTicketQueryParam + "=" + url.QueryEscape(narrowTicket),
			"tampered":     MediaTicketQueryParam + "=" + url.QueryEscape(tampered) + "&api_key=ignored-token",
		} {
			req := httptest.NewRequest(http.MethodGet, path+"?"+rawQuery, nil)
			rec := httptest.NewRecorder()
			realMux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("Server.Handler() GET %s (%s) status = %d, want 401", path, label, rec.Code)
			}
		}
	}
}

func TestHLSURLAuthPropagationAndManifestRewrite(t *testing.T) {
	session := &hlsSession{
		id: "sess-abc",
		key: hlsKey{
			scope: transcode.Scope{
				ItemID:        "item-1",
				SourceID:      "src-1",
				PlaySessionID: "play-1",
				DeviceID:      "dev-1",
			},
		},
	}

	ticketURL := hlsSessionURL(session, "Videos", "main.m3u8", hlsMediaTicketTokenPrefix+"tok.sig", 0)
	if strings.Contains(ticketURL, "api_key=") {
		t.Fatalf("hlsSessionURL leaked api_key for media ticket: %s", ticketURL)
	}
	if !strings.Contains(ticketURL, MediaTicketQueryParam+"=tok.sig") {
		t.Fatalf("hlsSessionURL missing goby_ticket: %s", ticketURL)
	}

	embyURL := hlsSessionURL(session, "Videos", "main.m3u8", "emby-token", 0)
	if !strings.Contains(embyURL, "api_key=emby-token") || strings.Contains(embyURL, MediaTicketQueryParam+"=") {
		t.Fatalf("hlsSessionURL broke standard api_key URL: %s", embyURL)
	}

	nativeQuery := hlsNativeRemuxQuery(session, hlsMediaTicketTokenPrefix+"tok.sig", 0)
	if strings.Contains(nativeQuery, "api_key=") || !strings.Contains(nativeQuery, MediaTicketQueryParam+"=tok.sig") {
		t.Fatalf("hlsNativeRemuxQuery mismatch for media ticket: %s", nativeQuery)
	}

	manifest := "#EXTM3U\n#EXT-X-MAP:URI=\"/emby/Videos/item-1/hls2/sess-abc/init.mp4?DeviceId=dev-1&api_key=\"\n#EXTINF:4.0,\n/emby/Videos/item-1/hls2/sess-abc/segment-000000.m4s?DeviceId=dev-1&api_key=&GobyHlsProducerId=p1\n"
	rewritten := string(rewriteEmptyAPIKeyToMediaTicket([]byte(manifest), "tok.sig"))
	if strings.Contains(rewritten, "api_key=") {
		t.Fatalf("rewriteEmptyAPIKeyToMediaTicket left api_key= behind:\n%s", rewritten)
	}
	if strings.Count(rewritten, MediaTicketQueryParam+"=tok.sig") != 2 {
		t.Fatalf("rewriteEmptyAPIKeyToMediaTicket expected 2 ticket occurrences:\n%s", rewritten)
	}
}

func TestMediaTicketVerifiedCacheExpiryAndFastPath(t *testing.T) {
	signer, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner: %v", err)
	}
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	signer.now = func() time.Time { return baseTime }

	tok, err := signer.Issue(MediaTicketClaims{
		SessionID:  "sess-cache",
		UserID:     "user-cache",
		ItemID:     "item-cache",
		PathPrefix: "/emby/Videos/item-cache/",
	}, 60*time.Second)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	// First Verify populates verified cache; second Verify hits cache.
	c1, err := signer.VerifyPath(tok, "/emby/Videos/item-cache/hls2/p1/multiaudio/video/seg0.m4s", baseTime)
	if err != nil {
		t.Fatalf("cold VerifyPath: %v", err)
	}
	c2, err := signer.VerifyPath(tok, "/emby/Videos/item-cache/hls2/p1/multiaudio/audio-1/seg0.m4s", baseTime.Add(30*time.Second))
	if err != nil || c1 != c2 {
		t.Fatalf("warm VerifyPath = (%+v, %v), want %+v", c2, err, c1)
	}

	// Cached token still strictly rejects mismatched paths and traversal segments.
	for _, bad := range []string{
		"/emby/Videos/item-other/seg0.m4s",
		"/emby/Videos/item-cache/../item-other/seg0.m4s",
		"/emby/Videos/item-cache/%2e%2e/secret",
		"/emby/Videos/item-cache//seg0.m4s",
	} {
		if _, err := signer.VerifyPath(tok, bad, baseTime.Add(30*time.Second)); !errors.Is(err, ErrMediaTicketPathDenied) {
			t.Fatalf("VerifyPath(%q) = %v, want ErrMediaTicketPathDenied", bad, err)
		}
	}

	// Cached token still strictly expires at ExpiresUnix and evicts itself.
	if _, err := signer.VerifyPath(tok, "/emby/Videos/item-cache/seg0.m4s", baseTime.Add(60*time.Second)); !errors.Is(err, ErrMediaTicketExpired) {
		t.Fatalf("expired cached VerifyPath = %v, want ErrMediaTicketExpired", err)
	}
	if _, stillCached := signer.verifiedCache.get(tok); stillCached {
		t.Fatal("expired ticket remained in verifiedCache")
	}

	// Query fast path handles duplicates, semicolons, and case-insensitive names identically.
	for _, tc := range []struct {
		raw     string
		token   string
		present bool
		valid   bool
	}{
		{"goby_ticket=abc.def&DeviceId=d1", "abc.def", true, true},
		{"DeviceId=d1&GOBY_TICKET=abc.def", "abc.def", true, true},
		{"goby_ticket=a.b&goby_ticket=c.d", "", true, false},
		{"goby_ticket=", "", true, false},
		{"DeviceId=d1", "", false, false},
		{"goby_ticket=a.b;DeviceId=d1", "", true, false},
	} {
		req := httptest.NewRequest(http.MethodGet, "/emby/Videos/item-cache/seg0.m4s?"+tc.raw, nil)
		gotTok, gotPres, gotVal := extractMediaTicketQueryParam(req)
		if gotTok != tc.token || gotPres != tc.present || gotVal != tc.valid {
			t.Fatalf("extract(%q) = (%q, %v, %v), want (%q, %v, %v)", tc.raw, gotTok, gotPres, gotVal, tc.token, tc.present, tc.valid)
		}
	}
}

func TestMediaTicketSharedSecretMultiReplicaVerification(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	sharedSecret := []byte(strings.Repeat("replica-secret-0123456789abcdef!", 2))

	// Empty secret falls back to distinct ephemeral CSPRNG keys.
	ephemeralA, err := newMediaTicketSignerWithSecret(nil)
	if err != nil {
		t.Fatalf("newMediaTicketSignerWithSecret(nil): %v", err)
	}
	ephemeralB, err := newMediaTicketSignerWithSecret([]byte{})
	if err != nil {
		t.Fatalf("newMediaTicketSignerWithSecret(empty): %v", err)
	}
	if bytes.Equal(ephemeralA.key[:], ephemeralB.key[:]) {
		t.Fatal("empty secrets should generate distinct ephemeral CSPRNG keys")
	}

	// Secrets shorter than 32 bytes are rejected explicitly.
	for _, short := range [][]byte{[]byte("x"), []byte(strings.Repeat("s", 31))} {
		if _, err := newMediaTicketSignerWithSecret(short); !errors.Is(err, ErrMediaTicketSecretTooShort) {
			t.Fatalf("newMediaTicketSignerWithSecret(len=%d) err = %v, want ErrMediaTicketSecretTooShort", len(short), err)
		}
	}

	// Two independent replicas sharing GOBY_MEDIA_TICKET_SECRET verify each other's tickets.
	controlSigner, err := newMediaTicketSignerWithSecret(sharedSecret)
	if err != nil {
		t.Fatalf("control signer: %v", err)
	}
	controlSigner.now = func() time.Time { return baseTime }

	dataPlaneSigner, err := newMediaTicketSignerWithSecret(sharedSecret)
	if err != nil {
		t.Fatalf("dataplane signer: %v", err)
	}
	dataPlaneSigner.now = func() time.Time { return baseTime }

	if !bytes.Equal(controlSigner.key[:], dataPlaneSigner.key[:]) {
		t.Fatal("replicas with identical shared secret derived different keys")
	}
	// Derived key must use SHA-256 domain separation rather than raw secret bytes.
	if bytes.Equal(controlSigner.key[:], sharedSecret[:mediaTicketKeyBytes]) {
		t.Fatal("derived signing key must not equal raw secret prefix")
	}

	claims := MediaTicketClaims{
		SessionID:  "sess-multi",
		UserID:     "user-multi",
		ItemID:     "item-multi",
		PathPrefix: "/emby/Videos/item-multi/",
	}
	tokenFromControl, err := controlSigner.Issue(claims, 5*time.Minute)
	if err != nil {
		t.Fatalf("control Issue: %v", err)
	}
	got, err := dataPlaneSigner.VerifyPath(tokenFromControl, "/emby/Videos/item-multi/hls2/s1/seg0.m4s", baseTime.Add(time.Minute))
	if err != nil {
		t.Fatalf("dataplane VerifyPath(tokenFromControl): %v", err)
	}
	if got.SessionID != claims.SessionID || got.UserID != claims.UserID || got.ItemID != claims.ItemID {
		t.Fatalf("verified claims mismatch: got %+v, want %+v", got, claims)
	}

	// A replica configured with a different secret must reject the ticket.
	otherSecret := []byte(strings.Repeat("different-secret-0123456789abcd!", 2))
	mismatchedSigner, err := newMediaTicketSignerWithSecret(otherSecret)
	if err != nil {
		t.Fatalf("mismatched signer: %v", err)
	}
	if _, err := mismatchedSigner.VerifyPath(tokenFromControl, "/emby/Videos/item-multi/hls2/s1/seg0.m4s", baseTime); !errors.Is(err, ErrMediaTicketInvalid) {
		t.Fatalf("mismatched secret VerifyPath err = %v, want ErrMediaTicketInvalid", err)
	}
}
