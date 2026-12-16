use std::ffi::c_int;
use std::ptr;

use crate::config::RenderRequest;
use crate::device::PlGpuContext;
use crate::ffi;
use crate::overlay::{GpuBitmapOverlayCache, GpuMonoOverlayCache};

/// Strips HDR10 / HDR10+ / Dolby Vision side data from a tone-mapped SDR
/// output `AVFrame`, replacing FFmpeg's 5-node `HDR_SIDEDATA_STRIP` filter chain.
///
/// # Safety
/// `frame` must be null or a valid mutable pointer to an initialized `AVFrame`.
pub unsafe fn strip_hdr_side_data(frame: *mut goby_libav::ffi::AVFrame) {
    if !frame.is_null() {
        ffi::goby_pl_strip_hdr_side_data(frame.cast::<ffi::AVFrame>());
    }
}

/// Startup 1-frame sanity helper verifying that `frame` (software or hardware)
/// contains genuine non-blank luma variation (`max_y - min_y >= 8 && var >= 4.0`).
///
/// # Safety
/// `frame` must be null or a valid pointer to an initialized `AVFrame`.
pub unsafe fn check_non_blank_luma(frame: *const goby_libav::ffi::AVFrame) -> bool {
    if frame.is_null() {
        return false;
    }
    ffi::goby_pl_check_non_blank_luma(frame.cast::<ffi::AVFrame>()) != 0
}

/// Automatically routes rendering between VA-API DMA-BUF zero-copy interop and
/// `<libplacebo/utils/libav.h>` based on the pixel formats of `src` and `dst`.
///
/// # Safety
/// `src` and `dst` must be valid initialized `AVFrame` pointers backed by
/// allocated buffers.
pub unsafe fn render_frame_auto(
    ctx: &PlGpuContext,
    src: *const goby_libav::ffi::AVFrame,
    dst: *mut goby_libav::ffi::AVFrame,
    req: &RenderRequest,
) -> Result<(), String> {
    render_frame_with_overlays(ctx, src, dst, req, None, None)
}

/// Renders `src` into `dst` through `pl_renderer` with optional generic GPU
/// overlays (`GpuBitmapOverlayCache` for RGBA8 and/or `GpuMonoOverlayCache` for
/// R8 tinted monochrome glyphs).
///
/// When `sync_gpu` is `false` and `dst` is a cached VA-API surface, submits
/// work non-blockingly via `pl_gpu_flush` so the caller can overlap GPU
/// execution with the next frame and later synchronize `dst` via
/// [`wait_vaapi_frame`].
///
/// # Safety
/// `src` and `dst` must be valid initialized `AVFrame` pointers backed by
/// allocated buffers.
pub unsafe fn render_frame_with_overlays_ex(
    ctx: &PlGpuContext,
    src: *const goby_libav::ffi::AVFrame,
    dst: *mut goby_libav::ffi::AVFrame,
    req: &RenderRequest,
    bmp_cache: Option<&mut GpuBitmapOverlayCache>,
    mono_cache: Option<&mut GpuMonoOverlayCache>,
    sync_gpu: bool,
) -> Result<(), String> {
    if src.is_null() || dst.is_null() {
        return Err("render_frame_with_overlays_ex received null AVFrame pointer".to_string());
    }
    let vaapi_fmt = goby_libav::ffi::AV_PIX_FMT_VAAPI as c_int;
    let src_is_vaapi = (*src).format == vaapi_fmt;
    let dst_is_vaapi = (*dst).format == vaapi_fmt;
    let allow_vaapi = i32::from(src_is_vaapi || dst_is_vaapi);
    let gpu = ctx.gpu();
    let src_c = src.cast::<ffi::AVFrame>();
    let dst_c = dst.cast::<ffi::AVFrame>();

    // Prepare stateless overlay descriptors backed by Rust-owned Vecs.
    let mut overlays: [ffi::goby_pl_overlay_desc; 2] = std::mem::zeroed();
    let mut num_overlays: c_int = 0;
    if let Some(bmp) = bmp_cache {
        if let Some(desc) = bmp.prepare_overlay((*dst).width, (*dst).height) {
            overlays[num_overlays as usize] = desc;
            num_overlays += 1;
        }
    }
    if let Some(mono) = mono_cache {
        if let Some(desc) = mono.prepare_overlay() {
            overlays[num_overlays as usize] = desc;
            num_overlays += 1;
        }
    }
    let overlays_ptr = if num_overlays > 0 {
        overlays.as_ptr()
    } else {
        ptr::null()
    };

    let mut pool = ctx.tex_pool().borrow_mut();

    let src_has_dovi = src_is_vaapi
        && !goby_libav::ffi::av_frame_get_side_data(
            src,
            goby_libav::ffi::AV_FRAME_DATA_DOVI_METADATA,
        )
        .is_null();

    let (src_vaapi_planes, src_vaapi_num_planes) = if src_is_vaapi && !src_has_dovi {
        pool.acquire_vaapi_tex(gpu, src_c, false).map_err(|rc| {
            format!(
                "VA-API source texture acquire failed with status {}",
                rc
            )
        })?
    } else {
        ([ptr::null(); 4], 0)
    };

    let (dst_vaapi_planes, dst_vaapi_num_planes) = if dst_is_vaapi {
        pool.acquire_vaapi_tex(gpu, dst_c, true).map_err(|rc| {
            format!(
                "VA-API destination texture acquire failed with status {}",
                rc
            )
        })?
    } else {
        ([ptr::null(); 4], 0)
    };

    let cuda_src_failed = i32::from(pool.cuda_src_vk_failed());
    let cuda_dst_failed = i32::from(pool.cuda_dst_vk_failed());
    let (sw_src_tex, sw_dst_tex) = pool.sw_tex_mut_ptrs();
    let mut io = ffi::goby_pl_render_io {
        src_vaapi_planes,
        src_vaapi_num_planes: src_vaapi_num_planes as c_int,
        dst_vaapi_planes,
        dst_vaapi_num_planes: dst_vaapi_num_planes as c_int,
        sw_src_tex,
        sw_dst_tex,
        cuda_src_vk_failed: cuda_src_failed,
        cuda_dst_vk_failed: cuda_dst_failed,
        try_dovi_drm_prime: i32::from(src_has_dovi),
    };

    let mut rc = ffi::goby_pl_render_frame(
        ctx.renderer(),
        gpu,
        src_c,
        dst_c,
        req.preset.as_ffi(),
        i32::from(req.preserve_hdr),
        i32::from(req.deinterlace),
        allow_vaapi,
        &mut io,
        overlays_ptr,
        num_overlays,
        i32::from(sync_gpu),
    );

    if rc == (ffi::GOBY_PL_ERR_DOVI_DRM_PRIME_FALLBACK as c_int) {
        let (planes, nplanes) = pool.acquire_vaapi_tex(gpu, src_c, false).map_err(|erc| {
            format!(
                "VA-API Dolby Vision fallback texture acquire failed with status {}",
                erc
            )
        })?;
        let (sw_src_tex_retry, sw_dst_tex_retry) = pool.sw_tex_mut_ptrs();
        io.src_vaapi_planes = planes;
        io.src_vaapi_num_planes = nplanes as c_int;
        io.sw_src_tex = sw_src_tex_retry;
        io.sw_dst_tex = sw_dst_tex_retry;
        io.try_dovi_drm_prime = 0;

        rc = ffi::goby_pl_render_frame(
            ctx.renderer(),
            gpu,
            src_c,
            dst_c,
            req.preset.as_ffi(),
            i32::from(req.preserve_hdr),
            i32::from(req.deinterlace),
            allow_vaapi,
            &mut io,
            overlays_ptr,
            num_overlays,
            i32::from(sync_gpu),
        );
    }

    pool.set_cuda_src_vk_failed(io.cuda_src_vk_failed != 0);
    pool.set_cuda_dst_vk_failed(io.cuda_dst_vk_failed != 0);
    drop(pool);

    if rc != 0 {
        return Err(format!(
            "goby_pl_render_frame failed (vaapi={}, sync={}) with status {}",
            allow_vaapi != 0,
            sync_gpu,
            rc
        ));
    }
    ctx.mark_cache_dirty();
    Ok(())
}

/// Renders `src` into `dst` synchronously through `pl_renderer` with optional
/// generic GPU overlays.
///
/// # Safety
/// `src` and `dst` must be valid initialized `AVFrame` pointers backed by
/// allocated buffers.
pub unsafe fn render_frame_with_overlays(
    ctx: &PlGpuContext,
    src: *const goby_libav::ffi::AVFrame,
    dst: *mut goby_libav::ffi::AVFrame,
    req: &RenderRequest,
    bmp_cache: Option<&mut GpuBitmapOverlayCache>,
    mono_cache: Option<&mut GpuMonoOverlayCache>,
) -> Result<(), String> {
    render_frame_with_overlays_ex(ctx, src, dst, req, bmp_cache, mono_cache, true)
}

/// Waits only for pending GPU writes to the cached VA-API `pl_tex` planes
/// backing `dst` (falling back to `pl_gpu_finish` if `dst` is not cached).
///
/// # Safety
/// `dst` must be null or a valid pointer to an initialized `AVFrame`.
pub unsafe fn wait_vaapi_frame(ctx: &PlGpuContext, dst: *const goby_libav::ffi::AVFrame) {
    ctx.wait_vaapi_frame(dst);
}

/// Returns `AVVkFrame.sem_value[0]` for an `AV_PIX_FMT_VULKAN` frame, or 0 for
/// null or non-Vulkan frames.
///
/// # Safety
/// `frame` must be null or a valid pointer to an initialized `AVFrame`.
pub unsafe fn vulkan_frame_sem_value(frame: *const goby_libav::ffi::AVFrame) -> u64 {
    if frame.is_null() {
        return 0;
    }
    ffi::goby_pl_vulkan_frame_sem_value(frame.cast::<ffi::AVFrame>())
}
