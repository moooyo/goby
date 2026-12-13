package mediaplane

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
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

func (s *Service) getOrLoadIndex(ctx context.Context, asset AssetMeta, backend storage.Backend) (*cachedMediaIndex, error) {
	key := indexCacheKey{assetID: asset.AssetID, mediaRev: asset.MediaRevision}
	return s.indexCache.getOrLoad(ctx, key, func(loadCtx context.Context) (*cachedMediaIndex, error) {
		videoIdx, audioIdxs := ResolveIndexTrackSelection(asset)

		// L2: load precomputed goby.idx.v2 from BlobStore without opening source media.
		if s.blobs != nil && asset.IndexBlobKey != "" {
			if idx, prebuilt, ok := s.loadPrecomputedIndexBlob(loadCtx, asset, videoIdx, audioIdxs); ok {
				s.indexBlobHits.Add(1)
				return s.buildCachedMediaIndex(idx, prebuilt), nil
			}
			s.indexBlobCorrupt.Add(1)
		}

		// L3: build goby.idx.v2 via the resident Rust helper when attached,
		// falling back to direct Go indexing only when the external builder is
		// unavailable (e.g. unit tests without goby-gpu-helper).
		s.indexBlobMisses.Add(1)
		var (
			idx      *cmaf.MultiAudioIndex
			prebuilt *cmaf.PrebuiltInits
		)
		if s.indexBuilder != nil {
			raw, buildErr := s.indexBuilder.BuildMediaIndex(
				loadCtx,
				backend,
				asset.RelPath,
				asset.MtimeNS,
				videoIdx,
				audioIdxs,
			)
			if buildErr == nil {
				decoded, decPrebuilt, decErr := cmaf.UnmarshalMultiAudioIndex(raw, asset.FileSize)
				if decErr == nil {
					idx = decoded
					prebuilt = decPrebuilt
				}
			} else if !errors.Is(buildErr, ErrIndexBuilderUnavailable) {
				if errors.Is(buildErr, storage.ErrNotFound) || errors.Is(buildErr, storage.ErrOutsideRoot) || errors.Is(buildErr, storage.ErrInvalidPath) {
					return nil, mapStorageError(buildErr)
				}
				return nil, buildErr
			}
		}

		if idx == nil {
			ra, size, err := backend.OpenReaderAt(loadCtx, asset.RelPath)
			if err != nil {
				return nil, mapStorageError(err)
			}
			defer func() { _ = ra.Close() }()

			idx, err = cmaf.IndexMultiAudio(ra, size, videoIdx, audioIdxs)
			if err != nil && len(audioIdxs) > 0 {
				// Fall back to video-only (or MKV auto-discovered) indexing so Tier 2
				// Demuxed Hybrid can still serve pure-Go CMAF video even when audio
				// track metadata is out of sync or non-CMAF.
				idx, err = cmaf.IndexMultiAudio(ra, size, videoIdx, nil)
			}
			if err != nil {
				return nil, err
			}
		}

		if s.onIndexMiss != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
			select {
			case s.onIndexMissSem <- struct{}{}:
				missCtx := context.WithoutCancel(loadCtx)
				go func(a AssetMeta) {
					defer func() { <-s.onIndexMissSem }()
					s.onIndexMiss(missCtx, a)
				}(asset)
			default:
			}
		}

		return s.buildCachedMediaIndex(idx, prebuilt), nil
	})
}

func (s *Service) loadPrecomputedIndexBlob(
	ctx context.Context,
	asset AssetMeta,
	expectedVideoIdx int,
	expectedAudioIdxs []int,
) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, bool) {
	rc, size, err := s.blobs.Get(ctx, asset.IndexBlobKey)
	if err != nil {
		return nil, nil, false
	}
	if size > cmaf.MaxIndexMemoryBytes {
		_ = rc.Close()
		return nil, nil, false
	}
	raw, readErr := io.ReadAll(io.LimitReader(rc, cmaf.MaxIndexMemoryBytes+1))
	_ = rc.Close()
	if readErr != nil || int64(len(raw)) > cmaf.MaxIndexMemoryBytes {
		return nil, nil, false
	}
	idx, prebuilt, err := cmaf.UnmarshalMultiAudioIndex(raw, asset.FileSize)
	if err != nil {
		return nil, nil, false
	}
	if !indexMatchesSelectedTracks(idx, expectedVideoIdx, expectedAudioIdxs) {
		return nil, nil, false
	}
	return idx, prebuilt, true
}

func indexMatchesSelectedTracks(idx *cmaf.MultiAudioIndex, expectedVideoIdx int, expectedAudioIdxs []int) bool {
	if idx == nil || idx.VideoTrackIdx != expectedVideoIdx {
		return false
	}
	if expectedVideoIdx >= 0 && idx.VideoTrack == nil {
		return false
	}
	if len(idx.AudioTracks) == 0 || len(expectedAudioIdxs) == 0 {
		// Video-only fallback index or auto-discovered MKV track index.
		return true
	}
	if len(idx.AudioTracks) != len(expectedAudioIdxs) {
		return false
	}
	for i, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex != expectedAudioIdxs[i] {
			return false
		}
	}
	return true
}

func (s *Service) buildCachedMediaIndex(idx *cmaf.MultiAudioIndex, prebuilt *cmaf.PrebuiltInits) *cachedMediaIndex {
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
	if prebuilt == nil {
		// Synthesize single-track CMAF init.mp4 segments in RAM on L1 load
		// (zero storage reads) so Rust-built goby.idx.v2 blobs serve /init.mp4
		// with identical zero-compute latency to embedded PrebuiltInits.
		p := &cmaf.PrebuiltInits{}
		if idx.VideoTrack != nil {
			if vInit, verr := idx.BuildVideoInitSegment(); verr == nil {
				p.Video = vInit
			}
		}
		if len(idx.AudioTracks) > 0 {
			p.Audios = make([][]byte, len(idx.AudioTracks))
			for i, tr := range idx.AudioTracks {
				if !tr.CMAFMuxable {
					continue
				}
				if aInit, aerr := idx.BuildAudioInitSegment(i); aerr == nil {
					p.Audios[i] = aInit
				}
			}
		}
		prebuilt = p
	}
	memBytes := idx.MemoryBytes()
	if prebuilt != nil {
		memBytes += int64(len(prebuilt.Video))
		for _, a := range prebuilt.Audios {
			memBytes += int64(len(a))
		}
	}
	if memBytes < 1024 {
		memBytes = 1024
	}
	return &cachedMediaIndex{
		index:         idx,
		segments:      idx.Segments(s.gridMS),
		videoCodec:    videoCodec,
		audioCodecs:   audioCodecs,
		prebuiltInits: prebuilt,
		sizeBytes:     memBytes,
	}
}

// ResolveIndexTrackSelection computes the deterministic 0-based video and audio
// container track indices selected when indexing asset. For Matroska/WebM assets,
// all audio tracks (including non-CMAF Blu-ray/legacy codecs such as TrueHD, DTS,
// PCM, Vorbis, and MP3) are included so goby.idx.v2 captures the full track table.
func ResolveIndexTrackSelection(asset AssetMeta) (videoIdx int, audioIdxs []int) {
	if isMKVContainer(asset.Container, asset.RelPath) {
		return resolveVideoTrackIndex(asset), selectAllAudioTrackIndices(asset)
	}
	return resolveVideoTrackIndex(asset), selectCMAFAudioTrackIndices(asset)
}

// IsCMAFIndexableContainer reports whether container/relPath is a CMAF-indexable
// MP4/MOV/MKV/WebM container.
func IsCMAFIndexableContainer(container, relPath string) bool {
	return isCMAFIndexableContainer(container, relPath)
}

func resolveVideoTrackIndex(asset AssetMeta) int {
	if asset.Video != nil && asset.Video.Index >= 0 {
		return asset.Video.Index
	}
	taken := make(map[int]bool, len(asset.AudioTracks)+len(asset.Subtitles))
	for _, a := range asset.AudioTracks {
		if a.Index >= 0 {
			taken[a.Index] = true
		}
	}
	for _, sub := range asset.Subtitles {
		if !sub.IsExternal && sub.Index >= 0 {
			taken[sub.Index] = true
		}
	}
	for idx := 0; idx < 16; idx++ {
		if !taken[idx] {
			return idx
		}
	}
	return 0
}

func selectAllAudioTrackIndices(asset AssetMeta) []int {
	if len(asset.AudioTracks) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(asset.AudioTracks))
	out := make([]int, 0, len(asset.AudioTracks))
	for _, tr := range asset.AudioTracks {
		if tr.Index < 0 || seen[tr.Index] {
			continue
		}
		seen[tr.Index] = true
		out = append(out, tr.Index)
	}
	return out
}

func selectCMAFAudioTrackIndices(asset AssetMeta) []int {
	if len(asset.AudioTracks) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(asset.AudioTracks))
	out := make([]int, 0, len(asset.AudioTracks))
	for _, tr := range asset.AudioTracks {
		if tr.Index < 0 || seen[tr.Index] {
			continue
		}
		if tr.Codec != "" && !isCMAFAudioCodecName(tr.Codec) {
			continue
		}
		seen[tr.Index] = true
		out = append(out, tr.Index)
	}
	return out
}

func isCMAFAudioCodecName(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac", "mp4a", "opus", "ac3", "ac-3", "eac3", "ec-3", "flac":
		return true
	default:
		return false
	}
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

// --- Bounded LRU CMAF index cache with singleflight deduplication ---

type indexCacheKey struct {
	assetID  int64
	mediaRev int32
}

type cachedMediaIndex struct {
	index         *cmaf.MultiAudioIndex
	segments      []cmaf.SegmentSpec
	videoCodec    string
	audioCodecs   []string
	prebuiltInits *cmaf.PrebuiltInits
	sizeBytes     int64
}

type indexCacheEntry struct {
	key   indexCacheKey
	value *cachedMediaIndex
}

type mediaIndexCache struct {
	maxItems int
	maxBytes int64

	mu        sync.Mutex
	usedBytes int64
	items     map[indexCacheKey]*list.Element
	lru       *list.List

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
		maxItems: maxItems,
		maxBytes: maxBytes,
		items:    make(map[indexCacheKey]*list.Element),
		lru:      list.New(),
		flights:  singleflight.New[indexCacheKey, *cachedMediaIndex](defaultIndexLoadTimeout),
	}
}

func (c *mediaIndexCache) get(key indexCacheKey) (*cachedMediaIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*indexCacheEntry).value, true
}

func (c *mediaIndexCache) put(key indexCacheKey, val *cachedMediaIndex) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		old := el.Value.(*indexCacheEntry)
		c.usedBytes -= old.value.sizeBytes
		old.value = val
		c.usedBytes += val.sizeBytes
		c.lru.MoveToFront(el)
		c.evictLocked()
		return
	}
	el := c.lru.PushFront(&indexCacheEntry{key: key, value: val})
	c.items[key] = el
	c.usedBytes += val.sizeBytes
	c.evictLocked()
}

func (c *mediaIndexCache) evictLocked() {
	for (c.lru.Len() > c.maxItems || c.usedBytes > c.maxBytes) && c.lru.Len() > 1 {
		victim := c.lru.Back()
		if victim == nil {
			break
		}
		ent := victim.Value.(*indexCacheEntry)
		c.usedBytes -= ent.value.sizeBytes
		delete(c.items, ent.key)
		c.lru.Remove(victim)
	}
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
