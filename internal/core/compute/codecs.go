package compute

import (
	"context"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/platform/bus"
)

const defaultServerVideoCodecsTTL = 5 * time.Second

// ServerVideoCodecProvider dynamically unions local probed encoders (software +
// local GPU hardware) with live healthy remote compute_workers encode
// capabilities, caching briefly and invalidating immediately on TopicWorkerState
// so GPU workers that start AFTER goby are immediately visible to PlaybackPlanner.
type ServerVideoCodecProvider struct {
	localCodecs []string
	registry    *WorkerRegistry
	now         func() time.Time
	ttl         time.Duration

	mu       sync.Mutex
	cached   []string
	cachedAt time.Time
	unsub    func()
}

// NewServerVideoCodecProvider constructs a ServerVideoCodecProvider subscribed
// to bus.TopicWorkerState for immediate cache invalidation when workers join or drain.
func NewServerVideoCodecProvider(
	localSWEncoders []string,
	localHW ffmpeg.HardwareMatrix,
	registry *WorkerRegistry,
	eventBus bus.Bus,
	now func() time.Time,
) *ServerVideoCodecProvider {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	baseLocal := MergeHardwareEncodeCodecs(localSWEncoders, localHW)
	p := &ServerVideoCodecProvider{
		localCodecs: baseLocal,
		registry:    registry,
		now:         now,
		ttl:         defaultServerVideoCodecsTTL,
	}
	if eventBus != nil {
		p.unsub = eventBus.Subscribe(bus.TopicWorkerState, func(context.Context, bus.Event) {
			p.Invalidate()
		})
	}
	return p
}

// Invalidate clears the cached cluster codec union so the next Codecs() call
// queries live worker capabilities immediately.
func (p *ServerVideoCodecProvider) Invalidate() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.cachedAt = time.Time{}
	p.mu.Unlock()
}

// Close detaches the bus.TopicWorkerState subscription cleanly.
func (p *ServerVideoCodecProvider) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	unsub := p.unsub
	p.unsub = nil
	p.mu.Unlock()
	if unsub != nil {
		unsub()
	}
}

// Codecs returns the live canonical union of local and healthy remote worker
// video encode codecs.
func (p *ServerVideoCodecProvider) Codecs() []string {
	if p == nil {
		return nil
	}
	now := p.now()
	p.mu.Lock()
	if !p.cachedAt.IsZero() && now.Sub(p.cachedAt) < p.ttl {
		out := append([]string(nil), p.cached...)
		p.mu.Unlock()
		return out
	}
	p.mu.Unlock()

	var clusterCodecs []string
	if p.registry != nil {
		qCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		clusterCodecs = p.registry.ClusterVideoCodecs(qCtx)
		cancel()
	}
	merged := MergeVideoCodecs(p.localCodecs, clusterCodecs)

	p.mu.Lock()
	p.cached = merged
	p.cachedAt = p.now()
	out := append([]string(nil), merged...)
	p.mu.Unlock()
	return out
}

// MergeHardwareEncodeCodecs appends verified hardware encode codecs from hw
// onto swCodecs without duplicates.
func MergeHardwareEncodeCodecs(swCodecs []string, hw ffmpeg.HardwareMatrix) []string {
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

// ProbeServerVideoCodecs returns the canonical union of locally compiled Rust
// media engine video encoders and active remote compute workers' verified
// hardware encoders.
func ProbeServerVideoCodecs(ctx context.Context, helperBin string, registry *WorkerRegistry) []string {
	_, localCodecs := ProbeHardwareWithEncoders(ctx, helperBin, ffmpeg.BackendSoftware, "")
	var clusterCodecs []string
	if registry != nil {
		clusterCodecs = registry.ClusterVideoCodecs(ctx)
	}
	return MergeVideoCodecs(localCodecs, clusterCodecs)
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

// ResolveLocalHelperBin resolves the configured goby-gpu-helper binary path,
// falling back to PATH discovery when configuredBin is empty.
func ResolveLocalHelperBin(configuredBin string) string {
	if explicit := strings.TrimSpace(configuredBin); explicit != "" {
		return explicit
	}
	if found, err := exec.LookPath("goby-gpu-helper"); err == nil {
		return found
	}
	return ""
}
