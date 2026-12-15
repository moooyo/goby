use std::ffi::c_int;
use std::ptr;

use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_exit, av_err_string, av_err_unknown, av_inv_q, av_nopts, ffi,
    rational, to_cstring, AvBufferRef, AvCodecCtx, AvDict, AvPacket,
};
use goby_mediaframe::{CmafFileOutput, Codec, SampleInput, TrackConfig, VideoColorInfo, NOPTS};
use goby_placebo::{
    validate_output_pool_sw_format, AssOverlayRenderer, GpuBitmapOverlayCache, OutputPoolKey,
    OutputPoolKind, PipelineMode, PlaceboPreset, RenderRequest,
};
use crate::hw::PersistentHwState;
use crate::session::CachedPlaceboVideoState;

use super::bitmap_sub::BitmapSubtitleBurner;
use super::color::{is_hdr_source, is_hlg_source, should_preserve_hdr};
use super::cpu_pipe::CpuVideoPipeline;
use super::pipeline::{resolve_chunk_duration_ms, resolve_first_chunk_duration_ms};

/// Resolves a safe encoder framerate clamped to `[1, 120]` fps.
/// When VFR containers (such as MKV with `1000/1` timebase) report `r_fps > 120`,
/// falls back to `avg_frame_rate` clamped to `[1, 120]` so `gop_size` and HW VBV
/// rate control never blow up.
pub fn resolve_clamped_framerate(
    sink_fr: ffi::AVRational,
    guessed_fr: ffi::AVRational,
    avg_fr: ffi::AVRational,
) -> ffi::AVRational {
    let fps_of = |q: ffi::AVRational| -> Option<f64> {
        if q.num > 0 && q.den > 0 {
            let v = (q.num as f64) / (q.den as f64);
            if v.is_finite() && v > 0.0 {
                return Some(v);
            }
        }
        None
    };

    if let Some(fps) = fps_of(sink_fr) {
        if (1.0..=120.0).contains(&fps) {
            return sink_fr;
        }
    }
    if let Some(fps) = fps_of(guessed_fr) {
        if (1.0..=120.0).contains(&fps) {
            return guessed_fr;
        }
    }
    if let Some(avg_fps) = fps_of(avg_fr) {
        if avg_fps > 120.0 {
            return rational(120, 1);
        }
        if avg_fps < 1.0 {
            return rational(1, 1);
        }
        return avg_fr;
    }
    if let Some(fps) = fps_of(sink_fr).or_else(|| fps_of(guessed_fr)) {
        if fps > 120.0 {
            return rational(120, 1);
        }
        return rational(1, 1);
    }
    rational(30, 1)
}

fn scale_av_rational_u16(q: ffi::AVRational, scale: i64) -> u16 {
    if q.den <= 0 || q.num <= 0 {
        return 0;
    }
    let v = ((q.num as i128) * (scale as i128) + (q.den as i128) / 2) / (q.den as i128);
    v.clamp(0, u16::MAX as i128) as u16
}

fn scale_av_rational_u32(q: ffi::AVRational, scale: i64) -> u32 {
    if q.den <= 0 || q.num <= 0 {
        return 0;
    }
    let v = ((q.num as i128) * (scale as i128) + (q.den as i128) / 2) / (q.den as i128);
    v.clamp(0, u32::MAX as i128) as u32
}

/// Extracts static HDR10 mastering display (`mdcv`, 24 bytes) and content light
/// level (`clli`, 4 bytes) ISO-BMFF payloads from the input stream `codecpar`
/// (or decoded `first_frame` SEI fallback) for `PreserveHDR` CMAF init segments.
unsafe fn extract_hdr_static_side_data(
    in_par: *const ffi::AVCodecParameters,
    first_frame: *const ffi::AVFrame,
) -> (Option<[u8; 24]>, Option<[u8; 4]>) {
    let find_sd = |pkt_sd_type: ffi::AVPacketSideDataType,
                   frame_sd_type: ffi::AVFrameSideDataType|
     -> Option<(*const u8, usize)> {
        if !in_par.is_null()
            && !(*in_par).coded_side_data.is_null()
            && (*in_par).nb_coded_side_data > 0
        {
            let in_sd = ffi::av_packet_side_data_get(
                (*in_par).coded_side_data,
                (*in_par).nb_coded_side_data,
                pkt_sd_type,
            );
            if !in_sd.is_null() && !(*in_sd).data.is_null() && ((*in_sd).size as usize) > 0 {
                return Some(((*in_sd).data, (*in_sd).size as usize));
            }
        }
        if !first_frame.is_null() {
            let f_sd = ffi::av_frame_get_side_data(first_frame, frame_sd_type);
            if !f_sd.is_null() && !(*f_sd).data.is_null() && ((*f_sd).size as usize) > 0 {
                return Some(((*f_sd).data, (*f_sd).size as usize));
            }
        }
        None
    };

    let mdcv = find_sd(
        ffi::AV_PKT_DATA_MASTERING_DISPLAY_METADATA,
        ffi::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA,
    )
    .and_then(|(ptr, size)| {
        if size < std::mem::size_of::<ffi::AVMasteringDisplayMetadata>() {
            return None;
        }
        let m = &*(ptr as *const ffi::AVMasteringDisplayMetadata);
        if m.has_primaries == 0 || m.has_luminance == 0 {
            return None;
        }
        // SMPTE ST 2086 / ISO-BMFF `mdcv` primary order is G (1), B (2), R (0).
        let mut out = [0u8; 24];
        let primaries_order = [1usize, 2, 0];
        let mut off = 0usize;
        for idx in primaries_order {
            let x = scale_av_rational_u16(m.display_primaries[idx][0], 50_000);
            let y = scale_av_rational_u16(m.display_primaries[idx][1], 50_000);
            out[off..off + 2].copy_from_slice(&x.to_be_bytes());
            out[off + 2..off + 4].copy_from_slice(&y.to_be_bytes());
            off += 4;
        }
        let wx = scale_av_rational_u16(m.white_point[0], 50_000);
        let wy = scale_av_rational_u16(m.white_point[1], 50_000);
        out[12..14].copy_from_slice(&wx.to_be_bytes());
        out[14..16].copy_from_slice(&wy.to_be_bytes());
        let max_l = scale_av_rational_u32(m.max_luminance, 10_000);
        let min_l = scale_av_rational_u32(m.min_luminance, 10_000);
        out[16..20].copy_from_slice(&max_l.to_be_bytes());
        out[20..24].copy_from_slice(&min_l.to_be_bytes());
        Some(out)
    });

    let clli = find_sd(
        ffi::AV_PKT_DATA_CONTENT_LIGHT_LEVEL,
        ffi::AV_FRAME_DATA_CONTENT_LIGHT_LEVEL,
    )
    .and_then(|(ptr, size)| {
        if size < std::mem::size_of::<ffi::AVContentLightMetadata>() {
            return None;
        }
        let c = &*(ptr as *const ffi::AVContentLightMetadata);
        if c.MaxCLL == 0 && c.MaxFALL == 0 {
            return None;
        }
        let mut out = [0u8; 4];
        out[0..2].copy_from_slice(&(c.MaxCLL.min(u16::MAX as u32) as u16).to_be_bytes());
        out[2..4].copy_from_slice(&(c.MaxFALL.min(u16::MAX as u32) as u16).to_be_bytes());
        Some(out)
    });

    (mdcv, clli)
}

pub fn resolve_video_encoder_name(codec: &str, encode_backend: &str) -> Option<&'static str> {
    let is_sw = encode_backend.is_empty() || encode_backend.eq_ignore_ascii_case("software");
    if is_sw {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("libx264");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("libx265");
        }
        if codec.eq_ignore_ascii_case("av1") {
            return Some("libsvtav1");
        }
        if codec.eq_ignore_ascii_case("vp9") {
            return Some("libvpx-vp9");
        }
        if codec.eq_ignore_ascii_case("mpeg4") {
            return Some("mpeg4");
        }
        return None;
    }
    if encode_backend.eq_ignore_ascii_case("vaapi") {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("h264_vaapi");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("hevc_vaapi");
        }
        if codec.eq_ignore_ascii_case("av1") {
            return Some("av1_vaapi");
        }
        return None;
    }
    if encode_backend.eq_ignore_ascii_case("nvenc") || encode_backend.eq_ignore_ascii_case("cuda") {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("h264_nvenc");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("hevc_nvenc");
        }
        if codec.eq_ignore_ascii_case("av1") {
            return Some("av1_nvenc");
        }
        return None;
    }
    if encode_backend.eq_ignore_ascii_case("qsv") {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("h264_qsv");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("hevc_qsv");
        }
        if codec.eq_ignore_ascii_case("av1") {
            return Some("av1_qsv");
        }
        return None;
    }
    if encode_backend.eq_ignore_ascii_case("videotoolbox") {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("h264_videotoolbox");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("hevc_videotoolbox");
        }
        return None;
    }
    if encode_backend.eq_ignore_ascii_case("vulkan") {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("h264_vulkan");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("hevc_vulkan");
        }
        if codec.eq_ignore_ascii_case("av1") {
            return Some("av1_vulkan");
        }
        return None;
    }
    None
}

#[allow(clippy::too_many_arguments)]
pub(crate) fn is_job_eligible_for_direct_placebo(
    mode: PipelineMode,
    has_pl_ctx: bool,
    has_vaapi_device: bool,
    has_vaapi_interop: bool,
    has_cuda_device: bool,
    has_vulkan_device: bool,
    has_libass: bool,
    job: &JobStartPayload,
) -> bool {
    if mode != PipelineMode::Placebo || !has_pl_ctx {
        return false;
    }
    // Text subtitle burn-in runs via direct libass GPU overlays (PL_OVERLAY_MONOCHROME).
    if !job.burn_subtitle_path.is_empty() && !has_libass {
        return false;
    }
    // Target format must resolve to NV12 / P010LE / YUV420P / YUV420P10LE (8-bit or 10-bit).
    if job.target_bit_depth != 0 && job.target_bit_depth != 8 && job.target_bit_depth != 10 {
        return false;
    }
    match OutputPoolKind::from_encode_backend(&job.encode_backend) {
        Some(OutputPoolKind::Software) => {}
        Some(OutputPoolKind::Vaapi) if has_vaapi_device && has_vaapi_interop => {}
        Some(OutputPoolKind::Cuda) if has_cuda_device => {}
        Some(OutputPoolKind::Vulkan) if has_vulkan_device => {}
        _ => return false,
    }
    let dec_is_sw =
        job.decode_backend.is_empty() || job.decode_backend.eq_ignore_ascii_case("software");
    let dec_is_vaapi = job.decode_backend.eq_ignore_ascii_case("vaapi") && has_vaapi_interop;
    let dec_is_cuda = (job.decode_backend.eq_ignore_ascii_case("cuda")
        || job.decode_backend.eq_ignore_ascii_case("nvdec"))
        && has_cuda_device;
    let dec_is_vulkan = job.decode_backend.eq_ignore_ascii_case("vulkan") && has_vulkan_device;
    if !dec_is_sw && !dec_is_vaapi && !dec_is_cuda && !dec_is_vulkan {
        return false;
    }
    true
}

/// Resolves a validated, typed `OutputPoolKey` for the direct `libplacebo`
/// pipeline from the job's encode backend, software pixel layout, and output
/// dimensions.
pub(crate) fn resolve_placebo_output_key(
    encode_backend: &str,
    sw_format: ffi::AVPixelFormat,
    width: i32,
    height: i32,
) -> Result<OutputPoolKey, String> {
    let kind = OutputPoolKind::from_encode_backend(encode_backend).ok_or_else(|| {
        format!(
            "unsupported direct libplacebo encode_backend '{}'",
            encode_backend
        )
    })?;
    if width <= 0 || height <= 0 {
        return Err(format!(
            "invalid direct libplacebo output dimensions {}x{}",
            width, height
        ));
    }
    validate_output_pool_sw_format(kind, sw_format)?;
    Ok(OutputPoolKey {
        kind,
        sw_format,
        width,
        height,
    })
}

fn encoder_name_matches_pool_kind(kind: OutputPoolKind, enc_name: &str) -> bool {
    match kind {
        OutputPoolKind::Software => {
            !enc_name.is_empty()
                && !enc_name.ends_with("_vaapi")
                && !enc_name.ends_with("_nvenc")
                && !enc_name.ends_with("_qsv")
                && !enc_name.ends_with("_videotoolbox")
                && !enc_name.ends_with("_vulkan")
        }
        OutputPoolKind::Vaapi => enc_name.ends_with("_vaapi"),
        OutputPoolKind::Cuda => enc_name.ends_with("_nvenc"),
        OutputPoolKind::Vulkan => enc_name.ends_with("_vulkan"),
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) struct FramesCtxSnapshot {
    pub format: ffi::AVPixelFormat,
    pub sw_format: ffi::AVPixelFormat,
    pub width: i32,
    pub height: i32,
    pub device_type: ffi::AVHWDeviceType,
    pub frames_data_addr: usize,
    pub device_data_addr: Option<usize>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) struct PlaceboRouteSnapshot<'a> {
    pub output_key: OutputPoolKey,
    pub hw_device_type: ffi::AVHWDeviceType,
    pub hw_device_addr: Option<usize>,
    pub pool_frames_addr: Option<usize>,
    pub enc_name: &'a str,
    pub enc_width: i32,
    pub enc_height: i32,
    pub enc_pix_fmt: ffi::AVPixelFormat,
    pub enc_device_addr: Option<usize>,
    pub enc_frames: Option<FramesCtxSnapshot>,
}

/// Pure route-agreement validator asserting that the typed output pool, active
/// hardware device, `AVHWFramesContext`, and encoder (`enc_name`, dimensions,
/// `pix_fmt`, device/frames bindings) all agree before admitting or reusing a
/// direct `libplacebo` encode route.
pub(crate) fn verify_placebo_route_snapshot(s: &PlaceboRouteSnapshot<'_>) -> Result<(), String> {
    validate_output_pool_sw_format(s.output_key.kind, s.output_key.sw_format)?;
    if s.output_key.width <= 0 || s.output_key.height <= 0 {
        return Err(format!(
            "placebo output pool has invalid dimensions {}x{}",
            s.output_key.width, s.output_key.height
        ));
    }
    if !encoder_name_matches_pool_kind(s.output_key.kind, s.enc_name) {
        return Err(format!(
            "placebo output pool kind '{}' does not match encoder '{}'",
            s.output_key.kind.as_str(),
            s.enc_name
        ));
    }
    if s.enc_width != s.output_key.width || s.enc_height != s.output_key.height {
        return Err(format!(
            "placebo encoder dimensions {}x{} disagree with {} output pool {}x{}",
            s.enc_width,
            s.enc_height,
            s.output_key.kind.as_str(),
            s.output_key.width,
            s.output_key.height
        ));
    }
    let expected_pix_fmt = s.output_key.encoder_pix_fmt();
    if s.enc_pix_fmt != expected_pix_fmt {
        return Err(format!(
            "placebo encoder pix_fmt {} disagrees with {} output pool expected pix_fmt {}",
            s.enc_pix_fmt as i32,
            s.output_key.kind.as_str(),
            expected_pix_fmt as i32
        ));
    }

    if s.output_key.kind.is_hardware() {
        let expected_dev_type = s.output_key.hw_device_type();
        if s.hw_device_type != expected_dev_type {
            return Err(format!(
                "placebo {} output pool requires hw_device_type {}, got {}",
                s.output_key.kind.as_str(),
                expected_dev_type as i32,
                s.hw_device_type as i32
            ));
        }
        let Some(hw_addr) = s.hw_device_addr else {
            return Err(format!(
                "placebo {} output pool missing active hw_device_ctx",
                s.output_key.kind.as_str()
            ));
        };
        if s.enc_device_addr != Some(hw_addr) {
            return Err(format!(
                "placebo {} encoder hw_device_ctx does not match active helper device",
                s.output_key.kind.as_str()
            ));
        }
        let Some(pool_addr) = s.pool_frames_addr else {
            return Err(format!(
                "placebo {} output pool missing AVHWFramesContext",
                s.output_key.kind.as_str()
            ));
        };
        let Some(fc) = s.enc_frames else {
            return Err(format!(
                "placebo {} encoder missing AVHWFramesContext",
                s.output_key.kind.as_str()
            ));
        };
        if fc.frames_data_addr != pool_addr {
            return Err(format!(
                "placebo {} encoder AVHWFramesContext does not match active output pool",
                s.output_key.kind.as_str()
            ));
        }
        if fc.format != expected_pix_fmt {
            return Err(format!(
                "placebo {} AVHWFramesContext format {} disagrees with expected {}",
                s.output_key.kind.as_str(),
                fc.format as i32,
                expected_pix_fmt as i32
            ));
        }
        if fc.sw_format != s.output_key.sw_format {
            return Err(format!(
                "placebo {} AVHWFramesContext sw_format {} disagrees with expected {}",
                s.output_key.kind.as_str(),
                fc.sw_format as i32,
                s.output_key.sw_format as i32
            ));
        }
        if fc.width != s.output_key.width || fc.height != s.output_key.height {
            return Err(format!(
                "placebo {} AVHWFramesContext dimensions {}x{} disagree with pool {}x{}",
                s.output_key.kind.as_str(),
                fc.width,
                fc.height,
                s.output_key.width,
                s.output_key.height
            ));
        }
        if fc.device_type != expected_dev_type {
            return Err(format!(
                "placebo {} AVHWFramesContext device type {} disagrees with expected {}",
                s.output_key.kind.as_str(),
                fc.device_type as i32,
                expected_dev_type as i32
            ));
        }
        if fc.device_data_addr != Some(hw_addr) {
            return Err(format!(
                "placebo {} AVHWFramesContext device does not match active helper device",
                s.output_key.kind.as_str()
            ));
        }
    } else if s.pool_frames_addr.is_some()
        || s.enc_frames.is_some()
        || s.enc_device_addr.is_some()
    {
        return Err(
            "placebo software output pool must not attach hw_frames_ctx or hw_device_ctx to encoder"
                .to_string(),
        );
    }

    Ok(())
}

/// Inspects a live `AVCodecContext` and `PersistentHwState` to verify that
/// frames, device, output pool, and encoder strictly agree on `output_key`.
pub(crate) unsafe fn verify_placebo_codec_ctx_agreement(
    output_key: &OutputPoolKey,
    hw: &PersistentHwState,
    enc_name: &str,
    enc_ctx: *const ffi::AVCodecContext,
) -> Result<(), String> {
    if enc_ctx.is_null() {
        return Err("placebo route verification received null AVCodecContext".to_string());
    }
    let enc_frames = if !(*enc_ctx).hw_frames_ctx.is_null() {
        let fref = (*enc_ctx).hw_frames_ctx;
        if (*fref).data.is_null() {
            return Err("encoder hw_frames_ctx has null data pointer".to_string());
        }
        let fc = (*fref).data as *const ffi::AVHWFramesContext;
        if (*fc).device_ctx.is_null() {
            return Err("encoder AVHWFramesContext has null device_ctx".to_string());
        }
        let dev_addr = if !(*fc).device_ref.is_null() && !(*(*fc).device_ref).data.is_null() {
            Some((*(*fc).device_ref).data as usize)
        } else {
            Some((*fc).device_ctx as usize)
        };
        Some(FramesCtxSnapshot {
            format: (*fc).format,
            sw_format: (*fc).sw_format,
            width: (*fc).width,
            height: (*fc).height,
            device_type: (*(*fc).device_ctx).type_,
            frames_data_addr: (*fref).data as usize,
            device_data_addr: dev_addr,
        })
    } else {
        None
    };

    let enc_device_addr = if !(*enc_ctx).hw_device_ctx.is_null()
        && !(*(*enc_ctx).hw_device_ctx).data.is_null()
    {
        Some((*(*enc_ctx).hw_device_ctx).data as usize)
    } else {
        None
    };

    hw.verify_active_pl_output_pool(output_key, enc_frames.map(|f| f.frames_data_addr))?;

    let pool_frames_addr = hw
        .pl_output_pool
        .borrow()
        .as_ref()
        .and_then(|p| p.hw_frames_ctx())
        .map(|r| r.data_addr());
    let hw_device_addr = hw.hw_device_ctx.as_ref().map(|r| r.data_addr());

    verify_placebo_route_snapshot(&PlaceboRouteSnapshot {
        output_key: *output_key,
        hw_device_type: hw.hw_device_type,
        hw_device_addr,
        pool_frames_addr,
        enc_name,
        enc_width: (*enc_ctx).width,
        enc_height: (*enc_ctx).height,
        enc_pix_fmt: (*enc_ctx).pix_fmt,
        enc_device_addr,
        enc_frames,
    })
}

/// Pure eligibility predicate determining whether `job` can run directly
/// through `crates/goby-placebo` GPU rendering when `GOBY_VIDEO_PIPELINE=placebo`
/// (the default) is active. Non-eligible jobs fall back to `CpuVideoPipeline`.
pub fn can_use_direct_placebo_pipeline(job: &JobStartPayload, hw: &PersistentHwState) -> bool {
    let has_vaapi_device =
        hw.hw_device_type == ffi::AV_HWDEVICE_TYPE_VAAPI && hw.hw_device_ctx.is_some();
    let has_cuda_device =
        hw.hw_device_type == ffi::AV_HWDEVICE_TYPE_CUDA && hw.hw_device_ctx.is_some();
    let has_vulkan_device = hw.vulkan_ctx.is_some();
    is_job_eligible_for_direct_placebo(
        PipelineMode::from_env(),
        hw.pl_ctx.is_some(),
        has_vaapi_device,
        goby_placebo::ffi::has_vaapi(),
        has_cuda_device,
        has_vulkan_device,
        goby_placebo::ffi::has_libass(),
        job,
    )
}

unsafe fn stamp_preserve_hdr_color(
    job: &JobStartPayload,
    src: *const ffi::AVFrame,
    dst: *mut ffi::AVFrame,
) {
    (*dst).color_primaries = if (*src).color_primaries != ffi::AVCOL_PRI_UNSPECIFIED {
        (*src).color_primaries
    } else {
        ffi::AVCOL_PRI_BT2020
    };
    (*dst).color_trc = if (*src).color_trc != ffi::AVCOL_TRC_UNSPECIFIED {
        (*src).color_trc
    } else if is_hlg_source(&job.source_hdr) {
        ffi::AVCOL_TRC_ARIB_STD_B67
    } else {
        ffi::AVCOL_TRC_SMPTE2084
    };
    (*dst).colorspace = if (*src).colorspace != ffi::AVCOL_SPC_UNSPECIFIED {
        (*src).colorspace
    } else {
        ffi::AVCOL_SPC_BT2020_NCL
    };
    (*dst).color_range = if (*src).color_range != ffi::AVCOL_RANGE_UNSPECIFIED {
        (*src).color_range
    } else {
        ffi::AVCOL_RANGE_MPEG
    };
}

pub(super) struct VideoEncPipe<'a> {
    hw: &'a PersistentHwState,
    cpu_pipe: Option<CpuVideoPipeline>,
    init_dec_frames_epoch: u64,
    init_pl_output_pool_epoch: u64,
    pub(super) filter_failed: bool,
    use_direct_placebo: bool,
    placebo_req: RenderRequest,
    placebo_output_key: Option<OutputPoolKey>,
    placebo_dst_sar: ffi::AVRational,
    placebo_bmp_cache: GpuBitmapOverlayCache,
    placebo_ass: Option<AssOverlayRenderer>,
    src_tb: ffi::AVRational,
    pub(super) enc_ctx: Option<AvCodecCtx>,
    pub(super) enc_name: &'static str,
    enc_use_hw: bool,
    enc_epoch_base: i64,
    enc_out_origin: i64,
    enc_origin_set: bool,
    enc_last_internal_pts: i64,
    pub(super) enc_drained: bool,
    out_track_idx: usize,
    dst_bit_depth: u8,
    hdr_mdcv: Option<[u8; 24]>,
    hdr_clli: Option<[u8; 4]>,
    pub(super) initialized: bool,
    next_kf_rel_us: i64,
    last_enc_pts: i64,
    pub(super) encoded_frames: i64,
    grid_ms: i64,
    pub(super) chunk_ms: i64,
    first_chunk_ms: i64,
    first_chunk_flushed: bool,
    next_chunk_flush_us: i64,
    has_unflushed_video: bool,
}

impl<'a> VideoEncPipe<'a> {
    pub(super) fn new(hw: &'a PersistentHwState) -> Self {
        Self {
            hw,
            cpu_pipe: None,
            init_dec_frames_epoch: 0,
            init_pl_output_pool_epoch: 0,
            filter_failed: false,
            use_direct_placebo: false,
            placebo_req: RenderRequest::default(),
            placebo_output_key: None,
            placebo_dst_sar: rational(1, 1),
            placebo_bmp_cache: GpuBitmapOverlayCache::new(),
            placebo_ass: None,
            src_tb: rational(0, 1),
            enc_ctx: None,
            enc_name: "",
            enc_use_hw: false,
            enc_epoch_base: 0,
            enc_out_origin: 0,
            enc_origin_set: false,
            enc_last_internal_pts: 0,
            enc_drained: false,
            out_track_idx: 0,
            dst_bit_depth: 8,
            hdr_mdcv: None,
            hdr_clli: None,
            initialized: false,
            next_kf_rel_us: 0,
            last_enc_pts: av_nopts(),
            encoded_frames: 0,
            grid_ms: 4000,
            chunk_ms: 0,
            first_chunk_ms: 0,
            first_chunk_flushed: false,
            next_chunk_flush_us: av_nopts(),
            has_unflushed_video: false,
        }
    }

    pub(super) fn set_output_track(&mut self, track_idx: usize) {
        self.out_track_idx = track_idx;
    }

    /// Builds a `goby_mediaframe::TrackConfig` from the open video encoder
    /// context and extracted HDR metadata so `CmafFileOutput` can emit the
    /// `ftyp`+`moov` init segment directly without `libavformat`.
    pub(super) fn track_config(&self, vcodec: &str) -> Result<TrackConfig, JobResult> {
        let ep = self
            .enc_ctx
            .as_ref()
            .ok_or_else(|| {
                JobResult::error("video_enc_init_failed", true, "video encoder not initialized")
            })?
            .as_ptr();
        let codec = Codec::from_name(vcodec)
            .or_else(|| unsafe {
                match (*ep).codec_id {
                    ffi::AV_CODEC_ID_H264 => Some(Codec::H264),
                    ffi::AV_CODEC_ID_HEVC => Some(Codec::Hevc),
                    ffi::AV_CODEC_ID_AV1 => Some(Codec::Av1),
                    ffi::AV_CODEC_ID_VP9 => Some(Codec::Vp9),
                    ffi::AV_CODEC_ID_MPEG4 => Some(Codec::Mpeg4),
                    _ => None,
                }
            })
            .ok_or_else(|| {
                JobResult::error(
                    "unsupported",
                    true,
                    format!("unsupported CMAF video codec '{}'", vcodec),
                )
            })?;

        unsafe {
            let w = (*ep).width.clamp(0, u16::MAX as i32) as u16;
            let h = (*ep).height.clamp(0, u16::MAX as i32) as u16;
            let tb = (*ep).time_base;
            let timescale = if tb.num == 1 && tb.den > 0 {
                tb.den as u32
            } else {
                90_000
            };
            let fr = (*ep).framerate;
            let def_dur = if fr.num > 0 && fr.den > 0 {
                ffi::av_rescale_q(1, av_inv_q(fr), rational(1, timescale as i32))
                    .clamp(1, u32::MAX as i64) as u32
            } else {
                3_000
            };
            let sar = (*ep).sample_aspect_ratio;
            let pixel_aspect = if sar.num > 0 && sar.den > 0 {
                Some((sar.num as u32, sar.den as u32))
            } else {
                None
            };
            let pri = (*ep).color_primaries;
            let trc = (*ep).color_trc;
            let spc = (*ep).colorspace;
            let rng = (*ep).color_range;
            let color_info = if pri != ffi::AVCOL_PRI_UNSPECIFIED
                || trc != ffi::AVCOL_TRC_UNSPECIFIED
                || spc != ffi::AVCOL_SPC_UNSPECIFIED
                || rng != ffi::AVCOL_RANGE_UNSPECIFIED
            {
                Some(VideoColorInfo {
                    primaries: pri as u16,
                    transfer: trc as u16,
                    matrix: spc as u16,
                    full_range: rng == ffi::AVCOL_RANGE_JPEG,
                })
            } else {
                None
            };
            let extradata = if !(*ep).extradata.is_null() && (*ep).extradata_size > 0 {
                std::slice::from_raw_parts((*ep).extradata, (*ep).extradata_size as usize).to_vec()
            } else {
                Vec::new()
            };

            let mut tc = TrackConfig::video(codec, w, h, timescale);
            tc.default_sample_duration = def_dur;
            tc.bit_depth = self.dst_bit_depth;
            tc.pixel_aspect = pixel_aspect;
            tc.color_info = color_info;
            tc.mastering_display = self.hdr_mdcv;
            tc.content_light_level = self.hdr_clli;
            tc.avg_bitrate = (*ep).bit_rate.clamp(0, u32::MAX as i64) as u32;
            tc.max_bitrate = (*ep).rc_max_rate.clamp(0, u32::MAX as i64) as u32;
            tc.codec_config = extradata;
            Ok(tc)
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn attach_cached_session(
        &mut self,
        job: &JobStartPayload,
        in_vstream: *mut ffi::AVStream,
        placebo: CachedPlaceboVideoState,
        mut enc_ctx: AvCodecCtx,
        dec_frames_epoch: u64,
        pl_output_pool_epoch: u64,
        venc_last_internal_pts: i64,
        venc_name: &'static str,
        venc_use_hw: bool,
    ) -> Result<(), String> {
        let want_kind = OutputPoolKind::from_encode_backend(&job.encode_backend).ok_or_else(|| {
            format!(
                "cannot reuse cached session for unsupported encode_backend '{}'",
                job.encode_backend
            )
        })?;
        if placebo.output_key.kind != want_kind {
            return Err(format!(
                "cached session output pool kind '{}' disagrees with job encode_backend '{}'",
                placebo.output_key.kind.as_str(),
                job.encode_backend
            ));
        }
        if venc_use_hw != placebo.output_key.kind.is_hardware() {
            return Err(format!(
                "cached session venc_use_hw={} disagrees with output pool kind '{}'",
                venc_use_hw,
                placebo.output_key.kind.as_str()
            ));
        }
        if pl_output_pool_epoch != self.hw.pl_output_pool_epoch() {
            return Err(format!(
                "cached session output pool epoch {} is stale (current {})",
                pl_output_pool_epoch,
                self.hw.pl_output_pool_epoch()
            ));
        }
        unsafe {
            verify_placebo_codec_ctx_agreement(
                &placebo.output_key,
                self.hw,
                venc_name,
                enc_ctx.as_ptr(),
            )?;
        }

        let nopts = av_nopts();
        // Non-blocking drain of any leftover ready packets from the prior seek.
        if let Some(mut tmp_pkt) = AvPacket::alloc() {
            unsafe {
                let ep = enc_ctx.as_mut_ptr();
                loop {
                    let rc = ffi::avcodec_receive_packet(ep, tmp_pkt.as_mut_ptr());
                    tmp_pkt.unref();
                    if rc < 0 {
                        break;
                    }
                }
            }
        }
        self.grid_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        self.chunk_ms = resolve_chunk_duration_ms(self.grid_ms, job.chunk_duration_ms);
        self.first_chunk_ms = resolve_first_chunk_duration_ms(self.chunk_ms);
        self.first_chunk_flushed = false;
        self.cpu_pipe = None;
        self.init_dec_frames_epoch = dec_frames_epoch;
        self.init_pl_output_pool_epoch = pl_output_pool_epoch;
        self.filter_failed = false;
        self.use_direct_placebo = true;
        self.placebo_req = placebo.req;
        self.placebo_output_key = Some(placebo.output_key);
        self.placebo_dst_sar = placebo.dst_sar;
        self.placebo_bmp_cache.clear();
        self.placebo_ass = placebo.ass;
        self.src_tb = unsafe { (*in_vstream).time_base };
        self.enc_ctx = Some(enc_ctx);
        self.enc_name = venc_name;
        self.enc_use_hw = venc_use_hw;
        self.enc_epoch_base = venc_last_internal_pts.saturating_add(90_000).max(90_000);
        self.enc_out_origin = 0;
        self.enc_origin_set = false;
        self.enc_last_internal_pts = self.enc_epoch_base;
        self.enc_drained = false;
        self.out_track_idx = 0;
        self.dst_bit_depth = if job.target_bit_depth == 10 || should_preserve_hdr(job) {
            10
        } else {
            8
        };
        self.hdr_mdcv = placebo.hdr_mdcv;
        self.hdr_clli = placebo.hdr_clli;
        self.initialized = true;
        self.next_kf_rel_us = 0;
        self.last_enc_pts = nopts;
        self.encoded_frames = 0;
        self.next_chunk_flush_us = nopts;
        self.has_unflushed_video = false;
        self.hw.flush_placebo_cache();
        Ok(())
    }

    #[allow(clippy::type_complexity)]
    pub(super) fn take_for_session(
        &mut self,
    ) -> Option<(
        CachedPlaceboVideoState,
        AvCodecCtx,
        u64,
        u64,
        i64,
        &'static str,
        bool,
    )> {
        if !self.initialized
            || !self.use_direct_placebo
            || self.filter_failed
            || self.enc_drained
            || self.hw.dec_frames_epoch() != self.init_dec_frames_epoch
            || self.hw.pl_output_pool_epoch() != self.init_pl_output_pool_epoch
        {
            return None;
        }
        let output_key = self.placebo_output_key.take()?;
        let enc_ctx = self.enc_ctx.take()?;
        let placebo = CachedPlaceboVideoState {
            req: self.placebo_req,
            output_key,
            dst_sar: self.placebo_dst_sar,
            ass: self.placebo_ass.take(),
            hdr_mdcv: self.hdr_mdcv,
            hdr_clli: self.hdr_clli,
        };
        self.placebo_bmp_cache.clear();
        self.cpu_pipe = None;
        self.use_direct_placebo = false;
        self.initialized = false;
        Some((
            placebo,
            enc_ctx,
            self.init_dec_frames_epoch,
            self.init_pl_output_pool_epoch,
            self.enc_last_internal_pts,
            self.enc_name,
            self.enc_use_hw,
        ))
    }

    /// Resets a drained video encoder with `avcodec_flush_buffers` when the codec
    /// advertises `AV_CODEC_CAP_ENCODER_FLUSH` and supports safe post-EOF reuse.
    /// Note: FFmpeg's `libx264` wrapper advertises `AV_CODEC_CAP_ENCODER_FLUSH`
    /// but can return `AVERROR_EXTERNAL` on the first frame after an EOF flush,
    /// so drained `libx264` contexts are rebuilt cleanly on the next window
    /// (interactive mid-window seeks never drain to EOF and still reuse warm).
    pub(super) fn try_reset_drained_encoder(&mut self) -> bool {
        if self.enc_name == "libx264" {
            return false;
        }
        let Some(ref mut enc) = self.enc_ctx else {
            return false;
        };
        let ep = enc.as_mut_ptr();
        if unsafe { goby_libav::codec_supports_encoder_flush(ep) } {
            unsafe {
                ffi::avcodec_flush_buffers(ep);
            }
            self.enc_drained = false;
            return true;
        }
        false
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn init(
        &mut self,
        job: &JobStartPayload,
        ifmt: *mut ffi::AVFormatContext,
        in_vstream: *mut ffi::AVStream,
        first_frame: *const ffi::AVFrame,
        mut enc_name: &'static str,
        use_hw_encode: bool,
    ) -> Result<(), JobResult> {
        let nopts = av_nopts();
        self.grid_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        self.chunk_ms = resolve_chunk_duration_ms(self.grid_ms, job.chunk_duration_ms);
        self.first_chunk_ms = resolve_first_chunk_duration_ms(self.chunk_ms);
        self.first_chunk_flushed = false;
        self.next_kf_rel_us = 0;
        self.next_chunk_flush_us = nopts;
        self.has_unflushed_video = false;
        self.last_enc_pts = nopts;

        let preserve_hdr = should_preserve_hdr(job);
        let dst_depth = if job.target_bit_depth == 10 || preserve_hdr {
            10
        } else {
            8
        };

        let (frame_w, frame_h, frame_fmt, frame_hw_frames) = unsafe {
            let f = &*first_frame;
            (f.width, f.height, f.format, f.hw_frames_ctx)
        };
        let decoded_hw = !frame_hw_frames.is_null();

        let target_w = job.target_width;
        let target_h = job.target_height;
        let need_scale = target_w > 0 && target_h > 0 && (target_w != frame_w || target_h != frame_h);
        self.init_dec_frames_epoch = self.hw.dec_frames_epoch();

        let (src_tb, src_sar) = unsafe {
            let f = &*first_frame;
            ((*in_vstream).time_base, f.sample_aspect_ratio)
        };

        self.src_tb = src_tb;
        self.filter_failed = false;

        let frame_fmt_ok_for_placebo = !decoded_hw
            || frame_fmt == (ffi::AV_PIX_FMT_VAAPI as c_int)
            || frame_fmt == (ffi::AV_PIX_FMT_CUDA as c_int)
            || frame_fmt == (ffi::AV_PIX_FMT_VULKAN as c_int);
        let want_direct_placebo =
            frame_fmt_ok_for_placebo && can_use_direct_placebo_pipeline(job, self.hw);

        let direct_out_w = if target_w > 0 { target_w } else { frame_w };
        let direct_out_h = if target_h > 0 { target_h } else { frame_h };
        let direct_sw_fmt = if use_hw_encode {
            if dst_depth == 10 {
                ffi::AV_PIX_FMT_P010LE
            } else {
                ffi::AV_PIX_FMT_NV12
            }
        } else if dst_depth == 10 {
            ffi::AV_PIX_FMT_YUV420P10LE
        } else {
            ffi::AV_PIX_FMT_YUV420P
        };
        let direct_sar = if need_scale {
            rational(1, 1)
        } else if src_sar.num > 0 && src_sar.den > 0 {
            src_sar
        } else {
            rational(1, 1)
        };

        let mut placebo_output_key: Option<OutputPoolKey> = None;
        let mut placebo_hw_frames: Option<AvBufferRef> = None;
        let mut direct_placebo_active = false;
        if want_direct_placebo && direct_out_w > 0 && direct_out_h > 0 {
            match resolve_placebo_output_key(
                &job.encode_backend,
                direct_sw_fmt,
                direct_out_w,
                direct_out_h,
            ) {
                Ok(output_key) => {
                    if output_key.kind.is_hardware() != use_hw_encode {
                        eprintln!(
                            "goby-media-worker: direct libplacebo pool kind '{}' disagrees with use_hw_encode={}; falling back to CPU pipeline",
                            output_key.kind.as_str(),
                            use_hw_encode
                        );
                    } else {
                        match self.hw.ensure_placebo_output_pool(output_key, 16) {
                            Ok(frames_ref) => {
                                placebo_output_key = Some(output_key);
                                placebo_hw_frames = frames_ref;
                                direct_placebo_active = true;
                            }
                            Err(err) => {
                                eprintln!(
                                    "goby-media-worker: direct libplacebo {} output pool failed ({}); falling back to CPU pipeline",
                                    output_key.kind.as_str(),
                                    err
                                );
                            }
                        }
                    }
                }
                Err(err) => {
                    eprintln!(
                        "goby-media-worker: direct libplacebo output key invalid ({}); falling back to CPU pipeline",
                        err
                    );
                }
            }
        }

        let mut placebo_ass_renderer: Option<AssOverlayRenderer> = None;
        if direct_placebo_active && !job.burn_subtitle_path.is_empty() {
            match self.hw.pl_ctx.as_ref().ok_or_else(|| "pl_ctx missing".to_string()).and_then(
                |pl_ctx| {
                    AssOverlayRenderer::from_path(
                        pl_ctx,
                        &job.burn_subtitle_path,
                        &job.burn_subtitle_fonts_dir,
                        direct_out_w,
                        direct_out_h,
                    )
                },
            ) {
                Ok(ass) => {
                    placebo_ass_renderer = Some(ass);
                }
                Err(err) => {
                    eprintln!(
                        "goby-media-worker: direct libplacebo libass init failed ({}); falling back to CPU pipeline",
                        err
                    );
                    direct_placebo_active = false;
                    placebo_output_key = None;
                    placebo_hw_frames = None;
                }
            }
        }

        if direct_placebo_active {
            let output_key = placebo_output_key.ok_or_else(|| {
                JobResult::error(
                    "video_enc_init_failed",
                    true,
                    "direct libplacebo active without typed OutputPoolKey",
                )
            })?;
            self.cpu_pipe = None;
            self.use_direct_placebo = true;
            self.placebo_req = RenderRequest {
                preset: PlaceboPreset::from_env(),
                preserve_hdr,
                deinterlace: job.source_interlaced,
            };
            self.placebo_output_key = Some(output_key);
            self.init_pl_output_pool_epoch = self.hw.pl_output_pool_epoch();
            self.placebo_dst_sar = direct_sar;
            self.placebo_bmp_cache.clear();
            self.placebo_ass = placebo_ass_renderer;
            self.hw.flush_placebo_cache();
        } else {
            self.use_direct_placebo = false;
            self.placebo_output_key = None;
            self.placebo_bmp_cache.clear();
            self.placebo_ass = None;

            let cpu_pipe = CpuVideoPipeline::new(
                job,
                self.hw,
                direct_out_w,
                direct_out_h,
                direct_sw_fmt,
                direct_sar,
                use_hw_encode,
                preserve_hdr,
            )?;
            self.cpu_pipe = Some(cpu_pipe);
        }

        // Open video encoder reusing persistent hw_device_ctx & output hw_frames_ctx.
        let mut venc = {
            let name = to_cstring(enc_name).unwrap();
            unsafe { ffi::avcodec_find_encoder_by_name(name.as_ptr()) }
        };
        if venc.is_null() && enc_name == "libsvtav1" {
            let fallback_name = to_cstring("libaom-av1").unwrap();
            venc = unsafe { ffi::avcodec_find_encoder_by_name(fallback_name.as_ptr()) };
            enc_name = "libaom-av1";
        }
        if venc.is_null() {
            return Err(JobResult::error(
                "unsupported",
                true,
                format!("video encoder '{}' not found", enc_name),
            ));
        }

        let mut enc_ctx = AvCodecCtx::alloc(venc).ok_or_else(|| {
            JobResult::error("oom", false, "failed to alloc video encoder context")
        })?;

        let direct_output_key = if self.use_direct_placebo {
            Some(self.placebo_output_key.ok_or_else(|| {
                JobResult::error(
                    "video_enc_init_failed",
                    true,
                    "direct libplacebo active without typed OutputPoolKey",
                )
            })?)
        } else {
            None
        };

        unsafe {
            let ctx = enc_ctx.as_mut_ptr();
            let (enc_w, enc_h, enc_pix_fmt, enc_sar, sink_fr) =
                if let Some(output_key) = direct_output_key {
                    (
                        output_key.width,
                        output_key.height,
                        output_key.encoder_pix_fmt(),
                        self.placebo_dst_sar,
                        rational(0, 1),
                    )
                } else {
                    let cp = self.cpu_pipe.as_ref().expect("cpu_pipe initialized");
                    (
                        cp.out_w(),
                        cp.out_h(),
                        cp.encoder_pix_fmt(),
                        cp.dst_sar(),
                        rational(0, 1),
                    )
                };
            (*ctx).width = enc_w;
            (*ctx).height = enc_h;
            (*ctx).pix_fmt = enc_pix_fmt;
            (*ctx).sample_aspect_ratio = enc_sar;
            (*ctx).time_base = rational(1, 90000);

            let guessed_fr = ffi::av_guess_frame_rate(ifmt, in_vstream, ptr::null_mut());
            let avg_fr = (*in_vstream).avg_frame_rate;
            let fr = resolve_clamped_framerate(sink_fr, guessed_fr, avg_fr);
            (*ctx).framerate = fr;

            let gop = (ffi::av_rescale_q(self.grid_ms, rational(1, 1000), av_inv_q(fr)) + 15)
                .clamp(12, 600);
            (*ctx).gop_size = gop as c_int;
            if use_hw_encode {
                // Align HW encoders (NVENC/QSV/VA-API/VideoToolbox) with startup probe
                // and minimize 250ms first-chunk TTFS by disabling B-frame reorder latency.
                (*ctx).max_b_frames = 0;
            }

            let bitrate = if job.video_bitrate_bps > 0 {
                job.video_bitrate_bps
            } else {
                4_000_000
            };
            let sw_crf_mode = !use_hw_encode
                && (enc_name == "libx264" || enc_name == "libx265" || enc_name == "libsvtav1");
            (*ctx).bit_rate = if sw_crf_mode { 0 } else { bitrate };
            (*ctx).rc_max_rate = bitrate;
            let bufsize = bitrate.saturating_mul(2);
            (*ctx).rc_buffer_size = if bufsize > i32::MAX as i64 {
                i32::MAX
            } else {
                bufsize as c_int
            };
            (*ctx).thread_count = if job.threads > 0 { job.threads } else { 2 };
            (*ctx).flags |= ffi::AV_CODEC_FLAG_CLOSED_GOP as c_int;
            (*ctx).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;

            let is_tonemapped_sdr = is_hdr_source(&job.source_hdr) && !preserve_hdr;
            if is_tonemapped_sdr {
                (*ctx).color_primaries = ffi::AVCOL_PRI_BT709;
                (*ctx).color_trc = ffi::AVCOL_TRC_BT709;
                (*ctx).colorspace = ffi::AVCOL_SPC_BT709;
                (*ctx).color_range = ffi::AVCOL_RANGE_MPEG;
            } else if preserve_hdr {
                (*ctx).color_primaries = ffi::AVCOL_PRI_BT2020;
                (*ctx).color_trc = if is_hlg_source(&job.source_hdr) {
                    ffi::AVCOL_TRC_ARIB_STD_B67
                } else {
                    ffi::AVCOL_TRC_SMPTE2084
                };
                (*ctx).colorspace = ffi::AVCOL_SPC_BT2020_NCL;
                (*ctx).color_range = ffi::AVCOL_RANGE_MPEG;
            }

            if self.use_direct_placebo {
                if let Some(ref frames_ref) = placebo_hw_frames {
                    (*ctx).hw_frames_ctx = ffi::av_buffer_ref(frames_ref.as_ptr());
                }
            } else if let Some(ref cp) = self.cpu_pipe {
                if let Some(frames_ref) = cp.hw_frames_ctx() {
                    (*ctx).hw_frames_ctx = ffi::av_buffer_ref(frames_ref.as_ptr());
                }
            }
            if use_hw_encode {
                if let Some(ref dev_ctx) = self.hw.hw_device_ctx {
                    (*ctx).hw_device_ctx = ffi::av_buffer_ref(dev_ctx.as_ptr());
                }
            }
        }

        if let Some(output_key) = direct_output_key {
            if let Err(err) = unsafe {
                verify_placebo_codec_ctx_agreement(&output_key, self.hw, enc_name, enc_ctx.as_ptr())
            } {
                return Err(JobResult::error("video_enc_init_failed", true, err));
            }
        }

        let mut vopts = AvDict::new();
        if !use_hw_encode {
            match enc_name {
                "libx264" => {
                    vopts.set("preset", "veryfast");
                    vopts.set("crf", "21");
                    vopts.set("forced-idr", "1");
                    vopts.set("sc_threshold", "0");
                    vopts.set("rc-lookahead", "0");
                    vopts.set("sync-lookahead", "0");
                    vopts.set("bf", "0");
                    if dst_depth == 8 {
                        vopts.set("profile", "high");
                    }
                }
                "libx265" => {
                    vopts.set("preset", "veryfast");
                    vopts.set("crf", "21");
                    vopts.set("forced-idr", "1");
                    vopts.set(
                        "x265-params",
                        "open-gop=0:scenecut=0:repeat-headers=1:rc-lookahead=0:bframes=0",
                    );
                    vopts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
                }
                "libsvtav1" => {
                    vopts.set("preset", "10");
                    vopts.set("crf", "30");
                    vopts.set("svtav1-params", "tune=0:enable-overlays=0");
                }
                "libaom-av1" => {
                    vopts.set("usage", "realtime");
                    vopts.set("cpu-used", "8");
                    vopts.set("row-mt", "1");
                    vopts.set("lag-in-frames", "0");
                }
                "libvpx-vp9" => {
                    vopts.set("deadline", "realtime");
                    vopts.set("cpu-used", "6");
                    vopts.set("row-mt", "1");
                }
                _ => {}
            }
        } else if job.encode_backend.eq_ignore_ascii_case("vaapi") {
            vopts.set("idr_interval", "0");
            if job.video_codec.eq_ignore_ascii_case("h264")
                || job.video_codec.eq_ignore_ascii_case("avc")
            {
                vopts.set("profile", "high");
            } else if job.video_codec.eq_ignore_ascii_case("hevc")
                || job.video_codec.eq_ignore_ascii_case("h265")
            {
                vopts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
            }
        } else if job.encode_backend.eq_ignore_ascii_case("nvenc")
            || job.encode_backend.eq_ignore_ascii_case("cuda")
        {
            vopts.set("preset", "p4");
            vopts.set("forced-idr", "1");
            vopts.set("no-scenecut", "1");
        } else if job.encode_backend.eq_ignore_ascii_case("qsv") {
            vopts.set("idr_interval", "0");
            vopts.set("forced_idr", "1");
            if self.hw.qsv_low_power {
                vopts.set("low_power", "1");
            }
        } else if job.encode_backend.eq_ignore_ascii_case("videotoolbox") {
            vopts.set("realtime", "1");
            if job.video_codec.eq_ignore_ascii_case("h264")
                || job.video_codec.eq_ignore_ascii_case("avc")
            {
                vopts.set("profile", "high");
            } else if job.video_codec.eq_ignore_ascii_case("hevc")
                || job.video_codec.eq_ignore_ascii_case("h265")
            {
                vopts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
            }
        } else if job.encode_backend.eq_ignore_ascii_case("vulkan") {
            vopts.set("rc_mode", "vbr");
            vopts.set("tune", "ll");
            vopts.set("usage", "stream");
            vopts.set("async_depth", "2");
            if job.video_codec.eq_ignore_ascii_case("h264")
                || job.video_codec.eq_ignore_ascii_case("avc")
            {
                vopts.set("profile", "high");
            } else if job.video_codec.eq_ignore_ascii_case("hevc")
                || job.video_codec.eq_ignore_ascii_case("h265")
            {
                vopts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
            }
        }

        let open_err =
            unsafe { ffi::avcodec_open2(enc_ctx.as_mut_ptr(), venc, vopts.as_mut_ptr_ptr()) };
        drop(vopts);
        if open_err < 0 {
            return Err(JobResult::error(
                "video_enc_open_failed",
                true,
                format!(
                    "open video encoder '{}' failed: {}",
                    enc_name,
                    av_err_string(open_err)
                ),
            ));
        }

        let (hdr_mdcv, hdr_clli) = if preserve_hdr {
            unsafe { extract_hdr_static_side_data((*in_vstream).codecpar, first_frame) }
        } else {
            (None, None)
        };

        self.enc_ctx = Some(enc_ctx);
        self.enc_name = enc_name;
        self.enc_use_hw = use_hw_encode;
        self.enc_epoch_base = 0;
        self.enc_out_origin = 0;
        self.enc_origin_set = false;
        self.enc_last_internal_pts = 0;
        self.enc_drained = false;
        self.dst_bit_depth = dst_depth as u8;
        self.hdr_mdcv = hdr_mdcv;
        self.hdr_clli = hdr_clli;

        self.initialized = true;
        Ok(())
    }

    pub(super) fn drain_encoder(
        &mut self,
        cmaf: &mut CmafFileOutput,
        enc_pkt: *mut ffi::AVPacket,
        cancel: &CancelState,
    ) -> c_int {
        let eagain = av_err_eagain();
        let eof = av_err_eof();
        let nopts = av_nopts();
        let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();

        loop {
            if cancel.is_canceled_or_shutdown() {
                return av_err_exit();
            }
            let err = unsafe { ffi::avcodec_receive_packet(enc_ptr, enc_pkt) };
            if err == eagain || err == eof {
                return 0;
            }
            if err < 0 {
                return err;
            }

            if self.enc_epoch_base > 0 {
                let raw_ts = unsafe {
                    if (*enc_pkt).pts != nopts {
                        (*enc_pkt).pts
                    } else {
                        (*enc_pkt).dts
                    }
                };
                // Drop stale pre-seek packets still draining from the warm encoder pipeline.
                if raw_ts != nopts && raw_ts < self.enc_epoch_base {
                    unsafe { ffi::av_packet_unref(enc_pkt) };
                    continue;
                }
                let delta = self.enc_out_origin - self.enc_epoch_base;
                unsafe {
                    if (*enc_pkt).pts != nopts {
                        (*enc_pkt).pts += delta;
                    }
                    if (*enc_pkt).dts != nopts {
                        (*enc_pkt).dts += delta;
                    }
                }
            }

            let (pkt_dts, pkt_pts, pkt_dur, pkt_us, is_kf) = unsafe {
                let enc_tb = (*enc_ptr).time_base;
                let dts = (*enc_pkt).dts;
                let pts = (*enc_pkt).pts;
                let primary_ts = if dts != nopts { dts } else { pts };
                let us = if primary_ts != nopts {
                    ffi::av_rescale_q(primary_ts, enc_tb, rational(1, 1_000_000))
                } else {
                    nopts
                };
                let kf = ((*enc_pkt).flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0;
                (dts, pts, (*enc_pkt).duration.max(0) as u32, us, kf)
            };

            if self.has_unflushed_video {
                let hit_chunk = self.chunk_ms > 0
                    && pkt_us != nopts
                    && self.next_chunk_flush_us != nopts
                    && pkt_us >= self.next_chunk_flush_us;
                if is_kf || hit_chunk {
                    let next_dts = if pkt_dts != nopts {
                        Some(pkt_dts)
                    } else if pkt_pts != nopts {
                        Some(pkt_pts)
                    } else {
                        None
                    };
                    if cmaf.flush_fragment(next_dts).is_err() {
                        unsafe { ffi::av_packet_unref(enc_pkt) };
                        return av_err_unknown();
                    }
                    self.has_unflushed_video = false;
                    self.first_chunk_flushed = true;
                    self.next_chunk_flush_us = nopts;
                }
            }

            let push_res = unsafe {
                let data = if !(*enc_pkt).data.is_null() && (*enc_pkt).size > 0 {
                    std::slice::from_raw_parts((*enc_pkt).data, (*enc_pkt).size as usize)
                } else {
                    &[]
                };
                let res = cmaf.push_sample(
                    self.out_track_idx,
                    SampleInput {
                        dts: if pkt_dts != nopts { pkt_dts } else { NOPTS },
                        pts: if pkt_pts != nopts { pkt_pts } else { NOPTS },
                        duration: pkt_dur,
                        is_keyframe: is_kf,
                        data,
                    },
                );
                ffi::av_packet_unref(enc_pkt);
                res
            };
            if push_res.is_err() {
                return av_err_unknown();
            }

            self.has_unflushed_video = true;
            if self.chunk_ms > 0 && self.next_chunk_flush_us == nopts && pkt_us != nopts {
                let step_ms = if !self.first_chunk_flushed && self.first_chunk_ms > 0 {
                    self.first_chunk_ms
                } else {
                    self.chunk_ms
                };
                self.next_chunk_flush_us = pkt_us + step_ms * 1000;
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn encode_and_mux_frame(
        &mut self,
        job: &JobStartPayload,
        cmaf: &mut CmafFileOutput,
        frame: *mut ffi::AVFrame,
        frame_tb: ffi::AVRational,
        enc_pkt: *mut ffi::AVPacket,
        target_start_us: i64,
        rel_origin_set: &mut bool,
        rel_origin_us: &mut i64,
        reached_end: &mut bool,
        cancel: &CancelState,
    ) -> c_int {
        let nopts = av_nopts();
        let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();
        let frame_us = unsafe {
            if (*frame).pts != nopts {
                ffi::av_rescale_q((*frame).pts, frame_tb, rational(1, 1_000_000))
            } else {
                let fr = (*enc_ptr).framerate;
                let step_us = if fr.num > 0 && fr.den > 0 {
                    ffi::av_rescale_q(1, av_inv_q(fr), rational(1, 1_000_000))
                } else {
                    33333
                };
                (if *rel_origin_set {
                    *rel_origin_us
                } else {
                    target_start_us
                }) + self.encoded_frames * step_us
            }
        };

        if !*rel_origin_set {
            *rel_origin_set = true;
            *rel_origin_us = target_start_us.min(frame_us);
        }

        let rel_us = (frame_us - *rel_origin_us).max(0);
        if job.duration_ms > 0 && rel_us >= job.duration_ms * 1000 {
            *reached_end = true;
            unsafe { ffi::av_frame_unref(frame) };
            return 0;
        }

        // Enforce deterministic closed-GOP keyframes on every grid_duration_ms boundary.
        unsafe {
            if rel_us >= self.next_kf_rel_us {
                (*frame).pict_type = ffi::AV_PICTURE_TYPE_I;
                ffi::goby_frame_set_key(frame, 1);
                let grid_us = self.grid_ms * 1000;
                self.next_kf_rel_us = ((rel_us / grid_us) + 1) * grid_us;
            } else {
                (*frame).pict_type = ffi::AV_PICTURE_TYPE_NONE;
                ffi::goby_frame_set_key(frame, 0);
            }
        }

        let mut out_pts = unsafe {
            ffi::av_rescale_q(
                rel_us + job.start_ms * 1000,
                rational(1, 1_000_000),
                (*enc_ptr).time_base,
            )
        };
        if self.last_enc_pts != nopts && out_pts <= self.last_enc_pts {
            out_pts = self.last_enc_pts + 1;
        }
        self.last_enc_pts = out_pts;
        let feed_pts = if self.enc_epoch_base > 0 {
            if !self.enc_origin_set {
                self.enc_out_origin = out_pts;
                self.enc_origin_set = true;
            }
            let internal_pts = self.enc_epoch_base + (out_pts - self.enc_out_origin);
            self.enc_last_internal_pts = internal_pts;
            internal_pts
        } else {
            if out_pts > self.enc_last_internal_pts {
                self.enc_last_internal_pts = out_pts;
            }
            out_pts
        };
        unsafe {
            (*frame).pts = feed_pts;
        }

        let serr = unsafe {
            let rc = ffi::avcodec_send_frame(enc_ptr, frame);
            ffi::av_frame_unref(frame);
            rc
        };
        if serr < 0 {
            return serr;
        }
        self.encoded_frames += 1;

        self.drain_encoder(cmaf, enc_pkt, cancel)
    }

    #[allow(clippy::too_many_arguments)]
    fn push_frame_placebo(
        &mut self,
        job: &JobStartPayload,
        cmaf: &mut CmafFileOutput,
        sub_burner: Option<&BitmapSubtitleBurner>,
        in_frame: *mut ffi::AVFrame,
        frame_us: i64,
        enc_pkt: *mut ffi::AVPacket,
        target_start_us: i64,
        rel_origin_set: &mut bool,
        rel_origin_us: &mut i64,
        reached_end: &mut bool,
        cancel: &CancelState,
    ) -> Result<(), JobResult> {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(self.encoded_frames));
        }
        let Some(pl_ctx) = self.hw.pl_ctx.as_ref() else {
            self.filter_failed = true;
            return Err(JobResult::error(
                "filter_failed",
                true,
                "direct libplacebo context unavailable",
            ));
        };
        let Some(output_key) = self.placebo_output_key else {
            self.filter_failed = true;
            return Err(JobResult::error(
                "filter_failed",
                true,
                "direct libplacebo output pool key not initialized",
            ));
        };

        let nopts = av_nopts();
        let has_bmp = if let Some(burner) = sub_burner {
            if frame_us != nopts {
                if let Some((cue_id, cw, ch, rects)) = burner.active_gpu_cue(frame_us) {
                    if let Err(err) =
                        self.placebo_bmp_cache
                            .sync_cue(pl_ctx, cue_id, cw, ch, &rects)
                    {
                        self.filter_failed = true;
                        return Err(JobResult::error("filter_failed", true, err));
                    }
                    true
                } else {
                    self.placebo_bmp_cache.clear();
                    false
                }
            } else {
                self.placebo_bmp_cache.clear();
                false
            }
        } else {
            false
        };
        let frame_ms = if frame_us != nopts {
            frame_us.max(0) / 1000
        } else {
            job.start_ms.max(0)
        };

        let expected_frames_addr = if output_key.kind.is_hardware() {
            let enc_ptr = self
                .enc_ctx
                .as_ref()
                .map(|c| c.as_ptr())
                .unwrap_or(ptr::null());
            let addr = unsafe {
                if !enc_ptr.is_null()
                    && !(*enc_ptr).hw_frames_ctx.is_null()
                    && !(*(*enc_ptr).hw_frames_ctx).data.is_null()
                {
                    Some((*(*enc_ptr).hw_frames_ctx).data as usize)
                } else {
                    None
                }
            };
            if addr.is_none() {
                self.filter_failed = true;
                return Err(JobResult::error(
                    "filter_failed",
                    true,
                    format!(
                        "{} encoder missing AVHWFramesContext for direct libplacebo output",
                        output_key.kind.as_str()
                    ),
                ));
            }
            addr
        } else {
            None
        };

        let mut dst_frame = match self
            .hw
            .alloc_placebo_output_frame(&output_key, expected_frames_addr)
        {
            Ok(f) => f,
            Err(err) => {
                self.filter_failed = true;
                return Err(JobResult::error("filter_failed", true, err));
            }
        };
        let dst_ptr = dst_frame.as_mut_ptr();
        unsafe {
            (*dst_ptr).pts = (*in_frame).pts;
            (*dst_ptr).sample_aspect_ratio = self.placebo_dst_sar;
            if self.placebo_req.preserve_hdr {
                stamp_preserve_hdr_color(job, in_frame, dst_ptr);
            }
        }
        let bmp_opt = if has_bmp {
            Some(&mut self.placebo_bmp_cache)
        } else {
            None
        };
        if let Err(err) = unsafe {
            goby_placebo::render_frame_with_overlays(
                pl_ctx,
                in_frame,
                dst_ptr,
                &self.placebo_req,
                bmp_opt,
                self.placebo_ass.as_mut(),
                frame_ms,
            )
        } {
            self.filter_failed = true;
            return Err(JobResult::error("filter_failed", true, err));
        }
        let eerr = self.encode_and_mux_frame(
            job,
            cmaf,
            dst_ptr,
            self.src_tb,
            enc_pkt,
            target_start_us,
            rel_origin_set,
            rel_origin_us,
            reached_end,
            cancel,
        );

        if eerr < 0 {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(self.encoded_frames));
            }
            if cmaf.write_failed() {
                return Err(JobResult::error(
                    "output_write_failed",
                    false,
                    "output pipe write failed",
                ));
            }
            return Err(JobResult::error(
                "video_encode_failed",
                false,
                format!("video encode failed: {}", av_err_string(eerr)),
            ));
        }
        Ok(())
    }

    /// Processes a single decoded frame through either the direct `libplacebo`
    /// GPU render pass or the direct `libswscale` + `libass` CPU pipeline, then
    /// encodes and muxes the resulting output frame.
    #[allow(clippy::too_many_arguments)]
    pub(super) fn push_and_encode_frame(
        &mut self,
        job: &JobStartPayload,
        cmaf: &mut CmafFileOutput,
        sub_burner: Option<&BitmapSubtitleBurner>,
        in_frame: *mut ffi::AVFrame,
        frame_us: i64,
        filt_frame: *mut ffi::AVFrame,
        enc_pkt: *mut ffi::AVPacket,
        target_start_us: i64,
        rel_origin_set: &mut bool,
        rel_origin_us: &mut i64,
        reached_end: &mut bool,
        cancel: &CancelState,
    ) -> Result<(), JobResult> {
        if self.use_direct_placebo {
            return self.push_frame_placebo(
                job,
                cmaf,
                sub_burner,
                in_frame,
                frame_us,
                enc_pkt,
                target_start_us,
                rel_origin_set,
                rel_origin_us,
                reached_end,
                cancel,
            );
        }

        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(self.encoded_frames));
        }
        let Some(ref mut cp) = self.cpu_pipe else {
            self.filter_failed = true;
            return Err(JobResult::error(
                "filter_failed",
                true,
                "CPU video pipeline not initialized",
            ));
        };
        if let Err(err) = unsafe { cp.process_frame(job, in_frame, sub_burner, frame_us, filt_frame) }
        {
            self.filter_failed = true;
            return Err(JobResult::error("filter_failed", true, err));
        }

        let eerr = self.encode_and_mux_frame(
            job,
            cmaf,
            filt_frame,
            self.src_tb,
            enc_pkt,
            target_start_us,
            rel_origin_set,
            rel_origin_us,
            reached_end,
            cancel,
        );
        if eerr < 0 {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(self.encoded_frames));
            }
            if cmaf.write_failed() {
                return Err(JobResult::error(
                    "output_write_failed",
                    false,
                    "output pipe write failed",
                ));
            }
            return Err(JobResult::error(
                "video_encode_failed",
                false,
                format!("video encode failed: {}", av_err_string(eerr)),
            ));
        }
        Ok(())
    }
}

impl Drop for VideoEncPipe<'_> {
    fn drop(&mut self) {
        self.cpu_pipe = None;
        self.placebo_ass = None;
        self.placebo_bmp_cache.clear();
        self.placebo_output_key = None;
        self.enc_ctx = None;
        self.use_direct_placebo = false;
        self.initialized = false;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn resolve_clamped_framerate_handles_cfr_and_mkv_1000fps_vfr() {
        // Normal CFR 23.976 fps from sink
        let fr = resolve_clamped_framerate(
            rational(24000, 1001),
            rational(24000, 1001),
            rational(24000, 1001),
        );
        assert_eq!((fr.num, fr.den), (24000, 1001));

        // MKV 1000/1 VFR sink + guessed falls back to avg_frame_rate
        let vfr = resolve_clamped_framerate(
            rational(1000, 1),
            rational(1000, 1),
            rational(24000, 1001),
        );
        assert_eq!((vfr.num, vfr.den), (24000, 1001));

        // MKV 1000/1 VFR with missing avg_frame_rate clamps to 120/1
        let clamped_hi = resolve_clamped_framerate(rational(1000, 1), rational(0, 1), rational(0, 1));
        assert_eq!((clamped_hi.num, clamped_hi.den), (120, 1));

        // Tiny avg_frame_rate clamps to 1/1
        let clamped_lo = resolve_clamped_framerate(rational(0, 1), rational(0, 1), rational(1, 10));
        assert_eq!((clamped_lo.num, clamped_lo.den), (1, 1));

        // All invalid falls back to 30/1
        let fallback = resolve_clamped_framerate(rational(0, 1), rational(0, 0), rational(-1, 1));
        assert_eq!((fallback.num, fallback.den), (30, 1));
    }

    #[test]
    fn extract_hdr_static_side_data_encodes_mdcv_and_clli_boxes() {
        unsafe {
            let mut in_par = ffi::avcodec_parameters_alloc();
            assert!(!in_par.is_null());

            let mut mdm: ffi::AVMasteringDisplayMetadata = std::mem::zeroed();
            mdm.has_primaries = 1;
            mdm.has_luminance = 1;
            // R (0), G (1), B (2) in FFmpeg order -> mdcv writes G, B, R
            mdm.display_primaries[0][0] = rational(34000, 50000);
            mdm.display_primaries[0][1] = rational(16000, 50000);
            mdm.display_primaries[1][0] = rational(13250, 50000);
            mdm.display_primaries[1][1] = rational(34500, 50000);
            mdm.display_primaries[2][0] = rational(7500, 50000);
            mdm.display_primaries[2][1] = rational(3000, 50000);
            mdm.white_point[0] = rational(15635, 50000);
            mdm.white_point[1] = rational(16450, 50000);
            mdm.max_luminance = rational(1000, 1);
            mdm.min_luminance = rational(50, 10000);

            let clm = ffi::AVContentLightMetadata {
                MaxCLL: 1000,
                MaxFALL: 400,
            };

            let mdcv_in = ffi::av_packet_side_data_new(
                &mut (*in_par).coded_side_data,
                &mut (*in_par).nb_coded_side_data,
                ffi::AV_PKT_DATA_MASTERING_DISPLAY_METADATA,
                std::mem::size_of::<ffi::AVMasteringDisplayMetadata>(),
                0,
            );
            assert!(!mdcv_in.is_null());
            ptr::copy_nonoverlapping(
                &mdm as *const ffi::AVMasteringDisplayMetadata as *const u8,
                (*mdcv_in).data,
                std::mem::size_of::<ffi::AVMasteringDisplayMetadata>(),
            );

            let clli_in = ffi::av_packet_side_data_new(
                &mut (*in_par).coded_side_data,
                &mut (*in_par).nb_coded_side_data,
                ffi::AV_PKT_DATA_CONTENT_LIGHT_LEVEL,
                std::mem::size_of::<ffi::AVContentLightMetadata>(),
                0,
            );
            assert!(!clli_in.is_null());
            ptr::copy_nonoverlapping(
                &clm as *const ffi::AVContentLightMetadata as *const u8,
                (*clli_in).data,
                std::mem::size_of::<ffi::AVContentLightMetadata>(),
            );

            let (mdcv, clli) = extract_hdr_static_side_data(in_par, ptr::null());
            let mdcv = mdcv.expect("mdcv");
            let clli = clli.expect("clli");
            // Verify G(13250, 34500), B(7500, 3000), R(34000, 16000), W(15635, 16450), max=10_000_000, min=50
            assert_eq!(u16::from_be_bytes([mdcv[0], mdcv[1]]), 13250);
            assert_eq!(u16::from_be_bytes([mdcv[2], mdcv[3]]), 34500);
            assert_eq!(u16::from_be_bytes([mdcv[4], mdcv[5]]), 7500);
            assert_eq!(u16::from_be_bytes([mdcv[6], mdcv[7]]), 3000);
            assert_eq!(u16::from_be_bytes([mdcv[8], mdcv[9]]), 34000);
            assert_eq!(u16::from_be_bytes([mdcv[10], mdcv[11]]), 16000);
            assert_eq!(u16::from_be_bytes([mdcv[12], mdcv[13]]), 15635);
            assert_eq!(u16::from_be_bytes([mdcv[14], mdcv[15]]), 16450);
            assert_eq!(
                u32::from_be_bytes([mdcv[16], mdcv[17], mdcv[18], mdcv[19]]),
                10_000_000
            );
            assert_eq!(
                u32::from_be_bytes([mdcv[20], mdcv[21], mdcv[22], mdcv[23]]),
                50
            );
            assert_eq!(u16::from_be_bytes([clli[0], clli[1]]), 1000);
            assert_eq!(u16::from_be_bytes([clli[2], clli[3]]), 400);

            ffi::avcodec_parameters_free(&mut in_par);
        }
    }

    #[test]
    fn direct_placebo_pipeline_eligibility_rejects_missing_ctx_interlaced_and_subtitles() {
        let base_sw_job = JobStartPayload {
            video_codec: "h264".to_string(),
            decode_backend: "software".to_string(),
            encode_backend: "software".to_string(),
            target_width: 1280,
            target_height: 720,
            target_bit_depth: 8,
            ..Default::default()
        };

        // Software-only PersistentHwState has pl_ctx == None -> always false.
        let hw_no_pl = PersistentHwState::software_only();
        assert!(!can_use_direct_placebo_pipeline(&base_sw_job, &hw_no_pl));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            false,
            false,
            true,
            false,
            false,
            true,
            &base_sw_job
        ));

        // Cpu mode -> always false even when pl_ctx is present.
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Cpu,
            true,
            true,
            true,
            true,
            true,
            true,
            &base_sw_job
        ));

        // Progressive SW job with Placebo mode + pl_ctx -> eligible.
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            false,
            false,
            false,
            &base_sw_job
        ));

        // 10-bit progressive SW job (YUV420P10LE) -> eligible.
        let mut job_10bit = base_sw_job.clone();
        job_10bit.target_bit_depth = 10;
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            false,
            false,
            false,
            &job_10bit
        ));

        // Unsupported bit depth (12-bit) -> rejected.
        let mut job_12bit = base_sw_job.clone();
        job_12bit.target_bit_depth = 12;
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            true,
            &job_12bit
        ));

        // Interlaced source -> eligible via GPU PL_DEINTERLACE_YADIF.
        let mut interlaced = base_sw_job.clone();
        interlaced.source_interlaced = true;
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            false,
            &interlaced
        ));

        // Text subtitle burn-in -> eligible when libass is compiled in, rejected without it.
        let mut text_sub = base_sw_job.clone();
        text_sub.burn_subtitle_path = "/tmp/ep01.ass".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            true,
            &text_sub
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            false,
            &text_sub
        ));

        // Bitmap subtitle burn-in -> eligible via PL_OVERLAY_NORMAL RGBA atlas.
        let mut bmp_sub = base_sw_job.clone();
        bmp_sub.burn_subtitle_codec = "pgs".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            false,
            &bmp_sub
        ));

        // VA-API HW decode + VA-API HW encode requires both VA-API device & interop.
        let vaapi_job = JobStartPayload {
            video_codec: "hevc".to_string(),
            decode_backend: "vaapi".to_string(),
            encode_backend: "vaapi".to_string(),
            target_width: 1920,
            target_height: 1080,
            target_bit_depth: 10,
            ..Default::default()
        };
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            true,
            &vaapi_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            true,
            false,
            false,
            true,
            &vaapi_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            false,
            false,
            false,
            true,
            &vaapi_job
        ));

        // NVIDIA CUDA / NVENC jobs -> eligible when CUDA device is present.
        let mut cuda_job = base_sw_job.clone();
        cuda_job.decode_backend = "cuda".to_string();
        cuda_job.encode_backend = "nvenc".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            true,
            false,
            true,
            &cuda_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            true,
            &cuda_job
        ));

        // Native Vulkan Video HW decode + encode -> eligible when Vulkan device is present.
        let mut vk_job = base_sw_job.clone();
        vk_job.decode_backend = "vulkan".to_string();
        vk_job.encode_backend = "vulkan".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            false,
            true,
            true,
            &vk_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            false,
            true,
            &vk_job
        ));
    }

    #[test]
    fn placebo_route_snapshot_enforces_typed_cuda_vaapi_and_software_agreement() {
        // 1. Valid CUDA/NVENC control (8-bit NV12 and 10-bit P010LE).
        let cuda_key = resolve_placebo_output_key("nvenc", ffi::AV_PIX_FMT_NV12, 1920, 1080)
            .expect("resolve cuda output key");
        assert_eq!(cuda_key.kind, OutputPoolKind::Cuda);
        assert_eq!(cuda_key.encoder_pix_fmt(), ffi::AV_PIX_FMT_CUDA);

        let cuda_valid = PlaceboRouteSnapshot {
            output_key: cuda_key,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_CUDA,
            hw_device_addr: Some(0x1000),
            pool_frames_addr: Some(0x2000),
            enc_name: "h264_nvenc",
            enc_width: 1920,
            enc_height: 1080,
            enc_pix_fmt: ffi::AV_PIX_FMT_CUDA,
            enc_device_addr: Some(0x1000),
            enc_frames: Some(FramesCtxSnapshot {
                format: ffi::AV_PIX_FMT_CUDA,
                sw_format: ffi::AV_PIX_FMT_NV12,
                width: 1920,
                height: 1080,
                device_type: ffi::AV_HWDEVICE_TYPE_CUDA,
                frames_data_addr: 0x2000,
                device_data_addr: Some(0x1000),
            }),
        };
        assert!(verify_placebo_route_snapshot(&cuda_valid).is_ok());

        // Wave 0 regression witness: CUDA pool paired with AV_PIX_FMT_VAAPI must be rejected!
        let mut cuda_with_vaapi_pixfmt = cuda_valid;
        cuda_with_vaapi_pixfmt.enc_pix_fmt = ffi::AV_PIX_FMT_VAAPI;
        let err = verify_placebo_route_snapshot(&cuda_with_vaapi_pixfmt)
            .expect_err("CUDA pool + AV_PIX_FMT_VAAPI must be rejected");
        assert!(err.contains("pix_fmt"));

        // Mismatched encoder backend name (CUDA pool + h264_vaapi / libx264).
        let mut cuda_with_vaapi_enc = cuda_valid;
        cuda_with_vaapi_enc.enc_name = "h264_vaapi";
        assert!(verify_placebo_route_snapshot(&cuda_with_vaapi_enc).is_err());

        let mut cuda_with_sw_enc = cuda_valid;
        cuda_with_sw_enc.enc_name = "libx264";
        assert!(verify_placebo_route_snapshot(&cuda_with_sw_enc).is_err());

        // Mismatched active device type (VAAPI device for CUDA pool).
        let mut cuda_on_vaapi_dev = cuda_valid;
        cuda_on_vaapi_dev.hw_device_type = ffi::AV_HWDEVICE_TYPE_VAAPI;
        assert!(verify_placebo_route_snapshot(&cuda_on_vaapi_dev).is_err());

        // Mismatched pool vs encoder AVHWFramesContext pointer (e.g., stale pool across reuse).
        let mut cuda_stale_pool = cuda_valid;
        cuda_stale_pool.pool_frames_addr = Some(0x3000);
        assert!(verify_placebo_route_snapshot(&cuda_stale_pool).is_err());

        // Mismatched AVHWFramesContext internal format / sw_format / device pointer.
        let mut cuda_bad_frames_fmt = cuda_valid;
        cuda_bad_frames_fmt.enc_frames.as_mut().unwrap().format = ffi::AV_PIX_FMT_VAAPI;
        assert!(verify_placebo_route_snapshot(&cuda_bad_frames_fmt).is_err());

        let mut cuda_bad_frames_sw = cuda_valid;
        cuda_bad_frames_sw.enc_frames.as_mut().unwrap().sw_format = ffi::AV_PIX_FMT_P010LE;
        assert!(verify_placebo_route_snapshot(&cuda_bad_frames_sw).is_err());

        let mut cuda_bad_enc_dev = cuda_valid;
        cuda_bad_enc_dev.enc_device_addr = Some(0x9999);
        assert!(verify_placebo_route_snapshot(&cuda_bad_enc_dev).is_err());

        // 2. Valid VA-API control (10-bit P010LE) and CUDA pix_fmt rejection.
        let vaapi_key = resolve_placebo_output_key("vaapi", ffi::AV_PIX_FMT_P010LE, 3840, 2160)
            .expect("resolve vaapi output key");
        assert_eq!(vaapi_key.kind, OutputPoolKind::Vaapi);
        assert_eq!(vaapi_key.encoder_pix_fmt(), ffi::AV_PIX_FMT_VAAPI);

        let vaapi_valid = PlaceboRouteSnapshot {
            output_key: vaapi_key,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_VAAPI,
            hw_device_addr: Some(0x4000),
            pool_frames_addr: Some(0x5000),
            enc_name: "hevc_vaapi",
            enc_width: 3840,
            enc_height: 2160,
            enc_pix_fmt: ffi::AV_PIX_FMT_VAAPI,
            enc_device_addr: Some(0x4000),
            enc_frames: Some(FramesCtxSnapshot {
                format: ffi::AV_PIX_FMT_VAAPI,
                sw_format: ffi::AV_PIX_FMT_P010LE,
                width: 3840,
                height: 2160,
                device_type: ffi::AV_HWDEVICE_TYPE_VAAPI,
                frames_data_addr: 0x5000,
                device_data_addr: Some(0x4000),
            }),
        };
        assert!(verify_placebo_route_snapshot(&vaapi_valid).is_ok());

        let mut vaapi_with_cuda_pixfmt = vaapi_valid;
        vaapi_with_cuda_pixfmt.enc_pix_fmt = ffi::AV_PIX_FMT_CUDA;
        assert!(verify_placebo_route_snapshot(&vaapi_with_cuda_pixfmt).is_err());

        // 3. Valid Software control (both on software-only helper and on a VAAPI-warm helper
        // running HW-decode -> direct placebo -> software encode).
        let sw_key = resolve_placebo_output_key("software", ffi::AV_PIX_FMT_YUV420P, 1280, 720)
            .expect("resolve software output key");
        assert_eq!(sw_key.kind, OutputPoolKind::Software);
        assert_eq!(sw_key.encoder_pix_fmt(), ffi::AV_PIX_FMT_YUV420P);

        let sw_valid = PlaceboRouteSnapshot {
            output_key: sw_key,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_VAAPI,
            hw_device_addr: Some(0x4000),
            pool_frames_addr: None,
            enc_name: "libx264",
            enc_width: 1280,
            enc_height: 720,
            enc_pix_fmt: ffi::AV_PIX_FMT_YUV420P,
            enc_device_addr: None,
            enc_frames: None,
        };
        assert!(verify_placebo_route_snapshot(&sw_valid).is_ok());

        // Software pool must reject HW pix_fmt or attached HW frames/device.
        let mut sw_with_hw_pixfmt = sw_valid;
        sw_with_hw_pixfmt.enc_pix_fmt = ffi::AV_PIX_FMT_VAAPI;
        assert!(verify_placebo_route_snapshot(&sw_with_hw_pixfmt).is_err());

        let mut sw_with_hw_dev = sw_valid;
        sw_with_hw_dev.enc_device_addr = Some(0x4000);
        assert!(verify_placebo_route_snapshot(&sw_with_hw_dev).is_err());

        let mut sw_with_hw_enc = sw_valid;
        sw_with_hw_enc.enc_name = "h264_nvenc";
        assert!(verify_placebo_route_snapshot(&sw_with_hw_enc).is_err());

        // Unsupported backends / illegal sw_format must fail resolve_placebo_output_key.
        assert!(resolve_placebo_output_key("qsv", ffi::AV_PIX_FMT_NV12, 1280, 720).is_err());
        assert!(resolve_placebo_output_key("cuda", ffi::AV_PIX_FMT_YUV420P, 1280, 720).is_err());
        assert!(resolve_placebo_output_key("software", ffi::AV_PIX_FMT_CUDA, 1280, 720).is_err());
    }

    #[test]
    fn placebo_codec_ctx_and_session_reuse_reject_mismatched_pool_and_pix_fmt() {
        let codec = ["mpeg4", "libx264"].iter().find_map(|name| {
            let c = to_cstring(name)?;
            let p = unsafe { ffi::avcodec_find_encoder_by_name(c.as_ptr()) };
            if p.is_null() {
                None
            } else {
                Some((*name, p))
            }
        });
        let Some((enc_name, enc)) = codec else {
            return;
        };

        let hw = PersistentHwState::software_only();
        let sw_key = OutputPoolKey::software(ffi::AV_PIX_FMT_YUV420P, 64, 64);
        hw.ensure_placebo_output_pool(sw_key, 4)
            .expect("ensure software output pool");
        let pool_epoch = hw.pl_output_pool_epoch();

        let make_enc_ctx = |pix_fmt: ffi::AVPixelFormat, w: i32, h: i32| {
            let mut ctx = AvCodecCtx::alloc(enc).expect("alloc enc ctx");
            unsafe {
                let ep = ctx.as_mut_ptr();
                (*ep).width = w;
                (*ep).height = h;
                (*ep).pix_fmt = pix_fmt;
                (*ep).time_base = rational(1, 25);
                (*ep).framerate = rational(25, 1);
            }
            ctx
        };

        // Valid control passes live AVCodecContext agreement check.
        let good_ctx = make_enc_ctx(ffi::AV_PIX_FMT_YUV420P, 64, 64);
        assert!(unsafe {
            verify_placebo_codec_ctx_agreement(&sw_key, &hw, enc_name, good_ctx.as_ptr())
        }
        .is_ok());

        // Mismatched encoder pix_fmt (VAAPI or CUDA on software pool) is rejected.
        let bad_vaapi_ctx = make_enc_ctx(ffi::AV_PIX_FMT_VAAPI, 64, 64);
        assert!(unsafe {
            verify_placebo_codec_ctx_agreement(&sw_key, &hw, enc_name, bad_vaapi_ctx.as_ptr())
        }
        .is_err());

        let bad_cuda_ctx = make_enc_ctx(ffi::AV_PIX_FMT_CUDA, 64, 64);
        assert!(unsafe {
            verify_placebo_codec_ctx_agreement(&sw_key, &hw, enc_name, bad_cuda_ctx.as_ptr())
        }
        .is_err());

        // Mismatched dimensions are rejected.
        let bad_dim_ctx = make_enc_ctx(ffi::AV_PIX_FMT_YUV420P, 128, 64);
        assert!(unsafe {
            verify_placebo_codec_ctx_agreement(&sw_key, &hw, enc_name, bad_dim_ctx.as_ptr())
        }
        .is_err());

        // Session reuse check via VideoEncPipe::attach_cached_session.
        let sw_job = JobStartPayload {
            encode_backend: "software".to_string(),
            grid_duration_ms: 4000,
            ..Default::default()
        };
        let mut dummy_stream: ffi::AVStream = unsafe { std::mem::zeroed() };
        dummy_stream.time_base = rational(1, 90_000);

        // 1. Mismatched job encode_backend ("nvenc") vs cached software output_key -> rejected.
        let mut vp = VideoEncPipe::new(&hw);
        let nvenc_job = JobStartPayload {
            encode_backend: "nvenc".to_string(),
            grid_duration_ms: 4000,
            ..Default::default()
        };
        assert!(vp
            .attach_cached_session(
                &nvenc_job,
                &mut dummy_stream,
                CachedPlaceboVideoState {
                    req: RenderRequest::default(),
                    output_key: sw_key,
                    dst_sar: rational(1, 1),
                    ass: None,
                    hdr_mdcv: None,
                    hdr_clli: None,
                },
                make_enc_ctx(ffi::AV_PIX_FMT_YUV420P, 64, 64),
                0,
                pool_epoch,
                0,
                enc_name,
                false,
            )
            .is_err());
        assert!(!vp.initialized);

        // 2. Mismatched encoder pix_fmt inside cached session -> rejected.
        assert!(vp
            .attach_cached_session(
                &sw_job,
                &mut dummy_stream,
                CachedPlaceboVideoState {
                    req: RenderRequest::default(),
                    output_key: sw_key,
                    dst_sar: rational(1, 1),
                    ass: None,
                    hdr_mdcv: None,
                    hdr_clli: None,
                },
                make_enc_ctx(ffi::AV_PIX_FMT_VAAPI, 64, 64),
                0,
                pool_epoch,
                0,
                enc_name,
                false,
            )
            .is_err());
        assert!(!vp.initialized);

        // 3. Stale pl_output_pool_epoch -> rejected.
        assert!(vp
            .attach_cached_session(
                &sw_job,
                &mut dummy_stream,
                CachedPlaceboVideoState {
                    req: RenderRequest::default(),
                    output_key: sw_key,
                    dst_sar: rational(1, 1),
                    ass: None,
                    hdr_mdcv: None,
                    hdr_clli: None,
                },
                make_enc_ctx(ffi::AV_PIX_FMT_YUV420P, 64, 64),
                0,
                pool_epoch.wrapping_add(1),
                0,
                enc_name,
                false,
            )
            .is_err());
        assert!(!vp.initialized);

        // 4. Valid control opens and attaches cleanly, and swapping pl_output_pool prevents take_for_session.
        let mut open_good_ctx = good_ctx;
        let open_rc = unsafe { ffi::avcodec_open2(open_good_ctx.as_mut_ptr(), enc, ptr::null_mut()) };
        assert!(open_rc >= 0, "open test video encoder failed: {}", open_rc);
        assert!(vp
            .attach_cached_session(
                &sw_job,
                &mut dummy_stream,
                CachedPlaceboVideoState {
                    req: RenderRequest::default(),
                    output_key: sw_key,
                    dst_sar: rational(1, 1),
                    ass: None,
                    hdr_mdcv: None,
                    hdr_clli: None,
                },
                open_good_ctx,
                0,
                pool_epoch,
                0,
                enc_name,
                false,
            )
            .is_ok());
        assert!(vp.initialized);

        // Replacing the active pool invalidates returning the stale session to cache.
        hw.ensure_placebo_output_pool(
            OutputPoolKey::software(ffi::AV_PIX_FMT_YUV420P, 128, 64),
            4,
        )
        .expect("replace software pool");
        assert!(vp.take_for_session().is_none());
    }
}
