package compute

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/gpupool"
)

// ProbeHardware runs real startup hardware encode, decode, and GPU filter
// micro-probes via the Rust goby-media-worker (`--probe-hw`).
func ProbeHardware(ctx context.Context, helperBin, backend, devicePath string) hwspec.HardwareMatrix {
	hw, _ := gpupool.ProbeHardwareWithHelper(ctx, helperBin, backend, devicePath)
	return hw
}

// ProbeHardwareWithEncoders probes both the local hardware capability matrix
// and the compiled-in software video encoders via goby-media-worker `--probe-hw`.
func ProbeHardwareWithEncoders(ctx context.Context, helperBin, backend, devicePath string) (hwspec.HardwareMatrix, []string) {
	return gpupool.ProbeHardwareWithHelper(ctx, helperBin, backend, devicePath)
}
