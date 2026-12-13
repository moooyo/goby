package compute

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
)

func TestWorkerRegistryInterlacedHardwareScheduling(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	newRegWithWorker := func(t *testing.T, rec WorkerRecord) *WorkerRegistry {
		t.Helper()
		reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, 30*time.Second)
		reg.SetClock(func() time.Time { return now })
		rec.LastHeartbeat = now
		if err := reg.Heartbeat(ctx, rec); err != nil {
			t.Fatalf("Heartbeat(%s): %v", rec.WorkerID, err)
		}
		return reg
	}

	interlacedReq := CapabilityRequirement{
		SourceCodec:      "h264",
		SourceBitDepth:   8,
		SourceChroma:     ffmpeg.Chroma420,
		SourceInterlaced: true,
		TargetCodec:      "h264",
		TargetBitDepth:   8,
		RequireHardware:  true,
	}

	t.Run("NVIDIA CUDA/NVENC worker accepted for interlaced HW transcode", func(t *testing.T) {
		nvidiaWorker := WorkerRecord{
			WorkerID:     "nvidia-rtx4090",
			AdvertiseURL: "http://10.0.0.21:8098",
			Capabilities: ffmpeg.HardwareMatrix{
				Backend: ffmpeg.BackendNVENC,
				Vendor:  ffmpeg.VendorNVIDIA,
				Decode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
				Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
				Filters: ffmpeg.FilterCap{
					ScaleCUDA:        true,
					DeinterlaceVAAPI: false,
					VulkanYadif:      false,
				},
			},
			EncodeSlots: 8,
			FreeSlots:   6,
			EWMALoad:    0.10,
		}
		reg := newRegWithWorker(t, nvidiaWorker)
		chosen, err := reg.SelectWorker(ctx, interlacedReq)
		if err != nil {
			t.Fatalf("expected NVIDIA worker to match interlaced HW request, got err: %v", err)
		}
		if chosen.WorkerID != "nvidia-rtx4090" {
			t.Fatalf("expected nvidia-rtx4090, got %s", chosen.WorkerID)
		}
	})

	t.Run("Intel QSV worker accepted for interlaced HW transcode", func(t *testing.T) {
		qsvWorker := WorkerRecord{
			WorkerID:     "intel-arc-qsv",
			AdvertiseURL: "http://10.0.0.22:8098",
			Capabilities: ffmpeg.HardwareMatrix{
				Backend: ffmpeg.BackendQSV,
				Vendor:  ffmpeg.VendorIntel,
				Decode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
				Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
				Filters: ffmpeg.FilterCap{
					ScaleQSV:         true,
					DeinterlaceVAAPI: false,
					VulkanYadif:      false,
				},
			},
			EncodeSlots: 6,
			FreeSlots:   5,
			EWMALoad:    0.15,
		}
		reg := newRegWithWorker(t, qsvWorker)
		chosen, err := reg.SelectWorker(ctx, interlacedReq)
		if err != nil {
			t.Fatalf("expected Intel QSV worker to match interlaced HW request, got err: %v", err)
		}
		if chosen.WorkerID != "intel-arc-qsv" {
			t.Fatalf("expected intel-arc-qsv, got %s", chosen.WorkerID)
		}
	})

	t.Run("AMD VAAPI worker with verified DeinterlaceVAAPI accepted", func(t *testing.T) {
		amdWorker := WorkerRecord{
			WorkerID:     "amd-vaapi-deint",
			AdvertiseURL: "http://10.0.0.23:8098",
			Capabilities: ffmpeg.HardwareMatrix{
				Backend: ffmpeg.BackendVAAPI,
				Vendor:  ffmpeg.VendorAMD,
				Decode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
				Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
				Filters: ffmpeg.FilterCap{
					ScaleVAAPI:       true,
					DeinterlaceVAAPI: true,
					VulkanYadif:      false,
				},
			},
			EncodeSlots: 6,
			FreeSlots:   4,
			EWMALoad:    0.20,
		}
		reg := newRegWithWorker(t, amdWorker)
		chosen, err := reg.SelectWorker(ctx, interlacedReq)
		if err != nil {
			t.Fatalf("expected AMD VAAPI worker with DeinterlaceVAAPI=true to match, got err: %v", err)
		}
		if chosen.WorkerID != "amd-vaapi-deint" {
			t.Fatalf("expected amd-vaapi-deint, got %s", chosen.WorkerID)
		}
	})

	t.Run("Hardware nodes without any HW deinterlacer are rejected", func(t *testing.T) {
		amdNoDeint := WorkerRecord{
			WorkerID:     "amd-vaapi-no-deint",
			AdvertiseURL: "http://10.0.0.24:8098",
			Capabilities: ffmpeg.HardwareMatrix{
				Backend: ffmpeg.BackendVAAPI,
				Vendor:  ffmpeg.VendorAMD,
				Decode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
				Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
				Filters: ffmpeg.FilterCap{
					ScaleVAAPI:       true,
					DeinterlaceVAAPI: false,
					VulkanYadif:      false,
				},
			},
			EncodeSlots: 8,
			FreeSlots:   8,
			EWMALoad:    0.05,
		}
		reg := newRegWithWorker(t, amdNoDeint)
		if _, err := reg.SelectWorker(ctx, interlacedReq); !errors.Is(err, ErrNoMatchingWorker) {
			t.Fatalf("expected ErrNoMatchingWorker for VAAPI node without HW deinterlacer, got %v", err)
		}

		vtNoDeint := WorkerRecord{
			WorkerID:     "apple-vt-no-deint",
			AdvertiseURL: "http://10.0.0.25:8098",
			Capabilities: ffmpeg.HardwareMatrix{
				Backend: ffmpeg.BackendVideoToolbox,
				Decode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
				Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
				Filters: ffmpeg.FilterCap{},
			},
			EncodeSlots: 4,
			FreeSlots:   4,
			EWMALoad:    0.05,
		}
		regVT := newRegWithWorker(t, vtNoDeint)
		if _, err := regVT.SelectWorker(ctx, interlacedReq); !errors.Is(err, ErrNoMatchingWorker) {
			t.Fatalf("expected ErrNoMatchingWorker for VideoToolbox node without HW deinterlacer, got %v", err)
		}
	})
}
