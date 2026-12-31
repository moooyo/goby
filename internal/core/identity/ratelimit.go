package identity

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	defaultLoginMaxFailuresPerPair = 10
	defaultLoginFailureWindow      = 5 * time.Minute
	defaultLoginMaxFailuresPerIP   = 30
	defaultLoginIPFailureWindow    = 5 * time.Minute
	defaultLoginMaxEntriesPerShard = 1024
	defaultLoginInFlightTTL        = 2 * time.Second
	loginRateLimitShards           = 16
)

// LoginRateLimiterConfig configures bounded, sharded sliding-window rate
// limiting for failed authentication attempts.
type LoginRateLimiterConfig struct {
	// MaxFailuresPerPair caps failed login attempts per (clientIP, username)
	// within FailureWindow. Defaults to 10 when <= 0.
	MaxFailuresPerPair int

	// FailureWindow is the sliding window for per-(IP, username) failures.
	// Defaults to 5 minutes when <= 0.
	FailureWindow time.Duration

	// MaxFailuresPerIP caps total failed login attempts per clientIP across all
	// usernames within IPFailureWindow (mitigates credential stuffing).
	// Defaults to 30 when <= 0.
	MaxFailuresPerIP int

	// IPFailureWindow is the sliding window for per-IP failures.
	// Defaults to 5 minutes when <= 0.
	IPFailureWindow time.Duration

	// MaxEntriesPerShard bounds memory per lock shard (16 shards total).
	// Defaults to 1024 (16,384 tracked keys total) when <= 0.
	MaxEntriesPerShard int

	// Disabled turns off all rate limiting when true.
	Disabled bool

	// TrustedProxies lists proxy IPs or CIDR prefixes whose X-Forwarded-For /
	// X-Real-IP headers may be trusted when extracting the client IP.
	// When empty, only r.RemoteAddr is used.
	TrustedProxies []string

	// InFlightTTL bounds how long an in-flight attempt reservation held between
	// Allow/BeginAttempt and RecordFailure/RecordSuccess/EndAttempt remains active
	// (preventing concurrent bcrypt TOCTOU burst bypasses while auto-expiring if
	// a caller only probes Allow). Defaults to 2 seconds when <= 0.
	InFlightTTL time.Duration

	// Now overrides the clock for deterministic unit tests.
	Now func() time.Time
}

// DefaultLoginRateLimiterConfig returns production defaults that block
// brute-force and credential-stuffing attacks without interfering with
// legitimate multi-user logins.
func DefaultLoginRateLimiterConfig() LoginRateLimiterConfig {
	return LoginRateLimiterConfig{
		MaxFailuresPerPair: defaultLoginMaxFailuresPerPair,
		FailureWindow:      defaultLoginFailureWindow,
		MaxFailuresPerIP:   defaultLoginMaxFailuresPerIP,
		IPFailureWindow:    defaultLoginIPFailureWindow,
		MaxEntriesPerShard: defaultLoginMaxEntriesPerShard,
	}
}

type rlEntry struct {
	timestamps []int64 // UnixNano failure timestamps, monotonically non-decreasing
	inFlight   []int64 // UnixNano short-TTL in-flight attempt reservation timestamps
	limit      int
	windowNS   int64
	lastTouch  int64
	ringPos    int
}

type rlShard struct {
	mu      sync.Mutex
	entries map[string]*rlEntry
	ring    []string
	head    int
}

// LoginRateLimiter tracks failed authentication attempts in a bounded,
// 16-shard sliding-window table keyed by (clientIP, username) and clientIP.
type LoginRateLimiter struct {
	disabled           bool
	maxFailuresPerPair int
	failureWindow      time.Duration
	maxFailuresPerIP   int
	ipFailureWindow    time.Duration
	inFlightTTL        time.Duration
	maxEntriesPerShard int
	trustedProxies     []netip.Prefix
	now                func() time.Time
	epoch              time.Time
	shards             [loginRateLimitShards]rlShard
}

// NewLoginRateLimiter constructs a bounded, sharded LoginRateLimiter.
func NewLoginRateLimiter(cfg LoginRateLimiterConfig) *LoginRateLimiter {
	if cfg.MaxFailuresPerPair <= 0 {
		cfg.MaxFailuresPerPair = defaultLoginMaxFailuresPerPair
	}
	if cfg.FailureWindow <= 0 {
		cfg.FailureWindow = defaultLoginFailureWindow
	}
	if cfg.MaxFailuresPerIP <= 0 {
		cfg.MaxFailuresPerIP = defaultLoginMaxFailuresPerIP
	}
	if cfg.IPFailureWindow <= 0 {
		cfg.IPFailureWindow = defaultLoginIPFailureWindow
	}
	if cfg.InFlightTTL <= 0 {
		cfg.InFlightTTL = defaultLoginInFlightTTL
	}
	if cfg.MaxEntriesPerShard <= 0 {
		cfg.MaxEntriesPerShard = defaultLoginMaxEntriesPerShard
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	l := &LoginRateLimiter{
		disabled:           cfg.Disabled,
		maxFailuresPerPair: cfg.MaxFailuresPerPair,
		failureWindow:      cfg.FailureWindow,
		maxFailuresPerIP:   cfg.MaxFailuresPerIP,
		ipFailureWindow:    cfg.IPFailureWindow,
		inFlightTTL:        cfg.InFlightTTL,
		maxEntriesPerShard: cfg.MaxEntriesPerShard,
		trustedProxies:     ParseTrustedProxyPrefixes(cfg.TrustedProxies),
		now:                nowFn,
		epoch:              nowFn(),
	}
	for i := range l.shards {
		l.shards[i].entries = make(map[string]*rlEntry)
		l.shards[i].ring = make([]string, cfg.MaxEntriesPerShard)
	}
	return l
}

func (l *LoginRateLimiter) nowMonoNS() int64 {
	return l.now().Sub(l.epoch).Nanoseconds()
}

func computeRetryAfterNS(timestamps, inFlight []int64, limit int, windowNS, inFlightTTLNS, nowNS int64) int64 {
	need := len(timestamps) + len(inFlight) - limit + 1
	if need <= 0 {
		return int64(time.Second)
	}
	var (
		i, j   int
		expiry int64
	)
	for k := 0; k < need; k++ {
		hasT := i < len(timestamps)
		hasF := j < len(inFlight)
		if !hasT && !hasF {
			break
		}
		if hasT && (!hasF || timestamps[i]+windowNS <= inFlight[j]+inFlightTTLNS) {
			expiry = timestamps[i] + windowNS
			i++
		} else {
			expiry = inFlight[j] + inFlightTTLNS
			j++
		}
	}
	retryNS := expiry - nowNS
	if retryNS < int64(time.Second) {
		retryNS = int64(time.Second)
	}
	return retryNS
}

// Allow checks whether an authentication attempt from clientIP for username is
// currently permitted and reserves a short-TTL in-flight attempt slot to prevent
// concurrent bcrypt TOCTOU burst bypasses. The reserved slot is consumed by
// RecordFailure, RecordSuccess, or EndAttempt (or auto-expires after InFlightTTL).
// When denied, retryAfter indicates how long the caller should wait before retrying.
func (l *LoginRateLimiter) Allow(clientIP, username string) (bool, time.Duration) {
	return l.BeginAttempt(clientIP, username)
}

// LoginAttempt identifies an active in-flight rate-limiter reservation so a
// slow attempt finishing after inFlightTTL cannot evict a newer request's live
// in-flight slot.
type LoginAttempt struct {
	ipBucket  string
	user      string
	ipToken   int64
	pairToken int64
	hasPair   bool
}

// BeginAttemptTracked reserves in-flight slots and returns a LoginAttempt handle
// bound to the exact reservation timestamps.
func (l *LoginRateLimiter) BeginAttemptTracked(clientIP, username string) (LoginAttempt, bool, time.Duration) {
	if l == nil || l.disabled {
		return LoginAttempt{}, true, 0
	}
	ipBucket := PasskeyIPBucket(clientIP)
	user := strings.ToLower(strings.TrimSpace(username))

	ipTok, ok, retry := l.checkAndReserveKey("i:"+ipBucket, l.maxFailuresPerIP, l.ipFailureWindow)
	if !ok {
		return LoginAttempt{}, false, retry
	}
	attempt := LoginAttempt{ipBucket: ipBucket, user: user, ipToken: ipTok}
	if user != "" || ipBucket != "unknown" {
		pairTok, ok, retry := l.checkAndReserveKey("p:"+ipBucket+"\x00"+user, l.maxFailuresPerPair, l.failureWindow)
		if !ok {
			l.releaseInFlightKey("i:"+ipBucket, ipTok, true)
			return LoginAttempt{}, false, retry
		}
		attempt.pairToken = pairTok
		attempt.hasPair = true
	}
	return attempt, true, 0
}

// EndAttemptTracked releases only the exact in-flight slots owned by attempt.
func (l *LoginRateLimiter) EndAttemptTracked(attempt LoginAttempt) {
	if l == nil || l.disabled || attempt.ipBucket == "" {
		return
	}
	l.releaseInFlightKey("i:"+attempt.ipBucket, attempt.ipToken, true)
	if attempt.hasPair {
		l.releaseInFlightKey("p:"+attempt.ipBucket+"\x00"+attempt.user, attempt.pairToken, true)
	}
}

// RecordFailureTracked records a failed attempt and consumes only attempt's own
// unexpired in-flight slots.
func (l *LoginRateLimiter) RecordFailureTracked(attempt LoginAttempt) {
	if l == nil || l.disabled || attempt.ipBucket == "" {
		return
	}
	l.recordKey("i:"+attempt.ipBucket, attempt.ipToken, true, l.maxFailuresPerIP, l.ipFailureWindow)
	if attempt.hasPair {
		l.recordKey("p:"+attempt.ipBucket+"\x00"+attempt.user, attempt.pairToken, true, l.maxFailuresPerPair, l.failureWindow)
	}
}

// RecordSuccessTracked clears per-(IP, user) failures and releases only attempt's
// own unexpired per-IP and per-(IP, user) in-flight slots.
func (l *LoginRateLimiter) RecordSuccessTracked(attempt LoginAttempt) {
	if l == nil || l.disabled || attempt.ipBucket == "" {
		return
	}
	l.releaseInFlightKey("i:"+attempt.ipBucket, attempt.ipToken, true)
	if !attempt.hasPair {
		return
	}
	l.clearPairFailuresAndReleaseInFlight("p:"+attempt.ipBucket+"\x00"+attempt.user, attempt.pairToken, true)
}

func (l *LoginRateLimiter) clearPairFailuresAndReleaseInFlight(key string, token int64, matchToken bool) {
	sh := &l.shards[rlShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	ent, ok := sh.entries[key]
	if !ok {
		return
	}
	nowNS := l.nowMonoNS()
	ent.timestamps = ent.timestamps[:0]
	ent.inFlight = pruneTimestamps(ent.inFlight, nowNS-l.inFlightTTL.Nanoseconds())
	ent.inFlight = removeInFlightSlot(ent.inFlight, token, matchToken)
	if len(ent.inFlight) == 0 {
		if ent.ringPos >= 0 && ent.ringPos < len(sh.ring) && sh.ring[ent.ringPos] == key {
			sh.ring[ent.ringPos] = ""
		}
		delete(sh.entries, key)
		return
	}
	ent.lastTouch = nowNS
}

// BeginAttempt atomically checks the sliding-window limits and reserves an
// in-flight attempt slot for (clientIP, username) and clientIP so parallel
// requests cannot bypass the limit before bcrypt verification finishes.
func (l *LoginRateLimiter) BeginAttempt(clientIP, username string) (bool, time.Duration) {
	_, ok, retry := l.BeginAttemptTracked(clientIP, username)
	return ok, retry
}

// EndAttempt releases an in-flight attempt reservation without recording a
// failure or clearing prior failures (for example on request cancellation or
// internal error before password verification completes).
func (l *LoginRateLimiter) EndAttempt(clientIP, username string) {
	if l == nil || l.disabled {
		return
	}
	ipBucket := PasskeyIPBucket(clientIP)
	user := strings.ToLower(strings.TrimSpace(username))

	l.releaseInFlightKey("i:"+ipBucket, 0, false)
	if user != "" || ipBucket != "unknown" {
		l.releaseInFlightKey("p:"+ipBucket+"\x00"+user, 0, false)
	}
}

// RecordFailure records a failed authentication attempt for (clientIP, username)
// and consumes one pending in-flight reservation if present.
func (l *LoginRateLimiter) RecordFailure(clientIP, username string) {
	if l == nil || l.disabled {
		return
	}
	ipBucket := PasskeyIPBucket(clientIP)
	user := strings.ToLower(strings.TrimSpace(username))

	l.recordKey("i:"+ipBucket, 0, false, l.maxFailuresPerIP, l.ipFailureWindow)
	if user != "" || ipBucket != "unknown" {
		l.recordKey("p:"+ipBucket+"\x00"+user, 0, false, l.maxFailuresPerPair, l.failureWindow)
	}
}

// RecordSuccess clears the per-(clientIP, username) failure window after a
// successful authentication and releases one in-flight reservation on clientIP
// and on the (clientIP, username) pair while preserving other concurrent slots.
func (l *LoginRateLimiter) RecordSuccess(clientIP, username string) {
	if l == nil || l.disabled {
		return
	}
	ipBucket := PasskeyIPBucket(clientIP)
	user := strings.ToLower(strings.TrimSpace(username))
	l.releaseInFlightKey("i:"+ipBucket, 0, false)
	if user == "" && ipBucket == "unknown" {
		return
	}
	l.clearPairFailuresAndReleaseInFlight("p:"+ipBucket+"\x00"+user, 0, false)
}

// IsIPBlocked performs a read-only check of whether clientIP (normalized with
// IPv6 /64 prefix bucketing and an "unknown" fallback for empty IPs) has
// reached its per-IP failure limit without allocating ring slots or reserving
// in-flight capacity.
func (l *LoginRateLimiter) IsIPBlocked(clientIP string) (bool, time.Duration) {
	if l == nil || l.disabled || l.maxFailuresPerIP <= 0 || l.ipFailureWindow <= 0 {
		return false, 0
	}
	ip := PasskeyIPBucket(clientIP)
	key := "i:" + ip
	sh := &l.shards[rlShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	nowNS := l.nowMonoNS()
	ent, ok := sh.entries[key]
	if !ok {
		return false, 0
	}
	cutoff := nowNS - l.ipFailureWindow.Nanoseconds()
	inFlightCutoff := nowNS - l.inFlightTTL.Nanoseconds()
	ent.timestamps = pruneTimestamps(ent.timestamps, cutoff)
	ent.inFlight = pruneTimestamps(ent.inFlight, inFlightCutoff)
	if len(ent.timestamps) == 0 && len(ent.inFlight) == 0 {
		if ent.ringPos >= 0 && ent.ringPos < len(sh.ring) && sh.ring[ent.ringPos] == key {
			sh.ring[ent.ringPos] = ""
		}
		delete(sh.entries, key)
		return false, 0
	}
	if len(ent.timestamps)+len(ent.inFlight) < l.maxFailuresPerIP {
		return false, 0
	}
	retryNS := computeRetryAfterNS(
		ent.timestamps,
		ent.inFlight,
		l.maxFailuresPerIP,
		l.ipFailureWindow.Nanoseconds(),
		l.inFlightTTL.Nanoseconds(),
		nowNS,
	)
	return true, time.Duration(retryNS)
}

// AllowIPTracked reserves a per-IP in-flight slot and returns a tracked handle
// so a slow verification cannot evict a newer request's live reservation.
func (l *LoginRateLimiter) AllowIPTracked(clientIP string) (LoginAttempt, bool, time.Duration) {
	if l == nil || l.disabled {
		return LoginAttempt{}, true, 0
	}
	ip := PasskeyIPBucket(clientIP)
	tok, ok, retry := l.checkAndReserveKey("i:"+ip, l.maxFailuresPerIP, l.ipFailureWindow)
	if !ok {
		return LoginAttempt{}, false, retry
	}
	return LoginAttempt{ipBucket: ip, ipToken: tok}, true, 0
}

// RecordIPSuccessForUser releases attempt's tracked per-IP in-flight slot and
// clears prior per-(IP, user) failure history without disturbing any sibling
// in-flight reservations for that pair.
func (l *LoginRateLimiter) RecordIPSuccessForUser(attempt LoginAttempt, username string) {
	if l == nil || l.disabled || attempt.ipBucket == "" {
		return
	}
	l.releaseInFlightKey("i:"+attempt.ipBucket, attempt.ipToken, true)
	user := strings.ToLower(strings.TrimSpace(username))
	if user == "" && attempt.ipBucket == "unknown" {
		return
	}
	key := "p:" + attempt.ipBucket + "\x00" + user
	sh := &l.shards[rlShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	ent, ok := sh.entries[key]
	if !ok {
		return
	}
	nowNS := l.nowMonoNS()
	ent.timestamps = ent.timestamps[:0]
	ent.inFlight = pruneTimestamps(ent.inFlight, nowNS-l.inFlightTTL.Nanoseconds())
	if len(ent.inFlight) == 0 {
		if ent.ringPos >= 0 && ent.ringPos < len(sh.ring) && sh.ring[ent.ringPos] == key {
			sh.ring[ent.ringPos] = ""
		}
		delete(sh.entries, key)
		return
	}
	ent.lastTouch = nowNS
}

func removeInFlightSlot(inFlight []int64, token int64, matchToken bool) []int64 {
	if len(inFlight) == 0 {
		return inFlight
	}
	if matchToken {
		for idx, ts := range inFlight {
			if ts == token {
				n := copy(inFlight[idx:], inFlight[idx+1:])
				return inFlight[:idx+n]
			}
		}
		return inFlight
	}
	n := copy(inFlight, inFlight[1:])
	return inFlight[:n]
}

func (l *LoginRateLimiter) checkAndReserveKey(key string, limit int, window time.Duration) (int64, bool, time.Duration) {
	if limit <= 0 || window <= 0 {
		return 0, true, 0
	}
	sh := &l.shards[rlShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	nowNS := l.nowMonoNS()
	cutoff := nowNS - window.Nanoseconds()
	inFlightCutoff := nowNS - l.inFlightTTL.Nanoseconds()

	ent, ok := sh.entries[key]
	if ok {
		ent.timestamps = pruneTimestamps(ent.timestamps, cutoff)
		ent.inFlight = pruneTimestamps(ent.inFlight, inFlightCutoff)
		ent.limit = limit
		ent.windowNS = window.Nanoseconds()

		if len(ent.timestamps)+len(ent.inFlight) >= limit {
			retryNS := computeRetryAfterNS(
				ent.timestamps,
				ent.inFlight,
				limit,
				window.Nanoseconds(),
				l.inFlightTTL.Nanoseconds(),
				nowNS,
			)
			return 0, false, time.Duration(retryNS)
		}
		ent.inFlight = append(ent.inFlight, nowNS)
		ent.lastTouch = nowNS
		return nowNS, true, 0
	}

	slot := l.allocateSlotLocked(sh, nowNS)
	sh.ring[slot] = key
	sh.entries[key] = &rlEntry{
		inFlight:  []int64{nowNS},
		limit:     limit,
		windowNS:  window.Nanoseconds(),
		lastTouch: nowNS,
		ringPos:   slot,
	}
	return nowNS, true, 0
}

func (l *LoginRateLimiter) releaseInFlightKey(key string, token int64, matchToken bool) {
	sh := &l.shards[rlShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	nowNS := l.nowMonoNS()
	ent, ok := sh.entries[key]
	if !ok {
		return
	}
	ent.inFlight = pruneTimestamps(ent.inFlight, nowNS-l.inFlightTTL.Nanoseconds())
	ent.inFlight = removeInFlightSlot(ent.inFlight, token, matchToken)
	if ent.windowNS > 0 {
		ent.timestamps = pruneTimestamps(ent.timestamps, nowNS-ent.windowNS)
	}
	if len(ent.timestamps) == 0 && len(ent.inFlight) == 0 {
		if ent.ringPos >= 0 && ent.ringPos < len(sh.ring) && sh.ring[ent.ringPos] == key {
			sh.ring[ent.ringPos] = ""
		}
		delete(sh.entries, key)
	}
}

func (l *LoginRateLimiter) recordKey(key string, token int64, matchToken bool, limit int, window time.Duration) {
	sh := &l.shards[rlShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	nowNS := l.nowMonoNS()
	cutoff := nowNS - window.Nanoseconds()
	inFlightCutoff := nowNS - l.inFlightTTL.Nanoseconds()
	ent, ok := sh.entries[key]
	if !ok {
		slot := l.allocateSlotLocked(sh, nowNS)
		sh.ring[slot] = key
		ent = &rlEntry{
			timestamps: []int64{nowNS},
			limit:      limit,
			windowNS:   window.Nanoseconds(),
			lastTouch:  nowNS,
			ringPos:    slot,
		}
		sh.entries[key] = ent
		return
	}
	ent.timestamps = pruneTimestamps(ent.timestamps, cutoff)
	ent.inFlight = pruneTimestamps(ent.inFlight, inFlightCutoff)
	ent.inFlight = removeInFlightSlot(ent.inFlight, token, matchToken)
	ent.timestamps = append(ent.timestamps, nowNS)
	ent.limit = limit
	ent.windowNS = window.Nanoseconds()
	ent.lastTouch = nowNS
}

// allocateSlotLocked selects a ring slot to insert a new key, preferring:
//  1. an empty or stale slot,
//  2. an expired entry (zero active failures and zero active in-flight attempts),
//  3. a non-locked-out entry (active failures < limit),
//  4. only falling back to evicting an active lockout if every slot in the shard
//     is actively locked out.
func (l *LoginRateLimiter) allocateSlotLocked(sh *rlShard, nowNS int64) int {
	n := len(sh.ring)
	inFlightCutoff := nowNS - l.inFlightTTL.Nanoseconds()
	firstNonLocked := -1

	for offset := 0; offset < n; offset++ {
		idx := (sh.head + offset) % n
		oldKey := sh.ring[idx]
		if oldKey == "" {
			sh.head = (idx + 1) % n
			return idx
		}
		oldEnt, exists := sh.entries[oldKey]
		if !exists || oldEnt.ringPos != idx {
			sh.ring[idx] = ""
			sh.head = (idx + 1) % n
			return idx
		}
		if oldEnt.windowNS > 0 {
			oldEnt.timestamps = pruneTimestamps(oldEnt.timestamps, nowNS-oldEnt.windowNS)
		}
		oldEnt.inFlight = pruneTimestamps(oldEnt.inFlight, inFlightCutoff)
		if len(oldEnt.timestamps) == 0 && len(oldEnt.inFlight) == 0 {
			delete(sh.entries, oldKey)
			sh.ring[idx] = ""
			sh.head = (idx + 1) % n
			return idx
		}
		if firstNonLocked < 0 && (oldEnt.limit <= 0 || len(oldEnt.timestamps)+len(oldEnt.inFlight) < oldEnt.limit) {
			firstNonLocked = idx
		}
	}

	chosen := sh.head
	if firstNonLocked >= 0 {
		chosen = firstNonLocked
	}
	if oldKey := sh.ring[chosen]; oldKey != "" {
		if oldEnt, exists := sh.entries[oldKey]; exists && oldEnt.ringPos == chosen {
			delete(sh.entries, oldKey)
		}
	}
	sh.head = (chosen + 1) % n
	return chosen
}

// AuthenticateWithRateLimit enforces failed-login rate limiting around svc.Authenticate
// for both native /api/v1 and compatibility protocol adapters. When rate-limited,
// it returns ErrRateLimited alongside the retry-after duration.
func (l *LoginRateLimiter) AuthenticateWithRateLimit(
	ctx context.Context,
	svc *Service,
	r *http.Request,
	username, password, clientName, deviceID, protocol string,
	ttl time.Duration,
) (rawToken string, principal Principal, retryAfter time.Duration, err error) {
	var clientIP string
	if l != nil {
		clientIP = l.ClientIP(r)
	}
	return l.AuthenticateWithClientIP(ctx, svc, clientIP, username, password, clientName, deviceID, protocol, ttl)
}

// AuthenticateWithClientIP enforces failed-login rate limiting using an
// explicitly resolved canonical clientIP so callers sharing a trusted-proxy
// resolver across password and Passkey endpoints always key identical IP buckets.
func (l *LoginRateLimiter) AuthenticateWithClientIP(
	ctx context.Context,
	svc *Service,
	clientIP string,
	username, password, clientName, deviceID, protocol string,
	ttl time.Duration,
) (rawToken string, principal Principal, retryAfter time.Duration, err error) {
	return l.AuthenticateWithClientIPOptions(ctx, svc, clientIP, username, password, clientName, deviceID, protocol, ttl, AuthenticateOptions{})
}

// AuthenticateWithClientIPOptions enforces failed-login rate limiting with
// optional post-credential policy checks (such as RequireAdmin).
func (l *LoginRateLimiter) AuthenticateWithClientIPOptions(
	ctx context.Context,
	svc *Service,
	clientIP string,
	username, password, clientName, deviceID, protocol string,
	ttl time.Duration,
	opts AuthenticateOptions,
) (rawToken string, principal Principal, retryAfter time.Duration, err error) {
	var attempt LoginAttempt
	if l != nil {
		var (
			ok bool
			ra time.Duration
		)
		attempt, ok, ra = l.BeginAttemptTracked(clientIP, username)
		if !ok {
			return "", Principal{}, ra, ErrRateLimited
		}
	}
	rawToken, principal, err = svc.AuthenticateWithOptions(ctx, username, password, clientName, deviceID, protocol, ttl, opts)
	if err != nil {
		if l != nil {
			if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrDisabled) || errors.Is(err, ErrPasskeyRequired) || errors.Is(err, ErrAdminRequired) {
				l.RecordFailureTracked(attempt)
			} else {
				l.EndAttemptTracked(attempt)
			}
		}
		return "", Principal{}, 0, err
	}
	if l != nil {
		l.RecordSuccessTracked(attempt)
	}
	return rawToken, principal, 0, nil
}

func pruneTimestamps(ts []int64, cutoff int64) []int64 {
	i := 0
	for i < len(ts) && ts[i] <= cutoff {
		i++
	}
	if i == 0 {
		return ts
	}
	if i >= len(ts) {
		return ts[:0]
	}
	n := copy(ts, ts[i:])
	return ts[:n]
}

func rlShardIndex(key string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h & (loginRateLimitShards - 1))
}

func normalizeClientIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		raw = raw[1 : len(raw)-1]
	}
	if ip := net.ParseIP(raw); ip != nil {
		return ip.String()
	}
	return strings.ToLower(raw)
}

// ClientIP extracts the canonical remote IP address from r.RemoteAddr without
// trusting spoofable client-supplied forwarding headers.
func ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	return normalizeClientIP(r.RemoteAddr)
}

// NewTrustedProxyIPResolver builds a proxy-aware client IP resolver honoring
// X-Forwarded-For / X-Real-IP strictly when r.RemoteAddr belongs to one of
// trustedProxies. Returns nil when trustedProxies is empty so callers fall back
// to raw r.RemoteAddr.
func NewTrustedProxyIPResolver(trustedProxies []string) func(*http.Request) string {
	prefixes := ParseTrustedProxyPrefixes(trustedProxies)
	if len(prefixes) == 0 {
		return nil
	}
	return func(r *http.Request) string {
		return ClientIPWithTrustedProxies(r, prefixes)
	}
}

// HasTrustedProxies reports whether this limiter was configured with explicit
// trusted reverse-proxy CIDRs/IPs.
func (l *LoginRateLimiter) HasTrustedProxies() bool {
	return l != nil && len(l.trustedProxies) > 0
}

// ClientIP extracts the canonical client IP for r, honoring X-Forwarded-For /
// X-Real-IP only when the direct peer r.RemoteAddr belongs to a configured
// TrustedProxies IP/CIDR. When no trusted proxies are configured, it falls back
// strictly to r.RemoteAddr.
func (l *LoginRateLimiter) ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if l == nil || len(l.trustedProxies) == 0 {
		return normalizeClientIP(r.RemoteAddr)
	}
	return ClientIPWithTrustedProxies(r, l.trustedProxies)
}

// ClientIPWithTrustedProxies extracts the client IP by walking all
// X-Forwarded-For header values right-to-left past trusted proxy hops (or
// falling back to the rightmost valid X-Real-IP) only if r.RemoteAddr is inside
// trusted.
func ClientIPWithTrustedProxies(r *http.Request, trusted []netip.Prefix) string {
	if r == nil {
		return ""
	}
	direct := normalizeClientIP(r.RemoteAddr)
	if len(trusted) == 0 {
		return direct
	}
	directAddr, err := netip.ParseAddr(direct)
	if err != nil || !IsTrustedProxyAddr(directAddr, trusted) {
		return direct
	}

	xffVals := r.Header.Values("X-Forwarded-For")
	for i := len(xffVals) - 1; i >= 0; i-- {
		parts := strings.Split(xffVals[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			cand := normalizeClientIP(parts[j])
			addr, parseErr := netip.ParseAddr(cand)
			if parseErr != nil {
				continue
			}
			if !IsTrustedProxyAddr(addr, trusted) {
				return addr.Unmap().WithZone("").String()
			}
		}
	}
	xriVals := r.Header.Values("X-Real-IP")
	for i := len(xriVals) - 1; i >= 0; i-- {
		parts := strings.Split(xriVals[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			xri := normalizeClientIP(parts[j])
			if xri == "" {
				continue
			}
			if addr, parseErr := netip.ParseAddr(xri); parseErr == nil {
				return addr.Unmap().WithZone("").String()
			}
		}
	}
	return direct
}

// ParseTrustedProxies parses a comma-separated list of IP addresses and/or CIDR
// ranges (e.g. "127.0.0.1/32,10.0.0.0/8,172.16.0.0/12") into canonical entries.
func ParseTrustedProxies(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := parseSingleProxyPrefix(part)
		if err != nil {
			return nil, err
		}
		out = append(out, p.String())
	}
	return out, nil
}

// ParseTrustedProxyPrefixes parses IP addresses and CIDR prefixes into canonical
// netip.Prefix entries, skipping blank or malformed entries.
func ParseTrustedProxyPrefixes(entries []string) []netip.Prefix {
	if len(entries) == 0 {
		return nil
	}
	out := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if p, err := parseSingleProxyPrefix(entry); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func parseSingleProxyPrefix(raw string) (netip.Prefix, error) {
	if strings.Contains(raw, "/") {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return netip.Prefix{}, err
		}
		return p.Masked(), nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Prefix{}, err
	}
	addr = addr.Unmap().WithZone("")
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// IsTrustedProxyAddr reports whether addr falls within any prefix in trusted.
func IsTrustedProxyAddr(addr netip.Addr, trusted []netip.Prefix) bool {
	addr = addr.Unmap().WithZone("")
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
