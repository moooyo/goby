package compute

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
)

// ProbeHardware runs real startup hardware encode, decode, and GPU filter
// micro-probes in-process via the Rust goby-gpu-helper (`--probe-hw`) so both
// single-node goby deployments and stateless goby-worker processes share the
// exact same zero-CLI-ffmpeg capability probing implementation.
func ProbeHardware(ctx context.Context, helperBin, backend, devicePath string) ffmpeg.HardwareMatrix {
	hw, _ := gpupool.ProbeHardwareWithHelper(ctx, helperBin, backend, devicePath)
	return hw
}

// ProbeHardwareWithEncoders probes both the local hardware capability matrix
// and the compiled-in software video encoders via goby-gpu-helper `--probe-hw`.
func ProbeHardwareWithEncoders(ctx context.Context, helperBin, backend, devicePath string) (ffmpeg.HardwareMatrix, []string) {
	return gpupool.ProbeHardwareWithHelper(ctx, helperBin, backend, devicePath)
}

// ProbeHardwareWithRunner executes ProbeHardware using an injected ProbeRunner
// for deterministic unit testing.
func ProbeHardwareWithRunner(ctx context.Context, run ffmpeg.ProbeRunner, backend, devicePath string) ffmpeg.HardwareMatrix {
	return ffmpeg.ProbeHardwareWithRunner(ctx, run, backend, devicePath)
}
