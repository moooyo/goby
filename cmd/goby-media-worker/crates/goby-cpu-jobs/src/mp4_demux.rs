//! Pure-Rust zero-copy `pread` ISO-BMFF (MP4/M4V/MOV) container indexer and
//! Tier-1 CMAF / GBRA v1 remuxer.

#![forbid(unsafe_code)]

use std::fs::File;
use std::io::Write;
use std::sync::{Arc, Mutex, OnceLock};

use goby_helper_wire::{
    BuildIndexResult, BuildIndexSpec, CancelState, IndexAudioTrack, IndexColorInfo, IndexKeyframe,
    IndexSubtitleTrack, IndexVideoTrack, JobResult, ProbeChapterFact, RemuxInitResult,
    RemuxInitSpec, RemuxRawAudioResult, RemuxRawAudioSpec, RemuxSegmentResult, RemuxSegmentSpec,
};
use goby_mediaframe::{
    build_init_segment_with_fallback, Codec, SampleInput, StandaloneSegmentWriter, TrackConfig,
    VideoColorInfo,
};

use crate::demux_cache::{
    canonical_timescale_from_rational, encode_base64, gcd_u64, normalize_lang, partition_segments,
    read_coalesced_extents, read_exact_at, read_range_at, rescale_ticks, FastRemuxError,
    GbraPushError, GbraV1Builder, PreadSource, DEFAULT_GRID_MS, GBRA_CODEC_AC3, GBRA_CODEC_DTS,
    GBRA_CODEC_EAC3, GBRA_CODEC_FLAC, GBRA_CODEC_MLP, GBRA_CODEC_TRUEHD, GBRA_CODEC_UNKNOWN,
    MAX_GBRA_CODEC_CFG, MAX_GBRA_PACKET_BYTES, MAX_GBRA_SAMPLES,
};

const MAX_TOP_LEVEL_BOXES: usize = 4096;
const MAX_MOOV_BYTES: usize = 128 * 1024 * 1024;
const MAX_SAMPLES_PER_TRACK: usize = 20_000_000;

/// Returns true if the leading bytes of a file start with an ISO-BMFF `ftyp` box.
pub fn looks_like_mp4(head: &[u8]) -> bool {
    if head.len() < 8 || &head[4..8] != b"ftyp" {
        return false;
    }
    let sz = u32::from_be_bytes([head[0], head[1], head[2], head[3]]);
    sz == 1 || sz >= 12
}

#[derive(Debug)]
pub enum Mp4Error {
    Unsupported(&'static str),
    Invalid(&'static str),
    Io(std::io::Error),
}

impl From<std::io::Error> for Mp4Error {
    fn from(e: std::io::Error) -> Self {
        Mp4Error::Io(e)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Mp4TrackKind {
    Video,
    Audio,
    Subtitle,
    Other,
}

/// Compact 24-byte per-sample index entry stored in RAM inside `ParsedMp4`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Mp4Sample {
    /// Decode timestamp in track `mdhd.timescale` ticks (after `elst` shift).
    pub dts: i64,
    /// File byte offset of sample payload.
    pub offset: u64,
    /// Sample payload byte length.
    pub size: u32,
    /// Composition time offset (`pts = dts + pts_offset`) in `mdhd.timescale` ticks.
    pub pts_offset: i32,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Mp4TableError {
    Unsupported(&'static str),
    Invalid(&'static str),
}

impl From<Mp4TableError> for Mp4Error {
    fn from(e: Mp4TableError) -> Self {
        match e {
            Mp4TableError::Unsupported(s) => Mp4Error::Unsupported(s),
            Mp4TableError::Invalid(s) => Mp4Error::Invalid(s),
        }
    }
}

/// Lazily expanded per-track sample table stored inside `Mp4Track::sample_table`.
#[derive(Debug, Clone)]
pub struct Mp4SampleTable {
    pub samples: Vec<Mp4Sample>,
    pub last_sample_duration: u32,
    /// Sorted 0-based indices of sync samples when `stss` was present.
    pub keyframe_indices: Vec<u32>,
    /// True when `stss` was absent (every sample is a sync sample per ISO-BMFF).
    pub all_keyframes: bool,
}

impl Mp4SampleTable {
    pub fn sample_duration_mdhd(&self, idx: usize) -> u32 {
        if idx + 1 < self.samples.len() {
            let delta = self.samples[idx + 1]
                .dts
                .saturating_sub(self.samples[idx].dts);
            if delta > 0 && delta <= u32::MAX as i64 {
                return delta as u32;
            }
        }
        self.last_sample_duration
    }

    pub fn is_sample_keyframe(&self, idx: usize) -> bool {
        if self.all_keyframes {
            return true;
        }
        self.keyframe_indices.binary_search(&(idx as u32)).is_ok()
    }

    fn estimated_heap_bytes(&self) -> usize {
        self.samples.len() * std::mem::size_of::<Mp4Sample>()
            + self.keyframe_indices.len() * std::mem::size_of::<u32>()
    }
}

#[derive(Debug)]
pub struct Mp4Track {
    /// 0-based `trak` ordinal matching libavformat `AVStream.index`.
    pub stream_index: i32,
    pub track_id: u32,
    pub kind: Mp4TrackKind,
    pub codec_name: String,
    pub raw_codec_id: String,
    pub cmaf_codec: Option<Codec>,
    pub raw_audio_codec_id: u8,
    pub is_text_subtitle: bool,
    pub mdhd_timescale: u32,
    pub duration_ticks: u64,
    pub language: String,
    pub title: String,
    pub is_default: bool,
    pub is_forced: bool,

    // Video metadata
    pub width: u16,
    pub height: u16,
    pub bit_depth: u8,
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
    pub avg_bitrate: u32,
    pub max_bitrate: u32,

    /// Codec configuration passed to `TrackConfig.codec_config` (and `build_index`).
    pub codec_config: Vec<u8>,
    /// Optional raw-audio extradata (empty for AC-3/E-AC-3/DTS/TrueHD; 34B STREAMINFO for FLAC).
    pub raw_audio_config: Vec<u8>,

    /// Signed `elst` offset in `mdhd_timescale` ticks applied to sample 0 DTS.
    pub edit_offset: i64,
    /// Total file size used to validate sample extents during lazy `stbl` expansion.
    file_size: u64,
    /// Sample count extracted in O(1) from `stsz`/`stz2` without expanding `samples`.
    pub sample_count: u32,
    /// First non-zero `stts` sample delta extracted in O(1) without expanding `samples`.
    first_stts_delta: u32,
    /// `(file_offset, byte_size)` of sample 0 extracted in O(1) from `stco`/`co64`
    /// and `stsz`/`stz2` without cloning `raw_stbl` or expanding `Mp4SampleTable`.
    pub first_sample_extent: Option<(u64, u32)>,
    /// True when `stts` sample deltas indicate variable frame rate (>5% divergence
    /// between nominal and average frame rate or >120 fps timebase).
    pub is_vfr: bool,
    /// Raw `stbl` child bytes retained for lazy per-track expansion via `OnceLock`,
    /// reclaimed immediately upon expansion so `raw_stbl` and `Mp4SampleTable` are
    /// never held in RAM simultaneously.
    raw_stbl: Mutex<Vec<u8>>,
    /// Lazily expanded sample table (expanded on first access per track).
    sample_table: OnceLock<Result<Mp4SampleTable, Mp4TableError>>,
}

impl Mp4Track {
    fn placeholder_other(stream_index: i32, file_size: u64) -> Self {
        Self {
            stream_index,
            track_id: (stream_index + 1).max(1) as u32,
            kind: Mp4TrackKind::Other,
            codec_name: String::new(),
            raw_codec_id: String::new(),
            cmaf_codec: None,
            raw_audio_codec_id: GBRA_CODEC_UNKNOWN,
            is_text_subtitle: false,
            mdhd_timescale: 0,
            duration_ticks: 0,
            language: String::new(),
            title: String::new(),
            is_default: false,
            is_forced: false,
            width: 0,
            height: 0,
            bit_depth: 8,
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
            sample_rate: 0,
            channels: 0,
            sample_size: 16,
            avg_bitrate: 0,
            max_bitrate: 0,
            codec_config: Vec::new(),
            raw_audio_config: Vec::new(),
            edit_offset: 0,
            file_size,
            sample_count: 0,
            first_stts_delta: 0,
            first_sample_extent: None,
            is_vfr: false,
            raw_stbl: Mutex::new(Vec::new()),
            sample_table: OnceLock::new(),
        }
    }

    pub fn canonical_timescale(&self) -> u32 {
        canonical_timescale_from_rational(
            self.kind == Mp4TrackKind::Video,
            self.cmaf_codec,
            1,
            self.mdhd_timescale.max(1) as u64,
            self.sample_rate,
        )
    }

    /// Returns this track's sample table, expanding `raw_stbl` lazily once on
    /// first access and freeing `raw_stbl` immediately so unused tracks never
    /// allocate `Vec<Mp4Sample>` and expanded tracks never double-hold both.
    pub fn sample_table(&self) -> Result<&Mp4SampleTable, Mp4TableError> {
        self.sample_table
            .get_or_init(|| {
                let raw = {
                    let mut guard = self.raw_stbl.lock().unwrap_or_else(|e| e.into_inner());
                    std::mem::take(&mut *guard)
                };
                expand_sample_table_from_raw_stbl(&raw, self.edit_offset, self.file_size)
            })
            .as_ref()
            .map_err(|&e| e)
    }

    pub(crate) fn sample_pts_ms(&self, sample: &Mp4Sample) -> i64 {
        let mdhd_ts = self.mdhd_timescale.max(1) as u64;
        let pts = sample.dts.saturating_add(i64::from(sample.pts_offset));
        rescale_ticks(pts, 1, mdhd_ts, 1, 1000).max(0)
    }

    /// Computes average video frame rate from `mdhd` duration + `stsz` sample count,
    /// falling back to `first_stts_delta` when track duration is unset.
    pub(crate) fn frame_rate_fps(&self) -> f32 {
        if self.kind != Mp4TrackKind::Video || self.mdhd_timescale == 0 {
            return 0.0;
        }
        let val = if self.sample_count > 0 && self.duration_ticks > 0 {
            (self.sample_count as f64) * (self.mdhd_timescale as f64) / (self.duration_ticks as f64)
        } else if self.first_stts_delta > 0 {
            (self.mdhd_timescale as f64) / (self.first_stts_delta as f64)
        } else {
            0.0
        };
        if val.is_finite() && val > 0.0 && val <= 1000.0 {
            val as f32
        } else {
            0.0
        }
    }

    pub fn is_sample_table_expanded(&self) -> bool {
        self.sample_table.get().is_some()
    }

    #[cfg(test)]
    pub(crate) fn raw_stbl_len(&self) -> usize {
        self.raw_stbl
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .len()
    }

    /// Uniform non-negative DTS shift in `mdhd.timescale` ticks when an `elst`
    /// edit list makes the first sample's DTS negative. Applied consistently across
    /// `build_index`, `remux_init` (`edts`/`elst`), `find_mp4_segment_range`,
    /// `remux_segment`, and `remux_raw_audio`.
    pub fn ts_shift_mdhd(&self) -> i64 {
        if self.sample_count > 0 && self.edit_offset < 0 {
            self.edit_offset.saturating_neg()
        } else {
            0
        }
    }

    /// Matching `elst.media_time` offset in `canonical_timescale` ticks so
    /// presentation time aligns `PTS[0] == 0` after shifting `tfdt` non-negative.
    pub fn media_time_offset_canonical(&self) -> i64 {
        let shift = self.ts_shift_mdhd();
        if shift > 0 && self.mdhd_timescale > 0 {
            rescale_ticks(
                shift,
                1,
                self.mdhd_timescale as u64,
                1,
                self.canonical_timescale() as u64,
            )
            .max(0)
        } else {
            0
        }
    }

    pub fn default_sample_duration_canonical(&self) -> u32 {
        let ts = self.canonical_timescale();
        if self.kind == Mp4TrackKind::Video {
            if let Some(Ok(tbl)) = self.sample_table.get() {
                let n = tbl.samples.len() as u64;
                if n > 0 && self.mdhd_timescale > 0 {
                    let total_mdhd = if tbl.samples.len() >= 2 {
                        tbl.samples
                            .last()
                            .unwrap()
                            .dts
                            .saturating_sub(tbl.samples[0].dts)
                            .max(0) as u64
                            + tbl.last_sample_duration as u64
                    } else {
                        tbl.last_sample_duration as u64
                    };
                    if total_mdhd > 0 {
                        let dur = ((ts as u128) * (total_mdhd as u128))
                            / ((self.mdhd_timescale as u128) * (n as u128));
                        if dur > 0 && dur <= u32::MAX as u128 {
                            return dur as u32;
                        }
                    }
                }
            }
            if self.sample_count > 0 && self.mdhd_timescale > 0 && self.duration_ticks > 0 {
                let dur = ((ts as u128) * (self.duration_ticks as u128))
                    / ((self.mdhd_timescale as u128) * (self.sample_count as u128));
                if dur > 0 && dur <= u32::MAX as u128 {
                    return dur as u32;
                }
            }
            if self.first_stts_delta > 0 && self.mdhd_timescale > 0 {
                let scaled = rescale_ticks(
                    self.first_stts_delta as i64,
                    1,
                    self.mdhd_timescale as u64,
                    1,
                    ts as u64,
                );
                if scaled > 0 && scaled <= u32::MAX as i64 {
                    return scaled as u32;
                }
            }
            0
        } else {
            let first_dur = self
                .sample_table
                .get()
                .and_then(|r| r.as_ref().ok())
                .and_then(|tbl| (!tbl.samples.is_empty()).then(|| tbl.sample_duration_mdhd(0)))
                .unwrap_or(self.first_stts_delta);
            if first_dur > 0 && self.mdhd_timescale > 0 {
                let scaled = rescale_ticks(
                    first_dur as i64,
                    1,
                    self.mdhd_timescale as u64,
                    1,
                    ts as u64,
                );
                if scaled > 0 && scaled <= u32::MAX as i64 {
                    return scaled as u32;
                }
            }
            match self.cmaf_codec {
                Some(Codec::Aac) => 1024,
                Some(Codec::Opus) => 960,
                Some(Codec::Ac3) | Some(Codec::Eac3) => 1536,
                _ => 0,
            }
        }
    }

    pub fn to_track_config(&self, track_id: u32) -> Result<TrackConfig, String> {
        let Some(codec) = self.cmaf_codec else {
            return Err(format!("codec '{}' is not CMAF-muxable", self.codec_name));
        };
        let timescale = self.canonical_timescale();
        let media_time_offset = self.media_time_offset_canonical();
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
            tc.default_sample_duration = self.default_sample_duration_canonical();
            tc.media_time_offset = media_time_offset;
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
            tc.avg_bitrate = self.avg_bitrate;
            tc.max_bitrate = self.max_bitrate;
            tc.default_sample_duration = self.default_sample_duration_canonical();
            tc.media_time_offset = media_time_offset;
            tc.codec_config = self.codec_config.clone();
            Ok(tc)
        }
    }

    fn estimated_heap_bytes(&self) -> usize {
        let raw_stbl_bytes = self
            .raw_stbl
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .len();
        let expanded_bytes = self
            .sample_table
            .get()
            .and_then(|r| r.as_ref().ok())
            .map_or(0, Mp4SampleTable::estimated_heap_bytes);
        std::mem::size_of::<Self>()
            + raw_stbl_bytes
            + expanded_bytes
            + self.codec_config.len()
            + self.raw_audio_config.len()
            + self.dv_config.as_ref().map_or(0, |v| v.len())
            + self.language.len()
            + self.title.len()
            + self.codec_name.len()
            + self.raw_codec_id.len()
    }
}

/// Parsed ISO-BMFF container metadata and per-sample index cached in RAM.
#[derive(Debug)]
pub struct ParsedMp4 {
    pub file_size: u64,
    pub movie_timescale: u32,
    pub duration_ms: i64,
    pub tracks: Vec<Mp4Track>,
    pub chapters: Vec<ProbeChapterFact>,
    pub has_qt_chap_track: bool,
    pub has_skipped_auxiliary_track: bool,
}

impl ParsedMp4 {
    /// Parses an ISO-BMFF file's `moov` atom via `pread` without reading `mdat`,
    /// retaining `raw_stbl` for lazy sample-table expansion in `build_index`/`remux`/`analyze_video`.
    pub fn parse<S: PreadSource + ?Sized>(file: &S, file_size: u64) -> Result<Self, Mp4Error> {
        Self::parse_inner(file, file_size, true)
    }

    /// Header-only ISO-BMFF parse for `probe`: validates `stbl` headers and
    /// extracts `first_sample_extent` in O(1) without cloning multi-MiB `raw_stbl`
    /// byte arrays per track.
    pub fn parse_for_probe<S: PreadSource + ?Sized>(
        file: &S,
        file_size: u64,
    ) -> Result<Self, Mp4Error> {
        Self::parse_inner(file, file_size, false)
    }

    fn parse_inner<S: PreadSource + ?Sized>(
        file: &S,
        file_size: u64,
        retain_stbl: bool,
    ) -> Result<Self, Mp4Error> {
        let mut pos = 0u64;
        let mut saw_ftyp = false;
        let mut moov_range: Option<(u64, usize)> = None;
        let mut box_count = 0usize;

        while pos + 8 <= file_size {
            box_count += 1;
            if box_count > MAX_TOP_LEVEL_BOXES {
                return Err(Mp4Error::Unsupported("too many top-level boxes"));
            }
            let mut hdr = [0u8; 8];
            read_exact_at(file, pos, &mut hdr)?;
            let sz32 = u32::from_be_bytes([hdr[0], hdr[1], hdr[2], hdr[3]]);
            let fourcc = [hdr[4], hdr[5], hdr[6], hdr[7]];
            let (box_size, hdr_len) = if sz32 == 1 {
                if pos + 16 > file_size {
                    return Err(Mp4Error::Invalid("truncated 64-bit box header"));
                }
                let mut ext = [0u8; 8];
                read_exact_at(file, pos + 8, &mut ext)?;
                let sz64 = u64::from_be_bytes(ext);
                if sz64 < 16 {
                    return Err(Mp4Error::Invalid("invalid 64-bit box size"));
                }
                (sz64, 16u64)
            } else if sz32 == 0 {
                (file_size - pos, 8u64)
            } else {
                if sz32 < 8 {
                    return Err(Mp4Error::Invalid("box size < 8"));
                }
                (sz32 as u64, 8u64)
            };

            let end = pos
                .checked_add(box_size)
                .ok_or(Mp4Error::Invalid("box offset overflow"))?;
            if end > file_size {
                return Err(Mp4Error::Invalid("box extends past EOF"));
            }

            match &fourcc {
                b"ftyp" => saw_ftyp = true,
                b"moof" => return Err(Mp4Error::Unsupported("fragmented mp4 (moof)")),
                b"moov" => {
                    if moov_range.is_some() {
                        return Err(Mp4Error::Unsupported("multiple moov boxes"));
                    }
                    let body_len = (box_size - hdr_len) as usize;
                    if body_len > MAX_MOOV_BYTES {
                        return Err(Mp4Error::Unsupported("moov exceeds size cap"));
                    }
                    moov_range = Some((pos + hdr_len, body_len));
                    // Fast-start MP4 (`ftyp` + `moov` before `mdat`): stop immediately
                    // instead of seeking past multi-GB `mdat` or reading trailing boxes.
                    // Fragmented MP4s are still rejected inside `parse_moov` via `mvex`.
                    if saw_ftyp {
                        break;
                    }
                }
                _ => {}
            }

            pos = end;
        }

        if !saw_ftyp {
            return Err(Mp4Error::Unsupported("missing ftyp box"));
        }
        let Some((moov_off, moov_len)) = moov_range else {
            return Err(Mp4Error::Unsupported("missing moov box"));
        };

        let moov_bytes = read_range_at(file, moov_off, moov_len)?;
        parse_moov(&moov_bytes, file_size, retain_stbl)
    }

    pub fn estimated_heap_bytes(&self) -> usize {
        std::mem::size_of::<Self>()
            + self
                .tracks
                .iter()
                .map(Mp4Track::estimated_heap_bytes)
                .sum::<usize>()
            + self
                .chapters
                .iter()
                .map(|c| std::mem::size_of::<ProbeChapterFact>() + c.title.len())
                .sum::<usize>()
    }

    pub fn find_track(&self, stream_index: i32, fallback_kind: Mp4TrackKind) -> Option<&Mp4Track> {
        if stream_index >= 0 {
            return self.tracks.iter().find(|t| t.stream_index == stream_index);
        }
        self.tracks.iter().find(|t| t.kind == fallback_kind)
    }

    /// Builds a `BuildIndexResult` directly from the cached `moov` sample tables.
    /// Returns `None` if keyframe tables are empty/suspect so caller falls back to FFmpeg.
    pub fn build_index(&self, spec: &BuildIndexSpec) -> Option<BuildIndexResult> {
        let grid_ms = if spec.grid_ms > 0 {
            spec.grid_ms
        } else {
            DEFAULT_GRID_MS
        };
        let mut duration_ms = self.duration_ms;

        let chosen_video = if spec.video_stream_index >= 0 {
            self.tracks
                .iter()
                .find(|t| t.stream_index == spec.video_stream_index && t.kind == Mp4TrackKind::Video)
        } else {
            self.tracks.iter().find(|t| t.kind == Mp4TrackKind::Video)
        };

        let video_idx = chosen_video.map_or(-1, |t| t.stream_index);
        let video_track = chosen_video.map(|vt| {
            let timescale = vt.canonical_timescale();
            let dur_ticks = if vt.duration_ticks > 0 && vt.mdhd_timescale > 0 {
                rescale_ticks(
                    vt.duration_ticks.min(i64::MAX as u64) as i64,
                    1,
                    vt.mdhd_timescale as u64,
                    1,
                    timescale as u64,
                )
                .max(0) as u64
            } else if duration_ms > 0 {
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
                default_sample_duration: vt.default_sample_duration_canonical(),
            }
        });

        let mut audio_tracks = Vec::new();
        let mut subtitle_tracks = Vec::new();
        for t in &self.tracks {
            match t.kind {
                Mp4TrackKind::Audio => {
                    if !spec.audio_stream_indices.is_empty()
                        && !spec.audio_stream_indices.contains(&t.stream_index)
                    {
                        continue;
                    }
                    let timescale = t.canonical_timescale();
                    audio_tracks.push(IndexAudioTrack {
                        stream_index: t.stream_index,
                        codec: t.codec_name.clone(),
                        codec_id: t.raw_codec_id.clone(),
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
                Mp4TrackKind::Subtitle => {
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
            let Ok(tbl) = vt.sample_table() else {
                return None;
            };
            if tbl.samples.is_empty() || vt.mdhd_timescale == 0 {
                return None;
            }
            total_video_samples = tbl.samples.len().min(i32::MAX as usize) as i32;
            let target_ts = vt.canonical_timescale() as u64;
            let mdhd_ts = vt.mdhd_timescale as u64;

            // Match remux.rs: shift uniformly when elst produces a negative first DTS.
            let ts_shift = vt.ts_shift_mdhd();

            let push_kf = |idx: usize, kfs: &mut Vec<IndexKeyframe>| {
                let s = &tbl.samples[idx];
                let norm_ts = s.dts.saturating_add(ts_shift);
                let time_ms = rescale_ticks(norm_ts, 1, mdhd_ts, 1, 1000).max(0);
                let scaled_ts = rescale_ticks(norm_ts, 1, mdhd_ts, 1, target_ts);
                kfs.push(IndexKeyframe {
                    sample_index: idx as i32,
                    pts: scaled_ts,
                    dts: scaled_ts,
                    time_ms,
                    offset: s.offset as i64,
                });
            };

            if tbl.all_keyframes {
                keyframes.reserve(tbl.samples.len());
                for idx in 0..tbl.samples.len() {
                    push_kf(idx, &mut keyframes);
                }
            } else {
                keyframes.reserve(tbl.keyframe_indices.len());
                for &kf_idx in &tbl.keyframe_indices {
                    let idx = kf_idx as usize;
                    if idx < tbl.samples.len() {
                        push_kf(idx, &mut keyframes);
                    }
                }
            }

            if keyframes.is_empty() || (keyframes.len() == 1 && duration_ms > grid_ms) {
                return None;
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
            container: "mp4".to_string(),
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

    /// Builds a standalone CMAF `ftyp` + `moov` init segment directly from `ParsedMp4`.
    pub fn remux_init(
        &self,
        file: &File,
        spec: &RemuxInitSpec,
    ) -> Result<(Vec<u8>, RemuxInitResult), FastRemuxError> {
        let Some(track) = self.find_track(spec.stream_index, Mp4TrackKind::Video) else {
            return Err(FastRemuxError::Fallback);
        };
        let cfg = track
            .to_track_config(spec.track_id)
            .map_err(|e| FastRemuxError::Job(JobResult::error("unsupported", true, e)))?;

        let init_bytes = match build_init_segment_with_fallback(&cfg, None) {
            Ok(b) => b,
            Err(_) => {
                // Lazy codec config extraction from sample 0 via pread.
                let first_pkt = if let Some(s0) = track
                    .sample_table()
                    .ok()
                    .and_then(|tbl| tbl.samples.first())
                {
                    if s0.size > 0 && (s0.size as usize) <= MAX_GBRA_PACKET_BYTES {
                        read_range_at(file, s0.offset, s0.size as usize).ok()
                    } else {
                        None
                    }
                } else {
                    None
                };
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

    /// Remuxes a single `[start_ms, end_ms)` CMAF media segment (`styp`+`moof`+`mdat`)
    /// directly via binary-searched sample indices and coalesced `pread`.
    pub fn remux_segment<W: Write>(
        &self,
        file: &File,
        spec: &RemuxSegmentSpec,
        sink: &mut W,
        arena_offset: u64,
        cancel: &Arc<CancelState>,
    ) -> Result<RemuxSegmentResult, FastRemuxError> {
        let Some(track) = self.find_track(spec.stream_index, Mp4TrackKind::Video) else {
            return Err(FastRemuxError::Fallback);
        };
        let tbl = track.sample_table().map_err(|_| FastRemuxError::Fallback)?;
        if track.mdhd_timescale == 0 || tbl.samples.is_empty() {
            return Err(FastRemuxError::Fallback);
        }
        let cfg = track
            .to_track_config(spec.track_id)
            .map_err(|e| FastRemuxError::Job(JobResult::error("unsupported", true, e)))?;

        let is_video = cfg.codec.is_video();
        let timescale = cfg.timescale;
        let mdhd_ts = track.mdhd_timescale as u64;
        let target_ts = timescale as u64;
        let include_styp = spec.include_styp.unwrap_or(true);

        let mut writer = StandaloneSegmentWriter::new(cfg, spec.sequence_number, include_styp)
            .map_err(|e| FastRemuxError::Job(JobResult::error("invalid_request", false, e)))?;

        let (range_start, range_end, next_dts) = find_mp4_segment_range(
            track,
            tbl,
            is_video,
            spec.start_ms,
            spec.end_ms,
            spec.is_last_segment,
            target_ts,
        );

        if range_start >= range_end {
            return Err(FastRemuxError::Job(JobResult::error(
                "segment_empty",
                true,
                "remux_segment matched zero samples",
            )));
        }

        let extents: Vec<(u64, u32)> = tbl.samples[range_start..range_end]
            .iter()
            .map(|s| (s.offset, s.size))
            .collect();
        let mut scratch = Vec::new();
        let mut kf_cursor = if tbl.all_keyframes {
            0usize
        } else {
            tbl.keyframe_indices
                .partition_point(|&k| (k as usize) < range_start)
        };

        let ts_shift = track.ts_shift_mdhd();
        let mut cancel_hit = false;
        let read_res = read_coalesced_extents(file, &extents, &mut scratch, |rel_idx, data| {
            if (rel_idx & 63) == 0 && cancel.is_canceled_or_shutdown() {
                cancel_hit = true;
                return Err(std::io::Error::new(
                    std::io::ErrorKind::Interrupted,
                    "canceled",
                ));
            }
            if data.is_empty() {
                return Ok(());
            }
            let abs_idx = range_start + rel_idx;
            let s = &tbl.samples[abs_idx];
            let is_key = if tbl.all_keyframes {
                true
            } else {
                while kf_cursor < tbl.keyframe_indices.len()
                    && (tbl.keyframe_indices[kf_cursor] as usize) < abs_idx
                {
                    kf_cursor += 1;
                }
                kf_cursor < tbl.keyframe_indices.len()
                    && (tbl.keyframe_indices[kf_cursor] as usize) == abs_idx
            };

            let raw_dts = s.dts.saturating_add(ts_shift);
            let raw_pts = raw_dts.saturating_add(s.pts_offset as i64);
            let raw_dur = tbl.sample_duration_mdhd(abs_idx) as i64;
            let scaled_dts = rescale_ticks(raw_dts, 1, mdhd_ts, 1, target_ts);
            let scaled_pts = rescale_ticks(raw_pts, 1, mdhd_ts, 1, target_ts);
            let scaled_dur = if raw_dur > 0 {
                rescale_ticks(raw_dur, 1, mdhd_ts, 1, target_ts).clamp(0, u32::MAX as i64) as u32
            } else {
                0
            };

            writer.push_sample(
                SampleInput {
                    dts: scaled_dts,
                    pts: scaled_pts,
                    duration: scaled_dur,
                    is_keyframe: is_key,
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

    /// Remuxes a `[start_ms, end_ms)` raw audio segment directly into a single
    /// contiguous GBRA v1 buffer written with ONE `write_all` syscall.
    pub fn remux_raw_audio<W: Write>(
        &self,
        file: &File,
        spec: &RemuxRawAudioSpec,
        sink: &mut W,
        arena_offset: u64,
        cancel: &Arc<CancelState>,
    ) -> Result<RemuxRawAudioResult, FastRemuxError> {
        let Some(track) = self.find_track(spec.stream_index, Mp4TrackKind::Audio) else {
            return Err(FastRemuxError::Fallback);
        };
        let tbl = track.sample_table().map_err(|_| FastRemuxError::Fallback)?;
        if track.mdhd_timescale == 0 || tbl.samples.is_empty() {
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

        let mdhd_ts = track.mdhd_timescale as u64;
        let target_ts = timescale as u64;
        let (range_start, range_end, has_next_dts) = find_mp4_segment_range(
            track,
            tbl,
            false,
            spec.start_ms,
            spec.end_ms,
            spec.is_last_segment,
            target_ts,
        );
        // Keep next_dts on the same unshifted presentation timeline as scaled_dts below
        // so the last packet's delta doesn't pick up track.ts_shift_mdhd().
        let next_dts = has_next_dts.and_then(|_| {
            tbl.samples
                .get(range_end)
                .map(|s| rescale_ticks(s.dts, 1, mdhd_ts, 1, target_ts))
        });

        let default_dur = {
            let d = track.default_sample_duration_canonical();
            if d > 0 { d } else { 1536 }
        };

        // GBRA v1 carries presentation-aligned timestamps directly (no moov/elst box),
        // matching FFmpeg av_read_frame on edit-listed audio tracks; negative priming
        // timestamps on segment 0 are clamped to 0 in GbraV1Builder::finish_into.
        // Pre-validate caps and collect extents so any error returns before reading payloads.
        let mut selected: Vec<(usize, i64, u32)> =
            Vec::with_capacity(range_end.saturating_sub(range_start));
        let mut total_payload_bytes: usize = 0;

        for idx in range_start..range_end {
            let s = &tbl.samples[idx];
            if s.size == 0 {
                continue;
            }
            if selected.len() >= MAX_GBRA_SAMPLES {
                return Err(FastRemuxError::Job(JobResult::error(
                    "too_many_samples",
                    true,
                    "GBRA segment exceeds sample limit",
                )));
            }
            if (s.size as usize) > MAX_GBRA_PACKET_BYTES {
                return Err(FastRemuxError::Job(JobResult::error(
                    "packet_too_large",
                    true,
                    "GBRA packet exceeds 4 MiB cap",
                )));
            }
            let scaled_dts = rescale_ticks(s.dts, 1, mdhd_ts, 1, target_ts);
            let raw_dur = tbl.sample_duration_mdhd(idx) as i64;
            let scaled_dur = if raw_dur > 0 {
                rescale_ticks(raw_dur, 1, mdhd_ts, 1, target_ts).clamp(0, u32::MAX as i64) as u32
            } else {
                0
            };
            total_payload_bytes = total_payload_bytes
                .checked_add(8)
                .and_then(|v| v.checked_add(s.size as usize))
                .ok_or(FastRemuxError::Fallback)?;
            selected.push((idx, scaled_dts, scaled_dur));
        }

        if selected.is_empty() {
            return Err(FastRemuxError::Job(JobResult::error(
                "segment_empty",
                true,
                "remux_raw_audio matched zero packets",
            )));
        }

        let mut builder = GbraV1Builder::new(
            gbra_cid,
            channels,
            sample_rate,
            timescale,
            default_dur,
            codec_config,
            total_payload_bytes,
        )
        .map_err(|_| FastRemuxError::Fallback)?;

        let extents: Vec<(u64, u32)> = selected
            .iter()
            .map(|&(idx, _, _)| (tbl.samples[idx].offset, tbl.samples[idx].size))
            .collect();
        let mut scratch = Vec::new();
        let mut cancel_hit = false;
        let mut push_err: Option<GbraPushError> = None;
        let read_res = read_coalesced_extents(file, &extents, &mut scratch, |rel_idx, data| {
            if (rel_idx & 63) == 0 && cancel.is_canceled_or_shutdown() {
                cancel_hit = true;
                return Err(std::io::Error::new(
                    std::io::ErrorKind::Interrupted,
                    "canceled",
                ));
            }
            let (_, dts, raw_dur) = selected[rel_idx];
            if let Err(e) = builder.push_packet(dts, raw_dur, data) {
                push_err = Some(e);
                return Err(std::io::Error::new(
                    std::io::ErrorKind::InvalidData,
                    "gbra limit exceeded",
                ));
            }
            Ok(())
        });

        if cancel_hit || cancel.is_canceled_or_shutdown() {
            return Err(FastRemuxError::Canceled);
        }
        if let Some(e) = push_err {
            return Err(match e {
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
            });
        }
        if let Err(e) = read_res {
            return Err(FastRemuxError::Write(e));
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
}

/// Binary-searches the exact `[start_idx..end_idx)` sample range matching
/// `remux.rs`'s segment boundary rules verbatim.
fn find_mp4_segment_range(
    track: &Mp4Track,
    tbl: &Mp4SampleTable,
    is_video: bool,
    start_ms: i64,
    end_ms: i64,
    is_last_segment: bool,
    target_ts: u64,
) -> (usize, usize, Option<i64>) {
    let mdhd_ts = track.mdhd_timescale.max(1) as u64;
    let ts_shift = track.ts_shift_mdhd();
    let has_end = end_ms > start_ms && !is_last_segment;
    let norm_dts = |s: &Mp4Sample| -> i64 { s.dts.saturating_add(ts_shift) };
    // Movie-timeline PTS (after elst) aligns audio windows with video presentation time.
    let sample_pts_ms = |s: &Mp4Sample| -> i64 {
        let pts = s.dts.saturating_add(s.pts_offset as i64);
        rescale_ticks(pts, 1, mdhd_ts, 1, 1000)
    };
    let sample_dts_ms = |s: &Mp4Sample| -> i64 { rescale_ticks(norm_dts(s), 1, mdhd_ts, 1, 1000) };

    if is_video {
        // Locate the first keyframe matching build_index's shifted DTS timeline
        // (`start_ms == 0 || dts_ms >= start_ms - 50`).
        let start_idx = if tbl.all_keyframes {
            let target_dts = rescale_ticks((start_ms - 500).max(0), 1, 1000, 1, mdhd_ts);
            let mut pos = tbl.samples.partition_point(|s| norm_dts(s) < target_dts);
            pos = pos.saturating_sub(16);
            while pos < tbl.samples.len() {
                if start_ms <= 0 || sample_dts_ms(&tbl.samples[pos]) >= start_ms - 50 {
                    break;
                }
                pos += 1;
            }
            pos
        } else {
            let target_dts = rescale_ticks((start_ms - 500).max(0), 1, 1000, 1, mdhd_ts);
            let mut kf_pos = tbl.keyframe_indices.partition_point(|&k| {
                let idx = k as usize;
                idx < tbl.samples.len() && norm_dts(&tbl.samples[idx]) < target_dts
            });
            kf_pos = kf_pos.saturating_sub(4);
            let mut found = tbl.samples.len();
            while kf_pos < tbl.keyframe_indices.len() {
                let idx = tbl.keyframe_indices[kf_pos] as usize;
                if idx < tbl.samples.len()
                    && (start_ms <= 0 || sample_dts_ms(&tbl.samples[idx]) >= start_ms - 50)
                {
                    found = idx;
                    break;
                }
                kf_pos += 1;
            }
            found
        };

        if start_idx >= tbl.samples.len() {
            return (tbl.samples.len(), tbl.samples.len(), None);
        }

        if !has_end {
            return (start_idx, tbl.samples.len(), None);
        }

        // Scan forward from start_idx + 1 for next keyframe at/past end_ms - 5
        // or DTS past end_ms + 2000.
        let mut kf_cursor = if tbl.all_keyframes {
            0usize
        } else {
            tbl.keyframe_indices
                .partition_point(|&k| (k as usize) <= start_idx)
        };
        let mut end_idx = tbl.samples.len();
        let mut next_dts = None;
        for i in (start_idx + 1)..tbl.samples.len() {
            let is_key = if tbl.all_keyframes {
                true
            } else {
                while kf_cursor < tbl.keyframe_indices.len()
                    && (tbl.keyframe_indices[kf_cursor] as usize) < i
                {
                    kf_cursor += 1;
                }
                kf_cursor < tbl.keyframe_indices.len()
                    && (tbl.keyframe_indices[kf_cursor] as usize) == i
            };
            let s = &tbl.samples[i];
            if (is_key && sample_dts_ms(s) >= end_ms - 5) || sample_dts_ms(s) >= end_ms + 2_000 {
                end_idx = i;
                next_dts = Some(rescale_ticks(norm_dts(s), 1, mdhd_ts, 1, target_ts));
                break;
            }
        }
        (start_idx, end_idx, next_dts)
    } else {
        // Audio: match [start_ms - 2, end_ms - 2) on movie presentation time.
        let target_dts = rescale_ticks((start_ms - 500).max(0), 1, 1000, 1, mdhd_ts);
        let mut start_idx = tbl.samples.partition_point(|s| norm_dts(s) < target_dts);
        start_idx = start_idx.saturating_sub(8);
        while start_idx < tbl.samples.len() {
            if start_ms <= 0 || sample_pts_ms(&tbl.samples[start_idx]) >= start_ms - 2 {
                break;
            }
            start_idx += 1;
        }
        if start_idx >= tbl.samples.len() {
            return (tbl.samples.len(), tbl.samples.len(), None);
        }
        if !has_end {
            return (start_idx, tbl.samples.len(), None);
        }
        let mut end_idx = tbl.samples.len();
        let mut next_dts = None;
        for i in start_idx..tbl.samples.len() {
            let s = &tbl.samples[i];
            if sample_pts_ms(s) >= end_ms - 2 {
                end_idx = i;
                next_dts = Some(rescale_ticks(norm_dts(s), 1, mdhd_ts, 1, target_ts));
                break;
            }
        }
        (start_idx, end_idx, next_dts)
    }
}

// ---------------------------------------------------------------------------
// ISO-BMFF in-memory `moov` box parser
// ---------------------------------------------------------------------------

struct ChildBox<'a> {
    fourcc: [u8; 4],
    body: &'a [u8],
}

fn iter_boxes(mut data: &[u8]) -> Result<Vec<ChildBox<'_>>, Mp4Error> {
    let mut out = Vec::new();
    while data.len() >= 8 {
        let sz32 = u32::from_be_bytes([data[0], data[1], data[2], data[3]]);
        let fourcc = [data[4], data[5], data[6], data[7]];
        let (box_size, hdr_len) = if sz32 == 1 {
            if data.len() < 16 {
                return Err(Mp4Error::Invalid("truncated 64-bit child box"));
            }
            let sz64 = u64::from_be_bytes(data[8..16].try_into().unwrap());
            if sz64 < 16 || sz64 > data.len() as u64 {
                return Err(Mp4Error::Invalid("invalid 64-bit child box size"));
            }
            (sz64 as usize, 16usize)
        } else if sz32 == 0 {
            (data.len(), 8usize)
        } else {
            let sz = sz32 as usize;
            if sz < 8 || sz > data.len() {
                return Err(Mp4Error::Invalid("invalid child box size"));
            }
            (sz, 8usize)
        };
        out.push(ChildBox {
            fourcc,
            body: &data[hdr_len..box_size],
        });
        data = &data[box_size..];
    }
    Ok(out)
}

fn read_u16_be(b: &[u8], off: usize) -> Option<u16> {
    let s = b.get(off..off + 2)?;
    Some(u16::from_be_bytes([s[0], s[1]]))
}

fn read_u32_be(b: &[u8], off: usize) -> Option<u32> {
    let s = b.get(off..off + 4)?;
    Some(u32::from_be_bytes([s[0], s[1], s[2], s[3]]))
}

fn read_i32_be(b: &[u8], off: usize) -> Option<i32> {
    let s = b.get(off..off + 4)?;
    Some(i32::from_be_bytes([s[0], s[1], s[2], s[3]]))
}

fn read_u64_be(b: &[u8], off: usize) -> Option<u64> {
    let s = b.get(off..off + 8)?;
    Some(u64::from_be_bytes([
        s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7],
    ]))
}

fn read_i64_be(b: &[u8], off: usize) -> Option<i64> {
    let s = b.get(off..off + 8)?;
    Some(i64::from_be_bytes([
        s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7],
    ]))
}

fn decode_iso639_lang(packed: u16) -> String {
    let c0 = (((packed >> 10) & 0x1F) as u8).wrapping_add(0x60);
    let c1 = (((packed >> 5) & 0x1F) as u8).wrapping_add(0x60);
    let c2 = ((packed & 0x1F) as u8).wrapping_add(0x60);
    if c0.is_ascii_lowercase() && c1.is_ascii_lowercase() && c2.is_ascii_lowercase() {
        let s = [c0, c1, c2];
        if let Ok(lang) = std::str::from_utf8(&s) {
            return normalize_lang(lang);
        }
    }
    String::new()
}

fn parse_moov(moov_body: &[u8], file_size: u64, retain_stbl: bool) -> Result<ParsedMp4, Mp4Error> {
    let children = iter_boxes(moov_body)?;
    let mut movie_timescale = 0u32;
    let mut movie_duration = 0u64;
    let mut trak_bodies: Vec<&[u8]> = Vec::new();
    let mut chpl_body: Option<&[u8]> = None;

    for c in children {
        match &c.fourcc {
            b"mvex" => return Err(Mp4Error::Unsupported("fragmented mp4 (mvex)")),
            b"cmov" => return Err(Mp4Error::Unsupported("compressed moov")),
            b"mvhd" => {
                let (ts, dur) = parse_mvhd(c.body)?;
                movie_timescale = ts;
                movie_duration = dur;
            }
            b"trak" => trak_bodies.push(c.body),
            b"udta" => {
                if chpl_body.is_none() {
                    if let Ok(uc_list) = iter_boxes(c.body) {
                        for uc in uc_list {
                            if &uc.fourcc == b"chpl" {
                                chpl_body = Some(uc.body);
                                break;
                            }
                        }
                    }
                }
            }
            _ => {}
        }
    }

    let mut duration_ms = if movie_timescale > 0 && movie_duration > 0 {
        rescale_ticks(
            movie_duration.min(i64::MAX as u64) as i64,
            1,
            movie_timescale as u64,
            1,
            1000,
        )
    } else {
        0
    };

    let mut tracks = Vec::with_capacity(trak_bodies.len());
    let mut has_qt_chap_track = false;
    let mut has_skipped_auxiliary_track = false;
    for (ordinal, body) in trak_bodies.into_iter().enumerate() {
        let (track, has_chap_ref) = match parse_trak(
            body,
            ordinal as i32,
            movie_timescale,
            file_size,
            retain_stbl,
        ) {
            Ok(v) => v,
            Err(Mp4Error::Unsupported(reason))
                if !reason.contains("encrypt")
                    && !reason.contains("multi-segment")
                    && !reason.contains("empty edit") =>
            {
                // Keep unsupported auxiliary tracks (e.g. cover-art JPEG/PNG video or
                // unused secondary ALAC/LPCM audio) as `Other` placeholders preserving
                // exact `stream_index` parity instead of poisoning the entire MP4.
                has_skipped_auxiliary_track = true;
                (Mp4Track::placeholder_other(ordinal as i32, file_size), false)
            }
            Err(e) => return Err(e),
        };
        has_qt_chap_track |= has_chap_ref;
        if duration_ms == 0 && track.mdhd_timescale > 0 && track.duration_ticks > 0 {
            let t_ms = rescale_ticks(
                track.duration_ticks.min(i64::MAX as u64) as i64,
                1,
                track.mdhd_timescale as u64,
                1,
                1000,
            );
            duration_ms = duration_ms.max(t_ms);
        }
        tracks.push(track);
    }

    let has_playable_av = tracks
        .iter()
        .any(|t| matches!(t.kind, Mp4TrackKind::Video | Mp4TrackKind::Audio));
    if tracks.is_empty() || !has_playable_av {
        return Err(Mp4Error::Unsupported("moov has no supported A/V tracks"));
    }

    let chapters = chpl_body
        .map(|b| parse_chpl_chapters(b, duration_ms))
        .unwrap_or_default();

    Ok(ParsedMp4 {
        file_size,
        movie_timescale,
        duration_ms,
        tracks,
        chapters,
        has_qt_chap_track,
        has_skipped_auxiliary_track,
    })
}

fn parse_chpl_chapters(body: &[u8], duration_ms: i64) -> Vec<ProbeChapterFact> {
    if body.len() < 5 {
        return Vec::new();
    }
    let version = body[0];
    let (count, mut pos) = if version == 1 {
        if body.len() < 9 {
            return Vec::new();
        }
        (read_u32_be(body, 5).unwrap_or(0) as usize, 9usize)
    } else {
        (body[4] as usize, 5usize)
    };
    let count = count.min(4096);
    let mut chapters = Vec::with_capacity(count);
    for _ in 0..count {
        if pos + 9 > body.len() {
            break;
        }
        let start_100ns = read_u64_be(body, pos).unwrap_or(0);
        pos += 8;
        let title_len = body[pos] as usize;
        pos += 1;
        if pos + title_len > body.len() {
            break;
        }
        let title = String::from_utf8_lossy(&body[pos..pos + title_len])
            .trim_end_matches('\0')
            .trim()
            .to_string();
        pos += title_len;
        let start_ms = (start_100ns / 10_000).min(i64::MAX as u64) as i64;
        chapters.push(ProbeChapterFact {
            start_ms,
            end_ms: start_ms,
            title,
        });
    }
    for i in 0..chapters.len() {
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
    chapters
}

fn parse_mvhd(body: &[u8]) -> Result<(u32, u64), Mp4Error> {
    if body.len() < 4 {
        return Err(Mp4Error::Invalid("short mvhd"));
    }
    let version = body[0];
    if version == 0 {
        let ts = read_u32_be(body, 12).ok_or(Mp4Error::Invalid("short mvhd v0"))?;
        let dur = read_u32_be(body, 16).ok_or(Mp4Error::Invalid("short mvhd v0"))? as u64;
        Ok((ts, dur))
    } else if version == 1 {
        let ts = read_u32_be(body, 20).ok_or(Mp4Error::Invalid("short mvhd v1"))?;
        let dur = read_u64_be(body, 24).ok_or(Mp4Error::Invalid("short mvhd v1"))?;
        Ok((ts, dur))
    } else {
        Err(Mp4Error::Unsupported("unsupported mvhd version"))
    }
}

struct ElstEntry {
    segment_duration: u64,
    media_time: i64,
    rate_int: i16,
    rate_frac: i16,
}

fn parse_elst(body: &[u8]) -> Result<Vec<ElstEntry>, Mp4Error> {
    if body.len() < 8 {
        return Err(Mp4Error::Invalid("short elst"));
    }
    let version = body[0];
    let count = read_u32_be(body, 4).unwrap_or(0) as usize;
    if count > 16 {
        return Err(Mp4Error::Unsupported("multi-segment elst"));
    }
    let mut entries = Vec::with_capacity(count);
    let mut pos = 8usize;
    for _ in 0..count {
        let (seg_dur, media_time) = if version == 0 {
            let sd = read_u32_be(body, pos).ok_or(Mp4Error::Invalid("short elst v0"))? as u64;
            let mt = read_i32_be(body, pos + 4).ok_or(Mp4Error::Invalid("short elst v0"))? as i64;
            pos += 8;
            (sd, mt)
        } else if version == 1 {
            let sd = read_u64_be(body, pos).ok_or(Mp4Error::Invalid("short elst v1"))?;
            let mt = read_i64_be(body, pos + 8).ok_or(Mp4Error::Invalid("short elst v1"))?;
            pos += 16;
            (sd, mt)
        } else {
            return Err(Mp4Error::Unsupported("unsupported elst version"));
        };
        let rate_int = read_u16_be(body, pos).ok_or(Mp4Error::Invalid("short elst rate"))? as i16;
        let rate_frac =
            read_u16_be(body, pos + 2).ok_or(Mp4Error::Invalid("short elst rate"))? as i16;
        pos += 4;
        entries.push(ElstEntry {
            segment_duration: seg_dur,
            media_time,
            rate_int,
            rate_frac,
        });
    }
    Ok(entries)
}

fn resolve_elst_offset(
    entries: &[ElstEntry],
    movie_timescale: u32,
    mdhd_timescale: u32,
) -> Result<i64, Mp4Error> {
    if entries.is_empty() || mdhd_timescale == 0 {
        return Ok(0);
    }
    let max_preroll = (mdhd_timescale as i64).saturating_mul(5);
    match entries {
        [e] => {
            if e.rate_int != 1 || e.rate_frac != 0 || e.media_time < 0 {
                return Err(Mp4Error::Unsupported("non-standard single elst"));
            }
            if e.media_time > max_preroll {
                return Err(Mp4Error::Unsupported("elst trims >5s"));
            }
            Ok(-e.media_time)
        }
        [e0, e1] => {
            // Standard empty delay edit followed by normal playback edit.
            if e0.media_time != -1
                || e1.media_time < 0
                || e1.rate_int != 1
                || e1.rate_frac != 0
                || movie_timescale == 0
            {
                return Err(Mp4Error::Unsupported("multi-segment elst"));
            }
            if e1.media_time > max_preroll {
                return Err(Mp4Error::Unsupported("elst trims >5s"));
            }
            let delay = rescale_ticks(
                e0.segment_duration.min(i64::MAX as u64) as i64,
                1,
                movie_timescale as u64,
                1,
                mdhd_timescale as u64,
            );
            Ok(delay.saturating_sub(e1.media_time))
        }
        _ => Err(Mp4Error::Unsupported("multi-segment elst")),
    }
}

fn parse_trak(
    trak_body: &[u8],
    stream_index: i32,
    movie_timescale: u32,
    file_size: u64,
    retain_stbl: bool,
) -> Result<(Mp4Track, bool), Mp4Error> {
    let children = iter_boxes(trak_body)?;
    let mut track_id = (stream_index + 1) as u32;
    let mut tkhd_enabled = true;
    let mut tkhd_disp_w_fp = 0u32;
    let mut tkhd_disp_h_fp = 0u32;
    let mut elst_entries: Vec<ElstEntry> = Vec::new();
    let mut title = String::new();
    let mut mdia_body: Option<&[u8]> = None;
    let mut has_chap_ref = false;

    for c in children {
        match &c.fourcc {
            b"tkhd" => {
                if c.body.len() >= 4 {
                    let version = c.body[0];
                    let flags = u32::from_be_bytes([0, c.body[1], c.body[2], c.body[3]]);
                    tkhd_enabled = (flags & 0x01) != 0;
                    if version == 0 && c.body.len() >= 84 {
                        track_id = read_u32_be(c.body, 12).unwrap_or(track_id);
                        tkhd_disp_w_fp = read_u32_be(c.body, 76).unwrap_or(0);
                        tkhd_disp_h_fp = read_u32_be(c.body, 80).unwrap_or(0);
                    } else if version == 1 && c.body.len() >= 96 {
                        track_id = read_u32_be(c.body, 20).unwrap_or(track_id);
                        tkhd_disp_w_fp = read_u32_be(c.body, 88).unwrap_or(0);
                        tkhd_disp_h_fp = read_u32_be(c.body, 92).unwrap_or(0);
                    }
                }
            }
            b"edts" => {
                for ec in iter_boxes(c.body)? {
                    if &ec.fourcc == b"elst" {
                        elst_entries = parse_elst(ec.body)?;
                    }
                }
            }
            b"tref" => {
                if let Ok(tc_list) = iter_boxes(c.body) {
                    for tc in tc_list {
                        if &tc.fourcc == b"chap" && tc.body.len() >= 4 {
                            has_chap_ref = true;
                        }
                    }
                }
            }
            b"udta" => {
                if let Ok(uc_list) = iter_boxes(c.body) {
                    for uc in uc_list {
                        if &uc.fourcc == b"name" && !uc.body.is_empty() {
                            if let Ok(s) = std::str::from_utf8(uc.body) {
                                title = s.trim_end_matches('\0').trim().to_string();
                            }
                        }
                    }
                }
            }
            b"mdia" => mdia_body = Some(c.body),
            _ => {}
        }
    }

    let Some(mdia) = mdia_body else {
        return Err(Mp4Error::Invalid("trak missing mdia"));
    };

    let mut mdhd_timescale = 0u32;
    let mut mdhd_duration = 0u64;
    let mut language = String::new();
    let mut kind = Mp4TrackKind::Other;
    let mut minf_body: Option<&[u8]> = None;

    for mc in iter_boxes(mdia)? {
        match &mc.fourcc {
            b"mdhd" => {
                if mc.body.len() < 4 {
                    return Err(Mp4Error::Invalid("short mdhd"));
                }
                let v = mc.body[0];
                if v == 0 && mc.body.len() >= 22 {
                    mdhd_timescale = read_u32_be(mc.body, 12).unwrap_or(0);
                    mdhd_duration = read_u32_be(mc.body, 16).unwrap_or(0) as u64;
                    language = decode_iso639_lang(read_u16_be(mc.body, 20).unwrap_or(0));
                } else if v == 1 && mc.body.len() >= 34 {
                    mdhd_timescale = read_u32_be(mc.body, 20).unwrap_or(0);
                    mdhd_duration = read_u64_be(mc.body, 24).unwrap_or(0);
                    language = decode_iso639_lang(read_u16_be(mc.body, 32).unwrap_or(0));
                } else {
                    return Err(Mp4Error::Unsupported("unsupported mdhd version"));
                }
            }
            b"hdlr" => {
                if mc.body.len() >= 12 {
                    let ht = &mc.body[8..12];
                    kind = match ht {
                        b"vide" => Mp4TrackKind::Video,
                        b"soun" => Mp4TrackKind::Audio,
                        b"subt" | b"sbtl" | b"text" | b"clcp" => Mp4TrackKind::Subtitle,
                        _ => Mp4TrackKind::Other,
                    };
                }
            }
            b"minf" => minf_body = Some(mc.body),
            _ => {}
        }
    }

    let mut track = Mp4Track {
        stream_index,
        track_id,
        kind,
        codec_name: String::new(),
        raw_codec_id: String::new(),
        cmaf_codec: None,
        raw_audio_codec_id: GBRA_CODEC_UNKNOWN,
        is_text_subtitle: false,
        mdhd_timescale,
        duration_ticks: mdhd_duration,
        language,
        title,
        is_default: tkhd_enabled,
        is_forced: false,
        width: 0,
        height: 0,
        bit_depth: 8,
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
        sample_rate: 0,
        channels: 0,
        sample_size: 16,
        avg_bitrate: 0,
        max_bitrate: 0,
        codec_config: Vec::new(),
        raw_audio_config: Vec::new(),
        edit_offset: 0,
        file_size,
        sample_count: 0,
        first_stts_delta: 0,
        first_sample_extent: None,
        is_vfr: false,
        raw_stbl: Mutex::new(Vec::new()),
        sample_table: OnceLock::new(),
    };

    // Non-media helper tracks (tmcd, hint, meta) only need their stream_index slot preserved.
    if kind == Mp4TrackKind::Other {
        return Ok((track, has_chap_ref));
    }

    // Sparse subtitle/chapter tracks frequently carry multi-segment or empty-lead edit
    // lists; don't let a subtitle track's `elst` reject the entire MP4 container.
    let edit_offset = if kind == Mp4TrackKind::Subtitle {
        resolve_elst_offset(&elst_entries, movie_timescale, mdhd_timescale).unwrap_or(0)
    } else {
        resolve_elst_offset(&elst_entries, movie_timescale, mdhd_timescale)?
    };
    track.edit_offset = edit_offset;

    let Some(minf) = minf_body else {
        return Err(Mp4Error::Invalid("mdia missing minf"));
    };
    let mut stbl_body: Option<&[u8]> = None;
    for c in iter_boxes(minf)? {
        if &c.fourcc == b"stbl" {
            stbl_body = Some(c.body);
            break;
        }
    }
    let Some(stbl) = stbl_body else {
        return Err(Mp4Error::Invalid("minf missing stbl"));
    };

    let mut stsd_body: Option<&[u8]> = None;
    let mut stts_body: Option<&[u8]> = None;
    let mut stsc_body: Option<&[u8]> = None;
    let mut stsz_body: Option<&[u8]> = None;
    let mut stz2_body: Option<&[u8]> = None;
    let mut stco_body: Option<&[u8]> = None;
    let mut co64_body: Option<&[u8]> = None;

    for c in iter_boxes(stbl)? {
        match &c.fourcc {
            b"stsd" => stsd_body = Some(c.body),
            b"stts" => stts_body = Some(c.body),
            b"stsc" => stsc_body = Some(c.body),
            b"stsz" => stsz_body = Some(c.body),
            b"stz2" => stz2_body = Some(c.body),
            b"stco" => stco_body = Some(c.body),
            b"co64" => co64_body = Some(c.body),
            _ => {}
        }
    }

    let Some(stsd) = stsd_body else {
        return Err(Mp4Error::Invalid("stbl missing stsd"));
    };
    let sample_count_hint = stsz_body
        .and_then(|b| read_u32_be(b, 8))
        .or_else(|| stz2_body.and_then(|b| read_u32_be(b, 8)))
        .unwrap_or(u32::MAX);
    parse_stsd(stsd, &mut track, sample_count_hint)?;

    // Derive SAR from tkhd display dimensions if `pasp` was absent and display width differs.
    if track.kind == Mp4TrackKind::Video
        && track.pixel_aspect.is_none()
        && track.width > 0
        && track.height > 0
        && tkhd_disp_w_fp > 0
        && tkhd_disp_h_fp > 0
    {
        let disp_w = (tkhd_disp_w_fp >> 16) as u64;
        let disp_h = (tkhd_disp_h_fp >> 16) as u64;
        if disp_w > 0 && disp_h > 0 && (disp_w != track.width as u64 || disp_h != track.height as u64)
        {
            let num = disp_w * (track.height as u64);
            let den = disp_h * (track.width as u64);
            let g = gcd_u64(num, den).max(1);
            let sn = (num / g).min(u32::MAX as u64) as u32;
            let sd = (den / g).min(u32::MAX as u64) as u32;
            if sn > 0 && sd > 0 && sn != sd {
                track.pixel_aspect = Some([sn, sd]);
            }
        }
    }

    // Subtitle and cover-art (`Other`) tracks don't need full sample tables expanded.
    if matches!(track.kind, Mp4TrackKind::Subtitle | Mp4TrackKind::Other) {
        return Ok((track, has_chap_ref));
    }

    // Validate required sample-table headers in O(1), extract sample 0 extent
    // for probe-only HDR10+ SEI inspection, and optionally retain raw `stbl`
    // bytes so `Vec<Mp4Sample>` is expanded lazily via `OnceLock` on first access.
    let (sample_count, first_stts_delta, first_sample_extent) = validate_stbl_headers(
        stts_body,
        stsc_body,
        stsz_body,
        stz2_body,
        stco_body,
        co64_body,
        file_size,
    )?;
    track.sample_count = sample_count;
    track.first_stts_delta = first_stts_delta;
    track.first_sample_extent = first_sample_extent;
    if track.kind == Mp4TrackKind::Video {
        track.is_vfr = stts_indicates_vfr(
            stts_body,
            track.mdhd_timescale,
            track.duration_ticks,
            sample_count,
        );
    }
    if retain_stbl {
        track.raw_stbl = Mutex::new(stbl.to_vec());
    }

    Ok((track, has_chap_ref))
}

/// Checks in O(stts entries) whether an MP4 video track's `stts` box indicates VFR,
/// matching `probe::detect_vfr`'s >5% divergence / >120 fps threshold while ignoring
/// a trailing single-sample trim delta at EOF.
fn stts_indicates_vfr(
    stts_body: Option<&[u8]>,
    mdhd_timescale: u32,
    duration_ticks: u64,
    sample_count: u32,
) -> bool {
    let Some(stts) = stts_body else {
        return false;
    };
    if stts.len() < 8 || mdhd_timescale == 0 || sample_count < 2 {
        return false;
    }
    let entry_count = read_u32_be(stts, 4).unwrap_or(0) as usize;
    if entry_count <= 1 {
        return false;
    }
    let max_entries = ((stts.len() - 8) / 8).min(entry_count).min(4096);
    let mut min_delta = u32::MAX;
    let mut max_delta = 0u32;
    let mut significant_runs = 0usize;
    for i in 0..max_entries {
        let off = 8 + i * 8;
        let cnt = read_u32_be(stts, off).unwrap_or(0);
        let delta = read_u32_be(stts, off + 4).unwrap_or(0);
        if cnt == 0 || delta == 0 {
            continue;
        }
        // Ignore a single trailing trim sample at EOF (common in CFR muxes).
        if i + 1 == max_entries && cnt == 1 {
            continue;
        }
        significant_runs += 1;
        min_delta = min_delta.min(delta);
        max_delta = max_delta.max(delta);
    }
    if significant_runs <= 1 || min_delta == u32::MAX || min_delta == 0 {
        return false;
    }
    let r_fps = (mdhd_timescale as f64) / (min_delta as f64);
    if r_fps > 120.0 {
        return true;
    }
    let avg_fps = if duration_ticks > 0 {
        (sample_count as f64) * (mdhd_timescale as f64) / (duration_ticks as f64)
    } else {
        0.0
    };
    if avg_fps > 0.0 && ((r_fps - avg_fps).abs() / avg_fps) > 0.05 {
        return true;
    }
    ((max_delta - min_delta) as f64) / (min_delta as f64) > 0.05
}

fn parse_stsd(stsd_body: &[u8], track: &mut Mp4Track, sample_count_hint: u32) -> Result<(), Mp4Error> {
    if stsd_body.len() < 8 {
        return Err(Mp4Error::Invalid("short stsd"));
    }
    let entry_count = read_u32_be(stsd_body, 4).unwrap_or(0);
    if entry_count == 0 {
        return Err(Mp4Error::Invalid("empty stsd"));
    }
    if entry_count > 1 && matches!(track.kind, Mp4TrackKind::Video | Mp4TrackKind::Audio) {
        return Err(Mp4Error::Unsupported("multi-entry stsd"));
    }
    let entries = iter_boxes(&stsd_body[8..])?;
    let Some(entry) = entries.first() else {
        return Err(Mp4Error::Invalid("missing stsd sample entry"));
    };

    if matches!(&entry.fourcc, b"encv" | b"enca" | b"encs" | b"drmi") {
        return Err(Mp4Error::Unsupported("encrypted sample entry"));
    }

    match track.kind {
        Mp4TrackKind::Video => parse_video_sample_entry(entry, track, sample_count_hint),
        Mp4TrackKind::Audio => parse_audio_sample_entry(entry, track),
        Mp4TrackKind::Subtitle => {
            match &entry.fourcc {
                b"tx3g" | b"text" => {
                    track.codec_name = "mov_text".to_string();
                    track.is_text_subtitle = true;
                }
                b"wvtt" => {
                    track.codec_name = "webvtt".to_string();
                    track.is_text_subtitle = true;
                }
                b"stpp" => {
                    track.codec_name = "ttml".to_string();
                    track.is_text_subtitle = false;
                }
                b"mp4s" => {
                    track.codec_name = "vobsub".to_string();
                    track.is_text_subtitle = false;
                }
                _ => {
                    track.codec_name = String::from_utf8_lossy(&entry.fourcc)
                        .trim()
                        .to_ascii_lowercase();
                    track.is_text_subtitle = false;
                }
            }
            Ok(())
        }
        Mp4TrackKind::Other => Ok(()),
    }
}

fn parse_video_sample_entry(
    entry: &ChildBox<'_>,
    track: &mut Mp4Track,
    sample_count_hint: u32,
) -> Result<(), Mp4Error> {
    if entry.body.len() < 78 {
        return Err(Mp4Error::Invalid("short video sample entry"));
    }
    track.width = read_u16_be(entry.body, 24).unwrap_or(0);
    track.height = read_u16_be(entry.body, 26).unwrap_or(0);

    match &entry.fourcc {
        b"avc1" | b"avc3" => {
            track.codec_name = "h264".to_string();
            track.raw_codec_id = "h264".to_string();
            track.cmaf_codec = Some(Codec::H264);
        }
        b"hvc1" | b"hev1" | b"dvh1" | b"dvhe" => {
            track.codec_name = "hevc".to_string();
            track.raw_codec_id = "hevc".to_string();
            track.cmaf_codec = Some(Codec::Hevc);
        }
        b"av01" | b"dav1" => {
            track.codec_name = "av1".to_string();
            track.raw_codec_id = "av1".to_string();
            track.cmaf_codec = Some(Codec::Av1);
        }
        b"vp09" => {
            track.codec_name = "vp9".to_string();
            track.raw_codec_id = "vp9".to_string();
            track.cmaf_codec = None;
        }
        b"jpeg" | b"png " if sample_count_hint <= 1 => {
            // Single-frame embedded cover art (`AV_DISPOSITION_ATTACHED_PIC`):
            // mark as `Other` so pure-Rust probe ignores it cleanly just like FFmpeg.
            track.kind = Mp4TrackKind::Other;
            return Ok(());
        }
        _ => return Err(Mp4Error::Unsupported("unsupported video sample entry")),
    }

    for child in iter_boxes(&entry.body[78..])? {
        match &child.fourcc {
            b"sinf" => return Err(Mp4Error::Unsupported("encrypted video (sinf)")),
            b"avcC" => {
                track.codec_config = child.body.to_vec();
                if let Some(bd) = parse_avcc_bit_depth(child.body) {
                    track.bit_depth = bd;
                }
            }
            b"hvcC" => {
                track.codec_config = child.body.to_vec();
                if child.body.len() >= 18 {
                    let luma_m8 = child.body[17] & 0x07;
                    track.bit_depth = (8 + luma_m8).min(16);
                }
            }
            b"av1C" => {
                track.codec_config = child.body.to_vec();
                if child.body.len() >= 3 {
                    let high_bd = (child.body[2] & 0x40) != 0;
                    let twelve_bit = (child.body[2] & 0x20) != 0;
                    track.bit_depth = if high_bd && twelve_bit {
                        12
                    } else if high_bd {
                        10
                    } else {
                        8
                    };
                }
            }
            b"vpcC" => {
                track.codec_config = child.body.to_vec();
                if child.body.len() >= 7 {
                    let bd = (child.body[6] >> 4) & 0x0F;
                    if matches!(bd, 8 | 10 | 12) {
                        track.bit_depth = bd;
                    }
                }
            }
            b"pasp" => {
                if let (Some(h), Some(v)) = (read_u32_be(child.body, 0), read_u32_be(child.body, 4))
                {
                    if h > 0 && v > 0 {
                        track.pixel_aspect = Some([h, v]);
                    }
                }
            }
            b"colr" => {
                if child.body.len() >= 11 && &child.body[0..4] == b"nclx" {
                    let p = read_u16_be(child.body, 4).unwrap_or(2);
                    let t = read_u16_be(child.body, 6).unwrap_or(2);
                    let m = read_u16_be(child.body, 8).unwrap_or(2);
                    let full = (child.body[10] & 0x80) != 0;
                    if p != 2 || t != 2 || m != 2 {
                        track.color_info = Some(VideoColorInfo {
                            primaries: p,
                            transfer: t,
                            matrix: m,
                            full_range: full,
                        });
                    }
                }
            }
            b"mdcv" => {
                if child.body.len() == 24 {
                    let mut arr = [0u8; 24];
                    arr.copy_from_slice(child.body);
                    track.mastering_display = Some(arr);
                }
            }
            b"clli" => {
                if child.body.len() == 4 {
                    let mut arr = [0u8; 4];
                    arr.copy_from_slice(child.body);
                    track.content_light_level = Some(arr);
                }
            }
            b"dvcC" | b"dvvC" | b"dvwC" => {
                if child.body.len() >= 5 {
                    let profile = ((child.body[2] >> 1) & 0x7F) as i32;
                    let el = (child.body[3] & 0x02) != 0;
                    let bl_compat = ((child.body[4] >> 4) & 0x0F) as i32;
                    track.dv_profile = profile;
                    track.dv_el_present = el;
                    track.dv_bl_compat_id = bl_compat;
                    track.dv_config_box_type = Some(child.fourcc);
                    track.dv_config = Some(child.body.to_vec());
                    match track.cmaf_codec {
                        Some(Codec::Hevc) => track.sample_entry_type = Some(*b"dvh1"),
                        Some(Codec::Av1) => track.sample_entry_type = Some(*b"dav1"),
                        _ => {}
                    }
                }
            }
            b"btrt" => {
                if child.body.len() >= 12 {
                    track.max_bitrate = read_u32_be(child.body, 4).unwrap_or(0);
                    track.avg_bitrate = read_u32_be(child.body, 8).unwrap_or(0);
                }
            }
            _ => {}
        }
    }

    Ok(())
}

fn parse_avcc_bit_depth(avcc: &[u8]) -> Option<u8> {
    if avcc.len() < 7 || avcc[0] != 1 {
        return None;
    }
    let profile_idc = avcc[1];
    if !matches!(profile_idc, 100 | 110 | 122 | 244 | 44 | 83 | 86 | 118 | 128) {
        return Some(8);
    }
    let num_sps = (avcc[5] & 0x1F) as usize;
    let mut pos = 6usize;
    for _ in 0..num_sps {
        let len = read_u16_be(avcc, pos)? as usize;
        pos = pos.checked_add(2)?.checked_add(len)?;
    }
    let num_pps = *avcc.get(pos)? as usize;
    pos += 1;
    for _ in 0..num_pps {
        let len = read_u16_be(avcc, pos)? as usize;
        pos = pos.checked_add(2)?.checked_add(len)?;
    }
    // Optional High-profile extension: chroma(1) + luma_bd_m8(1) + chroma_bd_m8(1)
    if pos + 2 < avcc.len() {
        let luma_m8 = avcc[pos + 1] & 0x07;
        return Some((8 + luma_m8).min(16));
    }
    Some(if profile_idc == 110 { 10 } else { 8 })
}

fn parse_audio_sample_entry(entry: &ChildBox<'_>, track: &mut Mp4Track) -> Result<(), Mp4Error> {
    if entry.body.len() < 28 {
        return Err(Mp4Error::Invalid("short audio sample entry"));
    }
    let version = read_u16_be(entry.body, 8).unwrap_or(0);
    let children_off = match version {
        0 => {
            track.channels = read_u16_be(entry.body, 16).unwrap_or(2);
            track.sample_size = read_u16_be(entry.body, 18).unwrap_or(16);
            track.sample_rate = read_u32_be(entry.body, 24).unwrap_or(0) >> 16;
            28usize
        }
        1 => {
            if entry.body.len() < 44 {
                return Err(Mp4Error::Invalid("short audio sample entry v1"));
            }
            track.channels = read_u16_be(entry.body, 16).unwrap_or(2);
            track.sample_size = read_u16_be(entry.body, 18).unwrap_or(16);
            track.sample_rate = read_u32_be(entry.body, 24).unwrap_or(0) >> 16;
            44usize
        }
        2 => {
            if entry.body.len() < 64 {
                return Err(Mp4Error::Invalid("short audio sample entry v2"));
            }
            let sr_bits = read_u64_be(entry.body, 24).unwrap_or(0);
            let sr_f = f64::from_bits(sr_bits);
            if sr_f > 0.0 && sr_f.is_finite() {
                track.sample_rate = sr_f.round() as u32;
            }
            track.channels = read_u32_be(entry.body, 32).unwrap_or(2).min(u16::MAX as u32) as u16;
            track.sample_size =
                read_u32_be(entry.body, 40).unwrap_or(16).min(u16::MAX as u32) as u16;
            64usize
        }
        _ => return Err(Mp4Error::Unsupported("unsupported audio sample entry version")),
    };

    // ISO-BMFF v0/v1 AudioSampleEntry stores samplerate as 16.16 fixed-point,
    // which truncates >65535 Hz rates (e.g. 96 kHz -> 30464). Recover the full
    // 32-bit rate from `mdhd.timescale` whenever truncated or unset.
    if (version == 0 || version == 1)
        && track.mdhd_timescale > u16::MAX as u32
        && (track.sample_rate == 0
            || track.sample_rate == (track.mdhd_timescale & 0xFFFF)
            || track.sample_rate == u16::MAX as u32)
    {
        track.sample_rate = track.mdhd_timescale;
    } else if track.sample_rate == 0 && track.mdhd_timescale > 0 {
        track.sample_rate = track.mdhd_timescale;
    }

    let child_boxes = iter_boxes(&entry.body[children_off..])?;
    for c in &child_boxes {
        if &c.fourcc == b"sinf" {
            return Err(Mp4Error::Unsupported("encrypted audio (sinf)"));
        }
        if &c.fourcc == b"btrt" && c.body.len() >= 12 {
            track.max_bitrate = read_u32_be(c.body, 4).unwrap_or(0);
            track.avg_bitrate = read_u32_be(c.body, 8).unwrap_or(0);
        }
    }

    match &entry.fourcc {
        b"mp4a" => {
            let esds_body = child_boxes
                .iter()
                .find(|c| &c.fourcc == b"esds")
                .map(|c| c.body)
                .ok_or(Mp4Error::Unsupported("mp4a missing esds"))?;
            let esds = parse_esds(esds_body).ok_or(Mp4Error::Unsupported("invalid esds"))?;
            if esds.max_bitrate > 0 && track.max_bitrate == 0 {
                track.max_bitrate = esds.max_bitrate;
            }
            if esds.avg_bitrate > 0 && track.avg_bitrate == 0 {
                track.avg_bitrate = esds.avg_bitrate;
            }
            match esds.object_type_indication {
                0x40 | 0x66 | 0x67 | 0x68 => {
                    track.codec_name = "aac".to_string();
                    track.raw_codec_id = "aac".to_string();
                    track.cmaf_codec = Some(Codec::Aac);
                    if let Some((sr, ch)) = parse_aac_asc(&esds.dsi) {
                        if sr > 0 {
                            track.sample_rate = sr;
                        }
                        if ch > 0 {
                            track.channels = ch;
                        }
                    }
                    track.codec_config = esds.dsi;
                }
                0x69 | 0x6B => {
                    track.codec_name = "mp3".to_string();
                    track.raw_codec_id = "mp3".to_string();
                }
                0xA5 => {
                    track.codec_name = "ac3".to_string();
                    track.raw_codec_id = "ac3".to_string();
                    track.cmaf_codec = Some(Codec::Ac3);
                    track.raw_audio_codec_id = GBRA_CODEC_AC3;
                }
                0xA6 => {
                    track.codec_name = "eac3".to_string();
                    track.raw_codec_id = "eac3".to_string();
                    track.cmaf_codec = Some(Codec::Eac3);
                    track.raw_audio_codec_id = GBRA_CODEC_EAC3;
                }
                0xA9 | 0xAA | 0xAB | 0xAC => {
                    track.codec_name = "dts".to_string();
                    track.raw_codec_id = "dts".to_string();
                    track.raw_audio_codec_id = GBRA_CODEC_DTS;
                }
                _ => return Err(Mp4Error::Unsupported("unsupported mp4a object type")),
            }
        }
        b"ac-3" => {
            track.codec_name = "ac3".to_string();
            track.raw_codec_id = "ac3".to_string();
            track.cmaf_codec = Some(Codec::Ac3);
            track.raw_audio_codec_id = GBRA_CODEC_AC3;
            if let Some(dac3) = child_boxes.iter().find(|c| &c.fourcc == b"dac3") {
                track.codec_config = dac3.body.to_vec();
                if let Some((sr, ch)) = parse_dac3(dac3.body) {
                    track.sample_rate = sr;
                    track.channels = ch;
                }
            }
        }
        b"ec-3" => {
            track.codec_name = "eac3".to_string();
            track.raw_codec_id = "eac3".to_string();
            track.cmaf_codec = Some(Codec::Eac3);
            track.raw_audio_codec_id = GBRA_CODEC_EAC3;
            if let Some(dec3) = child_boxes.iter().find(|c| &c.fourcc == b"dec3") {
                track.codec_config = dec3.body.to_vec();
                if let Some((sr, ch)) = parse_dec3(dec3.body) {
                    track.sample_rate = sr;
                    track.channels = ch;
                }
            }
        }
        b"fLaC" => {
            track.codec_name = "flac".to_string();
            track.raw_codec_id = "flac".to_string();
            track.cmaf_codec = Some(Codec::Flac);
            track.raw_audio_codec_id = GBRA_CODEC_FLAC;
            if let Some(dfla) = child_boxes.iter().find(|c| &c.fourcc == b"dfLa") {
                if let Some((si, sr, ch, bd)) = extract_flac_streaminfo_from_dfla(dfla.body) {
                    track.sample_rate = sr;
                    track.channels = ch;
                    track.sample_size = bd;
                    track.codec_config = si.clone();
                    track.raw_audio_config = si;
                }
            }
        }
        b"Opus" => {
            track.codec_name = "opus".to_string();
            track.raw_codec_id = "opus".to_string();
            track.cmaf_codec = Some(Codec::Opus);
            track.sample_rate = 48_000;
            if let Some(dops) = child_boxes.iter().find(|c| &c.fourcc == b"dOps") {
                if let Some((opus_head, ch)) = dops_to_opus_head(dops.body) {
                    track.channels = ch;
                    track.codec_config = opus_head;
                } else {
                    track.codec_config = dops.body.to_vec();
                }
            }
        }
        b"mlpa" => {
            track.codec_name = "truehd".to_string();
            track.raw_codec_id = "truehd".to_string();
            track.raw_audio_codec_id = GBRA_CODEC_TRUEHD;
            if let Some(dmlp) = child_boxes.iter().find(|c| &c.fourcc == b"dmlp") {
                if dmlp.body.len() >= 4 {
                    let format_info = read_u32_be(dmlp.body, 0).unwrap_or(0);
                    let rate_bits = (format_info >> 28) & 0x0F;
                    let sr = if (rate_bits & 0x08) == 0 {
                        48_000u32 << (rate_bits & 0x03)
                    } else {
                        44_100u32 << (rate_bits & 0x03)
                    };
                    if sr > 0 {
                        track.sample_rate = sr;
                    }
                }
            }
        }
        b"dtsc" | b"dtse" | b"dtsh" | b"dtsl" | b"dts+" | b"dts-" => {
            track.codec_name = "dts".to_string();
            track.raw_codec_id = "dts".to_string();
            track.raw_audio_codec_id = GBRA_CODEC_DTS;
            if let Some(ddts) = child_boxes.iter().find(|c| &c.fourcc == b"ddts") {
                if let Some(sr) = read_u32_be(ddts.body, 0) {
                    if sr > 0 && sr <= 384_000 {
                        track.sample_rate = sr;
                    }
                }
            } else if track.mdhd_timescale > u16::MAX as u32 && track.mdhd_timescale <= 384_000 {
                track.sample_rate = track.mdhd_timescale;
            }
        }
        b"mlp " => {
            track.codec_name = "mlp".to_string();
            track.raw_codec_id = "mlp".to_string();
            track.raw_audio_codec_id = GBRA_CODEC_MLP;
        }
        b"alac" => {
            track.codec_name = "alac".to_string();
            track.raw_codec_id = "alac".to_string();
            if let Some(alac_box) = child_boxes.iter().find(|c| &c.fourcc == b"alac") {
                let cfg = if alac_box.body.len() >= 28 {
                    &alac_box.body[4..28]
                } else if alac_box.body.len() >= 24 {
                    &alac_box.body[..24]
                } else {
                    &[]
                };
                if cfg.len() >= 24 {
                    if cfg[5] > 0 {
                        track.sample_size = u16::from(cfg[5]);
                    }
                    if cfg[9] > 0 {
                        track.channels = u16::from(cfg[9]);
                    }
                    if let Some(sr) = read_u32_be(cfg, 20) {
                        if sr > 0 {
                            track.sample_rate = sr;
                        }
                    }
                }
            }
        }
        b"sowt" => {
            track.codec_name = "pcm_s16le".to_string();
            track.raw_codec_id = "pcm_s16le".to_string();
        }
        b"twos" => {
            track.codec_name = "pcm_s16be".to_string();
            track.raw_codec_id = "pcm_s16be".to_string();
        }
        b"raw " => {
            track.codec_name = "pcm_u8".to_string();
            track.raw_codec_id = "pcm_u8".to_string();
        }
        b"in24" | b"in32" | b"fl32" | b"fl64" => {
            let little_endian = qt_audio_is_little_endian(&child_boxes);
            let name = match (&entry.fourcc, little_endian) {
                (b"in24", true) => "pcm_s24le",
                (b"in24", false) => "pcm_s24be",
                (b"in32", true) => "pcm_s32le",
                (b"in32", false) => "pcm_s32be",
                (b"fl32", true) => "pcm_f32le",
                (b"fl32", false) => "pcm_f32be",
                (b"fl64", true) => "pcm_f64le",
                (b"fl64", false) => "pcm_f64be",
                _ => unreachable!(),
            };
            track.codec_name = name.to_string();
            track.raw_codec_id = name.to_string();
        }
        b"lpcm" if version == 2 && entry.body.len() >= 48 => {
            let flags = read_u32_be(entry.body, 44).unwrap_or(0);
            let is_float = (flags & 0x01) != 0;
            let is_be = (flags & 0x02) != 0;
            let is_signed = (flags & 0x04) != 0;
            let name = match (is_float, is_signed, is_be, track.sample_size) {
                (true, _, false, 32) => "pcm_f32le",
                (true, _, true, 32) => "pcm_f32be",
                (true, _, false, 64) => "pcm_f64le",
                (true, _, true, 64) => "pcm_f64be",
                (false, true, false, 16) => "pcm_s16le",
                (false, true, true, 16) => "pcm_s16be",
                (false, true, false, 24) => "pcm_s24le",
                (false, true, true, 24) => "pcm_s24be",
                (false, true, false, 32) => "pcm_s32le",
                (false, true, true, 32) => "pcm_s32be",
                (false, false, _, 8) => "pcm_u8",
                _ => return Err(Mp4Error::Unsupported("unsupported lpcm format")),
            };
            track.codec_name = name.to_string();
            track.raw_codec_id = name.to_string();
        }
        _ => return Err(Mp4Error::Unsupported("unsupported audio sample entry")),
    }

    Ok(())
}

/// Checks QuickTime `enda` (directly or nested inside `wave`) to determine if an
/// `in24`/`in32`/`fl32`/`fl64` audio sample entry stores little-endian samples.
fn qt_audio_is_little_endian(child_boxes: &[ChildBox<'_>]) -> bool {
    for c in child_boxes {
        if &c.fourcc == b"enda" && c.body.len() >= 2 {
            return read_u16_be(c.body, 0) == Some(1);
        }
        if &c.fourcc == b"wave" {
            if let Ok(wave_children) = iter_boxes(c.body) {
                for wc in wave_children {
                    if &wc.fourcc == b"enda" && wc.body.len() >= 2 {
                        return read_u16_be(wc.body, 0) == Some(1);
                    }
                }
            }
        }
    }
    false
}

struct ParsedEsds {
    object_type_indication: u8,
    max_bitrate: u32,
    avg_bitrate: u32,
    dsi: Vec<u8>,
}

fn read_mpeg4_desc_len(data: &[u8], pos: &mut usize) -> Option<usize> {
    let mut len = 0usize;
    for _ in 0..4 {
        let b = *data.get(*pos)?;
        *pos += 1;
        len = (len << 7) | ((b & 0x7F) as usize);
        if (b & 0x80) == 0 {
            return Some(len);
        }
    }
    Some(len)
}

fn parse_esds(body: &[u8]) -> Option<ParsedEsds> {
    if body.len() < 8 {
        return None;
    }
    // Skip FullBox version(1) + flags(3).
    let mut pos = 4usize;
    let mut oti = 0u8;
    let mut max_br = 0u32;
    let mut avg_br = 0u32;
    let mut dsi = Vec::new();

    while pos < body.len() {
        let tag = body[pos];
        pos += 1;
        let len = read_mpeg4_desc_len(body, &mut pos)?;
        let end = pos.checked_add(len)?.min(body.len());
        match tag {
            0x03 => {
                // ES_Descriptor: ES_ID(2) + flags(1) + optional fields -> recurse into children
                if pos + 3 > end {
                    return None;
                }
                let flags = body[pos + 2];
                pos += 3;
                if (flags & 0x80) != 0 {
                    pos = pos.checked_add(2)?; // dependsOn_ES_ID
                }
                if (flags & 0x40) != 0 {
                    let url_len = *body.get(pos)? as usize;
                    pos = pos.checked_add(1 + url_len)?;
                }
                if (flags & 0x20) != 0 {
                    pos = pos.checked_add(2)?; // OCR_ES_Id
                }
                // Continue loop inside ES_Descriptor child descriptors.
            }
            0x04 => {
                // DecoderConfigDescriptor: OTI(1) + streamType(1) + bufSize(3) + maxBr(4) + avgBr(4)
                if pos + 13 > end {
                    return None;
                }
                oti = body[pos];
                max_br = read_u32_be(body, pos + 5).unwrap_or(0);
                avg_br = read_u32_be(body, pos + 9).unwrap_or(0);
                pos += 13;
                // Continue loop to parse nested 0x05 DecoderSpecificInfo.
            }
            0x05 => {
                dsi = body[pos..end].to_vec();
                pos = end;
            }
            _ => {
                pos = end;
            }
        }
    }

    if oti == 0 {
        return None;
    }
    Some(ParsedEsds {
        object_type_indication: oti,
        max_bitrate: max_br,
        avg_bitrate: avg_br,
        dsi,
    })
}

fn parse_aac_asc(asc: &[u8]) -> Option<(u32, u16)> {
    const SAMPLE_RATES: [u32; 13] = [
        96_000, 88_200, 64_000, 48_000, 44_100, 32_000, 24_000, 22_050, 16_000, 12_000, 11_025,
        8_000, 7_350,
    ];
    const CHANNELS: [u16; 8] = [0, 1, 2, 3, 4, 5, 6, 8];
    if asc.len() < 2 {
        return None;
    }
    let aot = (asc[0] >> 3) & 0x1F;
    let freq_idx = (((asc[0] & 0x07) << 1) | ((asc[1] >> 7) & 0x01)) as usize;
    let chan_cfg = ((asc[1] >> 3) & 0x0F) as usize;
    let sr = SAMPLE_RATES.get(freq_idx).copied().unwrap_or(0);
    let ch = CHANNELS.get(chan_cfg).copied().unwrap_or(0);
    // Explicit SBR (AOT 5 or 29) stores extensionSamplingFrequencyIndex in bits 15..19.
    if (aot == 5 || aot == 29) && asc.len() >= 3 {
        let ext_idx = (((asc[1] & 0x07) << 1) | ((asc[2] >> 7) & 0x01)) as usize;
        if let Some(&ext_sr) = SAMPLE_RATES.get(ext_idx) {
            return Some((ext_sr, ch));
        }
    }
    Some((sr, ch))
}

fn ac3_channels_from_acmod(acmod: u8, lfeon: u8) -> u16 {
    const BASE: [u16; 8] = [2, 1, 2, 3, 3, 4, 4, 5];
    BASE[(acmod & 0x07) as usize] + (lfeon & 1) as u16
}

fn parse_dac3(dac3: &[u8]) -> Option<(u32, u16)> {
    if dac3.len() < 3 {
        return None;
    }
    let bits = ((dac3[0] as u32) << 16) | ((dac3[1] as u32) << 8) | (dac3[2] as u32);
    let fscod = ((bits >> 22) & 0x03) as u8;
    let acmod = ((bits >> 11) & 0x07) as u8;
    let lfeon = ((bits >> 10) & 0x01) as u8;
    let sr = match fscod {
        0 => 48_000,
        1 => 44_100,
        2 => 32_000,
        _ => return None,
    };
    Some((sr, ac3_channels_from_acmod(acmod, lfeon)))
}

/// Counts additional channels carried by E-AC-3 dependent substreams from the
/// 9-bit `chan_loc` mask in `dec3` (ETSI TS 102 366 Table F.6.1):
///   bit 8 (0x100) Lc/Rc pair (2), bit 7 (0x080) Lrs/Rrs pair (2),
///   bit 6 (0x040) Cs (1),         bit 5 (0x020) Ts (1),
///   bit 4 (0x010) Lsd/Rsd pair (2), bit 3 (0x008) Lw/Rw pair (2),
///   bit 2 (0x004) Lvh/Rvh pair (2), bit 1 (0x002) Cvh (1),
///   bit 0 (0x001) LFE2 (1).
fn eac3_chan_loc_channels(chan_loc: u16) -> u16 {
    const PAIR_MASK: u16 = 0x100 | 0x080 | 0x010 | 0x008 | 0x004;
    const MONO_MASK: u16 = 0x040 | 0x020 | 0x002 | 0x001;
    ((chan_loc & PAIR_MASK).count_ones() * 2 + (chan_loc & MONO_MASK).count_ones()) as u16
}

fn parse_dec3(dec3: &[u8]) -> Option<(u32, u16)> {
    if dec3.len() < 5 {
        return None;
    }
    let sub = ((dec3[2] as u32) << 16) | ((dec3[3] as u32) << 8) | (dec3[4] as u32);
    let fscod = ((sub >> 22) & 0x03) as u8;
    let acmod = ((sub >> 9) & 0x07) as u8;
    let lfeon = ((sub >> 8) & 0x01) as u8;
    let num_dep_sub = ((sub >> 1) & 0x0F) as u8;
    let sr = match fscod {
        0 => 48_000,
        1 => 44_100,
        2 => 32_000,
        _ => return None,
    };
    let mut channels = ac3_channels_from_acmod(acmod, lfeon);
    if num_dep_sub > 0 && dec3.len() >= 6 {
        let chan_loc = (((sub & 0x01) as u16) << 8) | (dec3[5] as u16);
        channels = channels.saturating_add(eac3_chan_loc_channels(chan_loc));
    }
    Some((sr, channels))
}

fn extract_flac_streaminfo_from_dfla(dfla: &[u8]) -> Option<(Vec<u8>, u32, u16, u16)> {
    // dfLa FullBox: version/flags(4) + block_hdr(4) + STREAMINFO(34)
    if dfla.len() < 42 || (dfla[4] & 0x7F) != 0 {
        return None;
    }
    let block_len = ((dfla[5] as usize) << 16) | ((dfla[6] as usize) << 8) | (dfla[7] as usize);
    if block_len < 34 || 8 + 34 > dfla.len() {
        return None;
    }
    let si = &dfla[8..8 + 34];
    let val = u32::from_be_bytes([si[10], si[11], si[12], si[13]]);
    let sr = val >> 12;
    let ch = (((val >> 9) & 0x07) + 1) as u16;
    let bd = (((val >> 4) & 0x1F) + 1) as u16;
    if sr == 0 || ch == 0 {
        return None;
    }
    Some((si.to_vec(), sr, ch, bd))
}

fn dops_to_opus_head(dops: &[u8]) -> Option<(Vec<u8>, u16)> {
    if dops.len() < 11 || dops[0] != 0 || dops[1] == 0 {
        return None;
    }
    let channels = dops[1];
    let pre_skip = u16::from_be_bytes([dops[2], dops[3]]);
    let input_sr = u32::from_be_bytes([dops[4], dops[5], dops[6], dops[7]]);
    let output_gain = u16::from_be_bytes([dops[8], dops[9]]);
    let mapping_family = dops[10];
    let extra = if mapping_family != 0 {
        let need = 2 + channels as usize;
        if dops.len() < 11 + need {
            return None;
        }
        need
    } else {
        0
    };
    let mut head = Vec::with_capacity(19 + extra);
    head.extend_from_slice(b"OpusHead");
    head.push(1);
    head.push(channels);
    head.extend_from_slice(&pre_skip.to_le_bytes());
    head.extend_from_slice(&input_sr.to_le_bytes());
    head.extend_from_slice(&output_gain.to_le_bytes());
    head.push(mapping_family);
    if extra > 0 {
        head.extend_from_slice(&dops[11..11 + extra]);
    }
    Some((head, channels as u16))
}

/// Validates an ISO-BMFF `stz2` compact sample-size box header and exact byte
/// length before allocating any `Vec<u32>`, returning `(field_size, sample_count)`.
fn validate_stz2(stz2: &[u8]) -> Result<(u8, usize), Mp4TableError> {
    if stz2.len() < 12 {
        return Err(Mp4TableError::Invalid("short stz2"));
    }
    let field_size = stz2[7];
    let count = read_u32_be(stz2, 8).unwrap_or(0) as usize;
    if count > MAX_SAMPLES_PER_TRACK {
        return Err(Mp4TableError::Unsupported("sample count exceeds limit"));
    }
    let needed_bytes = match field_size {
        4 => count.div_ceil(2),
        8 => count,
        16 => count.saturating_mul(2),
        _ => return Err(Mp4TableError::Invalid("invalid stz2 field_size")),
    };
    let need = 12usize
        .checked_add(needed_bytes)
        .ok_or(Mp4TableError::Invalid("stz2 length overflow"))?;
    if stz2.len() < need {
        return Err(Mp4TableError::Invalid("truncated stz2"));
    }
    Ok((field_size, count))
}

/// Validates `stbl` child headers in O(1) during `ParsedMp4::parse` without
/// allocating `Vec<Mp4Sample>`, returning `(sample_count, first_stts_delta, first_sample_extent)`.
fn validate_stbl_headers(
    stts_body: Option<&[u8]>,
    stsc_body: Option<&[u8]>,
    stsz_body: Option<&[u8]>,
    stz2_body: Option<&[u8]>,
    stco_body: Option<&[u8]>,
    co64_body: Option<&[u8]>,
    file_size: u64,
) -> Result<(u32, u32, Option<(u64, u32)>), Mp4Error> {
    let max_sample_bytes = goby_mediaframe::MAX_STANDALONE_BOX_BYTES as u32;
    let (count, first_sample_size) = if let Some(stsz) = stsz_body {
        if stsz.len() < 12 {
            return Err(Mp4Error::Invalid("short stsz"));
        }
        let uniform = read_u32_be(stsz, 4).unwrap_or(0);
        let count = read_u32_be(stsz, 8).unwrap_or(0);
        if (count as usize) > MAX_SAMPLES_PER_TRACK {
            return Err(Mp4Error::Unsupported("sample count exceeds limit"));
        }
        if uniform > max_sample_bytes {
            return Err(Mp4Error::Unsupported("sample size exceeds limit"));
        }
        let first_sz = if count == 0 {
            0
        } else if uniform > 0 {
            if (uniform as u64).saturating_mul(count as u64) > file_size {
                return Err(Mp4Error::Invalid("stsz uniform sample bytes exceed file size"));
            }
            uniform
        } else {
            if stsz.len() < 12 + (count as usize).saturating_mul(4) {
                return Err(Mp4Error::Invalid("truncated stsz table"));
            }
            read_u32_be(stsz, 12).unwrap_or(0)
        };
        (count, first_sz)
    } else if let Some(stz2) = stz2_body {
        let (field_size, count) = validate_stz2(stz2)?;
        let first_sz = if count == 0 || stz2.len() < 13 {
            0
        } else {
            match field_size {
                4 => u32::from(stz2[12] >> 4),
                8 => u32::from(stz2[12]),
                16 => read_u16_be(stz2, 12).map(u32::from).unwrap_or(0),
                _ => 0,
            }
        };
        (count as u32, first_sz)
    } else {
        return Err(Mp4Error::Invalid("stbl missing stsz/stz2"));
    };

    if count == 0 {
        return Ok((0, 0, None));
    }

    let first_chunk_offset = if let Some(co64) = co64_body {
        if co64.len() < 8 {
            return Err(Mp4Error::Invalid("short co64"));
        }
        let entry_count = read_u32_be(co64, 4).unwrap_or(0);
        if entry_count > 0 {
            read_u64_be(co64, 8)
        } else {
            None
        }
    } else if let Some(stco) = stco_body {
        if stco.len() < 8 {
            return Err(Mp4Error::Invalid("short stco"));
        }
        let entry_count = read_u32_be(stco, 4).unwrap_or(0);
        if entry_count > 0 {
            read_u32_be(stco, 8).map(u64::from)
        } else {
            None
        }
    } else {
        return Err(Mp4Error::Invalid("stbl missing stco/co64"));
    };

    let Some(stsc) = stsc_body else {
        return Err(Mp4Error::Invalid("stbl missing stsc"));
    };
    if stsc.len() < 8 || read_u32_be(stsc, 4).unwrap_or(0) == 0 {
        return Err(Mp4Error::Invalid("invalid stsc"));
    }

    let first_sample_extent = first_chunk_offset.and_then(|off| {
        if first_sample_size > 0
            && first_sample_size <= max_sample_bytes
            && stsc.len() >= 20
            && read_u32_be(stsc, 8) == Some(1)
            && read_u32_be(stsc, 12).unwrap_or(0) >= 1
            && off.checked_add(u64::from(first_sample_size)).is_some_and(|e| e <= file_size)
        {
            Some((off, first_sample_size))
        } else {
            None
        }
    });

    let Some(stts) = stts_body else {
        return Err(Mp4Error::Invalid("stbl missing stts"));
    };
    if stts.len() < 8 {
        return Err(Mp4Error::Invalid("short stts"));
    }
    let stts_count = read_u32_be(stts, 4).unwrap_or(0) as usize;
    if stts.len() < 8 + stts_count.saturating_mul(8) {
        return Err(Mp4Error::Invalid("truncated stts"));
    }
    let mut first_stts_delta = 0u32;
    let mut stts_covered = 0u64;
    for i in 0..stts_count {
        let cnt = read_u32_be(stts, 8 + i * 8).unwrap_or(0);
        let delta = read_u32_be(stts, 8 + i * 8 + 4).unwrap_or(0);
        stts_covered = stts_covered.saturating_add(cnt as u64);
        if first_stts_delta == 0 && cnt > 0 && delta > 0 {
            first_stts_delta = delta;
        }
    }
    if stts_covered < count as u64 {
        return Err(Mp4Error::Invalid("stts did not cover all samples"));
    }

    Ok((count, first_stts_delta, first_sample_extent))
}

fn expand_sample_table_from_raw_stbl(
    raw_stbl: &[u8],
    edit_offset: i64,
    file_size: u64,
) -> Result<Mp4SampleTable, Mp4TableError> {
    if raw_stbl.is_empty() {
        return Ok(Mp4SampleTable {
            samples: Vec::new(),
            last_sample_duration: 0,
            keyframe_indices: Vec::new(),
            all_keyframes: true,
        });
    }
    let children = iter_boxes(raw_stbl).map_err(|e| match e {
        Mp4Error::Unsupported(s) => Mp4TableError::Unsupported(s),
        Mp4Error::Invalid(s) => Mp4TableError::Invalid(s),
        Mp4Error::Io(_) => Mp4TableError::Invalid("unexpected io error in stbl"),
    })?;
    let mut stts_body: Option<&[u8]> = None;
    let mut ctts_body: Option<&[u8]> = None;
    let mut stss_body: Option<&[u8]> = None;
    let mut stsc_body: Option<&[u8]> = None;
    let mut stsz_body: Option<&[u8]> = None;
    let mut stz2_body: Option<&[u8]> = None;
    let mut stco_body: Option<&[u8]> = None;
    let mut co64_body: Option<&[u8]> = None;
    for c in children {
        match &c.fourcc {
            b"stts" => stts_body = Some(c.body),
            b"ctts" => ctts_body = Some(c.body),
            b"stss" => stss_body = Some(c.body),
            b"stsc" => stsc_body = Some(c.body),
            b"stsz" => stsz_body = Some(c.body),
            b"stz2" => stz2_body = Some(c.body),
            b"stco" => stco_body = Some(c.body),
            b"co64" => co64_body = Some(c.body),
            _ => {}
        }
    }
    expand_sample_tables(
        stts_body,
        ctts_body,
        stss_body,
        stsc_body,
        stsz_body,
        stz2_body,
        stco_body,
        co64_body,
        edit_offset,
        file_size,
    )
}

enum SampleSizes {
    Uniform(u32, usize),
    Table(Vec<u32>),
}

impl SampleSizes {
    fn len(&self) -> usize {
        match self {
            SampleSizes::Uniform(_, n) => *n,
            SampleSizes::Table(v) => v.len(),
        }
    }

    #[inline]
    fn get(&self, idx: usize) -> u32 {
        match self {
            SampleSizes::Uniform(u, _) => *u,
            SampleSizes::Table(v) => v[idx],
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn expand_sample_tables(
    stts_body: Option<&[u8]>,
    ctts_body: Option<&[u8]>,
    stss_body: Option<&[u8]>,
    stsc_body: Option<&[u8]>,
    stsz_body: Option<&[u8]>,
    stz2_body: Option<&[u8]>,
    stco_body: Option<&[u8]>,
    co64_body: Option<&[u8]>,
    edit_offset: i64,
    file_size: u64,
) -> Result<Mp4SampleTable, Mp4TableError> {
    // 1. Sample sizes (stsz or stz2)
    let max_sample_bytes = goby_mediaframe::MAX_STANDALONE_BOX_BYTES as u32;
    let sizes: SampleSizes = if let Some(stsz) = stsz_body {
        if stsz.len() < 12 {
            return Err(Mp4TableError::Invalid("short stsz"));
        }
        let uniform = read_u32_be(stsz, 4).unwrap_or(0);
        let count = read_u32_be(stsz, 8).unwrap_or(0) as usize;
        if count > MAX_SAMPLES_PER_TRACK {
            return Err(Mp4TableError::Unsupported("sample count exceeds limit"));
        }
        if uniform > max_sample_bytes {
            return Err(Mp4TableError::Unsupported("sample size exceeds limit"));
        }
        if uniform > 0 {
            // Guard against 1 KiB -> 560 MiB OOM amplification on crafted uniform `stsz`.
            if (uniform as u64).saturating_mul(count as u64) > file_size {
                return Err(Mp4TableError::Invalid(
                    "stsz uniform sample bytes exceed file size",
                ));
            }
            SampleSizes::Uniform(uniform, count)
        } else {
            if stsz.len() < 12 + count.saturating_mul(4) {
                return Err(Mp4TableError::Invalid("truncated stsz table"));
            }
            let mut v = Vec::with_capacity(count);
            for i in 0..count {
                let sz = read_u32_be(stsz, 12 + i * 4).unwrap();
                if sz > max_sample_bytes {
                    return Err(Mp4TableError::Unsupported("sample size exceeds limit"));
                }
                v.push(sz);
            }
            SampleSizes::Table(v)
        }
    } else if let Some(stz2) = stz2_body {
        // Validate field_size and byte length BEFORE allocating `Vec::with_capacity(count)`.
        let (field_size, count) = validate_stz2(stz2)?;
        let mut v = Vec::with_capacity(count);
        match field_size {
            4 => {
                for i in 0..count {
                    let b = stz2[12 + i / 2];
                    let sz = if i % 2 == 0 { b >> 4 } else { b & 0x0F };
                    v.push(sz as u32);
                }
            }
            8 => {
                for i in 0..count {
                    v.push(stz2[12 + i] as u32);
                }
            }
            16 => {
                for i in 0..count {
                    v.push(read_u16_be(stz2, 12 + i * 2).unwrap() as u32);
                }
            }
            _ => unreachable!("validate_stz2 restricts field_size to 4, 8, or 16"),
        }
        SampleSizes::Table(v)
    } else {
        return Err(Mp4TableError::Invalid("stbl missing stsz/stz2"));
    };

    let sample_count = sizes.len();
    if sample_count == 0 {
        return Ok(Mp4SampleTable {
            samples: Vec::new(),
            last_sample_duration: 0,
            keyframe_indices: Vec::new(),
            all_keyframes: true,
        });
    }

    // 2. Chunk offsets (stco or co64)
    let chunk_offsets: Vec<u64> = if let Some(co64) = co64_body {
        if co64.len() < 8 {
            return Err(Mp4TableError::Invalid("short co64"));
        }
        let count = read_u32_be(co64, 4).unwrap_or(0) as usize;
        if co64.len() < 8 + count.saturating_mul(8) {
            return Err(Mp4TableError::Invalid("truncated co64"));
        }
        let mut v = Vec::with_capacity(count);
        for i in 0..count {
            v.push(read_u64_be(co64, 8 + i * 8).unwrap());
        }
        v
    } else if let Some(stco) = stco_body {
        if stco.len() < 8 {
            return Err(Mp4TableError::Invalid("short stco"));
        }
        let count = read_u32_be(stco, 4).unwrap_or(0) as usize;
        if stco.len() < 8 + count.saturating_mul(4) {
            return Err(Mp4TableError::Invalid("truncated stco"));
        }
        let mut v = Vec::with_capacity(count);
        for i in 0..count {
            v.push(read_u32_be(stco, 8 + i * 4).unwrap() as u64);
        }
        v
    } else {
        return Err(Mp4TableError::Invalid("stbl missing stco/co64"));
    };

    // 3. Sample-to-chunk (stsc)
    let Some(stsc) = stsc_body else {
        return Err(Mp4TableError::Invalid("stbl missing stsc"));
    };
    if stsc.len() < 8 {
        return Err(Mp4TableError::Invalid("short stsc"));
    }
    let stsc_count = read_u32_be(stsc, 4).unwrap_or(0) as usize;
    if stsc_count == 0 || stsc.len() < 8 + stsc_count.saturating_mul(12) {
        return Err(Mp4TableError::Invalid("invalid stsc"));
    }
    let mut stsc_entries: Vec<(u32, u32)> = Vec::with_capacity(stsc_count);
    for i in 0..stsc_count {
        let first_chunk = read_u32_be(stsc, 8 + i * 12).unwrap();
        let spc = read_u32_be(stsc, 8 + i * 12 + 4).unwrap();
        stsc_entries.push((first_chunk, spc));
    }

    // Verify stsc/stco cover all `sample_count` samples BEFORE allocating `Vec<Mp4Sample>`.
    let total_chunks = chunk_offsets.len() as u64;
    if total_chunks == 0 {
        return Err(Mp4TableError::Invalid("stsc/stco did not cover all samples"));
    }
    let mut covered_samples = 0u64;
    for i in 0..stsc_entries.len() {
        let run_start = stsc_entries[i].0.max(1) as u64;
        if run_start > total_chunks {
            break;
        }
        let next_start = if i + 1 < stsc_entries.len() {
            (stsc_entries[i + 1].0 as u64).min(total_chunks + 1)
        } else {
            total_chunks + 1
        };
        if next_start > run_start {
            covered_samples = covered_samples
                .saturating_add((next_start - run_start).saturating_mul(stsc_entries[i].1 as u64));
        }
    }
    if covered_samples < sample_count as u64 {
        return Err(Mp4TableError::Invalid("stsc/stco did not cover all samples"));
    }

    let mut samples = Vec::with_capacity(sample_count);
    let mut stsc_idx = 0usize;
    let mut sample_idx = 0usize;

    for (chunk_zero, &chunk_off) in chunk_offsets.iter().enumerate() {
        let chunk_1based = (chunk_zero + 1) as u32;
        while stsc_idx + 1 < stsc_entries.len() && chunk_1based >= stsc_entries[stsc_idx + 1].0 {
            stsc_idx += 1;
        }
        let spc = stsc_entries[stsc_idx].1 as usize;
        let mut off = chunk_off;
        for _ in 0..spc {
            if sample_idx >= sample_count {
                break;
            }
            let sz = sizes.get(sample_idx);
            let end = off
                .checked_add(sz as u64)
                .ok_or(Mp4TableError::Invalid("sample offset overflow"))?;
            if end > file_size {
                return Err(Mp4TableError::Invalid("sample extends past EOF"));
            }
            samples.push(Mp4Sample {
                dts: 0,
                offset: off,
                size: sz,
                pts_offset: 0,
            });
            off = end;
            sample_idx += 1;
        }
        if sample_idx >= sample_count {
            break;
        }
    }
    if samples.len() != sample_count {
        return Err(Mp4TableError::Invalid("stsc/stco did not cover all samples"));
    }

    // 4. Time-to-sample (stts)
    let Some(stts) = stts_body else {
        return Err(Mp4TableError::Invalid("stbl missing stts"));
    };
    if stts.len() < 8 {
        return Err(Mp4TableError::Invalid("short stts"));
    }
    let stts_count = read_u32_be(stts, 4).unwrap_or(0) as usize;
    if stts.len() < 8 + stts_count.saturating_mul(8) {
        return Err(Mp4TableError::Invalid("truncated stts"));
    }
    let mut cur_dts = edit_offset;
    let mut s_idx = 0usize;
    let mut last_dur = 0u32;
    for i in 0..stts_count {
        if s_idx >= sample_count {
            break;
        }
        let cnt = (read_u32_be(stts, 8 + i * 8).unwrap() as usize).min(sample_count - s_idx);
        let delta = read_u32_be(stts, 8 + i * 8 + 4).unwrap();
        for _ in 0..cnt {
            samples[s_idx].dts = cur_dts;
            cur_dts = cur_dts.saturating_add(delta as i64);
            last_dur = delta;
            s_idx += 1;
        }
    }
    if s_idx < sample_count {
        return Err(Mp4TableError::Invalid("stts did not cover all samples"));
    }

    // 5. Composition time-to-sample (ctts, optional)
    if let Some(ctts) = ctts_body {
        if ctts.len() >= 8 {
            let ctts_count = read_u32_be(ctts, 4).unwrap_or(0) as usize;
            if ctts.len() < 8 + ctts_count.saturating_mul(8) {
                return Err(Mp4TableError::Invalid("truncated ctts"));
            }
            let mut c_idx = 0usize;
            for i in 0..ctts_count {
                if c_idx >= sample_count {
                    break;
                }
                let cnt =
                    (read_u32_be(ctts, 8 + i * 8).unwrap() as usize).min(sample_count - c_idx);
                // Both v0 (unsigned, with legacy wrapped negatives) and v1 (signed) cast cleanly to i32.
                let off = read_i32_be(ctts, 8 + i * 8 + 4).unwrap();
                for _ in 0..cnt {
                    samples[c_idx].pts_offset = off;
                    c_idx += 1;
                }
            }
        }
    }

    // 6. Sync samples (stss, optional: absent => all samples are sync samples)
    let (keyframe_indices, all_keyframes) = if let Some(stss) = stss_body {
        if stss.len() < 8 {
            return Err(Mp4TableError::Invalid("short stss"));
        }
        let stss_count = read_u32_be(stss, 4).unwrap_or(0) as usize;
        if stss.len() < 8 + stss_count.saturating_mul(4) {
            return Err(Mp4TableError::Invalid("truncated stss"));
        }
        let mut kfs = Vec::with_capacity(stss_count);
        for i in 0..stss_count {
            let sn = read_u32_be(stss, 8 + i * 4).unwrap();
            if sn >= 1 && (sn as usize) <= sample_count {
                kfs.push(sn - 1);
            }
        }
        kfs.sort_unstable();
        kfs.dedup();
        (kfs, false)
    } else {
        (Vec::new(), true)
    };

    Ok(Mp4SampleTable {
        samples,
        last_sample_duration: last_dur,
        keyframe_indices,
        all_keyframes,
    })
}

// ---------------------------------------------------------------------------
// Pure-Rust unit tests (synthetic ISO-BMFF boxes)
// ---------------------------------------------------------------------------

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use std::fs::OpenOptions;

    fn mk_box(fourcc: &[u8; 4], body: &[u8]) -> Vec<u8> {
        let mut out = Vec::with_capacity(8 + body.len());
        out.extend_from_slice(&((8 + body.len()) as u32).to_be_bytes());
        out.extend_from_slice(fourcc);
        out.extend_from_slice(body);
        out
    }

    fn mk_full_box(fourcc: &[u8; 4], ver: u8, flags: u32, body: &[u8]) -> Vec<u8> {
        let mut full = Vec::with_capacity(4 + body.len());
        full.push(ver);
        full.push(((flags >> 16) & 0xFF) as u8);
        full.push(((flags >> 8) & 0xFF) as u8);
        full.push((flags & 0xFF) as u8);
        full.extend_from_slice(body);
        mk_box(fourcc, &full)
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

    /// Minimal valid H.264 High profile avcC record (4-byte NAL length).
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

    /// Builds a complete valid synthetic MP4 file with:
    /// - Track 0: H.264 video (24000 timescale, 8 frames = 2 GOPs of 4 frames @ 1000ms each with B-frame ctts + elst)
    /// - Track 1: AAC-LC stereo 48kHz audio (esds)
    /// - Track 2: AC-3 5.1 48kHz audio (dac3)
    pub(crate) fn build_synthetic_mp4(include_mvex: bool, encrypt_video: bool) -> Vec<u8> {
        // Place sample payloads in an mdat starting after ftyp (24 bytes).
        let ftyp = mk_box(b"ftyp", b"isom\x00\x00\x02\x00isommp41");
        let mdat_header_off = ftyp.len() as u64;
        let mdat_payload_off = mdat_header_off + 8;

        let mut mdat_body = Vec::new();
        let mut vid_offsets = Vec::new();
        let mut vid_sizes = Vec::new();
        for i in 0..8u8 {
            vid_offsets.push(mdat_payload_off + mdat_body.len() as u64);
            let nal_hdr = if i % 4 == 0 { 0x65 } else { 0x41 };
            let pkt = [0u8, 0, 0, 5, nal_hdr, i, 0xAA, 0xBB, 0xCC];
            mdat_body.extend_from_slice(&pkt);
            vid_sizes.push(pkt.len() as u32);
        }

        let mut aac_offsets = Vec::new();
        let mut aac_sizes = Vec::new();
        for i in 0..8u8 {
            aac_offsets.push(mdat_payload_off + mdat_body.len() as u64);
            let pkt = [0x21, 0x10, i, 0xDE, 0xAD];
            mdat_body.extend_from_slice(&pkt);
            aac_sizes.push(pkt.len() as u32);
        }

        let mut ac3_offsets = Vec::new();
        let mut ac3_sizes = Vec::new();
        for i in 0..8u8 {
            ac3_offsets.push(mdat_payload_off + mdat_body.len() as u64);
            let pkt = [0x0B, 0x77, 0x00, 0x00, 0x0C, 0x40, 0xE1, i];
            mdat_body.extend_from_slice(&pkt);
            ac3_sizes.push(pkt.len() as u32);
        }

        let mdat = mk_box(b"mdat", &mdat_body);

        // mvhd v0: timescale=1000, duration=8000ms
        let mut mvhd_b = vec![0u8; 96];
        mvhd_b[8..12].copy_from_slice(&1000u32.to_be_bytes());
        mvhd_b[12..16].copy_from_slice(&8000u32.to_be_bytes());
        let mvhd = mk_full_box(b"mvhd", 0, 0, &mvhd_b);

        // Video trak (stream 0): mdhd_ts = 24_000, delta = 24_000 (1s/frame for easy timestamps)
        // B-frame edit list: media_time = 24_000, ctts = [24000, 48000, 0, 24000, ...]
        let mut v_tkhd_b = vec![0u8; 80];
        v_tkhd_b[8..12].copy_from_slice(&1u32.to_be_bytes());
        v_tkhd_b[72..76].copy_from_slice(&(1280u32 << 16).to_be_bytes());
        v_tkhd_b[76..80].copy_from_slice(&(720u32 << 16).to_be_bytes());
        let v_tkhd = mk_full_box(b"tkhd", 0, 3, &v_tkhd_b);

        let mut elst_b = Vec::new();
        elst_b.extend_from_slice(&1u32.to_be_bytes());
        elst_b.extend_from_slice(&8000u32.to_be_bytes());
        elst_b.extend_from_slice(&24_000i32.to_be_bytes());
        elst_b.extend_from_slice(&1i16.to_be_bytes());
        elst_b.extend_from_slice(&0i16.to_be_bytes());
        let v_edts = mk_box(b"edts", &mk_full_box(b"elst", 0, 0, &elst_b));

        let mut v_mdhd_b = vec![0u8; 20];
        v_mdhd_b[8..12].copy_from_slice(&24_000u32.to_be_bytes());
        v_mdhd_b[12..16].copy_from_slice(&(8 * 24_000u32).to_be_bytes());
        // 'eng' packed: (5<<10)|(14<<5)|7 = 0x15C7
        v_mdhd_b[16..18].copy_from_slice(&0x15C7u16.to_be_bytes());
        let v_mdhd = mk_full_box(b"mdhd", 0, 0, &v_mdhd_b);

        let mut v_hdlr_b = vec![0u8; 21];
        v_hdlr_b[4..8].copy_from_slice(b"vide");
        let v_hdlr = mk_full_box(b"hdlr", 0, 0, &v_hdlr_b);

        let mut avc1_b = vec![0u8; 78];
        avc1_b[24..26].copy_from_slice(&1280u16.to_be_bytes());
        avc1_b[26..28].copy_from_slice(&720u16.to_be_bytes());
        avc1_b.extend_from_slice(&mk_box(b"avcC", &sample_avcc()));
        let mut pasp_b = Vec::new();
        pasp_b.extend_from_slice(&1u32.to_be_bytes());
        pasp_b.extend_from_slice(&1u32.to_be_bytes());
        avc1_b.extend_from_slice(&mk_box(b"pasp", &pasp_b));
        let entry_tag = if encrypt_video { b"encv" } else { b"avc1" };
        let mut v_stsd_b = 1u32.to_be_bytes().to_vec();
        v_stsd_b.extend_from_slice(&mk_box(entry_tag, &avc1_b));
        let v_stsd = mk_full_box(b"stsd", 0, 0, &v_stsd_b);

        let mut v_stts_b = 1u32.to_be_bytes().to_vec();
        v_stts_b.extend_from_slice(&8u32.to_be_bytes());
        v_stts_b.extend_from_slice(&24_000u32.to_be_bytes());
        let v_stts = mk_full_box(b"stts", 0, 0, &v_stts_b);

        // ctts v0: [24000, 48000, 0, 24000] repeated twice (so pts = [0, 2, 1, 3, 4, 6, 5, 7] sec!)
        let mut v_ctts_b = 8u32.to_be_bytes().to_vec();
        for &off in &[24_000u32, 48_000, 0, 24_000, 24_000, 48_000, 0, 24_000] {
            v_ctts_b.extend_from_slice(&1u32.to_be_bytes());
            v_ctts_b.extend_from_slice(&off.to_be_bytes());
        }
        let v_ctts = mk_full_box(b"ctts", 0, 0, &v_ctts_b);

        // stss: samples 1 and 5 (0-based 0 and 4)
        let mut v_stss_b = 2u32.to_be_bytes().to_vec();
        v_stss_b.extend_from_slice(&1u32.to_be_bytes());
        v_stss_b.extend_from_slice(&5u32.to_be_bytes());
        let v_stss = mk_full_box(b"stss", 0, 0, &v_stss_b);

        // stsc: 1 chunk holding all 8 samples
        let mut v_stsc_b = 1u32.to_be_bytes().to_vec();
        v_stsc_b.extend_from_slice(&1u32.to_be_bytes());
        v_stsc_b.extend_from_slice(&8u32.to_be_bytes());
        v_stsc_b.extend_from_slice(&1u32.to_be_bytes());
        let v_stsc = mk_full_box(b"stsc", 0, 0, &v_stsc_b);

        let mut v_stsz_b = 0u32.to_be_bytes().to_vec();
        v_stsz_b.extend_from_slice(&8u32.to_be_bytes());
        for sz in &vid_sizes {
            v_stsz_b.extend_from_slice(&sz.to_be_bytes());
        }
        let v_stsz = mk_full_box(b"stsz", 0, 0, &v_stsz_b);

        // Use co64 for video to test 64-bit chunk offsets.
        let mut v_co64_b = 1u32.to_be_bytes().to_vec();
        v_co64_b.extend_from_slice(&vid_offsets[0].to_be_bytes());
        let v_co64 = mk_full_box(b"co64", 0, 0, &v_co64_b);

        let mut v_stbl_b = Vec::new();
        for b in [v_stsd, v_stts, v_ctts, v_stss, v_stsc, v_stsz, v_co64] {
            v_stbl_b.extend_from_slice(&b);
        }
        let v_minf = mk_box(b"minf", &mk_box(b"stbl", &v_stbl_b));
        let mut v_mdia_b = Vec::new();
        v_mdia_b.extend_from_slice(&v_mdhd);
        v_mdia_b.extend_from_slice(&v_hdlr);
        v_mdia_b.extend_from_slice(&v_minf);
        let mut v_trak_b = Vec::new();
        v_trak_b.extend_from_slice(&v_tkhd);
        v_trak_b.extend_from_slice(&v_edts);
        v_trak_b.extend_from_slice(&mk_box(b"mdia", &v_mdia_b));
        let v_trak = mk_box(b"trak", &v_trak_b);

        // Audio trak 1 (AAC)
        let mut a1_tkhd_b = vec![0u8; 80];
        a1_tkhd_b[8..12].copy_from_slice(&2u32.to_be_bytes());
        let a1_tkhd = mk_full_box(b"tkhd", 0, 3, &a1_tkhd_b);
        let mut a1_mdhd_b = vec![0u8; 20];
        a1_mdhd_b[8..12].copy_from_slice(&48_000u32.to_be_bytes());
        a1_mdhd_b[12..16].copy_from_slice(&(8 * 48_000u32).to_be_bytes());
        let a1_mdhd = mk_full_box(b"mdhd", 0, 0, &a1_mdhd_b);
        let mut a1_hdlr_b = vec![0u8; 21];
        a1_hdlr_b[4..8].copy_from_slice(b"soun");
        let a1_hdlr = mk_full_box(b"hdlr", 0, 0, &a1_hdlr_b);

        let esds_payload: Vec<u8> = vec![
            0x03, 0x19, 0x00, 0x00, 0x00, // ES_Descriptor
            0x04, 0x11, 0x40, 0x15, 0x00, 0x00, 0x00, // DecoderConfig (OTI=0x40)
            0x00, 0x01, 0xF4, 0x00, // maxBitrate=128000
            0x00, 0x01, 0xF4, 0x00, // avgBitrate=128000
            0x05, 0x02, 0x11, 0x90, // DecoderSpecificInfo = AAC-LC 48kHz stereo
            0x06, 0x01, 0x02, // SLConfig
        ];
        let mut mp4a_b = vec![0u8; 28];
        mp4a_b[16..18].copy_from_slice(&2u16.to_be_bytes());
        mp4a_b[18..20].copy_from_slice(&16u16.to_be_bytes());
        mp4a_b[24..28].copy_from_slice(&(48_000u32 << 16).to_be_bytes());
        mp4a_b.extend_from_slice(&mk_full_box(b"esds", 0, 0, &esds_payload));
        let mut a1_stsd_b = 1u32.to_be_bytes().to_vec();
        a1_stsd_b.extend_from_slice(&mk_box(b"mp4a", &mp4a_b));
        let a1_stsd = mk_full_box(b"stsd", 0, 0, &a1_stsd_b);

        let mut a1_stts_b = 1u32.to_be_bytes().to_vec();
        a1_stts_b.extend_from_slice(&8u32.to_be_bytes());
        a1_stts_b.extend_from_slice(&48_000u32.to_be_bytes()); // 1s each
        let a1_stts = mk_full_box(b"stts", 0, 0, &a1_stts_b);

        let mut a1_stsc_b = 1u32.to_be_bytes().to_vec();
        a1_stsc_b.extend_from_slice(&1u32.to_be_bytes());
        a1_stsc_b.extend_from_slice(&8u32.to_be_bytes());
        a1_stsc_b.extend_from_slice(&1u32.to_be_bytes());
        let a1_stsc = mk_full_box(b"stsc", 0, 0, &a1_stsc_b);

        let mut a1_stsz_b = (aac_sizes[0]).to_be_bytes().to_vec();
        a1_stsz_b.extend_from_slice(&8u32.to_be_bytes());
        let a1_stsz = mk_full_box(b"stsz", 0, 0, &a1_stsz_b);

        let mut a1_stco_b = 1u32.to_be_bytes().to_vec();
        a1_stco_b.extend_from_slice(&(aac_offsets[0] as u32).to_be_bytes());
        let a1_stco = mk_full_box(b"stco", 0, 0, &a1_stco_b);

        let mut a1_stbl_b = Vec::new();
        for b in [a1_stsd, a1_stts, a1_stsc, a1_stsz, a1_stco] {
            a1_stbl_b.extend_from_slice(&b);
        }
        let mut a1_mdia_b = Vec::new();
        a1_mdia_b.extend_from_slice(&a1_mdhd);
        a1_mdia_b.extend_from_slice(&a1_hdlr);
        a1_mdia_b.extend_from_slice(&mk_box(b"minf", &mk_box(b"stbl", &a1_stbl_b)));
        let mut a1_trak_b = Vec::new();
        a1_trak_b.extend_from_slice(&a1_tkhd);
        a1_trak_b.extend_from_slice(&mk_box(b"mdia", &a1_mdia_b));
        let a1_trak = mk_box(b"trak", &a1_trak_b);

        // Audio trak 2 (AC-3 5.1)
        let mut a2_tkhd_b = vec![0u8; 80];
        a2_tkhd_b[8..12].copy_from_slice(&3u32.to_be_bytes());
        let a2_tkhd = mk_full_box(b"tkhd", 0, 3, &a2_tkhd_b);
        let mut a2_mdhd_b = vec![0u8; 20];
        a2_mdhd_b[8..12].copy_from_slice(&48_000u32.to_be_bytes());
        a2_mdhd_b[12..16].copy_from_slice(&(8 * 48_000u32).to_be_bytes());
        let a2_mdhd = mk_full_box(b"mdhd", 0, 0, &a2_mdhd_b);
        let mut a2_hdlr_b = vec![0u8; 21];
        a2_hdlr_b[4..8].copy_from_slice(b"soun");
        let a2_hdlr = mk_full_box(b"hdlr", 0, 0, &a2_hdlr_b);

        let mut ac3_entry_b = vec![0u8; 28];
        ac3_entry_b[16..18].copy_from_slice(&6u16.to_be_bytes());
        ac3_entry_b[18..20].copy_from_slice(&16u16.to_be_bytes());
        ac3_entry_b[24..28].copy_from_slice(&(48_000u32 << 16).to_be_bytes());
        // dac3: fscod=0 (48kHz), bsid=8, bsmod=0, acmod=7 (3/2), lfeon=1 -> 6ch
        let dac3_bits: u32 = (8 << 17) | (7 << 11) | (1 << 10) | (14 << 5);
        ac3_entry_b.extend_from_slice(&mk_box(
            b"dac3",
            &[
                ((dac3_bits >> 16) & 0xFF) as u8,
                ((dac3_bits >> 8) & 0xFF) as u8,
                (dac3_bits & 0xFF) as u8,
            ],
        ));
        let mut a2_stsd_b = 1u32.to_be_bytes().to_vec();
        a2_stsd_b.extend_from_slice(&mk_box(b"ac-3", &ac3_entry_b));
        let a2_stsd = mk_full_box(b"stsd", 0, 0, &a2_stsd_b);

        let mut a2_stts_b = 1u32.to_be_bytes().to_vec();
        a2_stts_b.extend_from_slice(&8u32.to_be_bytes());
        a2_stts_b.extend_from_slice(&48_000u32.to_be_bytes());
        let a2_stts = mk_full_box(b"stts", 0, 0, &a2_stts_b);

        let mut a2_stsc_b = 1u32.to_be_bytes().to_vec();
        a2_stsc_b.extend_from_slice(&1u32.to_be_bytes());
        a2_stsc_b.extend_from_slice(&8u32.to_be_bytes());
        a2_stsc_b.extend_from_slice(&1u32.to_be_bytes());
        let a2_stsc = mk_full_box(b"stsc", 0, 0, &a2_stsc_b);

        let mut a2_stsz_b = (ac3_sizes[0]).to_be_bytes().to_vec();
        a2_stsz_b.extend_from_slice(&8u32.to_be_bytes());
        let a2_stsz = mk_full_box(b"stsz", 0, 0, &a2_stsz_b);

        let mut a2_stco_b = 1u32.to_be_bytes().to_vec();
        a2_stco_b.extend_from_slice(&(ac3_offsets[0] as u32).to_be_bytes());
        let a2_stco = mk_full_box(b"stco", 0, 0, &a2_stco_b);

        let mut a2_stbl_b = Vec::new();
        for b in [a2_stsd, a2_stts, a2_stsc, a2_stsz, a2_stco] {
            a2_stbl_b.extend_from_slice(&b);
        }
        let mut a2_mdia_b = Vec::new();
        a2_mdia_b.extend_from_slice(&a2_mdhd);
        a2_mdia_b.extend_from_slice(&a2_hdlr);
        a2_mdia_b.extend_from_slice(&mk_box(b"minf", &mk_box(b"stbl", &a2_stbl_b)));
        let mut a2_trak_b = Vec::new();
        a2_trak_b.extend_from_slice(&a2_tkhd);
        a2_trak_b.extend_from_slice(&mk_box(b"mdia", &a2_mdia_b));
        let a2_trak = mk_box(b"trak", &a2_trak_b);

        let mut moov_b = Vec::new();
        moov_b.extend_from_slice(&mvhd);
        moov_b.extend_from_slice(&v_trak);
        moov_b.extend_from_slice(&a1_trak);
        moov_b.extend_from_slice(&a2_trak);
        if include_mvex {
            moov_b.extend_from_slice(&mk_box(b"mvex", &[]));
        }
        let moov = mk_box(b"moov", &moov_b);

        let mut file_bytes = Vec::new();
        file_bytes.extend_from_slice(&ftyp);
        file_bytes.extend_from_slice(&mdat);
        file_bytes.extend_from_slice(&moov);
        file_bytes
    }

    fn write_tmp_file(tag: &str, bytes: &[u8]) -> File {
        let p = std::env::temp_dir().join(format!(
            "goby-mp4-demux-{}-{}.mp4",
            tag,
            std::process::id()
        ));
        std::fs::write(&p, bytes).unwrap();
        let f = OpenOptions::new().read(true).open(&p).unwrap();
        let _ = std::fs::remove_file(&p);
        f
    }

    #[test]
    fn mp4_parse_index_init_segment_and_gbra_end_to_end() {
        let bytes = build_synthetic_mp4(false, false);
        assert!(looks_like_mp4(&bytes));
        let file = write_tmp_file("e2e", &bytes);
        let mp4 = ParsedMp4::parse(&file, bytes.len() as u64).expect("parse synthetic mp4");
        assert_eq!(mp4.tracks.len(), 3);
        assert_eq!(mp4.duration_ms, 8_000);

        // 1. build_index
        let idx = mp4
            .build_index(&BuildIndexSpec {
                grid_ms: 4_000,
                ..Default::default()
            })
            .expect("build_index");
        assert_eq!(idx.container, "mp4");
        assert_eq!(idx.video_stream_index, 0);
        let vt = idx.video_track.as_ref().unwrap();
        assert_eq!(vt.codec, "h264");
        assert_eq!(vt.timescale, 24_000);
        assert_eq!(vt.width, 1280);
        assert_eq!(vt.height, 720);
        assert_eq!(vt.language, "eng");
        assert_eq!(idx.audio_tracks.len(), 2);
        assert_eq!(idx.audio_tracks[0].codec, "aac");
        assert_eq!(idx.audio_tracks[1].codec, "ac3");
        assert_eq!(idx.audio_tracks[1].channels, 6);
        assert_eq!(idx.keyframes.len(), 2);
        assert_eq!(idx.keyframes[0].time_ms, 0);
        assert_eq!(idx.keyframes[1].time_ms, 4_000);
        assert_eq!(idx.segments.len(), 2);
        assert_eq!((idx.segments[0].start_ms, idx.segments[0].end_ms), (0, 4_000));
        assert_eq!(
            (idx.segments[1].start_ms, idx.segments[1].end_ms),
            (4_000, 8_000)
        );

        // 2. remux_init (video + aac)
        let (v_init, v_init_meta) = mp4
            .remux_init(
                &file,
                &RemuxInitSpec {
                    stream_index: 0,
                    track_id: 1,
                    ..Default::default()
                },
            )
            .ok()
            .expect("video init");
        assert!(find_box(&v_init, b"ftyp").is_some());
        assert!(find_box(&v_init, b"moov").is_some());
        assert_eq!(v_init_meta.timescale, 24_000);

        let (a_init, a_init_meta) = mp4
            .remux_init(
                &file,
                &RemuxInitSpec {
                    stream_index: 1,
                    track_id: 1,
                    ..Default::default()
                },
            )
            .ok()
            .expect("audio init");
        assert!(find_box(&a_init, b"moov").is_some());
        assert_eq!(a_init_meta.timescale, 48_000);

        // 3. remux_segment (seg 0: 0..4000ms -> 4 video samples)
        let cancel = Arc::new(CancelState::new());
        let mut seg_out = Vec::new();
        let seg_meta = mp4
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
            .expect("remux_segment");
        assert_eq!(seg_meta.sample_count, 4);
        assert_eq!(seg_meta.base_decode_time, 0);
        assert_eq!(seg_meta.duration_ticks, 96_000);
        assert_eq!(seg_meta.bytes_written as usize, seg_out.len());
        assert!(find_box(&seg_out, b"styp").is_some());
        assert!(find_box(&seg_out, b"moof").is_some());
        assert!(find_box(&seg_out, b"mdat").is_some());

        // 3b. remux_segment (seg 1: 4000..8000ms must align with elst-shifted index!)
        let mut seg1_out = Vec::new();
        let seg1_meta = mp4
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
            .expect("remux_segment seg 1");
        assert_eq!(seg1_meta.sample_count, 4);
        assert_eq!(seg1_meta.base_decode_time, 96_000);

        // 4. remux_raw_audio (AC-3 track 2, 4000..8000ms -> 4 GBRA packets in 1 write)
        let mut gbra_out = Vec::new();
        let gbra_meta = mp4
            .remux_raw_audio(
                &file,
                &RemuxRawAudioSpec {
                    stream_index: 2,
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
        assert_eq!(&gbra_out[0..4], b"GBRA");
        assert_eq!(gbra_out[5], GBRA_CODEC_AC3);
        assert_eq!(gbra_meta.bytes_written as usize, gbra_out.len());
    }

    #[test]
    fn mp4_rejects_fragmented_and_encrypted_containers_for_ffmpeg_fallback() {
        let frag = build_synthetic_mp4(true, false);
        let f1 = write_tmp_file("frag", &frag);
        assert!(matches!(
            ParsedMp4::parse(&f1, frag.len() as u64),
            Err(Mp4Error::Unsupported(_))
        ));

        let enc = build_synthetic_mp4(false, true);
        let f2 = write_tmp_file("enc", &enc);
        assert!(matches!(
            ParsedMp4::parse(&f2, enc.len() as u64),
            Err(Mp4Error::Unsupported(_))
        ));
    }

    #[test]
    fn mp4_rejects_multi_segment_elst() {
        let entries = vec![
            ElstEntry {
                segment_duration: 1000,
                media_time: 0,
                rate_int: 1,
                rate_frac: 0,
            },
            ElstEntry {
                segment_duration: 1000,
                media_time: 5000,
                rate_int: 1,
                rate_frac: 0,
            },
        ];
        assert!(matches!(
            resolve_elst_offset(&entries, 1000, 24000),
            Err(Mp4Error::Unsupported(_))
        ));
    }

    #[test]
    fn mp4_rejects_oversized_and_oom_amplifying_stsz_sample_entries() {
        let huge = (goby_mediaframe::MAX_STANDALONE_BOX_BYTES as u32) + 1;
        // Uniform stsz > MAX_STANDALONE_BOX_BYTES
        let mut uniform_stsz = vec![0u8; 12];
        uniform_stsz[4..8].copy_from_slice(&huge.to_be_bytes());
        uniform_stsz[8..12].copy_from_slice(&1u32.to_be_bytes());
        assert!(matches!(
            expand_sample_tables(
                None,
                None,
                None,
                None,
                Some(&uniform_stsz),
                None,
                None,
                None,
                0,
                u64::MAX,
            ),
            Err(Mp4TableError::Unsupported(_))
        ));

        // 1 KiB file claiming 20_000_000 uniform 1-byte samples must fail before allocating.
        let mut oom_stsz = vec![0u8; 12];
        oom_stsz[4..8].copy_from_slice(&1u32.to_be_bytes());
        oom_stsz[8..12].copy_from_slice(&(MAX_SAMPLES_PER_TRACK as u32).to_be_bytes());
        assert!(matches!(
            expand_sample_tables(
                None,
                None,
                None,
                None,
                Some(&oom_stsz),
                None,
                None,
                None,
                0,
                1024,
            ),
            Err(Mp4TableError::Invalid(_))
        ));

        // Per-sample stsz entry > MAX_STANDALONE_BOX_BYTES
        let mut table_stsz = vec![0u8; 16];
        table_stsz[8..12].copy_from_slice(&1u32.to_be_bytes());
        table_stsz[12..16].copy_from_slice(&huge.to_be_bytes());
        assert!(matches!(
            expand_sample_tables(
                None,
                None,
                None,
                None,
                Some(&table_stsz),
                None,
                None,
                None,
                0,
                u64::MAX,
            ),
            Err(Mp4TableError::Unsupported(_))
        ));
    }

    #[test]
    fn mp4_elst_init_segment_aligns_bframe_pts_zero_and_lazy_expands_only_accessed_tracks() {
        let bytes = build_synthetic_mp4(false, false);
        let file = write_tmp_file("lazy-elst", &bytes);
        let mp4 = ParsedMp4::parse(&file, bytes.len() as u64).expect("parse synthetic mp4");

        // 1. Parse must NOT eagerly expand any track's sample table.
        assert!(!mp4.tracks[0].is_sample_table_expanded());
        assert!(!mp4.tracks[1].is_sample_table_expanded());
        assert!(!mp4.tracks[2].is_sample_table_expanded());
        let before_bytes = mp4.estimated_heap_bytes();

        // 2. remux_init emits compliant edts/elst (media_time=24_000) WITHOUT expanding samples.
        let (v_init, _) = mp4
            .remux_init(
                &file,
                &RemuxInitSpec {
                    stream_index: 0,
                    track_id: 1,
                    ..Default::default()
                },
            )
            .ok()
            .expect("video init");
        assert!(!mp4.tracks[0].is_sample_table_expanded());
        let moov = find_box(&v_init, b"moov").unwrap();
        let trak = find_box(&moov[8..], b"trak").unwrap();
        let edts = find_box(&trak[8..], b"edts").expect("video moov must carry edts");
        let elst = find_box(&edts[8..], b"elst").expect("edts must carry elst");
        assert_eq!(elst[8], 0);
        let seg_dur = u32::from_be_bytes([elst[16], elst[17], elst[18], elst[19]]);
        let media_time = i32::from_be_bytes([elst[20], elst[21], elst[22], elst[23]]);
        assert_eq!(seg_dur, 0);
        assert_eq!(media_time, 24_000);

        // 3. build_index expands ONLY the target video track and immediately reclaims
        //    its `raw_stbl` bytes; audio tracks remain unexpanded with `raw_stbl` intact.
        assert!(mp4.tracks[0].raw_stbl_len() > 0);
        let _idx = mp4
            .build_index(&BuildIndexSpec {
                grid_ms: 4_000,
                ..Default::default()
            })
            .expect("build_index");
        assert!(mp4.tracks[0].is_sample_table_expanded());
        assert_eq!(
            mp4.tracks[0].raw_stbl_len(),
            0,
            "raw_stbl must be reclaimed immediately after OnceLock expansion"
        );
        assert!(!mp4.tracks[1].is_sample_table_expanded());
        assert!(mp4.tracks[1].raw_stbl_len() > 0);
        assert!(!mp4.tracks[2].is_sample_table_expanded());
        assert!(mp4.tracks[2].raw_stbl_len() > 0);
        assert_ne!(mp4.estimated_heap_bytes(), before_bytes);

        // 4. Verify Segment 0 first sample media_pts - elst.media_time == 0 and DTS <= PTS.
        let cancel = Arc::new(CancelState::new());
        let mut seg0 = Vec::new();
        let seg0_meta = mp4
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
        let moof = find_box(&seg0, b"moof").unwrap();
        let traf = find_box(&moof[8..], b"traf").unwrap();
        let trun = find_box(&traf[8..], b"trun").unwrap();
        let trun_ver = trun[8];
        assert_eq!(trun_ver, 0, "all Closed-GOP cts_offsets must be non-negative (DTS <= PTS)");
        // trun layout: hdr(8)+ver/flags(4)+count(4)+data_off(4)+first_flags(4) = 24, then (dur,size,cto)
        let first_cto = u32::from_be_bytes([trun[32], trun[33], trun[34], trun[35]]) as i64;
        let movie_pts0 = (seg0_meta.base_decode_time as i64) + first_cto - (media_time as i64);
        assert_eq!(movie_pts0, 0, "elst must align PTS[0] == 0 with audio");

        // 5. Audio track 1 still stays unexpanded even after track 2 is remuxed.
        let mut gbra = Vec::new();
        let _ = mp4
            .remux_raw_audio(
                &file,
                &RemuxRawAudioSpec {
                    stream_index: 2,
                    start_ms: 0,
                    end_ms: 4_000,
                    ..Default::default()
                },
                &mut gbra,
                0,
                &cancel,
            )
            .ok()
            .expect("track 2 gbra");
        assert!(!mp4.tracks[1].is_sample_table_expanded());
        assert!(mp4.tracks[2].is_sample_table_expanded());
    }

    #[test]
    fn mp4_dec3_71_and_high_sample_rate_dts_are_parsed_accurately() {
        // 7.1 E-AC-3 dec3: 5.1 independent (acmod=7, lfeon=1, fscod=0 -> 48kHz, 6ch)
        // + 1 dependent substream (num_dep_sub=1) with chan_loc=0x080 (Lrs/Rrs pair -> +2ch = 8ch).
        let sub: u32 = (0 << 22) | (16 << 17) | (7 << 9) | (1 << 8) | (1 << 1);
        let dec3_71 = [
            0x0F,
            0x00,
            ((sub >> 16) & 0xFF) as u8,
            ((sub >> 8) & 0xFF) as u8,
            (sub & 0xFF) as u8,
            0x80,
        ];
        assert_eq!(parse_dec3(&dec3_71), Some((48_000, 8)));

        // 5.1 E-AC-3 dec3 (num_dep_sub=0 -> 6ch).
        let sub51: u32 = (0 << 22) | (16 << 17) | (7 << 9) | (1 << 8);
        let dec3_51 = [
            0x0F,
            0x00,
            ((sub51 >> 16) & 0xFF) as u8,
            ((sub51 >> 8) & 0xFF) as u8,
            (sub51 & 0xFF) as u8,
        ];
        assert_eq!(parse_dec3(&dec3_51), Some((48_000, 6)));

        // 96 kHz dtsh AudioSampleEntry v0 with 16.16 truncated sample_rate (96000 & 0xFFFF = 30464)
        // must recover 96_000 Hz from mdhd_timescale.
        let mut dtsh_body = vec![0u8; 28];
        dtsh_body[16..18].copy_from_slice(&6u16.to_be_bytes());
        dtsh_body[18..20].copy_from_slice(&24u16.to_be_bytes());
        let trunc_sr = (96_000u32 & 0xFFFF) << 16;
        dtsh_body[24..28].copy_from_slice(&trunc_sr.to_be_bytes());
        let mut track = Mp4Track {
            stream_index: 1,
            track_id: 2,
            kind: Mp4TrackKind::Audio,
            codec_name: String::new(),
            raw_codec_id: String::new(),
            cmaf_codec: None,
            raw_audio_codec_id: GBRA_CODEC_UNKNOWN,
            is_text_subtitle: false,
            mdhd_timescale: 96_000,
            duration_ticks: 0,
            language: String::new(),
            title: String::new(),
            is_default: true,
            is_forced: false,
            width: 0,
            height: 0,
            bit_depth: 0,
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
            sample_rate: 0,
            channels: 0,
            sample_size: 16,
            avg_bitrate: 0,
            max_bitrate: 0,
            codec_config: Vec::new(),
            raw_audio_config: Vec::new(),
            edit_offset: 0,
            file_size: 0,
            sample_count: 0,
            first_stts_delta: 0,
            first_sample_extent: None,
            is_vfr: false,
            raw_stbl: Mutex::new(Vec::new()),
            sample_table: OnceLock::new(),
        };
        let entry = ChildBox {
            fourcc: *b"dtsh",
            body: &dtsh_body,
        };
        parse_audio_sample_entry(&entry, &mut track).expect("parse 96kHz dtsh");
        assert_eq!(track.codec_name, "dts");
        assert_eq!(track.sample_rate, 96_000);
        assert_eq!(track.channels, 6);
    }

    #[test]
    fn mp4_stz2_oom_guard_and_truncated_stts_are_rejected_and_demux_cache_reconciles_raw_stbl_reclaim()
    {
        // 1. Crafted 12-byte stz2 claiming 20_000_000 16-bit samples must be rejected
        //    BEFORE Vec::with_capacity in both validate_stbl_headers and expand_sample_tables.
        let mut crafted_stz2 = vec![0u8; 12];
        crafted_stz2[7] = 16; // field_size = 16 bits
        crafted_stz2[8..12].copy_from_slice(&(MAX_SAMPLES_PER_TRACK as u32).to_be_bytes());
        assert!(matches!(
            validate_stz2(&crafted_stz2),
            Err(Mp4TableError::Invalid("truncated stz2"))
        ));
        assert!(matches!(
            expand_sample_tables(
                None,
                None,
                None,
                None,
                None,
                Some(&crafted_stz2),
                None,
                None,
                0,
                u64::MAX,
            ),
            Err(Mp4TableError::Invalid("truncated stz2"))
        ));

        // 2. Truncated stts (sum(cnt) = 2 < sample_count = 4) must be rejected cleanly
        //    instead of leaving trailing samples at dts == 0.
        let mut stsz4 = vec![0u8; 12];
        stsz4[4..8].copy_from_slice(&16u32.to_be_bytes()); // uniform 16B
        stsz4[8..12].copy_from_slice(&4u32.to_be_bytes()); // 4 samples
        let mut stco1 = vec![0u8; 12];
        stco1[4..8].copy_from_slice(&1u32.to_be_bytes());
        stco1[8..12].copy_from_slice(&0u32.to_be_bytes());
        let mut stsc1 = vec![0u8; 20];
        stsc1[4..8].copy_from_slice(&1u32.to_be_bytes());
        stsc1[8..12].copy_from_slice(&1u32.to_be_bytes()); // first_chunk = 1
        stsc1[12..16].copy_from_slice(&4u32.to_be_bytes()); // spc = 4
        stsc1[16..20].copy_from_slice(&1u32.to_be_bytes());
        let mut short_stts = vec![0u8; 16];
        short_stts[4..8].copy_from_slice(&1u32.to_be_bytes()); // 1 entry
        short_stts[8..12].copy_from_slice(&2u32.to_be_bytes()); // covers only 2 of 4 samples!
        short_stts[12..16].copy_from_slice(&1000u32.to_be_bytes());

        assert!(matches!(
            validate_stbl_headers(
                Some(&short_stts),
                Some(&stsc1),
                Some(&stsz4),
                None,
                Some(&stco1),
                None,
                1024,
            ),
            Err(Mp4Error::Invalid("stts did not cover all samples"))
        ));
        assert!(matches!(
            expand_sample_tables(
                Some(&short_stts),
                None,
                None,
                Some(&stsc1),
                Some(&stsz4),
                None,
                Some(&stco1),
                None,
                0,
                1024,
            ),
            Err(Mp4TableError::Invalid("stts did not cover all samples"))
        ));

        // 3. DemuxCache::get reconciles total_bytes when raw_stbl is reclaimed on expansion
        //    (both shrinkage on small fixtures and growth on larger tables).
        use crate::demux_cache::{CachedContainer, DemuxCache, FileIdentity};
        let bytes = build_synthetic_mp4(false, false);
        let file = write_tmp_file("cache-reclaim", &bytes);
        let mp4 = Arc::new(ParsedMp4::parse(&file, bytes.len() as u64).expect("parse"));
        let key = FileIdentity {
            dev: 1,
            ino: 999,
            size: bytes.len() as u64,
            mtime_sec: 1,
            mtime_nsec: 0,
        };
        let initial_bytes = mp4.estimated_heap_bytes();
        let mut cache = DemuxCache::new(16, 1024 * 1024);
        cache.insert(key, CachedContainer::Mp4(Arc::clone(&mp4)), initial_bytes);
        assert_eq!(cache.total_bytes(), initial_bytes);

        // Expand track 0 -> raw_stbl freed, estimated_heap_bytes changes (shrinks on 8-sample fixture).
        assert!(mp4.tracks[0].sample_table().is_ok());
        assert_eq!(mp4.tracks[0].raw_stbl_len(), 0);
        let after_bytes = mp4.estimated_heap_bytes();
        assert_ne!(after_bytes, initial_bytes);
        assert!(cache.get(&key).is_some());
        assert_eq!(
            cache.total_bytes(),
            after_bytes,
            "DemuxCache::get must reconcile total_bytes on both growth and shrinkage"
        );
    }

    #[test]
    fn mp4_parse_chpl_chapters_v1_extracts_start_end_and_titles() {
        let mut chpl = Vec::new();
        chpl.push(1); // version 1
        chpl.extend_from_slice(&[0, 0, 0]); // flags
        chpl.push(0); // reserved
        chpl.extend_from_slice(&2u32.to_be_bytes()); // count = 2
        // Chapter 1: 0ms, "Intro"
        chpl.extend_from_slice(&0u64.to_be_bytes());
        chpl.push(5);
        chpl.extend_from_slice(b"Intro");
        // Chapter 2: 90_000ms (90_000 * 10_000 100ns units), "Main"
        chpl.extend_from_slice(&(90_000u64 * 10_000).to_be_bytes());
        chpl.push(4);
        chpl.extend_from_slice(b"Main");

        let parsed = parse_chpl_chapters(&chpl, 600_000);
        assert_eq!(parsed.len(), 2);
        assert_eq!(parsed[0], ProbeChapterFact { start_ms: 0, end_ms: 90_000, title: "Intro".into() });
        assert_eq!(parsed[1], ProbeChapterFact { start_ms: 90_000, end_ms: 600_000, title: "Main".into() });
    }

    #[test]
    fn mp4_fast_start_parse_for_probe_stops_after_moov_and_skips_stbl_clone() {
        use std::sync::Mutex;

        struct RecordingSource {
            data: Vec<u8>,
            max_offset: Mutex<u64>,
        }
        impl PreadSource for RecordingSource {
            fn read_at_pos(&self, buf: &mut [u8], offset: u64) -> std::io::Result<usize> {
                let start = (offset as usize).min(self.data.len());
                let n = buf.len().min(self.data.len() - start);
                buf[..n].copy_from_slice(&self.data[start..start + n]);
                let mut m = self.max_offset.lock().unwrap();
                *m = (*m).max(offset.saturating_add(n as u64));
                Ok(n)
            }
        }

        let mut bytes = build_synthetic_mp4(false, false);
        let moov_end_bound = bytes.len() as u64;
        // Append a trailing 256 KiB free box simulating a huge post-moov mdat/tail.
        bytes.extend_from_slice(&mk_box(b"free", &vec![0u8; 256 * 1024]));

        let src = RecordingSource {
            data: bytes.clone(),
            max_offset: Mutex::new(0),
        };
        let mp4 = ParsedMp4::parse_for_probe(&src, bytes.len() as u64).expect("parse_for_probe");
        assert!(
            *src.max_offset.lock().unwrap() <= moov_end_bound,
            "fast-start parse must stop right after moov without reading trailing boxes"
        );
        let vt = mp4
            .tracks
            .iter()
            .find(|t| t.kind == Mp4TrackKind::Video)
            .expect("video track");
        assert!(vt.first_sample_extent.is_some(), "O(1) first_sample_extent must be populated");
        assert!(
            vt.raw_stbl.lock().unwrap().is_empty(),
            "parse_for_probe must not clone raw_stbl bytes"
        );
    }
}
