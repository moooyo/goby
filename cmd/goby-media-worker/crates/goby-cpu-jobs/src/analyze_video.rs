use std::ffi::c_int;
use std::io::Write;
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use goby_helper_wire::{
    deserialize_null_default, parse_raw_spec, CancelState, JobInput, JobOutput, JobResult,
    WireError,
};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, rational, AvCodecCtx, AvFormatInput,
    AvFrame, AvPacket, OpenInput,
};

use crate::bif::{
    encode_bif_v0, normalize_bif_params, BifCollector, MAX_PACKETS_PER_SEEK,
};
use crate::detect_markers::{
    detect_markers_from_samples, sample_frame_luma, DetectedMarker, DetectionConfig,
    FrameLumaSample, MAX_SCAN_FRAMES, MAX_SCAN_PACKETS,
};
use crate::probe::{extract_chapters, ProbeChapterFact};

/// Shared keyframe-only video demuxer + decoder (`AVDISCARD_NONKEY`) used by
/// `build_bif`, `detect_markers`, and single-pass `analyze_video` so container
/// open, stream selection, seek-stride decoding, and window scanning live in
/// exactly one place.
pub(crate) struct KeyframeVideoDecoder {
    ifmt: AvFormatInput,
    vidx: c_int,
    in_vstream: *mut ffi::AVStream,
    vtb: ffi::AVRational,
    vdec_ctx: AvCodecCtx,
    pkt: AvPacket,
    frame: AvFrame,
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

        // Discard all non-video streams to avoid unnecessary demux allocations.
        for i in 0..nb_streams {
            if i as c_int != vidx {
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

        Ok(Self {
            ifmt,
            vidx,
            in_vstream,
            vtb,
            vdec_ctx,
            pkt,
            frame,
            start_us,
            duration_ms,
            chapters,
        })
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

    fn frame_ts_ms(&self) -> Option<i64> {
        let nopts = av_nopts();
        let raw_pts = unsafe { (*self.frame.as_ptr()).best_effort_timestamp };
        if raw_pts != nopts && self.vtb.den > 0 {
            Some(unsafe { ffi::av_rescale_q(raw_pts, self.vtb, rational(1, 1000)) }.max(0))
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
        }

        let mut packets_seen = 0usize;
        let mut sent_any = false;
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
            if unsafe { (*self.pkt.as_ptr()).stream_index } != self.vidx {
                continue;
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
                    sent_any = true;
                }

                self.frame.unref();
                let recv_rc = unsafe {
                    ffi::avcodec_receive_frame(self.vdec_ctx.as_mut_ptr(), self.frame.as_mut_ptr())
                };
                if recv_rc == 0 {
                    self.pkt.unref();
                    return Ok(true);
                }
                if !resend || recv_rc < 0 {
                    self.pkt.unref();
                    break;
                }
            }
        }

        if sent_any {
            let _ = unsafe { ffi::avcodec_send_packet(self.vdec_ctx.as_mut_ptr(), ptr::null()) };
            self.frame.unref();
            let recv_rc = unsafe {
                ffi::avcodec_receive_frame(self.vdec_ctx.as_mut_ptr(), self.frame.as_mut_ptr())
            };
            if recv_rc == 0 {
                return Ok(true);
            }
        }
        Ok(false)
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
        let ms_tb = rational(1, 1000);

        if win_start_ms > 0 && self.ifmt.is_seekable() {
            unsafe {
                let seek_ts = ffi::av_rescale_q(win_start_ms, ms_tb, self.vtb);
                let _ = ffi::av_seek_frame(
                    fmt_ptr,
                    self.vidx,
                    seek_ts,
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
            if stream_idx != self.vidx {
                continue;
            }
            if require_pkt_key_flag && (pkt_flags & (ffi::AV_PKT_FLAG_KEY as c_int)) == 0 {
                continue;
            }
            if win_end_ms < i64::MAX && raw_ts != nopts && self.vtb.den > 0 {
                let pkt_ms = unsafe { ffi::av_rescale_q(raw_ts, self.vtb, ms_tb) };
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

/// Request payload for `op: "run", kind: "analyze_video"`.
/// Fuses `build_bif` and `detect_markers` into a single keyframe decode pass,
/// also returning container chapters and duration without any extra re-probe.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
pub struct AnalyzeVideoSpec {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub duration_ms: i64,

    // BIF controls
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub generate_bif: bool,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub interval_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub width: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub max_frames: i32,

    // Marker detection controls
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub detect_markers: bool,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub min_media_duration_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub intro_max_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub black_luma_threshold: f32,
}

pub fn parse_analyze_video_spec(spec: Option<&RawValue>) -> Result<AnalyzeVideoSpec, WireError> {
    parse_raw_spec(spec, "analyze_video")
}

/// Structured result emitted in `OutgoingMessage::Done.result` for `analyze_video`.
/// When `generate_bif` is true and an `out` FD is attached, the binary BIF v0
/// archive is streamed to `out` and `bif_frames` reports its frame count.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct AnalyzeVideoOutput {
    pub bif_frames: usize,
    pub bif_interval_ms: u32,
    pub markers: Vec<DetectedMarker>,
    pub chapters: Vec<ProbeChapterFact>,
    pub frames_scanned: usize,
    pub duration_ms: i64,
}

/// Single-pass `analyze_video` execution: opens the video demuxer & keyframe
/// decoder ONCE, decodes each needed keyframe ONCE, feeds luma stats into
/// intro/credits detection AND scaled JPEG thumbnails into the BIF v0 archive,
/// and returns container chapters + duration alongside markers and BIF count.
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

    let mut dec = match KeyframeVideoDecoder::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        1,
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

    let mut bif = BifCollector::new(width, max_frames as usize);
    let mut samples: Vec<FrameLumaSample> = Vec::with_capacity(if run_markers { 128 } else { 0 });

    let intro_end_ms = cfg.intro_max_ms.min((duration_ms * 45) / 100);
    let credits_start_ms = ((duration_ms * 72) / 100).max(intro_end_ms);

    if want_bif && run_markers && dec.is_seekable() && duration_ms > 0 {
        let mut next_bif_target_ms: i64 = 0;

        // Segment A: [0, intro_end_ms] sequential keyframes -> BOTH luma samples AND BIF thumbnails.
        if let Err(res) = dec.scan_keyframes(
            0,
            intro_end_ms,
            true,
            MAX_SCAN_FRAMES,
            cancel,
            |ts_opt, frame_ptr, vstream| {
                let ts_ms = ts_opt.unwrap_or(0);
                if ts_ms <= intro_end_ms + 2_000 {
                    if let Some((mean_luma, dark_ratio)) = unsafe { sample_frame_luma(frame_ptr) } {
                        samples.push(FrameLumaSample {
                            ts_ms,
                            mean_luma,
                            dark_ratio,
                        });
                    }
                }
                if !bif.is_full() && ts_ms >= next_bif_target_ms {
                    bif.push_decoded_frame(frame_ptr, vstream)?;
                    next_bif_target_ms =
                        ((ts_ms / interval_ms) + 1).saturating_mul(interval_ms);
                }
                Ok(true)
            },
        ) {
            return (res, None);
        }

        // Segment B: (intro_end_ms, credits_start_ms) seek-stride -> BIF-only (skips interior GOPs!).
        while !bif.is_full() && next_bif_target_ms < credits_start_ms {
            match dec.seek_and_decode_next(next_bif_target_ms, true, cancel) {
                Ok(true) => {
                    let frame_ptr = dec.current_frame_mut();
                    let vstream = dec.in_vstream();
                    if let Err(res) = bif.push_decoded_frame(frame_ptr, vstream) {
                        dec.unref_frame();
                        return (res, None);
                    }
                    dec.unref_frame();
                }
                Ok(false) => break,
                Err(res) => return (res, None),
            }
            next_bif_target_ms = next_bif_target_ms.saturating_add(interval_ms);
        }

        // Segment C: [credits_start_ms, duration_ms] sequential keyframes -> BOTH luma AND BIF.
        if !cancel.is_canceled_or_shutdown() && credits_start_ms < duration_ms {
            let max_rem = MAX_SCAN_FRAMES.saturating_sub(samples.len()).max(64);
            let _ = dec.scan_keyframes(
                credits_start_ms,
                duration_ms,
                true,
                max_rem,
                cancel,
                |ts_opt, frame_ptr, vstream| {
                    let ts_ms = ts_opt.unwrap_or(credits_start_ms);
                    if ts_ms >= credits_start_ms.saturating_sub(2_000)
                        && ts_ms <= duration_ms + 2_000
                    {
                        if let Some((mean_luma, dark_ratio)) =
                            unsafe { sample_frame_luma(frame_ptr) }
                        {
                            samples.push(FrameLumaSample {
                                ts_ms,
                                mean_luma,
                                dark_ratio,
                            });
                        }
                    }
                    if !bif.is_full() && ts_ms >= next_bif_target_ms {
                        bif.push_decoded_frame(frame_ptr, vstream)?;
                        next_bif_target_ms =
                            ((ts_ms / interval_ms) + 1).saturating_mul(interval_ms);
                    }
                    Ok(true)
                },
            );
        }
    } else if want_bif && run_markers {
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
                if (ts_ms <= intro_end_ms + 2_000 || ts_ms >= credits_start_ms.saturating_sub(2_000))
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
                    bif.push_decoded_frame(frame_ptr, vstream)?;
                    next_bif_target_ms = ts_ms.saturating_add(interval_ms);
                }
                Ok(!bif.is_full() || samples.len() < MAX_SCAN_FRAMES)
            },
        ) {
            return (res, None);
        }
    } else {
        if want_bif {
            if let Err(res) =
                crate::bif::collect_bif_from_decoder(&mut dec, interval_ms, max_frames, &mut bif, cancel)
            {
                return (res, None);
            }
        }
        if run_markers {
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
    }

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled((bif.len() + samples.len()) as i64), None);
    }

    let bif_frames = bif.into_frames();
    let bif_count = bif_frames.len();
    if let Some(ref mut out) = out_file {
        if want_bif {
            if let Err(e) = encode_bif_v0(out, interval_ms as u32, &bif_frames) {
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
    let markers = if run_markers {
        detect_markers_from_samples(&samples, duration_ms, cfg)
    } else {
        Vec::new()
    };

    let output = AnalyzeVideoOutput {
        bif_frames: bif_count,
        bif_interval_ms: interval_ms as u32,
        markers,
        chapters,
        frames_scanned,
        duration_ms,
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
        };
        let raw = serde_json::to_value(&out).unwrap();
        let roundtrip: AnalyzeVideoOutput = serde_json::from_value(raw).unwrap();
        assert_eq!(roundtrip, out);
    }
}
