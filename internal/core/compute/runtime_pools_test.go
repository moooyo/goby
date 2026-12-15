package compute

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/helperwire"
)

func TestBuildHelperPoolsAndRunnerInitializesThreeIsolatedPools(t *testing.T) {
	dir := t.TempDir()
	workerBin := filepath.Join(dir, "goby-media-worker")
	if err := os.WriteFile(workerBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sw := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	rt := BuildHelperPoolsAndRunner(HelperRuntimeConfig{
		NodeID:        "test-3-pools",
		HelperBin:     workerBin,
		LocalHardware: &sw,
		GPUCacheDir:   filepath.Join(dir, "cache"),
		WarmPoolSize:  2,
	})
	if rt == nil {
		t.Fatal("expected non-nil HelperRuntime")
	}
	if rt.HelperBin != workerBin {
		t.Fatalf("HelperBin = %q, want %q", rt.HelperBin, workerBin)
	}

	if rt.VideoPool == nil || rt.InteractiveCPUPool == nil || rt.BackgroundCPUPool == nil {
		t.Fatalf("expected all 3 pools initialized, got video=%v interactiveCPU=%v backgroundCPU=%v",
			rt.VideoPool != nil, rt.InteractiveCPUPool != nil, rt.BackgroundCPUPool != nil)
	}

	// Verify distinct pool instances (zero shared pool pointer).
	if rt.VideoPool == rt.InteractiveCPUPool || rt.VideoPool == rt.BackgroundCPUPool || rt.InteractiveCPUPool == rt.BackgroundCPUPool {
		t.Fatal("expected 3 distinct pool instances")
	}

	if got := rt.VideoPool.Stats().Lane; got != helperwire.LaneInteractive {
		t.Fatalf("VideoPool.Lane = %q, want %q", got, helperwire.LaneInteractive)
	}
	if got := rt.InteractiveCPUPool.Stats().Lane; got != helperwire.LaneInteractive {
		t.Fatalf("InteractiveCPUPool.Lane = %q, want %q", got, helperwire.LaneInteractive)
	}
	if got := rt.BackgroundCPUPool.Stats().Lane; got != helperwire.LaneBackground {
		t.Fatalf("BackgroundCPUPool.Lane = %q, want %q", got, helperwire.LaneBackground)
	}

	// Elastic pools (MinWarmProcs=0) must start without eagerly spawning processes
	// and shut down cleanly via Close().
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for name, startFn := range map[string]func(context.Context) error{
		"InteractiveCPUPool": rt.InteractiveCPUPool.Start,
		"BackgroundCPUPool":  rt.BackgroundCPUPool.Start,
	} {
		if err := startFn(ctx); err != nil {
			t.Fatalf("%s.Start (elastic MinWarmProcs=0) failed: %v", name, err)
		}
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatalf("HelperRuntime.Close: %v", err)
	}
}
