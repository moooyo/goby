package ffmpeg

import (
	"errors"
	"testing"
)

func TestEffectiveChunkDurationMS(t *testing.T) {
	if got := EffectiveChunkDurationMS(4000, 0); got != 500 {
		t.Fatalf("default 4s grid chunk = %d, want 500", got)
	}
	if got := EffectiveChunkDurationMS(4000, -1); got != 0 {
		t.Fatalf("negative chunk = %d, want 0 (disabled)", got)
	}
	if got := EffectiveChunkDurationMS(4000, 4000); got != 0 {
		t.Fatalf("chunk == grid = %d, want 0", got)
	}
	if got := EffectiveChunkDurationMS(4000, 1000); got != 1000 {
		t.Fatalf("explicit 1s chunk = %d, want 1000", got)
	}
	if got := EffectiveChunkDurationMS(1000, 0); got != 0 {
		t.Fatalf("sub-2s grid default chunk = %d, want 0", got)
	}
}

func TestSelectBackendMatrixRouting(t *testing.T) {
	vaapiHW := HardwareMatrix{
		Backend:    BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Vendor:     VendorAMD,
		Decode: []CodecCap{
			{Codec: "h264", MaxBitDepth: 8, Chroma: []string{Chroma420}},
			{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}},
		},
		Encode: []CodecCap{
			{Codec: "h264", MaxBitDepth: 8},
			{Codec: "hevc", MaxBitDepth: 10},
		},
		Filters: FilterCap{
			ScaleVAAPI:       true,
			DeinterlaceVAAPI: false,
			VulkanLibplacebo: true,
			VulkanYadif:      true,
		},
	}

	t.Run("AMD VAAPI interlaced avoids Vulkan and falls back to software bwdif", func(t *testing.T) {
		sel := vaapiHW.SelectBackend(BackendRequest{
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceInterlaced: true,
			TargetCodec:      "h264",
			TargetBitDepth:   8,
		})
		if sel.Decode != BackendVAAPI || sel.Filter != BackendSoftware || sel.Encode != BackendVAAPI {
			t.Fatalf("SelectBackend(interlaced) = %+v, want Decode=vaapi Filter=software Encode=vaapi", sel)
		}
	})

	t.Run("VAAPI with verified DeinterlaceVAAPI selects VAAPI filter", func(t *testing.T) {
		hw := vaapiHW
		hw.Filters.DeinterlaceVAAPI = true
		sel := hw.SelectBackend(BackendRequest{
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceInterlaced: true,
			TargetCodec:      "h264",
			TargetBitDepth:   8,
		})
		if sel.Decode != BackendVAAPI || sel.Filter != BackendVAAPI || sel.Encode != BackendVAAPI || !sel.ZeroCopyVAAPI {
			t.Fatalf("SelectBackend(VAAPI deinterlace) = %+v, want zero-copy VAAPI", sel)
		}
	})

	t.Run("CUDA/NVENC interlaced selects CUDA filter instead of Vulkan", func(t *testing.T) {
		cudaHW := HardwareMatrix{
			Backend: BackendNVENC,
			Vendor:  VendorNVIDIA,
			Decode:  []CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{Chroma420}}},
			Encode:  []CodecCap{{Codec: "h264", MaxBitDepth: 8}},
			Filters: FilterCap{ScaleCUDA: true, VulkanYadif: true},
		}
		sel := cudaHW.SelectBackend(BackendRequest{
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceInterlaced: true,
			TargetCodec:      "h264",
			TargetBitDepth:   8,
		})
		if sel.Decode != BackendCUDA || sel.Filter != BackendCUDA || sel.Encode != BackendNVENC {
			t.Fatalf("SelectBackend(CUDA interlaced) = %+v, want Decode=cuda Filter=cuda Encode=nvenc", sel)
		}
	})

	t.Run("QSV interlaced selects QSV filter instead of Vulkan", func(t *testing.T) {
		qsvHW := HardwareMatrix{
			Backend: BackendQSV,
			Vendor:  VendorIntel,
			Decode:  []CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{Chroma420}}},
			Encode:  []CodecCap{{Codec: "h264", MaxBitDepth: 8}},
			Filters: FilterCap{ScaleQSV: true, VulkanYadif: true},
		}
		sel := qsvHW.SelectBackend(BackendRequest{
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceInterlaced: true,
			TargetCodec:      "h264",
			TargetBitDepth:   8,
		})
		if sel.Decode != BackendQSV || sel.Filter != BackendQSV || sel.Encode != BackendQSV {
			t.Fatalf("SelectBackend(QSV interlaced) = %+v, want Decode=qsv Filter=qsv Encode=qsv", sel)
		}
	})

	t.Run("HDR10 interlaced avoids Vulkan libplacebo and uses software filter", func(t *testing.T) {
		sel := vaapiHW.SelectBackend(BackendRequest{
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceHDR:        HDR10,
			SourceInterlaced: true,
			TargetCodec:      "h264",
			TargetBitDepth:   8,
		})
		if sel.Filter != BackendSoftware || sel.Encode != BackendVAAPI {
			t.Fatalf("SelectBackend(HDR10 interlaced) = %+v, want Filter=software Encode=vaapi", sel)
		}
	})

	t.Run("VideoToolbox selects decode and encode with software filter", func(t *testing.T) {
		vtHW := HardwareMatrix{
			Backend: BackendVideoToolbox,
			Decode: []CodecCap{
				{Codec: "h264", MaxBitDepth: 8, Chroma: []string{Chroma420}},
				{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{Chroma420}},
			},
			Encode: []CodecCap{
				{Codec: "h264", MaxBitDepth: 8},
				{Codec: "hevc", MaxBitDepth: 10},
			},
		}
		sel := vtHW.SelectBackend(BackendRequest{
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceInterlaced: true,
			TargetCodec:      "hevc",
			TargetBitDepth:   10,
		})
		if sel.Decode != BackendVideoToolbox || sel.Encode != BackendVideoToolbox || sel.Filter != BackendSoftware {
			t.Fatalf("SelectBackend(VideoToolbox) = %+v, want Decode=videotoolbox Encode=videotoolbox Filter=software", sel)
		}
	})

	t.Run("HDR10 tone mapping uses Vulkan libplacebo when available", func(t *testing.T) {
		sel := vaapiHW.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceHDR:      HDR10,
			TargetCodec:    "h264",
			TargetBitDepth: 8,
		})
		if sel.Filter != BackendVulkan || sel.Encode != BackendVAAPI {
			t.Fatalf("SelectBackend(HDR10 tonemap) = %+v", sel)
		}
	})

	t.Run("10-bit 4:2:2 gracefully falls back to software decode on 4:2:0-only GPU", func(t *testing.T) {
		sel := vaapiHW.SelectBackend(BackendRequest{
			SourceCodec:    "hevc",
			SourceBitDepth: 10,
			SourceChroma:   Chroma422,
			TargetCodec:    "h264",
			TargetBitDepth: 8,
		})
		if sel.Decode != BackendSoftware || sel.Encode != BackendVAAPI {
			t.Fatalf("SelectBackend(4:2:2) = %+v", sel)
		}
	})
}

func TestSpecValidation(t *testing.T) {
	if err := (WindowTranscodeSpec{
		Input:            "/media/movie.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
	}).Validate(); err != nil {
		t.Fatalf("valid WindowTranscodeSpec failed: %v", err)
	}

	if err := (WindowTranscodeSpec{
		Input:            "-evil-flag",
		VideoStreamIndex: 0,
		VideoCodec:       "h264",
	}).Validate(); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for leading-dash input, got %v", err)
	}

	if err := (AudioTranscodeSpec{
		Input:            "/media/movie.mkv",
		AudioStreamIndex: 1,
		AudioCodec:       "aac",
	}).Validate(); err != nil {
		t.Fatalf("valid AudioTranscodeSpec failed: %v", err)
	}

	if err := (AudioTranscodeSpec{
		Input:            "/media/movie.mkv",
		AudioStreamIndex: 1,
		AudioCodec:       "dts",
	}).Validate(); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for unsupported audio codec, got %v", err)
	}

	if err := (WindowTranscodeSpec{
		Input:            "/media/movie.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "hevc",
		Hardware:         HardwareMatrix{Backend: BackendVideoToolbox},
	}).Validate(); err != nil {
		t.Fatalf("WindowTranscodeSpec with BackendVideoToolbox failed: %v", err)
	}

	if err := (ProgressiveSpec{
		Input:            "/media/movie.mkv",
		Container:        "mp4",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
		Hardware:         HardwareMatrix{Backend: BackendVideoToolbox},
	}).Validate(); err != nil {
		t.Fatalf("ProgressiveSpec with BackendVideoToolbox failed: %v", err)
	}

	if err := (WindowTranscodeSpec{
		Input:            "/media/dovi.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "hevc",
		SourceHDR:        HDRDolbyVision,
		DVProfile:        8,
		DVBLCompatID:     1,
	}).Validate(); err != nil {
		t.Fatalf("valid DoVi WindowTranscodeSpec failed: %v", err)
	}

	if err := (WindowTranscodeSpec{
		Input:            "/media/dovi.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "hevc",
		DVProfile:        -1,
	}).Validate(); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for negative DVProfile, got %v", err)
	}
}
