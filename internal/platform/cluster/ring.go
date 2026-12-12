package cluster

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultVirtualNodes is the default number of consistent-hash virtual nodes per peer.
	DefaultVirtualNodes = 256
	// DefaultBreakerThreshold is the consecutive transport/5xx failures required to trip a peer open.
	DefaultBreakerThreshold = 2
	// DefaultBreakerCooldown is the open-circuit duration before allowing one half-open probe.
	DefaultBreakerCooldown = 15 * time.Second
	// DefaultHalfOpenTimeout is the maximum duration a half-open probe may remain
	// unsettled before allowing a fresh probe instead of permanently blocking the peer.
	DefaultHalfOpenTimeout = 15 * time.Second
)

// RingConfig configures a deterministic consistent-hash ring and per-peer circuit breaker.
type RingConfig struct {
	SelfURL          string
	PeerURLs         []string
	VirtualNodes     int
	BreakerThreshold int
	BreakerCooldown  time.Duration
	HalfOpenTimeout  time.Duration
	Now              func() time.Time
}

type ringPoint struct {
	hash uint64
	url  string
}

type circuitState uint8

const (
	circuitClosed circuitState = iota
	circuitOpen
	circuitHalfOpen
)

type peerHealth struct {
	state               circuitState
	consecutiveFailures int
	openUntil           time.Time
	halfOpenSince       time.Time
}

// Ring maps arbitrary string keys deterministically to cluster peer URLs using
// virtual-node consistent hashing and tracks per-peer Closed/Open/Half-Open
// circuit-breaker health state.
type Ring struct {
	selfURL          string
	virtualNodes     int
	breakerThreshold int
	breakerCooldown  time.Duration
	halfOpenTimeout  time.Duration
	now              func() time.Time

	mu     sync.RWMutex
	nodes  []string
	points []ringPoint
	health map[string]*peerHealth
}

// NewRing constructs a Ring with normalized unique peers and per-peer circuit state.
func NewRing(cfg RingConfig) *Ring {
	vnodes := cfg.VirtualNodes
	if vnodes <= 0 {
		vnodes = DefaultVirtualNodes
	}
	threshold := cfg.BreakerThreshold
	if threshold <= 0 {
		threshold = DefaultBreakerThreshold
	}
	cooldown := cfg.BreakerCooldown
	if cooldown <= 0 {
		cooldown = DefaultBreakerCooldown
	}
	halfOpenTimeout := cfg.HalfOpenTimeout
	if halfOpenTimeout <= 0 {
		halfOpenTimeout = DefaultHalfOpenTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	r := &Ring{
		selfURL:          NormalizePeerURL(cfg.SelfURL),
		virtualNodes:     vnodes,
		breakerThreshold: threshold,
		breakerCooldown:  cooldown,
		halfOpenTimeout:  halfOpenTimeout,
		now:              nowFn,
		health:           make(map[string]*peerHealth),
	}
	r.UpdatePeers(cfg.PeerURLs)
	return r
}

// ErrInvalidInternalURL is returned when a cluster node internal_url is not a
// clean http:// or https:// base URL with a non-empty host.
var ErrInvalidInternalURL = errors.New("cluster: invalid internal_url")

// NormalizePeerURL trims whitespace and trailing slashes from a peer base URL.
func NormalizePeerURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// ValidatePeerURL validates that raw is an http:// or https:// URL with a
// non-empty host and no control characters, returning its normalized form.
func ValidatePeerURL(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: contains control characters", ErrInvalidInternalURL)
	}
	trimmed := NormalizePeerURL(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty", ErrInvalidInternalURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidInternalURL, err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: scheme must be http or https (got %q)", ErrInvalidInternalURL, u.Scheme)
	}
	if strings.TrimSpace(u.Host) == "" || strings.TrimSpace(u.Hostname()) == "" {
		return "", fmt.Errorf("%w: missing host", ErrInvalidInternalURL)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: userinfo not allowed", ErrInvalidInternalURL)
	}
	u.Scheme = scheme
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

// SelfURL returns this node's normalized base URL.
func (r *Ring) SelfURL() string {
	if r == nil {
		return ""
	}
	return r.selfURL
}

// Peers returns a sorted copy of all unique normalized node URLs currently in the ring.
func (r *Ring) Peers() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.nodes) == 0 {
		return nil
	}
	out := make([]string, len(r.nodes))
	copy(out, r.nodes)
	return out
}

// UpdatePeers atomically rebuilds the consistent-hash ring with SelfURL plus
// peerURLs while preserving existing circuit-breaker health state for unchanged peers.
// When the normalized peer membership set is identical to the current ring, it
// skips re-hashing and sorting virtual nodes.
func (r *Ring) UpdatePeers(peerURLs []string) {
	if r == nil {
		return
	}
	seen := make(map[string]struct{}, len(peerURLs)+1)
	if r.selfURL != "" {
		seen[r.selfURL] = struct{}{}
	}
	for _, raw := range peerURLs {
		if u := NormalizePeerURL(raw); u != "" {
			seen[u] = struct{}{}
		}
	}

	nodes := make([]string, 0, len(seen))
	for u := range seen {
		nodes = append(nodes, u)
	}
	sort.Strings(nodes)

	if r.peersEqual(nodes) {
		return
	}

	points := make([]ringPoint, 0, len(nodes)*r.virtualNodes)
	for _, nodeURL := range nodes {
		for v := 0; v < r.virtualNodes; v++ {
			points = append(points, ringPoint{
				hash: hashRingKey(fmt.Sprintf("%s#%d", nodeURL, v)),
				url:  nodeURL,
			})
		}
	}
	sort.Slice(points, func(i, j int) bool {
		if points[i].hash != points[j].hash {
			return points[i].hash < points[j].hash
		}
		return points[i].url < points[j].url
	})

	r.mu.Lock()
	if slices.Equal(r.nodes, nodes) && (len(nodes) == 0 || len(r.points) == len(nodes)*r.virtualNodes) {
		r.mu.Unlock()
		return
	}
	r.nodes = nodes
	r.points = points
	for peer := range r.health {
		if _, ok := seen[peer]; !ok {
			delete(r.health, peer)
		}
	}
	r.mu.Unlock()
}

func (r *Ring) peersEqual(sortedNodes []string) bool {
	if r == nil {
		return len(sortedNodes) == 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Equal(r.nodes, sortedNodes) && (len(sortedNodes) == 0 || len(r.points) == len(sortedNodes)*r.virtualNodes)
}

// OwnerForKey returns the primary consistent-hash owner URL for key, or empty string if empty.
func (r *Ring) OwnerForKey(key string) string {
	if r == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.points) == 0 {
		return ""
	}
	idx := r.startIndexLocked(key)
	return r.points[idx].url
}

// OwnersForKey returns up to limit distinct clockwise candidate owner URLs starting
// from key's hash position on the ring. If limit < 0, all distinct peers are returned.
func (r *Ring) OwnersForKey(key string, limit int) []string {
	if r == nil || limit == 0 {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ownersLocked(key, limit, false, time.Time{})
}

// HealthyOwnersForKey returns up to limit distinct clockwise candidate owner URLs
// whose circuit breaker is closed or whose open cooldown has elapsed (eligible for
// a half-open probe). It does not mutate circuit state; callers should still call
// Allow/RecordSuccess/RecordFailure/ReleaseProbe for single-probe control.
func (r *Ring) HealthyOwnersForKey(key string, limit int) []string {
	if r == nil || limit == 0 {
		return nil
	}
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ownersLocked(key, limit, true, now)
}

func (r *Ring) ownersLocked(key string, limit int, onlyHealthy bool, now time.Time) []string {
	if len(r.points) == 0 || len(r.nodes) == 0 {
		return nil
	}
	want := limit
	if want < 0 || want > len(r.nodes) {
		want = len(r.nodes)
	}

	start := r.startIndexLocked(key)
	out := make([]string, 0, want)
	seen := make(map[string]struct{}, want)
	n := len(r.points)
	for offset := 0; offset < n && len(out) < want; offset++ {
		u := r.points[(start+offset)%n].url
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		if onlyHealthy && !r.isCandidateHealthyLocked(u, now) {
			continue
		}
		out = append(out, u)
	}
	return out
}

func (r *Ring) startIndexLocked(key string) int {
	target := hashRingKey(key)
	idx := sort.Search(len(r.points), func(i int) bool {
		return r.points[i].hash >= target
	})
	if idx == len(r.points) {
		return 0
	}
	return idx
}

func (r *Ring) isCandidateHealthyLocked(peer string, now time.Time) bool {
	if peer == "" {
		return false
	}
	if peer == r.selfURL {
		return true
	}
	h, ok := r.health[peer]
	if !ok {
		return true
	}
	switch h.state {
	case circuitClosed:
		return true
	case circuitOpen:
		return !now.Before(h.openUntil)
	case circuitHalfOpen:
		return !h.halfOpenSince.IsZero() && !now.Before(h.halfOpenSince.Add(r.halfOpenTimeout))
	default:
		return true
	}
}

// Allow checks whether requests to peerURL are currently permitted by its circuit
// breaker. When an open circuit's cooldown has elapsed (or an unsettled half-open
// probe has exceeded HalfOpenTimeout), exactly one concurrent caller receives
// (true, true) and transitions the peer to half-open until RecordSuccess,
// RecordFailure, or ReleaseProbe is called.
func (r *Ring) Allow(peerURL string) (allowed bool, isProbe bool) {
	if r == nil {
		return false, false
	}
	peer := NormalizePeerURL(peerURL)
	if peer == "" {
		return false, false
	}
	if peer == r.selfURL {
		return true, false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	h, ok := r.health[peer]
	if !ok {
		return true, false
	}
	now := r.now()
	switch h.state {
	case circuitClosed:
		return true, false
	case circuitOpen:
		if now.Before(h.openUntil) {
			return false, false
		}
		h.state = circuitHalfOpen
		h.halfOpenSince = now
		return true, true
	case circuitHalfOpen:
		if !h.halfOpenSince.IsZero() && !now.Before(h.halfOpenSince.Add(r.halfOpenTimeout)) {
			h.halfOpenSince = now
			return true, true
		}
		return false, false
	default:
		return true, false
	}
}

// RecordSuccess closes peerURL's circuit breaker and clears consecutive failure counts.
func (r *Ring) RecordSuccess(peerURL string) {
	if r == nil {
		return
	}
	peer := NormalizePeerURL(peerURL)
	if peer == "" || peer == r.selfURL {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	h, ok := r.health[peer]
	if !ok {
		return
	}
	h.state = circuitClosed
	h.consecutiveFailures = 0
	h.openUntil = time.Time{}
	h.halfOpenSince = time.Time{}
}

// RecordFailure records a transport/5xx failure for peerURL, opening the circuit
// once BreakerThreshold consecutive failures occur (or immediately if a half-open
// probe fails).
func (r *Ring) RecordFailure(peerURL string) {
	if r == nil {
		return
	}
	peer := NormalizePeerURL(peerURL)
	if peer == "" || peer == r.selfURL {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	h, ok := r.health[peer]
	if !ok {
		h = &peerHealth{}
		r.health[peer] = h
	}
	if h.state == circuitHalfOpen {
		h.state = circuitOpen
		h.openUntil = r.now().Add(r.breakerCooldown)
		h.halfOpenSince = time.Time{}
		return
	}
	h.consecutiveFailures++
	if h.consecutiveFailures >= r.breakerThreshold {
		h.state = circuitOpen
		h.openUntil = r.now().Add(r.breakerCooldown)
		h.halfOpenSince = time.Time{}
	}
}

// ReleaseProbe returns an unsettled half-open probe (for example, cancelled by
// caller context) back to open state with an expired cooldown so the next request
// can immediately probe again without prematurely penalizing the peer.
func (r *Ring) ReleaseProbe(peerURL string) {
	if r == nil {
		return
	}
	peer := NormalizePeerURL(peerURL)
	if peer == "" || peer == r.selfURL {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	h, ok := r.health[peer]
	if !ok || h.state != circuitHalfOpen {
		return
	}
	h.state = circuitOpen
	h.openUntil = time.Time{}
	h.halfOpenSince = time.Time{}
}

func hashRingKey(s string) uint64 {
	sum := sha256.Sum256([]byte(s))
	return binary.BigEndian.Uint64(sum[:8])
}
