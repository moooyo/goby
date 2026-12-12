package main

import (
	"os/exec"
	"strings"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
)

func resolveLocalHelperBin(cfg Config, _ ffmpeg.HardwareMatrix) string {
	if cfg.WarmPoolDisabled {
		return ""
	}
	if explicit := strings.TrimSpace(cfg.HelperBin); explicit != "" {
		return explicit
	}
	if found, err := exec.LookPath("goby-gpu-helper"); err == nil {
		return found
	}
	return ""
}
