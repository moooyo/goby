package ffmpeg

import "testing"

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
