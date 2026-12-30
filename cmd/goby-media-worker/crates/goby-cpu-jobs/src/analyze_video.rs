use std::collections::VecDeque;
use std::ffi::c_int;
use std::io::Write;
use std::ptr;
use std::sync::{Arc, Condvar, Mutex};
use std::time::Duration;

use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::{AnalyzeVideoOutput, AnalyzeVideoSpec};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, rational, AvCodecCtx, AvFormatInput,
    AvFrame, AvPacket, OpenInput, AVIO_RANDOM_SEEK_BUF_SIZE,
};
use goby_mediaframe::VideoColorInfo;

use crate::analyze_timeline::{
    serialize_sampled_timeline, Audio, Bucket, BUCKETS, MAX_DURATION_MS,
};
use crate::bif::{
    collect_bif_from_decoder_with_reopen, encode_bif_v0_flat, hint_random_access_input,
    normalize_bif_params, quantize_bif_slot, shared_thread_budget, BifCollector, ThumbnailPipeline,
    MAX_PACKETS_PER_SEEK, PARALLEL_BIF_MIN_FRAMES,
};
use crate::demux_cache::{
    get_or_parse_container, read_exact_at, CachedContainer, FastRemuxError, PreadSource,
};
use crate::detect_markers::{
    detect_markers_from_samples, sample_frame_luma, DetectionConfig, FrameLumaSample,
    MAX_SCAN_FRAMES, MAX_SCAN_PACKETS,
};
use crate::http_range::LoopbackRangeSource;
use crate::mkv_demux::{looks_like_ebml, MkvContentEncoding, MkvTrack, MkvTrackKind, ParsedMkv};
use crate::mp4_demux::{looks_like_mp4, Mp4Sample, Mp4Track, Mp4TrackKind, ParsedMp4};
use crate::probe::{
    extract_chapters, is_attached_pic_disposition, normalize_container, ProbeChapterFact,
};
use crate::cstr_to_string;

/// Target audio duration sampled per seek point for the fused primary-audio waveform
/// (16 ms = 1 AAC/AC-3/E-AC-3/Opus/FLAC/MP3 frame, 2 DTS frames, or ~20 TrueHD frames,
/// finishing strictly before the next 24/30 fps video frame to avoid reading P/B frames).
const SEEK_AUDIO_SAMPLE_US: i64 = 16_000;
/// Maximum extra packets read after a keyframe to gather audio samples at that seek point
/// (with `AVDISCARD_NONKEY` on the video stream, these are audio packets only).
const SEEK_AUDIO_MAX_EXTRA_PACKETS: usize = 32;
/// Maximum gap (64 KiB) between a video keyframe and audio sample coalesced into one `pread`.
const FAST_MP4_COALESCE_GAP_BYTES: u64 = 64 * 1024;
/// Maximum total span (4 MiB) for a coalesced MP4 video+audio `pread`.
const FAST_MP4_COALESCE_MAX_SPAN: usize = 4 * 1024 * 1024;
/// Maximum parallel IDR decode/scale/JPEG worker threads fed by the single sequential reader.
const PIPELINE_MAX_DECODE_WORKERS: usize = 6;
/// Wait slice when polling `CancelState` on bounded pipeline queue operations.
const QUEUE_WAIT_SLICE: Duration = Duration::from_millis(50);
/// Intro black-frame seek stride (fits inside `detect_markers`'s 6 s run-merge tolerance).
const INTRO_LUMA_STRIDE_MS: i64 = 4_000;
/// Credits black-frame seek stride (fits inside `detect_markers`'s 6 s run-merge tolerance).
const CREDITS_LUMA_STRIDE_MS: i64 = 5_000;
/// Coalesce seek targets closer than this threshold to avoid redundant back-to-back seeks.
const SEEK_MERGE_TOLERANCE_MS: i64 = 1_500;

fn map_video_codec_name(name: &str) -> Option<ffi::AVCodecID> {
    match name {
        "h264" => Some(ffi::AV_CODEC_ID_H264),
        "hevc" => Some(ffi::AV_CODEC_ID_HEVC),
        "av1" => Some(ffi::AV_CODEC_ID_AV1),
        "vp9" => Some(ffi::AV_CODEC_ID_VP9),
        "vp8" => Some(ffi::AV_CODEC_ID_VP8),
        "mpeg2video" => Some(ffi::AV_CODEC_ID_MPEG2VIDEO),
        _ => None,
    }
}

fn map_audio_codec_name(name: &str) -> Option<ffi::AVCodecID> {
    match name {
        "aac" => Some(ffi::AV_CODEC_ID_AAC),
        "ac3" => Some(ffi::AV_CODEC_ID_AC3),
        "eac3" => Some(ffi::AV_CODEC_ID_EAC3),
        "opus" => Some(ffi::AV_CODEC_ID_OPUS),
        "flac" => Some(ffi::AV_CODEC_ID_FLAC),
        "truehd" => Some(ffi::AV_CODEC_ID_TRUEHD),
        "mlp" => Some(ffi::AV_CODEC_ID_MLP),
        "dts" => Some(ffi::AV_CODEC_ID_DTS),
        "mp3" => Some(ffi::AV_CODEC_ID_MP3),
        "vorbis" => Some(ffi::AV_CODEC_ID_VORBIS),
        _ => None,
    }
}

fn audio_extradata_for_decoder<'a>(codec_name: &str, codec_cfg: &'a [u8], raw_cfg: &'a [u8]) -> &'a [u8] {
    match codec_name {
        "aac" | "opus" | "vorbis" => codec_cfg,
        "flac" => {
            if !raw_cfg.is_empty() {
                raw_cfg
            } else {
                codec_cfg
            }
        }
        _ => &[],
    }
}

fn video_extradata_for_decoder<'a>(codec_name: &str, codec_cfg: &'a [u8]) -> &'a [u8] {
    match codec_name {
        "h264" | "hevc" | "av1" | "mpeg2video" => codec_cfg,
        _ => &[],
    }
}

fn map_color_info(info: Option<VideoColorInfo>) -> (ffi::AVColorSpace, ffi::AVColorRange) {
    let Some(ci) = info else {
        return (ffi::AVCOL_SPC_UNSPECIFIED, ffi::AVCOL_RANGE_UNSPECIFIED);
    };
    let cs = match ci.matrix {
        1 => ffi::AVCOL_SPC_BT709,
        4 => ffi::AVCOL_SPC_FCC,
        5 => ffi::AVCOL_SPC_BT470BG,
        6 => ffi::AVCOL_SPC_SMPTE170M,
        7 => ffi::AVCOL_SPC_SMPTE240M,
        9 => ffi::AVCOL_SPC_BT2020_NCL,
        10 => ffi::AVCOL_SPC_BT2020_CL,
        _ => ffi::AVCOL_SPC_UNSPECIFIED,
    };
    let cr = if ci.full_range {
        ffi::AVCOL_RANGE_JPEG
    } else {
        ffi::AVCOL_RANGE_MPEG
    };
    (cs, cr)
}

fn open_keyframe_video_codec_from_params(
    codec_id: ffi::AVCodecID,
    extradata: &[u8],
    width: i32,
    height: i32,
    threads: c_int,
) -> Result<AvCodecCtx, JobResult> {
    let vdec = unsafe { ffi::avcodec_find_decoder(codec_id) };
    if vdec.is_null() {
        return Err(JobResult::error(
            "unsupported",
            true,
            format!("video decoder not found for codec_id {}", codec_id as i32),
        ));
    }
    let mut vdec_ctx = AvCodecCtx::alloc(vdec)
        .ok_or_else(|| JobResult::error("oom", false, "failed to alloc video decoder context"))?;
    unsafe {
        let ctx = vdec_ctx.as_mut_ptr();
        if !extradata.is_empty() {
            let Some(alloc_len) = extradata
                .len()
                .checked_add(ffi::AV_INPUT_BUFFER_PADDING_SIZE as usize)
            else {
                return Err(JobResult::error("oom", false, "extradata size overflow"));
            };
            let buf = ffi::av_mallocz(alloc_len) as *mut u8;
            if buf.is_null() {
                return Err(JobResult::error("oom", false, "failed to alloc decoder extradata"));
            }
            ptr::copy_nonoverlapping(extradata.as_ptr(), buf, extradata.len());
            (*ctx).extradata = buf;
            (*ctx).extradata_size = extradata.len() as c_int;
        }
        (*ctx).width = width;
        (*ctx).height = height;
        (*ctx).skip_frame = ffi::AVDISCARD_NONKEY;
        (*ctx).skip_loop_filter = ffi::AVDISCARD_ALL;
        (*ctx).flags2 |= ffi::AV_CODEC_FLAG2_FAST as c_int;
        (*ctx).thread_count = threads.max(1);
    }
    let open_err = unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
    if open_err < 0 {
        return Err(JobResult::error(
            "video_dec_open_failed",
            true,
            format!("open video decoder failed: {}", av_err_string(open_err)),
        ));
    }
    Ok(vdec_ctx)
}

fn packet_from_bytes(data: &[u8], ts_ms: i64) -> Result<SendPacket, JobResult> {
    if data.len() > (i32::MAX as usize) {
        return Err(JobResult::error("invalid_packet", true, "keyframe packet too large"));
    }
    let Some(mut pkt) = AvPacket::alloc() else {
        return Err(JobResult::error("oom", false, "failed to allocate AVPacket"));
    };
    let rc = unsafe { ffi::av_new_packet(pkt.as_mut_ptr(), data.len() as c_int) };
    if rc < 0 {
        return Err(JobResult::error("oom", false, "failed to allocate AVPacket payload"));
    }
    unsafe {
        let p = pkt.as_mut_ptr();
        if !data.is_empty() {
            ptr::copy_nonoverlapping(data.as_ptr(), (*p).data, data.len());
        }
        (*p).pts = ts_ms;
        (*p).dts = ts_ms;
        (*p).flags = ffi::AV_PKT_FLAG_KEY as c_int;
    }
    Ok(SendPacket(pkt))
}

/// Opens a fast keyframe-only video decoder configured for thumbnail / luma extraction:
/// discards non-key frames, skips deblocking/SAO loop filters (imperceptible after 6x-12x
/// thumbnail downscaling, ~25-35% faster HEVC/H.264 IDR decode), and enables FAST mode.
fn open_keyframe_video_codec(
    vpar: *const ffi::AVCodecParameters,
    threads: c_int,
) -> Result<AvCodecCtx, JobResult> {
    let vdec_id = unsafe { (*vpar).codec_id };
    let vdec = unsafe { ffi::avcodec_find_decoder(vdec_id) };
    if vdec.is_null() {
        return Err(JobResult::error(
            "unsupported",
            true,
            format!("video decoder not found for codec_id {}", vdec_id as i32),
        ));
    }

    let mut vdec_ctx = AvCodecCtx::alloc(vdec)
        .ok_or_else(|| JobResult::error("oom", false, "failed to alloc video decoder context"))?;
    let par_err = unsafe { ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), vpar) };
    if par_err < 0 {
        return Err(JobResult::error(
            "video_dec_init_failed",
            true,
            format!("parameters_to_context failed: {}", av_err_string(par_err)),
        ));
    }
    unsafe {
        let ctx = vdec_ctx.as_mut_ptr();
        (*ctx).skip_frame = ffi::AVDISCARD_NONKEY;
        (*ctx).skip_loop_filter = ffi::AVDISCARD_ALL;
        (*ctx).flags2 |= ffi::AV_CODEC_FLAG2_FAST as c_int;
        (*ctx).thread_count = threads.max(1);
    }

    let open_err = unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
    if open_err < 0 {
        return Err(JobResult::error(
            "video_dec_open_failed",
            true,
            format!("open video decoder failed: {}", av_err_string(open_err)),
        ));
    }
    Ok(vdec_ctx)
}

/// Reports whether container headers from `avformat_open_input` already provide
/// all stream metadata needed by `KeyframeVideoDecoder` without running
/// `avformat_find_stream_info` (saving up to 5 MiB of initial cluster/mdat reads
/// on Matroska and MP4 containers, especially Blu-ray MKVs with PGS tracks).
unsafe fn has_sufficient_av_headers(
    fmt_ptr: *mut ffi::AVFormatContext,
    sample_primary_audio: bool,
) -> bool {
    if fmt_ptr.is_null() || (*fmt_ptr).iformat.is_null() || (*fmt_ptr).streams.is_null() {
        return false;
    }
    let raw_fmt = cstr_to_string((*(*fmt_ptr).iformat).name);
    let container = normalize_container(&raw_fmt);
    if !matches!(container.as_str(), "mkv" | "webm" | "mp4") {
        return false;
    }
    let nb_streams = (*fmt_ptr).nb_streams;
    let vidx = ffi::av_find_best_stream(
        fmt_ptr,
        ffi::AVMEDIA_TYPE_VIDEO,
        -1,
        -1,
        ptr::null_mut(),
        0,
    );
    if vidx < 0 || (vidx as u32) >= nb_streams {
        return false;
    }
    let vst = *(*fmt_ptr).streams.add(vidx as usize);
    if vst.is_null() || (*vst).codecpar.is_null() || is_attached_pic_disposition((*vst).disposition) {
        return false;
    }
    let vpar = (*vst).codecpar;
    if (*vpar).codec_id == ffi::AV_CODEC_ID_NONE
        || (*vpar).width <= 0
        || (*vpar).height <= 0
        || (*vst).time_base.num <= 0
        || (*vst).time_base.den <= 0
    {
        return false;
    }
    // H.264 / HEVC in MKV / MP4 require avcC / hvcC extradata to decode isolated IDRs.
    if matches!((*vpar).codec_id, ffi::AV_CODEC_ID_H264 | ffi::AV_CODEC_ID_HEVC)
        && ((*vpar).extradata.is_null() || (*vpar).extradata_size <= 0)
    {
        return false;
    }
    if sample_primary_audio {
        let aidx = ffi::av_find_best_stream(
            fmt_ptr,
            ffi::AVMEDIA_TYPE_AUDIO,
            -1,
            vidx,
            ptr::null_mut(),
            0,
        );
        if aidx >= 0 && (aidx as u32) < nb_streams {
            let ast = *(*fmt_ptr).streams.add(aidx as usize);
            if ast.is_null()
                || (*ast).codecpar.is_null()
                || (*(*ast).codecpar).codec_id == ffi::AV_CODEC_ID_NONE
                || (*ast).time_base.num <= 0
                || (*ast).time_base.den <= 0
            {
                return false;
            }
        }
    }
    true
}

/// Reports whether the demuxer natively marks container-level keyframes without
/// relying on a post-demux codec parser (`mov`/`mp4`/`matroska`/`webm`/`avi`/`asf`/`flv`).
/// Broadcast formats like `mpegts` resolve `AV_PKT_FLAG_KEY` only after packet
/// parsing, so setting `AVDISCARD_NONKEY` at the demuxer layer would drop video frames.
unsafe fn supports_demuxer_discard_nonkey(fmt_ptr: *const ffi::AVFormatContext) -> bool {
    if fmt_ptr.is_null() || (*fmt_ptr).iformat.is_null() || (*(*fmt_ptr).iformat).name.is_null() {
        return false;
    }
    let fmt_name = std::ffi::CStr::from_ptr((*(*fmt_ptr).iformat).name)
        .to_string_lossy()
        .to_ascii_lowercase();
    fmt_name.split(',').any(|tok| {
        matches!(
            tok.trim(),
            "matroska" | "webm" | "mov" | "mp4" | "m4a" | "3gp" | "avi" | "asf" | "flv"
        )
    })
}

/// Discards non-AV streams (subtitles, attachments, data, cover art) and bounds
/// probesize/max_analyze_duration before falling back to `avformat_find_stream_info`.
unsafe fn bound_av_stream_info_probe(fmt_ptr: *mut ffi::AVFormatContext) {
    if fmt_ptr.is_null() {
        return;
    }
    if !(*fmt_ptr).streams.is_null() {
        let nb = (*fmt_ptr).nb_streams as usize;
        for i in 0..nb {
            let st = *(*fmt_ptr).streams.add(i);
            if st.is_null() || (*st).codecpar.is_null() {
                continue;
            }
            let discard = match (*(*st).codecpar).codec_type {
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
    const ANALYZE_PROBE_MAX_BYTES: i64 = 2 * 1024 * 1024;
    const ANALYZE_PROBE_MAX_US: i64 = 2_000_000;
    if (*fmt_ptr).probesize <= 0 || (*fmt_ptr).probesize > ANALYZE_PROBE_MAX_BYTES {
        (*fmt_ptr).probesize = ANALYZE_PROBE_MAX_BYTES;
    }
    if (*fmt_ptr).max_analyze_duration <= 0
        || (*fmt_ptr).max_analyze_duration > ANALYZE_PROBE_MAX_US
    {
        (*fmt_ptr).max_analyze_duration = ANALYZE_PROBE_MAX_US;
    }
}

/// Shared keyframe-only video demuxer + decoder (`AVDISCARD_NONKEY`) used by
/// `build_bif`, `detect_markers`, and single-pass `analyze_video` so container
/// open, stream selection, seek-stride decoding, optional primary-audio waveform
/// sampling, and window scanning live in exactly one place.
pub(crate) struct KeyframeVideoDecoder {
    ifmt: AvFormatInput,
    supports_container_idx: bool,
    vidx: c_int,
    in_vstream: *mut ffi::AVStream,
    vtb: ffi::AVRational,
    dec_threads: c_int,
    vdec_ctx: Option<AvCodecCtx>,
    pkt: AvPacket,
    frame: AvFrame,
    aidx: Option<c_int>,
    audio: Option<Audio>,
    audio_frame: Option<AvFrame>,
    timeline_duration_us: i64,
    start_us: i64,
    duration_ms: i64,
    chapters: Vec<ProbeChapterFact>,
}

impl KeyframeVideoDecoder {
    pub(crate) fn open(
        input: OpenInput<'_>,
        seekable_threads: c_int,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        Self::open_with_audio(input, seekable_threads, false, 0, cancel)
    }

    pub(crate) fn open_with_audio(
        input: OpenInput<'_>,
        seekable_threads: c_int,
        sample_primary_audio: bool,
        timeline_duration_hint_ms: i64,
        cancel: &Arc<CancelState>,
    ) -> Result<Self, JobResult> {
        let mut ifmt = AvFormatInput::open_headers_with_avio_buf_size(
            input,
            AVIO_RANDOM_SEEK_BUF_SIZE,
            cancel,
        )?;
        let fmt_ptr = ifmt.as_mut_ptr();
        if !unsafe { has_sufficient_av_headers(fmt_ptr, sample_primary_audio) } {
            unsafe {
                bound_av_stream_info_probe(fmt_ptr);
            }
            ifmt.find_stream_info()?;
        }

        let vidx = unsafe {
            ffi::av_find_best_stream(
                fmt_ptr,
                ffi::AVMEDIA_TYPE_VIDEO,
                -1,
                -1,
                ptr::null_mut(),
                0,
            )
        };
        let nb_streams = unsafe { (*fmt_ptr).nb_streams };
        if vidx < 0 || (vidx as u32) >= nb_streams {
            return Err(JobResult::error(
                "invalid_stream",
                true,
                "no video stream found for keyframe analysis",
            ));
        }

        // Optionally open the single best/default audio stream for seek-sampled waveform extraction.
        let mut aidx: Option<c_int> = None;
        let mut audio: Option<Audio> = None;
        let mut audio_frame: Option<AvFrame> = None;
        if sample_primary_audio {
            let best_a = unsafe {
                ffi::av_find_best_stream(
                    fmt_ptr,
                    ffi::AVMEDIA_TYPE_AUDIO,
                    -1,
                    vidx,
                    ptr::null_mut(),
                    0,
                )
            };
            if best_a >= 0 && (best_a as u32) < nb_streams {
                let astream = unsafe { &**(*fmt_ptr).streams.add(best_a as usize) };
                if astream.time_base.num > 0 && astream.time_base.den > 0 {
                    if let (Some(a), Some(af)) = (Audio::open_for_stream(astream), AvFrame::alloc())
                    {
                        aidx = Some(best_a);
                        audio = Some(a);
                        audio_frame = Some(af);
                    }
                }
            }
        }

        // Discard all unused streams and drop non-key video frames at the demuxer
        // layer on seekable containers with native keyframe flags (preventing
        // MP4/MOV/MKV from reading P/B video payloads before reaching audio).
        let is_seekable = ifmt.is_seekable();
        let supports_container_idx = unsafe { supports_demuxer_discard_nonkey(fmt_ptr) };
        let can_discard_nonkey = is_seekable && supports_container_idx;
        for i in 0..nb_streams {
            let idx = i as c_int;
            let st = unsafe { *(*fmt_ptr).streams.add(i as usize) };
            if st.is_null() {
                continue;
            }
            if idx == vidx {
                if can_discard_nonkey {
                    unsafe {
                        (*st).discard = ffi::AVDISCARD_NONKEY;
                    }
                }
            } else if Some(idx) != aidx {
                unsafe {
                    (*st).discard = ffi::AVDISCARD_ALL;
                }
            }
        }

        let in_vstream = unsafe { *(*fmt_ptr).streams.add(vidx as usize) };
        let vtb = unsafe { (*in_vstream).time_base };
        let dec_threads = if is_seekable {
            seekable_threads.max(1)
        } else {
            2
        };

        let Some(pkt) = AvPacket::alloc() else {
            return Err(JobResult::error("oom", false, "failed to allocate AVPacket"));
        };
        let Some(frame) = AvFrame::alloc() else {
            return Err(JobResult::error("oom", false, "failed to allocate AVFrame"));
        };

        let nopts = av_nopts();
        let start_us = unsafe {
            let st = (*fmt_ptr).start_time;
            if st != nopts {
                st
            } else {
                0
            }
        };
        let duration_ms = unsafe {
            let fmt_dur = (*fmt_ptr).duration;
            if fmt_dur > 0 && fmt_dur != nopts {
                fmt_dur / 1000
            } else {
                let st_dur = (*in_vstream).duration;
                if st_dur > 0 && st_dur != nopts && vtb.den > 0 {
                    ffi::av_rescale_q(st_dur, vtb, rational(1, 1000))
                } else {
                    0
                }
            }
        };
        let chapters = unsafe { extract_chapters(fmt_ptr) };
        let eff_tl_ms = if timeline_duration_hint_ms > 0 {
            timeline_duration_hint_ms
        } else {
            duration_ms
        };
        if !(1..=MAX_DURATION_MS).contains(&eff_tl_ms) {
            if let Some(old_aidx) = aidx {
                let ast = unsafe { *(*fmt_ptr).streams.add(old_aidx as usize) };
                if !ast.is_null() {
                    unsafe {
                        (*ast).discard = ffi::AVDISCARD_ALL;
                    }
                }
            }
            aidx = None;
            audio = None;
            audio_frame = None;
        }
        let timeline_duration_us = eff_tl_ms.max(0).saturating_mul(1000);

        Ok(Self {
            ifmt,
            supports_container_idx,
            vidx,
            in_vstream,
            vtb,
            dec_threads,
            vdec_ctx: None,
            pkt,
            frame,
            aidx,
            audio,
            audio_frame,
            timeline_duration_us,
            start_us,
            duration_ms,
            chapters,
        })
    }

    fn ensure_vdec_ctx(&mut self) -> Result<*mut ffi::AVCodecContext, JobResult> {
        if self.vdec_ctx.is_none() {
            let vpar = unsafe { (*self.in_vstream).codecpar };
            self.vdec_ctx = Some(open_keyframe_video_codec(vpar, self.dec_threads)?);
        }
        Ok(self.vdec_ctx.as_mut().unwrap().as_mut_ptr())
    }

    pub(crate) fn take_audio_buckets(&mut self) -> Option<(usize, Vec<Bucket>)> {
        let aidx = self.aidx? as usize;
        let audio = self.audio.take()?;
        let mut aframe = self.audio_frame.take()?;
        let buckets = audio.into_buckets(&mut aframe, self.start_us, self.timeline_duration_us)?;
        Some((aidx, buckets))
    }

    pub(crate) fn is_seekable(&self) -> bool {
        self.ifmt.is_seekable()
    }

    pub(crate) fn hint_access_pattern(&self, random: bool) {
        self.ifmt.hint_access_pattern(random);
    }

    pub(crate) fn duration_ms(&self) -> i64 {
        self.duration_ms
    }

    pub(crate) fn in_vstream(&self) -> *const ffi::AVStream {
        self.in_vstream
    }

    pub(crate) fn take_chapters(&mut self) -> Vec<ProbeChapterFact> {
        std::mem::take(&mut self.chapters)
    }

    fn video_color_defaults(&self) -> (ffi::AVColorSpace, ffi::AVColorRange) {
        unsafe {
            let par = &*(*self.in_vstream).codecpar;
            (par.color_space, par.color_range)
        }
    }

    fn supports_container_index(&self) -> bool {
        self.supports_container_idx
    }

    /// Reports whether the video stream has a usable container keyframe index
    /// (e.g. MKV Cues or MP4 stss) covering at least half of `duration_ms`.
    /// Truncated / Cues-less MKV files typically contain 0-2 stub entries from
    /// header probing and should fall back to a single sequential streaming pass.
    fn has_usable_video_index(&self, duration_ms: i64) -> bool {
        if !self.ifmt.is_seekable() || self.vtb.den <= 0 || !self.supports_container_index() {
            return false;
        }
        let count = unsafe { ffi::avformat_index_get_entries_count(self.in_vstream) };
        if count <= 0 {
            return false;
        }
        if duration_ms < 10_000 {
            return true;
        }
        if count < 2 || (duration_ms >= 60_000 && count < 4) {
            return false;
        }
        let last = unsafe { ffi::avformat_index_get_entry(self.in_vstream, count - 1) };
        if last.is_null() {
            return false;
        }
        let nopts = av_nopts();
        let last_ts = unsafe { (*last).timestamp };
        if last_ts == nopts {
            return false;
        }
        let last_us = unsafe { ffi::av_rescale_q(last_ts, self.vtb, rational(1, 1_000_000)) };
        let last_ms = last_us.saturating_sub(self.start_us) / 1000;
        last_ms >= duration_ms / 2
    }

    /// Triggers lazy container index loading (FFmpeg's `matroska` demuxer defers
    /// parsing MKV `Cues` until the first `av_seek_frame`) and returns
    /// `(has_usable_index, sought_to_start)`.
    fn prime_and_check_video_index(&mut self, duration_ms: i64) -> (bool, bool) {
        if !self.ifmt.is_seekable() {
            return (false, false);
        }
        if self.has_usable_video_index(duration_ms) {
            return (true, false);
        }
        let fmt_ptr = self.ifmt.as_mut_ptr();
        unsafe {
            let _ = ffi::av_seek_frame(
                fmt_ptr,
                -1,
                self.start_us,
                ffi::AVSEEK_FLAG_BACKWARD as c_int,
            );
        }
        if let Some(ref mut audio) = self.audio {
            audio.flush_on_seek();
        }
        (self.has_usable_video_index(duration_ms), true)
    }

    /// Snaps synthetic grid targets onto the container's actual video keyframe
    /// index (`AVIndexEntry`), deduplicates targets resolving to the same keyframe,
    /// and clears redundant `want_bif` flags when two keyframes quantize into the
    /// same BIF slot (avoiding wasted reads, decodes, and JPEG encodes).
    fn snap_and_dedup_targets(&self, targets: &[SeekTarget], interval_ms: i64) -> Vec<PlannedTarget> {
        if targets.is_empty() || self.vtb.den <= 0 {
            return targets
                .iter()
                .map(|t| PlannedTarget {
                    ts_ms: t.ts_ms,
                    snapped_ms: None,
                    seek_vts: None,
                    index_id: None,
                    index_pos: None,
                    want_bif: t.want_bif,
                    want_luma: t.want_luma,
                })
                .collect();
        }
        let us_tb = rational(1, 1_000_000);
        let snapped: Vec<PlannedTarget> = targets
            .iter()
            .map(|t| {
                let target_us = self.start_us.saturating_add(t.ts_ms.saturating_mul(1000));
                let target_vts = unsafe { ffi::av_rescale_q(target_us, us_tb, self.vtb) };
                let idx = unsafe {
                    ffi::av_index_search_timestamp(
                        self.in_vstream,
                        target_vts,
                        ffi::AVSEEK_FLAG_BACKWARD as c_int,
                    )
                };
                if idx >= 0 {
                    let entry = unsafe { ffi::avformat_index_get_entry(self.in_vstream, idx) };
                    if !entry.is_null() {
                        let (ets, epos) = unsafe { ((*entry).timestamp, (*entry).pos) };
                        let snapped_ms = if ets != av_nopts() {
                            let eus = unsafe { ffi::av_rescale_q(ets, self.vtb, us_tb) };
                            Some((eus.saturating_sub(self.start_us) / 1000).max(0))
                        } else {
                            None
                        };
                        return PlannedTarget {
                            ts_ms: t.ts_ms,
                            snapped_ms,
                            seek_vts: Some(ets),
                            index_id: Some(idx),
                            index_pos: (epos >= 0).then_some(epos),
                            want_bif: t.want_bif,
                            want_luma: t.want_luma,
                        };
                    }
                }
                PlannedTarget {
                    ts_ms: t.ts_ms,
                    snapped_ms: None,
                    seek_vts: None,
                    index_id: None,
                    index_pos: None,
                    want_bif: t.want_bif,
                    want_luma: t.want_luma,
                }
            })
            .collect();
        dedup_snapped_targets(snapped, interval_ms)
    }

    fn pkt_ts_ms(&self, pkt: *const ffi::AVPacket, fallback_ms: i64) -> i64 {
        let nopts = av_nopts();
        let raw_ts = unsafe {
            let p = &*pkt;
            if p.pts != nopts {
                p.pts
            } else if p.dts != nopts {
                p.dts
            } else {
                nopts
            }
        };
        if raw_ts != nopts && self.vtb.den > 0 {
            let pkt_us = unsafe { ffi::av_rescale_q(raw_ts, self.vtb, rational(1, 1_000_000)) };
            (pkt_us.saturating_sub(self.start_us) / 1000).max(0)
        } else {
            fallback_ms
        }
    }

    /// Seeks monotonically to `target`, samples a short snippet of the primary audio
    /// stream inline, and returns the raw compressed keyframe `AVPacket` (zero-copy)
    /// for parallel decoding by worker threads without decoding video on the I/O thread.
    fn read_keyframe_for_pipeline(
        &mut self,
        target: PlannedTarget,
        do_seek: bool,
        last_key_pos: &mut Option<i64>,
        cancel: &CancelState,
    ) -> Result<Option<(i64, SendPacket)>, JobResult> {
        let fmt_ptr = self.ifmt.as_mut_ptr();
        let need_video = target.want_bif || target.want_luma;
        let need_audio = self.aidx.is_some() && self.audio.as_ref().is_some_and(|a| !a.is_invalid());
        if !need_video && !need_audio {
            return Ok(None);
        }

        // On tail audio-only targets (e.g. >2h past the 720-frame BIF cap), discard
        // the video stream temporarily so demuxers never read 300-600 KiB video IDRs
        // just to collect a single 2-6 KiB audio frame.
        let prev_vdiscard = unsafe { (*self.in_vstream).discard };
        if !need_video {
            unsafe {
                (*self.in_vstream).discard = ffi::AVDISCARD_ALL;
            }
        }

        if do_seek {
            unsafe {
                if !need_video {
                    if let Some(aidx) = self.aidx {
                        let astream = *(*fmt_ptr).streams.add(aidx as usize);
                        let atb = (*astream).time_base;
                        if atb.num > 0 && atb.den > 0 {
                            let target_us = self.start_us.saturating_add(target.ts_ms.saturating_mul(1000));
                            let target_ats = ffi::av_rescale_q(target_us, rational(1, 1_000_000), atb);
                            let _ = ffi::av_seek_frame(
                                fmt_ptr,
                                aidx,
                                target_ats,
                                ffi::AVSEEK_FLAG_BACKWARD as c_int,
                            );
                        } else {
                            let _ = ffi::av_seek_frame(
                                fmt_ptr,
                                -1,
                                self.start_us.saturating_add(target.ts_ms.saturating_mul(1000)),
                                ffi::AVSEEK_FLAG_BACKWARD as c_int,
                            );
                        }
                    }
                } else if let Some(seek_vts) = target.seek_vts {
                    let _ = ffi::av_seek_frame(
                        fmt_ptr,
                        self.vidx,
                        seek_vts,
                        ffi::AVSEEK_FLAG_BACKWARD as c_int,
                    );
                } else {
                    let _ = ffi::av_seek_frame(
                        fmt_ptr,
                        -1,
                        self.start_us + target.ts_ms * 1000,
                        ffi::AVSEEK_FLAG_BACKWARD as c_int,
                    );
                }
            }
            if let Some(ref mut audio) = self.audio {
                audio.flush_on_seek();
            }
        }

        let mut audio_us_measured: i64 = 0;
        let mut key_out: Option<(i64, SendPacket)> = None;

        if need_video {
            let mut packets_seen = 0usize;
            while packets_seen < MAX_PACKETS_PER_SEEK {
                if cancel.is_canceled_or_shutdown() {
                    return Err(JobResult::canceled(0));
                }
                self.pkt.unref();
                let rc = unsafe { ffi::av_read_frame(fmt_ptr, self.pkt.as_mut_ptr()) };
                if rc < 0 {
                    break;
                }
                packets_seen += 1;
                let sidx = unsafe { (*self.pkt.as_ptr()).stream_index };
                if Some(sidx) == self.aidx {
                    if let (Some(ref mut audio), Some(ref mut aframe)) =
                        (&mut self.audio, &mut self.audio_frame)
                    {
                        if !audio.is_invalid() && audio_us_measured < SEEK_AUDIO_SAMPLE_US {
                            audio_us_measured += audio.send_packet(
                                self.pkt.as_ptr(),
                                aframe,
                                self.start_us,
                                self.timeline_duration_us,
                            );
                        }
                    }
                    continue;
                }
                if sidx != self.vidx {
                    continue;
                }
                let (is_key, pos) = unsafe {
                    let p = &*self.pkt.as_ptr();
                    ((p.flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0, p.pos)
                };
                if !is_key {
                    continue;
                }
                if pos >= 0 && Some(pos) == *last_key_pos {
                    self.pkt.unref();
                    return Ok(None);
                }
                if pos >= 0 {
                    *last_key_pos = Some(pos);
                }
                let pkt_ts = self.pkt_ts_ms(self.pkt.as_ptr(), target.ts_ms);
                let Some(mut moved) = AvPacket::alloc() else {
                    return Err(JobResult::error("oom", false, "failed to allocate AVPacket"));
                };
                unsafe {
                    ffi::av_packet_move_ref(moved.as_mut_ptr(), self.pkt.as_mut_ptr());
                }
                key_out = Some((pkt_ts, SendPacket(moved)));
                break;
            }
        }

        // Gather a minimal single-frame primary-audio snippet at this seek point.
        if (key_out.is_some() || !need_video)
            && need_audio
            && audio_us_measured < SEEK_AUDIO_SAMPLE_US
            && self.audio.as_ref().is_some_and(|a| !a.is_invalid())
        {
            for _ in 0..SEEK_AUDIO_MAX_EXTRA_PACKETS {
                if cancel.is_canceled_or_shutdown() {
                    if !need_video {
                        unsafe {
                            (*self.in_vstream).discard = prev_vdiscard;
                        }
                    }
                    return Err(JobResult::canceled(0));
                }
                self.pkt.unref();
                let rc = unsafe { ffi::av_read_frame(fmt_ptr, self.pkt.as_mut_ptr()) };
                if rc < 0 {
                    break;
                }
                let sidx = unsafe { (*self.pkt.as_ptr()).stream_index };
                if Some(sidx) == self.aidx {
                    if let (Some(ref mut audio), Some(ref mut aframe)) =
                        (&mut self.audio, &mut self.audio_frame)
                    {
                        audio_us_measured += audio.send_packet(
                            self.pkt.as_ptr(),
                            aframe,
                            self.start_us,
                            self.timeline_duration_us,
                        );
                        if audio.is_invalid() || audio_us_measured >= SEEK_AUDIO_SAMPLE_US {
                            break;
                        }
                    }
                }
            }
            self.pkt.unref();
        }

        if !need_video {
            unsafe {
                (*self.in_vstream).discard = prev_vdiscard;
            }
        }

        Ok(key_out)
    }

    /// Single-pass sequential streaming fallback for seekable files lacking a usable
    /// keyframe index (e.g. Cues-less or truncated MKV). Never invokes `av_seek_frame`,
    /// samples primary audio only near target intervals, and dispatches matched keyframes
    /// zero-copy into the parallel decode pipeline.
    fn stream_keyframes_for_pipeline<F>(
        &mut self,
        targets: &[SeekTarget],
        cancel: &CancelState,
        mut on_keyframe: F,
    ) -> Result<(), JobResult>
    where
        F: FnMut(usize, i64, bool, bool, SendPacket) -> Result<(), JobResult>,
    {
        if targets.is_empty() {
            return Ok(());
        }
        let fmt_ptr = self.ifmt.as_mut_ptr();
        let nopts = av_nopts();
        let us_tb = rational(1, 1_000_000);
        let atb = self
            .aidx
            .map(|idx| unsafe { (**(*fmt_ptr).streams.add(idx as usize)).time_base });

        let mut next_target = 0usize;
        let mut seq = 0usize;
        let mut audio_next_idx = 0usize;
        let mut audio_window_measured: i64 = SEEK_AUDIO_SAMPLE_US;

        loop {
            let audio_done = self.aidx.is_none()
                || self.audio.as_ref().is_none_or(|a| a.is_invalid())
                || (audio_next_idx >= targets.len() && audio_window_measured >= SEEK_AUDIO_SAMPLE_US);
            if next_target >= targets.len() && audio_done {
                break;
            }
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(seq as i64));
            }
            self.pkt.unref();
            let rc = unsafe { ffi::av_read_frame(fmt_ptr, self.pkt.as_mut_ptr()) };
            if rc < 0 {
                if rc == av_err_eof() {
                    break;
                }
                return Err(JobResult::error(
                    "scan_failed",
                    true,
                    format!("av_read_frame: {}", av_err_string(rc)),
                ));
            }

            let sidx = unsafe { (*self.pkt.as_ptr()).stream_index };
            if Some(sidx) == self.aidx {
                if let (Some(ref mut audio), Some(ref mut aframe), Some(tb)) =
                    (&mut self.audio, &mut self.audio_frame, atb)
                {
                    if !audio.is_invalid() && tb.den > 0 {
                        let raw_ts = unsafe {
                            let p = &*self.pkt.as_ptr();
                            if p.pts != nopts { p.pts } else { p.dts }
                        };
                        if raw_ts != nopts {
                            let pkt_us = unsafe { ffi::av_rescale_q(raw_ts, tb, us_tb) };
                            let pkt_ms = pkt_us.saturating_sub(self.start_us) / 1000;
                            while audio_next_idx < targets.len()
                                && pkt_ms >= targets[audio_next_idx].ts_ms
                            {
                                audio_window_measured = 0;
                                audio_next_idx += 1;
                            }
                        }
                        if audio_window_measured < SEEK_AUDIO_SAMPLE_US {
                            audio_window_measured += audio.send_packet(
                                self.pkt.as_ptr(),
                                aframe,
                                self.start_us,
                                self.timeline_duration_us,
                            );
                        }
                    }
                }
                continue;
            }
            if sidx != self.vidx || next_target >= targets.len() {
                continue;
            }
            let is_key =
                unsafe { ((*self.pkt.as_ptr()).flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0 };
            if !is_key {
                continue;
            }
            let pkt_ts = self.pkt_ts_ms(self.pkt.as_ptr(), targets[next_target].ts_ms);
            if pkt_ts < targets[next_target].ts_ms && next_target > 0 {
                continue;
            }
            let mut want_bif = false;
            let mut want_luma = false;
            while next_target < targets.len() && targets[next_target].ts_ms <= pkt_ts {
                want_bif |= targets[next_target].want_bif;
                want_luma |= targets[next_target].want_luma;
                next_target += 1;
            }
            if !want_bif && !want_luma {
                continue;
            }
            let Some(mut moved) = AvPacket::alloc() else {
                return Err(JobResult::error("oom", false, "failed to allocate AVPacket"));
            };
            unsafe {
                ffi::av_packet_move_ref(moved.as_mut_ptr(), self.pkt.as_mut_ptr());
            }
            on_keyframe(seq, pkt_ts, want_bif, want_luma, SendPacket(moved))?;
            seq += 1;
        }
        Ok(())
    }

    pub(crate) fn frame_ts_ms(&self) -> Option<i64> {
        let nopts = av_nopts();
        let raw_pts = unsafe {
            let f = self.frame.as_ptr();
            if (*f).best_effort_timestamp != nopts {
                (*f).best_effort_timestamp
            } else {
                (*f).pts
            }
        };
        if raw_pts != nopts && self.vtb.den > 0 {
            let frame_us = unsafe { ffi::av_rescale_q(raw_pts, self.vtb, rational(1, 1_000_000)) };
            Some((frame_us.saturating_sub(self.start_us) / 1000).max(0))
        } else {
            None
        }
    }

    /// Seeks backward to `target_ms` (when `do_seek` is true) and decodes the
    /// next keyframe into `self.frame`. Returns `Ok(true)` if a keyframe was
    /// decoded, `Ok(false)` at EOF, or `Err(canceled)` on cancellation.
    pub(crate) fn seek_and_decode_next(
        &mut self,
        target_ms: i64,
        do_seek: bool,
        cancel: &CancelState,
    ) -> Result<bool, JobResult> {
        let vdec_ptr = self.ensure_vdec_ctx()?;
        let fmt_ptr = self.ifmt.as_mut_ptr();
        if do_seek {
            unsafe {
                let _ = ffi::av_seek_frame(
                    fmt_ptr,
                    -1,
                    self.start_us + target_ms * 1000,
                    ffi::AVSEEK_FLAG_BACKWARD as c_int,
                );
                ffi::avcodec_flush_buffers(vdec_ptr);
            }
            if let Some(ref mut audio) = self.audio {
                audio.flush_on_seek();
            }
        }

        let mut packets_seen = 0usize;
        let mut sent_any = false;
        let mut decoded_video = false;
        let mut audio_us_measured: i64 = 0;

        while packets_seen < MAX_PACKETS_PER_SEEK {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(0));
            }
            self.pkt.unref();
            let rc = unsafe { ffi::av_read_frame(fmt_ptr, self.pkt.as_mut_ptr()) };
            if rc < 0 {
                break;
            }
            packets_seen += 1;
            let sidx = unsafe { (*self.pkt.as_ptr()).stream_index };
            if Some(sidx) == self.aidx {
                if let (Some(ref mut audio), Some(ref mut aframe)) =
                    (&mut self.audio, &mut self.audio_frame)
                {
                    if !audio.is_invalid() && audio_us_measured < SEEK_AUDIO_SAMPLE_US {
                        audio_us_measured += audio.send_packet(
                            self.pkt.as_ptr(),
                            aframe,
                            self.start_us,
                            self.timeline_duration_us,
                        );
                    }
                }
                continue;
            }
            if sidx != self.vidx {
                continue;
            }
            let is_key =
                unsafe { ((*self.pkt.as_ptr()).flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0 };

            loop {
                let send_rc = unsafe { ffi::avcodec_send_packet(vdec_ptr, self.pkt.as_ptr()) };
                let resend = send_rc == av_err_eagain();
                if send_rc < 0 && !resend {
                    self.pkt.unref();
                    break;
                }
                if !resend {
                    self.pkt.unref();
                    sent_any = true;
                }

                self.frame.unref();
                let recv_rc =
                    unsafe { ffi::avcodec_receive_frame(vdec_ptr, self.frame.as_mut_ptr()) };
                if recv_rc == 0 {
                    self.pkt.unref();
                    decoded_video = true;
                    break;
                }
                // H.264/HEVC decoders hold an IDR keyframe in the DPB reorder buffer when
                // B-frames exist (returning EAGAIN). Immediately draining releases that single
                // keyframe without reading hundreds of discarded P/B packets off the NAS.
                if recv_rc == av_err_eagain() && is_key && !resend {
                    let _ = unsafe { ffi::avcodec_send_packet(vdec_ptr, ptr::null()) };
                    self.frame.unref();
                    let drain_rc =
                        unsafe { ffi::avcodec_receive_frame(vdec_ptr, self.frame.as_mut_ptr()) };
                    unsafe {
                        ffi::avcodec_flush_buffers(vdec_ptr);
                    }
                    if drain_rc == 0 {
                        self.pkt.unref();
                        decoded_video = true;
                        break;
                    }
                    sent_any = false;
                    break;
                }
                if !resend || recv_rc < 0 {
                    self.pkt.unref();
                    break;
                }
            }
            if decoded_video {
                break;
            }
        }

        if !decoded_video && sent_any {
            let _ = unsafe { ffi::avcodec_send_packet(vdec_ptr, ptr::null()) };
            self.frame.unref();
            let recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ptr, self.frame.as_mut_ptr()) };
            if recv_rc == 0 {
                decoded_video = true;
            }
        }

        // Gather a short audio snippet right around this seek point (already buffered in AVIO).
        if decoded_video
            && self.aidx.is_some()
            && audio_us_measured < SEEK_AUDIO_SAMPLE_US
            && self.audio.as_ref().is_some_and(|a| !a.is_invalid())
        {
            for _ in 0..SEEK_AUDIO_MAX_EXTRA_PACKETS {
                if cancel.is_canceled_or_shutdown() {
                    return Err(JobResult::canceled(0));
                }
                self.pkt.unref();
                let rc = unsafe { ffi::av_read_frame(fmt_ptr, self.pkt.as_mut_ptr()) };
                if rc < 0 {
                    break;
                }
                let sidx = unsafe { (*self.pkt.as_ptr()).stream_index };
                if Some(sidx) == self.aidx {
                    if let (Some(ref mut audio), Some(ref mut aframe)) =
                        (&mut self.audio, &mut self.audio_frame)
                    {
                        audio_us_measured += audio.send_packet(
                            self.pkt.as_ptr(),
                            aframe,
                            self.start_us,
                            self.timeline_duration_us,
                        );
                        if audio.is_invalid() || audio_us_measured >= SEEK_AUDIO_SAMPLE_US {
                            break;
                        }
                    }
                }
            }
            self.pkt.unref();
        }

        Ok(decoded_video)
    }

    pub(crate) fn current_frame_mut(&mut self) -> *mut ffi::AVFrame {
        self.frame.as_mut_ptr()
    }

    pub(crate) fn unref_frame(&mut self) {
        self.frame.unref();
    }

    /// Scans keyframes sequentially within `[win_start_ms, win_end_ms]` (or the
    /// entire stream if `win_end_ms == i64::MAX`), invoking `on_frame(ts_ms, frame, vstream)`
    /// for every decoded keyframe. Returning `Ok(false)` stops scanning early.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn scan_keyframes<F>(
        &mut self,
        win_start_ms: i64,
        win_end_ms: i64,
        require_pkt_key_flag: bool,
        max_frames: usize,
        cancel: &CancelState,
        mut on_frame: F,
    ) -> Result<(), JobResult>
    where
        F: FnMut(Option<i64>, *mut ffi::AVFrame, *const ffi::AVStream) -> Result<bool, JobResult>,
    {
        let vdec_ptr = self.ensure_vdec_ctx()?;
        let fmt_ptr = self.ifmt.as_mut_ptr();
        let nopts = av_nopts();
        let us_tb = rational(1, 1_000_000);

        if win_start_ms > 0 && self.ifmt.is_seekable() {
            unsafe {
                let seek_us = self
                    .start_us
                    .saturating_add(win_start_ms.saturating_mul(1000));
                let _ = ffi::av_seek_frame(
                    fmt_ptr,
                    -1,
                    seek_us,
                    ffi::AVSEEK_FLAG_BACKWARD as c_int,
                );
                ffi::avcodec_flush_buffers(vdec_ptr);
            }
        }

        let mut pkts_seen = 0usize;
        let mut decoded_count = 0usize;
        let mut keep_going = true;

        while keep_going && decoded_count < max_frames && pkts_seen < MAX_SCAN_PACKETS {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(decoded_count as i64));
            }
            self.pkt.unref();
            let rc = unsafe { ffi::av_read_frame(fmt_ptr, self.pkt.as_mut_ptr()) };
            if rc < 0 {
                if rc == av_err_eof() {
                    break;
                }
                return Err(JobResult::error(
                    "scan_failed",
                    true,
                    format!("av_read_frame: {}", av_err_string(rc)),
                ));
            }
            pkts_seen += 1;

            let (stream_idx, pkt_flags, raw_ts) = unsafe {
                let p = &*self.pkt.as_ptr();
                let ts = if p.pts != nopts {
                    p.pts
                } else if p.dts != nopts {
                    p.dts
                } else {
                    nopts
                };
                (p.stream_index, p.flags, ts)
            };
            if Some(stream_idx) == self.aidx {
                if let (Some(ref mut audio), Some(ref mut aframe)) =
                    (&mut self.audio, &mut self.audio_frame)
                {
                    if !audio.is_invalid() {
                        audio.send_packet(
                            self.pkt.as_ptr(),
                            aframe,
                            self.start_us,
                            self.timeline_duration_us,
                        );
                    }
                }
                continue;
            }
            if stream_idx != self.vidx {
                continue;
            }
            if require_pkt_key_flag && (pkt_flags & (ffi::AV_PKT_FLAG_KEY as c_int)) == 0 {
                continue;
            }
            if win_end_ms < i64::MAX && raw_ts != nopts && self.vtb.den > 0 {
                let pkt_us = unsafe { ffi::av_rescale_q(raw_ts, self.vtb, us_tb) };
                let pkt_ms = pkt_us.saturating_sub(self.start_us) / 1000;
                if pkt_ms > win_end_ms.saturating_add(2_000) {
                    break;
                }
            }

            loop {
                let send_rc = unsafe { ffi::avcodec_send_packet(vdec_ptr, self.pkt.as_ptr()) };
                let resend = send_rc == av_err_eagain();
                if send_rc < 0 && !resend {
                    self.pkt.unref();
                    break;
                }
                if !resend {
                    self.pkt.unref();
                }

                let mut got_frame = false;
                loop {
                    self.frame.unref();
                    let recv_rc =
                        unsafe { ffi::avcodec_receive_frame(vdec_ptr, self.frame.as_mut_ptr()) };
                    if recv_rc == av_err_eagain() || recv_rc == av_err_eof() || recv_rc < 0 {
                        break;
                    }
                    got_frame = true;
                    decoded_count += 1;
                    let ts_ms = self.frame_ts_ms();
                    let cont = on_frame(ts_ms, self.frame.as_mut_ptr(), self.in_vstream)?;
                    self.frame.unref();
                    if !cont || decoded_count >= max_frames {
                        keep_going = false;
                        break;
                    }
                }
                if !resend || !got_frame || !keep_going {
                    self.pkt.unref();
                    break;
                }
            }
        }
        Ok(())
    }
}

/// Matches Go's `ingest.ClassifyChapterMarkerKind` so `analyze_video` skips
/// redundant intro/credits black-frame scanning when container chapters already
/// define those boundaries.
fn classify_chapter_marker_kind(title: &str) -> &'static str {
    let norm = title.trim().to_lowercase();
    if norm.is_empty() {
        return "";
    }
    match norm.as_str() {
        "intro" | "opening" | "op" | "opening credits" | "opening theme" | "title sequence"
        | "片头" | "片头曲" => return "intro",
        "credits" | "end credits" | "ending" | "ed" | "outro" | "closing" | "closing credits"
        | "ending theme" | "片尾" | "片尾曲" => return "credits",
        _ => {}
    }
    if norm.starts_with("opening ") || norm.starts_with("op ") || norm.contains("opening theme") {
        return "intro";
    }
    if norm.starts_with("ending ") || norm.starts_with("end credits") || norm.contains("closing credits") {
        return "credits";
    }
    ""
}

fn chapters_cover_intro_credits(chapters: &[ProbeChapterFact]) -> (bool, bool) {
    let mut has_intro = false;
    let mut has_credits = false;
    for ch in chapters {
        if ch.end_ms <= ch.start_ms {
            continue;
        }
        match classify_chapter_marker_kind(&ch.title) {
            "intro" => has_intro = true,
            "credits" => has_credits = true,
            _ => {}
        }
    }
    (has_intro, has_credits)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct SeekTarget {
    ts_ms: i64,
    want_bif: bool,
    want_luma: bool,
}

fn build_unified_seek_plan(
    duration_ms: i64,
    want_bif: bool,
    interval_ms: i64,
    max_frames: usize,
    need_intro: bool,
    intro_end_ms: i64,
    need_credits: bool,
    credits_start_ms: i64,
) -> Vec<SeekTarget> {
    if duration_ms <= 0 {
        return Vec::new();
    }
    let mut raw: Vec<SeekTarget> = Vec::new();

    if want_bif {
        let count = ((duration_ms / interval_ms) + 1)
            .max(1)
            .min(max_frames as i64) as usize;
        let mut last_bif_ts = 0i64;
        for i in 0..count {
            let ts = (i as i64).saturating_mul(interval_ms);
            if ts > duration_ms {
                break;
            }
            last_bif_ts = ts;
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: true,
                want_luma: (need_intro && ts <= intro_end_ms + 2_000)
                    || (need_credits && ts >= credits_start_ms.saturating_sub(2_000)),
            });
        }
        // Long movies (> max_frames * interval_ms, e.g. > 2 hours at 10 s BIF stride)
        // hit the BIF frame cap before EOF; add sparse waveform-only targets through
        // duration_ms so the 1024-bucket audio timeline never leaves an unmeasured hole.
        let tail_stride = interval_ms.saturating_mul(2).max(1_000);
        let mut ts = last_bif_ts.saturating_add(tail_stride);
        while ts < duration_ms {
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: false,
                want_luma: false,
            });
            ts = ts.saturating_add(tail_stride);
        }
    }

    if need_intro && intro_end_ms > 0 {
        let max_intro_pts = MAX_SCAN_FRAMES / 2;
        let mut ts = 0i64;
        let mut added = 0usize;
        while ts <= intro_end_ms && added < max_intro_pts {
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: false,
                want_luma: true,
            });
            ts = ts.saturating_add(INTRO_LUMA_STRIDE_MS);
            added += 1;
        }
    }

    if need_credits && credits_start_ms < duration_ms {
        let max_credits_pts = MAX_SCAN_FRAMES / 2;
        let mut ts = credits_start_ms.max(0);
        let mut added = 0usize;
        while ts < duration_ms && added < max_credits_pts {
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: false,
                want_luma: true,
            });
            ts = ts.saturating_add(CREDITS_LUMA_STRIDE_MS);
            added += 1;
        }
    }

    // If neither BIF nor luma markers need seeks, still sample ~170 points for the audio waveform.
    if raw.is_empty() {
        let pts = 170usize.min(((duration_ms / 1_000) as usize).max(1));
        for i in 0..pts {
            let ts = (duration_ms.saturating_mul(i as i64)) / (pts as i64);
            raw.push(SeekTarget {
                ts_ms: ts,
                want_bif: false,
                want_luma: false,
            });
        }
    }

    raw.sort_by_key(|t| (t.ts_ms, !t.want_bif));
    let mut merged: Vec<SeekTarget> = Vec::with_capacity(raw.len());
    for t in raw {
        if let Some(last) = merged.last_mut() {
            if t.ts_ms - last.ts_ms <= SEEK_MERGE_TOLERANCE_MS {
                // Keep exact BIF grid timestamp when coalescing a nearby luma target.
                if t.want_bif && !last.want_bif {
                    last.ts_ms = t.ts_ms;
                }
                last.want_bif |= t.want_bif;
                last.want_luma |= t.want_luma;
                continue;
            }
        }
        merged.push(t);
    }
    merged
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct PlannedTarget {
    ts_ms: i64,
    snapped_ms: Option<i64>,
    seek_vts: Option<i64>,
    index_id: Option<c_int>,
    index_pos: Option<i64>,
    want_bif: bool,
    want_luma: bool,
}

fn dedup_snapped_targets(snapped: Vec<PlannedTarget>, interval_ms: i64) -> Vec<PlannedTarget> {
    let mut out: Vec<PlannedTarget> = Vec::with_capacity(snapped.len());
    let mut last_bif_slot: Option<u32> = None;
    for mut t in snapped {
        if let Some(last) = out.last_mut() {
            let same_idx = t.index_id.is_some() && t.index_id == last.index_id;
            let same_pos = t.index_pos.is_some() && t.index_pos == last.index_pos;
            if same_idx || same_pos {
                last.want_bif |= t.want_bif;
                last.want_luma |= t.want_luma;
                if last.want_bif {
                    if let Some(sm) = last.snapped_ms {
                        let slot = quantize_bif_slot(sm, interval_ms);
                        last_bif_slot = Some(last_bif_slot.map_or(slot, |prev| prev.max(slot)));
                    }
                }
                continue;
            }
        }
        // Pre-deduplicate distinct keyframes that quantize to the same BIF slot so we
        // never read, decode, scale, and JPEG-encode a frame that BifCollector would drop.
        if t.want_bif {
            if let Some(sm) = t.snapped_ms {
                let slot = quantize_bif_slot(sm, interval_ms);
                if last_bif_slot.is_some_and(|prev| slot <= prev) {
                    t.want_bif = false;
                } else {
                    last_bif_slot = Some(slot);
                }
            }
        }
        out.push(t);
    }
    out
}

/// Exclusively owned `AvPacket` moved zero-copy (`av_packet_move_ref`) from the
/// single monotonic I/O reader thread to a parallel keyframe decode worker.
struct SendPacket(AvPacket);
unsafe impl Send for SendPacket {}

/// Exclusively owned `AvCodecCtx` opened before spawning and moved to a single
/// decode worker thread. Independent `AVCodecContext` instances are thread-safe.
struct SendDecoder(AvCodecCtx);
unsafe impl Send for SendDecoder {}

struct KeyframeWorkItem {
    seq: usize,
    ts_ms: i64,
    want_bif: bool,
    want_luma: bool,
    pkt: SendPacket,
}

struct DecodedKeyframeOut {
    seq: usize,
    ts_ms: i64,
    luma: Option<FrameLumaSample>,
    jpeg: Option<Vec<u8>>,
}

struct QueueState<T> {
    buf: VecDeque<T>,
    closed: bool,
}

/// Bounded multi-consumer work queue using only `std::sync` (zero extra crates),
/// providing backpressure on the reader thread and prompt cancellation wakeup.
struct BoundedWorkQueue<T> {
    cap: usize,
    state: Mutex<QueueState<T>>,
    not_empty: Condvar,
    not_full: Condvar,
}

impl<T> BoundedWorkQueue<T> {
    fn new(cap: usize) -> Self {
        let eff = cap.max(1);
        Self {
            cap: eff,
            state: Mutex::new(QueueState {
                buf: VecDeque::with_capacity(eff),
                closed: false,
            }),
            not_empty: Condvar::new(),
            not_full: Condvar::new(),
        }
    }

    fn push(&self, item: T, cancel: &CancelState) -> bool {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        loop {
            if g.closed || cancel.is_canceled_or_shutdown() {
                return false;
            }
            if g.buf.len() < self.cap {
                g.buf.push_back(item);
                self.not_empty.notify_one();
                return true;
            }
            let (next_g, _) = self
                .not_full
                .wait_timeout(g, QUEUE_WAIT_SLICE)
                .unwrap_or_else(|e| e.into_inner());
            g = next_g;
        }
    }

    fn pop(&self, cancel: &CancelState) -> Option<T> {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        loop {
            if cancel.is_canceled_or_shutdown() {
                return None;
            }
            if let Some(item) = g.buf.pop_front() {
                self.not_full.notify_one();
                return Some(item);
            }
            if g.closed {
                return None;
            }
            let (next_g, _) = self
                .not_empty
                .wait_timeout(g, QUEUE_WAIT_SLICE)
                .unwrap_or_else(|e| e.into_inner());
            g = next_g;
        }
    }

    fn close(&self) {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        g.closed = true;
        self.not_empty.notify_all();
        self.not_full.notify_all();
    }
}

fn decode_single_keyframe(
    vdec_ctx: &mut AvCodecCtx,
    pkt: &AvPacket,
    frame: &mut AvFrame,
    vtb: ffi::AVRational,
    start_us: i64,
    fallback_ts_ms: i64,
) -> Option<i64> {
    unsafe {
        ffi::avcodec_flush_buffers(vdec_ctx.as_mut_ptr());
    }
    let send_rc = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), pkt.as_ptr()) };
    if send_rc < 0 {
        return None;
    }
    frame.unref();
    let mut recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), frame.as_mut_ptr()) };
    if recv_rc == av_err_eagain() {
        // H.264/HEVC B-frame DPB holds single IDR frames until drained.
        // Next call flushes at entry before avcodec_send_packet, avoiding double-flush.
        let _ = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), ptr::null()) };
        frame.unref();
        recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), frame.as_mut_ptr()) };
    }
    if recv_rc != 0 {
        return None;
    }
    let nopts = av_nopts();
    let raw_pts = unsafe {
        let f = frame.as_ptr();
        if (*f).best_effort_timestamp != nopts {
            (*f).best_effort_timestamp
        } else {
            (*f).pts
        }
    };
    if raw_pts != nopts && vtb.den > 0 {
        let frame_us = unsafe { ffi::av_rescale_q(raw_pts, vtb, rational(1, 1_000_000)) };
        Some((frame_us.saturating_sub(start_us) / 1000).max(0))
    } else {
        Some(fallback_ts_ms)
    }
}

#[allow(clippy::too_many_arguments)]
fn process_keyframe_work_item(
    item: KeyframeWorkItem,
    vdec_ctx: &mut AvCodecCtx,
    frame: &mut AvFrame,
    thumb: &mut Option<ThumbnailPipeline>,
    color_space: ffi::AVColorSpace,
    color_range: ffi::AVColorRange,
    fallback_sar: Option<ffi::AVRational>,
    width: i32,
    vtb: ffi::AVRational,
    start_us: i64,
) -> Result<Option<DecodedKeyframeOut>, JobResult> {
    let Some(actual_ts_ms) =
        decode_single_keyframe(vdec_ctx, &item.pkt.0, frame, vtb, start_us, item.ts_ms)
    else {
        return Ok(None);
    };
    let frame_ptr = frame.as_mut_ptr();
    if let Some(sar) = fallback_sar {
        unsafe {
            if (*frame_ptr).sample_aspect_ratio.num <= 0
                || (*frame_ptr).sample_aspect_ratio.den <= 0
            {
                (*frame_ptr).sample_aspect_ratio = sar;
            }
        }
    }
    let luma = if item.want_luma {
        unsafe { sample_frame_luma(frame_ptr) }.map(|(mean_luma, dark_ratio)| FrameLumaSample {
            ts_ms: actual_ts_ms,
            mean_luma,
            dark_ratio,
        })
    } else {
        None
    };
    let jpeg = if item.want_bif {
        if thumb.is_none() {
            *thumb = Some(ThumbnailPipeline::init_with_color(
                frame_ptr,
                color_space,
                color_range,
                width,
            )?);
        }
        let mut buf = Vec::with_capacity(8 * 1024);
        if let Some(ref mut pipe) = *thumb {
            if pipe.encode_frame_into(frame_ptr, &mut buf).is_some() {
                Some(buf)
            } else {
                None
            }
        } else {
            None
        }
    } else {
        None
    };
    frame.unref();
    Ok(Some(DecodedKeyframeOut {
        seq: item.seq,
        ts_ms: actual_ts_ms,
        luma,
        jpeg,
    }))
}

/// Executes a decoupled 1-Reader -> N-Decode-Workers keyframe decode, luma, and
/// MJPEG pipeline shared by Pure-Rust MP4/MKV fast paths and the FFmpeg fallback.
#[allow(clippy::too_many_arguments)]
fn run_keyframe_decode_pipeline<FOpen, FRead>(
    work_estimate: usize,
    color_space: ffi::AVColorSpace,
    color_range: ffi::AVColorRange,
    fallback_sar: Option<ffi::AVRational>,
    vtb: ffi::AVRational,
    start_us: i64,
    bif: &mut BifCollector,
    samples: &mut Vec<FrameLumaSample>,
    cancel: &Arc<CancelState>,
    mut open_worker_codec: FOpen,
    run_reader: FRead,
) -> Result<(), JobResult>
where
    FOpen: FnMut() -> Result<AvCodecCtx, JobResult>,
    FRead: FnOnce(&mut dyn FnMut(KeyframeWorkItem) -> Result<bool, JobResult>) -> Result<(), JobResult>,
{
    let width = bif.width();
    let avail = std::thread::available_parallelism()
        .map(|n| n.get())
        .unwrap_or(1);
    let desired_workers = if work_estimate >= PARALLEL_BIF_MIN_FRAMES {
        avail.clamp(2, PIPELINE_MAX_DECODE_WORKERS)
    } else {
        1
    };

    let permit = if desired_workers > 1 {
        shared_thread_budget().acquire_up_to(desired_workers)
    } else {
        shared_thread_budget().acquire_up_to(0)
    };
    let worker_count = permit.count();

    let mut worker_decoders: Vec<SendDecoder> = Vec::with_capacity(worker_count);
    if worker_count >= 2 {
        for _ in 0..worker_count {
            match open_worker_codec() {
                Ok(ctx) => worker_decoders.push(SendDecoder(ctx)),
                Err(_) => {
                    worker_decoders.clear();
                    break;
                }
            }
        }
    }

    // Single-threaded path for tiny clips or under tight thread-budget contention.
    if worker_decoders.len() < 2 {
        drop(permit);
        let mut local_dec = open_worker_codec()?;
        let mut local_frame = AvFrame::alloc()
            .ok_or_else(|| JobResult::error("oom", false, "failed to allocate AVFrame"))?;
        let mut local_thumb: Option<ThumbnailPipeline> = None;
        let mut emit = |item: KeyframeWorkItem| -> Result<bool, JobResult> {
            if cancel.is_canceled_or_shutdown() {
                return Ok(false);
            }
            if let Some(out) = process_keyframe_work_item(
                item,
                &mut local_dec,
                &mut local_frame,
                &mut local_thumb,
                color_space,
                color_range,
                fallback_sar,
                width,
                vtb,
                start_us,
            )? {
                if let Some(s) = out.luma {
                    if samples.len() < MAX_SCAN_FRAMES {
                        samples.push(s);
                    }
                }
                if let Some(ref jpeg) = out.jpeg {
                    bif.push_encoded_frame(out.ts_ms, jpeg);
                }
            }
            Ok(true)
        };
        run_reader(&mut emit)?;
        if cancel.is_canceled_or_shutdown() {
            return Err(JobResult::canceled(bif.len() as i64));
        }
        return Ok(());
    }

    let queue = BoundedWorkQueue::<KeyframeWorkItem>::new(worker_decoders.len() * 3);
    let (reader_res, worker_results) = std::thread::scope(|scope| {
        let mut handles = Vec::with_capacity(worker_decoders.len());
        for send_dec in worker_decoders {
            let q = &queue;
            let cancel_ref = cancel;
            handles.push(scope.spawn(move || -> Result<Vec<DecodedKeyframeOut>, JobResult> {
                let mut send_dec = send_dec;
                let mut frame = AvFrame::alloc()
                    .ok_or_else(|| JobResult::error("oom", false, "failed to allocate AVFrame"))?;
                let mut thumb: Option<ThumbnailPipeline> = None;
                let mut local_out: Vec<DecodedKeyframeOut> = Vec::new();
                while let Some(item) = q.pop(cancel_ref) {
                    if let Some(done) = process_keyframe_work_item(
                        item,
                        &mut send_dec.0,
                        &mut frame,
                        &mut thumb,
                        color_space,
                        color_range,
                        fallback_sar,
                        width,
                        vtb,
                        start_us,
                    )? {
                        local_out.push(done);
                    }
                }
                Ok(local_out)
            }));
        }

        let mut emit = |item: KeyframeWorkItem| -> Result<bool, JobResult> {
            Ok(queue.push(item, cancel))
        };
        let r_res = run_reader(&mut emit);
        queue.close();

        let mut results = Vec::with_capacity(handles.len());
        for handle in handles {
            match handle.join() {
                Ok(res) => results.push(res),
                Err(_) => results.push(Err(JobResult::error(
                    "bif_worker_panicked",
                    false,
                    "parallel keyframe decode worker thread panicked",
                ))),
            }
        }
        (r_res, results)
    });
    drop(permit);

    if cancel.is_canceled_or_shutdown() {
        return Err(JobResult::canceled(bif.len() as i64));
    }
    reader_res?;

    let mut all_out: Vec<DecodedKeyframeOut> = Vec::with_capacity(work_estimate);
    for res in worker_results {
        all_out.extend(res?);
    }
    all_out.sort_unstable_by_key(|o| o.seq);

    for item in all_out {
        if let Some(s) = item.luma {
            if samples.len() < MAX_SCAN_FRAMES {
                samples.push(s);
            }
        }
        if let Some(ref jpeg) = item.jpeg {
            bif.push_encoded_frame(item.ts_ms, jpeg);
        }
    }
    Ok(())
}

fn collect_fused_targets_pipeline(
    dec: &mut KeyframeVideoDecoder,
    targets: &[SeekTarget],
    duration_ms: i64,
    bif: &mut BifCollector,
    samples: &mut Vec<FrameLumaSample>,
    cancel: &Arc<CancelState>,
) -> Result<Option<(usize, Vec<Bucket>)>, JobResult> {
    if targets.is_empty() {
        return Ok(dec.take_audio_buckets());
    }

    let supports_idx = dec.supports_container_index();
    let (has_index, sought_to_start) = if supports_idx {
        dec.prime_and_check_video_index(duration_ms)
    } else {
        (false, false)
    };
    // Seekable binary-search formats without a container keyframe table (e.g. MPEG-TS /
    // Blu-ray M2TS) seek directly by timestamp without snapping onto the 2-entry stub
    // index built by `estimate_timings_from_pts`, avoiding a 50 GB full-file stream.
    let use_seek_pipeline = has_index || (!supports_idx && dec.ifmt.is_seekable());
    // Apply OS page-cache hint matching actual access pattern:
    // RANDOM disables read-ahead waste on seeks; SEQUENTIAL enables kernel
    // read-ahead for single-pass streaming over Cues-less / truncated containers.
    dec.hint_access_pattern(use_seek_pipeline);

    let planned = if has_index {
        dec.snap_and_dedup_targets(targets, bif.interval_ms())
    } else if use_seek_pipeline {
        targets
            .iter()
            .map(|t| PlannedTarget {
                ts_ms: t.ts_ms,
                snapped_ms: None,
                seek_vts: None,
                index_id: None,
                index_pos: None,
                want_bif: t.want_bif,
                want_luma: t.want_luma,
            })
            .collect()
    } else {
        Vec::new()
    };
    let work_estimate = if use_seek_pipeline {
        planned.len()
    } else {
        targets.len()
    };
    let (color_space, color_range) = dec.video_color_defaults();
    let vtb = dec.vtb;
    let start_us = dec.start_us;
    let vpar = unsafe { (*dec.in_vstream).codecpar };

    run_keyframe_decode_pipeline(
        work_estimate,
        color_space,
        color_range,
        None,
        vtb,
        start_us,
        bif,
        samples,
        cancel,
        || open_keyframe_video_codec(vpar, 1),
        |emit| {
            if use_seek_pipeline {
                let mut last_key_pos: Option<i64> = None;
                for (seq, pt) in planned.iter().copied().enumerate() {
                    let do_seek = if seq == 0
                        && sought_to_start
                        && pt.ts_ms == 0
                        && pt.index_id == Some(0)
                    {
                        false
                    } else {
                        seq > 0 || pt.ts_ms > 0 || pt.seek_vts.is_some()
                    };
                    if let Some((pkt_ts, pkt)) =
                        dec.read_keyframe_for_pipeline(pt, do_seek, &mut last_key_pos, cancel)?
                    {
                        if !emit(KeyframeWorkItem {
                            seq,
                            ts_ms: pkt_ts,
                            want_bif: pt.want_bif,
                            want_luma: pt.want_luma,
                            pkt,
                        })? {
                            break;
                        }
                    }
                }
                Ok(())
            } else {
                dec.stream_keyframes_for_pipeline(targets, cancel, |seq, pkt_ts, wb, wl, pkt| {
                    if !emit(KeyframeWorkItem {
                        seq,
                        ts_ms: pkt_ts,
                        want_bif: wb,
                        want_luma: wl,
                        pkt,
                    })? {
                        return Err(JobResult::canceled(seq as i64));
                    }
                    Ok(())
                })
            }
        },
    )?;

    Ok(dec.take_audio_buckets())
}

// ---------------------------------------------------------------------------
// Pure-Rust exact-pread MP4 & MKV fast path (zero AVIO tail over-read, zero
// MKV attachment font reads, zero P/B video reads on audio sampling)
// ---------------------------------------------------------------------------

struct FastRustOutcome {
    duration_ms: i64,
    chapters: Vec<ProbeChapterFact>,
    bif: BifCollector,
    samples: Vec<FrameLumaSample>,
    need_intro: bool,
    need_credits: bool,
    audio_result: Option<(usize, Vec<Bucket>)>,
}

fn select_primary_mp4_audio(mp4: &ParsedMp4) -> Option<&Mp4Track> {
    mp4.tracks
        .iter()
        .filter(|t| t.kind == Mp4TrackKind::Audio && map_audio_codec_name(&t.codec_name).is_some())
        .find(|t| t.is_default)
        .or_else(|| {
            mp4.tracks
                .iter()
                .find(|t| t.kind == Mp4TrackKind::Audio && map_audio_codec_name(&t.codec_name).is_some())
        })
}

fn select_primary_mkv_audio(mkv: &ParsedMkv) -> Option<&MkvTrack> {
    mkv.tracks
        .iter()
        .filter(|t| {
            t.kind == MkvTrackKind::Audio
                && !matches!(t.content_encoding, MkvContentEncoding::Unsupported)
                && map_audio_codec_name(&t.codec_name).is_some()
        })
        .find(|t| t.is_default)
        .or_else(|| {
            mkv.tracks.iter().find(|t| {
                t.kind == MkvTrackKind::Audio
                    && !matches!(t.content_encoding, MkvContentEncoding::Unsupported)
                    && map_audio_codec_name(&t.codec_name).is_some()
            })
        })
}

fn is_truehd_like_codec(codec_name: &str) -> bool {
    matches!(codec_name, "truehd" | "mlp")
}

#[derive(Debug, Clone, Copy)]
struct FastMp4PlanItem {
    target_ms: i64,
    kf_idx: Option<usize>,
    kf_ts_ms: i64,
    want_bif: bool,
    want_luma: bool,
}

fn run_fast_mp4_analysis<S: PreadSource + ?Sized>(
    file: &S,
    mp4: &ParsedMp4,
    spec: &AnalyzeVideoSpec,
    want_bif: bool,
    interval_ms: i64,
    width: i32,
    max_frames: i32,
    cfg: DetectionConfig,
    cancel: &Arc<CancelState>,
) -> Result<Option<FastRustOutcome>, JobResult> {
    // Preserve QuickTime text chapter track detection when markers are requested.
    if mp4.has_qt_chap_track && mp4.chapters.is_empty() && spec.detect_markers {
        return Ok(None);
    }
    let Some(vtrack) = mp4.tracks.iter().find(|t| t.kind == Mp4TrackKind::Video) else {
        return Ok(None);
    };
    let Some(vcodec_id) = map_video_codec_name(&vtrack.codec_name) else {
        return Ok(None);
    };
    if vtrack.width == 0 || vtrack.height == 0 {
        return Ok(None);
    }
    let v_extra = video_extradata_for_decoder(&vtrack.codec_name, &vtrack.codec_config);
    if matches!(vtrack.codec_name.as_str(), "h264" | "hevc") && v_extra.is_empty() {
        return Ok(None);
    }
    let Ok(vtbl) = vtrack.sample_table() else {
        return Ok(None);
    };
    if vtbl.samples.is_empty() || (!vtbl.all_keyframes && vtbl.keyframe_indices.is_empty()) {
        return Ok(None);
    }

    let duration_ms = if spec.duration_ms > 0 {
        spec.duration_ms
    } else {
        mp4.duration_ms
    };
    if duration_ms <= 0 {
        return Ok(None);
    }

    let chapters = mp4.chapters.clone();
    let run_markers = spec.detect_markers && duration_ms >= cfg.min_media_duration_ms;
    let (chap_has_intro, chap_has_credits) = chapters_cover_intro_credits(&chapters);
    let need_intro = run_markers && !chap_has_intro;
    let need_credits = run_markers && !chap_has_credits;

    let intro_end_ms = cfg.intro_max_ms.min((duration_ms * 45) / 100);
    let credits_start_ms = ((duration_ms * 72) / 100)
        .max(duration_ms.saturating_sub(cfg.max_credits_ms + 30_000))
        .max(intro_end_ms);

    let targets = build_unified_seek_plan(
        duration_ms,
        want_bif,
        interval_ms,
        max_frames as usize,
        need_intro,
        intro_end_ms,
        need_credits,
        credits_start_ms,
    );
    if targets.is_empty() {
        return Ok(None);
    }

    // Snap video targets onto exact `stss` keyframes and deduplicate both keyframe
    // indices and colliding BIF slots before issuing a single `pread`.
    let lookup_kf = |target_ms: i64| -> (usize, i64) {
        if vtbl.all_keyframes {
            let pos = vtbl
                .samples
                .partition_point(|s| vtrack.sample_pts_ms(s) <= target_ms);
            let idx = pos.saturating_sub(1).min(vtbl.samples.len() - 1);
            (idx, vtrack.sample_pts_ms(&vtbl.samples[idx]))
        } else {
            let pos = vtbl.keyframe_indices.partition_point(|&k| {
                let idx = k as usize;
                idx < vtbl.samples.len() && vtrack.sample_pts_ms(&vtbl.samples[idx]) <= target_ms
            });
            let kf_slot = pos.saturating_sub(1).min(vtbl.keyframe_indices.len() - 1);
            let idx = (vtbl.keyframe_indices[kf_slot] as usize).min(vtbl.samples.len() - 1);
            (idx, vtrack.sample_pts_ms(&vtbl.samples[idx]))
        }
    };

    let mut planned: Vec<FastMp4PlanItem> = Vec::with_capacity(targets.len());
    let mut last_bif_slot: Option<u32> = None;
    for t in &targets {
        if t.want_bif || t.want_luma {
            let (kf_idx, kf_ts_ms) = lookup_kf(t.ts_ms);
            if let Some(last) = planned.last_mut() {
                if last.kf_idx == Some(kf_idx) {
                    last.want_bif |= t.want_bif;
                    last.want_luma |= t.want_luma;
                    if last.want_bif {
                        let slot = quantize_bif_slot(last.kf_ts_ms, interval_ms);
                        last_bif_slot = Some(last_bif_slot.map_or(slot, |prev| prev.max(slot)));
                    }
                    continue;
                }
            }
            let mut wb = t.want_bif;
            if wb {
                let slot = quantize_bif_slot(kf_ts_ms, interval_ms);
                if last_bif_slot.is_some_and(|prev| slot <= prev) {
                    wb = false;
                } else {
                    last_bif_slot = Some(slot);
                }
            }
            planned.push(FastMp4PlanItem {
                target_ms: t.ts_ms,
                kf_idx: if wb || t.want_luma { Some(kf_idx) } else { None },
                kf_ts_ms,
                want_bif: wb,
                want_luma: t.want_luma,
            });
        } else {
            planned.push(FastMp4PlanItem {
                target_ms: t.ts_ms,
                kf_idx: None,
                kf_ts_ms: t.ts_ms,
                want_bif: false,
                want_luma: false,
            });
        }
    }

    // Open optional primary audio decoder directly via libavcodec (zero AVFormatContext).
    let timeline_duration_us = duration_ms.saturating_mul(1000);
    let mut audio_ctx: Option<(usize, &Mp4Track, &crate::mp4_demux::Mp4SampleTable, Audio, AvPacket, AvFrame)> =
        None;
    if (1..=MAX_DURATION_MS).contains(&duration_ms) {
        if let Some(atrack) = select_primary_mp4_audio(mp4) {
            if let (Some(acodec), Ok(atbl)) =
                (map_audio_codec_name(&atrack.codec_name), atrack.sample_table())
            {
                if !atbl.samples.is_empty() {
                    let a_extra = audio_extradata_for_decoder(
                        &atrack.codec_name,
                        &atrack.codec_config,
                        &atrack.raw_audio_config,
                    );
                    if let (Some(audio), Some(apkt), Some(aframe)) = (
                        Audio::open_from_params(
                            acodec,
                            a_extra,
                            atrack.sample_rate as i32,
                            atrack.channels as i32,
                            rational(1, 1000),
                        ),
                        AvPacket::alloc(),
                        AvFrame::alloc(),
                    ) {
                        audio_ctx = Some((
                            atrack.stream_index as usize,
                            atrack,
                            atbl,
                            audio,
                            apkt,
                            aframe,
                        ));
                    }
                }
            }
        }
    }

    let (color_space, color_range) = map_color_info(vtrack.color_info);
    let fallback_sar = vtrack
        .pixel_aspect
        .map(|[n, d]| rational(n as i32, d as i32));
    let mut bif = BifCollector::new(width, max_frames as usize, interval_ms);
    let mut samples: Vec<FrameLumaSample> =
        Vec::with_capacity(if need_intro || need_credits { 128 } else { 0 });

    let video_work = planned
        .iter()
        .filter(|p| p.want_bif || p.want_luma)
        .count();
    let mut scratch: Vec<u8> = Vec::new();
    let mut audio_scratch: Vec<u8> = Vec::new();

    let pipe_res = run_keyframe_decode_pipeline(
        video_work,
        color_space,
        color_range,
        fallback_sar,
        rational(1, 1000),
        0,
        &mut bif,
        &mut samples,
        cancel,
        || {
            open_keyframe_video_codec_from_params(
                vcodec_id,
                v_extra,
                vtrack.width as i32,
                vtrack.height as i32,
                1,
            )
        },
        |emit| {
            for (seq, item) in planned.iter().copied().enumerate() {
                if cancel.is_canceled_or_shutdown() {
                    return Err(JobResult::canceled(seq as i64));
                }
                let v_sample: Option<&Mp4Sample> = item
                    .kf_idx
                    .and_then(|idx| vtbl.samples.get(idx))
                    .filter(|s| s.size > 0);

                // Resolve minimal contiguous audio sample range near `item.target_ms`.
                let a_range: Option<(usize, usize, u64, u64)> =
                    if let Some((_, atrack, atbl, ref audio, _, _)) = audio_ctx {
                        if !audio.is_invalid() {
                            let pos = atbl
                                .samples
                                .partition_point(|s| atrack.sample_pts_ms(s) < item.target_ms);
                            let start_i = if pos >= atbl.samples.len() {
                                atbl.samples.len() - 1
                            } else {
                                pos
                            };
                            let max_cnt = if is_truehd_like_codec(&atrack.codec_name) {
                                32usize
                            } else {
                                2usize
                            };
                            let first = &atbl.samples[start_i];
                            let a_off = first.offset;
                            let mut a_end_off = a_off.saturating_add(u64::from(first.size));
                            let mut end_i = start_i + 1;
                            while end_i < atbl.samples.len() && (end_i - start_i) < max_cnt {
                                let ns = &atbl.samples[end_i];
                                if ns.offset < a_end_off
                                    || ns.offset.saturating_sub(a_end_off) > 4096
                                {
                                    break;
                                }
                                let cand_end = ns.offset.saturating_add(u64::from(ns.size));
                                if cand_end.saturating_sub(a_off) > 64 * 1024 {
                                    break;
                                }
                                a_end_off = cand_end;
                                end_i += 1;
                            }
                            if a_end_off > a_off {
                                Some((start_i, end_i, a_off, a_end_off))
                            } else {
                                None
                            }
                        } else {
                            None
                        }
                    } else {
                        None
                    };

                // Coalesce video IDR + audio sample(s) into a single `pread` when adjacent.
                let mut coalesced = false;
                if let (Some(vs), Some((a_start_i, a_end_i, a_off, a_end_off))) =
                    (v_sample, a_range)
                {
                    let v_off = vs.offset;
                    let v_end = v_off.saturating_add(u64::from(vs.size));
                    let lo = v_off.min(a_off);
                    let hi = v_end.max(a_end_off);
                    let gap = if v_end <= a_off {
                        a_off - v_end
                    } else if a_end_off <= v_off {
                        v_off - a_end_off
                    } else {
                        0
                    };
                    let span = hi.saturating_sub(lo);
                    if gap <= FAST_MP4_COALESCE_GAP_BYTES
                        && span <= FAST_MP4_COALESCE_MAX_SPAN as u64
                    {
                        scratch.resize(span as usize, 0);
                        if read_exact_at(file, lo, &mut scratch).is_ok() {
                            coalesced = true;
                            if let Some((_, atrack, atbl, ref mut audio, ref mut apkt, ref mut aframe)) =
                                audio_ctx
                            {
                                audio.flush_on_seek();
                                let mut measured_us = 0i64;
                                for s in &atbl.samples[a_start_i..a_end_i] {
                                    let rel = (s.offset - lo) as usize;
                                    let len = s.size as usize;
                                    if rel + len <= scratch.len() {
                                        measured_us += audio.send_bytes(
                                            atrack.sample_pts_ms(s),
                                            &scratch[rel..rel + len],
                                            apkt,
                                            aframe,
                                            0,
                                            timeline_duration_us,
                                        );
                                        if audio.is_invalid() || measured_us >= SEEK_AUDIO_SAMPLE_US
                                        {
                                            break;
                                        }
                                    }
                                }
                            }
                            let v_rel = (v_off - lo) as usize;
                            let v_len = vs.size as usize;
                            let pkt = packet_from_bytes(&scratch[v_rel..v_rel + v_len], item.kf_ts_ms)?;
                            if !emit(KeyframeWorkItem {
                                seq,
                                ts_ms: item.kf_ts_ms,
                                want_bif: item.want_bif,
                                want_luma: item.want_luma,
                                pkt,
                            })? {
                                break;
                            }
                        }
                    }
                }

                if !coalesced {
                    if let Some(vs) = v_sample {
                        let v_len = vs.size as usize;
                        scratch.resize(v_len, 0);
                        if read_exact_at(file, vs.offset, &mut scratch).is_ok() {
                            let pkt = packet_from_bytes(&scratch[..v_len], item.kf_ts_ms)?;
                            if !emit(KeyframeWorkItem {
                                seq,
                                ts_ms: item.kf_ts_ms,
                                want_bif: item.want_bif,
                                want_luma: item.want_luma,
                                pkt,
                            })? {
                                break;
                            }
                        }
                    }
                    if let (
                        Some((a_start_i, a_end_i, a_off, a_end_off)),
                        Some((_, atrack, atbl, ref mut audio, ref mut apkt, ref mut aframe)),
                    ) = (a_range, audio_ctx.as_mut())
                    {
                        let span = (a_end_off - a_off) as usize;
                        audio_scratch.resize(span, 0);
                        if read_exact_at(file, a_off, &mut audio_scratch).is_ok() {
                            audio.flush_on_seek();
                            let mut measured_us = 0i64;
                            for s in &atbl.samples[a_start_i..a_end_i] {
                                let rel = (s.offset - a_off) as usize;
                                let len = s.size as usize;
                                if rel + len <= audio_scratch.len() {
                                    measured_us += audio.send_bytes(
                                        atrack.sample_pts_ms(s),
                                        &audio_scratch[rel..rel + len],
                                        apkt,
                                        aframe,
                                        0,
                                        timeline_duration_us,
                                    );
                                    if audio.is_invalid() || measured_us >= SEEK_AUDIO_SAMPLE_US {
                                        break;
                                    }
                                }
                            }
                        }
                    }
                }
            }
            Ok(())
        },
    );

    if let Err(res) = pipe_res {
        if cancel.is_canceled_or_shutdown() {
            return Err(res);
        }
        return Ok(None);
    }
    if want_bif && bif.len() == 0 && video_work > 0 {
        return Ok(None);
    }

    let audio_result = audio_ctx.and_then(|(sidx, _, _, audio, _, mut aframe)| {
        audio
            .into_buckets(&mut aframe, 0, timeline_duration_us)
            .map(|b| (sidx, b))
    });

    Ok(Some(FastRustOutcome {
        duration_ms,
        chapters,
        bif,
        samples,
        need_intro,
        need_credits,
        audio_result,
    }))
}

#[derive(Debug, Clone, Copy)]
struct FastMkvPlanItem {
    cluster_offset: u64,
    cue_ms: i64,
    want_bif: bool,
    want_luma: bool,
}

fn run_fast_mkv_analysis<S: PreadSource + ?Sized>(
    file: &S,
    mkv: &ParsedMkv,
    spec: &AnalyzeVideoSpec,
    want_bif: bool,
    interval_ms: i64,
    width: i32,
    max_frames: i32,
    cfg: DetectionConfig,
    cancel: &Arc<CancelState>,
) -> Result<Option<FastRustOutcome>, JobResult> {
    let Some(vtrack) = mkv.tracks.iter().find(|t| t.kind == MkvTrackKind::Video) else {
        return Ok(None);
    };
    if matches!(vtrack.content_encoding, MkvContentEncoding::Unsupported)
        || vtrack.width == 0
        || vtrack.height == 0
    {
        return Ok(None);
    }
    let Some(vcodec_id) = map_video_codec_name(&vtrack.codec_name) else {
        return Ok(None);
    };
    let v_extra = video_extradata_for_decoder(&vtrack.codec_name, &vtrack.codec_config);
    if matches!(vtrack.codec_name.as_str(), "h264" | "hevc") && v_extra.is_empty() {
        return Ok(None);
    }

    let duration_ms = if spec.duration_ms > 0 {
        spec.duration_ms
    } else {
        mkv.duration_ms
    };
    if duration_ms <= 0 {
        return Ok(None);
    }

    let v_cues = mkv.cues_for_track(file, vtrack.track_number);
    if v_cues.is_empty() {
        return Ok(None);
    }
    if duration_ms >= 60_000 {
        if v_cues.len() < 4 {
            return Ok(None);
        }
        let last_cue_ms = mkv.cue_time_ms(*v_cues.last().unwrap());
        if last_cue_ms < duration_ms / 2 {
            return Ok(None);
        }
    }

    // If the file starts at a large non-zero origin (cut segment), let FFmpeg handle
    // exact start_time normalization to guarantee timestamp parity.
    let first_cue_ms = mkv.cue_time_ms(v_cues[0]);
    if first_cue_ms > 1_500 {
        return Ok(None);
    }

    let chapters = mkv.chapters.clone();
    let run_markers = spec.detect_markers && duration_ms >= cfg.min_media_duration_ms;
    let (chap_has_intro, chap_has_credits) = chapters_cover_intro_credits(&chapters);
    let need_intro = run_markers && !chap_has_intro;
    let need_credits = run_markers && !chap_has_credits;

    let intro_end_ms = cfg.intro_max_ms.min((duration_ms * 45) / 100);
    let credits_start_ms = ((duration_ms * 72) / 100)
        .max(duration_ms.saturating_sub(cfg.max_credits_ms + 30_000))
        .max(intro_end_ms);

    let targets = build_unified_seek_plan(
        duration_ms,
        want_bif,
        interval_ms,
        max_frames as usize,
        need_intro,
        intro_end_ms,
        need_credits,
        credits_start_ms,
    );
    if targets.is_empty() {
        return Ok(None);
    }

    let mut planned: Vec<FastMkvPlanItem> = Vec::with_capacity(targets.len());
    let mut last_bif_slot: Option<u32> = None;
    for t in &targets {
        let pos = v_cues.partition_point(|c| mkv.cue_time_ms(*c) <= t.ts_ms);
        let cue = v_cues[pos.saturating_sub(1).min(v_cues.len() - 1)];
        let cue_ms = mkv.cue_time_ms(cue);
        if let Some(last) = planned.last_mut() {
            if last.cluster_offset == cue.cluster_file_offset {
                last.want_bif |= t.want_bif;
                last.want_luma |= t.want_luma;
                if last.want_bif {
                    let slot = quantize_bif_slot(last.cue_ms, interval_ms);
                    last_bif_slot = Some(last_bif_slot.map_or(slot, |prev| prev.max(slot)));
                }
                continue;
            }
        }
        let mut wb = t.want_bif;
        if wb {
            let slot = quantize_bif_slot(cue_ms, interval_ms);
            if last_bif_slot.is_some_and(|prev| slot <= prev) {
                wb = false;
            } else {
                last_bif_slot = Some(slot);
            }
        }
        planned.push(FastMkvPlanItem {
            cluster_offset: cue.cluster_file_offset,
            cue_ms,
            want_bif: wb,
            want_luma: t.want_luma,
        });
    }

    let timeline_duration_us = duration_ms.saturating_mul(1000);
    let mut audio_ctx: Option<(usize, &MkvTrack, usize, Audio, AvPacket, AvFrame)> = None;
    if (1..=MAX_DURATION_MS).contains(&duration_ms) {
        if let Some(atrack) = select_primary_mkv_audio(mkv) {
            if let Some(acodec) = map_audio_codec_name(&atrack.codec_name) {
                let a_extra = audio_extradata_for_decoder(
                    &atrack.codec_name,
                    &atrack.codec_config,
                    &atrack.raw_audio_config,
                );
                if let (Some(audio), Some(apkt), Some(aframe)) = (
                    Audio::open_from_params(
                        acodec,
                        a_extra,
                        atrack.sample_rate as i32,
                        atrack.channels as i32,
                        rational(1, 1000),
                    ),
                    AvPacket::alloc(),
                    AvFrame::alloc(),
                ) {
                    let max_pkts = if is_truehd_like_codec(&atrack.codec_name) {
                        48usize
                    } else {
                        4usize
                    };
                    audio_ctx = Some((
                        atrack.stream_index as usize,
                        atrack,
                        max_pkts,
                        audio,
                        apkt,
                        aframe,
                    ));
                }
            }
        }
    }

    let (color_space, color_range) = map_color_info(vtrack.color_info);
    let fallback_sar = vtrack
        .pixel_aspect
        .map(|[n, d]| rational(n as i32, d as i32));
    let mut bif = BifCollector::new(width, max_frames as usize, interval_ms);
    let mut samples: Vec<FrameLumaSample> =
        Vec::with_capacity(if need_intro || need_credits { 128 } else { 0 });

    let video_work = planned
        .iter()
        .filter(|p| p.want_bif || p.want_luma)
        .count();
    let mut fallback_triggered = false;

    let pipe_res = run_keyframe_decode_pipeline(
        video_work,
        color_space,
        color_range,
        fallback_sar,
        rational(1, 1000),
        0,
        &mut bif,
        &mut samples,
        cancel,
        || {
            open_keyframe_video_codec_from_params(
                vcodec_id,
                v_extra,
                vtrack.width as i32,
                vtrack.height as i32,
                1,
            )
        },
        |emit| {
            for (seq, item) in planned.iter().copied().enumerate() {
                let need_video = item.want_bif || item.want_luma;
                let (atrack_opt, max_a_pkts) = match audio_ctx.as_mut() {
                    Some((_, atrack, max_pkts, ref mut audio, _, _)) if !audio.is_invalid() => {
                        audio.flush_on_seek();
                        (Some(*atrack), *max_pkts)
                    }
                    _ => (None, 0),
                };
                if !need_video && atrack_opt.is_none() {
                    continue;
                }
                let mut audio_us_measured = 0i64;
                let sample_res = mkv.sample_cluster_keyframe_and_audio(
                    file,
                    item.cluster_offset,
                    vtrack,
                    need_video,
                    atrack_opt,
                    max_a_pkts,
                    cancel,
                    |a_ts_ms, a_bytes| {
                        if let Some((_, _, _, ref mut audio, ref mut apkt, ref mut aframe)) =
                            audio_ctx
                        {
                            audio_us_measured += audio.send_bytes(
                                a_ts_ms,
                                a_bytes,
                                apkt,
                                aframe,
                                0,
                                timeline_duration_us,
                            );
                            audio.is_invalid() || audio_us_measured >= SEEK_AUDIO_SAMPLE_US
                        } else {
                            true
                        }
                    },
                );
                match sample_res {
                    Ok(Some((pkt_ts, bytes))) => {
                        let pkt = packet_from_bytes(&bytes, pkt_ts)?;
                        if !emit(KeyframeWorkItem {
                            seq,
                            ts_ms: pkt_ts,
                            want_bif: item.want_bif,
                            want_luma: item.want_luma,
                            pkt,
                        })? {
                            break;
                        }
                    }
                    Ok(None) => {}
                    Err(FastRemuxError::Canceled) => {
                        return Err(JobResult::canceled(seq as i64));
                    }
                    Err(_) => {
                        fallback_triggered = true;
                        break;
                    }
                }
            }
            Ok(())
        },
    );

    if let Err(res) = pipe_res {
        if cancel.is_canceled_or_shutdown() {
            return Err(res);
        }
        return Ok(None);
    }
    if fallback_triggered || (want_bif && bif.len() == 0 && video_work > 0) {
        return Ok(None);
    }

    let audio_result = audio_ctx.and_then(|(sidx, _, _, audio, _, mut aframe)| {
        audio
            .into_buckets(&mut aframe, 0, timeline_duration_us)
            .map(|b| (sidx, b))
    });

    Ok(Some(FastRustOutcome {
        duration_ms,
        chapters,
        bif,
        samples,
        need_intro,
        need_credits,
        audio_result,
    }))
}

fn try_run_analyze_video_fast_rust(
    in_source: Option<&JobInput>,
    spec: &AnalyzeVideoSpec,
    want_bif: bool,
    interval_ms: i64,
    width: i32,
    max_frames: i32,
    cfg: DetectionConfig,
    cancel: &Arc<CancelState>,
) -> Result<Option<FastRustOutcome>, JobResult> {
    if !spec.input_format.is_empty() {
        let norm = normalize_container(&spec.input_format);
        if !matches!(norm.as_str(), "mkv" | "webm" | "mp4") {
            return Ok(None);
        }
    }
    if !spec.input_url.is_empty() {
        let Some(src) = LoopbackRangeSource::open(&spec.input_url, Arc::clone(cancel)) else {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(0));
            }
            return Ok(None);
        };
        let file_size = src.len();
        if file_size < 12 {
            return Ok(None);
        }
        let mut magic = [0u8; 16];
        let probe_len = (file_size as usize).min(magic.len());
        if read_exact_at(&src, 0, &mut magic[..probe_len]).is_err() {
            if cancel.is_canceled_or_shutdown() {
                return Err(JobResult::canceled(0));
            }
            return Ok(None);
        }
        let head = &magic[..probe_len];
        if looks_like_ebml(head) {
            let Ok(mkv) = ParsedMkv::parse_headers(&src, file_size) else {
                if cancel.is_canceled_or_shutdown() {
                    return Err(JobResult::canceled(0));
                }
                return Ok(None);
            };
            return run_fast_mkv_analysis(
                &src,
                &mkv,
                spec,
                want_bif,
                interval_ms,
                width,
                max_frames,
                cfg,
                cancel,
            );
        }
        if looks_like_mp4(head) {
            let Ok(mp4) = ParsedMp4::parse(&src, file_size) else {
                if cancel.is_canceled_or_shutdown() {
                    return Err(JobResult::canceled(0));
                }
                return Ok(None);
            };
            return run_fast_mp4_analysis(
                &src,
                &mp4,
                spec,
                want_bif,
                interval_ms,
                width,
                max_frames,
                cfg,
                cancel,
            );
        }
        return Ok(None);
    }
    let Some(JobInput::File(file)) = in_source else {
        return Ok(None);
    };
    let Some(cached) = get_or_parse_container(file) else {
        return Ok(None);
    };
    match cached {
        CachedContainer::Mp4(mp4) => run_fast_mp4_analysis(
            file,
            &mp4,
            spec,
            want_bif,
            interval_ms,
            width,
            max_frames,
            cfg,
            cancel,
        ),
        CachedContainer::Mkv(mkv) => run_fast_mkv_analysis(
            file,
            &mkv,
            spec,
            want_bif,
            interval_ms,
            width,
            max_frames,
            cfg,
            cancel,
        ),
        CachedContainer::Unsupported => Ok(None),
    }
}

pub fn parse_analyze_video_spec(spec: Option<&RawValue>) -> Result<AnalyzeVideoSpec, WireError> {
    parse_raw_spec(spec, "analyze_video")
}

/// Single-pass `analyze_video` execution: advises `POSIX_FADV_RANDOM` up front,
/// attempts the pure-Rust exact-`pread` MP4/MKV fast path (zero AVIO tail
/// over-read, zero MKV attachment font reads, zero P/B video reads on audio
/// sampling), and seamlessly falls back to the hardened libavformat pipeline
/// for unsupported or Cues-less containers.
pub fn run_analyze_video(
    spec: &AnalyzeVideoSpec,
    in_source: Option<JobInput>,
    mut out_file: Option<&mut JobOutput>,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }
    if in_source.is_none() && spec.input_url.is_empty() {
        return (
            JobResult::error(
                "invalid_request",
                false,
                "analyze_video requires an input fd or input_url",
            ),
            None,
        );
    }

    // Advise OS page cache BEFORE container header / Cues / moov reads so Linux
    // CIFS/SMB/HDD mounts never amplify initial metadata reads with sequential read-ahead.
    hint_random_access_input(in_source.as_ref());

    let want_bif = spec.generate_bif && out_file.is_some();
    let (interval_ms, width, max_frames) =
        normalize_bif_params(spec.interval_ms, spec.width, spec.max_frames);

    let mut cfg = DetectionConfig::default();
    if spec.min_media_duration_ms > 0 {
        cfg.min_media_duration_ms = spec.min_media_duration_ms;
    }
    if spec.intro_max_ms > 0 {
        cfg.intro_max_ms = spec.intro_max_ms;
    }
    if spec.black_luma_threshold > 0.0 && spec.black_luma_threshold <= 128.0 {
        cfg.black_luma_threshold = spec.black_luma_threshold;
    }

    let fast_outcome = match try_run_analyze_video_fast_rust(
        in_source.as_ref(),
        spec,
        want_bif,
        interval_ms,
        width,
        max_frames,
        cfg,
        cancel,
    ) {
        Ok(opt) => opt,
        Err(res) => return (res, None),
    };

    let (duration_ms, chapters, bif, samples, need_intro, need_credits, audio_result) =
        if let Some(fast) = fast_outcome {
            (
                fast.duration_ms,
                fast.chapters,
                fast.bif,
                fast.samples,
                fast.need_intro,
                fast.need_credits,
                fast.audio_result,
            )
        } else {
            let mut dec = match KeyframeVideoDecoder::open_with_audio(
                OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
                1,
                true,
                spec.duration_ms,
                cancel,
            ) {
                Ok(d) => d,
                Err(res) => {
                    if cancel.is_canceled_or_shutdown() {
                        return (JobResult::canceled(0), None);
                    }
                    return (res, None);
                }
            };

            let duration_ms = if spec.duration_ms > 0 {
                spec.duration_ms
            } else {
                dec.duration_ms()
            };
            let chapters = dec.take_chapters();
            let run_markers = spec.detect_markers && duration_ms >= cfg.min_media_duration_ms;
            let (chap_has_intro, chap_has_credits) = chapters_cover_intro_credits(&chapters);
            let need_intro = run_markers && !chap_has_intro;
            let need_credits = run_markers && !chap_has_credits;

            let mut bif = BifCollector::new(width, max_frames as usize, interval_ms);
            let mut samples: Vec<FrameLumaSample> =
                Vec::with_capacity(if need_intro || need_credits { 128 } else { 0 });

            let intro_end_ms = cfg.intro_max_ms.min((duration_ms * 45) / 100);
            let credits_start_ms = ((duration_ms * 72) / 100)
                .max(duration_ms.saturating_sub(cfg.max_credits_ms + 30_000))
                .max(intro_end_ms);

            let audio_result = if dec.is_seekable() && duration_ms > 0 {
                let targets = build_unified_seek_plan(
                    duration_ms,
                    want_bif,
                    interval_ms,
                    max_frames as usize,
                    need_intro,
                    intro_end_ms,
                    need_credits,
                    credits_start_ms,
                );
                match collect_fused_targets_pipeline(
                    &mut dec,
                    &targets,
                    duration_ms,
                    &mut bif,
                    &mut samples,
                    cancel,
                ) {
                    Ok(a) => a,
                    Err(res) => return (res, None),
                }
            } else if want_bif && (need_intro || need_credits) {
                let mut next_bif_target_ms: i64 = 0;
                if let Err(res) = dec.scan_keyframes(
                    0,
                    i64::MAX,
                    false,
                    MAX_SCAN_FRAMES.max(max_frames as usize),
                    cancel,
                    |ts_opt, frame_ptr, vstream| {
                        let ts_ms = ts_opt.unwrap_or(next_bif_target_ms);
                        if ((need_intro && ts_ms <= intro_end_ms + 2_000)
                            || (need_credits && ts_ms >= credits_start_ms.saturating_sub(2_000)))
                            && samples.len() < MAX_SCAN_FRAMES
                        {
                            if let Some((mean_luma, dark_ratio)) =
                                unsafe { sample_frame_luma(frame_ptr) }
                            {
                                samples.push(FrameLumaSample {
                                    ts_ms,
                                    mean_luma,
                                    dark_ratio,
                                });
                            }
                        }
                        if !bif.is_full() && ts_ms >= next_bif_target_ms {
                            bif.push_decoded_frame(ts_ms, frame_ptr, vstream)?;
                            next_bif_target_ms = ts_ms.saturating_add(interval_ms);
                        }
                        Ok(!bif.is_full() || samples.len() < MAX_SCAN_FRAMES)
                    },
                ) {
                    return (res, None);
                }
                dec.take_audio_buckets()
            } else {
                if want_bif {
                    if let Err(res) = collect_bif_from_decoder_with_reopen(
                        &mut dec,
                        None,
                        interval_ms,
                        max_frames,
                        &mut bif,
                        cancel,
                    ) {
                        return (res, None);
                    }
                }
                if need_intro || need_credits {
                    if let Err(res) = crate::detect_markers::collect_marker_samples_from_decoder(
                        &mut dec,
                        duration_ms,
                        cfg,
                        cancel,
                        &mut samples,
                    ) {
                        return (res, None);
                    }
                }
                dec.take_audio_buckets()
            };

            (
                duration_ms,
                chapters,
                bif,
                samples,
                need_intro,
                need_credits,
                audio_result,
            )
        };

    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled((bif.len() + samples.len()) as i64), None);
    }

    let bif_buf = bif.into_buffer();
    let bif_count = bif_buf.len();
    if let Some(ref mut out) = out_file {
        if want_bif {
            if let Err(e) = encode_bif_v0_flat(
                out,
                interval_ms as u32,
                bif_buf.data(),
                bif_buf.lengths(),
                bif_buf.timestamps(),
            ) {
                if cancel.is_canceled_or_shutdown() {
                    return (JobResult::canceled(bif_count as i64), None);
                }
                return (
                    JobResult::error(
                        "output_write_failed",
                        true,
                        format!("failed to write BIF archive: {}", e),
                    ),
                    None,
                );
            }
            if let Err(e) = out.flush() {
                if cancel.is_canceled_or_shutdown() {
                    return (JobResult::canceled(bif_count as i64), None);
                }
                return (
                    JobResult::error(
                        "output_write_failed",
                        true,
                        format!("failed to flush BIF archive: {}", e),
                    ),
                    None,
                );
            }
        }
    }

    let frames_scanned = samples.len();
    let markers = if need_intro || need_credits {
        detect_markers_from_samples(&samples, duration_ms, cfg)
            .into_iter()
            .filter(|m| {
                (m.kind == "intro" && need_intro) || (m.kind == "credits" && need_credits)
            })
            .collect()
    } else {
        Vec::new()
    };

    let timeline_json = audio_result
        .and_then(|(stream_idx, buckets)| {
            let max_fill_span = if duration_ms > 0 {
                (((interval_ms.max(1) * BUCKETS as i64) / duration_ms) as usize * 2).clamp(4, 64)
            } else {
                8
            };
            serialize_sampled_timeline(duration_ms, stream_idx, &buckets, max_fill_span)
        })
        .unwrap_or_default();

    let output = AnalyzeVideoOutput {
        bif_frames: bif_count,
        bif_interval_ms: interval_ms as u32,
        markers,
        chapters,
        frames_scanned,
        duration_ms,
        timeline_json,
    };
    let total_units = (bif_count.max(frames_scanned)) as i64;
    (
        JobResult::success(total_units),
        serde_json::to_value(output).ok(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::detect_markers::DetectedMarker;
    use std::fs::File;

    #[test]
    fn parse_analyze_video_spec_handles_defaults_and_nulls() {
        let raw = RawValue::from_string(
            serde_json::json!({
                "job_id": "an-1",
                "input_url": "/tmp/video.mkv",
                "generate_bif": true,
                "interval_ms": 10000,
                "width": 320,
                "max_frames": null,
                "detect_markers": true,
                "duration_ms": 1440000,
                "black_luma_threshold": null
            })
            .to_string(),
        )
        .unwrap();
        let parsed = parse_analyze_video_spec(Some(raw.as_ref())).unwrap();
        assert_eq!(parsed.job_id, "an-1");
        assert!(parsed.generate_bif);
        assert!(parsed.detect_markers);
        assert_eq!(parsed.interval_ms, 10000);
        assert_eq!(parsed.width, 320);
        assert_eq!(parsed.max_frames, 0);
        assert_eq!(parsed.duration_ms, 1_440_000);
        assert_eq!(parsed.black_luma_threshold, 0.0);
    }

    #[test]
    fn analyze_video_output_serializes_expected_fields() {
        let out = AnalyzeVideoOutput {
            bif_frames: 12,
            bif_interval_ms: 10_000,
            markers: vec![DetectedMarker {
                kind: "intro".to_string(),
                start_ms: 60_000,
                end_ms: 145_000,
                title: "Intro".to_string(),
                confidence: 0.92,
            }],
            chapters: vec![ProbeChapterFact {
                start_ms: 0,
                end_ms: 60_000,
                title: "Prologue".to_string(),
            }],
            frames_scanned: 42,
            duration_ms: 1_440_000,
            timeline_json: String::new(),
        };
        let raw = serde_json::to_value(&out).unwrap();
        assert!(raw.get("timeline_json").is_none());
        let roundtrip: AnalyzeVideoOutput = serde_json::from_value(raw).unwrap();
        assert_eq!(roundtrip, out);
    }

    #[test]
    fn chapters_cover_intro_credits_matches_common_titles() {
        let chs = vec![
            ProbeChapterFact { start_ms: 0, end_ms: 90_000, title: "Opening Theme".into() },
            ProbeChapterFact { start_ms: 90_000, end_ms: 1_300_000, title: "Part A".into() },
            ProbeChapterFact { start_ms: 1_300_000, end_ms: 1_440_000, title: "片尾".into() },
        ];
        assert_eq!(chapters_cover_intro_credits(&chs), (true, true));
        assert_eq!(
            chapters_cover_intro_credits(&[ProbeChapterFact {
                start_ms: 0,
                end_ms: 60_000,
                title: "Chapter 01".into()
            }]),
            (false, false)
        );
    }

    #[test]
    fn unified_seek_plan_is_monotonic_deduped_and_skips_unneeded_marker_windows() {
        // 100-minute movie with intro & credits already covered by chapters: only BIF grid (every 10s).
        let bif_only = build_unified_seek_plan(
            6_000_000, true, 10_000, 720, false, 600_000, false, 5_370_000,
        );
        assert_eq!(bif_only.len(), 601);
        assert!(bif_only.iter().all(|t| t.want_bif && !t.want_luma));
        assert!(bif_only.windows(2).all(|w| w[0].ts_ms < w[1].ts_ms));

        // Same movie needing intro + credits luma samples: denser targets only in [0, 600s] and [5370s, 6000s].
        let with_luma = build_unified_seek_plan(
            6_000_000, true, 10_000, 720, true, 600_000, true, 5_370_000,
        );
        assert!(with_luma.len() > bif_only.len());
        assert!(with_luma.windows(2).all(|w| w[1].ts_ms - w[0].ts_ms > SEEK_MERGE_TOLERANCE_MS));
        let mid_luma = with_luma
            .iter()
            .filter(|t| t.ts_ms > 610_000 && t.ts_ms < 5_360_000 && t.want_luma)
            .count();
        assert_eq!(mid_luma, 0, "interior of movie must not collect luma samples");

        // Long >2h movie hitting BIF max_frames (720 * 10s = 7200s < 8523s) still samples
        // audio waveform targets past the BIF cap through EOF.
        let long_movie = build_unified_seek_plan(
            8_523_200, true, 10_000, 720, false, 600_000, false, 7_893_200,
        );
        let bif_targets = long_movie.iter().filter(|t| t.want_bif).count();
        let tail_audio_only = long_movie
            .iter()
            .filter(|t| t.ts_ms > 7_190_000 && !t.want_bif && !t.want_luma)
            .count();
        assert_eq!(bif_targets, 720);
        assert!(tail_audio_only >= 60, "expected audio tail targets past 2h BIF cap, got {}", tail_audio_only);
        assert!(long_movie.last().unwrap().ts_ms > 8_500_000);
    }

    #[test]
    fn sampled_timeline_fills_small_stride_gaps_and_preserves_large_gaps() {
        use crate::analyze_timeline::fill_sampled_buckets;
        let mut raw = vec![None; 16];
        raw[1] = Some([1000, 500]);
        raw[4] = Some([4000, 2000]);
        raw[15] = Some([9000, 3000]);
        let filled = fill_sampled_buckets(&raw, 4);
        assert_eq!(filled[0], Some([1000, 500])); // leading edge within max_gap/2
        assert_eq!(filled[2], Some([1000, 500])); // left half of gap [1..4]
        assert_eq!(filled[3], Some([4000, 2000])); // right half of gap [1..4]
        assert_eq!(filled[8], None); // large gap [4..15] (>4) stays None
        assert_eq!(filled[15], Some([9000, 3000]));
    }

    #[test]
    fn dedup_snapped_targets_coalesces_duplicate_keyframes_by_index_pos_and_bif_slot() {
        let input = vec![
            PlannedTarget {
                ts_ms: 0,
                snapped_ms: Some(0),
                seek_vts: Some(0),
                index_id: Some(0),
                index_pos: Some(1000),
                want_bif: true,
                want_luma: false,
            },
            PlannedTarget {
                ts_ms: 4_000,
                snapped_ms: Some(0),
                seek_vts: Some(0),
                index_id: Some(0),
                index_pos: Some(1000),
                want_bif: false,
                want_luma: true,
            },
            PlannedTarget {
                ts_ms: 10_000,
                snapped_ms: Some(6_000), // quantizes to slot 1
                seek_vts: Some(6_000),
                index_id: Some(1),
                index_pos: Some(500_000),
                want_bif: true,
                want_luma: false,
            },
            PlannedTarget {
                ts_ms: 12_000,
                snapped_ms: Some(6_000),
                seek_vts: Some(6_000),
                index_id: Some(2),
                index_pos: Some(500_000), // distinct index entry, identical file offset
                want_bif: false,
                want_luma: true,
            },
            PlannedTarget {
                ts_ms: 20_000,
                snapped_ms: Some(14_000), // distinct keyframe, still quantizes to slot 1 -> BIF cleared!
                seek_vts: Some(14_000),
                index_id: Some(3),
                index_pos: Some(900_000),
                want_bif: true,
                want_luma: false,
            },
            PlannedTarget {
                ts_ms: 30_000,
                snapped_ms: Some(26_000), // quantizes to slot 3 -> kept
                seek_vts: Some(26_000),
                index_id: Some(4),
                index_pos: Some(1_500_000),
                want_bif: true,
                want_luma: false,
            },
        ];
        let out = dedup_snapped_targets(input, 10_000);
        assert_eq!(out.len(), 4);
        assert!(out[0].want_bif && out[0].want_luma);
        assert!(out[1].want_bif && out[1].want_luma);
        assert!(!out[2].want_bif && !out[2].want_luma, "colliding BIF slot 1 must skip redundant video decode");
        assert!(out[3].want_bif && !out[3].want_luma);
    }

    #[test]
    fn fast_rust_codec_and_color_mapping_cover_standard_streams() {
        assert_eq!(map_video_codec_name("h264"), Some(ffi::AV_CODEC_ID_H264));
        assert_eq!(map_video_codec_name("hevc"), Some(ffi::AV_CODEC_ID_HEVC));
        assert_eq!(map_video_codec_name("av1"), Some(ffi::AV_CODEC_ID_AV1));
        assert_eq!(map_video_codec_name("vp9"), Some(ffi::AV_CODEC_ID_VP9));
        assert_eq!(map_video_codec_name("unknown_vid"), None);

        assert_eq!(map_audio_codec_name("aac"), Some(ffi::AV_CODEC_ID_AAC));
        assert_eq!(map_audio_codec_name("ac3"), Some(ffi::AV_CODEC_ID_AC3));
        assert_eq!(map_audio_codec_name("eac3"), Some(ffi::AV_CODEC_ID_EAC3));
        assert_eq!(map_audio_codec_name("truehd"), Some(ffi::AV_CODEC_ID_TRUEHD));
        assert_eq!(map_audio_codec_name("dts"), Some(ffi::AV_CODEC_ID_DTS));
        assert_eq!(map_audio_codec_name("opus"), Some(ffi::AV_CODEC_ID_OPUS));
        assert_eq!(map_audio_codec_name("flac"), Some(ffi::AV_CODEC_ID_FLAC));
        assert_eq!(map_audio_codec_name("unknown_aud"), None);

        assert_eq!(
            map_color_info(Some(VideoColorInfo {
                primaries: 9,
                transfer: 16,
                matrix: 9,
                full_range: false,
            })),
            (ffi::AVCOL_SPC_BT2020_NCL, ffi::AVCOL_RANGE_MPEG)
        );
        assert_eq!(
            map_color_info(Some(VideoColorInfo {
                primaries: 1,
                transfer: 1,
                matrix: 1,
                full_range: true,
            })),
            (ffi::AVCOL_SPC_BT709, ffi::AVCOL_RANGE_JPEG)
        );
    }

    #[test]
    fn bounded_work_queue_transfers_items_across_consumers_and_respects_cancel() {
        let q = BoundedWorkQueue::<usize>::new(4);
        let cancel = CancelState::new();
        let total = 64usize;
        let collected: Vec<usize> = std::thread::scope(|s| {
            let mut handles = Vec::new();
            for _ in 0..3 {
                let qr = &q;
                let cr = &cancel;
                handles.push(s.spawn(move || {
                    let mut v = Vec::new();
                    while let Some(x) = qr.pop(cr) {
                        v.push(x);
                    }
                    v
                }));
            }
            for i in 0..total {
                assert!(q.push(i, &cancel));
            }
            q.close();
            let mut all = Vec::with_capacity(total);
            for h in handles {
                all.extend(h.join().unwrap());
            }
            all
        });
        let mut sorted = collected;
        sorted.sort_unstable();
        assert_eq!(sorted, (0..total).collect::<Vec<_>>());

        // Canceled state unblocks push/pop immediately.
        let q2 = BoundedWorkQueue::<usize>::new(1);
        let cancel2 = CancelState::new();
        assert!(q2.push(1, &cancel2));
        cancel2.set_canceled(true);
        assert!(!q2.push(2, &cancel2));
        assert_eq!(q2.pop(&cancel2), None);
    }

    fn pick_video_encoder_args() -> Option<Vec<&'static str>> {
        let out = std::process::Command::new("ffmpeg")
            .args(["-hide_banner", "-encoders"])
            .output()
            .ok()?;
        if !out.status.success() {
            return None;
        }
        let text = String::from_utf8_lossy(&out.stdout);
        if text.contains(" libx264 ") {
            Some(vec!["-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-pix_fmt", "yuv420p"])
        } else if text.contains(" libsvtav1 ") {
            Some(vec!["-c:v", "libsvtav1", "-preset", "12", "-g", "48", "-pix_fmt", "yuv420p"])
        } else if text.contains(" libvpx-vp9 ") {
            Some(vec!["-c:v", "libvpx-vp9", "-speed", "8", "-g", "48", "-pix_fmt", "yuv420p"])
        } else {
            None
        }
    }

    fn make_temp_test_dir(tag: &str) -> std::path::PathBuf {
        let pid = std::process::id();
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("goby-analyze-test-{}-{}-{}", tag, pid, nanos));
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn end_to_end_fast_rust_mkv_skips_embedded_font_and_probe_extracts_inline() {
        let Some(vcodec_args) = pick_video_encoder_args() else {
            return;
        };
        let dir = make_temp_test_dir("mkv");
        let meta_path = dir.join("chapters.txt");
        let ass_path = dir.join("subs.ass");
        let font_path = dir.join("BigFont.ttf");
        let mkv_path = dir.join("anime.mkv");
        let bif_path = dir.join("out.bif");
        let probe_att_path = dir.join("probe_att.bin");

        std::fs::write(
            &meta_path,
            ";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=12000\ntitle=Opening\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=12000\nEND=30000\ntitle=Main Story\n",
        )
        .unwrap();
        std::fs::write(
            &ass_path,
            "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize\nStyle: Default,BigFont,20\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:05.00,Default,,0,0,0,,Hello\n",
        )
        .unwrap();
        // 4 MiB synthetic embedded font payload to prove Pure-Rust MKV analyze_video
        // never reads Attachments while inline probe emits the exact attachment bytes.
        let font_bytes = vec![0x5Au8; 4 * 1024 * 1024];
        std::fs::write(&font_path, &font_bytes).unwrap();

        let status = std::process::Command::new("ffmpeg")
            .args([
                "-y",
                "-v",
                "error",
                "-f",
                "lavfi",
                "-i",
                "testsrc=duration=30:size=320x180:rate=24",
                "-f",
                "lavfi",
                "-i",
                "sine=frequency=440:duration=30:sample_rate=48000",
                "-i",
            ])
            .arg(&ass_path)
            .args(["-i"])
            .arg(&meta_path)
            .args([
                "-map_metadata",
                "3",
                "-map",
                "0:v:0",
                "-map",
                "1:a:0",
                "-map",
                "2:s:0",
            ])
            .args(&vcodec_args)
            .args([
                "-c:a",
                "aac",
                "-c:s",
                "ass",
                "-attach",
            ])
            .arg(&font_path)
            .args([
                "-metadata:s:t:0",
                "mimetype=font/ttf",
                "-metadata:s:t:0",
                "filename=BigFont.ttf",
            ])
            .arg(&mkv_path)
            .status()
            .unwrap();
        assert!(status.success(), "ffmpeg synthetic MKV generation failed");

        let cancel = Arc::new(CancelState::new());
        let spec = AnalyzeVideoSpec {
            job_id: "test-mkv".into(),
            duration_ms: 30_000,
            generate_bif: true,
            interval_ms: 10_000,
            width: 160,
            max_frames: 64,
            detect_markers: false,
            ..Default::default()
        };

        // 1. Directly prove the Pure-Rust MKV fast path handles this MKV (no FFmpeg fallback).
        {
            let in_job = JobInput::File(File::open(&mkv_path).unwrap());
            let fast = try_run_analyze_video_fast_rust(
                Some(&in_job),
                &spec,
                true,
                10_000,
                160,
                64,
                DetectionConfig::default(),
                &cancel,
            )
            .unwrap();
            let outcome = fast.expect("expected Pure-Rust MKV fast path to succeed without FFmpeg fallback");
            assert!(outcome.bif.len() >= 3, "expected >= 3 BIF frames, got {}", outcome.bif.len());
            assert_eq!(outcome.chapters.len(), 2);
            assert_eq!(outcome.chapters[0].title, "Opening");
            assert_eq!(outcome.chapters[1].title, "Main Story");
            let (sidx, buckets) = outcome.audio_result.expect("expected inline audio waveform buckets");
            assert_eq!(sidx, 1);
            assert_eq!(buckets.len(), 1024);
            assert!(buckets.iter().any(|b| b.levels().is_some()));
        }

        // 2. Full run_analyze_video emits valid BIF v0 + chapters + inline timeline_json.
        {
            let in_file = File::open(&mkv_path).unwrap();
            let mut out = JobOutput::File(File::create(&bif_path).unwrap());
            let (res, raw_json) = run_analyze_video(
                &spec,
                Some(JobInput::File(in_file)),
                Some(&mut out),
                &cancel,
            );
            assert!(res.ok, "run_analyze_video MKV failed: {:?}", res.message);
            let parsed: AnalyzeVideoOutput = serde_json::from_value(raw_json.unwrap()).unwrap();
            assert!(parsed.bif_frames >= 3);
            assert_eq!(parsed.chapters.len(), 2);
            assert!(!parsed.timeline_json.is_empty());
            let tl: serde_json::Value = serde_json::from_str(&parsed.timeline_json).unwrap();
            assert_eq!(tl["duration_ms"].as_i64(), Some(30_000));
            assert_eq!(tl["audio"][0]["stream_index"].as_i64(), Some(1));
            let bif_bytes = std::fs::read(&bif_path).unwrap();
            assert!(bif_bytes.starts_with(b"\x89BIF\r\n\x1a\n"));
        }

        // 3. run_probe with extract_attachments=true emits the 4 MiB font inline in one open.
        {
            let in_file = File::open(&mkv_path).unwrap();
            let mut out = JobOutput::File(File::create(&probe_att_path).unwrap());
            let probe_spec = goby_helper_wire::ProbeSpec {
                job_id: "test-probe-att".into(),
                extract_attachments: true,
                ..Default::default()
            };
            let (res, raw_json) = crate::probe::run_probe(
                &probe_spec,
                Some(JobInput::File(in_file)),
                Some(&mut out),
                &cancel,
            );
            assert!(res.ok, "run_probe inline attachments failed: {:?}", res.message);
            let pr: goby_helper_wire::ProbeResult = serde_json::from_value(raw_json.unwrap()).unwrap();
            assert_eq!(pr.attachment_count, 1);
            let raw_att = std::fs::read(&probe_att_path).unwrap();
            assert_eq!(raw_att[0], 2, "expected attachment record kind = 2");
            let name_len = u16::from_be_bytes([raw_att[5], raw_att[6]]) as usize;
            let name = std::str::from_utf8(&raw_att[7..7 + name_len]).unwrap();
            assert_eq!(name, "BigFont.ttf");
            let mime_off = 7 + name_len;
            let mime_len = u16::from_be_bytes([raw_att[mime_off], raw_att[mime_off + 1]]) as usize;
            let mime = std::str::from_utf8(&raw_att[mime_off + 2..mime_off + 2 + mime_len]).unwrap();
            assert_eq!(mime, "font/ttf");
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

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn end_to_end_fast_rust_mp4_and_ffmpeg_fallback_mpegts() {
        let Some(vcodec_args) = pick_video_encoder_args() else {
            return;
        };
        let dir = make_temp_test_dir("mp4-ts");
        let meta_path = dir.join("chapters.txt");
        let mp4_path = dir.join("clip.mp4");
        let ts_path = dir.join("clip.ts");
        let mp4_bif_path = dir.join("mp4.bif");
        let ts_bif_path = dir.join("ts.bif");

        std::fs::write(
            &meta_path,
            ";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=10000\ntitle=Intro\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=10000\nEND=30000\ntitle=Feature\n",
        )
        .unwrap();

        let status = std::process::Command::new("ffmpeg")
            .args([
                "-y",
                "-v",
                "error",
                "-f",
                "lavfi",
                "-i",
                "testsrc=duration=30:size=320x180:rate=24",
                "-f",
                "lavfi",
                "-i",
                "sine=frequency=440:duration=30:sample_rate=48000",
                "-i",
            ])
            .arg(&meta_path)
            .args([
                "-map_metadata",
                "2",
                "-map",
                "0:v:0",
                "-map",
                "1:a:0",
            ])
            .args(&vcodec_args)
            .args([
                "-c:a",
                "aac",
                "-movflags",
                "+faststart",
            ])
            .arg(&mp4_path)
            .status()
            .unwrap();
        assert!(status.success(), "ffmpeg synthetic MP4 generation failed");

        let status_ts = std::process::Command::new("ffmpeg")
            .args([
                "-y",
                "-v",
                "error",
                "-f",
                "lavfi",
                "-i",
                "testsrc=duration=30:size=320x180:rate=24",
                "-f",
                "lavfi",
                "-i",
                "sine=frequency=440:duration=30:sample_rate=48000",
                "-c:v",
                "mpeg2video",
                "-g",
                "48",
                "-c:a",
                "aac",
                "-f",
                "mpegts",
            ])
            .arg(&ts_path)
            .status()
            .unwrap();
        assert!(status_ts.success(), "ffmpeg synthetic MPEG-TS generation failed");

        let cancel = Arc::new(CancelState::new());
        let spec = AnalyzeVideoSpec {
            job_id: "test-mp4".into(),
            duration_ms: 30_000,
            generate_bif: true,
            interval_ms: 10_000,
            width: 160,
            max_frames: 64,
            detect_markers: false,
            ..Default::default()
        };

        // 1. Pure-Rust MP4 fast path succeeds directly with BIF + Nero chpl chapters + timeline.
        {
            let in_job = JobInput::File(File::open(&mp4_path).unwrap());
            let fast = try_run_analyze_video_fast_rust(
                Some(&in_job),
                &spec,
                true,
                10_000,
                160,
                64,
                DetectionConfig::default(),
                &cancel,
            )
            .unwrap();
            let outcome = fast.expect("expected Pure-Rust MP4 fast path to succeed");
            assert!(outcome.bif.len() >= 3);
            assert!(outcome.audio_result.is_some());
        }
        {
            let in_file = File::open(&mp4_path).unwrap();
            let mut out = JobOutput::File(File::create(&mp4_bif_path).unwrap());
            let (res, raw_json) = run_analyze_video(
                &spec,
                Some(JobInput::File(in_file)),
                Some(&mut out),
                &cancel,
            );
            assert!(res.ok, "run_analyze_video MP4 failed: {:?}", res.message);
            let parsed: AnalyzeVideoOutput = serde_json::from_value(raw_json.unwrap()).unwrap();
            assert!(parsed.bif_frames >= 3);
            assert!(!parsed.timeline_json.is_empty());
            assert!(std::fs::read(&mp4_bif_path).unwrap().starts_with(b"\x89BIF\r\n\x1a\n"));
        }

        // 2. Non-MP4/MKV container (MPEG-TS) falls back cleanly to the hardened FFmpeg path.
        {
            let in_file = File::open(&ts_path).unwrap();
            let mut out = JobOutput::File(File::create(&ts_bif_path).unwrap());
            let (res, raw_json) = run_analyze_video(
                &spec,
                Some(JobInput::File(in_file)),
                Some(&mut out),
                &cancel,
            );
            assert!(res.ok, "run_analyze_video MPEG-TS fallback failed: {:?}", res.message);
            let parsed: AnalyzeVideoOutput = serde_json::from_value(raw_json.unwrap()).unwrap();
            assert!(parsed.bif_frames >= 2, "mpegts parsed = {:?}", parsed);
            assert!(!parsed.timeline_json.is_empty());
            assert!(std::fs::read(&ts_bif_path).unwrap().starts_with(b"\x89BIF\r\n\x1a\n"));
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}
