//! Pure-Rust zero-copy `pread` Matroska / WebM (MKV) container indexer and
//! Tier-1 CMAF / GBRA v1 remuxer.

#![forbid(unsafe_code)]

use std::fs::File;
use std::io::{self, Write};
use std::sync::{Arc, OnceLock};

use goby_helper_wire::{
    BuildIndexResult, BuildIndexSpec, CancelState, IndexAudioTrack, IndexColorInfo, IndexKeyframe,
    IndexSubtitleTrack, IndexVideoTrack, JobResult, ProbeChapterFact, RemuxInitResult,
    RemuxInitSpec, RemuxRawAudioResult, RemuxRawAudioSpec, RemuxSegmentResult, RemuxSegmentSpec,
};
use goby_mediaframe::{
    build_init_segment_with_fallback, strip_emulation_prevention, BitReader, Codec, SampleInput,
    StandaloneSegmentWriter, TrackConfig, VideoColorInfo,
};

use crate::demux_cache::{
    canonical_timescale_from_rational, encode_base64, normalize_lang, partition_segments,
    read_coalesced_extents, read_exact_at, read_range_at, rescale_ticks, BufferedPread,
    FastRemuxError, GbraPushError, GbraV1Builder, PreadSource, DEFAULT_GRID_MS, GBRA_CODEC_AC3,
    GBRA_CODEC_DTS, GBRA_CODEC_EAC3, GBRA_CODEC_FLAC, GBRA_CODEC_MLP, GBRA_CODEC_TRUEHD,
    GBRA_CODEC_UNKNOWN, MAX_GBRA_CODEC_CFG,
};

// EBML / Matroska Element IDs
const ID_EBML: u32 = 0x1A45_DFA3;
const ID_DOC_TYPE: u32 = 0x4282;
const ID_SEGMENT: u32 = 0x1853_8067;
const ID_SEEK_HEAD: u32 = 0x114D_9B74;
const ID_SEEK: u32 = 0x4DBB;
const ID_SEEK_ID: u32 = 0x53AB;
const ID_SEEK_POSITION: u32 = 0x53AC;
const ID_INFO: u32 = 0x1549_A966;
const ID_TIMECODE_SCALE: u32 = 0x2AD7_B1;
const ID_DURATION: u32 = 0x4489;
const ID_TRACKS: u32 = 0x1654_AE6B;
const ID_TRACK_ENTRY: u32 = 0xAE;
const ID_TRACK_NUMBER: u32 = 0xD7;
const ID_TRACK_TYPE: u32 = 0x83;
const ID_FLAG_DEFAULT: u32 = 0x88;
const ID_FLAG_FORCED: u32 = 0x55AA;
const ID_DEFAULT_DURATION: u32 = 0x23E3_83;
const ID_NAME: u32 = 0x536E;
const ID_LANGUAGE: u32 = 0x22B5_9C;
const ID_LANGUAGE_BCP47: u32 = 0x22B5_9D;
const ID_CODEC_ID: u32 = 0x86;
const ID_CODEC_PRIVATE: u32 = 0x63A2;
const ID_CODEC_DELAY: u32 = 0x56AA;
const ID_SEEK_PRE_ROLL: u32 = 0x56BB;
const ID_VIDEO: u32 = 0xE0;
const ID_FLAG_INTERLACED: u32 = 0x9A;
const ID_PIXEL_WIDTH: u32 = 0xB0;
const ID_PIXEL_HEIGHT: u32 = 0xBA;
const ID_DISPLAY_WIDTH: u32 = 0x54B0;
const ID_DISPLAY_HEIGHT: u32 = 0x54BA;
const ID_DISPLAY_UNIT: u32 = 0x54B2;
const ID_COLOUR: u32 = 0x55B0;
const ID_MATRIX_COEFFS: u32 = 0x55B1;
const ID_BITS_PER_CHANNEL: u32 = 0x55B2;
const ID_COLOUR_RANGE: u32 = 0x55B9;
const ID_TRANSFER_CHARS: u32 = 0x55BA;
const ID_PRIMARIES: u32 = 0x55BB;
const ID_MAX_CLL: u32 = 0x55BC;
const ID_MAX_FALL: u32 = 0x55BD;
const ID_MASTERING_METADATA: u32 = 0x55D0;
const ID_PRIMARY_R_X: u32 = 0x55D1;
const ID_PRIMARY_R_Y: u32 = 0x55D2;
const ID_PRIMARY_G_X: u32 = 0x55D3;
const ID_PRIMARY_G_Y: u32 = 0x55D4;
const ID_PRIMARY_B_X: u32 = 0x55D5;
const ID_PRIMARY_B_Y: u32 = 0x55D6;
const ID_WHITE_X: u32 = 0x55D7;
const ID_WHITE_Y: u32 = 0x55D8;
const ID_LUM_MAX: u32 = 0x55D9;
const ID_LUM_MIN: u32 = 0x55DA;
const ID_BLOCK_ADD_MAPPING: u32 = 0x41E4;
const ID_BLOCK_ADD_ID_TYPE: u32 = 0x41E7;
const ID_BLOCK_ADD_ID_EXTRA: u32 = 0x41ED;
const ID_AUDIO: u32 = 0xE1;
const ID_SAMPLING_FREQ: u32 = 0xB5;
const ID_OUTPUT_SAMPLING_FREQ: u32 = 0x78B5;
const ID_CHANNELS: u32 = 0x9F;
const ID_BIT_DEPTH: u32 = 0x6264;
const ID_CONTENT_ENCODINGS: u32 = 0x6D80;
const ID_CONTENT_ENCODING: u32 = 0x6240;
const ID_CONTENT_ENCODING_SCOPE: u32 = 0x5032;
const ID_CONTENT_ENCODING_TYPE: u32 = 0x5033;
const ID_CONTENT_COMPRESSION: u32 = 0x5034;
const ID_CONTENT_COMP_ALGO: u32 = 0x4254;
const ID_CONTENT_COMP_SETTINGS: u32 = 0x4255;
const ID_CUES: u32 = 0x1C53_BB6B;
const ID_CUE_POINT: u32 = 0xBB;
const ID_CUE_TIME: u32 = 0xB3;
const ID_CUE_TRACK_POSITIONS: u32 = 0xB7;
const ID_CUE_TRACK: u32 = 0xF7;
const ID_CUE_CLUSTER_POSITION: u32 = 0xF1;
const ID_CLUSTER: u32 = 0x1F43_B675;
const ID_CLUSTER_TIMECODE: u32 = 0xE7;
const ID_SIMPLE_BLOCK: u32 = 0xA3;
const ID_BLOCK_GROUP: u32 = 0xA0;
const ID_BLOCK: u32 = 0xA1;
const ID_BLOCK_DURATION: u32 = 0x9B;
const ID_REFERENCE_BLOCK: u32 = 0xFB;
const ID_TAGS: u32 = 0x1254_C367;
const ID_CHAPTERS: u32 = 0x1043_A770;
const ID_EDITION_ENTRY: u32 = 0x45B9;
const ID_CHAPTER_ATOM: u32 = 0xB6;
const ID_CHAPTER_TIME_START: u32 = 0x91;
const ID_CHAPTER_TIME_END: u32 = 0x92;
const ID_CHAPTER_DISPLAY: u32 = 0x80;
const ID_CHAP_STRING: u32 = 0x85;
const ID_ATTACHMENTS: u32 = 0x1941_A469;
const ID_ATTACHED_FILE: u32 = 0x61A7;
const ID_FILE_NAME: u32 = 0x466E;
const ID_FILE_MIME_TYPE: u32 = 0x4660;
const ID_FILE_DATA: u32 = 0x465C;

const MAX_INFO_BYTES: usize = 1024 * 1024;
const MAX_TRACKS_BYTES: usize = 16 * 1024 * 1024;
const MAX_CUES_BYTES: usize = 64 * 1024 * 1024;
const MAX_CHAPTERS_BYTES: usize = 4 * 1024 * 1024;
const MAX_SEEKHEAD_BYTES: usize = 1024 * 1024;
const MAX_BLOCK_BYTES: usize = 32 * 1024 * 1024;
const MAX_MKV_ATTACHMENTS: usize = 1024;
const ATTACHMENT_META_BUF_BYTES: usize = 4 * 1024;
const CLUSTER_READ_BUF_BYTES: usize = 256 * 1024;
const AUDIO_CLUSTER_READ_BUF_BYTES: usize = 16 * 1024;
const SUBTITLE_CLUSTER_READ_BUF_BYTES: usize = 16 * 1024;
const SAMPLE_CLUSTER_READ_BUF_BYTES: usize = 16 * 1024;
const MAX_AUDIO_CUE_STALENESS_MS: i64 = 10_000;

/// Returns true if the leading bytes start with the EBML header ID `0x1A 0x45 0xDF 0xA3`.
pub fn looks_like_ebml(head: &[u8]) -> bool {
    head.len() >= 4 && head[0..4] == [0x1A, 0x45, 0xDF, 0xA3]
}

#[derive(Debug)]
pub enum MkvError {
    Eof,
    Unsupported(&'static str),
    Invalid(&'static str),
    Io(std::io::Error),
}

impl From<std::io::Error> for MkvError {
    fn from(e: std::io::Error) -> Self {
        MkvError::Io(e)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum MkvTrackKind {
    Video,
    Audio,
    Subtitle,
    Other,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MkvContentEncoding {
    None,
    /// Matroska `ContentCompAlgo == 3`: prepend these stripped bytes to every frame.
    HeaderStripping(Vec<u8>),
    /// Encryption or zlib/bz2/lzo compression (or compressed CodecPrivate) -> FFmpeg fallback.
    Unsupported,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct MkvCue {
    pub track_number: u64,
    pub time_ticks: u64,
    pub cluster_file_offset: u64,
}

/// Metadata and exact file-offset span for one Matroska `AttachedFile` entry.
/// Parsed without reading `FileData` payload bytes so probing font-heavy MKVs
/// never touches 30-80 MiB of embedded fonts unless explicitly requested.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MkvAttachmentMeta {
    /// Virtual stream index matching libavformat (`tracks.len() + ordinal`).
    pub stream_index: i32,
    pub filename: String,
    pub mime_type: String,
    pub data_offset: u64,
    pub data_len: u64,
}

impl MkvAttachmentMeta {
    fn estimated_heap_bytes(&self) -> usize {
        std::mem::size_of::<Self>() + self.filename.len() + self.mime_type.len()
    }
}

#[derive(Debug, Clone)]
pub struct MkvTrack {
    /// 0-based `TrackEntry` ordinal matching libavformat `AVStream.index`.
    pub stream_index: i32,
    /// Matroska `TrackNumber` referenced by `Cues` and `SimpleBlock`/`Block`.
    pub track_number: u64,
    pub kind: MkvTrackKind,
    pub codec_id: String,
    pub codec_name: String,
    pub cmaf_codec: Option<Codec>,
    pub raw_audio_codec_id: u8,
    pub is_text_subtitle: bool,
    pub default_duration_ns: u64,
    pub codec_delay_ns: u64,
    pub seek_pre_roll_ns: u64,
    pub language: String,
    pub title: String,
    pub is_default: bool,
    pub is_forced: bool,

    // Video metadata
    pub width: u16,
    pub height: u16,
    pub bit_depth: u8,
    /// Matroska `FlagInterlaced`: 0 = undetermined, 1 = interlaced, 2 = progressive.
    pub flag_interlaced: u8,
    pub pixel_aspect: Option<[u32; 2]>,
    pub color_info: Option<VideoColorInfo>,
    pub mastering_display: Option<[u8; 24]>,
    pub content_light_level: Option<[u8; 4]>,
    pub sample_entry_type: Option<[u8; 4]>,
    pub dv_profile: i32,
    pub dv_bl_compat_id: i32,
    pub dv_el_present: bool,
    pub dv_config_box_type: Option<[u8; 4]>,
    pub dv_config: Option<Vec<u8>>,

    // Audio metadata
    pub sample_rate: u32,
    pub channels: u16,
    pub sample_size: u16,

    /// Raw `CodecPrivate` (normalized for FLAC/AAC when needed).
    pub codec_config: Vec<u8>,
    /// Raw-audio extradata (empty for AC-3/E-AC-3/DTS/TrueHD; 34B STREAMINFO for FLAC).
    pub raw_audio_config: Vec<u8>,
    pub content_encoding: MkvContentEncoding,
}

impl MkvTrack {
    pub fn canonical_timescale(&self, timecode_scale_ns: u64) -> u32 {
        canonical_timescale_from_rational(
            self.kind == MkvTrackKind::Video,
            self.cmaf_codec,
            timecode_scale_ns.max(1),
            1_000_000_000,
            self.sample_rate,
        )
    }

    pub fn default_sample_duration_canonical(&self, timecode_scale_ns: u64) -> u32 {
        let ts = self.canonical_timescale(timecode_scale_ns);
        if self.default_duration_ns > 0 {
            let dur = rescale_ticks(
                self.default_duration_ns.min(i64::MAX as u64) as i64,
                1,
                1_000_000_000,
                1,
                ts as u64,
            );
            if dur > 0 && dur <= u32::MAX as i64 {
                return dur as u32;
            }
        }
        if self.cmaf_codec == Some(Codec::Opus) {
            return rescale_audio_samples_to_ts(960, 48_000, ts as u64);
        }
        let samples: u32 = match self.cmaf_codec {
            Some(Codec::Aac) => 1024,
            Some(Codec::Ac3) | Some(Codec::Eac3) => 1536,
            Some(Codec::Flac) => flac_streaminfo_blocksize(&self.raw_audio_config).unwrap_or(4096),
            _ => match self.raw_audio_codec_id {
                GBRA_CODEC_TRUEHD | GBRA_CODEC_MLP => truehd_samples_for_rate(self.sample_rate),
                GBRA_CODEC_DTS => 512,
                GBRA_CODEC_FLAC => {
                    flac_streaminfo_blocksize(&self.raw_audio_config).unwrap_or(4096)
                }
                GBRA_CODEC_AC3 | GBRA_CODEC_EAC3 => 1536,
                _ => 0,
            },
        };
        rescale_audio_samples_to_ts(samples, self.sample_rate, ts as u64)
    }

    /// Computes the deterministic track-level `elst.media_time` offset (in
    /// `canonical_timescale` ticks) shared by `remux_init` and every
    /// `remux_segment` so Closed-GOP B-frame synthesis keeps `DTS <= PTS`
    /// (`cts_offset >= 0`) while presentation aligns `PTS[0] == 0`.
    pub fn video_media_time_offset(&self, timecode_scale_ns: u64) -> i64 {
        if self.kind != MkvTrackKind::Video {
            return 0;
        }
        let reorder_frames: u32 = match self.cmaf_codec {
            Some(Codec::H264) => parse_h264_avcc_reorder_frames(&self.codec_config).unwrap_or(4),
            Some(Codec::Hevc) => parse_hevc_hvcc_reorder_frames(&self.codec_config).unwrap_or(4),
            Some(Codec::Av1) => 4,
            _ => 0,
        };
        if reorder_frames == 0 {
            return 0;
        }
        let ts = self.canonical_timescale(timecode_scale_ns);
        let mut frame_dur = self.default_sample_duration_canonical(timecode_scale_ns);
        if frame_dur == 0 {
            frame_dur = rescale_ticks(1, 1, 24, 1, ts as u64).clamp(1, u32::MAX as i64) as u32;
        }
        (reorder_frames as i64).saturating_mul(frame_dur as i64)
    }

    /// Converts Matroska audio `CodecDelay` (nanoseconds) directly into exact
    /// `target_ts` ticks without intermediate `timecode_scale_ns` rounding
    /// (e.g. Opus 6.5 ms -> exact 312 ticks @ 48 kHz instead of 7 ms / 336 ticks).
    pub fn audio_codec_delay_ticks(&self, target_ts: u64) -> i64 {
        if self.kind != MkvTrackKind::Audio || self.codec_delay_ns == 0 || target_ts == 0 {
            return 0;
        }
        rescale_ticks(
            self.codec_delay_ns.min(i64::MAX as u64) as i64,
            1,
            1_000_000_000,
            1,
            target_ts,
        )
        .max(0)
    }

    pub fn to_track_config(
        &self,
        track_id: u32,
        timecode_scale_ns: u64,
    ) -> Result<TrackConfig, String> {
        let Some(codec) = self.cmaf_codec else {
            return Err(format!("codec '{}' is not CMAF-muxable", self.codec_name));
        };
        let timescale = self.canonical_timescale(timecode_scale_ns);
        if codec.is_video() {
            let mut tc = TrackConfig::video(codec, self.width, self.height, timescale);
            tc.track_id = if track_id == 0 { 1 } else { track_id };
            tc.language = self.language.clone();
            tc.bit_depth = self.bit_depth;
            tc.pixel_aspect = self.pixel_aspect.map(|[n, d]| (n, d));
            tc.color_info = self.color_info;
            tc.mastering_display = self.mastering_display;
            tc.content_light_level = self.content_light_level;
            tc.sample_entry_type = self.sample_entry_type;
            tc.dv_config_box_type = self.dv_config_box_type;
            tc.dv_config = self.dv_config.clone();
            tc.codec_config = self.codec_config.clone();
            tc.default_sample_duration = self.default_sample_duration_canonical(timecode_scale_ns);
            tc.media_time_offset = self.video_media_time_offset(timecode_scale_ns);
            Ok(tc)
        } else {
            let sr = if self.sample_rate > 0 {
                self.sample_rate
            } else {
                timescale
            };
            let mut tc = TrackConfig::audio(codec, sr, self.channels);
            tc.track_id = if track_id == 0 { 1 } else { track_id };
            tc.timescale = timescale;
            tc.language = self.language.clone();
            if self.sample_size > 0 {
                tc.sample_size = self.sample_size;
            }
            tc.default_sample_duration = self.default_sample_duration_canonical(timecode_scale_ns);
            tc.media_time_offset = self.audio_codec_delay_ticks(timescale as u64);
            tc.codec_config = self.codec_config.clone();
            Ok(tc)
        }
    }

    fn estimated_heap_bytes(&self) -> usize {
        std::mem::size_of::<Self>()
            + self.codec_id.len()
            + self.codec_name.len()
            + self.language.len()
            + self.title.len()
            + self.codec_config.len()
            + self.raw_audio_config.len()
            + self.dv_config.as_ref().map_or(0, |v| v.len())
            + match &self.content_encoding {
                MkvContentEncoding::HeaderStripping(v) => v.len(),
                _ => 0,
            }
    }
}

/// Parsed Matroska/WebM container headers cached in RAM, with lazy `Cues` and
/// `Attachments` metadata resolution so header-only probing never seeks to EOF
/// `Cues` or scans 30+ `AttachedFile` headers unless actually needed.
#[derive(Debug, Clone)]
pub struct ParsedMkv {
    pub file_size: u64,
    pub container: String,
    pub segment_data_offset: u64,
    pub segment_end: u64,
    pub first_cluster_offset: u64,
    pub timecode_scale_ns: u64,
    pub duration_ms: i64,
    pub tracks: Vec<MkvTrack>,
    pub chapters: Vec<ProbeChapterFact>,
    cues_elem_offset: Option<u64>,
    attachments_span: Option<(u64, u64)>,
    attachments_elem_offset: Option<u64>,
    deferred_seekheads: Vec<u64>,
    cues_cell: OnceLock<Option<Vec<MkvCue>>>,
    attachments_cell: OnceLock<Vec<MkvAttachmentMeta>>,
}

impl ParsedMkv {
    /// Parses EBML header, `SeekHead`, `Info`, `Tracks`, and `Chapters` via `pread`
    /// without reading `Cues` or scanning `Attachments` entries. Callers that need
    /// `Cues` (indexing, seeking, keyframe sampling) or `Attachments` (font
    /// extraction) populate them lazily via [`Self::ensure_cues`] and
    /// [`Self::ensure_attachments`].
    pub fn parse_headers<S: PreadSource + ?Sized>(file: &S, file_size: u64) -> Result<Self, MkvError> {
        let mut reader = BufferedPread::new(file, file_size, 0, 64 * 1024);

        // 1. Parse EBML Header
        let (ebml_id, ebml_size) = read_elem_hdr(&mut reader)?;
        if ebml_id != ID_EBML {
            return Err(MkvError::Invalid("missing EBML header"));
        }
        let ebml_len = ebml_size.ok_or(MkvError::Invalid("unknown EBML header size"))?;
        if ebml_len > 64 * 1024 {
            return Err(MkvError::Unsupported("oversized EBML header"));
        }
        let mut ebml_body = Vec::new();
        reader.read_exact_into(ebml_len as usize, &mut ebml_body)?;
        let doc_type = parse_ebml_doctype(&ebml_body)?;
        let container = match doc_type.as_str() {
            "matroska" => "mkv".to_string(),
            "webm" => "webm".to_string(),
            _ => return Err(MkvError::Unsupported("unsupported EBML DocType")),
        };

        // 2. Locate Segment element
        let (seg_id, seg_size) = read_elem_hdr(&mut reader)?;
        if seg_id != ID_SEGMENT {
            return Err(MkvError::Invalid("missing Matroska Segment"));
        }
        let segment_data_offset = reader.pos();
        let segment_end = match seg_size {
            Some(sz) => segment_data_offset.saturating_add(sz).min(file_size),
            None => file_size,
        };

        // 3. Walk top-level children before the first Cluster to find
        //    SeekHead/Info/Tracks/Chapters and record lazy offsets for Cues/Attachments.
        let mut seek_targets: Vec<(u32, u64)> = Vec::new();
        let mut info_parsed: Option<(u64, i64)> = None;
        let mut tracks_parsed: Option<Vec<MkvTrack>> = None;
        let mut cues_elem_offset: Option<u64> = None;
        let mut chapters_raw: Option<Vec<u8>> = None;
        let mut attachments_span: Option<(u64, u64)> = None;
        let mut attachments_elem_offset: Option<u64> = None;
        let mut first_cluster_offset = segment_end;
        let mut top_elems = 0usize;

        while reader.pos() < segment_end && top_elems < 128 {
            top_elems += 1;
            let elem_start = reader.pos();
            let (id, size_opt) = match read_elem_hdr(&mut reader) {
                Ok(v) => v,
                Err(_) => break,
            };
            if id == ID_CLUSTER {
                first_cluster_offset = elem_start;
                break;
            }
            let Some(sz) = size_opt else {
                break;
            };
            let body_off = reader.pos();
            let elem_end = body_off.saturating_add(sz).min(segment_end);

            match id {
                ID_SEEK_HEAD if sz <= MAX_SEEKHEAD_BYTES as u64 => {
                    let mut buf = Vec::new();
                    reader.read_exact_into(sz as usize, &mut buf)?;
                    parse_seek_head(&buf, segment_data_offset, &mut seek_targets);
                }
                ID_INFO if info_parsed.is_none() && sz <= MAX_INFO_BYTES as u64 => {
                    let mut buf = Vec::new();
                    reader.read_exact_into(sz as usize, &mut buf)?;
                    info_parsed = Some(parse_info(&buf)?);
                }
                ID_TRACKS if tracks_parsed.is_none() && sz <= MAX_TRACKS_BYTES as u64 => {
                    let mut buf = Vec::new();
                    reader.read_exact_into(sz as usize, &mut buf)?;
                    tracks_parsed = Some(parse_tracks(&buf)?);
                }
                ID_CUES if cues_elem_offset.is_none() && sz <= MAX_CUES_BYTES as u64 => {
                    cues_elem_offset = Some(elem_start);
                    reader.seek_to(elem_end);
                }
                ID_CHAPTERS if chapters_raw.is_none() && sz <= MAX_CHAPTERS_BYTES as u64 => {
                    let mut buf = Vec::new();
                    reader.read_exact_into(sz as usize, &mut buf)?;
                    chapters_raw = Some(buf);
                }
                ID_ATTACHMENTS if attachments_span.is_none() => {
                    attachments_span = Some((body_off, elem_end));
                    // When SeekHead, Info, and Tracks are already parsed and an
                    // inline Attachments block extends past the initial 64 KiB
                    // head window (e.g. multi-MiB embedded fonts before Cluster 0),
                    // stop walking inline elements instead of seeking past the
                    // fonts just to spot ID_CLUSTER. Step 4 still checks SeekHead
                    // for Chapters, and Cluster 0 resolves lazily when needed.
                    if info_parsed.is_some()
                        && tracks_parsed.is_some()
                        && !seek_targets.is_empty()
                        && elem_end > 64 * 1024
                    {
                        break;
                    }
                    reader.seek_to(elem_end);
                }
                _ => {
                    reader.seek_to(elem_end);
                }
            }
        }

        // 4. Follow SeekHead pointers for Info/Tracks/Chapters and record lazy
        //    offsets for Cues/Attachments. Only chase chained SeekHeads eagerly if
        //    required header sections (Info/Tracks) are still missing; otherwise
        //    defer them so header-only probing avoids an extra EOF seek.
        let mut deferred_seekheads: Vec<u64> = Vec::new();
        let mut visited_seekheads: Vec<u64> = Vec::new();
        let scan_targets = |targets: &[(u32, u64)],
                            visited: &[u64],
                            info_parsed: &mut Option<(u64, i64)>,
                            tracks_parsed: &mut Option<Vec<MkvTrack>>,
                            cues_elem_offset: &mut Option<u64>,
                            chapters_raw: &mut Option<Vec<u8>>,
                            attachments_elem_offset: &mut Option<u64>,
                            deferred_seekheads: &mut Vec<u64>|
         -> Result<(), MkvError> {
            for &(tid, abs_off) in targets {
                if abs_off < segment_data_offset || abs_off >= segment_end {
                    continue;
                }
                match tid {
                    ID_SEEK_HEAD => {
                        if !deferred_seekheads.contains(&abs_off) && !visited.contains(&abs_off) {
                            deferred_seekheads.push(abs_off);
                        }
                    }
                    ID_INFO if info_parsed.is_none() => {
                        if let Ok(buf) = read_element_body_at(
                            file,
                            file_size,
                            abs_off,
                            ID_INFO,
                            MAX_INFO_BYTES,
                        ) {
                            *info_parsed = Some(parse_info(&buf)?);
                        }
                    }
                    ID_TRACKS if tracks_parsed.is_none() => {
                        if let Ok(buf) = read_element_body_at(
                            file,
                            file_size,
                            abs_off,
                            ID_TRACKS,
                            MAX_TRACKS_BYTES,
                        ) {
                            *tracks_parsed = Some(parse_tracks(&buf)?);
                        }
                    }
                    ID_CUES if cues_elem_offset.is_none() => {
                        *cues_elem_offset = Some(abs_off);
                    }
                    ID_CHAPTERS if chapters_raw.is_none() => {
                        if let Ok(buf) = read_element_body_at(
                            file,
                            file_size,
                            abs_off,
                            ID_CHAPTERS,
                            MAX_CHAPTERS_BYTES,
                        ) {
                            *chapters_raw = Some(buf);
                        }
                    }
                    ID_ATTACHMENTS
                        if attachments_span.is_none() && attachments_elem_offset.is_none() =>
                    {
                        *attachments_elem_offset = Some(abs_off);
                    }
                    _ => {}
                }
            }
            Ok(())
        };

        scan_targets(
            &seek_targets,
            &visited_seekheads,
            &mut info_parsed,
            &mut tracks_parsed,
            &mut cues_elem_offset,
            &mut chapters_raw,
            &mut attachments_elem_offset,
            &mut deferred_seekheads,
        )?;

        // Follow chained SeekHeads (only present in legacy multi-SeekHead MKVs)
        // when any probe-visible section (Info, Tracks, Chapters, Attachments)
        // has not yet been located so we never silently drop EOF chapters/fonts.
        while (info_parsed.is_none()
            || tracks_parsed.is_none()
            || chapters_raw.is_none()
            || (attachments_span.is_none() && attachments_elem_offset.is_none()))
            && !deferred_seekheads.is_empty()
            && visited_seekheads.len() < 4
        {
            let abs_off = deferred_seekheads.remove(0);
            visited_seekheads.push(abs_off);
            if let Ok(buf) = read_element_body_at(
                file,
                file_size,
                abs_off,
                ID_SEEK_HEAD,
                MAX_SEEKHEAD_BYTES,
            ) {
                let mut chained = Vec::new();
                parse_seek_head(&buf, segment_data_offset, &mut chained);
                scan_targets(
                    &chained,
                    &visited_seekheads,
                    &mut info_parsed,
                    &mut tracks_parsed,
                    &mut cues_elem_offset,
                    &mut chapters_raw,
                    &mut attachments_elem_offset,
                    &mut deferred_seekheads,
                )?;
            }
        }

        let Some((timecode_scale_ns, duration_ms)) = info_parsed else {
            return Err(MkvError::Unsupported("missing Matroska Info"));
        };
        let Some(tracks) = tracks_parsed else {
            return Err(MkvError::Unsupported("missing Matroska Tracks"));
        };
        if tracks.is_empty() {
            return Err(MkvError::Unsupported("empty Matroska Tracks"));
        }

        let chapters = chapters_raw
            .as_deref()
            .map(|b| parse_chapters(b, duration_ms))
            .unwrap_or_default();

        Ok(ParsedMkv {
            file_size,
            container,
            segment_data_offset,
            segment_end,
            first_cluster_offset,
            timecode_scale_ns: if timecode_scale_ns > 0 {
                timecode_scale_ns
            } else {
                1_000_000
            },
            duration_ms,
            tracks,
            chapters,
            cues_elem_offset,
            attachments_span,
            attachments_elem_offset,
            deferred_seekheads,
            cues_cell: OnceLock::new(),
            attachments_cell: OnceLock::new(),
        })
    }

    /// Parses EBML header, `SeekHead`, `Info`, `Tracks`, `Cues`, and `Attachments`
    /// eagerly via `pread` without scanning media Clusters.
    pub fn parse<S: PreadSource + ?Sized>(file: &S, file_size: u64) -> Result<Self, MkvError> {
        let mut mkv = Self::parse_headers(file, file_size)?;
        let Some(cues) = mkv.ensure_cues(file) else {
            return Err(MkvError::Unsupported("missing Matroska Cues"));
        };
        if mkv.first_cluster_offset >= mkv.segment_end {
            mkv.first_cluster_offset = cues
                .iter()
                .map(|c| c.cluster_file_offset)
                .min()
                .unwrap_or(mkv.segment_data_offset);
        }
        let _ = mkv.ensure_attachments(file);
        Ok(mkv)
    }

    /// Returns true if the Matroska Segment header or `SeekHead` advertises an
    /// `Attachments` section (even before scanning individual `AttachedFile` entries).
    pub fn has_attachments_section(&self) -> bool {
        self.attachments_span.is_some() || self.attachments_elem_offset.is_some()
    }

    /// Lazily resolves and caches Matroska `Cues` from `file` on first demand.
    /// Returns `None` if the container lacks `Cues` or an I/O read fails.
    pub fn ensure_cues<S: PreadSource + ?Sized>(&self, file: &S) -> Option<&[MkvCue]> {
        if let Some(cached) = self.cues_cell.get() {
            return cached.as_deref();
        }
        let mut cues_off = self.cues_elem_offset;
        if cues_off.is_none() && !self.deferred_seekheads.is_empty() {
            cues_off = self.find_deferred_target(file, ID_CUES)?;
        }
        let resolved = match cues_off {
            Some(abs_off) => {
                match read_element_body_at(file, self.file_size, abs_off, ID_CUES, MAX_CUES_BYTES) {
                    Ok(buf) => {
                        let mut cues = parse_cues(&buf, self.segment_data_offset);
                        if cues.is_empty() {
                            None
                        } else {
                            cues.sort_by_key(|c| {
                                (c.time_ticks, c.cluster_file_offset, c.track_number)
                            });
                            Some(cues)
                        }
                    }
                    Err(MkvError::Io(_)) => return None,
                    Err(_) => None,
                }
            }
            None => None,
        };
        let _ = self.cues_cell.set(resolved);
        self.cues_cell.get().and_then(|v| v.as_deref())
    }

    /// Lazily resolves and caches Matroska `Attachments` metadata (`AttachedFile`
    /// headers only, skipping `FileData` payloads) from `file` on first demand.
    pub fn ensure_attachments<S: PreadSource + ?Sized>(
        &self,
        file: &S,
    ) -> Option<&[MkvAttachmentMeta]> {
        if let Some(cached) = self.attachments_cell.get() {
            return Some(cached.as_slice());
        }
        let span = if let Some(sp) = self.attachments_span {
            Some(sp)
        } else {
            let mut att_off = self.attachments_elem_offset;
            if att_off.is_none() && !self.deferred_seekheads.is_empty() {
                att_off = self.find_deferred_target(file, ID_ATTACHMENTS)?;
            }
            match att_off {
                Some(abs_off) => {
                    let mut hdr_reader = BufferedPread::new(file, self.file_size, abs_off, 64);
                    match read_elem_hdr(&mut hdr_reader) {
                        Ok((ID_ATTACHMENTS, Some(sz))) => {
                            let body_off = hdr_reader.pos();
                            let elem_end = body_off.saturating_add(sz).min(self.segment_end);
                            Some((body_off, elem_end))
                        }
                        Err(MkvError::Io(_)) => return None,
                        _ => None,
                    }
                }
                None => None,
            }
        };
        let parsed = match span {
            Some((body_off, elem_end)) => parse_attachments_meta(
                file,
                self.file_size,
                body_off,
                elem_end,
                self.tracks.len() as i32,
            ),
            None => Vec::new(),
        };
        let _ = self.attachments_cell.set(parsed);
        self.attachments_cell.get().map(|v| v.as_slice())
    }

    /// Follows deferred chained `SeekHead` pointers to locate `target_id`.
    /// Returns `None` on transient I/O error, `Some(None)` if definitively absent.
    fn find_deferred_target<S: PreadSource + ?Sized>(
        &self,
        file: &S,
        target_id: u32,
    ) -> Option<Option<u64>> {
        let mut queue = self.deferred_seekheads.clone();
        let mut visited: Vec<u64> = Vec::new();
        while !queue.is_empty() && visited.len() < 4 {
            let abs_off = queue.remove(0);
            if visited.contains(&abs_off) {
                continue;
            }
            visited.push(abs_off);
            let buf = match read_element_body_at(
                file,
                self.file_size,
                abs_off,
                ID_SEEK_HEAD,
                MAX_SEEKHEAD_BYTES,
            ) {
                Ok(b) => b,
                Err(MkvError::Io(_)) => return None,
                Err(_) => continue,
            };
            let mut targets = Vec::new();
            parse_seek_head(&buf, self.segment_data_offset, &mut targets);
            for (tid, off) in targets {
                if off < self.segment_data_offset || off >= self.segment_end {
                    continue;
                }
                if tid == target_id {
                    return Some(Some(off));
                }
                if tid == ID_SEEK_HEAD && !visited.contains(&off) && !queue.contains(&off) {
                    queue.push(off);
                }
            }
        }
        Some(None)
    }

    pub(crate) fn effective_first_cluster_offset<S: PreadSource + ?Sized>(&self, file: &S) -> u64 {
        if self.first_cluster_offset < self.segment_end {
            return self.first_cluster_offset;
        }
        if let Some(cues) = self.ensure_cues(file) {
            if let Some(min_off) = cues.iter().map(|c| c.cluster_file_offset).min() {
                return min_off;
            }
        }
        if let Some((_, att_end)) = self.attachments_span {
            if att_end < self.segment_end {
                return att_end;
            }
        }
        self.segment_data_offset
    }

    pub fn estimated_heap_bytes(&self) -> usize {
        std::mem::size_of::<Self>()
            + self.container.len()
            + self
                .tracks
                .iter()
                .map(MkvTrack::estimated_heap_bytes)
                .sum::<usize>()
            + self
                .cues_cell
                .get()
                .and_then(|c| c.as_ref())
                .map_or(0, |c| c.len() * std::mem::size_of::<MkvCue>())
            + self
                .chapters
                .iter()
                .map(|c| std::mem::size_of::<ProbeChapterFact>() + c.title.len())
                .sum::<usize>()
            + self.attachments_cell.get().map_or(0, |atts| {
                atts.iter()
                    .map(MkvAttachmentMeta::estimated_heap_bytes)
                    .sum::<usize>()
            })
            + self.deferred_seekheads.len() * std::mem::size_of::<u64>()
    }

    pub fn find_track(&self, stream_index: i32, fallback_kind: MkvTrackKind) -> Option<&MkvTrack> {
        if stream_index >= 0 {
            return self.tracks.iter().find(|t| t.stream_index == stream_index);
        }
        self.tracks.iter().find(|t| t.kind == fallback_kind)
    }

    pub(crate) fn cue_time_ms(&self, cue: MkvCue) -> i64 {
        let t = cue.time_ticks.min(i64::MAX as u64) as i64;
        rescale_ticks(t, self.timecode_scale_ns, 1_000_000_000, 1, 1000).max(0)
    }

    pub(crate) fn cues_for_track<S: PreadSource + ?Sized>(
        &self,
        file: &S,
        track_number: u64,
    ) -> Vec<MkvCue> {
        let Some(cues) = self.ensure_cues(file) else {
            return Vec::new();
        };
        let mut out: Vec<MkvCue> = cues
            .iter()
            .copied()
            .filter(|c| c.track_number == track_number)
            .collect();
        out.sort_by_key(|c| (c.time_ticks, c.cluster_file_offset));
        out.dedup_by_key(|c| (c.time_ticks, c.cluster_file_offset));
        out
    }

    /// Finds the best starting Cluster byte offset for seeking backward to `target_ms`.
    pub(crate) fn seek_cluster_offset<S: PreadSource + ?Sized>(
        &self,
        file: &S,
        track_number: u64,
        target_ms: i64,
    ) -> u64 {
        let first_cluster = self.effective_first_cluster_offset(file);
        if target_ms <= 0 {
            return first_cluster;
        }
        let Some(cues) = self.ensure_cues(file) else {
            return first_cluster;
        };
        let target_ticks = rescale_ticks(
            target_ms,
            1,
            1000,
            self.timecode_scale_ns.max(1),
            1_000_000_000,
        )
        .max(0) as u64;

        // Binary-search sorted `cues` for the last entry with `time_ticks <= target_ticks`.
        let upper = cues.partition_point(|c| c.time_ticks <= target_ticks);
        if upper == 0 {
            return first_cluster;
        }
        let nearest = cues[upper - 1];
        // Prefer a cue matching `track_number` only when it is near `nearest` (within 10s),
        // preventing sparse/single t=0 audio CuePoints from triggering a full-file scan.
        let max_stale_ticks = rescale_ticks(
            MAX_AUDIO_CUE_STALENESS_MS,
            1,
            1000,
            self.timecode_scale_ns.max(1),
            1_000_000_000,
        )
        .max(0) as u64;
        if let Some(c) = cues[..upper]
            .iter()
            .rev()
            .find(|c| c.track_number == track_number)
        {
            if nearest.time_ticks.saturating_sub(c.time_ticks) <= max_stale_ticks {
                return c.cluster_file_offset;
            }
        }
        nearest.cluster_file_offset
    }

    /// Builds a `BuildIndexResult` directly from parsed `Tracks` and lazily loaded `Cues`.
    /// Returns `None` if video `Cues` are absent/incomplete so caller falls back to FFmpeg.
    pub fn build_index<S: PreadSource + ?Sized>(
        &self,
        file: &S,
        spec: &BuildIndexSpec,
    ) -> Option<BuildIndexResult> {
        let grid_ms = if spec.grid_ms > 0 {
            spec.grid_ms
        } else {
            DEFAULT_GRID_MS
        };
        let mut duration_ms = self.duration_ms;

        let chosen_video = if spec.video_stream_index >= 0 {
            self.tracks
                .iter()
                .find(|t| t.stream_index == spec.video_stream_index && t.kind == MkvTrackKind::Video)
        } else {
            self.tracks.iter().find(|t| t.kind == MkvTrackKind::Video)
        };

        let video_idx = chosen_video.map_or(-1, |t| t.stream_index);
        let video_track = chosen_video.map(|vt| {
            let timescale = vt.canonical_timescale(self.timecode_scale_ns);
            let dur_ticks = if duration_ms > 0 {
                ((duration_ms as u128 * timescale as u128) / 1000) as u64
            } else {
                0
            };
            IndexVideoTrack {
                stream_index: vt.stream_index,
                codec: vt.codec_name.clone(),
                cmaf_muxable: vt.cmaf_codec.is_some(),
                timescale,
                duration_ticks: dur_ticks,
                width: vt.width,
                height: vt.height,
                bit_depth: vt.bit_depth,
                language: vt.language.clone(),
                pixel_aspect: vt.pixel_aspect,
                color_info: vt.color_info.map(|c| IndexColorInfo {
                    colour_primaries: c.primaries,
                    transfer_characteristics: c.transfer,
                    matrix_coefficients: c.matrix,
                    full_range: c.full_range,
                }),
                sample_entry_type: vt
                    .sample_entry_type
                    .map(|b| String::from_utf8_lossy(&b).into_owned())
                    .unwrap_or_default(),
                mastering_display_b64: vt
                    .mastering_display
                    .map(|b| encode_base64(&b))
                    .unwrap_or_default(),
                content_light_level_b64: vt
                    .content_light_level
                    .map(|b| encode_base64(&b))
                    .unwrap_or_default(),
                dv_profile: vt.dv_profile,
                dv_bl_compat_id: vt.dv_bl_compat_id,
                dv_el_present: vt.dv_el_present,
                dv_config_box_type: vt
                    .dv_config_box_type
                    .map(|b| String::from_utf8_lossy(&b).into_owned())
                    .unwrap_or_default(),
                dv_config_b64: vt
                    .dv_config
                    .as_deref()
                    .map(encode_base64)
                    .unwrap_or_default(),
                codec_config_b64: encode_base64(&vt.codec_config),
                default_sample_duration: vt.default_sample_duration_canonical(self.timecode_scale_ns),
            }
        });

        let mut audio_tracks = Vec::new();
        let mut subtitle_tracks = Vec::new();
        for t in &self.tracks {
            match t.kind {
                MkvTrackKind::Audio => {
                    if !spec.audio_stream_indices.is_empty()
                        && !spec.audio_stream_indices.contains(&t.stream_index)
                    {
                        continue;
                    }
                    let timescale = t.canonical_timescale(self.timecode_scale_ns);
                    audio_tracks.push(IndexAudioTrack {
                        stream_index: t.stream_index,
                        codec: t.codec_name.clone(),
                        codec_id: t.codec_name.clone(),
                        cmaf_muxable: t.cmaf_codec.is_some(),
                        raw_audio_codec_id: t.raw_audio_codec_id,
                        timescale,
                        sample_rate: if t.sample_rate > 0 {
                            t.sample_rate
                        } else {
                            timescale
                        },
                        channels: t.channels,
                        sample_size: if t.sample_size > 0 { t.sample_size } else { 16 },
                        language: t.language.clone(),
                        title: t.title.clone(),
                        is_default: t.is_default,
                        is_forced: t.is_forced,
                        codec_config_b64: encode_base64(&t.codec_config),
                    });
                }
                MkvTrackKind::Subtitle => {
                    subtitle_tracks.push(IndexSubtitleTrack {
                        stream_index: t.stream_index,
                        codec: t.codec_name.clone(),
                        is_text: t.is_text_subtitle,
                        language: t.language.clone(),
                        title: t.title.clone(),
                        is_default: t.is_default,
                        is_forced: t.is_forced,
                        codec_private_b64: encode_base64(&t.codec_config),
                    });
                }
                _ => {}
            }
        }

        let mut keyframes = Vec::new();
        let mut total_video_samples = 0i32;

        if let Some(vt) = chosen_video {
            let v_cues = self.cues_for_track(file, vt.track_number);
            if v_cues.is_empty() || (v_cues.len() == 1 && duration_ms > grid_ms) {
                return None;
            }
            let target_ts = vt.canonical_timescale(self.timecode_scale_ns) as u64;
            total_video_samples = v_cues.len().min(i32::MAX as usize) as i32;
            keyframes.reserve(v_cues.len());
            for (idx, cue) in v_cues.iter().enumerate() {
                let t = cue.time_ticks.min(i64::MAX as u64) as i64;
                let time_ms = rescale_ticks(t, self.timecode_scale_ns, 1_000_000_000, 1, 1000).max(0);
                let scaled_ts =
                    rescale_ticks(t, self.timecode_scale_ns, 1_000_000_000, 1, target_ts);
                keyframes.push(IndexKeyframe {
                    sample_index: idx as i32,
                    pts: scaled_ts,
                    dts: scaled_ts,
                    time_ms,
                    offset: cue.cluster_file_offset as i64,
                });
            }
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

        Some(BuildIndexResult {
            container: self.container.clone(),
            duration_ms,
            origin_ms,
            grid_ms,
            video_stream_index: video_idx,
            video_track,
            audio_tracks,
            subtitle_tracks,
            keyframes,
            segments,
        })
    }

    /// Builds a standalone CMAF `ftyp` + `moov` init segment directly from `ParsedMkv`.
    pub fn remux_init(
        &self,
        file: &File,
        spec: &RemuxInitSpec,
    ) -> Result<(Vec<u8>, RemuxInitResult), FastRemuxError> {
        let Some(track) = self.find_track(spec.stream_index, MkvTrackKind::Video) else {
            return Err(FastRemuxError::Fallback);
        };
        if track.content_encoding == MkvContentEncoding::Unsupported {
            return Err(FastRemuxError::Fallback);
        }
        let cfg = track
            .to_track_config(spec.track_id, self.timecode_scale_ns)
            .map_err(|e| FastRemuxError::Job(JobResult::error("unsupported", true, e)))?;

        let init_bytes = match build_init_segment_with_fallback(&cfg, None) {
            Ok(b) => b,
            Err(_) => {
                // Lazy extraction from the first packet of this track (e.g. AC-3/E-AC-3).
                let first_pkt = self.read_first_track_frame(file, track);
                match build_init_segment_with_fallback(&cfg, first_pkt.as_deref()) {
                    Ok(b) => b,
                    Err(_) => return Err(FastRemuxError::Fallback),
                }
            }
        };

        let meta = RemuxInitResult {
            bytes_written: init_bytes.len() as u64,
            stream_index: track.stream_index,
            timescale: cfg.timescale,
            codec: track.codec_name.clone(),
        };
        Ok((init_bytes, meta))
    }

    fn read_first_track_frame(&self, file: &File, track: &MkvTrack) -> Option<Vec<u8>> {
        let mut found: Option<Vec<u8>> = None;
        let cancel = Arc::new(CancelState::new());
        let _ = self.scan_track_frames(
            file,
            track,
            self.first_cluster_offset,
            track.canonical_timescale(self.timecode_scale_ns) as u64,
            false,
            &cancel,
            |frame| {
                if let MkvFramePayload::Bytes(data) = frame.payload {
                    if !data.is_empty() {
                        found = Some(data.to_vec());
                        return Ok(ScanControl::Stop);
                    }
                }
                Ok(ScanControl::Continue)
            },
        );
        found
    }

    /// Remuxes a single `[start_ms, end_ms)` CMAF media segment directly from
    /// Matroska Clusters jumped to via `Cues` binary search without double-buffering:
    /// - Audio streams directly into `StandaloneSegmentWriter` with uniform
    ///   `+CodecDelay` media timestamps matching `moov`'s `edts`/`elst`.
    /// - Non-laced, non-header-stripped video collects lightweight `(offset, len)`
    ///   extents during Cluster scanning, synthesizes monotonic DTS, and streams
    ///   payloads once via `read_coalesced_extents` (falling back seamlessly to
    ///   buffered payloads when lacing or `HeaderStripping` is present).
    pub fn remux_segment<W: Write>(
        &self,
        file: &File,
        spec: &RemuxSegmentSpec,
        sink: &mut W,
        arena_offset: u64,
        cancel: &Arc<CancelState>,
    ) -> Result<RemuxSegmentResult, FastRemuxError> {
        let Some(track) = self.find_track(spec.stream_index, MkvTrackKind::Video) else {
            return Err(FastRemuxError::Fallback);
        };
        if track.content_encoding == MkvContentEncoding::Unsupported {
            return Err(FastRemuxError::Fallback);
        }
        let cfg = track
            .to_track_config(spec.track_id, self.timecode_scale_ns)
            .map_err(|e| FastRemuxError::Job(JobResult::error("unsupported", true, e)))?;

        let is_video = cfg.codec.is_video();
        let timescale = cfg.timescale;
        let target_ts = timescale as u64;
        let include_styp = spec.include_styp.unwrap_or(true);
        let has_end = spec.end_ms > spec.start_ms && !spec.is_last_segment;
        let media_time_offset = cfg.media_time_offset;

        // Start directly at `spec.start_ms`'s Cluster CuePoint (which `build_index` aligns
        // to exact video Cue boundaries) so we avoid unconditionally scanning the entire
        // preceding 4-10s GOP. If an unusually interleaved MKV places audio for `start_ms`
        // in the prior Cluster, retry once from `(start_ms - 500).max(0)`.
        let start_cluster_off =
            self.seek_cluster_offset(file, track.track_number, spec.start_ms.max(0));

        if !is_video {
            let mut writer =
                StandaloneSegmentWriter::new(cfg, spec.sequence_number, include_styp)
                    .map_err(|e| {
                        FastRemuxError::Job(JobResult::error("invalid_request", false, e))
                    })?;
            let mut next_boundary_pts: Option<i64> = None;

            let fallback_off = if spec.start_ms > 0 {
                let prev = self.seek_cluster_offset(
                    file,
                    track.track_number,
                    (spec.start_ms - 500).max(0),
                );
                (prev < start_cluster_off).then_some(prev)
            } else {
                None
            };
            let mut active_off = start_cluster_off;
            let mut retried_prev = false;

            loop {
                let mut first_seen_pts: Option<i64> = None;
                let mut need_prev_retry = false;
                let scan_res = self.scan_track_frames(
                    file,
                    track,
                    active_off,
                    target_ts,
                    false,
                    cancel,
                    |f| {
                        if first_seen_pts.is_none() {
                            first_seen_pts = Some(f.pts_ms);
                            if !retried_prev
                                && fallback_off.is_some()
                                && f.pts_ms > spec.start_ms.saturating_add(80)
                            {
                                need_prev_retry = true;
                                return Ok(ScanControl::Stop);
                            }
                        }
                        if spec.start_ms > 0 && f.pts_ms < spec.start_ms - 2 {
                            return Ok(ScanControl::Continue);
                        }
                        if has_end && f.pts_ms >= spec.end_ms - 2 {
                            next_boundary_pts = Some(f.pts_scaled);
                            return Ok(ScanControl::Stop);
                        }
                        let MkvFramePayload::Bytes(data) = f.payload else {
                            return Err(FastRemuxError::Fallback);
                        };
                        if !data.is_empty() {
                            // Uniformly shift media timestamps by `elst.media_time`
                            // (`CodecDelay` in `target_ts` ticks) so Segment 0 priming
                            // frames stay non-negative and Seg 0 -> Seg 1 has zero overlap.
                            let media_ts = f.pts_scaled.saturating_add(media_time_offset);
                            writer
                                .push_sample(
                                    SampleInput {
                                        dts: media_ts,
                                        pts: media_ts,
                                        duration: f.duration_scaled,
                                        is_keyframe: f.is_keyframe,
                                        data,
                                    },
                                    sink,
                                )
                                .map_err(FastRemuxError::Write)?;
                        }
                        Ok(ScanControl::Continue)
                    },
                );

                match scan_res {
                    Ok(()) => {}
                    Err(FastRemuxError::Canceled) => return Err(FastRemuxError::Canceled),
                    Err(FastRemuxError::Write(e)) => return Err(FastRemuxError::Write(e)),
                    Err(FastRemuxError::Job(j)) => return Err(FastRemuxError::Job(j)),
                    Err(FastRemuxError::Fallback) => {
                        if writer.bytes_written() == 0 {
                            return Err(FastRemuxError::Fallback);
                        }
                        return Err(FastRemuxError::Job(JobResult::error(
                            "demux_failed",
                            true,
                            "MKV audio cluster parse error after partial write",
                        )));
                    }
                }
                if need_prev_retry {
                    if let Some(prev) = fallback_off {
                        active_off = prev;
                        retried_prev = true;
                        next_boundary_pts = None;
                        continue;
                    }
                }
                break;
            }

            if !writer.has_samples() && writer.bytes_written() == 0 {
                return Err(FastRemuxError::Job(JobResult::error(
                    "segment_empty",
                    true,
                    "remux_segment matched zero samples",
                )));
            }

            let next_dts = next_boundary_pts.map(|p| p.saturating_add(media_time_offset));
            let stats = writer.finish(sink, next_dts).map_err(FastRemuxError::Write)?;
            if stats.sample_count == 0 {
                return Err(FastRemuxError::Job(JobResult::error(
                    "segment_empty",
                    true,
                    "remux_segment matched zero samples",
                )));
            }

            return Ok(RemuxSegmentResult {
                bytes_written: stats.bytes_written,
                arena_offset,
                fragment_count: stats.fragment_count,
                sample_count: stats.sample_count,
                base_decode_time: stats.base_decode_time,
                duration_ticks: stats.duration_ticks,
                timescale,
                next_sequence_number: stats.next_sequence_number,
            });
        }

        // Video: scan lightweight `(offset, len)` metadata first so monotonic DTS
        // can be synthesized from sorted PTS before streaming payloads once via
        // `read_coalesced_extents` (falling back to buffered slices for laced or
        // header-stripped tracks). Any parse error falls back with 0 bytes written.
        enum VideoFrameSource {
            Extent { offset: u64, len: u32 },
            Buffered { data_off: usize, data_len: usize },
        }
        struct CollectedVideoFrame {
            pts: i64,
            duration: u32,
            is_keyframe: bool,
            src: VideoFrameSource,
        }
        let allow_extents = matches!(track.content_encoding, MkvContentEncoding::None);
        let mut frame_data: Vec<u8> = Vec::new();
        let mut frames: Vec<CollectedVideoFrame> = Vec::with_capacity(128);
        let mut all_extents = allow_extents;
        let mut started = false;
        let mut next_boundary_pts: Option<i64> = None;
        let mut boundary_kf_pts: Option<i64> = None;
        let mut boundary_lookahead: usize = 0;

        let scan_res = self.scan_track_frames(
            file,
            track,
            start_cluster_off,
            target_ts,
            allow_extents,
            cancel,
            |f| {
                // After hitting the next segment's boundary keyframe, peek any
                // immediately following Open-GOP leading B-frames (`pts < bkf`)
                // so `next_dts` matches Segment N+1's exact `sorted[0]` (`tfdt`)
                // with zero overlap and zero gap.
                if let Some(bkf) = boundary_kf_pts {
                    if f.is_keyframe {
                        return Ok(ScanControl::Stop);
                    }
                    if f.pts_scaled < bkf {
                        next_boundary_pts = Some(
                            next_boundary_pts
                                .map_or(f.pts_scaled, |cur| cur.min(f.pts_scaled)),
                        );
                        boundary_lookahead += 1;
                        if boundary_lookahead >= 16 {
                            return Ok(ScanControl::Stop);
                        }
                        return Ok(ScanControl::Continue);
                    }
                    return Ok(ScanControl::Stop);
                }
                if !started {
                    if !f.is_keyframe {
                        return Ok(ScanControl::Continue);
                    }
                    if spec.start_ms > 0 && f.pts_ms < spec.start_ms - 50 {
                        return Ok(ScanControl::Continue);
                    }
                    started = true;
                } else if has_end {
                    if f.is_keyframe && f.pts_ms >= spec.end_ms - 5 {
                        boundary_kf_pts = Some(f.pts_scaled);
                        next_boundary_pts = Some(f.pts_scaled);
                        return Ok(ScanControl::Continue);
                    }
                    if f.pts_ms >= spec.end_ms + 2_000 {
                        next_boundary_pts = Some(f.pts_scaled);
                        return Ok(ScanControl::Stop);
                    }
                }

                if !f.payload.is_empty() {
                    let src = match f.payload {
                        MkvFramePayload::FileExtent { offset, len } => {
                            VideoFrameSource::Extent { offset, len }
                        }
                        MkvFramePayload::Bytes(data) => {
                            all_extents = false;
                            let data_off = frame_data.len();
                            frame_data.extend_from_slice(data);
                            VideoFrameSource::Buffered {
                                data_off,
                                data_len: data.len(),
                            }
                        }
                    };
                    frames.push(CollectedVideoFrame {
                        pts: f.pts_scaled,
                        duration: f.duration_scaled,
                        is_keyframe: f.is_keyframe,
                        src,
                    });
                }
                Ok(ScanControl::Continue)
            },
        );

        match scan_res {
            Ok(()) => {}
            Err(FastRemuxError::Canceled) => return Err(FastRemuxError::Canceled),
            Err(FastRemuxError::Job(j)) => return Err(FastRemuxError::Job(j)),
            Err(_) => return Err(FastRemuxError::Fallback),
        }

        if frames.is_empty() {
            return Err(FastRemuxError::Job(JobResult::error(
                "segment_empty",
                true,
                "remux_segment matched zero samples",
            )));
        }

        // Synthesize monotonic DTS for Matroska video and shift media PTS by
        // `cfg.media_time_offset` (matching `moov.elst.media_time`) so `DTS <= PTS`
        // strictly holds while movie presentation time equals exact source PTS.
        let pts_slice: Vec<i64> = frames.iter().map(|f| f.pts).collect();
        let (dts_values, _reorder_delay) = synthesize_mkv_video_dts(&pts_slice);
        let next_dts = next_boundary_pts;

        let mut writer = StandaloneSegmentWriter::new(cfg, spec.sequence_number, include_styp)
            .map_err(|e| FastRemuxError::Job(JobResult::error("invalid_request", false, e)))?;

        let mut scratch = Vec::new();
        if all_extents {
            goby_libav::hint_file_access(file, false);
            let extents: Vec<(u64, u32)> = frames
                .iter()
                .map(|f| match f.src {
                    VideoFrameSource::Extent { offset, len } => (offset, len),
                    VideoFrameSource::Buffered { .. } => unreachable!("all_extents checked"),
                })
                .collect();
            let mut cancel_hit = false;
            let read_res = read_coalesced_extents(file, &extents, &mut scratch, |idx, data| {
                if (idx & 63) == 0 && cancel.is_canceled_or_shutdown() {
                    cancel_hit = true;
                    return Err(io::Error::new(io::ErrorKind::Interrupted, "canceled"));
                }
                let frame = &frames[idx];
                writer.push_sample(
                    SampleInput {
                        dts: dts_values[idx],
                        pts: frame.pts.saturating_add(media_time_offset),
                        duration: frame.duration,
                        is_keyframe: frame.is_keyframe,
                        data,
                    },
                    sink,
                )
            });
            if cancel_hit || cancel.is_canceled_or_shutdown() {
                return Err(FastRemuxError::Canceled);
            }
            if let Err(e) = read_res {
                return Err(FastRemuxError::Write(e));
            }
        } else {
            for (idx, (frame, dts)) in frames.iter().zip(dts_values.iter().copied()).enumerate() {
                if (idx & 63) == 0 && cancel.is_canceled_or_shutdown() {
                    return Err(FastRemuxError::Canceled);
                }
                let data: &[u8] = match frame.src {
                    VideoFrameSource::Buffered { data_off, data_len } => {
                        &frame_data[data_off..data_off + data_len]
                    }
                    VideoFrameSource::Extent { offset, len } => {
                        let n = len as usize;
                        scratch.resize(n, 0);
                        read_exact_at(file, offset, &mut scratch[..n])
                            .map_err(FastRemuxError::Write)?;
                        &scratch[..n]
                    }
                };
                writer
                    .push_sample(
                        SampleInput {
                            dts,
                            pts: frame.pts.saturating_add(media_time_offset),
                            duration: frame.duration,
                            is_keyframe: frame.is_keyframe,
                            data,
                        },
                        sink,
                    )
                    .map_err(FastRemuxError::Write)?;
            }
        }

        let stats = writer.finish(sink, next_dts).map_err(FastRemuxError::Write)?;
        if stats.sample_count == 0 {
            return Err(FastRemuxError::Job(JobResult::error(
                "segment_empty",
                true,
                "remux_segment matched zero samples",
            )));
        }

        Ok(RemuxSegmentResult {
            bytes_written: stats.bytes_written,
            arena_offset,
            fragment_count: stats.fragment_count,
            sample_count: stats.sample_count,
            base_decode_time: stats.base_decode_time,
            duration_ticks: stats.duration_ticks,
            timescale,
            next_sequence_number: stats.next_sequence_number,
        })
    }

    /// Remuxes a `[start_ms, end_ms)` raw audio segment directly from Matroska
    /// Clusters into a single contiguous GBRA v1 buffer written with ONE `write_all`.
    pub fn remux_raw_audio<W: Write>(
        &self,
        file: &File,
        spec: &RemuxRawAudioSpec,
        sink: &mut W,
        arena_offset: u64,
        cancel: &Arc<CancelState>,
    ) -> Result<RemuxRawAudioResult, FastRemuxError> {
        let Some(track) = self.find_track(spec.stream_index, MkvTrackKind::Audio) else {
            return Err(FastRemuxError::Fallback);
        };
        if track.content_encoding == MkvContentEncoding::Unsupported {
            return Err(FastRemuxError::Fallback);
        }
        let gbra_cid = track.raw_audio_codec_id;
        if gbra_cid == GBRA_CODEC_UNKNOWN {
            return Err(FastRemuxError::Job(JobResult::error(
                "unsupported",
                true,
                format!(
                    "audio codec '{}' not supported for GBRA raw audio",
                    track.codec_name
                ),
            )));
        }

        let sample_rate = if track.sample_rate > 0 {
            track.sample_rate
        } else {
            48_000
        };
        let timescale = sample_rate;
        let channels = if track.channels > 0 { track.channels } else { 2 };
        let codec_config = &track.raw_audio_config;
        if codec_config.len() > MAX_GBRA_CODEC_CFG {
            return Err(FastRemuxError::Fallback);
        }

        let default_dur = {
            let d = track.default_sample_duration_canonical(self.timecode_scale_ns);
            if d > 0 { d } else { 1536 }
        };
        let has_end = spec.end_ms > spec.start_ms && !spec.is_last_segment;
        let start_cluster_off =
            self.seek_cluster_offset(file, track.track_number, spec.start_ms.max(0));
        let fallback_off = if spec.start_ms > 0 {
            let prev = self.seek_cluster_offset(
                file,
                track.track_number,
                (spec.start_ms - 500).max(0),
            );
            (prev < start_cluster_off).then_some(prev)
        } else {
            None
        };

        let mut builder = GbraV1Builder::new(
            gbra_cid,
            channels,
            sample_rate,
            timescale,
            default_dur,
            codec_config,
            64 * 1024,
        )
        .map_err(|_| FastRemuxError::Fallback)?;
        let mut next_dts: Option<i64> = None;

        let mut active_off = start_cluster_off;
        let mut retried_prev = false;
        loop {
            let mut first_seen_pts: Option<i64> = None;
            let mut need_prev_retry = false;
            let scan_res = self.scan_track_frames(
                file,
                track,
                active_off,
                timescale as u64,
                false,
                cancel,
                |f| {
                    if first_seen_pts.is_none() {
                        first_seen_pts = Some(f.pts_ms);
                        if !retried_prev
                            && fallback_off.is_some()
                            && f.pts_ms > spec.start_ms.saturating_add(80)
                        {
                            need_prev_retry = true;
                            return Ok(ScanControl::Stop);
                        }
                    }
                    if spec.start_ms > 0 && f.pts_ms < spec.start_ms - 2 {
                        return Ok(ScanControl::Continue);
                    }
                    if has_end && f.pts_ms >= spec.end_ms - 2 {
                        next_dts = Some(f.pts_scaled);
                        return Ok(ScanControl::Stop);
                    }
                    let MkvFramePayload::Bytes(data) = f.payload else {
                        return Err(FastRemuxError::Fallback);
                    };
                    if data.is_empty() {
                        return Ok(ScanControl::Continue);
                    }
                    builder
                        .push_packet(f.pts_scaled, f.duration_scaled, data)
                        .map_err(|e| match e {
                            GbraPushError::TooManySamples => FastRemuxError::Job(JobResult::error(
                                "too_many_samples",
                                true,
                                "GBRA segment exceeds sample limit",
                            )),
                            GbraPushError::PacketTooLarge => FastRemuxError::Job(JobResult::error(
                                "packet_too_large",
                                true,
                                "GBRA packet exceeds 4 MiB cap",
                            )),
                            GbraPushError::SizeOverflow => FastRemuxError::Fallback,
                        })?;
                    Ok(ScanControl::Continue)
                },
            );

            match scan_res {
                Ok(()) => {}
                Err(FastRemuxError::Canceled) => return Err(FastRemuxError::Canceled),
                Err(FastRemuxError::Job(j)) => return Err(FastRemuxError::Job(j)),
                Err(_) => return Err(FastRemuxError::Fallback),
            }
            if need_prev_retry {
                if let Some(prev) = fallback_off {
                    active_off = prev;
                    retried_prev = true;
                    next_dts = None;
                    continue;
                }
            }
            break;
        }

        if builder.is_empty() {
            return Err(FastRemuxError::Job(JobResult::error(
                "segment_empty",
                true,
                "remux_raw_audio matched zero packets",
            )));
        }

        let stats = builder
            .finish_into(sink, next_dts, None)
            .map_err(FastRemuxError::Write)?;

        Ok(RemuxRawAudioResult {
            bytes_written: stats.bytes_written,
            arena_offset,
            packet_count: stats.packet_count,
            base_decode_time: stats.base_decode_time,
            timescale,
            codec_id: gbra_cid,
        })
    }

    /// Streams Clusters starting at `start_offset` via `BufferedPread`, invoking
    /// `on_frame` for each decoded frame belonging to `track` (expanding Xiph,
    /// fixed-size, and EBML lacing and applying header-stripping). When
    /// `allow_extents` is true and the track has no `HeaderStripping`, non-laced
    /// blocks skip reading payloads during the scan and yield `MkvFramePayload::FileExtent`.
    #[allow(clippy::too_many_arguments)]
    fn scan_track_frames<F>(
        &self,
        file: &File,
        track: &MkvTrack,
        start_offset: u64,
        target_ts: u64,
        allow_extents: bool,
        cancel: &Arc<CancelState>,
        mut on_frame: F,
    ) -> Result<(), FastRemuxError>
    where
        F: FnMut(MkvDecodedFrame<'_>) -> Result<ScanControl, FastRemuxError>,
    {
        let mut reader = if track.kind != MkvTrackKind::Video {
            // Audio/subtitle-only Cluster scans jump past large video blocks; advise RANDOM
            // and keep refills capped to 8-16 KiB so reading audio/Cluster timecodes never
            // triggers 256 KiB video over-reads.
            goby_libav::hint_file_access(file, true);
            BufferedPread::new(file, self.file_size, start_offset, AUDIO_CLUSTER_READ_BUF_BYTES)
                .with_sticky_small_refill()
        } else {
            BufferedPread::new(file, self.file_size, start_offset, CLUSTER_READ_BUF_BYTES)
        };
        let mut block_buf = Vec::new();
        let mut group_buf = Vec::new();
        let mut strip_scratch = Vec::new();
        let mut frame_ranges: Vec<(usize, usize)> = Vec::with_capacity(16);

        let prefix: &[u8] = match &track.content_encoding {
            MkvContentEncoding::None => &[],
            MkvContentEncoding::HeaderStripping(p) => p.as_slice(),
            MkvContentEncoding::Unsupported => return Err(FastRemuxError::Fallback),
        };
        let default_frame_dur = track.default_sample_duration_canonical(self.timecode_scale_ns);
        let delay_ticks_target = track.audio_codec_delay_ticks(target_ts);

        let map_io_err = |e: io::Error| -> FastRemuxError {
            if e.kind() == io::ErrorKind::UnexpectedEof {
                FastRemuxError::Fallback
            } else {
                FastRemuxError::Job(JobResult::error(
                    "read_failed",
                    false,
                    format!("MKV read error: {}", e),
                ))
            }
        };

        let mut iter_count = 0usize;
        while reader.pos() < self.segment_end {
            iter_count += 1;
            if (iter_count & 15) == 0 && cancel.is_canceled_or_shutdown() {
                return Err(FastRemuxError::Canceled);
            }

            let (id, size_opt) = match read_elem_hdr(&mut reader) {
                Ok(v) => v,
                Err(MkvError::Eof) => break,
                Err(MkvError::Io(e)) => return Err(map_io_err(e)),
                Err(_) => return Err(FastRemuxError::Fallback),
            };

            if id != ID_CLUSTER {
                if is_top_level_segment_child(id) {
                    if let Some(sz) = size_opt {
                        reader.skip(sz);
                        continue;
                    }
                    break;
                }
                return Err(FastRemuxError::Fallback);
            }

            let cluster_end = match size_opt {
                Some(sz) => reader.pos().saturating_add(sz).min(self.segment_end),
                None => self.segment_end,
            };
            let mut cluster_tc: i64 = 0;

            while reader.pos() < cluster_end {
                let child_start = reader.pos();
                let (cid, csize_opt) = match read_elem_hdr(&mut reader) {
                    Ok(v) => v,
                    Err(MkvError::Eof) => return Ok(()),
                    Err(MkvError::Io(e)) => return Err(map_io_err(e)),
                    Err(_) => return Err(FastRemuxError::Fallback),
                };

                // Unknown-size Cluster terminates upon encountering the next top-level element.
                if size_opt.is_none() && is_top_level_segment_child(cid) {
                    reader.seek_to(child_start);
                    break;
                }

                let Some(csz) = csize_opt else {
                    return Err(FastRemuxError::Fallback);
                };
                let child_end = reader.pos().saturating_add(csz).min(cluster_end);

                match cid {
                    ID_CLUSTER_TIMECODE if csz <= 8 => {
                        reader
                            .read_exact_into(csz as usize, &mut block_buf)
                            .map_err(map_io_err)?;
                        cluster_tc = parse_ebml_uint(&block_buf).min(i64::MAX as u64) as i64;
                    }
                    ID_SIMPLE_BLOCK => {
                        if csz < 4 || csz > MAX_BLOCK_BYTES as u64 {
                            reader.seek_to(child_end);
                            continue;
                        }
                        // Peek TrackNumber VINT + 3-byte block header before reading payload
                        // so non-target tracks are skipped at zero copy AND non-laced video
                        // frames yield lightweight file extents without double-buffering.
                        let block_start = reader.pos();
                        let peek = reader.peek(12).map_err(map_io_err)?;
                        let Some((tn, tn_len)) = read_vint_uint(peek) else {
                            reader.seek_to(child_end);
                            continue;
                        };
                        if tn != track.track_number {
                            reader.seek_to(child_end);
                            continue;
                        }
                        if allow_extents
                            && prefix.is_empty()
                            && tn_len + 3 <= peek.len()
                            && block_start.saturating_add(csz) <= cluster_end
                        {
                            let hdr_len = tn_len + 3;
                            let flags = peek[tn_len + 2];
                            let lacing = (flags >> 1) & 0x03;
                            if lacing == 0 && (hdr_len as u64) <= csz {
                                let rel_tc =
                                    i16::from_be_bytes([peek[tn_len], peek[tn_len + 1]]) as i64;
                                let is_keyframe = (flags & 0x80) != 0;
                                let payload_off = block_start.saturating_add(hdr_len as u64);
                                let payload_len = (csz - hdr_len as u64) as u32;
                                reader.seek_to(child_end);
                                let ctrl = self.emit_single_extent_frame(
                                    cluster_tc,
                                    rel_tc,
                                    is_keyframe,
                                    None,
                                    payload_off,
                                    payload_len,
                                    delay_ticks_target,
                                    target_ts,
                                    default_frame_dur,
                                    &mut on_frame,
                                )?;
                                if ctrl == ScanControl::Stop {
                                    return Ok(());
                                }
                                continue;
                            }
                        }
                        reader
                            .read_exact_into(csz as usize, &mut block_buf)
                            .map_err(map_io_err)?;
                        let ctrl = self.emit_block(
                            track,
                            &block_buf,
                            true,
                            None,
                            cluster_tc,
                            delay_ticks_target,
                            target_ts,
                            default_frame_dur,
                            prefix,
                            &mut frame_ranges,
                            &mut strip_scratch,
                            &mut on_frame,
                        )?;
                        if ctrl == ScanControl::Stop {
                            return Ok(());
                        }
                    }
                    ID_BLOCK_GROUP => {
                        if csz > MAX_BLOCK_BYTES as u64 {
                            reader.seek_to(child_end);
                            continue;
                        }
                        let group_start = reader.pos();
                        if allow_extents
                            && prefix.is_empty()
                            && group_start.saturating_add(csz) <= cluster_end
                        {
                            match peek_block_group_extent_meta(
                                &mut reader,
                                group_start,
                                child_end,
                                track.track_number,
                            )
                            .map_err(map_io_err)?
                            {
                                BlockGroupPeek::NotTarget => continue,
                                BlockGroupPeek::SingleExtent {
                                    rel_tc,
                                    is_keyframe,
                                    duration,
                                    payload_off,
                                    payload_len,
                                } => {
                                    let ctrl = self.emit_single_extent_frame(
                                        cluster_tc,
                                        rel_tc,
                                        is_keyframe,
                                        duration,
                                        payload_off,
                                        payload_len,
                                        delay_ticks_target,
                                        target_ts,
                                        default_frame_dur,
                                        &mut on_frame,
                                    )?;
                                    if ctrl == ScanControl::Stop {
                                        return Ok(());
                                    }
                                    continue;
                                }
                                BlockGroupPeek::NeedsFullRead => {}
                            }
                        } else {
                            // Peek the Block child's leading TrackNumber VINT before reading the
                            // BlockGroup payload so non-target tracks are skipped at zero copy.
                            let tn =
                                peek_block_group_track_number(&mut reader, group_start, child_end)
                                    .map_err(map_io_err)?;
                            if tn != Some(track.track_number) {
                                reader.seek_to(child_end);
                                continue;
                            }
                        }
                        reader
                            .read_exact_into(csz as usize, &mut group_buf)
                            .map_err(map_io_err)?;
                        if let Some(bg) = parse_block_group(&group_buf) {
                            if let Some((tn, _)) = read_vint_uint(bg.block) {
                                if tn == track.track_number {
                                    let ctrl = self.emit_block(
                                        track,
                                        bg.block,
                                        false,
                                        Some((bg.is_keyframe, bg.duration)),
                                        cluster_tc,
                                        delay_ticks_target,
                                        target_ts,
                                        default_frame_dur,
                                        prefix,
                                        &mut frame_ranges,
                                        &mut strip_scratch,
                                        &mut on_frame,
                                    )?;
                                    if ctrl == ScanControl::Stop {
                                        return Ok(());
                                    }
                                }
                            }
                        }
                    }
                    _ => {
                        reader.seek_to(child_end);
                    }
                }
            }
        }
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    fn emit_single_extent_frame<F>(
        &self,
        cluster_tc: i64,
        rel_tc: i64,
        is_keyframe: bool,
        block_dur_mkv: Option<u64>,
        payload_off: u64,
        payload_len: u32,
        delay_ticks_target: i64,
        target_ts: u64,
        default_frame_dur: u32,
        on_frame: &mut F,
    ) -> Result<ScanControl, FastRemuxError>
    where
        F: FnMut(MkvDecodedFrame<'_>) -> Result<ScanControl, FastRemuxError>,
    {
        let raw_scaled = rescale_ticks(
            cluster_tc.saturating_add(rel_tc),
            self.timecode_scale_ns,
            1_000_000_000,
            1,
            target_ts,
        );
        let pts_scaled = raw_scaled.saturating_sub(delay_ticks_target);
        let pts_ms = rescale_ticks(pts_scaled, 1, target_ts, 1, 1000);
        let duration_scaled = if let Some(bd) = block_dur_mkv {
            let scaled = rescale_ticks(
                bd.min(i64::MAX as u64) as i64,
                self.timecode_scale_ns,
                1_000_000_000,
                1,
                target_ts,
            );
            scaled.clamp(0, u32::MAX as i64) as u32
        } else {
            default_frame_dur
        };
        on_frame(MkvDecodedFrame {
            pts_scaled,
            pts_ms,
            duration_scaled,
            is_keyframe,
            payload: MkvFramePayload::FileExtent {
                offset: payload_off,
                len: payload_len,
            },
        })
    }

    #[allow(clippy::too_many_arguments)]
    fn emit_block<F>(
        &self,
        track: &MkvTrack,
        block: &[u8],
        is_simple_block: bool,
        group_info: Option<(bool, Option<u64>)>,
        cluster_tc: i64,
        delay_ticks_target: i64,
        target_ts: u64,
        default_frame_dur: u32,
        strip_prefix: &[u8],
        frame_ranges: &mut Vec<(usize, usize)>,
        strip_scratch: &mut Vec<u8>,
        on_frame: &mut F,
    ) -> Result<ScanControl, FastRemuxError>
    where
        F: FnMut(MkvDecodedFrame<'_>) -> Result<ScanControl, FastRemuxError>,
    {
        let Some((_, tn_len)) = read_vint_uint(block) else {
            return Err(FastRemuxError::Fallback);
        };
        if tn_len + 3 > block.len() {
            return Err(FastRemuxError::Fallback);
        }
        let rel_tc = i16::from_be_bytes([block[tn_len], block[tn_len + 1]]) as i64;
        let flags = block[tn_len + 2];
        let payload = &block[tn_len + 3..];

        let is_keyframe = if is_simple_block {
            (flags & 0x80) != 0
        } else {
            group_info.map_or(false, |(k, _)| k)
        };
        let block_dur_mkv = group_info.and_then(|(_, d)| d);

        let lacing = (flags >> 1) & 0x03;
        frame_ranges.clear();
        unpack_laced_frames(payload, lacing, frame_ranges).ok_or(FastRemuxError::Fallback)?;

        let frame_count = frame_ranges.len();
        if frame_count == 0 {
            return Ok(ScanControl::Continue);
        }

        let raw_scaled = rescale_ticks(
            cluster_tc.saturating_add(rel_tc),
            self.timecode_scale_ns,
            1_000_000_000,
            1,
            target_ts,
        );
        let base_scaled = raw_scaled.saturating_sub(delay_ticks_target);

        let explicit_per_frame_dur: Option<u32> = if let Some(bd) = block_dur_mkv {
            let scaled = rescale_ticks(
                bd.min(i64::MAX as u64) as i64,
                self.timecode_scale_ns,
                1_000_000_000,
                1,
                target_ts,
            );
            Some(((scaled.max(0) as u64) / (frame_count as u64)).min(u32::MAX as u64) as u32)
        } else if track.default_duration_ns > 0 && default_frame_dur > 0 {
            Some(default_frame_dur)
        } else {
            None
        };

        let mut cur_pts_scaled = base_scaled;
        for (i, &(start, end)) in frame_ranges.iter().enumerate() {
            let raw_slice = &payload[start..end];
            let data: &[u8] = if strip_prefix.is_empty() {
                raw_slice
            } else {
                strip_scratch.clear();
                strip_scratch.reserve(strip_prefix.len() + raw_slice.len());
                strip_scratch.extend_from_slice(strip_prefix);
                strip_scratch.extend_from_slice(raw_slice);
                strip_scratch.as_slice()
            };

            let frame_dur = match explicit_per_frame_dur {
                Some(d) => d,
                None if track.kind == MkvTrackKind::Audio => {
                    let inferred = infer_audio_frame_duration(track, data, target_ts);
                    if inferred > 0 {
                        inferred
                    } else {
                        default_frame_dur
                    }
                }
                None => default_frame_dur,
            };

            let pts_scaled = cur_pts_scaled;
            let pts_ms = rescale_ticks(pts_scaled, 1, target_ts, 1, 1000);
            cur_pts_scaled = cur_pts_scaled.saturating_add(frame_dur as i64);

            let ctrl = on_frame(MkvDecodedFrame {
                pts_scaled,
                pts_ms,
                duration_scaled: frame_dur,
                is_keyframe: is_keyframe && i == 0,
                payload: MkvFramePayload::Bytes(data),
            })?;
            if ctrl == ScanControl::Stop {
                return Ok(ScanControl::Stop);
            }
        }
        Ok(ScanControl::Continue)
    }

    /// Reads at most one video keyframe (when `need_video` is true) and a minimal
    /// audio snippet starting at `cluster_offset`, peeking only block headers and
    /// skipping all non-keyframe video blocks and non-target tracks with zero
    /// payload I/O.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn sample_cluster_keyframe_and_audio<S: PreadSource + ?Sized, F>(
        &self,
        file: &S,
        cluster_offset: u64,
        video_track: &MkvTrack,
        need_video: bool,
        audio_track: Option<&MkvTrack>,
        max_audio_packets: usize,
        cancel: &CancelState,
        mut on_audio: F,
    ) -> Result<Option<(i64, Vec<u8>)>, FastRemuxError>
    where
        F: FnMut(i64, &[u8]) -> bool,
    {
        let need_audio = audio_track.is_some() && max_audio_packets > 0;
        if !need_video && !need_audio {
            return Ok(None);
        }
        let video_prefix: &[u8] = match &video_track.content_encoding {
            MkvContentEncoding::None => &[],
            MkvContentEncoding::HeaderStripping(p) => p.as_slice(),
            MkvContentEncoding::Unsupported => return Err(FastRemuxError::Fallback),
        };
        let audio_prefix: &[u8] = match audio_track.map(|t| &t.content_encoding) {
            None | Some(MkvContentEncoding::None) => &[],
            Some(MkvContentEncoding::HeaderStripping(p)) => p.as_slice(),
            Some(MkvContentEncoding::Unsupported) => &[],
        };
        let audio_tn = audio_track
            .filter(|t| !matches!(t.content_encoding, MkvContentEncoding::Unsupported))
            .map(|t| t.track_number);

        let mut reader = BufferedPread::new(
            file,
            self.file_size,
            cluster_offset.max(self.segment_data_offset),
            SAMPLE_CLUSTER_READ_BUF_BYTES,
        );

        let mut key_out: Option<(i64, Vec<u8>)> = None;
        let mut audio_done = !need_audio || audio_tn.is_none();
        let mut audio_packets = 0usize;
        let mut clusters_visited = 0usize;
        let mut blocks_visited = 0usize;
        let mut block_buf: Vec<u8> = Vec::new();
        let mut group_buf: Vec<u8> = Vec::new();
        let mut frame_ranges: Vec<(usize, usize)> = Vec::new();
        let mut strip_scratch: Vec<u8> = Vec::new();

        const MAX_CLUSTERS_PER_SAMPLE: usize = 2;
        const MAX_BLOCKS_PER_SAMPLE: usize = 512;

        while reader.pos() < self.segment_end
            && clusters_visited < MAX_CLUSTERS_PER_SAMPLE
            && blocks_visited < MAX_BLOCKS_PER_SAMPLE
        {
            if cancel.is_canceled_or_shutdown() {
                return Err(FastRemuxError::Canceled);
            }
            if (!need_video || key_out.is_some()) && audio_done {
                break;
            }
            let (id, size_opt) = match read_elem_hdr(&mut reader) {
                Ok(v) => v,
                Err(MkvError::Eof) => break,
                Err(_) => return Err(FastRemuxError::Fallback),
            };
            if id != ID_CLUSTER {
                if let Some(sz) = size_opt {
                    reader.skip(sz);
                    continue;
                }
                break;
            }
            clusters_visited += 1;
            let cluster_end = match size_opt {
                Some(sz) => reader.pos().saturating_add(sz).min(self.segment_end),
                None => self.segment_end,
            };
            let mut cluster_tc: i64 = 0;

            while reader.pos() < cluster_end && blocks_visited < MAX_BLOCKS_PER_SAMPLE {
                if (blocks_visited & 31) == 0 && cancel.is_canceled_or_shutdown() {
                    return Err(FastRemuxError::Canceled);
                }
                if (!need_video || key_out.is_some()) && audio_done {
                    break;
                }
                let child_pos = reader.pos();
                let (cid, csize_opt) = match read_elem_hdr(&mut reader) {
                    Ok(v) => v,
                    Err(MkvError::Eof) => break,
                    Err(_) => return Err(FastRemuxError::Fallback),
                };
                if size_opt.is_none() && is_top_level_segment_child(cid) {
                    reader.seek_to(child_pos);
                    break;
                }
                let Some(csz) = csize_opt else {
                    return Err(FastRemuxError::Fallback);
                };
                let child_end = reader.pos().saturating_add(csz).min(cluster_end);

                match cid {
                    ID_CLUSTER_TIMECODE if csz <= 8 => {
                        reader
                            .read_exact_into(csz as usize, &mut block_buf)
                            .map_err(|_| FastRemuxError::Fallback)?;
                        cluster_tc = parse_ebml_uint(&block_buf).min(i64::MAX as u64) as i64;
                    }
                    ID_SIMPLE_BLOCK => {
                        blocks_visited += 1;
                        if csz < 4 || csz > MAX_BLOCK_BYTES as u64 {
                            reader.seek_to(child_end);
                            continue;
                        }
                        let peek = reader.peek(12).map_err(|_| FastRemuxError::Fallback)?;
                        let Some((tn, tn_len)) = read_vint_uint(peek) else {
                            reader.seek_to(child_end);
                            continue;
                        };
                        if tn == video_track.track_number {
                            if !need_video || key_out.is_some() || tn_len + 3 > peek.len() {
                                reader.seek_to(child_end);
                                continue;
                            }
                            let flags = peek[tn_len + 2];
                            let is_key = (flags & 0x80) != 0;
                            if !is_key {
                                reader.seek_to(child_end);
                                continue;
                            }
                            let rel_tc =
                                i16::from_be_bytes([peek[tn_len], peek[tn_len + 1]]) as i64;
                            let pts_ms = rescale_ticks(
                                cluster_tc.saturating_add(rel_tc),
                                self.timecode_scale_ns,
                                1_000_000_000,
                                1,
                                1000,
                            )
                            .max(0);
                            let lacing = (flags >> 1) & 0x03;
                            let hdr_len = (tn_len + 3) as u64;
                            if lacing == 0 && video_prefix.is_empty() && hdr_len < csz {
                                let payload_len = (csz - hdr_len) as usize;
                                reader.skip(hdr_len);
                                let mut payload = Vec::with_capacity(payload_len);
                                reader
                                    .read_exact_into(payload_len, &mut payload)
                                    .map_err(|_| FastRemuxError::Fallback)?;
                                key_out = Some((pts_ms, payload));
                            } else {
                                reader
                                    .read_exact_into(csz as usize, &mut block_buf)
                                    .map_err(|_| FastRemuxError::Fallback)?;
                                if let Some(first) = extract_first_mkv_block_frame(
                                    &block_buf,
                                    video_prefix,
                                    &mut frame_ranges,
                                ) {
                                    key_out = Some((pts_ms, first));
                                }
                            }
                            reader.seek_to(child_end);
                        } else if Some(tn) == audio_tn && !audio_done {
                            reader
                                .read_exact_into(csz as usize, &mut block_buf)
                                .map_err(|_| FastRemuxError::Fallback)?;
                            if let Some(atrack) = audio_track {
                                if feed_mkv_audio_block(
                                    self.timecode_scale_ns,
                                    atrack,
                                    &block_buf,
                                    cluster_tc,
                                    audio_prefix,
                                    &mut frame_ranges,
                                    &mut strip_scratch,
                                    &mut audio_packets,
                                    max_audio_packets,
                                    &mut on_audio,
                                ) {
                                    audio_done = true;
                                }
                            }
                        } else {
                            reader.seek_to(child_end);
                        }
                    }
                    ID_BLOCK_GROUP => {
                        blocks_visited += 1;
                        if csz > MAX_BLOCK_BYTES as u64 {
                            reader.seek_to(child_end);
                            continue;
                        }
                        let group_start = reader.pos();
                        let tn = peek_block_group_track_number(&mut reader, group_start, child_end)
                            .map_err(|_| FastRemuxError::Fallback)?;
                        let want_this_video =
                            tn == Some(video_track.track_number) && need_video && key_out.is_none();
                        let want_this_audio = tn.is_some() && tn == audio_tn && !audio_done;
                        if !want_this_video && !want_this_audio {
                            reader.seek_to(child_end);
                            continue;
                        }
                        if want_this_video && video_prefix.is_empty() {
                            match peek_block_group_extent_meta(
                                &mut reader,
                                group_start,
                                child_end,
                                video_track.track_number,
                            )
                            .map_err(|_| FastRemuxError::Fallback)?
                            {
                                BlockGroupPeek::NotTarget => continue,
                                BlockGroupPeek::SingleExtent {
                                    rel_tc,
                                    is_keyframe,
                                    payload_off,
                                    payload_len,
                                    ..
                                } => {
                                    if is_keyframe && payload_len > 0 {
                                        let pts_ms = rescale_ticks(
                                            cluster_tc.saturating_add(rel_tc),
                                            self.timecode_scale_ns,
                                            1_000_000_000,
                                            1,
                                            1000,
                                        )
                                        .max(0);
                                        let payload =
                                            read_range_at(file, payload_off, payload_len as usize)
                                                .map_err(|_| FastRemuxError::Fallback)?;
                                        key_out = Some((pts_ms, payload));
                                    }
                                    continue;
                                }
                                BlockGroupPeek::NeedsFullRead => {}
                            }
                        }
                        reader.seek_to(group_start);
                        reader
                            .read_exact_into(csz as usize, &mut group_buf)
                            .map_err(|_| FastRemuxError::Fallback)?;
                        if let Some(bg) = parse_block_group(&group_buf) {
                            if want_this_video && bg.is_keyframe {
                                if let Some((_, tn_len)) = read_vint_uint(bg.block) {
                                    if tn_len + 3 <= bg.block.len() {
                                        let rel_tc = i16::from_be_bytes([
                                            bg.block[tn_len],
                                            bg.block[tn_len + 1],
                                        ]) as i64;
                                        let pts_ms = rescale_ticks(
                                            cluster_tc.saturating_add(rel_tc),
                                            self.timecode_scale_ns,
                                            1_000_000_000,
                                            1,
                                            1000,
                                        )
                                        .max(0);
                                        if let Some(first) = extract_first_mkv_block_frame(
                                            bg.block,
                                            video_prefix,
                                            &mut frame_ranges,
                                        ) {
                                            key_out = Some((pts_ms, first));
                                        }
                                    }
                                }
                            } else if want_this_audio {
                                if let Some(atrack) = audio_track {
                                    if feed_mkv_audio_block(
                                        self.timecode_scale_ns,
                                        atrack,
                                        bg.block,
                                        cluster_tc,
                                        audio_prefix,
                                        &mut frame_ranges,
                                        &mut strip_scratch,
                                        &mut audio_packets,
                                        max_audio_packets,
                                        &mut on_audio,
                                    ) {
                                        audio_done = true;
                                    }
                                }
                            }
                        }
                    }
                    _ => {
                        reader.seek_to(child_end);
                    }
                }
            }
        }

        Ok(key_out)
    }

    /// Streams raw decoded audio frames `(pts_us, dur_us, bytes)` for `track`
    /// starting near `seek_ms` using sticky 8-16 KiB header refills + `POSIX_FADV_RANDOM`,
    /// skipping 100% of interleaved video blocks and embedded font attachments.
    /// Used by `goby-audio`'s pure-Rust MKV Tier-2 audio transcode fast path.
    pub fn scan_audio_packets_for_transcode<F>(
        &self,
        file: &File,
        track: &MkvTrack,
        seek_ms: i64,
        cancel: &Arc<CancelState>,
        mut on_packet: F,
    ) -> Result<(), FastRemuxError>
    where
        F: FnMut(i64, i64, &[u8]) -> Result<bool, FastRemuxError>,
    {
        if track.kind != MkvTrackKind::Audio
            || matches!(track.content_encoding, MkvContentEncoding::Unsupported)
        {
            return Err(FastRemuxError::Fallback);
        }
        let start_off = self.seek_cluster_offset(file, track.track_number, seek_ms.max(0));
        self.scan_track_frames(file, track, start_off, 1_000_000, false, cancel, |f| {
            let MkvFramePayload::Bytes(data) = f.payload else {
                return Err(FastRemuxError::Fallback);
            };
            if data.is_empty() {
                return Ok(ScanControl::Continue);
            }
            if on_packet(f.pts_scaled, i64::from(f.duration_scaled), data)? {
                Ok(ScanControl::Continue)
            } else {
                Ok(ScanControl::Stop)
            }
        })
    }

    /// Scans one or more Matroska subtitle tracks directly via `BufferedPread`
    /// (16 KiB sticky small-refill + `POSIX_FADV_RANDOM`), peeking only block
    /// headers and skipping 100% of video/audio/non-target payloads at zero I/O.
    /// Returns `Err(FastRemuxError::Fallback)` before emitting any packets if any
    /// requested subtitle track uses unsupported compression (e.g. zlib).
    pub(crate) fn scan_subtitle_tracks_fast<S, F>(
        &self,
        file: &S,
        stream_indices: &[i32],
        seek_ms: i64,
        stop_after_cluster_ms: Option<i64>,
        cancel: &Arc<CancelState>,
        mut on_packet: F,
    ) -> Result<(), FastRemuxError>
    where
        S: PreadSource + ?Sized,
        F: FnMut(MkvSubtitlePacket<'_>) -> Result<ScanControl, FastRemuxError>,
    {
        let mut target_tracks: Vec<&MkvTrack> = Vec::with_capacity(stream_indices.len());
        for &sidx in stream_indices {
            if let Some(t) = self
                .tracks
                .iter()
                .find(|t| t.stream_index == sidx && t.kind == MkvTrackKind::Subtitle)
            {
                if matches!(t.content_encoding, MkvContentEncoding::Unsupported) {
                    return Err(FastRemuxError::Fallback);
                }
                if !target_tracks.iter().any(|x| x.track_number == t.track_number) {
                    target_tracks.push(t);
                }
            }
        }
        if target_tracks.is_empty() {
            return Ok(());
        }

        let start_off = if seek_ms > 0 {
            self.seek_cluster_offset(file, target_tracks[0].track_number, seek_ms)
        } else {
            self.effective_first_cluster_offset(file)
        };

        file.hint_random_access();
        let mut reader =
            BufferedPread::new(file, self.file_size, start_off, SUBTITLE_CLUSTER_READ_BUF_BYTES)
                .with_sticky_small_refill();
        let mut block_buf = Vec::new();
        let mut group_buf = Vec::new();
        let mut strip_scratch = Vec::new();
        let mut frame_ranges: Vec<(usize, usize)> = Vec::with_capacity(4);
        let scale_ns = self.timecode_scale_ns.max(1);

        let mut iter_count = 0usize;
        while reader.pos() < self.segment_end {
            iter_count += 1;
            if (iter_count & 15) == 0 && cancel.is_canceled_or_shutdown() {
                return Err(FastRemuxError::Canceled);
            }

            let (id, size_opt) = match read_elem_hdr(&mut reader) {
                Ok(v) => v,
                Err(MkvError::Eof) => break,
                Err(_) => return Err(FastRemuxError::Fallback),
            };
            if id != ID_CLUSTER {
                if is_top_level_segment_child(id) {
                    if let Some(sz) = size_opt {
                        reader.skip(sz);
                        continue;
                    }
                    break;
                }
                return Err(FastRemuxError::Fallback);
            }

            let cluster_end = match size_opt {
                Some(sz) => reader.pos().saturating_add(sz).min(self.segment_end),
                None => self.segment_end,
            };
            let mut cluster_tc: i64 = 0;

            while reader.pos() < cluster_end {
                let child_start = reader.pos();
                let (cid, csize_opt) = match read_elem_hdr(&mut reader) {
                    Ok(v) => v,
                    Err(MkvError::Eof) => return Ok(()),
                    Err(_) => return Err(FastRemuxError::Fallback),
                };
                if size_opt.is_none() && is_top_level_segment_child(cid) {
                    reader.seek_to(child_start);
                    break;
                }
                let Some(csz) = csize_opt else {
                    return Err(FastRemuxError::Fallback);
                };
                let child_end = reader.pos().saturating_add(csz).min(cluster_end);

                match cid {
                    ID_CLUSTER_TIMECODE if csz <= 8 => {
                        if reader.read_exact_into(csz as usize, &mut block_buf).is_err() {
                            return Err(FastRemuxError::Fallback);
                        }
                        cluster_tc = parse_ebml_uint(&block_buf).min(i64::MAX as u64) as i64;
                        if let Some(stop_ms) = stop_after_cluster_ms {
                            let cluster_ms =
                                rescale_ticks(cluster_tc, scale_ns, 1_000_000_000, 1, 1000);
                            if cluster_ms >= stop_ms {
                                return Ok(());
                            }
                        }
                    }
                    ID_SIMPLE_BLOCK => {
                        if csz < 4 || csz > MAX_BLOCK_BYTES as u64 {
                            reader.seek_to(child_end);
                            continue;
                        }
                        let Ok(peek) = reader.peek(12) else {
                            return Err(FastRemuxError::Fallback);
                        };
                        let Some((tn, _)) = read_vint_uint(peek) else {
                            reader.seek_to(child_end);
                            continue;
                        };
                        let Some(&track) = target_tracks.iter().find(|t| t.track_number == tn)
                        else {
                            reader.seek_to(child_end);
                            continue;
                        };
                        if reader.read_exact_into(csz as usize, &mut block_buf).is_err() {
                            return Err(FastRemuxError::Fallback);
                        }
                        let ctrl = emit_subtitle_block(
                            track,
                            &block_buf,
                            None,
                            cluster_tc,
                            scale_ns,
                            &mut frame_ranges,
                            &mut strip_scratch,
                            &mut on_packet,
                        )?;
                        if ctrl == ScanControl::Stop {
                            return Ok(());
                        }
                    }
                    ID_BLOCK_GROUP => {
                        if csz > MAX_BLOCK_BYTES as u64 {
                            reader.seek_to(child_end);
                            continue;
                        }
                        let group_start = reader.pos();
                        let tn_opt =
                            peek_block_group_track_number(&mut reader, group_start, child_end)
                                .map_err(|_| FastRemuxError::Fallback)?;
                        let Some(track) = tn_opt.and_then(|tn| {
                            target_tracks.iter().copied().find(|t| t.track_number == tn)
                        }) else {
                            reader.seek_to(child_end);
                            continue;
                        };
                        reader.seek_to(group_start);
                        if reader.read_exact_into(csz as usize, &mut group_buf).is_err() {
                            return Err(FastRemuxError::Fallback);
                        }
                        if let Some(bg) = parse_block_group(&group_buf) {
                            let ctrl = emit_subtitle_block(
                                track,
                                bg.block,
                                bg.duration,
                                cluster_tc,
                                scale_ns,
                                &mut frame_ranges,
                                &mut strip_scratch,
                                &mut on_packet,
                            )?;
                            if ctrl == ScanControl::Stop {
                                return Ok(());
                            }
                        }
                    }
                    _ => {
                        reader.seek_to(child_end);
                    }
                }
            }
        }
        Ok(())
    }
}

pub(crate) struct MkvSubtitlePacket<'a> {
    pub stream_index: i32,
    pub pts_ms: i64,
    pub duration_ms: i64,
    pub data: &'a [u8],
}

#[allow(clippy::too_many_arguments)]
fn emit_subtitle_block<F>(
    track: &MkvTrack,
    block: &[u8],
    block_duration: Option<u64>,
    cluster_tc: i64,
    scale_ns: u64,
    frame_ranges: &mut Vec<(usize, usize)>,
    strip_scratch: &mut Vec<u8>,
    on_packet: &mut F,
) -> Result<ScanControl, FastRemuxError>
where
    F: FnMut(MkvSubtitlePacket<'_>) -> Result<ScanControl, FastRemuxError>,
{
    let Some((_, tn_len)) = read_vint_uint(block) else {
        return Ok(ScanControl::Continue);
    };
    if tn_len + 3 > block.len() {
        return Ok(ScanControl::Continue);
    }
    let rel_tc = i16::from_be_bytes([block[tn_len], block[tn_len + 1]]) as i64;
    let flags = block[tn_len + 2];
    let lacing = (flags >> 1) & 0x03;
    let payload = &block[tn_len + 3..];

    frame_ranges.clear();
    if unpack_laced_frames(payload, lacing, frame_ranges).is_none() || frame_ranges.is_empty() {
        return Ok(ScanControl::Continue);
    }

    let pts_ms = rescale_ticks(
        cluster_tc.saturating_add(rel_tc),
        scale_ns,
        1_000_000_000,
        1,
        1000,
    )
    .max(0);
    let dur_ms = block_duration
        .map(|d| rescale_ticks(d.min(i64::MAX as u64) as i64, scale_ns, 1_000_000_000, 1, 1000).max(0))
        .unwrap_or(0);
    let prefix: &[u8] = match &track.content_encoding {
        MkvContentEncoding::HeaderStripping(p) => p.as_slice(),
        _ => &[],
    };

    for &(start, end) in frame_ranges.iter() {
        let raw = &payload[start..end];
        let data: &[u8] = if prefix.is_empty() {
            raw
        } else {
            strip_scratch.clear();
            strip_scratch.reserve(prefix.len() + raw.len());
            strip_scratch.extend_from_slice(prefix);
            strip_scratch.extend_from_slice(raw);
            strip_scratch.as_slice()
        };
        let ctrl = on_packet(MkvSubtitlePacket {
            stream_index: track.stream_index,
            pts_ms,
            duration_ms: dur_ms,
            data,
        })?;
        if ctrl == ScanControl::Stop {
            return Ok(ScanControl::Stop);
        }
    }
    Ok(ScanControl::Continue)
}

fn extract_first_mkv_block_frame(
    block: &[u8],
    strip_prefix: &[u8],
    frame_ranges: &mut Vec<(usize, usize)>,
) -> Option<Vec<u8>> {
    let (_, tn_len) = read_vint_uint(block)?;
    if tn_len + 3 > block.len() {
        return None;
    }
    let flags = block[tn_len + 2];
    let payload = &block[tn_len + 3..];
    let lacing = (flags >> 1) & 0x03;
    frame_ranges.clear();
    unpack_laced_frames(payload, lacing, frame_ranges)?;
    let &(start, end) = frame_ranges.first()?;
    let slice = &payload[start..end];
    if slice.is_empty() && strip_prefix.is_empty() {
        return None;
    }
    let mut out = Vec::with_capacity(strip_prefix.len() + slice.len());
    out.extend_from_slice(strip_prefix);
    out.extend_from_slice(slice);
    Some(out)
}

#[allow(clippy::too_many_arguments)]
fn feed_mkv_audio_block<F>(
    timecode_scale_ns: u64,
    track: &MkvTrack,
    block: &[u8],
    cluster_tc: i64,
    strip_prefix: &[u8],
    frame_ranges: &mut Vec<(usize, usize)>,
    strip_scratch: &mut Vec<u8>,
    audio_packets: &mut usize,
    max_audio_packets: usize,
    on_audio: &mut F,
) -> bool
where
    F: FnMut(i64, &[u8]) -> bool,
{
    let Some((_, tn_len)) = read_vint_uint(block) else {
        return false;
    };
    if tn_len + 3 > block.len() {
        return false;
    }
    let rel_tc = i16::from_be_bytes([block[tn_len], block[tn_len + 1]]) as i64;
    let flags = block[tn_len + 2];
    let payload = &block[tn_len + 3..];
    let lacing = (flags >> 1) & 0x03;
    frame_ranges.clear();
    if unpack_laced_frames(payload, lacing, frame_ranges).is_none() || frame_ranges.is_empty() {
        return false;
    }
    let base_us = rescale_ticks(
        cluster_tc.saturating_add(rel_tc),
        timecode_scale_ns,
        1_000_000_000,
        1,
        1_000_000,
    )
    .saturating_sub((track.codec_delay_ns / 1000) as i64);
    let default_dur_us = track.default_sample_duration_canonical(timecode_scale_ns);
    let target_ts = track.canonical_timescale(timecode_scale_ns) as u64;
    let mut cur_us = base_us;
    for &(start, end) in frame_ranges.iter() {
        if *audio_packets >= max_audio_packets {
            return true;
        }
        let raw_slice = &payload[start..end];
        let data: &[u8] = if strip_prefix.is_empty() {
            raw_slice
        } else {
            strip_scratch.clear();
            strip_scratch.reserve(strip_prefix.len() + raw_slice.len());
            strip_scratch.extend_from_slice(strip_prefix);
            strip_scratch.extend_from_slice(raw_slice);
            strip_scratch.as_slice()
        };
        if !data.is_empty() {
            *audio_packets += 1;
            let pts_ms = (cur_us / 1000).max(0);
            if on_audio(pts_ms, data) || *audio_packets >= max_audio_packets {
                return true;
            }
            let inferred_ts = infer_audio_frame_duration(track, data, target_ts);
            let dur_ts = if inferred_ts > 0 {
                inferred_ts
            } else {
                default_dur_us
            };
            if dur_ts > 0 && target_ts > 0 {
                cur_us = cur_us.saturating_add(rescale_ticks(
                    dur_ts as i64,
                    1,
                    target_ts,
                    1,
                    1_000_000,
                ));
            }
        }
    }
    false
}

fn truehd_samples_for_rate(sample_rate: u32) -> u32 {
    if sample_rate >= 176_400 {
        160
    } else if sample_rate >= 88_200 {
        80
    } else {
        40
    }
}

fn flac_streaminfo_blocksize(streaminfo: &[u8]) -> Option<u32> {
    if streaminfo.len() < 4 {
        return None;
    }
    let min_bs = u16::from_be_bytes([streaminfo[0], streaminfo[1]]) as u32;
    let max_bs = u16::from_be_bytes([streaminfo[2], streaminfo[3]]) as u32;
    if min_bs > 0 && min_bs == max_bs {
        Some(min_bs)
    } else if max_bs > 0 {
        Some(max_bs)
    } else {
        None
    }
}

fn rescale_audio_samples_to_ts(samples: u32, sample_rate: u32, target_ts: u64) -> u32 {
    if samples == 0 {
        return 0;
    }
    let sr = sample_rate as u64;
    if sr == 0 || target_ts == 0 || sr == target_ts {
        return samples;
    }
    rescale_ticks(samples as i64, 1, sr, 1, target_ts).clamp(1, u32::MAX as i64) as u32
}

/// Infers an individual audio frame's duration in `target_ts` ticks from its
/// bitstream header when Matroska `DefaultDuration` and `BlockDuration` are
/// absent (common on laced TrueHD / DTS / FLAC / E-AC-3 Blu-ray remux tracks).
fn infer_audio_frame_duration(track: &MkvTrack, data: &[u8], target_ts: u64) -> u32 {
    if track.cmaf_codec == Some(Codec::Opus) {
        return rescale_audio_samples_to_ts(960, 48_000, target_ts);
    }
    let samples: u32 = match track.raw_audio_codec_id {
        GBRA_CODEC_TRUEHD | GBRA_CODEC_MLP => {
            // Major sync frame: 0xF8726FBA (TrueHD) or 0xF8726FBB (MLP) at offset 4.
            if data.len() >= 9
                && data[4] == 0xF8
                && data[5] == 0x72
                && data[6] == 0x6F
                && (data[7] == 0xBA || data[7] == 0xBB)
            {
                let ratebits = data[8] >> 4;
                match ratebits & 0x07 {
                    0 => 40,
                    1 => 80,
                    2 => 160,
                    _ => truehd_samples_for_rate(track.sample_rate),
                }
            } else {
                truehd_samples_for_rate(track.sample_rate)
            }
        }
        GBRA_CODEC_DTS => {
            // DTS core syncword: big-endian 7FFE8001 or 16-bit LE FE7F0180.
            let nblks = if data.len() >= 6 && &data[0..4] == &[0x7F, 0xFE, 0x80, 0x01] {
                Some((((data[4] & 0x01) as u32) << 6) | ((data[5] >> 2) as u32))
            } else if data.len() >= 6 && &data[0..4] == &[0xFE, 0x7F, 0x01, 0x80] {
                Some((((data[5] & 0x01) as u32) << 6) | ((data[4] >> 2) as u32))
            } else {
                None
            };
            match nblks {
                Some(n) if n >= 5 => (n + 1) * 32,
                _ => 512,
            }
        }
        GBRA_CODEC_FLAC => {
            let from_hdr = if data.len() >= 4 && data[0] == 0xFF && (data[1] & 0xFC) == 0xF8 {
                let bs_code = data[2] >> 4;
                match bs_code {
                    1 => Some(192),
                    2..=5 => Some(576u32 << (bs_code - 2)),
                    8..=15 => Some(256u32 << (bs_code - 8)),
                    _ => None,
                }
            } else {
                None
            };
            from_hdr
                .or_else(|| flac_streaminfo_blocksize(&track.raw_audio_config))
                .unwrap_or(4096)
        }
        GBRA_CODEC_EAC3 => {
            if data.len() >= 6 && data[0] == 0x0B && data[1] == 0x77 && (data[5] >> 3) > 10 {
                let fscod = data[4] >> 6;
                if fscod == 3 {
                    1536
                } else {
                    match (data[4] >> 4) & 0x03 {
                        0 => 256,
                        1 => 512,
                        2 => 768,
                        _ => 1536,
                    }
                }
            } else {
                1536
            }
        }
        GBRA_CODEC_AC3 => 1536,
        _ => match track.cmaf_codec {
            Some(Codec::Aac) => 1024,
            Some(Codec::Ac3) | Some(Codec::Eac3) => 1536,
            Some(Codec::Flac) => flac_streaminfo_blocksize(&track.raw_audio_config).unwrap_or(4096),
            _ => 0,
        },
    };
    rescale_audio_samples_to_ts(samples, track.sample_rate, target_ts)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum ScanControl {
    Continue,
    Stop,
}

#[derive(Debug, Clone, Copy)]
enum MkvFramePayload<'a> {
    Bytes(&'a [u8]),
    FileExtent { offset: u64, len: u32 },
}

impl MkvFramePayload<'_> {
    #[inline]
    fn is_empty(&self) -> bool {
        match self {
            MkvFramePayload::Bytes(b) => b.is_empty(),
            MkvFramePayload::FileExtent { len, .. } => *len == 0,
        }
    }
}

struct MkvDecodedFrame<'a> {
    pts_scaled: i64,
    pts_ms: i64,
    duration_scaled: u32,
    is_keyframe: bool,
    payload: MkvFramePayload<'a>,
}

/// Synthesizes strictly monotonic non-negative DTS from Matroska presentation-order
/// PTS values and returns `(dts, reorder_delay)` where `reorder_delay >= 0` is the
/// minimum non-negative `media_time_offset` needed so `dts[i] <= pts[i] + offset`
/// (`cts_offset >= 0`) strictly holds for every frame.
pub fn synthesize_mkv_video_dts(pts: &[i64]) -> (Vec<i64>, i64) {
    if pts.is_empty() {
        return (Vec::new(), 0);
    }
    let is_monotonic = pts.windows(2).all(|w| w[0] <= w[1]);
    if is_monotonic {
        return (pts.to_vec(), 0);
    }
    let mut sorted = pts.to_vec();
    sorted.sort_unstable();
    let reorder_delay = sorted
        .iter()
        .zip(pts.iter())
        .map(|(&d, &p)| d.saturating_sub(p))
        .max()
        .unwrap_or(0)
        .max(0);
    (sorted, reorder_delay)
}

/// Parsed HEVC SPS facts from an ISO-BMFF `hvcC` configuration record.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) struct HevcSpsFacts {
    pub reorder_frames: u32,
    pub color_info: Option<VideoColorInfo>,
    /// True when the SPS bitstream parsed cleanly through `vui_parameters_present_flag`
    /// (and `colour_description_present_flag` when VUI is present), so `color_info: None`
    /// definitively means the bitstream omits VUI color metadata.
    pub vui_parsed: bool,
}

/// Parses exact `sps_max_num_reorder_pics` and VUI color signaling from an
/// ISO-BMFF `hvcC` configuration record (ITU-T H.265 7.3.2.2.1 + Annex E).
pub(crate) fn parse_hevc_hvcc_sps_facts(hvcc: &[u8]) -> Option<HevcSpsFacts> {
    if hvcc.len() < 23 || hvcc[0] != 1 {
        return None;
    }
    let num_arrays = hvcc[22] as usize;
    let mut pos = 23usize;
    let mut sps_nal: Option<&[u8]> = None;
    for _ in 0..num_arrays {
        let nal_type = *hvcc.get(pos)? & 0x3F;
        let num_nals = u16::from_be_bytes([*hvcc.get(pos + 1)?, *hvcc.get(pos + 2)?]) as usize;
        pos += 3;
        for _ in 0..num_nals {
            let len = u16::from_be_bytes([*hvcc.get(pos)?, *hvcc.get(pos + 1)?]) as usize;
            pos += 2;
            let end = pos.checked_add(len)?;
            let nal = hvcc.get(pos..end)?;
            if nal_type == 33 && sps_nal.is_none() {
                sps_nal = Some(nal);
            }
            pos = end;
        }
    }
    let sps = sps_nal?;
    if sps.len() < 4 {
        return None;
    }
    let rbsp = strip_emulation_prevention(&sps[2..]);
    let mut br = BitReader::new(&rbsp);
    let _vps_id = br.read_bits(4)?;
    let max_sub_layers_minus1 = br.read_bits(3)? as usize;
    let _temporal_id_nested = br.read_bits(1)?;
    // profile_tier_level(1, max_sub_layers_minus1): 12 bytes = 96 bits
    br.skip_bits(96)?;
    let mut sub_profile = [false; 8];
    let mut sub_level = [false; 8];
    for i in 0..max_sub_layers_minus1.min(8) {
        sub_profile[i] = br.read_flag()?;
        sub_level[i] = br.read_flag()?;
    }
    if max_sub_layers_minus1 > 0 {
        for _ in max_sub_layers_minus1..8 {
            br.skip_bits(2)?;
        }
    }
    for i in 0..max_sub_layers_minus1.min(8) {
        if sub_profile[i] {
            br.skip_bits(88)?;
        }
        if sub_level[i] {
            br.skip_bits(8)?;
        }
    }
    let _sps_id = br.read_ue()?;
    let chroma_format_idc = br.read_ue()?;
    if chroma_format_idc == 3 {
        br.skip_bits(1)?;
    }
    let _pic_w = br.read_ue()?;
    let _pic_h = br.read_ue()?;
    if br.read_flag()? {
        for _ in 0..4 {
            let _ = br.read_ue()?;
        }
    }
    let _bd_luma = br.read_ue()?;
    let _bd_chroma = br.read_ue()?;
    let log2_max_poc_lsb_minus4 = br.read_ue()?;
    let ordering_info_present = br.read_flag()?;
    let start_layer = if ordering_info_present {
        0
    } else {
        max_sub_layers_minus1
    };
    let mut max_reorder = 0u32;
    for _ in start_layer..=max_sub_layers_minus1 {
        let _max_dec_pic_buffering = br.read_ue()?;
        let num_reorder = br.read_ue()?;
        let _max_latency = br.read_ue()?;
        max_reorder = max_reorder.max(num_reorder);
    }
    let reorder_frames = max_reorder.min(16);

    // Continue through remaining SPS fields to VUI color description; if any
    // exotic/truncated tail fails, still return `reorder_frames` with `vui_parsed: false`.
    let vui_res = parse_hevc_sps_tail_vui_color(&mut br, log2_max_poc_lsb_minus4);
    match vui_res {
        Some(color_info) => Some(HevcSpsFacts {
            reorder_frames,
            color_info,
            vui_parsed: true,
        }),
        None => Some(HevcSpsFacts {
            reorder_frames,
            color_info: None,
            vui_parsed: false,
        }),
    }
}

/// Parses the HEVC SPS fields after `sps_sub_layer_ordering_info` through VUI
/// `colour_description_present_flag`. Returns `None` on bitstream syntax failure,
/// `Some(None)` when VUI cleanly omits color signaling, or `Some(Some(ci))`.
fn parse_hevc_sps_tail_vui_color(
    br: &mut BitReader<'_>,
    log2_max_poc_lsb_minus4: u32,
) -> Option<Option<VideoColorInfo>> {
    // Coding/transform block sizes and hierarchy depths (6 ue(v) fields)
    for _ in 0..6 {
        let _ = br.read_ue()?;
    }
    // scaling_list_enabled_flag
    if br.read_flag()? {
        // sps_scaling_list_data_present_flag
        if br.read_flag()? {
            for size_id in 0..4usize {
                let step = if size_id == 3 { 3 } else { 1 };
                let mut matrix_id = 0usize;
                while matrix_id < 6 {
                    let pred_mode_flag = br.read_flag()?;
                    if !pred_mode_flag {
                        let _ = br.read_ue()?;
                    } else {
                        let coef_num = 64usize.min(1usize << (4 + (size_id << 1)));
                        if size_id > 1 {
                            // scaling_list_dc_coef_minus8: se(v) shares ue(v) bit syntax
                            let _ = br.read_ue()?;
                        }
                        for _ in 0..coef_num {
                            // scaling_list_delta_coef: se(v) shares ue(v) bit syntax
                            let _ = br.read_ue()?;
                        }
                    }
                    matrix_id += step;
                }
            }
        }
    }
    // amp_enabled_flag + sample_adaptive_offset_enabled_flag
    br.skip_bits(2)?;
    // pcm_enabled_flag
    if br.read_flag()? {
        br.skip_bits(8)?; // pcm_sample_bit_depth_luma_minus1(4) + chroma_minus1(4)
        let _ = br.read_ue()?;
        let _ = br.read_ue()?;
        br.skip_bits(1)?; // pcm_loop_filter_disabled_flag
    }
    // num_short_term_ref_pic_sets (0..=64)
    let num_st_rps = br.read_ue()? as usize;
    if num_st_rps > 64 {
        return None;
    }
    let mut num_delta_pocs = [0usize; 65];
    for st_rps_idx in 0..num_st_rps {
        let inter_pred = if st_rps_idx != 0 {
            br.read_flag()?
        } else {
            false
        };
        if inter_pred {
            br.skip_bits(1)?; // delta_rps_sign
            let _ = br.read_ue()?; // abs_delta_rps_minus1
            let ref_count = num_delta_pocs[st_rps_idx - 1];
            let mut count = 0usize;
            for _ in 0..=ref_count {
                let used = br.read_flag()?;
                let use_delta = if !used { br.read_flag()? } else { true };
                if used || use_delta {
                    count += 1;
                }
            }
            num_delta_pocs[st_rps_idx] = count;
        } else {
            let num_neg = br.read_ue()? as usize;
            let num_pos = br.read_ue()? as usize;
            if num_neg > 16 || num_pos > 16 {
                return None;
            }
            for _ in 0..num_neg {
                let _ = br.read_ue()?;
                br.skip_bits(1)?;
            }
            for _ in 0..num_pos {
                let _ = br.read_ue()?;
                br.skip_bits(1)?;
            }
            num_delta_pocs[st_rps_idx] = num_neg + num_pos;
        }
    }
    // long_term_ref_pics_present_flag
    if br.read_flag()? {
        if log2_max_poc_lsb_minus4 > 12 {
            return None;
        }
        let poc_bits = (log2_max_poc_lsb_minus4 + 4) as usize;
        let num_lt = br.read_ue()? as usize;
        if num_lt > 32 {
            return None;
        }
        for _ in 0..num_lt {
            br.skip_bits(poc_bits + 1)?;
        }
    }
    // sps_temporal_mvp_enabled_flag + strong_intra_smoothing_enabled_flag
    br.skip_bits(2)?;
    // vui_parameters_present_flag
    if !br.read_flag()? {
        return Some(None);
    }
    // VUI: aspect_ratio_info_present_flag
    if br.read_flag()? {
        let ar_idc = br.read_bits(8)?;
        if ar_idc == 255 {
            br.skip_bits(32)?; // sar_width(16) + sar_height(16)
        }
    }
    // VUI: overscan_info_present_flag
    if br.read_flag()? {
        br.skip_bits(1)?; // overscan_appropriate_flag
    }
    // VUI: video_signal_type_present_flag
    if !br.read_flag()? {
        return Some(None);
    }
    br.skip_bits(3)?; // video_format
    let full_range = br.read_flag()?;
    if br.read_flag()? {
        let primaries = br.read_bits(8)? as u16;
        let transfer = br.read_bits(8)? as u16;
        let matrix = br.read_bits(8)? as u16;
        if primaries != 2 || transfer != 2 || matrix != 2 || full_range {
            return Some(Some(VideoColorInfo {
                primaries,
                transfer,
                matrix,
                full_range,
            }));
        }
        return Some(None);
    }
    if full_range {
        return Some(Some(VideoColorInfo {
            primaries: 2,
            transfer: 2,
            matrix: 2,
            full_range: true,
        }));
    }
    Some(None)
}

/// Parses exact `sps_max_num_reorder_pics` from an ISO-BMFF `hvcC` configuration record.
pub(crate) fn parse_hevc_hvcc_reorder_frames(hvcc: &[u8]) -> Option<u32> {
    parse_hevc_hvcc_sps_facts(hvcc).map(|f| f.reorder_frames)
}

/// Parses `max_num_reorder_frames` from an ISO-BMFF `avcC` record when present
/// (returns `Some(0)` immediately for Baseline profile `66`, or parses SPS VUI
/// `bitstream_restriction_flag` when available; `None` falls back to default).
pub(crate) fn parse_h264_avcc_reorder_frames(avcc: &[u8]) -> Option<u32> {
    if avcc.len() < 7 || avcc[0] != 1 {
        return None;
    }
    let profile_idc = avcc[1];
    if profile_idc == 66 {
        return Some(0);
    }
    let num_sps = (avcc[5] & 0x1F) as usize;
    if num_sps == 0 {
        return None;
    }
    let sps_len = u16::from_be_bytes([*avcc.get(6)?, *avcc.get(7)?]) as usize;
    let sps = avcc.get(8..8usize.checked_add(sps_len)?)?;
    parse_h264_sps_vui_reorder_frames(sps)
}

fn parse_h264_sps_vui_reorder_frames(sps: &[u8]) -> Option<u32> {
    if sps.len() < 5 {
        return None;
    }
    let rbsp = strip_emulation_prevention(&sps[1..]);
    if rbsp.len() < 4 {
        return None;
    }
    let profile_idc = rbsp[0];
    let mut br = BitReader::new(&rbsp[3..]);
    let _sps_id = br.read_ue()?;
    if matches!(
        profile_idc,
        100 | 110 | 122 | 244 | 44 | 83 | 86 | 118 | 128 | 138 | 139 | 134 | 135
    ) {
        let chroma_fmt = br.read_ue()?;
        if chroma_fmt == 3 {
            br.skip_bits(1)?;
        }
        let _ = br.read_ue()?; // bit_depth_luma_minus8
        let _ = br.read_ue()?; // bit_depth_chroma_minus8
        br.skip_bits(1)?; // qpprime_y_zero_transform_bypass_flag
        if br.read_flag()? {
            // seq_scaling_matrix_present_flag
            let list_count = if chroma_fmt != 3 { 8 } else { 12 };
            for i in 0..list_count {
                if br.read_flag()? {
                    let size = if i < 6 { 16 } else { 64 };
                    let mut last_scale = 8i64;
                    let mut next_scale = 8i64;
                    for _ in 0..size {
                        if next_scale != 0 {
                            let delta = i64::from(br.read_se()?);
                            next_scale = (last_scale + delta + 256) % 256;
                        }
                        if next_scale != 0 {
                            last_scale = next_scale;
                        }
                    }
                }
            }
        }
    }
    let _log2_max_frame_num = br.read_ue()?;
    let poc_type = br.read_ue()?;
    if poc_type == 0 {
        let _ = br.read_ue()?;
    } else if poc_type == 1 {
        br.skip_bits(1)?;
        let _ = br.read_se()?;
        let _ = br.read_se()?;
        let num_ref = br.read_ue()?;
        for _ in 0..num_ref.min(256) {
            let _ = br.read_se()?;
        }
    }
    let _max_num_ref_frames = br.read_ue()?;
    br.skip_bits(1)?; // gaps_in_frame_num_value_allowed_flag
    let _ = br.read_ue()?; // pic_width_in_mbs_minus1
    let _ = br.read_ue()?; // pic_height_in_map_units_minus1
    let frame_mbs_only = br.read_flag()?;
    if !frame_mbs_only {
        br.skip_bits(1)?; // mb_adaptive_frame_field_flag
    }
    br.skip_bits(1)?; // direct_8x8_inference_flag
    if br.read_flag()? {
        // frame_cropping_flag
        for _ in 0..4 {
            let _ = br.read_ue()?;
        }
    }
    if !br.read_flag()? {
        return None; // vui_parameters_present_flag == 0
    }
    if br.read_flag()? {
        // aspect_ratio_info_present_flag
        if br.read_bits(8)? == 255 {
            br.skip_bits(32)?;
        }
    }
    if br.read_flag()? {
        br.skip_bits(1)?; // overscan_appropriate_flag
    }
    if br.read_flag()? {
        // video_signal_type_present_flag
        br.skip_bits(4)?;
        if br.read_flag()? {
            br.skip_bits(24)?;
        }
    }
    if br.read_flag()? {
        // chroma_loc_info_present_flag
        let _ = br.read_ue()?;
        let _ = br.read_ue()?;
    }
    if br.read_flag()? {
        // timing_info_present_flag
        br.skip_bits(65)?;
    }
    let skip_hrd = |br: &mut BitReader<'_>| -> Option<()> {
        let cpb_cnt_m1 = br.read_ue()?;
        br.skip_bits(8)?;
        for _ in 0..=cpb_cnt_m1.min(31) {
            let _ = br.read_ue()?;
            let _ = br.read_ue()?;
            br.skip_bits(1)?;
        }
        br.skip_bits(20)?;
        Some(())
    };
    let nal_hrd = br.read_flag()?;
    if nal_hrd {
        skip_hrd(&mut br)?;
    }
    let vcl_hrd = br.read_flag()?;
    if vcl_hrd {
        skip_hrd(&mut br)?;
    }
    if nal_hrd || vcl_hrd {
        br.skip_bits(1)?; // low_delay_hrd_flag
    }
    br.skip_bits(1)?; // pic_struct_present_flag
    if !br.read_flag()? {
        return None; // bitstream_restriction_flag == 0
    }
    br.skip_bits(1)?; // motion_vectors_over_pic_boundaries_flag
    let _ = br.read_ue()?; // max_bytes_per_pic_denom
    let _ = br.read_ue()?; // max_bits_per_mb_denom
    let _ = br.read_ue()?; // log2_max_mv_length_horizontal
    let _ = br.read_ue()?; // log2_max_mv_length_vertical
    let max_num_reorder_frames = br.read_ue()?;
    Some(max_num_reorder_frames.min(16))
}

// ---------------------------------------------------------------------------
// EBML VINT, lacing, and element parsers
// ---------------------------------------------------------------------------

/// Reads a 1..=4 byte EBML Element ID (keeping the leading marker bit).
pub fn read_element_id(data: &[u8]) -> Option<(u32, usize)> {
    let b0 = *data.first()?;
    if b0 == 0 {
        return None;
    }
    let lz = b0.leading_zeros() as usize;
    if lz > 3 {
        return None;
    }
    let len = lz + 1;
    if data.len() < len {
        return None;
    }
    let mut val = 0u32;
    for &b in &data[..len] {
        val = (val << 8) | (b as u32);
    }
    Some((val, len))
}

/// Reads a 1..=8 byte EBML data-size VINT. Returns `Ok((None, len))` when all
/// value bits are 1 (unknown / streaming element size).
pub fn read_vint_size(data: &[u8]) -> Option<(Option<u64>, usize)> {
    let b0 = *data.first()?;
    if b0 == 0 {
        return None;
    }
    let lz = b0.leading_zeros() as usize;
    let len = lz + 1;
    if len > 8 || data.len() < len {
        return None;
    }
    let mask = if lz == 7 { 0u8 } else { (1u8 << (7 - lz)) - 1 };
    let mut val = (b0 & mask) as u64;
    for &b in &data[1..len] {
        val = (val << 8) | (b as u64);
    }
    let all_ones = (1u64 << (7 * len)) - 1;
    if val == all_ones {
        Some((None, len))
    } else {
        Some((Some(val), len))
    }
}

/// Reads an unsigned EBML VINT value (e.g. `TrackNumber` or EBML lacing first size).
pub fn read_vint_uint(data: &[u8]) -> Option<(u64, usize)> {
    let b0 = *data.first()?;
    if b0 == 0 {
        return None;
    }
    let lz = b0.leading_zeros() as usize;
    let len = lz + 1;
    if len > 8 || data.len() < len {
        return None;
    }
    let mask = if lz == 7 { 0u8 } else { (1u8 << (7 - lz)) - 1 };
    let mut val = (b0 & mask) as u64;
    for &b in &data[1..len] {
        val = (val << 8) | (b as u64);
    }
    Some((val, len))
}

/// Reads a signed EBML VINT delta (used in EBML lacing).
pub fn read_vint_sint(data: &[u8]) -> Option<(i64, usize)> {
    let (uval, len) = read_vint_uint(data)?;
    let bias = (1i64 << (7 * len - 1)) - 1;
    Some(((uval as i64) - bias, len))
}

fn read_elem_hdr<S: PreadSource + ?Sized>(
    reader: &mut BufferedPread<'_, S>,
) -> Result<(u32, Option<u64>), MkvError> {
    let peek = reader.peek(12)?;
    if peek.is_empty() {
        return Err(MkvError::Eof);
    }
    let (id, id_len) = read_element_id(peek).ok_or(MkvError::Invalid("invalid EBML ID"))?;
    let (size, sz_len) =
        read_vint_size(&peek[id_len..]).ok_or(MkvError::Invalid("invalid EBML size"))?;
    reader.skip((id_len + sz_len) as u64);
    Ok((id, size))
}

fn read_element_body_at<S: PreadSource + ?Sized>(
    file: &S,
    file_size: u64,
    offset: u64,
    want_id: u32,
    max_len: usize,
) -> Result<Vec<u8>, MkvError> {
    let mut hdr = [0u8; 16];
    let avail = (file_size.saturating_sub(offset) as usize).min(hdr.len());
    if avail < 2 {
        return Err(MkvError::Invalid("truncated target element"));
    }
    crate::demux_cache::read_exact_at(file, offset, &mut hdr[..avail])?;
    let (id, id_len) = read_element_id(&hdr[..avail]).ok_or(MkvError::Invalid("bad target ID"))?;
    if id != want_id {
        return Err(MkvError::Invalid("SeekHead target ID mismatch"));
    }
    let (size_opt, sz_len) =
        read_vint_size(&hdr[id_len..avail]).ok_or(MkvError::Invalid("bad target size"))?;
    let sz = size_opt.ok_or(MkvError::Unsupported("unknown-size target element"))?;
    if sz > max_len as u64 {
        return Err(MkvError::Unsupported("target element exceeds size cap"));
    }
    let body_off = offset + (id_len + sz_len) as u64;
    if body_off.saturating_add(sz) > file_size {
        return Err(MkvError::Invalid("target element past EOF"));
    }
    Ok(read_range_at(file, body_off, sz as usize)?)
}

fn is_top_level_segment_child(id: u32) -> bool {
    matches!(
        id,
        ID_CLUSTER
            | ID_CUES
            | ID_SEEK_HEAD
            | ID_INFO
            | ID_TRACKS
            | ID_TAGS
            | ID_CHAPTERS
            | ID_ATTACHMENTS
            | ID_EBML
            | 0xEC // Void
            | 0xBF // CRC-32
    )
}

struct EbmlChild<'a> {
    id: u32,
    body: &'a [u8],
}

fn iter_ebml_children(mut data: &[u8]) -> Vec<EbmlChild<'_>> {
    let mut out = Vec::new();
    while !data.is_empty() {
        let Some((id, id_len)) = read_element_id(data) else {
            break;
        };
        let Some((size_opt, sz_len)) = read_vint_size(&data[id_len..]) else {
            break;
        };
        let hdr_len = id_len + sz_len;
        let body_len = match size_opt {
            Some(sz) => (sz as usize).min(data.len().saturating_sub(hdr_len)),
            None => data.len().saturating_sub(hdr_len),
        };
        out.push(EbmlChild {
            id,
            body: &data[hdr_len..hdr_len + body_len],
        });
        data = &data[hdr_len + body_len..];
    }
    out
}

fn parse_ebml_uint(b: &[u8]) -> u64 {
    let mut v = 0u64;
    for &byte in b.iter().take(8) {
        v = (v << 8) | (byte as u64);
    }
    v
}

fn parse_ebml_float(b: &[u8]) -> f64 {
    match b.len() {
        4 => f32::from_be_bytes([b[0], b[1], b[2], b[3]]) as f64,
        8 => f64::from_be_bytes([b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7]]),
        _ => 0.0,
    }
}

fn parse_ebml_str(b: &[u8]) -> String {
    let trimmed = match b.iter().position(|&c| c == 0) {
        Some(pos) => &b[..pos],
        None => b,
    };
    String::from_utf8_lossy(trimmed).into_owned()
}

fn parse_ebml_doctype(body: &[u8]) -> Result<String, MkvError> {
    for c in iter_ebml_children(body) {
        if c.id == ID_DOC_TYPE {
            return Ok(parse_ebml_str(c.body).trim().to_ascii_lowercase());
        }
    }
    Ok("matroska".to_string())
}

fn parse_seek_head(body: &[u8], segment_data_offset: u64, out: &mut Vec<(u32, u64)>) {
    for c in iter_ebml_children(body) {
        if c.id != ID_SEEK {
            continue;
        }
        let mut seek_id = 0u32;
        let mut seek_pos: Option<u64> = None;
        for sc in iter_ebml_children(c.body) {
            match sc.id {
                ID_SEEK_ID if !sc.body.is_empty() && sc.body.len() <= 4 => {
                    seek_id = parse_ebml_uint(sc.body) as u32;
                }
                ID_SEEK_POSITION => {
                    seek_pos = Some(parse_ebml_uint(sc.body));
                }
                _ => {}
            }
        }
        if seek_id != 0 {
            if let Some(rel) = seek_pos {
                let abs = segment_data_offset.saturating_add(rel);
                if !out.contains(&(seek_id, abs)) {
                    out.push((seek_id, abs));
                }
            }
        }
    }
}

fn parse_info(body: &[u8]) -> Result<(u64, i64), MkvError> {
    let mut timecode_scale = 1_000_000u64;
    let mut duration_f = 0.0f64;
    for c in iter_ebml_children(body) {
        match c.id {
            ID_TIMECODE_SCALE => {
                let v = parse_ebml_uint(c.body);
                if v > 0 {
                    timecode_scale = v;
                }
            }
            ID_DURATION => {
                let f = parse_ebml_float(c.body);
                if f > 0.0 && f.is_finite() {
                    duration_f = f;
                }
            }
            _ => {}
        }
    }
    let duration_ms = if duration_f > 0.0 {
        ((duration_f * (timecode_scale as f64)) / 1_000_000.0).round() as i64
    } else {
        0
    };
    Ok((timecode_scale, duration_ms))
}

fn parse_tracks(body: &[u8]) -> Result<Vec<MkvTrack>, MkvError> {
    let mut tracks = Vec::new();
    for c in iter_ebml_children(body) {
        if c.id != ID_TRACK_ENTRY {
            continue;
        }
        let stream_index = tracks.len() as i32;
        tracks.push(parse_track_entry(c.body, stream_index));
    }
    Ok(tracks)
}

fn parse_track_entry(body: &[u8], stream_index: i32) -> MkvTrack {
    let mut track_number = (stream_index + 1) as u64;
    let mut kind = MkvTrackKind::Other;
    let mut is_default = true;
    let mut is_forced = false;
    let mut default_duration_ns = 0u64;
    let mut codec_delay_ns = 0u64;
    let mut seek_pre_roll_ns = 0u64;
    let mut title = String::new();
    let mut lang_legacy = "eng".to_string();
    let mut lang_bcp47 = String::new();
    let mut codec_id = String::new();
    let mut codec_private: Vec<u8> = Vec::new();

    let mut width = 0u16;
    let mut height = 0u16;
    let mut bit_depth = 8u8;
    let mut flag_interlaced = 0u8;
    let mut pixel_aspect: Option<[u32; 2]> = None;
    let mut color_info: Option<VideoColorInfo> = None;
    let mut mastering_display: Option<[u8; 24]> = None;
    let mut content_light_level: Option<[u8; 4]> = None;
    let mut dv_profile = 0i32;
    let mut dv_bl_compat_id = 0i32;
    let mut dv_el_present = false;
    let mut dv_config_box_type: Option<[u8; 4]> = None;
    let mut dv_config: Option<Vec<u8>> = None;

    let mut sampling_freq = 0.0f64;
    let mut output_sampling_freq = 0.0f64;
    let mut channels = 1u16;
    let mut audio_bit_depth = 16u16;
    let mut content_encoding = MkvContentEncoding::None;

    for c in iter_ebml_children(body) {
        match c.id {
            ID_TRACK_NUMBER => track_number = parse_ebml_uint(c.body),
            ID_TRACK_TYPE => {
                kind = match parse_ebml_uint(c.body) {
                    1 => MkvTrackKind::Video,
                    2 => MkvTrackKind::Audio,
                    17 => MkvTrackKind::Subtitle,
                    _ => MkvTrackKind::Other,
                };
            }
            ID_FLAG_DEFAULT => is_default = parse_ebml_uint(c.body) != 0,
            ID_FLAG_FORCED => is_forced = parse_ebml_uint(c.body) != 0,
            ID_DEFAULT_DURATION => default_duration_ns = parse_ebml_uint(c.body),
            ID_CODEC_DELAY => codec_delay_ns = parse_ebml_uint(c.body),
            ID_SEEK_PRE_ROLL => seek_pre_roll_ns = parse_ebml_uint(c.body),
            ID_NAME => title = parse_ebml_str(c.body).trim().to_string(),
            ID_LANGUAGE => lang_legacy = parse_ebml_str(c.body),
            ID_LANGUAGE_BCP47 => lang_bcp47 = parse_ebml_str(c.body),
            ID_CODEC_ID => codec_id = parse_ebml_str(c.body).trim().to_string(),
            ID_CODEC_PRIVATE => codec_private = c.body.to_vec(),
            ID_VIDEO => {
                let mut disp_w = 0u64;
                let mut disp_h = 0u64;
                let mut disp_unit = 0u64;
                for vc in iter_ebml_children(c.body) {
                    match vc.id {
                        ID_FLAG_INTERLACED => {
                            flag_interlaced = parse_ebml_uint(vc.body).min(2) as u8;
                        }
                        ID_PIXEL_WIDTH => width = parse_ebml_uint(vc.body).min(u16::MAX as u64) as u16,
                        ID_PIXEL_HEIGHT => {
                            height = parse_ebml_uint(vc.body).min(u16::MAX as u64) as u16
                        }
                        ID_DISPLAY_WIDTH => disp_w = parse_ebml_uint(vc.body),
                        ID_DISPLAY_HEIGHT => disp_h = parse_ebml_uint(vc.body),
                        ID_DISPLAY_UNIT => disp_unit = parse_ebml_uint(vc.body),
                        ID_COLOUR => {
                            let parsed_col = parse_mkv_colour(vc.body);
                            if parsed_col.bit_depth > 0 {
                                bit_depth = parsed_col.bit_depth;
                            }
                            color_info = parsed_col.color_info;
                            mastering_display = parsed_col.mdcv;
                            content_light_level = parsed_col.clli;
                        }
                        _ => {}
                    }
                }
                if disp_unit == 0
                    && disp_w > 0
                    && disp_h > 0
                    && width > 0
                    && height > 0
                    && (disp_w != width as u64 || disp_h != height as u64)
                {
                    let num = (disp_w as u128) * (height as u128);
                    let den = (disp_h as u128) * (width as u128);
                    let (mut a, mut b) = (num, den);
                    while b != 0 {
                        let t = a % b;
                        a = b;
                        b = t;
                    }
                    let g = a.max(1);
                    if let (Ok(sn), Ok(sd)) = (u32::try_from(num / g), u32::try_from(den / g)) {
                        if sn > 0 && sd > 0 && sn != sd {
                            pixel_aspect = Some([sn, sd]);
                        }
                    }
                }
            }
            ID_BLOCK_ADD_MAPPING => {
                let mut add_type = 0u64;
                let mut extra: &[u8] = &[];
                for bc in iter_ebml_children(c.body) {
                    match bc.id {
                        ID_BLOCK_ADD_ID_TYPE => add_type = parse_ebml_uint(bc.body),
                        ID_BLOCK_ADD_ID_EXTRA => extra = bc.body,
                        _ => {}
                    }
                }
                let box_tag = match add_type {
                    0x6476_6343 => Some(*b"dvcC"),
                    0x6476_7643 => Some(*b"dvvC"),
                    0x6476_7743 => Some(*b"dvwC"),
                    _ => None,
                };
                if let (Some(tag), true) = (box_tag, extra.len() >= 5) {
                    dv_profile = ((extra[2] >> 1) & 0x7F) as i32;
                    dv_el_present = (extra[3] & 0x02) != 0;
                    dv_bl_compat_id = ((extra[4] >> 4) & 0x0F) as i32;
                    dv_config_box_type = Some(tag);
                    dv_config = Some(extra.to_vec());
                }
            }
            ID_AUDIO => {
                for ac in iter_ebml_children(c.body) {
                    match ac.id {
                        ID_SAMPLING_FREQ => sampling_freq = parse_ebml_float(ac.body),
                        ID_OUTPUT_SAMPLING_FREQ => output_sampling_freq = parse_ebml_float(ac.body),
                        ID_CHANNELS => {
                            channels = parse_ebml_uint(ac.body).clamp(1, u16::MAX as u64) as u16
                        }
                        ID_BIT_DEPTH => {
                            let bd = parse_ebml_uint(ac.body);
                            if bd > 0 {
                                audio_bit_depth = bd.min(32) as u16;
                            }
                        }
                        _ => {}
                    }
                }
            }
            ID_CONTENT_ENCODINGS => {
                content_encoding = parse_content_encodings(c.body);
            }
            _ => {}
        }
    }

    let language = normalize_lang(if !lang_bcp47.is_empty() {
        &lang_bcp47
    } else {
        &lang_legacy
    });

    let eff_sr = if output_sampling_freq > 0.0 && output_sampling_freq.is_finite() {
        output_sampling_freq.round() as u32
    } else if sampling_freq > 0.0 && sampling_freq.is_finite() {
        sampling_freq.round() as u32
    } else if kind == MkvTrackKind::Audio {
        8_000
    } else {
        0
    };

    let (codec_name, cmaf_codec, raw_audio_codec_id, is_text_subtitle) =
        map_mkv_codec_id(&codec_id, kind);

    // Refine video bit depth from CodecPrivate when Colour.BitsPerChannel was absent.
    if kind == MkvTrackKind::Video && bit_depth == 8 {
        match cmaf_codec {
            Some(Codec::Hevc) if codec_private.len() >= 18 && codec_private[0] == 1 => {
                bit_depth = (8 + (codec_private[17] & 0x07)).min(16);
            }
            Some(Codec::Av1) if codec_private.len() >= 3 && codec_private[0] == 0x81 => {
                let high_bd = (codec_private[2] & 0x40) != 0;
                let twelve = (codec_private[2] & 0x20) != 0;
                bit_depth = if high_bd && twelve {
                    12
                } else if high_bd {
                    10
                } else {
                    8
                };
            }
            _ => {}
        }
    }

    let sample_entry_type = if dv_config.is_some() {
        match cmaf_codec {
            Some(Codec::Hevc) => Some(*b"dvh1"),
            Some(Codec::Av1) => Some(*b"dav1"),
            _ => None,
        }
    } else {
        None
    };

    // Normalize CodecPrivate for AAC (synthesize 2-byte ASC if missing) and FLAC (extract 34-byte STREAMINFO).
    let mut codec_config = codec_private;
    let mut raw_audio_config = Vec::new();
    let mut sample_rate = eff_sr;
    if cmaf_codec == Some(Codec::Opus) {
        sample_rate = 48_000;
        if codec_config.len() >= 10 && &codec_config[0..8] == b"OpusHead" && codec_config[9] > 0 {
            channels = codec_config[9] as u16;
        }
    } else if cmaf_codec == Some(Codec::Aac) && codec_config.is_empty() {
        if let Some(asc) = synthesize_mkv_aac_asc(&codec_id, sampling_freq as u32, channels) {
            codec_config = asc;
        }
    } else if cmaf_codec == Some(Codec::Flac) {
        if let Some(si) = extract_flac_streaminfo_from_mkv(&codec_config) {
            raw_audio_config = si.clone();
            codec_config = si;
        }
    }

    MkvTrack {
        stream_index,
        track_number,
        kind,
        codec_id,
        codec_name,
        cmaf_codec,
        raw_audio_codec_id,
        is_text_subtitle,
        default_duration_ns,
        codec_delay_ns,
        seek_pre_roll_ns,
        language,
        title,
        is_default,
        is_forced,
        width,
        height,
        bit_depth,
        flag_interlaced,
        pixel_aspect,
        color_info,
        mastering_display,
        content_light_level,
        sample_entry_type,
        dv_profile,
        dv_bl_compat_id,
        dv_el_present,
        dv_config_box_type,
        dv_config,
        sample_rate,
        channels,
        sample_size: audio_bit_depth,
        codec_config,
        raw_audio_config,
        content_encoding,
    }
}

struct ParsedMkvColour {
    bit_depth: u8,
    color_info: Option<VideoColorInfo>,
    mdcv: Option<[u8; 24]>,
    clli: Option<[u8; 4]>,
}

fn parse_mkv_colour(body: &[u8]) -> ParsedMkvColour {
    let mut prim = 2u16;
    let mut trc = 2u16;
    let mut mat = 2u16;
    let mut range = 0u64;
    let mut bit_depth = 0u8;
    let mut max_cll = 0u16;
    let mut max_fall = 0u16;
    let mut mdcv: Option<[u8; 24]> = None;

    for c in iter_ebml_children(body) {
        match c.id {
            ID_PRIMARIES => prim = parse_ebml_uint(c.body).min(u16::MAX as u64) as u16,
            ID_TRANSFER_CHARS => trc = parse_ebml_uint(c.body).min(u16::MAX as u64) as u16,
            ID_MATRIX_COEFFS => mat = parse_ebml_uint(c.body).min(u16::MAX as u64) as u16,
            ID_COLOUR_RANGE => range = parse_ebml_uint(c.body),
            ID_BITS_PER_CHANNEL => {
                let bd = parse_ebml_uint(c.body);
                if bd > 0 {
                    bit_depth = bd.min(16) as u8;
                }
            }
            ID_MAX_CLL => max_cll = parse_ebml_uint(c.body).min(u16::MAX as u64) as u16,
            ID_MAX_FALL => max_fall = parse_ebml_uint(c.body).min(u16::MAX as u64) as u16,
            ID_MASTERING_METADATA => {
                mdcv = parse_mkv_mastering_metadata(c.body);
            }
            _ => {}
        }
    }

    let color_info = if prim != 2 || trc != 2 || mat != 2 {
        Some(VideoColorInfo {
            primaries: prim,
            transfer: trc,
            matrix: mat,
            full_range: range == 2,
        })
    } else {
        None
    };

    let clli = if max_cll > 0 || max_fall > 0 {
        let mut out = [0u8; 4];
        out[0..2].copy_from_slice(&max_cll.to_be_bytes());
        out[2..4].copy_from_slice(&max_fall.to_be_bytes());
        Some(out)
    } else {
        None
    };

    ParsedMkvColour {
        bit_depth,
        color_info,
        mdcv,
        clli,
    }
}

fn parse_mkv_mastering_metadata(body: &[u8]) -> Option<[u8; 24]> {
    let (mut rx, mut ry, mut gx, mut gy, mut bx, mut by) = (0.0, 0.0, 0.0, 0.0, 0.0, 0.0);
    let (mut wx, mut wy, mut lmax, mut lmin) = (0.0, 0.0, 0.0, 0.0);
    let mut has_p = false;
    let mut has_l = false;

    for c in iter_ebml_children(body) {
        let v = parse_ebml_float(c.body);
        if !v.is_finite() || v < 0.0 {
            continue;
        }
        match c.id {
            ID_PRIMARY_R_X => { rx = v; has_p = true; }
            ID_PRIMARY_R_Y => { ry = v; has_p = true; }
            ID_PRIMARY_G_X => { gx = v; has_p = true; }
            ID_PRIMARY_G_Y => { gy = v; has_p = true; }
            ID_PRIMARY_B_X => { bx = v; has_p = true; }
            ID_PRIMARY_B_Y => { by = v; has_p = true; }
            ID_WHITE_X => { wx = v; has_p = true; }
            ID_WHITE_Y => { wy = v; has_p = true; }
            ID_LUM_MAX => { lmax = v; has_l = true; }
            ID_LUM_MIN => { lmin = v; has_l = true; }
            _ => {}
        }
    }
    if !has_p || !has_l {
        return None;
    }
    let scale16 = |f: f64| -> u16 { (f * 50_000.0).round().clamp(0.0, u16::MAX as f64) as u16 };
    let scale32 = |f: f64| -> u32 { (f * 10_000.0).round().clamp(0.0, u32::MAX as f64) as u32 };

    // SMPTE ST 2086 / ISO-BMFF mdcv order: G, B, R, White, MaxLum, MinLum.
    let mut out = [0u8; 24];
    out[0..2].copy_from_slice(&scale16(gx).to_be_bytes());
    out[2..4].copy_from_slice(&scale16(gy).to_be_bytes());
    out[4..6].copy_from_slice(&scale16(bx).to_be_bytes());
    out[6..8].copy_from_slice(&scale16(by).to_be_bytes());
    out[8..10].copy_from_slice(&scale16(rx).to_be_bytes());
    out[10..12].copy_from_slice(&scale16(ry).to_be_bytes());
    out[12..14].copy_from_slice(&scale16(wx).to_be_bytes());
    out[14..16].copy_from_slice(&scale16(wy).to_be_bytes());
    out[16..20].copy_from_slice(&scale32(lmax).to_be_bytes());
    out[20..24].copy_from_slice(&scale32(lmin).to_be_bytes());
    Some(out)
}

/// Walks Matroska `Attachments -> AttachedFile` metadata via a small 4 KiB
/// `BufferedPread` window, recording exact `(data_offset, data_len)` spans for
/// `FileData` while immediately seeking past every payload with zero font I/O.
fn parse_attachments_meta<S: PreadSource + ?Sized>(
    file: &S,
    file_size: u64,
    body_off: u64,
    elem_end: u64,
    base_stream_index: i32,
) -> Vec<MkvAttachmentMeta> {
    let mut out = Vec::new();
    let end = elem_end.min(file_size);
    if body_off >= end {
        return out;
    }
    let mut reader = BufferedPread::new(file, end, body_off, ATTACHMENT_META_BUF_BYTES);
    let mut str_buf: Vec<u8> = Vec::with_capacity(256);

    while reader.pos() < end && out.len() < MAX_MKV_ATTACHMENTS {
        let Ok((id, size_opt)) = read_elem_hdr(&mut reader) else {
            break;
        };
        let Some(sz) = size_opt else {
            break;
        };
        let child_start = reader.pos();
        let child_end = child_start.saturating_add(sz).min(end);
        if id != ID_ATTACHED_FILE {
            reader.seek_to(child_end);
            continue;
        }

        let mut filename = String::new();
        let mut mime_type = String::new();
        let mut data_offset = 0u64;
        let mut data_len = 0u64;
        let mut sub_elems = 0usize;

        while reader.pos() < child_end && sub_elems < 64 {
            sub_elems += 1;
            let Ok((sid, ssz_opt)) = read_elem_hdr(&mut reader) else {
                break;
            };
            let Some(ssz) = ssz_opt else {
                break;
            };
            let s_body = reader.pos();
            let s_end = s_body.saturating_add(ssz).min(child_end);
            match sid {
                ID_FILE_NAME if ssz <= 4096 => {
                    if reader.read_exact_into(ssz as usize, &mut str_buf).is_ok() {
                        filename = parse_ebml_str(&str_buf).trim().to_string();
                    } else {
                        break;
                    }
                }
                ID_FILE_MIME_TYPE if ssz <= 1024 => {
                    if reader.read_exact_into(ssz as usize, &mut str_buf).is_ok() {
                        mime_type = parse_ebml_str(&str_buf).trim().to_string();
                    } else {
                        break;
                    }
                }
                ID_FILE_DATA => {
                    data_offset = s_body;
                    data_len = s_end.saturating_sub(s_body);
                    // Skip payload bytes completely without reading them from storage.
                    reader.seek_to(s_end);
                }
                _ => {
                    reader.seek_to(s_end);
                }
            }
        }

        let stream_index = base_stream_index.saturating_add(out.len() as i32);
        out.push(MkvAttachmentMeta {
            stream_index,
            filename,
            mime_type,
            data_offset,
            data_len,
        });
        reader.seek_to(child_end);
    }

    out
}

fn parse_content_encodings(body: &[u8]) -> MkvContentEncoding {
    let mut encodings = Vec::new();
    for c in iter_ebml_children(body) {
        if c.id == ID_CONTENT_ENCODING {
            encodings.push(c.body);
        }
    }
    if encodings.is_empty() {
        return MkvContentEncoding::None;
    }
    if encodings.len() > 1 {
        return MkvContentEncoding::Unsupported;
    }
    let mut scope = 1u64;
    let mut enc_type = 0u64; // 0 = compression, 1 = encryption
    let mut comp_algo = 0u64; // default 0 = zlib!
    let mut comp_settings: Vec<u8> = Vec::new();

    for c in iter_ebml_children(encodings[0]) {
        match c.id {
            ID_CONTENT_ENCODING_SCOPE => scope = parse_ebml_uint(c.body),
            ID_CONTENT_ENCODING_TYPE => enc_type = parse_ebml_uint(c.body),
            ID_CONTENT_COMPRESSION => {
                for cc in iter_ebml_children(c.body) {
                    match cc.id {
                        ID_CONTENT_COMP_ALGO => comp_algo = parse_ebml_uint(cc.body),
                        ID_CONTENT_COMP_SETTINGS => comp_settings = cc.body.to_vec(),
                        _ => {}
                    }
                }
            }
            _ => {}
        }
    }

    // Only frame-level header stripping (type=0, algo=3, scope=1) is handled inline.
    if enc_type == 0 && comp_algo == 3 && scope == 1 {
        MkvContentEncoding::HeaderStripping(comp_settings)
    } else {
        MkvContentEncoding::Unsupported
    }
}

fn map_mkv_codec_id(codec_id: &str, kind: MkvTrackKind) -> (String, Option<Codec>, u8, bool) {
    match codec_id {
        // Video
        "V_MPEG4/ISO/AVC" => ("h264".to_string(), Some(Codec::H264), GBRA_CODEC_UNKNOWN, false),
        "V_MPEGH/ISO/HEVC" => ("hevc".to_string(), Some(Codec::Hevc), GBRA_CODEC_UNKNOWN, false),
        "V_AV1" => ("av1".to_string(), Some(Codec::Av1), GBRA_CODEC_UNKNOWN, false),
        "V_VP9" => ("vp9".to_string(), None, GBRA_CODEC_UNKNOWN, false),
        "V_VP8" => ("vp8".to_string(), None, GBRA_CODEC_UNKNOWN, false),
        "V_MPEG2" => ("mpeg2video".to_string(), None, GBRA_CODEC_UNKNOWN, false),
        // Audio
        s if s == "A_AAC" || s.starts_with("A_AAC/") => {
            ("aac".to_string(), Some(Codec::Aac), GBRA_CODEC_UNKNOWN, false)
        }
        "A_AC3" | "A_AC3/BSID9" | "A_AC3/BSID10" => {
            ("ac3".to_string(), Some(Codec::Ac3), GBRA_CODEC_AC3, false)
        }
        "A_EAC3" => ("eac3".to_string(), Some(Codec::Eac3), GBRA_CODEC_EAC3, false),
        "A_OPUS" => ("opus".to_string(), Some(Codec::Opus), GBRA_CODEC_UNKNOWN, false),
        "A_FLAC" => ("flac".to_string(), Some(Codec::Flac), GBRA_CODEC_FLAC, false),
        "A_TRUEHD" => ("truehd".to_string(), None, GBRA_CODEC_TRUEHD, false),
        "A_MLP" => ("mlp".to_string(), None, GBRA_CODEC_MLP, false),
        s if s == "A_DTS" || s.starts_with("A_DTS/") => {
            ("dts".to_string(), None, GBRA_CODEC_DTS, false)
        }
        "A_MPEG/L3" => ("mp3".to_string(), None, GBRA_CODEC_UNKNOWN, false),
        "A_VORBIS" => ("vorbis".to_string(), None, GBRA_CODEC_UNKNOWN, false),
        s if s.starts_with("A_PCM/") => ("pcm".to_string(), None, GBRA_CODEC_UNKNOWN, false),
        // Subtitles
        "S_TEXT/UTF8" => ("subrip".to_string(), None, GBRA_CODEC_UNKNOWN, true),
        "S_TEXT/ASS" | "S_TEXT/SSA" => ("ass".to_string(), None, GBRA_CODEC_UNKNOWN, true),
        "S_TEXT/WEBVTT" => ("webvtt".to_string(), None, GBRA_CODEC_UNKNOWN, true),
        "S_HDMV/PGS" => ("pgs".to_string(), None, GBRA_CODEC_UNKNOWN, false),
        "S_VOBSUB" => ("vobsub".to_string(), None, GBRA_CODEC_UNKNOWN, false),
        other => {
            let norm = other.to_ascii_lowercase();
            let is_text = kind == MkvTrackKind::Subtitle && norm.starts_with("s_text/");
            (norm, None, GBRA_CODEC_UNKNOWN, is_text)
        }
    }
}

fn synthesize_mkv_aac_asc(codec_id: &str, sample_rate: u32, channels: u16) -> Option<Vec<u8>> {
    const RATES: [u32; 13] = [
        96_000, 88_200, 64_000, 48_000, 44_100, 32_000, 24_000, 22_050, 16_000, 12_000, 11_025,
        8_000, 7_350,
    ];
    let aot: u8 = if codec_id.contains("/MAIN") {
        1
    } else if codec_id.contains("/SSR") {
        3
    } else if codec_id.contains("/LTP") {
        4
    } else {
        2 // AAC-LC
    };
    let freq_idx = RATES.iter().position(|&r| r == sample_rate)? as u8;
    let chan_cfg: u8 = match channels {
        1..=6 => channels as u8,
        8 => 7,
        _ => return None,
    };
    let asc0 = (aot << 3) | (freq_idx >> 1);
    let asc1 = ((freq_idx & 0x01) << 7) | (chan_cfg << 3);
    Some(vec![asc0, asc1])
}

fn extract_flac_streaminfo_from_mkv(codec_private: &[u8]) -> Option<Vec<u8>> {
    if codec_private.len() == 34 {
        return Some(codec_private.to_vec());
    }
    if codec_private.len() >= 42 && &codec_private[0..4] == b"fLaC" && (codec_private[4] & 0x7F) == 0
    {
        let block_len = ((codec_private[5] as usize) << 16)
            | ((codec_private[6] as usize) << 8)
            | (codec_private[7] as usize);
        if block_len >= 34 && 8 + 34 <= codec_private.len() {
            return Some(codec_private[8..8 + 34].to_vec());
        }
    }
    None
}

fn parse_cues(body: &[u8], segment_data_offset: u64) -> Vec<MkvCue> {
    let mut cues = Vec::new();
    for cp in iter_ebml_children(body) {
        if cp.id != ID_CUE_POINT {
            continue;
        }
        let mut cue_time: Option<u64> = None;
        let mut positions: Vec<(u64, u64)> = Vec::new();
        for c in iter_ebml_children(cp.body) {
            match c.id {
                ID_CUE_TIME => cue_time = Some(parse_ebml_uint(c.body)),
                ID_CUE_TRACK_POSITIONS => {
                    let mut track = 0u64;
                    let mut cluster_pos: Option<u64> = None;
                    for pc in iter_ebml_children(c.body) {
                        match pc.id {
                            ID_CUE_TRACK => track = parse_ebml_uint(pc.body),
                            ID_CUE_CLUSTER_POSITION => cluster_pos = Some(parse_ebml_uint(pc.body)),
                            _ => {}
                        }
                    }
                    if track > 0 {
                        if let Some(rel) = cluster_pos {
                            positions.push((track, segment_data_offset.saturating_add(rel)));
                        }
                    }
                }
                _ => {}
            }
        }
        if let Some(t) = cue_time {
            for (track_number, cluster_file_offset) in positions {
                cues.push(MkvCue {
                    track_number,
                    time_ticks: t,
                    cluster_file_offset,
                });
            }
        }
    }
    cues
}

fn parse_chapters(body: &[u8], duration_ms: i64) -> Vec<ProbeChapterFact> {
    let mut chapters: Vec<ProbeChapterFact> = Vec::new();
    for ed in iter_ebml_children(body) {
        if ed.id != ID_EDITION_ENTRY {
            continue;
        }
        for atom in iter_ebml_children(ed.body) {
            if atom.id != ID_CHAPTER_ATOM {
                continue;
            }
            let mut start_ns: Option<u64> = None;
            let mut end_ns: Option<u64> = None;
            let mut title = String::new();
            for c in iter_ebml_children(atom.body) {
                match c.id {
                    ID_CHAPTER_TIME_START => start_ns = Some(parse_ebml_uint(c.body)),
                    ID_CHAPTER_TIME_END => end_ns = Some(parse_ebml_uint(c.body)),
                    ID_CHAPTER_DISPLAY if title.is_empty() => {
                        for dc in iter_ebml_children(c.body) {
                            if dc.id == ID_CHAP_STRING {
                                title = parse_ebml_str(dc.body).trim().to_string();
                                break;
                            }
                        }
                    }
                    _ => {}
                }
            }
            if let Some(st_ns) = start_ns {
                let start_ms = (st_ns / 1_000_000).min(i64::MAX as u64) as i64;
                let end_ms = end_ns
                    .map(|e| (e / 1_000_000).min(i64::MAX as u64) as i64)
                    .unwrap_or(0);
                chapters.push(ProbeChapterFact {
                    start_ms,
                    end_ms: if end_ms > start_ms { end_ms } else { start_ms },
                    title,
                });
            }
        }
        if !chapters.is_empty() {
            break; // Use first EditionEntry matching libavformat's default edition selection.
        }
    }
    // Fill missing ChapterTimeEnd values from the next chapter's start or container duration,
    // matching FFmpeg's matroska_parse_chapters behavior.
    for i in 0..chapters.len() {
        if chapters[i].end_ms <= chapters[i].start_ms {
            let next_ms = if i + 1 < chapters.len() {
                chapters[i + 1].start_ms
            } else if duration_ms > chapters[i].start_ms {
                duration_ms
            } else {
                chapters[i].start_ms
            };
            if next_ms > chapters[i].start_ms {
                chapters[i].end_ms = next_ms;
            }
        }
    }
    chapters
}

enum BlockGroupPeek {
    NotTarget,
    NeedsFullRead,
    SingleExtent {
        rel_tc: i64,
        is_keyframe: bool,
        duration: Option<u64>,
        payload_off: u64,
        payload_len: u32,
    },
}

/// Scans a `BlockGroup`'s child element headers without reading large video
/// payloads, returning a single `FileExtent` for non-laced target-track blocks
/// (leaving `reader` at `group_end`), `NotTarget` for other tracks (leaving
/// `reader` at `group_end`), or `NeedsFullRead` (restoring `reader` to
/// `group_start`) for laced or malformed groups.
fn peek_block_group_extent_meta<S: PreadSource + ?Sized>(
    reader: &mut BufferedPread<'_, S>,
    group_start: u64,
    group_end: u64,
    target_track_number: u64,
) -> io::Result<BlockGroupPeek> {
    reader.seek_to(group_start);
    let mut block_meta: Option<(i64, u64, u32)> = None;
    let mut duration: Option<u64> = None;
    let mut has_reference = false;

    while reader.pos() < group_end {
        let rem = (group_end - reader.pos()) as usize;
        let slice = reader.peek(rem.min(24))?;
        let Some((cid, id_len)) = read_element_id(slice) else {
            reader.seek_to(group_start);
            return Ok(BlockGroupPeek::NeedsFullRead);
        };
        let Some((Some(csz), sz_len)) = read_vint_size(&slice[id_len..]) else {
            reader.seek_to(group_start);
            return Ok(BlockGroupPeek::NeedsFullRead);
        };
        let hdr_len = (id_len + sz_len) as u64;
        let body_start = reader.pos().saturating_add(hdr_len);
        let body_end = body_start.saturating_add(csz);
        if body_end > group_end {
            reader.seek_to(group_start);
            return Ok(BlockGroupPeek::NeedsFullRead);
        }

        match cid {
            ID_BLOCK => {
                reader.seek_to(body_start);
                let blk_head = reader.peek((csz as usize).min(12))?;
                let Some((tn, tn_len)) = read_vint_uint(blk_head) else {
                    reader.seek_to(group_start);
                    return Ok(BlockGroupPeek::NeedsFullRead);
                };
                if tn != target_track_number {
                    reader.seek_to(group_end);
                    return Ok(BlockGroupPeek::NotTarget);
                }
                let blk_hdr = tn_len + 3;
                if blk_hdr > blk_head.len() || (blk_hdr as u64) > csz {
                    reader.seek_to(group_start);
                    return Ok(BlockGroupPeek::NeedsFullRead);
                }
                let lacing = (blk_head[tn_len + 2] >> 1) & 0x03;
                if lacing != 0 {
                    reader.seek_to(group_start);
                    return Ok(BlockGroupPeek::NeedsFullRead);
                }
                let rel_tc = i16::from_be_bytes([blk_head[tn_len], blk_head[tn_len + 1]]) as i64;
                let payload_off = body_start.saturating_add(blk_hdr as u64);
                let payload_len = (csz - blk_hdr as u64) as u32;
                block_meta = Some((rel_tc, payload_off, payload_len));
                reader.seek_to(body_end);
            }
            ID_BLOCK_DURATION if csz <= 8 => {
                reader.seek_to(body_start);
                let d_slice = reader.peek(csz as usize)?;
                if d_slice.len() < csz as usize {
                    reader.seek_to(group_start);
                    return Ok(BlockGroupPeek::NeedsFullRead);
                }
                duration = Some(parse_ebml_uint(&d_slice[..csz as usize]));
                reader.seek_to(body_end);
            }
            ID_REFERENCE_BLOCK => {
                has_reference = true;
                reader.seek_to(body_end);
            }
            _ => {
                reader.seek_to(body_end);
            }
        }
    }

    reader.seek_to(group_end);
    if let Some((rel_tc, payload_off, payload_len)) = block_meta {
        Ok(BlockGroupPeek::SingleExtent {
            rel_tc,
            is_keyframe: !has_reference,
            duration,
            payload_off,
            payload_len,
        })
    } else {
        Ok(BlockGroupPeek::NotTarget)
    }
}

struct ParsedBlockGroup<'a> {
    block: &'a [u8],
    duration: Option<u64>,
    is_keyframe: bool,
}

/// Peeks the `TrackNumber` VINT inside a `BlockGroup`'s `Block` (`0xA1`) child
/// without reading the block payload into memory. Always leaves `reader` positioned
/// at `group_start` so matching groups can be read intact while non-matching groups
/// can be skipped directly to `group_end`.
fn peek_block_group_track_number<S: PreadSource + ?Sized>(
    reader: &mut BufferedPread<'_, S>,
    group_start: u64,
    group_end: u64,
) -> io::Result<Option<u64>> {
    // Fast path: in nearly all Matroska files `ID_BLOCK` (0xA1) is the first child.
    let avail = (group_end.saturating_sub(group_start) as usize).min(24);
    if avail >= 3 {
        let head = reader.peek(avail)?;
        if let Some((cid, id_len)) = read_element_id(head) {
            if cid == ID_BLOCK {
                if let Some((Some(_bsz), sz_len)) = read_vint_size(&head[id_len..]) {
                    let tn_off = id_len + sz_len;
                    if tn_off < head.len() {
                        return Ok(read_vint_uint(&head[tn_off..]).map(|(tn, _)| tn));
                    }
                }
            }
        }
    }

    // General path: scan small sibling metadata element headers (e.g. BlockDuration
    // or ReferenceBlock) until `ID_BLOCK` is found without reading any payload.
    reader.seek_to(group_start);
    let mut found = None;
    while reader.pos() < group_end {
        let rem = (group_end - reader.pos()) as usize;
        let peek_len = rem.min(24);
        let slice = reader.peek(peek_len)?;
        let Some((cid, id_len)) = read_element_id(slice) else {
            break;
        };
        let Some((Some(csz), sz_len)) = read_vint_size(&slice[id_len..]) else {
            break;
        };
        let hdr_len = id_len + sz_len;
        if cid == ID_BLOCK {
            if hdr_len < slice.len() {
                found = read_vint_uint(&slice[hdr_len..]).map(|(tn, _)| tn);
            } else if csz > 0 {
                reader.skip(hdr_len as u64);
                let blk_head = reader.peek((csz as usize).min(12))?;
                found = read_vint_uint(blk_head).map(|(tn, _)| tn);
            }
            break;
        }
        let step = (hdr_len as u64).saturating_add(csz);
        if step == 0 {
            break;
        }
        reader.skip(step);
    }
    reader.seek_to(group_start);
    Ok(found)
}

fn parse_block_group(body: &[u8]) -> Option<ParsedBlockGroup<'_>> {
    let mut block: Option<&[u8]> = None;
    let mut duration: Option<u64> = None;
    let mut has_reference = false;
    for c in iter_ebml_children(body) {
        match c.id {
            ID_BLOCK => block = Some(c.body),
            ID_BLOCK_DURATION => duration = Some(parse_ebml_uint(c.body)),
            ID_REFERENCE_BLOCK => has_reference = true,
            _ => {}
        }
    }
    Some(ParsedBlockGroup {
        block: block?,
        duration,
        is_keyframe: !has_reference,
    })
}

/// Unpacks Matroska block lacing (`0` = none, `1` = Xiph, `2` = fixed-size, `3` = EBML)
/// into `(start, end)` byte ranges within `payload`.
pub fn unpack_laced_frames(
    payload: &[u8],
    lacing: u8,
    out: &mut Vec<(usize, usize)>,
) -> Option<()> {
    match lacing {
        0 => {
            out.push((0, payload.len()));
            Some(())
        }
        1 => {
            // Xiph lacing
            let count = (*payload.first()? as usize) + 1;
            let mut pos = 1usize;
            let mut sizes = Vec::with_capacity(count);
            for _ in 0..count - 1 {
                let mut sz = 0usize;
                loop {
                    let b = *payload.get(pos)?;
                    pos += 1;
                    sz = sz.checked_add(b as usize)?;
                    if b < 0xFF {
                        break;
                    }
                }
                sizes.push(sz);
            }
            let mut cur = pos;
            for sz in sizes {
                let end = cur.checked_add(sz)?;
                if end > payload.len() {
                    return None;
                }
                out.push((cur, end));
                cur = end;
            }
            if cur > payload.len() {
                return None;
            }
            out.push((cur, payload.len()));
            Some(())
        }
        2 => {
            // Fixed-size lacing
            let count = (*payload.first()? as usize) + 1;
            let data_len = payload.len().checked_sub(1)?;
            if data_len % count != 0 {
                return None;
            }
            let frame_len = data_len / count;
            let mut cur = 1usize;
            for _ in 0..count {
                out.push((cur, cur + frame_len));
                cur += frame_len;
            }
            Some(())
        }
        3 => {
            // EBML lacing
            let count = (*payload.first()? as usize) + 1;
            let mut pos = 1usize;
            let mut sizes = Vec::with_capacity(count);
            if count > 1 {
                let (first_sz, n) = read_vint_uint(payload.get(pos..)?)?;
                pos += n;
                let mut prev = first_sz as i64;
                sizes.push(usize::try_from(prev).ok()?);
                for _ in 1..count - 1 {
                    let (delta, dn) = read_vint_sint(payload.get(pos..)?)?;
                    pos += dn;
                    prev = prev.checked_add(delta)?;
                    if prev < 0 {
                        return None;
                    }
                    sizes.push(usize::try_from(prev).ok()?);
                }
            }
            let mut cur = pos;
            for sz in sizes {
                let end = cur.checked_add(sz)?;
                if end > payload.len() {
                    return None;
                }
                out.push((cur, end));
                cur = end;
            }
            if cur > payload.len() {
                return None;
            }
            out.push((cur, payload.len()));
            Some(())
        }
        _ => None,
    }
}

// ---------------------------------------------------------------------------
// Pure-Rust unit tests (synthetic EBML / Matroska fixtures)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs::OpenOptions;

    fn encode_id(id: u32) -> Vec<u8> {
        if id <= 0xFF {
            vec![id as u8]
        } else if id <= 0xFFFF {
            vec![(id >> 8) as u8, id as u8]
        } else if id <= 0xFF_FFFF {
            vec![(id >> 16) as u8, (id >> 8) as u8, id as u8]
        } else {
            id.to_be_bytes().to_vec()
        }
    }

    fn encode_vint_size(val: u64) -> Vec<u8> {
        if val < 0x7F {
            vec![0x80 | (val as u8)]
        } else if val < 0x3FFF {
            vec![0x40 | ((val >> 8) as u8), val as u8]
        } else if val < 0x1F_FFFF {
            vec![
                0x20 | ((val >> 16) as u8),
                (val >> 8) as u8,
                val as u8,
            ]
        } else {
            vec![
                0x10 | ((val >> 24) as u8),
                (val >> 16) as u8,
                (val >> 8) as u8,
                val as u8,
            ]
        }
    }

    fn ebml_elem(id: u32, body: &[u8]) -> Vec<u8> {
        let mut out = encode_id(id);
        out.extend_from_slice(&encode_vint_size(body.len() as u64));
        out.extend_from_slice(body);
        out
    }

    fn ebml_uint(id: u32, val: u64) -> Vec<u8> {
        let bytes = val.to_be_bytes();
        let first_nz = bytes.iter().position(|&b| b != 0).unwrap_or(7);
        ebml_elem(id, &bytes[first_nz..])
    }

    fn ebml_f64(id: u32, val: f64) -> Vec<u8> {
        ebml_elem(id, &val.to_be_bytes())
    }

    fn sample_avcc() -> Vec<u8> {
        let sps: &[u8] = &[0x67, 0x64, 0x00, 0x1F, 0xAC, 0xD9, 0x40];
        let pps: &[u8] = &[0x68, 0xEE, 0x3C, 0xB0];
        let mut v = vec![1, 0x64, 0x00, 0x1F, 0xFF, 0xE1];
        v.extend_from_slice(&(sps.len() as u16).to_be_bytes());
        v.extend_from_slice(sps);
        v.push(1);
        v.extend_from_slice(&(pps.len() as u16).to_be_bytes());
        v.extend_from_slice(pps);
        v
    }

    fn make_simple_block(track_num: u8, rel_tc: i16, flags: u8, payload: &[u8]) -> Vec<u8> {
        let mut b = Vec::with_capacity(4 + payload.len());
        b.push(0x80 | track_num);
        b.extend_from_slice(&rel_tc.to_be_bytes());
        b.push(flags);
        b.extend_from_slice(payload);
        ebml_elem(ID_SIMPLE_BLOCK, &b)
    }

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

    /// Builds a valid synthetic MKV with:
    /// - SeekHead pointing to Info, Tracks, and Cues (placed at EOF after Clusters!)
    /// - Track 1 (stream 0): H.264 video with B-frame out-of-order PTS across 2 Clusters (0ms and 4000ms)
    /// - Track 2 (stream 1): AC-3 5.1 with Header Stripping (`ContentCompAlgo=3`, prefix `[0x0B, 0x77]`) and fixed-size lacing!
    /// - Track 3 (stream 2): PGS subtitle with zlib compression (`ContentCompAlgo=0`) to verify per-track encoding isolation!
    fn build_synthetic_mkv(include_cues: bool) -> Vec<u8> {
        let ebml_hdr = ebml_elem(ID_EBML, &ebml_elem(ID_DOC_TYPE, b"matroska"));

        let mut info_b = Vec::new();
        info_b.extend_from_slice(&ebml_uint(ID_TIMECODE_SCALE, 1_000_000));
        info_b.extend_from_slice(&ebml_f64(ID_DURATION, 8000.0));
        let info = ebml_elem(ID_INFO, &info_b);

        // Track 1: H.264 video
        let mut vid_e = Vec::new();
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_WIDTH, 1280));
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_HEIGHT, 720));
        let mut t1_b = Vec::new();
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_DEFAULT_DURATION, 1_000_000_000));
        t1_b.extend_from_slice(&ebml_elem(ID_LANGUAGE, b"eng"));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"V_MPEG4/ISO/AVC"));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_PRIVATE, &sample_avcc()));
        t1_b.extend_from_slice(&ebml_elem(ID_VIDEO, &vid_e));
        let t1 = ebml_elem(ID_TRACK_ENTRY, &t1_b);

        // Track 2: AC-3 audio with Header Stripping (prefix 0x0B 0x77)
        let mut aud_e = Vec::new();
        aud_e.extend_from_slice(&ebml_f64(ID_SAMPLING_FREQ, 48_000.0));
        aud_e.extend_from_slice(&ebml_uint(ID_CHANNELS, 6));
        let mut comp_b = Vec::new();
        comp_b.extend_from_slice(&ebml_uint(ID_CONTENT_COMP_ALGO, 3));
        comp_b.extend_from_slice(&ebml_elem(ID_CONTENT_COMP_SETTINGS, &[0x0B, 0x77]));
        let mut enc_b = Vec::new();
        enc_b.extend_from_slice(&ebml_uint(ID_CONTENT_ENCODING_SCOPE, 1));
        enc_b.extend_from_slice(&ebml_uint(ID_CONTENT_ENCODING_TYPE, 0));
        enc_b.extend_from_slice(&ebml_elem(ID_CONTENT_COMPRESSION, &comp_b));
        let content_encs = ebml_elem(ID_CONTENT_ENCODINGS, &ebml_elem(ID_CONTENT_ENCODING, &enc_b));

        let mut t2_b = Vec::new();
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 2));
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 2));
        t2_b.extend_from_slice(&ebml_uint(ID_DEFAULT_DURATION, 1_000_000_000));
        t2_b.extend_from_slice(&ebml_elem(ID_LANGUAGE, b"jpn"));
        t2_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"A_AC3"));
        t2_b.extend_from_slice(&ebml_elem(ID_AUDIO, &aud_e));
        t2_b.extend_from_slice(&content_encs);
        let t2 = ebml_elem(ID_TRACK_ENTRY, &t2_b);

        // Track 3: zlib-compressed PGS subtitle (must NOT block video/audio remux!)
        let mut pgs_comp = ebml_uint(ID_CONTENT_COMP_ALGO, 0);
        let pgs_enc = ebml_elem(
            ID_CONTENT_ENCODINGS,
            &ebml_elem(
                ID_CONTENT_ENCODING,
                &ebml_elem(ID_CONTENT_COMPRESSION, &pgs_comp),
            ),
        );
        pgs_comp.clear();
        let mut t3_b = Vec::new();
        t3_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 3));
        t3_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 17));
        t3_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"S_HDMV/PGS"));
        t3_b.extend_from_slice(&pgs_enc);
        let t3 = ebml_elem(ID_TRACK_ENTRY, &t3_b);

        let mut tracks_b = Vec::new();
        tracks_b.extend_from_slice(&t1);
        tracks_b.extend_from_slice(&t2);
        tracks_b.extend_from_slice(&t3);
        let tracks = ebml_elem(ID_TRACKS, &tracks_b);

        // Cluster 0 (t=0): B-frame GOP I(0), P(2000), B(1000), P(3000) + fixed-laced 4 AC-3 frames
        let mut c0_b = Vec::new();
        c0_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 0));
        c0_b.extend_from_slice(&make_simple_block(1, 0, 0x80, &[0, 0, 0, 4, 0x65, 1, 2, 3]));
        c0_b.extend_from_slice(&make_simple_block(1, 2000, 0x00, &[0, 0, 0, 4, 0x41, 4, 5, 6]));
        c0_b.extend_from_slice(&make_simple_block(1, 1000, 0x00, &[0, 0, 0, 4, 0x41, 7, 8, 9]));
        c0_b.extend_from_slice(&make_simple_block(1, 3000, 0x00, &[0, 0, 0, 4, 0x41, 10, 11, 12]));
        // Fixed-size lacing (flags = 0x84: keyframe + fixed lace): 4 frames of 4 stripped bytes each
        let mut ac3_laced0 = vec![3u8]; // 4 frames
        for i in 0..4u8 {
            ac3_laced0.extend_from_slice(&[0x10, 0x20, 0x30, i]);
        }
        c0_b.extend_from_slice(&make_simple_block(2, 0, 0x84, &ac3_laced0));
        let cluster0 = ebml_elem(ID_CLUSTER, &c0_b);

        // Cluster 1 (t=4000): I(4000), P(5000), P(6000), P(7000) + 4 AC-3 frames
        let mut c1_b = Vec::new();
        c1_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 4000));
        c1_b.extend_from_slice(&make_simple_block(1, 0, 0x80, &[0, 0, 0, 4, 0x65, 21, 22, 23]));
        c1_b.extend_from_slice(&make_simple_block(1, 1000, 0x00, &[0, 0, 0, 4, 0x41, 24, 25, 26]));
        c1_b.extend_from_slice(&make_simple_block(1, 2000, 0x00, &[0, 0, 0, 4, 0x41, 27, 28, 29]));
        c1_b.extend_from_slice(&make_simple_block(1, 3000, 0x00, &[0, 0, 0, 4, 0x41, 30, 31, 32]));
        let mut ac3_laced1 = vec![3u8];
        for i in 4..8u8 {
            ac3_laced1.extend_from_slice(&[0x10, 0x20, 0x30, i]);
        }
        c1_b.extend_from_slice(&make_simple_block(2, 0, 0x84, &ac3_laced1));
        let cluster1 = ebml_elem(ID_CLUSTER, &c1_b);

        // Build SeekHead (fixed-size Void padding makes offset calculation trivial).
        let placeholder_sh_len = 64usize;
        let info_rel = placeholder_sh_len as u64;
        let tracks_rel = info_rel + info.len() as u64;
        let c0_rel = tracks_rel + tracks.len() as u64;
        let c1_rel = c0_rel + cluster0.len() as u64;
        let cues_rel = c1_rel + cluster1.len() as u64;

        let mk_seek = |id: u32, pos: u64| -> Vec<u8> {
            let mut sb = Vec::new();
            sb.extend_from_slice(&ebml_elem(ID_SEEK_ID, &encode_id(id)));
            sb.extend_from_slice(&ebml_uint(ID_SEEK_POSITION, pos));
            ebml_elem(ID_SEEK, &sb)
        };
        let mut sh_b = Vec::new();
        sh_b.extend_from_slice(&mk_seek(ID_INFO, info_rel));
        sh_b.extend_from_slice(&mk_seek(ID_TRACKS, tracks_rel));
        if include_cues {
            sh_b.extend_from_slice(&mk_seek(ID_CUES, cues_rel));
        }
        let mut sh = ebml_elem(ID_SEEK_HEAD, &sh_b);
        assert!(sh.len() <= placeholder_sh_len);
        let pad = placeholder_sh_len - sh.len();
        if pad >= 2 {
            let void_body = vec![0u8; pad - 2];
            sh.extend_from_slice(&ebml_elem(0xEC, &void_body));
        }
        assert_eq!(sh.len(), placeholder_sh_len);

        let mk_cue_point = |time: u64, track: u64, cluster_pos: u64| -> Vec<u8> {
            let mut tp = Vec::new();
            tp.extend_from_slice(&ebml_uint(ID_CUE_TRACK, track));
            tp.extend_from_slice(&ebml_uint(ID_CUE_CLUSTER_POSITION, cluster_pos));
            let mut cp = Vec::new();
            cp.extend_from_slice(&ebml_uint(ID_CUE_TIME, time));
            cp.extend_from_slice(&ebml_elem(ID_CUE_TRACK_POSITIONS, &tp));
            ebml_elem(ID_CUE_POINT, &cp)
        };
        let mut cues_b = Vec::new();
        cues_b.extend_from_slice(&mk_cue_point(0, 1, c0_rel));
        cues_b.extend_from_slice(&mk_cue_point(4000, 1, c1_rel));
        let cues = ebml_elem(ID_CUES, &cues_b);

        let mut seg_body = Vec::new();
        seg_body.extend_from_slice(&sh);
        seg_body.extend_from_slice(&info);
        seg_body.extend_from_slice(&tracks);
        seg_body.extend_from_slice(&cluster0);
        seg_body.extend_from_slice(&cluster1);
        if include_cues {
            seg_body.extend_from_slice(&cues);
        }

        let mut file_bytes = Vec::new();
        file_bytes.extend_from_slice(&ebml_hdr);
        file_bytes.extend_from_slice(&ebml_elem(ID_SEGMENT, &seg_body));
        file_bytes
    }

    fn write_tmp_file(tag: &str, bytes: &[u8]) -> File {
        let p = std::env::temp_dir().join(format!(
            "goby-mkv-demux-{}-{}.mkv",
            tag,
            std::process::id()
        ));
        std::fs::write(&p, bytes).unwrap();
        let f = OpenOptions::new().read(true).open(&p).unwrap();
        let _ = std::fs::remove_file(&p);
        f
    }

    #[test]
    fn ebml_vint_and_lacing_decoders_cover_xiph_fixed_and_ebml() {
        assert_eq!(read_element_id(&[0x1A, 0x45, 0xDF, 0xA3]), Some((ID_EBML, 4)));
        assert_eq!(read_element_id(&[0xA3]), Some((ID_SIMPLE_BLOCK, 1)));
        assert_eq!(read_vint_size(&[0xFF]), Some((None, 1))); // unknown size
        assert_eq!(read_vint_size(&[0x85]), Some((Some(5), 1)));

        // Xiph lacing: 3 frames of sizes [3, 2, 4]
        let xiph = [2u8, 3, 2, 1, 2, 3, 4, 5, 6, 7, 8, 9];
        let mut ranges = Vec::new();
        unpack_laced_frames(&xiph, 1, &mut ranges).unwrap();
        assert_eq!(ranges, vec![(3, 6), (6, 8), (8, 12)]);

        // Fixed lacing: 3 frames of size 2
        let fixed = [2u8, 10, 11, 20, 21, 30, 31];
        ranges.clear();
        unpack_laced_frames(&fixed, 2, &mut ranges).unwrap();
        assert_eq!(ranges, vec![(1, 3), (3, 5), (5, 7)]);

        // EBML lacing: 3 frames of sizes [4, 2 (delta -2 -> 63-2=61=0xBD), 3]
        let ebml = [2u8, 0x84, 0xBD, 1, 2, 3, 4, 5, 6, 7, 8, 9];
        ranges.clear();
        unpack_laced_frames(&ebml, 3, &mut ranges).unwrap();
        assert_eq!(ranges, vec![(3, 7), (7, 9), (9, 12)]);
    }

    #[test]
    fn synthesize_mkv_video_dts_handles_bframes_and_preserves_pts() {
        let seg0_pts = [0i64, 120, 40, 80];
        let (dts0, delay0) = synthesize_mkv_video_dts(&seg0_pts);
        assert_eq!(delay0, 40);
        assert_eq!(dts0, vec![0, 40, 80, 120]);
        for (&d, &p) in dts0.iter().zip(seg0_pts.iter()) {
            assert!(d <= p + delay0, "DTS ({}) must be <= media PTS ({})", d, p + delay0);
        }

        // Segment 1+ produces continuous DTS with identical reorder delay invariant.
        let seg1_pts = [4000i64, 4120, 4040, 4080];
        let (dts1, delay1) = synthesize_mkv_video_dts(&seg1_pts);
        assert_eq!(delay1, 40);
        assert_eq!(dts1, vec![4000, 4040, 4080, 4120]);
        for (&d, &p) in dts1.iter().zip(seg1_pts.iter()) {
            assert!(d <= p + delay1, "DTS ({}) must be <= media PTS ({})", d, p + delay1);
        }

        // Monotonic IPPP stream requires zero reorder delay.
        let mono_pts = [0i64, 40, 80, 120];
        let (dts_m, delay_m) = synthesize_mkv_video_dts(&mono_pts);
        assert_eq!(delay_m, 0);
        assert_eq!(dts_m, vec![0, 40, 80, 120]);
    }

    #[test]
    fn infer_audio_frame_duration_parses_truehd_dts_flac_and_eac3_headers() {
        let mk_track = |cid: u8, sr: u32, cfg: Vec<u8>| MkvTrack {
            stream_index: 1,
            track_number: 2,
            kind: MkvTrackKind::Audio,
            codec_id: String::new(),
            codec_name: String::new(),
            cmaf_codec: None,
            raw_audio_codec_id: cid,
            is_text_subtitle: false,
            default_duration_ns: 0,
            codec_delay_ns: 0,
            seek_pre_roll_ns: 0,
            language: String::new(),
            title: String::new(),
            is_default: false,
            is_forced: false,
            width: 0,
            height: 0,
            bit_depth: 0,
            flag_interlaced: 0,
            pixel_aspect: None,
            color_info: None,
            mastering_display: None,
            content_light_level: None,
            sample_entry_type: None,
            dv_profile: 0,
            dv_bl_compat_id: 0,
            dv_el_present: false,
            dv_config_box_type: None,
            dv_config: None,
            sample_rate: sr,
            channels: 6,
            sample_size: 16,
            codec_config: Vec::new(),
            raw_audio_config: cfg,
            content_encoding: MkvContentEncoding::None,
        };

        // TrueHD 48 kHz major sync (ratebits=0 -> 40 samples) & 96 kHz (ratebits=1 -> 80 samples)
        let thd48 = mk_track(GBRA_CODEC_TRUEHD, 48_000, Vec::new());
        let thd_major_48 = [0, 0, 0, 0, 0xF8, 0x72, 0x6F, 0xBA, 0x00];
        assert_eq!(infer_audio_frame_duration(&thd48, &thd_major_48, 48_000), 40);
        let thd96 = mk_track(GBRA_CODEC_TRUEHD, 96_000, Vec::new());
        let thd_major_96 = [0, 0, 0, 0, 0xF8, 0x72, 0x6F, 0xBA, 0x10];
        assert_eq!(infer_audio_frame_duration(&thd96, &thd_major_96, 96_000), 80);

        // DTS core sync: nblks = 15 (0b0001111 -> data[4] bit0=0, data[5]=15<<2=0x3C) -> 512 samples
        let dts = mk_track(GBRA_CODEC_DTS, 48_000, Vec::new());
        let dts_hdr = [0x7F, 0xFE, 0x80, 0x01, 0xFC, 0x3C];
        assert_eq!(infer_audio_frame_duration(&dts, &dts_hdr, 48_000), 512);

        // FLAC frame header: bs_code=0x0C (12 -> 256 << 4 = 4096 samples)
        let flac = mk_track(GBRA_CODEC_FLAC, 48_000, Vec::new());
        let flac_hdr = [0xFF, 0xF8, 0xC9, 0x18];
        assert_eq!(infer_audio_frame_duration(&flac, &flac_hdr, 48_000), 4096);

        // E-AC-3: fscod=0 (48kHz), numblkscod=1 (2 blocks = 512 samples), bsid=16 (0x80)
        let eac3 = mk_track(GBRA_CODEC_EAC3, 48_000, Vec::new());
        let eac3_hdr = [0x0B, 0x77, 0x00, 0x00, 0x10, 0x80];
        assert_eq!(infer_audio_frame_duration(&eac3, &eac3_hdr, 48_000), 512);
    }

    #[test]
    fn mkv_parse_index_init_segment_and_header_stripped_laced_gbra() {
        let bytes = build_synthetic_mkv(true);
        assert!(looks_like_ebml(&bytes));
        let file = write_tmp_file("e2e", &bytes);
        let mkv = ParsedMkv::parse(&file, bytes.len() as u64).expect("parse synthetic mkv");
        assert_eq!(mkv.container, "mkv");
        assert_eq!(mkv.duration_ms, 8_000);
        assert_eq!(mkv.tracks.len(), 3);
        assert_eq!(mkv.tracks[2].content_encoding, MkvContentEncoding::Unsupported);

        // 1. build_index
        let idx = mkv
            .build_index(
                &file,
                &BuildIndexSpec {
                    grid_ms: 4_000,
                    ..Default::default()
                },
            )
            .expect("build_index");
        assert_eq!(idx.container, "mkv");
        assert_eq!(idx.video_stream_index, 0);
        let vt = idx.video_track.as_ref().unwrap();
        assert_eq!(vt.codec, "h264");
        assert_eq!(vt.timescale, 1_000);
        assert_eq!(idx.audio_tracks.len(), 1);
        assert_eq!(idx.audio_tracks[0].codec, "ac3");
        assert_eq!(idx.audio_tracks[0].channels, 6);
        assert_eq!(idx.subtitle_tracks.len(), 1);
        assert_eq!(idx.keyframes.len(), 2);
        assert_eq!(idx.keyframes[0].time_ms, 0);
        assert_eq!(idx.keyframes[1].time_ms, 4_000);
        assert_eq!(idx.segments.len(), 2);
        assert_eq!(
            mkv.seek_cluster_offset(&file, 1, 4_000),
            idx.keyframes[1].offset as u64,
            "seek_cluster_offset(4000ms) must jump directly to Cluster 1"
        );
        assert!(mkv.seek_cluster_offset(&file, 1, 4_000) > mkv.first_cluster_offset);

        // 2. remux_init (video)
        let (init_bytes, init_meta) = mkv
            .remux_init(
                &file,
                &RemuxInitSpec {
                    stream_index: 0,
                    track_id: 1,
                    ..Default::default()
                },
            )
            .ok()
            .expect("remux_init video");
        assert!(find_box(&init_bytes, b"ftyp").is_some());
        assert!(find_box(&init_bytes, b"moov").is_some());
        assert_eq!(init_meta.timescale, 1_000);

        // 3. remux_segment (video seg 0: B-frame GOP 0..4000ms -> 4 samples)
        let cancel = Arc::new(CancelState::new());
        let mut seg_out = Vec::new();
        let seg_meta = mkv
            .remux_segment(
                &file,
                &RemuxSegmentSpec {
                    stream_index: 0,
                    track_id: 1,
                    start_ms: 0,
                    end_ms: 4_000,
                    sequence_number: 1,
                    ..Default::default()
                },
                &mut seg_out,
                0,
                &cancel,
            )
            .ok()
            .expect("remux_segment video");
        assert_eq!(seg_meta.sample_count, 4);
        assert_eq!(seg_meta.base_decode_time, 0);
        assert_eq!(seg_meta.duration_ticks, 4_000);
        assert!(find_box(&seg_out, b"styp").is_some());
        assert!(find_box(&seg_out, b"moof").is_some());
        assert!(find_box(&seg_out, b"mdat").is_some());

        // 3b. remux_segment (video seg 1: 4000..8000ms must stay continuous with seg 0)
        let mut seg1_out = Vec::new();
        let seg1_meta = mkv
            .remux_segment(
                &file,
                &RemuxSegmentSpec {
                    stream_index: 0,
                    track_id: 1,
                    start_ms: 4_000,
                    end_ms: 8_000,
                    is_last_segment: true,
                    sequence_number: 2,
                    ..Default::default()
                },
                &mut seg1_out,
                0,
                &cancel,
            )
            .ok()
            .expect("remux_segment video seg 1");
        assert_eq!(seg1_meta.sample_count, 4);
        assert_eq!(
            seg_meta.base_decode_time + seg_meta.duration_ticks,
            seg1_meta.base_decode_time
        );

        // 4. remux_raw_audio (AC-3 with fixed lacing + Header Stripping `[0x0B, 0x77]`!)
        let mut gbra_out = Vec::new();
        let gbra_meta = mkv
            .remux_raw_audio(
                &file,
                &RemuxRawAudioSpec {
                    stream_index: 1,
                    start_ms: 4_000,
                    end_ms: 8_000,
                    is_last_segment: true,
                    ..Default::default()
                },
                &mut gbra_out,
                0,
                &cancel,
            )
            .ok()
            .expect("remux_raw_audio");
        assert_eq!(gbra_meta.codec_id, GBRA_CODEC_AC3);
        assert_eq!(gbra_meta.packet_count, 4);
        assert_eq!(gbra_meta.base_decode_time, 4 * 48_000);
        // Verify first packet inside GBRA has restored stripped header `[0x0B, 0x77]`!
        let pkt0_len = u32::from_be_bytes(gbra_out[36..40].try_into().unwrap()) as usize;
        assert_eq!(pkt0_len, 6);
        assert_eq!(&gbra_out[40..46], &[0x0B, 0x77, 0x10, 0x20, 0x30, 4]);
    }

    #[test]
    fn mkv_without_cues_returns_unsupported_for_ffmpeg_fallback() {
        let bytes = build_synthetic_mkv(false);
        let file = write_tmp_file("nocues", &bytes);
        assert!(matches!(
            ParsedMkv::parse(&file, bytes.len() as u64),
            Err(MkvError::Unsupported(_))
        ));
    }

    #[test]
    fn mkv_block_group_track_number_peek_skips_non_matching_tracks_and_reads_matching() {
        // Build two BlockGroup bodies:
        // 1. Track 1 (large 64 KiB video frame) with Block first.
        // 2. Track 2 (small audio frame) with BlockDuration preceding Block.
        let make_block_body = |track_num: u8, rel_tc: i16, flags: u8, payload: &[u8]| -> Vec<u8> {
            let mut b = Vec::with_capacity(4 + payload.len());
            b.push(0x80 | track_num);
            b.extend_from_slice(&rel_tc.to_be_bytes());
            b.push(flags);
            b.extend_from_slice(payload);
            ebml_elem(ID_BLOCK, &b)
        };

        let big_video_payload = vec![0xABu8; 65_536];
        let mut bg1_body = Vec::new();
        bg1_body.extend_from_slice(&make_block_body(1, 0, 0x00, &big_video_payload));
        bg1_body.extend_from_slice(&ebml_uint(ID_BLOCK_DURATION, 40));

        let audio_payload = [0x11u8, 0x22, 0x33, 0x44];
        let mut bg2_body = Vec::new();
        bg2_body.extend_from_slice(&ebml_uint(ID_BLOCK_DURATION, 32));
        bg2_body.extend_from_slice(&make_block_body(2, 0, 0x00, &audio_payload));

        // Direct unit check on `peek_block_group_track_number` for both orderings.
        let mut concat = Vec::new();
        let bg1_start = 0u64;
        concat.extend_from_slice(&bg1_body);
        let bg1_end = concat.len() as u64;
        let bg2_start = bg1_end;
        concat.extend_from_slice(&bg2_body);
        let bg2_end = concat.len() as u64;

        let peek_file = write_tmp_file("bg-peek", &concat);
        let mut reader = BufferedPread::new(&peek_file, concat.len() as u64, bg1_start, 4096);
        assert_eq!(
            peek_block_group_track_number(&mut reader, bg1_start, bg1_end).unwrap(),
            Some(1),
            "Block-first BlockGroup must peek TrackNumber=1"
        );
        assert_eq!(reader.pos(), bg1_start, "peek must leave cursor at group_start");

        reader.seek_to(bg2_start);
        assert_eq!(
            peek_block_group_track_number(&mut reader, bg2_start, bg2_end).unwrap(),
            Some(2),
            "BlockDuration-before-Block BlockGroup must peek TrackNumber=2"
        );
        assert_eq!(reader.pos(), bg2_start, "peek must restore cursor to group_start");

        // End-to-end Cluster scan with a Track 1 BlockGroup (non-matching) + Track 2 BlockGroup (matching).
        let ebml_hdr = ebml_elem(ID_EBML, &ebml_elem(ID_DOC_TYPE, b"matroska"));
        let mut info_b = Vec::new();
        info_b.extend_from_slice(&ebml_uint(ID_TIMECODE_SCALE, 1_000_000));
        info_b.extend_from_slice(&ebml_f64(ID_DURATION, 4000.0));
        let info = ebml_elem(ID_INFO, &info_b);

        let mut vid_e = Vec::new();
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_WIDTH, 1280));
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_HEIGHT, 720));
        let mut t1_b = Vec::new();
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 1));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"V_MPEG4/ISO/AVC"));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_PRIVATE, &sample_avcc()));
        t1_b.extend_from_slice(&ebml_elem(ID_VIDEO, &vid_e));
        let t1 = ebml_elem(ID_TRACK_ENTRY, &t1_b);

        let mut aud_e = Vec::new();
        aud_e.extend_from_slice(&ebml_f64(ID_SAMPLING_FREQ, 48000.0));
        aud_e.extend_from_slice(&ebml_uint(ID_CHANNELS, 2));
        let mut t2_b = Vec::new();
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 2));
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 2));
        t2_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"A_AAC"));
        t2_b.extend_from_slice(&ebml_elem(ID_CODEC_PRIVATE, &[0x11, 0x90]));
        t2_b.extend_from_slice(&ebml_elem(ID_AUDIO, &aud_e));
        let t2 = ebml_elem(ID_TRACK_ENTRY, &t2_b);

        let mut tracks_b = Vec::new();
        tracks_b.extend_from_slice(&t1);
        tracks_b.extend_from_slice(&t2);
        let tracks = ebml_elem(ID_TRACKS, &tracks_b);

        let mut c0_b = Vec::new();
        c0_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 0));
        c0_b.extend_from_slice(&ebml_elem(ID_BLOCK_GROUP, &bg1_body));
        c0_b.extend_from_slice(&ebml_elem(ID_BLOCK_GROUP, &bg2_body));
        let c0 = ebml_elem(ID_CLUSTER, &c0_b);

        let placeholder_sh_len = 64usize;
        let info_rel = placeholder_sh_len as u64;
        let tracks_rel = info_rel + info.len() as u64;
        let c0_rel = tracks_rel + tracks.len() as u64;
        let cues_rel = c0_rel + c0.len() as u64;

        let mk_seek = |id: u32, pos: u64| -> Vec<u8> {
            let mut sb = Vec::new();
            sb.extend_from_slice(&ebml_elem(ID_SEEK_ID, &encode_id(id)));
            sb.extend_from_slice(&ebml_uint(ID_SEEK_POSITION, pos));
            ebml_elem(ID_SEEK, &sb)
        };
        let mut sh_b = Vec::new();
        sh_b.extend_from_slice(&mk_seek(ID_INFO, info_rel));
        sh_b.extend_from_slice(&mk_seek(ID_TRACKS, tracks_rel));
        sh_b.extend_from_slice(&mk_seek(ID_CUES, cues_rel));
        let mut sh = ebml_elem(ID_SEEK_HEAD, &sh_b);
        assert!(sh.len() <= placeholder_sh_len);
        let pad = placeholder_sh_len - sh.len();
        if pad >= 2 {
            let void_body = vec![0u8; pad - 2];
            sh.extend_from_slice(&ebml_elem(0xEC, &void_body));
        }
        assert_eq!(sh.len(), placeholder_sh_len);

        let mut cp0 = Vec::new();
        cp0.extend_from_slice(&ebml_uint(ID_CUE_TRACK, 1));
        cp0.extend_from_slice(&ebml_uint(ID_CUE_CLUSTER_POSITION, c0_rel));
        let mut pt0 = Vec::new();
        pt0.extend_from_slice(&ebml_uint(ID_CUE_TIME, 0));
        pt0.extend_from_slice(&ebml_elem(ID_CUE_TRACK_POSITIONS, &cp0));
        let cues = ebml_elem(ID_CUES, &ebml_elem(ID_CUE_POINT, &pt0));

        let mut seg_body = Vec::new();
        seg_body.extend_from_slice(&sh);
        seg_body.extend_from_slice(&info);
        seg_body.extend_from_slice(&tracks);
        seg_body.extend_from_slice(&c0);
        seg_body.extend_from_slice(&cues);
        let mut full = ebml_hdr;
        full.extend_from_slice(&ebml_elem(ID_SEGMENT, &seg_body));

        let mkv_file = write_tmp_file("bg-scan", &full);
        let parsed = ParsedMkv::parse(&mkv_file, full.len() as u64).expect("parse bg mkv");
        let cancel = Arc::new(CancelState::new());
        let mut out = Vec::new();
        let meta = parsed
            .remux_segment(
                &mkv_file,
                &RemuxSegmentSpec {
                    stream_index: 1, // audio track 2
                    track_id: 1,
                    start_ms: 0,
                    end_ms: 4_000,
                    sequence_number: 1,
                    ..Default::default()
                },
                &mut out,
                0,
                &cancel,
            )
            .ok()
            .expect("remux audio from BlockGroup");
        assert_eq!(meta.sample_count, 1, "only matching Track 2 BlockGroup must be emitted");
        assert!(out.windows(4).any(|w| w == audio_payload));
    }

    #[test]
    fn mkv_closed_and_open_gop_emit_elst_with_non_negative_cts_and_non_overlapping_tfdt() {
        // Build an Open-GOP MKV where Cluster 0 ends at PTS 2000 (missing 3000) and
        // Cluster 1 starts with CRA keyframe I(4000) followed by leading B-frame B(3000)
        // and P(5000), P(6000).
        let ebml_hdr = ebml_elem(ID_EBML, &ebml_elem(ID_DOC_TYPE, b"matroska"));
        let mut info_b = Vec::new();
        info_b.extend_from_slice(&ebml_uint(ID_TIMECODE_SCALE, 1_000_000));
        info_b.extend_from_slice(&ebml_f64(ID_DURATION, 8000.0));
        let info = ebml_elem(ID_INFO, &info_b);

        let mut vid_e = Vec::new();
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_WIDTH, 1280));
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_HEIGHT, 720));
        let mut t1_b = Vec::new();
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_DEFAULT_DURATION, 1_000_000_000));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"V_MPEG4/ISO/AVC"));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_PRIVATE, &sample_avcc()));
        t1_b.extend_from_slice(&ebml_elem(ID_VIDEO, &vid_e));
        let tracks = ebml_elem(ID_TRACKS, &ebml_elem(ID_TRACK_ENTRY, &t1_b));

        // Cluster 0: I(0), P(2000), B(1000) -> 3 frames (B(3000) lives after I(4000)!)
        let mut c0_b = Vec::new();
        c0_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 0));
        c0_b.extend_from_slice(&make_simple_block(1, 0, 0x80, &[0, 0, 0, 4, 0x65, 1, 2, 3]));
        c0_b.extend_from_slice(&make_simple_block(1, 2000, 0x00, &[0, 0, 0, 4, 0x41, 4, 5, 6]));
        c0_b.extend_from_slice(&make_simple_block(1, 1000, 0x00, &[0, 0, 0, 4, 0x41, 7, 8, 9]));
        let c0 = ebml_elem(ID_CLUSTER, &c0_b);

        // Cluster 1 (Open-GOP): I(4000), B(3000) [leading!], P(6000), B(5000)
        let mut c1_b = Vec::new();
        c1_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 4000));
        c1_b.extend_from_slice(&make_simple_block(1, 0, 0x80, &[0, 0, 0, 4, 0x65, 10, 11, 12]));
        c1_b.extend_from_slice(&make_simple_block(1, -1000, 0x00, &[0, 0, 0, 4, 0x41, 13, 14, 15]));
        c1_b.extend_from_slice(&make_simple_block(1, 2000, 0x00, &[0, 0, 0, 4, 0x41, 16, 17, 18]));
        c1_b.extend_from_slice(&make_simple_block(1, 1000, 0x00, &[0, 0, 0, 4, 0x41, 19, 20, 21]));
        let c1 = ebml_elem(ID_CLUSTER, &c1_b);

        let placeholder_sh_len = 64usize;
        let info_rel = placeholder_sh_len as u64;
        let tracks_rel = info_rel + info.len() as u64;
        let c0_rel = tracks_rel + tracks.len() as u64;
        let c1_rel = c0_rel + c0.len() as u64;
        let cues_rel = c1_rel + c1.len() as u64;

        let mk_seek = |id: u32, pos: u64| -> Vec<u8> {
            let mut sb = Vec::new();
            sb.extend_from_slice(&ebml_elem(ID_SEEK_ID, &encode_id(id)));
            sb.extend_from_slice(&ebml_uint(ID_SEEK_POSITION, pos));
            ebml_elem(ID_SEEK, &sb)
        };
        let mut sh_b = Vec::new();
        sh_b.extend_from_slice(&mk_seek(ID_INFO, info_rel));
        sh_b.extend_from_slice(&mk_seek(ID_TRACKS, tracks_rel));
        sh_b.extend_from_slice(&mk_seek(ID_CUES, cues_rel));
        let mut sh = ebml_elem(ID_SEEK_HEAD, &sh_b);
        let pad = placeholder_sh_len - sh.len();
        if pad >= 2 {
            sh.extend_from_slice(&ebml_elem(0xEC, &vec![0u8; pad - 2]));
        }

        let mk_cue = |time: u64, pos: u64| -> Vec<u8> {
            let mut tp = Vec::new();
            tp.extend_from_slice(&ebml_uint(ID_CUE_TRACK, 1));
            tp.extend_from_slice(&ebml_uint(ID_CUE_CLUSTER_POSITION, pos));
            let mut cp = Vec::new();
            cp.extend_from_slice(&ebml_uint(ID_CUE_TIME, time));
            cp.extend_from_slice(&ebml_elem(ID_CUE_TRACK_POSITIONS, &tp));
            ebml_elem(ID_CUE_POINT, &cp)
        };
        let mut cues_b = Vec::new();
        cues_b.extend_from_slice(&mk_cue(0, c0_rel));
        cues_b.extend_from_slice(&mk_cue(4000, c1_rel));
        let cues = ebml_elem(ID_CUES, &cues_b);

        let mut seg_body = Vec::new();
        seg_body.extend_from_slice(&sh);
        seg_body.extend_from_slice(&info);
        seg_body.extend_from_slice(&tracks);
        seg_body.extend_from_slice(&c0);
        seg_body.extend_from_slice(&c1);
        seg_body.extend_from_slice(&cues);
        let mut full = ebml_hdr;
        full.extend_from_slice(&ebml_elem(ID_SEGMENT, &seg_body));

        let file = write_tmp_file("open-gop", &full);
        let mkv = ParsedMkv::parse(&file, full.len() as u64).expect("parse open-gop mkv");

        // Init segment must carry edts/elst with matching media_time_offset.
        let (init_bytes, _) = mkv
            .remux_init(
                &file,
                &RemuxInitSpec {
                    stream_index: 0,
                    track_id: 1,
                    ..Default::default()
                },
            )
            .ok()
            .expect("init");
        let moov = find_box(&init_bytes, b"moov").unwrap();
        let trak = find_box(&moov[8..], b"trak").unwrap();
        let edts = find_box(&trak[8..], b"edts").expect("mkv video moov must emit edts");
        let elst = find_box(&edts[8..], b"elst").expect("edts must emit elst");
        let media_time = i32::from_be_bytes([elst[20], elst[21], elst[22], elst[23]]) as i64;
        assert_eq!(media_time, 4_000);

        let cancel = Arc::new(CancelState::new());
        let mut seg0 = Vec::new();
        let m0 = mkv
            .remux_segment(
                &file,
                &RemuxSegmentSpec {
                    stream_index: 0,
                    track_id: 1,
                    start_ms: 0,
                    end_ms: 4_000,
                    sequence_number: 1,
                    ..Default::default()
                },
                &mut seg0,
                0,
                &cancel,
            )
            .ok()
            .expect("seg 0");
        let mut seg1 = Vec::new();
        let m1 = mkv
            .remux_segment(
                &file,
                &RemuxSegmentSpec {
                    stream_index: 0,
                    track_id: 1,
                    start_ms: 4_000,
                    end_ms: 8_000,
                    is_last_segment: true,
                    sequence_number: 2,
                    ..Default::default()
                },
                &mut seg1,
                0,
                &cancel,
            )
            .ok()
            .expect("seg 1");

        // Segment 0 ends at 3000ms (leading B-frame B(3000)'s DTS) == Segment 1 tfdt: zero overlap!
        assert_eq!(m0.base_decode_time, 0);
        assert_eq!(m0.duration_ticks, 3_000);
        assert_eq!(m1.base_decode_time, 3_000);
        assert_eq!(m0.base_decode_time + m0.duration_ticks, m1.base_decode_time);

        // Both segments must use trun v0 (all cts_offset >= 0 -> DTS <= PTS) and PTS[0] == 0 after elst.
        let moof0 = find_box(&seg0, b"moof").unwrap();
        let trun0 = find_box(&find_box(&moof0[8..], b"traf").unwrap()[8..], b"trun").unwrap();
        assert_eq!(trun0[8], 0, "seg 0 trun must be v0 (DTS <= PTS)");
        let cto0 = u32::from_be_bytes([trun0[32], trun0[33], trun0[34], trun0[35]]) as i64;
        assert_eq!((m0.base_decode_time as i64) + cto0 - media_time, 0);

        let moof1 = find_box(&seg1, b"moof").unwrap();
        let trun1 = find_box(&find_box(&moof1[8..], b"traf").unwrap()[8..], b"trun").unwrap();
        assert_eq!(trun1[8], 0, "seg 1 Open-GOP trun must be v0 (DTS <= PTS)");
    }

    #[test]
    fn mkv_display_width_u64_max_does_not_overflow() {
        let mut vid_e = Vec::new();
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_WIDTH, 1920));
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_HEIGHT, 1080));
        vid_e.extend_from_slice(&ebml_uint(ID_DISPLAY_WIDTH, u64::MAX));
        vid_e.extend_from_slice(&ebml_uint(ID_DISPLAY_HEIGHT, 1080));
        let mut t1_b = Vec::new();
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 1));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"V_MPEG4/ISO/AVC"));
        t1_b.extend_from_slice(&ebml_elem(ID_VIDEO, &vid_e));
        let track = parse_track_entry(&t1_b, 0);
        assert_eq!(track.width, 1920);
        assert_eq!(track.height, 1080);
        assert!(track.pixel_aspect.is_none());
    }

    #[test]
    fn mkv_audio_codec_delay_emits_exact_elst_zero_seg_overlap_and_exact_gbra_timestamps() {
        // Track 1 (stream 0): Opus 48 kHz stereo with 6.5 ms CodecDelay (312 ticks @ 48 kHz).
        // Track 2 (stream 1): AC-3 48 kHz 5.1 with 6.5 ms CodecDelay for GBRA timestamp precision.
        let ebml_hdr = ebml_elem(ID_EBML, &ebml_elem(ID_DOC_TYPE, b"matroska"));
        let mut info_b = Vec::new();
        info_b.extend_from_slice(&ebml_uint(ID_TIMECODE_SCALE, 1_000_000));
        info_b.extend_from_slice(&ebml_f64(ID_DURATION, 8000.0));
        let info = ebml_elem(ID_INFO, &info_b);

        // Minimal valid 19-byte OpusHead (v1, 2ch, pre_skip=312, rate=48000).
        let mut opus_head = Vec::with_capacity(19);
        opus_head.extend_from_slice(b"OpusHead");
        opus_head.push(1);
        opus_head.push(2);
        opus_head.extend_from_slice(&312u16.to_le_bytes());
        opus_head.extend_from_slice(&48_000u32.to_le_bytes());
        opus_head.extend_from_slice(&0i16.to_le_bytes());
        opus_head.push(0);

        let mut aud1_e = Vec::new();
        aud1_e.extend_from_slice(&ebml_f64(ID_SAMPLING_FREQ, 48_000.0));
        aud1_e.extend_from_slice(&ebml_uint(ID_CHANNELS, 2));
        let mut t1_b = Vec::new();
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 2));
        t1_b.extend_from_slice(&ebml_uint(ID_DEFAULT_DURATION, 1_000_000_000));
        t1_b.extend_from_slice(&ebml_uint(ID_CODEC_DELAY, 6_500_000));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"A_OPUS"));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_PRIVATE, &opus_head));
        t1_b.extend_from_slice(&ebml_elem(ID_AUDIO, &aud1_e));
        let t1 = ebml_elem(ID_TRACK_ENTRY, &t1_b);

        let mut aud2_e = Vec::new();
        aud2_e.extend_from_slice(&ebml_f64(ID_SAMPLING_FREQ, 48_000.0));
        aud2_e.extend_from_slice(&ebml_uint(ID_CHANNELS, 6));
        let mut t2_b = Vec::new();
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 2));
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 2));
        t2_b.extend_from_slice(&ebml_uint(ID_DEFAULT_DURATION, 1_000_000_000));
        t2_b.extend_from_slice(&ebml_uint(ID_CODEC_DELAY, 6_500_000));
        t2_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"A_AC3"));
        t2_b.extend_from_slice(&ebml_elem(ID_AUDIO, &aud2_e));
        let t2 = ebml_elem(ID_TRACK_ENTRY, &t2_b);

        let mut tracks_b = Vec::new();
        tracks_b.extend_from_slice(&t1);
        tracks_b.extend_from_slice(&t2);
        let tracks = ebml_elem(ID_TRACKS, &tracks_b);

        let mut c0_b = Vec::new();
        c0_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 0));
        for rel in [0i16, 1000, 2000, 3000] {
            c0_b.extend_from_slice(&make_simple_block(1, rel, 0x80, &[0xFC, 1, 2, 3]));
            c0_b.extend_from_slice(&make_simple_block(2, rel, 0x80, &[0x0B, 0x77, 1, 2]));
        }
        let c0 = ebml_elem(ID_CLUSTER, &c0_b);

        let mut c1_b = Vec::new();
        c1_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 4000));
        for rel in [0i16, 1000, 2000, 3000] {
            c1_b.extend_from_slice(&make_simple_block(1, rel, 0x80, &[0xFC, 4, 5, 6]));
            c1_b.extend_from_slice(&make_simple_block(2, rel, 0x80, &[0x0B, 0x77, 3, 4]));
        }
        let c1 = ebml_elem(ID_CLUSTER, &c1_b);

        let placeholder_sh_len = 64usize;
        let info_rel = placeholder_sh_len as u64;
        let tracks_rel = info_rel + info.len() as u64;
        let c0_rel = tracks_rel + tracks.len() as u64;
        let c1_rel = c0_rel + c0.len() as u64;
        let cues_rel = c1_rel + c1.len() as u64;

        let mk_seek = |id: u32, pos: u64| -> Vec<u8> {
            let mut sb = Vec::new();
            sb.extend_from_slice(&ebml_elem(ID_SEEK_ID, &encode_id(id)));
            sb.extend_from_slice(&ebml_uint(ID_SEEK_POSITION, pos));
            ebml_elem(ID_SEEK, &sb)
        };
        let mut sh_b = Vec::new();
        sh_b.extend_from_slice(&mk_seek(ID_INFO, info_rel));
        sh_b.extend_from_slice(&mk_seek(ID_TRACKS, tracks_rel));
        sh_b.extend_from_slice(&mk_seek(ID_CUES, cues_rel));
        let mut sh = ebml_elem(ID_SEEK_HEAD, &sh_b);
        let pad = placeholder_sh_len - sh.len();
        if pad >= 2 {
            sh.extend_from_slice(&ebml_elem(0xEC, &vec![0u8; pad - 2]));
        }

        let mk_cue = |t: u64, pos: u64| -> Vec<u8> {
            let mut tp = Vec::new();
            tp.extend_from_slice(&ebml_uint(ID_CUE_TRACK, 1));
            tp.extend_from_slice(&ebml_uint(ID_CUE_CLUSTER_POSITION, pos));
            let mut cp = Vec::new();
            cp.extend_from_slice(&ebml_uint(ID_CUE_TIME, t));
            cp.extend_from_slice(&ebml_elem(ID_CUE_TRACK_POSITIONS, &tp));
            ebml_elem(ID_CUE_POINT, &cp)
        };
        let mut cues_b = Vec::new();
        cues_b.extend_from_slice(&mk_cue(0, c0_rel));
        cues_b.extend_from_slice(&mk_cue(4000, c1_rel));
        let cues = ebml_elem(ID_CUES, &cues_b);

        let mut seg_body = Vec::new();
        seg_body.extend_from_slice(&sh);
        seg_body.extend_from_slice(&info);
        seg_body.extend_from_slice(&tracks);
        seg_body.extend_from_slice(&c0);
        seg_body.extend_from_slice(&c1);
        seg_body.extend_from_slice(&cues);
        let mut full = ebml_hdr;
        full.extend_from_slice(&ebml_elem(ID_SEGMENT, &seg_body));

        let file = write_tmp_file("opus-codec-delay", &full);
        let mkv = ParsedMkv::parse(&file, full.len() as u64).expect("parse opus mkv");
        assert_eq!(mkv.tracks[0].audio_codec_delay_ticks(48_000), 312);

        // 1. remux_init emits exact elst.media_time == 312 (NOT 7 ms = 336 ticks).
        let (init_bytes, _) = mkv
            .remux_init(
                &file,
                &RemuxInitSpec {
                    stream_index: 0,
                    track_id: 1,
                    ..Default::default()
                },
            )
            .ok()
            .expect("opus init");
        let moov = find_box(&init_bytes, b"moov").unwrap();
        let trak = find_box(&moov[8..], b"trak").unwrap();
        let edts = find_box(&trak[8..], b"edts").expect("opus moov must carry edts");
        let elst = find_box(&edts[8..], b"elst").expect("edts must carry elst");
        assert_eq!(elst[8], 0);
        let media_time = i32::from_be_bytes([elst[20], elst[21], elst[22], elst[23]]);
        assert_eq!(media_time, 312, "6.5 ms CodecDelay @ 48 kHz must be exact 312 ticks");

        // 2. CMAF Segment 0 -> Segment 1 must be continuous with zero overlap.
        let cancel = Arc::new(CancelState::new());
        let mut seg0 = Vec::new();
        let m0 = mkv
            .remux_segment(
                &file,
                &RemuxSegmentSpec {
                    stream_index: 0,
                    track_id: 1,
                    start_ms: 0,
                    end_ms: 4_000,
                    sequence_number: 1,
                    ..Default::default()
                },
                &mut seg0,
                0,
                &cancel,
            )
            .ok()
            .expect("opus seg 0");
        let mut seg1 = Vec::new();
        let m1 = mkv
            .remux_segment(
                &file,
                &RemuxSegmentSpec {
                    stream_index: 0,
                    track_id: 1,
                    start_ms: 4_000,
                    end_ms: 8_000,
                    is_last_segment: true,
                    sequence_number: 2,
                    ..Default::default()
                },
                &mut seg1,
                0,
                &cancel,
            )
            .ok()
            .expect("opus seg 1");
        assert_eq!(m0.base_decode_time, 0);
        assert_eq!(
            m0.base_decode_time + m0.duration_ticks,
            m1.base_decode_time,
            "Segment 0 end tfdt must equal Segment 1 start tfdt with zero overlap"
        );
        assert_eq!(m0.sample_count, 5);
        assert_eq!(m1.sample_count, 3);
        assert_eq!(m1.base_decode_time, 5 * 48_000);

        // 3. GBRA remux_raw_audio carries exact unrounded presentation timestamps (5*48000 - 312).
        let mut gbra1 = Vec::new();
        let gm1 = mkv
            .remux_raw_audio(
                &file,
                &RemuxRawAudioSpec {
                    stream_index: 1,
                    start_ms: 4_000,
                    end_ms: 8_000,
                    is_last_segment: true,
                    ..Default::default()
                },
                &mut gbra1,
                0,
                &cancel,
            )
            .ok()
            .expect("ac3 gbra seg 1");
        assert_eq!(
            gm1.base_decode_time,
            5 * 48_000 - 312,
            "GBRA base_decode_time must subtract exact 312 ticks (not 7ms=336 ticks)"
        );
    }

    #[test]
    fn mkv_video_extent_coalescing_and_header_stripped_fallback_preserve_exact_payloads() {
        // Track 1 (stream 0): plain H.264 in BlockGroup (tests BlockGroup extent coalescing).
        // Track 2 (stream 1): H.264 with HeaderStripping `[0, 0, 0, 4]` (tests buffered fallback).
        let ebml_hdr = ebml_elem(ID_EBML, &ebml_elem(ID_DOC_TYPE, b"matroska"));
        let mut info_b = Vec::new();
        info_b.extend_from_slice(&ebml_uint(ID_TIMECODE_SCALE, 1_000_000));
        info_b.extend_from_slice(&ebml_f64(ID_DURATION, 4000.0));
        let info = ebml_elem(ID_INFO, &info_b);

        let mut vid_e = Vec::new();
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_WIDTH, 1280));
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_HEIGHT, 720));

        let mut t1_b = Vec::new();
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_DEFAULT_DURATION, 1_000_000_000));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"V_MPEG4/ISO/AVC"));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_PRIVATE, &sample_avcc()));
        t1_b.extend_from_slice(&ebml_elem(ID_VIDEO, &vid_e));
        let t1 = ebml_elem(ID_TRACK_ENTRY, &t1_b);

        let mut comp_b = Vec::new();
        comp_b.extend_from_slice(&ebml_uint(ID_CONTENT_COMP_ALGO, 3));
        comp_b.extend_from_slice(&ebml_elem(ID_CONTENT_COMP_SETTINGS, &[0, 0, 0, 4]));
        let mut enc_b = Vec::new();
        enc_b.extend_from_slice(&ebml_uint(ID_CONTENT_ENCODING_SCOPE, 1));
        enc_b.extend_from_slice(&ebml_uint(ID_CONTENT_ENCODING_TYPE, 0));
        enc_b.extend_from_slice(&ebml_elem(ID_CONTENT_COMPRESSION, &comp_b));
        let strip_encs = ebml_elem(ID_CONTENT_ENCODINGS, &ebml_elem(ID_CONTENT_ENCODING, &enc_b));

        let mut t2_b = Vec::new();
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 2));
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 1));
        t2_b.extend_from_slice(&ebml_uint(ID_DEFAULT_DURATION, 1_000_000_000));
        t2_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"V_MPEG4/ISO/AVC"));
        t2_b.extend_from_slice(&ebml_elem(ID_CODEC_PRIVATE, &sample_avcc()));
        t2_b.extend_from_slice(&ebml_elem(ID_VIDEO, &vid_e));
        t2_b.extend_from_slice(&strip_encs);
        let t2 = ebml_elem(ID_TRACK_ENTRY, &t2_b);

        let mut tracks_b = Vec::new();
        tracks_b.extend_from_slice(&t1);
        tracks_b.extend_from_slice(&t2);
        let tracks = ebml_elem(ID_TRACKS, &tracks_b);

        let mk_bg = |tn: u8, rel_tc: i16, is_kf: bool, payload: &[u8]| -> Vec<u8> {
            let mut blk = Vec::with_capacity(4 + payload.len());
            blk.push(0x80 | tn);
            blk.extend_from_slice(&rel_tc.to_be_bytes());
            blk.push(0x00);
            blk.extend_from_slice(payload);
            let mut bg = Vec::new();
            bg.extend_from_slice(&ebml_elem(ID_BLOCK, &blk));
            bg.extend_from_slice(&ebml_uint(ID_BLOCK_DURATION, 1000));
            if !is_kf {
                bg.extend_from_slice(&ebml_uint(ID_REFERENCE_BLOCK, 1));
            }
            ebml_elem(ID_BLOCK_GROUP, &bg)
        };

        let f0 = [0u8, 0, 0, 4, 0x65, 0xAA, 0xBB, 0xCC];
        let f1 = [0u8, 0, 0, 4, 0x41, 0xDD, 0xEE, 0xFF];
        let mut c0_b = Vec::new();
        c0_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 0));
        c0_b.extend_from_slice(&mk_bg(1, 0, true, &f0));
        c0_b.extend_from_slice(&mk_bg(1, 1000, false, &f1));
        c0_b.extend_from_slice(&make_simple_block(2, 0, 0x80, &f0[4..]));
        c0_b.extend_from_slice(&make_simple_block(2, 1000, 0x00, &f1[4..]));
        let c0 = ebml_elem(ID_CLUSTER, &c0_b);

        let placeholder_sh_len = 64usize;
        let info_rel = placeholder_sh_len as u64;
        let tracks_rel = info_rel + info.len() as u64;
        let c0_rel = tracks_rel + tracks.len() as u64;
        let cues_rel = c0_rel + c0.len() as u64;

        let mk_seek = |id: u32, pos: u64| -> Vec<u8> {
            let mut sb = Vec::new();
            sb.extend_from_slice(&ebml_elem(ID_SEEK_ID, &encode_id(id)));
            sb.extend_from_slice(&ebml_uint(ID_SEEK_POSITION, pos));
            ebml_elem(ID_SEEK, &sb)
        };
        let mut sh_b = Vec::new();
        sh_b.extend_from_slice(&mk_seek(ID_INFO, info_rel));
        sh_b.extend_from_slice(&mk_seek(ID_TRACKS, tracks_rel));
        sh_b.extend_from_slice(&mk_seek(ID_CUES, cues_rel));
        let mut sh = ebml_elem(ID_SEEK_HEAD, &sh_b);
        let pad = placeholder_sh_len - sh.len();
        if pad >= 2 {
            sh.extend_from_slice(&ebml_elem(0xEC, &vec![0u8; pad - 2]));
        }

        let mut tp = Vec::new();
        tp.extend_from_slice(&ebml_uint(ID_CUE_TRACK, 1));
        tp.extend_from_slice(&ebml_uint(ID_CUE_CLUSTER_POSITION, c0_rel));
        let mut cp = Vec::new();
        cp.extend_from_slice(&ebml_uint(ID_CUE_TIME, 0));
        cp.extend_from_slice(&ebml_elem(ID_CUE_TRACK_POSITIONS, &tp));
        let cues = ebml_elem(ID_CUES, &ebml_elem(ID_CUE_POINT, &cp));

        let mut seg_body = Vec::new();
        seg_body.extend_from_slice(&sh);
        seg_body.extend_from_slice(&info);
        seg_body.extend_from_slice(&tracks);
        seg_body.extend_from_slice(&c0);
        seg_body.extend_from_slice(&cues);
        let mut full = ebml_hdr;
        full.extend_from_slice(&ebml_elem(ID_SEGMENT, &seg_body));

        let file = write_tmp_file("video-extents-vs-stripped", &full);
        let mkv = ParsedMkv::parse(&file, full.len() as u64).expect("parse mkv");
        let cancel = Arc::new(CancelState::new());

        let mut out_ext = Vec::new();
        let m_ext = mkv
            .remux_segment(
                &file,
                &RemuxSegmentSpec {
                    stream_index: 0,
                    track_id: 1,
                    start_ms: 0,
                    end_ms: 4_000,
                    is_last_segment: true,
                    sequence_number: 1,
                    ..Default::default()
                },
                &mut out_ext,
                0,
                &cancel,
            )
            .ok()
            .expect("BlockGroup extent remux");

        let mut out_strip = Vec::new();
        let m_strip = mkv
            .remux_segment(
                &file,
                &RemuxSegmentSpec {
                    stream_index: 1,
                    track_id: 1,
                    start_ms: 0,
                    end_ms: 4_000,
                    is_last_segment: true,
                    sequence_number: 1,
                    ..Default::default()
                },
                &mut out_strip,
                0,
                &cancel,
            )
            .ok()
            .expect("HeaderStripping fallback remux");

        assert_eq!(m_ext.sample_count, 2);
        assert_eq!(m_strip.sample_count, 2);
        let mdat_ext = find_box(&out_ext, b"mdat").unwrap();
        let mdat_strip = find_box(&out_strip, b"mdat").unwrap();
        let mut expected = Vec::new();
        expected.extend_from_slice(&f0);
        expected.extend_from_slice(&f1);
        assert_eq!(&mdat_ext[8..], expected.as_slice());
        assert_eq!(&mdat_strip[8..], expected.as_slice());
    }

    #[test]
    fn mkv_parse_chapters_extracts_titles_and_fills_missing_end_times() {
        let mut atom1 = Vec::new();
        atom1.extend_from_slice(&ebml_uint(ID_CHAPTER_TIME_START, 0));
        atom1.extend_from_slice(&ebml_uint(ID_CHAPTER_TIME_END, 90_000_000_000));
        atom1.extend_from_slice(&ebml_elem(
            ID_CHAPTER_DISPLAY,
            &ebml_elem(ID_CHAP_STRING, b"Opening"),
        ));

        let mut atom2 = Vec::new();
        atom2.extend_from_slice(&ebml_uint(ID_CHAPTER_TIME_START, 90_000_000_000));
        // Omit ChapterTimeEnd -> filled from next chapter start.
        atom2.extend_from_slice(&ebml_elem(
            ID_CHAPTER_DISPLAY,
            &ebml_elem(ID_CHAP_STRING, b"Part A"),
        ));

        let mut atom3 = Vec::new();
        atom3.extend_from_slice(&ebml_uint(ID_CHAPTER_TIME_START, 1_300_000_000_000));
        // Omit ChapterTimeEnd -> filled from container duration_ms.
        atom3.extend_from_slice(&ebml_elem(
            ID_CHAPTER_DISPLAY,
            &ebml_elem(ID_CHAP_STRING, b"Ending"),
        ));

        let mut edition = Vec::new();
        edition.extend_from_slice(&ebml_elem(ID_CHAPTER_ATOM, &atom1));
        edition.extend_from_slice(&ebml_elem(ID_CHAPTER_ATOM, &atom2));
        edition.extend_from_slice(&ebml_elem(ID_CHAPTER_ATOM, &atom3));
        let chapters_body = ebml_elem(ID_EDITION_ENTRY, &edition);

        let parsed = parse_chapters(&chapters_body, 1_440_000);
        assert_eq!(parsed.len(), 3);
        assert_eq!(parsed[0], ProbeChapterFact { start_ms: 0, end_ms: 90_000, title: "Opening".into() });
        assert_eq!(parsed[1], ProbeChapterFact { start_ms: 90_000, end_ms: 1_300_000, title: "Part A".into() });
        assert_eq!(parsed[2], ProbeChapterFact { start_ms: 1_300_000, end_ms: 1_440_000, title: "Ending".into() });
    }

    #[test]
    fn mkv_parse_attachments_meta_skips_file_data_and_records_exact_offsets() {
        let f1_payload = vec![0xAAu8; 200_000];
        let f2_payload = vec![0xBBu8; 150_000];

        let mut af1 = Vec::new();
        af1.extend_from_slice(&ebml_elem(ID_FILE_NAME, b"FontA.ttf"));
        af1.extend_from_slice(&ebml_elem(ID_FILE_MIME_TYPE, b"font/ttf"));
        af1.extend_from_slice(&ebml_elem(ID_FILE_DATA, &f1_payload));

        let mut af2 = Vec::new();
        af2.extend_from_slice(&ebml_elem(ID_FILE_NAME, b"FontB.otf"));
        af2.extend_from_slice(&ebml_elem(ID_FILE_MIME_TYPE, b"font/otf"));
        af2.extend_from_slice(&ebml_elem(ID_FILE_DATA, &f2_payload));

        let mut att_body = Vec::new();
        att_body.extend_from_slice(&ebml_elem(ID_ATTACHED_FILE, &af1));
        att_body.extend_from_slice(&ebml_elem(ID_ATTACHED_FILE, &af2));

        let file = write_tmp_file("att-meta", &att_body);
        let metas = parse_attachments_meta(&file, att_body.len() as u64, 0, att_body.len() as u64, 3);
        assert_eq!(metas.len(), 2);
        assert_eq!(metas[0].stream_index, 3);
        assert_eq!(metas[0].filename, "FontA.ttf");
        assert_eq!(metas[0].mime_type, "font/ttf");
        assert_eq!(metas[0].data_len, f1_payload.len() as u64);
        assert_eq!(metas[1].stream_index, 4);
        assert_eq!(metas[1].filename, "FontB.otf");
        assert_eq!(metas[1].mime_type, "font/otf");
        assert_eq!(metas[1].data_len, f2_payload.len() as u64);

        let mut read1 = vec![0u8; metas[0].data_len as usize];
        read_exact_at(&file, metas[0].data_offset, &mut read1).unwrap();
        assert_eq!(read1, f1_payload);
        let mut read2 = vec![0u8; metas[1].data_len as usize];
        read_exact_at(&file, metas[1].data_offset, &mut read2).unwrap();
        assert_eq!(read2, f2_payload);
    }

    #[test]
    fn mkv_seek_cluster_offset_ignores_stale_audio_cue_and_subtitle_scan_skips_video() {
        let ebml_hdr = ebml_elem(ID_EBML, &ebml_elem(ID_DOC_TYPE, b"matroska"));
        let mut info_b = Vec::new();
        info_b.extend_from_slice(&ebml_uint(ID_TIMECODE_SCALE, 1_000_000));
        info_b.extend_from_slice(&ebml_f64(ID_DURATION, 70_000.0));
        let info = ebml_elem(ID_INFO, &info_b);

        let mut vid_e = Vec::new();
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_WIDTH, 1920));
        vid_e.extend_from_slice(&ebml_uint(ID_PIXEL_HEIGHT, 1080));
        let mut t1_b = Vec::new();
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 1));
        t1_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 1));
        t1_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"V_MPEG4/ISO/AVC"));
        t1_b.extend_from_slice(&ebml_elem(ID_VIDEO, &vid_e));

        let mut aud_e = Vec::new();
        aud_e.extend_from_slice(&ebml_f64(ID_SAMPLING_FREQ, 48_000.0));
        aud_e.extend_from_slice(&ebml_uint(ID_CHANNELS, 2));
        let mut t2_b = Vec::new();
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 2));
        t2_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 2));
        t2_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"A_AAC"));
        t2_b.extend_from_slice(&ebml_elem(ID_AUDIO, &aud_e));

        let mut t3_b = Vec::new();
        t3_b.extend_from_slice(&ebml_uint(ID_TRACK_NUMBER, 3));
        t3_b.extend_from_slice(&ebml_uint(ID_TRACK_TYPE, 17));
        t3_b.extend_from_slice(&ebml_elem(ID_CODEC_ID, b"S_TEXT/UTF8"));

        let mut tracks_b = Vec::new();
        tracks_b.extend_from_slice(&ebml_elem(ID_TRACK_ENTRY, &t1_b));
        tracks_b.extend_from_slice(&ebml_elem(ID_TRACK_ENTRY, &t2_b));
        tracks_b.extend_from_slice(&ebml_elem(ID_TRACK_ENTRY, &t3_b));
        let tracks = ebml_elem(ID_TRACKS, &tracks_b);

        // Cluster 0 (t=0): large 128 KiB video block + subtitle cue 1
        let big_vid = vec![0x99u8; 128 * 1024];
        let mut bg1 = Vec::new();
        let mut blk1 = vec![0x83, 0x01, 0xF4, 0x00]; // track=3, rel_tc=+500ms
        blk1.extend_from_slice(b"First Line");
        bg1.extend_from_slice(&ebml_elem(ID_BLOCK, &blk1));
        bg1.extend_from_slice(&ebml_uint(ID_BLOCK_DURATION, 2500));

        let mut c0_b = Vec::new();
        c0_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 0));
        c0_b.extend_from_slice(&make_simple_block(1, 0, 0x80, &big_vid));
        c0_b.extend_from_slice(&ebml_elem(ID_BLOCK_GROUP, &bg1));
        let c0 = ebml_elem(ID_CLUSTER, &c0_b);

        // Cluster 1 (t=60_000ms): large 128 KiB video block + subtitle cue 2
        let mut bg2 = Vec::new();
        let mut blk2 = vec![0x83, 0x03, 0xE8, 0x00]; // track=3, rel_tc=+1000ms
        blk2.extend_from_slice(b"Minute One");
        bg2.extend_from_slice(&ebml_elem(ID_BLOCK, &blk2));
        bg2.extend_from_slice(&ebml_uint(ID_BLOCK_DURATION, 3000));

        let mut c1_b = Vec::new();
        c1_b.extend_from_slice(&ebml_uint(ID_CLUSTER_TIMECODE, 60_000));
        c1_b.extend_from_slice(&make_simple_block(1, 0, 0x80, &big_vid));
        c1_b.extend_from_slice(&ebml_elem(ID_BLOCK_GROUP, &bg2));
        let c1 = ebml_elem(ID_CLUSTER, &c1_b);

        let placeholder_sh_len = 64usize;
        let info_rel = placeholder_sh_len as u64;
        let tracks_rel = info_rel + info.len() as u64;
        let c0_rel = tracks_rel + tracks.len() as u64;
        let c1_rel = c0_rel + c0.len() as u64;
        let cues_rel = c1_rel + c1.len() as u64;

        let mk_seek = |id: u32, pos: u64| -> Vec<u8> {
            let mut sb = Vec::new();
            sb.extend_from_slice(&ebml_elem(ID_SEEK_ID, &encode_id(id)));
            sb.extend_from_slice(&ebml_uint(ID_SEEK_POSITION, pos));
            ebml_elem(ID_SEEK, &sb)
        };
        let mut sh_b = Vec::new();
        sh_b.extend_from_slice(&mk_seek(ID_INFO, info_rel));
        sh_b.extend_from_slice(&mk_seek(ID_TRACKS, tracks_rel));
        sh_b.extend_from_slice(&mk_seek(ID_CUES, cues_rel));
        let mut sh = ebml_elem(ID_SEEK_HEAD, &sh_b);
        let pad = placeholder_sh_len - sh.len();
        if pad >= 2 {
            sh.extend_from_slice(&ebml_elem(0xEC, &vec![0u8; pad - 2]));
        }

        // Lone audio CuePoint at t=0 + video CuePoints at t=0 and t=60_000
        let mk_cue = |track: u64, time: u64, pos: u64| -> Vec<u8> {
            let mut tp = Vec::new();
            tp.extend_from_slice(&ebml_uint(ID_CUE_TRACK, track));
            tp.extend_from_slice(&ebml_uint(ID_CUE_CLUSTER_POSITION, pos));
            let mut cp = Vec::new();
            cp.extend_from_slice(&ebml_uint(ID_CUE_TIME, time));
            cp.extend_from_slice(&ebml_elem(ID_CUE_TRACK_POSITIONS, &tp));
            ebml_elem(ID_CUE_POINT, &cp)
        };
        let mut cues_b = Vec::new();
        cues_b.extend_from_slice(&mk_cue(1, 0, c0_rel));
        cues_b.extend_from_slice(&mk_cue(2, 0, c0_rel));
        cues_b.extend_from_slice(&mk_cue(1, 60_000, c1_rel));
        let cues = ebml_elem(ID_CUES, &cues_b);

        let mut seg_body = Vec::new();
        seg_body.extend_from_slice(&sh);
        seg_body.extend_from_slice(&info);
        seg_body.extend_from_slice(&tracks);
        seg_body.extend_from_slice(&c0);
        seg_body.extend_from_slice(&c1);
        seg_body.extend_from_slice(&cues);
        let mut full = ebml_hdr;
        full.extend_from_slice(&ebml_elem(ID_SEGMENT, &seg_body));

        let file = write_tmp_file("sub-and-stale-cue", &full);
        let mkv = ParsedMkv::parse(&file, full.len() as u64).expect("parse mkv");

        // Seeking audio (track 2) at t=60_000 must pick Cluster 1 (NOT stale t=0 audio Cue!).
        assert_eq!(
            mkv.seek_cluster_offset(&file, 2, 60_000),
            mkv.segment_data_offset + c1_rel
        );

        // Full subtitle scan extracts both cues cleanly while skipping 256 KiB of video.
        let cancel = Arc::new(CancelState::new());
        let mut seen = Vec::new();
        mkv.scan_subtitle_tracks_fast(&file, &[2], 0, None, &cancel, |p| {
            seen.push((p.stream_index, p.pts_ms, p.duration_ms, p.data.to_vec()));
            Ok(ScanControl::Continue)
        })
        .ok()
        .expect("full subtitle scan");
        assert_eq!(seen.len(), 2);
        assert_eq!(seen[0], (2, 500, 2500, b"First Line".to_vec()));
        assert_eq!(seen[1], (2, 61_000, 3000, b"Minute One".to_vec()));

        // Windowed seek starting at 60_000ms jumps directly to Cluster 1.
        let mut win = Vec::new();
        mkv.scan_subtitle_tracks_fast(&file, &[2], 60_000, Some(65_000), &cancel, |p| {
            win.push((p.pts_ms, p.data.to_vec()));
            Ok(ScanControl::Continue)
        })
        .ok()
        .expect("windowed subtitle scan");
        assert_eq!(win, vec![(61_000, b"Minute One".to_vec())]);
    }

    #[test]
    fn mkv_parse_headers_defers_eof_cues_and_attachments_until_needed() {
        use std::sync::Mutex;

        struct RecordingSource {
            data: Vec<u8>,
            max_offset: Mutex<u64>,
        }
        impl PreadSource for RecordingSource {
            fn read_at_pos(&self, buf: &mut [u8], offset: u64) -> io::Result<usize> {
                let start = (offset as usize).min(self.data.len());
                let n = buf.len().min(self.data.len() - start);
                buf[..n].copy_from_slice(&self.data[start..start + n]);
                let mut m = self.max_offset.lock().unwrap();
                *m = (*m).max(offset.saturating_add(n as u64));
                Ok(n)
            }
        }

        // Build an MKV with SeekHead -> EOF Cues + EOF Attachments separated by
        // a 256 KiB Cluster payload so any EOF seek is immediately visible in `max_offset`.
        let ebml_hdr = ebml_elem(ID_EBML, &ebml_elem(ID_DOC_TYPE, b"matroska"));
        let info = ebml_elem(
            ID_INFO,
            &[
                ebml_uint(ID_TIMECODE_SCALE, 1_000_000),
                ebml_elem(ID_DURATION, &10_000.0f64.to_be_bytes()),
            ]
            .concat(),
        );
        let tracks = ebml_elem(
            ID_TRACKS,
            &ebml_elem(
                ID_TRACK_ENTRY,
                &[
                    ebml_uint(ID_TRACK_NUMBER, 1),
                    ebml_uint(ID_TRACK_TYPE, 1),
                    ebml_elem(ID_CODEC_ID, b"V_MPEG4/ISO/AVC"),
                    ebml_elem(
                        ID_VIDEO,
                        &[
                            ebml_uint(ID_PIXEL_WIDTH, 1280),
                            ebml_uint(ID_PIXEL_HEIGHT, 720),
                        ]
                        .concat(),
                    ),
                ]
                .concat(),
            ),
        );
        let cluster = ebml_elem(
            ID_CLUSTER,
            &[
                ebml_uint(ID_CLUSTER_TIMECODE, 0),
                ebml_elem(ID_SIMPLE_BLOCK, &vec![0x81u8; 256 * 1024]),
            ]
            .concat(),
        );
        let attached = ebml_elem(
            ID_ATTACHED_FILE,
            &[
                ebml_elem(ID_FILE_NAME, b"TestFont.ttf"),
                ebml_elem(ID_FILE_MIME_TYPE, b"font/ttf"),
                ebml_elem(ID_FILE_DATA, b"FONTBYTES1234"),
            ]
            .concat(),
        );
        let attachments = ebml_elem(ID_ATTACHMENTS, &attached);

        // Two-pass layout for exact SeekHead relative offsets.
        let build_seek_entry = |id: u32, rel_pos: u64| -> Vec<u8> {
            let id_bytes = id.to_be_bytes();
            let first_nz = id_bytes.iter().position(|&b| b != 0).unwrap_or(3);
            ebml_elem(
                ID_SEEK,
                &[
                    ebml_elem(ID_SEEK_ID, &id_bytes[first_nz..]),
                    ebml_uint(ID_SEEK_POSITION, rel_pos),
                ]
                .concat(),
            )
        };
        let placeholder_sh = ebml_elem(
            ID_SEEK_HEAD,
            &[
                build_seek_entry(ID_CUES, 0x10_0000),
                build_seek_entry(ID_ATTACHMENTS, 0x10_0000),
            ]
            .concat(),
        );
        let sh_len = placeholder_sh.len() as u64;
        let cluster_rel = sh_len + info.len() as u64 + tracks.len() as u64;
        let cues = ebml_elem(
            ID_CUES,
            &ebml_elem(
                ID_CUE_POINT,
                &[
                    ebml_uint(ID_CUE_TIME, 0),
                    ebml_elem(
                        ID_CUE_TRACK_POSITIONS,
                        &[
                            ebml_uint(ID_CUE_TRACK, 1),
                            ebml_uint(ID_CUE_CLUSTER_POSITION, cluster_rel),
                        ]
                        .concat(),
                    ),
                ]
                .concat(),
            ),
        );
        let cues_rel = cluster_rel + cluster.len() as u64;
        let att_rel = cues_rel + cues.len() as u64;
        let mut sh = ebml_elem(
            ID_SEEK_HEAD,
            &[
                build_seek_entry(ID_CUES, cues_rel),
                build_seek_entry(ID_ATTACHMENTS, att_rel),
            ]
            .concat(),
        );
        while sh.len() < sh_len as usize {
            sh.push(0);
        }
        assert_eq!(sh.len(), sh_len as usize);

        let mut seg_body = Vec::new();
        seg_body.extend_from_slice(&sh);
        seg_body.extend_from_slice(&info);
        seg_body.extend_from_slice(&tracks);
        seg_body.extend_from_slice(&cluster);
        seg_body.extend_from_slice(&cues);
        seg_body.extend_from_slice(&attachments);

        let mut full = ebml_hdr;
        full.extend_from_slice(&ebml_elem(ID_SEGMENT, &seg_body));

        let src = RecordingSource {
            data: full.clone(),
            max_offset: Mutex::new(0),
        };
        let mkv = ParsedMkv::parse_headers(&src, full.len() as u64).expect("parse_headers");
        assert!(mkv.has_attachments_section());
        assert_eq!(mkv.tracks.len(), 1);
        // Header-only parse must NOT seek past the initial 64 KiB buffer into EOF Cues/Attachments!
        assert!(
            *src.max_offset.lock().unwrap() <= 64 * 1024,
            "parse_headers read past 64 KiB into EOF Cues/Attachments: {}",
            *src.max_offset.lock().unwrap()
        );

        // Lazy resolution loads Cues and Attachments cleanly on demand.
        let loaded_cues = mkv.ensure_cues(&src).expect("lazy cues");
        assert_eq!(loaded_cues.len(), 1);
        let loaded_atts = mkv.ensure_attachments(&src).expect("lazy attachments");
        assert_eq!(loaded_atts.len(), 1);
        assert_eq!(loaded_atts[0].filename, "TestFont.ttf");
        assert_eq!(loaded_atts[0].data_len, 13);
    }

    #[test]
    fn hevc_hvcc_sps_vui_color_parser_handles_hdr10_hlg_sdr_and_absent_vui() {
        struct BitWriter {
            bytes: Vec<u8>,
            cur: u8,
            bits: u8,
        }
        impl BitWriter {
            fn new() -> Self {
                Self { bytes: Vec::new(), cur: 0, bits: 0 }
            }
            fn put_bit(&mut self, b: bool) {
                self.cur = (self.cur << 1) | u8::from(b);
                self.bits += 1;
                if self.bits == 8 {
                    self.bytes.push(self.cur);
                    self.cur = 0;
                    self.bits = 0;
                }
            }
            fn put_bits(&mut self, val: u32, count: usize) {
                for shift in (0..count).rev() {
                    self.put_bit(((val >> shift) & 1) != 0);
                }
            }
            fn put_ue(&mut self, val: u32) {
                let code = val + 1;
                let leading_zeros = (31 - code.leading_zeros()) as usize;
                for _ in 0..leading_zeros {
                    self.put_bit(false);
                }
                self.put_bits(code, leading_zeros + 1);
            }
            fn finish(mut self) -> Vec<u8> {
                self.put_bit(true); // rbsp_stop_one_bit
                while self.bits != 0 {
                    self.put_bit(false);
                }
                self.bytes
            }
        }

        let build_hvcc = |vui_color: Option<(u8, u8, u8, bool)>, reorder: u32| -> Vec<u8> {
            let mut bw = BitWriter::new();
            bw.put_bits(0, 4); // sps_video_parameter_set_id
            bw.put_bits(0, 3); // sps_max_sub_layers_minus1 = 0
            bw.put_bit(true); // sps_temporal_id_nesting_flag
            for _ in 0..12 {
                bw.put_bits(0, 8); // profile_tier_level(1, 0): 96 bits
            }
            bw.put_ue(0); // sps_seq_parameter_set_id
            bw.put_ue(1); // chroma_format_idc = 1 (4:2:0)
            bw.put_ue(3840); // pic_width_in_luma_samples
            bw.put_ue(2160); // pic_height_in_luma_samples
            bw.put_bit(false); // conformance_window_flag
            bw.put_ue(2); // bit_depth_luma_minus8 = 2 (10-bit)
            bw.put_ue(2); // bit_depth_chroma_minus8 = 2 (10-bit)
            bw.put_ue(4); // log2_max_pic_order_cnt_lsb_minus4 = 4 (8 bits)
            bw.put_bit(true); // sps_sub_layer_ordering_info_present_flag
            bw.put_ue(reorder + 2); // sps_max_dec_pic_buffering_minus1
            bw.put_ue(reorder); // sps_max_num_reorder_pics
            bw.put_ue(0); // sps_max_latency_increase_plus1
            for _ in 0..6 {
                bw.put_ue(0); // coding/transform block sizes + hierarchy depths
            }
            bw.put_bit(false); // scaling_list_enabled_flag
            bw.put_bit(true); // amp_enabled_flag
            bw.put_bit(true); // sample_adaptive_offset_enabled_flag
            bw.put_bit(false); // pcm_enabled_flag
            // 2 short-term RPS entries: entry 0 explicit (2 neg, 0 pos), entry 1 inter-predicted
            bw.put_ue(2);
            // RPS 0: num_neg=2, num_pos=0
            bw.put_ue(2);
            bw.put_ue(0);
            bw.put_ue(0);
            bw.put_bit(true);
            bw.put_ue(0);
            bw.put_bit(true);
            // RPS 1: inter_ref_pic_set_prediction_flag=1, delta_rps_sign=0, abs_delta=0, 3 entries (0..=2)
            bw.put_bit(true);
            bw.put_bit(false);
            bw.put_ue(0);
            bw.put_bit(true);
            bw.put_bit(false);
            bw.put_bit(true);
            bw.put_bit(true);
            // long_term_ref_pics_present_flag = 1 with 1 entry (8-bit poc_lsb + 1-bit flag)
            bw.put_bit(true);
            bw.put_ue(1);
            bw.put_bits(0x55, 8);
            bw.put_bit(true);
            bw.put_bit(true); // sps_temporal_mvp_enabled_flag
            bw.put_bit(true); // strong_intra_smoothing_enabled_flag
            match vui_color {
                Some((prim, trc, mat, full)) => {
                    bw.put_bit(true); // vui_parameters_present_flag
                    bw.put_bit(true); // aspect_ratio_info_present_flag
                    bw.put_bits(255, 8); // Extended_SAR
                    bw.put_bits(1, 16);
                    bw.put_bits(1, 16);
                    bw.put_bit(false); // overscan_info_present_flag
                    bw.put_bit(true); // video_signal_type_present_flag
                    bw.put_bits(5, 3); // video_format
                    bw.put_bit(full); // video_full_range_flag
                    bw.put_bit(true); // colour_description_present_flag
                    bw.put_bits(u32::from(prim), 8);
                    bw.put_bits(u32::from(trc), 8);
                    bw.put_bits(u32::from(mat), 8);
                }
                None => {
                    bw.put_bit(false); // vui_parameters_present_flag = 0
                }
            }
            let rbsp = bw.finish();
            // Build SPS NAL (2-byte HEVC NAL header for type 33 = 0x42, 0x01) + RBSP
            let mut sps_nal = vec![0x42, 0x01];
            sps_nal.extend_from_slice(&rbsp);
            let mut hvcc = vec![0u8; 23];
            hvcc[0] = 1; // configurationVersion
            hvcc[1] = 2; // Main 10
            hvcc[16] = 1; // 4:2:0
            hvcc[17] = 2; // 10-bit
            hvcc[22] = 1; // numOfArrays = 1
            hvcc.push(0x80 | 33); // array_completeness=1, NAL type=33 (SPS)
            hvcc.extend_from_slice(&1u16.to_be_bytes());
            hvcc.extend_from_slice(&(sps_nal.len() as u16).to_be_bytes());
            hvcc.extend_from_slice(&sps_nal);
            hvcc
        };

        // 1. PQ HDR10 (BT.2020 + SMPTE ST 2084 + BT.2020nc)
        let hdr10 = parse_hevc_hvcc_sps_facts(&build_hvcc(Some((9, 16, 9, false)), 3))
            .expect("parse hdr10 sps");
        assert_eq!(hdr10.reorder_frames, 3);
        assert!(hdr10.vui_parsed);
        assert_eq!(
            hdr10.color_info,
            Some(VideoColorInfo { primaries: 9, transfer: 16, matrix: 9, full_range: false })
        );

        // 2. HLG (BT.2020 + ARIB STD-B67 + BT.2020nc)
        let hlg = parse_hevc_hvcc_sps_facts(&build_hvcc(Some((9, 18, 9, false)), 2))
            .expect("parse hlg sps");
        assert_eq!(hlg.reorder_frames, 2);
        assert!(hlg.vui_parsed);
        assert_eq!(
            hlg.color_info,
            Some(VideoColorInfo { primaries: 9, transfer: 18, matrix: 9, full_range: false })
        );

        // 3. BT.709 SDR full-range
        let sdr = parse_hevc_hvcc_sps_facts(&build_hvcc(Some((1, 1, 1, true)), 1))
            .expect("parse sdr sps");
        assert!(sdr.vui_parsed);
        assert_eq!(
            sdr.color_info,
            Some(VideoColorInfo { primaries: 1, transfer: 1, matrix: 1, full_range: true })
        );

        // 4. VUI absent -> vui_parsed=true, color_info=None (no FFmpeg fallback needed!)
        let no_vui = parse_hevc_hvcc_sps_facts(&build_hvcc(None, 2)).expect("parse no-vui sps");
        assert!(no_vui.vui_parsed);
        assert_eq!(no_vui.color_info, None);
    }

    #[test]
    fn mkv_parse_headers_stops_at_large_inline_attachments_and_follows_chained_seekhead() {
        use std::sync::Mutex;

        struct RecordingSource {
            data: Vec<u8>,
            max_offset: Mutex<u64>,
        }
        impl PreadSource for RecordingSource {
            fn read_at_pos(&self, buf: &mut [u8], offset: u64) -> io::Result<usize> {
                let start = (offset as usize).min(self.data.len());
                let n = buf.len().min(self.data.len() - start);
                buf[..n].copy_from_slice(&self.data[start..start + n]);
                let mut m = self.max_offset.lock().unwrap();
                *m = (*m).max(offset.saturating_add(n as u64));
                Ok(n)
            }
        }

        let build_seek_entry = |id: u32, rel_pos: u64| -> Vec<u8> {
            let id_bytes = id.to_be_bytes();
            let first_nz = id_bytes.iter().position(|&b| b != 0).unwrap_or(3);
            ebml_elem(
                ID_SEEK,
                &[
                    ebml_elem(ID_SEEK_ID, &id_bytes[first_nz..]),
                    ebml_uint(ID_SEEK_POSITION, rel_pos),
                ]
                .concat(),
            )
        };

        let ebml_hdr = ebml_elem(ID_EBML, &ebml_elem(ID_DOC_TYPE, b"matroska"));
        let info = ebml_elem(
            ID_INFO,
            &[
                ebml_uint(ID_TIMECODE_SCALE, 1_000_000),
                ebml_elem(ID_DURATION, &10_000.0f64.to_be_bytes()),
            ]
            .concat(),
        );
        let tracks = ebml_elem(
            ID_TRACKS,
            &ebml_elem(
                ID_TRACK_ENTRY,
                &[
                    ebml_uint(ID_TRACK_NUMBER, 1),
                    ebml_uint(ID_TRACK_TYPE, 1),
                    ebml_elem(ID_CODEC_ID, b"V_MPEG4/ISO/AVC"),
                    ebml_elem(
                        ID_VIDEO,
                        &[
                            ebml_uint(ID_PIXEL_WIDTH, 1280),
                            ebml_uint(ID_PIXEL_HEIGHT, 720),
                        ]
                        .concat(),
                    ),
                ]
                .concat(),
            ),
        );
        let cluster = ebml_elem(
            ID_CLUSTER,
            &[
                ebml_uint(ID_CLUSTER_TIMECODE, 0),
                ebml_elem(ID_SIMPLE_BLOCK, &vec![0x81u8; 32 * 1024]),
            ]
            .concat(),
        );

        // Case A: SeekHead + Info + Tracks + 256 KiB inline Attachments + Cluster.
        // Header-only parse must NOT seek past the 256 KiB Attachments payload!
        let big_att = ebml_elem(
            ID_ATTACHMENTS,
            &ebml_elem(
                ID_ATTACHED_FILE,
                &[
                    ebml_elem(ID_FILE_NAME, b"Font.ttf"),
                    ebml_elem(ID_FILE_MIME_TYPE, b"font/ttf"),
                    ebml_elem(ID_FILE_DATA, &vec![b'F'; 256 * 1024]),
                ]
                .concat(),
            ),
        );
        let sh_a = ebml_elem(ID_SEEK_HEAD, &build_seek_entry(ID_INFO, 64));
        let mut seg_a = Vec::new();
        seg_a.extend_from_slice(&sh_a);
        seg_a.extend_from_slice(&info);
        seg_a.extend_from_slice(&tracks);
        seg_a.extend_from_slice(&big_att);
        seg_a.extend_from_slice(&cluster);
        let mut full_a = ebml_hdr.clone();
        full_a.extend_from_slice(&ebml_elem(ID_SEGMENT, &seg_a));
        let src_a = RecordingSource {
            data: full_a.clone(),
            max_offset: Mutex::new(0),
        };
        let mkv_a = ParsedMkv::parse_headers(&src_a, full_a.len() as u64).expect("parse_headers A");
        assert!(mkv_a.has_attachments_section());
        assert!(
            *src_a.max_offset.lock().unwrap() <= 64 * 1024,
            "inline large Attachments must not trigger seek past 64 KiB: {}",
            *src_a.max_offset.lock().unwrap()
        );

        // Case B: Chained SeekHead #2 at EOF holding Chapters & Attachments.
        // parse_headers must follow SeekHead #2 so neither Chapters nor Attachments is dropped.
        let chapter_atom = ebml_elem(
            0xB6, // ChapterAtom
            &[
                ebml_uint(0x91, 0),            // ChapterTimeStart = 0ns
                ebml_uint(0x92, 5_000_000_000), // ChapterTimeEnd = 5s
                ebml_elem(0x80, &ebml_elem(0x85, b"Opening")), // ChapterDisplay -> ChapString
            ]
            .concat(),
        );
        let chapters = ebml_elem(ID_CHAPTERS, &ebml_elem(0x45B9, &chapter_atom)); // EditionEntry
        let small_att = ebml_elem(
            ID_ATTACHMENTS,
            &ebml_elem(
                ID_ATTACHED_FILE,
                &[
                    ebml_elem(ID_FILE_NAME, b"EOF.ttf"),
                    ebml_elem(ID_FILE_MIME_TYPE, b"font/ttf"),
                    ebml_elem(ID_FILE_DATA, b"EOF_FONT"),
                ]
                .concat(),
            ),
        );
        let sh1_slot_len = 64u64;
        let chap_rel = sh1_slot_len + info.len() as u64 + tracks.len() as u64 + cluster.len() as u64;
        let att_rel = chap_rel + chapters.len() as u64;
        let sh2_rel = att_rel + small_att.len() as u64;
        let sh2 = ebml_elem(
            ID_SEEK_HEAD,
            &[
                build_seek_entry(ID_CHAPTERS, chap_rel),
                build_seek_entry(ID_ATTACHMENTS, att_rel),
            ]
            .concat(),
        );
        let mut sh1 = ebml_elem(ID_SEEK_HEAD, &build_seek_entry(ID_SEEK_HEAD, sh2_rel));
        let pad_need = (sh1_slot_len as usize) - sh1.len();
        // Valid Matroska Void element (ID 0xEC) for exact alignment.
        sh1.extend_from_slice(&ebml_elem(0xEC, &vec![0u8; pad_need - 2]));
        assert_eq!(sh1.len(), sh1_slot_len as usize);
        let mut seg_b = Vec::new();
        seg_b.extend_from_slice(&sh1);
        seg_b.extend_from_slice(&info);
        seg_b.extend_from_slice(&tracks);
        seg_b.extend_from_slice(&cluster);
        seg_b.extend_from_slice(&chapters);
        seg_b.extend_from_slice(&small_att);
        seg_b.extend_from_slice(&sh2);
        let mut full_b = ebml_hdr;
        full_b.extend_from_slice(&ebml_elem(ID_SEGMENT, &seg_b));
        let src_b = RecordingSource {
            data: full_b.clone(),
            max_offset: Mutex::new(0),
        };
        let mkv_b = ParsedMkv::parse_headers(&src_b, full_b.len() as u64).expect("parse_headers B");
        assert_eq!(mkv_b.chapters.len(), 1);
        assert_eq!(mkv_b.chapters[0].title, "Opening");
        assert!(mkv_b.has_attachments_section());
        let atts_b = mkv_b.ensure_attachments(&src_b).expect("lazy EOF attachments");
        assert_eq!(atts_b.len(), 1);
        assert_eq!(atts_b[0].filename, "EOF.ttf");
    }
}
