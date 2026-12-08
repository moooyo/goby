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
	"time"

	"github.com/moooyo/goby/internal/identity"
)

// MediaTicketQueryParam is the query parameter name carrying a signed
// ephemeral media ticket on HLS and media asset URLs.
const MediaTicketQueryParam = "goby_ticket"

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
	key            [mediaTicketKeyBytes]byte
	now            func() time.Time
	resolveSession func(ctx context.Context, sessionID, userID, peerIP string) (identity.Principal, error)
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

func containsCaseInsensitiveASCII(s, lowerSubstr string) bool {
	n := len(lowerSubstr)
	if n == 0 || len(s) < n {
		return false
	}
	for i := 0; i <= len(s)-n; i++ {
		matched := true
		for j := 0; j < n; j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerSubstr[j] {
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
	if strings.IndexByte(raw, '%') < 0 && !containsCaseInsensitiveASCII(raw, MediaTicketQueryParam) {
		return "", false, false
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
	if r.URL.RawPath != "" && !isSafeMediaTicketPath(r.URL.RawPath) {
		return MediaTicketClaims{}, false
	}
	ticket, present, valid := extractMediaTicketQueryParam(r)
	if !present || !valid {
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
