package compute

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
)

func TestBuildHelperPoolsAndRunnerInitializesIsolatedVideoAndMultiplexedCPUPools(t *testing.T) {
	dir := t.TempDir()
	workerBin := filepath.Join(dir, "goby-media-worker")
	if err := os.WriteFile(workerBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sw := hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
	rt := BuildHelperPoolsAndRunner(HelperRuntimeConfig{
		NodeID:        "test-2-pools",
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

	if rt.VideoPool == nil || rt.CPUPool == nil || rt.BGCPUPool == nil {
		t.Fatalf("expected VideoPool, CPUPool, and BGCPUPool initialized, got video=%v cpu=%v bg=%v",
			rt.VideoPool != nil, rt.CPUPool != nil, rt.BGCPUPool != nil)
	}

	// VideoPool, CPUPool, and BGCPUPool are strictly isolated fault-domain pool instances.
	if rt.VideoPool == rt.CPUPool || rt.CPUPool == rt.BGCPUPool || rt.VideoPool == rt.BGCPUPool {
		t.Fatal("expected VideoPool, CPUPool, and BGCPUPool to be distinct pool instances")
	}
	if hr, ok := rt.Runner.(*HelperPoolRunner); !ok || hr.Pool != rt.VideoPool || hr.AudioPool != rt.CPUPool {
		t.Fatalf("expected HelperPoolRunner to bind VideoPool and CPUPool")
	}

	if got := rt.VideoPool.Stats().Lane; got != helperwire.LaneInteractive {
		t.Fatalf("VideoPool.Lane = %q, want %q", got, helperwire.LaneInteractive)
	}
	cpuStats := rt.CPUPool.Stats()
	if cpuStats.Lane != helperwire.LaneInteractive {
		t.Fatalf("CPUPool.Lane = %q, want %q", cpuStats.Lane, helperwire.LaneInteractive)
	}
	if cpuStats.BackgroundLimit <= 0 {
		t.Fatalf("CPUPool.BackgroundLimit = %d, want > 0 to isolate background bursts from interactive/audio", cpuStats.BackgroundLimit)
	}
	bgStats := rt.BGCPUPool.Stats()
	if bgStats.Lane != helperwire.LaneBackground {
		t.Fatalf("BGCPUPool.Lane = %q, want %q", bgStats.Lane, helperwire.LaneBackground)
	}
	if bgStats.PoolSize < 2 || bgStats.PoolSize > 4 {
		t.Fatalf("BGCPUPool.PoolSize = %d, want bounded [2..4]", bgStats.PoolSize)
	}

	// Elastic CPUPool and BGCPUPool (MinWarmProcs=0) must start without eagerly
	// spawning processes and shut down cleanly via Close().
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt.CPUPool.Start(ctx); err != nil {
		t.Fatalf("CPUPool.Start (elastic MinWarmProcs=0) failed: %v", err)
	}
	if err := rt.BGCPUPool.Start(ctx); err != nil {
		t.Fatalf("BGCPUPool.Start (elastic MinWarmProcs=0) failed: %v", err)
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
	if rt.BGCPUPool == nil || rt.BGCPUPool.Stats().Lane != helperwire.LaneBackground {
		t.Fatalf("expected split BGCPUPool on background lane, got %v", rt.BGCPUPool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt.Close(ctx); err != nil {
		t.Fatalf("HelperRuntime.Close: %v", err)
	}

	// Explicit VideoWorkerBin / CPUWorkerBin overrides take precedence over HelperBin.
	customVideo := filepath.Join(dir, "custom-video-bin")
	customCPU := filepath.Join(dir, "custom-cpu-bin")
	if err := os.WriteFile(customVideo, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customCPU, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rtOverride := BuildHelperPoolsAndRunner(HelperRuntimeConfig{
		NodeID:         "test-explicit-overrides",
		HelperBin:      legacyPath,
		VideoWorkerBin: customVideo,
		CPUWorkerBin:   customCPU,
		LocalHardware:  &sw,
		GPUCacheDir:    filepath.Join(dir, "cache2"),
		WarmPoolSize:   1,
	})
	if rtOverride.VideoWorkerBin != customVideo || rtOverride.CPUWorkerBin != customCPU {
		t.Fatalf("override bins = (%q, %q), want (%q, %q)", rtOverride.VideoWorkerBin, rtOverride.CPUWorkerBin, customVideo, customCPU)
	}
	if err := rtOverride.Close(ctx); err != nil {
		t.Fatalf("rtOverride.Close: %v", err)
	}
}
