use std::collections::VecDeque;
use std::ffi::c_int;
use std::io::Write;
use std::ptr;
use std::sync::{Arc, Condvar, Mutex};
use std::time::Duration;

use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::{AnalyzeVideoOutput, AnalyzeVideoSpec};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, rational, AvCodecCtx, AvFormatInput,
    AvFrame, AvPacket, OpenInput, AVIO_RANDOM_SEEK_BUF_SIZE,
};

use crate::analyze_timeline::{
    serialize_sampled_timeline, Audio, Bucket, BUCKETS, MAX_DURATION_MS,
};
use crate::bif::{
    collect_bif_from_decoder_with_reopen, encode_bif_v0_flat, normalize_bif_params,
    shared_thread_budget, BifCollector, ThumbnailPipeline, MAX_PACKETS_PER_SEEK,
    PARALLEL_BIF_MIN_FRAMES,
};
use crate::detect_markers::{
    detect_markers_from_samples, sample_frame_luma, DetectionConfig, FrameLumaSample,
    MAX_SCAN_FRAMES, MAX_SCAN_PACKETS,
};
use crate::probe::{extract_chapters, ProbeChapterFact};

/// Target audio duration sampled per seek point for the fused primary-audio waveform
/// (64 ms = 2 AC-3 frames / 3 AAC frames / 1 laced AAC block, minimizing extra reads).
const SEEK_AUDIO_SAMPLE_US: i64 = 64_000;
/// Maximum extra packets read after a keyframe to gather audio samples at that seek point.
const SEEK_AUDIO_MAX_EXTRA_PACKETS: usize = 24;
/// Maximum parallel IDR decode/scale/JPEG worker threads fed by the single sequential reader.
const PIPELINE_MAX_DECODE_WORKERS: usize = 6;
/// Wait slice when polling `CancelState` on bounded pipeline queue operations.
const QUEUE_WAIT_SLICE: Duration = Duration::from_millis(50);
/// Intro black-frame seek stride (fits inside `detect_markers`'s 6 s run-merge tolerance).
const INTRO_LUMA_STRIDE_MS: i64 = 4_000;
/// Credits black-frame seek stride (fits inside `detect_markers`'s 6 s run-merge tolerance).
const CREDITS_LUMA_STRIDE_MS: i64 = 5_000;
/// Coalesce seek targets closer than this threshold to avoid redundant back-to-back seeks.
const SEEK_MERGE_TOLERANCE_MS: i64 = 1_500;

/// Opens a fast keyframe-only video decoder configured for thumbnail / luma extraction:
/// discards non-key frames, skips deblocking/SAO loop filters (imperceptible after 6x-12x
/// thumbnail downscaling, ~25-35% faster HEVC/H.264 IDR decode), and enables FAST mode.
fn open_keyframe_video_codec(
    vpar: *const ffi::AVCodecParameters,
    threads: c_int,
) -> Result<AvCodecCtx, JobResult> {
    let vdec_id = unsafe { (*vpar).codec_id };
    let vdec = unsafe { ffi::avcodec_find_decoder(vdec_id) };
    if vdec.is_null() {
        return Err(JobResult::error(
            "unsupported",
            true,
            format!("video decoder not found for codec_id {}", vdec_id as i32),
        ));
    }

    let mut vdec_ctx = AvCodecCtx::alloc(vdec)
        .ok_or_else(|| JobResult::error("oom", false, "failed to alloc video decoder context"))?;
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
        (*ctx).skip_loop_filter = ffi::AVDISCARD_ALL;
        (*ctx).flags2 |= ffi::AV_CODEC_FLAG2_FAST as c_int;
        (*ctx).thread_count = threads.max(1);
    }

    let open_err = unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
    if open_err < 0 {
        return Err(JobResult::error(
            "video_dec_open_failed",
            true,
            format!("open video decoder failed: {}", av_err_string(open_err)),
        ));
    }
    Ok(vdec_ctx)
}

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
        let mut ifmt = AvFormatInput::open_with_avio_buf_size(
            input,
            AVIO_RANDOM_SEEK_BUF_SIZE,
            cancel,
        )?;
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
        let dec_threads = if ifmt.is_seekable() {
            seekable_threads.max(1)
        } else {
            2
        };
        let vdec_ctx = open_keyframe_video_codec(vpar, dec_threads)?;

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

    pub(crate) fn hint_access_pattern(&self, random: bool) {
        self.ifmt.hint_access_pattern(random);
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

    fn video_color_defaults(&self) -> (ffi::AVColorSpace, ffi::AVColorRange) {
        unsafe {
            let par = &*(*self.in_vstream).codecpar;
            (par.color_space, par.color_range)
        }
    }

    fn open_worker_video_codec(&self) -> Result<AvCodecCtx, JobResult> {
        let vpar = unsafe { (*self.in_vstream).codecpar };
        open_keyframe_video_codec(vpar, 1)
    }

    /// Reports whether the video stream has a usable container keyframe index
    /// (e.g. MKV Cues or MP4 stss) covering at least half of `duration_ms`.
    /// Truncated / Cues-less MKV files typically contain 0-2 stub entries from
    /// header probing and should fall back to a single sequential streaming pass.
    fn has_usable_video_index(&self, duration_ms: i64) -> bool {
        if !self.ifmt.is_seekable() || self.vtb.den <= 0 {
            return false;
        }
        let count = unsafe { ffi::avformat_index_get_entries_count(self.in_vstream) };
        if count <= 0 {
            return false;
        }
        if duration_ms < 60_000 {
            return true;
        }
        if count < 4 {
            return false;
        }
        let last = unsafe { ffi::avformat_index_get_entry(self.in_vstream, count - 1) };
        if last.is_null() {
            return false;
        }
        let nopts = av_nopts();
        let last_ts = unsafe { (*last).timestamp };
        if last_ts == nopts {
            return false;
        }
        let last_us = unsafe { ffi::av_rescale_q(last_ts, self.vtb, rational(1, 1_000_000)) };
        let last_ms = last_us.saturating_sub(self.start_us) / 1000;
        last_ms >= duration_ms / 2
    }

    /// Triggers lazy container index loading (FFmpeg's `matroska` demuxer defers
    /// parsing MKV `Cues` until the first `av_seek_frame`) and then checks whether
    /// a usable keyframe index covering the media is present.
    fn prime_and_check_video_index(&mut self, duration_ms: i64) -> bool {
        if !self.ifmt.is_seekable() {
            return false;
        }
        if self.has_usable_video_index(duration_ms) {
            return true;
        }
        let fmt_ptr = self.ifmt.as_mut_ptr();
        unsafe {
            let _ = ffi::av_seek_frame(
                fmt_ptr,
                -1,
                self.start_us,
                ffi::AVSEEK_FLAG_BACKWARD as c_int,
            );
        }
        if let Some(ref mut audio) = self.audio {
            audio.flush_on_seek();
        }
        self.has_usable_video_index(duration_ms)
    }

    /// Snaps synthetic grid targets onto the container's actual video keyframe
    /// index (`AVIndexEntry`) and deduplicates targets that resolve to the same
    /// keyframe, eliminating redundant NAS reads and duplicate IDR decodes.
    fn snap_and_dedup_targets(&self, targets: &[SeekTarget]) -> Vec<PlannedTarget> {
        if targets.is_empty() || self.vtb.den <= 0 {
            return targets
                .iter()
                .map(|t| PlannedTarget {
                    ts_ms: t.ts_ms,
                    seek_vts: None,
                    index_id: None,
                    index_pos: None,
                    want_bif: t.want_bif,
                    want_luma: t.want_luma,
                })
                .collect();
        }
        let us_tb = rational(1, 1_000_000);
        let snapped: Vec<PlannedTarget> = targets
            .iter()
            .map(|t| {
                let target_us = self.start_us.saturating_add(t.ts_ms.saturating_mul(1000));
                let target_vts = unsafe { ffi::av_rescale_q(target_us, us_tb, self.vtb) };
                let idx = unsafe {
                    ffi::av_index_search_timestamp(
                        self.in_vstream,
                        target_vts,
                        ffi::AVSEEK_FLAG_BACKWARD as c_int,
                    )
                };
                if idx >= 0 {
                    let entry = unsafe { ffi::avformat_index_get_entry(self.in_vstream, idx) };
                    if !entry.is_null() {
                        let (ets, epos) = unsafe { ((*entry).timestamp, (*entry).pos) };
                        return PlannedTarget {
                            ts_ms: t.ts_ms,
                            seek_vts: Some(ets),
                            index_id: Some(idx),
                            index_pos: (epos >= 0).then_some(epos),
                            want_bif: t.want_bif,
                            want_luma: t.want_luma,
                        };
                    }
                }
                PlannedTarget {
                    ts_ms: t.ts_ms,
                    seek_vts: None,
                    index_id: None,
                    index_pos: None,
                    want_bif: t.want_bif,
                    want_luma: t.want_luma,
                }
            })
            .collect();
        dedup_snapped_targets(snapped)
    }

    fn pkt_ts_ms(&self, pkt: *const ffi::AVPacket, fallback_ms: i64) -> i64 {
        let nopts = av_nopts();
        let raw_ts = unsafe {
            let p = &*pkt;
            if p.pts != nopts {
                p.pts
            } else if p.dts != nopts {
                p.dts
            } else {
                nopts
            }
        };
        if raw_ts != nopts && self.vtb.den > 0 {
            let pkt_us = unsafe { ffi::av_rescale_q(raw_ts, self.vtb, rational(1, 1_000_000)) };
            (pkt_us.saturating_sub(self.start_us) / 1000).max(0)
        } else {
            fallback_ms
        }
    }

    /// Seeks monotonically to `target`, samples a short snippet of the primary audio
    /// stream inline, and returns the raw compressed keyframe `AVPacket` (zero-copy)
    /// for parallel decoding by worker threads without decoding video on the I/O thread.
    fn read_keyframe_for_pipeline(
        &mut self,
        target: PlannedTarget,
        do_seek: bool,
        last_key_pos: &mut Option<i64>,
        cancel: &CancelState,
    ) -> Result<Option<(i64, SendPacket)>, JobResult> {
        let fmt_ptr = self.ifmt.as_mut_ptr();
        if do_seek {
            unsafe {
                if let Some(seek_vts) = target.seek_vts {
                    let _ = ffi::av_seek_frame(
                        fmt_ptr,
                        self.vidx,
                        seek_vts,
                        ffi::AVSEEK_FLAG_BACKWARD as c_int,
                    );
                } else {
                    let _ = ffi::av_seek_frame(
                        fmt_ptr,
                        -1,
                        self.start_us + target.ts_ms * 1000,
                        ffi::AVSEEK_FLAG_BACKWARD as c_int,
                    );
                }
            }
            if let Some(ref mut audio) = self.audio {
                audio.flush_on_seek();
            }
        }

        let need_video = target.want_bif || target.want_luma;
        let mut audio_us_measured: i64 = 0;
        let mut key_out: Option<(i64, SendPacket)> = None;

        if need_video {
            let mut packets_seen = 0usize;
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
                let (is_key, pos) = unsafe {
                    let p = &*self.pkt.as_ptr();
                    ((p.flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0, p.pos)
                };
                if !is_key {
                    continue;
                }
                if pos >= 0 && Some(pos) == *last_key_pos {
                    self.pkt.unref();
                    return Ok(None);
                }
                if pos >= 0 {
                    *last_key_pos = Some(pos);
                }
                let pkt_ts = self.pkt_ts_ms(self.pkt.as_ptr(), target.ts_ms);
                let Some(mut moved) = AvPacket::alloc() else {
                    return Err(JobResult::error("oom", false, "failed to allocate AVPacket"));
                };
                unsafe {
                    ffi::av_packet_move_ref(moved.as_mut_ptr(), self.pkt.as_mut_ptr());
                }
                key_out = Some((pkt_ts, SendPacket(moved)));
                break;
            }
        }

        // Gather a short primary-audio snippet at this seek point (typically already buffered in AVIO).
        if (key_out.is_some() || !need_video)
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

        Ok(key_out)
    }

    /// Single-pass sequential streaming fallback for seekable files lacking a usable
    /// keyframe index (e.g. Cues-less or truncated MKV). Never invokes `av_seek_frame`,
    /// samples primary audio only near target intervals, and dispatches matched keyframes
    /// zero-copy into the parallel decode pipeline.
    fn stream_keyframes_for_pipeline<F>(
        &mut self,
        targets: &[SeekTarget],
        cancel: &CancelState,
        mut on_keyframe: F,
    ) -> Result<(), JobResult>
    where
        F: FnMut(usize, i64, bool, bool, SendPacket) -> Result<(), JobResult>,
    {
        if targets.is_empty() {
            return Ok(());
        }
        let fmt_ptr = self.ifmt.as_mut_ptr();
        let nopts = av_nopts();
        let us_tb = rational(1, 1_000_000);
        let atb = self
            .aidx
            .map(|idx| unsafe { (**(*fmt_ptr).streams.add(idx as usize)).time_base });

        let mut next_target = 0usize;
        let mut seq = 0usize;
        let mut audio_next_idx = 0usize;
        let mut audio_window_measured: i64 = SEEK_AUDIO_SAMPLE_US;

        loop {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(seq as i64));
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

            let sidx = unsafe { (*self.pkt.as_ptr()).stream_index };
            if Some(sidx) == self.aidx {
                if let (Some(ref mut audio), Some(ref mut aframe), Some(tb)) =
                    (&mut self.audio, &mut self.audio_frame, atb)
                {
                    if !audio.is_invalid() && tb.den > 0 {
                        let raw_ts = unsafe {
                            let p = &*self.pkt.as_ptr();
                            if p.pts != nopts { p.pts } else { p.dts }
                        };
                        if raw_ts != nopts {
                            let pkt_us = unsafe { ffi::av_rescale_q(raw_ts, tb, us_tb) };
                            let pkt_ms = pkt_us.saturating_sub(self.start_us) / 1000;
                            while audio_next_idx < targets.len()
                                && pkt_ms >= targets[audio_next_idx].ts_ms
                            {
                                audio_window_measured = 0;
                                audio_next_idx += 1;
                            }
                        }
                        if audio_window_measured < SEEK_AUDIO_SAMPLE_US {
                            audio_window_measured += audio.send_packet(
                                self.pkt.as_ptr(),
                                aframe,
                                self.start_us,
                                self.timeline_duration_us,
                            );
                        }
                    }
                }
                continue;
            }
            if sidx != self.vidx || next_target >= targets.len() {
                continue;
            }
            let is_key =
                unsafe { ((*self.pkt.as_ptr()).flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0 };
            if !is_key {
                continue;
            }
            let pkt_ts = self.pkt_ts_ms(self.pkt.as_ptr(), targets[next_target].ts_ms);
            if pkt_ts < targets[next_target].ts_ms && next_target > 0 {
                continue;
            }
            let mut want_bif = false;
            let mut want_luma = false;
            while next_target < targets.len() && targets[next_target].ts_ms <= pkt_ts {
                want_bif |= targets[next_target].want_bif;
                want_luma |= targets[next_target].want_luma;
                next_target += 1;
            }
            if !want_bif && !want_luma {
                continue;
            }
            let Some(mut moved) = AvPacket::alloc() else {
                return Err(JobResult::error("oom", false, "failed to allocate AVPacket"));
            };
            unsafe {
                ffi::av_packet_move_ref(moved.as_mut_ptr(), self.pkt.as_mut_ptr());
            }
            on_keyframe(seq, pkt_ts, want_bif, want_luma, SendPacket(moved))?;
            seq += 1;
        }
        Ok(())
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

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct PlannedTarget {
    ts_ms: i64,
    seek_vts: Option<i64>,
    index_id: Option<c_int>,
    index_pos: Option<i64>,
    want_bif: bool,
    want_luma: bool,
}

fn dedup_snapped_targets(snapped: Vec<PlannedTarget>) -> Vec<PlannedTarget> {
    let mut out: Vec<PlannedTarget> = Vec::with_capacity(snapped.len());
    for t in snapped {
        if let Some(last) = out.last_mut() {
            let same_idx = t.index_id.is_some() && t.index_id == last.index_id;
            let same_pos = t.index_pos.is_some() && t.index_pos == last.index_pos;
            if same_idx || same_pos {
                last.want_bif |= t.want_bif;
                last.want_luma |= t.want_luma;
                continue;
            }
        }
        out.push(t);
    }
    out
}

/// Exclusively owned `AvPacket` moved zero-copy (`av_packet_move_ref`) from the
/// single monotonic I/O reader thread to a parallel keyframe decode worker.
struct SendPacket(AvPacket);
unsafe impl Send for SendPacket {}

/// Exclusively owned `AvCodecCtx` opened before spawning and moved to a single
/// decode worker thread. Independent `AVCodecContext` instances are thread-safe.
struct SendDecoder(AvCodecCtx);
unsafe impl Send for SendDecoder {}

struct KeyframeWorkItem {
    seq: usize,
    ts_ms: i64,
    want_bif: bool,
    want_luma: bool,
    pkt: SendPacket,
}

struct DecodedKeyframeOut {
    seq: usize,
    ts_ms: i64,
    luma: Option<FrameLumaSample>,
    jpeg: Option<Vec<u8>>,
}

struct QueueState<T> {
    buf: VecDeque<T>,
    closed: bool,
}

/// Bounded multi-consumer work queue using only `std::sync` (zero extra crates),
/// providing backpressure on the reader thread and prompt cancellation wakeup.
struct BoundedWorkQueue<T> {
    cap: usize,
    state: Mutex<QueueState<T>>,
    not_empty: Condvar,
    not_full: Condvar,
}

impl<T> BoundedWorkQueue<T> {
    fn new(cap: usize) -> Self {
        let eff = cap.max(1);
        Self {
            cap: eff,
            state: Mutex::new(QueueState {
                buf: VecDeque::with_capacity(eff),
                closed: false,
            }),
            not_empty: Condvar::new(),
            not_full: Condvar::new(),
        }
    }

    fn push(&self, item: T, cancel: &CancelState) -> bool {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        loop {
            if g.closed || cancel.is_canceled_or_shutdown() {
                return false;
            }
            if g.buf.len() < self.cap {
                g.buf.push_back(item);
                self.not_empty.notify_one();
                return true;
            }
            let (next_g, _) = self
                .not_full
                .wait_timeout(g, QUEUE_WAIT_SLICE)
                .unwrap_or_else(|e| e.into_inner());
            g = next_g;
        }
    }

    fn pop(&self, cancel: &CancelState) -> Option<T> {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        loop {
            if cancel.is_canceled_or_shutdown() {
                return None;
            }
            if let Some(item) = g.buf.pop_front() {
                self.not_full.notify_one();
                return Some(item);
            }
            if g.closed {
                return None;
            }
            let (next_g, _) = self
                .not_empty
                .wait_timeout(g, QUEUE_WAIT_SLICE)
                .unwrap_or_else(|e| e.into_inner());
            g = next_g;
        }
    }

    fn close(&self) {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        g.closed = true;
        self.not_empty.notify_all();
        self.not_full.notify_all();
    }
}

fn decode_single_keyframe(
    vdec_ctx: &mut AvCodecCtx,
    pkt: &AvPacket,
    frame: &mut AvFrame,
    vtb: ffi::AVRational,
    start_us: i64,
    fallback_ts_ms: i64,
) -> Option<i64> {
    unsafe {
        ffi::avcodec_flush_buffers(vdec_ctx.as_mut_ptr());
    }
    let send_rc = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), pkt.as_ptr()) };
    if send_rc < 0 {
        return None;
    }
    frame.unref();
    let mut recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), frame.as_mut_ptr()) };
    if recv_rc == av_err_eagain() {
        // H.264/HEVC B-frame DPB holds single IDR frames until drained.
        let _ = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), ptr::null()) };
        frame.unref();
        recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), frame.as_mut_ptr()) };
        unsafe {
            ffi::avcodec_flush_buffers(vdec_ctx.as_mut_ptr());
        }
    }
    if recv_rc != 0 {
        return None;
    }
    let nopts = av_nopts();
    let raw_pts = unsafe {
        let f = frame.as_ptr();
        if (*f).best_effort_timestamp != nopts {
            (*f).best_effort_timestamp
        } else {
            (*f).pts
        }
    };
    if raw_pts != nopts && vtb.den > 0 {
        let frame_us = unsafe { ffi::av_rescale_q(raw_pts, vtb, rational(1, 1_000_000)) };
        Some((frame_us.saturating_sub(start_us) / 1000).max(0))
    } else {
        Some(fallback_ts_ms)
    }
}

fn process_keyframe_work_item(
    item: KeyframeWorkItem,
    vdec_ctx: &mut AvCodecCtx,
    frame: &mut AvFrame,
    thumb: &mut Option<ThumbnailPipeline>,
    color_space: ffi::AVColorSpace,
    color_range: ffi::AVColorRange,
    width: i32,
    vtb: ffi::AVRational,
    start_us: i64,
) -> Result<Option<DecodedKeyframeOut>, JobResult> {
    let Some(actual_ts_ms) =
        decode_single_keyframe(vdec_ctx, &item.pkt.0, frame, vtb, start_us, item.ts_ms)
    else {
        return Ok(None);
    };
    let frame_ptr = frame.as_mut_ptr();
    let luma = if item.want_luma {
        unsafe { sample_frame_luma(frame_ptr) }.map(|(mean_luma, dark_ratio)| FrameLumaSample {
            ts_ms: actual_ts_ms,
            mean_luma,
            dark_ratio,
        })
    } else {
        None
    };
    let jpeg = if item.want_bif {
        if thumb.is_none() {
            *thumb = Some(ThumbnailPipeline::init_with_color(
                frame_ptr,
                color_space,
                color_range,
                width,
            )?);
        }
        let mut buf = Vec::with_capacity(8 * 1024);
        if let Some(ref mut pipe) = *thumb {
            if pipe.encode_frame_into(frame_ptr, &mut buf).is_some() {
                Some(buf)
            } else {
                None
            }
        } else {
            None
        }
    } else {
        None
    };
    frame.unref();
    Ok(Some(DecodedKeyframeOut {
        seq: item.seq,
        ts_ms: actual_ts_ms,
        luma,
        jpeg,
    }))
}

fn collect_fused_targets_pipeline(
    dec: &mut KeyframeVideoDecoder,
    targets: &[SeekTarget],
    duration_ms: i64,
    bif: &mut BifCollector,
    samples: &mut Vec<FrameLumaSample>,
    cancel: &Arc<CancelState>,
) -> Result<Option<(usize, Vec<Bucket>)>, JobResult> {
    if targets.is_empty() {
        return Ok(dec.take_audio_buckets());
    }

    let has_index = dec.prime_and_check_video_index(duration_ms);
    // Apply OS page-cache hint matching actual access pattern:
    // RANDOM disables read-ahead waste on indexed seeks; SEQUENTIAL enables kernel
    // read-ahead for single-pass streaming over Cues-less / truncated containers.
    dec.hint_access_pattern(has_index);

    let planned = if has_index {
        dec.snap_and_dedup_targets(targets)
    } else {
        Vec::new()
    };
    let work_estimate = if has_index {
        planned.len()
    } else {
        targets.len()
    };

    let avail = std::thread::available_parallelism()
        .map(|n| n.get())
        .unwrap_or(1);
    let desired_workers = if work_estimate >= PARALLEL_BIF_MIN_FRAMES {
        avail.clamp(2, PIPELINE_MAX_DECODE_WORKERS)
    } else {
        1
    };

    let permit = if desired_workers > 1 {
        shared_thread_budget().acquire_up_to(desired_workers)
    } else {
        shared_thread_budget().acquire_up_to(0)
    };
    let worker_count = permit.count();

    let mut worker_decoders: Vec<SendDecoder> = Vec::with_capacity(worker_count);
    if worker_count >= 2 {
        for _ in 0..worker_count {
            match dec.open_worker_video_codec() {
                Ok(ctx) => worker_decoders.push(SendDecoder(ctx)),
                Err(_) => {
                    worker_decoders.clear();
                    break;
                }
            }
        }
    }

    // Single-threaded fallback for tiny clips or under tight thread-budget contention.
    if worker_decoders.len() < 2 {
        drop(permit);
        let (color_space, color_range) = dec.video_color_defaults();
        let width = bif.width();
        let vtb = dec.vtb;
        let start_us = dec.start_us;
        let mut local_dec = dec.open_worker_video_codec()?;
        let mut local_frame = AvFrame::alloc()
            .ok_or_else(|| JobResult::error("oom", false, "failed to allocate AVFrame"))?;
        let mut local_thumb: Option<ThumbnailPipeline> = None;

        if has_index {
            let mut last_key_pos: Option<i64> = None;
            for (seq, pt) in planned.iter().copied().enumerate() {
                let do_seek = seq > 0 || pt.ts_ms > 0 || pt.seek_vts.is_some();
                if let Some((pkt_ts, pkt)) =
                    dec.read_keyframe_for_pipeline(pt, do_seek, &mut last_key_pos, cancel)?
                {
                    if let Some(out) = process_keyframe_work_item(
                        KeyframeWorkItem {
                            seq,
                            ts_ms: pkt_ts,
                            want_bif: pt.want_bif,
                            want_luma: pt.want_luma,
                            pkt,
                        },
                        &mut local_dec,
                        &mut local_frame,
                        &mut local_thumb,
                        color_space,
                        color_range,
                        width,
                        vtb,
                        start_us,
                    )? {
                        if let Some(s) = out.luma {
                            if samples.len() < MAX_SCAN_FRAMES {
                                samples.push(s);
                            }
                        }
                        if let Some(ref jpeg) = out.jpeg {
                            bif.push_encoded_frame(out.ts_ms, jpeg);
                        }
                    }
                }
            }
        } else {
            dec.stream_keyframes_for_pipeline(targets, cancel, |seq, pkt_ts, wb, wl, pkt| {
                if let Some(out) = process_keyframe_work_item(
                    KeyframeWorkItem {
                        seq,
                        ts_ms: pkt_ts,
                        want_bif: wb,
                        want_luma: wl,
                        pkt,
                    },
                    &mut local_dec,
                    &mut local_frame,
                    &mut local_thumb,
                    color_space,
                    color_range,
                    width,
                    vtb,
                    start_us,
                )? {
                    if let Some(s) = out.luma {
                        if samples.len() < MAX_SCAN_FRAMES {
                            samples.push(s);
                        }
                    }
                    if let Some(ref jpeg) = out.jpeg {
                        bif.push_encoded_frame(out.ts_ms, jpeg);
                    }
                }
                Ok(())
            })?;
        }
        return Ok(dec.take_audio_buckets());
    }

    // Decoupled 1-Reader -> N-Decode-Workers pipeline:
    // - 1 strictly monotonic reader thread drives all NAS/disk I/O + inline audio sampling.
    // - N worker threads decode independent IDR keyframes, sample luma, and encode JPEGs in parallel.
    let (color_space, color_range) = dec.video_color_defaults();
    let width = bif.width();
    let vtb = dec.vtb;
    let start_us = dec.start_us;
    let queue = BoundedWorkQueue::<KeyframeWorkItem>::new(worker_decoders.len() * 3);

    let (reader_res, worker_results) = std::thread::scope(|scope| {
        let mut handles = Vec::with_capacity(worker_decoders.len());
        for send_dec in worker_decoders {
            let q = &queue;
            let cancel_ref = cancel;
            handles.push(scope.spawn(move || -> Result<Vec<DecodedKeyframeOut>, JobResult> {
                let mut send_dec = send_dec;
                let mut frame = AvFrame::alloc()
                    .ok_or_else(|| JobResult::error("oom", false, "failed to allocate AVFrame"))?;
                let mut thumb: Option<ThumbnailPipeline> = None;
                let mut local_out: Vec<DecodedKeyframeOut> = Vec::new();
                while let Some(item) = q.pop(cancel_ref) {
                    if let Some(done) = process_keyframe_work_item(
                        item,
                        &mut send_dec.0,
                        &mut frame,
                        &mut thumb,
                        color_space,
                        color_range,
                        width,
                        vtb,
                        start_us,
                    )? {
                        local_out.push(done);
                    }
                }
                Ok(local_out)
            }));
        }

        let r_res: Result<(), JobResult> = if has_index {
            let mut last_key_pos: Option<i64> = None;
            let mut err: Result<(), JobResult> = Ok(());
            for (seq, pt) in planned.iter().copied().enumerate() {
                let do_seek = seq > 0 || pt.ts_ms > 0 || pt.seek_vts.is_some();
                match dec.read_keyframe_for_pipeline(pt, do_seek, &mut last_key_pos, cancel) {
                    Ok(Some((pkt_ts, pkt))) => {
                        if !queue.push(
                            KeyframeWorkItem {
                                seq,
                                ts_ms: pkt_ts,
                                want_bif: pt.want_bif,
                                want_luma: pt.want_luma,
                                pkt,
                            },
                            cancel,
                        ) {
                            break;
                        }
                    }
                    Ok(None) => {}
                    Err(e) => {
                        err = Err(e);
                        break;
                    }
                }
            }
            err
        } else {
            dec.stream_keyframes_for_pipeline(targets, cancel, |seq, pkt_ts, wb, wl, pkt| {
                if !queue.push(
                    KeyframeWorkItem {
                        seq,
                        ts_ms: pkt_ts,
                        want_bif: wb,
                        want_luma: wl,
                        pkt,
                    },
                    cancel,
                ) {
                    return Err(JobResult::canceled(seq as i64));
                }
                Ok(())
            })
        };
        queue.close();

        let mut results = Vec::with_capacity(handles.len());
        for handle in handles {
            match handle.join() {
                Ok(res) => results.push(res),
                Err(_) => results.push(Err(JobResult::error(
                    "bif_worker_panicked",
                    false,
                    "parallel keyframe decode worker thread panicked",
                ))),
            }
        }
        (r_res, results)
    });
    drop(permit);

    if cancel.is_canceled_or_shutdown() {
        return Err(JobResult::canceled(bif.len() as i64));
    }
    reader_res?;

    let mut all_out: Vec<DecodedKeyframeOut> = Vec::with_capacity(work_estimate);
    for res in worker_results {
        all_out.extend(res?);
    }
    all_out.sort_unstable_by_key(|o| o.seq);

    for item in all_out {
        if let Some(s) = item.luma {
            if samples.len() < MAX_SCAN_FRAMES {
                samples.push(s);
            }
        }
        if let Some(ref jpeg) = item.jpeg {
            bif.push_encoded_frame(item.ts_ms, jpeg);
        }
    }

    Ok(dec.take_audio_buckets())
}

pub fn parse_analyze_video_spec(spec: Option<&RawValue>) -> Result<AnalyzeVideoSpec, WireError> {
    parse_raw_spec(spec, "analyze_video")
}

/// Single-pass `analyze_video` execution: opens the video demuxer, keyframe
/// decoder, and primary audio decoder ONCE, snaps targets to the container's
/// keyframe index (or streams sequentially on Cues-less files), and feeds a
/// decoupled 1-reader -> N-worker keyframe decode/scale/JPEG pipeline.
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
        match collect_fused_targets_pipeline(
            &mut dec,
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
                None,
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

    #[test]
    fn dedup_snapped_targets_coalesces_duplicate_keyframes_by_index_and_pos() {
        let input = vec![
            PlannedTarget {
                ts_ms: 0,
                seek_vts: Some(0),
                index_id: Some(0),
                index_pos: Some(1000),
                want_bif: true,
                want_luma: false,
            },
            PlannedTarget {
                ts_ms: 4_000,
                seek_vts: Some(0),
                index_id: Some(0),
                index_pos: Some(1000),
                want_bif: false,
                want_luma: true,
            },
            PlannedTarget {
                ts_ms: 10_000,
                seek_vts: Some(6_000),
                index_id: Some(1),
                index_pos: Some(500_000),
                want_bif: true,
                want_luma: false,
            },
            PlannedTarget {
                ts_ms: 12_000,
                seek_vts: Some(6_000),
                index_id: Some(2),
                index_pos: Some(500_000), // distinct index entry, identical file offset
                want_bif: false,
                want_luma: true,
            },
        ];
        let out = dedup_snapped_targets(input);
        assert_eq!(out.len(), 2);
        assert!(out[0].want_bif && out[0].want_luma);
        assert!(out[1].want_bif && out[1].want_luma);
    }

    #[test]
    fn bounded_work_queue_transfers_items_across_consumers_and_respects_cancel() {
        let q = BoundedWorkQueue::<usize>::new(4);
        let cancel = CancelState::new();
        let total = 64usize;
        let collected: Vec<usize> = std::thread::scope(|s| {
            let mut handles = Vec::new();
            for _ in 0..3 {
                let qr = &q;
                let cr = &cancel;
                handles.push(s.spawn(move || {
                    let mut v = Vec::new();
                    while let Some(x) = qr.pop(cr) {
                        v.push(x);
                    }
                    v
                }));
            }
            for i in 0..total {
                assert!(q.push(i, &cancel));
            }
            q.close();
            let mut all = Vec::with_capacity(total);
            for h in handles {
                all.extend(h.join().unwrap());
            }
            all
        });
        let mut sorted = collected;
        sorted.sort_unstable();
        assert_eq!(sorted, (0..total).collect::<Vec<_>>());

        // Canceled state unblocks push/pop immediately.
        let q2 = BoundedWorkQueue::<usize>::new(1);
        let cancel2 = CancelState::new();
        assert!(q2.push(1, &cancel2));
        cancel2.set_canceled(true);
        assert!(!q2.push(2, &cancel2));
        assert_eq!(q2.pop(&cancel2), None);
    }
}
