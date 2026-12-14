package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/mpegts"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	contentTypeMPEGTS   = "video/mp2t"
	remuxTSProfileHash  = "remux-ts"
	remuxTSAudioNoneKey = "none"
)

// ParseTSSegmentIndex parses a "<N>.ts" segment path parameter into a 0-based index.
func ParseTSSegmentIndex(segment string) (int, error) {
	raw, ok := strings.CutSuffix(segment, ".ts")
	if !ok || raw == "" {
		return -1, ErrInvalidSegment
	}
	idx, err := strconv.Atoi(raw)
	if err != nil || idx < 0 {
		return -1, ErrInvalidSegment
	}
	return idx, nil
}

// ServeRemuxTSMaster implements Tier 1 Pure-Go Zero-Transcode MPEG-TS HLS v3
// master.m3u8 generation reusing the precomputed goby.idx.v1 index cache.
func (s *Service) ServeRemuxTSMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, rawQuery string) error {
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}
	if !mpegts.SupportsVideoCodec(cached.index.VideoTrack.Codec) {
		return fmt.Errorf("%w: mpegts video codec %q", cmaf.ErrUnsupported, cached.index.VideoTrack.Codec)
	}

	audioPos, audioTrack := selectDefaultRemuxTSAudioTrack(asset, cached, rawQuery)
	codecs := cached.videoCodec
	if audioPos >= 0 && audioPos < len(cached.audioCodecs) && cached.audioCodecs[audioPos] != "" {
		if codecs != "" {
			codecs += "," + cached.audioCodecs[audioPos]
		} else {
			codecs = cached.audioCodecs[audioPos]
		}
	}

	body, err := mpegts.BuildTSMasterPlaylist(hls.MasterPlaylistSpec{
		Video: hls.VideoRendition{
			BandwidthBPS: estimateBandwidthBPS(asset, cached.index.DurationMS),
			Width:        int(cached.index.VideoTrack.Width),
			Height:       int(cached.index.VideoTrack.Height),
			Codec:        codecs,
			URI:          fmt.Sprintf("%s/main.m3u8", audioTrack),
		},
		Query: tsPlaylistQuery(rawQuery),
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeRemuxTSPlaylist implements Tier 1 Pure-Go Zero-Transcode MPEG-TS HLS v3
// VOD media playlist generation referencing seg/{i}.ts segments.
func (s *Service) ServeRemuxTSPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, audioTrack, rawQuery string) error {
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}
	if !mpegts.SupportsVideoCodec(cached.index.VideoTrack.Codec) {
		return fmt.Errorf("%w: mpegts video codec %q", cmaf.ErrUnsupported, cached.index.VideoTrack.Codec)
	}
	if _, _, err := resolveRemuxTSAudioTrack(cached.index, audioTrack); err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, max(cached.index.DurationMS, asset.DurationMS))
	segments, _ := sliceWindowSegments(cached.segments, win)
	if len(segments) == 0 {
		return ErrInvalidSegment
	}

	q := tsPlaylistQuery(rawQuery)
	body, err := mpegts.BuildTSMediaPlaylist(segments, func(index int) string {
		return appendQuery(fmt.Sprintf("seg/%d.ts", index), q)
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeRemuxTSSegment implements Tier 1 Pure-Go Zero-Transcode MPEG-TS segment
// delivery via segcache.Store with zero FFmpeg execution and zero disk writes.
func (s *Service) ServeRemuxTSSegment(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, audioTrack string, segIdx int) error {
	if segIdx < 0 {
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
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}
	if !mpegts.SupportsVideoCodec(cached.index.VideoTrack.Codec) {
		return fmt.Errorf("%w: mpegts video codec %q", cmaf.ErrUnsupported, cached.index.VideoTrack.Codec)
	}
	audioPos, canonicalTrack, err := resolveRemuxTSAudioTrack(cached.index, audioTrack)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, max(cached.index.DurationMS, asset.DurationMS))
	segments, firstIdx := sliceWindowSegments(cached.segments, win)
	if segIdx >= len(segments) {
		return ErrInvalidSegment
	}
	physicalIdx := firstIdx + segIdx
	segSpec := cached.segments[physicalIdx]

	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   remuxTSProfileHash,
		Track:         canonicalTrack,
		Index:         physicalIdx,
	}
	data, err := s.segments.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		backend, beErr := s.resolveBackend(computeCtx, asset)
		if beErr != nil {
			return nil, beErr
		}
		var ra io.ReaderAt
		if s.blockCache != nil {
			var bcra *BlockCachedReaderAt
			if cached.index.Container == "mkv" {
				bcra = s.newMKVReaderAt(computeCtx, backend, asset)
			} else {
				bcra = s.blockCache.WrapLazyReaderAt(computeCtx, asset.AssetID, asset.MediaRevision, asset.FileSize, backend, asset.RelPath)
			}
			defer func() { _ = bcra.Close() }()
			ra = bcra
		} else {
			rac, _, openErr := backend.OpenReaderAt(computeCtx, asset.RelPath)
			if openErr != nil {
				return nil, mapStorageError(openErr)
			}
			defer func() { _ = rac.Close() }()
			ra = rac
		}

		vTrack, vErr := cached.index.ReadVideoSegment(ra, segSpec)
		if vErr != nil {
			return nil, vErr
		}

		var audioCfg *cmaf.TrackConfig
		var audioTrackPtr *cmaf.SegmentTrack
		if audioPos >= 0 {
			aTrack, aErr := cached.index.ReadAudioSegment(ra, audioPos, segSpec)
			if aErr != nil {
				// Tail segments whose video extends slightly past audio fall back cleanly to video-only.
				if !errors.Is(aErr, cmaf.ErrFallback{Reason: "segment_empty"}) {
					return nil, aErr
				}
			} else {
				cfgCopy := cached.index.AudioTracks[audioPos].Config
				audioCfg = &cfgCopy
				audioTrackPtr = &aTrack
			}
		}

		tsBytes, muxErr := mpegts.BuildSegment(cached.index.VideoTrack, &vTrack, audioCfg, audioTrackPtr)
		if muxErr != nil {
			if errors.Is(muxErr, mpegts.ErrUnsupported) {
				return nil, fmt.Errorf("%w: %v", cmaf.ErrUnsupported, muxErr)
			}
			return nil, muxErr
		}
		return tsBytes, nil
	})
	if err != nil {
		return err
	}

	writeBytesResponse(w, r, contentTypeMPEGTS, cacheControlImmutable, data)
	return nil
}

func resolveRemuxTSAudioTrack(idx *cmaf.MultiAudioIndex, track string) (audioPos int, canonical string, err error) {
	if track == remuxTSAudioNoneKey {
		return -1, remuxTSAudioNoneKey, nil
	}
	raw, ok := strings.CutPrefix(track, "audio-")
	if !ok || raw == "" {
		return -1, "", ErrTrackNotFound
	}
	n, parseErr := strconv.Atoi(raw)
	if parseErr != nil || n < 0 {
		return -1, "", ErrTrackNotFound
	}
	for pos, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex == n {
			if !tr.CMAFMuxable || !mpegts.SupportsAudioCodec(tr.Config.Codec) {
				return -1, "", fmt.Errorf("%w: mpegts audio codec %q", cmaf.ErrUnsupported, tr.Config.Codec)
			}
			return pos, fmt.Sprintf("audio-%d", tr.ContainerTrackIndex), nil
		}
	}
	if n < len(idx.AudioTracks) {
		tr := idx.AudioTracks[n]
		if !tr.CMAFMuxable || !mpegts.SupportsAudioCodec(tr.Config.Codec) {
			return -1, "", fmt.Errorf("%w: mpegts audio codec %q", cmaf.ErrUnsupported, tr.Config.Codec)
		}
		return n, fmt.Sprintf("audio-%d", tr.ContainerTrackIndex), nil
	}
	return -1, "", ErrTrackNotFound
}

func selectDefaultRemuxTSAudioTrack(asset AssetMeta, cached *cachedMediaIndex, rawQuery string) (audioPos int, track string) {
	if rawQuery != "" {
		if q, err := url.ParseQuery(rawQuery); err == nil {
			if explicit := strings.TrimSpace(q.Get("audio_track")); explicit != "" {
				if pos, canon, resolveErr := resolveRemuxTSAudioTrack(cached.index, explicit); resolveErr == nil {
					return pos, canon
				}
			}
			for _, k := range []string{"AudioStreamIndex", "audio_stream_index"} {
				if rawIdx := strings.TrimSpace(q.Get(k)); rawIdx != "" {
					if idxNum, parseErr := strconv.Atoi(rawIdx); parseErr == nil && idxNum >= 0 {
						if pos, canon, resolveErr := resolveRemuxTSAudioTrack(cached.index, fmt.Sprintf("audio-%d", idxNum)); resolveErr == nil {
							return pos, canon
						}
					}
				}
			}
		}
	}

	audioMetaByIdx := indexAudioMeta(asset.AudioTracks)
	firstSupportedPos := -1
	for pos, tr := range cached.index.AudioTracks {
		if !tr.CMAFMuxable || !mpegts.SupportsAudioCodec(tr.Config.Codec) {
			continue
		}
		if firstSupportedPos < 0 {
			firstSupportedPos = pos
		}
		if meta, ok := audioMetaByIdx[tr.ContainerTrackIndex]; ok && meta.IsDefault {
			return pos, fmt.Sprintf("audio-%d", tr.ContainerTrackIndex)
		}
	}
	if firstSupportedPos >= 0 {
		tr := cached.index.AudioTracks[firstSupportedPos]
		return firstSupportedPos, fmt.Sprintf("audio-%d", tr.ContainerTrackIndex)
	}
	return -1, remuxTSAudioNoneKey
}

func tsPlaylistQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	var parts []string
	if tok := ticket.ExtractQueryParam(rawQuery, ticket.QueryParam); tok != "" {
		parts = append(parts, ticket.QueryParam+"="+tok)
	}
	if msID := ticket.ExtractQueryParam(rawQuery, "MediaSourceId"); msID != "" {
		parts = append(parts, "MediaSourceId="+msID)
	}
	if apiKey := ticket.ExtractQueryParam(rawQuery, "api_key"); apiKey != "" {
		parts = append(parts, "api_key="+apiKey)
	}
	if audioProf := ticket.ExtractQueryParam(rawQuery, "audio_profile"); audioProf != "" {
		parts = append(parts, "audio_profile="+audioProf)
	}
	return strings.Join(parts, "&")
}

// --- Tier 2 Demuxed Hybrid MPEG-TS & Tier 3 Transcode MPEG-TS (Pure-Go final muxing) ---

// ServeHybridTSMaster emits an HLS v3 MPEG-TS master playlist for legacy TS-only
// TVs on Tier 2 Demuxed Hybrid (Pure-Go source video + transcoded CMAF audio
// muxed to MPEG-TS in pure Go while sharing CMAF segcache entries).
func (s *Service) ServeHybridTSMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}
	if !mpegts.SupportsVideoCodec(cached.index.VideoTrack.Codec) {
		return fmt.Errorf("%w: mpegts video codec %q", cmaf.ErrUnsupported, cached.index.VideoTrack.Codec)
	}

	audioTrack := selectHybridTSAudioTrack(asset, profile, rawQuery)
	codecs := cached.videoCodec
	if audioTrack != remuxTSAudioNoneKey {
		aCodec := inferHybridAudioCodecString(profile)
		if spec, ok := s.LookupTranscodeSpec(profile); ok && spec.AudioCodec != "" {
			aCodec = inferHybridAudioCodecString(spec.AudioCodec)
		}
		if codecs != "" {
			codecs += "," + aCodec
		} else {
			codecs = aCodec
		}
	}

	body, err := mpegts.BuildTSMasterPlaylist(hls.MasterPlaylistSpec{
		Video: hls.VideoRendition{
			BandwidthBPS: estimateBandwidthBPS(asset, cached.index.DurationMS),
			Width:        int(cached.index.VideoTrack.Width),
			Height:       int(cached.index.VideoTrack.Height),
			Codec:        codecs,
			URI:          fmt.Sprintf("%s/main.m3u8", audioTrack),
		},
		Query: tsPlaylistQuery(rawQuery),
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeHybridTSPlaylist emits an HLS v3 MPEG-TS VOD playlist for Tier 2 Hybrid
// aligned to natural-GOP segments within the active playback window.
func (s *Service) ServeHybridTSPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, audioTrack, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	if audioTrack != remuxTSAudioNoneKey {
		if _, _, err := parseHybridAudioTrack(audioTrack); err != nil {
			return err
		}
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}
	win := resolveMediaWindow(ctx, nil, max(cached.index.DurationMS, asset.DurationMS))
	segments, _ := sliceWindowSegments(cached.segments, win)
	if len(segments) == 0 {
		return ErrInvalidSegment
	}

	q := tsPlaylistQuery(rawQuery)
	body, err := mpegts.BuildTSMediaPlaylist(segments, func(index int) string {
		return appendQuery(fmt.Sprintf("seg/%d.ts", index), q)
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeHybridTSSegment muxes Pure-Go Tier 1 source video with Tier 2 transcoded
// CMAF audio (fetched from shared segcache / TranscodeProvider) into a 188-byte
// MPEG-TS segment in pure Go.
func (s *Service) ServeHybridTSSegment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	profile, audioTrack string,
	segIdx int,
) error {
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		return err
	}
	if segIdx < 0 {
		return ErrInvalidSegment
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}
	if !mpegts.SupportsVideoCodec(cached.index.VideoTrack.Codec) {
		return fmt.Errorf("%w: mpegts video codec %q", cmaf.ErrUnsupported, cached.index.VideoTrack.Codec)
	}
	win := resolveMediaWindow(ctx, &claims, max(cached.index.DurationMS, asset.DurationMS))
	segments, firstIdx := sliceWindowSegments(cached.segments, win)
	if segIdx >= len(segments) {
		return ErrInvalidSegment
	}
	physicalIdx := firstIdx + segIdx
	segSpec := cached.segments[physicalIdx]

	audioIdx := -1
	canonicalAudio := remuxTSAudioNoneKey
	if audioTrack != remuxTSAudioNoneKey {
		var parseErr error
		audioIdx, canonicalAudio, parseErr = parseHybridAudioTrack(audioTrack)
		if parseErr != nil {
			return parseErr
		}
	}

	tsKey := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   "ts-" + profile,
		Track:         canonicalAudio,
		Index:         physicalIdx,
	}
	data, err := s.segments.GetOrCompute(ctx, tsKey, func(computeCtx context.Context) ([]byte, error) {
		backend, beErr := s.resolveBackend(computeCtx, asset)
		if beErr != nil {
			return nil, beErr
		}
		var ra io.ReaderAt
		if s.blockCache != nil {
			var bcra *BlockCachedReaderAt
			if cached.index.Container == "mkv" {
				bcra = s.newMKVReaderAt(computeCtx, backend, asset)
			} else {
				bcra = s.blockCache.WrapLazyReaderAt(computeCtx, asset.AssetID, asset.MediaRevision, asset.FileSize, backend, asset.RelPath)
			}
			defer func() { _ = bcra.Close() }()
			ra = bcra
		} else {
			rac, _, openErr := backend.OpenReaderAt(computeCtx, asset.RelPath)
			if openErr != nil {
				return nil, mapStorageError(openErr)
			}
			defer func() { _ = rac.Close() }()
			ra = rac
		}
		vTrack, vErr := cached.index.ReadVideoSegment(ra, segSpec)
		if vErr != nil {
			return nil, vErr
		}

		var (
			audioCfgPtr   *cmaf.TrackConfig
			audioTrackPtr *cmaf.SegmentTrack
		)
		if audioIdx >= 0 {
			aInit, aSeg, aErr := s.fetchHybridAudioCMAFPair(computeCtx, claims, asset, backend, cached, profile, canonicalAudio, audioIdx, physicalIdx, segSpec)
			if aErr != nil {
				return nil, aErr
			}
			aCfg, aTrk, exErr := mpegts.ExtractFMP4Track(aInit, aSeg)
			if exErr != nil {
				return nil, exErr
			}
			audioCfgPtr = &aCfg
			audioTrackPtr = &aTrk
		}

		tsBytes, muxErr := mpegts.BuildSegment(cached.index.VideoTrack, &vTrack, audioCfgPtr, audioTrackPtr)
		if muxErr != nil {
			if errors.Is(muxErr, mpegts.ErrUnsupported) {
				return nil, fmt.Errorf("%w: %v", cmaf.ErrUnsupported, muxErr)
			}
			return nil, muxErr
		}
		return tsBytes, nil
	})
	if err != nil {
		return err
	}
	writeBytesResponse(w, r, contentTypeMPEGTS, cacheControlImmutable, data)
	return nil
}

// ServeTranscodeTSMaster emits an HLS v3 MPEG-TS master playlist for legacy
// TS-only TVs on Tier 3 Windowed Deterministic Transcode.
func (s *Service) ServeTranscodeTSMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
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

	meta := resolveTranscodeMasterMeta(s, profile, asset)
	if !mpegts.SupportsVideoCodec(cmaf.Codec(meta.vcodec)) {
		return fmt.Errorf("%w: mpegts video codec %q", cmaf.ErrUnsupported, meta.vcodec)
	}
	audioTrack := selectHybridTSAudioTrack(asset, profile, rawQuery)
	codecs := buildTranscodeRFC6381Codecs(meta.vcodec, "aac", meta.width, meta.height, meta.bitDepth, audioTrack != remuxTSAudioNoneKey)

	body, err := mpegts.BuildTSMasterPlaylist(hls.MasterPlaylistSpec{
		Video: hls.VideoRendition{
			BandwidthBPS: meta.bps,
			Width:        meta.width,
			Height:       meta.height,
			Codec:        codecs,
			URI:          fmt.Sprintf("%s/main.m3u8", audioTrack),
		},
		Query: tsPlaylistQuery(rawQuery),
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeTranscodeTSPlaylist emits a fixed-grid HLS v3 MPEG-TS VOD playlist for
// Tier 3 Windowed Transcode honoring any active [SegmentStartMS, SegmentEndMS) window.
func (s *Service) ServeTranscodeTSPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, audioTrack, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	if audioTrack != remuxTSAudioNoneKey {
		if _, _, err := parseHybridAudioTrack(audioTrack); err != nil {
			return err
		}
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	segments, err := hls.FixedGridSegments(win.durationMS, s.gridMS)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}

	q := tsPlaylistQuery(rawQuery)
	body, err := mpegts.BuildTSMediaPlaylist(segments, func(index int) string {
		return appendQuery(fmt.Sprintf("seg/%d.ts", index), q)
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeTranscodeTSSegment fetches the decoupled video-only Tier 3 CMAF segment
// and companion audio CMAF segment from shared segcache / TranscodeProvider and
// muxes them in pure Go into a 188-byte MPEG-TS segment for legacy TS-only TVs.
func (s *Service) ServeTranscodeTSSegment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	profile, audioTrack string,
	segIdx int,
) error {
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		return err
	}
	if segIdx < 0 {
		return ErrInvalidSegment
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, &claims, asset.DurationMS)
	relStartMS, durMS, err := s.gridSlotBounds(win.durationMS, segIdx)
	if err != nil {
		return err
	}
	startMS := win.startMS + relStartMS

	audioIdx := -1
	canonicalAudio := remuxTSAudioNoneKey
	if audioTrack != remuxTSAudioNoneKey {
		var parseErr error
		audioIdx, canonicalAudio, parseErr = parseHybridAudioTrack(audioTrack)
		if parseErr != nil {
			return parseErr
		}
	}

	audioProfile := playback.EncodeAudioProfileToken("aac", 2, -1)
	if r != nil && r.URL != nil {
		if rawAP := strings.TrimSpace(ticket.ExtractQueryParam(r.URL.RawQuery, "audio_profile")); rawAP != "" {
			if apSpec, ok := playback.DecodeProfileToken(rawAP); ok && apSpec.AudioCodec != "" {
				audioProfile = playback.EncodeAudioProfileToken(apSpec.AudioCodec, apSpec.AudioChannels, -1)
			}
		}
	}

	tsKey := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   "ts-" + profile,
		Track:         windowScopedTrack(canonicalAudio, win),
		Index:         segIdx,
	}
	data, err := s.segments.GetOrCompute(ctx, tsKey, func(computeCtx context.Context) ([]byte, error) {
		backend, beErr := s.resolveBackend(computeCtx, asset)
		if beErr != nil {
			return nil, beErr
		}
		vInit, vSeg, vErr := s.fetchTranscodeVideoCMAFPair(computeCtx, claims, asset, backend, profile, win, segIdx, startMS, durMS)
		if vErr != nil {
			return nil, vErr
		}
		vCfg, vTrk, exErr := mpegts.ExtractFMP4Track(vInit, vSeg)
		if exErr != nil {
			return nil, exErr
		}

		var (
			audioCfgPtr   *cmaf.TrackConfig
			audioTrackPtr *cmaf.SegmentTrack
		)
		if audioIdx >= 0 {
			aInit, aSeg, aErr := s.fetchFixedGridAudioCMAFPair(computeCtx, claims, asset, backend, audioProfile, canonicalAudio, audioIdx, win, segIdx, startMS, durMS)
			if aErr != nil {
				return nil, aErr
			}
			aCfg, aTrk, aExErr := mpegts.ExtractFMP4Track(aInit, aSeg)
			if aExErr != nil {
				return nil, aExErr
			}
			audioCfgPtr = &aCfg
			audioTrackPtr = &aTrk
		}

		tsBytes, muxErr := mpegts.BuildSegment(&vCfg, &vTrk, audioCfgPtr, audioTrackPtr)
		if muxErr != nil {
			if errors.Is(muxErr, mpegts.ErrUnsupported) {
				return nil, fmt.Errorf("%w: %v", cmaf.ErrUnsupported, muxErr)
			}
			return nil, muxErr
		}
		return tsBytes, nil
	})
	if err != nil {
		return err
	}
	writeBytesResponse(w, r, contentTypeMPEGTS, cacheControlImmutable, data)
	return nil
}

func (s *Service) fetchHybridAudioCMAFPair(
	ctx context.Context,
	claims ticket.Claims,
	asset AssetMeta,
	backend storage.Backend,
	cached *cachedMediaIndex,
	profile, canonicalAudio string,
	audioIdx, physicalIdx int,
	segSpec cmaf.SegmentSpec,
) (initBytes, segBytes []byte, err error) {
	fetchOne := func(idx int, stMS, dMS int64) ([]byte, error) {
		key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   profile,
			Track:         canonicalAudio,
			Index:         idx,
		}
		return s.getOrEnsureTranscodedSegment(ctx, key, func(computeCtx context.Context) ([]byte, error) {
			if s.transcoder == nil {
				return nil, ErrNoTranscoder
			}
			var specPtr *TranscodeSpec
			if spec, ok := s.LookupTranscodeSpec(profile); ok {
				specCopy := spec
				specPtr = &specCopy
			}
			req := TranscodeRequest{
				Mode:            TranscodeModeAudioCMAF,
				Asset:           asset,
				Backend:         backend,
				Claims:          claims,
				ProfileHash:     profile,
				Track:           canonicalAudio,
				AudioTrackIdx:   audioIdx,
				SegmentIndex:    idx,
				GridMS:          s.gridMS,
				StartMS:         stMS,
				DurationMS:      dMS,
				Spec:            specPtr,
				SegmentSchedule: cached.segments,
			}
			if isCMAFIndexableContainer(asset.Container, asset.RelPath) {
				s.attachDemuxWindowReader(&req, cached, asset, backend, false, audioIdx, false)
			}
			return s.transcoder.EnsureSegment(computeCtx, req)
		})
	}
	segBytes, err = fetchOne(physicalIdx, segSpec.StartMS, segSpec.DurationMS())
	if err != nil {
		return nil, nil, err
	}
	initBytes, err = fetchOne(-1, 0, 0)
	if err != nil {
		return nil, nil, err
	}
	return initBytes, segBytes, nil
}

func (s *Service) fetchTranscodeVideoCMAFPair(
	ctx context.Context,
	claims ticket.Claims,
	asset AssetMeta,
	backend storage.Backend,
	profile string,
	win mediaWindow,
	segIdx int,
	startMS, durMS int64,
) (initBytes, segBytes []byte, err error) {
	trackKey := windowScopedTrack("video", win)
	fetchOne := func(idx int, stMS, dMS int64) ([]byte, error) {
		key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   profile,
			Track:         trackKey,
			Index:         idx,
		}
		return s.getOrEnsureTranscodedSegment(ctx, key, func(computeCtx context.Context) ([]byte, error) {
			if s.transcoder == nil {
				return nil, ErrNoTranscoder
			}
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
				SegmentIndex:  idx,
				GridMS:        s.gridMS,
				StartMS:       stMS,
				DurationMS:    dMS,
				Spec:          specPtr,
			}
			needsEmbeddedSub := specPtr != nil && specPtr.BurnSubtitleIdx >= 0 && !isExternalSubtitleIndex(asset, specPtr.BurnSubtitleIdx)
			if isCMAFIndexableContainer(asset.Container, asset.RelPath) && (!needsEmbeddedSub || isMKVContainer(asset.Container, asset.RelPath)) {
				if cached, idxErr := s.getOrLoadIndex(computeCtx, asset); idxErr == nil && cached.index.VideoTrack != nil && len(cached.segments) > 0 {
					s.attachDemuxWindowReader(&req, cached, asset, backend, true, -1, needsEmbeddedSub)
				}
			}
			return s.transcoder.EnsureSegment(computeCtx, req)
		})
	}
	segBytes, err = fetchOne(segIdx, startMS, durMS)
	if err != nil {
		return nil, nil, err
	}
	initBytes, err = fetchOne(-1, win.startMS, 0)
	if err != nil {
		return nil, nil, err
	}
	return initBytes, segBytes, nil
}

func (s *Service) fetchFixedGridAudioCMAFPair(
	ctx context.Context,
	claims ticket.Claims,
	asset AssetMeta,
	backend storage.Backend,
	audioProfile, canonicalAudio string,
	audioIdx int,
	win mediaWindow,
	segIdx int,
	startMS, durMS int64,
) (initBytes, segBytes []byte, err error) {
	trackKey := windowScopedTrack(canonicalAudio, win)
	fetchOne := func(idx int, stMS, dMS int64) ([]byte, error) {
		key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   audioProfile,
			Track:         trackKey,
			Index:         idx,
		}
		return s.getOrEnsureTranscodedSegment(ctx, key, func(computeCtx context.Context) ([]byte, error) {
			if s.transcoder == nil {
				return nil, ErrNoTranscoder
			}
			var specPtr *TranscodeSpec
			if spec, ok := s.LookupTranscodeSpec(audioProfile); ok {
				specCopy := spec
				specPtr = &specCopy
			}
			req := TranscodeRequest{
				Mode:          TranscodeModeAudioCMAF,
				Asset:         asset,
				Backend:       backend,
				Claims:        claims,
				ProfileHash:   audioProfile,
				Track:         trackKey,
				AudioTrackIdx: audioIdx,
				SegmentIndex:  idx,
				GridMS:        s.gridMS,
				StartMS:       stMS,
				DurationMS:    dMS,
				Spec:          specPtr,
			}
			return s.transcoder.EnsureSegment(computeCtx, req)
		})
	}
	segBytes, err = fetchOne(segIdx, startMS, durMS)
	if err != nil {
		return nil, nil, err
	}
	initBytes, err = fetchOne(-1, win.startMS, 0)
	if err != nil {
		return nil, nil, err
	}
	return initBytes, segBytes, nil
}

func selectHybridTSAudioTrack(asset AssetMeta, profile, rawQuery string) string {
	if rawQuery != "" {
		if q, err := url.ParseQuery(rawQuery); err == nil {
			if explicit := strings.TrimSpace(q.Get("audio_track")); explicit != "" {
				if explicit == remuxTSAudioNoneKey {
					return remuxTSAudioNoneKey
				}
				if _, canon, err := parseHybridAudioTrack(explicit); err == nil {
					return canon
				}
			}
			if rawAP := strings.TrimSpace(q.Get("audio_profile")); rawAP != "" {
				if apSpec, ok := playback.DecodeProfileToken(rawAP); ok && apSpec.SelectedAudioIdx >= 0 {
					return fmt.Sprintf("audio-%d", apSpec.SelectedAudioIdx)
				}
			}
			for _, k := range []string{"AudioStreamIndex", "audio_stream_index"} {
				if rawIdx := strings.TrimSpace(q.Get(k)); rawIdx != "" {
					if idxNum, parseErr := strconv.Atoi(rawIdx); parseErr == nil && idxNum >= 0 {
						return fmt.Sprintf("audio-%d", idxNum)
					}
				}
			}
		}
	}
	if spec, ok := playback.DecodeProfileToken(strings.TrimSpace(profile)); ok && spec.SelectedAudioIdx >= 0 {
		return fmt.Sprintf("audio-%d", spec.SelectedAudioIdx)
	}
	if defIdx := defaultAudioTrackIndex(asset); defIdx >= 0 {
		return fmt.Sprintf("audio-%d", defIdx)
	}
	return remuxTSAudioNoneKey
}
