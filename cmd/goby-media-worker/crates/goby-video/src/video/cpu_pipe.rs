use std::ffi::c_int;
use std::ptr;

use goby_helper_wire::{JobResult, JobStartPayload};
use goby_libav::{av_err_string, av_nopts, ffi, AvBufferRef, AvFrame, SwsScaler};
use goby_sub_render::AssOverlayRenderer;

use crate::hw_device::{
    hw_pix_fmt_for_device_type, parse_hw_backend_type, PersistentHwState,
};
use crate::session::{CachedCpuVideoState, HdrTonemapLuts};

use super::bitmap_sub::BitmapCue;
use super::color::{is_hdr_source, is_hlg_source};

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
            is_hlg,
        }
    }

    unsafe fn apply_10bit_to_8bit(
        &self,
        src_10bit: *const ffi::AVFrame,
        dst_8bit: *mut ffi::AVFrame,
    ) -> Result<(), String> {
        if src_10bit.is_null() || dst_8bit.is_null() {
            return Err("CPU HDR tonemap received null AVFrame".to_string());
        }
        let raw_w = (*src_10bit).width;
        let raw_h = (*src_10bit).height;
        if raw_w <= 0 || raw_h <= 0 {
            return Err(format!(
                "invalid CPU HDR tonemap source dimensions {}x{}",
                raw_w, raw_h
            ));
        }
        if (*dst_8bit).width != raw_w || (*dst_8bit).height != raw_h {
            return Err(format!(
                "CPU HDR tonemap dimension mismatch: src {}x{}, dst {}x{}",
                raw_w,
                raw_h,
                (*dst_8bit).width,
                (*dst_8bit).height
            ));
        }
        let src_fmt = (*src_10bit).format as ffi::AVPixelFormat;
        let src_is_p010 = src_fmt == ffi::AV_PIX_FMT_P010LE;
        if !src_is_p010 && src_fmt != ffi::AV_PIX_FMT_YUV420P10LE {
            return Err(format!(
                "unsupported CPU HDR tonemap input pixel format {}",
                src_fmt as i32
            ));
        }
        let dst_fmt = (*dst_8bit).format as ffi::AVPixelFormat;
        if dst_fmt != ffi::AV_PIX_FMT_YUV420P && dst_fmt != ffi::AV_PIX_FMT_NV12 {
            return Err(format!(
                "unsupported CPU HDR tonemap output pixel format {}",
                dst_fmt as i32
            ));
        }

        let w = raw_w as usize;
        let h = raw_h as usize;
        let cw = w.div_ceil(2);
        let ch = h.div_ceil(2);
        let min_sy = w
            .checked_mul(2)
            .ok_or_else(|| "CPU HDR tonemap luma width overflow".to_string())?;
        let min_sc = cw
            .checked_mul(2)
            .ok_or_else(|| "CPU HDR tonemap chroma width overflow".to_string())?;
        let min_sc_p010 = cw
            .checked_mul(4)
            .ok_or_else(|| "CPU HDR tonemap P010 chroma width overflow".to_string())?;

        let check_plane = |ptr: *const u8, ls: c_int, min_bytes: usize, label: &str| -> Result<usize, String> {
            if ptr.is_null() {
                return Err(format!("CPU HDR tonemap {} plane pointer is null", label));
            }
            if ls <= 0 || (ls as usize) < min_bytes {
                return Err(format!(
                    "CPU HDR tonemap invalid {} linesize {} (min {})",
                    label, ls, min_bytes
                ));
            }
            Ok(ls as usize)
        };

        let sy_ls = check_plane((*src_10bit).data[0], (*src_10bit).linesize[0], min_sy, "src Y")?;
        let (su_ls, sv_ls) = if src_is_p010 {
            (
                check_plane((*src_10bit).data[1], (*src_10bit).linesize[1], min_sc_p010, "src UV")?,
                0usize,
            )
        } else {
            (
                check_plane((*src_10bit).data[1], (*src_10bit).linesize[1], min_sc, "src U")?,
                check_plane((*src_10bit).data[2], (*src_10bit).linesize[2], min_sc, "src V")?,
            )
        };
        let dy_ls = check_plane((*dst_8bit).data[0], (*dst_8bit).linesize[0], w, "dst Y")?;
        let (du_ls, dv_ls) = if dst_fmt == ffi::AV_PIX_FMT_YUV420P {
            (
                check_plane((*dst_8bit).data[1], (*dst_8bit).linesize[1], cw, "dst U")?,
                check_plane((*dst_8bit).data[2], (*dst_8bit).linesize[2], cw, "dst V")?,
            )
        } else {
            (
                check_plane((*dst_8bit).data[1], (*dst_8bit).linesize[1], min_sc, "dst UV")?,
                0usize,
            )
        };

        if src_is_p010 {
            for r in 0..h {
                let srow = std::slice::from_raw_parts(
                    (*src_10bit).data[0].add(r * sy_ls) as *const u16,
                    w,
                );
                let drow = std::slice::from_raw_parts_mut((*dst_8bit).data[0].add(r * dy_ls), w);
                for c in 0..w {
                    let y10 = (u16::from_le(srow[c]) >> 6) as usize;
                    drow[c] = self.y_lut[y10];
                }
            }

            for r in 0..ch {
                let yr = (r * 2).min(h - 1);
                let yrow = std::slice::from_raw_parts(
                    (*src_10bit).data[0].add(yr * sy_ls) as *const u16,
                    w,
                );
                let uvrow = std::slice::from_raw_parts(
                    (*src_10bit).data[1].add(r * su_ls) as *const u16,
                    cw * 2,
                );
                if dst_fmt == ffi::AV_PIX_FMT_YUV420P {
                    let du = std::slice::from_raw_parts_mut((*dst_8bit).data[1].add(r * du_ls), cw);
                    let dv = std::slice::from_raw_parts_mut((*dst_8bit).data[2].add(r * dv_ls), cw);
                    for c in 0..cw {
                        let y10 = (u16::from_le(yrow[(c * 2).min(w - 1)]) >> 6) as usize;
                        let scale = self.chroma_scale[y10] as i32;
                        let u_delta = ((u16::from_le(uvrow[c * 2]) >> 6) as i32) - 512;
                        let v_delta = ((u16::from_le(uvrow[c * 2 + 1]) >> 6) as i32) - 512;
                        du[c] = (128 + ((u_delta * scale) >> 10)).clamp(16, 240) as u8;
                        dv[c] = (128 + ((v_delta * scale) >> 10)).clamp(16, 240) as u8;
                    }
                } else {
                    let duv =
                        std::slice::from_raw_parts_mut((*dst_8bit).data[1].add(r * du_ls), cw * 2);
                    for c in 0..cw {
                        let y10 = (u16::from_le(yrow[(c * 2).min(w - 1)]) >> 6) as usize;
                        let scale = self.chroma_scale[y10] as i32;
                        let u_delta = ((u16::from_le(uvrow[c * 2]) >> 6) as i32) - 512;
                        let v_delta = ((u16::from_le(uvrow[c * 2 + 1]) >> 6) as i32) - 512;
                        duv[c * 2] = (128 + ((u_delta * scale) >> 10)).clamp(16, 240) as u8;
                        duv[c * 2 + 1] = (128 + ((v_delta * scale) >> 10)).clamp(16, 240) as u8;
                    }
                }
            }
        } else {
            for r in 0..h {
                let srow = std::slice::from_raw_parts(
                    (*src_10bit).data[0].add(r * sy_ls) as *const u16,
                    w,
                );
                let drow = std::slice::from_raw_parts_mut((*dst_8bit).data[0].add(r * dy_ls), w);
                for c in 0..w {
                    let y10 = (u16::from_le(srow[c]) as usize).min(1023);
                    drow[c] = self.y_lut[y10];
                }
            }

            for r in 0..ch {
                let yr = (r * 2).min(h - 1);
                let yrow = std::slice::from_raw_parts(
                    (*src_10bit).data[0].add(yr * sy_ls) as *const u16,
                    w,
                );
                let urow = std::slice::from_raw_parts(
                    (*src_10bit).data[1].add(r * su_ls) as *const u16,
                    cw,
                );
                let vrow = std::slice::from_raw_parts(
                    (*src_10bit).data[2].add(r * sv_ls) as *const u16,
                    cw,
                );
                if dst_fmt == ffi::AV_PIX_FMT_YUV420P {
                    let du = std::slice::from_raw_parts_mut((*dst_8bit).data[1].add(r * du_ls), cw);
                    let dv = std::slice::from_raw_parts_mut((*dst_8bit).data[2].add(r * dv_ls), cw);
                    for c in 0..cw {
                        let y10 = (u16::from_le(yrow[(c * 2).min(w - 1)]) as usize).min(1023);
                        let scale = self.chroma_scale[y10] as i32;
                        let u_delta = (u16::from_le(urow[c]) as i32) - 512;
                        let v_delta = (u16::from_le(vrow[c]) as i32) - 512;
                        du[c] = (128 + ((u_delta * scale) >> 10)).clamp(16, 240) as u8;
                        dv[c] = (128 + ((v_delta * scale) >> 10)).clamp(16, 240) as u8;
                    }
                } else {
                    let duv =
                        std::slice::from_raw_parts_mut((*dst_8bit).data[1].add(r * du_ls), cw * 2);
                    for c in 0..cw {
                        let y10 = (u16::from_le(yrow[(c * 2).min(w - 1)]) as usize).min(1023);
                        let scale = self.chroma_scale[y10] as i32;
                        let u_delta = (u16::from_le(urow[c]) as i32) - 512;
                        let v_delta = (u16::from_le(vrow[c]) as i32) - 512;
                        duv[c * 2] = (128 + ((u_delta * scale) >> 10)).clamp(16, 240) as u8;
                        duv[c * 2 + 1] = (128 + ((v_delta * scale) >> 10)).clamp(16, 240) as u8;
                    }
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
    prev_row_u8: Vec<u8>,
    cur_row_u8: Vec<u8>,
    prev_row_u16: Vec<u16>,
    cur_row_u16: Vec<u16>,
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
        // pre-allocated AVHWFramesContext; VAAPI/CUDA/QSV/Vulkan HW encoders require one.
        let enc_hw_type = parse_hw_backend_type(&job.encode_backend);
        let needs_hw_upload_pool =
            use_hw_encode && enc_hw_type != ffi::AV_HWDEVICE_TYPE_VIDEOTOOLBOX;
        let (enc_pix_fmt, hw_upload_frames) = if needs_hw_upload_pool {
            let Some(dev_ctx) = hw.encode_device_ref_for_backend(&job.encode_backend) else {
                return Err(JobResult::error(
                    "video_enc_init_failed",
                    true,
                    format!(
                        "HW encode '{}' requested without matching device context",
                        job.encode_backend
                    ),
                ));
            };
            let hw_fmt = hw_pix_fmt_for_device_type(enc_hw_type);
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
            prev_row_u8: Vec::new(),
            cur_row_u8: Vec::new(),
            prev_row_u16: Vec::new(),
            cur_row_u16: Vec::new(),
            tonemap_luts,
            ass,
        })
    }

    pub(super) fn from_cached(cached: CachedCpuVideoState) -> Self {
        Self {
            out_w: cached.out_w,
            out_h: cached.out_h,
            sw_out_fmt: cached.sw_out_fmt,
            enc_pix_fmt: cached.enc_pix_fmt,
            dst_sar: cached.dst_sar,
            deinterlace: cached.deinterlace,
            hdr_tonemap: cached.hdr_tonemap,
            preserve_hdr: cached.preserve_hdr,
            hw_upload_frames: cached.hw_upload_frames,
            scaler: cached.scaler,
            sw_dl_buf: None,
            deint_buf: None,
            hdr_10bit_buf: None,
            sw_out_buf: None,
            prev_row_u8: Vec::new(),
            cur_row_u8: Vec::new(),
            prev_row_u16: Vec::new(),
            cur_row_u16: Vec::new(),
            tonemap_luts: cached.tonemap_luts,
            ass: cached.ass,
        }
    }

    pub(super) fn into_cached(
        self,
        hdr_mdcv: Option<[u8; 24]>,
        hdr_clli: Option<[u8; 4]>,
    ) -> CachedCpuVideoState {
        // Explicitly drop all per-frame scratch buffers (`sw_dl_buf`, `deint_buf`,
        // `hdr_10bit_buf`, `sw_out_buf`) so zero stale frame state or pool
        // references leak across sequential windows or seeks.
        drop(self.sw_dl_buf);
        drop(self.deint_buf);
        drop(self.hdr_10bit_buf);
        drop(self.sw_out_buf);
        CachedCpuVideoState {
            out_w: self.out_w,
            out_h: self.out_h,
            sw_out_fmt: self.sw_out_fmt,
            enc_pix_fmt: self.enc_pix_fmt,
            dst_sar: self.dst_sar,
            deinterlace: self.deinterlace,
            hdr_tonemap: self.hdr_tonemap,
            preserve_hdr: self.preserve_hdr,
            hw_upload_frames: self.hw_upload_frames,
            scaler: self.scaler,
            tonemap_luts: self.tonemap_luts,
            ass: self.ass,
            hdr_mdcv,
            hdr_clli,
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn matches_warm(
        cached: &CachedCpuVideoState,
        job: &JobStartPayload,
        _hw: &PersistentHwState,
        out_w: i32,
        out_h: i32,
        sw_out_fmt: ffi::AVPixelFormat,
        dst_sar: ffi::AVRational,
        use_hw_encode: bool,
        preserve_hdr: bool,
    ) -> bool {
        let hdr_tonemap = is_hdr_source(&job.source_hdr) && !preserve_hdr;
        let is_hlg = is_hlg_source(&job.source_hdr);
        let enc_hw_type = parse_hw_backend_type(&job.encode_backend);
        let needs_hw_upload_pool =
            use_hw_encode && enc_hw_type != ffi::AV_HWDEVICE_TYPE_VIDEOTOOLBOX;
        let expected_enc_pix_fmt = if needs_hw_upload_pool {
            hw_pix_fmt_for_device_type(enc_hw_type)
        } else {
            sw_out_fmt
        };
        let luts_ok = if hdr_tonemap {
            cached
                .tonemap_luts
                .as_ref()
                .map(|l| l.is_hlg == is_hlg)
                .unwrap_or(false)
        } else {
            cached.tonemap_luts.is_none()
        };
        let ass_ok = !job.burn_subtitle_path.is_empty() == cached.ass.is_some();

        cached.out_w == out_w
            && cached.out_h == out_h
            && cached.sw_out_fmt == sw_out_fmt
            && cached.enc_pix_fmt == expected_enc_pix_fmt
            && cached.dst_sar.num == dst_sar.num
            && cached.dst_sar.den == dst_sar.den
            && cached.deinterlace == job.source_interlaced
            && cached.hdr_tonemap == hdr_tonemap
            && cached.preserve_hdr == preserve_hdr
            && cached.hw_upload_frames.is_some() == needs_hw_upload_pool
            && luts_ok
            && ass_ok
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
        bitmap_cue: Option<&BitmapCue>,
        frame_us: i64,
        out_frame: *mut ffi::AVFrame,
    ) -> Result<(), String> {
        if in_frame.is_null() || out_frame.is_null() {
            return Err("CpuVideoPipeline::process_frame called with null frame".to_string());
        }
        let in_pts = (*in_frame).pts;
        let nopts = av_nopts();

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
            blend_deinterlace_frame(
                deint,
                &mut self.prev_row_u8,
                &mut self.cur_row_u8,
                &mut self.prev_row_u16,
                &mut self.cur_row_u16,
            );
            deint as *const ffi::AVFrame
        } else {
            sw_in
        };

        let src_w = (*proc_in).width;
        let src_h = (*proc_in).height;
        let src_fmt = (*proc_in).format as ffi::AVPixelFormat;
        let direct_passthrough =
            !self.hdr_tonemap && src_w == self.out_w && src_h == self.out_h && src_fmt == self.sw_out_fmt;
        let has_subtitles = self.ass.is_some() || bitmap_cue.is_some();

        // Fast-path A: direct HW upload without intermediate `sw_out_buf` copy when
        // `proc_in` already matches target geometry/format and no subtitles burn.
        if direct_passthrough && !has_subtitles {
            if let Some(ref hw_frames) = self.hw_upload_frames {
                ffi::av_frame_unref(out_frame);
                let alloc_rc =
                    ffi::av_hwframe_get_buffer(hw_frames.as_ptr() as *mut _, out_frame, 0);
                if alloc_rc < 0 {
                    return Err(format!(
                        "av_hwframe_get_buffer failed: {}",
                        av_err_string(alloc_rc)
                    ));
                }
                let up_rc = ffi::av_hwframe_transfer_data(out_frame, proc_in, 0);
                if up_rc < 0 {
                    return Err(format!(
                        "av_hwframe_transfer_data(upload) failed: {}",
                        av_err_string(up_rc)
                    ));
                }
                copy_color_tags(job, proc_in, out_frame, self.preserve_hdr);
                if self.preserve_hdr {
                    copy_hdr10_side_data(proc_in, out_frame);
                }
                (*out_frame).pts = in_pts;
                (*out_frame).sample_aspect_ratio = self.dst_sar;
                return Ok(());
            }
        }

        // 3 & 4. Prepare CPU output frame and scale / format-convert / LUT tone-map.
        let dst_sw_ptr: *mut ffi::AVFrame = if direct_passthrough {
            let target = if self.hw_upload_frames.is_some() {
                if self.sw_out_buf.is_none() {
                    self.sw_out_buf =
                        Some(AvFrame::alloc().ok_or_else(|| "failed to alloc AVFrame".to_string())?);
                }
                self.sw_out_buf.as_mut().unwrap().as_mut_ptr()
            } else {
                out_frame
            };
            // Zero-copy buffer transfer: move/ref `proc_in` directly instead of
            // allocating a fresh plane buffer and running `av_frame_copy`. Any
            // subsequent subtitle burn calls `av_frame_make_writable` (CoW only
            // if the buffer is shared with decoder DPB or scratch slots).
            ffi::av_frame_unref(target);
            if ptr::eq(proc_in, in_frame as *const ffi::AVFrame) {
                ffi::av_frame_move_ref(target, in_frame);
            } else {
                let rc = ffi::av_frame_ref(target, proc_in);
                if rc < 0 {
                    return Err(format!("av_frame_ref failed: {}", av_err_string(rc)));
                }
            }
            // Clear stale decoder properties so encoders receive clean frame flags.
            (*target).flags = 0;
            (*target).repeat_pict = 0;
            (*target).pict_type = ffi::AV_PICTURE_TYPE_NONE;
            (*target).pkt_dts = nopts;
            (*target).duration = 0;
            (*target).best_effort_timestamp = nopts;
            copy_color_tags(job, target, target, self.preserve_hdr);
            if self.preserve_hdr {
                strip_dovi_side_data(target);
            }
            target
        } else {
            let dst = if self.hw_upload_frames.is_some() {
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

            if self.hdr_tonemap {
                let src10: *const ffi::AVFrame = if src_w == self.out_w
                    && src_h == self.out_h
                    && (src_fmt == ffi::AV_PIX_FMT_YUV420P10LE
                        || src_fmt == ffi::AV_PIX_FMT_P010LE)
                {
                    // Already 10-bit YUV420P10LE or P010LE at target dimensions: read
                    // directly into the LUT pass with zero extra SwsScaler pass.
                    proc_in
                } else {
                    let tmp10 = ensure_sw_frame(
                        &mut self.hdr_10bit_buf,
                        self.out_w,
                        self.out_h,
                        ffi::AV_PIX_FMT_YUV420P10LE,
                    )?;
                    self.scaler.scale_frame(
                        proc_in,
                        tmp10,
                        ffi::AVCOL_SPC_BT2020_NCL,
                        ffi::AVCOL_RANGE_MPEG,
                        ffi::AVCOL_SPC_BT2020_NCL,
                        ffi::AVCOL_RANGE_MPEG,
                        ffi::SWS_BICUBIC as c_int,
                    )?;
                    tmp10 as *const ffi::AVFrame
                };
                let luts = self
                    .tonemap_luts
                    .as_ref()
                    .ok_or_else(|| "missing HDR tonemap LUTs".to_string())?;
                luts.apply_10bit_to_8bit(src10, dst)?;
                goby_placebo::strip_hdr_side_data(dst);
                (*dst).color_primaries = ffi::AVCOL_PRI_BT709;
                (*dst).color_trc = ffi::AVCOL_TRC_BT709;
                (*dst).colorspace = ffi::AVCOL_SPC_BT709;
                (*dst).color_range = ffi::AVCOL_RANGE_MPEG;
            } else {
                let dst_cs = if self.preserve_hdr {
                    ffi::AVCOL_SPC_BT2020_NCL
                } else {
                    ffi::AVCOL_SPC_BT709
                };
                self.scaler.scale_frame(
                    proc_in,
                    dst,
                    (*proc_in).colorspace,
                    (*proc_in).color_range,
                    dst_cs,
                    ffi::AVCOL_RANGE_MPEG,
                    ffi::SWS_BICUBIC as c_int,
                )?;
                // Preserve dst's post-conversion colorspace (`dst_cs`) and MPEG range
                // set by `SwsScaler::scale_frame` rather than overwriting them with
                // `proc_in`'s pre-conversion BT.601/JPEG tags.
                if self.preserve_hdr {
                    (*dst).color_primaries = if (*proc_in).color_primaries != ffi::AVCOL_PRI_UNSPECIFIED {
                        (*proc_in).color_primaries
                    } else {
                        ffi::AVCOL_PRI_BT2020
                    };
                    (*dst).color_trc = if (*proc_in).color_trc != ffi::AVCOL_TRC_UNSPECIFIED {
                        (*proc_in).color_trc
                    } else if is_hlg_source(&job.source_hdr) {
                        ffi::AVCOL_TRC_ARIB_STD_B67
                    } else {
                        ffi::AVCOL_TRC_SMPTE2084
                    };
                    strip_dovi_side_data(dst);
                    copy_hdr10_side_data(proc_in, dst);
                } else {
                    (*dst).color_primaries = if (*proc_in).color_primaries != ffi::AVCOL_PRI_UNSPECIFIED {
                        (*proc_in).color_primaries
                    } else {
                        ffi::AVCOL_PRI_BT709
                    };
                    (*dst).color_trc = if (*proc_in).color_trc != ffi::AVCOL_TRC_UNSPECIFIED {
                        (*proc_in).color_trc
                    } else {
                        ffi::AVCOL_TRC_BT709
                    };
                }
            }
            dst
        };

        (*dst_sw_ptr).pts = in_pts;
        (*dst_sw_ptr).sample_aspect_ratio = self.dst_sar;

        // 5. Burn text (ASS/SRT/VTT via direct libass) and bitmap (PGS/VobSub) subtitles.
        let frame_ms = if frame_us != nopts {
            frame_us.max(0) / 1000
        } else {
            job.start_ms.max(0)
        };
        if let Some(ref mut ass) = self.ass {
            ass.render_onto_cpu_frame(frame_ms, dst_sw_ptr)?;
        }
        if let Some(cue) = bitmap_cue {
            cue.composite_onto_frame(dst_sw_ptr);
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
            if self.preserve_hdr {
                copy_hdr10_side_data(dst_sw_ptr, out_frame);
            }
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

unsafe fn strip_dovi_side_data(frame: *mut ffi::AVFrame) {
    if frame.is_null() {
        return;
    }
    ffi::av_frame_remove_side_data(frame, ffi::AV_FRAME_DATA_DOVI_RPU_BUFFER);
    ffi::av_frame_remove_side_data(frame, ffi::AV_FRAME_DATA_DOVI_METADATA);
}

unsafe fn copy_hdr10_side_data(src: *const ffi::AVFrame, dst: *mut ffi::AVFrame) {
    if src.is_null() || dst.is_null() || ptr::eq(src, dst as *const ffi::AVFrame) {
        return;
    }
    for sd_type in [
        ffi::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA,
        ffi::AV_FRAME_DATA_CONTENT_LIGHT_LEVEL,
    ] {
        ffi::av_frame_remove_side_data(dst, sd_type);
        let src_sd = ffi::av_frame_get_side_data(src, sd_type);
        if !src_sd.is_null() && !(*src_sd).data.is_null() && (*src_sd).size > 0 {
            let dst_sd = ffi::av_frame_new_side_data(dst, sd_type, (*src_sd).size);
            if !dst_sd.is_null() && !(*dst_sd).data.is_null() {
                ptr::copy_nonoverlapping((*src_sd).data, (*dst_sd).data, (*src_sd).size as usize);
            }
        }
    }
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

unsafe fn blend_deinterlace_plane_u8(
    plane: *mut u8,
    linesize: c_int,
    row_bytes: usize,
    h: usize,
    prev: &mut Vec<u8>,
    cur: &mut Vec<u8>,
) {
    if plane.is_null() || h < 3 || row_bytes == 0 || linesize <= 0 {
        return;
    }
    let ls = linesize as usize;
    if ls < row_bytes {
        return;
    }
    if prev.len() < row_bytes {
        prev.resize(row_bytes, 0);
    }
    if cur.len() < row_bytes {
        cur.resize(row_bytes, 0);
    }
    let mut prev_s = &mut prev[..row_bytes];
    let mut cur_s = &mut cur[..row_bytes];
    ptr::copy_nonoverlapping(plane, prev_s.as_mut_ptr(), row_bytes);
    ptr::copy_nonoverlapping(plane.add(ls), cur_s.as_mut_ptr(), row_bytes);

    for r in 1..(h - 1) {
        let next = std::slice::from_raw_parts(plane.add((r + 1) * ls), row_bytes);
        let dst = std::slice::from_raw_parts_mut(plane.add(r * ls), row_bytes);
        for i in 0..row_bytes {
            dst[i] = (((prev_s[i] as u16) + ((cur_s[i] as u16) << 1) + (next[i] as u16) + 2) >> 2)
                as u8;
        }
        std::mem::swap(&mut prev_s, &mut cur_s);
        cur_s.copy_from_slice(next);
    }
}

unsafe fn blend_deinterlace_plane_u16(
    plane: *mut u8,
    linesize: c_int,
    row_elems: usize,
    h: usize,
    prev: &mut Vec<u16>,
    cur: &mut Vec<u16>,
) {
    if plane.is_null() || h < 3 || row_elems == 0 || linesize <= 0 {
        return;
    }
    let ls = linesize as usize;
    let Some(row_bytes) = row_elems.checked_mul(2) else {
        return;
    };
    if ls < row_bytes {
        return;
    }
    if prev.len() < row_elems {
        prev.resize(row_elems, 0);
    }
    if cur.len() < row_elems {
        cur.resize(row_elems, 0);
    }
    let mut prev_s = &mut prev[..row_elems];
    let mut cur_s = &mut cur[..row_elems];
    ptr::copy_nonoverlapping(plane as *const u16, prev_s.as_mut_ptr(), row_elems);
    ptr::copy_nonoverlapping(
        plane.add(ls) as *const u16,
        cur_s.as_mut_ptr(),
        row_elems,
    );

    for r in 1..(h - 1) {
        let next = std::slice::from_raw_parts(plane.add((r + 1) * ls) as *const u16, row_elems);
        let dst = std::slice::from_raw_parts_mut(plane.add(r * ls) as *mut u16, row_elems);
        for i in 0..row_elems {
            dst[i] = (((prev_s[i] as u32) + ((cur_s[i] as u32) << 1) + (next[i] as u32) + 2) >> 2)
                as u16;
        }
        std::mem::swap(&mut prev_s, &mut cur_s);
        cur_s.copy_from_slice(next);
    }
}

unsafe fn blend_deinterlace_frame(
    frame: *mut ffi::AVFrame,
    prev_u8: &mut Vec<u8>,
    cur_u8: &mut Vec<u8>,
    prev_u16: &mut Vec<u16>,
    cur_u16: &mut Vec<u16>,
) {
    if frame.is_null() || (*frame).width <= 0 || (*frame).height <= 0 {
        return;
    }
    let w = (*frame).width as usize;
    let h = (*frame).height as usize;
    let cw = w.div_ceil(2);
    let ch = h.div_ceil(2);
    let fmt = (*frame).format as ffi::AVPixelFormat;
    if fmt == ffi::AV_PIX_FMT_YUV420P {
        blend_deinterlace_plane_u8((*frame).data[0], (*frame).linesize[0], w, h, prev_u8, cur_u8);
        blend_deinterlace_plane_u8((*frame).data[1], (*frame).linesize[1], cw, ch, prev_u8, cur_u8);
        blend_deinterlace_plane_u8((*frame).data[2], (*frame).linesize[2], cw, ch, prev_u8, cur_u8);
    } else if fmt == ffi::AV_PIX_FMT_NV12 {
        blend_deinterlace_plane_u8((*frame).data[0], (*frame).linesize[0], w, h, prev_u8, cur_u8);
        blend_deinterlace_plane_u8(
            (*frame).data[1],
            (*frame).linesize[1],
            cw * 2,
            ch,
            prev_u8,
            cur_u8,
        );
    } else if fmt == ffi::AV_PIX_FMT_YUV420P10LE {
        blend_deinterlace_plane_u16(
            (*frame).data[0],
            (*frame).linesize[0],
            w,
            h,
            prev_u16,
            cur_u16,
        );
        blend_deinterlace_plane_u16(
            (*frame).data[1],
            (*frame).linesize[1],
            cw,
            ch,
            prev_u16,
            cur_u16,
        );
        blend_deinterlace_plane_u16(
            (*frame).data[2],
            (*frame).linesize[2],
            cw,
            ch,
            prev_u16,
            cur_u16,
        );
    } else if fmt == ffi::AV_PIX_FMT_P010LE {
        blend_deinterlace_plane_u16(
            (*frame).data[0],
            (*frame).linesize[0],
            w,
            h,
            prev_u16,
            cur_u16,
        );
        blend_deinterlace_plane_u16(
            (*frame).data[1],
            (*frame).linesize[1],
            cw * 2,
            ch,
            prev_u16,
            cur_u16,
        );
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

            let mut prev_u8 = Vec::new();
            let mut cur_u8 = Vec::new();
            let mut prev_u16 = Vec::new();
            let mut cur_u16 = Vec::new();

            let ls = (*fp).linesize[0] as usize;
            for r in 0..16usize {
                let val = if r % 2 == 0 { 40u8 } else { 200u8 };
                std::slice::from_raw_parts_mut((*fp).data[0].add(r * ls), 16).fill(val);
            }
            blend_deinterlace_frame(fp, &mut prev_u8, &mut cur_u8, &mut prev_u16, &mut cur_u16);
            for r in 1..15usize {
                let row = std::slice::from_raw_parts((*fp).data[0].add(r * ls), 16);
                assert_eq!(row[0], 120, "row {} should blend alternating fields to 120", r);
            }
            let prev_ptr = prev_u8.as_ptr();
            let cur_ptr = cur_u8.as_ptr();
            assert!(prev_u8.capacity() >= 16 && cur_u8.capacity() >= 16);

            // Second frame reuses scratch row buffers without reallocating.
            for r in 0..16usize {
                let val = if r % 2 == 0 { 40u8 } else { 200u8 };
                std::slice::from_raw_parts_mut((*fp).data[0].add(r * ls), 16).fill(val);
            }
            blend_deinterlace_frame(fp, &mut prev_u8, &mut cur_u8, &mut prev_u16, &mut cur_u16);
            assert_eq!(prev_u8.as_ptr(), prev_ptr);
            assert_eq!(cur_u8.as_ptr(), cur_ptr);

            // Negative or undersized linesize must be ignored without UB.
            let saved_ls = (*fp).linesize[0];
            (*fp).linesize[0] = -16;
            blend_deinterlace_frame(fp, &mut prev_u8, &mut cur_u8, &mut prev_u16, &mut cur_u16);
            (*fp).linesize[0] = 4;
            blend_deinterlace_frame(fp, &mut prev_u8, &mut cur_u8, &mut prev_u16, &mut cur_u16);
            (*fp).linesize[0] = saved_ls;
        }
    }

    #[test]
    fn hdr_tonemap_rejects_invalid_linesize_and_null_planes() {
        let luts = HdrTonemapLuts::build(false);
        unsafe {
            let mut src = AvFrame::alloc().expect("alloc src");
            let mut dst = AvFrame::alloc().expect("alloc dst");
            let sp = src.as_mut_ptr();
            let dp = dst.as_mut_ptr();
            (*sp).width = 16;
            (*sp).height = 16;
            (*sp).format = ffi::AV_PIX_FMT_YUV420P10LE as c_int;
            (*dp).width = 16;
            (*dp).height = 16;
            (*dp).format = ffi::AV_PIX_FMT_NV12 as c_int;
            assert!(ffi::av_frame_get_buffer(sp, 32) >= 0);
            assert!(ffi::av_frame_get_buffer(dp, 32) >= 0);

            assert!(luts.apply_10bit_to_8bit(sp, dp).is_ok());

            let orig_ls = (*sp).linesize[0];
            (*sp).linesize[0] = -32;
            assert!(luts.apply_10bit_to_8bit(sp, dp).is_err());
            (*sp).linesize[0] = 16; // < 16 * 2 bytes for 10-bit
            assert!(luts.apply_10bit_to_8bit(sp, dp).is_err());
            (*sp).linesize[0] = orig_ls;

            let orig_u = (*dp).data[1];
            (*dp).data[1] = ptr::null_mut();
            assert!(luts.apply_10bit_to_8bit(sp, dp).is_err());
            (*dp).data[1] = orig_u;
        }
    }

    #[test]
    fn cpu_pipeline_passthrough_moves_buffer_zero_copy_and_skips_hdr_copy() {
        let hw = PersistentHwState::software_only();
        let sdr_job = JobStartPayload {
            encode_backend: "software".to_string(),
            ..Default::default()
        };
        let mut sdr_pipe = CpuVideoPipeline::new(
            &sdr_job,
            &hw,
            32,
            32,
            ffi::AV_PIX_FMT_YUV420P,
            goby_libav::rational(1, 1),
            false,
            false,
        )
        .expect("init sdr cpu pipe");

        unsafe {
            let mut in_f = AvFrame::alloc().expect("alloc in");
            let mut out_f = AvFrame::alloc().expect("alloc out");
            let ip = in_f.as_mut_ptr();
            (*ip).width = 32;
            (*ip).height = 32;
            (*ip).format = ffi::AV_PIX_FMT_YUV420P as c_int;
            (*ip).pts = 12345;
            (*ip).flags = ffi::AV_FRAME_FLAG_INTERLACED as c_int;
            assert!(ffi::av_frame_get_buffer(ip, 32) >= 0);
            let orig_y_ptr = (*ip).data[0];

            sdr_pipe
                .process_frame(&sdr_job, ip, None, 0, out_f.as_mut_ptr())
                .expect("zero-copy passthrough");
            assert_eq!(
                (*out_f.as_ptr()).data[0],
                orig_y_ptr,
                "matching SDR passthrough must transfer buffer without av_frame_copy"
            );
            assert_eq!((*out_f.as_ptr()).pts, 12345);
            assert_eq!((*out_f.as_ptr()).flags, 0);
        }

        // HDR10 YUV420P10LE at target dimensions must tonemap directly without allocating hdr_10bit_buf.
        let hdr_job = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            encode_backend: "software".to_string(),
            ..Default::default()
        };
        let mut hdr_pipe = CpuVideoPipeline::new(
            &hdr_job,
            &hw,
            32,
            32,
            ffi::AV_PIX_FMT_YUV420P,
            goby_libav::rational(1, 1),
            false,
            false,
        )
        .expect("init hdr cpu pipe");

        unsafe {
            let mut in_f = AvFrame::alloc().expect("alloc hdr in");
            let mut out_f = AvFrame::alloc().expect("alloc hdr out");
            let ip = in_f.as_mut_ptr();
            (*ip).width = 32;
            (*ip).height = 32;
            (*ip).format = ffi::AV_PIX_FMT_YUV420P10LE as c_int;
            assert!(ffi::av_frame_get_buffer(ip, 32) >= 0);
            let y_ls = (*ip).linesize[0] as usize;
            for r in 0..32usize {
                std::slice::from_raw_parts_mut((*ip).data[0].add(r * y_ls) as *mut u16, 32)
                    .fill(512);
            }
            for p in 1..=2usize {
                let ls = (*ip).linesize[p] as usize;
                for r in 0..16usize {
                    std::slice::from_raw_parts_mut((*ip).data[p].add(r * ls) as *mut u16, 16)
                        .fill(512);
                }
            }

            hdr_pipe
                .process_frame(&hdr_job, ip, None, 0, out_f.as_mut_ptr())
                .expect("direct hdr tonemap");
            assert!(
                hdr_pipe.hdr_10bit_buf.is_none(),
                "matching YUV420P10LE input must not allocate hdr_10bit_buf"
            );
            assert_eq!((*out_f.as_ptr()).format, ffi::AV_PIX_FMT_YUV420P as c_int);
            assert_eq!((*out_f.as_ptr()).color_primaries, ffi::AVCOL_PRI_BT709);
        }

        // Round-trip into_cached -> from_cached preserves LUTs and clears scratch frames.
        let cached = hdr_pipe.into_cached(None, None);
        assert!(CpuVideoPipeline::matches_warm(
            &cached,
            &hdr_job,
            &hw,
            32,
            32,
            ffi::AV_PIX_FMT_YUV420P,
            goby_libav::rational(1, 1),
            false,
            false,
        ));
        let restored = CpuVideoPipeline::from_cached(cached);
        assert!(restored.tonemap_luts.is_some());
        assert!(restored.sw_dl_buf.is_none());
        assert!(restored.deint_buf.is_none());
        assert!(restored.hdr_10bit_buf.is_none());
        assert!(restored.sw_out_buf.is_none());
    }

    #[test]
    fn p010le_direct_tonemap_matches_yuv420p10le_without_intermediate_swscale() {
        let hw = PersistentHwState::software_only();
        let hdr_job = JobStartPayload {
            source_hdr: "hdr10".to_string(),
            encode_backend: "software".to_string(),
            ..Default::default()
        };

        for dst_fmt in [ffi::AV_PIX_FMT_YUV420P, ffi::AV_PIX_FMT_NV12] {
            let mut pipe = CpuVideoPipeline::new(
                &hdr_job,
                &hw,
                16,
                16,
                dst_fmt,
                goby_libav::rational(1, 1),
                false,
                false,
            )
            .expect("init hdr cpu pipe");

            unsafe {
                let mut src_p10 = AvFrame::alloc().unwrap();
                let mut src_p010 = AvFrame::alloc().unwrap();
                let mut dst_p10 = AvFrame::alloc().unwrap();
                let mut dst_p010 = AvFrame::alloc().unwrap();

                let sp10 = src_p10.as_mut_ptr();
                let sp010 = src_p010.as_mut_ptr();
                (*sp10).width = 16;
                (*sp10).height = 16;
                (*sp10).format = ffi::AV_PIX_FMT_YUV420P10LE as c_int;
                (*sp010).width = 16;
                (*sp010).height = 16;
                (*sp010).format = ffi::AV_PIX_FMT_P010LE as c_int;
                assert!(ffi::av_frame_get_buffer(sp10, 32) >= 0);
                assert!(ffi::av_frame_get_buffer(sp010, 32) >= 0);

                for r in 0..16usize {
                    let row_p10 = std::slice::from_raw_parts_mut(
                        (*sp10).data[0].add(r * (*sp10).linesize[0] as usize) as *mut u16,
                        16,
                    );
                    let row_p010 = std::slice::from_raw_parts_mut(
                        (*sp010).data[0].add(r * (*sp010).linesize[0] as usize) as *mut u16,
                        16,
                    );
                    for c in 0..16usize {
                        let v10 = ((64 + (r * 16 + c) * 3) as u16).min(940);
                        row_p10[c] = v10.to_le();
                        row_p010[c] = (v10 << 6).to_le();
                    }
                }
                for r in 0..8usize {
                    let u_p10 = std::slice::from_raw_parts_mut(
                        (*sp10).data[1].add(r * (*sp10).linesize[1] as usize) as *mut u16,
                        8,
                    );
                    let v_p10 = std::slice::from_raw_parts_mut(
                        (*sp10).data[2].add(r * (*sp10).linesize[2] as usize) as *mut u16,
                        8,
                    );
                    let uv_p010 = std::slice::from_raw_parts_mut(
                        (*sp010).data[1].add(r * (*sp010).linesize[1] as usize) as *mut u16,
                        16,
                    );
                    for c in 0..8usize {
                        let u10 = (320 + (r * 8 + c) * 5) as u16;
                        let v10 = (700 - (r * 8 + c) * 4) as u16;
                        u_p10[c] = u10.to_le();
                        v_p10[c] = v10.to_le();
                        uv_p010[c * 2] = (u10 << 6).to_le();
                        uv_p010[c * 2 + 1] = (v10 << 6).to_le();
                    }
                }

                pipe.process_frame(&hdr_job, sp10, None, 0, dst_p10.as_mut_ptr())
                    .expect("yuv420p10le direct tonemap");
                pipe.process_frame(&hdr_job, sp010, None, 0, dst_p010.as_mut_ptr())
                    .expect("p010le direct tonemap");
                assert!(
                    pipe.hdr_10bit_buf.is_none(),
                    "P010LE input at target dims must bypass SwsScaler hdr_10bit_buf"
                );

                let d1 = dst_p10.as_ptr();
                let d2 = dst_p010.as_ptr();
                for r in 0..16usize {
                    let y1 = std::slice::from_raw_parts((*d1).data[0].add(r * (*d1).linesize[0] as usize), 16);
                    let y2 = std::slice::from_raw_parts((*d2).data[0].add(r * (*d2).linesize[0] as usize), 16);
                    assert_eq!(y1, y2, "Y plane mismatch at row {}", r);
                }
                if dst_fmt == ffi::AV_PIX_FMT_YUV420P {
                    for p in 1..=2usize {
                        for r in 0..8usize {
                            let c1 = std::slice::from_raw_parts((*d1).data[p].add(r * (*d1).linesize[p] as usize), 8);
                            let c2 = std::slice::from_raw_parts((*d2).data[p].add(r * (*d2).linesize[p] as usize), 8);
                            assert_eq!(c1, c2, "plane {} mismatch at row {}", p, r);
                        }
                    }
                } else {
                    for r in 0..8usize {
                        let uv1 = std::slice::from_raw_parts((*d1).data[1].add(r * (*d1).linesize[1] as usize), 16);
                        let uv2 = std::slice::from_raw_parts((*d2).data[1].add(r * (*d2).linesize[1] as usize), 16);
                        assert_eq!(uv1, uv2, "NV12 UV plane mismatch at row {}", r);
                    }
                }
            }
        }
    }

    #[test]
    fn cpu_pipeline_preserves_scaled_bt709_tags_and_strips_dovi_on_hdr_passthrough() {
        let hw = PersistentHwState::software_only();

        // 1. Non-passthrough SDR scaling from BT.601/JPEG must keep post-scale BT.709/MPEG tags.
        let sdr_job = JobStartPayload {
            encode_backend: "software".to_string(),
            ..Default::default()
        };
        let mut scale_pipe = CpuVideoPipeline::new(
            &sdr_job,
            &hw,
            16,
            16,
            ffi::AV_PIX_FMT_YUV420P,
            goby_libav::rational(1, 1),
            false,
            false,
        )
        .expect("init scaling cpu pipe");
        unsafe {
            let mut in_f = AvFrame::alloc().unwrap();
            let mut out_f = AvFrame::alloc().unwrap();
            let ip = in_f.as_mut_ptr();
            (*ip).width = 32;
            (*ip).height = 32;
            (*ip).format = ffi::AV_PIX_FMT_YUV420P as c_int;
            (*ip).colorspace = ffi::AVCOL_SPC_SMPTE170M;
            (*ip).color_range = ffi::AVCOL_RANGE_JPEG;
            assert!(ffi::av_frame_get_buffer(ip, 32) >= 0);

            scale_pipe
                .process_frame(&sdr_job, ip, None, 0, out_f.as_mut_ptr())
                .expect("scale bt601/jpeg -> bt709/mpeg");
            assert_eq!((*out_f.as_ptr()).colorspace, ffi::AVCOL_SPC_BT709);
            assert_eq!((*out_f.as_ptr()).color_range, ffi::AVCOL_RANGE_MPEG);
        }

        // 2. preserve_hdr direct passthrough strips DV RPU/metadata while keeping MDCV/CLL.
        let dv_job = JobStartPayload {
            source_hdr: "dolbyvision".to_string(),
            dv_profile: 8,
            dv_bl_compat_id: 1,
            preserve_hdr: true,
            video_codec: "hevc".to_string(),
            encode_backend: "software".to_string(),
            ..Default::default()
        };
        let mut hdr_pipe = CpuVideoPipeline::new(
            &dv_job,
            &hw,
            16,
            16,
            ffi::AV_PIX_FMT_YUV420P10LE,
            goby_libav::rational(1, 1),
            false,
            true,
        )
        .expect("init preserve_hdr cpu pipe");
        unsafe {
            let mut in_f = AvFrame::alloc().unwrap();
            let mut out_f = AvFrame::alloc().unwrap();
            let ip = in_f.as_mut_ptr();
            (*ip).width = 16;
            (*ip).height = 16;
            (*ip).format = ffi::AV_PIX_FMT_YUV420P10LE as c_int;
            assert!(ffi::av_frame_get_buffer(ip, 32) >= 0);
            assert!(!ffi::av_frame_new_side_data(ip, ffi::AV_FRAME_DATA_DOVI_RPU_BUFFER, 16).is_null());
            assert!(!ffi::av_frame_new_side_data(ip, ffi::AV_FRAME_DATA_DOVI_METADATA, 16).is_null());
            assert!(
                !ffi::av_frame_new_side_data(ip, ffi::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA, 16)
                    .is_null()
            );

            hdr_pipe
                .process_frame(&dv_job, ip, None, 0, out_f.as_mut_ptr())
                .expect("preserve_hdr passthrough");
            let op = out_f.as_ptr();
            assert!(ffi::av_frame_get_side_data(op, ffi::AV_FRAME_DATA_DOVI_RPU_BUFFER).is_null());
            assert!(ffi::av_frame_get_side_data(op, ffi::AV_FRAME_DATA_DOVI_METADATA).is_null());
            assert!(
                !ffi::av_frame_get_side_data(op, ffi::AV_FRAME_DATA_MASTERING_DISPLAY_METADATA)
                    .is_null()
            );
        }
    }
}
