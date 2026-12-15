package compute

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/helperwire"
)

func TestBuildHelperPoolsAndRunnerInitializesThreeIsolatedPools(t *testing.T) {
	dir := t.TempDir()
	workerBin := filepath.Join(dir, "goby-media-worker")
	if err := os.WriteFile(workerBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sw := hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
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

	if rt.VideoPool == nil || rt.AudioCPUPool == nil || rt.InteractiveCPUPool == nil || rt.BackgroundCPUPool == nil {
		t.Fatalf("expected all 4 pools initialized, got video=%v audioCPU=%v interactiveCPU=%v backgroundCPU=%v",
			rt.VideoPool != nil, rt.AudioCPUPool != nil, rt.InteractiveCPUPool != nil, rt.BackgroundCPUPool != nil)
	}

	// Verify distinct pool instances (zero shared pool pointer so UI resize bursts
	// on InteractiveCPUPool cannot starve playback audio_cmaf on AudioCPUPool).
	if rt.VideoPool == rt.AudioCPUPool || rt.VideoPool == rt.InteractiveCPUPool || rt.VideoPool == rt.BackgroundCPUPool ||
		rt.AudioCPUPool == rt.InteractiveCPUPool || rt.AudioCPUPool == rt.BackgroundCPUPool ||
		rt.InteractiveCPUPool == rt.BackgroundCPUPool {
		t.Fatal("expected 4 distinct pool instances")
	}
	if hr, ok := rt.Runner.(*HelperPoolRunner); !ok || hr.AudioPool != rt.AudioCPUPool {
		t.Fatalf("expected HelperPoolRunner.AudioPool to bind to dedicated AudioCPUPool")
	}

	if got := rt.VideoPool.Stats().Lane; got != helperwire.LaneInteractive {
		t.Fatalf("VideoPool.Lane = %q, want %q", got, helperwire.LaneInteractive)
	}
	if got := rt.AudioCPUPool.Stats().Lane; got != helperwire.LaneInteractive {
		t.Fatalf("AudioCPUPool.Lane = %q, want %q", got, helperwire.LaneInteractive)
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
		"AudioCPUPool":       rt.AudioCPUPool.Start,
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

func TestResolveWorkerBinsAndBuildHelperPoolsWithSplitBinaries(t *testing.T) {
	dir := t.TempDir()
	videoBin := filepath.Join(dir, "goby-video-worker")
	cpuBin := filepath.Join(dir, "goby-cpu-worker")
	if err := os.WriteFile(videoBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cpuBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Passing goby-video-worker auto-discovers sibling goby-cpu-worker.
	gotV, gotC := ResolveWorkerBins(videoBin)
	if gotV != videoBin || gotC != cpuBin {
		t.Fatalf("ResolveWorkerBins(%q) = (%q, %q), want (%q, %q)", videoBin, gotV, gotC, videoBin, cpuBin)
	}
	// Passing legacy goby-media-worker path in a dir containing split siblings auto-upgrades both.
	legacyPath := filepath.Join(dir, "goby-media-worker")
	gotV, gotC = ResolveWorkerBins(legacyPath)
	if gotV != videoBin || gotC != cpuBin {
		t.Fatalf("ResolveWorkerBins(%q) = (%q, %q), want (%q, %q)", legacyPath, gotV, gotC, videoBin, cpuBin)
	}

	sw := hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
	rt := BuildHelperPoolsAndRunner(HelperRuntimeConfig{
		NodeID:        "test-split-bins",
		HelperBin:     videoBin,
		LocalHardware: &sw,
		GPUCacheDir:   filepath.Join(dir, "cache"),
		WarmPoolSize:  2,
	})
	if rt.VideoWorkerBin != videoBin || rt.CPUWorkerBin != cpuBin {
		t.Fatalf("resolved bins = (%q, %q), want (%q, %q)", rt.VideoWorkerBin, rt.CPUWorkerBin, videoBin, cpuBin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt.Close(ctx); err != nil {
		t.Fatalf("HelperRuntime.Close: %v", err)
	}
}
