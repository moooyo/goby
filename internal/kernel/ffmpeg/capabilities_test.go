package ffmpeg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestSelectBackendNVENCAndQSVGPUFilters(t *testing.T) {
	t.Run("NVENC selects GPU BackendNVENC filtering when ScaleCUDA is probed true", func(t *testing.T) {
		hw := HardwareMatrix{
			Backend:    BackendNVENC,
			DevicePath: "0",
			Vendor:     VendorNVIDIA,
			Decode:     []CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}}},
			Encode:     []CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{Chroma420}}},
			Filters:    FilterCap{ScaleCUDA: true},
		}
		sel := hw.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceChroma:   Chroma420,
			TargetCodec:    "h264",
			TargetBitDepth: 8,
		})
		if sel.Decode != BackendCUDA || sel.Filter != BackendNVENC || sel.Encode != BackendNVENC {
			t.Fatalf("SelectBackend NVENC = %+v, want Decode=cuda Filter=nvenc Encode=nvenc", sel)
		}

		// Subtitle burn-in forces software filter even when ScaleCUDA is true.
		selBurn := hw.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceChroma:   Chroma420,
			TargetCodec:    "h264",
			TargetBitDepth: 8,
			BurnSubtitle:   true,
		})
		if selBurn.Filter != BackendSoftware {
			t.Fatalf("SelectBackend NVENC with burn-in filter = %q, want software", selBurn.Filter)
		}

		// ScaleCUDA=false stays on software filter.
		hw.Filters.ScaleCUDA = false
		selNoScale := hw.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceChroma:   Chroma420,
			TargetCodec:    "h264",
			TargetBitDepth: 8,
		})
		if selNoScale.Filter != BackendSoftware {
			t.Fatalf("SelectBackend NVENC ScaleCUDA=false filter = %q, want software", selNoScale.Filter)
		}
	})

	t.Run("QSV selects GPU BackendQSV filtering when ScaleQSV is probed true", func(t *testing.T) {
		hw := HardwareMatrix{
			Backend:    BackendQSV,
			DevicePath: "/dev/dri/renderD128",
			Vendor:     VendorIntel,
			Decode:     []CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}}},
			Encode:     []CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}}},
			Filters:    FilterCap{ScaleQSV: true},
		}
		sel := hw.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceChroma:   Chroma420,
			TargetCodec:    "hevc",
			TargetBitDepth: 10,
		})
		if sel.Decode != BackendQSV || sel.Filter != BackendQSV || sel.Encode != BackendQSV {
			t.Fatalf("SelectBackend QSV = %+v, want Decode=qsv Filter=qsv Encode=qsv", sel)
		}

		hw.Filters.ScaleQSV = false
		selNoScale := hw.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceChroma:   Chroma420,
			TargetCodec:    "hevc",
			TargetBitDepth: 10,
		})
		if selNoScale.Filter != BackendSoftware {
			t.Fatalf("SelectBackend QSV ScaleQSV=false filter = %q, want software", selNoScale.Filter)
		}
	})
}

func TestStaticDecodeProbeSamplesAndZeroSoftwareEncoderReliance(t *testing.T) {
	cases := []struct {
		codec    string
		bitDepth int
		wantFmt  string
		wantHdr  []byte
	}{
		{codec: "h264", bitDepth: 8, wantFmt: "h264", wantHdr: []byte{0x00, 0x00, 0x00, 0x01}},
		{codec: "hevc", bitDepth: 8, wantFmt: "hevc", wantHdr: []byte{0x00, 0x00, 0x00, 0x01}},
		{codec: "hevc", bitDepth: 10, wantFmt: "hevc", wantHdr: []byte{0x00, 0x00, 0x00, 0x01}},
		{codec: "av1", bitDepth: 8, wantFmt: "ivf", wantHdr: []byte("DKIF")},
		{codec: "av1", bitDepth: 10, wantFmt: "ivf", wantHdr: []byte("DKIF")},
		{codec: "vp9", bitDepth: 8, wantFmt: "ivf", wantHdr: []byte("DKIF")},
		{codec: "vp9", bitDepth: 10, wantFmt: "ivf", wantHdr: []byte("DKIF")},
		{codec: "mpeg2video", bitDepth: 8, wantFmt: "mpegvideo", wantHdr: []byte{0x00, 0x00, 0x01, 0xb3}},
	}
	for _, tc := range cases {
		fmtName, sample, ok := StaticDecodeProbeSample(tc.codec, tc.bitDepth)
		if !ok {
			t.Fatalf("StaticDecodeProbeSample(%s, %d) returned ok=false", tc.codec, tc.bitDepth)
		}
		if fmtName != tc.wantFmt {
			t.Fatalf("StaticDecodeProbeSample(%s, %d) format = %q, want %q", tc.codec, tc.bitDepth, fmtName, tc.wantFmt)
		}
		if !bytes.HasPrefix(sample, tc.wantHdr) {
			t.Fatalf("StaticDecodeProbeSample(%s, %d) prefix = %x, want %x", tc.codec, tc.bitDepth, sample[:min(len(sample), 4)], tc.wantHdr)
		}
	}

	// Verify ProbeHardwareWithRunner NEVER invokes libx265/libaom-av1/libsvtav1
	// and accurately probes HEVC/VP9/MPEG-2/AV1/H.264 decode using static samples.
	seenCodecs := make(map[string]bool)
	runner := func(_ context.Context, args []string, stdin []byte) ([]byte, error) {
		joined := strings.Join(args, " ")
		for _, swEnc := range []string{"libx264", "libx265", "libaom-av1", "libsvtav1"} {
			if strings.Contains(joined, swEnc) {
				t.Errorf("decode probe must not invoke software encoder %q: %s", swEnc, joined)
			}
		}
		if strings.Contains(joined, "-hwaccel vaapi") && strings.Contains(joined, "-i pipe:0") {
			if len(stdin) == 0 {
				t.Errorf("decode probe received empty stdin for: %s", joined)
			}
			for _, codec := range []string{"h264", "hevc", "av1", "vp9", "mpeg2video"} {
				if strings.Contains(joined, "-c:v "+codec) {
					seenCodecs[codec] = true
					return nil, nil
				}
			}
		}
		if strings.Contains(joined, "h264_vaapi") {
			return nil, nil
		}
		return nil, errors.New("unsupported")
	}

	hw := ProbeHardwareWithRunner(context.Background(), runner, BackendVAAPI, "/dev/dri/renderD128")
	for _, want := range []string{"h264", "hevc", "av1", "vp9", "mpeg2video"} {
		if !seenCodecs[want] {
			t.Fatalf("expected static decode probe to test %q", want)
		}
		if !hw.SupportsDecode(want, 8, Chroma420) {
			t.Fatalf("expected hardware decode support for %q 8-bit, got %+v", want, hw.Decode)
		}
	}
	if !hw.SupportsDecode("hevc", 10, Chroma420) || !hw.SupportsDecode("vp9", 10, Chroma420) || !hw.SupportsDecode("av1", 10, Chroma420) {
		t.Fatalf("expected 10-bit decode support for hevc/vp9/av1, got %+v", hw.Decode)
	}
}

func TestProbeHardwareMicroProbesReverseHWMapScaleCUDAAndScaleQSV(t *testing.T) {
	t.Run("VA-API reverse hwmap requires non-blank luma output", func(t *testing.T) {
		runWithReverseOut := func(reverseOut []byte, reverseErr error) HardwareMatrix {
			runner := func(_ context.Context, args []string, _ []byte) ([]byte, error) {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "hwmap=derive_device=vaapi:reverse=1") {
					return reverseOut, reverseErr
				}
				if strings.Contains(joined, "h264_vaapi") || strings.Contains(joined, "libplacebo") {
					return nil, nil
				}
				return nil, errors.New("unsupported")
			}
			return ProbeHardwareWithRunner(context.Background(), runner, BackendVAAPI, "/dev/dri/renderD128")
		}

		// 1. Valid non-blank NV12 white frame (Y=235, UV=128) -> VAAPIVulkanReverseHWMap=true.
		whiteNV12 := append(bytes.Repeat([]byte{235}, 128*72), bytes.Repeat([]byte{128}, 128*72/2)...)
		hwOK := runWithReverseOut(whiteNV12, nil)
		if !hwOK.Filters.VAAPIVulkanReverseHWMap {
			t.Fatalf("expected VAAPIVulkanReverseHWMap=true for valid non-blank NV12 output, got %+v", hwOK.Filters)
		}

		// Verify JSON round-trip preserves new FilterCap fields.
		raw, err := json.Marshal(hwOK)
		if err != nil {
			t.Fatalf("marshal HardwareMatrix: %v", err)
		}
		var roundTripped HardwareMatrix
		if err := json.Unmarshal(raw, &roundTripped); err != nil {
			t.Fatalf("unmarshal HardwareMatrix: %v", err)
		}
		if !roundTripped.Filters.VAAPIVulkanReverseHWMap {
			t.Fatalf("VAAPIVulkanReverseHWMap lost across JSON round-trip: %+v", roundTripped.Filters)
		}

		// 2. All-zero frame -> blank -> VAAPIVulkanReverseHWMap=false.
		hwZero := runWithReverseOut(make([]byte, 128*72*3/2), nil)
		if hwZero.Filters.VAAPIVulkanReverseHWMap {
			t.Fatalf("expected VAAPIVulkanReverseHWMap=false for all-zero output")
		}

		// 3. TV-black NV12 frame (Y=16, UV=128) -> blank -> VAAPIVulkanReverseHWMap=false.
		tvBlackNV12 := append(bytes.Repeat([]byte{16}, 128*72), bytes.Repeat([]byte{128}, 128*72/2)...)
		hwBlack := runWithReverseOut(tvBlackNV12, nil)
		if hwBlack.Filters.VAAPIVulkanReverseHWMap {
			t.Fatalf("expected VAAPIVulkanReverseHWMap=false for TV-black NV12 output")
		}

		// 4. Driver failure (e.g. AMD RADV gfx1150) -> VAAPIVulkanReverseHWMap=false.
		hwErr := runWithReverseOut(nil, errors.New("target->texture.renderable failed"))
		if hwErr.Filters.VAAPIVulkanReverseHWMap {
			t.Fatalf("expected VAAPIVulkanReverseHWMap=false on driver error")
		}
	})

	t.Run("NVENC probes scale_cuda and falls back to scale_npp", func(t *testing.T) {
		for _, okFilter := range []string{"scale_cuda", "scale_npp"} {
			runner := func(_ context.Context, args []string, _ []byte) ([]byte, error) {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "h264_nvenc") || strings.Contains(joined, okFilter) {
					return nil, nil
				}
				return nil, errors.New("unsupported")
			}
			hw := ProbeHardwareWithRunner(context.Background(), runner, BackendNVENC, "0")
			if !hw.Filters.ScaleCUDA {
				t.Fatalf("expected ScaleCUDA=true when %s succeeds, got %+v", okFilter, hw.Filters)
			}
		}
	})

	t.Run("QSV probes scale_qsv", func(t *testing.T) {
		runner := func(_ context.Context, args []string, _ []byte) ([]byte, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "h264_qsv") || strings.Contains(joined, "scale_qsv") {
				return nil, nil
			}
			return nil, errors.New("unsupported")
		}
		hw := ProbeHardwareWithRunner(context.Background(), runner, BackendQSV, "/dev/dri/renderD128")
		if !hw.Filters.ScaleQSV {
			t.Fatalf("expected ScaleQSV=true when scale_qsv succeeds, got %+v", hw.Filters)
		}
	})
}
