use std::ffi::c_int;
use std::io::Write;
use std::os::unix::fs::FileExt;
use std::ptr;
use std::sync::Arc;

use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::ResizeImageSpec;
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, ffi, rational, to_cstring, AvCodecCtx, AvDict,
    AvFormatInput, AvFrame, AvPacket, OpenInput, SwsScaler,
};

const DEFAULT_QUALITY: i32 = 85;
const DEFAULT_MAX_PIXELS: i64 = 64_000_000;
const MAX_DECODE_PACKETS: usize = 64;
const MAX_DIRECT_FILE_IMAGE_BYTES: u64 = 16 * 1024 * 1024;

/// Matches FFmpeg's `#define FF_QP2LAMBDA 118` (not included in bindgen allowlist).
const QP2LAMBDA: c_int = 118;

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

/// Detects still-image codec directly from magic bytes for JPEG, PNG, and
/// non-animated WebP so single-frame decode can bypass `AVFormatContext` and
/// `avformat_find_stream_info`'s redundant probe decode.
fn detect_direct_image_codec(bytes: &[u8]) -> Option<ffi::AVCodecID> {
    if bytes.len() >= 3 && bytes[0] == 0xFF && bytes[1] == 0xD8 && bytes[2] == 0xFF {
        return Some(ffi::AV_CODEC_ID_MJPEG);
    }
    if bytes.len() >= 8 && &bytes[0..8] == b"\x89PNG\r\n\x1a\n" {
        return Some(ffi::AV_CODEC_ID_PNG);
    }
    if bytes.len() >= 16 && &bytes[0..4] == b"RIFF" && &bytes[8..12] == b"WEBP" {
        // Animated WebP (VP8X with animation flag bit 1) falls back to demuxer.
        if bytes.len() >= 21 && &bytes[12..16] == b"VP8X" && (bytes[20] & 0x02) != 0 {
            return None;
        }
        return Some(ffi::AV_CODEC_ID_WEBP);
    }
    None
}

/// Parses image width/height from JPEG/PNG/WebP headers for pre-allocation
/// pixel-bomb enforcement on the direct-codec fast path.
fn parse_image_header_dims(codec_id: ffi::AVCodecID, bytes: &[u8]) -> Option<(i32, i32)> {
    match codec_id {
        ffi::AV_CODEC_ID_PNG => {
            if bytes.len() < 24 || &bytes[12..16] != b"IHDR" {
                return None;
            }
            let w = u32::from_be_bytes(bytes[16..20].try_into().ok()?);
            let h = u32::from_be_bytes(bytes[20..24].try_into().ok()?);
            if w == 0 || h == 0 || w > i32::MAX as u32 || h > i32::MAX as u32 {
                return None;
            }
            Some((w as i32, h as i32))
        }
        ffi::AV_CODEC_ID_MJPEG => {
            let mut pos = 2usize;
            while pos + 1 < bytes.len() {
                if bytes[pos] != 0xFF {
                    return None;
                }
                while pos < bytes.len() && bytes[pos] == 0xFF {
                    pos += 1;
                }
                if pos >= bytes.len() {
                    return None;
                }
                let marker = bytes[pos];
                pos += 1;
                if marker == 0xD9 || marker == 0xDA || marker == 0x00 {
                    return None;
                }
                if matches!(marker, 0x01 | 0xD0..=0xD8) {
                    continue;
                }
                if pos + 2 > bytes.len() {
                    return None;
                }
                let seg_len = u16::from_be_bytes([bytes[pos], bytes[pos + 1]]) as usize;
                if seg_len < 2 || pos + seg_len > bytes.len() {
                    return None;
                }
                if matches!(
                    marker,
                    0xC0..=0xC3 | 0xC5..=0xC7 | 0xC9..=0xCB | 0xCD..=0xCF
                ) && seg_len >= 7
                {
                    let h = u16::from_be_bytes([bytes[pos + 3], bytes[pos + 4]]) as i32;
                    let w = u16::from_be_bytes([bytes[pos + 5], bytes[pos + 6]]) as i32;
                    if w > 0 && h > 0 {
                        return Some((w, h));
                    }
                    return None;
                }
                pos += seg_len;
            }
            None
        }
        ffi::AV_CODEC_ID_WEBP => {
            if bytes.len() < 25 || &bytes[0..4] != b"RIFF" || &bytes[8..12] != b"WEBP" {
                return None;
            }
            match &bytes[12..16] {
                b"VP8 " if bytes.len() >= 30 && bytes[23..26] == [0x9D, 0x01, 0x2A] => {
                    let w = (u16::from_le_bytes([bytes[26], bytes[27]]) & 0x3FFF) as i32;
                    let h = (u16::from_le_bytes([bytes[28], bytes[29]]) & 0x3FFF) as i32;
                    if w > 0 && h > 0 {
                        Some((w, h))
                    } else {
                        None
                    }
                }
                b"VP8L" if bytes.len() >= 25 && bytes[20] == 0x2F => {
                    let bits = u32::from_le_bytes([bytes[21], bytes[22], bytes[23], bytes[24]]);
                    let w = ((bits & 0x3FFF) + 1) as i32;
                    let h = (((bits >> 14) & 0x3FFF) + 1) as i32;
                    Some((w, h))
                }
                b"VP8X" if bytes.len() >= 30 => {
                    let w = 1
                        + (bytes[24] as i32
                            | ((bytes[25] as i32) << 8)
                            | ((bytes[26] as i32) << 16));
                    let h = 1
                        + (bytes[27] as i32
                            | ((bytes[28] as i32) << 8)
                            | ((bytes[29] as i32) << 16));
                    if w > 0 && h > 0 {
                        Some((w, h))
                    } else {
                        None
                    }
                }
                _ => None,
            }
        }
        _ => None,
    }
}

/// Reports whether a decoded frame already matches the target encoder dimensions,
/// pixel format, and color space/range so `SwsScaler` and `dst_frame` can be skipped.
#[allow(clippy::too_many_arguments)]
fn frame_matches_target(
    frame_w: i32,
    frame_h: i32,
    frame_fmt: ffi::AVPixelFormat,
    src_cs: ffi::AVColorSpace,
    src_range: ffi::AVColorRange,
    dst_w: i32,
    dst_h: i32,
    dst_fmt: ffi::AVPixelFormat,
    dst_cs: ffi::AVColorSpace,
    dst_range: ffi::AVColorRange,
) -> bool {
    if frame_w != dst_w || frame_h != dst_h || frame_fmt != dst_fmt {
        return false;
    }
    if dst_fmt == ffi::AV_PIX_FMT_RGBA {
        return true;
    }
    let cs_ok = src_cs == ffi::AVCOL_SPC_UNSPECIFIED
        || src_cs == dst_cs
        || (dst_cs == ffi::AVCOL_SPC_BT470BG && src_cs == ffi::AVCOL_SPC_SMPTE170M);
    let range_ok = src_range == ffi::AVCOL_RANGE_UNSPECIFIED || src_range == dst_range;
    cs_ok && range_ok
}

/// Attempts direct single-packet libavcodec decode for known JPEG/PNG/WebP byte
/// buffers, bypassing `AVFormatContext` allocation, 256 KiB AVIO buffer setup,
/// container probing, and `avformat_find_stream_info`'s double-decode.
/// Returns `Ok(None)` to request clean fallback to `AvFormatInput::open`.
fn try_direct_decode_bytes(
    bytes: &[u8],
    max_pixels: i64,
    cancel: &CancelState,
) -> Result<Option<(AvFrame, ffi::AVColorSpace, ffi::AVColorRange)>, JobResult> {
    if cancel.is_canceled_or_shutdown() {
        return Err(JobResult::canceled(0));
    }
    if bytes.is_empty() || bytes.len() > (c_int::MAX as usize) {
        return Ok(None);
    }
    let Some(codec_id) = detect_direct_image_codec(bytes) else {
        return Ok(None);
    };
    if let Some((hdr_w, hdr_h)) = parse_image_header_dims(codec_id, bytes) {
        if let Err(msg) = validate_pixel_budget(hdr_w, hdr_h, max_pixels) {
            return Err(JobResult::error("pixel_bomb", false, msg));
        }
    }

    let vdec = unsafe { ffi::avcodec_find_decoder(codec_id) };
    if vdec.is_null() {
        return Ok(None);
    }
    let Some(mut vdec_ctx) = AvCodecCtx::alloc(vdec) else {
        return Err(JobResult::error(
            "oom",
            false,
            "failed to alloc image decoder context",
        ));
    };
    let pixel_limit = if max_pixels <= 0 {
        DEFAULT_MAX_PIXELS
    } else {
        max_pixels
    };
    unsafe {
        (*vdec_ctx.as_mut_ptr()).thread_count = 1;
        (*vdec_ctx.as_mut_ptr()).max_pixels = pixel_limit;
    }
    if unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) } < 0 {
        return Ok(None);
    }

    let Some(mut pkt) = AvPacket::alloc() else {
        return Err(JobResult::error("oom", false, "failed to allocate AVPacket"));
    };
    let Some(mut frame) = AvFrame::alloc() else {
        return Err(JobResult::error("oom", false, "failed to allocate AVFrame"));
    };

    // av_new_packet allocates size + AV_INPUT_BUFFER_PADDING_SIZE zeroed tail bytes.
    if unsafe { ffi::av_new_packet(pkt.as_mut_ptr(), bytes.len() as c_int) } < 0 {
        return Err(JobResult::error(
            "oom",
            false,
            "failed to allocate image packet buffer",
        ));
    }
    unsafe {
        ptr::copy_nonoverlapping(bytes.as_ptr(), (*pkt.as_ptr()).data, bytes.len());
    }

    let send_rc = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), pkt.as_ptr()) };
    pkt.unref();
    if send_rc < 0 {
        return Ok(None);
    }

    let mut recv_rc =
        unsafe { ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), frame.as_mut_ptr()) };
    if recv_rc == av_err_eagain() {
        let _ = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), ptr::null()) };
        recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), frame.as_mut_ptr()) };
    }
    if recv_rc != 0 {
        return Ok(None);
    }

    let (cs, cr) = unsafe {
        let f = &*frame.as_ptr();
        (f.colorspace, f.color_range)
    };
    Ok(Some((frame, cs, cr)))
}

fn read_regular_file_if_direct_image(file: &std::fs::File) -> Option<Vec<u8>> {
    let meta = file.metadata().ok()?;
    if !meta.is_file() {
        return None;
    }
    let size = meta.len();
    if size < 16 || size > MAX_DIRECT_FILE_IMAGE_BYTES {
        return None;
    }
    let mut hdr = [0u8; 32];
    let n = file.read_at(&mut hdr, 0).ok()?;
    detect_direct_image_codec(&hdr[..n])?;

    let total = size as usize;
    let mut buf = vec![0u8; total];
    let mut off = 0usize;
    while off < total {
        match file.read_at(&mut buf[off..], off as u64) {
            Ok(0) => return None,
            Ok(read) => off += read,
            Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(_) => return None,
        }
    }
    Some(buf)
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

fn decode_via_avformat(
    in_source: Option<JobInput>,
    max_pixels: i64,
    cancel: &Arc<CancelState>,
) -> Result<(AvFrame, ffi::AVColorSpace, ffi::AVColorRange), JobResult> {
    let mut ifmt = AvFormatInput::open(OpenInput::from_job_input("", "", in_source), cancel)?;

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
        return Err(JobResult::error(
            "invalid_stream",
            true,
            "no image stream found",
        ));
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
            return Err(JobResult::error("pixel_bomb", false, msg));
        }
    }

    let vdec = unsafe { ffi::avcodec_find_decoder(vdec_id) };
    if vdec.is_null() {
        return Err(JobResult::error(
            "unsupported",
            true,
            format!("image decoder not found for codec_id {}", vdec_id as i32),
        ));
    }

    let mut vdec_ctx = AvCodecCtx::alloc(vdec)
        .ok_or_else(|| JobResult::error("oom", false, "failed to alloc image decoder context"))?;
    let par_err = unsafe {
        ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar)
    };
    if par_err < 0 {
        return Err(JobResult::error(
            "image_dec_init_failed",
            true,
            format!("parameters_to_context failed: {}", av_err_string(par_err)),
        ));
    }
    let pixel_limit = if max_pixels <= 0 {
        DEFAULT_MAX_PIXELS
    } else {
        max_pixels
    };
    unsafe {
        (*vdec_ctx.as_mut_ptr()).thread_count = 1;
        (*vdec_ctx.as_mut_ptr()).max_pixels = pixel_limit;
    }

    let dec_open_err = unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
    if dec_open_err < 0 {
        return Err(JobResult::error(
            "image_dec_open_failed",
            true,
            format!("open image decoder failed: {}", av_err_string(dec_open_err)),
        ));
    }

    let mut pkt = AvPacket::alloc()
        .ok_or_else(|| JobResult::error("oom", false, "failed to allocate AVPacket"))?;
    let mut frame = AvFrame::alloc()
        .ok_or_else(|| JobResult::error("oom", false, "failed to allocate AVFrame"))?;

    match decode_single_frame(
        fmt_ptr,
        vidx,
        vdec_ctx.as_mut_ptr(),
        &mut pkt,
        &mut frame,
        cancel,
    )? {
        true => {}
        false => {
            return Err(JobResult::error(
                "decode_failed",
                true,
                "no decodable image frame in input",
            ));
        }
    }

    let (color_space, color_range) = unsafe {
        let f = &*frame.as_ptr();
        let par = &*(*in_vstream).codecpar;
        (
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
    Ok((frame, color_space, color_range))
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

    // Fast-path: direct codec decode for known JPEG/PNG/WebP magic bytes without
    // allocating AVFormatContext/AVIO or running avformat_find_stream_info.
    let decoded = match in_source {
        Some(JobInput::Slab(slab)) => {
            match try_direct_decode_bytes(slab.as_slice(), max_pixels, cancel) {
                Ok(Some(res)) => Ok(res),
                Ok(None) => decode_via_avformat(Some(JobInput::Slab(slab)), max_pixels, cancel),
                Err(err) => Err(err),
            }
        }
        Some(JobInput::File(file)) => {
            if let Some(bytes) = read_regular_file_if_direct_image(&file) {
                match try_direct_decode_bytes(&bytes, max_pixels, cancel) {
                    Ok(Some(res)) => Ok(res),
                    Ok(None) => decode_via_avformat(Some(JobInput::File(file)), max_pixels, cancel),
                    Err(err) => Err(err),
                }
            } else {
                decode_via_avformat(Some(JobInput::File(file)), max_pixels, cancel)
            }
        }
        None => decode_via_avformat(None, max_pixels, cancel),
    };
    let (mut frame, color_space, color_range) = match decoded {
        Ok(res) => res,
        Err(res) => return res,
    };

    let (frame_w, frame_h, frame_fmt) = unsafe {
        let f = &*frame.as_ptr();
        (f.width, f.height, f.format as ffi::AVPixelFormat)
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

    let Some(mut enc_pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate encoder AVPacket");
    };

    // Fast-path: skip SwsScaler and dst_frame allocation when decoded frame already
    // matches target geometry, pixel format, and color space/range.
    let skip_scale = frame_matches_target(
        frame_w,
        frame_h,
        frame_fmt,
        color_space,
        color_range,
        dst_w,
        dst_h,
        dst_pix_fmt,
        dst_color_space,
        dst_color_range,
    ) && unsafe { ffi::av_frame_make_writable(frame.as_mut_ptr()) } == 0;

    let send_err = if skip_scale {
        unsafe {
            let f = frame.as_mut_ptr();
            (*f).pts = 0;
            (*f).pict_type = ffi::AV_PICTURE_TYPE_NONE;
            (*f).sample_aspect_ratio = rational(1, 1);
            (*f).colorspace = dst_color_space;
            (*f).color_range = dst_color_range;
            if fmt_norm == "jpeg" {
                (*f).quality = qscale * QP2LAMBDA;
            }
        }
        let err = unsafe { ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), frame.as_ptr()) };
        frame.unref();
        err
    } else {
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
        let err = unsafe { ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), dst_frame.as_ptr()) };
        dst_frame.unref();
        err
    };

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

    #[test]
    fn detect_direct_image_codec_and_header_dims() {
        // Minimal PNG header with IHDR 640x480.
        let mut png = Vec::new();
        png.extend_from_slice(b"\x89PNG\r\n\x1a\n");
        png.extend_from_slice(&13u32.to_be_bytes());
        png.extend_from_slice(b"IHDR");
        png.extend_from_slice(&640u32.to_be_bytes());
        png.extend_from_slice(&480u32.to_be_bytes());
        assert_eq!(detect_direct_image_codec(&png), Some(ffi::AV_CODEC_ID_PNG));
        assert_eq!(
            parse_image_header_dims(ffi::AV_CODEC_ID_PNG, &png),
            Some((640, 480))
        );

        // Minimal JPEG header with APP0 + SOF0 1920x1080.
        let jpeg: &[u8] = &[
            0xFF, 0xD8, // SOI
            0xFF, 0xE0, 0x00, 0x04, 0x00, 0x00, // APP0 len=4
            0xFF, 0xC0, 0x00, 0x0B, 0x08, // SOF0 len=11, precision=8
            0x04, 0x38, // height = 1080
            0x07, 0x80, // width = 1920
            0x03, 0x01, 0x11, 0x00,
        ];
        assert_eq!(
            detect_direct_image_codec(jpeg),
            Some(ffi::AV_CODEC_ID_MJPEG)
        );
        assert_eq!(
            parse_image_header_dims(ffi::AV_CODEC_ID_MJPEG, jpeg),
            Some((1920, 1080))
        );

        // Static WebP VP8X 800x600 vs animated WebP VP8X (falls back to demuxer).
        let mut webp = vec![0u8; 30];
        webp[0..4].copy_from_slice(b"RIFF");
        webp[8..12].copy_from_slice(b"WEBP");
        webp[12..16].copy_from_slice(b"VP8X");
        let w_m1: u32 = 800 - 1;
        let h_m1: u32 = 600 - 1;
        webp[24..27].copy_from_slice(&w_m1.to_le_bytes()[0..3]);
        webp[27..30].copy_from_slice(&h_m1.to_le_bytes()[0..3]);
        assert_eq!(
            detect_direct_image_codec(&webp),
            Some(ffi::AV_CODEC_ID_WEBP)
        );
        assert_eq!(
            parse_image_header_dims(ffi::AV_CODEC_ID_WEBP, &webp),
            Some((800, 600))
        );
        webp[20] = 0x02; // animation flag
        assert_eq!(detect_direct_image_codec(&webp), None);

        // Unknown / truncated inputs return None cleanly.
        assert_eq!(detect_direct_image_codec(b"GIF89a"), None);
        assert_eq!(parse_image_header_dims(ffi::AV_CODEC_ID_PNG, b"\x89PNG"), None);
    }

    #[test]
    fn frame_matches_target_skips_scaler_only_when_exact() {
        assert!(frame_matches_target(
            320,
            180,
            ffi::AV_PIX_FMT_YUVJ420P,
            ffi::AVCOL_SPC_UNSPECIFIED,
            ffi::AVCOL_RANGE_JPEG,
            320,
            180,
            ffi::AV_PIX_FMT_YUVJ420P,
            ffi::AVCOL_SPC_BT470BG,
            ffi::AVCOL_RANGE_JPEG,
        ));
        assert!(!frame_matches_target(
            640,
            360,
            ffi::AV_PIX_FMT_YUVJ420P,
            ffi::AVCOL_SPC_BT470BG,
            ffi::AVCOL_RANGE_JPEG,
            320,
            180,
            ffi::AV_PIX_FMT_YUVJ420P,
            ffi::AVCOL_SPC_BT470BG,
            ffi::AVCOL_RANGE_JPEG,
        ));
        assert!(!frame_matches_target(
            320,
            180,
            ffi::AV_PIX_FMT_YUV420P,
            ffi::AVCOL_SPC_BT709,
            ffi::AVCOL_RANGE_MPEG,
            320,
            180,
            ffi::AV_PIX_FMT_YUV420P,
            ffi::AVCOL_SPC_BT470BG,
            ffi::AVCOL_RANGE_MPEG,
        ));
        assert!(frame_matches_target(
            100,
            100,
            ffi::AV_PIX_FMT_RGBA,
            ffi::AVCOL_SPC_UNSPECIFIED,
            ffi::AVCOL_RANGE_UNSPECIFIED,
            100,
            100,
            ffi::AV_PIX_FMT_RGBA,
            ffi::AVCOL_SPC_RGB,
            ffi::AVCOL_RANGE_JPEG,
        ));
    }
}
