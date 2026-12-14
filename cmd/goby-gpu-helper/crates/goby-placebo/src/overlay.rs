/// Single RGBA bitmap subtitle rectangle normalized to source canvas coordinates.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OverlayRect {
    pub x: i32,
    pub y: i32,
    pub width: i32,
    pub height: i32,
}

/// Monotonically-identified bitmap subtitle cue used to avoid re-uploading
/// unchanged subtitle textures across consecutive video frames.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct BitmapOverlayCue {
    pub cue_id: u64,
    pub canvas_w: i32,
    pub canvas_h: i32,
    pub rects: Vec<OverlayRect>,
}

/// Tracks the active uploaded subtitle `cue_id` so unchanged cues reuse GPU
/// `pl_tex` textures with zero per-frame uploads.
#[derive(Debug, Default)]
pub struct GpuBitmapOverlayCache {
    uploaded_cue_id: Option<u64>,
    upload_count: u64,
}

impl GpuBitmapOverlayCache {
    pub fn new() -> Self {
        Self::default()
    }

    /// Returns `true` when `cue_id` differs from the currently cached GPU
    /// texture and requires a fresh upload.
    pub fn needs_upload(&self, cue_id: u64) -> bool {
        self.uploaded_cue_id != Some(cue_id)
    }

    pub fn mark_uploaded(&mut self, cue_id: u64) {
        self.uploaded_cue_id = Some(cue_id);
        self.upload_count += 1;
    }

    pub fn clear(&mut self) {
        self.uploaded_cue_id = None;
    }

    pub fn upload_count(&self) -> u64 {
        self.upload_count
    }
}
