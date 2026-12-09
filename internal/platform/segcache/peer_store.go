package segcache

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const (
	// InternalSegmentPathPrefix is the HTTP route prefix for HMAC-authenticated
	// peer-to-peer segment fetches across homogeneous cluster nodes.
	InternalSegmentPathPrefix = "/internal/v1/segments/"

	defaultPeerFetchTimeout = 1500 * time.Millisecond
	peerVirtualNodes        = 64
)

var _ Store = (*PeerStore)(nil)

// PeerConfig configures consistent-hashed peer-to-peer LAN segment fetching.
type PeerConfig struct {
	SelfURL      string
	PeerURLs     []string
	Auth         *workerwire.Authenticator
	NodeID       string
	HTTPClient   *http.Client
	FetchTimeout time.Duration
}

type ringPoint struct {
	hash uint64
	url  string
}

// PeerStore wraps a local segcache.Store (e.g. RingStore or TieredStore) with
// deterministic consistent-hashed peer-to-peer segment fetching over HMAC-signed
// internal HTTP endpoints.
type PeerStore struct {
	local        Store
	selfURL      string
	ring         []ringPoint
	auth         *workerwire.Authenticator
	nodeID       string
	httpClient   *http.Client
	fetchTimeout time.Duration

	flights  *flightGroup
	peerHits atomic.Int64
}

// NewPeerStore wraps local with consistent-hashed peer fetching across SelfURL
// and PeerURLs (64 FNV-64a virtual nodes per unique peer). When local is nil, a
// default 256 MiB RingStore is created.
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

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}

	return &PeerStore{
		local:        local,
		selfURL:      selfURL,
		ring:         ring,
		auth:         cfg.Auth,
		nodeID:       nodeID,
		httpClient:   hc,
		fetchTimeout: timeout,
		flights:      newFlightGroup(),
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
// and gracefully returns ErrNotFound on 404, timeout, or peer error.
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

// Put delegates directly to the underlying local store.
func (s *PeerStore) Put(ctx context.Context, key SegmentKey, data []byte) error {
	return s.local.Put(ctx, key, data)
}

// GetOrCompute checks local first, then coalesces concurrent callers via
// reference-counted singleflight. Inside the flight it attempts a peer fetch
// before invoking compute, backfilling local on either peer hit or compute.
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
		}
		return data, err
	})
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
// It reads strictly from the local store and never recursively fans out to peers.
func (s *PeerStore) ServeInternalSegment(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if _, err := s.auth.VerifyRequest(r, "", time.Now().UTC()); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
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
}

func (s *PeerStore) fetchFromPeer(ctx context.Context, key SegmentKey) ([]byte, error) {
	owner := s.OwnerURL(key.AssetID)
	if owner == "" || owner == s.selfURL || s.auth == nil {
		return nil, ErrNotFound
	}

	fetchCtx, cancel := context.WithTimeout(ctx, s.fetchTimeout)
	defer cancel()

	reqURL := owner + internalSegmentPath(key)
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, ErrNotFound
	}
	if err := s.auth.SignRequest(req, s.nodeID, "", time.Now().UTC()); err != nil {
		return nil, ErrNotFound
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, ErrNotFound
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, ErrNotFound
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSegmentBytes+1))
	if err != nil || len(data) == 0 || int64(len(data)) > maxSegmentBytes {
		return nil, ErrNotFound
	}
	return data, nil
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
