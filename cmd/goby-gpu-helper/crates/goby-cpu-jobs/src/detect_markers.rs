use std::ffi::c_int;
use std::fs::File;
use std::io;
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Deserializer, Serialize};

use goby_helper_wire::{CancelState, JobResult, JobStartPayload, WireError};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, rational, AvCodecCtx, AvFormatInput,
    AvFrame, AvPacket,
};

const DEFAULT_MIN_MEDIA_DURATION_MS: i64 = 180_000; // 3 minutes
const DEFAULT_INTRO_MAX_MS: i64 = 600_000; // first 10 minutes
const DEFAULT_MIN_INTRO_MS: i64 = 20_000;
const DEFAULT_MAX_INTRO_MS: i64 = 150_000;
const DEFAULT_MIN_CREDITS_MS: i64 = 20_000;
const DEFAULT_MAX_CREDITS_MS: i64 = 600_000;
const DEFAULT_BLACK_LUMA_THRESHOLD: f32 = 28.0;
const DEFAULT_DARK_PIXEL_THRESHOLD: u8 = 32;
const DEFAULT_CREDITS_DARK_LUMA: f32 = 48.0;
const MAX_SCAN_FRAMES: usize = 600;
const MAX_SCAN_PACKETS: usize = 250_000;

fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
pub struct DetectMarkersSpec {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub duration_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub min_media_duration_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub intro_max_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub black_luma_threshold: f32,
}

pub fn parse_detect_markers_spec(spec: serde_json::Value) -> Result<DetectMarkersSpec, WireError> {
    if spec.is_null() {
        return Err(WireError::Io(io::Error::new(
            io::ErrorKind::InvalidData,
            "empty detect_markers spec",
        )));
    }
    Ok(serde_json::from_value(spec)?)
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct DetectedMarker {
    pub kind: String,
    pub start_ms: i64,
    pub end_ms: i64,
    pub title: String,
    pub confidence: f32,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct DetectMarkersOutput {
    pub markers: Vec<DetectedMarker>,
    pub frames_scanned: usize,
    pub duration_ms: i64,
}

#[derive(Debug, Clone, Copy, PartialEq)]
pub struct FrameLumaSample {
    pub ts_ms: i64,
    pub mean_luma: f32,
    pub dark_ratio: f32,
}

#[derive(Debug, Clone, Copy)]
pub struct DetectionConfig {
    pub min_media_duration_ms: i64,
    pub intro_max_ms: i64,
    pub min_intro_ms: i64,
    pub max_intro_ms: i64,
    pub min_credits_ms: i64,
    pub max_credits_ms: i64,
    pub black_luma_threshold: f32,
}

impl Default for DetectionConfig {
    fn default() -> Self {
        Self {
            min_media_duration_ms: DEFAULT_MIN_MEDIA_DURATION_MS,
            intro_max_ms: DEFAULT_INTRO_MAX_MS,
            min_intro_ms: DEFAULT_MIN_INTRO_MS,
            max_intro_ms: DEFAULT_MAX_INTRO_MS,
            min_credits_ms: DEFAULT_MIN_CREDITS_MS,
            max_credits_ms: DEFAULT_MAX_CREDITS_MS,
            black_luma_threshold: DEFAULT_BLACK_LUMA_THRESHOLD,
        }
    }
}

impl DetectionConfig {
    fn from_spec(spec: &DetectMarkersSpec) -> Self {
        let mut cfg = Self::default();
        if spec.min_media_duration_ms > 0 {
            cfg.min_media_duration_ms = spec.min_media_duration_ms;
        }
        if spec.intro_max_ms > 0 {
            cfg.intro_max_ms = spec.intro_max_ms;
        }
        if spec.black_luma_threshold > 0.0 && spec.black_luma_threshold <= 128.0 {
            cfg.black_luma_threshold = spec.black_luma_threshold;
        }
        cfg
    }
}

#[derive(Debug, Clone, Copy)]
struct BlackRun {
    start_ms: i64,
    end_ms: i64,
}

fn is_black_frame(s: &FrameLumaSample, black_thresh: f32) -> bool {
    s.mean_luma <= black_thresh || s.dark_ratio >= 0.88
}

fn extract_black_runs(samples: &[FrameLumaSample], black_thresh: f32) -> Vec<BlackRun> {
    let mut runs = Vec::new();
    let mut cur: Option<BlackRun> = None;
    for s in samples {
        if is_black_frame(s, black_thresh) {
            match cur {
                Some(ref mut r) => {
                    if s.ts_ms - r.end_ms <= 6_000 {
                        r.end_ms = s.ts_ms;
                    } else {
                        runs.push(*r);
                        *r = BlackRun {
                            start_ms: s.ts_ms,
                            end_ms: s.ts_ms,
                        };
                    }
                }
                None => {
                    cur = Some(BlackRun {
                        start_ms: s.ts_ms,
                        end_ms: s.ts_ms,
                    });
                }
            }
        } else if let Some(r) = cur.take() {
            runs.push(r);
        }
    }
    if let Some(r) = cur {
        runs.push(r);
    }
    runs
}

/// Pure deterministic intro & credits marker detector operating on keyframe luma samples.
pub fn detect_markers_from_samples(
    samples: &[FrameLumaSample],
    duration_ms: i64,
    cfg: DetectionConfig,
) -> Vec<DetectedMarker> {
    if duration_ms < cfg.min_media_duration_ms || samples.len() < 4 {
        return Vec::new();
    }

    let mut sorted = samples.to_vec();
    sorted.sort_by_key(|s| s.ts_ms);

    let mut out = Vec::new();

    // --- 1. Intro Detection (within first min(intro_max_ms, 45% of duration)) ---
    let intro_window_end = cfg.intro_max_ms.min((duration_ms * 45) / 100);
    let intro_samples: Vec<FrameLumaSample> = sorted
        .iter()
        .copied()
        .filter(|s| s.ts_ms >= 0 && s.ts_ms <= intro_window_end)
        .collect();
    let intro_runs = extract_black_runs(&intro_samples, cfg.black_luma_threshold);

    // Candidate start points: t=0 (opening starts immediately) + end of each black run <= 5 min.
    let mut starts: Vec<(i64, bool)> = vec![(0, false)];
    for r in &intro_runs {
        if r.end_ms <= 300_000 && r.end_ms > 2_000 {
            starts.push((r.end_ms, true));
        }
    }

    let mut best_intro: Option<DetectedMarker> = None;
    for &(st_ms, has_leading_black) in &starts {
        for r in &intro_runs {
            let end_ms = r.start_ms;
            let span = end_ms - st_ms;
            if span < cfg.min_intro_ms || span > cfg.max_intro_ms {
                continue;
            }
            // Verify the interior between st_ms and end_ms is active non-black visual content.
            let mut active = 0usize;
            let mut total_in = 0usize;
            for s in &intro_samples {
                if s.ts_ms > st_ms && s.ts_ms < end_ms {
                    total_in += 1;
                    if s.mean_luma > cfg.black_luma_threshold + 8.0 && s.dark_ratio < 0.80 {
                        active += 1;
                    }
                }
            }
            if total_in < 2 || (active * 100) / total_in < 65 {
                continue;
            }

            let mut conf: f32 = if has_leading_black { 0.80 } else { 0.70 };
            // Classic TV/anime OP length bonus (30s..105s).
            if (30_000..=105_000).contains(&span) {
                conf += 0.12;
            }
            // Slight penalty if intro starts very late (> 3 min cold open).
            if st_ms > 180_000 {
                conf -= 0.08;
            }
            conf = conf.clamp(0.0, 0.98);

            if conf >= 0.65 {
                let replace = match best_intro {
                    None => true,
                    Some(ref cur) => conf > cur.confidence,
                };
                if replace {
                    best_intro = Some(DetectedMarker {
                        kind: "intro".to_string(),
                        start_ms: st_ms,
                        end_ms,
                        title: "Intro".to_string(),
                        confidence: (conf * 100.0).round() / 100.0,
                    });
                }
            }
        }
    }
    if let Some(m) = best_intro {
        out.push(m);
    }

    // --- 2. Credits Detection (within last 28% of duration) ---
    let credits_window_start = ((duration_ms * 72) / 100).max(intro_window_end);
    let credits_samples: Vec<FrameLumaSample> = sorted
        .iter()
        .copied()
        .filter(|s| s.ts_ms >= credits_window_start && s.ts_ms <= duration_ms)
        .collect();
    let credits_runs = extract_black_runs(&credits_samples, cfg.black_luma_threshold);

    let mut best_credits: Option<DetectedMarker> = None;
    for r in &credits_runs {
        let cred_start = r.start_ms;
        let rem = duration_ms - cred_start;
        if rem < cfg.min_credits_ms || rem > cfg.max_credits_ms {
            continue;
        }
        // Require non-black main content shortly before the credits transition.
        let had_bright_before = credits_samples.iter().any(|s| {
            s.ts_ms < cred_start
                && cred_start - s.ts_ms <= 30_000
                && s.mean_luma > cfg.black_luma_threshold + 10.0
        });
        if !had_bright_before {
            continue;
        }

        // Measure how dark the tail after cred_start is (scrolling credits on dark/black bg).
        let mut tail_total = 0usize;
        let mut tail_dark = 0usize;
        for s in &credits_samples {
            if s.ts_ms >= cred_start {
                tail_total += 1;
                if s.mean_luma <= DEFAULT_CREDITS_DARK_LUMA || s.dark_ratio >= 0.65 {
                    tail_dark += 1;
                }
            }
        }
        if tail_total == 0 {
            continue;
        }
        let dark_frac = (tail_dark as f32) / (tail_total as f32);
        if dark_frac < 0.60 {
            continue;
        }

        let mut conf = 0.70 + 0.25 * dark_frac;
        if (30_000..=300_000).contains(&rem) {
            conf += 0.05;
        }
        conf = conf.clamp(0.0, 0.98);

        let replace = match best_credits {
            None => true,
            Some(ref cur) => {
                (conf - cur.confidence).abs() > 0.03 && conf > cur.confidence
                    || ((conf - cur.confidence).abs() <= 0.03 && cred_start < cur.start_ms)
            }
        };
        if replace {
            best_credits = Some(DetectedMarker {
                kind: "credits".to_string(),
                start_ms: cred_start,
                end_ms: duration_ms,
                title: "Credits".to_string(),
                confidence: (conf * 100.0).round() / 100.0,
            });
        }
    }
    if let Some(m) = best_credits {
        out.push(m);
    }

    out
}

/// Computes fast strided luma statistics directly from a decoded video frame's
/// Y plane (supporting 8-bit and 10/12/16-bit planar/semi-planar YUV formats
/// without `swscale` overhead).
unsafe fn sample_frame_luma(frame: *const ffi::AVFrame) -> Option<(f32, f32)> {
    if frame.is_null() {
        return None;
    }
    let w = (*frame).width as usize;
    let h = (*frame).height as usize;
    let linesize = (*frame).linesize[0];
    let y_ptr = (*frame).data[0];
    if w == 0 || h == 0 || linesize <= 0 || y_ptr.is_null() {
        return None;
    }
    let stride = linesize as usize;
    let fmt = (*frame).format;

    let is_16bit_y = fmt == (ffi::AV_PIX_FMT_YUV420P10LE as c_int)
        || fmt == (ffi::AV_PIX_FMT_YUV422P10LE as c_int)
        || fmt == (ffi::AV_PIX_FMT_YUV444P10LE as c_int)
        || fmt == (ffi::AV_PIX_FMT_P010LE as c_int)
        || fmt == (ffi::AV_PIX_FMT_YUV420P12LE as c_int);
    let bit_shift = if fmt == (ffi::AV_PIX_FMT_P010LE as c_int) {
        8u32
    } else if fmt == (ffi::AV_PIX_FMT_YUV420P12LE as c_int) {
        4u32
    } else {
        2u32 // 10-bit LE -> 8-bit luma
    };

    let row_step = (h / 32).max(1);
    let col_step = (w / 32).max(1);

    let mut sum: u64 = 0;
    let mut dark: u64 = 0;
    let mut count: u64 = 0;

    let mut y = 0usize;
    while y < h {
        let row_off = y * stride;
        let mut x = 0usize;
        while x < w {
            let luma8: u8 = if is_16bit_y {
                let off = row_off + x * 2;
                if off + 1 >= (y + 1) * stride {
                    break;
                }
                let lo = *y_ptr.add(off) as u16;
                let hi = *y_ptr.add(off + 1) as u16;
                let v = lo | (hi << 8);
                (v >> bit_shift).min(255) as u8
            } else {
                let off = row_off + x;
                if off >= (y + 1) * stride {
                    break;
                }
                *y_ptr.add(off)
            };
            sum += luma8 as u64;
            if luma8 <= DEFAULT_DARK_PIXEL_THRESHOLD {
                dark += 1;
            }
            count += 1;
            x += col_step;
        }
        y += row_step;
    }

    if count == 0 {
        return None;
    }
    Some((
        (sum as f64 / count as f64) as f32,
        (dark as f64 / count as f64) as f32,
    ))
}

unsafe fn scan_window_keyframes(
    fmt_ptr: *mut ffi::AVFormatContext,
    vidx: i32,
    tb: ffi::AVRational,
    dec: &mut AvCodecCtx,
    pkt: &mut AvPacket,
    frame: &mut AvFrame,
    win_start_ms: i64,
    win_end_ms: i64,
    cancel: &CancelState,
    out: &mut Vec<FrameLumaSample>,
) -> Result<(), String> {
    let nopts = av_nopts();
    let ms_tb = rational(1, 1000);

    if win_start_ms > 0 {
        let seek_ts = ffi::av_rescale_q(win_start_ms, ms_tb, tb);
        let _ = ffi::av_seek_frame(fmt_ptr, vidx, seek_ts, ffi::AVSEEK_FLAG_BACKWARD as c_int);
        ffi::avcodec_flush_buffers(dec.as_mut_ptr());
    }

    let mut pkts_seen = 0usize;
    while out.len() < MAX_SCAN_FRAMES && pkts_seen < MAX_SCAN_PACKETS {
        if cancel.is_canceled_or_shutdown() {
            return Ok(());
        }
        let rc = ffi::av_read_frame(fmt_ptr, pkt.as_mut_ptr());
        if rc < 0 {
            if rc == av_err_eof() {
                break;
            }
            return Err(format!("av_read_frame: {}", av_err_string(rc)));
        }
        pkts_seen += 1;

        let p = &*pkt.as_ptr();
        if p.stream_index != vidx {
            pkt.unref();
            continue;
        }
        if (p.flags & (ffi::AV_PKT_FLAG_KEY as c_int)) == 0 {
            pkt.unref();
            continue;
        }

        let raw_ts = if p.pts != nopts {
            p.pts
        } else if p.dts != nopts {
            p.dts
        } else {
            nopts
        };
        if raw_ts != nopts && tb.den > 0 {
            let pkt_ms = ffi::av_rescale_q(raw_ts, tb, ms_tb);
            if pkt_ms > win_end_ms + 2_000 {
                pkt.unref();
                break;
            }
        }

        let send_rc = ffi::avcodec_send_packet(dec.as_mut_ptr(), pkt.as_ptr());
        pkt.unref();
        if send_rc < 0 && send_rc != av_err_eagain() {
            continue;
        }

        loop {
            let recv_rc = ffi::avcodec_receive_frame(dec.as_mut_ptr(), frame.as_mut_ptr());
            if recv_rc == av_err_eagain() || recv_rc == av_err_eof() {
                break;
            }
            if recv_rc < 0 {
                break;
            }
            let fts = (*frame.as_ptr()).best_effort_timestamp;
            let ts_ms = if fts != nopts && tb.den > 0 {
                ffi::av_rescale_q(fts, tb, ms_tb).max(0)
            } else {
                0
            };
            if ts_ms >= win_start_ms.saturating_sub(2_000) && ts_ms <= win_end_ms + 2_000 {
                if let Some((mean_luma, dark_ratio)) = sample_frame_luma(frame.as_ptr()) {
                    out.push(FrameLumaSample {
                        ts_ms,
                        mean_luma,
                        dark_ratio,
                    });
                }
            }
            frame.unref();
        }
    }
    Ok(())
}

/// Executes an in-process keyframe luma scan on the background helper lane to
/// automatically detect TV/movie Intro and Credits intervals (zero CLI ffmpeg).
pub fn run_detect_markers(
    spec: &DetectMarkersSpec,
    in_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let input_mode = if in_file.is_some() {
        "local_file".to_string()
    } else if !spec.input_url.is_empty() {
        if spec.input_url.starts_with("http://") || spec.input_url.starts_with("https://") {
            "range_url".to_string()
        } else {
            "local_file".to_string()
        }
    } else {
        return (
            JobResult::error(
                "invalid_request",
                false,
                "detect_markers requires an input fd or input_url",
            ),
            None,
        );
    };

    let open_job = JobStartPayload {
        job_id: spec.job_id.clone(),
        input_mode,
        input_url: spec.input_url.clone(),
        input_format: spec.input_format.clone(),
        ..Default::default()
    };

    let mut ifmt = match AvFormatInput::open(&open_job, in_file, cancel) {
        Ok(f) => f,
        Err(e) => {
            if cancel.is_canceled_or_shutdown() {
                return (JobResult::canceled(0), None);
            }
            return (e, None);
        }
    };

    let fmt_ptr = ifmt.as_mut_ptr();
    let cfg = DetectionConfig::from_spec(spec);

    let duration_ms = if spec.duration_ms > 0 {
        spec.duration_ms
    } else {
        let d = unsafe { (*fmt_ptr).duration };
        if d > 0 && d != av_nopts() {
            (d / 1_000).max(0)
        } else {
            0
        }
    };

    if duration_ms < cfg.min_media_duration_ms {
        let out = DetectMarkersOutput {
            markers: Vec::new(),
            frames_scanned: 0,
            duration_ms,
        };
        return (JobResult::success(0), serde_json::to_value(out).ok());
    }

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
    if vidx < 0 {
        let out = DetectMarkersOutput {
            markers: Vec::new(),
            frames_scanned: 0,
            duration_ms,
        };
        return (JobResult::success(0), serde_json::to_value(out).ok());
    }

    let nb_streams = unsafe { (*fmt_ptr).nb_streams };
    for idx in 0..nb_streams {
        let st = unsafe { *(*fmt_ptr).streams.add(idx as usize) };
        if !st.is_null() && (idx as i32) != vidx {
            unsafe {
                (*st).discard = ffi::AVDISCARD_ALL;
            }
        }
    }

    let vstream = unsafe { *(*fmt_ptr).streams.add(vidx as usize) };
    let vpar = unsafe { (*vstream).codecpar };
    let vtb = unsafe { (*vstream).time_base };

    let codec = unsafe { ffi::avcodec_find_decoder((*vpar).codec_id) };
    if codec.is_null() {
        return (
            JobResult::error("decoder_missing", true, "no software decoder for video stream"),
            None,
        );
    }

    let Some(mut dec) = AvCodecCtx::alloc(codec) else {
        return (
            JobResult::error("oom", false, "failed to allocate decoder context"),
            None,
        );
    };
    if unsafe { ffi::avcodec_parameters_to_context(dec.as_mut_ptr(), vpar) } < 0 {
        return (
            JobResult::error("decoder_init_failed", true, "avcodec_parameters_to_context failed"),
            None,
        );
    }
    unsafe {
        (*dec.as_mut_ptr()).thread_count = 2;
        (*dec.as_mut_ptr()).skip_frame = ffi::AVDISCARD_NONKEY;
    }
    let open_rc = unsafe { ffi::avcodec_open2(dec.as_mut_ptr(), codec, ptr::null_mut()) };
    if open_rc < 0 {
        return (
            JobResult::error(
                "decoder_open_failed",
                true,
                format!("avcodec_open2 failed: {}", av_err_string(open_rc)),
            ),
            None,
        );
    }

    let (Some(mut pkt), Some(mut frame)) = (AvPacket::alloc(), AvFrame::alloc()) else {
        return (
            JobResult::error("oom", false, "failed to allocate AVPacket/AVFrame"),
            None,
        );
    };

    let intro_end_ms = cfg.intro_max_ms.min((duration_ms * 45) / 100);
    let credits_start_ms = ((duration_ms * 72) / 100).max(intro_end_ms);

    let mut samples: Vec<FrameLumaSample> = Vec::with_capacity(128);
    if let Err(e) = unsafe {
        scan_window_keyframes(
            fmt_ptr,
            vidx,
            vtb,
            &mut dec,
            &mut pkt,
            &mut frame,
            0,
            intro_end_ms,
            cancel,
            &mut samples,
        )
    } {
        if cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(samples.len() as i64), None);
        }
        return (JobResult::error("scan_failed", true, e), None);
    }

    if !cancel.is_canceled_or_shutdown() && ifmt.is_seekable() && credits_start_ms < duration_ms {
        let _ = unsafe {
            scan_window_keyframes(
                fmt_ptr,
                vidx,
                vtb,
                &mut dec,
                &mut pkt,
                &mut frame,
                credits_start_ms,
                duration_ms,
                cancel,
                &mut samples,
            )
        };
    }

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(samples.len() as i64), None);
    }

    let frames_scanned = samples.len();
    let markers = detect_markers_from_samples(&samples, duration_ms, cfg);
    let out = DetectMarkersOutput {
        markers,
        frames_scanned,
        duration_ms,
    };
    (
        JobResult::success(frames_scanned as i64),
        serde_json::to_value(out).ok(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    fn bright(ts_ms: i64) -> FrameLumaSample {
        FrameLumaSample {
            ts_ms,
            mean_luma: 120.0,
            dark_ratio: 0.05,
        }
    }

    fn black(ts_ms: i64) -> FrameLumaSample {
        FrameLumaSample {
            ts_ms,
            mean_luma: 16.0,
            dark_ratio: 0.96,
        }
    }

    fn credits_frame(ts_ms: i64) -> FrameLumaSample {
        FrameLumaSample {
            ts_ms,
            mean_luma: 22.0,
            dark_ratio: 0.86,
        }
    }

    #[test]
    fn detects_tv_episode_cold_open_intro_and_end_credits() {
        // 24-minute episode (1,440,000 ms):
        // - Cold open: 0s..60s (bright)
        // - Black transition at 60s
        // - Opening theme (Intro): 60s..148s (88s bright content)
        // - Black transition at 148s
        // - Main episode continues...
        // - Credits start at 1340s (22m20s) to 1440s (100s dark credits scroll)
        let mut samples = Vec::new();
        for sec in (0..60).step_by(4) {
            samples.push(bright(sec * 1000));
        }
        samples.push(black(60_000));
        for sec in (64..148).step_by(4) {
            samples.push(bright(sec * 1000));
        }
        samples.push(black(148_000));
        for sec in (152..300).step_by(4) {
            samples.push(bright(sec * 1000));
        }
        // Credits window samples (last 28%: >= 1036s)
        for sec in (1300..1340).step_by(4) {
            samples.push(bright(sec * 1000));
        }
        samples.push(black(1340_000));
        for sec in (1344..=1436).step_by(4) {
            samples.push(credits_frame(sec * 1000));
        }

        let markers = detect_markers_from_samples(&samples, 1_440_000, DetectionConfig::default());
        assert_eq!(markers.len(), 2, "got markers: {:?}", markers);

        assert_eq!(markers[0].kind, "intro");
        assert_eq!(markers[0].start_ms, 60_000);
        assert_eq!(markers[0].end_ms, 148_000);
        assert!(markers[0].confidence >= 0.85);

        assert_eq!(markers[1].kind, "credits");
        assert_eq!(markers[1].start_ms, 1_340_000);
        assert_eq!(markers[1].end_ms, 1_440_000);
        assert!(markers[1].confidence >= 0.85);
    }

    #[test]
    fn skips_short_clips_under_minimum_duration() {
        let samples = vec![bright(0), black(10_000), bright(20_000), black(50_000)];
        let markers = detect_markers_from_samples(&samples, 60_000, DetectionConfig::default());
        assert!(markers.is_empty());
    }

    #[test]
    fn detects_immediate_opening_starting_at_zero() {
        // Episode starts directly with 85s opening theme, black fade at 85s, then main show.
        let mut samples = Vec::new();
        for sec in (0..85).step_by(5) {
            samples.push(bright(sec * 1000));
        }
        samples.push(black(85_000));
        for sec in (90..240).step_by(5) {
            samples.push(bright(sec * 1000));
        }

        let markers = detect_markers_from_samples(&samples, 1_200_000, DetectionConfig::default());
        assert_eq!(markers.len(), 1);
        assert_eq!(markers[0].kind, "intro");
        assert_eq!(markers[0].start_ms, 0);
        assert_eq!(markers[0].end_ms, 85_000);
    }
}
