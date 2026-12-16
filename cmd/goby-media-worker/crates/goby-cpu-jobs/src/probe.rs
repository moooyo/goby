use std::ffi::{c_char, c_int, CStr};
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobResult, WireError};
use goby_libav::{
    av_err_eagain, av_err_eof, av_nopts, ffi, pix_fmt_name, rational, to_cstring, AvCodecCtx,
    AvFormatInput, AvFrame, AvPacket, OpenInput,
};

/// Maximum number of video packets inspected when computing exact B-frame reorder depth.
const MAX_REORDER_SCAN_PACKETS: usize = 128;

/// Maximum number of decoded video frames inspected for true frame-level interlace
/// and dynamic HDR10+ side-data detection.
const MAX_INTERLACE_PROBE_FRAMES: usize = 12;

/// Maximum number of packets read while searching for frames to decode during
/// best-effort frame-level probing (prevents stalls on corrupt or audio-heavy files).
const MAX_INTERLACE_PROBE_PACKETS: usize = 96;

fn is_zero_i32(v: &i32) -> bool {
    *v == 0
}

fn is_false(v: &bool) -> bool {
    !*v
}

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
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ProbeStreamFact {
    pub stream_index: i32,
    pub kind: String,
    pub codec: String,
    pub profile: String,
    #[serde(default)]
    pub codec_level: i32,
    pub bit_depth: i32,
    pub chroma: String,
    pub width: i32,
    pub height: i32,
    #[serde(default)]
    pub bitrate_bps: i64,
    #[serde(default)]
    pub frame_rate: f32,
    pub color_space: String,
    pub color_transfer: String,
    pub dv_profile: i32,
    #[serde(default, skip_serializing_if = "is_zero_i32")]
    pub dv_bl_compat_id: i32,
    #[serde(default, skip_serializing_if = "is_false")]
    pub dv_el_present: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub hdr10_plus: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub is_vfr: bool,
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
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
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

/// Parsed fields from FFmpeg's `AVDOVIDecoderConfigurationRecord`
/// (`AV_PKT_DATA_DOVI_CONF` stream side data).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct DoviConfig {
    pub dv_profile: i32,
    pub rpu_present: bool,
    pub el_present: bool,
    pub bl_present: bool,
    pub bl_compat_id: i32,
}

/// Parses FFmpeg's unpacked `AVDOVIDecoderConfigurationRecord` C struct bytes
/// (as stored in `AV_PKT_DATA_DOVI_CONF` stream side data).
///
/// Layout in `<libavutil/dovi_meta.h>` (eight consecutive `uint8_t` fields, zero padding):
///   - byte 0: `dv_version_major`
///   - byte 1: `dv_version_minor`
///   - byte 2: `dv_profile`
///   - byte 3: `dv_level`
///   - byte 4: `rpu_present_flag`
///   - byte 5: `el_present_flag`
///   - byte 6: `bl_present_flag`
///   - byte 7: `dv_bl_signal_compatibility_id` (0..15; 1=HDR10, 2=SDR, 4=HLG, 6=Blu-ray HDR10)
pub fn parse_av_dovi_conf_record(data: &[u8]) -> DoviConfig {
    let dv_profile = if data.len() >= 3 {
        let prof = data[2] as i32;
        if prof > 0 { prof } else { 5 }
    } else {
        5
    };
    let rpu_present = data.len() >= 5 && (data[4] & 1) != 0;
    let el_present = data.len() >= 6 && (data[5] & 1) != 0;
    let bl_present = data.len() >= 7 && (data[6] & 1) != 0;
    let bl_compat_id = if data.len() >= 8 {
        (data[7] & 0x0f) as i32
    } else {
        0
    };
    DoviConfig {
        dv_profile,
        rpu_present,
        el_present,
        bl_present,
        bl_compat_id,
    }
}

unsafe fn extract_dovi_config(par: *const ffi::AVCodecParameters) -> DoviConfig {
    if (*par).coded_side_data.is_null() || (*par).nb_coded_side_data <= 0 {
        return DoviConfig::default();
    }
    for i in 0..((*par).nb_coded_side_data as usize) {
        let sd = &*(*par).coded_side_data.add(i);
        if sd.type_ == ffi::AV_PKT_DATA_DOVI_CONF {
            if !sd.data.is_null() && (sd.size as usize) > 0 {
                let bytes = std::slice::from_raw_parts(sd.data, sd.size as usize);
                return parse_av_dovi_conf_record(bytes);
            }
            return DoviConfig {
                dv_profile: 5,
                ..DoviConfig::default()
            };
        }
    }
    DoviConfig::default()
}

unsafe fn has_stream_hdr10_plus(par: *const ffi::AVCodecParameters) -> bool {
    if (*par).coded_side_data.is_null() || (*par).nb_coded_side_data <= 0 {
        return false;
    }
    for i in 0..((*par).nb_coded_side_data as usize) {
        let sd = &*(*par).coded_side_data.add(i);
        if sd.type_ == ffi::AV_PKT_DATA_DYNAMIC_HDR10_PLUS {
            return true;
        }
    }
    false
}

/// Detects variable frame rate (VFR) streams where `r_frame_rate` exceeds 120 fps
/// (e.g. MKV `1000/1` timebase) or diverges from `avg_frame_rate` by more than 5%.
pub fn detect_vfr(r_num: i32, r_den: i32, avg_num: i32, avg_den: i32) -> bool {
    let r_fps = if r_num > 0 && r_den > 0 {
        let v = (r_num as f64) / (r_den as f64);
        if v.is_finite() && v > 0.0 { Some(v) } else { None }
    } else {
        None
    };
    let avg_fps = if avg_num > 0 && avg_den > 0 {
        let v = (avg_num as f64) / (avg_den as f64);
        if v.is_finite() && v > 0.0 { Some(v) } else { None }
    } else {
        None
    };

    if let Some(r) = r_fps {
        if r > 120.0 {
            return true;
        }
        if let Some(avg) = avg_fps {
            if ((r - avg).abs() / avg) > 0.05 {
                return true;
            }
        }
    }
    false
}

/// Decides whether a stream is truly interlaced from decoded frame flag counts.
/// If >= 25% of decoded frames carry `AV_FRAME_FLAG_INTERLACED`, returns `true`;
/// if frames were decoded and < 25% are interlaced (including 0% on H.264 MBAFF
/// progressive encodes), returns `false`; if zero frames decoded, returns `fallback`.
pub fn classify_interlaced_from_frame_counts(
    decoded_frames: usize,
    interlaced_frames: usize,
    fallback: bool,
) -> bool {
    if decoded_frames == 0 {
        return fallback;
    }
    interlaced_frames.saturating_mul(4) >= decoded_frames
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

/// Returns true when an `AVStream.disposition` bitmask marks an embedded
/// cover-art picture or timed thumbnail rather than a playable video stream.
pub fn is_attached_pic_disposition(disposition: c_int) -> bool {
    let mask = (ffi::AV_DISPOSITION_ATTACHED_PIC as c_int)
        | (ffi::AV_DISPOSITION_TIMED_THUMBNAILS as c_int);
    (disposition & mask) != 0
}

fn remove_emulation_prevention(raw: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(raw.len());
    let mut zeros = 0usize;
    for &b in raw {
        if zeros == 2 && b == 0x03 {
            zeros = 0;
            continue;
        }
        out.push(b);
        if b == 0x00 {
            zeros = zeros.saturating_add(1);
        } else {
            zeros = 0;
        }
    }
    out
}

struct BitReader<'a> {
    data: &'a [u8],
    pos: usize,
}

impl<'a> BitReader<'a> {
    fn new(data: &'a [u8]) -> Self {
        Self { data, pos: 0 }
    }

    fn total_bits(&self) -> usize {
        self.data.len().saturating_mul(8)
    }

    fn read_bits(&mut self, n: usize) -> Option<u32> {
        if n > 32 || self.pos.checked_add(n)? > self.total_bits() {
            return None;
        }
        let mut v = 0u32;
        for _ in 0..n {
            let byte_idx = self.pos >> 3;
            let bit_idx = 7 - (self.pos & 7);
            v = (v << 1) | u32::from((self.data[byte_idx] >> bit_idx) & 1);
            self.pos += 1;
        }
        Some(v)
    }

    fn skip_bits(&mut self, n: usize) -> bool {
        match self.pos.checked_add(n) {
            Some(next) if next <= self.total_bits() => {
                self.pos = next;
                true
            }
            _ => false,
        }
    }

    fn read_flag(&mut self) -> Option<bool> {
        self.read_bits(1).map(|v| v == 1)
    }

    fn read_ue(&mut self) -> Option<u32> {
        let mut zeros = 0usize;
        loop {
            let bit = self.read_bits(1)?;
            if bit == 1 {
                break;
            }
            zeros += 1;
            if zeros > 31 {
                return None;
            }
        }
        if zeros == 0 {
            return Some(0);
        }
        let rest = self.read_bits(zeros)?;
        let base = (1u64 << zeros) - 1;
        u32::try_from(base + u64::from(rest)).ok()
    }

    fn read_se(&mut self) -> Option<i32> {
        let ue = self.read_ue()?;
        if (ue & 1) == 1 {
            let mag = (u64::from(ue) + 1) >> 1;
            i32::try_from(mag).ok()
        } else {
            let mag = u64::from(ue >> 1);
            i32::try_from(mag).ok().and_then(i32::checked_neg)
        }
    }
}

/// Parses an H.264 SPS NAL payload (excluding the 1-byte NAL header) up to
/// `frame_mbs_only_flag`. Returns `Some(true)` when `frame_mbs_only_flag == 0`
/// (interlaced/MBAFF/PAFF), `Some(false)` when `frame_mbs_only_flag == 1`
/// (progressive), or `None` when the payload is truncated or malformed.
fn h264_sps_is_interlaced(raw_sps_payload: &[u8]) -> Option<bool> {
    let rbsp = remove_emulation_prevention(raw_sps_payload);
    if rbsp.len() < 3 {
        return None;
    }
    let mut br = BitReader::new(&rbsp);
    let profile_idc = br.read_bits(8)?;
    let _constraints = br.read_bits(8)?;
    let _level_idc = br.read_bits(8)?;
    let _sps_id = br.read_ue()?;

    if matches!(
        profile_idc,
        100 | 110 | 122 | 244 | 44 | 83 | 86 | 118 | 128 | 138 | 139 | 134 | 135
    ) {
        let chroma_format_idc = br.read_ue()?;
        if chroma_format_idc > 3 {
            return None;
        }
        if chroma_format_idc == 3 {
            let _separate_colour_plane = br.read_flag()?;
        }
        let bit_depth_luma_minus8 = br.read_ue()?;
        if bit_depth_luma_minus8 > 6 {
            return None;
        }
        let bit_depth_chroma_minus8 = br.read_ue()?;
        if bit_depth_chroma_minus8 > 6 {
            return None;
        }
        let _qpprime_y_zero_transform_bypass = br.read_flag()?;
        let seq_scaling_matrix_present = br.read_flag()?;
        if seq_scaling_matrix_present {
            let count = if chroma_format_idc == 3 { 12 } else { 8 };
            for i in 0..count {
                let present = br.read_flag()?;
                if present {
                    let size = if i < 6 { 16 } else { 64 };
                    let mut last_scale = 8i32;
                    let mut next_scale = 8i32;
                    for _ in 0..size {
                        if next_scale != 0 {
                            let delta = br.read_se()?;
                            next_scale = last_scale.wrapping_add(delta).rem_euclid(256);
                        }
                        if next_scale != 0 {
                            last_scale = next_scale;
                        }
                    }
                }
            }
        }
    }

    let _log2_max_frame_num_minus4 = br.read_ue()?;
    let poc_type = br.read_ue()?;
    match poc_type {
        0 => {
            let _log2_max_poc_lsb_minus4 = br.read_ue()?;
        }
        1 => {
            if !br.skip_bits(1) {
                return None;
            }
            let _offset_for_non_ref_pic = br.read_se()?;
            let _offset_for_top_to_bottom_field = br.read_se()?;
            let num_ref = br.read_ue()?;
            if num_ref > 256 {
                return None;
            }
            for _ in 0..num_ref {
                let _offset_for_ref_frame = br.read_se()?;
            }
        }
        2 => {}
        _ => return None,
    }

    let _max_num_ref_frames = br.read_ue()?;
    let _gaps_in_frame_num_allowed = br.read_flag()?;
    let _pic_width_in_mbs_minus1 = br.read_ue()?;
    let _pic_height_in_map_units_minus1 = br.read_ue()?;
    let frame_mbs_only_flag = br.read_flag()?;
    Some(!frame_mbs_only_flag)
}

fn find_annexb_start_code(data: &[u8], from: usize) -> Option<(usize, usize)> {
    let limit = data.len().saturating_sub(2);
    let mut i = from;
    while i < limit {
        if data[i] == 0x00 && data[i + 1] == 0x00 {
            if data[i + 2] == 0x01 {
                return Some((i, i + 3));
            }
            if data[i + 2] == 0x00 && i + 3 < data.len() && data[i + 3] == 0x01 {
                return Some((i, i + 4));
            }
        }
        i += 1;
    }
    None
}

/// Inspects H.264 codec extradata (AVCC `avcC` configuration record or Annex-B
/// start-code stream) and returns:
/// - `Some(true)` if any SPS NAL unit declares `frame_mbs_only_flag == 0` (interlaced/MBAFF/PAFF),
/// - `Some(false)` if at least one SPS NAL unit parsed cleanly and all declare `frame_mbs_only_flag == 1` (progressive),
/// - `None` if no valid SPS NAL unit could be parsed.
pub fn h264_extradata_interlaced_state(extradata: &[u8]) -> Option<bool> {
    if extradata.len() < 4 {
        return None;
    }

    // AVCC (ISO/IEC 14496-15 AVCDecoderConfigurationRecord) begins with version 1.
    if extradata.len() >= 7 && extradata[0] == 1 {
        let num_sps = (extradata[5] & 0x1f) as usize;
        let mut pos = 6usize;
        let mut saw_valid_sps = false;
        for _ in 0..num_sps {
            if pos + 2 > extradata.len() {
                break;
            }
            let sps_len = u16::from_be_bytes([extradata[pos], extradata[pos + 1]]) as usize;
            pos += 2;
            if sps_len == 0 || sps_len > extradata.len() - pos {
                break;
            }
            let nal = &extradata[pos..pos + sps_len];
            pos += sps_len;
            if (nal[0] & 0x1f) == 7 {
                match h264_sps_is_interlaced(&nal[1..]) {
                    Some(true) => return Some(true),
                    Some(false) => saw_valid_sps = true,
                    None => {}
                }
            }
        }
        return if saw_valid_sps { Some(false) } else { None };
    }

    // Annex-B byte stream with 3-byte (0x000001) or 4-byte (0x00000001) start codes.
    let mut pos = 0usize;
    let mut saw_valid_sps = false;
    while let Some((_, nal_start)) = find_annexb_start_code(extradata, pos) {
        let nal_end = match find_annexb_start_code(extradata, nal_start) {
            Some((next_sc, _)) => next_sc,
            None => extradata.len(),
        };
        let nal = &extradata[nal_start..nal_end];
        if !nal.is_empty() && (nal[0] & 0x1f) == 7 {
            match h264_sps_is_interlaced(&nal[1..]) {
                Some(true) => return Some(true),
                Some(false) => saw_valid_sps = true,
                None => {}
            }
        }
        pos = nal_end;
    }

    if saw_valid_sps {
        Some(false)
    } else {
        None
    }
}

/// Inspects H.264 codec extradata (AVCC `avcC` configuration record or Annex-B
/// start-code stream) and returns `true` if any SPS NAL unit declares
/// `frame_mbs_only_flag == 0` (interlaced / MBAFF / PAFF).
pub fn h264_extradata_is_interlaced(extradata: &[u8]) -> bool {
    h264_extradata_interlaced_state(extradata) == Some(true)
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

struct FrameProbeOutcome {
    decoded_frames: usize,
    interlaced_frames: usize,
    hdr10_plus: bool,
}

/// Best-effort bounded frame-level probe decoding up to `max_frames` video frames
/// to inspect `AV_FRAME_FLAG_INTERLACED` and frame-level `AV_FRAME_DATA_DYNAMIC_HDR_PLUS`.
/// Optionally appends encountered video packet PTS values to `pts_out` so reorder
/// depth scanning works seamlessly even on non-seekable input streams.
unsafe fn probe_video_frames(
    fmt: *mut ffi::AVFormatContext,
    video_stream_index: i32,
    max_frames: usize,
    cancel: &Arc<CancelState>,
    mut pts_out: Option<&mut Vec<i64>>,
) -> FrameProbeOutcome {
    let mut out = FrameProbeOutcome {
        decoded_frames: 0,
        interlaced_frames: 0,
        hdr10_plus: false,
    };
    if max_frames == 0 || fmt.is_null() || video_stream_index < 0 {
        return out;
    }
    let nb_streams = (*fmt).nb_streams as usize;
    if (video_stream_index as usize) >= nb_streams || (*fmt).streams.is_null() {
        return out;
    }
    let st = *(*fmt).streams.add(video_stream_index as usize);
    if st.is_null() || (*st).codecpar.is_null() {
        return out;
    }
    let par = (*st).codecpar;
    let dec = ffi::avcodec_find_decoder((*par).codec_id);
    if dec.is_null() {
        return out;
    }
    let Some(mut dec_ctx) = AvCodecCtx::alloc(dec) else {
        return out;
    };
    if ffi::avcodec_parameters_to_context(dec_ctx.as_mut_ptr(), par) < 0 {
        return out;
    }
    (*dec_ctx.as_mut_ptr()).thread_count = 2;
    if ffi::avcodec_open2(dec_ctx.as_mut_ptr(), dec, ptr::null_mut()) < 0 {
        return out;
    }

    let (Some(mut pkt), Some(mut frame)) = (AvPacket::alloc(), AvFrame::alloc()) else {
        return out;
    };
    let nopts = av_nopts();
    let eagain = av_err_eagain();
    let eof = av_err_eof();
    let interlaced_flag = ffi::AV_FRAME_FLAG_INTERLACED as c_int;

    let drain_frames = |ctx: *mut ffi::AVCodecContext,
                        fr: &mut AvFrame,
                        outcome: &mut FrameProbeOutcome| {
        while outcome.decoded_frames < max_frames {
            let rc = ffi::avcodec_receive_frame(ctx, fr.as_mut_ptr());
            if rc == eagain || rc == eof || rc < 0 {
                break;
            }
            outcome.decoded_frames += 1;
            if ((*fr.as_ptr()).flags & interlaced_flag) != 0 {
                outcome.interlaced_frames += 1;
            }
            if !ffi::av_frame_get_side_data(fr.as_ptr(), ffi::AV_FRAME_DATA_DYNAMIC_HDR_PLUS)
                .is_null()
            {
                outcome.hdr10_plus = true;
            }
            fr.unref();
        }
    };

    let mut packets_read = 0usize;
    while out.decoded_frames < max_frames && packets_read < MAX_INTERLACE_PROBE_PACKETS {
        if cancel.is_canceled_or_shutdown() {
            break;
        }
        let rc = ffi::av_read_frame(fmt, pkt.as_mut_ptr());
        if rc < 0 {
            break;
        }
        packets_read += 1;
        let stream_idx = (*pkt.as_ptr()).stream_index;
        if stream_idx != video_stream_index {
            pkt.unref();
            continue;
        }
        let pts = (*pkt.as_ptr()).pts;
        if let Some(ref mut pts_seq) = pts_out {
            if pts != nopts && pts_seq.len() < MAX_REORDER_SCAN_PACKETS {
                pts_seq.push(pts);
            }
        }
        let send_rc = ffi::avcodec_send_packet(dec_ctx.as_mut_ptr(), pkt.as_ptr());
        pkt.unref();
        if send_rc < 0 && send_rc != eagain {
            continue;
        }
        drain_frames(dec_ctx.as_mut_ptr(), &mut frame, &mut out);
    }

    if out.decoded_frames < max_frames && !cancel.is_canceled_or_shutdown() {
        let _ = ffi::avcodec_send_packet(dec_ctx.as_mut_ptr(), ptr::null());
        drain_frames(dec_ctx.as_mut_ptr(), &mut frame, &mut out);
    }

    out
}

unsafe fn scan_video_reorder_depth(
    fmt: *mut ffi::AVFormatContext,
    video_stream_index: i32,
    cancel: &Arc<CancelState>,
    mut pts_seq: Vec<i64>,
) -> i32 {
    let Some(mut pkt) = AvPacket::alloc() else {
        return compute_reorder_depth(&pts_seq);
    };
    let nopts = av_nopts();
    let eof = av_err_eof();
    pts_seq.reserve(MAX_REORDER_SCAN_PACKETS.saturating_sub(pts_seq.len()));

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
/// Extracts normalized container chapters from an open `AVFormatContext`.
pub(crate) unsafe fn extract_chapters(fmt: *const ffi::AVFormatContext) -> Vec<ProbeChapterFact> {
    if fmt.is_null() || (*fmt).chapters.is_null() {
        return Vec::new();
    }
    let nopts = av_nopts();
    let nb_chapters = (*fmt).nb_chapters as usize;
    let mut chapters = Vec::with_capacity(nb_chapters);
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
    chapters
}

pub fn parse_probe_spec(spec: Option<&RawValue>) -> Result<ProbeSpec, WireError> {
    parse_raw_spec(spec, "probe")
}

/// video reorder depth via libavformat without spawning external processes.
pub fn run_probe(
    spec: &ProbeSpec,
    in_source: Option<JobInput>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let mut input = match AvFormatInput::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        cancel,
    ) {
        Ok(v) => v,
        Err(mut job_res) => {
            if job_res.code == "input_open_failed" || job_res.code == "probe_failed" {
                job_res.fallback_ok = false;
            }
            return (job_res, None);
        }
    };

    let fmt = input.as_mut_ptr();
    let nopts = av_nopts();

    let (
        container,
        duration_ms,
        bitrate_bps,
        mut streams,
        chapters,
        primary_video_idx,
        primary_video_pos,
        primary_need_interlace_probe,
        primary_need_hdr10_plus_probe,
        header_delay,
    ) = unsafe {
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
            let mut primary_video_pos: Option<usize> = None;
            let mut primary_need_interlace_probe = false;
            let mut primary_need_hdr10_plus_probe = false;
            let mut header_delay: i32 = 0;

            if !(*fmt).streams.is_null() {
                for i in 0..nb_streams {
                    let st = *(*fmt).streams.add(i);
                    if st.is_null() || (*st).codecpar.is_null() {
                        continue;
                    }
                    let par = (*st).codecpar;
                    let kind = match (*par).codec_type {
                        ffi::AVMEDIA_TYPE_VIDEO => {
                            if is_attached_pic_disposition((*st).disposition) {
                                continue;
                            }
                            "video"
                        }
                        ffi::AVMEDIA_TYPE_AUDIO => "audio",
                        ffi::AVMEDIA_TYPE_SUBTITLE => "subtitle",
                        _ => continue,
                    };

                    let raw_codec = cstr_to_string(ffi::avcodec_get_name((*par).codec_id));
                    let codec = normalize_codec_name(&raw_codec);
                    let profile =
                        cstr_to_string(ffi::avcodec_profile_name((*par).codec_id, (*par).profile));

                    let (
                        bit_depth,
                        chroma,
                        width,
                        height,
                        color_space,
                        color_transfer,
                        dovi,
                        hdr10_plus,
                        is_vfr,
                        interlaced,
                    ) = if kind == "video" {
                        let is_primary = primary_video_idx.is_none();
                        if is_primary {
                            primary_video_idx = Some((*st).index);
                            primary_video_pos = Some(streams.len());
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
                        let dv = extract_dovi_config(par);
                        let stream_hdr10_plus = has_stream_hdr10_plus(par);
                        let vfr = detect_vfr(
                            (*st).r_frame_rate.num,
                            (*st).r_frame_rate.den,
                            (*st).avg_frame_rate.num,
                            (*st).avg_frame_rate.den,
                        );
                        let mut inter = (*par).field_order == ffi::AV_FIELD_TT
                            || (*par).field_order == ffi::AV_FIELD_BB
                            || (*par).field_order == ffi::AV_FIELD_TB
                            || (*par).field_order == ffi::AV_FIELD_BT;
                        let mut sps_state: Option<bool> = None;
                        if codec == "h264"
                            && !(*par).extradata.is_null()
                            && (*par).extradata_size > 0
                        {
                            let extradata = std::slice::from_raw_parts(
                                (*par).extradata as *const u8,
                                (*par).extradata_size as usize,
                            );
                            sps_state = h264_extradata_interlaced_state(extradata);
                            if !inter && (*par).field_order == ffi::AV_FIELD_UNKNOWN {
                                inter = sps_state == Some(true);
                            }
                        }
                        if is_primary {
                            // AV1 and VP9 cannot be interlaced; H.264 with SPS
                            // frame_mbs_only_flag == 1 (`Some(false)`) is guaranteed
                            // progressive, avoiding 12-frame software decode on ingest.
                            let definitely_progressive = matches!(codec.as_str(), "av1" | "vp9")
                                || sps_state == Some(false);
                            primary_need_interlace_probe = !definitely_progressive
                                && ((*par).field_order == ffi::AV_FIELD_UNKNOWN
                                    || sps_state == Some(true));
                            primary_need_hdr10_plus_probe = !stream_hdr10_plus
                                && (*par).color_trc == ffi::AVCOL_TRC_SMPTE2084;
                        }
                        (
                            bd,
                            ch,
                            (*par).width,
                            (*par).height,
                            cs,
                            trc,
                            dv,
                            stream_hdr10_plus,
                            vfr,
                            inter,
                        )
                    } else {
                        (
                            0,
                            String::new(),
                            0,
                            0,
                            String::new(),
                            String::new(),
                            DoviConfig::default(),
                            false,
                            false,
                            false,
                        )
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
                    let codec_level = if (*par).level > 0 { (*par).level } else { 0 };
                    let stream_bitrate_bps = if (*par).bit_rate > 0 { (*par).bit_rate } else { 0 };
                    let frame_rate = if kind == "video" {
                        let fr = if (*st).avg_frame_rate.num > 0 && (*st).avg_frame_rate.den > 0 {
                            (*st).avg_frame_rate
                        } else {
                            (*st).r_frame_rate
                        };
                        if fr.num > 0 && fr.den > 0 {
                            let val = (fr.num as f64) / (fr.den as f64);
                            if val.is_finite() && val > 0.0 && val <= 1000.0 {
                                val as f32
                            } else {
                                0.0
                            }
                        } else {
                            0.0
                        }
                    } else {
                        0.0
                    };

                    streams.push(ProbeStreamFact {
                        stream_index: (*st).index,
                        kind: kind.to_string(),
                        codec,
                        profile,
                        codec_level,
                        bit_depth,
                        chroma,
                        width,
                        height,
                        bitrate_bps: stream_bitrate_bps,
                        frame_rate,
                        color_space,
                        color_transfer,
                        dv_profile: dovi.dv_profile,
                        dv_bl_compat_id: dovi.bl_compat_id,
                        dv_el_present: dovi.el_present,
                        hdr10_plus,
                        is_vfr,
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

            let chapters = extract_chapters(fmt);

            (
                container,
                duration_ms,
                bitrate_bps,
                streams,
                chapters,
                primary_video_idx,
                primary_video_pos,
                primary_need_interlace_probe,
                primary_need_hdr10_plus_probe,
                header_delay,
            )
        };

    let mut collected_pts = Vec::new();
    if let (Some(v_idx), Some(v_pos)) = (primary_video_idx, primary_video_pos) {
        // Discard all non-target streams before scanning/decoding primary video packets.
        unsafe {
            let nb = (*fmt).nb_streams as usize;
            if !(*fmt).streams.is_null() {
                for i in 0..nb {
                    if i as i32 != v_idx {
                        let st = *(*fmt).streams.add(i);
                        if !st.is_null() {
                            (*st).discard = ffi::AVDISCARD_ALL;
                        }
                    }
                }
            }
        }
        let probe_frames = if primary_need_interlace_probe {
            MAX_INTERLACE_PROBE_FRAMES
        } else if primary_need_hdr10_plus_probe {
            1
        } else {
            0
        };
        if probe_frames > 0 && !cancel.is_canceled_or_shutdown() {
            let outcome = unsafe {
                probe_video_frames(
                    fmt,
                    v_idx,
                    probe_frames,
                    cancel,
                    if spec.scan_reorder_depth {
                        Some(&mut collected_pts)
                    } else {
                        None
                    },
                )
            };
            if primary_need_interlace_probe {
                let fallback = streams[v_pos].interlaced;
                streams[v_pos].interlaced = classify_interlaced_from_frame_counts(
                    outcome.decoded_frames,
                    outcome.interlaced_frames,
                    fallback,
                );
            }
            if outcome.hdr10_plus {
                streams[v_pos].hdr10_plus = true;
            }
        }
    }

    let mut max_video_reorder_depth = header_delay.max(0);
    if spec.scan_reorder_depth {
        if let Some(v_idx) = primary_video_idx {
            let scanned = unsafe { scan_video_reorder_depth(fmt, v_idx, cancel, collected_pts) };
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

    #[test]
    fn attached_pic_disposition_filters_cover_art_and_keeps_playable_video() {
        assert!(!is_attached_pic_disposition(0));
        assert!(!is_attached_pic_disposition(
            ffi::AV_DISPOSITION_DEFAULT as c_int
        ));
        assert!(!is_attached_pic_disposition(
            ffi::AV_DISPOSITION_FORCED as c_int
        ));
        assert!(!is_attached_pic_disposition(
            (ffi::AV_DISPOSITION_DEFAULT | ffi::AV_DISPOSITION_FORCED) as c_int
        ));
        assert!(is_attached_pic_disposition(
            ffi::AV_DISPOSITION_ATTACHED_PIC as c_int
        ));
        assert!(is_attached_pic_disposition(
            (ffi::AV_DISPOSITION_DEFAULT | ffi::AV_DISPOSITION_ATTACHED_PIC) as c_int
        ));
        assert!(is_attached_pic_disposition(
            ffi::AV_DISPOSITION_TIMED_THUMBNAILS as c_int
        ));
    }

    fn wrap_avcc(sps_nals: &[&[u8]]) -> Vec<u8> {
        let (profile, compat, level) = sps_nals
            .first()
            .filter(|nal| nal.len() >= 4)
            .map(|nal| (nal[1], nal[2], nal[3]))
            .unwrap_or((0x4d, 0x40, 0x28));
        let mut out = vec![
            0x01,
            profile,
            compat,
            level,
            0xff,
            0xe0 | (sps_nals.len() as u8 & 0x1f),
        ];
        for nal in sps_nals {
            out.extend_from_slice(&(nal.len() as u16).to_be_bytes());
            out.extend_from_slice(nal);
        }
        out.push(0x00); // numOfPictureParameterSets = 0
        out
    }

    fn wrap_annexb(start_code: &[u8], nals: &[&[u8]]) -> Vec<u8> {
        let mut out = Vec::new();
        for nal in nals {
            out.extend_from_slice(start_code);
            out.extend_from_slice(nal);
        }
        out
    }

    fn insert_emulation_prevention(rbsp: &[u8]) -> Vec<u8> {
        let mut out = Vec::with_capacity(rbsp.len() + 4);
        let mut zeros = 0usize;
        for &b in rbsp {
            if zeros == 2 && b <= 0x03 {
                out.push(0x03);
                zeros = 0;
            }
            out.push(b);
            if b == 0x00 {
                zeros += 1;
            } else {
                zeros = 0;
            }
        }
        out
    }

    struct BitWriter {
        bytes: Vec<u8>,
        cur: u8,
        bits_used: u8,
    }

    impl BitWriter {
        fn new() -> Self {
            Self {
                bytes: Vec::new(),
                cur: 0,
                bits_used: 0,
            }
        }

        fn write_bit(&mut self, bit: bool) {
            self.cur = (self.cur << 1) | u8::from(bit);
            self.bits_used += 1;
            if self.bits_used == 8 {
                self.bytes.push(self.cur);
                self.cur = 0;
                self.bits_used = 0;
            }
        }

        fn write_bits(&mut self, val: u32, n: usize) {
            for i in (0..n).rev() {
                self.write_bit(((val >> i) & 1) != 0);
            }
        }

        fn write_ue(&mut self, val: u32) {
            let code_num = u64::from(val) + 1;
            let bit_len = 64 - code_num.leading_zeros() as usize;
            let zeros = bit_len - 1;
            for _ in 0..zeros {
                self.write_bit(false);
            }
            self.write_bits(code_num as u32, bit_len);
        }

        fn write_se(&mut self, val: i32) {
            let ue = if val > 0 {
                (val as u32) * 2 - 1
            } else {
                ((-val) as u32) * 2
            };
            self.write_ue(ue);
        }

        fn finish(mut self) -> Vec<u8> {
            self.write_bit(true); // rbsp_stop_one_bit
            if self.bits_used > 0 {
                self.cur <<= 8 - self.bits_used;
                self.bytes.push(self.cur);
            }
            self.bytes
        }
    }

    fn build_high_profile_sps_nal(
        frame_mbs_only: bool,
        with_scaling_matrix: bool,
        poc_type_1_with_epb: bool,
    ) -> Vec<u8> {
        let mut bw = BitWriter::new();
        bw.write_bits(100, 8); // High profile
        bw.write_bits(0x00, 8); // constraint flags
        bw.write_bits(40, 8); // Level 4.0
        bw.write_ue(0); // seq_parameter_set_id
        bw.write_ue(1); // chroma_format_idc = 4:2:0
        bw.write_ue(0); // bit_depth_luma_minus8
        bw.write_ue(0); // bit_depth_chroma_minus8
        bw.write_bit(false); // qpprime_y_zero_transform_bypass_flag
        bw.write_bit(with_scaling_matrix);
        if with_scaling_matrix {
            // 8 scaling lists for 4:2:0: first present (terminated immediately via delta=-8), rest absent.
            bw.write_bit(true);
            bw.write_se(-8);
            for _ in 1..8 {
                bw.write_bit(false);
            }
        }
        bw.write_ue(0); // log2_max_frame_num_minus4
        if poc_type_1_with_epb {
            bw.write_ue(1); // pic_order_cnt_type = 1
            bw.write_bit(false); // delta_pic_order_always_zero_flag
            bw.write_se(1 << 24); // 25 leading zeros produce 0x00 0x00 0x02 -> forces 0x03 EPB
            bw.write_se(0); // offset_for_top_to_bottom_field
            bw.write_ue(1); // num_ref_frames_in_pic_order_cnt_cycle
            bw.write_se(2); // offset_for_ref_frame[0]
        } else {
            bw.write_ue(0); // pic_order_cnt_type = 0
            bw.write_ue(2); // log2_max_pic_order_cnt_lsb_minus4
        }
        bw.write_ue(4); // max_num_ref_frames
        bw.write_bit(false); // gaps_in_frame_num_value_allowed_flag
        bw.write_ue(119); // pic_width_in_mbs_minus1 (1920px)
        bw.write_ue(if frame_mbs_only { 67 } else { 33 }); // pic_height_in_map_units_minus1
        bw.write_bit(frame_mbs_only);
        if !frame_mbs_only {
            bw.write_bit(true); // mb_adaptive_frame_field_flag
        }
        let rbsp = bw.finish();
        let escaped = insert_emulation_prevention(&rbsp);
        if poc_type_1_with_epb {
            assert!(
                escaped.len() > rbsp.len(),
                "expected emulation prevention byte to be inserted"
            );
        }
        let mut nal = Vec::with_capacity(1 + escaped.len());
        nal.push(0x67); // NAL type 7 (SPS)
        nal.extend_from_slice(&escaped);
        nal
    }

    #[test]
    fn h264_extradata_is_interlaced_detects_progressive_and_interlaced_avcc_and_annexb() {
        // Hand-verified Main profile (profile_idc=77) SPS NAL units:
        // progressive: frame_mbs_only_flag = 1; interlaced: frame_mbs_only_flag = 0.
        let main_prog: &[u8] = &[0x67, 0x4d, 0x40, 0x28, 0xf4, 0x4b];
        let main_inter: &[u8] = &[0x67, 0x4d, 0x40, 0x28, 0xf4, 0x49];
        let pps_nal: &[u8] = &[0x68, 0xee, 0x3c, 0x80];

        assert!(!h264_extradata_is_interlaced(&wrap_avcc(&[main_prog])));
        assert!(h264_extradata_is_interlaced(&wrap_avcc(&[main_inter])));

        assert!(!h264_extradata_is_interlaced(&wrap_annexb(
            &[0x00, 0x00, 0x00, 0x01],
            &[main_prog, pps_nal],
        )));
        assert!(h264_extradata_is_interlaced(&wrap_annexb(
            &[0x00, 0x00, 0x00, 0x01],
            &[pps_nal, main_inter],
        )));
        assert!(!h264_extradata_is_interlaced(&wrap_annexb(
            &[0x00, 0x00, 0x01],
            &[main_prog],
        )));
        assert!(h264_extradata_is_interlaced(&wrap_annexb(
            &[0x00, 0x00, 0x01],
            &[main_inter],
        )));

        // High profile (profile_idc=100) with scaling matrix and emulation prevention bytes.
        let high_prog = build_high_profile_sps_nal(true, false, false);
        let high_inter = build_high_profile_sps_nal(false, false, false);
        let high_scaled_prog = build_high_profile_sps_nal(true, true, false);
        let high_scaled_inter = build_high_profile_sps_nal(false, true, false);
        let high_epb_prog = build_high_profile_sps_nal(true, false, true);
        let high_epb_inter = build_high_profile_sps_nal(false, false, true);

        assert_eq!(
            h264_extradata_interlaced_state(&wrap_avcc(&[&high_prog])),
            Some(false)
        );
        assert_eq!(
            h264_extradata_interlaced_state(&wrap_avcc(&[&high_inter])),
            Some(true)
        );
        assert!(!h264_extradata_is_interlaced(&wrap_avcc(&[&high_prog])));
        assert!(h264_extradata_is_interlaced(&wrap_avcc(&[&high_inter])));
        assert!(!h264_extradata_is_interlaced(&wrap_avcc(&[
            &high_scaled_prog
        ])));
        assert!(h264_extradata_is_interlaced(&wrap_avcc(&[
            &high_scaled_inter
        ])));
        assert!(!h264_extradata_is_interlaced(&wrap_annexb(
            &[0x00, 0x00, 0x00, 0x01],
            &[&high_epb_prog],
        )));
        assert!(h264_extradata_is_interlaced(&wrap_annexb(
            &[0x00, 0x00, 0x00, 0x01],
            &[&high_epb_inter],
        )));
    }

    #[test]
    fn h264_extradata_is_interlaced_handles_truncated_and_malformed_inputs_safely() {
        let cases: &[&[u8]] = &[
            &[],
            &[0x01],
            &[0x01, 0x64, 0x00, 0x28, 0xff, 0xe0], // AVCC with 0 SPS
            &[0x01, 0x64, 0x00, 0x28, 0xff, 0xe1, 0x00, 0x50, 0x67, 0x64], // AVCC sps_len OOB
            &[0x01, 0x64, 0x00, 0x28, 0xff, 0xe1, 0x00, 0x00], // AVCC sps_len == 0
            &[0x01, 0x64, 0x00, 0x28, 0xff, 0xe1, 0x00, 0x02, 0x67, 0x64], // truncated SPS
            &[0x01, 0x64, 0x00, 0x28, 0xff, 0xe1, 0x00, 0x04, 0x68, 0xee, 0x3c, 0x80], // PPS only
            &[0x00, 0x00, 0x01], // bare Annex-B start code
            &[0x00, 0x00, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01], // back-to-back start codes
            &[0x00, 0x00, 0x00, 0x01, 0x67, 0x64, 0x00], // truncated Annex-B SPS
            &[0x00; 32], // all zeros (overflows leading-zero UE limit safely)
            &[0xff; 32], // all ones
        ];
        for case in cases {
            assert_eq!(
                h264_extradata_interlaced_state(case),
                None,
                "malformed input {:?} should safely return None",
                case
            );
            assert!(
                !h264_extradata_is_interlaced(case),
                "malformed input {:?} should safely return false",
                case
            );
        }
    }

    #[test]
    fn parse_av_dovi_conf_record_extracts_profiles_5_7_and_8_1() {
        // Profile 5: major=1, minor=0, profile=5, level=6, rpu=1, el=0, bl=1, bl_compat=0
        let p5 = parse_av_dovi_conf_record(&[1, 0, 5, 6, 1, 0, 1, 0]);
        assert_eq!(p5.dv_profile, 5);
        assert!(p5.rpu_present);
        assert!(!p5.el_present);
        assert!(p5.bl_present);
        assert_eq!(p5.bl_compat_id, 0);

        // Profile 7 (UHD Blu-ray dual-layer): rpu=1, el=1, bl=1, bl_compat=6
        let p7 = parse_av_dovi_conf_record(&[1, 0, 7, 6, 1, 1, 1, 6]);
        assert_eq!(p7.dv_profile, 7);
        assert!(p7.rpu_present);
        assert!(p7.el_present);
        assert!(p7.bl_present);
        assert_eq!(p7.bl_compat_id, 6);

        // Profile 8.1 (HDR10-compatible base layer): rpu=1, el=0, bl=1, bl_compat=1
        let p81 = parse_av_dovi_conf_record(&[1, 0, 8, 6, 1, 0, 1, 1]);
        assert_eq!(p81.dv_profile, 8);
        assert!(p81.rpu_present);
        assert!(!p81.el_present);
        assert!(p81.bl_present);
        assert_eq!(p81.bl_compat_id, 1);

        // Truncated record safely defaults profile to 5 and compat_id to 0
        let short = parse_av_dovi_conf_record(&[1, 0]);
        assert_eq!(short.dv_profile, 5);
        assert_eq!(short.bl_compat_id, 0);
        assert!(!short.el_present);
    }

    #[test]
    fn detect_vfr_catches_high_timebase_and_rate_divergence() {
        // Constant 23.976 fps CFR
        assert!(!detect_vfr(24000, 1001, 24000, 1001));
        // Constant 30 fps CFR with minor <5% container rounding
        assert!(!detect_vfr(30, 1, 2997, 100));
        // Classic MKV 1000/1 VFR fake r_frame_rate
        assert!(detect_vfr(1000, 1, 24000, 1001));
        assert!(detect_vfr(1000, 1, 0, 0));
        // Divergent VFR (60 fps r_frame_rate vs 24 fps avg_frame_rate)
        assert!(detect_vfr(60, 1, 24, 1));
        // Missing rates safely return false
        assert!(!detect_vfr(0, 1, 0, 1));
    }

    #[test]
    fn classify_interlaced_from_frame_counts_eliminates_mbaff_false_positives() {
        // 0 decoded frames -> keep header/SPS fallback
        assert!(classify_interlaced_from_frame_counts(0, 0, true));
        assert!(!classify_interlaced_from_frame_counts(0, 0, false));
        // H.264 MBAFF progressive (SPS fallback=true, 0/12 frames interlaced) -> false!
        assert!(!classify_interlaced_from_frame_counts(12, 0, true));
        // 2/12 (16.7%) < 25% -> false
        assert!(!classify_interlaced_from_frame_counts(12, 2, false));
        // 3/12 (25%) >= 25% -> true
        assert!(classify_interlaced_from_frame_counts(12, 3, false));
        // 12/12 (100%) interlaced -> true
        assert!(classify_interlaced_from_frame_counts(12, 12, false));
    }

    #[test]
    fn probe_stream_fact_serializes_rich_fields_conditionally() {
        let sdr = ProbeStreamFact {
            stream_index: 0,
            kind: "video".to_string(),
            codec: "h264".to_string(),
            ..Default::default()
        };
        let sdr_json = serde_json::to_value(&sdr).unwrap();
        assert!(sdr_json.get("dv_bl_compat_id").is_none());
        assert!(sdr_json.get("dv_el_present").is_none());
        assert!(sdr_json.get("hdr10_plus").is_none());
        assert!(sdr_json.get("is_vfr").is_none());

        let dv81 = ProbeStreamFact {
            stream_index: 0,
            kind: "video".to_string(),
            codec: "hevc".to_string(),
            dv_profile: 8,
            dv_bl_compat_id: 1,
            dv_el_present: false,
            hdr10_plus: true,
            is_vfr: true,
            ..Default::default()
        };
        let dv_json = serde_json::to_value(&dv81).unwrap();
        assert_eq!(dv_json["dv_profile"], 8);
        assert_eq!(dv_json["dv_bl_compat_id"], 1);
        assert!(dv_json.get("dv_el_present").is_none());
        assert_eq!(dv_json["hdr10_plus"], true);
        assert_eq!(dv_json["is_vfr"], true);
    }
}
