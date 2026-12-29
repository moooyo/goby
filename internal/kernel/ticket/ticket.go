package ticket

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// QueryParam is the protocol-neutral query parameter carrying signed media tickets.
	QueryParam = "ticket"

	// DefaultTTL is the default capability ticket lifetime for VOD playback (6 hours).
	DefaultTTL = 6 * time.Hour

	// MaxTTL caps signed media ticket lifetime to 12 hours to support long VOD sessions and pauses.
	MaxTTL = 12 * time.Hour

	// InternalTTL is the short-lived ticket lifetime used for internal worker range URLs (5 minutes).
	InternalTTL = 5 * time.Minute

	AudioModeEncodeAll = "encode-all"

	minSecretLen = 32
	cacheShards  = 16
	shardCap     = 1024
)

var (
	ErrInvalidTicket  = errors.New("ticket: invalid ticket")
	ErrMissingAuthGen = fmt.Errorf("%w: non-zero auth_gen required", ErrInvalidTicket)
	ErrExpiredTicket  = errors.New("ticket: expired ticket")
	ErrScopeMismatch  = errors.New("ticket: path prefix mismatch")
	ErrUnknownEpoch   = errors.New("ticket: unknown key epoch")
	ErrWeakSecret     = errors.New("ticket: signing secret must be at least 32 bytes")
)

// Claims defines the stateless, protocol-neutral capability payload signed into
// a media plane URL ticket, binding both asset identity and authorization grants.
type Claims struct {
	UserID         int64  `json:"u"`
	SessionID      int64  `json:"s"`
	PlaybackID     int64  `json:"pi,omitempty"`
	IntentRevision int64  `json:"ir,omitempty"`
	GridMS         int64  `json:"gm,omitempty"`
	FixedAudioGrid bool   `json:"fg,omitempty"`
	AssetID        int64  `json:"a"`
	LibraryID      int64  `json:"li,omitempty"`
	RelPath        string `json:"rp,omitempty"`
	BlobKey        string `json:"bk,omitempty"`
	FileSize       int64  `json:"fs,omitempty"`
	ETag           string `json:"et,omitempty"`
	Container      string `json:"ct,omitempty"`
	MediaRevision  int32  `json:"r"`
	PolicyVersion  int32  `json:"p"`
	AuthGen        int64  `json:"ag,omitempty"`
	AllowedPrefix  string `json:"x"`
	KeyEpoch       uint32 `json:"k"`
	ExpiresUnix    int64  `json:"e"`
	AllowDirect    bool   `json:"ad,omitempty"`
	AllowTranscode bool   `json:"at,omitempty"`
	AllowDownload  bool   `json:"dl,omitempty"`
	MaxVideoWidth  int    `json:"mw,omitempty"`
	MaxVideoHeight int    `json:"mh,omitempty"`
	MaxBitrateBPS  int64  `json:"mb,omitempty"`
	AllowedProfile string `json:"ap,omitempty"`
	AudioProfile   string `json:"au,omitempty"`
	AudioMode      string `json:"am,omitempty"` // negotiated primary mode: copy, transcode, or encode-all
	SegmentStartMS int64  `json:"ss,omitempty"`
	SegmentEndMS   int64  `json:"se,omitempty"`
}

// PlaybackSession separates per-viewing demand from the login used for revocation.
func (c Claims) PlaybackSession() int64 {
	if c.PlaybackID > 0 {
		return c.PlaybackID
	}
	return c.SessionID
}

// DirectETag returns the canonical quoted strong ETag for an immutable asset
// revision and byte size.
func DirectETag(assetID int64, mediaRevision int32, fileSize int64) string {
	return fmt.Sprintf("\"a%d-r%d-%x\"", assetID, mediaRevision, fileSize)
}

// HasDirectRoute reports whether c carries the immutable route facts required
// for stateless original-file HTTP Range delivery without a metadata lookup.
func (c Claims) HasDirectRoute(assetID int64) bool {
	return assetID > 0 && c.AssetID == assetID && c.LibraryID > 0 && c.RelPath != "" && c.MediaRevision > 0
}

// KeyRing holds one active signing key and optional previous verification keys
// for zero-downtime cluster-wide key-epoch rotation.
type KeyRing struct {
	ActiveEpoch uint32
	Keys        map[uint32][]byte
}

// ParseKeyRing parses a comma-separated "<epoch>:<secret>" multi-epoch key ring
// (for example "2:<new32B>,1:<old32B>"), selecting the highest epoch as
// ActiveEpoch. When rawKeys is empty or whitespace-only, it falls back to
// epoch 1 using fallbackSecret.
func ParseKeyRing(rawKeys string, fallbackSecret string) (KeyRing, error) {
	trimmed := strings.TrimSpace(rawKeys)
	if trimmed == "" {
		if len(fallbackSecret) < minSecretLen {
			return KeyRing{}, ErrWeakSecret
		}
		return KeyRing{
			ActiveEpoch: 1,
			Keys: map[uint32][]byte{
				1: []byte(fallbackSecret),
			},
		}, nil
	}

	keys := make(map[uint32][]byte)
	var maxEpoch uint32
	for part := range strings.SplitSeq(trimmed, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		epochStr, secret, ok := strings.Cut(entry, ":")
		if !ok {
			return KeyRing{}, fmt.Errorf("ticket: invalid key ring entry (expected <epoch>:<secret>)")
		}
		epoch64, err := strconv.ParseUint(strings.TrimSpace(epochStr), 10, 32)
		if err != nil || epoch64 == 0 {
			return KeyRing{}, fmt.Errorf("ticket: invalid key epoch %q", strings.TrimSpace(epochStr))
		}
		epoch := uint32(epoch64)
		if _, dup := keys[epoch]; dup {
			return KeyRing{}, fmt.Errorf("ticket: duplicate key epoch %d", epoch)
		}
		if len(secret) < minSecretLen {
			return KeyRing{}, fmt.Errorf("%w: epoch %d", ErrWeakSecret, epoch)
		}
		keys[epoch] = []byte(secret)
		if epoch > maxEpoch {
			maxEpoch = epoch
		}
	}
	if len(keys) == 0 {
		return KeyRing{}, ErrWeakSecret
	}
	return KeyRing{
		ActiveEpoch: maxEpoch,
		Keys:        keys,
	}, nil
}

type cacheShard struct {
	mu      sync.RWMutex
	epoch   uint64
	entries map[string]Claims
	ring    [shardCap]string
	head    int
}

// Validate verifies structural validity of c (positive user/asset IDs, clean
// AllowedPrefix, and valid non-negative grant bounds).
func (c Claims) Validate() error {
	if c.UserID <= 0 || c.AssetID <= 0 {
		return ErrInvalidTicket
	}
	if !isValidGrantClaims(c) {
		return ErrInvalidTicket
	}
	if !IsValidPrefix(c.AllowedPrefix) {
		return ErrScopeMismatch
	}
	return nil
}

// ValidateStrict enforces Validate plus a mandatory non-zero AuthGen for
// user-scoped capability grants so monotonic revocation cannot be bypassed by
// zero-AuthGen tickets.
func (c Claims) ValidateStrict() error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.UserID > 0 && c.AuthGen <= 0 {
		return ErrMissingAuthGen
	}
	return nil
}

// Signer signs and verifies stateless HMAC-SHA256 media capability tickets.
type Signer struct {
	mu             sync.RWMutex
	activeEpoch    uint32
	keys           map[uint32][]byte
	requireAuthGen atomic.Bool
	cacheEpoch     atomic.Uint64
	shards         [cacheShards]cacheShard
}

// SetRequireAuthGen toggles strict non-zero AuthGen enforcement on Sign,
// SignBlob, VerifyPath, and VerifyBlobScoped for user-scoped capability
// tickets. Changing the policy bumps the cache epoch and clears the
// verification cache so cached legacy tickets are re-evaluated.
func (s *Signer) SetRequireAuthGen(require bool) {
	if s == nil {
		return
	}
	if s.requireAuthGen.Swap(require) != require {
		epoch := s.cacheEpoch.Add(1)
		s.clearCache(epoch)
	}
}

// NewSigner creates a Signer initialized with the given key ring.
func NewSigner(ring KeyRing) (*Signer, error) {
	s := &Signer{}
	for i := range s.shards {
		s.shards[i].entries = make(map[string]Claims)
	}
	if err := s.Rotate(ring); err != nil {
		return nil, err
	}
	return s, nil
}

// Rotate atomically swaps the active and accepted verification key epochs.
func (s *Signer) Rotate(ring KeyRing) error {
	if len(ring.Keys) == 0 {
		return ErrWeakSecret
	}
	activeKey, ok := ring.Keys[ring.ActiveEpoch]
	if !ok || len(activeKey) < minSecretLen {
		return ErrWeakSecret
	}
	copied := make(map[uint32][]byte, len(ring.Keys))
	for ep, key := range ring.Keys {
		if len(key) < minSecretLen {
			return ErrWeakSecret
		}
		buf := make([]byte, len(key))
		copy(buf, key)
		copied[ep] = buf
	}
	s.mu.Lock()
	s.activeEpoch = ring.ActiveEpoch
	s.keys = copied
	epoch := s.cacheEpoch.Add(1)
	s.mu.Unlock()
	s.clearCache(epoch)
	return nil
}

// KeyRingStats returns the currently active signing epoch and total number of
// accepted verification keys without exposing any secret material.
func (s *Signer) KeyRingStats() (activeEpoch uint32, keyCount int) {
	if s == nil {
		return 0, 0
	}
	s.mu.RLock()
	activeEpoch = s.activeEpoch
	keyCount = len(s.keys)
	s.mu.RUnlock()
	return activeEpoch, keyCount
}

// Sign mints a compact "<payload_b64url>.<sig_b64url>" ticket string.
func (s *Signer) Sign(claims Claims, now time.Time, ttl time.Duration) (string, Claims, error) {
	if s.requireAuthGen.Load() {
		if err := claims.ValidateStrict(); err != nil {
			return "", Claims{}, err
		}
	} else {
		if err := claims.Validate(); err != nil {
			return "", Claims{}, err
		}
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if ttl > MaxTTL {
		ttl = MaxTTL
	}

	s.mu.RLock()
	epoch := s.activeEpoch
	secret := s.keys[epoch]
	s.mu.RUnlock()
	if len(secret) < minSecretLen {
		return "", Claims{}, ErrWeakSecret
	}

	claims.KeyEpoch = epoch
	claims.ExpiresUnix = now.UTC().Add(ttl).Unix()

	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", Claims{}, err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadJSON)
	mac := computeMAC(secret, payloadB64)
	sigB64 := base64.RawURLEncoding.EncodeToString(mac[:])
	token := payloadB64 + "." + sigB64
	return token, claims, nil
}

// VerifyPath validates the ticket signature, expiry, and path prefix containment
// against requestPath. Hot valid tickets are served from a bounded 16-shard
// cache with live expiry and prefix re-validation on every call.
func (s *Signer) VerifyPath(token, requestPath string, now time.Time) (Claims, error) {
	if token == "" || !isCleanRequestPath(requestPath) {
		return Claims{}, ErrInvalidTicket
	}
	if cached, ok := s.lookupCache(token); ok {
		if now.UTC().Unix() >= cached.ExpiresUnix {
			s.evictCache(token)
			return Claims{}, ErrExpiredTicket
		}
		if !strings.HasPrefix(requestPath, cached.AllowedPrefix) {
			return Claims{}, ErrScopeMismatch
		}
		return cached, nil
	}

	epoch := s.cacheEpoch.Load()

	dot := strings.IndexByte(token, '.')
	if dot <= 0 || dot >= len(token)-1 || strings.IndexByte(token[dot+1:], '.') >= 0 {
		return Claims{}, ErrInvalidTicket
	}
	payloadB64 := token[:dot]
	sigB64 := token[dot+1:]

	sigBytes, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || len(sigBytes) != sha256.Size {
		return Claims{}, ErrInvalidTicket
	}
	payloadJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return Claims{}, ErrInvalidTicket
	}
	var claims Claims
	if err := json.Unmarshal(payloadJSON, &claims); err != nil {
		return Claims{}, ErrInvalidTicket
	}
	if s.requireAuthGen.Load() {
		if err := claims.ValidateStrict(); err != nil {
			if errors.Is(err, ErrScopeMismatch) {
				return Claims{}, ErrInvalidTicket
			}
			return Claims{}, err
		}
	} else if err := claims.Validate(); err != nil {
		return Claims{}, ErrInvalidTicket
	}

	s.mu.RLock()
	secret, ok := s.keys[claims.KeyEpoch]
	s.mu.RUnlock()
	if !ok {
		return Claims{}, ErrUnknownEpoch
	}

	expected := computeMAC(secret, payloadB64)
	if !hmac.Equal(sigBytes, expected[:]) {
		return Claims{}, ErrInvalidTicket
	}
	if now.UTC().Unix() >= claims.ExpiresUnix {
		return Claims{}, ErrExpiredTicket
	}
	s.storeCache(token, claims, epoch)
	if !strings.HasPrefix(requestPath, claims.AllowedPrefix) {
		return Claims{}, ErrScopeMismatch
	}
	return claims, nil
}

// ExtractQueryParam extracts the raw ticket value from a URL raw query string
// without allocating a map on the common unescaped fast path.
func ExtractQueryParam(rawQuery, key string) string {
	for len(rawQuery) > 0 {
		seg := rawQuery
		if amp := strings.IndexByte(rawQuery, '&'); amp >= 0 {
			seg = rawQuery[:amp]
			rawQuery = rawQuery[amp+1:]
		} else {
			rawQuery = ""
		}
		eq := strings.IndexByte(seg, '=')
		if eq <= 0 {
			continue
		}
		k := seg[:eq]
		v := seg[eq+1:]
		if k == key {
			if strings.IndexByte(v, '%') >= 0 || strings.IndexByte(v, '+') >= 0 {
				if unescaped, err := url.QueryUnescape(v); err == nil {
					return unescaped
				}
			}
			return v
		}
	}
	return ""
}

// IsValidPrefix checks that prefix is a clean absolute path ending with '/' and
// containing no traversal or query characters.
func IsValidPrefix(prefix string) bool {
	if len(prefix) < 2 || prefix[0] != '/' || prefix[len(prefix)-1] != '/' {
		return false
	}
	return isCleanRequestPath(prefix)
}

func isValidGrantClaims(c Claims) bool {
	if c.PlaybackID < 0 || c.IntentRevision < 0 || c.GridMS < 0 || c.AuthGen < 0 || c.MaxVideoWidth < 0 || c.MaxVideoHeight < 0 || c.MaxBitrateBPS < 0 {
		return false
	}
	if c.LibraryID < 0 || c.FileSize < 0 {
		return false
	}
	if strings.ContainsRune(c.RelPath, '\x00') || strings.ContainsAny(c.ETag, "\x00\r\n") || strings.ContainsAny(c.Container, "\x00\r\n") {
		return false
	}
	if c.SegmentStartMS < 0 || c.SegmentEndMS < 0 {
		return false
	}
	if c.SegmentEndMS > 0 && c.SegmentEndMS <= c.SegmentStartMS {
		return false
	}
	for _, profile := range [...]string{c.AllowedProfile, c.AudioProfile} {
		if len(profile) > 128 || strings.ContainsAny(profile, "\x00\r\n/?#\\") {
			return false
		}
	}
	switch c.AudioMode {
	case "", "copy", "transcode", AudioModeEncodeAll:
		return true
	default:
		return false
	}
}

func isCleanRequestPath(p string) bool {
	if len(p) == 0 || p[0] != '/' {
		return false
	}
	if strings.ContainsAny(p, "?#\\") {
		return false
	}
	if strings.Contains(p, "//") || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") || strings.Contains(p, "/./") {
		return false
	}
	lower := strings.ToLower(p)
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return false
	}
	return true
}

func computeMAC(secret []byte, payloadB64 string) [sha256.Size]byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("goby.ticket.v1:"))
	mac.Write([]byte(payloadB64))
	var sum [sha256.Size]byte
	mac.Sum(sum[:0])
	return sum
}

func shardIndex(token string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(token); i++ {
		h ^= uint32(token[i])
		h *= 16777619
	}
	return int(h & (cacheShards - 1))
}

func (s *Signer) lookupCache(token string) (Claims, bool) {
	curEpoch := s.cacheEpoch.Load()
	sh := &s.shards[shardIndex(token)]
	sh.mu.RLock()
	if sh.epoch != curEpoch {
		sh.mu.RUnlock()
		return Claims{}, false
	}
	c, ok := sh.entries[token]
	sh.mu.RUnlock()
	return c, ok
}

func (s *Signer) storeCache(token string, claims Claims, epoch uint64) {
	sh := &s.shards[shardIndex(token)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if s.cacheEpoch.Load() != epoch {
		return
	}
	if sh.epoch != epoch {
		clear(sh.entries)
		clear(sh.ring[:])
		sh.head = 0
		sh.epoch = epoch
	}
	if _, exists := sh.entries[token]; exists {
		return
	}
	if old := sh.ring[sh.head]; old != "" {
		delete(sh.entries, old)
	}
	sh.ring[sh.head] = token
	sh.head = (sh.head + 1) & (shardCap - 1)
	sh.entries[token] = claims
}

func (s *Signer) evictCache(token string) {
	sh := &s.shards[shardIndex(token)]
	sh.mu.Lock()
	delete(sh.entries, token)
	sh.mu.Unlock()
}

func (s *Signer) clearCache(epoch uint64) {
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		clear(sh.entries)
		clear(sh.ring[:])
		sh.head = 0
		if sh.epoch < epoch {
			sh.epoch = epoch
		}
		sh.mu.Unlock()
	}
}
