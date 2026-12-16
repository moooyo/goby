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
    let vaapi_fmt = goby_libav::ffi::AV_PIX_FMT_VAAPI as i32;
    let allow_vaapi = i32::from((*src).format == vaapi_fmt || (*dst).format == vaapi_fmt);
    let bmp_ptr = bmp_cache.map_or(ptr::null_mut(), |c| c.as_mut_ptr());
    let mono_ptr = mono_cache.map_or(ptr::null_mut(), |c| c.as_mut_ptr());
    let rc = ffi::goby_pl_render_with_overlays_ex(
        ctx.renderer(),
        ctx.gpu(),
        ctx.tex_pool(),
        src.cast::<ffi::AVFrame>(),
        dst.cast::<ffi::AVFrame>(),
        req.preset.as_ffi(),
        i32::from(req.preserve_hdr),
        i32::from(req.deinterlace),
        allow_vaapi,
        bmp_ptr,
        mono_ptr,
        i32::from(sync_gpu),
    );
    if rc != 0 {
        return Err(format!(
            "goby_pl_render_with_overlays_ex failed (vaapi={}, sync={}) with status {}",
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
