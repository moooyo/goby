package main

import (
	"context"
	"strings"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
)

type probeRunner func(ctx context.Context, args []string) error

// ProbeHardware runs real startup encode, decode (8-bit & 10-bit), and GPU
// filter micro-probes via kernel/ffmpeg (sharing the exact same implementation
// as compute.ProbeHardware while keeping goby-worker free of DB drivers).
func ProbeHardware(ctx context.Context, ffmpegBin, backend, devicePath string) ffmpeg.HardwareMatrix {
	return ffmpeg.ProbeHardware(ctx, ffmpegBin, backend, devicePath)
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
