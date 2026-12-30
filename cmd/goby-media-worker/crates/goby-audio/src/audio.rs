use std::ffi::{c_int, c_void};
use std::fs::File;
use std::ptr;
use std::sync::Arc;
use std::time::Instant;

use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_enomem, av_err_eof, av_err_exit, av_err_string, av_err_unknown, av_nopts,
    codec_supports_encoder_flush, ffi, rational, to_cstring, AvAudioFifo, AvChannelLayout,
    AvCodecCtx, AvDict, AvFormatInput, AvFrame, AvPacket, AvSamplesBuf, OpenInput, SwrCtx,
    AVIO_RANDOM_SEEK_BUF_SIZE,
};
use goby_mediaframe::{CmafFileOutput, Codec, MediaFrameConfig, SampleInput, TrackConfig, NOPTS};

use crate::session::{
    AudioEncoderKey, AudioSessionCache, AudioSessionKey, CachedAudioEncoderState,
    CachedAudioSession,
};

const DOWNMIX_CENTER_MIX_LEVEL: f64 = 0.70710678;
const DOWNMIX_SURROUND_MIX_LEVEL: f64 = 0.70710678;
const DOWNMIX_LFE_MIX_LEVEL: f64 = 0.5;
const DOWNMIX_REMATRIX_MAXVAL: f64 = 1.0;

/// Returns a channel-scaled default audio bitrate in bits/s when no explicit
/// bitrate (`audio_bitrate_bps <= 0`) is requested.
pub(crate) fn default_audio_bitrate_bps(is_opus: bool, channels: i32) -> i64 {
    let ch = if channels <= 0 { 2 } else { channels };
    if is_opus {
        match ch {
            ..=2 => 128_000,
            3..=4 => 192_000,
            5..=6 => 256_000,
            _ => 384_000,
        }
    } else {
        match ch {
            ..=2 => 192_000,
            3..=4 => 256_000,
            5..=6 => 384_000,
            _ => 512_000,
        }
    }
}

/// Configures dialogue-preserving, clip-safe downmix matrix options on an
/// uninitialized `SwrContext` whenever downmixing multi-channel (`> 2ch`)
/// input to stereo (`2ch`).
unsafe fn configure_swr_downmix_opts(
    swr: *mut ffi::SwrContext,
    in_channels: c_int,
    out_channels: c_int,
) -> c_int {
    if in_channels <= 2 || out_channels != 2 {
        return 0;
    }
    let opts: [(&str, f64); 4] = [
        ("center_mix_level", DOWNMIX_CENTER_MIX_LEVEL),
        ("surround_mix_level", DOWNMIX_SURROUND_MIX_LEVEL),
        ("lfe_mix_level", DOWNMIX_LFE_MIX_LEVEL),
        ("rematrix_maxval", DOWNMIX_REMATRIX_MAXVAL),
    ];
    for (name, val) in opts {
        let Some(cname) = to_cstring(name) else {
            continue;
        };
        let rc = ffi::av_opt_set_double(swr as *mut c_void, cname.as_ptr(), val, 0);
        if rc < 0 {
            return rc;
        }
    }
    0
}

unsafe fn decoder_input_pcm_params(
    dec_ptr: *const ffi::AVCodecContext,
) -> (i32, i32, ffi::AVSampleFormat) {
    let ch = if (*dec_ptr).ch_layout.nb_channels > 0 {
        (*dec_ptr).ch_layout.nb_channels
    } else {
        2
    };
    (ch, (*dec_ptr).sample_rate, (*dec_ptr).sample_fmt)
}

fn prealloc_enc_frame(
    enc_frame: &mut AvFrame,
    enc_ctx: *const ffi::AVCodecContext,
    frame_size: c_int,
    sample_fmt: ffi::AVSampleFormat,
    sample_rate: c_int,
) -> Result<c_int, JobResult> {
    unsafe {
        let fp = enc_frame.as_mut_ptr();
        ffi::av_frame_unref(fp);
        (*fp).nb_samples = frame_size;
        if ffi::av_channel_layout_copy(&mut (*fp).ch_layout, &(*enc_ctx).ch_layout) < 0 {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to copy audio encoder channel layout",
            ));
        }
        (*fp).format = sample_fmt as c_int;
        (*fp).sample_rate = sample_rate;
        if ffi::av_frame_get_buffer(fp, 0) < 0 {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to pre-allocate audio encoder frame buffer",
            ));
        }
    }
    Ok(frame_size)
}

/// Per-window audio transcode pipeline.
///
/// Field declaration order enforces safe libav teardown on error drop:
/// `dec_frame` / `enc_frame` / `enc_pkt` -> `conv_buf` -> `fifo`
/// -> `swr_ctx` / `swr_in_layout` -> `enc_ctx` -> `dec_ctx`.
struct AudioPipe {
    in_stream_idx: i32,
    in_time_base: ffi::AVRational,
    out_timescale: u32,
    enc_key: AudioEncoderKey,
    dec_frame: AvFrame,
    enc_frame: AvFrame,
    enc_frame_cap: c_int,
    enc_pkt: AvPacket,
    conv_buf: Option<AvSamplesBuf>,
    conv_cap: c_int,
    fifo: AvAudioFifo,
    swr_ctx: Option<SwrCtx>,
    swr_in_layout: Option<AvChannelLayout>,
    swr_in_sample_rate: c_int,
    swr_in_sample_fmt: ffi::AVSampleFormat,
    enc_ctx: AvCodecCtx,
    dec_ctx: Option<AvCodecCtx>,
    aenc_used: bool,
    frame_size: i32,
    start_ms: i64,
    pts_anchored: bool,
    pending_skip_out_samples: i64,
    next_pts: i64,
    total_samples: i64,
    max_samples: i64,
    reached_end: bool,
    encoded_frames: i64,
    first_sent_ts: Option<i64>,
    ts_shift_locked: bool,
    neg_ts_shift: i64,
    schedule_end_ms: Vec<i64>,
    schedule_slot: usize,
    slot_has_pkt: bool,
    frag_duration_ms: i64,
    next_frag_boundary_ticks: i64,
    has_unflushed_audio: bool,
}

impl AudioPipe {
    fn init(
        job: &JobStartPayload,
        audio_stream_index: i32,
        audio_codec: &str,
        ifmt: *mut ffi::AVFormatContext,
        existing_dec: Option<AvCodecCtx>,
        existing_enc: Option<CachedAudioEncoderState>,
    ) -> Result<Self, JobResult> {
        if audio_codec.is_empty() || audio_stream_index < 0 {
            return Err(JobResult::error(
                "invalid_request",
                true,
                "audio stream index or audio_codec missing",
            ));
        }

        let nb_streams = unsafe { (*ifmt).nb_streams };
        if (audio_stream_index as u32) >= nb_streams {
            return Err(JobResult::error(
                "invalid_stream",
                true,
                format!(
                    "audio_stream_index {} is not a valid audio stream",
                    audio_stream_index
                ),
            ));
        }

        let in_stream = unsafe { *(*ifmt).streams.add(audio_stream_index as usize) };
        let codec_type = unsafe { (*(*in_stream).codecpar).codec_type };
        if codec_type != ffi::AVMEDIA_TYPE_AUDIO {
            return Err(JobResult::error(
                "invalid_stream",
                true,
                format!(
                    "audio_stream_index {} is not a valid audio stream",
                    audio_stream_index
                ),
            ));
        }

        if audio_codec.eq_ignore_ascii_case("copy") {
            return Err(JobResult::error(
                "unsupported",
                true,
                "audio_cmaf does not support copy mode",
            ));
        }

        let threads = if job.threads > 0 { job.threads } else { 2 };

        let dec_ctx = if let Some(mut reused_dec) = existing_dec {
            unsafe {
                ffi::avcodec_flush_buffers(reused_dec.as_mut_ptr());
            }
            reused_dec
        } else {
            let in_codec_id = unsafe { (*(*in_stream).codecpar).codec_id };
            let dec = unsafe { ffi::avcodec_find_decoder(in_codec_id) };
            if dec.is_null() {
                return Err(JobResult::error(
                    "unsupported",
                    true,
                    format!("audio decoder not found for codec_id {}", in_codec_id as i32),
                ));
            }

            let mut dec_ctx = AvCodecCtx::alloc(dec).ok_or_else(|| {
                JobResult::error("oom", false, "failed to alloc audio decoder context")
            })?;
            let err = unsafe {
                ffi::avcodec_parameters_to_context(dec_ctx.as_mut_ptr(), (*in_stream).codecpar)
            };
            if err < 0 {
                return Err(JobResult::error(
                    "audio_init_failed",
                    true,
                    "audio parameters_to_context failed",
                ));
            }
            unsafe {
                (*dec_ctx.as_mut_ptr()).thread_count = threads;
            }
            let err = unsafe { ffi::avcodec_open2(dec_ctx.as_mut_ptr(), dec, ptr::null_mut()) };
            if err < 0 {
                return Err(JobResult::error(
                    "audio_init_failed",
                    true,
                    format!("open audio decoder failed: {}", av_err_string(err)),
                ));
            }
            dec_ctx
        };

        let in_time_base = unsafe { (*in_stream).time_base };
        Self::init_with_decoder(
            job,
            audio_stream_index,
            in_time_base,
            audio_codec,
            dec_ctx,
            existing_enc,
        )
    }

    fn init_from_raw(
        job: &JobStartPayload,
        raw: &RawAudioSourceSpec<'_>,
        audio_codec: &str,
    ) -> Result<Self, JobResult> {
        if audio_codec.eq_ignore_ascii_case("copy") {
            return Err(JobResult::error(
                "unsupported",
                true,
                "audio_cmaf does not support copy mode",
            ));
        }
        let dec = unsafe { ffi::avcodec_find_decoder(raw.codec_id) };
        if dec.is_null() {
            return Err(JobResult::error(
                "unsupported",
                true,
                format!("audio decoder not found for codec_id {}", raw.codec_id as i32),
            ));
        }
        let mut dec_ctx = AvCodecCtx::alloc(dec).ok_or_else(|| {
            JobResult::error("oom", false, "failed to alloc audio decoder context")
        })?;
        let threads = if job.threads > 0 { job.threads } else { 2 };
        unsafe {
            let dp = dec_ctx.as_mut_ptr();
            (*dp).sample_rate = raw.sample_rate.max(8000);
            ffi::av_channel_layout_default(&mut (*dp).ch_layout, raw.channels.max(1));
            (*dp).thread_count = threads;
            if !raw.extradata.is_empty() {
                let pad = ffi::AV_INPUT_BUFFER_PADDING_SIZE as usize;
                let mem = ffi::av_mallocz(raw.extradata.len() + pad) as *mut u8;
                if mem.is_null() {
                    return Err(JobResult::error("oom", false, "failed to alloc audio extradata"));
                }
                ptr::copy_nonoverlapping(raw.extradata.as_ptr(), mem, raw.extradata.len());
                (*dp).extradata = mem;
                (*dp).extradata_size = raw.extradata.len() as c_int;
            }
            let err = ffi::avcodec_open2(dp, dec, ptr::null_mut());
            if err < 0 {
                return Err(JobResult::error(
                    "audio_init_failed",
                    true,
                    format!("open audio decoder failed: {}", av_err_string(err)),
                ));
            }
        }
        Self::init_with_decoder(
            job,
            raw.stream_index,
            raw.time_base,
            audio_codec,
            dec_ctx,
            None,
        )
    }

    fn init_with_decoder(
        job: &JobStartPayload,
        audio_stream_index: i32,
        in_time_base: ffi::AVRational,
        audio_codec: &str,
        dec_ctx: AvCodecCtx,
        existing_enc: Option<CachedAudioEncoderState>,
    ) -> Result<Self, JobResult> {
        let (enc_name, is_opus) = if audio_codec.eq_ignore_ascii_case("aac") {
            ("aac", false)
        } else if audio_codec.eq_ignore_ascii_case("opus")
            || audio_codec.eq_ignore_ascii_case("libopus")
        {
            ("libopus", true)
        } else {
            return Err(JobResult::error(
                "unsupported",
                true,
                format!("unsupported audio_codec '{}'", audio_codec),
            ));
        };
        let threads = if job.threads > 0 { job.threads } else { 2 };

        let enc_cstr = to_cstring(enc_name).unwrap();
        let enc = unsafe { ffi::avcodec_find_encoder_by_name(enc_cstr.as_ptr()) };
        if enc.is_null() {
            return Err(JobResult::error(
                "unsupported",
                true,
                format!("audio encoder '{}' not available", enc_name),
            ));
        }

        let channels = if job.audio_channels > 0 {
            job.audio_channels
        } else {
            2
        };
        let desired_sr = if job.audio_sample_rate > 0 {
            job.audio_sample_rate
        } else {
            48000
        };
        let bitrate = if job.audio_bitrate_bps > 0 {
            job.audio_bitrate_bps
        } else {
            default_audio_bitrate_bps(is_opus, channels)
        };

        let query_ctx_ptr = existing_enc
            .as_ref()
            .filter(|c| c.enc_key.codec == enc_name)
            .and_then(|c| c.aenc_ctx.as_ref())
            .map(|ctx| ctx.as_ptr())
            .unwrap_or(ptr::null());
        let sample_rate =
            unsafe { ffi::goby_pick_audio_sample_rate(query_ctx_ptr, enc, desired_sr) };
        let sample_fmt = unsafe { ffi::goby_pick_audio_sample_fmt(query_ctx_ptr, enc) };

        let (in_channels, in_sample_rate, in_sample_fmt) =
            unsafe { decoder_input_pcm_params(dec_ctx.as_ptr()) };

        let desired_enc_key = AudioEncoderKey {
            codec: enc_name.to_string(),
            bitrate_bps: bitrate,
            channels,
            sample_rate,
            sample_fmt,
            in_channels,
            in_sample_rate,
            in_sample_fmt,
            downmix_stereo: in_channels > 2 && channels == 2,
            threads,
        };

        let (
            cached_aenc_ctx,
            cached_aenc_used,
            cached_swr,
            cached_swr_in_layout,
            cached_swr_in_sample_rate,
            cached_swr_in_sample_fmt,
            cached_fifo,
            cached_conv_buf,
            cached_conv_cap,
            cached_enc_frame,
            cached_enc_frame_cap,
        ) = match existing_enc.filter(|c| c.enc_key == desired_enc_key) {
            Some(c) => (
                c.aenc_ctx,
                c.aenc_used,
                c.swr,
                c.swr_in_layout,
                c.swr_in_sample_rate,
                c.swr_in_sample_fmt,
                c.fifo,
                c.conv_buf,
                c.conv_cap,
                c.enc_frame,
                c.enc_frame_cap,
            ),
            None => (
                None,
                false,
                None,
                None,
                0,
                ffi::AV_SAMPLE_FMT_NONE,
                None,
                None,
                0,
                None,
                0,
            ),
        };

        // Reuse the cached encoder context when it was never used (pristine) or
        // advertises AV_CODEC_CAP_ENCODER_FLUSH so avcodec_flush_buffers resets
        // both drained-EOF and internal delay/AFQ state cleanly.
        let reused_aenc_ctx = cached_aenc_ctx.and_then(|mut ctx| {
            if !cached_aenc_used {
                Some(ctx)
            } else if unsafe { codec_supports_encoder_flush(ctx.as_ptr()) } {
                unsafe {
                    ffi::avcodec_flush_buffers(ctx.as_mut_ptr());
                }
                Some(ctx)
            } else {
                None
            }
        });

        let enc_ctx = if let Some(ctx) = reused_aenc_ctx {
            ctx
        } else {
            let mut enc_ctx = AvCodecCtx::alloc(enc).ok_or_else(|| {
                JobResult::error("oom", false, "failed to alloc audio encoder context")
            })?;

            unsafe {
                let ctx = enc_ctx.as_mut_ptr();
                ffi::av_channel_layout_default(&mut (*ctx).ch_layout, channels);
                (*ctx).sample_rate = sample_rate;
                (*ctx).sample_fmt = sample_fmt;
                (*ctx).bit_rate = bitrate;
                (*ctx).time_base = rational(1, sample_rate);
                (*ctx).thread_count = threads;
                (*ctx).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;
            }

            let mut aopts = AvDict::new();
            if is_opus {
                aopts.set("vbr", "on");
            } else {
                aopts.set("profile", "aac_low");
            }
            let err =
                unsafe { ffi::avcodec_open2(enc_ctx.as_mut_ptr(), enc, aopts.as_mut_ptr_ptr()) };
            drop(aopts);
            if err < 0 {
                return Err(JobResult::error(
                    "audio_init_failed",
                    true,
                    format!(
                        "open audio encoder '{}' failed: {}",
                        enc_name,
                        av_err_string(err)
                    ),
                ));
            }
            enc_ctx
        };

        let (enc_tb, enc_frame_size, enc_nb_channels) = unsafe {
            (
                (*enc_ctx.as_ptr()).time_base,
                (*enc_ctx.as_ptr()).frame_size,
                (*enc_ctx.as_ptr()).ch_layout.nb_channels,
            )
        };

        let frame_size = if enc_frame_size > 0 {
            enc_frame_size
        } else {
            1024
        };

        let fifo = if let Some(mut reused_fifo) = cached_fifo {
            unsafe {
                ffi::av_audio_fifo_reset(reused_fifo.as_mut_ptr());
            }
            reused_fifo
        } else {
            AvAudioFifo::alloc(sample_fmt, enc_nb_channels, frame_size * 4).ok_or_else(|| {
                JobResult::error("oom", false, "failed to allocate audio FIFO buffer")
            })?
        };

        let (swr_ctx, swr_in_layout, swr_in_sample_rate, swr_in_sample_fmt) =
            if let Some(mut reused_swr) = cached_swr {
                // Re-initialize SwrContext so any residual delay/flushed state from
                // the previous window/seek is discarded while keeping configured
                // channel layouts, formats, and downmix matrix AVOptions intact.
                let init_err = unsafe { ffi::swr_init(reused_swr.as_mut_ptr()) };
                if init_err >= 0 {
                    (
                        Some(reused_swr),
                        cached_swr_in_layout,
                        cached_swr_in_sample_rate,
                        cached_swr_in_sample_fmt,
                    )
                } else {
                    (None, None, 0, ffi::AV_SAMPLE_FMT_NONE)
                }
            } else {
                (None, None, 0, ffi::AV_SAMPLE_FMT_NONE)
            };

        let (Some(dec_frame), Some(enc_pkt)) = (AvFrame::alloc(), AvPacket::alloc()) else {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to allocate audio pipeline buffers",
            ));
        };

        // Reuse the pre-allocated encoder input frame buffer whenever capacity
        // suffices; `encode_fifo` handles writability checks in place.
        let (enc_frame, enc_frame_cap) = if let Some(mut reused_frame) = cached_enc_frame {
            if cached_enc_frame_cap >= frame_size {
                (reused_frame, cached_enc_frame_cap)
            } else {
                let cap = prealloc_enc_frame(
                    &mut reused_frame,
                    enc_ctx.as_ptr(),
                    frame_size,
                    sample_fmt,
                    sample_rate,
                )?;
                (reused_frame, cap)
            }
        } else {
            let mut frame = AvFrame::alloc().ok_or_else(|| {
                JobResult::error("oom", false, "failed to allocate audio encoder frame")
            })?;
            let cap = prealloc_enc_frame(
                &mut frame,
                enc_ctx.as_ptr(),
                frame_size,
                sample_fmt,
                sample_rate,
            )?;
            (frame, cap)
        };

        let effective_start_ms = effective_audio_start_ms(job);
        let next_pts = unsafe {
            ffi::av_rescale_q(effective_start_ms * 1000, rational(1, 1_000_000), enc_tb)
        };
        let max_samples = if job.duration_ms > 0 {
            unsafe { ffi::av_rescale_q(job.duration_ms, rational(1, 1000), enc_tb) }
        } else {
            0
        };

        Ok(Self {
            in_stream_idx: audio_stream_index,
            in_time_base,
            out_timescale: enc_tb.den.max(1) as u32,
            enc_key: desired_enc_key,
            dec_frame,
            enc_frame,
            enc_frame_cap,
            enc_pkt,
            conv_buf: cached_conv_buf,
            conv_cap: cached_conv_cap,
            fifo,
            swr_ctx,
            swr_in_layout,
            swr_in_sample_rate,
            swr_in_sample_fmt,
            enc_ctx,
            dec_ctx: Some(dec_ctx),
            aenc_used: false,
            frame_size,
            start_ms: effective_start_ms,
            pts_anchored: false,
            pending_skip_out_samples: 0,
            next_pts,
            total_samples: 0,
            max_samples,
            reached_end: false,
            encoded_frames: 0,
            first_sent_ts: None,
            ts_shift_locked: false,
            neg_ts_shift: 0,
            schedule_end_ms: Vec::new(),
            schedule_slot: 0,
            slot_has_pkt: false,
            frag_duration_ms: 0,
            next_frag_boundary_ticks: av_nopts(),
            has_unflushed_audio: false,
        })
    }

    fn set_segment_schedule(&mut self, schedule: &[goby_helper_wire::SegmentWindow]) {
        self.schedule_end_ms = schedule.iter().map(|s| s.end_ms).collect();
        self.schedule_slot = 0;
        self.slot_has_pkt = false;
        self.frag_duration_ms = 0;
    }

    fn set_frag_duration_ms(&mut self, frag_ms: i64) {
        self.frag_duration_ms = frag_ms.max(0);
        self.next_frag_boundary_ticks = av_nopts();
        self.has_unflushed_audio = false;
    }

    fn track_config(&self) -> TrackConfig {
        let ep = self.enc_ctx.as_ptr();
        let (codec, sr, ch, br, extradata) = unsafe {
            let c = if (*ep).codec_id == ffi::AV_CODEC_ID_OPUS {
                Codec::Opus
            } else {
                Codec::Aac
            };
            let extra = if !(*ep).extradata.is_null() && (*ep).extradata_size > 0 {
                std::slice::from_raw_parts((*ep).extradata, (*ep).extradata_size as usize).to_vec()
            } else {
                Vec::new()
            };
            (
                c,
                (*ep).sample_rate.max(1) as u32,
                (*ep).ch_layout.nb_channels.max(1) as u16,
                (*ep).bit_rate.clamp(0, u32::MAX as i64) as u32,
                extra,
            )
        };
        let mut tc = TrackConfig::audio(codec, sr, ch);
        tc.timescale = self.out_timescale.max(1);
        tc.default_sample_duration = self.frame_size.max(0) as u32;
        tc.avg_bitrate = br;
        tc.max_bitrate = br;
        tc.codec_config = extradata;
        tc
    }

    /// Consumes this `AudioPipe`, returning the open input decoder context and
    /// warm output-side state (`swr`, `fifo`, `conv_buf`, `enc_frame`, and
    /// pristine or `AV_CODEC_CAP_ENCODER_FLUSH`-capable `aenc_ctx`) for
    /// `CachedAudioSession` reuse.
    fn into_cached_parts(self) -> (Option<AvCodecCtx>, Option<CachedAudioEncoderState>) {
        let Self {
            mut enc_key,
            dec_frame,
            enc_frame,
            enc_frame_cap,
            enc_pkt,
            conv_buf,
            conv_cap,
            fifo,
            swr_ctx,
            swr_in_layout,
            swr_in_sample_rate,
            swr_in_sample_fmt,
            enc_ctx,
            dec_ctx,
            aenc_used,
            ..
        } = self;

        // Drop transient per-job scratch handles first.
        drop(dec_frame);
        drop(enc_pkt);

        if let Some(ref dc) = dec_ctx {
            let (in_channels, in_sample_rate, in_sample_fmt) =
                unsafe { decoder_input_pcm_params(dc.as_ptr()) };
            enc_key.in_channels = in_channels;
            enc_key.in_sample_rate = in_sample_rate;
            enc_key.in_sample_fmt = in_sample_fmt;
            enc_key.downmix_stereo = in_channels > 2 && enc_key.channels == 2;
        }

        let reusable_aenc = if !aenc_used || unsafe { codec_supports_encoder_flush(enc_ctx.as_ptr()) }
        {
            Some(enc_ctx)
        } else {
            // Drop drained/used non-flushable encoder before caching `enc_frame`
            // so any AVBufferRef held by the encoder is released immediately.
            drop(enc_ctx);
            None
        };

        let enc_state = CachedAudioEncoderState {
            enc_key,
            enc_frame: Some(enc_frame),
            enc_frame_cap,
            conv_buf,
            conv_cap,
            fifo: Some(fifo),
            swr: swr_ctx,
            swr_in_layout,
            swr_in_sample_rate,
            swr_in_sample_fmt,
            aenc_ctx: reusable_aenc,
            aenc_used,
        };

        (dec_ctx, Some(enc_state))
    }

    fn write_encoded_pkt(&mut self, cmaf: &mut CmafFileOutput, pkt: *mut ffi::AVPacket) -> c_int {
        let src_tb = unsafe { (*self.enc_ctx.as_ptr()).time_base };
        let dst_tb = rational(1, self.out_timescale.max(1) as i32);
        let nopts = av_nopts();

        unsafe {
            ffi::av_packet_rescale_ts(pkt, src_tb, dst_tb);
            let min_ts = if (*pkt).dts != nopts {
                (*pkt).dts
            } else {
                (*pkt).pts
            };
            if !self.ts_shift_locked && min_ts != nopts {
                self.ts_shift_locked = true;
                if let Some(expected_first_ts) = self.first_sent_ts {
                    // Compensate encoder priming delay (e.g. AAC 1024 samples, Opus 312 samples)
                    // uniformly on Window 0 and Window 1+ so schedule cutoffs and fragment tfdt
                    // align with zero inter-window overlap across all sample rates.
                    let priming = expected_first_ts.saturating_sub(min_ts);
                    if priming > 0 && priming <= self.out_timescale as i64 {
                        self.neg_ts_shift = priming;
                    }
                }
                if min_ts.saturating_add(self.neg_ts_shift) < 0 {
                    self.neg_ts_shift = min_ts.saturating_neg();
                }
            }
            if self.neg_ts_shift > 0 {
                if (*pkt).pts != nopts {
                    (*pkt).pts += self.neg_ts_shift;
                }
                if (*pkt).dts != nopts {
                    (*pkt).dts += self.neg_ts_shift;
                }
            }

            let dts_val = if (*pkt).dts != nopts {
                (*pkt).dts
            } else if (*pkt).pts != nopts {
                (*pkt).pts
            } else {
                0
            };
            let pts_val = if (*pkt).pts != nopts {
                (*pkt).pts
            } else {
                dts_val
            };
            let dur_val = if (*pkt).duration > 0 {
                (*pkt).duration
            } else {
                self.frame_size.max(0) as i64
            };
            let data = if !(*pkt).data.is_null() && (*pkt).size > 0 {
                std::slice::from_raw_parts((*pkt).data, (*pkt).size as usize)
            } else {
                &[]
            };

            let mut pkt_end_ms = 0i64;
            let has_sched = !self.schedule_end_ms.is_empty();
            if has_sched {
                let pkt_dts_ms = ffi::av_rescale_q(dts_val, dst_tb, rational(1, 1000));
                pkt_end_ms = ffi::av_rescale_q(dts_val + dur_val, dst_tb, rational(1, 1000));
                while self.slot_has_pkt
                    && self.schedule_slot + 1 < self.schedule_end_ms.len()
                    && pkt_dts_ms >= self.schedule_end_ms[self.schedule_slot]
                {
                    if cmaf.flush_fragment(Some(dts_val)).is_err() {
                        ffi::av_packet_unref(pkt);
                        return av_err_unknown();
                    }
                    self.schedule_slot += 1;
                    self.slot_has_pkt = false;
                }
            } else if self.frag_duration_ms > 0 {
                let frag_ticks =
                    ffi::av_rescale_q(self.frag_duration_ms, rational(1, 1000), dst_tb).max(1);
                if self.has_unflushed_audio
                    && self.next_frag_boundary_ticks != nopts
                    && dts_val >= self.next_frag_boundary_ticks
                {
                    if cmaf.flush_fragment(Some(dts_val)).is_err() {
                        ffi::av_packet_unref(pkt);
                        return av_err_unknown();
                    }
                    self.has_unflushed_audio = false;
                    while self.next_frag_boundary_ticks <= dts_val {
                        self.next_frag_boundary_ticks =
                            self.next_frag_boundary_ticks.saturating_add(frag_ticks);
                    }
                }
                if self.next_frag_boundary_ticks == nopts {
                    self.next_frag_boundary_ticks = dts_val.saturating_add(frag_ticks);
                }
            }

            let push_res = cmaf.push_sample(SampleInput {
                dts: if (*pkt).dts != nopts {
                    (*pkt).dts
                } else {
                    NOPTS
                },
                pts: if (*pkt).pts != nopts { pts_val } else { NOPTS },
                duration: dur_val.clamp(0, u32::MAX as i64) as u32,
                is_keyframe: true,
                data,
            });
            ffi::av_packet_unref(pkt);
            if push_res.is_err() {
                return av_err_unknown();
            }

            if has_sched {
                self.slot_has_pkt = true;
                if self.schedule_slot + 1 < self.schedule_end_ms.len()
                    && pkt_end_ms >= self.schedule_end_ms[self.schedule_slot]
                {
                    if cmaf.flush_fragment(Some(dts_val + dur_val)).is_err() {
                        return av_err_unknown();
                    }
                    self.schedule_slot += 1;
                    self.slot_has_pkt = false;
                }
            } else if self.frag_duration_ms > 0 {
                self.has_unflushed_audio = true;
            }
            0
        }
    }

    fn ensure_swr(&mut self, in_frame: *const ffi::AVFrame) -> c_int {
        let dec_ptr = self.dec_ctx.as_ref().unwrap().as_ptr();
        let enc_ptr = self.enc_ctx.as_ptr();

        let mut in_layout = AvChannelLayout::zeroed();
        unsafe {
            if (*in_frame).ch_layout.nb_channels > 0 {
                if ffi::av_channel_layout_copy(&mut in_layout.inner, &(*in_frame).ch_layout) < 0 {
                    return av_err_enomem();
                }
            } else if (*dec_ptr).ch_layout.nb_channels > 0 {
                if ffi::av_channel_layout_copy(&mut in_layout.inner, &(*dec_ptr).ch_layout) < 0 {
                    return av_err_enomem();
                }
            } else {
                ffi::av_channel_layout_default(&mut in_layout.inner, 2);
            }
        }

        let in_sr = unsafe {
            if (*in_frame).sample_rate > 0 {
                (*in_frame).sample_rate
            } else {
                (*dec_ptr).sample_rate
            }
        };
        let in_fmt = unsafe {
            if (*in_frame).format >= 0 {
                (*in_frame).format as ffi::AVSampleFormat
            } else {
                (*dec_ptr).sample_fmt
            }
        };

        // Reuse the existing SwrContext only when the decoded frame's channel
        // layout, sample rate, and sample format all match; otherwise cleanly
        // drop and rebuild so mid-stream layout transitions (e.g. 5.1 -> 2.0)
        // never feed mismatched buffers into libswresample.
        if self.swr_ctx.is_some()
            && self.swr_in_sample_rate == in_sr
            && self.swr_in_sample_fmt == in_fmt
            && self
                .swr_in_layout
                .as_ref()
                .map(|prev| unsafe {
                    ffi::av_channel_layout_compare(&prev.inner, &in_layout.inner) == 0
                })
                .unwrap_or(false)
        {
            return 0;
        }

        self.swr_ctx = None;
        self.swr_in_layout = None;
        self.swr_in_sample_rate = 0;
        self.swr_in_sample_fmt = ffi::AV_SAMPLE_FMT_NONE;

        let mut raw_swr: *mut ffi::SwrContext = ptr::null_mut();
        let err = unsafe {
            ffi::swr_alloc_set_opts2(
                &mut raw_swr,
                &(*enc_ptr).ch_layout,
                (*enc_ptr).sample_fmt,
                (*enc_ptr).sample_rate,
                &in_layout.inner,
                in_fmt,
                in_sr,
                0,
                ptr::null_mut(),
            )
        };
        if err < 0 {
            return err;
        }
        let mut swr = match SwrCtx::from_raw(raw_swr) {
            Some(s) => s,
            None => return av_err_enomem(),
        };

        let out_channels = unsafe { (*enc_ptr).ch_layout.nb_channels };
        let opt_err = unsafe {
            configure_swr_downmix_opts(swr.as_mut_ptr(), in_layout.inner.nb_channels, out_channels)
        };
        if opt_err < 0 {
            return opt_err;
        }

        let init_err = unsafe { ffi::swr_init(swr.as_mut_ptr()) };
        if init_err < 0 {
            return init_err;
        }
        self.swr_ctx = Some(swr);
        self.swr_in_layout = Some(in_layout);
        self.swr_in_sample_rate = in_sr;
        self.swr_in_sample_fmt = in_fmt;
        0
    }

    fn ensure_conv_buf(&mut self, min_samples: c_int) -> Result<*mut *mut u8, c_int> {
        if min_samples <= 0 {
            return Err(av_err_enomem());
        }
        if self.conv_buf.is_none() || min_samples > self.conv_cap {
            let (enc_ch, enc_fmt) = unsafe {
                let ep = self.enc_ctx.as_ptr();
                ((*ep).ch_layout.nb_channels, (*ep).sample_fmt)
            };
            let alloc_cap = min_samples
                .max(self.frame_size.saturating_mul(2))
                .max(1024);
            let buf = AvSamplesBuf::alloc(enc_ch, alloc_cap, enc_fmt)?;
            self.conv_buf = Some(buf);
            self.conv_cap = alloc_cap;
        }
        Ok(self.conv_buf.as_ref().unwrap().data)
    }

    fn drain_encoder(&mut self, cmaf: &mut CmafFileOutput, cancel: &CancelState) -> c_int {
        let eagain = av_err_eagain();
        let eof = av_err_eof();
        loop {
            if cancel.is_canceled_or_shutdown() {
                return av_err_exit();
            }
            let enc_ptr = self.enc_ctx.as_mut_ptr();
            let pkt_ptr = self.enc_pkt.as_mut_ptr();
            let err = unsafe { ffi::avcodec_receive_packet(enc_ptr, pkt_ptr) };
            if err == eagain || err == eof {
                return 0;
            }
            if err < 0 {
                return err;
            }
            let werr = self.write_encoded_pkt(cmaf, pkt_ptr);
            if werr < 0 {
                return werr;
            }
        }
    }

    fn encode_fifo(
        &mut self,
        cmaf: &mut CmafFileOutput,
        flush_partial: bool,
        cancel: &CancelState,
    ) -> c_int {
        loop {
            let avail = self.fifo.size();
            if !(avail >= self.frame_size || (flush_partial && avail > 0)) {
                break;
            }
            if cancel.is_canceled_or_shutdown() {
                return av_err_exit();
            }
            if self.max_samples > 0 && self.total_samples >= self.max_samples {
                self.reached_end = true;
                return 0;
            }
            let mut nb = avail.min(self.frame_size);
            if self.max_samples > 0 && self.total_samples + (nb as i64) > self.max_samples {
                nb = (self.max_samples - self.total_samples) as c_int;
                if nb <= 0 {
                    self.reached_end = true;
                    return 0;
                }
            }

            let enc_ptr = self.enc_ctx.as_mut_ptr();
            let frame_ptr = self.enc_frame.as_mut_ptr();
            let fifo_ptr = self.fifo.as_mut_ptr();

            unsafe {
                let need_alloc = (*frame_ptr).buf[0].is_null()
                    || nb > self.enc_frame_cap
                    || ffi::av_frame_is_writable(frame_ptr) == 0;
                if need_alloc {
                    let alloc_samples = self.frame_size.max(nb);
                    ffi::av_frame_unref(frame_ptr);
                    (*frame_ptr).nb_samples = alloc_samples;
                    if ffi::av_channel_layout_copy(
                        &mut (*frame_ptr).ch_layout,
                        &(*enc_ptr).ch_layout,
                    ) < 0
                    {
                        return av_err_enomem();
                    }
                    (*frame_ptr).format = (*enc_ptr).sample_fmt as c_int;
                    (*frame_ptr).sample_rate = (*enc_ptr).sample_rate;
                    let err = ffi::av_frame_get_buffer(frame_ptr, 0);
                    if err < 0 {
                        return err;
                    }
                    self.enc_frame_cap = alloc_samples;
                }
                (*frame_ptr).nb_samples = nb;
                if ffi::av_audio_fifo_read(
                    fifo_ptr,
                    (*frame_ptr).data.as_mut_ptr() as *mut *mut c_void,
                    nb,
                ) < nb
                {
                    return av_err_unknown();
                }
                (*frame_ptr).pts = self.next_pts;
                if self.first_sent_ts.is_none() {
                    let enc_tb = (*enc_ptr).time_base;
                    let dst_tb = rational(1, self.out_timescale.max(1) as i32);
                    self.first_sent_ts = Some(ffi::av_rescale_q(self.next_pts, enc_tb, dst_tb));
                }
            }

            self.next_pts += nb as i64;
            self.total_samples += nb as i64;
            self.encoded_frames += 1;

            self.aenc_used = true;
            let err = unsafe { ffi::avcodec_send_frame(enc_ptr, frame_ptr) };
            if err < 0 {
                return err;
            }
            let err = self.drain_encoder(cmaf, cancel);
            if err < 0 {
                return err;
            }
            if self.max_samples > 0 && self.total_samples >= self.max_samples {
                self.reached_end = true;
                return 0;
            }
        }
        0
    }

    fn feed_frame(
        &mut self,
        in_frame: *const ffi::AVFrame,
        cmaf: &mut CmafFileOutput,
        trim_enabled: bool,
        target_start_us: i64,
        cancel: &CancelState,
    ) -> c_int {
        let nopts = av_nopts();
        let dec_ptr = self.dec_ctx.as_ref().unwrap().as_ptr();
        let enc_ptr = self.enc_ctx.as_ptr();

        let (ts, in_sr, nb_samples) = unsafe {
            let mut t = (*in_frame).best_effort_timestamp;
            if t == nopts {
                t = (*in_frame).pts;
            }
            let sr = if (*in_frame).sample_rate > 0 {
                (*in_frame).sample_rate
            } else {
                (*dec_ptr).sample_rate
            };
            (t, sr, (*in_frame).nb_samples)
        };

        let mut frame_us = nopts;
        if ts != nopts {
            frame_us = unsafe {
                ffi::av_rescale_q(ts, self.in_time_base, rational(1, 1_000_000))
            };
            let dur_us = if in_sr > 0 && nb_samples > 0 {
                (nb_samples as i64) * 1_000_000 / (in_sr as i64)
            } else {
                0
            };
            if trim_enabled && frame_us + dur_us <= target_start_us {
                return 0;
            }
        }

        let err = self.ensure_swr(in_frame);
        if err < 0 {
            return err;
        }

        if !self.pts_anchored {
            self.pts_anchored = true;
            if frame_us != nopts {
                let mut rel_us = frame_us - target_start_us;
                let enc_tb = unsafe { (*enc_ptr).time_base };
                if trim_enabled && rel_us < 0 {
                    self.pending_skip_out_samples = unsafe {
                        ffi::av_rescale_q(-rel_us, rational(1, 1_000_000), enc_tb)
                    }
                    .max(0);
                    rel_us = 0;
                }
                let anchored_us = (self.start_ms * 1000 + rel_us).max(0);
                self.next_pts = unsafe {
                    ffi::av_rescale_q(anchored_us, rational(1, 1_000_000), enc_tb)
                };
            }
        }

        let swr_ptr = self.swr_ctx.as_mut().unwrap().as_mut_ptr();
        let enc_sr = unsafe { (*enc_ptr).sample_rate };
        let delay = unsafe { ffi::swr_get_delay(swr_ptr, in_sr as i64) };
        let out_cap = unsafe {
            ffi::av_rescale_rnd(
                delay + (nb_samples as i64),
                enc_sr as i64,
                in_sr as i64,
                ffi::AV_ROUND_UP,
            ) as c_int
        };
        if out_cap <= 0 {
            return 0;
        }

        let conv_data = match self.ensure_conv_buf(out_cap) {
            Ok(d) => d,
            Err(e) => return e,
        };
        let converted = unsafe {
            ffi::swr_convert(
                swr_ptr,
                conv_data,
                out_cap,
                (*in_frame).extended_data as *mut *const u8,
                nb_samples,
            )
        };
        if converted < 0 {
            return converted;
        }
        if converted > 0 {
            let fifo_ptr = self.fifo.as_mut_ptr();
            let want = unsafe { ffi::av_audio_fifo_size(fifo_ptr) + converted };
            if unsafe { ffi::av_audio_fifo_realloc(fifo_ptr, want) } < 0 {
                return av_err_enomem();
            }
            if unsafe {
                ffi::av_audio_fifo_write(fifo_ptr, conv_data as *mut *mut c_void, converted)
            } < converted
            {
                return av_err_unknown();
            }
            if self.pending_skip_out_samples > 0 {
                let avail = unsafe { ffi::av_audio_fifo_size(fifo_ptr) };
                let drain = self.pending_skip_out_samples.min(avail as i64) as c_int;
                if drain > 0 {
                    unsafe { ffi::av_audio_fifo_drain(fifo_ptr, drain) };
                    self.pending_skip_out_samples -= drain as i64;
                }
            }
        }

        self.encode_fifo(cmaf, false, cancel)
    }

    fn process_packet(
        &mut self,
        pkt: *mut ffi::AVPacket,
        cmaf: &mut CmafFileOutput,
        trim_enabled: bool,
        target_start_us: i64,
        cancel: &CancelState,
    ) -> c_int {
        if self.reached_end {
            return 0;
        }
        let eagain = av_err_eagain();
        let eof = av_err_eof();
        let dec_ptr = self.dec_ctx.as_mut().unwrap().as_mut_ptr();
        loop {
            let err = unsafe { ffi::avcodec_send_packet(dec_ptr, pkt) };
            let resend = err == eagain;
            if err < 0 && !resend {
                return err;
            }
            let mut got_frame = false;
            loop {
                if cancel.is_canceled_or_shutdown() {
                    return av_err_exit();
                }
                let frame_ptr = self.dec_frame.as_mut_ptr();
                let err = unsafe { ffi::avcodec_receive_frame(dec_ptr, frame_ptr) };
                if err == eagain || err == eof {
                    break;
                }
                if err < 0 {
                    return err;
                }
                got_frame = true;
                let ferr = self.feed_frame(frame_ptr, cmaf, trim_enabled, target_start_us, cancel);
                unsafe { ffi::av_frame_unref(frame_ptr) };
                if ferr < 0 {
                    return ferr;
                }
                if self.reached_end {
                    return 0;
                }
            }
            if !resend || !got_frame {
                return 0;
            }
        }
    }

    fn flush(
        &mut self,
        cmaf: &mut CmafFileOutput,
        trim_enabled: bool,
        target_start_us: i64,
        cancel: &CancelState,
    ) -> c_int {
        let eagain = av_err_eagain();
        let eof = av_err_eof();

        // Flush audio decoder.
        if !self.reached_end {
            let dec_ptr = self.dec_ctx.as_mut().unwrap().as_mut_ptr();
            unsafe {
                let _ = ffi::avcodec_send_packet(dec_ptr, ptr::null());
            }
            loop {
                if cancel.is_canceled_or_shutdown() {
                    return av_err_exit();
                }
                let frame_ptr = self.dec_frame.as_mut_ptr();
                let err = unsafe { ffi::avcodec_receive_frame(dec_ptr, frame_ptr) };
                if err == eagain || err == eof {
                    break;
                }
                if err < 0 {
                    return err;
                }
                let ferr = self.feed_frame(frame_ptr, cmaf, trim_enabled, target_start_us, cancel);
                unsafe { ffi::av_frame_unref(frame_ptr) };
                if ferr < 0 {
                    return ferr;
                }
                if self.reached_end {
                    break;
                }
            }
        }

        // Drain resampler delay buffer.
        if self.swr_ctx.is_some() && !self.reached_end {
            loop {
                if cancel.is_canceled_or_shutdown() {
                    return av_err_exit();
                }
                let out_cap = 1024;
                let conv_data = match self.ensure_conv_buf(out_cap) {
                    Ok(d) => d,
                    Err(e) => return e,
                };
                let swr_ptr = self.swr_ctx.as_mut().unwrap().as_mut_ptr();
                let got = unsafe {
                    ffi::swr_convert(swr_ptr, conv_data, out_cap, ptr::null_mut(), 0)
                };
                if got <= 0 {
                    break;
                }
                let fifo_ptr = self.fifo.as_mut_ptr();
                let want = unsafe { ffi::av_audio_fifo_size(fifo_ptr) + got };
                unsafe {
                    if ffi::av_audio_fifo_realloc(fifo_ptr, want) >= 0 {
                        let _ =
                            ffi::av_audio_fifo_write(fifo_ptr, conv_data as *mut *mut c_void, got);
                    }
                }
                if self.pending_skip_out_samples > 0 {
                    let avail = unsafe { ffi::av_audio_fifo_size(fifo_ptr) };
                    let drain = self.pending_skip_out_samples.min(avail as i64) as c_int;
                    if drain > 0 {
                        unsafe { ffi::av_audio_fifo_drain(fifo_ptr, drain) };
                        self.pending_skip_out_samples -= drain as i64;
                    }
                }
                let err = self.encode_fifo(cmaf, false, cancel);
                if err < 0 {
                    return err;
                }
                if self.reached_end {
                    break;
                }
            }
        }

        // Encode any remaining partial frame.
        if !self.reached_end {
            let err = self.encode_fifo(cmaf, true, cancel);
            if err < 0 {
                return err;
            }
        }

        // Flush audio encoder.
        self.aenc_used = true;
        let enc_ptr = self.enc_ctx.as_mut_ptr();
        let err = unsafe { ffi::avcodec_send_frame(enc_ptr, ptr::null()) };
        if err < 0 && err != eof {
            return err;
        }
        self.drain_encoder(cmaf, cancel)
    }
}

fn effective_audio_start_ms(job: &JobStartPayload) -> i64 {
    if job.start_ms > 0 {
        job.start_ms
    } else if let Some(first) = job.segment_schedule.first() {
        first.start_ms.max(0)
    } else {
        0
    }
}

fn build_audio_cmaf_framing(job: &JobStartPayload) -> MediaFrameConfig {
    let grid_ms = if job.grid_duration_ms > 0 {
        job.grid_duration_ms
    } else {
        4000
    };
    let anchor_ms = effective_audio_start_ms(job);
    let start_seg = if job.start_segment >= 0 {
        job.start_segment as u32
    } else {
        (anchor_ms.max(0) / grid_ms) as u32
    };
    MediaFrameConfig {
        stream_epoch: job.stream_epoch,
        grid_duration_ms: grid_ms,
        anchor_start_ms: anchor_ms,
        // Use canonical CHUNKED_SEQUENCE_STRIDE per-segment sequence numbers
        // (seg_index * CHUNKED_SEQUENCE_STRIDE + 1 + part_index) matching video pipeline
        // so chunked sequential and random-seek audio segments never collide.
        start_sequence: 0,
        start_segment: start_seg,
        schedule: job.segment_schedule.clone(),
        track_flags: goby_mediaframe::FLAG_AUDIO,
    }
}

/// Tier 2: standalone `audio_cmaf` transcode execution.
pub fn run_audio_cmaf(
    job: &JobStartPayload,
    audio_cache: &AudioSessionCache,
    in_file: Option<File>,
    out_file: File,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> JobResult {
    let session_key = AudioSessionKey::from_job(job, in_file.as_ref());
    let framing = build_audio_cmaf_framing(job);
    let mut cmaf = CmafFileOutput::new(out_file, arena_file, framing, cancel);

    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(0);
    }

    let audio_codec = if job.audio_codec.is_empty() {
        "aac"
    } else {
        job.audio_codec.as_str()
    };

    let mut reused_session = false;
    let (mut ifmt, audio_idx, mut ap) =
        if let Some(mut sess) = session_key
            .as_ref()
            .and_then(|k| audio_cache.take_matching(k))
        {
            drop(in_file);
            sess.ifmt.bind_cancel(cancel);
            sess.ifmt.reset_for_seek();
            let ap = match AudioPipe::init(
                job,
                sess.audio_idx,
                audio_codec,
                sess.ifmt.as_mut_ptr(),
                Some(sess.adec_ctx),
                sess.encoder,
            ) {
                Ok(pipe) => pipe,
                Err(res) => return res,
            };
            reused_session = true;
            (sess.ifmt, sess.audio_idx, ap)
        } else {
            // Bind the active job's CancelState through AvFormatInput's rebindable
            // CancelSlot so blocking disk/network FFmpeg calls interrupt immediately
            // on cancel/shutdown, then unbind before storing back in AudioSessionCache.
            let mut ifmt = match AvFormatInput::open_bounded_playback(
                OpenInput::new(&job.input_url, &job.input_format, in_file),
                AVIO_RANDOM_SEEK_BUF_SIZE,
                job.audio_stream_index,
                Some(ffi::AVMEDIA_TYPE_AUDIO),
                cancel,
            ) {
                Ok(i) => i,
                Err(res) => return res,
            };
            ifmt.hint_access_pattern(true);
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(0);
            }
            let audio_idx = job.audio_stream_index.unwrap_or_else(|| unsafe {
                ffi::av_find_best_stream(
                    ifmt.as_mut_ptr(),
                    ffi::AVMEDIA_TYPE_AUDIO,
                    -1,
                    -1,
                    ptr::null_mut(),
                    0,
                )
            });
            unsafe {
                let nb_streams = (*ifmt.as_mut_ptr()).nb_streams as usize;
                let streams = (*ifmt.as_mut_ptr()).streams;
                if !streams.is_null() {
                    for i in 0..nb_streams {
                        if i as c_int != audio_idx {
                            let st = *streams.add(i);
                            if !st.is_null() {
                                (*st).discard = ffi::AVDISCARD_ALL;
                            }
                        }
                    }
                }
            }
            let ap = match AudioPipe::init(
                job,
                audio_idx,
                audio_codec,
                ifmt.as_mut_ptr(),
                None,
                None,
            ) {
                Ok(pipe) => pipe,
                Err(res) => return res,
            };
            (ifmt, audio_idx, ap)
        };

    if let Err(e) = cmaf.set_track(ap.track_config()) {
        return JobResult::error("mux_init_failed", true, e);
    }

    let effective_start_ms = effective_audio_start_ms(job);
    let nopts = av_nopts();
    let is_seekable = ifmt.is_seekable();
    let start_time = unsafe { (*ifmt.as_mut_ptr()).start_time };
    let mut base_us = if start_time != nopts { start_time } else { 0 };
    let mut trim_enabled = false;
    let mut target_start_us = base_us;

    if is_seekable && (effective_start_ms > 0 || reused_session) {
        let mut seek_ms = effective_start_ms.max(0);
        if job.pre_roll_ms > 0 {
            seek_ms = if job.pre_roll_ms < seek_ms {
                seek_ms - job.pre_roll_ms
            } else {
                0
            };
        }
        if seek_ms > 0 || reused_session {
            let target_us = base_us + seek_ms * 1000;
            // Seek on the selected audio stream first so MP4/MOV audio seeks land
            // directly on the audio sample instead of snapping 2-10s back to a video IDR.
            let mut serr = unsafe {
                if ap.in_time_base.num > 0 && ap.in_time_base.den > 0 {
                    let target_ats =
                        ffi::av_rescale_q(target_us, rational(1, 1_000_000), ap.in_time_base);
                    ffi::av_seek_frame(
                        ifmt.as_mut_ptr(),
                        audio_idx,
                        target_ats,
                        ffi::AVSEEK_FLAG_BACKWARD as c_int,
                    )
                } else {
                    -1
                }
            };
            if serr < 0 {
                serr = unsafe {
                    ffi::av_seek_frame(
                        ifmt.as_mut_ptr(),
                        -1,
                        target_us,
                        ffi::AVSEEK_FLAG_BACKWARD as c_int,
                    )
                };
            }
            if serr < 0 && reused_session {
                return JobResult::error(
                    "seek_failed",
                    true,
                    format!("in-place audio av_seek_frame failed: {}", av_err_string(serr)),
                );
            }
        }
        trim_enabled = effective_start_ms > 0;
        target_start_us = base_us + effective_start_ms.max(0) * 1000;
    } else if !is_seekable && job.pre_roll_ms > 0 {
        trim_enabled = true;
        target_start_us = base_us + job.pre_roll_ms * 1000;
    }

    if !job.segment_schedule.is_empty() {
        ap.set_segment_schedule(&job.segment_schedule);
    } else {
        let frag_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        ap.set_frag_duration_ms(frag_ms);
    }

    if let Err(e) = cmaf.emit_init() {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(0);
        }
        return JobResult::error(
            "mux_header_failed",
            true,
            format!("emit CMAF audio init failed: {}", e),
        );
    }

    let Some(mut pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate AVPacket");
    };

    let eof = av_err_eof();
    let mut first_ts_seen = start_time != nopts || (is_seekable && effective_start_ms > 0);
    let mut early_res: Option<JobResult> = None;

    while !ap.reached_end {
        if cancel.is_canceled_or_shutdown() {
            early_res = Some(JobResult::canceled(ap.encoded_frames));
            break;
        }
        let err = unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) };
        if err == eof {
            break;
        }
        if err < 0 {
            if cancel.is_canceled_or_shutdown() {
                early_res = Some(JobResult::canceled(ap.encoded_frames));
                break;
            }
            return JobResult::error(
                "read_failed",
                false,
                format!("av_read_frame failed: {}", av_err_string(err)),
            );
        }

        let stream_index = unsafe { (*pkt.as_ptr()).stream_index };
        if stream_index != ap.in_stream_idx {
            pkt.unref();
            continue;
        }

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
                    ffi::av_rescale_q(pkt_ts, ap.in_time_base, rational(1, 1_000_000))
                };
                target_start_us = if !is_seekable && job.pre_roll_ms > 0 {
                    base_us + job.pre_roll_ms * 1000
                } else {
                    base_us
                };
            }
        }

        let perr = ap.process_packet(
            pkt.as_mut_ptr(),
            &mut cmaf,
            trim_enabled,
            target_start_us,
            cancel,
        );
        pkt.unref();
        if perr < 0 {
            if cancel.is_canceled_or_shutdown() {
                early_res = Some(JobResult::canceled(ap.encoded_frames));
                break;
            }
            if cmaf.write_failed() {
                return JobResult::error("output_write_failed", false, "output pipe write failed");
            }
            return JobResult::error(
                "audio_encode_failed",
                true,
                format!("audio transcode failed: {}", av_err_string(perr)),
            );
        }
    }

    let res = if let Some(r) = early_res {
        r
    } else if cancel.is_canceled_or_shutdown() {
        JobResult::canceled(ap.encoded_frames)
    } else {
        let ferr = ap.flush(&mut cmaf, trim_enabled, target_start_us, cancel);
        if ferr < 0 {
            if cancel.is_canceled_or_shutdown() {
                JobResult::canceled(ap.encoded_frames)
            } else if cmaf.write_failed() {
                return JobResult::error("output_write_failed", false, "output pipe write failed");
            } else {
                return JobResult::error(
                    "audio_flush_failed",
                    false,
                    format!("audio flush failed: {}", av_err_string(ferr)),
                );
            }
        } else {
            if !cancel.is_canceled_or_shutdown() {
                let _ = cmaf.finish();
            }
            if cancel.is_canceled_or_shutdown() {
                JobResult::canceled(ap.encoded_frames)
            } else if !cmaf.write_failed() {
                JobResult::success(ap.encoded_frames)
            } else {
                JobResult::error("output_write_failed", false, "output pipe write failed")
            }
        }
    };

    // Keep warm demuxer + audio decoder + resampler/FIFO/scratch (+ pristine or
    // flushable encoder) across consecutive windows and seek cancellations,
    // only dropping the session on hard error or worker shutdown.
    if (res.ok || res.canceled) && !cancel.is_shutdown() {
        if let Some(key) = session_key {
            if ifmt.is_seekable() && audio_idx >= 0 {
                let (adec_ctx, encoder) = ap.into_cached_parts();
                if let Some(adec_ctx) = adec_ctx {
                    ifmt.unbind_cancel();
                    audio_cache.store(CachedAudioSession {
                        key,
                        encoder,
                        adec_ctx,
                        audio_idx,
                        ifmt,
                        last_used: Instant::now(),
                    });
                }
            }
        }
    }

    res
}

/// Parameters for decoding raw container-demuxed audio packets directly via
/// `libavcodec` without opening a libavformat `AVFormatContext`.
pub struct RawAudioSourceSpec<'a> {
    pub stream_index: i32,
    pub codec_id: ffi::AVCodecID,
    pub extradata: &'a [u8],
    pub sample_rate: i32,
    pub channels: i32,
    pub time_base: ffi::AVRational,
}

/// Executes an `audio_cmaf` transcode directly from a pure-Rust container packet
/// feeder (bypassing FFmpeg `matroskadec` so MKV audio transcode reads ZERO
/// interleaved video frames and ZERO embedded font attachments).
pub fn run_audio_cmaf_from_packets<F>(
    job: &JobStartPayload,
    raw: &RawAudioSourceSpec<'_>,
    out_file: File,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
    feed_packets: F,
) -> JobResult
where
    F: FnOnce(i64, &mut dyn FnMut(i64, i64, &[u8]) -> Result<bool, JobResult>) -> Result<(), JobResult>,
{
    let framing = build_audio_cmaf_framing(job);
    let mut cmaf = CmafFileOutput::new(out_file, arena_file, framing, cancel);
    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(0);
    }

    let audio_codec = if job.audio_codec.is_empty() {
        "aac"
    } else {
        job.audio_codec.as_str()
    };

    let mut ap = match AudioPipe::init_from_raw(job, raw, audio_codec) {
        Ok(pipe) => pipe,
        Err(res) => return res,
    };

    if let Err(e) = cmaf.set_track(ap.track_config()) {
        return JobResult::error("mux_init_failed", true, e);
    }

    let effective_start_ms = effective_audio_start_ms(job);
    let seek_ms = if job.pre_roll_ms > 0 {
        effective_start_ms.saturating_sub(job.pre_roll_ms).max(0)
    } else {
        effective_start_ms.max(0)
    };
    let trim_enabled = effective_start_ms > 0;
    let target_start_us = effective_start_ms.max(0).saturating_mul(1000);

    if !job.segment_schedule.is_empty() {
        ap.set_segment_schedule(&job.segment_schedule);
    } else {
        let frag_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        ap.set_frag_duration_ms(frag_ms);
    }

    if let Err(e) = cmaf.emit_init() {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(0);
        }
        return JobResult::error(
            "mux_header_failed",
            true,
            format!("emit CMAF audio init failed: {}", e),
        );
    }

    let Some(mut pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate AVPacket");
    };

    let stream_idx = raw.stream_index;
    let mut feed_cb = |pts_ticks: i64, dur_ticks: i64, bytes: &[u8]| -> Result<bool, JobResult> {
        if ap.reached_end {
            return Ok(false);
        }
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(ap.encoded_frames));
        }
        if bytes.is_empty() {
            return Ok(true);
        }
        let alloc_rc = unsafe { ffi::av_new_packet(pkt.as_mut_ptr(), bytes.len() as c_int) };
        if alloc_rc < 0 {
            return Err(JobResult::error("oom", false, "failed to allocate audio packet"));
        }
        unsafe {
            let p = pkt.as_mut_ptr();
            ptr::copy_nonoverlapping(bytes.as_ptr(), (*p).data, bytes.len());
            (*p).pts = pts_ticks;
            (*p).dts = pts_ticks;
            (*p).duration = dur_ticks.max(0);
            (*p).stream_index = stream_idx;
        }
        let perr = ap.process_packet(
            pkt.as_mut_ptr(),
            &mut cmaf,
            trim_enabled,
            target_start_us,
            cancel,
        );
        pkt.unref();
        if perr < 0 {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(ap.encoded_frames));
            }
            if cmaf.write_failed() {
                return Err(JobResult::error("output_write_failed", false, "output pipe write failed"));
            }
            return Err(JobResult::error(
                "audio_encode_failed",
                true,
                format!("audio transcode failed: {}", av_err_string(perr)),
            ));
        }
        Ok(!ap.reached_end)
    };

    if let Err(res) = feed_packets(seek_ms, &mut feed_cb) {
        return res;
    }

    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(ap.encoded_frames);
    }

    let ferr = ap.flush(&mut cmaf, trim_enabled, target_start_us, cancel);
    if ferr < 0 {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(ap.encoded_frames);
        }
        if cmaf.write_failed() {
            return JobResult::error("output_write_failed", false, "output pipe write failed");
        }
        return JobResult::error(
            "audio_flush_failed",
            false,
            format!("audio flush failed: {}", av_err_string(ferr)),
        );
    }
    if !cancel.is_canceled_or_shutdown() {
        let _ = cmaf.finish();
    }
    if cancel.is_canceled_or_shutdown() {
        JobResult::canceled(ap.encoded_frames)
    } else if !cmaf.write_failed() {
        JobResult::success(ap.encoded_frames)
    } else {
        JobResult::error("output_write_failed", false, "output pipe write failed")
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn extract_part_mfhd_sequences(wire: &[u8]) -> Vec<(u32, u16, u32)> {
        let mut off = 0usize;
        let mut out = Vec::new();
        while off < wire.len() {
            let hdr = &wire[off..off + goby_mediaframe::HEADER_SIZE];
            let ftype = hdr[2] & 0x0F;
            let seg_idx = u32::from_be_bytes([hdr[8], hdr[9], hdr[10], hdr[11]]);
            let part_idx = u16::from_be_bytes([hdr[12], hdr[13]]);
            let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
            if ftype == goby_mediaframe::TYPE_PART {
                let payload = &wire[off + goby_mediaframe::HEADER_SIZE..off + goby_mediaframe::HEADER_SIZE + plen];
                let moof_sz =
                    u32::from_be_bytes([payload[0], payload[1], payload[2], payload[3]]) as usize;
                let moof = &payload[..moof_sz];
                let mut child_off = 8usize;
                let mut seq = 0u32;
                while child_off + 8 <= moof.len() {
                    let csz = u32::from_be_bytes([
                        moof[child_off],
                        moof[child_off + 1],
                        moof[child_off + 2],
                        moof[child_off + 3],
                    ]) as usize;
                    if &moof[child_off + 4..child_off + 8] == b"mfhd" && csz >= 16 {
                        seq = u32::from_be_bytes([
                            moof[child_off + 12],
                            moof[child_off + 13],
                            moof[child_off + 14],
                            moof[child_off + 15],
                        ]);
                        break;
                    }
                    child_off += csz;
                }
                out.push((seg_idx, part_idx, seq));
            }
            off += goby_mediaframe::HEADER_SIZE + plen;
        }
        out
    }

    #[test]
    fn audio_cmaf_framing_uses_canonical_64_stride_sequences_across_sequential_and_seeked_jobs() {
        let make_track = || {
            let mut tc = TrackConfig::audio(Codec::Aac, 48_000, 2);
            tc.codec_config = vec![0x11, 0x90];
            tc
        };

        let seq_job = JobStartPayload {
            grid_duration_ms: 4000,
            start_ms: 0,
            start_segment: 0,
            stream_epoch: 1,
            ..Default::default()
        };
        let seq_cfg = build_audio_cmaf_framing(&seq_job);
        assert_eq!(seq_cfg.start_sequence, 0);
        assert_eq!(seq_cfg.track_flags, goby_mediaframe::FLAG_AUDIO);

        let mut seq_writer = goby_mediaframe::CmafWriter::new(seq_cfg);
        seq_writer.set_track(make_track()).unwrap();
        let mut seq_wire = Vec::new();
        seq_writer.emit_init(&mut seq_wire).unwrap();
        for (tfdt, tag) in [
            (0i64, b"s0p0"),
            (2 * 48_000, b"s0p1"),
            (4 * 48_000, b"s1p0"),
            (6 * 48_000, b"s1p1"),
            (8 * 48_000, b"s2p0"),
            (10 * 48_000, b"s2p1"),
        ] {
            seq_writer
                .push_sample(SampleInput {
                    dts: tfdt,
                    pts: tfdt,
                    duration: 2 * 48_000,
                    is_keyframe: true,
                    data: tag,
                })
                .unwrap();
            seq_writer.flush_fragment(&mut seq_wire, None).unwrap();
        }
        seq_writer.finish(&mut seq_wire).unwrap();

        let stride = goby_mediaframe::CHUNKED_SEQUENCE_STRIDE;
        let seq_parts = extract_part_mfhd_sequences(&seq_wire);
        assert_eq!(
            seq_parts,
            vec![
                (0, 0, 1),
                (0, 1, 2),
                (1, 0, stride + 1),
                (1, 1, stride + 2),
                (2, 0, 2 * stride + 1),
                (2, 1, 2 * stride + 2),
            ]
        );

        let seek_job = JobStartPayload {
            grid_duration_ms: 4000,
            start_ms: 8000,
            start_segment: 2,
            stream_epoch: 2,
            ..Default::default()
        };
        let seek_cfg = build_audio_cmaf_framing(&seek_job);
        assert_eq!(seek_cfg.start_sequence, 0);

        let mut seek_writer = goby_mediaframe::CmafWriter::new(seek_cfg);
        seek_writer.set_track(make_track()).unwrap();
        let mut seek_wire = Vec::new();
        seek_writer.emit_init(&mut seek_wire).unwrap();
        for (tfdt, tag) in [(0i64, b"k2p0"), (2 * 48_000, b"k2p1")] {
            seek_writer
                .push_sample(SampleInput {
                    dts: tfdt,
                    pts: tfdt,
                    duration: 2 * 48_000,
                    is_keyframe: true,
                    data: tag,
                })
                .unwrap();
            seek_writer.flush_fragment(&mut seek_wire, None).unwrap();
        }
        seek_writer.finish(&mut seek_wire).unwrap();

        let seek_parts = extract_part_mfhd_sequences(&seek_wire);
        assert_eq!(
            seek_parts,
            vec![(2, 0, 2 * stride + 1), (2, 1, 2 * stride + 2)]
        );
    }

    #[test]
    fn real_libavcodec_aac_and_opus_encode_roundtrips_through_pure_rust_cmaf() {
        for (enc_name, expected_codec_id) in [
            ("aac", ffi::AV_CODEC_ID_AAC),
            ("libopus", ffi::AV_CODEC_ID_OPUS),
        ] {
            let cname = to_cstring(enc_name).unwrap();
            let enc = unsafe { ffi::avcodec_find_encoder_by_name(cname.as_ptr()) };
            if enc.is_null() {
                continue;
            }
            let mut enc_ctx = AvCodecCtx::alloc(enc).expect("alloc enc ctx");
            let sr = 48_000;
            let open_rc = unsafe {
                let ep = enc_ctx.as_mut_ptr();
                (*ep).sample_fmt = ffi::goby_pick_audio_sample_fmt(ep, enc);
                (*ep).sample_rate = sr;
                (*ep).bit_rate = 128_000;
                (*ep).time_base = rational(1, sr);
                (*ep).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;
                ffi::av_channel_layout_default(&mut (*ep).ch_layout, 2);
                ffi::avcodec_open2(ep, enc, ptr::null_mut())
            };
            assert!(open_rc >= 0, "open {} failed: {}", enc_name, open_rc);

            let (frame_size, sample_fmt, extradata) = unsafe {
                let ep = enc_ctx.as_ptr();
                let extra = if !(*ep).extradata.is_null() && (*ep).extradata_size > 0 {
                    std::slice::from_raw_parts((*ep).extradata, (*ep).extradata_size as usize)
                        .to_vec()
                } else {
                    Vec::new()
                };
                ((*ep).frame_size.max(960), (*ep).sample_fmt, extra)
            };

            let mut tc = TrackConfig::audio(
                if enc_name == "libopus" {
                    Codec::Opus
                } else {
                    Codec::Aac
                },
                sr as u32,
                2,
            );
            tc.default_sample_duration = frame_size as u32;
            tc.avg_bitrate = 128_000;
            tc.max_bitrate = 128_000;
            tc.codec_config = extradata;

            let mut writer = goby_mediaframe::CmafWriter::new(MediaFrameConfig {
                stream_epoch: 1,
                grid_duration_ms: 4000,
                anchor_start_ms: 0,
                start_sequence: 0,
                start_segment: 0,
                schedule: Vec::new(),
                track_flags: goby_mediaframe::FLAG_AUDIO,
            });
            writer.set_track(tc).expect("set_track");
            let mut wire = Vec::new();
            writer.emit_init(&mut wire).expect("emit_init");

            let mut frame = AvFrame::alloc().unwrap();
            let mut pkt = AvPacket::alloc().unwrap();
            let nopts = av_nopts();
            let eagain = av_err_eagain();
            let eof = av_err_eof();
            let mut pts = 0i64;
            for _ in 0..10 {
                unsafe {
                    let fp = frame.as_mut_ptr();
                    ffi::av_frame_unref(fp);
                    (*fp).nb_samples = frame_size;
                    (*fp).format = sample_fmt as c_int;
                    (*fp).sample_rate = sr;
                    ffi::av_channel_layout_default(&mut (*fp).ch_layout, 2);
                    assert!(ffi::av_frame_get_buffer(fp, 0) >= 0);
                    let bps = ffi::av_get_bytes_per_sample(sample_fmt).max(1) as usize;
                    let plane_bytes = (frame_size as usize) * bps;
                    for ch in 0..2usize {
                        if !(*fp).data[ch].is_null() {
                            ptr::write_bytes((*fp).data[ch], 0, plane_bytes);
                        }
                    }
                    (*fp).pts = pts;
                    pts += frame_size as i64;
                    assert!(ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), fp) >= 0);
                }
                loop {
                    let rc = unsafe {
                        ffi::avcodec_receive_packet(enc_ctx.as_mut_ptr(), pkt.as_mut_ptr())
                    };
                    if rc == eagain || rc == eof {
                        break;
                    }
                    assert!(rc >= 0);
                    unsafe {
                        let p = pkt.as_ptr();
                        let data = std::slice::from_raw_parts((*p).data, (*p).size as usize);
                        writer
                            .push_sample(SampleInput {
                                dts: if (*p).dts != nopts { (*p).dts } else { NOPTS },
                                pts: if (*p).pts != nopts { (*p).pts } else { NOPTS },
                                duration: (*p).duration.max(0) as u32,
                                is_keyframe: true,
                                data,
                            })
                            .unwrap();
                    }
                    pkt.unref();
                }
            }
            unsafe {
                let _ = ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), ptr::null());
            }
            loop {
                let rc =
                    unsafe { ffi::avcodec_receive_packet(enc_ctx.as_mut_ptr(), pkt.as_mut_ptr()) };
                if rc == eagain || rc == eof || rc < 0 {
                    break;
                }
                unsafe {
                    let p = pkt.as_ptr();
                    let data = std::slice::from_raw_parts((*p).data, (*p).size as usize);
                    writer
                        .push_sample(SampleInput {
                            dts: if (*p).dts != nopts { (*p).dts } else { NOPTS },
                            pts: if (*p).pts != nopts { (*p).pts } else { NOPTS },
                            duration: (*p).duration.max(0) as u32,
                            is_keyframe: true,
                            data,
                        })
                        .unwrap();
                }
                pkt.unref();
            }
            writer.finish(&mut wire).expect("finish");

            let mut fmp4 = Vec::new();
            let mut off = 0usize;
            while off < wire.len() {
                let hdr = &wire[off..off + goby_mediaframe::HEADER_SIZE];
                let ftype = hdr[2] & 0x0F;
                let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
                if ftype == goby_mediaframe::TYPE_INIT || ftype == goby_mediaframe::TYPE_PART {
                    fmp4.extend_from_slice(
                        &wire[off + goby_mediaframe::HEADER_SIZE
                            ..off + goby_mediaframe::HEADER_SIZE + plen],
                    );
                }
                off += goby_mediaframe::HEADER_SIZE + plen;
            }
            assert!(!fmp4.is_empty());

            let tmp_path = std::env::temp_dir().join(format!(
                "goby-audio-cmaf-rt-{}-{}.mp4",
                enc_name,
                std::process::id()
            ));
            std::fs::write(&tmp_path, &fmp4).expect("write temp fmp4");
            let in_file = File::open(&tmp_path).expect("open temp fmp4");
            let _ = std::fs::remove_file(&tmp_path);

            let cancel = Arc::new(CancelState::new());
            let mut ifmt = AvFormatInput::open(OpenInput::new("", "", Some(in_file)), &cancel)
                .expect("libavformat must cleanly demux pure-Rust audio CMAF");
            unsafe {
                let fmt = ifmt.as_mut_ptr();
                assert_eq!((*fmt).nb_streams, 1);
                let par = (*(*(*fmt).streams)).codecpar;
                assert_eq!((*par).codec_id, expected_codec_id);
                assert_eq!((*par).sample_rate, sr);
                assert_eq!((*par).ch_layout.nb_channels, 2);
            }
            let mut demuxed = 0usize;
            while unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) } >= 0 {
                demuxed += 1;
                pkt.unref();
            }
            assert!(
                demuxed >= 8,
                "{}: expected >= 8 demuxed packets, got {}",
                enc_name,
                demuxed
            );
        }
    }

    #[test]
    fn default_audio_bitrate_scales_with_channel_count_for_aac_and_opus() {
        assert_eq!(default_audio_bitrate_bps(false, 0), 192_000);
        assert_eq!(default_audio_bitrate_bps(false, 1), 192_000);
        assert_eq!(default_audio_bitrate_bps(false, 2), 192_000);
        assert_eq!(default_audio_bitrate_bps(false, 3), 256_000);
        assert_eq!(default_audio_bitrate_bps(false, 4), 256_000);
        assert_eq!(default_audio_bitrate_bps(false, 5), 384_000);
        assert_eq!(default_audio_bitrate_bps(false, 6), 384_000);
        assert_eq!(default_audio_bitrate_bps(false, 8), 512_000);

        assert_eq!(default_audio_bitrate_bps(true, 0), 128_000);
        assert_eq!(default_audio_bitrate_bps(true, 1), 128_000);
        assert_eq!(default_audio_bitrate_bps(true, 2), 128_000);
        assert_eq!(default_audio_bitrate_bps(true, 4), 192_000);
        assert_eq!(default_audio_bitrate_bps(true, 6), 256_000);
        assert_eq!(default_audio_bitrate_bps(true, 8), 384_000);
    }

    #[test]
    fn effective_audio_start_ms_matches_schedule_anchor_when_start_ms_is_zero() {
        let sched_job = JobStartPayload {
            grid_duration_ms: 4000,
            start_ms: 0,
            start_segment: 10,
            segment_schedule: vec![
                goby_helper_wire::SegmentWindow {
                    start_ms: 40_000,
                    end_ms: 43_200,
                },
                goby_helper_wire::SegmentWindow {
                    start_ms: 43_200,
                    end_ms: 47_900,
                },
            ],
            ..Default::default()
        };
        assert_eq!(effective_audio_start_ms(&sched_job), 40_000);
        assert_eq!(build_audio_cmaf_framing(&sched_job).anchor_start_ms, 40_000);

        let explicit_job = JobStartPayload {
            start_ms: 12_000,
            segment_schedule: sched_job.segment_schedule.clone(),
            ..Default::default()
        };
        assert_eq!(effective_audio_start_ms(&explicit_job), 12_000);
        assert_eq!(
            build_audio_cmaf_framing(&explicit_job).anchor_start_ms,
            12_000
        );

        let zero_job = JobStartPayload::default();
        assert_eq!(effective_audio_start_ms(&zero_job), 0);
        assert_eq!(build_audio_cmaf_framing(&zero_job).anchor_start_ms, 0);
    }

    #[test]
    fn ensure_swr_sets_downmix_options_and_rebuilds_on_input_change() {
        let codec_name = to_cstring("aac").expect("cstring");
        let enc = unsafe { ffi::avcodec_find_encoder_by_name(codec_name.as_ptr()) };
        let dec = unsafe { ffi::avcodec_find_decoder(ffi::AV_CODEC_ID_AAC) };
        if enc.is_null() || dec.is_null() {
            return;
        }
        let mut enc_ctx = AvCodecCtx::alloc(enc).expect("alloc aac enc ctx");
        let dec_ctx = AvCodecCtx::alloc(dec).expect("alloc aac dec ctx");
        let open_rc = unsafe {
            let ep = enc_ctx.as_mut_ptr();
            (*ep).sample_fmt = ffi::goby_pick_audio_sample_fmt(ep, enc);
            (*ep).sample_rate = ffi::goby_pick_audio_sample_rate(ep, enc, 48_000);
            (*ep).time_base = rational(1, (*ep).sample_rate);
            ffi::av_channel_layout_default(&mut (*ep).ch_layout, 2);
            ffi::avcodec_open2(ep, enc, ptr::null_mut())
        };
        assert!(open_rc >= 0, "open aac encoder failed: {}", open_rc);

        let enc_sample_fmt = unsafe { (*enc_ctx.as_ptr()).sample_fmt };
        let enc_sample_rate = unsafe { (*enc_ctx.as_ptr()).sample_rate };
        let fifo = AvAudioFifo::alloc(enc_sample_fmt, 2, 1024).expect("fifo alloc");
        let mut ap = AudioPipe {
            in_stream_idx: 0,
            in_time_base: rational(1, 1_000_000),
            out_timescale: 48_000,
            enc_key: AudioEncoderKey {
                codec: "aac".to_string(),
                bitrate_bps: 192_000,
                channels: 2,
                sample_rate: enc_sample_rate,
                sample_fmt: enc_sample_fmt,
                in_channels: 2,
                in_sample_rate: 48_000,
                in_sample_fmt: ffi::AV_SAMPLE_FMT_FLTP,
                downmix_stereo: false,
                threads: 2,
            },
            dec_frame: AvFrame::alloc().unwrap(),
            enc_frame: AvFrame::alloc().unwrap(),
            enc_frame_cap: 0,
            enc_pkt: AvPacket::alloc().unwrap(),
            conv_buf: None,
            conv_cap: 0,
            fifo,
            swr_ctx: None,
            swr_in_layout: None,
            swr_in_sample_rate: 0,
            swr_in_sample_fmt: ffi::AV_SAMPLE_FMT_NONE,
            enc_ctx,
            dec_ctx: Some(dec_ctx),
            aenc_used: false,
            frame_size: 1024,
            start_ms: 0,
            pts_anchored: false,
            next_pts: 0,
            total_samples: 0,
            max_samples: 0,
            reached_end: false,
            encoded_frames: 0,
            first_sent_ts: None,
            ts_shift_locked: false,
            neg_ts_shift: 0,
            schedule_end_ms: Vec::new(),
            schedule_slot: 0,
            slot_has_pkt: false,
            frag_duration_ms: 0,
            next_frag_boundary_ticks: av_nopts(),
            has_unflushed_audio: false,
            pending_skip_out_samples: 0,
        };

        let get_opt = |swr: *mut ffi::SwrContext, name: &str| -> f64 {
            let cname = to_cstring(name).unwrap();
            let mut val: f64 = -1.0;
            let rc = unsafe { ffi::av_opt_get_double(swr as *mut c_void, cname.as_ptr(), 0, &mut val) };
            assert!(rc >= 0, "av_opt_get_double({}) failed: {}", name, rc);
            val
        };

        // 1. 5.1ch -> stereo downmix must configure downmix matrix & clip-safe options.
        let mut frame = AvFrame::alloc().expect("alloc frame");
        unsafe {
            let fp = frame.as_mut_ptr();
            ffi::av_channel_layout_default(&mut (*fp).ch_layout, 6);
            (*fp).sample_rate = 48_000;
            (*fp).format = ffi::AV_SAMPLE_FMT_FLTP as c_int;
        }
        assert_eq!(ap.ensure_swr(frame.as_ptr()), 0);
        let swr_51_ptr = ap.swr_ctx.as_mut().unwrap().as_mut_ptr();
        assert!((get_opt(swr_51_ptr, "center_mix_level") - DOWNMIX_CENTER_MIX_LEVEL).abs() < 1e-6);
        assert!((get_opt(swr_51_ptr, "surround_mix_level") - DOWNMIX_SURROUND_MIX_LEVEL).abs() < 1e-6);
        assert!((get_opt(swr_51_ptr, "lfe_mix_level") - DOWNMIX_LFE_MIX_LEVEL).abs() < 1e-6);
        assert!((get_opt(swr_51_ptr, "rematrix_maxval") - DOWNMIX_REMATRIX_MAXVAL).abs() < 1e-6);
        assert_eq!(ap.swr_in_layout.as_ref().unwrap().inner.nb_channels, 6);
        assert_eq!(ap.swr_in_sample_rate, 48_000);
        assert_eq!(ap.swr_in_sample_fmt, ffi::AV_SAMPLE_FMT_FLTP);

        // 2. Identical frame params must reuse the existing SwrContext without rebuilding.
        assert_eq!(ap.ensure_swr(frame.as_ptr()), 0);
        assert_eq!(ap.swr_ctx.as_mut().unwrap().as_mut_ptr(), swr_51_ptr);

        // 3. Mid-stream channel layout change (5.1 -> 2.0) must cleanly rebuild SwrContext.
        unsafe {
            let fp = frame.as_mut_ptr();
            ffi::av_channel_layout_uninit(&mut (*fp).ch_layout);
            ffi::av_channel_layout_default(&mut (*fp).ch_layout, 2);
        }
        assert_eq!(ap.ensure_swr(frame.as_ptr()), 0);
        assert_eq!(ap.swr_in_layout.as_ref().unwrap().inner.nb_channels, 2);
        let swr_20_ptr = ap.swr_ctx.as_mut().unwrap().as_mut_ptr();
        assert!(
            (get_opt(swr_20_ptr, "lfe_mix_level") - 0.0).abs() < 1e-6,
            "stereo->stereo rebuilt SwrContext must not retain 5.1 LFE downmix"
        );

        // 4. Mid-stream sample rate change (48000 -> 44100) must rebuild SwrContext.
        unsafe {
            (*frame.as_mut_ptr()).sample_rate = 44_100;
        }
        assert_eq!(ap.ensure_swr(frame.as_ptr()), 0);
        assert_eq!(ap.swr_in_sample_rate, 44_100);

        // 5. Mid-stream sample format change (FLTP -> S16) must rebuild SwrContext.
        unsafe {
            (*frame.as_mut_ptr()).format = ffi::AV_SAMPLE_FMT_S16 as c_int;
        }
        assert_eq!(ap.ensure_swr(frame.as_ptr()), 0);
        assert_eq!(ap.swr_in_sample_fmt, ffi::AV_SAMPLE_FMT_S16);

        // 6. Scratch AvSamplesBuf reuses the same allocation until capacity is exceeded.
        let p1 = ap.ensure_conv_buf(512).expect("initial scratch alloc");
        let cap1 = ap.conv_cap;
        assert!(cap1 >= 2048);
        let p2 = ap.ensure_conv_buf(1024).expect("reuse scratch");
        assert_eq!(p1, p2, "scratch buffer must reuse allocation when within capacity");
        assert_eq!(ap.conv_cap, cap1);
        let _p3 = ap.ensure_conv_buf(cap1 + 512).expect("grow scratch");
        assert!(ap.conv_cap >= cap1 + 512);
    }

    struct TempFileGuard(std::path::PathBuf);
    impl Drop for TempFileGuard {
        fn drop(&mut self) {
            let _ = std::fs::remove_file(&self.0);
        }
    }

    fn write_test_wav(path: &std::path::Path, sample_rate: u32, channels: u16, duration_secs: u32) {
        let bits_per_sample: u16 = 16;
        let block_align = channels * (bits_per_sample / 8);
        let byte_rate = sample_rate * (block_align as u32);
        let total_frames = sample_rate * duration_secs;
        let data_bytes = total_frames * (block_align as u32);
        let riff_size = 36 + data_bytes;

        let mut buf = Vec::with_capacity((44 + data_bytes) as usize);
        buf.extend_from_slice(b"RIFF");
        buf.extend_from_slice(&riff_size.to_le_bytes());
        buf.extend_from_slice(b"WAVE");
        buf.extend_from_slice(b"fmt ");
        buf.extend_from_slice(&16u32.to_le_bytes());
        buf.extend_from_slice(&1u16.to_le_bytes());
        buf.extend_from_slice(&channels.to_le_bytes());
        buf.extend_from_slice(&sample_rate.to_le_bytes());
        buf.extend_from_slice(&byte_rate.to_le_bytes());
        buf.extend_from_slice(&block_align.to_le_bytes());
        buf.extend_from_slice(&bits_per_sample.to_le_bytes());
        buf.extend_from_slice(b"data");
        buf.extend_from_slice(&data_bytes.to_le_bytes());

        let omega = 2.0 * std::f32::consts::PI * 440.0 / (sample_rate as f32);
        for i in 0..total_frames {
            let sample = ((i as f32 * omega).sin() * 8000.0) as i16;
            let bytes = sample.to_le_bytes();
            for _ in 0..channels {
                buf.extend_from_slice(&bytes);
            }
        }
        std::fs::write(path, &buf).expect("write synthetic test wav");
    }

    fn verify_audio_cmaf_wire(
        wire: &[u8],
        tag: &str,
        expected_codec_id: ffi::AVCodecID,
        expected_sr: i32,
        expected_ch: i32,
    ) -> (usize, i64, i64) {
        let mut fmp4 = Vec::new();
        let mut off = 0usize;
        while off < wire.len() {
            let hdr = &wire[off..off + goby_mediaframe::HEADER_SIZE];
            let ftype = hdr[2] & 0x0F;
            let plen = u32::from_be_bytes([hdr[28], hdr[29], hdr[30], hdr[31]]) as usize;
            if ftype == goby_mediaframe::TYPE_INIT || ftype == goby_mediaframe::TYPE_PART {
                fmp4.extend_from_slice(
                    &wire[off + goby_mediaframe::HEADER_SIZE
                        ..off + goby_mediaframe::HEADER_SIZE + plen],
                );
            }
            off += goby_mediaframe::HEADER_SIZE + plen;
        }
        assert!(!fmp4.is_empty(), "{}: empty CMAF fMP4 output", tag);

        let tmp_mp4 = std::env::temp_dir().join(format!(
            "goby-audio-verify-{}-{}.mp4",
            tag,
            std::process::id()
        ));
        let _guard = TempFileGuard(tmp_mp4.clone());
        std::fs::write(&tmp_mp4, &fmp4).expect("write verify fmp4");
        let f = File::open(&tmp_mp4).expect("open verify fmp4");

        let cancel = Arc::new(CancelState::new());
        let mut ifmt = AvFormatInput::open(OpenInput::new("", "", Some(f)), &cancel)
            .expect("libavformat must cleanly demux audio CMAF");
        let tb = unsafe {
            let fmt = ifmt.as_mut_ptr();
            assert_eq!((*fmt).nb_streams, 1, "{}: expected 1 audio stream", tag);
            let st = *(*fmt).streams;
            let par = (*st).codecpar;
            assert_eq!((*par).codec_id, expected_codec_id, "{}: codec mismatch", tag);
            assert_eq!((*par).sample_rate, expected_sr, "{}: sample_rate mismatch", tag);
            assert_eq!(
                (*par).ch_layout.nb_channels, expected_ch,
                "{}: channel count mismatch",
                tag
            );
            (*st).time_base
        };

        let mut pkt = AvPacket::alloc().expect("alloc pkt");
        let nopts = av_nopts();
        let mut count = 0usize;
        let mut prev_dts = i64::MIN;
        let mut prev_pts = i64::MIN;
        let mut first_dts = nopts;
        let mut last_dts = nopts;

        while unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) } >= 0 {
            let (dts, pts) = unsafe {
                let p = pkt.as_ptr();
                ((*p).dts, (*p).pts)
            };
            if dts != nopts {
                assert!(
                    dts >= prev_dts,
                    "{}: non-monotonic DTS {} < {}",
                    tag,
                    dts,
                    prev_dts
                );
                prev_dts = dts;
                if first_dts == nopts {
                    first_dts = dts;
                }
                last_dts = dts;
            }
            if pts != nopts {
                assert!(
                    pts >= prev_pts,
                    "{}: non-monotonic PTS {} < {}",
                    tag,
                    pts,
                    prev_pts
                );
                prev_pts = pts;
            }
            count += 1;
            pkt.unref();
        }

        assert!(count >= 20, "{}: expected >= 20 packets, got {}", tag, count);
        assert!(
            first_dts != nopts && last_dts > first_dts,
            "{}: timestamps must advance (first={}, last={})",
            tag,
            first_dts,
            last_dts
        );
        let first_ms = unsafe { ffi::av_rescale_q(first_dts, tb, rational(1, 1000)) };
        let last_ms = unsafe { ffi::av_rescale_q(last_dts, tb, rational(1, 1000)) };
        (count, first_ms, last_ms)
    }

    #[test]
    fn real_aac_keeps_folded_tail_in_last_scheduled_segment() {
        let root = std::env::temp_dir();
        let pid = std::process::id();
        let wav_path = root.join(format!("goby-aac-fixed-grid-tail-{pid}.wav"));
        let _wav_guard = TempFileGuard(wav_path.clone());
        write_test_wav(&wav_path, 48_000, 2, 9);

        let schedule = [
            goby_helper_wire::SegmentWindow {
                start_ms: 0,
                end_ms: 4_000,
            },
            goby_helper_wire::SegmentWindow {
                start_ms: 4_000,
                end_ms: 8_249,
            },
        ];
        for start_segment in 0..schedule.len() {
            let out_path = root.join(format!(
                "goby-aac-fixed-grid-tail-{pid}-{start_segment}.wire"
            ));
            let _out_guard = TempFileGuard(out_path.clone());
            let start_ms = schedule[start_segment].start_ms;
            let end_ms = schedule.last().unwrap().end_ms;
            let job = JobStartPayload {
                job_id: format!("tail-{start_segment}"),
                mode: "audio_cmaf".into(),
                input_mode: "local_file".into(),
                input_url: wav_path.to_string_lossy().into_owned(),
                start_ms,
                duration_ms: end_ms - start_ms,
                grid_duration_ms: 4_000,
                start_segment: start_segment as i32,
                segment_schedule: schedule[start_segment..].to_vec(),
                audio_stream_index: Some(0),
                audio_codec: "aac".into(),
                audio_channels: 2,
                audio_sample_rate: 48_000,
                threads: 1,
                ..Default::default()
            };
            let result = run_audio_cmaf(
                &job,
                &AudioSessionCache::new(),
                None,
                File::create(&out_path).unwrap(),
                None,
                &Arc::new(CancelState::new()),
            );
            assert!(result.ok && result.frames > 0, "{result:?}");
            let wire = std::fs::read(&out_path).unwrap();
            let mut off = 0;
            let mut parts = Vec::new();
            let mut segments = Vec::new();
            while off < wire.len() {
                let size = goby_mediaframe::HEADER_SIZE;
                let hdr = &wire[off..off + size];
                let kind = hdr[2] & 0x0f;
                let index = u32::from_be_bytes(hdr[8..12].try_into().unwrap());
                let payload_len = u32::from_be_bytes(hdr[28..32].try_into().unwrap()) as usize;
                if kind == goby_mediaframe::TYPE_PART {
                    let start_us = i64::from_be_bytes(hdr[16..24].try_into().unwrap());
                    let duration_us = u32::from_be_bytes(hdr[24..28].try_into().unwrap());
                    parts.push((index, start_us + i64::from(duration_us)));
                } else if kind == goby_mediaframe::TYPE_SEG_DONE {
                    segments.push(index);
                }
                off += size + payload_len;
            }
            let last_segment = schedule.len() as u32 - 1;
            assert_eq!(
                segments,
                (start_segment as u32..=last_segment).collect::<Vec<_>>()
            );
            let &(last_index, last_end_us) = parts.last().expect("encoded audio parts");
            assert_eq!(
                last_index, last_segment,
                "AAC tail must not spill into an unadvertised slot"
            );
            // The AAC encoder adds 1024 samples of decoder priming; Goby anchors
            // nonnegative CMAF time at the batch start. Retain the final packet
            // rather than discarding valid samples to hide the priming delay.
            let expected_end_us = end_ms * 1_000 + 1_024 * 1_000_000 / 48_000;
            assert!((last_end_us - expected_end_us).abs() <= 1, "{parts:?}");
        }
    }

    #[test]
    fn warm_audio_session_reuses_swr_fifo_conv_buf_and_enc_frame_across_windows_and_seeks() {
        let wav_path = std::env::temp_dir().join(format!(
            "goby-audio-warm-reuse-{}.wav",
            std::process::id()
        ));
        let _wav_guard = TempFileGuard(wav_path.clone());
        // 10s @ 44.1kHz stereo S16 -> forces resampling & format conversion to 48kHz.
        write_test_wav(&wav_path, 44_100, 2, 10);
        let wav_url = wav_path.to_string_lossy().into_owned();

        for (enc_name, req_codec, expected_codec_id) in [
            ("aac", "aac", ffi::AV_CODEC_ID_AAC),
            ("libopus", "opus", ffi::AV_CODEC_ID_OPUS),
        ] {
            let cname = to_cstring(enc_name).unwrap();
            if unsafe { ffi::avcodec_find_encoder_by_name(cname.as_ptr()) }.is_null() {
                continue;
            }

            let pool = AudioSessionCache::new();
            let cancel = Arc::new(CancelState::new());

            let run_window = |job_id: &str, start_ms: i64, start_seg: i32| -> (JobStartPayload, Vec<u8>) {
                let job = JobStartPayload {
                    job_id: job_id.to_string(),
                    stream_key: format!("warm-reuse-{}", enc_name),
                    mode: "audio_cmaf".to_string(),
                    input_mode: "local_file".to_string(),
                    input_url: wav_url.clone(),
                    start_ms,
                    duration_ms: 2000,
                    grid_duration_ms: 2000,
                    start_segment: start_seg,
                    stream_epoch: 1,
                    audio_stream_index: Some(0),
                    audio_codec: req_codec.to_string(),
                    audio_channels: 2,
                    audio_sample_rate: 48_000,
                    threads: 1,
                    ..Default::default()
                };
                let out_path = std::env::temp_dir().join(format!(
                    "goby-audio-warm-out-{}-{}-{}.wire",
                    enc_name,
                    job_id,
                    std::process::id()
                ));
                let _out_guard = TempFileGuard(out_path.clone());
                let out_file = File::create(&out_path).expect("create out wire");
                let res = run_audio_cmaf(&job, &pool, None, out_file, None, &cancel);
                assert!(
                    res.ok && res.frames > 0,
                    "{}/{}: run_audio_cmaf failed: {:?}",
                    enc_name,
                    job_id,
                    res
                );
                let wire = std::fs::read(&out_path).expect("read out wire");
                (job, wire)
            };

            let inspect_ptrs = |job: &JobStartPayload| -> (usize, usize, usize, usize, Option<usize>) {
                let key = AudioSessionKey::from_job(job, None).expect("session key");
                let mut sess = pool
                    .take_matching(&key)
                    .expect("warm session must be cached in pool");
                let enc = sess
                    .encoder
                    .as_mut()
                    .expect("warm encoder state must be cached");
                let swr_ptr = enc.swr.as_mut().expect("cached swr").as_mut_ptr() as usize;
                let fifo_ptr = enc.fifo.as_mut().expect("cached fifo").as_mut_ptr() as usize;
                let conv_ptr = enc.conv_buf.as_ref().expect("cached conv_buf").data as usize;
                let frame_ptr = enc.enc_frame.as_ref().expect("cached enc_frame").as_ptr() as usize;
                let aenc_ptr = enc.aenc_ctx.as_ref().map(|c| c.as_ptr() as usize);
                pool.store(sess);
                (swr_ptr, fifo_ptr, conv_ptr, frame_ptr, aenc_ptr)
            };

            // Window 1 (cold): 0..2000ms
            let (j1, w1) = run_window("w1", 0, 0);
            let ptrs1 = inspect_ptrs(&j1);
            let (_, w1_first_ms, _) = verify_audio_cmaf_wire(
                &w1,
                &format!("warm-{}-w1", enc_name),
                expected_codec_id,
                48_000,
                2,
            );

            // Window 2 (consecutive warm): 2000..4000ms
            let (j2, w2) = run_window("w2", 2000, 1);
            let ptrs2 = inspect_ptrs(&j2);
            assert_eq!(ptrs2.0, ptrs1.0, "{}: SwrCtx must be reused", enc_name);
            assert_eq!(ptrs2.1, ptrs1.1, "{}: AvAudioFifo must be reused", enc_name);
            assert_eq!(ptrs2.2, ptrs1.2, "{}: AvSamplesBuf must be reused", enc_name);
            assert_eq!(ptrs2.3, ptrs1.3, "{}: enc_frame must be reused", enc_name);
            if ptrs1.4.is_some() {
                assert_eq!(
                    ptrs2.4, ptrs1.4,
                    "{}: flushable aenc_ctx must be reused",
                    enc_name
                );
            }
            let (_, w2_first_ms, _) = verify_audio_cmaf_wire(
                &w2,
                &format!("warm-{}-w2", enc_name),
                expected_codec_id,
                48_000,
                2,
            );
            assert!(
                w2_first_ms > w1_first_ms + 1500,
                "{}: window 2 must anchor past window 1 ({} vs {})",
                enc_name,
                w2_first_ms,
                w1_first_ms
            );

            // Window 3 (warm forward seek): 6000..8000ms
            let (j3, w3) = run_window("w3", 6000, 3);
            let ptrs3 = inspect_ptrs(&j3);
            assert_eq!(ptrs3.0, ptrs1.0, "{}: SwrCtx reused across forward seek", enc_name);
            assert_eq!(ptrs3.1, ptrs1.1, "{}: FIFO reused across forward seek", enc_name);
            assert_eq!(ptrs3.2, ptrs1.2, "{}: conv_buf reused across forward seek", enc_name);
            assert_eq!(ptrs3.3, ptrs1.3, "{}: enc_frame reused across forward seek", enc_name);
            let (_, w3_first_ms, _) = verify_audio_cmaf_wire(
                &w3,
                &format!("warm-{}-w3", enc_name),
                expected_codec_id,
                48_000,
                2,
            );
            assert!(
                w3_first_ms > w2_first_ms + 3000,
                "{}: forward seek window 3 must anchor near 6000ms ({} vs {})",
                enc_name,
                w3_first_ms,
                w2_first_ms
            );

            // Window 4 (warm backward seek): 1000..3000ms
            let (j4, w4) = run_window("w4", 1000, 0);
            let ptrs4 = inspect_ptrs(&j4);
            assert_eq!(ptrs4.0, ptrs1.0, "{}: SwrCtx reused across backward seek", enc_name);
            assert_eq!(ptrs4.1, ptrs1.1, "{}: FIFO reused across backward seek", enc_name);
            let (_, w4_first_ms, _) = verify_audio_cmaf_wire(
                &w4,
                &format!("warm-{}-w4", enc_name),
                expected_codec_id,
                48_000,
                2,
            );
            assert!(
                w4_first_ms < w2_first_ms,
                "{}: backward seek window 4 must anchor before window 2 ({} vs {})",
                enc_name,
                w4_first_ms,
                w2_first_ms
            );
        }
    }

    #[test]
    fn audio_pipe_resets_fifo_swr_and_reuses_pristine_encoder_or_rebuilds_on_key_change() {
        let cname = to_cstring("aac").unwrap();
        if unsafe { ffi::avcodec_find_encoder_by_name(cname.as_ptr()) }.is_null() {
            return;
        }

        let wav_path = std::env::temp_dir().join(format!(
            "goby-audio-pipe-reset-{}.wav",
            std::process::id()
        ));
        let _wav_guard = TempFileGuard(wav_path.clone());
        write_test_wav(&wav_path, 44_100, 6, 1);
        let wav_url = wav_path.to_string_lossy().into_owned();

        let cancel = Arc::new(CancelState::new());
        let mut ifmt = AvFormatInput::open(OpenInput::new(&wav_url, "", None), &cancel)
            .expect("open 6ch wav");

        let job = JobStartPayload {
            job_id: "p1".to_string(),
            stream_key: "pipe-reset-stream".to_string(),
            mode: "audio_cmaf".to_string(),
            input_mode: "local_file".to_string(),
            input_url: wav_url,
            audio_stream_index: Some(0),
            audio_codec: "aac".to_string(),
            audio_channels: 2,
            audio_sample_rate: 48_000,
            audio_bitrate_bps: 192_000,
            threads: 1,
            ..Default::default()
        };

        let mut ap1 = AudioPipe::init(&job, 0, "aac", ifmt.as_mut_ptr(), None, None)
            .expect("init ap1");

        // Configure 5.1 -> 2.0 SwrCtx, allocate conv_buf, and put unread samples in FIFO
        // while keeping `aenc_used == false` (simulating cancel before first encoded frame).
        let mut in_frame = AvFrame::alloc().expect("alloc in_frame");
        unsafe {
            let fp = in_frame.as_mut_ptr();
            ffi::av_channel_layout_default(&mut (*fp).ch_layout, 6);
            (*fp).sample_rate = 44_100;
            (*fp).format = ffi::AV_SAMPLE_FMT_S16 as c_int;
        }
        assert_eq!(ap1.ensure_swr(in_frame.as_ptr()), 0);
        let conv_data = ap1.ensure_conv_buf(512).expect("alloc conv_buf");
        unsafe {
            let fifo_ptr = ap1.fifo.as_mut_ptr();
            assert!(ffi::av_audio_fifo_write(fifo_ptr, conv_data as *mut *mut c_void, 256) == 256);
        }
        assert_eq!(ap1.fifo.size(), 256);

        let aenc1_ptr = ap1.enc_ctx.as_ptr() as usize;
        let dec1_ptr = ap1.dec_ctx.as_ref().unwrap().as_ptr() as usize;
        let swr1_ptr = ap1.swr_ctx.as_mut().unwrap().as_mut_ptr() as usize;
        let fifo1_ptr = ap1.fifo.as_mut_ptr() as usize;
        let conv1_ptr = ap1.conv_buf.as_ref().unwrap().data as usize;
        let frame1_ptr = ap1.enc_frame.as_ptr() as usize;

        let (dec_ctx, enc_state) = ap1.into_cached_parts();
        assert!(enc_state.as_ref().unwrap().aenc_ctx.is_some());

        // Re-init with matching AudioEncoderKey: pristine aenc_ctx + swr + fifo + conv_buf + enc_frame reused.
        let mut ap2 = AudioPipe::init(&job, 0, "aac", ifmt.as_mut_ptr(), dec_ctx, enc_state)
            .expect("init ap2");
        assert_eq!(ap2.dec_ctx.as_ref().unwrap().as_ptr() as usize, dec1_ptr);
        assert_eq!(ap2.enc_ctx.as_ptr() as usize, aenc1_ptr);
        assert_eq!(ap2.swr_ctx.as_mut().unwrap().as_mut_ptr() as usize, swr1_ptr);
        assert_eq!(ap2.fifo.as_mut_ptr() as usize, fifo1_ptr);
        assert_eq!(ap2.conv_buf.as_ref().unwrap().data as usize, conv1_ptr);
        assert_eq!(ap2.enc_frame.as_ptr() as usize, frame1_ptr);
        assert_eq!(ap2.fifo.size(), 0, "av_audio_fifo_reset must clear stale samples");

        let swr2_ptr = ap2.swr_ctx.as_mut().unwrap().as_mut_ptr();
        unsafe {
            assert_eq!(ffi::swr_get_delay(swr2_ptr, 44_100), 0);
            let cname = to_cstring("center_mix_level").unwrap();
            let mut val: f64 = -1.0;
            assert!(
                ffi::av_opt_get_double(swr2_ptr as *mut c_void, cname.as_ptr(), 0, &mut val) >= 0
            );
            assert!(
                (val - DOWNMIX_CENTER_MIX_LEVEL).abs() < 1e-6,
                "swr_init reuse must preserve 5.1->2.0 downmix options"
            );
        }

        // Changing bitrate busts AudioEncoderKey while still reusing dec_ctx cleanly.
        let (dec_ctx2, enc_state2) = ap2.into_cached_parts();
        let mut job_new_br = job.clone();
        job_new_br.audio_bitrate_bps = 128_000;
        let ap3 = AudioPipe::init(
            &job_new_br,
            0,
            "aac",
            ifmt.as_mut_ptr(),
            dec_ctx2,
            enc_state2,
        )
        .expect("init ap3 with new bitrate");
        assert_eq!(ap3.dec_ctx.as_ref().unwrap().as_ptr() as usize, dec1_ptr);
        assert_eq!(unsafe { (*ap3.enc_ctx.as_ptr()).bit_rate }, 128_000);
        assert!(ap3.swr_ctx.is_none());
    }

    #[test]
    fn concurrent_audio_cmaf_jobs_share_multi_slot_pool_without_evicting_peers() {
        let cname = to_cstring("aac").unwrap();
        if unsafe { ffi::avcodec_find_encoder_by_name(cname.as_ptr()) }.is_null() {
            return;
        }

        let wav_path = std::env::temp_dir().join(format!(
            "goby-audio-concurrent-{}.wav",
            std::process::id()
        ));
        let _wav_guard = TempFileGuard(wav_path.clone());
        write_test_wav(&wav_path, 44_100, 2, 6);
        let wav_url = wav_path.to_string_lossy().into_owned();

        let pool = Arc::new(AudioSessionCache::with_capacity(8));
        let mut handles = Vec::new();

        for idx in 0..2usize {
            let pool = Arc::clone(&pool);
            let url = wav_url.clone();
            handles.push(std::thread::spawn(move || {
                for (win_idx, start_ms) in [(0i32, 0i64), (1i32, 2000i64)] {
                    let cancel = Arc::new(CancelState::new());
                    let job = JobStartPayload {
                        job_id: format!("mt-{}-{}", idx, win_idx),
                        stream_key: format!("mt-stream-{}", idx),
                        mode: "audio_cmaf".to_string(),
                        input_mode: "local_file".to_string(),
                        input_url: url.clone(),
                        start_ms,
                        duration_ms: 2000,
                        grid_duration_ms: 2000,
                        start_segment: win_idx,
                        stream_epoch: 1,
                        audio_stream_index: Some(0),
                        audio_codec: "aac".to_string(),
                        audio_channels: 2,
                        audio_sample_rate: 48_000,
                        threads: 1,
                        ..Default::default()
                    };
                    let out_path = std::env::temp_dir().join(format!(
                        "goby-audio-mt-out-{}-{}-{}.wire",
                        idx,
                        win_idx,
                        std::process::id()
                    ));
                    let _out_guard = TempFileGuard(out_path.clone());
                    let out_file = File::create(&out_path).expect("create mt out wire");
                    let res = run_audio_cmaf(&job, &pool, None, out_file, None, &cancel);
                    assert!(res.ok && res.frames > 0, "mt job failed: {:?}", res);
                    let wire = std::fs::read(&out_path).expect("read mt out wire");
                    verify_audio_cmaf_wire(
                        &wire,
                        &format!("mt-{}-{}", idx, win_idx),
                        ffi::AV_CODEC_ID_AAC,
                        48_000,
                        2,
                    );
                }
            }));
        }

        for h in handles {
            h.join().expect("concurrent audio_cmaf thread must not panic");
        }
        assert_eq!(pool.len(), 2, "both streams must remain warm in multi-slot pool");
    }

    #[test]
    fn stale_cancel_on_prior_job_does_not_poison_cached_audio_session() {
        let cname = to_cstring("aac").unwrap();
        if unsafe { ffi::avcodec_find_encoder_by_name(cname.as_ptr()) }.is_null() {
            return;
        }

        let wav_path = std::env::temp_dir().join(format!(
            "goby-audio-cancel-iso-{}.wav",
            std::process::id()
        ));
        let _wav_guard = TempFileGuard(wav_path.clone());
        write_test_wav(&wav_path, 44_100, 2, 6);
        let wav_url = wav_path.to_string_lossy().into_owned();

        let pool = AudioSessionCache::new();
        let cancel_1 = Arc::new(CancelState::new());
        let job1 = JobStartPayload {
            job_id: "c1".to_string(),
            stream_key: "cancel-iso-stream".to_string(),
            mode: "audio_cmaf".to_string(),
            input_mode: "local_file".to_string(),
            input_url: wav_url,
            start_ms: 0,
            duration_ms: 2000,
            grid_duration_ms: 2000,
            start_segment: 0,
            stream_epoch: 1,
            audio_stream_index: Some(0),
            audio_codec: "aac".to_string(),
            audio_channels: 2,
            audio_sample_rate: 48_000,
            threads: 1,
            ..Default::default()
        };
        let out1 = std::env::temp_dir().join(format!(
            "goby-audio-ciso-1-{}.wire",
            std::process::id()
        ));
        let _g1 = TempFileGuard(out1.clone());
        let r1 = run_audio_cmaf(
            &job1,
            &pool,
            None,
            File::create(&out1).expect("create out1"),
            None,
            &cancel_1,
        );
        assert!(r1.ok && r1.frames > 0);
        assert_eq!(pool.len(), 1);

        // Simulate per-job cancellation on job 1's CancelState (as in ConcurrentDispatcher).
        cancel_1.set_canceled(true);

        // Subsequent seek job with a fresh CancelState must reuse the warm session cleanly.
        let cancel_2 = Arc::new(CancelState::new());
        let mut job2 = job1;
        job2.job_id = "c2".to_string();
        job2.start_ms = 2000;
        job2.start_segment = 1;
        let out2 = std::env::temp_dir().join(format!(
            "goby-audio-ciso-2-{}.wire",
            std::process::id()
        ));
        let _g2 = TempFileGuard(out2.clone());
        let r2 = run_audio_cmaf(
            &job2,
            &pool,
            None,
            File::create(&out2).expect("create out2"),
            None,
            &cancel_2,
        );
        assert!(
            r2.ok && r2.frames > 0,
            "warm session must not be poisoned by prior job's CancelState: {:?}",
            r2
        );
        let wire2 = std::fs::read(&out2).expect("read out2");
        verify_audio_cmaf_wire(&wire2, "cancel-iso-2", ffi::AV_CODEC_ID_AAC, 48_000, 2);
    }
}
