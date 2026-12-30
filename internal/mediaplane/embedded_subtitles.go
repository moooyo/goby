package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func (s *Service) subtitleCache() segcache.Store {
	if s == nil {
		return nil
	}
	if s.imageL2 != nil {
		return s.imageL2
	}
	return s.segments
}

func (s *Service) openEmbeddedSubtitleHandle(
	ctx context.Context,
	assetID int64,
	streamIndex int,
	format string,
) (handle *segcache.SegmentHandle, canonicalFormat string, err error) {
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

	nativeFmt := canonicalSubtitleOutputFormat(subTrack.NormalizedCodec())
	outFmt := canonicalSubtitleOutputFormat(format)
	if outFmt == "" {
		outFmt = nativeFmt
	}
	switch outFmt {
	case "vtt", "srt", "ass", "ssa":
	default:
		return nil, "", fmt.Errorf("%w: unsupported subtitle format %q", ErrInvalidRequest, format)
	}

	extractDirect := func(computeCtx context.Context, targetFmt string) ([]byte, error) {
		if s.remuxEngine == nil {
			return nil, ErrTrackNotFound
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

		res, extractErr := s.remuxEngine.ExtractTextSubtitles(computeCtx, input, subTrack.ContainerTrackIndex, targetFmt, 0, 0)
		if extractErr != nil {
			mapped := mapRemuxError(extractErr)
			if errors.Is(mapped, cmaf.ErrUnsupported) {
				return nil, ErrTrackNotFound
			}
			return nil, mapped
		}
		return res.Data, nil
	}

	subKey := func(fmtName string) segcache.SegmentKey {
		return segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   "mkv-sub-extract",
			Track:         fmt.Sprintf("sub-%d-%s", streamIndex, fmtName),
			Index:         0,
		}
	}

	var compute func(context.Context) ([]byte, error)
	if (nativeFmt == "ass" || nativeFmt == "ssa") && outFmt != "ass" && outFmt != "ssa" {
		// Cache raw ASS under sub-{idx}-ass once and convert in-memory to outFmt
		// so ASS font analysis (fonts.go) and WebVTT/SRT delivery share a single
		// container scan.
		compute = func(computeCtx context.Context) ([]byte, error) {
			assHandle, _, assErr := segcache.OpenOrCompute(computeCtx, s.subtitleCache(), subKey("ass"), func(innerCtx context.Context) ([]byte, error) {
				return extractDirect(innerCtx, "ass")
			})
			if assErr != nil {
				if errors.Is(assErr, ErrTrackNotFound) {
					return extractDirect(computeCtx, outFmt)
				}
				return nil, assErr
			}
			rawASS, bErr := assHandle.Bytes()
			_ = assHandle.Close()
			if bErr != nil {
				return nil, bErr
			}
			converted, cErr := subtitle.Convert("ass", outFmt, rawASS)
			if cErr != nil {
				return extractDirect(computeCtx, outFmt)
			}
			return converted, nil
		}
	} else {
		compute = func(computeCtx context.Context) ([]byte, error) {
			return extractDirect(computeCtx, outFmt)
		}
	}

	handle, _, err = segcache.OpenOrCompute(ctx, s.subtitleCache(), subKey(outFmt), compute)
	if err != nil {
		return nil, "", err
	}
	return handle, outFmt, nil
}

// ExtractEmbeddedSubtitle extracts an embedded text subtitle track on the fly
// via the canonical Rust remux engine (backed by segcache.Store and either
// POSIX SCM_RIGHTS FD or loopback Range proxy). Returns ErrTrackNotFound when
// the asset is not MKV or the requested stream is not an extractable text subtitle.
func (s *Service) ExtractEmbeddedSubtitle(
	ctx context.Context,
	assetID int64,
	streamIndex int,
	format string,
) (data []byte, canonicalFormat string, err error) {
	handle, outFmt, err := s.openEmbeddedSubtitleHandle(ctx, assetID, streamIndex, format)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = handle.Close() }()
	data, err = handle.Bytes()
	if err != nil {
		return nil, "", err
	}
	return data, outFmt, nil
}

// ServeEmbeddedSubtitle serves an embedded MKV text subtitle track extracted on
// the fly via RustRemuxEngine whenever background subtitle extraction has not
// yet populated a BlobStore blob key.
func (s *Service) ServeEmbeddedSubtitle(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	streamIndex int,
	format string,
) error {
	handle, outFmt, err := s.openEmbeddedSubtitleHandle(ctx, assetID, streamIndex, format)
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()
	writeSegmentHandleResponse(w, r, subtitleFormatContentType(outFmt), cacheControlSubtitle, handle)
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
