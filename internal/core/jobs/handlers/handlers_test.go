package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

type restoreAssetResolver struct{}

func (restoreAssetResolver) ResolveAsset(context.Context, int64) (media.AssetMeta, storage.Backend, error) {
	return media.AssetMeta{AssetID: 42, LibraryID: 7, RelPath: "FontOnly.mkv", MediaRevision: 2}, nil, nil
}

func TestSubtitleExtractHandlerRunsAttachmentOnlyRestorePayload(t *testing.T) {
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
		NodeID:        "test-node",
		Runner:        runner,
		AssetResolver: restoreAssetResolver{},
		Blobs:         blob.NewMemoryStore(),
		Subtitles:     media.NewSubtitlePipeline(media.SubtitlePipelineConfig{Blobs: blob.NewMemoryStore()}),
		TargetResolver: func(_ context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			if libraryID == 7 {
				targetResolverCalls.Add(1)
			}
			return ingest.LibraryTarget{}, jobs.PermanentError(sentinelErr)
		},
	})

	runner.Start(ctx)
	defer runner.Stop()

	// 1. Payload with no sidecars, no embedded streams, and no required attachments
	//    must complete immediately without resolving library storage.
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

	waitForState := func(jobID int64, want jobs.JobState) jobs.Job {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			list, err := q.ListRecent(ctx, 20, want, jobs.KindSubtitleExtract)
			if err == nil {
				for _, j := range list {
					if j.ID == jobID {
						return j
					}
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("job %d did not reach state %q in time", jobID, want)
		return jobs.Job{}
	}

	waitForState(emptyID, jobs.StateDone)
	if calls := targetResolverCalls.Load(); calls != 0 {
		t.Fatalf("empty payload invoked TargetResolver %d times, want 0", calls)
	}

	// 2. Restore-scheduled attachment-only payload (one required attachment, no
	//    embedded_stream_indices) must enter the extraction path and invoke TargetResolver.
	rawRestorePayload := json.RawMessage(`{"library_id":7,"item_id":99,"asset_id":42,"rel_path":"FontOnly.mkv","media_revision":2,"restore_required":true,"required_attachments":["shared.ttf"]}`)
	attID, inserted, err := runner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindSubtitleExtract,
		ResourceKey: "asset:42:rev:2",
		Payload:     rawRestorePayload,
		MaxAttempts: 1,
	})
	if err != nil || !inserted {
		t.Fatalf("enqueue attachment-only subtitle_extract: inserted=%v err=%v", inserted, err)
	}

	failedJob := waitForState(attID, jobs.StateFailed)
	if calls := targetResolverCalls.Load(); calls != 1 {
		t.Fatalf("attachment-only payload invoked TargetResolver %d times, want 1", calls)
	}
	if failedJob.LastError == "" {
		t.Fatal("expected sentinel error recorded on failed job")
	}
}
