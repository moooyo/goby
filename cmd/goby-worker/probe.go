package main

import (
	"context"
	"strings"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
)

type probeRunner func(ctx context.Context, args []string) error

// ProbeHardware runs real startup encode, decode, and GPU filter micro-probes
// in-process via the Rust goby-gpu-helper (`--probe-hw`), zero CLI ffmpeg forks.
func ProbeHardware(ctx context.Context, helperBin, backend, devicePath string) ffmpeg.HardwareMatrix {
	hw, _ := gpupool.ProbeHardwareWithHelper(ctx, helperBin, backend, devicePath)
	return hw
}

func probeHardwareWithRunner(ctx context.Context, run probeRunner, backend, devicePath string) ffmpeg.HardwareMatrix {
	if run == nil {
		return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	}
	return ffmpeg.ProbeHardwareWithRunner(ctx, func(pctx context.Context, args []string, _ []byte) ([]byte, error) {
		return nil, run(pctx, args)
	}, backend, devicePath)
}

func normalizeHWBackend(backend string) string {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", ffmpeg.BackendSoftware:
		return ffmpeg.BackendSoftware
	case ffmpeg.BackendVAAPI:
		return ffmpeg.BackendVAAPI
	case ffmpeg.BackendNVENC:
		return ffmpeg.BackendNVENC
	case ffmpeg.BackendCUDA:
		return ffmpeg.BackendCUDA
	case ffmpeg.BackendQSV:
		return ffmpeg.BackendQSV
	case ffmpeg.BackendVulkan:
		return ffmpeg.BackendVulkan
	default:
		return ffmpeg.BackendSoftware
	}
}
