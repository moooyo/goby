package media

import (
	"context"
	"io"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/blob"
)

// LoadIndexBlob validates a persisted index before either playback or a repair job reuses it.
func LoadIndexBlob(
	ctx context.Context, blobs blob.Store,
	asset AssetMeta,
	expectedVideoIdx int,
	expectedAudioIdxs []int,
) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, bool) {
	rc, size, err := blobs.Get(ctx, asset.IndexBlobKey)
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
