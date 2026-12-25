use std::ffi::c_int;
use std::ptr;

use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_exit, av_err_string, av_err_unknown, av_inv_q, av_nopts, ffi,
    pack_content_light_level_box, pack_mastering_display_box, rational, to_cstring, AvBufferRef,
    AvCodecCtx, AvDict, AvPacket,
};
use goby_mediaframe::{CmafFileOutput, Codec, SampleInput, TrackConfig, VideoColorInfo, NOPTS};
use goby_placebo::{OutputPoolKey, PlaceboPreset, RenderRequest};
use goby_sub_render::AssOverlayRenderer;

use crate::hw_device::PersistentHwState;
use crate::session::{verify_cpu_codec_ctx_agreement, CachedVideoProcessor};

use super::color::{is_hdr_source, is_hlg_source, should_preserve_hdr};
use super::cpu_pipe::CpuVideoPipeline;
use super::pipeline::{
    resolve_chunk_duration_ms, resolve_first_chunk_duration_ms, SUB_MS_BOUNDARY_TOL_US,
};
use super::placebo_route::{
    resolve_placebo_init_key, resolve_sw_output_pixel_format, verify_cached_session_backend,
    verify_placebo_codec_ctx_agreement, PlaceboProcessor,
};

/// Resolves a safe encoder framerate clamped to `[1, 120]` fps.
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

/// Extracts static HDR10 mastering display (`mdcv`, 24 bytes) and content light
/// level (`clli`, 4 bytes) ISO-BMFF payloads for `PreserveHDR` CMAF init segments.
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
        pack_mastering_display_box(m)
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
        pack_content_light_level_box(c)
    });

    (mdcv, clli)
}

pub fn resolve_video_encoder_name(codec: &str, encode_backend: &str) -> Option<&'static str> {
    #[derive(Clone, Copy)]
    enum VideoCodecKind {
        H264,
        Hevc,
        Av1,
    }

    let kind = if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
        VideoCodecKind::H264
    } else if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
        VideoCodecKind::Hevc
    } else if codec.eq_ignore_ascii_case("av1") {
        VideoCodecKind::Av1
    } else {
        return None;
    };

    match encode_backend.to_ascii_lowercase().as_str() {
        "" | "software" => match kind {
            VideoCodecKind::H264 => Some("libx264"),
            VideoCodecKind::Hevc => Some("libx265"),
            VideoCodecKind::Av1 => Some("libsvtav1"),
        },
        "vaapi" => match kind {
            VideoCodecKind::H264 => Some("h264_vaapi"),
            VideoCodecKind::Hevc => Some("hevc_vaapi"),
            VideoCodecKind::Av1 => Some("av1_vaapi"),
        },
        "nvenc" | "cuda" => match kind {
            VideoCodecKind::H264 => Some("h264_nvenc"),
            VideoCodecKind::Hevc => Some("hevc_nvenc"),
            VideoCodecKind::Av1 => Some("av1_nvenc"),
        },
        "qsv" => match kind {
            VideoCodecKind::H264 => Some("h264_qsv"),
            VideoCodecKind::Hevc => Some("hevc_qsv"),
            VideoCodecKind::Av1 => Some("av1_qsv"),
        },
        "videotoolbox" => match kind {
            VideoCodecKind::H264 => Some("h264_videotoolbox"),
            VideoCodecKind::Hevc => Some("hevc_videotoolbox"),
            VideoCodecKind::Av1 => None,
        },
        "vulkan" => match kind {
            VideoCodecKind::H264 => Some("h264_vulkan"),
            VideoCodecKind::Hevc => Some("hevc_vulkan"),
            VideoCodecKind::Av1 => Some("av1_vulkan"),
        },
        _ => None,
    }
}

/// Active frame-processing route for a `VideoEncPipe`.
pub(super) enum FrameProcessor {
    Placebo(PlaceboProcessor),
    Cpu(CpuVideoPipeline),
}

impl FrameProcessor {
    fn output_geometry(&self) -> (i32, i32, ffi::AVPixelFormat, ffi::AVRational) {
        match self {
            FrameProcessor::Placebo(p) => (
                p.output_key.width,
                p.output_key.height,
                p.output_key.encoder_pix_fmt(),
                p.dst_sar,
            ),
            FrameProcessor::Cpu(c) => (c.out_w(), c.out_h(), c.encoder_pix_fmt(), c.dst_sar()),
        }
    }

    pub(super) fn placebo_output_key(&self) -> Option<OutputPoolKey> {
        match self {
            FrameProcessor::Placebo(p) => Some(p.output_key),
            FrameProcessor::Cpu(_) => None,
        }
    }
}

/// Exclusive encoder + CMAF mux-timing state owned by Stage 3 of the 3-stage
/// async pipeline (and reused directly by the synchronous path).
pub(super) struct VideoEncoderState {
    pub(super) enc_ctx: Option<AvCodecCtx>,
    pub(super) enc_name: &'static str,
    pub(super) enc_use_hw: bool,
    pub(super) enc_epoch_base: i64,
    pub(super) enc_out_origin: i64,
    pub(super) enc_origin_set: bool,
    pub(super) enc_last_internal_pts: i64,
    pub(super) enc_drained: bool,
    pub(super) force_next_idr: bool,
    pub(super) open_count: u64,
    pub(super) next_kf_rel_us: i64,
    pub(super) last_enc_pts: i64,
    pub(super) encoded_frames: i64,
    pub(super) grid_ms: i64,
    pub(super) chunk_ms: i64,
    pub(super) first_chunk_ms: i64,
    pub(super) first_chunk_flushed: bool,
    pub(super) next_chunk_flush_us: i64,
    pub(super) has_unflushed_video: bool,
}

// SAFETY: `VideoEncoderState` exclusively owns its `AvCodecCtx` (which has no
// thread-affinity requirement when accessed by one thread at a time) and
// primitive timing/chunk counters. Inside the 3-stage pipeline scope, Stage 3
// holds the sole `&mut VideoEncoderState` borrow.
unsafe impl Send for VideoEncoderState {}

impl VideoEncoderState {
    fn new() -> Self {
        let nopts = av_nopts();
        Self {
            enc_ctx: None,
            enc_name: "",
            enc_use_hw: false,
            enc_epoch_base: 0,
            enc_out_origin: 0,
            enc_origin_set: false,
            enc_last_internal_pts: 0,
            enc_drained: false,
            force_next_idr: false,
            open_count: 0,
            next_kf_rel_us: 0,
            last_enc_pts: nopts,
            encoded_frames: 0,
            grid_ms: 4000,
            chunk_ms: 0,
            first_chunk_ms: 0,
            first_chunk_flushed: false,
            next_chunk_flush_us: nopts,
            has_unflushed_video: false,
        }
    }

    pub(super) fn framerate_step_us(&self) -> i64 {
        let Some(ref enc) = self.enc_ctx else {
            return 33_333;
        };
        unsafe {
            let fr = (*enc.as_ptr()).framerate;
            if fr.num > 0 && fr.den > 0 {
                ffi::av_rescale_q(1, av_inv_q(fr), rational(1, 1_000_000))
            } else {
                33_333
            }
        }
    }

    pub(super) fn framerate_step_ticks(&self) -> i64 {
        let Some(ref enc) = self.enc_ctx else {
            return 3_000;
        };
        unsafe {
            let ep = enc.as_ptr();
            let fr = (*ep).framerate;
            let tb = (*ep).time_base;
            if fr.num > 0 && fr.den > 0 && tb.num > 0 && tb.den > 0 {
                ffi::av_rescale_q(1, av_inv_q(fr), tb).max(1)
            } else {
                3_000
            }
        }
    }

    /// Advances the internal encoder PTS epoch and forces an IDR keyframe for
    /// an in-place `OpSeek` WITHOUT draining (`avcodec_send_frame(NULL)`) or
    /// reopening `enc_ctx`, keeping the live encoder 100% warm.
    pub(super) fn reset_for_in_place_seek(&mut self, grid_ms: i64, requested_chunk_ms: i64) {
        let nopts = av_nopts();
        if let Some(ref mut enc) = self.enc_ctx {
            if let Some(mut tmp_pkt) = AvPacket::alloc() {
                unsafe {
                    let ep = enc.as_mut_ptr();
                    while ffi::avcodec_receive_packet(ep, tmp_pkt.as_mut_ptr()) >= 0 {
                        tmp_pkt.unref();
                    }
                }
            }
        }
        let step_ticks = self.framerate_step_ticks().max(1);
        let min_jump = step_ticks.saturating_mul(2).max(1);
        self.enc_epoch_base = self
            .enc_last_internal_pts
            .saturating_add(min_jump)
            .max(min_jump);
        self.enc_out_origin = 0;
        self.enc_origin_set = false;
        self.enc_last_internal_pts = self.enc_epoch_base;
        self.enc_drained = false;
        if grid_ms > 0 {
            self.grid_ms = grid_ms;
        }
        self.chunk_ms = resolve_chunk_duration_ms(self.grid_ms, requested_chunk_ms);
        self.first_chunk_ms = resolve_first_chunk_duration_ms(self.chunk_ms);
        self.first_chunk_flushed = false;
        self.next_kf_rel_us = 0;
        self.force_next_idr = true;
        self.last_enc_pts = nopts;
        self.next_chunk_flush_us = nopts;
        self.has_unflushed_video = false;
    }

    pub(super) fn expected_hw_frames_addr(
        &self,
        key: &OutputPoolKey,
    ) -> Result<Option<usize>, String> {
        let enc_ptr = self
            .enc_ctx
            .as_ref()
            .map(|c| c.as_ptr())
            .unwrap_or(ptr::null());
        unsafe { PlaceboProcessor::extract_expected_hw_frames_addr(key, enc_ptr) }
    }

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
                let res = cmaf.push_sample(SampleInput {
                    dts: if pkt_dts != nopts { pkt_dts } else { NOPTS },
                    pts: if pkt_pts != nopts { pkt_pts } else { NOPTS },
                    duration: pkt_dur,
                    is_keyframe: is_kf,
                    data,
                });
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

    /// Stamps keyframe flags and monotonic/rebased PTS onto a rendered `frame`,
    /// sends it to the encoder, unrefs `frame` immediately to return its surface
    /// to the output pool, and drains resulting packets into `cmaf`.
    pub(super) fn encode_and_mux_rendered_frame(
        &mut self,
        start_ms: i64,
        cmaf: &mut CmafFileOutput,
        frame: *mut ffi::AVFrame,
        rel_us: i64,
        enc_pkt: *mut ffi::AVPacket,
        cancel: &CancelState,
    ) -> c_int {
        let nopts = av_nopts();
        let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();

        unsafe {
            let aligned_rel_us = rel_us.saturating_add(SUB_MS_BOUNDARY_TOL_US);
            if self.force_next_idr || aligned_rel_us >= self.next_kf_rel_us {
                self.force_next_idr = false;
                (*frame).pict_type = ffi::AV_PICTURE_TYPE_I;
                ffi::goby_frame_set_key(frame, 1);
                let grid_us = self.grid_ms * 1000;
                self.next_kf_rel_us = ((aligned_rel_us / grid_us) + 1) * grid_us;
            } else {
                (*frame).pict_type = ffi::AV_PICTURE_TYPE_NONE;
                ffi::goby_frame_set_key(frame, 0);
            }
        }

        let mut out_pts = unsafe {
            ffi::av_rescale_q(
                rel_us + start_ms * 1000,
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
}

pub(super) struct VideoEncPipe<'a> {
    hw: &'a PersistentHwState,
    pub(super) processor: Option<FrameProcessor>,
    /// Warm `libplacebo` or CPU (`SwsScaler` + LUTs + `libass` + HW upload pool)
    /// state carried over from a completed window whose non-flushable encoder
    /// had to be drained and reopened.
    stashed_processor: Option<CachedVideoProcessor>,
    init_dec_frames_epoch: u64,
    init_pl_output_pool_epoch: u64,
    pub(super) filter_failed: bool,
    pub(super) enc: VideoEncoderState,
    dst_bit_depth: u8,
    hdr_mdcv: Option<[u8; 24]>,
    hdr_clli: Option<[u8; 4]>,
    pub(super) initialized: bool,
}

impl<'a> VideoEncPipe<'a> {
    pub(super) fn new(hw: &'a PersistentHwState) -> Self {
        Self {
            hw,
            processor: None,
            stashed_processor: None,
            init_dec_frames_epoch: 0,
            init_pl_output_pool_epoch: 0,
            filter_failed: false,
            enc: VideoEncoderState::new(),
            dst_bit_depth: 8,
            hdr_mdcv: None,
            hdr_clli: None,
            initialized: false,
        }
    }

    pub(super) fn track_config(&self, vcodec: &str) -> Result<TrackConfig, JobResult> {
        let ep = self
            .enc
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
                    primaries: if pri == ffi::AVCOL_PRI_UNSPECIFIED {
                        2
                    } else {
                        pri as u16
                    },
                    transfer: if trc == ffi::AVCOL_TRC_UNSPECIFIED {
                        2
                    } else {
                        trc as u16
                    },
                    matrix: if spc == ffi::AVCOL_SPC_UNSPECIFIED {
                        2
                    } else {
                        spc as u16
                    },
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
        _in_vstream: *mut ffi::AVStream,
        cached_proc: CachedVideoProcessor,
        mut enc_ctx: AvCodecCtx,
        dec_frames_epoch: u64,
        pl_output_pool_epoch: u64,
        venc_last_internal_pts: i64,
        venc_name: &'static str,
        venc_use_hw: bool,
    ) -> Result<(), String> {
        let (proc_to_attach, hdr_mdcv, hdr_clli, flush_placebo) = match cached_proc {
            CachedVideoProcessor::Placebo(placebo) => {
                verify_cached_session_backend(&job.encode_backend, &placebo.output_key, venc_use_hw)?;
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
                let mdcv = placebo.hdr_mdcv;
                let clli = placebo.hdr_clli;
                (
                    FrameProcessor::Placebo(PlaceboProcessor::from_cached(placebo)),
                    mdcv,
                    clli,
                    true,
                )
            }
            CachedVideoProcessor::Cpu(cpu) => {
                unsafe {
                    verify_cpu_codec_ctx_agreement(
                        &cpu,
                        &job.encode_backend,
                        venc_use_hw,
                        venc_name,
                        enc_ctx.as_ptr(),
                    )?;
                }
                let mdcv = cpu.hdr_mdcv;
                let clli = cpu.hdr_clli;
                (
                    FrameProcessor::Cpu(CpuVideoPipeline::from_cached(cpu)),
                    mdcv,
                    clli,
                    false,
                )
            }
        };

        let nopts = av_nopts();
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
        self.enc.grid_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        self.enc.chunk_ms = resolve_chunk_duration_ms(self.enc.grid_ms, job.chunk_duration_ms);
        self.enc.first_chunk_ms = resolve_first_chunk_duration_ms(self.enc.chunk_ms);
        self.enc.first_chunk_flushed = false;
        self.init_dec_frames_epoch = dec_frames_epoch;
        self.init_pl_output_pool_epoch = pl_output_pool_epoch;
        self.filter_failed = false;
        self.hdr_mdcv = hdr_mdcv;
        self.hdr_clli = hdr_clli;
        self.processor = Some(proc_to_attach);
        self.enc.enc_ctx = Some(enc_ctx);
        self.enc.enc_name = venc_name;
        self.enc.enc_use_hw = venc_use_hw;
        let step_ticks = self.enc.framerate_step_ticks().max(1);
        let min_jump = step_ticks.saturating_mul(2).max(1);
        self.enc.enc_epoch_base = venc_last_internal_pts
            .saturating_add(min_jump)
            .max(min_jump);
        self.enc.enc_out_origin = 0;
        self.enc.enc_origin_set = false;
        self.enc.enc_last_internal_pts = self.enc.enc_epoch_base;
        self.enc.enc_drained = false;
        self.dst_bit_depth = if job.target_bit_depth == 10 || should_preserve_hdr(job) {
            10
        } else {
            8
        };
        self.initialized = true;
        self.enc.next_kf_rel_us = 0;
        self.enc.force_next_idr = true;
        self.enc.last_enc_pts = nopts;
        self.enc.encoded_frames = 0;
        self.enc.next_chunk_flush_us = nopts;
        self.enc.has_unflushed_video = false;
        if flush_placebo {
            self.hw.flush_placebo_cache();
        }
        Ok(())
    }

    pub(super) fn stash_warm_processor(&mut self, proc: CachedVideoProcessor) {
        self.stashed_processor = Some(proc);
    }

    #[allow(clippy::type_complexity)]
    pub(super) fn take_for_session(
        &mut self,
    ) -> Option<(
        CachedVideoProcessor,
        Option<AvCodecCtx>,
        u64,
        u64,
        i64,
        &'static str,
        bool,
    )> {
        if !self.initialized
            || self.filter_failed
            || self.hw.dec_frames_epoch() != self.init_dec_frames_epoch
        {
            return None;
        }
        let cached_proc = match self.processor.take() {
            Some(FrameProcessor::Placebo(p)) => {
                if self.hw.pl_output_pool_epoch() != self.init_pl_output_pool_epoch {
                    self.processor = Some(FrameProcessor::Placebo(p));
                    return None;
                }
                CachedVideoProcessor::Placebo(p.into_cached(self.hdr_mdcv, self.hdr_clli))
            }
            Some(FrameProcessor::Cpu(c)) => {
                CachedVideoProcessor::Cpu(c.into_cached(self.hdr_mdcv, self.hdr_clli))
            }
            None => return None,
        };
        // If the encoder had to be drained (e.g. non-flushable libx264/VA-API/NVENC
        // at normal window EOF), drop only the drained `enc_ctx` while keeping the
        // warm demuxer, decoder, and `libplacebo`/CPU processor state alive.
        let enc_ctx = if self.enc.enc_drained {
            let _ = self.enc.enc_ctx.take();
            None
        } else {
            self.enc.enc_ctx.take()
        };
        self.initialized = false;
        Some((
            cached_proc,
            enc_ctx,
            self.init_dec_frames_epoch,
            self.init_pl_output_pool_epoch,
            self.enc.enc_last_internal_pts,
            self.enc.enc_name,
            self.enc.enc_use_hw,
        ))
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
        self.enc.grid_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        self.enc.chunk_ms = resolve_chunk_duration_ms(self.enc.grid_ms, job.chunk_duration_ms);
        self.enc.first_chunk_ms = resolve_first_chunk_duration_ms(self.enc.chunk_ms);
        self.enc.first_chunk_flushed = false;
        self.enc.next_kf_rel_us = 0;
        self.enc.next_chunk_flush_us = nopts;
        self.enc.has_unflushed_video = false;
        self.enc.last_enc_pts = nopts;
        self.enc.encoded_frames = 0;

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
        let need_scale =
            target_w > 0 && target_h > 0 && (target_w != frame_w || target_h != frame_h);
        self.init_dec_frames_epoch = self.hw.dec_frames_epoch();

        let src_sar = unsafe { (*first_frame).sample_aspect_ratio };
        self.filter_failed = false;

        let direct_out_w = if target_w > 0 { target_w } else { frame_w };
        let direct_out_h = if target_h > 0 { target_h } else { frame_h };
        let direct_sw_fmt = resolve_sw_output_pixel_format(use_hw_encode, dst_depth);
        let direct_sar = if need_scale {
            rational(1, 1)
        } else if src_sar.num > 0 && src_sar.den > 0 {
            src_sar
        } else {
            rational(1, 1)
        };

        let mut placebo_hw_frames: Option<AvBufferRef> = None;
        let mut placebo_proc: Option<PlaceboProcessor> = None;
        if let Some(output_key) = resolve_placebo_init_key(
            job,
            self.hw,
            direct_out_w,
            direct_out_h,
            direct_sw_fmt,
            frame_fmt,
            decoded_hw,
            use_hw_encode,
        ) {
            match self.hw.ensure_placebo_output_pool(output_key, 16) {
                Ok(frames_ref) => {
                    let reused_warm = match self.stashed_processor.take() {
                        Some(CachedVideoProcessor::Placebo(p))
                            if p.output_key == output_key
                                && p.req.preserve_hdr == preserve_hdr
                                && p.req.deinterlace == job.source_interlaced =>
                        {
                            Some(p)
                        }
                        other => {
                            self.stashed_processor = other;
                            None
                        }
                    };
                    if let Some(warm) = reused_warm {
                        placebo_hw_frames = frames_ref;
                        placebo_proc = Some(PlaceboProcessor::from_cached(warm));
                    } else {
                        let ass_res = if !job.burn_subtitle_path.is_empty() {
                            AssOverlayRenderer::from_path(
                                &job.burn_subtitle_path,
                                &job.burn_subtitle_fonts_dir,
                                direct_out_w,
                                direct_out_h,
                            )
                            .map(Some)
                        } else {
                            Ok(None)
                        };
                        match ass_res {
                            Ok(ass) => {
                                placebo_hw_frames = frames_ref;
                                placebo_proc = Some(PlaceboProcessor::new(
                                    RenderRequest {
                                        preset: PlaceboPreset::from_env(),
                                        preserve_hdr,
                                        deinterlace: job.source_interlaced,
                                    },
                                    output_key,
                                    direct_sar,
                                    ass,
                                ));
                            }
                            Err(err) => {
                                eprintln!(
                                    "goby-video-worker: libass subtitle init failed ({}); falling back to CPU pipeline",
                                    err
                                );
                            }
                        }
                    }
                }
                Err(err) => {
                    eprintln!(
                        "goby-video-worker: direct libplacebo {} output pool failed ({}); falling back to CPU pipeline",
                        output_key.kind.as_str(),
                        err
                    );
                }
            }
        }

        if let Some(p) = placebo_proc {
            self.stashed_processor = None;
            self.init_pl_output_pool_epoch = self.hw.pl_output_pool_epoch();
            self.processor = Some(FrameProcessor::Placebo(p));
            self.hw.flush_placebo_cache();
        } else {
            let cpu_pipe = match self.stashed_processor.take() {
                Some(CachedVideoProcessor::Cpu(warm))
                    if CpuVideoPipeline::matches_warm(
                        &warm,
                        job,
                        self.hw,
                        direct_out_w,
                        direct_out_h,
                        direct_sw_fmt,
                        direct_sar,
                        use_hw_encode,
                        preserve_hdr,
                    ) =>
                {
                    CpuVideoPipeline::from_cached(warm)
                }
                _ => CpuVideoPipeline::new(
                    job,
                    self.hw,
                    direct_out_w,
                    direct_out_h,
                    direct_sw_fmt,
                    direct_sar,
                    use_hw_encode,
                    preserve_hdr,
                )?,
            };
            self.processor = Some(FrameProcessor::Cpu(cpu_pipe));
        }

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

        let proc_ref = self.processor.as_ref().expect("processor initialized");
        let (enc_w, enc_h, enc_pix_fmt, enc_sar) = proc_ref.output_geometry();
        let direct_output_key = proc_ref.placebo_output_key();

        let alloc_and_configure_enc_ctx = || -> Result<AvCodecCtx, JobResult> {
            let mut ctx_guard = AvCodecCtx::alloc(venc).ok_or_else(|| {
                JobResult::error("oom", false, "failed to alloc video encoder context")
            })?;

            unsafe {
                let ctx = ctx_guard.as_mut_ptr();
                (*ctx).width = enc_w;
                (*ctx).height = enc_h;
                (*ctx).pix_fmt = enc_pix_fmt;
                (*ctx).sample_aspect_ratio = enc_sar;
                (*ctx).time_base = rational(1, 90000);

                let guessed_fr = ffi::av_guess_frame_rate(ifmt, in_vstream, ptr::null_mut());
                let avg_fr = (*in_vstream).avg_frame_rate;
                let fr = resolve_clamped_framerate(rational(0, 1), guessed_fr, avg_fr);
                (*ctx).framerate = fr;

                let gop = (ffi::av_rescale_q(self.enc.grid_ms, rational(1, 1000), av_inv_q(fr))
                    + 15)
                    .clamp(12, 600);
                (*ctx).gop_size = gop as c_int;
                if use_hw_encode || enc_name == "libsvtav1" {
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
                } else {
                    // Stamp standard SDR BT.709/MPEG tags so encoders write VUI
                    // and `track_config()` emits a compliant CMAF `colr` box.
                    (*ctx).color_primaries = ffi::AVCOL_PRI_BT709;
                    (*ctx).color_trc = ffi::AVCOL_TRC_BT709;
                    (*ctx).colorspace = ffi::AVCOL_SPC_BT709;
                    (*ctx).color_range = ffi::AVCOL_RANGE_MPEG;
                }

                match proc_ref {
                    FrameProcessor::Placebo(_) => {
                        if let Some(ref frames_ref) = placebo_hw_frames {
                            (*ctx).hw_frames_ctx = ffi::av_buffer_ref(frames_ref.as_ptr());
                        }
                    }
                    FrameProcessor::Cpu(cp) => {
                        if let Some(frames_ref) = cp.hw_frames_ctx() {
                            (*ctx).hw_frames_ctx = ffi::av_buffer_ref(frames_ref.as_ptr());
                        }
                    }
                }
                if use_hw_encode {
                    let dev_ctx = direct_output_key
                        .and_then(|k| self.hw.output_pool_device_ref(k.kind))
                        .or_else(|| self.hw.encode_device_ref_for_backend(&job.encode_backend));
                    if let Some(dev_ctx) = dev_ctx {
                        (*ctx).hw_device_ctx = ffi::av_buffer_ref(dev_ctx.as_ptr());
                    }
                }
            }

            if let Some(output_key) = direct_output_key {
                if let Err(err) = unsafe {
                    verify_placebo_codec_ctx_agreement(
                        &output_key,
                        self.hw,
                        enc_name,
                        ctx_guard.as_ptr(),
                    )
                } {
                    return Err(JobResult::error("video_enc_init_failed", true, err));
                }
            }
            Ok(ctx_guard)
        };

        let mut enc_ctx = alloc_and_configure_enc_ctx()?;

        let is_vulkan_hw_encode =
            use_hw_encode && job.encode_backend.eq_ignore_ascii_case("vulkan");
        let mut vopts = if is_vulkan_hw_encode {
            build_vulkan_encoder_opts(&job.video_codec, dst_depth, false)
        } else if !use_hw_encode {
            build_sw_encoder_opts(enc_name, dst_depth)
        } else {
            let mut opts = AvDict::new();
            if job.encode_backend.eq_ignore_ascii_case("vaapi") {
                opts.set("idr_interval", "0");
                if job.video_codec.eq_ignore_ascii_case("h264")
                    || job.video_codec.eq_ignore_ascii_case("avc")
                {
                    opts.set("profile", "high");
                } else if job.video_codec.eq_ignore_ascii_case("hevc")
                    || job.video_codec.eq_ignore_ascii_case("h265")
                {
                    opts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
                }
            } else if job.encode_backend.eq_ignore_ascii_case("nvenc")
                || job.encode_backend.eq_ignore_ascii_case("cuda")
            {
                opts.set("preset", "p4");
                opts.set("forced-idr", "1");
                opts.set("no-scenecut", "1");
            } else if job.encode_backend.eq_ignore_ascii_case("qsv") {
                opts.set("idr_interval", "0");
                opts.set("forced_idr", "1");
                if self.hw.qsv_low_power {
                    opts.set("low_power", "1");
                }
            } else if job.encode_backend.eq_ignore_ascii_case("videotoolbox") {
                opts.set("realtime", "1");
                if job.video_codec.eq_ignore_ascii_case("h264")
                    || job.video_codec.eq_ignore_ascii_case("avc")
                {
                    opts.set("profile", "high");
                } else if job.video_codec.eq_ignore_ascii_case("hevc")
                    || job.video_codec.eq_ignore_ascii_case("h265")
                {
                    opts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
                }
            }
            opts
        };

        let mut open_err =
            unsafe { ffi::avcodec_open2(enc_ctx.as_mut_ptr(), venc, vopts.as_mut_ptr_ptr()) };
        drop(vopts);
        if open_err < 0 && is_vulkan_hw_encode {
            // Some Vulkan Video drivers reject tune=ll / usage=stream / rc_mode=vbr.
            // Allocate a fresh AVCodecContext (never re-open a failed context) and
            // retry with conservative Vulkan Video options.
            eprintln!(
                "goby-video-worker: open '{}' with primary Vulkan opts failed ({}); retrying conservative opts",
                enc_name,
                av_err_string(open_err)
            );
            drop(enc_ctx);
            enc_ctx = alloc_and_configure_enc_ctx()?;
            let mut fallback_opts = build_vulkan_encoder_opts(&job.video_codec, dst_depth, true);
            open_err = unsafe {
                ffi::avcodec_open2(enc_ctx.as_mut_ptr(), venc, fallback_opts.as_mut_ptr_ptr())
            };
            drop(fallback_opts);
        }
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

        self.enc.enc_ctx = Some(enc_ctx);
        self.enc.open_count = self.enc.open_count.saturating_add(1);
        self.enc.enc_name = enc_name;
        self.enc.enc_use_hw = use_hw_encode;
        self.enc.enc_epoch_base = 0;
        self.enc.enc_out_origin = 0;
        self.enc.enc_origin_set = false;
        self.enc.enc_last_internal_pts = 0;
        self.enc.enc_drained = false;
        self.enc.force_next_idr = true;
        self.dst_bit_depth = dst_depth as u8;
        self.hdr_mdcv = hdr_mdcv;
        self.hdr_clli = hdr_clli;
        self.initialized = true;
        Ok(())
    }
}

impl Drop for VideoEncPipe<'_> {
    fn drop(&mut self) {
        self.processor = None;
        self.enc.enc_ctx = None;
        self.initialized = false;
    }
}

/// Builds low-latency software video encoder options (`libx264`, `libx265`,
/// `libsvtav1`, `libaom-av1`) with zero B-frames and zero lookahead so
/// continuous seeks never stall behind buffered lookahead frames.
pub(crate) fn build_sw_encoder_opts(enc_name: &str, dst_depth: i32) -> AvDict {
    let mut opts = AvDict::new();
    match enc_name {
        "libx264" => {
            opts.set("preset", "veryfast");
            opts.set("crf", "21");
            opts.set("forced-idr", "1");
            opts.set("sc_threshold", "0");
            opts.set("rc-lookahead", "0");
            opts.set("sync-lookahead", "0");
            opts.set("bf", "0");
            if dst_depth == 8 {
                opts.set("profile", "high");
            }
        }
        "libx265" => {
            opts.set("preset", "veryfast");
            opts.set("crf", "21");
            opts.set("forced-idr", "1");
            opts.set(
                "x265-params",
                "open-gop=0:scenecut=0:repeat-headers=1:rc-lookahead=0:bframes=0",
            );
            opts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
        }
        "libsvtav1" => {
            opts.set("preset", "10");
            opts.set("crf", "30");
            opts.set(
                "svtav1-params",
                "tune=0:enable-overlays=0:pred-struct=1:lookahead=0",
            );
        }
        "libaom-av1" => {
            opts.set("usage", "realtime");
            opts.set("cpu-used", "8");
            opts.set("row-mt", "1");
            opts.set("lag-in-frames", "0");
        }
        _ => {}
    }
    opts
}

/// Builds FFmpeg `h264_vulkan` / `hevc_vulkan` / `av1_vulkan` encoder options.
/// Primary (`conservative=false`) requests low-latency VBR streaming;
/// conservative fallback (`conservative=true`) drops `tune`/`usage`/`vbr` for
/// Vulkan Video drivers that only accept `rc_mode=auto`.
pub(crate) fn build_vulkan_encoder_opts(
    video_codec: &str,
    dst_depth: i32,
    conservative: bool,
) -> AvDict {
    let mut vopts = AvDict::new();
    vopts.set("idr_interval", "0");
    vopts.set("async_depth", "2");
    if conservative {
        vopts.set("rc_mode", "auto");
    } else {
        vopts.set("rc_mode", "vbr");
        vopts.set("tune", "ll");
        vopts.set("usage", "stream");
    }
    if video_codec.eq_ignore_ascii_case("h264") || video_codec.eq_ignore_ascii_case("avc") {
        vopts.set("profile", "high");
    } else if video_codec.eq_ignore_ascii_case("hevc") || video_codec.eq_ignore_ascii_case("h265") {
        vopts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
    }
    vopts
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::session::CachedPlaceboVideoState;
    use goby_placebo::{GpuBitmapOverlayCache, GpuMonoOverlayCache};
    use std::ffi::CStr;

    fn dict_get(dict: &mut AvDict, key: &str) -> Option<String> {
        let ckey = to_cstring(key)?;
        unsafe {
            let entry = ffi::av_dict_get(*dict.as_mut_ptr_ptr(), ckey.as_ptr(), ptr::null(), 0);
            if entry.is_null() || (*entry).value.is_null() {
                None
            } else {
                Some(CStr::from_ptr((*entry).value).to_string_lossy().into_owned())
            }
        }
    }

    #[test]
    fn build_vulkan_encoder_opts_primary_and_conservative_fallback() {
        let mut h264_primary = build_vulkan_encoder_opts("h264", 8, false);
        assert_eq!(dict_get(&mut h264_primary, "idr_interval").as_deref(), Some("0"));
        assert_eq!(dict_get(&mut h264_primary, "async_depth").as_deref(), Some("2"));
        assert_eq!(dict_get(&mut h264_primary, "rc_mode").as_deref(), Some("vbr"));
        assert_eq!(dict_get(&mut h264_primary, "tune").as_deref(), Some("ll"));
        assert_eq!(dict_get(&mut h264_primary, "usage").as_deref(), Some("stream"));
        assert_eq!(dict_get(&mut h264_primary, "profile").as_deref(), Some("high"));

        let mut hevc10_conservative = build_vulkan_encoder_opts("hevc", 10, true);
        assert_eq!(
            dict_get(&mut hevc10_conservative, "idr_interval").as_deref(),
            Some("0")
        );
        assert_eq!(
            dict_get(&mut hevc10_conservative, "async_depth").as_deref(),
            Some("2")
        );
        assert_eq!(
            dict_get(&mut hevc10_conservative, "rc_mode").as_deref(),
            Some("auto")
        );
        assert_eq!(dict_get(&mut hevc10_conservative, "tune"), None);
        assert_eq!(dict_get(&mut hevc10_conservative, "usage"), None);
        assert_eq!(
            dict_get(&mut hevc10_conservative, "profile").as_deref(),
            Some("main10")
        );

        let mut hevc8_primary = build_vulkan_encoder_opts("h265", 8, false);
        assert_eq!(
            dict_get(&mut hevc8_primary, "profile").as_deref(),
            Some("main")
        );

        let mut av1_primary = build_vulkan_encoder_opts("av1", 10, false);
        assert_eq!(dict_get(&mut av1_primary, "profile"), None);
        assert_eq!(dict_get(&mut av1_primary, "idr_interval").as_deref(), Some("0"));
    }

    #[test]
    fn resolve_clamped_framerate_handles_cfr_and_mkv_1000fps_vfr() {
        let fr = resolve_clamped_framerate(
            rational(24000, 1001),
            rational(24000, 1001),
            rational(24000, 1001),
        );
        assert_eq!((fr.num, fr.den), (24000, 1001));

        let vfr = resolve_clamped_framerate(
            rational(1000, 1),
            rational(1000, 1),
            rational(24000, 1001),
        );
        assert_eq!((vfr.num, vfr.den), (24000, 1001));

        let clamped_hi = resolve_clamped_framerate(rational(1000, 1), rational(0, 1), rational(0, 1));
        assert_eq!((clamped_hi.num, clamped_hi.den), (120, 1));

        let clamped_lo = resolve_clamped_framerate(rational(0, 1), rational(0, 1), rational(1, 10));
        assert_eq!((clamped_lo.num, clamped_lo.den), (1, 1));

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

        let good_ctx = make_enc_ctx(ffi::AV_PIX_FMT_YUV420P, 64, 64);
        assert!(unsafe {
            verify_placebo_codec_ctx_agreement(&sw_key, &hw, enc_name, good_ctx.as_ptr())
        }
        .is_ok());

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

        let bad_dim_ctx = make_enc_ctx(ffi::AV_PIX_FMT_YUV420P, 128, 64);
        assert!(unsafe {
            verify_placebo_codec_ctx_agreement(&sw_key, &hw, enc_name, bad_dim_ctx.as_ptr())
        }
        .is_err());

        let sw_job = JobStartPayload {
            encode_backend: "software".to_string(),
            grid_duration_ms: 4000,
            ..Default::default()
        };
        let mut dummy_stream: ffi::AVStream = unsafe { std::mem::zeroed() };
        dummy_stream.time_base = rational(1, 90_000);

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
                CachedVideoProcessor::Placebo(CachedPlaceboVideoState {
                    req: RenderRequest::default(),
                    output_key: sw_key,
                    dst_sar: rational(1, 1),
                    ass: None,
                    bmp_cache: GpuBitmapOverlayCache::new(),
                    mono_cache: GpuMonoOverlayCache::new(),
                    hdr_mdcv: None,
                    hdr_clli: None,
                }),
                make_enc_ctx(ffi::AV_PIX_FMT_YUV420P, 64, 64),
                0,
                pool_epoch,
                0,
                enc_name,
                false,
            )
            .is_err());
        assert!(!vp.initialized);

        assert!(vp
            .attach_cached_session(
                &sw_job,
                &mut dummy_stream,
                CachedVideoProcessor::Placebo(CachedPlaceboVideoState {
                    req: RenderRequest::default(),
                    output_key: sw_key,
                    dst_sar: rational(1, 1),
                    ass: None,
                    bmp_cache: GpuBitmapOverlayCache::new(),
                    mono_cache: GpuMonoOverlayCache::new(),
                    hdr_mdcv: None,
                    hdr_clli: None,
                }),
                make_enc_ctx(ffi::AV_PIX_FMT_VAAPI, 64, 64),
                0,
                pool_epoch,
                0,
                enc_name,
                false,
            )
            .is_err());
        assert!(!vp.initialized);

        assert!(vp
            .attach_cached_session(
                &sw_job,
                &mut dummy_stream,
                CachedVideoProcessor::Placebo(CachedPlaceboVideoState {
                    req: RenderRequest::default(),
                    output_key: sw_key,
                    dst_sar: rational(1, 1),
                    ass: None,
                    bmp_cache: GpuBitmapOverlayCache::new(),
                    mono_cache: GpuMonoOverlayCache::new(),
                    hdr_mdcv: None,
                    hdr_clli: None,
                }),
                make_enc_ctx(ffi::AV_PIX_FMT_YUV420P, 64, 64),
                0,
                pool_epoch.wrapping_add(1),
                0,
                enc_name,
                false,
            )
            .is_err());
        assert!(!vp.initialized);

        let mut open_good_ctx = good_ctx;
        let open_rc =
            unsafe { ffi::avcodec_open2(open_good_ctx.as_mut_ptr(), enc, ptr::null_mut()) };
        assert!(open_rc >= 0, "open test video encoder failed: {}", open_rc);
        assert!(vp
            .attach_cached_session(
                &sw_job,
                &mut dummy_stream,
                CachedVideoProcessor::Placebo(CachedPlaceboVideoState {
                    req: RenderRequest::default(),
                    output_key: sw_key,
                    dst_sar: rational(1, 1),
                    ass: None,
                    bmp_cache: GpuBitmapOverlayCache::new(),
                    mono_cache: GpuMonoOverlayCache::new(),
                    hdr_mdcv: None,
                    hdr_clli: None,
                }),
                open_good_ctx,
                0,
                pool_epoch,
                0,
                enc_name,
                false,
            )
            .is_ok());
        assert!(vp.initialized);

        hw.ensure_placebo_output_pool(
            OutputPoolKey::software(ffi::AV_PIX_FMT_YUV420P, 128, 64),
            4,
        )
        .expect("replace software pool");
        assert!(vp.take_for_session().is_none());
    }

    #[test]
    fn drained_encoder_preserves_warm_placebo_state_with_none_venc_ctx() {
        let hw = PersistentHwState::software_only();
        let sw_key = OutputPoolKey::software(ffi::AV_PIX_FMT_YUV420P, 64, 64);
        hw.ensure_placebo_output_pool(sw_key, 4)
            .expect("create software pool");
        let pool_epoch = hw.pl_output_pool_epoch();

        let Some((enc_name, enc)) = ["mpeg4", "libx264"].iter().find_map(|name| {
            let c = to_cstring(name)?;
            let p = unsafe { ffi::avcodec_find_encoder_by_name(c.as_ptr()) };
            if p.is_null() { None } else { Some((*name, p)) }
        }) else {
            return;
        };
        let mut enc_ctx = AvCodecCtx::alloc(enc).expect("alloc enc ctx");
        let rc = unsafe {
            let ep = enc_ctx.as_mut_ptr();
            (*ep).width = 64;
            (*ep).height = 64;
            (*ep).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
            (*ep).time_base = rational(1, 25);
            (*ep).framerate = rational(25, 1);
            ffi::avcodec_open2(ep, enc, ptr::null_mut())
        };
        assert!(rc >= 0, "open test encoder failed: {}", rc);

        let mut dummy_stream: ffi::AVStream = unsafe { std::mem::zeroed() };
        dummy_stream.time_base = rational(1, 90_000);
        let sw_job = JobStartPayload {
            encode_backend: "software".to_string(),
            grid_duration_ms: 4000,
            ..Default::default()
        };

        let mut vp = VideoEncPipe::new(&hw);
        vp.attach_cached_session(
            &sw_job,
            &mut dummy_stream,
            CachedVideoProcessor::Placebo(CachedPlaceboVideoState {
                req: RenderRequest::default(),
                output_key: sw_key,
                dst_sar: rational(1, 1),
                ass: None,
                bmp_cache: GpuBitmapOverlayCache::new(),
                mono_cache: GpuMonoOverlayCache::new(),
                hdr_mdcv: Some([7u8; 24]),
                hdr_clli: Some([3u8; 4]),
            }),
            enc_ctx,
            0,
            pool_epoch,
            0,
            enc_name,
            false,
        )
        .expect("attach session");

        // Mark encoder drained (simulating non-flushable libx264/VA-API window EOF).
        vp.enc.enc_drained = true;
        let taken = vp
            .take_for_session()
            .expect("drained encoder must still preserve warm placebo state");
        match taken.0 {
            CachedVideoProcessor::Placebo(p) => {
                assert_eq!(p.output_key, sw_key);
                assert_eq!(p.hdr_mdcv, Some([7u8; 24]));
                assert_eq!(p.hdr_clli, Some([3u8; 4]));
            }
            CachedVideoProcessor::Cpu(_) => panic!("expected Placebo cached processor"),
        }
        assert!(
            taken.1.is_none(),
            "drained encoder must be dropped (venc_ctx=None) while keeping session alive"
        );
    }

    #[test]
    fn cpu_processor_session_reuse_preserves_warm_state_across_drained_and_undrained_windows() {
        let hw = PersistentHwState::software_only();
        let Some((enc_name, enc)) = ["mpeg4", "libx264"].iter().find_map(|name| {
            let c = to_cstring(name)?;
            let p = unsafe { ffi::avcodec_find_encoder_by_name(c.as_ptr()) };
            if p.is_null() { None } else { Some((*name, p)) }
        }) else {
            return;
        };
        let mut enc_ctx = AvCodecCtx::alloc(enc).expect("alloc enc ctx");
        let rc = unsafe {
            let ep = enc_ctx.as_mut_ptr();
            (*ep).width = 64;
            (*ep).height = 64;
            (*ep).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
            (*ep).time_base = rational(1, 25);
            (*ep).framerate = rational(25, 1);
            ffi::avcodec_open2(ep, enc, ptr::null_mut())
        };
        assert!(rc >= 0, "open test encoder failed: {}", rc);

        let sw_job = JobStartPayload {
            encode_backend: "software".to_string(),
            source_hdr: "hdr10".to_string(),
            grid_duration_ms: 4000,
            ..Default::default()
        };
        let cpu_pipe = CpuVideoPipeline::new(
            &sw_job,
            &hw,
            64,
            64,
            ffi::AV_PIX_FMT_YUV420P,
            rational(1, 1),
            false,
            false,
        )
        .expect("init cpu pipe");
        let cached_cpu = cpu_pipe.into_cached(Some([9u8; 24]), Some([4u8; 4]));

        let mut dummy_stream: ffi::AVStream = unsafe { std::mem::zeroed() };
        dummy_stream.time_base = rational(1, 90_000);

        let mut vp = VideoEncPipe::new(&hw);
        vp.attach_cached_session(
            &sw_job,
            &mut dummy_stream,
            CachedVideoProcessor::Cpu(cached_cpu),
            enc_ctx,
            0,
            0,
            0,
            enc_name,
            false,
        )
        .expect("attach cached CPU session");
        assert!(vp.initialized);

        // Undrained (mid-stream cancel): keeps both warm CpuVideoPipeline and open venc_ctx.
        let taken_warm = vp
            .take_for_session()
            .expect("undrained CPU session must be cacheable");
        assert!(taken_warm.1.is_some());
        let (proc_warm, enc_warm) = (taken_warm.0, taken_warm.1.unwrap());

        // Re-attach, then mark drained (normal window EOF): drops venc_ctx, preserves warm CPU state.
        vp.attach_cached_session(
            &sw_job,
            &mut dummy_stream,
            proc_warm,
            enc_warm,
            0,
            0,
            90_000,
            enc_name,
            false,
        )
        .expect("re-attach cached CPU session");
        vp.enc.enc_drained = true;
        let taken_split = vp
            .take_for_session()
            .expect("drained CPU session must preserve warm CpuVideoPipeline");
        assert!(taken_split.1.is_none());
        match taken_split.0 {
            CachedVideoProcessor::Cpu(c) => {
                assert_eq!(c.out_w, 64);
                assert_eq!(c.out_h, 64);
                assert!(c.tonemap_luts.is_some());
                assert_eq!(c.hdr_mdcv, Some([9u8; 24]));
                assert_eq!(c.hdr_clli, Some([4u8; 4]));
            }
            CachedVideoProcessor::Placebo(_) => panic!("expected Cpu cached processor"),
        }
    }

    #[test]
    fn sw_encoder_opts_configure_libsvtav1_low_delay_zero_lookahead() {
        let mut svt = build_sw_encoder_opts("libsvtav1", 10);
        assert_eq!(dict_get(&mut svt, "preset").as_deref(), Some("10"));
        assert_eq!(dict_get(&mut svt, "crf").as_deref(), Some("30"));
        assert_eq!(
            dict_get(&mut svt, "svtav1-params").as_deref(),
            Some("tune=0:enable-overlays=0:pred-struct=1:lookahead=0")
        );
    }

    #[test]
    fn seek_and_cached_session_epoch_jump_uses_two_frame_steps_not_one_second() {
        let Some((enc_name, enc)) = ["mpeg4", "libx264"].iter().find_map(|name| {
            let c = to_cstring(name)?;
            let p = unsafe { ffi::avcodec_find_encoder_by_name(c.as_ptr()) };
            if p.is_null() { None } else { Some((*name, p)) }
        }) else {
            return;
        };

        let make_open_ctx = || {
            let mut ctx = AvCodecCtx::alloc(enc).expect("alloc enc ctx");
            let rc = unsafe {
                let ep = ctx.as_mut_ptr();
                (*ep).width = 64;
                (*ep).height = 64;
                (*ep).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
                // Keep time_base denominator <= 65535 so `mpeg4` accepts it cleanly.
                (*ep).time_base = rational(1, 30_000);
                (*ep).framerate = rational(30, 1);
                ffi::avcodec_open2(ep, enc, ptr::null_mut())
            };
            assert!(rc >= 0, "open test encoder failed: {}", rc);
            ctx
        };

        // 1. reset_for_in_place_seek: 30fps on 30kHz -> step_ticks=1000 -> min_jump=2000 (not 90_000).
        let mut st = VideoEncoderState::new();
        st.enc_ctx = Some(make_open_ctx());
        st.enc_last_internal_pts = 12_000;
        st.reset_for_in_place_seek(4000, 500);
        assert_eq!(st.enc_epoch_base, 14_000);
        assert_eq!(st.enc_last_internal_pts, 14_000);
        assert!(st.force_next_idr);

        // Starting from 0 still yields strictly positive enc_epoch_base (2000 > 0).
        st.enc_last_internal_pts = 0;
        st.reset_for_in_place_seek(4000, 500);
        assert_eq!(st.enc_epoch_base, 2_000);

        // 2. attach_cached_session uses the same 2-frame jump.
        let hw = PersistentHwState::software_only();
        let sw_job = JobStartPayload {
            encode_backend: "software".to_string(),
            grid_duration_ms: 4000,
            ..Default::default()
        };
        let cpu_pipe = CpuVideoPipeline::new(
            &sw_job,
            &hw,
            64,
            64,
            ffi::AV_PIX_FMT_YUV420P,
            rational(1, 1),
            false,
            false,
        )
        .expect("init cpu pipe");
        let mut dummy_stream: ffi::AVStream = unsafe { std::mem::zeroed() };
        dummy_stream.time_base = rational(1, 30_000);
        let mut vp = VideoEncPipe::new(&hw);
        vp.attach_cached_session(
            &sw_job,
            &mut dummy_stream,
            CachedVideoProcessor::Cpu(cpu_pipe.into_cached(None, None)),
            make_open_ctx(),
            0,
            0,
            24_000,
            enc_name,
            false,
        )
        .expect("attach cached session");
        assert_eq!(vp.enc.enc_epoch_base, 26_000);
    }
}
