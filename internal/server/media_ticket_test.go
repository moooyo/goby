package server

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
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
