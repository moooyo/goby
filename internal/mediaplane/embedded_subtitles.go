package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// ExtractEmbeddedSubtitle extracts an embedded text subtitle track directly from
// an MKV asset's clusters in pure Go (backed by the MKV cluster LRU cache and
// segcache.Store) without spawning FFmpeg. Returns ErrTrackNotFound when the
// asset is not MKV or the requested stream is not an extractable text subtitle.
func (s *Service) ExtractEmbeddedSubtitle(
	ctx context.Context,
	assetID int64,
	streamIndex int,
	format string,
) (data []byte, canonicalFormat string, err error) {
	if streamIndex < 0 {
		return nil, "", ErrInvalidRequest
	}
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return nil, "", err
	}
	if !isMKVContainer(asset.Container, asset.RelPath) {
		return nil, "", ErrTrackNotFound
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) {
			return nil, "", ErrTrackNotFound
		}
		return nil, "", err
	}

	var (
		subTrack cmaf.SubtitleTrack
		found    bool
	)
	for _, st := range cached.index.SubtitleTracks {
		if st.ContainerTrackIndex == streamIndex {
			subTrack = st
			found = true
			break
		}
	}
	if !found || !subTrack.IsText() {
		return nil, "", ErrTrackNotFound
	}

	outFmt := canonicalSubtitleOutputFormat(format)
	if outFmt == "" {
		outFmt = canonicalSubtitleOutputFormat(subTrack.NormalizedCodec())
	}
	switch outFmt {
	case "vtt", "srt", "ass", "ssa":
	default:
		return nil, "", fmt.Errorf("%w: unsupported subtitle format %q", ErrInvalidRequest, format)
	}

	compute := func(computeCtx context.Context) ([]byte, error) {
		backend, beErr := s.resolveBackend(computeCtx, asset)
		if beErr != nil {
			return nil, beErr
		}
		var ra io.ReaderAt
		if !isLocalPOSIXBackend(backend) {
			if bcra := s.newMKVReaderAt(computeCtx, backend, asset); bcra != nil {
				defer func() { _ = bcra.Close() }()
				ra = bcra
			}
		}
		if ra == nil {
			rac, _, openErr := backend.OpenReaderAt(computeCtx, asset.RelPath)
			if openErr != nil {
				return nil, mapStorageError(openErr)
			}
			defer func() { _ = rac.Close() }()
			ra = rac
		}
		cues, extractErr := cmaf.ExtractMKVTextSubtitles(ra, cached.index, subTrack.TrackNumber, 0, 0)
		if extractErr != nil {
			if errors.Is(extractErr, cmaf.ErrUnsupported) {
				return nil, ErrTrackNotFound
			}
			return nil, extractErr
		}
		switch outFmt {
		case "vtt":
			return cmaf.RenderWebVTT(cues, subTrack.CodecID), nil
		case "ass", "ssa":
			return cmaf.RenderASS(cues, subTrack.CodecPrivate, subTrack.CodecID), nil
		case "srt":
			return cmaf.RenderSRT(cues, subTrack.CodecID), nil
		default:
			return nil, fmt.Errorf("%w: unsupported subtitle format %q", ErrInvalidRequest, format)
		}
	}

	if s.segments != nil {
		key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   "mkv-sub-extract",
			Track:         fmt.Sprintf("sub-%d-%s", streamIndex, outFmt),
			Index:         0,
		}
		data, err = s.segments.GetOrCompute(ctx, key, compute)
	} else {
		data, err = compute(ctx)
	}
	if err != nil {
		return nil, "", err
	}
	return data, outFmt, nil
}

// ServeEmbeddedSubtitle serves an embedded MKV text subtitle track extracted on
// the fly in pure Go whenever background subtitle extraction has not yet
// populated a BlobStore blob key.
func (s *Service) ServeEmbeddedSubtitle(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	streamIndex int,
	format string,
) error {
	data, outFmt, err := s.ExtractEmbeddedSubtitle(ctx, assetID, streamIndex, format)
	if err != nil {
		return err
	}
	writeBytesResponse(w, r, subtitleFormatContentType(outFmt), cacheControlSubtitle, data)
	return nil
}

func canonicalSubtitleOutputFormat(format string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")) {
	case "vtt", "webvtt":
		return "vtt"
	case "srt", "subrip":
		return "srt"
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	default:
		return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))
	}
}

func subtitleFormatContentType(format string) string {
	switch format {
	case "vtt":
		return "text/vtt; charset=utf-8"
	case "ass", "ssa":
		return "text/x-ssa; charset=utf-8"
	case "srt":
		return "application/x-subrip; charset=utf-8"
	default:
		return "text/plain; charset=utf-8"
	}
}
