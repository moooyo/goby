package ticket

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultBlobTTL is the default capability ticket lifetime for per-object
	// blob and image delivery (2 hours).
	DefaultBlobTTL = 2 * time.Hour

	// DefaultBlobBucket is the time quantization bucket (1 hour) used to align
	// per-object blob ticket expiries so repeated catalog responses within the
	// same bucket emit identical signed URLs for browser immutable caching.
	DefaultBlobBucket = time.Hour

	blobTokenVersion = "b1"
	blobPrefixLen    = 8
	blobMACLen       = 16 // 128-bit truncated HMAC-SHA256
	blobMACB64Len    = 22 // base64.RawURLEncoding.EncodedLen(16)
	maxBlobKeyLen    = 256

	// BlobScopeRaw binds a blob ticket exclusively to raw custom /media/v1/blobs/{key}
	// delivery, preventing replay of thumbnail /images/ or derived-blob tickets.
	BlobScopeRaw = "raw"

	// BlobScopeDerived binds a blob ticket exclusively to raw derived
	// /media/v1/blobs/{key}?store=derived delivery (extracted subtitles and embedded fonts).
	BlobScopeDerived = "derived"
)

// ImageBlobScope builds the canonical scope string binding a blob ticket to a
// quantized /media/v1/images/{key} transform request.
func ImageBlobScope(qW, qH, qQ int, explicitFormat string) string {
	var buf [64]byte
	out := append(buf[:0], "img:"...)
	out = strconv.AppendInt(out, int64(qW), 10)
	out = append(out, 'x')
	out = strconv.AppendInt(out, int64(qH), 10)
	out = append(out, ':')
	out = strconv.AppendInt(out, int64(qQ), 10)
	if f := strings.ToLower(strings.TrimSpace(explicitFormat)); f != "" {
		out = append(out, ':')
		out = append(out, f...)
	}
	return string(out)
}

// BlobClaims defines the compact, per-object capability payload signed into a
// b1 blob/image ticket. Unlike prefix-scoped playback tickets, a blob ticket is
// cryptographically bound to a single content-addressed BlobKey, monotonic
// AuthGen, and optional endpoint/transform Scope.
type BlobClaims struct {
	UserID        int64
	SessionID     int64
	PolicyVersion int32
	AuthGen       int64
	BlobKey       string
	Scope         string
	KeyEpoch      uint32
	ExpiresUnix   int64
}

// ToRevocationClaims projects BlobClaims onto Claims so RevocationChecker
// (e.g. *identity.RevocationCache) evaluates user/session/policy/auth_gen
// revocation with zero database round trips.
func (c BlobClaims) ToRevocationClaims() Claims {
	return Claims{
		UserID:        c.UserID,
		SessionID:     c.SessionID,
		PolicyVersion: c.PolicyVersion,
		AuthGen:       c.AuthGen,
		KeyEpoch:      c.KeyEpoch,
		ExpiresUnix:   c.ExpiresUnix,
	}
}

// BucketedExpiry aligns now+ttl upward to the next multiple of bucket so
// repeated URL signing within the same time bucket emits identical expiry
// timestamps (and therefore identical signed URLs) for browser immutable cache
// hit rates.
func BucketedExpiry(now time.Time, ttl time.Duration, bucket time.Duration) time.Time {
	target := now.UTC().Add(ttl)
	if bucket <= 0 {
		return target
	}
	bucketSec := int64(bucket / time.Second)
	if bucketSec <= 0 {
		return target
	}
	unix := target.Unix()
	if rem := unix % bucketSec; rem != 0 {
		if rem > 0 {
			unix += bucketSec - rem
		} else {
			unix -= rem
		}
	}
	return time.Unix(unix, 0).UTC()
}

// SignBlob mints a compact, zero-JSON, per-object capability ticket bound to
// claims.BlobKey, claims.AuthGen, and claims.Scope in the form:
//
//	b1.<epoch>.<userID>.<sessionID>.<policyVer>.<authGen>.<expUnix>.<blobPrefix8>.<mac22>
func (s *Signer) SignBlob(claims BlobClaims, now time.Time, ttl time.Duration) (token string, expiresUnix int64, err error) {
	if claims.UserID <= 0 || claims.SessionID < 0 || claims.PolicyVersion < 0 || claims.AuthGen < 0 {
		return "", 0, ErrInvalidTicket
	}
	if s.requireAuthGen.Load() && claims.AuthGen <= 0 {
		return "", 0, ErrMissingAuthGen
	}
	if !isValidBlobKey(claims.BlobKey) {
		return "", 0, ErrInvalidTicket
	}
	if ttl <= 0 {
		ttl = DefaultBlobTTL
	}
	if ttl > MaxTTL {
		ttl = MaxTTL
	}

	s.mu.RLock()
	epoch := s.activeEpoch
	secret := s.keys[epoch]
	s.mu.RUnlock()
	if len(secret) < minSecretLen {
		return "", 0, ErrWeakSecret
	}

	expiresUnix = now.UTC().Add(ttl).Unix()
	mac := computeBlobMAC(secret, epoch, claims.UserID, claims.SessionID, claims.PolicyVersion, claims.AuthGen, claims.BlobKey, claims.Scope, expiresUnix)

	var b64MAC [blobMACB64Len]byte
	base64.RawURLEncoding.Encode(b64MAC[:], mac[:])

	prefix := blobKeyPrefix(claims.BlobKey)

	var tokBuf [160]byte
	out := tokBuf[:0]
	out = append(out, blobTokenVersion...)
	out = append(out, '.')
	out = strconv.AppendUint(out, uint64(epoch), 10)
	out = append(out, '.')
	out = strconv.AppendInt(out, claims.UserID, 10)
	out = append(out, '.')
	out = strconv.AppendInt(out, claims.SessionID, 10)
	out = append(out, '.')
	out = strconv.AppendInt(out, int64(claims.PolicyVersion), 10)
	out = append(out, '.')
	out = strconv.AppendInt(out, claims.AuthGen, 10)
	out = append(out, '.')
	out = strconv.AppendInt(out, expiresUnix, 10)
	out = append(out, '.')
	out = append(out, prefix...)
	out = append(out, '.')
	out = append(out, b64MAC[:]...)

	return string(out), expiresUnix, nil
}

// VerifyBlob validates the format, key epoch, expiry, object scope, and
// constant-time 128-bit HMAC of a b1 per-object blob ticket against
// expectedBlobKey with an empty endpoint scope.
func (s *Signer) VerifyBlob(token string, expectedBlobKey string, now time.Time) (BlobClaims, error) {
	return s.VerifyBlobScoped(token, expectedBlobKey, "", now)
}

// VerifyBlobScoped validates a b1 per-object blob ticket against both
// expectedBlobKey and expectedScope (e.g. BlobScopeRaw or ImageBlobScope).
// Presenting a valid ticket for blob A against blob B returns ErrScopeMismatch.
func (s *Signer) VerifyBlobScoped(token string, expectedBlobKey string, expectedScope string, now time.Time) (BlobClaims, error) {
	if !isValidBlobKey(expectedBlobKey) {
		return BlobClaims{}, ErrInvalidTicket
	}
	parsed, blobPrefix, sigBytes, err := parseBlobTokenParts(token)
	if err != nil {
		return BlobClaims{}, err
	}
	if s.requireAuthGen.Load() && parsed.AuthGen <= 0 {
		return BlobClaims{}, ErrMissingAuthGen
	}

	s.mu.RLock()
	secret, ok := s.keys[parsed.KeyEpoch]
	s.mu.RUnlock()
	if !ok {
		return BlobClaims{}, ErrUnknownEpoch
	}

	if now.UTC().Unix() >= parsed.ExpiresUnix {
		return BlobClaims{}, ErrExpiredTicket
	}

	if blobPrefix != blobKeyPrefix(expectedBlobKey) {
		return BlobClaims{}, ErrScopeMismatch
	}

	expectedMAC := computeBlobMAC(secret, parsed.KeyEpoch, parsed.UserID, parsed.SessionID, parsed.PolicyVersion, parsed.AuthGen, expectedBlobKey, expectedScope, parsed.ExpiresUnix)
	if !hmac.Equal(sigBytes[:], expectedMAC[:]) {
		return BlobClaims{}, ErrInvalidTicket
	}

	parsed.BlobKey = expectedBlobKey
	parsed.Scope = expectedScope
	return parsed, nil
}

func parseBlobTokenParts(token string) (claims BlobClaims, blobPrefix string, sig [blobMACLen]byte, err error) {
	rest, ok := strings.CutPrefix(token, blobTokenVersion+".")
	if !ok {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}

	epochStr, rest, ok := strings.Cut(rest, ".")
	if !ok {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	userStr, rest, ok := strings.Cut(rest, ".")
	if !ok {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	sessStr, rest, ok := strings.Cut(rest, ".")
	if !ok {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	polStr, rest, ok := strings.Cut(rest, ".")
	if !ok {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	authGenStr, rest, ok := strings.Cut(rest, ".")
	if !ok {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	expStr, rest, ok := strings.Cut(rest, ".")
	if !ok {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	prefixStr, macStr, ok := strings.Cut(rest, ".")
	if !ok || strings.IndexByte(macStr, '.') >= 0 {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}

	epoch64, err := strconv.ParseUint(epochStr, 10, 32)
	if err != nil || epoch64 == 0 {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	userID, err := strconv.ParseInt(userStr, 10, 64)
	if err != nil || userID <= 0 {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	sessionID, err := strconv.ParseInt(sessStr, 10, 64)
	if err != nil || sessionID < 0 {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	policy64, err := strconv.ParseInt(polStr, 10, 32)
	if err != nil || policy64 < 0 {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	authGen, err := strconv.ParseInt(authGenStr, 10, 64)
	if err != nil || authGen < 0 {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	expUnix, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || expUnix <= 0 {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	if len(prefixStr) == 0 || len(prefixStr) > blobPrefixLen {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	if len(macStr) != blobMACB64Len {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}

	var decoded [blobMACLen + 2]byte
	n, err := base64.RawURLEncoding.Strict().Decode(decoded[:], []byte(macStr))
	if err != nil || n != blobMACLen {
		return BlobClaims{}, "", sig, ErrInvalidTicket
	}
	copy(sig[:], decoded[:blobMACLen])

	return BlobClaims{
		UserID:        userID,
		SessionID:     sessionID,
		PolicyVersion: int32(policy64),
		AuthGen:       authGen,
		KeyEpoch:      uint32(epoch64),
		ExpiresUnix:   expUnix,
	}, prefixStr, sig, nil
}

func computeBlobMAC(secret []byte, epoch uint32, userID, sessionID int64, policyVer int32, authGen int64, blobKey, scope string, expUnix int64) [blobMACLen]byte {
	var msgBuf [320]byte
	msg := msgBuf[:0]
	msg = append(msg, "goby-blob-v2\x00"...)
	msg = strconv.AppendUint(msg, uint64(epoch), 10)
	msg = append(msg, '|')
	msg = strconv.AppendInt(msg, userID, 10)
	msg = append(msg, '|')
	msg = strconv.AppendInt(msg, sessionID, 10)
	msg = append(msg, '|')
	msg = strconv.AppendInt(msg, int64(policyVer), 10)
	msg = append(msg, '|')
	msg = strconv.AppendInt(msg, authGen, 10)
	msg = append(msg, '|')
	msg = append(msg, scope...)
	msg = append(msg, '|')
	msg = append(msg, blobKey...)
	msg = append(msg, '|')
	msg = strconv.AppendInt(msg, expUnix, 10)

	h := hmac.New(sha256.New, secret)
	_, _ = h.Write(msg)
	var full [sha256.Size]byte
	h.Sum(full[:0])

	var out [blobMACLen]byte
	copy(out[:], full[:blobMACLen])
	return out
}

func blobKeyPrefix(key string) string {
	if len(key) <= blobPrefixLen {
		return key
	}
	return key[:blobPrefixLen]
}

func isValidBlobKey(key string) bool {
	if key == "" || len(key) > maxBlobKeyLen {
		return false
	}
	if strings.Contains(key, "..") {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
		switch c {
		case '/', '\\', '.', '|', '?', '#':
			return false
		}
	}
	return true
}
