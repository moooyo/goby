use std::collections::{BTreeSet, HashMap, HashSet};
use std::ffi::CStr;
use std::io::{self, Write};
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::ExtractSubsSpec;
use goby_libav::{
    av_err_eof, av_err_string, av_nopts, ffi, rational, AvFormatInput, AvPacket, OpenInput,
    AVIO_RANDOM_SEEK_BUF_SIZE,
};

use crate::demux_cache::{
    get_or_parse_container, read_exact_at, CachedContainer, FastRemuxError, PreadSource,
};
use crate::http_range::LoopbackRangeSource;
use crate::mkv_demux::{looks_like_ebml, MkvContentEncoding, MkvTrackKind, ParsedMkv};

pub use crate::sub_format::{
    append_pgs_sup_segments as append_sup_segments, format_ass_dialogue_line, format_ass_timestamp,
    format_srt_timestamp, format_vtt_timestamp,
};
use crate::sub_format::{
    is_already_sup_framed, trim_trailing_nuls, unwrap_mov_text_payload, DEFAULT_ASS_HEADER,
    DEFAULT_CUE_DURATION_MS,
};

/// Binary stream record kind for a complete extracted subtitle track payload.
pub const RECORD_KIND_SUBTITLE: u8 = 1;

/// Binary stream record kind for an embedded font / container attachment payload.
pub const RECORD_KIND_ATTACHMENT: u8 = 2;

/// Binary stream record kind for a precomputed PGS window manifest JSON payload.
pub const RECORD_KIND_PGS_MANIFEST: u8 = 3;

/// Binary stream record kind for a precomputed ASS font/codepoint manifest JSON payload.
pub const RECORD_KIND_ASS_FONTS_MANIFEST: u8 = 4;

/// Default deterministic window duration (60s) matching Go's `subtitle.DefaultPGSWindowMS`.
pub const DEFAULT_PGS_WINDOW_MS: i64 = 60_000;

const PGS_SEG_TYPE_PCS: u8 = 0x16;
const PGS_SEG_TYPE_END: u8 = 0x80;
const PGS_COMP_STATE_ACQUISITION_POINT: u8 = 0x40;
const PGS_COMP_STATE_EPOCH_START: u8 = 0x80;

/// Hard per-subtitle-stream memory cap (32 MiB) to accommodate full-length
/// Blu-ray PGS bitmap tracks while preventing OOM on malformed inputs.
const MAX_SUBTITLE_STREAM_BYTES: usize = 32 * 1024 * 1024;

/// Aggregate memory cap (192 MiB) across all subtitle collectors in a single
/// `extract_subs` job so UHD Blu-rays with 20+ PGS tracks cannot OOM the worker.
const MAX_JOB_SUBTITLE_BYTES: usize = 192 * 1024 * 1024;

/// Hard per-attachment memory cap (32 MiB) matching Goby's Go-side attachment limit.
pub(crate) const MAX_ATTACHMENT_BYTES: usize = 32 * 1024 * 1024;

pub fn parse_extract_subs_spec(spec: Option<&RawValue>) -> Result<ExtractSubsSpec, WireError> {
    parse_raw_spec(spec, "extract_subs")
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

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct PgsWindowEntry {
    pub index: usize,
    pub start_ms: i64,
    pub end_ms: i64,
    pub byte_offset: i64,
    pub byte_length: i64,
    pub cue_count: usize,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct PgsWindowManifest {
    pub version: i32,
    pub window_ms: i64,
    pub duration_ms: i64,
    pub total_bytes: i64,
    pub windows: Vec<PgsWindowEntry>,
}

#[derive(Debug, Clone, Copy)]
struct PgsDisplaySet {
    pts_ms: i64,
    start_byte: i64,
    end_byte: i64,
    is_key: bool,
    is_clear: bool,
}

/// Incremental PGS `.sup` window manifest builder fed inline as each `"PG"`
/// segment is appended during `extract_subs`. Produces the exact Epoch-aligned
/// windowing contract expected by `internal/kernel/subtitle/pgs_index.go` and
/// `internal/mediaplane/pgs_stream.go`.
#[derive(Debug, Default)]
struct PgsManifestBuilder {
    sets: Vec<PgsDisplaySet>,
    ds_start: Option<i64>,
    ds_pts: i64,
    ds_has_pcs: bool,
    ds_is_key: bool,
    ds_is_clear: bool,
    valid_packets: usize,
    last_end_byte: i64,
    stopped: bool,
}

impl PgsManifestBuilder {
    fn feed_sup_slice(&mut self, base_offset: usize, slice: &[u8]) {
        if self.stopped || slice.is_empty() {
            return;
        }
        let mut rel = 0usize;
        while rel + 13 <= slice.len() {
            if slice[rel] != b'P' || slice[rel + 1] != b'G' {
                self.stopped = true;
                break;
            }
            let pts_90k = u32::from_be_bytes([
                slice[rel + 2],
                slice[rel + 3],
                slice[rel + 4],
                slice[rel + 5],
            ]);
            let seg_type = slice[rel + 10];
            let seg_len = u16::from_be_bytes([slice[rel + 11], slice[rel + 12]]) as usize;
            let pkt_rel_end = rel + 13 + seg_len;
            if pkt_rel_end > slice.len() {
                self.stopped = true;
                break;
            }

            let abs_start = (base_offset + rel) as i64;
            let abs_end = (base_offset + pkt_rel_end) as i64;
            self.valid_packets += 1;

            if self.ds_start.is_none() {
                self.ds_start = Some(abs_start);
                self.ds_pts = (pts_90k as i64) / 90;
                self.ds_has_pcs = false;
                self.ds_is_key = false;
                self.ds_is_clear = false;
            }

            if seg_type == PGS_SEG_TYPE_PCS && seg_len >= 11 {
                let payload = &slice[rel + 13..pkt_rel_end];
                self.ds_pts = (pts_90k as i64) / 90;
                self.ds_has_pcs = true;
                let comp_state = payload[7];
                self.ds_is_key = comp_state == PGS_COMP_STATE_EPOCH_START
                    || comp_state == PGS_COMP_STATE_ACQUISITION_POINT;
                self.ds_is_clear = payload[10] == 0;
            }

            rel = pkt_rel_end;
            self.last_end_byte = abs_end;

            if seg_type == PGS_SEG_TYPE_END {
                if let Some(start_byte) = self.ds_start.take() {
                    self.sets.push(PgsDisplaySet {
                        pts_ms: self.ds_pts,
                        start_byte,
                        end_byte: abs_end,
                        is_key: self.ds_is_key,
                        is_clear: self.ds_is_clear,
                    });
                }
                self.ds_has_pcs = false;
            }
        }
    }

    fn finish(&self, total_bytes: usize, window_ms: i64) -> Option<PgsWindowManifest> {
        let win_ms = if window_ms <= 0 {
            DEFAULT_PGS_WINDOW_MS
        } else {
            window_ms
        };
        if total_bytes == 0 {
            return Some(PgsWindowManifest {
                version: 1,
                window_ms: win_ms,
                duration_ms: 0,
                total_bytes: 0,
                windows: Vec::new(),
            });
        }
        if self.valid_packets == 0 {
            return None;
        }

        let mut sets = self.sets.clone();
        if let Some(start_byte) = self.ds_start {
            if self.ds_has_pcs {
                sets.push(PgsDisplaySet {
                    pts_ms: self.ds_pts,
                    start_byte,
                    end_byte: self.last_end_byte,
                    is_key: self.ds_is_key,
                    is_clear: self.ds_is_clear,
                });
            }
        }

        if sets.is_empty() {
            return Some(PgsWindowManifest {
                version: 1,
                window_ms: win_ms,
                duration_ms: 0,
                total_bytes: total_bytes as i64,
                windows: Vec::new(),
            });
        }

        let mut last_key_idx = vec![0usize; sets.len()];
        let mut cur_key = 0usize;
        for (i, ds) in sets.iter().enumerate() {
            if ds.is_key {
                cur_key = i;
            }
            last_key_idx[i] = cur_key;
        }

        let max_pts = sets.iter().map(|ds| ds.pts_ms).max().unwrap_or(0).max(0);
        let duration_ms = max_pts.saturating_add(win_ms);
        let num_windows = ((max_pts / win_ms) as usize) + 1;

        let mut first_in_win: Vec<Option<usize>> = vec![None; num_windows];
        let mut last_in_win: Vec<Option<usize>> = vec![None; num_windows];
        let mut count_in_win: Vec<usize> = vec![0; num_windows];

        for (i, ds) in sets.iter().enumerate() {
            let mut w = if ds.pts_ms <= 0 {
                0usize
            } else {
                (ds.pts_ms / win_ms) as usize
            };
            if w >= num_windows {
                w = num_windows - 1;
            }
            if first_in_win[w].is_none() {
                first_in_win[w] = Some(i);
            }
            last_in_win[w] = Some(i);
            count_in_win[w] += 1;
        }

        let mut windows = Vec::with_capacity(num_windows);
        let mut prev_set_idx: Option<usize> = None;
        for w in 0..num_windows {
            let mut start_set = first_in_win[w];
            let mut end_set = last_in_win[w];

            if let Some(prev) = prev_set_idx {
                if !sets[prev].is_clear {
                    if start_set.is_none() {
                        start_set = Some(prev);
                        end_set = Some(prev);
                    } else {
                        start_set = Some(prev);
                    }
                }
            }

            if let Some(last) = last_in_win[w] {
                prev_set_idx = Some(last);
            }
            let (Some(ss), Some(es)) = (start_set, end_set) else {
                continue;
            };

            let key_idx = last_key_idx[ss];
            let byte_start = sets[key_idx].start_byte;
            let byte_end = sets[es].end_byte;
            if byte_end <= byte_start {
                continue;
            }

            windows.push(PgsWindowEntry {
                index: w,
                start_ms: (w as i64) * win_ms,
                end_ms: ((w as i64) + 1) * win_ms,
                byte_offset: byte_start,
                byte_length: byte_end - byte_start,
                cue_count: count_in_win[w],
            });
        }

        Some(PgsWindowManifest {
            version: 1,
            window_ms: win_ms,
            duration_ms,
            total_bytes: total_bytes as i64,
            windows,
        })
    }
}

/// Authoritative scanner converting a raw `.sup` byte slice into an epoch-aligned
/// `PgsWindowManifest` matching Go's `subtitle.PGSWindowManifest` JSON contract.
pub fn build_pgs_window_manifest(sup: &[u8], window_ms: i64) -> Option<PgsWindowManifest> {
    let mut b = PgsManifestBuilder::default();
    b.feed_sup_slice(0, sup);
    b.finish(sup.len(), window_ms)
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct AssFontAnalysis {
    pub referenced_fonts: Vec<String>,
    pub codepoints: Vec<u32>,
}

fn normalize_ass_font_name(raw: &str) -> String {
    let s = raw.trim();
    let s = s.strip_prefix('@').unwrap_or(s).trim();
    if s.is_empty() {
        String::new()
    } else {
        s.to_lowercase()
    }
}

fn decode_subtitle_bytes(raw: &[u8]) -> String {
    if raw.len() >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
        return String::from_utf8_lossy(&raw[3..]).into_owned();
    }
    if raw.len() >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
        return decode_utf16_le(&raw[2..]);
    }
    if raw.len() >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
        return decode_utf16_be(&raw[2..]);
    }
    let probe = &raw[..raw.len().min(64)];
    if raw.len() >= 4 && probe.contains(&0) {
        if raw[0] != 0 && raw[1] == 0 {
            return decode_utf16_le(raw);
        }
        if raw[0] == 0 && raw[1] != 0 {
            return decode_utf16_be(raw);
        }
    }
    String::from_utf8_lossy(raw).into_owned()
}

fn decode_utf16_le(raw: &[u8]) -> String {
    let u16s: Vec<u16> = raw
        .chunks_exact(2)
        .map(|c| u16::from_le_bytes([c[0], c[1]]))
        .collect();
    String::from_utf16_lossy(&u16s)
}

fn decode_utf16_be(raw: &[u8]) -> String {
    let u16s: Vec<u16> = raw
        .chunks_exact(2)
        .map(|c| u16::from_be_bytes([c[0], c[1]]))
        .collect();
    String::from_utf16_lossy(&u16s)
}

fn split_ass_field(line: &str) -> Option<(String, &str)> {
    let idx = line.find(':')?;
    if idx == 0 {
        return None;
    }
    Some((line[..idx].trim().to_ascii_lowercase(), line[idx + 1..].trim()))
}

fn split_ass_record<'a>(val: &'a str, max_cols: usize) -> Vec<&'a str> {
    if max_cols <= 1 {
        return vec![val];
    }
    val.splitn(max_cols, ',').collect()
}

fn scan_ass_override_block(
    block: &str,
    base_style: &str,
    styles_by_norm: &HashMap<String, String>,
    referenced_fonts: &mut BTreeSet<String>,
    drawing_mode: &mut bool,
) {
    let bytes = block.as_bytes();
    let mut i = 0usize;
    while i < bytes.len() {
        if bytes[i] != b'\\' {
            i += 1;
            continue;
        }
        i += 1;
        if i >= bytes.len() {
            break;
        }

        // \fn<FontName>
        if block[i..].starts_with("fn") {
            i += 2;
            let start = i;
            while i < bytes.len() && bytes[i] != b'\\' && bytes[i] != b'}' && bytes[i] != b'(' {
                i += 1;
            }
            let font_name = block[start..i].trim();
            if !font_name.is_empty() {
                let norm = normalize_ass_font_name(font_name);
                if !norm.is_empty() {
                    referenced_fonts.insert(norm);
                }
            }
            continue;
        }

        // \r[<StyleName>]
        if bytes[i] == b'r' {
            let rest = &block[i + 1..];
            let rbytes = rest.as_bytes();
            let mut end = 0usize;
            while end < rbytes.len() && rbytes[end] != b'\\' && rbytes[end] != b'}' {
                end += 1;
            }
            let target = rest[..end].trim();
            let key = if target.is_empty() {
                base_style.to_lowercase()
            } else {
                target.to_lowercase()
            };
            if let Some(f) = styles_by_norm.get(&key) {
                let norm = normalize_ass_font_name(f);
                if !norm.is_empty() {
                    referenced_fonts.insert(norm);
                }
            }
            i += 1 + end;
            continue;
        }

        // \p<digits> toggles vector drawing mode
        if bytes[i] == b'p' && i + 1 < bytes.len() && bytes[i + 1].is_ascii_digit() {
            i += 1;
            let mut val: u32 = 0;
            while i < bytes.len() && bytes[i].is_ascii_digit() {
                val = val.saturating_mul(10).saturating_add((bytes[i] - b'0') as u32);
                i += 1;
            }
            *drawing_mode = val > 0;
            continue;
        }

        // Skip to next backslash or end of block, honoring (...) arguments.
        while i < bytes.len() && bytes[i] != b'\\' {
            if bytes[i] == b'(' {
                let mut depth = 1usize;
                i += 1;
                while i < bytes.len() && depth > 0 {
                    match bytes[i] {
                        b'(' => depth += 1,
                        b')' => depth -= 1,
                        _ => {}
                    }
                    i += 1;
                }
                continue;
            }
            i += 1;
        }
    }
}

fn scan_ass_dialogue_text(
    text: &str,
    base_style: &str,
    styles_by_norm: &HashMap<String, String>,
    referenced_fonts: &mut BTreeSet<String>,
    codepoints: &mut BTreeSet<u32>,
) {
    let mut drawing_mode = false;
    let bytes = text.as_bytes();
    let mut i = 0usize;
    while i < bytes.len() {
        if bytes[i] == b'{' {
            if let Some(rel_end) = text[i + 1..].find('}') {
                let block = &text[i + 1..i + 1 + rel_end];
                scan_ass_override_block(
                    block,
                    base_style,
                    styles_by_norm,
                    referenced_fonts,
                    &mut drawing_mode,
                );
                i = i + 1 + rel_end + 1;
                continue;
            }
        }
        if bytes[i] == b'\\' && i + 1 < bytes.len() {
            match bytes[i + 1] {
                b'N' | b'n' => {
                    i += 2;
                    continue;
                }
                b'h' => {
                    codepoints.insert(0x00A0);
                    codepoints.insert(0x0020);
                    i += 2;
                    continue;
                }
                _ => {}
            }
        }
        let Some(ch) = text[i..].chars().next() else {
            break;
        };
        if !drawing_mode && ch != '\u{FFFD}' && (ch as u32) >= 0x20 {
            codepoints.insert(ch as u32);
        }
        i += ch.len_utf8();
    }
}

/// Authoritative analyzer for an extracted ASS/SSA script, returning referenced
/// font families and visible Unicode codepoints matching Go's `subtitle.ASSAnalysis`
/// JSON contract.
pub fn analyze_ass_script(script: &[u8]) -> AssFontAnalysis {
    #[derive(Clone, Copy, PartialEq, Eq)]
    enum Section {
        Other,
        Styles,
        Events,
    }

    let text = decode_subtitle_bytes(script);
    let mut section = Section::Other;
    let mut style_format_cols = 0usize;
    let mut style_name_col: Option<usize> = None;
    let mut style_font_col: Option<usize> = None;
    let mut event_format_cols = 0usize;
    let mut event_style_col: Option<usize> = None;
    let mut event_text_col: Option<usize> = None;

    let mut styles_by_norm: HashMap<String, String> = HashMap::with_capacity(16);
    let mut all_style_fonts: Vec<String> = Vec::with_capacity(8);
    let mut referenced_fonts: BTreeSet<String> = BTreeSet::new();
    let mut codepoints: BTreeSet<u32> = BTreeSet::new();
    let mut saw_dialogue = false;

    for cp in 0x20u32..=0x7Eu32 {
        codepoints.insert(cp);
    }
    codepoints.insert(0x00A0);

    for raw_line in text.split('\n') {
        let line = raw_line.trim_end_matches('\r');
        let trimmed = line.trim();
        if trimmed.is_empty() || trimmed.starts_with(';') {
            continue;
        }
        if trimmed.starts_with('[') && trimmed.ends_with(']') && trimmed.len() >= 2 {
            let sec_name = trimmed[1..trimmed.len() - 1].trim().to_ascii_lowercase();
            match sec_name.as_str() {
                "v4+ styles" | "v4 styles" => {
                    section = Section::Styles;
                    style_format_cols = 0;
                    style_name_col = None;
                    style_font_col = None;
                }
                "events" => {
                    section = Section::Events;
                    event_format_cols = 0;
                    event_style_col = None;
                    event_text_col = None;
                }
                _ => {
                    section = Section::Other;
                }
            }
            continue;
        }

        match section {
            Section::Styles => {
                if let Some((key, val)) = split_ass_field(trimmed) {
                    match key.as_str() {
                        "format" => {
                            let cols: Vec<&str> = val.split(',').map(str::trim).collect();
                            style_format_cols = cols.len();
                            for (i, c) in cols.iter().enumerate() {
                                if c.eq_ignore_ascii_case("name") {
                                    style_name_col = Some(i);
                                } else if c.eq_ignore_ascii_case("fontname") {
                                    style_font_col = Some(i);
                                }
                            }
                        }
                        "style" => {
                            let cols = split_ass_record(val, style_format_cols);
                            let name_idx = style_name_col.unwrap_or(0);
                            let font_idx = style_font_col.unwrap_or(1);
                            if name_idx < cols.len() && font_idx < cols.len() {
                                let s_name = cols[name_idx].trim();
                                let f_name = cols[font_idx].trim();
                                if !s_name.is_empty() && !f_name.is_empty() {
                                    styles_by_norm
                                        .insert(s_name.to_lowercase(), f_name.to_string());
                                    all_style_fonts.push(f_name.to_string());
                                }
                            }
                        }
                        _ => {}
                    }
                }
            }
            Section::Events => {
                if let Some((key, val)) = split_ass_field(trimmed) {
                    match key.as_str() {
                        "format" => {
                            let cols: Vec<&str> = val.split(',').map(str::trim).collect();
                            event_format_cols = cols.len();
                            for (i, c) in cols.iter().enumerate() {
                                if c.eq_ignore_ascii_case("style") {
                                    event_style_col = Some(i);
                                } else if c.eq_ignore_ascii_case("text") {
                                    event_text_col = Some(i);
                                }
                            }
                        }
                        "dialogue" => {
                            saw_dialogue = true;
                            let n_cols = if event_format_cols > 0 {
                                event_format_cols
                            } else {
                                10
                            };
                            let cols = split_ass_record(val, n_cols);
                            let style_idx = event_style_col.unwrap_or(3);
                            let text_idx = event_text_col.unwrap_or(n_cols - 1);
                            let mut base_style = "";
                            if style_idx < cols.len() {
                                base_style = cols[style_idx].trim();
                                if let Some(f) = styles_by_norm.get(&base_style.to_lowercase()) {
                                    let norm = normalize_ass_font_name(f);
                                    if !norm.is_empty() {
                                        referenced_fonts.insert(norm);
                                    }
                                }
                            }
                            if text_idx < cols.len() {
                                scan_ass_dialogue_text(
                                    cols[text_idx],
                                    base_style,
                                    &styles_by_norm,
                                    &mut referenced_fonts,
                                    &mut codepoints,
                                );
                            }
                        }
                        _ => {}
                    }
                }
            }
            Section::Other => {}
        }
    }

    if !saw_dialogue || referenced_fonts.is_empty() {
        for f in &all_style_fonts {
            let norm = normalize_ass_font_name(f);
            if !norm.is_empty() {
                referenced_fonts.insert(norm);
            }
        }
    }

    AssFontAnalysis {
        referenced_fonts: referenced_fonts.into_iter().collect(),
        codepoints: codepoints.into_iter().collect(),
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
    pgs_manifest: PgsManifestBuilder,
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
                    buf.extend_from_slice(DEFAULT_ASS_HEADER);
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
            pgs_manifest: PgsManifestBuilder::default(),
        }
    }

    #[inline]
    fn remaining_budget(&self, total_job_bytes: usize, job_limit: usize) -> usize {
        MAX_SUBTITLE_STREAM_BYTES
            .saturating_sub(self.buf.len())
            .min(job_limit.saturating_sub(total_job_bytes))
    }

    fn append_bytes(&mut self, data: &[u8], total_job_bytes: &mut usize, job_limit: usize) {
        if self.capped || data.is_empty() {
            return;
        }
        if data.len() > self.remaining_budget(*total_job_bytes, job_limit) {
            self.capped = true;
            return;
        }
        self.buf.extend_from_slice(data);
        *total_job_bytes = total_job_bytes.saturating_add(data.len());
    }

    fn push_packet(
        &mut self,
        raw: &[u8],
        start_ms: i64,
        end_ms: i64,
        total_job_bytes: &mut usize,
        job_limit: usize,
    ) {
        if self.capped {
            return;
        }
        let payload = unwrap_mov_text_payload(self.codec_id, raw);

        let trimmed = trim_trailing_nuls(payload);
        let text = String::from_utf8_lossy(trimmed);
        let cleaned = text.trim_matches(|c| c == '\r' || c == '\n');
        if cleaned.is_empty() {
            return;
        }

        self.cue_index = self.cue_index.saturating_add(1);
        match self.format {
            SubFormat::Ass | SubFormat::Ssa => {
                let src_is_ass =
                    matches!(self.codec_id, ffi::AV_CODEC_ID_ASS | ffi::AV_CODEC_ID_SSA);
                let line = format_ass_dialogue_line(cleaned, start_ms, end_ms, src_is_ass);
                self.append_bytes(line.as_bytes(), total_job_bytes, job_limit);
            }
            SubFormat::Srt => {
                let cue = format!(
                    "{}\n{} --> {}\n{}\n\n",
                    self.cue_index,
                    format_srt_timestamp(start_ms),
                    format_srt_timestamp(end_ms),
                    cleaned
                );
                self.append_bytes(cue.as_bytes(), total_job_bytes, job_limit);
            }
            SubFormat::WebVtt => {
                let cue = format!(
                    "{} --> {}\n{}\n\n",
                    format_vtt_timestamp(start_ms),
                    format_vtt_timestamp(end_ms),
                    cleaned
                );
                self.append_bytes(cue.as_bytes(), total_job_bytes, job_limit);
            }
            SubFormat::Pgs | SubFormat::VobSub => {}
        }
    }

    /// Frames one container PGS packet (MKV/M2TS/MP4) directly into `self.buf`
    /// as standard Blu-ray `.sup` segments (zero temporary `Vec<u8>`) while
    /// enforcing per-stream and aggregate job memory caps and incrementally
    /// updating the precomputed PGS window manifest.
    fn push_pgs_packet(
        &mut self,
        raw: &[u8],
        pts_90k: u32,
        dts_90k: u32,
        total_job_bytes: &mut usize,
        job_limit: usize,
    ) {
        if self.capped || raw.is_empty() {
            return;
        }
        let max_add = self.remaining_budget(*total_job_bytes, job_limit);
        if raw.len() > max_add {
            self.capped = true;
            return;
        }
        let base_off = self.buf.len();
        if is_already_sup_framed(raw) {
            self.buf.extend_from_slice(raw);
            *total_job_bytes = total_job_bytes.saturating_add(raw.len());
            self.pgs_manifest
                .feed_sup_slice(base_off, &self.buf[base_off..]);
            return;
        }
        append_sup_segments(&mut self.buf, raw, pts_90k, dts_90k);
        let added = self.buf.len() - base_off;
        if added > max_add {
            self.buf.truncate(base_off);
            self.capped = true;
            return;
        }
        if added > 0 {
            *total_job_bytes = total_job_bytes.saturating_add(added);
            self.pgs_manifest
                .feed_sup_slice(base_off, &self.buf[base_off..]);
        }
    }

    /// Appends one DVD SPU packet into the self-contained `GVOB` v1 container
    /// (`[8B BE pts_ms][4B BE duration_ms][4B BE spu_len][spu_data]`) and
    /// updates the header cue_count at bytes [57..61].
    fn push_vobsub_packet(
        &mut self,
        raw: &[u8],
        pts_ms: i64,
        duration_ms: u32,
        total_job_bytes: &mut usize,
        job_limit: usize,
    ) {
        if self.capped || raw.is_empty() || raw.len() > (u32::MAX as usize) {
            return;
        }
        let need = 8 + 4 + 4 + raw.len();
        if need > self.remaining_budget(*total_job_bytes, job_limit) {
            self.capped = true;
            return;
        }
        let mut pkt_hdr = [0u8; 16];
        pkt_hdr[0..8].copy_from_slice(&pts_ms.to_be_bytes());
        pkt_hdr[8..12].copy_from_slice(&duration_ms.to_be_bytes());
        pkt_hdr[12..16].copy_from_slice(&(raw.len() as u32).to_be_bytes());
        self.buf.extend_from_slice(&pkt_hdr);
        self.buf.extend_from_slice(raw);
        *total_job_bytes = total_job_bytes.saturating_add(need);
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

    let hdr_len = 11 + codec_bytes.len();
    let mut stack_hdr = [0u8; 64];
    if hdr_len <= stack_hdr.len() {
        stack_hdr[0] = RECORD_KIND_SUBTITLE;
        stack_hdr[1..5].copy_from_slice(&stream_index.to_be_bytes());
        stack_hdr[5..7].copy_from_slice(&(codec_bytes.len() as u16).to_be_bytes());
        stack_hdr[7..7 + codec_bytes.len()].copy_from_slice(codec_bytes);
        stack_hdr[7 + codec_bytes.len()..hdr_len]
            .copy_from_slice(&(data.len() as u32).to_be_bytes());
        w.write_all(&stack_hdr[..hdr_len])?;
    } else {
        let mut hdr = Vec::with_capacity(hdr_len);
        hdr.push(RECORD_KIND_SUBTITLE);
        hdr.extend_from_slice(&stream_index.to_be_bytes());
        hdr.extend_from_slice(&(codec_bytes.len() as u16).to_be_bytes());
        hdr.extend_from_slice(codec_bytes);
        hdr.extend_from_slice(&(data.len() as u32).to_be_bytes());
        w.write_all(&hdr)?;
    }
    if !data.is_empty() {
        w.write_all(data)?;
    }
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

    let hdr_len = 13 + name_bytes.len() + mime_bytes.len();
    let mut stack_hdr = [0u8; 512];
    if hdr_len <= stack_hdr.len() {
        let mut pos = 0usize;
        stack_hdr[pos] = RECORD_KIND_ATTACHMENT;
        pos += 1;
        stack_hdr[pos..pos + 4].copy_from_slice(&stream_index.to_be_bytes());
        pos += 4;
        stack_hdr[pos..pos + 2].copy_from_slice(&(name_bytes.len() as u16).to_be_bytes());
        pos += 2;
        stack_hdr[pos..pos + name_bytes.len()].copy_from_slice(name_bytes);
        pos += name_bytes.len();
        stack_hdr[pos..pos + 2].copy_from_slice(&(mime_bytes.len() as u16).to_be_bytes());
        pos += 2;
        stack_hdr[pos..pos + mime_bytes.len()].copy_from_slice(mime_bytes);
        pos += mime_bytes.len();
        stack_hdr[pos..pos + 4].copy_from_slice(&(data.len() as u32).to_be_bytes());
        w.write_all(&stack_hdr[..hdr_len])?;
    } else {
        let mut hdr = Vec::with_capacity(hdr_len);
        hdr.push(RECORD_KIND_ATTACHMENT);
        hdr.extend_from_slice(&stream_index.to_be_bytes());
        hdr.extend_from_slice(&(name_bytes.len() as u16).to_be_bytes());
        hdr.extend_from_slice(name_bytes);
        hdr.extend_from_slice(&(mime_bytes.len() as u16).to_be_bytes());
        hdr.extend_from_slice(mime_bytes);
        hdr.extend_from_slice(&(data.len() as u32).to_be_bytes());
        w.write_all(&hdr)?;
    }
    if !data.is_empty() {
        w.write_all(data)?;
    }
    Ok(())
}

/// Encodes a precomputed subtitle manifest JSON record to `w`:
/// `[1B kind (3=PGS manifest, 4=ASS fonts manifest)][4B BE stream_index][4B BE data_len][data]`.
pub fn write_manifest_record<W: Write>(
    w: &mut W,
    kind: u8,
    stream_index: i32,
    data: &[u8],
) -> io::Result<()> {
    if data.len() > u32::MAX as usize {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "manifest payload exceeds 4 GiB",
        ));
    }
    let mut hdr = [0u8; 9];
    hdr[0] = kind;
    hdr[1..5].copy_from_slice(&stream_index.to_be_bytes());
    hdr[5..9].copy_from_slice(&(data.len() as u32).to_be_bytes());
    w.write_all(&hdr)?;
    if !data.is_empty() {
        w.write_all(data)?;
    }
    Ok(())
}

fn read_dict_string(dict: *const ffi::AVDictionary, key: &str) -> Option<String> {
    let val = unsafe { crate::dict_get_string(dict, key) };
    if val.is_empty() {
        None
    } else {
        Some(val)
    }
}

pub(crate) fn infer_font_mime(filename: &str) -> &'static str {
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

fn mkv_track_sub_format(codec_id: &str, codec_name: &str) -> Option<(ffi::AVCodecID, SubFormat)> {
    match codec_name {
        "ass" => {
            if codec_id.eq_ignore_ascii_case("S_TEXT/SSA") {
                Some((ffi::AV_CODEC_ID_SSA, SubFormat::Ssa))
            } else {
                Some((ffi::AV_CODEC_ID_ASS, SubFormat::Ass))
            }
        }
        "subrip" => Some((ffi::AV_CODEC_ID_SUBRIP, SubFormat::Srt)),
        "webvtt" => Some((ffi::AV_CODEC_ID_WEBVTT, SubFormat::WebVtt)),
        "pgs" => Some((ffi::AV_CODEC_ID_HDMV_PGS_SUBTITLE, SubFormat::Pgs)),
        "vobsub" => Some((ffi::AV_CODEC_ID_DVD_SUBTITLE, SubFormat::VobSub)),
        _ => None,
    }
}

fn emit_collected_subtitles(
    ordered_indices: &[i32],
    collectors: &HashMap<i32, SubTrackCollector>,
    out_file: &mut JobOutput,
    cancel: &Arc<CancelState>,
    emitted_count: &mut i64,
) -> Result<(), JobResult> {
    for &idx in ordered_indices {
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(*emitted_count));
        }
        if let Some(col) = collectors.get(&idx) {
            if col.buf.is_empty() || (col.format == SubFormat::VobSub && col.cue_index == 0) {
                continue;
            }
            if let Err(e) = write_subtitle_record(
                out_file,
                col.stream_index,
                col.format.codec_name(),
                &col.buf,
            ) {
                if cancel.is_canceled_or_shutdown() {
                    return Err(JobResult::canceled(*emitted_count));
                }
                return Err(JobResult::error(
                    "output_write_failed",
                    true,
                    format!("failed to write subtitle record: {}", e),
                ));
            }
            *emitted_count += 1;

            match col.format {
                SubFormat::Pgs => {
                    if let Some(manifest) = col
                        .pgs_manifest
                        .finish(col.buf.len(), DEFAULT_PGS_WINDOW_MS)
                    {
                        if let Ok(json_bytes) = serde_json::to_vec(&manifest) {
                            if let Err(e) = write_manifest_record(
                                out_file,
                                RECORD_KIND_PGS_MANIFEST,
                                col.stream_index,
                                &json_bytes,
                            ) {
                                if cancel.is_canceled_or_shutdown() {
                                    return Err(JobResult::canceled(*emitted_count));
                                }
                                return Err(JobResult::error(
                                    "output_write_failed",
                                    true,
                                    format!("failed to write PGS manifest record: {}", e),
                                ));
                            }
                        }
                    }
                }
                SubFormat::Ass | SubFormat::Ssa => {
                    let analysis = analyze_ass_script(&col.buf);
                    if let Ok(json_bytes) = serde_json::to_vec(&analysis) {
                        if let Err(e) = write_manifest_record(
                            out_file,
                            RECORD_KIND_ASS_FONTS_MANIFEST,
                            col.stream_index,
                            &json_bytes,
                        ) {
                            if cancel.is_canceled_or_shutdown() {
                                return Err(JobResult::canceled(*emitted_count));
                            }
                            return Err(JobResult::error(
                                "output_write_failed",
                                true,
                                format!("failed to write ASS font manifest record: {}", e),
                            ));
                        }
                    }
                }
                _ => {}
            }
        }
    }
    Ok(())
}

/// Pure-Rust zero-video-read MKV subtitle & font extraction fast path.
/// Skips 100% of video/audio block payloads via `BufferedPread::seek_to` and
/// reads only exact `MkvAttachmentMeta` spans when `extract_attachments` is true.
fn try_run_extract_subs_fast_mkv(
    spec: &ExtractSubsSpec,
    in_source: Option<&JobInput>,
    out_file: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> Option<JobResult> {
    if !spec.input_format.is_empty() {
        return None;
    }
    if !spec.input_url.is_empty() {
        // Remote S3/WebDAV: use pure-Rust LoopbackRangeSource for header-only
        // attachment/font extraction (zero cluster reads). Full-track remote
        // subtitle scans fall through to sequential FFmpeg streaming so they
        // issue 1 streaming HTTP GET instead of per-frame HTTP Range RTTs.
        if !spec.stream_indices.is_empty() || !spec.extract_attachments {
            return None;
        }
        let src = match LoopbackRangeSource::open(&spec.input_url, Arc::clone(cancel)) {
            Some(s) => s,
            None => {
                if cancel.is_canceled_or_shutdown() {
                    return Some(JobResult::canceled(0));
                }
                return None;
            }
        };
        let file_size = src.len();
        if file_size < 12 {
            return None;
        }
        let mut magic = [0u8; 16];
        let probe_len = (file_size as usize).min(magic.len());
        if read_exact_at(&src, 0, &mut magic[..probe_len]).is_err() {
            if cancel.is_canceled_or_shutdown() {
                return Some(JobResult::canceled(0));
            }
            return None;
        }
        if !looks_like_ebml(&magic[..probe_len]) {
            return None;
        }
        let mkv = match ParsedMkv::parse_headers(&src, file_size) {
            Ok(m) => m,
            Err(_) => {
                if cancel.is_canceled_or_shutdown() {
                    return Some(JobResult::canceled(0));
                }
                return None;
            }
        };
        return try_extract_subs_from_parsed_mkv(&src, &mkv, spec, out_file, cancel);
    }
    let Some(JobInput::File(file)) = in_source else {
        return None;
    };
    let CachedContainer::Mkv(mkv) = get_or_parse_container(file)? else {
        return None;
    };
    try_extract_subs_from_parsed_mkv(file, &mkv, spec, out_file, cancel)
}

fn try_extract_subs_from_parsed_mkv<S: PreadSource + ?Sized>(
    file: &S,
    mkv: &ParsedMkv,
    spec: &ExtractSubsSpec,
    out_file: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> Option<JobResult> {
    // 1. Validate all requested subtitle tracks and attachment bounds BEFORE writing
    //    any bytes to `out_file`, so fallback to FFmpeg never leaves partial records.
    let mut ordered_indices = Vec::with_capacity(spec.stream_indices.len());
    let mut seen_indices = HashSet::with_capacity(spec.stream_indices.len());
    let mut collectors: HashMap<i32, SubTrackCollector> = HashMap::new();
    let mut total_job_bytes: usize = 0;

    for &idx in &spec.stream_indices {
        if !seen_indices.insert(idx) {
            continue;
        }
        let Some(track) = mkv.tracks.iter().find(|t| t.stream_index == idx) else {
            continue;
        };
        if track.kind != MkvTrackKind::Subtitle {
            continue;
        }
        if matches!(track.content_encoding, MkvContentEncoding::Unsupported) {
            return None;
        }
        let (codec_id, sub_fmt) = mkv_track_sub_format(&track.codec_id, &track.codec_name)?;
        ordered_indices.push(idx);
        let col = SubTrackCollector::new(
            idx,
            codec_id,
            sub_fmt,
            rational(1, 1000),
            &track.codec_config,
        );
        total_job_bytes = total_job_bytes.saturating_add(col.buf.len());
        collectors.insert(idx, col);
    }

    let attachments = if spec.extract_attachments {
        let atts = mkv.ensure_attachments(file)?;
        for att in atts {
            if !att.filename.is_empty()
                && att.data_len > 0
                && att.data_len <= MAX_ATTACHMENT_BYTES as u64
                && att.data_offset.saturating_add(att.data_len) > mkv.file_size
            {
                return None;
            }
        }
        Some(atts)
    } else {
        None
    };

    // 2. Scan requested subtitle tracks first (zero video/audio reads) before emitting
    //    anything to `out_file`, so any unexpected EBML structure cleanly falls back.
    if !ordered_indices.is_empty() {
        let scan_res = mkv.scan_subtitle_tracks_fast(
            file,
            &ordered_indices,
            0,
            None,
            cancel,
            |pkt| {
                if let Some(col) = collectors.get_mut(&pkt.stream_index) {
                    if !pkt.data.is_empty() {
                        match col.format {
                            SubFormat::Pgs => {
                                let pts_90k =
                                    ((pkt.pts_ms.max(0) as u64).saturating_mul(90)) as u32;
                                col.push_pgs_packet(
                                    pkt.data,
                                    pts_90k,
                                    pts_90k,
                                    &mut total_job_bytes,
                                    MAX_JOB_SUBTITLE_BYTES,
                                );
                            }
                            SubFormat::VobSub => {
                                let dur = pkt.duration_ms.clamp(0, i64::from(u32::MAX)) as u32;
                                col.push_vobsub_packet(
                                    pkt.data,
                                    pkt.pts_ms,
                                    dur,
                                    &mut total_job_bytes,
                                    MAX_JOB_SUBTITLE_BYTES,
                                );
                            }
                            _ => {
                                let dur_ms = if pkt.duration_ms > 0 {
                                    pkt.duration_ms
                                } else {
                                    DEFAULT_CUE_DURATION_MS
                                };
                                let end_ms = pkt.pts_ms.saturating_add(dur_ms);
                                col.push_packet(
                                    pkt.data,
                                    pkt.pts_ms,
                                    end_ms,
                                    &mut total_job_bytes,
                                    MAX_JOB_SUBTITLE_BYTES,
                                );
                            }
                        }
                    }
                }
                Ok(crate::mkv_demux::ScanControl::Continue)
            },
        );
        match scan_res {
            Ok(()) => {}
            Err(FastRemuxError::Canceled) => return Some(JobResult::canceled(0)),
            Err(FastRemuxError::Job(j)) => return Some(j),
            Err(_) => return None,
        }
    }

    let mut emitted_count: i64 = 0;

    // 3. Emit exact attachment payloads via `pread` when requested.
    if let Some(atts) = attachments {
        let mut att_buf = Vec::new();
        for att in atts {
            if cancel.is_canceled_or_shutdown() {
                return Some(JobResult::canceled(emitted_count));
            }
            if att.filename.is_empty()
                || att.data_len == 0
                || att.data_len > MAX_ATTACHMENT_BYTES as u64
            {
                continue;
            }
            att_buf.resize(att.data_len as usize, 0);
            if let Err(e) = read_exact_at(file, att.data_offset, &mut att_buf) {
                return Some(JobResult::error(
                    "input_read_failed",
                    true,
                    format!("failed to read MKV attachment {}: {}", att.filename, e),
                ));
            }
            let mime = if att.mime_type.is_empty() {
                infer_font_mime(&att.filename)
            } else {
                att.mime_type.as_str()
            };
            if let Err(e) =
                write_attachment_record(out_file, att.stream_index, &att.filename, mime, &att_buf)
            {
                if cancel.is_canceled_or_shutdown() {
                    return Some(JobResult::canceled(emitted_count));
                }
                return Some(JobResult::error(
                    "output_write_failed",
                    true,
                    format!("failed to write attachment record: {}", e),
                ));
            }
            emitted_count += 1;
        }
    }

    // 4. Emit collected subtitle records + inline PGS/ASS sidecar manifests.
    if let Err(res) = emit_collected_subtitles(
        &ordered_indices,
        &collectors,
        out_file,
        cancel,
        &mut emitted_count,
    ) {
        return Some(res);
    }

    if let Err(e) = out_file.flush() {
        if cancel.is_canceled_or_shutdown() {
            return Some(JobResult::canceled(emitted_count));
        }
        return Some(JobResult::error(
            "output_write_failed",
            true,
            format!("failed to flush subtitle output stream: {}", e),
        ));
    }

    Some(JobResult::success(emitted_count))
}

/// Extracts requested embedded subtitle streams and optional font attachments
/// using the pure-Rust zero-video-read MKV fast path when available (falling
/// back to bounded libavformat demuxing for MP4/non-MKV/compressed tracks),
/// writing length-prefixed binary records directly to `out_file`.
pub fn run_extract_subs(
    spec: &ExtractSubsSpec,
    in_source: Option<JobInput>,
    out_file: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> JobResult {
    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(0);
    }

    if let Some(fast) = try_run_extract_subs_fast_mkv(spec, in_source.as_ref(), out_file, cancel) {
        return fast;
    }

    let mut ifmt = match AvFormatInput::open_headers_with_avio_buf_size(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        AVIO_RANDOM_SEEK_BUF_SIZE,
        cancel,
    ) {
        Ok(i) => i,
        Err(res) => return res,
    };

    if !has_text_track_headers(&mut ifmt, &spec.stream_indices) {
        // Discard video/audio/attachment streams and bound probesize before discovery.
        unsafe {
            let fmt = ifmt.as_mut_ptr();
            if !(*fmt).streams.is_null() {
                let nb = (*fmt).nb_streams as usize;
                for i in 0..nb {
                    let st = *(*fmt).streams.add(i);
                    if !st.is_null()
                        && !(*st).codecpar.is_null()
                        && !spec.stream_indices.contains(&(i as i32))
                    {
                        (*st).discard = ffi::AVDISCARD_ALL;
                    }
                }
            }
            const MAX_SUB_PROBE_BYTES: i64 = 2 * 1024 * 1024;
            const MAX_SUB_PROBE_US: i64 = 2_000_000;
            if (*fmt).probesize <= 0 || (*fmt).probesize > MAX_SUB_PROBE_BYTES {
                (*fmt).probesize = MAX_SUB_PROBE_BYTES;
            }
            if (*fmt).max_analyze_duration <= 0 || (*fmt).max_analyze_duration > MAX_SUB_PROBE_US {
                (*fmt).max_analyze_duration = MAX_SUB_PROBE_US;
            }
        }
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
                write_attachment_record(out_file, idx as i32, &filename, &mime, data)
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
    let mut total_job_bytes: usize = 0;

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
        let col = SubTrackCollector::new(idx, codec_id, sub_fmt, time_base, extradata_slice);
        total_job_bytes = total_job_bytes.saturating_add(col.buf.len());
        collectors.insert(idx, col);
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
                        col.push_pgs_packet(
                            raw,
                            pts_90k,
                            dts_90k,
                            &mut total_job_bytes,
                            MAX_JOB_SUBTITLE_BYTES,
                        );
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
                        col.push_vobsub_packet(
                            raw,
                            start_ms,
                            dur_ms,
                            &mut total_job_bytes,
                            MAX_JOB_SUBTITLE_BYTES,
                        );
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
                        col.push_packet(
                            raw,
                            start_ms,
                            end_ms,
                            &mut total_job_bytes,
                            MAX_JOB_SUBTITLE_BYTES,
                        );
                    }
                }
            }
            pkt.unref();
        }
    }

    // 4. Emit collected subtitle stream records in deterministic requested order.
    if let Err(res) = emit_collected_subtitles(
        &ordered_indices,
        &collectors,
        out_file,
        cancel,
        &mut emitted_count,
    ) {
        return res;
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
            format_ass_dialogue_line(mkv, 1_500, 4_250, true),
            "Dialogue: 0,0:00:01.50,0:00:04.25,Default,Speaker,0,0,0,,Hello, world!\n"
        );

        let passthrough = "Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Already formatted";
        assert_eq!(
            format_ass_dialogue_line(passthrough, 0, 0, true),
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

        let mut total_bytes = col.buf.len();
        col.push_vobsub_packet(
            &[0x00, 0x0A, 0x00, 0x04, 0xAA, 0xBB],
            12_345,
            2_500,
            &mut total_bytes,
            MAX_JOB_SUBTITLE_BYTES,
        );
        col.push_vobsub_packet(
            &[0x00, 0x08, 0x00, 0x04, 0xCC],
            20_000,
            0,
            &mut total_bytes,
            MAX_JOB_SUBTITLE_BYTES,
        );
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

    fn make_raw_pgs_ds_mkv(comp_state: u8, obj_count: u8) -> Vec<u8> {
        let mut out = Vec::new();
        // PCS segment (type 0x16, len 11)
        out.push(0x16);
        out.extend_from_slice(&11u16.to_be_bytes());
        out.extend_from_slice(&1920u16.to_be_bytes());
        out.extend_from_slice(&1080u16.to_be_bytes());
        out.push(0x10);
        out.extend_from_slice(&1u16.to_be_bytes());
        out.push(comp_state);
        out.push(0);
        out.push(0);
        out.push(obj_count);
        // END segment (type 0x80, len 0)
        out.push(0x80);
        out.extend_from_slice(&0u16.to_be_bytes());
        out
    }

    #[test]
    fn pgs_manifest_inline_collector_handles_epoch_rewind_and_boundary_carry() {
        let mut col = SubTrackCollector::new(
            3,
            ffi::AV_CODEC_ID_HDMV_PGS_SUBTITLE,
            SubFormat::Pgs,
            rational(1, 1000),
            &[],
        );

        // Window 0: Epoch Start at 2s (active), Clear at 8s, Epoch Start at 58s (stays active across 60s!)
        let mut total_bytes = 0usize;
        col.push_pgs_packet(
            &make_raw_pgs_ds_mkv(0x80, 1),
            2_000 * 90,
            0,
            &mut total_bytes,
            MAX_JOB_SUBTITLE_BYTES,
        );
        col.push_pgs_packet(
            &make_raw_pgs_ds_mkv(0x00, 0),
            8_000 * 90,
            0,
            &mut total_bytes,
            MAX_JOB_SUBTITLE_BYTES,
        );
        let off_epoch2 = col.buf.len() as i64;
        col.push_pgs_packet(
            &make_raw_pgs_ds_mkv(0x80, 1),
            58_000 * 90,
            0,
            &mut total_bytes,
            MAX_JOB_SUBTITLE_BYTES,
        );
        // Window 1: Normal update at 64s, Clear at 69s
        col.push_pgs_packet(
            &make_raw_pgs_ds_mkv(0x00, 1),
            64_000 * 90,
            0,
            &mut total_bytes,
            MAX_JOB_SUBTITLE_BYTES,
        );
        col.push_pgs_packet(
            &make_raw_pgs_ds_mkv(0x00, 0),
            69_000 * 90,
            0,
            &mut total_bytes,
            MAX_JOB_SUBTITLE_BYTES,
        );
        assert_eq!(total_bytes, col.buf.len());
        let end_win1 = col.buf.len() as i64;

        let inline_m = col
            .pgs_manifest
            .finish(col.buf.len(), DEFAULT_PGS_WINDOW_MS)
            .expect("inline manifest");
        let batch_m =
            build_pgs_window_manifest(&col.buf, DEFAULT_PGS_WINDOW_MS).expect("batch manifest");
        assert_eq!(inline_m, batch_m);
        assert_eq!(inline_m.version, 1);
        assert_eq!(inline_m.window_ms, 60_000);
        assert_eq!(inline_m.total_bytes, end_win1);
        assert_eq!(inline_m.windows.len(), 2);

        assert_eq!(inline_m.windows[0].index, 0);
        assert_eq!(inline_m.windows[0].byte_offset, 0);
        assert_eq!(inline_m.windows[0].cue_count, 3);

        // Window 1 must rewind to off_epoch2 (58s Epoch Start) because 58s cue was un-cleared.
        assert_eq!(inline_m.windows[1].index, 1);
        assert_eq!(inline_m.windows[1].start_ms, 60_000);
        assert_eq!(inline_m.windows[1].end_ms, 120_000);
        assert_eq!(inline_m.windows[1].byte_offset, off_epoch2);
        assert_eq!(inline_m.windows[1].byte_length, end_win1 - off_epoch2);
        assert_eq!(inline_m.windows[1].cue_count, 2);

        // Invalid bytes return None.
        assert!(build_pgs_window_manifest(b"not-a-pgs-stream", 60_000).is_none());
    }

    #[test]
    fn ass_font_analysis_extracts_styles_overrides_and_excludes_drawings_and_comments() {
        let script = concat!(
            "[Script Info]\nScriptType: v4.00+\n\n",
            "[V4+ Styles]\n",
            "Format: Name, Fontname, Fontsize\n",
            "Style: Default,方正兰亭黑_GBK,48\n",
            "Style: Vertical,@Noto Sans CJK SC,42\n",
            "Style: Unused,NeverReferencedFont,30\n\n",
            "[Events]\n",
            "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n",
            "Comment: 0,0:00:00.00,0:00:01.00,Unused,,0,0,0,,注释不可见字\n",
            "Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,简体中文\\N{\\fnSource Han Serif CN}标题{\\rVertical}竖排\n",
            "Dialogue: 0,0:00:04.00,0:00:06.00,Default,,0,0,0,,{\\p1}m 0 0 l 100 100 繪{\\p0}正常\n",
        );
        let got = analyze_ass_script(script.as_bytes());
        assert_eq!(
            got.referenced_fonts,
            vec![
                "noto sans cjk sc".to_string(),
                "source han serif cn".to_string(),
                "方正兰亭黑_gbk".to_string(),
            ]
        );
        // Visible characters present, Comment & drawing characters excluded.
        assert!(got.codepoints.contains(&('简' as u32)));
        assert!(got.codepoints.contains(&('标' as u32)));
        assert!(got.codepoints.contains(&('竖' as u32)));
        assert!(got.codepoints.contains(&('正' as u32)));
        assert!(got.codepoints.contains(&0x00A0));
        assert!(!got.codepoints.contains(&('注' as u32)));
        assert!(!got.codepoints.contains(&('繪' as u32)));

        // Binary manifest record framing check.
        let mut rec = Vec::new();
        write_manifest_record(&mut rec, RECORD_KIND_ASS_FONTS_MANIFEST, 2, b"{}").unwrap();
        assert_eq!(rec, vec![4, 0, 0, 0, 2, 0, 0, 0, 2, b'{', b'}']);
    }

    #[test]
    fn pgs_direct_append_truncates_cleanly_on_aggregate_job_memory_cap_and_coalesces_record_headers()
    {
        let ds = make_raw_pgs_ds_mkv(0x80, 1);
        // Framed size of ds (PCS 11B + END 0B): (10 + 14) + (10 + 3) = 37 bytes per packet.
        let mut col_a = SubTrackCollector::new(
            1,
            ffi::AV_CODEC_ID_HDMV_PGS_SUBTITLE,
            SubFormat::Pgs,
            rational(1, 1000),
            &[],
        );
        let mut col_b = SubTrackCollector::new(
            2,
            ffi::AV_CODEC_ID_HDMV_PGS_SUBTITLE,
            SubFormat::Pgs,
            rational(1, 1000),
            &[],
        );

        let mut total_bytes = 0usize;
        let job_cap = 80usize; // fits 2 packets (74 bytes), must reject 3rd (111 bytes) cleanly.
        col_a.push_pgs_packet(&ds, 90_000, 0, &mut total_bytes, job_cap);
        assert!(!col_a.capped);
        assert_eq!(col_a.buf.len(), 37);
        assert_eq!(total_bytes, 37);

        col_b.push_pgs_packet(&ds, 180_000, 0, &mut total_bytes, job_cap);
        assert!(!col_b.capped);
        assert_eq!(col_b.buf.len(), 37);
        assert_eq!(total_bytes, 74);

        // 3rd packet exceeds aggregate cap: raw.len() (17) > remaining (6) OR framed (37) > remaining -> truncated cleanly!
        col_a.push_pgs_packet(&ds, 270_000, 0, &mut total_bytes, job_cap);
        assert!(col_a.capped);
        assert_eq!(col_a.buf.len(), 37, "buffer must truncate cleanly to last full packet");
        assert_eq!(total_bytes, 74);

        // Test framed overflow where raw.len() <= remaining < framed_len (e.g. cap = 37 + 20 = 57).
        let mut col_c = SubTrackCollector::new(
            3,
            ffi::AV_CODEC_ID_HDMV_PGS_SUBTITLE,
            SubFormat::Pgs,
            rational(1, 1000),
            &[],
        );
        let mut total_c = 0usize;
        col_c.push_pgs_packet(&ds, 90_000, 0, &mut total_c, 57);
        assert_eq!(col_c.buf.len(), 37);
        col_c.push_pgs_packet(&ds, 180_000, 0, &mut total_c, 57);
        assert!(col_c.capped);
        assert_eq!(
            col_c.buf.len(),
            37,
            "framed expansion exceeding remaining cap must roll back to base_off"
        );
        assert_eq!(total_c, 37);

        // Manifest of truncated buffer must stay byte-exact with batch scanner.
        let inline = col_c
            .pgs_manifest
            .finish(col_c.buf.len(), DEFAULT_PGS_WINDOW_MS)
            .expect("inline manifest");
        let batch = build_pgs_window_manifest(&col_c.buf, DEFAULT_PGS_WINDOW_MS).expect("batch");
        assert_eq!(inline, batch);

        // Verify coalesced stack-buffer record header writes (2 writes: header + payload).
        struct CountingWriter {
            buf: Vec<u8>,
            writes: usize,
        }
        impl Write for CountingWriter {
            fn write(&mut self, data: &[u8]) -> io::Result<usize> {
                self.writes += 1;
                self.buf.extend_from_slice(data);
                Ok(data.len())
            }
            fn flush(&mut self) -> io::Result<()> {
                Ok(())
            }
        }
        let mut cw = CountingWriter {
            buf: Vec::new(),
            writes: 0,
        };
        write_subtitle_record(&mut cw, 1, "pgs", &col_c.buf).unwrap();
        assert_eq!(cw.writes, 2, "subtitle record should coalesce header into 1 write + 1 payload write");
        cw.writes = 0;
        write_attachment_record(&mut cw, 2, "Font.ttf", "font/ttf", b"abc").unwrap();
        assert_eq!(cw.writes, 2, "attachment record should coalesce header into 1 write + 1 payload write");
        cw.writes = 0;
        write_manifest_record(&mut cw, RECORD_KIND_PGS_MANIFEST, 1, b"{}").unwrap();
        assert_eq!(cw.writes, 2, "manifest record should coalesce header into 1 write + 1 payload write");
    }
}
