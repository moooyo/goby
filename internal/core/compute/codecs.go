package compute

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/moooyo/goby/internal/kernel/hwspec"
)

// ServerVideoCodecProvider returns the canonical local video encode codecs
// probed from the local Rust media helper (software + local GPU hardware).
type ServerVideoCodecProvider struct {
	localCodecs []string
}

// NewServerVideoCodecProvider constructs a local ServerVideoCodecProvider.
func NewServerVideoCodecProvider(
	localSWEncoders []string,
	localHW hwspec.HardwareMatrix,
) *ServerVideoCodecProvider {
	return &ServerVideoCodecProvider{
		localCodecs: MergeVideoCodecs(MergeHardwareEncodeCodecs(localSWEncoders, localHW)),
	}
}

// Close is a no-op retained for lifecycle symmetry.
func (p *ServerVideoCodecProvider) Close() {}

// Codecs returns the local video encode codecs.
func (p *ServerVideoCodecProvider) Codecs() []string {
	if p == nil || len(p.localCodecs) == 0 {
		return nil
	}
	return append([]string(nil), p.localCodecs...)
}

// MergeHardwareEncodeCodecs appends verified hardware encode codecs from hw
// onto swCodecs without duplicates.
func MergeHardwareEncodeCodecs(swCodecs []string, hw hwspec.HardwareMatrix) []string {
	if len(hw.Encode) == 0 {
		return swCodecs
	}
	merged := append([]string(nil), swCodecs...)
	for _, capEntry := range hw.Encode {
		c := strings.ToLower(strings.TrimSpace(capEntry.Codec))
		if c != "" && !slices.Contains(merged, c) {
			merged = append(merged, c)
		}
	}
	return merged
}

// MergeVideoCodecs normalizes codec aliases and returns a deterministic union
// ordering h264, hevc, and av1 first followed by any remaining codecs sorted.
func MergeVideoCodecs(groups ...[]string) []string {
	seen := make(map[string]struct{}, 4)
	for _, group := range groups {
		for _, raw := range group {
			c := strings.ToLower(strings.TrimSpace(raw))
			switch c {
			case "":
				continue
			case "avc", "avc1":
				c = "h264"
			case "h265", "hev1", "hvc1":
				c = "hevc"
			case "av01":
				c = "av1"
			}
			seen[c] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for _, preferred := range []string{"h264", "hevc", "av1"} {
		if _, ok := seen[preferred]; ok {
			out = append(out, preferred)
			delete(seen, preferred)
		}
	}
	if len(seen) > 0 {
		rest := make([]string, 0, len(seen))
		for c := range seen {
			rest = append(rest, c)
		}
		sort.Strings(rest)
		out = append(out, rest...)
	}
	return out
}

func isExecutableFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

// ResolveWorkerBins resolves the split `goby-video-worker` and `goby-cpu-worker`
// binary paths from configuredBin, environment variables (`GOBY_VIDEO_WORKER_BIN`,
// `GOBY_CPU_WORKER_BIN`, `GOBY_MEDIA_WORKER_BIN`), sibling discovery, and PATH.
//
// When configuredBin points to a single custom/mock binary (e.g. Go test harnesses)
// with no sibling `goby-video-worker` / `goby-cpu-worker`, both returned paths
// fall back cleanly to configuredBin.
func ResolveWorkerBins(configuredBin string) (videoBin, cpuBin string) {
	explicit := strings.TrimSpace(configuredBin)
	if explicit == "" {
		explicit = strings.TrimSpace(os.Getenv("GOBY_MEDIA_WORKER_BIN"))
	}
	envVideo := strings.TrimSpace(os.Getenv("GOBY_VIDEO_WORKER_BIN"))
	envCPU := strings.TrimSpace(os.Getenv("GOBY_CPU_WORKER_BIN"))

	if explicit != "" {
		dir := filepath.Dir(explicit)
		base := filepath.Base(explicit)
		sibVideo := filepath.Join(dir, "goby-video-worker")
		sibCPU := filepath.Join(dir, "goby-cpu-worker")

		switch base {
		case "goby-video-worker":
			videoBin = explicit
			if envCPU != "" {
				cpuBin = envCPU
			} else if isExecutableFile(sibCPU) {
				cpuBin = sibCPU
			} else if found, err := exec.LookPath("goby-cpu-worker"); err == nil {
				cpuBin = found
			} else {
				cpuBin = explicit
			}
			return videoBin, cpuBin
		case "goby-cpu-worker":
			cpuBin = explicit
			if envVideo != "" {
				videoBin = envVideo
			} else if isExecutableFile(sibVideo) {
				videoBin = sibVideo
			} else if found, err := exec.LookPath("goby-video-worker"); err == nil {
				videoBin = found
			} else {
				videoBin = explicit
			}
			return videoBin, cpuBin
		default:
			if isExecutableFile(sibVideo) && isExecutableFile(sibCPU) {
				return sibVideo, sibCPU
			}
			videoBin = explicit
			cpuBin = explicit
			if envVideo != "" {
				videoBin = envVideo
			}
			if envCPU != "" {
				cpuBin = envCPU
			}
			return videoBin, cpuBin
		}
	}

	videoBin = envVideo
	cpuBin = envCPU
	if videoBin == "" {
		if found, err := exec.LookPath("goby-video-worker"); err == nil {
			videoBin = found
		}
	}
	if cpuBin == "" {
		if found, err := exec.LookPath("goby-cpu-worker"); err == nil {
			cpuBin = found
		}
	}
	if videoBin == "" && cpuBin == "" {
		if found, err := exec.LookPath("goby-media-worker"); err == nil {
			return found, found
		}
		return "", ""
	}
	if videoBin == "" {
		videoBin = cpuBin
	}
	if cpuBin == "" {
		cpuBin = videoBin
	}
	return videoBin, cpuBin
}

// ResolveLocalHelperBin resolves the configured video worker binary path
// (`goby-video-worker`, falling back to `goby-media-worker` when only a legacy
// single binary is present).
func ResolveLocalHelperBin(configuredBin string) string {
	videoBin, _ := ResolveWorkerBins(configuredBin)
	return videoBin
}
