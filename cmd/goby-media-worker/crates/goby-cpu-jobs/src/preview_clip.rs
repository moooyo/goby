use std::ffi::c_int;
use std::io::Write;
use std::ptr;
use std::sync::Arc;

use serde_json::value::RawValue;

use goby_helper_wire::{parse_raw_spec, CancelState, JobInput, JobOutput, JobResult, WireError};
pub use goby_helper_wire::{BuildPreviewClipOutput, BuildPreviewClipSpec};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, rational, to_cstring, AvCodecCtx,
    AvDict, AvFormatInput, AvFrame, AvPacket, OpenInput, SwsScaler, AVIO_RANDOM_SEEK_BUF_SIZE,
};

use crate::bif::{compute_thumbnail_height, hint_random_access_input};
use crate::capture_poster::{apply_hdr_sdr_tonemap_yuv420, compute_non_upscaling_width};
use crate::probe::is_attached_pic_disposition;

const DEFAULT_PREVIEW_MAX_WIDTH: i32 = 1280;
const MIN_PREVIEW_WIDTH: i32 = 240;
const MAX_PREVIEW_WIDTH: i32 = 1280;
const DEFAULT_PREVIEW_FPS: i32 = 24;
const MIN_PREVIEW_FPS: i32 = 12;
const MAX_PREVIEW_FPS: i32 = 30;
const DEFAULT_PREVIEW_CRF: i32 = 28;
const DEFAULT_MAX_BYTES: usize = 12 * 1024 * 1024;
const HARD_MAX_BYTES: usize = 32 * 1024 * 1024;
const MAX_PACKETS_PER_SEGMENT: usize = 900;
const MAX_PREROLL_FRAMES: usize = 240;

pub fn parse_build_preview_clip_spec(
    v: Option<&RawValue>,
) -> Result<BuildPreviewClipSpec, WireError> {
    parse_raw_spec(v, "build_preview_clip")
}

/// Computes non-overlapping `(start_ms, duration_ms)` highlight segments across
/// the video timeline:
/// - `>= 120s`: 4 × 1.8s = 7.2s at 15%, 38%, 60%, 80%
/// - `30s..120s`: 3 × 2.0s = 6.0s at 15%, 42%, 70%
/// - `8s..30s`: 1 × 6.0s continuous starting around 15%
/// - `< 8s`: 1 continuous segment up to 6.0s from 0ms
pub(crate) fn compute_preview_segments(
    duration_ms: i64,
    req_count: i32,
    req_seg_ms: i64,
) -> Vec<(i64, i64)> {
    if duration_ms <= 0 {
        let dur = if req_seg_ms > 0 {
            req_seg_ms.clamp(1_000, 10_000)
        } else {
            6_000
        };
        return vec![(0, dur)];
    }

    let (count, seg_ms, anchors): (usize, i64, Vec<i64>) = if req_count > 0 && req_seg_ms > 0 {
        let c = req_count.clamp(1, 6) as usize;
        let d = req_seg_ms.clamp(1_000, 10_000);
        if c == 1 || duration_ms < d * 2 {
            let start = ((duration_ms * 15) / 100).min((duration_ms - d).max(0));
            (1, d.min(duration_ms), vec![start])
        } else {
            let span_start = (duration_ms * 15) / 100;
            let span_end = ((duration_ms * 80) / 100).min((duration_ms - d).max(0));
            let mut pts = Vec::with_capacity(c);
            for i in 0..c {
                let t = if c == 1 {
                    span_start
                } else {
                    span_start + ((span_end - span_start).max(0) * (i as i64)) / ((c - 1) as i64)
                };
                pts.push(t);
            }
            (c, d, pts)
        }
    } else if duration_ms >= 120_000 {
        (
            4,
            1_800,
            vec![
                (duration_ms * 15) / 100,
                (duration_ms * 38) / 100,
                (duration_ms * 60) / 100,
                (duration_ms * 80) / 100,
            ],
        )
    } else if duration_ms >= 30_000 {
        (
            3,
            2_000,
            vec![
                (duration_ms * 15) / 100,
                (duration_ms * 42) / 100,
                (duration_ms * 70) / 100,
            ],
        )
    } else if duration_ms >= 8_000 {
        let d = 6_000i64;
        let start = ((duration_ms * 15) / 100).min((duration_ms - d).max(0));
        (1, d, vec![start])
    } else {
        (1, duration_ms.min(6_000).max(1_000), vec![0])
    };

    let mut out: Vec<(i64, i64)> = Vec::with_capacity(count);
    for raw_start in anchors {
        let max_start = (duration_ms - seg_ms).max(0);
        let start = raw_start.clamp(0, max_start);
        let dur = seg_ms.min(duration_ms - start).max(500);
        if let Some(&(prev_s, prev_d)) = out.last() {
            if start < prev_s + prev_d {
                continue;
            }
        }
        out.push((start, dur));
    }
    if out.is_empty() {
        out.push((0, duration_ms.min(6_000).max(500)));
    }
    out
}

#[derive(Clone, Copy)]
struct BoxSpan {
    kind: [u8; 4],
    start: usize,
    end: usize,
}

fn parse_box_header(data: &[u8], pos: usize) -> Option<([u8; 4], usize, usize)> {
    if pos + 8 > data.len() {
        return None;
    }
    let size32 = u32::from_be_bytes(data[pos..pos + 4].try_into().ok()?) as usize;
    let kind: [u8; 4] = data[pos + 4..pos + 8].try_into().ok()?;
    let (header_len, total_size) = match size32 {
        0 => (8usize, data.len() - pos),
        1 => {
            if pos + 16 > data.len() {
                return None;
            }
            let size64 = u64::from_be_bytes(data[pos + 8..pos + 16].try_into().ok()?) as usize;
            if size64 < 16 {
                return None;
            }
            (16usize, size64)
        }
        n if n >= 8 => (8usize, n),
        _ => return None,
    };
    let end = pos.checked_add(total_size)?;
    if end > data.len() {
        return None;
    }
    Some((kind, header_len, end))
}

fn patch_moov_chunk_offsets(buf: &mut [u8], shift: u64) -> bool {
    let mut pos = 0usize;
    while pos + 8 <= buf.len() {
        let Some((kind, hdr_len, end)) = parse_box_header(buf, pos) else {
            return false;
        };
        let payload_start = pos + hdr_len;
        match &kind {
            b"moov" | b"trak" | b"mdia" | b"minf" | b"stbl" => {
                if !patch_moov_chunk_offsets(&mut buf[payload_start..end], shift) {
                    return false;
                }
            }
            b"stco" => {
                // FullBox: 4-byte version/flags + 4-byte entry_count + N * u32 offsets.
                if end - payload_start < 8 {
                    return false;
                }
                let count = u32::from_be_bytes(
                    buf[payload_start + 4..payload_start + 8]
                        .try_into()
                        .unwrap(),
                ) as usize;
                let entries_start = payload_start + 8;
                if entries_start + count.saturating_mul(4) > end {
                    return false;
                }
                for i in 0..count {
                    let off = entries_start + i * 4;
                    let cur = u32::from_be_bytes(buf[off..off + 4].try_into().unwrap()) as u64;
                    let Some(next) = cur.checked_add(shift) else {
                        return false;
                    };
                    if next > u32::MAX as u64 {
                        return false;
                    }
                    buf[off..off + 4].copy_from_slice(&(next as u32).to_be_bytes());
                }
            }
            b"co64" => {
                if end - payload_start < 8 {
                    return false;
                }
                let count = u32::from_be_bytes(
                    buf[payload_start + 4..payload_start + 8]
                        .try_into()
                        .unwrap(),
                ) as usize;
                let entries_start = payload_start + 8;
                if entries_start + count.saturating_mul(8) > end {
                    return false;
                }
                for i in 0..count {
                    let off = entries_start + i * 8;
                    let cur = u64::from_be_bytes(buf[off..off + 8].try_into().unwrap());
                    let Some(next) = cur.checked_add(shift) else {
                        return false;
                    };
                    buf[off..off + 8].copy_from_slice(&next.to_be_bytes());
                }
            }
            _ => {}
        }
        pos = end;
    }
    true
}

/// Relocates the top-level `moov` box ahead of `mdat` (`qt-faststart`) and
/// shifts all `stco`/`co64` chunk offsets so browsers can start playback from
/// the initial bytes without seeking to EOF.
pub(crate) fn relocate_moov_before_mdat(raw: &[u8]) -> Vec<u8> {
    let mut boxes = Vec::new();
    let mut pos = 0usize;
    while pos < raw.len() {
        let Some((kind, _, end)) = parse_box_header(raw, pos) else {
            return raw.to_vec();
        };
        boxes.push(BoxSpan {
            kind,
            start: pos,
            end,
        });
        pos = end;
    }
    let Some(moov_idx) = boxes.iter().position(|b| &b.kind == b"moov") else {
        return raw.to_vec();
    };
    let Some(mdat_idx) = boxes.iter().position(|b| &b.kind == b"mdat") else {
        return raw.to_vec();
    };
    if moov_idx < mdat_idx {
        return raw.to_vec();
    }

    let moov_span = boxes[moov_idx];
    let mut moov_bytes = raw[moov_span.start..moov_span.end].to_vec();
    let shift = moov_bytes.len() as u64;
    if !patch_moov_chunk_offsets(&mut moov_bytes, shift) {
        return raw.to_vec();
    }

    let mut out = Vec::with_capacity(raw.len());
    for (idx, b) in boxes.iter().enumerate() {
        if idx == mdat_idx {
            out.extend_from_slice(&moov_bytes);
        }
        if idx == moov_idx {
            continue;
        }
        out.extend_from_slice(&raw[b.start..b.end]);
    }
    out
}

struct MemWriteState {
    buf: Vec<u8>,
    pos: usize,
    max_bytes: usize,
}

unsafe extern "C" fn mem_avio_write(
    opaque: *mut std::ffi::c_void,
    data: *const u8,
    size: c_int,
) -> c_int {
    if opaque.is_null() || data.is_null() || size <= 0 {
        return 0;
    }
    let st = &mut *(opaque as *mut MemWriteState);
    let n = size as usize;
    let Some(end) = st.pos.checked_add(n) else {
        return goby_libav::av_err_enomem();
    };
    if end > st.max_bytes {
        return goby_libav::av_err_enomem();
    }
    if end > st.buf.len() {
        st.buf.resize(end, 0);
    }
    let src = std::slice::from_raw_parts(data, n);
    st.buf[st.pos..end].copy_from_slice(src);
    st.pos = end;
    size
}

unsafe extern "C" fn mem_avio_seek(
    opaque: *mut std::ffi::c_void,
    offset: i64,
    whence: c_int,
) -> i64 {
    if opaque.is_null() {
        return -1;
    }
    let st = &mut *(opaque as *mut MemWriteState);
    if (whence as u32 & ffi::AVSEEK_SIZE) != 0 {
        return st.buf.len() as i64;
    }
    let base: i64 = match whence & 0xFFFF {
        0 => 0,                     // SEEK_SET
        1 => st.pos as i64,         // SEEK_CUR
        2 => st.buf.len() as i64,   // SEEK_END
        _ => return -1,
    };
    let Some(next) = base.checked_add(offset) else {
        return -1;
    };
    if next < 0 || (next as usize) > st.max_bytes {
        return -1;
    }
    st.pos = next as usize;
    next
}

/// RAII wrapper around an in-memory seekable `libavformat` MP4 muxer backed by
/// `goby_avio_alloc_write_context`, allowing `movenc.c` to patch `mdat` size
/// on `av_write_trailer` with zero temporary disk files.
struct MemoryMp4Muxer {
    ofmt: *mut ffi::AVFormatContext,
    avio: *mut ffi::AVIOContext,
    state: Box<MemWriteState>,
    header_written: bool,
}

impl MemoryMp4Muxer {
    fn new(enc_ctx: &AvCodecCtx, fps: i32, max_bytes: usize) -> Result<Self, JobResult> {
        let fmt_name = to_cstring("mp4").unwrap();
        let mut ofmt: *mut ffi::AVFormatContext = ptr::null_mut();
        let rc = unsafe {
            ffi::avformat_alloc_output_context2(
                &mut ofmt,
                ptr::null(),
                fmt_name.as_ptr(),
                ptr::null(),
            )
        };
        if rc < 0 || ofmt.is_null() {
            return Err(JobResult::error(
                "mux_init_failed",
                true,
                format!("alloc mp4 muxer failed: {}", av_err_string(rc)),
            ));
        }

        const AVIO_WRITE_BUF: usize = 64 * 1024;
        let avio_buf = unsafe { ffi::av_malloc(AVIO_WRITE_BUF) as *mut u8 };
        if avio_buf.is_null() {
            unsafe { ffi::avformat_free_context(ofmt) };
            return Err(JobResult::error("oom", false, "failed to alloc AVIO write buffer"));
        }

        let mut state = Box::new(MemWriteState {
            buf: Vec::with_capacity(512 * 1024),
            pos: 0,
            max_bytes: max_bytes.saturating_add(256 * 1024),
        });
        let opaque_ptr: *mut std::ffi::c_void = (&mut *state as *mut MemWriteState).cast();
        let avio = unsafe {
            ffi::goby_avio_alloc_write_context(
                avio_buf,
                AVIO_WRITE_BUF as c_int,
                opaque_ptr,
                Some(mem_avio_write),
                Some(mem_avio_seek),
            )
        };
        if avio.is_null() {
            unsafe {
                ffi::av_free(avio_buf.cast());
                ffi::avformat_free_context(ofmt);
            }
            return Err(JobResult::error("oom", false, "failed to alloc seekable AVIOContext"));
        }

        unsafe {
            (*ofmt).pb = avio;
            (*ofmt).flags |= ffi::AVFMT_FLAG_CUSTOM_IO as c_int;
        }

        let mut mux = Self {
            ofmt,
            avio,
            state,
            header_written: false,
        };

        let ost = unsafe { ffi::avformat_new_stream(mux.ofmt, ptr::null()) };
        if ost.is_null() {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to create mp4 video stream",
            ));
        }
        let cp_rc =
            unsafe { ffi::avcodec_parameters_from_context((*ost).codecpar, enc_ctx.as_ptr()) };
        if cp_rc < 0 {
            return Err(JobResult::error(
                "mux_init_failed",
                true,
                format!("copy encoder params failed: {}", av_err_string(cp_rc)),
            ));
        }
        unsafe {
            (*(*ost).codecpar).codec_tag = 0;
            (*ost).time_base = rational(1, fps);
            (*ost).avg_frame_rate = rational(fps, 1);
            (*ost).r_frame_rate = rational(fps, 1);
        }

        let hdr_rc = unsafe { ffi::avformat_write_header(mux.ofmt, ptr::null_mut()) };
        if hdr_rc < 0 {
            return Err(JobResult::error(
                "mux_header_failed",
                true,
                format!("mp4 write_header failed: {}", av_err_string(hdr_rc)),
            ));
        }
        mux.header_written = true;
        Ok(mux)
    }

    fn write_packet(
        &mut self,
        pkt: &mut AvPacket,
        enc_tb: ffi::AVRational,
    ) -> Result<(), JobResult> {
        unsafe {
            let ost = *(*self.ofmt).streams;
            let dst_tb = (*ost).time_base;
            ffi::av_packet_rescale_ts(pkt.as_mut_ptr(), enc_tb, dst_tb);
            (*pkt.as_mut_ptr()).stream_index = 0;
            let rc = ffi::av_interleaved_write_frame(self.ofmt, pkt.as_mut_ptr());
            if rc < 0 {
                return Err(JobResult::error(
                    "mux_write_failed",
                    true,
                    format!("mp4 write_frame failed: {}", av_err_string(rc)),
                ));
            }
        }
        Ok(())
    }

    fn finish(mut self) -> Result<Vec<u8>, JobResult> {
        if self.header_written {
            let tr_rc = unsafe { ffi::av_write_trailer(self.ofmt) };
            self.header_written = false;
            if tr_rc < 0 {
                return Err(JobResult::error(
                    "mux_trailer_failed",
                    true,
                    format!("mp4 write_trailer failed: {}", av_err_string(tr_rc)),
                ));
            }
        }
        unsafe {
            if !self.avio.is_null() {
                ffi::avio_flush(self.avio);
            }
        }
        Ok(std::mem::take(&mut self.state.buf))
    }
}

impl Drop for MemoryMp4Muxer {
    fn drop(&mut self) {
        unsafe {
            if !self.ofmt.is_null() {
                (*self.ofmt).pb = ptr::null_mut();
                ffi::avformat_free_context(self.ofmt);
                self.ofmt = ptr::null_mut();
            }
            if !self.avio.is_null() {
                ffi::goby_avio_free_write_context(&mut self.avio);
            }
        }
    }
}

fn open_preview_video_encoder(
    dst_w: i32,
    dst_h: i32,
    fps: i32,
    crf: i32,
) -> Result<AvCodecCtx, JobResult> {
    let candidates: [&str; 4] = ["libx264", "h264_videotoolbox", "libopenh264", "libvpx-vp9"];
    let mut last_err = String::from("no browser-compatible video encoder compiled into libavcodec");

    for enc_name in candidates {
        let Some(cname) = to_cstring(enc_name) else {
            continue;
        };
        let codec = unsafe { ffi::avcodec_find_encoder_by_name(cname.as_ptr()) };
        if codec.is_null() {
            continue;
        }
        let Some(mut enc_ctx) = AvCodecCtx::alloc(codec) else {
            return Err(JobResult::error("oom", false, "failed to alloc preview encoder context"));
        };
        let mut opts = AvDict::new();
        unsafe {
            let ctx = enc_ctx.as_mut_ptr();
            (*ctx).width = dst_w;
            (*ctx).height = dst_h;
            (*ctx).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
            (*ctx).sample_aspect_ratio = rational(1, 1);
            (*ctx).time_base = rational(1, fps);
            (*ctx).framerate = rational(fps, 1);
            (*ctx).gop_size = fps * 2;
            (*ctx).max_b_frames = 0;
            (*ctx).colorspace = ffi::AVCOL_SPC_BT709;
            (*ctx).color_primaries = ffi::AVCOL_PRI_BT709;
            (*ctx).color_trc = ffi::AVCOL_TRC_BT709;
            (*ctx).color_range = ffi::AVCOL_RANGE_MPEG;
            (*ctx).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;
            (*ctx).thread_count = 2;

            match enc_name {
                "libx264" => {
                    let crf_str = crf.to_string();
                    opts.set("preset", "veryfast");
                    opts.set("tune", "fastdecode");
                    opts.set("crf", &crf_str);
                    opts.set("profile", "high");
                    opts.set("level", "3.1");
                    (*ctx).rc_max_rate = 1_800_000;
                    (*ctx).rc_buffer_size = 3_600_000;
                }
                "libvpx-vp9" => {
                    let crf_str = (crf + 6).min(42).to_string();
                    opts.set("deadline", "realtime");
                    opts.set("cpu-used", "8");
                    opts.set("crf", &crf_str);
                    opts.set("row-mt", "1");
                    (*ctx).bit_rate = 1_200_000;
                }
                _ => {
                    (*ctx).bit_rate = 1_200_000;
                    (*ctx).rc_max_rate = 1_800_000;
                    (*ctx).rc_buffer_size = 3_600_000;
                }
            }
        }
        let open_rc =
            unsafe { ffi::avcodec_open2(enc_ctx.as_mut_ptr(), codec, opts.as_mut_ptr_ptr()) };
        if open_rc >= 0 {
            return Ok(enc_ctx);
        }
        last_err = format!("open encoder '{}' failed: {}", enc_name, av_err_string(open_rc));
    }
    Err(JobResult::error("encoder_open_failed", true, last_err))
}

fn drain_encoder_packets(
    enc_ctx: &mut AvCodecCtx,
    enc_pkt: &mut AvPacket,
    muxer: &mut MemoryMp4Muxer,
    enc_tb: ffi::AVRational,
) -> Result<(), JobResult> {
    loop {
        enc_pkt.unref();
        let rc = unsafe { ffi::avcodec_receive_packet(enc_ctx.as_mut_ptr(), enc_pkt.as_mut_ptr()) };
        if rc == av_err_eagain() || rc == av_err_eof() {
            return Ok(());
        }
        if rc < 0 {
            return Err(JobResult::error(
                "encode_failed",
                true,
                format!("H.264 receive_packet failed: {}", av_err_string(rc)),
            ));
        }
        muxer.write_packet(enc_pkt, enc_tb)?;
    }
}

unsafe fn find_primary_video_stream(fmt: *mut ffi::AVFormatContext) -> Option<c_int> {
    let best = ffi::av_find_best_stream(
        fmt,
        ffi::AVMEDIA_TYPE_VIDEO,
        -1,
        -1,
        ptr::null_mut(),
        0,
    );
    let nb = (*fmt).nb_streams as usize;
    if best >= 0 && (best as usize) < nb {
        let st = *(*fmt).streams.add(best as usize);
        if !st.is_null() && !is_attached_pic_disposition((*st).disposition) {
            return Some(best);
        }
    }
    for i in 0..nb {
        let st = *(*fmt).streams.add(i);
        if st.is_null() || (*st).codecpar.is_null() {
            continue;
        }
        if (*(*st).codecpar).codec_type == ffi::AVMEDIA_TYPE_VIDEO
            && !is_attached_pic_disposition((*st).disposition)
        {
            return Some(i as c_int);
        }
    }
    None
}

/// Builds a muted multi-segment H.264 SDR `faststart` MP4 hover preview clip
/// directly in memory and streams the finalized bytes to `out_file`.
pub fn run_build_preview_clip(
    spec: &BuildPreviewClipSpec,
    in_source: Option<JobInput>,
    out_file: &mut JobOutput,
    cancel: &Arc<CancelState>,
) -> (JobResult, Option<serde_json::Value>) {
    if cancel.is_canceled_or_shutdown() {
        return (JobResult::canceled(0), None);
    }

    let max_width = if spec.max_width <= 0 {
        DEFAULT_PREVIEW_MAX_WIDTH
    } else {
        spec.max_width.clamp(MIN_PREVIEW_WIDTH, MAX_PREVIEW_WIDTH)
    };
    let fps = if spec.fps <= 0 {
        DEFAULT_PREVIEW_FPS
    } else {
        spec.fps.clamp(MIN_PREVIEW_FPS, MAX_PREVIEW_FPS)
    };
    let crf = if spec.crf <= 0 {
        DEFAULT_PREVIEW_CRF
    } else {
        spec.crf.clamp(20, 36)
    };
    let max_bytes = if spec.max_bytes <= 0 {
        DEFAULT_MAX_BYTES
    } else {
        (spec.max_bytes as usize).clamp(256 * 1024, HARD_MAX_BYTES)
    };

    hint_random_access_input(in_source.as_ref());

    let mut ifmt = match AvFormatInput::open_bounded_playback(
        OpenInput::from_job_input(&spec.input_url, &spec.input_format, in_source),
        AVIO_RANDOM_SEEK_BUF_SIZE,
        None,
        Some(ffi::AVMEDIA_TYPE_VIDEO),
        cancel,
    ) {
        Ok(f) => f,
        Err(res) => return (res, None),
    };

    let fmt_ptr = ifmt.as_mut_ptr();
    let Some(vidx) = (unsafe { find_primary_video_stream(fmt_ptr) }) else {
        return (
            JobResult::error("invalid_stream", true, "no playable video stream found"),
            None,
        );
    };

    // Discard all non-selected streams so seeking reads only video packets.
    let (vtb, start_us, container_dur_ms, par_w, par_h, par_sar, default_cs, default_cr, default_trc) = unsafe {
        let nb = (*fmt_ptr).nb_streams as usize;
        for i in 0..nb {
            let st = *(*fmt_ptr).streams.add(i);
            if !st.is_null() && (i as c_int) != vidx {
                (*st).discard = ffi::AVDISCARD_ALL;
            }
        }
        let vst = *(*fmt_ptr).streams.add(vidx as usize);
        let par = &*(*vst).codecpar;
        let nopts = av_nopts();
        let start = if (*fmt_ptr).start_time != nopts {
            (*fmt_ptr).start_time
        } else {
            0
        };
        let dur_ms = if (*fmt_ptr).duration != nopts && (*fmt_ptr).duration > 0 {
            (*fmt_ptr).duration / 1000
        } else if (*vst).duration != nopts && (*vst).duration > 0 && (*vst).time_base.den > 0 {
            ffi::av_rescale_q((*vst).duration, (*vst).time_base, rational(1, 1000))
        } else {
            0
        };
        let sar = if (*vst).sample_aspect_ratio.num > 0 && (*vst).sample_aspect_ratio.den > 0 {
            (*vst).sample_aspect_ratio
        } else {
            par.sample_aspect_ratio
        };
        (
            (*vst).time_base,
            start,
            dur_ms,
            par.width,
            par.height,
            sar,
            par.color_space,
            par.color_range,
            par.color_trc,
        )
    };

    let vdec = unsafe {
        let vst = *(*fmt_ptr).streams.add(vidx as usize);
        ffi::avcodec_find_decoder((*(*vst).codecpar).codec_id)
    };
    if vdec.is_null() {
        return (
            JobResult::error("unsupported", true, "video decoder not found"),
            None,
        );
    }
    let mut vdec_ctx = match AvCodecCtx::alloc(vdec) {
        Some(c) => c,
        None => {
            return (
                JobResult::error("oom", false, "failed to alloc video decoder context"),
                None,
            )
        }
    };
    unsafe {
        let vst = *(*fmt_ptr).streams.add(vidx as usize);
        let rc = ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*vst).codecpar);
        if rc < 0 {
            return (
                JobResult::error(
                    "invalid_stream",
                    true,
                    format!("copy decoder params failed: {}", av_err_string(rc)),
                ),
                None,
            );
        }
        (*vdec_ctx.as_mut_ptr()).thread_count = 2;
        let open_rc = ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut());
        if open_rc < 0 {
            return (
                JobResult::error(
                    "video_dec_open_failed",
                    true,
                    format!("open video decoder failed: {}", av_err_string(open_rc)),
                ),
                None,
            );
        }
    }

    let duration_ms = if spec.duration_ms > 0 {
        spec.duration_ms
    } else {
        container_dur_ms
    };
    let segments = compute_preview_segments(
        if ifmt.is_seekable() { duration_ms } else { 0 },
        spec.segment_count,
        spec.segment_duration_ms,
    );

    let mut dst_w = if par_w > 0 {
        compute_non_upscaling_width(par_w, par_sar, max_width)
    } else {
        0
    };
    let mut dst_h = if par_w > 0 && par_h > 0 && dst_w > 0 {
        compute_thumbnail_height(par_w, par_h, par_sar, dst_w)
    } else {
        0
    };

    let mut enc_ctx_opt: Option<AvCodecCtx> = None;
    let mut muxer_opt: Option<MemoryMp4Muxer> = None;
    let mut dst_frame_opt: Option<AvFrame> = None;
    let mut scaler = SwsScaler::new();

    let mut dec_pkt = match AvPacket::alloc() {
        Some(p) => p,
        None => return (JobResult::error("oom", false, "alloc AVPacket failed"), None),
    };
    let mut dec_frame = match AvFrame::alloc() {
        Some(f) => f,
        None => return (JobResult::error("oom", false, "alloc AVFrame failed"), None),
    };
    let mut enc_pkt = match AvPacket::alloc() {
        Some(p) => p,
        None => return (JobResult::error("oom", false, "alloc enc AVPacket failed"), None),
    };

    let step_us: i64 = (1_000_000i64 / (fps as i64)).max(1);
    let enc_tb = rational(1, fps);
    let nopts = av_nopts();
    let mut next_out_pts: i64 = 0;
    let mut segments_emitted: u32 = 0;

    for (seg_idx, &(seg_start_ms, seg_dur_ms)) in segments.iter().enumerate() {
        if cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(next_out_pts), None);
        }
        let target_frames = ((seg_dur_ms * (fps as i64)) / 1000).max(1);
        let seg_start_us = start_us + seg_start_ms * 1000;

        if ifmt.is_seekable() && (seg_start_ms > 0 || seg_idx > 0) {
            unsafe {
                let _ = ffi::av_seek_frame(
                    fmt_ptr,
                    -1,
                    seg_start_us,
                    ffi::AVSEEK_FLAG_BACKWARD as c_int,
                );
                ffi::avcodec_flush_buffers(vdec_ctx.as_mut_ptr());
            }
        }

        let mut packets_read = 0usize;
        let mut preroll_skipped = 0usize;
        let mut seg_frames_written: i64 = 0;
        let mut next_sample_us: Option<i64> = None;
        let mut eof_reached = false;

        'seg_loop: while seg_frames_written < target_frames && packets_read < MAX_PACKETS_PER_SEGMENT {
            if cancel.is_canceled_or_shutdown() {
                return (JobResult::canceled(next_out_pts), None);
            }
            dec_pkt.unref();
            let read_rc = if !eof_reached {
                unsafe { ffi::av_read_frame(fmt_ptr, dec_pkt.as_mut_ptr()) }
            } else {
                av_err_eof()
            };

            if read_rc == av_err_eof() {
                if eof_reached {
                    break 'seg_loop;
                }
                eof_reached = true;
                let _ = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), ptr::null()) };
            } else if read_rc < 0 {
                break 'seg_loop;
            } else {
                if unsafe { (*dec_pkt.as_ptr()).stream_index } != vidx {
                    continue;
                }
                packets_read += 1;
                let send_rc =
                    unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), dec_pkt.as_ptr()) };
                if send_rc < 0 && send_rc != av_err_eagain() {
                    continue;
                }
            }

            loop {
                dec_frame.unref();
                let recv_rc = unsafe {
                    ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), dec_frame.as_mut_ptr())
                };
                if recv_rc == av_err_eagain() || recv_rc == av_err_eof() || recv_rc < 0 {
                    break;
                }

                let frame_us = unsafe {
                    let f = &*dec_frame.as_ptr();
                    let raw_pts = if f.best_effort_timestamp != nopts {
                        f.best_effort_timestamp
                    } else {
                        f.pts
                    };
                    if raw_pts != nopts && vtb.den > 0 {
                        Some(ffi::av_rescale_q(raw_pts, vtb, rational(1, 1_000_000)))
                    } else {
                        None
                    }
                };

                if let Some(pts_us) = frame_us {
                    if seg_frames_written == 0
                        && pts_us + step_us < seg_start_us
                        && preroll_skipped < MAX_PREROLL_FRAMES
                    {
                        preroll_skipped += 1;
                        continue;
                    }
                    match next_sample_us {
                        None => {
                            next_sample_us = Some(pts_us + step_us);
                        }
                        Some(want_us) => {
                            if pts_us + (step_us / 3) < want_us {
                                continue;
                            }
                            next_sample_us = Some(pts_us.max(want_us) + step_us);
                        }
                    }
                }

                // Lazily initialize encoder, muxer, and scaled output frame once we have real dims.
                if enc_ctx_opt.is_none() {
                    let (fw, fh, fsar) = unsafe {
                        let f = &*dec_frame.as_ptr();
                        let s = if f.sample_aspect_ratio.num > 0 && f.sample_aspect_ratio.den > 0 {
                            f.sample_aspect_ratio
                        } else {
                            par_sar
                        };
                        (f.width, f.height, s)
                    };
                    if fw <= 0 || fh <= 0 {
                        continue;
                    }
                    if dst_w <= 0 || dst_h <= 0 {
                        dst_w = compute_non_upscaling_width(fw, fsar, max_width);
                        dst_h = compute_thumbnail_height(fw, fh, fsar, dst_w);
                    }
                    let enc = match open_preview_video_encoder(dst_w, dst_h, fps, crf) {
                        Ok(c) => c,
                        Err(res) => return (res, None),
                    };
                    let mux = match MemoryMp4Muxer::new(&enc, fps, max_bytes) {
                        Ok(m) => m,
                        Err(res) => return (res, None),
                    };
                    let mut df = match AvFrame::alloc() {
                        Some(f) => f,
                        None => {
                            return (
                                JobResult::error("oom", false, "alloc preview dst AVFrame failed"),
                                None,
                            )
                        }
                    };
                    unsafe {
                        let ptr = df.as_mut_ptr();
                        (*ptr).width = dst_w;
                        (*ptr).height = dst_h;
                        (*ptr).format = ffi::AV_PIX_FMT_YUV420P as c_int;
                        (*ptr).sample_aspect_ratio = rational(1, 1);
                        (*ptr).colorspace = ffi::AVCOL_SPC_BT709;
                        (*ptr).color_primaries = ffi::AVCOL_PRI_BT709;
                        (*ptr).color_trc = ffi::AVCOL_TRC_BT709;
                        (*ptr).color_range = ffi::AVCOL_RANGE_MPEG;
                        let brc = ffi::av_frame_get_buffer(ptr, 0);
                        if brc < 0 {
                            return (
                                JobResult::error(
                                    "oom",
                                    false,
                                    format!("alloc preview frame buffer failed: {}", av_err_string(brc)),
                                ),
                                None,
                            );
                        }
                    }
                    enc_ctx_opt = Some(enc);
                    muxer_opt = Some(mux);
                    dst_frame_opt = Some(df);
                }

                let enc_ctx = enc_ctx_opt.as_mut().unwrap();
                let muxer = muxer_opt.as_mut().unwrap();
                let dst_frame = dst_frame_opt.as_mut().unwrap();

                let (cs, cr, trc) = unsafe {
                    let f = &*dec_frame.as_ptr();
                    (
                        if f.colorspace != ffi::AVCOL_SPC_UNSPECIFIED {
                            f.colorspace
                        } else {
                            default_cs
                        },
                        if f.color_range != ffi::AVCOL_RANGE_UNSPECIFIED {
                            f.color_range
                        } else {
                            default_cr
                        },
                        if f.color_trc != ffi::AVCOL_TRC_UNSPECIFIED {
                            f.color_trc
                        } else {
                            default_trc
                        },
                    )
                };

                if unsafe { ffi::av_frame_make_writable(dst_frame.as_mut_ptr()) } < 0 {
                    continue;
                }
                if scaler
                    .scale_frame(
                        dec_frame.as_ptr(),
                        dst_frame.as_mut_ptr(),
                        cs,
                        cr,
                        ffi::AVCOL_SPC_BT709,
                        ffi::AVCOL_RANGE_MPEG,
                        ffi::SWS_BICUBIC as c_int,
                    )
                    .is_err()
                {
                    continue;
                }
                unsafe {
                    apply_hdr_sdr_tonemap_yuv420(dst_frame.as_mut_ptr(), trc, false);
                    let df = dst_frame.as_mut_ptr();
                    (*df).pts = next_out_pts;
                    (*df).pict_type = if seg_frames_written == 0 {
                        ffi::AV_PICTURE_TYPE_I
                    } else {
                        ffi::AV_PICTURE_TYPE_NONE
                    };
                }

                let send_enc = unsafe {
                    ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), dst_frame.as_ptr())
                };
                if send_enc < 0 {
                    return (
                        JobResult::error(
                            "encode_failed",
                            true,
                            format!("H.264 send_frame failed: {}", av_err_string(send_enc)),
                        ),
                        None,
                    );
                }
                if let Err(res) = drain_encoder_packets(enc_ctx, &mut enc_pkt, muxer, enc_tb) {
                    return (res, None);
                }

                next_out_pts += 1;
                seg_frames_written += 1;
                if seg_frames_written >= target_frames {
                    break 'seg_loop;
                }
            }
        }

        if seg_frames_written > 0 {
            segments_emitted += 1;
        }
    }

    let (Some(mut enc_ctx), Some(mut muxer)) = (enc_ctx_opt, muxer_opt) else {
        return (
            JobResult::error(
                "invalid_stream",
                true,
                "build_preview_clip decoded zero video frames",
            ),
            None,
        );
    };

    if next_out_pts == 0 {
        return (
            JobResult::error(
                "invalid_stream",
                true,
                "build_preview_clip encoded zero video frames",
            ),
            None,
        );
    }

    // Flush H.264 encoder and finalize MP4 container.
    let _ = unsafe { ffi::avcodec_send_frame(enc_ctx.as_mut_ptr(), ptr::null()) };
    if let Err(res) = drain_encoder_packets(&mut enc_ctx, &mut enc_pkt, &mut muxer, enc_tb) {
        return (res, None);
    }
    let raw_mp4 = match muxer.finish() {
        Ok(b) => b,
        Err(res) => return (res, None),
    };
    let faststart_mp4 = relocate_moov_before_mdat(&raw_mp4);
    if faststart_mp4.len() > max_bytes {
        return (
            JobResult::error(
                "output_too_large",
                true,
                format!(
                    "preview clip {} bytes exceeds max_bytes {}",
                    faststart_mp4.len(),
                    max_bytes
                ),
            ),
            None,
        );
    }

    if let Err(e) = out_file.write_all(&faststart_mp4) {
        if cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(next_out_pts), None);
        }
        return (
            JobResult::error(
                "output_write_failed",
                true,
                format!("failed to write preview MP4: {}", e),
            ),
            None,
        );
    }
    if let Err(e) = out_file.flush() {
        if cancel.is_canceled_or_shutdown() {
            return (JobResult::canceled(next_out_pts), None);
        }
        return (
            JobResult::error(
                "output_write_failed",
                true,
                format!("failed to flush preview MP4: {}", e),
            ),
            None,
        );
    }

    let out_duration_ms = (next_out_pts * 1000) / (fps as i64);
    let output = BuildPreviewClipOutput {
        width: dst_w,
        height: dst_h,
        duration_ms: out_duration_ms,
        segments: segments_emitted,
        frames: next_out_pts as u32,
        bytes_written: faststart_mp4.len() as u64,
    };
    let val = serde_json::to_value(&output).ok();
    (JobResult::success(next_out_pts), val)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs::File;
    use std::process::Command;

    #[test]
    fn compute_preview_segments_scales_with_duration() {
        assert_eq!(compute_preview_segments(0, 0, 0), vec![(0, 6_000)]);
        assert_eq!(compute_preview_segments(4_000, 0, 0), vec![(0, 4_000)]);
        assert_eq!(compute_preview_segments(20_000, 0, 0), vec![(3_000, 6_000)]);
        assert_eq!(
            compute_preview_segments(60_000, 0, 0),
            vec![(9_000, 2_000), (25_200, 2_000), (42_000, 2_000)]
        );
        let long_segs = compute_preview_segments(300_000, 0, 0);
        assert_eq!(long_segs.len(), 4);
        assert_eq!(long_segs[0], (45_000, 1_800));
        assert_eq!(long_segs[3], (240_000, 1_800));
    }

    fn make_box(kind: &[u8; 4], payload: &[u8]) -> Vec<u8> {
        let mut out = Vec::with_capacity(8 + payload.len());
        out.extend_from_slice(&((8 + payload.len()) as u32).to_be_bytes());
        out.extend_from_slice(kind);
        out.extend_from_slice(payload);
        out
    }

    #[test]
    fn relocate_moov_before_mdat_moves_moov_and_shifts_stco() {
        let ftyp = make_box(b"ftyp", b"isom\0\0\x02\0isom");
        let mdat_payload = vec![0xABu8; 64];
        let mdat = make_box(b"mdat", &mdat_payload);

        let orig_chunk_offset = (ftyp.len() + 8) as u32;
        let mut stco_payload = Vec::new();
        stco_payload.extend_from_slice(&[0u8; 4]); // version + flags
        stco_payload.extend_from_slice(&1u32.to_be_bytes()); // entry_count
        stco_payload.extend_from_slice(&orig_chunk_offset.to_be_bytes());
        let stco = make_box(b"stco", &stco_payload);
        let stbl = make_box(b"stbl", &stco);
        let minf = make_box(b"minf", &stbl);
        let mdia = make_box(b"mdia", &minf);
        let trak = make_box(b"trak", &mdia);
        let moov = make_box(b"moov", &trak);

        let mut raw = Vec::new();
        raw.extend_from_slice(&ftyp);
        raw.extend_from_slice(&mdat);
        raw.extend_from_slice(&moov);

        let fast = relocate_moov_before_mdat(&raw);
        assert_eq!(fast.len(), raw.len());

        // Top-level order must now be ftyp -> moov -> mdat.
        let (k0, _, e0) = parse_box_header(&fast, 0).unwrap();
        let (k1, _, e1) = parse_box_header(&fast, e0).unwrap();
        let (k2, _, e2) = parse_box_header(&fast, e1).unwrap();
        assert_eq!(&k0, b"ftyp");
        assert_eq!(&k1, b"moov");
        assert_eq!(&k2, b"mdat");
        assert_eq!(e2, fast.len());

        // Verify stco chunk offset was shifted by moov.len().
        let stco_pos = fast.windows(4).position(|w| w == b"stco").unwrap();
        let patched = u32::from_be_bytes(fast[stco_pos + 12..stco_pos + 16].try_into().unwrap());
        assert_eq!(patched, orig_chunk_offset + moov.len() as u32);
    }

    #[test]
    fn build_preview_clip_produces_valid_faststart_h264_mp4() {
        let Ok(enc_out) = Command::new("ffmpeg").args(["-hide_banner", "-encoders"]).output() else {
            return;
        };
        if !enc_out.status.success() {
            return;
        }
        let enc_txt = String::from_utf8_lossy(&enc_out.stdout);
        let enc_args: Vec<&str> = if enc_txt.contains(" libx264 ") {
            vec!["-c:v", "libx264", "-preset", "ultrafast", "-g", "24"]
        } else if enc_txt.contains(" libvpx-vp9 ") {
            vec!["-c:v", "libvpx-vp9", "-speed", "8", "-g", "24"]
        } else {
            return;
        };

        let dir = std::env::temp_dir().join(format!(
            "goby-preview-clip-test-{}",
            std::process::id()
        ));
        let _ = std::fs::create_dir_all(&dir);
        let src_mp4 = dir.join("source_36s.mp4");
        let dst_mp4 = dir.join("preview.mp4");

        let status = Command::new("ffmpeg")
            .args([
                "-y",
                "-f",
                "lavfi",
                "-i",
                "testsrc2=s=640x360:d=36:r=24",
            ])
            .args(&enc_args)
            .args([
                "-pix_fmt",
                "yuv420p",
                "-movflags",
                "+faststart",
            ])
            .arg(&src_mp4)
            .output()
            .expect("generate 36s test mp4");
        assert!(
            status.status.success(),
            "ffmpeg failed: {}",
            String::from_utf8_lossy(&status.stderr)
        );

        let in_file = File::open(&src_mp4).expect("open source mp4");
        let out_file = File::create(&dst_mp4).expect("create preview mp4");
        let mut job_out = JobOutput::File(out_file);
        let cancel = Arc::new(CancelState::new());
        let spec = BuildPreviewClipSpec {
            job_id: "test-preview".into(),
            input_mode: String::new(),
            input_url: String::new(),
            input_format: String::new(),
            duration_ms: 36_000,
            max_width: 1280,
            fps: 24,
            segment_count: 0,
            segment_duration_ms: 0,
            crf: 28,
            max_bytes: 12 * 1024 * 1024,
        };
        let (res, val) =
            run_build_preview_clip(&spec, Some(JobInput::File(in_file)), &mut job_out, &cancel);
        assert!(res.ok, "build_preview_clip failed: {:?}", res);

        let meta: BuildPreviewClipOutput =
            serde_json::from_value(val.expect("expected result metadata")).expect("decode output");
        assert_eq!(meta.width, 640);
        assert_eq!(meta.height, 360);
        assert_eq!(meta.segments, 3);
        assert!(meta.frames >= 120, "expected ~144 frames, got {}", meta.frames);
        assert!(meta.duration_ms >= 5_000 && meta.duration_ms <= 7_000);

        let bytes = std::fs::read(&dst_mp4).expect("read preview mp4");
        assert_eq!(bytes.len() as u64, meta.bytes_written);
        assert!(bytes.len() > 8192);

        // Verify genuine faststart box ordering: ftyp -> moov before mdat.
        let mut pos = 0usize;
        let mut moov_pos = None;
        let mut mdat_pos = None;
        while pos < bytes.len() {
            let (kind, _, end) = parse_box_header(&bytes, pos).expect("valid mp4 box");
            if &kind == b"moov" {
                moov_pos = Some(pos);
            } else if &kind == b"mdat" {
                mdat_pos = Some(pos);
            }
            pos = end;
        }
        assert!(
            moov_pos.is_some() && mdat_pos.is_some() && moov_pos.unwrap() < mdat_pos.unwrap(),
            "expected faststart MP4 with moov ({:?}) before mdat ({:?})",
            moov_pos,
            mdat_pos
        );

        // Verify the produced MP4 probes cleanly with goby-cpu-jobs' own prober.
        let probe_in = File::open(&dst_mp4).expect("reopen preview mp4");
        let probe_spec = goby_helper_wire::ProbeSpec {
            job_id: "verify-preview".into(),
            input_url: String::new(),
            input_format: String::new(),
            scan_reorder_depth: false,
            extract_attachments: false,
            head_only: false,
            known_file_size: bytes.len() as i64,
        };
        let (pres, pval) =
            crate::probe::run_probe(&probe_spec, Some(JobInput::File(probe_in)), None, &cancel);
        assert!(pres.ok, "probe preview mp4 failed: {:?}", pres);
        let probed: goby_helper_wire::ProbeResult =
            serde_json::from_value(pval.expect("probe result")).expect("decode probe");
        assert_eq!(probed.streams.len(), 1, "preview must be video-only muted");
        assert!(
            probed.streams[0].codec == "h264" || probed.streams[0].codec == "vp9",
            "expected h264 or vp9 preview codec, got {}",
            probed.streams[0].codec
        );
        assert_eq!(probed.streams[0].width, 640);
        assert_eq!(probed.streams[0].height, 360);

        let _ = std::fs::remove_dir_all(&dir);
    }
}
