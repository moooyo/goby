use std::ffi::c_int;
use std::ptr;

use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_exit, av_err_string, av_inv_q, av_nopts, ffi, mktag_hvc1,
    rational, to_cstring, AvBufferRef, AvCodecCtx, AvDict, AvFilterGraph, AvFrame, AvPacket,
};
use goby_placebo::{
    AssOverlayRenderer, GpuBitmapOverlayCache, PipelineMode, PlaceboPreset, RenderRequest,
};
use crate::hw::{CachedVideoGraph, PersistentHwState, VideoGraphKey};

use super::bitmap_sub::BitmapSubtitleBurner;

use super::filters::{
    build_filter_descr_ex, can_run_cuda_hdr, can_run_qsv_hdr, can_run_vulkan_hdr,
    configure_filter_graph, is_hdr_source, is_hlg_source, should_preserve_hdr,
    HdrFilterCapabilities,
};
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

/// Copies static HDR10 mastering display (`mdcv`) and content light level (`clli`)
/// side-data from the input stream `codecpar` (or decoded `first_frame` SEI fallback)
/// onto the output stream `codecpar->coded_side_data` for `PreserveHDR` outputs.
unsafe fn copy_hdr_static_side_data(
    in_par: *const ffi::AVCodecParameters,
    first_frame: *const ffi::AVFrame,
    out_par: *mut ffi::AVCodecParameters,
) {
    if out_par.is_null() {
        return;
    }
    let pairs: &[(ffi::AVPacketSideDataType, ffi::AVFrameSideDataType)] = &[
        (
            ffi::AV_PKT_DATA_MASTERING_DISPLAY_METADATA,
            ffi::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA,
        ),
        (
            ffi::AV_PKT_DATA_CONTENT_LIGHT_LEVEL,
            ffi::AV_FRAME_DATA_CONTENT_LIGHT_LEVEL,
        ),
    ];

    for &(pkt_sd_type, frame_sd_type) in pairs {
        if !ffi::av_packet_side_data_get(
            (*out_par).coded_side_data,
            (*out_par).nb_coded_side_data,
            pkt_sd_type,
        )
        .is_null()
        {
            continue;
        }

        let mut src_ptr: *const u8 = ptr::null();
        let mut src_size: usize = 0;

        if !in_par.is_null() && !(*in_par).coded_side_data.is_null() && (*in_par).nb_coded_side_data > 0
        {
            let in_sd = ffi::av_packet_side_data_get(
                (*in_par).coded_side_data,
                (*in_par).nb_coded_side_data,
                pkt_sd_type,
            );
            if !in_sd.is_null() && !(*in_sd).data.is_null() && ((*in_sd).size as usize) > 0 {
                src_ptr = (*in_sd).data;
                src_size = (*in_sd).size as usize;
            }
        }

        if src_ptr.is_null() && !first_frame.is_null() {
            let f_sd = ffi::av_frame_get_side_data(first_frame, frame_sd_type);
            if !f_sd.is_null() && !(*f_sd).data.is_null() && ((*f_sd).size as usize) > 0 {
                src_ptr = (*f_sd).data;
                src_size = (*f_sd).size as usize;
            }
        }

        if !src_ptr.is_null() && src_size > 0 {
            let dst = ffi::av_packet_side_data_new(
                &mut (*out_par).coded_side_data,
                &mut (*out_par).nb_coded_side_data,
                pkt_sd_type,
                src_size,
                0,
            );
            if !dst.is_null() && !(*dst).data.is_null() {
                ptr::copy_nonoverlapping(src_ptr, (*dst).data, src_size);
            }
        }
    }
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
    None
}

pub(crate) fn is_job_eligible_for_direct_placebo(
    mode: PipelineMode,
    has_pl_ctx: bool,
    has_vaapi_device: bool,
    has_vaapi_interop: bool,
    has_cuda_device: bool,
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
    // Explicit custom FFmpeg filter_graph strings remain on AVFilterGraph.
    if !job.filter_graph.trim().is_empty() {
        return false;
    }
    // Target format must resolve to NV12 / P010LE / YUV420P / YUV420P10LE (8-bit or 10-bit).
    if job.target_bit_depth != 0 && job.target_bit_depth != 8 && job.target_bit_depth != 10 {
        return false;
    }
    let enc_is_sw =
        job.encode_backend.is_empty() || job.encode_backend.eq_ignore_ascii_case("software");
    let enc_is_vaapi = job.encode_backend.eq_ignore_ascii_case("vaapi");
    let enc_is_cuda = job.encode_backend.eq_ignore_ascii_case("cuda")
        || job.encode_backend.eq_ignore_ascii_case("nvenc");
    if !enc_is_sw
        && !(enc_is_vaapi && has_vaapi_device && has_vaapi_interop)
        && !(enc_is_cuda && has_cuda_device)
    {
        return false;
    }
    let dec_is_sw =
        job.decode_backend.is_empty() || job.decode_backend.eq_ignore_ascii_case("software");
    let dec_is_vaapi = job.decode_backend.eq_ignore_ascii_case("vaapi") && has_vaapi_interop;
    let dec_is_cuda = (job.decode_backend.eq_ignore_ascii_case("cuda")
        || job.decode_backend.eq_ignore_ascii_case("nvdec"))
        && has_cuda_device;
    let dec_is_vulkan = job.decode_backend.eq_ignore_ascii_case("vulkan");
    if !dec_is_sw && !dec_is_vaapi && !dec_is_cuda && !dec_is_vulkan {
        return false;
    }
    true
}

/// Pure eligibility predicate determining whether `job` can bypass
/// `AVFilterGraph` and run directly through `crates/goby-placebo` when
/// `GOBY_VIDEO_PIPELINE=placebo` is enabled.
pub fn can_use_direct_placebo_pipeline(job: &JobStartPayload, hw: &PersistentHwState) -> bool {
    let has_vaapi_device =
        hw.hw_device_type == ffi::AV_HWDEVICE_TYPE_VAAPI && hw.hw_device_ctx.is_some();
    let has_cuda_device =
        hw.hw_device_type == ffi::AV_HWDEVICE_TYPE_CUDA && hw.hw_device_ctx.is_some();
    is_job_eligible_for_direct_placebo(
        PipelineMode::from_env(),
        hw.pl_ctx.is_some(),
        has_vaapi_device,
        goby_placebo::ffi::has_vaapi(),
        has_cuda_device,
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
    owned_graph: Option<AvFilterGraph>,
    checked_out_graph: Option<CachedVideoGraph>,
    init_dec_frames_epoch: u64,
    pub(super) src_ctx: *mut ffi::AVFilterContext,
    sink_ctx: *mut ffi::AVFilterContext,
    pub(super) filter_failed: bool,
    use_direct_placebo: bool,
    placebo_req: RenderRequest,
    placebo_dst_w: i32,
    placebo_dst_h: i32,
    placebo_dst_sw_fmt: ffi::AVPixelFormat,
    placebo_dst_sar: ffi::AVRational,
    placebo_dst_is_vaapi: bool,
    placebo_bmp_cache: GpuBitmapOverlayCache,
    placebo_ass: Option<AssOverlayRenderer>,
    src_tb: ffi::AVRational,
    pts_offset: i64,
    pts_offset_set: bool,
    pub(super) enc_ctx: Option<AvCodecCtx>,
    enc_name: &'static str,
    enc_use_hw: bool,
    enc_epoch_base: i64,
    enc_out_origin: i64,
    enc_origin_set: bool,
    enc_last_internal_pts: i64,
    pub(super) enc_drained: bool,
    pub(super) out_stream: *mut ffi::AVStream,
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
            owned_graph: None,
            checked_out_graph: None,
            init_dec_frames_epoch: 0,
            src_ctx: ptr::null_mut(),
            sink_ctx: ptr::null_mut(),
            filter_failed: false,
            use_direct_placebo: false,
            placebo_req: RenderRequest::default(),
            placebo_dst_w: 0,
            placebo_dst_h: 0,
            placebo_dst_sw_fmt: ffi::AV_PIX_FMT_NONE,
            placebo_dst_sar: rational(1, 1),
            placebo_dst_is_vaapi: false,
            placebo_bmp_cache: GpuBitmapOverlayCache::new(),
            placebo_ass: None,
            src_tb: rational(0, 1),
            pts_offset: 0,
            pts_offset_set: false,
            enc_ctx: None,
            enc_name: "",
            enc_use_hw: false,
            enc_epoch_base: 0,
            enc_out_origin: 0,
            enc_origin_set: false,
            enc_last_internal_pts: 0,
            enc_drained: false,
            out_stream: ptr::null_mut(),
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

    #[allow(clippy::too_many_arguments)]
    pub(super) fn attach_cached_session(
        &mut self,
        job: &JobStartPayload,
        in_vstream: *mut ffi::AVStream,
        out_stream: *mut ffi::AVStream,
        vgraph: CachedVideoGraph,
        mut enc_ctx: AvCodecCtx,
        dec_frames_epoch: u64,
        venc_last_internal_pts: i64,
        venc_name: &'static str,
        venc_use_hw: bool,
    ) {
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
        self.src_ctx = vgraph.src_ctx;
        self.sink_ctx = vgraph.sink_ctx;
        self.checked_out_graph = Some(vgraph);
        self.owned_graph = None;
        self.init_dec_frames_epoch = dec_frames_epoch;
        self.filter_failed = false;
        self.use_direct_placebo = false;
        self.src_tb = unsafe { (*in_vstream).time_base };
        self.pts_offset = 0;
        self.pts_offset_set = false;
        self.enc_ctx = Some(enc_ctx);
        self.enc_name = venc_name;
        self.enc_use_hw = venc_use_hw;
        self.enc_epoch_base = venc_last_internal_pts.saturating_add(90_000).max(90_000);
        self.enc_out_origin = 0;
        self.enc_origin_set = false;
        self.enc_last_internal_pts = self.enc_epoch_base;
        self.enc_drained = false;
        self.out_stream = out_stream;
        self.initialized = true;
        self.next_kf_rel_us = 0;
        self.last_enc_pts = nopts;
        self.encoded_frames = 0;
        self.next_chunk_flush_us = nopts;
        self.has_unflushed_video = false;
    }

    pub(super) fn take_for_session(
        &mut self,
    ) -> Option<(CachedVideoGraph, AvCodecCtx, u64, i64, &'static str, bool)> {
        if !self.initialized
            || self.filter_failed
            || self.enc_drained
            || self.hw.dec_frames_epoch() != self.init_dec_frames_epoch
        {
            return None;
        }
        let g = self.checked_out_graph.as_ref()?;
        if g.sink_ctx.is_null() {
            return None;
        }
        let mut drained = false;
        if let Some(mut tmp) = AvFrame::alloc() {
            let eagain = av_err_eagain();
            for _ in 0..32 {
                let rc = unsafe { ffi::av_buffersink_get_frame(g.sink_ctx, tmp.as_mut_ptr()) };
                tmp.unref();
                if rc == eagain {
                    drained = true;
                    break;
                }
                if rc < 0 {
                    break;
                }
            }
        }
        if !drained {
            return None;
        }
        let graph = self.checked_out_graph.take()?;
        let enc_ctx = self.enc_ctx.take()?;
        self.src_ctx = ptr::null_mut();
        self.sink_ctx = ptr::null_mut();
        self.initialized = false;
        Some((
            graph,
            enc_ctx,
            self.init_dec_frames_epoch,
            self.enc_last_internal_pts,
            self.enc_name,
            self.enc_use_hw,
        ))
    }

    pub(super) fn owns_graph(&self) -> bool {
        self.owned_graph.is_some()
    }

    pub(super) fn uses_direct_placebo(&self) -> bool {
        self.use_direct_placebo
    }

    /// Resets a drained video encoder with `avcodec_flush_buffers` when the codec
    /// advertises `AV_CODEC_CAP_ENCODER_FLUSH`, clearing `enc_drained` so
    /// consecutive deterministic VOD batches reuse the warm `CachedStreamSession`.
    pub(super) fn try_reset_drained_encoder(&mut self) -> bool {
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
        ofmt: *mut ffi::AVFormatContext,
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
        let dst_hw_fmt = if dst_depth == 10 { "p010le" } else { "nv12" };
        let dst_sw_fmt = if dst_depth == 10 {
            "yuv420p10le"
        } else {
            "yuv420p"
        };

        let (frame_w, frame_h, frame_fmt, frame_hw_frames, src_sw_fmt) = unsafe {
            let f = &*first_frame;
            let mut sw = f.format as ffi::AVPixelFormat;
            if !f.hw_frames_ctx.is_null() {
                let hwfc = (*f.hw_frames_ctx).data as *const ffi::AVHWFramesContext;
                if !hwfc.is_null() {
                    sw = (*hwfc).sw_format;
                }
            }
            (f.width, f.height, f.format, f.hw_frames_ctx, sw)
        };
        let decoded_hw = !frame_hw_frames.is_null();

        let target_w = job.target_width;
        let target_h = job.target_height;
        let need_scale = target_w > 0 && target_h > 0 && (target_w != frame_w || target_h != frame_h);
        self.init_dec_frames_epoch = self.hw.dec_frames_epoch();

        let (src_tb, src_sar, src_fr, color_space, color_range, color_primaries, color_trc) = unsafe {
            let f = &*first_frame;
            let par = &*(*in_vstream).codecpar;
            (
                (*in_vstream).time_base,
                f.sample_aspect_ratio,
                ffi::av_guess_frame_rate(ifmt, in_vstream, ptr::null_mut()),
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
                if f.color_primaries != ffi::AVCOL_PRI_UNSPECIFIED {
                    f.color_primaries
                } else {
                    par.color_primaries
                },
                if f.color_trc != ffi::AVCOL_TRC_UNSPECIFIED {
                    f.color_trc
                } else {
                    par.color_trc
                },
            )
        };

        self.src_tb = src_tb;
        self.pts_offset = 0;
        self.pts_offset_set = false;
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

        let mut placebo_hw_frames: Option<AvBufferRef> = None;
        let mut direct_placebo_active = false;
        if want_direct_placebo && direct_out_w > 0 && direct_out_h > 0 {
            if use_hw_encode {
                let pool_res = if job.encode_backend.eq_ignore_ascii_case("cuda")
                    || job.encode_backend.eq_ignore_ascii_case("nvenc")
                {
                    self.hw
                        .ensure_cuda_output_pool(direct_sw_fmt, direct_out_w, direct_out_h, 16)
                } else {
                    self.hw
                        .ensure_vaapi_output_pool(direct_sw_fmt, direct_out_w, direct_out_h, 16)
                };
                match pool_res {
                    Ok(frames_ref) => {
                        placebo_hw_frames = Some(frames_ref);
                        direct_placebo_active = true;
                    }
                    Err(err) => {
                        eprintln!(
                            "goby-gpu-helper: direct libplacebo HW output pool failed ({}); falling back to avfilter",
                            err
                        );
                    }
                }
            } else {
                direct_placebo_active = true;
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
                        "goby-gpu-helper: direct libplacebo libass init failed ({}); falling back to avfilter",
                        err
                    );
                    direct_placebo_active = false;
                    placebo_hw_frames = None;
                }
            }
        }

        let mut graph_cacheable = false;
        let mut pending_graph_key: Option<VideoGraphKey> = None;

        if direct_placebo_active {
            self.owned_graph = None;
            self.checked_out_graph = None;
            self.src_ctx = ptr::null_mut();
            self.sink_ctx = ptr::null_mut();
            self.use_direct_placebo = true;
            self.placebo_req = RenderRequest {
                preset: PlaceboPreset::from_env(),
                preserve_hdr,
                deinterlace: job.source_interlaced,
            };
            self.placebo_dst_w = direct_out_w;
            self.placebo_dst_h = direct_out_h;
            self.placebo_dst_sw_fmt = direct_sw_fmt;
            self.placebo_dst_sar = direct_sar;
            self.placebo_dst_is_vaapi = use_hw_encode;
            self.placebo_bmp_cache.clear();
            self.placebo_ass = placebo_ass_renderer;
            self.hw.flush_placebo_cache();
        } else {
            self.use_direct_placebo = false;
            self.placebo_bmp_cache.clear();
            self.placebo_ass = None;

            let use_vulkan_hdr = can_run_vulkan_hdr(job, self.hw);
            let use_cuda_hdr = !use_vulkan_hdr && can_run_cuda_hdr(job, self.hw);
            let use_qsv_hdr = !use_vulkan_hdr && !use_cuda_hdr && can_run_qsv_hdr(job, self.hw);
            let use_reverse_hwmap =
                job.vaapi_vulkan_reverse_hwmap || self.hw.vaapi_vulkan_reverse_hwmap;

            let filter_descr = build_filter_descr_ex(
                job,
                decoded_hw,
                frame_fmt as ffi::AVPixelFormat,
                src_sw_fmt,
                use_hw_encode,
                HdrFilterCapabilities {
                    use_vulkan_hdr,
                    use_cuda_hdr,
                    use_qsv_hdr,
                    use_reverse_hwmap,
                    has_qsv_vaapi_parent: self.hw.vaapi_parent_ctx.is_some(),
                },
                need_scale,
                target_w,
                target_h,
                dst_depth,
                dst_hw_fmt,
                dst_sw_fmt,
            );

            let hw_frames_data = unsafe {
                if !frame_hw_frames.is_null() {
                    (*frame_hw_frames).data as usize
                } else {
                    0
                }
            };
            let hw_frames_cacheable = !decoded_hw
                || self
                    .hw
                    .cached_dec_frames_data_addr()
                    .map(|addr| addr == hw_frames_data && hw_frames_data != 0)
                    .unwrap_or(false);
            // Scope cached AVFilterGraph reuse strictly to consecutive jobs/seeks
            // sharing the same non-empty stream_key on progressive sources. Never
            // cache stateful temporal deinterlace graphs (bwdif/yadif_cuda/vpp_qsv)
            // across seeks, or buffered tail frames from t1 would leak into t2.
            graph_cacheable = hw_frames_cacheable
                && !job.stream_key.is_empty()
                && !job.source_interlaced
                && job.burn_subtitle_path.is_empty()
                && job.burn_subtitle_codec.trim().is_empty();
            let graph_threads = if job.threads > 0 { job.threads } else { 2 };

            {
                let should_inval = self
                    .hw
                    .cached_vgraph
                    .borrow()
                    .as_ref()
                    .map(|g| g.last_pushed_pts != nopts && g.last_pushed_pts > (i64::MAX / 4))
                    .unwrap_or(false);
                if should_inval {
                    self.hw.invalidate_vgraph();
                }
            }

            let graph_key = VideoGraphKey {
                stream_key: job.stream_key.clone(),
                hw_frames_data,
                filter_descr: filter_descr.clone(),
                width: frame_w,
                height: frame_h,
                format: frame_fmt,
                sw_format: src_sw_fmt,
                color_space,
                color_range,
                color_primaries,
                color_trc,
                tb_num: src_tb.num,
                tb_den: src_tb.den,
                sar_num: src_sar.num,
                sar_den: src_sar.den,
                fr_num: src_fr.num,
                fr_den: src_fr.den,
                use_vulkan_hdr,
                preserve_hdr,
                vaapi_vulkan_reverse_hwmap: use_reverse_hwmap,
                source_interlaced: job.source_interlaced,
                threads: graph_threads,
            };

            let cached_hit = if graph_cacheable {
                self.hw.checkout_matching_vgraph(&graph_key)
            } else {
                None
            };

            if let Some(g) = cached_hit {
                // Exclusively own the resident AVFilterGraph for this job (zero UAF even if
                // hw_get_format replaces the decoder surface pool mid-stream).
                self.src_ctx = g.src_ctx;
                self.sink_ctx = g.sink_ctx;
                self.owned_graph = None;
                self.checked_out_graph = Some(g);
            } else {
                // Drop any previous stream's cached filter graph cleanly before rebuilding.
                self.hw.invalidate_vgraph();

                let (graph, src_ctx, sink_ctx) = configure_filter_graph(
                    self.hw,
                    &filter_descr,
                    graph_threads,
                    frame_fmt,
                    src_tb,
                    frame_w,
                    frame_h,
                    src_sar,
                    src_fr,
                    color_space,
                    color_range,
                    frame_hw_frames,
                    use_vulkan_hdr,
                )?;

                self.owned_graph = Some(graph);
                self.checked_out_graph = None;
                self.src_ctx = src_ctx;
                self.sink_ctx = sink_ctx;
            }
            pending_graph_key = Some(graph_key);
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

        unsafe {
            let ctx = enc_ctx.as_mut_ptr();
            let (enc_w, enc_h, enc_pix_fmt, enc_sar, sink_fr) = if self.use_direct_placebo {
                let pix_fmt = if self.placebo_dst_is_vaapi {
                    ffi::AV_PIX_FMT_VAAPI
                } else {
                    self.placebo_dst_sw_fmt
                };
                (
                    self.placebo_dst_w,
                    self.placebo_dst_h,
                    pix_fmt,
                    self.placebo_dst_sar,
                    rational(0, 1),
                )
            } else {
                (
                    ffi::av_buffersink_get_w(self.sink_ctx),
                    ffi::av_buffersink_get_h(self.sink_ctx),
                    ffi::av_buffersink_get_format(self.sink_ctx) as ffi::AVPixelFormat,
                    ffi::av_buffersink_get_sample_aspect_ratio(self.sink_ctx),
                    ffi::av_buffersink_get_frame_rate(self.sink_ctx),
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
            if ((*(*ofmt).oformat).flags & (ffi::AVFMT_GLOBALHEADER as c_int)) != 0 {
                (*ctx).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;
            }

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
            } else {
                let sink_hw_frames = ffi::av_buffersink_get_hw_frames_ctx(self.sink_ctx);
                if !sink_hw_frames.is_null() {
                    (*ctx).hw_frames_ctx = ffi::av_buffer_ref(sink_hw_frames);
                }
            }
            if use_hw_encode {
                if let Some(ref dev_ctx) = self.hw.hw_device_ctx {
                    (*ctx).hw_device_ctx = ffi::av_buffer_ref(dev_ctx.as_ptr());
                }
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

        if self.out_stream.is_null() {
            self.out_stream = unsafe { ffi::avformat_new_stream(ofmt, ptr::null()) };
            if self.out_stream.is_null() {
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to create output video stream",
                ));
            }
        }

        let par_err = unsafe {
            ffi::avcodec_parameters_from_context((*self.out_stream).codecpar, enc_ctx.as_ptr())
        };
        if par_err < 0 {
            return Err(JobResult::error(
                "video_enc_init_failed",
                true,
                "video parameters_from_context failed",
            ));
        }
        unsafe {
            (*self.out_stream).time_base = (*enc_ctx.as_ptr()).time_base;
            if job.video_codec.eq_ignore_ascii_case("hevc")
                || job.video_codec.eq_ignore_ascii_case("h265")
            {
                (*(*self.out_stream).codecpar).codec_tag = mktag_hvc1();
            } else {
                (*(*self.out_stream).codecpar).codec_tag = 0;
            }
            if preserve_hdr {
                copy_hdr_static_side_data(
                    (*in_vstream).codecpar,
                    first_frame,
                    (*self.out_stream).codecpar,
                );
            }
        }

        self.enc_ctx = Some(enc_ctx);
        self.enc_name = enc_name;
        self.enc_use_hw = use_hw_encode;
        self.enc_epoch_base = 0;
        self.enc_out_origin = 0;
        self.enc_origin_set = false;
        self.enc_last_internal_pts = 0;
        self.enc_drained = false;

        if graph_cacheable {
            if let (Some(graph), Some(graph_key)) =
                (self.owned_graph.take(), pending_graph_key.take())
            {
                self.checked_out_graph = Some(PersistentHwState::new_cached_vgraph(
                    graph,
                    self.src_ctx,
                    self.sink_ctx,
                    graph_key,
                ));
            }
        }

        self.initialized = true;
        Ok(())
    }

    pub(super) fn push_frame_to_graph(&mut self, frame: *mut ffi::AVFrame) -> c_int {
        let nopts = av_nopts();
        let frame_pts = unsafe { (*frame).pts };
        if let Some(ref mut g) = self.checked_out_graph {
            if frame_pts != nopts {
                if !self.pts_offset_set {
                    self.pts_offset_set = true;
                    let last_pushed = g.last_pushed_pts;
                    if last_pushed != nopts && frame_pts <= last_pushed {
                        let mut step = 1i64;
                        if self.src_tb.num > 0 && self.src_tb.den > 0 {
                            step = unsafe {
                                ffi::av_rescale_q(1, rational(1, 1), self.src_tb).max(1)
                            };
                        }
                        self.pts_offset = (last_pushed + step) - frame_pts;
                    } else {
                        self.pts_offset = 0;
                    }
                }
                let adjusted_pts = frame_pts + self.pts_offset;
                unsafe {
                    (*frame).pts = adjusted_pts;
                }
                if g.last_pushed_pts == nopts || adjusted_pts > g.last_pushed_pts {
                    g.last_pushed_pts = adjusted_pts;
                }
            }
        }

        let err = unsafe {
            ffi::av_buffersrc_add_frame_flags(
                self.src_ctx,
                frame,
                (ffi::AV_BUFFERSRC_FLAG_KEEP_REF | ffi::AV_BUFFERSRC_FLAG_PUSH) as c_int,
            )
        };
        if err < 0 {
            self.filter_failed = true;
        }
        err
    }

    pub(super) fn drain_encoder(
        &mut self,
        ofmt: *mut ffi::AVFormatContext,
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

            let pkt_us = unsafe {
                let enc_tb = (*enc_ptr).time_base;
                let out_tb = (*self.out_stream).time_base;
                ffi::av_packet_rescale_ts(enc_pkt, enc_tb, out_tb);
                (*enc_pkt).stream_index = (*self.out_stream).index;
                let pkt_ts = if (*enc_pkt).dts != nopts {
                    (*enc_pkt).dts
                } else {
                    (*enc_pkt).pts
                };
                if pkt_ts != nopts {
                    ffi::av_rescale_q(pkt_ts, out_tb, rational(1, 1_000_000))
                } else {
                    nopts
                }
            };

            if self.chunk_ms > 0 && self.has_unflushed_video {
                let is_kf = unsafe { ((*enc_pkt).flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0 };
                let hit_chunk = pkt_us != nopts
                    && self.next_chunk_flush_us != nopts
                    && pkt_us >= self.next_chunk_flush_us;
                if is_kf || hit_chunk {
                    // 1. Drain av_interleaved_write_frame's interleaver queue into movenc.
                    let ferr = unsafe { ffi::av_interleaved_write_frame(ofmt, ptr::null_mut()) };
                    if ferr < 0 {
                        unsafe { ffi::av_packet_unref(enc_pkt) };
                        return ferr;
                    }
                    // 2. Trigger movenc's frag_custom moof+mdat fragment flush immediately.
                    let ferr2 = unsafe { ffi::av_write_frame(ofmt, ptr::null_mut()) };
                    if ferr2 < 0 {
                        unsafe { ffi::av_packet_unref(enc_pkt) };
                        return ferr2;
                    }
                    unsafe {
                        if !(*ofmt).pb.is_null() {
                            ffi::avio_flush((*ofmt).pb);
                        }
                    }
                    self.has_unflushed_video = false;
                    self.first_chunk_flushed = true;
                    self.next_chunk_flush_us = nopts;
                }
            }

            let werr = unsafe {
                let rc = ffi::av_interleaved_write_frame(ofmt, enc_pkt);
                ffi::av_packet_unref(enc_pkt);
                rc
            };
            if werr < 0 {
                return werr;
            }

            if self.chunk_ms > 0 {
                self.has_unflushed_video = true;
                if self.next_chunk_flush_us == nopts && pkt_us != nopts {
                    let step_ms = if !self.first_chunk_flushed && self.first_chunk_ms > 0 {
                        self.first_chunk_ms
                    } else {
                        self.chunk_ms
                    };
                    self.next_chunk_flush_us = pkt_us + step_ms * 1000;
                }
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn encode_and_mux_frame(
        &mut self,
        job: &JobStartPayload,
        ofmt: *mut ffi::AVFormatContext,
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

        self.drain_encoder(ofmt, enc_pkt, cancel)
    }

    #[allow(clippy::too_many_arguments)]
    fn push_frame_placebo(
        &mut self,
        job: &JobStartPayload,
        ofmt: *mut ffi::AVFormatContext,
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

        let eerr = if self.placebo_dst_is_vaapi {
            let mut hw_dst = match self.hw.alloc_placebo_vaapi_output_frame() {
                Ok(f) => f,
                Err(err) => {
                    self.filter_failed = true;
                    return Err(JobResult::error("filter_failed", true, err));
                }
            };
            let dst_ptr = hw_dst.as_mut_ptr();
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
            self.encode_and_mux_frame(
                job,
                ofmt,
                dst_ptr,
                self.src_tb,
                enc_pkt,
                target_start_us,
                rel_origin_set,
                rel_origin_us,
                reached_end,
                cancel,
            )
        } else {
            let alloc_rc = unsafe {
                ffi::av_frame_unref(filt_frame);
                (*filt_frame).format = self.placebo_dst_sw_fmt as c_int;
                (*filt_frame).width = self.placebo_dst_w;
                (*filt_frame).height = self.placebo_dst_h;
                (*filt_frame).sample_aspect_ratio = self.placebo_dst_sar;
                ffi::av_frame_get_buffer(filt_frame, 32)
            };
            if alloc_rc < 0 {
                self.filter_failed = true;
                return Err(JobResult::error(
                    "oom",
                    false,
                    format!(
                        "av_frame_get_buffer for placebo output failed: {}",
                        av_err_string(alloc_rc)
                    ),
                ));
            }
            unsafe {
                (*filt_frame).pts = (*in_frame).pts;
                if self.placebo_req.preserve_hdr {
                    stamp_preserve_hdr_color(job, in_frame, filt_frame);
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
                    filt_frame,
                    &self.placebo_req,
                    bmp_opt,
                    self.placebo_ass.as_mut(),
                    frame_ms,
                )
            } {
                unsafe { ffi::av_frame_unref(filt_frame) };
                self.filter_failed = true;
                return Err(JobResult::error("filter_failed", true, err));
            }
            self.encode_and_mux_frame(
                job,
                ofmt,
                filt_frame,
                self.src_tb,
                enc_pkt,
                target_start_us,
                rel_origin_set,
                rel_origin_us,
                reached_end,
                cancel,
            )
        };

        if eerr < 0 {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(self.encoded_frames));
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
    /// GPU render pass or the legacy `AVFilterGraph` push/pull path, then
    /// encodes and muxes the resulting output frame(s).
    #[allow(clippy::too_many_arguments)]
    pub(super) fn push_and_encode_frame(
        &mut self,
        job: &JobStartPayload,
        ofmt: *mut ffi::AVFormatContext,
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
                ofmt,
                sub_burner,
                in_frame,
                frame_us,
                filt_frame,
                enc_pkt,
                target_start_us,
                rel_origin_set,
                rel_origin_us,
                reached_end,
                cancel,
            );
        }

        let perr = self.push_frame_to_graph(in_frame);
        if perr < 0 {
            return Err(JobResult::error(
                "filter_failed",
                true,
                format!("buffersrc_add_frame failed: {}", av_err_string(perr)),
            ));
        }

        let eerr = self.pull_and_encode(
            job,
            ofmt,
            filt_frame,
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
            return Err(JobResult::error(
                "video_encode_failed",
                false,
                format!("video encode failed: {}", av_err_string(eerr)),
            ));
        }
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn pull_and_encode(
        &mut self,
        job: &JobStartPayload,
        ofmt: *mut ffi::AVFormatContext,
        filt_frame: *mut ffi::AVFrame,
        enc_pkt: *mut ffi::AVPacket,
        target_start_us: i64,
        rel_origin_set: &mut bool,
        rel_origin_us: &mut i64,
        reached_end: &mut bool,
        cancel: &CancelState,
    ) -> c_int {
        if self.use_direct_placebo || self.sink_ctx.is_null() {
            return 0;
        }
        let eagain = av_err_eagain();
        let eof = av_err_eof();
        let nopts = av_nopts();
        let sink_tb = unsafe { ffi::av_buffersink_get_time_base(self.sink_ctx) };

        loop {
            if cancel.is_canceled_or_shutdown() {
                return av_err_exit();
            }
            let err = unsafe { ffi::av_buffersink_get_frame(self.sink_ctx, filt_frame) };
            if err == eagain || err == eof {
                if err == eof && !self.owns_graph() {
                    self.filter_failed = true;
                }
                return 0;
            }
            if err < 0 {
                self.filter_failed = true;
                return err;
            }

            unsafe {
                if self.pts_offset != 0 && (*filt_frame).pts != nopts {
                    let off_sink = if sink_tb.num == self.src_tb.num && sink_tb.den == self.src_tb.den
                    {
                        self.pts_offset
                    } else {
                        ffi::av_rescale_q(self.pts_offset, self.src_tb, sink_tb)
                    };
                    (*filt_frame).pts -= off_sink;
                }
            }

            let rc = self.encode_and_mux_frame(
                job,
                ofmt,
                filt_frame,
                sink_tb,
                enc_pkt,
                target_start_us,
                rel_origin_set,
                rel_origin_us,
                reached_end,
                cancel,
            );
            if rc < 0 || *reached_end {
                return rc;
            }
        }
    }
}

impl Drop for VideoEncPipe<'_> {
    fn drop(&mut self) {
        self.owned_graph = None;
        if let Some(g) = self.checked_out_graph.take() {
            let epoch_ok = self.hw.dec_frames_epoch() == self.init_dec_frames_epoch;
            let mut can_return = !self.filter_failed && epoch_ok && !g.sink_ctx.is_null();
            if can_return {
                let mut drained = false;
                if let Some(mut tmp) = AvFrame::alloc() {
                    let eagain = av_err_eagain();
                    for _ in 0..32 {
                        let rc = unsafe {
                            ffi::av_buffersink_get_frame(g.sink_ctx, tmp.as_mut_ptr())
                        };
                        tmp.unref();
                        if rc == eagain {
                            drained = true;
                            break;
                        }
                        if rc < 0 {
                            break;
                        }
                    }
                }
                can_return = drained;
            }
            if can_return {
                self.hw.return_cached_vgraph(g);
            }
        }
        self.src_ctx = ptr::null_mut();
        self.sink_ctx = ptr::null_mut();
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
    fn copy_hdr_static_side_data_transfers_mdcv_and_clli_to_output_codecpar() {
        unsafe {
            let mut in_par = ffi::avcodec_parameters_alloc();
            let mut out_par = ffi::avcodec_parameters_alloc();
            assert!(!in_par.is_null() && !out_par.is_null());

            let mdcv_bytes: [u8; 8] = [1, 2, 3, 4, 5, 6, 7, 8];
            let clli_bytes: [u8; 8] = [10, 20, 30, 40, 50, 60, 70, 80];

            let mdcv_in = ffi::av_packet_side_data_new(
                &mut (*in_par).coded_side_data,
                &mut (*in_par).nb_coded_side_data,
                ffi::AV_PKT_DATA_MASTERING_DISPLAY_METADATA,
                mdcv_bytes.len(),
                0,
            );
            assert!(!mdcv_in.is_null());
            ptr::copy_nonoverlapping(mdcv_bytes.as_ptr(), (*mdcv_in).data, mdcv_bytes.len());

            let clli_in = ffi::av_packet_side_data_new(
                &mut (*in_par).coded_side_data,
                &mut (*in_par).nb_coded_side_data,
                ffi::AV_PKT_DATA_CONTENT_LIGHT_LEVEL,
                clli_bytes.len(),
                0,
            );
            assert!(!clli_in.is_null());
            ptr::copy_nonoverlapping(clli_bytes.as_ptr(), (*clli_in).data, clli_bytes.len());

            copy_hdr_static_side_data(in_par, ptr::null(), out_par);

            let mdcv_out = ffi::av_packet_side_data_get(
                (*out_par).coded_side_data,
                (*out_par).nb_coded_side_data,
                ffi::AV_PKT_DATA_MASTERING_DISPLAY_METADATA,
            );
            assert!(!mdcv_out.is_null());
            assert_eq!(
                std::slice::from_raw_parts((*mdcv_out).data, (*mdcv_out).size as usize),
                &mdcv_bytes
            );

            let clli_out = ffi::av_packet_side_data_get(
                (*out_par).coded_side_data,
                (*out_par).nb_coded_side_data,
                ffi::AV_PKT_DATA_CONTENT_LIGHT_LEVEL,
            );
            assert!(!clli_out.is_null());
            assert_eq!(
                std::slice::from_raw_parts((*clli_out).data, (*clli_out).size as usize),
                &clli_bytes
            );

            ffi::avcodec_parameters_free(&mut in_par);
            ffi::avcodec_parameters_free(&mut out_par);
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
            true,
            &base_sw_job
        ));

        // AvFilter mode (default) -> always false even when pl_ctx is present.
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::AvFilter,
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
            &job_12bit
        ));

        // Interlaced source -> eligible in Phase 2 via GPU PL_DEINTERLACE_YADIF.
        let mut interlaced = base_sw_job.clone();
        interlaced.source_interlaced = true;
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            &interlaced
        ));

        // Text subtitle burn-in -> eligible in Phase 3 when libass is compiled in, rejected without it.
        let mut text_sub = base_sw_job.clone();
        text_sub.burn_subtitle_path = "/tmp/ep01.ass".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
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
            false,
            &text_sub
        ));

        // Bitmap subtitle burn-in -> eligible in Phase 3 via PL_OVERLAY_NORMAL RGBA atlas.
        let mut bmp_sub = base_sw_job.clone();
        bmp_sub.burn_subtitle_codec = "pgs".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            false,
            &bmp_sub
        ));

        // Custom filter_graph override -> rejected.
        let mut custom_fg = base_sw_job.clone();
        custom_fg.filter_graph = "scale=640:360".to_string();
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            &custom_fg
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
            true,
            &vaapi_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            true,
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
            true,
            &vaapi_job
        ));

        // NVIDIA CUDA / NVENC jobs -> eligible in Phase 2 when CUDA device is present.
        let mut cuda_job = base_sw_job.clone();
        cuda_job.decode_backend = "cuda".to_string();
        cuda_job.encode_backend = "nvenc".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            true,
            true,
            &cuda_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            true,
            &cuda_job
        ));
    }
}
