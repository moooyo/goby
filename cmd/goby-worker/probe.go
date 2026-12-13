package main

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
)

// ProbeHardware runs real startup encode, decode, and GPU filter micro-probes
// in-process via the Rust goby-gpu-helper (`--probe-hw`), zero CLI ffmpeg forks.
func ProbeHardware(ctx context.Context, helperBin, backend, devicePath string) ffmpeg.HardwareMatrix {
	hw, _ := gpupool.ProbeHardwareWithHelper(ctx, helperBin, backend, devicePath)
	return hw
}
