package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/hwspec"
)

const (
	defaultHelperProbeTimeout = 15 * time.Second
	maxProbeStderrBytes       = 2048
)

type helperProbeOutput struct {
	hwspec.HardwareMatrix
	SoftwareEncoders []string `json:"software_encoders,omitempty"`
}

// ProbeHardwareWithHelper executes `goby-video-worker --probe-hw` (falling back
// to `goby-media-worker` when only a legacy single binary is present) to query
// live libavcodec/libplacebo/libavutil capabilities directly in-process.
func ProbeHardwareWithHelper(ctx context.Context, helperBin, backend, devicePath string) (hwspec.HardwareMatrix, []string) {
	return ProbeHardwareWithHelperLogged(ctx, helperBin, backend, devicePath, nil)
}

// ProbeHardwareWithHelperLogged executes `--probe-hw` and logs bounded stderr
// output via logger (defaulting to slog.Default()) when probing fails so GPU
// driver, permission, or seccomp issues are immediately visible.
func ProbeHardwareWithHelperLogged(ctx context.Context, helperBin, backend, devicePath string, logger *slog.Logger) (hwspec.HardwareMatrix, []string) {
	if logger == nil {
		logger = slog.Default()
	}
	swOnly := hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
	bin := strings.TrimSpace(helperBin)
	if bin == "" {
		for _, candidate := range []string{"goby-video-worker", "goby-media-worker"} {
			if found, err := exec.LookPath(candidate); err == nil {
				bin = found
				break
			}
		}
	}
	if bin == "" {
		return swOnly, nil
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		logger.Warn("hardware probe helper binary not found; falling back to software",
			"helper_bin", bin,
			"backend", backend,
			"device", devicePath,
			"err", err,
		)
		return swOnly, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, defaultHelperProbeTimeout)
	defer cancel()

	args := []string{"--probe-hw"}
	if b := strings.TrimSpace(backend); b != "" {
		args = append(args, "--backend", b)
	}
	if d := strings.TrimSpace(devicePath); d != "" {
		args = append(args, "--device", d)
	}

	cmd := exec.CommandContext(runCtx, resolved, args...)
	cmd.Env = SanitizedHelperEnv(nil)
	var stdout bytes.Buffer
	stderr := &syncLimitedBuffer{limit: maxProbeStderrBytes}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil || stdout.Len() == 0 {
		logger.Warn("hardware probe helper failed; falling back to software",
			"helper_bin", resolved,
			"backend", backend,
			"device", devicePath,
			"err", err,
			"stderr", strings.TrimSpace(stderr.String()),
		)
		return swOnly, nil
	}
	var out helperProbeOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		logger.Warn("hardware probe helper returned invalid JSON; falling back to software",
			"helper_bin", resolved,
			"backend", backend,
			"device", devicePath,
			"err", err,
			"stderr", strings.TrimSpace(stderr.String()),
		)
		return swOnly, nil
	}
	if strings.TrimSpace(out.HardwareMatrix.Backend) == "" {
		out.HardwareMatrix.Backend = hwspec.BackendSoftware
	}
	return out.HardwareMatrix, out.SoftwareEncoders
}
