use std::ffi::c_int;
use std::io::Write;
use std::ptr;
use std::sync::Arc;

use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::{AnalyzeVideoOutput, AnalyzeVideoSpec};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, rational, AvCodecCtx, AvFormatInput,
    AvFrame, AvPacket, OpenInput,
};

use crate::analyze_timeline::{
    merge_buckets, serialize_sampled_timeline, Audio, Bucket, BUCKETS, MAX_DURATION_MS,
};
use crate::bif::{
    clone_reopenable_input, collect_bif_from_decoder_with_reopen, encode_bif_v0_flat,
    hint_random_access_input, normalize_bif_params, parallel_bif_worker_count, partition_ranges,
    shared_thread_budget, BifCollector, BifFrameBuffer, ReopenableInput, MAX_PACKETS_PER_SEEK,
};
use crate::detect_markers::{
    detect_markers_from_samples, sample_frame_luma, DetectionConfig, FrameLumaSample,
    MAX_SCAN_FRAMES, MAX_SCAN_PACKETS,
};
use crate::probe::{extract_chapters, ProbeChapterFact};

/// Target audio duration sampled per seek point for the fused primary-audio waveform.
const SEEK_AUDIO_SAMPLE_US: i64 = 150_000;
/// Maximum extra packets read after decoding a keyframe to gather audio samples at that seek point.
const SEEK_AUDIO_MAX_EXTRA_PACKETS: usize = 48;
/// Intro black-frame seek stride (fits inside `detect_markers`'s 6 s run-merge tolerance).
const INTRO_LUMA_STRIDE_MS: i64 = 4_000;
/// Credits black-frame seek stride (fits inside `detect_markers`'s 6 s run-merge tolerance).
const CREDITS_LUMA_STRIDE_MS: i64 = 5_000;
/// Coalesce seek targets closer than this threshold to avoid redundant back-to-back seeks.
const SEEK_MERGE_TOLERANCE_MS: i64 = 1_500;

/// Shared keyframe-only video demuxer + decoder (`AVDISCARD_NONKEY`) used by
/// `build_bif`, `detect_markers`, and single-pass `analyze_video` so container
/// open, stream selection, seek-stride decoding, optional primary-audio waveform
/// sampling, and window scanning live in exactly one place.
pub(crate) struct KeyframeVideoDecoder {
    ifmt: AvFormatInput,
    vidx: c_int,
    in_vstream: *mut ffi::AVStream,
    vtb: ffi::AVRational,
    vdec_ctx: AvCodecCtx,
    pkt: AvPacket,
    frame: AvFrame,
    aidx: Option<c_int>,
    audio: Option<Audio>,
    audio_frame: Option<AvFrame>,
    timeline_duration_us: i64,
    start_us: i64,
    duration_ms: i64,
    chapters: Vec<ProbeChapterFact>,
}

impl KeyframeVideoDecoder {
    pub(crate) fn open(
        input: OpenInput<'_>,
        seekable_threads: c_int,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        Self::open_with_audio(input, seekable_threads, false, 0, cancel)
    }

    pub(crate) fn open_with_audio(
        input: OpenInput<'_>,
        seekable_threads: c_int,
        sample_primary_audio: bool,
        timeline_duration_hint_ms: i64,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        let mut ifmt = AvFormatInput::open(input, cancel)?;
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
                "no video stream found for keyframe analysis",
            ));
        }

        // Optionally open the single best/default audio stream for seek-sampled waveform extraction.
        let mut aidx: Option<c_int> = None;
        let mut audio: Option<Audio> = None;
        let mut audio_frame: Option<AvFrame> = None;
        if sample_primary_audio {
            let best_a = unsafe {
                ffi::av_find_best_stream(
                    fmt_ptr,
                    ffi::AVMEDIA_TYPE_AUDIO,
                    -1,
                    vidx,
                    ptr::null_mut(),
                    0,
                )
            };
            if best_a >= 0 && (best_a as u32) < nb_streams {
                let astream = unsafe { &**(*fmt_ptr).streams.add(best_a as usize) };
                if astream.time_base.num > 0 && astream.time_base.den > 0 {
                    if let (Some(a), Some(af)) = (Audio::open_for_stream(astream), AvFrame::alloc())
                    {
                        aidx = Some(best_a);
                        audio = Some(a);
                        audio_frame = Some(af);
                    }
                }
            }
        }

        // Discard all unused streams to avoid unnecessary demux allocations.
        for i in 0..nb_streams {
            let idx = i as c_int;
            if idx != vidx && Some(idx) != aidx {
                let st = unsafe { *(*fmt_ptr).streams.add(i as usize) };
                if !st.is_null() {
                    unsafe {
                        (*st).discard = ffi::AVDISCARD_ALL;
                    }
                }
            }
        }

        let in_vstream = unsafe { *(*fmt_ptr).streams.add(vidx as usize) };
        let vtb = unsafe { (*in_vstream).time_base };
        let vpar = unsafe { (*in_vstream).codecpar };
        let vdec_id = unsafe { (*vpar).codec_id };
        let vdec = unsafe { ffi::avcodec_find_decoder(vdec_id) };
        if vdec.is_null() {
            return Err(JobResult::error(
                "unsupported",
                true,
                format!("video decoder not found for codec_id {}", vdec_id as i32),
            ));
        }

        let mut vdec_ctx = AvCodecCtx::alloc(vdec).ok_or_else(|| {
            JobResult::error("oom", false, "failed to alloc video decoder context")
        })?;
        let par_err = unsafe { ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), vpar) };
        if par_err < 0 {
            return Err(JobResult::error(
                "video_dec_init_failed",
                true,
                format!("parameters_to_context failed: {}", av_err_string(par_err)),
            ));
        }
        unsafe {
            let ctx = vdec_ctx.as_mut_ptr();
            (*ctx).skip_frame = ffi::AVDISCARD_NONKEY;
            (*ctx).thread_count = if ifmt.is_seekable() {
                seekable_threads.max(1)
            } else {
                2
            };
        }

        let open_err = unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
        if open_err < 0 {
            return Err(JobResult::error(
                "video_dec_open_failed",
                true,
                format!("open video decoder failed: {}", av_err_string(open_err)),
            ));
        }

        let Some(pkt) = AvPacket::alloc() else {
            return Err(JobResult::error("oom", false, "failed to allocate AVPacket"));
        };
        let Some(frame) = AvFrame::alloc() else {
            return Err(JobResult::error("oom", false, "failed to allocate AVFrame"));
        };

        let nopts = av_nopts();
        let start_us = unsafe {
            let st = (*fmt_ptr).start_time;
            if st != nopts {
                st
            } else {
                0
            }
        };
        let duration_ms = unsafe {
            let fmt_dur = (*fmt_ptr).duration;
            if fmt_dur > 0 && fmt_dur != nopts {
                fmt_dur / 1000
            } else {
                let st_dur = (*in_vstream).duration;
                if st_dur > 0 && st_dur != nopts && vtb.den > 0 {
                    ffi::av_rescale_q(st_dur, vtb, rational(1, 1000))
                } else {
                    0
                }
            }
        };
        let chapters = unsafe { extract_chapters(fmt_ptr) };
        let eff_tl_ms = if timeline_duration_hint_ms > 0 {
            timeline_duration_hint_ms
        } else {
            duration_ms
        };
        if !(1..=MAX_DURATION_MS).contains(&eff_tl_ms) {
            aidx = None;
            audio = None;
            audio_frame = None;
        }
        let timeline_duration_us = eff_tl_ms.max(0).saturating_mul(1000);

        Ok(Self {
            ifmt,
            vidx,
            in_vstream,
            vtb,
            vdec_ctx,
            pkt,
            frame,
            aidx,
            audio,
            audio_frame,
            timeline_duration_us,
            start_us,
            duration_ms,
            chapters,
        })
    }

    pub(crate) fn take_audio_buckets(&mut self) -> Option<(usize, Vec<Bucket>)> {
        let aidx = self.aidx? as usize;
        let audio = self.audio.take()?;
        let mut aframe = self.audio_frame.take()?;
        let buckets = audio.into_buckets(&mut aframe, self.start_us, self.timeline_duration_us)?;
        Some((aidx, buckets))
    }

    pub(crate) fn is_seekable(&self) -> bool {
        self.ifmt.is_seekable()
    }

    pub(crate) fn duration_ms(&self) -> i64 {
        self.duration_ms
    }

    pub(crate) fn in_vstream(&self) -> *const ffi::AVStream {
        self.in_vstream
    }

    pub(crate) fn take_chapters(&mut self) -> Vec<ProbeChapterFact> {
        std::mem::take(&mut self.chapters)
    }

    pub(crate) fn frame_ts_ms(&self) -> Option<i64> {
        let nopts = av_nopts();
        let raw_pts = unsafe {
            let f = self.frame.as_ptr();
            if (*f).best_effort_timestamp != nopts {
                (*f).best_effort_timestamp
            } else {
                (*f).pts
            }
        };
        if raw_pts != nopts && self.vtb.den > 0 {
            let frame_us = unsafe { ffi::av_rescale_q(raw_pts, self.vtb, rational(1, 1_000_000)) };
            Some((frame_us.saturating_sub(self.start_us) / 1000).max(0))
        } else {
            None
        }
    }

    /// Seeks backward to `target_ms` (when `do_seek` is true) and decodes the
    /// next keyframe into `self.frame`. Returns `Ok(true)` if a keyframe was
    /// decoded, `Ok(false)` at EOF, or `Err(canceled)` on cancellation.
    pub(crate) fn seek_and_decode_next(
        &mut self,
        target_ms: i64,
        do_seek: bool,
        cancel: &CancelState,
    ) -> Result<bool, JobResult> {
        let fmt_ptr = self.ifmt.as_mut_ptr();
        if do_seek {
            unsafe {
                let _ = ffi::av_seek_frame(
                    fmt_ptr,
                    -1,
                    self.start_us + target_ms * 1000,
                    ffi::AVSEEK_FLAG_BACKWARD as c_int,
                );
                ffi::avcodec_flush_buffers(self.vdec_ctx.as_mut_ptr());
            }
            if let Some(ref mut audio) = self.audio {
                audio.flush_on_seek();
            }
        }

        let mut packets_seen = 0usize;
        let mut sent_any = false;
        let mut decoded_video = false;
        let mut audio_us_measured: i64 = 0;

        while packets_seen < MAX_PACKETS_PER_SEEK {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(0));
            }
            self.pkt.unref();
            let rc = unsafe { ffi::av_read_frame(fmt_ptr, self.pkt.as_mut_ptr()) };
            if rc < 0 {
                break;
            }
            packets_seen += 1;
            let sidx = unsafe { (*self.pkt.as_ptr()).stream_index };
            if Some(sidx) == self.aidx {
                if let (Some(ref mut audio), Some(ref mut aframe)) =
                    (&mut self.audio, &mut self.audio_frame)
                {
                    if !audio.is_invalid() && audio_us_measured < SEEK_AUDIO_SAMPLE_US {
                        audio_us_measured += audio.send_packet(
                            self.pkt.as_ptr(),
                            aframe,
                            self.start_us,
                            self.timeline_duration_us,
                        );
                    }
                }
                continue;
            }
            if sidx != self.vidx {
                continue;
            }
            let is_key =
                unsafe { ((*self.pkt.as_ptr()).flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0 };

            loop {
                let send_rc = unsafe {
                    ffi::avcodec_send_packet(self.vdec_ctx.as_mut_ptr(), self.pkt.as_ptr())
                };
                let resend = send_rc == av_err_eagain();
                if send_rc < 0 && !resend {
                    self.pkt.unref();
                    break;
                }
                if !resend {
                    self.pkt.unref();
                    sent_any = true;
                }

                self.frame.unref();
                let recv_rc = unsafe {
                    ffi::avcodec_receive_frame(self.vdec_ctx.as_mut_ptr(), self.frame.as_mut_ptr())
                };
                if recv_rc == 0 {
                    self.pkt.unref();
                    decoded_video = true;
                    break;
                }
                // H.264/HEVC decoders hold an IDR keyframe in the DPB reorder buffer when
                // B-frames exist (returning EAGAIN). Immediately draining releases that single
                // keyframe without reading hundreds of discarded P/B packets off the NAS.
                if recv_rc == av_err_eagain() && is_key && !resend {
                    let _ = unsafe {
                        ffi::avcodec_send_packet(self.vdec_ctx.as_mut_ptr(), ptr::null())
                    };
                    self.frame.unref();
                    let drain_rc = unsafe {
                        ffi::avcodec_receive_frame(
                            self.vdec_ctx.as_mut_ptr(),
                            self.frame.as_mut_ptr(),
                        )
                    };
                    unsafe {
                        ffi::avcodec_flush_buffers(self.vdec_ctx.as_mut_ptr());
                    }
                    if drain_rc == 0 {
                        self.pkt.unref();
                        decoded_video = true;
                        break;
                    }
                    sent_any = false;
                    break;
                }
                if !resend || recv_rc < 0 {
                    self.pkt.unref();
                    break;
                }
            }
            if decoded_video {
                break;
            }
        }

        if !decoded_video && sent_any {
            let _ = unsafe { ffi::avcodec_send_packet(self.vdec_ctx.as_mut_ptr(), ptr::null()) };
            self.frame.unref();
            let recv_rc = unsafe {
                ffi::avcodec_receive_frame(self.vdec_ctx.as_mut_ptr(), self.frame.as_mut_ptr())
            };
            if recv_rc == 0 {
                decoded_video = true;
            }
        }

        // Gather a short audio snippet right around this seek point (already buffered in AVIO).
        if decoded_video
            && self.aidx.is_some()
            && audio_us_measured < SEEK_AUDIO_SAMPLE_US
            && self.audio.as_ref().is_some_and(|a| !a.is_invalid())
        {
            for _ in 0..SEEK_AUDIO_MAX_EXTRA_PACKETS {
                if cancel.is_canceled_or_shutdown() {
                    return Err(JobResult::canceled(0));
                }
                self.pkt.unref();
                let rc = unsafe { ffi::av_read_frame(fmt_ptr, self.pkt.as_mut_ptr()) };
                if rc < 0 {
                    break;
                }
                let sidx = unsafe { (*self.pkt.as_ptr()).stream_index };
                if Some(sidx) == self.aidx {
                    if let (Some(ref mut audio), Some(ref mut aframe)) =
                        (&mut self.audio, &mut self.audio_frame)
                    {
                        audio_us_measured += audio.send_packet(
                            self.pkt.as_ptr(),
                            aframe,
                            self.start_us,
                            self.timeline_duration_us,
                        );
                        if audio.is_invalid() || audio_us_measured >= SEEK_AUDIO_SAMPLE_US {
                            break;
                        }
                    }
                }
            }
            self.pkt.unref();
        }

        Ok(decoded_video)
    }

    pub(crate) fn current_frame_mut(&mut self) -> *mut ffi::AVFrame {
        self.frame.as_mut_ptr()
    }

    pub(crate) fn unref_frame(&mut self) {
        self.frame.unref();
    }

    /// Scans keyframes sequentially within `[win_start_ms, win_end_ms]` (or the
    /// entire stream if `win_end_ms == i64::MAX`), invoking `on_frame(ts_ms, frame, vstream)`
    /// for every decoded keyframe. Returning `Ok(false)` stops scanning early.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn scan_keyframes<F>(
        &mut self,
        win_start_ms: i64,
        win_end_ms: i64,
        require_pkt_key_flag: bool,
        max_frames: usize,
        cancel: &CancelState,
        mut on_frame: F,
    ) -> Result<(), JobResult>
    where
        F: FnMut(Option<i64>, *mut ffi::AVFrame, *const ffi::AVStream) -> Result<bool, JobResult>,
    {
        let fmt_ptr = self.ifmt.as_mut_ptr();
        let nopts = av_nopts();
        let us_tb = rational(1, 1_000_000);

        if win_start_ms > 0 && self.ifmt.is_seekable() {
            unsafe {
                let seek_us = self
                    .start_us
                    .saturating_add(win_start_ms.saturating_mul(1000));
                let _ = ffi::av_seek_frame(
                    fmt_ptr,
                    -1,
                    seek_us,
                    ffi::AVSEEK_FLAG_BACKWARD as c_int,
                );
                ffi::avcodec_flush_buffers(self.vdec_ctx.as_mut_ptr());
            }
        }

        let mut pkts_seen = 0usize;
        let mut decoded_count = 0usize;
        let mut keep_going = true;

        while keep_going && decoded_count < max_frames && pkts_seen < MAX_SCAN_PACKETS {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(decoded_count as i64));
            }
            self.pkt.unref();
            let rc = unsafe { ffi::av_read_frame(fmt_ptr, self.pkt.as_mut_ptr()) };
            if rc < 0 {
                if rc == av_err_eof() {
                    break;
                }
                return Err(JobResult::error(
                    "scan_failed",
                    true,
                    format!("av_read_frame: {}", av_err_string(rc)),
                ));
            }
            pkts_seen += 1;

            let (stream_idx, pkt_flags, raw_ts) = unsafe {
                let p = &*self.pkt.as_ptr();
                let ts = if p.pts != nopts {
                    p.pts
                } else if p.dts != nopts {
                    p.dts
                } else {
                    nopts
                };
                (p.stream_index, p.flags, ts)
            };
            if Some(stream_idx) == self.aidx {
                if let (Some(ref mut audio), Some(ref mut aframe)) =
                    (&mut self.audio, &mut self.audio_frame)
                {
                    if !audio.is_invalid() {
                        audio.send_packet(
                            self.pkt.as_ptr(),
                            aframe,
                            self.start_us,
                            self.timeline_duration_us,
                        );
                    }
                }
                continue;
            }
            if stream_idx != self.vidx {
                continue;
            }
            if require_pkt_key_flag && (pkt_flags & (ffi::AV_PKT_FLAG_KEY as c_int)) == 0 {
                continue;
            }
            if win_end_ms < i64::MAX && raw_ts != nopts && self.vtb.den > 0 {
                let pkt_us = unsafe { ffi::av_rescale_q(raw_ts, self.vtb, us_tb) };
                let pkt_ms = pkt_us.saturating_sub(self.start_us) / 1000;
                if pkt_ms > win_end_ms.saturating_add(2_000) {
                    break;
                }
            }

            loop {
                let send_rc = unsafe {
                    ffi::avcodec_send_packet(self.vdec_ctx.as_mut_ptr(), self.pkt.as_ptr())
                };
                let resend = send_rc == av_err_eagain();
                if send_rc < 0 && !resend {
                    self.pkt.unref();
                    break;
                }
                if !resend {
                    self.pkt.unref();
                }

                let mut got_frame = false;
                loop {
                    self.frame.unref();
                    let recv_rc = unsafe {
                        ffi::avcodec_receive_frame(
                            self.vdec_ctx.as_mut_ptr(),
                            self.frame.as_mut_ptr(),
                        )
                    };
                    if recv_rc == av_err_eagain() || recv_rc == av_err_eof() || recv_rc < 0 {
                        break;
                    }
                    got_frame = true;
                    decoded_count += 1;
                    let ts_ms = self.frame_ts_ms();
                    let cont = on_frame(ts_ms, self.frame.as_mut_ptr(), self.in_vstream)?;
                    self.frame.unref();
                    if !cont || decoded_count >= max_frames {
                        keep_going = false;
                        break;
                    }
                }
                if !resend || !got_frame || !keep_going {
                    self.pkt.unref();
                    break;
                }
            }
        }
        Ok(())
    }
}

/// Matches Go's `ingest.ClassifyChapterMarkerKind` so `analyze_video` skips
/// redundant intro/credits black-frame scanning when container chapters already
/// define those boundaries.
fn classify_chapter_marker_kind(title: &str) -> &'static str {
    let norm = title.trim().to_lowercase();
    if norm.is_empty() {
        return "";
    }
    match norm.as_str() {
        "intro" | "opening" | "op" | "opening credits" | "opening theme" | "title sequence"
        | "片头" | "片头曲" => return "intro",
        "credits" | "end credits" | "ending" | "ed" | "outro" | "closing" | "closing credits"
        | "ending theme" | "片尾" | "片尾曲" => return "credits",
        _ => {}
    }
    if norm.starts_with("opening ") || norm.starts_with("op ") || norm.contains("opening theme") {
        return "intro";
    }
    if norm.starts_with("ending ") || norm.starts_with("end credits") || norm.contains("closing credits") {
        return "credits";
    }
    ""
}

fn chapters_cover_intro_credits(chapters: &[ProbeChapterFact]) -> (bool, bool) {
    let mut has_intro = false;
    let mut has_credits = false;
    for ch in chapters {
        if ch.end_ms <= ch.start_ms {
            continue;
        }
        match classify_chapter_marker_kind(&ch.title) {
            "intro" => has_intro = true,
            "credits" => has_credits = true,
            _ => {}
        }
    }
    (has_intro, has_credits)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct SeekTarget {
    ts_ms: i64,
    want_bif: bool,
    want_luma: bool,
}

fn build_unified_seek_plan(
    duration_ms: i64,
    want_bif: bool,
    interval_ms: i64,
    max_frames: usize,
    need_intro: bool,
    intro_end_ms: i64,
    need_credits: bool,
    credits_start_ms: i64,
) -> Vec<SeekTarget> {
    if duration_ms <= 0 {
        return Vec::new();
    }
    let mut raw: Vec<SeekTarget> = Vec::new();

    if want_bif {
        let count = ((duration_ms / interval_ms) + 1)
            .max(1)
            .min(max_frames as i64) as usize;
        let mut last_bif_ts = 0i64;
        for i in 0..count {
            let ts = (i as i64).saturating_mul(interval_ms);
            if ts > duration_ms {
                break;
            }
            last_bif_ts = ts;
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: true,
                want_luma: (need_intro && ts <= intro_end_ms + 2_000)
                    || (need_credits && ts >= credits_start_ms.saturating_sub(2_000)),
            });
        }
        // Long movies (> max_frames * interval_ms, e.g. > 2 hours at 10 s BIF stride)
        // hit the BIF frame cap before EOF; add sparse waveform-only targets through
        // duration_ms so the 1024-bucket audio timeline never leaves an unmeasured hole.
        let tail_stride = interval_ms.saturating_mul(2).max(1_000);
        let mut ts = last_bif_ts.saturating_add(tail_stride);
        while ts < duration_ms {
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: false,
                want_luma: false,
            });
            ts = ts.saturating_add(tail_stride);
        }
    }

    if need_intro && intro_end_ms > 0 {
        let max_intro_pts = MAX_SCAN_FRAMES / 2;
        let mut ts = 0i64;
        let mut added = 0usize;
        while ts <= intro_end_ms && added < max_intro_pts {
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: false,
                want_luma: true,
            });
            ts = ts.saturating_add(INTRO_LUMA_STRIDE_MS);
            added += 1;
        }
    }

    if need_credits && credits_start_ms < duration_ms {
        let max_credits_pts = MAX_SCAN_FRAMES / 2;
        let mut ts = credits_start_ms.max(0);
        let mut added = 0usize;
        while ts < duration_ms && added < max_credits_pts {
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: false,
                want_luma: true,
            });
            ts = ts.saturating_add(CREDITS_LUMA_STRIDE_MS);
            added += 1;
        }
    }

    // If neither BIF nor luma markers need seeks, still sample ~170 points for the audio waveform.
    if raw.is_empty() {
        let pts = 170usize.min(((duration_ms / 1_000) as usize).max(1));
        for i in 0..pts {
            let ts = (duration_ms.saturating_mul(i as i64)) / (pts as i64);
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: false,
                want_luma: false,
            });
        }
    }

    raw.sort_by_key(|t| (t.ts_ms, !t.want_bif));
    let mut merged: Vec<SeekTarget> = Vec::with_capacity(raw.len());
    for t in raw {
        if let Some(last) = merged.last_mut() {
            if t.ts_ms - last.ts_ms <= SEEK_MERGE_TOLERANCE_MS {
                // Keep exact BIF grid timestamp when coalescing a nearby luma target.
                if t.want_bif && !last.want_bif {
                    last.ts_ms = t.ts_ms;
                }
                last.want_bif |= t.want_bif;
                last.want_luma |= t.want_luma;
                continue;
            }
        }
        merged.push(t);
    }
    merged
}

fn collect_fused_targets_on_decoder(
    dec: &mut KeyframeVideoDecoder,
    targets: &[SeekTarget],
    first_needs_seek: bool,
    bif: &mut BifCollector,
    samples: &mut Vec<FrameLumaSample>,
    cancel: &CancelState,
) -> Result<(), JobResult> {
    for (idx, target) in targets.iter().enumerate() {
        let do_seek = first_needs_seek || idx > 0 || target.ts_ms > 0;
        match dec.seek_and_decode_next(target.ts_ms, do_seek, cancel)? {
            false => {
                if idx == 0 && !first_needs_seek {
                    break;
                }
                continue;
            }
            true => {}
        }
        let actual_ts_ms = dec.frame_ts_ms().unwrap_or(target.ts_ms);
        let frame_ptr = dec.current_frame_mut();
        let vstream = dec.in_vstream();
        if target.want_luma && samples.len() < MAX_SCAN_FRAMES {
            if let Some((mean_luma, dark_ratio)) = unsafe { sample_frame_luma(frame_ptr) } {
                samples.push(FrameLumaSample {
                    ts_ms: actual_ts_ms,
                    mean_luma,
                    dark_ratio,
                });
            }
        }
        if target.want_bif && !bif.is_full() {
            bif.push_decoded_frame(actual_ts_ms, frame_ptr, vstream)?;
        }
        dec.unref_frame();
    }
    Ok(())
}

fn collect_fused_targets(
    dec: &mut KeyframeVideoDecoder,
    reopen: Option<&ReopenableInput>,
    targets: &[SeekTarget],
    duration_ms: i64,
    bif: &mut BifCollector,
    samples: &mut Vec<FrameLumaSample>,
    cancel: &Arc<CancelState>,
) -> Result<Option<(usize, Vec<Bucket>)>, JobResult> {
    if targets.is_empty() {
        return Ok(dec.take_audio_buckets());
    }
    let avail = std::thread::available_parallelism()
        .map(|n| n.get())
        .unwrap_or(1);
    let desired_workers = if dec.is_seekable() && reopen.is_some() {
        parallel_bif_worker_count(targets.len(), avail)
    } else {
        1
    };

    if desired_workers <= 1 {
        collect_fused_targets_on_decoder(dec, targets, false, bif, samples, cancel)?;
        return Ok(dec.take_audio_buckets());
    }

    let extra_permit = shared_thread_budget().acquire_up_to(desired_workers - 1);
    let workers = 1 + extra_permit.count();
    if workers <= 1 {
        drop(extra_permit);
        collect_fused_targets_on_decoder(dec, targets, false, bif, samples, cancel)?;
        return Ok(dec.take_audio_buckets());
    }

    let reopen_ref = reopen.expect("checked is_some above");
    let mut extra_inputs = Vec::with_capacity(workers - 1);
    for _ in 1..workers {
        match reopen_ref.open_input() {
            Ok(inp) => extra_inputs.push(inp),
            Err(_) => {
                drop(extra_permit);
                collect_fused_targets_on_decoder(dec, targets, false, bif, samples, cancel)?;
                return Ok(dec.take_audio_buckets());
            }
        }
    }

    let ranges = partition_ranges(targets.len(), workers);
    let width = bif.width();
    let interval_ms = bif.interval_ms();

    type WorkerOut = (BifFrameBuffer, Vec<FrameLumaSample>, Option<(usize, Vec<Bucket>)>);

    let (part0_res, other_results) = std::thread::scope(|scope| {
        let mut handles = Vec::with_capacity(ranges.len() - 1);
        for (range, worker_input) in ranges[1..].iter().cloned().zip(extra_inputs.into_iter()) {
            let part_targets = &targets[range];
            let cancel_ref = cancel;
            handles.push(scope.spawn(move || -> Result<WorkerOut, JobResult> {
                let mut worker_dec = KeyframeVideoDecoder::open_with_audio(
                    worker_input,
                    1,
                    true,
                    duration_ms,
                    cancel_ref,
                )?;
                let mut worker_bif = BifCollector::new(width, part_targets.len(), interval_ms);
                let mut worker_samples = Vec::new();
                collect_fused_targets_on_decoder(
                    &mut worker_dec,
                    part_targets,
                    true,
                    &mut worker_bif,
                    &mut worker_samples,
                    cancel_ref,
                )?;
                let worker_audio = worker_dec.take_audio_buckets();
                Ok((worker_bif.into_buffer(), worker_samples, worker_audio))
            }));
        }

        let part0_targets = &targets[ranges[0].clone()];
        let mut part0_bif = BifCollector::new(width, part0_targets.len(), interval_ms);
        let mut part0_samples = Vec::new();
        let p0 = collect_fused_targets_on_decoder(
            dec,
            part0_targets,
            false,
            &mut part0_bif,
            &mut part0_samples,
            cancel,
        )
        .map(|()| {
            let a = dec.take_audio_buckets();
            (part0_bif.into_buffer(), part0_samples, a)
        });

        let mut others = Vec::with_capacity(handles.len());
        for handle in handles {
            match handle.join() {
                Ok(res) => others.push(res),
                Err(_) => others.push(Err(JobResult::error(
                    "bif_worker_panicked",
                    false,
                    "parallel analysis worker thread panicked",
                ))),
            }
        }
        (p0, others)
    });
    drop(extra_permit);

    if cancel.is_canceled_or_shutdown() {
        return Err(JobResult::canceled(bif.len() as i64));
    }

    let (p0_bif, p0_samples, mut merged_audio) = part0_res?;
    bif.append_buffer(&p0_bif);
    samples.extend(p0_samples);
    for res in other_results {
        let (pb, ps, pa) = res?;
        bif.append_buffer(&pb);
        samples.extend(ps);
        if let Some((idx, b)) = pa {
            match merged_audio {
                Some((m_idx, ref mut m_b)) if m_idx == idx => merge_buckets(m_b, &b),
                None => merged_audio = Some((idx, b)),
                _ => {}
            }
        }
    }
    Ok(merged_audio)
}

pub fn parse_analyze_video_spec(spec: Option<&RawValue>) -> Result<AnalyzeVideoSpec, WireError> {
    parse_raw_spec(spec, "analyze_video")
}

/// Single-pass `analyze_video` execution: opens the video demuxer, keyframe
/// decoder, and primary audio decoder ONCE, walks a unified monotonic forward
/// seek plan to collect scaled BIF thumbnails, intro/credits luma samples,
/// and sampled primary-audio waveform buckets without ever full-reading the file.
pub fn run_analyze_video(
    spec: &AnalyzeVideoSpec,
    in_source: Option<JobInput>,
    mut out_file: Option<&mut JobOutput>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }
    if in_source.is_none() && spec.input_url.is_empty() {
        return (
            JobResult::error(
                "invalid_request",
                false,
                "analyze_video requires an input fd or input_url",
            ),
            None,
        );
    }

    let want_bif = spec.generate_bif && out_file.is_some();
    let (interval_ms, width, max_frames) =
        normalize_bif_params(spec.interval_ms, spec.width, spec.max_frames);

    let mut cfg = DetectionConfig::default();
    if spec.min_media_duration_ms > 0 {
        cfg.min_media_duration_ms = spec.min_media_duration_ms;
    }
    if spec.intro_max_ms > 0 {
        cfg.intro_max_ms = spec.intro_max_ms;
    }
    if spec.black_luma_threshold > 0.0 && spec.black_luma_threshold <= 128.0 {
        cfg.black_luma_threshold = spec.black_luma_threshold;
    }

    let reopen = clone_reopenable_input(&spec.input_url, &spec.input_format, in_source.as_ref());
    hint_random_access_input(in_source.as_ref());

    let mut dec = match KeyframeVideoDecoder::open_with_audio(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        1,
        true,
        spec.duration_ms,
        cancel,
    ) {
        Ok(d) => d,
        Err(res) => {
            if cancel.is_canceled_or_shutdown() {
                return (JobResult::canceled(0), None);
            }
            return (res, None);
        }
    };

    let duration_ms = if spec.duration_ms > 0 {
        spec.duration_ms
    } else {
        dec.duration_ms()
    };
    let chapters = dec.take_chapters();
    let run_markers = spec.detect_markers && duration_ms >= cfg.min_media_duration_ms;
    let (chap_has_intro, chap_has_credits) = chapters_cover_intro_credits(&chapters);
    let need_intro = run_markers && !chap_has_intro;
    let need_credits = run_markers && !chap_has_credits;

    let mut bif = BifCollector::new(width, max_frames as usize, interval_ms);
    let mut samples: Vec<FrameLumaSample> =
        Vec::with_capacity(if need_intro || need_credits { 128 } else { 0 });

    let intro_end_ms = cfg.intro_max_ms.min((duration_ms * 45) / 100);
    // Credits never exceed cfg.max_credits_ms (10 min), so cap the credits scan window
    // to at most max_credits_ms + 30 s before EOF instead of scanning the last 28% of a 2.5 h film.
    let credits_start_ms = ((duration_ms * 72) / 100)
        .max(duration_ms.saturating_sub(cfg.max_credits_ms + 30_000))
        .max(intro_end_ms);

    let audio_result = if dec.is_seekable() && duration_ms > 0 {
        let targets = build_unified_seek_plan(
            duration_ms,
            want_bif,
            interval_ms,
            max_frames as usize,
            need_intro,
            intro_end_ms,
            need_credits,
            credits_start_ms,
        );
        match collect_fused_targets(
            &mut dec,
            reopen.as_ref(),
            &targets,
            duration_ms,
            &mut bif,
            &mut samples,
            cancel,
        ) {
            Ok(a) => a,
            Err(res) => return (res, None),
        }
    } else if want_bif && (need_intro || need_credits) {
        // Single sequential pass for non-seekable / unknown-duration streams.
        let mut next_bif_target_ms: i64 = 0;
        if let Err(res) = dec.scan_keyframes(
            0,
            i64::MAX,
            false,
            MAX_SCAN_FRAMES.max(max_frames as usize),
            cancel,
            |ts_opt, frame_ptr, vstream| {
                let ts_ms = ts_opt.unwrap_or(next_bif_target_ms);
                if ((need_intro && ts_ms <= intro_end_ms + 2_000)
                    || (need_credits && ts_ms >= credits_start_ms.saturating_sub(2_000)))
                    && samples.len() < MAX_SCAN_FRAMES
                {
                    if let Some((mean_luma, dark_ratio)) = unsafe { sample_frame_luma(frame_ptr) } {
                        samples.push(FrameLumaSample {
                            ts_ms,
                            mean_luma,
                            dark_ratio,
                        });
                    }
                }
                if !bif.is_full() && ts_ms >= next_bif_target_ms {
                    bif.push_decoded_frame(ts_ms, frame_ptr, vstream)?;
                    next_bif_target_ms = ts_ms.saturating_add(interval_ms);
                }
                Ok(!bif.is_full() || samples.len() < MAX_SCAN_FRAMES)
            },
        ) {
            return (res, None);
        }
        dec.take_audio_buckets()
    } else {
        if want_bif {
            if let Err(res) = collect_bif_from_decoder_with_reopen(
                &mut dec,
                reopen.as_ref(),
                interval_ms,
                max_frames,
                &mut bif,
                cancel,
            ) {
                return (res, None);
            }
        }
        if need_intro || need_credits {
            if let Err(res) = crate::detect_markers::collect_marker_samples_from_decoder(
                &mut dec,
                duration_ms,
                cfg,
                cancel,
                &mut samples,
            ) {
                return (res, None);
            }
        }
        dec.take_audio_buckets()
    };

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled((bif.len() + samples.len()) as i64), None);
    }

    let bif_buf = bif.into_buffer();
    let bif_count = bif_buf.len();
    if let Some(ref mut out) = out_file {
        if want_bif {
            if let Err(e) = encode_bif_v0_flat(
                out,
                interval_ms as u32,
                bif_buf.data(),
                bif_buf.lengths(),
                bif_buf.timestamps(),
            ) {
                if cancel.is_canceled_or_shutdown() {
                    return (JobResult::canceled(bif_count as i64), None);
                }
                return (
                    JobResult::error(
                        "output_write_failed",
                        true,
                        format!("failed to write BIF archive: {}", e),
                    ),
                    None,
                );
            }
            if let Err(e) = out.flush() {
                if cancel.is_canceled_or_shutdown() {
                    return (JobResult::canceled(bif_count as i64), None);
                }
                return (
                    JobResult::error(
                        "output_write_failed",
                        true,
                        format!("failed to flush BIF archive: {}", e),
                    ),
                    None,
                );
            }
        }
    }

    let frames_scanned = samples.len();
    let markers = if need_intro || need_credits {
        detect_markers_from_samples(&samples, duration_ms, cfg)
            .into_iter()
            .filter(|m| {
                (m.kind == "intro" && need_intro) || (m.kind == "credits" && need_credits)
            })
            .collect()
    } else {
        Vec::new()
    };

    let timeline_json = audio_result
        .and_then(|(stream_idx, buckets)| {
            let max_fill_span = if duration_ms > 0 {
                (((interval_ms.max(1) * BUCKETS as i64) / duration_ms) as usize * 2).clamp(4, 64)
            } else {
                8
            };
            serialize_sampled_timeline(duration_ms, stream_idx, &buckets, max_fill_span)
        })
        .unwrap_or_default();

    let output = AnalyzeVideoOutput {
        bif_frames: bif_count,
        bif_interval_ms: interval_ms as u32,
        markers,
        chapters,
        frames_scanned,
        duration_ms,
        timeline_json,
    };
    let total_units = (bif_count.max(frames_scanned)) as i64;
    (
        JobResult::success(total_units),
        serde_json::to_value(output).ok(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::detect_markers::DetectedMarker;

    #[test]
    fn parse_analyze_video_spec_handles_defaults_and_nulls() {
        let raw = RawValue::from_string(
            serde_json::json!({
                "job_id": "an-1",
                "input_url": "/tmp/video.mkv",
                "generate_bif": true,
                "interval_ms": 10000,
                "width": 320,
                "max_frames": null,
                "detect_markers": true,
                "duration_ms": 1440000,
                "black_luma_threshold": null
            })
            .to_string(),
        )
        .unwrap();
        let parsed = parse_analyze_video_spec(Some(raw.as_ref())).unwrap();
        assert_eq!(parsed.job_id, "an-1");
        assert!(parsed.generate_bif);
        assert!(parsed.detect_markers);
        assert_eq!(parsed.interval_ms, 10000);
        assert_eq!(parsed.width, 320);
        assert_eq!(parsed.max_frames, 0);
        assert_eq!(parsed.duration_ms, 1_440_000);
        assert_eq!(parsed.black_luma_threshold, 0.0);
    }

    #[test]
    fn analyze_video_output_serializes_expected_fields() {
        let out = AnalyzeVideoOutput {
            bif_frames: 12,
            bif_interval_ms: 10_000,
            markers: vec![DetectedMarker {
                kind: "intro".to_string(),
                start_ms: 60_000,
                end_ms: 145_000,
                title: "Intro".to_string(),
                confidence: 0.92,
            }],
            chapters: vec![ProbeChapterFact {
                start_ms: 0,
                end_ms: 60_000,
                title: "Prologue".to_string(),
            }],
            frames_scanned: 42,
            duration_ms: 1_440_000,
            timeline_json: String::new(),
        };
        let raw = serde_json::to_value(&out).unwrap();
        assert!(raw.get("timeline_json").is_none());
        let roundtrip: AnalyzeVideoOutput = serde_json::from_value(raw).unwrap();
        assert_eq!(roundtrip, out);
    }

    #[test]
    fn chapters_cover_intro_credits_matches_common_titles() {
        let chs = vec![
            ProbeChapterFact { start_ms: 0, end_ms: 90_000, title: "Opening Theme".into() },
            ProbeChapterFact { start_ms: 90_000, end_ms: 1_300_000, title: "Part A".into() },
            ProbeChapterFact { start_ms: 1_300_000, end_ms: 1_440_000, title: "片尾".into() },
        ];
        assert_eq!(chapters_cover_intro_credits(&chs), (true, true));
        assert_eq!(
            chapters_cover_intro_credits(&[ProbeChapterFact {
                start_ms: 0,
                end_ms: 60_000,
                title: "Chapter 01".into()
            }]),
            (false, false)
        );
    }

    #[test]
    fn unified_seek_plan_is_monotonic_deduped_and_skips_unneeded_marker_windows() {
        // 100-minute movie with intro & credits already covered by chapters: only BIF grid (every 10s).
        let bif_only = build_unified_seek_plan(
            6_000_000, true, 10_000, 720, false, 600_000, false, 5_370_000,
        );
        assert_eq!(bif_only.len(), 601);
        assert!(bif_only.iter().all(|t| t.want_bif && !t.want_luma));
        assert!(bif_only.windows(2).all(|w| w[0].ts_ms < w[1].ts_ms));

        // Same movie needing intro + credits luma samples: denser targets only in [0, 600s] and [5370s, 6000s].
        let with_luma = build_unified_seek_plan(
            6_000_000, true, 10_000, 720, true, 600_000, true, 5_370_000,
        );
        assert!(with_luma.len() > bif_only.len());
        assert!(with_luma.windows(2).all(|w| w[1].ts_ms - w[0].ts_ms > SEEK_MERGE_TOLERANCE_MS));
        let mid_luma = with_luma
            .iter()
            .filter(|t| t.ts_ms > 610_000 && t.ts_ms < 5_360_000 && t.want_luma)
            .count();
        assert_eq!(mid_luma, 0, "interior of movie must not collect luma samples");

        // Long >2h movie hitting BIF max_frames (720 * 10s = 7200s < 8523s) still samples
        // audio waveform targets past the BIF cap through EOF.
        let long_movie = build_unified_seek_plan(
            8_523_200, true, 10_000, 720, false, 600_000, false, 7_893_200,
        );
        let bif_targets = long_movie.iter().filter(|t| t.want_bif).count();
        let tail_audio_only = long_movie
            .iter()
            .filter(|t| t.ts_ms > 7_190_000 && !t.want_bif && !t.want_luma)
            .count();
        assert_eq!(bif_targets, 720);
        assert!(tail_audio_only >= 60, "expected audio tail targets past 2h BIF cap, got {}", tail_audio_only);
        assert!(long_movie.last().unwrap().ts_ms > 8_500_000);
    }

    #[test]
    fn sampled_timeline_fills_small_stride_gaps_and_preserves_large_gaps() {
        use crate::analyze_timeline::fill_sampled_buckets;
        let mut raw = vec![None; 16];
        raw[1] = Some([1000, 500]);
        raw[4] = Some([4000, 2000]);
        raw[15] = Some([9000, 3000]);
        let filled = fill_sampled_buckets(&raw, 4);
        assert_eq!(filled[0], Some([1000, 500])); // leading edge within max_gap/2
        assert_eq!(filled[2], Some([1000, 500])); // left half of gap [1..4]
        assert_eq!(filled[3], Some([4000, 2000])); // right half of gap [1..4]
        assert_eq!(filled[8], None); // large gap [4..15] (>4) stays None
        assert_eq!(filled[15], Some([9000, 3000]));
    }
}
