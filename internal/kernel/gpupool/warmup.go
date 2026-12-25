package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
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

// WarmupGPUCaches prepares the persistent shader cache directory and invokes
// `goby-media-worker --warmup` to pre-warm primary hardware encoder contexts and
// Vulkan libplacebo shaders directly in-process via libav.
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
		for _, candidate := range []string{"goby-video-worker", "goby-media-worker"} {
			if found, lookErr := exec.LookPath(candidate); lookErr == nil {
				bin = found
				break
			}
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
	cmd.Env = SanitizedHelperEnv(envOverlay)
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

var helperEnvExactAllowlist = map[string]struct{}{
	"PATH":                           {},
	"LD_LIBRARY_PATH":                {},
	"HOME":                           {},
	"TMPDIR":                         {},
	"XDG_CACHE_HOME":                 {},
	"XDG_RUNTIME_DIR":                {},
	"TZ":                             {},
	"LANG":                           {},
	"LC_ALL":                         {},
	"LC_CTYPE":                       {},
	"SSL_CERT_FILE":                  {},
	"SSL_CERT_DIR":                   {},
	"GOBY_GPU_CACHE_DIR":             {},
	"GOBY_QSV_LOW_POWER":             {},
	"GOBY_VIDEO_PIPELINE":            {},
	"GOBY_PLACEBO_ALLOW_SW_VULKAN":   {},
	"GOBY_PLACEBO_PRESET":            {},
	"GOBY_HELPER_IDLE_VRAM_TTL_SECS": {},
	"GOBY_AUDIO_SESSION_POOL_CAP":    {},
	"RUST_BACKTRACE":                 {},
	"RUST_LOG":                       {},
}

var helperEnvPrefixAllowlist = [...]string{
	"LIBVA_",
	"MESA_",
	"NVIDIA_",
	"VK_",
	"CUDA_",
	"__GL_",
	"INTEL_",
	"ONEVPL_",
	"MFX_",
	"VDPAU_",
	"DRM_",
	"AMD_",
	"RADV_",
	"ANV_",
	"GALLIUM_",
	"VAAPI_",
	"ASAN_",
	"UBSAN_",
}

func isAllowedHelperEnvKey(key string) bool {
	if _, ok := helperEnvExactAllowlist[key]; ok {
		return true
	}
	for _, prefix := range helperEnvPrefixAllowlist {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// SanitizedHelperEnv constructs a child process environment for native media
// workers strictly from an explicit allowlist of parent environment variables
// (preventing database, S3, ticket, metrics, and API secrets from leaking into
// native C/Rust child processes), overlaid with extra entries. Always returns a
// non-nil slice so exec.Cmd never falls back to inheriting os.Environ().
func SanitizedHelperEnv(extra []string) []string {
	parent := os.Environ()
	filtered := make([]string, 0, len(extra)+16)
	for _, kv := range parent {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || !isAllowedHelperEnvKey(k) {
			continue
		}
		filtered = append(filtered, kv)
	}
	return MergeEnv(filtered, extra)
}

var selfTestMockEnvPrefixes = [...]string{
	"GO_WANT_",
	"GO_GPUPOOL_MOCK_",
	"GO_COMPUTE_CRASH_",
	"GO_RUST_PROBE_MOCK_",
	"GO_NODE_WARM_HELPER_",
	"GOBY_TEST_",
}

// selfTestHelperMockEnv forwards only non-secret Go test harness mock switches
// when a `go test` binary self-executes via os.Args[0] with -test.run. Always
// returns nil in production binaries (where flag.Lookup("test.v") is nil).
func selfTestHelperMockEnv(helperBin string, helperArgs []string) []string {
	if flag.Lookup("test.v") == nil || len(os.Args) == 0 || helperBin != os.Args[0] {
		return nil
	}
	hasTestRun := false
	for _, arg := range helperArgs {
		if strings.HasPrefix(arg, "-test.run") {
			hasTestRun = true
			break
		}
	}
	if !hasTestRun {
		return nil
	}
	var out []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		for _, prefix := range selfTestMockEnvPrefixes {
			if strings.HasPrefix(k, prefix) {
				out = append(out, kv)
				break
			}
		}
	}
	return out
}

// MergeEnv overlays key=value entries on top of base without duplicating keys.
func MergeEnv(base, overlay []string) []string {
	if len(overlay) == 0 {
		out := make([]string, len(base))
		copy(out, base)
		return out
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
