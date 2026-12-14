use std::ptr;

use crate::config::RenderRequest;
use crate::device::PlGpuContext;
use crate::ffi;
use crate::overlay::{AssOverlayRenderer, GpuBitmapOverlayCache};

/// Classifies the hardware-frame interop strategy for a decoded `AVFrame`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FrameMappingKind {
    VulkanNative,
    VaapiDmaBuf,
    CudaVulkan,
    SoftwareUpload,
}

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

/// Renders `src` into `dst` through `PlGpuContext`'s resident `pl_renderer`
/// using `<libplacebo/utils/libav.h>`.
///
/// # Safety
/// `src` and `dst` must be valid initialized `AVFrame` pointers backed by
/// allocated buffers (software or `AV_PIX_FMT_VULKAN`).
pub unsafe fn render_avframe(
    ctx: &PlGpuContext,
    src: *const goby_libav::ffi::AVFrame,
    dst: *mut goby_libav::ffi::AVFrame,
    req: &RenderRequest,
) -> Result<(), String> {
    if src.is_null() || dst.is_null() {
        return Err("render_avframe received null AVFrame pointer".to_string());
    }
    let rc = ffi::goby_pl_render_avframe(
        ctx.renderer(),
        ctx.gpu(),
        src.cast::<ffi::AVFrame>(),
        dst.cast::<ffi::AVFrame>(),
        req.preset.as_ffi(),
        i32::from(req.preserve_hdr),
        i32::from(req.deinterlace),
    );
    if rc != 0 {
        return Err(format!("goby_pl_render_avframe failed with status {}", rc));
    }
    ctx.mark_cache_dirty();
    Ok(())
}

/// Automatically routes rendering between VA-API DMA-BUF zero-copy interop
/// (`goby_pl_render_vaapi_to_vaapi`) and `<libplacebo/utils/libav.h>`
/// (`goby_pl_render_avframe`) based on the pixel formats of `src` and `dst`.
///
/// Supports VA-API <-> VA-API, CUDA <-> CUDA (via Vulkan AVVkFrame with SW
/// fallback), VA-API/CUDA -> SW, SW -> VA-API/CUDA, Vulkan <-> SW/VA-API,
/// and SW <-> SW in a single `pl_renderer` pass, including GPU BWDIF
/// deinterlacing when `req.deinterlace` is true.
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
    if src.is_null() || dst.is_null() {
        return Err("render_frame_auto received null AVFrame pointer".to_string());
    }
    let vaapi_fmt = goby_libav::ffi::AV_PIX_FMT_VAAPI as i32;
    let uses_vaapi = (*src).format == vaapi_fmt || (*dst).format == vaapi_fmt;
    let rc = if uses_vaapi {
        ffi::goby_pl_render_vaapi_to_vaapi(
            ctx.renderer(),
            ctx.gpu(),
            src.cast::<ffi::AVFrame>(),
            dst.cast::<ffi::AVFrame>(),
            req.preset.as_ffi(),
            i32::from(req.preserve_hdr),
            i32::from(req.deinterlace),
        )
    } else {
        ffi::goby_pl_render_avframe(
            ctx.renderer(),
            ctx.gpu(),
            src.cast::<ffi::AVFrame>(),
            dst.cast::<ffi::AVFrame>(),
            req.preset.as_ffi(),
            i32::from(req.preserve_hdr),
            i32::from(req.deinterlace),
        )
    };
    if rc != 0 {
        return Err(format!(
            "direct libplacebo render failed (vaapi={}) with status {}",
            uses_vaapi, rc
        ));
    }
    ctx.mark_cache_dirty();
    Ok(())
}

/// Renders `src` into `dst` through `pl_renderer` with optional GPU subtitle
/// overlays (`GpuBitmapOverlayCache` for PGS/VobSub/DVBSub and/or
/// `AssOverlayRenderer` for direct `libass` text subtitles at `frame_ms`).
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
    ass_renderer: Option<&mut AssOverlayRenderer>,
    frame_ms: i64,
) -> Result<(), String> {
    if src.is_null() || dst.is_null() {
        return Err("render_frame_with_overlays received null AVFrame pointer".to_string());
    }
    let vaapi_fmt = goby_libav::ffi::AV_PIX_FMT_VAAPI as i32;
    let allow_vaapi = i32::from((*src).format == vaapi_fmt || (*dst).format == vaapi_fmt);
    let bmp_ptr = bmp_cache.map_or(ptr::null_mut(), |c| c.as_mut_ptr());
    let ass_ptr = ass_renderer.map_or(ptr::null_mut(), |a| a.as_mut_ptr());
    let rc = ffi::goby_pl_render_with_overlays(
        ctx.renderer(),
        ctx.gpu(),
        src.cast::<ffi::AVFrame>(),
        dst.cast::<ffi::AVFrame>(),
        req.preset.as_ffi(),
        i32::from(req.preserve_hdr),
        i32::from(req.deinterlace),
        allow_vaapi,
        bmp_ptr,
        ass_ptr,
        frame_ms,
    );
    if rc != 0 {
        return Err(format!(
            "goby_pl_render_with_overlays failed (vaapi={}) with status {}",
            allow_vaapi != 0,
            rc
        ));
    }
    ctx.mark_cache_dirty();
    Ok(())
}
