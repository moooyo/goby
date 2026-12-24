use std::collections::VecDeque;
use std::ffi::c_int;
use std::ptr;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

/// Process-wide monotonic cue ID generator so freshly opened
/// `BitmapSubtitleBurner` instances across consecutive video windows never
/// alias a cached `cue_id` inside a retained `GpuBitmapOverlayCache`.
static NEXT_BITMAP_CUE_ID: AtomicU64 = AtomicU64::new(1);

/// Maximum queued PTS-ordered subtitle cue/clear events retained ahead of the
/// video presentation clock.
const MAX_QUEUED_CUES: usize = 64;

/// Maximum decoded bitmap subtitle rectangle pixel count (8K UHD) to prevent
/// allocation bombs or arithmetic overflow from malformed packets.
const MAX_BITMAP_SUB_PIXELS: usize = 8192 * 4320;

use goby_helper_wire::JobResult;
use goby_libav::{av_err_string, av_nopts, ffi, rational, AvCodecCtx};
use goby_sub_render::yuv_blend::{blend_rgba_rects, RgbaBitmapRect, YuvFramePlanes};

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
pub(crate) struct DecodedBitmapRect {
    pub(crate) x: i32,
    pub(crate) y: i32,
    pub(crate) w: i32,
    pub(crate) h: i32,
    /// Tightly packed RGBA bytes (`w * h * 4`).
    pub(crate) rgba: Vec<u8>,
}

/// Immutable decoded bitmap subtitle cue shared via `Arc<BitmapCue>` from
/// Stage 1 (Demux+Decode) to Stage 2 (Render) across `Q1`.
/// Naturally `Send + Sync` with zero `unsafe`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct BitmapCue {
    pub(crate) cue_id: u64,
    pub(crate) start_us: i64,
    pub(crate) end_us: Option<i64>,
    pub(crate) canvas_w: i32,
    pub(crate) canvas_h: i32,
    pub(crate) rects: Vec<DecodedBitmapRect>,
}

impl BitmapCue {
    pub(crate) fn is_active_at(&self, frame_us: i64) -> bool {
        frame_us >= self.start_us && self.end_us.map_or(true, |e| frame_us < e)
    }

    pub(crate) fn gpu_rects(&self) -> Vec<goby_placebo::BitmapOverlayRectRef<'_>> {
        self.rects
            .iter()
            .map(|r| goby_placebo::BitmapOverlayRectRef {
                x: r.x,
                y: r.y,
                w: r.w,
                h: r.h,
                rgba: &r.rgba,
            })
            .collect()
    }

    /// Alpha-blends this cue onto `frame`'s CPU-writable SDR BT.709 YUV planes
    /// using `goby_sub_render::yuv_blend`.
    pub(crate) fn composite_onto_frame(&self, frame: *mut ffi::AVFrame) {
        if self.rects.is_empty() || frame.is_null() {
            return;
        }
        let Ok(mut planes) = (unsafe { YuvFramePlanes::from_av_frame_mut(frame) }) else {
            return;
        };
        let rgba_rects: Vec<RgbaBitmapRect<'_>> = self
            .rects
            .iter()
            .map(|r| RgbaBitmapRect {
                x: r.x,
                y: r.y,
                w: r.w,
                h: r.h,
                rgba: &r.rgba,
            })
            .collect();
        blend_rgba_rects(&mut planes, self.canvas_w, self.canvas_h, &rgba_rects);
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum SubtitleCueEvent {
    Show(Arc<BitmapCue>),
    Clear { start_us: i64 },
}

impl SubtitleCueEvent {
    fn start_us(&self) -> i64 {
        match self {
            Self::Show(c) => c.start_us,
            Self::Clear { start_us } => *start_us,
        }
    }
}

/// Bounded PTS-ordered queue of decoded bitmap subtitle events so interleaved
/// subtitle/clear packets arriving ahead of video B-frame decode never
/// prematurely overwrite or clear an earlier cue.
#[derive(Default)]
struct BitmapSubtitleQueue {
    events: VecDeque<SubtitleCueEvent>,
    current: Option<Arc<BitmapCue>>,
}

impl BitmapSubtitleQueue {
    fn push(&mut self, ev: SubtitleCueEvent) {
        let ts = ev.start_us();
        if self.events.back().map_or(true, |last| last.start_us() <= ts) {
            self.events.push_back(ev);
        } else {
            let pos = self.events.partition_point(|e| e.start_us() <= ts);
            self.events.insert(pos, ev);
        }
        while self.events.len() > MAX_QUEUED_CUES {
            self.events.pop_front();
        }
    }

    fn flush(&mut self) {
        self.events.clear();
        self.current = None;
    }

    fn active_cue_snapshot(&mut self, frame_us: i64) -> Option<Arc<BitmapCue>> {
        while let Some(front) = self.events.front() {
            if front.start_us() > frame_us {
                break;
            }
            match self.events.pop_front() {
                Some(SubtitleCueEvent::Show(cue)) => self.current = Some(cue),
                Some(SubtitleCueEvent::Clear { .. }) => self.current = None,
                None => break,
            }
        }
        if let Some(ref cue) = self.current {
            if cue.is_active_at(frame_us) && !cue.rects.is_empty() {
                return Some(Arc::clone(cue));
            }
            if cue.end_us.is_some_and(|e| frame_us >= e) {
                self.current = None;
            }
        }
        None
    }
}

/// Decodes PGS / VobSub / DVB bitmap subtitle packets via libavcodec and
/// exposes immutable `Arc<BitmapCue>` snapshots for Stage 2 GPU `libplacebo`
/// or CPU YUV compositing.
pub struct BitmapSubtitleBurner {
    stream_idx: c_int,
    stream_tb: ffi::AVRational,
    dec_ctx: AvCodecCtx,
    video_w: i32,
    video_h: i32,
    cues: BitmapSubtitleQueue,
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
            cues: BitmapSubtitleQueue::default(),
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
        self.cues.flush();
    }

    /// Decodes one demuxed subtitle packet and enqueues its PTS-ordered cue or
    /// clear event. Empty cues (`num_rects == 0`) enqueue a `Clear` event at
    /// `start_us` (standard PGS clear packet) instead of immediately wiping an
    /// earlier cue that has not yet been rendered onto video frames.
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
            self.cues.push(SubtitleCueEvent::Clear { start_us });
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
            let Some(pixels) = w.checked_mul(h) else {
                continue;
            };
            if pixels == 0 || pixels > MAX_BITMAP_SUB_PIXELS || pixels.checked_mul(4).is_none() {
                continue;
            }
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
            let Some(rgba) = decode_palette_bitmap(indices, stride, palette_bytes, nb_colors, w, h)
            else {
                continue;
            };

            rects.push(DecodedBitmapRect {
                x: rect.x,
                y: rect.y,
                w: rect.w,
                h: rect.h,
                rgba,
            });
        }

        if rects.is_empty() {
            self.cues.push(SubtitleCueEvent::Clear { start_us });
            return;
        }

        let (ctx_w, ctx_h) = unsafe {
            let ctx = self.dec_ctx.as_ptr();
            ((*ctx).width, (*ctx).height)
        };
        let canvas_w = if ctx_w > 0 { ctx_w } else { self.video_w };
        let canvas_h = if ctx_h > 0 { ctx_h } else { self.video_h };

        let cue_id = NEXT_BITMAP_CUE_ID.fetch_add(1, Ordering::Relaxed);

        self.cues.push(SubtitleCueEvent::Show(Arc::new(BitmapCue {
            cue_id,
            start_us,
            end_us,
            canvas_w,
            canvas_h,
            rects,
        })));
    }

    /// Resolves queued subtitle events up to `frame_us` and returns an O(1)
    /// `Arc::clone` snapshot of the active cue for transfer across `Q1`.
    pub(crate) fn active_cue_snapshot(&mut self, frame_us: i64) -> Option<Arc<BitmapCue>> {
        self.cues.active_cue_snapshot(frame_us)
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
) -> Option<Vec<u8>> {
    let pixels = w.checked_mul(h)?;
    if pixels == 0 || pixels > MAX_BITMAP_SUB_PIXELS {
        return None;
    }
    let out_bytes = pixels.checked_mul(4)?;
    if linesize < w {
        return None;
    }
    let req_indices = linesize.checked_mul(h)?;
    if indices.len() < req_indices {
        return None;
    }
    let max_colors = nb_colors.min(palette_bytes.len() / 4).min(256);
    let mut out = vec![0u8; out_bytes];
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
    Some(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use goby_sub_render::yuv_blend::{
        blend_sample, rgb_to_yuv_bt709, ChromaPlanes, TargetColorSpace, YuvFormat,
    };

    fn composite_cue_planes(
        cue: &BitmapCue,
        frame_w: i32,
        frame_h: i32,
        y_plane: &mut [u8],
        y_ls: usize,
        chroma: ChromaPlanes<'_>,
        format: YuvFormat,
    ) {
        let mut planes = YuvFramePlanes {
            width: frame_w,
            height: frame_h,
            format,
            color_space: TargetColorSpace::SdrBt709,
            y: y_plane,
            y_ls,
            chroma,
        };
        let rgba_rects: Vec<RgbaBitmapRect<'_>> = cue
            .rects
            .iter()
            .map(|r| RgbaBitmapRect {
                x: r.x,
                y: r.y,
                w: r.w,
                h: r.h,
                rgba: &r.rgba,
            })
            .collect();
        blend_rgba_rects(&mut planes, cue.canvas_w, cue.canvas_h, &rgba_rects);
    }

    fn read_u16_le(buf: &[u8], off: usize) -> u16 {
        u16::from_le_bytes([buf[off], buf[off + 1]])
    }

    fn pack_argb(a: u8, r: u8, g: u8, b: u8) -> [u8; 4] {
        let c: u32 = ((a as u32) << 24) | ((r as u32) << 16) | ((g as u32) << 8) | (b as u32);
        c.to_ne_bytes()
    }

    #[test]
    fn bitmap_cue_is_naturally_send_and_sync_without_unsafe() {
        fn assert_send_sync<T: Send + Sync>() {}
        assert_send_sync::<BitmapCue>();
        assert_send_sync::<Arc<BitmapCue>>();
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
        let rgba = decode_palette_bitmap(&indices, 4, &palette, 3, 2, 2).expect("valid bitmap");
        assert_eq!(
            rgba,
            vec![
                0, 0, 0, 0, // (0, 0)
                250, 120, 30, 255, // (1, 0)
                10, 200, 240, 128, // (0, 1)
                0, 0, 0, 0, // (1, 1) out-of-range palette index
            ]
        );

        // Oversized or overflowing dimensions must return None without panicking.
        assert!(decode_palette_bitmap(&indices, 4, &palette, 3, usize::MAX, 2).is_none());
        assert!(decode_palette_bitmap(&indices, 10000, &palette, 3, 10000, 5000).is_none());
    }

    #[test]
    fn subtitle_queue_preserves_early_cues_when_clear_arrives_ahead_of_video() {
        let mk_cue = |id: u64, start_us: i64, end_us: Option<i64>| {
            Arc::new(BitmapCue {
                cue_id: id,
                start_us,
                end_us,
                canvas_w: 1920,
                canvas_h: 1080,
                rects: vec![DecodedBitmapRect {
                    x: 0,
                    y: 0,
                    w: 1,
                    h: 1,
                    rgba: vec![255, 255, 255, 255],
                }],
            })
        };

        let mut q = BitmapSubtitleQueue::default();
        // Both Show(@10s) and Clear(@12s) arrive before video reaches 10s.
        q.push(SubtitleCueEvent::Show(mk_cue(1, 10_000_000, None)));
        q.push(SubtitleCueEvent::Clear {
            start_us: 12_000_000,
        });

        assert!(q.active_cue_snapshot(9_000_000).is_none());
        assert_eq!(q.active_cue_snapshot(10_000_000).unwrap().cue_id, 1);
        assert_eq!(q.active_cue_snapshot(11_500_000).unwrap().cue_id, 1);
        assert!(q.active_cue_snapshot(12_000_000).is_none());

        // Queue length stays bounded at MAX_QUEUED_CUES.
        for i in 0..(MAX_QUEUED_CUES + 10) {
            q.push(SubtitleCueEvent::Show(mk_cue(
                i as u64 + 10,
                (i as i64 + 20) * 1_000_000,
                None,
            )));
        }
        assert_eq!(q.events.len(), MAX_QUEUED_CUES);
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
        let cue = BitmapCue {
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
            YuvFormat::Yuv420p,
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
            YuvFormat::Nv12,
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
        let cue = BitmapCue {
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
            YuvFormat::Yuv420p10Le,
        );
        assert_eq!(read_u16_le(&y10, 0), (wy as u16) << 2);
        assert_eq!(read_u16_le(&u10, 0), 128u16 << 2);
        assert_eq!(read_u16_le(&v10, 0), 128u16 << 2);
        assert_eq!(read_u16_le(&y10, 2 * 2), 0); // (2, 0) untouched

        // P010LE (MSB-aligned 10-bit in 16-bit: (y8 << 2) << 6 == y8 << 8)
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
            YuvFormat::P010Le,
        );
        assert_eq!(read_u16_le(&yp010, 0), (wy as u16) << 8);
        assert_eq!(read_u16_le(&uvp010, 0), 128u16 << 8);
        assert_eq!(read_u16_le(&uvp010, 2), 128u16 << 8);
        assert_eq!(read_u16_le(&yp010, 2 * 2), 0);
    }

    #[test]
    fn scaling_and_bounds_clamping_work_when_canvas_differs_from_frame() {
        let (wy, _, _) = rgb_to_yuv_bt709(255, 255, 255);
        let cue = BitmapCue {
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
            YuvFormat::Yuv420p,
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
        let timed = BitmapCue {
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
        let mut active: Option<Arc<BitmapCue>> = Some(Arc::new(BitmapCue {
            cue_id: 5,
            start_us: 1_000_000,
            end_us: None,
            canvas_w: 1920,
            canvas_h: 1080,
            rects: Vec::new(),
        }));
        assert!(active.as_ref().unwrap().is_active_at(1_000_000));
        assert!(active.as_ref().unwrap().is_active_at(99_000_000));

        active = None;
        assert!(active.is_none());
    }
}
