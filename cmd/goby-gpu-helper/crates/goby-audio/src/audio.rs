use std::ffi::{c_int, c_void};
use std::fs::File;
use std::ptr;
use std::sync::Arc;
use std::time::Instant;

use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_enomem, av_err_eof, av_err_exit, av_err_string, av_err_unknown, av_nopts,
    ffi, rational, to_cstring, AvAudioFifo, AvChannelLayout, AvCodecCtx, AvDict, AvFormatInput,
    AvFormatOutput, AvFrame, AvPacket, AvSamplesBuf, SwrCtx,
};

use crate::session::{AudioSessionCache, AudioSessionKey, CachedAudioSession};

const MAX_PENDING_AUDIO_PKTS: usize = 4096;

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

pub struct AudioPipe {
    pub enabled: bool,
    pub copy_mode: bool,
    pub in_stream_idx: i32,
    pub in_stream: *mut ffi::AVStream,
    pub out_stream: *mut ffi::AVStream,
    dec_ctx: Option<AvCodecCtx>,
    enc_ctx: Option<AvCodecCtx>,
    swr_ctx: Option<SwrCtx>,
    swr_in_layout: Option<AvChannelLayout>,
    swr_in_sample_rate: c_int,
    swr_in_sample_fmt: ffi::AVSampleFormat,
    fifo: Option<AvAudioFifo>,
    dec_frame: Option<AvFrame>,
    enc_frame: Option<AvFrame>,
    enc_pkt: Option<AvPacket>,
    frame_size: i32,
    start_ms: i64,
    pts_anchored: bool,
    next_pts: i64,
    total_samples: i64,
    max_samples: i64,
    pub reached_end: bool,
    pub encoded_frames: i64,
    pending_pkts: Vec<AvPacket>,
    enc_epoch_base: i64,
    enc_out_origin: i64,
    enc_origin_set: bool,
    enc_last_internal_pts: i64,
    enc_drained: bool,
    neg_ts_shift: i64,
    schedule_end_ms: Vec<i64>,
    schedule_slot: usize,
    slot_has_pkt: bool,
}

impl AudioPipe {
    pub fn disabled() -> Self {
        Self {
            enabled: false,
            copy_mode: false,
            in_stream_idx: -1,
            in_stream: ptr::null_mut(),
            out_stream: ptr::null_mut(),
            dec_ctx: None,
            enc_ctx: None,
            swr_ctx: None,
            swr_in_layout: None,
            swr_in_sample_rate: 0,
            swr_in_sample_fmt: ffi::AV_SAMPLE_FMT_NONE,
            fifo: None,
            dec_frame: None,
            enc_frame: None,
            enc_pkt: None,
            frame_size: 0,
            start_ms: 0,
            pts_anchored: false,
            next_pts: 0,
            total_samples: 0,
            max_samples: 0,
            reached_end: false,
            encoded_frames: 0,
            pending_pkts: Vec::new(),
            enc_epoch_base: 0,
            enc_out_origin: 0,
            enc_origin_set: false,
            enc_last_internal_pts: 0,
            enc_drained: false,
            neg_ts_shift: 0,
            schedule_end_ms: Vec::new(),
            schedule_slot: 0,
            slot_has_pkt: false,
        }
    }

    pub fn set_segment_schedule(&mut self, schedule: &[goby_helper_wire::SegmentWindow]) {
        self.schedule_end_ms = schedule.iter().map(|s| s.end_ms).collect();
        self.schedule_slot = 0;
        self.slot_has_pkt = false;
    }

    /// Returns true if this `AudioPipe` can be reused across an in-place seek
    /// or consecutive VOD batch without calling `avcodec_open2` again.
    pub fn can_reuse_for_session(&self) -> bool {
        if !self.enabled || self.copy_mode {
            return true;
        }
        !self.enc_drained
            && self.dec_ctx.is_some()
            && self.enc_ctx.is_some()
            && self.fifo.is_some()
            && self.dec_frame.is_some()
            && self.enc_frame.is_some()
            && self.enc_pkt.is_some()
    }

    /// Resets a drained audio encoder with `avcodec_flush_buffers` when the codec
    /// advertises `AV_CODEC_CAP_ENCODER_FLUSH`, clearing `enc_drained` so
    /// consecutive deterministic VOD batches reuse the warm `CachedStreamSession`.
    pub fn try_reset_drained_encoder(&mut self) -> bool {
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

    /// Resets decoder/resampler/FIFO buffers, advances the monotonic encoder PTS
    /// epoch, and attaches a new output stream on `ofmt` for an in-place seek.
    pub fn prepare_for_seek(
        &mut self,
        job: &JobStartPayload,
        ofmt: *mut ffi::AVFormatContext,
    ) -> Result<(), JobResult> {
        self.pending_pkts.clear();
        self.start_ms = job.start_ms;
        self.pts_anchored = false;
        self.total_samples = 0;
        self.max_samples = 0;
        self.reached_end = false;
        self.encoded_frames = 0;
        self.neg_ts_shift = 0;

        if !self.enabled {
            self.out_stream = ptr::null_mut();
            return Ok(());
        }

        let out_stream = unsafe { ffi::avformat_new_stream(ofmt, ptr::null()) };
        if out_stream.is_null() {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to allocate output audio stream on seek",
            ));
        }

        if self.copy_mode {
            let err = unsafe {
                ffi::avcodec_parameters_copy((*out_stream).codecpar, (*self.in_stream).codecpar)
            };
            if err < 0 {
                return Err(JobResult::error(
                    "audio_init_failed",
                    true,
                    "failed to copy audio codecpar on seek",
                ));
            }
            unsafe {
                (*(*out_stream).codecpar).codec_tag = 0;
                (*out_stream).time_base = (*self.in_stream).time_base;
            }
            self.out_stream = out_stream;
            return Ok(());
        }

        let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();
        let dec_ptr = self.dec_ctx.as_mut().unwrap().as_mut_ptr();
        let pkt_ptr = self.enc_pkt.as_mut().unwrap().as_mut_ptr();

        let err = unsafe { ffi::avcodec_parameters_from_context((*out_stream).codecpar, enc_ptr) };
        if err < 0 {
            return Err(JobResult::error(
                "audio_init_failed",
                true,
                "audio parameters_from_context failed on seek",
            ));
        }

        let enc_tb = unsafe {
            (*(*out_stream).codecpar).codec_tag = 0;
            (*out_stream).time_base = (*enc_ptr).time_base;
            ffi::avcodec_flush_buffers(dec_ptr);
            // Non-blocking drain of any ready packets from the prior seek.
            loop {
                let rc = ffi::avcodec_receive_packet(enc_ptr, pkt_ptr);
                ffi::av_packet_unref(pkt_ptr);
                if rc < 0 {
                    break;
                }
            }
            (*enc_ptr).time_base
        };

        self.swr_ctx = None;
        self.swr_in_layout = None;
        self.swr_in_sample_rate = 0;
        self.swr_in_sample_fmt = ffi::AV_SAMPLE_FMT_NONE;
        if let Some(ref mut fifo) = self.fifo {
            unsafe {
                ffi::av_audio_fifo_reset(fifo.as_mut_ptr());
            }
        }
        self.out_stream = out_stream;
        self.enc_epoch_base = self
            .enc_last_internal_pts
            .saturating_add((self.frame_size.max(1024) as i64) * 4);
        if self.enc_epoch_base <= 0 {
            self.enc_epoch_base = (self.frame_size.max(1024) as i64) * 4;
        }
        self.enc_out_origin = 0;
        self.enc_origin_set = false;
        self.next_pts = unsafe {
            ffi::av_rescale_q(job.start_ms * 1000, rational(1, 1_000_000), enc_tb)
        };
        if job.duration_ms > 0 {
            self.max_samples =
                unsafe { ffi::av_rescale_q(job.duration_ms, rational(1, 1000), enc_tb) };
        }
        Ok(())
    }

    pub fn init(
        job: &JobStartPayload,
        audio_stream_index: i32,
        audio_codec: &str,
        ifmt: *mut ffi::AVFormatContext,
        ofmt: *mut ffi::AVFormatContext,
        required: bool,
    ) -> Result<Self, JobResult> {
        Self::init_inner(
            job,
            audio_stream_index,
            audio_codec,
            ifmt,
            ofmt,
            required,
            None,
        )
    }

    /// Initializes an `AudioPipe` reusing an already-opened audio decoder context
    /// (`dec_ctx`) from a `CachedAudioSession`, skipping `avcodec_open2` on the
    /// input decoder while initializing a fresh encoder, resampler, and output stream.
    pub fn init_with_decoder(
        job: &JobStartPayload,
        audio_stream_index: i32,
        audio_codec: &str,
        ifmt: *mut ffi::AVFormatContext,
        ofmt: *mut ffi::AVFormatContext,
        required: bool,
        dec_ctx: AvCodecCtx,
    ) -> Result<Self, JobResult> {
        Self::init_inner(
            job,
            audio_stream_index,
            audio_codec,
            ifmt,
            ofmt,
            required,
            Some(dec_ctx),
        )
    }

    /// Consumes this `AudioPipe`, dropping the encoder/resampler/FIFO/frame/packet
    /// resources and returning ownership of the open input decoder context (if any)
    /// for `CachedAudioSession` reuse.
    pub fn into_decoder(mut self) -> Option<AvCodecCtx> {
        self.dec_ctx.take()
    }

    #[allow(clippy::too_many_arguments)]
    fn init_inner(
        job: &JobStartPayload,
        audio_stream_index: i32,
        audio_codec: &str,
        ifmt: *mut ffi::AVFormatContext,
        ofmt: *mut ffi::AVFormatContext,
        required: bool,
        existing_dec: Option<AvCodecCtx>,
    ) -> Result<Self, JobResult> {
        let mut ap = Self::disabled();

        if audio_codec.is_empty() || audio_stream_index < 0 {
            if required {
                return Err(JobResult::error(
                    "invalid_request",
                    true,
                    "audio stream index or audio_codec missing",
                ));
            }
            return Ok(ap);
        }

        let nb_streams = unsafe { (*ifmt).nb_streams };
        if (audio_stream_index as u32) >= nb_streams {
            if required {
                return Err(JobResult::error(
                    "invalid_stream",
                    true,
                    format!(
                        "audio_stream_index {} is not a valid audio stream",
                        audio_stream_index
                    ),
                ));
            }
            return Ok(ap);
        }

        let in_stream = unsafe { *(*ifmt).streams.add(audio_stream_index as usize) };
        let codec_type = unsafe { (*(*in_stream).codecpar).codec_type };
        if codec_type != ffi::AVMEDIA_TYPE_AUDIO {
            if required {
                return Err(JobResult::error(
                    "invalid_stream",
                    true,
                    format!(
                        "audio_stream_index {} is not a valid audio stream",
                        audio_stream_index
                    ),
                ));
            }
            return Ok(ap);
        }

        ap.in_stream_idx = audio_stream_index;
        ap.in_stream = in_stream;

        if audio_codec.eq_ignore_ascii_case("copy") {
            if required {
                return Err(JobResult::error(
                    "unsupported",
                    true,
                    "audio_cmaf does not support copy mode",
                ));
            }
            ap.copy_mode = true;
            let out_stream = unsafe { ffi::avformat_new_stream(ofmt, ptr::null()) };
            if out_stream.is_null() {
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to allocate output audio stream",
                ));
            }
            let err =
                unsafe { ffi::avcodec_parameters_copy((*out_stream).codecpar, (*in_stream).codecpar) };
            if err < 0 {
                return Err(JobResult::error(
                    "audio_init_failed",
                    true,
                    "failed to copy audio codecpar",
                ));
            }
            unsafe {
                (*(*out_stream).codecpar).codec_tag = 0;
                (*out_stream).time_base = (*in_stream).time_base;
            }
            ap.out_stream = out_stream;
            ap.enabled = true;
            return Ok(ap);
        }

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
                (*dec_ctx.as_mut_ptr()).thread_count = if job.threads > 0 { job.threads } else { 2 };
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

        let enc_cstr = to_cstring(enc_name).unwrap();
        let enc = unsafe { ffi::avcodec_find_encoder_by_name(enc_cstr.as_ptr()) };
        if enc.is_null() {
            return Err(JobResult::error(
                "unsupported",
                true,
                format!("audio encoder '{}' not available", enc_name),
            ));
        }
        let mut enc_ctx = AvCodecCtx::alloc(enc).ok_or_else(|| {
            JobResult::error("oom", false, "failed to alloc audio encoder context")
        })?;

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
        let sample_rate = unsafe {
            ffi::goby_pick_audio_sample_rate(enc_ctx.as_ptr(), enc, desired_sr)
        };
        let sample_fmt = unsafe { ffi::goby_pick_audio_sample_fmt(enc_ctx.as_ptr(), enc) };
        let bitrate = if job.audio_bitrate_bps > 0 {
            job.audio_bitrate_bps
        } else {
            default_audio_bitrate_bps(is_opus, channels)
        };

        unsafe {
            let ctx = enc_ctx.as_mut_ptr();
            ffi::av_channel_layout_default(&mut (*ctx).ch_layout, channels);
            (*ctx).sample_rate = sample_rate;
            (*ctx).sample_fmt = sample_fmt;
            (*ctx).bit_rate = bitrate;
            (*ctx).time_base = rational(1, sample_rate);
            (*ctx).thread_count = if job.threads > 0 { job.threads } else { 2 };
            if ((*(*ofmt).oformat).flags & (ffi::AVFMT_GLOBALHEADER as c_int)) != 0 {
                (*ctx).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;
            }
        }

        let mut aopts = AvDict::new();
        if is_opus {
            aopts.set("vbr", "on");
        } else {
            aopts.set("profile", "aac_low");
        }
        let err = unsafe { ffi::avcodec_open2(enc_ctx.as_mut_ptr(), enc, aopts.as_mut_ptr_ptr()) };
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

        let out_stream = unsafe { ffi::avformat_new_stream(ofmt, ptr::null()) };
        if out_stream.is_null() {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to create output audio stream",
            ));
        }
        let err = unsafe {
            ffi::avcodec_parameters_from_context((*out_stream).codecpar, enc_ctx.as_ptr())
        };
        if err < 0 {
            return Err(JobResult::error(
                "audio_init_failed",
                true,
                "audio parameters_from_context failed",
            ));
        }
        let (enc_tb, enc_frame_size, enc_nb_channels) = unsafe {
            (*(*out_stream).codecpar).codec_tag = 0;
            (*out_stream).time_base = (*enc_ctx.as_ptr()).time_base;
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
        let fifo = AvAudioFifo::alloc(sample_fmt, enc_nb_channels, frame_size * 4);
        let dec_frame = AvFrame::alloc();
        let enc_frame = AvFrame::alloc();
        let enc_pkt = AvPacket::alloc();
        if fifo.is_none() || dec_frame.is_none() || enc_frame.is_none() || enc_pkt.is_none() {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to allocate audio pipeline buffers",
            ));
        }

        ap.dec_ctx = Some(dec_ctx);
        ap.enc_ctx = Some(enc_ctx);
        ap.out_stream = out_stream;
        ap.fifo = fifo;
        ap.dec_frame = dec_frame;
        ap.enc_frame = enc_frame;
        ap.enc_pkt = enc_pkt;
        ap.frame_size = frame_size;
        ap.start_ms = job.start_ms;
        ap.pts_anchored = false;
        ap.next_pts = unsafe {
            ffi::av_rescale_q(job.start_ms * 1000, rational(1, 1_000_000), enc_tb)
        };
        if job.duration_ms > 0 {
            ap.max_samples =
                unsafe { ffi::av_rescale_q(job.duration_ms, rational(1, 1000), enc_tb) };
        }
        ap.enabled = true;
        Ok(ap)
    }

    fn queue_or_write_pkt(
        &mut self,
        ofmt: *mut ffi::AVFormatContext,
        header_written: bool,
        pkt: *mut ffi::AVPacket,
    ) -> c_int {
        if !header_written {
            if self.pending_pkts.len() >= MAX_PENDING_AUDIO_PKTS {
                unsafe { ffi::av_packet_unref(pkt) };
                return 0;
            }
            let Some(mut cloned) = AvPacket::alloc() else {
                unsafe { ffi::av_packet_unref(pkt) };
                return av_err_enomem();
            };
            unsafe { ffi::av_packet_move_ref(cloned.as_mut_ptr(), pkt) };
            self.pending_pkts.push(cloned);
            return 0;
        }

        let src_tb = if self.copy_mode {
            unsafe { (*self.in_stream).time_base }
        } else {
            unsafe { (*self.enc_ctx.as_ref().unwrap().as_ptr()).time_base }
        };
        let nopts = av_nopts();
        unsafe {
            let dst_tb = (*self.out_stream).time_base;
            ffi::av_packet_rescale_ts(pkt, src_tb, dst_tb);
            let min_ts = if (*pkt).dts != nopts {
                (*pkt).dts
            } else {
                (*pkt).pts
            };
            if min_ts != nopts && min_ts < 0 && self.neg_ts_shift == 0 {
                self.neg_ts_shift = -min_ts;
            }
            if self.neg_ts_shift > 0 {
                if (*pkt).pts != nopts {
                    (*pkt).pts += self.neg_ts_shift;
                }
                if (*pkt).dts != nopts {
                    (*pkt).dts += self.neg_ts_shift;
                }
            }

            let mut pkt_end_ms = 0i64;
            let has_sched = !self.schedule_end_ms.is_empty();
            if has_sched {
                let dts_val = if (*pkt).dts != nopts {
                    (*pkt).dts
                } else if (*pkt).pts != nopts {
                    (*pkt).pts
                } else {
                    0
                };
                let dur_val = (*pkt).duration.max(0);
                let pkt_dts_ms = ffi::av_rescale_q(dts_val, dst_tb, rational(1, 1000));
                pkt_end_ms = ffi::av_rescale_q(dts_val + dur_val, dst_tb, rational(1, 1000));
                while self.slot_has_pkt
                    && self.schedule_slot + 1 < self.schedule_end_ms.len()
                    && pkt_dts_ms >= self.schedule_end_ms[self.schedule_slot]
                {
                    let ferr = ffi::av_write_frame(ofmt, ptr::null_mut());
                    if ferr < 0 {
                        ffi::av_packet_unref(pkt);
                        return ferr;
                    }
                    self.schedule_slot += 1;
                    self.slot_has_pkt = false;
                }
            }

            (*pkt).stream_index = (*self.out_stream).index;
            let err = if has_sched {
                // Single-track scheduled audio writes directly without interleave buffering
                // so av_write_frame(ofmt, NULL) flushes the exact boundary packet immediately.
                ffi::av_write_frame(ofmt, pkt)
            } else {
                ffi::av_interleaved_write_frame(ofmt, pkt)
            };
            ffi::av_packet_unref(pkt);
            if err < 0 {
                return err;
            }

            if has_sched {
                self.slot_has_pkt = true;
                if self.schedule_slot + 1 < self.schedule_end_ms.len()
                    && pkt_end_ms >= self.schedule_end_ms[self.schedule_slot]
                {
                    let ferr = ffi::av_write_frame(ofmt, ptr::null_mut());
                    if ferr < 0 {
                        return ferr;
                    }
                    self.schedule_slot += 1;
                    self.slot_has_pkt = false;
                }
            }
            0
        }
    }

    pub fn flush_pending(&mut self, ofmt: *mut ffi::AVFormatContext) -> c_int {
        if !self.enabled {
            return 0;
        }
        let src_tb = if self.copy_mode {
            unsafe { (*self.in_stream).time_base }
        } else {
            unsafe { (*self.enc_ctx.as_ref().unwrap().as_ptr()).time_base }
        };
        let dst_tb = unsafe { (*self.out_stream).time_base };
        let out_idx = unsafe { (*self.out_stream).index };
        let nopts = av_nopts();

        for mut pkt in self.pending_pkts.drain(..) {
            let err = unsafe {
                let p = pkt.as_mut_ptr();
                ffi::av_packet_rescale_ts(p, src_tb, dst_tb);
                let min_ts = if (*p).dts != nopts {
                    (*p).dts
                } else {
                    (*p).pts
                };
                if min_ts != nopts && min_ts < 0 && self.neg_ts_shift == 0 {
                    self.neg_ts_shift = -min_ts;
                }
                if self.neg_ts_shift > 0 {
                    if (*p).pts != nopts {
                        (*p).pts += self.neg_ts_shift;
                    }
                    if (*p).dts != nopts {
                        (*p).dts += self.neg_ts_shift;
                    }
                }
                (*p).stream_index = out_idx;
                ffi::av_interleaved_write_frame(ofmt, p)
            };
            if err < 0 {
                return err;
            }
        }
        0
    }

    fn ensure_swr(&mut self, in_frame: *const ffi::AVFrame) -> c_int {
        let dec_ptr = self.dec_ctx.as_ref().unwrap().as_ptr();
        let enc_ptr = self.enc_ctx.as_ref().unwrap().as_ptr();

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

    fn drain_encoder(
        &mut self,
        ofmt: *mut ffi::AVFormatContext,
        header_written: bool,
        cancel: &CancelState,
    ) -> c_int {
        let eagain = av_err_eagain();
        let eof = av_err_eof();
        let nopts = av_nopts();
        loop {
            if cancel.is_canceled_or_shutdown() {
                return av_err_exit();
            }
            let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();
            let pkt_ptr = self.enc_pkt.as_mut().unwrap().as_mut_ptr();
            let err = unsafe { ffi::avcodec_receive_packet(enc_ptr, pkt_ptr) };
            if err == eagain || err == eof {
                return 0;
            }
            if err < 0 {
                return err;
            }
            if self.enc_epoch_base > 0 {
                let pkt_ts = unsafe {
                    if (*pkt_ptr).pts != nopts {
                        (*pkt_ptr).pts
                    } else {
                        (*pkt_ptr).dts
                    }
                };
                // Drop stale pre-seek packets still in the encoder pipeline.
                if pkt_ts != nopts && pkt_ts < self.enc_epoch_base {
                    unsafe { ffi::av_packet_unref(pkt_ptr) };
                    continue;
                }
                let delta = self.enc_out_origin - self.enc_epoch_base;
                unsafe {
                    if (*pkt_ptr).pts != nopts {
                        (*pkt_ptr).pts += delta;
                    }
                    if (*pkt_ptr).dts != nopts {
                        (*pkt_ptr).dts += delta;
                    }
                }
            }
            let werr = self.queue_or_write_pkt(ofmt, header_written, pkt_ptr);
            if werr < 0 {
                return werr;
            }
        }
    }

    fn encode_fifo(
        &mut self,
        ofmt: *mut ffi::AVFormatContext,
        header_written: bool,
        flush_partial: bool,
        cancel: &CancelState,
    ) -> c_int {
        loop {
            let avail = self.fifo.as_ref().unwrap().size();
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

            let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();
            let frame_ptr = self.enc_frame.as_mut().unwrap().as_mut_ptr();
            let fifo_ptr = self.fifo.as_mut().unwrap().as_mut_ptr();

            unsafe {
                ffi::av_frame_unref(frame_ptr);
                (*frame_ptr).nb_samples = nb;
                if ffi::av_channel_layout_copy(&mut (*frame_ptr).ch_layout, &(*enc_ptr).ch_layout)
                    < 0
                {
                    return av_err_enomem();
                }
                (*frame_ptr).format = (*enc_ptr).sample_fmt as c_int;
                (*frame_ptr).sample_rate = (*enc_ptr).sample_rate;
                let err = ffi::av_frame_get_buffer(frame_ptr, 0);
                if err < 0 {
                    return err;
                }
                if ffi::av_audio_fifo_read(
                    fifo_ptr,
                    (*frame_ptr).data.as_mut_ptr() as *mut *mut c_void,
                    nb,
                ) < nb
                {
                    return av_err_unknown();
                }
                if self.enc_epoch_base > 0 {
                    if !self.enc_origin_set {
                        self.enc_out_origin = self.next_pts;
                        self.enc_origin_set = true;
                    }
                    let internal_pts = self.enc_epoch_base + (self.next_pts - self.enc_out_origin);
                    (*frame_ptr).pts = internal_pts;
                    self.enc_last_internal_pts = internal_pts + nb as i64;
                } else {
                    (*frame_ptr).pts = self.next_pts;
                    if self.next_pts + (nb as i64) > self.enc_last_internal_pts {
                        self.enc_last_internal_pts = self.next_pts + nb as i64;
                    }
                }
            }

            self.next_pts += nb as i64;
            self.total_samples += nb as i64;
            self.encoded_frames += 1;

            let err = unsafe { ffi::avcodec_send_frame(enc_ptr, frame_ptr) };
            if err < 0 {
                return err;
            }
            let err = self.drain_encoder(ofmt, header_written, cancel);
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
        ofmt: *mut ffi::AVFormatContext,
        header_written: bool,
        trim_enabled: bool,
        target_start_us: i64,
        cancel: &CancelState,
    ) -> c_int {
        let nopts = av_nopts();
        let dec_ptr = self.dec_ctx.as_ref().unwrap().as_ptr();
        let enc_ptr = self.enc_ctx.as_ref().unwrap().as_ptr();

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
                ffi::av_rescale_q(ts, (*self.in_stream).time_base, rational(1, 1_000_000))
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

        let mut skip_out_samples: i64 = 0;
        if !self.pts_anchored {
            self.pts_anchored = true;
            if frame_us != nopts {
                let mut rel_us = frame_us - target_start_us;
                let enc_tb = unsafe { (*enc_ptr).time_base };
                if trim_enabled && rel_us < 0 {
                    skip_out_samples = unsafe {
                        ffi::av_rescale_q(-rel_us, rational(1, 1_000_000), enc_tb)
                    };
                    rel_us = 0;
                }
                let anchored_us = (self.start_ms * 1000 + rel_us).max(0);
                self.next_pts = unsafe {
                    ffi::av_rescale_q(anchored_us, rational(1, 1_000_000), enc_tb)
                };
            }
        }

        let swr_ptr = self.swr_ctx.as_mut().unwrap().as_mut_ptr();
        let (enc_sr, enc_ch, enc_fmt) = unsafe {
            (
                (*enc_ptr).sample_rate,
                (*enc_ptr).ch_layout.nb_channels,
                (*enc_ptr).sample_fmt,
            )
        };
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

        let conv = match AvSamplesBuf::alloc(enc_ch, out_cap, enc_fmt) {
            Ok(b) => b,
            Err(e) => return e,
        };
        let converted = unsafe {
            ffi::swr_convert(
                swr_ptr,
                conv.data,
                out_cap,
                (*in_frame).extended_data as *mut *const u8,
                nb_samples,
            )
        };
        if converted < 0 {
            return converted;
        }
        if converted > 0 {
            let fifo_ptr = self.fifo.as_mut().unwrap().as_mut_ptr();
            let want = unsafe { ffi::av_audio_fifo_size(fifo_ptr) + converted };
            if unsafe { ffi::av_audio_fifo_realloc(fifo_ptr, want) } < 0 {
                return av_err_enomem();
            }
            if unsafe {
                ffi::av_audio_fifo_write(fifo_ptr, conv.data as *mut *mut c_void, converted)
            } < converted
            {
                return av_err_unknown();
            }
            if skip_out_samples > 0 {
                let avail = unsafe { ffi::av_audio_fifo_size(fifo_ptr) };
                let drain = if skip_out_samples > avail as i64 {
                    avail
                } else {
                    skip_out_samples as c_int
                };
                if drain > 0 {
                    unsafe { ffi::av_audio_fifo_drain(fifo_ptr, drain) };
                }
            }
        }
        drop(conv);

        self.encode_fifo(ofmt, header_written, false, cancel)
    }

    #[allow(clippy::too_many_arguments)]
    pub fn process_packet(
        &mut self,
        pkt: *mut ffi::AVPacket,
        ofmt: *mut ffi::AVFormatContext,
        header_written: bool,
        trim_enabled: bool,
        target_start_us: i64,
        start_ms: i64,
        duration_ms: i64,
        cancel: &CancelState,
    ) -> c_int {
        if !self.enabled || self.reached_end {
            return 0;
        }

        let nopts = av_nopts();
        if self.copy_mode {
            let ts = unsafe {
                if (*pkt).pts != nopts {
                    (*pkt).pts
                } else {
                    (*pkt).dts
                }
            };
            let in_tb = unsafe { (*self.in_stream).time_base };
            if ts != nopts {
                let pkt_us = unsafe { ffi::av_rescale_q(ts, in_tb, rational(1, 1_000_000)) };
                if trim_enabled && pkt_us < target_start_us {
                    return 0;
                }
                let rel_us = pkt_us - target_start_us;
                if duration_ms > 0 && rel_us >= duration_ms * 1000 {
                    self.reached_end = true;
                    return 0;
                }
            }
            let offset_tb = unsafe {
                ffi::av_rescale_q(
                    start_ms * 1000 - target_start_us,
                    rational(1, 1_000_000),
                    in_tb,
                )
            };
            let Some(mut dup) = AvPacket::alloc() else {
                return av_err_enomem();
            };
            let err = unsafe { ffi::av_packet_ref(dup.as_mut_ptr(), pkt) };
            if err < 0 {
                return err;
            }
            unsafe {
                let dp = dup.as_mut_ptr();
                if (*dp).pts != nopts {
                    (*dp).pts += offset_tb;
                }
                if (*dp).dts != nopts {
                    (*dp).dts += offset_tb;
                }
                if (*dp).pts != nopts && (*dp).dts != nopts && (*dp).dts > (*dp).pts {
                    (*dp).dts = (*dp).pts;
                }
            }
            self.encoded_frames += 1;
            return self.queue_or_write_pkt(ofmt, header_written, dup.as_mut_ptr());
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
                let frame_ptr = self.dec_frame.as_mut().unwrap().as_mut_ptr();
                let err = unsafe { ffi::avcodec_receive_frame(dec_ptr, frame_ptr) };
                if err == eagain || err == eof {
                    break;
                }
                if err < 0 {
                    return err;
                }
                got_frame = true;
                let ferr = self.feed_frame(
                    frame_ptr,
                    ofmt,
                    header_written,
                    trim_enabled,
                    target_start_us,
                    cancel,
                );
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

    pub fn flush(
        &mut self,
        ofmt: *mut ffi::AVFormatContext,
        header_written: bool,
        trim_enabled: bool,
        target_start_us: i64,
        cancel: &CancelState,
    ) -> c_int {
        if !self.enabled || self.copy_mode {
            return 0;
        }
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
                let frame_ptr = self.dec_frame.as_mut().unwrap().as_mut_ptr();
                let err = unsafe { ffi::avcodec_receive_frame(dec_ptr, frame_ptr) };
                if err == eagain || err == eof {
                    break;
                }
                if err < 0 {
                    return err;
                }
                let ferr = self.feed_frame(
                    frame_ptr,
                    ofmt,
                    header_written,
                    trim_enabled,
                    target_start_us,
                    cancel,
                );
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
            let (enc_ch, enc_fmt) = unsafe {
                let ep = self.enc_ctx.as_ref().unwrap().as_ptr();
                ((*ep).ch_layout.nb_channels, (*ep).sample_fmt)
            };
            loop {
                if cancel.is_canceled_or_shutdown() {
                    return av_err_exit();
                }
                let out_cap = 1024;
                let conv = match AvSamplesBuf::alloc(enc_ch, out_cap, enc_fmt) {
                    Ok(b) => b,
                    Err(e) => return e,
                };
                let swr_ptr = self.swr_ctx.as_mut().unwrap().as_mut_ptr();
                let got = unsafe {
                    ffi::swr_convert(swr_ptr, conv.data, out_cap, ptr::null_mut(), 0)
                };
                if got <= 0 {
                    break;
                }
                let fifo_ptr = self.fifo.as_mut().unwrap().as_mut_ptr();
                let want = unsafe { ffi::av_audio_fifo_size(fifo_ptr) + got };
                unsafe {
                    if ffi::av_audio_fifo_realloc(fifo_ptr, want) >= 0 {
                        let _ =
                            ffi::av_audio_fifo_write(fifo_ptr, conv.data as *mut *mut c_void, got);
                    }
                }
                drop(conv);
                let err = self.encode_fifo(ofmt, header_written, false, cancel);
                if err < 0 || self.reached_end {
                    break;
                }
            }
        }

        // Encode any remaining partial frame.
        if !self.reached_end {
            let err = self.encode_fifo(ofmt, header_written, true, cancel);
            if err < 0 {
                return err;
            }
        }

        // Flush audio encoder.
        let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();
        self.enc_drained = true;
        let err = unsafe { ffi::avcodec_send_frame(enc_ptr, ptr::null()) };
        if err < 0 && err != eof {
            return err;
        }
        let derr = self.drain_encoder(ofmt, header_written, cancel);
        if derr >= 0 && !cancel.is_canceled_or_shutdown() {
            self.try_reset_drained_encoder();
        }
        derr
    }
}

fn build_audio_cmaf_framing(job: &JobStartPayload) -> Option<goby_mediaframe::MediaFrameConfig> {
    if job
        .output_framing
        .eq_ignore_ascii_case(goby_mediaframe::FRAMING_RAW_FMP4)
    {
        return None;
    }
    let grid_ms = if job.grid_duration_ms > 0 {
        job.grid_duration_ms
    } else {
        4000
    };
    let anchor_ms = if job.start_ms > 0 {
        job.start_ms
    } else if let Some(first) = job.segment_schedule.first() {
        first.start_ms.max(0)
    } else {
        0
    };
    let start_seg = if job.start_segment >= 0 {
        job.start_segment as u32
    } else {
        (anchor_ms.max(0) / grid_ms) as u32
    };
    Some(goby_mediaframe::MediaFrameConfig {
        stream_epoch: job.stream_epoch,
        grid_duration_ms: grid_ms,
        anchor_start_ms: anchor_ms,
        // Use canonical 64-stride per-segment sequence numbers (seg_index * 64 + 1 + part_index)
        // matching video.rs so chunked sequential and random-seek audio segments never collide.
        start_sequence: 0,
        start_segment: start_seg,
        schedule: job.segment_schedule.clone(),
        track_flags: goby_mediaframe::FLAG_AUDIO,
    })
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
    let mut ofmt = match AvFormatOutput::open_cmaf_framed(out_file, arena_file, cancel, framing) {
        Ok(o) => o,
        Err(res) => return res,
    };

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
            sess.ifmt.reset_for_seek();
            let ap = match AudioPipe::init_with_decoder(
                job,
                sess.audio_idx,
                audio_codec,
                sess.ifmt.as_mut_ptr(),
                ofmt.as_mut_ptr(),
                true,
                sess.adec_ctx,
            ) {
                Ok(pipe) => pipe,
                Err(res) => return res,
            };
            reused_session = true;
            (sess.ifmt, sess.audio_idx, ap)
        } else {
            let mut ifmt = match AvFormatInput::open(job, in_file, cancel) {
                Ok(i) => i,
                Err(res) => return res,
            };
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
            let ap = match AudioPipe::init(
                job,
                audio_idx,
                audio_codec,
                ifmt.as_mut_ptr(),
                ofmt.as_mut_ptr(),
                true,
            ) {
                Ok(pipe) => pipe,
                Err(res) => return res,
            };
            (ifmt, audio_idx, ap)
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
                    format!("in-place audio av_seek_frame failed: {}", av_err_string(serr)),
                );
            }
        }
        trim_enabled = job.start_ms > 0;
        target_start_us = base_us + job.start_ms.max(0) * 1000;
    } else if !is_seekable && job.pre_roll_ms > 0 {
        trim_enabled = true;
        target_start_us = base_us + job.pre_roll_ms * 1000;
    }

    let mut mux_opts = AvDict::new();
    if !job.segment_schedule.is_empty() {
        ap.set_segment_schedule(&job.segment_schedule);
        // Omit delay_moov with frag_custom so the very first av_write_frame(ofmt, NULL)
        // flushes slot 0's moof+mdat instead of only flushing the delayed moov header.
        mux_opts.set(
            "movflags",
            "frag_custom+empty_moov+default_base_moof+frag_discont",
        );
    } else {
        let frag_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        mux_opts.set(
            "movflags",
            "frag_keyframe+empty_moov+delay_moov+default_base_moof+frag_discont",
        );
        mux_opts.set("frag_duration", &(frag_ms * 1000).to_string());
    }
    let err = unsafe { ffi::avformat_write_header(ofmt.as_mut_ptr(), mux_opts.as_mut_ptr_ptr()) };
    drop(mux_opts);
    if err < 0 {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(0);
        }
        return JobResult::error(
            "mux_header_failed",
            true,
            format!("avformat_write_header failed: {}", av_err_string(err)),
        );
    }

    let Some(mut pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate AVPacket");
    };

    let eof = av_err_eof();
    let mut first_ts_seen = start_time != nopts;

    while !ap.reached_end {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(ap.encoded_frames);
        }
        let err = unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) };
        if err == eof {
            break;
        }
        if err < 0 {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(ap.encoded_frames);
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
                    ffi::av_rescale_q(pkt_ts, (*ap.in_stream).time_base, rational(1, 1_000_000))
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
            ofmt.as_mut_ptr(),
            true,
            trim_enabled,
            target_start_us,
            job.start_ms,
            job.duration_ms,
            cancel,
        );
        pkt.unref();
        if perr < 0 {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(ap.encoded_frames);
            }
            return JobResult::error(
                "audio_encode_failed",
                true,
                format!("audio transcode failed: {}", av_err_string(perr)),
            );
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(ap.encoded_frames);
    }

    let ferr = ap.flush(
        ofmt.as_mut_ptr(),
        true,
        trim_enabled,
        target_start_us,
        cancel,
    );
    if ferr < 0 {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(ap.encoded_frames);
        }
        return JobResult::error(
            "audio_flush_failed",
            false,
            format!("audio flush failed: {}", av_err_string(ferr)),
        );
    }

    if !cancel.is_canceled_or_shutdown() {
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

    let res = if cancel.is_canceled_or_shutdown() {
        JobResult::canceled(ap.encoded_frames)
    } else if !ofmt.write_failed() {
        JobResult::success(ap.encoded_frames)
    } else {
        JobResult::error("output_write_failed", false, "output pipe write failed")
    };

    if res.ok && !cancel.is_canceled_or_shutdown() {
        if let Some(key) = session_key {
            if ifmt.is_seekable() && audio_idx >= 0 {
                if let Some(adec_ctx) = ap.into_decoder() {
                    audio_cache.put(CachedAudioSession {
                        key,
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn drained_encoder_flush_resets_session_reuse_eligibility_when_supported() {
        let mut ap = AudioPipe::disabled();
        assert!(ap.can_reuse_for_session());
        assert!(!ap.try_reset_drained_encoder());

        let codec_name = to_cstring("aac").expect("cstring");
        let enc = unsafe { ffi::avcodec_find_encoder_by_name(codec_name.as_ptr()) };
        if enc.is_null() {
            return;
        }
        let mut enc_ctx = AvCodecCtx::alloc(enc).expect("alloc aac enc ctx");
        let dec = unsafe { ffi::avcodec_find_decoder(ffi::AV_CODEC_ID_AAC) };
        if dec.is_null() {
            return;
        }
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

        let supports_flush = unsafe { goby_libav::codec_supports_encoder_flush(enc_ctx.as_ptr()) };
        let fifo = AvAudioFifo::alloc(unsafe { (*enc_ctx.as_ptr()).sample_fmt }, 2, 1024)
            .expect("fifo alloc");
        ap.enabled = true;
        ap.dec_ctx = Some(dec_ctx);
        ap.enc_ctx = Some(enc_ctx);
        ap.fifo = Some(fifo);
        ap.dec_frame = AvFrame::alloc();
        ap.enc_frame = AvFrame::alloc();
        ap.enc_pkt = AvPacket::alloc();
        ap.enc_drained = true;

        assert!(
            !ap.can_reuse_for_session(),
            "drained pipe must not be reusable before flush reset"
        );
        let reset_ok = ap.try_reset_drained_encoder();
        assert_eq!(reset_ok, supports_flush);
        assert_eq!(ap.can_reuse_for_session(), supports_flush);

        let extracted_dec = ap.into_decoder();
        assert!(extracted_dec.is_some());
        assert!(AudioPipe::disabled().into_decoder().is_none());
    }

    fn make_test_box(fourcc: &[u8; 4], body: &[u8]) -> Vec<u8> {
        let mut out = Vec::with_capacity(8 + body.len());
        out.extend_from_slice(&((8 + body.len()) as u32).to_be_bytes());
        out.extend_from_slice(fourcc);
        out.extend_from_slice(body);
        out
    }

    fn make_test_audio_init(timescale: u32) -> Vec<u8> {
        let mut mdhd_body = vec![0u8; 16]; // v0
        mdhd_body[12..16].copy_from_slice(&timescale.to_be_bytes());
        let mdhd = make_test_box(b"mdhd", &mdhd_body);
        let mdia = make_test_box(b"mdia", &mdhd);
        let trak = make_test_box(b"trak", &mdia);
        let mut out = make_test_box(b"ftyp", b"iso5");
        out.extend_from_slice(&make_test_box(b"moov", &trak));
        out
    }

    fn make_test_audio_moof_mdat(tfdt_ticks: u64, sample_dur: u32, payload: &[u8]) -> Vec<u8> {
        let mut tfdt_body = Vec::new();
        tfdt_body.extend_from_slice(&[1, 0, 0, 0]); // v1
        tfdt_body.extend_from_slice(&tfdt_ticks.to_be_bytes());
        let tfdt = make_test_box(b"tfdt", &tfdt_body);

        let mut trun_body = Vec::new();
        trun_body.extend_from_slice(&[0, 0x00, 0x01, 0x04]); // first_sample_flags | sample_duration
        trun_body.extend_from_slice(&1u32.to_be_bytes());
        trun_body.extend_from_slice(&0x0200_0000u32.to_be_bytes()); // sync sample
        trun_body.extend_from_slice(&sample_dur.to_be_bytes());
        let trun = make_test_box(b"trun", &trun_body);

        let mut mfhd_body = Vec::new();
        mfhd_body.extend_from_slice(&[0, 0, 0, 0]);
        mfhd_body.extend_from_slice(&1u32.to_be_bytes());
        let mfhd = make_test_box(b"mfhd", &mfhd_body);

        let mut traf_body = Vec::new();
        traf_body.extend_from_slice(&tfdt);
        traf_body.extend_from_slice(&trun);
        let traf = make_test_box(b"traf", &traf_body);

        let mut moof_body = Vec::new();
        moof_body.extend_from_slice(&mfhd);
        moof_body.extend_from_slice(&traf);

        let mut out = make_test_box(b"moof", &moof_body);
        out.extend_from_slice(&make_test_box(b"mdat", payload));
        out
    }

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
        let raw_job = JobStartPayload {
            output_framing: goby_mediaframe::FRAMING_RAW_FMP4.to_string(),
            ..Default::default()
        };
        assert!(build_audio_cmaf_framing(&raw_job).is_none());

        let seq_job = JobStartPayload {
            grid_duration_ms: 4000,
            start_ms: 0,
            start_segment: 0,
            stream_epoch: 1,
            ..Default::default()
        };
        let seq_cfg = build_audio_cmaf_framing(&seq_job).expect("mediaframe config");
        assert_eq!(seq_cfg.start_sequence, 0);
        assert_eq!(seq_cfg.track_flags, goby_mediaframe::FLAG_AUDIO);

        let init = make_test_audio_init(48_000);
        let mut seq_sink = goby_mediaframe::MediaFrameMuxSink::new(seq_cfg);
        let mut seq_wire = Vec::new();
        seq_sink.push_bytes(&init, &mut seq_wire).unwrap();
        // Emit 2 parts per 4s segment across segments 0, 1, and 2 (48kHz timescale).
        for (tfdt, tag) in [
            (0u64, b"s0p0"),
            (2 * 48_000, b"s0p1"),
            (4 * 48_000, b"s1p0"),
            (6 * 48_000, b"s1p1"),
            (8 * 48_000, b"s2p0"),
            (10 * 48_000, b"s2p1"),
        ] {
            let frag = make_test_audio_moof_mdat(tfdt, 2 * 48_000, tag);
            seq_sink.push_bytes(&frag, &mut seq_wire).unwrap();
        }
        seq_sink.finish(&mut seq_wire).unwrap();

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

        // Random-seeked job starting at segment 2 (8000ms) with encoder tfdt starting at 0
        // must produce identical canonical sequence numbers (129, 130) instead of colliding at 3..4.
        let seek_job = JobStartPayload {
            grid_duration_ms: 4000,
            start_ms: 8000,
            start_segment: 2,
            stream_epoch: 2,
            ..Default::default()
        };
        let seek_cfg = build_audio_cmaf_framing(&seek_job).expect("seek mediaframe config");
        assert_eq!(seek_cfg.start_sequence, 0);

        let mut seek_sink = goby_mediaframe::MediaFrameMuxSink::new(seek_cfg);
        let mut seek_wire = Vec::new();
        seek_sink.push_bytes(&init, &mut seek_wire).unwrap();
        for (tfdt, tag) in [(0u64, b"k2p0"), (2 * 48_000, b"k2p1")] {
            let frag = make_test_audio_moof_mdat(tfdt, 2 * 48_000, tag);
            seek_sink.push_bytes(&frag, &mut seek_wire).unwrap();
        }
        seek_sink.finish(&mut seek_wire).unwrap();

        let seek_parts = extract_part_mfhd_sequences(&seek_wire);
        assert_eq!(
            seek_parts,
            vec![(2, 0, 2 * stride + 1), (2, 1, 2 * stride + 2)]
        );
    }

    #[test]
    fn default_audio_bitrate_scales_with_channel_count_for_aac_and_opus() {
        // AAC
        assert_eq!(default_audio_bitrate_bps(false, 0), 192_000);
        assert_eq!(default_audio_bitrate_bps(false, 1), 192_000);
        assert_eq!(default_audio_bitrate_bps(false, 2), 192_000);
        assert_eq!(default_audio_bitrate_bps(false, 3), 256_000);
        assert_eq!(default_audio_bitrate_bps(false, 4), 256_000);
        assert_eq!(default_audio_bitrate_bps(false, 5), 384_000);
        assert_eq!(default_audio_bitrate_bps(false, 6), 384_000);
        assert_eq!(default_audio_bitrate_bps(false, 8), 512_000);

        // Opus
        assert_eq!(default_audio_bitrate_bps(true, 0), 128_000);
        assert_eq!(default_audio_bitrate_bps(true, 1), 128_000);
        assert_eq!(default_audio_bitrate_bps(true, 2), 128_000);
        assert_eq!(default_audio_bitrate_bps(true, 4), 192_000);
        assert_eq!(default_audio_bitrate_bps(true, 6), 256_000);
        assert_eq!(default_audio_bitrate_bps(true, 8), 384_000);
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

        let mut ap = AudioPipe::disabled();
        ap.enabled = true;
        ap.dec_ctx = Some(dec_ctx);
        ap.enc_ctx = Some(enc_ctx);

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
    }
}
