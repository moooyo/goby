//! Pure-Rust ISO-BMFF / CMAF codec configuration, sample normalization, and
//! `ftyp` + `moov` initialization segment builder.

use crate::box_writer::{encode_iso639_lang, BoxWriter, IDENTITY_MATRIX};

/// Supported CMAF video and audio codecs for transcode and Tier-1 remux.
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
}

impl Codec {
    pub fn is_video(self) -> bool {
        matches!(self, Codec::H264 | Codec::Hevc | Codec::Av1)
    }

    pub fn is_audio(self) -> bool {
        matches!(
            self,
            Codec::Aac | Codec::Opus | Codec::Ac3 | Codec::Eac3 | Codec::Flac
        )
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Codec::H264 => "h264",
            Codec::Hevc => "hevc",
            Codec::Av1 => "av1",
            Codec::Aac => "aac",
            Codec::Opus => "opus",
            Codec::Ac3 => "ac3",
            Codec::Eac3 => "eac3",
            Codec::Flac => "flac",
        }
    }

    pub fn from_name(name: &str) -> Option<Self> {
        let lower = name.trim().to_ascii_lowercase();
        match lower.as_str() {
            "h264" | "avc" | "avc1" => Some(Codec::H264),
            "hevc" | "h265" | "hvc1" | "hev1" => Some(Codec::Hevc),
            "av1" | "av01" => Some(Codec::Av1),
            "aac" | "mp4a" => Some(Codec::Aac),
            "opus" | "libopus" => Some(Codec::Opus),
            "ac3" | "ac-3" => Some(Codec::Ac3),
            "eac3" | "ec-3" => Some(Codec::Eac3),
            "flac" => Some(Codec::Flac),
            _ => None,
        }
    }
}

/// ITU-T H.273 / ISO 23091-4 NCLX color description written into `colr` (`nclx`).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct VideoColorInfo {
    pub primaries: u16,
    pub transfer: u16,
    pub matrix: u16,
    pub full_range: bool,
}

/// Track configuration passed to `CmafWriter::add_track`.
#[derive(Debug, Clone)]
pub struct TrackConfig {
    /// 1-based ISO-BMFF track_ID; `0` auto-assigns sequentially.
    pub track_id: u32,
    pub codec: Codec,
    pub timescale: u32,
    pub default_sample_duration: u32,
    /// Optional positive edit-list `media_time` offset in track `timescale` units
    /// (`0` when unused). When `> 0`, `write_init_trak` emits an ISO-BMFF `edts`/`elst`
    /// box with `segment_duration = 0` (indefinite fragmented duration) and
    /// `media_time = media_time_offset` so presentation aligns `PTS[0] == 0`.
    pub media_time_offset: i64,
    pub language: String,

    // Video parameters
    pub width: u16,
    pub height: u16,
    pub bit_depth: u8,
    pub pixel_aspect: Option<(u32, u32)>,
    pub color_info: Option<VideoColorInfo>,
    /// Raw 24-byte `mdcv` box payload (G, B, R primaries, white point, max/min luminance).
    pub mastering_display: Option<[u8; 24]>,
    /// Raw 4-byte `clli` box payload (`MaxCLL` u16 BE, `MaxFALL` u16 BE).
    pub content_light_level: Option<[u8; 4]>,
    /// Optional sample entry override (`b"dvh1"` for HEVC DV, `b"dav1"` for AV1 DV).
    pub sample_entry_type: Option<[u8; 4]>,
    /// Optional Dolby Vision configuration box type (`b"dvcC"`, `b"dvvC"`, or `b"dvwC"`).
    pub dv_config_box_type: Option<[u8; 4]>,
    /// Optional raw Dolby Vision configuration record payload (typically 24 bytes).
    pub dv_config: Option<Vec<u8>>,

    // Audio parameters
    pub channels: u16,
    pub sample_rate: u32,
    pub sample_size: u16,
    pub avg_bitrate: u32,
    pub max_bitrate: u32,

    /// Raw encoder/demuxer extradata (AVCC/Annex-B for H.264, HVCC/Annex-B for HEVC,
    /// `av1C`/OBU for AV1, ASC/`esds` for AAC, `OpusHead`/`dOps` for Opus, etc.).
    pub codec_config: Vec<u8>,
}

impl TrackConfig {
    pub fn video(codec: Codec, width: u16, height: u16, timescale: u32) -> Self {
        Self {
            track_id: 0,
            codec,
            timescale,
            default_sample_duration: 0,
            media_time_offset: 0,
            language: String::new(),
            width,
            height,
            bit_depth: 8,
            pixel_aspect: None,
            color_info: None,
            mastering_display: None,
            content_light_level: None,
            sample_entry_type: None,
            dv_config_box_type: None,
            dv_config: None,
            channels: 0,
            sample_rate: 0,
            sample_size: 0,
            avg_bitrate: 0,
            max_bitrate: 0,
            codec_config: Vec::new(),
        }
    }

    pub fn audio(codec: Codec, sample_rate: u32, channels: u16) -> Self {
        Self {
            track_id: 0,
            codec,
            timescale: if codec == Codec::Opus {
                48_000
            } else {
                sample_rate
            },
            default_sample_duration: 0,
            media_time_offset: 0,
            language: String::new(),
            width: 0,
            height: 0,
            bit_depth: 0,
            pixel_aspect: None,
            color_info: None,
            mastering_display: None,
            content_light_level: None,
            sample_entry_type: None,
            dv_config_box_type: None,
            dv_config: None,
            channels,
            sample_rate,
            sample_size: 16,
            avg_bitrate: 0,
            max_bitrate: 0,
            codec_config: Vec::new(),
        }
    }
}

/// Prepared codec box payload ready for `stsd` emission and fast sample normalization.
#[derive(Debug, Clone)]
pub(crate) struct PreparedCodecBox {
    pub(crate) sample_entry_type: [u8; 4],
    pub(crate) config_box_type: [u8; 4],
    pub(crate) config_payload: Vec<u8>,
    /// Source NAL length prefix size (`0` = Annex-B / unknown, `1..=4` = length-prefixed).
    pub(crate) src_nal_len_size: u8,
}

impl PreparedCodecBox {
    pub(crate) fn from_track_config(cfg: &TrackConfig) -> Option<Self> {
        Self::from_raw(cfg, &cfg.codec_config)
    }

    pub(crate) fn from_raw(cfg: &TrackConfig, raw: &[u8]) -> Option<Self> {
        match cfg.codec {
            Codec::H264 => {
                let (payload, nal_len_size) = prepare_avcc(raw)?;
                Some(Self {
                    sample_entry_type: *b"avc1",
                    config_box_type: *b"avcC",
                    config_payload: payload,
                    src_nal_len_size: nal_len_size,
                })
            }
            Codec::Hevc => {
                let (payload, nal_len_size) = prepare_hvcc(raw)?;
                let entry_type = match cfg.sample_entry_type {
                    Some(t) if t == *b"dvh1" || t == *b"dvhe" => *b"dvh1",
                    _ => *b"hvc1",
                };
                Some(Self {
                    sample_entry_type: entry_type,
                    config_box_type: *b"hvcC",
                    config_payload: payload,
                    src_nal_len_size: nal_len_size,
                })
            }
            Codec::Av1 => {
                let payload = prepare_av1c(raw)?;
                let entry_type = match cfg.sample_entry_type {
                    Some(t) if t == *b"dav1" => *b"dav1",
                    _ => *b"av01",
                };
                Some(Self {
                    sample_entry_type: entry_type,
                    config_box_type: *b"av1C",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
            Codec::Aac => {
                let payload = prepare_aac_esds(raw, cfg.avg_bitrate, cfg.max_bitrate)?;
                Some(Self {
                    sample_entry_type: *b"mp4a",
                    config_box_type: *b"esds",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
            Codec::Opus => {
                let payload = opus_head_to_dops(raw)?;
                Some(Self {
                    sample_entry_type: *b"Opus",
                    config_box_type: *b"dOps",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
            Codec::Ac3 => {
                let payload = prepare_ac3_dac3(raw)?;
                Some(Self {
                    sample_entry_type: *b"ac-3",
                    config_box_type: *b"dac3",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
            Codec::Eac3 => {
                let payload = prepare_eac3_dec3(raw)?;
                Some(Self {
                    sample_entry_type: *b"ec-3",
                    config_box_type: *b"dec3",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
            Codec::Flac => {
                let payload = prepare_flac_dfla(raw)?;
                Some(Self {
                    sample_entry_type: *b"fLaC",
                    config_box_type: *b"dfLa",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
        }
    }
}

/// Builds a standalone single-track CMAF `ftyp` + `moov` initialization segment.
pub fn build_init_segment(cfg: &TrackConfig) -> Result<Vec<u8>, String> {
    build_init_segment_with_fallback(cfg, None)
}

/// Builds a standalone single-track CMAF `ftyp` + `moov` initialization segment,
/// optionally falling back to `first_packet` for lazy codec config extraction
/// (e.g. ADTS AAC, raw AV1 OBU, Annex-B H.264/HEVC, AC-3/E-AC-3 sync frame).
pub fn build_init_segment_with_fallback(
    cfg: &TrackConfig,
    first_packet: Option<&[u8]>,
) -> Result<Vec<u8>, String> {
    let mut resolved = cfg.clone();
    if resolved.track_id == 0 {
        resolved.track_id = 1;
    }
    let prepared = PreparedCodecBox::from_track_config(&resolved)
        .or_else(|| first_packet.and_then(|pkt| PreparedCodecBox::from_raw(&resolved, pkt)))
        .ok_or_else(|| {
            format!(
                "missing or invalid codec configuration for {:?} track",
                resolved.codec
            )
        })?;
    let mut out = Vec::with_capacity(1024);
    write_init_segment(&resolved, &prepared, &mut out)?;
    Ok(out)
}

/// Writes a single-track `ftyp` + `moov` CMAF initialization segment into `out`.
pub(crate) fn write_init_segment(
    cfg: &TrackConfig,
    codec_box: &PreparedCodecBox,
    out: &mut Vec<u8>,
) -> Result<(), String> {
    if cfg.timescale == 0 {
        return Err("CMAF track timescale must be non-zero".to_string());
    }

    out.clear();
    let mut w = BoxWriter::new(out);

    // ftyp: major=iso5, minor=512, compatible=[iso5, iso6, cmfc, mp41]
    let ftyp = w.begin_box(b"ftyp");
    w.fourcc(b"iso5");
    w.u32(0x0000_0200);
    w.fourcc(b"iso5");
    w.fourcc(b"iso6");
    w.fourcc(b"cmfc");
    w.fourcc(b"mp41");
    w.end_box(ftyp);

    // moov
    let moov = w.begin_box(b"moov");

    // mvhd v1
    let mvhd = w.begin_full_box(b"mvhd", 1, 0);
    w.u64(0); // creation_time
    w.u64(0); // modification_time
    w.u32(1000); // movie timescale
    w.u64(0); // duration (0 for fragmented init)
    w.i32(0x0001_0000); // rate = 1.0
    w.i16(0x0100); // volume = 1.0
    w.zeros(10); // reserved
    w.raw(&IDENTITY_MATRIX);
    w.zeros(24); // pre_defined
    w.u32(cfg.track_id.saturating_add(1)); // next_track_ID
    w.end_box(mvhd);

    // single trak
    write_init_trak(&mut w, cfg, codec_box)?;

    // mvex -> trex
    let mvex = w.begin_box(b"mvex");
    let trex = w.begin_full_box(b"trex", 0, 0);
    w.u32(cfg.track_id);
    w.u32(1); // default_sample_description_index
    w.u32(cfg.default_sample_duration);
    w.u32(0); // default_sample_size
    w.u32(0); // default_sample_flags
    w.end_box(trex);
    w.end_box(mvex);

    w.end_box(moov);
    Ok(())
}

fn write_init_trak(
    w: &mut BoxWriter<'_>,
    cfg: &TrackConfig,
    codec_box: &PreparedCodecBox,
) -> Result<(), String> {
    let trak = w.begin_box(b"trak");

    // tkhd v1 (flags: 0x000003 = track_enabled | track_in_movie)
    let tkhd = w.begin_full_box(b"tkhd", 1, 0x00_0003);
    w.u64(0); // creation_time
    w.u64(0); // modification_time
    w.u32(cfg.track_id);
    w.u32(0); // reserved
    w.u64(0); // duration
    w.zeros(8); // reserved
    w.i16(0); // layer
    w.i16(0); // alternate_group
    if cfg.codec.is_audio() {
        w.i16(0x0100); // volume = 1.0
    } else {
        w.i16(0);
    }
    w.u16(0); // reserved
    w.raw(&IDENTITY_MATRIX);
    if cfg.codec.is_video() {
        // Apply display aspect ratio on tkhd width if non-square SAR is set.
        let disp_w_16_16 = match cfg.pixel_aspect {
            Some((num, den)) if num > 0 && den > 0 && num != den => {
                (((cfg.width as u64) * (num as u64) << 16) / (den as u64)).min(u32::MAX as u64)
                    as u32
            }
            _ => (cfg.width as u32) << 16,
        };
        w.u32(disp_w_16_16);
        w.u32((cfg.height as u32) << 16);
    } else {
        w.u32(0);
        w.u32(0);
    }
    w.end_box(tkhd);

    // Optional ISO/IEC 14496-12 §8.6.5-8.6.6 `edts`/`elst` for B-frame / priming delay.
    if cfg.media_time_offset > 0 {
        let edts = w.begin_box(b"edts");
        if cfg.media_time_offset <= i32::MAX as i64 {
            let elst = w.begin_full_box(b"elst", 0, 0);
            w.u32(1); // entry_count
            w.u32(0); // segment_duration = 0 (indefinite fragmented duration)
            w.i32(cfg.media_time_offset as i32); // media_time (track timescale)
            w.i16(1); // media_rate_integer = 1
            w.i16(0); // media_rate_fraction = 0
            w.end_box(elst);
        } else {
            let elst = w.begin_full_box(b"elst", 1, 0);
            w.u32(1); // entry_count
            w.u64(0); // segment_duration = 0 (indefinite fragmented duration)
            w.i64(cfg.media_time_offset); // media_time (track timescale)
            w.i16(1); // media_rate_integer = 1
            w.i16(0); // media_rate_fraction = 0
            w.end_box(elst);
        }
        w.end_box(edts);
    }

    // mdia
    let mdia = w.begin_box(b"mdia");

    // mdhd v1
    let mdhd = w.begin_full_box(b"mdhd", 1, 0);
    w.u64(0); // creation_time
    w.u64(0); // modification_time
    w.u32(cfg.timescale);
    w.u64(0); // duration
    w.u16(encode_iso639_lang(&cfg.language));
    w.u16(0); // pre_defined
    w.end_box(mdhd);

    // hdlr
    let hdlr = w.begin_full_box(b"hdlr", 0, 0);
    w.u32(0); // pre_defined
    if cfg.codec.is_video() {
        w.fourcc(b"vide");
        w.zeros(12);
        w.raw(b"VideoHandler\0");
    } else {
        w.fourcc(b"soun");
        w.zeros(12);
        w.raw(b"SoundHandler\0");
    }
    w.end_box(hdlr);

    // minf
    let minf = w.begin_box(b"minf");

    if cfg.codec.is_video() {
        let vmhd = w.begin_full_box(b"vmhd", 0, 1);
        w.zeros(8); // graphicsmode(2) + opcolor(6)
        w.end_box(vmhd);
    } else {
        let smhd = w.begin_full_box(b"smhd", 0, 0);
        w.zeros(4); // balance(2) + reserved(2)
        w.end_box(smhd);
    }

    // dinf -> dref -> url
    let dinf = w.begin_box(b"dinf");
    let dref = w.begin_full_box(b"dref", 0, 0);
    w.u32(1); // entry_count
    let url = w.begin_full_box(b"url ", 0, 1);
    w.end_box(url);
    w.end_box(dref);
    w.end_box(dinf);

    // stbl
    let stbl = w.begin_box(b"stbl");

    // stsd
    let stsd = w.begin_full_box(b"stsd", 0, 0);
    w.u32(1); // entry_count
    if cfg.codec.is_video() {
        write_video_sample_entry(w, cfg, codec_box)?;
    } else {
        write_audio_sample_entry(w, cfg, codec_box)?;
    }
    w.end_box(stsd);

    // Empty stts, stsc, stsz, stco
    let stts = w.begin_full_box(b"stts", 0, 0);
    w.u32(0);
    w.end_box(stts);

    let stsc = w.begin_full_box(b"stsc", 0, 0);
    w.u32(0);
    w.end_box(stsc);

    let stsz = w.begin_full_box(b"stsz", 0, 0);
    w.u32(0); // sample_size
    w.u32(0); // sample_count
    w.end_box(stsz);

    let stco = w.begin_full_box(b"stco", 0, 0);
    w.u32(0);
    w.end_box(stco);

    w.end_box(stbl);
    w.end_box(minf);
    w.end_box(mdia);
    w.end_box(trak);
    Ok(())
}

fn write_video_sample_entry(
    w: &mut BoxWriter<'_>,
    cfg: &TrackConfig,
    codec_box: &PreparedCodecBox,
) -> Result<(), String> {
    if cfg.width == 0 || cfg.height == 0 {
        return Err("video track missing width or height".to_string());
    }
    let entry = w.begin_box(&codec_box.sample_entry_type);
    w.zeros(6); // reserved
    w.u16(1); // data_reference_index
    w.zeros(16); // pre_defined + reserved
    w.u16(cfg.width);
    w.u16(cfg.height);
    w.u32(0x0048_0000); // horizresolution = 72 dpi
    w.u32(0x0048_0000); // vertresolution = 72 dpi
    w.u32(0); // reserved
    w.u16(1); // frame_count
    w.zeros(32); // compressorname
    w.u16(0x0018); // depth = 24
    w.u16(0xFFFF); // pre_defined = -1

    let cb = w.begin_box(&codec_box.config_box_type);
    w.raw(&codec_box.config_payload);
    w.end_box(cb);

    if let Some((h_spacing, v_spacing)) = cfg.pixel_aspect {
        if h_spacing > 0 && v_spacing > 0 {
            let pasp = w.begin_box(b"pasp");
            w.u32(h_spacing);
            w.u32(v_spacing);
            w.end_box(pasp);
        }
    }

    if let Some(color) = cfg.color_info {
        let colr = w.begin_box(b"colr");
        w.fourcc(b"nclx");
        w.u16(color.primaries);
        w.u16(color.transfer);
        w.u16(color.matrix);
        w.u8(if color.full_range { 0x80 } else { 0x00 });
        w.end_box(colr);
    }

    if let Some(ref mdcv_bytes) = cfg.mastering_display {
        let mdcv = w.begin_box(b"mdcv");
        w.raw(mdcv_bytes);
        w.end_box(mdcv);
    }

    if let Some(ref clli_bytes) = cfg.content_light_level {
        let clli = w.begin_box(b"clli");
        w.raw(clli_bytes);
        w.end_box(clli);
    }

    if let (Some(box_type), Some(ref dv_bytes)) = (cfg.dv_config_box_type, &cfg.dv_config) {
        if !dv_bytes.is_empty()
            && (box_type == *b"dvcC" || box_type == *b"dvvC" || box_type == *b"dvwC")
        {
            let dvc = w.begin_box(&box_type);
            w.raw(dv_bytes);
            w.end_box(dvc);
        }
    }

    w.end_box(entry);
    Ok(())
}

fn write_audio_sample_entry(
    w: &mut BoxWriter<'_>,
    cfg: &TrackConfig,
    codec_box: &PreparedCodecBox,
) -> Result<(), String> {
    let mut channels = if cfg.channels > 0 {
        cfg.channels
    } else if cfg.codec == Codec::Opus && codec_box.config_payload.len() >= 2 {
        codec_box.config_payload[1] as u16
    } else {
        2
    };
    let mut sample_rate = if cfg.codec == Codec::Opus {
        48_000
    } else if cfg.sample_rate > 0 {
        cfg.sample_rate
    } else {
        cfg.timescale
    };
    let mut sample_size = if cfg.sample_size > 0 {
        cfg.sample_size
    } else {
        16
    };
    if cfg.codec == Codec::Flac {
        if let Some((sr, ch, bd)) = parse_flac_streaminfo_from_dfla(&codec_box.config_payload) {
            if sample_rate == 0 {
                sample_rate = sr;
            }
            if cfg.channels == 0 {
                channels = ch;
            }
            if cfg.sample_size == 0 && bd > 0 {
                sample_size = bd;
            }
        }
    }
    if sample_rate == 0 || channels == 0 {
        return Err("audio track missing sample_rate or channels".to_string());
    }

    let entry = w.begin_box(&codec_box.sample_entry_type);
    w.zeros(6); // reserved
    w.u16(1); // data_reference_index
    w.zeros(8); // reserved
    w.u16(channels);
    w.u16(sample_size);
    w.u16(0); // pre_defined
    w.u16(0); // reserved
    // ISO 14496-12 AudioSampleEntry samplerate is 16.16 unsigned fixed point
    // (capped at u16::MAX if sample_rate > 65535; true rate is in mdhd.timescale).
    w.u32((sample_rate.min(u16::MAX as u32)) << 16);

    let cb = w.begin_box(&codec_box.config_box_type);
    w.raw(&codec_box.config_payload);
    w.end_box(cb);

    w.end_box(entry);
    Ok(())
}

// ---------------------------------------------------------------------------
// Sample payload normalization (directly into reusable fragment mdat buffer)
// ---------------------------------------------------------------------------

/// Appends the ISO-BMFF-normalized payload of `sample` directly into `out`,
/// returning the exact byte count written.
pub(crate) fn normalize_sample_into(
    codec: Codec,
    src_nal_len_size: u8,
    sample: &[u8],
    out: &mut Vec<u8>,
) -> usize {
    let start = out.len();
    match codec {
        Codec::H264 => normalize_nal_sample_into(sample, src_nal_len_size, false, out),
        Codec::Hevc => normalize_nal_sample_into(sample, src_nal_len_size, true, out),
        Codec::Av1 => normalize_av1_sample_into(sample, out),
        Codec::Aac => normalize_aac_sample_into(sample, out),
        Codec::Opus | Codec::Ac3 | Codec::Eac3 | Codec::Flac => out.extend_from_slice(sample),
    }
    out.len() - start
}

fn is_hevc_param_set_nal(nal: &[u8]) -> bool {
    if nal.is_empty() {
        return false;
    }
    let nal_type = (nal[0] >> 1) & 0x3F;
    matches!(nal_type, 32..=34)
}

fn has_annexb_start_code(b: &[u8]) -> bool {
    (b.len() >= 3 && b[0] == 0 && b[1] == 0 && b[2] == 1)
        || (b.len() >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 1)
}

/// Finds the next Annex-B 3-byte (`0x000001`) or 4-byte (`0x00000001`) start
/// code in `b` at or after `start`, returning `Some((offset, code_len))`.
pub fn find_annexb_start_code(b: &[u8], start: usize) -> Option<(usize, usize)> {
    let n = b.len();
    let mut i = start;
    while i + 2 < n {
        if b[i] == 0 && b[i + 1] == 0 {
            if b[i + 2] == 1 {
                return Some((i, 3));
            }
            if i + 3 < n && b[i + 2] == 0 && b[i + 3] == 1 {
                return Some((i, 4));
            }
        }
        i += 1;
    }
    None
}

pub(crate) fn split_annexb_nals(data: &[u8]) -> Vec<&[u8]> {
    let mut nals = Vec::new();
    let mut cur = find_annexb_start_code(data, 0);
    while let Some((pos, code_len)) = cur {
        let nal_start = pos + code_len;
        let next = find_annexb_start_code(data, nal_start);
        let mut nal_end = match next {
            Some((next_pos, _)) => next_pos,
            None => data.len(),
        };
        while nal_end > nal_start && data[nal_end - 1] == 0 {
            nal_end -= 1;
        }
        if nal_end > nal_start {
            nals.push(&data[nal_start..nal_end]);
        }
        cur = next;
    }
    nals
}

fn read_nal_len_be(b: &[u8], len_size: usize) -> usize {
    match len_size {
        1 => b[0] as usize,
        2 => u16::from_be_bytes([b[0], b[1]]) as usize,
        3 => ((b[0] as usize) << 16) | ((b[1] as usize) << 8) | (b[2] as usize),
        4 => u32::from_be_bytes([b[0], b[1], b[2], b[3]]) as usize,
        _ => 0,
    }
}

fn inspect_length_prefixed_nals(
    sample: &[u8],
    len_size: usize,
    strip_hevc_ps: bool,
) -> (bool, bool) {
    let mut pos = 0usize;
    let mut count = 0usize;
    let mut needs_rewrite = len_size != 4;
    while pos < sample.len() {
        if pos + len_size > sample.len() {
            return (false, false);
        }
        let nal_len = read_nal_len_be(&sample[pos..pos + len_size], len_size);
        pos += len_size;
        if nal_len == 0 || pos + nal_len > sample.len() {
            return (false, false);
        }
        if strip_hevc_ps && is_hevc_param_set_nal(&sample[pos..pos + nal_len]) {
            needs_rewrite = true;
        }
        pos += nal_len;
        count += 1;
    }
    (count > 0 && pos == sample.len(), needs_rewrite)
}

fn write_length_prefixed_nals_into(
    sample: &[u8],
    len_size: usize,
    strip_hevc_ps: bool,
    out: &mut Vec<u8>,
) {
    let mut pos = 0usize;
    while pos + len_size <= sample.len() {
        let nal_len = read_nal_len_be(&sample[pos..pos + len_size], len_size);
        pos += len_size;
        if nal_len == 0 || pos + nal_len > sample.len() {
            break;
        }
        let nal = &sample[pos..pos + nal_len];
        pos += nal_len;
        if strip_hevc_ps && is_hevc_param_set_nal(nal) {
            continue;
        }
        out.extend_from_slice(&(nal.len() as u32).to_be_bytes());
        out.extend_from_slice(nal);
    }
}

fn write_annexb_as_avcc4_into(sample: &[u8], strip_hevc_ps: bool, out: &mut Vec<u8>) {
    let mut cur = find_annexb_start_code(sample, 0);
    while let Some((pos, code_len)) = cur {
        let nal_start = pos + code_len;
        let next = find_annexb_start_code(sample, nal_start);
        let mut nal_end = match next {
            Some((next_pos, _)) => next_pos,
            None => sample.len(),
        };
        while nal_end > nal_start && sample[nal_end - 1] == 0 {
            nal_end -= 1;
        }
        if nal_end > nal_start {
            let nal = &sample[nal_start..nal_end];
            if !strip_hevc_ps || !is_hevc_param_set_nal(nal) {
                out.extend_from_slice(&(nal.len() as u32).to_be_bytes());
                out.extend_from_slice(nal);
            }
        }
        cur = next;
    }
}

fn normalize_nal_sample_into(
    sample: &[u8],
    src_nal_len_size: u8,
    strip_hevc_ps: bool,
    out: &mut Vec<u8>,
) {
    if sample.is_empty() {
        return;
    }
    if (1..=4).contains(&src_nal_len_size) {
        let ls = src_nal_len_size as usize;
        let (valid, needs_rewrite) = inspect_length_prefixed_nals(sample, ls, strip_hevc_ps);
        if valid {
            if !needs_rewrite {
                out.extend_from_slice(sample);
            } else {
                write_length_prefixed_nals_into(sample, ls, strip_hevc_ps, out);
            }
            return;
        }
        if has_annexb_start_code(sample) {
            write_annexb_as_avcc4_into(sample, strip_hevc_ps, out);
            return;
        }
    } else {
        if has_annexb_start_code(sample) {
            write_annexb_as_avcc4_into(sample, strip_hevc_ps, out);
            return;
        }
        let (valid, needs_rewrite) = inspect_length_prefixed_nals(sample, 4, strip_hevc_ps);
        if valid {
            if !needs_rewrite {
                out.extend_from_slice(sample);
            } else {
                write_length_prefixed_nals_into(sample, 4, strip_hevc_ps, out);
            }
            return;
        }
    }
    // Fallback: pass raw bytes unchanged if neither Annex-B nor valid length-prefixed.
    out.extend_from_slice(sample);
}

fn normalize_av1_sample_into(sample: &[u8], out: &mut Vec<u8>) {
    if sample.is_empty() {
        return;
    }
    // Fast scan to check if OBU_TEMPORAL_DELIMITER (type 2) is present.
    let mut pos = 0usize;
    let mut has_td = false;
    while pos < sample.len() {
        let Some((obu_type, _, end)) = parse_av1_obu(sample, pos) else {
            out.extend_from_slice(sample);
            return;
        };
        if obu_type == 2 {
            has_td = true;
        }
        pos = end;
    }
    if !has_td {
        out.extend_from_slice(sample);
        return;
    }
    pos = 0;
    while pos < sample.len() {
        let Some((obu_type, _, end)) = parse_av1_obu(sample, pos) else {
            break;
        };
        if obu_type != 2 {
            out.extend_from_slice(&sample[pos..end]);
        }
        pos = end;
    }
}

fn normalize_aac_sample_into(sample: &[u8], out: &mut Vec<u8>) {
    if sample.len() >= 7 && sample[0] == 0xFF && (sample[1] & 0xF6) == 0xF0 {
        let protection_absent = (sample[1] & 0x01) != 0;
        let hdr_len = if protection_absent { 7 } else { 9 };
        if sample.len() >= hdr_len {
            let frame_len = (((sample[3] & 0x03) as usize) << 11)
                | ((sample[4] as usize) << 3)
                | ((sample[5] >> 5) as usize);
            if frame_len == 0 || frame_len == sample.len() {
                out.extend_from_slice(&sample[hdr_len..]);
                return;
            }
            if frame_len > hdr_len && frame_len < sample.len() {
                out.extend_from_slice(&sample[hdr_len..frame_len]);
                return;
            }
        }
    }
    out.extend_from_slice(sample);
}

// ---------------------------------------------------------------------------
// Bitstream reader & emulation prevention removal
// ---------------------------------------------------------------------------

/// MSB-first bitstream reader supporting H.264/HEVC Exp-Golomb (`ue`/`se`) and
/// AV1 `uvlc` syntax elements over RBSP / OBU payloads.
pub struct BitReader<'a> {
    data: &'a [u8],
    bit_pos: usize,
}

impl<'a> BitReader<'a> {
    pub fn new(data: &'a [u8]) -> Self {
        Self { data, bit_pos: 0 }
    }

    pub fn read_bits(&mut self, n: usize) -> Option<u64> {
        if n == 0 {
            return Some(0);
        }
        if n > 64 || self.bit_pos.checked_add(n)? > self.data.len().saturating_mul(8) {
            return None;
        }
        let mut out = 0u64;
        for _ in 0..n {
            let byte = self.data[self.bit_pos >> 3];
            let bit = (byte >> (7 - (self.bit_pos & 7))) & 1;
            out = (out << 1) | (bit as u64);
            self.bit_pos += 1;
        }
        Some(out)
    }

    pub fn skip_bits(&mut self, n: usize) -> Option<()> {
        let next = self.bit_pos.checked_add(n)?;
        if next > self.data.len().saturating_mul(8) {
            return None;
        }
        self.bit_pos = next;
        Some(())
    }

    pub fn read_flag(&mut self) -> Option<bool> {
        self.read_bits(1).map(|v| v != 0)
    }

    /// Reads an unsigned Exp-Golomb coded value `ue(v)` (H.264 / H.265).
    pub fn read_ue(&mut self) -> Option<u32> {
        let mut leading_zeros = 0usize;
        while self.read_bits(1)? == 0 {
            leading_zeros += 1;
            if leading_zeros > 31 {
                return None;
            }
        }
        if leading_zeros == 0 {
            return Some(0);
        }
        let suffix = self.read_bits(leading_zeros)?;
        let val = ((1u64 << leading_zeros) - 1).checked_add(suffix)?;
        u32::try_from(val).ok()
    }

    /// Reads a signed Exp-Golomb coded value `se(v)` (H.264 / H.265).
    pub fn read_se(&mut self) -> Option<i32> {
        let ue = self.read_ue()?;
        if (ue & 1) == 1 {
            let mag = (u64::from(ue) + 1) >> 1;
            i32::try_from(mag).ok()
        } else {
            let mag = u64::from(ue >> 1);
            i32::try_from(mag).ok().and_then(i32::checked_neg)
        }
    }

    /// Reads an AV1 unsigned variable-length code `uvlc()`.
    pub fn read_uvlc(&mut self) -> Option<u32> {
        let mut leading_zeros = 0usize;
        loop {
            if self.read_bits(1)? != 0 {
                break;
            }
            leading_zeros += 1;
            if leading_zeros >= 32 {
                return Some(u32::MAX);
            }
        }
        let val = self.read_bits(leading_zeros)?;
        Some((val + (1u64 << leading_zeros) - 1) as u32)
    }
}

/// Removes H.264 / HEVC `0x00 0x00 0x03` emulation prevention bytes from a NAL
/// unit payload to recover the raw RBSP byte sequence.
pub fn strip_emulation_prevention(data: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(data.len());
    let mut i = 0usize;
    while i < data.len() {
        if i + 2 < data.len() && data[i] == 0 && data[i + 1] == 0 && data[i + 2] == 3 {
            out.push(0);
            out.push(0);
            i += 3;
        } else {
            out.push(data[i]);
            i += 1;
        }
    }
    out
}

// ---------------------------------------------------------------------------
// H.264 avcC builder (handles AVCC or Annex-B extradata/keyframe)
// ---------------------------------------------------------------------------

fn prepare_avcc(data: &[u8]) -> Option<(Vec<u8>, u8)> {
    if data.is_empty() {
        return None;
    }
    // Existing AVCC record (ISO 14496-15 §5.3.3.1.2): version == 1.
    if data.len() >= 7 && data[0] == 1 && !has_annexb_start_code(data) {
        let src_nal_len_size = (data[4] & 0x03) + 1;
        let mut out = data.to_vec();
        // Force 4-byte NAL length prefix in emitted avcC.
        out[4] = (out[4] & 0xFC) | 0x03;
        return Some((out, src_nal_len_size));
    }

    let nals = split_annexb_nals(data);
    let mut sps_list: Vec<&[u8]> = Vec::new();
    let mut pps_list: Vec<&[u8]> = Vec::new();
    let mut sps_ext_list: Vec<&[u8]> = Vec::new();
    for nal in nals {
        if nal.is_empty() {
            continue;
        }
        match nal[0] & 0x1F {
            7 => sps_list.push(nal),
            8 => pps_list.push(nal),
            13 => sps_ext_list.push(nal),
            _ => {}
        }
    }
    let first_sps = *sps_list.first()?;
    if first_sps.len() < 4 || pps_list.is_empty() {
        return None;
    }

    let profile_idc = first_sps[1];
    let profile_compat = first_sps[2];
    let level_idc = first_sps[3];

    let mut out = Vec::with_capacity(16 + first_sps.len() + pps_list[0].len());
    out.push(1); // configurationVersion
    out.push(profile_idc);
    out.push(profile_compat);
    out.push(level_idc);
    out.push(0xFF); // reserved(6 bits = 1) | lengthSizeMinusOne(2 bits = 3 -> 4-byte)

    let sps_count = sps_list.len().min(31);
    out.push(0xE0 | (sps_count as u8));
    for sps in sps_list.iter().take(sps_count) {
        let len = u16::try_from(sps.len()).ok()?;
        out.extend_from_slice(&len.to_be_bytes());
        out.extend_from_slice(sps);
    }

    let pps_count = pps_list.len().min(255);
    out.push(pps_count as u8);
    for pps in pps_list.iter().take(pps_count) {
        let len = u16::try_from(pps.len()).ok()?;
        out.extend_from_slice(&len.to_be_bytes());
        out.extend_from_slice(pps);
    }

    // ISO/IEC 14496-15 §5.3.3.1.2 High/extended profile chroma & bit-depth fields.
    if profile_idc != 66 && profile_idc != 77 && profile_idc != 88 {
        let (chroma_fmt, bd_luma_m8, bd_chroma_m8) =
            parse_h264_sps_chroma_bitdepth(first_sps).unwrap_or((1, 0, 0));
        out.push(0xFC | (chroma_fmt & 0x03));
        out.push(0xF8 | (bd_luma_m8 & 0x07));
        out.push(0xF8 | (bd_chroma_m8 & 0x07));
        let ext_count = sps_ext_list.len().min(255);
        out.push(ext_count as u8);
        for ext in sps_ext_list.iter().take(ext_count) {
            let len = u16::try_from(ext.len()).ok()?;
            out.extend_from_slice(&len.to_be_bytes());
            out.extend_from_slice(ext);
        }
    }

    Some((out, 0))
}

fn parse_h264_sps_chroma_bitdepth(sps: &[u8]) -> Option<(u8, u8, u8)> {
    if sps.len() < 5 {
        return None;
    }
    let rbsp = strip_emulation_prevention(&sps[1..]);
    if rbsp.len() < 4 {
        return None;
    }
    let profile_idc = rbsp[0];
    if !matches!(
        profile_idc,
        100 | 110 | 122 | 244 | 44 | 83 | 86 | 118 | 128 | 138 | 139 | 134 | 135
    ) {
        return Some((1, 0, 0));
    }
    let mut br = BitReader::new(&rbsp[3..]);
    let _sps_id = br.read_ue()?;
    let chroma_format_idc = br.read_ue()?;
    if chroma_format_idc == 3 {
        br.skip_bits(1)?; // separate_colour_plane_flag
    }
    let bit_depth_luma_minus8 = br.read_ue()?;
    let bit_depth_chroma_minus8 = br.read_ue()?;
    Some((
        chroma_format_idc.min(3) as u8,
        bit_depth_luma_minus8.min(7) as u8,
        bit_depth_chroma_minus8.min(7) as u8,
    ))
}

// ---------------------------------------------------------------------------
// HEVC hvcC builder (handles HVCC or Annex-B extradata/keyframe)
// ---------------------------------------------------------------------------

struct HevcSpsInfo {
    profile_space: u8,
    tier_flag: u8,
    profile_idc: u8,
    profile_compat_flags: u32,
    constraint_indicator_flags: [u8; 6],
    level_idc: u8,
    chroma_format_idc: u8,
    bit_depth_luma_minus8: u8,
    bit_depth_chroma_minus8: u8,
    num_temporal_layers: u8,
    temporal_id_nested: u8,
}

fn parse_hevc_sps(sps: &[u8]) -> Option<HevcSpsInfo> {
    if sps.len() < 4 {
        return None;
    }
    let rbsp = strip_emulation_prevention(&sps[2..]);
    let mut br = BitReader::new(&rbsp);
    let _vps_id = br.read_bits(4)?;
    let max_sub_layers_minus1 = br.read_bits(3)? as usize;
    let temporal_id_nested = br.read_bits(1)? as u8;

    let profile_space = br.read_bits(2)? as u8;
    let tier_flag = br.read_bits(1)? as u8;
    let profile_idc = br.read_bits(5)? as u8;
    let profile_compat_flags = br.read_bits(32)? as u32;
    let mut constraint_indicator_flags = [0u8; 6];
    for b in &mut constraint_indicator_flags {
        *b = br.read_bits(8)? as u8;
    }
    let level_idc = br.read_bits(8)? as u8;

    let mut sub_profile = [false; 8];
    let mut sub_level = [false; 8];
    for i in 0..max_sub_layers_minus1.min(8) {
        sub_profile[i] = br.read_bits(1)? != 0;
        sub_level[i] = br.read_bits(1)? != 0;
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
    let chroma_format_idc = br.read_ue()?.min(3) as u8;
    if chroma_format_idc == 3 {
        br.skip_bits(1)?;
    }
    let _pic_w = br.read_ue()?;
    let _pic_h = br.read_ue()?;
    if br.read_bits(1)? != 0 {
        // conformance_window_flag
        let _ = br.read_ue()?;
        let _ = br.read_ue()?;
        let _ = br.read_ue()?;
        let _ = br.read_ue()?;
    }
    let bit_depth_luma_minus8 = br.read_ue()?.min(7) as u8;
    let bit_depth_chroma_minus8 = br.read_ue()?.min(7) as u8;

    Some(HevcSpsInfo {
        profile_space,
        tier_flag,
        profile_idc,
        profile_compat_flags,
        constraint_indicator_flags,
        level_idc,
        chroma_format_idc,
        bit_depth_luma_minus8,
        bit_depth_chroma_minus8,
        num_temporal_layers: ((max_sub_layers_minus1 + 1).min(7)) as u8,
        temporal_id_nested,
    })
}

fn prepare_hvcc(data: &[u8]) -> Option<(Vec<u8>, u8)> {
    if data.is_empty() {
        return None;
    }
    // Existing hvcC record (ISO 14496-15 §8.3.3.1.2): version == 1 and >= 23 bytes.
    if data.len() >= 23 && data[0] == 1 && !has_annexb_start_code(data) {
        let src_nal_len_size = (data[21] & 0x03) + 1;
        let mut out = data.to_vec();
        // Force 4-byte NAL length prefix.
        out[21] = (out[21] & 0xFC) | 0x03;
        return Some((out, src_nal_len_size));
    }

    let nals = split_annexb_nals(data);
    let mut vps_list: Vec<&[u8]> = Vec::new();
    let mut sps_list: Vec<&[u8]> = Vec::new();
    let mut pps_list: Vec<&[u8]> = Vec::new();
    for nal in nals {
        if nal.len() < 2 {
            continue;
        }
        match (nal[0] >> 1) & 0x3F {
            32 => vps_list.push(nal),
            33 => sps_list.push(nal),
            34 => pps_list.push(nal),
            _ => {}
        }
    }
    let first_sps = *sps_list.first()?;
    if pps_list.is_empty() {
        return None;
    }
    let info = parse_hevc_sps(first_sps)?;

    let mut arrays: Vec<(u8, &[&[u8]])> = Vec::with_capacity(3);
    if !vps_list.is_empty() {
        arrays.push((32, &vps_list));
    }
    arrays.push((33, &sps_list));
    arrays.push((34, &pps_list));

    let mut out = Vec::with_capacity(64 + first_sps.len());
    out.push(1); // configurationVersion
    out.push(
        ((info.profile_space & 0x03) << 6)
            | ((info.tier_flag & 0x01) << 5)
            | (info.profile_idc & 0x1F),
    );
    out.extend_from_slice(&info.profile_compat_flags.to_be_bytes());
    out.extend_from_slice(&info.constraint_indicator_flags);
    out.push(info.level_idc);
    out.extend_from_slice(&0xF000u16.to_be_bytes()); // min_spatial_segmentation_idc = 0
    out.push(0xFC); // parallelismType = 0
    out.push(0xFC | (info.chroma_format_idc & 0x03));
    out.push(0xF8 | (info.bit_depth_luma_minus8 & 0x07));
    out.push(0xF8 | (info.bit_depth_chroma_minus8 & 0x07));
    out.extend_from_slice(&0u16.to_be_bytes()); // avgFrameRate = 0
    // constantFrameRate(2)=0 | numTemporalLayers(3) | temporalIdNested(1) | lengthSizeMinusOne(2)=3
    out.push(
        ((info.num_temporal_layers & 0x07) << 3)
            | ((info.temporal_id_nested & 0x01) << 2)
            | 0x03,
    );
    out.push(arrays.len() as u8);

    for (nal_type, list) in arrays {
        // array_completeness = 1 (bit 7) for hvc1
        out.push(0x80 | (nal_type & 0x3F));
        let count = u16::try_from(list.len()).ok()?;
        out.extend_from_slice(&count.to_be_bytes());
        for nal in list {
            let len = u16::try_from(nal.len()).ok()?;
            out.extend_from_slice(&len.to_be_bytes());
            out.extend_from_slice(nal);
        }
    }

    Some((out, 0))
}

// ---------------------------------------------------------------------------
// AV1 av1C builder (handles av1C or raw Sequence Header OBU)
// ---------------------------------------------------------------------------

/// Parses one AV1 OBU starting at `pos`, returning `(obu_type, payload_start, obu_end)`.
fn parse_av1_obu(data: &[u8], pos: usize) -> Option<(u8, usize, usize)> {
    if pos >= data.len() {
        return None;
    }
    let hdr = data[pos];
    if (hdr & 0x80) != 0 {
        return None; // obu_forbidden_bit must be 0
    }
    let obu_type = (hdr >> 3) & 0x0F;
    let has_ext = (hdr & 0x04) != 0;
    let has_size = (hdr & 0x02) != 0;
    let mut cur = pos + 1;
    if has_ext {
        if cur >= data.len() {
            return None;
        }
        cur += 1;
    }
    if !has_size {
        return Some((obu_type, cur, data.len()));
    }
    let mut sz = 0u64;
    let mut shift = 0u32;
    loop {
        if cur >= data.len() || shift > 56 {
            return None;
        }
        let b = data[cur];
        cur += 1;
        sz |= ((b & 0x7F) as u64) << shift;
        if (b & 0x80) == 0 {
            break;
        }
        shift += 7;
    }
    if sz > (data.len() - cur) as u64 {
        return None;
    }
    Some((obu_type, cur, cur + sz as usize))
}

fn prepare_av1c(data: &[u8]) -> Option<Vec<u8>> {
    if data.is_empty() {
        return None;
    }
    // Already an av1C payload: marker(1)=1 | version(7)=1 -> 0x81 (cannot collide with OBU whose bit 7 is 0).
    if data.len() >= 4 && data[0] == 0x81 {
        return Some(data.to_vec());
    }

    // Scan raw OBUs for OBU_SEQUENCE_HEADER (type 1).
    let mut pos = 0usize;
    let mut seq_hdr_full: Option<&[u8]> = None;
    let mut seq_hdr_payload: Option<&[u8]> = None;
    while pos < data.len() {
        let (obu_type, payload_start, end) = parse_av1_obu(data, pos)?;
        if obu_type == 1 {
            seq_hdr_full = Some(&data[pos..end]);
            seq_hdr_payload = Some(&data[payload_start..end]);
            break;
        }
        pos = end;
    }
    let (obu_bytes, payload) = (seq_hdr_full?, seq_hdr_payload?);
    let mut br = BitReader::new(payload);

    let seq_profile = br.read_bits(3)? as u8;
    let _still_picture = br.read_bits(1)?;
    let reduced_still_picture_header = br.read_bits(1)? != 0;

    let seq_level_idx_0: u8;
    let seq_tier_0: u8;
    if reduced_still_picture_header {
        seq_level_idx_0 = br.read_bits(5)? as u8;
        seq_tier_0 = 0;
    } else {
        let timing_info_present = br.read_bits(1)? != 0;
        let mut decoder_model_info_present = false;
        let mut buffer_delay_length_minus_1 = 0usize;
        if timing_info_present {
            br.skip_bits(32)?; // num_units_in_display_tick
            br.skip_bits(32)?; // time_scale
            if br.read_bits(1)? != 0 {
                let _ = br.read_uvlc()?; // num_ticks_per_picture_minus_1
            }
            decoder_model_info_present = br.read_bits(1)? != 0;
            if decoder_model_info_present {
                buffer_delay_length_minus_1 = br.read_bits(5)? as usize;
                br.skip_bits(32 + 5 + 5)?;
            }
        }
        let initial_display_delay_present = br.read_bits(1)? != 0;
        let op_cnt_minus_1 = br.read_bits(5)? as usize;
        let mut lv0 = 0u8;
        let mut t0 = 0u8;
        for i in 0..=op_cnt_minus_1 {
            br.skip_bits(12)?; // operating_point_idc
            let lv = br.read_bits(5)? as u8;
            let tier = if lv > 7 { br.read_bits(1)? as u8 } else { 0 };
            if i == 0 {
                lv0 = lv;
                t0 = tier;
            }
            if decoder_model_info_present && br.read_bits(1)? != 0 {
                br.skip_bits(2 * (buffer_delay_length_minus_1 + 1) + 1)?;
            }
            if initial_display_delay_present && br.read_bits(1)? != 0 {
                br.skip_bits(4)?;
            }
        }
        seq_level_idx_0 = lv0;
        seq_tier_0 = t0;
    }

    let frame_w_bits = br.read_bits(4)? as usize + 1;
    let frame_h_bits = br.read_bits(4)? as usize + 1;
    br.skip_bits(frame_w_bits + frame_h_bits)?;
    if !reduced_still_picture_header && br.read_bits(1)? != 0 {
        br.skip_bits(4 + 3)?; // frame_id_numbers
    }
    br.skip_bits(3)?; // use_128x128_superblock, enable_filter_intra, enable_intra_edge_filter
    if !reduced_still_picture_header {
        br.skip_bits(4)?; // interintra, masked, warped, dual_filter
        let enable_order_hint = br.read_bits(1)? != 0;
        if enable_order_hint {
            br.skip_bits(2)?; // jnt_comp, ref_frame_mvs
        }
        let seq_force_screen_content_tools = if br.read_bits(1)? != 0 {
            2
        } else {
            br.read_bits(1)?
        };
        if seq_force_screen_content_tools > 0 && br.read_bits(1)? == 0 {
            br.skip_bits(1)?; // seq_force_integer_mv
        }
        if enable_order_hint {
            br.skip_bits(3)?; // order_hint_bits_minus_1
        }
    }
    br.skip_bits(3)?; // superres, cdef, restoration

    // color_config()
    let high_bitdepth = br.read_bits(1)? as u8;
    let twelve_bit = if seq_profile == 2 && high_bitdepth != 0 {
        br.read_bits(1)? as u8
    } else {
        0
    };
    let mono_chrome = if seq_profile == 1 {
        0
    } else {
        br.read_bits(1)? as u8
    };
    let (cp, tc, mc) = if br.read_bits(1)? != 0 {
        (br.read_bits(8)?, br.read_bits(8)?, br.read_bits(8)?)
    } else {
        (2, 2, 2)
    };
    let (sub_x, sub_y, chroma_pos) = if mono_chrome != 0 {
        br.skip_bits(1)?; // color_range
        (1u8, 1u8, 0u8)
    } else if cp == 1 && tc == 13 && mc == 0 {
        // sRGB
        (0u8, 0u8, 0u8)
    } else {
        br.skip_bits(1)?; // color_range
        let (sx, sy) = match seq_profile {
            0 => (1u8, 1u8),
            1 => (0u8, 0u8),
            _ => {
                if twelve_bit != 0 {
                    let sx = br.read_bits(1)? as u8;
                    let sy = if sx != 0 { br.read_bits(1)? as u8 } else { 0 };
                    (sx, sy)
                } else {
                    (1u8, 0u8)
                }
            }
        };
        let pos = if sx != 0 && sy != 0 {
            br.read_bits(2)? as u8
        } else {
            0
        };
        (sx, sy, pos)
    };

    let mut out = Vec::with_capacity(4 + obu_bytes.len());
    out.push(0x81); // marker=1, version=1
    out.push(((seq_profile & 0x07) << 5) | (seq_level_idx_0 & 0x1F));
    out.push(
        ((seq_tier_0 & 0x01) << 7)
            | ((high_bitdepth & 0x01) << 6)
            | ((twelve_bit & 0x01) << 5)
            | ((mono_chrome & 0x01) << 4)
            | ((sub_x & 0x01) << 3)
            | ((sub_y & 0x01) << 2)
            | (chroma_pos & 0x03),
    );
    out.push(0x00); // initial_presentation_delay_present=0
    out.extend_from_slice(obu_bytes);
    Some(out)
}

// ---------------------------------------------------------------------------
// MPEG-4 ESDS (AAC)
// ---------------------------------------------------------------------------

pub(crate) fn build_esds_payload(
    object_type_indication: u8,
    stream_type: u8,
    dsi: &[u8],
    avg_bitrate: u32,
    max_bitrate: u32,
) -> Vec<u8> {
    let mut dec_spec = Vec::with_capacity(2 + dsi.len());
    append_mpeg4_descriptor(&mut dec_spec, 0x05, dsi);

    let mut dec_cfg_body = Vec::with_capacity(13 + dec_spec.len());
    dec_cfg_body.push(object_type_indication);
    dec_cfg_body.push(stream_type);
    dec_cfg_body.extend_from_slice(&[0, 0, 0]); // bufferSizeDB
    dec_cfg_body.extend_from_slice(&max_bitrate.to_be_bytes());
    dec_cfg_body.extend_from_slice(&avg_bitrate.to_be_bytes());
    dec_cfg_body.extend_from_slice(&dec_spec);

    let mut dec_cfg = Vec::with_capacity(2 + dec_cfg_body.len());
    append_mpeg4_descriptor(&mut dec_cfg, 0x04, &dec_cfg_body);

    let mut sl_cfg = Vec::with_capacity(4);
    append_mpeg4_descriptor(&mut sl_cfg, 0x06, &[0x02]);

    let mut es_body = Vec::with_capacity(3 + dec_cfg.len() + sl_cfg.len());
    es_body.extend_from_slice(&[0x00, 0x00, 0x00]); // ES_ID=0, flags=0
    es_body.extend_from_slice(&dec_cfg);
    es_body.extend_from_slice(&sl_cfg);

    let mut out = Vec::with_capacity(8 + es_body.len());
    out.extend_from_slice(&[0u8; 4]); // FullBox version=0, flags=0
    append_mpeg4_descriptor(&mut out, 0x03, &es_body);
    out
}

fn append_mpeg4_descriptor(dst: &mut Vec<u8>, tag: u8, body: &[u8]) {
    dst.push(tag);
    let mut n = body.len();
    let mut len_bytes = [0u8; 4];
    let mut count = 1usize;
    len_bytes[0] = (n & 0x7F) as u8;
    n >>= 7;
    while n > 0 && count < 4 {
        len_bytes[count] = ((n & 0x7F) as u8) | 0x80;
        n >>= 7;
        count += 1;
    }
    for i in (0..count).rev() {
        dst.push(len_bytes[i]);
    }
    dst.extend_from_slice(body);
}

fn prepare_aac_esds(data: &[u8], avg_bitrate: u32, max_bitrate: u32) -> Option<Vec<u8>> {
    if data.len() < 2 {
        return None;
    }
    // Already an esds FullBox payload (version/flags=0, ES_DescrTag=0x03).
    if data.len() >= 8 && data[0..4] == [0, 0, 0, 0] && data[4] == 0x03 {
        return Some(data.to_vec());
    }
    // Raw ADTS packet (e.g. MPEG-TS AAC copy with empty extradata): parse the
    // 7-byte ADTS fixed header and synthesize the exact 2-byte AudioSpecificConfig.
    if data.len() >= 7 && data[0] == 0xFF && (data[1] & 0xF6) == 0xF0 {
        let profile = (data[2] >> 6) & 0x03;
        let audio_object_type = profile + 1;
        let freq_idx = (data[2] >> 2) & 0x0F;
        if freq_idx >= 13 {
            return None;
        }
        let chan_cfg = ((data[2] & 0x01) << 2) | ((data[3] >> 6) & 0x03);
        let asc0 = (audio_object_type << 3) | (freq_idx >> 1);
        let asc1 = ((freq_idx & 0x01) << 7) | (chan_cfg << 3);
        return Some(build_esds_payload(
            0x40,
            0x15,
            &[asc0, asc1],
            avg_bitrate,
            max_bitrate,
        ));
    }
    Some(build_esds_payload(0x40, 0x15, data, avg_bitrate, max_bitrate))
}

// ---------------------------------------------------------------------------
// Opus dOps
// ---------------------------------------------------------------------------

pub(crate) fn opus_head_to_dops(data: &[u8]) -> Option<Vec<u8>> {
    if data.len() >= 19 && &data[0..8] == b"OpusHead" {
        if (data[8] & 0xF0) != 0 {
            return None;
        }
        let channels = data[9];
        if channels == 0 {
            return None;
        }
        let pre_skip = u16::from_le_bytes([data[10], data[11]]);
        let input_sr = u32::from_le_bytes([data[12], data[13], data[14], data[15]]);
        let output_gain = u16::from_le_bytes([data[16], data[17]]);
        let mapping_family = data[18];

        let extra = if mapping_family != 0 {
            let need = 2 + channels as usize;
            if data.len() < 19 + need {
                return None;
            }
            need
        } else {
            0
        };

        let mut out = Vec::with_capacity(11 + extra);
        out.push(0); // dOps version 0
        out.push(channels);
        out.extend_from_slice(&pre_skip.to_be_bytes());
        out.extend_from_slice(&input_sr.to_be_bytes());
        out.extend_from_slice(&output_gain.to_be_bytes());
        out.push(mapping_family);
        if extra > 0 {
            out.extend_from_slice(&data[19..19 + extra]);
        }
        return Some(out);
    }

    // Already a dOps v0 payload.
    if data.len() >= 11 && data[0] == 0 && data[1] > 0 {
        let channels = data[1] as usize;
        let mapping_family = data[10];
        let expected = 11 + if mapping_family != 0 { 2 + channels } else { 0 };
        if data.len() >= expected {
            return Some(data[..expected].to_vec());
        }
    }
    None
}

// ---------------------------------------------------------------------------
// AC-3 dac3, E-AC-3 dec3, and FLAC dfLa configuration builders
// ---------------------------------------------------------------------------

/// Builds a 3-byte ISO-BMFF `dac3` payload (ETSI TS 102 366 Annex F.4) either
/// from an existing 3-byte `dac3` record or by parsing an AC-3 sync frame
/// beginning with `0x0B 0x77`.
fn prepare_ac3_dac3(data: &[u8]) -> Option<Vec<u8>> {
    if data.len() == 3 {
        return Some(data.to_vec());
    }
    // Parse raw AC-3 syncframe header (syncword 0x0B77).
    if data.len() >= 7 && data[0] == 0x0B && data[1] == 0x77 {
        let fscod = (data[4] >> 6) & 0x03;
        let frmsizecod = data[4] & 0x3F;
        let bsid = (data[5] >> 3) & 0x1F;
        let bsmod = data[5] & 0x07;
        let acmod = (data[6] >> 5) & 0x07;
        let mut br = BitReader::new(&data[6..]);
        br.skip_bits(3)?; // acmod
        if (acmod & 0x01) != 0 && acmod != 1 {
            br.skip_bits(2)?; // cmixlev
        }
        if (acmod & 0x04) != 0 {
            br.skip_bits(2)?; // surmixlev
        }
        if acmod == 2 {
            br.skip_bits(2)?; // dsurmod
        }
        let lfeon = br.read_bits(1)? as u8;
        let bit_rate_code = frmsizecod >> 1;
        // 24-bit dac3: fscod(2) | bsid(5) | bsmod(3) | acmod(3) | lfeon(1) | bit_rate_code(5) | reserved(5)
        let bits: u32 = ((fscod as u32) << 22)
            | ((bsid as u32) << 17)
            | ((bsmod as u32) << 14)
            | ((acmod as u32) << 11)
            | ((lfeon as u32) << 10)
            | ((bit_rate_code as u32) << 5);
        return Some(vec![
            ((bits >> 16) & 0xFF) as u8,
            ((bits >> 8) & 0xFF) as u8,
            (bits & 0xFF) as u8,
        ]);
    }
    if data.len() > 3 && data.len() <= 16 {
        return Some(data[..3].to_vec());
    }
    None
}

struct Eac3IndSub {
    substream_id: u8,
    fscod: u8,
    bsid: u8,
    acmod: u8,
    lfeon: u8,
    num_dep_sub: u8,
    chan_loc: u16,
}

/// Extracts the 9-bit ISO-BMFF `dec3` `chan_loc` mask (ETSI TS 102 366 Table F.6.1)
/// from a dependent E-AC-3 substream's BSI (`chanmape`/`chanmap`, Table E.5).
/// Falls back to Cs (`0x040`) for mono or Lrs/Rrs (`0x080`, standard 7.1) when
/// `chanmape == 0`.
fn parse_eac3_dep_chan_loc(frame: &[u8], acmod: u8) -> u16 {
    if frame.len() >= 6 {
        let mut br = BitReader::new(&frame[5..]);
        let parsed = (|| -> Option<u16> {
            br.skip_bits(5)?; // bsid
            br.skip_bits(5)?; // dialnorm
            if br.read_flag()? {
                br.skip_bits(8)?; // compr
            }
            if acmod == 0 {
                br.skip_bits(5)?; // dialnorm2
                if br.read_flag()? {
                    br.skip_bits(8)?; // compr2
                }
            }
            if br.read_flag()? {
                // 16-bit chanmap bits 10..=2 map 1:1 to 9-bit dec3 chan_loc.
                let chanmap = br.read_bits(16)? as u16;
                let loc = (chanmap >> 2) & 0x01FF;
                if loc != 0 {
                    return Some(loc);
                }
            }
            None
        })();
        if let Some(loc) = parsed {
            return loc;
        }
    }
    if acmod == 1 {
        0x0040
    } else {
        0x0080
    }
}

/// Builds an ISO-BMFF `dec3` payload (ETSI TS 102 366 Annex F.6) either from an
/// existing `dec3` record or by parsing all substreams in an E-AC-3 access unit
/// beginning with syncword `0x0B 0x77` (supporting 5.1, 7.1/Atmos dependent
/// substreams, and `fscod == 3` half sample rates).
fn prepare_eac3_dec3(data: &[u8]) -> Option<Vec<u8>> {
    // Parse raw E-AC-3 access unit if syncword 0x0B77 is present.
    if data.len() >= 6 && data[0] == 0x0B && data[1] == 0x77 {
        let mut ind_subs: Vec<Eac3IndSub> = Vec::with_capacity(2);
        let mut total_words: u64 = 0;
        let mut primary_sr: u32 = 0;
        let mut primary_num_blocks: u32 = 0;
        let mut offset = 0usize;

        while offset + 6 <= data.len() {
            if data[offset] != 0x0B || data[offset + 1] != 0x77 {
                break;
            }
            let strmtyp = (data[offset + 2] >> 6) & 0x03;
            let substream_id = (data[offset + 2] >> 3) & 0x07;
            let frmsiz_words =
                ((((data[offset + 2] & 0x07) as u32) << 8) | (data[offset + 3] as u32)) + 1;
            let frame_bytes = (frmsiz_words as usize) * 2;
            let fscod = (data[offset + 4] >> 6) & 0x03;
            let numblkscod = (data[offset + 4] >> 4) & 0x03;
            let acmod = (data[offset + 4] >> 1) & 0x07;
            let lfeon = data[offset + 4] & 0x01;
            let bsid = (data[offset + 5] >> 3) & 0x1F;
            if bsid <= 10 || strmtyp == 3 {
                break;
            }
            let (sr, num_blocks) = if fscod == 3 {
                let half_sr = match numblkscod {
                    0 => 24_000u32,
                    1 => 22_050u32,
                    2 => 16_000u32,
                    _ => break,
                };
                (half_sr, 6u32)
            } else {
                let full_sr = match fscod {
                    0 => 48_000u32,
                    1 => 44_100u32,
                    _ => 32_000u32,
                };
                let blocks = match numblkscod {
                    0 => 1u32,
                    1 => 2u32,
                    2 => 3u32,
                    _ => 6u32,
                };
                (full_sr, blocks)
            };

            let frame_end = offset.saturating_add(frame_bytes).min(data.len());
            if strmtyp == 0 || strmtyp == 2 {
                // Stop if we wrapped around to a repeated block-group for an
                // already-recorded independent substream (<6-block syncframes).
                if ind_subs.iter().any(|s| s.substream_id == substream_id) || ind_subs.len() >= 8 {
                    break;
                }
                if ind_subs.is_empty() {
                    primary_sr = sr;
                    primary_num_blocks = num_blocks;
                }
                ind_subs.push(Eac3IndSub {
                    substream_id,
                    fscod,
                    bsid,
                    acmod,
                    lfeon,
                    num_dep_sub: 0,
                    chan_loc: 0,
                });
                total_words = total_words.saturating_add(frmsiz_words as u64);
            } else if strmtyp == 1 {
                let Some(parent) = ind_subs.last_mut() else {
                    break;
                };
                parent.num_dep_sub = parent.num_dep_sub.saturating_add(1).min(0x0F);
                parent.chan_loc |= parse_eac3_dep_chan_loc(&data[offset..frame_end], acmod);
                total_words = total_words.saturating_add(frmsiz_words as u64);
            }

            if frame_bytes == 0 || offset.saturating_add(frame_bytes) > data.len() {
                break;
            }
            offset += frame_bytes;
        }

        if !ind_subs.is_empty() && primary_sr > 0 && primary_num_blocks > 0 {
            let data_rate = ((total_words * 16 * (primary_sr as u64))
                / ((primary_num_blocks as u64) * 256 * 1000))
                .min(0x1FFF) as u16;
            let num_ind_sub = ((ind_subs.len() - 1) as u16) & 0x07;
            let hdr16 = (data_rate << 3) | num_ind_sub;
            let mut out = Vec::with_capacity(2 + ind_subs.len() * 4);
            out.extend_from_slice(&hdr16.to_be_bytes());
            for s in &ind_subs {
                let num_dep = s.num_dep_sub.min(0x0F);
                // fscod(2) | bsid(5) | reserved(1)=0
                out.push(((s.fscod & 0x03) << 6) | ((s.bsid & 0x1F) << 1));
                // asvc(1)=0 | bsmod(3)=0 | acmod(3) | lfeon(1)
                out.push(((s.acmod & 0x07) << 1) | (s.lfeon & 0x01));
                if num_dep > 0 {
                    // reserved(3)=0 | num_dep_sub(4) | chan_loc(9)
                    out.push((num_dep << 1) | (((s.chan_loc >> 8) & 0x01) as u8));
                    out.push((s.chan_loc & 0xFF) as u8);
                } else {
                    // reserved(3)=0 | num_dep_sub(4)=0 | reserved(1)=0
                    out.push(0);
                }
            }
            return Some(out);
        }
    }
    if data.len() >= 5 {
        return Some(data.to_vec());
    }
    None
}

/// Normalizes FLAC extradata (MKV `"fLaC"` + metadata blocks, existing `dfLa`
/// FullBox payload, metadata block header + STREAMINFO, or raw 34-byte
/// STREAMINFO from FFmpeg) into a valid ISO-BMFF `dfLa` FullBox payload.
fn prepare_flac_dfla(data: &[u8]) -> Option<Vec<u8>> {
    if data.len() == 34 {
        // Raw 34-byte FLAC STREAMINFO (what libavformat provides for FLAC in MP4/MKV).
        let mut out = Vec::with_capacity(4 + 4 + 34);
        out.extend_from_slice(&[0u8; 4]); // FullBox version=0, flags=0
        out.push(0x80); // last_metadata_block=1, block_type=0 (STREAMINFO)
        out.extend_from_slice(&[0x00, 0x00, 34]); // 24-bit block length = 34
        out.extend_from_slice(data);
        return Some(out);
    }
    if data.len() < 38 {
        return None;
    }
    let blocks = if &data[0..4] == b"fLaC" {
        &data[4..]
    } else if data[0..4] == [0, 0, 0, 0] && data.len() >= 42 && (data[4] & 0x7F) == 0 {
        &data[4..]
    } else if (data[0] & 0x7F) == 0 {
        data
    } else {
        return None;
    };
    if blocks.len() < 38 || (blocks[0] & 0x7F) != 0 {
        return None;
    }
    let block_len = ((blocks[1] as usize) << 16) | ((blocks[2] as usize) << 8) | (blocks[3] as usize);
    if block_len < 34 || 4 + block_len > blocks.len() {
        return None;
    }
    let mut out = Vec::with_capacity(4 + blocks.len());
    out.extend_from_slice(&[0u8; 4]); // FullBox version=0, flags=0
    out.extend_from_slice(blocks);
    Some(out)
}

fn parse_flac_streaminfo_from_dfla(dfla: &[u8]) -> Option<(u32, u16, u16)> {
    if dfla.len() < 4 + 4 + 34 {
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
    Some((sr, ch, bd))
}
