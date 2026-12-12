package mediaplane

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// nativeStreamHeartbeatInterval controls how frequently TypeHeartbeat keepalive
// frames are emitted while waiting for cold init.mp4 generation after HTTP 200
// response headers have already been flushed.
var nativeStreamHeartbeatInterval = time.Second

// NativeStreamOptions configures a GET /media/v1/assets/{assetId}/stream request.
type NativeStreamOptions struct {
	Tier        string // "remux" | "hybrid" | "transcode"
	Track       string // "video" | "audio" | "audio0" .. "audioN"
	Profile     string // transcode/hybrid profile token
	FromMS      int64  // requested start position in milliseconds
	StartSeg    int    // optional explicit starting segment index (authoritative when HasStartSeg is true)
	HasStartSeg bool   // when true, StartSeg overrides FromMS segment resolution
	Epoch       uint32 // monotonic client seek generation stamped into every frame
	MaxSegs     int    // 0 = unbounded to EOF; >0 = stream at most MaxSegs segments starting at startSeg
	SkipInit    bool   // when true, omit TypeInit frame (client SourceBuffer already initialized)
}

func (s *Service) handleNativeStream(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	tier := strings.ToLower(strings.TrimSpace(q.Get("tier")))
	profile := strings.TrimSpace(q.Get("profile"))
	if tier == "" {
		if profile != "" {
			tier = "transcode"
		} else {
			tier = "remux"
		}
	}
	track := strings.TrimSpace(q.Get("track"))
	if track == "" {
		track = "video"
	}
	var fromMS int64
	if raw := strings.TrimSpace(q.Get("from_ms")); raw != "" {
		v, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || v < 0 {
			writeError(w, ErrInvalidRequest)
			return
		}
		fromMS = v
	}
	var startSeg int
	var hasStartSeg bool
	if raw := strings.TrimSpace(q.Get("seg_idx")); raw != "" {
		v, perr := strconv.Atoi(raw)
		if perr != nil || v < 0 {
			writeError(w, ErrInvalidRequest)
			return
		}
		startSeg = v
		hasStartSeg = true
	}
	var epoch uint32
	if raw := strings.TrimSpace(q.Get("epoch")); raw != "" {
		v, perr := strconv.ParseUint(raw, 10, 32)
		if perr != nil {
			writeError(w, ErrInvalidRequest)
			return
		}
		epoch = uint32(v)
	}
	var maxSegs int
	if raw := strings.TrimSpace(q.Get("max_segs")); raw != "" {
		v, perr := strconv.Atoi(raw)
		if perr != nil || v < 0 {
			writeError(w, ErrInvalidRequest)
			return
		}
		maxSegs = v
	}
	var skipInit bool
	if raw := strings.ToLower(strings.TrimSpace(q.Get("skip_init"))); raw != "" {
		switch raw {
		case "1", "true":
			skipInit = true
		case "0", "false":
			skipInit = false
		default:
			writeError(w, ErrInvalidRequest)
			return
		}
	}

	opts := NativeStreamOptions{
		Tier:        tier,
		Track:       track,
		Profile:     profile,
		FromMS:      fromMS,
		StartSeg:    startSeg,
		HasStartSeg: hasStartSeg,
		Epoch:       epoch,
		MaxSegs:     maxSegs,
		SkipInit:    skipInit,
	}
	if err := s.ServeNativeStream(withRequestClaims(r.Context(), claims), w, r, claims, assetID, opts); err != nil {
		writeError(w, err)
	}
}

// ServeNativeStream streams an asset track over HTTP as back-to-back 32-byte
// mediaframe.v1 frames (INIT -> PART* -> SEG_DONE -> EOS) for direct feeding
// into web/player's native MSE / ManagedMediaSource SourceBuffers without .m3u8
// polling or fMP4 box re-parsing.
func (s *Service) ServeNativeStream(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	opts NativeStreamOptions,
) error {
	if opts.MaxSegs < 0 || (opts.HasStartSeg && opts.StartSeg < 0) {
		return ErrInvalidRequest
	}
	switch opts.Tier {
	case "remux":
		return s.serveNativeRemuxStream(ctx, w, claims, assetID, opts)
	case "hybrid":
		if strings.EqualFold(opts.Track, "video") {
			return s.serveNativeRemuxStream(ctx, w, claims, assetID, opts)
		}
		return s.serveNativeHybridAudioStream(ctx, w, claims, assetID, opts)
	case "transcode":
		return s.serveNativeTranscodeStream(ctx, w, claims, assetID, opts)
	default:
		return ErrInvalidRequest
	}
}

func startNativeStreamHeaders(w http.ResponseWriter) (*mediaframe.Writer, http.Flusher) {
	w.Header().Set("Content-Type", mediaframe.ContentType)
	w.Header().Set("Cache-Control", cacheControlNoStore)
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	return mediaframe.NewWriter(w), flusher
}

func writeNativeStreamImmediateEOS(w http.ResponseWriter, epoch uint32, trackFlag uint8) {
	fw, flusher := startNativeStreamHeaders(w)
	_ = fw.WriteFrame(mediaframe.Header{
		Type:        mediaframe.TypeEOS,
		Flags:       trackFlag | mediaframe.FlagFinalPart,
		StreamEpoch: epoch,
		SegIndex:    mediaframe.NoSegment,
		PartIndex:   mediaframe.NoPart,
	}, nil)
	if flusher != nil {
		flusher.Flush()
	}
}

// fetchInitWithHeartbeats runs a cold init.mp4 fetch while periodically emitting
// mediaframe.TypeHeartbeat frames so reverse proxies and browsers receive HTTP
// 200 headers immediately and never time out during slow cold GPU startup.
func fetchInitWithHeartbeats(
	ctx context.Context,
	fw *mediaframe.Writer,
	flusher http.Flusher,
	epoch uint32,
	trackFlag uint8,
	fetchFn func(context.Context) ([]byte, error),
) ([]byte, error) {
	type initRes struct {
		data []byte
		err  error
	}
	resCh := make(chan initRes, 1)
	go func() {
		d, e := fetchFn(ctx)
		resCh <- initRes{data: d, err: e}
	}()

	interval := nativeStreamHeartbeatInterval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case res := <-resCh:
			return res.data, res.err
		case <-ticker.C:
			if werr := fw.WriteFrame(mediaframe.Header{
				Type:        mediaframe.TypeHeartbeat,
				Flags:       trackFlag,
				StreamEpoch: epoch,
				SegIndex:    mediaframe.NoSegment,
				PartIndex:   mediaframe.NoPart,
			}, nil); werr != nil {
				return nil, werr
			}
			if flusher != nil {
				flusher.Flush()
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func adjustWindowStartUS(rawStartUS, winStartMS int64) int64 {
	if winStartMS <= 0 {
		return rawStartUS
	}
	return max(int64(0), rawStartUS-winStartMS*1000)
}

// writeNativeSegmentBytes writes a complete segment to fw. When segBytes is a
// mediaframe.SegmentBundle, every PartMeta is streamed verbatim with its real
// PartIndex, Flags (ORed with extraFlags and trackFlag), StartUS, DurationUS,
// and zero-copy byte slice. Otherwise it emits a single fallback TypePart frame.
func writeNativeSegmentBytes(
	fw *mediaframe.Writer,
	flusher http.Flusher,
	epoch uint32,
	trackFlag uint8,
	extraFlags uint8,
	segIdx int,
	winStartMS int64,
	fallbackRelStartMS int64,
	fallbackDurMS int64,
	segBytes []byte,
) error {
	if bParts, payload, ok := mediaframe.DecodeBundle(segBytes); ok {
		for _, pm := range bParts {
			slice, sok := pm.Slice(payload)
			if !sok || len(slice) == 0 {
				continue
			}
			if err := fw.WriteFrame(mediaframe.Header{
				Type:        mediaframe.TypePart,
				Flags:       pm.Flags | trackFlag | extraFlags,
				StreamEpoch: epoch,
				SegIndex:    uint32(segIdx),
				PartIndex:   pm.PartIndex,
				StartUS:     adjustWindowStartUS(pm.StartUS, winStartMS),
				DurationUS:  pm.DurationUS,
			}, slice); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		return nil
	}

	raw := mediaframe.RawPayload(segBytes)
	if err := fw.WriteFrame(mediaframe.Header{
		Type:        mediaframe.TypePart,
		Flags:       trackFlag | mediaframe.FlagIDR | mediaframe.FlagFinalPart | extraFlags,
		StreamEpoch: epoch,
		SegIndex:    uint32(segIdx),
		PartIndex:   0,
		StartUS:     max(int64(0), fallbackRelStartMS) * 1000,
		DurationUS:  uint32(min(uint64(max(int64(0), fallbackDurMS)*1000), uint64(0xFFFFFFFF))),
	}, raw); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

func (s *Service) serveNativeRemuxStream(
	ctx context.Context,
	w http.ResponseWriter,
	claims ticket.Claims,
	assetID int64,
	opts NativeStreamOptions,
) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	isVideo, audioPos, canonicalTrack, err := resolveRemuxTrack(cached.index, opts.Track)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, &claims, max(cached.index.DurationMS, asset.DurationMS))
	segments, firstIdx := sliceWindowSegments(cached.segments, win)
	if len(segments) == 0 {
		return ErrInvalidSegment
	}

	trackFlag := mediaframe.FlagAudio
	if isVideo {
		trackFlag = mediaframe.FlagVideo
	}

	var startLocal int
	if opts.HasStartSeg {
		startLocal = opts.StartSeg
		if startLocal >= len(segments) {
			writeNativeStreamImmediateEOS(w, opts.Epoch, trackFlag)
			return nil
		}
	} else {
		startLocal = findRemuxStartSegment(segments, win.startMS+opts.FromMS)
	}
	endLocal := len(segments)
	if opts.MaxSegs > 0 && opts.MaxSegs < endLocal-startLocal {
		endLocal = startLocal + opts.MaxSegs
	}

	var initData []byte
	if !opts.SkipInit {
		initData, err = s.loadRemuxInitBytes(ctx, asset, cached, isVideo, audioPos, canonicalTrack)
		if err != nil {
			return err
		}
	}

	fw, flusher := startNativeStreamHeaders(w)
	if !opts.SkipInit {
		if err := fw.WriteFrame(mediaframe.Header{
			Type:        mediaframe.TypeInit,
			Flags:       trackFlag,
			StreamEpoch: opts.Epoch,
			SegIndex:    mediaframe.NoSegment,
			PartIndex:   mediaframe.NoPart,
		}, initData); err != nil {
			return nil
		}
		if flusher != nil {
			flusher.Flush()
		}
	}

	for localIdx := startLocal; localIdx < endLocal; localIdx++ {
		if ctx.Err() != nil {
			return nil
		}
		physicalIdx := firstIdx + localIdx
		segSpec := cached.segments[physicalIdx]
		key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   "cmaf-remux",
			Track:         canonicalTrack,
			Index:         physicalIdx,
		}
		segBytes, gerr := s.segments.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
			seq := uint32(physicalIdx + 1)
			if cached.index.Container == "mkv" && s.clusterCache != nil {
				ra := s.clusterCache.newReaderAt(computeCtx, backend, asset)
				if isVideo {
					return cached.index.BuildVideoMediaSegment(ra, seq, segSpec)
				}
				return cached.index.BuildAudioMediaSegment(ra, audioPos, seq, segSpec)
			}
			ra, _, openErr := backend.OpenReaderAt(computeCtx, asset.RelPath)
			if openErr != nil {
				return nil, mapStorageError(openErr)
			}
			defer func() { _ = ra.Close() }()
			if isVideo {
				return cached.index.BuildVideoMediaSegment(ra, seq, segSpec)
			}
			return cached.index.BuildAudioMediaSegment(ra, audioPos, seq, segSpec)
		})
		if gerr != nil {
			_ = fw.WriteError(opts.Epoch, mediaframe.ErrorPayload{
				Code:      "remux_segment_failed",
				Message:   gerr.Error(),
				Retryable: true,
			})
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}

		startUS := max(int64(0), segSpec.StartMS-win.startMS) * 1000
		durMS := max(int64(0), segSpec.EndMS-segSpec.StartMS)
		durUS := uint32(min(uint64(durMS*1000), uint64(0xFFFFFFFF)))

		if err := fw.WriteFrame(mediaframe.Header{
			Type:        mediaframe.TypePart,
			Flags:       trackFlag | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
			StreamEpoch: opts.Epoch,
			SegIndex:    uint32(localIdx),
			PartIndex:   0,
			StartUS:     startUS,
			DurationUS:  durUS,
		}, segBytes); err != nil {
			return nil
		}
		if flusher != nil {
			flusher.Flush()
		}
	}

	eosFlags := trackFlag
	if endLocal >= len(segments) {
		eosFlags |= mediaframe.FlagFinalPart
	}
	_ = fw.WriteFrame(mediaframe.Header{
		Type:        mediaframe.TypeEOS,
		Flags:       eosFlags,
		StreamEpoch: opts.Epoch,
		SegIndex:    mediaframe.NoSegment,
		PartIndex:   mediaframe.NoPart,
	}, nil)
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

func (s *Service) loadRemuxInitBytes(
	ctx context.Context,
	asset AssetMeta,
	cached *cachedMediaIndex,
	isVideo bool,
	audioPos int,
	canonicalTrack string,
) ([]byte, error) {
	if cached.prebuiltInits != nil {
		if isVideo && len(cached.prebuiltInits.Video) > 0 {
			return cached.prebuiltInits.Video, nil
		}
		if !isVideo && audioPos >= 0 && audioPos < len(cached.prebuiltInits.Audios) && len(cached.prebuiltInits.Audios[audioPos]) > 0 {
			return cached.prebuiltInits.Audios[audioPos], nil
		}
	}
	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   "cmaf-remux",
		Track:         canonicalTrack,
		Index:         -1,
	}
	return s.segments.GetOrCompute(ctx, key, func(_ context.Context) ([]byte, error) {
		if isVideo {
			return cached.index.BuildVideoInitSegment()
		}
		return cached.index.BuildAudioInitSegment(audioPos)
	})
}

func findRemuxStartSegment(segments []cmaf.SegmentSpec, targetMS int64) int {
	if targetMS <= 0 || len(segments) == 0 {
		return 0
	}
	for i, seg := range segments {
		if seg.EndMS > targetMS {
			return i
		}
	}
	return len(segments) - 1
}

func (s *Service) serveNativeHybridAudioStream(
	ctx context.Context,
	w http.ResponseWriter,
	claims ticket.Claims,
	assetID int64,
	opts NativeStreamOptions,
) error {
	if err := s.authorizeTranscodeProfile(claims, opts.Profile); err != nil {
		return err
	}
	if s.transcoder == nil {
		return ErrNoTranscoder
	}
	audioIdx, canonicalTrack, err := parseHybridAudioTrack(opts.Track)
	if err != nil {
		return err
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, &claims, max(cached.index.DurationMS, asset.DurationMS))
	segments, firstIdx := sliceWindowSegments(cached.segments, win)
	if len(segments) == 0 {
		return ErrInvalidSegment
	}
	var startLocal int
	if opts.HasStartSeg {
		startLocal = opts.StartSeg
		if startLocal >= len(segments) {
			writeNativeStreamImmediateEOS(w, opts.Epoch, mediaframe.FlagAudio)
			return nil
		}
	} else {
		startLocal = findRemuxStartSegment(segments, win.startMS+opts.FromMS)
	}
	endLocal := len(segments)
	if opts.MaxSegs > 0 && opts.MaxSegs < endLocal-startLocal {
		endLocal = startLocal + opts.MaxSegs
	}

	var specPtr *TranscodeSpec
	if spec, ok := s.LookupTranscodeSpec(opts.Profile); ok {
		specCopy := spec
		specPtr = &specCopy
	}

	fetchSeg := func(localIdx int) ([]byte, error) {
		physIdx := localIdx
		startMS := int64(0)
		durMS := int64(0)
		if localIdx >= 0 {
			physIdx = firstIdx + localIdx
			startMS = cached.segments[physIdx].StartMS
			durMS = cached.segments[physIdx].DurationMS()
		} else if win.active && firstIdx > 0 && firstIdx < len(cached.segments) {
			startMS = cached.segments[firstIdx].StartMS
		}
		key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   opts.Profile,
			Track:         canonicalTrack,
			Index:         physIdx,
		}
		return s.getOrEnsureTranscodedSegment(ctx, key, func(computeCtx context.Context) ([]byte, error) {
			req := TranscodeRequest{
				Mode:            TranscodeModeAudioCMAF,
				Asset:           asset,
				Backend:         backend,
				Claims:          claims,
				ProfileHash:     opts.Profile,
				Track:           canonicalTrack,
				AudioTrackIdx:   audioIdx,
				SegmentIndex:    physIdx,
				GridMS:          s.gridMS,
				StartMS:         startMS,
				DurationMS:      durMS,
				Spec:            specPtr,
				SegmentSchedule: cached.segments,
			}
			if isCMAFIndexableContainer(asset.Container, asset.RelPath) {
				s.attachDemuxWindowReader(&req, cached, asset, backend, false, audioIdx, false)
			}
			return s.transcoder.EnsureSegment(computeCtx, req)
		})
	}

	fw, flusher := startNativeStreamHeaders(w)
	if !opts.SkipInit {
		initBytes, err := fetchInitWithHeartbeats(ctx, fw, flusher, opts.Epoch, mediaframe.FlagAudio, func(fetchCtx context.Context) ([]byte, error) {
			return fetchSeg(-1)
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			_ = fw.WriteError(opts.Epoch, mediaframe.ErrorPayload{
				Code:      nativeStreamErrorCode(err, "hybrid_audio_init_failed"),
				Message:   err.Error(),
				Retryable: true,
			})
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}
		if err := fw.WriteFrame(mediaframe.Header{
			Type:        mediaframe.TypeInit,
			Flags:       mediaframe.FlagAudio,
			StreamEpoch: opts.Epoch,
			SegIndex:    mediaframe.NoSegment,
			PartIndex:   mediaframe.NoPart,
		}, initBytes); err != nil {
			return nil
		}
		if flusher != nil {
			flusher.Flush()
		}
	}

	for localIdx := startLocal; localIdx < endLocal; localIdx++ {
		if ctx.Err() != nil {
			return nil
		}
		data, serr := fetchSeg(localIdx)
		if serr != nil {
			if ctx.Err() != nil {
				return nil
			}
			_ = fw.WriteError(opts.Epoch, mediaframe.ErrorPayload{
				Code:      nativeStreamErrorCode(serr, "hybrid_audio_failed"),
				Message:   serr.Error(),
				Retryable: true,
			})
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}
		segSpec := segments[localIdx]
		relStartMS := max(int64(0), segSpec.StartMS-win.startMS)
		durMS := max(int64(0), segSpec.EndMS-segSpec.StartMS)
		if err := writeNativeSegmentBytes(fw, flusher, opts.Epoch, mediaframe.FlagAudio, 0, localIdx, win.startMS, relStartMS, durMS, data); err != nil {
			return nil
		}
	}

	eosFlags := mediaframe.FlagAudio
	if endLocal >= len(segments) {
		eosFlags |= mediaframe.FlagFinalPart
	}
	_ = fw.WriteFrame(mediaframe.Header{
		Type:        mediaframe.TypeEOS,
		Flags:       eosFlags,
		StreamEpoch: opts.Epoch,
		SegIndex:    mediaframe.NoSegment,
		PartIndex:   mediaframe.NoPart,
	}, nil)
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

func (s *Service) serveNativeTranscodeStream(
	ctx context.Context,
	w http.ResponseWriter,
	claims ticket.Claims,
	assetID int64,
	opts NativeStreamOptions,
) error {
	if err := s.authorizeTranscodeProfile(claims, opts.Profile); err != nil {
		return err
	}
	if s.transcoder == nil {
		return ErrNoTranscoder
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, &claims, asset.DurationMS)
	totalSegs := s.totalGridSegments(win.durationMS)
	if totalSegs <= 0 {
		return ErrInvalidSegment
	}

	spec, decoded := playback.DecodeProfileToken(strings.TrimSpace(opts.Profile))
	isAudio := (decoded && spec.IsAudioOnly()) || strings.HasPrefix(strings.ToLower(opts.Track), "audio")
	baseTrack := "video"
	trackFlag := mediaframe.FlagVideo
	if isAudio {
		baseTrack = strings.ToLower(strings.TrimSpace(opts.Track))
		if baseTrack == "" || baseTrack == "video" {
			baseTrack = "audio"
		}
		trackFlag = mediaframe.FlagAudio
	}
	trackKey := windowScopedTrack(baseTrack, win)

	var startSeg int
	if opts.HasStartSeg {
		startSeg = opts.StartSeg
		if startSeg >= totalSegs {
			writeNativeStreamImmediateEOS(w, opts.Epoch, trackFlag)
			return nil
		}
	} else {
		startSeg = int(opts.FromMS / s.gridMS)
		if startSeg < 0 {
			startSeg = 0
		}
		if startSeg >= totalSegs {
			startSeg = totalSegs - 1
		}
	}
	endSeg := totalSegs
	if opts.MaxSegs > 0 && opts.MaxSegs < endSeg-startSeg {
		endSeg = startSeg + opts.MaxSegs
	}

	var specPtr *TranscodeSpec
	if ts, ok := s.LookupTranscodeSpec(opts.Profile); ok {
		tsCopy := ts
		specPtr = &tsCopy
	}

	var audioIndex *cachedMediaIndex
	if isAudio && backend != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		if c, idxErr := s.getOrLoadIndex(ctx, asset, backend); idxErr == nil && len(c.segments) > 0 {
			audioIndex = c
		}
	}

	buildReq := func(segIdx int, startMS, durMS int64) TranscodeRequest {
		if isAudio {
			audioIdx := -1
			if parsedIdx, _, perr := parseHybridAudioTrack(opts.Track); perr == nil && parsedIdx >= 0 {
				audioIdx = parsedIdx
			} else if decoded && spec.SelectedAudioIdx >= 0 {
				audioIdx = spec.SelectedAudioIdx
			} else if defIdx := defaultAudioTrackIndex(asset); defIdx >= 0 {
				audioIdx = defIdx
			} else if audioIndex != nil && len(audioIndex.index.AudioTracks) > 0 {
				audioIdx = audioIndex.index.AudioTracks[0].ContainerTrackIndex
			} else {
				audioIdx = 0
			}
			req := TranscodeRequest{
				Mode:          TranscodeModeAudioCMAF,
				Asset:         asset,
				Backend:       backend,
				Claims:        claims,
				ProfileHash:   opts.Profile,
				Track:         trackKey,
				AudioTrackIdx: audioIdx,
				SegmentIndex:  segIdx,
				GridMS:        s.gridMS,
				StartMS:       startMS,
				DurationMS:    durMS,
				Spec:          specPtr,
			}
			if audioIndex != nil {
				s.attachDemuxWindowReader(&req, audioIndex, asset, backend, false, audioIdx, false)
			}
			return req
		}
		return s.buildTranscodeVideoRequest(ctx, asset, backend, claims, opts.Profile, trackKey, segIdx, startMS, durMS)
	}

	var firstDurMS int64
	if !opts.SkipInit {
		var serr error
		_, firstDurMS, serr = s.gridSlotBounds(win.durationMS, -1)
		if serr != nil {
			return serr
		}
	}

	mfProg, hasMF := s.transcoder.(MediaFrameTranscodeProvider)
	prog, hasProg := s.transcoder.(ProgressiveTranscodeProvider)
	cacher, hasCacher := s.transcoder.(segmentCachingTranscoder)
	shouldPutCache := s.segments != nil && (!hasCacher || !cacher.CachesSegments())

	var initKey segcache.SegmentKey
	var initBytes []byte
	if !opts.SkipInit {
		// Fast RAM lookup for init.mp4 before flushing HTTP 200 headers.
		initKey = segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   opts.Profile,
			Track:         trackKey,
			Index:         -1,
		}
		if s.segments != nil {
			if data, herr := s.segments.Get(ctx, initKey); herr == nil {
				initBytes = data
			}
		}
	}

	// Flush HTTP 200 headers immediately after all auth/asset/grid checks pass,
	// emitting periodic TypeHeartbeat frames if cold init.mp4 generation takes >1s.
	fw, flusher := startNativeStreamHeaders(w)
	if !opts.SkipInit {
		if len(initBytes) == 0 {
			data, terr := fetchInitWithHeartbeats(ctx, fw, flusher, opts.Epoch, trackFlag, func(fetchCtx context.Context) ([]byte, error) {
				return s.transcoder.EnsureSegment(fetchCtx, buildReq(-1, win.startMS, firstDurMS))
			})
			if terr != nil {
				if ctx.Err() != nil {
					return nil
				}
				_ = fw.WriteError(opts.Epoch, mediaframe.ErrorPayload{
					Code:      nativeStreamErrorCode(terr, "init_failed"),
					Message:   terr.Error(),
					Retryable: true,
				})
				if flusher != nil {
					flusher.Flush()
				}
				return nil
			}
			initBytes = data
			if shouldPutCache {
				_ = s.segments.Put(ctx, initKey, data)
			}
		}

		if err := fw.WriteFrame(mediaframe.Header{
			Type:        mediaframe.TypeInit,
			Flags:       trackFlag,
			StreamEpoch: opts.Epoch,
			SegIndex:    mediaframe.NoSegment,
			PartIndex:   mediaframe.NoPart,
		}, initBytes); err != nil {
			return nil
		}
		if flusher != nil {
			flusher.Flush()
		}
	}

	for segIdx := startSeg; segIdx < endSeg; segIdx++ {
		if ctx.Err() != nil {
			return nil
		}
		relStartMS, durMS, berr := s.gridSlotBounds(win.durationMS, segIdx)
		if berr != nil {
			break
		}
		segKey := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   opts.Profile,
			Track:         trackKey,
			Index:         segIdx,
		}

		// Warm cache hit: stream verbatim PartMeta entries from SegmentBundle (or raw fallback) with FlagCached.
		if s.segments != nil {
			if cachedSeg, herr := s.segments.Get(ctx, segKey); herr == nil {
				if err := writeNativeSegmentBytes(fw, flusher, opts.Epoch, trackFlag, mediaframe.FlagCached, segIdx, win.startMS, relStartMS, durMS, cachedSeg); err != nil {
					return nil
				}
				continue
			}
		}

		req := buildReq(segIdx, win.startMS+relStartMS, durMS)

		// Cold miss verbatim mediaframe.v1 streaming path (preferred for both video & audio).
		if hasMF {
			var (
				partIdx      uint16
				cacheBuf     []byte
				bundleBuild  mediaframe.BundleBuilder
				allPartsMeta = true
				accDurUS     uint64
				hadAnyPart   bool
			)
			_, serr := mfProg.StreamSegmentFrames(ctx, req, func(hdr mediaframe.Header, chunk []byte) error {
				if len(chunk) == 0 {
					return nil
				}
				hadAnyPart = true
				var outHdr mediaframe.Header
				if hdr.Type == mediaframe.TypePart {
					outHdr = mediaframe.Header{
						Type:        mediaframe.TypePart,
						Flags:       hdr.Flags | trackFlag,
						StreamEpoch: opts.Epoch,
						SegIndex:    uint32(segIdx),
						PartIndex:   hdr.PartIndex,
						StartUS:     adjustWindowStartUS(hdr.StartUS, win.startMS),
						DurationUS:  hdr.DurationUS,
					}
					if shouldPutCache {
						cp := make([]byte, len(chunk))
						copy(cp, chunk)
						bundleBuild.AddPart(hdr, cp)
					}
					accDurUS += uint64(hdr.DurationUS)
				} else {
					allPartsMeta = false
					partFlags := trackFlag
					if partIdx == 0 {
						partFlags |= mediaframe.FlagIDR
					}
					partDurUS := uint32(min(uint64(durMS*1000), uint64(500_000)))
					if partIdx == 0 && durMS > 250 {
						partDurUS = 250_000
					}
					outHdr = mediaframe.Header{
						Type:        mediaframe.TypePart,
						Flags:       partFlags,
						StreamEpoch: opts.Epoch,
						SegIndex:    uint32(segIdx),
						PartIndex:   partIdx,
						StartUS:     relStartMS*1000 + int64(accDurUS),
						DurationUS:  partDurUS,
					}
					accDurUS += uint64(partDurUS)
				}
				if shouldPutCache {
					cacheBuf = append(cacheBuf, chunk...)
				}
				if err := fw.WriteFrame(outHdr, chunk); err != nil {
					return err
				}
				if flusher != nil {
					flusher.Flush()
				}
				partIdx++
				return nil
			})
			if serr != nil {
				if ctx.Err() != nil {
					return nil
				}
				_ = fw.WriteError(opts.Epoch, mediaframe.ErrorPayload{
					Code:      nativeStreamErrorCode(serr, "transcode_failed"),
					Message:   serr.Error(),
					Retryable: true,
				})
				if flusher != nil {
					flusher.Flush()
				}
				return nil
			}
			if shouldPutCache && len(cacheBuf) > 0 {
				if allPartsMeta && bundleBuild.Len() > 0 {
					_ = s.segments.Put(ctx, segKey, bundleBuild.Build())
				} else {
					_ = s.segments.Put(ctx, segKey, cacheBuf)
				}
			}
			if hadAnyPart {
				segDurUS := uint32(min(uint64(durMS*1000), uint64(0xFFFFFFFF)))
				if allPartsMeta && accDurUS > 0 {
					segDurUS = uint32(min(accDurUS, uint64(0xFFFFFFFF)))
				}
				if err := fw.WriteFrame(mediaframe.Header{
					Type:        mediaframe.TypeSegDone,
					Flags:       trackFlag,
					StreamEpoch: opts.Epoch,
					SegIndex:    uint32(segIdx),
					PartIndex:   mediaframe.NoPart,
					StartUS:     relStartMS * 1000,
					DurationUS:  segDurUS,
				}, nil); err != nil {
					return nil
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			continue
		}

		// Legacy progressive fallback (for ProgressiveTranscodeProvider without MediaFrameTranscodeProvider).
		if hasProg && !isAudio {
			var (
				partIdx  uint16
				cacheBuf []byte
				accDurUS uint64
			)
			_, serr := prog.StreamSegment(ctx, req, func(chunk []byte) error {
				if len(chunk) == 0 {
					return nil
				}
				if shouldPutCache {
					cacheBuf = append(cacheBuf, chunk...)
				}
				partFlags := trackFlag
				if partIdx == 0 {
					partFlags |= mediaframe.FlagIDR
				}
				partDurUS := uint32(min(uint64(durMS*1000), uint64(500_000)))
				if partIdx == 0 && durMS > 250 {
					partDurUS = 250_000
				}
				if err := fw.WriteFrame(mediaframe.Header{
					Type:        mediaframe.TypePart,
					Flags:       partFlags,
					StreamEpoch: opts.Epoch,
					SegIndex:    uint32(segIdx),
					PartIndex:   partIdx,
					StartUS:     relStartMS*1000 + int64(accDurUS),
					DurationUS:  partDurUS,
				}, chunk); err != nil {
					return err
				}
				if flusher != nil {
					flusher.Flush()
				}
				accDurUS += uint64(partDurUS)
				partIdx++
				return nil
			})
			if serr != nil {
				if ctx.Err() != nil {
					return nil
				}
				_ = fw.WriteError(opts.Epoch, mediaframe.ErrorPayload{
					Code:      nativeStreamErrorCode(serr, "transcode_failed"),
					Message:   serr.Error(),
					Retryable: true,
				})
				if flusher != nil {
					flusher.Flush()
				}
				return nil
			}
			if shouldPutCache && len(cacheBuf) > 0 {
				_ = s.segments.Put(ctx, segKey, cacheBuf)
			}
			if err := fw.WriteFrame(mediaframe.Header{
				Type:        mediaframe.TypeSegDone,
				Flags:       trackFlag,
				StreamEpoch: opts.Epoch,
				SegIndex:    uint32(segIdx),
				PartIndex:   mediaframe.NoPart,
				StartUS:     relStartMS * 1000,
				DurationUS:  uint32(min(uint64(durMS*1000), uint64(0xFFFFFFFF))),
			}, nil); err != nil {
				return nil
			}
			if flusher != nil {
				flusher.Flush()
			}
			continue
		}

		// Non-progressive fallback (e.g. audio transcode or test double).
		data, terr := s.transcoder.EnsureSegment(ctx, req)
		if terr != nil {
			if ctx.Err() != nil {
				return nil
			}
			_ = fw.WriteError(opts.Epoch, mediaframe.ErrorPayload{
				Code:      nativeStreamErrorCode(terr, "transcode_failed"),
				Message:   terr.Error(),
				Retryable: true,
			})
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}
		if shouldPutCache {
			_ = s.segments.Put(ctx, segKey, data)
		}
		if err := writeNativeSegmentBytes(fw, flusher, opts.Epoch, trackFlag, 0, segIdx, win.startMS, relStartMS, durMS, data); err != nil {
			return nil
		}
	}

	eosFlags := trackFlag
	if endSeg >= totalSegs {
		eosFlags |= mediaframe.FlagFinalPart
	}
	_ = fw.WriteFrame(mediaframe.Header{
		Type:        mediaframe.TypeEOS,
		Flags:       eosFlags,
		StreamEpoch: opts.Epoch,
		SegIndex:    mediaframe.NoSegment,
		PartIndex:   mediaframe.NoPart,
	}, nil)
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

func (s *Service) totalGridSegments(durationMS int64) int {
	if durationMS <= 0 || s.gridMS <= 0 {
		return 0
	}
	return int((durationMS + s.gridMS - 1) / s.gridMS)
}

func nativeStreamErrorCode(err error, fallback string) string {
	var preemptErr requestPreemptedError
	if errors.Is(err, ErrRequestPreempted) || (errors.As(err, &preemptErr) && preemptErr.RequestPreempted()) {
		return "request_preempted"
	}
	var peErr poolExhaustedError
	if errors.Is(err, ErrPoolExhausted) || (errors.As(err, &peErr) && peErr.PoolExhausted()) {
		return "pool_exhausted"
	}
	return fallback
}
