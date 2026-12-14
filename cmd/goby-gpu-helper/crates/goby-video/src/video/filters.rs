use std::ffi::c_void;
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
/// software PQ tone-mapping when direct Vulkan `libplacebo` is unavailable.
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

/// Reports whether Intel QSV `vpp_qsv=tonemap=1` can tone-map a non-Dolby-Vision
/// HDR10/HLG stream on non-Vulkan QSV fallback hosts.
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
    let lower = fg.to_ascii_lowercase();
    if lower.contains("libplacebo") && !allow_vulkan_hdr {
        return true;
    }
    false
}

fn escape_ffmpeg_filter_path(path: &str) -> String {
    let mut out = String::with_capacity(path.len() + 8);
    for ch in path.chars() {
        match ch {
            '\\' => out.push_str("\\\\"),
            ':' => out.push_str("\\:"),
            '\'' => out.push_str("\\'"),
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

pub fn deinterlace_filter_for_backend(filter_backend: &str, decode_backend: &str) -> &'static str {
    let fb = if !filter_backend.is_empty() && !filter_backend.eq_ignore_ascii_case("software") {
        filter_backend
    } else {
        decode_backend
    };
    if fb.eq_ignore_ascii_case("qsv") {
        "vpp_qsv=deinterlace=2"
    } else {
        "bwdif=mode=0:parity=-1:deint=1"
    }
}

/// Configures a minimal fallback `AVFilterGraph` for non-Vulkan CPU hosts,
/// QSV/VideoToolbox fallback paths, or explicit custom `filter_graph` overrides.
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

    if let Some(ref dev_ref) = hw.hw_device_ctx {
        unsafe {
            let nb_filters = (*graph.as_mut_ptr()).nb_filters;
            let filters = (*graph.as_mut_ptr()).filters;
            for i in 0..nb_filters {
                let fc = *filters.add(i as usize);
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

/// Builds a minimal fallback `AVFilterGraph` string for hosts without Vulkan
/// `libplacebo` (CPU software fallback, Intel QSV, macOS VideoToolbox, or an
/// explicit custom `job.filter_graph`).
#[allow(clippy::too_many_arguments)]
pub(super) fn build_fallback_filter_descr(
    job: &JobStartPayload,
    decoded_hw: bool,
    frame_fmt: ffi::AVPixelFormat,
    src_sw_fmt: ffi::AVPixelFormat,
    use_hw_encode: bool,
    use_qsv_hdr: bool,
    need_scale: bool,
    target_w: i32,
    target_h: i32,
    dst_depth: i32,
    dst_hw_fmt: &str,
    dst_sw_fmt: &str,
) -> String {
    if !job.filter_graph.trim().is_empty() {
        return job.filter_graph.trim().to_string();
    }

    let need_sw_hdr =
        is_hdr_source(&job.source_hdr) && !should_preserve_hdr(job) && !use_qsv_hdr;
    let need_burn_sub = !job.burn_subtitle_path.is_empty();
    let want_sw = if dst_depth == 10 {
        ffi::AV_PIX_FMT_P010LE
    } else {
        ffi::AV_PIX_FMT_NV12
    };

    // Intel QSV zero-copy fallback (non-Vulkan QSV hosts).
    if use_qsv_hdr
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

    if !need_sw_hdr
        && !need_burn_sub
        && decoded_hw
        && frame_fmt == ffi::AV_PIX_FMT_QSV
        && use_hw_encode
        && job.encode_backend.eq_ignore_ascii_case("qsv")
    {
        if job.source_interlaced {
            let deint = deinterlace_filter_for_backend(&job.filter_backend, "qsv");
            return if need_scale {
                format!("{},scale_qsv=w={}:h={}:format={}", deint, target_w, target_h, dst_hw_fmt)
            } else if src_sw_fmt != want_sw {
                format!("{},vpp_qsv=format={}", deint, dst_hw_fmt)
            } else {
                deint.to_string()
            };
        }
        return if need_scale {
            format!("scale_qsv=w={}:h={}:format={}", target_w, target_h, dst_hw_fmt)
        } else if src_sw_fmt != want_sw {
            format!("vpp_qsv=format={}", dst_hw_fmt)
        } else {
            "null".to_string()
        };
    }

    // macOS VideoToolbox zero-copy passthrough when no scale/deint/format change is needed.
    if !need_sw_hdr
        && !need_burn_sub
        && !job.source_interlaced
        && !need_scale
        && decoded_hw
        && frame_fmt == ffi::AV_PIX_FMT_VIDEOTOOLBOX
        && use_hw_encode
        && job.encode_backend.eq_ignore_ascii_case("videotoolbox")
        && src_sw_fmt == want_sw
    {
        return "null".to_string();
    }

    // Minimal CPU fallback chain (also handles VideoToolbox / QSV / VA-API fallback upload).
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
    let out_fmt = if use_hw_encode { dst_hw_fmt } else { dst_sw_fmt };
    if need_sw_hdr {
        chain.push(build_sw_hdr_tonemap_chain(
            &job.source_hdr,
            need_scale,
            target_w,
            target_h,
            out_fmt,
        ));
    } else if need_scale {
        chain.push(format!("scale=w={}:h={}", target_w, target_h));
    }
    if need_burn_sub {
        let text = build_text_subtitle_filter(job);
        if should_preserve_hdr(job) && !is_hlg_source(&job.source_hdr) {
            // libass paints SDR values. Painting white directly into a PQ frame
            // would signal 10,000 nits. Convert only the transparent text layer
            // at 203-nit reference white, leaving the original HDR video intact.
            chain.push(format!(
                "format=yuv420p10le,split[video][canvas];\
                 [canvas]format=yuva420p10le,lutyuv=y=64:u=512:v=512:a=0,\
                 setparams=colorspace=bt709:range=limited,{text}:alpha=1,\
                 unpremultiply=inplace=1,\
                 zscale=pin=bt709:min=bt709:tin=iec61966-2-1:rin=tv:\
                 p=bt2020:m=bt2020nc:t=smpte2084:r=tv:npl=203,format=yuva420p10le[ink];\
                 [video][ink]overlay=format=yuv420p10:alpha=straight"
            ));
        } else {
            chain.push(text);
        }
    }
    if use_hw_encode {
        if !need_sw_hdr || need_burn_sub {
            chain.push(format!("format={}", dst_hw_fmt));
        }
        if job.encode_backend.eq_ignore_ascii_case("vaapi")
            || job.encode_backend.eq_ignore_ascii_case("qsv")
        {
            chain.push("hwupload=extra_hw_frames=64".to_string());
        }
    } else if !need_sw_hdr || need_burn_sub {
        chain.push(format!("format={}", dst_sw_fmt));
    }
    chain.join(",")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pq_text_fallback_converts_only_the_subtitle_layer() {
        let mut job = JobStartPayload {
            burn_subtitle_path: "/tmp/pq.ass".to_string(),
            video_codec: "hevc".to_string(),
            source_hdr: "hdr10".to_string(),
            preserve_hdr: true,
            ..Default::default()
        };
        let graph = |job: &JobStartPayload| {
            build_fallback_filter_descr(
                job, false, ffi::AV_PIX_FMT_YUV420P10LE, ffi::AV_PIX_FMT_YUV420P10LE,
                false, false, false, 0, 0, 10, "p010le", "yuv420p10le",
            )
        };
        let pq = graph(&job);
        assert!(pq.contains("split[video][canvas]"));
        assert!(pq.contains("t=smpte2084:r=tv:npl=203"));
        assert!(pq.contains("[video][ink]overlay=format=yuv420p10:alpha=straight"));
        job.source_hdr = "hlg".to_string();
        assert!(!graph(&job).contains("smpte2084"));
        job.burn_subtitle_path.clear();
        assert!(!graph(&job).contains("overlay"));
    }

    #[test]
    fn sw_hdr_tonemap_chain_sets_explicit_zscale_color_tags_for_pq_and_hlg() {
        let pq = build_sw_hdr_tonemap_chain_with_caps("hdr10", true, 1280, 720, "yuv420p", true);
        assert!(pq.starts_with("scale=w=1280:h=720,zscale=pin=bt2020:min=bt2020nc:tin=smpte2084:t=linear:npl=100"));
        assert!(pq.contains("tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p"));
        assert!(pq.contains("sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA"));

        let hlg = build_sw_hdr_tonemap_chain_with_caps("hlg", false, 0, 0, "nv12", true);
        assert!(hlg.starts_with("zscale=pin=bt2020:min=bt2020nc:tin=arib-std-b67:t=linear:npl=100"));
        assert!(hlg.contains("format=nv12,sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA"));

        let fallback = build_sw_hdr_tonemap_chain_with_caps("hdr10", true, 640, 360, "yuv420p", false);
        assert!(fallback.starts_with("scale=w=640:h=360,format=yuv420p,sidedata=mode=delete:"));
    }

    #[test]
    fn dovi_profile_preserve_and_compat_rules_distinguish_p5_from_p7_and_p81() {
        let make = |profile: i32, bl_compat: i32| JobStartPayload {
            source_hdr: "dolbyvision".to_string(),
            dv_profile: profile,
            dv_bl_compat_id: bl_compat,
            preserve_hdr: true,
            video_codec: "hevc".to_string(),
            ..Default::default()
        };

        assert!(!is_hdr10_compat_dolby_vision(&make(5, 0)));
        assert!(!should_preserve_hdr(&make(5, 0)));
        assert!(!is_hdr10_compat_dolby_vision(&make(0, 0)));
        assert!(!should_preserve_hdr(&make(0, 0)));
        assert!(is_hdr10_compat_dolby_vision(&make(8, 1)));
        assert!(should_preserve_hdr(&make(8, 1)));
        assert!(is_hdr10_compat_dolby_vision(&make(7, 6)));
        assert!(should_preserve_hdr(&make(7, 6)));
        assert!(is_hdr10_compat_dolby_vision(&make(8, 0)));
        assert!(should_preserve_hdr(&make(8, 0)));
    }

    #[test]
    fn qsv_and_vt_fallback_filter_descr_preserve_zero_copy_and_format_conversion() {
        let qsv_job = JobStartPayload {
            decode_backend: "qsv".to_string(),
            filter_backend: "qsv".to_string(),
            encode_backend: "qsv".to_string(),
            ..Default::default()
        };
        assert_eq!(
            build_fallback_filter_descr(
                &qsv_job, true, ffi::AV_PIX_FMT_QSV, ffi::AV_PIX_FMT_P010LE,
                true, false, false, 0, 0, 8, "nv12", "yuv420p",
            ),
            "vpp_qsv=format=nv12"
        );
        assert_eq!(
            build_fallback_filter_descr(
                &qsv_job, true, ffi::AV_PIX_FMT_QSV, ffi::AV_PIX_FMT_NV12,
                true, false, false, 0, 0, 8, "nv12", "yuv420p",
            ),
            "null"
        );
        let qsv_hdr = build_fallback_filter_descr(
            &JobStartPayload {
                source_hdr: "hdr10".to_string(),
                ..qsv_job.clone()
            },
            true, ffi::AV_PIX_FMT_QSV, ffi::AV_PIX_FMT_P010LE,
            true, true, true, 1920, 1080, 8, "nv12", "yuv420p",
        );
        assert!(qsv_hdr.starts_with("vpp_qsv=tonemap=1:format=nv12,scale_qsv=w=1920:h=1080:format=nv12,"));

        let vt_job = JobStartPayload {
            decode_backend: "videotoolbox".to_string(),
            filter_backend: "software".to_string(),
            encode_backend: "videotoolbox".to_string(),
            ..Default::default()
        };
        assert_eq!(
            build_fallback_filter_descr(
                &vt_job, true, ffi::AV_PIX_FMT_VIDEOTOOLBOX, ffi::AV_PIX_FMT_NV12,
                true, false, false, 0, 0, 8, "nv12", "yuv420p",
            ),
            "null"
        );
        assert_eq!(
            build_fallback_filter_descr(
                &vt_job, true, ffi::AV_PIX_FMT_VIDEOTOOLBOX, ffi::AV_PIX_FMT_P010LE,
                true, false, false, 0, 0, 8, "nv12", "yuv420p",
            ),
            "hwdownload,format=p010le,format=nv12"
        );
    }

    #[test]
    fn custom_filter_graph_override_passes_through_verbatim() {
        let job = JobStartPayload {
            filter_graph: "scale=640:360,format=yuv420p".to_string(),
            ..Default::default()
        };
        assert_eq!(
            build_fallback_filter_descr(
                &job, false, ffi::AV_PIX_FMT_YUV420P, ffi::AV_PIX_FMT_YUV420P,
                false, false, false, 0, 0, 8, "nv12", "yuv420p",
            ),
            "scale=640:360,format=yuv420p"
        );
    }
}
