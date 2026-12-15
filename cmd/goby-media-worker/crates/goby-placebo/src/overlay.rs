use std::ffi::{c_int, CString};
use std::path::Path;
use std::ptr;

use crate::device::PlGpuContext;
use crate::ffi;

/// Single RGBA bitmap subtitle rectangle normalized to source canvas coordinates.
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

/// Direct `libass` GPU subtitle renderer owning an `ASS_Library`, `ASS_Renderer`,
/// `ASS_Track`, and resident `R8` glyph atlas `pl_tex`.
pub struct AssOverlayRenderer {
    raw: *mut ffi::goby_pl_ass_ctx,
    gpu: ffi::pl_gpu,
}

impl AssOverlayRenderer {
    /// Opens an `.ass`, `.ssa`, `.srt`, or `.vtt` subtitle file for direct GPU
    /// `PL_OVERLAY_MONOCHROME` compositing. `.srt` and `.vtt` files are converted
    /// to an in-memory ASS script and loaded via `ass_read_memory`.
    pub fn from_path(
        ctx: &PlGpuContext,
        sub_path: &str,
        fonts_dir: &str,
        frame_w: i32,
        frame_h: i32,
    ) -> Result<Self, String> {
        Self::from_path_with_gpu(ctx.gpu(), sub_path, fonts_dir, frame_w, frame_h)
    }

    /// Opens an `.ass`, `.ssa`, `.srt`, or `.vtt` subtitle file for direct CPU
    /// `libass` YUV blending without requiring a Vulkan `pl_gpu`.
    pub fn from_path_cpu(
        sub_path: &str,
        fonts_dir: &str,
        frame_w: i32,
        frame_h: i32,
    ) -> Result<Self, String> {
        Self::from_path_with_gpu(ptr::null(), sub_path, fonts_dir, frame_w, frame_h)
    }

    fn from_path_with_gpu(
        gpu: ffi::pl_gpu,
        sub_path: &str,
        fonts_dir: &str,
        frame_w: i32,
        frame_h: i32,
    ) -> Result<Self, String> {
        if !ffi::has_libass() {
            return Err("goby-placebo was built without libass support".to_string());
        }
        if sub_path.is_empty() {
            return Err("subtitle path is empty".to_string());
        }
        let ext = Path::new(sub_path)
            .extension()
            .and_then(|e| e.to_str())
            .map(|s| s.to_ascii_lowercase())
            .unwrap_or_default();

        if ext == "srt" || ext == "vtt" {
            let content = std::fs::read_to_string(sub_path)
                .map_err(|e| format!("failed to read subtitle '{}': {}", sub_path, e))?;
            let ass_script = srt_or_vtt_to_ass(&content, frame_w.max(384), frame_h.max(288));
            return Self::from_memory_with_gpu(
                gpu,
                ass_script.as_bytes(),
                fonts_dir,
                frame_w,
                frame_h,
            );
        }

        let c_sub = CString::new(sub_path).map_err(|_| "subtitle path contains NUL byte")?;
        let c_fonts = if fonts_dir.is_empty() {
            None
        } else {
            Some(CString::new(fonts_dir).map_err(|_| "fonts_dir contains NUL byte")?)
        };
        let raw = unsafe {
            ffi::goby_pl_ass_create_from_file(
                c_sub.as_ptr(),
                c_fonts.as_ref().map_or(ptr::null(), |s| s.as_ptr()),
                frame_w as c_int,
                frame_h as c_int,
            )
        };
        if raw.is_null() {
            return Err(format!("goby_pl_ass_create_from_file failed for '{}'", sub_path));
        }
        Ok(Self { raw, gpu })
    }

    /// Loads an ASS/SSA script directly from memory via `ass_read_memory`.
    pub fn from_memory(
        ctx: &PlGpuContext,
        ass_bytes: &[u8],
        fonts_dir: &str,
        frame_w: i32,
        frame_h: i32,
    ) -> Result<Self, String> {
        Self::from_memory_with_gpu(ctx.gpu(), ass_bytes, fonts_dir, frame_w, frame_h)
    }

    /// Loads an ASS/SSA script directly from memory for CPU YUV blending.
    pub fn from_memory_cpu(
        ass_bytes: &[u8],
        fonts_dir: &str,
        frame_w: i32,
        frame_h: i32,
    ) -> Result<Self, String> {
        Self::from_memory_with_gpu(ptr::null(), ass_bytes, fonts_dir, frame_w, frame_h)
    }

    fn from_memory_with_gpu(
        gpu: ffi::pl_gpu,
        ass_bytes: &[u8],
        fonts_dir: &str,
        frame_w: i32,
        frame_h: i32,
    ) -> Result<Self, String> {
        if !ffi::has_libass() {
            return Err("goby-placebo was built without libass support".to_string());
        }
        if ass_bytes.is_empty() {
            return Err("ASS script buffer is empty".to_string());
        }
        let c_fonts = if fonts_dir.is_empty() {
            None
        } else {
            Some(CString::new(fonts_dir).map_or(Err("fonts_dir contains NUL byte"), Ok)?)
        };
        let raw = unsafe {
            ffi::goby_pl_ass_create_from_memory(
                ass_bytes.as_ptr(),
                ass_bytes.len(),
                c_fonts.as_ref().map_or(ptr::null(), |s| s.as_ptr()),
                frame_w as c_int,
                frame_h as c_int,
            )
        };
        if raw.is_null() {
            return Err("goby_pl_ass_create_from_memory failed".to_string());
        }
        Ok(Self { raw, gpu })
    }

    /// Alpha-blends active `libass` glyphs at `frame_ms` directly onto a
    /// software `YUV420P`/`NV12`/`YUV420P10LE`/`P010LE` `AVFrame` on CPU.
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
        let rc = ffi::goby_pl_ass_render_cpu_frame(
            self.raw,
            frame_ms,
            frame.cast::<ffi::AVFrame>(),
        );
        if rc != 0 {
            return Err(format!("goby_pl_ass_render_cpu_frame failed with status {}", rc));
        }
        Ok(())
    }

    pub(crate) fn as_mut_ptr(&mut self) -> *mut ffi::goby_pl_ass_ctx {
        self.raw
    }
}

impl Drop for AssOverlayRenderer {
    fn drop(&mut self) {
        if !self.raw.is_null() {
            unsafe {
                ffi::goby_pl_ass_destroy(&mut self.raw, self.gpu);
            }
        }
    }
}

fn parse_srt_vtt_timestamp_cs(raw: &str) -> Option<u64> {
    let trimmed = raw.trim().split_whitespace().next()?;
    let normalized = trimmed.replace(',', ".");
    let (hms, frac) = match normalized.split_once('.') {
        Some((l, r)) => (l, r),
        None => (normalized.as_str(), "0"),
    };
    let parts: Vec<&str> = hms.split(':').collect();
    let (h, m, s) = match parts.len() {
        3 => (
            parts[0].parse::<u64>().ok()?,
            parts[1].parse::<u64>().ok()?,
            parts[2].parse::<u64>().ok()?,
        ),
        2 => (
            0u64,
            parts[0].parse::<u64>().ok()?,
            parts[1].parse::<u64>().ok()?,
        ),
        _ => return None,
    };
    let ms = match frac.len() {
        0 => 0u64,
        1 => frac.parse::<u64>().ok()? * 100,
        2 => frac.parse::<u64>().ok()? * 10,
        _ => frac[..3].parse::<u64>().ok()?,
    };
    let total_ms = ((h * 3600) + (m * 60) + s) * 1000 + ms;
    Some(total_ms / 10)
}

fn format_ass_time(cs: u64) -> String {
    let h = cs / 360_000;
    let m = (cs / 6_000) % 60;
    let s = (cs / 100) % 60;
    let c = cs % 100;
    format!("{}:{:02}:{:02}.{:02}", h, m, s, c)
}

fn convert_cue_text_to_ass(lines: &[String]) -> String {
    let joined = lines.join("\\N");
    let mut out = String::with_capacity(joined.len() + 16);
    let bytes = joined.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'<' {
            if let Some(rel_end) = joined[i..].find('>') {
                let tag = joined[i + 1..i + rel_end].trim().to_ascii_lowercase();
                match tag.as_str() {
                    "i" => out.push_str("{\\i1}"),
                    "/i" => out.push_str("{\\i0}"),
                    "b" => out.push_str("{\\b1}"),
                    "/b" => out.push_str("{\\b0}"),
                    "u" => out.push_str("{\\u1}"),
                    "/u" => out.push_str("{\\u0}"),
                    _ => {}
                }
                i += rel_end + 1;
                continue;
            }
        }
        let ch = joined[i..].chars().next().unwrap();
        out.push(ch);
        i += ch.len_utf8();
    }
    out
}

/// Converts an SRT or WebVTT subtitle file into a valid ASS v4+ script for
/// direct `libass` rendering via `ass_read_memory`.
pub fn srt_or_vtt_to_ass(content: &str, play_res_x: i32, play_res_y: i32) -> String {
    let cleaned = content.trim_start_matches('\u{feff}').replace("\r\n", "\n").replace('\r', "\n");
    let font_size = ((play_res_y as f32) * 0.055).round().clamp(16.0, 96.0) as i32;
    let margin_v = ((play_res_y as f32) * 0.045).round().clamp(8.0, 120.0) as i32;
    let margin_h = ((play_res_x as f32) * 0.04).round().clamp(10.0, 160.0) as i32;

    let mut out = format!(
        "[Script Info]\nScriptType: v4.00+\nPlayResX: {px}\nPlayResY: {py}\nScaledBorderAndShadow: yes\n\n\
         [V4+ Styles]\n\
         Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n\
         Style: Default,Sans,{fs},&H00FFFFFF,&H000000FF,&H00000000,&H80000000,0,0,0,0,100,100,0,0,1,2,1,2,{mh},{mh},{mv},1\n\n\
         [Events]\n\
         Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n",
        px = play_res_x,
        py = play_res_y,
        fs = font_size,
        mh = margin_h,
        mv = margin_v,
    );

    for block in cleaned.split("\n\n") {
        let lines: Vec<&str> = block.lines().map(str::trim).filter(|l| !l.is_empty()).collect();
        if lines.is_empty() {
            continue;
        }
        if lines[0].starts_with("WEBVTT") || lines[0].starts_with("NOTE") || lines[0].starts_with("STYLE") {
            continue;
        }
        let Some(time_idx) = lines.iter().position(|l| l.contains("-->")) else {
            continue;
        };
        let Some((start_raw, end_raw)) = lines[time_idx].split_once("-->") else {
            continue;
        };
        let (Some(start_cs), Some(end_cs)) = (
            parse_srt_vtt_timestamp_cs(start_raw),
            parse_srt_vtt_timestamp_cs(end_raw),
        ) else {
            continue;
        };
        if end_cs <= start_cs {
            continue;
        }
        let text_lines: Vec<String> = lines[time_idx + 1..].iter().map(|s| (*s).to_string()).collect();
        if text_lines.is_empty() {
            continue;
        }
        let text = convert_cue_text_to_ass(&text_lines);
        out.push_str(&format!(
            "Dialogue: 0,{},{},Default,,0,0,0,,{}\n",
            format_ass_time(start_cs),
            format_ass_time(end_cs),
            text
        ));
    }
    out
}
