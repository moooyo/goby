package compute

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
)

// ProbeHardware runs real startup hardware encode, decode (8-bit & 10-bit),
// and GPU filter micro-probes via kernel/ffmpeg so both single-node goby
// deployments and stateless goby-worker processes share the exact same
// capability probing implementation.
func ProbeHardware(ctx context.Context, ffmpegBin, backend, devicePath string) ffmpeg.HardwareMatrix {
	return ffmpeg.ProbeHardware(ctx, ffmpegBin, backend, devicePath)
}

// ProbeHardwareWithRunner executes ProbeHardware using an injected FFmpeg
// probe runner for deterministic unit testing.
func ProbeHardwareWithRunner(ctx context.Context, run ffmpeg.ProbeRunner, backend, devicePath string) ffmpeg.HardwareMatrix {
	return ffmpeg.ProbeHardwareWithRunner(ctx, run, backend, devicePath)
}
