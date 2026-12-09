package mediaticket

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
	"sync"
	"time"
)

// QueryParam is the query parameter name carrying a signed ephemeral media
// ticket on HLS and media asset URLs.
const QueryParam = "goby_ticket"

const (
	// KeyBytes is the required byte length for signing keys and minimum shared
	// secret length.
	KeyBytes = 32

	// MinTTL is the shortest permitted lifetime for a signed media ticket.
	MinTTL = time.Second
	// MaxTTL is the longest permitted lifetime for a signed media ticket.
	MaxTTL = 30 * time.Minute
	// DefaultTTL is the default lifetime for a signed media ticket.
	DefaultTTL = 10 * time.Minute

	secretDomain     = "goby.media.ticket.v1:"
	maxTokenLen      = 4096
	cacheShards      = 16
	cachePerShardCap = 64
)

var (
	ErrInvalid        = errors.New("invalid media ticket")
	ErrExpired        = errors.New("expired media ticket")
	ErrPathDenied     = errors.New("media ticket path prefix mismatch")
	ErrInvalidTTL     = errors.New("media ticket TTL must be between 1s and 30m")
	ErrInvalidClaim   = errors.New("invalid media ticket claims")
	ErrSecretTooShort = errors.New("media ticket secret must contain at least 32 bytes")
)

type cacheShard struct {
	mu      sync.RWMutex
	entries map[string]Claims
	ring    [cachePerShardCap]string
	next    int
}

type verifiedCache struct {
	shards [cacheShards]cacheShard
}

func (c *verifiedCache) shardFor(token string) *cacheShard {
	const offset32 = 2166136261
	const prime32 = 16777619
	var h uint32 = offset32
	for i := 0; i < len(token); i++ {
		h ^= uint32(token[i])
		h *= prime32
	}
	return &c.shards[h&(cacheShards-1)]
}

func (c *verifiedCache) get(token string) (Claims, bool) {
	sh := c.shardFor(token)
	sh.mu.RLock()
	claims, ok := sh.entries[token]
	sh.mu.RUnlock()
	return claims, ok
}

func (c *verifiedCache) put(token string, claims Claims) {
	sh := c.shardFor(token)
	sh.mu.Lock()
	if sh.entries == nil {
		sh.entries = make(map[string]Claims, cachePerShardCap)
	}
	if _, exists := sh.entries[token]; !exists {
		if old := sh.ring[sh.next]; old != "" {
			delete(sh.entries, old)
		}
		sh.ring[sh.next] = token
		sh.next = (sh.next + 1) % cachePerShardCap
	}
	sh.entries[token] = claims
	sh.mu.Unlock()
}

func (c *verifiedCache) delete(token string) {
	sh := c.shardFor(token)
	sh.mu.Lock()
	delete(sh.entries, token)
	sh.mu.Unlock()
}

// Claims are the authenticated, path-scoped claims encoded inside a stateless
// ephemeral HMAC-SHA256 signed media ticket.
type Claims struct {
	SessionID   string `json:"sid"`
	UserID      string `json:"uid"`
	ItemID      string `json:"iid"`
	PathPrefix  string `json:"pfx"`
	ExpiresUnix int64  `json:"exp"`
}

// MatchesPath reports whether requestPath is a clean path strictly inside
// c.PathPrefix with segment-boundary enforcement and zero traversal segments.
func (c Claims) MatchesPath(requestPath string) bool {
	if !IsSafePath(c.PathPrefix) || !IsSafePath(requestPath) {
		return false
	}
	if !strings.HasPrefix(requestPath, c.PathPrefix) {
		return false
	}
	if strings.HasSuffix(c.PathPrefix, "/") {
		return true
	}
	return requestPath == c.PathPrefix || (len(requestPath) > len(c.PathPrefix) && requestPath[len(c.PathPrefix)] == '/')
}

func validClaimsBase(c Claims) bool {
	if strings.TrimSpace(c.SessionID) == "" || strings.TrimSpace(c.ItemID) == "" {
		return false
	}
	return IsSafePath(c.PathPrefix)
}

// Signer signs and verifies stateless ephemeral media tickets using either an
// in-memory 32-byte CSPRNG process key (single-node default) or a
// domain-separated SHA-256 key derived from a shared secret so stateless
// data-plane replicas verify each other's tickets without shared ticket state.
type Signer struct {
	key           [KeyBytes]byte
	Now           func() time.Time
	verifiedCache verifiedCache
}

// NewSigner creates a Signer backed by a fresh 32-byte CSPRNG key.
func NewSigner() (*Signer, error) {
	var key [KeyBytes]byte
	if _, err := io.ReadFull(rand.Reader, key[:]); err != nil {
		return nil, err
	}
	return &Signer{key: key}, nil
}

// NewSignerWithSecret builds a Signer from an optional shared secret. An empty
// secret generates a fresh ephemeral 32-byte CSPRNG key. A non-empty secret
// shorter than 32 bytes is rejected with ErrSecretTooShort. Secrets of at least
// 32 bytes derive a deterministic 32-byte signing key via SHA-256 domain
// separation so multiple stateless replicas verify tickets issued by any peer
// sharing the secret.
func NewSignerWithSecret(secret []byte) (*Signer, error) {
	if len(secret) == 0 {
		return NewSigner()
	}
	if len(secret) < KeyBytes {
		return nil, ErrSecretTooShort
	}
	h := sha256.New()
	_, _ = h.Write([]byte(secretDomain))
	_, _ = h.Write(secret)
	var key [KeyBytes]byte
	copy(key[:], h.Sum(nil))
	return &Signer{key: key}, nil
}

// NewSignerWithKey builds a Signer using an exact 32-byte raw signing key.
func NewSignerWithKey(key []byte) (*Signer, error) {
	if len(key) != KeyBytes {
		return nil, ErrInvalid
	}
	var k [KeyBytes]byte
	copy(k[:], key)
	return &Signer{key: k}, nil
}

// Key returns a copy of the 32-byte signing key.
func (s *Signer) Key() [KeyBytes]byte {
	if s == nil {
		return [KeyBytes]byte{}
	}
	return s.key
}

// CachedClaims reports whether token is currently cached in the bounded
// verified-ticket cache and returns its claims.
func (s *Signer) CachedClaims(token string) (Claims, bool) {
	if s == nil || token == "" {
		return Claims{}, false
	}
	return s.verifiedCache.get(token)
}

func (s *Signer) currentTime() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Signer) signPayload(payloadB64 string) []byte {
	mac := hmac.New(sha256.New, s.key[:])
	_, _ = mac.Write([]byte(payloadB64))
	return mac.Sum(nil)
}

// Issue encodes claims as canonical base64url JSON and signs it with
// HMAC-SHA256 using the signer's key, enforcing strict TTL bounds (1s..30m).
func (s *Signer) Issue(claims Claims, ttl time.Duration) (string, error) {
	token, _, err := s.IssueWithClaims(claims, ttl)
	return token, err
}

// IssueWithClaims signs claims using the signer's current clock and returns
// both the signed token and the finalized claims (including ExpiresUnix).
func (s *Signer) IssueWithClaims(claims Claims, ttl time.Duration) (string, Claims, error) {
	return s.IssueAt(claims, ttl, time.Time{})
}

// IssueAt signs claims relative to now (defaulting to the signer's clock when
// now is zero) and returns both the signed token and finalized claims.
func (s *Signer) IssueAt(claims Claims, ttl time.Duration, now time.Time) (string, Claims, error) {
	if s == nil {
		return "", Claims{}, ErrInvalid
	}
	if ttl < MinTTL || ttl > MaxTTL {
		return "", Claims{}, ErrInvalidTTL
	}
	if !validClaimsBase(claims) {
		return "", Claims{}, ErrInvalidClaim
	}
	if now.IsZero() {
		now = s.currentTime()
	} else {
		now = now.UTC()
	}

	claims.ExpiresUnix = now.Add(ttl).Unix()
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", Claims{}, err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadJSON)
	sigB64 := base64.RawURLEncoding.EncodeToString(s.signPayload(payloadB64))
	return payloadB64 + "." + sigB64, claims, nil
}

// Verify validates token structure, constant-time HMAC-SHA256 signature via
// hmac.Equal, canonical claim fields, and expiry against now. Verified tokens
// are cached in a 16-shard bounded ring cache for zero-allocation hot lookups.
func (s *Signer) Verify(token string, now time.Time) (Claims, error) {
	if s == nil || token == "" || len(token) > maxTokenLen {
		return Claims{}, ErrInvalid
	}
	if cached, ok := s.verifiedCache.get(token); ok {
		if now.IsZero() {
			now = s.currentTime()
		}
		if now.UTC().Unix() >= cached.ExpiresUnix {
			s.verifiedCache.delete(token)
			return Claims{}, ErrExpired
		}
		return cached, nil
	}
	payloadB64, sigB64, ok := strings.Cut(token, ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return Claims{}, ErrInvalid
	}

	strictB64 := base64.RawURLEncoding.Strict()
	gotSig, err := strictB64.DecodeString(sigB64)
	if err != nil || len(gotSig) != sha256.Size {
		return Claims{}, ErrInvalid
	}
	expectedSig := s.signPayload(payloadB64)
	if !hmac.Equal(gotSig, expectedSig) {
		return Claims{}, ErrInvalid
	}

	payloadJSON, err := strictB64.DecodeString(payloadB64)
	if err != nil || len(payloadJSON) == 0 {
		return Claims{}, ErrInvalid
	}

	var claims Claims
	dec := json.NewDecoder(bytes.NewReader(payloadJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&claims); err != nil {
		return Claims{}, ErrInvalid
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return Claims{}, ErrInvalid
	}
	if !validClaimsBase(claims) || claims.ExpiresUnix <= 0 {
		return Claims{}, ErrInvalid
	}

	if now.IsZero() {
		now = s.currentTime()
	}
	if now.UTC().Unix() >= claims.ExpiresUnix {
		return Claims{}, ErrExpired
	}
	s.verifiedCache.put(token, claims)
	return claims, nil
}

// VerifyPath validates token signature, expiry, and exact PathPrefix
// containment for requestPath.
func (s *Signer) VerifyPath(token, requestPath string, now time.Time) (Claims, error) {
	claims, err := s.Verify(token, now)
	if err != nil {
		return Claims{}, err
	}
	if !claims.MatchesPath(requestPath) {
		return Claims{}, ErrPathDenied
	}
	return claims, nil
}
