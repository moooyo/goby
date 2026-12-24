use std::ffi::c_int;

use crate::atlas::{measure_shelf_pack, GpuAtlasTex};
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
/// RGBA8 `pl_tex` atlas in safe Rust so unchanged cues reuse GPU textures
/// with zero per-frame uploads and zero C heap bookkeeping.
pub struct GpuBitmapOverlayCache {
    uploaded_cue_id: Option<u64>,
    upload_count: u64,
    canvas_w: i32,
    canvas_h: i32,
    atlas: GpuAtlasTex,
    parts: Vec<ffi::goby_pl_overlay_part_desc>,
    /// Original unscaled canvas rects `[x0, y0, x1, y1]` stored parallel to
    /// `parts` so rescaling to any `dst_w x dst_h` happens in O(num_parts)
    /// without re-uploading `atlas`.
    canvas_dsts: Vec<[f32; 4]>,
    /// Reusable CPU staging atlas for coalescing multi-rect cues into 1 upload.
    staging: Vec<u8>,
}

impl std::fmt::Debug for GpuBitmapOverlayCache {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("GpuBitmapOverlayCache")
            .field("uploaded_cue_id", &self.uploaded_cue_id)
            .field("upload_count", &self.upload_count)
            .field("num_parts", &self.parts.len())
            .field("has_tex", &(!self.atlas.tex().is_null()))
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
            canvas_w: 0,
            canvas_h: 0,
            atlas: GpuAtlasTex::new(4),
            parts: Vec::new(),
            canvas_dsts: Vec::new(),
            staging: Vec::new(),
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
        self.parts.clear();
        self.canvas_dsts.clear();
    }

    /// Clears active cue metadata and destroys the backing GPU `pl_tex` atlas.
    /// Must be invoked before `pl_vulkan_destroy` on GPU context teardown.
    pub fn destroy_gpu_resources(&mut self) {
        self.clear();
        self.atlas.destroy();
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
        if !self.needs_upload(cue_id) && !self.atlas.tex().is_null() && !self.parts.is_empty() {
            return Ok(());
        }

        let mut valid: Vec<BitmapOverlayRectRef<'_>> = Vec::with_capacity(rects.len());
        let mut atlas_w = 0i32;
        let mut atlas_h = 0i32;
        for &r in rects {
            let Some(expected) = (r.w.max(0) as usize)
                .checked_mul(r.h.max(0) as usize)
                .and_then(|n| n.checked_mul(4))
            else {
                continue;
            };
            if r.w <= 0 || r.h <= 0 || r.rgba.len() < expected {
                continue;
            }
            if r.w > atlas_w {
                atlas_w = r.w;
            }
            atlas_h = atlas_h
                .checked_add(r.h)
                .ok_or_else(|| "bitmap overlay atlas height overflow".to_string())?;
            valid.push(r);
        }
        if valid.is_empty() {
            self.clear();
            return Ok(());
        }

        let gpu = ctx.gpu();
        self.atlas.ensure(gpu, atlas_w, atlas_h)?;
        self.parts.clear();
        self.canvas_dsts.clear();

        if valid.len() == 1 {
            let r = valid[0];
            if let Err(err) = self.atlas.upload(gpu, r.w, r.h, (r.w as usize) * 4, r.rgba) {
                self.clear();
                return Err(err);
            }
            self.parts.push(ffi::goby_pl_overlay_part_desc {
                src_x0: 0.0,
                src_y0: 0.0,
                src_x1: r.w as f32,
                src_y1: r.h as f32,
                dst_x0: 0.0,
                dst_y0: 0.0,
                dst_x1: 0.0,
                dst_y1: 0.0,
                color: [0.0; 4],
            });
            self.canvas_dsts.push([
                r.x as f32,
                r.y as f32,
                (r.x + r.w) as f32,
                (r.y + r.h) as f32,
            ]);
        } else {
            let staging_pitch = (atlas_w as usize)
                .checked_mul(4)
                .ok_or_else(|| "bitmap overlay staging pitch overflow".to_string())?;
            let need_bytes = staging_pitch
                .checked_mul(atlas_h as usize)
                .ok_or_else(|| "bitmap overlay staging size overflow".to_string())?;
            if self.staging.len() < need_bytes {
                self.staging.resize(need_bytes, 0);
            }
            self.staging[..need_bytes].fill(0);

            let mut cur_y = 0i32;
            for r in &valid {
                let row_bytes = (r.w as usize) * 4;
                for row in 0..(r.h as usize) {
                    let dst_off = ((cur_y as usize) + row) * staging_pitch;
                    let src_off = row * row_bytes;
                    self.staging[dst_off..dst_off + row_bytes]
                        .copy_from_slice(&r.rgba[src_off..src_off + row_bytes]);
                }
                self.parts.push(ffi::goby_pl_overlay_part_desc {
                    src_x0: 0.0,
                    src_y0: cur_y as f32,
                    src_x1: r.w as f32,
                    src_y1: (cur_y + r.h) as f32,
                    dst_x0: 0.0,
                    dst_y0: 0.0,
                    dst_x1: 0.0,
                    dst_y1: 0.0,
                    color: [0.0; 4],
                });
                self.canvas_dsts.push([
                    r.x as f32,
                    r.y as f32,
                    (r.x + r.w) as f32,
                    (r.y + r.h) as f32,
                ]);
                cur_y += r.h;
            }
            if let Err(err) =
                self.atlas
                    .upload(gpu, atlas_w, atlas_h, staging_pitch, &self.staging[..need_bytes])
            {
                self.clear();
                return Err(err);
            }
        }

        self.canvas_w = canvas_w;
        self.canvas_h = canvas_h;
        self.mark_uploaded(cue_id);
        Ok(())
    }

    /// Rescales cached canvas destinations to `(dst_w, dst_h)` and returns a
    /// stateless overlay descriptor referencing `self.parts`.
    pub(crate) fn prepare_overlay(
        &mut self,
        dst_w: i32,
        dst_h: i32,
    ) -> Option<ffi::goby_pl_overlay_desc> {
        if self.uploaded_cue_id.is_none()
            || self.atlas.tex().is_null()
            || self.parts.is_empty()
            || dst_w <= 0
            || dst_h <= 0
        {
            return None;
        }
        let sx = if self.canvas_w > 0 {
            (dst_w as f32) / (self.canvas_w as f32)
        } else {
            1.0
        };
        let sy = if self.canvas_h > 0 {
            (dst_h as f32) / (self.canvas_h as f32)
        } else {
            1.0
        };
        for (part, dst) in self.parts.iter_mut().zip(self.canvas_dsts.iter()) {
            part.dst_x0 = dst[0] * sx;
            part.dst_y0 = dst[1] * sy;
            part.dst_x1 = dst[2] * sx;
            part.dst_y1 = dst[3] * sy;
        }
        Some(ffi::goby_pl_overlay_desc {
            tex: self.atlas.tex(),
            is_monochrome: 0,
            parts: self.parts.as_ptr(),
            num_parts: self.parts.len() as c_int,
        })
    }
}

/// Resident GPU R8 monochrome tinted glyph atlas (`PL_OVERLAY_MONOCHROME`)
/// managed entirely in safe Rust. Callers (such as `goby-sub-render`) feed
/// generic R8 coverage rectangles only when the rasterized glyph set changes.
pub struct GpuMonoOverlayCache {
    active: bool,
    atlas: GpuAtlasTex,
    parts: Vec<ffi::goby_pl_overlay_part_desc>,
    staging: Vec<u8>,
}

impl std::fmt::Debug for GpuMonoOverlayCache {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("GpuMonoOverlayCache")
            .field("active", &self.active)
            .field("num_parts", &self.parts.len())
            .field("has_tex", &(!self.atlas.tex().is_null()))
            .finish()
    }
}

impl Default for GpuMonoOverlayCache {
    fn default() -> Self {
        Self::new()
    }
}

#[inline]
fn unpack_ass_color(col: u32) -> [f32; 4] {
    [
        (((col >> 24) & 0xFF) as f32) / 255.0,
        (((col >> 16) & 0xFF) as f32) / 255.0,
        (((col >> 8) & 0xFF) as f32) / 255.0,
        ((255u32 - (col & 0xFF)) as f32) / 255.0,
    ]
}

impl GpuMonoOverlayCache {
    pub fn new() -> Self {
        Self {
            active: false,
            atlas: GpuAtlasTex::new(1),
            parts: Vec::new(),
            staging: Vec::new(),
        }
    }

    pub fn is_active(&self) -> bool {
        self.active && !self.atlas.tex().is_null() && !self.parts.is_empty()
    }

    pub fn clear(&mut self) {
        self.active = false;
        self.parts.clear();
    }

    /// Clears active glyph metadata and destroys the backing GPU `pl_tex` atlas.
    /// Must be invoked before `pl_vulkan_destroy` on GPU context teardown.
    pub fn destroy_gpu_resources(&mut self) {
        self.clear();
        self.atlas.destroy();
    }

    /// Uploads a fresh set of R8 monochrome rectangles into the GPU atlas.
    pub fn sync_rects(
        &mut self,
        ctx: &PlGpuContext,
        canvas_w: i32,
        _canvas_h: i32,
        rects: &[MonoOverlayRectRef<'_>],
    ) -> Result<(), String> {
        if rects.is_empty() {
            self.clear();
            return Ok(());
        }

        let mut valid: Vec<MonoOverlayRectRef<'_>> = Vec::with_capacity(rects.len());
        let mut max_img_w = 0i32;
        for &r in rects {
            let Some(need) = (r.h.max(0) as usize).checked_mul(r.stride.max(0) as usize) else {
                continue;
            };
            if r.w <= 0 || r.h <= 0 || r.stride < r.w || r.bitmap.len() < need {
                continue;
            }
            if r.w > max_img_w {
                max_img_w = r.w;
            }
            valid.push(r);
        }
        if valid.is_empty() {
            self.clear();
            return Ok(());
        }

        let target_atlas_w = max_img_w.max(1024).max(canvas_w);
        let (used_w, used_h) =
            measure_shelf_pack(valid.iter().map(|r| (r.w, r.h)), target_atlas_w);
        let gpu = ctx.gpu();
        self.atlas.ensure(gpu, used_w, used_h)?;
        self.parts.clear();

        if valid.len() == 1 {
            let r = valid[0];
            if let Err(err) = self.atlas.upload(gpu, r.w, r.h, r.stride as usize, r.bitmap) {
                self.clear();
                return Err(err);
            }
            self.parts.push(ffi::goby_pl_overlay_part_desc {
                src_x0: 0.0,
                src_y0: 0.0,
                src_x1: r.w as f32,
                src_y1: r.h as f32,
                dst_x0: r.dst_x as f32,
                dst_y0: r.dst_y as f32,
                dst_x1: (r.dst_x + r.w) as f32,
                dst_y1: (r.dst_y + r.h) as f32,
                color: unpack_ass_color(r.color_rgba),
            });
        } else {
            let need_bytes = (used_w as usize)
                .checked_mul(used_h as usize)
                .ok_or_else(|| "mono overlay staging size overflow".to_string())?;
            if self.staging.len() < need_bytes {
                self.staging.resize(need_bytes, 0);
            }
            self.staging[..need_bytes].fill(0);

            let mut cur_x = 0i32;
            let mut cur_y = 0i32;
            let mut row_h = 0i32;
            let uw = used_w as usize;
            for r in &valid {
                if cur_x > 0 && cur_x + r.w > target_atlas_w {
                    cur_x = 0;
                    cur_y += row_h;
                    row_h = 0;
                }
                let rw = r.w as usize;
                let stride = r.stride as usize;
                for row in 0..(r.h as usize) {
                    let dst_off = ((cur_y as usize) + row) * uw + (cur_x as usize);
                    let src_off = row * stride;
                    self.staging[dst_off..dst_off + rw]
                        .copy_from_slice(&r.bitmap[src_off..src_off + rw]);
                }
                self.parts.push(ffi::goby_pl_overlay_part_desc {
                    src_x0: cur_x as f32,
                    src_y0: cur_y as f32,
                    src_x1: (cur_x + r.w) as f32,
                    src_y1: (cur_y + r.h) as f32,
                    dst_x0: r.dst_x as f32,
                    dst_y0: r.dst_y as f32,
                    dst_x1: (r.dst_x + r.w) as f32,
                    dst_y1: (r.dst_y + r.h) as f32,
                    color: unpack_ass_color(r.color_rgba),
                });
                cur_x += r.w;
                if r.h > row_h {
                    row_h = r.h;
                }
            }

            if let Err(err) =
                self.atlas
                    .upload(gpu, used_w, used_h, uw, &self.staging[..need_bytes])
            {
                self.clear();
                return Err(err);
            }
        }

        self.active = !self.parts.is_empty();
        Ok(())
    }

    pub(crate) fn prepare_overlay(&self) -> Option<ffi::goby_pl_overlay_desc> {
        if !self.is_active() {
            return None;
        }
        Some(ffi::goby_pl_overlay_desc {
            tex: self.atlas.tex(),
            is_monochrome: 1,
            parts: self.parts.as_ptr(),
            num_parts: self.parts.len() as c_int,
        })
    }
}
