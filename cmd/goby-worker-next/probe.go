package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
)

const perProbeTimeout = 5 * time.Second

type probeRunner func(ctx context.Context, args []string) error

// ProbeHardware runs real minimal startup micro-probes via ffmpeg.ProbeCommand
// to construct an accurate ffmpeg.HardwareMatrix. If ffmpegBin is absent or the
// configured GPU backend fails probing, ProbeHardware safely falls back to a
// software matrix. For VA-API, deinterlace_vaapi is explicitly probed so AMD
// GPUs where VA-API VPP deinterlacing fails keep DeinterlaceVAAPI = false.
func ProbeHardware(ctx context.Context, ffmpegBin, backend, devicePath string) ffmpeg.HardwareMatrix {
	normBackend := normalizeHWBackend(backend)
	if normBackend == ffmpeg.BackendSoftware {
		return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	}

	bin := strings.TrimSpace(ffmpegBin)
	if bin == "" {
		return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	}
	resolvedBin, err := exec.LookPath(bin)
	if err != nil {
		return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	}

	runner := func(pctx context.Context, args []string) error {
		runCtx, cancel := context.WithTimeout(pctx, perProbeTimeout)
		defer cancel()
		cmd := exec.CommandContext(runCtx, resolvedBin, args...)
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		return cmd.Run()
	}

	return probeHardwareWithRunner(ctx, runner, normBackend, strings.TrimSpace(devicePath))
}

func probeHardwareWithRunner(ctx context.Context, run probeRunner, backend, devicePath string) ffmpeg.HardwareMatrix {
	normBackend := normalizeHWBackend(backend)
	if normBackend == ffmpeg.BackendSoftware || run == nil {
		return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	dev := resolveProbeDevicePath(normBackend, devicePath)

	if normBackend == ffmpeg.BackendVulkan {
		filters := probeVulkanFilters(ctx, run, dev)
		if !filters.VulkanLibplacebo && !filters.VulkanYadif {
			return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
		}
		return ffmpeg.HardwareMatrix{
			Backend:    ffmpeg.BackendVulkan,
			DevicePath: dev,
			Vendor:     detectGPUVendor(normBackend, dev),
			Filters:    filters,
		}
	}

	type codecProbe struct {
		codec       string
		encoder     string
		maxBitDepth int
		profiles    []string
	}

	var probes []codecProbe
	switch normBackend {
	case ffmpeg.BackendVAAPI:
		probes = []codecProbe{
			{codec: "h264", encoder: "h264_vaapi", maxBitDepth: 8, profiles: []string{"high", "main"}},
			{codec: "hevc", encoder: "hevc_vaapi", maxBitDepth: 10, profiles: []string{"main", "main10"}},
			{codec: "av1", encoder: "av1_vaapi", maxBitDepth: 10, profiles: []string{"main"}},
		}
	case ffmpeg.BackendNVENC, ffmpeg.BackendCUDA:
		probes = []codecProbe{
			{codec: "h264", encoder: "h264_nvenc", maxBitDepth: 8, profiles: []string{"high", "main"}},
			{codec: "hevc", encoder: "hevc_nvenc", maxBitDepth: 10, profiles: []string{"main", "main10"}},
			{codec: "av1", encoder: "av1_nvenc", maxBitDepth: 10, profiles: []string{"main"}},
		}
	case ffmpeg.BackendQSV:
		probes = []codecProbe{
			{codec: "h264", encoder: "h264_qsv", maxBitDepth: 8, profiles: []string{"high", "main"}},
			{codec: "hevc", encoder: "hevc_qsv", maxBitDepth: 10, profiles: []string{"main", "main10"}},
			{codec: "av1", encoder: "av1_qsv", maxBitDepth: 10, profiles: []string{"main"}},
		}
	default:
		return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	}

	var decodeCaps []ffmpeg.CodecCap
	var encodeCaps []ffmpeg.CodecCap
	for _, p := range probes {
		if ctx.Err() != nil {
			return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
		}
		args := ffmpeg.ProbeCommand(normBackend, dev, p.encoder)
		if err := run(ctx, args); err == nil {
			encodeCaps = append(encodeCaps, ffmpeg.CodecCap{
				Codec:       p.codec,
				Profiles:    p.profiles,
				MaxBitDepth: p.maxBitDepth,
				Chroma:      []string{ffmpeg.Chroma420},
			})
			decodeCaps = append(decodeCaps, ffmpeg.CodecCap{
				Codec:       p.codec,
				Profiles:    p.profiles,
				MaxBitDepth: p.maxBitDepth,
				Chroma:      []string{ffmpeg.Chroma420},
			})
		}
	}

	if len(encodeCaps) == 0 {
		return ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	}

	var filters ffmpeg.FilterCap
	if normBackend == ffmpeg.BackendVAAPI {
		filters.ScaleVAAPI = true
		// Explicitly test deinterlace_vaapi; AMD radeonsi VPP deinterlacing can
		// fail on gfx1150 so DeinterlaceVAAPI must only be true when verified.
		deintArgs := ffmpeg.ProbeCommand(ffmpeg.BackendVAAPI, dev, "deinterlace_vaapi")
		if err := run(ctx, deintArgs); err == nil {
			filters.DeinterlaceVAAPI = true
		}
	}

	vkDev := ""
	if strings.HasPrefix(dev, "/dev/dri/") {
		vkDev = dev
	}
	vkFilters := probeVulkanFilters(ctx, run, vkDev)
	filters.VulkanLibplacebo = vkFilters.VulkanLibplacebo
	filters.VulkanYadif = vkFilters.VulkanYadif

	outBackend := normBackend
	if outBackend == ffmpeg.BackendCUDA {
		outBackend = ffmpeg.BackendNVENC
	}

	return ffmpeg.HardwareMatrix{
		Backend:    outBackend,
		DevicePath: dev,
		Vendor:     detectGPUVendor(outBackend, dev),
		Decode:     decodeCaps,
		Encode:     encodeCaps,
		Filters:    filters,
	}
}

func probeVulkanFilters(ctx context.Context, run probeRunner, dev string) ffmpeg.FilterCap {
	var filters ffmpeg.FilterCap
	if ctx.Err() != nil {
		return filters
	}
	if err := run(ctx, ffmpeg.ProbeCommand(ffmpeg.BackendVulkan, dev, "libplacebo")); err == nil {
		filters.VulkanLibplacebo = true
	}
	if ctx.Err() != nil {
		return filters
	}
	if err := run(ctx, ffmpeg.ProbeCommand(ffmpeg.BackendVulkan, dev, "vulkan_yadif")); err == nil {
		filters.VulkanYadif = true
	}
	return filters
}

func normalizeHWBackend(backend string) string {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", ffmpeg.BackendSoftware:
		return ffmpeg.BackendSoftware
	case ffmpeg.BackendVAAPI:
		return ffmpeg.BackendVAAPI
	case ffmpeg.BackendNVENC:
		return ffmpeg.BackendNVENC
	case ffmpeg.BackendCUDA:
		return ffmpeg.BackendCUDA
	case ffmpeg.BackendQSV:
		return ffmpeg.BackendQSV
	case ffmpeg.BackendVulkan:
		return ffmpeg.BackendVulkan
	default:
		return ffmpeg.BackendSoftware
	}
}

func resolveProbeDevicePath(backend, devicePath string) string {
	if devicePath != "" {
		return devicePath
	}
	switch backend {
	case ffmpeg.BackendVAAPI, ffmpeg.BackendQSV:
		return "/dev/dri/renderD128"
	case ffmpeg.BackendNVENC, ffmpeg.BackendCUDA:
		return "0"
	default:
		return ""
	}
}

func detectGPUVendor(backend, devicePath string) string {
	switch backend {
	case ffmpeg.BackendNVENC, ffmpeg.BackendCUDA:
		return ffmpeg.VendorNVIDIA
	case ffmpeg.BackendQSV:
		return ffmpeg.VendorIntel
	}
	if strings.HasPrefix(devicePath, "/dev/dri/") {
		node := filepath.Base(devicePath)
		raw, err := os.ReadFile(filepath.Join("/sys/class/drm", node, "device", "vendor"))
		if err == nil {
			switch strings.ToLower(strings.TrimSpace(string(raw))) {
			case "0x1002":
				return ffmpeg.VendorAMD
			case "0x8086":
				return ffmpeg.VendorIntel
			case "0x10de":
				return ffmpeg.VendorNVIDIA
			}
		}
	}
	return ffmpeg.VendorUnknown
}
