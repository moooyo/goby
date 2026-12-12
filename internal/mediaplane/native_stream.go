package mediaplane

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// NativeStreamOptions configures a GET /media/v1/assets/{assetId}/stream request.
type NativeStreamOptions struct {
	Tier    string // "remux" | "hybrid" | "transcode"
	Track   string // "video" | "audio" | "audio0" .. "audioN"
	Profile string // transcode/hybrid profile token
	FromMS  int64  // requested start position in milliseconds
	Epoch   uint32 // monotonic client seek generation stamped into every frame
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
	var epoch uint32
	if raw := strings.TrimSpace(q.Get("epoch")); raw != "" {
		v, perr := strconv.ParseUint(raw, 10, 32)
		if perr != nil {
			writeError(w, ErrInvalidRequest)
			return
		}
		epoch = uint32(v)
	}

	opts := NativeStreamOptions{
		Tier:    tier,
		Track:   track,
		Profile: profile,
		FromMS:  fromMS,
		Epoch:   epoch,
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

	startLocal := findRemuxStartSegment(segments, win.startMS+opts.FromMS)
	initData, err := s.loadRemuxInitBytes(ctx, asset, cached, isVideo, audioPos, canonicalTrack)
	if err != nil {
		return err
	}

	trackFlag := mediaframe.FlagAudio
	if isVideo {
		trackFlag = mediaframe.FlagVideo
	}

	fw, flusher := startNativeStreamHeaders(w)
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

	for localIdx := startLocal; localIdx < len(segments); localIdx++ {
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

	_ = fw.WriteFrame(mediaframe.Header{
		Type:        mediaframe.TypeEOS,
		Flags:       trackFlag | mediaframe.FlagFinalPart,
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
	startLocal := findRemuxStartSegment(segments, win.startMS+opts.FromMS)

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

	initBytes, err := fetchSeg(-1)
	if err != nil {
		return err
	}

	fw, flusher := startNativeStreamHeaders(w)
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

	for localIdx := startLocal; localIdx < len(segments); localIdx++ {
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
		startUS := max(int64(0), segSpec.StartMS-win.startMS) * 1000
		durMS := max(int64(0), segSpec.EndMS-segSpec.StartMS)
		if err := fw.WriteFrame(mediaframe.Header{
			Type:        mediaframe.TypePart,
			Flags:       mediaframe.FlagAudio | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
			StreamEpoch: opts.Epoch,
			SegIndex:    uint32(localIdx),
			PartIndex:   0,
			StartUS:     startUS,
			DurationUS:  uint32(min(uint64(durMS*1000), uint64(0xFFFFFFFF))),
		}, data); err != nil {
			return nil
		}
		if flusher != nil {
			flusher.Flush()
		}
	}

	_ = fw.WriteFrame(mediaframe.Header{
		Type:        mediaframe.TypeEOS,
		Flags:       mediaframe.FlagAudio | mediaframe.FlagFinalPart,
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

	startSeg := int(opts.FromMS / s.gridMS)
	if startSeg < 0 {
		startSeg = 0
	}
	if startSeg >= totalSegs {
		startSeg = totalSegs - 1
	}

	var specPtr *TranscodeSpec
	if ts, ok := s.LookupTranscodeSpec(opts.Profile); ok {
		tsCopy := ts
		specPtr = &tsCopy
	}

	buildReq := func(segIdx int, startMS, durMS int64) TranscodeRequest {
		if isAudio {
			audioIdx := 0
			if decoded && spec.SelectedAudioIdx >= 0 {
				audioIdx = spec.SelectedAudioIdx
			}
			return TranscodeRequest{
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
		}
		return s.buildTranscodeVideoRequest(ctx, asset, backend, claims, opts.Profile, trackKey, segIdx, startMS, durMS)
	}

	// Fetch init segment before sending HTTP 200 so cold init failures map cleanly to HTTP errors.
	initKey := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   opts.Profile,
		Track:         trackKey,
		Index:         -1,
	}
	var initBytes []byte
	if s.segments != nil {
		if data, herr := s.segments.Get(ctx, initKey); herr == nil {
			initBytes = data
		}
	}
	if len(initBytes) == 0 {
		_, firstDurMS, serr := s.gridSlotBounds(win.durationMS, -1)
		if serr != nil {
			return serr
		}
		data, terr := s.transcoder.EnsureSegment(ctx, buildReq(-1, win.startMS, firstDurMS))
		if terr != nil {
			return terr
		}
		initBytes = data
		if s.segments != nil {
			_ = s.segments.Put(ctx, initKey, data)
		}
	}

	fw, flusher := startNativeStreamHeaders(w)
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

	prog, hasProg := s.transcoder.(ProgressiveTranscodeProvider)
	cacher, hasCacher := s.transcoder.(segmentCachingTranscoder)
	shouldPutCache := s.segments != nil && (!hasCacher || !cacher.CachesSegments())

	for segIdx := startSeg; segIdx < totalSegs; segIdx++ {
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

		// Warm cache hit: flush immediately with FlagCached.
		if s.segments != nil {
			if cachedSeg, herr := s.segments.Get(ctx, segKey); herr == nil {
				if err := fw.WriteFrame(mediaframe.Header{
					Type:        mediaframe.TypePart,
					Flags:       trackFlag | mediaframe.FlagIDR | mediaframe.FlagFinalPart | mediaframe.FlagCached,
					StreamEpoch: opts.Epoch,
					SegIndex:    uint32(segIdx),
					PartIndex:   0,
					StartUS:     relStartMS * 1000,
					DurationUS:  uint32(min(uint64(durMS*1000), uint64(0xFFFFFFFF))),
				}, cachedSeg); err != nil {
					return nil
				}
				if flusher != nil {
					flusher.Flush()
				}
				continue
			}
		}

		req := buildReq(segIdx, win.startMS+relStartMS, durMS)

		// Cold miss progressive streaming path (250ms first chunk + 500ms steady parts).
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
		if err := fw.WriteFrame(mediaframe.Header{
			Type:        mediaframe.TypePart,
			Flags:       trackFlag | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
			StreamEpoch: opts.Epoch,
			SegIndex:    uint32(segIdx),
			PartIndex:   0,
			StartUS:     relStartMS * 1000,
			DurationUS:  uint32(min(uint64(durMS*1000), uint64(0xFFFFFFFF))),
		}, data); err != nil {
			return nil
		}
		if flusher != nil {
			flusher.Flush()
		}
	}

	_ = fw.WriteFrame(mediaframe.Header{
		Type:        mediaframe.TypeEOS,
		Flags:       trackFlag | mediaframe.FlagFinalPart,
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
