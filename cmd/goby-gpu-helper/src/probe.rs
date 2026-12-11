use std::ffi::{c_char, c_int, CStr};
use std::fs::File;
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Serialize};

use crate::av::{
    av_err_eof, av_nopts, ffi, pix_fmt_name, rational, to_cstring, AvFormatInput, AvPacket,
    CancelState,
};
use crate::wire::{JobResult, JobStartPayload};

/// Maximum number of video packets inspected when computing exact B-frame reorder depth.
const MAX_REORDER_SCAN_PACKETS: usize = 128;

/// Request payload for `op: "run", kind: "probe"`.
#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
#[serde(default)]
pub struct ProbeSpec {
    pub job_id: String,
    pub input_url: String,
    pub input_format: String,
    pub scan_reorder_depth: bool,
}

/// Elementary stream metadata extracted by libavformat/libavcodec, aligned with
/// Go `internal/kernel/probe.StreamFacts`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ProbeStreamFact {
    pub stream_index: i32,
    pub kind: String,
    pub codec: String,
    pub profile: String,
    pub bit_depth: i32,
    pub chroma: String,
    pub width: i32,
    pub height: i32,
    pub color_space: String,
    pub color_transfer: String,
    pub dv_profile: i32,
    pub interlaced: bool,
    pub channels: i32,
    pub channel_layout: String,
    pub sample_rate: i32,
    pub language: String,
    pub title: String,
    pub is_default: bool,
    pub is_forced: bool,
}

/// Container chapter marker in milliseconds, aligned with Go `probe.ChapterFacts`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ProbeChapterFact {
    pub start_ms: i64,
    pub end_ms: i64,
    pub title: String,
}

/// Structured probe output serialized into `OutgoingMessage::Done.result`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ProbeResult {
    pub container: String,
    pub duration_ms: i64,
    pub bitrate_bps: i64,
    pub streams: Vec<ProbeStreamFact>,
    pub chapters: Vec<ProbeChapterFact>,
    pub max_video_reorder_depth: i32,
}

unsafe fn cstr_to_string(ptr: *const c_char) -> String {
    if ptr.is_null() {
        return String::new();
    }
    CStr::from_ptr(ptr).to_string_lossy().into_owned()
}

unsafe fn dict_get_string(dict: *const ffi::AVDictionary, key: &str) -> String {
    if dict.is_null() {
        return String::new();
    }
    let Some(ckey) = to_cstring(key) else {
        return String::new();
    };
    let entry = ffi::av_dict_get(dict, ckey.as_ptr(), ptr::null(), 0);
    if entry.is_null() || (*entry).value.is_null() {
        return String::new();
    }
    cstr_to_string((*entry).value).trim().to_string()
}

/// Normalizes libavformat `iformat->name` (e.g. `"matroska,webm"`, `"mov,mp4,m4a,3gp,3g2,mj2"`)
/// into Goby's canonical container identifier.
pub fn normalize_container(format_name: &str) -> String {
    let lower = format_name.trim().to_ascii_lowercase();
    if lower.is_empty() {
        return String::new();
    }
    if lower == "webm" {
        return "webm".to_string();
    }
    if lower.contains("matroska") {
        return "mkv".to_string();
    }
    if lower.contains("mp4") || lower.contains("mov") {
        return "mp4".to_string();
    }
    if lower.contains("mpegts") {
        return "mpegts".to_string();
    }
    if lower.contains("flac") {
        return "flac".to_string();
    }
    if lower.contains("ogg") {
        return "ogg".to_string();
    }
    if lower.contains("avi") {
        return "avi".to_string();
    }
    if lower.contains("asf") {
        return "asf".to_string();
    }
    if lower.contains("flv") {
        return "flv".to_string();
    }
    lower.split(',').next().unwrap_or("").trim().to_string()
}

/// Normalizes a libavcodec codec name into Goby's canonical lowercase codec identifier.
pub fn normalize_codec_name(raw: &str) -> String {
    let lower = raw.trim().to_ascii_lowercase();
    match lower.as_str() {
        "h264" | "avc" | "avc1" => "h264".to_string(),
        "hevc" | "h265" | "hvc1" | "hev1" => "hevc".to_string(),
        "av1" | "av01" => "av1".to_string(),
        "vp9" => "vp9".to_string(),
        "aac" => "aac".to_string(),
        "opus" => "opus".to_string(),
        "ac3" => "ac3".to_string(),
        "eac3" => "eac3".to_string(),
        "dts" | "dca" => "dts".to_string(),
        "truehd" => "truehd".to_string(),
        "flac" => "flac".to_string(),
        "mp3" => "mp3".to_string(),
        "vorbis" => "vorbis".to_string(),
        "subrip" | "srt" => "subrip".to_string(),
        "ass" | "ssa" => "ass".to_string(),
        "webvtt" | "vtt" => "webvtt".to_string(),
        "hdmv_pgs_subtitle" | "pgssub" | "pgs" => "pgs".to_string(),
        "dvd_subtitle" | "dvdsub" | "vobsub" => "vobsub".to_string(),
        s if s == "pcm" || s.starts_with("pcm_") => "pcm".to_string(),
        _ => lower,
    }
}

fn normalize_language(raw: &str) -> String {
    let lower = raw.trim().to_ascii_lowercase();
    if lower.is_empty() || lower == "und" {
        String::new()
    } else {
        lower
    }
}

fn normalize_color_name(raw: &str) -> String {
    let lower = raw.trim().to_ascii_lowercase();
    if lower.is_empty() || lower == "unknown" || lower == "reserved" {
        String::new()
    } else {
        lower
    }
}

fn infer_bit_depth_and_chroma_from_name(pix_fmt_name: &str, bits_per_raw_sample: i32) -> (i32, String) {
    let lower = pix_fmt_name.trim().to_ascii_lowercase();
    let mut bit_depth = if bits_per_raw_sample > 0 {
        bits_per_raw_sample
    } else {
        0
    };
    if bit_depth <= 0 {
        if lower.contains("12le") || lower.contains("12be") || lower.contains("p012") {
            bit_depth = 12;
        } else if lower.contains("10le") || lower.contains("10be") || lower.contains("p010") {
            bit_depth = 10;
        } else if !lower.is_empty() {
            bit_depth = 8;
        }
    }

    let chroma = if lower.contains("444") {
        "4:4:4".to_string()
    } else if lower.contains("422") {
        "4:2:2".to_string()
    } else if lower.contains("420")
        || lower.contains("nv12")
        || lower.contains("p010")
        || lower.contains("p012")
    {
        "4:2:0".to_string()
    } else if lower.starts_with("gray") {
        "4:0:0".to_string()
    } else {
        String::new()
    };

    (bit_depth, chroma)
}

unsafe fn extract_bit_depth_and_chroma(par: *const ffi::AVCodecParameters) -> (i32, String) {
    let pix_fmt = (*par).format as ffi::AVPixelFormat;
    if pix_fmt == ffi::AV_PIX_FMT_NONE {
        return (
            if (*par).bits_per_raw_sample > 0 {
                (*par).bits_per_raw_sample
            } else {
                0
            },
            String::new(),
        );
    }

    let desc = ffi::av_pix_fmt_desc_get(pix_fmt);
    if !desc.is_null() {
        let mut bit_depth = if (*par).bits_per_raw_sample > 0 {
            (*par).bits_per_raw_sample
        } else if (*desc).nb_components > 0 {
            (*desc).comp[0].depth as i32
        } else {
            0
        };
        if bit_depth <= 0 {
            bit_depth = 8;
        }
        let chroma = if (*desc).nb_components < 3 {
            "4:0:0".to_string()
        } else {
            match ((*desc).log2_chroma_w, (*desc).log2_chroma_h) {
                (0, 0) => "4:4:4".to_string(),
                (1, 0) => "4:2:2".to_string(),
                (1, 1) => "4:2:0".to_string(),
                _ => {
                    let name = pix_fmt_name(pix_fmt).unwrap_or_default();
                    infer_bit_depth_and_chroma_from_name(&name, bit_depth).1
                }
            }
        };
        return (bit_depth, chroma);
    }

    let name = pix_fmt_name(pix_fmt).unwrap_or_default();
    infer_bit_depth_and_chroma_from_name(&name, (*par).bits_per_raw_sample)
}

unsafe fn extract_dv_profile(par: *const ffi::AVCodecParameters) -> i32 {
    if (*par).coded_side_data.is_null() || (*par).nb_coded_side_data <= 0 {
        return 0;
    }
    for i in 0..((*par).nb_coded_side_data as usize) {
        let sd = &*(*par).coded_side_data.add(i);
        if sd.type_ == ffi::AV_PKT_DATA_DOVI_CONF {
            // AVDOVIDecoderConfigurationRecord begins with:
            //   uint8_t dv_version_major;
            //   uint8_t dv_version_minor;
            //   uint8_t dv_profile;
            if !sd.data.is_null() && (sd.size as usize) >= 3 {
                let prof = *sd.data.add(2) as i32;
                return if prof > 0 { prof } else { 5 };
            }
            return 5;
        }
    }
    0
}

unsafe fn extract_channel_layout(par: *const ffi::AVCodecParameters) -> String {
    if (*par).ch_layout.nb_channels <= 0 {
        return String::new();
    }
    let mut buf = [0u8; 64];
    let rc = ffi::av_channel_layout_describe(
        &(*par).ch_layout,
        buf.as_mut_ptr() as *mut c_char,
        buf.len(),
    );
    if rc <= 0 {
        return String::new();
    }
    let nul = buf.iter().position(|&b| b == 0).unwrap_or(buf.len());
    String::from_utf8_lossy(&buf[..nul]).trim().to_string()
}

/// Computes the exact maximum B-frame reorder depth from a sequence of video
/// packet PTS values in decode order. For each packet, the number of previously
/// decoded packets with a strictly larger PTS equals the reorder buffer occupancy
/// required at that packet.
pub fn compute_reorder_depth(pts_sequence: &[i64]) -> i32 {
    let mut max_depth: usize = 0;
    for (idx, &pts) in pts_sequence.iter().enumerate() {
        let mut ahead = 0usize;
        for &prev in &pts_sequence[..idx] {
            if prev > pts {
                ahead += 1;
            }
        }
        if ahead > max_depth {
            max_depth = ahead;
        }
    }
    max_depth as i32
}

unsafe fn scan_video_reorder_depth(
    fmt: *mut ffi::AVFormatContext,
    video_stream_index: i32,
    cancel: &Arc<CancelState>,
) -> i32 {
    let Some(mut pkt) = AvPacket::alloc() else {
        return 0;
    };
    let nopts = av_nopts();
    let eof = av_err_eof();
    let mut pts_seq = Vec::with_capacity(MAX_REORDER_SCAN_PACKETS);

    while pts_seq.len() < MAX_REORDER_SCAN_PACKETS {
        if cancel.is_canceled_or_shutdown() {
            break;
        }
        let rc = ffi::av_read_frame(fmt, pkt.as_mut_ptr());
        if rc < 0 {
            if rc == eof {
                break;
            }
            break;
        }
        let stream_idx = (*pkt.as_ptr()).stream_index;
        let pts = (*pkt.as_ptr()).pts;
        pkt.unref();

        if stream_idx == video_stream_index && pts != nopts {
            pts_seq.push(pts);
        }
    }

    compute_reorder_depth(&pts_seq)
}

/// Probes container headers, elementary streams, chapters, and optional exact
/// video reorder depth via libavformat without spawning external processes.
pub fn run_probe(
    spec: &ProbeSpec,
    in_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let input_mode = if in_file.is_some() {
        "local_file"
    } else if spec.input_url.starts_with("http://") || spec.input_url.starts_with("https://") {
        "range_url"
    } else {
        "local_file"
    };

    let dummy_job = JobStartPayload {
        job_id: spec.job_id.clone(),
        input_mode: input_mode.to_string(),
        input_url: spec.input_url.clone(),
        input_format: spec.input_format.clone(),
        ..JobStartPayload::default()
    };

    let mut input = match AvFormatInput::open(&dummy_job, in_file, cancel) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };

    let fmt = input.as_mut_ptr();
    let nopts = av_nopts();

    let (container, duration_ms, bitrate_bps, streams, chapters, primary_video_idx, header_delay) =
        unsafe {
            let raw_format = if !(*fmt).iformat.is_null() {
                cstr_to_string((*(*fmt).iformat).name)
            } else {
                String::new()
            };
            let container = normalize_container(&raw_format);

            let duration_ms = if (*fmt).duration != nopts && (*fmt).duration > 0 {
                let tb = ffi::AV_TIME_BASE as i128;
                (((((*fmt).duration as i128) * 1000) + (tb / 2)) / tb) as i64
            } else {
                0
            };

            let bitrate_bps = if (*fmt).bit_rate > 0 {
                (*fmt).bit_rate
            } else {
                0
            };

            let nb_streams = (*fmt).nb_streams as usize;
            let mut streams = Vec::with_capacity(nb_streams);
            let mut primary_video_idx: Option<i32> = None;
            let mut header_delay: i32 = 0;

            if !(*fmt).streams.is_null() {
                for i in 0..nb_streams {
                    let st = *(*fmt).streams.add(i);
                    if st.is_null() || (*st).codecpar.is_null() {
                        continue;
                    }
                    let par = (*st).codecpar;
                    let kind = match (*par).codec_type {
                        ffi::AVMEDIA_TYPE_VIDEO => "video",
                        ffi::AVMEDIA_TYPE_AUDIO => "audio",
                        ffi::AVMEDIA_TYPE_SUBTITLE => "subtitle",
                        _ => continue,
                    };

                    let raw_codec = cstr_to_string(ffi::avcodec_get_name((*par).codec_id));
                    let codec = normalize_codec_name(&raw_codec);
                    let profile =
                        cstr_to_string(ffi::avcodec_profile_name((*par).codec_id, (*par).profile));

                    let (bit_depth, chroma, width, height, color_space, color_transfer, dv_profile, interlaced) =
                        if kind == "video" {
                            if primary_video_idx.is_none() {
                                primary_video_idx = Some((*st).index);
                                if (*par).video_delay > 0 {
                                    header_delay = (*par).video_delay;
                                }
                            }
                            let (bd, ch) = extract_bit_depth_and_chroma(par);
                            let cs = if (*par).color_space != ffi::AVCOL_SPC_UNSPECIFIED {
                                normalize_color_name(&cstr_to_string(ffi::av_color_space_name(
                                    (*par).color_space,
                                )))
                            } else {
                                String::new()
                            };
                            let trc = if (*par).color_trc != ffi::AVCOL_TRC_UNSPECIFIED {
                                normalize_color_name(&cstr_to_string(ffi::av_color_transfer_name(
                                    (*par).color_trc,
                                )))
                            } else {
                                String::new()
                            };
                            let dv = extract_dv_profile(par);
                            let inter = (*par).field_order == ffi::AV_FIELD_TT
                                || (*par).field_order == ffi::AV_FIELD_BB
                                || (*par).field_order == ffi::AV_FIELD_TB
                                || (*par).field_order == ffi::AV_FIELD_BT;
                            (bd, ch, (*par).width, (*par).height, cs, trc, dv, inter)
                        } else {
                            (0, String::new(), 0, 0, String::new(), String::new(), 0, false)
                        };

                    let (channels, channel_layout, sample_rate) = if kind == "audio" {
                        (
                            (*par).ch_layout.nb_channels.max(0),
                            extract_channel_layout(par),
                            (*par).sample_rate.max(0),
                        )
                    } else {
                        (0, String::new(), 0)
                    };

                    let language = normalize_language(&dict_get_string((*st).metadata, "language"));
                    let title = dict_get_string((*st).metadata, "title");
                    let is_default =
                        ((*st).disposition & (ffi::AV_DISPOSITION_DEFAULT as c_int)) != 0;
                    let is_forced =
                        ((*st).disposition & (ffi::AV_DISPOSITION_FORCED as c_int)) != 0;

                    streams.push(ProbeStreamFact {
                        stream_index: (*st).index,
                        kind: kind.to_string(),
                        codec,
                        profile,
                        bit_depth,
                        chroma,
                        width,
                        height,
                        color_space,
                        color_transfer,
                        dv_profile,
                        interlaced,
                        channels,
                        channel_layout,
                        sample_rate,
                        language,
                        title,
                        is_default,
                        is_forced,
                    });
                }
            }

            let nb_chapters = (*fmt).nb_chapters as usize;
            let mut chapters = Vec::with_capacity(nb_chapters);
            if !(*fmt).chapters.is_null() {
                let ms_tb = rational(1, 1000);
                for i in 0..nb_chapters {
                    let ch = *(*fmt).chapters.add(i);
                    if ch.is_null() {
                        continue;
                    }
                    let tb = (*ch).time_base;
                    let start_ms = if tb.num > 0 && tb.den > 0 && (*ch).start != nopts {
                        ffi::av_rescale_q((*ch).start, tb, ms_tb).max(0)
                    } else {
                        0
                    };
                    let end_ms = if tb.num > 0 && tb.den > 0 && (*ch).end != nopts {
                        ffi::av_rescale_q((*ch).end, tb, ms_tb).max(start_ms)
                    } else {
                        start_ms
                    };
                    let title = dict_get_string((*ch).metadata, "title");
                    chapters.push(ProbeChapterFact {
                        start_ms,
                        end_ms,
                        title,
                    });
                }
            }

            (
                container,
                duration_ms,
                bitrate_bps,
                streams,
                chapters,
                primary_video_idx,
                header_delay,
            )
        };

    let mut max_video_reorder_depth = header_delay.max(0);
    if spec.scan_reorder_depth {
        if let Some(v_idx) = primary_video_idx {
            let scanned = unsafe { scan_video_reorder_depth(fmt, v_idx, cancel) };
            if scanned > max_video_reorder_depth {
                max_video_reorder_depth = scanned;
            }
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let result = ProbeResult {
        container,
        duration_ms,
        bitrate_bps,
        streams,
        chapters,
        max_video_reorder_depth,
    };

    match serde_json::to_value(&result) {
        Ok(val) => (JobResult::success(0), Some(val)),
        Err(e) => (
            JobResult::error(
                "serialize_failed",
                true,
                format!("failed to serialize probe result: {}", e),
            ),
            None,
        ),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn container_normalization_matches_canonical_names() {
        assert_eq!(normalize_container("matroska,webm"), "mkv");
        assert_eq!(normalize_container("webm"), "webm");
        assert_eq!(normalize_container("mov,mp4,m4a,3gp,3g2,mj2"), "mp4");
        assert_eq!(normalize_container("mpegts"), "mpegts");
        assert_eq!(normalize_container("avi"), "avi");
        assert_eq!(normalize_container("flac"), "flac");
        assert_eq!(normalize_container("ogg"), "ogg");
        assert_eq!(normalize_container("flv,live_flv"), "flv");
        assert_eq!(normalize_container("custom_fmt,alias"), "custom_fmt");
        assert_eq!(normalize_container(""), "");
    }

    #[test]
    fn codec_normalization_covers_video_audio_subtitle_and_pcm() {
        assert_eq!(normalize_codec_name("H264"), "h264");
        assert_eq!(normalize_codec_name("hevc"), "hevc");
        assert_eq!(normalize_codec_name("av1"), "av1");
        assert_eq!(normalize_codec_name("vp9"), "vp9");
        assert_eq!(normalize_codec_name("aac"), "aac");
        assert_eq!(normalize_codec_name("opus"), "opus");
        assert_eq!(normalize_codec_name("ac3"), "ac3");
        assert_eq!(normalize_codec_name("eac3"), "eac3");
        assert_eq!(normalize_codec_name("dts"), "dts");
        assert_eq!(normalize_codec_name("truehd"), "truehd");
        assert_eq!(normalize_codec_name("flac"), "flac");
        assert_eq!(normalize_codec_name("mp3"), "mp3");
        assert_eq!(normalize_codec_name("vorbis"), "vorbis");
        assert_eq!(normalize_codec_name("pcm_s24le"), "pcm");
        assert_eq!(normalize_codec_name("pcm_f32le"), "pcm");
        assert_eq!(normalize_codec_name("subrip"), "subrip");
        assert_eq!(normalize_codec_name("ass"), "ass");
        assert_eq!(normalize_codec_name("webvtt"), "webvtt");
        assert_eq!(normalize_codec_name("hdmv_pgs_subtitle"), "pgs");
        assert_eq!(normalize_codec_name("dvd_subtitle"), "vobsub");
    }

    #[test]
    fn probe_spec_deserialization_uses_defaults() {
        let empty: ProbeSpec = serde_json::from_str("{}").expect("empty spec");
        assert_eq!(empty.job_id, "");
        assert_eq!(empty.input_url, "");
        assert_eq!(empty.input_format, "");
        assert!(!empty.scan_reorder_depth);

        let full: ProbeSpec = serde_json::from_str(
            r#"{"job_id":"probe-1","input_url":"/tmp/a.mkv","input_format":"matroska","scan_reorder_depth":true}"#,
        )
        .expect("full spec");
        assert_eq!(full.job_id, "probe-1");
        assert_eq!(full.input_url, "/tmp/a.mkv");
        assert_eq!(full.input_format, "matroska");
        assert!(full.scan_reorder_depth);
    }

    #[test]
    fn reorder_depth_handles_progressive_and_hierarchical_b_frames() {
        assert_eq!(compute_reorder_depth(&[]), 0);
        assert_eq!(compute_reorder_depth(&[0, 1, 2, 3, 4]), 0);
        // Classic IPBBP: I0, P3, B1, B2 -> depth 1
        assert_eq!(compute_reorder_depth(&[0, 3, 1, 2]), 1);
        // Hierarchical B-frames: I0, P4, B2, B1, B3 -> depth 2
        assert_eq!(compute_reorder_depth(&[0, 4, 2, 1, 3]), 2);
    }
}
