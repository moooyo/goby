use std::ffi::{c_void, CStr};
use std::ptr;

use goby_helper_wire::{JobResult, JobStartPayload};
use goby_libav::{av_err_string, ffi, pix_fmt_name, to_cstring, AvFilterGraph};
use crate::hw::PersistentHwState;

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

/// Reports whether a Dolby Vision job carries an HDR10-compatible base layer
/// (Profile 7 or Profile 8.1) that can preserve 10-bit HDR10 or fall back to
/// software PQ tone-mapping when Vulkan `libplacebo` is unavailable.
/// Profile 5 (IPTPQc2) and unknown Profile 0 always return false.
pub fn is_hdr10_compat_dolby_vision(job: &JobStartPayload) -> bool {
    if !is_dolby_vision_source(&job.source_hdr) {
        return false;
    }
    if job.dv_profile == 5 {
        return false;
    }
    job.dv_bl_compat_id == 1
        || job.dv_profile == 7
        || (job.dv_profile == 8 && job.dv_bl_compat_id == 0)
}

pub fn should_preserve_hdr(job: &JobStartPayload) -> bool {
    if !job.preserve_hdr {
        return false;
    }
    if !is_hdr_source(&job.source_hdr) {
        return false;
    }
    if is_dolby_vision_source(&job.source_hdr) && !is_hdr10_compat_dolby_vision(job) {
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
    has_av_filter_named("libplacebo")
}

/// Reports whether NVIDIA zero-copy `tonemap_cuda` can tone-map an HDR10/HLG
/// (non-Dolby-Vision) stream directly in CUDA VRAM without PCIe round-trips.
pub fn can_run_cuda_hdr(job: &JobStartPayload, hw: &PersistentHwState) -> bool {
    if !is_hdr_source(&job.source_hdr) || is_dolby_vision_source(&job.source_hdr) {
        return false;
    }
    if should_preserve_hdr(job) || job.source_interlaced {
        return false;
    }
    if !job.burn_subtitle_path.is_empty() || has_bitmap_subtitle_burn(job) {
        return false;
    }
    if !(job.encode_backend.eq_ignore_ascii_case("nvenc")
        || job.encode_backend.eq_ignore_ascii_case("cuda"))
    {
        return false;
    }
    if !(job.filter_backend.eq_ignore_ascii_case("cuda")
        || job.filter_backend.eq_ignore_ascii_case("nvenc"))
    {
        return false;
    }
    if hw.hw_device_type != ffi::AV_HWDEVICE_TYPE_CUDA || hw.hw_device_ctx.is_none() {
        return false;
    }
    has_av_filter_named("tonemap_cuda")
}

/// Reports whether Intel QSV `vpp_qsv=tonemap=1` can tone-map a non-Dolby-Vision
/// HDR10/HLG stream in QSV VRAM when Vulkan `libplacebo` is not selected.
pub fn can_run_qsv_hdr(job: &JobStartPayload, hw: &PersistentHwState) -> bool {
    if !is_hdr_source(&job.source_hdr) || is_dolby_vision_source(&job.source_hdr) {
        return false;
    }
    if should_preserve_hdr(job) || job.source_interlaced {
        return false;
    }
    if !job.burn_subtitle_path.is_empty() || has_bitmap_subtitle_burn(job) {
        return false;
    }
    if !job.encode_backend.eq_ignore_ascii_case("qsv")
        || !job.filter_backend.eq_ignore_ascii_case("qsv")
    {
        return false;
    }
    if hw.hw_device_type != ffi::AV_HWDEVICE_TYPE_QSV || hw.hw_device_ctx.is_none() {
        return false;
    }
    has_av_filter_named("vpp_qsv")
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

const HDR_SIDEDATA_STRIP: &str = "sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA,\
    sidedata=mode=delete:type=CONTENT_LIGHT_LEVEL,\
    sidedata=mode=delete:type=DYNAMIC_HDR_PLUS,\
    sidedata=mode=delete:type=DOVI_RPU_BUFFER,\
    sidedata=mode=delete:type=DOVI_METADATA";

pub(super) fn has_bitmap_subtitle_burn(job: &JobStartPayload) -> bool {
    !job.burn_subtitle_codec.trim().is_empty() && job.burn_subtitle_stream_index.unwrap_or(-1) >= 0
}

/// Reports whether HDR->SDR tone-mapping must run in a dedicated pre-blend
/// filter graph before `BitmapSubtitleBurner::composite_onto_frame`, ensuring
/// BT.709 SDR subtitle pixels are blended onto tone-mapped SDR frames rather
/// than raw 10-bit PQ/HLG/Dolby Vision pixels.
pub(super) fn should_tonemap_before_bitmap_burn(job: &JobStartPayload) -> bool {
    has_bitmap_subtitle_burn(job) && is_hdr_source(&job.source_hdr) && !should_preserve_hdr(job)
}

fn build_text_subtitle_filter(job: &JobStartPayload) -> String {
    let escaped = escape_ffmpeg_filter_path(&job.burn_subtitle_path);
    if !job.burn_subtitle_fonts_dir.is_empty() {
        let escaped_fonts = escape_ffmpeg_filter_path(&job.burn_subtitle_fonts_dir);
        format!(
            "subtitles=filename='{}':fontsdir='{}'",
            escaped, escaped_fonts
        )
    } else {
        format!("subtitles=filename='{}'", escaped)
    }
}

const LIBPLACEBO_PEAK_DETECT_OPTS: &str =
    "peak_detect=1:scene_threshold_low=1.0:scene_threshold_high=3.0";

fn build_sw_hdr_tonemap_chain_with_caps(
    source_hdr: &str,
    need_scale: bool,
    target_w: i32,
    target_h: i32,
    dst_sw_fmt: &str,
    has_zscale_tonemap: bool,
) -> String {
    let scale_prefix = if need_scale {
        format!("scale=w={}:h={},", target_w, target_h)
    } else {
        String::new()
    };
    if has_zscale_tonemap {
        let tin = if is_hlg_source(source_hdr) {
            "arib-std-b67"
        } else {
            "smpte2084"
        };
        format!(
            "{}zscale=pin=bt2020:min=bt2020nc:tin={}:t=linear:npl=100,format=gbrpf32le,\
            zscale=p=bt709,tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format={},{}",
            scale_prefix, tin, dst_sw_fmt, HDR_SIDEDATA_STRIP
        )
    } else {
        format!("{}format={},{}", scale_prefix, dst_sw_fmt, HDR_SIDEDATA_STRIP)
    }
}

fn build_sw_hdr_tonemap_chain(
    source_hdr: &str,
    need_scale: bool,
    target_w: i32,
    target_h: i32,
    dst_sw_fmt: &str,
) -> String {
    build_sw_hdr_tonemap_chain_with_caps(
        source_hdr,
        need_scale,
        target_w,
        target_h,
        dst_sw_fmt,
        has_av_filter_named("zscale") && has_av_filter_named("tonemap"),
    )
}

/// Builds the pre-blend HDR->SDR tone-mapping filter graph that leaves SDR
/// BT.709 frames in CPU memory (`dst_cpu_fmt`) so `BitmapSubtitleBurner` can
/// alpha-blend PGS/VobSub/DVB subtitles onto SDR pixels before upload/encoding.
pub(super) fn build_hdr_tonemap_cpu_filter_descr(
    job: &JobStartPayload,
    use_vulkan_hdr: bool,
    need_scale: bool,
    target_w: i32,
    target_h: i32,
    dst_cpu_fmt: &str,
) -> String {
    if use_vulkan_hdr {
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
        format!(
            "libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
            color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:{},\
            format={},{}",
            scale_part,
            dst_cpu_fmt,
            apply_dv,
            LIBPLACEBO_PEAK_DETECT_OPTS,
            dst_cpu_fmt,
            HDR_SIDEDATA_STRIP
        )
    } else {
        let deint_prefix = if job.source_interlaced {
            format!("{},", deinterlace_filter_for_backend("software", "software"))
        } else {
            String::new()
        };
        format!(
            "{}{}",
            deint_prefix,
            build_sw_hdr_tonemap_chain(
                &job.source_hdr,
                need_scale,
                target_w,
                target_h,
                dst_cpu_fmt
            )
        )
    }
}

pub fn deinterlace_filter_for_backend(filter_backend: &str, decode_backend: &str) -> &'static str {
    // Only use zero-copy deinterlace_vaapi when filter_backend explicitly opted
    // into "vaapi" (meaning the startup 1-frame micro-probe verified it safe).
    if filter_backend.eq_ignore_ascii_case("vaapi") {
        return "deinterlace_vaapi=mode=default";
    }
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
        // Safe CPU bwdif for software, videotoolbox, and unverified vaapi (AMD gfx1150).
        "bwdif=mode=0:parity=-1:deint=1"
    }
}

#[allow(clippy::too_many_arguments)]
pub(super) fn configure_filter_graph(
    hw: &PersistentHwState,
    filter_descr: &str,
    graph_threads: i32,
    frame_fmt: i32,
    src_tb: ffi::AVRational,
    frame_w: i32,
    frame_h: i32,
    src_sar: ffi::AVRational,
    src_fr: ffi::AVRational,
    color_space: ffi::AVColorSpace,
    color_range: ffi::AVColorRange,
    frame_hw_frames: *mut ffi::AVBufferRef,
    use_vulkan_hdr: bool,
) -> Result<(AvFilterGraph, *mut ffi::AVFilterContext, *mut ffi::AVFilterContext), JobResult> {
    let mut graph = AvFilterGraph::alloc()
        .ok_or_else(|| JobResult::error("oom", false, "failed to allocate AVFilterGraph"))?;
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

    let descr_cstr = to_cstring(filter_descr).ok_or_else(|| {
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
    // For Vulkan HDR graphs:
    //   - VA-API -> Vulkan: single forward hwmap + libplacebo bind to vulkan_ctx;
    //     post-libplacebo reverse hwmap / hwupload bind to hw_device_ctx.
    //   - QSV -> VA-API -> Vulkan: first forward hwmap binds to vaapi_parent_ctx,
    //     second forward hwmap + libplacebo bind to vulkan_ctx, and post-libplacebo
    //     hwupload binds to hw_device_ctx (QSV).
    unsafe {
        let nb_filters = (*graph.as_mut_ptr()).nb_filters;
        let filters = (*graph.as_mut_ptr()).filters;
        let mut hwmaps_before_placebo = 0usize;
        for i in 0..nb_filters {
            let fc = *filters.add(i as usize);
            let fname = if !(*fc).filter.is_null() && !(*(*fc).filter).name.is_null() {
                CStr::from_ptr((*(*fc).filter).name).to_str().unwrap_or("")
            } else {
                ""
            };
            if fname == "libplacebo" {
                break;
            }
            if fname == "hwmap" {
                hwmaps_before_placebo += 1;
            }
        }
        let qsv_two_stage_hwmap = use_vulkan_hdr
            && hw.hw_device_type == ffi::AV_HWDEVICE_TYPE_QSV
            && hw.vaapi_parent_ctx.is_some()
            && hwmaps_before_placebo >= 2;

        let mut seen_libplacebo = false;
        let mut hwmap_idx = 0usize;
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
            let dev = if use_vulkan_hdr && hw.vulkan_ctx.is_some() && fname == "libplacebo" {
                hw.vulkan_ctx.as_ref()
            } else if use_vulkan_hdr
                && hw.vulkan_ctx.is_some()
                && fname == "hwmap"
                && !seen_libplacebo
            {
                let cur_idx = hwmap_idx;
                hwmap_idx += 1;
                if qsv_two_stage_hwmap && cur_idx == 0 {
                    hw.vaapi_parent_ctx.as_ref()
                } else {
                    hw.vulkan_ctx.as_ref()
                }
            } else {
                hw.hw_device_ctx.as_ref()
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

    Ok((graph, src_ctx, sink_ctx))
}

#[derive(Debug, Clone, Copy, Default)]
pub(super) struct HdrFilterCapabilities {
    pub use_vulkan_hdr: bool,
    pub use_cuda_hdr: bool,
    pub use_qsv_hdr: bool,
    pub use_reverse_hwmap: bool,
    pub has_qsv_vaapi_parent: bool,
}

#[cfg(test)]
#[allow(clippy::too_many_arguments)]
pub(super) fn build_filter_descr(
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
    build_filter_descr_ex(
        job,
        decoded_hw,
        frame_fmt,
        src_sw_fmt,
        use_hw_encode,
        HdrFilterCapabilities {
            use_vulkan_hdr,
            use_cuda_hdr: false,
            use_qsv_hdr: false,
            use_reverse_hwmap,
            has_qsv_vaapi_parent: false,
        },
        need_scale,
        target_w,
        target_h,
        dst_depth,
        dst_hw_fmt,
        dst_sw_fmt,
    )
}

#[allow(clippy::too_many_arguments)]
pub(super) fn build_filter_descr_ex(
    job: &JobStartPayload,
    decoded_hw: bool,
    frame_fmt: ffi::AVPixelFormat,
    src_sw_fmt: ffi::AVPixelFormat,
    use_hw_encode: bool,
    caps: HdrFilterCapabilities,
    need_scale: bool,
    target_w: i32,
    target_h: i32,
    dst_depth: i32,
    dst_hw_fmt: &str,
    dst_sw_fmt: &str,
) -> String {
    // When bitmap subtitle burn-in is active on an HDR->SDR job, pipeline.rs
    // runs the HDR->SDR tone-map graph BEFORE BitmapSubtitleBurner so BT.709
    // SDR subtitles are blended onto SDR frames instead of raw PQ/HLG/DoVi.
    // The post-blend VideoEncPipe graph therefore only formats/uploads the
    // already tone-mapped (and deinterlaced, if applicable) SDR CPU frames.
    let pre_tonemapped_for_bitmap = should_tonemap_before_bitmap_burn(job);
    let effective_vulkan_hdr = caps.use_vulkan_hdr && !pre_tonemapped_for_bitmap;
    let effective_cuda_hdr = caps.use_cuda_hdr && !pre_tonemapped_for_bitmap;
    let effective_qsv_hdr = caps.use_qsv_hdr && !pre_tonemapped_for_bitmap;
    let need_sw_hdr = is_hdr_source(&job.source_hdr)
        && !should_preserve_hdr(job)
        && !effective_vulkan_hdr
        && !effective_cuda_hdr
        && !effective_qsv_hdr
        && !pre_tonemapped_for_bitmap;
    let need_burn_sub = !job.burn_subtitle_path.is_empty();
    let effective_interlaced = job.source_interlaced && !pre_tonemapped_for_bitmap;
    let want_sw = if dst_depth == 10 {
        ffi::AV_PIX_FMT_P010LE
    } else {
        ffi::AV_PIX_FMT_NV12
    };

    // NVIDIA zero-copy CUDA HDR10/HLG -> SDR tone-mapping without PCIe round-trips.
    if effective_cuda_hdr && use_hw_encode && !need_burn_sub {
        let scale_suffix = if need_scale {
            format!(",scale_cuda=w={}:h={}:format={}", target_w, target_h, dst_hw_fmt)
        } else {
            String::new()
        };
        if decoded_hw && frame_fmt == ffi::AV_PIX_FMT_CUDA {
            return format!(
                "tonemap_cuda=tonemap=bt2390:format={}:desat=0{},{}",
                dst_hw_fmt, scale_suffix, HDR_SIDEDATA_STRIP
            );
        } else if !decoded_hw {
            return format!(
                "hwupload_cuda,tonemap_cuda=tonemap=bt2390:format={}:desat=0{},{}",
                dst_hw_fmt, scale_suffix, HDR_SIDEDATA_STRIP
            );
        }
    }

    // Intel QSV zero-copy vpp_qsv HDR10/HLG -> SDR tone-mapping when selected.
    if effective_qsv_hdr
        && decoded_hw
        && frame_fmt == ffi::AV_PIX_FMT_QSV
        && use_hw_encode
        && !need_burn_sub
    {
        let scale_suffix = if need_scale {
            format!(",scale_qsv=w={}:h={}:format={}", target_w, target_h, dst_hw_fmt)
        } else {
            String::new()
        };
        return format!(
            "vpp_qsv=tonemap=1:format={}{},{}",
            dst_hw_fmt, scale_suffix, HDR_SIDEDATA_STRIP
        );
    }

    // Vulkan libplacebo HDR->SDR tone-mapping MUST run BEFORE text subtitle
    // burn-in so subtitles are composited onto BT.709 SDR frames rather than
    // skipping tone-mapping altogether.
    if effective_vulkan_hdr {
        // Persistent Vulkan libplacebo HDR->SDR BT.2390 tone-mapping + fused GPU scale.
        // Forward 'hwmap' and 'libplacebo' bind to persistent vulkan_ctx (with QSV
        // first mapping via vaapi_parent_ctx when available) while post-libplacebo
        // reverse hwmap / hwupload bind to persistent hw_device_ctx.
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
        let sub_part = if need_burn_sub {
            format!(",{},format={}", build_text_subtitle_filter(job), lp_fmt)
        } else {
            String::new()
        };
        let upload_part = if use_hw_encode
            && (job.encode_backend.eq_ignore_ascii_case("vaapi")
                || job.encode_backend.eq_ignore_ascii_case("qsv"))
        {
            ",hwupload=extra_hw_frames=64"
        } else {
            ""
        };

        if decoded_hw && frame_fmt == ffi::AV_PIX_FMT_VAAPI {
            if caps.use_reverse_hwmap
                && use_hw_encode
                && !need_burn_sub
                && job.encode_backend.eq_ignore_ascii_case("vaapi")
            {
                return format!(
                    "hwmap,libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
                    color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:{},\
                    {},hwmap=derive_device=vaapi:reverse=1",
                    scale_part, lp_fmt, apply_dv, LIBPLACEBO_PEAK_DETECT_OPTS, HDR_SIDEDATA_STRIP
                );
            } else {
                return format!(
                    "hwmap,libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
                    color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:{},\
                    hwdownload,format={},{}{}{}",
                    scale_part,
                    lp_fmt,
                    apply_dv,
                    LIBPLACEBO_PEAK_DETECT_OPTS,
                    lp_fmt,
                    HDR_SIDEDATA_STRIP,
                    sub_part,
                    upload_part
                );
            }
        } else if decoded_hw
            && frame_fmt == ffi::AV_PIX_FMT_QSV
            && caps.has_qsv_vaapi_parent
        {
            return format!(
                "hwmap=derive_device=vaapi,hwmap=derive_device=vulkan,\
                libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
                color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:{},\
                hwdownload,format={},{}{}{}",
                scale_part,
                lp_fmt,
                apply_dv,
                LIBPLACEBO_PEAK_DETECT_OPTS,
                lp_fmt,
                HDR_SIDEDATA_STRIP,
                sub_part,
                upload_part
            );
        } else if decoded_hw {
            let dl_fmt = pix_fmt_name(src_sw_fmt).unwrap_or_else(|| "p010le".to_string());
            return format!(
                "hwdownload,format={},libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
                color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:{},\
                format={},{}{}{}",
                dl_fmt,
                scale_part,
                lp_fmt,
                apply_dv,
                LIBPLACEBO_PEAK_DETECT_OPTS,
                lp_fmt,
                HDR_SIDEDATA_STRIP,
                sub_part,
                upload_part
            );
        } else {
            return format!(
                "libplacebo={}format={}:colorspace=bt709:color_primaries=bt709:\
                color_trc=bt709:range=tv:apply_dolbyvision={}:tonemapping=bt.2390:{},\
                format={},{}{}{}",
                scale_part,
                lp_fmt,
                apply_dv,
                LIBPLACEBO_PEAK_DETECT_OPTS,
                lp_fmt,
                HDR_SIDEDATA_STRIP,
                sub_part,
                upload_part
            );
        }
    }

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
        if effective_interlaced {
            chain.push(deinterlace_filter_for_backend("software", "software").to_string());
        }
        if need_sw_hdr {
            chain.push(build_sw_hdr_tonemap_chain(
                &job.source_hdr,
                need_scale,
                target_w,
                target_h,
                if use_hw_encode { dst_hw_fmt } else { dst_sw_fmt },
            ));
        } else if need_scale {
            chain.push(format!("scale=w={}:h={}", target_w, target_h));
        }
        if need_burn_sub {
            chain.push(build_text_subtitle_filter(job));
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

    if decoded_hw
        && frame_fmt == ffi::AV_PIX_FMT_VAAPI
        && use_hw_encode
        && job.encode_backend.eq_ignore_ascii_case("vaapi")
    {
        if effective_interlaced {
            if job.filter_backend.eq_ignore_ascii_case("vaapi") {
                // Zero-copy VA-API VPP deinterlace (only selected when startup micro-probe verified it safe).
                let deint = deinterlace_filter_for_backend("vaapi", "vaapi");
                if need_scale {
                    format!(
                        "{},scale_vaapi=w={}:h={}:format={}",
                        deint, target_w, target_h, dst_hw_fmt
                    )
                } else if src_sw_fmt != want_sw {
                    format!("{},scale_vaapi=format={}", deint, dst_hw_fmt)
                } else {
                    deint.to_string()
                }
            } else {
                // Unverified VA-API (e.g. AMD gfx1150): download to CPU bwdif
                // and re-upload to VA-API for hardware scaling and encoding.
                let dl_fmt = pix_fmt_name(src_sw_fmt).unwrap_or_else(|| "nv12".to_string());
                let deint = deinterlace_filter_for_backend("software", "vaapi");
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
            }
        } else {
            // 100% zero-copy GPU VA-API decode -> scale_vaapi -> VA-API encode.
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
        let deint_prefix = if effective_interlaced {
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
        if effective_interlaced {
            let deint = deinterlace_filter_for_backend(&job.filter_backend, "cuda");
            if need_scale {
                format!(
                    "{},scale_cuda=w={}:h={}:format={}",
                    deint, target_w, target_h, dst_hw_fmt
                )
            } else if src_sw_fmt != want_sw {
                format!("{},scale_cuda=format={}", deint, dst_hw_fmt)
            } else {
                deint.to_string()
            }
        } else if need_scale {
            format!(
                "scale_cuda=w={}:h={}:format={}",
                target_w, target_h, dst_hw_fmt
            )
        } else if src_sw_fmt != want_sw {
            format!("scale_cuda=format={}", dst_hw_fmt)
        } else {
            "null".to_string()
        }
    } else if !decoded_hw
        && use_hw_encode
        && (job.encode_backend.eq_ignore_ascii_case("nvenc")
            || job.encode_backend.eq_ignore_ascii_case("cuda"))
    {
        let deint_prefix = if effective_interlaced {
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
        if effective_interlaced {
            let deint = deinterlace_filter_for_backend(&job.filter_backend, "qsv");
            if need_scale {
                format!(
                    "{},scale_qsv=w={}:h={}:format={}",
                    deint, target_w, target_h, dst_hw_fmt
                )
            } else if src_sw_fmt != want_sw {
                format!("{},vpp_qsv=format={}", deint, dst_hw_fmt)
            } else {
                deint.to_string()
            }
        } else if need_scale {
            format!(
                "scale_qsv=w={}:h={}:format={}",
                target_w, target_h, dst_hw_fmt
            )
        } else if src_sw_fmt != want_sw {
            format!("vpp_qsv=format={}", dst_hw_fmt)
        } else {
            "null".to_string()
        }
    } else if !decoded_hw && use_hw_encode && job.encode_backend.eq_ignore_ascii_case("qsv") {
        let deint_prefix = if effective_interlaced {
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
        if !effective_interlaced && !need_scale && src_sw_fmt == want_sw {
            "null".to_string()
        } else {
            let dl_fmt = pix_fmt_name(src_sw_fmt).unwrap_or_else(|| "nv12".to_string());
            let deint_part = if effective_interlaced {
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
        let deint_prefix = if effective_interlaced {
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
        let deint_part = if effective_interlaced {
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
        let deint_prefix = if effective_interlaced {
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hdr10_vaapi_with_text_subtitle_burn_runs_libplacebo_before_subtitles() {
        let job = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            video_codec: "h264".to_string(),
            decode_backend: "vaapi".to_string(),
            filter_backend: "vulkan".to_string(),
            encode_backend: "vaapi".to_string(),
            burn_subtitle_path: "/tmp/sub.ass".to_string(),
            burn_subtitle_fonts_dir: "/tmp/fonts".to_string(),
            ..Default::default()
        };

        // Even when reverse_hwmap is true, text subtitle burn-in must download
        // post-libplacebo SDR frames to CPU before subtitles= and re-upload.
        let fg = build_filter_descr(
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

        let lp_pos = fg.find("libplacebo=").expect("must include libplacebo");
        let dl_pos = fg.find("hwdownload,format=nv12").expect("must download SDR frame");
        let sub_pos = fg.find("subtitles=filename='/tmp/sub.ass':fontsdir='/tmp/fonts'").expect("must include subtitles=");
        let up_pos = fg.find("hwupload=extra_hw_frames=64").expect("must re-upload to vaapi");

        assert!(lp_pos < dl_pos, "libplacebo must precede hwdownload: {}", fg);
        assert!(dl_pos < sub_pos, "hwdownload must precede subtitles=: {}", fg);
        assert!(sub_pos < up_pos, "subtitles= must precede hwupload: {}", fg);
        assert!(!fg.contains("reverse=1"), "must not use reverse hwmap when burning text subtitles: {}", fg);
    }

    #[test]
    fn dovi_cuda_and_sw_with_text_subtitle_burn_run_libplacebo_before_subtitles() {
        // Dolby Vision decodes in SW (!decoded_hw) to preserve RPU side data.
        let dovi_nvenc_job = JobStartPayload {
            source_hdr: "dolbyvision".to_string(),
            video_codec: "h264".to_string(),
            filter_backend: "vulkan".to_string(),
            encode_backend: "nvenc".to_string(),
            burn_subtitle_path: "/tmp/ep1.srt".to_string(),
            ..Default::default()
        };
        let fg_nvenc = build_filter_descr(
            &dovi_nvenc_job,
            false,
            ffi::AV_PIX_FMT_YUV420P10LE,
            ffi::AV_PIX_FMT_YUV420P10LE,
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
        let lp_pos = fg_nvenc.find("libplacebo=").expect("nvenc must include libplacebo");
        let sub_pos = fg_nvenc.find("subtitles=filename='/tmp/ep1.srt'").expect("nvenc must include subtitles=");
        assert!(lp_pos < sub_pos, "libplacebo must precede subtitles=: {}", fg_nvenc);
        assert!(fg_nvenc.contains("apply_dolbyvision=1"), "must enable apply_dolbyvision=1: {}", fg_nvenc);
        assert!(fg_nvenc.ends_with(",format=nv12"), "nvenc expects CPU nv12 output without hwupload: {}", fg_nvenc);
        assert!(!fg_nvenc.contains("hwupload"));

        // Software encode path for DoVi + text subtitle burn-in.
        let dovi_sw_job = JobStartPayload {
            source_hdr: "dolbyvision".to_string(),
            video_codec: "h264".to_string(),
            filter_backend: "vulkan".to_string(),
            encode_backend: "software".to_string(),
            burn_subtitle_path: "/tmp/ep1.srt".to_string(),
            ..Default::default()
        };
        let fg_sw = build_filter_descr(
            &dovi_sw_job,
            false,
            ffi::AV_PIX_FMT_YUV420P10LE,
            ffi::AV_PIX_FMT_YUV420P10LE,
            false,
            true,
            false,
            false,
            0,
            0,
            8,
            "nv12",
            "yuv420p",
        );
        let sw_lp = fg_sw.find("libplacebo=").expect("sw must include libplacebo");
        let sw_sub = fg_sw.find("subtitles=filename='/tmp/ep1.srt'").expect("sw must include subtitles=");
        assert!(sw_lp < sw_sub, "libplacebo must precede subtitles= for SW encode: {}", fg_sw);
        assert!(fg_sw.contains("apply_dolbyvision=1"));
        assert!(fg_sw.ends_with(",format=yuv420p"), "sw encode must output yuv420p: {}", fg_sw);
    }

    #[test]
    fn hdr_bitmap_subtitle_burn_splits_tonemap_before_blend_and_upload_after() {
        let pgs_hdr_job = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            video_codec: "h264".to_string(),
            filter_backend: "vulkan".to_string(),
            encode_backend: "vaapi".to_string(),
            burn_subtitle_codec: "pgs".to_string(),
            burn_subtitle_stream_index: Some(2),
            ..Default::default()
        };
        assert!(should_tonemap_before_bitmap_burn(&pgs_hdr_job));

        // Pre-blend graph tone-maps to CPU nv12 SDR without uploading to VA-API.
        let pre = build_hdr_tonemap_cpu_filter_descr(&pgs_hdr_job, true, true, 1920, 1080, "nv12");
        assert!(pre.contains("libplacebo=w=1920:h=1080:format=nv12:"));
        assert!(pre.contains("apply_dolbyvision=0"));
        assert!(pre.contains("sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA"));
        assert!(!pre.contains("hwupload"));
        assert!(!pre.contains("reverse=1"));

        // Post-blend graph only uploads the blended SDR nv12 frame to VA-API.
        let post = build_filter_descr(
            &pgs_hdr_job,
            false,
            ffi::AV_PIX_FMT_NV12,
            ffi::AV_PIX_FMT_NV12,
            true,
            true,
            true,
            false,
            1920,
            1080,
            8,
            "nv12",
            "yuv420p",
        );
        assert_eq!(post, "format=nv12,hwupload=extra_hw_frames=64");
        assert!(!post.contains("libplacebo"));

        // Dolby Vision + PGS sets apply_dolbyvision=1 in the pre-blend graph.
        let mut dovi_pgs = pgs_hdr_job.clone();
        dovi_pgs.source_hdr = "dolbyvision".to_string();
        assert!(should_tonemap_before_bitmap_burn(&dovi_pgs));
        let pre_dv = build_hdr_tonemap_cpu_filter_descr(&dovi_pgs, true, false, 0, 0, "nv12");
        assert!(pre_dv.contains("apply_dolbyvision=1"));

        // SDR + PGS and HDR preserve + PGS do NOT trigger pre-blend tone-mapping.
        let sdr_pgs = JobStartPayload {
            burn_subtitle_codec: "pgs".to_string(),
            burn_subtitle_stream_index: Some(2),
            ..Default::default()
        };
        assert!(!should_tonemap_before_bitmap_burn(&sdr_pgs));

        let preserve_pgs = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            preserve_hdr: true,
            video_codec: "hevc".to_string(),
            burn_subtitle_codec: "pgs".to_string(),
            burn_subtitle_stream_index: Some(2),
            ..Default::default()
        };
        assert!(!should_tonemap_before_bitmap_burn(&preserve_pgs));
    }

    #[test]
    fn cuda_qsv_and_vt_same_res_p010le_to_nv12_emit_format_conversion_instead_of_null() {
        // CUDA same-res 10-bit P010LE -> 8-bit NV12 must emit scale_cuda=format=nv12.
        let cuda_job = JobStartPayload {
            decode_backend: "cuda".to_string(),
            filter_backend: "cuda".to_string(),
            encode_backend: "nvenc".to_string(),
            ..Default::default()
        };
        let cuda_p010 = build_filter_descr(
            &cuda_job,
            true,
            ffi::AV_PIX_FMT_CUDA,
            ffi::AV_PIX_FMT_P010LE,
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
        assert_eq!(cuda_p010, "scale_cuda=format=nv12");

        // CUDA same-res NV12 -> NV12 keeps zero-copy "null" passthrough.
        let cuda_nv12 = build_filter_descr(
            &cuda_job,
            true,
            ffi::AV_PIX_FMT_CUDA,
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
        assert_eq!(cuda_nv12, "null");

        // CUDA interlaced same-res P010LE -> NV12 appends scale_cuda=format=nv12.
        let mut cuda_interlaced = cuda_job.clone();
        cuda_interlaced.source_interlaced = true;
        let cuda_int_p010 = build_filter_descr(
            &cuda_interlaced,
            true,
            ffi::AV_PIX_FMT_CUDA,
            ffi::AV_PIX_FMT_P010LE,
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
        assert_eq!(
            cuda_int_p010,
            "yadif_cuda=mode=0:parity=-1:deint=1,scale_cuda=format=nv12"
        );

        // QSV same-res 10-bit P010LE -> 8-bit NV12 must emit vpp_qsv=format=nv12.
        let qsv_job = JobStartPayload {
            decode_backend: "qsv".to_string(),
            filter_backend: "qsv".to_string(),
            encode_backend: "qsv".to_string(),
            ..Default::default()
        };
        let qsv_p010 = build_filter_descr(
            &qsv_job,
            true,
            ffi::AV_PIX_FMT_QSV,
            ffi::AV_PIX_FMT_P010LE,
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
        assert_eq!(qsv_p010, "vpp_qsv=format=nv12");

        // QSV same-res NV12 -> NV12 keeps zero-copy "null" passthrough.
        let qsv_nv12 = build_filter_descr(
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
        assert_eq!(qsv_nv12, "null");

        // QSV interlaced same-res P010LE -> NV12 appends vpp_qsv=format=nv12.
        let mut qsv_interlaced = qsv_job.clone();
        qsv_interlaced.source_interlaced = true;
        let qsv_int_p010 = build_filter_descr(
            &qsv_interlaced,
            true,
            ffi::AV_PIX_FMT_QSV,
            ffi::AV_PIX_FMT_P010LE,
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
        assert_eq!(qsv_int_p010, "vpp_qsv=deinterlace=2,vpp_qsv=format=nv12");

        // VideoToolbox same-res 10-bit P010LE -> 8-bit NV12 must convert instead of "null".
        let vt_job = JobStartPayload {
            decode_backend: "videotoolbox".to_string(),
            encode_backend: "videotoolbox".to_string(),
            ..Default::default()
        };
        let vt_p010 = build_filter_descr(
            &vt_job,
            true,
            ffi::AV_PIX_FMT_VIDEOTOOLBOX,
            ffi::AV_PIX_FMT_P010LE,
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
        assert_eq!(vt_p010, "hwdownload,format=p010le,format=nv12");
    }

    #[test]
    fn libplacebo_enables_dynamic_peak_detection_and_qsv_two_stage_hwmap() {
        let qsv_hdr_job = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            video_codec: "h264".to_string(),
            decode_backend: "qsv".to_string(),
            filter_backend: "vulkan".to_string(),
            encode_backend: "qsv".to_string(),
            ..Default::default()
        };
        let fg = build_filter_descr_ex(
            &qsv_hdr_job,
            true,
            ffi::AV_PIX_FMT_QSV,
            ffi::AV_PIX_FMT_P010LE,
            true,
            HdrFilterCapabilities {
                use_vulkan_hdr: true,
                has_qsv_vaapi_parent: true,
                ..Default::default()
            },
            true,
            1920,
            1080,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(
            fg.starts_with("hwmap=derive_device=vaapi,hwmap=derive_device=vulkan,libplacebo="),
            "QSV with VA-API parent must derive VA-API -> Vulkan: {}",
            fg
        );
        assert!(
            fg.contains("peak_detect=1:scene_threshold_low=1.0:scene_threshold_high=3.0"),
            "libplacebo must enable dynamic peak detection: {}",
            fg
        );
        assert!(!fg.contains("peak_detect=0"));
    }

    #[test]
    fn nvidia_tonemap_cuda_and_qsv_vpp_tonemap_stay_zero_copy() {
        let nv_job = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            video_codec: "h264".to_string(),
            decode_backend: "cuda".to_string(),
            filter_backend: "cuda".to_string(),
            encode_backend: "nvenc".to_string(),
            ..Default::default()
        };
        let fg_scaled = build_filter_descr_ex(
            &nv_job,
            true,
            ffi::AV_PIX_FMT_CUDA,
            ffi::AV_PIX_FMT_P010LE,
            true,
            HdrFilterCapabilities {
                use_cuda_hdr: true,
                ..Default::default()
            },
            true,
            1920,
            1080,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(fg_scaled.starts_with(
            "tonemap_cuda=tonemap=bt2390:format=nv12:desat=0,scale_cuda=w=1920:h=1080:format=nv12,"
        ));
        assert!(!fg_scaled.contains("hwdownload"));
        assert!(!fg_scaled.contains("hwupload"));

        let fg_same = build_filter_descr_ex(
            &nv_job,
            true,
            ffi::AV_PIX_FMT_CUDA,
            ffi::AV_PIX_FMT_P010LE,
            true,
            HdrFilterCapabilities {
                use_cuda_hdr: true,
                ..Default::default()
            },
            false,
            0,
            0,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(fg_same.starts_with("tonemap_cuda=tonemap=bt2390:format=nv12:desat=0,"));
        assert!(!fg_same.contains("scale_cuda"));

        let qsv_job = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            video_codec: "h264".to_string(),
            decode_backend: "qsv".to_string(),
            filter_backend: "qsv".to_string(),
            encode_backend: "qsv".to_string(),
            ..Default::default()
        };
        let fg_qsv = build_filter_descr_ex(
            &qsv_job,
            true,
            ffi::AV_PIX_FMT_QSV,
            ffi::AV_PIX_FMT_P010LE,
            true,
            HdrFilterCapabilities {
                use_qsv_hdr: true,
                ..Default::default()
            },
            true,
            1920,
            1080,
            8,
            "nv12",
            "yuv420p",
        );
        assert!(fg_qsv.starts_with(
            "vpp_qsv=tonemap=1:format=nv12,scale_qsv=w=1920:h=1080:format=nv12,"
        ));
    }

    #[test]
    fn sw_hdr_tonemap_chain_sets_explicit_zscale_color_tags_for_pq_and_hlg() {
        let pq = build_sw_hdr_tonemap_chain_with_caps("hdr10", true, 1920, 1080, "yuv420p", true);
        assert!(pq.contains("zscale=pin=bt2020:min=bt2020nc:tin=smpte2084:t=linear:npl=100"));
        assert!(pq.contains("tonemap=hable:desat=0"));
        assert!(pq.contains("zscale=t=bt709:m=bt709:r=tv"));

        let hlg = build_sw_hdr_tonemap_chain_with_caps("hlg", false, 0, 0, "nv12", true);
        assert!(hlg.contains("zscale=pin=bt2020:min=bt2020nc:tin=arib-std-b67:t=linear:npl=100"));
        assert!(!hlg.contains("scale=w="));

        // DoVi Profile 8.1 software fallback uses PQ (smpte2084) base layer tags.
        let dv81 = build_sw_hdr_tonemap_chain_with_caps("dolbyvision", false, 0, 0, "yuv420p", true);
        assert!(dv81.contains("zscale=pin=bt2020:min=bt2020nc:tin=smpte2084:t=linear:npl=100"));
    }

    #[test]
    fn dovi_profile_preserve_and_compat_rules_distinguish_p5_from_p7_and_p81() {
        let mk = |profile, compat| JobStartPayload {
            source_hdr: "dolbyvision".to_string(),
            dv_profile: profile,
            dv_bl_compat_id: compat,
            preserve_hdr: true,
            video_codec: "hevc".to_string(),
            ..Default::default()
        };
        assert!(!is_hdr10_compat_dolby_vision(&mk(5, 0)));
        assert!(!should_preserve_hdr(&mk(5, 0)));

        assert!(!is_hdr10_compat_dolby_vision(&mk(0, 0)));
        assert!(!should_preserve_hdr(&mk(0, 0)));

        assert!(is_hdr10_compat_dolby_vision(&mk(7, 6)));
        assert!(should_preserve_hdr(&mk(7, 6)));

        assert!(is_hdr10_compat_dolby_vision(&mk(8, 1)));
        assert!(should_preserve_hdr(&mk(8, 1)));

        assert!(is_hdr10_compat_dolby_vision(&mk(8, 0)));
        assert!(should_preserve_hdr(&mk(8, 0)));
    }
}
