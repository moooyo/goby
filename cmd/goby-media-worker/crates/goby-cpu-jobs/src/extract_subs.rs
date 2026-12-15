use std::collections::{HashMap, HashSet};
use std::ffi::CStr;
use std::fs::File;
use std::io::{self, Write};
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Deserializer};

use goby_helper_wire::{CancelState, JobResult, JobStartPayload, WireError};
use goby_libav::{
    av_err_eof, av_err_string, av_nopts, ffi, rational, to_cstring, AvFormatInput, AvPacket,
};

/// Binary stream record kind for a complete extracted subtitle track payload.
pub const RECORD_KIND_SUBTITLE: u8 = 1;

/// Binary stream record kind for an embedded font / container attachment payload.
pub const RECORD_KIND_ATTACHMENT: u8 = 2;

/// Hard per-subtitle-stream memory cap (32 MiB) to accommodate full-length
/// Blu-ray PGS bitmap tracks while preventing OOM on malformed inputs.
const MAX_SUBTITLE_STREAM_BYTES: usize = 32 * 1024 * 1024;

/// Hard per-attachment memory cap (32 MiB) matching Goby's Go-side attachment limit.
const MAX_ATTACHMENT_BYTES: usize = 32 * 1024 * 1024;

/// Fallback cue display duration when a container packet omits duration.
const DEFAULT_CUE_DURATION_MS: i64 = 2_000;

fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
pub struct ExtractSubsSpec {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub stream_indices: Vec<i32>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub extract_attachments: bool,
}

pub fn parse_extract_subs_spec(spec: serde_json::Value) -> Result<ExtractSubsSpec, WireError> {
    if spec.is_null() {
        return Err(WireError::Io(io::Error::new(
            io::ErrorKind::InvalidData,
            "empty extract_subs spec",
        )));
    }
    Ok(serde_json::from_value(spec)?)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum SubFormat {
    Ass,
    Ssa,
    Srt,
    WebVtt,
    Pgs,
    VobSub,
}

impl SubFormat {
    fn from_codec_id(id: ffi::AVCodecID) -> Option<Self> {
        match id {
            ffi::AV_CODEC_ID_ASS => Some(SubFormat::Ass),
            ffi::AV_CODEC_ID_SSA => Some(SubFormat::Ssa),
            ffi::AV_CODEC_ID_WEBVTT => Some(SubFormat::WebVtt),
            ffi::AV_CODEC_ID_SUBRIP
            | ffi::AV_CODEC_ID_SRT
            | ffi::AV_CODEC_ID_TEXT
            | ffi::AV_CODEC_ID_MOV_TEXT => Some(SubFormat::Srt),
            ffi::AV_CODEC_ID_HDMV_PGS_SUBTITLE => Some(SubFormat::Pgs),
            ffi::AV_CODEC_ID_DVD_SUBTITLE => Some(SubFormat::VobSub),
            _ => None,
        }
    }

    fn codec_name(self) -> &'static str {
        match self {
            SubFormat::Ass => "ass",
            SubFormat::Ssa => "ssa",
            SubFormat::Srt => "subrip",
            SubFormat::WebVtt => "webvtt",
            SubFormat::Pgs => "pgs",
            SubFormat::VobSub => "vobsub",
        }
    }
}

struct SubTrackCollector {
    stream_index: i32,
    codec_id: ffi::AVCodecID,
    format: SubFormat,
    time_base: ffi::AVRational,
    cue_index: u32,
    buf: Vec<u8>,
    capped: bool,
}

impl SubTrackCollector {
    fn new(
        stream_index: i32,
        codec_id: ffi::AVCodecID,
        format: SubFormat,
        time_base: ffi::AVRational,
        extradata: &[u8],
    ) -> Self {
        let mut buf = Vec::with_capacity(4096);
        match format {
            SubFormat::Ass | SubFormat::Ssa => {
                let trimmed = trim_trailing_nuls(extradata);
                if !trimmed.is_empty() {
                    let take = trimmed.len().min(MAX_SUBTITLE_STREAM_BYTES);
                    buf.extend_from_slice(&trimmed[..take]);
                    if !buf.ends_with(b"\n") && buf.len() < MAX_SUBTITLE_STREAM_BYTES {
                        buf.push(b'\n');
                    }
                } else {
                    let fallback = b"[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n";
                    buf.extend_from_slice(fallback);
                }
            }
            SubFormat::WebVtt => {
                buf.extend_from_slice(b"WEBVTT\n\n");
            }
            SubFormat::VobSub => {
                let (width, height, palette) = parse_vobsub_extradata(extradata);
                write_gvob_header(&mut buf, width, height, &palette);
            }
            SubFormat::Srt | SubFormat::Pgs => {}
        }
        Self {
            stream_index,
            codec_id,
            format,
            time_base,
            cue_index: 0,
            buf,
            capped: false,
        }
    }

    fn append_bytes(&mut self, data: &[u8]) {
        if self.capped || data.is_empty() {
            return;
        }
        if self.buf.len().saturating_add(data.len()) > MAX_SUBTITLE_STREAM_BYTES {
            self.capped = true;
            return;
        }
        self.buf.extend_from_slice(data);
    }

    fn push_packet(&mut self, raw: &[u8], start_ms: i64, end_ms: i64) {
        if self.capped {
            return;
        }
        let payload = if self.codec_id == ffi::AV_CODEC_ID_MOV_TEXT && raw.len() >= 2 {
            let text_len = u16::from_be_bytes([raw[0], raw[1]]) as usize;
            if 2 + text_len <= raw.len() {
                &raw[2..2 + text_len]
            } else {
                raw
            }
        } else {
            raw
        };

        let trimmed = trim_trailing_nuls(payload);
        let text = String::from_utf8_lossy(trimmed);
        let cleaned = text.trim_matches(|c| c == '\r' || c == '\n');
        if cleaned.is_empty() {
            return;
        }

        self.cue_index = self.cue_index.saturating_add(1);
        match self.format {
            SubFormat::Ass | SubFormat::Ssa => {
                let line = format_ass_dialogue_line(cleaned, start_ms, end_ms);
                self.append_bytes(line.as_bytes());
            }
            SubFormat::Srt => {
                let cue = format!(
                    "{}\n{} --> {}\n{}\n\n",
                    self.cue_index,
                    format_srt_timestamp(start_ms),
                    format_srt_timestamp(end_ms),
                    cleaned
                );
                self.append_bytes(cue.as_bytes());
            }
            SubFormat::WebVtt => {
                let cue = format!(
                    "{} --> {}\n{}\n\n",
                    format_vtt_timestamp(start_ms),
                    format_vtt_timestamp(end_ms),
                    cleaned
                );
                self.append_bytes(cue.as_bytes());
            }
            SubFormat::Pgs | SubFormat::VobSub => {}
        }
    }

    /// Frames one container PGS packet (MKV/M2TS/MP4) into standard Blu-ray
    /// `.sup` segments (`"PG"` + 4B BE 90 kHz PTS + 4B BE 90 kHz DTS +
    /// `[1B type][2B BE len][payload]`). Packets that are already `.sup`-framed
    /// are passed through verbatim.
    fn push_pgs_packet(&mut self, raw: &[u8], pts_90k: u32, dts_90k: u32) {
        if self.capped || raw.is_empty() {
            return;
        }
        if is_already_sup_framed(raw) {
            self.append_bytes(raw);
            return;
        }
        let mut framed = Vec::with_capacity(raw.len() + 32);
        append_sup_segments(&mut framed, raw, pts_90k, dts_90k);
        self.append_bytes(&framed);
    }

    /// Appends one DVD SPU packet into the self-contained `GVOB` v1 container
    /// (`[8B BE pts_ms][4B BE duration_ms][4B BE spu_len][spu_data]`) and
    /// updates the header cue_count at bytes [57..61].
    fn push_vobsub_packet(&mut self, raw: &[u8], pts_ms: i64, duration_ms: u32) {
        if self.capped || raw.is_empty() || raw.len() > (u32::MAX as usize) {
            return;
        }
        let need = 8 + 4 + 4 + raw.len();
        if self.buf.len().saturating_add(need) > MAX_SUBTITLE_STREAM_BYTES {
            self.capped = true;
            return;
        }
        self.buf.extend_from_slice(&pts_ms.to_be_bytes());
        self.buf.extend_from_slice(&duration_ms.to_be_bytes());
        self.buf.extend_from_slice(&(raw.len() as u32).to_be_bytes());
        self.buf.extend_from_slice(raw);
        self.cue_index = self.cue_index.saturating_add(1);
        if self.buf.len() >= GVOB_HEADER_LEN {
            self.buf[57..61].copy_from_slice(&self.cue_index.to_be_bytes());
        }
    }
}

/// Fixed byte length of the `GVOB` v1 binary header:
/// `"GVOB"` (4) + version (1) + width (2) + height (2) + 16*RGB palette (48) + cue_count (4) = 61 bytes.
pub const GVOB_HEADER_LEN: usize = 61;

fn default_vobsub_palette() -> [[u8; 3]; 16] {
    [
        [0x00, 0x00, 0x00],
        [0xFF, 0xFF, 0xFF],
        [0x10, 0x10, 0x10],
        [0xEB, 0xEB, 0xEB],
        [0x80, 0x80, 0x80],
        [0xC0, 0xC0, 0xC0],
        [0x40, 0x40, 0x40],
        [0xFF, 0xFF, 0x00],
        [0x00, 0x00, 0x00],
        [0xFF, 0xFF, 0xFF],
        [0x20, 0x20, 0x20],
        [0xD0, 0xD0, 0xD0],
        [0x60, 0x60, 0x60],
        [0xA0, 0xA0, 0xA0],
        [0xE0, 0xE0, 0x00],
        [0xFF, 0xFF, 0xFF],
    ]
}

pub fn parse_vobsub_extradata(extradata: &[u8]) -> (u16, u16, [[u8; 3]; 16]) {
    let mut width: u16 = 720;
    let mut height: u16 = 480;
    let mut palette = default_vobsub_palette();

    let text = String::from_utf8_lossy(trim_trailing_nuls(extradata));
    for line in text.lines() {
        let trimmed = line.trim();
        if let Some(rest) = trimmed.strip_prefix("size:") {
            let dims = rest.trim();
            if let Some((w_str, h_str)) = dims.split_once('x').or_else(|| dims.split_once('X')) {
                if let (Ok(w), Ok(h)) = (w_str.trim().parse::<u16>(), h_str.trim().parse::<u16>()) {
                    if w > 0 && h > 0 && w <= 4096 && h <= 4096 {
                        width = w;
                        height = h;
                    }
                }
            }
        } else if let Some(rest) = trimmed.strip_prefix("palette:") {
            for (i, token) in rest.split(',').take(16).enumerate() {
                let hex = token.trim().trim_start_matches("0x").trim_start_matches("0X");
                if hex.len() == 6 {
                    if let Ok(v) = u32::from_str_radix(hex, 16) {
                        palette[i] = [((v >> 16) & 0xFF) as u8, ((v >> 8) & 0xFF) as u8, (v & 0xFF) as u8];
                    }
                }
            }
        }
    }

    (width, height, palette)
}

pub fn write_gvob_header(buf: &mut Vec<u8>, width: u16, height: u16, palette: &[[u8; 3]; 16]) {
    buf.extend_from_slice(b"GVOB");
    buf.push(1u8);
    buf.extend_from_slice(&width.to_be_bytes());
    buf.extend_from_slice(&height.to_be_bytes());
    for rgb in palette {
        buf.extend_from_slice(rgb);
    }
    buf.extend_from_slice(&0u32.to_be_bytes()); // cue_count placeholder at [57..61]
}

fn is_already_sup_framed(raw: &[u8]) -> bool {
    if raw.len() < 13 || &raw[0..2] != b"PG" {
        return false;
    }
    let seg_len = u16::from_be_bytes([raw[11], raw[12]]) as usize;
    13 + seg_len <= raw.len()
}

pub fn append_sup_segments(out: &mut Vec<u8>, raw: &[u8], pts_90k: u32, dts_90k: u32) {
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

fn trim_trailing_nuls(data: &[u8]) -> &[u8] {
    let mut end = data.len();
    while end > 0 && data[end - 1] == 0 {
        end -= 1;
    }
    &data[..end]
}

/// Formats milliseconds as SRT timestamp `HH:MM:SS,mmm`.
pub fn format_srt_timestamp(ms: i64) -> String {
    let clamped = ms.max(0) as u64;
    let hours = clamped / 3_600_000;
    let mins = (clamped % 3_600_000) / 60_000;
    let secs = (clamped % 60_000) / 1_000;
    let millis = clamped % 1_000;
    format!("{:02}:{:02}:{:02},{:03}", hours, mins, secs, millis)
}

/// Formats milliseconds as WebVTT timestamp `HH:MM:SS.mmm`.
pub fn format_vtt_timestamp(ms: i64) -> String {
    let clamped = ms.max(0) as u64;
    let hours = clamped / 3_600_000;
    let mins = (clamped % 3_600_000) / 60_000;
    let secs = (clamped % 60_000) / 1_000;
    let millis = clamped % 1_000;
    format!("{:02}:{:02}:{:02}.{:03}", hours, mins, secs, millis)
}

/// Formats milliseconds as ASS/SSA timestamp `H:MM:SS.cc` (centiseconds).
pub fn format_ass_timestamp(ms: i64) -> String {
    let clamped = ms.max(0) as u64;
    let cs_total = clamped / 10;
    let hours = cs_total / 360_000;
    let mins = (cs_total % 360_000) / 6_000;
    let secs = (cs_total % 6_000) / 100;
    let cs = cs_total % 100;
    format!("{}:{:02}:{:02}.{:02}", hours, mins, secs, cs)
}

/// Formats one ASS/SSA packet into a complete `Dialogue:` line ending with `\n`.
/// If the packet already begins with `Dialogue:` or `Comment:`, it is passed through.
/// Otherwise Matroska-style `ReadOrder,Layer,Style,Name,MarginL,MarginR,MarginV,Effect,Text`
/// packets are converted into standard ASS `Dialogue: Layer,Start,End,Style,...`.
pub fn format_ass_dialogue_line(packet_text: &str, start_ms: i64, end_ms: i64) -> String {
    let trimmed = packet_text.trim_matches(|c| c == '\r' || c == '\n');
    let lower_prefix = trimmed.get(..9).unwrap_or("");
    if lower_prefix.eq_ignore_ascii_case("dialogue:")
        || trimmed
            .get(..8)
            .map(|p| p.eq_ignore_ascii_case("comment:"))
            .unwrap_or(false)
    {
        return format!("{}\n", trimmed);
    }

    let start = format_ass_timestamp(start_ms);
    let end = format_ass_timestamp(end_ms);

    // Matroska ASS packet layout: ReadOrder,Layer,Style,Name,MarginL,MarginR,MarginV,Effect,Text
    if let Some((_read_order, after_order)) = trimmed.split_once(',') {
        if let Some((layer, rest)) = after_order.split_once(',') {
            return format!(
                "Dialogue: {},{},{},{}\n",
                layer.trim(),
                start,
                end,
                rest
            );
        }
    }

    format!("Dialogue: 0,{},{},Default,,0,0,0,,{}\n", start, end, trimmed)
}

/// Encodes a complete subtitle stream record to `w`:
/// `[1B kind=1][4B BE stream_index][2B BE codec_len][codec][4B BE data_len][data]`.
pub fn write_subtitle_record<W: Write>(
    w: &mut W,
    stream_index: i32,
    codec: &str,
    data: &[u8],
) -> io::Result<()> {
    let codec_bytes = codec.as_bytes();
    if codec_bytes.len() > u16::MAX as usize {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "subtitle codec name exceeds 65535 bytes",
        ));
    }
    if data.len() > u32::MAX as usize {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "subtitle payload exceeds 4 GiB",
        ));
    }

    w.write_all(&[RECORD_KIND_SUBTITLE])?;
    w.write_all(&stream_index.to_be_bytes())?;
    w.write_all(&(codec_bytes.len() as u16).to_be_bytes())?;
    w.write_all(codec_bytes)?;
    w.write_all(&(data.len() as u32).to_be_bytes())?;
    w.write_all(data)?;
    Ok(())
}

/// Encodes an embedded attachment record to `w`:
/// `[1B kind=2][4B BE stream_index][2B BE filename_len][filename][2B BE mime_len][mime][4B BE data_len][data]`.
pub fn write_attachment_record<W: Write>(
    w: &mut W,
    stream_index: i32,
    filename: &str,
    mime: &str,
    data: &[u8],
) -> io::Result<()> {
    let name_bytes = filename.as_bytes();
    let mime_bytes = mime.as_bytes();
    if name_bytes.len() > u16::MAX as usize || mime_bytes.len() > u16::MAX as usize {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "attachment metadata exceeds 65535 bytes",
        ));
    }
    if data.len() > u32::MAX as usize {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "attachment payload exceeds 4 GiB",
        ));
    }

    w.write_all(&[RECORD_KIND_ATTACHMENT])?;
    w.write_all(&stream_index.to_be_bytes())?;
    w.write_all(&(name_bytes.len() as u16).to_be_bytes())?;
    w.write_all(name_bytes)?;
    w.write_all(&(mime_bytes.len() as u16).to_be_bytes())?;
    w.write_all(mime_bytes)?;
    w.write_all(&(data.len() as u32).to_be_bytes())?;
    w.write_all(data)?;
    Ok(())
}

fn read_dict_string(dict: *const ffi::AVDictionary, key: &str) -> Option<String> {
    if dict.is_null() {
        return None;
    }
    let key_cstr = to_cstring(key)?;
    let entry = unsafe { ffi::av_dict_get(dict, key_cstr.as_ptr(), ptr::null(), 0) };
    if entry.is_null() {
        return None;
    }
    let val_ptr = unsafe { (*entry).value };
    if val_ptr.is_null() {
        return None;
    }
    let val = unsafe { CStr::from_ptr(val_ptr) }
        .to_string_lossy()
        .trim()
        .to_string();
    if val.is_empty() {
        None
    } else {
        Some(val)
    }
}

fn infer_font_mime(filename: &str) -> &'static str {
    let lower = filename.to_ascii_lowercase();
    if lower.ends_with(".ttf") {
        "font/ttf"
    } else if lower.ends_with(".otf") {
        "font/otf"
    } else if lower.ends_with(".ttc") {
        "font/collection"
    } else if lower.ends_with(".woff") {
        "font/woff"
    } else if lower.ends_with(".woff2") {
        "font/woff2"
    } else {
        "application/octet-stream"
    }
}

// Matroska declares its tracks and font attachments in the header. Text
// extraction needs no decoded video or audio. Keep full discovery for bitmap
// tracks, missing codec private data, invalid indices and other containers.
fn has_text_track_headers(input: &mut AvFormatInput, indices: &[i32]) -> bool {
    let fmt = unsafe { &*input.as_mut_ptr() };
    if fmt.iformat.is_null() || fmt.streams.is_null() || fmt.nb_streams == 0 {
        return false;
    }
    let name = unsafe { (*fmt.iformat).name };
    if name.is_null() || unsafe { CStr::from_ptr(name) }.to_bytes() != b"matroska,webm" {
        return false;
    }
    indices.iter().all(|&idx| {
        if idx < 0 || idx as u32 >= fmt.nb_streams {
            return false;
        }
        let Some(stream) = (unsafe { (*fmt.streams.add(idx as usize)).as_ref() }) else {
            return false;
        };
        let Some(par) = (unsafe { stream.codecpar.as_ref() }) else {
            return false;
        };
        if par.codec_type != ffi::AVMEDIA_TYPE_SUBTITLE
            || stream.time_base.num <= 0
            || stream.time_base.den <= 0
        {
            return false;
        }
        match SubFormat::from_codec_id(par.codec_id) {
            Some(SubFormat::Ass | SubFormat::Ssa) => {
                par.extradata_size > 0 && !par.extradata.is_null()
            }
            Some(SubFormat::Srt | SubFormat::WebVtt) => true,
            _ => false,
        }
    })
}

/// Extracts requested embedded text subtitle streams and optional font attachments
/// in a single sequential libavformat pass over `in_file` (or `spec.input_url`),
/// writing length-prefixed binary records directly to `out_file`.
pub fn run_extract_subs(
    spec: &ExtractSubsSpec,
    in_file: Option<File>,
    mut out_file: File,
    cancel: &Arc<CancelState>,
) -> JobResult {
    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(0);
    }

    let open_job = JobStartPayload {
        job_id: spec.job_id.clone(),
        input_mode: if in_file.is_some() {
            "demux_stream".to_string()
        } else if spec.input_url.starts_with("http://") || spec.input_url.starts_with("https://") {
            "range_url".to_string()
        } else {
            "local_file".to_string()
        },
        input_url: spec.input_url.clone(),
        input_format: spec.input_format.clone(),
        ..Default::default()
    };

    let mut ifmt = match AvFormatInput::open_headers(&open_job, in_file, cancel) {
        Ok(i) => i,
        Err(res) => return res,
    };

    if !has_text_track_headers(&mut ifmt, &spec.stream_indices) {
        if let Err(res) = ifmt.find_stream_info() {
            return res;
        }
    }
    let fmt_ptr = ifmt.as_mut_ptr();
    let nb_streams = unsafe { (*fmt_ptr).nb_streams };
    let mut emitted_count: i64 = 0;

    // 1. Emit embedded attachment streams (fonts) first while header metadata is hot.
    if spec.extract_attachments {
        for idx in 0..nb_streams {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(emitted_count);
            }
            let st = unsafe { *(*fmt_ptr).streams.add(idx as usize) };
            if st.is_null() {
                continue;
            }
            let par = unsafe { (*st).codecpar };
            if par.is_null() || unsafe { (*par).codec_type } != ffi::AVMEDIA_TYPE_ATTACHMENT {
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

            let Some(filename) = read_dict_string(unsafe { (*st).metadata }, "filename") else {
                continue;
            };
            let mime = read_dict_string(unsafe { (*st).metadata }, "mimetype")
                .unwrap_or_else(|| infer_font_mime(&filename).to_string());
            let data = unsafe { std::slice::from_raw_parts(extradata, extradata_size as usize) };

            if let Err(e) =
                write_attachment_record(&mut out_file, idx as i32, &filename, &mime, data)
            {
                if cancel.is_canceled_or_shutdown() {
                    return JobResult::canceled(emitted_count);
                }
                return JobResult::error(
                    "output_write_failed",
                    true,
                    format!("failed to write attachment record: {}", e),
                );
            }
            emitted_count += 1;
        }
    }

    // 2. Plan text subtitle collectors for requested stream indices.
    let mut ordered_indices = Vec::with_capacity(spec.stream_indices.len());
    let mut seen_indices = HashSet::with_capacity(spec.stream_indices.len());
    let mut collectors: HashMap<i32, SubTrackCollector> = HashMap::new();

    for &idx in &spec.stream_indices {
        if idx < 0 || (idx as u32) >= nb_streams || !seen_indices.insert(idx) {
            continue;
        }
        let st = unsafe { *(*fmt_ptr).streams.add(idx as usize) };
        if st.is_null() {
            continue;
        }
        let par = unsafe { (*st).codecpar };
        if par.is_null() || unsafe { (*par).codec_type } != ffi::AVMEDIA_TYPE_SUBTITLE {
            continue;
        }
        let codec_id = unsafe { (*par).codec_id };
        let Some(sub_fmt) = SubFormat::from_codec_id(codec_id) else {
            continue;
        };

        let extradata_slice = unsafe {
            if !(*par).extradata.is_null() && (*par).extradata_size > 0 {
                std::slice::from_raw_parts((*par).extradata, (*par).extradata_size as usize)
            } else {
                &[]
            }
        };
        let time_base = unsafe { (*st).time_base };
        ordered_indices.push(idx);
        collectors.insert(
            idx,
            SubTrackCollector::new(idx, codec_id, sub_fmt, time_base, extradata_slice),
        );
    }

    // Discard all non-target streams so demuxers skip video/audio packet copies.
    for idx in 0..nb_streams {
        let st = unsafe { *(*fmt_ptr).streams.add(idx as usize) };
        if !st.is_null() && !collectors.contains_key(&(idx as i32)) {
            unsafe {
                (*st).discard = ffi::AVDISCARD_ALL;
            }
        }
    }

    // 3. Single sequential av_read_frame pass collecting subtitle packets.
    if !collectors.is_empty() {
        let Some(mut pkt) = AvPacket::alloc() else {
            return JobResult::error("oom", false, "failed to allocate AVPacket");
        };
        let nopts = av_nopts();
        let ms_tb = rational(1, 1000);
        let tb_90k = rational(1, 90_000);

        loop {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(emitted_count);
            }
            let rc = unsafe { ffi::av_read_frame(fmt_ptr, pkt.as_mut_ptr()) };
            if rc < 0 {
                if rc == av_err_eof() {
                    break;
                }
                if cancel.is_canceled_or_shutdown() {
                    return JobResult::canceled(emitted_count);
                }
                return JobResult::error(
                    "demux_failed",
                    true,
                    format!("av_read_frame failed during subtitle extract: {}", av_err_string(rc)),
                );
            }

            let stream_idx = unsafe { (*pkt.as_ptr()).stream_index };
            if let Some(col) = collectors.get_mut(&stream_idx) {
                let (data_ptr, data_size, pts, dts, dur) = unsafe {
                    let p = &*pkt.as_ptr();
                    (p.data, p.size, p.pts, p.dts, p.duration)
                };
                if !data_ptr.is_null() && data_size > 0 {
                    let raw = unsafe { std::slice::from_raw_parts(data_ptr, data_size as usize) };
                    let raw_ts = if pts != nopts {
                        pts
                    } else if dts != nopts {
                        dts
                    } else {
                        0
                    };
                    if col.format == SubFormat::Pgs {
                        let pts_90k = if col.time_base.den > 0 {
                            unsafe { ffi::av_rescale_q(raw_ts, col.time_base, tb_90k) }.max(0) as u32
                        } else {
                            0
                        };
                        let raw_dts = if dts != nopts { dts } else { raw_ts };
                        let dts_90k = if col.time_base.den > 0 {
                            unsafe { ffi::av_rescale_q(raw_dts, col.time_base, tb_90k) }.max(0) as u32
                        } else {
                            pts_90k
                        };
                        col.push_pgs_packet(raw, pts_90k, dts_90k);
                    } else if col.format == SubFormat::VobSub {
                        let start_ms = if col.time_base.den > 0 {
                            unsafe { ffi::av_rescale_q(raw_ts, col.time_base, ms_tb) }.max(0)
                        } else {
                            0
                        };
                        let dur_ms = if dur > 0 && col.time_base.den > 0 {
                            let d = unsafe { ffi::av_rescale_q(dur, col.time_base, ms_tb) };
                            if d > 0 {
                                d.min(u32::MAX as i64) as u32
                            } else {
                                0
                            }
                        } else {
                            0
                        };
                        col.push_vobsub_packet(raw, start_ms, dur_ms);
                    } else {
                        let start_ms = if col.time_base.den > 0 {
                            unsafe { ffi::av_rescale_q(raw_ts, col.time_base, ms_tb) }.max(0)
                        } else {
                            0
                        };
                        let dur_ms = if dur > 0 && col.time_base.den > 0 {
                            unsafe { ffi::av_rescale_q(dur, col.time_base, ms_tb) }.max(1)
                        } else {
                            DEFAULT_CUE_DURATION_MS
                        };
                        let end_ms = start_ms.saturating_add(dur_ms);
                        col.push_packet(raw, start_ms, end_ms);
                    }
                }
            }
            pkt.unref();
        }
    }

    // 4. Emit collected subtitle stream records in deterministic requested order.
    for idx in ordered_indices {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(emitted_count);
        }
        if let Some(col) = collectors.get(&idx) {
            if col.buf.is_empty() || (col.format == SubFormat::VobSub && col.cue_index == 0) {
                continue;
            }
            if let Err(e) = write_subtitle_record(
                &mut out_file,
                col.stream_index,
                col.format.codec_name(),
                &col.buf,
            ) {
                if cancel.is_canceled_or_shutdown() {
                    return JobResult::canceled(emitted_count);
                }
                return JobResult::error(
                    "output_write_failed",
                    true,
                    format!("failed to write subtitle record: {}", e),
                );
            }
            emitted_count += 1;
        }
    }

    if let Err(e) = out_file.flush() {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(emitted_count);
        }
        return JobResult::error(
            "output_write_failed",
            true,
            format!("failed to flush subtitle output stream: {}", e),
        );
    }

    JobResult::success(emitted_count)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn timestamp_formatting_matches_subtitle_specs() {
        assert_eq!(format_srt_timestamp(-50), "00:00:00,000");
        assert_eq!(format_srt_timestamp(0), "00:00:00,000");
        assert_eq!(format_srt_timestamp(3_723_456), "01:02:03,456");

        assert_eq!(format_vtt_timestamp(0), "00:00:00.000");
        assert_eq!(format_vtt_timestamp(3_723_456), "01:02:03.456");

        assert_eq!(format_ass_timestamp(-10), "0:00:00.00");
        assert_eq!(format_ass_timestamp(0), "0:00:00.00");
        assert_eq!(format_ass_timestamp(3_723_456), "1:02:03.45");
    }

    #[test]
    fn ass_dialogue_line_handles_mkv_and_passthrough() {
        let mkv = "12,0,Default,Speaker,0,0,0,,Hello, world!";
        assert_eq!(
            format_ass_dialogue_line(mkv, 1_500, 4_250),
            "Dialogue: 0,0:00:01.50,0:00:04.25,Default,Speaker,0,0,0,,Hello, world!\n"
        );

        let passthrough = "Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Already formatted";
        assert_eq!(
            format_ass_dialogue_line(passthrough, 0, 0),
            "Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Already formatted\n"
        );
    }

    #[test]
    fn binary_record_encoding_matches_go_wire_contract() {
        let mut buf = Vec::new();
        write_attachment_record(&mut buf, 5, "Font.ttf", "font/ttf", b"\x00\x01\x02").unwrap();
        write_subtitle_record(&mut buf, 2, "ass", b"[Script Info]\n").unwrap();

        let mut expected = Vec::new();
        // Attachment record
        expected.push(RECORD_KIND_ATTACHMENT);
        expected.extend_from_slice(&5i32.to_be_bytes());
        expected.extend_from_slice(&(8u16).to_be_bytes());
        expected.extend_from_slice(b"Font.ttf");
        expected.extend_from_slice(&(8u16).to_be_bytes());
        expected.extend_from_slice(b"font/ttf");
        expected.extend_from_slice(&(3u32).to_be_bytes());
        expected.extend_from_slice(b"\x00\x01\x02");
        // Subtitle record
        expected.push(RECORD_KIND_SUBTITLE);
        expected.extend_from_slice(&2i32.to_be_bytes());
        expected.extend_from_slice(&(3u16).to_be_bytes());
        expected.extend_from_slice(b"ass");
        expected.extend_from_slice(&(14u32).to_be_bytes());
        expected.extend_from_slice(b"[Script Info]\n");

        assert_eq!(buf, expected);
    }

    #[test]
    fn pgs_packet_framing_produces_valid_sup_segments() {
        // Two back-to-back MKV PGS segments: PDS (0x14, len 2) + END (0x80, len 0).
        let raw = [0x14u8, 0x00, 0x02, 0x01, 0x00, 0x80, 0x00, 0x00];
        let mut out = Vec::new();
        append_sup_segments(&mut out, &raw, 90_000, 89_500);

        // Segment 1: "PG" + pts(90000) + dts(89500) + [0x14, 0x00, 0x02, 0x01, 0x00] (15 bytes)
        // Segment 2: "PG" + pts(90000) + dts(89500) + [0x80, 0x00, 0x00] (13 bytes)
        assert_eq!(out.len(), 28);
        assert_eq!(&out[0..2], b"PG");
        assert_eq!(u32::from_be_bytes([out[2], out[3], out[4], out[5]]), 90_000);
        assert_eq!(u32::from_be_bytes([out[6], out[7], out[8], out[9]]), 89_500);
        assert_eq!(out[10], 0x14);
        assert_eq!(&out[15..17], b"PG");
        assert_eq!(out[25], 0x80);
        assert!(is_already_sup_framed(&out));
    }

    #[test]
    fn vobsub_gvob_encoding_parses_extradata_and_updates_cue_count() {
        let extra = b"size: 720x576\npalette: 000000, ffffff, 112233, 445566, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000, abcdef\n";
        let (w, h, pal) = parse_vobsub_extradata(extra);
        assert_eq!((w, h), (720, 576));
        assert_eq!(pal[0], [0x00, 0x00, 0x00]);
        assert_eq!(pal[1], [0xFF, 0xFF, 0xFF]);
        assert_eq!(pal[2], [0x11, 0x22, 0x33]);
        assert_eq!(pal[15], [0xAB, 0xCD, 0xEF]);

        let mut col = SubTrackCollector::new(
            4,
            ffi::AV_CODEC_ID_DVD_SUBTITLE,
            SubFormat::VobSub,
            rational(1, 1000),
            extra,
        );
        assert_eq!(col.buf.len(), GVOB_HEADER_LEN);
        assert_eq!(&col.buf[0..4], b"GVOB");
        assert_eq!(col.buf[4], 1);
        assert_eq!(u16::from_be_bytes([col.buf[5], col.buf[6]]), 720);
        assert_eq!(u16::from_be_bytes([col.buf[7], col.buf[8]]), 576);

        col.push_vobsub_packet(&[0x00, 0x0A, 0x00, 0x04, 0xAA, 0xBB], 12_345, 2_500);
        col.push_vobsub_packet(&[0x00, 0x08, 0x00, 0x04, 0xCC], 20_000, 0);
        assert_eq!(u32::from_be_bytes([col.buf[57], col.buf[58], col.buf[59], col.buf[60]]), 2);
        assert_eq!(
            i64::from_be_bytes(col.buf[61..69].try_into().unwrap()),
            12_345
        );
        assert_eq!(
            u32::from_be_bytes(col.buf[69..73].try_into().unwrap()),
            2_500
        );
        assert_eq!(u32::from_be_bytes(col.buf[73..77].try_into().unwrap()), 6);
        assert_eq!(&col.buf[77..83], &[0x00, 0x0A, 0x00, 0x04, 0xAA, 0xBB]);
    }
}
