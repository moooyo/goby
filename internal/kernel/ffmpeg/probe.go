package ffmpeg

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const perProbeTimeout = 5 * time.Second

// ProbeRunner executes one FFmpeg probe argv with optional stdin bytes and
// returns captured stdout bytes (when writing to pipe:1) or an error.
type ProbeRunner func(ctx context.Context, args []string, stdin []byte) ([]byte, error)

// ProbeHardware runs real minimal startup micro-probes for hardware encode,
// hardware decode (8-bit and 10-bit independently), and GPU filters to build an
// accurate HardwareMatrix. If ffmpegBin is absent or the configured GPU backend
// fails probing, ProbeHardware safely falls back to a software matrix.
func ProbeHardware(ctx context.Context, ffmpegBin, backend, devicePath string) HardwareMatrix {
	normBackend := normalizeProbeBackend(backend)
	if normBackend == BackendSoftware {
		return HardwareMatrix{Backend: BackendSoftware}
	}

	bin := strings.TrimSpace(ffmpegBin)
	if bin == "" {
		return HardwareMatrix{Backend: BackendSoftware}
	}
	resolvedBin, err := exec.LookPath(bin)
	if err != nil {
		return HardwareMatrix{Backend: BackendSoftware}
	}

	runner := func(pctx context.Context, args []string, stdin []byte) ([]byte, error) {
		runCtx, cancel := context.WithTimeout(pctx, perProbeTimeout)
		defer cancel()
		cmd := exec.CommandContext(runCtx, resolvedBin, args...)
		if len(stdin) > 0 {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		captureStdout := len(args) > 0 && args[len(args)-1] == "pipe:1"
		var stdout bytes.Buffer
		if captureStdout {
			cmd.Stdout = &stdout
		} else {
			cmd.Stdout = io.Discard
		}
		cmd.Stderr = io.Discard
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		if captureStdout {
			if stdout.Len() == 0 {
				return nil, errors.New("ffmpeg: empty synthetic probe sample")
			}
			return stdout.Bytes(), nil
		}
		return nil, nil
	}

	return ProbeHardwareWithRunner(ctx, runner, normBackend, strings.TrimSpace(devicePath))
}

// ProbeHardwareWithRunner executes the full encode, decode, and filter micro-probe
// suite using an injected ProbeRunner (for deterministic unit testing).
func ProbeHardwareWithRunner(ctx context.Context, run ProbeRunner, backend, devicePath string) HardwareMatrix {
	normBackend := normalizeProbeBackend(backend)
	if normBackend == BackendSoftware || run == nil {
		return HardwareMatrix{Backend: BackendSoftware}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	dev := resolveProbeDevicePath(normBackend, devicePath)

	if normBackend == BackendVulkan {
		decodeCaps := probeDecodeCodecs(ctx, run, normBackend, dev)
		filters := probeVulkanFilters(ctx, run, dev)
		if !filters.VulkanLibplacebo && !filters.VulkanYadif && len(decodeCaps) == 0 {
			return HardwareMatrix{Backend: BackendSoftware}
		}
		return HardwareMatrix{
			Backend:    BackendVulkan,
			DevicePath: dev,
			Vendor:     detectGPUVendor(normBackend, dev),
			Decode:     decodeCaps,
			Filters:    filters,
		}
	}

	encodeCaps := probeEncodeCodecs(ctx, run, normBackend, dev)
	if ctx.Err() != nil {
		return HardwareMatrix{Backend: BackendSoftware}
	}
	decodeCaps := probeDecodeCodecs(ctx, run, normBackend, dev)
	if ctx.Err() != nil {
		return HardwareMatrix{Backend: BackendSoftware}
	}

	if len(encodeCaps) == 0 && len(decodeCaps) == 0 {
		return HardwareMatrix{Backend: BackendSoftware}
	}

	var filters FilterCap
	switch normBackend {
	case BackendVAAPI:
		filters.ScaleVAAPI = true
		// Explicitly test deinterlace_vaapi; AMD radeonsi VPP deinterlacing can
		// fail on gfx1150 so DeinterlaceVAAPI must only be true when verified.
		deintArgs := ProbeCommand(BackendVAAPI, dev, "deinterlace_vaapi")
		if _, err := run(ctx, deintArgs, nil); err == nil {
			filters.DeinterlaceVAAPI = true
		}
	case BackendNVENC, BackendCUDA:
		if _, err := run(ctx, ProbeCommand(normBackend, dev, "scale_cuda"), nil); err == nil {
			filters.ScaleCUDA = true
		} else if ctx.Err() == nil {
			if _, err := run(ctx, ProbeCommand(normBackend, dev, "scale_npp"), nil); err == nil {
				filters.ScaleCUDA = true
			}
		}
	case BackendQSV:
		if _, err := run(ctx, ProbeCommand(BackendQSV, dev, "scale_qsv"), nil); err == nil {
			filters.ScaleQSV = true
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
	if outBackend == BackendCUDA {
		outBackend = BackendNVENC
	}
	vendor := detectGPUVendor(outBackend, dev)

	// AMD RADV/radeonsi VA-API+Vulkan drivers fail or hang on 10-bit libplacebo ->
	// reverse hwmap=derive_device=vaapi:reverse=1 -> h264_vaapi even when an 8-bit
	// hwdownload probe succeeds; keep AMD on the verified post-downscale hwdownload
	// -> hwupload path and only probe reverse hwmap on non-AMD VA-API drivers.
	if normBackend == BackendVAAPI && filters.VulkanLibplacebo && vendor != "amd" && ctx.Err() == nil {
		if out, err := run(ctx, VAAPIVulkanReverseHWMapProbeCommand(dev), nil); err == nil && isNonBlankProbeOutput(out) {
			filters.VAAPIVulkanReverseHWMap = true
		}
	}

	return HardwareMatrix{
		Backend:    outBackend,
		DevicePath: dev,
		Vendor:     vendor,
		Decode:     decodeCaps,
		Encode:     encodeCaps,
		Filters:    filters,
	}
}

type codecProbeSpec struct {
	codec   string
	encoder string
	depths  []int
}

func probeEncodeCodecs(ctx context.Context, run ProbeRunner, backend, dev string) []CodecCap {
	var suffix string
	switch backend {
	case BackendVAAPI:
		suffix = "_vaapi"
	case BackendNVENC, BackendCUDA:
		suffix = "_nvenc"
	case BackendQSV:
		suffix = "_qsv"
	default:
		return nil
	}

	specs := []codecProbeSpec{
		{codec: "h264", encoder: "h264" + suffix, depths: []int{8}},
		{codec: "hevc", encoder: "hevc" + suffix, depths: []int{8, 10}},
		{codec: "av1", encoder: "av1" + suffix, depths: []int{8, 10}},
	}

	var caps []CodecCap
	for _, spec := range specs {
		if ctx.Err() != nil {
			return caps
		}
		var ok8, ok10 bool
		for _, depth := range spec.depths {
			if ctx.Err() != nil {
				return caps
			}
			args := EncodeProbeCommand(backend, dev, spec.encoder, depth)
			if _, err := run(ctx, args, nil); err == nil {
				if depth >= 10 {
					ok10 = true
				} else {
					ok8 = true
				}
			}
		}
		if capEntry, ok := buildCodecCap(spec.codec, ok8, ok10); ok {
			caps = append(caps, capEntry)
		}
	}
	return caps
}

func probeDecodeCodecs(ctx context.Context, run ProbeRunner, backend, dev string) []CodecCap {
	specs := []codecProbeSpec{
		{codec: "h264", depths: []int{8}},
		{codec: "hevc", depths: []int{8, 10}},
		{codec: "av1", depths: []int{8, 10}},
		{codec: "vp9", depths: []int{8, 10}},
		{codec: "mpeg2video", depths: []int{8}},
	}

	var caps []CodecCap
	for _, spec := range specs {
		if ctx.Err() != nil {
			return caps
		}
		var ok8, ok10 bool
		for _, depth := range spec.depths {
			if ctx.Err() != nil {
				return caps
			}
			_, sample, ok := StaticDecodeProbeSample(spec.codec, depth)
			if !ok || len(sample) == 0 {
				continue
			}
			decArgs := DecodeProbeCommand(backend, dev, spec.codec, depth)
			if _, err := run(ctx, decArgs, sample); err == nil {
				if depth >= 10 {
					ok10 = true
				} else {
					ok8 = true
				}
			}
		}
		if capEntry, ok := buildCodecCap(spec.codec, ok8, ok10); ok {
			caps = append(caps, capEntry)
		}
	}
	return caps
}

func isNonBlankProbeOutput(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	// Check the NV12 luma plane (128x72 = 9216 bytes) so TV-black frames
	// (Y=16, UV=128) or all-zero uninitialized surfaces are rejected as blank.
	const probeLumaBytes = 128 * 72
	yLen := len(raw)
	if yLen > probeLumaBytes {
		yLen = probeLumaBytes
	}
	for _, b := range raw[:yLen] {
		if b > 32 {
			return true
		}
	}
	return false
}

func buildCodecCap(codec string, ok8, ok10 bool) (CodecCap, bool) {
	if !ok8 && !ok10 {
		return CodecCap{}, false
	}
	maxDepth := 8
	if ok10 {
		maxDepth = 10
	}
	var profiles []string
	switch codec {
	case "h264":
		profiles = []string{"high", "main"}
	case "hevc":
		if ok8 {
			profiles = append(profiles, "main")
		}
		if ok10 {
			profiles = append(profiles, "main10")
		}
	case "av1":
		profiles = []string{"main"}
	case "vp9":
		if ok8 {
			profiles = append(profiles, "profile0")
		}
		if ok10 {
			profiles = append(profiles, "profile2")
		}
	case "mpeg2video":
		profiles = []string{"main"}
	}
	return CodecCap{
		Codec:       codec,
		Profiles:    profiles,
		MaxBitDepth: maxDepth,
		Chroma:      []string{Chroma420},
	}, true
}

func probeVulkanFilters(ctx context.Context, run ProbeRunner, dev string) FilterCap {
	var filters FilterCap
	if ctx.Err() != nil {
		return filters
	}
	if _, err := run(ctx, ProbeCommand(BackendVulkan, dev, "libplacebo"), nil); err == nil {
		filters.VulkanLibplacebo = true
	}
	if ctx.Err() != nil {
		return filters
	}
	if _, err := run(ctx, ProbeCommand(BackendVulkan, dev, "vulkan_yadif"), nil); err == nil {
		filters.VulkanYadif = true
	}
	return filters
}

func normalizeProbeBackend(backend string) string {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", BackendSoftware:
		return BackendSoftware
	case BackendVAAPI:
		return BackendVAAPI
	case BackendNVENC:
		return BackendNVENC
	case BackendCUDA:
		return BackendCUDA
	case BackendQSV:
		return BackendQSV
	case BackendVulkan:
		return BackendVulkan
	default:
		return BackendSoftware
	}
}

func resolveProbeDevicePath(backend, devicePath string) string {
	if devicePath != "" {
		return devicePath
	}
	switch backend {
	case BackendVAAPI, BackendQSV:
		return defaultDRIDevice
	case BackendNVENC, BackendCUDA:
		return defaultCUDADevice
	default:
		return ""
	}
}

func detectGPUVendor(backend, devicePath string) string {
	switch backend {
	case BackendNVENC, BackendCUDA:
		return VendorNVIDIA
	case BackendQSV:
		return VendorIntel
	}
	if strings.HasPrefix(devicePath, "/dev/dri/") {
		node := filepath.Base(devicePath)
		raw, err := os.ReadFile(filepath.Join("/sys/class/drm", node, "device", "vendor"))
		if err == nil {
			switch strings.ToLower(strings.TrimSpace(string(raw))) {
			case "0x1002":
				return VendorAMD
			case "0x8086":
				return VendorIntel
			case "0x10de":
				return VendorNVIDIA
			}
		}
	}
	return VendorUnknown
}
