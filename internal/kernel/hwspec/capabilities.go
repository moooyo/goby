package hwspec

import (
	"strings"
)

// Execution backend identifiers for hardware decode, filter, and encode stages.
const (
	BackendSoftware     = "software"
	BackendVAAPI        = "vaapi"
	BackendNVENC        = "nvenc"
	BackendQSV          = "qsv"
	BackendVulkan       = "vulkan"
	BackendCUDA         = "cuda"
	BackendVideoToolbox = "videotoolbox"
)

// GPU vendor identifiers recorded in HardwareMatrix.
const (
	VendorAMD     = "amd"
	VendorIntel   = "intel"
	VendorNVIDIA  = "nvidia"
	VendorUnknown = "unknown"
)

// Canonical chroma subsampling labels.
const (
	Chroma420 = "420"
	Chroma422 = "422"
	Chroma444 = "444"
)

// Canonical HDR signaling values.
const (
	HDRNone        = ""
	HDR10          = "hdr10"
	HDRHLG         = "hlg"
	HDRDolbyVision = "dolbyvision"
)

// CodecCap describes one hardware-verified decode or encode codec capability.
type CodecCap struct {
	Codec       string   `json:"codec"`
	Profiles    []string `json:"profiles,omitempty"`
	MaxBitDepth int      `json:"max_bit_depth"`
	Chroma      []string `json:"chroma,omitempty"`
}

// FilterCap describes verified GPU filter capabilities obtained via startup
// probes. Under the direct libplacebo pipeline (RFC Phase 4), VulkanLibplacebo
// and VulkanYadif reflect a live Vulkan PlGpuContext.
type FilterCap struct {
	ScaleVAAPI       bool `json:"scale_vaapi"`
	DeinterlaceVAAPI bool `json:"deinterlace_vaapi"`
	VulkanLibplacebo bool `json:"vulkan_libplacebo"`
	VulkanYadif      bool `json:"vulkan_yadif"`
	ScaleCUDA        bool `json:"scale_cuda"`
	TonemapCUDA      bool `json:"tonemap_cuda,omitempty"`
	ScaleQSV         bool `json:"scale_qsv"`
}

// HardwareMatrix captures the verified hardware decode, encode, and filter
// matrix for a local node or remote compute worker.
type HardwareMatrix struct {
	Backend    string     `json:"backend"`
	DevicePath string     `json:"device_path,omitempty"`
	Vendor     string     `json:"vendor,omitempty"`
	Decode     []CodecCap `json:"decode,omitempty"`
	Encode     []CodecCap `json:"encode,omitempty"`
	Filters    FilterCap  `json:"filters"`
}

// BackendRequest describes the source stream and output target attributes used
// to choose decode, filter, and encode backends against a HardwareMatrix.
type BackendRequest struct {
	SourceCodec      string
	SourceBitDepth   int
	SourceChroma     string
	SourceHDR        string
	DVProfile        int
	DVBLCompatID     int
	SourceInterlaced bool
	PreserveHDR      bool
	TargetCodec      string
	TargetBitDepth   int
	BurnSubtitle     bool
}

// BackendSelection records the resolved execution path across decode, filter,
// and encode stages.
type BackendSelection struct {
	Decode        string
	Encode        string
	Filter        string
	ZeroCopyVAAPI bool
}

// SupportsDecode reports whether m supports hardware decoding of the given
// codec, bit depth, and chroma subsampling.
func (m HardwareMatrix) SupportsDecode(codec string, bitDepth int, chroma string) bool {
	backend := normalizeBackend(m.Backend)
	if backend == "" || backend == BackendSoftware {
		return false
	}
	wantCodec := NormalizeCodec(codec)
	if wantCodec == "" {
		return false
	}
	if bitDepth <= 0 {
		bitDepth = 8
	}
	wantChroma := normalizeChroma(chroma)
	if wantChroma == "" {
		wantChroma = Chroma420
	}

	for _, cap := range m.Decode {
		if NormalizeCodec(cap.Codec) != wantCodec {
			continue
		}
		maxDepth := cap.MaxBitDepth
		if maxDepth <= 0 {
			maxDepth = 8
		}
		if bitDepth > maxDepth {
			continue
		}
		if len(cap.Chroma) == 0 {
			if wantChroma == Chroma420 {
				return true
			}
			continue
		}
		for _, ch := range cap.Chroma {
			if normalizeChroma(ch) == wantChroma {
				return true
			}
		}
	}
	return false
}

// SupportsEncode reports whether m supports hardware encoding of the given
// codec and bit depth.
func (m HardwareMatrix) SupportsEncode(codec string, bitDepth int) bool {
	backend := normalizeBackend(m.Backend)
	if backend == "" || backend == BackendSoftware {
		return false
	}
	wantCodec := NormalizeCodec(codec)
	if wantCodec == "" {
		return false
	}
	if bitDepth <= 0 {
		bitDepth = 8
	}

	for _, cap := range m.Encode {
		if NormalizeCodec(cap.Codec) != wantCodec {
			continue
		}
		maxDepth := cap.MaxBitDepth
		if maxDepth <= 0 {
			maxDepth = 8
		}
		if bitDepth <= maxDepth {
			return true
		}
	}
	return false
}

// SelectBackend chooses concrete decode, filter, and encode backends while
// enforcing proven hardware constraints:
//   - Full VA-API progressive 8-bit and 10-bit SDR uses zero-copy direct libplacebo.
//   - Native Vulkan Video (`BackendVulkan`) uses zero-copy Vulkan decode, direct
//     `libplacebo` filtering/tonemapping/YADIF deinterlace/subtitle overlays, and
//     `h264_vulkan`/`hevc_vulkan`/`av1_vulkan` encoding on the shared VkDevice.
//   - Interlaced sources never use deinterlace_vaapi when DeinterlaceVAAPI is false,
//     routing instead through verified Vulkan Video (`VulkanYadif`), VA-API, CUDA,
//     QSV, or safe CPU fallback.
//   - HDR10, HLG, and Dolby Vision tone-mapping route through Vulkan libplacebo
//     when supported, otherwise CPU LUT tone-mapping. Dolby Vision forces software
//     decode so RPU frame side-data is never dropped before libplacebo.
//   - Unsupported source chroma/depth (e.g., 10-bit 4:2:2 on 4:2:0-only GPUs)
//     gracefully falls back to software decode while keeping hardware encode if available.
func (m HardwareMatrix) SelectBackend(req BackendRequest) BackendSelection {
	sel := BackendSelection{
		Decode: BackendSoftware,
		Encode: BackendSoftware,
		Filter: BackendSoftware,
	}

	backend := normalizeBackend(m.Backend)
	if backend == "" || backend == BackendSoftware {
		return sel
	}

	srcDepth := req.SourceBitDepth
	if srcDepth <= 0 {
		srcDepth = 8
	}
	hdr := normalizeHDR(req.SourceHDR)
	preserveHDR := shouldPreserveHDR(hdr, req.DVProfile, req.DVBLCompatID, req.PreserveHDR, req.TargetCodec)
	dstDepth := req.TargetBitDepth
	if preserveHDR {
		dstDepth = 10
	} else if dstDepth <= 0 {
		dstDepth = 8
	}
	srcChroma := normalizeChroma(req.SourceChroma)
	if srcChroma == "" {
		srcChroma = Chroma420
	}
	toneMapHDR := hdr != HDRNone && !preserveHDR

	// Select decode backend. Dolby Vision tone-mapping requires software decode
	// so RPU side-data reaches libplacebo intact; when PreserveHDR keeps the
	// HDR10 base layer (Profile 7 / 8.1), hardware decode can be used directly.
	if (hdr != HDRDolbyVision || preserveHDR) && m.SupportsDecode(req.SourceCodec, srcDepth, srcChroma) {
		switch backend {
		case BackendVAAPI:
			sel.Decode = BackendVAAPI
		case BackendNVENC, BackendCUDA:
			sel.Decode = BackendCUDA
		case BackendQSV:
			sel.Decode = BackendQSV
		case BackendVulkan:
			sel.Decode = BackendVulkan
		case BackendVideoToolbox:
			sel.Decode = BackendVideoToolbox
		}
	}

	// Select encode backend.
	if m.SupportsEncode(req.TargetCodec, dstDepth) {
		switch backend {
		case BackendVAAPI:
			sel.Encode = BackendVAAPI
		case BackendNVENC, BackendCUDA:
			sel.Encode = BackendNVENC
		case BackendQSV:
			sel.Encode = BackendQSV
		case BackendVulkan:
			sel.Encode = BackendVulkan
		case BackendVideoToolbox:
			sel.Encode = BackendVideoToolbox
		}
	}

	// Select filter backend and VA-API zero-copy eligibility.
	switch {
	case toneMapHDR:
		if hdr != HDRDolbyVision &&
			sel.Decode == BackendCUDA && sel.Encode == BackendNVENC &&
			m.Filters.TonemapCUDA && !req.SourceInterlaced && !req.BurnSubtitle {
			sel.Filter = BackendCUDA
		} else if m.Filters.VulkanLibplacebo && (!req.SourceInterlaced || (backend == BackendVulkan && m.Filters.VulkanYadif)) {
			sel.Filter = BackendVulkan
		} else {
			sel.Filter = BackendSoftware
		}

	case req.SourceInterlaced:
		if backend == BackendVulkan && m.Filters.VulkanLibplacebo && m.Filters.VulkanYadif {
			sel.Filter = BackendVulkan
		} else if backend == BackendVAAPI && m.Filters.DeinterlaceVAAPI {
			sel.Filter = BackendVAAPI
			if sel.Decode == BackendVAAPI && sel.Encode == BackendVAAPI &&
				!req.BurnSubtitle && m.Filters.ScaleVAAPI && (dstDepth == 8 || dstDepth == 10) {
				sel.ZeroCopyVAAPI = true
			}
		} else if sel.Decode == BackendCUDA && sel.Encode == BackendNVENC &&
			!req.BurnSubtitle && (dstDepth == 8 || dstDepth == 10) {
			sel.Filter = BackendCUDA
		} else if sel.Decode == BackendQSV && sel.Encode == BackendQSV &&
			!req.BurnSubtitle && (dstDepth == 8 || dstDepth == 10) {
			sel.Filter = BackendQSV
		} else {
			sel.Filter = BackendSoftware
		}

	default:
		if backend == BackendVulkan && sel.Encode == BackendVulkan &&
			m.Filters.VulkanLibplacebo && (dstDepth == 8 || dstDepth == 10) {
			sel.Filter = BackendVulkan
		} else if sel.Decode == BackendVAAPI && sel.Encode == BackendVAAPI &&
			!req.BurnSubtitle && m.Filters.ScaleVAAPI && (dstDepth == 8 || dstDepth == 10) {
			sel.Filter = BackendVAAPI
			sel.ZeroCopyVAAPI = true
		} else if sel.Decode == BackendCUDA && sel.Encode == BackendNVENC &&
			!req.BurnSubtitle && m.Filters.ScaleCUDA && (dstDepth == 8 || dstDepth == 10) {
			sel.Filter = BackendCUDA
		} else if sel.Decode == BackendQSV && sel.Encode == BackendQSV &&
			!req.BurnSubtitle && m.Filters.ScaleQSV && (dstDepth == 8 || dstDepth == 10) {
			sel.Filter = BackendQSV
		} else {
			sel.Filter = BackendSoftware
		}
	}

	return sel
}

func normalizeBackend(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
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
	case BackendVideoToolbox:
		return BackendVideoToolbox
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

// NormalizeCodec canonicalizes common video and audio codec aliases into
// Goby's canonical lowercase codec identifiers.
func NormalizeCodec(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "h264", "avc", "avc1":
		return "h264"
	case "hevc", "h265", "hev1", "hvc1":
		return "hevc"
	case "av1", "av01":
		return "av1"
	case "vp9", "vp09":
		return "vp9"
	case "vp8":
		return "vp8"
	case "mpeg2", "mpeg2video":
		return "mpeg2video"
	case "vc1":
		return "vc1"
	case "aac", "mp4a":
		return "aac"
	case "opus", "libopus":
		return "opus"
	case "ac3", "ac-3":
		return "ac3"
	case "eac3", "ec-3":
		return "eac3"
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

func normalizeChroma(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return ""
	case "420", "4:2:0", "yuv420p", "yuv420p10le", "nv12", "p010", "p010le":
		return Chroma420
	case "422", "4:2:2", "yuv422p", "yuv422p10le":
		return Chroma422
	case "444", "4:4:4", "yuv444p", "yuv444p10le":
		return Chroma444
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

func normalizeHDR(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "sdr", "none":
		return HDRNone
	case "hdr10", "hdr10+", "hdr", "pq", "smpte2084":
		return HDR10
	case "hlg", "arib-std-b67":
		return HDRHLG
	case "dolbyvision", "dolby_vision", "dv", "dovi":
		return HDRDolbyVision
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

// IsHDR10CompatibleDolbyVision reports whether a Dolby Vision stream carries an
// HDR10-compatible base layer (Profile 7 or Profile 8.1) suitable for 10-bit
// HDR10 preservation or standard PQ tone-mapping. Profile 5 (IPTPQc2) and
// unknown Profile 0 always return false.
func IsHDR10CompatibleDolbyVision(dvProfile, dvBLCompatID int) bool {
	if dvProfile == 5 {
		return false
	}
	return dvBLCompatID == 1 ||
		dvProfile == 7 ||
		(dvProfile == 8 && dvBLCompatID == 0)
}

func shouldPreserveHDR(hdr string, dvProfile, dvBLCompatID int, preserve bool, targetCodec string) bool {
	if !preserve {
		return false
	}
	if NormalizeCodec(targetCodec) == "h264" {
		return false
	}
	if hdr == HDR10 || hdr == HDRHLG {
		return true
	}
	return hdr == HDRDolbyVision && IsHDR10CompatibleDolbyVision(dvProfile, dvBLCompatID)
}
