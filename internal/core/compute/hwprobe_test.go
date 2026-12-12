package compute

import (
	"context"
	"testing"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
)

func TestProbeHardwareFallbackToSoftware(t *testing.T) {
	if hw := ProbeHardware(context.Background(), "/nonexistent/goby-gpu-helper-xyz", ffmpeg.BackendVAAPI, "/dev/dri/renderD128"); hw.Backend != ffmpeg.BackendSoftware {
		t.Fatalf("missing helper backend = %q, want software", hw.Backend)
	}
	if hw := ProbeHardware(context.Background(), "", ffmpeg.BackendSoftware, ""); hw.Backend != ffmpeg.BackendSoftware {
		t.Fatalf("software backend = %q, want software", hw.Backend)
	}
}
