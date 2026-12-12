package main

import (
	"context"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
)

// WarmupResult reports the outcome of GPU shader and hardware encoder pre-warming.
type WarmupResult = gpupool.WarmupResult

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
// applies the cache environment variables to the current worker process.
func ApplyGPUCacheEnv(cacheDir string) (resolvedDir string, env []string, err error) {
	return gpupool.ApplyGPUCacheEnv(cacheDir)
}

// WarmupGPUCaches prepares the persistent shader cache directory and invokes
// `goby-gpu-helper --warmup` to pre-warm hardware encoders and Vulkan libplacebo
// shaders in-process (zero CLI ffmpeg forks).
func WarmupGPUCaches(ctx context.Context, helperBin string, hw ffmpeg.HardwareMatrix, cacheDir string) WarmupResult {
	return gpupool.WarmupGPUCaches(ctx, helperBin, hw, cacheDir)
}

func mergeEnv(base, overlay []string) []string {
	return gpupool.MergeEnv(base, overlay)
}
