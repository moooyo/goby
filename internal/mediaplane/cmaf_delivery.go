package mediaplane

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	// seekByTimeSegmentIndex is passed internally when a client fetches
	// .../seg/at.m4s?from_ms=<ms> to resolve a variable-GOP or grid segment
	// index by presentation timestamp without polling .m3u8 playlists.
	seekByTimeSegmentIndex = -2

	headerGobyCache    = "X-Goby-Cache"
	headerGobySegIndex = "X-Goby-Seg-Index"
	headerGobySegCount = "X-Goby-Seg-Count"
	headerGobySegEndMS = "X-Goby-Seg-End-MS"
)

func parseSeekFromMS(r *http.Request) (int64, error) {
	if r == nil {
		return 0, nil
	}
	raw := strings.TrimSpace(r.URL.Query().Get("from_ms"))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, ErrInvalidRequest
	}
	return v, nil
}

// findSegmentIndexForMS returns the 0-based index in segments containing
// targetMS (clamped cleanly to [0, len(segments)-1]).
func findSegmentIndexForMS(segments []cmaf.SegmentSpec, targetMS int64) int {
	if len(segments) == 0 || targetMS <= 0 {
		return 0
	}
	i := sort.Search(len(segments), func(i int) bool { return targetMS < segments[i].EndMS })
	return min(i, len(segments)-1)
}

func setCMAFSegmentHeaders(w http.ResponseWriter, cacheStatus string, segIndex, segCount int, segEndMS int64) {
	if cacheStatus != "" {
		w.Header().Set(headerGobyCache, cacheStatus)
	}
	if segIndex >= 0 {
		w.Header().Set(headerGobySegIndex, strconv.Itoa(segIndex))
	}
	if segCount > 0 {
		w.Header().Set(headerGobySegCount, strconv.Itoa(segCount))
	}
	if segEndMS > 0 {
		w.Header().Set(headerGobySegEndMS, strconv.FormatInt(segEndMS, 10))
	}
}

func (s *Service) totalGridSegments(durationMS int64) int {
	return max(1, int(hls.FixedGridCount(durationMS, s.gridMS)))
}

func (s *Service) resolveGridSeekSegmentIndex(durationMS, fromMS int64) int {
	gridMS := s.gridMS
	if gridMS <= 0 {
		gridMS = playback.DefaultGridDurationMS
	}
	total := s.totalGridSegments(durationMS)
	if fromMS <= 0 {
		return 0
	}
	idx := int(fromMS / gridMS)
	if idx >= total {
		idx = total - 1
	}
	if idx < 0 {
		idx = 0
	}
	return idx
}

type cachedDemandObserver interface {
	ObserveCachedSegmentIntent(sessionID, intentRevision int64, key segcache.SegmentKey, mode string, schedule []cmaf.SegmentSpec)
}

type transcodedCMAFSegmentParams struct {
	sessionID      int64
	intentRevision int64
	mode           string
	schedule       []cmaf.SegmentSpec
	key            segcache.SegmentKey
	contentType    string
	cacheControl   string
	segIndex       int
	segCount       int
	segEndMS       int64
	buildReq       func(context.Context) (TranscodeRequest, error)
}

// serveTranscodedCMAFSegment unifies Tier 2 Hybrid Audio and Tier 3 Windowed
// Transcode delivery over standard Chunked CMAF:
//   - Warm segcache hits serve immutable raw fMP4 bytes with exact Content-Length
//     and X-Goby-Cache: HIT.
//   - Cold misses on media segments (segIndex >= 0) progressively flush each
//     atomic moof+mdat part as Rust emits it (X-Goby-Cache: MISS), preserving
//     sub-100ms TTFS while sharing the exact same cache entries as HLS.
func (s *Service) serveTranscodedCMAFSegment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	p transcodedCMAFSegmentParams,
) error {
	// Warm segcache fast path: serve via zero-copy SegmentHandle (sendfile(2) for
	// Arena-backed and NVMe-spilled entries) with exact Content-Length.
	if s.segments != nil {
		if handle, hitErr := segcache.OpenSegment(ctx, s.segments, p.key); hitErr == nil {
			defer handle.Close()
			if observer, ok := s.transcoder.(cachedDemandObserver); ok && p.sessionID > 0 && p.segIndex >= 0 && r != nil && r.Method == http.MethodGet && ctx.Err() == nil && r.Header.Get("Purpose") != "prefetch" && r.Header.Get("Sec-Purpose") != "prefetch" {
				observer.ObserveCachedSegmentIntent(p.sessionID, p.intentRevision, p.key, p.mode, p.schedule)
			}
			setCMAFSegmentHeaders(w, "HIT", p.segIndex, p.segCount, p.segEndMS)
			writeSegmentHandleResponse(w, r, p.contentType, p.cacheControl, handle)
			return nil
		}
	}

	// Cold miss zero-copy progressive streaming path for media segments when supported.
	// compute.Scheduler always writes completed segments directly into segcache.
	zcProg, hasZC := s.transcoder.(ZeroCopyMediaFrameTranscodeProvider)
	if hasZC && p.segIndex >= 0 && (r == nil || r.Method != http.MethodHead) {
		req, reqErr := p.buildReq(ctx)
		if reqErr != nil {
			return reqErr
		}
		req.SkipInitialCacheCheck = s.segments != nil
		flusher, _ := w.(http.Flusher)
		headersWritten := false

		handlePart := func(_ mediaframe.Header, part *segcache.SegmentHandle) error {
			if part == nil || part.Len() == 0 {
				return nil
			}
			if !headersWritten {
				setCMAFSegmentHeaders(w, "MISS", p.segIndex, p.segCount, p.segEndMS)
				w.Header().Set("Content-Type", p.contentType)
				w.Header().Set("Cache-Control", cacheControlNoStore)
				w.WriteHeader(http.StatusOK)
				headersWritten = true
			}
			if _, werr := part.WriteTo(segmentTargetWriter(w, r)); werr != nil {
				return werr
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}

		_, streamErr := zcProg.StreamSegmentHandles(ctx, req, handlePart)
		if streamErr != nil {
			if !headersWritten {
				return streamErr
			}
			// Abort the HTTP response so proxies and players never observe a clean
			// chunked EOF over a truncated segment.
			panic(http.ErrAbortHandler)
		}
		if !headersWritten {
			setCMAFSegmentHeaders(w, "MISS", p.segIndex, p.segCount, p.segEndMS)
			w.Header().Set("Content-Type", p.contentType)
			w.Header().Set("Cache-Control", cacheControlNoStore)
			w.WriteHeader(http.StatusOK)
		}
		return nil
	}

	// Non-progressive / init.mp4 / HEAD fallback via EnsureSegment + singleflight.
	cacheHit := true
	data, err := s.getOrEnsureTranscodedSegment(ctx, p.key, func(computeCtx context.Context) ([]byte, error) {
		cacheHit = false
		if s.transcoder == nil {
			return nil, ErrNoTranscoder
		}
		req, reqErr := p.buildReq(computeCtx)
		if reqErr != nil {
			return nil, reqErr
		}
		return s.transcoder.EnsureSegment(computeCtx, req)
	})
	if err != nil {
		return err
	}

	status := "HIT"
	if !cacheHit {
		status = "MISS"
	}
	setCMAFSegmentHeaders(w, status, p.segIndex, p.segCount, p.segEndMS)
	writeBytesResponse(w, r, p.contentType, p.cacheControl, data)
	return nil
}

// ServeRemuxSegment implements Tier 1 Pure-Go CMAF Remux {N}.m4s (and
// at.m4s?from_ms=...) generation via segcache.Store with zero FFmpeg execution.
func (s *Service) ServeRemuxSegment(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track string, segIndex int) error {
	return s.serveRemuxDelivery(ctx, w, r, assetID, track, segIndex, false)
}

// ServeRemuxRawAudioSegment delivers a zero-transcode GBRA v1 raw audio segment
// ({N}.gbra or at.gbra?from_ms=...) for browser WASM audio decoding (e.g., TrueHD,
// MLP, DTS, AC-3, E-AC-3) directly from storage/BlockReadAheadCache and segcache.
func (s *Service) ServeRemuxRawAudioSegment(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track string, segIndex int) error {
	return s.serveRemuxDelivery(ctx, w, r, assetID, track, segIndex, true)
}

func (s *Service) serveRemuxDelivery(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	track string,
	segIndex int,
	rawAudio bool,
) error {
	if segIndex < 0 && segIndex != seekByTimeSegmentIndex {
		return ErrInvalidSegment
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		return err
	}

	var (
		isVideo        bool
		audioPos       int
		streamIdx      int
		canonicalTrack string
		profileHash    string
		ct             string
	)
	if rawAudio {
		audioPos, canonicalTrack, err = resolveRawAudioTrack(cached.index, track)
		if err != nil {
			return err
		}
		streamIdx = cached.index.AudioTracks[audioPos].ContainerTrackIndex
		profileHash = "cmaf-remux-raw"
		ct = contentTypeRawAudio
	} else {
		isVideo, audioPos, canonicalTrack, err = resolveRemuxTrack(cached.index, track)
		if err != nil {
			return err
		}
		if isVideo {
			streamIdx = cached.index.VideoTrackIdx
		} else {
			streamIdx = cached.index.AudioTracks[audioPos].ContainerTrackIndex
		}
		profileHash = "cmaf-remux"
		ct = contentTypeISOSegment
		if !isVideo {
			ct = contentTypeMP4Audio
		}
	}

	win := resolveMediaWindow(ctx, nil, max(cached.index.DurationMS, asset.DurationMS))
	segments, firstIdx := sliceWindowSegments(cached.segments, win)
	if len(segments) == 0 {
		return ErrInvalidSegment
	}

	isSeekAlias := segIndex == seekByTimeSegmentIndex
	if isSeekAlias {
		fromMS, parseErr := parseSeekFromMS(r)
		if parseErr != nil {
			return parseErr
		}
		segIndex = findSegmentIndexForMS(segments, win.startMS+fromMS)
	}
	if segIndex < 0 || segIndex >= len(segments) {
		return ErrInvalidSegment
	}
	physicalIdx := firstIdx + segIndex
	segSpec := cached.segments[physicalIdx]

	key := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: s.gridMS, Natural: true},
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   profileHash,
		Track:         canonicalTrack,
		Index:         physicalIdx,
	}
	cc := cacheControlImmutable
	if isSeekAlias {
		cc = cacheControlNoStore
	}
	relEndMS := max(min(segments[segIndex].EndMS, win.endMS)-win.startMS, int64(0))

	// Unified warm segcache lookup: serves RAM, memfd ArenaFile, and NVMe-spilled
	// remux segments directly via zero-copy SegmentHandle (sendfile(2)) with zero
	// Stats() calls or origin reads on hot hits.
	if s.segments != nil {
		if handle, hitErr := segcache.OpenSegment(ctx, s.segments, key); hitErr == nil {
			defer func() { _ = handle.Close() }()
			setCMAFSegmentHeaders(w, "HIT", segIndex, len(segments), relEndMS)
			writeSegmentHandleResponse(w, r, ct, cc, handle)
			return nil
		}
	}

	return s.serveRemuxSegmentWithEngine(ctx, w, r, remuxStreamParams{
		asset:          asset,
		cached:         cached,
		key:            key,
		streamIdx:      streamIdx,
		rawAudio:       rawAudio,
		segSpec:        segSpec,
		physicalIdx:    physicalIdx,
		isLastSegment:  physicalIdx == len(cached.segments)-1,
		segIndex:       segIndex,
		segCount:       len(segments),
		relEndMS:       relEndMS,
		isSeekAlias:    isSeekAlias,
		contentType:    ct,
		cacheControl:   cc,
		admissionLimit: s.remuxAdmissionLimit,
	})
}

// resolveAudioSchedule must make the same decision for playlists, init and media.
// Fixed-grid audio is source-window scoped and never needs an origin index lookup.
func (s *Service) resolveAudioSchedule(ctx context.Context, asset AssetMeta, claims ticket.Claims) (*cachedMediaIndex, error) {
	if claims.FixedAudioGrid {
		return nil, nil
	}
	if !isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		return nil, nil
	}
	idx, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		if (!errors.Is(err, cmaf.ErrUnsupported) && !errors.Is(err, cmaf.ErrInvalidIndex)) || s.transcoder == nil {
			return nil, err
		}
		return nil, nil
	}
	if len(idx.segments) == 0 {
		return nil, ErrInvalidSegment
	}
	return idx, nil
}

// resolveTranscodeSchedule resolves the natural-GOP segment schedule for Tier 3
// video playlists and segments whenever the asset is CMAF-indexable and the
// ticket does not force a fixed grid. Unindexable or corrupt containers fall
// back cleanly to the deterministic fixed grid (nil, nil).
func (s *Service) resolveTranscodeSchedule(ctx context.Context, asset AssetMeta, claims ticket.Claims) (*cachedMediaIndex, error) {
	if claims.FixedAudioGrid || claims.SegmentStartMS > 0 || claims.SegmentEndMS > 0 {
		return nil, nil
	}
	if !isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		return nil, nil
	}
	idx, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) || errors.Is(err, cmaf.ErrInvalidIndex) {
			return nil, nil
		}
		return nil, err
	}
	if len(idx.segments) == 0 {
		return nil, nil
	}
	return idx, nil
}

// ServeHybridAudioSegment implements Tier 2 Demuxed Hybrid and Tier 3 Audio
// CMAF init.mp4 (segIndex == -1), {N}.m4s (segIndex >= 0), and
// at.m4s?from_ms=... delivery over standard progressive Chunked CMAF.
func (s *Service) ServeHybridAudioSegment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	profile, track string,
	segIndex int,
) error {
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		return err
	}
	if segIndex < -1 && segIndex != seekByTimeSegmentIndex {
		return ErrInvalidSegment
	}
	audioIdx, canonicalTrack, err := parseHybridAudioTrack(track)
	if err != nil {
		return err
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}
	if audioIdx < 0 {
		audioIdx = defaultAudioTrackIndex(asset)
		if audioIdx >= 0 {
			canonicalTrack = "audio-" + strconv.Itoa(audioIdx)
		}
	}

	var (
		schedule    []cmaf.SegmentSpec
		startMS     int64
		durMS       int64
		segCount    int
		relEndMS    int64
		cacheIdx    = segIndex
		trackKey    = canonicalTrack
		reqSegIndex = segIndex
		isSeekAlias = segIndex == seekByTimeSegmentIndex
	)
	idxCached, idxErr := s.resolveAudioSchedule(ctx, asset, claims)
	if idxErr != nil {
		return idxErr
	}
	if idxCached != nil {
		schedule = idxCached.segments
		win := resolveMediaWindow(ctx, &claims, max(idxCached.index.DurationMS, asset.DurationMS))
		sliced, firstIdx := sliceWindowSegments(schedule, win)
		segCount = len(sliced)
		if isSeekAlias {
			if segCount == 0 {
				return ErrInvalidSegment
			}
			fromMS, parseErr := parseSeekFromMS(r)
			if parseErr != nil {
				return parseErr
			}
			segIndex = findSegmentIndexForMS(sliced, win.startMS+fromMS)
		}
		if segIndex >= 0 {
			if segIndex >= len(sliced) {
				return ErrInvalidSegment
			}
			physicalIdx := firstIdx + segIndex
			cacheIdx = physicalIdx
			reqSegIndex = physicalIdx
			startMS = schedule[physicalIdx].StartMS
			durMS = schedule[physicalIdx].DurationMS()
			relEndMS = max(min(sliced[segIndex].EndMS, win.endMS)-win.startMS, int64(0))
		} else if win.active && firstIdx > 0 && firstIdx < len(schedule) {
			startMS = schedule[firstIdx].StartMS
		}
	} else {
		win := resolveMediaWindow(ctx, &claims, asset.DurationMS)
		segCount = s.totalGridSegments(win.durationMS)
		if isSeekAlias {
			fromMS, parseErr := parseSeekFromMS(r)
			if parseErr != nil {
				return parseErr
			}
			segIndex = s.resolveGridSeekSegmentIndex(win.durationMS, fromMS)
			cacheIdx = segIndex
			reqSegIndex = segIndex
		}
		var relStartMS int64
		relStartMS, durMS, err = s.gridSlotBounds(win.durationMS, segIndex)
		if err != nil {
			return err
		}
		startMS = win.startMS + relStartMS
		if segIndex == -1 {
			startMS = win.startMS
		} else {
			relEndMS = relStartMS + durMS
		}
		trackKey = windowScopedTrack(canonicalTrack, win)
	}

	key := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: s.gridMS, Natural: len(schedule) > 0},
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   profile,
		Track:         trackKey,
		Index:         cacheIdx,
	}
	cc := cacheControlImmutable
	if isSeekAlias {
		cc = cacheControlNoStore
	}

	return s.serveTranscodedCMAFSegment(ctx, w, r, transcodedCMAFSegmentParams{
		sessionID: claims.PlaybackSession(), intentRevision: claims.IntentRevision, mode: TranscodeModeAudioCMAF, schedule: schedule,
		key:          key,
		contentType:  contentTypeMP4Audio,
		cacheControl: cc,
		segIndex:     segIndex,
		segCount:     segCount,
		segEndMS:     relEndMS,
		buildReq: func(computeCtx context.Context) (TranscodeRequest, error) {
			backend, beErr := s.resolveBackend(computeCtx, asset)
			if beErr != nil {
				return TranscodeRequest{}, beErr
			}
			var specPtr *TranscodeSpec
			if spec, ok := s.LookupTranscodeSpec(profile); ok {
				specCopy := spec
				specPtr = &specCopy
			}
			req := TranscodeRequest{
				SeekByTime:      isSeekAlias,
				Mode:            TranscodeModeAudioCMAF,
				Asset:           asset,
				Backend:         backend,
				Claims:          claims,
				ProfileHash:     profile,
				Track:           trackKey,
				AudioTrackIdx:   audioIdx,
				SegmentIndex:    reqSegIndex,
				GridMS:          s.gridMS,
				StartMS:         startMS,
				DurationMS:      durMS,
				Spec:            specPtr,
				SegmentSchedule: schedule,
			}
			if !isLocalPOSIXBackend(backend) {
				s.attachRemoteRangeInput(&req, asset, backend)
			}
			return req, nil
		},
	})
}

// ServeTranscodeSegment implements Tier 3 Windowed Deterministic Transcode
// video-only init.mp4 (segIndex == -1), {N}.m4s (segIndex >= 0), and
// at.m4s?from_ms=... delivery over standard progressive Chunked CMAF.
func (s *Service) ServeTranscodeSegment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	profile string,
	segIndex int,
) error {
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		return err
	}
	if decoded, ok := playback.DecodeProfileToken(strings.TrimSpace(profile)); ok && decoded.IsAudioOnly() {
		return ErrInvalidRequest
	}
	if segIndex < -1 && segIndex != seekByTimeSegmentIndex {
		return ErrInvalidSegment
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}
	var (
		schedule    []cmaf.SegmentSpec
		startMS     int64
		durMS       int64
		segCount    int
		relEndMS    int64
		cacheIdx    = segIndex
		trackKey    = "video"
		reqSegIndex = segIndex
		isSeekAlias = segIndex == seekByTimeSegmentIndex
	)
	idxCached, idxErr := s.resolveTranscodeSchedule(ctx, asset, claims)
	if idxErr != nil {
		return idxErr
	}
	if idxCached != nil {
		schedule = idxCached.segments
		win := resolveMediaWindow(ctx, &claims, max(idxCached.index.DurationMS, asset.DurationMS))
		sliced, firstIdx := sliceWindowSegments(schedule, win)
		segCount = len(sliced)
		if isSeekAlias {
			if segCount == 0 {
				return ErrInvalidSegment
			}
			fromMS, parseErr := parseSeekFromMS(r)
			if parseErr != nil {
				return parseErr
			}
			segIndex = findSegmentIndexForMS(sliced, win.startMS+fromMS)
		}
		if segIndex >= 0 {
			if segIndex >= len(sliced) {
				return ErrInvalidSegment
			}
			physicalIdx := firstIdx + segIndex
			cacheIdx = physicalIdx
			reqSegIndex = physicalIdx
			startMS = schedule[physicalIdx].StartMS
			durMS = schedule[physicalIdx].DurationMS()
			relEndMS = max(min(sliced[segIndex].EndMS, win.endMS)-win.startMS, int64(0))
		} else if win.active && firstIdx > 0 && firstIdx < len(schedule) {
			startMS = schedule[firstIdx].StartMS
		}
	} else {
		win := resolveMediaWindow(ctx, &claims, asset.DurationMS)
		segCount = s.totalGridSegments(win.durationMS)
		if isSeekAlias {
			fromMS, parseErr := parseSeekFromMS(r)
			if parseErr != nil {
				return parseErr
			}
			segIndex = s.resolveGridSeekSegmentIndex(win.durationMS, fromMS)
			cacheIdx = segIndex
			reqSegIndex = segIndex
		}
		var relStartMS int64
		relStartMS, durMS, err = s.gridSlotBounds(win.durationMS, segIndex)
		if err != nil {
			return err
		}
		startMS = win.startMS + relStartMS
		if segIndex == -1 {
			startMS = win.startMS
		} else {
			relEndMS = relStartMS + durMS
		}
		trackKey = windowScopedTrack("video", win)
	}

	key := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: s.gridMS, Natural: len(schedule) > 0},
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   profile,
		Track:         trackKey,
		Index:         cacheIdx,
	}
	ct := contentTypeISOSegment
	if segIndex == -1 {
		ct = contentTypeMP4Video
	}
	cc := cacheControlImmutable
	if isSeekAlias {
		cc = cacheControlNoStore
	}

	return s.serveTranscodedCMAFSegment(ctx, w, r, transcodedCMAFSegmentParams{
		sessionID: claims.PlaybackSession(), intentRevision: claims.IntentRevision, mode: TranscodeModeWindowCMAF, schedule: schedule,
		key:          key,
		contentType:  ct,
		cacheControl: cc,
		segIndex:     segIndex,
		segCount:     segCount,
		segEndMS:     relEndMS,
		buildReq: func(computeCtx context.Context) (TranscodeRequest, error) {
			backend, beErr := s.resolveBackend(computeCtx, asset)
			if beErr != nil {
				return TranscodeRequest{}, beErr
			}
			req := s.buildTranscodeVideoRequest(computeCtx, asset, backend, claims, profile, trackKey, reqSegIndex, startMS, durMS, schedule)
			req.SeekByTime = isSeekAlias
			return req, nil
		},
	})
}

func (s *Service) buildTranscodeVideoRequest(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	claims ticket.Claims,
	profile, trackKey string,
	segIndex int,
	startMS, durMS int64,
	schedule []cmaf.SegmentSpec,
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
		Mode:            TranscodeModeWindowCMAF,
		Asset:           asset,
		Backend:         backend,
		Claims:          claims,
		ProfileHash:     profile,
		Track:           trackKey,
		AudioTrackIdx:   -1,
		SegmentIndex:    segIndex,
		GridMS:          s.gridMS,
		StartMS:         startMS,
		DurationMS:      durMS,
		Spec:            specPtr,
		SegmentSchedule: schedule,
	}
	if backend != nil && !isLocalPOSIXBackend(backend) {
		s.attachRemoteRangeInput(&req, asset, backend)
	}
	return req
}

func isLocalPOSIXBackend(backend storage.Backend) bool {
	posix, ok := backend.(*storage.POSIXBackend)
	return ok && posix != nil
}
