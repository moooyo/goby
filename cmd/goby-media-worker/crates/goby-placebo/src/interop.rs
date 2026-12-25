use std::ffi::c_int;
use std::ptr;

use goby_libav::AvBufferRef;

use crate::config::RenderRequest;
use crate::device::PlGpuContext;
use crate::ffi;
use crate::overlay::{GpuBitmapOverlayCache, GpuMonoOverlayCache};

/// Registers the warm VA-API parent device (`vaapi_parent_ctx`) on `ctx`'s
/// texture pool so Intel QSV decode frames can derive a cached VA-API
/// `AVHWFramesContext` for zero-copy `libplacebo` DMA-BUF import.
pub fn set_qsv_vaapi_parent_device(ctx: &PlGpuContext, vaapi_dev: Option<AvBufferRef>) {
    ctx.tex_pool()
        .borrow_mut()
        .set_qsv_vaapi_parent_dev(vaapi_dev);
}

/// Registers the shared `AV_HWDEVICE_TYPE_VULKAN` device on `ctx`'s texture
/// pool so CUDA `AVHWFramesContext`s can derive and cache Vulkan frames
/// contexts for zero-copy CUDA <-> Vulkan `av_hwframe_map` interop.
pub fn set_shared_vulkan_device(ctx: &PlGpuContext, vk_dev: Option<AvBufferRef>) {
    ctx.tex_pool().borrow_mut().set_shared_vk_dev(vk_dev);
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
    let qsv_fmt = goby_libav::ffi::AV_PIX_FMT_QSV as c_int;
    let cuda_fmt = goby_libav::ffi::AV_PIX_FMT_CUDA as c_int;
    let src_is_qsv = (*src).format == qsv_fmt;
    let dst_is_qsv = (*dst).format == qsv_fmt;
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

    // Map QSV frames into their underlying VA-API surfaces via av_hwframe_map
    // so they share the exact same PlTexPool DMA-BUF cache as native VA-API.
    let eff_src_c = if src_is_qsv {
        match pool.map_qsv_src_to_vaapi(src_c) {
            Ok(mapped) => mapped,
            Err(rc) => {
                pool.unref_qsv_scratch();
                return Err(format!(
                    "QSV source av_hwframe_map to VA-API failed with status {}",
                    rc
                ));
            }
        }
    } else {
        src_c
    };

    let eff_dst_c = if dst_is_qsv {
        match pool.map_qsv_dst_to_vaapi(dst_c) {
            Ok(mapped) => mapped,
            Err(rc) => {
                pool.unref_qsv_scratch();
                return Err(format!(
                    "QSV destination av_hwframe_map to VA-API failed with status {}",
                    rc
                ));
            }
        }
    } else {
        dst_c
    };

    let eff_src_fmt = (*eff_src_c.cast::<goby_libav::ffi::AVFrame>()).format;
    let eff_dst_fmt = (*eff_dst_c.cast::<goby_libav::ffi::AVFrame>()).format;
    let src_is_vaapi = eff_src_fmt == vaapi_fmt;
    let dst_is_vaapi = eff_dst_fmt == vaapi_fmt;
    let src_is_cuda = eff_src_fmt == cuda_fmt;
    let dst_is_cuda = eff_dst_fmt == cuda_fmt;
    let allow_vaapi = i32::from(src_is_vaapi || dst_is_vaapi);
    // QSV dst surfaces are unmapped immediately after render, so always wait
    // for per-plane GPU completion before handing the QSV frame to the encoder.
    let eff_sync_gpu = sync_gpu || dst_is_qsv;

    // All VA-API source frames (including Dolby Vision, whose AVDOVIMetadata is
    // mapped directly onto pl_frame inside goby_pl_frame_from_vaapi) now hit
    // PlTexPool without per-frame DRM_PRIME export/import.
    let (src_vaapi_planes, src_vaapi_num_planes, src_vaapi_swap_mask) = if src_is_vaapi {
        match pool.acquire_vaapi_tex(gpu, eff_src_c, false) {
            Ok(v) => v,
            Err(rc) => {
                pool.unref_qsv_scratch();
                return Err(format!(
                    "VA-API source texture acquire failed with status {}",
                    rc
                ));
            }
        }
    } else {
        ([ptr::null(); 4], 0, 0)
    };

    let (dst_vaapi_planes, dst_vaapi_num_planes, dst_vaapi_swap_mask) = if dst_is_vaapi {
        match pool.acquire_vaapi_tex(gpu, eff_dst_c, true) {
            Ok(v) => v,
            Err(rc) => {
                pool.unref_qsv_scratch();
                return Err(format!(
                    "VA-API destination texture acquire failed with status {}",
                    rc
                ));
            }
        }
    } else {
        ([ptr::null(); 4], 0, 0)
    };

    let cuda_src_failed = i32::from(pool.cuda_src_vk_failed());
    let cuda_dst_failed = i32::from(pool.cuda_dst_vk_failed());
    let cuda_src_vk_frames = if src_is_cuda && cuda_src_failed == 0 {
        pool.acquire_cuda_vk_frames(eff_src_c)
    } else {
        ptr::null_mut()
    };
    let cuda_dst_vk_frames = if dst_is_cuda && cuda_dst_failed == 0 {
        pool.acquire_cuda_vk_frames(eff_dst_c)
    } else {
        ptr::null_mut()
    };
    let (scratch_src_frame, scratch_dst_frame) = if src_is_cuda || dst_is_cuda {
        pool.ensure_scratch_frames()
    } else {
        (ptr::null_mut(), ptr::null_mut())
    };
    let (sw_src_tex, sw_dst_tex) = pool.sw_tex_mut_ptrs();
    let mut io = ffi::goby_pl_render_io {
        src_vaapi_planes,
        src_vaapi_num_planes: src_vaapi_num_planes as c_int,
        src_vaapi_swap_mask,
        dst_vaapi_planes,
        dst_vaapi_num_planes: dst_vaapi_num_planes as c_int,
        dst_vaapi_swap_mask,
        sw_src_tex,
        sw_dst_tex,
        scratch_src_frame,
        scratch_dst_frame,
        cuda_src_vk_frames,
        cuda_dst_vk_frames,
        cuda_src_vk_failed: cuda_src_failed,
        cuda_dst_vk_failed: cuda_dst_failed,
        try_dovi_drm_prime: 0,
    };

    let rc = ffi::goby_pl_render_frame(
        ctx.renderer(),
        gpu,
        eff_src_c,
        eff_dst_c,
        req.preset.as_ffi(),
        i32::from(req.preserve_hdr),
        i32::from(req.deinterlace),
        allow_vaapi,
        &mut io,
        overlays_ptr,
        num_overlays,
        i32::from(eff_sync_gpu),
    );

    if dst_is_qsv && rc == 0 {
        ffi::goby_pl_copy_color_props(dst_c, eff_dst_c, i32::from(!req.preserve_hdr));
    }
    if src_is_qsv || dst_is_qsv {
        pool.unref_qsv_scratch();
    }

    pool.set_cuda_src_vk_failed(io.cuda_src_vk_failed != 0);
    pool.set_cuda_dst_vk_failed(io.cuda_dst_vk_failed != 0);
    drop(pool);

    if rc != 0 {
        return Err(format!(
            "goby_pl_render_frame failed (vaapi={}, qsv={}, sync={}) with status {}",
            allow_vaapi != 0,
            src_is_qsv || dst_is_qsv,
            eff_sync_gpu,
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

#[cfg(test)]
mod tests {
    use super::*;
    use goby_libav::{ffi as av, AvFrame};

    #[test]
    fn copy_color_props_preserves_hdr_mdcv_cll_and_strips_on_sdr_tonemap() {
        unsafe {
            let mut src = AvFrame::alloc().expect("alloc src frame");
            let mut dst = AvFrame::alloc().expect("alloc dst frame");
            let sp = src.as_mut_ptr();
            let dp = dst.as_mut_ptr();

            (*sp).color_primaries = av::AVCOL_PRI_BT2020;
            (*sp).color_trc = av::AVCOL_TRC_SMPTE2084;
            (*sp).colorspace = av::AVCOL_SPC_BT2020_NCL;
            (*sp).color_range = av::AVCOL_RANGE_MPEG;

            let mdcv_payload = [0x42u8; std::mem::size_of::<av::AVMasteringDisplayMetadata>()];
            let mdcv_sd = av::av_frame_new_side_data(
                sp,
                av::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA,
                mdcv_payload.len(),
            );
            assert!(!mdcv_sd.is_null());
            ptr::copy_nonoverlapping(mdcv_payload.as_ptr(), (*mdcv_sd).data, mdcv_payload.len());

            let cll_payload = [0x24u8; std::mem::size_of::<av::AVContentLightMetadata>()];
            let cll_sd = av::av_frame_new_side_data(
                sp,
                av::AV_FRAME_DATA_CONTENT_LIGHT_LEVEL,
                cll_payload.len(),
            );
            assert!(!cll_sd.is_null());
            ptr::copy_nonoverlapping(cll_payload.as_ptr(), (*cll_sd).data, cll_payload.len());

            // Pre-seed stale Dolby Vision RPU side data on dst to ensure PreserveHDR strips it.
            let stale_rpu = av::av_frame_new_side_data(dp, av::AV_FRAME_DATA_DOVI_RPU_BUFFER, 4);
            assert!(!stale_rpu.is_null());

            // PreserveHDR (strip_hdr = 0): copies color tags + MDCV + CLL and drops DV RPU.
            ffi::goby_pl_copy_color_props(dp.cast::<ffi::AVFrame>(), sp.cast::<ffi::AVFrame>(), 0);
            assert_eq!((*dp).color_primaries, av::AVCOL_PRI_BT2020);
            assert_eq!((*dp).color_trc, av::AVCOL_TRC_SMPTE2084);
            assert_eq!((*dp).colorspace, av::AVCOL_SPC_BT2020_NCL);
            assert_eq!((*dp).color_range, av::AVCOL_RANGE_MPEG);
            assert!(av::av_frame_get_side_data(dp, av::AV_FRAME_DATA_DOVI_RPU_BUFFER).is_null());

            let got_mdcv =
                av::av_frame_get_side_data(dp, av::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA);
            assert!(!got_mdcv.is_null());
            assert_eq!(
                std::slice::from_raw_parts((*got_mdcv).data, (*got_mdcv).size as usize),
                &mdcv_payload[..]
            );
            let got_cll = av::av_frame_get_side_data(dp, av::AV_FRAME_DATA_CONTENT_LIGHT_LEVEL);
            assert!(!got_cll.is_null());
            assert_eq!(
                std::slice::from_raw_parts((*got_cll).data, (*got_cll).size as usize),
                &cll_payload[..]
            );

            // Tone-mapped SDR (strip_hdr = 1): strips MDCV and CLL cleanly.
            ffi::goby_pl_copy_color_props(dp.cast::<ffi::AVFrame>(), sp.cast::<ffi::AVFrame>(), 1);
            assert!(
                av::av_frame_get_side_data(dp, av::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA)
                    .is_null()
            );
            assert!(av::av_frame_get_side_data(dp, av::AV_FRAME_DATA_CONTENT_LIGHT_LEVEL).is_null());
        }
    }
}
