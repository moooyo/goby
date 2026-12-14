use crate::config::RenderRequest;
use crate::device::PlGpuContext;
use crate::ffi;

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

/// Renders `src` into `dst` through `PlGpuContext`'s resident `pl_renderer`
/// using `<libplacebo/utils/libav.h>`.
///
/// # Safety
/// `src` and `dst` must be valid initialized `AVFrame` pointers backed by
/// allocated buffers (software or `AV_PIX_FMT_VULKAN`).
pub unsafe fn render_avframe(
    ctx: &mut PlGpuContext,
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
    );
    if rc != 0 {
        return Err(format!("goby_pl_render_avframe failed with status {}", rc));
    }
    ctx.mark_cache_dirty();
    Ok(())
}
