package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// ServeRemuxMaster implements Tier 1 Pure-Go CMAF Remux master.m3u8 generation.
func (s *Service) ServeRemuxMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, rawQuery string) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) && s.transcoder != nil && asset.DurationMS > 0 {
			if rc, ok := requestClaimsFromContext(ctx); ok && !rc.AllowTranscode {
				return ErrForbidden
			}
			return s.serveFallbackTranscodeMaster(ctx, w, r, asset, "", rawQuery)
		}
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}

	audioMetaByIdx := indexAudioMeta(asset.AudioTracks)
	audioRenditions := make([]hls.AudioRendition, 0, len(cached.index.AudioTracks))
	for i, tr := range cached.index.AudioTracks {
		if !tr.CMAFMuxable {
			continue
		}
		meta, hasMeta := audioMetaByIdx[tr.ContainerTrackIndex]
		name := tr.Title
		if name == "" {
			name = fmt.Sprintf("Audio %d", len(audioRenditions)+1)
		}
		lang := tr.Config.Language
		channels := int(tr.Config.Channels)
		isDef := len(audioRenditions) == 0
		if hasMeta {
			if meta.Title != "" {
				name = meta.Title
			}
			if meta.Language != "" {
				lang = meta.Language
			}
			if meta.Channels > 0 {
				channels = meta.Channels
			}
			isDef = meta.IsDefault
		}
		if lang == "" {
			lang = "und"
		}
		if channels <= 0 {
			channels = 2
		}
		codecStr := ""
		if i < len(cached.audioCodecs) {
			codecStr = cached.audioCodecs[i]
		}
		audioRenditions = append(audioRenditions, hls.AudioRendition{
			Name:       name,
			Language:   lang,
			Channels:   channels,
			Codec:      codecStr,
			Default:    isDef,
			AutoSelect: true,
			URI:        fmt.Sprintf("audio-%d/main.m3u8", tr.ContainerTrackIndex),
		})
	}

	spec := hls.MasterPlaylistSpec{
		Video: hls.VideoRendition{
			BandwidthBPS: estimateBandwidthBPS(asset, cached.index.DurationMS),
			Width:        int(cached.index.VideoTrack.Width),
			Height:       int(cached.index.VideoTrack.Height),
			Codec:        cached.videoCodec,
			URI:          "video/main.m3u8",
		},
		Audio:     audioRenditions,
		Subtitles: buildMasterSubtitleRenditions(r, asset, -1),
		Query:     ticketQueryOnly(rawQuery),
	}
	body, err := hls.BuildMasterPlaylist(spec)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeRemuxPlaylist implements Tier 1 Pure-Go CMAF Remux natural-GOP media playlist generation.
func (s *Service) ServeRemuxPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track, rawQuery string) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) && s.transcoder != nil && asset.DurationMS > 0 {
			if rc, ok := requestClaimsFromContext(ctx); ok && !rc.AllowTranscode {
				return ErrForbidden
			}
			return s.serveFallbackTranscodePlaylist(ctx, w, r, asset, track, rawQuery)
		}
		return err
	}
	if _, _, _, err := resolveRemuxTrack(cached.index, track); err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, max(cached.index.DurationMS, asset.DurationMS))
	segments, _ := sliceWindowSegments(cached.segments, win)
	if len(segments) == 0 {
		return ErrInvalidSegment
	}

	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	tq := ticketQueryOnly(rawQuery)
	body, err := hls.BuildNaturalGOPPlaylist(hls.NaturalGOPPlaylistSpec{
		InitURI:  appendQuery("init.mp4", tq),
		StartMS:  startMS,
		Segments: segments,
		SegmentURI: func(index int, _ cmaf.SegmentSpec) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeRemuxInit implements Tier 1 Pure-Go CMAF Remux init.mp4 generation via segcache.Store.
func (s *Service) ServeRemuxInit(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track string) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	isVideo, audioPos, canonicalTrack, err := resolveRemuxTrack(cached.index, track)
	if err != nil {
		return err
	}

	var prebuilt []byte
	if cached.prebuiltInits != nil {
		if isVideo {
			prebuilt = cached.prebuiltInits.Video
		} else if audioPos >= 0 && audioPos < len(cached.prebuiltInits.Audios) {
			prebuilt = cached.prebuiltInits.Audios[audioPos]
		}
	}

	var data []byte
	if len(prebuilt) > 0 {
		data = prebuilt
	} else {
		key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   "cmaf-remux",
			Track:         canonicalTrack,
			Index:         -1,
		}
		data, err = s.segments.GetOrCompute(ctx, key, func(_ context.Context) ([]byte, error) {
			if isVideo {
				return cached.index.BuildVideoInitSegment()
			}
			return cached.index.BuildAudioInitSegment(audioPos)
		})
		if err != nil {
			return err
		}
	}

	ct := contentTypeMP4Video
	if !isVideo {
		ct = contentTypeMP4Audio
	}
	writeBytesResponse(w, r, ct, cacheControlImmutable, data)
	return nil
}

// ServeHybridMaster implements Tier 2 Demuxed Hybrid master.m3u8 generation.
// The video variant points directly to Tier 1 Pure-Go CMAF video remux (zero FFmpeg),
// while audio renditions point to audio-only transcoded CMAF tracks.
func (s *Service) ServeHybridMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) && s.transcoder != nil && asset.DurationMS > 0 {
			if rc, ok := requestClaimsFromContext(ctx); ok && !rc.AllowTranscode {
				return ErrForbidden
			}
			return s.serveFallbackTranscodeMaster(ctx, w, r, asset, profile, rawQuery)
		}
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}

	targetAudioCodec := inferHybridAudioCodecString(profile)
	if spec, ok := s.LookupTranscodeSpec(profile); ok && spec.AudioCodec != "" {
		targetAudioCodec = inferHybridAudioCodecString(spec.AudioCodec)
	}
	audioRenditions := make([]hls.AudioRendition, 0, max(1, len(asset.AudioTracks)))
	if len(asset.AudioTracks) > 0 {
		for i, tr := range asset.AudioTracks {
			name := tr.Title
			if name == "" {
				name = fmt.Sprintf("Audio %d", i+1)
			}
			lang := tr.Language
			if lang == "" {
				lang = "und"
			}
			ch := tr.Channels
			if ch <= 0 {
				ch = 2
			}
			audioRenditions = append(audioRenditions, hls.AudioRendition{
				Name:       name,
				Language:   lang,
				Channels:   ch,
				Codec:      targetAudioCodec,
				Default:    tr.IsDefault,
				AutoSelect: true,
				URI:        fmt.Sprintf("audio/audio-%d/main.m3u8", tr.Index),
			})
		}
	} else {
		audioRenditions = append(audioRenditions, hls.AudioRendition{
			Name:       "Audio 1",
			Language:   "und",
			Channels:   2,
			Codec:      targetAudioCodec,
			Default:    true,
			AutoSelect: true,
			URI:        "audio/audio-1/main.m3u8",
		})
	}

	spec := hls.MasterPlaylistSpec{
		Video: hls.VideoRendition{
			BandwidthBPS: estimateBandwidthBPS(asset, cached.index.DurationMS),
			Width:        int(cached.index.VideoTrack.Width),
			Height:       int(cached.index.VideoTrack.Height),
			Codec:        cached.videoCodec,
			URI:          resolveHybridVideoURI(r, assetID, profile),
		},
		Audio:     audioRenditions,
		Subtitles: buildMasterSubtitleRenditions(r, asset, -1),
		Query:     ticketQueryOnly(rawQuery),
	}
	body, err := hls.BuildMasterPlaylist(spec)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeHybridAudioPlaylist implements Tier 2 Demuxed Hybrid audio-only CMAF
// playlist generation. For CMAF-indexable containers it emits the exact same
// natural-GOP schedule as Tier 1 video (ServeRemuxPlaylist); otherwise it falls
// back to a deterministic 4s fixed-grid playlist.
func (s *Service) ServeHybridAudioPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, track, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	if _, _, err := parseHybridAudioTrack(track); err != nil {
		return err
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	tq := ticketQueryOnly(rawQuery)

	cached, idxErr := s.getOrLoadIndex(ctx, asset, backend)
	if idxErr == nil && len(cached.segments) > 0 {
		win := resolveMediaWindow(ctx, nil, max(cached.index.DurationMS, asset.DurationMS))
		segments, _ := sliceWindowSegments(cached.segments, win)
		if len(segments) == 0 {
			return ErrInvalidSegment
		}
		body, err := hls.BuildNaturalGOPPlaylist(hls.NaturalGOPPlaylistSpec{
			InitURI:  appendQuery("init.mp4", tq),
			StartMS:  startMS,
			Segments: segments,
			SegmentURI: func(index int, _ cmaf.SegmentSpec) string {
				return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
			},
		})
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
		writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
		return nil
	}
	if errors.Is(idxErr, cmaf.ErrUnsupported) && s.transcoder == nil {
		return idxErr
	}

	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	durMS := win.durationMS
	if durMS <= 0 {
		return ErrInvalidRequest
	}
	body, err := hls.BuildFixedGridPlaylist(hls.FixedGridPlaylistSpec{
		DurationMS: durMS,
		GridMS:     s.gridMS,
		StartMS:    startMS,
		InitURI:    appendQuery("init.mp4", tq),
		SegmentURI: func(index int, _, _ int64) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

type transcodeMasterMeta struct {
	vcodec           string
	acodec           string
	width            int
	height           int
	bps              int64
	bitDepth         int
	audioChannels    int
	selectedAudioIdx int
	toneMapSDR       bool
	burnSubtitleIdx  int
}

// ServeTranscodeMaster implements Tier 3 Windowed Deterministic Transcode
// HLS v7 master.m3u8 generation with fully decoupled video rungs, per-track
// audio renditions (reusing Tier 1 Pure-Go audio when compatible or Tier 2
// audio-only CMAF transcode otherwise), WebVTT subtitle renditions, and
// multi-rung ABR ladder variants sharing canonical video-only ProfileHash
// tokens identical to playback.Plan.
func (s *Service) ServeTranscodeMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	return s.serveTranscodeMaster(ctx, w, r, asset, backend, profile, rawQuery, "video/main.m3u8")
}

func (s *Service) serveTranscodeMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, asset AssetMeta, backend storage.Backend, profile, rawQuery, primaryURI string) error {
	if _, err := parseStartMSQuery(rawQuery); err != nil {
		return err
	}

	meta := resolveTranscodeMasterMeta(s, profile, asset)
	audioRenditions := s.buildTranscodeAudioRenditions(ctx, r, asset, backend, meta, rawQuery)
	subRenditions := buildMasterSubtitleRenditions(r, asset, meta.burnSubtitleIdx)

	primaryVideoCodec := buildTranscodeRFC6381Codecs(meta.vcodec, "", meta.width, meta.height, meta.bitDepth, false)

	query := ticketQueryOnly(rawQuery)
	if rawStart := ticket.ExtractQueryParam(rawQuery, "start_ms"); rawStart != "" {
		if query != "" {
			query += "&start_ms=" + rawStart
		} else {
			query = "start_ms=" + rawStart
		}
	}
	if llVal := strings.TrimSpace(ticket.ExtractQueryParam(rawQuery, "ll")); llVal == "1" || strings.EqualFold(llVal, "true") {
		if query != "" {
			query += "&ll=1"
		} else {
			query = "ll=1"
		}
	}

	variants := make([]hls.VideoRendition, 0, len(playback.StandardLadder)+1)
	variants = append(variants, hls.VideoRendition{
		BandwidthBPS: meta.bps,
		Width:        meta.width,
		Height:       meta.height,
		Codec:        primaryVideoCodec,
		URI:          primaryURI,
	})

	if meta.burnSubtitleIdx < 0 && !isAtOrBelowLowestABRRung(meta.width, meta.height, meta.bps) {
		srcW, srcH := meta.width, meta.height
		if asset.Video != nil && asset.Video.Width > 0 && asset.Video.Height > 0 {
			srcW, srcH = asset.Video.Width, asset.Video.Height
		}
		for _, rung := range playback.StandardLadder {
			if rung.BitrateBPS >= meta.bps {
				continue
			}
			if meta.width > 0 && meta.height > 0 && rung.Width > meta.width && rung.Height > meta.height {
				continue
			}
			rungW, rungH := playback.FitDimensions(srcW, srcH, rung.Width, rung.Height)
			if rungW <= 0 || rungH <= 0 {
				continue
			}
			if (meta.width > 0 && rungW > meta.width) || (meta.height > 0 && rungH > meta.height) {
				continue
			}
			rungProfile := playback.EncodeVideoProfileToken(playback.ProfileSpec{
				Label:           rung.Name,
				VideoCodec:      meta.vcodec,
				TargetWidth:     rungW,
				TargetHeight:    rungH,
				VideoBitrateBPS: rung.BitrateBPS,
				TargetBitDepth:  meta.bitDepth,
				ToneMapSDR:      meta.toneMapSDR,
				BurnSubtitleIdx: -1,
			})
			if !isValidProfileHash(rungProfile) || rungProfile == profile {
				continue
			}
			rungCodecs := buildTranscodeRFC6381Codecs(meta.vcodec, "", rungW, rungH, meta.bitDepth, false)
			variants = append(variants, hls.VideoRendition{
				BandwidthBPS: rung.BitrateBPS,
				Width:        rungW,
				Height:       rungH,
				Codec:        rungCodecs,
				URI:          resolveTranscodeSiblingURI(r, asset.AssetID, profile, rungProfile),
			})
		}
	}

	body, err := hls.BuildMasterPlaylist(hls.MasterPlaylistSpec{
		Variants:  variants,
		Audio:     audioRenditions,
		Subtitles: subRenditions,
		Query:     query,
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

func (s *Service) buildTranscodeAudioRenditions(
	ctx context.Context,
	r *http.Request,
	asset AssetMeta,
	backend storage.Backend,
	meta transcodeMasterMeta,
	rawQuery string,
) []hls.AudioRendition {
	if len(asset.AudioTracks) == 0 {
		return nil
	}

	targetAudioCodec := meta.acodec
	targetChannels := meta.audioChannels
	selectedAudioIdx := meta.selectedAudioIdx
	if rawAudioProf := strings.TrimSpace(ticket.ExtractQueryParam(rawQuery, "audio_profile")); rawAudioProf != "" {
		if apSpec, ok := playback.DecodeProfileToken(rawAudioProf); ok {
			if apSpec.AudioCodec != "" {
				targetAudioCodec = apSpec.AudioCodec
			}
			if apSpec.AudioChannels > 0 {
				targetChannels = apSpec.AudioChannels
			}
			if apSpec.SelectedAudioIdx >= 0 {
				selectedAudioIdx = apSpec.SelectedAudioIdx
			}
		}
	}
	if targetAudioCodec == "" {
		targetAudioCodec = "aac"
	}

	// Best-effort check for CMAF-indexable assets so compatible audio tracks reuse
	// Tier 1 Pure-Go audio remux (zero FFmpeg) while incompatible tracks route to
	// Tier 2 Audio-Only CMAF transcode.
	var cached *cachedMediaIndex
	if backend != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		if c, idxErr := s.getOrLoadIndex(ctx, asset, backend); idxErr == nil && c != nil && c.index != nil {
			cached = c
		}
	}

	renditions := make([]hls.AudioRendition, 0, len(asset.AudioTracks))
	for i, tr := range asset.AudioTracks {
		name := tr.Title
		if name == "" {
			name = fmt.Sprintf("Audio %d", i+1)
		}
		lang := tr.Language
		if lang == "" {
			lang = "und"
		}
		srcCh := tr.Channels
		if srcCh <= 0 {
			srcCh = 2
		}

		isDef := tr.IsDefault
		if selectedAudioIdx >= 0 {
			isDef = tr.Index == selectedAudioIdx
		}

		if cached != nil {
			if pos := findAudioTrackPos(cached.index, tr.Index); pos >= 0 &&
				normalizeAudioCodecName(tr.Codec) == targetAudioCodec &&
				(targetChannels <= 0 || srcCh <= targetChannels) {
				codecStr := ""
				if pos < len(cached.audioCodecs) {
					codecStr = cached.audioCodecs[pos]
				}
				if codecStr == "" {
					codecStr = inferHybridAudioCodecString(targetAudioCodec)
				}
				renditions = append(renditions, hls.AudioRendition{
					Name:       name,
					Language:   lang,
					Channels:   srcCh,
					Codec:      codecStr,
					Default:    isDef,
					AutoSelect: true,
					URI:        resolveAssetSubpathURI(r, asset.AssetID, fmt.Sprintf("remux/audio-%d/main.m3u8", tr.Index)),
				})
				continue
			}
		}

		outCh := srcCh
		if targetChannels > 0 && outCh > targetChannels {
			outCh = targetChannels
		}
		audioProfile := playback.EncodeAudioProfileToken(targetAudioCodec, outCh, -1)
		renditions = append(renditions, hls.AudioRendition{
			Name:       name,
			Language:   lang,
			Channels:   outCh,
			Codec:      inferHybridAudioCodecString(targetAudioCodec),
			Default:    isDef,
			AutoSelect: true,
			URI:        resolveAssetSubpathURI(r, asset.AssetID, fmt.Sprintf("hybrid/%s/audio/audio-%d/main.m3u8", audioProfile, tr.Index)),
		})
	}
	return renditions
}

func normalizeAudioCodecName(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac", "mp4a":
		return "aac"
	case "opus":
		return "opus"
	case "ac3", "ac-3":
		return "ac3"
	case "eac3", "ec-3":
		return "eac3"
	case "flac":
		return "flac"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

// serveFallbackTranscodeMaster seamlessly transitions a Tier 1 (remux) or Tier 2
// (hybrid) master playlist request to a Tier 3 deterministic-grid transcode
// master when pure-Go CMAF indexing returns cmaf.ErrUnsupported. All emitted
// URIs stay under /media/v1/assets/{assetID}/ so the existing ticket authorizes
// cleanly with zero 403.
func (s *Service) serveFallbackTranscodeMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, asset AssetMeta, sourceProfile, rawQuery string) error {
	fallbackProfile := s.buildFallbackTranscodeProfile(ctx, asset, sourceProfile, "")
	primaryURI := resolveTranscodeAssetURI(r, asset.AssetID, fallbackProfile, "video/main.m3u8")
	effQuery := rawQuery
	if sourceProfile != "" && ticket.ExtractQueryParam(rawQuery, "audio_profile") == "" {
		acodec := ""
		ch := 2
		selIdx := -1
		if spec, ok := s.LookupTranscodeSpec(sourceProfile); ok {
			acodec = spec.AudioCodec
			if spec.AudioChannels > 0 {
				ch = spec.AudioChannels
			}
			selIdx = spec.SelectedAudioIdx
		} else if strings.Contains(strings.ToLower(sourceProfile), "opus") {
			acodec = "opus"
		}
		if acodec != "" {
			ap := playback.EncodeAudioProfileToken(acodec, ch, selIdx)
			if effQuery != "" {
				effQuery += "&audio_profile=" + ap
			} else {
				effQuery = "audio_profile=" + ap
			}
		}
	}
	w.Header().Set("X-Goby-Fallback-Tier", string(playback.TierWindowTranscode))
	return s.serveTranscodeMaster(ctx, w, r, asset, nil, fallbackProfile, effQuery, primaryURI)
}

// serveFallbackTranscodePlaylist seamlessly transitions a Tier 1 remux media
// playlist request to a Tier 3 deterministic-grid media playlist when pure-Go
// CMAF indexing returns cmaf.ErrUnsupported.
func (s *Service) serveFallbackTranscodePlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, asset AssetMeta, track, rawQuery string) error {
	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	fallbackProfile := s.buildFallbackTranscodeProfile(ctx, asset, "", track)
	tq := ticketQueryOnly(rawQuery)
	body, err := hls.BuildFixedGridPlaylist(hls.FixedGridPlaylistSpec{
		DurationMS: win.durationMS,
		GridMS:     s.gridMS,
		StartMS:    startMS,
		InitURI:    appendQuery(resolveTranscodeAssetURI(r, asset.AssetID, fallbackProfile, "video/init.mp4"), tq),
		SegmentURI: func(index int, _, _ int64) string {
			return appendQuery(resolveTranscodeAssetURI(r, asset.AssetID, fallbackProfile, fmt.Sprintf("video/seg/%d.m4s", index)), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	w.Header().Set("X-Goby-Fallback-Tier", string(playback.TierWindowTranscode))
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

func (s *Service) buildFallbackTranscodeProfile(ctx context.Context, asset AssetMeta, sourceProfile, track string) string {
	srcW, srcH := 1920, 1080
	if asset.Video != nil && asset.Video.Width > 0 && asset.Video.Height > 0 {
		srcW, srcH = asset.Video.Width, asset.Video.Height
	}
	var maxW, maxH int
	var maxBPS int64
	if rc, ok := requestClaimsFromContext(ctx); ok {
		maxW = rc.MaxVideoWidth
		maxH = rc.MaxVideoHeight
		maxBPS = rc.MaxBitrateBPS
	}
	rung := playback.SnapToLadder(srcW, srcH, maxW, maxH, maxBPS)
	targetW, targetH := playback.FitDimensions(srcW, srcH, rung.Width, rung.Height)

	toneMapSDR := false
	if asset.Video != nil && (asset.Video.DVProfile > 0 || isHDRColorTransfer(asset.Video.ColorTransfer)) {
		toneMapSDR = true
	}

	return playback.EncodeVideoProfileToken(playback.ProfileSpec{
		Label:           rung.Name,
		VideoCodec:      "h264",
		TargetWidth:     targetW,
		TargetHeight:    targetH,
		VideoBitrateBPS: rung.BitrateBPS,
		TargetBitDepth:  8,
		ToneMapSDR:      toneMapSDR,
		BurnSubtitleIdx: -1,
	})
}

func isHDRColorTransfer(transfer string) bool {
	switch strings.ToLower(strings.TrimSpace(transfer)) {
	case "smpte2084", "pq", "arib-std-b67", "hlg", "hdr10", "hdr10+":
		return true
	default:
		return false
	}
}

func resolveTranscodeMasterMeta(s *Service, profile string, asset AssetMeta) transcodeMasterMeta {
	meta := transcodeMasterMeta{
		selectedAudioIdx: defaultAudioTrackIndex(asset),
		burnSubtitleIdx:  -1,
	}
	if len(asset.AudioTracks) > 0 {
		meta.audioChannels = 2
	}
	if spec, ok := s.LookupTranscodeSpec(profile); ok {
		meta.vcodec = strings.ToLower(strings.TrimSpace(spec.VideoCodec))
		meta.acodec = strings.ToLower(strings.TrimSpace(spec.AudioCodec))
		meta.width = spec.TargetWidth
		meta.height = spec.TargetHeight
		meta.bps = spec.VideoBitrateBPS
		meta.bitDepth = spec.TargetBitDepth
		if spec.AudioChannels > 0 {
			meta.audioChannels = spec.AudioChannels
		}
		meta.toneMapSDR = spec.ToneMapSDR
		meta.selectedAudioIdx = spec.SelectedAudioIdx
		meta.burnSubtitleIdx = spec.BurnSubtitleIdx
	}
	lower := strings.ToLower(profile)
	if meta.vcodec == "" {
		switch {
		case strings.Contains(lower, "av1"):
			meta.vcodec = "av1"
		case strings.Contains(lower, "hevc"), strings.Contains(lower, "h265"):
			meta.vcodec = "hevc"
		default:
			meta.vcodec = "h264"
		}
	}
	if meta.acodec == "" {
		if strings.Contains(lower, "opus") {
			meta.acodec = "opus"
		} else {
			meta.acodec = "aac"
		}
	}
	if meta.bitDepth <= 0 {
		if strings.Contains(lower, "10bit") {
			meta.bitDepth = 10
		} else {
			meta.bitDepth = 8
		}
	}
	if meta.bps <= 0 {
		switch {
		case strings.HasPrefix(lower, "2160p"):
			meta.bps = 20_000_000
		case strings.HasPrefix(lower, "1080p-8m"):
			meta.bps = 8_000_000
		case strings.HasPrefix(lower, "1080p"):
			meta.bps = 4_000_000
		case strings.HasPrefix(lower, "720p"):
			meta.bps = 3_000_000
		case strings.HasPrefix(lower, "480p"):
			meta.bps = 1_500_000
		default:
			meta.bps = estimateBandwidthBPS(asset, asset.DurationMS)
		}
	}
	if meta.width <= 0 || meta.height <= 0 {
		switch {
		case strings.HasPrefix(lower, "2160p"):
			meta.width, meta.height = 3840, 2160
		case strings.HasPrefix(lower, "1080p"):
			meta.width, meta.height = 1920, 1080
		case strings.HasPrefix(lower, "720p"):
			meta.width, meta.height = 1280, 720
		case strings.HasPrefix(lower, "480p"):
			meta.width, meta.height = 854, 480
		default:
			if asset.Video != nil && asset.Video.Width > 0 && asset.Video.Height > 0 {
				meta.width, meta.height = asset.Video.Width, asset.Video.Height
			} else {
				meta.width, meta.height = 1920, 1080
			}
		}
	}
	return meta
}

func isAtOrBelowLowestABRRung(width, height int, bps int64) bool {
	lowest := playback.StandardLadder[len(playback.StandardLadder)-1]
	if bps <= lowest.BitrateBPS {
		return true
	}
	if width > 0 && height > 0 && width <= lowest.Width && height <= lowest.Height {
		return true
	}
	return false
}

// buildTranscodeRFC6381Codecs computes an accurate RFC 6381 codec/profile/level
// string for a rendition's actual dimensions, bit depth, and audio codec.
func buildTranscodeRFC6381Codecs(vcodec, acodec string, width, height, bitDepth int, hasAudio bool) string {
	pixels := int64(width) * int64(height)
	var vTag string
	switch vcodec {
	case "av1":
		bdStr := "08"
		if bitDepth >= 10 {
			bdStr = "10"
		}
		levelIdx := "08" // Level 4.0 (1080p)
		switch {
		case pixels > 4096*2160 || width > 4096 || height > 2160:
			levelIdx = "13" // Level 5.1 (>4K)
		case pixels > 1920*1080 || width > 1920 || height > 1080:
			levelIdx = "12" // Level 5.0 (4K)
		case pixels > 0 && pixels <= 854*480 && width <= 854 && height <= 576:
			levelIdx = "04" // Level 3.0 (480p)
		case pixels > 0 && pixels <= 1280*720 && width <= 1280 && height <= 720:
			levelIdx = "05" // Level 3.1 (720p)
		}
		vTag = fmt.Sprintf("av01.0.%sM.%s", levelIdx, bdStr)
	case "hevc", "h265":
		profileCompat := "1.6"
		if bitDepth >= 10 {
			profileCompat = "2.4"
		}
		levelTag := "L120" // Level 4.0 (1080p)
		switch {
		case pixels > 4096*2160 || width > 4096 || height > 2160:
			levelTag = "L153" // Level 5.1 (>4K)
		case pixels > 1920*1080 || width > 1920 || height > 1080:
			levelTag = "L150" // Level 5.0 (4K)
		case pixels > 0 && pixels <= 854*480 && width <= 854 && height <= 576:
			levelTag = "L90" // Level 3.0 (480p)
		case pixels > 0 && pixels <= 1280*720 && width <= 1280 && height <= 720:
			levelTag = "L93" // Level 3.1 (720p)
		}
		vTag = fmt.Sprintf("hvc1.%s.%s.B0", profileCompat, levelTag)
	default:
		levelHex := "28" // Level 4.0 (1080p)
		switch {
		case pixels > 4096*2160 || width > 4096 || height > 2160:
			levelHex = "34" // Level 5.2 (>4K)
		case pixels > 1920*1080 || width > 1920 || height > 1080:
			levelHex = "33" // Level 5.1 (4K)
		case pixels > 0 && pixels <= 854*480 && width <= 854 && height <= 576:
			levelHex = "1E" // Level 3.0 (480p)
		case pixels > 0 && pixels <= 1280*720 && width <= 1280 && height <= 720:
			levelHex = "1F" // Level 3.1 (720p)
		}
		vTag = "avc1.6400" + levelHex
	}
	if !hasAudio {
		return vTag
	}
	aTag := "mp4a.40.2"
	if acodec == "opus" {
		aTag = "opus"
	}
	return vTag + "," + aTag
}

// ServeTranscodePlaylist implements Tier 3 Windowed Deterministic Transcode
// 0ms fixed-grid video media playlist generation purely from the active window
// duration (or AssetMeta.DurationMS when unwindowed). When LL-HLS parameters
// (ll=1 or _HLS_msn/_HLS_part) are present, it serves a spec-compliant LL-HLS
// playlist with #EXT-X-PART, #EXT-X-PRELOAD-HINT, and optional blocking reload.
func (s *Service) ServeTranscodePlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	llParams, err := parseLLHLSPlaylistParams(rawQuery)
	if err != nil {
		return err
	}
	if llParams.enabled {
		return s.serveTranscodeLLHLSPlaylist(ctx, w, r, asset, backend, profile, rawQuery, win, startMS, llParams)
	}
	tq := ticketQueryOnly(rawQuery)
	body, err := hls.BuildFixedGridPlaylist(hls.FixedGridPlaylistSpec{
		DurationMS: win.durationMS,
		GridMS:     s.gridMS,
		StartMS:    startMS,
		InitURI:    appendQuery("init.mp4", tq),
		SegmentURI: func(index int, _, _ int64) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

func resolveHybridVideoURI(r *http.Request, assetID int64, profile string) string {
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		var (
			base    string
			matched bool
		)
		if prefix, ok := strings.CutSuffix(p, "/hybrid/"+profile+"/master.m3u8"); ok {
			base = prefix
			matched = true
		} else if idx := strings.LastIndex(p, "/hybrid/"); idx >= 0 && strings.HasSuffix(p, "/master.m3u8") {
			base = p[:idx]
			matched = true
		}
		if matched {
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + "/remux/video/main.m3u8")
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return fmt.Sprintf("/media/v1/assets/%d/remux/video/main.m3u8", assetID)
}

func resolveTranscodeSiblingURI(r *http.Request, assetID int64, profile, rungProfile string) string {
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		var (
			base    string
			matched bool
		)
		if prefix, ok := strings.CutSuffix(p, "/"+profile+"/master.m3u8"); ok {
			base = prefix
			matched = true
		} else if idx := strings.LastIndex(p, "/transcode/"); idx >= 0 && strings.HasSuffix(p, "/master.m3u8") {
			base = p[:idx+len("/transcode")]
			matched = true
		}
		if matched {
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + "/" + rungProfile + "/video/main.m3u8")
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return resolveTranscodeAssetURI(r, assetID, rungProfile, "video/main.m3u8")
}

// resolveTranscodeAssetURI constructs an absolute URI under
// /media/v1/assets/{assetID}/transcode/{profile}/{suffix}, preserving any
// reverse-proxy subpath or X-Forwarded-Prefix from r so Tier 1/2 -> Tier 3
// runtime fallbacks stay within the existing asset ticket AllowedPrefix.
func resolveTranscodeAssetURI(r *http.Request, assetID int64, profile, suffix string) string {
	assetNeedle := fmt.Sprintf("/assets/%d/", assetID)
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		if idx := strings.LastIndex(p, assetNeedle); idx >= 0 {
			base := p[:idx+len(assetNeedle)] + "transcode/" + profile
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + "/" + suffix)
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	fallback := fmt.Sprintf("/media/v1/assets/%d/transcode/%s/%s", assetID, profile, suffix)
	if r != nil {
		if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" {
			candidate := path.Clean(fwd + fallback)
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return fallback
}

func sanitizeForwardedPrefix(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if i := strings.IndexByte(raw, ','); i >= 0 {
		raw = strings.TrimSpace(raw[:i])
	}
	if !strings.HasPrefix(raw, "/") || strings.Contains(raw, "..") {
		return ""
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" || cleaned == "." || !strings.HasPrefix(cleaned, "/") {
		return ""
	}
	return cleaned
}
