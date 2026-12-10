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

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/mpegts"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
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
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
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

	body, err := mpegts.BuildTSMasterPlaylist(cmaf.MasterPlaylistSpec{
		Video: cmaf.VideoRendition{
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
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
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
	if len(cached.segments) == 0 {
		return ErrInvalidSegment
	}

	q := tsPlaylistQuery(rawQuery)
	body, err := mpegts.BuildTSMediaPlaylist(cached.segments, func(index int) string {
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
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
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
	if segIdx >= len(cached.segments) {
		return ErrInvalidSegment
	}
	segSpec := cached.segments[segIdx]

	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   remuxTSProfileHash,
		Track:         canonicalTrack,
		Index:         segIdx,
	}
	data, err := s.segments.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		var ra io.ReaderAt
		if cached.index.Container == "mkv" && s.clusterCache != nil {
			ra = s.clusterCache.newReaderAt(computeCtx, backend, asset)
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
	return strings.Join(parts, "&")
}
