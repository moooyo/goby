use std::ffi::{c_int, c_void};
use std::fs::File;
use std::io::{self, Write};
use std::ptr;
use std::sync::Arc;

use serde::{Deserialize, Deserializer};

use goby_helper_wire::{CancelState, JobResult, JobStartPayload, WireError};
use goby_libav::{
    av_err_eagain, av_err_eof, av_err_string, av_nopts, ffi, rational, to_cstring, AvCodecCtx,
    AvFilterGraph, AvFormatInput, AvFrame, AvPacket,
};

/// 8-byte Roku / Emby / Jellyfin BIF v0 file signature.
pub const BIF_MAGIC: [u8; 8] = [0x89, 0x42, 0x49, 0x46, 0x0d, 0x0a, 0x1a, 0x0a];

/// Fixed 64-byte BIF v0 header size.
pub const BIF_HEADER_SIZE: usize = 64;

/// Fixed 8-byte (timestamp, offset) index table entry size.
pub const BIF_INDEX_ENTRY_SIZE: usize = 8;

/// Index terminator sentinel carrying the final end-of-last-frame byte offset.
pub const BIF_SENTINEL_TIMESTAMP: u32 = 0xFFFF_FFFF;

const DEFAULT_INTERVAL_MS: i64 = 10_000;
const MIN_INTERVAL_MS: i64 = 1_000;
const MAX_INTERVAL_MS: i64 = 600_000;
const DEFAULT_WIDTH: i32 = 320;
const DEFAULT_MAX_FRAMES: i32 = 720;
const MAX_ALLOWED_FRAMES: i32 = 10_000;
const MAX_SINGLE_FRAME_BYTES: usize = 512 * 1024;
const MAX_ARCHIVE_BYTES: usize = 32 * 1024 * 1024;
const MAX_PACKETS_PER_SEEK: usize = 2048;

/// Matches FFmpeg's `#define FF_QP2LAMBDA 118` (not included in bindgen allowlist).
const QP2LAMBDA: c_int = 118;
const MJPEG_QSCALE: c_int = 8;

fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq, Eq)]
pub struct BuildBifSpec {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub job_id: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_url: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub input_format: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub interval_ms: i64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub width: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub max_frames: i32,
}

pub fn parse_build_bif_spec(spec: serde_json::Value) -> Result<BuildBifSpec, WireError> {
    if spec.is_null() {
        return Err(WireError::Io(io::Error::new(
            io::ErrorKind::InvalidData,
            "empty build_bif spec",
        )));
    }
    Ok(serde_json::from_value(spec)?)
}

/// Encodes JPEG thumbnail frames into a spec-compliant Roku BIF v0 binary archive
/// matching `internal/kernel/bif/bif.go` byte-for-byte.
pub fn encode_bif_v0<W: Write>(
    w: &mut W,
    interval_ms: u32,
    frames: &[Vec<u8>],
) -> io::Result<()> {
    let eff_interval = if interval_ms == 0 { 1000 } else { interval_ms };
    let index_bytes = (frames.len() as u64 + 1) * (BIF_INDEX_ENTRY_SIZE as u64);
    let mut cur_offset = (BIF_HEADER_SIZE as u64) + index_bytes;
    let mut offsets = Vec::with_capacity(frames.len() + 1);

    for frame in frames {
        if cur_offset > (u32::MAX as u64) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "bif archive offset exceeds uint32",
            ));
        }
        offsets.push(cur_offset as u32);
        let next = cur_offset
            .checked_add(frame.len() as u64)
            .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidInput, "bif size overflow"))?;
        if next > (u32::MAX as u64) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "bif total size exceeds uint32",
            ));
        }
        cur_offset = next;
    }
    offsets.push(cur_offset as u32);

    // 64-byte header: 8B magic, 4B LE version(0), 4B LE count, 4B LE interval_ms, 44B reserved.
    let mut hdr = [0u8; BIF_HEADER_SIZE];
    hdr[0..8].copy_from_slice(&BIF_MAGIC);
    hdr[8..12].copy_from_slice(&0u32.to_le_bytes());
    hdr[12..16].copy_from_slice(&(frames.len() as u32).to_le_bytes());
    hdr[16..20].copy_from_slice(&eff_interval.to_le_bytes());
    w.write_all(&hdr)?;

    // (N + 1) * 8B index table + sentinel.
    let mut idx_buf = Vec::with_capacity(index_bytes as usize);
    for (i, &off) in offsets.iter().take(frames.len()).enumerate() {
        idx_buf.extend_from_slice(&(i as u32).to_le_bytes());
        idx_buf.extend_from_slice(&off.to_le_bytes());
    }
    idx_buf.extend_from_slice(&BIF_SENTINEL_TIMESTAMP.to_le_bytes());
    idx_buf.extend_from_slice(&offsets[frames.len()].to_le_bytes());
    w.write_all(&idx_buf)?;

    // Concatenated JPEG payloads.
    for frame in frames {
        if !frame.is_empty() {
            w.write_all(frame)?;
        }
    }
    Ok(())
}

struct ThumbnailPipeline {
    _graph: AvFilterGraph,
    src_ctx: *mut ffi::AVFilterContext,
    sink_ctx: *mut ffi::AVFilterContext,
    enc_ctx: AvCodecCtx,
    filt_frame: AvFrame,
    enc_pkt: AvPacket,
    next_pts: i64,
}

impl ThumbnailPipeline {
    fn init(
        first_frame: *const ffi::AVFrame,
        in_vstream: *const ffi::AVStream,
        target_width: i32,
    ) -> Result<Self, JobResult> {
        let (frame_w, frame_h, frame_fmt, frame_sar, color_space, color_range) = unsafe {
            let f = &*first_frame;
            let par = &*(*in_vstream).codecpar;
            (
                f.width,
                f.height,
                f.format,
                f.sample_aspect_ratio,
                if f.colorspace != ffi::AVCOL_SPC_UNSPECIFIED {
                    f.colorspace
                } else {
                    par.color_space
                },
                if f.color_range != ffi::AVCOL_RANGE_UNSPECIFIED {
                    f.color_range
                } else {
                    par.color_range
                },
            )
        };

        let mut graph = AvFilterGraph::alloc()
            .ok_or_else(|| JobResult::error("oom", false, "failed to allocate AVFilterGraph"))?;
        unsafe {
            (*graph.as_mut_ptr()).nb_threads = 1;
        }

        let buf_name = to_cstring("buffer").unwrap();
        let sink_name = to_cstring("buffersink").unwrap();
        let buffersrc = unsafe { ffi::avfilter_get_by_name(buf_name.as_ptr()) };
        let buffersink = unsafe { ffi::avfilter_get_by_name(sink_name.as_ptr()) };
        if buffersrc.is_null() || buffersink.is_null() {
            return Err(JobResult::error(
                "filter_init_failed",
                true,
                "buffer/buffersink filters unavailable",
            ));
        }

        let in_label = to_cstring("in").unwrap();
        let out_label = to_cstring("out").unwrap();
        let src_ctx = unsafe {
            ffi::avfilter_graph_alloc_filter(graph.as_mut_ptr(), buffersrc, in_label.as_ptr())
        };
        if src_ctx.is_null() {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to alloc buffer filter",
            ));
        }

        let par = unsafe { ffi::av_buffersrc_parameters_alloc() };
        if par.is_null() {
            return Err(JobResult::error(
                "oom",
                false,
                "failed to alloc AVBufferSrcParameters",
            ));
        }
        let set_err = unsafe {
            (*par).format = frame_fmt;
            (*par).time_base = rational(1, 25);
            (*par).width = frame_w;
            (*par).height = frame_h;
            (*par).sample_aspect_ratio = frame_sar;
            (*par).frame_rate = rational(25, 1);
            ffi::goby_buffersrc_set_color(par, color_space, color_range);
            let rc = ffi::av_buffersrc_parameters_set(src_ctx, par);
            ffi::av_free(par as *mut c_void);
            rc
        };
        if set_err < 0 {
            return Err(JobResult::error(
                "filter_init_failed",
                true,
                format!("buffersrc_parameters_set failed: {}", av_err_string(set_err)),
            ));
        }

        let init_err = unsafe { ffi::avfilter_init_str(src_ctx, ptr::null()) };
        if init_err < 0 {
            return Err(JobResult::error(
                "filter_init_failed",
                true,
                format!("buffersrc init failed: {}", av_err_string(init_err)),
            ));
        }

        let mut sink_ctx: *mut ffi::AVFilterContext = ptr::null_mut();
        let sink_err = unsafe {
            ffi::avfilter_graph_create_filter(
                &mut sink_ctx,
                buffersink,
                out_label.as_ptr(),
                ptr::null(),
                ptr::null_mut(),
                graph.as_mut_ptr(),
            )
        };
        if sink_err < 0 {
            return Err(JobResult::error(
                "filter_init_failed",
                true,
                format!("buffersink create failed: {}", av_err_string(sink_err)),
            ));
        }

        let mut outputs = unsafe { ffi::avfilter_inout_alloc() };
        let mut inputs = unsafe { ffi::avfilter_inout_alloc() };
        if outputs.is_null() || inputs.is_null() {
            unsafe {
                ffi::avfilter_inout_free(&mut outputs);
                ffi::avfilter_inout_free(&mut inputs);
            }
            return Err(JobResult::error(
                "oom",
                false,
                "failed to alloc AVFilterInOut",
            ));
        }
        unsafe {
            (*outputs).name = ffi::av_strdup(in_label.as_ptr());
            (*outputs).filter_ctx = src_ctx;
            (*outputs).pad_idx = 0;
            (*outputs).next = ptr::null_mut();

            (*inputs).name = ffi::av_strdup(out_label.as_ptr());
            (*inputs).filter_ctx = sink_ctx;
            (*inputs).pad_idx = 0;
            (*inputs).next = ptr::null_mut();
        }
        if unsafe { (*outputs).name.is_null() || (*inputs).name.is_null() } {
            unsafe {
                ffi::avfilter_inout_free(&mut inputs);
                ffi::avfilter_inout_free(&mut outputs);
            }
            return Err(JobResult::error(
                "oom",
                false,
                "failed to duplicate filter pad names",
            ));
        }

        let filter_descr = format!(
            "scale=w={}:h=-2:flags=fast_bilinear,format=yuvj420p",
            target_width
        );
        let descr_cstr = to_cstring(&filter_descr).unwrap();
        let parse_err = unsafe {
            ffi::avfilter_graph_parse_ptr(
                graph.as_mut_ptr(),
                descr_cstr.as_ptr(),
                &mut inputs,
                &mut outputs,
                ptr::null_mut(),
            )
        };
        unsafe {
            ffi::avfilter_inout_free(&mut inputs);
            ffi::avfilter_inout_free(&mut outputs);
        }
        if parse_err < 0 {
            return Err(JobResult::error(
                "filter_init_failed",
                true,
                format!(
                    "thumbnail filter graph '{}' parse failed: {}",
                    filter_descr,
                    av_err_string(parse_err)
                ),
            ));
        }

        let cfg_err = unsafe { ffi::avfilter_graph_config(graph.as_mut_ptr(), ptr::null_mut()) };
        if cfg_err < 0 {
            return Err(JobResult::error(
                "filter_init_failed",
                true,
                format!(
                    "thumbnail filter graph '{}' config failed: {}",
                    filter_descr,
                    av_err_string(cfg_err)
                ),
            ));
        }

        let mjpeg = unsafe { ffi::avcodec_find_encoder(ffi::AV_CODEC_ID_MJPEG) };
        if mjpeg.is_null() {
            return Err(JobResult::error(
                "unsupported",
                true,
                "MJPEG encoder not compiled into libavcodec",
            ));
        }

        let mut enc_ctx = AvCodecCtx::alloc(mjpeg).ok_or_else(|| {
            JobResult::error("oom", false, "failed to alloc MJPEG encoder context")
        })?;
        unsafe {
            let ctx = enc_ctx.as_mut_ptr();
            (*ctx).width = ffi::av_buffersink_get_w(sink_ctx);
            (*ctx).height = ffi::av_buffersink_get_h(sink_ctx);
            (*ctx).pix_fmt = ffi::av_buffersink_get_format(sink_ctx) as ffi::AVPixelFormat;
            (*ctx).sample_aspect_ratio = ffi::av_buffersink_get_sample_aspect_ratio(sink_ctx);
            (*ctx).color_range = ffi::AVCOL_RANGE_JPEG;
            (*ctx).time_base = rational(1, 25);
            (*ctx).flags |= ffi::AV_CODEC_FLAG_QSCALE as c_int;
            (*ctx).global_quality = MJPEG_QSCALE * QP2LAMBDA;
            (*ctx).thread_count = 1;
        }
        let open_err = unsafe { ffi::avcodec_open2(enc_ctx.as_mut_ptr(), mjpeg, ptr::null_mut()) };
        if open_err < 0 {
            return Err(JobResult::error(
                "mjpeg_open_failed",
                true,
                format!("open MJPEG encoder failed: {}", av_err_string(open_err)),
            ));
        }

        let filt_frame = AvFrame::alloc()
            .ok_or_else(|| JobResult::error("oom", false, "failed to allocate filter AVFrame"))?;
        let enc_pkt = AvPacket::alloc()
            .ok_or_else(|| JobResult::error("oom", false, "failed to allocate encoder AVPacket"))?;

        Ok(Self {
            _graph: graph,
            src_ctx,
            sink_ctx,
            enc_ctx,
            filt_frame,
            enc_pkt,
            next_pts: 0,
        })
    }

    fn encode_frame(&mut self, decoded: *mut ffi::AVFrame) -> Option<Vec<u8>> {
        let pts = self.next_pts;
        self.next_pts += 1;

        unsafe {
            (*decoded).pts = pts;
            (*decoded).pict_type = ffi::AV_PICTURE_TYPE_NONE;
        }
        let push_err = unsafe {
            ffi::av_buffersrc_add_frame_flags(
                self.src_ctx,
                decoded,
                (ffi::AV_BUFFERSRC_FLAG_KEEP_REF | ffi::AV_BUFFERSRC_FLAG_PUSH) as c_int,
            )
        };
        if push_err < 0 {
            return None;
        }

        let mut jpeg_out: Option<Vec<u8>> = None;
        loop {
            self.filt_frame.unref();
            let pull_err =
                unsafe { ffi::av_buffersink_get_frame(self.sink_ctx, self.filt_frame.as_mut_ptr()) };
            if pull_err == av_err_eagain() || pull_err == av_err_eof() || pull_err < 0 {
                break;
            }

            unsafe {
                let f = self.filt_frame.as_mut_ptr();
                (*f).pts = pts;
                (*f).quality = MJPEG_QSCALE * QP2LAMBDA;
                (*f).pict_type = ffi::AV_PICTURE_TYPE_NONE;
            }
            let send_err = unsafe {
                ffi::avcodec_send_frame(self.enc_ctx.as_mut_ptr(), self.filt_frame.as_ptr())
            };
            self.filt_frame.unref();
            if send_err < 0 {
                continue;
            }

            loop {
                self.enc_pkt.unref();
                let recv_err = unsafe {
                    ffi::avcodec_receive_packet(self.enc_ctx.as_mut_ptr(), self.enc_pkt.as_mut_ptr())
                };
                if recv_err == av_err_eagain() || recv_err == av_err_eof() || recv_err < 0 {
                    break;
                }
                let (data_ptr, size) = unsafe {
                    let p = &*self.enc_pkt.as_ptr();
                    (p.data, p.size)
                };
                if !data_ptr.is_null() && size > 0 && (size as usize) <= MAX_SINGLE_FRAME_BYTES {
                    let slice = unsafe { std::slice::from_raw_parts(data_ptr, size as usize) };
                    jpeg_out = Some(slice.to_vec());
                }
                self.enc_pkt.unref();
            }
        }
        jpeg_out
    }
}

fn decode_next_keyframe(
    fmt: *mut ffi::AVFormatContext,
    vidx: c_int,
    vdec_ctx: *mut ffi::AVCodecContext,
    pkt: &mut AvPacket,
    frame: &mut AvFrame,
    cancel: &CancelState,
) -> Option<bool> {
    let mut packets_seen = 0usize;
    let mut sent_any = false;

    while packets_seen < MAX_PACKETS_PER_SEEK {
        if cancel.is_canceled_or_shutdown() {
            return None;
        }
        pkt.unref();
        let rc = unsafe { ffi::av_read_frame(fmt, pkt.as_mut_ptr()) };
        if rc < 0 {
            break;
        }
        packets_seen += 1;
        if unsafe { (*pkt.as_ptr()).stream_index } != vidx {
            continue;
        }

        loop {
            let send_rc = unsafe { ffi::avcodec_send_packet(vdec_ctx, pkt.as_ptr()) };
            let resend = send_rc == av_err_eagain();
            if send_rc < 0 && !resend {
                pkt.unref();
                break;
            }
            if !resend {
                pkt.unref();
                sent_any = true;
            }

            frame.unref();
            let recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ctx, frame.as_mut_ptr()) };
            if recv_rc == 0 {
                pkt.unref();
                return Some(true);
            }
            if !resend || recv_rc < 0 {
                pkt.unref();
                break;
            }
        }
    }

    if sent_any {
        // Flush decoder to retrieve any buffered keyframe at end of stream.
        let _ = unsafe { ffi::avcodec_send_packet(vdec_ctx, ptr::null()) };
        frame.unref();
        let recv_rc = unsafe { ffi::avcodec_receive_frame(vdec_ctx, frame.as_mut_ptr()) };
        if recv_rc == 0 {
            return Some(true);
        }
    }
    Some(false)
}

/// Generates a complete Roku BIF v0 trickplay archive from `in_file` (or `spec.input_url`)
/// using keyframe-only software decode (`AVDISCARD_NONKEY`), libavfilter downscale,
/// and MJPEG encoding, writing the BIF binary directly to `out_file`.
pub fn run_build_bif(
    spec: &BuildBifSpec,
    in_file: Option<File>,
    mut out_file: File,
    cancel: &Arc<CancelState>,
) -> JobResult {
    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(0);
    }

    let interval_ms = if spec.interval_ms <= 0 {
        DEFAULT_INTERVAL_MS
    } else {
        spec.interval_ms.clamp(MIN_INTERVAL_MS, MAX_INTERVAL_MS)
    };
    let width = if spec.width <= 0 {
        DEFAULT_WIDTH
    } else {
        (spec.width.clamp(64, 1920)) & !1
    };
    let max_frames = if spec.max_frames <= 0 {
        DEFAULT_MAX_FRAMES
    } else {
        spec.max_frames.clamp(1, MAX_ALLOWED_FRAMES)
    };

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

    let mut ifmt = match AvFormatInput::open(&open_job, in_file, cancel) {
        Ok(i) => i,
        Err(res) => return res,
    };

    let fmt_ptr = ifmt.as_mut_ptr();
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
        return JobResult::error(
            "invalid_stream",
            true,
            "no video stream found for BIF generation",
        );
    }

    // Discard all non-video streams to avoid unnecessary demux allocations.
    for i in 0..nb_streams {
        if i as c_int != vidx {
            let st = unsafe { *(*fmt_ptr).streams.add(i as usize) };
            if !st.is_null() {
                unsafe {
                    (*st).discard = ffi::AVDISCARD_ALL;
                }
            }
        }
    }

    let in_vstream = unsafe { *(*fmt_ptr).streams.add(vidx as usize) };
    let vdec_id = unsafe { (*(*in_vstream).codecpar).codec_id };
    let vdec = unsafe { ffi::avcodec_find_decoder(vdec_id) };
    if vdec.is_null() {
        return JobResult::error(
            "unsupported",
            true,
            format!("video decoder not found for codec_id {}", vdec_id as i32),
        );
    }

    let mut vdec_ctx = match AvCodecCtx::alloc(vdec) {
        Some(c) => c,
        None => return JobResult::error("oom", false, "failed to alloc video decoder context"),
    };
    let par_err = unsafe {
        ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar)
    };
    if par_err < 0 {
        return JobResult::error(
            "video_dec_init_failed",
            true,
            format!("parameters_to_context failed: {}", av_err_string(par_err)),
        );
    }
    unsafe {
        let ctx = vdec_ctx.as_mut_ptr();
        // Ultra-fast keyframe-only decode for trickplay thumbnails.
        (*ctx).skip_frame = ffi::AVDISCARD_NONKEY;
        // Frame threading otherwise decodes ahead into the next GOP to
        // release one thumbnail, only to discard it on the following seek.
        (*ctx).thread_count = if ifmt.is_seekable() { 1 } else { 2 };
    }

    let open_err = unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
    if open_err < 0 {
        return JobResult::error(
            "video_dec_open_failed",
            true,
            format!("open video decoder failed: {}", av_err_string(open_err)),
        );
    }

    let Some(mut pkt) = AvPacket::alloc() else {
        return JobResult::error("oom", false, "failed to allocate AVPacket");
    };
    let Some(mut frame) = AvFrame::alloc() else {
        return JobResult::error("oom", false, "failed to allocate AVFrame");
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
            let st_tb = (*in_vstream).time_base;
            if st_dur > 0 && st_dur != nopts && st_tb.den > 0 {
                ffi::av_rescale_q(st_dur, st_tb, rational(1, 1000))
            } else {
                0
            }
        }
    };

    let mut pipeline: Option<ThumbnailPipeline> = None;
    let mut frames: Vec<Vec<u8>> = Vec::new();
    let mut total_bytes: usize = 0;

    if ifmt.is_seekable() && duration_ms > 0 {
        let num_targets = ((duration_ms / interval_ms) + 1)
            .max(1)
            .min(max_frames as i64);

        for idx in 0..num_targets {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(frames.len() as i64);
            }
            let target_ms = idx * interval_ms;
            if idx > 0 {
                unsafe {
                    let _ = ffi::av_seek_frame(
                        fmt_ptr,
                        -1,
                        start_us + target_ms * 1000,
                        ffi::AVSEEK_FLAG_BACKWARD as c_int,
                    );
                    ffi::avcodec_flush_buffers(vdec_ctx.as_mut_ptr());
                }
            }

            match decode_next_keyframe(
                fmt_ptr,
                vidx,
                vdec_ctx.as_mut_ptr(),
                &mut pkt,
                &mut frame,
                cancel,
            ) {
                None => return JobResult::canceled(frames.len() as i64),
                Some(false) => {
                    if idx == 0 {
                        break;
                    }
                    continue;
                }
                Some(true) => {}
            }

            if pipeline.is_none() {
                match ThumbnailPipeline::init(frame.as_ptr(), in_vstream, width) {
                    Ok(p) => pipeline = Some(p),
                    Err(res) => return res,
                }
            }

            if let Some(ref mut pipe) = pipeline {
                if let Some(jpeg) = pipe.encode_frame(frame.as_mut_ptr()) {
                    if total_bytes.saturating_add(jpeg.len()) > MAX_ARCHIVE_BYTES {
                        break;
                    }
                    total_bytes += jpeg.len();
                    frames.push(jpeg);
                }
            }
            frame.unref();
        }
    } else {
        // Sequential fallback for non-seekable streams or containers without duration metadata.
        let st_tb = unsafe { (*in_vstream).time_base };
        let ms_tb = rational(1, 1000);
        let mut next_target_ms: i64 = 0;

        loop {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(frames.len() as i64);
            }
            if frames.len() >= max_frames as usize {
                break;
            }
            pkt.unref();
            let rc = unsafe { ffi::av_read_frame(fmt_ptr, pkt.as_mut_ptr()) };
            if rc < 0 {
                break;
            }
            if unsafe { (*pkt.as_ptr()).stream_index } != vidx {
                continue;
            }
            loop {
                let send_rc =
                    unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), pkt.as_ptr()) };
                let resend = send_rc == av_err_eagain();
                if send_rc < 0 && !resend {
                    pkt.unref();
                    break;
                }
                if !resend {
                    pkt.unref();
                }

                let mut got_frame = false;
                loop {
                    frame.unref();
                    let recv_rc = unsafe {
                        ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), frame.as_mut_ptr())
                    };
                    if recv_rc == av_err_eagain() || recv_rc == av_err_eof() || recv_rc < 0 {
                        break;
                    }
                    got_frame = true;
                    let raw_pts = unsafe { (*frame.as_ptr()).best_effort_timestamp };
                    let pts_ms = if raw_pts != nopts && st_tb.den > 0 {
                        unsafe { ffi::av_rescale_q(raw_pts, st_tb, ms_tb) }.max(0)
                    } else {
                        next_target_ms
                    };
                    if pts_ms < next_target_ms {
                        continue;
                    }

                    if pipeline.is_none() {
                        match ThumbnailPipeline::init(frame.as_ptr(), in_vstream, width) {
                            Ok(p) => pipeline = Some(p),
                            Err(res) => return res,
                        }
                    }
                    if let Some(ref mut pipe) = pipeline {
                        if let Some(jpeg) = pipe.encode_frame(frame.as_mut_ptr()) {
                            if total_bytes.saturating_add(jpeg.len()) > MAX_ARCHIVE_BYTES {
                                next_target_ms = i64::MAX;
                                break;
                            }
                            total_bytes += jpeg.len();
                            frames.push(jpeg);
                            next_target_ms = pts_ms.saturating_add(interval_ms);
                        }
                    }
                }
                if !resend || !got_frame || next_target_ms == i64::MAX {
                    pkt.unref();
                    break;
                }
            }
            if next_target_ms == i64::MAX {
                break;
            }
        }
    }

    if let Err(e) = encode_bif_v0(&mut out_file, interval_ms as u32, &frames) {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(frames.len() as i64);
        }
        return JobResult::error(
            "output_write_failed",
            true,
            format!("failed to write BIF archive: {}", e),
        );
    }
    if let Err(e) = out_file.flush() {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(frames.len() as i64);
        }
        return JobResult::error(
            "output_write_failed",
            true,
            format!("failed to flush BIF archive: {}", e),
        );
    }

    JobResult::success(frames.len() as i64)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn encode_bif_v0_layout_matches_roku_spec_byte_for_byte() {
        let f0 = vec![0xFF, 0xD8, 0x01, 0xFF, 0xD9];
        let f1 = vec![0xFF, 0xD8, 0x02, 0x03, 0xFF, 0xD9];
        let mut out = Vec::new();
        encode_bif_v0(&mut out, 10_000, &[f0.clone(), f1.clone()]).unwrap();

        // Header: 64 bytes
        let index_size = (2 + 1) * 8; // 24 bytes
        let off0 = (64 + index_size) as u32; // 88
        let off1 = off0 + f0.len() as u32; // 93
        let off_end = off1 + f1.len() as u32; // 99

        assert_eq!(out.len(), off_end as usize);
        assert_eq!(&out[0..8], &BIF_MAGIC);
        assert_eq!(u32::from_le_bytes(out[8..12].try_into().unwrap()), 0);
        assert_eq!(u32::from_le_bytes(out[12..16].try_into().unwrap()), 2);
        assert_eq!(u32::from_le_bytes(out[16..20].try_into().unwrap()), 10_000);
        assert!(out[20..64].iter().all(|&b| b == 0));

        // Index entry 0
        assert_eq!(u32::from_le_bytes(out[64..68].try_into().unwrap()), 0);
        assert_eq!(u32::from_le_bytes(out[68..72].try_into().unwrap()), off0);
        // Index entry 1
        assert_eq!(u32::from_le_bytes(out[72..76].try_into().unwrap()), 1);
        assert_eq!(u32::from_le_bytes(out[76..80].try_into().unwrap()), off1);
        // Sentinel entry
        assert_eq!(
            u32::from_le_bytes(out[80..84].try_into().unwrap()),
            BIF_SENTINEL_TIMESTAMP
        );
        assert_eq!(u32::from_le_bytes(out[84..88].try_into().unwrap()), off_end);

        // Payloads
        assert_eq!(&out[off0 as usize..off1 as usize], f0.as_slice());
        assert_eq!(&out[off1 as usize..off_end as usize], f1.as_slice());
    }

    #[test]
    fn encode_bif_v0_empty_and_default_interval() {
        let mut out = Vec::new();
        encode_bif_v0(&mut out, 0, &[]).unwrap();

        assert_eq!(out.len(), 64 + 8);
        assert_eq!(&out[0..8], &BIF_MAGIC);
        assert_eq!(u32::from_le_bytes(out[12..16].try_into().unwrap()), 0);
        assert_eq!(u32::from_le_bytes(out[16..20].try_into().unwrap()), 1000);
        assert_eq!(
            u32::from_le_bytes(out[64..68].try_into().unwrap()),
            BIF_SENTINEL_TIMESTAMP
        );
        assert_eq!(u32::from_le_bytes(out[68..72].try_into().unwrap()), 72);
    }
}
