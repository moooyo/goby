package e2e_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Run a fixed amount of actual helper work. Always drain it, even when the
// foreground finishes first, so throttling cannot win by dropping jobs.
func startBackgroundMediaCost(t *testing.T, ctx context.Context, dir string, pressure func() bool) func() {
	t.Helper()
	backend, err := storage.NewPOSIXBackend(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	helperBin := os.Getenv("GOBY_CPU_HELPER_BIN")
	if helperBin == "" {
		helperBin = os.Getenv("GOBY_MEDIA_WORKER_BIN")
	}
	pool := gpupool.New(gpupool.Config{HelperBin: helperBin, HelperArgs: []string{"--profile", "cpu"}, Lane: helperwire.LaneBackground, PoolSize: 4, MaxJobsPerHelper: 256})
	if err := pool.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close(context.Background()) })
	const count = 128
	queue := jobs.NewPGQueue(pgtest.Open(t))
	r := jobs.NewRunner(queue, jobs.RunnerConfig{Concurrency: 4, PlaybackPressure: pressure})
	var finished atomic.Int64
	done := make(chan struct{})
	r.Register(jobs.KindMediaAnalysis, func(ctx context.Context, _ jobs.Job) error {
		defer func() {
			if finished.Add(1) == count {
				close(done)
			}
		}()
		facts, err := media.NewRustMediaProber(pool, nil, nil).Probe(ctx, backend, "sample.mp4")
		if err != nil || facts.DurationMS < 15000 {
			t.Errorf("probe: dur=%d err=%v", facts.DurationMS, err)
			return jobs.PermanentError(fmt.Errorf("bad probe"))
		}
		file, _, err := backend.OpenSeekable(ctx, "sample.mp4")
		if err != nil {
			return jobs.PermanentError(err)
		}
		defer file.Close()
		remuxEng := media.NewRustRemuxEngine(pool)
		idx, idxErr := remuxEng.BuildIndex(ctx, media.RustRemuxInput{File: file.(*os.File)}, 4000, 0, []int{1})
		if idxErr != nil || idx == nil {
			t.Errorf("rust build_index: err=%v", idxErr)
			return jobs.PermanentError(fmt.Errorf("bad index"))
		}
		subs, _, err := media.RunExtractSubtitles(ctx, pool, nil, backend, "caption.mkv", []int{2}, false)
		if err != nil || len(subs) != 1 || !bytes.Contains(subs[0].Data, []byte("Mixed media")) {
			t.Errorf("subtitle: %v", err)
			return jobs.PermanentError(fmt.Errorf("bad subtitle"))
		}
		data, err := media.RunBuildBIF(ctx, pool, nil, backend, "sample.mp4", 10000, 320)
		if err != nil {
			t.Error(err)
			return jobs.PermanentError(err)
		}
		archive, err := bif.Decode(bytes.NewReader(data))
		if err != nil || len(archive.Frames) != 2 {
			t.Errorf("BIF: %v", err)
			return jobs.PermanentError(fmt.Errorf("bad BIF"))
		}
		return nil
	})
	for i := range count {
		if _, ok, err := queue.Enqueue(ctx, jobs.EnqueueRequest{Kind: jobs.KindMediaAnalysis, ResourceKey: fmt.Sprint(i), MaxAttempts: 1}); !ok || err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}
	start := time.Now()
	r.Start(ctx)
	t.Cleanup(r.Stop)
	return func() {
		atPlaybackEnd := finished.Load()
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-done:
		}
		for {
			queued, running, failed, err := queue.CountByState(ctx)
			if err != nil || failed != 0 {
				t.Fatalf("queue: %d failed: %v", failed, err)
			}
			if queued+running == 0 {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
		t.Logf("BACKGROUND jobs=%d completed_at_playback_end=%d combined_wall_ms=%d", count, atPlaybackEnd, time.Since(start).Milliseconds())
	}
}
