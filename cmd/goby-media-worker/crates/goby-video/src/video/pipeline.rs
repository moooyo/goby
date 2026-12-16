use std::ffi::{c_int, c_void};
use std::fs::File;
use std::ptr;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{mpsc, Arc};

use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, rational, to_cstring, AvCodecCtx,
    AvFormatInput, AvFrame, AvPacket, OpenInput,
};
use goby_mediaframe::{CmafFileOutput, MediaFrameConfig};
use goby_placebo::OutputPoolKind;

use crate::hw_device::{
    hw_get_format, is_hw_backend_name, parse_hw_backend_type, HwDecodeOpaque, PersistentHwState,
};
use crate::session::{CachedStreamSession, StreamSessionKey};

use super::bitmap_sub::BitmapSubtitleBurner;
use super::color::{
    has_bitmap_subtitle_burn, is_dolby_vision_source, is_hdr10_compat_dolby_vision,
    should_preserve_hdr,
};
use super::encoder::{resolve_video_encoder_name, FrameProcessor, VideoEncPipe};
use super::placebo_route::can_use_direct_placebo_pipeline;

/// Bounded ring capacity between Stage 1 (Demux+Decode) and Stage 2 (Render).
/// Preserves generous headroom inside the 32-surface hardware decode pool.
const PIPELINE_Q1_CAPACITY: usize = 3;

/// Bounded ring capacity between Stage 2 (Render) and Stage 3 (Encode+CMAF).
/// Preserves generous headroom inside the 16-surface hardware encode pool.
const PIPELINE_Q2_CAPACITY: usize = 3;

/// Uniquely owned `AvFrame` transferred between pipeline stages.
///
/// SAFETY: `AVFrame` owns its struct allocation exclusively and uses thread-safe
/// atomic reference counting (`AVBufferRef` + mutex-protected `AVBufferPool`)
/// for underlying pixel/HW-surface buffers.
struct SendAvFrame(AvFrame);
unsafe impl Send for SendAvFrame {}

/// Uniquely owned `AvPacket` transferred from cold-init to Stage 1 on `EAGAIN`.
struct SendAvPacket(AvPacket);
unsafe impl Send for SendAvPacket {}

/// Exclusive borrows of demuxer and decoder contexts owned by Stage 1 inside
/// `std::thread::scope`.
struct SendStage1Ctx<'a> {
    ifmt: &'a mut AvFormatInput,
    vdec_ctx: &'a mut AvCodecCtx,
}
// SAFETY: Exclusive `&mut` borrows guarantee only Stage 1 accesses `ifmt` and
// `vdec_ctx` for the lifetime of the scoped thread.
unsafe impl Send for SendStage1Ctx<'_> {}

impl<'a> SendStage1Ctx<'a> {
    fn into_parts(self) -> (&'a mut AvFormatInput, &'a mut AvCodecCtx) {
        (self.ifmt, self.vdec_ctx)
    }
}

struct DecodedFrameMsg {
    frame: SendAvFrame,
    frame_us: i64,
    rel_us: i64,
}

struct RenderedFrameMsg {
    frame: SendAvFrame,
    rel_us: i64,
}

/// 1-frame VA-API GPU overlap slot held on Stage 2 so frame N+1 can be
/// submitted via `pl_gpu_flush` while the GPU finishes writing frame N.
/// Keeps `src` alive until `wait_vaapi_frame(dst)` completes so the decoder
/// cannot recycle `src`'s VA-API surface while Vulkan is still sampling it.
struct PendingVaapiFrame {
    _src: AvFrame,
    dst: AvFrame,
    rel_us: i64,
}

#[derive(Clone, Copy)]
struct DemuxTimingState {
    in_vstream_tb: ffi::AVRational,
    is_seekable: bool,
    trim_enabled: bool,
    first_ts_seen: bool,
    base_us: i64,
    target_start_us: i64,
    rel_origin_set: bool,
    rel_origin_us: i64,
}

impl DemuxTimingState {
    unsafe fn observe_packet_ts(&mut self, pkt: *const ffi::AVPacket, pre_roll_ms: i64, nopts: i64) {
        if self.first_ts_seen {
            return;
        }
        let pkt_ts = if (*pkt).pts != nopts {
            (*pkt).pts
        } else {
            (*pkt).dts
        };
        if pkt_ts != nopts {
            self.first_ts_seen = true;
            self.base_us = ffi::av_rescale_q(pkt_ts, self.in_vstream_tb, rational(1, 1_000_000));
            self.target_start_us = if !self.is_seekable && pre_roll_ms > 0 {
                self.base_us + pre_roll_ms * 1000
            } else {
                self.base_us
            };
            self.rel_origin_us = self.target_start_us;
        }
    }

    fn compute_rel_us(
        &mut self,
        frame_us: i64,
        emitted_frames: i64,
        step_us: i64,
        nopts: i64,
    ) -> i64 {
        let eff_frame_us = if frame_us != nopts {
            frame_us
        } else {
            (if self.rel_origin_set {
                self.rel_origin_us
            } else {
                self.target_start_us
            }) + emitted_frames * step_us
        };
        if !self.rel_origin_set {
            self.rel_origin_set = true;
            self.rel_origin_us = self.target_start_us.min(eff_frame_us);
        }
        (eff_frame_us - self.rel_origin_us).max(0)
    }
}

unsafe fn stamp_and_extract_frame_us(
    frame: *mut ffi::AVFrame,
    in_vstream_tb: ffi::AVRational,
    nopts: i64,
) -> i64 {
    let fts = if (*frame).best_effort_timestamp != nopts {
        (*frame).best_effort_timestamp
    } else {
        (*frame).pts
    };
    (*frame).pts = fts;
    if fts != nopts {
        ffi::av_rescale_q(fts, in_vstream_tb, rational(1, 1_000_000))
    } else {
        nopts
    }
}

pub fn resolve_chunk_duration_ms(grid_ms: i64, chunk_ms: i64) -> i64 {
    let grid = if grid_ms <= 0 { 4000 } else { grid_ms };
    if chunk_ms < 0 {
        return 0;
    }
    if chunk_ms == 0 {
        return if grid >= 2000 { 500 } else { 0 };
    }
    if chunk_ms < grid {
        chunk_ms
    } else {
        0
    }
}

pub fn resolve_first_chunk_duration_ms(chunk_ms: i64) -> i64 {
    if chunk_ms >= 400 {
        (chunk_ms / 2).clamp(200, 250)
    } else {
        chunk_ms
    }
}

fn attach_video_track_and_emit_init(
    cmaf: &mut CmafFileOutput,
    vp: &mut VideoEncPipe<'_>,
    vcodec: &str,
    cancel: &CancelState,
) -> Result<(), JobResult> {
    let vcfg = vp.track_config(vcodec)?;
    cmaf.set_track(vcfg)
        .map_err(|e| JobResult::error("mux_init_failed", true, e))?;
    if let Err(e) = cmaf.emit_init() {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(vp.enc.encoded_frames));
        }
        return Err(JobResult::error(
            "mux_header_failed",
            true,
            format!("emit CMAF video init failed: {}", e),
        ));
    }
    Ok(())
}

/// Tier 3: video-only `window_cmaf` execution (SW & zero-copy GPU VA-API /
/// NVENC / QSV / VideoToolbox / Vulkan + direct `libplacebo` HDR/subtitle GPU).
pub fn run_window_cmaf(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    in_file: Option<File>,
    out_file: File,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> JobResult {
    let burn_bitmap = has_bitmap_subtitle_burn(job);
    if !job.burn_subtitle_codec.trim().is_empty() && !burn_bitmap {
        return JobResult::error(
            "invalid_stream",
            true,
            "bitmap subtitle burn-in requires non-negative burn_subtitle_stream_index",
        );
    }
    let preserve_hdr = should_preserve_hdr(job);
    let direct_placebo_eligible = can_use_direct_placebo_pipeline(job, hw);
    let allow_vk_hdr = direct_placebo_eligible;
    if is_dolby_vision_source(&job.source_hdr)
        && !preserve_hdr
        && !allow_vk_hdr
        && !is_hdr10_compat_dolby_vision(job)
    {
        return JobResult::error(
            "unsupported",
            false,
            "dolby vision profile 5 tone-mapping requires vulkan libplacebo filter",
        );
    }
    if job.filter_backend.eq_ignore_ascii_case("vulkan") && !allow_vk_hdr {
        return JobResult::error(
            "unsupported",
            true,
            "vulkan libplacebo filter requested but unavailable on helper",
        );
    }

    let vcodec = if job.video_codec.is_empty() {
        "h264"
    } else {
        job.video_codec.as_str()
    };
    let use_hw_encode = is_hw_backend_name(&job.encode_backend);
    if use_hw_encode {
        let want = parse_hw_backend_type(&job.encode_backend);
        if hw.hw_device_ctx.is_none() || want != hw.hw_device_type {
            return JobResult::error(
                "unsupported",
                true,
                format!(
                    "requested encode_backend '{}' unavailable on warm helper (active '{}')",
                    job.encode_backend, hw.hw_backend
                ),
            );
        }
    }
    let want_hw_decode =
        (!burn_bitmap || direct_placebo_eligible) && is_hw_backend_name(&job.decode_backend);
    let dec_hw_type = parse_hw_backend_type(&job.decode_backend);
    if want_hw_decode && (hw.hw_device_ctx.is_none() || dec_hw_type != hw.hw_device_type) {
        return JobResult::error(
            "unsupported",
            true,
            format!(
                "requested decode_backend '{}' unavailable on warm helper (active '{}')",
                job.decode_backend, hw.hw_backend
            ),
        );
    }

    let Some(enc_name) = resolve_video_encoder_name(vcodec, &job.encode_backend) else {
        return JobResult::error(
            "unsupported",
            true,
            format!(
                "unsupported video_codec '{}' for backend '{}'",
                vcodec, job.encode_backend
            ),
        );
    };
    let has_enc = unsafe {
        let n = to_cstring(enc_name).unwrap();
        !ffi::avcodec_find_encoder_by_name(n.as_ptr()).is_null()
            || (enc_name == "libsvtav1" && {
                let fb = to_cstring("libaom-av1").unwrap();
                !ffi::avcodec_find_encoder_by_name(fb.as_ptr()).is_null()
            })
    };
    if !has_enc {
        return JobResult::error(
            "unsupported",
            true,
            format!("video encoder '{}' not compiled into libavcodec", enc_name),
        );
    }

    let session_key = StreamSessionKey::from_job_with_options(
        job,
        in_file.as_ref(),
        direct_placebo_eligible,
    );

    let grid_ms = if job.grid_duration_ms > 0 {
        job.grid_duration_ms
    } else {
        4000
    };
    let start_seg = if job.start_segment >= 0 {
        job.start_segment as u32
    } else {
        (job.start_ms.max(0) / grid_ms) as u32
    };
    let framing = MediaFrameConfig {
        stream_epoch: job.stream_epoch,
        grid_duration_ms: grid_ms,
        anchor_start_ms: job.start_ms,
        start_sequence: 0,
        start_segment: start_seg,
        schedule: Vec::new(),
        track_flags: goby_mediaframe::FLAG_VIDEO,
    };

    let mut cmaf = CmafFileOutput::new(out_file, arena_file, framing, cancel);

    let mut reused_session = false;
    let mut header_written = false;
    let mut vp = VideoEncPipe::new(hw);

    let (mut ifmt, vidx, in_vstream, mut vdec_ctx, hw_dec_op) =
        if let Some(mut sess) = session_key.as_ref().and_then(|k| hw.take_cached_stream(k)) {
            let mut attached = false;
            match (sess.placebo.take(), sess.venc_ctx.take()) {
                (Some(placebo), Some(venc_ctx)) => {
                    if vp
                        .attach_cached_session(
                            job,
                            sess.in_vstream,
                            placebo,
                            venc_ctx,
                            sess.dec_frames_epoch,
                            sess.pl_output_pool_epoch,
                            sess.venc_last_internal_pts,
                            sess.venc_name,
                            sess.venc_use_hw,
                        )
                        .is_ok()
                    {
                        sess.ifmt.reset_for_seek();
                        unsafe {
                            ffi::avcodec_flush_buffers(sess.vdec_ctx.as_mut_ptr());
                        }
                        if attach_video_track_and_emit_init(&mut cmaf, &mut vp, vcodec, cancel)
                            .is_ok()
                        {
                            header_written = true;
                            reused_session = true;
                            attached = true;
                        }
                    }
                }
                (Some(placebo), None) => {
                    // Split-session warm reuse: prior window drained a non-flushable
                    // encoder, so reuse the open demuxer, HW decoder, and warm
                    // libplacebo/libass renderer while reopening only `venc_ctx` on
                    // the first decoded frame of this window.
                    sess.ifmt.reset_for_seek();
                    unsafe {
                        ffi::avcodec_flush_buffers(sess.vdec_ctx.as_mut_ptr());
                    }
                    vp.stash_warm_placebo(placebo);
                    reused_session = true;
                    attached = true;
                }
                _ => {}
            }
            if attached {
                drop(in_file);
                (
                    sess.ifmt,
                    sess.vidx,
                    sess.in_vstream,
                    sess.vdec_ctx,
                    sess._vdec_opaque,
                )
            } else {
                return if cancel.is_canceled_or_shutdown() {
                    JobResult::canceled(0)
                } else {
                    JobResult::error(
                        "mux_header_failed",
                        true,
                        "reused stream session failed writing output header",
                    )
                };
            }
        } else {
            let mut ifmt = match AvFormatInput::open(
                OpenInput::new(&job.input_url, &job.input_format, in_file),
                cancel,
            ) {
                Ok(i) => i,
                Err(res) => return res,
            };

            let vidx = job.video_stream_index.unwrap_or_else(|| unsafe {
                ffi::av_find_best_stream(
                    ifmt.as_mut_ptr(),
                    ffi::AVMEDIA_TYPE_VIDEO,
                    -1,
                    -1,
                    ptr::null_mut(),
                    0,
                )
            });
            let nb_streams = unsafe { (*ifmt.as_mut_ptr()).nb_streams };
            if vidx < 0 || (vidx as u32) >= nb_streams {
                return JobResult::error(
                    "invalid_stream",
                    true,
                    format!("video_stream_index {} is not a valid video stream", vidx),
                );
            }
            let in_vstream = unsafe { *(*ifmt.as_mut_ptr()).streams.add(vidx as usize) };
            if unsafe { (*(*in_vstream).codecpar).codec_type } != ffi::AVMEDIA_TYPE_VIDEO {
                return JobResult::error(
                    "invalid_stream",
                    true,
                    format!("video_stream_index {} is not a valid video stream", vidx),
                );
            }

            let vdec_id = unsafe { (*(*in_vstream).codecpar).codec_id };
            let vdec = unsafe { ffi::avcodec_find_decoder(vdec_id) };
            if vdec.is_null() {
                return JobResult::error(
                    "unsupported",
                    true,
                    format!("video decoder not found for codec_id {}", vdec_id as i32),
                );
            }

            let mut hw_dec_op = Box::new(HwDecodeOpaque {
                hw_pix_fmt: ffi::AV_PIX_FMT_NONE,
                hw: hw as *const PersistentHwState,
            });
            let mut vdec_ctx = match AvCodecCtx::alloc(vdec) {
                Some(c) => c,
                None => {
                    return JobResult::error("oom", false, "failed to alloc video decoder context")
                }
            };
            let err = unsafe {
                ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar)
            };
            if err < 0 {
                return JobResult::error(
                    "video_dec_init_failed",
                    true,
                    "video parameters_to_context failed",
                );
            }
            unsafe {
                (*vdec_ctx.as_mut_ptr()).thread_count = if job.threads > 0 { job.threads } else { 2 };
            }

            if want_hw_decode {
                if let Some(hw_dev) = hw.decoder_hw_device_ref(&job.decode_backend) {
                    unsafe {
                        let mut i = 0;
                        loop {
                            let cfg = ffi::avcodec_get_hw_config(vdec, i);
                            if cfg.is_null() {
                                break;
                            }
                            if ((*cfg).methods
                                & (ffi::AV_CODEC_HW_CONFIG_METHOD_HW_DEVICE_CTX as c_int))
                                != 0
                                && (*cfg).device_type == dec_hw_type
                            {
                                hw_dec_op.hw_pix_fmt = (*cfg).pix_fmt;
                                break;
                            }
                            i += 1;
                        }
                        if hw_dec_op.hw_pix_fmt != ffi::AV_PIX_FMT_NONE {
                            let ctx = vdec_ctx.as_mut_ptr();
                            (*ctx).hw_device_ctx = ffi::av_buffer_ref(hw_dev.as_ptr());
                            (*ctx).opaque = (&*hw_dec_op as *const HwDecodeOpaque) as *mut c_void;
                            (*ctx).get_format = Some(hw_get_format);
                            (*ctx).extra_hw_frames = 16;
                        }
                    }
                }
            }

            let open_err =
                unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
            if open_err < 0 {
                return JobResult::error(
                    "video_dec_open_failed",
                    true,
                    format!("open video decoder failed: {}", av_err_string(open_err)),
                );
            }

            (ifmt, vidx, in_vstream, vdec_ctx, hw_dec_op)
        };

    let res = run_window_cmaf_body(
        job,
        hw,
        vcodec,
        enc_name,
        use_hw_encode,
        burn_bitmap,
        reused_session,
        header_written,
        &mut ifmt,
        &mut cmaf,
        vidx,
        in_vstream,
        &mut vdec_ctx,
        &mut vp,
        cancel,
    );

    if (res.ok || res.canceled) && !cancel.is_shutdown() {
        if let Some(key) = session_key {
            if ifmt.is_seekable() {
                if let Some((
                    placebo,
                    venc_ctx,
                    dec_epoch,
                    pl_pool_epoch,
                    last_pts,
                    vname,
                    vhw,
                )) = vp.take_for_session()
                {
                    hw.return_cached_stream(CachedStreamSession {
                        key,
                        placebo: Some(placebo),
                        venc_ctx,
                        venc_last_internal_pts: last_pts,
                        venc_name: vname,
                        venc_use_hw: vhw,
                        dec_frames_epoch: dec_epoch,
                        pl_output_pool_epoch: pl_pool_epoch,
                        vdec_ctx,
                        vidx,
                        in_vstream,
                        ifmt,
                        _vdec_opaque: hw_dec_op,
                    });
                }
            }
        }
    }

    res
}

#[allow(clippy::too_many_arguments)]
fn composite_and_encode_frame(
    job: &JobStartPayload,
    vcodec: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    ifmt: &mut AvFormatInput,
    cmaf: &mut CmafFileOutput,
    in_vstream: *mut ffi::AVStream,
    vp: &mut VideoEncPipe<'_>,
    sub_burner: Option<&BitmapSubtitleBurner>,
    frame: *mut ffi::AVFrame,
    frame_us: i64,
    vfilt_frame: *mut ffi::AVFrame,
    venc_pkt: *mut ffi::AVPacket,
    header_written: &mut bool,
    target_start_us: i64,
    rel_origin_set: &mut bool,
    rel_origin_us: &mut i64,
    video_reached_end: &mut bool,
    cancel: &CancelState,
) -> Result<(), JobResult> {
    if !vp.initialized {
        vp.init(
            job,
            ifmt.as_mut_ptr(),
            in_vstream,
            frame as *const ffi::AVFrame,
            enc_name,
            use_hw_encode,
        )?;
        attach_video_track_and_emit_init(cmaf, vp, vcodec, cancel)?;
        *header_written = true;
    }

    vp.push_and_encode_frame(
        job,
        cmaf,
        sub_burner,
        frame,
        frame_us,
        vfilt_frame,
        venc_pkt,
        target_start_us,
        rel_origin_set,
        rel_origin_us,
        video_reached_end,
        cancel,
    )
}

#[allow(clippy::too_many_arguments)]
fn run_window_cmaf_body(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    vcodec: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    burn_bitmap: bool,
    reused_session: bool,
    mut header_written: bool,
    ifmt: &mut AvFormatInput,
    cmaf: &mut CmafFileOutput,
    vidx: i32,
    in_vstream: *mut ffi::AVStream,
    vdec_ctx: &mut AvCodecCtx,
    vp: &mut VideoEncPipe<'_>,
    cancel: &Arc<CancelState>,
) -> JobResult {
    let mut sub_burner = if burn_bitmap {
        let (vw, vh) = unsafe {
            let par = (*in_vstream).codecpar;
            ((*par).width, (*par).height)
        };
        let req_idx = job.burn_subtitle_stream_index.unwrap_or(-1) as c_int;
        match BitmapSubtitleBurner::open(ifmt.as_mut_ptr(), req_idx, vw, vh) {
            Ok(b) => Some(b),
            Err(res) => return res,
        }
    } else {
        None
    };

    let sub_idx = sub_burner.as_ref().map(|b| b.stream_index());
    unsafe {
        let fmt = ifmt.as_mut_ptr();
        let nb = (*fmt).nb_streams as usize;
        if !(*fmt).streams.is_null() {
            for i in 0..nb {
                let st = *(*fmt).streams.add(i);
                if !st.is_null() {
                    let keep = i as c_int == vidx || sub_idx == Some(i as c_int);
                    (*st).discard = if keep {
                        ffi::AVDISCARD_DEFAULT
                    } else {
                        ffi::AVDISCARD_ALL
                    };
                }
            }
        }
    }

    let nopts = av_nopts();
    let is_seekable = ifmt.is_seekable();
    let in_vstream_tb = unsafe { (*in_vstream).time_base };
    let start_time = unsafe { (*ifmt.as_mut_ptr()).start_time };
    let base_us = if start_time != nopts { start_time } else { 0 };
    let mut trim_enabled = false;
    let mut target_start_us = base_us;

    if is_seekable && (job.start_ms > 0 || reused_session) {
        let mut seek_ms = job.start_ms.max(0);
        if job.pre_roll_ms > 0 {
            seek_ms = if job.pre_roll_ms < seek_ms {
                seek_ms - job.pre_roll_ms
            } else {
                0
            };
        }
        if seek_ms > 0 || reused_session {
            let serr = unsafe {
                ffi::av_seek_frame(
                    ifmt.as_mut_ptr(),
                    -1,
                    base_us + seek_ms * 1000,
                    ffi::AVSEEK_FLAG_BACKWARD as c_int,
                )
            };
            if serr < 0 && reused_session {
                return JobResult::error(
                    "seek_failed",
                    true,
                    format!("in-place av_seek_frame failed: {}", av_err_string(serr)),
                );
            }
            if let Some(ref mut b) = sub_burner {
                b.flush();
            }
            hw.flush_placebo_cache();
        }
        trim_enabled = job.start_ms > 0;
        target_start_us = base_us + job.start_ms.max(0) * 1000;
    } else if !is_seekable && job.pre_roll_ms > 0 {
        trim_enabled = true;
        target_start_us = base_us + job.pre_roll_ms * 1000;
    }

    let mut timing = DemuxTimingState {
        in_vstream_tb,
        is_seekable,
        trim_enabled,
        first_ts_seen: start_time != nopts,
        base_us,
        target_start_us,
        rel_origin_set: trim_enabled,
        rel_origin_us: target_start_us,
    };

    let Some(mut venc_pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate video encoder packet buffer");
    };

    let loop_res = if burn_bitmap {
        run_window_cmaf_sync_loop(
            job,
            vcodec,
            enc_name,
            use_hw_encode,
            ifmt,
            cmaf,
            vidx,
            in_vstream,
            vdec_ctx,
            vp,
            sub_burner.as_mut(),
            venc_pkt.as_mut_ptr(),
            &mut header_written,
            &mut timing,
            cancel,
        )
    } else {
        run_window_cmaf_pipelined(
            job,
            hw,
            vcodec,
            enc_name,
            use_hw_encode,
            ifmt,
            cmaf,
            vidx,
            in_vstream,
            vdec_ctx,
            vp,
            venc_pkt.as_mut_ptr(),
            &mut header_written,
            &mut timing,
            cancel,
        )
    };
    if let Err(err_res) = loop_res {
        return err_res;
    }

    if vp.initialized && !cancel.is_canceled_or_shutdown() {
        vp.enc.enc_drained = true;
        unsafe {
            let _ = ffi::avcodec_send_frame(
                vp.enc.enc_ctx.as_mut().unwrap().as_mut_ptr(),
                ptr::null(),
            );
        }
        let derr = vp.enc.drain_encoder(cmaf, venc_pkt.as_mut_ptr(), cancel);
        if derr < 0 && !cancel.is_canceled_or_shutdown() {
            if cmaf.write_failed() {
                return JobResult::error("output_write_failed", false, "output pipe write failed");
            }
            return JobResult::error(
                "video_flush_failed",
                false,
                format!("video flush failed: {}", av_err_string(derr)),
            );
        }
        if derr >= 0 && !cancel.is_canceled_or_shutdown() {
            vp.enc.try_reset_drained_encoder();
        }
    }

    if header_written && !cancel.is_canceled_or_shutdown() {
        let _ = cmaf.finish();
    }

    let frames = vp.enc.encoded_frames;
    if cancel.is_canceled_or_shutdown() {
        JobResult::canceled(frames)
    } else if cmaf.write_failed() {
        JobResult::error("output_write_failed", false, "output pipe write failed")
    } else if !header_written {
        JobResult::error(
            "no_frames",
            true,
            "no video frames produced in requested window",
        )
    } else {
        JobResult::success(frames)
    }
}

/// Synchronous transcode loop retained for interleaved bitmap subtitle burn-in
/// (`PGS` / `VobSub` / `DVB`) where subtitle packets share the demuxer timeline
/// with decoded video frames.
#[allow(clippy::too_many_arguments)]
fn run_window_cmaf_sync_loop(
    job: &JobStartPayload,
    vcodec: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    ifmt: &mut AvFormatInput,
    cmaf: &mut CmafFileOutput,
    vidx: i32,
    in_vstream: *mut ffi::AVStream,
    vdec_ctx: &mut AvCodecCtx,
    vp: &mut VideoEncPipe<'_>,
    mut sub_burner: Option<&mut BitmapSubtitleBurner>,
    venc_pkt: *mut ffi::AVPacket,
    header_written: &mut bool,
    timing: &mut DemuxTimingState,
    cancel: &CancelState,
) -> Result<(), JobResult> {
    let (Some(mut pkt), Some(mut vdec_frame), Some(mut vfilt_frame)) =
        (AvPacket::alloc(), AvFrame::alloc(), AvFrame::alloc())
    else {
        return Err(JobResult::error(
            "oom",
            false,
            "failed to allocate video packet/frame buffers",
        ));
    };

    let nopts = av_nopts();
    let eagain = av_err_eagain();
    let eof = av_err_eof();
    let mut video_reached_end = false;

    while !video_reached_end {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(vp.enc.encoded_frames));
        }
        let err = unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) };
        if err == eof {
            break;
        }
        if err < 0 {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(vp.enc.encoded_frames));
            }
            return Err(JobResult::error(
                "read_failed",
                false,
                format!("av_read_frame failed: {}", av_err_string(err)),
            ));
        }

        let stream_idx = unsafe { (*pkt.as_ptr()).stream_index };
        if stream_idx == vidx {
            unsafe {
                timing.observe_packet_ts(pkt.as_ptr(), job.pre_roll_ms, nopts);
            }

            loop {
                let serr = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), pkt.as_ptr()) };
                let resend = serr == eagain;
                if serr < 0 && !resend {
                    let (pts, size) = unsafe { ((*pkt.as_ptr()).pts, (*pkt.as_ptr()).size) };
                    pkt.unref();
                    return Err(JobResult::error(
                        "video_decode_failed",
                        true,
                        format!(
                            "avcodec_send_packet failed at pts={pts}, bytes={size}, encoded={}: {}",
                            vp.enc.encoded_frames,
                            av_err_string(serr)
                        ),
                    ));
                }
                if !resend {
                    pkt.unref();
                }

                let mut got_frame = false;
                loop {
                    if cancel.is_canceled_or_shutdown() {
                        pkt.unref();
                        return Err(JobResult::canceled(vp.enc.encoded_frames));
                    }
                    let rerr = unsafe {
                        ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), vdec_frame.as_mut_ptr())
                    };
                    if rerr == eagain || rerr == eof {
                        break;
                    }
                    if rerr < 0 {
                        pkt.unref();
                        return Err(JobResult::error(
                            "video_decode_failed",
                            true,
                            format!("avcodec_receive_frame failed: {}", av_err_string(rerr)),
                        ));
                    }
                    got_frame = true;

                    let frame_us = unsafe {
                        stamp_and_extract_frame_us(
                            vdec_frame.as_mut_ptr(),
                            timing.in_vstream_tb,
                            nopts,
                        )
                    };
                    if timing.trim_enabled && frame_us != nopts && frame_us < timing.target_start_us
                    {
                        vdec_frame.unref();
                        continue;
                    }

                    let res = composite_and_encode_frame(
                        job,
                        vcodec,
                        enc_name,
                        use_hw_encode,
                        ifmt,
                        cmaf,
                        in_vstream,
                        vp,
                        sub_burner.as_deref(),
                        vdec_frame.as_mut_ptr(),
                        frame_us,
                        vfilt_frame.as_mut_ptr(),
                        venc_pkt,
                        header_written,
                        timing.target_start_us,
                        &mut timing.rel_origin_set,
                        &mut timing.rel_origin_us,
                        &mut video_reached_end,
                        cancel,
                    );
                    vdec_frame.unref();
                    if let Err(err_res) = res {
                        pkt.unref();
                        return Err(err_res);
                    }
                    if video_reached_end {
                        break;
                    }
                }
                if !resend || !got_frame || video_reached_end {
                    pkt.unref();
                    break;
                }
            }
        } else if let Some(burner) = sub_burner
            .as_deref_mut()
            .filter(|b| stream_idx == b.stream_index())
        {
            burner.decode_packet(pkt.as_ptr(), burner.stream_time_base());
            pkt.unref();
        } else {
            pkt.unref();
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return Err(JobResult::canceled(vp.enc.encoded_frames));
    }

    if !video_reached_end {
        unsafe {
            let _ = ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), ptr::null());
        }
        loop {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(vp.enc.encoded_frames));
            }
            let rerr = unsafe {
                ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), vdec_frame.as_mut_ptr())
            };
            if rerr == eagain || rerr == eof || rerr < 0 {
                break;
            }

            let frame_us = unsafe {
                stamp_and_extract_frame_us(vdec_frame.as_mut_ptr(), timing.in_vstream_tb, nopts)
            };
            if timing.trim_enabled && frame_us != nopts && frame_us < timing.target_start_us {
                vdec_frame.unref();
                continue;
            }
            let was_init = vp.initialized;
            let res = composite_and_encode_frame(
                job,
                vcodec,
                enc_name,
                use_hw_encode,
                ifmt,
                cmaf,
                in_vstream,
                vp,
                sub_burner.as_deref(),
                vdec_frame.as_mut_ptr(),
                frame_us,
                vfilt_frame.as_mut_ptr(),
                venc_pkt,
                header_written,
                timing.target_start_us,
                &mut timing.rel_origin_set,
                &mut timing.rel_origin_us,
                &mut video_reached_end,
                cancel,
            );
            vdec_frame.unref();
            if let Err(err_res) = res {
                if !was_init || cancel.is_canceled_or_shutdown() {
                    return Err(err_res);
                }
                break;
            }
            if video_reached_end {
                break;
            }
        }
    }

    Ok(())
}

struct ColdInitOutcome {
    pending_pkt: Option<SendAvPacket>,
    drain_decoder_first: bool,
    video_reached_end: bool,
    input_eof: bool,
}

/// Decodes and processes frame 0 synchronously on the owning thread when
/// `!vp.initialized`, ensuring `vp.init()`, `OutputSurfacePool` creation,
/// `venc_ctx` open, and CMAF `TYPE_INIT` emission complete cleanly before
/// entering the 3-stage scoped pipeline.
#[allow(clippy::too_many_arguments)]
fn run_cold_init_until_first_frame(
    job: &JobStartPayload,
    vcodec: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    ifmt: &mut AvFormatInput,
    cmaf: &mut CmafFileOutput,
    vidx: i32,
    in_vstream: *mut ffi::AVStream,
    vdec_ctx: &mut AvCodecCtx,
    vp: &mut VideoEncPipe<'_>,
    venc_pkt: *mut ffi::AVPacket,
    header_written: &mut bool,
    timing: &mut DemuxTimingState,
    cancel: &CancelState,
) -> Result<ColdInitOutcome, JobResult> {
    let (Some(mut pkt), Some(mut vdec_frame), Some(mut vfilt_frame)) =
        (AvPacket::alloc(), AvFrame::alloc(), AvFrame::alloc())
    else {
        return Err(JobResult::error(
            "oom",
            false,
            "failed to allocate video packet/frame buffers",
        ));
    };

    let nopts = av_nopts();
    let eagain = av_err_eagain();
    let eof = av_err_eof();
    let mut video_reached_end = false;
    let mut input_eof = false;

    while !vp.initialized && !video_reached_end {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(vp.enc.encoded_frames));
        }
        let err = unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) };
        if err == eof {
            input_eof = true;
            break;
        }
        if err < 0 {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(vp.enc.encoded_frames));
            }
            return Err(JobResult::error(
                "read_failed",
                false,
                format!("av_read_frame failed: {}", av_err_string(err)),
            ));
        }

        let stream_idx = unsafe { (*pkt.as_ptr()).stream_index };
        if stream_idx != vidx {
            pkt.unref();
            continue;
        }

        unsafe {
            timing.observe_packet_ts(pkt.as_ptr(), job.pre_roll_ms, nopts);
        }

        loop {
            let serr = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), pkt.as_ptr()) };
            let resend = serr == eagain;
            if serr < 0 && !resend {
                let (pts, size) = unsafe { ((*pkt.as_ptr()).pts, (*pkt.as_ptr()).size) };
                pkt.unref();
                return Err(JobResult::error(
                    "video_decode_failed",
                    true,
                    format!(
                        "avcodec_send_packet failed at pts={pts}, bytes={size}, encoded={}: {}",
                        vp.enc.encoded_frames,
                        av_err_string(serr)
                    ),
                ));
            }
            if !resend {
                pkt.unref();
            }

            let mut got_frame = false;
            loop {
                if cancel.is_canceled_or_shutdown() {
                    pkt.unref();
                    return Err(JobResult::canceled(vp.enc.encoded_frames));
                }
                let rerr = unsafe {
                    ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), vdec_frame.as_mut_ptr())
                };
                if rerr == eagain || rerr == eof {
                    break;
                }
                if rerr < 0 {
                    pkt.unref();
                    return Err(JobResult::error(
                        "video_decode_failed",
                        true,
                        format!("avcodec_receive_frame failed: {}", av_err_string(rerr)),
                    ));
                }
                got_frame = true;

                let frame_us = unsafe {
                    stamp_and_extract_frame_us(vdec_frame.as_mut_ptr(), timing.in_vstream_tb, nopts)
                };
                if timing.trim_enabled && frame_us != nopts && frame_us < timing.target_start_us {
                    vdec_frame.unref();
                    continue;
                }

                let res = composite_and_encode_frame(
                    job,
                    vcodec,
                    enc_name,
                    use_hw_encode,
                    ifmt,
                    cmaf,
                    in_vstream,
                    vp,
                    None,
                    vdec_frame.as_mut_ptr(),
                    frame_us,
                    vfilt_frame.as_mut_ptr(),
                    venc_pkt,
                    header_written,
                    timing.target_start_us,
                    &mut timing.rel_origin_set,
                    &mut timing.rel_origin_us,
                    &mut video_reached_end,
                    cancel,
                );
                vdec_frame.unref();
                if let Err(err_res) = res {
                    pkt.unref();
                    return Err(err_res);
                }

                // Frame 0 initialized the pipeline — hand off immediately to the
                // 3-stage async scope (preserving any EAGAIN packet and draining
                // any additional buffered frames from vdec_ctx first).
                let pending_pkt = if resend && !video_reached_end {
                    Some(SendAvPacket(pkt))
                } else {
                    pkt.unref();
                    None
                };
                return Ok(ColdInitOutcome {
                    pending_pkt,
                    drain_decoder_first: true,
                    video_reached_end,
                    input_eof: false,
                });
            }

            if !resend || !got_frame {
                pkt.unref();
                break;
            }
        }
    }

    // Short stream reached container EOF before emitting frame 0: flush the
    // decoder synchronously since only DPB-buffered tail frames remain.
    if input_eof && !video_reached_end && !cancel.is_canceled_or_shutdown() {
        unsafe {
            let _ = ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), ptr::null());
        }
        loop {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(vp.enc.encoded_frames));
            }
            let rerr = unsafe {
                ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), vdec_frame.as_mut_ptr())
            };
            if rerr == eagain || rerr == eof || rerr < 0 {
                break;
            }
            let frame_us = unsafe {
                stamp_and_extract_frame_us(vdec_frame.as_mut_ptr(), timing.in_vstream_tb, nopts)
            };
            if timing.trim_enabled && frame_us != nopts && frame_us < timing.target_start_us {
                vdec_frame.unref();
                continue;
            }
            let was_init = vp.initialized;
            let res = composite_and_encode_frame(
                job,
                vcodec,
                enc_name,
                use_hw_encode,
                ifmt,
                cmaf,
                in_vstream,
                vp,
                None,
                vdec_frame.as_mut_ptr(),
                frame_us,
                vfilt_frame.as_mut_ptr(),
                venc_pkt,
                header_written,
                timing.target_start_us,
                &mut timing.rel_origin_set,
                &mut timing.rel_origin_us,
                &mut video_reached_end,
                cancel,
            );
            vdec_frame.unref();
            if let Err(err_res) = res {
                if !was_init || cancel.is_canceled_or_shutdown() {
                    return Err(err_res);
                }
                break;
            }
            if video_reached_end {
                break;
            }
        }
    }

    Ok(ColdInitOutcome {
        pending_pkt: None,
        drain_decoder_first: false,
        video_reached_end,
        input_eof,
    })
}

/// Runs cold initialization (if needed) followed by the 3-stage bounded-ring
/// async video transcode pipeline (`Stage 1 Demux+Decode -> Q1[3] -> Stage 2
/// libplacebo/CPU Render (owning thread) -> Q2[3] -> Stage 3 Encode+CMAF`).
#[allow(clippy::too_many_arguments)]
fn run_window_cmaf_pipelined(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    vcodec: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    ifmt: &mut AvFormatInput,
    cmaf: &mut CmafFileOutput,
    vidx: i32,
    in_vstream: *mut ffi::AVStream,
    vdec_ctx: &mut AvCodecCtx,
    vp: &mut VideoEncPipe<'_>,
    venc_pkt: *mut ffi::AVPacket,
    header_written: &mut bool,
    timing: &mut DemuxTimingState,
    cancel: &Arc<CancelState>,
) -> Result<(), JobResult> {
    let cold = if !vp.initialized {
        run_cold_init_until_first_frame(
            job,
            vcodec,
            enc_name,
            use_hw_encode,
            ifmt,
            cmaf,
            vidx,
            in_vstream,
            vdec_ctx,
            vp,
            venc_pkt,
            header_written,
            timing,
            cancel,
        )?
    } else {
        ColdInitOutcome {
            pending_pkt: None,
            drain_decoder_first: false,
            video_reached_end: false,
            input_eof: false,
        }
    };

    if cold.video_reached_end
        || cold.input_eof
        || !vp.initialized
        || cancel.is_canceled_or_shutdown()
    {
        return Ok(());
    }

    run_window_cmaf_async_3stage(
        job,
        hw,
        ifmt,
        cmaf,
        vidx,
        vdec_ctx,
        vp,
        *timing,
        cold.pending_pkt,
        cold.drain_decoder_first,
        cancel,
    )
}

#[allow(clippy::too_many_arguments)]
fn run_window_cmaf_async_3stage(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    ifmt: &mut AvFormatInput,
    cmaf: &mut CmafFileOutput,
    vidx: i32,
    vdec_ctx: &mut AvCodecCtx,
    vp: &mut VideoEncPipe<'_>,
    mut timing: DemuxTimingState,
    pending_pkt: Option<SendAvPacket>,
    drain_decoder_first: bool,
    cancel: &Arc<CancelState>,
) -> Result<(), JobResult> {
    let step_us = vp.enc.framerate_step_us();
    let expected_frames_addr = match vp.processor.as_ref().and_then(|p| p.placebo_output_key()) {
        Some(key) => vp
            .enc
            .expected_hw_frames_addr(&key)
            .map_err(|err| JobResult::error("filter_failed", true, err))?,
        None => None,
    };
    let initial_emitted = vp.enc.encoded_frames;

    // Guard `hw_get_format` while Stage 1 runs on a scoped thread so a rare
    // mid-stream resolution change never mutates `!Sync` `PlGpuContext`.
    let _stage1_guard = hw.enter_async_stage1();

    // Disjoint borrows: Stage 2 exclusively owns `processor` + `filter_failed`
    // on the calling thread; Stage 3 exclusively owns `enc` + `cmaf`.
    let VideoEncPipe {
        processor,
        enc,
        filter_failed,
        ..
    } = vp;

    let stop = AtomicBool::new(false);
    let (q1_tx, q1_rx) = mpsc::sync_channel::<DecodedFrameMsg>(PIPELINE_Q1_CAPACITY);
    let (q2_tx, q2_rx) = mpsc::sync_channel::<RenderedFrameMsg>(PIPELINE_Q2_CAPACITY);

    let stage1_ctx = SendStage1Ctx { ifmt, vdec_ctx };
    let job_duration_ms = job.duration_ms;
    let job_pre_roll_ms = job.pre_roll_ms;

    let (stage1_res, stage2_res, stage3_res) = std::thread::scope(|scope| {
        // -------------------------------------------------------------------
        // Stage 1 (Thread 1): Demux + Decode + Pre-roll trim + Window end
        // -------------------------------------------------------------------
        let stop_s1 = &stop;
        let cancel_s1 = cancel.as_ref();
        let s1_handle = scope.spawn(move || -> Result<(), JobResult> {
            let (ifmt, vdec_ctx) = stage1_ctx.into_parts();
            let nopts = av_nopts();
            let eagain = av_err_eagain();
            let eof = av_err_eof();
            let mut emitted_frames = initial_emitted;
            let mut video_reached_end = false;
            let mut downstream_closed = false;

            let should_stop =
                || stop_s1.load(Ordering::Acquire) || cancel_s1.is_canceled_or_shutdown();

            let Some(mut pkt) = AvPacket::alloc() else {
                stop_s1.store(true, Ordering::Release);
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to allocate demux packet buffer",
                ));
            };
            let Some(mut vdec_frame) = AvFrame::alloc() else {
                stop_s1.store(true, Ordering::Release);
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to allocate decode frame buffer",
                ));
            };

            let drain_ready_frames =
                |vdec_ctx: &mut AvCodecCtx,
                 vdec_frame: &mut AvFrame,
                 timing: &mut DemuxTimingState,
                 emitted_frames: &mut i64,
                 video_reached_end: &mut bool,
                 downstream_closed: &mut bool,
                 flushing: bool|
                 -> Result<bool, JobResult> {
                    let mut got_frame = false;
                    loop {
                        if should_stop() {
                            break;
                        }
                        let rerr = unsafe {
                            ffi::avcodec_receive_frame(
                                vdec_ctx.as_mut_ptr(),
                                vdec_frame.as_mut_ptr(),
                            )
                        };
                        if rerr == eagain || rerr == eof {
                            break;
                        }
                        if rerr < 0 {
                            if flushing {
                                break;
                            }
                            stop_s1.store(true, Ordering::Release);
                            return Err(JobResult::error(
                                "video_decode_failed",
                                true,
                                format!("avcodec_receive_frame failed: {}", av_err_string(rerr)),
                            ));
                        }
                        got_frame = true;

                        let frame_us = unsafe {
                            stamp_and_extract_frame_us(
                                vdec_frame.as_mut_ptr(),
                                timing.in_vstream_tb,
                                nopts,
                            )
                        };
                        if timing.trim_enabled
                            && frame_us != nopts
                            && frame_us < timing.target_start_us
                        {
                            vdec_frame.unref();
                            continue;
                        }

                        let rel_us =
                            timing.compute_rel_us(frame_us, *emitted_frames, step_us, nopts);
                        if job_duration_ms > 0 && rel_us >= job_duration_ms * 1000 {
                            *video_reached_end = true;
                            vdec_frame.unref();
                            break;
                        }

                        let Some(next_frame) = AvFrame::alloc() else {
                            vdec_frame.unref();
                            stop_s1.store(true, Ordering::Release);
                            return Err(JobResult::error(
                                "oom",
                                false,
                                "failed to allocate decoded AvFrame",
                            ));
                        };
                        let owned_frame = std::mem::replace(vdec_frame, next_frame);
                        *emitted_frames += 1;

                        if q1_tx
                            .send(DecodedFrameMsg {
                                frame: SendAvFrame(owned_frame),
                                frame_us,
                                rel_us,
                            })
                            .is_err()
                        {
                            *downstream_closed = true;
                            break;
                        }
                    }
                    Ok(got_frame)
                };

            let feed_packet = |vdec_ctx: &mut AvCodecCtx,
                                   pkt: &mut AvPacket,
                                   vdec_frame: &mut AvFrame,
                                   timing: &mut DemuxTimingState,
                                   emitted_frames: &mut i64,
                                   video_reached_end: &mut bool,
                                   downstream_closed: &mut bool|
             -> Result<(), JobResult> {
                loop {
                    if should_stop() || *video_reached_end || *downstream_closed {
                        pkt.unref();
                        break;
                    }
                    let serr =
                        unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), pkt.as_ptr()) };
                    let resend = serr == eagain;
                    if serr < 0 && !resend {
                        let (pts, size) = unsafe { ((*pkt.as_ptr()).pts, (*pkt.as_ptr()).size) };
                        pkt.unref();
                        stop_s1.store(true, Ordering::Release);
                        return Err(JobResult::error(
                            "video_decode_failed",
                            true,
                            format!(
                                "avcodec_send_packet failed at pts={pts}, bytes={size}, emitted={}: {}",
                                *emitted_frames,
                                av_err_string(serr)
                            ),
                        ));
                    }
                    if !resend {
                        pkt.unref();
                    }

                    let got_frame = drain_ready_frames(
                        vdec_ctx,
                        vdec_frame,
                        timing,
                        emitted_frames,
                        video_reached_end,
                        downstream_closed,
                        false,
                    )?;
                    if !resend || !got_frame || *video_reached_end || *downstream_closed {
                        pkt.unref();
                        break;
                    }
                }
                Ok(())
            };

            let mut stage1_result: Result<(), JobResult> = Ok(());

            if drain_decoder_first && !should_stop() {
                if let Err(err) = drain_ready_frames(
                    vdec_ctx,
                    &mut vdec_frame,
                    &mut timing,
                    &mut emitted_frames,
                    &mut video_reached_end,
                    &mut downstream_closed,
                    false,
                ) {
                    stage1_result = Err(err);
                }
            }

            if stage1_result.is_ok() && !video_reached_end && !downstream_closed && !should_stop() {
                if let Some(SendAvPacket(mut pend)) = pending_pkt {
                    stage1_result = feed_packet(
                        vdec_ctx,
                        &mut pend,
                        &mut vdec_frame,
                        &mut timing,
                        &mut emitted_frames,
                        &mut video_reached_end,
                        &mut downstream_closed,
                    );
                }
            }

            while stage1_result.is_ok()
                && !video_reached_end
                && !downstream_closed
                && !should_stop()
            {
                let err = unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) };
                if err == eof {
                    break;
                }
                if err < 0 {
                    if cancel_s1.is_canceled_or_shutdown() {
                        break;
                    }
                    stop_s1.store(true, Ordering::Release);
                    stage1_result = Err(JobResult::error(
                        "read_failed",
                        false,
                        format!("av_read_frame failed: {}", av_err_string(err)),
                    ));
                    break;
                }

                let stream_idx = unsafe { (*pkt.as_ptr()).stream_index };
                if stream_idx != vidx {
                    pkt.unref();
                    continue;
                }

                unsafe {
                    timing.observe_packet_ts(pkt.as_ptr(), job_pre_roll_ms, nopts);
                }

                stage1_result = feed_packet(
                    vdec_ctx,
                    &mut pkt,
                    &mut vdec_frame,
                    &mut timing,
                    &mut emitted_frames,
                    &mut video_reached_end,
                    &mut downstream_closed,
                );
            }

            if stage1_result.is_ok() && !video_reached_end && !downstream_closed && !should_stop() {
                unsafe {
                    let _ = ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), ptr::null());
                }
                let _ = drain_ready_frames(
                    vdec_ctx,
                    &mut vdec_frame,
                    &mut timing,
                    &mut emitted_frames,
                    &mut video_reached_end,
                    &mut downstream_closed,
                    true,
                );
            }

            drop(q1_tx);
            stage1_result
        });

        // -------------------------------------------------------------------
        // Stage 3 (Thread 3): Encode + CMAF Arena write
        // -------------------------------------------------------------------
        let stop_s3 = &stop;
        let cancel_s3 = cancel.as_ref();
        let s3_handle = scope.spawn(move || -> Result<(), JobResult> {
            let should_stop =
                || stop_s3.load(Ordering::Acquire) || cancel_s3.is_canceled_or_shutdown();
            let Some(mut enc_pkt) = AvPacket::alloc() else {
                stop_s3.store(true, Ordering::Release);
                drop(q2_rx);
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to allocate encoder packet buffer",
                ));
            };

            let mut stage3_result: Result<(), JobResult> = Ok(());
            while let Ok(msg) = q2_rx.recv() {
                if should_stop() {
                    drop(msg);
                    break;
                }
                let RenderedFrameMsg {
                    frame: SendAvFrame(mut dst_frame),
                    rel_us,
                } = msg;

                let eerr = enc.encode_and_mux_rendered_frame(
                    job,
                    cmaf,
                    dst_frame.as_mut_ptr(),
                    rel_us,
                    enc_pkt.as_mut_ptr(),
                    cancel_s3,
                );
                // Immediately release encoded frame back to OutputSurfacePool.
                drop(dst_frame);

                if eerr < 0 {
                    stop_s3.store(true, Ordering::Release);
                    if cancel_s3.is_canceled_or_shutdown() {
                        stage3_result = Err(JobResult::canceled(enc.encoded_frames));
                    } else if cmaf.write_failed() {
                        stage3_result = Err(JobResult::error(
                            "output_write_failed",
                            false,
                            "output pipe write failed",
                        ));
                    } else {
                        stage3_result = Err(JobResult::error(
                            "video_encode_failed",
                            false,
                            format!("video encode failed: {}", av_err_string(eerr)),
                        ));
                    }
                    break;
                }
            }

            // Drop receiver immediately so any buffered frames return to
            // OutputSurfacePool and Stage 2 wakes promptly if blocked on send.
            drop(q2_rx);
            stage3_result
        });

        // -------------------------------------------------------------------
        // Stage 2 (Main / Owning Thread): libplacebo or CPU Render + Subtitles
        // -------------------------------------------------------------------
        let should_stop_s2 = || stop.load(Ordering::Acquire) || cancel.is_canceled_or_shutdown();
        let mut stage2_result: Result<(), JobResult> = Ok(());

        let Some(proc_ref) = processor.as_mut() else {
            *filter_failed = true;
            stop.store(true, Ordering::Release);
            drop(q2_tx);
            drop(q1_rx);
            let s1 = s1_handle.join().expect("stage 1 thread panicked");
            let s3 = s3_handle.join().expect("stage 3 thread panicked");
            return (
                s1,
                Err(JobResult::error(
                    "filter_failed",
                    true,
                    "video frame processor not initialized",
                )),
                s3,
            );
        };

        let use_vaapi_async = matches!(
            proc_ref,
            FrameProcessor::Placebo(ref p) if p.output_key.kind == OutputPoolKind::Vaapi
        );
        let mut pending_vaapi: Option<PendingVaapiFrame> = None;

        while let Ok(msg) = q1_rx.recv() {
            if should_stop_s2() {
                drop(msg);
                break;
            }
            let DecodedFrameMsg {
                frame: SendAvFrame(mut src_frame),
                frame_us,
                rel_us,
            } = msg;

            match proc_ref {
                FrameProcessor::Placebo(p) if use_vaapi_async => {
                    // Submit frame N+1 non-blockingly (`pl_gpu_flush`) while
                    // frame N (if any) finishes rendering on the GPU.
                    let render_res = unsafe {
                        p.render_frame_ex(
                            hw,
                            job,
                            expected_frames_addr,
                            None,
                            src_frame.as_mut_ptr(),
                            frame_us,
                            false,
                        )
                    };
                    let dst_frame = match render_res {
                        Ok(f) => f,
                        Err(err) => {
                            drop(src_frame);
                            *filter_failed = true;
                            stop.store(true, Ordering::Release);
                            stage2_result = Err(JobResult::error("filter_failed", true, err));
                            break;
                        }
                    };

                    if let Some(prev) = pending_vaapi.take() {
                        if let Some(ref pl_ctx) = hw.pl_ctx {
                            unsafe {
                                goby_placebo::wait_vaapi_frame(pl_ctx, prev.dst.as_ptr());
                            }
                        }
                        // Decode surface for frame N is now idle on GPU — return to pool.
                        drop(prev._src);
                        if q2_tx
                            .send(RenderedFrameMsg {
                                frame: SendAvFrame(prev.dst),
                                rel_us: prev.rel_us,
                            })
                            .is_err()
                        {
                            // Stage 3 exited: synchronize the just-submitted frame N+1
                            // before dropping its surfaces.
                            if let Some(ref pl_ctx) = hw.pl_ctx {
                                unsafe {
                                    goby_placebo::wait_vaapi_frame(pl_ctx, dst_frame.as_ptr());
                                }
                            }
                            drop(src_frame);
                            drop(dst_frame);
                            stop.store(true, Ordering::Release);
                            break;
                        }
                    }

                    pending_vaapi = Some(PendingVaapiFrame {
                        _src: src_frame,
                        dst: dst_frame,
                        rel_us,
                    });
                }
                FrameProcessor::Placebo(p) => {
                    // For native Vulkan Video output, non-VAAPI sources synchronize
                    // purely on GPU via AVVkFrame timeline semaphores (pl_gpu_flush),
                    // avoiding any CPU stall in Stage 2. VA-API DMA-BUF sources still
                    // finish synchronously so the decode surface is never recycled early.
                    let sync_gpu = if p.output_key.kind == OutputPoolKind::Vulkan {
                        unsafe { (*src_frame.as_ptr()).format == ffi::AV_PIX_FMT_VAAPI as c_int }
                    } else {
                        true
                    };
                    let render_res = unsafe {
                        p.render_frame_ex(
                            hw,
                            job,
                            expected_frames_addr,
                            None,
                            src_frame.as_mut_ptr(),
                            frame_us,
                            sync_gpu,
                        )
                    };
                    // Immediately return decode surface to pool.
                    drop(src_frame);
                    match render_res {
                        Ok(dst_frame) => {
                            if q2_tx
                                .send(RenderedFrameMsg {
                                    frame: SendAvFrame(dst_frame),
                                    rel_us,
                                })
                                .is_err()
                            {
                                stop.store(true, Ordering::Release);
                                break;
                            }
                        }
                        Err(err) => {
                            *filter_failed = true;
                            stop.store(true, Ordering::Release);
                            stage2_result = Err(JobResult::error("filter_failed", true, err));
                            break;
                        }
                    }
                }
                FrameProcessor::Cpu(cp) => {
                    let Some(mut dst_frame) = AvFrame::alloc() else {
                        drop(src_frame);
                        *filter_failed = true;
                        stop.store(true, Ordering::Release);
                        stage2_result = Err(JobResult::error(
                            "oom",
                            false,
                            "failed to allocate CPU output AvFrame",
                        ));
                        break;
                    };
                    let proc_res = unsafe {
                        cp.process_frame(
                            job,
                            src_frame.as_mut_ptr(),
                            None,
                            frame_us,
                            dst_frame.as_mut_ptr(),
                        )
                    };
                    // Immediately return decode surface to pool.
                    drop(src_frame);
                    if let Err(err) = proc_res {
                        drop(dst_frame);
                        *filter_failed = true;
                        stop.store(true, Ordering::Release);
                        stage2_result = Err(JobResult::error("filter_failed", true, err));
                        break;
                    }
                    if q2_tx
                        .send(RenderedFrameMsg {
                            frame: SendAvFrame(dst_frame),
                            rel_us,
                        })
                        .is_err()
                    {
                        stop.store(true, Ordering::Release);
                        break;
                    }
                }
            }
        }

        // Flush the final 1-frame VA-API overlap slot (always synchronizing GPU
        // writes before dropping or forwarding surfaces).
        if let Some(prev) = pending_vaapi.take() {
            if let Some(ref pl_ctx) = hw.pl_ctx {
                unsafe {
                    goby_placebo::wait_vaapi_frame(pl_ctx, prev.dst.as_ptr());
                }
            }
            drop(prev._src);
            if stage2_result.is_ok() && !should_stop_s2() {
                let _ = q2_tx.send(RenderedFrameMsg {
                    frame: SendAvFrame(prev.dst),
                    rel_us: prev.rel_us,
                });
            } else {
                drop(prev.dst);
            }
        }

        // Close Q2 (signals EOF to Stage 3) and drop Q1 receiver (drains any
        // buffered decoded frames and wakes Stage 1 if blocked on send).
        drop(q2_tx);
        drop(q1_rx);

        let s1 = s1_handle.join().expect("stage 1 thread panicked");
        let s3 = s3_handle.join().expect("stage 3 thread panicked");
        (s1, stage2_result, s3)
    });

    drop(_stage1_guard);

    if cancel.is_canceled_or_shutdown() {
        return Err(JobResult::canceled(vp.enc.encoded_frames));
    }
    stage3_res?;
    stage2_res?;
    stage1_res?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Read;
    use std::os::fd::OwnedFd;
    use std::os::unix::net::UnixStream;
    use std::path::{Path, PathBuf};
    use std::sync::atomic::AtomicU64;

    use goby_libav::AvDict;
    use goby_mediaframe::{
        FLAG_FINAL_PART, FLAG_IDR, HEADER_SIZE, MAGIC, TYPE_EOS, TYPE_INIT, TYPE_PART,
        TYPE_SEG_DONE, VERSION_1,
    };

    static TEST_FILE_SEQ: AtomicU64 = AtomicU64::new(1);

    fn unique_temp_path(tag: &str, ext: &str) -> PathBuf {
        let seq = TEST_FILE_SEQ.fetch_add(1, Ordering::Relaxed);
        std::env::temp_dir().join(format!(
            "goby-video-3stage-{}-{}-{}.{}",
            tag,
            std::process::id(),
            seq,
            ext
        ))
    }

    struct TempFileGuard(PathBuf);
    impl Drop for TempFileGuard {
        fn drop(&mut self) {
            let _ = std::fs::remove_file(&self.0);
        }
    }

    #[derive(Debug)]
    struct ParsedMediaFrame {
        frame_type: u8,
        flags: u8,
        seg_index: u32,
        start_us: i64,
        duration_us: u32,
        payload: Vec<u8>,
    }

    fn parse_mediaframe_stream(bytes: &[u8]) -> Vec<ParsedMediaFrame> {
        let mut out = Vec::new();
        let mut off = 0usize;
        while off < bytes.len() {
            assert!(
                off + HEADER_SIZE <= bytes.len(),
                "truncated mediaframe header at offset {}",
                off
            );
            let h = &bytes[off..off + HEADER_SIZE];
            assert_eq!(&h[0..2], &MAGIC, "bad mediaframe magic");
            assert_eq!(h[2] >> 4, VERSION_1, "bad mediaframe version");
            let frame_type = h[2] & 0x0F;
            let flags = h[3];
            let seg_index = u32::from_be_bytes([h[8], h[9], h[10], h[11]]);
            let start_us = i64::from_be_bytes([
                h[16], h[17], h[18], h[19], h[20], h[21], h[22], h[23],
            ]);
            let duration_us = u32::from_be_bytes([h[24], h[25], h[26], h[27]]);
            let payload_len = u32::from_be_bytes([h[28], h[29], h[30], h[31]]) as usize;
            off += HEADER_SIZE;
            assert!(
                off + payload_len <= bytes.len(),
                "truncated mediaframe payload (need {}, have {})",
                payload_len,
                bytes.len() - off
            );
            let payload = bytes[off..off + payload_len].to_vec();
            off += payload_len;
            out.push(ParsedMediaFrame {
                frame_type,
                flags,
                seg_index,
                start_us,
                duration_us,
                payload,
            });
        }
        out
    }

    fn has_box_fourcc(payload: &[u8], fourcc: &[u8; 4]) -> bool {
        payload.windows(4).any(|w| w == fourcc)
    }

    /// Generates a valid H.264 MP4 synthetic test fixture using `libx264` +
    /// `libavformat` directly (zero external CLI dependency).
    /// Returns `false` if `libx264` is not compiled into `libavcodec`.
    fn write_synthetic_h264_mp4(
        path: &Path,
        width: i32,
        height: i32,
        fps: i32,
        num_frames: i32,
    ) -> bool {
        let enc_name = to_cstring("libx264").unwrap();
        let codec = unsafe { ffi::avcodec_find_encoder_by_name(enc_name.as_ptr()) };
        if codec.is_null() {
            return false;
        }
        let path_c = to_cstring(path.to_str().expect("utf8 path")).unwrap();
        let fmt_c = to_cstring("mp4").unwrap();

        unsafe {
            let mut ofmt: *mut ffi::AVFormatContext = ptr::null_mut();
            let rc = ffi::avformat_alloc_output_context2(
                &mut ofmt,
                ptr::null(),
                fmt_c.as_ptr(),
                path_c.as_ptr(),
            );
            assert!(rc >= 0 && !ofmt.is_null(), "avformat_alloc_output_context2 failed");

            let st = ffi::avformat_new_stream(ofmt, ptr::null());
            assert!(!st.is_null(), "avformat_new_stream failed");
            (*st).time_base = rational(1, fps * 1000);
            (*st).avg_frame_rate = rational(fps, 1);

            let mut enc_ctx = AvCodecCtx::alloc(codec).expect("alloc libx264 ctx");
            let ep = enc_ctx.as_mut_ptr();
            (*ep).width = width;
            (*ep).height = height;
            (*ep).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
            (*ep).time_base = rational(1, fps);
            (*ep).framerate = rational(fps, 1);
            (*ep).gop_size = fps;
            (*ep).max_b_frames = 0;
            (*ep).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;

            let mut opts = AvDict::new();
            opts.set("preset", "ultrafast");
            opts.set("tune", "zerolatency");
            assert!(
                ffi::avcodec_open2(ep, codec, opts.as_mut_ptr_ptr()) >= 0,
                "open synthetic libx264 encoder failed"
            );
            drop(opts);

            assert!(
                ffi::avcodec_parameters_from_context((*st).codecpar, ep) >= 0,
                "avcodec_parameters_from_context failed"
            );

            // AVIO_FLAG_WRITE == 2
            assert!(
                ffi::avio_open(&mut (*ofmt).pb, path_c.as_ptr(), 2) >= 0,
                "avio_open failed"
            );
            assert!(
                ffi::avformat_write_header(ofmt, ptr::null_mut()) >= 0,
                "avformat_write_header failed"
            );

            let mut frame = AvFrame::alloc().expect("alloc frame");
            let fp = frame.as_mut_ptr();
            (*fp).format = ffi::AV_PIX_FMT_YUV420P as c_int;
            (*fp).width = width;
            (*fp).height = height;
            assert!(ffi::av_frame_get_buffer(fp, 32) >= 0);

            let mut pkt = AvPacket::alloc().expect("alloc pkt");
            let eagain = av_err_eagain();
            let eof = av_err_eof();

            let drain_pkts = |ep: *mut ffi::AVCodecContext,
                              ofmt: *mut ffi::AVFormatContext,
                              st: *mut ffi::AVStream,
                              pkt: &mut AvPacket| {
                loop {
                    let rerr = ffi::avcodec_receive_packet(ep, pkt.as_mut_ptr());
                    if rerr == eagain || rerr == eof {
                        break;
                    }
                    assert!(rerr >= 0, "synthetic encode receive_packet failed: {}", rerr);
                    (*pkt.as_mut_ptr()).stream_index = (*st).index;
                    ffi::av_packet_rescale_ts(pkt.as_mut_ptr(), (*ep).time_base, (*st).time_base);
                    assert!(
                        ffi::av_interleaved_write_frame(ofmt, pkt.as_mut_ptr()) >= 0,
                        "av_interleaved_write_frame failed"
                    );
                    pkt.unref();
                }
            };

            for i in 0..num_frames {
                assert!(ffi::av_frame_make_writable(fp) >= 0);
                let y_ls = (*fp).linesize[0] as usize;
                let u_ls = (*fp).linesize[1] as usize;
                let v_ls = (*fp).linesize[2] as usize;
                let w = width as usize;
                let h = height as usize;
                for r in 0..h {
                    let row = std::slice::from_raw_parts_mut((*fp).data[0].add(r * y_ls), w);
                    for (c, px) in row.iter_mut().enumerate() {
                        *px = (24 + ((r + c + (i as usize) * 5) % 200)) as u8;
                    }
                }
                for r in 0..(h / 2) {
                    std::slice::from_raw_parts_mut((*fp).data[1].add(r * u_ls), w / 2)
                        .fill((96 + (i % 64)) as u8);
                    std::slice::from_raw_parts_mut((*fp).data[2].add(r * v_ls), w / 2)
                        .fill((160 - (i % 64)) as u8);
                }
                (*fp).pts = i as i64;
                (*fp).pict_type = if i % fps == 0 {
                    ffi::AV_PICTURE_TYPE_I
                } else {
                    ffi::AV_PICTURE_TYPE_NONE
                };
                assert!(ffi::avcodec_send_frame(ep, fp) >= 0);
                drain_pkts(ep, ofmt, st, &mut pkt);
            }

            assert!(ffi::avcodec_send_frame(ep, ptr::null()) >= 0);
            drain_pkts(ep, ofmt, st, &mut pkt);

            assert!(ffi::av_write_trailer(ofmt) >= 0);
            ffi::avio_closep(&mut (*ofmt).pb);
            ffi::avformat_free_context(ofmt);
        }
        true
    }

    fn base_test_job(input_path: &Path, start_ms: i64, duration_ms: i64) -> JobStartPayload {
        JobStartPayload {
            job_id: format!("test-{}-{}", start_ms, duration_ms),
            stream_key: "test-3stage-stream".to_string(),
            mode: "window_cmaf".to_string(),
            input_mode: "local_file".to_string(),
            input_url: input_path.to_string_lossy().into_owned(),
            video_codec: "h264".to_string(),
            decode_backend: "software".to_string(),
            encode_backend: "software".to_string(),
            target_width: 160,
            target_height: 120,
            video_bitrate_bps: 800_000,
            grid_duration_ms: 2000,
            chunk_duration_ms: 500,
            start_ms,
            duration_ms,
            start_segment: (start_ms / 2000) as i32,
            threads: 2,
            ..Default::default()
        }
    }

    #[test]
    fn async_3stage_pipeline_produces_valid_multi_segment_cmaf_with_monotonic_pts() {
        let in_path = unique_temp_path("multiseg-in", "mp4");
        let out_path = unique_temp_path("multiseg-out", "mf");
        let _in_guard = TempFileGuard(in_path.clone());
        let _out_guard = TempFileGuard(out_path.clone());

        if !write_synthetic_h264_mp4(&in_path, 160, 120, 30, 150) {
            return;
        }

        let hw = PersistentHwState::software_only();
        let cancel = Arc::new(CancelState::new());
        let job = base_test_job(&in_path, 0, 4000);
        let out_file = File::create(&out_path).expect("create output file");

        let res = run_window_cmaf(&job, &hw, None, out_file, None, &cancel);
        assert!(res.ok, "expected ok result, got {:?}", res);
        assert!(!res.canceled);
        assert_eq!(res.frames, 120, "4s @ 30fps must encode exactly 120 frames");

        let bytes = std::fs::read(&out_path).expect("read mediaframe output");
        let frames = parse_mediaframe_stream(&bytes);
        assert!(frames.len() >= 6, "expected init + parts + seg_done + eos");

        assert_eq!(frames[0].frame_type, TYPE_INIT);
        assert!(has_box_fourcc(&frames[0].payload, b"ftyp"));
        assert!(has_box_fourcc(&frames[0].payload, b"moov"));

        let last = frames.last().unwrap();
        assert_eq!(last.frame_type, TYPE_EOS);
        assert_ne!(last.flags & FLAG_FINAL_PART, 0);

        let parts: Vec<&ParsedMediaFrame> =
            frames.iter().filter(|f| f.frame_type == TYPE_PART).collect();
        assert!(parts.len() >= 4, "expected chunked parts across 2 segments");
        let mut prev_start = i64::MIN;
        let mut seg0_idr = false;
        let mut seg1_idr = false;
        for part in &parts {
            assert!(has_box_fourcc(&part.payload, b"moof"));
            assert!(has_box_fourcc(&part.payload, b"mdat"));
            assert!(
                part.start_us > prev_start,
                "part start_us must be strictly monotonic: {} <= {}",
                part.start_us,
                prev_start
            );
            assert!(part.duration_us > 0);
            prev_start = part.start_us;
            if part.seg_index == 0 && (part.flags & FLAG_IDR) != 0 {
                seg0_idr = true;
            }
            if part.seg_index == 1 && (part.flags & FLAG_IDR) != 0 {
                seg1_idr = true;
            }
        }
        assert!(seg0_idr, "segment 0 must start with an IDR part");
        assert!(seg1_idr, "segment 1 must start with an IDR part");

        let seg_dones: Vec<u32> = frames
            .iter()
            .filter(|f| f.frame_type == TYPE_SEG_DONE)
            .map(|f| f.seg_index)
            .collect();
        assert_eq!(seg_dones, vec![0, 1], "expected TYPE_SEG_DONE for seg 0 and 1");
    }

    #[test]
    fn async_3stage_pipeline_midstream_cancel_exits_cleanly_without_deadlock() {
        let in_path = unique_temp_path("cancel-in", "mp4");
        let _in_guard = TempFileGuard(in_path.clone());

        if !write_synthetic_h264_mp4(&in_path, 320, 240, 30, 300) {
            return;
        }

        let (mut rd_sock, wr_sock) = UnixStream::pair().expect("UnixStream::pair");
        let wr_fd: OwnedFd = wr_sock.into();
        let out_file = File::from(wr_fd);

        let cancel = Arc::new(CancelState::new());
        let cancel_reader = Arc::clone(&cancel);

        // Read mediaframe.v1 frames from the socket; cancel as soon as TYPE_INIT
        // and the first two TYPE_PART fragments arrive, then drain until EOF.
        let reader_handle = std::thread::spawn(move || {
            let mut hdr = [0u8; HEADER_SIZE];
            let mut saw_init = false;
            let mut part_count = 0usize;
            while rd_sock.read_exact(&mut hdr).is_ok() {
                assert_eq!(&hdr[0..2], &MAGIC);
                let frame_type = hdr[2] & 0x0F;
                let payload_len = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
                if payload_len > 0 {
                    let mut sink = vec![0u8; payload_len];
                    if rd_sock.read_exact(&mut sink).is_err() {
                        break;
                    }
                }
                if frame_type == TYPE_INIT {
                    saw_init = true;
                } else if frame_type == TYPE_PART {
                    part_count += 1;
                    if part_count == 2 {
                        cancel_reader.set_canceled(true);
                    }
                }
            }
            (saw_init, part_count)
        });

        let hw = PersistentHwState::software_only();
        let mut job = base_test_job(&in_path, 0, 10_000);
        job.target_width = 320;
        job.target_height = 240;

        let res = run_window_cmaf(&job, &hw, None, out_file, None, &cancel);
        let (saw_init, part_count) = reader_handle.join().expect("reader thread panicked");

        assert!(saw_init, "expected TYPE_INIT before cancel");
        assert!(part_count >= 2, "expected >=2 TYPE_PART frames before cancel");
        assert!(res.canceled, "expected canceled result, got {:?}", res);
        assert!(!res.ok);
        assert!(
            res.frames > 0 && res.frames < 300,
            "expected partial mid-stream frame count, got {}",
            res.frames
        );
    }

    #[test]
    fn async_3stage_pipeline_consecutive_windows_and_warm_session_reuse() {
        let in_path = unique_temp_path("reuse-in", "mp4");
        let out1_path = unique_temp_path("reuse-out1", "mf");
        let out2_path = unique_temp_path("reuse-out2", "mf");
        let out3_path = unique_temp_path("reuse-warm-out", "mf");
        let _in_guard = TempFileGuard(in_path.clone());
        let _out1_guard = TempFileGuard(out1_path.clone());
        let _out2_guard = TempFileGuard(out2_path.clone());
        let _out3_guard = TempFileGuard(out3_path.clone());

        if !write_synthetic_h264_mp4(&in_path, 320, 240, 30, 300) {
            return;
        }

        // Part A: Two consecutive windows via `run_window_cmaf` sharing PersistentHwState.
        let hw = PersistentHwState::software_only();
        let cancel = Arc::new(CancelState::new());

        let mut job1 = base_test_job(&in_path, 0, 2000);
        job1.target_width = 320;
        job1.target_height = 240;
        let res1 = run_window_cmaf(
            &job1,
            &hw,
            None,
            File::create(&out1_path).expect("out1"),
            None,
            &cancel,
        );
        assert!(res1.ok, "window 1 failed: {:?}", res1);
        assert_eq!(res1.frames, 60);

        let mut job2 = base_test_job(&in_path, 2000, 2000);
        job2.target_width = 320;
        job2.target_height = 240;
        let res2 = run_window_cmaf(
            &job2,
            &hw,
            None,
            File::create(&out2_path).expect("out2"),
            None,
            &cancel,
        );
        assert!(res2.ok, "window 2 failed: {:?}", res2);
        assert_eq!(res2.frames, 60);

        let f1 = parse_mediaframe_stream(&std::fs::read(&out1_path).expect("read out1"));
        let f2 = parse_mediaframe_stream(&std::fs::read(&out2_path).expect("read out2"));
        assert!(f1.iter().any(|f| f.frame_type == TYPE_SEG_DONE && f.seg_index == 0));
        assert!(f2.iter().any(|f| f.frame_type == TYPE_SEG_DONE && f.seg_index == 1));
        assert_eq!(f1.last().unwrap().frame_type, TYPE_EOS);
        assert_eq!(f2.last().unwrap().frame_type, TYPE_EOS);

        let first_part2 = f2.iter().find(|f| f.frame_type == TYPE_PART).expect("part2");
        assert!(
            first_part2.start_us >= 1_950_000 && first_part2.start_us <= 2_100_000,
            "window 2 first part start_us should anchor near 2.0s, got {}",
            first_part2.start_us
        );

        // Part B: Direct warm-entry 3-stage pipeline reuse (`vp.initialized == true`
        // and `reused_session == true` before entering `run_window_cmaf_body`,
        // verifying cancel-preserved un-drained encoder reuse + epoch rebasing).
        let mut ifmt = AvFormatInput::open(
            OpenInput::new(in_path.to_str().unwrap(), "", None),
            &cancel,
        )
        .expect("open input");
        let vidx = unsafe {
            ffi::av_find_best_stream(
                ifmt.as_mut_ptr(),
                ffi::AVMEDIA_TYPE_VIDEO,
                -1,
                -1,
                ptr::null_mut(),
                0,
            )
        };
        assert!(vidx >= 0);
        let in_vstream = unsafe { *(*ifmt.as_mut_ptr()).streams.add(vidx as usize) };
        let vdec = unsafe { ffi::avcodec_find_decoder((*(*in_vstream).codecpar).codec_id) };
        assert!(!vdec.is_null());
        let mut vdec_ctx = AvCodecCtx::alloc(vdec).expect("alloc vdec");
        unsafe {
            assert!(ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar) >= 0);
            assert!(ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) >= 0);
        }

        // Prime `vp` on a short canceled first window so `vp.initialized == true`
        // and `vp.enc.enc_drained == false` (matching OpSeek warm session reuse).
        let (mut rd_sock, wr_sock) = UnixStream::pair().expect("UnixStream::pair");
        let cancel_w1 = Arc::new(CancelState::new());
        let cancel_w1_reader = Arc::clone(&cancel_w1);
        let reader_h = std::thread::spawn(move || {
            let mut hdr = [0u8; HEADER_SIZE];
            while rd_sock.read_exact(&mut hdr).is_ok() {
                let frame_type = hdr[2] & 0x0F;
                let payload_len = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
                if payload_len > 0 {
                    let mut sink = vec![0u8; payload_len];
                    if rd_sock.read_exact(&mut sink).is_err() {
                        break;
                    }
                }
                if frame_type == TYPE_PART {
                    cancel_w1_reader.set_canceled(true);
                }
            }
        });

        let mut vp = VideoEncPipe::new(&hw);
        let mut warm_job1 = base_test_job(&in_path, 0, 10_000);
        warm_job1.target_width = 320;
        warm_job1.target_height = 240;
        let mut cmaf1 = CmafFileOutput::new(
            File::from(OwnedFd::from(wr_sock)),
            None,
            MediaFrameConfig {
                stream_epoch: 1,
                grid_duration_ms: 2000,
                anchor_start_ms: 0,
                start_sequence: 0,
                start_segment: 0,
                schedule: Vec::new(),
                track_flags: goby_mediaframe::FLAG_VIDEO,
            },
            &cancel_w1,
        );
        let w1_res = run_window_cmaf_body(
            &warm_job1,
            &hw,
            "h264",
            "libx264",
            false,
            false,
            false,
            false,
            &mut ifmt,
            &mut cmaf1,
            vidx,
            in_vstream,
            &mut vdec_ctx,
            &mut vp,
            &cancel_w1,
        );
        // Close write end of UnixStream so `reader_h` observes EOF and exits.
        drop(cmaf1);
        reader_h.join().expect("warm cancel reader");
        assert!(w1_res.canceled, "expected warm w1 canceled, got {:?}", w1_res);
        assert!(vp.initialized, "warm vp must stay initialized after mid-stream cancel");
        assert!(
            !vp.enc.enc_drained,
            "mid-stream cancel must NOT drain encoder so it stays warm for reuse"
        );

        // Now reset demuxer/decoder/encoder epoch and run window 2 directly into
        // the 3-stage async pipeline (`vp.initialized == true`, `reused_session == true`).
        ifmt.reset_for_seek();
        unsafe {
            ffi::avcodec_flush_buffers(vdec_ctx.as_mut_ptr());
            if let Some(mut tmp_pkt) = AvPacket::alloc() {
                let ep = vp.enc.enc_ctx.as_mut().unwrap().as_mut_ptr();
                while ffi::avcodec_receive_packet(ep, tmp_pkt.as_mut_ptr()) >= 0 {
                    tmp_pkt.unref();
                }
            }
        }
        let nopts = av_nopts();
        vp.enc.enc_epoch_base = vp
            .enc
            .enc_last_internal_pts
            .saturating_add(90_000)
            .max(90_000);
        vp.enc.enc_out_origin = 0;
        vp.enc.enc_origin_set = false;
        vp.enc.enc_last_internal_pts = vp.enc.enc_epoch_base;
        vp.enc.next_kf_rel_us = 0;
        vp.enc.last_enc_pts = nopts;
        vp.enc.encoded_frames = 0;
        vp.enc.first_chunk_flushed = false;
        vp.enc.next_chunk_flush_us = nopts;
        vp.enc.has_unflushed_video = false;

        let cancel_w2 = Arc::new(CancelState::new());
        let mut warm_job2 = base_test_job(&in_path, 2000, 2000);
        warm_job2.target_width = 320;
        warm_job2.target_height = 240;
        let mut cmaf2 = CmafFileOutput::new(
            File::create(&out3_path).expect("out3"),
            None,
            MediaFrameConfig {
                stream_epoch: 2,
                grid_duration_ms: 2000,
                anchor_start_ms: 2000,
                start_sequence: 0,
                start_segment: 1,
                schedule: Vec::new(),
                track_flags: goby_mediaframe::FLAG_VIDEO,
            },
            &cancel_w2,
        );
        attach_video_track_and_emit_init(&mut cmaf2, &mut vp, "h264", &cancel_w2)
            .expect("emit warm init");

        let w2_res = run_window_cmaf_body(
            &warm_job2,
            &hw,
            "h264",
            "libx264",
            false,
            false,
            true,
            true,
            &mut ifmt,
            &mut cmaf2,
            vidx,
            in_vstream,
            &mut vdec_ctx,
            &mut vp,
            &cancel_w2,
        );
        assert!(w2_res.ok, "warm 3-stage window 2 failed: {:?}", w2_res);
        assert_eq!(w2_res.frames, 60, "warm 3-stage window 2 must encode 60 frames");

        let f3 = parse_mediaframe_stream(&std::fs::read(&out3_path).expect("read out3"));
        assert_eq!(f3[0].frame_type, TYPE_INIT);
        assert!(f3.iter().any(|f| f.frame_type == TYPE_SEG_DONE && f.seg_index == 1));
        assert_eq!(f3.last().unwrap().frame_type, TYPE_EOS);
        let warm_parts: Vec<&ParsedMediaFrame> =
            f3.iter().filter(|f| f.frame_type == TYPE_PART).collect();
        assert!(!warm_parts.is_empty());
        assert!(
            warm_parts[0].start_us >= 1_950_000 && warm_parts[0].start_us <= 2_100_000,
            "warm window 2 start_us should anchor near 2.0s, got {}",
            warm_parts[0].start_us
        );
        let mut prev_start = i64::MIN;
        for p in &warm_parts {
            assert!(p.start_us > prev_start, "warm window 2 PTS must be strictly monotonic");
            prev_start = p.start_us;
        }
    }
}
