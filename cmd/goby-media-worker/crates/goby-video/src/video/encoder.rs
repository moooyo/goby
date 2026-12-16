use std::ffi::c_int;
use std::ptr;

use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_exit, av_err_string, av_err_unknown, av_inv_q, av_nopts, ffi,
    rational, to_cstring, AvBufferRef, AvCodecCtx, AvDict, AvPacket,
};
use goby_mediaframe::{CmafFileOutput, Codec, SampleInput, TrackConfig, VideoColorInfo, NOPTS};
use goby_placebo::{OutputPoolKey, OutputPoolKind, PlaceboPreset, RenderRequest};
use goby_sub_render::AssOverlayRenderer;

use crate::hw_device::PersistentHwState;
use crate::session::CachedPlaceboVideoState;

use super::bitmap_sub::BitmapSubtitleBurner;
use super::color::{is_hdr_source, is_hlg_source, should_preserve_hdr};
use super::cpu_pipe::CpuVideoPipeline;
use super::pipeline::{resolve_chunk_duration_ms, resolve_first_chunk_duration_ms};
use super::placebo_route::{
    can_use_direct_placebo_pipeline, resolve_placebo_output_key, verify_placebo_codec_ctx_agreement,
    PlaceboProcessor,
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
        if m.has_primaries == 0 || m.has_luminance == 0 {
            return None;
        }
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
        job: &JobStartPayload,
        cmaf: &mut CmafFileOutput,
        frame: *mut ffi::AVFrame,
        rel_us: i64,
        enc_pkt: *mut ffi::AVPacket,
        cancel: &CancelState,
    ) -> c_int {
        let nopts = av_nopts();
        let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();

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
        let frame_us = unsafe {
            if (*frame).pts != nopts {
                ffi::av_rescale_q((*frame).pts, frame_tb, rational(1, 1_000_000))
            } else {
                let step_us = self.framerate_step_us();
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

        self.encode_and_mux_rendered_frame(job, cmaf, frame, rel_us, enc_pkt, cancel)
    }
}

pub(super) struct VideoEncPipe<'a> {
    hw: &'a PersistentHwState,
    pub(super) processor: Option<FrameProcessor>,
    /// Warm `libplacebo` + `libass` state carried over from a completed window
    /// whose non-flushable encoder had to be drained and reopened.
    stashed_placebo: Option<CachedPlaceboVideoState>,
    init_dec_frames_epoch: u64,
    init_pl_output_pool_epoch: u64,
    pub(super) filter_failed: bool,
    src_tb: ffi::AVRational,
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
            stashed_placebo: None,
            init_dec_frames_epoch: 0,
            init_pl_output_pool_epoch: 0,
            filter_failed: false,
            src_tb: rational(0, 1),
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
        self.hdr_mdcv = placebo.hdr_mdcv;
        self.hdr_clli = placebo.hdr_clli;
        self.processor = Some(FrameProcessor::Placebo(PlaceboProcessor::from_cached(placebo)));
        self.src_tb = unsafe { (*in_vstream).time_base };
        self.enc.enc_ctx = Some(enc_ctx);
        self.enc.enc_name = venc_name;
        self.enc.enc_use_hw = venc_use_hw;
        self.enc.enc_epoch_base = venc_last_internal_pts.saturating_add(90_000).max(90_000);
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
        self.enc.last_enc_pts = nopts;
        self.enc.encoded_frames = 0;
        self.enc.next_chunk_flush_us = nopts;
        self.enc.has_unflushed_video = false;
        self.hw.flush_placebo_cache();
        Ok(())
    }

    pub(super) fn stash_warm_placebo(&mut self, placebo: CachedPlaceboVideoState) {
        self.stashed_placebo = Some(placebo);
    }

    #[allow(clippy::type_complexity)]
    pub(super) fn take_for_session(
        &mut self,
    ) -> Option<(
        CachedPlaceboVideoState,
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
            || self.hw.pl_output_pool_epoch() != self.init_pl_output_pool_epoch
        {
            return None;
        }
        let placebo_proc = match self.processor.take() {
            Some(FrameProcessor::Placebo(p)) => p,
            other => {
                self.processor = other;
                return None;
            }
        };
        // If the encoder had to be drained (e.g. non-flushable libx264/VA-API/NVENC
        // at normal window EOF), drop only the drained `enc_ctx` while keeping the
        // warm demuxer, HW decoder, and `libplacebo`/`libass` state alive.
        let enc_ctx = if self.enc.enc_drained {
            let _ = self.enc.enc_ctx.take();
            None
        } else {
            self.enc.enc_ctx.take()
        };
        let placebo = placebo_proc.into_cached(self.hdr_mdcv, self.hdr_clli);
        self.initialized = false;
        Some((
            placebo,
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

        let mut placebo_hw_frames: Option<AvBufferRef> = None;
        let mut placebo_proc: Option<PlaceboProcessor> = None;
        if want_direct_placebo && direct_out_w > 0 && direct_out_h > 0 {
            if let Ok(output_key) = resolve_placebo_output_key(
                &job.encode_backend,
                direct_sw_fmt,
                direct_out_w,
                direct_out_h,
            ) {
                if output_key.kind.is_hardware() == use_hw_encode {
                    match self.hw.ensure_placebo_output_pool(output_key, 16) {
                        Ok(frames_ref) => {
                            let reused_warm = self
                                .stashed_placebo
                                .take()
                                .filter(|p| {
                                    p.output_key == output_key
                                        && p.req.preserve_hdr == preserve_hdr
                                        && p.req.deinterlace == job.source_interlaced
                                });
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
            }
        }

        if let Some(p) = placebo_proc {
            self.init_pl_output_pool_epoch = self.hw.pl_output_pool_epoch();
            self.processor = Some(FrameProcessor::Placebo(p));
            self.hw.flush_placebo_cache();
        } else {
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
                if use_hw_encode {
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
                        .or(self.hw.hw_device_ctx.as_ref());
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
        } else {
            let mut opts = AvDict::new();
            if !use_hw_encode {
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
                        opts.set("svtav1-params", "tune=0:enable-overlays=0");
                    }
                    "libaom-av1" => {
                        opts.set("usage", "realtime");
                        opts.set("cpu-used", "8");
                        opts.set("row-mt", "1");
                        opts.set("lag-in-frames", "0");
                    }
                    _ => {}
                }
            } else if job.encode_backend.eq_ignore_ascii_case("vaapi") {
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
        self.enc.enc_name = enc_name;
        self.enc.enc_use_hw = use_hw_encode;
        self.enc.enc_epoch_base = 0;
        self.enc.enc_out_origin = 0;
        self.enc.enc_origin_set = false;
        self.enc.enc_last_internal_pts = 0;
        self.enc.enc_drained = false;
        self.dst_bit_depth = dst_depth as u8;
        self.hdr_mdcv = hdr_mdcv;
        self.hdr_clli = hdr_clli;
        self.initialized = true;
        Ok(())
    }

    /// Processes a single decoded frame through `FrameProcessor::{Placebo, Cpu}`,
    /// then encodes and muxes the resulting output frame synchronously.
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
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(self.enc.encoded_frames));
        }

        let enc_ptr_ro = self
            .enc
            .enc_ctx
            .as_ref()
            .map(|c| c.as_ptr())
            .unwrap_or(ptr::null());

        let mut owned_placebo_frame = None;
        let encode_target = match self.processor.as_mut() {
            Some(FrameProcessor::Placebo(p)) => {
                match unsafe {
                    p.render_frame(self.hw, job, enc_ptr_ro, sub_burner, in_frame, frame_us)
                } {
                    Ok(mut dst_frame) => {
                        let ptr = dst_frame.as_mut_ptr();
                        owned_placebo_frame = Some(dst_frame);
                        ptr
                    }
                    Err(err) => {
                        self.filter_failed = true;
                        return Err(JobResult::error("filter_failed", true, err));
                    }
                }
            }
            Some(FrameProcessor::Cpu(cp)) => {
                if let Err(err) =
                    unsafe { cp.process_frame(job, in_frame, sub_burner, frame_us, filt_frame) }
                {
                    self.filter_failed = true;
                    return Err(JobResult::error("filter_failed", true, err));
                }
                filt_frame
            }
            None => {
                self.filter_failed = true;
                return Err(JobResult::error(
                    "filter_failed",
                    true,
                    "video frame processor not initialized",
                ));
            }
        };

        let eerr = self.enc.encode_and_mux_frame(
            job,
            cmaf,
            encode_target,
            self.src_tb,
            enc_pkt,
            target_start_us,
            rel_origin_set,
            rel_origin_us,
            reached_end,
            cancel,
        );
        drop(owned_placebo_frame);

        if eerr < 0 {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(self.enc.encoded_frames));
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
        self.processor = None;
        self.enc.enc_ctx = None;
        self.initialized = false;
    }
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

        let mut open_good_ctx = good_ctx;
        let open_rc =
            unsafe { ffi::avcodec_open2(open_good_ctx.as_mut_ptr(), enc, ptr::null_mut()) };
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
            CachedPlaceboVideoState {
                req: RenderRequest::default(),
                output_key: sw_key,
                dst_sar: rational(1, 1),
                ass: None,
                hdr_mdcv: Some([7u8; 24]),
                hdr_clli: Some([3u8; 4]),
            },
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
        assert_eq!(taken.0.output_key, sw_key);
        assert_eq!(taken.0.hdr_mdcv, Some([7u8; 24]));
        assert_eq!(taken.0.hdr_clli, Some([3u8; 4]));
        assert!(
            taken.1.is_none(),
            "drained encoder must be dropped (venc_ctx=None) while keeping session alive"
        );
    }
}
