package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/identity"
)

// MediaTicketQueryParam is the query parameter name carrying a signed
// ephemeral media ticket on HLS and media asset URLs.
const MediaTicketQueryParam = "goby_ticket"

const (
	mediaTicketKeyBytes         = 32
	mediaTicketSecretDomain     = "goby.media.ticket.v1:"
	mediaTicketMinTTL           = time.Second
	mediaTicketMaxTTL           = 30 * time.Minute
	mediaTicketDefaultTTL       = 10 * time.Minute
	mediaTicketMaxTokenLen      = 4096
	mediaTicketCacheShards      = 16
	mediaTicketCachePerShardCap = 64
)

type mediaTicketCacheShard struct {
	mu      sync.RWMutex
	entries map[string]MediaTicketClaims
	ring    [mediaTicketCachePerShardCap]string
	next    int
}

type mediaTicketVerifiedCache struct {
	shards [mediaTicketCacheShards]mediaTicketCacheShard
}

func (c *mediaTicketVerifiedCache) shardFor(token string) *mediaTicketCacheShard {
	const offset32 = 2166136261
	const prime32 = 16777619
	var h uint32 = offset32
	for i := 0; i < len(token); i++ {
		h ^= uint32(token[i])
		h *= prime32
	}
	return &c.shards[h&(mediaTicketCacheShards-1)]
}

func (c *mediaTicketVerifiedCache) get(token string) (MediaTicketClaims, bool) {
	sh := c.shardFor(token)
	sh.mu.RLock()
	claims, ok := sh.entries[token]
	sh.mu.RUnlock()
	return claims, ok
}

func (c *mediaTicketVerifiedCache) put(token string, claims MediaTicketClaims) {
	sh := c.shardFor(token)
	sh.mu.Lock()
	if sh.entries == nil {
		sh.entries = make(map[string]MediaTicketClaims, mediaTicketCachePerShardCap)
	}
	if _, exists := sh.entries[token]; !exists {
		if old := sh.ring[sh.next]; old != "" {
			delete(sh.entries, old)
		}
		sh.ring[sh.next] = token
		sh.next = (sh.next + 1) % mediaTicketCachePerShardCap
	}
	sh.entries[token] = claims
	sh.mu.Unlock()
}

func (c *mediaTicketVerifiedCache) delete(token string) {
	sh := c.shardFor(token)
	sh.mu.Lock()
	delete(sh.entries, token)
	sh.mu.Unlock()
}

var (
	ErrMediaTicketInvalid        = errors.New("invalid media ticket")
	ErrMediaTicketExpired        = errors.New("expired media ticket")
	ErrMediaTicketPathDenied     = errors.New("media ticket path prefix mismatch")
	ErrMediaTicketInvalidTTL     = errors.New("media ticket TTL must be between 1s and 30m")
	ErrMediaTicketInvalidClaim   = errors.New("invalid media ticket claims")
	ErrMediaTicketSecretTooShort = errors.New("media ticket secret must contain at least 32 bytes")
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
// either an in-memory 32-byte CSPRNG process key (single-node default) or a
// domain-separated SHA-256 key derived from GOBY_MEDIA_TICKET_SECRET so
// stateless data-plane replicas verify each other's tickets without shared
// server-side ticket state.
type mediaTicketSigner struct {
	key            [mediaTicketKeyBytes]byte
	now            func() time.Time
	resolveSession func(ctx context.Context, sessionID, userID, peerIP string) (identity.Principal, error)
	verifiedCache  mediaTicketVerifiedCache
}

func newMediaTicketSigner() (*mediaTicketSigner, error) {
	var key [mediaTicketKeyBytes]byte
	if _, err := io.ReadFull(rand.Reader, key[:]); err != nil {
		return nil, err
	}
	return &mediaTicketSigner{key: key}, nil
}

// newMediaTicketSignerWithSecret builds a signer from an optional shared secret.
// An empty secret generates a fresh ephemeral 32-byte CSPRNG key. A non-empty
// secret shorter than 32 bytes is rejected. Secrets of at least 32 bytes derive
// a deterministic 32-byte signing key via SHA-256 domain separation so multiple
// stateless replicas verify tickets issued by any peer sharing the secret.
func newMediaTicketSignerWithSecret(secret []byte) (*mediaTicketSigner, error) {
	if len(secret) == 0 {
		return newMediaTicketSigner()
	}
	if len(secret) < mediaTicketKeyBytes {
		return nil, ErrMediaTicketSecretTooShort
	}
	h := sha256.New()
	_, _ = h.Write([]byte(mediaTicketSecretDomain))
	_, _ = h.Write(secret)
	var key [mediaTicketKeyBytes]byte
	copy(key[:], h.Sum(nil))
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
	if cached, ok := s.verifiedCache.get(token); ok {
		if now.IsZero() {
			now = s.currentTime()
		}
		if now.UTC().Unix() >= cached.ExpiresUnix {
			s.verifiedCache.delete(token)
			return MediaTicketClaims{}, ErrMediaTicketExpired
		}
		return cached, nil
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
	s.verifiedCache.put(token, claims)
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
	return requestPath == c.PathPrefix || (len(requestPath) > len(c.PathPrefix) && requestPath[len(c.PathPrefix)] == '/')
}

func validMediaTicketClaimsBase(c MediaTicketClaims) bool {
	if strings.TrimSpace(c.SessionID) == "" || strings.TrimSpace(c.ItemID) == "" {
		return false
	}
	return isSafeMediaTicketPath(c.PathPrefix)
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func isSafeMediaTicketPath(p string) bool {
	n := len(p)
	if n == 0 || p[0] != '/' {
		return false
	}
	segStart := 1
	for i := 0; i < n; i++ {
		c := p[i]
		switch c {
		case '\\', '?', '#', 0, '\r', '\n':
			return false
		case '/':
			if i > 0 {
				if p[i-1] == '/' {
					return false
				}
				segLen := i - segStart
				if (segLen == 1 && p[segStart] == '.') || (segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.') {
					return false
				}
			}
			segStart = i + 1
		case '%':
			if i+2 < n {
				h1 := asciiLowerByte(p[i+1])
				h2 := asciiLowerByte(p[i+2])
				if (h1 == '2' && (h2 == 'e' || h2 == 'f')) || (h1 == '5' && h2 == 'c') || (h1 == '0' && h2 == '0') {
					return false
				}
			}
		}
	}
	segLen := n - segStart
	if (segLen == 1 && p[segStart] == '.') || (segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.') {
		return false
	}
	return true
}

func containsCaseInsensitiveASCII(s, lowerSubstr string) bool {
	n := len(lowerSubstr)
	if n == 0 || len(s) < n {
		return false
	}
	for i := 0; i <= len(s)-n; i++ {
		matched := true
		for j := 0; j < n; j++ {
			if asciiLowerByte(s[i+j]) != lowerSubstr[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// extractMediaTicketQueryParam inspects r.URL.RawQuery for a case-insensitive
// goby_ticket parameter. It returns (token, present, valid) where present is
// true whenever any goby_ticket query entry was supplied, and valid is true
// only when exactly one non-empty token value is present in a well-formed query.
func extractMediaTicketQueryParam(r *http.Request) (string, bool, bool) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return "", false, false
	}
	raw := r.URL.RawQuery
	if strings.IndexAny(raw, "%+;") < 0 {
		if !containsCaseInsensitiveASCII(raw, MediaTicketQueryParam) {
			return "", false, false
		}
		var found string
		var count int
		for rest := raw; rest != ""; {
			var pair string
			if idx := strings.IndexByte(rest, '&'); idx >= 0 {
				pair = rest[:idx]
				rest = rest[idx+1:]
			} else {
				pair = rest
				rest = ""
			}
			if pair == "" {
				continue
			}
			key, val, _ := strings.Cut(pair, "=")
			if strings.EqualFold(key, MediaTicketQueryParam) {
				count++
				if count > 1 {
					return "", true, false
				}
				found = val
			}
		}
		if count == 0 {
			return "", false, false
		}
		if strings.TrimSpace(found) == "" {
			return "", true, false
		}
		return found, true, true
	}
	parsed, err := url.ParseQuery(raw)
	if err != nil {
		// Detect whether the malformed query attempted to carry a media ticket.
		if strings.Contains(strings.ToLower(raw), MediaTicketQueryParam+"=") {
			return "", true, false
		}
		return "", false, false
	}
	var values []string
	for name, entries := range parsed {
		if strings.EqualFold(name, MediaTicketQueryParam) {
			values = append(values, entries...)
		}
	}
	if len(values) == 0 {
		return "", false, false
	}
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", true, false
	}
	return values[0], true, true
}

// authenticateMediaTicketRequest verifies a signed ?goby_ticket=... query
// parameter against s.mediaTickets and r.URL.Path. It returns the verified
// claims and true only when a single valid, unexpired, path-matching ticket
// is present.
func (s *Server) authenticateMediaTicketRequest(r *http.Request) (MediaTicketClaims, bool) {
	if s == nil || s.mediaTickets == nil || r == nil || r.URL == nil {
		return MediaTicketClaims{}, false
	}
	ticket, present, valid := extractMediaTicketQueryParam(r)
	if !present || !valid {
		return MediaTicketClaims{}, false
	}
	return s.authenticateMediaTicketToken(r, ticket)
}

func (s *Server) authenticateMediaTicketToken(r *http.Request, ticket string) (MediaTicketClaims, bool) {
	if s == nil || s.mediaTickets == nil || r == nil || r.URL == nil || ticket == "" {
		return MediaTicketClaims{}, false
	}
	if r.URL.RawPath != "" && !isSafeMediaTicketPath(r.URL.RawPath) {
		return MediaTicketClaims{}, false
	}
	now := time.Now()
	if s.mediaTickets.now != nil {
		now = s.mediaTickets.now()
	}
	claims, err := s.mediaTickets.VerifyPath(ticket, r.URL.Path, now)
	if err != nil {
		return MediaTicketClaims{}, false
	}
	return claims, true
}

// resolveMediaTicketPrincipal resolves the live authenticated Principal for
// verified media ticket claims. When the request addresses an active HLS
// playlist session, it uses the in-memory HLS session binding without a
// database round-trip; otherwise (master.m3u8, main.m3u8, DirectPlay /stream,
// and Subtitles), it revalidates the live session against the identity store
// so revoked, expired, or disabled sessions are strictly rejected.
func (s *Server) resolveMediaTicketPrincipal(ctx context.Context, r *http.Request, claims MediaTicketClaims) (identity.Principal, error) {
	if s == nil || r == nil {
		return identity.Principal{}, identity.ErrUnauthorized
	}
	itemID := r.PathValue("Id")
	if itemID == "" || claims.ItemID != itemID {
		return identity.Principal{}, identity.ErrUnauthorized
	}
	if playlistID := r.PathValue("PlaylistId"); playlistID != "" && s.hls != nil {
		if session, err := s.hls.findByMediaTicket(playlistID, claims, itemID); err == nil && session != nil {
			return session.principal, nil
		}
	}
	peer := s.policyClientAddress(r)
	if s.mediaTickets != nil && s.mediaTickets.resolveSession != nil {
		return s.mediaTickets.resolveSession(ctx, claims.SessionID, claims.UserID, peer)
	}
	if s.identity == nil {
		return identity.Principal{}, identity.ErrUnauthorized
	}
	users, err := s.identity.ForPlaybackControl(ctx)
	if err != nil {
		return identity.Principal{}, err
	}
	return users.ResolveSessionByID(ctx, claims.SessionID, claims.UserID, peer)
}
