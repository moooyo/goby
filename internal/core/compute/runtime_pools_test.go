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

func TestResolveSiblingHelperBin(t *testing.T) {
	t.Run("explicit_override_wins", func(t *testing.T) {
		got := ResolveSiblingHelperBin("/opt/custom/cpu-helper", "/usr/local/bin/goby-gpu-helper", "goby-cpu-helper", nil)
		if got != "/opt/custom/cpu-helper" {
			t.Fatalf("got %q, want /opt/custom/cpu-helper", got)
		}
	})

	t.Run("helper_args_preserves_primary_mock_binary", func(t *testing.T) {
		dir := t.TempDir()
		primary := filepath.Join(dir, "goby.test")
		sibling := filepath.Join(dir, "goby-cpu-helper")
		if err := os.WriteFile(primary, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sibling, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		got := ResolveSiblingHelperBin("", primary, "goby-cpu-helper", []string{"-test.run=^TestMock$"})
		if got != primary {
			t.Fatalf("got %q, want primary %q when helperArgs is set", got, primary)
		}
	})

	t.Run("discovers_sibling_binaries_in_primary_dir", func(t *testing.T) {
		dir := t.TempDir()
		gpuBin := filepath.Join(dir, "goby-gpu-helper")
		cpuBin := filepath.Join(dir, "goby-cpu-helper")
		fontBin := filepath.Join(dir, "goby-font-helper")
		for _, p := range []string{gpuBin, cpuBin, fontBin} {
			if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		if got := ResolveSiblingHelperBin("", gpuBin, "goby-cpu-helper", nil); got != cpuBin {
			t.Fatalf("cpu sibling: got %q, want %q", got, cpuBin)
		}
		if got := ResolveSiblingHelperBin("", gpuBin, "goby-font-helper", nil); got != fontBin {
			t.Fatalf("font sibling: got %q, want %q", got, fontBin)
		}
	})

	t.Run("falls_back_to_primary_when_sibling_missing", func(t *testing.T) {
		dir := t.TempDir()
		mockBin := filepath.Join(dir, "mock-single-helper")
		if err := os.WriteFile(mockBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := ResolveSiblingHelperBin("", mockBin, "goby-cpu-helper", nil); got != mockBin {
			t.Fatalf("cpu fallback: got %q, want %q", got, mockBin)
		}
		if got := ResolveSiblingHelperBin("", mockBin, "goby-font-helper", nil); got != mockBin {
			t.Fatalf("font fallback: got %q, want %q", got, mockBin)
		}
	})

	t.Run("ignores_directory_matching_sibling_name", func(t *testing.T) {
		dir := t.TempDir()
		mockBin := filepath.Join(dir, "mock-single-helper")
		if err := os.WriteFile(mockBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "goby-font-helper"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := ResolveSiblingHelperBin("", mockBin, "goby-font-helper", nil); got != mockBin {
			t.Fatalf("got %q, want fallback %q", got, mockBin)
		}
	})
}

func TestBuildHelperPoolsAndRunnerInitializesFiveIsolatedPools(t *testing.T) {
	dir := t.TempDir()
	gpuBin := filepath.Join(dir, "goby-gpu-helper")
	cpuBin := filepath.Join(dir, "goby-cpu-helper")
	fontBin := filepath.Join(dir, "goby-font-helper")
	for _, p := range []string{gpuBin, cpuBin, fontBin} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	sw := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	rt := BuildHelperPoolsAndRunner(HelperRuntimeConfig{
		NodeID:        "test-5-pools",
		HelperBin:     gpuBin,
		LocalHardware: &sw,
		GPUCacheDir:   filepath.Join(dir, "cache"),
		WarmPoolSize:  2,
	})
	if rt == nil {
		t.Fatal("expected non-nil HelperRuntime")
	}
	if rt.HelperBin != gpuBin {
		t.Fatalf("HelperBin = %q, want %q", rt.HelperBin, gpuBin)
	}
	if rt.CPUHelperBin != cpuBin {
		t.Fatalf("CPUHelperBin = %q, want %q", rt.CPUHelperBin, cpuBin)
	}
	if rt.FontHelperBin != fontBin {
		t.Fatalf("FontHelperBin = %q, want %q", rt.FontHelperBin, fontBin)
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
