use std::ffi::c_int;
use std::io::Write;
use std::ptr;
use std::sync::{Arc, OnceLock};

use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::{CapturePosterOutput, CapturePosterSpec};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, ffi, rational, AvCodecCtx, AvFrame, AvPacket,
    OpenInput, SwsScaler,
};

use crate::analyze_video::KeyframeVideoDecoder;
use crate::bif::{compute_thumbnail_height, hint_random_access_input};
use crate::imaging::quality_to_mjpeg_qscale;

const DEFAULT_POSTER_MAX_WIDTH: i32 = 1280;
const MIN_POSTER_WIDTH: i32 = 160;
const MAX_POSTER_WIDTH: i32 = 1920;
const DEFAULT_POSTER_QUALITY: i32 = 85;
const MAX_POSTER_JPEG_BYTES: usize = 8 * 1024 * 1024;
const QP2LAMBDA: c_int = 118;
const NON_DARK_SCORE_BASE: f64 = 1_000_000.0;

pub fn parse_capture_poster_spec(v: Option<&RawValue>) -> Result<CapturePosterSpec, WireError> {
    parse_raw_spec(v, "capture_poster")
}

/// Computes candidate poster capture timestamps (ms) across the video timeline:
/// 3 points (15%, 25%, 40%) for videos >= 10s, 2 points (20%, 50%) for 2..10s,
/// or a single early point for very short/unknown-duration clips.
pub(crate) fn compute_poster_candidates_ms(duration_ms: i64) -> Vec<i64> {
    if duration_ms <= 0 {
        return vec![0];
    }
    if duration_ms < 2_000 {
        return vec![(duration_ms / 4).max(0)];
    }
    if duration_ms < 10_000 {
        let a = (duration_ms * 20) / 100;
        let b = (duration_ms * 50) / 100;
        if b > a {
            return vec![a, b];
        }
        return vec![a];
    }
    let lo = 1_000i64;
    let hi = (duration_ms - 1_000).max(lo);
    let mut pts = Vec::with_capacity(3);
    for pct in [15i64, 25, 40] {
        let t = ((duration_ms * pct) / 100).clamp(lo, hi);
        if pts.last().copied() != Some(t) {
            pts.push(t);
        }
    }
    pts
}

/// Computes display width after applying sample aspect ratio (SAR), clamped to even `<= max_width`
/// without upscaling past the source frame's display width.
pub(crate) fn compute_non_upscaling_width(
    src_w: i32,
    sar: ffi::AVRational,
    max_width: i32,
) -> i32 {
    let display_w = if src_w > 0 && sar.num > 0 && sar.den > 0 && sar.num != sar.den {
        ((src_w as f64) * (sar.num as f64) / (sar.den as f64)).round() as i32
    } else {
        src_w
    };
    let clamped = if display_w > 0 {
        display_w.min(max_width)
    } else {
        max_width
    };
    (clamped & !1).max(2)
}

fn build_pq_to_sdr_lut(full_range: bool) -> [u8; 256] {
    // SMPTE ST 2084 EOTF -> extended Reinhard shoulder (ref 203 nits) -> BT.709 OETF.
    const M1: f64 = 0.1593017578125;
    const M2: f64 = 78.84375;
    const C1: f64 = 0.8359375;
    const C2: f64 = 18.8515625;
    const C3: f64 = 18.6875;

    let mut lut = [0u8; 256];
    for (i, slot) in lut.iter_mut().enumerate() {
        let norm = if full_range {
            (i as f64) / 255.0
        } else {
            (((i as f64) - 16.0) / 219.0).clamp(0.0, 1.0)
        };
        let p = norm.powf(1.0 / M2);
        let num = (p - C1).max(0.0);
        let den = (C2 - C3 * p).max(1e-9);
        let nits = 10_000.0 * (num / den).powf(1.0 / M1);
        let r = nits / 203.0;
        let tm = (r * (1.0 + r / 25.0) / (1.0 + r)).clamp(0.0, 1.0);
        let sdr = if tm < 0.018 {
            4.5 * tm
        } else {
            (1.099 * tm.powf(0.45) - 0.099).clamp(0.0, 1.0)
        };
        *slot = if full_range {
            (sdr * 255.0).round().clamp(0.0, 255.0) as u8
        } else {
            (16.0 + sdr * 219.0).round().clamp(16.0, 235.0) as u8
        };
    }
    lut
}

fn build_hlg_to_sdr_lut(full_range: bool) -> [u8; 256] {
    // ARIB STD-B67 inverse OETF -> soft highlight shoulder -> BT.709 OETF.
    const A: f64 = 0.17883277;
    const B: f64 = 0.28466892;
    const C: f64 = 0.55991073;

    let mut lut = [0u8; 256];
    for (i, slot) in lut.iter_mut().enumerate() {
        let e = if full_range {
            (i as f64) / 255.0
        } else {
            (((i as f64) - 16.0) / 219.0).clamp(0.0, 1.0)
        };
        let scene = if e <= 0.5 {
            (e * e) / 3.0
        } else {
            (((e - C) / A).exp() + B) / 12.0
        };
        let r = scene.powf(1.2) * 3.0;
        let tm = (r / (1.0 + r * 0.7)).clamp(0.0, 1.0);
        let sdr = if tm < 0.018 {
            4.5 * tm
        } else {
            (1.099 * tm.powf(0.45) - 0.099).clamp(0.0, 1.0)
        };
        *slot = if full_range {
            (sdr * 255.0).round().clamp(0.0, 255.0) as u8
        } else {
            (16.0 + sdr * 219.0).round().clamp(16.0, 235.0) as u8
        };
    }
    lut
}

/// Applies a fast luma LUT tone-map on an 8-bit YUV420P/YUVJ420P frame when the
/// source transfer characteristic is HDR PQ (ST.2084) or HLG (ARIB STD-B67),
/// preventing washed-out grey SDR posters and preview clips.
pub(crate) unsafe fn apply_hdr_sdr_tonemap_yuv420(
    frame: *mut ffi::AVFrame,
    src_trc: ffi::AVColorTransferCharacteristic,
    full_range: bool,
) {
    static PQ_FULL: OnceLock<[u8; 256]> = OnceLock::new();
    static PQ_LIMITED: OnceLock<[u8; 256]> = OnceLock::new();
    static HLG_FULL: OnceLock<[u8; 256]> = OnceLock::new();
    static HLG_LIMITED: OnceLock<[u8; 256]> = OnceLock::new();

    let lut: &[u8; 256] = match src_trc {
        ffi::AVCOL_TRC_SMPTE2084 => {
            if full_range {
                PQ_FULL.get_or_init(|| build_pq_to_sdr_lut(true))
            } else {
                PQ_LIMITED.get_or_init(|| build_pq_to_sdr_lut(false))
            }
        }
        ffi::AVCOL_TRC_ARIB_STD_B67 => {
            if full_range {
                HLG_FULL.get_or_init(|| build_hlg_to_sdr_lut(true))
            } else {
                HLG_LIMITED.get_or_init(|| build_hlg_to_sdr_lut(false))
            }
        }
        _ => return,
    };

    if frame.is_null() {
        return;
    }
    let f = &*frame;
    let w = f.width as usize;
    let h = f.height as usize;
    let stride = f.linesize[0];
    let y_ptr = f.data[0];
    if y_ptr.is_null() || w == 0 || h == 0 || stride <= 0 {
        return;
    }
    let stride_usize = stride as usize;
    for row in 0..h {
        let row_slice = std::slice::from_raw_parts_mut(y_ptr.add(row * stride_usize), w);
        for px in row_slice.iter_mut() {
            *px = lut[*px as usize];
        }
    }
}

/// Evaluates frame usability and sharpness on an 8-bit full-range Y plane.
/// Non-dark, non-flat frames always score above `NON_DARK_SCORE_BASE`, ordered
/// by edge sharpness weighted by luma contrast.
pub(crate) fn score_y_plane(y: &[u8], stride: usize, width: usize, height: usize) -> f64 {
    if width < 4 || height < 4 || stride < width || y.len() < (height - 1) * stride + width {
        return 0.0;
    }
    let step = (width / 160).max(1);
    let margin_x = (width / 20).min(width / 4);
    let margin_y = (height / 20).min(height / 4);
    let x_end = width.saturating_sub(margin_x + step).max(margin_x + 1);
    let y_end = height.saturating_sub(margin_y + step).max(margin_y + 1);

    let mut count = 0u64;
    let mut sum = 0.0f64;
    let mut sum_sq = 0.0f64;
    let mut edge_sum = 0.0f64;

    let mut row = margin_y;
    while row < y_end {
        let row_off = row * stride;
        let next_off = (row + step) * stride;
        let mut col = margin_x;
        while col < x_end {
            let v = y[row_off + col] as f64;
            let vx = y[row_off + col + step] as f64;
            let vy = y[next_off + col] as f64;
            sum += v;
            sum_sq += v * v;
            edge_sum += (vx - v).abs() + (vy - v).abs();
            count += 1;
            col += step;
        }
        row += step;
    }
    if count == 0 {
        return 0.0;
    }
    let n = count as f64;
    let mean = sum / n;
    let var = ((sum_sq / n) - mean * mean).max(0.0);
    let stddev = var.sqrt();
    let edge_energy = edge_sum / n;

    let is_dark_or_flat = mean < 20.0 || mean > 240.0 || stddev < 12.0;
    if is_dark_or_flat {
        stddev * 10.0 + edge_energy
    } else {
        NON_DARK_SCORE_BASE + edge_energy * (stddev / 32.0).clamp(0.4, 2.5)
    }
}

unsafe fn score_yuv_avframe(frame: *const ffi::AVFrame) -> f64 {
    if frame.is_null() {
        return 0.0;
    }
    let f = &*frame;
    if f.data[0].is_null() || f.width <= 0 || f.height <= 0 || f.linesize[0] <= 0 {
        return 0.0;
    }
    let w = f.width as usize;
    let h = f.height as usize;
    let stride = f.linesize[0] as usize;
    let slice = std::slice::from_raw_parts(f.data[0], h * stride);
    score_y_plane(slice, stride, w, h)
}

fn alloc_yuvj420p_frame(width: i32, height: i32) -> Result<AvFrame, JobResult> {
    let mut frame = AvFrame::alloc()
        .ok_or_else(|| JobResult::error("oom", false, "failed to allocate poster AVFrame"))?;
    unsafe {
        let f = frame.as_mut_ptr();
        (*f).width = width;
        (*f).height = height;
        (*f).format = ffi::AV_PIX_FMT_YUVJ420P as c_int;
        (*f).sample_aspect_ratio = rational(1, 1);
        let rc = ffi::av_frame_get_buffer(f, 0);
        if rc < 0 {
            return Err(JobResult::error(
                "oom",
                false,
                format!("failed to alloc poster frame buffer: {}", av_err_string(rc)),
            ));
        }
    }
    Ok(frame)
}

fn encode_yuvj420p_to_jpeg(frame: &mut AvFrame, quality: i32) -> Result<Vec<u8>, JobResult> {
    let (dst_w, dst_h) = unsafe {
        let f = &*frame.as_ptr();
        (f.width, f.height)
    };
    let mjpeg = unsafe { ffi::avcodec_find_encoder(ffi::AV_CODEC_ID_MJPEG) };
    if mjpeg.is_null() {
        return Err(JobResult::error(
            "unsupported",
            true,
            "MJPEG encoder not compiled into libavcodec",
        ));
    }
    let qscale = quality_to_mjpeg_qscale(quality);
    let mut enc_ctx = AvCodecCtx::alloc(mjpeg)
        .ok_or_else(|| JobResult::error("oom", false, "failed to alloc MJPEG encoder context"))?;
    unsafe {
        let ctx = enc_ctx.as_mut_ptr();
        (*ctx).width = dst_w;
        (*ctx).height = dst_h;
        (*ctx).pix_fmt = ffi::AV_PIX_FMT_YUVJ420P;
        (*ctx).sample_aspect_ratio = rational(1, 1);
        (*ctx).colorspace = ffi::AVCOL_SPC_BT470BG;
        (*ctx).color_range = ffi::AVCOL_RANGE_JPEG;
        (*ctx).time_base = rational(1, 25);
        (*ctx).flags |= ffi::AV_CODEC_FLAG_QSCALE as c_int;
        (*ctx).global_quality = qscale * QP2LAMBDA;
        (*ctx).thread_count = 1;
    }
    let open_err = unsafe { ffi::avcodec_open2(enc_ctx.as_mut_ptr(), mjpeg, ptr::null_mut()) };
    if open_err < 0 {
        return Err(JobResult::error(
            "mjpeg_open_failed",
            true,
            format!("open MJPEG encoder failed: {}", av_err_string(open_err)),
        ));
    }

    unsafe {
        let f = frame.as_mut_ptr();
        (*f).pts = 0;
        (*f).quality = qscale * QP2LAMBDA;
        (*f).pict_type = ffi::AV_PICTURE_TYPE_NONE;
    }
    let send_err = unsafe { ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), frame.as_ptr()) };
    if send_err < 0 {
        return Err(JobResult::error(
            "encode_failed",
            true,
            format!("MJPEG send_frame failed: {}", av_err_string(send_err)),
        ));
    }
    let _ = unsafe { ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), ptr::null()) };

    let mut pkt = AvPacket::alloc()
        .ok_or_else(|| JobResult::error("oom", false, "failed to alloc MJPEG AVPacket"))?;
    let mut out = Vec::new();
    loop {
        pkt.unref();
        let rc = unsafe { ffi::avcodec_receive_packet(enc_ctx.as_mut_ptr(), pkt.as_mut_ptr()) };
        if rc == av_err_eagain() || rc == av_err_eof() {
            break;
        }
        if rc < 0 {
            return Err(JobResult::error(
                "encode_failed",
                true,
                format!("MJPEG receive_packet failed: {}", av_err_string(rc)),
            ));
        }
        let (ptr, size) = unsafe { ((*pkt.as_ptr()).data, (*pkt.as_ptr()).size) };
        if !ptr.is_null() && size > 0 && (size as usize) <= MAX_POSTER_JPEG_BYTES {
            out.clear();
            out.extend_from_slice(unsafe { std::slice::from_raw_parts(ptr, size as usize) });
        }
    }
    if out.is_empty() {
        return Err(JobResult::error(
            "encode_failed",
            true,
            "MJPEG encoder produced no JPEG bytes",
        ));
    }
    Ok(out)
}

struct PosterCandidatePicker {
    max_width: i32,
    default_cs: ffi::AVColorSpace,
    default_cr: ffi::AVColorRange,
    default_trc: ffi::AVColorTransferCharacteristic,
    scaler: SwsScaler,
    work_frame: Option<AvFrame>,
    best_frame: Option<AvFrame>,
    best_score: f64,
    best_ts_ms: i64,
    best_dims: (i32, i32),
}

impl PosterCandidatePicker {
    fn new(
        max_width: i32,
        default_cs: ffi::AVColorSpace,
        default_cr: ffi::AVColorRange,
        default_trc: ffi::AVColorTransferCharacteristic,
    ) -> Self {
        Self {
            max_width,
            default_cs,
            default_cr,
            default_trc,
            scaler: SwsScaler::new(),
            work_frame: None,
            best_frame: None,
            best_score: -1.0,
            best_ts_ms: 0,
            best_dims: (0, 0),
        }
    }

    fn evaluate(&mut self, decoded: *mut ffi::AVFrame, ts_ms: i64) -> Result<(), JobResult> {
        if decoded.is_null() {
            return Ok(());
        }
        let (src_w, src_h, sar, cs, cr, trc) = unsafe {
            let f = &*decoded;
            (
                f.width,
                f.height,
                f.sample_aspect_ratio,
                if f.colorspace != ffi::AVCOL_SPC_UNSPECIFIED {
                    f.colorspace
                } else {
                    self.default_cs
                },
                if f.color_range != ffi::AVCOL_RANGE_UNSPECIFIED {
                    f.color_range
                } else {
                    self.default_cr
                },
                if f.color_trc != ffi::AVCOL_TRC_UNSPECIFIED {
                    f.color_trc
                } else {
                    self.default_trc
                },
            )
        };
        if src_w <= 0 || src_h <= 0 {
            return Ok(());
        }
        let dst_w = compute_non_upscaling_width(src_w, sar, self.max_width);
        let dst_h = compute_thumbnail_height(src_w, src_h, sar, dst_w);

        let need_realloc = match self.work_frame.as_ref() {
            Some(wf) => unsafe { (*wf.as_ptr()).width != dst_w || (*wf.as_ptr()).height != dst_h },
            None => true,
        };
        if need_realloc {
            self.work_frame = Some(alloc_yuvj420p_frame(dst_w, dst_h)?);
        }
        let wf = self.work_frame.as_mut().unwrap();
        if unsafe { ffi::av_frame_make_writable(wf.as_mut_ptr()) } < 0 {
            return Ok(());
        }
        if self
            .scaler
            .scale_frame(
                decoded,
                wf.as_mut_ptr(),
                cs,
                cr,
                ffi::AVCOL_SPC_BT470BG,
                ffi::AVCOL_RANGE_JPEG,
                ffi::SWS_BICUBIC as c_int,
            )
            .is_err()
        {
            return Ok(());
        }
        unsafe {
            apply_hdr_sdr_tonemap_yuv420(wf.as_mut_ptr(), trc, true);
        }
        let score = unsafe { score_yuv_avframe(wf.as_ptr()) };
        if self.best_frame.is_none() || score > self.best_score {
            self.best_score = score;
            self.best_ts_ms = ts_ms;
            self.best_dims = (dst_w, dst_h);
            std::mem::swap(&mut self.work_frame, &mut self.best_frame);
        }
        Ok(())
    }
}

/// Captures a single crisp non-black poster JPEG frame (up to `max_width`,
/// default 1280px) by sampling 3 candidate keyframe timestamps (15%, 25%, 40%,
/// with dark-frame fallbacks at 55% and 72%) and scoring luma sharpness/contrast.
pub fn run_capture_poster(
    spec: &CapturePosterSpec,
    in_source: Option<JobInput>,
    out_file: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let max_width = if spec.max_width <= 0 {
        DEFAULT_POSTER_MAX_WIDTH
    } else {
        spec.max_width.clamp(MIN_POSTER_WIDTH, MAX_POSTER_WIDTH)
    };
    let quality = if spec.quality <= 0 {
        DEFAULT_POSTER_QUALITY
    } else {
        spec.quality.clamp(1, 100)
    };

    hint_random_access_input(in_source.as_ref());

    let mut dec = match KeyframeVideoDecoder::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        2,
        cancel,
    ) {
        Ok(d) => d,
        Err(res) => return (res, None),
    };

    let (default_cs, default_cr, default_trc) = unsafe {
        let vst = dec.in_vstream();
        if !vst.is_null() && !(*vst).codecpar.is_null() {
            let par = &*(*vst).codecpar;
            (par.color_space, par.color_range, par.color_trc)
        } else {
            (
                ffi::AVCOL_SPC_UNSPECIFIED,
                ffi::AVCOL_RANGE_UNSPECIFIED,
                ffi::AVCOL_TRC_UNSPECIFIED,
            )
        }
    };

    let duration_ms = if spec.duration_ms > 0 {
        spec.duration_ms
    } else {
        dec.duration_ms()
    };

    let mut picker = PosterCandidatePicker::new(max_width, default_cs, default_cr, default_trc);
    let mut seen_ts: Vec<i64> = Vec::with_capacity(6);

    if dec.is_seekable() && duration_ms > 0 {
        let mut candidates = compute_poster_candidates_ms(duration_ms);
        let mut tried_fallback = false;
        let mut idx = 0usize;
        while idx < candidates.len() {
            if cancel.is_canceled_or_shutdown() {
                return (JobResult::canceled(0), None);
            }
            let target_ms = candidates[idx];
            idx += 1;
            let got = match dec.seek_and_decode_next(target_ms, true, cancel) {
                Ok(v) => v,
                Err(res) => return (res, None),
            };
            if got {
                let ts_ms = dec.frame_ts_ms().unwrap_or(target_ms);
                if !seen_ts.contains(&ts_ms) {
                    seen_ts.push(ts_ms);
                    let frame_ptr = dec.current_frame_mut();
                    if let Err(res) = picker.evaluate(frame_ptr, ts_ms) {
                        dec.unref_frame();
                        return (res, None);
                    }
                }
                dec.unref_frame();
            }
            if idx == candidates.len()
                && !tried_fallback
                && picker.best_score < NON_DARK_SCORE_BASE
                && duration_ms >= 15_000
            {
                tried_fallback = true;
                for pct in [55i64, 72] {
                    let extra = ((duration_ms * pct) / 100).clamp(1_000, duration_ms - 1_000);
                    if !candidates.contains(&extra) {
                        candidates.push(extra);
                    }
                }
            }
        }
    }

    // Fallback for non-seekable inputs, unknown duration, or failed seeks: decode first keyframe(s).
    if picker.best_frame.is_none() {
        let mut scanned = 0usize;
        let scan_res = dec.scan_keyframes(0, i64::MAX, false, 4, cancel, |ts_opt, frame_ptr, _vst| {
            picker.evaluate(frame_ptr, ts_opt.unwrap_or(0))?;
            scanned += 1;
            // Stop once we have a crisp non-dark frame or checked up to 4 keyframes.
            Ok(picker.best_score < NON_DARK_SCORE_BASE && scanned < 4)
        });
        if let Err(res) = scan_res {
            return (res, None);
        }
    }

    let Some(mut winner) = picker.best_frame else {
        return (
            JobResult::error(
                "invalid_stream",
                true,
                "capture_poster could not decode any video keyframe",
            ),
            None,
        );
    };
    let best_dims = picker.best_dims;
    let best_ts_ms = picker.best_ts_ms;

    let jpeg_bytes = match encode_yuvj420p_to_jpeg(&mut winner, quality) {
        Ok(b) => b,
        Err(res) => return (res, None),
    };
    if let Err(e) = out_file.write_all(&jpeg_bytes) {
        if cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(1), None);
        }
        return (
            JobResult::error(
                "output_write_failed",
                true,
                format!("failed to write poster JPEG: {}", e),
            ),
            None,
        );
    }
    if let Err(e) = out_file.flush() {
        if cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(1), None);
        }
        return (
            JobResult::error(
                "output_write_failed",
                true,
                format!("failed to flush poster JPEG: {}", e),
            ),
            None,
        );
    }

    let output = CapturePosterOutput {
        width: best_dims.0,
        height: best_dims.1,
        timestamp_ms: best_ts_ms,
        bytes_written: jpeg_bytes.len() as u64,
    };
    let val = serde_json::to_value(&output).ok();
    (JobResult::success(1), val)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs::File;
    use std::process::Command;

    #[test]
    fn compute_poster_candidates_covers_short_and_long_durations() {
        assert_eq!(compute_poster_candidates_ms(0), vec![0]);
        assert_eq!(compute_poster_candidates_ms(1_200), vec![300]);
        assert_eq!(compute_poster_candidates_ms(6_000), vec![1_200, 3_000]);
        assert_eq!(
            compute_poster_candidates_ms(100_000),
            vec![15_000, 25_000, 40_000]
        );
    }

    #[test]
    fn score_y_plane_prefers_sharp_textured_over_black_and_flat() {
        let (w, h) = (160usize, 90usize);
        let black = vec![4u8; w * h];
        let flat_gray = vec![128u8; w * h];
        let mut sharp = vec![0u8; w * h];
        for r in 0..h {
            for c in 0..w {
                sharp[r * w + c] = if ((r / 4) + (c / 4)) % 2 == 0 {
                    210
                } else {
                    40
                };
            }
        }
        let s_black = score_y_plane(&black, w, w, h);
        let s_flat = score_y_plane(&flat_gray, w, w, h);
        let s_sharp = score_y_plane(&sharp, w, w, h);
        assert!(s_black < NON_DARK_SCORE_BASE);
        assert!(s_flat < NON_DARK_SCORE_BASE);
        assert!(s_sharp > NON_DARK_SCORE_BASE);
        assert!(s_sharp > s_flat && s_sharp > s_black);
    }

    #[test]
    fn hdr_luts_are_monotonic_and_preserve_range() {
        let pq_full = build_pq_to_sdr_lut(true);
        let pq_lim = build_pq_to_sdr_lut(false);
        let hlg_full = build_hlg_to_sdr_lut(true);
        for i in 1..256 {
            assert!(pq_full[i] >= pq_full[i - 1]);
            assert!(pq_lim[i] >= pq_lim[i - 1]);
            assert!(hlg_full[i] >= hlg_full[i - 1]);
        }
        assert_eq!(pq_full[0], 0);
        assert!(pq_full[255] >= 245);
        assert_eq!(pq_lim[0], 16);
        assert!(pq_lim[255] <= 235);
    }

    #[test]
    fn capture_poster_skips_black_intro_and_outputs_valid_jpeg() {
        let Ok(enc_out) = Command::new("ffmpeg").args(["-hide_banner", "-encoders"]).output() else {
            return;
        };
        if !enc_out.status.success() {
            return;
        }
        let enc_txt = String::from_utf8_lossy(&enc_out.stdout);
        let enc_args: Vec<&str> = if enc_txt.contains(" libx264 ") {
            vec!["-c:v", "libx264", "-preset", "ultrafast", "-g", "24"]
        } else if enc_txt.contains(" libvpx-vp9 ") {
            vec!["-c:v", "libvpx-vp9", "-speed", "8", "-g", "24"]
        } else {
            vec!["-c:v", "mpeg4", "-g", "24"]
        };
        let dir = std::env::temp_dir().join(format!(
            "goby-capture-poster-test-{}",
            std::process::id()
        ));
        let _ = std::fs::create_dir_all(&dir);
        let mp4 = dir.join("black_then_bars.mp4");
        let out_jpg = dir.join("poster.jpg");

        // 12s video: 0..3s solid black (15% = 1.8s is black), 3..12s sharp SMPTE test bars.
        let status = Command::new("ffmpeg")
            .args([
                "-y",
                "-f",
                "lavfi",
                "-i",
                "color=c=black:s=640x360:d=3:r=24",
                "-f",
                "lavfi",
                "-i",
                "testsrc2=s=640x360:d=9:r=24",
                "-filter_complex",
                "[0:v][1:v]concat=n=2:v=1:a=0[v]",
                "-map",
                "[v]",
            ])
            .args(&enc_args)
            .args([
                "-pix_fmt",
                "yuv420p",
                "-movflags",
                "+faststart",
            ])
            .arg(&mp4)
            .output()
            .expect("run ffmpeg fixture");
        assert!(
            status.status.success(),
            "ffmpeg failed: {}",
            String::from_utf8_lossy(&status.stderr)
        );

        let in_file = File::open(&mp4).expect("open mp4");
        let out_file = File::create(&out_jpg).expect("create jpg");
        let mut job_out = JobOutput::File(out_file);
        let cancel = Arc::new(CancelState::new());
        let spec = CapturePosterSpec {
            job_id: "test-poster".into(),
            input_mode: String::new(),
            input_url: String::new(),
            input_format: String::new(),
            duration_ms: 12_000,
            max_width: 1280,
            quality: 85,
        };
        let (res, val) = run_capture_poster(&spec, Some(JobInput::File(in_file)), &mut job_out, &cancel);
        assert!(res.ok, "capture_poster failed: {:?}", res);

        let meta: CapturePosterOutput =
            serde_json::from_value(val.expect("expected result metadata")).expect("decode output");
        // Must not upscale 640px source to 1280px.
        assert_eq!(meta.width, 640);
        assert_eq!(meta.height, 360);
        // Must skip the black 0..3s intro and pick a sharp frame >= 2800ms.
        assert!(
            meta.timestamp_ms >= 2_500,
            "expected non-black frame after 3s intro, got {}ms",
            meta.timestamp_ms
        );

        let bytes = std::fs::read(&out_jpg).expect("read jpeg");
        assert_eq!(bytes.len() as u64, meta.bytes_written);
        assert!(bytes.len() > 2048);
        assert_eq!(&bytes[0..3], &[0xFF, 0xD8, 0xFF], "must be valid JPEG");

        let _ = std::fs::remove_dir_all(&dir);
    }
}
