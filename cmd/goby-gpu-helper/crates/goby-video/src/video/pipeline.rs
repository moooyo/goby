use std::ffi::{c_int, c_void};
use std::fs::File;
use std::ptr;
use std::sync::Arc;

use goby_audio::AudioPipe;
use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, mktag_hvc1, rational, to_cstring,
    AvCodecCtx, AvDict, AvFilterGraph, AvFormatInput, AvFormatOutput, AvFrame, AvPacket,
};
use crate::hw::{
    hw_get_format, is_hw_backend_name, parse_hw_backend_type, HwDecodeOpaque, PersistentHwState,
};
use crate::session::{CachedStreamSession, StreamSessionKey};

use super::bitmap_sub::BitmapSubtitleBurner;
use super::encoder::{resolve_video_encoder_name, VideoEncPipe};
use super::filters::{
    build_hdr_tonemap_cpu_filter_descr, can_run_vulkan_hdr, configure_filter_graph,
    has_bitmap_subtitle_burn, has_unsupported_filter_graph, is_dolby_vision_source,
    is_hdr10_compat_dolby_vision, should_preserve_hdr, should_tonemap_before_bitmap_burn,
};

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

/// Returns the shorter initial moof+mdat fragment duration (250ms for standard
/// 500ms chunking) so the first decodable video frame reaches the player in
/// half the time on both cold VOD start and seek, while subsequent chunks keep
/// the steady-state `chunk_ms` cadence on the deterministic grid.
pub fn resolve_first_chunk_duration_ms(chunk_ms: i64) -> i64 {
    if chunk_ms >= 400 {
        (chunk_ms / 2).clamp(200, 250)
    } else {
        chunk_ms
    }
}

fn write_output_header(
    ofmt: *mut ffi::AVFormatContext,
    container: &str,
    chunk_ms: i64,
) -> c_int {
    let mut mux_opts = AvDict::new();
    let is_mp4 = container.is_empty() || container.eq_ignore_ascii_case("mp4");
    if is_mp4 {
        if chunk_ms > 0 {
            mux_opts.set(
                "movflags",
                "frag_custom+empty_moov+default_base_moof+frag_discont",
            );
            unsafe {
                (*ofmt).flush_packets = 1;
            }
        } else {
            mux_opts.set(
                "movflags",
                "frag_keyframe+empty_moov+delay_moov+default_base_moof+frag_discont",
            );
        }
    } else {
        unsafe {
            (*ofmt).flush_packets = 1;
        }
    }
    unsafe { ffi::avformat_write_header(ofmt, mux_opts.as_mut_ptr_ptr()) }
}

/// Tier 3: `window_cmaf` execution (SW & zero-copy GPU VA-API / NVENC / QSV / VideoToolbox + Vulkan HDR).
pub fn run_window_cmaf(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    in_file: Option<File>,
    out_file: File,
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
    let allow_vk_hdr = can_run_vulkan_hdr(job, hw);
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
    if (job.filter_backend.eq_ignore_ascii_case("vulkan") && !allow_vk_hdr)
        || has_unsupported_filter_graph(&job.filter_graph, allow_vk_hdr)
    {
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
    // Force software video decode for bitmap subtitle burn-in so decoded frames
    // are immediately CPU-writable YUV without extra HW download round-trips,
    // while keeping hardware encode (`use_hw_encode`) intact via `hwupload`.
    let want_hw_decode = !burn_bitmap && is_hw_backend_name(&job.decode_backend);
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

    let output_fmt = match job.output_container.trim().to_ascii_lowercase().as_str() {
        "mkv" | "matroska" => "matroska",
        "webm" => "webm",
        _ => "mp4",
    };
    let session_key = StreamSessionKey::from_job(job, in_file.as_ref(), output_fmt);

    let framing = if output_fmt == "mp4"
        && !job.mode.eq_ignore_ascii_case("progressive")
        && !job
            .output_framing
            .eq_ignore_ascii_case(goby_mediaframe::FRAMING_RAW_FMP4)
    {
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
        Some(goby_mediaframe::MediaFrameConfig {
            stream_epoch: job.stream_epoch,
            grid_duration_ms: grid_ms,
            anchor_start_ms: job.start_ms,
            start_sequence: 0,
            start_segment: start_seg,
            schedule: Vec::new(),
            track_flags: goby_mediaframe::FLAG_VIDEO,
        })
    } else {
        None
    };

    let mut ofmt = match AvFormatOutput::open_container_framed(output_fmt, out_file, cancel, framing) {
        Ok(o) => o,
        Err(res) => return res,
    };

    // Fast path: check out a matching warm CachedStreamSession to skip
    // avformat_open_input, avformat_find_stream_info, and all avcodec_open2 calls.
    let mut reused_session = false;
    let mut header_written = false;
    let mut vp = VideoEncPipe::new(hw);

    let (mut ifmt, vidx, in_vstream, mut vdec_ctx, hw_dec_op, mut ap) =
        if let Some(mut sess) = session_key.as_ref().and_then(|k| hw.take_cached_stream(k)) {
            let mut attached = false;
            if let Some(v_out) =
                sess.attach_video_out_stream(ofmt.as_mut_ptr(), vcodec, mktag_hvc1())
            {
                if sess.audio.prepare_for_seek(job, ofmt.as_mut_ptr()).is_ok() {
                    if let (Some(vgraph), Some(venc_ctx)) =
                        (sess.vgraph.take(), sess.venc_ctx.take())
                    {
                        vp.attach_cached_session(
                            job,
                            sess.in_vstream,
                            v_out,
                            vgraph,
                            venc_ctx,
                            sess.dec_frames_epoch,
                            sess.venc_last_internal_pts,
                            sess.venc_name,
                            sess.venc_use_hw,
                        );
                        sess.ifmt.reset_for_seek();
                        unsafe {
                            ffi::avcodec_flush_buffers(sess.vdec_ctx.as_mut_ptr());
                        }
                        let herr =
                            write_output_header(ofmt.as_mut_ptr(), output_fmt, vp.chunk_ms);
                        if herr >= 0 {
                            ofmt.flush_pb();
                            header_written = true;
                            reused_session = true;
                            attached = true;
                        }
                    }
                }
            }
            if attached {
                drop(in_file);
                (
                    sess.ifmt,
                    sess.vidx,
                    sess.in_vstream,
                    sess.vdec_ctx,
                    sess._vdec_opaque,
                    sess.audio,
                )
            } else {
                // Header/attach failed on reused output; bail cleanly without reusing.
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
            let mut ifmt = match AvFormatInput::open(job, in_file, cancel) {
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

            // Reserve stream 0 for video before adding optional audio track (stream 1).
            vp.out_stream = unsafe { ffi::avformat_new_stream(ofmt.as_mut_ptr(), ptr::null()) };
            if vp.out_stream.is_null() {
                return JobResult::error("oom", false, "failed to allocate output video stream");
            }

            // Optional audio track in window_cmaf (enabled only if audio_codec && audio_stream_index >= 0).
            let audio_idx = job.audio_stream_index.unwrap_or(-1);
            let ap = if !job.audio_codec.is_empty() && audio_idx >= 0 {
                match AudioPipe::init(
                    job,
                    audio_idx,
                    &job.audio_codec,
                    ifmt.as_mut_ptr(),
                    ofmt.as_mut_ptr(),
                    false,
                ) {
                    Ok(pipe) => pipe,
                    Err(res) => return res,
                }
            } else {
                AudioPipe::disabled()
            };

            (ifmt, vidx, in_vstream, vdec_ctx, hw_dec_op, ap)
        };

    let res = run_window_cmaf_body(
        job,
        hw,
        output_fmt,
        enc_name,
        use_hw_encode,
        allow_vk_hdr,
        burn_bitmap,
        reused_session,
        header_written,
        &mut ifmt,
        &mut ofmt,
        vidx,
        in_vstream,
        &mut vdec_ctx,
        &mut vp,
        &mut ap,
        cancel,
    );

    // Return the warm stateful session back to PersistentHwState on clean cancel
    // or non-drained completion so consecutive seeks skip demuxer & codec reopen.
    if (res.ok || res.canceled) && !cancel.is_shutdown() {
        if let Some(key) = session_key {
            if ifmt.is_seekable() && ap.can_reuse_for_session() {
                if let Some((vgraph, venc_ctx, dec_epoch, last_pts, vname, vhw)) =
                    vp.take_for_session()
                {
                    hw.return_cached_stream(CachedStreamSession {
                        key,
                        venc_ctx: Some(venc_ctx),
                        venc_last_internal_pts: last_pts,
                        venc_name: vname,
                        venc_use_hw: vhw,
                        vgraph: Some(vgraph),
                        dec_frames_epoch: dec_epoch,
                        audio: ap,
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

/// Pre-blend HDR->SDR tone-mapping graph used exclusively when bitmap subtitle
/// burn-in (`BitmapSubtitleBurner`) is active on an HDR/DoVi source being
/// tone-mapped to SDR. Running tone-mapping before blending guarantees BT.709
/// SDR subtitle pixels are composited onto SDR frames rather than raw 10-bit
/// PQ/HLG/Dolby Vision pixels.
struct HdrTonemapPreBlend {
    _graph: AvFilterGraph,
    src_ctx: *mut ffi::AVFilterContext,
    sink_ctx: *mut ffi::AVFilterContext,
    src_tb: ffi::AVRational,
}

impl HdrTonemapPreBlend {
    #[allow(clippy::too_many_arguments)]
    fn init(
        hw: &PersistentHwState,
        job: &JobStartPayload,
        ifmt: *mut ffi::AVFormatContext,
        in_vstream: *mut ffi::AVStream,
        first_frame: *const ffi::AVFrame,
        use_hw_encode: bool,
        use_vulkan_hdr: bool,
    ) -> Result<Self, JobResult> {
        let dst_depth = if job.target_bit_depth == 10 { 10 } else { 8 };
        let dst_cpu_fmt = if use_hw_encode {
            if dst_depth == 10 {
                "p010le"
            } else {
                "nv12"
            }
        } else if dst_depth == 10 {
            "yuv420p10le"
        } else {
            "yuv420p"
        };

        let (
            frame_w,
            frame_h,
            frame_fmt,
            frame_hw_frames,
            src_tb,
            src_sar,
            src_fr,
            color_space,
            color_range,
        ) = unsafe {
            let f = &*first_frame;
            let par = &*(*in_vstream).codecpar;
            (
                f.width,
                f.height,
                f.format,
                f.hw_frames_ctx,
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
            )
        };

        let target_w = job.target_width;
        let target_h = job.target_height;
        let need_scale =
            target_w > 0 && target_h > 0 && (target_w != frame_w || target_h != frame_h);
        let descr = build_hdr_tonemap_cpu_filter_descr(
            job,
            use_vulkan_hdr,
            need_scale,
            target_w,
            target_h,
            dst_cpu_fmt,
        );
        let graph_threads = if job.threads > 0 { job.threads } else { 2 };

        let (graph, src_ctx, sink_ctx) = configure_filter_graph(
            hw,
            &descr,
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

        Ok(Self {
            _graph: graph,
            src_ctx,
            sink_ctx,
            src_tb,
        })
    }
}

#[allow(clippy::too_many_arguments)]
fn composite_and_encode_frame(
    job: &JobStartPayload,
    output_fmt: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    ifmt: &mut AvFormatInput,
    ofmt: &mut AvFormatOutput,
    in_vstream: *mut ffi::AVStream,
    vp: &mut VideoEncPipe<'_>,
    ap: &mut AudioPipe,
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
    let nopts = av_nopts();
    if !vp.initialized {
        vp.init(
            job,
            ifmt.as_mut_ptr(),
            in_vstream,
            ofmt.as_mut_ptr(),
            frame as *const ffi::AVFrame,
            enc_name,
            use_hw_encode,
        )?;
        let herr = write_output_header(ofmt.as_mut_ptr(), output_fmt, vp.chunk_ms);
        if herr < 0 {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(vp.encoded_frames));
            }
            return Err(JobResult::error(
                "mux_header_failed",
                true,
                format!("avformat_write_header failed: {}", av_err_string(herr)),
            ));
        }
        ofmt.flush_pb();
        *header_written = true;
        if ap.enabled {
            let aerr = ap.flush_pending(ofmt.as_mut_ptr());
            if aerr < 0 {
                if cancel.is_canceled_or_shutdown() {
                    return Err(JobResult::canceled(vp.encoded_frames));
                }
                return Err(JobResult::error(
                    "mux_write_failed",
                    false,
                    "failed flushing pending audio packets",
                ));
            }
        }
    }

    if let Some(burner) = sub_burner {
        if frame_us != nopts {
            burner.composite_onto_frame(frame, frame_us);
        }
    }

    let perr = vp.push_frame_to_graph(frame);
    if perr < 0 {
        return Err(JobResult::error(
            "filter_failed",
            true,
            format!("buffersrc_add_frame failed: {}", av_err_string(perr)),
        ));
    }

    let eerr = vp.pull_and_encode(
        job,
        ofmt.as_mut_ptr(),
        vfilt_frame,
        venc_pkt,
        target_start_us,
        rel_origin_set,
        rel_origin_us,
        video_reached_end,
        cancel,
    );
    if eerr < 0 {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(vp.encoded_frames));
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
fn drain_tonemap_pipe(
    tm: &mut HdrTonemapPreBlend,
    tm_frame: &mut AvFrame,
    fallback_frame_us: i64,
    job: &JobStartPayload,
    output_fmt: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    ifmt: &mut AvFormatInput,
    ofmt: &mut AvFormatOutput,
    in_vstream: *mut ffi::AVStream,
    vp: &mut VideoEncPipe<'_>,
    ap: &mut AudioPipe,
    sub_burner: Option<&BitmapSubtitleBurner>,
    vfilt_frame: *mut ffi::AVFrame,
    venc_pkt: *mut ffi::AVPacket,
    header_written: &mut bool,
    target_start_us: i64,
    rel_origin_set: &mut bool,
    rel_origin_us: &mut i64,
    video_reached_end: &mut bool,
    cancel: &CancelState,
) -> Result<(), JobResult> {
    let eagain = av_err_eagain();
    let eof = av_err_eof();
    let nopts = av_nopts();
    let tm_sink_tb = unsafe { ffi::av_buffersink_get_time_base(tm.sink_ctx) };

    loop {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(vp.encoded_frames));
        }
        let rerr = unsafe { ffi::av_buffersink_get_frame(tm.sink_ctx, tm_frame.as_mut_ptr()) };
        if rerr == eagain || rerr == eof {
            return Ok(());
        }
        if rerr < 0 {
            return Err(JobResult::error(
                "filter_failed",
                true,
                format!("hdr tonemap buffersink failed: {}", av_err_string(rerr)),
            ));
        }

        let tm_pts = unsafe { (*tm_frame.as_ptr()).pts };
        let tm_frame_us = if tm_pts != nopts {
            unsafe { ffi::av_rescale_q(tm_pts, tm_sink_tb, rational(1, 1_000_000)) }
        } else {
            fallback_frame_us
        };
        if tm_pts != nopts && (tm_sink_tb.num != tm.src_tb.num || tm_sink_tb.den != tm.src_tb.den) {
            unsafe {
                (*tm_frame.as_mut_ptr()).pts = ffi::av_rescale_q(tm_pts, tm_sink_tb, tm.src_tb);
            }
        }

        let res = composite_and_encode_frame(
            job,
            output_fmt,
            enc_name,
            use_hw_encode,
            ifmt,
            ofmt,
            in_vstream,
            vp,
            ap,
            sub_burner,
            tm_frame.as_mut_ptr(),
            tm_frame_us,
            vfilt_frame,
            venc_pkt,
            header_written,
            target_start_us,
            rel_origin_set,
            rel_origin_us,
            video_reached_end,
            cancel,
        );
        tm_frame.unref();
        res?;
        if *video_reached_end {
            return Ok(());
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn run_window_cmaf_body(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    output_fmt: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    allow_vk_hdr: bool,
    burn_bitmap: bool,
    reused_session: bool,
    mut header_written: bool,
    ifmt: &mut AvFormatInput,
    ofmt: &mut AvFormatOutput,
    vidx: i32,
    in_vstream: *mut ffi::AVStream,
    vdec_ctx: &mut AvCodecCtx,
    vp: &mut VideoEncPipe<'_>,
    ap: &mut AudioPipe,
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
    let tonemap_before_bitmap = sub_burner.is_some() && should_tonemap_before_bitmap_burn(job);
    let mut tm_pipe: Option<HdrTonemapPreBlend> = None;
    let mut tm_frame: Option<AvFrame> = if tonemap_before_bitmap {
        match AvFrame::alloc() {
            Some(f) => Some(f),
            None => {
                return JobResult::error("oom", false, "failed to allocate tonemap frame buffer")
            }
        }
    } else {
        None
    };

    let nopts = av_nopts();
    let is_seekable = ifmt.is_seekable();
    let start_time = unsafe { (*ifmt.as_mut_ptr()).start_time };
    let mut base_us = if start_time != nopts { start_time } else { 0 };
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
        }
        trim_enabled = job.start_ms > 0;
        target_start_us = base_us + job.start_ms.max(0) * 1000;
    } else if !is_seekable && job.pre_roll_ms > 0 {
        trim_enabled = true;
        target_start_us = base_us + job.pre_roll_ms * 1000;
    }

    let (Some(mut pkt), Some(mut venc_pkt), Some(mut vdec_frame), Some(mut vfilt_frame)) = (
        AvPacket::alloc(),
        AvPacket::alloc(),
        AvFrame::alloc(),
        AvFrame::alloc(),
    ) else {
        return JobResult::error(
            "oom",
            false,
            "failed to allocate video packet/frame buffers",
        );
    };

    let eagain = av_err_eagain();
    let eof = av_err_eof();
    let mut first_ts_seen = start_time != nopts;
    let mut rel_origin_set = trim_enabled;
    let mut rel_origin_us = target_start_us;
    let mut video_reached_end = false;

    while !video_reached_end {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(vp.encoded_frames);
        }
        let err = unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) };
        if err == eof {
            break;
        }
        if err < 0 {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(vp.encoded_frames);
            }
            return JobResult::error(
                "read_failed",
                false,
                format!("av_read_frame failed: {}", av_err_string(err)),
            );
        }

        let stream_idx = unsafe { (*pkt.as_ptr()).stream_index };
        if stream_idx == vidx {
            if !first_ts_seen {
                let pkt_ts = unsafe {
                    let p = pkt.as_ptr();
                    if (*p).pts != nopts {
                        (*p).pts
                    } else {
                        (*p).dts
                    }
                };
                if pkt_ts != nopts {
                    first_ts_seen = true;
                    base_us = unsafe {
                        ffi::av_rescale_q(
                            pkt_ts,
                            (*in_vstream).time_base,
                            rational(1, 1_000_000),
                        )
                    };
                    target_start_us = if !is_seekable && job.pre_roll_ms > 0 {
                        base_us + job.pre_roll_ms * 1000
                    } else {
                        base_us
                    };
                    rel_origin_us = target_start_us;
                }
            }

            loop {
                let serr = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), pkt.as_ptr()) };
                let resend = serr == eagain;
                if serr < 0 && !resend {
                    pkt.unref();
                    return JobResult::error(
                        "video_decode_failed",
                        true,
                        format!("avcodec_send_packet failed: {}", av_err_string(serr)),
                    );
                }
                if !resend {
                    pkt.unref();
                }

                let mut got_frame = false;
                loop {
                    if cancel.is_canceled_or_shutdown() {
                        pkt.unref();
                        return JobResult::canceled(vp.encoded_frames);
                    }
                    let rerr = unsafe {
                        ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), vdec_frame.as_mut_ptr())
                    };
                    if rerr == eagain || rerr == eof {
                        break;
                    }
                    if rerr < 0 {
                        pkt.unref();
                        return JobResult::error(
                            "video_decode_failed",
                            true,
                            format!("avcodec_receive_frame failed: {}", av_err_string(rerr)),
                        );
                    }
                    got_frame = true;

                    let fts = unsafe {
                        let fp = vdec_frame.as_mut_ptr();
                        let t = if (*fp).best_effort_timestamp != nopts {
                            (*fp).best_effort_timestamp
                        } else {
                            (*fp).pts
                        };
                        (*fp).pts = t;
                        t
                    };

                    let frame_us = if fts != nopts {
                        unsafe {
                            ffi::av_rescale_q(fts, (*in_vstream).time_base, rational(1, 1_000_000))
                        }
                    } else {
                        nopts
                    };
                    if trim_enabled && frame_us != nopts && frame_us < target_start_us {
                        vdec_frame.unref();
                        continue;
                    }

                    if tonemap_before_bitmap {
                        if tm_pipe.is_none() {
                            match HdrTonemapPreBlend::init(
                                hw,
                                job,
                                ifmt.as_mut_ptr(),
                                in_vstream,
                                vdec_frame.as_ptr(),
                                use_hw_encode,
                                allow_vk_hdr,
                            ) {
                                Ok(pipe) => tm_pipe = Some(pipe),
                                Err(res) => {
                                    vdec_frame.unref();
                                    pkt.unref();
                                    return res;
                                }
                            }
                        }
                        let tm = tm_pipe.as_mut().unwrap();
                        let tperr = unsafe {
                            ffi::av_buffersrc_add_frame_flags(
                                tm.src_ctx,
                                vdec_frame.as_mut_ptr(),
                                (ffi::AV_BUFFERSRC_FLAG_KEEP_REF | ffi::AV_BUFFERSRC_FLAG_PUSH)
                                    as c_int,
                            )
                        };
                        vdec_frame.unref();
                        if tperr < 0 {
                            pkt.unref();
                            return JobResult::error(
                                "filter_failed",
                                true,
                                format!("hdr tonemap buffersrc failed: {}", av_err_string(tperr)),
                            );
                        }
                        if let Err(res) = drain_tonemap_pipe(
                            tm,
                            tm_frame.as_mut().unwrap(),
                            frame_us,
                            job,
                            output_fmt,
                            enc_name,
                            use_hw_encode,
                            ifmt,
                            ofmt,
                            in_vstream,
                            vp,
                            ap,
                            sub_burner.as_ref(),
                            vfilt_frame.as_mut_ptr(),
                            venc_pkt.as_mut_ptr(),
                            &mut header_written,
                            target_start_us,
                            &mut rel_origin_set,
                            &mut rel_origin_us,
                            &mut video_reached_end,
                            cancel,
                        ) {
                            pkt.unref();
                            return res;
                        }
                    } else {
                        let res = composite_and_encode_frame(
                            job,
                            output_fmt,
                            enc_name,
                            use_hw_encode,
                            ifmt,
                            ofmt,
                            in_vstream,
                            vp,
                            ap,
                            sub_burner.as_ref(),
                            vdec_frame.as_mut_ptr(),
                            frame_us,
                            vfilt_frame.as_mut_ptr(),
                            venc_pkt.as_mut_ptr(),
                            &mut header_written,
                            target_start_us,
                            &mut rel_origin_set,
                            &mut rel_origin_us,
                            &mut video_reached_end,
                            cancel,
                        );
                        vdec_frame.unref();
                        if let Err(err_res) = res {
                            pkt.unref();
                            return err_res;
                        }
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
        } else if ap.enabled && stream_idx == ap.in_stream_idx {
            if !first_ts_seen {
                let pkt_ts = unsafe {
                    let p = pkt.as_ptr();
                    if (*p).pts != nopts {
                        (*p).pts
                    } else {
                        (*p).dts
                    }
                };
                if pkt_ts != nopts {
                    first_ts_seen = true;
                    base_us = unsafe {
                        ffi::av_rescale_q(
                            pkt_ts,
                            (*ap.in_stream).time_base,
                            rational(1, 1_000_000),
                        )
                    };
                    target_start_us = if !is_seekable && job.pre_roll_ms > 0 {
                        base_us + job.pre_roll_ms * 1000
                    } else {
                        base_us
                    };
                    rel_origin_us = target_start_us;
                }
            }
            let aerr = ap.process_packet(
                pkt.as_mut_ptr(),
                ofmt.as_mut_ptr(),
                header_written,
                trim_enabled,
                target_start_us,
                job.start_ms,
                job.duration_ms,
                cancel,
            );
            pkt.unref();
            if aerr < 0 {
                if cancel.is_canceled_or_shutdown() {
                    return JobResult::canceled(vp.encoded_frames);
                }
                return JobResult::error(
                    "audio_encode_failed",
                    false,
                    format!("window audio encode failed: {}", av_err_string(aerr)),
                );
            }
        } else if let Some(burner) = sub_burner
            .as_mut()
            .filter(|b| stream_idx == b.stream_index())
        {
            burner.decode_packet(pkt.as_ptr(), burner.stream_time_base());
            pkt.unref();
        } else {
            pkt.unref();
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(vp.encoded_frames);
    }

    // Flush video decoder -> filter graph -> encoder.
    if !video_reached_end {
        unsafe {
            let _ = ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), ptr::null());
        }
        loop {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(vp.encoded_frames);
            }
            let rerr = unsafe {
                ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), vdec_frame.as_mut_ptr())
            };
            if rerr == eagain || rerr == eof || rerr < 0 {
                break;
            }

            let fts = unsafe {
                let fp = vdec_frame.as_mut_ptr();
                let t = if (*fp).best_effort_timestamp != nopts {
                    (*fp).best_effort_timestamp
                } else {
                    (*fp).pts
                };
                (*fp).pts = t;
                t
            };

            let frame_us = if fts != nopts {
                unsafe {
                    ffi::av_rescale_q(fts, (*in_vstream).time_base, rational(1, 1_000_000))
                }
            } else {
                nopts
            };
            if trim_enabled && frame_us != nopts && frame_us < target_start_us {
                vdec_frame.unref();
                continue;
            }
            if tonemap_before_bitmap {
                if tm_pipe.is_none() {
                    match HdrTonemapPreBlend::init(
                        hw,
                        job,
                        ifmt.as_mut_ptr(),
                        in_vstream,
                        vdec_frame.as_ptr(),
                        use_hw_encode,
                        allow_vk_hdr,
                    ) {
                        Ok(pipe) => tm_pipe = Some(pipe),
                        Err(res) => {
                            vdec_frame.unref();
                            return res;
                        }
                    }
                }
                let tm = tm_pipe.as_mut().unwrap();
                let tperr = unsafe {
                    ffi::av_buffersrc_add_frame_flags(
                        tm.src_ctx,
                        vdec_frame.as_mut_ptr(),
                        (ffi::AV_BUFFERSRC_FLAG_KEEP_REF | ffi::AV_BUFFERSRC_FLAG_PUSH) as c_int,
                    )
                };
                vdec_frame.unref();
                if tperr < 0 {
                    break;
                }
                let was_init = vp.initialized;
                if let Err(res) = drain_tonemap_pipe(
                    tm,
                    tm_frame.as_mut().unwrap(),
                    frame_us,
                    job,
                    output_fmt,
                    enc_name,
                    use_hw_encode,
                    ifmt,
                    ofmt,
                    in_vstream,
                    vp,
                    ap,
                    sub_burner.as_ref(),
                    vfilt_frame.as_mut_ptr(),
                    venc_pkt.as_mut_ptr(),
                    &mut header_written,
                    target_start_us,
                    &mut rel_origin_set,
                    &mut rel_origin_us,
                    &mut video_reached_end,
                    cancel,
                ) {
                    if !was_init || cancel.is_canceled_or_shutdown() {
                        return res;
                    }
                    break;
                }
                if video_reached_end {
                    break;
                }
            } else {
                let was_init = vp.initialized;
                let res = composite_and_encode_frame(
                    job,
                    output_fmt,
                    enc_name,
                    use_hw_encode,
                    ifmt,
                    ofmt,
                    in_vstream,
                    vp,
                    ap,
                    sub_burner.as_ref(),
                    vdec_frame.as_mut_ptr(),
                    frame_us,
                    vfilt_frame.as_mut_ptr(),
                    venc_pkt.as_mut_ptr(),
                    &mut header_written,
                    target_start_us,
                    &mut rel_origin_set,
                    &mut rel_origin_us,
                    &mut video_reached_end,
                    cancel,
                );
                vdec_frame.unref();
                if let Err(err_res) = res {
                    if !was_init || cancel.is_canceled_or_shutdown() {
                        return err_res;
                    }
                    break;
                }
                if video_reached_end {
                    break;
                }
            }
        }
    }

    // Flush the pre-blend HDR->SDR tone-map graph before draining VideoEncPipe.
    if !video_reached_end && !cancel.is_canceled_or_shutdown() {
        if let Some(ref mut tm) = tm_pipe {
            unsafe {
                let _ = ffi::av_buffersrc_add_frame_flags(tm.src_ctx, ptr::null_mut(), 0);
            }
            let _ = drain_tonemap_pipe(
                tm,
                tm_frame.as_mut().unwrap(),
                nopts,
                job,
                output_fmt,
                enc_name,
                use_hw_encode,
                ifmt,
                ofmt,
                in_vstream,
                vp,
                ap,
                sub_burner.as_ref(),
                vfilt_frame.as_mut_ptr(),
                venc_pkt.as_mut_ptr(),
                &mut header_written,
                target_start_us,
                &mut rel_origin_set,
                &mut rel_origin_us,
                &mut video_reached_end,
                cancel,
            );
        }
    }

    if vp.initialized && !cancel.is_canceled_or_shutdown() {
        if !video_reached_end {
            if vp.owns_graph() {
                unsafe {
                    let _ = ffi::av_buffersrc_add_frame_flags(vp.src_ctx, ptr::null_mut(), 0);
                }
            }
            let pull_rc = vp.pull_and_encode(
                job,
                ofmt.as_mut_ptr(),
                vfilt_frame.as_mut_ptr(),
                venc_pkt.as_mut_ptr(),
                target_start_us,
                &mut rel_origin_set,
                &mut rel_origin_us,
                &mut video_reached_end,
                cancel,
            );
            if pull_rc < 0 && !cancel.is_canceled_or_shutdown() {
                vp.filter_failed = true;
            }
        }
        vp.enc_drained = true;
        unsafe {
            let _ = ffi::avcodec_send_frame(vp.enc_ctx.as_mut().unwrap().as_mut_ptr(), ptr::null());
        }
        let derr = vp.drain_encoder(ofmt.as_mut_ptr(), venc_pkt.as_mut_ptr(), cancel);
        if derr < 0 && !cancel.is_canceled_or_shutdown() {
            return JobResult::error(
                "video_flush_failed",
                false,
                format!("video flush failed: {}", av_err_string(derr)),
            );
        }
        if derr >= 0 && !cancel.is_canceled_or_shutdown() {
            vp.try_reset_drained_encoder();
        }
    }

    if header_written && ap.enabled && !cancel.is_canceled_or_shutdown() {
        let aerr = ap.flush(
            ofmt.as_mut_ptr(),
            true,
            trim_enabled,
            target_start_us,
            cancel,
        );
        if aerr < 0 && !cancel.is_canceled_or_shutdown() {
            return JobResult::error(
                "audio_flush_failed",
                false,
                format!("audio flush failed: {}", av_err_string(aerr)),
            );
        }
    }

    if header_written && !cancel.is_canceled_or_shutdown() {
        let terr = unsafe { ffi::av_write_trailer(ofmt.as_mut_ptr()) };
        if terr < 0 && !cancel.is_canceled_or_shutdown() {
            return JobResult::error(
                "mux_trailer_failed",
                false,
                format!("av_write_trailer failed: {}", av_err_string(terr)),
            );
        }
        ofmt.flush_pb();
        ofmt.finish_framing();
    }

    let frames = vp.encoded_frames;
    if cancel.is_canceled_or_shutdown() {
        JobResult::canceled(frames)
    } else if ofmt.write_failed() {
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
