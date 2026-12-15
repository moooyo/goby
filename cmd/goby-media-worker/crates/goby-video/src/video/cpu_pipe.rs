use std::ffi::c_int;
use std::ptr;

use goby_helper_wire::{JobResult, JobStartPayload};
use goby_libav::{av_err_string, av_nopts, ffi, AvBufferRef, AvFrame, SwsScaler};
use goby_sub_render::AssOverlayRenderer;

use crate::hw_device::{hw_pix_fmt_for_device_type, PersistentHwState};

use super::bitmap_sub::BitmapSubtitleBurner;
use super::color::{is_hdr_source, is_hlg_source};

/// Precomputed 10-bit PQ/HLG -> 8-bit BT.709 SDR tone-mapping tables.
/// Keeps non-Vulkan CPU HDR fallback strictly zero-`libavfilter` while avoiding
/// per-pixel transcendental math on the hot frame loop.
struct HdrTonemapLuts {
    /// Maps 10-bit limited-range Y (`[0..1023]`) to 8-bit BT.709 limited-range Y (`[16..235]`).
    y_lut: [u8; 1024],
    /// Fixed-point 8.8 chroma attenuation factor (`256 == 1.0`) per 10-bit Y level
    /// so bright HDR highlights desaturate smoothly instead of clipping.
    chroma_scale: [u16; 1024],
}

fn hable_partial(x: f64) -> f64 {
    const A: f64 = 0.15;
    const B: f64 = 0.50;
    const C: f64 = 0.10;
    const D: f64 = 0.20;
    const E: f64 = 0.02;
    const F: f64 = 0.30;
    ((x * (A * x + C * B) + D * E) / (x * (A * x + B) + D * F)) - E / F
}

fn bt709_oetf(linear: f64) -> f64 {
    let l = linear.clamp(0.0, 1.0);
    if l < 0.018 {
        4.5 * l
    } else {
        1.099 * l.powf(0.45) - 0.099
    }
}

fn pq_eotf_nits(v: f64) -> f64 {
    const M1: f64 = 2610.0 / 16384.0;
    const M2: f64 = (2523.0 / 4096.0) * 128.0;
    const C1: f64 = 3424.0 / 4096.0;
    const C2: f64 = (2413.0 / 4096.0) * 32.0;
    const C3: f64 = (2392.0 / 4096.0) * 32.0;
    let vp = v.clamp(0.0, 1.0).powf(1.0 / M2);
    let num = (vp - C1).max(0.0);
    let den = (C2 - C3 * vp).max(1e-9);
    (num / den).powf(1.0 / M1) * 10_000.0
}

fn hlg_eotf_nits(v: f64) -> f64 {
    const A: f64 = 0.17883277;
    const B: f64 = 0.28466892;
    const C: f64 = 0.55991073;
    let e = v.clamp(0.0, 1.0);
    let scene = if e <= 0.5 {
        (e * e) / 3.0
    } else {
        (((e - C) / A).exp() + B) / 12.0
    };
    scene.powf(1.2) * 1000.0
}

impl HdrTonemapLuts {
    fn build(is_hlg: bool) -> Self {
        let mut y_lut = [16u8; 1024];
        let mut chroma_scale = [256u16; 1024];
        let ref_white = 203.0_f64;
        let peak_white = hable_partial(1000.0 / ref_white);

        for (i, slot) in y_lut.iter_mut().enumerate() {
            let norm = ((i as f64 - 64.0) / 876.0).clamp(0.0, 1.0);
            let nits = if is_hlg {
                hlg_eotf_nits(norm)
            } else {
                pq_eotf_nits(norm)
            };
            let mapped = (hable_partial(nits / ref_white) / peak_white).clamp(0.0, 1.0);
            let sdr = bt709_oetf(mapped);
            *slot = (16.0 + sdr * 219.0).round().clamp(16.0, 235.0) as u8;

            // Smooth highlight desaturation + BT.2020 -> BT.709 conservative chroma trim (~0.88).
            let highlight_rolloff = if nits <= ref_white {
                1.0
            } else {
                (ref_white / nits).powf(0.28).clamp(0.35, 1.0)
            };
            let scale = (0.88 * highlight_rolloff * 256.0).round().clamp(64.0, 256.0);
            chroma_scale[i] = scale as u16;
        }
        Self {
            y_lut,
            chroma_scale,
        }
    }

    unsafe fn apply_10bit_to_8bit(
        &self,
        src_yuv420p10: *const ffi::AVFrame,
        dst_8bit: *mut ffi::AVFrame,
    ) -> Result<(), String> {
        let w = (*src_yuv420p10).width as usize;
        let h = (*src_yuv420p10).height as usize;
        let dst_fmt = (*dst_8bit).format as ffi::AVPixelFormat;
        if dst_fmt != ffi::AV_PIX_FMT_YUV420P && dst_fmt != ffi::AV_PIX_FMT_NV12 {
            return Err(format!(
                "unsupported CPU HDR tonemap output pixel format {}",
                dst_fmt as i32
            ));
        }

        let sy_ls = (*src_yuv420p10).linesize[0] as usize;
        let su_ls = (*src_yuv420p10).linesize[1] as usize;
        let sv_ls = (*src_yuv420p10).linesize[2] as usize;
        let dy_ls = (*dst_8bit).linesize[0] as usize;
        let du_ls = (*dst_8bit).linesize[1] as usize;
        let dv_ls = (*dst_8bit).linesize[2] as usize;

        for r in 0..h {
            let srow = std::slice::from_raw_parts(
                (*src_yuv420p10).data[0].add(r * sy_ls) as *const u16,
                w,
            );
            let drow = std::slice::from_raw_parts_mut((*dst_8bit).data[0].add(r * dy_ls), w);
            for c in 0..w {
                let y10 = (srow[c] as usize).min(1023);
                drow[c] = self.y_lut[y10];
            }
        }

        let cw = w / 2;
        let ch = h / 2;
        for r in 0..ch {
            let yrow = std::slice::from_raw_parts(
                (*src_yuv420p10).data[0].add((r * 2) * sy_ls) as *const u16,
                w,
            );
            let urow = std::slice::from_raw_parts(
                (*src_yuv420p10).data[1].add(r * su_ls) as *const u16,
                cw,
            );
            let vrow = std::slice::from_raw_parts(
                (*src_yuv420p10).data[2].add(r * sv_ls) as *const u16,
                cw,
            );
            if dst_fmt == ffi::AV_PIX_FMT_YUV420P {
                let du = std::slice::from_raw_parts_mut((*dst_8bit).data[1].add(r * du_ls), cw);
                let dv = std::slice::from_raw_parts_mut((*dst_8bit).data[2].add(r * dv_ls), cw);
                for c in 0..cw {
                    let y10 = (yrow[c * 2] as usize).min(1023);
                    let scale = self.chroma_scale[y10] as i32;
                    let u_delta = (urow[c] as i32) - 512;
                    let v_delta = (vrow[c] as i32) - 512;
                    du[c] = (128 + ((u_delta * scale) >> 10)).clamp(16, 240) as u8;
                    dv[c] = (128 + ((v_delta * scale) >> 10)).clamp(16, 240) as u8;
                }
            } else {
                let duv =
                    std::slice::from_raw_parts_mut((*dst_8bit).data[1].add(r * du_ls), cw * 2);
                for c in 0..cw {
                    let y10 = (yrow[c * 2] as usize).min(1023);
                    let scale = self.chroma_scale[y10] as i32;
                    let u_delta = (urow[c] as i32) - 512;
                    let v_delta = (vrow[c] as i32) - 512;
                    duv[c * 2] = (128 + ((u_delta * scale) >> 10)).clamp(16, 240) as u8;
                    duv[c * 2 + 1] = (128 + ((v_delta * scale) >> 10)).clamp(16, 240) as u8;
                }
            }
        }
        Ok(())
    }
}

/// Direct CPU/fallback video processing pipeline using `libswscale` (`SwsScaler`)
/// and direct `libass` (`AssOverlayRenderer`) with zero `libavfilter` dependency.
/// Serves non-Vulkan CPU hosts and non-placebo HW encoder fallbacks (QSV / VideoToolbox).
pub(super) struct CpuVideoPipeline {
    out_w: i32,
    out_h: i32,
    sw_out_fmt: ffi::AVPixelFormat,
    enc_pix_fmt: ffi::AVPixelFormat,
    dst_sar: ffi::AVRational,
    deinterlace: bool,
    hdr_tonemap: bool,
    preserve_hdr: bool,
    hw_upload_frames: Option<AvBufferRef>,
    scaler: SwsScaler,
    sw_dl_buf: Option<AvFrame>,
    deint_buf: Option<AvFrame>,
    hdr_10bit_buf: Option<AvFrame>,
    sw_out_buf: Option<AvFrame>,
    tonemap_luts: Option<HdrTonemapLuts>,
    ass: Option<AssOverlayRenderer>,
}

impl CpuVideoPipeline {
    #[allow(clippy::too_many_arguments)]
    pub(super) fn new(
        job: &JobStartPayload,
        hw: &PersistentHwState,
        out_w: i32,
        out_h: i32,
        sw_out_fmt: ffi::AVPixelFormat,
        dst_sar: ffi::AVRational,
        use_hw_encode: bool,
        preserve_hdr: bool,
    ) -> Result<Self, JobResult> {
        if out_w <= 0 || out_h <= 0 {
            return Err(JobResult::error(
                "filter_failed",
                true,
                format!("invalid CPU video output dimensions {}x{}", out_w, out_h),
            ));
        }
        let hdr_tonemap = is_hdr_source(&job.source_hdr) && !preserve_hdr;
        let tonemap_luts = if hdr_tonemap {
            Some(HdrTonemapLuts::build(is_hlg_source(&job.source_hdr)))
        } else {
            None
        };

        let ass = if !job.burn_subtitle_path.is_empty() {
            match AssOverlayRenderer::from_path(
                &job.burn_subtitle_path,
                &job.burn_subtitle_fonts_dir,
                out_w,
                out_h,
            ) {
                Ok(renderer) => Some(renderer),
                Err(err) => {
                    return Err(JobResult::error(
                        "filter_failed",
                        true,
                        format!("CPU libass subtitle init failed: {}", err),
                    ));
                }
            }
        } else {
            None
        };

        // VideoToolbox accepts software NV12/P010LE frames directly without a
        // pre-allocated AVHWFramesContext; VAAPI/CUDA/QSV HW encoders require one.
        let needs_hw_upload_pool =
            use_hw_encode && hw.hw_device_type != ffi::AV_HWDEVICE_TYPE_VIDEOTOOLBOX;
        let (enc_pix_fmt, hw_upload_frames) = if needs_hw_upload_pool {
            let Some(ref dev_ctx) = hw.hw_device_ctx else {
                return Err(JobResult::error(
                    "video_enc_init_failed",
                    true,
                    "HW encode requested without active hw_device_ctx",
                ));
            };
            let hw_fmt = hw_pix_fmt_for_device_type(hw.hw_device_type);
            let pool = create_hw_frames_pool(dev_ctx.as_ptr(), hw_fmt, sw_out_fmt, out_w, out_h, 32)
                .map_err(|err| JobResult::error("video_enc_init_failed", true, err))?;
            (hw_fmt, Some(pool))
        } else {
            (sw_out_fmt, None)
        };

        Ok(Self {
            out_w,
            out_h,
            sw_out_fmt,
            enc_pix_fmt,
            dst_sar,
            deinterlace: job.source_interlaced,
            hdr_tonemap,
            preserve_hdr,
            hw_upload_frames,
            scaler: SwsScaler::new(),
            sw_dl_buf: None,
            deint_buf: None,
            hdr_10bit_buf: None,
            sw_out_buf: None,
            tonemap_luts,
            ass,
        })
    }

    pub(super) fn out_w(&self) -> i32 {
        self.out_w
    }

    pub(super) fn out_h(&self) -> i32 {
        self.out_h
    }

    pub(super) fn encoder_pix_fmt(&self) -> ffi::AVPixelFormat {
        self.enc_pix_fmt
    }

    pub(super) fn dst_sar(&self) -> ffi::AVRational {
        self.dst_sar
    }

    pub(super) fn hw_frames_ctx(&self) -> Option<&AvBufferRef> {
        self.hw_upload_frames.as_ref()
    }

    /// Processes `in_frame` through optional HW download, CPU vertical blend
    /// deinterlacing, `SwsScaler` scale/format conversion (plus LUT HDR->SDR
    /// tone-mapping when required), direct `libass` text subtitle blending,
    /// bitmap subtitle compositing, and optional HW upload into `out_frame`.
    pub(super) unsafe fn process_frame(
        &mut self,
        job: &JobStartPayload,
        in_frame: *mut ffi::AVFrame,
        sub_burner: Option<&BitmapSubtitleBurner>,
        frame_us: i64,
        out_frame: *mut ffi::AVFrame,
    ) -> Result<(), String> {
        if in_frame.is_null() || out_frame.is_null() {
            return Err("CpuVideoPipeline::process_frame called with null frame".to_string());
        }

        // 1. Download hardware surfaces (e.g. VAAPI/QSV/VideoToolbox decode) to CPU memory.
        let sw_in: *const ffi::AVFrame = if !(*in_frame).hw_frames_ctx.is_null() {
            if self.sw_dl_buf.is_none() {
                self.sw_dl_buf = Some(
                    AvFrame::alloc().ok_or_else(|| "failed to alloc sw_dl_buf".to_string())?,
                );
            }
            let dl = self.sw_dl_buf.as_mut().unwrap();
            dl.unref();
            let rc = ffi::av_hwframe_transfer_data(dl.as_mut_ptr(), in_frame, 0);
            if rc < 0 {
                return Err(format!("av_hwframe_transfer_data(download) failed: {}", av_err_string(rc)));
            }
            let _ = ffi::av_frame_copy_props(dl.as_mut_ptr(), in_frame);
            dl.as_ptr()
        } else {
            in_frame as *const ffi::AVFrame
        };

        // 2. Optional CPU deinterlace via 3-tap vertical field blend ([1, 2, 1] / 4).
        let proc_in: *const ffi::AVFrame = if self.deinterlace {
            let deint = ensure_sw_frame(
                &mut self.deint_buf,
                (*sw_in).width,
                (*sw_in).height,
                (*sw_in).format as ffi::AVPixelFormat,
            )?;
            let rc = ffi::av_frame_copy(deint, sw_in);
            if rc < 0 {
                return Err(format!("av_frame_copy for deinterlace failed: {}", av_err_string(rc)));
            }
            let _ = ffi::av_frame_copy_props(deint, sw_in);
            blend_deinterlace_frame(deint);
            deint as *const ffi::AVFrame
        } else {
            sw_in
        };

        // 3. Allocate/prepare CPU output frame (either directly into out_frame, or into
        // sw_out_buf when a final HW upload pass is needed).
        let dst_sw_ptr: *mut ffi::AVFrame = if self.hw_upload_frames.is_some() {
            ensure_sw_frame(&mut self.sw_out_buf, self.out_w, self.out_h, self.sw_out_fmt)?
        } else {
            ffi::av_frame_unref(out_frame);
            (*out_frame).width = self.out_w;
            (*out_frame).height = self.out_h;
            (*out_frame).format = self.sw_out_fmt as c_int;
            let rc = ffi::av_frame_get_buffer(out_frame, 32);
            if rc < 0 {
                return Err(format!("av_frame_get_buffer failed: {}", av_err_string(rc)));
            }
            out_frame
        };

        // 4. Scale / pixel-format convert / LUT HDR->SDR tone-map.
        let src_w = (*proc_in).width;
        let src_h = (*proc_in).height;
        let src_fmt = (*proc_in).format as ffi::AVPixelFormat;

        if self.hdr_tonemap {
            let tmp10 = ensure_sw_frame(
                &mut self.hdr_10bit_buf,
                self.out_w,
                self.out_h,
                ffi::AV_PIX_FMT_YUV420P10LE,
            )?;
            if src_w == self.out_w
                && src_h == self.out_h
                && src_fmt == ffi::AV_PIX_FMT_YUV420P10LE
            {
                let rc = ffi::av_frame_copy(tmp10, proc_in);
                if rc < 0 {
                    return Err(format!("av_frame_copy(hdr10) failed: {}", av_err_string(rc)));
                }
            } else {
                self.scaler.scale_frame(
                    proc_in,
                    tmp10,
                    ffi::AVCOL_SPC_BT2020_NCL,
                    ffi::AVCOL_RANGE_MPEG,
                    ffi::AVCOL_SPC_BT2020_NCL,
                    ffi::AVCOL_RANGE_MPEG,
                    ffi::SWS_BICUBIC as c_int,
                )?;
            }
            let luts = self
                .tonemap_luts
                .as_ref()
                .ok_or_else(|| "missing HDR tonemap LUTs".to_string())?;
            luts.apply_10bit_to_8bit(tmp10, dst_sw_ptr)?;
            goby_placebo::strip_hdr_side_data(dst_sw_ptr);
            (*dst_sw_ptr).color_primaries = ffi::AVCOL_PRI_BT709;
            (*dst_sw_ptr).color_trc = ffi::AVCOL_TRC_BT709;
            (*dst_sw_ptr).colorspace = ffi::AVCOL_SPC_BT709;
            (*dst_sw_ptr).color_range = ffi::AVCOL_RANGE_MPEG;
        } else if src_w == self.out_w && src_h == self.out_h && src_fmt == self.sw_out_fmt {
            let rc = ffi::av_frame_copy(dst_sw_ptr, proc_in);
            if rc < 0 {
                return Err(format!("av_frame_copy failed: {}", av_err_string(rc)));
            }
            copy_color_tags(job, proc_in, dst_sw_ptr, self.preserve_hdr);
        } else {
            let dst_cs = if self.preserve_hdr {
                ffi::AVCOL_SPC_BT2020_NCL
            } else {
                ffi::AVCOL_SPC_BT709
            };
            self.scaler.scale_frame(
                proc_in,
                dst_sw_ptr,
                (*proc_in).colorspace,
                (*proc_in).color_range,
                dst_cs,
                ffi::AVCOL_RANGE_MPEG,
                ffi::SWS_BICUBIC as c_int,
            )?;
            copy_color_tags(job, proc_in, dst_sw_ptr, self.preserve_hdr);
        }

        (*dst_sw_ptr).pts = (*in_frame).pts;
        (*dst_sw_ptr).sample_aspect_ratio = self.dst_sar;

        // 5. Burn text (ASS/SRT/VTT via direct libass) and bitmap (PGS/VobSub) subtitles.
        let nopts = av_nopts();
        let frame_ms = if frame_us != nopts {
            frame_us.max(0) / 1000
        } else {
            job.start_ms.max(0)
        };
        if let Some(ref mut ass) = self.ass {
            ass.render_onto_cpu_frame(frame_ms, dst_sw_ptr)?;
        }
        if let Some(burner) = sub_burner {
            if frame_us != nopts {
                burner.composite_onto_frame(dst_sw_ptr, frame_us);
            }
        }

        // 6. Optional HW upload into encoder surface pool (non-Vulkan VAAPI/CUDA/QSV).
        if let Some(ref hw_frames) = self.hw_upload_frames {
            ffi::av_frame_unref(out_frame);
            let alloc_rc = ffi::av_hwframe_get_buffer(hw_frames.as_ptr() as *mut _, out_frame, 0);
            if alloc_rc < 0 {
                return Err(format!("av_hwframe_get_buffer failed: {}", av_err_string(alloc_rc)));
            }
            let up_rc = ffi::av_hwframe_transfer_data(out_frame, dst_sw_ptr, 0);
            if up_rc < 0 {
                return Err(format!("av_hwframe_transfer_data(upload) failed: {}", av_err_string(up_rc)));
            }
            (*out_frame).pts = (*dst_sw_ptr).pts;
            (*out_frame).sample_aspect_ratio = (*dst_sw_ptr).sample_aspect_ratio;
            (*out_frame).color_primaries = (*dst_sw_ptr).color_primaries;
            (*out_frame).color_trc = (*dst_sw_ptr).color_trc;
            (*out_frame).colorspace = (*dst_sw_ptr).colorspace;
            (*out_frame).color_range = (*dst_sw_ptr).color_range;
        }

        Ok(())
    }
}

unsafe fn ensure_sw_frame(
    slot: &mut Option<AvFrame>,
    w: i32,
    h: i32,
    fmt: ffi::AVPixelFormat,
) -> Result<*mut ffi::AVFrame, String> {
    if slot.is_none() {
        *slot = Some(AvFrame::alloc().ok_or_else(|| "failed to alloc AVFrame".to_string())?);
    }
    let f = slot.as_mut().unwrap().as_mut_ptr();
    let needs_alloc = (*f).width != w
        || (*f).height != h
        || (*f).format != (fmt as c_int)
        || (*f).data[0].is_null();
    if needs_alloc {
        ffi::av_frame_unref(f);
        (*f).width = w;
        (*f).height = h;
        (*f).format = fmt as c_int;
        let rc = ffi::av_frame_get_buffer(f, 32);
        if rc < 0 {
            return Err(format!("av_frame_get_buffer failed: {}", av_err_string(rc)));
        }
    } else {
        let rc = ffi::av_frame_make_writable(f);
        if rc < 0 {
            return Err(format!("av_frame_make_writable failed: {}", av_err_string(rc)));
        }
    }
    Ok(f)
}

unsafe fn copy_color_tags(
    job: &JobStartPayload,
    src: *const ffi::AVFrame,
    dst: *mut ffi::AVFrame,
    preserve_hdr: bool,
) {
    if preserve_hdr {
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
    } else {
        (*dst).color_primaries = (*src).color_primaries;
        (*dst).color_trc = (*src).color_trc;
        (*dst).colorspace = (*src).colorspace;
        (*dst).color_range = (*src).color_range;
    }
}

fn create_hw_frames_pool(
    hw_device_ctx: *const ffi::AVBufferRef,
    hw_format: ffi::AVPixelFormat,
    sw_format: ffi::AVPixelFormat,
    width: i32,
    height: i32,
    pool_size: i32,
) -> Result<AvBufferRef, String> {
    unsafe {
        let raw = ffi::av_hwframe_ctx_alloc(hw_device_ctx as *mut _);
        if raw.is_null() {
            return Err("av_hwframe_ctx_alloc returned null".to_string());
        }
        let frames_ref = AvBufferRef::from_raw(raw).unwrap();
        let hwfc = (*frames_ref.as_ptr()).data as *mut ffi::AVHWFramesContext;
        if hwfc.is_null() {
            return Err("AVHWFramesContext data pointer is null".to_string());
        }
        (*hwfc).format = hw_format;
        (*hwfc).sw_format = sw_format;
        (*hwfc).width = width;
        (*hwfc).height = height;
        (*hwfc).initial_pool_size = pool_size;
        let rc = ffi::av_hwframe_ctx_init(frames_ref.as_ptr() as *mut _);
        if rc < 0 {
            return Err(format!("av_hwframe_ctx_init failed: {}", av_err_string(rc)));
        }
        Ok(frames_ref)
    }
}

unsafe fn blend_deinterlace_plane_u8(plane: *mut u8, linesize: usize, row_bytes: usize, h: usize) {
    if plane.is_null() || h < 3 || row_bytes == 0 {
        return;
    }
    let mut prev = vec![0u8; row_bytes];
    let mut cur = vec![0u8; row_bytes];
    ptr::copy_nonoverlapping(plane, prev.as_mut_ptr(), row_bytes);
    ptr::copy_nonoverlapping(plane.add(linesize), cur.as_mut_ptr(), row_bytes);

    for r in 1..(h - 1) {
        let next = std::slice::from_raw_parts(plane.add((r + 1) * linesize), row_bytes);
        let dst = std::slice::from_raw_parts_mut(plane.add(r * linesize), row_bytes);
        for i in 0..row_bytes {
            dst[i] = (((prev[i] as u16) + ((cur[i] as u16) << 1) + (next[i] as u16) + 2) >> 2)
                as u8;
        }
        prev.copy_from_slice(&cur);
        cur.copy_from_slice(next);
    }
}

unsafe fn blend_deinterlace_plane_u16(
    plane: *mut u8,
    linesize: usize,
    row_elems: usize,
    h: usize,
) {
    if plane.is_null() || h < 3 || row_elems == 0 {
        return;
    }
    let mut prev = vec![0u16; row_elems];
    let mut cur = vec![0u16; row_elems];
    ptr::copy_nonoverlapping(plane as *const u16, prev.as_mut_ptr(), row_elems);
    ptr::copy_nonoverlapping(
        plane.add(linesize) as *const u16,
        cur.as_mut_ptr(),
        row_elems,
    );

    for r in 1..(h - 1) {
        let next = std::slice::from_raw_parts(plane.add((r + 1) * linesize) as *const u16, row_elems);
        let dst = std::slice::from_raw_parts_mut(plane.add(r * linesize) as *mut u16, row_elems);
        for i in 0..row_elems {
            dst[i] = (((prev[i] as u32) + ((cur[i] as u32) << 1) + (next[i] as u32) + 2) >> 2)
                as u16;
        }
        prev.copy_from_slice(&cur);
        cur.copy_from_slice(next);
    }
}

unsafe fn blend_deinterlace_frame(frame: *mut ffi::AVFrame) {
    let w = (*frame).width as usize;
    let h = (*frame).height as usize;
    let fmt = (*frame).format as ffi::AVPixelFormat;
    if fmt == ffi::AV_PIX_FMT_YUV420P {
        blend_deinterlace_plane_u8((*frame).data[0], (*frame).linesize[0] as usize, w, h);
        blend_deinterlace_plane_u8((*frame).data[1], (*frame).linesize[1] as usize, w / 2, h / 2);
        blend_deinterlace_plane_u8((*frame).data[2], (*frame).linesize[2] as usize, w / 2, h / 2);
    } else if fmt == ffi::AV_PIX_FMT_NV12 {
        blend_deinterlace_plane_u8((*frame).data[0], (*frame).linesize[0] as usize, w, h);
        blend_deinterlace_plane_u8((*frame).data[1], (*frame).linesize[1] as usize, w, h / 2);
    } else if fmt == ffi::AV_PIX_FMT_YUV420P10LE {
        blend_deinterlace_plane_u16((*frame).data[0], (*frame).linesize[0] as usize, w, h);
        blend_deinterlace_plane_u16((*frame).data[1], (*frame).linesize[1] as usize, w / 2, h / 2);
        blend_deinterlace_plane_u16((*frame).data[2], (*frame).linesize[2] as usize, w / 2, h / 2);
    } else if fmt == ffi::AV_PIX_FMT_P010LE {
        blend_deinterlace_plane_u16((*frame).data[0], (*frame).linesize[0] as usize, w, h);
        blend_deinterlace_plane_u16((*frame).data[1], (*frame).linesize[1] as usize, w, h / 2);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hdr_tonemap_luts_are_monotonic_and_within_bt709_tv_range() {
        for is_hlg in [false, true] {
            let luts = HdrTonemapLuts::build(is_hlg);
            assert_eq!(luts.y_lut[64], 16);
            assert!(luts.y_lut[940] >= 220 && luts.y_lut[940] <= 235);
            for i in 65..=940 {
                assert!(
                    luts.y_lut[i] >= luts.y_lut[i - 1],
                    "non-monotonic y_lut at {} (hlg={}): {} < {}",
                    i,
                    is_hlg,
                    luts.y_lut[i],
                    luts.y_lut[i - 1]
                );
            }
        }
    }

    #[test]
    fn blend_deinterlace_removes_alternating_field_combing() {
        unsafe {
            let mut frame = AvFrame::alloc().expect("alloc frame");
            let fp = frame.as_mut_ptr();
            (*fp).width = 16;
            (*fp).height = 16;
            (*fp).format = ffi::AV_PIX_FMT_YUV420P as c_int;
            assert!(ffi::av_frame_get_buffer(fp, 32) >= 0);

            let ls = (*fp).linesize[0] as usize;
            for r in 0..16usize {
                let val = if r % 2 == 0 { 40u8 } else { 200u8 };
                std::slice::from_raw_parts_mut((*fp).data[0].add(r * ls), 16).fill(val);
            }
            blend_deinterlace_frame(fp);
            for r in 1..15usize {
                let row = std::slice::from_raw_parts((*fp).data[0].add(r * ls), 16);
                assert_eq!(row[0], 120, "row {} should blend alternating fields to 120", r);
            }
        }
    }
}
