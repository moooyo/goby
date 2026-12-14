use std::env;

/// Selects the active video processing backend via `GOBY_VIDEO_PIPELINE`.
/// Defaults to `Placebo` (direct `libplacebo` GPU pipeline, RFC Phase 4).
/// Set `GOBY_VIDEO_PIPELINE=avfilter` to force the legacy CPU/fallback `AVFilterGraph`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PipelineMode {
    AvFilter,
    Placebo,
}

impl PipelineMode {
    pub fn parse(raw: &str) -> Self {
        match raw.trim().to_ascii_lowercase().as_str() {
            "avfilter" | "legacy" => Self::AvFilter,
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

/// Compact 4-field key for pooled GPU output render targets, replacing the
/// 22-field `VideoGraphKey` required by `AVFilterGraph`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct OutputPoolKey {
    pub hw_type: i32,
    pub sw_format: i32,
    pub width: i32,
    pub height: i32,
}

/// Per-frame render request passed into `PlGpuContext::render_avframe`.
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
