package mediaplane

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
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

	opts := cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true}
	blob, err := cmaftest.BuildIndexBlob(ra, size, videoIdx, audioIdxs, sourceMtimeNS, opts)
	if err != nil && len(audioIdxs) > 0 {
		blob, err = cmaftest.BuildIndexBlob(ra, size, videoIdx, nil, sourceMtimeNS, opts)
	}
	return blob, err
}
