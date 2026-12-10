package ffmpeg

import (
	"slices"
	"strings"
)

// Execution backend identifiers for hardware decode, filter, and encode stages.
const (
	BackendSoftware = "software"
	BackendVAAPI    = "vaapi"
	BackendNVENC    = "nvenc"
	BackendQSV      = "qsv"
	BackendVulkan   = "vulkan"
	BackendCUDA     = "cuda"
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
// micro-probes. In particular, AMD radeonsi VA-API VPP deinterlacing is known
// to fail on gfx1150, so DeinterlaceVAAPI must remain false unless verified.
// Similarly, VAAPIVulkanReverseHWMap must only be true when a real micro-probe
// confirms non-blank output through Vulkan libplacebo -> reverse VA-API hwmap.
type FilterCap struct {
	ScaleVAAPI              bool `json:"scale_vaapi"`
	DeinterlaceVAAPI        bool `json:"deinterlace_vaapi"`
	VulkanLibplacebo        bool `json:"vulkan_libplacebo"`
	VulkanYadif             bool `json:"vulkan_yadif"`
	VAAPIVulkanReverseHWMap bool `json:"vaapi_vulkan_reverse_hwmap"`
	ScaleCUDA               bool `json:"scale_cuda"`
	ScaleQSV                bool `json:"scale_qsv"`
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
	wantCodec := normalizeCodec(codec)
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
		if normalizeCodec(cap.Codec) != wantCodec {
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
	if backend == "" || backend == BackendSoftware || backend == BackendVulkan {
		return false
	}
	wantCodec := normalizeCodec(codec)
	if wantCodec == "" {
		return false
	}
	if bitDepth <= 0 {
		bitDepth = 8
	}

	for _, cap := range m.Encode {
		if normalizeCodec(cap.Codec) != wantCodec {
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
//   - Full VA-API progressive 8-bit and 10-bit SDR uses zero-copy scale_vaapi.
//   - Interlaced sources never use deinterlace_vaapi when DeinterlaceVAAPI is false,
//     routing through Vulkan YADIF when available or software bwdif otherwise.
//   - HDR10, HLG, and Dolby Vision tone-mapping route through Vulkan libplacebo
//     when supported, otherwise software zscale/tonemap. Dolby Vision forces
//     software decode so RPU frame side-data is never dropped before libplacebo.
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
	preserveHDR := shouldPreserveHDR(hdr, req.PreserveHDR, req.TargetCodec)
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

	// Select decode backend. Dolby Vision requires software decode so RPU side
	// data reaches libplacebo intact.
	if hdr != HDRDolbyVision && m.SupportsDecode(req.SourceCodec, srcDepth, srcChroma) {
		switch backend {
		case BackendVAAPI:
			sel.Decode = BackendVAAPI
		case BackendNVENC, BackendCUDA:
			sel.Decode = BackendCUDA
		case BackendQSV:
			sel.Decode = BackendQSV
		case BackendVulkan:
			sel.Decode = BackendVulkan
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
		}
	}

	// Select filter backend and VA-API zero-copy eligibility.
	switch {
	case toneMapHDR:
		if m.Filters.VulkanLibplacebo {
			sel.Filter = BackendVulkan
		} else {
			sel.Filter = BackendSoftware
		}

	case req.SourceInterlaced:
		if backend == BackendVAAPI && m.Filters.DeinterlaceVAAPI {
			sel.Filter = BackendVAAPI
			if sel.Decode == BackendVAAPI && sel.Encode == BackendVAAPI &&
				!req.BurnSubtitle && m.Filters.ScaleVAAPI && (dstDepth == 8 || dstDepth == 10) {
				sel.ZeroCopyVAAPI = true
			}
		} else if m.Filters.VulkanYadif {
			sel.Filter = BackendVulkan
		} else {
			sel.Filter = BackendSoftware
		}

	default:
		if sel.Decode == BackendVAAPI && sel.Encode == BackendVAAPI &&
			!req.BurnSubtitle && m.Filters.ScaleVAAPI && (dstDepth == 8 || dstDepth == 10) {
			sel.Filter = BackendVAAPI
			sel.ZeroCopyVAAPI = true
		} else if sel.Decode == BackendCUDA && sel.Encode == BackendNVENC &&
			!req.BurnSubtitle && m.Filters.ScaleCUDA && (dstDepth == 8 || dstDepth == 10) {
			sel.Filter = BackendNVENC
		} else if sel.Decode == BackendQSV && sel.Encode == BackendQSV &&
			!req.BurnSubtitle && m.Filters.ScaleQSV && (dstDepth == 8 || dstDepth == 10) {
			sel.Filter = BackendQSV
		} else {
			sel.Filter = BackendSoftware
		}
	}

	return sel
}

// ProbeCommand constructs a minimal real micro-probe FFmpeg argv slice
// (synthetic 256x144 0.2s black source into the null muxer) suitable for
// startup hardware verification via exec.CommandContext.
func ProbeCommand(backend, devicePath, encoder string) []string {
	b := normalizeBackend(backend)
	enc := strings.TrimSpace(encoder)
	dev := strings.TrimSpace(devicePath)

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "error",
	}

	switch b {
	case BackendVAAPI:
		if dev == "" {
			dev = defaultDRIDevice
		}
		args = append(args,
			"-init_hw_device", "vaapi=probe:"+dev,
			"-filter_hw_device", "probe",
			"-f", "lavfi",
			"-i", "color=c=black:s=256x144:d=0.2:r=25",
		)
		if enc == "deinterlace_vaapi" {
			args = append(args,
				"-vf", "format=nv12,hwupload,deinterlace_vaapi=mode=default:rate=frame:auto=0,hwdownload,format=nv12",
				"-c:v", "rawvideo",
			)
		} else {
			if enc == "" {
				enc = "h264_vaapi"
			}
			args = append(args,
				"-vf", "format=nv12,hwupload",
				"-c:v", enc,
			)
		}

	case BackendQSV:
		if dev == "" {
			dev = defaultDRIDevice
		}
		args = append(args,
			"-init_hw_device", "vaapi=probeva:"+dev,
			"-init_hw_device", "qsv=probe@probeva",
			"-filter_hw_device", "probe",
			"-f", "lavfi",
			"-i", "color=c=black:s=256x144:d=0.2:r=25",
		)
		if enc == "scale_qsv" {
			args = append(args,
				"-vf", "format=nv12,hwupload=extra_hw_frames=16,scale_qsv=w=128:h=72:format=nv12,hwdownload,format=nv12",
				"-c:v", "rawvideo",
			)
		} else {
			if enc == "" {
				enc = "h264_qsv"
			}
			args = append(args,
				"-vf", "format=nv12,hwupload=extra_hw_frames=16",
				"-c:v", enc,
			)
		}

	case BackendNVENC, BackendCUDA:
		if dev == "" {
			dev = defaultCUDADevice
		}
		args = append(args,
			"-init_hw_device", "cuda=probe:"+dev,
			"-filter_hw_device", "probe",
			"-f", "lavfi",
			"-i", "color=c=black:s=256x144:d=0.2:r=25",
		)
		if enc == "scale_cuda" || enc == "scale_npp" {
			args = append(args,
				"-vf", "format=nv12,hwupload_cuda,"+enc+"=w=128:h=72:format=nv12,hwdownload,format=nv12",
				"-c:v", "rawvideo",
			)
		} else {
			if enc == "" {
				enc = "h264_nvenc"
			}
			args = append(args,
				"-vf", "format=nv12",
				"-c:v", enc,
			)
		}

	case BackendVulkan:
		if dev != "" {
			args = append(args,
				"-init_hw_device", "drm=probedrm:"+dev,
				"-init_hw_device", "vulkan=probevk@probedrm",
				"-filter_hw_device", "probevk",
			)
		} else {
			args = append(args,
				"-init_hw_device", "vulkan=probevk",
				"-filter_hw_device", "probevk",
			)
		}
		args = append(args,
			"-f", "lavfi",
			"-i", "color=c=black:s=256x144:d=0.2:r=25",
		)
		switch enc {
		case "yadif", "vulkan_yadif":
			args = append(args,
				"-vf", "libplacebo=format=yuv420p:deinterlace=yadif:send_fields=0",
				"-c:v", "rawvideo",
			)
		case "", "libplacebo":
			args = append(args,
				"-vf", "libplacebo=format=yuv420p:colorspace=bt709:color_primaries=bt709:color_trc=bt709:range=tv",
				"-c:v", "rawvideo",
			)
		default:
			args = append(args,
				"-vf", "libplacebo=format=yuv420p",
				"-c:v", enc,
			)
		}

	default:
		if enc == "" {
			enc = "libx264"
		}
		args = append(args,
			"-f", "lavfi",
			"-i", "color=c=black:s=256x144:d=0.2:r=25",
			"-vf", "format=yuv420p",
			"-c:v", enc,
		)
	}

	return append(args, "-frames:v", "5", "-f", "null", "-")
}

// VAAPIVulkanReverseHWMapProbeCommand constructs a real startup micro-probe
// FFmpeg argv slice that uploads a non-black synthetic frame to VA-API, maps
// zero-copy into Vulkan libplacebo, reverse-maps back to VA-API via
// hwmap=derive_device=vaapi:reverse=1, and writes 1 raw NV12 frame to pipe:1 so
// the prober can verify both driver acceptance and non-blank pixel output.
func VAAPIVulkanReverseHWMapProbeCommand(devicePath string) []string {
	dev := strings.TrimSpace(devicePath)
	if dev == "" {
		dev = defaultDRIDevice
	}
	return []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "error",
		"-init_hw_device", "drm=probedrm:" + dev,
		"-init_hw_device", "vaapi=probeva@probedrm",
		"-init_hw_device", "vulkan=probevk@probedrm",
		"-filter_hw_device", "probeva",
		"-f", "lavfi",
		"-i", "color=c=white:s=256x144:d=0.2:r=25",
		"-vf", "format=p010le,hwupload,hwmap=derive_device=vulkan,libplacebo=w=256:h=144:format=nv12:colorspace=bt709:color_primaries=bt709:color_trc=bt709:range=tv:tonemapping=bt.2390:peak_detect=0,hwmap=derive_device=vaapi:reverse=1,hwdownload,format=nv12",
		"-c:v", "rawvideo",
		"-pix_fmt", "nv12",
		"-frames:v", "1",
		"-f", "rawvideo",
		"pipe:1",
	}
}

// EncodeProbeCommand constructs a minimal real hardware encode micro-probe
// FFmpeg argv slice for the requested encoder and bit depth (8 or 10).
// For 8-bit probes it delegates directly to ProbeCommand.
func EncodeProbeCommand(backend, devicePath, encoder string, bitDepth int) []string {
	if bitDepth < 10 {
		return ProbeCommand(backend, devicePath, encoder)
	}
	b := normalizeBackend(backend)
	enc := strings.TrimSpace(encoder)
	dev := strings.TrimSpace(devicePath)

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "error",
	}

	switch b {
	case BackendVAAPI:
		if dev == "" {
			dev = defaultDRIDevice
		}
		if enc == "" {
			enc = "hevc_vaapi"
		}
		args = append(args,
			"-init_hw_device", "vaapi=probe:"+dev,
			"-filter_hw_device", "probe",
			"-f", "lavfi",
			"-i", "color=c=black:s=256x144:d=0.2:r=25",
			"-vf", "format=p010le,hwupload",
			"-c:v", enc,
		)
	case BackendQSV:
		if dev == "" {
			dev = defaultDRIDevice
		}
		if enc == "" {
			enc = "hevc_qsv"
		}
		args = append(args,
			"-init_hw_device", "vaapi=probeva:"+dev,
			"-init_hw_device", "qsv=probe@probeva",
			"-filter_hw_device", "probe",
			"-f", "lavfi",
			"-i", "color=c=black:s=256x144:d=0.2:r=25",
			"-vf", "format=p010le,hwupload=extra_hw_frames=16",
			"-c:v", enc,
		)
	case BackendNVENC, BackendCUDA:
		if dev == "" {
			dev = defaultCUDADevice
		}
		if enc == "" {
			enc = "hevc_nvenc"
		}
		args = append(args,
			"-init_hw_device", "cuda=probe:"+dev,
			"-filter_hw_device", "probe",
			"-f", "lavfi",
			"-i", "color=c=black:s=256x144:d=0.2:r=25",
			"-vf", "format=p010le",
			"-c:v", enc,
		)
	default:
		if enc == "" {
			enc = "libx265"
		}
		args = append(args,
			"-f", "lavfi",
			"-i", "color=c=black:s=256x144:d=0.2:r=25",
			"-vf", "format=yuv420p10le",
			"-c:v", enc,
		)
	}

	if strings.HasPrefix(enc, "hevc_") || enc == "libx265" {
		args = append(args, "-profile:v", "main10")
	} else if strings.HasPrefix(enc, "av1_") || enc == "libaom-av1" || enc == "libsvtav1" {
		args = append(args, "-profile:v", "main")
	}

	return append(args, "-frames:v", "5", "-f", "null", "-")
}

// DecodeProbeSampleCommand constructs a fast, self-contained synthetic FFmpeg
// argv slice that generates a 2-frame Matroska bitstream to pipe:1 for the
// given codec ("h264", "hevc", "av1") and bit depth (8 or 10). The resulting
// in-memory bytes feed directly into DecodeProbeCommand via stdin (zero temp
// files, zero shell pipes).
func DecodeProbeSampleCommand(codec string, bitDepth int) []string {
	return decodeProbeSampleCommandWithEncoder(codec, bitDepth, "")
}

func decodeProbeSampleCommandWithEncoder(codec string, bitDepth int, encoderOverride string) []string {
	c := normalizeCodec(codec)
	if c == "" {
		c = "h264"
	}
	if bitDepth >= 10 {
		bitDepth = 10
	} else {
		bitDepth = 8
	}
	pixFmt := swPixelFormat(bitDepth)
	if c == "h264" {
		bitDepth = 8
		pixFmt = "yuv420p"
	}

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "error",
		"-f", "lavfi",
		"-i", "color=c=black:s=256x144:d=0.1:r=25",
		"-frames:v", "2",
		"-vf", "format=" + pixFmt,
		"-pix_fmt", pixFmt,
	}

	switch c {
	case "hevc":
		enc := encoderOverride
		if enc == "" {
			enc = "libx265"
		}
		profile := "main"
		if bitDepth == 10 {
			profile = "main10"
		}
		args = append(args,
			"-c:v", enc,
			"-preset", "ultrafast",
			"-profile:v", profile,
			"-x265-params", "log-level=none:pools=none:frame-threads=1",
		)
	case "av1":
		enc := encoderOverride
		if enc == "" {
			enc = "libaom-av1"
		}
		args = append(args, "-c:v", enc)
		if enc == "libsvtav1" {
			args = append(args, "-preset", "12")
		} else {
			args = append(args, "-usage", "realtime", "-cpu-used", "8", "-row-mt", "1", "-lag-in-frames", "0")
		}
	default:
		enc := encoderOverride
		if enc == "" {
			enc = "libx264"
		}
		args = append(args,
			"-c:v", enc,
			"-preset", "ultrafast",
			"-profile:v", "main",
		)
	}

	return append(args, "-f", "matroska", "pipe:1")
}

// DecodeProbeCommand constructs a minimal real hardware decode micro-probe
// FFmpeg argv slice that reads a synthetic Matroska bitstream from pipe:0,
// initializes the requested hardware decoder for (codec, bitDepth), and
// enforces a hardware surface download (hwdownload) so any silent CPU decode
// fallback exits non-zero.
func DecodeProbeCommand(backend, devicePath, codec string, bitDepth int) []string {
	b := normalizeBackend(backend)
	dev := strings.TrimSpace(devicePath)
	c := normalizeCodec(codec)
	if c == "" {
		c = "h264"
	}
	if bitDepth >= 10 {
		bitDepth = 10
	} else {
		bitDepth = 8
	}
	hwFmt := hwPixelFormat(bitDepth)
	swFmt := swPixelFormat(bitDepth)

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "error",
	}

	isHW := true
	switch b {
	case BackendVAAPI:
		if dev == "" {
			dev = defaultDRIDevice
		}
		args = append(args,
			"-init_hw_device", "vaapi=probe:"+dev,
			"-hwaccel", "vaapi",
			"-hwaccel_device", "probe",
			"-hwaccel_output_format", "vaapi",
		)
	case BackendQSV:
		if dev == "" {
			dev = defaultDRIDevice
		}
		args = append(args,
			"-init_hw_device", "vaapi=probeva:"+dev,
			"-init_hw_device", "qsv=probe@probeva",
			"-hwaccel", "qsv",
			"-hwaccel_device", "probe",
			"-hwaccel_output_format", "qsv",
		)
	case BackendNVENC, BackendCUDA:
		if dev == "" {
			dev = defaultCUDADevice
		}
		args = append(args,
			"-init_hw_device", "cuda=probe:"+dev,
			"-hwaccel", "cuda",
			"-hwaccel_device", "probe",
			"-hwaccel_output_format", "cuda",
		)
	case BackendVulkan:
		if dev != "" {
			args = append(args,
				"-init_hw_device", "drm=probedrm:"+dev,
				"-init_hw_device", "vulkan=probevk@probedrm",
			)
		} else {
			args = append(args,
				"-init_hw_device", "vulkan=probevk",
			)
		}
		args = append(args,
			"-hwaccel", "vulkan",
			"-hwaccel_device", "probevk",
			"-hwaccel_output_format", "vulkan",
		)
	default:
		isHW = false
	}

	args = append(args,
		"-protocol_whitelist", "file,pipe",
		"-f", decodeProbeInputFormat(c),
		"-c:v", c,
		"-i", "pipe:0",
	)
	if isHW {
		// hwdownload only accepts genuine GPU surfaces, rejecting any silent
		// software-decode fallback with a non-zero exit code.
		args = append(args, "-vf", "hwdownload,format="+hwFmt)
	} else {
		args = append(args, "-vf", "format="+swFmt)
	}
	return append(args, "-frames:v", "1", "-f", "null", "-")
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
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

func normalizeCodec(s string) string {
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

func shouldPreserveHDR(hdr string, preserve bool, targetCodec string) bool {
	if !preserve {
		return false
	}
	if normalizeCodec(targetCodec) == "h264" {
		return false
	}
	return hdr == HDR10 || hdr == HDRHLG
}

// HasProfile reports whether cap lists the given profile (case-insensitive).
func (c CodecCap) HasProfile(profile string) bool {
	want := strings.ToLower(strings.TrimSpace(profile))
	return slices.ContainsFunc(c.Profiles, func(p string) bool {
		return strings.ToLower(strings.TrimSpace(p)) == want
	})
}
