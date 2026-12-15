package mediaplane

import (
	"context"
	"io"
	"net/http"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const contentTypeRawAudio = "application/vnd.goby.raw-audio"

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

type contextSpanReaderAt struct {
	ctx context.Context
	r   io.ReaderAt
	sr  cmaf.SpanReaderAt
}

func (c contextSpanReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.ReadAt(p, off)
}

func (c contextSpanReaderAt) ReadSpan(off, length int64) ([]byte, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	return c.sr.ReadSpan(off, length)
}

func wrapContextReaderAt(ctx context.Context, r io.ReaderAt) io.ReaderAt {
	if ctx == nil || r == nil {
		return r
	}
	if sr, ok := r.(cmaf.SpanReaderAt); ok {
		return contextSpanReaderAt{ctx: ctx, r: r, sr: sr}
	}
	return contextReaderAt{ctx: ctx, r: r}
}

func checkMKVSpanAdmission(idx *cmaf.MultiAudioIndex, segSpec cmaf.SegmentSpec, admissionLimit int64) (useCached, knownExceeds bool, estBytes int64) {
	if idx.Container == "mkv" {
		if _, spanLen, hasSpan := idx.SegmentByteRange(segSpec); hasSpan && spanLen > 0 {
			safeSpan := (admissionLimit * 3) / 4
			if safeSpan > 0 && spanLen <= safeSpan {
				return true, false, spanLen
			}
		}
	}
	return false, false, 0
}

func (s *Service) shouldUseCachedRemuxPath(
	idx *cmaf.MultiAudioIndex,
	isVideo bool,
	audioPos int,
	segSpec cmaf.SegmentSpec,
	admissionLimit int64,
) (useCached bool, knownExceeds bool, estBytes int64) {
	if s.segments == nil || admissionLimit <= 0 {
		return false, true, 0
	}
	var ok bool
	if isVideo {
		useCached, knownExceeds, estBytes, ok = idx.CheckVideoSegmentAdmission(segSpec, admissionLimit)
	} else {
		useCached, knownExceeds, estBytes, ok = idx.CheckAudioSegmentAdmission(audioPos, segSpec, admissionLimit)
	}
	if ok {
		return useCached, knownExceeds, estBytes
	}
	return checkMKVSpanAdmission(idx, segSpec, admissionLimit)
}

func (s *Service) shouldUseCachedRawAudioPath(
	idx *cmaf.MultiAudioIndex,
	audioPos int,
	segSpec cmaf.SegmentSpec,
	admissionLimit int64,
) (useCached bool, knownExceeds bool, estBytes int64) {
	if s.segments == nil || admissionLimit <= 0 {
		return false, true, 0
	}
	if est, ok := idx.EstimateRawAudioSegmentBytes(audioPos, segSpec); ok {
		return est <= admissionLimit, est > admissionLimit, est
	}
	return checkMKVSpanAdmission(idx, segSpec, admissionLimit)
}

func (s *Service) openRemuxReaderAt(
	ctx context.Context,
	backend storage.Backend,
	asset AssetMeta,
	container string,
) (io.ReaderAt, cmaf.CoalescePolicy, func(), error) {
	// Local POSIX backends read straight through the Linux/OS page cache;
	// wrapping them in BlockReadAheadCache double-caches blocks in Go heap
	// with extra copies. Only wrap remote/non-POSIX backends.
	if s.blockCache != nil && !isLocalPOSIXBackend(backend) {
		if container == "mkv" {
			ra := s.newMKVReaderAt(ctx, backend, asset)
			return wrapContextReaderAt(ctx, ra), cmaf.DefaultCoalescePolicy(), func() { _ = ra.Close() }, nil
		}
		// BlockReadAheadCache already coalesces origin I/O into aligned multi-MiB
		// blocks; keep sample coalescing bounded to DefaultCoalescePolicy so
		// interleaved MP4 audio/video seeks do not copy multi-MiB gaps of
		// unrelated track bytes into transient buffers.
		bcra := s.blockCache.WrapLazyReaderAt(ctx, asset.AssetID, asset.MediaRevision, asset.FileSize, backend, asset.RelPath)
		return wrapContextReaderAt(ctx, bcra), cmaf.DefaultCoalescePolicy(), func() { _ = bcra.Close() }, nil
	}
	ra, _, openErr := backend.OpenReaderAt(ctx, asset.RelPath)
	if openErr != nil {
		return nil, cmaf.CoalescePolicy{}, nil, mapStorageError(openErr)
	}
	return wrapContextReaderAt(ctx, ra), cmaf.DefaultCoalescePolicy(), func() { _ = ra.Close() }, nil
}

func (s *Service) prefetchNextRemuxSegment(
	ctx context.Context,
	r *http.Request,
	backend storage.Backend,
	asset AssetMeta,
	cached *cachedMediaIndex,
	physicalIdx, segIndex, segCount int,
	isSeekAlias bool,
) {
	if s.blockCache == nil || backend == nil || isLocalPOSIXBackend(backend) {
		return
	}
	if segIndex+1 >= segCount || isSeekAlias || r == nil || r.Method != http.MethodGet {
		return
	}
	if nextOff, nextLen, ok := cached.index.SegmentByteRange(cached.segments[physicalIdx+1]); ok {
		s.blockCache.PrefetchRange(ctx, asset.AssetID, asset.MediaRevision, asset.FileSize, backend, asset.RelPath, nextOff, nextLen)
	}
}

type remuxStreamParams struct {
	asset          AssetMeta
	cached         *cachedMediaIndex
	key            segcache.SegmentKey
	isVideo        bool
	audioPos       int
	segSpec        cmaf.SegmentSpec
	physicalIdx    int
	segIndex       int
	segCount       int
	relEndMS       int64
	isSeekAlias    bool
	contentType    string
	cacheControl   string
	admissionLimit int64
	knownExceeds   bool
}

// serveRemuxSegmentStreaming delivers a CMAF remux segment progressively one
// bounded moof+mdat fragment at a time without materializing the full segment
// in memory.
func (s *Service) serveRemuxSegmentStreaming(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	p remuxStreamParams,
) error {
	seq := uint32(p.physicalIdx + 1)
	budget := cmaf.DefaultFragmentBudget()
	return s.serveRemuxChunksStreaming(ctx, w, r, p, true, func(ra io.ReaderAt, policy cmaf.CoalescePolicy, emit func(chunk []byte, totalEst int64) error) error {
		var fragEmit func([]byte, cmaf.FragmentMeta) error
		if emit != nil {
			fragEmit = func(frag []byte, meta cmaf.FragmentMeta) error {
				return emit(frag, meta.SegmentEstimatedBytes)
			}
		}
		var err error
		if p.isVideo {
			_, err = p.cached.index.StreamVideoMediaSegmentWithBudget(ra, seq, p.segSpec, policy, budget, fragEmit)
		} else {
			_, err = p.cached.index.StreamAudioMediaSegmentWithBudget(ra, p.audioPos, seq, p.segSpec, policy, budget, fragEmit)
		}
		return err
	})
}

// serveRemuxRawAudioStreaming delivers a GBRA v1 raw-audio segment in bounded
// chunks without materializing segments that exceed admissionLimit.
func (s *Service) serveRemuxRawAudioStreaming(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	p remuxStreamParams,
) error {
	return s.serveRemuxChunksStreaming(ctx, w, r, p, false, func(ra io.ReaderAt, policy cmaf.CoalescePolicy, emit func(chunk []byte, totalEst int64) error) error {
		_, err := p.cached.index.StreamRawAudioSegmentWithPolicy(ra, p.audioPos, p.segSpec, policy, emit)
		return err
	})
}

// serveRemuxChunksStreaming is the unified progressive delivery core for both
// CMAF fMP4 remux fragments and GBRA v1 raw-audio chunks. Segments that prove
// smaller than admissionLimit are cached once completed cleanly; segments
// exceeding admissionLimit bypass segcache without allocating a whole-segment
// concatenation buffer or evicting warm entries.
func (s *Service) serveRemuxChunksStreaming(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	p remuxStreamParams,
	allowSingleChunkOwnership bool,
	streamFn func(ra io.ReaderAt, policy cmaf.CoalescePolicy, emit func(chunk []byte, totalEst int64) error) error,
) error {
	// Serve warm hits without opening the origin when the segment may be cached
	// (e.g., an audio track in a large MKV cluster). Segments known to exceed
	// admissionLimit never issue a remote L2 lookup.
	if s.segments != nil && !p.knownExceeds {
		if handle, hitErr := segcache.OpenSegment(ctx, s.segments, p.key); hitErr == nil {
			defer handle.Close()
			setCMAFSegmentHeaders(w, "HIT", p.segIndex, p.segCount, p.relEndMS)
			writeSegmentHandleResponse(w, r, p.contentType, p.cacheControl, handle)
			return nil
		}
	}

	backend, beErr := s.resolveBackend(ctx, p.asset)
	if beErr != nil {
		return beErr
	}
	ra, policy, closeRA, openErr := s.openRemuxReaderAt(ctx, backend, p.asset, p.cached.index.Container)
	if openErr != nil {
		return openErr
	}
	defer closeRA()

	// HEAD requests validate container offsets, MKV reorder depth, and per-box
	// caps with zero payload reads or body writes.
	if r != nil && r.Method == http.MethodHead {
		if err := streamFn(ra, policy, nil); err != nil {
			return err
		}
		setCMAFSegmentHeaders(w, "MISS", p.segIndex, p.segCount, p.relEndMS)
		w.Header().Set("Content-Type", p.contentType)
		w.Header().Set("Cache-Control", p.cacheControl)
		w.WriteHeader(http.StatusOK)
		return nil
	}

	flusher, _ := w.(http.Flusher)
	headersWritten := false
	shouldPutCache := s.segments != nil && p.admissionLimit > 0 && !p.knownExceeds
	var (
		cacheBuf           []byte
		reservedCacheBytes int64
	)
	defer func() {
		s.mediaInFlight.release(reservedCacheBytes)
	}()

	streamErr := streamFn(ra, policy, func(chunk []byte, totalEst int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(chunk) == 0 {
			return nil
		}
		if !headersWritten && shouldPutCache && totalEst > p.admissionLimit {
			shouldPutCache = false
		}
		if shouldPutCache {
			chunkLen := int64(len(chunk))
			if chunkLen > p.admissionLimit-int64(len(cacheBuf)) || !s.mediaInFlight.tryReserve(chunkLen) {
				s.mediaInFlight.release(reservedCacheBytes)
				reservedCacheBytes = 0
				shouldPutCache = false
				cacheBuf = nil
			} else {
				reservedCacheBytes += chunkLen
				if allowSingleChunkOwnership && cacheBuf == nil && (totalEst == 0 || totalEst == chunkLen) {
					// A single-fragment segment is already a private, serialized
					// buffer. Publish only after the whole stream succeeds.
					cacheBuf = chunk
				} else {
					if cacheBuf == nil && totalEst > 0 && totalEst <= p.admissionLimit {
						cacheBuf = make([]byte, 0, int(totalEst))
					}
					cacheBuf = append(cacheBuf, chunk...)
				}
			}
		}
		if !headersWritten {
			setCMAFSegmentHeaders(w, "MISS", p.segIndex, p.segCount, p.relEndMS)
			w.Header().Set("Content-Type", p.contentType)
			w.Header().Set("Cache-Control", p.cacheControl)
			w.WriteHeader(http.StatusOK)
			headersWritten = true
		}
		if _, werr := w.Write(chunk); werr != nil {
			return werr
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	})
	if streamErr != nil {
		cacheBuf = nil
		if !headersWritten {
			return streamErr
		}
		// Abort the HTTP response so proxies and players never observe a clean
		// chunked EOF over a truncated or failed segment.
		panic(http.ErrAbortHandler)
	}
	if !headersWritten {
		return cmaf.ErrFallback{Reason: "segment_empty"}
	}
	if shouldPutCache && len(cacheBuf) > 0 {
		_ = segcache.PutOwned(context.WithoutCancel(ctx), s.segments, p.key, cacheBuf)
	}

	s.prefetchNextRemuxSegment(ctx, r, backend, p.asset, p.cached, p.physicalIdx, p.segIndex, p.segCount, p.isSeekAlias)
	return nil
}
