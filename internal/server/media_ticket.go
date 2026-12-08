package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

const (
	mediaTicketKeyBytes    = 32
	mediaTicketMinTTL      = time.Second
	mediaTicketMaxTTL      = 30 * time.Minute
	mediaTicketDefaultTTL  = 10 * time.Minute
	mediaTicketMaxTokenLen = 4096
)

var (
	ErrMediaTicketInvalid      = errors.New("invalid media ticket")
	ErrMediaTicketExpired      = errors.New("expired media ticket")
	ErrMediaTicketPathDenied   = errors.New("media ticket path prefix mismatch")
	ErrMediaTicketInvalidTTL   = errors.New("media ticket TTL must be between 1s and 30m")
	ErrMediaTicketInvalidClaim = errors.New("invalid media ticket claims")
)

// MediaTicketClaims are the authenticated, path-scoped claims encoded inside a
// stateless ephemeral HMAC-SHA256 signed media ticket.
type MediaTicketClaims struct {
	SessionID   string `json:"sid"`
	UserID      string `json:"uid"`
	ItemID      string `json:"iid"`
	PathPrefix  string `json:"pfx"`
	ExpiresUnix int64  `json:"exp"`
}

// mediaTicketSigner signs and verifies stateless ephemeral media tickets using
// an in-memory 32-byte CSPRNG process key. Keys are never persisted to the
// database, so server restarts or generation switches automatically invalidate
// all previously issued tickets.
type mediaTicketSigner struct {
	key [mediaTicketKeyBytes]byte
	now func() time.Time
}

func newMediaTicketSigner() (*mediaTicketSigner, error) {
	var key [mediaTicketKeyBytes]byte
	if _, err := io.ReadFull(rand.Reader, key[:]); err != nil {
		return nil, err
	}
	return &mediaTicketSigner{key: key}, nil
}

func newMediaTicketSignerWithKey(key []byte) (*mediaTicketSigner, error) {
	if len(key) != mediaTicketKeyBytes {
		return nil, ErrMediaTicketInvalid
	}
	var k [mediaTicketKeyBytes]byte
	copy(k[:], key)
	return &mediaTicketSigner{key: k}, nil
}

func (s *mediaTicketSigner) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *mediaTicketSigner) signPayload(payloadB64 string) []byte {
	mac := hmac.New(sha256.New, s.key[:])
	_, _ = mac.Write([]byte(payloadB64))
	return mac.Sum(nil)
}

// Issue encodes claims as canonical base64url JSON and signs it with HMAC-SHA256
// using the signer's ephemeral process key, enforcing strict TTL bounds (1s..30m).
func (s *mediaTicketSigner) Issue(claims MediaTicketClaims, ttl time.Duration) (string, error) {
	token, _, err := s.issueWithClaims(claims, ttl)
	return token, err
}

func (s *mediaTicketSigner) issueWithClaims(claims MediaTicketClaims, ttl time.Duration) (string, MediaTicketClaims, error) {
	if s == nil {
		return "", MediaTicketClaims{}, ErrMediaTicketInvalid
	}
	if ttl < mediaTicketMinTTL || ttl > mediaTicketMaxTTL {
		return "", MediaTicketClaims{}, ErrMediaTicketInvalidTTL
	}
	if !validMediaTicketClaimsBase(claims) {
		return "", MediaTicketClaims{}, ErrMediaTicketInvalidClaim
	}

	claims.ExpiresUnix = s.currentTime().Add(ttl).Unix()
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", MediaTicketClaims{}, err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadJSON)
	sigB64 := base64.RawURLEncoding.EncodeToString(s.signPayload(payloadB64))
	return payloadB64 + "." + sigB64, claims, nil
}

// Verify validates token structure, constant-time HMAC-SHA256 signature via
// hmac.Equal, canonical claim fields, and expiry against now.
func (s *mediaTicketSigner) Verify(token string, now time.Time) (MediaTicketClaims, error) {
	if s == nil || token == "" || len(token) > mediaTicketMaxTokenLen {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}
	payloadB64, sigB64, ok := strings.Cut(token, ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}

	strictB64 := base64.RawURLEncoding.Strict()
	gotSig, err := strictB64.DecodeString(sigB64)
	if err != nil || len(gotSig) != sha256.Size {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}
	expectedSig := s.signPayload(payloadB64)
	if !hmac.Equal(gotSig, expectedSig) {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}

	payloadJSON, err := strictB64.DecodeString(payloadB64)
	if err != nil || len(payloadJSON) == 0 {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}

	var claims MediaTicketClaims
	dec := json.NewDecoder(bytes.NewReader(payloadJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&claims); err != nil {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}
	if !validMediaTicketClaimsBase(claims) || claims.ExpiresUnix <= 0 {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}

	if now.IsZero() {
		now = s.currentTime()
	}
	if now.UTC().Unix() >= claims.ExpiresUnix {
		return MediaTicketClaims{}, ErrMediaTicketExpired
	}
	return claims, nil
}

// VerifyPath validates token signature, expiry, and exact PathPrefix containment
// for requestPath.
func (s *mediaTicketSigner) VerifyPath(token, requestPath string, now time.Time) (MediaTicketClaims, error) {
	claims, err := s.Verify(token, now)
	if err != nil {
		return MediaTicketClaims{}, err
	}
	if !claims.MatchesPath(requestPath) {
		return MediaTicketClaims{}, ErrMediaTicketPathDenied
	}
	return claims, nil
}

// MatchesPath reports whether requestPath is a clean path strictly inside
// c.PathPrefix with segment-boundary enforcement and zero traversal segments.
func (c MediaTicketClaims) MatchesPath(requestPath string) bool {
	if !isSafeMediaTicketPath(c.PathPrefix) || !isSafeMediaTicketPath(requestPath) {
		return false
	}
	if !strings.HasPrefix(requestPath, c.PathPrefix) {
		return false
	}
	if strings.HasSuffix(c.PathPrefix, "/") {
		return true
	}
	return requestPath == c.PathPrefix || strings.HasPrefix(requestPath, c.PathPrefix+"/")
}

func validMediaTicketClaimsBase(c MediaTicketClaims) bool {
	if strings.TrimSpace(c.SessionID) == "" || strings.TrimSpace(c.ItemID) == "" {
		return false
	}
	return isSafeMediaTicketPath(c.PathPrefix)
}

func isSafeMediaTicketPath(p string) bool {
	if p == "" || !strings.HasPrefix(p, "/") {
		return false
	}
	if strings.ContainsAny(p, "\\?#\x00\r\n") || strings.Contains(p, "//") {
		return false
	}
	lower := strings.ToLower(p)
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
		return false
	}
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
