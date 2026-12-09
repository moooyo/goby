package compute

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
)

func TestProbeHardwareIndependentDecodeAndEncode(t *testing.T) {
	t.Run("asymmetric GPU: AV1 10-bit decode without AV1 encode, HEVC 8-bit encode only", func(t *testing.T) {
		var sawDecodeSampleStdin bool
		runner := func(_ context.Context, args []string, stdin []byte) ([]byte, error) {
			joined := strings.Join(args, " ")

			// Synthetic sample generation commands output to pipe:1.
			if len(args) > 0 && args[len(args)-1] == "pipe:1" {
				return []byte("synthetic-matroska-sample"), nil
			}

			// Hardware decode probes read from pipe:0 with hwdownload.
			if strings.Contains(joined, "-hwaccel vaapi") && strings.Contains(joined, "-i pipe:0") {
				if len(stdin) > 0 {
					sawDecodeSampleStdin = true
				}
				// Supports h264 8-bit, hevc 8/10-bit, AND av1 8/10-bit decode.
				if strings.Contains(joined, "-c:v h264") && strings.Contains(joined, "hwdownload,format=nv12") {
					return nil, nil
				}
				if strings.Contains(joined, "-c:v hevc") {
					return nil, nil
				}
				if strings.Contains(joined, "-c:v av1") {
					return nil, nil
				}
				return nil, errors.New("unsupported decode")
			}

			// Hardware encode probes: h264 8-bit + hevc 8-bit ONLY (no hevc 10-bit, no av1 encode).
			if strings.Contains(joined, "h264_vaapi") {
				return nil, nil
			}
			if strings.Contains(joined, "hevc_vaapi") && strings.Contains(joined, "format=nv12") {
				return nil, nil
			}
			if strings.Contains(joined, "libplacebo") {
				return nil, nil
			}
			return nil, errors.New("unsupported probe")
		}

		hw := ProbeHardwareWithRunner(context.Background(), runner, ffmpeg.BackendVAAPI, "/dev/dri/renderD128")
		if !sawDecodeSampleStdin {
			t.Fatal("expected synthetic Matroska sample bytes to be fed to decode probe stdin")
		}
		if hw.Backend != ffmpeg.BackendVAAPI {
			t.Fatalf("backend = %q, want vaapi", hw.Backend)
		}

		// Encode matrix: h264 8-bit, hevc 8-bit ONLY (NOT 10-bit), NO av1.
		if !hw.SupportsEncode("h264", 8) {
			t.Fatal("expected h264 8-bit encode support")
		}
		if !hw.SupportsEncode("hevc", 8) || hw.SupportsEncode("hevc", 10) {
			t.Fatalf("expected hevc encode max 8-bit only, got encode=%+v", hw.Encode)
		}
		if hw.SupportsEncode("av1", 8) || hw.SupportsEncode("av1", 10) {
			t.Fatalf("expected NO av1 encode support, got encode=%+v", hw.Encode)
		}

		// Decode matrix: h264 8-bit, hevc 10-bit, AND av1 10-bit!
		if !hw.SupportsDecode("h264", 8, ffmpeg.Chroma420) {
			t.Fatal("expected h264 8-bit decode support")
		}
		if !hw.SupportsDecode("hevc", 10, ffmpeg.Chroma420) {
			t.Fatal("expected hevc 10-bit decode support")
		}
		if !hw.SupportsDecode("av1", 10, ffmpeg.Chroma420) {
			t.Fatalf("expected asymmetric av1 10-bit decode support even without av1 encode, got decode=%+v", hw.Decode)
		}

		// Verify SelectBackend uses hardware AV1 10-bit decode -> VA-API H.264 8-bit encode!
		sel := hw.SelectBackend(ffmpeg.BackendRequest{
			SourceCodec:    "av1",
			SourceBitDepth: 10,
			SourceChroma:   ffmpeg.Chroma420,
			TargetCodec:    "h264",
			TargetBitDepth: 8,
		})
		if sel.Decode != ffmpeg.BackendVAAPI || sel.Encode != ffmpeg.BackendVAAPI {
			t.Fatalf("expected VAAPI decode + VAAPI encode for AV1 10-bit -> H.264 8-bit, got %+v", sel)
		}
	})

	t.Run("encode-only H.264 without AV1 decode does not falsely advertise AV1 decode", func(t *testing.T) {
		runner := func(_ context.Context, args []string, _ []byte) ([]byte, error) {
			joined := strings.Join(args, " ")
			if len(args) > 0 && args[len(args)-1] == "pipe:1" {
				return []byte("sample"), nil
			}
			if strings.Contains(joined, "h264_nvenc") {
				return nil, nil
			}
			if strings.Contains(joined, "-hwaccel cuda") && strings.Contains(joined, "-c:v h264") {
				return nil, nil
			}
			return nil, errors.New("unsupported")
		}

		hw := ProbeHardwareWithRunner(context.Background(), runner, ffmpeg.BackendCUDA, "0")
		if hw.Backend != ffmpeg.BackendNVENC || hw.Vendor != ffmpeg.VendorNVIDIA {
			t.Fatalf("expected normalized nvenc/nvidia, got backend=%q vendor=%q", hw.Backend, hw.Vendor)
		}
		if !hw.SupportsEncode("h264", 8) || !hw.SupportsDecode("h264", 8, ffmpeg.Chroma420) {
			t.Fatalf("expected h264 encode+decode, got enc=%+v dec=%+v", hw.Encode, hw.Decode)
		}
		if hw.SupportsDecode("av1", 8, ffmpeg.Chroma420) || hw.SupportsDecode("hevc", 8, ffmpeg.Chroma420) {
			t.Fatalf("unexpected false decode caps: %+v", hw.Decode)
		}
	})

	t.Run("QSV 10-bit encode and decode probe sets Intel vendor", func(t *testing.T) {
		runner := func(_ context.Context, args []string, _ []byte) ([]byte, error) {
			joined := strings.Join(args, " ")
			if len(args) > 0 && args[len(args)-1] == "pipe:1" {
				return []byte("sample"), nil
			}
			if strings.Contains(joined, "hevc_qsv") {
				return nil, nil
			}
			if strings.Contains(joined, "-hwaccel qsv") && strings.Contains(joined, "-c:v hevc") {
				return nil, nil
			}
			return nil, errors.New("unsupported")
		}
		hw := ProbeHardwareWithRunner(context.Background(), runner, ffmpeg.BackendQSV, "")
		if hw.Backend != ffmpeg.BackendQSV || hw.Vendor != ffmpeg.VendorIntel || hw.DevicePath != "/dev/dri/renderD128" {
			t.Fatalf("unexpected QSV matrix: %+v", hw)
		}
		if !hw.SupportsEncode("hevc", 10) || !hw.SupportsDecode("hevc", 10, ffmpeg.Chroma420) {
			t.Fatalf("expected QSV hevc 10-bit encode+decode: %+v", hw)
		}
	})

	t.Run("missing ffmpeg binary or software backend falls back safely", func(t *testing.T) {
		if hw := ProbeHardware(context.Background(), "/nonexistent/ffmpeg-xyz", ffmpeg.BackendVAAPI, "/dev/dri/renderD128"); hw.Backend != ffmpeg.BackendSoftware {
			t.Fatalf("missing ffmpeg backend = %q, want software", hw.Backend)
		}
		if hw := ProbeHardware(context.Background(), "ffmpeg", ffmpeg.BackendSoftware, ""); hw.Backend != ffmpeg.BackendSoftware {
			t.Fatalf("software backend = %q, want software", hw.Backend)
		}
	})
}
