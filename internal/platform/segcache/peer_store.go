package segcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const (
	// InternalSegmentPathPrefix is the HTTP route prefix for HMAC-authenticated
	// peer-to-peer segment fetches and write-through replication across cluster nodes.
	InternalSegmentPathPrefix = "/internal/v1/segments/"

	defaultPeerFetchTimeout        = 1500 * time.Millisecond
	defaultPeerReplicateWorkers    = 8
	defaultPeerBreakerThreshold    = 2
	defaultPeerBreakerCooldown     = 15 * time.Second
	peerVirtualNodes               = 64
)

var _ Store = (*PeerStore)(nil)

// PeerConfig configures consistent-hashed peer-to-peer LAN segment fetching,
// write-through owner replication, and per-peer health circuit breaking.
type PeerConfig struct {
	SelfURL              string
	PeerURLs             []string
	Auth                 *workerwire.Authenticator
	NodeID               string
	HTTPClient           *http.Client
	FetchTimeout         time.Duration
	ReplicateTimeout     time.Duration
	ReplicateConcurrency int
	SyncReplicate        bool
	BreakerThreshold     int
	BreakerCooldown      time.Duration
	Now                  func() time.Time
}

type ringPoint struct {
	hash uint64
	url  string
}

type peerCircuitState uint8

const (
	circuitClosed peerCircuitState = iota
	circuitOpen
	circuitHalfOpen
)

type peerHealth struct {
	state               peerCircuitState
	consecutiveFailures int
	openUntil           time.Time
}

// PeerStore wraps a local segcache.Store (e.g. RingStore or TieredStore) with
// deterministic consistent-hashed peer-to-peer segment fetching, write-through
// replication to asset owners, and per-peer health circuit breaking over
// HMAC-signed internal HTTP endpoints.
type PeerStore struct {
	local            Store
	selfURL          string
	ring             []ringPoint
	auth             *workerwire.Authenticator
	nodeID           string
	httpClient       *http.Client
	fetchTimeout     time.Duration
	replicateTimeout time.Duration
	syncReplicate    bool
	breakerThreshold int
	breakerCooldown  time.Duration
	now              func() time.Time

	repSem chan struct{}
	repWG  sync.WaitGroup

	healthMu sync.Mutex
	health   map[string]*peerHealth

	flights  *flightGroup
	peerHits atomic.Int64
}

// NewPeerStore wraps local with consistent-hashed peer fetching and write-through
// replication across SelfURL and PeerURLs (64 virtual nodes per unique peer).
// When local is nil, a default 256 MiB RingStore is created.
func NewPeerStore(local Store, cfg PeerConfig) (*PeerStore, error) {
	if local == nil {
		var err error
		local, err = NewRingStore(256<<20, "")
		if err != nil {
			return nil, err
		}
	}

	selfURL := normalizePeerURL(cfg.SelfURL)
	seen := make(map[string]struct{}, len(cfg.PeerURLs)+1)
	if selfURL != "" {
		seen[selfURL] = struct{}{}
	}
	for _, raw := range cfg.PeerURLs {
		if u := normalizePeerURL(raw); u != "" {
			seen[u] = struct{}{}
		}
	}

	nodes := make([]string, 0, len(seen))
	for u := range seen {
		nodes = append(nodes, u)
	}
	sort.Strings(nodes)

	ring := make([]ringPoint, 0, len(nodes)*peerVirtualNodes)
	for _, nodeURL := range nodes {
		for v := 0; v < peerVirtualNodes; v++ {
			ring = append(ring, ringPoint{
				hash: fnv64a(fmt.Sprintf("%s#%d", nodeURL, v)),
				url:  nodeURL,
			})
		}
	}
	sort.Slice(ring, func(i, j int) bool {
		if ring[i].hash != ring[j].hash {
			return ring[i].hash < ring[j].hash
		}
		return ring[i].url < ring[j].url
	})

	nodeID := strings.TrimSpace(cfg.NodeID)
	if nodeID == "" {
		nodeID = selfURL
	}
	if nodeID == "" {
		nodeID = "goby-node"
	}

	timeout := cfg.FetchTimeout
	if timeout <= 0 {
		timeout = defaultPeerFetchTimeout
	}

	repTimeout := cfg.ReplicateTimeout
	if repTimeout <= 0 {
		repTimeout = timeout
	}

	repConcurrency := cfg.ReplicateConcurrency
	if repConcurrency <= 0 {
		repConcurrency = defaultPeerReplicateWorkers
	}

	breakerThreshold := cfg.BreakerThreshold
	if breakerThreshold <= 0 {
		breakerThreshold = defaultPeerBreakerThreshold
	}

	breakerCooldown := cfg.BreakerCooldown
	if breakerCooldown <= 0 {
		breakerCooldown = defaultPeerBreakerCooldown
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}

	return &PeerStore{
		local:            local,
		selfURL:          selfURL,
		ring:             ring,
		auth:             cfg.Auth,
		nodeID:           nodeID,
		httpClient:       hc,
		fetchTimeout:     timeout,
		replicateTimeout: repTimeout,
		syncReplicate:    cfg.SyncReplicate,
		breakerThreshold: breakerThreshold,
		breakerCooldown:  breakerCooldown,
		now:              nowFn,
		repSem:           make(chan struct{}, repConcurrency),
		health:           make(map[string]*peerHealth),
		flights:          newFlightGroup(),
	}, nil
}

// OwnerURL returns the deterministic consistent-hash owner URL for assetID.
func (s *PeerStore) OwnerURL(assetID int64) string {
	if len(s.ring) == 0 {
		return ""
	}
	target := fnv64a(fmt.Sprintf("asset:%d", assetID))
	idx := sort.Search(len(s.ring), func(i int) bool {
		return s.ring[i].hash >= target
	})
	if idx == len(s.ring) {
		idx = 0
	}
	return s.ring[idx].url
}

// Get checks local first. On miss, if OwnerURL(key.AssetID) is a remote peer,
// it issues an HMAC-signed GET to the owner peer, backfills local on HTTP 200,
// and gracefully returns ErrNotFound on 404, open circuit, timeout, or peer error.
func (s *PeerStore) Get(ctx context.Context, key SegmentKey) ([]byte, error) {
	data, err := s.local.Get(ctx, key)
	if err == nil {
		return data, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, peerErr := s.fetchFromPeer(ctx, key)
	if peerErr == nil && len(data) > 0 {
		_ = s.local.Put(ctx, key, data)
		s.peerHits.Add(1)
		return data, nil
	}
	return nil, ErrNotFound
}

// Put writes to the underlying local store first and replicates write-through
// to the remote consistent-hash owner when this node is not the owner.
func (s *PeerStore) Put(ctx context.Context, key SegmentKey, data []byte) error {
	if err := s.local.Put(ctx, key, data); err != nil {
		return err
	}
	s.replicateToOwner(ctx, key, data)
	return nil
}

// GetOrCompute checks local first, then coalesces concurrent callers via
// reference-counted singleflight. Inside the flight it attempts a peer fetch
// before invoking compute, backfilling local on peer hit, or writing local and
// replicating to the remote owner after local compute.
func (s *PeerStore) GetOrCompute(ctx context.Context, key SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	if data, err := s.local.Get(ctx, key); err == nil {
		return data, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return s.flights.Do(ctx, key.String(), func(computeCtx context.Context) ([]byte, error) {
		if data, err := s.local.Get(computeCtx, key); err == nil {
			return data, nil
		}
		if data, err := s.fetchFromPeer(computeCtx, key); err == nil && len(data) > 0 {
			_ = s.local.Put(computeCtx, key, data)
			s.peerHits.Add(1)
			return data, nil
		}
		if err := computeCtx.Err(); err != nil {
			return nil, err
		}
		data, err := compute(computeCtx)
		if err == nil && len(data) > 0 {
			_ = s.local.Put(computeCtx, key, data)
			s.replicateToOwner(computeCtx, key, data)
		}
		return data, err
	})
}

// WaitReplications blocks until all currently in-flight asynchronous owner
// replications complete or ctx expires.
func (s *PeerStore) WaitReplications(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.repWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// DeletePrefix delegates directly to the underlying local store.
func (s *PeerStore) DeletePrefix(ctx context.Context, assetID int64, mediaRevision int32) error {
	return s.local.DeletePrefix(ctx, assetID, mediaRevision)
}

// Stats returns local store counters enriched with peer coalescing and hit metrics.
func (s *PeerStore) Stats() Stats {
	st := s.local.Stats()
	st.Coalesced += s.flights.Coalesced()
	st.PeerHits += s.peerHits.Load()
	return st
}

// ServeInternalSegment handles HMAC-authenticated peer requests at
// /internal/v1/segments/{assetID}/{mediaRev}/{profileHash}/{track}/{index}.
// GET reads strictly from the local store; PUT writes strictly to the local
// store (bounded to maxSegmentBytes) without recursive fan-out.
func (s *PeerStore) ServeInternalSegment(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch r.Method {
	case http.MethodGet:
		if _, err := s.auth.VerifyRequest(r, "", s.now().UTC()); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		key, err := parseInternalSegmentPath(r)
		if err != nil {
			http.Error(w, "invalid segment key", http.StatusBadRequest)
			return
		}
		data, err := s.local.Get(r.Context(), key)
		if err != nil || len(data) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	case http.MethodPut:
		// Fast-reject unauthenticated callers before reading the request body.
		if r.Header.Get(workerwire.HeaderWorkerID) == "" ||
			r.Header.Get(workerwire.HeaderTimestamp) == "" ||
			r.Header.Get(workerwire.HeaderNonce) == "" ||
			r.Header.Get(workerwire.HeaderSignature) == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		key, err := parseInternalSegmentPath(r)
		if err != nil {
			http.Error(w, "invalid segment key", http.StatusBadRequest)
			return
		}
		if r.ContentLength > maxSegmentBytes {
			http.Error(w, "segment too large", http.StatusRequestEntityTooLarge)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, maxSegmentBytes+1))
		if err != nil {
			http.Error(w, "read body failed", http.StatusBadRequest)
			return
		}
		if int64(len(data)) > maxSegmentBytes {
			http.Error(w, "segment too large", http.StatusRequestEntityTooLarge)
			return
		}
		if len(data) == 0 {
			http.Error(w, "empty segment", http.StatusBadRequest)
			return
		}
		if _, err := s.auth.VerifyRequest(r, sha256Hex(data), s.now().UTC()); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err := s.local.Put(r.Context(), key, data); err != nil {
			http.Error(w, "store segment failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		if _, err := s.auth.VerifyRequest(r, "", s.now().UTC()); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *PeerStore) replicateToOwner(ctx context.Context, key SegmentKey, data []byte) {
	owner := s.OwnerURL(key.AssetID)
	if owner == "" || owner == s.selfURL || s.auth == nil || len(data) == 0 || int64(len(data)) > maxSegmentBytes {
		return
	}
	if s.syncReplicate {
		s.pushToPeer(ctx, owner, key, data)
		return
	}

	select {
	case s.repSem <- struct{}{}:
		cp := append([]byte(nil), data...)
		s.repWG.Add(1)
		go func() {
			defer func() {
				<-s.repSem
				s.repWG.Done()
			}()
			s.pushToPeer(context.Background(), owner, key, cp)
		}()
	default:
		// Bounded worker pool saturated; skip async replication to keep hot path non-blocking.
	}
}

func (s *PeerStore) pushToPeer(ctx context.Context, owner string, key SegmentKey, data []byte) bool {
	allowed, isProbe := s.allowPeer(owner)
	if !allowed {
		return false
	}
	settled := false
	defer func() {
		if isProbe && !settled {
			s.releaseHalfOpenProbe(owner)
		}
	}()

	repCtx, cancel := context.WithTimeout(ctx, s.replicateTimeout)
	defer cancel()

	reqURL := owner + internalSegmentPath(key)
	req, err := http.NewRequestWithContext(repCtx, http.MethodPut, reqURL, bytes.NewReader(data))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.ContentLength = int64(len(data))
	if err := s.auth.SignRequest(req, s.nodeID, sha256Hex(data), s.now().UTC()); err != nil {
		return false
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		// Record failure on transport/peer-timeout errors; ignore caller context cancellation/deadline.
		if ctx.Err() == nil {
			s.recordPeerFailure(owner)
			settled = true
		}
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))

	if resp.StatusCode >= http.StatusInternalServerError {
		s.recordPeerFailure(owner)
		settled = true
		return false
	}
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		s.recordPeerSuccess(owner)
		settled = true
		return true
	}
	return false
}

func (s *PeerStore) fetchFromPeer(ctx context.Context, key SegmentKey) ([]byte, error) {
	owner := s.OwnerURL(key.AssetID)
	if owner == "" || owner == s.selfURL || s.auth == nil {
		return nil, ErrNotFound
	}

	allowed, isProbe := s.allowPeer(owner)
	if !allowed {
		return nil, ErrNotFound
	}
	settled := false
	defer func() {
		if isProbe && !settled {
			s.releaseHalfOpenProbe(owner)
		}
	}()

	fetchCtx, cancel := context.WithTimeout(ctx, s.fetchTimeout)
	defer cancel()

	reqURL := owner + internalSegmentPath(key)
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, ErrNotFound
	}
	if err := s.auth.SignRequest(req, s.nodeID, "", s.now().UTC()); err != nil {
		return nil, ErrNotFound
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		// Record failure on transport/peer-timeout errors; ignore caller context cancellation/deadline.
		if ctx.Err() == nil {
			s.recordPeerFailure(owner)
			settled = true
		}
		return nil, ErrNotFound
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= http.StatusInternalServerError {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		s.recordPeerFailure(owner)
		settled = true
		return nil, ErrNotFound
	}
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		s.recordPeerSuccess(owner)
		settled = true
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, ErrNotFound
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSegmentBytes+1))
	if err != nil {
		s.recordPeerFailure(owner)
		settled = true
		return nil, ErrNotFound
	}
	s.recordPeerSuccess(owner)
	settled = true
	if len(data) == 0 || int64(len(data)) > maxSegmentBytes {
		return nil, ErrNotFound
	}
	return data, nil
}

func (s *PeerStore) allowPeer(peer string) (allowed bool, isProbe bool) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()

	h, ok := s.health[peer]
	if !ok {
		return true, false
	}
	switch h.state {
	case circuitClosed:
		return true, false
	case circuitOpen:
		if s.now().Before(h.openUntil) {
			return false, false
		}
		h.state = circuitHalfOpen
		return true, true
	case circuitHalfOpen:
		return false, false
	default:
		return true, false
	}
}

func (s *PeerStore) recordPeerSuccess(peer string) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()

	h, ok := s.health[peer]
	if !ok {
		return
	}
	h.state = circuitClosed
	h.consecutiveFailures = 0
	h.openUntil = time.Time{}
}

func (s *PeerStore) recordPeerFailure(peer string) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()

	h, ok := s.health[peer]
	if !ok {
		h = &peerHealth{}
		s.health[peer] = h
	}
	if h.state == circuitHalfOpen {
		h.state = circuitOpen
		h.openUntil = s.now().Add(s.breakerCooldown)
		return
	}
	h.consecutiveFailures++
	if h.consecutiveFailures >= s.breakerThreshold {
		h.state = circuitOpen
		h.openUntil = s.now().Add(s.breakerCooldown)
	}
}

func (s *PeerStore) releaseHalfOpenProbe(peer string) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()

	h, ok := s.health[peer]
	if !ok || h.state != circuitHalfOpen {
		return
	}
	h.state = circuitOpen
	h.openUntil = time.Time{}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func internalSegmentPath(key SegmentKey) string {
	return fmt.Sprintf("%s%d/%d/%s/%s/%d",
		InternalSegmentPathPrefix,
		key.AssetID,
		key.MediaRevision,
		url.PathEscape(key.ProfileHash),
		url.PathEscape(key.Track),
		key.Index,
	)
}

func parseInternalSegmentPath(r *http.Request) (SegmentKey, error) {
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, InternalSegmentPathPrefix) {
		return SegmentKey{}, errors.New("segcache: unexpected internal segment path")
	}
	rest := strings.TrimPrefix(escaped, InternalSegmentPathPrefix)
	parts := strings.Split(rest, "/")
	if len(parts) != 5 {
		return SegmentKey{}, errors.New("segcache: malformed segment path")
	}

	assetID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return SegmentKey{}, err
	}
	mediaRev64, err := strconv.ParseInt(parts[1], 10, 32)
	if err != nil {
		return SegmentKey{}, err
	}
	profileHash, err := url.PathUnescape(parts[2])
	if err != nil || profileHash == "" {
		return SegmentKey{}, errors.New("segcache: invalid profile hash")
	}
	track, err := url.PathUnescape(parts[3])
	if err != nil || track == "" {
		return SegmentKey{}, errors.New("segcache: invalid track")
	}
	index, err := strconv.Atoi(parts[4])
	if err != nil || index < -1 {
		return SegmentKey{}, errors.New("segcache: invalid segment index")
	}

	return SegmentKey{
		AssetID:       assetID,
		MediaRevision: int32(mediaRev64),
		ProfileHash:   profileHash,
		Track:         track,
		Index:         index,
	}, nil
}

func normalizePeerURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func fnv64a(s string) uint64 {
	sum := sha256.Sum256([]byte(s))
	return binary.BigEndian.Uint64(sum[:8])
}
