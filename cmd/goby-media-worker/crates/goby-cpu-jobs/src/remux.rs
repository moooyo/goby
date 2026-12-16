//! Canonical Rust Tier-1 CMAF remux, GBRA raw-audio, container index builder,
//! and embedded subtitle/PGS window extraction jobs for `goby-cpu-worker`.

use std::ffi::{c_char, c_int, CStr};
use std::fs::File;
use std::io::{self, IoSlice, Seek, SeekFrom, Write};
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use goby_helper_wire::{
    deserialize_null_default, parse_raw_spec, CancelState, JobInput, JobOutput, JobResult,
    WireError,
};
use goby_libav::{
    av_err_eof, av_err_string, av_nopts, ffi, rational, to_cstring, AvFormatInput, AvPacket,
    OpenInput,
};
use goby_mediaframe::{
    build_init_segment_with_fallback, Codec, SampleInput, StandaloneSegmentWriter, TrackConfig,
    VideoColorInfo, NOPTS,
};

use crate::probe::{
    is_attached_pic_disposition, normalize_codec_name, normalize_container,
    parse_av_dovi_conf_record,
};

/// Default target CMAF segment duration in milliseconds (matches Go `cmaf.DefaultSegmentDurationMS`).
pub const DEFAULT_GRID_MS: i64 = 4_000;

/// GBRA v1 wire format constants (must match `internal/kernel/cmaf/raw_audio.go`
/// and `web/player/wasm/goby_audio_wasm.c` byte-for-byte).
pub const GBRA_MAGIC: [u8; 4] = *b"GBRA";
pub const GBRA_VERSION: u8 = 1;
pub const GBRA_HEADER_SIZE: usize = 32;
pub const GBRA_CODEC_UNKNOWN: u8 = 0;
pub const GBRA_CODEC_AC3: u8 = 1;
pub const GBRA_CODEC_EAC3: u8 = 2;
pub const GBRA_CODEC_DTS: u8 = 3;
pub const GBRA_CODEC_TRUEHD: u8 = 4;
pub const GBRA_CODEC_MLP: u8 = 5;
pub const GBRA_CODEC_FLAC: u8 = 6;
pub const GBRA_CODEC_PCM: u8 = 7;

const MAX_GBRA_CODEC_CFG: usize = 1 << 20;
const MAX_GBRA_SAMPLES: usize = 250_000;
const MAX_GBRA_PACKET_BYTES: usize = 4 << 20;

const MAX_SUBTITLE_OUTPUT_BYTES: usize = 32 << 20;
const DEFAULT_CUE_DURATION_MS: i64 = 2_000;
const PGS_WINDOW_LOOKBACK_MS: i64 = 5_000;

// ---------------------------------------------------------------------------
// Wire Spec & Result types
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Deserialize)]
#[serde(default)]
pub struct BuildIndexSpec {
    #[serde(deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_mode: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    pub grid_ms: i64,
    pub video_stream_index: i32,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub audio_stream_indices: Vec<i32>,
}

impl Default for BuildIndexSpec {
    fn default() -> Self {
        Self {
            job_id: String::new(),
            input_mode: String::new(),
            input_url: String::new(),
            input_format: String::new(),
            grid_ms: DEFAULT_GRID_MS,
            video_stream_index: -1,
            audio_stream_indices: Vec::new(),
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct IndexColorInfo {
    pub colour_primaries: u16,
    pub transfer_characteristics: u16,
    pub matrix_coefficients: u16,
    pub full_range: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct IndexVideoTrack {
    pub stream_index: i32,
    pub codec: String,
    pub cmaf_muxable: bool,
    pub timescale: u32,
    pub duration_ticks: u64,
    pub width: u16,
    pub height: u16,
    pub bit_depth: u8,
    pub language: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pixel_aspect: Option<[u32; 2]>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub color_info: Option<IndexColorInfo>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sample_entry_type: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub mastering_display_b64: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub content_light_level_b64: String,
    pub dv_profile: i32,
    pub dv_bl_compat_id: i32,
    pub dv_el_present: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub dv_config_box_type: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub dv_config_b64: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub codec_config_b64: String,
    pub default_sample_duration: u32,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct IndexAudioTrack {
    pub stream_index: i32,
    pub codec: String,
    pub codec_id: String,
    pub cmaf_muxable: bool,
    pub raw_audio_codec_id: u8,
    pub timescale: u32,
    pub sample_rate: u32,
    pub channels: u16,
    pub sample_size: u16,
    pub language: String,
    pub title: String,
    pub is_default: bool,
    pub is_forced: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub codec_config_b64: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct IndexSubtitleTrack {
    pub stream_index: i32,
    pub codec: String,
    pub is_text: bool,
    pub language: String,
    pub title: String,
    pub is_default: bool,
    pub is_forced: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub codec_private_b64: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct IndexKeyframe {
    pub sample_index: i32,
    pub pts: i64,
    pub dts: i64,
    pub time_ms: i64,
    pub offset: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct IndexSegmentSpec {
    pub index: i32,
    pub start_ms: i64,
    pub end_ms: i64,
    pub keyframe_time_ms: i64,
    pub start_sample: i32,
    pub end_sample: i32,
    pub byte_offset: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct BuildIndexResult {
    pub container: String,
    pub duration_ms: i64,
    pub origin_ms: i64,
    pub grid_ms: i64,
    pub video_stream_index: i32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub video_track: Option<IndexVideoTrack>,
    pub audio_tracks: Vec<IndexAudioTrack>,
    pub subtitle_tracks: Vec<IndexSubtitleTrack>,
    pub keyframes: Vec<IndexKeyframe>,
    pub segments: Vec<IndexSegmentSpec>,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(default)]
pub struct RemuxInitSpec {
    #[serde(deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_mode: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    pub stream_index: i32,
    pub track_id: u32,
}

impl Default for RemuxInitSpec {
    fn default() -> Self {
        Self {
            job_id: String::new(),
            input_mode: String::new(),
            input_url: String::new(),
            input_format: String::new(),
            stream_index: -1,
            track_id: 1,
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct RemuxInitResult {
    pub bytes_written: u64,
    pub stream_index: i32,
    pub timescale: u32,
    pub codec: String,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(default)]
pub struct RemuxSegmentSpec {
    #[serde(deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_mode: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    pub stream_index: i32,
    pub track_id: u32,
    pub start_ms: i64,
    pub end_ms: i64,
    pub sequence_number: u32,
    pub is_last_segment: bool,
    pub arena_offset: u64,
    pub include_styp: Option<bool>,
}

impl Default for RemuxSegmentSpec {
    fn default() -> Self {
        Self {
            job_id: String::new(),
            input_mode: String::new(),
            input_url: String::new(),
            input_format: String::new(),
            stream_index: -1,
            track_id: 1,
            start_ms: 0,
            end_ms: 0,
            sequence_number: 1,
            is_last_segment: false,
            arena_offset: 0,
            include_styp: Some(true),
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct RemuxSegmentResult {
    pub bytes_written: u64,
    pub arena_offset: u64,
    pub fragment_count: u32,
    pub sample_count: u32,
    pub base_decode_time: u64,
    pub duration_ticks: u64,
    pub timescale: u32,
    pub next_sequence_number: u32,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(default)]
pub struct RemuxRawAudioSpec {
    #[serde(deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_mode: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    pub stream_index: i32,
    pub start_ms: i64,
    pub end_ms: i64,
    pub is_last_segment: bool,
    pub arena_offset: u64,
}

impl Default for RemuxRawAudioSpec {
    fn default() -> Self {
        Self {
            job_id: String::new(),
            input_mode: String::new(),
            input_url: String::new(),
            input_format: String::new(),
            stream_index: -1,
            start_ms: 0,
            end_ms: 0,
            is_last_segment: false,
            arena_offset: 0,
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct RemuxRawAudioResult {
    pub bytes_written: u64,
    pub arena_offset: u64,
    pub packet_count: u32,
    pub base_decode_time: u64,
    pub timescale: u32,
    pub codec_id: u8,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(default)]
pub struct ExtractTextSubsSpec {
    #[serde(deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_mode: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    pub stream_index: i32,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub output_format: String,
    pub start_ms: i64,
    pub end_ms: i64,
}

impl Default for ExtractTextSubsSpec {
    fn default() -> Self {
        Self {
            job_id: String::new(),
            input_mode: String::new(),
            input_url: String::new(),
            input_format: String::new(),
            stream_index: -1,
            output_format: String::new(),
            start_ms: 0,
            end_ms: 0,
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ExtractTextSubsResult {
    pub bytes_written: u64,
    pub format: String,
    pub cue_count: u32,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(default)]
pub struct ExtractPgsWindowSpec {
    #[serde(deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_mode: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    pub stream_index: i32,
    pub start_ms: i64,
    pub end_ms: i64,
    pub arena_offset: u64,
}

impl Default for ExtractPgsWindowSpec {
    fn default() -> Self {
        Self {
            job_id: String::new(),
            input_mode: String::new(),
            input_url: String::new(),
            input_format: String::new(),
            stream_index: -1,
            start_ms: 0,
            end_ms: 0,
            arena_offset: 0,
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ExtractPgsWindowResult {
    pub bytes_written: u64,
    pub arena_offset: u64,
    pub packet_count: u32,
}

// ---------------------------------------------------------------------------
// Spec parsers
// ---------------------------------------------------------------------------

pub fn parse_build_index_spec(spec: Option<&RawValue>) -> Result<BuildIndexSpec, WireError> {
    parse_raw_spec(spec, "build_index")
}

pub fn parse_remux_init_spec(spec: Option<&RawValue>) -> Result<RemuxInitSpec, WireError> {
    parse_raw_spec(spec, "remux_init")
}

pub fn parse_remux_segment_spec(spec: Option<&RawValue>) -> Result<RemuxSegmentSpec, WireError> {
    parse_raw_spec(spec, "remux_segment")
}

pub fn parse_remux_raw_audio_spec(spec: Option<&RawValue>) -> Result<RemuxRawAudioSpec, WireError> {
    parse_raw_spec(spec, "remux_raw_audio")
}

pub fn parse_extract_text_subs_spec(
    spec: Option<&RawValue>,
) -> Result<ExtractTextSubsSpec, WireError> {
    parse_raw_spec(spec, "extract_text_subs")
}

pub fn parse_extract_pgs_window_spec(
    spec: Option<&RawValue>,
) -> Result<ExtractPgsWindowSpec, WireError> {
    parse_raw_spec(spec, "extract_pgs_window")
}

// ---------------------------------------------------------------------------
// Output sink unifying zero-copy ArenaFile and JobOutput (Slab / Pipe)
// ---------------------------------------------------------------------------

enum OutputSink<'a> {
    Arena(File),
    Job(&'a mut JobOutput),
}

impl<'a> OutputSink<'a> {
    fn open(
        output: Option<&'a mut JobOutput>,
        arena_file: Option<File>,
        arena_offset: u64,
        op_name: &str,
    ) -> Result<(Self, u64), JobResult> {
        if let Some(mut af) = arena_file {
            if arena_offset > 0 {
                af.seek(SeekFrom::Start(arena_offset)).map_err(|e| {
                    JobResult::error(
                        "io_error",
                        false,
                        format!("{} seek arena_file to {} failed: {}", op_name, arena_offset, e),
                    )
                })?;
            }
            Ok((OutputSink::Arena(af), arena_offset))
        } else if let Some(jo) = output {
            Ok((OutputSink::Job(jo), 0))
        } else {
            Err(JobResult::error(
                "invalid_request",
                false,
                format!("{} job requires an attached 'arena' or 'out' fd", op_name),
            ))
        }
    }

    fn is_slab_overflow(&self, err: &io::Error) -> bool {
        matches!(self, OutputSink::Job(jo) if jo.slab_result().map(|(_, _, ov)| ov).unwrap_or(false))
            || (err.kind() == io::ErrorKind::WriteZero && err.to_string().contains("slab_overflow"))
    }
}

impl Write for OutputSink<'_> {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        match self {
            OutputSink::Arena(f) => f.write(buf),
            OutputSink::Job(j) => j.write(buf),
        }
    }

    fn write_vectored(&mut self, bufs: &[IoSlice<'_>]) -> io::Result<usize> {
        match self {
            OutputSink::Arena(f) => f.write_vectored(bufs),
            OutputSink::Job(j) => match j {
                JobOutput::File(f) => f.write_vectored(bufs),
                JobOutput::Slab(w) => {
                    for s in bufs {
                        if !s.is_empty() {
                            return w.write(s);
                        }
                    }
                    Ok(0)
                }
            },
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match self {
            OutputSink::Arena(f) => f.flush(),
            OutputSink::Job(j) => j.flush(),
        }
    }
}

fn map_write_err(sink: &OutputSink<'_>, err: io::Error, op: &str) -> JobResult {
    if sink.is_slab_overflow(&err) {
        return JobResult::error("slab_overflow", true, format!("{} output exceeded slab capacity", op));
    }
    JobResult::error("io_error", false, format!("{} write failed: {}", op, err))
}

// ---------------------------------------------------------------------------
// Shared libav / metadata helpers
// ---------------------------------------------------------------------------

/// Minimal zero-dependency RFC 4648 standard base64 encoder matching Go `encoding/json` `[]byte`.
pub fn encode_base64(input: &[u8]) -> String {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    if input.is_empty() {
        return String::new();
    }
    let mut out = String::with_capacity(input.len().div_ceil(3) * 4);
    let mut i = 0usize;
    while i < input.len() {
        let b0 = input[i] as u32;
        let b1 = if i + 1 < input.len() {
            input[i + 1] as u32
        } else {
            0
        };
        let b2 = if i + 2 < input.len() {
            input[i + 2] as u32
        } else {
            0
        };
        let triple = (b0 << 16) | (b1 << 8) | b2;
        out.push(TABLE[((triple >> 18) & 0x3F) as usize] as char);
        out.push(TABLE[((triple >> 12) & 0x3F) as usize] as char);
        if i + 1 < input.len() {
            out.push(TABLE[((triple >> 6) & 0x3F) as usize] as char);
        } else {
            out.push('=');
        }
        if i + 2 < input.len() {
            out.push(TABLE[(triple & 0x3F) as usize] as char);
        } else {
            out.push('=');
        }
        i += 3;
    }
    out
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

fn normalize_lang(raw: &str) -> String {
    let lower = raw.trim().to_ascii_lowercase();
    if lower.is_empty() || lower == "und" {
        String::new()
    } else {
        lower
    }
}

unsafe fn extradata_slice(par: *const ffi::AVCodecParameters) -> &'static [u8] {
    if par.is_null() || (*par).extradata.is_null() || (*par).extradata_size <= 0 {
        return &[];
    }
    std::slice::from_raw_parts((*par).extradata as *const u8, (*par).extradata_size as usize)
}

fn scale_av_rational_u16(r: ffi::AVRational, scale: u64) -> u16 {
    if r.den <= 0 || r.num <= 0 {
        return 0;
    }
    let num = (r.num as u128).saturating_mul(scale as u128);
    let den = r.den as u128;
    let rounded = (num + den / 2) / den;
    rounded.min(u16::MAX as u128) as u16
}

fn scale_av_rational_u32(r: ffi::AVRational, scale: u64) -> u32 {
    if r.den <= 0 || r.num <= 0 {
        return 0;
    }
    let num = (r.num as u128).saturating_mul(scale as u128);
    let den = r.den as u128;
    let rounded = (num + den / 2) / den;
    rounded.min(u32::MAX as u128) as u32
}

struct ExtractedHdrDv {
    mdcv: Option<[u8; 24]>,
    clli: Option<[u8; 4]>,
    dv_profile: i32,
    dv_bl_compat_id: i32,
    dv_el_present: bool,
    sample_entry_type: Option<[u8; 4]>,
    dv_config_box_type: Option<[u8; 4]>,
    dv_config: Option<Vec<u8>>,
}

/// Packs FFmpeg's unpacked `AVDOVIDecoderConfigurationRecord` bytes into the
/// canonical 24-byte ISO-BMFF `dvcC`/`dvvC`/`dvwC` box payload.
pub fn pack_dovi_config_box(raw_av_dovi: &[u8]) -> Option<Vec<u8>> {
    if raw_av_dovi.len() < 8 {
        return None;
    }
    let major = raw_av_dovi[0];
    let minor = raw_av_dovi[1];
    let profile = raw_av_dovi[2] & 0x7F;
    let level = raw_av_dovi[3] & 0x3F;
    let rpu = raw_av_dovi[4] & 0x01;
    let el = raw_av_dovi[5] & 0x01;
    let bl = raw_av_dovi[6] & 0x01;
    let bl_compat = raw_av_dovi[7] & 0x0F;

    let mut out = vec![0u8; 24];
    out[0] = major;
    out[1] = minor;
    out[2] = (profile << 1) | ((level >> 5) & 0x01);
    out[3] = ((level & 0x1F) << 3) | (rpu << 2) | (el << 1) | bl;
    out[4] = bl_compat << 4;
    Some(out)
}

unsafe fn extract_hdr_dv_metadata(
    par: *const ffi::AVCodecParameters,
    codec: Option<Codec>,
) -> ExtractedHdrDv {
    let mut res = ExtractedHdrDv {
        mdcv: None,
        clli: None,
        dv_profile: 0,
        dv_bl_compat_id: 0,
        dv_el_present: false,
        sample_entry_type: None,
        dv_config_box_type: None,
        dv_config: None,
    };
    if par.is_null() || (*par).coded_side_data.is_null() || (*par).nb_coded_side_data <= 0 {
        return res;
    }
    for i in 0..((*par).nb_coded_side_data as usize) {
        let sd = &*(*par).coded_side_data.add(i);
        if sd.data.is_null() || sd.size == 0 {
            continue;
        }
        let size = sd.size as usize;
        match sd.type_ {
            ffi::AV_PKT_DATA_MASTERING_DISPLAY_METADATA
                if size >= std::mem::size_of::<ffi::AVMasteringDisplayMetadata>() =>
            {
                let m = &*(sd.data as *const ffi::AVMasteringDisplayMetadata);
                if m.has_primaries != 0 && m.has_luminance != 0 {
                    let mut out = [0u8; 24];
                    // ISO-BMFF mdcv primaries order: G(1), B(2), R(0).
                    let mut off = 0usize;
                    for idx in [1usize, 2, 0] {
                        let x = scale_av_rational_u16(m.display_primaries[idx][0], 50_000);
                        let y = scale_av_rational_u16(m.display_primaries[idx][1], 50_000);
                        out[off..off + 2].copy_from_slice(&x.to_be_bytes());
                        out[off + 2..off + 4].copy_from_slice(&y.to_be_bytes());
                        off += 4;
                    }
                    let wx = scale_av_rational_u16(m.white_point[0], 50_000);
                    let wy = scale_av_rational_u16(m.white_point[1], 50_000);
                    out[12..14].copy_from_slice(&wx.to_be_bytes());
                    out[14..16].copy_from_slice(&wy.to_be_bytes());
                    let max_l = scale_av_rational_u32(m.max_luminance, 10_000);
                    let min_l = scale_av_rational_u32(m.min_luminance, 10_000);
                    out[16..20].copy_from_slice(&max_l.to_be_bytes());
                    out[20..24].copy_from_slice(&min_l.to_be_bytes());
                    res.mdcv = Some(out);
                }
            }
            ffi::AV_PKT_DATA_CONTENT_LIGHT_LEVEL
                if size >= std::mem::size_of::<ffi::AVContentLightMetadata>() =>
            {
                let c = &*(sd.data as *const ffi::AVContentLightMetadata);
                if c.MaxCLL > 0 || c.MaxFALL > 0 {
                    let mut out = [0u8; 4];
                    out[0..2].copy_from_slice(&(c.MaxCLL.min(u16::MAX as u32) as u16).to_be_bytes());
                    out[2..4]
                        .copy_from_slice(&(c.MaxFALL.min(u16::MAX as u32) as u16).to_be_bytes());
                    res.clli = Some(out);
                }
            }
            ffi::AV_PKT_DATA_DOVI_CONF => {
                let raw = std::slice::from_raw_parts(sd.data, size);
                let parsed = parse_av_dovi_conf_record(raw);
                res.dv_profile = parsed.dv_profile;
                res.dv_bl_compat_id = parsed.bl_compat_id;
                res.dv_el_present = parsed.el_present;
                if let Some(packed) = pack_dovi_config_box(raw) {
                    match codec {
                        Some(Codec::Hevc) => {
                            res.sample_entry_type = Some(*b"dvh1");
                            res.dv_config_box_type = Some(if parsed.dv_profile <= 7 {
                                *b"dvcC"
                            } else {
                                *b"dvvC"
                            });
                            res.dv_config = Some(packed);
                        }
                        Some(Codec::Av1) => {
                            res.sample_entry_type = Some(*b"dav1");
                            res.dv_config_box_type = Some(*b"dvwC");
                            res.dv_config = Some(packed);
                        }
                        _ => {}
                    }
                }
            }
            _ => {}
        }
    }
    res
}

/// Deterministic canonical CMAF timescale shared across `build_index`,
/// `remux_init`, and `remux_segment` so `moov.mdhd.timescale` always equals
/// `moof.tfdt`/`trun` ticks.
pub fn canonical_track_timescale(
    is_video: bool,
    codec: Option<Codec>,
    st_tb: ffi::AVRational,
    sample_rate: u32,
) -> u32 {
    if !is_video {
        if codec == Some(Codec::Opus) {
            return 48_000;
        }
        return if sample_rate > 0 { sample_rate } else { 48_000 };
    }
    if st_tb.num == 1 && st_tb.den >= 1_000 && st_tb.den <= 1_000_000 {
        st_tb.den as u32
    } else {
        90_000
    }
}

pub fn gbra_codec_id_from_av(codec_id: ffi::AVCodecID, normalized_codec: &str) -> u8 {
    match codec_id {
        ffi::AV_CODEC_ID_AC3 => GBRA_CODEC_AC3,
        ffi::AV_CODEC_ID_EAC3 => GBRA_CODEC_EAC3,
        ffi::AV_CODEC_ID_DTS => GBRA_CODEC_DTS,
        ffi::AV_CODEC_ID_TRUEHD => GBRA_CODEC_TRUEHD,
        ffi::AV_CODEC_ID_MLP => GBRA_CODEC_MLP,
        ffi::AV_CODEC_ID_FLAC => GBRA_CODEC_FLAC,
        _ => match normalized_codec {
            "ac3" => GBRA_CODEC_AC3,
            "eac3" => GBRA_CODEC_EAC3,
            "dts" => GBRA_CODEC_DTS,
            "truehd" => GBRA_CODEC_TRUEHD,
            "mlp" => GBRA_CODEC_MLP,
            "flac" => GBRA_CODEC_FLAC,
            "pcm" => GBRA_CODEC_PCM,
            _ => GBRA_CODEC_UNKNOWN,
        },
    }
}

fn is_text_subtitle_codec_id(id: ffi::AVCodecID) -> bool {
    matches!(
        id,
        ffi::AV_CODEC_ID_ASS
            | ffi::AV_CODEC_ID_SSA
            | ffi::AV_CODEC_ID_WEBVTT
            | ffi::AV_CODEC_ID_SUBRIP
            | ffi::AV_CODEC_ID_SRT
            | ffi::AV_CODEC_ID_TEXT
            | ffi::AV_CODEC_ID_MOV_TEXT
    )
}

unsafe fn extract_video_bit_depth(par: *const ffi::AVCodecParameters) -> u8 {
    if (*par).bits_per_raw_sample > 0 {
        return ((*par).bits_per_raw_sample as u32).min(16) as u8;
    }
    let pix_fmt = (*par).format as ffi::AVPixelFormat;
    if pix_fmt != ffi::AV_PIX_FMT_NONE {
        let desc = ffi::av_pix_fmt_desc_get(pix_fmt);
        if !desc.is_null() && (*desc).nb_components > 0 && (*desc).comp[0].depth > 0 {
            return (*desc).comp[0].depth.min(16) as u8;
        }
    }
    8
}

unsafe fn extract_color_info(par: *const ffi::AVCodecParameters) -> Option<VideoColorInfo> {
    let prim = (*par).color_primaries;
    let trc = (*par).color_trc;
    let spc = (*par).color_space;
    if prim == ffi::AVCOL_PRI_UNSPECIFIED
        && trc == ffi::AVCOL_TRC_UNSPECIFIED
        && spc == ffi::AVCOL_SPC_UNSPECIFIED
    {
        return None;
    }
    Some(VideoColorInfo {
        primaries: if prim == ffi::AVCOL_PRI_UNSPECIFIED {
            2
        } else {
            prim as u16
        },
        transfer: if trc == ffi::AVCOL_TRC_UNSPECIFIED {
            2
        } else {
            trc as u16
        },
        matrix: if spc == ffi::AVCOL_SPC_UNSPECIFIED {
            2
        } else {
            spc as u16
        },
        full_range: (*par).color_range == ffi::AVCOL_RANGE_JPEG,
    })
}

unsafe fn build_track_config_from_stream(
    st: *const ffi::AVStream,
    track_id: u32,
) -> Result<(TrackConfig, String), String> {
    if st.is_null() || (*st).codecpar.is_null() {
        return Err("stream or codecpar is null".to_string());
    }
    let par = (*st).codecpar;
    let raw_codec = cstr_to_string(ffi::avcodec_get_name((*par).codec_id));
    let norm_codec = normalize_codec_name(&raw_codec);
    let Some(codec) = Codec::from_name(&norm_codec) else {
        return Err(format!("codec '{}' is not CMAF-muxable", norm_codec));
    };

    let lang = normalize_lang(&dict_get_string((*st).metadata, "language"));
    let extra = extradata_slice(par).to_vec();

    if codec.is_video() {
        let width = u16::try_from((*par).width.max(0))
            .map_err(|_| "video width exceeds u16".to_string())?;
        let height = u16::try_from((*par).height.max(0))
            .map_err(|_| "video height exceeds u16".to_string())?;
        let timescale = canonical_track_timescale(true, Some(codec), (*st).time_base, 0);
        let mut tc = TrackConfig::video(codec, width, height, timescale);
        tc.track_id = if track_id == 0 { 1 } else { track_id };
        tc.language = lang;
        tc.bit_depth = extract_video_bit_depth(par);
        let sar = if (*st).sample_aspect_ratio.num > 0 && (*st).sample_aspect_ratio.den > 0 {
            (*st).sample_aspect_ratio
        } else {
            (*par).sample_aspect_ratio
        };
        if sar.num > 0 && sar.den > 0 {
            tc.pixel_aspect = Some((sar.num as u32, sar.den as u32));
        }
        tc.color_info = extract_color_info(par);
        let hdr = extract_hdr_dv_metadata(par, Some(codec));
        tc.mastering_display = hdr.mdcv;
        tc.content_light_level = hdr.clli;
        tc.sample_entry_type = hdr.sample_entry_type;
        tc.dv_config_box_type = hdr.dv_config_box_type;
        tc.dv_config = hdr.dv_config;
        tc.codec_config = extra;

        let fr = if (*st).avg_frame_rate.num > 0 && (*st).avg_frame_rate.den > 0 {
            (*st).avg_frame_rate
        } else {
            (*st).r_frame_rate
        };
        if fr.num > 0 && fr.den > 0 {
            let dur = ((timescale as u64) * (fr.den as u64)) / (fr.num as u64);
            if dur > 0 && dur <= u32::MAX as u64 {
                tc.default_sample_duration = dur as u32;
            }
        }
        Ok((tc, norm_codec))
    } else {
        let sr = (*par).sample_rate.max(0) as u32;
        let ch = (*par).ch_layout.nb_channels.max(0) as u16;
        let timescale = canonical_track_timescale(false, Some(codec), (*st).time_base, sr);
        let mut tc = TrackConfig::audio(codec, if sr > 0 { sr } else { timescale }, ch);
        tc.track_id = if track_id == 0 { 1 } else { track_id };
        tc.timescale = timescale;
        tc.language = lang;
        if (*par).bits_per_raw_sample > 0 {
            tc.sample_size = ((*par).bits_per_raw_sample as u32).min(32) as u16;
        }
        if (*par).bit_rate > 0 {
            let bps = ((*par).bit_rate as u64).min(u32::MAX as u64) as u32;
            tc.avg_bitrate = bps;
            tc.max_bitrate = bps;
        }
        if (*par).frame_size > 0 {
            tc.default_sample_duration = (*par).frame_size as u32;
        } else if codec == Codec::Aac {
            tc.default_sample_duration = 1024;
        } else if codec == Codec::Opus {
            tc.default_sample_duration = 960;
        }
        tc.codec_config = extra;
        Ok((tc, norm_codec))
    }
}

unsafe fn discard_all_except(fmt: *mut ffi::AVFormatContext, target_stream: i32) {
    if fmt.is_null() || (*fmt).streams.is_null() {
        return;
    }
    let nb = (*fmt).nb_streams as usize;
    for i in 0..nb {
        if i as i32 != target_stream {
            let st = *(*fmt).streams.add(i);
            if !st.is_null() {
                (*st).discard = ffi::AVDISCARD_ALL;
            }
        }
    }
}

unsafe fn find_stream_by_index(
    fmt: *mut ffi::AVFormatContext,
    idx: i32,
    fallback_type: ffi::AVMediaType,
) -> Option<(i32, *mut ffi::AVStream)> {
    if fmt.is_null() || (*fmt).streams.is_null() {
        return None;
    }
    let nb = (*fmt).nb_streams as usize;
    if idx >= 0 {
        if (idx as usize) < nb {
            let st = *(*fmt).streams.add(idx as usize);
            if !st.is_null() && !(*st).codecpar.is_null() {
                return Some((idx, st));
            }
        }
        return None;
    }
    for i in 0..nb {
        let st = *(*fmt).streams.add(i);
        if st.is_null() || (*st).codecpar.is_null() {
            continue;
        }
        if (*(*st).codecpar).codec_type == fallback_type {
            if fallback_type == ffi::AVMEDIA_TYPE_VIDEO
                && is_attached_pic_disposition((*st).disposition)
            {
                continue;
            }
            return Some((i as i32, st));
        }
    }
    None
}

/// Partitions keyframe timestamps into natural-GOP CMAF segments aligned to
/// `grid_ms` (matching Go `internal/kernel/cmaf/types.go:partitionSegments`).
pub fn partition_segments(
    keyframes: &[IndexKeyframe],
    origin_ms: i64,
    duration_ms: i64,
    total_samples: i32,
    grid_ms: i64,
) -> Vec<IndexSegmentSpec> {
    let target = if grid_ms > 0 {
        grid_ms
    } else {
        DEFAULT_GRID_MS
    };
    if keyframes.is_empty() {
        if duration_ms <= origin_ms {
            return Vec::new();
        }
        let mut segs = Vec::new();
        let mut t = origin_ms;
        let mut idx = 0i32;
        while t < duration_ms {
            let end = (t + target).min(duration_ms);
            segs.push(IndexSegmentSpec {
                index: idx,
                start_ms: t,
                end_ms: end,
                keyframe_time_ms: t,
                start_sample: 0,
                end_sample: 0,
                byte_offset: 0,
            });
            t = end;
            idx += 1;
        }
        return segs;
    }

    let mut segs = Vec::new();
    let mut i = 0usize;
    let mut seg_idx = 0i32;
    while i < keyframes.len() {
        let mut j = i + 1;
        while j < keyframes.len() && keyframes[j].time_ms - keyframes[i].time_ms < target {
            j += 1;
        }
        let start_ms = keyframes[i].time_ms;
        let (end_ms, end_sample) = if j < keyframes.len() {
            (keyframes[j].time_ms, keyframes[j].sample_index)
        } else {
            (duration_ms.max(start_ms), total_samples)
        };
        segs.push(IndexSegmentSpec {
            index: seg_idx,
            start_ms,
            end_ms,
            keyframe_time_ms: start_ms,
            start_sample: keyframes[i].sample_index,
            end_sample,
            byte_offset: keyframes[i].offset,
        });
        seg_idx += 1;
        i = j;
    }
    segs
}

// ---------------------------------------------------------------------------
// Job 1: build_index
// ---------------------------------------------------------------------------

pub fn run_build_index(
    spec: &BuildIndexSpec,
    in_source: Option<JobInput>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let mut input = match AvFormatInput::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };

    let fmt = input.as_mut_ptr();
    let nopts = av_nopts();
    let ms_tb = rational(1, 1000);
    let grid_ms = if spec.grid_ms > 0 {
        spec.grid_ms
    } else {
        DEFAULT_GRID_MS
    };

    let (container, mut duration_ms, video_idx, video_track, audio_tracks, subtitle_tracks) = unsafe {
        let raw_fmt = if !(*fmt).iformat.is_null() {
            cstr_to_string((*(*fmt).iformat).name)
        } else {
            String::new()
        };
        let container = normalize_container(&raw_fmt);
        let duration_ms = if (*fmt).duration != nopts && (*fmt).duration > 0 {
            let tb = ffi::AV_TIME_BASE as i128;
            (((((*fmt).duration as i128) * 1000) + (tb / 2)) / tb) as i64
        } else {
            0
        };

        let nb = (*fmt).nb_streams as usize;
        let mut chosen_video_idx: i32 = -1;
        let mut video_track: Option<IndexVideoTrack> = None;
        let mut audio_tracks: Vec<IndexAudioTrack> = Vec::new();
        let mut subtitle_tracks: Vec<IndexSubtitleTrack> = Vec::new();

        if !(*fmt).streams.is_null() {
            for i in 0..nb {
                let st = *(*fmt).streams.add(i);
                if st.is_null() || (*st).codecpar.is_null() {
                    continue;
                }
                let par = (*st).codecpar;
                let stream_idx = i as i32;
                let raw_codec = cstr_to_string(ffi::avcodec_get_name((*par).codec_id));
                let norm_codec = normalize_codec_name(&raw_codec);
                let lang = normalize_lang(&dict_get_string((*st).metadata, "language"));
                let title = dict_get_string((*st).metadata, "title");
                let is_default =
                    ((*st).disposition & (ffi::AV_DISPOSITION_DEFAULT as c_int)) != 0;
                let is_forced =
                    ((*st).disposition & (ffi::AV_DISPOSITION_FORCED as c_int)) != 0;

                match (*par).codec_type {
                    ffi::AVMEDIA_TYPE_VIDEO => {
                        if is_attached_pic_disposition((*st).disposition) {
                            continue;
                        }
                        let want = if spec.video_stream_index >= 0 {
                            stream_idx == spec.video_stream_index
                        } else {
                            chosen_video_idx < 0
                        };
                        if !want {
                            continue;
                        }
                        chosen_video_idx = stream_idx;
                        let cmaf_codec = Codec::from_name(&norm_codec).filter(|c| c.is_video());
                        let timescale =
                            canonical_track_timescale(true, cmaf_codec, (*st).time_base, 0);
                        let dur_ticks = if (*st).duration != nopts && (*st).duration > 0 {
                            ffi::av_rescale_q(
                                (*st).duration,
                                (*st).time_base,
                                rational(1, timescale as i32),
                            )
                            .max(0) as u64
                        } else if duration_ms > 0 {
                            ((duration_ms as u128 * timescale as u128) / 1000) as u64
                        } else {
                            0
                        };
                        let sar = if (*st).sample_aspect_ratio.num > 0
                            && (*st).sample_aspect_ratio.den > 0
                        {
                            Some([
                                (*st).sample_aspect_ratio.num as u32,
                                (*st).sample_aspect_ratio.den as u32,
                            ])
                        } else if (*par).sample_aspect_ratio.num > 0
                            && (*par).sample_aspect_ratio.den > 0
                        {
                            Some([
                                (*par).sample_aspect_ratio.num as u32,
                                (*par).sample_aspect_ratio.den as u32,
                            ])
                        } else {
                            None
                        };
                        let color = extract_color_info(par).map(|c| IndexColorInfo {
                            colour_primaries: c.primaries,
                            transfer_characteristics: c.transfer,
                            matrix_coefficients: c.matrix,
                            full_range: c.full_range,
                        });
                        let hdr = extract_hdr_dv_metadata(par, cmaf_codec);
                        let fr = if (*st).avg_frame_rate.num > 0 && (*st).avg_frame_rate.den > 0 {
                            (*st).avg_frame_rate
                        } else {
                            (*st).r_frame_rate
                        };
                        let default_dur = if fr.num > 0 && fr.den > 0 {
                            (((timescale as u64) * (fr.den as u64)) / (fr.num as u64))
                                .min(u32::MAX as u64) as u32
                        } else {
                            0
                        };
                        let extra = extradata_slice(par);
                        video_track = Some(IndexVideoTrack {
                            stream_index: stream_idx,
                            codec: norm_codec,
                            cmaf_muxable: cmaf_codec.is_some(),
                            timescale,
                            duration_ticks: dur_ticks,
                            width: (*par).width.clamp(0, u16::MAX as i32) as u16,
                            height: (*par).height.clamp(0, u16::MAX as i32) as u16,
                            bit_depth: extract_video_bit_depth(par),
                            language: lang,
                            pixel_aspect: sar,
                            color_info: color,
                            sample_entry_type: hdr
                                .sample_entry_type
                                .map(|b| String::from_utf8_lossy(&b).into_owned())
                                .unwrap_or_default(),
                            mastering_display_b64: hdr
                                .mdcv
                                .map(|b| encode_base64(&b))
                                .unwrap_or_default(),
                            content_light_level_b64: hdr
                                .clli
                                .map(|b| encode_base64(&b))
                                .unwrap_or_default(),
                            dv_profile: hdr.dv_profile,
                            dv_bl_compat_id: hdr.dv_bl_compat_id,
                            dv_el_present: hdr.dv_el_present,
                            dv_config_box_type: hdr
                                .dv_config_box_type
                                .map(|b| String::from_utf8_lossy(&b).into_owned())
                                .unwrap_or_default(),
                            dv_config_b64: hdr
                                .dv_config
                                .as_deref()
                                .map(encode_base64)
                                .unwrap_or_default(),
                            codec_config_b64: encode_base64(extra),
                            default_sample_duration: default_dur,
                        });
                    }
                    ffi::AVMEDIA_TYPE_AUDIO => {
                        if !spec.audio_stream_indices.is_empty()
                            && !spec.audio_stream_indices.contains(&stream_idx)
                        {
                            continue;
                        }
                        let cmaf_codec = Codec::from_name(&norm_codec).filter(|c| c.is_audio());
                        let sr = (*par).sample_rate.max(0) as u32;
                        let ch = (*par).ch_layout.nb_channels.max(0) as u16;
                        let timescale =
                            canonical_track_timescale(false, cmaf_codec, (*st).time_base, sr);
                        let raw_cid = gbra_codec_id_from_av((*par).codec_id, &norm_codec);
                        let sample_size = if (*par).bits_per_raw_sample > 0 {
                            ((*par).bits_per_raw_sample as u32).min(32) as u16
                        } else {
                            16
                        };
                        audio_tracks.push(IndexAudioTrack {
                            stream_index: stream_idx,
                            codec: norm_codec,
                            codec_id: raw_codec,
                            cmaf_muxable: cmaf_codec.is_some(),
                            raw_audio_codec_id: raw_cid,
                            timescale,
                            sample_rate: if sr > 0 { sr } else { timescale },
                            channels: ch,
                            sample_size,
                            language: lang,
                            title,
                            is_default,
                            is_forced,
                            codec_config_b64: encode_base64(extradata_slice(par)),
                        });
                    }
                    ffi::AVMEDIA_TYPE_SUBTITLE => {
                        subtitle_tracks.push(IndexSubtitleTrack {
                            stream_index: stream_idx,
                            codec: norm_codec,
                            is_text: is_text_subtitle_codec_id((*par).codec_id),
                            language: lang,
                            title,
                            is_default,
                            is_forced,
                            codec_private_b64: encode_base64(extradata_slice(par)),
                        });
                    }
                    _ => {}
                }
            }
        }

        (
            container,
            duration_ms,
            chosen_video_idx,
            video_track,
            audio_tracks,
            subtitle_tracks,
        )
    };

    // Fast path: read keyframes directly from libavformat's parsed stss/Cues
    // AVIndexEntry table in memory (zero extra packet I/O).
    let mut keyframes: Vec<IndexKeyframe> = Vec::new();
    let mut total_video_samples: i32 = 0;

    if video_idx >= 0 {
        let target_ts = video_track
            .as_ref()
            .map(|v| v.timescale)
            .unwrap_or(90_000);
        let target_tb = rational(1, target_ts as i32);

        unsafe {
            let st = *(*fmt).streams.add(video_idx as usize);
            let st_tb = (*st).time_base;

            // Matroska/WebM demuxer parses the Cues element lazily on the first seek.
            // Issuing a zero-cost seek to timestamp 0 populates AVStream's full
            // AVIndexEntry table directly from Cues without scanning media clusters.
            if (container == "mkv" || container == "webm") && input.is_seekable() {
                let _ = ffi::av_seek_frame(fmt, video_idx, 0, ffi::AVSEEK_FLAG_BACKWARD as c_int);
            }

            let nb_entries = ffi::avformat_index_get_entries_count(st);
            if nb_entries > 0 {
                total_video_samples = nb_entries;
                // MP4 B-frame edit lists (elst) produce a negative first AVIndexEntry
                // timestamp (e.g. -2 frames). Shift all index timestamps uniformly so
                // keyframe deltas stay exact instead of shrinking by the B-frame delay.
                let first_ent = ffi::avformat_index_get_entry(st, 0);
                let ts_shift = if !first_ent.is_null()
                    && (*first_ent).timestamp != nopts
                    && (*first_ent).timestamp < 0
                {
                    -(*first_ent).timestamp
                } else {
                    0
                };
                let key_flag = ffi::AVINDEX_KEYFRAME as c_int;
                for idx in 0..nb_entries {
                    let ent = ffi::avformat_index_get_entry(st, idx);
                    if ent.is_null() {
                        continue;
                    }
                    if ((*ent).flags() as c_int & key_flag) == 0 {
                        continue;
                    }
                    let ts = (*ent).timestamp;
                    let norm_ts = if ts != nopts {
                        ts.saturating_add(ts_shift)
                    } else {
                        nopts
                    };
                    let time_ms = if norm_ts != nopts {
                        ffi::av_rescale_q(norm_ts, st_tb, ms_tb).max(0)
                    } else {
                        0
                    };
                    let scaled_ts = if norm_ts != nopts {
                        ffi::av_rescale_q(norm_ts, st_tb, target_tb)
                    } else {
                        0
                    };
                    keyframes.push(IndexKeyframe {
                        sample_index: idx,
                        pts: scaled_ts,
                        dts: scaled_ts,
                        time_ms,
                        offset: (*ent).pos.max(0),
                    });
                }
            }

            // Fallback packet scan when container lacks pre-populated Cues/stss index
            // (or only recorded the single probed frame at t=0 on a longer clip).
            let need_packet_scan = keyframes.is_empty()
                || (keyframes.len() == 1 && duration_ms > grid_ms);
            if need_packet_scan {
                keyframes.clear();
                if input.is_seekable() {
                    let _ = ffi::av_seek_frame(fmt, video_idx, 0, ffi::AVSEEK_FLAG_BACKWARD as c_int);
                }
                discard_all_except(fmt, video_idx);
                if let Some(mut pkt) = AvPacket::alloc() {
                    let eof = av_err_eof();
                    let key_pkt_flag = ffi::AV_PKT_FLAG_KEY as c_int;
                    let mut sample_idx = 0i32;
                    let mut max_end_ms = duration_ms;
                    loop {
                        if cancel.is_canceled_or_shutdown() {
                            return (JobResult::canceled(0), None);
                        }
                        let rc = ffi::av_read_frame(fmt, pkt.as_mut_ptr());
                        if rc < 0 {
                            if rc == eof {
                                break;
                            }
                            break;
                        }
                        let p = &*pkt.as_ptr();
                        if p.stream_index == video_idx {
                            let raw_pts = if p.pts != nopts { p.pts } else { p.dts };
                            let raw_dts = if p.dts != nopts { p.dts } else { raw_pts };
                            let time_ms = if raw_pts != nopts {
                                ffi::av_rescale_q(raw_pts, st_tb, ms_tb).max(0)
                            } else {
                                0
                            };
                            let dur_ms = if p.duration > 0 {
                                ffi::av_rescale_q(p.duration, st_tb, ms_tb).max(0)
                            } else {
                                0
                            };
                            if time_ms + dur_ms > max_end_ms {
                                max_end_ms = time_ms + dur_ms;
                            }
                            if (p.flags & key_pkt_flag) != 0 {
                                keyframes.push(IndexKeyframe {
                                    sample_index: sample_idx,
                                    pts: if raw_pts != nopts {
                                        ffi::av_rescale_q(raw_pts, st_tb, target_tb)
                                    } else {
                                        0
                                    },
                                    dts: if raw_dts != nopts {
                                        ffi::av_rescale_q(raw_dts, st_tb, target_tb)
                                    } else {
                                        0
                                    },
                                    time_ms,
                                    offset: p.pos.max(0),
                                });
                            }
                            sample_idx = sample_idx.saturating_add(1);
                        }
                        pkt.unref();
                    }
                    total_video_samples = sample_idx;
                    if duration_ms <= 0 && max_end_ms > 0 {
                        duration_ms = max_end_ms;
                    }
                }
            }
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    keyframes.sort_by_key(|k| (k.time_ms, k.sample_index));
    keyframes.dedup_by_key(|k| k.sample_index);

    let origin_ms = keyframes.first().map(|k| k.time_ms.max(0)).unwrap_or(0);
    if let Some(last_kf) = keyframes.last() {
        if duration_ms < last_kf.time_ms {
            duration_ms = last_kf.time_ms;
        }
    }
    let segments = partition_segments(
        &keyframes,
        origin_ms,
        duration_ms,
        total_video_samples,
        grid_ms,
    );

    let out = BuildIndexResult {
        container,
        duration_ms,
        origin_ms,
        grid_ms,
        video_stream_index: video_idx,
        video_track,
        audio_tracks,
        subtitle_tracks,
        keyframes,
        segments,
    };

    match serde_json::to_value(&out) {
        Ok(val) => (JobResult::success(0), Some(val)),
        Err(e) => (
            JobResult::error(
                "serialize_failed",
                true,
                format!("failed to serialize build_index result: {}", e),
            ),
            None,
        ),
    }
}

// ---------------------------------------------------------------------------
// Job 2: remux_init
// ---------------------------------------------------------------------------

pub fn run_remux_init(
    spec: &RemuxInitSpec,
    in_source: Option<JobInput>,
    output: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let mut input = match AvFormatInput::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };

    let fmt = input.as_mut_ptr();
    let Some((stream_idx, st)) =
        (unsafe { find_stream_by_index(fmt, spec.stream_index, ffi::AVMEDIA_TYPE_VIDEO) })
    else {
        return (
            JobResult::error(
                "invalid_stream",
                false,
                format!("stream {} not found for remux_init", spec.stream_index),
            ),
            None,
        );
    };

    let (cfg, norm_codec) = match unsafe { build_track_config_from_stream(st, spec.track_id) } {
        Ok(v) => v,
        Err(e) => return (JobResult::error("unsupported", true, e), None),
    };

    let init_bytes = match build_init_segment_with_fallback(&cfg, None) {
        Ok(bytes) => bytes,
        Err(_) => {
            // Lazy codec config extraction from the first packet (e.g. ADTS AAC,
            // raw AV1 OBU, Annex-B H.264/HEVC, or AC-3/E-AC-3 without extradata).
            let first_pkt = unsafe {
                discard_all_except(fmt, stream_idx);
                let mut found: Option<Vec<u8>> = None;
                if let Some(mut pkt) = AvPacket::alloc() {
                    for _ in 0..64 {
                        if cancel.is_canceled_or_shutdown() {
                            return (JobResult::canceled(0), None);
                        }
                        if ffi::av_read_frame(fmt, pkt.as_mut_ptr()) < 0 {
                            break;
                        }
                        let p = &*pkt.as_ptr();
                        if p.stream_index == stream_idx && !p.data.is_null() && p.size > 0 {
                            let bytes = std::slice::from_raw_parts(p.data, p.size as usize);
                            found = Some(bytes.to_vec());
                            pkt.unref();
                            break;
                        }
                        pkt.unref();
                    }
                }
                found
            };
            match build_init_segment_with_fallback(&cfg, first_pkt.as_deref()) {
                Ok(bytes) => bytes,
                Err(e) => return (JobResult::error("unsupported", true, e), None),
            }
        }
    };

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let mut sink = OutputSink::Job(output);
    if let Err(e) = sink.write_all(&init_bytes).and_then(|()| sink.flush()) {
        return (map_write_err(&sink, e, "remux_init"), None);
    }

    let meta = RemuxInitResult {
        bytes_written: init_bytes.len() as u64,
        stream_index: stream_idx,
        timescale: cfg.timescale,
        codec: norm_codec,
    };
    (JobResult::success(0), serde_json::to_value(&meta).ok())
}

// ---------------------------------------------------------------------------
// Job 3: remux_segment
// ---------------------------------------------------------------------------

pub fn run_remux_segment(
    spec: &RemuxSegmentSpec,
    in_source: Option<JobInput>,
    output: Option<&mut JobOutput>,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let (mut sink, arena_off) =
        match OutputSink::open(output, arena_file, spec.arena_offset, "remux_segment") {
            Ok(v) => v,
            Err(r) => return (r, None),
        };

    let mut input = match AvFormatInput::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };

    let fmt = input.as_mut_ptr();
    let Some((stream_idx, st)) =
        (unsafe { find_stream_by_index(fmt, spec.stream_index, ffi::AVMEDIA_TYPE_VIDEO) })
    else {
        return (
            JobResult::error(
                "invalid_stream",
                false,
                format!("stream {} not found for remux_segment", spec.stream_index),
            ),
            None,
        );
    };

    let (cfg, _) = match unsafe { build_track_config_from_stream(st, spec.track_id) } {
        Ok(v) => v,
        Err(e) => return (JobResult::error("unsupported", true, e), None),
    };

    let is_video = cfg.codec.is_video();
    let timescale = cfg.timescale;
    let include_styp = spec.include_styp.unwrap_or(true);
    let mut writer = match StandaloneSegmentWriter::new(cfg, spec.sequence_number, include_styp) {
        Ok(w) => w,
        Err(e) => return (JobResult::error("invalid_request", false, e), None),
    };

    unsafe {
        discard_all_except(fmt, stream_idx);
        let st_tb = (*st).time_base;
        let ms_tb = rational(1, 1000);
        let target_tb = rational(1, timescale as i32);
        let nopts = av_nopts();
        let eof = av_err_eof();
        let key_flag = ffi::AV_PKT_FLAG_KEY as c_int;

        if spec.start_ms > 0 && input.is_seekable() {
            let seek_ms = if is_video {
                spec.start_ms
            } else {
                (spec.start_ms - 500).max(0)
            };
            let seek_ts = ffi::av_rescale_q(seek_ms, ms_tb, st_tb);
            let _ = ffi::av_seek_frame(fmt, stream_idx, seek_ts, ffi::AVSEEK_FLAG_BACKWARD as c_int);
        }

        let Some(mut pkt) = AvPacket::alloc() else {
            return (
                JobResult::error("oom", false, "failed to allocate AVPacket"),
                None,
            );
        };

        let has_end = spec.end_ms > spec.start_ms && !spec.is_last_segment;
        let mut started = false;
        let mut next_dts: Option<i64> = None;

        loop {
            if cancel.is_canceled_or_shutdown() {
                return (JobResult::canceled(0), None);
            }
            let rc = ffi::av_read_frame(fmt, pkt.as_mut_ptr());
            if rc < 0 {
                if rc == eof {
                    break;
                }
                return (
                    JobResult::error(
                        "demux_failed",
                        true,
                        format!("av_read_frame failed: {}", av_err_string(rc)),
                    ),
                    None,
                );
            }

            let p = &*pkt.as_ptr();
            if p.stream_index != stream_idx {
                pkt.unref();
                continue;
            }

            let raw_pts = if p.pts != nopts { p.pts } else { p.dts };
            let raw_dts = if p.dts != nopts { p.dts } else { raw_pts };
            let pts_ms = if raw_pts != nopts {
                ffi::av_rescale_q(raw_pts, st_tb, ms_tb)
            } else {
                0
            };
            let dts_ms = if raw_dts != nopts {
                ffi::av_rescale_q(raw_dts, st_tb, ms_tb)
            } else {
                pts_ms
            };
            let is_key = (p.flags & key_flag) != 0;

            let scaled_dts = if raw_dts != nopts {
                ffi::av_rescale_q(raw_dts, st_tb, target_tb)
            } else {
                NOPTS
            };
            let scaled_pts = if raw_pts != nopts {
                ffi::av_rescale_q(raw_pts, st_tb, target_tb)
            } else {
                NOPTS
            };
            let scaled_dur = if p.duration > 0 {
                ffi::av_rescale_q(p.duration, st_tb, target_tb).clamp(0, u32::MAX as i64) as u32
            } else {
                0
            };

            if is_video {
                if !started {
                    if !is_key {
                        pkt.unref();
                        continue;
                    }
                    if spec.start_ms > 0 && pts_ms < spec.start_ms - 50 {
                        pkt.unref();
                        continue;
                    }
                    started = true;
                } else if has_end {
                    // Close GOP cleanly at the next keyframe at/past end_ms.
                    if (is_key && pts_ms >= spec.end_ms - 5) || dts_ms >= spec.end_ms + 2_000 {
                        if scaled_dts != NOPTS {
                            next_dts = Some(scaled_dts);
                        }
                        pkt.unref();
                        break;
                    }
                }
            } else {
                if spec.start_ms > 0 && pts_ms < spec.start_ms - 2 {
                    pkt.unref();
                    continue;
                }
                if has_end && pts_ms >= spec.end_ms - 2 {
                    if scaled_dts != NOPTS {
                        next_dts = Some(scaled_dts);
                    }
                    pkt.unref();
                    break;
                }
                started = true;
            }

            if !p.data.is_null() && p.size > 0 {
                let data = std::slice::from_raw_parts(p.data, p.size as usize);
                if let Err(e) = writer.push_sample(
                    SampleInput {
                        dts: scaled_dts,
                        pts: scaled_pts,
                        duration: scaled_dur,
                        is_keyframe: is_key,
                        data,
                    },
                    &mut sink,
                ) {
                    pkt.unref();
                    return (map_write_err(&sink, e, "remux_segment"), None);
                }
            }
            pkt.unref();
        }

        let stats = match writer.finish(&mut sink, next_dts) {
            Ok(s) => s,
            Err(e) => return (map_write_err(&sink, e, "remux_segment"), None),
        };
        if stats.sample_count == 0 {
            return (
                JobResult::error("segment_empty", true, "remux_segment matched zero samples"),
                None,
            );
        }

        let meta = RemuxSegmentResult {
            bytes_written: stats.bytes_written,
            arena_offset: arena_off,
            fragment_count: stats.fragment_count,
            sample_count: stats.sample_count,
            base_decode_time: stats.base_decode_time,
            duration_ticks: stats.duration_ticks,
            timescale,
            next_sequence_number: stats.next_sequence_number,
        };
        (
            JobResult::success(stats.sample_count as i64),
            serde_json::to_value(&meta).ok(),
        )
    }
}

// ---------------------------------------------------------------------------
// Job 4: remux_raw_audio (GBRA v1 binary envelope for WASM audio worker)
// ---------------------------------------------------------------------------

/// Serializes a GBRA v1 envelope matching `internal/kernel/cmaf/raw_audio.go`
/// and `web/player/wasm/goby_audio_wasm.c` byte-for-byte.
pub fn write_gbra_v1<W: Write>(
    out: &mut W,
    codec_id: u8,
    channels: u16,
    sample_rate: u32,
    timescale: u32,
    base_decode_time: u64,
    codec_config: &[u8],
    packets: &[(u32, Vec<u8>)],
) -> io::Result<u64> {
    if codec_id == GBRA_CODEC_UNKNOWN {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "unsupported GBRA codec id",
        ));
    }
    if codec_config.len() > MAX_GBRA_CODEC_CFG {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "GBRA codec config exceeds limit",
        ));
    }
    if packets.len() > MAX_GBRA_SAMPLES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "GBRA packet count exceeds limit",
        ));
    }

    let sr = if sample_rate > 0 { sample_rate } else { 48_000 };
    let ts = if timescale > 0 { timescale } else { sr };
    let ch = if channels > 0 { channels } else { 2 };

    let mut hdr = [0u8; GBRA_HEADER_SIZE];
    hdr[0..4].copy_from_slice(&GBRA_MAGIC);
    hdr[4] = GBRA_VERSION;
    hdr[5] = codec_id;
    hdr[6..8].copy_from_slice(&ch.to_be_bytes());
    hdr[8..12].copy_from_slice(&sr.to_be_bytes());
    hdr[12..16].copy_from_slice(&ts.to_be_bytes());
    hdr[16..24].copy_from_slice(&base_decode_time.to_be_bytes());
    hdr[24..28].copy_from_slice(&(packets.len() as u32).to_be_bytes());
    hdr[28..32].copy_from_slice(&(codec_config.len() as u32).to_be_bytes());

    out.write_all(&hdr)?;
    if !codec_config.is_empty() {
        out.write_all(codec_config)?;
    }

    let mut total: u64 = (GBRA_HEADER_SIZE + codec_config.len()) as u64;
    for (dur, data) in packets {
        if data.len() > MAX_GBRA_PACKET_BYTES {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "GBRA packet exceeds 4 MiB cap",
            ));
        }
        let mut ph = [0u8; 8];
        ph[0..4].copy_from_slice(&dur.to_be_bytes());
        ph[4..8].copy_from_slice(&(data.len() as u32).to_be_bytes());
        out.write_all(&ph)?;
        out.write_all(data)?;
        total += 8 + data.len() as u64;
    }
    out.flush()?;
    Ok(total)
}

pub fn run_remux_raw_audio(
    spec: &RemuxRawAudioSpec,
    in_source: Option<JobInput>,
    output: Option<&mut JobOutput>,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let (mut sink, arena_off) =
        match OutputSink::open(output, arena_file, spec.arena_offset, "remux_raw_audio") {
            Ok(v) => v,
            Err(r) => return (r, None),
        };

    let mut input = match AvFormatInput::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };

    let fmt = input.as_mut_ptr();
    let Some((stream_idx, st)) =
        (unsafe { find_stream_by_index(fmt, spec.stream_index, ffi::AVMEDIA_TYPE_AUDIO) })
    else {
        return (
            JobResult::error(
                "invalid_stream",
                false,
                format!("audio stream {} not found for remux_raw_audio", spec.stream_index),
            ),
            None,
        );
    };

    unsafe {
        let par = (*st).codecpar;
        let raw_codec = cstr_to_string(ffi::avcodec_get_name((*par).codec_id));
        let norm_codec = normalize_codec_name(&raw_codec);
        let gbra_cid = gbra_codec_id_from_av((*par).codec_id, &norm_codec);
        if gbra_cid == GBRA_CODEC_UNKNOWN {
            return (
                JobResult::error(
                    "unsupported",
                    true,
                    format!("audio codec '{}' not supported for GBRA raw audio", raw_codec),
                ),
                None,
            );
        }

        let sample_rate = if (*par).sample_rate > 0 {
            (*par).sample_rate as u32
        } else {
            48_000
        };
        let timescale = sample_rate;
        let channels = if (*par).ch_layout.nb_channels > 0 {
            (*par).ch_layout.nb_channels as u16
        } else {
            2
        };
        let codec_config = extradata_slice(par).to_vec();

        discard_all_except(fmt, stream_idx);
        let st_tb = (*st).time_base;
        let ms_tb = rational(1, 1000);
        let target_tb = rational(1, timescale as i32);
        let nopts = av_nopts();
        let eof = av_err_eof();

        if spec.start_ms > 0 && input.is_seekable() {
            let seek_ms = (spec.start_ms - 500).max(0);
            let seek_ts = ffi::av_rescale_q(seek_ms, ms_tb, st_tb);
            let _ = ffi::av_seek_frame(fmt, stream_idx, seek_ts, ffi::AVSEEK_FLAG_BACKWARD as c_int);
        }

        let Some(mut pkt) = AvPacket::alloc() else {
            return (
                JobResult::error("oom", false, "failed to allocate AVPacket"),
                None,
            );
        };

        let has_end = spec.end_ms > spec.start_ms && !spec.is_last_segment;
        let mut packets: Vec<(u32, Vec<u8>)> = Vec::with_capacity(256);
        let mut dts_list: Vec<i64> = Vec::with_capacity(256);
        let mut next_dts: Option<i64> = None;
        let default_dur = if (*par).frame_size > 0 {
            (*par).frame_size as u32
        } else {
            1536
        };

        loop {
            if cancel.is_canceled_or_shutdown() {
                return (JobResult::canceled(0), None);
            }
            let rc = ffi::av_read_frame(fmt, pkt.as_mut_ptr());
            if rc < 0 {
                if rc == eof {
                    break;
                }
                return (
                    JobResult::error(
                        "demux_failed",
                        true,
                        format!("av_read_frame failed: {}", av_err_string(rc)),
                    ),
                    None,
                );
            }

            let p = &*pkt.as_ptr();
            if p.stream_index != stream_idx {
                pkt.unref();
                continue;
            }

            let raw_pts = if p.pts != nopts { p.pts } else { p.dts };
            let raw_dts = if p.dts != nopts { p.dts } else { raw_pts };
            let pts_ms = if raw_pts != nopts {
                ffi::av_rescale_q(raw_pts, st_tb, ms_tb)
            } else {
                0
            };
            let scaled_dts = if raw_dts != nopts {
                ffi::av_rescale_q(raw_dts, st_tb, target_tb)
            } else {
                0
            };

            if spec.start_ms > 0 && pts_ms < spec.start_ms - 2 {
                pkt.unref();
                continue;
            }
            if has_end && pts_ms >= spec.end_ms - 2 {
                next_dts = Some(scaled_dts);
                pkt.unref();
                break;
            }

            if !p.data.is_null() && p.size > 0 {
                if packets.len() >= MAX_GBRA_SAMPLES {
                    pkt.unref();
                    return (
                        JobResult::error("too_many_samples", true, "GBRA segment exceeds sample limit"),
                        None,
                    );
                }
                if (p.size as usize) > MAX_GBRA_PACKET_BYTES {
                    pkt.unref();
                    return (
                        JobResult::error("packet_too_large", true, "GBRA packet exceeds 4 MiB cap"),
                        None,
                    );
                }
                let scaled_dur = if p.duration > 0 {
                    ffi::av_rescale_q(p.duration, st_tb, target_tb).clamp(0, u32::MAX as i64) as u32
                } else {
                    0
                };
                if let (Some(prev), Some(&prev_dts)) = (packets.last_mut(), dts_list.last()) {
                    let delta = scaled_dts.saturating_sub(prev_dts);
                    if delta > 0 && delta <= u32::MAX as i64 {
                        prev.0 = delta as u32;
                    } else if prev.0 == 0 {
                        prev.0 = default_dur;
                    }
                }
                let bytes = std::slice::from_raw_parts(p.data, p.size as usize).to_vec();
                packets.push((scaled_dur, bytes));
                dts_list.push(scaled_dts);
            }
            pkt.unref();
        }

        if packets.is_empty() {
            return (
                JobResult::error("segment_empty", true, "remux_raw_audio matched zero packets"),
                None,
            );
        }

        // Finalize last packet duration from next_dts or fallback.
        if let (Some(last), Some(&last_dts)) = (packets.last_mut(), dts_list.last()) {
            if let Some(nd) = next_dts {
                let delta = nd.saturating_sub(last_dts);
                if delta > 0 && delta <= u32::MAX as i64 {
                    last.0 = delta as u32;
                }
            }
            if last.0 == 0 {
                last.0 = default_dur;
            }
        }

        let base_dts = dts_list.first().copied().unwrap_or(0).max(0) as u64;
        let bytes_written = match write_gbra_v1(
            &mut sink,
            gbra_cid,
            channels,
            sample_rate,
            timescale,
            base_dts,
            &codec_config,
            &packets,
        ) {
            Ok(n) => n,
            Err(e) => return (map_write_err(&sink, e, "remux_raw_audio"), None),
        };

        let meta = RemuxRawAudioResult {
            bytes_written,
            arena_offset: arena_off,
            packet_count: packets.len() as u32,
            base_decode_time: base_dts,
            timescale,
            codec_id: gbra_cid,
        };
        (
            JobResult::success(packets.len() as i64),
            serde_json::to_value(&meta).ok(),
        )
    }
}

// ---------------------------------------------------------------------------
// Job 5: extract_text_subs
// ---------------------------------------------------------------------------

fn trim_trailing_nuls(data: &[u8]) -> &[u8] {
    let mut end = data.len();
    while end > 0 && data[end - 1] == 0 {
        end -= 1;
    }
    &data[..end]
}

fn format_vtt_ts(ms: i64) -> String {
    let c = ms.max(0) as u64;
    format!(
        "{:02}:{:02}:{:02}.{:03}",
        c / 3_600_000,
        (c % 3_600_000) / 60_000,
        (c % 60_000) / 1_000,
        c % 1_000
    )
}

fn format_srt_ts(ms: i64) -> String {
    let c = ms.max(0) as u64;
    format!(
        "{:02}:{:02}:{:02},{:03}",
        c / 3_600_000,
        (c % 3_600_000) / 60_000,
        (c % 60_000) / 1_000,
        c % 1_000
    )
}

fn format_ass_ts(ms: i64) -> String {
    let cs = (ms.max(0) as u64) / 10;
    format!(
        "{}:{:02}:{:02}.{:02}",
        cs / 360_000,
        (cs % 360_000) / 6_000,
        (cs % 6_000) / 100,
        cs % 100
    )
}

/// Extracts plain UTF-8 dialogue text from a Matroska/ASS packet, stripping
/// ASS override tag blocks `{...}` and converting `\N`/`\n` into newlines.
fn ass_packet_to_plain_text(raw: &str) -> String {
    let mut text = raw.trim_matches(|c| c == '\r' || c == '\n');
    // Strip leading "Dialogue: " or Matroska "ReadOrder,Layer,Style,Name,ML,MR,MV,Effect," prefix.
    if text
        .get(..9)
        .map(|p| p.eq_ignore_ascii_case("dialogue:"))
        .unwrap_or(false)
    {
        // Standard ASS Dialogue line has 9 commas before Text.
        let mut commas = 0usize;
        for (idx, ch) in text.char_indices() {
            if ch == ',' {
                commas += 1;
                if commas == 9 {
                    text = &text[idx + 1..];
                    break;
                }
            }
        }
    } else {
        // Matroska ASS packet has 8 commas before Text (ReadOrder..Effect).
        let mut commas = 0usize;
        for (idx, ch) in text.char_indices() {
            if ch == ',' {
                commas += 1;
                if commas == 8 {
                    text = &text[idx + 1..];
                    break;
                }
            }
        }
    }

    let mut out = String::with_capacity(text.len());
    let mut chars = text.chars().peekable();
    let mut in_brace = false;
    while let Some(ch) = chars.next() {
        if ch == '{' {
            in_brace = true;
            continue;
        }
        if ch == '}' {
            in_brace = false;
            continue;
        }
        if in_brace {
            continue;
        }
        if ch == '\\' {
            match chars.peek().copied() {
                Some('N') | Some('n') => {
                    chars.next();
                    out.push('\n');
                    continue;
                }
                Some('h') => {
                    chars.next();
                    out.push(' ');
                    continue;
                }
                _ => {}
            }
        }
        out.push(ch);
    }
    out.trim().to_string()
}

fn format_ass_dialogue(raw: &str, start_ms: i64, end_ms: i64) -> String {
    let trimmed = raw.trim_matches(|c| c == '\r' || c == '\n');
    if trimmed
        .get(..9)
        .map(|p| p.eq_ignore_ascii_case("dialogue:"))
        .unwrap_or(false)
        || trimmed
            .get(..8)
            .map(|p| p.eq_ignore_ascii_case("comment:"))
            .unwrap_or(false)
    {
        return format!("{}\n", trimmed);
    }
    let start = format_ass_ts(start_ms);
    let end = format_ass_ts(end_ms);
    if let Some((_, after_order)) = trimmed.split_once(',') {
        if let Some((layer, rest)) = after_order.split_once(',') {
            return format!("Dialogue: {},{},{},{}\n", layer.trim(), start, end, rest);
        }
    }
    let escaped = trimmed.replace("\r\n", "\\N").replace('\n', "\\N");
    format!(
        "Dialogue: 0,{},{},Default,,0,0,0,,{}\n",
        start, end, escaped
    )
}

pub fn run_extract_text_subs(
    spec: &ExtractTextSubsSpec,
    in_source: Option<JobInput>,
    output: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let mut input = match AvFormatInput::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };

    let fmt = input.as_mut_ptr();
    let Some((stream_idx, st)) =
        (unsafe { find_stream_by_index(fmt, spec.stream_index, ffi::AVMEDIA_TYPE_SUBTITLE) })
    else {
        return (
            JobResult::error(
                "invalid_stream",
                false,
                format!(
                    "subtitle stream {} not found for extract_text_subs",
                    spec.stream_index
                ),
            ),
            None,
        );
    };

    let (codec_id, extradata, st_tb) = unsafe {
        let par = (*st).codecpar;
        ((*par).codec_id, extradata_slice(par).to_vec(), (*st).time_base)
    };
    if !is_text_subtitle_codec_id(codec_id) {
        return (
            JobResult::error(
                "unsupported",
                true,
                format!("stream {} is not a text subtitle track", stream_idx),
            ),
            None,
        );
    }

    let src_is_ass = matches!(codec_id, ffi::AV_CODEC_ID_ASS | ffi::AV_CODEC_ID_SSA);
    let out_fmt = match spec.output_format.trim().to_ascii_lowercase().as_str() {
        "vtt" | "webvtt" => "vtt",
        "srt" | "subrip" => "srt",
        "ass" => "ass",
        "ssa" => "ssa",
        "" => match codec_id {
            ffi::AV_CODEC_ID_ASS => "ass",
            ffi::AV_CODEC_ID_SSA => "ssa",
            ffi::AV_CODEC_ID_WEBVTT => "vtt",
            _ => "srt",
        },
        other => {
            return (
                JobResult::error(
                    "invalid_request",
                    false,
                    format!("unsupported text subtitle output format '{}'", other),
                ),
                None,
            );
        }
    };

    let mut buf = Vec::with_capacity(8192);
    match out_fmt {
        "vtt" => buf.extend_from_slice(b"WEBVTT\n\n"),
        "ass" | "ssa" => {
            let trimmed = trim_trailing_nuls(&extradata);
            if src_is_ass && !trimmed.is_empty() {
                buf.extend_from_slice(trimmed);
                if !buf.ends_with(b"\n") {
                    buf.push(b'\n');
                }
            } else {
                buf.extend_from_slice(
                    b"[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n",
                );
            }
        }
        _ => {}
    }

    let mut cue_count = 0u32;
    unsafe {
        discard_all_except(fmt, stream_idx);
        let ms_tb = rational(1, 1000);
        let nopts = av_nopts();
        let eof = av_err_eof();

        if spec.start_ms > 0 && input.is_seekable() {
            let seek_ms = (spec.start_ms - 5_000).max(0);
            let seek_ts = ffi::av_rescale_q(seek_ms, ms_tb, st_tb);
            let _ = ffi::av_seek_frame(fmt, stream_idx, seek_ts, ffi::AVSEEK_FLAG_BACKWARD as c_int);
        }

        let Some(mut pkt) = AvPacket::alloc() else {
            return (
                JobResult::error("oom", false, "failed to allocate AVPacket"),
                None,
            );
        };

        loop {
            if cancel.is_canceled_or_shutdown() {
                return (JobResult::canceled(0), None);
            }
            let rc = ffi::av_read_frame(fmt, pkt.as_mut_ptr());
            if rc < 0 {
                if rc == eof {
                    break;
                }
                break;
            }
            let p = &*pkt.as_ptr();
            if p.stream_index != stream_idx || p.data.is_null() || p.size <= 0 {
                pkt.unref();
                continue;
            }
            let raw_pts = if p.pts != nopts { p.pts } else { p.dts };
            let start_ms = if raw_pts != nopts {
                ffi::av_rescale_q(raw_pts, st_tb, ms_tb).max(0)
            } else {
                0
            };
            let dur_ms = if p.duration > 0 {
                ffi::av_rescale_q(p.duration, st_tb, ms_tb).max(1)
            } else {
                DEFAULT_CUE_DURATION_MS
            };
            let end_ms = start_ms.saturating_add(dur_ms);

            if spec.end_ms > 0 && start_ms >= spec.end_ms {
                pkt.unref();
                break;
            }
            if spec.start_ms > 0 && end_ms <= spec.start_ms {
                pkt.unref();
                continue;
            }

            let raw = std::slice::from_raw_parts(p.data, p.size as usize);
            let payload = if codec_id == ffi::AV_CODEC_ID_MOV_TEXT && raw.len() >= 2 {
                let text_len = u16::from_be_bytes([raw[0], raw[1]]) as usize;
                if 2 + text_len <= raw.len() {
                    &raw[2..2 + text_len]
                } else {
                    raw
                }
            } else {
                raw
            };
            let text_cow = String::from_utf8_lossy(trim_trailing_nuls(payload));
            let cleaned = text_cow.trim_matches(|c| c == '\r' || c == '\n');
            if !cleaned.is_empty() {
                let rendered = match out_fmt {
                    "ass" | "ssa" => format_ass_dialogue(cleaned, start_ms, end_ms),
                    "vtt" => {
                        let body = if src_is_ass {
                            ass_packet_to_plain_text(cleaned)
                        } else {
                            cleaned.to_string()
                        };
                        if body.is_empty() {
                            String::new()
                        } else {
                            format!(
                                "{} --> {}\n{}\n\n",
                                format_vtt_ts(start_ms),
                                format_vtt_ts(end_ms),
                                body
                            )
                        }
                    }
                    _ => {
                        let body = if src_is_ass {
                            ass_packet_to_plain_text(cleaned)
                        } else {
                            cleaned.to_string()
                        };
                        if body.is_empty() {
                            String::new()
                        } else {
                            format!(
                                "{}\n{} --> {}\n{}\n\n",
                                cue_count + 1,
                                format_srt_ts(start_ms),
                                format_srt_ts(end_ms),
                                body
                            )
                        }
                    }
                };
                if !rendered.is_empty() {
                    if buf.len().saturating_add(rendered.len()) > MAX_SUBTITLE_OUTPUT_BYTES {
                        pkt.unref();
                        break;
                    }
                    buf.extend_from_slice(rendered.as_bytes());
                    cue_count = cue_count.saturating_add(1);
                }
            }
            pkt.unref();
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let mut sink = OutputSink::Job(output);
    if let Err(e) = sink.write_all(&buf).and_then(|()| sink.flush()) {
        return (map_write_err(&sink, e, "extract_text_subs"), None);
    }

    let meta = ExtractTextSubsResult {
        bytes_written: buf.len() as u64,
        format: out_fmt.to_string(),
        cue_count,
    };
    (
        JobResult::success(cue_count as i64),
        serde_json::to_value(&meta).ok(),
    )
}

// ---------------------------------------------------------------------------
// Job 6: extract_pgs_window
// ---------------------------------------------------------------------------

fn is_already_sup_framed(raw: &[u8]) -> bool {
    if raw.len() < 13 || &raw[0..2] != b"PG" {
        return false;
    }
    let seg_len = u16::from_be_bytes([raw[11], raw[12]]) as usize;
    13 + seg_len <= raw.len()
}

/// Frames a raw container PGS packet into standard Blu-ray `.sup` segments:
/// `"PG"` (2B) + PTS 90kHz (4B BE) + DTS 90kHz (4B BE) + `[1B type][2B BE len][payload]`.
pub fn append_pgs_sup_segments(out: &mut Vec<u8>, raw: &[u8], pts_90k: u32, dts_90k: u32) {
    if is_already_sup_framed(raw) {
        out.extend_from_slice(raw);
        return;
    }
    let mut pos = 0usize;
    while pos + 3 <= raw.len() {
        let seg_len = u16::from_be_bytes([raw[pos + 1], raw[pos + 2]]) as usize;
        let end = pos + 3 + seg_len;
        if end > raw.len() {
            break;
        }
        out.extend_from_slice(b"PG");
        out.extend_from_slice(&pts_90k.to_be_bytes());
        out.extend_from_slice(&dts_90k.to_be_bytes());
        out.extend_from_slice(&raw[pos..end]);
        pos = end;
    }
}

pub fn run_extract_pgs_window(
    spec: &ExtractPgsWindowSpec,
    in_source: Option<JobInput>,
    output: Option<&mut JobOutput>,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let (mut sink, arena_off) = match OutputSink::open(
        output,
        arena_file,
        spec.arena_offset,
        "extract_pgs_window",
    ) {
        Ok(v) => v,
        Err(r) => return (r, None),
    };

    let mut input = match AvFormatInput::open(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };

    let fmt = input.as_mut_ptr();
    let Some((stream_idx, st)) =
        (unsafe { find_stream_by_index(fmt, spec.stream_index, ffi::AVMEDIA_TYPE_SUBTITLE) })
    else {
        return (
            JobResult::error(
                "invalid_stream",
                false,
                format!(
                    "PGS stream {} not found for extract_pgs_window",
                    spec.stream_index
                ),
            ),
            None,
        );
    };

    let (codec_id, st_tb) = unsafe { ((*(*st).codecpar).codec_id, (*st).time_base) };
    if codec_id != ffi::AV_CODEC_ID_HDMV_PGS_SUBTITLE {
        return (
            JobResult::error(
                "unsupported",
                true,
                format!("stream {} is not an HDMV PGS subtitle track", stream_idx),
            ),
            None,
        );
    }

    let mut sup_buf = Vec::with_capacity(64 * 1024);
    let mut packet_count = 0u32;

    unsafe {
        discard_all_except(fmt, stream_idx);
        let ms_tb = rational(1, 1000);
        let tb_90k = rational(1, 90_000);
        let nopts = av_nopts();
        let eof = av_err_eof();
        let lower_ms = if spec.start_ms > 0 {
            (spec.start_ms - PGS_WINDOW_LOOKBACK_MS).max(0)
        } else {
            0
        };

        if lower_ms > 0 && input.is_seekable() {
            let seek_ts = ffi::av_rescale_q(lower_ms, ms_tb, st_tb);
            let _ = ffi::av_seek_frame(fmt, stream_idx, seek_ts, ffi::AVSEEK_FLAG_BACKWARD as c_int);
        }

        let Some(mut pkt) = AvPacket::alloc() else {
            return (
                JobResult::error("oom", false, "failed to allocate AVPacket"),
                None,
            );
        };

        loop {
            if cancel.is_canceled_or_shutdown() {
                return (JobResult::canceled(0), None);
            }
            let rc = ffi::av_read_frame(fmt, pkt.as_mut_ptr());
            if rc < 0 {
                if rc == eof {
                    break;
                }
                break;
            }
            let p = &*pkt.as_ptr();
            if p.stream_index != stream_idx || p.data.is_null() || p.size <= 0 {
                pkt.unref();
                continue;
            }

            let raw_pts = if p.pts != nopts { p.pts } else { p.dts };
            let raw_dts = if p.dts != nopts { p.dts } else { raw_pts };
            let pts_ms = if raw_pts != nopts {
                ffi::av_rescale_q(raw_pts, st_tb, ms_tb).max(0)
            } else {
                0
            };

            if spec.end_ms > 0 && pts_ms > spec.end_ms {
                pkt.unref();
                break;
            }
            if pts_ms < lower_ms {
                pkt.unref();
                continue;
            }

            let pts_90k = if raw_pts != nopts {
                ffi::av_rescale_q(raw_pts, st_tb, tb_90k).max(0) as u32
            } else {
                0
            };
            let dts_90k = if raw_dts != nopts {
                ffi::av_rescale_q(raw_dts, st_tb, tb_90k).max(0) as u32
            } else {
                pts_90k
            };

            let raw = std::slice::from_raw_parts(p.data, p.size as usize);
            let prev_len = sup_buf.len();
            if prev_len.saturating_add(raw.len()).saturating_add(32) > MAX_SUBTITLE_OUTPUT_BYTES {
                pkt.unref();
                break;
            }
            append_pgs_sup_segments(&mut sup_buf, raw, pts_90k, dts_90k);
            if sup_buf.len() > prev_len {
                packet_count = packet_count.saturating_add(1);
            }
            pkt.unref();
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    if let Err(e) = sink.write_all(&sup_buf).and_then(|()| sink.flush()) {
        return (map_write_err(&sink, e, "extract_pgs_window"), None);
    }

    let meta = ExtractPgsWindowResult {
        bytes_written: sup_buf.len() as u64,
        arena_offset: arena_off,
        packet_count,
    };
    (
        JobResult::success(packet_count as i64),
        serde_json::to_value(&meta).ok(),
    )
}

// ---------------------------------------------------------------------------
// Unit tests
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs::OpenOptions;
    use std::io::Read;
    use std::path::PathBuf;
    use std::process::Command;

    fn find_box<'a>(mut data: &'a [u8], want: &[u8; 4]) -> Option<&'a [u8]> {
        while data.len() >= 8 {
            let sz = u32::from_be_bytes([data[0], data[1], data[2], data[3]]) as usize;
            if sz < 8 || sz > data.len() {
                return None;
            }
            if &data[4..8] == want {
                return Some(&data[..sz]);
            }
            data = &data[sz..];
        }
        None
    }

    fn temp_test_path(tag: &str, ext: &str) -> PathBuf {
        std::env::temp_dir().join(format!(
            "goby-remux-test-{}-{}-{}.{}",
            tag,
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos(),
            ext
        ))
    }

    #[test]
    fn gbra_v1_encoding_matches_go_unmarshal_byte_for_byte() {
        let mut buf = Vec::new();
        let cfg = vec![0xDE, 0xAD, 0xBE];
        let pkts = vec![
            (1536u32, vec![0x0B, 0x77, 0x11, 0x22]),
            (1536u32, vec![0x0B, 0x77, 0x33, 0x44, 0x55]),
        ];
        let written = write_gbra_v1(
            &mut buf,
            GBRA_CODEC_TRUEHD,
            8,
            48_000,
            48_000,
            96_000,
            &cfg,
            &pkts,
        )
        .expect("write_gbra_v1");
        assert_eq!(written as usize, buf.len());
        assert_eq!(&buf[0..4], b"GBRA");
        assert_eq!(buf[4], 1); // version
        assert_eq!(buf[5], GBRA_CODEC_TRUEHD);
        assert_eq!(u16::from_be_bytes([buf[6], buf[7]]), 8);
        assert_eq!(u32::from_be_bytes([buf[8], buf[9], buf[10], buf[11]]), 48_000);
        assert_eq!(u32::from_be_bytes([buf[12], buf[13], buf[14], buf[15]]), 48_000);
        assert_eq!(
            u64::from_be_bytes(buf[16..24].try_into().unwrap()),
            96_000
        );
        assert_eq!(u32::from_be_bytes([buf[24], buf[25], buf[26], buf[27]]), 2);
        assert_eq!(u32::from_be_bytes([buf[28], buf[29], buf[30], buf[31]]), 3);
        assert_eq!(&buf[32..35], &[0xDE, 0xAD, 0xBE]);
        // Packet 0
        assert_eq!(u32::from_be_bytes([buf[35], buf[36], buf[37], buf[38]]), 1536);
        assert_eq!(u32::from_be_bytes([buf[39], buf[40], buf[41], buf[42]]), 4);
        assert_eq!(&buf[43..47], &[0x0B, 0x77, 0x11, 0x22]);
        // Packet 1
        assert_eq!(u32::from_be_bytes([buf[47], buf[48], buf[49], buf[50]]), 1536);
        assert_eq!(u32::from_be_bytes([buf[51], buf[52], buf[53], buf[54]]), 5);
        assert_eq!(&buf[55..60], &[0x0B, 0x77, 0x33, 0x44, 0x55]);
        assert_eq!(buf.len(), 60);
    }

    #[test]
    fn partition_segments_aligns_keyframes_to_grid_ms() {
        let kfs = vec![
            IndexKeyframe { sample_index: 0, time_ms: 0, ..Default::default() },
            IndexKeyframe { sample_index: 48, time_ms: 2000, ..Default::default() },
            IndexKeyframe { sample_index: 96, time_ms: 4000, ..Default::default() },
            IndexKeyframe { sample_index: 144, time_ms: 6000, ..Default::default() },
            IndexKeyframe { sample_index: 192, time_ms: 8000, ..Default::default() },
        ];
        let segs = partition_segments(&kfs, 0, 10_000, 240, 4_000);
        assert_eq!(segs.len(), 3);
        assert_eq!((segs[0].start_ms, segs[0].end_ms), (0, 4000));
        assert_eq!((segs[1].start_ms, segs[1].end_ms), (4000, 8000));
        assert_eq!((segs[2].start_ms, segs[2].end_ms), (8000, 10_000));
    }

    #[test]
    fn pack_dovi_config_box_matches_go_codec_string_bit_layout() {
        // Profile 8.1, level 6: major=1, minor=0, profile=8, level=6, rpu=1, el=0, bl=1, compat=1
        let packed = pack_dovi_config_box(&[1, 0, 8, 6, 1, 0, 1, 1]).unwrap();
        assert_eq!(packed.len(), 24);
        assert_eq!((packed[2] >> 1) & 0x7F, 8);
        assert_eq!(((packed[2] & 0x01) << 5) | (packed[3] >> 3), 6);
        assert_eq!(packed[4] >> 4, 1);
    }

    #[test]
    fn base64_encoding_matches_rfc4648() {
        assert_eq!(encode_base64(b""), "");
        assert_eq!(encode_base64(b"f"), "Zg==");
        assert_eq!(encode_base64(b"fo"), "Zm8=");
        assert_eq!(encode_base64(b"foo"), "Zm9v");
        assert_eq!(encode_base64(&[0x11, 0x90]), "EZA=");
    }

    #[test]
    fn pgs_sup_framing_wraps_raw_segments_and_passes_through_existing_sup() {
        let raw_pgs = [0x16u8, 0x00, 0x02, 0xAA, 0xBB, 0x80, 0x00, 0x00];
        let mut out = Vec::new();
        append_pgs_sup_segments(&mut out, &raw_pgs, 90_000, 90_000);
        assert_eq!(&out[0..2], b"PG");
        assert_eq!(u32::from_be_bytes(out[2..6].try_into().unwrap()), 90_000);
        assert_eq!(out[10], 0x16);
        assert_eq!(u16::from_be_bytes([out[11], out[12]]), 2);
        assert_eq!(&out[13..15], &[0xAA, 0xBB]);
        assert_eq!(&out[15..17], b"PG");
        assert_eq!(out[25], 0x80);

        let mut pass = Vec::new();
        append_pgs_sup_segments(&mut pass, &out, 123, 123);
        assert_eq!(pass, out);
    }

    #[test]
    fn ass_plain_text_strips_override_tags_and_newlines() {
        let mkv_pkt = "12,0,Default,,0,0,0,,{\\an8\\i1}Hello\\N{\\r}World\\h!";
        assert_eq!(ass_packet_to_plain_text(mkv_pkt), "Hello\nWorld !");
    }

    #[test]
    fn end_to_end_remux_jobs_on_ffmpeg_synthetic_mkv_and_mp4() {
        // Skip only if CLI `ffmpeg` is not installed in the test environment.
        let has_ffmpeg = Command::new("ffmpeg")
            .arg("-version")
            .output()
            .map(|o| o.status.success())
            .unwrap_or(false);
        if !has_ffmpeg {
            return;
        }

        let mkv_path = temp_test_path("fixture", "mkv");
        let sub_path = temp_test_path("fixture", "srt");
        std::fs::write(
            &sub_path,
            "1\n00:00:00,500 --> 00:00:02,500\nHello Rust Remux\n\n2\n00:00:04,000 --> 00:00:06,000\nSecond Cue\n",
        )
        .unwrap();

        let status = Command::new("ffmpeg")
            .args([
                "-y",
                "-f", "lavfi", "-i", "testsrc=duration=6:size=320x240:rate=24",
                "-f", "lavfi", "-i", "sine=frequency=440:duration=6:sample_rate=48000",
                "-f", "lavfi", "-i", "sine=frequency=880:duration=6:sample_rate=48000",
                "-i",
            ])
            .arg(&sub_path)
            .args([
                "-map", "0:v:0",
                "-map", "1:a:0",
                "-map", "2:a:0",
                "-map", "3:s:0",
                "-c:v", "libx264", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
                "-c:a:0", "aac", "-b:a:0", "128k",
                "-c:a:1", "ac3", "-b:a:1", "192k",
                "-c:s", "srt",
            ])
            .arg(&mkv_path)
            .output()
            .expect("run ffmpeg fixture generator");
        let _ = std::fs::remove_file(&sub_path);
        if !status.status.success() {
            let _ = std::fs::remove_file(&mkv_path);
            panic!(
                "ffmpeg fixture failed: {}",
                String::from_utf8_lossy(&status.stderr)
            );
        }

        let cancel = Arc::new(CancelState::new());
        let mkv_str = mkv_path.to_string_lossy().into_owned();

        // 1. build_index
        let (idx_res, idx_val) = run_build_index(
            &BuildIndexSpec {
                job_id: "idx-1".to_string(),
                input_url: mkv_str.clone(),
                grid_ms: 2_000,
                ..Default::default()
            },
            None,
            &cancel,
        );
        assert!(idx_res.ok, "build_index failed: {:?}", idx_res);
        let idx: BuildIndexResult = serde_json::from_value(idx_val.unwrap()).unwrap();
        assert_eq!(idx.container, "mkv");
        assert!(idx.video_track.is_some());
        assert_eq!(idx.audio_tracks.len(), 2);
        assert_eq!(idx.subtitle_tracks.len(), 1);
        assert!(idx.segments.len() >= 2, "expected >=2 segments, got {}", idx.segments.len());

        // 2. remux_init (video + audio)
        let init_tmp = temp_test_path("init", "mp4");
        let init_f = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&init_tmp)
            .unwrap();
        let mut init_r = init_f.try_clone().unwrap();
        let _ = std::fs::remove_file(&init_tmp);
        let mut init_out = JobOutput::File(init_f);
        let (init_res, _) = run_remux_init(
            &RemuxInitSpec {
                job_id: "init-v".to_string(),
                input_url: mkv_str.clone(),
                stream_index: idx.video_stream_index,
                track_id: 1,
                ..Default::default()
            },
            None,
            &mut init_out,
            &cancel,
        );
        assert!(init_res.ok, "remux_init video failed: {:?}", init_res);
        init_r.seek(SeekFrom::Start(0)).unwrap();
        let mut init_bytes = Vec::new();
        init_r.read_to_end(&mut init_bytes).unwrap();
        assert!(find_box(&init_bytes, b"ftyp").is_some());
        assert!(find_box(&init_bytes, b"moov").is_some());

        // 3. remux_segment directly into ArenaFile (video)
        let arena_tmp = temp_test_path("arena", "bin");
        let arena_w = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&arena_tmp)
            .unwrap();
        let mut arena_r = arena_w.try_clone().unwrap();
        let _ = std::fs::remove_file(&arena_tmp);
        let seg0 = &idx.segments[0];
        let (seg_res, seg_val) = run_remux_segment(
            &RemuxSegmentSpec {
                job_id: "seg-v0".to_string(),
                input_url: mkv_str.clone(),
                stream_index: idx.video_stream_index,
                track_id: 1,
                start_ms: seg0.start_ms,
                end_ms: seg0.end_ms,
                sequence_number: 1,
                ..Default::default()
            },
            None,
            None,
            Some(arena_w),
            &cancel,
        );
        assert!(seg_res.ok, "remux_segment video failed: {:?}", seg_res);
        let seg_meta: RemuxSegmentResult = serde_json::from_value(seg_val.unwrap()).unwrap();
        assert!(seg_meta.bytes_written > 0 && seg_meta.sample_count > 0);
        arena_r.seek(SeekFrom::Start(0)).unwrap();
        let mut seg_bytes = vec![0u8; seg_meta.bytes_written as usize];
        arena_r.read_exact(&mut seg_bytes).unwrap();
        assert!(find_box(&seg_bytes, b"styp").is_some());
        assert!(find_box(&seg_bytes, b"moof").is_some());
        assert!(find_box(&seg_bytes, b"mdat").is_some());

        // 4. remux_raw_audio (AC-3 track -> GBRA v1) into ArenaFile
        let ac3_stream = idx
            .audio_tracks
            .iter()
            .find(|a| a.codec == "ac3")
            .expect("ac3 track")
            .stream_index;
        let gbra_tmp = temp_test_path("gbra", "bin");
        let gbra_w = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&gbra_tmp)
            .unwrap();
        let mut gbra_r = gbra_w.try_clone().unwrap();
        let _ = std::fs::remove_file(&gbra_tmp);
        let (gbra_res, gbra_val) = run_remux_raw_audio(
            &RemuxRawAudioSpec {
                job_id: "gbra-0".to_string(),
                input_url: mkv_str.clone(),
                stream_index: ac3_stream,
                start_ms: seg0.start_ms,
                end_ms: seg0.end_ms,
                ..Default::default()
            },
            None,
            None,
            Some(gbra_w),
            &cancel,
        );
        assert!(gbra_res.ok, "remux_raw_audio failed: {:?}", gbra_res);
        let gbra_meta: RemuxRawAudioResult = serde_json::from_value(gbra_val.unwrap()).unwrap();
        assert_eq!(gbra_meta.codec_id, GBRA_CODEC_AC3);
        assert!(gbra_meta.packet_count > 0);
        gbra_r.seek(SeekFrom::Start(0)).unwrap();
        let mut gbra_bytes = vec![0u8; gbra_meta.bytes_written as usize];
        gbra_r.read_exact(&mut gbra_bytes).unwrap();
        assert_eq!(&gbra_bytes[0..4], b"GBRA");
        assert_eq!(gbra_bytes[4], 1);
        assert_eq!(gbra_bytes[5], GBRA_CODEC_AC3);

        // 5. extract_text_subs -> WebVTT
        let vtt_tmp = temp_test_path("sub", "vtt");
        let vtt_f = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&vtt_tmp)
            .unwrap();
        let mut vtt_r = vtt_f.try_clone().unwrap();
        let _ = std::fs::remove_file(&vtt_tmp);
        let mut vtt_out = JobOutput::File(vtt_f);
        let (sub_res, sub_val) = run_extract_text_subs(
            &ExtractTextSubsSpec {
                job_id: "sub-vtt".to_string(),
                input_url: mkv_str,
                stream_index: idx.subtitle_tracks[0].stream_index,
                output_format: "vtt".to_string(),
                ..Default::default()
            },
            None,
            &mut vtt_out,
            &cancel,
        );
        assert!(sub_res.ok, "extract_text_subs failed: {:?}", sub_res);
        let sub_meta: ExtractTextSubsResult = serde_json::from_value(sub_val.unwrap()).unwrap();
        assert_eq!(sub_meta.format, "vtt");
        assert_eq!(sub_meta.cue_count, 2);
        vtt_r.seek(SeekFrom::Start(0)).unwrap();
        let mut vtt_text = String::new();
        vtt_r.read_to_string(&mut vtt_text).unwrap();
        assert!(vtt_text.starts_with("WEBVTT\n\n"));
        assert!(vtt_text.contains("Hello Rust Remux"));

        let _ = std::fs::remove_file(&mkv_path);
    }
}
