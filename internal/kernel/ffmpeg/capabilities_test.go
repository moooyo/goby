package ffmpeg

import "testing"

func TestSelectBackendNVENCAndQSVGPUFilters(t *testing.T) {
	t.Run("NVENC selects GPU BackendCUDA filtering when ScaleCUDA is probed true", func(t *testing.T) {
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
		if sel.Decode != BackendCUDA || sel.Filter != BackendCUDA || sel.Encode != BackendNVENC {
			t.Fatalf("SelectBackend NVENC = %+v, want Decode=cuda Filter=cuda Encode=nvenc", sel)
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

func TestSelectBackendDolbyVisionProfilesAndTonemapCUDA(t *testing.T) {
	vaapiHW := HardwareMatrix{
		Backend:    BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Vendor:     VendorAMD,
		Decode:     []CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}}},
		Encode:     []CodecCap{{Codec: "h264", MaxBitDepth: 8}, {Codec: "hevc", MaxBitDepth: 10}},
		Filters:    FilterCap{ScaleVAAPI: true, VulkanLibplacebo: true},
	}

	t.Run("DoVi Profile 8.1 and Profile 7 allow PreserveHDR with zero-copy VA-API", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			profile  int
			compatID int
		}{
			{"P8.1", 8, 1},
			{"P7", 7, 6},
		} {
			sel := vaapiHW.SelectBackend(BackendRequest{
				SourceCodec:    "hevc",
				SourceBitDepth: 10,
				SourceHDR:      HDRDolbyVision,
				DVProfile:      tc.profile,
				DVBLCompatID:   tc.compatID,
				PreserveHDR:    true,
				TargetCodec:    "hevc",
				TargetBitDepth: 10,
			})
			if sel.Decode != BackendVAAPI || sel.Filter != BackendVAAPI || sel.Encode != BackendVAAPI || !sel.ZeroCopyVAAPI {
				t.Fatalf("%s PreserveHDR: got %+v, want zero-copy VAAPI", tc.name, sel)
			}
		}
	})

	t.Run("DoVi Profile 5 and unknown Profile 0 reject PreserveHDR and force SW decode + Vulkan tonemap", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			profile  int
			compatID int
		}{
			{"P5", 5, 0},
			{"Unknown_P0", 0, 0},
		} {
			sel := vaapiHW.SelectBackend(BackendRequest{
				SourceCodec:    "hevc",
				SourceBitDepth: 10,
				SourceHDR:      HDRDolbyVision,
				DVProfile:      tc.profile,
				DVBLCompatID:   tc.compatID,
				PreserveHDR:    true,
				TargetCodec:    "hevc",
				TargetBitDepth: 10,
			})
			if sel.Decode != BackendSoftware || sel.Filter != BackendVulkan || sel.Encode != BackendVAAPI {
				t.Fatalf("%s PreserveHDR rejected: got %+v, want Decode=software Filter=vulkan Encode=vaapi", tc.name, sel)
			}
		}
	})

	t.Run("NVIDIA TonemapCUDA routes HDR10/HLG to zero-copy BackendCUDA and keeps DoVi on Vulkan", func(t *testing.T) {
		nvHW := HardwareMatrix{
			Backend: BackendNVENC,
			Vendor:  VendorNVIDIA,
			Decode:  []CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}}},
			Encode:  []CodecCap{{Codec: "h264", MaxBitDepth: 8}},
			Filters: FilterCap{ScaleCUDA: true, TonemapCUDA: true, VulkanLibplacebo: true},
		}
		selHDR10 := nvHW.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceHDR:      HDR10,
			TargetCodec:    "h264",
			TargetBitDepth: 8,
		})
		if selHDR10.Decode != BackendCUDA || selHDR10.Filter != BackendCUDA || selHDR10.Encode != BackendNVENC {
			t.Fatalf("HDR10 TonemapCUDA = %+v, want Decode=cuda Filter=cuda Encode=nvenc", selHDR10)
		}

		selDV := nvHW.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceHDR:      HDRDolbyVision,
			DVProfile:      8,
			DVBLCompatID:   1,
			TargetCodec:    "h264",
			TargetBitDepth: 8,
		})
		if selDV.Decode != BackendSoftware || selDV.Filter != BackendVulkan || selDV.Encode != BackendNVENC {
			t.Fatalf("DoVi on NVENC = %+v, want Decode=software Filter=vulkan Encode=nvenc", selDV)
		}
	})
}
