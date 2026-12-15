package compute

import (
	"context"
	"testing"

	"github.com/moooyo/goby/internal/kernel/hwspec"
)

func TestProbeHardwareFallbackToSoftware(t *testing.T) {
	if hw := ProbeHardware(context.Background(), "/nonexistent/goby-media-worker-xyz", hwspec.BackendVAAPI, "/dev/dri/renderD128"); hw.Backend != hwspec.BackendSoftware {
		t.Fatalf("missing helper backend = %q, want software", hw.Backend)
	}
	if hw := ProbeHardware(context.Background(), "", hwspec.BackendSoftware, ""); hw.Backend != hwspec.BackendSoftware {
		t.Fatalf("software backend = %q, want software", hw.Backend)
	}
}
