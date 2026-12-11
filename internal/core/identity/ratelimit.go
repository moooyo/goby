package identity

import (
	"net"
	"net/http"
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
	timestamps []int64 // UnixNano timestamps, monotonically non-decreasing
	lastTouch  int64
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
	maxEntriesPerShard int
	now                func() time.Time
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
	if cfg.MaxEntriesPerShard <= 0 {
		cfg.MaxEntriesPerShard = defaultLoginMaxEntriesPerShard
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	l := &LoginRateLimiter{
		disabled:           cfg.Disabled,
		maxFailuresPerPair: cfg.MaxFailuresPerPair,
		failureWindow:      cfg.FailureWindow,
		maxFailuresPerIP:   cfg.MaxFailuresPerIP,
		ipFailureWindow:    cfg.IPFailureWindow,
		maxEntriesPerShard: cfg.MaxEntriesPerShard,
		now:                nowFn,
	}
	for i := range l.shards {
		l.shards[i].entries = make(map[string]*rlEntry)
		l.shards[i].ring = make([]string, cfg.MaxEntriesPerShard)
	}
	return l
}

// Allow checks whether an authentication attempt from clientIP for username is
// currently permitted. When denied, retryAfter indicates how long the caller
// should wait before retrying.
func (l *LoginRateLimiter) Allow(clientIP, username string) (bool, time.Duration) {
	if l == nil || l.disabled {
		return true, 0
	}
	now := l.now().UTC()
	nowNS := now.UnixNano()
	ip := normalizeClientIP(clientIP)
	user := strings.ToLower(strings.TrimSpace(username))

	if ip != "" {
		if ok, retry := l.checkKey("i:"+ip, nowNS, l.maxFailuresPerIP, l.ipFailureWindow); !ok {
			return false, retry
		}
	}
	if ip != "" || user != "" {
		if ok, retry := l.checkKey("p:"+ip+"\x00"+user, nowNS, l.maxFailuresPerPair, l.failureWindow); !ok {
			return false, retry
		}
	}
	return true, 0
}

// RecordFailure records a failed authentication attempt for (clientIP, username).
func (l *LoginRateLimiter) RecordFailure(clientIP, username string) {
	if l == nil || l.disabled {
		return
	}
	nowNS := l.now().UTC().UnixNano()
	ip := normalizeClientIP(clientIP)
	user := strings.ToLower(strings.TrimSpace(username))

	if ip != "" {
		l.recordKey("i:"+ip, nowNS, l.ipFailureWindow)
	}
	if ip != "" || user != "" {
		l.recordKey("p:"+ip+"\x00"+user, nowNS, l.failureWindow)
	}
}

// RecordSuccess clears the per-(clientIP, username) failure window after a
// successful authentication.
func (l *LoginRateLimiter) RecordSuccess(clientIP, username string) {
	if l == nil || l.disabled {
		return
	}
	ip := normalizeClientIP(clientIP)
	user := strings.ToLower(strings.TrimSpace(username))
	if ip == "" && user == "" {
		return
	}
	key := "p:" + ip + "\x00" + user
	sh := &l.shards[rlShardIndex(key)]
	sh.mu.Lock()
	delete(sh.entries, key)
	sh.mu.Unlock()
}

func (l *LoginRateLimiter) checkKey(key string, nowNS int64, limit int, window time.Duration) (bool, time.Duration) {
	if limit <= 0 || window <= 0 {
		return true, 0
	}
	sh := &l.shards[rlShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	ent, ok := sh.entries[key]
	if !ok {
		return true, 0
	}
	cutoff := nowNS - window.Nanoseconds()
	ent.timestamps = pruneTimestamps(ent.timestamps, cutoff)
	if len(ent.timestamps) == 0 {
		delete(sh.entries, key)
		return true, 0
	}
	if len(ent.timestamps) < limit {
		return true, 0
	}
	oldest := ent.timestamps[0]
	retryNS := (oldest + window.Nanoseconds()) - nowNS
	if retryNS < int64(time.Second) {
		retryNS = int64(time.Second)
	}
	return false, time.Duration(retryNS)
}

func (l *LoginRateLimiter) recordKey(key string, nowNS int64, window time.Duration) {
	sh := &l.shards[rlShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	cutoff := nowNS - window.Nanoseconds()
	ent, ok := sh.entries[key]
	if !ok {
		if old := sh.ring[sh.head]; old != "" {
			delete(sh.entries, old)
		}
		sh.ring[sh.head] = key
		sh.head = (sh.head + 1) % len(sh.ring)
		ent = &rlEntry{
			timestamps: []int64{nowNS},
			lastTouch:  nowNS,
		}
		sh.entries[key] = ent
		return
	}
	ent.timestamps = pruneTimestamps(ent.timestamps, cutoff)
	ent.timestamps = append(ent.timestamps, nowNS)
	ent.lastTouch = nowNS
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
