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
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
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

// WarmupRunner executes one pre-warm FFmpeg argv with the prepared GPU shader
// cache environment overlay. Exposed for deterministic unit tests.
type WarmupRunner func(ctx context.Context, args []string, env []string) error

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
// `goby-gpu-helper --warmup` to pre-warm primary hardware encoder contexts and
// Vulkan libplacebo shaders directly in-process via libav (zero CLI ffmpeg forks).
// Any command failure is ignored so startup never fails due to warmup.
func WarmupGPUCaches(ctx context.Context, helperBin string, hw ffmpeg.HardwareMatrix, cacheDir string) WarmupResult {
	start := time.Now()
	resolvedDir, envOverlay, err := PrepareGPUCacheEnv(cacheDir)
	if err != nil {
		return WarmupResult{CacheDir: resolvedDir, Duration: time.Since(start)}
	}
	if hw.Backend == "" || hw.Backend == ffmpeg.BackendSoftware {
		return WarmupResult{CacheDir: resolvedDir, Duration: time.Since(start)}
	}

	bin := strings.TrimSpace(helperBin)
	if bin == "" {
		if found, lookErr := exec.LookPath("goby-gpu-helper"); lookErr == nil {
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

// WarmupGPUCachesWithRunner runs the shader warmup suite with an injected runner.
func WarmupGPUCachesWithRunner(
	ctx context.Context,
	run WarmupRunner,
	hw ffmpeg.HardwareMatrix,
	resolvedDir string,
	envOverlay []string,
) WarmupResult {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if run == nil || hw.Backend == "" || hw.Backend == ffmpeg.BackendSoftware {
		return WarmupResult{CacheDir: resolvedDir, Duration: time.Since(start)}
	}

	var commands [][]string

	// 1. Primary hardware encoder 1-frame warmup.
	if enc := selectPrimaryWarmupEncoder(hw); enc != "" {
		args := makeSingleFrameProbe(ffmpeg.ProbeCommand(hw.Backend, hw.DevicePath, enc))
		commands = append(commands, args)
	}

	// 2. Vulkan libplacebo HDR10 PQ -> BT.709 tone-mapping shader compile warmup.
	if hw.Filters.VulkanLibplacebo {
		commands = append(commands, buildLibplaceboHDRWarmupArgs(hw.DevicePath))
	}

	var (
		wg     sync.WaitGroup
		warmed atomic.Int32
	)
	for _, args := range commands {
		args := args
		wg.Add(1)
		go func() {
			defer wg.Done()
			runCtx, cancel := context.WithTimeout(ctx, warmupCommandTimeout)
			defer cancel()
			if err := run(runCtx, args, envOverlay); err == nil {
				warmed.Add(1)
			}
		}()
	}
	wg.Wait()

	return WarmupResult{
		CacheDir:      resolvedDir,
		ShadersWarmed: int(warmed.Load()),
		Duration:      time.Since(start),
	}
}

func selectPrimaryWarmupEncoder(hw ffmpeg.HardwareMatrix) string {
	backend := normalizeHWBackend(hw.Backend)
	if backend == ffmpeg.BackendSoftware || backend == ffmpeg.BackendVulkan {
		return ""
	}
	suffix := backend
	if suffix == ffmpeg.BackendCUDA {
		suffix = ffmpeg.BackendNVENC
	}

	preferred := []string{"h264", "hevc", "av1"}
	for _, codec := range preferred {
		if hw.SupportsEncode(codec, 8) || hw.SupportsEncode(codec, 10) {
			return codec + "_" + suffix
		}
	}
	return "h264_" + suffix
}

func makeSingleFrameProbe(args []string) []string {
	out := append([]string(nil), args...)
	for i := 0; i < len(out)-1; i++ {
		if out[i] == "-frames:v" {
			out[i+1] = "1"
			break
		}
	}
	return out
}

func buildLibplaceboHDRWarmupArgs(devicePath string) []string {
	args := []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "error",
	}
	dev := strings.TrimSpace(devicePath)
	if strings.HasPrefix(dev, "/dev/dri/") {
		args = append(args,
			"-init_hw_device", "drm=warmdrm:"+dev,
			"-init_hw_device", "vulkan=warmvk@warmdrm",
			"-filter_hw_device", "warmvk",
		)
	} else {
		args = append(args,
			"-init_hw_device", "vulkan=warmvk",
			"-filter_hw_device", "warmvk",
		)
	}
	args = append(args,
		"-f", "lavfi",
		"-i", "color=c=black:s=256x144:d=0.1:r=25",
		"-vf", "format=yuv420p10le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc:range=tv,libplacebo=format=nv12:colorspace=bt709:color_primaries=bt709:color_trc=bt709:range=tv:apply_dolbyvision=0:tonemapping=bt.2390:peak_detect=0",
		"-frames:v", "1",
		"-f", "null",
		"-",
	)
	return args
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
	case ffmpeg.BackendNVENC, ffmpeg.BackendCUDA:
		return ffmpeg.BackendCUDA
	case ffmpeg.BackendVAAPI:
		return ffmpeg.BackendVAAPI
	case ffmpeg.BackendQSV:
		return ffmpeg.BackendQSV
	case ffmpeg.BackendVulkan:
		return ffmpeg.BackendVulkan
	default:
		return ffmpeg.BackendSoftware
	}
}
