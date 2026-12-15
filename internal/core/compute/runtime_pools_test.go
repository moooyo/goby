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

func TestBuildHelperPoolsAndRunnerInitializesFiveIsolatedPools(t *testing.T) {
	dir := t.TempDir()
	workerBin := filepath.Join(dir, "goby-media-worker")
	if err := os.WriteFile(workerBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sw := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	rt := BuildHelperPoolsAndRunner(HelperRuntimeConfig{
		NodeID:        "test-5-pools",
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

	if rt.WarmPool == nil || rt.AudioPool == nil || rt.FastCPUPool == nil || rt.BGPool == nil || rt.FontPool == nil {
		t.Fatalf("expected all 5 pools initialized, got warm=%v audio=%v fastCPU=%v bg=%v font=%v",
			rt.WarmPool != nil, rt.AudioPool != nil, rt.FastCPUPool != nil, rt.BGPool != nil, rt.FontPool != nil)
	}

	// Verify distinct pool instances (zero shared pool pointer).
	if rt.FastCPUPool == rt.BGPool || rt.FastCPUPool == rt.AudioPool || rt.FontPool == rt.BGPool || rt.FontPool == rt.FastCPUPool {
		t.Fatal("expected 5 distinct pool instances")
	}

	if got := rt.WarmPool.Stats().Lane; got != helperwire.LaneInteractive {
		t.Fatalf("WarmPool.Lane = %q, want %q", got, helperwire.LaneInteractive)
	}
	if got := rt.FastCPUPool.Stats().Lane; got != helperwire.LaneInteractive {
		t.Fatalf("FastCPUPool.Lane = %q, want %q", got, helperwire.LaneInteractive)
	}
	if got := rt.BGPool.Stats().Lane; got != helperwire.LaneBackground {
		t.Fatalf("BGPool.Lane = %q, want %q", got, helperwire.LaneBackground)
	}
	if got := rt.FontPool.Stats().Lane; got != helperwire.LaneInteractive {
		t.Fatalf("FontPool.Lane = %q, want %q", got, helperwire.LaneInteractive)
	}

	// Elastic pools (MinWarmProcs=0) must start without eagerly spawning processes
	// and shut down cleanly via Close().
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for name, pool := range map[string]*struct{ start func(context.Context) error }{
		"AudioPool":   {rt.AudioPool.Start},
		"FastCPUPool": {rt.FastCPUPool.Start},
		"BGPool":      {rt.BGPool.Start},
		"FontPool":    {rt.FontPool.Start},
	} {
		if err := pool.start(ctx); err != nil {
			t.Fatalf("%s.Start (elastic MinWarmProcs=0) failed: %v", name, err)
		}
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatalf("HelperRuntime.Close: %v", err)
	}
}
