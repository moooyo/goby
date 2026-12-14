use std::env;

/// Selects the active video processing backend via `GOBY_VIDEO_PIPELINE`.
/// Defaults to `AvFilter` during RFC Phases 1-3 until Phase 4 default cutover.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PipelineMode {
    AvFilter,
    Placebo,
}

impl PipelineMode {
    pub fn parse(raw: &str) -> Self {
        match raw.trim().to_ascii_lowercase().as_str() {
            "placebo" | "libplacebo" | "direct" => Self::Placebo,
            _ => Self::AvFilter,
        }
    }

    pub fn from_env() -> Self {
        env::var("GOBY_VIDEO_PIPELINE")
            .map(|v| Self::parse(&v))
            .unwrap_or(Self::AvFilter)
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
