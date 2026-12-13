package mediaplane

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/platform/storage"
)

// testGoMediaIndexBuilder implements MediaIndexBuilder using lockstep
// synthetic fixtures registered in cmaftest so standalone
// `go test ./internal/mediaplane/...` runs offline without container parsing
// or spawning the Rust goby-cpu-helper binary.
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
	return cmaftest.BuildRegisteredIndexBlob(ra, size, videoIdx, audioIdxs, sourceMtimeNS, opts)
}
