//! Pure-Rust ISO-BMFF / CMAF codec configuration, sample normalization, and
//! `ftyp` + `moov` initialization segment builder.

use crate::box_writer::{encode_iso639_lang, BoxWriter, IDENTITY_MATRIX};

/// Supported CMAF video and audio codecs produced by `goby-video` and `goby-audio`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Codec {
    H264,
    Hevc,
    Av1,
    Vp9,
    Mpeg4,
    Aac,
    Opus,
    Ac3,
    Eac3,
    Flac,
}

impl Codec {
    pub fn is_video(self) -> bool {
        matches!(
            self,
            Codec::H264 | Codec::Hevc | Codec::Av1 | Codec::Vp9 | Codec::Mpeg4
        )
    }

    pub fn is_audio(self) -> bool {
        matches!(
            self,
            Codec::Aac | Codec::Opus | Codec::Ac3 | Codec::Eac3 | Codec::Flac
        )
    }

    pub fn from_name(name: &str) -> Option<Self> {
        let lower = name.trim().to_ascii_lowercase();
        match lower.as_str() {
            "h264" | "avc" | "avc1" => Some(Codec::H264),
            "hevc" | "h265" | "hvc1" | "hev1" => Some(Codec::Hevc),
            "av1" | "av01" => Some(Codec::Av1),
            "vp9" | "vp09" => Some(Codec::Vp9),
            "mpeg4" | "mp4v" => Some(Codec::Mpeg4),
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
            language: String::new(),
            width,
            height,
            bit_depth: 8,
            pixel_aspect: None,
            color_info: None,
            mastering_display: None,
            content_light_level: None,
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
            language: String::new(),
            width: 0,
            height: 0,
            bit_depth: 0,
            pixel_aspect: None,
            color_info: None,
            mastering_display: None,
            content_light_level: None,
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
                Some(Self {
                    sample_entry_type: *b"hvc1",
                    config_box_type: *b"hvcC",
                    config_payload: payload,
                    src_nal_len_size: nal_len_size,
                })
            }
            Codec::Av1 => {
                let payload = prepare_av1c(raw)?;
                Some(Self {
                    sample_entry_type: *b"av01",
                    config_box_type: *b"av1C",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
            Codec::Vp9 => Some(Self {
                sample_entry_type: *b"vp09",
                config_box_type: *b"vpcC",
                config_payload: build_vpcc_payload(cfg),
                src_nal_len_size: 0,
            }),
            Codec::Mpeg4 => {
                if raw.is_empty() {
                    return None;
                }
                Some(Self {
                    sample_entry_type: *b"mp4v",
                    config_box_type: *b"esds",
                    config_payload: build_esds_payload(
                        0x20,
                        0x11,
                        raw,
                        cfg.avg_bitrate,
                        cfg.max_bitrate,
                    ),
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
                let payload = prepare_dac3(raw)?;
                Some(Self {
                    sample_entry_type: *b"ac-3",
                    config_box_type: *b"dac3",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
            Codec::Eac3 => {
                let payload = prepare_dec3(raw)?;
                Some(Self {
                    sample_entry_type: *b"ec-3",
                    config_box_type: *b"dec3",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
            Codec::Flac => {
                let payload = prepare_dfla(raw)?;
                Some(Self {
                    sample_entry_type: *b"fLaC",
                    config_box_type: *b"dfLa",
                    config_payload: payload,
                    src_nal_len_size: 0,
                })
            }
        }
    }

    /// Synthesizes a valid fallback codec configuration box from `TrackConfig`
    /// parameters when a lazy-extradata audio track (AC-3 / E-AC-3) has not yet
    /// received a packet before the first fragment forces init-segment emission.
    pub(crate) fn fallback_from_track_config(cfg: &TrackConfig) -> Option<Self> {
        let bitrate_bps = if cfg.avg_bitrate > 0 {
            cfg.avg_bitrate
        } else {
            cfg.max_bitrate
        };
        match cfg.codec {
            Codec::Ac3 => Some(Self {
                sample_entry_type: *b"ac-3",
                config_box_type: *b"dac3",
                config_payload: synthesize_fallback_dac3(
                    cfg.sample_rate,
                    cfg.channels,
                    bitrate_bps,
                ),
                src_nal_len_size: 0,
            }),
            Codec::Eac3 => Some(Self {
                sample_entry_type: *b"ec-3",
                config_box_type: *b"dec3",
                config_payload: synthesize_fallback_dec3(
                    cfg.sample_rate,
                    cfg.channels,
                    bitrate_bps,
                ),
                src_nal_len_size: 0,
            }),
            _ => None,
        }
    }
}

/// Writes `ftyp` + `moov` initialization segment for all prepared tracks into `out`.
pub(crate) fn write_init_segment(
    tracks: &[(&TrackConfig, &PreparedCodecBox)],
    out: &mut Vec<u8>,
) -> Result<(), String> {
    if tracks.is_empty() {
        return Err("cannot build CMAF init segment with zero tracks".to_string());
    }
    let mut max_track_id = 0u32;
    for (cfg, _) in tracks {
        if cfg.timescale == 0 {
            return Err("CMAF track timescale must be non-zero".to_string());
        }
        if cfg.track_id > max_track_id {
            max_track_id = cfg.track_id;
        }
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
    w.u32(max_track_id.saturating_add(1)); // next_track_ID
    w.end_box(mvhd);

    // per-track trak
    for &(cfg, codec_box) in tracks {
        write_init_trak(&mut w, cfg, codec_box)?;
    }

    // mvex -> per-track trex
    let mvex = w.begin_box(b"mvex");
    for &(cfg, _) in tracks {
        let trex = w.begin_full_box(b"trex", 0, 0);
        w.u32(cfg.track_id);
        w.u32(1); // default_sample_description_index
        w.u32(cfg.default_sample_duration);
        w.u32(0); // default_sample_size
        w.u32(0); // default_sample_flags
        w.end_box(trex);
    }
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

    w.end_box(entry);
    Ok(())
}

fn write_audio_sample_entry(
    w: &mut BoxWriter<'_>,
    cfg: &TrackConfig,
    codec_box: &PreparedCodecBox,
) -> Result<(), String> {
    let channels = if cfg.channels > 0 {
        cfg.channels
    } else if cfg.codec == Codec::Opus && codec_box.config_payload.len() >= 2 {
        codec_box.config_payload[1] as u16
    } else {
        2
    };
    let sample_rate = if cfg.codec == Codec::Opus {
        48_000
    } else if cfg.sample_rate > 0 {
        cfg.sample_rate
    } else {
        cfg.timescale
    };
    if sample_rate == 0 || channels == 0 {
        return Err("audio track missing sample_rate or channels".to_string());
    }
    let sample_size = if cfg.sample_size > 0 {
        cfg.sample_size
    } else {
        16
    };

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
        Codec::Vp9
        | Codec::Mpeg4
        | Codec::Opus
        | Codec::Ac3
        | Codec::Eac3
        | Codec::Flac => out.extend_from_slice(sample),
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

fn find_annexb_start_code(b: &[u8], start: usize) -> Option<(usize, usize)> {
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

struct BitReader<'a> {
    data: &'a [u8],
    bit_pos: usize,
}

impl<'a> BitReader<'a> {
    fn new(data: &'a [u8]) -> Self {
        Self { data, bit_pos: 0 }
    }

    fn read_bits(&mut self, n: usize) -> Option<u64> {
        if n == 0 {
            return Some(0);
        }
        if n > 64 || self.bit_pos + n > self.data.len() * 8 {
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

    fn skip_bits(&mut self, n: usize) -> Option<()> {
        if self.bit_pos + n > self.data.len() * 8 {
            return None;
        }
        self.bit_pos += n;
        Some(())
    }

    /// Reads an unsigned Exp-Golomb coded value `ue(v)` (H.264 / H.265).
    fn read_ue(&mut self) -> Option<u32> {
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
        Some(((1u64 << leading_zeros) - 1 + suffix) as u32)
    }

    /// Reads an AV1 unsigned variable-length code `uvlc()`.
    fn read_uvlc(&mut self) -> Option<u32> {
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

fn strip_emulation_prevention(data: &[u8]) -> Vec<u8> {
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
        out.extend_from_slice(&(sps.len() as u16).to_be_bytes());
        out.extend_from_slice(sps);
    }

    let pps_count = pps_list.len().min(255);
    out.push(pps_count as u8);
    for pps in pps_list.iter().take(pps_count) {
        out.extend_from_slice(&(pps.len() as u16).to_be_bytes());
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
            out.extend_from_slice(&(ext.len() as u16).to_be_bytes());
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
        out.extend_from_slice(&(list.len() as u16).to_be_bytes());
        for nal in list {
            out.extend_from_slice(&(nal.len() as u16).to_be_bytes());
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
// VP9 vpcC builder
// ---------------------------------------------------------------------------

fn build_vpcc_payload(cfg: &TrackConfig) -> Vec<u8> {
    let bit_depth = if cfg.bit_depth >= 10 { 10u8 } else { 8u8 };
    let profile = if bit_depth >= 10 { 2u8 } else { 0u8 };
    let (primaries, transfer, matrix, full_range) = match cfg.color_info {
        Some(c) => (
            c.primaries as u8,
            c.transfer as u8,
            c.matrix as u8,
            u8::from(c.full_range),
        ),
        None => (1, 1, 1, 0),
    };
    // FullBox version=1, flags=0
    vec![
        1,
        0,
        0,
        0,
        profile,
        31, // level 3.1
        (bit_depth << 4) | (1 << 1) | full_range, // 4:2:0 colocated/vertical
        primaries,
        transfer,
        matrix,
        0,
        0, // codecIntializationDataSize = 0
    ]
}

// ---------------------------------------------------------------------------
// MPEG-4 ESDS (AAC / MPEG-4 Visual)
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
// Opus dOps, AC-3 dac3, E-AC-3 dec3, FLAC dfLa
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

fn prepare_dac3(data: &[u8]) -> Option<Vec<u8>> {
    if data.len() < 3 {
        return None;
    }
    // AC-3 syncframe starts with 0x0B 0x77 (at least 7 bytes).
    if data.len() >= 7 && data[0] == 0x0B && data[1] == 0x77 {
        let fscod = (data[4] >> 6) & 0x03;
        let frmsizecod = data[4] & 0x3F;
        let bit_rate_code = frmsizecod >> 1;
        let bsid = (data[5] >> 3) & 0x1F;
        let bsmod = data[5] & 0x07;
        let mut br = BitReader::new(&data[6..]);
        let acmod = br.read_bits(3)? as u8;
        if (acmod & 1) != 0 && acmod != 1 {
            br.skip_bits(2)?; // cmixlev
        }
        if (acmod & 4) != 0 {
            br.skip_bits(2)?; // surmixlev
        }
        if acmod == 2 {
            br.skip_bits(2)?; // dsurmod
        }
        let lfeon = br.read_bits(1)? as u8;
        let packed: u32 = ((fscod as u32) << 22)
            | ((bsid as u32) << 17)
            | ((bsmod as u32) << 14)
            | ((acmod as u32) << 11)
            | ((lfeon as u32) << 10)
            | ((bit_rate_code as u32) << 5);
        return Some(vec![
            ((packed >> 16) & 0xFF) as u8,
            ((packed >> 8) & 0xFF) as u8,
            (packed & 0xFF) as u8,
        ]);
    }
    Some(data[..3].to_vec())
}

fn ac3_channels_to_acmod_lfe(channels: u16) -> (u8, u8) {
    match channels {
        1 => (1, 0),          // 1/0 (mono)
        2 => (2, 0),          // 2/0 (stereo)
        3 => (3, 0),          // 3/0 (L, C, R)
        4 => (6, 0),          // 2/2 (L, R, Ls, Rs)
        5 => (7, 0),          // 3/2 (L, C, R, Ls, Rs)
        c if c >= 6 => (7, 1), // 3/2 + LFE (5.1 / 7.1)
        _ => (2, 0),          // default stereo
    }
}

fn synthesize_fallback_dac3(sample_rate: u32, channels: u16, bitrate_bps: u32) -> Vec<u8> {
    const AC3_BITRATES_KBPS: [u32; 19] = [
        32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 448, 512, 576, 640,
    ];
    let fscod: u8 = match sample_rate {
        44_100 => 1,
        32_000 => 2,
        _ => 0, // 48 kHz default
    };
    let (acmod, lfeon) = ac3_channels_to_acmod_lfe(channels);
    let bit_rate_code: u8 = if bitrate_bps > 0 {
        let kbps = bitrate_bps / 1000;
        AC3_BITRATES_KBPS
            .iter()
            .position(|&r| r >= kbps)
            .unwrap_or(AC3_BITRATES_KBPS.len() - 1) as u8
    } else if channels >= 6 {
        15 // 448 kbps
    } else {
        10 // 192 kbps
    };
    let bsid: u8 = 8;
    let bsmod: u8 = 0;
    let packed: u32 = ((fscod as u32) << 22)
        | ((bsid as u32) << 17)
        | ((bsmod as u32) << 14)
        | ((acmod as u32) << 11)
        | ((lfeon as u32) << 10)
        | ((bit_rate_code as u32) << 5);
    vec![
        ((packed >> 16) & 0xFF) as u8,
        ((packed >> 8) & 0xFF) as u8,
        (packed & 0xFF) as u8,
    ]
}

fn synthesize_fallback_dec3(sample_rate: u32, channels: u16, bitrate_bps: u32) -> Vec<u8> {
    let fscod: u8 = match sample_rate {
        44_100 => 1,
        32_000 => 2,
        24_000 | 22_050 | 16_000 => 3,
        _ => 0, // 48 kHz default
    };
    let (acmod, lfeon) = ac3_channels_to_acmod_lfe(channels);
    let data_rate_kbps: u16 = if bitrate_bps > 0 {
        (bitrate_bps / 1000).clamp(1, 0x1FFF) as u16
    } else if channels >= 6 {
        448
    } else {
        192
    };
    let bsid: u8 = 16;
    let b0 = ((data_rate_kbps >> 5) & 0xFF) as u8;
    let b1 = ((data_rate_kbps & 0x1F) as u8) << 3; // num_ind_sub = 0
    let b2 = ((fscod & 0x03) << 6) | ((bsid & 0x1F) << 1);
    let b3 = ((acmod & 0x07) << 1) | (lfeon & 0x01);
    let b4 = 0u8; // num_dep_sub = 0, reserved = 0
    vec![b0, b1, b2, b3, b4]
}

fn eac3_sample_rate(fscod: u8, fscod2: u8) -> Option<u32> {
    if fscod == 3 {
        match fscod2 {
            0 => Some(24_000),
            1 => Some(22_050),
            2 => Some(16_000),
            _ => None,
        }
    } else {
        match fscod {
            0 => Some(48_000),
            1 => Some(44_100),
            2 => Some(32_000),
            _ => None,
        }
    }
}

fn eac3_num_blocks(numblkscod: u8) -> u32 {
    match numblkscod {
        0 => 1,
        1 => 2,
        2 => 3,
        _ => 6,
    }
}

fn prepare_dec3(data: &[u8]) -> Option<Vec<u8>> {
    if data.len() < 5 {
        return None;
    }
    // E-AC-3 syncframe starts with 0x0B 0x77.
    if data.len() >= 8 && data[0] == 0x0B && data[1] == 0x77 {
        let mut br = BitReader::new(&data[2..]);
        let strmtyp = br.read_bits(2)? as u8;
        let substreamid = br.read_bits(3)? as u8;
        let frmsiz = br.read_bits(11)? as u32;
        let fscod = br.read_bits(2)? as u8;
        let (fscod2, numblkscod) = if fscod == 3 {
            (br.read_bits(2)? as u8, 3u8)
        } else {
            (0u8, br.read_bits(2)? as u8)
        };
        let acmod = br.read_bits(3)? as u8;
        let lfeon = br.read_bits(1)? as u8;
        let bsid = br.read_bits(5)? as u8;
        let _ = (strmtyp, substreamid);

        let sr = eac3_sample_rate(fscod, fscod2)?;
        let blocks = eac3_num_blocks(numblkscod);
        let frame_bytes = ((frmsiz + 1) * 2) as usize;
        let mut total_bps = (frame_bytes as u64 * 8 * sr as u64) / (blocks as u64 * 256);

        // Walk any subsequent dependent substreams (strmtyp == 1) in this access
        // unit (e.g. 7.1 / Atmos E-AC-3) to populate num_dep_sub, chan_loc, and
        // aggregate data_rate.
        let mut num_dep_sub: u8 = 0;
        let mut chan_loc: u16 = 0;
        let mut offset = frame_bytes;
        while offset + 8 <= data.len() && data[offset] == 0x0B && data[offset + 1] == 0x77 {
            let mut dbr = BitReader::new(&data[offset + 2..]);
            let Some(dep_strmtyp) = dbr.read_bits(2) else {
                break;
            };
            let Some(_dep_substreamid) = dbr.read_bits(3) else {
                break;
            };
            let Some(dep_frmsiz) = dbr.read_bits(11) else {
                break;
            };
            let dep_frame_bytes = ((dep_frmsiz as usize) + 1) * 2;
            if dep_strmtyp != 1 || offset + dep_frame_bytes > data.len() {
                break;
            }
            let Some(dep_fscod) = dbr.read_bits(2).map(|v| v as u8) else {
                break;
            };
            let (dep_fscod2, dep_numblkscod) = if dep_fscod == 3 {
                let Some(f2) = dbr.read_bits(2) else {
                    break;
                };
                (f2 as u8, 3u8)
            } else {
                let Some(nb) = dbr.read_bits(2) else {
                    break;
                };
                (0u8, nb as u8)
            };
            let Some(dep_sr) = eac3_sample_rate(dep_fscod, dep_fscod2) else {
                break;
            };
            let dep_blocks = eac3_num_blocks(dep_numblkscod);
            let Some(dep_acmod) = dbr.read_bits(3).map(|v| v as u8) else {
                break;
            };
            let Some(_dep_lfeon) = dbr.read_bits(1) else {
                break;
            };
            let Some(_dep_bsid) = dbr.read_bits(5) else {
                break;
            };

            total_bps += (dep_frame_bytes as u64 * 8 * dep_sr as u64) / (dep_blocks as u64 * 256);
            num_dep_sub = num_dep_sub.saturating_add(1).min(15);

            // Parse dependent substream BSI up to custom channel map (ETSI TS 102 366 E.1.2.2).
            if dbr.skip_bits(5).is_some() {
                // compre + optional compr
                if let Some(compre) = dbr.read_bits(1) {
                    let ok_comp = if compre != 0 {
                        dbr.skip_bits(8).is_some()
                    } else {
                        true
                    };
                    let ok_dual = if ok_comp && dep_acmod == 0 {
                        if dbr.skip_bits(5).is_some() {
                            match dbr.read_bits(1) {
                                Some(1) => dbr.skip_bits(8).is_some(),
                                Some(0) => true,
                                _ => false,
                            }
                        } else {
                            false
                        }
                    } else {
                        ok_comp
                    };
                    if ok_dual && dbr.read_bits(1) == Some(1) {
                        if let Some(chanmap) = dbr.read_bits(16) {
                            // ETSI TS 102 366 Table E.5 -> Table F.6.1:
                            // chanmap bits 10..=2 (Lc/Rc .. LFE2) map directly to
                            // 9-bit chan_loc bits 8..=0 (MSB = Lc/Rc, bit 7 = Lrs/Rrs, LSB = LFE2).
                            chan_loc |= ((chanmap >> 2) & 0x1FF) as u16;
                        }
                    }
                }
            }

            offset += dep_frame_bytes;
        }

        let data_rate_kbps = (total_bps / 1000).min(0x1FFF) as u16;
        let b0 = ((data_rate_kbps >> 5) & 0xFF) as u8;
        let b1 = ((data_rate_kbps & 0x1F) as u8) << 3; // num_ind_sub = 0 (1 independent substream)
        let b2 = ((fscod & 0x03) << 6) | ((bsid & 0x1F) << 1);
        let b3 = ((acmod & 0x07) << 1) | (lfeon & 0x01);
        if num_dep_sub > 0 {
            let b4 = ((num_dep_sub & 0x0F) << 1) | (((chan_loc >> 8) & 0x01) as u8);
            let b5 = (chan_loc & 0xFF) as u8;
            return Some(vec![b0, b1, b2, b3, b4, b5]);
        }
        let b4 = 0u8; // num_dep_sub=0, reserved=0
        return Some(vec![b0, b1, b2, b3, b4]);
    }
    Some(data.to_vec())
}

fn prepare_dfla(data: &[u8]) -> Option<Vec<u8>> {
    // FFmpeg FLAC codecpar extradata is often a bare 34-byte STREAMINFO block.
    if data.len() == 34 {
        let mut out = Vec::with_capacity(4 + 4 + 34);
        out.extend_from_slice(&[0u8; 4]); // FullBox version=0, flags=0
        out.extend_from_slice(&[0x80, 0x00, 0x00, 0x22]); // last=1, type=STREAMINFO(0), len=34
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
    let block_len =
        ((blocks[1] as usize) << 16) | ((blocks[2] as usize) << 8) | (blocks[3] as usize);
    if block_len < 34 || 4 + block_len > blocks.len() {
        return None;
    }
    let mut out = Vec::with_capacity(4 + blocks.len());
    out.extend_from_slice(&[0u8; 4]); // FullBox version=0, flags=0
    out.extend_from_slice(blocks);
    Some(out)
}
