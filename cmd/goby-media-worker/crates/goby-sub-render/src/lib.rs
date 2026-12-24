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
    blend_mono_rects, blend_rgba_rects, rgb_to_yuv10_hdr, ChromaPlanes, RgbaBitmapRect,
    TargetColorSpace, YuvFormat, YuvFramePlanes,
};

/// Reports whether `goby-sub-render` was built with `libass` support.
pub fn has_libass() -> bool {
    unsafe { ffi::goby_ass_has_libass() != 0 }
}

/// Returns the cumulative number of process-wide warm `(ASS_Library, ASS_Renderer)`
/// cache hits that bypassed Fontconfig re-scanning.
pub fn warm_cache_hits() -> u64 {
    unsafe { ffi::goby_ass_warm_cache_hits() }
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
    use std::path::{Path, PathBuf};
    use std::sync::Mutex;

    // Serialize libass warm-pool tests so process-wide warm_cache_hits()
    // assertions are deterministic under parallel `cargo test` execution.
    static LIBASS_TEST_MU: Mutex<()> = Mutex::new(());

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
        let _lock = LIBASS_TEST_MU.lock().unwrap_or_else(|e| e.into_inner());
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

    const SAMPLE_ASS_ALT: &str = "\
[Script Info]
ScriptType: v4.00+
PlayResX: 640
PlayResY: 360

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Alt,Sans,42,&H0000FFFF,&H000000FF,&H00000000,&H80000000,1,0,0,0,100,100,0,0,1,2,1,2,16,16,16,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.20,0:00:02.50,Alt,,0,0,0,,WARM CACHE TEST
";

    fn assert_crisp_glyphs(glyphs: RenderedGlyphs<'_>, label: &str) {
        match glyphs {
            RenderedGlyphs::Updated(rects) => {
                assert!(!rects.is_empty(), "{}: expected non-empty glyph rects", label);
                let mut max_alpha = 0u8;
                let mut lit_pixels = 0usize;
                for r in &rects {
                    assert!(r.w > 0 && r.h > 0 && r.stride >= r.w);
                    for row in 0..(r.h as usize) {
                        let start = row * (r.stride as usize);
                        let end = start + (r.w as usize);
                        for &px in &r.bitmap[start..end] {
                            if px > max_alpha {
                                max_alpha = px;
                            }
                            if px > 128 {
                                lit_pixels += 1;
                            }
                        }
                    }
                }
                assert!(
                    max_alpha >= 200 && lit_pixels >= 16,
                    "{}: expected crisp glyph bitmaps (max_alpha={}, lit_pixels={})",
                    label,
                    max_alpha,
                    lit_pixels
                );
            }
            other => panic!("{}: expected Updated glyphs, got {:?}", label, other),
        }
    }

    fn ass_uuencode(data: &[u8]) -> String {
        let mut out = String::with_capacity((data.len() * 4) / 3 + data.len() / 50 + 16);
        let mut col = 0usize;
        let push_ch = |ch: u8, out: &mut String, col: &mut usize| {
            out.push(ch as char);
            *col += 1;
            if *col == 80 {
                out.push('\n');
                *col = 0;
            }
        };
        let mut chunks = data.chunks_exact(3);
        for chunk in &mut chunks {
            let b0 = chunk[0];
            let b1 = chunk[1];
            let b2 = chunk[2];
            push_ch(((b0 >> 2) & 0x3F) + 33, &mut out, &mut col);
            push_ch(
                (((b0 & 0x03) << 4) | ((b1 >> 4) & 0x0F)) + 33,
                &mut out,
                &mut col,
            );
            push_ch(
                (((b1 & 0x0F) << 2) | ((b2 >> 6) & 0x03)) + 33,
                &mut out,
                &mut col,
            );
            push_ch((b2 & 0x3F) + 33, &mut out, &mut col);
        }
        match chunks.remainder() {
            [b0] => {
                push_ch(((b0 >> 2) & 0x3F) + 33, &mut out, &mut col);
                push_ch(((b0 & 0x03) << 4) + 33, &mut out, &mut col);
            }
            [b0, b1] => {
                push_ch(((b0 >> 2) & 0x3F) + 33, &mut out, &mut col);
                push_ch(
                    (((b0 & 0x03) << 4) | ((b1 >> 4) & 0x0F)) + 33,
                    &mut out,
                    &mut col,
                );
                push_ch(((b1 & 0x0F) << 2) + 33, &mut out, &mut col);
            }
            _ => {}
        }
        if col != 0 {
            out.push('\n');
        }
        out
    }

    fn find_system_font_bytes() -> Option<Vec<u8>> {
        fn walk(dir: &Path, depth: usize, visited: &mut usize, best: &mut Option<(u64, PathBuf)>) {
            if depth == 0 || *visited >= 256 {
                return;
            }
            let Ok(entries) = std::fs::read_dir(dir) else {
                return;
            };
            for entry in entries.flatten() {
                if *visited >= 256 {
                    break;
                }
                *visited += 1;
                let path = entry.path();
                if path.is_dir() {
                    walk(&path, depth - 1, visited, best);
                    continue;
                }
                let ext = path
                    .extension()
                    .and_then(|e| e.to_str())
                    .map(|e| e.to_ascii_lowercase());
                if !matches!(ext.as_deref(), Some("ttf") | Some("otf")) {
                    continue;
                }
                let Ok(meta) = entry.metadata() else {
                    continue;
                };
                let size = meta.len();
                if size == 0 || size > 2 * 1024 * 1024 {
                    continue;
                }
                let replace = match best {
                    None => true,
                    Some((best_size, _)) => size < *best_size,
                };
                if replace {
                    *best = Some((size, path));
                }
            }
        }

        let mut best: Option<(u64, PathBuf)> = None;
        let mut visited = 0usize;
        for root in [
            "/usr/share/fonts",
            "/usr/local/share/fonts",
            "/System/Library/Fonts",
        ] {
            walk(Path::new(root), 4, &mut visited, &mut best);
        }
        best.and_then(|(_, path)| std::fs::read(path).ok())
    }

    fn build_ass_with_embedded_fonts(bom: bool, header_line: &str, font_bytes: &[u8]) -> Vec<u8> {
        let encoded = ass_uuencode(font_bytes);
        let mut out = Vec::with_capacity(encoded.len() + 1024);
        if bom {
            out.extend_from_slice(&[0xEF, 0xBB, 0xBF]);
        }
        let script = format!(
            "[Script Info]\r\n\
             ScriptType: v4.00+\r\n\
             PlayResX: 320\r\n\
             PlayResY: 180\r\n\
             \r\n\
             [V4+ Styles]\r\n\
             Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\r\n\
             Style: Default,Sans,28,&H00FFFFFF,&H000000FF,&H00000000,&H80000000,0,0,0,0,100,100,0,0,1,2,1,2,10,10,10,1\r\n\
             \r\n\
             {header_line}\
             fontname: GobyTestEmbedded_0.ttf\r\n\
             {encoded}\r\n\
             [Events]\r\n\
             Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\r\n\
             Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,EMBEDDED FONT TEST\r\n"
        );
        out.extend_from_slice(script.as_bytes());
        out
    }

    #[test]
    fn buf_and_file_embedded_fonts_scanner_handles_edge_cases() {
        let scan_buf = |bytes: &[u8]| unsafe {
            ffi::goby_ass_buf_has_embedded_fonts(
                bytes.as_ptr() as *const std::ffi::c_char,
                bytes.len(),
            ) != 0
        };

        assert!(!scan_buf(b""));
        assert!(!scan_buf(SAMPLE_ASS.as_bytes()));
        assert!(!scan_buf(
            b"[Events]\nDialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,[Fonts]\n"
        ));
        assert!(!scan_buf(b"[Fonts]extra\n"));
        assert!(!scan_buf(b"[Fonts2]\n"));

        assert!(scan_buf(b"[Fonts]\nfontname: test.ttf\n"));
        assert!(scan_buf(b"\xEF\xBB\xBF   \t[fOnTs]  \r\n"));
        assert!(scan_buf(b"[Script Info]\r[FONTS]\rfontname: a.ttf\r"));
        assert!(scan_buf(b"[Script Info]\n[Fonts]"));
        assert!(scan_buf(b"[Script Info]\n  [fonts]  \t"));
        assert!(scan_buf(b"\xFF\xFE[\x00F\x00o\x00n\x00t\x00s\x00]\x00"));
        assert!(scan_buf(b"\xFE\xFF\x00[\x00F\x00o\x00n\x00t\x00s\x00]"));

        // Nonexistent file must conservatively report embedded fonts.
        let missing = CString::new("/nonexistent/goby_ass_scanner_missing.ass").unwrap();
        assert_ne!(
            unsafe { ffi::goby_ass_file_has_embedded_fonts(missing.as_ptr()) },
            0
        );

        // File spanning the 8192-byte chunk boundary right inside `[fOnTs]`.
        let base_dir = std::env::temp_dir();
        let pid = std::process::id();
        let clean_path = base_dir.join(format!("goby_ass_scan_clean_{}.ass", pid));
        let split_path = base_dir.join(format!("goby_ass_scan_split_{}.ass", pid));

        std::fs::write(&clean_path, SAMPLE_ASS.as_bytes()).expect("write clean ass");
        let c_clean = CString::new(clean_path.to_str().unwrap()).unwrap();
        assert_eq!(
            unsafe { ffi::goby_ass_file_has_embedded_fonts(c_clean.as_ptr()) },
            0
        );

        let mut split_bytes = Vec::with_capacity(9000);
        split_bytes.extend_from_slice(b"\xEF\xBB\xBF[Script Info]\n;");
        while split_bytes.len() < 8189 {
            split_bytes.push(b'x');
        }
        split_bytes.extend_from_slice(b"\n[fOnTs]\r\nfontname: split.ttf\r\n");
        std::fs::write(&split_path, &split_bytes).expect("write split ass");
        let c_split = CString::new(split_path.to_str().unwrap()).unwrap();
        assert_ne!(
            unsafe { ffi::goby_ass_file_has_embedded_fonts(c_split.as_ptr()) },
            0
        );

        let _ = std::fs::remove_file(&clean_path);
        let _ = std::fs::remove_file(&split_path);
    }

    #[test]
    fn warm_ass_library_reuses_renderer_across_tracks_resolutions_and_concurrency() {
        let _lock = LIBASS_TEST_MU.lock().unwrap_or_else(|e| e.into_inner());
        if !has_libass() {
            return;
        }

        // First open populates the warm cache slot upon drop.
        {
            let mut r1 = AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), "", 320, 180)
                .expect("open track 1");
            assert_crisp_glyphs(r1.render_glyphs(1500, 320, 180).unwrap(), "track1 320x180");
        }

        let hits_before = warm_cache_hits();

        // Second open with a different script and higher resolution must reuse the warm
        // (ASS_Library, ASS_Renderer) without re-running Fontconfig discovery.
        {
            let mut r2 = AssOverlayRenderer::from_memory(SAMPLE_ASS_ALT.as_bytes(), "", 640, 360)
                .expect("open track 2");
            assert!(
                warm_cache_hits() > hits_before,
                "expected warm ASS_Library cache hit on sequential open (before={}, after={})",
                hits_before,
                warm_cache_hits()
            );
            assert!(matches!(
                r2.render_glyphs(50, 640, 360).unwrap(),
                RenderedGlyphs::Empty
            ));
            assert_crisp_glyphs(r2.render_glyphs(1000, 640, 360).unwrap(), "track2 640x360");
            assert!(matches!(
                r2.render_glyphs(1040, 640, 360).unwrap(),
                RenderedGlyphs::Unchanged
            ));
        }

        // Concurrent renderers must never alias the same ASS_Renderer*.
        let mut r3 = AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), "", 320, 180)
            .expect("open concurrent track 3");
        let mut r4 = AssOverlayRenderer::from_memory(SAMPLE_ASS_ALT.as_bytes(), "", 640, 360)
            .expect("open concurrent track 4");
        assert_crisp_glyphs(r3.render_glyphs(1500, 320, 180).unwrap(), "concurrent r3");
        assert_crisp_glyphs(r4.render_glyphs(1000, 640, 360).unwrap(), "concurrent r4");
        // Resize r3 mid-flight while r4 is still alive to ensure complete isolation.
        assert_crisp_glyphs(r3.render_glyphs(1500, 480, 270).unwrap(), "concurrent r3 resized");
        drop(r3);
        drop(r4);
    }

    #[test]
    fn embedded_fonts_ass_bypasses_warm_pool_without_uaf_or_cross_session_leak() {
        let _lock = LIBASS_TEST_MU.lock().unwrap_or_else(|e| e.into_inner());
        if !has_libass() {
            return;
        }

        // Hold two live poolable renderers to drain any pre-existing warm slots
        // for fonts_dir = "" so the warm pool is deterministically empty.
        let _guard1 = AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), "", 320, 180)
            .expect("drain warm slot 1");
        let _guard2 = AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), "", 320, 180)
            .expect("drain warm slot 2");

        let font_bytes =
            find_system_font_bytes().unwrap_or_else(|| b"GOBY_SYNTHETIC_FONT".to_vec());
        let embedded_mem_ass = build_ass_with_embedded_fonts(false, "[Fonts]\r\n", &font_bytes);
        let embedded_file_ass =
            build_ass_with_embedded_fonts(true, "  \t[fOnTs]  \r\n", &font_bytes);

        let hits_start = warm_cache_hits();

        // Track 1 (with [Fonts]) must allocate a dedicated non-pooled context,
        // render cleanly, and tear down track -> renderer -> library without
        // returning anything to the warm pool.
        {
            let mut t1 = AssOverlayRenderer::from_memory(&embedded_mem_ass, "", 320, 180)
                .expect("open track 1 with embedded [Fonts]");
            assert_eq!(
                warm_cache_hits(),
                hits_start,
                "track with [Fonts] must not check out from warm pool"
            );
            assert_crisp_glyphs(
                t1.render_glyphs(1500, 320, 180).unwrap(),
                "track1 embedded [Fonts]",
            );
        }

        // Track 2 (without [Fonts], same fonts_dir) must miss because Track 1
        // did not contaminate or populate any warm slot; dropping Track 2
        // populates a clean extract_fonts=0 warm slot.
        {
            let mut t2 = AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), "", 320, 180)
                .expect("open track 2 without [Fonts]");
            assert_eq!(
                warm_cache_hits(),
                hits_start,
                "track 1 with [Fonts] must not have populated the warm pool"
            );
            assert_crisp_glyphs(
                t2.render_glyphs(1500, 320, 180).unwrap(),
                "track2 clean cold",
            );
        }

        // Track 3 (without [Fonts], same fonts_dir) must hit the clean warm slot
        // populated by Track 2 and render without UAF.
        {
            let mut t3 = AssOverlayRenderer::from_memory(SAMPLE_ASS_ALT.as_bytes(), "", 640, 360)
                .expect("open track 3 without [Fonts]");
            assert_eq!(
                warm_cache_hits(),
                hits_start + 1,
                "track 3 without [Fonts] must reuse clean warm slot"
            );
            assert_crisp_glyphs(
                t3.render_glyphs(1000, 640, 360).unwrap(),
                "track3 clean warm hit",
            );
        }

        // Track 4 via from_path (temp file with UTF-8 BOM + mixed-case [fOnTs])
        // must bypass the now-populated warm slot and not contaminate it.
        let tmp_path = std::env::temp_dir().join(format!(
            "goby_ass_embedded_fonts_{}.ass",
            std::process::id()
        ));
        std::fs::write(&tmp_path, &embedded_file_ass).expect("write temp embedded [fOnTs] ass");

        let hits_before_file = warm_cache_hits();
        {
            let mut t4 = AssOverlayRenderer::from_path(tmp_path.to_str().unwrap(), "", 320, 180)
                .expect("open temp .ass file with BOM and [fOnTs]");
            assert_eq!(
                warm_cache_hits(),
                hits_before_file,
                "file track with BOM + [fOnTs] must bypass populated warm pool"
            );
            assert_crisp_glyphs(
                t4.render_glyphs(1500, 320, 180).unwrap(),
                "track4 file BOM + [fOnTs]",
            );
        }
        let _ = std::fs::remove_file(&tmp_path);

        // Track 5 (without [Fonts]) must still cleanly hit the warm slot left
        // untouched by Track 4.
        {
            let mut t5 = AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), "", 320, 180)
                .expect("open track 5 without [Fonts]");
            assert_eq!(
                warm_cache_hits(),
                hits_before_file + 1,
                "warm slot must remain reusable after [fOnTs] file track teardown"
            );
            assert_crisp_glyphs(
                t5.render_glyphs(1500, 320, 180).unwrap(),
                "track5 clean warm hit after file track",
            );
        }
    }

    #[test]
    fn warm_ass_library_lru_evicts_least_recently_used_fonts_dir() {
        let _lock = LIBASS_TEST_MU.lock().unwrap_or_else(|e| e.into_inner());
        if !has_libass() {
            return;
        }

        let base = std::env::temp_dir().join(format!(
            "goby_ass_lru_test_{}",
            std::process::id()
        ));
        let dir_a = base.join("a");
        let dir_b = base.join("b");
        let dir_c = base.join("c");
        std::fs::create_dir_all(&dir_a).expect("create dir_a");
        std::fs::create_dir_all(&dir_b).expect("create dir_b");
        std::fs::create_dir_all(&dir_c).expect("create dir_c");
        let sa = dir_a.to_str().unwrap();
        let sb = dir_b.to_str().unwrap();
        let sc = dir_c.to_str().unwrap();

        // Populate both warm slots: [A (older), B (newer)].
        drop(AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), sa, 320, 180).expect("A1"));
        drop(AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), sb, 320, 180).expect("B1"));

        // Touch A so B becomes the least-recently-used slot: [B (older), A (newer)].
        let h0 = warm_cache_hits();
        drop(AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), sa, 320, 180).expect("A2"));
        assert_eq!(warm_cache_hits(), h0 + 1, "A should hit warm cache");

        // Introduce 3rd fonts_dir C -> misses, then evicts LRU (B), leaving [A, C].
        let h1 = warm_cache_hits();
        drop(AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), sc, 320, 180).expect("C1"));
        assert_eq!(warm_cache_hits(), h1, "first C open must miss");

        // C and A must both hit; B must have been evicted.
        let h2 = warm_cache_hits();
        drop(AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), sc, 320, 180).expect("C2"));
        assert_eq!(warm_cache_hits(), h2 + 1, "C must be cached after evicting LRU");

        let h3 = warm_cache_hits();
        drop(AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), sa, 320, 180).expect("A3"));
        assert_eq!(warm_cache_hits(), h3 + 1, "MRU slot A must remain cached");

        let h4 = warm_cache_hits();
        drop(AssOverlayRenderer::from_memory(SAMPLE_ASS.as_bytes(), sb, 320, 180).expect("B2"));
        assert_eq!(warm_cache_hits(), h4, "evicted LRU slot B must miss");

        let _ = std::fs::remove_dir_all(&base);
    }
}
