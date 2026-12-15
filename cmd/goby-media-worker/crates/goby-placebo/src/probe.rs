use std::ffi::c_int;

use goby_libav::{ffi as av_ffi, AvFrame};

use crate::config::{PlaceboPreset, RenderRequest};
use crate::device::PlGpuContext;
use crate::interop::{check_non_blank_luma, render_frame_auto};

fn make_patterned_nv12_frame(w: i32, h: i32, interlaced: bool) -> Result<AvFrame, String> {
    let mut frame = AvFrame::alloc().ok_or_else(|| "av_frame_alloc failed".to_string())?;
    unsafe {
        let fp = frame.as_mut_ptr();
        (*fp).format = av_ffi::AV_PIX_FMT_NV12 as c_int;
        (*fp).width = w;
        (*fp).height = h;
        (*fp).color_primaries = av_ffi::AVCOL_PRI_BT709;
        (*fp).color_trc = av_ffi::AVCOL_TRC_BT709;
        (*fp).colorspace = av_ffi::AVCOL_SPC_BT709;
        (*fp).color_range = av_ffi::AVCOL_RANGE_MPEG;
        if interlaced {
            (*fp).flags |= (av_ffi::AV_FRAME_FLAG_INTERLACED | av_ffi::AV_FRAME_FLAG_TOP_FIELD_FIRST) as c_int;
        }
        if av_ffi::av_frame_get_buffer(fp, 32) < 0 {
            return Err("av_frame_get_buffer(NV12) failed".to_string());
        }
        let y_stride = (*fp).linesize[0] as usize;
        let uv_stride = (*fp).linesize[1] as usize;
        for r in 0..(h as usize) {
            let row = (*fp).data[0].add(r * y_stride);
            for c in 0..(w as usize) {
                *row.add(c) = (32 + ((r * 3 + c * 2) % 180)) as u8;
            }
        }
        for r in 0..((h / 2) as usize) {
            let row = (*fp).data[1].add(r * uv_stride);
            for c in 0..(w as usize) {
                *row.add(c) = 128;
            }
        }
    }
    Ok(frame)
}

fn make_patterned_p010_hdr_frame(w: i32, h: i32) -> Result<AvFrame, String> {
    let mut frame = AvFrame::alloc().ok_or_else(|| "av_frame_alloc failed".to_string())?;
    unsafe {
        let fp = frame.as_mut_ptr();
        (*fp).format = av_ffi::AV_PIX_FMT_P010LE as c_int;
        (*fp).width = w;
        (*fp).height = h;
        (*fp).color_primaries = av_ffi::AVCOL_PRI_BT2020;
        (*fp).color_trc = av_ffi::AVCOL_TRC_SMPTE2084;
        (*fp).colorspace = av_ffi::AVCOL_SPC_BT2020_NCL;
        (*fp).color_range = av_ffi::AVCOL_RANGE_MPEG;
        if av_ffi::av_frame_get_buffer(fp, 32) < 0 {
            return Err("av_frame_get_buffer(P010LE) failed".to_string());
        }
        let y_stride = (*fp).linesize[0] as usize;
        let uv_stride = (*fp).linesize[1] as usize;
        for r in 0..(h as usize) {
            let row = (*fp).data[0].add(r * y_stride).cast::<u16>();
            for c in 0..(w as usize) {
                let v10 = (128 + ((r * 11 + c * 7) % 680)) as u16;
                *row.add(c) = v10 << 6;
            }
        }
        for r in 0..((h / 2) as usize) {
            let row = (*fp).data[1].add(r * uv_stride).cast::<u16>();
            for c in 0..(w as usize) {
                *row.add(c) = 512u16 << 6;
            }
        }
    }
    Ok(frame)
}

fn alloc_sw_target(fmt: av_ffi::AVPixelFormat, w: i32, h: i32) -> Result<AvFrame, String> {
    let mut frame = AvFrame::alloc().ok_or_else(|| "av_frame_alloc failed".to_string())?;
    unsafe {
        let fp = frame.as_mut_ptr();
        (*fp).format = fmt as c_int;
        (*fp).width = w;
        (*fp).height = h;
        if av_ffi::av_frame_get_buffer(fp, 32) < 0 {
            return Err("av_frame_get_buffer(dst) failed".to_string());
        }
    }
    Ok(frame)
}

/// Pre-compiles and caches representative `libplacebo` SPIR-V shaders via
/// lightweight 64x64 passes (SDR scale, HDR10 BT.2390 + peak detect,
/// PreserveHDR 10-bit PQ scale, and GPU `PL_DEINTERLACE_BWDIF`), verifies
/// non-blank luma output on each pass, and flushes `pl_cache` to disk.
pub fn warmup_passes(ctx: &PlGpuContext) -> Result<i32, String> {
    let mut warmed = 0i32;

    let sdr_src = make_patterned_nv12_frame(64, 64, false)?;
    let mut sdr_dst = alloc_sw_target(av_ffi::AV_PIX_FMT_NV12, 64, 64)?;
    let sdr_req = RenderRequest {
        preset: PlaceboPreset::Balanced,
        preserve_hdr: false,
        deinterlace: false,
    };
    unsafe {
        render_frame_auto(ctx, sdr_src.as_ptr(), sdr_dst.as_mut_ptr(), &sdr_req)?;
        if check_non_blank_luma(sdr_dst.as_ptr()) {
            warmed += 1;
        }
    }

    let hdr_src = make_patterned_p010_hdr_frame(64, 64)?;
    let mut hdr_tm_dst = alloc_sw_target(av_ffi::AV_PIX_FMT_NV12, 64, 64)?;
    unsafe {
        render_frame_auto(ctx, hdr_src.as_ptr(), hdr_tm_dst.as_mut_ptr(), &sdr_req)?;
        if check_non_blank_luma(hdr_tm_dst.as_ptr()) {
            warmed += 1;
        }
    }

    let mut hdr_keep_dst = alloc_sw_target(av_ffi::AV_PIX_FMT_P010LE, 64, 64)?;
    let keep_req = RenderRequest {
        preset: PlaceboPreset::Balanced,
        preserve_hdr: true,
        deinterlace: false,
    };
    unsafe {
        render_frame_auto(ctx, hdr_src.as_ptr(), hdr_keep_dst.as_mut_ptr(), &keep_req)?;
        if check_non_blank_luma(hdr_keep_dst.as_ptr()) {
            warmed += 1;
        }
    }

    let inter_src = make_patterned_nv12_frame(64, 64, true)?;
    let mut inter_dst = alloc_sw_target(av_ffi::AV_PIX_FMT_NV12, 64, 64)?;
    let deint_req = RenderRequest {
        preset: PlaceboPreset::Balanced,
        preserve_hdr: false,
        deinterlace: true,
    };
    unsafe {
        render_frame_auto(ctx, inter_src.as_ptr(), inter_dst.as_mut_ptr(), &deint_req)?;
        if check_non_blank_luma(inter_dst.as_ptr()) {
            warmed += 1;
        }
    }

    ctx.flush_cache();
    let _ = ctx.save_cache_if_dirty();
    Ok(warmed)
}
