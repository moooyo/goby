package ffmpeg

import (
	"errors"
	"slices"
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

	t.Run("AMD VAAPI interlaced routes filter to Vulkan YADIF", func(t *testing.T) {
		sel := vaapiHW.SelectBackend(BackendRequest{
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceInterlaced: true,
			TargetCodec:      "h264",
			TargetBitDepth:   8,
		})
		if sel.Decode != BackendVAAPI || sel.Filter != BackendVulkan || sel.Encode != BackendVAAPI {
			t.Fatalf("SelectBackend(interlaced) = %+v", sel)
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
}

func TestProbeCommand(t *testing.T) {
	vaapiArgs := ProbeCommand(BackendVAAPI, "/dev/dri/renderD128", "h264_vaapi")
	if !slices.Contains(vaapiArgs, "h264_vaapi") || !slices.Contains(vaapiArgs, "vaapi=probe:/dev/dri/renderD128") {
		t.Fatalf("unexpected VAAPI ProbeCommand: %v", vaapiArgs)
	}
	nvencArgs := ProbeCommand(BackendNVENC, "0", "hevc_nvenc")
	if !slices.Contains(nvencArgs, "hevc_nvenc") {
		t.Fatalf("unexpected NVENC ProbeCommand: %v", nvencArgs)
	}
}
