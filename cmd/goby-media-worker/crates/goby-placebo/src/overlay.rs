use std::ffi::c_int;
use std::ptr;

use crate::device::PlGpuContext;
use crate::ffi;

/// Single RGBA bitmap overlay rectangle normalized to source canvas coordinates.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OverlayRect {
    pub x: i32,
    pub y: i32,
    pub width: i32,
    pub height: i32,
}

/// Borrowed RGBA bitmap rectangle ready for upload to `GpuBitmapOverlayCache`.
#[derive(Debug, Clone, Copy)]
pub struct BitmapOverlayRectRef<'a> {
    pub x: i32,
    pub y: i32,
    pub w: i32,
    pub h: i32,
    pub rgba: &'a [u8],
}

/// Borrowed R8 monochrome tinted glyph rectangle ready for upload to
/// `GpuMonoOverlayCache` (`color_rgba` uses `R<<24 | G<<16 | B<<8 | (255-A)`).
#[derive(Debug, Clone, Copy)]
pub struct MonoOverlayRectRef<'a> {
    pub dst_x: i32,
    pub dst_y: i32,
    pub w: i32,
    pub h: i32,
    pub stride: i32,
    pub color_rgba: u32,
    pub bitmap: &'a [u8],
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

/// Tracks the active uploaded subtitle `cue_id` and owns the resident GPU
/// RGBA8 `pl_tex` atlas (`goby_pl_bitmap_cache`) so unchanged cues reuse GPU
/// textures with zero per-frame uploads.
pub struct GpuBitmapOverlayCache {
    uploaded_cue_id: Option<u64>,
    upload_count: u64,
    raw: *mut ffi::goby_pl_bitmap_cache,
    gpu: ffi::pl_gpu,
}

impl std::fmt::Debug for GpuBitmapOverlayCache {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("GpuBitmapOverlayCache")
            .field("uploaded_cue_id", &self.uploaded_cue_id)
            .field("upload_count", &self.upload_count)
            .field("has_native_cache", &(!self.raw.is_null()))
            .finish()
    }
}

impl Default for GpuBitmapOverlayCache {
    fn default() -> Self {
        Self::new()
    }
}

impl GpuBitmapOverlayCache {
    pub fn new() -> Self {
        Self {
            uploaded_cue_id: None,
            upload_count: 0,
            raw: ptr::null_mut(),
            gpu: ptr::null(),
        }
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
        if !self.raw.is_null() {
            unsafe {
                ffi::goby_pl_bitmap_cache_clear(self.raw);
            }
        }
    }

    pub fn upload_count(&self) -> u64 {
        self.upload_count
    }

    /// Synchronizes an active bitmap subtitle cue into the GPU RGBA8 atlas.
    /// No-ops with zero GPU uploads when `cue_id` matches the already-uploaded cue.
    pub fn sync_cue(
        &mut self,
        ctx: &PlGpuContext,
        cue_id: u64,
        canvas_w: i32,
        canvas_h: i32,
        rects: &[BitmapOverlayRectRef<'_>],
    ) -> Result<(), String> {
        if rects.is_empty() {
            self.clear();
            return Ok(());
        }
        if !self.needs_upload(cue_id) && !self.raw.is_null() {
            return Ok(());
        }
        if self.raw.is_null() {
            let created = unsafe { ffi::goby_pl_bitmap_cache_create() };
            if created.is_null() {
                return Err("goby_pl_bitmap_cache_create returned null".to_string());
            }
            self.raw = created;
            self.gpu = ctx.gpu();
        }
        let mut c_rects: Vec<ffi::goby_pl_bitmap_rect> = Vec::with_capacity(rects.len());
        for r in rects {
            let expected = (r.w.max(0) as usize)
                .saturating_mul(r.h.max(0) as usize)
                .saturating_mul(4);
            if r.w <= 0 || r.h <= 0 || r.rgba.len() < expected {
                continue;
            }
            c_rects.push(ffi::goby_pl_bitmap_rect {
                x: r.x as c_int,
                y: r.y as c_int,
                w: r.w as c_int,
                h: r.h as c_int,
                rgba: r.rgba.as_ptr(),
            });
        }
        if c_rects.is_empty() {
            self.clear();
            return Ok(());
        }
        let rc = unsafe {
            ffi::goby_pl_bitmap_cache_update(
                self.raw,
                ctx.gpu(),
                cue_id,
                canvas_w as c_int,
                canvas_h as c_int,
                c_rects.as_ptr(),
                c_rects.len() as c_int,
            )
        };
        if rc != 0 {
            self.uploaded_cue_id = None;
            return Err(format!("goby_pl_bitmap_cache_update failed with status {}", rc));
        }
        self.mark_uploaded(cue_id);
        Ok(())
    }

    pub(crate) fn as_mut_ptr(&mut self) -> *mut ffi::goby_pl_bitmap_cache {
        if self.uploaded_cue_id.is_some() {
            self.raw
        } else {
            ptr::null_mut()
        }
    }
}

impl Drop for GpuBitmapOverlayCache {
    fn drop(&mut self) {
        if !self.raw.is_null() {
            unsafe {
                ffi::goby_pl_bitmap_cache_destroy(&mut self.raw, self.gpu);
            }
        }
    }
}

/// Resident GPU R8 monochrome tinted glyph atlas (`PL_OVERLAY_MONOCHROME`).
/// Completely decoupled from `libass` — callers (such as `goby-sub-render`)
/// feed generic R8 coverage rectangles only when the rasterized glyph set
/// changes.
pub struct GpuMonoOverlayCache {
    active: bool,
    raw: *mut ffi::goby_pl_mono_cache,
    gpu: ffi::pl_gpu,
}

impl std::fmt::Debug for GpuMonoOverlayCache {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("GpuMonoOverlayCache")
            .field("active", &self.active)
            .field("has_native_cache", &(!self.raw.is_null()))
            .finish()
    }
}

impl Default for GpuMonoOverlayCache {
    fn default() -> Self {
        Self::new()
    }
}

impl GpuMonoOverlayCache {
    pub fn new() -> Self {
        Self {
            active: false,
            raw: ptr::null_mut(),
            gpu: ptr::null(),
        }
    }

    pub fn is_active(&self) -> bool {
        self.active && !self.raw.is_null()
    }

    pub fn clear(&mut self) {
        self.active = false;
        if !self.raw.is_null() {
            unsafe {
                ffi::goby_pl_mono_cache_clear(self.raw);
            }
        }
    }

    /// Uploads a fresh set of R8 monochrome rectangles into the GPU atlas.
    pub fn sync_rects(
        &mut self,
        ctx: &PlGpuContext,
        canvas_w: i32,
        canvas_h: i32,
        rects: &[MonoOverlayRectRef<'_>],
    ) -> Result<(), String> {
        if rects.is_empty() {
            self.clear();
            return Ok(());
        }
        if self.raw.is_null() {
            let created = unsafe { ffi::goby_pl_mono_cache_create() };
            if created.is_null() {
                return Err("goby_pl_mono_cache_create returned null".to_string());
            }
            self.raw = created;
            self.gpu = ctx.gpu();
        }
        let mut c_rects: Vec<ffi::goby_pl_mono_rect> = Vec::with_capacity(rects.len());
        for r in rects {
            let need = (r.h.max(0) as usize).saturating_mul(r.stride.max(0) as usize);
            if r.w <= 0 || r.h <= 0 || r.stride < r.w || r.bitmap.len() < need {
                continue;
            }
            c_rects.push(ffi::goby_pl_mono_rect {
                dst_x: r.dst_x as c_int,
                dst_y: r.dst_y as c_int,
                w: r.w as c_int,
                h: r.h as c_int,
                stride: r.stride as c_int,
                color_rgba: r.color_rgba,
                bitmap: r.bitmap.as_ptr(),
            });
        }
        if c_rects.is_empty() {
            self.clear();
            return Ok(());
        }
        let rc = unsafe {
            ffi::goby_pl_mono_cache_update(
                self.raw,
                ctx.gpu(),
                canvas_w as c_int,
                canvas_h as c_int,
                c_rects.as_ptr(),
                c_rects.len() as c_int,
            )
        };
        if rc != 0 {
            self.active = false;
            return Err(format!("goby_pl_mono_cache_update failed with status {}", rc));
        }
        self.active = true;
        Ok(())
    }

    pub(crate) fn as_mut_ptr(&mut self) -> *mut ffi::goby_pl_mono_cache {
        if self.active {
            self.raw
        } else {
            ptr::null_mut()
        }
    }
}

impl Drop for GpuMonoOverlayCache {
    fn drop(&mut self) {
        if !self.raw.is_null() {
            unsafe {
                ffi::goby_pl_mono_cache_destroy(&mut self.raw, self.gpu);
            }
        }
    }
}
