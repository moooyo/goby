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
	"github.com/moooyo/goby/internal/kernel/mediaframe"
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
	PolicyVersion int32                     `json:"policy_version,omitempty"`
	AuthGen       int64                     `json:"auth_gen,omitempty"`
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

func buildInternalComputeSegmentRequest(req mediaplane.TranscodeRequest) internalComputeSegmentRequest {
	return internalComputeSegmentRequest{
		SessionID:     req.Claims.SessionID,
		UserID:        req.Claims.UserID,
		PolicyVersion: req.Claims.PolicyVersion,
		AuthGen:       req.Claims.AuthGen,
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
	ring              *cluster.Ring
	auth              *workerwire.Authenticator
	nodeID            string
	httpClient        *http.Client
	forwardTimeout    time.Duration
	segments          segcache.Store
	mediaPlane        *mediaplane.Service
	adapter           *schedulerTranscodeAdapter
	localMediaFrameFn func(ctx context.Context, req mediaplane.TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error)
	now               func() time.Time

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

// RouteOrLocalMediaFrames streams a cold segment transcode with verbatim
// mediaframe.v1 framing from the stream's consistent-hash Compute Owner (or
// executes localFn directly when this node is the owner or already handling a
// forwarded compute hop), preserving exact atomic moof+mdat part boundaries and
// authoritative Header metadata across peer hops.
func (r *computeRouter) RouteOrLocalMediaFrames(
	ctx context.Context,
	streamKey string,
	req mediaplane.TranscodeRequest,
	localFn func(context.Context, func(mediaframe.Header, []byte) error) (bool, error),
	onPart func(mediaframe.Header, []byte) error,
) (bool, error) {
	if localFn == nil && r != nil && r.adapter != nil {
		localFn = func(lctx context.Context, wp func(mediaframe.Header, []byte) error) (bool, error) {
			return r.adapter.streamSegmentFramesLocal(lctx, req, wp)
		}
	}
	if r == nil || r.ring == nil || r.auth == nil || isForwardedComputeHop(ctx) {
		if r != nil {
			r.localTotal.Add(1)
		}
		return localFn(ctx, onPart)
	}

	if streamKey == "" {
		streamKey = computeOwnerKey(req.Asset.AssetID, req.Asset.MediaRevision, req.ProfileHash, req.Track)
	}
	owners := r.ring.OwnersForKey(streamKey, 2)
	selfURL := r.ring.SelfURL()
	if len(owners) == 0 || owners[0] == "" || owners[0] == selfURL {
		r.localTotal.Add(1)
		return localFn(ctx, onPart)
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
			return localFn(ctx, onPart)
		}

		allowed, isProbe := r.ring.Allow(owner)
		if !allowed {
			continue
		}

		wroteAny, semanticErr, transportErr := r.forwardToOwnerMediaFrames(ctx, owner, isProbe, req, onPart)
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
	return localFn(ctx, onPart)
}

func (r *computeRouter) sendSignedComputeRequest(
	ctx context.Context,
	ownerURL string,
	req mediaplane.TranscodeRequest,
	accept string,
) (*http.Response, context.CancelFunc, error, error) {
	payload := buildInternalComputeSegmentRequest(req)
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, fmt.Errorf("compute router: marshal request: %w", err), nil
	}

	timeout := r.forwardTimeout
	if timeout <= 0 {
		timeout = defaultComputeForwardTimeout
	}
	fwdCtx, cancel := context.WithTimeout(ctx, timeout)

	endpoint := ownerURL + internalComputeSegmentPath
	httpReq, err := http.NewRequestWithContext(fwdCtx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if accept != "" {
		httpReq.Header.Set("Accept", accept)
	}
	httpReq.Header.Set(headerComputeHop, "1")
	reqid.InjectHTTP(ctx, httpReq.Header)
	httpReq.ContentLength = int64(len(rawBody))

	nodeID := strings.TrimSpace(r.nodeID)
	if nodeID == "" {
		nodeID = "goby-node"
	}
	if err := r.auth.SignRequest(httpReq, nodeID, sha256HexBytes(rawBody), r.nowTime()); err != nil {
		cancel()
		return nil, nil, fmt.Errorf("compute router: sign request: %w", err), nil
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
		cancel()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err(), nil
		}
		return nil, nil, nil, doErr
	}
	return resp, cancel, nil, nil
}

func (r *computeRouter) handleComputeNonOK(
	ctx context.Context,
	ownerURL string,
	resp *http.Response,
	settled *bool,
) (semanticErr error, transportErr error) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch resp.StatusCode {
	case http.StatusServiceUnavailable:
		r.ring.RecordSuccess(ownerURL)
		*settled = true
		if strings.TrimSpace(resp.Header.Get(headerComputeError)) == computeErrorNoMatchingWorker {
			return fmt.Errorf("%w: %w", mediaplane.ErrWorkerUnavailable, compute.ErrNoMatchingWorker), nil
		}
		retryAfter := 2
		if rawRetry := strings.TrimSpace(resp.Header.Get("Retry-After")); rawRetry != "" {
			if parsed, pErr := strconv.Atoi(rawRetry); pErr == nil && parsed > 0 {
				retryAfter = parsed
			}
		}
		return poolBusyError{err: compute.ErrPoolBusy, retryAfterSec: retryAfter}, nil

	case http.StatusConflict:
		r.ring.RecordSuccess(ownerURL)
		*settled = true
		return fmt.Errorf("%w: %w", mediaplane.ErrRequestPreempted, compute.ErrPreempted), nil

	case http.StatusGatewayTimeout:
		r.ring.RecordSuccess(ownerURL)
		*settled = true
		return fmt.Errorf("%w: %w", mediaplane.ErrStreamIdle, compute.ErrStreamIdle), nil

	case http.StatusBadRequest:
		r.ring.RecordSuccess(ownerURL)
		*settled = true
		if strings.TrimSpace(resp.Header.Get(headerComputeError)) == computeErrorInvalidSegment {
			return mediaplane.ErrInvalidSegment, nil
		}
		return mediaplane.ErrInvalidRequest, nil

	case http.StatusNotFound:
		r.ring.RecordSuccess(ownerURL)
		*settled = true
		return mediaplane.ErrAssetNotFound, nil

	case http.StatusUnauthorized, http.StatusForbidden:
		return workerwire.ErrUnauthorized, nil

	default:
		if ctx.Err() != nil {
			return ctx.Err(), nil
		}
		r.ring.RecordFailure(ownerURL)
		*settled = true
		return nil, fmt.Errorf("compute router: peer %s returned HTTP %d", ownerURL, resp.StatusCode)
	}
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

	resp, cancel, semErr, trErr := r.sendSignedComputeRequest(ctx, ownerURL, req, "")
	if semErr != nil {
		return false, semErr, nil
	}
	if trErr != nil {
		r.ring.RecordFailure(ownerURL)
		settled = true
		return false, nil, trErr
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		semErr, trErr = r.handleComputeNonOK(ctx, ownerURL, resp, &settled)
		return false, semErr, trErr
	}

	return r.consumeRawComputeBody(ctx, ownerURL, req, resp, &settled, writeChunk)
}

func (r *computeRouter) consumeRawComputeBody(
	ctx context.Context,
	ownerURL string,
	req mediaplane.TranscodeRequest,
	resp *http.Response,
	settled *bool,
	writeChunk func([]byte) error,
) (wroteAny bool, semanticErr error, transportErr error) {
	buf := make([]byte, computeStreamReadBufBytes)
	var accum bytes.Buffer
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if int64(accum.Len()+n) > maxInternalComputeRespBytes {
				r.ring.RecordFailure(ownerURL)
				*settled = true
				return wroteAny, nil, errors.New("compute router: oversized segment response")
			}
			chunk := buf[:n]
			_, _ = accum.Write(chunk)
			wroteAny = true
			if werr := writeChunk(chunk); werr != nil {
				r.ring.RecordSuccess(ownerURL)
				*settled = true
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
			*settled = true
			return wroteAny, nil, rerr
		}
	}

	if trailerErr := strings.TrimSpace(resp.Trailer.Get(headerComputeError)); trailerErr != "" {
		if trailerErr == computeErrorAborted {
			r.ring.RecordFailure(ownerURL)
		} else {
			r.ring.RecordSuccess(ownerURL)
		}
		*settled = true
		return wroteAny, mapComputeTrailerError(trailerErr), nil
	}
	if accum.Len() == 0 {
		r.ring.RecordFailure(ownerURL)
		*settled = true
		return wroteAny, nil, errors.New("compute router: invalid empty segment response")
	}

	r.ring.RecordSuccess(ownerURL)
	*settled = true
	r.backfillLocalCache(ctx, segcache.SegmentKey{
		AssetID:       req.Asset.AssetID,
		MediaRevision: req.Asset.MediaRevision,
		ProfileHash:   req.ProfileHash,
		Track:         req.Track,
		Index:         req.SegmentIndex,
	}, accum.Bytes())
	return wroteAny, nil, nil
}

func (r *computeRouter) forwardToOwnerMediaFrames(
	ctx context.Context,
	ownerURL string,
	isProbe bool,
	req mediaplane.TranscodeRequest,
	onPart func(mediaframe.Header, []byte) error,
) (wroteAny bool, semanticErr error, transportErr error) {
	settled := false
	defer func() {
		if isProbe && !settled {
			r.ring.ReleaseProbe(ownerURL)
		}
	}()

	resp, cancel, semErr, trErr := r.sendSignedComputeRequest(ctx, ownerURL, req, mediaframe.ContentType)
	if semErr != nil {
		return false, semErr, nil
	}
	if trErr != nil {
		r.ring.RecordFailure(ownerURL)
		settled = true
		return false, nil, trErr
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		semErr, trErr = r.handleComputeNonOK(ctx, ownerURL, resp, &settled)
		return false, semErr, trErr
	}

	if !isMediaFrameContentType(resp.Header.Get("Content-Type")) {
		return r.consumeRawComputeBody(ctx, ownerURL, req, resp, &settled, func(chunk []byte) error {
			return onPart(mediaframe.Header{}, chunk)
		})
	}

	mr := mediaframe.NewReader(resp.Body)
	var (
		bundleBuild  mediaframe.BundleBuilder
		rawAccum     bytes.Buffer
		totalBytes   int64
		allPartsMeta = true
		sawEOS       = false
	)
	for {
		frame, rerr := mr.ReadFrame()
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

		switch frame.Header.Type {
		case mediaframe.TypeHeartbeat, mediaframe.TypeSegDone:
			continue
		case mediaframe.TypeEOS:
			sawEOS = true
			// Drain to EOF so Go net/http populates resp.Trailer and reuses keep-alive.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		case mediaframe.TypeError:
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			errCode := computeErrorAborted
			if ep, derr := mediaframe.DecodeErrorPayload(frame.Payload); derr == nil && strings.TrimSpace(ep.Code) != "" {
				errCode = strings.TrimSpace(ep.Code)
			}
			if errCode == computeErrorAborted {
				r.ring.RecordFailure(ownerURL)
			} else {
				r.ring.RecordSuccess(ownerURL)
			}
			settled = true
			return wroteAny, mapComputeTrailerError(errCode), nil
		case mediaframe.TypePart, mediaframe.TypeInit:
			if len(frame.Payload) == 0 {
				continue
			}
			totalBytes += int64(len(frame.Payload))
			if totalBytes > maxInternalComputeRespBytes {
				r.ring.RecordFailure(ownerURL)
				settled = true
				return wroteAny, nil, errors.New("compute router: oversized segment response")
			}
			if frame.Header.Type == mediaframe.TypePart {
				cp := make([]byte, len(frame.Payload))
				copy(cp, frame.Payload)
				bundleBuild.AddPart(frame.Header, cp)
			} else {
				allPartsMeta = false
				_, _ = rawAccum.Write(frame.Payload)
			}
			wroteAny = true
			if werr := onPart(frame.Header, frame.Payload); werr != nil {
				r.ring.RecordSuccess(ownerURL)
				settled = true
				return true, werr, nil
			}
		}
		if sawEOS {
			break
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
	if !sawEOS {
		r.ring.RecordFailure(ownerURL)
		settled = true
		return wroteAny, nil, io.ErrUnexpectedEOF
	}
	if totalBytes == 0 {
		r.ring.RecordFailure(ownerURL)
		settled = true
		return wroteAny, nil, errors.New("compute router: invalid empty segment response")
	}

	r.ring.RecordSuccess(ownerURL)
	settled = true
	segKey := segcache.SegmentKey{
		AssetID:       req.Asset.AssetID,
		MediaRevision: req.Asset.MediaRevision,
		ProfileHash:   req.ProfileHash,
		Track:         req.Track,
		Index:         req.SegmentIndex,
	}
	if allPartsMeta && bundleBuild.Len() > 0 {
		r.backfillLocalCache(ctx, segKey, bundleBuild.Build())
	} else if rawAccum.Len() > 0 {
		r.backfillLocalCache(ctx, segKey, rawAccum.Bytes())
	}
	return wroteAny, nil, nil
}

func isMediaFrameContentType(ct string) bool {
	base := strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))
	return base == mediaframe.ContentType
}

func acceptsMediaFrame(accept string) bool {
	if strings.TrimSpace(accept) == "" {
		return false
	}
	for _, part := range strings.Split(accept, ",") {
		if isMediaFrameContentType(part) {
			return true
		}
	}
	return false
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
	if r == nil || r.auth == nil || (r.adapter == nil && r.localMediaFrameFn == nil) || r.mediaPlane == nil {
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
		PolicyVersion: payload.PolicyVersion,
		AuthGen:       payload.AuthGen,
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

	frameFn := r.localMediaFrameFn
	if frameFn == nil && r.adapter != nil {
		frameFn = r.adapter.streamSegmentFramesLocal
	}
	if acceptsMediaFrame(req.Header.Get("Accept")) && frameFn != nil {
		var (
			fw             *mediaframe.Writer
			headersWritten bool
			framedMode     bool
		)
		_, err = frameFn(execCtx, tcReq, func(hdr mediaframe.Header, chunk []byte) error {
			if len(chunk) == 0 {
				return nil
			}
			if !headersWritten {
				if hdr.Type == mediaframe.TypePart || hdr.Type == mediaframe.TypeInit {
					framedMode = true
					w.Header().Set("Content-Type", mediaframe.ContentType)
					w.Header().Set("Cache-Control", "no-store")
					w.Header().Set("Trailer", headerComputeError)
					w.WriteHeader(http.StatusOK)
					fw = mediaframe.NewWriter(w)
				} else {
					framedMode = false
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Cache-Control", "no-store")
					w.Header().Set("Trailer", headerComputeError)
					w.WriteHeader(http.StatusOK)
				}
				headersWritten = true
			}
			if framedMode {
				if hdr.Type == 0 {
					hdr.Type = mediaframe.TypePart
				}
				if werr := fw.WriteFrame(hdr, chunk); werr != nil {
					return werr
				}
			} else {
				if _, werr := w.Write(chunk); werr != nil {
					return werr
				}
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
			errCode := classifyComputeTrailerError(err)
			if framedMode && fw != nil {
				_ = fw.WriteError(0, mediaframe.ErrorPayload{
					Code:    errCode,
					Message: err.Error(),
				})
				if flusher != nil {
					flusher.Flush()
				}
			}
			w.Header().Set(headerComputeError, errCode)
			return
		}
		if framedMode && fw != nil {
			_ = fw.WriteFrame(mediaframe.Header{
				Type:      mediaframe.TypeEOS,
				Flags:     mediaframe.FlagFinalPart,
				SegIndex:  mediaframe.NoSegment,
				PartIndex: mediaframe.NoPart,
			}, nil)
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		if !headersWritten {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
		}
		return
	}

	if r.adapter == nil {
		http.Error(w, "compute adapter unavailable", http.StatusServiceUnavailable)
		return
	}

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
