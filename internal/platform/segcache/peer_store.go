package segcache

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/netguard"
)

const (
	// InternalSegmentPathPrefix is the HTTP route prefix for HMAC-authenticated
	// peer-to-peer segment fetches and write-through replication across cluster nodes.
	InternalSegmentPathPrefix = "/internal/v1/segments/"

	defaultPeerFetchTimeout     = 1500 * time.Millisecond
	defaultPeerReplicateWorkers = 8
)

var _ Store = (*PeerStore)(nil)

// PeerConfig configures consistent-hashed peer-to-peer LAN segment fetching,
// write-through owner replication, and per-peer health circuit breaking.
type PeerConfig struct {
	Ring                 *cluster.Ring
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

// PeerStore wraps a local segcache.Store (e.g. RingStore or TieredStore) with
// deterministic consistent-hashed peer-to-peer segment fetching, write-through
// replication to asset owners, and per-peer health circuit breaking over
// HMAC-signed internal HTTP endpoints.
type PeerStore struct {
	local            Store
	selfURL          string
	ring             *cluster.Ring
	auth             *workerwire.Authenticator
	nodeID           string
	httpClient       *http.Client
	fetchTimeout     time.Duration
	replicateTimeout time.Duration
	syncReplicate    bool
	now              func() time.Time

	repSem     chan struct{}
	repMu      sync.Mutex
	repPending int64
	repIdleCh  chan struct{}

	flights  *flightGroup
	peerHits atomic.Int64
}

// NewPeerStore wraps local with consistent-hashed peer fetching and write-through
// replication across SelfURL and PeerURLs (256 virtual nodes per unique peer).
// When local is nil, a default 256 MiB RingStore is created.
func NewPeerStore(local Store, cfg PeerConfig) (*PeerStore, error) {
	if local == nil {
		var err error
		local, err = NewRingStore(256<<20, "")
		if err != nil {
			return nil, err
		}
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	ring := cfg.Ring
	if ring == nil {
		ring = cluster.NewRing(cluster.RingConfig{
			SelfURL:          cfg.SelfURL,
			PeerURLs:         cfg.PeerURLs,
			BreakerThreshold: cfg.BreakerThreshold,
			BreakerCooldown:  cfg.BreakerCooldown,
			Now:              nowFn,
		})
	}
	selfURL := ring.SelfURL()
	if selfURL == "" {
		selfURL = cluster.NormalizePeerURL(cfg.SelfURL)
	}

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

	hc := cfg.HTTPClient
	if hc == nil {
		tr := netguard.NewSafeTransport(nil, netguard.Options{
			AllowPrivate:  true,
			AllowLoopback: true,
		})
		tr.DialContext = netguard.NewSafeDialContext(&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}, netguard.Options{
			AllowPrivate:  true,
			AllowLoopback: true,
		})
		tr.MaxIdleConns = 256
		tr.MaxIdleConnsPerHost = 64
		hc = &http.Client{
			Transport:     tr,
			CheckRedirect: netguard.DisableRedirects,
		}
	} else if hc.CheckRedirect == nil {
		cp := *hc
		cp.CheckRedirect = netguard.DisableRedirects
		hc = &cp
	}

	idleCh := make(chan struct{})
	close(idleCh)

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
		now:              nowFn,
		repSem:           make(chan struct{}, repConcurrency),
		repIdleCh:        idleCh,
		flights:          newFlightGroup(),
	}, nil
}

// OwnerURL returns the deterministic consistent-hash primary owner URL for key
// using canonical StreamOwnerKey so Compute Owner == Segment Owner.
func (s *PeerStore) OwnerURL(key SegmentKey) string {
	if s.ring == nil {
		return ""
	}
	return s.ring.OwnerForKey(StreamOwnerKey(key))
}

// PutLocal writes strictly to the underlying local store without triggering
// peer owner replication.
func (s *PeerStore) PutLocal(ctx context.Context, key SegmentKey, data []byte) error {
	return s.local.Put(ctx, key, data)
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
// replications complete or ctx expires. Safe for concurrent calls alongside Put.
func (s *PeerStore) WaitReplications(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.repMu.Lock()
	if s.repPending == 0 {
		s.repMu.Unlock()
		return nil
	}
	ch := s.repIdleCh
	s.repMu.Unlock()

	if ctx == nil {
		<-ch
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// DeletePrefix deletes matching segments from the local store and best-effort
// fans out HMAC-authenticated DELETE invalidation requests to all remote peers
// in the cluster ring.
func (s *PeerStore) DeletePrefix(ctx context.Context, assetID int64, mediaRevision int32) error {
	localErr := s.local.DeletePrefix(ctx, assetID, mediaRevision)
	if s.ring == nil || s.auth == nil {
		return localErr
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return localErr
	}

	peers := s.ring.Peers()
	var wg sync.WaitGroup
	for _, peer := range peers {
		if peer == "" || peer == s.selfURL {
			continue
		}
		wg.Add(1)
		go func(peerURL string) {
			defer wg.Done()
			s.deletePrefixOnPeer(ctx, peerURL, assetID, mediaRevision)
		}(peer)
	}
	wg.Wait()
	return localErr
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

	// ServeInternalSegment handles HMAC-authenticated peer requests at
	// /internal/v1/segments/{assetID}/{mediaRev}/{profileHash}/{track}/{index}.
	// GET reads strictly from the local store; PUT verifies the mutual HMAC over
	// headers (including declared X-Goby-Content-SHA256) BEFORE reading any bytes
	// from r.Body (preventing unauthenticated 64 MiB OOM), then verifies the
	// actual streamed body SHA-256 against the signed digest before storing locally.
	case http.MethodPut:
		_, declaredHash, authErr := s.auth.VerifyRequestHeaders(r, s.now().UTC())
		if authErr != nil || declaredHash == "" {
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
		hasher := sha256.New()
		data, err := io.ReadAll(io.TeeReader(io.LimitReader(r.Body, maxSegmentBytes+1), hasher))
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
		actualHash := hex.EncodeToString(hasher.Sum(nil))
		if !hmac.Equal([]byte(actualHash), []byte(declaredHash)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err := s.local.Put(r.Context(), key, data); err != nil {
			http.Error(w, "store segment failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case http.MethodDelete:
		if _, err := s.auth.VerifyRequest(r, "", s.now().UTC()); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		assetID, mediaRev, err := parseInternalPrefixPath(r)
		if err != nil {
			http.Error(w, "invalid segment prefix", http.StatusBadRequest)
			return
		}
		// Delete strictly from local store without recursive fan-out to peers.
		if err := s.local.DeletePrefix(r.Context(), assetID, mediaRev); err != nil {
			http.Error(w, "delete prefix failed", http.StatusInternalServerError)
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
	if s.ring == nil || s.auth == nil || len(data) == 0 || int64(len(data)) > maxSegmentBytes {
		return
	}
	owners := s.ring.HealthyOwnersForKey(StreamOwnerKey(key), 2)
	if len(owners) == 0 {
		return
	}
	owner := owners[0]
	if owner == "" || owner == s.selfURL {
		return
	}
	if s.syncReplicate {
		s.pushToPeer(ctx, owner, key, data)
		return
	}

	select {
	case s.repSem <- struct{}{}:
		cp := make([]byte, len(data))
		copy(cp, data)
		asyncCtx := reqid.WithContext(context.Background(), reqid.FromContext(ctx))
		s.repMu.Lock()
		if s.repPending == 0 {
			s.repIdleCh = make(chan struct{})
		}
		s.repPending++
		s.repMu.Unlock()
		go func() {
			defer func() {
				<-s.repSem
				s.repMu.Lock()
				s.repPending--
				if s.repPending == 0 {
					close(s.repIdleCh)
				}
				s.repMu.Unlock()
			}()
			s.pushToPeer(asyncCtx, owner, key, cp)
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
	reqid.InjectHTTP(ctx, req.Header)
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
	s.recordPeerFailure(owner)
	settled = true
	return false
}

func (s *PeerStore) deletePrefixOnPeer(ctx context.Context, peer string, assetID int64, mediaRevision int32) bool {
	allowed, isProbe := s.allowPeer(peer)
	if !allowed {
		return false
	}
	settled := false
	defer func() {
		if isProbe && !settled {
			s.releaseHalfOpenProbe(peer)
		}
	}()

	delCtx, cancel := context.WithTimeout(ctx, s.replicateTimeout)
	defer cancel()

	reqURL := peer + internalPrefixPath(assetID, mediaRevision)
	req, err := http.NewRequestWithContext(delCtx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return false
	}
	reqid.InjectHTTP(ctx, req.Header)
	if err := s.auth.SignRequest(req, s.nodeID, "", s.now().UTC()); err != nil {
		return false
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			s.recordPeerFailure(peer)
			settled = true
		}
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))

	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		s.recordPeerSuccess(peer)
		settled = true
		return true
	}
	s.recordPeerFailure(peer)
	settled = true
	return false
}

func (s *PeerStore) fetchFromPeer(ctx context.Context, key SegmentKey) ([]byte, error) {
	if s.ring == nil || s.auth == nil {
		return nil, ErrNotFound
	}
	owners := s.ring.HealthyOwnersForKey(StreamOwnerKey(key), 2)
	for _, owner := range owners {
		if owner == "" || owner == s.selfURL {
			continue
		}
		if ctx.Err() != nil {
			return nil, ErrNotFound
		}
		data, retryBackup := s.fetchFromSinglePeer(ctx, owner, key)
		if len(data) > 0 {
			return data, nil
		}
		if !retryBackup {
			return nil, ErrNotFound
		}
	}
	return nil, ErrNotFound
}

// fetchFromSinglePeer attempts an authenticated GET from owner. It returns
// retryBackup=true when the peer's circuit is unavailable or the peer failed
// with a transport/5xx error so fetchFromPeer fails over to a backup owner.
func (s *PeerStore) fetchFromSinglePeer(ctx context.Context, owner string, key SegmentKey) (data []byte, retryBackup bool) {
	allowed, isProbe := s.allowPeer(owner)
	if !allowed {
		return nil, true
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
		return nil, true
	}
	reqid.InjectHTTP(ctx, req.Header)
	if err := s.auth.SignRequest(req, s.nodeID, "", s.now().UTC()); err != nil {
		return nil, false
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		// Record failure on transport/peer-timeout errors; ignore caller context cancellation/deadline.
		if ctx.Err() == nil {
			s.recordPeerFailure(owner)
			settled = true
			return nil, true
		}
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= http.StatusInternalServerError {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		s.recordPeerFailure(owner)
		settled = true
		return nil, true
	}
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		s.recordPeerSuccess(owner)
		settled = true
		// 404 is a normal cache miss (healthy peer), not a failure; still fall back
		// to the clockwise secondary owner so ring membership joins/rebalances reuse
		// warm segments held by the prior owner instead of cold re-transcoding.
		return nil, true
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		// Unexpected non-404 status (e.g., 401/403 from clock skew or secret mismatch)
		// must count as a failure so the breaker opens and backs off instead of
		// hammering the peer or leaking an unsettled half-open probe.
		s.recordPeerFailure(owner)
		settled = true
		return nil, true
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSegmentBytes+1))
	if err != nil {
		s.recordPeerFailure(owner)
		settled = true
		return nil, true
	}
	s.recordPeerSuccess(owner)
	settled = true
	if len(body) == 0 || int64(len(body)) > maxSegmentBytes {
		return nil, false
	}
	return body, false
}

func (s *PeerStore) allowPeer(peer string) (allowed bool, isProbe bool) {
	if s.ring == nil {
		return false, false
	}
	return s.ring.Allow(peer)
}

func (s *PeerStore) recordPeerSuccess(peer string) {
	if s.ring != nil {
		s.ring.RecordSuccess(peer)
	}
}

func (s *PeerStore) recordPeerFailure(peer string) {
	if s.ring != nil {
		s.ring.RecordFailure(peer)
	}
}

func (s *PeerStore) releaseHalfOpenProbe(peer string) {
	if s.ring != nil {
		s.ring.ReleaseProbe(peer)
	}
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

func internalPrefixPath(assetID int64, mediaRevision int32) string {
	return fmt.Sprintf("%s%d/%d", InternalSegmentPathPrefix, assetID, mediaRevision)
}

func parseInternalPrefixPath(r *http.Request) (assetID int64, mediaRevision int32, err error) {
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, InternalSegmentPathPrefix) {
		return 0, 0, errors.New("segcache: unexpected internal segment path")
	}
	rest := strings.TrimSuffix(strings.TrimPrefix(escaped, InternalSegmentPathPrefix), "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		return 0, 0, errors.New("segcache: malformed segment prefix path")
	}
	assetID, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	mediaRev64, err := strconv.ParseInt(parts[1], 10, 32)
	if err != nil {
		return 0, 0, err
	}
	return assetID, int32(mediaRev64), nil
}
