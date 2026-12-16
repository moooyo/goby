#![allow(
    non_camel_case_types,
    non_snake_case,
    non_upper_case_globals,
    dead_code,
    clippy::all
)]

pub mod yuv_blend;

mod ffi {
    include!(concat!(env!("OUT_DIR"), "/ass_bindings.rs"));
}

use std::ffi::{c_int, CString};
use std::ptr;

pub use yuv_blend::{
    blend_mono_rects, blend_rgba_rects, ChromaPlanes, RgbaBitmapRect, YuvFormat, YuvFramePlanes,
};

/// Reports whether `goby-sub-render` was built with `libass` support.
pub fn has_libass() -> bool {
    unsafe { ffi::goby_ass_has_libass() != 0 }
}

/// Borrowed rasterized ASS glyph bitmap (R8 coverage plane) valid until the
/// next call to `AssOverlayRenderer::render_glyphs` or drop.
#[derive(Debug, Clone, Copy)]
pub struct AssGlyphRect<'a> {
    pub dst_x: i32,
    pub dst_y: i32,
    pub w: i32,
    pub h: i32,
    pub stride: i32,
    pub color_rgba: u32,
    pub bitmap: &'a [u8],
}

/// Result of rasterizing ASS glyphs for a frame timestamp and target canvas.
#[derive(Debug)]
pub enum RenderedGlyphs<'a> {
    Empty,
    Unchanged,
    Updated(Vec<AssGlyphRect<'a>>),
}

/// Dedicated `libass` subtitle renderer decoupled from `goby-placebo`.
/// Go pre-converts SRT/WebVTT inputs to ASS before invoking the worker, so
/// this renderer loads `.ass`/`.ssa` scripts directly via `ass_read_file` or
/// `ass_read_memory`.
pub struct AssOverlayRenderer {
    raw: *mut ffi::goby_ass_ctx,
}

impl AssOverlayRenderer {
    /// Opens an ASS/SSA file on disk via `ass_read_file`.
    pub fn from_path(
        sub_path: &str,
        fonts_dir: &str,
        frame_w: i32,
        frame_h: i32,
    ) -> Result<Self, String> {
        if !has_libass() {
            return Err("goby-sub-render was built without libass support".to_string());
        }
        if sub_path.is_empty() {
            return Err("subtitle path is empty".to_string());
        }
        let c_sub = CString::new(sub_path).map_err(|_| "subtitle path contains NUL byte")?;
        let c_fonts = if fonts_dir.is_empty() {
            None
        } else {
            Some(CString::new(fonts_dir).map_err(|_| "fonts_dir contains NUL byte")?)
        };
        let raw = unsafe {
            ffi::goby_ass_create_from_file(
                c_sub.as_ptr(),
                c_fonts.as_ref().map_or(ptr::null(), |s| s.as_ptr()),
                frame_w as c_int,
                frame_h as c_int,
            )
        };
        if raw.is_null() {
            return Err(format!("goby_ass_create_from_file failed for '{}'", sub_path));
        }
        Ok(Self { raw })
    }

    /// Loads an ASS/SSA script directly from memory via `ass_read_memory`.
    pub fn from_memory(
        ass_bytes: &[u8],
        fonts_dir: &str,
        frame_w: i32,
        frame_h: i32,
    ) -> Result<Self, String> {
        if !has_libass() {
            return Err("goby-sub-render was built without libass support".to_string());
        }
        if ass_bytes.is_empty() {
            return Err("ASS script buffer is empty".to_string());
        }
        let c_fonts = if fonts_dir.is_empty() {
            None
        } else {
            Some(CString::new(fonts_dir).map_err(|_| "fonts_dir contains NUL byte")?)
        };
        let raw = unsafe {
            ffi::goby_ass_create_from_memory(
                ass_bytes.as_ptr(),
                ass_bytes.len(),
                c_fonts.as_ref().map_or(ptr::null(), |s| s.as_ptr()),
                frame_w as c_int,
                frame_h as c_int,
            )
        };
        if raw.is_null() {
            return Err("goby_ass_create_from_memory failed".to_string());
        }
        Ok(Self { raw })
    }

    fn collect_raw_rects(
        &self,
        raw_rects: *const ffi::goby_ass_glyph_rect,
        count: c_int,
    ) -> Vec<AssGlyphRect<'_>> {
        if raw_rects.is_null() || count <= 0 {
            return Vec::new();
        }
        let slice = unsafe { std::slice::from_raw_parts(raw_rects, count as usize) };
        let mut out = Vec::with_capacity(slice.len());
        for r in slice {
            let len = (r.h.max(0) as usize).saturating_mul(r.stride.max(0) as usize);
            if r.w <= 0 || r.h <= 0 || r.stride < r.w || r.bitmap.is_null() || len == 0 {
                continue;
            }
            let bitmap = unsafe { std::slice::from_raw_parts(r.bitmap, len) };
            out.push(AssGlyphRect {
                dst_x: r.dst_x,
                dst_y: r.dst_y,
                w: r.w,
                h: r.h,
                stride: r.stride,
                color_rgba: r.color_rgba,
                bitmap,
            });
        }
        out
    }

    /// Rasterizes active ASS glyphs at `frame_ms` for canvas `(dst_w, dst_h)`.
    /// Callers can feed `RenderedGlyphs::Updated` directly into
    /// `goby_placebo::GpuMonoOverlayCache::sync_rects`.
    pub fn render_glyphs(
        &mut self,
        frame_ms: i64,
        dst_w: i32,
        dst_h: i32,
    ) -> Result<RenderedGlyphs<'_>, String> {
        if self.raw.is_null() {
            return Err("render_glyphs called on null context".to_string());
        }
        let mut raw_rects: *const ffi::goby_ass_glyph_rect = ptr::null();
        let mut count: c_int = 0;
        let rc = unsafe {
            ffi::goby_ass_render_glyphs(
                self.raw,
                frame_ms,
                dst_w as c_int,
                dst_h as c_int,
                &mut raw_rects,
                &mut count,
            )
        };
        match rc {
            0 => Ok(RenderedGlyphs::Empty),
            1 => Ok(RenderedGlyphs::Unchanged),
            2 => {
                let out = self.collect_raw_rects(raw_rects, count);
                if out.is_empty() {
                    Ok(RenderedGlyphs::Empty)
                } else {
                    Ok(RenderedGlyphs::Updated(out))
                }
            }
            err => Err(format!("goby_ass_render_glyphs failed with status {}", err)),
        }
    }

    /// Alpha-blends active `libass` glyphs at `frame_ms` directly onto a
    /// software `YUV420P`/`NV12`/`YUV420P10LE`/`P010LE` `AVFrame` on CPU
    /// using the shared safe Rust BT.709 YUV alpha-blender.
    ///
    /// # Safety
    /// `frame` must be a valid non-null software `AVFrame` allocated with buffers.
    pub unsafe fn render_onto_cpu_frame(
        &mut self,
        frame_ms: i64,
        frame: *mut goby_libav::ffi::AVFrame,
    ) -> Result<(), String> {
        if self.raw.is_null() || frame.is_null() {
            return Err("render_onto_cpu_frame called with null context or frame".to_string());
        }
        let dst_w = (*frame).width;
        let dst_h = (*frame).height;
        if dst_w <= 0 || dst_h <= 0 {
            return Err(format!(
                "render_onto_cpu_frame called with invalid frame dimensions {}x{}",
                dst_w, dst_h
            ));
        }

        let mut raw_rects: *const ffi::goby_ass_glyph_rect = ptr::null();
        let mut count: c_int = 0;
        let rc = ffi::goby_ass_render_glyphs(
            self.raw,
            frame_ms,
            dst_w as c_int,
            dst_h as c_int,
            &mut raw_rects,
            &mut count,
        );
        match rc {
            0 => Ok(()),
            1 | 2 => {
                let rects = self.collect_raw_rects(raw_rects, count);
                if rects.is_empty() {
                    return Ok(());
                }
                let mut planes = YuvFramePlanes::from_av_frame_mut(frame)?;
                blend_mono_rects(&mut planes, &rects);
                Ok(())
            }
            err => Err(format!("goby_ass_render_glyphs failed with status {}", err)),
        }
    }
}

impl Drop for AssOverlayRenderer {
    fn drop(&mut self) {
        if !self.raw.is_null() {
            unsafe {
                ffi::goby_ass_destroy(&mut self.raw);
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const SAMPLE_ASS: &str = "\
[Script Info]
ScriptType: v4.00+
PlayResX: 320
PlayResY: 180

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Sans,28,&H00FFFFFF,&H000000FF,&H00000000,&H80000000,0,0,0,0,100,100,0,0,1,2,1,2,10,10,10,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,HELLO GOBY
";

    #[test]
    fn cpu_libass_renders_onto_yuv420p_frame_and_emits_glyphs() {
        if !has_libass() {
            return;
        }
        let mut renderer =
            AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), "", 320, 180)
                .expect("AssOverlayRenderer::from_memory");

        assert!(matches!(
            renderer.render_glyphs(100, 320, 180).unwrap(),
            RenderedGlyphs::Empty
        ));
        match renderer.render_glyphs(1500, 320, 180).unwrap() {
            RenderedGlyphs::Updated(rects) => assert!(!rects.is_empty()),
            other => panic!("expected Updated glyphs at 1500ms, got {:?}", other),
        }
        assert!(matches!(
            renderer.render_glyphs(1540, 320, 180).unwrap(),
            RenderedGlyphs::Unchanged
        ));

        unsafe {
            let mut frame = goby_libav::AvFrame::alloc().expect("alloc yuv420p");
            let fp = frame.as_mut_ptr();
            (*fp).format = goby_libav::ffi::AV_PIX_FMT_YUV420P as i32;
            (*fp).width = 320;
            (*fp).height = 180;
            assert!(goby_libav::ffi::av_frame_get_buffer(fp, 32) >= 0);

            let ls = (*fp).linesize[0] as usize;
            for r in 0..180usize {
                std::slice::from_raw_parts_mut((*fp).data[0].add(r * ls), 320).fill(16);
            }
            renderer
                .render_onto_cpu_frame(100, fp)
                .expect("render inactive timestamp");
            renderer
                .render_onto_cpu_frame(1500, fp)
                .expect("render active timestamp");

            let mut max_y = 0u8;
            for r in 0..180usize {
                for &px in std::slice::from_raw_parts((*fp).data[0].add(r * ls), 320) {
                    if px > max_y {
                        max_y = px;
                    }
                }
            }
            assert!(
                max_y > 40,
                "expected libass CPU subtitle blend to paint non-blank luma pixels, max_y={}",
                max_y
            );
        }
    }
}
