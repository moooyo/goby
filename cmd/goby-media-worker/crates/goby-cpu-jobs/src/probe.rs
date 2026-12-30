use std::ffi::{c_char, c_int};
use std::io::Write;
use std::ptr;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::{ProbeChapterFact, ProbeResult, ProbeSpec, ProbeStreamFact};
use goby_libav::{
    av_err_eagain, av_err_eof, av_nopts, ffi, pix_fmt_name, rational, AvCodecCtx, AvFormatInput,
    AvFrame, AvPacket, OpenInput, AVIO_RANDOM_SEEK_BUF_SIZE,
};
use goby_mediaframe::{find_annexb_start_code, strip_emulation_prevention, BitReader, VideoColorInfo};

use crate::demux_cache::{
    get_or_parse_container, normalize_lang, read_exact_at, CachedContainer, PreadSource,
};
use crate::extract_subs::{infer_font_mime, write_attachment_record, MAX_ATTACHMENT_BYTES};
use crate::http_range::LoopbackRangeSource;
use crate::mkv_demux::{
    looks_like_ebml, parse_h264_avcc_reorder_frames, parse_hevc_hvcc_sps_facts, MkvContentEncoding,
    MkvTrackKind, ParsedMkv,
};
use crate::mp4_demux::{looks_like_mp4, Mp4TrackKind, ParsedMp4};
use crate::{cstr_to_string, dict_get_string};

/// Maximum number of video packets inspected when computing exact B-frame reorder depth.
const MAX_REORDER_SCAN_PACKETS: usize = 128;

/// Maximum number of decoded video frames inspected for true frame-level interlace
/// and dynamic HDR10+ side-data detection.
const MAX_INTERLACE_PROBE_FRAMES: usize = 12;

/// Maximum number of packets read while searching for frames to decode during
/// best-effort frame-level probing (prevents stalls on corrupt or audio-heavy files).
const MAX_INTERLACE_PROBE_PACKETS: usize = 96;

/// Maximum number of HEVC video packets scanned for ITU-T T.35 HDR10+ SEI NALs
/// when avoiding software pixel decode on progressive PQ HEVC streams.
const MAX_HEVC_SEI_SCAN_VIDEO_PACKETS: usize = 8;

/// ITU-T T.35 user_data_registered header prefix for SMPTE ST 2094-40 (HDR10+):
/// country_code=0xB5 (USA), provider_code=0x003C (Samsung),
/// provider_oriented_code=0x0001, application_identifier=0x04.
const HDR10_PLUS_T35_PREFIX: [u8; 6] = [0xB5, 0x00, 0x3C, 0x00, 0x01, 0x04];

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

struct H264SpsFacts {
    bit_depth: i32,
    chroma: &'static str,
    interlaced: bool,
    color_info: Option<VideoColorInfo>,
}

/// Parses an H.264 SPS NAL payload (excluding the 1-byte NAL header) through
/// `frame_mbs_only_flag` and best-effort VUI `colour_description_present_flag`.
fn h264_sps_parse(raw_sps_payload: &[u8]) -> Option<H264SpsFacts> {
    let rbsp = strip_emulation_prevention(raw_sps_payload);
    if rbsp.len() < 3 {
        return None;
    }
    let mut br = BitReader::new(&rbsp);
    let profile_idc = br.read_bits(8)?;
    let _constraints = br.read_bits(8)?;
    let _level_idc = br.read_bits(8)?;
    let _sps_id = br.read_ue()?;

    let mut chroma_format_idc = 1u32;
    let mut bit_depth = 8i32;

    if matches!(
        profile_idc,
        100 | 110 | 122 | 244 | 44 | 83 | 86 | 118 | 128 | 138 | 139 | 134 | 135
    ) {
        chroma_format_idc = br.read_ue()?;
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
        bit_depth = 8 + (bit_depth_luma_minus8 as i32);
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
            br.skip_bits(1)?;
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

    let chroma = match chroma_format_idc {
        0 => "4:0:0",
        1 => "4:2:0",
        2 => "4:2:2",
        3 => "4:4:4",
        _ => "4:2:0",
    };

    // Best-effort VUI colour_description parsing (truncated trailing bits never fail SPS parse).
    let color_info = (|| -> Option<VideoColorInfo> {
        if !frame_mbs_only_flag {
            let _mb_adaptive_frame_field = br.read_flag()?;
        }
        let _direct_8x8 = br.read_flag()?;
        if br.read_flag()? {
            // frame_cropping_flag
            let _ = br.read_ue()?;
            let _ = br.read_ue()?;
            let _ = br.read_ue()?;
            let _ = br.read_ue()?;
        }
        if !br.read_flag()? {
            // vui_parameters_present_flag == 0
            return None;
        }
        if br.read_flag()? {
            // aspect_ratio_info_present_flag
            let idc = br.read_bits(8)?;
            if idc == 255 {
                br.skip_bits(32)?;
            }
        }
        if br.read_flag()? {
            // overscan_info_present_flag
            br.skip_bits(1)?;
        }
        if !br.read_flag()? {
            // video_signal_type_present_flag == 0
            return None;
        }
        br.skip_bits(3)?; // video_format
        let full_range = br.read_flag()?;
        if !br.read_flag()? {
            // colour_description_present_flag == 0
            return None;
        }
        let primaries = br.read_bits(8)? as u16;
        let transfer = br.read_bits(8)? as u16;
        let matrix = br.read_bits(8)? as u16;
        if primaries != 2 || transfer != 2 || matrix != 2 {
            Some(VideoColorInfo {
                primaries,
                transfer,
                matrix,
                full_range,
            })
        } else {
            None
        }
    })();

    Some(H264SpsFacts {
        bit_depth,
        chroma,
        interlaced: !frame_mbs_only_flag,
        color_info,
    })
}

/// Parses an H.264 SPS NAL payload (excluding the 1-byte NAL header) up to
/// `frame_mbs_only_flag`. Returns `Some(true)` when `frame_mbs_only_flag == 0`
/// (interlaced/MBAFF/PAFF), `Some(false)` when `frame_mbs_only_flag == 1`
/// (progressive), or `None` when the payload is truncated or malformed.
fn h264_sps_is_interlaced(raw_sps_payload: &[u8]) -> Option<bool> {
    h264_sps_parse(raw_sps_payload).map(|f| f.interlaced)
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
    while let Some((sc_pos, sc_len)) = find_annexb_start_code(extradata, pos) {
        let nal_start = sc_pos + sc_len;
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

/// Extracts the NAL unit length prefix byte size (`1..=4`) from an ISO/IEC 14496-15
/// `hvcC` configuration record, or `None` for Annex-B / non-`hvcC` extradata.
pub fn hevc_hvcc_nal_length_size(extradata: &[u8]) -> Option<usize> {
    if extradata.len() >= 23 && extradata[0] == 1 {
        Some(((extradata[21] & 0x03) + 1) as usize)
    } else {
        None
    }
}

/// Parses an HEVC SPS NAL payload (excluding the 2-byte NAL unit header) through
/// `profile_tier_level(1, sps_max_sub_layers_minus1)` and inspects
/// `general_progressive_source_flag` and `general_interlaced_source_flag`.
///
/// Returns:
/// - `Some(false)` when `progressive && !interlaced` (unambiguously progressive),
/// - `Some(true)` when `interlaced && !progressive` (unambiguously interlaced),
/// - `None` when flags are ambiguous (`both true` / `both false`) or malformed.
fn hevc_sps_interlaced_state(raw_sps_payload: &[u8]) -> Option<bool> {
    let rbsp = strip_emulation_prevention(raw_sps_payload);
    // Minimum size: 1 byte (vps_id + max_sub_layers_minus1 + temporal_id_nesting)
    // + 12 bytes (general_* fields in profile_tier_level).
    if rbsp.len() < 13 {
        return None;
    }
    let mut br = BitReader::new(&rbsp);
    let _sps_video_parameter_set_id = br.read_bits(4)?;
    let sps_max_sub_layers_minus1 = br.read_bits(3)?;
    if sps_max_sub_layers_minus1 > 6 {
        return None;
    }
    let _sps_temporal_id_nesting_flag = br.read_flag()?;

    // profile_tier_level(1, sps_max_sub_layers_minus1):
    // general_profile_space (2) + general_tier_flag (1) + general_profile_idc (5)
    // + general_profile_compatibility_flag[32] (32) = 40 bits.
    br.skip_bits(40)?;
    let progressive = br.read_flag()?;
    let interlaced = br.read_flag()?;
    // Verify remaining 46 general_constraint_indicator bits + 8-bit general_level_idc exist.
    br.skip_bits(54)?;

    match (progressive, interlaced) {
        (true, false) => Some(false),
        (false, true) => Some(true),
        _ => None,
    }
}

/// Inspects HEVC codec extradata (`hvcC` configuration record or Annex-B
/// start-code stream) for SPS (`nal_unit_type == 33`) PTL source scan flags.
///
/// Returns:
/// - `Some(true)` if any SPS clearly marks interlaced (`interlaced && !progressive`),
/// - `Some(false)` if at least one SPS parsed cleanly and every SPS marks
///   progressive (`progressive && !interlaced`),
/// - `None` if no SPS was found or any SPS had ambiguous/unspecified scan flags.
pub fn hevc_extradata_interlaced_state(extradata: &[u8]) -> Option<bool> {
    if extradata.len() < 5 {
        return None;
    }

    let classify_nal = |nal: &[u8], saw_progressive: &mut bool, saw_ambiguous: &mut bool| -> Option<bool> {
        if nal.len() < 2 || (nal[0] & 0x80) != 0 {
            return None;
        }
        let nal_type = (nal[0] >> 1) & 0x3f;
        if nal_type == 33 {
            match hevc_sps_interlaced_state(&nal[2..]) {
                Some(true) => return Some(true),
                Some(false) => *saw_progressive = true,
                None => *saw_ambiguous = true,
            }
        }
        None
    };

    // ISO/IEC 14496-15 HEVCDecoderConfigurationRecord (`hvcC`) begins with version 1.
    if extradata.len() >= 23 && extradata[0] == 1 {
        let num_arrays = extradata[22] as usize;
        let mut pos = 23usize;
        let mut saw_progressive = false;
        let mut saw_ambiguous = false;
        for _ in 0..num_arrays {
            if pos + 3 > extradata.len() {
                break;
            }
            let num_nalus = u16::from_be_bytes([extradata[pos + 1], extradata[pos + 2]]) as usize;
            pos += 3;
            for _ in 0..num_nalus {
                if pos + 2 > extradata.len() {
                    return if saw_progressive && !saw_ambiguous {
                        Some(false)
                    } else {
                        None
                    };
                }
                let nalu_len = u16::from_be_bytes([extradata[pos], extradata[pos + 1]]) as usize;
                pos += 2;
                if nalu_len == 0 || nalu_len > extradata.len() - pos {
                    return if saw_progressive && !saw_ambiguous {
                        Some(false)
                    } else {
                        None
                    };
                }
                let nal = &extradata[pos..pos + nalu_len];
                pos += nalu_len;
                if let Some(inter) = classify_nal(nal, &mut saw_progressive, &mut saw_ambiguous) {
                    return Some(inter);
                }
            }
        }
        return if saw_progressive && !saw_ambiguous {
            Some(false)
        } else {
            None
        };
    }

    // Annex-B byte stream with 3-byte (0x000001) or 4-byte (0x00000001) start codes.
    let mut pos = 0usize;
    let mut saw_progressive = false;
    let mut saw_ambiguous = false;
    while let Some((sc_pos, sc_len)) = find_annexb_start_code(extradata, pos) {
        let nal_start = sc_pos + sc_len;
        let nal_end = match find_annexb_start_code(extradata, nal_start) {
            Some((next_sc, _)) => next_sc,
            None => extradata.len(),
        };
        let nal = &extradata[nal_start..nal_end];
        if let Some(inter) = classify_nal(nal, &mut saw_progressive, &mut saw_ambiguous) {
            return Some(inter);
        }
        pos = nal_end;
    }

    if saw_progressive && !saw_ambiguous {
        Some(false)
    } else {
        None
    }
}

/// Scans an HEVC SEI NAL unit payload (excluding the 2-byte NAL header) for an
/// ITU-T T.35 (`payloadType == 4`) SMPTE ST 2094-40 HDR10+ message.
pub fn hevc_sei_nal_has_hdr10_plus(raw_sei_payload: &[u8]) -> bool {
    let rbsp = strip_emulation_prevention(raw_sei_payload);
    let mut pos = 0usize;
    while pos < rbsp.len() {
        // Byte-aligned rbsp_trailing_bits (0x80) terminates the SEI NAL unit.
        if rbsp[pos] == 0x80 && pos + 1 == rbsp.len() {
            break;
        }
        let mut payload_type = 0usize;
        while pos < rbsp.len() && rbsp[pos] == 0xff {
            payload_type = payload_type.saturating_add(255);
            pos += 1;
        }
        if pos >= rbsp.len() {
            break;
        }
        payload_type = payload_type.saturating_add(rbsp[pos] as usize);
        pos += 1;

        let mut payload_size = 0usize;
        while pos < rbsp.len() && rbsp[pos] == 0xff {
            payload_size = payload_size.saturating_add(255);
            pos += 1;
        }
        if pos >= rbsp.len() {
            break;
        }
        payload_size = payload_size.saturating_add(rbsp[pos] as usize);
        pos += 1;

        if payload_size > rbsp.len() - pos {
            break;
        }
        let payload = &rbsp[pos..pos + payload_size];
        pos += payload_size;

        if payload_type == 4 && payload.starts_with(&HDR10_PLUS_T35_PREFIX) {
            return true;
        }
    }
    false
}

/// Scans a raw HEVC packet (`hvcC` length-prefixed or Annex-B start-code framed)
/// for PREFIX_SEI (39) or SUFFIX_SEI (40) NAL units containing HDR10+ T.35 metadata.
pub fn hevc_packet_has_hdr10_plus_sei(packet_data: &[u8], nal_length_size: Option<usize>) -> bool {
    let check_nal = |nal: &[u8]| -> bool {
        if nal.len() < 2 || (nal[0] & 0x80) != 0 {
            return false;
        }
        let nal_type = (nal[0] >> 1) & 0x3f;
        (nal_type == 39 || nal_type == 40) && hevc_sei_nal_has_hdr10_plus(&nal[2..])
    };

    if let Some(len_size) = nal_length_size.filter(|&n| (1..=4).contains(&n)) {
        let mut pos = 0usize;
        let mut framing_ok = true;
        while pos + len_size <= packet_data.len() {
            let mut nal_len = 0usize;
            for &b in &packet_data[pos..pos + len_size] {
                nal_len = (nal_len << 8) | usize::from(b);
            }
            pos += len_size;
            // Every valid HEVC NAL unit has at least a 2-byte header; a 1-byte
            // length (e.g. Annex-B 0x00000001 read as 4-byte BE length) or OOB
            // length means this packet is not cleanly length-prefixed.
            if nal_len < 2 || nal_len > packet_data.len() - pos {
                framing_ok = false;
                break;
            }
            if check_nal(&packet_data[pos..pos + nal_len]) {
                return true;
            }
            pos += nal_len;
        }
        if framing_ok && pos == packet_data.len() {
            return false;
        }
    }

    let mut pos = 0usize;
    while let Some((sc_pos, sc_len)) = find_annexb_start_code(packet_data, pos) {
        let nal_start = sc_pos + sc_len;
        let nal_end = match find_annexb_start_code(packet_data, nal_start) {
            Some((next_sc, _)) => next_sc,
            None => packet_data.len(),
        };
        if check_nal(&packet_data[nal_start..nal_end]) {
            return true;
        }
        pos = nal_end;
    }
    false
}

/// Zero-decode packet-level SEI scanner for HEVC HDR10+ metadata.
/// Inspects the first keyframe and up to `MAX_HEVC_SEI_SCAN_VIDEO_PACKETS` video
/// packets without opening a software HEVC decoder, while optionally forwarding
/// video packet PTS values into `pts_out` for reorder depth calculation.
unsafe fn scan_hevc_hdr10_plus_sei(
    fmt: *mut ffi::AVFormatContext,
    video_stream_index: i32,
    nal_length_size: Option<usize>,
    cancel: &Arc<CancelState>,
    mut pts_out: Option<&mut Vec<i64>>,
) -> bool {
    if fmt.is_null() || video_stream_index < 0 {
        return false;
    }
    let Some(mut pkt) = AvPacket::alloc() else {
        return false;
    };
    let nopts = av_nopts();
    let key_flag = ffi::AV_PKT_FLAG_KEY as c_int;
    let mut packets_read = 0usize;
    let mut video_packets_scanned = 0usize;
    let mut saw_keyframe = false;

    while packets_read < MAX_INTERLACE_PROBE_PACKETS {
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
        let is_key = ((*pkt.as_ptr()).flags & key_flag) != 0;
        if is_key {
            saw_keyframe = true;
        }
        let found = if !(*pkt.as_ptr()).data.is_null() && (*pkt.as_ptr()).size > 0 {
            let data =
                std::slice::from_raw_parts((*pkt.as_ptr()).data, (*pkt.as_ptr()).size as usize);
            hevc_packet_has_hdr10_plus_sei(data, nal_length_size)
        } else {
            false
        };
        pkt.unref();
        if found {
            return true;
        }
        video_packets_scanned += 1;
        if (saw_keyframe && video_packets_scanned >= MAX_HEVC_SEI_SCAN_VIDEO_PACKETS)
            || video_packets_scanned >= MAX_HEVC_SEI_SCAN_VIDEO_PACKETS * 2
        {
            break;
        }
    }
    false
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
    // Acquire thread budget permit before allocating dec_ctx so FFmpeg's decoder
    // threads are joined (dec_ctx drops) before the permit is released.
    let _thread_permit = crate::bif::shared_thread_budget().acquire_up_to(1);
    let Some(mut dec_ctx) = AvCodecCtx::alloc(dec) else {
        return out;
    };
    if ffi::avcodec_parameters_to_context(dec_ctx.as_mut_ptr(), par) < 0 {
        return out;
    }
    (*dec_ctx.as_mut_ptr()).thread_count = (1 + _thread_permit.count()) as c_int;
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

/// Discards pre-declared subtitle, attachment, data, and cover-art streams on
/// self-describing containers (Matroska/WebM, MP4/MOV) before `find_stream_info`
/// so sparse bitmap subtitle tracks (e.g. Blu-ray PGS) never drag header probing
/// across the full 5 MiB probesize window.
unsafe fn prepare_probe_stream_info(fmt: *mut ffi::AVFormatContext) {
    if fmt.is_null() || (*fmt).iformat.is_null() {
        return;
    }
    let raw_format = cstr_to_string((*(*fmt).iformat).name);
    let container = normalize_container(&raw_format);
    if !matches!(
        container.as_str(),
        "mkv" | "webm" | "mp4" | "flac" | "ogg" | "mp3"
    ) {
        return;
    }
    if !(*fmt).streams.is_null() {
        let nb = (*fmt).nb_streams as usize;
        for i in 0..nb {
            let st = *(*fmt).streams.add(i);
            if st.is_null() || (*st).codecpar.is_null() {
                continue;
            }
            let par = (*st).codecpar;
            let discard = match (*par).codec_type {
                ffi::AVMEDIA_TYPE_SUBTITLE
                | ffi::AVMEDIA_TYPE_ATTACHMENT
                | ffi::AVMEDIA_TYPE_DATA => true,
                ffi::AVMEDIA_TYPE_VIDEO => is_attached_pic_disposition((*st).disposition),
                _ => false,
            };
            if discard {
                (*st).discard = ffi::AVDISCARD_ALL;
            }
        }
    }
    const PROBE_MAX_BYTES: i64 = 2 * 1024 * 1024;
    const PROBE_MAX_ANALYZE_US: i64 = 2_000_000;
    if (*fmt).probesize <= 0 || (*fmt).probesize > PROBE_MAX_BYTES {
        (*fmt).probesize = PROBE_MAX_BYTES;
    }
    if (*fmt).max_analyze_duration <= 0 || (*fmt).max_analyze_duration > PROBE_MAX_ANALYZE_US {
        (*fmt).max_analyze_duration = PROBE_MAX_ANALYZE_US;
    }
}

// ---------------------------------------------------------------------------
// Pure-Rust header-only probe fast path (MKV/WebM & MP4 via DemuxCache)
// Skips reading 30-80 MiB MKV font attachments when no ASS extraction is needed
// and warms DemuxCache for immediately following analyze_video / remux jobs.
// ---------------------------------------------------------------------------

struct VideoBoxFacts {
    profile: String,
    codec_level: i32,
    bit_depth: i32,
    chroma: String,
    sps_interlaced: Option<bool>,
    sps_color_info: Option<VideoColorInfo>,
    /// True when HEVC SPS VUI was parsed cleanly (so `sps_color_info: None`
    /// definitively means the bitstream omits VUI color signaling).
    sps_vui_color_known: bool,
    hevc_nal_len_size: Option<usize>,
    header_reorder_depth: i32,
}

fn iso_matrix_to_name(matrix: u16) -> &'static str {
    match matrix {
        0 => "gbr",
        1 => "bt709",
        4 => "fcc",
        5 => "bt470bg",
        6 => "smpte170m",
        7 => "smpte240m",
        8 => "ycgco",
        9 => "bt2020nc",
        10 => "bt2020c",
        11 => "smpte2085",
        12 => "chroma-derived-nc",
        13 => "chroma-derived-c",
        14 => "ictcp",
        _ => "",
    }
}

fn iso_transfer_to_name(transfer: u16) -> &'static str {
    match transfer {
        1 => "bt709",
        4 => "bt470m",
        5 => "bt470bg",
        6 => "smpte170m",
        7 => "smpte240m",
        8 => "linear",
        9 => "log",
        10 => "log_sqrt",
        11 => "iec61966-2-4",
        12 => "bt1361e",
        13 => "iec61966-2-1",
        14 => "bt2020-10",
        15 => "bt2020-12",
        16 => "smpte2084",
        17 => "smpte428",
        18 => "arib-std-b67",
        _ => "",
    }
}

fn default_channel_layout(channels: i32) -> String {
    match channels {
        1 => "mono".to_string(),
        2 => "stereo".to_string(),
        3 => "2.1".to_string(),
        4 => "quad".to_string(),
        5 => "5.0".to_string(),
        6 => "5.1".to_string(),
        7 => "6.1".to_string(),
        8 => "7.1".to_string(),
        n if n > 0 => format!("{} channels", n),
        _ => String::new(),
    }
}

fn parse_audio_profile(codec: &str, cfg: &[u8]) -> String {
    if codec == "aac" && !cfg.is_empty() {
        let mut aot = (cfg[0] >> 3) & 0x1f;
        if aot == 31 && cfg.len() >= 2 {
            aot = 32 + (((cfg[0] & 0x07) << 3) | (cfg[1] >> 5));
        }
        return match aot {
            1 => "Main",
            2 => "LC",
            3 => "SSR",
            4 => "LTP",
            5 => "HE-AAC",
            29 => "HE-AACv2",
            _ => "",
        }
        .to_string();
    }
    String::new()
}

fn h264_profile_name(profile_idc: u8, constraints: u8) -> &'static str {
    match profile_idc {
        44 => "CAVLC 4:4:4",
        66 => {
            if (constraints & 0x40) != 0 {
                "Constrained Baseline"
            } else {
                "Baseline"
            }
        }
        77 => "Main",
        88 => "Extended",
        100 => {
            if (constraints & 0x30) == 0x30 {
                "Constrained High"
            } else {
                "High"
            }
        }
        110 => {
            if (constraints & 0x10) != 0 {
                "High 10 Intra"
            } else {
                "High 10"
            }
        }
        122 => {
            if (constraints & 0x10) != 0 {
                "High 4:2:2 Intra"
            } else {
                "High 4:2:2"
            }
        }
        244 => {
            if (constraints & 0x10) != 0 {
                "High 4:4:4 Intra"
            } else {
                "High 4:4:4 Predictive"
            }
        }
        _ => "",
    }
}

fn parse_video_codec_box_facts(codec: &str, cfg: &[u8], fallback_bd: u8) -> Option<VideoBoxFacts> {
    match codec {
        "h264" => {
            if cfg.len() < 7 || cfg[0] != 1 {
                return None;
            }
            let profile_idc = cfg[1];
            let constraints = cfg[2];
            let codec_level = cfg[3] as i32;
            let profile = h264_profile_name(profile_idc, constraints).to_string();

            let mut bit_depth = if fallback_bd > 0 { fallback_bd as i32 } else { 8 };
            let mut chroma = "4:2:0".to_string();
            let mut sps_interlaced = None;
            let mut sps_color_info = None;

            let num_sps = (cfg[5] & 0x1f) as usize;
            let mut pos = 6usize;
            for _ in 0..num_sps {
                if pos + 2 > cfg.len() {
                    break;
                }
                let sps_len = u16::from_be_bytes([cfg[pos], cfg[pos + 1]]) as usize;
                pos += 2;
                if sps_len == 0 || sps_len > cfg.len() - pos {
                    break;
                }
                let nal = &cfg[pos..pos + sps_len];
                pos += sps_len;
                if (nal[0] & 0x1f) == 7 {
                    if let Some(sf) = h264_sps_parse(&nal[1..]) {
                        bit_depth = sf.bit_depth;
                        chroma = sf.chroma.to_string();
                        sps_interlaced = match sps_interlaced {
                            Some(true) => Some(true),
                            _ => Some(sf.interlaced),
                        };
                        if sps_color_info.is_none() {
                            sps_color_info = sf.color_info;
                        }
                    }
                }
            }
            if sps_interlaced.is_none() {
                return None;
            }
            let header_reorder_depth = parse_h264_avcc_reorder_frames(cfg).unwrap_or(0) as i32;
            Some(VideoBoxFacts {
                profile,
                codec_level,
                bit_depth,
                chroma,
                sps_interlaced,
                sps_color_info,
                sps_vui_color_known: true,
                hevc_nal_len_size: None,
                header_reorder_depth,
            })
        }
        "hevc" => {
            if cfg.len() < 23 || cfg[0] != 1 {
                return None;
            }
            let profile = match cfg[1] & 0x1f {
                1 => "Main",
                2 => "Main 10",
                3 => "Main Still Picture",
                4 => "Rext",
                _ => "",
            }
            .to_string();
            let codec_level = cfg[12] as i32;
            let chroma = match cfg[16] & 0x03 {
                0 => "4:0:0",
                1 => "4:2:0",
                2 => "4:2:2",
                3 => "4:4:4",
                _ => "4:2:0",
            }
            .to_string();
            let bit_depth = ((cfg[17] & 0x07) as i32) + 8;
            let sps_interlaced = hevc_extradata_interlaced_state(cfg);
            let hevc_nal_len_size = hevc_hvcc_nal_length_size(cfg);
            let sps_facts = parse_hevc_hvcc_sps_facts(cfg);
            let header_reorder_depth = sps_facts.map_or(0, |f| f.reorder_frames as i32);
            let sps_color_info = sps_facts.and_then(|f| f.color_info);
            let sps_vui_color_known = sps_facts.is_some_and(|f| f.vui_parsed);
            Some(VideoBoxFacts {
                profile,
                codec_level,
                bit_depth,
                chroma,
                sps_interlaced,
                sps_color_info,
                sps_vui_color_known,
                hevc_nal_len_size,
                header_reorder_depth,
            })
        }
        "av1" => {
            if cfg.len() < 4 || cfg[0] != 0x81 {
                return None;
            }
            let profile = match (cfg[1] >> 5) & 0x07 {
                0 => "Main",
                1 => "High",
                2 => "Professional",
                _ => "",
            }
            .to_string();
            let codec_level = (cfg[1] & 0x1f) as i32;
            let high_bd = (cfg[2] & 0x40) != 0;
            let twelve = (cfg[2] & 0x20) != 0;
            let mono = (cfg[2] & 0x10) != 0;
            let sub_x = (cfg[2] & 0x08) != 0;
            let sub_y = (cfg[2] & 0x04) != 0;
            let bit_depth = if high_bd && twelve {
                12
            } else if high_bd {
                10
            } else {
                8
            };
            let chroma = if mono {
                "4:0:0"
            } else {
                match (sub_x, sub_y) {
                    (true, true) => "4:2:0",
                    (true, false) => "4:2:2",
                    (false, false) => "4:4:4",
                    _ => "4:2:0",
                }
            }
            .to_string();
            Some(VideoBoxFacts {
                profile,
                codec_level,
                bit_depth,
                chroma,
                sps_interlaced: Some(false),
                sps_color_info: None,
                sps_vui_color_known: false,
                hevc_nal_len_size: None,
                header_reorder_depth: 0,
            })
        }
        "vp9" => {
            // MP4 FullBox v1 `vpcC` (version=1, 3B flags, profile, level, bd/chroma/range, prim, trc, mat)
            if cfg.len() >= 10 && cfg[0] == 1 && cfg[1] == 0 && cfg[2] == 0 && cfg[3] == 0 {
                let profile = format!("Profile {}", cfg[4]);
                let codec_level = cfg[5] as i32;
                let bd = ((cfg[6] >> 4) & 0x0f) as i32;
                let bit_depth = if matches!(bd, 8 | 10 | 12) {
                    bd
                } else {
                    fallback_bd.max(8) as i32
                };
                let chroma = match (cfg[6] >> 1) & 0x07 {
                    0 | 1 => "4:2:0",
                    2 => "4:2:2",
                    3 => "4:4:4",
                    _ => "4:2:0",
                }
                .to_string();
                let prim = cfg[7] as u16;
                let trc = cfg[8] as u16;
                let mat = cfg[9] as u16;
                let sps_color_info = if prim != 2 || trc != 2 || mat != 2 {
                    Some(VideoColorInfo {
                        primaries: prim,
                        transfer: trc,
                        matrix: mat,
                        full_range: (cfg[6] & 1) != 0,
                    })
                } else {
                    None
                };
                return Some(VideoBoxFacts {
                    profile,
                    codec_level,
                    bit_depth,
                    chroma,
                    sps_interlaced: Some(false),
                    sps_color_info,
                    sps_vui_color_known: true,
                    hevc_nal_len_size: None,
                    header_reorder_depth: 0,
                });
            }
            // WebM/MKV VP9 CodecFeature TLV ([id, len=1, val]...)
            if cfg.len() >= 3 {
                let mut pos = 0usize;
                let mut prof: Option<u8> = None;
                let mut lvl: i32 = 0;
                let mut bd: i32 = fallback_bd.max(8) as i32;
                let mut chroma = "4:2:0";
                while pos + 2 <= cfg.len() {
                    let fid = cfg[pos];
                    let flen = cfg[pos + 1] as usize;
                    pos += 2;
                    if pos + flen > cfg.len() {
                        break;
                    }
                    if flen == 1 {
                        let val = cfg[pos];
                        match fid {
                            1 => prof = Some(val),
                            2 => lvl = val as i32,
                            3 if matches!(val, 8 | 10 | 12) => bd = val as i32,
                            4 => {
                                chroma = match val {
                                    0 | 1 => "4:2:0",
                                    2 => "4:2:2",
                                    3 => "4:4:4",
                                    _ => "4:2:0",
                                };
                            }
                            _ => {}
                        }
                    }
                    pos += flen;
                }
                if let Some(p) = prof {
                    return Some(VideoBoxFacts {
                        profile: format!("Profile {}", p),
                        codec_level: lvl,
                        bit_depth: bd,
                        chroma: chroma.to_string(),
                        sps_interlaced: Some(false),
                        sps_color_info: None,
                        sps_vui_color_known: false,
                        hevc_nal_len_size: None,
                        header_reorder_depth: 0,
                    });
                }
            }
            None
        }
        _ => None,
    }
}

fn try_probe_fast_mkv<S: PreadSource + ?Sized>(
    file: &S,
    mkv: &ParsedMkv,
    spec: &ProbeSpec,
    out_file: Option<&mut JobOutput>,
    cancel: &Arc<CancelState>,
) -> Option<(JobResult, Option<serde_json::Value>)> {
    if mkv.duration_ms <= 0 || mkv.tracks.is_empty() {
        return None;
    }

    let mut streams = Vec::with_capacity(mkv.tracks.len());
    let mut has_embedded_ass = false;
    let mut primary_video_pos: Option<usize> = None;
    let mut primary_video_track: Option<&crate::mkv_demux::MkvTrack> = None;
    let mut primary_need_hdr10_plus_hevc = false;
    let mut primary_hevc_nal_len_size: Option<usize> = None;
    let mut header_reorder_depth = 0i32;

    for t in &mkv.tracks {
        match t.kind {
            MkvTrackKind::Video => {
                if t.width == 0 || t.height == 0 {
                    return None;
                }
                let codec = normalize_codec_name(&t.codec_name);
                let box_facts = parse_video_codec_box_facts(&codec, &t.codec_config, t.bit_depth)?;
                let eff_color = t.color_info.or(box_facts.sps_color_info);
                // If a 10-bit+ HEVC track omits container Colour AND SPS VUI could
                // not be parsed cleanly, defer to FFmpeg so PQ/HLG HDR is never missed.
                if codec == "hevc"
                    && box_facts.bit_depth >= 10
                    && eff_color.is_none()
                    && !box_facts.sps_vui_color_known
                {
                    return None;
                }
                let (color_space, color_transfer) = match eff_color {
                    Some(ci) => (
                        iso_matrix_to_name(ci.matrix).to_string(),
                        iso_transfer_to_name(ci.transfer).to_string(),
                    ),
                    None => (String::new(), String::new()),
                };

                let frame_rate = if t.default_duration_ns > 0 {
                    let fps = 1_000_000_000.0 / (t.default_duration_ns as f64);
                    if fps.is_finite() && fps > 0.0 && fps <= 1000.0 {
                        fps as f32
                    } else {
                        0.0
                    }
                } else {
                    0.0
                };
                if primary_video_pos.is_none() && frame_rate <= 0.0 {
                    return None;
                }

                let definitely_progressive = matches!(codec.as_str(), "av1" | "vp9")
                    || box_facts.sps_interlaced == Some(false)
                    || t.flag_interlaced == 2;
                let interlaced = if t.flag_interlaced == 1 {
                    true
                } else if definitely_progressive {
                    false
                } else {
                    // Ambiguous interlace (e.g. H.264 MBAFF or unspecified HEVC PTL):
                    // fall back to FFmpeg's bounded 12-frame interlace probe.
                    return None;
                };

                let is_primary = primary_video_pos.is_none();
                if is_primary {
                    primary_video_pos = Some(streams.len());
                    primary_video_track = Some(t);
                    header_reorder_depth = box_facts.header_reorder_depth.max(0);
                    if color_transfer == "smpte2084" {
                        if codec == "hevc" {
                            if matches!(t.content_encoding, MkvContentEncoding::Unsupported) {
                                return None;
                            }
                            primary_need_hdr10_plus_hevc = true;
                            primary_hevc_nal_len_size = box_facts.hevc_nal_len_size;
                        } else if codec == "av1" {
                            // PQ AV1 requires 1-frame decode to inspect dynamic HDR10+ side data.
                            return None;
                        }
                    }
                }

                streams.push(ProbeStreamFact {
                    stream_index: t.stream_index,
                    kind: "video".to_string(),
                    codec,
                    profile: box_facts.profile,
                    codec_level: box_facts.codec_level,
                    bit_depth: box_facts.bit_depth,
                    chroma: box_facts.chroma,
                    width: i32::from(t.width),
                    height: i32::from(t.height),
                    bitrate_bps: 0,
                    frame_rate,
                    color_space,
                    color_transfer,
                    dv_profile: t.dv_profile,
                    dv_bl_compat_id: t.dv_bl_compat_id,
                    dv_el_present: t.dv_el_present,
                    hdr10_plus: false,
                    is_vfr: false,
                    interlaced,
                    channels: 0,
                    channel_layout: String::new(),
                    sample_rate: 0,
                    language: t.language.clone(),
                    title: t.title.clone(),
                    is_default: t.is_default,
                    is_forced: t.is_forced,
                });
            }
            MkvTrackKind::Audio => {
                let codec = normalize_codec_name(&t.codec_name);
                if codec.is_empty()
                    || codec.starts_with("a_")
                    || t.channels == 0
                    || t.sample_rate == 0
                {
                    return None;
                }
                let channels = i32::from(t.channels);
                let profile = parse_audio_profile(&codec, &t.codec_config);
                streams.push(ProbeStreamFact {
                    stream_index: t.stream_index,
                    kind: "audio".to_string(),
                    codec,
                    profile,
                    codec_level: 0,
                    bit_depth: 0,
                    chroma: String::new(),
                    width: 0,
                    height: 0,
                    bitrate_bps: 0,
                    frame_rate: 0.0,
                    color_space: String::new(),
                    color_transfer: String::new(),
                    dv_profile: 0,
                    dv_bl_compat_id: 0,
                    dv_el_present: false,
                    hdr10_plus: false,
                    is_vfr: false,
                    interlaced: false,
                    channels,
                    channel_layout: default_channel_layout(channels),
                    sample_rate: t.sample_rate as i32,
                    language: t.language.clone(),
                    title: t.title.clone(),
                    is_default: t.is_default,
                    is_forced: t.is_forced,
                });
            }
            MkvTrackKind::Subtitle => {
                let codec = normalize_codec_name(&t.codec_name);
                if codec.is_empty() || codec.starts_with("s_") {
                    return None;
                }
                if codec == "ass" {
                    has_embedded_ass = true;
                }
                streams.push(ProbeStreamFact {
                    stream_index: t.stream_index,
                    kind: "subtitle".to_string(),
                    codec,
                    profile: String::new(),
                    codec_level: 0,
                    bit_depth: 0,
                    chroma: String::new(),
                    width: 0,
                    height: 0,
                    bitrate_bps: 0,
                    frame_rate: 0.0,
                    color_space: String::new(),
                    color_transfer: String::new(),
                    dv_profile: 0,
                    dv_bl_compat_id: 0,
                    dv_el_present: false,
                    hdr10_plus: false,
                    is_vfr: false,
                    interlaced: false,
                    channels: 0,
                    channel_layout: String::new(),
                    sample_rate: 0,
                    language: t.language.clone(),
                    title: t.title.clone(),
                    is_default: t.is_default,
                    is_forced: t.is_forced,
                });
            }
            MkvTrackKind::Other => {}
        }
    }

    if streams.is_empty() {
        return None;
    }

    // Pure-Rust single-keyframe HEVC HDR10+ SEI check (1 small pread, zero decoder, zero font I/O).
    if primary_need_hdr10_plus_hevc && !cancel.is_canceled_or_shutdown() {
        if let (Some(v_pos), Some(vt)) = (primary_video_pos, primary_video_track) {
            let first_cluster = mkv.effective_first_cluster_offset(file);
            if let Ok(Some((_, kf_bytes))) = mkv.sample_cluster_keyframe_and_audio(
                file,
                first_cluster,
                vt,
                true,
                None,
                0,
                cancel,
                |_, _| false,
            ) {
                if hevc_packet_has_hdr10_plus_sei(&kf_bytes, primary_hevc_nal_len_size) {
                    streams[v_pos].hdr10_plus = true;
                }
            }
        }
    }

    // Only scan MKV `Attachments` entries when explicitly requested AND an embedded
    // ASS subtitle track is present; non-ASS MKVs never seek across 30+ AttachedFile
    // headers, reporting presence (`1` vs `0`) directly from the header span.
    let need_inline_fonts = spec.extract_attachments && has_embedded_ass && mkv.has_attachments_section();
    if spec.head_only && need_inline_fonts {
        // Never risk partial writes to `out_file` from a 64 KiB head window when
        // inline font extraction is requested; let caller reopen the full input.
        return None;
    }
    let lazy_attachments = if need_inline_fonts {
        Some(mkv.ensure_attachments(file)?)
    } else {
        None
    };

    let attachment_count = match lazy_attachments {
        Some(atts) => atts
            .iter()
            .filter(|a| {
                !a.filename.is_empty() && a.data_len > 0 && a.data_len <= MAX_ATTACHMENT_BYTES as u64
            })
            .count() as i32,
        None => i32::from(mkv.has_attachments_section()),
    };

    // Validate attachment spans before emitting any bytes so we never partially
    // write to `out_file` and then fall back to FFmpeg.
    if let Some(atts) = lazy_attachments {
        if attachment_count > 0 {
            for att in atts {
                if !att.filename.is_empty()
                    && att.data_len > 0
                    && att.data_len <= MAX_ATTACHMENT_BYTES as u64
                    && att.data_offset.saturating_add(att.data_len) > mkv.file_size
                {
                    return None;
                }
            }
        }
    }

    // Only pread MKV font FileData when explicitly requested AND an embedded ASS
    // subtitle track is present; non-ASS MKVs read ZERO bytes of font payloads.
    if spec.extract_attachments {
        if let Some(out) = out_file {
            if let Some(atts) = lazy_attachments {
                if attachment_count > 0 {
                    let mut buf = Vec::new();
                    for att in atts {
                        if cancel.is_canceled_or_shutdown() {
                            return Some((JobResult::canceled(0), None));
                        }
                        if att.filename.is_empty()
                            || att.data_len == 0
                            || att.data_len > MAX_ATTACHMENT_BYTES as u64
                        {
                            continue;
                        }
                        buf.resize(att.data_len as usize, 0);
                        if let Err(e) = read_exact_at(file, att.data_offset, &mut buf) {
                            return Some((
                                JobResult::error(
                                    "input_read_failed",
                                    true,
                                    format!("failed to read MKV attachment {}: {}", att.filename, e),
                                ),
                                None,
                            ));
                        }
                        let mime = if att.mime_type.is_empty() {
                            infer_font_mime(&att.filename)
                        } else {
                            att.mime_type.as_str()
                        };
                        if let Err(e) =
                            write_attachment_record(out, att.stream_index, &att.filename, mime, &buf)
                        {
                            if cancel.is_canceled_or_shutdown() {
                                return Some((JobResult::canceled(0), None));
                            }
                            return Some((
                                JobResult::error(
                                    "output_write_failed",
                                    true,
                                    format!("failed to write inline probe attachment: {}", e),
                                ),
                                None,
                            ));
                        }
                    }
                }
            }
            if let Err(e) = out.flush() {
                if cancel.is_canceled_or_shutdown() {
                    return Some((JobResult::canceled(0), None));
                }
                return Some((
                    JobResult::error(
                        "output_write_failed",
                        true,
                        format!("failed to flush inline probe attachment stream: {}", e),
                    ),
                    None,
                ));
            }
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return Some((JobResult::canceled(0), None));
    }

    let bitrate_bps = if mkv.duration_ms > 0 {
        (((mkv.file_size as u128) * 8 * 1000) / (mkv.duration_ms as u128)).min(i64::MAX as u128)
            as i64
    } else {
        0
    };

    let result = ProbeResult {
        container: mkv.container.clone(),
        duration_ms: mkv.duration_ms,
        bitrate_bps,
        streams,
        chapters: mkv.chapters.clone(),
        max_video_reorder_depth: header_reorder_depth,
        attachment_count,
    };
    Some(match serde_json::to_value(&result) {
        Ok(val) => (JobResult::success(0), Some(val)),
        Err(e) => (
            JobResult::error(
                "serialize_failed",
                true,
                format!("failed to serialize probe result: {}", e),
            ),
            None,
        ),
    })
}

fn try_probe_fast_mp4<S: PreadSource + ?Sized>(
    file: &S,
    mp4: &ParsedMp4,
    spec: &ProbeSpec,
    out_file: Option<&mut JobOutput>,
    cancel: &Arc<CancelState>,
) -> Option<(JobResult, Option<serde_json::Value>)> {
    if mp4.duration_ms <= 0 || mp4.tracks.is_empty() {
        return None;
    }
    // Preserve QuickTime text chapter tracks and any skipped auxiliary tracks
    // (e.g. secondary ALAC/LPCM audio) by falling back to FFmpeg probe.
    if (mp4.has_qt_chap_track && mp4.chapters.is_empty()) || mp4.has_skipped_auxiliary_track {
        return None;
    }

    let mut streams = Vec::with_capacity(mp4.tracks.len());
    let mut primary_video_pos: Option<usize> = None;
    let mut primary_video_track: Option<&crate::mp4_demux::Mp4Track> = None;
    let mut primary_need_hdr10_plus_hevc = false;
    let mut primary_hevc_nal_len_size: Option<usize> = None;
    let mut header_reorder_depth = 0i32;

    for t in &mp4.tracks {
        match t.kind {
            Mp4TrackKind::Video => {
                if t.width == 0 || t.height == 0 {
                    return None;
                }
                let codec = normalize_codec_name(&t.codec_name);
                let box_facts = parse_video_codec_box_facts(&codec, &t.codec_config, t.bit_depth)?;
                let eff_color = t.color_info.or(box_facts.sps_color_info);
                if codec == "hevc"
                    && box_facts.bit_depth >= 10
                    && eff_color.is_none()
                    && !box_facts.sps_vui_color_known
                {
                    return None;
                }
                let (color_space, color_transfer) = match eff_color {
                    Some(ci) => (
                        iso_matrix_to_name(ci.matrix).to_string(),
                        iso_transfer_to_name(ci.transfer).to_string(),
                    ),
                    None => (String::new(), String::new()),
                };

                let definitely_progressive = matches!(codec.as_str(), "av1" | "vp9")
                    || box_facts.sps_interlaced == Some(false);
                if !definitely_progressive {
                    return None;
                }

                let frame_rate = t.frame_rate_fps();
                let is_primary = primary_video_pos.is_none();
                if is_primary {
                    primary_video_pos = Some(streams.len());
                    primary_video_track = Some(t);
                    header_reorder_depth = box_facts.header_reorder_depth.max(0);
                    if color_transfer == "smpte2084" {
                        if codec == "hevc" {
                            primary_need_hdr10_plus_hevc = true;
                            primary_hevc_nal_len_size = box_facts.hevc_nal_len_size;
                        } else if codec == "av1" {
                            return None;
                        }
                    }
                }

                streams.push(ProbeStreamFact {
                    stream_index: t.stream_index,
                    kind: "video".to_string(),
                    codec,
                    profile: box_facts.profile,
                    codec_level: box_facts.codec_level,
                    bit_depth: box_facts.bit_depth,
                    chroma: box_facts.chroma,
                    width: i32::from(t.width),
                    height: i32::from(t.height),
                    bitrate_bps: i64::from(t.avg_bitrate),
                    frame_rate,
                    color_space,
                    color_transfer,
                    dv_profile: t.dv_profile,
                    dv_bl_compat_id: t.dv_bl_compat_id,
                    dv_el_present: t.dv_el_present,
                    hdr10_plus: false,
                    is_vfr: t.is_vfr,
                    interlaced: false,
                    channels: 0,
                    channel_layout: String::new(),
                    sample_rate: 0,
                    language: t.language.clone(),
                    title: t.title.clone(),
                    is_default: t.is_default,
                    is_forced: t.is_forced,
                });
            }
            Mp4TrackKind::Audio => {
                let codec = normalize_codec_name(&t.codec_name);
                if codec.is_empty() || t.channels == 0 || t.sample_rate == 0 {
                    return None;
                }
                let channels = i32::from(t.channels);
                let profile = parse_audio_profile(&codec, &t.codec_config);
                streams.push(ProbeStreamFact {
                    stream_index: t.stream_index,
                    kind: "audio".to_string(),
                    codec,
                    profile,
                    codec_level: 0,
                    bit_depth: 0,
                    chroma: String::new(),
                    width: 0,
                    height: 0,
                    bitrate_bps: i64::from(t.avg_bitrate),
                    frame_rate: 0.0,
                    color_space: String::new(),
                    color_transfer: String::new(),
                    dv_profile: 0,
                    dv_bl_compat_id: 0,
                    dv_el_present: false,
                    hdr10_plus: false,
                    is_vfr: false,
                    interlaced: false,
                    channels,
                    channel_layout: default_channel_layout(channels),
                    sample_rate: t.sample_rate as i32,
                    language: t.language.clone(),
                    title: t.title.clone(),
                    is_default: t.is_default,
                    is_forced: t.is_forced,
                });
            }
            Mp4TrackKind::Subtitle => {
                let codec = normalize_codec_name(&t.codec_name);
                if codec.is_empty() {
                    return None;
                }
                streams.push(ProbeStreamFact {
                    stream_index: t.stream_index,
                    kind: "subtitle".to_string(),
                    codec,
                    profile: String::new(),
                    codec_level: 0,
                    bit_depth: 0,
                    chroma: String::new(),
                    width: 0,
                    height: 0,
                    bitrate_bps: 0,
                    frame_rate: 0.0,
                    color_space: String::new(),
                    color_transfer: String::new(),
                    dv_profile: 0,
                    dv_bl_compat_id: 0,
                    dv_el_present: false,
                    hdr10_plus: false,
                    is_vfr: false,
                    interlaced: false,
                    channels: 0,
                    channel_layout: String::new(),
                    sample_rate: 0,
                    language: t.language.clone(),
                    title: t.title.clone(),
                    is_default: t.is_default,
                    is_forced: t.is_forced,
                });
            }
            Mp4TrackKind::Other => {}
        }
    }

    if streams.is_empty() {
        return None;
    }

    if primary_need_hdr10_plus_hevc && !cancel.is_canceled_or_shutdown() {
        if let (Some(v_pos), Some(vt)) = (primary_video_pos, primary_video_track) {
            let first_extent = vt.first_sample_extent.or_else(|| {
                vt.sample_table()
                    .ok()
                    .and_then(|t| t.samples.first().map(|s| (s.offset, s.size)))
            });
            if let Some((offset, size)) = first_extent {
                if size > 0 && size <= 16 * 1024 * 1024 {
                    let mut buf = vec![0u8; size as usize];
                    if read_exact_at(file, offset, &mut buf).is_ok()
                        && hevc_packet_has_hdr10_plus_sei(&buf, primary_hevc_nal_len_size)
                    {
                        streams[v_pos].hdr10_plus = true;
                    }
                }
            }
        }
    }

    if spec.extract_attachments {
        if let Some(out) = out_file {
            if let Err(e) = out.flush() {
                if cancel.is_canceled_or_shutdown() {
                    return Some((JobResult::canceled(0), None));
                }
                return Some((
                    JobResult::error(
                        "output_write_failed",
                        true,
                        format!("failed to flush inline probe attachment stream: {}", e),
                    ),
                    None,
                ));
            }
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return Some((JobResult::canceled(0), None));
    }

    let bitrate_bps = if mp4.duration_ms > 0 {
        (((mp4.file_size as u128) * 8 * 1000) / (mp4.duration_ms as u128)).min(i64::MAX as u128)
            as i64
    } else {
        0
    };

    let result = ProbeResult {
        container: "mp4".to_string(),
        duration_ms: mp4.duration_ms,
        bitrate_bps,
        streams,
        chapters: mp4.chapters.clone(),
        max_video_reorder_depth: header_reorder_depth,
        attachment_count: 0,
    };
    Some(match serde_json::to_value(&result) {
        Ok(val) => (JobResult::success(0), Some(val)),
        Err(e) => (
            JobResult::error(
                "serialize_failed",
                true,
                format!("failed to serialize probe result: {}", e),
            ),
            None,
        ),
    })
}

/// Read-only `PreadSource` backed by a pre-read file head window (e.g. Phase 1
/// fingerprint's 64 KiB prefix passed via shared `memfd` slab).
/// Sets `truncated` on any attempt to read past `head.len()` so head-only
/// probing never silently drops EOF chapters, attachments, or SEI payloads.
struct HeadOnlyPread<'a> {
    head: &'a [u8],
    file_size: u64,
    truncated: AtomicBool,
}

impl<'a> HeadOnlyPread<'a> {
    fn new(head: &'a [u8], file_size: u64) -> Self {
        Self {
            head,
            file_size,
            truncated: AtomicBool::new(false),
        }
    }

    fn was_truncated(&self) -> bool {
        self.truncated.load(Ordering::Relaxed)
    }
}

impl PreadSource for HeadOnlyPread<'_> {
    fn read_at_pos(&self, buf: &mut [u8], offset: u64) -> std::io::Result<usize> {
        if buf.is_empty() || offset >= self.file_size {
            return Ok(0);
        }
        let avail_len = self.head.len() as u64;
        if offset >= avail_len {
            self.truncated.store(true, Ordering::Relaxed);
            return Err(std::io::Error::new(
                std::io::ErrorKind::UnexpectedEof,
                "head_only_truncated",
            ));
        }
        let start = offset as usize;
        let max_want = (self.file_size - offset).min(buf.len() as u64) as usize;
        let avail = self.head.len() - start;
        if max_want > avail {
            self.truncated.store(true, Ordering::Relaxed);
            return Err(std::io::Error::new(
                std::io::ErrorKind::UnexpectedEof,
                "head_only_truncated",
            ));
        }
        buf[..max_want].copy_from_slice(&self.head[start..start + max_want]);
        Ok(max_want)
    }
}

fn try_probe_from_pread<S: PreadSource + ?Sized>(
    src: &S,
    file_size: u64,
    spec: &ProbeSpec,
    out_file: Option<&mut JobOutput>,
    cancel: &Arc<CancelState>,
) -> Option<(JobResult, Option<serde_json::Value>)> {
    if file_size < 12 {
        return None;
    }
    let mut magic = [0u8; 16];
    let probe_len = (file_size as usize).min(magic.len());
    if read_exact_at(src, 0, &mut magic[..probe_len]).is_err() {
        if cancel.is_canceled_or_shutdown() {
            return Some((JobResult::canceled(0), None));
        }
        return None;
    }
    let head = &magic[..probe_len];
    if looks_like_ebml(head) {
        let mkv = match ParsedMkv::parse_headers(src, file_size) {
            Ok(m) => m,
            Err(_) => {
                if cancel.is_canceled_or_shutdown() {
                    return Some((JobResult::canceled(0), None));
                }
                return None;
            }
        };
        return try_probe_fast_mkv(src, &mkv, spec, out_file, cancel);
    }
    if looks_like_mp4(head) {
        let mp4 = match ParsedMp4::parse_for_probe(src, file_size) {
            Ok(m) => m,
            Err(_) => {
                if cancel.is_canceled_or_shutdown() {
                    return Some((JobResult::canceled(0), None));
                }
                return None;
            }
        };
        return try_probe_fast_mp4(src, &mp4, spec, out_file, cancel);
    }
    None
}

fn try_run_probe_fast_rust(
    spec: &ProbeSpec,
    in_source: Option<&JobInput>,
    out_file: Option<&mut JobOutput>,
    cancel: &Arc<CancelState>,
) -> Option<(JobResult, Option<serde_json::Value>)> {
    if spec.head_only {
        if spec.input_format.is_empty() && !spec.scan_reorder_depth {
            if let Some(JobInput::Slab(slab)) = in_source {
                let file_size = u64::try_from(spec.known_file_size).unwrap_or(0);
                if file_size >= 12 && !slab.is_empty() {
                    let src = HeadOnlyPread::new(slab.as_slice(), file_size);
                    if let Some(res) =
                        try_probe_from_pread(&src, file_size, spec, out_file, cancel)
                    {
                        if !src.was_truncated() && res.0.ok {
                            return Some(res);
                        }
                    }
                }
            }
        }
        return Some((
            JobResult::error(
                "need_full_input",
                true,
                "head-only probe requires full input",
            ),
            None,
        ));
    }
    if !spec.input_format.is_empty() || spec.scan_reorder_depth {
        return None;
    }
    if !spec.input_url.is_empty() {
        let src = match LoopbackRangeSource::open(&spec.input_url, Arc::clone(cancel)) {
            Some(s) => s,
            None => {
                if cancel.is_canceled_or_shutdown() {
                    return Some((JobResult::canceled(0), None));
                }
                return None;
            }
        };
        let file_size = src.len();
        return try_probe_from_pread(&src, file_size, spec, out_file, cancel);
    }
    let Some(JobInput::File(file)) = in_source else {
        return None;
    };
    let parsed = get_or_parse_container(file)?;
    match parsed {
        CachedContainer::Mkv(mkv) => try_probe_fast_mkv(file, &mkv, spec, out_file, cancel),
        CachedContainer::Mp4(mp4) => try_probe_fast_mp4(file, &mp4, spec, out_file, cancel),
        CachedContainer::Unsupported => None,
    }
}

/// Probes container headers, elementary streams, chapters, and optional exact
/// video reorder depth via pure-Rust MKV/MP4 fast paths (with seamless
/// libavformat fallback) without spawning external processes.
pub fn run_probe(
    spec: &ProbeSpec,
    in_source: Option<JobInput>,
    mut out_file: Option<&mut JobOutput>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    crate::bif::hint_random_access_input(in_source.as_ref());

    if let Some(fast) = try_run_probe_fast_rust(spec, in_source.as_ref(), out_file.as_deref_mut(), cancel) {
        return fast;
    }

    let mut input = match AvFormatInput::open_headers_with_avio_buf_size(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        AVIO_RANDOM_SEEK_BUF_SIZE,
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

    unsafe {
        prepare_probe_stream_info(input.as_mut_ptr());
    }
    if let Err(mut job_res) = input.find_stream_info() {
        if job_res.code == "input_open_failed" || job_res.code == "probe_failed" {
            job_res.fallback_ok = false;
        }
        return (job_res, None);
    }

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
        primary_is_hevc,
        primary_hevc_nal_len_size,
        header_delay,
        attachment_count,
        has_embedded_ass,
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
            let mut attachment_count: i32 = 0;
            let mut has_embedded_ass = false;
            let mut primary_video_idx: Option<i32> = None;
            let mut primary_video_pos: Option<usize> = None;
            let mut primary_need_interlace_probe = false;
            let mut primary_need_hdr10_plus_probe = false;
            let mut primary_is_hevc = false;
            let mut primary_hevc_nal_len_size: Option<usize> = None;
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
                        ffi::AVMEDIA_TYPE_ATTACHMENT => {
                            if !(*par).extradata.is_null()
                                && (*par).extradata_size > 0
                                && ((*par).extradata_size as usize) <= MAX_ATTACHMENT_BYTES
                                && !dict_get_string((*st).metadata, "filename").is_empty()
                            {
                                attachment_count = attachment_count.saturating_add(1);
                            }
                            continue;
                        }
                        _ => continue,
                    };

                    let raw_codec = cstr_to_string(ffi::avcodec_get_name((*par).codec_id));
                    let codec = normalize_codec_name(&raw_codec);
                    if kind == "subtitle" && codec == "ass" {
                        has_embedded_ass = true;
                    }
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
                        let mut hevc_nal_len_size: Option<usize> = None;
                        if !(*par).extradata.is_null() && (*par).extradata_size > 0 {
                            let extradata = std::slice::from_raw_parts(
                                (*par).extradata as *const u8,
                                (*par).extradata_size as usize,
                            );
                            if codec == "h264" {
                                sps_state = h264_extradata_interlaced_state(extradata);
                            } else if codec == "hevc" {
                                sps_state = hevc_extradata_interlaced_state(extradata);
                                hevc_nal_len_size = hevc_hvcc_nal_length_size(extradata);
                            }
                            if !inter && (*par).field_order == ffi::AV_FIELD_UNKNOWN {
                                inter = sps_state == Some(true);
                            }
                        }
                        if is_primary {
                            // AV1 and VP9 cannot be interlaced; H.264 with SPS
                            // frame_mbs_only_flag == 1 or HEVC with SPS PTL
                            // progressive && !interlaced (`Some(false)`) is
                            // progressive, avoiding 12-frame software decode on ingest.
                            let definitely_progressive = matches!(codec.as_str(), "av1" | "vp9")
                                || sps_state == Some(false);
                            primary_need_interlace_probe = !definitely_progressive
                                && ((*par).field_order == ffi::AV_FIELD_UNKNOWN
                                    || sps_state == Some(true));
                            primary_need_hdr10_plus_probe = !stream_hdr10_plus
                                && (*par).color_trc == ffi::AVCOL_TRC_SMPTE2084;
                            primary_is_hevc = codec == "hevc";
                            primary_hevc_nal_len_size = hevc_nal_len_size;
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

                    let language = normalize_lang(&dict_get_string((*st).metadata, "language"));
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
                primary_is_hevc,
                primary_hevc_nal_len_size,
                header_delay,
                attachment_count,
                has_embedded_ass,
            )
        };

    // Emit already-loaded MKV font attachments inline while header extradata is hot,
    // eliminating a second full open + 30-80 MiB font read from NAS during local ingest.
    if spec.extract_attachments {
        if let Some(ref mut out) = out_file {
            if has_embedded_ass && attachment_count > 0 {
                let nb_streams = unsafe { (*fmt).nb_streams };
                for idx in 0..nb_streams {
                    if cancel.is_canceled_or_shutdown() {
                        return (JobResult::canceled(0), None);
                    }
                    let st = unsafe { *(*fmt).streams.add(idx as usize) };
                    if st.is_null() {
                        continue;
                    }
                    let par = unsafe { (*st).codecpar };
                    if par.is_null() || unsafe { (*par).codec_type } != ffi::AVMEDIA_TYPE_ATTACHMENT
                    {
                        continue;
                    }
                    let extradata = unsafe { (*par).extradata };
                    let extradata_size = unsafe { (*par).extradata_size };
                    if extradata.is_null()
                        || extradata_size <= 0
                        || (extradata_size as usize) > MAX_ATTACHMENT_BYTES
                    {
                        continue;
                    }
                    let filename = unsafe { dict_get_string((*st).metadata, "filename") };
                    if filename.is_empty() {
                        continue;
                    }
                    let mime = {
                        let m = unsafe { dict_get_string((*st).metadata, "mimetype") };
                        if m.is_empty() {
                            infer_font_mime(&filename).to_string()
                        } else {
                            m
                        }
                    };
                    let data = unsafe { std::slice::from_raw_parts(extradata, extradata_size as usize) };
                    if let Err(e) =
                        write_attachment_record(*out, idx as i32, &filename, &mime, data)
                    {
                        if cancel.is_canceled_or_shutdown() {
                            return (JobResult::canceled(0), None);
                        }
                        return (
                            JobResult::error(
                                "output_write_failed",
                                true,
                                format!("failed to write inline probe attachment: {}", e),
                            ),
                            None,
                        );
                    }
                }
            }
            if let Err(e) = out.flush() {
                if cancel.is_canceled_or_shutdown() {
                    return (JobResult::canceled(0), None);
                }
                return (
                    JobResult::error(
                        "output_write_failed",
                        true,
                        format!("failed to flush inline probe attachment stream: {}", e),
                    ),
                    None,
                );
            }
        }
    }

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
        if !primary_need_interlace_probe
            && primary_need_hdr10_plus_probe
            && primary_is_hevc
            && !cancel.is_canceled_or_shutdown()
        {
            // Pure-Rust HEVC SEI scan avoids opening a software 4K HEVC decoder
            // solely to check for ITU-T T.35 HDR10+ dynamic metadata.
            let found_hdr10_plus = unsafe {
                scan_hevc_hdr10_plus_sei(
                    fmt,
                    v_idx,
                    primary_hevc_nal_len_size,
                    cancel,
                    if spec.scan_reorder_depth {
                        Some(&mut collected_pts)
                    } else {
                        None
                    },
                )
            };
            if found_hdr10_plus {
                streams[v_pos].hdr10_plus = true;
            }
        } else {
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
        attachment_count,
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
    use std::fs::File;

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

    fn build_hevc_sps_nal(progressive: bool, interlaced: bool, force_epb: bool) -> Vec<u8> {
        let mut bw = BitWriter::new();
        bw.write_bits(0, 4); // sps_video_parameter_set_id
        bw.write_bits(0, 3); // sps_max_sub_layers_minus1
        bw.write_bit(true); // sps_temporal_id_nesting_flag
        // profile_tier_level(1, 0)
        bw.write_bits(0, 2); // general_profile_space
        bw.write_bit(false); // general_tier_flag
        bw.write_bits(2, 5); // general_profile_idc = Main 10
        // general_profile_compatibility_flag[32]: zeros force 0x00 0x00 0x03 EPB when force_epb is set
        bw.write_bits(if force_epb { 0x0000_0001 } else { 0x2000_0000 }, 32);
        bw.write_bit(progressive);
        bw.write_bit(interlaced);
        bw.write_bit(false); // general_non_packed_constraint_flag
        bw.write_bit(progressive && !interlaced); // general_frame_only_constraint_flag
        bw.write_bits(0, 32); // remaining constraint bits hi
        bw.write_bits(0, 12); // remaining constraint bits lo
        bw.write_bits(153, 8); // general_level_idc (Level 5.1)
        let rbsp = bw.finish();
        let escaped = insert_emulation_prevention(&rbsp);
        if force_epb {
            assert!(
                escaped.len() > rbsp.len(),
                "expected EPB insertion in HEVC SPS RBSP"
            );
        }
        let mut nal = Vec::with_capacity(2 + escaped.len());
        nal.push(33 << 1); // forbidden_zero=0, nal_unit_type=33 (SPS), layer_id_hi=0
        nal.push(0x01); // temporal_id_plus1=1
        nal.extend_from_slice(&escaped);
        nal
    }

    fn wrap_hvcc(arrays: &[(u8, &[&[u8]])], nal_len_size: u8) -> Vec<u8> {
        let mut out = vec![0u8; 23];
        out[0] = 1; // configurationVersion
        out[21] = 0xfc | ((nal_len_size - 1) & 0x03);
        out[22] = arrays.len() as u8;
        for &(nal_type, nals) in arrays {
            out.push(0x80 | (nal_type & 0x3f));
            out.extend_from_slice(&(nals.len() as u16).to_be_bytes());
            for nal in nals {
                out.extend_from_slice(&(nal.len() as u16).to_be_bytes());
                out.extend_from_slice(nal);
            }
        }
        out
    }

    fn build_hevc_sei_nal(nal_type: u8, messages: &[(usize, &[u8])]) -> Vec<u8> {
        let mut rbsp = Vec::new();
        for &(mut ptype, payload) in messages {
            while ptype >= 255 {
                rbsp.push(0xff);
                ptype -= 255;
            }
            rbsp.push(ptype as u8);
            let mut psize = payload.len();
            while psize >= 255 {
                rbsp.push(0xff);
                psize -= 255;
            }
            rbsp.push(psize as u8);
            rbsp.extend_from_slice(payload);
        }
        rbsp.push(0x80); // rbsp_trailing_bits
        let escaped = insert_emulation_prevention(&rbsp);
        let mut nal = Vec::with_capacity(2 + escaped.len());
        nal.push((nal_type & 0x3f) << 1);
        nal.push(0x01);
        nal.extend_from_slice(&escaped);
        nal
    }

    fn wrap_length_prefixed(len_size: usize, nals: &[&[u8]]) -> Vec<u8> {
        let mut out = Vec::new();
        for nal in nals {
            let len = nal.len() as u32;
            let be = len.to_be_bytes();
            out.extend_from_slice(&be[4 - len_size..]);
            out.extend_from_slice(nal);
        }
        out
    }

    #[test]
    fn hevc_extradata_interlaced_state_parses_hvcc_and_annexb_sps_ptl() {
        let vps_nal: &[u8] = &[32 << 1, 0x01, 0x0c, 0x01, 0xff, 0xff];
        let pps_nal: &[u8] = &[34 << 1, 0x01, 0xc0, 0xf3, 0xc0, 0x02];
        let sps_prog = build_hevc_sps_nal(true, false, false);
        let sps_prog_epb = build_hevc_sps_nal(true, false, true);
        let sps_inter = build_hevc_sps_nal(false, true, false);
        let sps_both = build_hevc_sps_nal(true, true, false);
        let sps_neither = build_hevc_sps_nal(false, false, false);

        let hvcc_prog = wrap_hvcc(&[(32, &[vps_nal]), (33, &[&sps_prog]), (34, &[pps_nal])], 4);
        assert_eq!(hevc_hvcc_nal_length_size(&hvcc_prog), Some(4));
        assert_eq!(hevc_extradata_interlaced_state(&hvcc_prog), Some(false));

        let hvcc_prog_epb = wrap_hvcc(&[(33, &[&sps_prog_epb])], 2);
        assert_eq!(hevc_hvcc_nal_length_size(&hvcc_prog_epb), Some(2));
        assert_eq!(hevc_extradata_interlaced_state(&hvcc_prog_epb), Some(false));

        let hvcc_inter = wrap_hvcc(&[(32, &[vps_nal]), (33, &[&sps_inter])], 4);
        assert_eq!(hevc_extradata_interlaced_state(&hvcc_inter), Some(true));

        // Ambiguous PTL flags (both true or both false) must return None so caller falls back to SW decode.
        assert_eq!(
            hevc_extradata_interlaced_state(&wrap_hvcc(&[(33, &[&sps_both])], 4)),
            None
        );
        assert_eq!(
            hevc_extradata_interlaced_state(&wrap_hvcc(&[(33, &[&sps_neither])], 4)),
            None
        );

        // Annex-B 4-byte and 3-byte start codes.
        let annexb_prog = wrap_annexb(&[0x00, 0x00, 0x00, 0x01], &[vps_nal, &sps_prog_epb, pps_nal]);
        assert_eq!(hevc_hvcc_nal_length_size(&annexb_prog), None);
        assert_eq!(hevc_extradata_interlaced_state(&annexb_prog), Some(false));

        let annexb_inter = wrap_annexb(&[0x00, 0x00, 0x01], &[&sps_inter]);
        assert_eq!(hevc_extradata_interlaced_state(&annexb_inter), Some(true));

        // Truncated / malformed inputs safely return None.
        let bad_cases: &[&[u8]] = &[
            &[],
            &[0x01; 10],
            &[0x01; 23],
            &wrap_hvcc(&[(32, &[vps_nal]), (34, &[pps_nal])], 4),
            &[0x00, 0x00, 0x00, 0x01, 33 << 1, 0x01, 0x00, 0x01],
        ];
        for case in bad_cases {
            assert_eq!(
                hevc_extradata_interlaced_state(case),
                None,
                "malformed HEVC extradata {:?} must return None",
                case
            );
        }
    }

    #[test]
    fn hevc_packet_hdr10_plus_sei_scanner_detects_t35_in_hvcc_and_annexb() {
        let idr_nal: &[u8] = &[19 << 1, 0x01, 0xaf, 0x08, 0x10, 0x20];
        // SMPTE ST 2094-40 HDR10+ T.35 payload (contains 0x00 0x00 0x01 sequence to exercise EPB).
        let hdr10_plus_payload: &[u8] = &[
            0xB5, 0x00, 0x3C, 0x00, 0x01, 0x04, 0x00, 0x40, 0x00, 0x00, 0x01, 0x80,
        ];
        // Non-HDR10+ ITU-T T.35 payload (ATSC CEA-608 closed captions "GA94").
        let cea608_payload: &[u8] = &[0xB5, 0x00, 0x31, 0x47, 0x41, 0x39, 0x34, 0x03];
        // Large mastering display SEI (>255 bytes to exercise 0xff size continuation).
        let big_dummy_sei = vec![0x42u8; 270];

        let prefix_hdr10p = build_hevc_sei_nal(
            39,
            &[(137, &big_dummy_sei), (4, cea608_payload), (4, hdr10_plus_payload)],
        );
        let suffix_hdr10p = build_hevc_sei_nal(40, &[(4, hdr10_plus_payload)]);
        let prefix_captions_only = build_hevc_sei_nal(39, &[(4, cea608_payload)]);

        // 4-byte length-prefixed MP4/MKV packets.
        let pkt_prefix = wrap_length_prefixed(4, &[&prefix_hdr10p, idr_nal]);
        assert!(hevc_packet_has_hdr10_plus_sei(&pkt_prefix, Some(4)));

        let pkt_suffix = wrap_length_prefixed(4, &[idr_nal, &suffix_hdr10p]);
        assert!(hevc_packet_has_hdr10_plus_sei(&pkt_suffix, Some(4)));

        let pkt_no_hdr10p = wrap_length_prefixed(4, &[&prefix_captions_only, idr_nal]);
        assert!(!hevc_packet_has_hdr10_plus_sei(&pkt_no_hdr10p, Some(4)));

        // Annex-B start-code framed packets (both explicit None and fallback from Some(4)).
        let pkt_annexb = wrap_annexb(&[0x00, 0x00, 0x00, 0x01], &[&prefix_hdr10p, idr_nal]);
        assert!(hevc_packet_has_hdr10_plus_sei(&pkt_annexb, None));
        assert!(hevc_packet_has_hdr10_plus_sei(&pkt_annexb, Some(4)));

        let pkt_annexb_none = wrap_annexb(&[0x00, 0x00, 0x01], &[&prefix_captions_only, idr_nal]);
        assert!(!hevc_packet_has_hdr10_plus_sei(&pkt_annexb_none, None));

        // Malformed / truncated packets safely return false.
        assert!(!hevc_packet_has_hdr10_plus_sei(&[], Some(4)));
        assert!(!hevc_packet_has_hdr10_plus_sei(&[0x00, 0x00, 0x00, 0x99, 39 << 1, 0x01], Some(4)));
        assert!(!hevc_sei_nal_has_hdr10_plus(&[0x04, 0x50, 0xB5, 0x00, 0x3C]));
    }

    #[test]
    fn parse_video_codec_box_facts_covers_avcc_hvcc_av1c_and_vpcc() {
        // 1. H.264 High profile progressive SPS inside avcC
        let high_sps = build_high_profile_sps_nal(true, false, false);
        let avcc = wrap_avcc(&[&high_sps]);
        let h264 = parse_video_codec_box_facts("h264", &avcc, 8).expect("parse avcC");
        assert_eq!(h264.profile, "High");
        assert_eq!(h264.codec_level, 40);
        assert_eq!(h264.bit_depth, 8);
        assert_eq!(h264.chroma, "4:2:0");
        assert_eq!(h264.sps_interlaced, Some(false));

        // 2. HEVC Main 10 L5.1 progressive inside hvcC
        let hevc_sps = build_hevc_sps_nal(true, false, false);
        let mut hvcc = wrap_hvcc(&[(33, &[&hevc_sps])], 4);
        hvcc[1] = 2; // Main 10
        hvcc[12] = 153; // Level 5.1
        hvcc[16] = 0xfc | 1; // 4:2:0
        hvcc[17] = 0xf8 | 2; // 10-bit
        let hevc = parse_video_codec_box_facts("hevc", &hvcc, 8).expect("parse hvcC");
        assert_eq!(hevc.profile, "Main 10");
        assert_eq!(hevc.codec_level, 153);
        assert_eq!(hevc.bit_depth, 10);
        assert_eq!(hevc.chroma, "4:2:0");
        assert_eq!(hevc.sps_interlaced, Some(false));
        assert_eq!(hevc.hevc_nal_len_size, Some(4));

        // 3. AV1 Main 10-bit 4:2:0 inside av1C
        let av1c = [0x81, 0x0d, 0x4c, 0x00]; // profile=0 (Main), level=13, high_bd=1, sub_x=1, sub_y=1
        let av1 = parse_video_codec_box_facts("av1", &av1c, 8).expect("parse av1C");
        assert_eq!(av1.profile, "Main");
        assert_eq!(av1.codec_level, 13);
        assert_eq!(av1.bit_depth, 10);
        assert_eq!(av1.chroma, "4:2:0");
        assert_eq!(av1.sps_interlaced, Some(false));

        // 4. VP9 MP4 FullBox v1 vpcC (Profile 2, L4.0, 10-bit, 4:2:0, BT.2020 PQ)
        let vpcc = [1, 0, 0, 0, 2, 40, (10 << 4), 9, 16, 9, 0, 0];
        let vp9_mp4 = parse_video_codec_box_facts("vp9", &vpcc, 8).expect("parse MP4 vpcC");
        assert_eq!(vp9_mp4.profile, "Profile 2");
        assert_eq!(vp9_mp4.codec_level, 40);
        assert_eq!(vp9_mp4.bit_depth, 10);
        assert_eq!(vp9_mp4.chroma, "4:2:0");
        assert_eq!(
            vp9_mp4.sps_color_info.map(|c| (c.transfer, c.matrix)),
            Some((16, 9))
        );

        // 5. VP9 WebM TLV CodecPrivate
        let vp9_tlv = [1, 1, 0, 2, 1, 31, 3, 1, 8, 4, 1, 1];
        let vp9_mkv = parse_video_codec_box_facts("vp9", &vp9_tlv, 8).expect("parse MKV VP9 TLV");
        assert_eq!(vp9_mkv.profile, "Profile 0");
        assert_eq!(vp9_mkv.codec_level, 31);
        assert_eq!(vp9_mkv.bit_depth, 8);
        assert_eq!(vp9_mkv.chroma, "4:2:0");

        // 6. Color & channel layout helpers
        assert_eq!(iso_matrix_to_name(1), "bt709");
        assert_eq!(iso_matrix_to_name(9), "bt2020nc");
        assert_eq!(iso_transfer_to_name(16), "smpte2084");
        assert_eq!(iso_transfer_to_name(18), "arib-std-b67");
        assert_eq!(default_channel_layout(2), "stereo");
        assert_eq!(default_channel_layout(6), "5.1");
        assert_eq!(default_channel_layout(8), "7.1");
    }

    #[test]
    fn end_to_end_fast_rust_probe_matches_ffmpeg_parity_and_handles_fonts() {
        let enc_out = match std::process::Command::new("ffmpeg")
            .args(["-hide_banner", "-encoders"])
            .output()
        {
            Ok(o) if o.status.success() => String::from_utf8_lossy(&o.stdout).into_owned(),
            _ => return,
        };
        let vcodec_args: Vec<&str> = if enc_out.contains(" libx264 ") {
            vec!["-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-pix_fmt", "yuv420p"]
        } else if enc_out.contains(" libsvtav1 ") {
            vec!["-c:v", "libsvtav1", "-preset", "12", "-g", "24", "-pix_fmt", "yuv420p"]
        } else {
            return;
        };

        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("goby-probe-fast-{}-{}", std::process::id(), nanos));
        std::fs::create_dir_all(&dir).unwrap();

        let meta_path = dir.join("chapters.txt");
        let srt_path = dir.join("subs.srt");
        let ass_path = dir.join("subs.ass");
        let font_path = dir.join("Font.ttf");
        let mkv_no_ass = dir.join("no_ass_font.mkv");
        let mkv_with_ass = dir.join("with_ass_font.mkv");
        let mp4_path = dir.join("clip.mp4");

        std::fs::write(
            &meta_path,
            ";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=3000\ntitle=Intro\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=3000\nEND=6000\ntitle=Main\n",
        )
        .unwrap();
        std::fs::write(&srt_path, "1\n00:00:00,500 --> 00:00:02,000\nHello SRT\n").unwrap();
        std::fs::write(
            &ass_path,
            "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize\nStyle: Default,Font,20\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.50,0:00:02.00,Default,,0,0,0,,Hello ASS\n",
        )
        .unwrap();
        let font_bytes = vec![0x3Cu8; 3 * 1024 * 1024];
        std::fs::write(&font_path, &font_bytes).unwrap();

        let mk_mkv = |sub_path: &std::path::Path, sub_codec: &str, dst: &std::path::Path| {
            let st = std::process::Command::new("ffmpeg")
                .args([
                    "-y", "-v", "error",
                    "-f", "lavfi", "-i", "testsrc=duration=6:size=320x180:rate=24",
                    "-f", "lavfi", "-i", "sine=frequency=440:duration=6:sample_rate=48000",
                    "-i",
                ])
                .arg(sub_path)
                .args(["-i"])
                .arg(&meta_path)
                .args(["-map_metadata", "3", "-map", "0:v:0", "-map", "1:a:0", "-map", "2:s:0"])
                .args(&vcodec_args)
                .args(["-c:a", "aac", "-c:s", sub_codec, "-attach"])
                .arg(&font_path)
                .args(["-metadata:s:t:0", "mimetype=font/ttf", "-metadata:s:t:0", "filename=Font.ttf"])
                .arg(dst)
                .status()
                .unwrap();
            assert!(st.success(), "ffmpeg MKV generation failed for {:?}", dst);
        };

        mk_mkv(&srt_path, "srt", &mkv_no_ass);
        mk_mkv(&ass_path, "ass", &mkv_with_ass);

        let st_mp4 = std::process::Command::new("ffmpeg")
            .args([
                "-y", "-v", "error",
                "-f", "lavfi", "-i", "testsrc=duration=6:size=320x180:rate=24",
                "-f", "lavfi", "-i", "sine=frequency=440:duration=6:sample_rate=48000",
                "-map", "0:v:0", "-map", "1:a:0",
            ])
            .args(&vcodec_args)
            .args(["-c:a", "aac", "-movflags", "+faststart"])
            .arg(&mp4_path)
            .status()
            .unwrap();
        assert!(st_mp4.success(), "ffmpeg MP4 generation failed");

        let cancel = Arc::new(CancelState::new());

        // 1. Non-ASS MKV with 3 MiB font: Pure-Rust fast path succeeds, reports attachment_count=1,
        //    emits 0 bytes to out_file (never reads the 3 MiB font), and matches FFmpeg parity.
        {
            let spec = ProbeSpec {
                job_id: "fast-no-ass".into(),
                extract_attachments: true,
                ..Default::default()
            };
            let out_path = dir.join("no_ass_out.bin");
            let in_job = JobInput::File(File::open(&mkv_no_ass).unwrap());
            let mut out = JobOutput::File(File::create(&out_path).unwrap());
            let (fast_res, fast_val) = try_run_probe_fast_rust(
                &spec,
                Some(&in_job),
                Some(&mut out),
                &cancel,
            )
            .expect("expected Pure-Rust fast probe for non-ASS MKV");
            assert!(fast_res.ok, "fast probe failed: {:?}", fast_res.message);
            let fast_pr: ProbeResult = serde_json::from_value(fast_val.unwrap()).unwrap();
            assert_eq!(std::fs::read(&out_path).unwrap().len(), 0, "non-ASS MKV must emit 0 attachment bytes");
            assert_eq!(fast_pr.container, "mkv");
            assert_eq!(fast_pr.attachment_count, 1);
            assert_eq!(fast_pr.chapters.len(), 2);
            assert_eq!(fast_pr.streams.len(), 3);

            // Force FFmpeg probe via scan_reorder_depth=true and verify field parity.
            let ff_spec = ProbeSpec {
                job_id: "ff-no-ass".into(),
                scan_reorder_depth: true,
                ..Default::default()
            };
            let (ff_res, ff_val) = run_probe(
                &ff_spec,
                Some(JobInput::File(File::open(&mkv_no_ass).unwrap())),
                None,
                &cancel,
            );
            assert!(ff_res.ok);
            let ff_pr: ProbeResult = serde_json::from_value(ff_val.unwrap()).unwrap();
            assert_eq!(fast_pr.container, ff_pr.container);
            assert_eq!(fast_pr.attachment_count, ff_pr.attachment_count);
            assert_eq!(fast_pr.chapters, ff_pr.chapters);
            assert_eq!(fast_pr.streams.len(), ff_pr.streams.len());
            for (a, b) in fast_pr.streams.iter().zip(ff_pr.streams.iter()) {
                assert_eq!((a.stream_index, &a.kind, &a.codec, a.width, a.height, a.bit_depth, &a.chroma, a.channels, a.sample_rate),
                           (b.stream_index, &b.kind, &b.codec, b.width, b.height, b.bit_depth, &b.chroma, b.channels, b.sample_rate));
                assert_eq!(a.profile, b.profile);
                assert_eq!(a.interlaced, b.interlaced);
                assert!((a.frame_rate - b.frame_rate).abs() < 0.2, "fps mismatch: {} vs {}", a.frame_rate, b.frame_rate);
            }
        }

        // 2. ASS MKV with 3 MiB font: Pure-Rust fast path streams the exact 3 MiB font inline.
        {
            let spec = ProbeSpec {
                job_id: "fast-with-ass".into(),
                extract_attachments: true,
                ..Default::default()
            };
            let out_path = dir.join("with_ass_out.bin");
            let in_job = JobInput::File(File::open(&mkv_with_ass).unwrap());
            let mut out = JobOutput::File(File::create(&out_path).unwrap());
            let (fast_res, fast_val) = try_run_probe_fast_rust(
                &spec,
                Some(&in_job),
                Some(&mut out),
                &cancel,
            )
            .expect("expected Pure-Rust fast probe for ASS MKV");
            assert!(fast_res.ok);
            let fast_pr: ProbeResult = serde_json::from_value(fast_val.unwrap()).unwrap();
            assert_eq!(fast_pr.attachment_count, 1);
            let raw_att = std::fs::read(&out_path).unwrap();
            assert_eq!(raw_att[0], 2);
            let stream_idx = i32::from_be_bytes([raw_att[1], raw_att[2], raw_att[3], raw_att[4]]);
            assert_eq!(stream_idx, 3);
            let name_len = u16::from_be_bytes([raw_att[5], raw_att[6]]) as usize;
            assert_eq!(&raw_att[7..7 + name_len], b"Font.ttf");
            let mime_off = 7 + name_len;
            let mime_len = u16::from_be_bytes([raw_att[mime_off], raw_att[mime_off + 1]]) as usize;
            assert_eq!(&raw_att[mime_off + 2..mime_off + 2 + mime_len], b"font/ttf");
            let data_off = mime_off + 2 + mime_len;
            let data_len = u32::from_be_bytes([
                raw_att[data_off],
                raw_att[data_off + 1],
                raw_att[data_off + 2],
                raw_att[data_off + 3],
            ]) as usize;
            assert_eq!(data_len, font_bytes.len());
            assert_eq!(&raw_att[data_off + 4..data_off + 4 + data_len], font_bytes.as_slice());
        }

        // 3. Faststart MP4: Pure-Rust fast path succeeds and matches FFmpeg parity.
        {
            let spec = ProbeSpec {
                job_id: "fast-mp4".into(),
                ..Default::default()
            };
            let in_job = JobInput::File(File::open(&mp4_path).unwrap());
            let (fast_res, fast_val) = try_run_probe_fast_rust(
                &spec,
                Some(&in_job),
                None,
                &cancel,
            )
            .expect("expected Pure-Rust fast probe for MP4");
            assert!(fast_res.ok);
            let fast_pr: ProbeResult = serde_json::from_value(fast_val.unwrap()).unwrap();

            let ff_spec = ProbeSpec {
                job_id: "ff-mp4".into(),
                scan_reorder_depth: true,
                ..Default::default()
            };
            let (ff_res, ff_val) = run_probe(
                &ff_spec,
                Some(JobInput::File(File::open(&mp4_path).unwrap())),
                None,
                &cancel,
            );
            assert!(ff_res.ok);
            let ff_pr: ProbeResult = serde_json::from_value(ff_val.unwrap()).unwrap();
            assert_eq!(fast_pr.container, ff_pr.container);
            assert_eq!(fast_pr.streams.len(), ff_pr.streams.len());
            for (a, b) in fast_pr.streams.iter().zip(ff_pr.streams.iter()) {
                assert_eq!((a.stream_index, &a.kind, &a.codec, a.width, a.height, a.bit_depth, &a.chroma, a.channels, a.sample_rate),
                           (b.stream_index, &b.kind, &b.codec, b.width, b.height, b.bit_depth, &b.chroma, b.channels, b.sample_rate));
                assert_eq!(a.profile, b.profile);
                assert!((a.frame_rate - b.frame_rate).abs() < 0.2);
            }
        }

        // 4. Remote LoopbackRangeSource (S3/WebDAV proxy simulation):
        //    non-ASS MKV skips the 3 MiB font completely (< 256 KiB read),
        //    ASS MKV extracts the exact 3 MiB font inline, and MP4 reads headers only.
        {
            use std::io::{BufRead, BufReader, Read, Write};
            use std::net::TcpListener;
            use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};

            let serve_file = |path: &std::path::Path| -> (String, Arc<AtomicU64>, Arc<AtomicU64>, Arc<AtomicBool>, std::thread::JoinHandle<()>) {
                let bytes = Arc::new(std::fs::read(path).unwrap());
                let listener = TcpListener::bind("127.0.0.1:0").unwrap();
                let addr = listener.local_addr().unwrap();
                listener.set_nonblocking(true).unwrap();
                let total_read = Arc::new(AtomicU64::new(0));
                let range_gets = Arc::new(AtomicU64::new(0));
                let stop = Arc::new(AtomicBool::new(false));

                let b_srv = Arc::clone(&bytes);
                let r_srv = Arc::clone(&total_read);
                let g_srv = Arc::clone(&range_gets);
                let s_srv = Arc::clone(&stop);

                let handle = std::thread::spawn(move || {
                    while !s_srv.load(Ordering::Relaxed) {
                        let Ok((stream, _)) = listener.accept() else {
                            std::thread::sleep(std::time::Duration::from_millis(2));
                            continue;
                        };
                        let _ = stream.set_nonblocking(false);
                        let _ = stream.set_read_timeout(Some(std::time::Duration::from_secs(2)));
                        let mut reader = BufReader::new(stream);
                        loop {
                            let mut line = String::new();
                            if reader.read_line(&mut line).unwrap_or(0) == 0 {
                                break;
                            }
                            let mut parts = line.split_ascii_whitespace();
                            let method = parts.next().unwrap_or("").to_string();
                            let mut range_hdr = String::new();
                            loop {
                                let mut h = String::new();
                                if reader.read_line(&mut h).unwrap_or(0) == 0 {
                                    break;
                                }
                                let trimmed = h.trim();
                                if trimmed.is_empty() {
                                    break;
                                }
                                if let Some((k, v)) = trimmed.split_once(':') {
                                    if k.trim().eq_ignore_ascii_case("range") {
                                        range_hdr = v.trim().to_string();
                                    }
                                }
                            }
                            let w = reader.get_mut();
                            if method == "HEAD" {
                                let resp = format!(
                                    "HTTP/1.1 200 OK\r\nAccept-Ranges: bytes\r\nContent-Length: {}\r\nConnection: keep-alive\r\n\r\n",
                                    b_srv.len()
                                );
                                if w.write_all(resp.as_bytes()).is_err() {
                                    break;
                                }
                            } else if method == "GET" && range_hdr.starts_with("bytes=") {
                                let spec = &range_hdr[6..];
                                let (s_str, e_str) = spec.split_once('-').unwrap();
                                let start: usize = s_str.parse().unwrap();
                                let end: usize = e_str.parse::<usize>().unwrap().min(b_srv.len().saturating_sub(1));
                                let slice = &b_srv[start..=end];
                                g_srv.fetch_add(1, Ordering::Relaxed);
                                r_srv.fetch_add(slice.len() as u64, Ordering::Relaxed);
                                let resp = format!(
                                    "HTTP/1.1 206 Partial Content\r\nAccept-Ranges: bytes\r\nContent-Range: bytes {}-{}/{}\r\nContent-Length: {}\r\nConnection: keep-alive\r\n\r\n",
                                    start, end, b_srv.len(), slice.len()
                                );
                                if w.write_all(resp.as_bytes()).is_err() || w.write_all(slice).is_err() {
                                    break;
                                }
                            } else {
                                let _ = w.write_all(b"HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");
                                break;
                            }
                        }
                    }
                });
                (format!("http://{}/range/testnonce", addr), total_read, range_gets, stop, handle)
            };

            // 4a. Remote non-ASS MKV with 3 MiB font
            {
                let (url, total_read, range_gets, stop, handle) = serve_file(&mkv_no_ass);
                let out_path = dir.join("remote_no_ass_out.bin");
                let mut out = JobOutput::File(File::create(&out_path).unwrap());
                let spec = ProbeSpec {
                    job_id: "remote-fast-no-ass".into(),
                    input_url: url,
                    extract_attachments: true,
                    ..Default::default()
                };
                let (fast_res, fast_val) = try_run_probe_fast_rust(&spec, None, Some(&mut out), &cancel)
                    .expect("expected Pure-Rust remote fast probe for non-ASS MKV");
                stop.store(true, Ordering::Relaxed);
                let _ = handle.join();
                assert!(fast_res.ok, "remote non-ASS probe failed: {:?}", fast_res.message);
                let fast_pr: ProbeResult = serde_json::from_value(fast_val.unwrap()).unwrap();
                assert_eq!(fast_pr.container, "mkv");
                assert_eq!(fast_pr.attachment_count, 1);
                assert_eq!(std::fs::read(&out_path).unwrap().len(), 0);
                let read_b = total_read.load(Ordering::Relaxed);
                assert!(
                    read_b < 256 * 1024,
                    "remote non-ASS MKV probe read {} bytes ({} GETs), expected < 256 KiB (must skip 3 MiB font)",
                    read_b,
                    range_gets.load(Ordering::Relaxed)
                );
            }

            // 4b. Remote ASS MKV with 3 MiB font: extracts exact 3 MiB font inline
            {
                let (url, _total_read, _range_gets, stop, handle) = serve_file(&mkv_with_ass);
                let out_path = dir.join("remote_with_ass_out.bin");
                let mut out = JobOutput::File(File::create(&out_path).unwrap());
                let spec = ProbeSpec {
                    job_id: "remote-fast-with-ass".into(),
                    input_url: url,
                    extract_attachments: true,
                    ..Default::default()
                };
                let (fast_res, fast_val) = try_run_probe_fast_rust(&spec, None, Some(&mut out), &cancel)
                    .expect("expected Pure-Rust remote fast probe for ASS MKV");
                stop.store(true, Ordering::Relaxed);
                let _ = handle.join();
                assert!(fast_res.ok);
                let fast_pr: ProbeResult = serde_json::from_value(fast_val.unwrap()).unwrap();
                assert_eq!(fast_pr.attachment_count, 1);
                let mut raw_att = Vec::new();
                File::open(&out_path).unwrap().read_to_end(&mut raw_att).unwrap();
                assert!(raw_att.len() > font_bytes.len());
            }

            // 4c. Remote MP4
            {
                let (url, total_read, _range_gets, stop, handle) = serve_file(&mp4_path);
                let spec = ProbeSpec {
                    job_id: "remote-fast-mp4".into(),
                    input_url: url,
                    ..Default::default()
                };
                let (fast_res, fast_val) = try_run_probe_fast_rust(&spec, None, None, &cancel)
                    .expect("expected Pure-Rust remote fast probe for MP4");
                stop.store(true, Ordering::Relaxed);
                let _ = handle.join();
                assert!(fast_res.ok);
                let fast_pr: ProbeResult = serde_json::from_value(fast_val.unwrap()).unwrap();
                assert_eq!(fast_pr.container, "mp4");
                assert!(total_read.load(Ordering::Relaxed) <= 128 * 1024);
            }

            // 4d. Head-only 64 KiB slab probe (D2-B) succeeds with zero FD open when
            //     headers fit in 64 KiB and rejects cleanly with `need_full_input` when
            //     any read would cross past the head buffer.
            {
                let mut head_bytes = vec![0u8; 64 * 1024];
                let mut f = File::open(&mp4_path).unwrap();
                let full_len = f.metadata().unwrap().len();
                let n = f.read(&mut head_bytes).unwrap();
                head_bytes.truncate(n);

                let src = HeadOnlyPread::new(&head_bytes, full_len);
                let head_spec = ProbeSpec {
                    job_id: "head-only-mp4".into(),
                    head_only: true,
                    known_file_size: full_len as i64,
                    ..Default::default()
                };
                let (res, val) = try_probe_from_pread(&src, full_len, &head_spec, None, &cancel)
                    .expect("expected head-only fast-start MP4 probe hit");
                assert!(res.ok && !src.was_truncated());
                let pr: ProbeResult = serde_json::from_value(val.unwrap()).unwrap();
                assert_eq!(pr.container, "mp4");

                // Truncated 128-byte buffer must trip `was_truncated()` instead of returning partial facts.
                let tiny_src = HeadOnlyPread::new(&head_bytes[..128.min(head_bytes.len())], full_len);
                let tiny_res = try_probe_from_pread(&tiny_src, full_len, &head_spec, None, &cancel);
                assert!(tiny_res.is_none() || tiny_src.was_truncated());
            }

            // 4e. Remote pure-Rust analyze_video (D3-A) over LoopbackRangeSource for MKV & MP4.
            {
                for (label, path) in [("mkv", &mkv_no_ass), ("mp4", &mp4_path)] {
                    let (url, _total_read, _range_gets, stop, handle) = serve_file(path);
                    let bif_out_path = dir.join(format!("remote-{}.bif", label));
                    let mut out = JobOutput::File(File::create(&bif_out_path).unwrap());
                    let an_spec = crate::analyze_video::AnalyzeVideoSpec {
                        job_id: format!("remote-analyze-{}", label),
                        input_url: url,
                        generate_bif: true,
                        interval_ms: 1000,
                        width: 160,
                        max_frames: 4,
                        detect_markers: false,
                        ..Default::default()
                    };
                    let (an_res, an_val) = crate::analyze_video::run_analyze_video(
                        &an_spec,
                        None,
                        Some(&mut out),
                        &cancel,
                    );
                    stop.store(true, Ordering::Relaxed);
                    let _ = handle.join();
                    assert!(
                        an_res.ok,
                        "remote analyze_video {} failed: {:?}",
                        label, an_res.message
                    );
                    let an_out: crate::analyze_video::AnalyzeVideoOutput =
                        serde_json::from_value(an_val.unwrap()).unwrap();
                    assert!(an_out.bif_frames > 0, "expected BIF frames for remote {}", label);
                }
            }

            // 4f. Remote pure-Rust header-only extract_subs font extraction (D3-A).
            {
                let (url, total_read, range_gets, stop, handle) = serve_file(&mkv_with_ass);
                let out_path = dir.join("remote-extract-fonts.bin");
                let mut out = JobOutput::File(File::create(&out_path).unwrap());
                let es_spec = crate::extract_subs::ExtractSubsSpec {
                    job_id: "remote-fonts".into(),
                    input_url: url,
                    extract_attachments: true,
                    ..Default::default()
                };
                let es_res =
                    crate::extract_subs::run_extract_subs(&es_spec, None, &mut out, &cancel);
                stop.store(true, Ordering::Relaxed);
                let _ = handle.join();
                assert!(es_res.ok, "remote header-only font extract failed: {:?}", es_res.message);
                let mut raw = Vec::new();
                File::open(&out_path).unwrap().read_to_end(&mut raw).unwrap();
                assert!(raw.len() > font_bytes.len(), "expected extracted font bytes");
                let read_b = total_read.load(Ordering::Relaxed);
                let gets = range_gets.load(Ordering::Relaxed);
                assert!(
                    read_b <= font_bytes.len() as u64 + 256 * 1024 && gets <= 4,
                    "header-only remote font extract read {} bytes in {} GETs (font={} B)",
                    read_b,
                    gets,
                    font_bytes.len()
                );
            }
        }

        // 5. MP4 with ALAC secondary audio + embedded JPEG cover-art track (D1-A):
        //    pure-Rust probe must handle ALAC + cover-art without falling back to FFmpeg.
        if enc_out.contains(" alac ") {
            let alac_mp4 = dir.join("alac_with_cover.mp4");
            let cover_jpg = dir.join("cover.jpg");
            let jpg_ok = std::process::Command::new("ffmpeg")
                .args([
                    "-y",
                    "-f",
                    "lavfi",
                    "-i",
                    "color=c=blue:s=64x64:d=0.1",
                    "-frames:v",
                    "1",
                    cover_jpg.to_str().unwrap(),
                ])
                .output()
                .map(|o| o.status.success())
                .unwrap_or(false);
            assert!(jpg_ok, "failed to generate cover.jpg test fixture");
            let vcodec_name = if enc_out.contains(" libx264 ") {
                "libx264"
            } else {
                "libsvtav1"
            };
            let alac_out = std::process::Command::new("ffmpeg")
                .args([
                    "-y",
                    "-f",
                    "lavfi",
                    "-i",
                    "testsrc2=size=320x180:rate=24:duration=1",
                    "-f",
                    "lavfi",
                    "-i",
                    "sine=frequency=440:sample_rate=48000:duration=1",
                    "-i",
                    cover_jpg.to_str().unwrap(),
                    "-map",
                    "0:v:0",
                    "-map",
                    "1:a:0",
                    "-map",
                    "2:v:0",
                    "-c:v:0",
                    vcodec_name,
                    "-pix_fmt",
                    "yuv420p",
                    "-c:a:0",
                    "alac",
                    "-c:v:1",
                    "copy",
                    "-disposition:v:1",
                    "attached_pic",
                    "-movflags",
                    "+faststart",
                    alac_mp4.to_str().unwrap(),
                ])
                .output()
                .expect("run ffmpeg for alac+cover mp4");
            assert!(
                alac_out.status.success(),
                "ffmpeg alac+cover failed: {}",
                String::from_utf8_lossy(&alac_out.stderr)
            );
            let fast_spec = ProbeSpec {
                job_id: "fast-alac-cover".into(),
                ..Default::default()
            };
            let f_fast = JobInput::File(File::open(&alac_mp4).unwrap());
            let (fast_res, fast_val) =
                try_run_probe_fast_rust(&fast_spec, Some(&f_fast), None, &cancel)
                    .expect("expected pure-Rust fast probe for MP4 with ALAC + cover art");
            assert!(fast_res.ok);
            let fast_pr: ProbeResult = serde_json::from_value(fast_val.unwrap()).unwrap();
            let a = fast_pr
                .streams
                .iter()
                .find(|s| s.kind == "audio")
                .expect("audio stream");
            assert_eq!(a.codec, "alac");
            assert_eq!(a.sample_rate, 48_000);
            // Cover art must be ignored just like FFmpeg's ATTACHED_PIC discard.
            assert_eq!(
                fast_pr.streams.iter().filter(|s| s.kind == "video").count(),
                1,
                "cover-art attached_pic track must not be emitted as a video stream"
            );
        }

        // 6. 10-bit HEVC with SPS VUI PQ HDR color (when libx265 is installed)
        let hevc10_mp4 = dir.join("hevc10_vui_hdr.mp4");
        let hevc_status = std::process::Command::new("ffmpeg")
            .args([
                "-y",
                "-f",
                "lavfi",
                "-i",
                "testsrc2=size=320x180:rate=24:duration=1",
                "-c:v",
                "libx265",
                "-pix_fmt",
                "yuv420p10le",
                "-x265-params",
                "log-level=error:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc",
                "-movflags",
                "+faststart",
                hevc10_mp4.to_str().unwrap(),
            ])
            .output();
        if let Ok(out) = hevc_status {
            if out.status.success() {
                let fast_spec = ProbeSpec {
                    job_id: "fast-hevc10".into(),
                    ..Default::default()
                };
                let f_fast = JobInput::File(File::open(&hevc10_mp4).unwrap());
                let (fast_res, fast_val) =
                    try_run_probe_fast_rust(&fast_spec, Some(&f_fast), None, &cancel)
                        .expect("expected pure-Rust fast probe for 10-bit HEVC VUI HDR");
                assert!(fast_res.ok);
                let fast_pr: ProbeResult = serde_json::from_value(fast_val.unwrap()).unwrap();
                let v = fast_pr
                    .streams
                    .iter()
                    .find(|s| s.kind == "video")
                    .expect("video stream");
                assert_eq!(v.codec, "hevc");
                assert_eq!(v.bit_depth, 10);
                assert_eq!(v.color_space, "bt2020nc");
                assert_eq!(v.color_transfer, "smpte2084");
            }
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
