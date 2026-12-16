//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// Measure actual emitted output, not inferred encoder work. A completed segment
// that no viewer in this workload requests is speculative even if it was cached.
type costRunner struct {
	*compute.HelperPoolRunner
	bytes, segments atomic.Int64
}

func (r *costRunner) record(i int, h mediaframe.Header, n int64, final bool) error {
	if i >= 0 {
		if h.Type == mediaframe.TypePart && h.PartIndex == 0 && !h.IsIDR() {
			return fmt.Errorf("segment %d starts on a dependent frame", i)
		}
		r.bytes.Add(n)
		if final {
			// All requested fixture windows are full grid segments. A
			// shortened job must not return only a valid leading fragment.
			if h.Type != mediaframe.TypeSegDone || h.DurationUS < 3_900_000 || h.DurationUS > 4_100_000 {
				return fmt.Errorf("segment %d: unexpected terminal frame %d, duration %d us", i, h.Type, h.DurationUS)
			}
			r.segments.Add(1)
		}
	}
	return nil
}

func (r *costRunner) RunStreamFrames(ctx context.Context, req compute.SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
	return r.HelperPoolRunner.RunStreamFrames(ctx, req, func(i int, h mediaframe.Header, p []byte, final bool) error {
		if err := r.record(i, h, int64(len(p)), final); err != nil {
			return err
		}
		return emit(i, h, p, final)
	})
}

func (r *costRunner) RunStreamArenaFrames(ctx context.Context, req compute.SegmentRequest, emit func(int, compute.StreamPart, bool) error) error {
	return r.HelperPoolRunner.RunStreamArenaFrames(ctx, req, func(i int, part compute.StreamPart, final bool) error {
		if err := r.record(i, part.Header, part.Len(), final); err != nil {
			return err
		}
		return emit(i, part, final)
	})
}

// GOBY_COST_MP4: local 160 s H.264/AAC, 24 fps with a 2 s GOP. Only software.
func TestSoftwareJumpOutputCost(t *testing.T) {
	path, helper := os.Getenv("GOBY_COST_MP4"), os.Getenv("GOBY_GPU_HELPER_BIN")
	if path == "" || helper == "" {
		t.Skip("requires disposable local cost fixture and Rust helper")
	}
	slots := 4
	if os.Getenv("GOBY_COST_SATURATED") == "1" {
		slots = 2
	}
	for _, tc := range []struct{ seek, resume bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		seek, resume := tc.seek, tc.resume
		t.Run(fmt.Sprintf("time_addressed_%t_resume_%t", seek, resume), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			hw := hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
			pool := gpupool.New(gpupool.Config{HelperBin: helper, Lane: helperwire.LaneInteractive, PoolSize: slots, MaxJobsPerHelper: 256, Hardware: hw})
			if err := pool.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer pool.Close(context.Background())
			cache, err := segcache.NewRingStore(128<<20, "")
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()
			runner := &costRunner{HelperPoolRunner: &compute.HelperPoolRunner{Pool: pool, Hardware: hw}}
			sched, err := compute.NewScheduler(runner, cache, compute.SchedulerConfig{MaxPoolSlots: slots, QueueTimeout: 15 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer sched.Close()
			var consumed atomic.Int64
			var wg sync.WaitGroup
			var latencies [4][]float64
			var finishBackground func()
			if dir := os.Getenv("GOBY_COST_BACKGROUND"); dir != "" {
				finishBackground = startBackgroundMediaCost(t, ctx, dir, sched.PlaybackPressure)
			}
			start := time.Now()
			for w := range 4 {
				wg.Go(func() {
					id := int64(w + 1)
					targets := []int{20, 4, 32, 12, 28, 8, 36, 16}
					if w == 0 {
						targets = []int{0, 1, 2, 3, 4, 5, 6, 7}
					}
					if w != 0 && resume {
						targets = []int{20, 21, 22, 23, 24, 25, 26, 27}
					}
					for i, idx := range targets {
						jump := w != 0 && (!resume || i == 0)
						req := compute.SegmentRequest{SessionID: id, IntentRevision: 1, AssetID: id, MediaRevision: 1, Track: "video", Mode: compute.ModeWindowCMAF, ProfileHash: "cost", GridDurationMS: 4000, TotalDurationMS: 160000, SegmentIndex: idx, SeekByTime: seek && jump,
							WindowSpec: &hwspec.WindowTranscodeSpec{Input: path, VideoStreamIndex: 0, AudioStreamIndex: -1, GridDurationMS: 4000, ChunkDurationMS: 500, VideoCodec: "h264", TargetWidth: 960, TargetHeight: 540, VideoBitrateBPS: 1500000, SourceCodec: "h264", SourceBitDepth: 8, Threads: 1}}
						t0 := time.Now()
						data, e := sched.FetchSegment(ctx, req)
						if e != nil {
							t.Errorf("viewer %d segment %d: %v", w, idx, e)
							return
						}
						latencies[w] = append(latencies[w], float64(time.Since(t0).Microseconds())/1000)
						if err := verifyStep4CMAFSegment(data, int64(idx)*4000); err != nil {
							t.Error(err)
							return
						}
						consumed.Add(int64(len(data)))
						// Allow a short dwell after each completed jump before the next demand.
						if jump {
							time.Sleep(120 * time.Millisecond)
						}
					}
					sched.ReleaseSessionIntent(id, 1)
				})
			}
			wg.Wait()
			sched.Close()
			foregroundWall := time.Since(start)
			if finishBackground != nil {
				finishBackground()
			}
			if t.Failed() {
				return
			}
			others := summarizeStep4MS(append(append(latencies[1], latencies[2]...), latencies[3]...))
			bystander := summarizeStep4MS(latencies[0])
			waste := runner.bytes.Load() - consumed.Load()
			if waste < 0 || runner.segments.Load() < 32 {
				t.Fatal("inconsistent output counters")
			}
			t.Logf("COST slots=%d seek=%t resume=%t foreground=24 sequential=8 elapsed_ms=%d emitted_segments=%d emitted_bytes=%d requested_bytes=%d unconsumed_bytes=%d foreground_p95_ms=%.2f bystander_p95_ms=%.2f", slots, seek, resume, foregroundWall.Milliseconds(), runner.segments.Load(), runner.bytes.Load(), consumed.Load(), waste, others.p95, bystander.p95)
		})
	}
}
