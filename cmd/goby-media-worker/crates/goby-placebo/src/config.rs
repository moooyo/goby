use std::env;

/// Selects the active video processing backend via `GOBY_VIDEO_PIPELINE`.
/// Defaults to `Placebo` (direct `libplacebo` GPU pipeline).
/// Set `GOBY_VIDEO_PIPELINE=cpu` to force the direct `libswscale` + `libass` CPU pipeline.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PipelineMode {
    Cpu,
    Placebo,
}

impl PipelineMode {
    pub fn parse(raw: &str) -> Self {
        match raw.trim().to_ascii_lowercase().as_str() {
            "cpu" | "sw" | "software" => Self::Cpu,
            _ => Self::Placebo,
        }
    }

    pub fn from_env() -> Self {
        env::var("GOBY_VIDEO_PIPELINE")
            .map(|v| Self::parse(&v))
            .unwrap_or(Self::Placebo)
    }

    /// Explicit opt-in flag (`GOBY_PLACEBO_ALLOW_SW_VULKAN=1|true`) permitting
    /// software Vulkan ICDs (such as Mesa Lavapipe) for headless CI quality-gate
    /// verification. Always defaults to `false` in production.
    pub fn allow_sw_vulkan_from_env() -> bool {
        env::var("GOBY_PLACEBO_ALLOW_SW_VULKAN")
            .map(|v| matches!(v.trim().to_ascii_lowercase().as_str(), "1" | "true" | "yes"))
            .unwrap_or(false)
    }
}

/// Selects the `pl_renderer` scaling preset via `GOBY_PLACEBO_PRESET`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PlaceboPreset {
    Fast,
    Balanced,
    Quality,
}

impl PlaceboPreset {
    pub fn parse(raw: &str) -> Self {
        match raw.trim().to_ascii_lowercase().as_str() {
            "fast" => Self::Fast,
            "quality" | "high" => Self::Quality,
            _ => Self::Balanced,
        }
    }

    pub fn from_env() -> Self {
        env::var("GOBY_PLACEBO_PRESET")
            .map(|v| Self::parse(&v))
            .unwrap_or(Self::Balanced)
    }

    pub(crate) fn as_ffi(self) -> i32 {
        match self {
            Self::Fast => crate::ffi::GOBY_PL_PRESET_FAST as i32,
            Self::Balanced => crate::ffi::GOBY_PL_PRESET_BALANCED as i32,
            Self::Quality => crate::ffi::GOBY_PL_PRESET_QUALITY as i32,
        }
    }
}

/// Typed backing of a direct `libplacebo` output surface pool.
/// Replaces untyped hardware booleans so VA-API, Intel QSV (backed by
/// `vaapi_parent_ctx`), CUDA/NVENC, native Vulkan Video, and software pools
/// always derive their matching `AVPixelFormat` and `AVHWDeviceType`
/// unambiguously.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum OutputPoolKind {
    Software,
    Vaapi,
    Qsv,
    Cuda,
    Vulkan,
}

impl OutputPoolKind {
    /// Resolves the typed output pool kind for a direct `libplacebo` encoder backend.
    /// Returns `None` for backends that do not use direct `libplacebo` output pools
    /// (such as `videotoolbox` or unrecognized strings).
    pub fn from_encode_backend(backend: &str) -> Option<Self> {
        let trimmed = backend.trim();
        if trimmed.is_empty() || trimmed.eq_ignore_ascii_case("software") {
            Some(Self::Software)
        } else if trimmed.eq_ignore_ascii_case("vaapi") {
            Some(Self::Vaapi)
        } else if trimmed.eq_ignore_ascii_case("qsv") {
            Some(Self::Qsv)
        } else if trimmed.eq_ignore_ascii_case("cuda") || trimmed.eq_ignore_ascii_case("nvenc") {
            Some(Self::Cuda)
        } else if trimmed.eq_ignore_ascii_case("vulkan") {
            Some(Self::Vulkan)
        } else {
            None
        }
    }

    pub fn from_hw_device_type(hw_type: goby_libav::ffi::AVHWDeviceType) -> Option<Self> {
        if hw_type == goby_libav::ffi::AV_HWDEVICE_TYPE_NONE {
            Some(Self::Software)
        } else if hw_type == goby_libav::ffi::AV_HWDEVICE_TYPE_VAAPI {
            Some(Self::Vaapi)
        } else if hw_type == goby_libav::ffi::AV_HWDEVICE_TYPE_QSV {
            Some(Self::Qsv)
        } else if hw_type == goby_libav::ffi::AV_HWDEVICE_TYPE_CUDA {
            Some(Self::Cuda)
        } else if hw_type == goby_libav::ffi::AV_HWDEVICE_TYPE_VULKAN {
            Some(Self::Vulkan)
        } else {
            None
        }
    }

    pub fn hw_device_type(self) -> goby_libav::ffi::AVHWDeviceType {
        match self {
            Self::Software => goby_libav::ffi::AV_HWDEVICE_TYPE_NONE,
            Self::Vaapi => goby_libav::ffi::AV_HWDEVICE_TYPE_VAAPI,
            Self::Qsv => goby_libav::ffi::AV_HWDEVICE_TYPE_QSV,
            Self::Cuda => goby_libav::ffi::AV_HWDEVICE_TYPE_CUDA,
            Self::Vulkan => goby_libav::ffi::AV_HWDEVICE_TYPE_VULKAN,
        }
    }

    /// Derives the exact `AVCodecContext.pix_fmt` required by this typed output pool.
    pub fn encoder_pix_fmt(
        self,
        sw_format: goby_libav::ffi::AVPixelFormat,
    ) -> goby_libav::ffi::AVPixelFormat {
        match self {
            Self::Software => sw_format,
            Self::Vaapi => goby_libav::ffi::AV_PIX_FMT_VAAPI,
            Self::Qsv => goby_libav::ffi::AV_PIX_FMT_QSV,
            Self::Cuda => goby_libav::ffi::AV_PIX_FMT_CUDA,
            Self::Vulkan => goby_libav::ffi::AV_PIX_FMT_VULKAN,
        }
    }

    pub fn is_hardware(self) -> bool {
        !matches!(self, Self::Software)
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Software => "software",
            Self::Vaapi => "vaapi",
            Self::Qsv => "qsv",
            Self::Cuda => "cuda",
            Self::Vulkan => "vulkan",
        }
    }
}

/// Reports whether `fmt` is a hardware-surface `AVPixelFormat` rather than a
/// linear/software pixel layout.
pub fn is_hw_pixel_format(fmt: goby_libav::ffi::AVPixelFormat) -> bool {
    fmt == goby_libav::ffi::AV_PIX_FMT_VAAPI
        || fmt == goby_libav::ffi::AV_PIX_FMT_CUDA
        || fmt == goby_libav::ffi::AV_PIX_FMT_VULKAN
        || fmt == goby_libav::ffi::AV_PIX_FMT_QSV
        || fmt == goby_libav::ffi::AV_PIX_FMT_DRM_PRIME
        || fmt == goby_libav::ffi::AV_PIX_FMT_VIDEOTOOLBOX
}

/// Validates that `sw_format` is a legal underlying pixel layout for `kind`.
pub fn validate_output_pool_sw_format(
    kind: OutputPoolKind,
    sw_format: goby_libav::ffi::AVPixelFormat,
) -> Result<(), String> {
    if sw_format == goby_libav::ffi::AV_PIX_FMT_NONE || is_hw_pixel_format(sw_format) {
        return Err(format!(
            "invalid {} output pool sw_format {}",
            kind.as_str(),
            sw_format as i32
        ));
    }
    if kind.is_hardware()
        && sw_format != goby_libav::ffi::AV_PIX_FMT_NV12
        && sw_format != goby_libav::ffi::AV_PIX_FMT_P010LE
    {
        return Err(format!(
            "unsupported {} output pool sw_format {} (expected NV12 or P010LE)",
            kind.as_str(),
            sw_format as i32
        ));
    }
    Ok(())
}

/// Compact 4-field key for pooled GPU/software output render targets, replacing
/// the 22-field `VideoGraphKey` required by `AVFilterGraph`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct OutputPoolKey {
    pub kind: OutputPoolKind,
    pub sw_format: goby_libav::ffi::AVPixelFormat,
    pub width: i32,
    pub height: i32,
}

impl OutputPoolKey {
    pub fn software(
        sw_format: goby_libav::ffi::AVPixelFormat,
        width: i32,
        height: i32,
    ) -> Self {
        Self {
            kind: OutputPoolKind::Software,
            sw_format,
            width,
            height,
        }
    }

    pub fn vaapi(
        sw_format: goby_libav::ffi::AVPixelFormat,
        width: i32,
        height: i32,
    ) -> Self {
        Self {
            kind: OutputPoolKind::Vaapi,
            sw_format,
            width,
            height,
        }
    }

    pub fn qsv(
        sw_format: goby_libav::ffi::AVPixelFormat,
        width: i32,
        height: i32,
    ) -> Self {
        Self {
            kind: OutputPoolKind::Qsv,
            sw_format,
            width,
            height,
        }
    }

    pub fn cuda(
        sw_format: goby_libav::ffi::AVPixelFormat,
        width: i32,
        height: i32,
    ) -> Self {
        Self {
            kind: OutputPoolKind::Cuda,
            sw_format,
            width,
            height,
        }
    }

    pub fn vulkan(
        sw_format: goby_libav::ffi::AVPixelFormat,
        width: i32,
        height: i32,
    ) -> Self {
        Self {
            kind: OutputPoolKind::Vulkan,
            sw_format,
            width,
            height,
        }
    }

    pub fn encoder_pix_fmt(self) -> goby_libav::ffi::AVPixelFormat {
        self.kind.encoder_pix_fmt(self.sw_format)
    }

    pub fn hw_device_type(self) -> goby_libav::ffi::AVHWDeviceType {
        self.kind.hw_device_type()
    }
}

/// Per-frame render request passed into `render_frame_with_overlays`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct RenderRequest {
    pub preset: PlaceboPreset,
    pub preserve_hdr: bool,
    pub deinterlace: bool,
}

impl Default for RenderRequest {
    fn default() -> Self {
        Self {
            preset: PlaceboPreset::Balanced,
            preserve_hdr: false,
            deinterlace: false,
        }
    }
}
