use std::ffi::{c_void, CStr};
use std::ptr;

use crate::av::{av_err_string, ffi, pix_fmt_name, to_cstring, AvFilterGraph};
use crate::hw::PersistentHwState;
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

fn build_sw_hdr_tonemap_chain(
    need_scale: bool,
    target_w: i32,
    target_h: i32,
    dst_sw_fmt: &str,
) -> String {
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
                && hw.vulkan_ctx.is_some()
                && (fname == "libplacebo" || (fname == "hwmap" && !seen_libplacebo))
            {
                hw.vulkan_ctx.as_ref()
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
            if !job.burn_subtitle_fonts_dir.is_empty() {
                let escaped_fonts = escape_ffmpeg_filter_path(&job.burn_subtitle_fonts_dir);
                chain.push(format!(
                    "subtitles=filename='{}':fontsdir='{}'",
                    escaped, escaped_fonts
                ));
            } else {
                chain.push(format!("subtitles=filename='{}'", escaped));
            }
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
