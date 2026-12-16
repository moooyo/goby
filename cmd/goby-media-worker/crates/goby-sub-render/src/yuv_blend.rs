//! Shared CPU BT.709 limited-range YUV alpha-blending for 8-bit (`YUV420P`,
//! `NV12`) and 10-bit (`YUV420P10LE`, `P010LE`) video frames.
//!
//! Serves both `libass` R8 monochrome glyph overlays (`blend_mono_rects`) and
//! PGS / VobSub / DVB RGBA bitmap subtitle cues (`blend_rgba_rects`).

use std::ffi::c_int;

use goby_libav::ffi as av_ffi;

use crate::AssGlyphRect;

/// Supported 4:2:0 CPU YUV pixel layouts for subtitle alpha-blending.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum YuvFormat {
    Yuv420p,
    Nv12,
    Yuv420p10Le,
    P010Le,
}

impl YuvFormat {
    pub fn from_av_pix_fmt(fmt: av_ffi::AVPixelFormat) -> Option<Self> {
        match fmt {
            av_ffi::AV_PIX_FMT_YUV420P => Some(Self::Yuv420p),
            av_ffi::AV_PIX_FMT_NV12 => Some(Self::Nv12),
            av_ffi::AV_PIX_FMT_YUV420P10LE => Some(Self::Yuv420p10Le),
            av_ffi::AV_PIX_FMT_P010LE => Some(Self::P010Le),
            _ => None,
        }
    }

    #[inline]
    pub fn is_semi_planar(self) -> bool {
        matches!(self, Self::Nv12 | Self::P010Le)
    }

    #[inline]
    pub fn bytes_per_sample(self) -> usize {
        match self {
            Self::Yuv420p | Self::Nv12 => 1,
            Self::Yuv420p10Le | Self::P010Le => 2,
        }
    }
}

/// Borrowed mutable chroma plane(s) for a 4:2:0 YUV frame.
pub enum ChromaPlanes<'a> {
    Planar {
        u: &'a mut [u8],
        u_ls: usize,
        v: &'a mut [u8],
        v_ls: usize,
    },
    SemiPlanar {
        uv: &'a mut [u8],
        uv_ls: usize,
    },
}

/// Safe mutable view over a writable 4:2:0 YUV frame's luma and chroma planes.
pub struct YuvFramePlanes<'a> {
    pub width: i32,
    pub height: i32,
    pub format: YuvFormat,
    pub y: &'a mut [u8],
    pub y_ls: usize,
    pub chroma: ChromaPlanes<'a>,
}

impl<'a> YuvFramePlanes<'a> {
    /// Ensures `frame` is writable and wraps its luma and chroma buffers in
    /// bounds-checked Rust slices.
    ///
    /// # Safety
    /// `frame` must be a valid non-null software `AVFrame` allocated with buffers
    /// that outlives `'a` without aliasing.
    pub unsafe fn from_av_frame_mut(frame: *mut av_ffi::AVFrame) -> Result<Self, String> {
        if frame.is_null() {
            return Err("null AVFrame pointer".to_string());
        }
        let pix_fmt = (*frame).format as av_ffi::AVPixelFormat;
        let format = YuvFormat::from_av_pix_fmt(pix_fmt)
            .ok_or_else(|| format!("unsupported CPU YUV subtitle pixel format {}", pix_fmt as i32))?;
        let mk_rc = av_ffi::av_frame_make_writable(frame);
        if mk_rc < 0 {
            return Err(format!("av_frame_make_writable failed with status {}", mk_rc));
        }

        let width = (*frame).width;
        let height = (*frame).height;
        if width <= 0 || height <= 0 {
            return Err(format!("invalid AVFrame dimensions {}x{}", width, height));
        }
        let fw = width as usize;
        let fh = height as usize;
        let cw = fw.div_ceil(2);
        let ch = fh.div_ceil(2);
        let bpc = format.bytes_per_sample();

        let f = &mut *frame;
        let (p0, ls0) = (f.data[0], f.linesize[0]);
        if p0.is_null() || ls0 < (fw * bpc) as c_int {
            return Err("invalid AVFrame luma plane or linesize".to_string());
        }
        let y = std::slice::from_raw_parts_mut(p0, fh * (ls0 as usize));

        let chroma = if format.is_semi_planar() {
            let (p1, ls1) = (f.data[1], f.linesize[1]);
            if p1.is_null() || ls1 < (cw * 2 * bpc) as c_int {
                return Err("invalid AVFrame semi-planar chroma plane or linesize".to_string());
            }
            ChromaPlanes::SemiPlanar {
                uv: std::slice::from_raw_parts_mut(p1, ch * (ls1 as usize)),
                uv_ls: ls1 as usize,
            }
        } else {
            let (p1, p2) = (f.data[1], f.data[2]);
            let (ls1, ls2) = (f.linesize[1], f.linesize[2]);
            if p1.is_null()
                || p2.is_null()
                || ls1 < (cw * bpc) as c_int
                || ls2 < (cw * bpc) as c_int
            {
                return Err("invalid AVFrame planar chroma planes or linesizes".to_string());
            }
            ChromaPlanes::Planar {
                u: std::slice::from_raw_parts_mut(p1, ch * (ls1 as usize)),
                u_ls: ls1 as usize,
                v: std::slice::from_raw_parts_mut(p2, ch * (ls2 as usize)),
                v_ls: ls2 as usize,
            }
        };

        Ok(Self {
            width,
            height,
            format,
            y,
            y_ls: ls0 as usize,
            chroma,
        })
    }
}

/// Borrowed RGBA bitmap rectangle in subtitle canvas coordinates.
#[derive(Debug, Clone, Copy)]
pub struct RgbaBitmapRect<'a> {
    pub x: i32,
    pub y: i32,
    pub w: i32,
    pub h: i32,
    pub rgba: &'a [u8],
}

/// Converts 8-bit full-range RGB to BT.709 limited-range 8-bit YUV
/// (`Y` in `[16, 235]`, `U`/`V` in `[16, 240]`).
#[inline]
pub fn rgb_to_yuv_bt709(r: i32, g: i32, b: i32) -> (u8, u8, u8) {
    let y = (16 + ((47 * r + 157 * g + 16 * b + 128) >> 8)).clamp(16, 235) as u8;
    let u = (128 + ((-26 * r - 86 * g + 112 * b + 128) >> 8)).clamp(16, 240) as u8;
    let v = (128 + ((112 * r - 102 * g - 10 * b + 128) >> 8)).clamp(16, 240) as u8;
    (y, u, v)
}

/// Exact division by 255 for `v <= 65534` (covers all 8-bit alpha products and
/// 8-bit rounded blends) using shift-add math with zero integer division.
#[inline]
fn div255_u16_range(v: u32) -> u32 {
    (v + 1 + (v >> 8)) >> 8
}

/// Exact division by 255 for `v <= 16_711_679` (covers both 8-bit and 10-bit
/// rounded blends where `v <= 1023 * 255 + 127 = 260_992`) with zero division.
#[inline]
fn div255_exact(v: u32) -> u32 {
    let t = v + 1;
    (t + ((t + (t >> 8)) >> 8)) >> 8
}

/// Straight-alpha blends `src` over `dst` with 8-bit opacity `a` (`0..=255`).
#[inline]
pub fn blend_sample(dst: u32, src: u32, a: u8) -> u32 {
    if a == 255 {
        src
    } else {
        let a32 = a as u32;
        div255_exact(src * a32 + dst * (255 - a32) + 127)
    }
}

/// Blends an 8-bit BT.709 Y/U/V sample into `buf[off..]` formatted as `format`.
#[inline]
pub fn blend_plane_sample(buf: &mut [u8], off: usize, src8: u8, a: u8, format: YuvFormat) {
    match format {
        YuvFormat::Yuv420p | YuvFormat::Nv12 => {
            buf[off] = blend_sample(buf[off] as u32, src8 as u32, a) as u8;
        }
        YuvFormat::Yuv420p10Le => {
            let cur = u16::from_le_bytes([buf[off], buf[off + 1]]) as u32;
            let blended = blend_sample(cur, (src8 as u32) << 2, a) as u16;
            let le = blended.to_le_bytes();
            buf[off] = le[0];
            buf[off + 1] = le[1];
        }
        YuvFormat::P010Le => {
            let cur10 = (u16::from_le_bytes([buf[off], buf[off + 1]]) as u32) >> 6;
            let blended10 = blend_sample(cur10, (src8 as u32) << 2, a) as u16;
            let le = (blended10 << 6).to_le_bytes();
            buf[off] = le[0];
            buf[off + 1] = le[1];
        }
    }
}

#[inline]
fn blend_chroma_cell(
    chroma: &mut ChromaPlanes<'_>,
    cx: usize,
    cy: usize,
    u8_val: u8,
    v8_val: u8,
    a: u8,
    format: YuvFormat,
) {
    let bpc = format.bytes_per_sample();
    match chroma {
        ChromaPlanes::Planar { u, u_ls, v, v_ls } => {
            blend_plane_sample(u, cy * *u_ls + cx * bpc, u8_val, a, format);
            blend_plane_sample(v, cy * *v_ls + cx * bpc, v8_val, a, format);
        }
        ChromaPlanes::SemiPlanar { uv, uv_ls } => {
            let off = cy * *uv_ls + cx * 2 * bpc;
            blend_plane_sample(uv, off, u8_val, a, format);
            blend_plane_sample(uv, off + bpc, v8_val, a, format);
        }
    }
}

/// Alpha-blends `libass` R8 monochrome tinted glyph rectangles onto `planes`.
pub fn blend_mono_rects(planes: &mut YuvFramePlanes<'_>, rects: &[AssGlyphRect<'_>]) {
    let dst_w = planes.width;
    let dst_h = planes.height;
    if dst_w <= 0 || dst_h <= 0 {
        return;
    }
    let format = planes.format;
    let bpc = format.bytes_per_sample();

    for img in rects {
        if img.w <= 0 || img.h <= 0 || img.stride < img.w {
            continue;
        }
        let inv_a = 255u32 - (img.color_rgba & 0xFF);
        if inv_a == 0 {
            continue;
        }
        let r = ((img.color_rgba >> 24) & 0xFF) as i32;
        let g = ((img.color_rgba >> 16) & 0xFF) as i32;
        let b = ((img.color_rgba >> 8) & 0xFF) as i32;
        let (y8, u8_val, v8_val) = rgb_to_yuv_bt709(r, g, b);

        let x0 = img.dst_x.max(0);
        let y0 = img.dst_y.max(0);
        let x1 = (img.dst_x.saturating_add(img.w)).min(dst_w);
        let y1 = (img.dst_y.saturating_add(img.h)).min(dst_h);
        if x0 >= x1 || y0 >= y1 {
            continue;
        }

        let src_x0 = (x0 - img.dst_x) as usize;
        let src_y0 = (y0 - img.dst_y) as usize;
        let stride = img.stride as usize;
        let need_len = (src_y0 + (y1 - y0) as usize) * stride;
        if img.bitmap.len() < need_len {
            continue;
        }

        for dy in (y0 as usize)..(y1 as usize) {
            let srow = &img.bitmap[(src_y0 + (dy - y0 as usize)) * stride..];
            let yrow_off = dy * planes.y_ls;
            for dx in (x0 as usize)..(x1 as usize) {
                let cov = srow[src_x0 + (dx - x0 as usize)] as u32;
                if cov == 0 {
                    continue;
                }
                let a = div255_u16_range(cov * inv_a + 127) as u8;
                if a == 0 {
                    continue;
                }
                blend_plane_sample(planes.y, yrow_off + dx * bpc, y8, a, format);
                if (dx & 1) == 0 && (dy & 1) == 0 {
                    blend_chroma_cell(&mut planes.chroma, dx >> 1, dy >> 1, u8_val, v8_val, a, format);
                }
            }
        }
    }
}

struct ScaledRect {
    dst_x0_raw: i64,
    dst_y0_raw: i64,
    dst_w: i64,
    dst_h: i64,
    x0: usize,
    y0: usize,
    x1: usize,
    y1: usize,
}

fn compute_scaled_rect(
    rect: &RgbaBitmapRect<'_>,
    canvas_w: i32,
    canvas_h: i32,
    frame_w: i32,
    frame_h: i32,
) -> Option<ScaledRect> {
    if rect.w <= 0 || rect.h <= 0 || frame_w <= 0 || frame_h <= 0 {
        return None;
    }
    let expected = (rect.w as usize)
        .checked_mul(rect.h as usize)
        .and_then(|n| n.checked_mul(4))?;
    if rect.rgba.len() < expected {
        return None;
    }

    let cw = if canvas_w > 0 {
        canvas_w as i64
    } else {
        frame_w as i64
    };
    let ch = if canvas_h > 0 {
        canvas_h as i64
    } else {
        frame_h as i64
    };
    let fw = frame_w as i64;
    let fh = frame_h as i64;

    let dst_x0_raw = (rect.x as i64 * fw) / cw;
    let dst_y0_raw = (rect.y as i64 * fh) / ch;
    let dst_x1_raw = ((rect.x as i64 + rect.w as i64) * fw + cw / 2) / cw;
    let dst_y1_raw = ((rect.y as i64 + rect.h as i64) * fh + ch / 2) / ch;

    let dst_w = dst_x1_raw - dst_x0_raw;
    let dst_h = dst_y1_raw - dst_y0_raw;
    if dst_w <= 0 || dst_h <= 0 {
        return None;
    }

    let x0 = dst_x0_raw.clamp(0, fw) as usize;
    let y0 = dst_y0_raw.clamp(0, fh) as usize;
    let x1 = dst_x1_raw.clamp(0, fw) as usize;
    let y1 = dst_y1_raw.clamp(0, fh) as usize;
    if x0 >= x1 || y0 >= y1 {
        return None;
    }

    Some(ScaledRect {
        dst_x0_raw,
        dst_y0_raw,
        dst_w,
        dst_h,
        x0,
        y0,
        x1,
        y1,
    })
}

#[inline]
fn sample_rect_rgba(rect: &RgbaBitmapRect<'_>, sr: &ScaledRect, dx: usize, dy: usize) -> [u8; 4] {
    let sx = (((dx as i64 - sr.dst_x0_raw) * rect.w as i64) / sr.dst_w)
        .clamp(0, rect.w as i64 - 1) as usize;
    let sy = (((dy as i64 - sr.dst_y0_raw) * rect.h as i64) / sr.dst_h)
        .clamp(0, rect.h as i64 - 1) as usize;
    let off = (sy * rect.w as usize + sx) * 4;
    [
        rect.rgba[off],
        rect.rgba[off + 1],
        rect.rgba[off + 2],
        rect.rgba[off + 3],
    ]
}

#[inline]
fn sample_chroma_uv_alpha(
    rect: &RgbaBitmapRect<'_>,
    sr: &ScaledRect,
    cx: usize,
    cy: usize,
) -> Option<(u8, u8, u8)> {
    let base_x = cx * 2;
    let base_y = cy * 2;
    let mut r_sum: u32 = 0;
    let mut g_sum: u32 = 0;
    let mut b_sum: u32 = 0;
    let mut a_sum: u32 = 0;

    for oy in 0..2 {
        let dy = base_y + oy;
        if dy < sr.y0 || dy >= sr.y1 {
            continue;
        }
        for ox in 0..2 {
            let dx = base_x + ox;
            if dx < sr.x0 || dx >= sr.x1 {
                continue;
            }
            let px = sample_rect_rgba(rect, sr, dx, dy);
            let a = px[3] as u32;
            if a == 0 {
                continue;
            }
            r_sum += px[0] as u32 * a;
            g_sum += px[1] as u32 * a;
            b_sum += px[2] as u32 * a;
            a_sum += a;
        }
    }

    if a_sum == 0 {
        return None;
    }
    let avg_a = ((a_sum + 2) / 4).min(255) as u8;
    if avg_a == 0 {
        return None;
    }
    let half = a_sum / 2;
    let avg_r = ((r_sum + half) / a_sum) as i32;
    let avg_g = ((g_sum + half) / a_sum) as i32;
    let avg_b = ((b_sum + half) / a_sum) as i32;
    let (_, u, v) = rgb_to_yuv_bt709(avg_r, avg_g, avg_b);
    Some((u, v, avg_a))
}

/// Scales and alpha-blends RGBA bitmap subtitle rectangles (from a subtitle
/// canvas of `canvas_w x canvas_h`) onto `planes`.
pub fn blend_rgba_rects(
    planes: &mut YuvFramePlanes<'_>,
    canvas_w: i32,
    canvas_h: i32,
    rects: &[RgbaBitmapRect<'_>],
) {
    let frame_w = planes.width;
    let frame_h = planes.height;
    if frame_w <= 0 || frame_h <= 0 {
        return;
    }
    let format = planes.format;
    let bpc = format.bytes_per_sample();
    let cw_frame = (frame_w as usize).div_ceil(2);
    let ch_frame = (frame_h as usize).div_ceil(2);

    for rect in rects {
        let Some(sr) = compute_scaled_rect(rect, canvas_w, canvas_h, frame_w, frame_h) else {
            continue;
        };
        for dy in sr.y0..sr.y1 {
            let row = dy * planes.y_ls;
            for dx in sr.x0..sr.x1 {
                let px = sample_rect_rgba(rect, &sr, dx, dy);
                let a = px[3];
                if a == 0 {
                    continue;
                }
                let (sy, _, _) = rgb_to_yuv_bt709(px[0] as i32, px[1] as i32, px[2] as i32);
                blend_plane_sample(planes.y, row + dx * bpc, sy, a, format);
            }
        }
        let cy0 = sr.y0 / 2;
        let cy1 = sr.y1.div_ceil(2).min(ch_frame);
        let cx0 = sr.x0 / 2;
        let cx1 = sr.x1.div_ceil(2).min(cw_frame);
        for cy in cy0..cy1 {
            for cx in cx0..cx1 {
                let Some((su, sv, a)) = sample_chroma_uv_alpha(rect, &sr, cx, cy) else {
                    continue;
                };
                blend_chroma_cell(&mut planes.chroma, cx, cy, su, sv, a, format);
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bt709_endpoints_and_mono_glyph_blend_match_8bit_and_10bit_formats() {
        assert_eq!(rgb_to_yuv_bt709(0, 0, 0), (16, 128, 128));
        assert_eq!(rgb_to_yuv_bt709(255, 255, 255), (235, 128, 128));

        let bitmap = [255u8; 4];
        let glyph = AssGlyphRect {
            dst_x: 2,
            dst_y: 2,
            w: 2,
            h: 2,
            stride: 2,
            color_rgba: 0xFFFF_FF00, // opaque white (alpha = 255 - 0x00)
            bitmap: &bitmap,
        };

        // NV12 8-bit
        let mut y_nv12 = vec![16u8; 8 * 8];
        let mut uv_nv12 = vec![128u8; 4 * 8];
        let mut nv12_planes = YuvFramePlanes {
            width: 8,
            height: 8,
            format: YuvFormat::Nv12,
            y: &mut y_nv12,
            y_ls: 8,
            chroma: ChromaPlanes::SemiPlanar {
                uv: &mut uv_nv12,
                uv_ls: 8,
            },
        };
        blend_mono_rects(&mut nv12_planes, &[glyph]);
        assert_eq!(y_nv12[2 * 8 + 2], 235);
        assert_eq!(y_nv12[0], 16);

        // P010LE 10-bit MSB-aligned (low 6 bits must stay 0)
        let mut y_p010 = vec![0u8; 4 * 4 * 2];
        let mut uv_p010 = vec![0u8; 2 * 2 * 4];
        let mut p010_planes = YuvFramePlanes {
            width: 4,
            height: 4,
            format: YuvFormat::P010Le,
            y: &mut y_p010,
            y_ls: 8,
            chroma: ChromaPlanes::SemiPlanar {
                uv: &mut uv_p010,
                uv_ls: 8,
            },
        };
        let half_glyph = AssGlyphRect {
            dst_x: 0,
            dst_y: 0,
            w: 2,
            h: 2,
            stride: 2,
            color_rgba: 0xFFFF_FF80, // ~50% alpha white
            bitmap: &bitmap,
        };
        blend_mono_rects(&mut p010_planes, &[half_glyph]);
        let y_sample = u16::from_le_bytes([y_p010[0], y_p010[1]]);
        assert_eq!(y_sample & 0x3F, 0, "P010LE low 6 padding bits must be zero");
        assert!(y_sample > 0);
    }

    #[test]
    fn fast_div255_and_blend_sample_are_bit_identical_to_exact_division() {
        // Exhaustively verify 8-bit shift-add helper for all v in 0..=65534.
        for v in 0u32..=65_534 {
            assert_eq!(
                div255_u16_range(v),
                v / 255,
                "div255_u16_range mismatch at v={}",
                v
            );
        }

        // Exhaustively verify all 0..=255 x 0..=255 coverage*alpha products.
        for cov in 0u32..=255 {
            for inv_a in 0u32..=255 {
                let got = div255_u16_range(cov * inv_a + 127);
                let want = (cov * inv_a + 127) / 255;
                assert_eq!(got, want, "alpha product mismatch for cov={}, inv_a={}", cov, inv_a);
            }
        }

        // Exhaustively verify 10-bit shift-add helper for all v in 0..=262_143
        // (strictly covers max 10-bit blend numerator 1023 * 255 + 127 = 260_992).
        for v in 0u32..=262_143 {
            assert_eq!(
                div255_exact(v),
                v / 255,
                "div255_exact mismatch at v={}",
                v
            );
        }

        // Verify blend_sample directly across all 0..=255 x 0..=255 sample pairs
        // and representative alphas, plus 10-bit boundary pairs across all alphas 0..=255.
        for a in [0u8, 1, 2, 63, 127, 128, 191, 254, 255] {
            let a32 = a as u32;
            for dst in 0u32..=255 {
                for src in 0u32..=255 {
                    let want = if a == 255 {
                        src
                    } else {
                        (src * a32 + dst * (255 - a32) + 127) / 255
                    };
                    assert_eq!(
                        blend_sample(dst, src, a),
                        want,
                        "8-bit blend_sample mismatch at dst={}, src={}, a={}",
                        dst,
                        src,
                        a
                    );
                }
            }
        }
        for &(dst, src) in &[(0u32, 1020u32), (1023, 0), (512, 1020), (1023, 1020), (64, 940)] {
            for a in 0u8..=255 {
                let a32 = a as u32;
                let want = if a == 255 {
                    src
                } else {
                    (src * a32 + dst * (255 - a32) + 127) / 255
                };
                assert_eq!(
                    blend_sample(dst, src, a),
                    want,
                    "10-bit blend_sample mismatch at dst={}, src={}, a={}",
                    dst,
                    src,
                    a
                );
            }
        }
    }
}
