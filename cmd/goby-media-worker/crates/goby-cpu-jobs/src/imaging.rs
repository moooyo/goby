use std::ffi::c_int;
use std::io::Write;
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Deserializer};
use serde_json::value::RawValue;

use goby_helper_wire::{
    deserialize_null_default, parse_raw_spec, CancelState, JobInput, JobOutput, JobResult,
    WireError,
};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, ffi, rational, to_cstring, AvCodecCtx, AvDict,
    AvFormatInput, AvFrame, AvPacket, OpenInput, SwsScaler,
};

const DEFAULT_QUALITY: i32 = 85;
const DEFAULT_MAX_PIXELS: i64 = 64_000_000;
const MAX_DECODE_PACKETS: usize = 64;

/// Matches FFmpeg's `#define FF_QP2LAMBDA 118` (not included in bindgen allowlist).
const QP2LAMBDA: c_int = 118;

fn default_quality() -> i32 {
    DEFAULT_QUALITY
}

fn default_output_format() -> String {
    "jpeg".to_string()
}

fn default_max_pixels() -> i64 {
    DEFAULT_MAX_PIXELS
}

fn deserialize_null_quality<'de, D>(deserializer: D) -> Result<i32, D::Error>
where
    D: Deserializer<'de>,
{
    Ok(Option::<i32>::deserialize(deserializer)?.unwrap_or(DEFAULT_QUALITY))
}

fn deserialize_null_output_format<'de, D>(deserializer: D) -> Result<String, D::Error>
where
    D: Deserializer<'de>,
{
    Ok(Option::<String>::deserialize(deserializer)?.unwrap_or_else(default_output_format))
}

fn deserialize_null_max_pixels<'de, D>(deserializer: D) -> Result<i64, D::Error>
where
    D: Deserializer<'de>,
{
    Ok(Option::<i64>::deserialize(deserializer)?.unwrap_or(DEFAULT_MAX_PIXELS))
}

#[derive(Debug, Clone, Deserialize, PartialEq, Eq)]
#[serde(default)]
pub struct ResizeImageSpec {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub target_width: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub target_height: i32,
    #[serde(default = "default_quality", deserialize_with = "deserialize_null_quality")]
    pub quality: i32,
    #[serde(
        default = "default_output_format",
        deserialize_with = "deserialize_null_output_format"
    )]
    pub output_format: String,
    #[serde(
        default = "default_max_pixels",
        deserialize_with = "deserialize_null_max_pixels"
    )]
    pub max_pixels: i64,
}

impl Default for ResizeImageSpec {
    fn default() -> Self {
        Self {
            job_id: String::new(),
            target_width: 0,
            target_height: 0,
            quality: DEFAULT_QUALITY,
            output_format: default_output_format(),
            max_pixels: DEFAULT_MAX_PIXELS,
        }
    }
}

pub fn parse_resize_image_spec(v: Option<&RawValue>) -> Result<ResizeImageSpec, WireError> {
    parse_raw_spec(v, "resize_image")
}

/// Maps a 1..=100 quality setting to FFmpeg's MJPEG qscale range 31..=2
/// (higher quality maps to lower qscale).
pub fn quality_to_mjpeg_qscale(quality: i32) -> i32 {
    let q = if quality <= 0 {
        DEFAULT_QUALITY
    } else {
        quality.clamp(1, 100)
    };
    let scaled = ((q - 1) * 29 + 49) / 99;
    (31 - scaled).clamp(2, 31)
}

/// Validates image dimensions against the configured pixel-bomb budget.
pub fn validate_pixel_budget(width: i32, height: i32, max_pixels: i64) -> Result<(), String> {
    if width <= 0 || height <= 0 {
        return Err(format!("invalid image dimensions {}x{}", width, height));
    }
    let limit = if max_pixels <= 0 {
        DEFAULT_MAX_PIXELS
    } else {
        max_pixels
    };
    let pixels = (width as i64).saturating_mul(height as i64);
    if pixels > limit {
        return Err(format!(
            "image dimensions {}x{} ({} pixels) exceed max_pixels {}",
            width, height, pixels, limit
        ));
    }
    Ok(())
}

/// Computes aspect-preserving target dimensions without upscaling past the source.
/// When `require_even` is true (YUV420P JPEG/WebP), clamps dimensions to even values >= 2.
pub fn compute_resize_dims(
    src_w: i32,
    src_h: i32,
    target_w: i32,
    target_h: i32,
    require_even: bool,
) -> (i32, i32) {
    let mut scale = 1.0_f64;
    if target_w > 0 && src_w > target_w {
        scale = scale.min(target_w as f64 / src_w as f64);
    }
    if target_h > 0 && src_h > target_h {
        scale = scale.min(target_h as f64 / src_h as f64);
    }

    let mut dst_w = ((src_w as f64) * scale).round() as i32;
    let mut dst_h = ((src_h as f64) * scale).round() as i32;

    if target_w > 0 && dst_w > target_w {
        dst_w = target_w;
    }
    if target_h > 0 && dst_h > target_h {
        dst_h = target_h;
    }

    if require_even {
        dst_w = (dst_w & !1).max(2);
        dst_h = (dst_h & !1).max(2);
    } else {
        dst_w = dst_w.max(1);
        dst_h = dst_h.max(1);
    }
    (dst_w, dst_h)
}

fn decode_single_frame(
    fmt: *mut ffi::AVFormatContext,
    vidx: c_int,
    vdec_ctx: *mut ffi::AVCodecContext,
    pkt: &mut AvPacket,
    frame: &mut AvFrame,
    cancel: &CancelState,
) -> Result<bool, JobResult> {
    let mut sent_any = false;
    for _ in 0..MAX_DECODE_PACKETS {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(0));
        }
        pkt.unref();
        let rc = unsafe { ffi::av_read_frame(fmt, pkt.as_mut_ptr()) };
        if rc < 0 {
            break;
        }
        if unsafe { (*pkt.as_ptr()).stream_index } != vidx {
            continue;
        }
        loop {
            let send_rc = unsafe { ffi::avcodec_send_packet(vdec_ctx, pkt.as_ptr()) };
            let resend = send_rc == av_err_eagain();
            if send_rc < 0 && !resend {
                pkt.unref();
                return Err(JobResult::error(
                    "decode_failed",
                    true,
                    format!("avcodec_send_packet failed: {}", av_err_string(send_rc)),
                ));
            }
            if !resend {
                pkt.unref();
                sent_any = true;
            }

            frame.unref();
            let recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ctx, frame.as_mut_ptr()) };
            if recv_rc == 0 {
                pkt.unref();
                return Ok(true);
            }
            if recv_rc != av_err_eagain() && recv_rc != av_err_eof() {
                pkt.unref();
                return Err(JobResult::error(
                    "decode_failed",
                    true,
                    format!("avcodec_receive_frame failed: {}", av_err_string(recv_rc)),
                ));
            }
            if !resend || recv_rc == av_err_eagain() || recv_rc == av_err_eof() {
                pkt.unref();
                break;
            }
        }
    }

    if sent_any {
        let _ = unsafe { ffi::avcodec_send_packet(vdec_ctx, ptr::null()) };
        frame.unref();
        let recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ctx, frame.as_mut_ptr()) };
        if recv_rc == 0 {
            return Ok(true);
        }
    }
    Ok(false)
}

/// Decodes a single image from `in_source`, downscales via direct `libswscale` (`SWS_AREA`),
/// encodes to JPEG/WebP/PNG, and writes the encoded image directly to `out_file`.
pub fn run_resize_image(
    spec: &ResizeImageSpec,
    in_source: Option<JobInput>,
    out_file: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> JobResult {
    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(0);
    }

    let fmt_norm = match spec.output_format.trim().to_ascii_lowercase().as_str() {
        "" | "jpeg" | "jpg" => "jpeg",
        "webp" => "webp",
        "png" => "png",
        other => {
            return JobResult::error(
                "unsupported_format",
                true,
                format!("unsupported image output_format '{}'", other),
            );
        }
    };
    let quality = if spec.quality <= 0 {
        DEFAULT_QUALITY
    } else {
        spec.quality.clamp(1, 100)
    };
    let max_pixels = if spec.max_pixels <= 0 {
        DEFAULT_MAX_PIXELS
    } else {
        spec.max_pixels
    };

    let mut ifmt = match AvFormatInput::open(OpenInput::from_job_input("", "", in_source), cancel) {
        Ok(i) => i,
        Err(res) => return res,
    };

    let fmt_ptr = ifmt.as_mut_ptr();
    let vidx = unsafe {
        ffi::av_find_best_stream(
            fmt_ptr,
            ffi::AVMEDIA_TYPE_VIDEO,
            -1,
            -1,
            ptr::null_mut(),
            0,
        )
    };
    let nb_streams = unsafe { (*fmt_ptr).nb_streams };
    if vidx < 0 || (vidx as u32) >= nb_streams {
        return JobResult::error("invalid_stream", true, "no image stream found");
    }

    for i in 0..nb_streams {
        if i as c_int != vidx {
            let st = unsafe { *(*fmt_ptr).streams.add(i as usize) };
            if !st.is_null() {
                unsafe {
                    (*st).discard = ffi::AVDISCARD_ALL;
                }
            }
        }
    }

    let in_vstream = unsafe { *(*fmt_ptr).streams.add(vidx as usize) };
    let (par_w, par_h, vdec_id) = unsafe {
        let par = &*(*in_vstream).codecpar;
        (par.width, par.height, par.codec_id)
    };

    // Enforce pixel-bomb cap BEFORE allocating decoder buffers.
    if par_w > 0 && par_h > 0 {
        if let Err(msg) = validate_pixel_budget(par_w, par_h, max_pixels) {
            return JobResult::error("pixel_bomb", false, msg);
        }
    }

    let enc = match fmt_norm {
        "webp" => {
            let name = to_cstring("libwebp").unwrap();
            let codec = unsafe { ffi::avcodec_find_encoder_by_name(name.as_ptr()) };
            if codec.is_null() {
                return JobResult::error(
                    "webp_unavailable",
                    true,
                    "libwebp encoder not compiled into libavcodec",
                );
            }
            codec
        }
        "png" => {
            let codec = unsafe { ffi::avcodec_find_encoder(ffi::AV_CODEC_ID_PNG) };
            if codec.is_null() {
                return JobResult::error(
                    "unsupported",
                    true,
                    "PNG encoder not compiled into libavcodec",
                );
            }
            codec
        }
        _ => {
            let codec = unsafe { ffi::avcodec_find_encoder(ffi::AV_CODEC_ID_MJPEG) };
            if codec.is_null() {
                return JobResult::error(
                    "unsupported",
                    true,
                    "MJPEG encoder not compiled into libavcodec",
                );
            }
            codec
        }
    };

    let vdec = unsafe { ffi::avcodec_find_decoder(vdec_id) };
    if vdec.is_null() {
        return JobResult::error(
            "unsupported",
            true,
            format!("image decoder not found for codec_id {}", vdec_id as i32),
        );
    }

    let mut vdec_ctx = match AvCodecCtx::alloc(vdec) {
        Some(c) => c,
        None => return JobResult::error("oom", false, "failed to alloc image decoder context"),
    };
    let par_err = unsafe {
        ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar)
    };
    if par_err < 0 {
        return JobResult::error(
            "image_dec_init_failed",
            true,
            format!("parameters_to_context failed: {}", av_err_string(par_err)),
        );
    }
    unsafe {
        (*vdec_ctx.as_mut_ptr()).thread_count = 1;
    }

    let dec_open_err = unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
    if dec_open_err < 0 {
        return JobResult::error(
            "image_dec_open_failed",
            true,
            format!("open image decoder failed: {}", av_err_string(dec_open_err)),
        );
    }

    let Some(mut pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate AVPacket");
    };
    let Some(mut frame) = AvFrame::alloc() else {
        return JobResult::error("oom", false, "failed to allocate AVFrame");
    };

    match decode_single_frame(
        fmt_ptr,
        vidx,
        vdec_ctx.as_mut_ptr(),
        &mut pkt,
        &mut frame,
        cancel,
    ) {
        Ok(true) => {}
        Ok(false) => {
            return JobResult::error("decode_failed", true, "no decodable image frame in input");
        }
        Err(res) => return res,
    }

    let (frame_w, frame_h, color_space, color_range) = unsafe {
        let f = &*frame.as_ptr();
        let par = &*(*in_vstream).codecpar;
        (
            f.width,
            f.height,
            if f.colorspace != ffi::AVCOL_SPC_UNSPECIFIED {
                f.colorspace
            } else {
                par.color_space
            },
            if f.color_range != ffi::AVCOL_RANGE_UNSPECIFIED {
                f.color_range
            } else {
                par.color_range
            },
        )
    };

    if let Err(msg) = validate_pixel_budget(frame_w, frame_h, max_pixels) {
        return JobResult::error("pixel_bomb", false, msg);
    }

    let require_even = fmt_norm != "png";
    let (dst_w, dst_h) = compute_resize_dims(
        frame_w,
        frame_h,
        spec.target_width,
        spec.target_height,
        require_even,
    );
    let (dst_pix_fmt, dst_color_space, dst_color_range) = match fmt_norm {
        "webp" => (
            ffi::AV_PIX_FMT_YUV420P,
            ffi::AVCOL_SPC_BT470BG,
            ffi::AVCOL_RANGE_MPEG,
        ),
        "png" => (
            ffi::AV_PIX_FMT_RGBA,
            ffi::AVCOL_SPC_RGB,
            ffi::AVCOL_RANGE_JPEG,
        ),
        _ => (
            ffi::AV_PIX_FMT_YUVJ420P,
            ffi::AVCOL_SPC_BT470BG,
            ffi::AVCOL_RANGE_JPEG,
        ),
    };

    let Some(mut enc_ctx) = AvCodecCtx::alloc(enc) else {
        return JobResult::error("oom", false, "failed to alloc image encoder context");
    };
    let qscale = quality_to_mjpeg_qscale(quality);
    let mut enc_opts = AvDict::new();
    unsafe {
        let ctx = enc_ctx.as_mut_ptr();
        (*ctx).width = dst_w;
        (*ctx).height = dst_h;
        (*ctx).pix_fmt = dst_pix_fmt;
        (*ctx).sample_aspect_ratio = rational(1, 1);
        (*ctx).colorspace = dst_color_space;
        (*ctx).color_range = dst_color_range;
        (*ctx).time_base = rational(1, 25);
        (*ctx).thread_count = 1;
        match fmt_norm {
            "jpeg" => {
                (*ctx).flags |= ffi::AV_CODEC_FLAG_QSCALE as c_int;
                (*ctx).global_quality = qscale * QP2LAMBDA;
            }
            "webp" => {
                enc_opts.set("quality", &quality.to_string());
            }
            _ => {}
        }
    }

    let enc_open_err = unsafe {
        ffi::avcodec_open2(enc_ctx.as_mut_ptr(), enc, enc_opts.as_mut_ptr_ptr())
    };
    if enc_open_err < 0 {
        return JobResult::error(
            "image_enc_open_failed",
            true,
            format!(
                "open {} encoder failed: {}",
                fmt_norm,
                av_err_string(enc_open_err)
            ),
        );
    }

    let Some(mut dst_frame) = AvFrame::alloc() else {
        return JobResult::error("oom", false, "failed to allocate resized AVFrame");
    };
    unsafe {
        let f = dst_frame.as_mut_ptr();
        (*f).width = dst_w;
        (*f).height = dst_h;
        (*f).format = dst_pix_fmt as c_int;
        (*f).sample_aspect_ratio = rational(1, 1);
        let buf_err = ffi::av_frame_get_buffer(f, 0);
        if buf_err < 0 {
            return JobResult::error(
                "oom",
                false,
                format!("failed to alloc resized frame buffer: {}", av_err_string(buf_err)),
            );
        }
    }
    let Some(mut enc_pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate encoder AVPacket");
    };

    let mut scaler = SwsScaler::new();
    if let Err(err) = scaler.scale_frame(
        frame.as_ptr(),
        dst_frame.as_mut_ptr(),
        color_space,
        color_range,
        dst_color_space,
        dst_color_range,
        ffi::SWS_AREA as c_int,
    ) {
        return JobResult::error("scale_failed", true, err);
    }

    unsafe {
        let f = dst_frame.as_mut_ptr();
        (*f).pts = 0;
        (*f).pict_type = ffi::AV_PICTURE_TYPE_NONE;
        if fmt_norm == "jpeg" {
            (*f).quality = qscale * QP2LAMBDA;
        }
    }
    let send_err = unsafe { ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), dst_frame.as_ptr()) };
    dst_frame.unref();
    if send_err < 0 {
        return JobResult::error(
            "encode_failed",
            true,
            format!("avcodec_send_frame failed: {}", av_err_string(send_err)),
        );
    }

    // Signal EOF to the single-frame encoder so buffered encoders (e.g. libwebp) emit their packet.
    let _ = unsafe { ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), ptr::null()) };

    let mut wrote_bytes: usize = 0;
    loop {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(0);
        }
        enc_pkt.unref();
        let recv_err =
            unsafe { ffi::avcodec_receive_packet(enc_ctx.as_mut_ptr(), enc_pkt.as_mut_ptr()) };
        if recv_err == av_err_eagain() || recv_err == av_err_eof() {
            break;
        }
        if recv_err < 0 {
            return JobResult::error(
                "encode_failed",
                true,
                format!("avcodec_receive_packet failed: {}", av_err_string(recv_err)),
            );
        }
        let (data_ptr, size) = unsafe {
            let p = &*enc_pkt.as_ptr();
            (p.data, p.size)
        };
        if !data_ptr.is_null() && size > 0 {
            let slice = unsafe { std::slice::from_raw_parts(data_ptr, size as usize) };
            if let Err(e) = out_file.write_all(slice) {
                if cancel.is_canceled_or_shutdown() {
                    return JobResult::canceled(0);
                }
                return JobResult::error(
                    "output_write_failed",
                    true,
                    format!("failed to write resized image: {}", e),
                );
            }
            wrote_bytes += size as usize;
        }
        enc_pkt.unref();
    }

    if wrote_bytes == 0 {
        return JobResult::error("encode_failed", true, "image encoder produced no output");
    }

    if let Err(e) = out_file.flush() {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(0);
        }
        return JobResult::error(
            "output_write_failed",
            true,
            format!("failed to flush resized image: {}", e),
        );
    }

    JobResult::success(1)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_resize_image_spec_defaults_and_nulls() {
        let mk = |v: serde_json::Value| RawValue::from_string(v.to_string()).unwrap();
        let minimal = parse_resize_image_spec(Some(mk(serde_json::json!({})).as_ref())).unwrap();
        assert_eq!(minimal.job_id, "");
        assert_eq!(minimal.target_width, 0);
        assert_eq!(minimal.target_height, 0);
        assert_eq!(minimal.quality, 85);
        assert_eq!(minimal.output_format, "jpeg");
        assert_eq!(minimal.max_pixels, 64_000_000);

        let with_nulls = parse_resize_image_spec(Some(
            mk(serde_json::json!({
                "job_id": "img-1",
                "target_width": 480,
                "target_height": null,
                "quality": null,
                "output_format": null,
                "max_pixels": null
            }))
            .as_ref(),
        ))
        .unwrap();
        assert_eq!(with_nulls.job_id, "img-1");
        assert_eq!(with_nulls.target_width, 480);
        assert_eq!(with_nulls.target_height, 0);
        assert_eq!(with_nulls.quality, 85);
        assert_eq!(with_nulls.output_format, "jpeg");
        assert_eq!(with_nulls.max_pixels, 64_000_000);

        let explicit = parse_resize_image_spec(Some(
            mk(serde_json::json!({
                "job_id": "img-2",
                "target_width": 720,
                "target_height": 1080,
                "quality": 90,
                "output_format": "webp",
                "max_pixels": 16_000_000
            }))
            .as_ref(),
        ))
        .unwrap();
        assert_eq!(explicit.job_id, "img-2");
        assert_eq!(explicit.target_width, 720);
        assert_eq!(explicit.target_height, 1080);
        assert_eq!(explicit.quality, 90);
        assert_eq!(explicit.output_format, "webp");
        assert_eq!(explicit.max_pixels, 16_000_000);
    }

    #[test]
    fn quality_to_mjpeg_qscale_bounds_and_monotonicity() {
        assert_eq!(quality_to_mjpeg_qscale(100), 2);
        assert_eq!(quality_to_mjpeg_qscale(1), 31);
        assert_eq!(quality_to_mjpeg_qscale(0), quality_to_mjpeg_qscale(85));
        assert_eq!(quality_to_mjpeg_qscale(150), 2);

        let mut prev = quality_to_mjpeg_qscale(1);
        for q in 2..=100 {
            let cur = quality_to_mjpeg_qscale(q);
            assert!(
                cur <= prev,
                "qscale must decrease monotonically: q={} cur={} prev={}",
                q,
                cur,
                prev
            );
            assert!((2..=31).contains(&cur));
            prev = cur;
        }
    }

    #[test]
    fn compute_resize_dims_aspect_ratio_no_upscale_and_even_clamp() {
        // Aspect-preserving downscale on width.
        assert_eq!(compute_resize_dims(1200, 900, 480, 0, true), (480, 360));
        // Aspect-preserving downscale on height.
        assert_eq!(compute_resize_dims(1200, 900, 0, 360, true), (480, 360));
        // Constrained on both axes picks tighter scale.
        assert_eq!(compute_resize_dims(1920, 1080, 1000, 360, true), (640, 360));
        // Never upscales past source.
        assert_eq!(compute_resize_dims(400, 300, 1080, 0, true), (400, 300));
        // Even clamping >= 2 for YUV420P JPEG/WebP.
        assert_eq!(compute_resize_dims(401, 301, 0, 0, true), (400, 300));
        assert_eq!(compute_resize_dims(1, 1, 0, 0, true), (2, 2));
        // Odd dimensions allowed for PNG RGBA.
        assert_eq!(compute_resize_dims(401, 301, 0, 0, false), (401, 301));
        assert_eq!(compute_resize_dims(1, 1, 0, 0, false), (1, 1));
    }

    #[test]
    fn validate_pixel_budget_rejects_pixel_bombs_and_invalid_dims() {
        assert!(validate_pixel_budget(8000, 8000, 64_000_000).is_ok());
        assert!(validate_pixel_budget(8001, 8000, 64_000_000).is_err());
        assert!(validate_pixel_budget(10000, 10000, 0).is_err());
        assert!(validate_pixel_budget(0, 100, 64_000_000).is_err());
        assert!(validate_pixel_budget(100, -1, 64_000_000).is_err());
    }

    #[test]
    fn sws_scaler_resizes_rgba_to_yuvj420p_and_png_rgba() {
        let mut src = AvFrame::alloc().expect("alloc src");
        unsafe {
            let f = src.as_mut_ptr();
            (*f).width = 64;
            (*f).height = 36;
            (*f).format = ffi::AV_PIX_FMT_RGBA as c_int;
            assert!(ffi::av_frame_get_buffer(f, 0) >= 0);
            let linesize = (*f).linesize[0] as usize;
            let buf = std::slice::from_raw_parts_mut((*f).data[0], linesize * 36);
            for y in 0..36 {
                for x in 0..64 {
                    let off = y * linesize + x * 4;
                    buf[off] = 200;
                    buf[off + 1] = 100;
                    buf[off + 2] = 50;
                    buf[off + 3] = 255;
                }
            }
        }

        let mut scaler = SwsScaler::new();
        for (dst_fmt, dst_cs, dst_range) in [
            (ffi::AV_PIX_FMT_YUVJ420P, ffi::AVCOL_SPC_BT470BG, ffi::AVCOL_RANGE_JPEG),
            (ffi::AV_PIX_FMT_RGBA, ffi::AVCOL_SPC_RGB, ffi::AVCOL_RANGE_JPEG),
        ] {
            let mut dst = AvFrame::alloc().expect("alloc dst");
            unsafe {
                let f = dst.as_mut_ptr();
                (*f).width = 32;
                (*f).height = 18;
                (*f).format = dst_fmt as c_int;
                assert!(ffi::av_frame_get_buffer(f, 0) >= 0);
            }
            scaler
                .scale_frame(
                    src.as_ptr(),
                    dst.as_mut_ptr(),
                    ffi::AVCOL_SPC_RGB,
                    ffi::AVCOL_RANGE_JPEG,
                    dst_cs,
                    dst_range,
                    ffi::SWS_AREA as c_int,
                )
                .expect("sws scale_frame");
        }
    }
}
