package mediaplane

import (
	"context"
	"io"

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

// attachDemuxWindowReader attaches a loopback HTTP Range input backed by
// BlockReadAheadCache for remote assets, replacing Go-side MP4 fMP4 re-muxing
// and io.Pipe streaming with direct libavformat Range seeks.
func (s *Service) attachDemuxWindowReader(
	req *TranscodeRequest,
	_ *cachedMediaIndex,
	asset AssetMeta,
	backend storage.Backend,
	_ bool,
	_ int,
	_ bool,
) {
	s.attachRemoteRangeInput(req, asset, backend)
}

func hasAudioTrackIndex(asset AssetMeta, idx int) bool {
	if len(asset.AudioTracks) == 0 {
		return false
	}
	for _, tr := range asset.AudioTracks {
		if tr.Index == idx {
			return true
		}
	}
	return false
}

// openDemuxWindowStream opens a bounded raw Matroska GOP window stream covering
// [startMS, startMS + windowMS) (or [startMS, EOF) when windowMS <= 0) for an
// indexed MKV asset. MP4 and remote transcode inputs now use OpenRemoteRangeInput.
func (s *Service) openDemuxWindowStream(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	_ int,
	startMS, windowMS int64,
) (io.ReadCloser, int64, error) {
	if !isMKVContainer(asset.Container, asset.RelPath) {
		return nil, 0, cmaf.ErrUnsupported
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		return nil, 0, err
	}
	if cached.index.Container == "mkv" && cached.index.HasMKVRawHeader() {
		return s.streamMKVRawWindow(ctx, asset, backend, cached, startMS, windowMS, 0)
	}
	return nil, 0, cmaf.ErrUnsupported
}

type cancelPipeReader struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (r *cancelPipeReader) Close() error {
	r.cancel()
	return r.PipeReader.Close()
}

func (s *Service) streamMKVRawWindow(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	cached *cachedMediaIndex,
	startMS, windowMS int64,
	extraLeadingCues int,
) (io.ReadCloser, int64, error) {
	if cached == nil || cached.index == nil || !cached.index.HasMKVRawHeader() {
		return nil, 0, ErrInvalidSegment
	}
	var endMS int64
	if windowMS > 0 {
		endMS = startMS + windowMS
	}
	span, err := cmaf.ResolveMKVWindowSpanWithExtraCues(cached.index, startMS, endMS, extraLeadingCues)
	if err != nil {
		return nil, 0, err
	}

	pipeCtx, cancelPipe := context.WithCancel(ctx)
	var (
		ra      io.ReaderAt
		closeRA func()
	)
	if !isLocalPOSIXBackend(backend) {
		if bcra := s.newMKVReaderAt(pipeCtx, backend, asset); bcra != nil {
			ra = wrapContextReaderAt(pipeCtx, bcra)
			closeRA = func() { _ = bcra.Close() }
		}
	}
	if ra == nil {
		rac, _, openErr := backend.OpenReaderAt(pipeCtx, asset.RelPath)
		if openErr != nil {
			cancelPipe()
			return nil, 0, mapStorageError(openErr)
		}
		ra = wrapContextReaderAt(pipeCtx, rac)
		closeRA = func() { _ = rac.Close() }
	}

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		select {
		case <-pipeCtx.Done():
			_ = pw.CloseWithError(pipeCtx.Err())
		case <-done:
		}
	}()

	go func() {
		defer cancelPipe()
		defer close(done)
		defer closeRA()

		if wErr := cmaf.WriteMKVRawWindowWithExtraCues(pipeCtx, ra, cached.index, startMS, endMS, extraLeadingCues, pw); wErr != nil {
			_ = pw.CloseWithError(wErr)
			return
		}
		_ = pw.Close()
	}()

	return &cancelPipeReader{PipeReader: pr, cancel: cancelPipe}, span.PreRollMS, nil
}
