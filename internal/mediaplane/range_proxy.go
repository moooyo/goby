package mediaplane

import (
	"context"
	"os"
	"strings"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/platform/storage"
)

var (
	_ media.ContextReaderAt = (*BlockCachedReaderAt)(nil)
	_ media.SpanReader      = (*BlockCachedReaderAt)(nil)
)

// RangeProxy is the node's shared listener for playback and background jobs.
// Service.Close owns its lifetime.
func (s *Service) RangeProxy() *media.LoopbackRangeProxy { return &s.rangeProxy }

// OpenRemoteRangeInput registers a single-use loopback HTTP Range URL backed by
// Service's BlockReadAheadCache (WrapLazyReaderAt) so Rust libavformat can
// seek and demux remote MP4/MKV/exotic assets directly via InputModeRangeURL
// with zero Go fMP4 re-muxing and zero io.Pipe copies.
// Callers must invoke cleanup() once the job finishes or cancels.
func (s *Service) OpenRemoteRangeInput(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
) (rawURL string, cleanup func(), err error) {
	if s == nil || backend == nil || strings.TrimSpace(asset.RelPath) == "" {
		return "", nil, ErrInvalidRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}
	size := asset.FileSize
	if size <= 0 {
		info, serr := backend.Stat(ctx, asset.RelPath)
		if serr != nil {
			return "", nil, mapStorageError(serr)
		}
		size = info.Size
	}

	bc := s.ensureBlockCache()
	if bc == nil {
		return "", nil, os.ErrClosed
	}
	leaseCtx, leaseCancel := context.WithCancel(ctx)
	ra := bc.WrapLazyReaderAt(leaseCtx, asset.AssetID, asset.MediaRevision, size, backend, asset.RelPath)
	return s.rangeProxy.RegisterReaderAt(ra, size, resolveAssetContentType(asset), leaseCancel, ra.Close)
}
