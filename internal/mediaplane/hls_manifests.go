package mediaplane

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// ServeRemuxMaster implements Tier 1 Pure-Go CMAF Remux master.m3u8 generation.
func (s *Service) ServeRemuxMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, rawQuery string) error {
	query, err := masterPlaylistQuery(rawQuery)
	if err != nil {
		return err
	}
	asset, cached, video, err := s.loadRemuxVideoSource(ctx, assetID)
	if err != nil {
		return err
	}
	video.URI = "video/main.m3u8"
	return writeMasterPlaylist(w, r, hls.MasterPlaylistSpec{
		Video:     video,
		Audio:     buildRemuxAudioRenditions(asset, cached),
		Subtitles: buildMasterSubtitleRenditions(r, asset, -1),
		Query:     query,
	})
}

// ServeRemuxPlaylist uses source GOPs except for copied audio accompanying fixed-grid video.
func (s *Service) ServeRemuxPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track, rawQuery string) error {
	asset, cached, err := s.loadAssetIndex(ctx, assetID)
	if err != nil {
		return err
	}
	isVideo, _, _, err := resolveRemuxTrack(cached.index, track)
	if err != nil {
		return err
	}
	startMS, tq, err := parsePlaylistQuery(rawQuery)
	if err != nil {
		return err
	}
	claims, _ := requestClaimsFromContext(ctx)
	if !isVideo && claims.FixedAudioGrid {
		return s.writeFixedGridPlaylist(ctx, w, r, asset, startMS, tq)
	}
	return writeNaturalGOPPlaylist(ctx, w, r, cached, asset, startMS, tq)
}

// ServeRemuxInit implements Tier 1 Rust CMAF Remux init.mp4 generation via segcache.Store.
func (s *Service) ServeRemuxInit(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track string) error {
	asset, cached, err := s.loadAssetIndex(ctx, assetID)
	if err != nil {
		return err
	}
	isVideo, audioPos, canonicalTrack, err := resolveRemuxTrack(cached.index, track)
	if err != nil {
		return err
	}
	streamIdx := cached.index.VideoTrackIdx
	if !isVideo {
		streamIdx = cached.index.AudioTracks[audioPos].ContainerTrackIndex
	}

	key := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: s.gridMS, Natural: true},
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   "cmaf-remux",
		Track:         canonicalTrack,
		Index:         -1,
	}
	compute := func(computeCtx context.Context) ([]byte, error) {
		if s.remuxEngine == nil {
			return nil, cmaf.ErrFallback{Reason: "remux_engine_unavailable"}
		}
		backend, beErr := s.resolveBackend(computeCtx, asset)
		if beErr != nil {
			return nil, beErr
		}
		input, cleanup, openErr := s.openRemuxInput(computeCtx, backend, asset)
		if openErr != nil {
			return nil, openErr
		}
		defer cleanup()
		initBytes, bErr := s.remuxEngine.BuildInit(computeCtx, input, streamIdx)
		if bErr != nil {
			return nil, mapRemuxError(bErr)
		}
		return initBytes, nil
	}

	handle, _, err := segcache.OpenOrCompute(ctx, s.segments, key, compute)
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()

	ct := contentTypeMP4Video
	if !isVideo {
		ct = contentTypeMP4Audio
	}
	writeSegmentHandleResponse(w, r, ct, cacheControlImmutable, handle)
	return nil
}

// ServeHybridMaster implements Tier 2 Demuxed Hybrid master.m3u8 generation.
// The video variant points directly to Tier 1 Pure-Go CMAF video remux (zero FFmpeg),
// while audio renditions point to audio-only transcoded CMAF tracks.
func (s *Service) ServeHybridMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	query, err := masterPlaylistQuery(rawQuery)
	if err != nil {
		return err
	}
	asset, _, video, err := s.loadRemuxVideoSource(ctx, assetID)
	if err != nil {
		return err
	}
	video.URI = resolveMasterRelativeURI(
		r, assetID,
		"/hybrid/"+profile+"/master.m3u8", "/hybrid/", false,
		"/remux/video/main.m3u8", "remux/video/main.m3u8",
	)
	return writeMasterPlaylist(w, r, hls.MasterPlaylistSpec{
		Video:     video,
		Audio:     s.buildHybridAudioRenditions(asset, profile),
		Subtitles: buildMasterSubtitleRenditions(r, asset, -1),
		Query:     query,
	})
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
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	startMS, tq, err := parsePlaylistQuery(rawQuery)
	if err != nil {
		return err
	}

	claims, _ := requestClaimsFromContext(ctx)
	cached, err := s.resolveAudioSchedule(ctx, asset, claims)
	if err != nil {
		return err
	}
	if cached != nil {
		return writeNaturalGOPPlaylist(ctx, w, r, cached, asset, startMS, tq)
	}
	return s.writeFixedGridPlaylist(ctx, w, r, asset, startMS, tq)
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
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	query, err := masterPlaylistQuery(rawQuery)
	if err != nil {
		return err
	}

	if audio, ok := playback.DecodeProfileToken(profile); ok && audio.IsAudioOnly() {
		track := "audio"
		if audio.SelectedAudioIdx >= 0 {
			track = fmt.Sprintf("audio-%d", audio.SelectedAudioIdx)
		}
		uri := resolveAssetSubpathURI(r, assetID, fmt.Sprintf("hybrid/%s/audio/%s/main.m3u8", profile, track))
		return writeMasterPlaylist(w, r, hls.MasterPlaylistSpec{
			Video: hls.VideoRendition{
				BandwidthBPS: DefaultAudioBitrateBPS(audio.AudioCodec, audio.AudioChannels),
				Codec:        playback.RFC6381AudioCodec(audio.AudioCodec),
				URI:          uri,
			},
			Query: query,
		})
	}

	meta := resolveTranscodeMasterMeta(s, profile, asset)
	return writeMasterPlaylist(w, r, hls.MasterPlaylistSpec{
		Variants:  buildTranscodeABRVariants(r, asset, profile, meta),
		Audio:     s.buildTranscodeAudioRenditions(ctx, r, asset, !win.active, meta, rawQuery),
		Subtitles: buildMasterSubtitleRenditions(r, asset, meta.burnSubtitleIdx),
		Query:     query,
	})
}

// ServeTranscodePlaylist advertises the same fixed grid the video worker encodes.
func (s *Service) ServeTranscodePlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	startMS, tq, err := parsePlaylistQuery(rawQuery)
	if err != nil {
		return err
	}
	return s.writeFixedGridPlaylist(ctx, w, r, asset, startMS, tq)
}

// --- Shared HLS formatting and playlist response helpers ---

func (s *Service) loadAssetIndex(ctx context.Context, assetID int64) (AssetMeta, *cachedMediaIndex, error) {
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return AssetMeta{}, nil, err
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		return AssetMeta{}, nil, err
	}
	return asset, cached, nil
}

func (s *Service) loadRemuxVideoSource(ctx context.Context, assetID int64) (AssetMeta, *cachedMediaIndex, hls.VideoRendition, error) {
	asset, cached, err := s.loadAssetIndex(ctx, assetID)
	if err != nil {
		return AssetMeta{}, nil, hls.VideoRendition{}, err
	}
	if cached.index.VideoTrack == nil {
		return AssetMeta{}, nil, hls.VideoRendition{}, ErrTrackNotFound
	}
	return asset, cached, hls.VideoRendition{
		BandwidthBPS: estimateBandwidthBPS(asset, cached.index.DurationMS),
		Width:        int(cached.index.VideoTrack.Width),
		Height:       int(cached.index.VideoTrack.Height),
		Codec:        cached.videoCodec,
	}, nil
}

func writeHLSPlaylist(w http.ResponseWriter, r *http.Request, body []byte, err error) error {
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

func writeMasterPlaylist(w http.ResponseWriter, r *http.Request, spec hls.MasterPlaylistSpec) error {
	body, err := hls.BuildMasterPlaylist(spec)
	return writeHLSPlaylist(w, r, body, err)
}

func writeNaturalGOPPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, cached *cachedMediaIndex, asset AssetMeta, startMS int64, tq string) error {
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
	return writeHLSPlaylist(w, r, body, err)
}

func (s *Service) writeFixedGridPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, asset AssetMeta, startMS int64, tq string) error {
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	body, err := hls.BuildFixedGridPlaylist(hls.FixedGridPlaylistSpec{
		DurationMS: win.durationMS,
		GridMS:     s.gridMS,
		StartMS:    startMS,
		InitURI:    appendQuery("init.mp4", tq),
		SegmentURI: func(index int, _, _ int64) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	return writeHLSPlaylist(w, r, body, err)
}

func parsePlaylistQuery(rawQuery string) (startMS int64, ticketQuery string, err error) {
	startMS, err = parseStartMSQuery(rawQuery)
	if err != nil {
		return 0, "", err
	}
	return startMS, ticketQueryOnly(rawQuery), nil
}

// masterPlaylistQuery forwards the requested start to the rendition playlists.
// Segment and init URLs only need the ticket (see parsePlaylistQuery).
func masterPlaylistQuery(rawQuery string) (string, error) {
	startMS, query, err := parsePlaylistQuery(rawQuery)
	if err != nil || startMS == 0 {
		return query, err
	}
	start := fmt.Sprintf("start_ms=%d", startMS)
	if query == "" {
		return start, nil
	}
	return query + "&" + start, nil
}

// --- Audio & ABR rendition builders ---

func makeAudioRendition(name, lang string, channels int, codec string, isDefault bool, uri string, ordinal int) hls.AudioRendition {
	if name == "" {
		name = fmt.Sprintf("Audio %d", ordinal)
	}
	if lang == "" {
		lang = "und"
	}
	if channels <= 0 {
		channels = 2
	}
	return hls.AudioRendition{
		Name:       name,
		Language:   lang,
		Channels:   channels,
		Codec:      codec,
		Default:    isDefault,
		AutoSelect: true,
		URI:        uri,
	}
}

func buildRemuxAudioRenditions(asset AssetMeta, cached *cachedMediaIndex) []hls.AudioRendition {
	audioMetaByIdx := indexAudioMeta(asset.AudioTracks)
	out := make([]hls.AudioRendition, 0, len(cached.index.AudioTracks))
	for i, tr := range cached.index.AudioTracks {
		if !tr.CMAFMuxable {
			continue
		}
		name, lang, channels, isDef := tr.Title, tr.Config.Language, int(tr.Config.Channels), len(out) == 0
		if meta, ok := audioMetaByIdx[tr.ContainerTrackIndex]; ok {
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
		var codecStr string
		if i < len(cached.audioCodecs) {
			codecStr = cached.audioCodecs[i]
		}
		out = append(out, makeAudioRendition(
			name, lang, channels, codecStr, isDef,
			fmt.Sprintf("audio-%d/main.m3u8", tr.ContainerTrackIndex), len(out)+1,
		))
	}
	return out
}

func (s *Service) buildHybridAudioRenditions(asset AssetMeta, profile string) []hls.AudioRendition {
	targetCodec := inferHybridAudioCodecString(profile)
	if spec, ok := s.LookupTranscodeSpec(profile); ok && spec.AudioCodec != "" {
		targetCodec = inferHybridAudioCodecString(spec.AudioCodec)
	}
	if len(asset.AudioTracks) == 0 {
		return []hls.AudioRendition{
			makeAudioRendition("", "", 2, targetCodec, true, "audio/audio-1/main.m3u8", 1),
		}
	}
	out := make([]hls.AudioRendition, 0, len(asset.AudioTracks))
	for i, tr := range asset.AudioTracks {
		out = append(out, makeAudioRendition(
			tr.Title, tr.Language, tr.Channels, targetCodec, tr.IsDefault,
			fmt.Sprintf("audio/audio-%d/main.m3u8", tr.Index), i+1,
		))
	}
	return out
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

func buildTranscodeABRVariants(r *http.Request, asset AssetMeta, profile string, meta transcodeMasterMeta) []hls.VideoRendition {
	variants := make([]hls.VideoRendition, 0, len(playback.StandardLadder)+1)
	variants = append(variants, hls.VideoRendition{
		BandwidthBPS: meta.bps,
		Width:        meta.width,
		Height:       meta.height,
		Codec:        buildTranscodeRFC6381Codecs(meta.vcodec, "", meta.width, meta.height, meta.bitDepth, false),
		URI:          "video/main.m3u8",
	})
	if meta.burnSubtitleIdx >= 0 || isAtOrBelowLowestABRRung(meta.width, meta.height, meta.bps) {
		return variants
	}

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
		if rungW <= 0 || rungH <= 0 || (meta.width > 0 && rungW > meta.width) || (meta.height > 0 && rungH > meta.height) {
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
		variants = append(variants, hls.VideoRendition{
			BandwidthBPS: rung.BitrateBPS,
			Width:        rungW,
			Height:       rungH,
			Codec:        buildTranscodeRFC6381Codecs(meta.vcodec, "", rungW, rungH, meta.bitDepth, false),
			URI: resolveMasterRelativeURI(
				r, asset.AssetID,
				"/"+profile+"/master.m3u8", "/transcode/", true,
				"/"+rungProfile+"/video/main.m3u8", "transcode/"+rungProfile+"/video/main.m3u8",
			),
		})
	}
	return variants
}

func (s *Service) buildTranscodeAudioRenditions(
	ctx context.Context,
	r *http.Request,
	asset AssetMeta,
	tryIndex bool,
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
	if tryIndex && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		if c, err := s.getOrLoadIndex(ctx, asset); err == nil && c != nil && c.index != nil {
			cached = c
		}
	}

	fallbackCodec := inferHybridAudioCodecString(targetAudioCodec)
	renditions := make([]hls.AudioRendition, 0, len(asset.AudioTracks))
	for i, tr := range asset.AudioTracks {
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
				codecStr := fallbackCodec
				if pos < len(cached.audioCodecs) && cached.audioCodecs[pos] != "" {
					codecStr = cached.audioCodecs[pos]
				}
				renditions = append(renditions, makeAudioRendition(
					tr.Title, tr.Language, srcCh, codecStr, isDef,
					resolveAssetSubpathURI(r, asset.AssetID, fmt.Sprintf("remux/audio-%d/main.m3u8", tr.Index)), i+1,
				))
				continue
			}
		}

		outCh := srcCh
		if targetChannels > 0 && outCh > targetChannels {
			outCh = targetChannels
		}
		audioProfile := playback.EncodeAudioProfileToken(targetAudioCodec, outCh, -1)
		renditions = append(renditions, makeAudioRendition(
			tr.Title, tr.Language, outCh, fallbackCodec, isDef,
			resolveAssetSubpathURI(r, asset.AssetID, fmt.Sprintf("hybrid/%s/audio/audio-%d/main.m3u8", audioProfile, tr.Index)), i+1,
		))
	}
	return renditions
}

// --- Codec and transcode profile metadata helpers ---

func normalizeAudioCodecName(codec string) string {
	switch c := strings.ToLower(strings.TrimSpace(codec)); c {
	case "aac", "mp4a":
		return "aac"
	case "ac3", "ac-3":
		return "ac3"
	case "eac3", "ec-3":
		return "eac3"
	default:
		return c
	}
}

var legacyProfileDefaults = [...]struct {
	prefix string
	width  int
	height int
	bps    int64
}{
	{"2160p", 3840, 2160, 20_000_000},
	{"1080p-8m", 1920, 1080, 8_000_000},
	{"1080p", 1920, 1080, 4_000_000},
	{"720p", 1280, 720, 3_000_000},
	{"480p", 854, 480, 1_500_000},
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
	if meta.bps <= 0 || meta.width <= 0 || meta.height <= 0 {
		for _, d := range legacyProfileDefaults {
			if strings.HasPrefix(lower, d.prefix) {
				if meta.bps <= 0 {
					meta.bps = d.bps
				}
				if meta.width <= 0 || meta.height <= 0 {
					meta.width, meta.height = d.width, d.height
				}
				break
			}
		}
	}
	if meta.bps <= 0 {
		meta.bps = estimateBandwidthBPS(asset, asset.DurationMS)
	}
	if meta.width <= 0 || meta.height <= 0 {
		if asset.Video != nil && asset.Video.Width > 0 && asset.Video.Height > 0 {
			meta.width, meta.height = asset.Video.Width, asset.Video.Height
		} else {
			meta.width, meta.height = 1920, 1080
		}
	}
	return meta
}

func isAtOrBelowLowestABRRung(width, height int, bps int64) bool {
	lowest := playback.StandardLadder[len(playback.StandardLadder)-1]
	return bps <= lowest.BitrateBPS || (width > 0 && height > 0 && width <= lowest.Width && height <= lowest.Height)
}

var (
	av1LevelByTier  = [5]string{"04", "05", "08", "12", "13"} // 480p, 720p, 1080p, 4K, >4K
	hevcLevelByTier = [5]string{"L90", "L93", "L120", "L150", "L153"}
	h264LevelByTier = [5]string{"1E", "1F", "28", "33", "34"}
)

func rfc6381ResolutionTier(width, height int) int {
	pixels := int64(width) * int64(height)
	switch {
	case pixels > 4096*2160 || width > 4096 || height > 2160:
		return 4
	case pixels > 1920*1080 || width > 1920 || height > 1080:
		return 3
	case pixels > 0 && pixels <= 854*480 && width <= 854 && height <= 576:
		return 0
	case pixels > 0 && pixels <= 1280*720 && width <= 1280 && height <= 720:
		return 1
	default:
		return 2
	}
}

// buildTranscodeRFC6381Codecs computes an accurate RFC 6381 codec/profile/level
// string for a rendition's actual dimensions, bit depth, and audio codec.
func buildTranscodeRFC6381Codecs(vcodec, acodec string, width, height, bitDepth int, hasAudio bool) string {
	tier := rfc6381ResolutionTier(width, height)
	var vTag string
	switch vcodec {
	case "av1":
		bdStr := "08"
		if bitDepth >= 10 {
			bdStr = "10"
		}
		vTag = fmt.Sprintf("av01.0.%sM.%s", av1LevelByTier[tier], bdStr)
	case "hevc", "h265":
		profileCompat := "1.6"
		if bitDepth >= 10 {
			profileCompat = "2.4"
		}
		vTag = fmt.Sprintf("hvc1.%s.%s.B0", profileCompat, hevcLevelByTier[tier])
	default:
		vTag = "avc1.6400" + h264LevelByTier[tier]
	}
	if !hasAudio {
		return vTag
	}
	return vTag + "," + inferHybridAudioCodecString(acodec)
}

// --- Manifest URI resolution helpers ---

// resolveMasterRelativeURI rewrites the current master.m3u8 request path by
// replacing exactSuffix (or everything after fallbackMarker when the path ends
// in /master.m3u8) with targetRel, preserving any X-Forwarded-Prefix and
// falling back to resolveAssetSubpathURI.
func resolveMasterRelativeURI(r *http.Request, assetID int64, exactSuffix, fallbackMarker string, keepMarker bool, targetRel, fallbackSubpath string) string {
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		var (
			base    string
			matched bool
		)
		if prefix, ok := strings.CutSuffix(p, exactSuffix); ok {
			base, matched = prefix, true
		} else if idx := strings.LastIndex(p, fallbackMarker); idx >= 0 && strings.HasSuffix(p, "/master.m3u8") {
			if keepMarker {
				base = p[:idx+len(fallbackMarker)]
			} else {
				base = p[:idx]
			}
			matched = true
		}
		if matched {
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + targetRel)
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return resolveAssetSubpathURI(r, assetID, fallbackSubpath)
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
