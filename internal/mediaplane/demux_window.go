package mediaplane

import (
	"context"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func (s *Service) getOrEnsureTranscodedSegment(
	ctx context.Context,
	key segcache.SegmentKey,
	computeFn func(context.Context) ([]byte, error),
) ([]byte, error) {
	if cacher, ok := s.transcoder.(segmentCachingTranscoder); ok && cacher.CachesSegments() {
		// The outer demand lookup already checked L2. Scheduling rechecks L1.
		return computeFn(ctx)
	}
	return s.segments.GetOrCompute(ctx, key, computeFn)
}

func isMKVContainer(container, relPath string) bool {
	return media.IsMKVContainer(container, relPath)
}

func isCMAFIndexableContainer(container, relPath string) bool {
	return media.IsCMAFIndexableContainer(container, relPath)
}

func findAudioTrackPos(idx *cmaf.MultiAudioIndex, containerTrackIdx int) int {
	if idx == nil || containerTrackIdx < 0 {
		return -1
	}
	for pos, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex == containerTrackIdx && tr.CMAFMuxable {
			return pos
		}
	}
	return -1
}

// attachRemoteRangeInput attaches a lazy single-use loopback HTTP Range proxy
// opener backed by BlockReadAheadCache so remote (S3/WebDAV/non-POSIX) MP4, MKV,
// and exotic assets are handed directly to Rust libavformat via InputModeRangeURL
// with zero Go fMP4 re-muxing and zero io.Pipe double-copies.
func (s *Service) attachRemoteRangeInput(
	req *TranscodeRequest,
	asset AssetMeta,
	backend storage.Backend,
) {
	if s == nil || req == nil || backend == nil || isLocalPOSIXBackend(backend) {
		return
	}
	req.OpenRemoteRangeURL = func(openCtx context.Context) (string, func(), error) {
		return s.OpenRemoteRangeInput(openCtx, asset, backend)
	}
}
