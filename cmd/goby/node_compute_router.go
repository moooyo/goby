package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	// internalComputeSegmentPath is the mutual-HMAC authenticated peer-to-peer
	// route used to coalesce stream transcodes onto each stream's consistent-hash
	// Compute Owner across homogeneous goby nodes.
	internalComputeSegmentPath = "/internal/v1/compute/segment"

	headerComputeHop   = "X-Goby-Compute-Hop"
	headerComputeError = "X-Goby-Compute-Error"

	computeErrorPoolBusy          = "pool_busy"
	computeErrorNoMatchingWorker  = "no_matching_worker"
	computeErrorPreempted         = "preempted"
	computeErrorStreamIdle        = "stream_idle"
	computeErrorInvalidSegment    = "invalid_segment"
	maxInternalComputeReqBytes    = 64 << 10
	maxInternalComputeRespBytes   = 64 << 20
	defaultComputeForwardTimeout  = 60 * time.Second
	defaultComputeDialTimeout     = 2 * time.Second
)

type computeHopContextKey struct{}

func withForwardedComputeHop(ctx context.Context) context.Context {
	return context.WithValue(ctx, computeHopContextKey{}, true)
}

func isForwardedComputeHop(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(computeHopContextKey{}).(bool)
	return v
}

// computeOwnerKey constructs the canonical stream-level ownership key so that
// sequential playback (seg/0..EOF) and continuous seeks stay pinned to one
// primary Compute Owner node with uninterrupted lookahead and instant slot reuse.
func computeOwnerKey(assetID int64, mediaRev int32, profileHash, track string) string {
	return fmt.Sprintf("stream:%d:%d:%s:%s", assetID, mediaRev, profileHash, track)
}

// internalComputeSegmentRequest is the compact zero-media-byte JSON payload
// sent over POST /internal/v1/compute/segment. The homogeneous Compute Owner
// resolves AssetMeta, read-only storage, and precomputed goby.idx.v1 locally.
type internalComputeSegmentRequest struct {
	SessionID     int64                     `json:"session_id"`
	UserID        int64                     `json:"user_id"`
	AssetID       int64                     `json:"asset_id"`
	MediaRevision int32                     `json:"media_revision"`
	ProfileHash   string                    `json:"profile_hash"`
	Track         string                    `json:"track"`
	AudioTrackIdx int                       `json:"audio_track_idx"`
	SegmentIndex  int                       `json:"segment_index"`
	GridMS        int64                     `json:"grid_ms"`
	StartMS       int64                     `json:"start_ms"`
	DurationMS    int64                     `json:"duration_ms"`
	Mode          string                    `json:"mode"`
	Spec          *mediaplane.TranscodeSpec `json:"spec,omitempty"`
}

type computeRouterStats struct {
	Forwarded uint64
	Failovers uint64
	Local     uint64
}

type localSegmentPutter interface {
	PutLocal(ctx context.Context, key segcache.SegmentKey, data []byte) error
}

type computeRouter struct {
	ring           *cluster.Ring
	auth           *workerwire.Authenticator
	nodeID         string
	httpClient     *http.Client
	forwardTimeout time.Duration
	segments       segcache.Store
	mediaPlane     *mediaplane.Service
	adapter        *schedulerTranscodeAdapter
	now            func() time.Time

	forwardedTotal atomic.Uint64
	failoversTotal atomic.Uint64
	localTotal     atomic.Uint64
}

func newDefaultComputeHTTPClient() *http.Client {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   defaultComputeDialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     60 * time.Second,
	}
	return &http.Client{Transport: transport}
}

func (r *computeRouter) Stats() computeRouterStats {
	if r == nil {
		return computeRouterStats{}
	}
	return computeRouterStats{
		Forwarded: r.forwardedTotal.Load(),
		Failovers: r.failoversTotal.Load(),
		Local:     r.localTotal.Load(),
	}
}

func (r *computeRouter) nowTime() time.Time {
	if r != nil && r.now != nil {
		return r.now().UTC()
	}
	return time.Now().UTC()
}

// RouteOrLocal routes a cold segment transcode to the stream's consistent-hash
// Compute Owner (falling over to clockwise backup owner or local execution on
// transport/5xx/open-circuit errors), or executes locally when this node is the
// primary owner or the request already arrived via an internal compute hop.
func (r *computeRouter) RouteOrLocal(ctx context.Context, req mediaplane.TranscodeRequest) ([]byte, error) {
	if r == nil || r.ring == nil || r.auth == nil || isForwardedComputeHop(ctx) {
		if r != nil {
			r.localTotal.Add(1)
		}
		return r.adapter.ensureSegmentLocal(ctx, req)
	}

	ownerKey := computeOwnerKey(req.Asset.AssetID, req.Asset.MediaRevision, req.ProfileHash, req.Track)
	owners := r.ring.OwnersForKey(ownerKey, 2)
	selfURL := r.ring.SelfURL()
	if len(owners) == 0 || owners[0] == "" || owners[0] == selfURL {
		r.localTotal.Add(1)
		return r.adapter.ensureSegmentLocal(ctx, req)
	}

	for idx, owner := range owners {
		if owner == "" {
			continue
		}
		if owner == selfURL {
			if idx > 0 {
				r.failoversTotal.Add(1)
			}
			r.localTotal.Add(1)
			return r.adapter.ensureSegmentLocal(ctx, req)
		}

		allowed, isProbe := r.ring.Allow(owner)
		if !allowed {
			continue
		}

		data, semanticErr, transportErr := r.forwardToOwner(ctx, owner, isProbe, req)
		if semanticErr != nil {
			return nil, semanticErr
		}
		if transportErr == nil {
			r.forwardedTotal.Add(1)
			if idx > 0 {
				r.failoversTotal.Add(1)
			}
			r.backfillLocalCache(ctx, segcache.SegmentKey{
				AssetID:       req.Asset.AssetID,
				MediaRevision: req.Asset.MediaRevision,
				ProfileHash:   req.ProfileHash,
				Track:         req.Track,
				Index:         req.SegmentIndex,
			}, data)
			return data, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	r.failoversTotal.Add(1)
	r.localTotal.Add(1)
	return r.adapter.ensureSegmentLocal(ctx, req)
}

func (r *computeRouter) forwardToOwner(
	ctx context.Context,
	ownerURL string,
	isProbe bool,
	req mediaplane.TranscodeRequest,
) (data []byte, semanticErr error, transportErr error) {
	settled := false
	defer func() {
		if isProbe && !settled {
			r.ring.ReleaseProbe(ownerURL)
		}
	}()

	payload := internalComputeSegmentRequest{
		SessionID:     req.Claims.SessionID,
		UserID:        req.Claims.UserID,
		AssetID:       req.Asset.AssetID,
		MediaRevision: req.Asset.MediaRevision,
		ProfileHash:   req.ProfileHash,
		Track:         req.Track,
		AudioTrackIdx: req.AudioTrackIdx,
		SegmentIndex:  req.SegmentIndex,
		GridMS:        req.GridMS,
		StartMS:       req.StartMS,
		DurationMS:    req.DurationMS,
		Mode:          req.Mode,
		Spec:          req.Spec,
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("compute router: marshal request: %w", err), nil
	}

	timeout := r.forwardTimeout
	if timeout <= 0 {
		timeout = defaultComputeForwardTimeout
	}
	fwdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	endpoint := ownerURL + internalComputeSegmentPath
	httpReq, err := http.NewRequestWithContext(fwdCtx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(headerComputeHop, "1")
	httpReq.ContentLength = int64(len(rawBody))

	nodeID := strings.TrimSpace(r.nodeID)
	if nodeID == "" {
		nodeID = "goby-node"
	}
	if err := r.auth.SignRequest(httpReq, nodeID, sha256HexBytes(rawBody), r.nowTime()); err != nil {
		return nil, fmt.Errorf("compute router: sign request: %w", err), nil
	}

	client := r.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, doErr := client.Do(httpReq)
	if doErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err(), nil
		}
		r.ring.RecordFailure(ownerURL)
		settled = true
		return nil, nil, doErr
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		segData, readErr := io.ReadAll(io.LimitReader(resp.Body, maxInternalComputeRespBytes+1))
		if readErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err(), nil
			}
			r.ring.RecordFailure(ownerURL)
			settled = true
			return nil, nil, readErr
		}
		if len(segData) == 0 || int64(len(segData)) > maxInternalComputeRespBytes {
			r.ring.RecordFailure(ownerURL)
			settled = true
			return nil, nil, errors.New("compute router: invalid empty or oversized segment response")
		}
		r.ring.RecordSuccess(ownerURL)
		settled = true
		return segData, nil, nil

	case http.StatusServiceUnavailable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		if strings.TrimSpace(resp.Header.Get(headerComputeError)) == computeErrorNoMatchingWorker {
			return nil, fmt.Errorf("%w: %w", mediaplane.ErrWorkerUnavailable, compute.ErrNoMatchingWorker), nil
		}
		retryAfter := 2
		if rawRetry := strings.TrimSpace(resp.Header.Get("Retry-After")); rawRetry != "" {
			if parsed, pErr := strconv.Atoi(rawRetry); pErr == nil && parsed > 0 {
				retryAfter = parsed
			}
		}
		return nil, poolBusyError{err: compute.ErrPoolBusy, retryAfterSec: retryAfter}, nil

	case http.StatusConflict:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		return nil, fmt.Errorf("%w: %w", mediaplane.ErrRequestPreempted, compute.ErrPreempted), nil

	case http.StatusGatewayTimeout:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		return nil, fmt.Errorf("%w: %w", mediaplane.ErrStreamIdle, compute.ErrStreamIdle), nil

	case http.StatusBadRequest:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		if strings.TrimSpace(resp.Header.Get(headerComputeError)) == computeErrorInvalidSegment {
			return nil, mediaplane.ErrInvalidSegment, nil
		}
		return nil, mediaplane.ErrInvalidRequest, nil

	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		return nil, mediaplane.ErrAssetNotFound, nil

	case http.StatusUnauthorized, http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, workerwire.ErrUnauthorized, nil

	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if ctx.Err() != nil {
			return nil, ctx.Err(), nil
		}
		r.ring.RecordFailure(ownerURL)
		settled = true
		return nil, nil, fmt.Errorf("compute router: peer %s returned HTTP %d", ownerURL, resp.StatusCode)
	}
}

func (r *computeRouter) backfillLocalCache(ctx context.Context, key segcache.SegmentKey, data []byte) {
	if r.segments == nil || len(data) == 0 {
		return
	}
	if lp, ok := r.segments.(localSegmentPutter); ok {
		_ = lp.PutLocal(ctx, key, data)
		return
	}
	_ = r.segments.Put(ctx, key, data)
}

// ServeInternalComputeSegment handles mutual-HMAC authenticated requests at
// POST /internal/v1/compute/segment, resolving the asset locally and executing
// strictly on this node's compute.Scheduler without ever forwarding again.
func (r *computeRouter) ServeInternalComputeSegment(w http.ResponseWriter, req *http.Request) {
	if r == nil || r.auth == nil || r.adapter == nil || r.mediaPlane == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	if req.Method != http.MethodPost {
		if _, err := r.auth.VerifyRequest(req, "", r.nowTime()); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Fast-reject unauthenticated callers before reading the request body.
	if req.Header.Get(workerwire.HeaderWorkerID) == "" ||
		req.Header.Get(workerwire.HeaderTimestamp) == "" ||
		req.Header.Get(workerwire.HeaderNonce) == "" ||
		req.Header.Get(workerwire.HeaderSignature) == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	if req.ContentLength > maxInternalComputeReqBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, maxInternalComputeReqBytes+1))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if int64(len(rawBody)) > maxInternalComputeReqBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if _, err := r.auth.VerifyRequest(req, sha256HexBytes(rawBody), r.nowTime()); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var payload internalComputeSegmentRequest
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		http.Error(w, "invalid compute segment payload", http.StatusBadRequest)
		return
	}

	// Mark context as an already-forwarded hop so this node ALWAYS executes
	// locally on its own compute.Scheduler and can never loop-forward again.
	execCtx := withForwardedComputeHop(req.Context())

	tcReq, err := r.mediaPlane.BuildTranscodeRequest(execCtx, mediaplane.InternalTranscodeParams{
		SessionID:     payload.SessionID,
		UserID:        payload.UserID,
		AssetID:       payload.AssetID,
		MediaRevision: payload.MediaRevision,
		ProfileHash:   payload.ProfileHash,
		Track:         payload.Track,
		AudioTrackIdx: payload.AudioTrackIdx,
		SegmentIndex:  payload.SegmentIndex,
		GridMS:        payload.GridMS,
		StartMS:       payload.StartMS,
		DurationMS:    payload.DurationMS,
		Mode:          payload.Mode,
		Spec:          payload.Spec,
	})
	if err != nil {
		writeInternalComputeError(w, err)
		return
	}

	data, err := r.adapter.EnsureSegment(execCtx, tcReq)
	if err != nil {
		writeInternalComputeError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func writeInternalComputeError(w http.ResponseWriter, err error) {
	var poolErr interface{ PoolExhausted() bool }
	var retryErr interface{ RetryAfterSeconds() int }

	switch {
	case errors.Is(err, compute.ErrPoolBusy) || (errors.As(err, &poolErr) && poolErr.PoolExhausted()):
		retrySec := 2
		if errors.As(err, &retryErr) && retryErr.RetryAfterSeconds() > 0 {
			retrySec = retryErr.RetryAfterSeconds()
		}
		w.Header().Set("Retry-After", strconv.Itoa(retrySec))
		w.Header().Set(headerComputeError, computeErrorPoolBusy)
		http.Error(w, "transcode pool busy", http.StatusServiceUnavailable)
	case errors.Is(err, compute.ErrNoMatchingWorker) || errors.Is(err, mediaplane.ErrWorkerUnavailable):
		w.Header().Set("Retry-After", "2")
		w.Header().Set(headerComputeError, computeErrorNoMatchingWorker)
		http.Error(w, "no matching worker available", http.StatusServiceUnavailable)
	case errors.Is(err, compute.ErrPreempted) || errors.Is(err, mediaplane.ErrRequestPreempted):
		w.Header().Set(headerComputeError, computeErrorPreempted)
		http.Error(w, "request preempted", http.StatusConflict)
	case errors.Is(err, compute.ErrStreamIdle) || errors.Is(err, mediaplane.ErrStreamIdle):
		w.Header().Set(headerComputeError, computeErrorStreamIdle)
		http.Error(w, "stream idle timeout", http.StatusGatewayTimeout)
	case errors.Is(err, mediaplane.ErrAssetNotFound):
		http.Error(w, "asset not found", http.StatusNotFound)
	case errors.Is(err, mediaplane.ErrInvalidSegment):
		w.Header().Set(headerComputeError, computeErrorInvalidSegment)
		http.Error(w, "invalid segment", http.StatusBadRequest)
	case errors.Is(err, mediaplane.ErrInvalidRequest):
		http.Error(w, "invalid request", http.StatusBadRequest)
	default:
		http.Error(w, "compute failed", http.StatusInternalServerError)
	}
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
