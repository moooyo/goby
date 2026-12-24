//! Shared CPU YUV alpha-blending for 8-bit (`YUV420P`, `NV12`) and 10-bit
//! (`YUV420P10LE`, `P010LE`) SDR BT.709 and HDR10 PQ / HLG BT.2020 video frames.
//!
//! Serves both `libass` R8 monochrome glyph overlays (`blend_mono_rects`) and
//! PGS / VobSub / DVB RGBA bitmap subtitle cues (`blend_rgba_rects`).

use std::ffi::c_int;
use std::sync::OnceLock;

use goby_libav::ffi as av_ffi;

use crate::AssGlyphRect;

/// Target YUV color space & transfer function for CPU subtitle alpha-blending.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum TargetColorSpace {
    /// Standard Dynamic Range BT.709 limited-range (8-bit or 10-bit).
    #[default]
    SdrBt709,
    /// HDR10 / ST.2084 PQ (`AVCOL_TRC_SMPTE2084`) with BT.2020 NCL limited-range matrix.
    HdrPqBt2020,
    /// HLG / ARIB STD-B67 (`AVCOL_TRC_ARIB_STD_B67`) with BT.2020 NCL limited-range matrix.
    HdrHlgBt2020,
}

impl TargetColorSpace {
    /// Derives the subtitle blending color space from an `AVFrame`'s transfer
    /// characteristic and matrix coefficients.
    pub fn from_av_color(
        color_trc: av_ffi::AVColorTransferCharacteristic,
        _colorspace: av_ffi::AVColorSpace,
    ) -> Self {
        match color_trc {
            av_ffi::AVCOL_TRC_SMPTE2084 => Self::HdrPqBt2020,
            av_ffi::AVCOL_TRC_ARIB_STD_B67 => Self::HdrHlgBt2020,
            _ => Self::SdrBt709,
        }
    }
}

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
    pub color_space: TargetColorSpace,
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

        let color_space = TargetColorSpace::from_av_color(f.color_trc, f.colorspace);

        Ok(Self {
            width,
            height,
            format,
            color_space,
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

/// ITU-R BT.2408 SDR-in-HDR graphics reference white: 203 nits / 10,000 nits.
const PQ_SDR_REF_WHITE_SCALE: f64 = 203.0 / 10_000.0;
/// ITU-R BT.2408 HLG graphics reference white (~75% HLG signal -> scene linear).
const HLG_SDR_REF_WHITE_LINEAR: f64 = 0.264_962_560_421_007_24;
const OETF_LUT_LEN: usize = 1024;

struct HdrSubtitleLuts {
    srgb_to_lin: [f32; 256],
    pq_gray_y10: [u16; 256],
    hlg_gray_y10: [u16; 256],
    pq_oetf_sqrt: [f32; OETF_LUT_LEN + 1],
    hlg_oetf_sqrt: [f32; OETF_LUT_LEN + 1],
}

fn pq_oetf(linear_norm: f64) -> f64 {
    const M1: f64 = 2610.0 / 16384.0;
    const M2: f64 = (2523.0 / 4096.0) * 128.0;
    const C1: f64 = 3424.0 / 4096.0;
    const C2: f64 = (2413.0 / 4096.0) * 32.0;
    const C3: f64 = (2392.0 / 4096.0) * 32.0;
    let x = linear_norm.clamp(0.0, 1.0);
    if x <= 0.0 {
        return 0.0;
    }
    let xm = x.powf(M1);
    ((C1 + C2 * xm) / (1.0 + C3 * xm)).powf(M2)
}

fn hlg_oetf(scene_linear: f64) -> f64 {
    const A: f64 = 0.178_832_77;
    const B: f64 = 0.284_668_92;
    const C: f64 = 0.559_910_73;
    let e = scene_linear.clamp(0.0, 1.0);
    if e <= 0.0 {
        return 0.0;
    }
    if e <= 1.0 / 12.0 {
        (3.0 * e).sqrt()
    } else {
        A * (12.0 * e - B).ln() + C
    }
}

fn hdr_subtitle_luts() -> &'static HdrSubtitleLuts {
    static LUTS: OnceLock<HdrSubtitleLuts> = OnceLock::new();
    LUTS.get_or_init(|| {
        let mut srgb_to_lin = [0.0f32; 256];
        let mut pq_gray_y10 = [64u16; 256];
        let mut hlg_gray_y10 = [64u16; 256];
        for i in 0..256 {
            let lin = (i as f64 / 255.0).powf(2.2);
            srgb_to_lin[i] = lin as f32;
            let pq_v = pq_oetf(lin * PQ_SDR_REF_WHITE_SCALE);
            pq_gray_y10[i] = (64.0 + 876.0 * pq_v).round().clamp(64.0, 940.0) as u16;
            let hlg_v = hlg_oetf(lin * HLG_SDR_REF_WHITE_LINEAR);
            hlg_gray_y10[i] = (64.0 + 876.0 * hlg_v).round().clamp(64.0, 940.0) as u16;
        }
        let mut pq_oetf_sqrt = [0.0f32; OETF_LUT_LEN + 1];
        let mut hlg_oetf_sqrt = [0.0f32; OETF_LUT_LEN + 1];
        for i in 0..=OETF_LUT_LEN {
            let t = i as f64 / OETF_LUT_LEN as f64;
            let lin = t * t;
            pq_oetf_sqrt[i] = pq_oetf(lin * PQ_SDR_REF_WHITE_SCALE) as f32;
            hlg_oetf_sqrt[i] = hlg_oetf(lin * HLG_SDR_REF_WHITE_LINEAR) as f32;
        }
        HdrSubtitleLuts {
            srgb_to_lin,
            pq_gray_y10,
            hlg_gray_y10,
            pq_oetf_sqrt,
            hlg_oetf_sqrt,
        }
    })
}

#[inline]
fn lookup_sqrt_oetf(lut: &[f32; OETF_LUT_LEN + 1], linear: f32) -> f32 {
    let x = linear.clamp(0.0, 1.0);
    let u = x.sqrt() * (OETF_LUT_LEN as f32);
    let idx = (u as usize).min(OETF_LUT_LEN - 1);
    let frac = u - (idx as f32);
    lut[idx] + (lut[idx + 1] - lut[idx]) * frac
}

/// Converts 8-bit full-range RGB to BT.709 limited-range 8-bit luma (`[16, 235]`).
#[inline]
fn rgb_to_y_bt709(r: i32, g: i32, b: i32) -> u8 {
    (16 + ((47 * r + 157 * g + 16 * b + 128) >> 8)).clamp(16, 235) as u8
}

/// Converts 8-bit full-range RGB to BT.709 limited-range 8-bit YUV
/// (`Y` in `[16, 235]`, `U`/`V` in `[16, 240]`).
#[inline]
pub fn rgb_to_yuv_bt709(r: i32, g: i32, b: i32) -> (u8, u8, u8) {
    let y = rgb_to_y_bt709(r, g, b);
    let u = (128 + ((-26 * r - 86 * g + 112 * b + 128) >> 8)).clamp(16, 240) as u8;
    let v = (128 + ((112 * r - 102 * g - 10 * b + 128) >> 8)).clamp(16, 240) as u8;
    (y, u, v)
}

/// Converts 8-bit full-range sRGB subtitle color to 10-bit limited-range YCbCr
/// (`Y` in `[64, 940]`, `Cb`/`Cr` in `[64, 960]`) for `color_space`:
/// - `SdrBt709`: standard BT.709 limited-range 10-bit (`src8 << 2`)
/// - `HdrPqBt2020`: sRGB (gamma 2.2) -> linear -> BT.709-to-BT.2020 3x3 ->
///   203-nit SDR reference white -> ST.2084 PQ OETF -> BT.2020 NCL 10-bit YCbCr
/// - `HdrHlgBt2020`: sRGB (gamma 2.2) -> linear -> BT.709-to-BT.2020 3x3 ->
///   75% HLG reference white -> ARIB STD-B67 HLG OETF -> BT.2020 NCL 10-bit YCbCr
#[inline]
pub fn rgb_to_yuv10_hdr(r: u8, g: u8, b: u8, color_space: TargetColorSpace) -> (u16, u16, u16) {
    if color_space == TargetColorSpace::SdrBt709 {
        let (y8, u8_v, v8_v) = rgb_to_yuv_bt709(r as i32, g as i32, b as i32);
        return ((y8 as u16) << 2, (u8_v as u16) << 2, (v8_v as u16) << 2);
    }

    let luts = hdr_subtitle_luts();
    // Fast path for achromatic pixels (black, white, grays — the bulk of subtitle text/outlines).
    if r == g && g == b {
        let y10 = match color_space {
            TargetColorSpace::HdrPqBt2020 => luts.pq_gray_y10[r as usize],
            TargetColorSpace::HdrHlgBt2020 => luts.hlg_gray_y10[r as usize],
            TargetColorSpace::SdrBt709 => unreachable!(),
        };
        return (y10, 512, 512);
    }

    let lr = luts.srgb_to_lin[r as usize];
    let lg = luts.srgb_to_lin[g as usize];
    let lb = luts.srgb_to_lin[b as usize];

    // ITU-R BT.2087 exact BT.709 linear -> BT.2020 linear 3x3 matrix.
    let r2020 = 0.627_403_9 * lr + 0.329_283_0 * lg + 0.043_313_1 * lb;
    let g2020 = 0.069_097_3 * lr + 0.919_540_4 * lg + 0.011_362_3 * lb;
    let b2020 = 0.016_391_4 * lr + 0.088_013_3 * lg + 0.895_595_3 * lb;

    let oetf_lut = match color_space {
        TargetColorSpace::HdrPqBt2020 => &luts.pq_oetf_sqrt,
        TargetColorSpace::HdrHlgBt2020 => &luts.hlg_oetf_sqrt,
        TargetColorSpace::SdrBt709 => unreachable!(),
    };
    let rp = lookup_sqrt_oetf(oetf_lut, r2020);
    let gp = lookup_sqrt_oetf(oetf_lut, g2020);
    let bp = lookup_sqrt_oetf(oetf_lut, b2020);

    // ITU-R BT.2020 NCL YCbCr (Kr = 0.2627, Kg = 0.6780, Kb = 0.0593).
    let yp = 0.2627 * rp + 0.6780 * gp + 0.0593 * bp;
    let cb = (bp - yp) * (1.0 / 1.8814);
    let cr = (rp - yp) * (1.0 / 1.4746);

    let y10 = (64.0 + 876.0 * yp).round().clamp(64.0, 940.0) as u16;
    let u10 = (512.0 + 896.0 * cb).round().clamp(64.0, 960.0) as u16;
    let v10 = (512.0 + 896.0 * cr).round().clamp(64.0, 960.0) as u16;
    (y10, u10, v10)
}

/// Converts 8-bit sRGB into native target-precision luma only (`0..=255` for
/// 8-bit formats, `64..=940` for 10-bit SDR / HDR PQ / HLG formats), avoiding
/// wasted chroma work during per-pixel luma blending.
#[inline]
fn rgb_to_y_target(
    r: u8,
    g: u8,
    b: u8,
    format: YuvFormat,
    color_space: TargetColorSpace,
) -> u32 {
    match format {
        YuvFormat::Yuv420p | YuvFormat::Nv12 => rgb_to_y_bt709(r as i32, g as i32, b as i32) as u32,
        YuvFormat::Yuv420p10Le | YuvFormat::P010Le => {
            if color_space == TargetColorSpace::SdrBt709 {
                return (rgb_to_y_bt709(r as i32, g as i32, b as i32) as u32) << 2;
            }
            let luts = hdr_subtitle_luts();
            if r == g && g == b {
                return match color_space {
                    TargetColorSpace::HdrPqBt2020 => luts.pq_gray_y10[r as usize] as u32,
                    TargetColorSpace::HdrHlgBt2020 => luts.hlg_gray_y10[r as usize] as u32,
                    TargetColorSpace::SdrBt709 => unreachable!(),
                };
            }
            let lr = luts.srgb_to_lin[r as usize];
            let lg = luts.srgb_to_lin[g as usize];
            let lb = luts.srgb_to_lin[b as usize];
            let r2020 = 0.627_403_9 * lr + 0.329_283_0 * lg + 0.043_313_1 * lb;
            let g2020 = 0.069_097_3 * lr + 0.919_540_4 * lg + 0.011_362_3 * lb;
            let b2020 = 0.016_391_4 * lr + 0.088_013_3 * lg + 0.895_595_3 * lb;
            let oetf_lut = match color_space {
                TargetColorSpace::HdrPqBt2020 => &luts.pq_oetf_sqrt,
                TargetColorSpace::HdrHlgBt2020 => &luts.hlg_oetf_sqrt,
                TargetColorSpace::SdrBt709 => unreachable!(),
            };
            let rp = lookup_sqrt_oetf(oetf_lut, r2020);
            let gp = lookup_sqrt_oetf(oetf_lut, g2020);
            let bp = lookup_sqrt_oetf(oetf_lut, b2020);
            let yp = 0.2627 * rp + 0.6780 * gp + 0.0593 * bp;
            (64.0 + 876.0 * yp).round().clamp(64.0, 940.0) as u32
        }
    }
}

/// Converts 8-bit sRGB into native target-precision YUV samples (8-bit for
/// `YUV420P`/`NV12`, 10-bit SDR or HDR PQ/HLG for `YUV420P10LE`/`P010LE`).
#[inline]
fn rgb_to_yuv_target(
    r: u8,
    g: u8,
    b: u8,
    format: YuvFormat,
    color_space: TargetColorSpace,
) -> (u32, u32, u32) {
    match format {
        YuvFormat::Yuv420p | YuvFormat::Nv12 => {
            let (y, u, v) = rgb_to_yuv_bt709(r as i32, g as i32, b as i32);
            (y as u32, u as u32, v as u32)
        }
        YuvFormat::Yuv420p10Le | YuvFormat::P010Le => {
            let (y, u, v) = rgb_to_yuv10_hdr(r, g, b, color_space);
            (y as u32, u as u32, v as u32)
        }
    }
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

/// Blends a native-precision Y/U/V sample (`0..=255` for 8-bit formats,
/// `0..=1023` for 10-bit formats) into `buf[off..]` formatted as `format`.
#[inline]
pub fn blend_plane_sample_val(buf: &mut [u8], off: usize, src: u32, a: u8, format: YuvFormat) {
    match format {
        YuvFormat::Yuv420p | YuvFormat::Nv12 => {
            buf[off] = blend_sample(buf[off] as u32, src, a) as u8;
        }
        YuvFormat::Yuv420p10Le => {
            let cur = u16::from_le_bytes([buf[off], buf[off + 1]]) as u32;
            let blended = blend_sample(cur, src, a) as u16;
            let le = blended.to_le_bytes();
            buf[off] = le[0];
            buf[off + 1] = le[1];
        }
        YuvFormat::P010Le => {
            let cur10 = (u16::from_le_bytes([buf[off], buf[off + 1]]) as u32) >> 6;
            let blended10 = blend_sample(cur10, src, a) as u16;
            let le = (blended10 << 6).to_le_bytes();
            buf[off] = le[0];
            buf[off + 1] = le[1];
        }
    }
}

/// Blends an 8-bit BT.709 Y/U/V sample into `buf[off..]` formatted as `format`.
#[inline]
pub fn blend_plane_sample(buf: &mut [u8], off: usize, src8: u8, a: u8, format: YuvFormat) {
    let src = match format {
        YuvFormat::Yuv420p | YuvFormat::Nv12 => src8 as u32,
        YuvFormat::Yuv420p10Le | YuvFormat::P010Le => (src8 as u32) << 2,
    };
    blend_plane_sample_val(buf, off, src, a, format);
}

#[inline]
fn blend_chroma_cell(
    chroma: &mut ChromaPlanes<'_>,
    cx: usize,
    cy: usize,
    u_val: u32,
    v_val: u32,
    a: u8,
    format: YuvFormat,
) {
    let bpc = format.bytes_per_sample();
    match chroma {
        ChromaPlanes::Planar { u, u_ls, v, v_ls } => {
            blend_plane_sample_val(u, cy * *u_ls + cx * bpc, u_val, a, format);
            blend_plane_sample_val(v, cy * *v_ls + cx * bpc, v_val, a, format);
        }
        ChromaPlanes::SemiPlanar { uv, uv_ls } => {
            let off = cy * *uv_ls + cx * 2 * bpc;
            blend_plane_sample_val(uv, off, u_val, a, format);
            blend_plane_sample_val(uv, off + bpc, v_val, a, format);
        }
    }
}

/// Alpha-blends `libass` R8 monochrome tinted glyph rectangles onto `planes`,
/// using 2x2 coverage-averaged chroma subsampling for 4:2:0 planes and
/// color-space-accurate 10-bit PQ/HLG HDR luminance mapping.
pub fn blend_mono_rects(planes: &mut YuvFramePlanes<'_>, rects: &[AssGlyphRect<'_>]) {
    let dst_w = planes.width;
    let dst_h = planes.height;
    if dst_w <= 0 || dst_h <= 0 {
        return;
    }
    let format = planes.format;
    let color_space = planes.color_space;
    let bpc = format.bytes_per_sample();
    let cw_frame = (dst_w as usize).div_ceil(2);
    let ch_frame = (dst_h as usize).div_ceil(2);

    for img in rects {
        if img.w <= 0 || img.h <= 0 || img.stride < img.w {
            continue;
        }
        let inv_a = 255u32 - (img.color_rgba & 0xFF);
        if inv_a == 0 {
            continue;
        }
        let r = ((img.color_rgba >> 24) & 0xFF) as u8;
        let g = ((img.color_rgba >> 16) & 0xFF) as u8;
        let b = ((img.color_rgba >> 8) & 0xFF) as u8;
        let (y_val, u_val, v_val) = rgb_to_yuv_target(r, g, b, format, color_space);

        let x0 = img.dst_x.max(0);
        let y0 = img.dst_y.max(0);
        let x1 = (img.dst_x.saturating_add(img.w)).min(dst_w);
        let y1 = (img.dst_y.saturating_add(img.h)).min(dst_h);
        if x0 >= x1 || y0 >= y1 {
            continue;
        }

        let x0_u = x0 as usize;
        let y0_u = y0 as usize;
        let x1_u = x1 as usize;
        let y1_u = y1 as usize;
        let src_x0 = (x0 - img.dst_x) as usize;
        let src_y0 = (y0 - img.dst_y) as usize;
        let stride = img.stride as usize;
        let need_len = (src_y0 + (y1_u - y0_u)) * stride;
        if img.bitmap.len() < need_len {
            continue;
        }

        // Luma pass: per-pixel coverage blend.
        for dy in y0_u..y1_u {
            let srow = &img.bitmap[(src_y0 + (dy - y0_u)) * stride..];
            let yrow_off = dy * planes.y_ls;
            for dx in x0_u..x1_u {
                let cov = srow[src_x0 + (dx - x0_u)] as u32;
                if cov == 0 {
                    continue;
                }
                let a = div255_u16_range(cov * inv_a + 127) as u8;
                if a == 0 {
                    continue;
                }
                blend_plane_sample_val(planes.y, yrow_off + dx * bpc, y_val, a, format);
            }
        }

        // Chroma pass: 2x2 weighted average alpha per 4:2:0 chroma cell so thin
        // odd-aligned glyph strokes and outlines retain accurate chroma.
        let cy0 = y0_u / 2;
        let cy1 = y1_u.div_ceil(2).min(ch_frame);
        let cx0 = x0_u / 2;
        let cx1 = x1_u.div_ceil(2).min(cw_frame);
        for cy in cy0..cy1 {
            let base_y = cy * 2;
            for cx in cx0..cx1 {
                let base_x = cx * 2;
                let mut cov_sum: u32 = 0;
                for oy in 0..2 {
                    let dy = base_y + oy;
                    if dy < y0_u || dy >= y1_u {
                        continue;
                    }
                    let srow = &img.bitmap[(src_y0 + (dy - y0_u)) * stride..];
                    for ox in 0..2 {
                        let dx = base_x + ox;
                        if dx < x0_u || dx >= x1_u {
                            continue;
                        }
                        cov_sum += srow[src_x0 + (dx - x0_u)] as u32;
                    }
                }
                if cov_sum == 0 {
                    continue;
                }
                let avg_a = div255_u16_range(((cov_sum * inv_a + 2) >> 2) + 127) as u8;
                if avg_a == 0 {
                    continue;
                }
                blend_chroma_cell(&mut planes.chroma, cx, cy, u_val, v_val, avg_a, format);
            }
        }
    }
}

/// Exact Q30 ceiling reciprocal table `ceil(2^30 / a_sum)` for 2x2 chroma alpha
/// sums (`1..=1020`). Since `256 * 1020 * 1019 < 2^30`, multiplying
/// `(sum + (a_sum >> 1))` by `RECIP_1020_Q30[a_sum]` and shifting right by 30
/// is bit-identical to `(sum + (a_sum / 2)) / a_sum` across the entire domain
/// with zero integer division.
const RECIP_1020_Q30: [u32; 1021] = {
    let mut tbl = [0u32; 1021];
    let mut i = 1usize;
    while i <= 1020 {
        tbl[i] = ((1u32 << 30) + (i as u32) - 1) / (i as u32);
        i += 1;
    }
    tbl
};

/// 256-entry Q15 reciprocal LUT for normalized Q31 divisors `D in [1.0, 2.0)`,
/// refined with a single fixed-point Newton-Raphson step to ~18-bit precision
/// (~0.001 LSB on 8-bit channels) with zero 64-bit or 32-bit integer division.
const RECIP_NORM_Q15: [u16; 256] = {
    let mut tbl = [0u16; 256];
    let mut idx = 0usize;
    while idx < 256 {
        tbl[idx] = (((1u32 << 24) + (256 + idx as u32)) / (513 + 2 * idx as u32)) as u16;
        idx += 1;
    }
    tbl
};

#[inline]
fn approx_recip_q23(a_num: u32) -> (u32, u64) {
    let lz = a_num.leading_zeros();
    let d = a_num << lz;
    let idx = ((d >> 23) & 0xFF) as usize;
    let x0 = RECIP_NORM_Q15[idx] as u64;
    let dx0_q30 = ((d as u64) * x0) >> 16;
    let two_minus_q30 = (2u64 << 30).saturating_sub(dx0_q30);
    let x1_q23 = (x0 * two_minus_q30) >> 22;
    (lz, x1_q23)
}

#[inline]
fn apply_recip_q23_u8(num: u32, lz: u32, x1_q23: u64) -> u8 {
    ((((num as u64) << lz) * x1_q23 + (1u64 << 53)) >> 54).min(255) as u8
}

struct ScaledRect {
    dst_x0_raw: i64,
    dst_y0_raw: i64,
    u_origin_fp24: i64,
    u_step_fp24: i64,
    v_origin_fp24: i64,
    v_step_fp24: i64,
    max_u_fp: i64,
    max_v_fp: i64,
    is_unscaled: bool,
    x0: usize,
    y0: usize,
    x1: usize,
    y1: usize,
}

impl ScaledRect {
    #[inline]
    fn u_fp_at(&self, dx: usize) -> i64 {
        ((self.u_origin_fp24 + (dx as i64 - self.dst_x0_raw) * self.u_step_fp24) >> 16)
            .clamp(0, self.max_u_fp)
    }

    #[inline]
    fn v_fp_at(&self, dy: usize) -> i64 {
        ((self.v_origin_fp24 + (dy as i64 - self.dst_y0_raw) * self.v_step_fp24) >> 16)
            .clamp(0, self.max_v_fp)
    }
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

    // Precompute 24-bit fixed-point source-coordinate stepping once per rect so
    // inner pixel sampling performs zero 64-bit divisions.
    let dst_w_128 = dst_w as i128;
    let dst_h_128 = dst_h as i128;
    let u_step_fp24 = ((((rect.w as i128) << 24) + (dst_w_128 >> 1)) / dst_w_128) as i64;
    let u_origin_fp24 =
        ((((rect.w as i128) << 23) + (dst_w_128 >> 1)) / dst_w_128 - (1i128 << 23)) as i64;
    let v_step_fp24 = ((((rect.h as i128) << 24) + (dst_h_128 >> 1)) / dst_h_128) as i64;
    let v_origin_fp24 =
        ((((rect.h as i128) << 23) + (dst_h_128 >> 1)) / dst_h_128 - (1i128 << 23)) as i64;
    let max_u_fp = ((rect.w as i64 - 1) << 8).max(0);
    let max_v_fp = ((rect.h as i64 - 1) << 8).max(0);

    Some(ScaledRect {
        dst_x0_raw,
        dst_y0_raw,
        u_origin_fp24,
        u_step_fp24,
        v_origin_fp24,
        v_step_fp24,
        max_u_fp,
        max_v_fp,
        is_unscaled: dst_w == rect.w as i64 && dst_h == rect.h as i64,
        x0,
        y0,
        x1,
        y1,
    })
}

#[inline]
fn sample_rect_rgba_unscaled(
    rect: &RgbaBitmapRect<'_>,
    sr: &ScaledRect,
    dx: usize,
    dy: usize,
) -> [u8; 4] {
    let src_w = rect.w as usize;
    let src_h = rect.h as usize;
    let sx = (dx as i64 - sr.dst_x0_raw).clamp(0, src_w as i64 - 1) as usize;
    let sy = (dy as i64 - sr.dst_y0_raw).clamp(0, src_h as i64 - 1) as usize;
    let off = (sy * src_w + sx) * 4;
    [
        rect.rgba[off],
        rect.rgba[off + 1],
        rect.rgba[off + 2],
        rect.rgba[off + 3],
    ]
}

#[inline]
fn sample_rect_rgba_scaled_uv(rect: &RgbaBitmapRect<'_>, u_fp: i64, v_fp: i64) -> [u8; 4] {
    let src_w = rect.w as usize;
    let src_h = rect.h as usize;

    let x0 = (u_fp >> 8) as usize;
    let y0 = (v_fp >> 8) as usize;
    let x1 = (x0 + 1).min(src_w - 1);
    let y1 = (y0 + 1).min(src_h - 1);
    let fx = (u_fp & 0xFF) as u32;
    let fy = (v_fp & 0xFF) as u32;
    let inv_fx = 256 - fx;
    let inv_fy = 256 - fy;

    let o00 = (y0 * src_w + x0) * 4;
    let o10 = (y0 * src_w + x1) * 4;
    let o01 = (y1 * src_w + x0) * 4;
    let o11 = (y1 * src_w + x1) * 4;

    let a00 = rect.rgba[o00 + 3] as u32;
    let a10 = rect.rgba[o10 + 3] as u32;
    let a01 = rect.rgba[o01 + 3] as u32;
    let a11 = rect.rgba[o11 + 3] as u32;
    if (a00 | a10 | a01 | a11) == 0 {
        return [0, 0, 0, 0];
    }

    let w00 = inv_fx * inv_fy;
    let w10 = fx * inv_fy;
    let w01 = inv_fx * fy;
    let w11 = fx * fy;

    // Fast path for uniform-alpha blocks (opaque glyph interiors/backgrounds):
    // alpha cancels out so bilinear interpolation reduces to a pure >> 16 shift.
    if a00 == a10 && a10 == a01 && a01 == a11 {
        let r = ((w00 * (rect.rgba[o00] as u32)
            + w10 * (rect.rgba[o10] as u32)
            + w01 * (rect.rgba[o01] as u32)
            + w11 * (rect.rgba[o11] as u32)
            + 32_768)
            >> 16) as u8;
        let g = ((w00 * (rect.rgba[o00 + 1] as u32)
            + w10 * (rect.rgba[o10 + 1] as u32)
            + w01 * (rect.rgba[o01 + 1] as u32)
            + w11 * (rect.rgba[o11 + 1] as u32)
            + 32_768)
            >> 16) as u8;
        let b = ((w00 * (rect.rgba[o00 + 2] as u32)
            + w10 * (rect.rgba[o10 + 2] as u32)
            + w01 * (rect.rgba[o01 + 2] as u32)
            + w11 * (rect.rgba[o11 + 2] as u32)
            + 32_768)
            >> 16) as u8;
        return [r, g, b, a00 as u8];
    }

    let wa00 = w00 * a00;
    let wa10 = w10 * a10;
    let wa01 = w01 * a01;
    let wa11 = w11 * a11;

    let a_num = wa00 + wa10 + wa01 + wa11;
    let out_a = ((a_num + 32_768) >> 16).min(255) as u8;
    if out_a == 0 {
        return [0, 0, 0, 0];
    }

    // Channel numerators fit strictly in u32 (max 255 * 255 * 65536 = 4.26e9).
    let r_num = wa00 * (rect.rgba[o00] as u32)
        + wa10 * (rect.rgba[o10] as u32)
        + wa01 * (rect.rgba[o01] as u32)
        + wa11 * (rect.rgba[o11] as u32);
    let g_num = wa00 * (rect.rgba[o00 + 1] as u32)
        + wa10 * (rect.rgba[o10 + 1] as u32)
        + wa01 * (rect.rgba[o01 + 1] as u32)
        + wa11 * (rect.rgba[o11 + 1] as u32);
    let b_num = wa00 * (rect.rgba[o00 + 2] as u32)
        + wa10 * (rect.rgba[o10 + 2] as u32)
        + wa01 * (rect.rgba[o01 + 2] as u32)
        + wa11 * (rect.rgba[o11 + 2] as u32);

    let (lz, x1_q23) = approx_recip_q23(a_num);
    [
        apply_recip_q23_u8(r_num, lz, x1_q23),
        apply_recip_q23_u8(g_num, lz, x1_q23),
        apply_recip_q23_u8(b_num, lz, x1_q23),
        out_a,
    ]
}

/// Samples a PGS/VobSub RGBA bitmap rectangle at destination pixel `(dx, dy)`.
/// Uses a direct 1:1 lookup when unscaled and fixed-point alpha-weighted
/// bilinear interpolation when scaled (avoiding dark halos along transparent edges).
#[cfg(test)]
#[inline]
fn sample_rect_rgba(rect: &RgbaBitmapRect<'_>, sr: &ScaledRect, dx: usize, dy: usize) -> [u8; 4] {
    if sr.is_unscaled {
        sample_rect_rgba_unscaled(rect, sr, dx, dy)
    } else {
        sample_rect_rgba_scaled_uv(rect, sr.u_fp_at(dx), sr.v_fp_at(dy))
    }
}

/// Scales and alpha-blends RGBA bitmap subtitle rectangles (from a subtitle
/// canvas of `canvas_w x canvas_h`) onto `planes` in a single 2x2 block pass,
/// sampling each RGBA pixel once for both luma blending and 4:2:0 chroma accumulation.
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
    let color_space = planes.color_space;
    let bpc = format.bytes_per_sample();
    let cw_frame = (frame_w as usize).div_ceil(2);
    let ch_frame = (frame_h as usize).div_ceil(2);
    let y_ls = planes.y_ls;
    let y_plane = &mut *planes.y;
    let chroma = &mut planes.chroma;

    for rect in rects {
        let Some(sr) = compute_scaled_rect(rect, canvas_w, canvas_h, frame_w, frame_h) else {
            continue;
        };
        let cy0 = sr.y0 / 2;
        let cy1 = sr.y1.div_ceil(2).min(ch_frame);
        let cx0 = sr.x0 / 2;
        let cx1 = sr.x1.div_ceil(2).min(cw_frame);

        for cy in cy0..cy1 {
            let base_y = cy * 2;
            let has_y0 = base_y >= sr.y0 && base_y < sr.y1;
            let has_y1 = (base_y + 1) >= sr.y0 && (base_y + 1) < sr.y1;
            let row0_off = base_y * y_ls;
            let row1_off = (base_y + 1) * y_ls;
            let v_fp0 = if !sr.is_unscaled && has_y0 {
                sr.v_fp_at(base_y)
            } else {
                0
            };
            let v_fp1 = if !sr.is_unscaled && has_y1 {
                sr.v_fp_at(base_y + 1)
            } else {
                0
            };

            for cx in cx0..cx1 {
                let base_x = cx * 2;
                let has_x0 = base_x >= sr.x0 && base_x < sr.x1;
                let has_x1 = (base_x + 1) >= sr.x0 && (base_x + 1) < sr.x1;
                let mut r_sum: u32 = 0;
                let mut g_sum: u32 = 0;
                let mut b_sum: u32 = 0;
                let mut a_sum: u32 = 0;

                let mut blend_luma_and_accum = |px: [u8; 4], y_off: usize| {
                    let a = px[3];
                    if a == 0 {
                        return;
                    }
                    let sy = rgb_to_y_target(px[0], px[1], px[2], format, color_space);
                    blend_plane_sample_val(y_plane, y_off, sy, a, format);
                    let a32 = a as u32;
                    r_sum += (px[0] as u32) * a32;
                    g_sum += (px[1] as u32) * a32;
                    b_sum += (px[2] as u32) * a32;
                    a_sum += a32;
                };

                if sr.is_unscaled {
                    if has_y0 {
                        if has_x0 {
                            let px = sample_rect_rgba_unscaled(rect, &sr, base_x, base_y);
                            blend_luma_and_accum(px, row0_off + base_x * bpc);
                        }
                        if has_x1 {
                            let px = sample_rect_rgba_unscaled(rect, &sr, base_x + 1, base_y);
                            blend_luma_and_accum(px, row0_off + (base_x + 1) * bpc);
                        }
                    }
                    if has_y1 {
                        if has_x0 {
                            let px = sample_rect_rgba_unscaled(rect, &sr, base_x, base_y + 1);
                            blend_luma_and_accum(px, row1_off + base_x * bpc);
                        }
                        if has_x1 {
                            let px = sample_rect_rgba_unscaled(rect, &sr, base_x + 1, base_y + 1);
                            blend_luma_and_accum(px, row1_off + (base_x + 1) * bpc);
                        }
                    }
                } else {
                    let u_fp0 = if has_x0 { sr.u_fp_at(base_x) } else { 0 };
                    let u_fp1 = if has_x1 { sr.u_fp_at(base_x + 1) } else { 0 };
                    if has_y0 {
                        if has_x0 {
                            let px = sample_rect_rgba_scaled_uv(rect, u_fp0, v_fp0);
                            blend_luma_and_accum(px, row0_off + base_x * bpc);
                        }
                        if has_x1 {
                            let px = sample_rect_rgba_scaled_uv(rect, u_fp1, v_fp0);
                            blend_luma_and_accum(px, row0_off + (base_x + 1) * bpc);
                        }
                    }
                    if has_y1 {
                        if has_x0 {
                            let px = sample_rect_rgba_scaled_uv(rect, u_fp0, v_fp1);
                            blend_luma_and_accum(px, row1_off + base_x * bpc);
                        }
                        if has_x1 {
                            let px = sample_rect_rgba_scaled_uv(rect, u_fp1, v_fp1);
                            blend_luma_and_accum(px, row1_off + (base_x + 1) * bpc);
                        }
                    }
                }

                if a_sum == 0 {
                    continue;
                }
                let avg_a = ((a_sum + 2) >> 2).min(255) as u8;
                if avg_a == 0 {
                    continue;
                }
                let half = a_sum >> 1;
                let recip = RECIP_1020_Q30[a_sum as usize] as u64;
                let avg_r = ((((r_sum + half) as u64) * recip) >> 30).min(255) as u8;
                let avg_g = ((((g_sum + half) as u64) * recip) >> 30).min(255) as u8;
                let avg_b = ((((b_sum + half) as u64) * recip) >> 30).min(255) as u8;
                let (_, su, sv) = rgb_to_yuv_target(avg_r, avg_g, avg_b, format, color_space);
                blend_chroma_cell(chroma, cx, cy, su, sv, avg_a, format);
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
            color_space: TargetColorSpace::SdrBt709,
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
            color_space: TargetColorSpace::SdrBt709,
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

    #[test]
    fn hdr_pq_and_hlg_10bit_subtitles_avoid_peak_white_blowout() {
        // SDR 10-bit white stays at BT.709 limited-range peak (940 = 235 << 2).
        assert_eq!(
            rgb_to_yuv10_hdr(255, 255, 255, TargetColorSpace::SdrBt709),
            (940, 512, 512)
        );
        assert_eq!(
            rgb_to_yuv10_hdr(0, 0, 0, TargetColorSpace::SdrBt709),
            (64, 512, 512)
        );

        // PQ 10-bit white (~203 nits ITU-R BT.2408 graphics white) encodes near
        // code value 573 (58% PQ), far below 10,000-nit blinding peak 940.
        let (pq_y, pq_u, pq_v) = rgb_to_yuv10_hdr(255, 255, 255, TargetColorSpace::HdrPqBt2020);
        assert!(
            (565..=600).contains(&pq_y),
            "expected PQ 203-nit white Y10 in [565, 600], got {}",
            pq_y
        );
        assert_eq!((pq_u, pq_v), (512, 512));
        assert_eq!(
            rgb_to_yuv10_hdr(0, 0, 0, TargetColorSpace::HdrPqBt2020),
            (64, 512, 512)
        );

        // HLG 10-bit white (~75% HLG reference white) encodes near 721, below 940.
        let (hlg_y, hlg_u, hlg_v) =
            rgb_to_yuv10_hdr(255, 255, 255, TargetColorSpace::HdrHlgBt2020);
        assert!(
            (715..=730).contains(&hlg_y),
            "expected HLG 75% white Y10 near 721, got {}",
            hlg_y
        );
        assert_eq!((hlg_u, hlg_v), (512, 512));

        // Saturated red in PQ BT.2020 stays within legal limited-range bounds and below peak.
        let (red_y, red_u, red_v) = rgb_to_yuv10_hdr(255, 0, 0, TargetColorSpace::HdrPqBt2020);
        assert!(red_y > 64 && red_y < pq_y);
        assert!(red_u >= 64 && red_u < 512);
        assert!(red_v > 512 && red_v <= 960);

        // End-to-end blend_mono_rects + blend_rgba_rects on YUV420P10LE & P010LE PQ frames.
        let bitmap = [255u8; 4];
        let glyph = AssGlyphRect {
            dst_x: 0,
            dst_y: 0,
            w: 2,
            h: 2,
            stride: 2,
            color_rgba: 0xFFFF_FF00, // opaque white
            bitmap: &bitmap,
        };
        let mut y10 = vec![0u8; 4 * 4 * 2];
        let mut u10 = vec![0u8; 2 * 2 * 2];
        let mut v10 = vec![0u8; 2 * 2 * 2];
        let mut planes_10p = YuvFramePlanes {
            width: 4,
            height: 4,
            format: YuvFormat::Yuv420p10Le,
            color_space: TargetColorSpace::HdrPqBt2020,
            y: &mut y10,
            y_ls: 8,
            chroma: ChromaPlanes::Planar {
                u: &mut u10,
                u_ls: 4,
                v: &mut v10,
                v_ls: 4,
            },
        };
        blend_mono_rects(&mut planes_10p, &[glyph]);
        let blended_y10 = u16::from_le_bytes([y10[0], y10[1]]);
        assert_eq!(blended_y10, pq_y);

        // P010LE MSB-aligned PQ RGBA bitmap blend
        let mut y_p010 = vec![0u8; 4 * 4 * 2];
        let mut uv_p010 = vec![0u8; 2 * 2 * 4];
        let mut planes_p010 = YuvFramePlanes {
            width: 4,
            height: 4,
            format: YuvFormat::P010Le,
            color_space: TargetColorSpace::HdrPqBt2020,
            y: &mut y_p010,
            y_ls: 8,
            chroma: ChromaPlanes::SemiPlanar {
                uv: &mut uv_p010,
                uv_ls: 8,
            },
        };
        let white_rgba = [255u8, 255, 255, 255].repeat(4);
        let rect = RgbaBitmapRect {
            x: 0,
            y: 0,
            w: 2,
            h: 2,
            rgba: &white_rgba,
        };
        blend_rgba_rects(&mut planes_p010, 4, 4, &[rect]);
        let p010_raw = u16::from_le_bytes([y_p010[0], y_p010[1]]);
        assert_eq!(p010_raw & 0x3F, 0);
        assert_eq!(p010_raw >> 6, pq_y);
    }

    #[test]
    fn bilinear_bitmap_scaling_produces_smooth_intermediates_without_dark_halo() {
        // 2x1 bitmap: left pixel black opaque, right pixel white opaque, upscaled 2x to 4x2.
        let grad_rgba = [
            0u8, 0, 0, 255, // (0, 0): black
            255, 255, 255, 255, // (1, 0): white
        ];
        let rect = RgbaBitmapRect {
            x: 0,
            y: 0,
            w: 2,
            h: 1,
            rgba: &grad_rgba,
        };
        let sr = compute_scaled_rect(&rect, 2, 1, 4, 2).expect("scaled rect");
        assert!(!sr.is_unscaled);
        let p0 = sample_rect_rgba(&rect, &sr, 0, 0);
        let p1 = sample_rect_rgba(&rect, &sr, 1, 0);
        let p2 = sample_rect_rgba(&rect, &sr, 2, 0);
        let p3 = sample_rect_rgba(&rect, &sr, 3, 0);
        assert_eq!(p0, [0, 0, 0, 255]);
        assert_eq!(p3, [255, 255, 255, 255]);
        assert!(
            p1[0] > 40 && p1[0] < 90,
            "expected ~64 intermediate gray at dx=1, got {:?}",
            p1
        );
        assert!(
            p2[0] > 165 && p2[0] < 215,
            "expected ~191 intermediate gray at dx=2, got {:?}",
            p2
        );
        assert!(p0[0] < p1[0] && p1[0] < p2[0] && p2[0] < p3[0]);

        // Transparent-to-white edge: alpha-weighted bilinear must keep RGB=255 (no dark fringe!).
        let edge_rgba = [
            0u8, 0, 0, 0, // transparent black
            255, 255, 255, 255, // opaque white
        ];
        let edge_rect = RgbaBitmapRect {
            x: 0,
            y: 0,
            w: 2,
            h: 1,
            rgba: &edge_rgba,
        };
        let esr = compute_scaled_rect(&edge_rect, 2, 1, 4, 1).expect("edge scaled rect");
        let mid1 = sample_rect_rgba(&edge_rect, &esr, 1, 0);
        let mid2 = sample_rect_rgba(&edge_rect, &esr, 2, 0);
        assert_eq!((mid1[0], mid1[1], mid1[2]), (255, 255, 255));
        assert!(mid1[3] > 0 && mid1[3] < 128);
        assert_eq!((mid2[0], mid2[1], mid2[2]), (255, 255, 255));
        assert!(mid2[3] > 128 && mid2[3] < 255);
    }

    #[test]
    fn mono_glyph_2x2_chroma_averaging_preserves_odd_aligned_1px_outline_chroma() {
        // 1px vertical opaque red outline at odd x=3, spanning y=2..4.
        // Previous point-sampling `(dx & 1) == 0 && (dy & 1) == 0` dropped 100% of chroma!
        let bitmap = [255u8; 2];
        let glyph = AssGlyphRect {
            dst_x: 3,
            dst_y: 2,
            w: 1,
            h: 2,
            stride: 1,
            color_rgba: 0xFF00_0000, // opaque pure red (R=255, G=0, B=0, A=255-0)
            bitmap: &bitmap,
        };
        let (ry, ru, rv) = rgb_to_yuv_bt709(255, 0, 0);

        let mut y = vec![16u8; 8 * 8];
        let mut u = vec![128u8; 4 * 4];
        let mut v = vec![128u8; 4 * 4];
        let mut planes = YuvFramePlanes {
            width: 8,
            height: 8,
            format: YuvFormat::Yuv420p,
            color_space: TargetColorSpace::SdrBt709,
            y: &mut y,
            y_ls: 8,
            chroma: ChromaPlanes::Planar {
                u: &mut u,
                u_ls: 4,
                v: &mut v,
                v_ls: 4,
            },
        };
        blend_mono_rects(&mut planes, &[glyph]);

        // Luma at (3, 2) and (3, 3) must be red luma; neighbors untouched.
        assert_eq!(y[2 * 8 + 3], ry);
        assert_eq!(y[3 * 8 + 3], ry);
        assert_eq!(y[2 * 8 + 2], 16);

        // Chroma cell (cx=1, cy=1) covers (2..4, 2..4): 2 of 4 luma pixels are red -> ~50% blend.
        let expected_u = blend_sample(128, ru as u32, 128) as u8;
        let expected_v = blend_sample(128, rv as u32, 128) as u8;
        assert_eq!(u[1 * 4 + 1], expected_u, "odd-aligned outline U must be blended");
        assert_eq!(v[1 * 4 + 1], expected_v, "odd-aligned outline V must be blended");
        assert_ne!(u[1 * 4 + 1], 128);
        assert_ne!(v[1 * 4 + 1], 128);
        // Unrelated chroma cells stay untouched.
        assert_eq!(u[0], 128);
        assert_eq!(v[0], 128);
    }

    #[test]
    fn fixed_point_reciprocals_match_exact_division_and_single_pass_rgba_blends_all_formats() {
        // Exhaustively verify RECIP_1020_Q30 on key boundary and interior sums for all a_sum in 1..=1020.
        for a_sum in 1u32..=1020 {
            let half = a_sum >> 1;
            let recip = RECIP_1020_Q30[a_sum as usize] as u64;
            for c in [0u32, 1, 63, 127, 128, 191, 254, 255] {
                for delta in [-1i32, 0, 1] {
                    let sum_i = (c as i32) * (a_sum as i32) + delta * (half as i32);
                    if sum_i < 0 || sum_i > (255 * a_sum) as i32 {
                        continue;
                    }
                    let sum = sum_i as u32;
                    let got = ((((sum + half) as u64) * recip) >> 30).min(255) as u8;
                    let want = ((sum + half) / a_sum).min(255) as u8;
                    assert_eq!(
                        got, want,
                        "RECIP_1020_Q30 mismatch for a_sum={}, sum={}",
                        a_sum, sum
                    );
                }
            }
        }

        // Verify approx_recip_q23 across the full valid range [32_768..=16_711_680].
        for &a_num in &[
            32_768u32,
            32_769,
            65_535,
            65_536,
            131_071,
            262_144,
            1_048_575,
            4_194_304,
            8_388_607,
            16_711_680,
        ] {
            let (lz, x1_q23) = approx_recip_q23(a_num);
            for c in 0u32..=255 {
                let exact_num = c * a_num;
                assert_eq!(
                    apply_recip_q23_u8(exact_num, lz, x1_q23),
                    c as u8,
                    "uniform channel mismatch at a_num={}, c={}",
                    a_num,
                    c
                );
            }
            for step in 0u32..=32 {
                let num = (((255u64 * a_num as u64) * step as u64) / 32) as u32;
                let got = apply_recip_q23_u8(num, lz, x1_q23);
                let want = (((num as u64) + (a_num as u64 >> 1)) / (a_num as u64)).min(255) as u8;
                assert!(
                    got.abs_diff(want) <= 1,
                    "approx_recip_q23 drift > 1 at a_num={}, num={}: got={}, want={}",
                    a_num,
                    num,
                    got,
                    want
                );
            }
        }

        // Odd-aligned 1x2 red RGBA bitmap onto NV12: luma and 2x2 chroma blend in a single pass.
        let red_rgba = [255u8, 0, 0, 255, 255, 0, 0, 255];
        let odd_rect = RgbaBitmapRect {
            x: 3,
            y: 2,
            w: 1,
            h: 2,
            rgba: &red_rgba,
        };
        let (ry, ru, rv) = rgb_to_yuv_bt709(255, 0, 0);
        let mut y_nv12 = vec![16u8; 8 * 8];
        let mut uv_nv12 = vec![128u8; 4 * 8];
        let mut nv12 = YuvFramePlanes {
            width: 8,
            height: 8,
            format: YuvFormat::Nv12,
            color_space: TargetColorSpace::SdrBt709,
            y: &mut y_nv12,
            y_ls: 8,
            chroma: ChromaPlanes::SemiPlanar {
                uv: &mut uv_nv12,
                uv_ls: 8,
            },
        };
        blend_rgba_rects(&mut nv12, 8, 8, &[odd_rect]);
        assert_eq!(y_nv12[2 * 8 + 3], ry);
        assert_eq!(y_nv12[3 * 8 + 3], ry);
        assert_eq!(y_nv12[2 * 8 + 2], 16);
        assert_eq!(uv_nv12[1 * 8 + 1 * 2], blend_sample(128, ru as u32, 128) as u8);
        assert_eq!(uv_nv12[1 * 8 + 1 * 2 + 1], blend_sample(128, rv as u32, 128) as u8);

        // Scaled HLG 10-bit YUV420P10LE blend preserves HLG reference white calibration.
        let (hlg_y, hlg_u, hlg_v) =
            rgb_to_yuv10_hdr(255, 255, 255, TargetColorSpace::HdrHlgBt2020);
        let mut y10 = vec![0u8; 8 * 8 * 2];
        let mut u10 = vec![0u8; 4 * 4 * 2];
        let mut v10 = vec![0u8; 4 * 4 * 2];
        let mut hlg_planes = YuvFramePlanes {
            width: 8,
            height: 8,
            format: YuvFormat::Yuv420p10Le,
            color_space: TargetColorSpace::HdrHlgBt2020,
            y: &mut y10,
            y_ls: 16,
            chroma: ChromaPlanes::Planar {
                u: &mut u10,
                u_ls: 8,
                v: &mut v10,
                v_ls: 8,
            },
        };
        let white_2x2 = [255u8, 255, 255, 255].repeat(4);
        let scaled_rect = RgbaBitmapRect {
            x: 0,
            y: 0,
            w: 2,
            h: 2,
            rgba: &white_2x2,
        };
        blend_rgba_rects(&mut hlg_planes, 4, 4, &[scaled_rect]);
        assert_eq!(u16::from_le_bytes([y10[0], y10[1]]), hlg_y);
        assert_eq!(u16::from_le_bytes([u10[0], u10[1]]), hlg_u);
        assert_eq!(u16::from_le_bytes([v10[0], v10[1]]), hlg_v);
    }
}
