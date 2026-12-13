package mediaplane

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/storage"
)

// testGoMediaIndexBuilder implements MediaIndexBuilder using the pure-Go test
// reference builder so standalone `go test ./internal/mediaplane/...` runs
// without spawning the Rust goby-gpu-helper binary.
type testGoMediaIndexBuilder struct{}

var _ MediaIndexBuilder = testGoMediaIndexBuilder{}

func (testGoMediaIndexBuilder) BuildMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
	videoIdx int,
	audioIdxs []int,
) ([]byte, error) {
	ra, size, err := backend.OpenReaderAt(ctx, relPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ra.Close() }()

	idx, err := cmaf.IndexMultiAudio(ra, size, videoIdx, audioIdxs)
	if err != nil && len(audioIdxs) > 0 {
		idx, err = cmaf.IndexMultiAudio(ra, size, videoIdx, nil)
	}
	if err != nil {
		return nil, err
	}
	return cmaf.MarshalMultiAudioIndex(idx, sourceMtimeNS, cmaf.IndexEncodeOptions{
		IncludePrebuiltInits: true,
	})
}
