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
	"github.com/moooyo/goby/internal/kernel/hwspec"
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
		Subtitles: s.buildMasterSubtitleRenditions(r, asset, -1),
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
	asset, cached, video, err := s.loadRemuxVideoSource(ctx, assetID)
	if err != nil {
		return err
	}
	video.URI = s.resolveMasterRelativeURI(
		r, assetID,
		"/hybrid/"+profile+"/master.m3u8", "/hybrid/", false,
		"/remux/video/main.m3u8", "remux/video/main.m3u8",
	)
	return writeMasterPlaylist(w, r, hls.MasterPlaylistSpec{
		Video:     video,
		Audio:     s.buildHybridAudioRenditions(r, asset, cached, profile),
		Subtitles: s.buildMasterSubtitleRenditions(r, asset, -1),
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
		track := playback.AudioTrackSpec{Index: audio.SelectedAudioIdx, Tier: playback.TierWindowTranscode, ProfileHash: profile}
		uri := s.resolveAssetSubpathURI(r, assetID, audioTrackSubpath(track)+"/main.m3u8")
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
		Variants:  s.buildTranscodeABRVariants(r, asset, profile, meta),
		Audio:     s.buildTranscodeAudioRenditions(ctx, r, asset, !win.active, meta, rawQuery),
		Subtitles: s.buildMasterSubtitleRenditions(r, asset, meta.burnSubtitleIdx),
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
	segSuffix := ".m4s"
	if tq != "" {
		segSuffix = ".m4s?" + tq
	}
	body, err := hls.BuildNaturalGOPPlaylist(hls.NaturalGOPPlaylistSpec{
		InitURI:          appendQuery("init.mp4", tq),
		StartMS:          startMS,
		Segments:         segments,
		SegmentURIPrefix: "seg/",
		SegmentURISuffix: segSuffix,
	})
	return writeHLSPlaylist(w, r, body, err)
}

func (s *Service) writeFixedGridPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, asset AssetMeta, startMS int64, tq string) error {
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	segSuffix := ".m4s"
	if tq != "" {
		segSuffix = ".m4s?" + tq
	}
	body, err := hls.BuildFixedGridPlaylist(hls.FixedGridPlaylistSpec{
		DurationMS:       win.durationMS,
		GridMS:           s.gridMS,
		StartMS:          startMS,
		InitURI:          appendQuery("init.mp4", tq),
		SegmentURIPrefix: "seg/",
		SegmentURISuffix: segSuffix,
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

func (s *Service) buildHybridAudioRenditions(r *http.Request, asset AssetMeta, cached *cachedMediaIndex, profile string) []hls.AudioRendition {
	if len(asset.AudioTracks) == 0 {
		return nil
	}
	targetCodec := "aac"
	if strings.Contains(strings.ToLower(profile), "opus") {
		targetCodec = "opus"
	}
	channelCap := 2
	selected := -1
	if audio, ok := playback.DecodeAudioProfileToken(profile); ok {
		if audio.AudioCodec != "" {
			targetCodec = hwspec.NormalizeCodec(audio.AudioCodec)
		}
		if audio.AudioChannels > 0 {
			channelCap = audio.AudioChannels
		}
		selected = audio.SelectedAudioIdx
	} else if spec, ok := playback.DecodeProfileToken(profile); ok {
		if spec.AudioCodec != "" {
			targetCodec = hwspec.NormalizeCodec(spec.AudioCodec)
		}
		if spec.AudioChannels > 0 {
			channelCap = spec.AudioChannels
		}
		selected = spec.SelectedAudioIdx
	}

	transcodeCodecStr := playback.RFC6381AudioCodec(targetCodec)
	out := make([]hls.AudioRendition, 0, len(asset.AudioTracks))
	for i, tr := range asset.AudioTracks {
		trackCh := tr.Channels
		if trackCh <= 0 {
			trackCh = 2
		}
		isDefault := tr.Index == selected || (selected < 0 && tr.IsDefault)

		// Route copy-compatible tracks directly to Tier-1 remux (zero transcode,
		// native channel count preserved).
		if cached != nil && hwspec.NormalizeCodec(tr.Codec) == targetCodec && trackCh <= channelCap {
			if pos := findAudioTrackPos(cached.index, tr.Index); pos >= 0 {
				copyCodec := playback.RFC6381AudioCodec(tr.Codec)
				if pos < len(cached.audioCodecs) && cached.audioCodecs[pos] != "" {
					copyCodec = cached.audioCodecs[pos]
				}
				remuxRel := fmt.Sprintf("remux/audio-%d/main.m3u8", tr.Index)
				uri := s.resolveMasterRelativeURI(
					r, asset.AssetID,
					"/hybrid/"+profile+"/master.m3u8", "/hybrid/", false,
					"/"+remuxRel, remuxRel,
				)
				out = append(out, makeAudioRendition(tr.Title, tr.Language, trackCh, copyCodec, isDefault, uri, i+1))
				continue
			}
		}

		// Transcode track: preserve its own channel count capped at channelCap
		// (never upmix 2.0 commentary to 6 channels). When the track's channel
		// count differs from the master profile's channel cap, emit a per-track
		// compact audio profile token so the worker encodes at outCh.
		outCh := min(trackCh, channelCap)
		uri := fmt.Sprintf("audio/audio-%d/main.m3u8", tr.Index)
		if outCh != channelCap {
			trackProfile := playback.EncodeAudioProfileToken(targetCodec, outCh, tr.Index)
			hybridRel := fmt.Sprintf("hybrid/%s/audio/audio-%d/main.m3u8", trackProfile, tr.Index)
			uri = s.resolveMasterRelativeURI(
				r, asset.AssetID,
				"/hybrid/"+profile+"/master.m3u8", "/hybrid/", false,
				"/"+hybridRel, hybridRel,
			)
		}
		out = append(out, makeAudioRendition(tr.Title, tr.Language, outCh, transcodeCodecStr, isDefault, uri, i+1))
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

func (s *Service) buildTranscodeABRVariants(r *http.Request, asset AssetMeta, profile string, meta transcodeMasterMeta) []hls.VideoRendition {
	source := playback.VideoStream{Width: meta.width, Height: meta.height}
	if asset.Video != nil && asset.Video.Width > 0 && asset.Video.Height > 0 {
		source.Width, source.Height = asset.Video.Width, asset.Video.Height
	}
	plan := playback.MediaPlan{
		Tier: playback.TierWindowTranscode, ProfileHash: profile,
		TargetVideoCodec: meta.vcodec, TargetBitDepth: meta.bitDepth, ToneMapSDR: meta.toneMapSDR,
		TargetWidth: meta.width, TargetHeight: meta.height, TargetBitrateBPS: meta.bps,
	}
	if meta.burnSubtitleIdx >= 0 {
		plan.SubtitleDelivery = playback.SubtitleBurnIn
	}
	specs := playback.BuildVideoVariantLadder(playback.AssetDescriptor{Video: &source}, plan)
	variants := make([]hls.VideoRendition, 0, len(specs))
	for i, spec := range specs {
		uri := "video/main.m3u8"
		if i > 0 {
			uri = s.resolveMasterRelativeURI(r, asset.AssetID, "/"+profile+"/master.m3u8", "/transcode/", true,
				"/"+spec.ProfileHash+"/video/main.m3u8", "transcode/"+spec.ProfileHash+"/video/main.m3u8")
		}
		variants = append(variants, hls.VideoRendition{
			BandwidthBPS: spec.BitrateBPS, Width: spec.Width, Height: spec.Height, Codec: spec.Codec, URI: uri,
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

	claims, _ := requestClaimsFromContext(ctx)
	targetAudioCodec, targetChannels, selectedAudioIdx := meta.acodec, meta.audioChannels, meta.selectedAudioIdx
	audioProfile := claims.AudioProfile
	if audioProfile == "" {
		audioProfile = ticket.ExtractQueryParam(rawQuery, "audio_profile")
	}
	if audio, ok := playback.DecodeAudioProfileToken(audioProfile); ok {
		targetAudioCodec, selectedAudioIdx = audio.AudioCodec, audio.SelectedAudioIdx
		if audio.AudioChannels > 0 {
			targetChannels = audio.AudioChannels
		}
	}
	isCopyEligible := func(index int, codec string, channels int) bool {
		primary := index == selectedAudioIdx
		if primary && claims.AudioMode == string(playback.TrackActionTranscode) {
			return false
		}
		if primary && claims.AudioMode == string(playback.TrackActionCopy) {
			return true
		}
		if targetAudioCodec != "copy" && hwspec.NormalizeCodec(codec) != targetAudioCodec {
			return false
		}
		if targetChannels > 0 && channels > targetChannels {
			return false
		}
		return true
	}

	hasCopyEligible := false
	for _, tr := range asset.AudioTracks {
		if isCopyEligible(tr.Index, tr.Codec, tr.Channels) {
			hasCopyEligible = true
			break
		}
	}

	var cached *cachedMediaIndex
	if tryIndex && hasCopyEligible && claims.AudioMode != ticket.AudioModeEncodeAll && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		cached, _ = s.getOrLoadIndex(ctx, asset)
	}
	streams := make([]playback.AudioStream, 0, len(asset.AudioTracks))
	for _, tr := range asset.AudioTracks {
		streams = append(streams, playback.AudioStream{
			Index: tr.Index, Codec: tr.Codec, Channels: tr.Channels,
			Language: tr.Language, Title: tr.Title, IsDefault: tr.IsDefault,
		})
	}
	encodeCodec := targetAudioCodec
	if encodeCodec == "copy" {
		encodeCodec = ""
	}
	tracks := playback.BuildWindowAudioTracks(streams, selectedAudioIdx, encodeCodec, targetChannels, func(st playback.AudioStream) string {
		if cached == nil || !isCopyEligible(st.Index, st.Codec, st.Channels) {
			return ""
		}
		pos := findAudioTrackPos(cached.index, st.Index)
		if pos < 0 {
			return ""
		}
		if pos < len(cached.audioCodecs) && cached.audioCodecs[pos] != "" {
			return cached.audioCodecs[pos]
		}
		return playback.RFC6381AudioCodec(st.Codec)
	})
	renditions := make([]hls.AudioRendition, 0, len(tracks))
	for i, tr := range tracks {
		renditions = append(renditions, makeAudioRendition(tr.Title, tr.Language, tr.Channels, tr.Codec, tr.IsDefault,
			s.resolveAssetSubpathURI(r, asset.AssetID, audioTrackSubpath(tr)+"/main.m3u8"), i+1))
	}
	return renditions
}

// --- Codec and transcode profile metadata helpers ---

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

// --- Manifest URI resolution helpers ---

// resolveMasterRelativeURI rewrites the current master.m3u8 request path by
// replacing exactSuffix (or everything after fallbackMarker when the path ends
// in /master.m3u8) with targetRel, preserving any trusted X-Forwarded-Prefix
// and falling back to resolveAssetSubpathURI.
func (s *Service) resolveMasterRelativeURI(r *http.Request, assetID int64, exactSuffix, fallbackMarker string, keepMarker bool, targetRel, fallbackSubpath string) string {
	return resolveMasterRelativeURIWithPrefix(r, s.forwardedPrefix(r), assetID, exactSuffix, fallbackMarker, keepMarker, targetRel, fallbackSubpath)
}

func resolveMasterRelativeURIWithPrefix(r *http.Request, fwdPrefix string, assetID int64, exactSuffix, fallbackMarker string, keepMarker bool, targetRel, fallbackSubpath string) string {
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
			if fwdPrefix != "" && base != fwdPrefix && !strings.HasPrefix(base, fwdPrefix+"/") {
				base = fwdPrefix + base
			}
			candidate := path.Clean(base + targetRel)
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return resolveAssetSubpathURIWithPrefix(r, fwdPrefix, assetID, fallbackSubpath)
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
