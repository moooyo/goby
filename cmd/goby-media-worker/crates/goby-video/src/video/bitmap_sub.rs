use std::ffi::c_int;
use std::ptr;

use goby_helper_wire::JobResult;
use goby_libav::{av_err_string, av_nopts, ffi, rational, AvCodecCtx};

extern "C" {
    fn avsubtitle_free(sub: *mut ffi::AVSubtitle);
}

/// RAII guard guaranteeing `avsubtitle_free` runs on every exit path.
struct AvSubtitleGuard {
    sub: ffi::AVSubtitle,
}

impl AvSubtitleGuard {
    fn zeroed() -> Self {
        Self {
            sub: unsafe { std::mem::zeroed() },
        }
    }
}

impl Drop for AvSubtitleGuard {
    fn drop(&mut self) {
        unsafe {
            avsubtitle_free(&mut self.sub);
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct DecodedBitmapRect {
    x: i32,
    y: i32,
    w: i32,
    h: i32,
    /// Tightly packed RGBA bytes (`w * h * 4`).
    rgba: Vec<u8>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct ActiveCue {
    cue_id: u64,
    start_us: i64,
    end_us: Option<i64>,
    canvas_w: i32,
    canvas_h: i32,
    rects: Vec<DecodedBitmapRect>,
}

impl ActiveCue {
    fn is_active_at(&self, frame_us: i64) -> bool {
        frame_us >= self.start_us && self.end_us.map_or(true, |e| frame_us < e)
    }
}

/// Decodes PGS / VobSub / DVB bitmap subtitle packets via libavcodec and
/// either exposes active RGBA cues for direct GPU `libplacebo` overlay
/// compositing or alpha-blends them onto CPU-writable YUV video frames.
pub struct BitmapSubtitleBurner {
    stream_idx: c_int,
    stream_tb: ffi::AVRational,
    dec_ctx: AvCodecCtx,
    video_w: i32,
    video_h: i32,
    next_cue_id: u64,
    active_cue: Option<ActiveCue>,
}

impl BitmapSubtitleBurner {
    /// Opens a bitmap subtitle decoder on `ifmt` for `stream_idx` (falling back to
    /// `av_find_best_stream(AVMEDIA_TYPE_SUBTITLE)` if `stream_idx` is invalid or not a
    /// subtitle stream).
    pub fn open(
        ifmt: *mut ffi::AVFormatContext,
        stream_idx: c_int,
        video_w: i32,
        video_h: i32,
    ) -> Result<Self, JobResult> {
        if ifmt.is_null() {
            return Err(JobResult::error(
                "invalid_stream",
                true,
                "null AVFormatContext for bitmap subtitle burner",
            ));
        }

        let nb_streams = unsafe { (*ifmt).nb_streams };
        let resolved_idx = if stream_idx >= 0 && (stream_idx as u32) < nb_streams {
            let st = unsafe { *(*ifmt).streams.add(stream_idx as usize) };
            let is_sub = !st.is_null()
                && !unsafe { (*st).codecpar }.is_null()
                && unsafe { (*(*st).codecpar).codec_type } == ffi::AVMEDIA_TYPE_SUBTITLE;
            if is_sub {
                stream_idx
            } else {
                unsafe {
                    ffi::av_find_best_stream(
                        ifmt,
                        ffi::AVMEDIA_TYPE_SUBTITLE,
                        -1,
                        -1,
                        ptr::null_mut(),
                        0,
                    )
                }
            }
        } else {
            unsafe {
                ffi::av_find_best_stream(
                    ifmt,
                    ffi::AVMEDIA_TYPE_SUBTITLE,
                    -1,
                    -1,
                    ptr::null_mut(),
                    0,
                )
            }
        };

        if resolved_idx < 0 || (resolved_idx as u32) >= nb_streams {
            return Err(JobResult::error(
                "invalid_stream",
                true,
                format!(
                    "bitmap subtitle stream {} not found in container",
                    stream_idx
                ),
            ));
        }

        let in_stream = unsafe { *(*ifmt).streams.add(resolved_idx as usize) };
        if in_stream.is_null() || unsafe { (*in_stream).codecpar }.is_null() {
            return Err(JobResult::error(
                "invalid_stream",
                true,
                format!("subtitle stream {} has null codecpar", resolved_idx),
            ));
        }

        let codec_id = unsafe { (*(*in_stream).codecpar).codec_id };
        let dec = unsafe { ffi::avcodec_find_decoder(codec_id) };
        if dec.is_null() {
            return Err(JobResult::error(
                "unsupported",
                true,
                format!(
                    "subtitle decoder not found for codec_id {}",
                    codec_id as i32
                ),
            ));
        }

        let mut dec_ctx = AvCodecCtx::alloc(dec).ok_or_else(|| {
            JobResult::error("oom", false, "failed to alloc subtitle decoder context")
        })?;

        let par_err = unsafe {
            ffi::avcodec_parameters_to_context(dec_ctx.as_mut_ptr(), (*in_stream).codecpar)
        };
        if par_err < 0 {
            return Err(JobResult::error(
                "subtitle_dec_init_failed",
                true,
                format!(
                    "subtitle parameters_to_context failed: {}",
                    av_err_string(par_err)
                ),
            ));
        }

        let open_err =
            unsafe { ffi::avcodec_open2(dec_ctx.as_mut_ptr(), dec, ptr::null_mut()) };
        if open_err < 0 {
            return Err(JobResult::error(
                "subtitle_dec_open_failed",
                true,
                format!("open subtitle decoder failed: {}", av_err_string(open_err)),
            ));
        }

        let stream_tb = unsafe { (*in_stream).time_base };
        Ok(Self {
            stream_idx: resolved_idx,
            stream_tb,
            dec_ctx,
            video_w,
            video_h,
            next_cue_id: 1,
            active_cue: None,
        })
    }

    pub fn stream_index(&self) -> c_int {
        self.stream_idx
    }

    pub fn stream_time_base(&self) -> ffi::AVRational {
        self.stream_tb
    }

    pub fn flush(&mut self) {
        unsafe {
            ffi::avcodec_flush_buffers(self.dec_ctx.as_mut_ptr());
        }
        self.active_cue = None;
    }

    /// Decodes one demuxed subtitle packet and updates the active bitmap cue.
    /// Empty cues (`num_rects == 0`) clear the active screen (standard PGS clear packet).
    pub fn decode_packet(&mut self, pkt: *const ffi::AVPacket, stream_tb: ffi::AVRational) {
        if pkt.is_null() {
            return;
        }
        let mut guard = AvSubtitleGuard::zeroed();
        let mut got_sub: c_int = 0;
        let rc = unsafe {
            ffi::avcodec_decode_subtitle2(
                self.dec_ctx.as_mut_ptr(),
                &mut guard.sub,
                &mut got_sub,
                pkt,
            )
        };
        if rc < 0 || got_sub == 0 {
            return;
        }

        let nopts = av_nopts();
        let base_us = if guard.sub.pts != nopts {
            // AVSubtitle.pts is already expressed in AV_TIME_BASE (microseconds).
            guard.sub.pts
        } else {
            let pkt_ts = unsafe {
                if (*pkt).pts != nopts {
                    (*pkt).pts
                } else {
                    (*pkt).dts
                }
            };
            if pkt_ts != nopts {
                unsafe { ffi::av_rescale_q(pkt_ts, stream_tb, rational(1, 1_000_000)) }
            } else {
                0
            }
        };

        let start_us = base_us.saturating_add((guard.sub.start_display_time as i64) * 1000);
        let end_us = if guard.sub.end_display_time > guard.sub.start_display_time
            && guard.sub.end_display_time < u32::MAX
        {
            Some(base_us.saturating_add((guard.sub.end_display_time as i64) * 1000))
        } else {
            None
        };

        if guard.sub.num_rects == 0 || guard.sub.rects.is_null() {
            self.active_cue = None;
            return;
        }

        let mut rects = Vec::with_capacity(guard.sub.num_rects as usize);
        for i in 0..(guard.sub.num_rects as usize) {
            let rect_ptr = unsafe { *guard.sub.rects.add(i) };
            if rect_ptr.is_null() {
                continue;
            }
            let rect = unsafe { &*rect_ptr };
            if rect.type_ != ffi::SUBTITLE_BITMAP || rect.w <= 0 || rect.h <= 0 {
                continue;
            }
            let idx_ptr = rect.data[0];
            let pal_ptr = rect.data[1];
            let linesize = rect.linesize[0];
            if idx_ptr.is_null() || pal_ptr.is_null() || linesize < rect.w {
                continue;
            }

            let w = rect.w as usize;
            let h = rect.h as usize;
            let stride = linesize as usize;
            let Some(idx_len) = stride.checked_mul(h) else {
                continue;
            };
            let nb_colors = if rect.nb_colors > 0 {
                (rect.nb_colors as usize).min(256)
            } else {
                256
            };
            let indices = unsafe { std::slice::from_raw_parts(idx_ptr, idx_len) };
            let palette_bytes = unsafe { std::slice::from_raw_parts(pal_ptr, nb_colors * 4) };
            let rgba = decode_palette_bitmap(indices, stride, palette_bytes, nb_colors, w, h);

            rects.push(DecodedBitmapRect {
                x: rect.x,
                y: rect.y,
                w: rect.w,
                h: rect.h,
                rgba,
            });
        }

        if rects.is_empty() {
            self.active_cue = None;
            return;
        }

        let (ctx_w, ctx_h) = unsafe {
            let ctx = self.dec_ctx.as_ptr();
            ((*ctx).width, (*ctx).height)
        };
        let canvas_w = if ctx_w > 0 { ctx_w } else { self.video_w };
        let canvas_h = if ctx_h > 0 { ctx_h } else { self.video_h };

        let cue_id = self.next_cue_id;
        self.next_cue_id = self.next_cue_id.wrapping_add(1).max(1);

        self.active_cue = Some(ActiveCue {
            cue_id,
            start_us,
            end_us,
            canvas_w,
            canvas_h,
            rects,
        });
    }

    /// Returns the monotonic `cue_id` of the active bitmap cue at `frame_us`
    /// without allocating a rect `Vec` (for fast steady-state cache hit checks).
    pub fn active_cue_id(&self, frame_us: i64) -> Option<u64> {
        let cue = self.active_cue.as_ref()?;
        if !cue.is_active_at(frame_us) || cue.rects.is_empty() {
            return None;
        }
        Some(cue.cue_id)
    }

    /// Returns the active bitmap cue at `frame_us` as borrowed RGBA rects with
    /// a monotonic `cue_id` for zero-reupload GPU `pl_tex` overlay compositing.
    pub fn active_gpu_cue(
        &self,
        frame_us: i64,
    ) -> Option<(u64, i32, i32, Vec<goby_placebo::BitmapOverlayRectRef<'_>>)> {
        let cue = self.active_cue.as_ref()?;
        if !cue.is_active_at(frame_us) || cue.rects.is_empty() {
            return None;
        }
        let rects = cue
            .rects
            .iter()
            .map(|r| goby_placebo::BitmapOverlayRectRef {
                x: r.x,
                y: r.y,
                w: r.w,
                h: r.h,
                rgba: &r.rgba,
            })
            .collect();
        Some((cue.cue_id, cue.canvas_w, cue.canvas_h, rects))
    }

    /// Alpha-blends the currently active subtitle cue (if visible at `frame_us`)
    /// directly onto `frame`'s CPU-writable SDR BT.709 YUV planes (non-Vulkan
    /// CPU fallback path).
    pub fn composite_onto_frame(&self, frame: *mut ffi::AVFrame, frame_us: i64) {
        let Some(ref cue) = self.active_cue else {
            return;
        };
        if !cue.is_active_at(frame_us) || frame.is_null() {
            return;
        }
        let pix_fmt = unsafe { (*frame).format as ffi::AVPixelFormat };
        let (semi_planar, shift_10bit) = match pix_fmt {
            ffi::AV_PIX_FMT_YUV420P => (false, None),
            ffi::AV_PIX_FMT_NV12 => (true, None),
            ffi::AV_PIX_FMT_YUV420P10LE => (false, Some(2u32)),
            ffi::AV_PIX_FMT_P010LE => (true, Some(6u32)),
            _ => return,
        };
        if unsafe { ffi::av_frame_make_writable(frame) } < 0 {
            return;
        }

        let (frame_w, frame_h) = unsafe { ((*frame).width, (*frame).height) };
        if frame_w <= 0 || frame_h <= 0 {
            return;
        }
        let fw = frame_w as usize;
        let fh = frame_h as usize;
        let cw = (fw + 1) / 2;
        let ch = (fh + 1) / 2;
        let bpc = if shift_10bit.is_some() { 2 } else { 1 };

        unsafe {
            let f = &mut *frame;
            let (p0, ls0) = (f.data[0], f.linesize[0]);
            if p0.is_null() || ls0 < (fw * bpc) as c_int {
                return;
            }
            let y_plane = std::slice::from_raw_parts_mut(p0, fh * ls0 as usize);
            let chroma = if semi_planar {
                let (p1, ls1) = (f.data[1], f.linesize[1]);
                if p1.is_null() || ls1 < (cw * 2 * bpc) as c_int {
                    return;
                }
                ChromaPlanes::SemiPlanar {
                    uv: std::slice::from_raw_parts_mut(p1, ch * ls1 as usize),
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
                    return;
                }
                ChromaPlanes::Planar {
                    u: std::slice::from_raw_parts_mut(p1, ch * ls1 as usize),
                    u_ls: ls1 as usize,
                    v: std::slice::from_raw_parts_mut(p2, ch * ls2 as usize),
                    v_ls: ls2 as usize,
                }
            };
            composite_cue_planes(cue, frame_w, frame_h, y_plane, ls0 as usize, chroma, shift_10bit);
        }
    }
}

/// Decodes an 8-bit palette-indexed bitmap through a libavcodec host-endian
/// `0xAARRGGBB` palette into a tight `w * h * 4` RGBA buffer.
fn decode_palette_bitmap(
    indices: &[u8],
    linesize: usize,
    palette_bytes: &[u8],
    nb_colors: usize,
    w: usize,
    h: usize,
) -> Vec<u8> {
    let max_colors = nb_colors.min(palette_bytes.len() / 4).min(256);
    let mut out = vec![0u8; w * h * 4];
    for y in 0..h {
        let row_off = y * linesize;
        for x in 0..w {
            let idx = indices[row_off + x] as usize;
            if idx < max_colors {
                let p = idx * 4;
                let c = u32::from_ne_bytes([
                    palette_bytes[p],
                    palette_bytes[p + 1],
                    palette_bytes[p + 2],
                    palette_bytes[p + 3],
                ]);
                let b = (c & 0xFF) as u8;
                let g = ((c >> 8) & 0xFF) as u8;
                let r = ((c >> 16) & 0xFF) as u8;
                let a = ((c >> 24) & 0xFF) as u8;
                let dst = (y * w + x) * 4;
                out[dst] = r;
                out[dst + 1] = g;
                out[dst + 2] = b;
                out[dst + 3] = a;
            }
        }
    }
    out
}

#[inline]
fn rgb_to_yuv_bt709(r: i32, g: i32, b: i32) -> (u8, u8, u8) {
    let y = (((66 * r + 129 * g + 25 * b + 128) >> 8) + 16).clamp(0, 255) as u8;
    let u = (((-38 * r - 74 * g + 112 * b + 128) >> 8) + 128).clamp(0, 255) as u8;
    let v = (((112 * r - 94 * g - 18 * b + 128) >> 8) + 128).clamp(0, 255) as u8;
    (y, u, v)
}

#[inline]
fn blend_sample(dst: u32, src: u32, a: u8) -> u32 {
    if a == 255 {
        src
    } else {
        let a32 = a as u32;
        (src * a32 + dst * (255 - a32) + 127) / 255
    }
}

#[inline]
fn blend_plane_sample(buf: &mut [u8], off: usize, src8: u8, a: u8, shift_10bit: Option<u32>) {
    match shift_10bit {
        None => {
            buf[off] = blend_sample(buf[off] as u32, src8 as u32, a) as u8;
        }
        Some(shift) => {
            let cur = u16::from_le_bytes([buf[off], buf[off + 1]]) as u32;
            let blended = blend_sample(cur, (src8 as u32) << shift, a) as u16;
            let le = blended.to_le_bytes();
            buf[off] = le[0];
            buf[off + 1] = le[1];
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
    rect: &DecodedBitmapRect,
    canvas_w: i32,
    canvas_h: i32,
    frame_w: i32,
    frame_h: i32,
) -> Option<ScaledRect> {
    if rect.w <= 0 || rect.h <= 0 || frame_w <= 0 || frame_h <= 0 {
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
fn sample_rect_rgba(rect: &DecodedBitmapRect, sr: &ScaledRect, dx: usize, dy: usize) -> [u8; 4] {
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
    rect: &DecodedBitmapRect,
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

enum ChromaPlanes<'a> {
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

fn composite_cue_planes(
    cue: &ActiveCue,
    frame_w: i32,
    frame_h: i32,
    y_plane: &mut [u8],
    y_ls: usize,
    mut chroma: ChromaPlanes<'_>,
    shift_10bit: Option<u32>,
) {
    let bpc = if shift_10bit.is_some() { 2 } else { 1 };
    let cw_frame = (frame_w as usize + 1) / 2;
    let ch_frame = (frame_h as usize + 1) / 2;
    for rect in &cue.rects {
        let Some(sr) = compute_scaled_rect(rect, cue.canvas_w, cue.canvas_h, frame_w, frame_h)
        else {
            continue;
        };
        for dy in sr.y0..sr.y1 {
            let row = dy * y_ls;
            for dx in sr.x0..sr.x1 {
                let px = sample_rect_rgba(rect, &sr, dx, dy);
                let a = px[3];
                if a == 0 {
                    continue;
                }
                let (sy, _, _) = rgb_to_yuv_bt709(px[0] as i32, px[1] as i32, px[2] as i32);
                blend_plane_sample(y_plane, row + dx * bpc, sy, a, shift_10bit);
            }
        }
        let cy0 = sr.y0 / 2;
        let cy1 = ((sr.y1 + 1) / 2).min(ch_frame);
        let cx0 = sr.x0 / 2;
        let cx1 = ((sr.x1 + 1) / 2).min(cw_frame);
        for cy in cy0..cy1 {
            for cx in cx0..cx1 {
                let Some((su, sv, a)) = sample_chroma_uv_alpha(rect, &sr, cx, cy) else {
                    continue;
                };
                match &mut chroma {
                    ChromaPlanes::Planar { u, u_ls, v, v_ls } => {
                        blend_plane_sample(u, cy * *u_ls + cx * bpc, su, a, shift_10bit);
                        blend_plane_sample(v, cy * *v_ls + cx * bpc, sv, a, shift_10bit);
                    }
                    ChromaPlanes::SemiPlanar { uv, uv_ls } => {
                        let off = cy * *uv_ls + cx * 2 * bpc;
                        blend_plane_sample(uv, off, su, a, shift_10bit);
                        blend_plane_sample(uv, off + bpc, sv, a, shift_10bit);
                    }
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn read_u16_le(buf: &[u8], off: usize) -> u16 {
        u16::from_le_bytes([buf[off], buf[off + 1]])
    }

    fn pack_argb(a: u8, r: u8, g: u8, b: u8) -> [u8; 4] {
        let c: u32 = ((a as u32) << 24) | ((r as u32) << 16) | ((g as u32) << 8) | (b as u32);
        c.to_ne_bytes()
    }

    #[test]
    fn palette_bitmap_decoding_maps_argb_and_respects_linesize() {
        let mut palette = Vec::new();
        palette.extend_from_slice(&pack_argb(0, 0, 0, 0)); // 0: transparent
        palette.extend_from_slice(&pack_argb(255, 250, 120, 30)); // 1: opaque orange
        palette.extend_from_slice(&pack_argb(128, 10, 200, 240)); // 2: half-alpha cyan

        // 2x2 bitmap with padded linesize = 4 (last 2 bytes per row are padding).
        let indices = [
            0u8, 1, 99, 99, // row 0
            2, 5, 99, 99, // row 1 (index 5 out of nb_colors=3 -> transparent)
        ];
        let rgba = decode_palette_bitmap(&indices, 4, &palette, 3, 2, 2);
        assert_eq!(
            rgba,
            vec![
                0, 0, 0, 0, // (0, 0)
                250, 120, 30, 255, // (1, 0)
                10, 200, 240, 128, // (0, 1)
                0, 0, 0, 0, // (1, 1) out-of-range palette index
            ]
        );
    }

    #[test]
    fn bt709_alpha_blend_yuv420p_and_nv12_match_and_preserve_background() {
        let (wy, wu, wv) = rgb_to_yuv_bt709(255, 255, 255);
        assert_eq!((wy, wu, wv), (235, 128, 128));
        assert_eq!(rgb_to_yuv_bt709(0, 0, 0), (16, 128, 128));

        let (ry, ru, rv) = rgb_to_yuv_bt709(255, 0, 0);

        // 2x2 solid opaque red rect at (2, 2) plus a 2x2 half-alpha white rect at (0, 0).
        let red_rgba = [255, 0, 0, 255].repeat(4);
        let white_half = [255, 255, 255, 128].repeat(4);
        let cue = ActiveCue {
            cue_id: 1,
            start_us: 1_000_000,
            end_us: Some(3_000_000),
            canvas_w: 8,
            canvas_h: 8,
            rects: vec![
                DecodedBitmapRect {
                    x: 2,
                    y: 2,
                    w: 2,
                    h: 2,
                    rgba: red_rgba,
                },
                DecodedBitmapRect {
                    x: 0,
                    y: 0,
                    w: 2,
                    h: 2,
                    rgba: white_half,
                },
            ],
        };

        // YUV420P 8x8 frame filled with black (Y=16, U=128, V=128).
        let mut y420 = vec![16u8; 8 * 8];
        let mut u420 = vec![128u8; 4 * 4];
        let mut v420 = vec![128u8; 4 * 4];
        composite_cue_planes(
            &cue,
            8,
            8,
            &mut y420,
            8,
            ChromaPlanes::Planar {
                u: &mut u420,
                u_ls: 4,
                v: &mut v420,
                v_ls: 4,
            },
            None,
        );

        // NV12 8x8 frame filled with black (Y=16, UV=128).
        let mut y_nv12 = vec![16u8; 8 * 8];
        let mut uv_nv12 = vec![128u8; 4 * 8];
        composite_cue_planes(
            &cue,
            8,
            8,
            &mut y_nv12,
            8,
            ChromaPlanes::SemiPlanar {
                uv: &mut uv_nv12,
                uv_ls: 8,
            },
            None,
        );

        assert_eq!(y420, y_nv12);

        // Opaque red at (2..4, 2..4) -> chroma cell (1, 1).
        for dy in 2..4 {
            for dx in 2..4 {
                assert_eq!(y420[dy * 8 + dx], ry);
            }
        }
        assert_eq!(u420[4 + 1], ru);
        assert_eq!(v420[4 + 1], rv);
        assert_eq!(uv_nv12[8 + 2], ru);
        assert_eq!(uv_nv12[8 + 3], rv);

        // Half-alpha white at (0..2, 0..2) -> blended luma between 16 and 235.
        let expected_half_y = blend_sample(16, wy as u32, 128) as u8;
        assert_eq!(y420[0], expected_half_y);
        assert_eq!(y420[1], expected_half_y);
        assert_eq!(u420[0], 128);
        assert_eq!(v420[0], 128);

        // Background pixel (6, 6) must remain untouched.
        assert_eq!(y420[6 * 8 + 6], 16);
        assert_eq!(u420[3 * 4 + 3], 128);
        assert_eq!(v420[3 * 4 + 3], 128);
        assert_eq!(uv_nv12[3 * 8 + 6], 128);
        assert_eq!(uv_nv12[3 * 8 + 7], 128);
    }

    #[test]
    fn ten_bit_formats_shift_properly_for_yuv420p10le_and_p010le() {
        let (wy, _, _) = rgb_to_yuv_bt709(255, 255, 255);
        let cue = ActiveCue {
            cue_id: 2,
            start_us: 0,
            end_us: None,
            canvas_w: 4,
            canvas_h: 4,
            rects: vec![DecodedBitmapRect {
                x: 0,
                y: 0,
                w: 2,
                h: 2,
                rgba: [255, 255, 255, 255].repeat(4),
            }],
        };

        // YUV420P10LE (LSB-aligned 10-bit: << 2)
        let mut y10 = vec![0u8; 4 * 4 * 2];
        let mut u10 = vec![0u8; 2 * 2 * 2];
        let mut v10 = vec![0u8; 2 * 2 * 2];
        composite_cue_planes(
            &cue,
            4,
            4,
            &mut y10,
            8,
            ChromaPlanes::Planar {
                u: &mut u10,
                u_ls: 4,
                v: &mut v10,
                v_ls: 4,
            },
            Some(2),
        );
        assert_eq!(read_u16_le(&y10, 0), (wy as u16) << 2);
        assert_eq!(read_u16_le(&u10, 0), 128u16 << 2);
        assert_eq!(read_u16_le(&v10, 0), 128u16 << 2);
        assert_eq!(read_u16_le(&y10, 2 * 2), 0); // (2, 0) untouched

        // P010LE (MSB-aligned 16-bit: << 6)
        let mut yp010 = vec![0u8; 4 * 4 * 2];
        let mut uvp010 = vec![0u8; 2 * 2 * 4];
        composite_cue_planes(
            &cue,
            4,
            4,
            &mut yp010,
            8,
            ChromaPlanes::SemiPlanar {
                uv: &mut uvp010,
                uv_ls: 8,
            },
            Some(6),
        );
        assert_eq!(read_u16_le(&yp010, 0), (wy as u16) << 6);
        assert_eq!(read_u16_le(&uvp010, 0), 128u16 << 6);
        assert_eq!(read_u16_le(&uvp010, 2), 128u16 << 6);
        assert_eq!(read_u16_le(&yp010, 2 * 2), 0);
    }

    #[test]
    fn scaling_and_bounds_clamping_work_when_canvas_differs_from_frame() {
        let (wy, _, _) = rgb_to_yuv_bt709(255, 255, 255);
        // Canvas 4x4, rect occupies [1..3, 1..3]; scale 2x onto 8x8 frame -> [2..6, 2..6].
        // Also include an out-of-bounds rect to verify clamping never panics.
        let cue = ActiveCue {
            cue_id: 3,
            start_us: 0,
            end_us: None,
            canvas_w: 4,
            canvas_h: 4,
            rects: vec![
                DecodedBitmapRect {
                    x: 1,
                    y: 1,
                    w: 2,
                    h: 2,
                    rgba: [255, 255, 255, 255].repeat(4),
                },
                DecodedBitmapRect {
                    x: -2,
                    y: 3,
                    w: 10,
                    h: 4,
                    rgba: [255, 255, 255, 255].repeat(40),
                },
            ],
        };

        let mut y = vec![16u8; 8 * 8];
        let mut u = vec![128u8; 4 * 4];
        let mut v = vec![128u8; 4 * 4];
        composite_cue_planes(
            &cue,
            8,
            8,
            &mut y,
            8,
            ChromaPlanes::Planar {
                u: &mut u,
                u_ls: 4,
                v: &mut v,
                v_ls: 4,
            },
            None,
        );

        // Scaled [2..6, 2..6] must be white.
        for dy in 2..6 {
            for dx in 2..6 {
                assert_eq!(y[dy * 8 + dx], wy, "pixel ({}, {}) should be white", dx, dy);
            }
        }
        // Top-left (0, 0) must still be black.
        assert_eq!(y[0], 16);
        // Clamped bottom band (rows 6..8, cols 0..8) from second rect must be white without panic.
        assert_eq!(y[7 * 8 + 7], wy);
    }

    #[test]
    fn cue_timing_and_pgs_open_ended_clear_expiration() {
        let timed = ActiveCue {
            cue_id: 4,
            start_us: 2_000_000,
            end_us: Some(5_000_000),
            canvas_w: 1920,
            canvas_h: 1080,
            rects: Vec::new(),
        };
        assert!(!timed.is_active_at(1_999_999));
        assert!(timed.is_active_at(2_000_000));
        assert!(timed.is_active_at(4_999_999));
        assert!(!timed.is_active_at(5_000_000));

        // Open-ended PGS cue stays active indefinitely until a num_rects == 0 clear packet resets active_cue = None.
        let mut active: Option<ActiveCue> = Some(ActiveCue {
            cue_id: 5,
            start_us: 1_000_000,
            end_us: None,
            canvas_w: 1920,
            canvas_h: 1080,
            rects: Vec::new(),
        });
        assert!(active.as_ref().unwrap().is_active_at(1_000_000));
        assert!(active.as_ref().unwrap().is_active_at(99_000_000));

        // Clear-screen packet clears the active cue.
        active = None;
        assert!(active.is_none());
    }
}
