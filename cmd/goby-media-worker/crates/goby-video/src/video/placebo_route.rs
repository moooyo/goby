use std::ffi::c_int;

use goby_helper_wire::JobStartPayload;
use goby_libav::{av_nopts, ffi, AvFrame};
use goby_placebo::{
    validate_output_pool_sw_format, GpuBitmapOverlayCache, GpuMonoOverlayCache, MonoOverlayRectRef,
    OutputPoolKey, OutputPoolKind, PipelineMode, RenderRequest,
};
use goby_sub_render::{AssOverlayRenderer, RenderedGlyphs};

use crate::hw_device::PersistentHwState;
use crate::session::CachedPlaceboVideoState;

use super::bitmap_sub::BitmapCue;
use super::color::{is_hdr_source, is_hlg_source};

#[allow(clippy::too_many_arguments)]
pub(crate) fn is_job_eligible_for_direct_placebo(
    mode: PipelineMode,
    has_pl_ctx: bool,
    has_vaapi_device: bool,
    has_vaapi_interop: bool,
    has_qsv_device: bool,
    has_cuda_device: bool,
    has_vulkan_device: bool,
    has_libass: bool,
    job: &JobStartPayload,
) -> bool {
    if mode != PipelineMode::Placebo || !has_pl_ctx {
        return false;
    }
    if !job.burn_subtitle_path.is_empty() && !has_libass {
        return false;
    }
    if job.target_bit_depth != 0 && job.target_bit_depth != 8 && job.target_bit_depth != 10 {
        return false;
    }
    match OutputPoolKind::from_encode_backend(&job.encode_backend) {
        Some(OutputPoolKind::Software) => {}
        Some(OutputPoolKind::Vaapi) if has_vaapi_device && has_vaapi_interop => {}
        Some(OutputPoolKind::Qsv) if has_qsv_device && has_vaapi_interop => {}
        Some(OutputPoolKind::Cuda) if has_cuda_device => {}
        Some(OutputPoolKind::Vulkan) if has_vulkan_device => {}
        _ => return false,
    }
    let dec_is_sw =
        job.decode_backend.is_empty() || job.decode_backend.eq_ignore_ascii_case("software");
    let dec_is_vaapi = job.decode_backend.eq_ignore_ascii_case("vaapi")
        && (has_vaapi_device || has_qsv_device)
        && has_vaapi_interop;
    let dec_is_qsv =
        job.decode_backend.eq_ignore_ascii_case("qsv") && has_qsv_device && has_vaapi_interop;
    let dec_is_cuda = (job.decode_backend.eq_ignore_ascii_case("cuda")
        || job.decode_backend.eq_ignore_ascii_case("nvdec"))
        && has_cuda_device;
    let dec_is_vulkan = job.decode_backend.eq_ignore_ascii_case("vulkan") && has_vulkan_device;
    if !dec_is_sw && !dec_is_vaapi && !dec_is_qsv && !dec_is_cuda && !dec_is_vulkan {
        return false;
    }
    true
}

/// Pure eligibility predicate determining whether `job` can run directly
/// through `crates/goby-placebo` GPU rendering when `GOBY_VIDEO_PIPELINE=placebo`
/// (the default) is active. Non-eligible jobs fall back to `CpuVideoPipeline`.
pub fn can_use_direct_placebo_pipeline(job: &JobStartPayload, hw: &PersistentHwState) -> bool {
    let has_vaapi_device =
        hw.hw_device_type == ffi::AV_HWDEVICE_TYPE_VAAPI && hw.hw_device_ctx.is_some();
    let has_qsv_device = hw.output_pool_device_ref(OutputPoolKind::Qsv).is_some();
    let has_cuda_device =
        hw.hw_device_type == ffi::AV_HWDEVICE_TYPE_CUDA && hw.hw_device_ctx.is_some();
    let has_vulkan_device = hw.supports_hybrid_vulkan_decode();
    is_job_eligible_for_direct_placebo(
        PipelineMode::from_env(),
        hw.pl_ctx.is_some(),
        has_vaapi_device,
        goby_placebo::ffi::has_vaapi(),
        has_qsv_device,
        has_cuda_device,
        has_vulkan_device,
        goby_sub_render::has_libass(),
        job,
    )
}

/// Resolves a validated, typed `OutputPoolKey` for the direct `libplacebo`
/// pipeline from the job's encode backend, software pixel layout, and output
/// dimensions.
pub(crate) fn resolve_placebo_output_key(
    encode_backend: &str,
    sw_format: ffi::AVPixelFormat,
    width: i32,
    height: i32,
) -> Result<OutputPoolKey, String> {
    let kind = OutputPoolKind::from_encode_backend(encode_backend).ok_or_else(|| {
        format!(
            "unsupported direct libplacebo encode_backend '{}'",
            encode_backend
        )
    })?;
    if width <= 0 || height <= 0 {
        return Err(format!(
            "invalid direct libplacebo output dimensions {}x{}",
            width, height
        ));
    }
    validate_output_pool_sw_format(kind, sw_format)?;
    Ok(OutputPoolKey {
        kind,
        sw_format,
        width,
        height,
    })
}

/// Resolves the underlying software pixel layout for an encoder target based on
/// hardware vs software encoding and 8-bit vs 10-bit depth.
pub(crate) fn resolve_sw_output_pixel_format(
    use_hw_encode: bool,
    dst_depth: i32,
) -> ffi::AVPixelFormat {
    if use_hw_encode {
        if dst_depth == 10 {
            ffi::AV_PIX_FMT_P010LE
        } else {
            ffi::AV_PIX_FMT_NV12
        }
    } else if dst_depth == 10 {
        ffi::AV_PIX_FMT_YUV420P10LE
    } else {
        ffi::AV_PIX_FMT_YUV420P
    }
}

/// Single source of truth determining whether a decoded first frame and job
/// configuration should initialize the direct `libplacebo` route and returning
/// its validated `OutputPoolKey`.
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_placebo_init_key(
    job: &JobStartPayload,
    hw: &PersistentHwState,
    out_w: i32,
    out_h: i32,
    sw_format: ffi::AVPixelFormat,
    frame_fmt: c_int,
    decoded_hw: bool,
    use_hw_encode: bool,
) -> Option<OutputPoolKey> {
    let frame_fmt_ok = !decoded_hw
        || frame_fmt == (ffi::AV_PIX_FMT_VAAPI as c_int)
        || frame_fmt == (ffi::AV_PIX_FMT_QSV as c_int)
        || frame_fmt == (ffi::AV_PIX_FMT_CUDA as c_int)
        || frame_fmt == (ffi::AV_PIX_FMT_VULKAN as c_int);
    if !frame_fmt_ok || !can_use_direct_placebo_pipeline(job, hw) {
        return None;
    }
    let key = resolve_placebo_output_key(&job.encode_backend, sw_format, out_w, out_h).ok()?;
    if key.kind.is_hardware() != use_hw_encode {
        return None;
    }
    Some(key)
}

/// Validates that a cached session's `output_key` and `venc_use_hw` agree with
/// the incoming job's `encode_backend`.
pub(crate) fn verify_cached_session_backend(
    encode_backend: &str,
    output_key: &OutputPoolKey,
    venc_use_hw: bool,
) -> Result<(), String> {
    let want_kind = OutputPoolKind::from_encode_backend(encode_backend).ok_or_else(|| {
        format!(
            "cannot reuse cached session for unsupported encode_backend '{}'",
            encode_backend
        )
    })?;
    if output_key.kind != want_kind {
        return Err(format!(
            "cached session output pool kind '{}' disagrees with job encode_backend '{}'",
            output_key.kind.as_str(),
            encode_backend
        ));
    }
    if venc_use_hw != output_key.kind.is_hardware() {
        return Err(format!(
            "cached session venc_use_hw={} disagrees with output pool kind '{}'",
            venc_use_hw,
            output_key.kind.as_str()
        ));
    }
    Ok(())
}

fn encoder_name_matches_pool_kind(kind: OutputPoolKind, enc_name: &str) -> bool {
    match kind {
        OutputPoolKind::Software => {
            !enc_name.is_empty()
                && !enc_name.ends_with("_vaapi")
                && !enc_name.ends_with("_nvenc")
                && !enc_name.ends_with("_qsv")
                && !enc_name.ends_with("_videotoolbox")
                && !enc_name.ends_with("_vulkan")
        }
        OutputPoolKind::Vaapi => enc_name.ends_with("_vaapi"),
        OutputPoolKind::Qsv => enc_name.ends_with("_qsv"),
        OutputPoolKind::Cuda => enc_name.ends_with("_nvenc"),
        OutputPoolKind::Vulkan => enc_name.ends_with("_vulkan"),
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) struct FramesCtxSnapshot {
    pub format: ffi::AVPixelFormat,
    pub sw_format: ffi::AVPixelFormat,
    pub width: i32,
    pub height: i32,
    pub device_type: ffi::AVHWDeviceType,
    pub frames_data_addr: usize,
    pub device_data_addr: Option<usize>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) struct PlaceboRouteSnapshot<'a> {
    pub output_key: OutputPoolKey,
    pub hw_device_type: ffi::AVHWDeviceType,
    pub hw_device_addr: Option<usize>,
    pub pool_frames_addr: Option<usize>,
    pub enc_name: &'a str,
    pub enc_width: i32,
    pub enc_height: i32,
    pub enc_pix_fmt: ffi::AVPixelFormat,
    pub enc_device_addr: Option<usize>,
    pub enc_frames: Option<FramesCtxSnapshot>,
}

/// Pure route-agreement validator asserting that the typed output pool, active
/// hardware device, `AVHWFramesContext`, and encoder all agree.
pub(crate) fn verify_placebo_route_snapshot(s: &PlaceboRouteSnapshot<'_>) -> Result<(), String> {
    validate_output_pool_sw_format(s.output_key.kind, s.output_key.sw_format)?;
    if s.output_key.width <= 0 || s.output_key.height <= 0 {
        return Err(format!(
            "placebo output pool has invalid dimensions {}x{}",
            s.output_key.width, s.output_key.height
        ));
    }
    if !encoder_name_matches_pool_kind(s.output_key.kind, s.enc_name) {
        return Err(format!(
            "placebo output pool kind '{}' does not match encoder '{}'",
            s.output_key.kind.as_str(),
            s.enc_name
        ));
    }
    if s.enc_width != s.output_key.width || s.enc_height != s.output_key.height {
        return Err(format!(
            "placebo encoder dimensions {}x{} disagree with {} output pool {}x{}",
            s.enc_width,
            s.enc_height,
            s.output_key.kind.as_str(),
            s.output_key.width,
            s.output_key.height
        ));
    }
    let expected_pix_fmt = s.output_key.encoder_pix_fmt();
    if s.enc_pix_fmt != expected_pix_fmt {
        return Err(format!(
            "placebo encoder pix_fmt {} disagrees with {} output pool expected pix_fmt {}",
            s.enc_pix_fmt as i32,
            s.output_key.kind.as_str(),
            expected_pix_fmt as i32
        ));
    }

    if s.output_key.kind.is_hardware() {
        let expected_dev_type = s.output_key.hw_device_type();
        if s.hw_device_type != expected_dev_type {
            return Err(format!(
                "placebo {} output pool requires hw_device_type {}, got {}",
                s.output_key.kind.as_str(),
                expected_dev_type as i32,
                s.hw_device_type as i32
            ));
        }
        let Some(hw_addr) = s.hw_device_addr else {
            return Err(format!(
                "placebo {} output pool missing active hw_device_ctx",
                s.output_key.kind.as_str()
            ));
        };
        if s.enc_device_addr != Some(hw_addr) {
            return Err(format!(
                "placebo {} encoder hw_device_ctx does not match active helper device",
                s.output_key.kind.as_str()
            ));
        }
        let Some(pool_addr) = s.pool_frames_addr else {
            return Err(format!(
                "placebo {} output pool missing AVHWFramesContext",
                s.output_key.kind.as_str()
            ));
        };
        let Some(fc) = s.enc_frames else {
            return Err(format!(
                "placebo {} encoder missing AVHWFramesContext",
                s.output_key.kind.as_str()
            ));
        };
        if fc.frames_data_addr != pool_addr {
            return Err(format!(
                "placebo {} encoder AVHWFramesContext does not match active output pool",
                s.output_key.kind.as_str()
            ));
        }
        if fc.format != expected_pix_fmt {
            return Err(format!(
                "placebo {} AVHWFramesContext format {} disagrees with expected {}",
                s.output_key.kind.as_str(),
                fc.format as i32,
                expected_pix_fmt as i32
            ));
        }
        if fc.sw_format != s.output_key.sw_format {
            return Err(format!(
                "placebo {} AVHWFramesContext sw_format {} disagrees with expected {}",
                s.output_key.kind.as_str(),
                fc.sw_format as i32,
                s.output_key.sw_format as i32
            ));
        }
        if fc.width != s.output_key.width || fc.height != s.output_key.height {
            return Err(format!(
                "placebo {} AVHWFramesContext dimensions {}x{} disagree with pool {}x{}",
                s.output_key.kind.as_str(),
                fc.width,
                fc.height,
                s.output_key.width,
                s.output_key.height
            ));
        }
        if fc.device_type != expected_dev_type {
            return Err(format!(
                "placebo {} AVHWFramesContext device type {} disagrees with expected {}",
                s.output_key.kind.as_str(),
                fc.device_type as i32,
                expected_dev_type as i32
            ));
        }
        if fc.device_data_addr != Some(hw_addr) {
            return Err(format!(
                "placebo {} AVHWFramesContext device does not match active helper device",
                s.output_key.kind.as_str()
            ));
        }
    } else if s.pool_frames_addr.is_some()
        || s.enc_frames.is_some()
        || s.enc_device_addr.is_some()
    {
        return Err(
            "placebo software output pool must not attach hw_frames_ctx or hw_device_ctx to encoder"
                .to_string(),
        );
    }

    Ok(())
}

/// Inspects a live `AVCodecContext` and `PersistentHwState` to verify that
/// frames, device, output pool, and encoder strictly agree on `output_key`.
pub(crate) unsafe fn verify_placebo_codec_ctx_agreement(
    output_key: &OutputPoolKey,
    hw: &PersistentHwState,
    enc_name: &str,
    enc_ctx: *const ffi::AVCodecContext,
) -> Result<(), String> {
    if enc_ctx.is_null() {
        return Err("placebo route verification received null AVCodecContext".to_string());
    }
    let enc_frames = if !(*enc_ctx).hw_frames_ctx.is_null() {
        let fref = (*enc_ctx).hw_frames_ctx;
        if (*fref).data.is_null() {
            return Err("encoder hw_frames_ctx has null data pointer".to_string());
        }
        let fc = (*fref).data as *const ffi::AVHWFramesContext;
        if (*fc).device_ctx.is_null() {
            return Err("encoder AVHWFramesContext has null device_ctx".to_string());
        }
        let dev_addr = if !(*fc).device_ref.is_null() && !(*(*fc).device_ref).data.is_null() {
            Some((*(*fc).device_ref).data as usize)
        } else {
            Some((*fc).device_ctx as usize)
        };
        Some(FramesCtxSnapshot {
            format: (*fc).format,
            sw_format: (*fc).sw_format,
            width: (*fc).width,
            height: (*fc).height,
            device_type: (*(*fc).device_ctx).type_,
            frames_data_addr: (*fref).data as usize,
            device_data_addr: dev_addr,
        })
    } else {
        None
    };

    let enc_device_addr = if !(*enc_ctx).hw_device_ctx.is_null()
        && !(*(*enc_ctx).hw_device_ctx).data.is_null()
    {
        Some((*(*enc_ctx).hw_device_ctx).data as usize)
    } else {
        None
    };

    hw.verify_active_pl_output_pool(output_key, enc_frames.map(|f| f.frames_data_addr))?;

    let pool_frames_addr = hw
        .pl_output_pool
        .borrow()
        .as_ref()
        .and_then(|p| p.hw_frames_ctx())
        .map(|r| r.data_addr());
    let pool_dev_ref = hw.output_pool_device_ref(output_key.kind);
    let hw_device_addr = pool_dev_ref.map(|r| r.data_addr());
    let hw_device_type = pool_dev_ref
        .and_then(|r| {
            let data = (*r.as_ptr()).data as *const ffi::AVHWDeviceContext;
            if data.is_null() {
                None
            } else {
                Some((*data).type_)
            }
        })
        .unwrap_or(hw.hw_device_type);

    verify_placebo_route_snapshot(&PlaceboRouteSnapshot {
        output_key: *output_key,
        hw_device_type,
        hw_device_addr,
        pool_frames_addr,
        enc_name,
        enc_width: (*enc_ctx).width,
        enc_height: (*enc_ctx).height,
        enc_pix_fmt: (*enc_ctx).pix_fmt,
        enc_device_addr,
        enc_frames,
    })
}

/// Stamps container-derived HDR10/HLG color tags onto decoded `in_frame`
/// whenever the bitstream/decoder left transfer/primaries/space unspecified, so
/// `goby_pl_render_frame`'s `pl_color_space_is_hdr(&src_frame.color)` triggers
/// BT.2390 tone-mapping (for SDR) and preserves 203-nit HDR subtitle compositing
/// and HDR color metadata (for `preserve_hdr == true`).
unsafe fn stamp_source_hdr_fallback(job: &JobStartPayload, frame: *mut ffi::AVFrame) {
    if frame.is_null() || !is_hdr_source(&job.source_hdr) {
        return;
    }
    if (*frame).color_trc == ffi::AVCOL_TRC_UNSPECIFIED {
        (*frame).color_trc = if is_hlg_source(&job.source_hdr) {
            ffi::AVCOL_TRC_ARIB_STD_B67
        } else {
            ffi::AVCOL_TRC_SMPTE2084
        };
    }
    if (*frame).color_primaries == ffi::AVCOL_PRI_UNSPECIFIED {
        (*frame).color_primaries = ffi::AVCOL_PRI_BT2020;
    }
    if (*frame).colorspace == ffi::AVCOL_SPC_UNSPECIFIED {
        (*frame).colorspace = ffi::AVCOL_SPC_BT2020_NCL;
    }
    if (*frame).color_range == ffi::AVCOL_RANGE_UNSPECIFIED {
        (*frame).color_range = ffi::AVCOL_RANGE_MPEG;
    }
}

unsafe fn stamp_preserve_hdr_color(
    job: &JobStartPayload,
    src: *const ffi::AVFrame,
    dst: *mut ffi::AVFrame,
) {
    (*dst).color_primaries = if (*src).color_primaries != ffi::AVCOL_PRI_UNSPECIFIED {
        (*src).color_primaries
    } else {
        ffi::AVCOL_PRI_BT2020
    };
    (*dst).color_trc = if (*src).color_trc != ffi::AVCOL_TRC_UNSPECIFIED {
        (*src).color_trc
    } else if is_hlg_source(&job.source_hdr) {
        ffi::AVCOL_TRC_ARIB_STD_B67
    } else {
        ffi::AVCOL_TRC_SMPTE2084
    };
    (*dst).colorspace = if (*src).colorspace != ffi::AVCOL_SPC_UNSPECIFIED {
        (*src).colorspace
    } else {
        ffi::AVCOL_SPC_BT2020_NCL
    };
    (*dst).color_range = if (*src).color_range != ffi::AVCOL_RANGE_UNSPECIFIED {
        (*src).color_range
    } else {
        ffi::AVCOL_RANGE_MPEG
    };
}

/// Direct Vulkan `libplacebo` GPU frame processor with generic RGBA bitmap
/// overlay (`GpuBitmapOverlayCache`) and decoupled `goby-sub-render` ASS glyph
/// overlay (`AssOverlayRenderer` -> `GpuMonoOverlayCache`).
pub(super) struct PlaceboProcessor {
    pub(super) req: RenderRequest,
    pub(super) output_key: OutputPoolKey,
    pub(super) dst_sar: ffi::AVRational,
    bmp_cache: GpuBitmapOverlayCache,
    mono_cache: GpuMonoOverlayCache,
    ass: Option<AssOverlayRenderer>,
}

impl PlaceboProcessor {
    pub(super) fn new(
        req: RenderRequest,
        output_key: OutputPoolKey,
        dst_sar: ffi::AVRational,
        ass: Option<AssOverlayRenderer>,
    ) -> Self {
        Self {
            req,
            output_key,
            dst_sar,
            bmp_cache: GpuBitmapOverlayCache::new(),
            mono_cache: GpuMonoOverlayCache::new(),
            ass,
        }
    }

    pub(super) fn from_cached(cached: CachedPlaceboVideoState) -> Self {
        Self {
            req: cached.req,
            output_key: cached.output_key,
            dst_sar: cached.dst_sar,
            bmp_cache: cached.bmp_cache,
            mono_cache: cached.mono_cache,
            ass: cached.ass,
        }
    }

    pub(super) fn into_cached(
        mut self,
        hdr_mdcv: Option<[u8; 24]>,
        hdr_clli: Option<[u8; 4]>,
    ) -> CachedPlaceboVideoState {
        CachedPlaceboVideoState {
            req: self.req,
            output_key: self.output_key,
            dst_sar: self.dst_sar,
            ass: self.ass.take(),
            bmp_cache: std::mem::take(&mut self.bmp_cache),
            mono_cache: std::mem::take(&mut self.mono_cache),
            hdr_mdcv,
            hdr_clli,
        }
    }

    pub(super) unsafe fn extract_expected_hw_frames_addr(
        output_key: &OutputPoolKey,
        enc_ctx: *const ffi::AVCodecContext,
    ) -> Result<Option<usize>, String> {
        if output_key.kind.is_hardware() {
            let addr = if !enc_ctx.is_null()
                && !(*enc_ctx).hw_frames_ctx.is_null()
                && !(*(*enc_ctx).hw_frames_ctx).data.is_null()
            {
                Some((*(*enc_ctx).hw_frames_ctx).data as usize)
            } else {
                None
            };
            if addr.is_none() {
                return Err(format!(
                    "{} encoder missing AVHWFramesContext for direct libplacebo output",
                    output_key.kind.as_str()
                ));
            }
            Ok(addr)
        } else {
            Ok(None)
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) unsafe fn render_frame_ex(
        &mut self,
        hw: &PersistentHwState,
        job: &JobStartPayload,
        expected_frames_addr: Option<usize>,
        bitmap_cue: Option<&BitmapCue>,
        in_frame: *mut ffi::AVFrame,
        frame_us: i64,
        sync_gpu: bool,
    ) -> Result<AvFrame, String> {
        let Some(pl_ctx) = hw.pl_ctx.as_ref() else {
            return Err("direct libplacebo context unavailable".to_string());
        };
        let nopts = av_nopts();

        let has_bmp = if let Some(cue) = bitmap_cue {
            if self.bmp_cache.needs_upload(cue.cue_id) {
                let rects = cue.gpu_rects();
                self.bmp_cache
                    .sync_cue(pl_ctx, cue.cue_id, cue.canvas_w, cue.canvas_h, &rects)?;
            }
            true
        } else {
            self.bmp_cache.clear();
            false
        };

        let frame_ms = if frame_us != nopts {
            frame_us.max(0) / 1000
        } else {
            job.start_ms.max(0)
        };
        if let Some(ref mut ass) = self.ass {
            match ass.render_glyphs(frame_ms, self.output_key.width, self.output_key.height)? {
                RenderedGlyphs::Empty => self.mono_cache.clear(),
                RenderedGlyphs::Unchanged => {}
                RenderedGlyphs::Updated(glyphs) => {
                    let mono_rects: Vec<MonoOverlayRectRef<'_>> = glyphs
                        .iter()
                        .map(|g| MonoOverlayRectRef {
                            dst_x: g.dst_x,
                            dst_y: g.dst_y,
                            w: g.w,
                            h: g.h,
                            stride: g.stride,
                            color_rgba: g.color_rgba,
                            bitmap: g.bitmap,
                        })
                        .collect();
                    self.mono_cache.sync_rects(
                        pl_ctx,
                        self.output_key.width,
                        self.output_key.height,
                        &mono_rects,
                    )?;
                }
            }
        }

        stamp_source_hdr_fallback(job, in_frame);

        let mut dst_frame =
            hw.alloc_placebo_output_frame(&self.output_key, expected_frames_addr)?;
        let dst_ptr = dst_frame.as_mut_ptr();
        (*dst_ptr).pts = (*in_frame).pts;
        (*dst_ptr).sample_aspect_ratio = self.dst_sar;
        if self.req.preserve_hdr {
            stamp_preserve_hdr_color(job, in_frame, dst_ptr);
        }

        let bmp_opt = if has_bmp {
            Some(&mut self.bmp_cache)
        } else {
            None
        };
        let mono_opt = if self.mono_cache.is_active() {
            Some(&mut self.mono_cache)
        } else {
            None
        };
        goby_placebo::render_frame_with_overlays_ex(
            pl_ctx,
            in_frame,
            dst_ptr,
            &self.req,
            bmp_opt,
            mono_opt,
            sync_gpu,
        )?;
        Ok(dst_frame)
    }
}

impl Drop for PlaceboProcessor {
    fn drop(&mut self) {
        self.ass = None;
        self.bmp_cache.destroy_gpu_resources();
        self.mono_cache.destroy_gpu_resources();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn direct_placebo_pipeline_eligibility_rejects_missing_ctx_interlaced_and_subtitles() {
        let base_sw_job = JobStartPayload {
            video_codec: "h264".to_string(),
            decode_backend: "software".to_string(),
            encode_backend: "software".to_string(),
            target_width: 1280,
            target_height: 720,
            target_bit_depth: 8,
            ..Default::default()
        };

        let hw_no_pl = PersistentHwState::software_only();
        assert!(!can_use_direct_placebo_pipeline(&base_sw_job, &hw_no_pl));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            false,
            false,
            true,
            false,
            false,
            false,
            true,
            &base_sw_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Cpu,
            true,
            true,
            true,
            true,
            true,
            true,
            true,
            &base_sw_job
        ));
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            false,
            false,
            false,
            false,
            &base_sw_job
        ));

        let mut job_10bit = base_sw_job.clone();
        job_10bit.target_bit_depth = 10;
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            false,
            false,
            false,
            false,
            &job_10bit
        ));

        let mut job_12bit = base_sw_job.clone();
        job_12bit.target_bit_depth = 12;
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            true,
            true,
            &job_12bit
        ));

        let mut interlaced = base_sw_job.clone();
        interlaced.source_interlaced = true;
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            false,
            false,
            &interlaced
        ));

        let mut text_sub = base_sw_job.clone();
        text_sub.burn_subtitle_path = "/tmp/ep01.ass".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            true,
            true,
            &text_sub
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            true,
            false,
            &text_sub
        ));

        let mut bmp_sub = base_sw_job.clone();
        bmp_sub.burn_subtitle_codec = "pgs".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            true,
            false,
            &bmp_sub
        ));

        let vaapi_job = JobStartPayload {
            video_codec: "hevc".to_string(),
            decode_backend: "vaapi".to_string(),
            encode_backend: "vaapi".to_string(),
            target_width: 1920,
            target_height: 1080,
            target_bit_depth: 10,
            ..Default::default()
        };
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            false,
            true,
            &vaapi_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            true,
            false,
            false,
            false,
            true,
            &vaapi_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            false,
            false,
            false,
            false,
            true,
            &vaapi_job
        ));

        // Intel QSV via vaapi_parent_ctx requires both QSV device (with vaapi_parent) and VA-API interop.
        let qsv_job = JobStartPayload {
            video_codec: "hevc".to_string(),
            decode_backend: "qsv".to_string(),
            encode_backend: "qsv".to_string(),
            target_width: 1920,
            target_height: 1080,
            target_bit_depth: 10,
            ..Default::default()
        };
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            true,
            true,
            false,
            false,
            true,
            &qsv_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            true,
            false,
            false,
            false,
            true,
            &qsv_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            true,
            false,
            false,
            true,
            &qsv_job
        ));

        let mut cuda_job = base_sw_job.clone();
        cuda_job.decode_backend = "cuda".to_string();
        cuda_job.encode_backend = "nvenc".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            false,
            true,
            false,
            true,
            &cuda_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            false,
            true,
            &cuda_job
        ));

        let mut vk_job = base_sw_job.clone();
        vk_job.decode_backend = "vulkan".to_string();
        vk_job.encode_backend = "vulkan".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            false,
            false,
            true,
            true,
            &vk_job
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            true,
            true,
            false,
            true,
            &vk_job
        ));

        // Hybrid Vulkan Video decode paired with VA-API, NVENC, or QSV encode.
        let mut hybrid_vk_vaapi = base_sw_job.clone();
        hybrid_vk_vaapi.decode_backend = "vulkan".to_string();
        hybrid_vk_vaapi.encode_backend = "vaapi".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            true,
            true,
            &hybrid_vk_vaapi
        ));
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            false,
            true,
            &hybrid_vk_vaapi
        ));

        let mut hybrid_vk_nvenc = base_sw_job.clone();
        hybrid_vk_nvenc.decode_backend = "vulkan".to_string();
        hybrid_vk_nvenc.encode_backend = "nvenc".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            false,
            false,
            true,
            true,
            true,
            &hybrid_vk_nvenc
        ));

        let mut hybrid_vk_qsv = base_sw_job.clone();
        hybrid_vk_qsv.decode_backend = "vulkan".to_string();
        hybrid_vk_qsv.encode_backend = "qsv".to_string();
        assert!(is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            false,
            true,
            true,
            false,
            true,
            true,
            &hybrid_vk_qsv
        ));
    }

    #[test]
    fn placebo_route_snapshot_enforces_typed_cuda_vaapi_and_software_agreement() {
        let cuda_key = resolve_placebo_output_key("nvenc", ffi::AV_PIX_FMT_NV12, 1920, 1080)
            .expect("resolve cuda output key");
        assert_eq!(cuda_key.kind, OutputPoolKind::Cuda);
        assert_eq!(cuda_key.encoder_pix_fmt(), ffi::AV_PIX_FMT_CUDA);

        let cuda_valid = PlaceboRouteSnapshot {
            output_key: cuda_key,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_CUDA,
            hw_device_addr: Some(0x1000),
            pool_frames_addr: Some(0x2000),
            enc_name: "h264_nvenc",
            enc_width: 1920,
            enc_height: 1080,
            enc_pix_fmt: ffi::AV_PIX_FMT_CUDA,
            enc_device_addr: Some(0x1000),
            enc_frames: Some(FramesCtxSnapshot {
                format: ffi::AV_PIX_FMT_CUDA,
                sw_format: ffi::AV_PIX_FMT_NV12,
                width: 1920,
                height: 1080,
                device_type: ffi::AV_HWDEVICE_TYPE_CUDA,
                frames_data_addr: 0x2000,
                device_data_addr: Some(0x1000),
            }),
        };
        assert!(verify_placebo_route_snapshot(&cuda_valid).is_ok());

        let mut cuda_with_vaapi_pixfmt = cuda_valid;
        cuda_with_vaapi_pixfmt.enc_pix_fmt = ffi::AV_PIX_FMT_VAAPI;
        assert!(verify_placebo_route_snapshot(&cuda_with_vaapi_pixfmt)
            .expect_err("CUDA pool + AV_PIX_FMT_VAAPI must be rejected")
            .contains("pix_fmt"));

        let mut cuda_with_vaapi_enc = cuda_valid;
        cuda_with_vaapi_enc.enc_name = "h264_vaapi";
        assert!(verify_placebo_route_snapshot(&cuda_with_vaapi_enc).is_err());

        let mut cuda_with_sw_enc = cuda_valid;
        cuda_with_sw_enc.enc_name = "libx264";
        assert!(verify_placebo_route_snapshot(&cuda_with_sw_enc).is_err());

        let mut cuda_on_vaapi_dev = cuda_valid;
        cuda_on_vaapi_dev.hw_device_type = ffi::AV_HWDEVICE_TYPE_VAAPI;
        assert!(verify_placebo_route_snapshot(&cuda_on_vaapi_dev).is_err());

        let mut cuda_stale_pool = cuda_valid;
        cuda_stale_pool.pool_frames_addr = Some(0x3000);
        assert!(verify_placebo_route_snapshot(&cuda_stale_pool).is_err());

        let mut cuda_bad_frames_fmt = cuda_valid;
        cuda_bad_frames_fmt.enc_frames.as_mut().unwrap().format = ffi::AV_PIX_FMT_VAAPI;
        assert!(verify_placebo_route_snapshot(&cuda_bad_frames_fmt).is_err());

        let mut cuda_bad_frames_sw = cuda_valid;
        cuda_bad_frames_sw.enc_frames.as_mut().unwrap().sw_format = ffi::AV_PIX_FMT_P010LE;
        assert!(verify_placebo_route_snapshot(&cuda_bad_frames_sw).is_err());

        let mut cuda_bad_enc_dev = cuda_valid;
        cuda_bad_enc_dev.enc_device_addr = Some(0x9999);
        assert!(verify_placebo_route_snapshot(&cuda_bad_enc_dev).is_err());

        let vaapi_key = resolve_placebo_output_key("vaapi", ffi::AV_PIX_FMT_P010LE, 3840, 2160)
            .expect("resolve vaapi output key");
        let vaapi_valid = PlaceboRouteSnapshot {
            output_key: vaapi_key,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_VAAPI,
            hw_device_addr: Some(0x4000),
            pool_frames_addr: Some(0x5000),
            enc_name: "hevc_vaapi",
            enc_width: 3840,
            enc_height: 2160,
            enc_pix_fmt: ffi::AV_PIX_FMT_VAAPI,
            enc_device_addr: Some(0x4000),
            enc_frames: Some(FramesCtxSnapshot {
                format: ffi::AV_PIX_FMT_VAAPI,
                sw_format: ffi::AV_PIX_FMT_P010LE,
                width: 3840,
                height: 2160,
                device_type: ffi::AV_HWDEVICE_TYPE_VAAPI,
                frames_data_addr: 0x5000,
                device_data_addr: Some(0x4000),
            }),
        };
        assert!(verify_placebo_route_snapshot(&vaapi_valid).is_ok());

        let mut vaapi_with_cuda_pixfmt = vaapi_valid;
        vaapi_with_cuda_pixfmt.enc_pix_fmt = ffi::AV_PIX_FMT_CUDA;
        assert!(verify_placebo_route_snapshot(&vaapi_with_cuda_pixfmt).is_err());

        let sw_key = resolve_placebo_output_key("software", ffi::AV_PIX_FMT_YUV420P, 1280, 720)
            .expect("resolve software output key");
        let sw_valid = PlaceboRouteSnapshot {
            output_key: sw_key,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_VAAPI,
            hw_device_addr: Some(0x4000),
            pool_frames_addr: None,
            enc_name: "libx264",
            enc_width: 1280,
            enc_height: 720,
            enc_pix_fmt: ffi::AV_PIX_FMT_YUV420P,
            enc_device_addr: None,
            enc_frames: None,
        };
        assert!(verify_placebo_route_snapshot(&sw_valid).is_ok());

        let mut sw_with_hw_pixfmt = sw_valid;
        sw_with_hw_pixfmt.enc_pix_fmt = ffi::AV_PIX_FMT_VAAPI;
        assert!(verify_placebo_route_snapshot(&sw_with_hw_pixfmt).is_err());

        let mut sw_with_hw_dev = sw_valid;
        sw_with_hw_dev.enc_device_addr = Some(0x4000);
        assert!(verify_placebo_route_snapshot(&sw_with_hw_dev).is_err());

        let mut sw_with_hw_enc = sw_valid;
        sw_with_hw_enc.enc_name = "h264_nvenc";
        assert!(verify_placebo_route_snapshot(&sw_with_hw_enc).is_err());

        let qsv_key = resolve_placebo_output_key("qsv", ffi::AV_PIX_FMT_NV12, 1280, 720)
            .expect("resolve qsv output key");
        assert_eq!(qsv_key.kind, OutputPoolKind::Qsv);
        assert_eq!(qsv_key.encoder_pix_fmt(), ffi::AV_PIX_FMT_QSV);
        let qsv_valid = PlaceboRouteSnapshot {
            output_key: qsv_key,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_QSV,
            hw_device_addr: Some(0x6000),
            pool_frames_addr: Some(0x6100),
            enc_name: "h264_qsv",
            enc_width: 1280,
            enc_height: 720,
            enc_pix_fmt: ffi::AV_PIX_FMT_QSV,
            enc_device_addr: Some(0x6000),
            enc_frames: Some(FramesCtxSnapshot {
                format: ffi::AV_PIX_FMT_QSV,
                sw_format: ffi::AV_PIX_FMT_NV12,
                width: 1280,
                height: 720,
                device_type: ffi::AV_HWDEVICE_TYPE_QSV,
                frames_data_addr: 0x6100,
                device_data_addr: Some(0x6000),
            }),
        };
        assert!(verify_placebo_route_snapshot(&qsv_valid).is_ok());

        let mut qsv_wrong_enc = qsv_valid;
        qsv_wrong_enc.enc_name = "h264_vaapi";
        assert!(verify_placebo_route_snapshot(&qsv_wrong_enc).is_err());

        let mut qsv_wrong_pixfmt = qsv_valid;
        qsv_wrong_pixfmt.enc_pix_fmt = ffi::AV_PIX_FMT_VAAPI;
        assert!(verify_placebo_route_snapshot(&qsv_wrong_pixfmt).is_err());

        assert!(resolve_placebo_output_key("videotoolbox", ffi::AV_PIX_FMT_NV12, 1280, 720).is_err());
        assert!(resolve_placebo_output_key("qsv", ffi::AV_PIX_FMT_YUV420P, 1280, 720).is_err());
        assert!(resolve_placebo_output_key("cuda", ffi::AV_PIX_FMT_YUV420P, 1280, 720).is_err());
        assert!(resolve_placebo_output_key("software", ffi::AV_PIX_FMT_CUDA, 1280, 720).is_err());

        // Native and hybrid derived-Vulkan route agreement (8-bit NV12 + 10-bit P010LE).
        let vk_key = resolve_placebo_output_key("vulkan", ffi::AV_PIX_FMT_P010LE, 3840, 2160)
            .expect("resolve vulkan 10-bit output key");
        assert_eq!(vk_key.kind, OutputPoolKind::Vulkan);
        assert_eq!(vk_key.encoder_pix_fmt(), ffi::AV_PIX_FMT_VULKAN);

        let vk_valid = PlaceboRouteSnapshot {
            output_key: vk_key,
            hw_device_type: ffi::AV_HWDEVICE_TYPE_VULKAN,
            hw_device_addr: Some(0x7000),
            pool_frames_addr: Some(0x8000),
            enc_name: "hevc_vulkan",
            enc_width: 3840,
            enc_height: 2160,
            enc_pix_fmt: ffi::AV_PIX_FMT_VULKAN,
            enc_device_addr: Some(0x7000),
            enc_frames: Some(FramesCtxSnapshot {
                format: ffi::AV_PIX_FMT_VULKAN,
                sw_format: ffi::AV_PIX_FMT_P010LE,
                width: 3840,
                height: 2160,
                device_type: ffi::AV_HWDEVICE_TYPE_VULKAN,
                frames_data_addr: 0x8000,
                device_data_addr: Some(0x7000),
            }),
        };
        assert!(verify_placebo_route_snapshot(&vk_valid).is_ok());

        let mut vk_wrong_enc = vk_valid;
        vk_wrong_enc.enc_name = "hevc_vaapi";
        assert!(verify_placebo_route_snapshot(&vk_wrong_enc).is_err());

        let mut vk_wrong_pixfmt = vk_valid;
        vk_wrong_pixfmt.enc_pix_fmt = ffi::AV_PIX_FMT_VAAPI;
        assert!(verify_placebo_route_snapshot(&vk_wrong_pixfmt).is_err());

        let mut vk_wrong_dev_type = vk_valid;
        vk_wrong_dev_type.hw_device_type = ffi::AV_HWDEVICE_TYPE_VAAPI;
        assert!(verify_placebo_route_snapshot(&vk_wrong_dev_type).is_err());

        let mut vk_wrong_dev_addr = vk_valid;
        vk_wrong_dev_addr.enc_device_addr = Some(0x9999);
        assert!(verify_placebo_route_snapshot(&vk_wrong_dev_addr).is_err());
    }

    #[test]
    fn direct_placebo_vulkan_gating_requires_shared_vk_device() {
        let vk_job = JobStartPayload {
            video_codec: "hevc".to_string(),
            decode_backend: "vulkan".to_string(),
            encode_backend: "vulkan".to_string(),
            target_width: 1920,
            target_height: 1080,
            target_bit_depth: 10,
            ..Default::default()
        };
        let hw = PersistentHwState::software_only();
        assert!(!hw.pl_vulkan_shared);
        assert!(!can_use_direct_placebo_pipeline(&vk_job, &hw));

        // Even with pl_ctx present, unshared headless Vulkan must reject Vulkan Video jobs.
        assert!(!is_job_eligible_for_direct_placebo(
            PipelineMode::Placebo,
            true,
            true,
            true,
            false,
            false,
            false,
            true,
            &vk_job
        ));
    }

    #[test]
    fn placebo_processor_retains_overlay_caches_across_windows_and_clears_on_teardown() {
        let sw_key = OutputPoolKey::software(ffi::AV_PIX_FMT_YUV420P, 128, 72);
        let mut proc = PlaceboProcessor::new(
            RenderRequest::default(),
            sw_key,
            goby_libav::rational(1, 1),
            None,
        );
        proc.bmp_cache.mark_uploaded(42);
        assert!(!proc.bmp_cache.needs_upload(42));
        assert_eq!(proc.bmp_cache.upload_count(), 1);

        let cached = proc.into_cached(None, None);
        assert!(
            !cached.bmp_cache.needs_upload(42),
            "into_cached must retain bmp_cache across window boundaries"
        );
        assert_eq!(cached.bmp_cache.upload_count(), 1);

        let restored = PlaceboProcessor::from_cached(cached);
        assert!(!restored.bmp_cache.needs_upload(42));
        assert_eq!(restored.bmp_cache.upload_count(), 1);

        let mut cached2 = restored.into_cached(None, None);
        cached2.clear_gpu_overlays();
        assert!(
            cached2.bmp_cache.needs_upload(42),
            "clear_gpu_overlays must clear cached overlay state before GPU teardown"
        );
    }
}
