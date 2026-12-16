package hwspec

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

func TestSelectBackendNativeVulkanVideo(t *testing.T) {
	vkHW := HardwareMatrix{
		Backend:    BackendVulkan,
		DevicePath: "/dev/dri/renderD128",
		Vendor:     VendorAMD,
		Decode: []CodecCap{
			{Codec: "h264", MaxBitDepth: 8, Chroma: []string{Chroma420}},
			{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}},
			{Codec: "av1", MaxBitDepth: 10, Chroma: []string{Chroma420}},
		},
		Encode: []CodecCap{
			{Codec: "h264", MaxBitDepth: 8, Chroma: []string{Chroma420}},
			{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}},
		},
		Filters: FilterCap{VulkanLibplacebo: true, VulkanYadif: true},
	}

	if !vkHW.SupportsEncode("h264", 8) || !vkHW.SupportsEncode("hevc", 10) {
		t.Fatalf("expected BackendVulkan to support h264 8-bit and hevc 10-bit encode")
	}
	if vkHW.SupportsEncode("av1", 10) {
		t.Fatalf("expected BackendVulkan av1 encode to be false when not probed")
	}

	// Progressive 10-bit HEVC -> 8-bit H.264 runs full zero-copy Vulkan Video.
	selProg := vkHW.SelectBackend(BackendRequest{
		SourceCodec:    "hevc",
		SourceBitDepth: 10,
		TargetCodec:    "h264",
		TargetBitDepth: 8,
		BurnSubtitle:   true,
	})
	if selProg.Decode != BackendVulkan || selProg.Filter != BackendVulkan || selProg.Encode != BackendVulkan {
		t.Fatalf("Vulkan progressive = %+v, want all vulkan", selProg)
	}

	// Interlaced MPEG-2 falls back to software decode while keeping Vulkan YADIF + Vulkan encode.
	selInt := vkHW.SelectBackend(BackendRequest{
		SourceCodec:      "mpeg2video",
		SourceBitDepth:   8,
		SourceInterlaced: true,
		TargetCodec:      "h264",
		TargetBitDepth:   8,
	})
	if selInt.Decode != BackendSoftware || selInt.Filter != BackendVulkan || selInt.Encode != BackendVulkan {
		t.Fatalf("Vulkan interlaced mpeg2 = %+v, want Decode=software Filter=vulkan Encode=vulkan", selInt)
	}

	// Dolby Vision Profile 5 forces software decode for RPU preservation + Vulkan libplacebo + Vulkan encode.
	selDV := vkHW.SelectBackend(BackendRequest{
		SourceCodec:    "hevc",
		SourceBitDepth: 10,
		SourceHDR:      HDRDolbyVision,
		DVProfile:      5,
		TargetCodec:    "h264",
		TargetBitDepth: 8,
	})
	if selDV.Decode != BackendSoftware || selDV.Filter != BackendVulkan || selDV.Encode != BackendVulkan {
		t.Fatalf("Vulkan DoVi P5 = %+v, want Decode=software Filter=vulkan Encode=vulkan", selDV)
	}

	// 10-bit HEVC HDR10 PreserveHDR=true stays full zero-copy Vulkan Video end-to-end.
	selHDRKeep := vkHW.SelectBackend(BackendRequest{
		SourceCodec:    "hevc",
		SourceBitDepth: 10,
		SourceHDR:      HDR10,
		PreserveHDR:    true,
		TargetCodec:    "hevc",
		TargetBitDepth: 10,
	})
	if selHDRKeep.Decode != BackendVulkan || selHDRKeep.Filter != BackendVulkan || selHDRKeep.Encode != BackendVulkan {
		t.Fatalf("Vulkan 10-bit HEVC PreserveHDR = %+v, want Decode=vulkan Filter=vulkan Encode=vulkan", selHDRKeep)
	}

	// Interlaced source targeting AV1 (unsupported by Vulkan HW encode) keeps Vulkan YADIF
	// filtering while falling back cleanly to software AV1 encode.
	selIntAV1 := vkHW.SelectBackend(BackendRequest{
		SourceCodec:      "h264",
		SourceBitDepth:   8,
		SourceInterlaced: true,
		TargetCodec:      "av1",
		TargetBitDepth:   8,
	})
	if selIntAV1.Decode != BackendVulkan || selIntAV1.Filter != BackendVulkan || selIntAV1.Encode != BackendSoftware {
		t.Fatalf("Vulkan interlaced -> software AV1 = %+v, want Decode=vulkan Filter=vulkan Encode=software", selIntAV1)
	}
}
