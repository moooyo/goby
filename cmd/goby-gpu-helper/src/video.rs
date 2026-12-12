use std::ffi::{c_int, c_void, CStr};
use std::fs::File;
use std::ptr;
use std::sync::Arc;

use crate::audio::AudioPipe;
use crate::av::{
    av_err_eagain, av_err_eof, av_err_exit, av_err_string, av_inv_q, av_nopts, ffi, mktag_hvc1,
    pix_fmt_name, rational, to_cstring, AvCodecCtx, AvDict, AvFilterGraph, AvFormatInput,
    AvFormatOutput, AvFrame, AvPacket, CancelState,
};
use crate::hw::{
    hw_get_format, is_hw_backend_name, parse_hw_backend_type, CachedVideoGraph, HwDecodeOpaque,
    PersistentHwState, VideoGraphKey,
};
use crate::session::{CachedStreamSession, StreamSessionKey};
use crate::wire::{JobResult, JobStartPayload};

pub fn is_hdr_source(hdr: &str) -> bool {
    !hdr.is_empty() && !hdr.eq_ignore_ascii_case("none") && !hdr.eq_ignore_ascii_case("sdr")
}

pub fn is_dolby_vision_source(hdr: &str) -> bool {
    hdr.eq_ignore_ascii_case("dolbyvision")
        || hdr.eq_ignore_ascii_case("dolby_vision")
        || hdr.eq_ignore_ascii_case("dovi")
        || hdr.eq_ignore_ascii_case("dv")
}

pub fn is_hlg_source(hdr: &str) -> bool {
    hdr.eq_ignore_ascii_case("hlg") || hdr.eq_ignore_ascii_case("arib-std-b67")
}

pub fn should_preserve_hdr(job: &JobStartPayload) -> bool {
    if !job.preserve_hdr {
        return false;
    }
    if !is_hdr_source(&job.source_hdr) || is_dolby_vision_source(&job.source_hdr) {
        return false;
    }
    if job.video_codec.eq_ignore_ascii_case("h264") || job.video_codec.eq_ignore_ascii_case("avc") {
        return false;
    }
    true
}

pub fn can_run_vulkan_hdr(job: &JobStartPayload, hw: &PersistentHwState) -> bool {
    if !is_hdr_source(&job.source_hdr) {
        return false;
    }
    if should_preserve_hdr(job) {
        return false;
    }
    if job.source_interlaced {
        return false;
    }
    if hw.vulkan_ctx.is_none() {
        return false;
    }
    if !job.filter_backend.eq_ignore_ascii_case("vulkan") {
        return false;
    }
    let name = to_cstring("libplacebo").unwrap();
    unsafe { !ffi::avfilter_get_by_name(name.as_ptr()).is_null() }
}

pub fn has_unsupported_filter_graph(fg: &str, allow_vulkan_hdr: bool) -> bool {
    if fg.is_empty() {
        return false;
    }
    if !allow_vulkan_hdr && fg.contains("libplacebo") {
        return true;
    }
    false
}

fn escape_ffmpeg_filter_path(path: &str) -> String {
    let mut out = String::with_capacity(path.len() + 8);
    for ch in path.chars() {
        match ch {
            '\\' | ':' | '\'' | '[' | ']' | ',' | ';' => {
                out.push('\\');
                out.push(ch);
            }
            _ => out.push(ch),
        }
    }
    out
}

fn has_av_filter_named(name: &str) -> bool {
    let Some(c) = to_cstring(name) else {
        return false;
    };
    unsafe { !ffi::avfilter_get_by_name(c.as_ptr()).is_null() }
}

fn build_sw_hdr_tonemap_chain(need_scale: bool, target_w: i32, target_h: i32, dst_sw_fmt: &str) -> String {
    let hdr_strip = "sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA,\
        sidedata=mode=delete:type=CONTENT_LIGHT_LEVEL,\
        sidedata=mode=delete:type=DYNAMIC_HDR_PLUS,\
        sidedata=mode=delete:type=DOVI_RPU_BUFFER,\
        sidedata=mode=delete:type=DOVI_METADATA";
    let scale_prefix = if need_scale {
        format!("scale=w={}:h={},", target_w, target_h)
    } else {
        String::new()
    };
    if has_av_filter_named("zscale") && has_av_filter_named("tonemap") {
        format!(
            "{}zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,\
            tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format={},{}",
            scale_prefix, dst_sw_fmt, hdr_strip
        )
    } else {
        format!("{}format={},{}", scale_prefix, dst_sw_fmt, hdr_strip)
    }
}

pub fn deinterlace_filter_for_backend(filter_backend: &str, decode_backend: &str) -> &'static str {
    let fb = if !filter_backend.is_empty() && !filter_backend.eq_ignore_ascii_case("software") {
        filter_backend
    } else {
        decode_backend
    };
    if fb.eq_ignore_ascii_case("cuda") || fb.eq_ignore_ascii_case("nvenc") {
        "yadif_cuda=mode=0:parity=-1:deint=1"
    } else if fb.eq_ignore_ascii_case("qsv") {
        "vpp_qsv=deinterlace=2"
    } else {
        // Safe CPU bwdif for software, videotoolbox, and vaapi (avoids known-unsafe
        // deinterlace_vaapi on AMD gfx1150).
        "bwdif=mode=0:parity=-1:deint=1"
    }
}

pub fn resolve_video_encoder_name(codec: &str, encode_backend: &str) -> Option<&'static str> {
    let is_sw = encode_backend.is_empty() || encode_backend.eq_ignore_ascii_case("software");
    if is_sw {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("libx264");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("libx265");
        }
        if codec.eq_ignore_ascii_case("av1") {
            return Some("libsvtav1");
        }
        if codec.eq_ignore_ascii_case("vp9") {
            return Some("libvpx-vp9");
        }
        if codec.eq_ignore_ascii_case("mpeg4") {
            return Some("mpeg4");
        }
        return None;
    }
    if encode_backend.eq_ignore_ascii_case("vaapi") {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("h264_vaapi");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("hevc_vaapi");
        }
        if codec.eq_ignore_ascii_case("av1") {
            return Some("av1_vaapi");
        }
        return None;
    }
    if encode_backend.eq_ignore_ascii_case("nvenc") || encode_backend.eq_ignore_ascii_case("cuda") {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("h264_nvenc");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("hevc_nvenc");
        }
        if codec.eq_ignore_ascii_case("av1") {
            return Some("av1_nvenc");
        }
        return None;
    }
    if encode_backend.eq_ignore_ascii_case("qsv") {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("h264_qsv");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("hevc_qsv");
        }
        if codec.eq_ignore_ascii_case("av1") {
            return Some("av1_qsv");
        }
        return None;
    }
    if encode_backend.eq_ignore_ascii_case("videotoolbox") {
        if codec.eq_ignore_ascii_case("h264") || codec.eq_ignore_ascii_case("avc") {
            return Some("h264_videotoolbox");
        }
        if codec.eq_ignore_ascii_case("hevc") || codec.eq_ignore_ascii_case("h265") {
            return Some("hevc_videotoolbox");
        }
        return None;
    }
    None
}

pub fn resolve_chunk_duration_ms(grid_ms: i64, chunk_ms: i64) -> i64 {
    let grid = if grid_ms <= 0 { 4000 } else { grid_ms };
    if chunk_ms < 0 {
        return 0;
    }
    if chunk_ms == 0 {
        return if grid >= 2000 { 500 } else { 0 };
    }
    if chunk_ms < grid {
        chunk_ms
    } else {
        0
    }
}

/// Returns the shorter initial moof+mdat fragment duration (250ms for standard
/// 500ms chunking) so the first decodable video frame reaches the player in
/// half the time on both cold VOD start and seek, while subsequent chunks keep
/// the steady-state `chunk_ms` cadence on the deterministic grid.
pub fn resolve_first_chunk_duration_ms(chunk_ms: i64) -> i64 {
    if chunk_ms >= 400 {
        (chunk_ms / 2).clamp(200, 250)
    } else {
        chunk_ms
    }
}

fn write_output_header(
    ofmt: *mut ffi::AVFormatContext,
    container: &str,
    chunk_ms: i64,
) -> c_int {
    let mut mux_opts = AvDict::new();
    let is_mp4 = container.is_empty() || container.eq_ignore_ascii_case("mp4");
    if is_mp4 {
        if chunk_ms > 0 {
            mux_opts.set(
                "movflags",
                "frag_custom+empty_moov+default_base_moof+frag_discont",
            );
            unsafe {
                (*ofmt).flush_packets = 1;
            }
        } else {
            mux_opts.set(
                "movflags",
                "frag_keyframe+empty_moov+delay_moov+default_base_moof+frag_discont",
            );
        }
    } else {
        unsafe {
            (*ofmt).flush_packets = 1;
        }
    }
    unsafe { ffi::avformat_write_header(ofmt, mux_opts.as_mut_ptr_ptr()) }
}

struct VideoEncPipe<'a> {
    hw: &'a PersistentHwState,
    owned_graph: Option<AvFilterGraph>,
    checked_out_graph: Option<CachedVideoGraph>,
    init_dec_frames_epoch: u64,
    src_ctx: *mut ffi::AVFilterContext,
    sink_ctx: *mut ffi::AVFilterContext,
    filter_failed: bool,
    src_tb: ffi::AVRational,
    pts_offset: i64,
    pts_offset_set: bool,
    enc_ctx: Option<AvCodecCtx>,
    enc_name: &'static str,
    enc_use_hw: bool,
    enc_epoch_base: i64,
    enc_out_origin: i64,
    enc_origin_set: bool,
    enc_last_internal_pts: i64,
    enc_drained: bool,
    out_stream: *mut ffi::AVStream,
    initialized: bool,
    next_kf_rel_us: i64,
    last_enc_pts: i64,
    encoded_frames: i64,
    grid_ms: i64,
    chunk_ms: i64,
    first_chunk_ms: i64,
    first_chunk_flushed: bool,
    next_chunk_flush_us: i64,
    has_unflushed_video: bool,
}

impl<'a> VideoEncPipe<'a> {
    fn new(hw: &'a PersistentHwState) -> Self {
        Self {
            hw,
            owned_graph: None,
            checked_out_graph: None,
            init_dec_frames_epoch: 0,
            src_ctx: ptr::null_mut(),
            sink_ctx: ptr::null_mut(),
            filter_failed: false,
            src_tb: rational(0, 1),
            pts_offset: 0,
            pts_offset_set: false,
            enc_ctx: None,
            enc_name: "",
            enc_use_hw: false,
            enc_epoch_base: 0,
            enc_out_origin: 0,
            enc_origin_set: false,
            enc_last_internal_pts: 0,
            enc_drained: false,
            out_stream: ptr::null_mut(),
            initialized: false,
            next_kf_rel_us: 0,
            last_enc_pts: av_nopts(),
            encoded_frames: 0,
            grid_ms: 4000,
            chunk_ms: 0,
            first_chunk_ms: 0,
            first_chunk_flushed: false,
            next_chunk_flush_us: av_nopts(),
            has_unflushed_video: false,
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn attach_cached_session(
        &mut self,
        job: &JobStartPayload,
        in_vstream: *mut ffi::AVStream,
        out_stream: *mut ffi::AVStream,
        vgraph: CachedVideoGraph,
        mut enc_ctx: AvCodecCtx,
        dec_frames_epoch: u64,
        venc_last_internal_pts: i64,
        venc_name: &'static str,
        venc_use_hw: bool,
    ) {
        let nopts = av_nopts();
        // Non-blocking drain of any leftover ready packets from the prior seek.
        if let Some(mut tmp_pkt) = AvPacket::alloc() {
            unsafe {
                let ep = enc_ctx.as_mut_ptr();
                loop {
                    let rc = ffi::avcodec_receive_packet(ep, tmp_pkt.as_mut_ptr());
                    tmp_pkt.unref();
                    if rc < 0 {
                        break;
                    }
                }
            }
        }
        self.grid_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        self.chunk_ms = resolve_chunk_duration_ms(self.grid_ms, job.chunk_duration_ms);
        self.first_chunk_ms = resolve_first_chunk_duration_ms(self.chunk_ms);
        self.first_chunk_flushed = false;
        self.src_ctx = vgraph.src_ctx;
        self.sink_ctx = vgraph.sink_ctx;
        self.checked_out_graph = Some(vgraph);
        self.owned_graph = None;
        self.init_dec_frames_epoch = dec_frames_epoch;
        self.filter_failed = false;
        self.src_tb = unsafe { (*in_vstream).time_base };
        self.pts_offset = 0;
        self.pts_offset_set = false;
        self.enc_ctx = Some(enc_ctx);
        self.enc_name = venc_name;
        self.enc_use_hw = venc_use_hw;
        self.enc_epoch_base = venc_last_internal_pts.saturating_add(90_000).max(90_000);
        self.enc_out_origin = 0;
        self.enc_origin_set = false;
        self.enc_last_internal_pts = self.enc_epoch_base;
        self.enc_drained = false;
        self.out_stream = out_stream;
        self.initialized = true;
        self.next_kf_rel_us = 0;
        self.last_enc_pts = nopts;
        self.encoded_frames = 0;
        self.next_chunk_flush_us = nopts;
        self.has_unflushed_video = false;
    }

    fn take_for_session(
        &mut self,
    ) -> Option<(CachedVideoGraph, AvCodecCtx, u64, i64, &'static str, bool)> {
        if !self.initialized
            || self.filter_failed
            || self.enc_drained
            || self.hw.dec_frames_epoch() != self.init_dec_frames_epoch
        {
            return None;
        }
        let g = self.checked_out_graph.as_ref()?;
        if g.sink_ctx.is_null() {
            return None;
        }
        let mut drained = false;
        if let Some(mut tmp) = AvFrame::alloc() {
            let eagain = av_err_eagain();
            for _ in 0..32 {
                let rc = unsafe { ffi::av_buffersink_get_frame(g.sink_ctx, tmp.as_mut_ptr()) };
                tmp.unref();
                if rc == eagain {
                    drained = true;
                    break;
                }
                if rc < 0 {
                    break;
                }
            }
        }
        if !drained {
            return None;
        }
        let graph = self.checked_out_graph.take()?;
        let enc_ctx = self.enc_ctx.take()?;
        self.src_ctx = ptr::null_mut();
        self.sink_ctx = ptr::null_mut();
        self.initialized = false;
        Some((
            graph,
            enc_ctx,
            self.init_dec_frames_epoch,
            self.enc_last_internal_pts,
            self.enc_name,
            self.enc_use_hw,
        ))
    }

    fn owns_graph(&self) -> bool {
        self.owned_graph.is_some()
    }

    /// Resets a drained video encoder with `avcodec_flush_buffers` when the codec
    /// advertises `AV_CODEC_CAP_ENCODER_FLUSH`, clearing `enc_drained` so
    /// consecutive deterministic VOD batches reuse the warm `CachedStreamSession`.
    fn try_reset_drained_encoder(&mut self) -> bool {
        let Some(ref mut enc) = self.enc_ctx else {
            return false;
        };
        let ep = enc.as_mut_ptr();
        if unsafe { crate::av::codec_supports_encoder_flush(ep) } {
            unsafe {
                ffi::avcodec_flush_buffers(ep);
            }
            self.enc_drained = false;
            return true;
        }
        false
    }

    #[allow(clippy::too_many_arguments)]
    fn init(
        &mut self,
        job: &JobStartPayload,
        ifmt: *mut ffi::AVFormatContext,
        in_vstream: *mut ffi::AVStream,
        ofmt: *mut ffi::AVFormatContext,
        first_frame: *const ffi::AVFrame,
        mut enc_name: &'static str,
        use_hw_encode: bool,
    ) -> Result<(), JobResult> {
        let nopts = av_nopts();
        self.grid_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        self.chunk_ms = resolve_chunk_duration_ms(self.grid_ms, job.chunk_duration_ms);
        self.first_chunk_ms = resolve_first_chunk_duration_ms(self.chunk_ms);
        self.first_chunk_flushed = false;
        self.next_kf_rel_us = 0;
        self.next_chunk_flush_us = nopts;
        self.has_unflushed_video = false;
        self.last_enc_pts = nopts;

        let preserve_hdr = should_preserve_hdr(job);
        let dst_depth = if job.target_bit_depth == 10 || preserve_hdr {
            10
        } else {
            8
        };
        let dst_hw_fmt = if dst_depth == 10 { "p010le" } else { "nv12" };
        let dst_sw_fmt = if dst_depth == 10 {
            "yuv420p10le"
        } else {
            "yuv420p"
        };

        let (frame_w, frame_h, frame_fmt, frame_hw_frames, src_sw_fmt) = unsafe {
            let f = &*first_frame;
            let mut sw = f.format as ffi::AVPixelFormat;
            if !f.hw_frames_ctx.is_null() {
                let hwfc = (*f.hw_frames_ctx).data as *const ffi::AVHWFramesContext;
                if !hwfc.is_null() {
                    sw = (*hwfc).sw_format;
                }
            }
            (f.width, f.height, f.format, f.hw_frames_ctx, sw)
        };
        let decoded_hw = !frame_hw_frames.is_null();

        let target_w = job.target_width;
        let target_h = job.target_height;
        let need_scale = target_w > 0 && target_h > 0 && (target_w != frame_w || target_h != frame_h);
        let use_vulkan_hdr = can_run_vulkan_hdr(job, self.hw);
        let use_reverse_hwmap =
            job.vaapi_vulkan_reverse_hwmap || self.hw.vaapi_vulkan_reverse_hwmap;

        let filter_descr = build_filter_descr(
            job,
            decoded_hw,
            frame_fmt as ffi::AVPixelFormat,
            src_sw_fmt,
            use_hw_encode,
            use_vulkan_hdr,
            use_reverse_hwmap,
            need_scale,
            target_w,
            target_h,
            dst_depth,
            dst_hw_fmt,
            dst_sw_fmt,
        );

        let hw_frames_data = unsafe {
            if !frame_hw_frames.is_null() {
                (*frame_hw_frames).data as usize
            } else {
                0
            }
        };
        let hw_frames_cacheable = !decoded_hw
            || self
                .hw
                .cached_dec_frames_data_addr()
                .map(|addr| addr == hw_frames_data && hw_frames_data != 0)
                .unwrap_or(false);
        // Scope cached AVFilterGraph reuse strictly to consecutive jobs/seeks
        // sharing the same non-empty stream_key on progressive sources. Never
        // cache stateful temporal deinterlace graphs (bwdif/yadif_cuda/vpp_qsv)
        // across seeks, or buffered tail frames from t1 would leak into t2.
        let graph_cacheable = hw_frames_cacheable
            && !job.stream_key.is_empty()
            && !job.source_interlaced
            && job.burn_subtitle_path.is_empty()
            && job.burn_subtitle_codec.trim().is_empty();
        self.init_dec_frames_epoch = self.hw.dec_frames_epoch();

        let (src_tb, src_sar, src_fr, color_space, color_range, color_primaries, color_trc) = unsafe {
            let f = &*first_frame;
            let par = &*(*in_vstream).codecpar;
            (
                (*in_vstream).time_base,
                f.sample_aspect_ratio,
                ffi::av_guess_frame_rate(ifmt, in_vstream, ptr::null_mut()),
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
                if f.color_primaries != ffi::AVCOL_PRI_UNSPECIFIED {
                    f.color_primaries
                } else {
                    par.color_primaries
                },
                if f.color_trc != ffi::AVCOL_TRC_UNSPECIFIED {
                    f.color_trc
                } else {
                    par.color_trc
                },
            )
        };
        let graph_threads = if job.threads > 0 { job.threads } else { 2 };

        self.src_tb = src_tb;
        self.pts_offset = 0;
        self.pts_offset_set = false;
        self.filter_failed = false;

        {
            let should_inval = self
                .hw
                .cached_vgraph
                .borrow()
                .as_ref()
                .map(|g| g.last_pushed_pts != nopts && g.last_pushed_pts > (i64::MAX / 4))
                .unwrap_or(false);
            if should_inval {
                self.hw.invalidate_vgraph();
            }
        }

        let graph_key = VideoGraphKey {
            stream_key: job.stream_key.clone(),
            hw_frames_data,
            filter_descr: filter_descr.clone(),
            width: frame_w,
            height: frame_h,
            format: frame_fmt,
            sw_format: src_sw_fmt,
            color_space,
            color_range,
            color_primaries,
            color_trc,
            tb_num: src_tb.num,
            tb_den: src_tb.den,
            sar_num: src_sar.num,
            sar_den: src_sar.den,
            fr_num: src_fr.num,
            fr_den: src_fr.den,
            use_vulkan_hdr,
            preserve_hdr,
            vaapi_vulkan_reverse_hwmap: use_reverse_hwmap,
            source_interlaced: job.source_interlaced,
            threads: graph_threads,
        };

        let cached_hit = if graph_cacheable {
            self.hw.checkout_matching_vgraph(&graph_key)
        } else {
            None
        };

        if let Some(g) = cached_hit {
            // Exclusively own the resident AVFilterGraph for this job (zero UAF even if
            // hw_get_format replaces the decoder surface pool mid-stream).
            self.src_ctx = g.src_ctx;
            self.sink_ctx = g.sink_ctx;
            self.owned_graph = None;
            self.checked_out_graph = Some(g);
        } else {
            // Drop any previous stream's cached filter graph cleanly before rebuilding.
            self.hw.invalidate_vgraph();

            let mut graph = AvFilterGraph::alloc().ok_or_else(|| {
                JobResult::error("oom", false, "failed to allocate AVFilterGraph")
            })?;
            unsafe {
                (*graph.as_mut_ptr()).nb_threads = graph_threads;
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
                return Err(JobResult::error("oom", false, "failed to alloc buffer filter"));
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
                (*par).time_base = src_tb;
                (*par).width = frame_w;
                (*par).height = frame_h;
                (*par).sample_aspect_ratio = src_sar;
                (*par).frame_rate = src_fr;
                ffi::goby_buffersrc_set_color(par, color_space, color_range);
                // Borrowed pointer: av_buffersrc_parameters_set creates its own av_buffer_ref.
                (*par).hw_frames_ctx = frame_hw_frames;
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
                return Err(JobResult::error("oom", false, "failed to alloc AVFilterInOut"));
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

            let descr_cstr = to_cstring(&filter_descr).ok_or_else(|| {
                unsafe {
                    ffi::avfilter_inout_free(&mut inputs);
                    ffi::avfilter_inout_free(&mut outputs);
                }
                JobResult::error(
                    "filter_init_failed",
                    true,
                    "filter graph contains embedded NUL byte",
                )
            })?;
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
                        "filter graph '{}' parse failed: {}",
                        filter_descr,
                        av_err_string(parse_err)
                    ),
                ));
            }

            // Attach persistent GPU device contexts per filter node (zero device re-open).
            // For Vulkan HDR graphs, forward hwmap and libplacebo bind directly to
            // persistent vulkan_ctx, while post-libplacebo reverse hwmap and hwupload
            // bind to persistent VA-API/QSV hw_device_ctx.
            unsafe {
                let nb_filters = (*graph.as_mut_ptr()).nb_filters;
                let filters = (*graph.as_mut_ptr()).filters;
                let mut seen_libplacebo = false;
                for i in 0..nb_filters {
                    let fc = *filters.add(i as usize);
                    let fname = if !(*fc).filter.is_null() && !(*(*fc).filter).name.is_null() {
                        CStr::from_ptr((*(*fc).filter).name).to_str().unwrap_or("")
                    } else {
                        ""
                    };
                    if fname == "libplacebo" {
                        seen_libplacebo = true;
                    }
                    let dev = if use_vulkan_hdr
                        && self.hw.vulkan_ctx.is_some()
                        && (fname == "libplacebo" || (fname == "hwmap" && !seen_libplacebo))
                    {
                        self.hw.vulkan_ctx.as_ref()
                    } else {
                        self.hw.hw_device_ctx.as_ref()
                    };
                    if let Some(dev_ref) = dev {
                        ffi::av_buffer_unref(&mut (*fc).hw_device_ctx);
                        (*fc).hw_device_ctx = ffi::av_buffer_ref(dev_ref.as_ptr());
                    }
                }
            }

            let cfg_err = unsafe { ffi::avfilter_graph_config(graph.as_mut_ptr(), ptr::null_mut()) };
            if cfg_err < 0 {
                return Err(JobResult::error(
                    "filter_init_failed",
                    true,
                    format!(
                        "filter graph '{}' config failed: {}",
                        filter_descr,
                        av_err_string(cfg_err)
                    ),
                ));
            }

            self.owned_graph = Some(graph);
            self.checked_out_graph = None;
            self.src_ctx = src_ctx;
            self.sink_ctx = sink_ctx;
        }

        // Open video encoder reusing persistent hw_device_ctx & buffersink hw_frames_ctx.
        let mut venc = {
            let name = to_cstring(enc_name).unwrap();
            unsafe { ffi::avcodec_find_encoder_by_name(name.as_ptr()) }
        };
        if venc.is_null() && enc_name == "libsvtav1" {
            let fallback_name = to_cstring("libaom-av1").unwrap();
            venc = unsafe { ffi::avcodec_find_encoder_by_name(fallback_name.as_ptr()) };
            enc_name = "libaom-av1";
        }
        if venc.is_null() {
            return Err(JobResult::error(
                "unsupported",
                true,
                format!("video encoder '{}' not found", enc_name),
            ));
        }

        let mut enc_ctx = AvCodecCtx::alloc(venc).ok_or_else(|| {
            JobResult::error("oom", false, "failed to alloc video encoder context")
        })?;

        unsafe {
            let ctx = enc_ctx.as_mut_ptr();
            (*ctx).width = ffi::av_buffersink_get_w(self.sink_ctx);
            (*ctx).height = ffi::av_buffersink_get_h(self.sink_ctx);
            (*ctx).pix_fmt = ffi::av_buffersink_get_format(self.sink_ctx) as ffi::AVPixelFormat;
            (*ctx).sample_aspect_ratio = ffi::av_buffersink_get_sample_aspect_ratio(self.sink_ctx);
            (*ctx).time_base = rational(1, 90000);

            let mut fr = ffi::av_buffersink_get_frame_rate(self.sink_ctx);
            if fr.num <= 0 || fr.den <= 0 {
                fr = ffi::av_guess_frame_rate(ifmt, in_vstream, ptr::null_mut());
            }
            if fr.num <= 0 || fr.den <= 0 {
                fr = rational(30, 1);
            }
            (*ctx).framerate = fr;

            let gop = (ffi::av_rescale_q(self.grid_ms, rational(1, 1000), av_inv_q(fr)) + 15)
                .clamp(12, 600);
            (*ctx).gop_size = gop as c_int;

            let bitrate = if job.video_bitrate_bps > 0 {
                job.video_bitrate_bps
            } else {
                4_000_000
            };
            let sw_crf_mode = !use_hw_encode && (enc_name == "libx264" || enc_name == "libx265");
            (*ctx).bit_rate = if sw_crf_mode { 0 } else { bitrate };
            (*ctx).rc_max_rate = bitrate;
            let bufsize = bitrate.saturating_mul(2);
            (*ctx).rc_buffer_size = if bufsize > i32::MAX as i64 {
                i32::MAX
            } else {
                bufsize as c_int
            };
            (*ctx).thread_count = if job.threads > 0 { job.threads } else { 2 };
            (*ctx).flags |= ffi::AV_CODEC_FLAG_CLOSED_GOP as c_int;
            if ((*(*ofmt).oformat).flags & (ffi::AVFMT_GLOBALHEADER as c_int)) != 0 {
                (*ctx).flags |= ffi::AV_CODEC_FLAG_GLOBAL_HEADER as c_int;
            }

            if use_vulkan_hdr {
                (*ctx).color_primaries = ffi::AVCOL_PRI_BT709;
                (*ctx).color_trc = ffi::AVCOL_TRC_BT709;
                (*ctx).colorspace = ffi::AVCOL_SPC_BT709;
                (*ctx).color_range = ffi::AVCOL_RANGE_MPEG;
            } else if preserve_hdr {
                (*ctx).color_primaries = ffi::AVCOL_PRI_BT2020;
                (*ctx).color_trc = if is_hlg_source(&job.source_hdr) {
                    ffi::AVCOL_TRC_ARIB_STD_B67
                } else {
                    ffi::AVCOL_TRC_SMPTE2084
                };
                (*ctx).colorspace = ffi::AVCOL_SPC_BT2020_NCL;
                (*ctx).color_range = ffi::AVCOL_RANGE_MPEG;
            }

            let sink_hw_frames = ffi::av_buffersink_get_hw_frames_ctx(self.sink_ctx);
            if !sink_hw_frames.is_null() {
                (*ctx).hw_frames_ctx = ffi::av_buffer_ref(sink_hw_frames);
            }
            if use_hw_encode {
                if let Some(ref dev_ctx) = self.hw.hw_device_ctx {
                    (*ctx).hw_device_ctx = ffi::av_buffer_ref(dev_ctx.as_ptr());
                }
            }
        }

        let mut vopts = AvDict::new();
        if !use_hw_encode {
            match enc_name {
                "libx264" => {
                    vopts.set("preset", "veryfast");
                    vopts.set("crf", "21");
                    vopts.set("forced-idr", "1");
                    vopts.set("sc_threshold", "0");
                    vopts.set("rc-lookahead", "0");
                    vopts.set("sync-lookahead", "0");
                    vopts.set("bf", "0");
                    if dst_depth == 8 {
                        vopts.set("profile", "high");
                    }
                }
                "libx265" => {
                    vopts.set("preset", "veryfast");
                    vopts.set("crf", "21");
                    vopts.set("forced-idr", "1");
                    vopts.set(
                        "x265-params",
                        "open-gop=0:scenecut=0:repeat-headers=1:rc-lookahead=0:bframes=0",
                    );
                    vopts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
                }
                "libsvtav1" => {
                    vopts.set("preset", "10");
                    vopts.set("svtav1-params", "tune=0:enable-overlays=0");
                }
                "libaom-av1" => {
                    vopts.set("usage", "realtime");
                    vopts.set("cpu-used", "8");
                    vopts.set("row-mt", "1");
                    vopts.set("lag-in-frames", "0");
                }
                "libvpx-vp9" => {
                    vopts.set("deadline", "realtime");
                    vopts.set("cpu-used", "6");
                    vopts.set("row-mt", "1");
                }
                _ => {}
            }
        } else if job.encode_backend.eq_ignore_ascii_case("vaapi") {
            vopts.set("idr_interval", "0");
            if job.video_codec.eq_ignore_ascii_case("h264")
                || job.video_codec.eq_ignore_ascii_case("avc")
            {
                vopts.set("profile", "high");
            } else if job.video_codec.eq_ignore_ascii_case("hevc")
                || job.video_codec.eq_ignore_ascii_case("h265")
            {
                vopts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
            }
        } else if job.encode_backend.eq_ignore_ascii_case("nvenc")
            || job.encode_backend.eq_ignore_ascii_case("cuda")
        {
            vopts.set("preset", "p4");
            vopts.set("forced-idr", "1");
            vopts.set("no-scenecut", "1");
        } else if job.encode_backend.eq_ignore_ascii_case("qsv") {
            vopts.set("idr_interval", "0");
            vopts.set("forced_idr", "1");
        } else if job.encode_backend.eq_ignore_ascii_case("videotoolbox") {
            vopts.set("realtime", "1");
            if job.video_codec.eq_ignore_ascii_case("h264")
                || job.video_codec.eq_ignore_ascii_case("avc")
            {
                vopts.set("profile", "high");
            } else if job.video_codec.eq_ignore_ascii_case("hevc")
                || job.video_codec.eq_ignore_ascii_case("h265")
            {
                vopts.set("profile", if dst_depth == 10 { "main10" } else { "main" });
            }
        }

        let open_err =
            unsafe { ffi::avcodec_open2(enc_ctx.as_mut_ptr(), venc, vopts.as_mut_ptr_ptr()) };
        drop(vopts);
        if open_err < 0 {
            return Err(JobResult::error(
                "video_enc_open_failed",
                true,
                format!(
                    "open video encoder '{}' failed: {}",
                    enc_name,
                    av_err_string(open_err)
                ),
            ));
        }

        if self.out_stream.is_null() {
            self.out_stream = unsafe { ffi::avformat_new_stream(ofmt, ptr::null()) };
            if self.out_stream.is_null() {
                return Err(JobResult::error(
                    "oom",
                    false,
                    "failed to create output video stream",
                ));
            }
        }

        let par_err = unsafe {
            ffi::avcodec_parameters_from_context((*self.out_stream).codecpar, enc_ctx.as_ptr())
        };
        if par_err < 0 {
            return Err(JobResult::error(
                "video_enc_init_failed",
                true,
                "video parameters_from_context failed",
            ));
        }
        unsafe {
            (*self.out_stream).time_base = (*enc_ctx.as_ptr()).time_base;
            if job.video_codec.eq_ignore_ascii_case("hevc")
                || job.video_codec.eq_ignore_ascii_case("h265")
            {
                (*(*self.out_stream).codecpar).codec_tag = mktag_hvc1();
            } else {
                (*(*self.out_stream).codecpar).codec_tag = 0;
            }
        }

        self.enc_ctx = Some(enc_ctx);
        self.enc_name = enc_name;
        self.enc_use_hw = use_hw_encode;
        self.enc_epoch_base = 0;
        self.enc_out_origin = 0;
        self.enc_origin_set = false;
        self.enc_last_internal_pts = 0;
        self.enc_drained = false;

        if graph_cacheable {
            if let Some(graph) = self.owned_graph.take() {
                self.checked_out_graph = Some(PersistentHwState::new_cached_vgraph(
                    graph,
                    self.src_ctx,
                    self.sink_ctx,
                    graph_key,
                ));
            }
        }

        self.initialized = true;
        Ok(())
    }

    fn push_frame_to_graph(&mut self, frame: *mut ffi::AVFrame) -> c_int {
        let nopts = av_nopts();
        let frame_pts = unsafe { (*frame).pts };
        if let Some(ref mut g) = self.checked_out_graph {
            if frame_pts != nopts {
                if !self.pts_offset_set {
                    self.pts_offset_set = true;
                    let last_pushed = g.last_pushed_pts;
                    if last_pushed != nopts && frame_pts <= last_pushed {
                        let mut step = 1i64;
                        if self.src_tb.num > 0 && self.src_tb.den > 0 {
                            step = unsafe {
                                ffi::av_rescale_q(1, rational(1, 1), self.src_tb).max(1)
                            };
                        }
                        self.pts_offset = (last_pushed + step) - frame_pts;
                    } else {
                        self.pts_offset = 0;
                    }
                }
                let adjusted_pts = frame_pts + self.pts_offset;
                unsafe {
                    (*frame).pts = adjusted_pts;
                }
                if g.last_pushed_pts == nopts || adjusted_pts > g.last_pushed_pts {
                    g.last_pushed_pts = adjusted_pts;
                }
            }
        }

        let err = unsafe {
            ffi::av_buffersrc_add_frame_flags(
                self.src_ctx,
                frame,
                (ffi::AV_BUFFERSRC_FLAG_KEEP_REF | ffi::AV_BUFFERSRC_FLAG_PUSH) as c_int,
            )
        };
        if err < 0 {
            self.filter_failed = true;
        }
        err
    }

    fn drain_encoder(
        &mut self,
        ofmt: *mut ffi::AVFormatContext,
        enc_pkt: *mut ffi::AVPacket,
        cancel: &CancelState,
    ) -> c_int {
        let eagain = av_err_eagain();
        let eof = av_err_eof();
        let nopts = av_nopts();
        let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();

        loop {
            if cancel.is_canceled_or_shutdown() {
                return av_err_exit();
            }
            let err = unsafe { ffi::avcodec_receive_packet(enc_ptr, enc_pkt) };
            if err == eagain || err == eof {
                return 0;
            }
            if err < 0 {
                return err;
            }

            if self.enc_epoch_base > 0 {
                let raw_ts = unsafe {
                    if (*enc_pkt).pts != nopts {
                        (*enc_pkt).pts
                    } else {
                        (*enc_pkt).dts
                    }
                };
                // Drop stale pre-seek packets still draining from the warm encoder pipeline.
                if raw_ts != nopts && raw_ts < self.enc_epoch_base {
                    unsafe { ffi::av_packet_unref(enc_pkt) };
                    continue;
                }
                let delta = self.enc_out_origin - self.enc_epoch_base;
                unsafe {
                    if (*enc_pkt).pts != nopts {
                        (*enc_pkt).pts += delta;
                    }
                    if (*enc_pkt).dts != nopts {
                        (*enc_pkt).dts += delta;
                    }
                }
            }

            let pkt_us = unsafe {
                let enc_tb = (*enc_ptr).time_base;
                let out_tb = (*self.out_stream).time_base;
                ffi::av_packet_rescale_ts(enc_pkt, enc_tb, out_tb);
                (*enc_pkt).stream_index = (*self.out_stream).index;
                let pkt_ts = if (*enc_pkt).dts != nopts {
                    (*enc_pkt).dts
                } else {
                    (*enc_pkt).pts
                };
                if pkt_ts != nopts {
                    ffi::av_rescale_q(pkt_ts, out_tb, rational(1, 1_000_000))
                } else {
                    nopts
                }
            };

            if self.chunk_ms > 0 && self.has_unflushed_video {
                let is_kf = unsafe { ((*enc_pkt).flags & (ffi::AV_PKT_FLAG_KEY as c_int)) != 0 };
                let hit_chunk = pkt_us != nopts
                    && self.next_chunk_flush_us != nopts
                    && pkt_us >= self.next_chunk_flush_us;
                if is_kf || hit_chunk {
                    // 1. Drain av_interleaved_write_frame's interleaver queue into movenc.
                    let ferr = unsafe { ffi::av_interleaved_write_frame(ofmt, ptr::null_mut()) };
                    if ferr < 0 {
                        unsafe { ffi::av_packet_unref(enc_pkt) };
                        return ferr;
                    }
                    // 2. Trigger movenc's frag_custom moof+mdat fragment flush immediately.
                    let ferr2 = unsafe { ffi::av_write_frame(ofmt, ptr::null_mut()) };
                    if ferr2 < 0 {
                        unsafe { ffi::av_packet_unref(enc_pkt) };
                        return ferr2;
                    }
                    unsafe {
                        if !(*ofmt).pb.is_null() {
                            ffi::avio_flush((*ofmt).pb);
                        }
                    }
                    self.has_unflushed_video = false;
                    self.first_chunk_flushed = true;
                    self.next_chunk_flush_us = nopts;
                }
            }

            let werr = unsafe {
                let rc = ffi::av_interleaved_write_frame(ofmt, enc_pkt);
                ffi::av_packet_unref(enc_pkt);
                rc
            };
            if werr < 0 {
                return werr;
            }

            if self.chunk_ms > 0 {
                self.has_unflushed_video = true;
                if self.next_chunk_flush_us == nopts && pkt_us != nopts {
                    let step_ms = if !self.first_chunk_flushed && self.first_chunk_ms > 0 {
                        self.first_chunk_ms
                    } else {
                        self.chunk_ms
                    };
                    self.next_chunk_flush_us = pkt_us + step_ms * 1000;
                }
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn pull_and_encode(
        &mut self,
        job: &JobStartPayload,
        ofmt: *mut ffi::AVFormatContext,
        filt_frame: *mut ffi::AVFrame,
        enc_pkt: *mut ffi::AVPacket,
        target_start_us: i64,
        rel_origin_set: &mut bool,
        rel_origin_us: &mut i64,
        reached_end: &mut bool,
        cancel: &CancelState,
    ) -> c_int {
        let eagain = av_err_eagain();
        let eof = av_err_eof();
        let nopts = av_nopts();
        let sink_tb = unsafe { ffi::av_buffersink_get_time_base(self.sink_ctx) };

        loop {
            if cancel.is_canceled_or_shutdown() {
                return av_err_exit();
            }
            let err = unsafe { ffi::av_buffersink_get_frame(self.sink_ctx, filt_frame) };
            if err == eagain || err == eof {
                if err == eof && !self.owns_graph() {
                    self.filter_failed = true;
                }
                return 0;
            }
            if err < 0 {
                self.filter_failed = true;
                return err;
            }

            unsafe {
                if self.pts_offset != 0 && (*filt_frame).pts != nopts {
                    let off_sink = if sink_tb.num == self.src_tb.num && sink_tb.den == self.src_tb.den
                    {
                        self.pts_offset
                    } else {
                        ffi::av_rescale_q(self.pts_offset, self.src_tb, sink_tb)
                    };
                    (*filt_frame).pts -= off_sink;
                }
            }

            let enc_ptr = self.enc_ctx.as_mut().unwrap().as_mut_ptr();
            let frame_us = unsafe {
                if (*filt_frame).pts != nopts {
                    ffi::av_rescale_q((*filt_frame).pts, sink_tb, rational(1, 1_000_000))
                } else {
                    let fr = (*enc_ptr).framerate;
                    let step_us = if fr.num > 0 && fr.den > 0 {
                        ffi::av_rescale_q(1, av_inv_q(fr), rational(1, 1_000_000))
                    } else {
                        33333
                    };
                    (if *rel_origin_set {
                        *rel_origin_us
                    } else {
                        target_start_us
                    }) + self.encoded_frames * step_us
                }
            };

            if !*rel_origin_set {
                *rel_origin_set = true;
                *rel_origin_us = target_start_us.min(frame_us);
            }

            let rel_us = (frame_us - *rel_origin_us).max(0);
            if job.duration_ms > 0 && rel_us >= job.duration_ms * 1000 {
                *reached_end = true;
                unsafe { ffi::av_frame_unref(filt_frame) };
                return 0;
            }

            // Enforce deterministic closed-GOP keyframes on every grid_duration_ms boundary.
            unsafe {
                if rel_us >= self.next_kf_rel_us {
                    (*filt_frame).pict_type = ffi::AV_PICTURE_TYPE_I;
                    ffi::goby_frame_set_key(filt_frame, 1);
                    let grid_us = self.grid_ms * 1000;
                    self.next_kf_rel_us = ((rel_us / grid_us) + 1) * grid_us;
                } else {
                    (*filt_frame).pict_type = ffi::AV_PICTURE_TYPE_NONE;
                    ffi::goby_frame_set_key(filt_frame, 0);
                }
            }

            let mut out_pts = unsafe {
                ffi::av_rescale_q(
                    rel_us + job.start_ms * 1000,
                    rational(1, 1_000_000),
                    (*enc_ptr).time_base,
                )
            };
            if self.last_enc_pts != nopts && out_pts <= self.last_enc_pts {
                out_pts = self.last_enc_pts + 1;
            }
            self.last_enc_pts = out_pts;
            let feed_pts = if self.enc_epoch_base > 0 {
                if !self.enc_origin_set {
                    self.enc_out_origin = out_pts;
                    self.enc_origin_set = true;
                }
                let internal_pts = self.enc_epoch_base + (out_pts - self.enc_out_origin);
                self.enc_last_internal_pts = internal_pts;
                internal_pts
            } else {
                if out_pts > self.enc_last_internal_pts {
                    self.enc_last_internal_pts = out_pts;
                }
                out_pts
            };
            unsafe {
                (*filt_frame).pts = feed_pts;
            }

            let serr = unsafe {
                let rc = ffi::avcodec_send_frame(enc_ptr, filt_frame);
                ffi::av_frame_unref(filt_frame);
                rc
            };
            if serr < 0 {
                return serr;
            }
            self.encoded_frames += 1;

            let derr = self.drain_encoder(ofmt, enc_pkt, cancel);
            if derr < 0 {
                return derr;
            }
        }
    }
}

impl Drop for VideoEncPipe<'_> {
    fn drop(&mut self) {
        self.owned_graph = None;
        if let Some(g) = self.checked_out_graph.take() {
            let epoch_ok = self.hw.dec_frames_epoch() == self.init_dec_frames_epoch;
            let mut can_return = !self.filter_failed && epoch_ok && !g.sink_ctx.is_null();
            if can_return {
                let mut drained = false;
                if let Some(mut tmp) = AvFrame::alloc() {
                    let eagain = av_err_eagain();
                    for _ in 0..32 {
                        let rc = unsafe {
                            ffi::av_buffersink_get_frame(g.sink_ctx, tmp.as_mut_ptr())
                        };
                        tmp.unref();
                        if rc == eagain {
                            drained = true;
                            break;
                        }
                        if rc < 0 {
                            break;
                        }
                    }
                }
                can_return = drained;
            }
            if can_return {
                self.hw.return_cached_vgraph(g);
            }
        }
        self.src_ctx = ptr::null_mut();
        self.sink_ctx = ptr::null_mut();
        self.enc_ctx = None;
        self.initialized = false;
    }
}

#[allow(clippy::too_many_arguments)]
fn build_filter_descr(
    job: &JobStartPayload,
    decoded_hw: bool,
    frame_fmt: ffi::AVPixelFormat,
    src_sw_fmt: ffi::AVPixelFormat,
    use_hw_encode: bool,
    use_vulkan_hdr: bool,
    use_reverse_hwmap: bool,
    need_scale: bool,
    target_w: i32,
    target_h: i32,
    dst_depth: i32,
    dst_hw_fmt: &str,
    dst_sw_fmt: &str,
) -> String {
    let need_sw_hdr = is_hdr_source(&job.source_hdr) && !should_preserve_hdr(job) && !use_vulkan_hdr;
    let need_burn_sub = !job.burn_subtitle_path.is_empty();

    if need_sw_hdr || need_burn_sub {
        let mut chain: Vec<String> = Vec::new();
        if decoded_hw {
            let dl_fmt = pix_fmt_name(src_sw_fmt).unwrap_or_else(|| {
                if need_sw_hdr {
                    "p010le".to_string()
                } else {
                    "nv12".to_string()
                }
            });
            chain.push(format!("hwdownload,format={}", dl_fmt));
        }
        if job.source_interlaced {
            chain.push(deinterlace_filter_for_backend("software", "software").to_string());
        }
        if need_sw_hdr {
            chain.push(build_sw_hdr_tonemap_chain(
                need_scale,
                target_w,
                target_h,
                if use_hw_encode { dst_hw_fmt } else { dst_sw_fmt },
            ));
        } else if need_scale {
            chain.push(format!("scale=w={}:h={}", target_w, target_h));
        }
        if need_burn_sub {
            let escaped = escape_ffmpeg_filter_path(&job.burn_subtitle_path);
            chain.push(format!("subtitles=filename='{}'", escaped));
        }
        if use_hw_encode {
            chain.push(format!("format={}", dst_hw_fmt));
            if job.encode_backend.eq_ignore_ascii_case("vaapi")
                || job.encode_backend.eq_ignore_ascii_case("qsv")
            {
                chain.push("hwupload=extra_hw_frames=64".to_string());
            }
        } else if !need_sw_hdr {
            chain.push(format!("format={}", dst_sw_fmt));
        }
        return chain.join(",");
    }

    if use_vulkan_hdr {
        // Persistent Vulkan libplacebo HDR->SDR BT.2390 tone-mapping + fused GPU scale.
        // Forward 'hwmap' and 'libplacebo' bind to persistent vulkan_ctx while
        // post-libplacebo reverse hwmap / hwupload bind to persistent hw_device_ctx.
        // When vaapi_vulkan_reverse_hwmap is verified true by startup micro-probe,
        // stay 100% zero-copy in GPU VRAM via hwmap=derive_device=vaapi:reverse=1;
        // otherwise (e.g., AMD RADV gfx1150) fall back to safe post-downscale
        // hwdownload -> hwupload.
        let lp_fmt = if use_hw_encode { dst_hw_fmt } else { dst_sw_fmt };
        let apply_dv = if is_dolby_vision_source(&job.source_hdr) {
            1
        } else {
            0
        };
        let scale_part = if target_w > 0 && target_h > 0 {
            format!("w={}:h={}:", target_w, target_h)
        } else {
            String::new()
        };
        let hdr_strip = "sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA,\
            sidedata=mode=delete:type=CONTENT_LIGHT_LEVEL,\
            sidedata=mode=delete:type=DYNAMIC_HDR_PLUS,\
            sidedata=mode=delete:type=DOVI_RPU_BUFFER,\
            sidedata=mode=delete:type=DOVI_METADATA";

        let upload_part = if use_hw_encode
            && (job.encode_backend.eq_ignore_ascii_case("vaapi")
                || job.encode_backend.eq_ignore_ascii_case("qsv"))
        {
            ",hwupload=extra_hw_frames=64"
        } else {
            ""
        };

        if decoded_hw && frame_fmt == ffi::AV_PIX_FMT_VAAPI {
            if use_reverse_hwmap
                && use_hw_encode
                && job.encode_backend.eq_ignore_ascii_case("vaapi")
            {
                format!(
                    "hwmap,libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
                    color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:peak_detect=0,\
                    {},hwmap=derive_device=vaapi:reverse=1",
                    scale_part, lp_fmt, apply_dv, hdr_strip
                )
            } else {
                format!(
                    "hwmap,libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
                    color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:peak_detect=0,\
                    hwdownload,format={},{}{}",
                    scale_part, lp_fmt, apply_dv, lp_fmt, hdr_strip, upload_part
                )
            }
        } else if decoded_hw {
            let dl_fmt = pix_fmt_name(src_sw_fmt).unwrap_or_else(|| "p010le".to_string());
            format!(
                "hwdownload,format={},libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
                color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:peak_detect=0,\
                format={},{}{}",
                dl_fmt, scale_part, lp_fmt, apply_dv, lp_fmt, hdr_strip, upload_part
            )
        } else {
            format!(
                "libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
                color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:peak_detect=0,\
                format={},{}{}",
                scale_part, lp_fmt, apply_dv, lp_fmt, hdr_strip, upload_part
            )
        }
    } else if decoded_hw
        && frame_fmt == ffi::AV_PIX_FMT_VAAPI
        && use_hw_encode
        && job.encode_backend.eq_ignore_ascii_case("vaapi")
    {
        if job.source_interlaced {
            // AMD gfx1150 VA-API VPP deinterlace is known-unsafe; download to CPU bwdif
            // and re-upload to VA-API for hardware scaling and encoding.
            let dl_fmt = pix_fmt_name(src_sw_fmt).unwrap_or_else(|| "nv12".to_string());
            let deint = deinterlace_filter_for_backend("vaapi", "vaapi");
            if need_scale {
                format!(
                    "hwdownload,format={},{},format={},hwupload=extra_hw_frames=64,scale_vaapi=w={}:h={}:format={}",
                    dl_fmt, deint, dst_hw_fmt, target_w, target_h, dst_hw_fmt
                )
            } else {
                format!(
                    "hwdownload,format={},{},format={},hwupload=extra_hw_frames=64",
                    dl_fmt, deint, dst_hw_fmt
                )
            }
        } else {
            // 100% zero-copy GPU VA-API decode -> scale_vaapi -> VA-API encode.
            let want_sw = if dst_depth == 10 {
                ffi::AV_PIX_FMT_P010LE
            } else {
                ffi::AV_PIX_FMT_NV12
            };
            if need_scale {
                format!(
                    "scale_vaapi=w={}:h={}:format={}",
                    target_w, target_h, dst_hw_fmt
                )
            } else if src_sw_fmt != want_sw {
                format!("scale_vaapi=format={}", dst_hw_fmt)
            } else {
                "null".to_string()
            }
        }
    } else if !decoded_hw && use_hw_encode && job.encode_backend.eq_ignore_ascii_case("vaapi") {
        let deint_prefix = if job.source_interlaced {
            format!("{},", deinterlace_filter_for_backend("software", "software"))
        } else {
            String::new()
        };
        if need_scale {
            format!(
                "{}format={},hwupload=extra_hw_frames=64,scale_vaapi=w={}:h={}:format={}",
                deint_prefix, dst_hw_fmt, target_w, target_h, dst_hw_fmt
            )
        } else {
            format!("{}format={},hwupload=extra_hw_frames=64", deint_prefix, dst_hw_fmt)
        }
    } else if decoded_hw
        && frame_fmt == ffi::AV_PIX_FMT_CUDA
        && use_hw_encode
        && (job.encode_backend.eq_ignore_ascii_case("nvenc")
            || job.encode_backend.eq_ignore_ascii_case("cuda"))
    {
        if job.source_interlaced {
            let deint = deinterlace_filter_for_backend(&job.filter_backend, "cuda");
            if need_scale {
                format!(
                    "{},scale_cuda=w={}:h={}:format={}",
                    deint, target_w, target_h, dst_hw_fmt
                )
            } else {
                deint.to_string()
            }
        } else if need_scale {
            format!(
                "scale_cuda=w={}:h={}:format={}",
                target_w, target_h, dst_hw_fmt
            )
        } else {
            "null".to_string()
        }
    } else if !decoded_hw
        && use_hw_encode
        && (job.encode_backend.eq_ignore_ascii_case("nvenc")
            || job.encode_backend.eq_ignore_ascii_case("cuda"))
    {
        let deint_prefix = if job.source_interlaced {
            format!("{},", deinterlace_filter_for_backend("software", "software"))
        } else {
            String::new()
        };
        if need_scale {
            format!(
                "{}scale=w={}:h={},format={}",
                deint_prefix, target_w, target_h, dst_hw_fmt
            )
        } else {
            format!("{}format={}", deint_prefix, dst_hw_fmt)
        }
    } else if decoded_hw
        && frame_fmt == ffi::AV_PIX_FMT_QSV
        && use_hw_encode
        && job.encode_backend.eq_ignore_ascii_case("qsv")
    {
        if job.source_interlaced {
            let deint = deinterlace_filter_for_backend(&job.filter_backend, "qsv");
            if need_scale {
                format!(
                    "{},scale_qsv=w={}:h={}:format={}",
                    deint, target_w, target_h, dst_hw_fmt
                )
            } else {
                deint.to_string()
            }
        } else if need_scale {
            format!(
                "scale_qsv=w={}:h={}:format={}",
                target_w, target_h, dst_hw_fmt
            )
        } else {
            "null".to_string()
        }
    } else if !decoded_hw && use_hw_encode && job.encode_backend.eq_ignore_ascii_case("qsv") {
        let deint_prefix = if job.source_interlaced {
            format!("{},", deinterlace_filter_for_backend("software", "software"))
        } else {
            String::new()
        };
        if need_scale {
            format!(
                "{}scale=w={}:h={},format={},hwupload=extra_hw_frames=64",
                deint_prefix, target_w, target_h, dst_hw_fmt
            )
        } else {
            format!(
                "{}format={},hwupload=extra_hw_frames=64",
                deint_prefix, dst_hw_fmt
            )
        }
    } else if decoded_hw
        && frame_fmt == ffi::AV_PIX_FMT_VIDEOTOOLBOX
        && use_hw_encode
        && job.encode_backend.eq_ignore_ascii_case("videotoolbox")
    {
        if !job.source_interlaced && !need_scale {
            "null".to_string()
        } else {
            let dl_fmt = pix_fmt_name(src_sw_fmt).unwrap_or_else(|| "nv12".to_string());
            let deint_part = if job.source_interlaced {
                format!(
                    ",{}",
                    deinterlace_filter_for_backend("videotoolbox", "videotoolbox")
                )
            } else {
                String::new()
            };
            if need_scale {
                format!(
                    "hwdownload,format={}{},scale=w={}:h={},format={}",
                    dl_fmt, deint_part, target_w, target_h, dst_hw_fmt
                )
            } else {
                format!("hwdownload,format={}{},format={}", dl_fmt, deint_part, dst_hw_fmt)
            }
        }
    } else if !decoded_hw
        && use_hw_encode
        && job.encode_backend.eq_ignore_ascii_case("videotoolbox")
    {
        let deint_prefix = if job.source_interlaced {
            format!(
                "{},",
                deinterlace_filter_for_backend("videotoolbox", "videotoolbox")
            )
        } else {
            String::new()
        };
        if need_scale {
            format!(
                "{}scale=w={}:h={},format={}",
                deint_prefix, target_w, target_h, dst_hw_fmt
            )
        } else {
            format!("{}format={}", deint_prefix, dst_hw_fmt)
        }
    } else if decoded_hw && !use_hw_encode {
        let dl_fmt = pix_fmt_name(src_sw_fmt).unwrap_or_else(|| "nv12".to_string());
        let deint_part = if job.source_interlaced {
            format!(",{}", deinterlace_filter_for_backend("software", "software"))
        } else {
            String::new()
        };
        if need_scale {
            format!(
                "hwdownload,format={}{},scale=w={}:h={},format={}",
                dl_fmt, deint_part, target_w, target_h, dst_sw_fmt
            )
        } else {
            format!(
                "hwdownload,format={}{},format={}",
                dl_fmt, deint_part, dst_sw_fmt
            )
        }
    } else {
        let deint_prefix = if job.source_interlaced {
            format!("{},", deinterlace_filter_for_backend("software", "software"))
        } else {
            String::new()
        };
        if need_scale {
            format!(
                "{}scale=w={}:h={},format={}",
                deint_prefix, target_w, target_h, dst_sw_fmt
            )
        } else {
            format!("{}format={}", deint_prefix, dst_sw_fmt)
        }
    }
}

/// Tier 3: `window_cmaf` execution (SW & zero-copy GPU VA-API / NVENC / QSV / VideoToolbox + Vulkan HDR).
pub fn run_window_cmaf(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    in_file: Option<File>,
    out_file: File,
    cancel: &Arc<CancelState>,
) -> JobResult {
    if !job.burn_subtitle_codec.trim().is_empty() {
        return JobResult::error(
            "unsupported",
            true,
            format!(
                "bitmap subtitle burn-in ('{}') is not supported in goby-gpu-helper",
                job.burn_subtitle_codec.trim()
            ),
        );
    }
    let preserve_hdr = should_preserve_hdr(job);
    let allow_vk_hdr = can_run_vulkan_hdr(job, hw);
    if is_dolby_vision_source(&job.source_hdr) && !preserve_hdr && !allow_vk_hdr {
        return JobResult::error(
            "unsupported",
            false,
            "dolby vision tone-mapping requires vulkan libplacebo filter",
        );
    }
    if (job.filter_backend.eq_ignore_ascii_case("vulkan") && !allow_vk_hdr)
        || has_unsupported_filter_graph(&job.filter_graph, allow_vk_hdr)
    {
        return JobResult::error(
            "unsupported",
            true,
            "vulkan libplacebo filter requested but unavailable on helper",
        );
    }

    let vcodec = if job.video_codec.is_empty() {
        "h264"
    } else {
        job.video_codec.as_str()
    };
    let use_hw_encode = is_hw_backend_name(&job.encode_backend);
    if use_hw_encode {
        let want = parse_hw_backend_type(&job.encode_backend);
        if hw.hw_device_ctx.is_none() || want != hw.hw_device_type {
            return JobResult::error(
                "unsupported",
                true,
                format!(
                    "requested encode_backend '{}' unavailable on warm helper (active '{}')",
                    job.encode_backend, hw.hw_backend
                ),
            );
        }
    }
    let want_hw_decode = is_hw_backend_name(&job.decode_backend);
    let dec_hw_type = parse_hw_backend_type(&job.decode_backend);
    if want_hw_decode && (hw.hw_device_ctx.is_none() || dec_hw_type != hw.hw_device_type) {
        return JobResult::error(
            "unsupported",
            true,
            format!(
                "requested decode_backend '{}' unavailable on warm helper (active '{}')",
                job.decode_backend, hw.hw_backend
            ),
        );
    }

    let Some(enc_name) = resolve_video_encoder_name(vcodec, &job.encode_backend) else {
        return JobResult::error(
            "unsupported",
            true,
            format!(
                "unsupported video_codec '{}' for backend '{}'",
                vcodec, job.encode_backend
            ),
        );
    };
    let has_enc = unsafe {
        let n = to_cstring(enc_name).unwrap();
        !ffi::avcodec_find_encoder_by_name(n.as_ptr()).is_null()
            || (enc_name == "libsvtav1" && {
                let fb = to_cstring("libaom-av1").unwrap();
                !ffi::avcodec_find_encoder_by_name(fb.as_ptr()).is_null()
            })
    };
    if !has_enc {
        return JobResult::error(
            "unsupported",
            true,
            format!("video encoder '{}' not compiled into libavcodec", enc_name),
        );
    }

    let output_fmt = match job.output_container.trim().to_ascii_lowercase().as_str() {
        "mkv" | "matroska" => "matroska",
        "webm" => "webm",
        _ => "mp4",
    };
    let session_key = StreamSessionKey::from_job(job, in_file.as_ref(), output_fmt);

    let framing = if output_fmt == "mp4"
        && !job.mode.eq_ignore_ascii_case("progressive")
        && !job
            .output_framing
            .eq_ignore_ascii_case(crate::mediaframe::FRAMING_RAW_FMP4)
    {
        let grid_ms = if job.grid_duration_ms > 0 {
            job.grid_duration_ms
        } else {
            4000
        };
        let start_seg = if job.start_segment >= 0 {
            job.start_segment as u32
        } else {
            (job.start_ms.max(0) / grid_ms) as u32
        };
        let start_seq = start_seg.saturating_add(1);
        Some(crate::mediaframe::MediaFrameConfig {
            stream_epoch: job.stream_epoch,
            grid_duration_ms: grid_ms,
            anchor_start_ms: job.start_ms,
            start_sequence: start_seq,
            start_segment: start_seg,
            schedule: Vec::new(),
            track_flags: crate::mediaframe::FLAG_VIDEO,
        })
    } else {
        None
    };

    let mut ofmt = match AvFormatOutput::open_container_framed(output_fmt, out_file, cancel, framing) {
        Ok(o) => o,
        Err(res) => return res,
    };

    // Fast path: check out a matching warm CachedStreamSession to skip
    // avformat_open_input, avformat_find_stream_info, and all avcodec_open2 calls.
    let mut reused_session = false;
    let mut header_written = false;
    let mut vp = VideoEncPipe::new(hw);

    let (mut ifmt, vidx, in_vstream, mut vdec_ctx, hw_dec_op, mut ap) =
        if let Some(mut sess) = session_key.as_ref().and_then(|k| hw.take_cached_stream(k)) {
            let mut attached = false;
            if let Some(v_out) =
                sess.attach_video_out_stream(ofmt.as_mut_ptr(), vcodec, mktag_hvc1())
            {
                if sess.audio.prepare_for_seek(job, ofmt.as_mut_ptr()).is_ok() {
                    if let (Some(vgraph), Some(venc_ctx)) =
                        (sess.vgraph.take(), sess.venc_ctx.take())
                    {
                        vp.attach_cached_session(
                            job,
                            sess.in_vstream,
                            v_out,
                            vgraph,
                            venc_ctx,
                            sess.dec_frames_epoch,
                            sess.venc_last_internal_pts,
                            sess.venc_name,
                            sess.venc_use_hw,
                        );
                        sess.ifmt.reset_for_seek();
                        unsafe {
                            ffi::avcodec_flush_buffers(sess.vdec_ctx.as_mut_ptr());
                        }
                        let herr =
                            write_output_header(ofmt.as_mut_ptr(), output_fmt, vp.chunk_ms);
                        if herr >= 0 {
                            ofmt.flush_pb();
                            header_written = true;
                            reused_session = true;
                            attached = true;
                        }
                    }
                }
            }
            if attached {
                drop(in_file);
                (
                    sess.ifmt,
                    sess.vidx,
                    sess.in_vstream,
                    sess.vdec_ctx,
                    sess._vdec_opaque,
                    sess.audio,
                )
            } else {
                // Header/attach failed on reused output; bail cleanly without reusing.
                return if cancel.is_canceled_or_shutdown() {
                    JobResult::canceled(0)
                } else {
                    JobResult::error(
                        "mux_header_failed",
                        true,
                        "reused stream session failed writing output header",
                    )
                };
            }
        } else {
            let mut ifmt = match AvFormatInput::open(job, in_file, cancel) {
                Ok(i) => i,
                Err(res) => return res,
            };

            let vidx = job.video_stream_index.unwrap_or_else(|| unsafe {
                ffi::av_find_best_stream(
                    ifmt.as_mut_ptr(),
                    ffi::AVMEDIA_TYPE_VIDEO,
                    -1,
                    -1,
                    ptr::null_mut(),
                    0,
                )
            });
            let nb_streams = unsafe { (*ifmt.as_mut_ptr()).nb_streams };
            if vidx < 0 || (vidx as u32) >= nb_streams {
                return JobResult::error(
                    "invalid_stream",
                    true,
                    format!("video_stream_index {} is not a valid video stream", vidx),
                );
            }
            let in_vstream = unsafe { *(*ifmt.as_mut_ptr()).streams.add(vidx as usize) };
            if unsafe { (*(*in_vstream).codecpar).codec_type } != ffi::AVMEDIA_TYPE_VIDEO {
                return JobResult::error(
                    "invalid_stream",
                    true,
                    format!("video_stream_index {} is not a valid video stream", vidx),
                );
            }

            let vdec_id = unsafe { (*(*in_vstream).codecpar).codec_id };
            let vdec = unsafe { ffi::avcodec_find_decoder(vdec_id) };
            if vdec.is_null() {
                return JobResult::error(
                    "unsupported",
                    true,
                    format!("video decoder not found for codec_id {}", vdec_id as i32),
                );
            }

            let mut hw_dec_op = Box::new(HwDecodeOpaque {
                hw_pix_fmt: ffi::AV_PIX_FMT_NONE,
                hw: hw as *const PersistentHwState,
            });
            let mut vdec_ctx = match AvCodecCtx::alloc(vdec) {
                Some(c) => c,
                None => {
                    return JobResult::error("oom", false, "failed to alloc video decoder context")
                }
            };
            let err = unsafe {
                ffi::avcodec_parameters_to_context(vdec_ctx.as_mut_ptr(), (*in_vstream).codecpar)
            };
            if err < 0 {
                return JobResult::error(
                    "video_dec_init_failed",
                    true,
                    "video parameters_to_context failed",
                );
            }
            unsafe {
                (*vdec_ctx.as_mut_ptr()).thread_count = if job.threads > 0 { job.threads } else { 2 };
            }

            if want_hw_decode {
                if let Some(hw_dev) = hw.decoder_hw_device_ref(&job.decode_backend) {
                    unsafe {
                        let mut i = 0;
                        loop {
                            let cfg = ffi::avcodec_get_hw_config(vdec, i);
                            if cfg.is_null() {
                                break;
                            }
                            if ((*cfg).methods
                                & (ffi::AV_CODEC_HW_CONFIG_METHOD_HW_DEVICE_CTX as c_int))
                                != 0
                                && (*cfg).device_type == dec_hw_type
                            {
                                hw_dec_op.hw_pix_fmt = (*cfg).pix_fmt;
                                break;
                            }
                            i += 1;
                        }
                        if hw_dec_op.hw_pix_fmt != ffi::AV_PIX_FMT_NONE {
                            let ctx = vdec_ctx.as_mut_ptr();
                            (*ctx).hw_device_ctx = ffi::av_buffer_ref(hw_dev.as_ptr());
                            (*ctx).opaque = (&*hw_dec_op as *const HwDecodeOpaque) as *mut c_void;
                            (*ctx).get_format = Some(hw_get_format);
                            (*ctx).extra_hw_frames = 16;
                        }
                    }
                }
            }

            let open_err =
                unsafe { ffi::avcodec_open2(vdec_ctx.as_mut_ptr(), vdec, ptr::null_mut()) };
            if open_err < 0 {
                return JobResult::error(
                    "video_dec_open_failed",
                    true,
                    format!("open video decoder failed: {}", av_err_string(open_err)),
                );
            }

            // Reserve stream 0 for video before adding optional audio track (stream 1).
            vp.out_stream = unsafe { ffi::avformat_new_stream(ofmt.as_mut_ptr(), ptr::null()) };
            if vp.out_stream.is_null() {
                return JobResult::error("oom", false, "failed to allocate output video stream");
            }

            // Optional audio track in window_cmaf (enabled only if audio_codec && audio_stream_index >= 0).
            let audio_idx = job.audio_stream_index.unwrap_or(-1);
            let ap = if !job.audio_codec.is_empty() && audio_idx >= 0 {
                match AudioPipe::init(
                    job,
                    audio_idx,
                    &job.audio_codec,
                    ifmt.as_mut_ptr(),
                    ofmt.as_mut_ptr(),
                    false,
                ) {
                    Ok(pipe) => pipe,
                    Err(res) => return res,
                }
            } else {
                AudioPipe::disabled()
            };

            (ifmt, vidx, in_vstream, vdec_ctx, hw_dec_op, ap)
        };

    let res = run_window_cmaf_body(
        job,
        output_fmt,
        enc_name,
        use_hw_encode,
        reused_session,
        header_written,
        &mut ifmt,
        &mut ofmt,
        vidx,
        in_vstream,
        &mut vdec_ctx,
        &mut vp,
        &mut ap,
        cancel,
    );

    // Return the warm stateful session back to PersistentHwState on clean cancel
    // or non-drained completion so consecutive seeks skip demuxer & codec reopen.
    if (res.ok || res.canceled) && !cancel.is_shutdown() {
        if let Some(key) = session_key {
            if ifmt.is_seekable() && ap.can_reuse_for_session() {
                if let Some((vgraph, venc_ctx, dec_epoch, last_pts, vname, vhw)) =
                    vp.take_for_session()
                {
                    hw.return_cached_stream(CachedStreamSession {
                        key,
                        venc_ctx: Some(venc_ctx),
                        venc_last_internal_pts: last_pts,
                        venc_name: vname,
                        venc_use_hw: vhw,
                        vgraph: Some(vgraph),
                        dec_frames_epoch: dec_epoch,
                        audio: ap,
                        vdec_ctx,
                        vidx,
                        in_vstream,
                        ifmt,
                        _vdec_opaque: hw_dec_op,
                    });
                }
            }
        }
    }

    res
}

#[allow(clippy::too_many_arguments)]
fn run_window_cmaf_body(
    job: &JobStartPayload,
    output_fmt: &str,
    enc_name: &'static str,
    use_hw_encode: bool,
    reused_session: bool,
    mut header_written: bool,
    ifmt: &mut AvFormatInput,
    ofmt: &mut AvFormatOutput,
    vidx: i32,
    in_vstream: *mut ffi::AVStream,
    vdec_ctx: &mut AvCodecCtx,
    vp: &mut VideoEncPipe<'_>,
    ap: &mut AudioPipe,
    cancel: &Arc<CancelState>,
) -> JobResult {
    let nopts = av_nopts();
    let is_seekable = ifmt.is_seekable();
    let start_time = unsafe { (*ifmt.as_mut_ptr()).start_time };
    let mut base_us = if start_time != nopts { start_time } else { 0 };
    let mut trim_enabled = false;
    let mut target_start_us = base_us;

    if is_seekable && (job.start_ms > 0 || reused_session) {
        let mut seek_ms = job.start_ms.max(0);
        if job.pre_roll_ms > 0 {
            seek_ms = if job.pre_roll_ms < seek_ms {
                seek_ms - job.pre_roll_ms
            } else {
                0
            };
        }
        if seek_ms > 0 || reused_session {
            let serr = unsafe {
                ffi::av_seek_frame(
                    ifmt.as_mut_ptr(),
                    -1,
                    base_us + seek_ms * 1000,
                    ffi::AVSEEK_FLAG_BACKWARD as c_int,
                )
            };
            if serr < 0 && reused_session {
                return JobResult::error(
                    "seek_failed",
                    true,
                    format!("in-place av_seek_frame failed: {}", av_err_string(serr)),
                );
            }
        }
        trim_enabled = job.start_ms > 0;
        target_start_us = base_us + job.start_ms.max(0) * 1000;
    } else if !is_seekable && job.pre_roll_ms > 0 {
        trim_enabled = true;
        target_start_us = base_us + job.pre_roll_ms * 1000;
    }

    let (Some(mut pkt), Some(mut venc_pkt), Some(mut vdec_frame), Some(mut vfilt_frame)) = (
        AvPacket::alloc(),
        AvPacket::alloc(),
        AvFrame::alloc(),
        AvFrame::alloc(),
    ) else {
        return JobResult::error(
            "oom",
            false,
            "failed to allocate video packet/frame buffers",
        );
    };

    let eagain = av_err_eagain();
    let eof = av_err_eof();
    let mut first_ts_seen = start_time != nopts;
    let mut rel_origin_set = trim_enabled;
    let mut rel_origin_us = target_start_us;
    let mut video_reached_end = false;

    while !video_reached_end {
        if cancel.is_canceled_or_shutdown() {
            return JobResult::canceled(vp.encoded_frames);
        }
        let err = unsafe { ffi::av_read_frame(ifmt.as_mut_ptr(), pkt.as_mut_ptr()) };
        if err == eof {
            break;
        }
        if err < 0 {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(vp.encoded_frames);
            }
            return JobResult::error(
                "read_failed",
                false,
                format!("av_read_frame failed: {}", av_err_string(err)),
            );
        }

        let stream_idx = unsafe { (*pkt.as_ptr()).stream_index };
        if stream_idx == vidx {
            if !first_ts_seen {
                let pkt_ts = unsafe {
                    let p = pkt.as_ptr();
                    if (*p).pts != nopts {
                        (*p).pts
                    } else {
                        (*p).dts
                    }
                };
                if pkt_ts != nopts {
                    first_ts_seen = true;
                    base_us = unsafe {
                        ffi::av_rescale_q(
                            pkt_ts,
                            (*in_vstream).time_base,
                            rational(1, 1_000_000),
                        )
                    };
                    target_start_us = if !is_seekable && job.pre_roll_ms > 0 {
                        base_us + job.pre_roll_ms * 1000
                    } else {
                        base_us
                    };
                    rel_origin_us = target_start_us;
                }
            }

            loop {
                let serr = unsafe { ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), pkt.as_ptr()) };
                let resend = serr == eagain;
                if serr < 0 && !resend {
                    pkt.unref();
                    return JobResult::error(
                        "video_decode_failed",
                        true,
                        format!("avcodec_send_packet failed: {}", av_err_string(serr)),
                    );
                }
                if !resend {
                    pkt.unref();
                }

                let mut got_frame = false;
                loop {
                    if cancel.is_canceled_or_shutdown() {
                        pkt.unref();
                        return JobResult::canceled(vp.encoded_frames);
                    }
                    let rerr = unsafe {
                        ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), vdec_frame.as_mut_ptr())
                    };
                    if rerr == eagain || rerr == eof {
                        break;
                    }
                    if rerr < 0 {
                        pkt.unref();
                        return JobResult::error(
                            "video_decode_failed",
                            true,
                            format!("avcodec_receive_frame failed: {}", av_err_string(rerr)),
                        );
                    }
                    got_frame = true;

                    let fts = unsafe {
                        let fp = vdec_frame.as_mut_ptr();
                        let t = if (*fp).best_effort_timestamp != nopts {
                            (*fp).best_effort_timestamp
                        } else {
                            (*fp).pts
                        };
                        (*fp).pts = t;
                        t
                    };

                    if trim_enabled && fts != nopts {
                        let frame_us = unsafe {
                            ffi::av_rescale_q(fts, (*in_vstream).time_base, rational(1, 1_000_000))
                        };
                        if frame_us < target_start_us {
                            vdec_frame.unref();
                            continue;
                        }
                    }

                    if !vp.initialized {
                        if let Err(res) = vp.init(
                            job,
                            ifmt.as_mut_ptr(),
                            in_vstream,
                            ofmt.as_mut_ptr(),
                            vdec_frame.as_ptr(),
                            enc_name,
                            use_hw_encode,
                        ) {
                            vdec_frame.unref();
                            pkt.unref();
                            return res;
                        }
                        let herr = write_output_header(ofmt.as_mut_ptr(), output_fmt, vp.chunk_ms);
                        if herr < 0 {
                            vdec_frame.unref();
                            pkt.unref();
                            if cancel.is_canceled_or_shutdown() {
                                return JobResult::canceled(vp.encoded_frames);
                            }
                            return JobResult::error(
                                "mux_header_failed",
                                true,
                                format!("avformat_write_header failed: {}", av_err_string(herr)),
                            );
                        }
                        ofmt.flush_pb();
                        header_written = true;
                        if ap.enabled {
                            let aerr = ap.flush_pending(ofmt.as_mut_ptr());
                            if aerr < 0 {
                                vdec_frame.unref();
                                pkt.unref();
                                if cancel.is_canceled_or_shutdown() {
                                    return JobResult::canceled(vp.encoded_frames);
                                }
                                return JobResult::error(
                                    "mux_write_failed",
                                    false,
                                    "failed flushing pending audio packets",
                                );
                            }
                        }
                    }

                    let perr = vp.push_frame_to_graph(vdec_frame.as_mut_ptr());
                    vdec_frame.unref();
                    if perr < 0 {
                        pkt.unref();
                        return JobResult::error(
                            "filter_failed",
                            true,
                            format!("buffersrc_add_frame failed: {}", av_err_string(perr)),
                        );
                    }

                    let eerr = vp.pull_and_encode(
                        job,
                        ofmt.as_mut_ptr(),
                        vfilt_frame.as_mut_ptr(),
                        venc_pkt.as_mut_ptr(),
                        target_start_us,
                        &mut rel_origin_set,
                        &mut rel_origin_us,
                        &mut video_reached_end,
                        cancel,
                    );
                    if eerr < 0 {
                        pkt.unref();
                        if cancel.is_canceled_or_shutdown() {
                            return JobResult::canceled(vp.encoded_frames);
                        }
                        return JobResult::error(
                            "video_encode_failed",
                            false,
                            format!("video encode failed: {}", av_err_string(eerr)),
                        );
                    }
                    if video_reached_end {
                        break;
                    }
                }
                if !resend || !got_frame || video_reached_end {
                    pkt.unref();
                    break;
                }
            }
        } else if ap.enabled && stream_idx == ap.in_stream_idx {
            if !first_ts_seen {
                let pkt_ts = unsafe {
                    let p = pkt.as_ptr();
                    if (*p).pts != nopts {
                        (*p).pts
                    } else {
                        (*p).dts
                    }
                };
                if pkt_ts != nopts {
                    first_ts_seen = true;
                    base_us = unsafe {
                        ffi::av_rescale_q(
                            pkt_ts,
                            (*ap.in_stream).time_base,
                            rational(1, 1_000_000),
                        )
                    };
                    target_start_us = if !is_seekable && job.pre_roll_ms > 0 {
                        base_us + job.pre_roll_ms * 1000
                    } else {
                        base_us
                    };
                    rel_origin_us = target_start_us;
                }
            }
            let aerr = ap.process_packet(
                pkt.as_mut_ptr(),
                ofmt.as_mut_ptr(),
                header_written,
                trim_enabled,
                target_start_us,
                job.start_ms,
                job.duration_ms,
                cancel,
            );
            pkt.unref();
            if aerr < 0 {
                if cancel.is_canceled_or_shutdown() {
                    return JobResult::canceled(vp.encoded_frames);
                }
                return JobResult::error(
                    "audio_encode_failed",
                    false,
                    format!("window audio encode failed: {}", av_err_string(aerr)),
                );
            }
        } else {
            pkt.unref();
        }
    }

    if cancel.is_canceled_or_shutdown() {
        return JobResult::canceled(vp.encoded_frames);
    }

    // Flush video decoder -> filter graph -> encoder.
    if !video_reached_end {
        unsafe {
            let _ = ffi::avcodec_send_packet(vdec_ctx.as_mut_ptr(), ptr::null());
        }
        loop {
            if cancel.is_canceled_or_shutdown() {
                return JobResult::canceled(vp.encoded_frames);
            }
            let rerr = unsafe {
                ffi::avcodec_receive_frame(vdec_ctx.as_mut_ptr(), vdec_frame.as_mut_ptr())
            };
            if rerr == eagain || rerr == eof || rerr < 0 {
                break;
            }

            let fts = unsafe {
                let fp = vdec_frame.as_mut_ptr();
                let t = if (*fp).best_effort_timestamp != nopts {
                    (*fp).best_effort_timestamp
                } else {
                    (*fp).pts
                };
                (*fp).pts = t;
                t
            };

            if trim_enabled && fts != nopts {
                let frame_us = unsafe {
                    ffi::av_rescale_q(fts, (*in_vstream).time_base, rational(1, 1_000_000))
                };
                if frame_us < target_start_us {
                    vdec_frame.unref();
                    continue;
                }
            }
            if !vp.initialized {
                if let Err(res) = vp.init(
                    job,
                    ifmt.as_mut_ptr(),
                    in_vstream,
                    ofmt.as_mut_ptr(),
                    vdec_frame.as_ptr(),
                    enc_name,
                    use_hw_encode,
                ) {
                    vdec_frame.unref();
                    return res;
                }
                let herr = write_output_header(ofmt.as_mut_ptr(), output_fmt, vp.chunk_ms);
                if herr < 0 {
                    vdec_frame.unref();
                    return JobResult::error(
                        "mux_header_failed",
                        true,
                        "avformat_write_header failed",
                    );
                }
                header_written = true;
                if ap.enabled {
                    let _ = ap.flush_pending(ofmt.as_mut_ptr());
                }
            }
            let perr = vp.push_frame_to_graph(vdec_frame.as_mut_ptr());
            vdec_frame.unref();
            if perr < 0 {
                break;
            }
            let eerr = vp.pull_and_encode(
                job,
                ofmt.as_mut_ptr(),
                vfilt_frame.as_mut_ptr(),
                venc_pkt.as_mut_ptr(),
                target_start_us,
                &mut rel_origin_set,
                &mut rel_origin_us,
                &mut video_reached_end,
                cancel,
            );
            if eerr < 0 || video_reached_end {
                break;
            }
        }
    }

    if vp.initialized && !cancel.is_canceled_or_shutdown() {
        if !video_reached_end {
            if vp.owns_graph() {
                unsafe {
                    let _ = ffi::av_buffersrc_add_frame_flags(vp.src_ctx, ptr::null_mut(), 0);
                }
            }
            let pull_rc = vp.pull_and_encode(
                job,
                ofmt.as_mut_ptr(),
                vfilt_frame.as_mut_ptr(),
                venc_pkt.as_mut_ptr(),
                target_start_us,
                &mut rel_origin_set,
                &mut rel_origin_us,
                &mut video_reached_end,
                cancel,
            );
            if pull_rc < 0 && !cancel.is_canceled_or_shutdown() {
                vp.filter_failed = true;
            }
        }
        vp.enc_drained = true;
        unsafe {
            let _ = ffi::avcodec_send_frame(vp.enc_ctx.as_mut().unwrap().as_mut_ptr(), ptr::null());
        }
        let derr = vp.drain_encoder(ofmt.as_mut_ptr(), venc_pkt.as_mut_ptr(), cancel);
        if derr < 0 && !cancel.is_canceled_or_shutdown() {
            return JobResult::error(
                "video_flush_failed",
                false,
                format!("video flush failed: {}", av_err_string(derr)),
            );
        }
        if derr >= 0 && !cancel.is_canceled_or_shutdown() {
            vp.try_reset_drained_encoder();
        }
    }

    if header_written && ap.enabled && !cancel.is_canceled_or_shutdown() {
        let aerr = ap.flush(
            ofmt.as_mut_ptr(),
            true,
            trim_enabled,
            target_start_us,
            cancel,
        );
        if aerr < 0 && !cancel.is_canceled_or_shutdown() {
            return JobResult::error(
                "audio_flush_failed",
                false,
                format!("audio flush failed: {}", av_err_string(aerr)),
            );
        }
    }

    if header_written && !cancel.is_canceled_or_shutdown() {
        let terr = unsafe { ffi::av_write_trailer(ofmt.as_mut_ptr()) };
        if terr < 0 && !cancel.is_canceled_or_shutdown() {
            return JobResult::error(
                "mux_trailer_failed",
                false,
                format!("av_write_trailer failed: {}", av_err_string(terr)),
            );
        }
        ofmt.flush_pb();
        ofmt.finish_framing();
    }

    let frames = vp.encoded_frames;
    if cancel.is_canceled_or_shutdown() {
        JobResult::canceled(frames)
    } else if ofmt.write_failed() {
        JobResult::error("output_write_failed", false, "output pipe write failed")
    } else if !header_written {
        JobResult::error(
            "no_frames",
            true,
            "no video frames produced in requested window",
        )
    } else {
        JobResult::success(frames)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn chunk_duration_resolution_matches_grid_rules() {
        assert_eq!(resolve_chunk_duration_ms(4000, 0), 500);
        assert_eq!(resolve_chunk_duration_ms(2000, 0), 500);
        assert_eq!(resolve_chunk_duration_ms(1000, 0), 0);
        assert_eq!(resolve_chunk_duration_ms(4000, -1), 0);
        assert_eq!(resolve_chunk_duration_ms(4000, 500), 500);
        assert_eq!(resolve_chunk_duration_ms(4000, 4000), 0);
        assert_eq!(resolve_chunk_duration_ms(0, 0), 500);
    }

    #[test]
    fn first_chunk_duration_resolution_halves_initial_chunk() {
        assert_eq!(resolve_first_chunk_duration_ms(500), 250);
        assert_eq!(resolve_first_chunk_duration_ms(400), 200);
        assert_eq!(resolve_first_chunk_duration_ms(1000), 250);
        assert_eq!(resolve_first_chunk_duration_ms(250), 250);
        assert_eq!(resolve_first_chunk_duration_ms(0), 0);
    }

    #[test]
    fn encoder_name_resolution_covers_all_backends() {
        assert_eq!(resolve_video_encoder_name("h264", ""), Some("libx264"));
        assert_eq!(
            resolve_video_encoder_name("hevc", "software"),
            Some("libx265")
        );
        assert_eq!(
            resolve_video_encoder_name("h264", "vaapi"),
            Some("h264_vaapi")
        );
        assert_eq!(
            resolve_video_encoder_name("hevc", "nvenc"),
            Some("hevc_nvenc")
        );
        assert_eq!(resolve_video_encoder_name("av1", "qsv"), Some("av1_qsv"));
        assert_eq!(
            resolve_video_encoder_name("h264", "videotoolbox"),
            Some("h264_videotoolbox")
        );
        assert_eq!(
            resolve_video_encoder_name("hevc", "videotoolbox"),
            Some("hevc_videotoolbox")
        );
        assert_eq!(resolve_video_encoder_name("av1", "videotoolbox"), None);
        assert_eq!(resolve_video_encoder_name("vp9", "vaapi"), None);
    }

    #[test]
    fn deinterlace_filter_for_backend_covers_all_vendors() {
        assert_eq!(
            deinterlace_filter_for_backend("cuda", "cuda"),
            "yadif_cuda=mode=0:parity=-1:deint=1"
        );
        assert_eq!(
            deinterlace_filter_for_backend("software", "cuda"),
            "yadif_cuda=mode=0:parity=-1:deint=1"
        );
        assert_eq!(
            deinterlace_filter_for_backend("qsv", "qsv"),
            "vpp_qsv=deinterlace=2"
        );
        assert_eq!(
            deinterlace_filter_for_backend("", "qsv"),
            "vpp_qsv=deinterlace=2"
        );
        assert_eq!(
            deinterlace_filter_for_backend("vaapi", "vaapi"),
            "bwdif=mode=0:parity=-1:deint=1"
        );
        assert_eq!(
            deinterlace_filter_for_backend("videotoolbox", "videotoolbox"),
            "bwdif=mode=0:parity=-1:deint=1"
        );
        assert_eq!(
            deinterlace_filter_for_backend("software", "software"),
            "bwdif=mode=0:parity=-1:deint=1"
        );
    }

    #[test]
    fn interlaced_and_videotoolbox_filter_descr_match_pixel_formats() {
        let cuda_job = JobStartPayload {
            source_interlaced: true,
            decode_backend: "cuda".to_string(),
            filter_backend: "cuda".to_string(),
            encode_backend: "nvenc".to_string(),
            ..Default::default()
        };
        let cuda_fg = build_filter_descr(
            &cuda_job,
            true,
            ffi::AV_PIX_FMT_CUDA,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            true,
            1280,
            720,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(
            cuda_fg,
            "yadif_cuda=mode=0:parity=-1:deint=1,scale_cuda=w=1280:h=720:format=nv12"
        );

        let qsv_job = JobStartPayload {
            source_interlaced: true,
            decode_backend: "qsv".to_string(),
            filter_backend: "qsv".to_string(),
            encode_backend: "qsv".to_string(),
            ..Default::default()
        };
        let qsv_fg = build_filter_descr(
            &qsv_job,
            true,
            ffi::AV_PIX_FMT_QSV,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            false,
            0,
            0,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(qsv_fg, "vpp_qsv=deinterlace=2");

        let vaapi_job = JobStartPayload {
            source_interlaced: true,
            decode_backend: "vaapi".to_string(),
            filter_backend: "vaapi".to_string(),
            encode_backend: "vaapi".to_string(),
            ..Default::default()
        };
        let vaapi_fg = build_filter_descr(
            &vaapi_job,
            true,
            ffi::AV_PIX_FMT_VAAPI,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            true,
            1280,
            720,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(vaapi_fg.starts_with("hwdownload,format=nv12,bwdif=mode=0:parity=-1:deint=1,"));
        assert!(vaapi_fg.contains("hwupload=extra_hw_frames=64,scale_vaapi=w=1280:h=720:format=nv12"));
        assert!(!vaapi_fg.contains("deinterlace_vaapi"));

        let vt_job = JobStartPayload {
            source_interlaced: false,
            decode_backend: "videotoolbox".to_string(),
            encode_backend: "videotoolbox".to_string(),
            ..Default::default()
        };
        let vt_passthru = build_filter_descr(
            &vt_job,
            true,
            ffi::AV_PIX_FMT_VIDEOTOOLBOX,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            false,
            0,
            0,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(vt_passthru, "null");

        let vt_interlaced = JobStartPayload {
            source_interlaced: true,
            decode_backend: "videotoolbox".to_string(),
            encode_backend: "videotoolbox".to_string(),
            ..Default::default()
        };
        let vt_fg = build_filter_descr(
            &vt_interlaced,
            true,
            ffi::AV_PIX_FMT_VIDEOTOOLBOX,
            ffi::AV_PIX_FMT_NV12,
            true,
            false,
            false,
            true,
            1280,
            720,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(
            vt_fg,
            "hwdownload,format=nv12,bwdif=mode=0:parity=-1:deint=1,scale=w=1280:h=720,format=nv12"
        );
    }

    #[test]
    fn preserve_hdr_rules_reject_h264_and_dolby_vision() {
        let mut job = JobStartPayload {
            preserve_hdr: true,
            source_hdr: "hdr10".to_string(),
            video_codec: "hevc".to_string(),
            ..Default::default()
        };
        assert!(should_preserve_hdr(&job));

        job.video_codec = "h264".to_string();
        assert!(!should_preserve_hdr(&job));

        job.video_codec = "hevc".to_string();
        job.source_hdr = "dolbyvision".to_string();
        assert!(!should_preserve_hdr(&job));
    }

    #[test]
    fn vulkan_hdr_filter_descr_honors_vaapi_reverse_hwmap_flag() {
        let job = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            video_codec: "h264".to_string(),
            encode_backend: "vaapi".to_string(),
            filter_backend: "vulkan".to_string(),
            ..Default::default()
        };

        let zero_copy = build_filter_descr(
            &job,
            true,
            ffi::AV_PIX_FMT_VAAPI,
            ffi::AV_PIX_FMT_P010LE,
            true,
            true,
            true,
            true,
            1920,
            1080,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(zero_copy.contains("hwmap=derive_device=vaapi:reverse=1"));
        assert!(!zero_copy.contains("hwdownload"));
        assert!(!zero_copy.contains("hwupload"));

        let safe_fallback = build_filter_descr(
            &job,
            true,
            ffi::AV_PIX_FMT_VAAPI,
            ffi::AV_PIX_FMT_P010LE,
            true,
            true,
            false,
            true,
            1920,
            1080,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(!safe_fallback.contains("reverse=1"));
        assert!(safe_fallback.contains("hwdownload,format=nv12"));
        assert!(safe_fallback.contains("hwupload=extra_hw_frames=64"));
    }

    #[test]
    fn cached_vgraph_matches_requires_matching_non_empty_stream_key() {
        use crate::hw::CachedVideoGraph;

        let graph = AvFilterGraph::alloc().expect("alloc filter graph");
        let base_key = VideoGraphKey {
            stream_key: "a10:r1:h264_1080p:video".to_string(),
            hw_frames_data: 0x1000,
            filter_descr: "scale_vaapi=w=1920:h=1080:format=nv12".to_string(),
            width: 3840,
            height: 2160,
            format: ffi::AV_PIX_FMT_VAAPI as i32,
            sw_format: ffi::AV_PIX_FMT_NV12,
            color_space: ffi::AVCOL_SPC_BT709,
            color_range: ffi::AVCOL_RANGE_MPEG,
            color_primaries: ffi::AVCOL_PRI_BT709,
            color_trc: ffi::AVCOL_TRC_BT709,
            tb_num: 1,
            tb_den: 90000,
            sar_num: 1,
            sar_den: 1,
            fr_num: 24,
            fr_den: 1,
            use_vulkan_hdr: false,
            preserve_hdr: false,
            vaapi_vulkan_reverse_hwmap: false,
            source_interlaced: false,
            threads: 2,
        };
        let cached = CachedVideoGraph {
            _graph: graph,
            src_ctx: ptr::null_mut(),
            sink_ctx: ptr::null_mut(),
            stream_key: base_key.stream_key.clone(),
            hw_frames_data: base_key.hw_frames_data,
            filter_descr: base_key.filter_descr.clone(),
            width: base_key.width,
            height: base_key.height,
            format: base_key.format,
            sw_format: base_key.sw_format,
            color_space: base_key.color_space,
            color_range: base_key.color_range,
            color_primaries: base_key.color_primaries,
            color_trc: base_key.color_trc,
            tb_num: base_key.tb_num,
            tb_den: base_key.tb_den,
            sar_num: base_key.sar_num,
            sar_den: base_key.sar_den,
            fr_num: base_key.fr_num,
            fr_den: base_key.fr_den,
            use_vulkan_hdr: base_key.use_vulkan_hdr,
            preserve_hdr: base_key.preserve_hdr,
            vaapi_vulkan_reverse_hwmap: base_key.vaapi_vulkan_reverse_hwmap,
            source_interlaced: base_key.source_interlaced,
            threads: base_key.threads,
            last_pushed_pts: av_nopts(),
        };

        assert!(cached.matches(&base_key));

        let mut other_movie = base_key.clone();
        other_movie.stream_key = "a99:r1:h264_1080p:video".to_string();
        assert!(!cached.matches(&other_movie));

        let mut empty_key = base_key.clone();
        empty_key.stream_key = String::new();
        assert!(!cached.matches(&empty_key));

        let mut interlaced_key = base_key.clone();
        interlaced_key.source_interlaced = true;
        assert!(!cached.matches(&interlaced_key));
    }

    #[test]
    fn video_enc_pipe_try_reset_drained_encoder_respects_encoder_flush_cap() {
        let hw = PersistentHwState::software_only();
        let mut vp = VideoEncPipe::new(&hw);
        vp.enc_drained = true;
        assert!(!vp.try_reset_drained_encoder());
        assert!(vp.enc_drained);

        // Open a lightweight software video encoder (mpeg4 / libx264) and verify
        // try_reset_drained_encoder clears enc_drained strictly when the codec
        // advertises AV_CODEC_CAP_ENCODER_FLUSH.
        let codec = ["mpeg4", "libx264"]
            .iter()
            .find_map(|name| {
                let c = to_cstring(name)?;
                let p = unsafe { ffi::avcodec_find_encoder_by_name(c.as_ptr()) };
                if p.is_null() { None } else { Some(p) }
            });
        let Some(enc) = codec else {
            return;
        };
        let mut enc_ctx = AvCodecCtx::alloc(enc).expect("alloc video enc ctx");
        let open_rc = unsafe {
            let ep = enc_ctx.as_mut_ptr();
            (*ep).width = 64;
            (*ep).height = 64;
            (*ep).pix_fmt = ffi::AV_PIX_FMT_YUV420P;
            (*ep).time_base = rational(1, 25);
            (*ep).framerate = rational(25, 1);
            ffi::avcodec_open2(ep, enc, ptr::null_mut())
        };
        assert!(open_rc >= 0, "open test video encoder failed: {}", open_rc);

        let supports_flush = unsafe { crate::av::codec_supports_encoder_flush(enc_ctx.as_ptr()) };
        vp.enc_ctx = Some(enc_ctx);
        vp.enc_drained = true;
        let reset_ok = vp.try_reset_drained_encoder();
        assert_eq!(reset_ok, supports_flush);
        assert_eq!(vp.enc_drained, !supports_flush);
    }
}
