use std::ffi::{c_int, c_void};
use std::fs::File;
use std::io::Write;
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Deserializer};

use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, ffi, rational, to_cstring, AvCodecCtx, AvDict,
    AvFilterGraph, AvFormatInput, AvFrame, AvPacket,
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

fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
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

pub fn parse_resize_image_spec(v: serde_json::Value) -> Result<ResizeImageSpec, serde_json::Error> {
    serde_json::from_value(v)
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

/// Decodes a single image from `in_file`, downscales via `libavfilter` SIMD `scale=flags=area`,
/// encodes to JPEG/WebP/PNG, and writes the encoded image directly to `out_file`.
pub fn run_resize_image(
    spec: &ResizeImageSpec,
    in_file: Option<File>,
    mut out_file: File,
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

    let open_job = JobStartPayload {
        job_id: spec.job_id.clone(),
        input_mode: "demux_stream".to_string(),
        ..Default::default()
    };
    let mut ifmt = match AvFormatInput::open(&open_job, in_file, cancel) {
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

    let (frame_w, frame_h, frame_fmt, frame_sar, color_space, color_range) = unsafe {
        let f = &*frame.as_ptr();
        let par = &*(*in_vstream).codecpar;
        (
            f.width,
            f.height,
            f.format,
            f.sample_aspect_ratio,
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
    let target_pixfmt = match fmt_norm {
        "webp" => "yuv420p",
        "png" => "rgba",
        _ => "yuvj420p",
    };

    let Some(mut graph) = AvFilterGraph::alloc() else {
        return JobResult::error("oom", false, "failed to allocate AVFilterGraph");
    };
    unsafe {
        (*graph.as_mut_ptr()).nb_threads = 2;
    }

    let buf_name = to_cstring("buffer").unwrap();
    let sink_name = to_cstring("buffersink").unwrap();
    let buffersrc = unsafe { ffi::avfilter_get_by_name(buf_name.as_ptr()) };
    let buffersink = unsafe { ffi::avfilter_get_by_name(sink_name.as_ptr()) };
    if buffersrc.is_null() || buffersink.is_null() {
        return JobResult::error(
            "filter_init_failed",
            true,
            "buffer/buffersink filters unavailable",
        );
    }

    let in_label = to_cstring("in").unwrap();
    let out_label = to_cstring("out").unwrap();
    let src_ctx = unsafe {
        ffi::avfilter_graph_alloc_filter(graph.as_mut_ptr(), buffersrc, in_label.as_ptr())
    };
    if src_ctx.is_null() {
        return JobResult::error("oom", false, "failed to alloc buffer filter");
    }

    let par = unsafe { ffi::av_buffersrc_parameters_alloc() };
    if par.is_null() {
        return JobResult::error("oom", false, "failed to alloc AVBufferSrcParameters");
    }
    let set_err = unsafe {
        (*par).format = frame_fmt;
        (*par).time_base = rational(1, 25);
        (*par).width = frame_w;
        (*par).height = frame_h;
        (*par).sample_aspect_ratio = frame_sar;
        (*par).frame_rate = rational(25, 1);
        ffi::goby_buffersrc_set_color(par, color_space, color_range);
        let rc = ffi::av_buffersrc_parameters_set(src_ctx, par);
        ffi::av_free(par as *mut c_void);
        rc
    };
    if set_err < 0 {
        return JobResult::error(
            "filter_init_failed",
            true,
            format!("buffersrc_parameters_set failed: {}", av_err_string(set_err)),
        );
    }

    let init_err = unsafe { ffi::avfilter_init_str(src_ctx, ptr::null()) };
    if init_err < 0 {
        return JobResult::error(
            "filter_init_failed",
            true,
            format!("buffersrc init failed: {}", av_err_string(init_err)),
        );
    }

    let mut sink_ctx: *mut ffi::AVFilterContext = ptr::null_mut();
    let sink_err = unsafe {
        ffi::avfilter_graph_create_filter(
            &mut sink_ctx,
            buffersink,
            out_label.as_ptr(),
            ptr::null(),
            ptr::null_mut(),
            graph.as_mut_ptr(),
        )
    };
    if sink_err < 0 {
        return JobResult::error(
            "filter_init_failed",
            true,
            format!("buffersink create failed: {}", av_err_string(sink_err)),
        );
    }

    let mut outputs = unsafe { ffi::avfilter_inout_alloc() };
    let mut inputs = unsafe { ffi::avfilter_inout_alloc() };
    if outputs.is_null() || inputs.is_null() {
        unsafe {
            ffi::avfilter_inout_free(&mut outputs);
            ffi::avfilter_inout_free(&mut inputs);
        }
        return JobResult::error("oom", false, "failed to alloc AVFilterInOut");
    }
    unsafe {
        (*outputs).name = ffi::av_strdup(in_label.as_ptr());
        (*outputs).filter_ctx = src_ctx;
        (*outputs).pad_idx = 0;
        (*outputs).next = ptr::null_mut();

        (*inputs).name = ffi::av_strdup(out_label.as_ptr());
        (*inputs).filter_ctx = sink_ctx;
        (*inputs).pad_idx = 0;
        (*inputs).next = ptr::null_mut();
    }
    if unsafe { (*outputs).name.is_null() || (*inputs).name.is_null() } {
        unsafe {
            ffi::avfilter_inout_free(&mut inputs);
            ffi::avfilter_inout_free(&mut outputs);
        }
        return JobResult::error("oom", false, "failed to duplicate filter pad names");
    }

    let filter_descr = format!(
        "scale=w={}:h={}:flags=area,format={}",
        dst_w, dst_h, target_pixfmt
    );
    let descr_cstr = to_cstring(&filter_descr).unwrap();
    let parse_err = unsafe {
        ffi::avfilter_graph_parse_ptr(
            graph.as_mut_ptr(),
            descr_cstr.as_ptr(),
            &mut inputs,
            &mut outputs,
            ptr::null_mut(),
        )
    };
    unsafe {
        ffi::avfilter_inout_free(&mut inputs);
        ffi::avfilter_inout_free(&mut outputs);
    }
    if parse_err < 0 {
        return JobResult::error(
            "filter_init_failed",
            true,
            format!(
                "image filter graph '{}' parse failed: {}",
                filter_descr,
                av_err_string(parse_err)
            ),
        );
    }

    let cfg_err = unsafe { ffi::avfilter_graph_config(graph.as_mut_ptr(), ptr::null_mut()) };
    if cfg_err < 0 {
        return JobResult::error(
            "filter_init_failed",
            true,
            format!(
                "image filter graph '{}' config failed: {}",
                filter_descr,
                av_err_string(cfg_err)
            ),
        );
    }

    let Some(mut enc_ctx) = AvCodecCtx::alloc(enc) else {
        return JobResult::error("oom", false, "failed to alloc image encoder context");
    };
    let qscale = quality_to_mjpeg_qscale(quality);
    let mut enc_opts = AvDict::new();
    unsafe {
        let ctx = enc_ctx.as_mut_ptr();
        (*ctx).width = ffi::av_buffersink_get_w(sink_ctx);
        (*ctx).height = ffi::av_buffersink_get_h(sink_ctx);
        (*ctx).pix_fmt = ffi::av_buffersink_get_format(sink_ctx) as ffi::AVPixelFormat;
        (*ctx).sample_aspect_ratio = ffi::av_buffersink_get_sample_aspect_ratio(sink_ctx);
        (*ctx).time_base = rational(1, 25);
        (*ctx).thread_count = 1;
        match fmt_norm {
            "jpeg" => {
                (*ctx).color_range = ffi::AVCOL_RANGE_JPEG;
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

    let Some(mut filt_frame) = AvFrame::alloc() else {
        return JobResult::error("oom", false, "failed to allocate filter AVFrame");
    };
    let Some(mut enc_pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate encoder AVPacket");
    };

    unsafe {
        let f = frame.as_mut_ptr();
        (*f).pts = 0;
        (*f).pict_type = ffi::AV_PICTURE_TYPE_NONE;
    }
    let push_err = unsafe {
        ffi::av_buffersrc_add_frame_flags(
            src_ctx,
            frame.as_mut_ptr(),
            (ffi::AV_BUFFERSRC_FLAG_KEEP_REF | ffi::AV_BUFFERSRC_FLAG_PUSH) as c_int,
        )
    };
    if push_err < 0 {
        return JobResult::error(
            "filter_failed",
            true,
            format!("buffersrc_add_frame failed: {}", av_err_string(push_err)),
        );
    }

    let pull_err = unsafe { ffi::av_buffersink_get_frame(sink_ctx, filt_frame.as_mut_ptr()) };
    if pull_err < 0 {
        return JobResult::error(
            "filter_failed",
            true,
            format!("buffersink_get_frame failed: {}", av_err_string(pull_err)),
        );
    }

    unsafe {
        let f = filt_frame.as_mut_ptr();
        (*f).pts = 0;
        (*f).pict_type = ffi::AV_PICTURE_TYPE_NONE;
        if fmt_norm == "jpeg" {
            (*f).quality = qscale * QP2LAMBDA;
        }
    }
    let send_err = unsafe { ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), filt_frame.as_ptr()) };
    filt_frame.unref();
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
        let minimal = parse_resize_image_spec(serde_json::json!({})).unwrap();
        assert_eq!(minimal.job_id, "");
        assert_eq!(minimal.target_width, 0);
        assert_eq!(minimal.target_height, 0);
        assert_eq!(minimal.quality, 85);
        assert_eq!(minimal.output_format, "jpeg");
        assert_eq!(minimal.max_pixels, 64_000_000);

        let with_nulls = parse_resize_image_spec(serde_json::json!({
            "job_id": "img-1",
            "target_width": 480,
            "target_height": null,
            "quality": null,
            "output_format": null,
            "max_pixels": null
        }))
        .unwrap();
        assert_eq!(with_nulls.job_id, "img-1");
        assert_eq!(with_nulls.target_width, 480);
        assert_eq!(with_nulls.target_height, 0);
        assert_eq!(with_nulls.quality, 85);
        assert_eq!(with_nulls.output_format, "jpeg");
        assert_eq!(with_nulls.max_pixels, 64_000_000);

        let explicit = parse_resize_image_spec(serde_json::json!({
            "job_id": "img-2",
            "target_width": 720,
            "target_height": 1080,
            "quality": 90,
            "output_format": "webp",
            "max_pixels": 16_000_000
        }))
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
}
