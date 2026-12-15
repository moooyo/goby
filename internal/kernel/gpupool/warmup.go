package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/hwspec"
)

const (
	defaultGPUCacheDirName = "goby-gpu-cache"
	warmupCommandTimeout   = 5 * time.Second
)

// WarmupResult reports the outcome of GPU shader and hardware encoder pre-warming.
type WarmupResult struct {
	CacheDir      string
	ShadersWarmed int
	Duration      time.Duration
}

// DefaultGPUCacheDir returns the default persistent GPU shader cache directory
// inside the system temporary directory.
func DefaultGPUCacheDir() string {
	return filepath.Join(os.TempDir(), defaultGPUCacheDirName)
}

// PrepareGPUCacheEnv creates the persistent Mesa and libplacebo shader cache
// directories with 0o700 permissions and returns the resolved root directory
// plus an environment variable overlay suitable for exec.Cmd.Env.
func PrepareGPUCacheEnv(cacheDir string) (resolvedDir string, env []string, err error) {
	resolvedDir = strings.TrimSpace(cacheDir)
	if resolvedDir == "" {
		resolvedDir = DefaultGPUCacheDir()
	}
	resolvedDir = filepath.Clean(resolvedDir)

	mesaDir := filepath.Join(resolvedDir, "mesa_shader_cache")
	xdgDir := filepath.Join(resolvedDir, "xdg_cache")
	placeboDir := filepath.Join(xdgDir, "libplacebo")

	for _, dir := range []string{mesaDir, xdgDir, placeboDir} {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return resolvedDir, nil, fmt.Errorf("create gpu cache dir %s: %w", dir, mkErr)
		}
	}

	env = []string{
		"MESA_SHADER_CACHE_DIR=" + mesaDir,
		"MESA_SHADER_CACHE_MAX_SIZE=512M",
		"MESA_SHADER_CACHE_DISABLE=false",
		"XDG_CACHE_HOME=" + xdgDir,
	}
	return resolvedDir, env, nil
}

// ApplyGPUCacheEnv prepares the persistent GPU shader cache directories and
// applies the cache environment variables to the current process so both
// resident helpers and CLI FFmpeg fallback share the same disk shader cache.
func ApplyGPUCacheEnv(cacheDir string) (resolvedDir string, env []string, err error) {
	resolvedDir, env, err = PrepareGPUCacheEnv(cacheDir)
	if err != nil {
		return resolvedDir, nil, err
	}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			if setErr := os.Setenv(k, v); setErr != nil {
				return resolvedDir, env, fmt.Errorf("setenv %s: %w", k, setErr)
			}
		}
	}
	return resolvedDir, env, nil
}

// WarmupGPUCaches prepares the persistent shader cache directory and invokes
// `goby-media-worker --warmup` to pre-warm primary hardware encoder contexts and
// Vulkan libplacebo shaders directly in-process via libav (zero CLI ffmpeg forks).
// Any command failure is ignored so startup never fails due to warmup.
func WarmupGPUCaches(ctx context.Context, helperBin string, hw hwspec.HardwareMatrix, cacheDir string) WarmupResult {
	start := time.Now()
	resolvedDir, envOverlay, err := PrepareGPUCacheEnv(cacheDir)
	if err != nil {
		return WarmupResult{CacheDir: resolvedDir, Duration: time.Since(start)}
	}
	if hw.Backend == "" || hw.Backend == hwspec.BackendSoftware {
		return WarmupResult{CacheDir: resolvedDir, Duration: time.Since(start)}
	}

	bin := strings.TrimSpace(helperBin)
	if bin == "" {
		if found, lookErr := exec.LookPath("goby-media-worker"); lookErr == nil {
			bin = found
		}
	}
	if bin == "" {
		return WarmupResult{CacheDir: resolvedDir, Duration: time.Since(start)}
	}
	resolvedBin, err := exec.LookPath(bin)
	if err != nil {
		return WarmupResult{CacheDir: resolvedDir, Duration: time.Since(start)}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, warmupCommandTimeout*2)
	defer cancel()

	args := []string{"--warmup", "--backend", hw.Backend, "--cache-dir", resolvedDir}
	if hw.DevicePath != "" {
		args = append(args, "--device", hw.DevicePath)
	}
	cmd := exec.CommandContext(runCtx, resolvedBin, args...)
	cmd.Env = MergeEnv(os.Environ(), envOverlay)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return WarmupResult{CacheDir: resolvedDir, Duration: time.Since(start)}
	}
	var parsed struct {
		ShadersWarmed int `json:"shaders_warmed"`
	}
	_ = json.Unmarshal(stdout.Bytes(), &parsed)
	return WarmupResult{
		CacheDir:      resolvedDir,
		ShadersWarmed: parsed.ShadersWarmed,
		Duration:      time.Since(start),
	}
}

// MergeEnv overlays key=value entries on top of base without duplicating keys.
func MergeEnv(base, overlay []string) []string {
	if len(overlay) == 0 {
		return append([]string(nil), base...)
	}
	overKeys := make(map[string]struct{}, len(overlay))
	for _, kv := range overlay {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overKeys[k] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overlay))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, replaced := overKeys[k]; replaced {
				continue
			}
		}
		out = append(out, kv)
	}
	out = append(out, overlay...)
	return out
}

func normalizeHWBackend(backend string) string {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case hwspec.BackendNVENC, hwspec.BackendCUDA:
		return hwspec.BackendCUDA
	case hwspec.BackendVAAPI:
		return hwspec.BackendVAAPI
	case hwspec.BackendQSV:
		return hwspec.BackendQSV
	case hwspec.BackendVulkan:
		return hwspec.BackendVulkan
	case hwspec.BackendVideoToolbox:
		return hwspec.BackendVideoToolbox
	default:
		return hwspec.BackendSoftware
	}
}
