package mediaplane

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/platform/storage"
)

const rangeProxyPathPrefix = "/range/"

// ensureRangeProxy lazily starts the Service's unified loopback HTTP Range
// proxy (media.LoopbackRangeProxy) on first remote-asset transcode/remux
// request so POSIX-only deployments never bind a loopback socket.
func (s *Service) ensureRangeProxy() (*media.LoopbackRangeProxy, error) {
	if s == nil {
		return nil, ErrInvalidRequest
	}
	if p := s.rangeProxyPtr.Load(); p != nil {
		return p, nil
	}
	s.rangeProxyMu.Lock()
	defer s.rangeProxyMu.Unlock()
	if s.rangeProxyClosed {
		return nil, errors.New("mediaplane: service closed")
	}
	if s.rangeProxy == nil {
		p, err := media.NewLoopbackRangeProxyWithConfig(media.LoopbackRangeProxyConfig{
			PathPrefix:   rangeProxyPathPrefix,
			RejectStatus: http.StatusForbidden,
		})
		if err != nil {
			return nil, err
		}
		s.rangeProxy = p
		s.rangeProxyPtr.Store(p)
	}
	return s.rangeProxy, nil
}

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
	size := asset.FileSize
	if size <= 0 {
		info, serr := backend.Stat(ctx, asset.RelPath)
		if serr != nil {
			return "", nil, mapStorageError(serr)
		}
		size = info.Size
	}

	proxy, err := s.ensureRangeProxy()
	if err != nil {
		return "", nil, err
	}

	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	var (
		ra          io.ReaderAt
		closeReader func() error
	)
	if bc := s.ensureBlockCache(); bc != nil {
		bcra := bc.WrapLazyReaderAt(leaseCtx, asset.AssetID, asset.MediaRevision, size, backend, asset.RelPath)
		ra = wrapContextReaderAt(leaseCtx, bcra)
		closeReader = bcra.Close
	} else {
		rac, openedSize, openErr := backend.OpenReaderAt(leaseCtx, asset.RelPath)
		if openErr != nil {
			leaseCancel()
			return "", nil, mapStorageError(openErr)
		}
		if size <= 0 && openedSize > 0 {
			size = openedSize
		}
		ra = wrapContextReaderAt(leaseCtx, rac)
		closeReader = rac.Close
	}

	return proxy.RegisterReaderAt(ra, size, resolveAssetContentType(asset), leaseCancel, closeReader)
}

type contextReaderAt struct {
	ctx context.Context
	r   io.ReaderAt
}

func (c contextReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.ReadAt(p, off)
}

func wrapContextReaderAt(ctx context.Context, r io.ReaderAt) io.ReaderAt {
	if ctx == nil || r == nil {
		return r
	}
	return contextReaderAt{ctx: ctx, r: r}
}
