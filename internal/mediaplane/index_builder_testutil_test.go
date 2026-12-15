package mediaplane

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/platform/storage"
)

// testGoMediaIndexBuilder implements MediaIndexBuilder using lockstep
// synthetic fixtures registered in cmaftest so standalone
// `go test ./internal/mediaplane/...` runs offline without parsing real
// container headers.
type testGoMediaIndexBuilder struct{}

var _ MediaIndexBuilder = testGoMediaIndexBuilder{}

func (testGoMediaIndexBuilder) BuildDirectMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	videoIdx int,
	audioIdxs []int,
) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, error) {
	ra, size, err := backend.OpenReaderAt(ctx, relPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = ra.Close() }()

	return cmaftest.BuildRegisteredDirectIndex(ra, size, videoIdx, audioIdxs)
}
