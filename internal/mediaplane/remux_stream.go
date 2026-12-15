package mediaplane

import (
	"context"
	"io"
	"net/http"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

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
	var (
		est int64
		ok  bool
	)
	if isVideo {
		est, ok = idx.EstimateVideoSegmentBytes(segSpec)
	} else {
		est, ok = idx.EstimateAudioSegmentBytes(audioPos, segSpec)
	}
	if ok {
		return est <= admissionLimit, est > admissionLimit, est
	}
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

func (s *Service) openRemuxReaderAt(
	ctx context.Context,
	backend storage.Backend,
	asset AssetMeta,
	container string,
) (io.ReaderAt, cmaf.CoalescePolicy, func(), error) {
	if container == "mkv" && s.blockCache != nil {
		ra := s.newMKVReaderAt(ctx, backend, asset)
		return wrapContextReaderAt(ctx, ra), cmaf.DefaultCoalescePolicy(), func() { _ = ra.Close() }, nil
	}
	if s.blockCache != nil {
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
// in memory. Segments that prove smaller than admissionLimit (e.g., a small
// audio track inside a large MKV cluster) are cached once completed cleanly;
// segments exceeding admissionLimit bypass segcache without allocating a
// whole-segment concatenation buffer or evicting warm entries.
func (s *Service) serveRemuxSegmentStreaming(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	p remuxStreamParams,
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

	seq := uint32(p.physicalIdx + 1)
	budget := cmaf.DefaultFragmentBudget()

	streamFn := func(emit func([]byte, cmaf.FragmentMeta) error) (cmaf.SegmentBuildResult, error) {
		if p.isVideo {
			return p.cached.index.StreamVideoMediaSegmentWithBudget(ra, seq, p.segSpec, policy, budget, emit)
		}
		return p.cached.index.StreamAudioMediaSegmentWithBudget(ra, p.audioPos, seq, p.segSpec, policy, budget, emit)
	}

	// HEAD requests validate container offsets, MKV reorder depth, and per-box
	// caps with zero payload reads or body writes.
	if r != nil && r.Method == http.MethodHead {
		if _, err := streamFn(nil); err != nil {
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

	_, streamErr := streamFn(func(frag []byte, meta cmaf.FragmentMeta) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(frag) == 0 {
			return nil
		}
		if meta.Index == 0 && shouldPutCache && meta.SegmentEstimatedBytes > p.admissionLimit {
			shouldPutCache = false
		}
		if shouldPutCache {
			fragLen := int64(len(frag))
			if fragLen > p.admissionLimit-int64(len(cacheBuf)) || !s.mediaInFlight.tryReserve(fragLen) {
				s.mediaInFlight.release(reservedCacheBytes)
				reservedCacheBytes = 0
				shouldPutCache = false
				cacheBuf = nil
			} else {
				reservedCacheBytes += fragLen
				if cacheBuf == nil && (meta.SegmentEstimatedBytes == 0 || meta.SegmentEstimatedBytes == fragLen) {
					// A single-fragment segment is already a private, serialized
					// buffer. Publish only after the whole stream succeeds.
					cacheBuf = frag
				} else {
					if cacheBuf == nil && meta.SegmentEstimatedBytes > 0 && meta.SegmentEstimatedBytes <= p.admissionLimit {
						cacheBuf = make([]byte, 0, int(meta.SegmentEstimatedBytes))
					}
					cacheBuf = append(cacheBuf, frag...)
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
		if _, werr := w.Write(frag); werr != nil {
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

	if s.blockCache != nil && p.segIndex+1 < p.segCount && !p.isSeekAlias && r != nil && r.Method == http.MethodGet {
		if nextOff, nextLen, ok := p.cached.index.SegmentByteRange(p.cached.segments[p.physicalIdx+1]); ok {
			s.blockCache.PrefetchRange(ctx, p.asset.AssetID, p.asset.MediaRevision, p.asset.FileSize, backend, p.asset.RelPath, nextOff, nextLen)
		}
	}
	return nil
}

type remuxRawAudioStreamParams struct {
	asset          AssetMeta
	cached         *cachedMediaIndex
	key            segcache.SegmentKey
	audioPos       int
	segSpec        cmaf.SegmentSpec
	physicalIdx    int
	segIndex       int
	segCount       int
	relEndMS       int64
	isSeekAlias    bool
	cacheControl   string
	admissionLimit int64
	knownExceeds   bool
}

// serveRemuxRawAudioStreaming delivers a GBRA v1 raw-audio segment in bounded
// chunks without materializing segments that exceed admissionLimit.
func (s *Service) serveRemuxRawAudioStreaming(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	p remuxRawAudioStreamParams,
) error {
	const rawAudioContentType = "application/vnd.goby.raw-audio"

	if s.segments != nil && !p.knownExceeds {
		if handle, hitErr := segcache.OpenSegment(ctx, s.segments, p.key); hitErr == nil {
			defer handle.Close()
			setCMAFSegmentHeaders(w, "HIT", p.segIndex, p.segCount, p.relEndMS)
			writeSegmentHandleResponse(w, r, rawAudioContentType, p.cacheControl, handle)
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

	if r != nil && r.Method == http.MethodHead {
		if _, err := p.cached.index.StreamRawAudioSegmentWithPolicy(ra, p.audioPos, p.segSpec, policy, nil); err != nil {
			return err
		}
		setCMAFSegmentHeaders(w, "MISS", p.segIndex, p.segCount, p.relEndMS)
		w.Header().Set("Content-Type", rawAudioContentType)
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

	_, streamErr := p.cached.index.StreamRawAudioSegmentWithPolicy(ra, p.audioPos, p.segSpec, policy, func(chunk []byte, totalBytes int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(chunk) == 0 {
			return nil
		}
		if !headersWritten && shouldPutCache && totalBytes > p.admissionLimit {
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
				if cacheBuf == nil && totalBytes > 0 && totalBytes <= p.admissionLimit {
					cacheBuf = make([]byte, 0, int(totalBytes))
				}
				cacheBuf = append(cacheBuf, chunk...)
			}
		}
		if !headersWritten {
			setCMAFSegmentHeaders(w, "MISS", p.segIndex, p.segCount, p.relEndMS)
			w.Header().Set("Content-Type", rawAudioContentType)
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
		panic(http.ErrAbortHandler)
	}
	if !headersWritten {
		return cmaf.ErrFallback{Reason: "segment_empty"}
	}
	if shouldPutCache && len(cacheBuf) > 0 {
		_ = segcache.PutOwned(context.WithoutCancel(ctx), s.segments, p.key, cacheBuf)
	}

	if s.blockCache != nil && p.segIndex+1 < p.segCount && !p.isSeekAlias && r != nil && r.Method == http.MethodGet {
		if nextOff, nextLen, ok := p.cached.index.SegmentByteRange(p.cached.segments[p.physicalIdx+1]); ok {
			s.blockCache.PrefetchRange(ctx, p.asset.AssetID, p.asset.MediaRevision, p.asset.FileSize, backend, p.asset.RelPath, nextOff, nextLen)
		}
	}
	return nil
}
