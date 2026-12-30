//! Canonical Rust Tier-1 CMAF remux, GBRA raw-audio, container index builder,
//! and embedded subtitle/PGS window extraction jobs for `goby-cpu-worker`.

use std::ffi::c_int;
use std::fs::File;
use std::io::{self, IoSlice, Write};
use std::os::unix::fs::FileExt;
use std::sync::Arc;

use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::{
    BuildIndexResult, BuildIndexSpec, ExtractPgsWindowResult, ExtractPgsWindowSpec,
    ExtractTextSubsResult, ExtractTextSubsSpec, IndexAudioTrack, IndexColorInfo, IndexKeyframe,
    IndexSegmentSpec, IndexSubtitleTrack, IndexVideoTrack, RemuxInitResult, RemuxInitSpec,
    RemuxRawAudioResult, RemuxRawAudioSpec, RemuxSegmentResult, RemuxSegmentSpec,
};
use goby_libav::{
    av_err_eof, av_err_string, av_nopts, ffi, pack_content_light_level_box,
    pack_mastering_display_box, rational, AvFormatInput, AvPacket, OpenInput, AVIO_BUF_SIZE,
    AVIO_RANDOM_SEEK_BUF_SIZE,
};
use goby_mediaframe::{
    build_init_segment_with_fallback, Codec, SampleInput, StandaloneSegmentWriter, TrackConfig,
    VideoColorInfo, NOPTS,
};

pub use crate::demux_cache::{
    encode_base64, partition_segments, write_gbra_v1, DEFAULT_GRID_MS, GBRA_CODEC_AC3,
    GBRA_CODEC_DTS, GBRA_CODEC_EAC3, GBRA_CODEC_FLAC, GBRA_CODEC_MLP, GBRA_CODEC_PCM,
    GBRA_CODEC_TRUEHD, GBRA_CODEC_UNKNOWN, GBRA_HEADER_SIZE, GBRA_MAGIC, GBRA_VERSION,
};
use crate::demux_cache::{
    get_or_parse_container, normalize_lang, CachedContainer, FastRemuxError, GbraPushError,
    GbraV1Builder,
};
use crate::probe::{
    is_attached_pic_disposition, normalize_codec_name, normalize_container,
    parse_av_dovi_conf_record,
};
use crate::{cstr_to_string, dict_get_string};
pub use crate::sub_format::append_pgs_sup_segments;
use crate::sub_format::{
    ass_packet_to_plain_text, format_ass_dialogue_line, format_srt_timestamp, format_vtt_timestamp,
    is_text_subtitle_codec_id, trim_trailing_nuls, unwrap_mov_text_payload, DEFAULT_ASS_HEADER,
    DEFAULT_CUE_DURATION_MS,
};

const MAX_SUBTITLE_OUTPUT_BYTES: usize = 32 << 20;
const PGS_WINDOW_LOOKBACK_MS: i64 = 5_000;
const BUILD_INDEX_ARENA_THRESHOLD_BYTES: usize = 512 * 1024;

/// Borrowed or locally opened seekable regular file for pure-Rust `pread` demuxing.
/// Borrowing `&File` from `Option<JobInput>` preserves `in_source` untouched if we
/// need to fall back to `AvFormatInput::open`.
enum LocalSource<'a> {
    Borrowed(&'a File),
    Owned(File),
}

impl LocalSource<'_> {
    fn as_file(&self) -> &File {
        match self {
            LocalSource::Borrowed(f) => f,
            LocalSource::Owned(f) => f,
        }
    }
}

fn open_local_seekable<'a>(
    input_url: &str,
    input_format: &str,
    in_source: &'a Option<JobInput>,
) -> Option<LocalSource<'a>> {
    if !input_format.is_empty() {
        let fmt = input_format.trim().to_ascii_lowercase();
        if !matches!(
            fmt.as_str(),
            "mp4" | "mov" | "m4v" | "m4a" | "matroska" | "mkv" | "webm" | "matroska,webm"
        ) {
            return None;
        }
    }
    match in_source {
        Some(JobInput::File(f)) => {
            if f.metadata().map(|m| m.is_file()).unwrap_or(false) {
                Some(LocalSource::Borrowed(f))
            } else {
                None
            }
        }
        Some(JobInput::Slab(_)) => None,
        None => {
            let path = input_url.strip_prefix("file://").unwrap_or(input_url);
            if path.is_empty() || path.contains("://") {
                return None;
            }
            let f = File::open(path).ok()?;
            if f.metadata().map(|m| m.is_file()).unwrap_or(false) {
                Some(LocalSource::Owned(f))
            } else {
                None
            }
        }
    }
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
    Arena { file: File, offset: u64 },
    Job(&'a mut JobOutput),
}

impl<'a> OutputSink<'a> {
    fn open(
        output: Option<&'a mut JobOutput>,
        arena_file: Option<File>,
        arena_offset: u64,
        op_name: &str,
    ) -> Result<(Self, u64), JobResult> {
        if let Some(af) = arena_file {
            Ok((
                OutputSink::Arena {
                    file: af,
                    offset: arena_offset,
                },
                arena_offset,
            ))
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
            OutputSink::Arena { file, offset } => {
                file.write_all_at(buf, *offset)?;
                *offset = offset.checked_add(buf.len() as u64).ok_or_else(|| {
                    io::Error::new(io::ErrorKind::InvalidInput, "arena write offset overflow")
                })?;
                Ok(buf.len())
            }
            OutputSink::Job(j) => j.write(buf),
        }
    }

    fn write_vectored(&mut self, bufs: &[IoSlice<'_>]) -> io::Result<usize> {
        match self {
            OutputSink::Arena { file, offset } => {
                let mut total = 0usize;
                for s in bufs {
                    if !s.is_empty() {
                        file.write_all_at(s, *offset)?;
                        *offset = offset.checked_add(s.len() as u64).ok_or_else(|| {
                            io::Error::new(
                                io::ErrorKind::InvalidInput,
                                "arena write offset overflow",
                            )
                        })?;
                        total += s.len();
                    }
                }
                Ok(total)
            }
            OutputSink::Job(j) => match j {
                JobOutput::File(f) => f.write_vectored(bufs),
                JobOutput::Slab(w) => {
                    let mut total = 0usize;
                    for s in bufs {
                        if !s.is_empty() {
                            let n = w.write(s)?;
                            total += n;
                            if n < s.len() {
                                break;
                            }
                        }
                    }
                    Ok(total)
                }
            },
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match self {
            OutputSink::Arena { .. } => Ok(()),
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

unsafe fn extradata_slice(par: *const ffi::AVCodecParameters) -> &'static [u8] {
    if par.is_null() || (*par).extradata.is_null() || (*par).extradata_size <= 0 {
        return &[];
    }
    std::slice::from_raw_parts((*par).extradata as *const u8, (*par).extradata_size as usize)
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
                if let Some(packed) = pack_mastering_display_box(m) {
                    res.mdcv = Some(packed);
                }
            }
            ffi::AV_PKT_DATA_CONTENT_LIGHT_LEVEL
                if size >= std::mem::size_of::<ffi::AVContentLightMetadata>() =>
            {
                let c = &*(sd.data as *const ffi::AVContentLightMetadata);
                if let Some(packed) = pack_content_light_level_box(c) {
                    res.clli = Some(packed);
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

/// Computes the uniform non-negative timestamp shift (in `st->time_base` ticks)
/// needed to keep CMAF `tfdt >= 0` across Segment 0 and all subsequent segments
/// when the container carries an `elst` negative DTS/PTS offset or Matroska
/// B-frame reorder delay. Returns `(ts_shift_st, index_has_neg_ts)`.
unsafe fn stream_neg_dts_shift(
    fmt: *const ffi::AVFormatContext,
    st: *mut ffi::AVStream,
) -> (i64, bool) {
    if st.is_null() {
        return (0, false);
    }
    let nopts = av_nopts();
    let nb_entries = ffi::avformat_index_get_entries_count(st);
    if nb_entries > 0 {
        let first_ent = ffi::avformat_index_get_entry(st, 0);
        if !first_ent.is_null()
            && (*first_ent).timestamp != nopts
            && (*first_ent).timestamp < 0
        {
            return (-(*first_ent).timestamp, true);
        }
    }
    if (*st).start_time != nopts && (*st).start_time < 0 {
        return (-(*st).start_time, false);
    }
    if !fmt.is_null() && !(*fmt).iformat.is_null() && !(*st).codecpar.is_null() {
        let par = (*st).codecpar;
        if (*par).codec_type == ffi::AVMEDIA_TYPE_VIDEO && (*par).video_delay > 0 {
            let fmt_name = cstr_to_string((*(*fmt).iformat).name);
            if fmt_name.contains("matroska") || fmt_name.contains("webm") {
                let fr = if (*st).avg_frame_rate.num > 0 && (*st).avg_frame_rate.den > 0 {
                    (*st).avg_frame_rate
                } else if (*st).r_frame_rate.num > 0 && (*st).r_frame_rate.den > 0 {
                    (*st).r_frame_rate
                } else {
                    rational(24, 1)
                };
                let frame_dur_st = ffi::av_rescale_q(
                    1,
                    rational(fr.den, fr.num),
                    (*st).time_base,
                )
                .max(1);
                let delay = ((*par).video_delay as i64).min(16);
                return (delay.saturating_mul(frame_dur_st), false);
            }
        }
    }
    (0, false)
}

unsafe fn build_track_config_from_stream(
    fmt: *const ffi::AVFormatContext,
    st: *mut ffi::AVStream,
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
    let (ts_shift_st, _) = stream_neg_dts_shift(fmt, st);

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
        if ts_shift_st > 0 {
            tc.media_time_offset = ffi::av_rescale_q(
                ts_shift_st,
                (*st).time_base,
                rational(1, timescale as i32),
            )
            .max(0);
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
        if ts_shift_st > 0 {
            tc.media_time_offset = ffi::av_rescale_q(
                ts_shift_st,
                (*st).time_base,
                rational(1, timescale as i32),
            )
            .max(0);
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

// ---------------------------------------------------------------------------
// Job 1: build_index
// ---------------------------------------------------------------------------

fn encode_build_index_output(
    out: &BuildIndexResult,
    arena_file: Option<File>,
) -> (JobResult, Option<serde_json::Value>) {
    encode_build_index_output_with_threshold(out, arena_file, BUILD_INDEX_ARENA_THRESHOLD_BYTES)
}

fn encode_build_index_output_with_threshold(
    out: &BuildIndexResult,
    arena_file: Option<File>,
    threshold_bytes: usize,
) -> (JobResult, Option<serde_json::Value>) {
    if let Some(af) = arena_file {
        let json_bytes = match serde_json::to_vec(out) {
            Ok(b) => b,
            Err(e) => {
                return (
                    JobResult::error(
                        "serialize_failed",
                        true,
                        format!("failed to serialize build_index result: {}", e),
                    ),
                    None,
                );
            }
        };
        if json_bytes.len() > threshold_bytes {
            if let Err(e) = af.write_all_at(&json_bytes, 0) {
                return (
                    JobResult::error(
                        "io_error",
                        false,
                        format!("build_index write to arena_file failed: {}", e),
                    ),
                    None,
                );
            }
            return (
                JobResult::success(0),
                Some(serde_json::json!({ "arena_bytes": json_bytes.len() })),
            );
        }
    }
    match serde_json::to_value(out) {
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

pub fn run_build_index(
    spec: &BuildIndexSpec,
    in_source: Option<JobInput>,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }
    if let Some(src) = open_local_seekable(&spec.input_url, &spec.input_format, &in_source) {
        if let Some(cached) = get_or_parse_container(src.as_file()) {
            let fast_out = match cached {
                CachedContainer::Mp4(mp4) => mp4.build_index(spec),
                CachedContainer::Mkv(mkv) => mkv.build_index(src.as_file(), spec),
                CachedContainer::Unsupported => None,
            };
            if let Some(out) = fast_out {
                return encode_build_index_output(&out, arena_file);
            }
        }
    }
    run_build_index_ffmpeg(spec, in_source, arena_file, cancel)
}

fn run_build_index_ffmpeg(
    spec: &BuildIndexSpec,
    in_source: Option<JobInput>,
    arena_file: Option<File>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let mut input = match AvFormatInput::open_bounded_playback(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        AVIO_RANDOM_SEEK_BUF_SIZE,
        None,
        None,
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };
    input.hint_access_pattern(true);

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

    encode_build_index_output(&out, arena_file)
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
    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }
    if let Some(src) = open_local_seekable(&spec.input_url, &spec.input_format, &in_source) {
        if let Some(cached) = get_or_parse_container(src.as_file()) {
            let fast_res = match cached {
                CachedContainer::Mp4(mp4) => mp4.remux_init(src.as_file(), spec),
                CachedContainer::Mkv(mkv) => mkv.remux_init(src.as_file(), spec),
                CachedContainer::Unsupported => Err(FastRemuxError::Fallback),
            };
            match fast_res {
                Ok((init_bytes, meta)) => {
                    if cancel.is_canceled_or_shutdown() {
                        return (JobResult::canceled(0), None);
                    }
                    let mut sink = OutputSink::Job(output);
                    if let Err(e) = sink.write_all(&init_bytes).and_then(|()| sink.flush()) {
                        return (map_write_err(&sink, e, "remux_init"), None);
                    }
                    return (JobResult::success(0), serde_json::to_value(&meta).ok());
                }
                Err(FastRemuxError::Fallback) => {}
                Err(FastRemuxError::Canceled) => return (JobResult::canceled(0), None),
                Err(FastRemuxError::Job(r)) => return (r, None),
                Err(FastRemuxError::Write(e)) => {
                    let sink = OutputSink::Job(output);
                    return (map_write_err(&sink, e, "remux_init"), None);
                }
            }
        }
    }
    run_remux_init_ffmpeg(spec, in_source, output, cancel)
}

fn run_remux_init_ffmpeg(
    spec: &RemuxInitSpec,
    in_source: Option<JobInput>,
    output: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let keep_idx = (spec.stream_index >= 0).then_some(spec.stream_index);
    let mut input = match AvFormatInput::open_bounded_playback(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        AVIO_RANDOM_SEEK_BUF_SIZE,
        keep_idx,
        None,
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };
    input.hint_access_pattern(true);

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

    let (cfg, norm_codec) = match unsafe { build_track_config_from_stream(fmt, st, spec.track_id) } {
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

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    if let Some(src) = open_local_seekable(&spec.input_url, &spec.input_format, &in_source) {
        if let Some(cached) = get_or_parse_container(src.as_file()) {
            let fast_res = match cached {
                CachedContainer::Mp4(mp4) => {
                    mp4.remux_segment(src.as_file(), spec, &mut sink, arena_off, cancel)
                }
                CachedContainer::Mkv(mkv) => {
                    mkv.remux_segment(src.as_file(), spec, &mut sink, arena_off, cancel)
                }
                CachedContainer::Unsupported => Err(FastRemuxError::Fallback),
            };
            match fast_res {
                Ok(meta) => {
                    return (
                        JobResult::success(meta.sample_count as i64),
                        serde_json::to_value(&meta).ok(),
                    );
                }
                Err(FastRemuxError::Fallback) => {}
                Err(FastRemuxError::Canceled) => return (JobResult::canceled(0), None),
                Err(FastRemuxError::Job(r)) => return (r, None),
                Err(FastRemuxError::Write(e)) => {
                    return (map_write_err(&sink, e, "remux_segment"), None);
                }
            }
        }
    }

    run_remux_segment_ffmpeg(spec, in_source, &mut sink, arena_off, cancel)
}

fn run_remux_segment_ffmpeg(
    spec: &RemuxSegmentSpec,
    in_source: Option<JobInput>,
    sink: &mut OutputSink<'_>,
    arena_off: u64,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let keep_idx = (spec.stream_index >= 0).then_some(spec.stream_index);
    let mut input = match AvFormatInput::open_bounded_playback(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        AVIO_BUF_SIZE,
        keep_idx,
        None,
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

    let (cfg, _) = match unsafe { build_track_config_from_stream(fmt, st, spec.track_id) } {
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
        let (ts_shift_st, index_has_neg_ts) = stream_neg_dts_shift(fmt, st);

        if spec.start_ms > 0 && input.is_seekable() {
            let seek_ms = if is_video {
                spec.start_ms
            } else {
                (spec.start_ms - 500).max(0)
            };
            let mut seek_ts = ffi::av_rescale_q(seek_ms, ms_tb, st_tb);
            if index_has_neg_ts && ts_shift_st > 0 {
                seek_ts = seek_ts.saturating_sub(ts_shift_st);
            }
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
            let norm_pts = if raw_pts != nopts {
                raw_pts.saturating_add(ts_shift_st)
            } else {
                nopts
            };
            let norm_dts = if raw_dts != nopts {
                raw_dts.saturating_add(ts_shift_st)
            } else {
                nopts
            };
            let raw_pts_ms = if raw_pts != nopts {
                ffi::av_rescale_q(raw_pts, st_tb, ms_tb)
            } else {
                0
            };
            let norm_dts_ms = if norm_dts != nopts {
                ffi::av_rescale_q(norm_dts, st_tb, ms_tb)
            } else {
                raw_pts_ms
            };
            // When build_index normalized negative elst AVIndexEntry timestamps by
            // +ts_shift_st, segment boundaries align on `norm_dts_ms` regardless of
            // whether `elst.media_time` exceeds 50ms.
            let key_match_ms = if index_has_neg_ts {
                norm_dts_ms
            } else {
                raw_pts_ms
            };
            let is_key = (p.flags & key_flag) != 0;

            let scaled_dts = if norm_dts != nopts {
                ffi::av_rescale_q(norm_dts, st_tb, target_tb)
            } else {
                NOPTS
            };
            let scaled_pts = if norm_pts != nopts {
                ffi::av_rescale_q(norm_pts, st_tb, target_tb)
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
                    if spec.start_ms > 0 && key_match_ms < spec.start_ms - 50 {
                        pkt.unref();
                        continue;
                    }
                    started = true;
                } else if has_end {
                    // Close GOP cleanly at the next keyframe at/past end_ms.
                    if (is_key && key_match_ms >= spec.end_ms - 5)
                        || norm_dts_ms >= spec.end_ms + 2_000
                    {
                        if scaled_dts != NOPTS {
                            next_dts = Some(scaled_dts);
                        }
                        pkt.unref();
                        break;
                    }
                }
            } else {
                if spec.start_ms > 0 && raw_pts_ms < spec.start_ms - 2 {
                    pkt.unref();
                    continue;
                }
                if has_end && raw_pts_ms >= spec.end_ms - 2 {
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
                    sink,
                ) {
                    pkt.unref();
                    return (map_write_err(sink, e, "remux_segment"), None);
                }
            }
            pkt.unref();
        }

        let stats = match writer.finish(sink, next_dts) {
            Ok(s) => s,
            Err(e) => return (map_write_err(sink, e, "remux_segment"), None),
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

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    if let Some(src) = open_local_seekable(&spec.input_url, &spec.input_format, &in_source) {
        if let Some(cached) = get_or_parse_container(src.as_file()) {
            let fast_res = match cached {
                CachedContainer::Mp4(mp4) => {
                    mp4.remux_raw_audio(src.as_file(), spec, &mut sink, arena_off, cancel)
                }
                CachedContainer::Mkv(mkv) => {
                    mkv.remux_raw_audio(src.as_file(), spec, &mut sink, arena_off, cancel)
                }
                CachedContainer::Unsupported => Err(FastRemuxError::Fallback),
            };
            match fast_res {
                Ok(meta) => {
                    return (
                        JobResult::success(meta.packet_count as i64),
                        serde_json::to_value(&meta).ok(),
                    );
                }
                Err(FastRemuxError::Fallback) => {}
                Err(FastRemuxError::Canceled) => return (JobResult::canceled(0), None),
                Err(FastRemuxError::Job(r)) => return (r, None),
                Err(FastRemuxError::Write(e)) => {
                    return (map_write_err(&sink, e, "remux_raw_audio"), None);
                }
            }
        }
    }

    run_remux_raw_audio_ffmpeg(spec, in_source, &mut sink, arena_off, cancel)
}

fn run_remux_raw_audio_ffmpeg(
    spec: &RemuxRawAudioSpec,
    in_source: Option<JobInput>,
    sink: &mut OutputSink<'_>,
    arena_off: u64,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    let keep_idx = (spec.stream_index >= 0).then_some(spec.stream_index);
    let mut input = match AvFormatInput::open_bounded_playback(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        AVIO_RANDOM_SEEK_BUF_SIZE,
        keep_idx,
        Some(ffi::AVMEDIA_TYPE_AUDIO),
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };
    input.hint_access_pattern(true);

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
        let default_dur = if (*par).frame_size > 0 {
            (*par).frame_size as u32
        } else {
            1536
        };
        let mut builder = match GbraV1Builder::new(
            gbra_cid,
            channels,
            sample_rate,
            timescale,
            default_dur,
            &codec_config,
            64 * 1024,
        ) {
            Ok(b) => b,
            Err(e) => {
                return (
                    JobResult::error("invalid_request", true, format!("invalid GBRA codec config: {}", e)),
                    None,
                );
            }
        };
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
                let scaled_dur = if p.duration > 0 {
                    ffi::av_rescale_q(p.duration, st_tb, target_tb).clamp(0, u32::MAX as i64) as u32
                } else {
                    0
                };
                let bytes = std::slice::from_raw_parts(p.data, p.size as usize);
                if let Err(err) = builder.push_packet(scaled_dts, scaled_dur, bytes) {
                    pkt.unref();
                    return match err {
                        GbraPushError::TooManySamples => (
                            JobResult::error("too_many_samples", true, "GBRA segment exceeds sample limit"),
                            None,
                        ),
                        GbraPushError::PacketTooLarge => (
                            JobResult::error("packet_too_large", true, "GBRA packet exceeds 4 MiB cap"),
                            None,
                        ),
                        GbraPushError::SizeOverflow => (
                            JobResult::error("io_error", false, "GBRA payload size overflow"),
                            None,
                        ),
                    };
                }
            }
            pkt.unref();
        }

        if builder.is_empty() {
            return (
                JobResult::error("segment_empty", true, "remux_raw_audio matched zero packets"),
                None,
            );
        }

        let stats = match builder.finish_into(sink, next_dts, None) {
            Ok(s) => s,
            Err(e) => return (map_write_err(sink, e, "remux_raw_audio"), None),
        };

        let meta = RemuxRawAudioResult {
            bytes_written: stats.bytes_written,
            arena_offset: arena_off,
            packet_count: stats.packet_count,
            base_decode_time: stats.base_decode_time,
            timescale,
            codec_id: gbra_cid,
        };
        (
            JobResult::success(stats.packet_count as i64),
            serde_json::to_value(&meta).ok(),
        )
    }
}

// ---------------------------------------------------------------------------
// Job 5: extract_text_subs
// ---------------------------------------------------------------------------

fn try_run_extract_text_subs_fast_mkv(
    spec: &ExtractTextSubsSpec,
    in_source: &Option<JobInput>,
    output: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> Option<(JobResult, Option<serde_json::Value>)> {
    let src = open_local_seekable(&spec.input_url, &spec.input_format, in_source)?;
    let file = src.as_file();
    let CachedContainer::Mkv(mkv) = get_or_parse_container(file)? else {
        return None;
    };
    let track = if spec.stream_index >= 0 {
        mkv.tracks.iter().find(|t| {
            t.stream_index == spec.stream_index && t.kind == crate::mkv_demux::MkvTrackKind::Subtitle
        })?
    } else {
        mkv.tracks
            .iter()
            .find(|t| t.kind == crate::mkv_demux::MkvTrackKind::Subtitle)?
    };
    if !track.is_text_subtitle
        || matches!(
            track.content_encoding,
            crate::mkv_demux::MkvContentEncoding::Unsupported
        )
    {
        return None;
    }
    let src_is_ass = track.codec_name == "ass";
    let default_fmt = if src_is_ass {
        if track.codec_id.eq_ignore_ascii_case("S_TEXT/SSA") {
            "ssa"
        } else {
            "ass"
        }
    } else if track.codec_name == "webvtt" {
        "vtt"
    } else {
        "srt"
    };
    let out_fmt = match spec.output_format.trim().to_ascii_lowercase().as_str() {
        "vtt" | "webvtt" => "vtt",
        "srt" | "subrip" => "srt",
        "ass" => "ass",
        "ssa" => "ssa",
        "" => default_fmt,
        other => {
            return Some((
                JobResult::error(
                    "invalid_request",
                    false,
                    format!("unsupported text subtitle output format '{}'", other),
                ),
                None,
            ));
        }
    };

    let mut buf = Vec::with_capacity(8192);
    match out_fmt {
        "vtt" => buf.extend_from_slice(b"WEBVTT\n\n"),
        "ass" | "ssa" => {
            let trimmed = trim_trailing_nuls(&track.codec_config);
            if src_is_ass && !trimmed.is_empty() {
                buf.extend_from_slice(trimmed);
                if !buf.ends_with(b"\n") {
                    buf.push(b'\n');
                }
            } else {
                buf.extend_from_slice(DEFAULT_ASS_HEADER);
            }
        }
        _ => {}
    }

    let seek_ms = if spec.start_ms > 0 {
        (spec.start_ms - 5_000).max(0)
    } else {
        0
    };
    let stop_after_cluster_ms = (spec.end_ms > 0).then(|| spec.end_ms.saturating_add(1_000));
    let mut cue_count = 0u32;

    let scan_res = mkv.scan_subtitle_tracks_fast(
        file,
        &[track.stream_index],
        seek_ms,
        stop_after_cluster_ms,
        cancel,
        |pkt| {
            let start_ms = pkt.pts_ms;
            let dur_ms = if pkt.duration_ms > 0 {
                pkt.duration_ms
            } else {
                DEFAULT_CUE_DURATION_MS
            };
            let end_ms = start_ms.saturating_add(dur_ms);

            if spec.end_ms > 0 && start_ms >= spec.end_ms {
                return Ok(crate::mkv_demux::ScanControl::Stop);
            }
            if spec.start_ms > 0 && end_ms <= spec.start_ms {
                return Ok(crate::mkv_demux::ScanControl::Continue);
            }

            let text_cow = String::from_utf8_lossy(trim_trailing_nuls(pkt.data));
            let cleaned = text_cow.trim_matches(|c| c == '\r' || c == '\n');
            if !cleaned.is_empty() {
                let rendered = match out_fmt {
                    "ass" | "ssa" => {
                        format_ass_dialogue_line(cleaned, start_ms, end_ms, src_is_ass)
                    }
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
                                format_vtt_timestamp(start_ms),
                                format_vtt_timestamp(end_ms),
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
                                format_srt_timestamp(start_ms),
                                format_srt_timestamp(end_ms),
                                body
                            )
                        }
                    }
                };
                if !rendered.is_empty() {
                    if buf.len().saturating_add(rendered.len()) > MAX_SUBTITLE_OUTPUT_BYTES {
                        return Ok(crate::mkv_demux::ScanControl::Stop);
                    }
                    buf.extend_from_slice(rendered.as_bytes());
                    cue_count = cue_count.saturating_add(1);
                }
            }
            Ok(crate::mkv_demux::ScanControl::Continue)
        },
    );

    match scan_res {
        Ok(()) => {}
        Err(FastRemuxError::Canceled) => return Some((JobResult::canceled(0), None)),
        Err(FastRemuxError::Job(j)) => return Some((j, None)),
        Err(_) => return None,
    }

    if cancel.is_canceled_or_shutdown() {
        return Some((JobResult::canceled(0), None));
    }

    let mut sink = OutputSink::Job(output);
    if let Err(e) = sink.write_all(&buf).and_then(|()| sink.flush()) {
        return Some((map_write_err(&sink, e, "extract_text_subs"), None));
    }

    let meta = ExtractTextSubsResult {
        bytes_written: buf.len() as u64,
        format: out_fmt.to_string(),
        cue_count,
    };
    Some((
        JobResult::success(cue_count as i64),
        serde_json::to_value(&meta).ok(),
    ))
}

pub fn run_extract_text_subs(
    spec: &ExtractTextSubsSpec,
    in_source: Option<JobInput>,
    output: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    if let Some(fast) = try_run_extract_text_subs_fast_mkv(spec, &in_source, output, cancel) {
        return fast;
    }

    let keep_idx = (spec.stream_index >= 0).then_some(spec.stream_index);
    let mut input = match AvFormatInput::open_bounded_playback(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        AVIO_RANDOM_SEEK_BUF_SIZE,
        keep_idx,
        Some(ffi::AVMEDIA_TYPE_SUBTITLE),
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };
    input.hint_access_pattern(true);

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
                buf.extend_from_slice(DEFAULT_ASS_HEADER);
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
            let payload = unwrap_mov_text_payload(codec_id, raw);
            let text_cow = String::from_utf8_lossy(trim_trailing_nuls(payload));
            let cleaned = text_cow.trim_matches(|c| c == '\r' || c == '\n');
            if !cleaned.is_empty() {
                let rendered = match out_fmt {
                    "ass" | "ssa" => {
                        format_ass_dialogue_line(cleaned, start_ms, end_ms, src_is_ass)
                    }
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
                                format_vtt_timestamp(start_ms),
                                format_vtt_timestamp(end_ms),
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
                                format_srt_timestamp(start_ms),
                                format_srt_timestamp(end_ms),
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

fn try_run_extract_pgs_window_fast_mkv(
    spec: &ExtractPgsWindowSpec,
    in_source: &Option<JobInput>,
    sink: &mut OutputSink<'_>,
    arena_off: u64,
    cancel: &Arc<CancelState>,
) -> Option<(JobResult, Option<serde_json::Value>)> {
    let src = open_local_seekable(&spec.input_url, &spec.input_format, in_source)?;
    let file = src.as_file();
    let CachedContainer::Mkv(mkv) = get_or_parse_container(file)? else {
        return None;
    };
    let track = if spec.stream_index >= 0 {
        mkv.tracks.iter().find(|t| {
            t.stream_index == spec.stream_index && t.kind == crate::mkv_demux::MkvTrackKind::Subtitle
        })?
    } else {
        mkv.tracks.iter().find(|t| {
            t.kind == crate::mkv_demux::MkvTrackKind::Subtitle && t.codec_name == "pgs"
        })?
    };
    if track.codec_name != "pgs"
        || matches!(
            track.content_encoding,
            crate::mkv_demux::MkvContentEncoding::Unsupported
        )
    {
        return None;
    }

    let lower_ms = if spec.start_ms > 0 {
        (spec.start_ms - PGS_WINDOW_LOOKBACK_MS).max(0)
    } else {
        0
    };
    let stop_after_cluster_ms = (spec.end_ms > 0).then(|| spec.end_ms.saturating_add(1_000));
    let mut sup_buf = Vec::with_capacity(64 * 1024);
    let mut packet_count = 0u32;

    let scan_res = mkv.scan_subtitle_tracks_fast(
        file,
        &[track.stream_index],
        lower_ms,
        stop_after_cluster_ms,
        cancel,
        |pkt| {
            if spec.end_ms > 0 && pkt.pts_ms > spec.end_ms {
                return Ok(crate::mkv_demux::ScanControl::Stop);
            }
            if pkt.pts_ms < lower_ms || pkt.data.is_empty() {
                return Ok(crate::mkv_demux::ScanControl::Continue);
            }
            let prev_len = sup_buf.len();
            if prev_len.saturating_add(pkt.data.len()).saturating_add(32) > MAX_SUBTITLE_OUTPUT_BYTES
            {
                return Ok(crate::mkv_demux::ScanControl::Stop);
            }
            let pts_90k = ((pkt.pts_ms.max(0) as u64).saturating_mul(90)) as u32;
            append_pgs_sup_segments(&mut sup_buf, pkt.data, pts_90k, pts_90k);
            if sup_buf.len() > prev_len {
                packet_count = packet_count.saturating_add(1);
            }
            Ok(crate::mkv_demux::ScanControl::Continue)
        },
    );

    match scan_res {
        Ok(()) => {}
        Err(FastRemuxError::Canceled) => return Some((JobResult::canceled(0), None)),
        Err(FastRemuxError::Job(j)) => return Some((j, None)),
        Err(_) => return None,
    }

    if cancel.is_canceled_or_shutdown() {
        return Some((JobResult::canceled(0), None));
    }

    if let Err(e) = sink.write_all(&sup_buf).and_then(|()| sink.flush()) {
        return Some((map_write_err(sink, e, "extract_pgs_window"), None));
    }

    let meta = ExtractPgsWindowResult {
        bytes_written: sup_buf.len() as u64,
        arena_offset: arena_off,
        packet_count,
    };
    Some((
        JobResult::success(packet_count as i64),
        serde_json::to_value(&meta).ok(),
    ))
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

    if let Some(fast) = try_run_extract_pgs_window_fast_mkv(
        spec,
        &in_source,
        &mut sink,
        arena_off,
        cancel,
    ) {
        return fast;
    }

    let keep_idx = (spec.stream_index >= 0).then_some(spec.stream_index);
    let mut input = match AvFormatInput::open_bounded_playback(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        AVIO_RANDOM_SEEK_BUF_SIZE,
        keep_idx,
        Some(ffi::AVMEDIA_TYPE_SUBTITLE),
        cancel,
    ) {
        Ok(v) => v,
        Err(job_res) => return (job_res, None),
    };
    input.hint_access_pattern(true);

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
    use std::io::{Read, Seek, SeekFrom};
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

    fn pick_ffmpeg_cmaf_video_encoder_args(bframes: bool) -> Option<Vec<&'static str>> {
        let out = Command::new("ffmpeg")
            .args(["-hide_banner", "-encoders"])
            .output()
            .ok()?;
        if !out.status.success() {
            return None;
        }
        let encoders = String::from_utf8_lossy(&out.stdout);
        if encoders.contains(" libx264 ") {
            let mut args = vec![
                "-c:v", "libx264", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
                "-pix_fmt", "yuv420p",
            ];
            if bframes {
                args.extend_from_slice(&["-bf", "2"]);
            }
            return Some(args);
        }
        if encoders.contains(" libsvtav1 ") {
            return Some(vec![
                "-c:v", "libsvtav1", "-preset", "12", "-g", "48", "-pix_fmt", "yuv420p",
            ]);
        }
        if encoders.contains(" libopenh264 ") {
            return Some(vec![
                "-c:v", "libopenh264", "-g", "48", "-pix_fmt", "yuv420p",
            ]);
        }
        None
    }

    #[test]
    fn end_to_end_remux_jobs_on_ffmpeg_synthetic_mkv_and_mp4() {
        let Some(vcodec_args) = pick_ffmpeg_cmaf_video_encoder_args(false) else {
            return;
        };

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
            ])
            .args(&vcodec_args)
            .args([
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

    #[test]
    fn output_sink_write_vectored_copies_all_slices_into_slab() {
        let slab_tmp = temp_test_path("slab", "bin");
        let slab_f = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&slab_tmp)
            .unwrap();
        slab_f.set_len(4096).unwrap();
        let mapping = goby_helper_wire::SlabMapping::from_file(&slab_f, 4096).unwrap();
        let _ = std::fs::remove_file(&slab_tmp);

        let writer = mapping.writer(0, 128).unwrap();
        let mut jo = JobOutput::Slab(writer);
        let mut sink = OutputSink::Job(&mut jo);
        let bufs = [
            IoSlice::new(b"moof-"),
            IoSlice::new(b""),
            IoSlice::new(b"mdat-hdr-"),
            IoSlice::new(b"payload"),
        ];
        let written = sink.write_vectored(&bufs).unwrap();
        assert_eq!(written, b"moof-mdat-hdr-payload".len());
        let (off, len, overflowed) = jo.slab_result().unwrap();
        assert_eq!(off, 0);
        assert_eq!(len, written);
        assert!(!overflowed);
        let slice = mapping.slice(0, len).unwrap();
        assert_eq!(slice.as_slice(), b"moof-mdat-hdr-payload");
    }

    #[test]
    fn pure_rust_vs_ffmpeg_parity_on_generated_mp4_and_mkv() {
        let Some(vcodec_args) = pick_ffmpeg_cmaf_video_encoder_args(true) else {
            return;
        };

        let cancel = Arc::new(CancelState::new());

        for ext in ["mp4", "mkv"] {
            let media_path = temp_test_path(&format!("parity-{}", ext), ext);
            let mut cmd = Command::new("ffmpeg");
            cmd.args([
                "-y",
                "-f", "lavfi", "-i", "testsrc=duration=6:size=320x240:rate=24",
                "-f", "lavfi", "-i", "sine=frequency=440:duration=6:sample_rate=48000",
                "-f", "lavfi", "-i", "sine=frequency=880:duration=6:sample_rate=48000",
                "-map", "0:v:0",
                "-map", "1:a:0",
                "-map", "2:a:0",
            ]);
            cmd.args(&vcodec_args);
            cmd.args([
                "-c:a:0", "aac", "-b:a:0", "128k",
                "-c:a:1", "ac3", "-b:a:1", "192k",
            ]);
            if ext == "mp4" {
                cmd.args(["-movflags", "+faststart"]);
            }
            let status = cmd
                .arg(&media_path)
                .output()
                .expect("run ffmpeg parity fixture generator");
            if !status.status.success() {
                let _ = std::fs::remove_file(&media_path);
                panic!(
                    "ffmpeg parity fixture ({}) failed: {}",
                    ext,
                    String::from_utf8_lossy(&status.stderr)
                );
            }

            let url = media_path.to_string_lossy().into_owned();

            // Verify container parsed into the pure-Rust cache (not Unsupported).
            let f = File::open(&media_path).unwrap();
            let cached = get_or_parse_container(&f).expect("cached container");
            match ext {
                "mp4" => assert!(matches!(cached, CachedContainer::Mp4(_))),
                "mkv" => assert!(matches!(cached, CachedContainer::Mkv(_))),
                _ => unreachable!(),
            }

            // 1. build_index parity
            let idx_spec = BuildIndexSpec {
                job_id: format!("parity-idx-{}", ext),
                input_url: url.clone(),
                grid_ms: 2_000,
                ..Default::default()
            };
            let (pure_r, pure_v) = run_build_index(&idx_spec, None, None, &cancel);
            let (ff_r, ff_v) = run_build_index_ffmpeg(&idx_spec, None, None, &cancel);
            assert!(pure_r.ok && ff_r.ok, "build_index failed for {}", ext);
            let pure_idx: BuildIndexResult = serde_json::from_value(pure_v.unwrap()).unwrap();
            let ff_idx: BuildIndexResult = serde_json::from_value(ff_v.unwrap()).unwrap();

            assert_eq!(pure_idx.container, ff_idx.container);
            assert_eq!(pure_idx.video_stream_index, ff_idx.video_stream_index);
            assert_eq!(pure_idx.audio_tracks.len(), ff_idx.audio_tracks.len());
            assert_eq!(pure_idx.keyframes.len(), ff_idx.keyframes.len());
            assert_eq!(pure_idx.segments.len(), ff_idx.segments.len());

            let pvt = pure_idx.video_track.as_ref().unwrap();
            let fvt = ff_idx.video_track.as_ref().unwrap();
            assert_eq!(pvt.codec, fvt.codec);
            assert_eq!(pvt.width, fvt.width);
            assert_eq!(pvt.height, fvt.height);
            assert_eq!(pvt.timescale, fvt.timescale);
            for (pk, fk) in pure_idx.keyframes.iter().zip(ff_idx.keyframes.iter()) {
                assert!(
                    (pk.time_ms - fk.time_ms).abs() <= 2,
                    "{} keyframe time mismatch: pure={} ff={}",
                    ext,
                    pk.time_ms,
                    fk.time_ms
                );
            }

            // 2. remux_init parity (video)
            let run_init = |use_ff: bool| -> (RemuxInitResult, Vec<u8>) {
                let p = temp_test_path("parity-init", "mp4");
                let f = OpenOptions::new()
                    .read(true)
                    .write(true)
                    .create(true)
                    .truncate(true)
                    .open(&p)
                    .unwrap();
                let mut r = f.try_clone().unwrap();
                let _ = std::fs::remove_file(&p);
                let mut out = JobOutput::File(f);
                let spec = RemuxInitSpec {
                    job_id: "init".to_string(),
                    input_url: url.clone(),
                    stream_index: pure_idx.video_stream_index,
                    track_id: 1,
                    ..Default::default()
                };
                let (res, val) = if use_ff {
                    run_remux_init_ffmpeg(&spec, None, &mut out, &cancel)
                } else {
                    run_remux_init(&spec, None, &mut out, &cancel)
                };
                assert!(res.ok, "remux_init failed (ff={}): {:?}", use_ff, res);
                r.seek(SeekFrom::Start(0)).unwrap();
                let mut bytes = Vec::new();
                r.read_to_end(&mut bytes).unwrap();
                (serde_json::from_value(val.unwrap()).unwrap(), bytes)
            };
            let (pi_meta, pi_bytes) = run_init(false);
            let (fi_meta, fi_bytes) = run_init(true);
            assert_eq!(pi_meta.timescale, fi_meta.timescale);
            assert_eq!(pi_meta.codec, fi_meta.codec);
            assert!(find_box(&pi_bytes, b"moov").is_some());
            assert!(find_box(&fi_bytes, b"moov").is_some());

            // 3. remux_segment parity (video seg 1 to exercise seeking!)
            let seg = &pure_idx.segments[1];
            let run_seg = |use_ff: bool| -> (RemuxSegmentResult, Vec<u8>) {
                let p = temp_test_path("parity-seg", "bin");
                let f = OpenOptions::new()
                    .read(true)
                    .write(true)
                    .create(true)
                    .truncate(true)
                    .open(&p)
                    .unwrap();
                let mut r = f.try_clone().unwrap();
                let _ = std::fs::remove_file(&p);
                let spec = RemuxSegmentSpec {
                    job_id: "seg".to_string(),
                    input_url: url.clone(),
                    stream_index: pure_idx.video_stream_index,
                    track_id: 1,
                    start_ms: seg.start_ms,
                    end_ms: seg.end_ms,
                    sequence_number: 2,
                    ..Default::default()
                };
                let (res, val) = if use_ff {
                    let mut sink = OutputSink::Arena { file: f, offset: 0 };
                    run_remux_segment_ffmpeg(&spec, None, &mut sink, 0, &cancel)
                } else {
                    run_remux_segment(&spec, None, None, Some(f), &cancel)
                };
                assert!(res.ok, "remux_segment failed (ff={}): {:?}", use_ff, res);
                let meta: RemuxSegmentResult = serde_json::from_value(val.unwrap()).unwrap();
                r.seek(SeekFrom::Start(0)).unwrap();
                let mut bytes = vec![0u8; meta.bytes_written as usize];
                r.read_exact(&mut bytes).unwrap();
                (meta, bytes)
            };
            let (ps_meta, ps_bytes) = run_seg(false);
            let (fs_meta, fs_bytes) = run_seg(true);
            assert_eq!(ps_meta.sample_count, fs_meta.sample_count, "{} video sample_count", ext);
            assert_eq!(ps_meta.timescale, fs_meta.timescale, "{} video timescale", ext);
            assert!(find_box(&ps_bytes, b"moof").is_some());
            assert!(find_box(&fs_bytes, b"moof").is_some());

            // 4. remux_raw_audio parity (AC-3 GBRA v1 byte-for-byte!)
            let ac3_stream = pure_idx
                .audio_tracks
                .iter()
                .find(|a| a.codec == "ac3")
                .expect("ac3 track")
                .stream_index;
            let run_gbra = |use_ff: bool| -> (RemuxRawAudioResult, Vec<u8>) {
                let p = temp_test_path("parity-gbra", "bin");
                let f = OpenOptions::new()
                    .read(true)
                    .write(true)
                    .create(true)
                    .truncate(true)
                    .open(&p)
                    .unwrap();
                let mut r = f.try_clone().unwrap();
                let _ = std::fs::remove_file(&p);
                let spec = RemuxRawAudioSpec {
                    job_id: "gbra".to_string(),
                    input_url: url.clone(),
                    stream_index: ac3_stream,
                    start_ms: seg.start_ms,
                    end_ms: seg.end_ms,
                    ..Default::default()
                };
                let (res, val) = if use_ff {
                    let mut sink = OutputSink::Arena { file: f, offset: 0 };
                    run_remux_raw_audio_ffmpeg(&spec, None, &mut sink, 0, &cancel)
                } else {
                    run_remux_raw_audio(&spec, None, None, Some(f), &cancel)
                };
                assert!(res.ok, "remux_raw_audio failed (ff={}): {:?}", use_ff, res);
                let meta: RemuxRawAudioResult = serde_json::from_value(val.unwrap()).unwrap();
                r.seek(SeekFrom::Start(0)).unwrap();
                let mut bytes = vec![0u8; meta.bytes_written as usize];
                r.read_exact(&mut bytes).unwrap();
                (meta, bytes)
            };
            let (pg_meta, pg_bytes) = run_gbra(false);
            let (fg_meta, fg_bytes) = run_gbra(true);
            assert_eq!(pg_meta.codec_id, fg_meta.codec_id);
            assert_eq!(pg_meta.packet_count, fg_meta.packet_count, "{} AC-3 packet_count", ext);
            assert_eq!(pg_bytes.len(), fg_bytes.len(), "{} GBRA v1 length", ext);
            assert_eq!(&pg_bytes[..16], &fg_bytes[..16], "{} GBRA v1 header prefix", ext);
            assert_eq!(&pg_bytes[24..], &fg_bytes[24..], "{} GBRA v1 packet table & payloads", ext);
            let pg_base_pts = i64::from_be_bytes(pg_bytes[16..24].try_into().unwrap());
            let fg_base_pts = i64::from_be_bytes(fg_bytes[16..24].try_into().unwrap());
            if ext == "mkv" {
                // Pure-Rust applies exact nanosecond CodecDelay in audio sample ticks,
                // whereas FFmpeg's matroskadec quantizes CodecDelay to 1ms TimestampScale.
                let max_mkv_quant_ticks = (pg_meta.timescale / 1000).max(1) as i64;
                assert!(
                    (pg_base_pts - fg_base_pts).abs() <= max_mkv_quant_ticks,
                    "mkv GBRA base_pts diff {} exceeds 1ms TimestampScale ({} vs {})",
                    (pg_base_pts - fg_base_pts).abs(),
                    pg_base_pts,
                    fg_base_pts
                );
            } else {
                assert_eq!(pg_base_pts, fg_base_pts, "{} GBRA base_pts must match FFmpeg", ext);
            }

            let _ = std::fs::remove_file(&media_path);
        }
    }

    #[test]
    fn build_index_output_spills_to_arena_when_exceeding_threshold() {
        let mut out = BuildIndexResult {
            container: "mkv".to_string(),
            duration_ms: 14_400_000,
            origin_ms: 0,
            grid_ms: 4_000,
            video_stream_index: 0,
            video_track: None,
            audio_tracks: Vec::new(),
            subtitle_tracks: Vec::new(),
            keyframes: Vec::new(),
            segments: Vec::new(),
        };
        for i in 0..200i32 {
            out.keyframes.push(IndexKeyframe {
                sample_index: i * 96,
                pts: (i as i64) * 360_000,
                dts: (i as i64) * 360_000,
                time_ms: (i as i64) * 4_000,
                offset: (i as i64) * 1_048_576,
            });
        }

        // 1. Small relative to default 512 KiB threshold -> stays inline even with arena_file.
        let inline_path = temp_test_path("idx-inline-arena", "bin");
        let inline_f = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&inline_path)
            .unwrap();
        let (res_inline, val_inline) = encode_build_index_output(&out, Some(inline_f));
        assert!(res_inline.ok);
        let inline_val = val_inline.expect("inline value");
        assert!(inline_val.get("arena_bytes").is_none());
        let decoded_inline: BuildIndexResult = serde_json::from_value(inline_val).unwrap();
        assert_eq!(decoded_inline.keyframes.len(), 200);
        let _ = std::fs::remove_file(&inline_path);

        // 2. Exceeds threshold -> writes full JSON to arena_file at offset 0 and returns {"arena_bytes": N}.
        let spill_path = temp_test_path("idx-spill-arena", "bin");
        let spill_f = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&spill_path)
            .unwrap();
        let (res_spill, val_spill) =
            encode_build_index_output_with_threshold(&out, Some(spill_f), 1024);
        assert!(res_spill.ok);
        let spill_val = val_spill.expect("arena descriptor value");
        let arena_bytes = spill_val
            .get("arena_bytes")
            .and_then(|v| v.as_u64())
            .expect("arena_bytes field") as usize;
        assert!(arena_bytes > 1024);
        let raw_arena = std::fs::read(&spill_path).unwrap();
        assert_eq!(raw_arena.len(), arena_bytes);
        let decoded_arena: BuildIndexResult = serde_json::from_slice(&raw_arena).unwrap();
        assert_eq!(decoded_arena.container, "mkv");
        assert_eq!(decoded_arena.keyframes.len(), 200);
        let _ = std::fs::remove_file(&spill_path);
    }

    #[test]
    fn output_sink_arena_pwrite_ignores_shared_cursor_at_zero_and_nonzero_offsets() {
        let p = temp_test_path("arena-pwrite", "bin");
        let mut f = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&p)
            .unwrap();
        f.write_all(&vec![0xAAu8; 64]).unwrap();
        let mut cursor_observer = f.try_clone().unwrap();
        assert_eq!(cursor_observer.stream_position().unwrap(), 64);

        // arena_offset == 0 must still pwrite at byte 0 without touching the shared cursor at 64.
        let (mut sink0, off0) = OutputSink::open(None, Some(f.try_clone().unwrap()), 0, "test").unwrap();
        assert_eq!(off0, 0);
        sink0.write_all(b"zero-").unwrap();
        let n = sink0
            .write_vectored(&[IoSlice::new(b"off-"), IoSlice::new(b""), IoSlice::new(b"pwrite")])
            .unwrap();
        assert_eq!(n, 10);
        sink0.flush().unwrap();
        assert_eq!(
            cursor_observer.stream_position().unwrap(),
            64,
            "pwrite must never mutate the shared kernel file offset"
        );

        // Non-zero arena_offset writes at exact offset without seeking.
        let (mut sink32, off32) = OutputSink::open(None, Some(f), 32, "test").unwrap();
        assert_eq!(off32, 32);
        sink32.write_all(b"slot32!").unwrap();
        assert_eq!(cursor_observer.stream_position().unwrap(), 64);

        let raw = std::fs::read(&p).unwrap();
        assert_eq!(raw.len(), 64);
        assert_eq!(&raw[0..15], b"zero-off-pwrite");
        assert!(raw[15..32].iter().all(|&b| b == 0xAA));
        assert_eq!(&raw[32..39], b"slot32!");
        let _ = std::fs::remove_file(&p);
    }

    #[test]
    fn ffmpeg_fallback_remux_handles_large_elst_media_time_above_50ms() {
        // Use a deterministic compliant H.264 MP4 with 2 GOPs of 4 frames @ 1000ms each
        // and elst media_time = 24000 ticks (1000ms >> 50ms threshold), so this test runs
        // reliably on any host libavformat build regardless of CLI libx264 availability.
        let mp4_path = temp_test_path("elst-large", "mp4");
        let mp4_bytes = crate::mp4_demux::tests::build_synthetic_mp4(false, false);
        std::fs::write(&mp4_path, &mp4_bytes).expect("write synthetic elst mp4");

        let cancel = Arc::new(CancelState::new());
        let url = mp4_path.to_string_lossy().into_owned();
        let (idx_res, idx_val) = run_build_index_ffmpeg(
            &BuildIndexSpec {
                job_id: "elst-idx".to_string(),
                input_url: url.clone(),
                grid_ms: 4_000,
                ..Default::default()
            },
            None,
            None,
            &cancel,
        );
        assert!(idx_res.ok, "build_index_ffmpeg failed: {:?}", idx_res);
        let idx: BuildIndexResult = serde_json::from_value(idx_val.unwrap()).unwrap();
        assert!(idx.segments.len() >= 2);

        // Init segment must carry edts/elst with positive media_time.
        let init_p = temp_test_path("elst-init", "mp4");
        let init_f = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&init_p)
            .unwrap();
        let mut init_r = init_f.try_clone().unwrap();
        let _ = std::fs::remove_file(&init_p);
        let mut init_out = JobOutput::File(init_f);
        let (init_res, _) = run_remux_init_ffmpeg(
            &RemuxInitSpec {
                job_id: "elst-init".to_string(),
                input_url: url.clone(),
                stream_index: idx.video_stream_index,
                track_id: 1,
                ..Default::default()
            },
            None,
            &mut init_out,
            &cancel,
        );
        assert!(init_res.ok, "remux_init_ffmpeg failed: {:?}", init_res);
        init_r.seek(SeekFrom::Start(0)).unwrap();
        let mut init_bytes = Vec::new();
        init_r.read_to_end(&mut init_bytes).unwrap();
        let moov = find_box(&init_bytes, b"moov").unwrap();
        let trak = find_box(&moov[8..], b"trak").unwrap();
        let edts = find_box(&trak[8..], b"edts").expect("elst MP4 must emit edts");
        let elst = find_box(&edts[8..], b"elst").expect("edts must emit elst");
        let media_time = i32::from_be_bytes([elst[20], elst[21], elst[22], elst[23]]) as i64;
        assert!(media_time > 0, "expected positive elst media_time, got {}", media_time);

        let run_seg = |seg_idx: usize, seq: u32| -> (RemuxSegmentResult, Vec<u8>) {
            let p = temp_test_path("elst-seg", "bin");
            let f = OpenOptions::new()
                .read(true)
                .write(true)
                .create(true)
                .truncate(true)
                .open(&p)
                .unwrap();
            let mut r = f.try_clone().unwrap();
            let _ = std::fs::remove_file(&p);
            let seg = &idx.segments[seg_idx];
            let mut sink = OutputSink::Arena { file: f, offset: 0 };
            let (res, val) = run_remux_segment_ffmpeg(
                &RemuxSegmentSpec {
                    job_id: format!("elst-seg-{}", seg_idx),
                    input_url: url.clone(),
                    stream_index: idx.video_stream_index,
                    track_id: 1,
                    start_ms: seg.start_ms,
                    end_ms: seg.end_ms,
                    sequence_number: seq,
                    ..Default::default()
                },
                None,
                &mut sink,
                0,
                &cancel,
            );
            assert!(res.ok, "seg {} failed: {:?}", seg_idx, res);
            let meta: RemuxSegmentResult = serde_json::from_value(val.unwrap()).unwrap();
            r.seek(SeekFrom::Start(0)).unwrap();
            let mut bytes = vec![0u8; meta.bytes_written as usize];
            r.read_exact(&mut bytes).unwrap();
            (meta, bytes)
        };

        let (m0, s0) = run_seg(0, 1);
        let (m1, s1) = run_seg(1, 2);
        assert_eq!(m0.base_decode_time, 0);
        assert_eq!(
            m0.base_decode_time + m0.duration_ticks,
            m1.base_decode_time,
            "seg 0 -> seg 1 tfdt must be continuous with zero overlap"
        );
        assert_eq!(m0.sample_count, 4);
        assert_eq!(m1.sample_count, 4);

        // Both segments must keep DTS <= PTS (trun v0) and PTS[0] == 0 after elst.
        let moof0 = find_box(&s0, b"moof").unwrap();
        let trun0 = find_box(&find_box(&moof0[8..], b"traf").unwrap()[8..], b"trun").unwrap();
        assert_eq!(trun0[8], 0, "seg 0 trun must be v0 (DTS <= PTS)");
        let cto0 = u32::from_be_bytes([trun0[32], trun0[33], trun0[34], trun0[35]]) as i64;
        assert_eq!(cto0 - media_time, 0, "seg 0 presentation PTS[0] must equal 0");

        let moof1 = find_box(&s1, b"moof").unwrap();
        let trun1 = find_box(&find_box(&moof1[8..], b"traf").unwrap()[8..], b"trun").unwrap();
        assert_eq!(trun1[8], 0, "seg 1 trun must be v0 (DTS <= PTS)");

        let _ = std::fs::remove_file(&mp4_path);
    }
}
