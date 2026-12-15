package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/hwspec"
)

const defaultHelperProbeTimeout = 15 * time.Second

type helperProbeOutput struct {
	hwspec.HardwareMatrix
	SoftwareEncoders []string `json:"software_encoders,omitempty"`
}

// ProbeHardwareWithHelper executes `goby-media-worker --probe-hw` to query live
// libavcodec/libplacebo/libavutil software and hardware encode/decode/filter
// capabilities directly in-process (zero CLI ffmpeg forks).
func ProbeHardwareWithHelper(ctx context.Context, helperBin, backend, devicePath string) (hwspec.HardwareMatrix, []string) {
	swOnly := hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
	bin := strings.TrimSpace(helperBin)
	if bin == "" {
		if found, err := exec.LookPath("goby-media-worker"); err == nil {
			bin = found
		}
	}
	if bin == "" {
		return swOnly, nil
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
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
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil || stdout.Len() == 0 {
		return swOnly, nil
	}
	var out helperProbeOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return swOnly, nil
	}
	if strings.TrimSpace(out.HardwareMatrix.Backend) == "" {
		out.HardwareMatrix.Backend = hwspec.BackendSoftware
	}
	return out.HardwareMatrix, out.SoftwareEncoders
}
