package main

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
)

// WarmupResult reports the outcome of GPU shader and hardware encoder pre-warming.
type WarmupResult = gpupool.WarmupResult

type warmupRunner = gpupool.WarmupRunner

// DefaultGPUCacheDir returns the default persistent GPU shader cache directory
// inside the system temporary directory.
func DefaultGPUCacheDir() string {
	return gpupool.DefaultGPUCacheDir()
}

// PrepareGPUCacheEnv creates the persistent Mesa and libplacebo shader cache
// directories with 0o700 permissions and returns the resolved root directory
// plus an environment variable overlay suitable for exec.Cmd.Env.
func PrepareGPUCacheEnv(cacheDir string) (resolvedDir string, env []string, err error) {
	return gpupool.PrepareGPUCacheEnv(cacheDir)
}

// ApplyGPUCacheEnv prepares the persistent GPU shader cache directories and
// applies the cache environment variables to the current worker process so both
// resident helpers and CLI FFmpeg fallback share the same disk shader cache.
func ApplyGPUCacheEnv(cacheDir string) (resolvedDir string, env []string, err error) {
	return gpupool.ApplyGPUCacheEnv(cacheDir)
}

// WarmupGPUCaches prepares the persistent shader cache directory and runs
// bounded 1-frame pre-warm compiles in parallel for the primary hardware encoder
// and (when supported) HDR10 PQ -> BT.709 Vulkan libplacebo tone-mapping.
func WarmupGPUCaches(ctx context.Context, ffmpegBin string, hw ffmpeg.HardwareMatrix, cacheDir string) WarmupResult {
	return gpupool.WarmupGPUCaches(ctx, ffmpegBin, hw, cacheDir)
}

func warmupGPUCachesWithRunner(
	ctx context.Context,
	run warmupRunner,
	hw ffmpeg.HardwareMatrix,
	resolvedDir string,
	envOverlay []string,
) WarmupResult {
	return gpupool.WarmupGPUCachesWithRunner(ctx, run, hw, resolvedDir, envOverlay)
}

func mergeEnv(base, overlay []string) []string {
	return gpupool.MergeEnv(base, overlay)
}
