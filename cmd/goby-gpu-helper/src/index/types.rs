use std::fmt;

pub const MILLISECONDS_PER_SECOND: i64 = 1_000;

pub const MAX_MP4_MOOV_BYTES: usize = 32 << 20; // 32 MiB
pub const MAX_INDEX_MEMORY_BYTES: usize = 24 << 20; // 24 MiB
pub const MAX_MKV_CUES_BYTES: usize = 8 << 20; // 8 MiB
pub const MAX_MKV_HEADER_ELEMENT_BYTES: usize = 8 << 20; // 8 MiB
pub const MAX_MKV_CLUSTER_BYTES: usize = 256 << 20; // 256 MiB
pub const MAX_MKV_BLOCK_BYTES: usize = 32 << 20; // 32 MiB
pub const MKV_TRAILING_CUES_SCAN_BYTES: u64 = 64 << 10; // 64 KiB
pub const MAX_MKV_REORDER_DEPTH: usize = 16;
pub const MKV_CLUSTER_SINGLE_READ_CAP: usize = 8 << 20; // 8 MiB
pub const MP4_TIME_CHECKPOINT_INTERVAL: u32 = 1024;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum IndexError {
    Unsupported(String),
    Io(String),
}

impl IndexError {
    pub fn unsupported(reason: impl Into<String>) -> Self {
        Self::Unsupported(reason.into())
    }

    pub fn io(msg: impl Into<String>) -> Self {
        Self::Io(msg.into())
    }
}

impl fmt::Display for IndexError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Unsupported(r) => write!(f, "cmaf: unsupported: {}", r),
            Self::Io(m) => write!(f, "cmaf: io: {}", m),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Codec {
    H264,
    Hevc,
    Av1,
    Aac,
    Opus,
    Ac3,
    Eac3,
    Flac,
    TrueHd,
    Dts,
    Pcm,
    Vorbis,
    Mp3,
    Mp2,
    Other,
}

impl Codec {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::H264 => "h264",
            Self::Hevc => "hevc",
            Self::Av1 => "av1",
            Self::Aac => "aac",
            Self::Opus => "opus",
            Self::Ac3 => "ac3",
            Self::Eac3 => "eac3",
            Self::Flac => "flac",
            Self::TrueHd => "truehd",
            Self::Dts => "dts",
            Self::Pcm => "pcm",
            Self::Vorbis => "vorbis",
            Self::Mp3 => "mp3",
            Self::Mp2 => "mp2",
            Self::Other => "other",
        }
    }

    pub fn is_video(self) -> bool {
        matches!(self, Self::H264 | Self::Hevc | Self::Av1)
    }

    pub fn is_audio(self) -> bool {
        matches!(
            self,
            Self::Aac | Self::Opus | Self::Ac3 | Self::Eac3 | Self::Flac
        )
    }

    pub fn is_any_audio(self) -> bool {
        self.is_audio()
            || matches!(
                self,
                Self::TrueHd
                    | Self::Dts
                    | Self::Pcm
                    | Self::Vorbis
                    | Self::Mp3
                    | Self::Mp2
                    | Self::Other
            )
    }

    pub fn is_valid_cmaf(self) -> bool {
        self.is_video() || self.is_audio()
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ColorInfo {
    pub colour_primaries: u16,
    pub transfer_characteristics: u16,
    pub matrix_coefficients: u16,
    pub full_range: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TrackConfig {
    pub track_id: u32,
    pub codec: Codec,
    pub timescale: u32,
    pub duration: u64,
    pub language: String,

    pub width: u16,
    pub height: u16,
    pub pixel_aspect: [u32; 2],
    pub color_info: Option<ColorInfo>,

    pub sample_entry_type: String,
    pub mastering_display: Vec<u8>,
    pub content_light_level: Vec<u8>,
    pub dv_config_box_type: String,
    pub dv_config: Vec<u8>,

    pub sample_rate: u32,
    pub channels: u16,
    pub sample_size: u16,

    pub codec_config: Vec<u8>,
    pub default_sample_duration: u32,
    pub default_sample_size: u32,
    pub nal_length_size: usize,
}

impl Default for TrackConfig {
    fn default() -> Self {
        Self {
            track_id: 0,
            codec: Codec::Other,
            timescale: 0,
            duration: 0,
            language: String::new(),
            width: 0,
            height: 0,
            pixel_aspect: [0, 0],
            color_info: None,
            sample_entry_type: String::new(),
            mastering_display: Vec::new(),
            content_light_level: Vec::new(),
            dv_config_box_type: String::new(),
            dv_config: Vec::new(),
            sample_rate: 0,
            channels: 0,
            sample_size: 0,
            codec_config: Vec::new(),
            default_sample_duration: 0,
            default_sample_size: 0,
            nal_length_size: 0,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MultiAudioTrack {
    pub container_track_index: i32,
    pub track_number: u64,
    pub codec_id: String,
    pub title: String,
    pub cmaf_muxable: bool,
    pub config: TrackConfig,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SubtitleTrack {
    pub container_track_index: i32,
    pub track_number: u64,
    pub codec_id: String,
    pub language: String,
    pub title: String,
    pub codec_private: Vec<u8>,
    pub default_duration_ns: u64,
    pub is_default: bool,
    pub is_forced: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Keyframe {
    pub sample_index: i32,
    pub pts: i64,
    pub dts: i64,
    pub time_ms: i64,
    pub offset: i64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Mp4SttsEntry {
    pub count: u32,
    pub delta: u32,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Mp4CttsEntry {
    pub count: u32,
    pub offset: i32,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Mp4TimeCheckpoint {
    pub sample_idx: u32,
    pub entry_idx: u32,
    pub entry_offset: u32,
    pub cum_dts: i64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Mp4CtsCheckpoint {
    pub sample_idx: u32,
    pub entry_idx: u32,
    pub entry_offset: u32,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Mp4StscEntry {
    pub first_chunk: u32,
    pub samples_per_chunk: u32,
    pub first_sample: u32,
}

#[derive(Debug, Clone)]
pub struct Mp4TrackTable {
    pub cfg: TrackConfig,
    pub sample_count: u32,
    pub const_size: u32,
    pub sample_sizes: Vec<u32>,
    pub stco32: Vec<u32>,
    pub co64: Vec<u64>,
    pub stsc: Vec<Mp4StscEntry>,
    pub stss: Vec<u32>,
    pub has_stss: bool,
    pub stts: Vec<Mp4SttsEntry>,
    pub stts_checkpts: Vec<Mp4TimeCheckpoint>,
    pub ctts: Vec<Mp4CttsEntry>,
    pub ctts_checkpts: Vec<Mp4CtsCheckpoint>,
    pub total_duration: i64,
    pub edit_shift: i64,
    pub dts_shift: i64,
    pub cts_shift: i32,
    pub raw_elst: Vec<u8>,
}

#[derive(Debug, Clone)]
pub struct Mp4MultiAudioIndex {
    pub file_size: i64,
    pub movie_timescale: u32,
    pub movie_duration: u64,
    pub video: Option<Mp4TrackTable>,
    pub audios: Vec<Mp4TrackTable>,
}

#[derive(Debug, Clone)]
pub struct MkvTrackInfo {
    pub cfg: TrackConfig,
    pub track_number: u64,
    pub default_dur_ns: u64,
    pub need_frame_config: bool,
    pub codec_id: String,
    pub title: String,
    pub cmaf_muxable: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct MkvCueEntry {
    pub cue_time: i64,
    pub time_ms: i64,
    pub cluster_offset: i64,
}

#[derive(Debug, Clone)]
pub struct MkvMultiAudioIndex {
    pub file_size: i64,
    pub seg_data_offset: i64,
    pub seg_end_offset: i64,
    pub timestamp_scale: u64,
    pub video: Option<MkvTrackInfo>,
    pub audios: Vec<MkvTrackInfo>,
    pub raw_header: Vec<u8>,
    pub cues: Vec<MkvCueEntry>,
}

#[derive(Debug, Clone)]
pub enum ContainerTables {
    Mp4(Mp4MultiAudioIndex),
    Mkv(MkvMultiAudioIndex),
}

#[derive(Debug, Clone)]
pub struct MultiAudioIndex {
    pub container: &'static str, // "mp4" | "mkv"
    pub duration_ms: i64,
    pub origin_ms: i64,
    pub video_track: Option<TrackConfig>,
    pub video_track_idx: i32,
    pub audio_tracks: Vec<MultiAudioTrack>,
    pub subtitle_tracks: Vec<SubtitleTrack>,
    pub keyframes: Vec<Keyframe>,
    pub global_max_reorder_depth: usize,
    pub video_reorder_shift: i64,
    pub tables: ContainerTables,
}

/// Exact port of Go `cmaf.RescaleInt64`: round-to-nearest `(val * num) / den`
/// using 128-bit intermediate arithmetic to avoid i64 overflow.
pub fn rescale_i64(val: i64, num: i64, den: i64) -> i64 {
    if val == 0 || num == 0 || den <= 0 {
        return 0;
    }
    let neg = (val < 0) ^ (num < 0);
    let uv = val.unsigned_abs() as u128;
    let un = num.unsigned_abs() as u128;
    let ud = den as u128;
    let q = (uv * un + (ud >> 1)) / ud;
    let q_lo = q as u64;
    if neg {
        -(q_lo as i64)
    } else {
        q_lo as i64
    }
}

pub fn normalize_iso639_lang(raw: &str) -> String {
    let trimmed = raw.trim_end_matches('\0').trim().to_ascii_lowercase();
    if trimmed.is_empty() {
        return "und".to_string();
    }
    let base = match trimmed.find(|c| c == '-' || c == '_') {
        Some(pos) if pos > 0 => &trimmed[..pos],
        _ => trimmed.as_str(),
    };
    if base.len() == 2 {
        return match base {
            "ar" => "ara",
            "cs" => "ces",
            "da" => "dan",
            "de" => "deu",
            "el" => "ell",
            "en" => "eng",
            "es" => "spa",
            "fi" => "fin",
            "fr" => "fra",
            "he" => "heb",
            "hi" => "hin",
            "hu" => "hun",
            "id" => "ind",
            "it" => "ita",
            "ja" => "jpn",
            "ko" => "kor",
            "nl" => "nld",
            "no" => "nor",
            "pl" => "pol",
            "pt" => "por",
            "ro" => "ron",
            "ru" => "rus",
            "sv" => "swe",
            "th" => "tha",
            "tr" => "tur",
            "uk" => "ukr",
            "vi" => "vie",
            "zh" => "zho",
            _ => "und",
        }
        .to_string();
    }
    let bytes = base.as_bytes();
    if bytes.len() == 3
        && bytes[0].is_ascii_lowercase()
        && bytes[1].is_ascii_lowercase()
        && bytes[2].is_ascii_lowercase()
    {
        return base.to_string();
    }
    "und".to_string()
}

/// Shared audio codec config helpers matching `internal/kernel/cmaf/codec.go`.
pub fn opus_head_to_dops(input: &[u8]) -> Result<Vec<u8>, IndexError> {
    if input.len() >= 19 && &input[0..8] == b"OpusHead" {
        let version = input[8];
        if (version & 0xF0) != 0 {
            return Err(IndexError::unsupported("opus_unsupported_version"));
        }
        let channels = input[9];
        if channels == 0 {
            return Err(IndexError::unsupported("opus_zero_channels"));
        }
        let pre_skip = u16::from_le_bytes([input[10], input[11]]);
        let input_sample_rate = u32::from_le_bytes([input[12], input[13], input[14], input[15]]);
        let output_gain = u16::from_le_bytes([input[16], input[17]]);
        let mapping_family = input[18];

        let extra = if mapping_family != 0 {
            let e = 2 + channels as usize;
            if input.len() < 19 + e {
                return Err(IndexError::unsupported("opus_truncated_mapping"));
            }
            e
        } else {
            0
        };

        let mut out = Vec::with_capacity(11 + extra);
        out.push(0); // dOps version 0
        out.push(channels);
        out.extend_from_slice(&pre_skip.to_be_bytes());
        out.extend_from_slice(&input_sample_rate.to_be_bytes());
        out.extend_from_slice(&output_gain.to_be_bytes());
        out.push(mapping_family);
        if extra > 0 {
            out.extend_from_slice(&input[19..19 + extra]);
        }
        return Ok(out);
    }

    if input.len() >= 11 && input[0] == 0 && input[1] > 0 {
        let channels = input[1] as usize;
        let mapping_family = input[10];
        let expected = if mapping_family != 0 {
            11 + 2 + channels
        } else {
            11
        };
        if input.len() < expected {
            return Err(IndexError::unsupported("opus_truncated_dops"));
        }
        return Ok(input[..expected].to_vec());
    }

    Err(IndexError::unsupported("opus_invalid_config"))
}

pub fn build_dfla_payload(input: &[u8]) -> Result<Vec<u8>, IndexError> {
    if input.len() < 38 {
        return Err(IndexError::unsupported("flac_invalid_config"));
    }
    let blocks = if &input[0..4] == b"fLaC" {
        &input[4..]
    } else if input[0..4] == [0, 0, 0, 0] && input.len() >= 42 && (input[4] & 0x7F) == 0 {
        &input[4..]
    } else if (input[0] & 0x7F) == 0 {
        input
    } else {
        return Err(IndexError::unsupported("flac_invalid_config"));
    };

    if blocks.len() < 38 || (blocks[0] & 0x7F) != 0 {
        return Err(IndexError::unsupported("flac_missing_streaminfo"));
    }
    let block_len = ((blocks[1] as usize) << 16) | ((blocks[2] as usize) << 8) | (blocks[3] as usize);
    if block_len < 34 || 4 + block_len > blocks.len() {
        return Err(IndexError::unsupported("flac_truncated_streaminfo"));
    }
    let mut out = Vec::with_capacity(4 + blocks.len());
    out.extend_from_slice(&[0u8; 4]);
    out.extend_from_slice(blocks);
    Ok(out)
}

pub fn parse_flac_metadata(input: &[u8]) -> Option<(u32, u16, u16)> {
    let dfla = build_dfla_payload(input).ok()?;
    if dfla.len() < 4 + 4 + 34 {
        return None;
    }
    let si = &dfla[8..8 + 34];
    let val = u32::from_be_bytes([si[10], si[11], si[12], si[13]]);
    let sr = val >> 12;
    let ch = ((val >> 9) & 0x07) + 1;
    let bd = ((val >> 4) & 0x1F) + 1;
    if sr == 0 || ch == 0 {
        return None;
    }
    Some((sr, ch as u16, bd as u16))
}

const AAC_SAMPLE_RATE_TABLE: [i32; 13] = [
    96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350,
];

pub fn synthesize_aac_asc(aot: i32, sample_rate: i32, channels: i32) -> Result<Vec<u8>, IndexError> {
    if !(1..=30).contains(&aot) || !(1..=8).contains(&channels) {
        return Err(IndexError::unsupported("aac_invalid_params"));
    }
    let sr_idx = AAC_SAMPLE_RATE_TABLE
        .iter()
        .position(|&sr| sr == sample_rate)
        .ok_or_else(|| IndexError::unsupported("aac_unsupported_sample_rate"))?;
    let ch_cfg = if channels == 8 { 7 } else { channels };
    let b0 = ((aot as u8) << 3) | (((sr_idx >> 1) as u8) & 0x07);
    let b1 = (((sr_idx & 0x01) as u8) << 7) | (((ch_cfg as u8) & 0x0F) << 3);
    Ok(vec![b0, b1])
}

struct BitReader<'a> {
    data: &'a [u8],
    pos: usize,
}

impl<'a> BitReader<'a> {
    fn new(data: &'a [u8]) -> Self {
        Self { data, pos: 0 }
    }

    fn read_bits(&mut self, n: usize) -> Option<u32> {
        if n > 32 || self.pos + n > self.data.len() * 8 {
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
        if self.pos + n > self.data.len() * 8 {
            return false;
        }
        self.pos += n;
        true
    }
}

const AC3_SAMPLE_RATE_TABLE: [u32; 3] = [48000, 44100, 32000];
const AC3_CHANNEL_COUNTS: [u16; 8] = [2, 1, 2, 3, 3, 4, 4, 5];

pub fn synthesize_dac3_from_frame(frame: &[u8]) -> Result<(Vec<u8>, u32, u16), IndexError> {
    if frame.len() < 8 || frame[0] != 0x0B || frame[1] != 0x77 {
        return Err(IndexError::unsupported("ac3_invalid_syncframe"));
    }
    let fscod = (frame[4] >> 6) & 0x03;
    let frmsizecod = frame[4] & 0x3F;
    let bsid = (frame[5] >> 3) & 0x1F;
    let bsmod = frame[5] & 0x07;
    if bsid > 10 || (fscod as usize) >= AC3_SAMPLE_RATE_TABLE.len() {
        return Err(IndexError::unsupported("ac3_invalid_header"));
    }
    let mut br = BitReader::new(&frame[6..]);
    let acmod = br
        .read_bits(3)
        .ok_or_else(|| IndexError::unsupported("ac3_truncated_header"))?;
    if (acmod & 0x01) != 0 && acmod != 1 && !br.skip_bits(2) {
        return Err(IndexError::unsupported("ac3_truncated_header"));
    }
    if (acmod & 0x04) != 0 && !br.skip_bits(2) {
        return Err(IndexError::unsupported("ac3_truncated_header"));
    }
    if acmod == 2 && !br.skip_bits(2) {
        return Err(IndexError::unsupported("ac3_truncated_header"));
    }
    let lfeon = br
        .read_bits(1)
        .ok_or_else(|| IndexError::unsupported("ac3_truncated_header"))?;
    let bit_rate_code = u32::from(frmsizecod >> 1);
    let val = (u32::from(fscod) << 22)
        | (u32::from(bsid) << 17)
        | (u32::from(bsmod) << 14)
        | (acmod << 11)
        | (lfeon << 10)
        | (bit_rate_code << 5);
    let dac3 = vec![(val >> 16) as u8, (val >> 8) as u8, val as u8];
    let mut ch = AC3_CHANNEL_COUNTS[acmod as usize];
    if lfeon != 0 {
        ch += 1;
    }
    Ok((dac3, AC3_SAMPLE_RATE_TABLE[fscod as usize], ch))
}

pub fn synthesize_dec3_from_frame(frame: &[u8]) -> Result<(Vec<u8>, u32, u16), IndexError> {
    if frame.len() < 8 || frame[0] != 0x0B || frame[1] != 0x77 {
        return Err(IndexError::unsupported("eac3_invalid_syncframe"));
    }
    let mut br = BitReader::new(&frame[2..]);
    let (Some(strmtyp), Some(_), Some(frmsiz), Some(fscod), Some(fscod2_or_blk), Some(acmod), Some(lfeon), Some(bsid)) = (
        br.read_bits(2),
        br.read_bits(3),
        br.read_bits(11),
        br.read_bits(2),
        br.read_bits(2),
        br.read_bits(3),
        br.read_bits(1),
        br.read_bits(5),
    ) else {
        return Err(IndexError::unsupported("eac3_truncated_header"));
    };
    if strmtyp != 0 || !(11..=16).contains(&bsid) || (fscod as usize) >= AC3_SAMPLE_RATE_TABLE.len() {
        return Err(IndexError::unsupported("eac3_unsupported_header"));
    }
    let frame_bytes = (frmsiz as usize + 1) * 2;
    if frame.len() > frame_bytes + 2 && frame[frame_bytes] == 0x0B && frame[frame_bytes + 1] == 0x77 {
        return Err(IndexError::unsupported("eac3_dependent_substream"));
    }
    let num_blocks: u64 = match fscod2_or_blk {
        0 => 1,
        1 => 2,
        2 => 3,
        _ => 6,
    };
    let sr = AC3_SAMPLE_RATE_TABLE[fscod as usize];
    let data_rate_kbps = ((frame_bytes as u64) * 8 * (sr as u64) / (num_blocks * 256 * 1000)).min(0x1FFF);
    let b01 = (data_rate_kbps as u16) << 3;
    let b234 = (fscod << 22) | (bsid << 17) | (acmod << 10) | (lfeon << 9);
    let dec3 = vec![
        (b01 >> 8) as u8,
        b01 as u8,
        (b234 >> 16) as u8,
        (b234 >> 8) as u8,
        b234 as u8,
    ];
    let mut ch = AC3_CHANNEL_COUNTS[acmod as usize];
    if lfeon != 0 {
        ch += 1;
    }
    Ok((dec3, sr, ch))
}
