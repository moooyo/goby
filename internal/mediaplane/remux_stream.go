package mediaplane

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const contentTypeRawAudio = "application/vnd.goby.raw-audio"

func remuxAssetStreamKey(asset AssetMeta) string {
	if asset.AssetID <= 0 {
		return ""
	}
	return fmt.Sprintf("asset:%d:r%d", asset.AssetID, asset.MediaRevision)
}

type remuxFlightResult struct {
	cached    bool
	fromCache bool
}

// remuxHandleBox synchronizes handoff of a singleflight initiator's owning
// SegmentHandle between the background singleflight goroutine and the caller.
// Once take or discard marks the box closed, any late delivery closes the
// handle immediately so h.Close() runs exactly once under all cancellation races.
type remuxHandleBox struct {
	mu      sync.Mutex
	closed  bool
	handle  *segcache.SegmentHandle
	backend storage.Backend
}

func (b *remuxHandleBox) deliver(h *segcache.SegmentHandle, be storage.Backend) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		if h != nil {
			_ = h.Close()
		}
		return
	}
	b.handle = h
	b.backend = be
	b.mu.Unlock()
}

func (b *remuxHandleBox) take() (*segcache.SegmentHandle, storage.Backend) {
	b.mu.Lock()
	b.closed = true
	h, be := b.handle, b.backend
	b.handle, b.backend = nil, nil
	b.mu.Unlock()
	return h, be
}

func (b *remuxHandleBox) discard() {
	if h, _ := b.take(); h != nil {
		_ = h.Close()
	}
}

// openRemuxInput resolves an asset into a RemuxInput for s.remuxEngine:
//   - Local POSIX backends open a confined read-only *os.File directly (zero
//     BlockReadAheadCache allocation, zero loopback Range proxy overhead).
//   - Non-POSIX / remote backends register a single-use loopback HTTP Range URL
//     backed by Service's BlockReadAheadCache.
func (s *Service) openRemuxInput(
	ctx context.Context,
	backend storage.Backend,
	asset AssetMeta,
) (RemuxInput, func(), error) {
	if backend == nil {
		return RemuxInput{}, nil, ErrAssetNotFound
	}
	if isLocalPOSIXBackend(backend) {
		f, ok, err := openConfinedLocalFile(ctx, backend, asset.RelPath)
		if err != nil {
			return RemuxInput{}, nil, mapStorageError(err)
		}
		if ok && f != nil {
			return RemuxInput{File: f, StreamKey: remuxAssetStreamKey(asset)}, func() { _ = f.Close() }, nil
		}
	}
	rangeURL, cleanup, err := s.OpenRemoteRangeInput(ctx, asset, backend)
	if err != nil {
		return RemuxInput{}, nil, err
	}
	return RemuxInput{RangeURL: rangeURL, StreamKey: remuxAssetStreamKey(asset)}, cleanup, nil
}

// openRemuxInputWithSize opens a RemuxInput and also returns the authoritative
// current file size from the storage backend for stale-index verification.
func (s *Service) openRemuxInputWithSize(
	ctx context.Context,
	backend storage.Backend,
	asset AssetMeta,
) (RemuxInput, int64, func(), error) {
	if backend == nil {
		return RemuxInput{}, 0, nil, ErrAssetNotFound
	}
	if isLocalPOSIXBackend(backend) {
		f, ok, err := openConfinedLocalFile(ctx, backend, asset.RelPath)
		if err != nil {
			return RemuxInput{}, 0, nil, mapStorageError(err)
		}
		if ok && f != nil {
			var sz int64
			if fi, serr := f.Stat(); serr == nil {
				sz = fi.Size()
			}
			return RemuxInput{File: f, StreamKey: remuxAssetStreamKey(asset)}, sz, func() { _ = f.Close() }, nil
		}
	}
	var actualSize int64
	if info, serr := backend.Stat(ctx, asset.RelPath); serr != nil {
		return RemuxInput{}, 0, nil, mapStorageError(serr)
	} else {
		actualSize = info.Size
	}
	if asset.FileSize > 0 && actualSize > 0 && actualSize != asset.FileSize {
		return RemuxInput{}, actualSize, func() {}, nil
	}
	assetWithSize := asset
	if actualSize > 0 {
		assetWithSize.FileSize = actualSize
	}
	rangeURL, cleanup, err := s.OpenRemoteRangeInput(ctx, assetWithSize, backend)
	if err != nil {
		return RemuxInput{}, 0, nil, err
	}
	return RemuxInput{RangeURL: rangeURL, StreamKey: remuxAssetStreamKey(asset)}, actualSize, cleanup, nil
}

func (s *Service) prefetchNextRemuxSegment(
	ctx context.Context,
	r *http.Request,
	backend storage.Backend,
	asset AssetMeta,
	p remuxStreamParams,
) {
	if !p.key.Timeline.Natural || backend == nil || isLocalPOSIXBackend(backend) {
		return
	}
	if p.segIndex+1 >= p.segCount || p.isSeekAlias || r == nil || r.Method != http.MethodGet {
		return
	}
	next := p.cached.segments[p.physicalIdx+1]
	bc := s.ensureBlockCache()
	if bc == nil {
		return
	}
	if nextOff, nextLen, ok := p.cached.index.SegmentByteRange(next); ok {
		bc.PrefetchRange(ctx, asset.AssetID, asset.MediaRevision, asset.FileSize, backend, asset.RelPath, nextOff, nextLen)
	}
}

type remuxStreamParams struct {
	asset          AssetMeta
	cached         *cachedMediaIndex
	key            segcache.SegmentKey
	streamIdx      int
	rawAudio       bool
	segSpec        cmaf.SegmentSpec
	physicalIdx    int
	isLastSegment  bool
	segIndex       int
	segCount       int
	relEndMS       int64
	isSeekAlias    bool
	contentType    string
	cacheControl   string
	admissionLimit int64
}

// remuxSegmentToHandle invokes s.remuxEngine to remux one Tier-1 CMAF media or
// GBRA raw-audio segment. When segcache.NewArenaFile() is available, Rust writes
// directly into a zero-copy ArenaFile (memfd on Linux) and registers it via
// segcache.PutArenaSegment so both cold misses and warm hits serve via
// syscall.Sendfile without copying segment bytes onto the Go heap.
func (s *Service) remuxSegmentToHandle(
	ctx context.Context,
	p remuxStreamParams,
) (handle *segcache.SegmentHandle, cached bool, backend storage.Backend, err error) {
	if s.remuxEngine == nil {
		return nil, false, nil, cmaf.ErrFallback{Reason: "remux_engine_unavailable"}
	}
	backend, beErr := s.resolveBackend(ctx, p.asset)
	if beErr != nil {
		return nil, false, nil, beErr
	}
	input, cleanup, openErr := s.openRemuxInput(ctx, backend, p.asset)
	if openErr != nil {
		return nil, false, backend, openErr
	}
	defer cleanup()

	seq := uint32(p.physicalIdx + 1)

	// Zero-copy shared ArenaFile fast path: reuses RingStore's rotating pool of
	// large memfd/temp ArenaFiles (eliminating 1-FD-per-cached-segment exhaustion)
	// with page-aligned FALLOC_FL_PUNCH_HOLE eviction reclamation and sendfile(2).
	if lease, aErr := segcache.AcquireSharedArena(s.segments); aErr == nil {
		defer lease.Release()
		arena := lease.Arena()
		writeOffset := lease.Offset()
		var (
			bytesWritten int64
			remuxErr     error
		)
		if p.rawAudio {
			res, rerr := s.remuxEngine.RemuxRawAudioToArena(ctx, input, RemuxRawAudioRequest{
				StreamIndex:   p.streamIdx,
				StartMS:       p.segSpec.StartMS,
				EndMS:         p.segSpec.EndMS,
				IsLastSegment: p.isLastSegment,
				ArenaOffset:   writeOffset,
			}, arena)
			bytesWritten, remuxErr = res.BytesWritten, rerr
		} else {
			res, rerr := s.remuxEngine.RemuxSegmentToArena(ctx, input, RemuxSegmentRequest{
				StreamIndex:    p.streamIdx,
				TrackID:        1,
				StartMS:        p.segSpec.StartMS,
				EndMS:          p.segSpec.EndMS,
				SequenceNumber: seq,
				IsLastSegment:  p.isLastSegment,
				ArenaOffset:    writeOffset,
			}, arena)
			bytesWritten, remuxErr = res.BytesWritten, rerr
		}
		if remuxErr != nil {
			return nil, false, backend, mapRemuxError(remuxErr)
		}
		if bytesWritten <= 0 {
			return nil, false, backend, cmaf.ErrFallback{Reason: "segment_empty"}
		}

		canCache := s.segments != nil && p.admissionLimit > 0 && bytesWritten <= p.admissionLimit
		h, wasCached, hErr := lease.CommitAndOpen(context.WithoutCancel(ctx), p.key, bytesWritten, canCache)
		if hErr != nil {
			return nil, wasCached, backend, hErr
		}
		return h, wasCached, backend, nil
	}

	// Bytes fallback when ArenaFile allocation is unavailable.
	var (
		data     []byte
		remuxErr error
	)
	if p.rawAudio {
		data, _, remuxErr = s.remuxEngine.RemuxRawAudio(ctx, input, RemuxRawAudioRequest{
			StreamIndex:   p.streamIdx,
			StartMS:       p.segSpec.StartMS,
			EndMS:         p.segSpec.EndMS,
			IsLastSegment: p.isLastSegment,
		})
	} else {
		data, _, remuxErr = s.remuxEngine.RemuxSegment(ctx, input, RemuxSegmentRequest{
			StreamIndex:    p.streamIdx,
			TrackID:        1,
			StartMS:        p.segSpec.StartMS,
			EndMS:          p.segSpec.EndMS,
			SequenceNumber: seq,
			IsLastSegment:  p.isLastSegment,
		})
	}
	if remuxErr != nil {
		return nil, false, backend, mapRemuxError(remuxErr)
	}
	if len(data) == 0 {
		return nil, false, backend, cmaf.ErrFallback{Reason: "segment_empty"}
	}
	canCache := s.segments != nil && p.admissionLimit > 0 && int64(len(data)) <= p.admissionLimit
	if canCache {
		if putErr := segcache.PutOwned(context.WithoutCancel(ctx), s.segments, p.key, data); putErr != nil {
			canCache = false
		}
	}
	return segcache.NewBytesHandle(data), canCache, backend, nil
}

// serveRemuxSegmentWithEngine coalesces concurrent cold misses on p.key,
// remuxes via RustRemuxEngine straight into a zero-copy ArenaFile (falling back
// to bytes when unavailable), populates segcache within admissionLimit, and
// serves the response via sendfile(2).
func (s *Service) serveRemuxSegmentWithEngine(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	p remuxStreamParams,
) error {
	box := &remuxHandleBox{}
	defer box.discard()

	flightRes, err := s.remuxFlights.Do(ctx, p.key, func(flightCtx context.Context) (remuxFlightResult, error) {
		if s.segments != nil {
			if existing, hitErr := segcache.OpenSegment(flightCtx, s.segments, p.key); hitErr == nil {
				_ = existing.Close()
				return remuxFlightResult{cached: true, fromCache: true}, nil
			}
		}
		h, wasCached, be, rerr := s.remuxSegmentToHandle(flightCtx, p)
		if rerr != nil {
			return remuxFlightResult{}, rerr
		}
		box.deliver(h, be)
		return remuxFlightResult{cached: wasCached, fromCache: false}, nil
	})
	if err != nil {
		return err
	}

	if winnerHandle, winnerBackend := box.take(); winnerHandle != nil {
		defer func() { _ = winnerHandle.Close() }()
		s.prefetchNextRemuxSegment(ctx, r, winnerBackend, p.asset, p)
		setCMAFSegmentHeaders(w, "MISS", p.segIndex, p.segCount, p.relEndMS)
		writeSegmentHandleResponse(w, r, p.contentType, p.cacheControl, winnerHandle)
		return nil
	}

	// Coalesced waiter path: open the zero-copy handle just stored in segcache.
	if flightRes.cached && s.segments != nil {
		if handle, hitErr := segcache.OpenSegment(ctx, s.segments, p.key); hitErr == nil {
			defer func() { _ = handle.Close() }()
			setCMAFSegmentHeaders(w, "HIT", p.segIndex, p.segCount, p.relEndMS)
			writeSegmentHandleResponse(w, r, p.contentType, p.cacheControl, handle)
			return nil
		}
	}

	// Uncacheable (oversized) segment or immediately evicted entry: run directly.
	handle, _, backend, rerr := s.remuxSegmentToHandle(ctx, p)
	if rerr != nil {
		return rerr
	}
	defer func() { _ = handle.Close() }()
	s.prefetchNextRemuxSegment(ctx, r, backend, p.asset, p)
	setCMAFSegmentHeaders(w, "MISS", p.segIndex, p.segCount, p.relEndMS)
	writeSegmentHandleResponse(w, r, p.contentType, p.cacheControl, handle)
	return nil
}
