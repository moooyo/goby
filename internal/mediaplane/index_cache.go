package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cache"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/platform/storage"
)

func (s *Service) gridSlotBounds(durationMS int64, segIndex int) (startMS, durMS int64, err error) {
	if segIndex == -1 {
		return 0, 0, nil
	}
	if segIndex < 0 {
		return 0, 0, ErrInvalidSegment
	}
	startMS = int64(segIndex) * s.gridMS
	if durationMS > 0 {
		rem := durationMS - startMS
		if rem <= 0 || (segIndex > 0 && rem < hls.MinFixedGridTailMS) {
			return 0, 0, ErrInvalidSegment
		}
		durMS = min(s.gridMS, rem)
		if rem > s.gridMS && rem-s.gridMS < hls.MinFixedGridTailMS {
			durMS = rem
		}
	} else {
		durMS = s.gridMS
	}
	return startMS, durMS, nil
}

func (s *Service) getOrLoadIndex(ctx context.Context, asset AssetMeta) (*cachedMediaIndex, error) {
	key := indexCacheKey{assetID: asset.AssetID, mediaRev: asset.MediaRevision}
	return s.indexCache.getOrLoad(ctx, key, func(loadCtx context.Context) (*cachedMediaIndex, error) {
		if s.remuxEngine == nil {
			return nil, cmaf.ErrFallback{Reason: "remux_engine_unavailable"}
		}
		backend, beErr := s.resolveBackend(loadCtx, asset)
		if beErr != nil {
			return nil, beErr
		}
		input, actualSize, cleanup, openErr := s.openRemuxInputWithSize(loadCtx, backend, asset)
		if openErr != nil {
			return nil, openErr
		}
		defer cleanup()

		if asset.FileSize > 0 && actualSize > 0 && actualSize != asset.FileSize {
			return nil, fmt.Errorf("%w: file size mismatch (actual=%d expected=%d)", cmaf.ErrInvalidIndex, actualSize, asset.FileSize)
		}
		fileSize := actualSize
		if fileSize <= 0 {
			fileSize = asset.FileSize
		}

		videoIdx, audioIdxs := ResolveIndexTrackSelection(asset)
		rIdx, buildErr := s.remuxEngine.BuildIndex(loadCtx, input, s.gridMS, videoIdx, audioIdxs)
		if buildErr != nil {
			return nil, mapRemuxError(buildErr)
		}
		if rIdx == nil {
			return nil, cmaf.ErrFallback{Reason: "empty_index"}
		}
		return s.buildCachedMediaIndex(rIdx.ToMultiAudioIndex(fileSize)), nil
	})
}

func mapRemuxError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, cmaf.ErrUnsupported) || errors.Is(err, cmaf.ErrInvalidIndex) {
		return err
	}
	if errors.Is(err, gpupool.ErrHelperUnavailable) {
		return cmaf.ErrFallback{Reason: "remux_engine_unavailable"}
	}
	if errors.Is(err, gpupool.ErrPoolBusy) {
		return ErrPoolExhausted
	}
	var je gpupool.JobError
	if errors.As(err, &je) {
		switch je.Code {
		case "unsupported", "input_open_failed", "probe_failed", "segment_empty",
			"too_many_samples", "packet_too_large", "sample_exceeds_max_box_bytes":
			return cmaf.ErrFallback{Reason: je.Code}
		case "invalid_stream":
			return ErrTrackNotFound
		case "invalid_request":
			return fmt.Errorf("%w: %s", ErrInvalidRequest, je.Message)
		}
	}
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrOutsideRoot) || errors.Is(err, storage.ErrInvalidPath) {
		return mapStorageError(err)
	}
	return err
}

func (s *Service) buildCachedMediaIndex(idx *cmaf.MultiAudioIndex) *cachedMediaIndex {
	var videoCodec string
	if idx.VideoTrack != nil {
		if cs, csErr := cmaf.CodecString(*idx.VideoTrack); csErr == nil {
			videoCodec = cs
		}
	}
	audioCodecs := make([]string, len(idx.AudioTracks))
	for i, tr := range idx.AudioTracks {
		if !tr.CMAFMuxable {
			continue
		}
		if cs, csErr := cmaf.CodecString(tr.Config); csErr == nil {
			audioCodecs[i] = cs
		}
	}
	memBytes := idx.MemoryBytes()
	if memBytes < 1024 {
		memBytes = 1024
	}
	return &cachedMediaIndex{
		index:       idx,
		segments:    idx.Segments(s.gridMS),
		videoCodec:  videoCodec,
		audioCodecs: audioCodecs,
		sizeBytes:   memBytes,
	}
}

// ResolveIndexTrackSelection computes the deterministic 0-based video and audio
// container track indices selected when indexing asset.
func ResolveIndexTrackSelection(asset AssetMeta) (videoIdx int, audioIdxs []int) {
	return media.ResolveIndexTrackSelection(asset)
}

// IsCMAFIndexableContainer reports whether container/relPath is a CMAF-indexable
// MP4/MOV/MKV/WebM container.
func IsCMAFIndexableContainer(container, relPath string) bool {
	return media.IsCMAFIndexableContainer(container, relPath)
}

func resolveVideoTrackIndex(asset AssetMeta) int {
	videoIdx, _ := media.ResolveIndexTrackSelection(asset)
	return videoIdx
}

func resolveRemuxTrack(idx *cmaf.MultiAudioIndex, track string) (isVideo bool, audioPos int, canonical string, err error) {
	if track == "video" {
		if idx.VideoTrack == nil {
			return false, -1, "", ErrTrackNotFound
		}
		return true, -1, "video", nil
	}
	if raw, ok := strings.CutPrefix(track, "audio-"); ok {
		n, parseErr := strconv.Atoi(raw)
		if parseErr != nil || n < 0 {
			return false, -1, "", ErrTrackNotFound
		}
		for pos, tr := range idx.AudioTracks {
			if tr.ContainerTrackIndex == n {
				if !tr.CMAFMuxable {
					return false, -1, "", ErrTrackNotFound
				}
				return false, pos, fmt.Sprintf("audio-%d", tr.ContainerTrackIndex), nil
			}
		}
		if n < len(idx.AudioTracks) && idx.AudioTracks[n].CMAFMuxable {
			return false, n, fmt.Sprintf("audio-%d", idx.AudioTracks[n].ContainerTrackIndex), nil
		}
	}
	return false, -1, "", ErrTrackNotFound
}

func audioTrackRawCodecID(tr cmaf.MultiAudioTrack) cmaf.RawAudioCodecID {
	if tr.RawAudioCodecID != cmaf.RawAudioCodecUnknown {
		return tr.RawAudioCodecID
	}
	return cmaf.RawAudioCodecIDFromCodec(tr.Config.Codec, tr.CodecID)
}

func resolveRawAudioTrack(idx *cmaf.MultiAudioIndex, track string) (audioPos int, canonical string, err error) {
	raw, ok := strings.CutPrefix(track, "raw-audio-")
	if !ok {
		return -1, "", ErrTrackNotFound
	}
	n, parseErr := strconv.Atoi(raw)
	if parseErr != nil || n < 0 {
		return -1, "", ErrTrackNotFound
	}
	for pos, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex == n {
			if audioTrackRawCodecID(tr) == cmaf.RawAudioCodecUnknown {
				return -1, "", ErrTrackNotFound
			}
			return pos, fmt.Sprintf("raw-audio-%d", tr.ContainerTrackIndex), nil
		}
	}
	if n < len(idx.AudioTracks) && audioTrackRawCodecID(idx.AudioTracks[n]) != cmaf.RawAudioCodecUnknown {
		return n, fmt.Sprintf("raw-audio-%d", idx.AudioTracks[n].ContainerTrackIndex), nil
	}
	return -1, "", ErrTrackNotFound
}

func parseHybridAudioTrack(track string) (audioIdx int, canonical string, err error) {
	if track == "audio" {
		return -1, "audio", nil
	}
	raw := track
	if trimmed, ok := strings.CutPrefix(track, "audio-"); ok {
		raw = trimmed
	}
	n, parseErr := strconv.Atoi(raw)
	if parseErr != nil || n < 0 {
		return -1, "", ErrTrackNotFound
	}
	return n, fmt.Sprintf("audio-%d", n), nil
}

func defaultAudioTrackIndex(asset AssetMeta) int {
	if len(asset.AudioTracks) == 0 {
		return -1
	}
	for _, tr := range asset.AudioTracks {
		if tr.IsDefault {
			return tr.Index
		}
	}
	return asset.AudioTracks[0].Index
}

func indexAudioMeta(tracks []TrackMeta) map[int]TrackMeta {
	out := make(map[int]TrackMeta, len(tracks))
	for _, tr := range tracks {
		out[tr.Index] = tr
	}
	return out
}

// --- Bounded SIEVE CMAF index cache with singleflight deduplication ---

type indexCacheKey struct {
	assetID  int64
	mediaRev int32
}

type cachedMediaIndex struct {
	index       *cmaf.MultiAudioIndex
	segments    []cmaf.SegmentSpec
	videoCodec  string
	audioCodecs []string
	sizeBytes   int64
}

type mediaIndexCache struct {
	cache   *cache.ShardedSIEVE[indexCacheKey, *cachedMediaIndex]
	flights *singleflight.Group[indexCacheKey, *cachedMediaIndex]
}

func newMediaIndexCache(maxItems int, maxBytes int64) *mediaIndexCache {
	if maxItems <= 0 {
		maxItems = defaultIndexCacheMaxItems
	}
	if maxBytes <= 0 {
		maxBytes = defaultIndexCacheMaxBytes
	}
	return &mediaIndexCache{
		cache: cache.NewWeightedShardedSIEVE(cache.WeightedConfig[indexCacheKey, *cachedMediaIndex]{
			ShardCount:     16,
			MaxEntries:     maxItems,
			MaxBytes:       maxBytes,
			KeepAtLeastOne: true,
			Weight: func(v *cachedMediaIndex) int64 {
				if v == nil {
					return 0
				}
				return v.sizeBytes
			},
		}),
		flights: singleflight.New[indexCacheKey, *cachedMediaIndex](defaultIndexLoadTimeout),
	}
}

func (c *mediaIndexCache) get(key indexCacheKey) (*cachedMediaIndex, bool) {
	return c.cache.Get(key, 0)
}

func (c *mediaIndexCache) put(key indexCacheKey, val *cachedMediaIndex) {
	c.cache.Put(key, val, 0)
}

func (c *mediaIndexCache) getOrLoad(
	ctx context.Context,
	key indexCacheKey,
	load func(context.Context) (*cachedMediaIndex, error),
) (*cachedMediaIndex, error) {
	if val, ok := c.get(key); ok {
		return val, nil
	}
	return c.flights.Do(ctx, key, func(loadCtx context.Context) (*cachedMediaIndex, error) {
		if val, ok := c.get(key); ok {
			return val, nil
		}
		val, err := load(loadCtx)
		if err == nil && val != nil {
			c.put(key, val)
		}
		return val, err
	})
}
