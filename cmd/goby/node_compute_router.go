package main

import (
	"bytes"
	"context"
	"crypto/hmac"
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
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/netguard"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	// internalComputeSegmentPath is the mutual-HMAC authenticated peer-to-peer
	// route used to coalesce stream transcodes onto each stream's consistent-hash
	// Compute Owner across homogeneous goby nodes.
	internalComputeSegmentPath = "/internal/v1/compute/segment"

	headerComputeHop   = "X-Goby-Compute-Hop"
	headerComputeError = "X-Goby-Compute-Error"

	computeErrorPoolBusy         = "pool_busy"
	computeErrorNoMatchingWorker = "no_matching_worker"
	computeErrorPreempted        = "preempted"
	computeErrorStreamIdle       = "stream_idle"
	computeErrorInvalidSegment   = "invalid_segment"
	computeErrorAborted          = "stream_aborted"
	computeStreamReadBufBytes    = 32 << 10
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

// computeOwnerKey constructs the canonical stream-level ownership key shared
// with segcache.PeerStore so Compute Owner == Segment Owner, keeping sequential
// playback (seg/0..EOF) and continuous seeks pinned to one primary owner node.
func computeOwnerKey(assetID int64, mediaRev int32, profileHash, track string) string {
	return segcache.StreamOwnerKey(segcache.SegmentKey{
		AssetID:       assetID,
		MediaRevision: mediaRev,
		ProfileHash:   profileHash,
		Track:         track,
	})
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
		DialContext: netguard.NewSafeDialContext(&net.Dialer{
			Timeout:   defaultComputeDialTimeout,
			KeepAlive: 30 * time.Second,
		}, netguard.Options{
			AllowPrivate:  true,
			AllowLoopback: true,
		}),
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     60 * time.Second,
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: netguard.DisableRedirects,
	}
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
	var buf bytes.Buffer
	_, err := r.RouteOrLocalStream(ctx, req, func(chunk []byte) error {
		if len(chunk) > 0 {
			_, _ = buf.Write(chunk)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// RouteOrLocalStream progressively streams a cold segment transcode from the
// stream's consistent-hash Compute Owner (or local scheduler when this node is
// primary owner or already executing a forwarded compute hop), backfilling local
// L1 segcache only once the complete segment reaches clean EOF.
func (r *computeRouter) RouteOrLocalStream(
	ctx context.Context,
	req mediaplane.TranscodeRequest,
	writeChunk func([]byte) error,
) (bool, error) {
	if r == nil || r.ring == nil || r.auth == nil || isForwardedComputeHop(ctx) {
		if r != nil {
			r.localTotal.Add(1)
		}
		return r.adapter.streamSegmentLocal(ctx, req, writeChunk)
	}

	ownerKey := computeOwnerKey(req.Asset.AssetID, req.Asset.MediaRevision, req.ProfileHash, req.Track)
	owners := r.ring.OwnersForKey(ownerKey, 2)
	selfURL := r.ring.SelfURL()
	if len(owners) == 0 || owners[0] == "" || owners[0] == selfURL {
		r.localTotal.Add(1)
		return r.adapter.streamSegmentLocal(ctx, req, writeChunk)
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
			return r.adapter.streamSegmentLocal(ctx, req, writeChunk)
		}

		allowed, isProbe := r.ring.Allow(owner)
		if !allowed {
			continue
		}

		wroteAny, semanticErr, transportErr := r.forwardToOwnerStream(ctx, owner, isProbe, req, writeChunk)
		if semanticErr != nil {
			return false, semanticErr
		}
		if transportErr == nil {
			r.forwardedTotal.Add(1)
			if idx > 0 {
				r.failoversTotal.Add(1)
			}
			return false, nil
		}
		if wroteAny || ctx.Err() != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, transportErr
		}
	}

	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	r.failoversTotal.Add(1)
	r.localTotal.Add(1)
	return r.adapter.streamSegmentLocal(ctx, req, writeChunk)
}

func (r *computeRouter) forwardToOwnerStream(
	ctx context.Context,
	ownerURL string,
	isProbe bool,
	req mediaplane.TranscodeRequest,
	writeChunk func([]byte) error,
) (wroteAny bool, semanticErr error, transportErr error) {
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
		return false, fmt.Errorf("compute router: marshal request: %w", err), nil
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
		return false, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(headerComputeHop, "1")
	reqid.InjectHTTP(ctx, httpReq.Header)
	httpReq.ContentLength = int64(len(rawBody))

	nodeID := strings.TrimSpace(r.nodeID)
	if nodeID == "" {
		nodeID = "goby-node"
	}
	if err := r.auth.SignRequest(httpReq, nodeID, sha256HexBytes(rawBody), r.nowTime()); err != nil {
		return false, fmt.Errorf("compute router: sign request: %w", err), nil
	}

	client := r.httpClient
	if client == nil {
		client = newDefaultComputeHTTPClient()
	} else if client.CheckRedirect == nil {
		cp := *client
		cp.CheckRedirect = netguard.DisableRedirects
		client = &cp
	}
	resp, doErr := client.Do(httpReq)
	if doErr != nil {
		if ctx.Err() != nil {
			return false, ctx.Err(), nil
		}
		r.ring.RecordFailure(ownerURL)
		settled = true
		return false, nil, doErr
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		buf := make([]byte, computeStreamReadBufBytes)
		var accum bytes.Buffer
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if int64(accum.Len()+n) > maxInternalComputeRespBytes {
					r.ring.RecordFailure(ownerURL)
					settled = true
					return wroteAny, nil, errors.New("compute router: oversized segment response")
				}
				chunk := buf[:n]
				_, _ = accum.Write(chunk)
				wroteAny = true
				if werr := writeChunk(chunk); werr != nil {
					r.ring.RecordSuccess(ownerURL)
					settled = true
					return true, werr, nil
				}
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				if ctx.Err() != nil {
					return wroteAny, ctx.Err(), nil
				}
				r.ring.RecordFailure(ownerURL)
				settled = true
				return wroteAny, nil, rerr
			}
		}

		if trailerErr := strings.TrimSpace(resp.Trailer.Get(headerComputeError)); trailerErr != "" {
			if trailerErr == computeErrorAborted {
				r.ring.RecordFailure(ownerURL)
			} else {
				r.ring.RecordSuccess(ownerURL)
			}
			settled = true
			return wroteAny, mapComputeTrailerError(trailerErr), nil
		}
		if accum.Len() == 0 {
			r.ring.RecordFailure(ownerURL)
			settled = true
			return wroteAny, nil, errors.New("compute router: invalid empty segment response")
		}

		r.ring.RecordSuccess(ownerURL)
		settled = true
		r.backfillLocalCache(ctx, segcache.SegmentKey{
			AssetID:       req.Asset.AssetID,
			MediaRevision: req.Asset.MediaRevision,
			ProfileHash:   req.ProfileHash,
			Track:         req.Track,
			Index:         req.SegmentIndex,
		}, accum.Bytes())
		return wroteAny, nil, nil

	case http.StatusServiceUnavailable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		if strings.TrimSpace(resp.Header.Get(headerComputeError)) == computeErrorNoMatchingWorker {
			return false, fmt.Errorf("%w: %w", mediaplane.ErrWorkerUnavailable, compute.ErrNoMatchingWorker), nil
		}
		retryAfter := 2
		if rawRetry := strings.TrimSpace(resp.Header.Get("Retry-After")); rawRetry != "" {
			if parsed, pErr := strconv.Atoi(rawRetry); pErr == nil && parsed > 0 {
				retryAfter = parsed
			}
		}
		return false, poolBusyError{err: compute.ErrPoolBusy, retryAfterSec: retryAfter}, nil

	case http.StatusConflict:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		return false, fmt.Errorf("%w: %w", mediaplane.ErrRequestPreempted, compute.ErrPreempted), nil

	case http.StatusGatewayTimeout:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		return false, fmt.Errorf("%w: %w", mediaplane.ErrStreamIdle, compute.ErrStreamIdle), nil

	case http.StatusBadRequest:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		if strings.TrimSpace(resp.Header.Get(headerComputeError)) == computeErrorInvalidSegment {
			return false, mediaplane.ErrInvalidSegment, nil
		}
		return false, mediaplane.ErrInvalidRequest, nil

	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		r.ring.RecordSuccess(ownerURL)
		settled = true
		return false, mediaplane.ErrAssetNotFound, nil

	case http.StatusUnauthorized, http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, workerwire.ErrUnauthorized, nil

	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if ctx.Err() != nil {
			return false, ctx.Err(), nil
		}
		r.ring.RecordFailure(ownerURL)
		settled = true
		return false, nil, fmt.Errorf("compute router: peer %s returned HTTP %d", ownerURL, resp.StatusCode)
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

	// Verify mutual HMAC over headers (including declared X-Goby-Content-SHA256)
	// BEFORE reading any request body bytes to prevent unauthenticated memory DoS.
	_, declaredHash, err := r.auth.VerifyRequestHeaders(req, r.nowTime())
	if err != nil || declaredHash == "" {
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
	if !hmac.Equal([]byte(sha256HexBytes(rawBody)), []byte(declaredHash)) {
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

	flusher, _ := w.(http.Flusher)
	headersWritten := false
	_, err = r.adapter.StreamSegment(execCtx, tcReq, func(chunk []byte) error {
		if len(chunk) == 0 {
			return nil
		}
		if !headersWritten {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Trailer", headerComputeError)
			w.WriteHeader(http.StatusOK)
			headersWritten = true
		}
		if _, werr := w.Write(chunk); werr != nil {
			return werr
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	})
	if err != nil {
		if !headersWritten {
			writeInternalComputeError(w, err)
			return
		}
		w.Header().Set(headerComputeError, classifyComputeTrailerError(err))
		return
	}
	if !headersWritten {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
	}
}

func classifyComputeTrailerError(err error) string {
	switch {
	case errors.Is(err, compute.ErrPreempted) || errors.Is(err, mediaplane.ErrRequestPreempted):
		return computeErrorPreempted
	case errors.Is(err, compute.ErrStreamIdle) || errors.Is(err, mediaplane.ErrStreamIdle):
		return computeErrorStreamIdle
	default:
		return computeErrorAborted
	}
}

func mapComputeTrailerError(code string) error {
	switch code {
	case computeErrorPreempted:
		return fmt.Errorf("%w: %w", mediaplane.ErrRequestPreempted, compute.ErrPreempted)
	case computeErrorStreamIdle:
		return fmt.Errorf("%w: %w", mediaplane.ErrStreamIdle, compute.ErrStreamIdle)
	default:
		return io.ErrUnexpectedEOF
	}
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
