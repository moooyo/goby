package mediaplane

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultLLHLSBlockTimeout    = 3 * time.Second
	defaultLLHLSProducerTimeout = 2 * time.Minute
	defaultLLHLSMaxStreams      = 512
	defaultLLHLSPartTargetMS    = hls.DefaultLLHLSPartTargetMS
	defaultVideoTimescale       = uint32(90_000)
)

type llhlsStreamKey struct {
	assetID       int64
	mediaRevision int32
	profileHash   string
	track         string
}

type llhlsPartMeta struct {
	durationMS  int64
	independent bool
}

type llhlsSegState struct {
	parts    []llhlsPartMeta
	complete bool
	inFlight bool
	err      error
}

type llhlsSegSnapshot struct {
	parts    []llhlsPartMeta
	complete bool
	inFlight bool
}

type llhlsStream struct {
	mu        sync.Mutex
	notifyCh  chan struct{}
	segments  map[int]*llhlsSegState
	lastTouch time.Time
}

func newLLHLSStream(now time.Time) *llhlsStream {
	return &llhlsStream{
		notifyCh:  make(chan struct{}),
		segments:  make(map[int]*llhlsSegState),
		lastTouch: now,
	}
}

func (st *llhlsStream) broadcastLocked() {
	close(st.notifyCh)
	st.notifyCh = make(chan struct{})
}

func (st *llhlsStream) beginSegment(segIdx int, startIfIdle bool) (started bool, complete bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	seg := st.segments[segIdx]
	if seg == nil {
		if !startIfIdle {
			return false, false
		}
		seg = &llhlsSegState{inFlight: true}
		st.segments[segIdx] = seg
		return true, false
	}
	if seg.complete {
		return false, true
	}
	if seg.inFlight {
		return false, false
	}
	if startIfIdle {
		seg.inFlight = true
		seg.err = nil
		seg.parts = nil
		return true, false
	}
	return false, false
}

func (st *llhlsStream) publishPart(segIdx, partIdx int, meta llhlsPartMeta) {
	if segIdx < 0 || partIdx < 0 {
		return
	}
	if meta.durationMS <= 0 {
		meta.durationMS = defaultLLHLSPartTargetMS
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	seg := st.segments[segIdx]
	if seg == nil {
		seg = &llhlsSegState{}
		st.segments[segIdx] = seg
	}
	if partIdx >= len(seg.parts) {
		grown := make([]llhlsPartMeta, partIdx+1)
		copy(grown, seg.parts)
		for i := len(seg.parts); i < partIdx; i++ {
			if grown[i].durationMS <= 0 {
				grown[i].durationMS = defaultLLHLSPartTargetMS
			}
		}
		seg.parts = grown
	}
	seg.parts[partIdx] = meta
	st.broadcastLocked()
}

func (st *llhlsStream) completeSegment(segIdx int, finalErr error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	seg := st.segments[segIdx]
	if seg == nil {
		seg = &llhlsSegState{}
		st.segments[segIdx] = seg
	}
	seg.inFlight = false
	if finalErr == nil {
		seg.complete = true
		seg.err = nil
	} else {
		seg.err = finalErr
	}
	st.broadcastLocked()
}

func (st *llhlsStream) markCompleteWithParts(segIdx int, parts []llhlsPartMeta) {
	st.mu.Lock()
	defer st.mu.Unlock()
	seg := st.segments[segIdx]
	if seg == nil {
		seg = &llhlsSegState{}
		st.segments[segIdx] = seg
	}
	if len(parts) > 0 {
		cp := make([]llhlsPartMeta, len(parts))
		copy(cp, parts)
		seg.parts = cp
	}
	seg.complete = true
	seg.inFlight = false
	seg.err = nil
	st.broadcastLocked()
}

func (st *llhlsStream) isSatisfiedLocked(msn, part int) bool {
	seg := st.segments[msn]
	if seg == nil {
		return false
	}
	if part < 0 {
		return seg.complete
	}
	if seg.complete {
		return true
	}
	return len(seg.parts) > part
}

func (st *llhlsStream) isSatisfied(msn, part int) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.isSatisfiedLocked(msn, part)
}

func (st *llhlsStream) waitForPart(ctx context.Context, segIdx, partIdx int) (bool, error) {
	for {
		st.mu.Lock()
		seg := st.segments[segIdx]
		if seg != nil && len(seg.parts) > partIdx {
			st.mu.Unlock()
			return true, nil
		}
		if seg != nil && seg.complete {
			st.mu.Unlock()
			return false, ErrInvalidSegment
		}
		if seg != nil && !seg.inFlight && seg.err != nil {
			err := seg.err
			st.mu.Unlock()
			return false, err
		}
		if seg == nil || !seg.inFlight {
			st.mu.Unlock()
			return false, ErrInvalidSegment
		}
		ch := st.notifyCh
		st.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

func (st *llhlsStream) waitForPlaylistReload(ctx context.Context, msn, part int, maxWait time.Duration) error {
	st.mu.Lock()
	if st.isSatisfiedLocked(msn, part) {
		st.mu.Unlock()
		return nil
	}
	if seg := st.segments[msn]; seg != nil && !seg.inFlight && seg.err != nil {
		st.mu.Unlock()
		return nil
	}
	ch := st.notifyCh
	st.mu.Unlock()

	if maxWait <= 0 {
		maxWait = defaultLLHLSBlockTimeout
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()

	for {
		select {
		case <-ch:
			st.mu.Lock()
			if st.isSatisfiedLocked(msn, part) {
				st.mu.Unlock()
				return nil
			}
			if seg := st.segments[msn]; seg != nil && !seg.inFlight && seg.err != nil {
				st.mu.Unlock()
				return nil
			}
			ch = st.notifyCh
			st.mu.Unlock()
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (st *llhlsStream) segmentState(idx int) (llhlsSegSnapshot, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	seg, ok := st.segments[idx]
	if !ok || seg == nil {
		return llhlsSegSnapshot{}, false
	}
	var parts []llhlsPartMeta
	if len(seg.parts) > 0 {
		parts = make([]llhlsPartMeta, len(seg.parts))
		copy(parts, seg.parts)
	}
	return llhlsSegSnapshot{
		parts:    parts,
		complete: seg.complete,
		inFlight: seg.inFlight,
	}, true
}

func (st *llhlsStream) snapshot() map[int]llhlsSegSnapshot {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make(map[int]llhlsSegSnapshot, len(st.segments))
	for idx, seg := range st.segments {
		var parts []llhlsPartMeta
		if len(seg.parts) > 0 {
			parts = make([]llhlsPartMeta, len(seg.parts))
			copy(parts, seg.parts)
		}
		out[idx] = llhlsSegSnapshot{
			parts:    parts,
			complete: seg.complete,
			inFlight: seg.inFlight,
		}
	}
	return out
}

type llhlsTracker struct {
	mu         sync.Mutex
	streams    map[llhlsStreamKey]*llhlsStream
	maxStreams int
}

func newLLHLSTracker(maxStreams int) *llhlsTracker {
	if maxStreams <= 0 {
		maxStreams = defaultLLHLSMaxStreams
	}
	return &llhlsTracker{
		streams:    make(map[llhlsStreamKey]*llhlsStream),
		maxStreams: maxStreams,
	}
}

func (t *llhlsTracker) getIfActive(key llhlsStreamKey, now time.Time) *llhlsStream {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st, ok := t.streams[key]; ok {
		st.lastTouch = now
		return st
	}
	return nil
}

func (t *llhlsTracker) getOrCreate(key llhlsStreamKey, now time.Time) *llhlsStream {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st, ok := t.streams[key]; ok {
		st.lastTouch = now
		return st
	}
	if len(t.streams) >= t.maxStreams {
		var (
			oldestKey llhlsStreamKey
			oldestTS  time.Time
			found     bool
		)
		for k, v := range t.streams {
			if !found || v.lastTouch.Before(oldestTS) {
				oldestKey = k
				oldestTS = v.lastTouch
				found = true
			}
		}
		if found {
			delete(t.streams, oldestKey)
		}
	}
	st := newLLHLSStream(now)
	t.streams[key] = st
	return st
}

// llhlsPartCacheKey constructs the deterministic atomic segcache key for a
// completed 500ms LL-HLS partial segment ("part:<segIdx>:<partIdx>").
func llhlsPartCacheKey(assetID int64, mediaRev int32, profile, trackKey string, segIdx, partIdx int) segcache.SegmentKey {
	partTrack := fmt.Sprintf("part:%d:%d", segIdx, partIdx)
	if trackKey != "" && trackKey != "video" {
		partTrack = fmt.Sprintf("%s:part:%d:%d", trackKey, segIdx, partIdx)
	}
	return segcache.SegmentKey{
		AssetID:       assetID,
		MediaRevision: mediaRev,
		ProfileHash:   profile,
		Track:         partTrack,
		Index:         partIdx,
	}
}

type llhlsPlaylistParams struct {
	enabled bool
	hasMSN  bool
	msn     int
	part    int // -1 when _HLS_part is omitted
}

func parseLLHLSPlaylistParams(rawQuery string) (llhlsPlaylistParams, error) {
	llVal := strings.TrimSpace(ticket.ExtractQueryParam(rawQuery, "ll"))
	rawMSN := strings.TrimSpace(ticket.ExtractQueryParam(rawQuery, "_HLS_msn"))
	rawPart := strings.TrimSpace(ticket.ExtractQueryParam(rawQuery, "_HLS_part"))

	p := llhlsPlaylistParams{part: -1}
	if llVal == "1" || strings.EqualFold(llVal, "true") {
		p.enabled = true
	}
	if rawPart != "" && rawMSN == "" {
		return llhlsPlaylistParams{}, fmt.Errorf("%w: _HLS_part requires _HLS_msn", ErrInvalidRequest)
	}
	if rawMSN != "" {
		msn, err := strconv.Atoi(rawMSN)
		if err != nil || msn < 0 {
			return llhlsPlaylistParams{}, fmt.Errorf("%w: invalid _HLS_msn", ErrInvalidRequest)
		}
		p.enabled = true
		p.hasMSN = true
		p.msn = msn
	}
	if rawPart != "" {
		part, err := strconv.Atoi(rawPart)
		if err != nil || part < 0 {
			return llhlsPlaylistParams{}, fmt.Errorf("%w: invalid _HLS_part", ErrInvalidRequest)
		}
		p.part = part
	}
	return p, nil
}

// parseM4SPartIndex parses LL-HLS partial segment path parameters of the form
// "<segIdx>.<partIdx>.m4s" (e.g. "0.0.m4s", "12.3.m4s").
func parseM4SPartIndex(segment string) (segIdx, partIdx int, ok bool) {
	raw, cut := strings.CutSuffix(segment, ".m4s")
	if !cut || raw == "" {
		return -1, -1, false
	}
	segRaw, partRaw, hasDot := strings.Cut(raw, ".")
	if !hasDot || segRaw == "" || partRaw == "" || strings.Contains(partRaw, ".") {
		return -1, -1, false
	}
	if !isASCIIUnsignedDigits(segRaw) || !isASCIIUnsignedDigits(partRaw) {
		return -1, -1, false
	}
	sIdx, err1 := strconv.Atoi(segRaw)
	pIdx, err2 := strconv.Atoi(partRaw)
	if err1 != nil || err2 != nil || sIdx < 0 || pIdx < 0 {
		return -1, -1, false
	}
	return sIdx, pIdx, true
}

func isASCIIUnsignedDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ServeTranscodePart serves a completed 500ms LL-HLS partial media segment
// (/seg/{segIdx}.{partIdx}.m4s or /video/seg/{segIdx}.{partIdx}.m4s) atomically
// with exact Content-Length and Cache-Control: public, max-age=31536000, immutable.
func (s *Service) ServeTranscodePart(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	profile string,
	segIndex, partIndex int,
) error {
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		return err
	}
	if decoded, ok := playback.DecodeProfileToken(strings.TrimSpace(profile)); ok && decoded.IsAudioOnly() {
		return ErrInvalidRequest
	}
	if segIndex < 0 || partIndex < 0 {
		return ErrInvalidSegment
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, &claims, asset.DurationMS)
	relStartMS, durMS, err := s.gridSlotBounds(win.durationMS, segIndex)
	if err != nil {
		return err
	}
	startMS := win.startMS + relStartMS
	trackKey := windowScopedTrack("video", win)

	partKey := llhlsPartCacheKey(asset.AssetID, asset.MediaRevision, profile, trackKey, segIndex, partIndex)
	if s.segments != nil {
		if data, hitErr := s.segments.Get(ctx, partKey); hitErr == nil {
			writeBytesResponse(w, r, contentTypeISOSegment, cacheControlImmutable, data)
			return nil
		}
	}

	sKey := llhlsStreamKey{
		assetID:       asset.AssetID,
		mediaRevision: asset.MediaRevision,
		profileHash:   profile,
		track:         trackKey,
	}
	stream := s.llhls.getOrCreate(sKey, s.now())

	// Warm parent segment fallback: if the full parent segment is already cached
	// in segcache, split its moof+mdat fragments into atomic cached parts without
	// invoking the transcoder again.
	parentKey := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   profile,
		Track:         trackKey,
		Index:         segIndex,
	}
	if s.segments != nil {
		if parentData, hitErr := s.segments.Get(ctx, parentKey); hitErr == nil && len(parentData) > 0 {
			parts := s.populateLLHLSPartsFromParent(ctx, stream, asset, profile, trackKey, segIndex, durMS, parentData)
			if partIndex < len(parts) {
				writeBytesResponse(w, r, contentTypeISOSegment, cacheControlImmutable, parts[partIndex])
				return nil
			}
			return ErrInvalidSegment
		}
	}

	// Cold miss: ensure a singleflight progressive producer is running for segIndex,
	// then wait until partIndex lands atomically in segcache.
	if s.transcoder == nil {
		return ErrNoTranscoder
	}
	s.ensureLLHLSSegmentProducer(ctx, stream, asset, backend, claims, profile, trackKey, segIndex, startMS, durMS)

	ready, waitErr := stream.waitForPart(ctx, segIndex, partIndex)
	if waitErr != nil {
		return waitErr
	}
	if !ready {
		return ErrInvalidSegment
	}
	if s.segments != nil {
		if data, hitErr := s.segments.Get(ctx, partKey); hitErr == nil {
			writeBytesResponse(w, r, contentTypeISOSegment, cacheControlImmutable, data)
			return nil
		}
	}
	return ErrInvalidSegment
}

func (s *Service) serveTranscodeLLHLSPlaylist(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	asset AssetMeta,
	backend storage.Backend,
	profile, rawQuery string,
	win mediaWindow,
	startMS int64,
	params llhlsPlaylistParams,
) error {
	gridSegments, err := hls.FixedGridSegments(win.durationMS, s.gridMS)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	if params.hasMSN && params.msn >= len(gridSegments) {
		return ErrInvalidSegment
	}

	trackKey := windowScopedTrack("video", win)
	sKey := llhlsStreamKey{
		assetID:       asset.AssetID,
		mediaRevision: asset.MediaRevision,
		profileHash:   profile,
		track:         trackKey,
	}
	stream := s.llhls.getOrCreate(sKey, s.now())

	// Blocking reload when _HLS_msn / _HLS_part is requested.
	if params.hasMSN && !stream.isSatisfied(params.msn, params.part) {
		parentKey := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   profile,
			Track:         trackKey,
			Index:         params.msn,
		}
		hydrated := false
		if s.segments != nil {
			if parentData, hitErr := s.segments.Get(ctx, parentKey); hitErr == nil && len(parentData) > 0 {
				s.populateLLHLSPartsFromParent(ctx, stream, asset, profile, trackKey, params.msn, gridSegments[params.msn].DurationMS(), parentData)
				hydrated = true
			}
		}
		if !hydrated && s.transcoder != nil {
			if claims, ok := requestClaimsFromContext(ctx); ok && claims.AllowTranscode {
				slotStartMS := win.startMS + gridSegments[params.msn].StartMS
				slotDurMS := gridSegments[params.msn].DurationMS()
				s.ensureLLHLSSegmentProducer(ctx, stream, asset, backend, claims, profile, trackKey, params.msn, slotStartMS, slotDurMS)
			}
		}
		if !stream.isSatisfied(params.msn, params.part) {
			if waitErr := stream.waitForPlaylistReload(ctx, params.msn, params.part, s.llhlsBlockTimeout); waitErr != nil {
				return waitErr
			}
		}
	}

	snap := stream.snapshot()
	tq := ticketQueryOnly(rawQuery)

	// When a client performs a random seek via _HLS_msn > 0 and earlier segments
	// are uncached, anchor the playlist window to the contiguous cached run
	// ending at params.msn so the blocking reload always includes the sought MSN
	// instead of breaking at i=0 with zero segments (RFC 8216bis §6.2.5.2).
	windowStart := 0
	if params.hasMSN && params.msn > 0 {
		allPriorComplete := true
		for j := 0; j < params.msn; j++ {
			if st, ok := snap[j]; !ok || !st.complete {
				allPriorComplete = false
				break
			}
		}
		if !allPriorComplete {
			windowStart = params.msn
			for windowStart > 0 {
				if st, ok := snap[windowStart-1]; ok && st.complete {
					windowStart--
				} else {
					break
				}
			}
		}
	}

	llSegments := make([]hls.LLHLSSegmentSpec, 0, len(gridSegments)-windowStart)
	preloadHintURI := ""
	allComplete := true

	for i := windowStart; i < len(gridSegments); i++ {
		gSeg := gridSegments[i]
		st, hasState := snap[i]
		isComplete := hasState && st.complete
		if !isComplete && s.segments != nil {
			parentKey := segcache.SegmentKey{
				AssetID:       asset.AssetID,
				MediaRevision: asset.MediaRevision,
				ProfileHash:   profile,
				Track:         trackKey,
				Index:         i,
			}
			if parentData, hitErr := s.segments.Get(ctx, parentKey); hitErr == nil && len(parentData) > 0 {
				s.populateLLHLSPartsFromParent(ctx, stream, asset, profile, trackKey, i, gSeg.DurationMS(), parentData)
				st, _ = stream.segmentState(i)
				isComplete = st.complete
			}
		}

		parts := make([]hls.LLHLSPartSpec, 0, len(st.parts))
		for pIdx, pm := range st.parts {
			parts = append(parts, hls.LLHLSPartSpec{
				DurationMS:  pm.durationMS,
				URI:         appendQuery(fmt.Sprintf("seg/%d.%d.m4s", i, pIdx), tq),
				Independent: pm.independent,
			})
		}

		if isComplete {
			llSegments = append(llSegments, hls.LLHLSSegmentSpec{
				DurationMS: gSeg.DurationMS(),
				URI:        appendQuery(fmt.Sprintf("seg/%d.m4s", i), tq),
				Complete:   true,
				Parts:      parts,
			})
			continue
		}

		allComplete = false
		if len(parts) > 0 {
			llSegments = append(llSegments, hls.LLHLSSegmentSpec{
				DurationMS: gSeg.DurationMS(),
				Complete:   false,
				Parts:      parts,
			})
			preloadHintURI = appendQuery(fmt.Sprintf("seg/%d.%d.m4s", i, len(parts)), tq)
		} else {
			hintSeg := i
			if i == 0 && startMS > 0 && s.gridMS > 0 {
				if candidate := int(startMS / s.gridMS); candidate >= 0 && candidate < len(gridSegments) {
					hintSeg = candidate
				}
			}
			preloadHintURI = appendQuery(fmt.Sprintf("seg/%d.0.m4s", hintSeg), tq)
		}
		break
	}

	targetSec := hls.TargetDurationSeconds(gridSegments)
	body, err := hls.BuildLLHLSPlaylist(hls.LLHLSPlaylistSpec{
		InitURI:           appendQuery("init.mp4", tq),
		TargetDurationSec: targetSec,
		PartTargetMS:      defaultLLHLSPartTargetMS,
		MediaSequence:     windowStart,
		StartMS:           startMS,
		Segments:          llSegments,
		PreloadHintURI:    preloadHintURI,
		EndList:           allComplete,
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}

	cc := cacheControlNoStore
	if allComplete {
		cc = cacheControlPlaylist
	}
	writeBytesResponse(w, r, contentTypeHLS, cc, body)
	return nil
}

func (s *Service) buildTranscodeVideoRequest(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	claims ticket.Claims,
	profile, trackKey string,
	segIndex int,
	startMS, durMS int64,
) TranscodeRequest {
	var specPtr *TranscodeSpec
	if spec, ok := s.LookupTranscodeSpec(profile); ok {
		specCopy := spec
		specCopy.AudioCodec = ""
		specCopy.AudioChannels = 0
		specCopy.SelectedAudioIdx = -1
		specPtr = &specCopy
	}
	req := TranscodeRequest{
		Mode:          TranscodeModeWindowCMAF,
		Asset:         asset,
		Backend:       backend,
		Claims:        claims,
		ProfileHash:   profile,
		Track:         trackKey,
		AudioTrackIdx: -1,
		SegmentIndex:  segIndex,
		GridMS:        s.gridMS,
		StartMS:       startMS,
		DurationMS:    durMS,
		Spec:          specPtr,
	}
	needsEmbeddedSub := specPtr != nil && specPtr.BurnSubtitleIdx >= 0 && !isExternalSubtitleIndex(asset, specPtr.BurnSubtitleIdx)
	if backend != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) && (!needsEmbeddedSub || isMKVContainer(asset.Container, asset.RelPath)) {
		if cached, idxErr := s.getOrLoadIndex(ctx, asset, backend); idxErr == nil && cached.index.VideoTrack != nil && len(cached.segments) > 0 {
			s.attachDemuxWindowReader(&req, cached, asset, backend, true, -1, needsEmbeddedSub)
		}
	}
	return req
}

func (s *Service) ensureLLHLSSegmentProducer(
	ctx context.Context,
	stream *llhlsStream,
	asset AssetMeta,
	backend storage.Backend,
	claims ticket.Claims,
	profile, trackKey string,
	segIndex int,
	startMS, durMS int64,
) {
	started, complete := stream.beginSegment(segIndex, true)
	if !started || complete {
		return
	}

	prodCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultLLHLSProducerTimeout)
	parentKey := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   profile,
		Track:         trackKey,
		Index:         segIndex,
	}

	go func() {
		defer cancel()
		req := s.buildTranscodeVideoRequest(prodCtx, asset, backend, claims, profile, trackKey, segIndex, startMS, durMS)

		mfProg, hasMF := s.transcoder.(MediaFrameTranscodeProvider)
		prog, hasProg := s.transcoder.(ProgressiveTranscodeProvider)
		if hasMF || hasProg {
			cacher, hasCacher := s.transcoder.(segmentCachingTranscoder)
			shouldPutParent := s.segments != nil && (!hasCacher || !cacher.CachesSegments())
			var (
				fullBuf      []byte
				bundleBuild  mediaframe.BundleBuilder
				allPartsMeta = true
			)
			partIdx := 0

			handlePart := func(hdr mediaframe.Header, chunk []byte) error {
				if len(chunk) == 0 {
					return nil
				}
				if shouldPutParent {
					if hdr.Type == mediaframe.TypePart {
						cp := make([]byte, len(chunk))
						copy(cp, chunk)
						bundleBuild.AddPart(hdr, cp)
					} else {
						allPartsMeta = false
					}
					fullBuf = append(fullBuf, chunk...)
				}
				s.publishLLHLSChunkWithHeader(prodCtx, stream, asset, profile, trackKey, segIndex, partIdx, durMS, hdr, chunk)
				partIdx++
				return nil
			}

			var streamErr error
			if hasMF {
				_, streamErr = mfProg.StreamSegmentFrames(prodCtx, req, handlePart)
			} else {
				_, streamErr = prog.StreamSegment(prodCtx, req, func(chunk []byte) error {
					return handlePart(mediaframe.Header{}, chunk)
				})
			}
			if streamErr == nil && shouldPutParent && len(fullBuf) > 0 {
				if allPartsMeta && bundleBuild.Len() > 0 {
					_ = s.segments.Put(prodCtx, parentKey, bundleBuild.Build())
				} else {
					_ = s.segments.Put(prodCtx, parentKey, fullBuf)
				}
			}
			stream.completeSegment(segIndex, streamErr)
			return
		}

		data, err := s.transcoder.EnsureSegment(prodCtx, req)
		if err != nil {
			stream.completeSegment(segIndex, err)
			return
		}
		if s.segments != nil && len(data) > 0 {
			cacher, hasCacher := s.transcoder.(segmentCachingTranscoder)
			if !hasCacher || !cacher.CachesSegments() {
				_ = s.segments.Put(prodCtx, parentKey, data)
			}
		}
		s.populateLLHLSPartsFromParent(prodCtx, stream, asset, profile, trackKey, segIndex, durMS, data)
	}()
}

func (s *Service) publishLLHLSChunk(
	ctx context.Context,
	stream *llhlsStream,
	asset AssetMeta,
	profile, trackKey string,
	segIndex, partIndex int,
	segDurMS int64,
	chunk []byte,
) {
	s.publishLLHLSChunkWithHeader(ctx, stream, asset, profile, trackKey, segIndex, partIndex, segDurMS, mediaframe.Header{}, chunk)
}

func (s *Service) publishLLHLSChunkWithHeader(
	ctx context.Context,
	stream *llhlsStream,
	asset AssetMeta,
	profile, trackKey string,
	segIndex, partIndex int,
	segDurMS int64,
	hdr mediaframe.Header,
	chunk []byte,
) {
	if len(chunk) == 0 {
		return
	}
	if s.segments != nil {
		partKey := llhlsPartCacheKey(asset.AssetID, asset.MediaRevision, profile, trackKey, segIndex, partIndex)
		_ = s.segments.Put(ctx, partKey, chunk)
	}
	var (
		partDurMS   int64
		independent bool
	)
	if hdr.Type == mediaframe.TypePart {
		// Verbatim mediaframe.v1 metadata from Rust goby-gpu-helper: zero fMP4 box parsing.
		if hdr.DurationUS > 0 {
			partDurMS = int64((uint64(hdr.DurationUS) + 500) / 1000)
		}
		independent = hdr.IsIDR()
	} else {
		partDurMS = parseMOOFDurationMS(chunk, defaultVideoTimescale)
		independent = moofChunkIsIndependent(chunk, partIndex)
	}
	if partDurMS <= 0 {
		partDurMS = defaultLLHLSPartTargetMS
	}
	if segDurMS > 0 && segDurMS < partDurMS {
		partDurMS = segDurMS
	}
	stream.publishPart(segIndex, partIndex, llhlsPartMeta{
		durationMS:  partDurMS,
		independent: independent,
	})
}

func (s *Service) populateLLHLSPartsFromParent(
	ctx context.Context,
	stream *llhlsStream,
	asset AssetMeta,
	profile, trackKey string,
	segIndex int,
	segDurMS int64,
	parentData []byte,
) [][]byte {
	// Fast zero-reparse path: derive #EXT-X-PART metadata and zero-copy byte slices
	// directly from a cached mediaframe.SegmentBundle without calling splitMOOFMDATParts.
	if bParts, payload, ok := mediaframe.DecodeBundle(parentData); ok {
		parts := make([][]byte, 0, len(bParts))
		metas := make([]llhlsPartMeta, 0, len(bParts))
		fallbackDurMS := defaultLLHLSPartTargetMS
		if segDurMS > 0 && len(bParts) > 0 {
			if avg := segDurMS / int64(len(bParts)); avg > 0 && avg <= defaultLLHLSPartTargetMS {
				fallbackDurMS = avg
			} else if segDurMS < fallbackDurMS {
				fallbackDurMS = segDurMS
			}
		}
		for _, pm := range bParts {
			partBytes, sok := pm.Slice(payload)
			if !sok {
				continue
			}
			partDurMS := int64((uint64(pm.DurationUS) + 500) / 1000)
			if partDurMS <= 0 {
				partDurMS = fallbackDurMS
			}
			if segDurMS > 0 && segDurMS < partDurMS {
				partDurMS = segDurMS
			}
			parts = append(parts, partBytes)
			metas = append(metas, llhlsPartMeta{
				durationMS:  partDurMS,
				independent: pm.IsIDR(),
			})
		}
		stream.markCompleteWithParts(segIndex, metas)
		return parts
	}

	parts := splitMOOFMDATParts(parentData)
	metas := make([]llhlsPartMeta, 0, len(parts))
	fallbackDurMS := defaultLLHLSPartTargetMS
	if segDurMS > 0 && len(parts) > 0 {
		if avg := segDurMS / int64(len(parts)); avg > 0 && avg <= defaultLLHLSPartTargetMS {
			fallbackDurMS = avg
		} else if segDurMS < fallbackDurMS {
			fallbackDurMS = segDurMS
		}
	}
	for i, partBytes := range parts {
		if s.segments != nil && len(partBytes) > 0 {
			partKey := llhlsPartCacheKey(asset.AssetID, asset.MediaRevision, profile, trackKey, segIndex, i)
			_ = s.segments.Put(ctx, partKey, partBytes)
		}
		partDurMS := parseMOOFDurationMS(partBytes, defaultVideoTimescale)
		if partDurMS <= 0 {
			partDurMS = fallbackDurMS
		}
		if segDurMS > 0 && segDurMS < partDurMS {
			partDurMS = segDurMS
		}
		metas = append(metas, llhlsPartMeta{
			durationMS:  partDurMS,
			independent: moofChunkIsIndependent(partBytes, i),
		})
	}
	stream.markCompleteWithParts(segIndex, metas)
	return parts
}

// splitMOOFMDATParts splits a CMAF media segment into atomic moof+mdat partial
// segment slices (attaching any leading styp/sidx boxes to part 0). If data
// does not contain ISO BMFF moof boxes, the entire slice is returned as part 0.
func splitMOOFMDATParts(data []byte) [][]byte {
	if len(data) == 0 {
		return nil
	}
	var parts [][]byte
	pos := 0
	partStart := 0
	seenMOOF := false

	for pos+8 <= len(data) {
		boxSize := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		boxType := string(data[pos+4 : pos+8])
		hdrLen := int64(8)
		if boxSize == 1 {
			if pos+16 > len(data) {
				break
			}
			boxSize = int64(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdrLen = 16
		} else if boxSize == 0 {
			boxSize = int64(len(data) - pos)
		}
		if boxSize < hdrLen || int64(pos)+boxSize > int64(len(data)) {
			break
		}
		if boxType == "moof" {
			if seenMOOF && pos > partStart {
				parts = append(parts, data[partStart:pos])
				partStart = pos
			}
			seenMOOF = true
		}
		pos += int(boxSize)
	}
	if !seenMOOF {
		return [][]byte{data}
	}
	if partStart < len(data) {
		parts = append(parts, data[partStart:])
	}
	return parts
}

// moofChunkIsIndependent reports whether a progressive CMAF chunk starts with
// an independent IDR frame. Part 0 of every fixed-grid segment always begins on
// a forced IDR keyframe; subsequent parts inspect tfhd/trun sample flags if
// present.
func moofChunkIsIndependent(chunk []byte, partIdx int) bool {
	if partIdx == 0 {
		return true
	}
	// Walk top-level boxes looking for moof -> traf -> tfhd/trun sample flags.
	pos := 0
	for pos+8 <= len(chunk) {
		sz := int(binary.BigEndian.Uint32(chunk[pos : pos+4]))
		typ := string(chunk[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(chunk) {
			return false
		}
		if typ == "moof" {
			return inspectMOOFIndependent(chunk[pos+8 : pos+sz])
		}
		pos += sz
	}
	return false
}

func inspectMOOFIndependent(moofPayload []byte) bool {
	pos := 0
	for pos+8 <= len(moofPayload) {
		sz := int(binary.BigEndian.Uint32(moofPayload[pos : pos+4]))
		typ := string(moofPayload[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(moofPayload) {
			return false
		}
		if typ == "traf" {
			return inspectTRAFIndependent(moofPayload[pos+8 : pos+sz])
		}
		pos += sz
	}
	return false
}

func inspectTRAFIndependent(trafPayload []byte) bool {
	var (
		hasDefFlags   bool
		defFlags      uint32
		hasFirstFlags bool
		firstFlags    uint32
	)
	pos := 0
	for pos+8 <= len(trafPayload) {
		sz := int(binary.BigEndian.Uint32(trafPayload[pos : pos+4]))
		typ := string(trafPayload[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(trafPayload) {
			return false
		}
		body := trafPayload[pos+8 : pos+sz]
		switch typ {
		case "tfhd":
			if len(body) >= 8 {
				flags := uint32(body[1])<<16 | uint32(body[2])<<8 | uint32(body[3])
				off := 8
				if (flags & 0x000001) != 0 {
					off += 8
				}
				if (flags & 0x000002) != 0 {
					off += 4
				}
				if (flags & 0x000008) != 0 {
					off += 4
				}
				if (flags & 0x000010) != 0 {
					off += 4
				}
				if (flags&0x000020) != 0 && off+4 <= len(body) {
					defFlags = binary.BigEndian.Uint32(body[off : off+4])
					hasDefFlags = true
				}
			}
		case "trun":
			if len(body) >= 8 {
				flags := uint32(body[1])<<16 | uint32(body[2])<<8 | uint32(body[3])
				sampleCount := binary.BigEndian.Uint32(body[4:8])
				off := 8
				if (flags & 0x000001) != 0 {
					off += 4
				}
				if (flags&0x000004) != 0 && off+4 <= len(body) {
					firstFlags = binary.BigEndian.Uint32(body[off : off+4])
					hasFirstFlags = true
				} else if sampleCount > 0 && (flags&0x000400) != 0 {
					if (flags & 0x000100) != 0 {
						off += 4
					}
					if (flags & 0x000200) != 0 {
						off += 4
					}
					if off+4 <= len(body) {
						firstFlags = binary.BigEndian.Uint32(body[off : off+4])
						hasFirstFlags = true
					}
				}
			}
		}
		pos += sz
	}
	var sf uint32
	switch {
	case hasFirstFlags:
		sf = firstFlags
	case hasDefFlags:
		sf = defFlags
	default:
		return false
	}
	// ISO/IEC 14496-12 sample_flags:
	//   sample_is_non_sync_sample = bit 16 (0x00010000) == 0
	//   sample_depends_on         = bits 24..25 ((sf >> 24) & 0x03) == 2 (I-frame)
	return (sf&0x00010000) == 0 && ((sf>>24)&0x03) == 2
}

// parseMOOFDurationMS extracts the summed sample duration of the first moof box
// in chunk using timescale (90,000 Hz for Goby video CMAF). Returns 0 when the
// chunk carries no traf/trun sample duration metadata (e.g. minimal fixtures).
func parseMOOFDurationMS(chunk []byte, timescale uint32) int64 {
	if timescale == 0 || len(chunk) < 16 {
		return 0
	}
	pos := 0
	for pos+8 <= len(chunk) {
		sz := int(binary.BigEndian.Uint32(chunk[pos : pos+4]))
		typ := string(chunk[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(chunk) {
			return 0
		}
		if typ == "moof" {
			return parseMOOFPayloadDurationMS(chunk[pos+8:pos+sz], timescale)
		}
		pos += sz
	}
	return 0
}

func parseMOOFPayloadDurationMS(moofPayload []byte, timescale uint32) int64 {
	pos := 0
	for pos+8 <= len(moofPayload) {
		sz := int(binary.BigEndian.Uint32(moofPayload[pos : pos+4]))
		typ := string(moofPayload[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(moofPayload) {
			return 0
		}
		if typ == "traf" {
			return parseTRAFDurationMS(moofPayload[pos+8:pos+sz], timescale)
		}
		pos += sz
	}
	return 0
}

func parseTRAFDurationMS(trafPayload []byte, timescale uint32) int64 {
	var (
		defDur     uint32
		totalUnits uint64
	)
	pos := 0
	for pos+8 <= len(trafPayload) {
		sz := int(binary.BigEndian.Uint32(trafPayload[pos : pos+4]))
		typ := string(trafPayload[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(trafPayload) {
			return 0
		}
		body := trafPayload[pos+8 : pos+sz]
		switch typ {
		case "tfhd":
			if len(body) >= 8 {
				flags := uint32(body[1])<<16 | uint32(body[2])<<8 | uint32(body[3])
				off := 8
				if (flags & 0x000001) != 0 {
					off += 8
				}
				if (flags & 0x000002) != 0 {
					off += 4
				}
				if (flags&0x000008) != 0 && off+4 <= len(body) {
					defDur = binary.BigEndian.Uint32(body[off : off+4])
				}
			}
		case "trun":
			if len(body) >= 8 {
				flags := uint32(body[1])<<16 | uint32(body[2])<<8 | uint32(body[3])
				sampleCount := binary.BigEndian.Uint32(body[4:8])
				off := 8
				if (flags & 0x000001) != 0 {
					off += 4
				}
				if (flags & 0x000004) != 0 {
					off += 4
				}
				hasDur := (flags & 0x000100) != 0
				hasSize := (flags & 0x000200) != 0
				hasFlags := (flags & 0x000400) != 0
				hasCTO := (flags & 0x000800) != 0
				entryStride := 0
				if hasDur {
					entryStride += 4
				}
				if hasSize {
					entryStride += 4
				}
				if hasFlags {
					entryStride += 4
				}
				if hasCTO {
					entryStride += 4
				}
				if !hasDur {
					totalUnits += uint64(sampleCount) * uint64(defDur)
				} else {
					for i := uint32(0); i < sampleCount && off+entryStride <= len(body); i++ {
						totalUnits += uint64(binary.BigEndian.Uint32(body[off : off+4]))
						off += entryStride
					}
				}
			}
		}
		pos += sz
	}
	if totalUnits == 0 {
		return 0
	}
	// Round to nearest millisecond to avoid 249ms jitter on 24fps 3750-tick frames.
	return int64((totalUnits*1000 + uint64(timescale)/2) / uint64(timescale))
}
