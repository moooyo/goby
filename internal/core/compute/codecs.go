package compute

import (
	"context"
	"os"
	"os/exec"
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

// ProbeServerVideoCodecs returns locally compiled Rust media engine video encoders.
func ProbeServerVideoCodecs(ctx context.Context, helperBin string) []string {
	_, localCodecs := ProbeHardwareWithEncoders(ctx, helperBin, hwspec.BackendSoftware, "")
	return MergeVideoCodecs(localCodecs)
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

// ResolveLocalHelperBin resolves the configured goby-media-worker binary path,
// falling back to GOBY_MEDIA_WORKER_BIN and PATH discovery when configuredBin is empty.
func ResolveLocalHelperBin(configuredBin string) string {
	if explicit := strings.TrimSpace(configuredBin); explicit != "" {
		return explicit
	}
	if envBin := strings.TrimSpace(os.Getenv("GOBY_MEDIA_WORKER_BIN")); envBin != "" {
		return envBin
	}
	if found, err := exec.LookPath("goby-media-worker"); err == nil {
		return found
	}
	return ""
}
