package identity

import (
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
	maxEntriesPerShard int
	trustedProxies     []netip.Prefix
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
		trustedProxies:     parseTrustedProxyPrefixes(cfg.TrustedProxies),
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
	if ent, ok := sh.entries[key]; ok {
		if ent.ringPos >= 0 && ent.ringPos < len(sh.ring) && sh.ring[ent.ringPos] == key {
			sh.ring[ent.ringPos] = ""
		}
		delete(sh.entries, key)
	}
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
		if ent.ringPos >= 0 && ent.ringPos < len(sh.ring) && sh.ring[ent.ringPos] == key {
			sh.ring[ent.ringPos] = ""
		}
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
		slot := sh.head
		if old := sh.ring[slot]; old != "" {
			if oldEnt, exists := sh.entries[old]; exists && oldEnt.ringPos == slot {
				delete(sh.entries, old)
			}
		}
		sh.ring[slot] = key
		sh.head = (slot + 1) % len(sh.ring)
		ent = &rlEntry{
			timestamps: []int64{nowNS},
			lastTouch:  nowNS,
			ringPos:    slot,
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

// ClientIPWithTrustedProxies extracts the client IP by walking X-Forwarded-For
// right-to-left past trusted proxy hops (or falling back to X-Real-IP) only if
// r.RemoteAddr is inside trusted.
func ClientIPWithTrustedProxies(r *http.Request, trusted []netip.Prefix) string {
	if r == nil {
		return ""
	}
	direct := normalizeClientIP(r.RemoteAddr)
	if len(trusted) == 0 {
		return direct
	}
	directAddr, err := netip.ParseAddr(direct)
	if err != nil || !isTrustedProxyAddr(directAddr, trusted) {
		return direct
	}

	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			cand := normalizeClientIP(parts[i])
			addr, parseErr := netip.ParseAddr(cand)
			if parseErr != nil {
				continue
			}
			if !isTrustedProxyAddr(addr, trusted) {
				return addr.Unmap().String()
			}
		}
	}
	if xri := normalizeClientIP(r.Header.Get("X-Real-IP")); xri != "" {
		if addr, parseErr := netip.ParseAddr(xri); parseErr == nil {
			return addr.Unmap().String()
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

func parseTrustedProxyPrefixes(entries []string) []netip.Prefix {
	if len(entries) == 0 {
		return nil
	}
	out := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		if p, err := parseSingleProxyPrefix(strings.TrimSpace(raw)); err == nil {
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
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

func isTrustedProxyAddr(addr netip.Addr, trusted []netip.Prefix) bool {
	addr = addr.Unmap()
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
