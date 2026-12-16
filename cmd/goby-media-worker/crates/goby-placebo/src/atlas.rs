//! Safe Rust GPU overlay atlas texture ownership, power-of-2 sizing, and
//! shelf-packing geometry used by `GpuBitmapOverlayCache` and
//! `GpuMonoOverlayCache`.

use std::ffi::c_int;
use std::ptr;

use crate::ffi;

/// Computes the next power-of-2 dimension `>= need`, starting from `cur`
/// (or `min_init` if `cur <= 0`), returning `None` on invalid/overflowing input.
pub(crate) fn next_pow2_at_least(cur: i32, min_init: i32, need: i32) -> Option<i32> {
    if need <= 0 || min_init <= 0 {
        return None;
    }
    let mut alloc = if cur > 0 { cur } else { min_init };
    while alloc < need {
        alloc = alloc.checked_mul(2)?;
    }
    Some(alloc)
}

/// RAII wrapper around a host-writable, sampleable `pl_tex` overlay atlas
/// (`comps = 4` for RGBA8 bitmap subtitles, `comps = 1` for R8 monochrome glyphs).
pub(crate) struct GpuAtlasTex {
    tex: ffi::pl_tex,
    gpu: ffi::pl_gpu,
    w: i32,
    h: i32,
    comps: i32,
}

impl GpuAtlasTex {
    pub(crate) fn new(comps: i32) -> Self {
        Self {
            tex: ptr::null(),
            gpu: ptr::null(),
            w: 0,
            h: 0,
            comps,
        }
    }

    #[inline]
    pub(crate) fn tex(&self) -> ffi::pl_tex {
        self.tex
    }

    /// Ensures the backing `pl_tex` is allocated and at least `need_w x need_h`,
    /// growing monotonically by powers of two to avoid churn across cues.
    pub(crate) fn ensure(
        &mut self,
        gpu: ffi::pl_gpu,
        need_w: i32,
        need_h: i32,
    ) -> Result<ffi::pl_tex, String> {
        if gpu.is_null() {
            return Err("GpuAtlasTex::ensure called with null pl_gpu".to_string());
        }
        if need_w <= 0 || need_h <= 0 {
            return Err(format!(
                "GpuAtlasTex::ensure invalid dimensions {}x{}",
                need_w, need_h
            ));
        }
        if !self.tex.is_null() && self.gpu == gpu && self.w >= need_w && self.h >= need_h {
            return Ok(self.tex);
        }

        let alloc_w = next_pow2_at_least(self.w, 256, need_w)
            .ok_or_else(|| format!("overlay atlas width overflow for {}", need_w))?;
        let alloc_h = next_pow2_at_least(self.h, 128, need_h)
            .ok_or_else(|| format!("overlay atlas height overflow for {}", need_h))?;

        self.destroy();

        let created = unsafe {
            ffi::goby_pl_overlay_tex_create(
                gpu,
                alloc_w as c_int,
                alloc_h as c_int,
                self.comps as c_int,
            )
        };
        if created.is_null() {
            return Err(format!(
                "goby_pl_overlay_tex_create failed for {}x{} comps={}",
                alloc_w, alloc_h, self.comps
            ));
        }
        self.tex = created;
        self.gpu = gpu;
        self.w = alloc_w;
        self.h = alloc_h;
        Ok(self.tex)
    }

    /// Uploads a `w x h` sub-region with `row_pitch` bytes per row into `[0..w, 0..h]`.
    pub(crate) fn upload(
        &self,
        gpu: ffi::pl_gpu,
        w: i32,
        h: i32,
        row_pitch: usize,
        data: &[u8],
    ) -> Result<(), String> {
        if self.tex.is_null() || gpu.is_null() {
            return Err("GpuAtlasTex::upload called without allocated texture".to_string());
        }
        if w <= 0 || h <= 0 || w > self.w || h > self.h {
            return Err(format!(
                "GpuAtlasTex::upload rect {}x{} out of atlas bounds {}x{}",
                w, h, self.w, self.h
            ));
        }
        let min_row = (w as usize).saturating_mul(self.comps.max(1) as usize);
        if row_pitch < min_row {
            return Err(format!(
                "GpuAtlasTex::upload row_pitch {} smaller than row bytes {}",
                row_pitch, min_row
            ));
        }
        let need_bytes = (h as usize)
            .checked_sub(1)
            .and_then(|rows| rows.checked_mul(row_pitch))
            .and_then(|n| n.checked_add(min_row))
            .ok_or_else(|| "GpuAtlasTex::upload byte size overflow".to_string())?;
        if data.len() < need_bytes {
            return Err(format!(
                "GpuAtlasTex::upload buffer too small: have {}, need {}",
                data.len(),
                need_bytes
            ));
        }
        let rc = unsafe {
            ffi::goby_pl_overlay_tex_upload(
                gpu,
                self.tex,
                w as c_int,
                h as c_int,
                row_pitch,
                data.as_ptr(),
            )
        };
        if rc != 0 {
            return Err(format!("goby_pl_overlay_tex_upload failed with status {}", rc));
        }
        Ok(())
    }

    pub(crate) fn destroy(&mut self) {
        if !self.tex.is_null() {
            unsafe {
                ffi::goby_pl_tex_destroy_one(self.gpu, &mut self.tex);
            }
        }
        self.gpu = ptr::null();
        self.w = 0;
        self.h = 0;
    }
}

impl Drop for GpuAtlasTex {
    fn drop(&mut self) {
        self.destroy();
    }
}

/// Computes the shelf-packed bounding box `(used_w, used_h)` for a sequence of
/// `(width, height)` rectangles within a maximum row width `max_row_w`.
pub(crate) fn measure_shelf_pack<I>(dims: I, max_row_w: i32) -> (i32, i32)
where
    I: IntoIterator<Item = (i32, i32)>,
{
    let mut cur_x = 0i32;
    let mut cur_y = 0i32;
    let mut row_h = 0i32;
    let mut used_w = 0i32;
    for (w, h) in dims {
        if w <= 0 || h <= 0 {
            continue;
        }
        if cur_x > 0 && cur_x.saturating_add(w) > max_row_w {
            cur_x = 0;
            cur_y = cur_y.saturating_add(row_h);
            row_h = 0;
        }
        cur_x = cur_x.saturating_add(w);
        if cur_x > used_w {
            used_w = cur_x;
        }
        if h > row_h {
            row_h = h;
        }
    }
    (used_w, cur_y.saturating_add(row_h))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pow2_growth_and_shelf_packing_bounds() {
        assert_eq!(next_pow2_at_least(0, 256, 100), Some(256));
        assert_eq!(next_pow2_at_least(0, 256, 257), Some(512));
        assert_eq!(next_pow2_at_least(512, 256, 512), Some(512));
        assert_eq!(next_pow2_at_least(512, 256, 1025), Some(2048));
        assert_eq!(next_pow2_at_least(0, 256, 0), None);
        assert_eq!(next_pow2_at_least(0, 256, -1), None);

        // Two rows inside max_row_w = 100: [60x20, 40x30] on row 0 (h=30), [50x15] on row 1 (h=15)
        let (uw, uh) = measure_shelf_pack([(60, 20), (40, 30), (50, 15)], 100);
        assert_eq!((uw, uh), (100, 45));

        // Empty / invalid dims produce (0, 0).
        assert_eq!(measure_shelf_pack([(0, 10), (10, 0)], 100), (0, 0));
    }
}
