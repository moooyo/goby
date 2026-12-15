use std::ffi::c_int;
use std::fs::File;
use std::io;
use std::sync::Arc;

use serde::{Deserialize, Serialize};

use goby_helper_wire::{deserialize_null_default, CancelState, JobResult, WireError};
use goby_libav::{ffi, OpenInput};

use crate::analyze_video::KeyframeVideoDecoder;

const DEFAULT_MIN_MEDIA_DURATION_MS: i64 = 180_000; // 3 minutes
const DEFAULT_INTRO_MAX_MS: i64 = 600_000; // first 10 minutes
const DEFAULT_MIN_INTRO_MS: i64 = 20_000;
const DEFAULT_MAX_INTRO_MS: i64 = 150_000;
const DEFAULT_MIN_CREDITS_MS: i64 = 20_000;
const DEFAULT_MAX_CREDITS_MS: i64 = 600_000;
const DEFAULT_BLACK_LUMA_THRESHOLD: f32 = 28.0;
const DEFAULT_DARK_PIXEL_THRESHOLD: u8 = 32;
const DEFAULT_CREDITS_DARK_LUMA: f32 = 48.0;
pub(crate) const MAX_SCAN_FRAMES: usize = 600;
pub(crate) const MAX_SCAN_PACKETS: usize = 250_000;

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
            if (30_000..=105_000).contains(&span) {
                conf += 0.12;
            }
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
        let had_bright_before = credits_samples.iter().any(|s| {
            s.ts_ms < cred_start
                && cred_start - s.ts_ms <= 30_000
                && s.mean_luma > cfg.black_luma_threshold + 10.0
        });
        if !had_bright_before {
            continue;
        }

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

/// Computes fast strided luma statistics directly from a decoded video frame's Y plane.
pub(crate) unsafe fn sample_frame_luma(frame: *const ffi::AVFrame) -> Option<(f32, f32)> {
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
        2u32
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

pub(crate) fn collect_marker_samples_from_decoder(
    dec: &mut KeyframeVideoDecoder,
    duration_ms: i64,
    cfg: DetectionConfig,
    cancel: &CancelState,
    samples: &mut Vec<FrameLumaSample>,
) -> Result<(), JobResult> {
    let intro_end_ms = cfg.intro_max_ms.min((duration_ms * 45) / 100);
    let credits_start_ms = ((duration_ms * 72) / 100).max(intro_end_ms);

    dec.scan_keyframes(
        0,
        intro_end_ms,
        true,
        MAX_SCAN_FRAMES,
        cancel,
        |ts_opt, frame_ptr, _| {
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
            Ok(samples.len() < MAX_SCAN_FRAMES)
        },
    )?;

    if !cancel.is_canceled_or_shutdown()
        && dec.is_seekable()
        && credits_start_ms < duration_ms
        && samples.len() < MAX_SCAN_FRAMES
    {
        let remaining = MAX_SCAN_FRAMES.saturating_sub(samples.len());
        let _ = dec.scan_keyframes(
            credits_start_ms,
            duration_ms,
            true,
            remaining,
            cancel,
            |ts_opt, frame_ptr, _| {
                let ts_ms = ts_opt.unwrap_or(credits_start_ms);
                if ts_ms >= credits_start_ms.saturating_sub(2_000) && ts_ms <= duration_ms + 2_000 {
                    if let Some((mean_luma, dark_ratio)) = unsafe { sample_frame_luma(frame_ptr) } {
                        samples.push(FrameLumaSample {
                            ts_ms,
                            mean_luma,
                            dark_ratio,
                        });
                    }
                }
                Ok(samples.len() < MAX_SCAN_FRAMES)
            },
        );
    }
    Ok(())
}

/// Executes an in-process keyframe luma scan using the shared `KeyframeVideoDecoder`.
pub fn run_detect_markers(
    spec: &DetectMarkersSpec,
    in_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    if in_file.is_none() && spec.input_url.is_empty() {
        return (
            JobResult::error(
                "invalid_request",
                false,
                "detect_markers requires an input fd or input_url",
            ),
            None,
        );
    }

    let cfg = DetectionConfig::from_spec(spec);
    let mut dec = match KeyframeVideoDecoder::open(
        OpenInput::new(&spec.input_url, &spec.input_format, in_file),
        2,
        cancel,
    ) {
        Ok(d) => d,
        Err(res) => {
            if cancel.is_canceled_or_shutdown() {
                return (JobResult::canceled(0), None);
            }
            if res.code == "invalid_stream" {
                let out = DetectMarkersOutput {
                    markers: Vec::new(),
                    frames_scanned: 0,
                    duration_ms: spec.duration_ms.max(0),
                };
                return (JobResult::success(0), serde_json::to_value(out).ok());
            }
            return (res, None);
        }
    };

    let duration_ms = if spec.duration_ms > 0 {
        spec.duration_ms
    } else {
        dec.duration_ms()
    };

    if duration_ms < cfg.min_media_duration_ms {
        let out = DetectMarkersOutput {
            markers: Vec::new(),
            frames_scanned: 0,
            duration_ms,
        };
        return (JobResult::success(0), serde_json::to_value(out).ok());
    }

    let mut samples: Vec<FrameLumaSample> = Vec::with_capacity(128);
    if let Err(res) = collect_marker_samples_from_decoder(&mut dec, duration_ms, cfg, cancel, &mut samples) {
        if cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(samples.len() as i64), None);
        }
        return (res, None);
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
