package ticket_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
)

func testSHA256(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func TestBlobTicketSignVerifyAndCrossObjectRejection(t *testing.T) {
	ring, err := ticket.ParseKeyRing("", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	now := time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC)
	blobA := testSHA256("poster-item-1")
	blobB := testSHA256("poster-item-2")

	tok, expUnix, err := signer.SignBlob(ticket.BlobClaims{
		UserID:        42,
		SessionID:     99,
		PolicyVersion: 3,
		BlobKey:       blobA,
	}, now, 2*time.Hour)
	if err != nil {
		t.Fatalf("SignBlob: %v", err)
	}
	if !strings.HasPrefix(tok, "b1.1.42.99.3.") {
		t.Fatalf("unexpected token format: %q", tok)
	}
	if expUnix != now.Add(2*time.Hour).Unix() {
		t.Fatalf("expUnix = %d, want %d", expUnix, now.Add(2*time.Hour).Unix())
	}

	// Exact blob verification succeeds.
	got, err := signer.VerifyBlob(tok, blobA, now.Add(30*time.Minute))
	if err != nil {
		t.Fatalf("VerifyBlob(blobA): %v", err)
	}
	if got.UserID != 42 || got.SessionID != 99 || got.PolicyVersion != 3 || got.BlobKey != blobA || got.KeyEpoch != 1 {
		t.Fatalf("unexpected claims: %+v", got)
	}

	// Revocation projection preserves all revocation fields.
	rev := got.ToRevocationClaims()
	if rev.UserID != 42 || rev.SessionID != 99 || rev.PolicyVersion != 3 || rev.KeyEpoch != 1 || rev.ExpiresUnix != expUnix {
		t.Fatalf("unexpected revocation claims: %+v", rev)
	}

	// Replaying blobA's ticket on blobB MUST return ErrScopeMismatch.
	if _, err := signer.VerifyBlob(tok, blobB, now.Add(30*time.Minute)); !errors.Is(err, ticket.ErrScopeMismatch) {
		t.Fatalf("VerifyBlob(blobB) err = %v, want ErrScopeMismatch", err)
	}

	// Same 8-char prefix collision still fails cryptographic full-key HMAC check.
	collidingKey := blobA[:8] + blobB[8:]
	if _, err := signer.VerifyBlob(tok, collidingKey, now.Add(30*time.Minute)); !errors.Is(err, ticket.ErrInvalidTicket) {
		t.Fatalf("VerifyBlob(prefix-collision) err = %v, want ErrInvalidTicket", err)
	}

	// Tampered MAC fails with ErrInvalidTicket.
	tampered := tok[:len(tok)-1]
	if tok[len(tok)-1] == 'A' {
		tampered += "B"
	} else {
		tampered += "A"
	}
	if _, err := signer.VerifyBlob(tampered, blobA, now.Add(30*time.Minute)); !errors.Is(err, ticket.ErrInvalidTicket) {
		t.Fatalf("VerifyBlob(tampered) err = %v, want ErrInvalidTicket", err)
	}

	// Expiry is strictly enforced.
	if _, err := signer.VerifyBlob(tok, blobA, now.Add(2*time.Hour)); !errors.Is(err, ticket.ErrExpiredTicket) {
		t.Fatalf("VerifyBlob(expired) err = %v, want ErrExpiredTicket", err)
	}

	// Legacy JSON prefix tickets are rejected by VerifyBlob.
	assetTok, _, err := signer.Sign(ticket.Claims{
		UserID:        42,
		SessionID:     99,
		AssetID:       1,
		AllowedPrefix: "/media/v1/blobs/",
	}, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := signer.VerifyBlob(assetTok, blobA, now); !errors.Is(err, ticket.ErrInvalidTicket) {
		t.Fatalf("VerifyBlob(legacy JSON ticket) err = %v, want ErrInvalidTicket", err)
	}
}

func TestBlobTicketValidationAndKeyRotation(t *testing.T) {
	ring1, err := ticket.ParseKeyRing("1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "")
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring1)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Invalid inputs rejected on sign.
	badKeys := []string{"", "a/b", "../secret", "a.b", "key\x00null", "a|b", "key?x=1"}
	for _, k := range badKeys {
		if _, _, err := signer.SignBlob(ticket.BlobClaims{UserID: 1, BlobKey: k}, now, time.Hour); !errors.Is(err, ticket.ErrInvalidTicket) {
			t.Fatalf("SignBlob(%q) err = %v, want ErrInvalidTicket", k, err)
		}
	}
	if _, _, err := signer.SignBlob(ticket.BlobClaims{UserID: 0, BlobKey: testSHA256("x")}, now, time.Hour); !errors.Is(err, ticket.ErrInvalidTicket) {
		t.Fatalf("SignBlob(userID=0) err = %v, want ErrInvalidTicket", err)
	}

	// Sign with epoch 1, rotate to epoch 2 keeping epoch 1, then retire epoch 1.
	key := testSHA256("rotated-blob")
	tok1, _, err := signer.SignBlob(ticket.BlobClaims{UserID: 7, SessionID: 3, BlobKey: key}, now, time.Hour)
	if err != nil {
		t.Fatalf("SignBlob(epoch1): %v", err)
	}

	ring2, err := ticket.ParseKeyRing("2:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb,1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "")
	if err != nil {
		t.Fatalf("ParseKeyRing(ring2): %v", err)
	}
	if err := signer.Rotate(ring2); err != nil {
		t.Fatalf("Rotate(ring2): %v", err)
	}
	if _, err := signer.VerifyBlob(tok1, key, now.Add(5*time.Minute)); err != nil {
		t.Fatalf("VerifyBlob(epoch1 after dual-epoch rotate): %v", err)
	}

	tok2, _, err := signer.SignBlob(ticket.BlobClaims{UserID: 7, SessionID: 3, BlobKey: key}, now, time.Hour)
	if err != nil {
		t.Fatalf("SignBlob(epoch2): %v", err)
	}
	if !strings.HasPrefix(tok2, "b1.2.") {
		t.Fatalf("expected epoch 2 prefix, got %q", tok2)
	}

	ring3, err := ticket.ParseKeyRing("2:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "")
	if err != nil {
		t.Fatalf("ParseKeyRing(ring3): %v", err)
	}
	if err := signer.Rotate(ring3); err != nil {
		t.Fatalf("Rotate(ring3): %v", err)
	}
	if _, err := signer.VerifyBlob(tok1, key, now.Add(5*time.Minute)); !errors.Is(err, ticket.ErrUnknownEpoch) {
		t.Fatalf("VerifyBlob(retired epoch1) err = %v, want ErrUnknownEpoch", err)
	}
	if _, err := signer.VerifyBlob(tok2, key, now.Add(5*time.Minute)); err != nil {
		t.Fatalf("VerifyBlob(epoch2): %v", err)
	}
}

func TestBucketedExpiryStability(t *testing.T) {
	t1 := time.Date(2026, 6, 1, 10, 5, 12, 500_000_000, time.UTC)
	t2 := time.Date(2026, 6, 1, 10, 59, 59, 0, time.UTC)
	t3 := time.Date(2026, 6, 1, 11, 0, 1, 0, time.UTC)

	e1 := ticket.BucketedExpiry(t1, 2*time.Hour, time.Hour)
	e2 := ticket.BucketedExpiry(t2, 2*time.Hour, time.Hour)
	e3 := ticket.BucketedExpiry(t3, 2*time.Hour, time.Hour)

	want1 := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
	want3 := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
	if !e1.Equal(want1) || !e2.Equal(want1) {
		t.Fatalf("expected both t1 and t2 to align to %v, got e1=%v e2=%v", want1, e1, e2)
	}
	if !e3.Equal(want3) {
		t.Fatalf("expected t3 to align to %v, got %v", want3, e3)
	}
}

func TestBlobTicketAuthGenAndScopeBinding(t *testing.T) {
	ring, err := ticket.ParseKeyRing("", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	key := testSHA256("poster-1")
	imgScope := ticket.ImageBlobScope(480, 0, 85, "")

	tok, _, err := signer.SignBlob(ticket.BlobClaims{
		UserID:        9,
		SessionID:     19,
		PolicyVersion: 2,
		AuthGen:       7,
		BlobKey:       key,
		Scope:         imgScope,
	}, now, time.Hour)
	if err != nil {
		t.Fatalf("SignBlob: %v", err)
	}

	got, err := signer.VerifyBlobScoped(tok, key, imgScope, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("VerifyBlobScoped(match): %v", err)
	}
	if got.AuthGen != 7 {
		t.Fatalf("AuthGen = %d, want 7", got.AuthGen)
	}
	if got.ToRevocationClaims().AuthGen != 7 {
		t.Fatalf("ToRevocationClaims().AuthGen = %d, want 7", got.ToRevocationClaims().AuthGen)
	}

	// Replaying an image ticket against raw blob delivery or tampered dimensions MUST fail.
	if _, err := signer.VerifyBlobScoped(tok, key, ticket.BlobScopeRaw, now.Add(time.Minute)); !errors.Is(err, ticket.ErrInvalidTicket) {
		t.Fatalf("VerifyBlobScoped(raw) err = %v, want ErrInvalidTicket", err)
	}
	if _, err := signer.VerifyBlobScoped(tok, key, ticket.ImageBlobScope(1920, 0, 95, ""), now.Add(time.Minute)); !errors.Is(err, ticket.ErrInvalidTicket) {
		t.Fatalf("VerifyBlobScoped(tampered dims) err = %v, want ErrInvalidTicket", err)
	}

	// Mint a legacy zero-AuthGen b1 ticket before enabling strict AuthGen mode.
	legacyTok, _, err := signer.SignBlob(ticket.BlobClaims{
		UserID:        9,
		SessionID:     19,
		PolicyVersion: 2,
		AuthGen:       0,
		BlobKey:       key,
		Scope:         imgScope,
	}, now, time.Hour)
	if err != nil {
		t.Fatalf("SignBlob(legacy): %v", err)
	}
	if _, err := signer.VerifyBlobScoped(legacyTok, key, imgScope, now.Add(time.Minute)); err != nil {
		t.Fatalf("VerifyBlobScoped(legacy before strict): %v", err)
	}

	// Strict AuthGen mode rejects zero AuthGen on both SignBlob and VerifyBlobScoped.
	signer.SetRequireAuthGen(true)
	if _, _, err := signer.SignBlob(ticket.BlobClaims{
		UserID:  9,
		AuthGen: 0,
		BlobKey: key,
		Scope:   imgScope,
	}, now, time.Hour); !errors.Is(err, ticket.ErrMissingAuthGen) {
		t.Fatalf("SignBlob(zero auth_gen under strict) = %v, want ErrMissingAuthGen", err)
	}
	if _, err := signer.VerifyBlobScoped(legacyTok, key, imgScope, now.Add(time.Minute)); !errors.Is(err, ticket.ErrMissingAuthGen) {
		t.Fatalf("VerifyBlobScoped(legacy under strict) = %v, want ErrMissingAuthGen", err)
	}
	if _, err := signer.VerifyBlobScoped(tok, key, imgScope, now.Add(time.Minute)); err != nil {
		t.Fatalf("VerifyBlobScoped(non-zero auth_gen under strict) = %v, want nil", err)
	}
}
