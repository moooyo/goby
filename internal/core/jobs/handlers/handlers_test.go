package handlers

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestSubtitleExtractHandlerSkipsEmptyPayload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	q := jobs.NewPGQueue(pgtest.Open(t))
	runner := jobs.NewRunner(q, jobs.RunnerConfig{
		NodeID:              "test-node",
		Concurrency:         1,
		FallbackInterval:    10 * time.Millisecond,
		MaintenanceInterval: time.Hour,
		RetryBaseDelay:      time.Millisecond,
	})

	var targetResolverCalls atomic.Int32
	sentinelErr := errors.New("stop-after-target-resolution")

	RegisterAll(Deps{
		NodeID:    "test-node",
		Runner:    runner,
		Blobs:     blob.NewMemoryStore(),
		Subtitles: media.NewSubtitlePipeline(media.SubtitlePipelineConfig{Blobs: blob.NewMemoryStore()}),
		TargetResolver: func(_ context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			if libraryID == 7 {
				targetResolverCalls.Add(1)
			}
			return ingest.LibraryTarget{}, jobs.PermanentError(sentinelErr)
		},
	})

	runner.Start(ctx)
	defer runner.Stop()

	// Payload with no sidecars and no embedded streams must complete
	// immediately without resolving library storage.
	emptyID, inserted, err := runner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindSubtitleExtract,
		ResourceKey: "asset:10:rev:1",
		Payload: map[string]any{
			"library_id":     7,
			"asset_id":       10,
			"rel_path":       "Empty.mkv",
			"media_revision": 1,
		},
		MaxAttempts: 1,
	})
	if err != nil || !inserted {
		t.Fatalf("enqueue empty subtitle_extract: inserted=%v err=%v", inserted, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		list, err := q.ListRecent(ctx, 20, jobs.StateDone, jobs.KindSubtitleExtract)
		if err == nil {
			for _, j := range list {
				if j.ID == emptyID {
					if calls := targetResolverCalls.Load(); calls != 0 {
						t.Fatalf("empty payload invoked TargetResolver %d times, want 0", calls)
					}
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %d did not reach state %q in time", emptyID, jobs.StateDone)
}
