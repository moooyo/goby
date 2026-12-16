use std::ffi::{c_int, c_void};
use std::fs::File;
use std::ptr;
use std::sync::Arc;
use std::time::Instant;

use goby_helper_wire::{CancelState, JobResult, JobStartPayload};
use goby_libav::{
    av_err_eagain, av_err_enomem, av_err_eof, av_err_exit, av_err_string, av_err_unknown, av_nopts,
    ffi, rational, to_cstring, AvAudioFifo, AvChannelLayout, AvCodecCtx, AvDict, AvFormatInput,
    AvFrame, AvPacket, AvSamplesBuf, OpenInput, SwrCtx,
};
use goby_mediaframe::{CmafFileOutput, Codec, MediaFrameConfig, SampleInput, TrackConfig, NOPTS};

use crate::session::{AudioSessionCache, AudioSessionKey, CachedAudioSession};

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

struct AudioPipe {
    in_stream_idx: i32,
    in_stream: *mut ffi::AVStream,
    out_timescale: u32,
    dec_ctx: Option<AvCodecCtx>,
    enc_ctx: AvCodecCtx,
    swr_ctx: Option<SwrCtx>,
    swr_in_layout: Option<AvChannelLayout>,
    swr_in_sample_rate: c_int,
    swr_in_sample_fmt: ffi::AVSampleFormat,
    fifo: AvAudioFifo,
    dec_frame: AvFrame,
    enc_frame: AvFrame,
    enc_frame_cap: c_int,
    conv_buf: Option<AvSamplesBuf>,
    conv_cap: c_int,
    enc_pkt: AvPacket,
    frame_size: i32,
    start_ms: i64,
    pts_anchored: bool,
    next_pts: i64,
    total_samples: i64,
    max_samples: i64,
    reached_end: bool,
    encoded_frames: i64,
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
            (*ctx).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;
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
        let (Some(fifo), Some(dec_frame), Some(mut enc_frame), Some(enc_pkt)) = (
            AvAudioFifo::alloc(sample_fmt, enc_nb_channels, frame_size * 4),
            AvFrame::alloc(),
            AvFrame::alloc(),
            AvPacket::alloc(),
        ) else {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to allocate audio pipeline buffers",
            ));
        };

        // Pre-allocate the encoder input frame buffer once; `encode_fifo` reuses
        // it in place whenever the encoder has released its reference.
        let enc_frame_cap = unsafe {
            let fp = enc_frame.as_mut_ptr();
            (*fp).nb_samples = frame_size;
            if ffi::av_channel_layout_copy(&mut (*fp).ch_layout, &(*enc_ctx.as_ptr()).ch_layout) < 0
            {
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
            frame_size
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
            in_stream,
            out_timescale: enc_tb.den.max(1) as u32,
            dec_ctx: Some(dec_ctx),
            enc_ctx,
            swr_ctx: None,
            swr_in_layout: None,
            swr_in_sample_rate: 0,
            swr_in_sample_fmt: ffi::AV_SAMPLE_FMT_NONE,
            fifo,
            dec_frame,
            enc_frame,
            enc_frame_cap,
            conv_buf: None,
            conv_cap: 0,
            enc_pkt,
            frame_size,
            start_ms: effective_start_ms,
            pts_anchored: false,
            next_pts,
            total_samples: 0,
            max_samples,
            reached_end: false,
            encoded_frames: 0,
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

    /// Consumes this `AudioPipe`, dropping encoder/resampler/FIFO buffers and
    /// returning the open input decoder context for `CachedAudioSession` reuse.
    fn into_decoder(mut self) -> Option<AvCodecCtx> {
        self.dec_ctx.take()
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
            }

            self.next_pts += nb as i64;
            self.total_samples += nb as i64;
            self.encoded_frames += 1;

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
                let err = self.encode_fifo(cmaf, false, cancel);
                if err < 0 || self.reached_end {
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
        // Use canonical 64-stride per-segment sequence numbers (seg_index * 64 + 1 + part_index)
        // matching video pipeline so chunked sequential and random-seek audio segments never collide.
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
            let ap = match AudioPipe::init(
                job,
                sess.audio_idx,
                audio_codec,
                sess.ifmt.as_mut_ptr(),
                Some(sess.adec_ctx),
            ) {
                Ok(pipe) => pipe,
                Err(res) => return res,
            };
            reused_session = true;
            (sess.ifmt, sess.audio_idx, ap)
        } else {
            let mut ifmt = match AvFormatInput::open(
                OpenInput::new(&job.input_url, &job.input_format, in_file),
                cancel,
            ) {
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
            let ap = match AudioPipe::init(job, audio_idx, audio_codec, ifmt.as_mut_ptr(), None) {
                Ok(pipe) => pipe,
                Err(res) => return res,
            };
            (ifmt, audio_idx, ap)
        };

    if let Err(e) = cmaf.set_track(ap.track_config()) {
        return JobResult::error("mux_init_failed", true, e);
    }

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
    let mut first_ts_seen = start_time != nopts;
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

    // Keep warm demuxer + audio decoder across seek cancellations (matching goby-video),
    // only dropping the session on hard error or worker shutdown.
    if (res.ok || res.canceled) && !cancel.is_shutdown() {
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

        let fifo = AvAudioFifo::alloc(unsafe { (*enc_ctx.as_ptr()).sample_fmt }, 2, 1024)
            .expect("fifo alloc");
        let mut ap = AudioPipe {
            in_stream_idx: 0,
            in_stream: ptr::null_mut(),
            out_timescale: 48_000,
            dec_ctx: Some(dec_ctx),
            enc_ctx,
            swr_ctx: None,
            swr_in_layout: None,
            swr_in_sample_rate: 0,
            swr_in_sample_fmt: ffi::AV_SAMPLE_FMT_NONE,
            fifo,
            dec_frame: AvFrame::alloc().unwrap(),
            enc_frame: AvFrame::alloc().unwrap(),
            enc_frame_cap: 0,
            conv_buf: None,
            conv_cap: 0,
            enc_pkt: AvPacket::alloc().unwrap(),
            frame_size: 1024,
            start_ms: 0,
            pts_anchored: false,
            next_pts: 0,
            total_samples: 0,
            max_samples: 0,
            reached_end: false,
            encoded_frames: 0,
            neg_ts_shift: 0,
            schedule_end_ms: Vec::new(),
            schedule_slot: 0,
            slot_has_pkt: false,
            frag_duration_ms: 0,
            next_frag_boundary_ticks: av_nopts(),
            has_unflushed_audio: false,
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
}
